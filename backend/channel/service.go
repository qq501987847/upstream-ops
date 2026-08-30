// Package channel 提供渠道领域服务：把存储层的加密字段解开成 connector.Channel，
// 处理登录会话的复用与刷新、手动测试登录、手动刷新余额 / 倍率等。
package channel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bejix/upstream-ops/backend/captcha"
	"github.com/bejix/upstream-ops/backend/config"
	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/progress"
	"github.com/bejix/upstream-ops/backend/storage"
)

// SessionRefreshThreshold 距离过期还有多久就提前刷新登录。
const SessionRefreshThreshold = 5 * time.Minute

// tokenSessionTTL token 模式下给用户提供的 access_token 一个兜底有效期。
// 真正失效检测靠 connector.CheckAuth；若凭据里有 refresh_token，会优先尝试刷新并回写。
const tokenSessionTTL = 365 * 24 * time.Hour

// Service 渠道领域服务。
type Service struct {
	Channels     *storage.Channels
	AuthSessions *storage.AuthSessions
	Captchas     *storage.Captchas
	Rates        *storage.Rates
	MonitorLogs  *storage.MonitorLogs
	Cipher       *crypto.Cipher

	mu          sync.RWMutex
	proxyConfig config.ProxyConfig
	upstream    config.UpstreamConfig

	sessionGateMu sync.Mutex
	sessionGates  map[uint]chan struct{}

	// browserFallbackScopes 记录每个连接器实例当前的浏览器回退作用域。
	// 登录链路在发起独立浏览器操作（CloakBrowser 清障 / Windows Chrome
	// bootstrap、login，均需独占全局浏览器租约）前，先通过它释放本作用域
	// 持有的租约，避免同一调用链等待自己持有的锁而死锁。
	browserFallbackMu     sync.Mutex
	browserFallbackScopes map[connector.Connector]*browserFallbackScope
}

func NewService(
	channels *storage.Channels,
	authSessions *storage.AuthSessions,
	captchas *storage.Captchas,
	rates *storage.Rates,
	monitorLogs *storage.MonitorLogs,
	cipher *crypto.Cipher,
) *Service {
	return &Service{
		Channels:     channels,
		AuthSessions: authSessions,
		Captchas:     captchas,
		Rates:        rates,
		MonitorLogs:  monitorLogs,
		Cipher:       cipher,
	}
}

func (s *Service) UpdateProxyConfig(cfg config.ProxyConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.proxyConfig = cfg
}

func (s *Service) UpdateUpstreamConfig(cfg config.UpstreamConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.upstream = cfg.WithDefaults()
}

func (s *Service) proxyURL() (string, error) {
	s.mu.RLock()
	cfg := s.proxyConfig
	s.mu.RUnlock()
	return cfg.ActiveURL()
}

func (s *Service) upstreamConfig() config.UpstreamConfig {
	s.mu.RLock()
	cfg := s.upstream
	s.mu.RUnlock()
	return cfg.WithDefaults()
}

func applyProxy(conn connector.Connector, resolved *connector.Channel) {
	if resolved == nil {
		return
	}
	if strings.TrimSpace(resolved.ProxyURL) != "" {
		if setter, ok := conn.(connector.ProxySetter); ok {
			setter.SetProxy(resolved.ProxyURL)
		}
	}
	if resolved.TLSInsecureSkipVerify {
		if setter, ok := conn.(connector.TLSConfigSetter); ok {
			setter.SetTLSInsecureSkipVerify(true)
		}
	}
}

func (s *Service) ApplyProxy(conn connector.Connector, resolved *connector.Channel) {
	applyProxy(conn, resolved)
}

func applyHTTPConfig(conn any, cfg config.UpstreamConfig) {
	if setter, ok := conn.(connector.HTTPConfigSetter); ok {
		cfg = cfg.WithDefaults()
		setter.SetHTTPConfig(connector.HTTPConfig{
			Timeout:   time.Duration(cfg.TimeoutSeconds) * time.Second,
			UserAgent: cfg.UserAgent,
		})
	}
}

func (s *Service) applyHTTPConfig(conn any) {
	applyHTTPConfig(conn, s.upstreamConfig())
}

func (s *Service) ApplyHTTPConfig(conn any) {
	s.applyHTTPConfig(conn)
}

func (s *Service) configureConnector(conn connector.Connector, resolved *connector.Channel) {
	s.applyHTTPConfig(conn)
	applyProxy(conn, resolved)
	setter, ok := conn.(connector.BrowserRequestSetter)
	if !ok || resolved == nil {
		return
	}
	browserBaseURL := resolved.APIURL()
	settingsURL := publicSettingsURL(resolved.Type, browserBaseURL)
	setter.SetBrowserRequestFallback(func(
		ctx context.Context,
		request connector.BrowserHTTPRequest,
	) (*connector.BrowserHTTPResponse, error) {
		result, err := captcha.RequestWindowsChrome(ctx, captcha.BootstrapRequest{
			SiteURL:     browserBaseURL,
			SettingsURL: settingsURL,
			ProxyURL:    strings.TrimSpace(resolved.ProxyURL),
			Timeout:     120 * time.Second,
		}, captcha.WindowsChromeRequestInput{
			Method:  request.Method,
			URL:     request.URL,
			Headers: request.Headers,
			Body:    request.Body,
		})
		if err != nil {
			return nil, err
		}
		return &connector.BrowserHTTPResponse{
			StatusCode: result.StatusCode,
			Body:       []byte(result.Body),
		}, nil
	})
}

// ConfigureConnector applies all transport settings and returns a cleanup
// function. Cloudflare fallbacks within this scope reuse one isolated Chrome.
func (s *Service) ConfigureConnector(conn connector.Connector, resolved *connector.Channel) func() {
	s.configureConnector(conn, resolved)
	setter, ok := conn.(connector.BrowserRequestSetter)
	if !ok || resolved == nil {
		return func() {}
	}
	browserBaseURL := resolved.APIURL()
	scope := &browserFallbackScope{request: captcha.BootstrapRequest{
		SiteURL:     browserBaseURL,
		SettingsURL: publicSettingsURL(resolved.Type, browserBaseURL),
		ProxyURL:    strings.TrimSpace(resolved.ProxyURL),
		Timeout:     120 * time.Second,
	}}
	// 登记作用域：登录链路可在独立浏览器操作前先释放本作用域持有的浏览器租约。
	s.registerBrowserFallbackScope(conn, scope)
	setter.SetBrowserRequestFallback(scope.do)
	return func() {
		s.unregisterBrowserFallbackScope(conn, scope)
		scope.close()
	}
}

// browserFallbackScope 一个 ConfigureConnector 作用域内的 Cloudflare 浏览器回退状态：
// 惰性打开 WindowsChromeRequestSession 并在作用域内复用。注意会话自打开起即持有
// 全局浏览器租约（captcha 全局浏览器锁），直到 Close 才释放。
type browserFallbackScope struct {
	request captcha.BootstrapRequest

	mu      sync.Mutex
	session *captcha.WindowsChromeRequestSession
	closed  bool
}

func (b *browserFallbackScope) do(
	ctx context.Context,
	request connector.BrowserHTTPRequest,
) (*connector.BrowserHTTPResponse, error) {
	b.mu.Lock()
	if b.closed {
		// cleanup 之后拒绝再开会话，否则新会话无人关闭，全局租约将永久泄漏。
		b.mu.Unlock()
		return nil, errors.New("browser fallback scope is closed")
	}
	if b.session == nil {
		// 等待全局浏览器租约期间 ctx 到期会返回 captcha.ErrBrowserBusy；
		// 此时未持有任何租约，直接把错误交还调用方（monitor 扫描据此按跳过处理）。
		session, err := captcha.OpenWindowsChromeRequestSession(ctx, b.request)
		if err != nil {
			b.mu.Unlock()
			return nil, err
		}
		b.session = session
	}
	session := b.session
	b.mu.Unlock()
	result, err := session.Request(ctx, captcha.WindowsChromeRequestInput{
		Method:  request.Method,
		URL:     request.URL,
		Headers: request.Headers,
		Body:    request.Body,
	})
	if err != nil {
		// 桥接层失败（没拿到上游真实响应）时立即关闭会话并释放全局租约：
		// 失败会话没有复用价值，继续持有反而会让同一调用链随后的
		// LoginWindowsChrome / Bootstrap 等操作等待自己持有的锁而死锁；
		// 下次回退会按需重开，行为等同旧的按请求开关模式。
		b.releaseSession(session)
		return nil, err
	}
	return &connector.BrowserHTTPResponse{
		StatusCode: result.StatusCode,
		Body:       []byte(result.Body),
	}, nil
}

// releaseSession 关闭指定会话；仅当它仍是当前会话时才清空引用（避免误伤重开的新会话）。
func (b *browserFallbackScope) releaseSession(current *captcha.WindowsChromeRequestSession) {
	if current == nil {
		return
	}
	b.mu.Lock()
	if b.session == current {
		b.session = nil
	}
	b.mu.Unlock()
	closeBrowserRequestSession(current)
}

// release 关闭当前打开的会话（若有）并释放全局租约；作用域仍可继续使用，
// 后续回退请求会按需重开会话。幂等。
func (b *browserFallbackScope) release() {
	b.shutdown(false)
}

// close 终结作用域：关闭会话并拒绝后续回退请求。幂等。
func (b *browserFallbackScope) close() {
	b.shutdown(true)
}

func (b *browserFallbackScope) shutdown(final bool) {
	b.mu.Lock()
	if final {
		b.closed = true
	}
	session := b.session
	b.session = nil
	b.mu.Unlock()
	closeBrowserRequestSession(session)
}

func closeBrowserRequestSession(session *captcha.WindowsChromeRequestSession) {
	if session == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = session.Close(closeCtx)
}

func (s *Service) registerBrowserFallbackScope(conn connector.Connector, scope *browserFallbackScope) {
	s.browserFallbackMu.Lock()
	defer s.browserFallbackMu.Unlock()
	if s.browserFallbackScopes == nil {
		s.browserFallbackScopes = make(map[connector.Connector]*browserFallbackScope)
	}
	s.browserFallbackScopes[conn] = scope
}

func (s *Service) unregisterBrowserFallbackScope(conn connector.Connector, scope *browserFallbackScope) {
	s.browserFallbackMu.Lock()
	defer s.browserFallbackMu.Unlock()
	if s.browserFallbackScopes[conn] == scope {
		delete(s.browserFallbackScopes, conn)
	}
}

// releaseBrowserFallbackSession 在即将执行独立浏览器操作（需独占全局浏览器租约）前，
// 释放该连接器当前回退会话所持有的租约。未注册（未经 ConfigureConnector 配置）时为空操作。
func (s *Service) releaseBrowserFallbackSession(conn connector.Connector) {
	s.browserFallbackMu.Lock()
	scope := s.browserFallbackScopes[conn]
	s.browserFallbackMu.Unlock()
	if scope != nil {
		scope.release()
	}
}

// NewAPITokenCredential token 模式下 NewAPI 的凭据 JSON 结构。
//
// 两种鉴权方式二选一：
//   - Cookie：浏览器 DevTools 里拷出来的整条 Cookie 头（典型形如 session=xxxxx; ...）
//   - AccessToken：NewAPI「个人设置 / 生成的系统访问令牌」即 user.access_token（32 位字符串）
//     发给上游时走 Authorization 头而不是 Cookie 头，session 续期无关。
//
// UserID：上游账号 ID（NewAPI 个人设置页可见，作为 New-Api-User 请求头必填）
type NewAPITokenCredential struct {
	Cookie      string `json:"cookie,omitempty"`
	AccessToken string `json:"access_token,omitempty"`
	UserID      string `json:"user_id"`
}

// Sub2APITokenCredential token 模式下 Sub2API 的凭据。
type Sub2APITokenCredential struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
}

// CreateInput 新建渠道使用的明文输入。
//
// CredentialMode 决定字段语义：
//   - password: Password 必填；Username 为登录账号
//   - token:    TokenCredential 必填（已序列化为 JSON 字符串）；Username 仅作展示备注
type CreateInput struct {
	Name                   string
	Type                   storage.ChannelType
	SiteURL                string
	APIBaseURL             string
	Username               string
	SortOrder              int
	Password               string
	CredentialMode         storage.CredentialMode
	TokenCredential        string // JSON：password 模式时为空
	LoginExtraParams       string
	TurnstileEnabled       bool
	IgnoreAnnouncements    bool
	SubscriptionEnabled    bool
	ProxyEnabled           bool
	TLSInsecureSkipVerify  bool
	CaptchaConfigID        *uint
	BalanceThreshold       float64
	RechargeMultiplier     *float64
	RechargeMultiplierMode string
	MonitorEnabled         bool
}

func (s *Service) Create(in CreateInput) (*storage.Channel, error) {
	mode := in.CredentialMode
	if mode == "" {
		mode = storage.CredentialModePassword
	}
	rawCred, err := selectRawCredential(mode, in.Password, in.TokenCredential)
	if err != nil {
		return nil, err
	}
	if err := validateCredential(in.Type, mode, rawCred); err != nil {
		return nil, err
	}
	loginExtraParams, err := normalizeLoginExtraParams(in.LoginExtraParams)
	if err != nil {
		return nil, err
	}

	enc, err := s.Cipher.Encrypt(rawCred)
	if err != nil {
		return nil, fmt.Errorf("encrypt credential: %w", err)
	}
	c := &storage.Channel{
		Name:                   in.Name,
		Type:                   in.Type,
		SiteURL:                strings.TrimRight(strings.TrimSpace(in.SiteURL), "/"),
		APIBaseURL:             strings.TrimRight(strings.TrimSpace(in.APIBaseURL), "/"),
		Username:               in.Username,
		SortOrder:              normalizeSortOrder(in.SortOrder),
		PasswordCipher:         enc,
		CredentialMode:         mode,
		LoginExtraParams:       loginExtraParams,
		TurnstileEnabled:       in.TurnstileEnabled && mode == storage.CredentialModePassword, // token 模式不需要打码
		IgnoreAnnouncements:    in.IgnoreAnnouncements,
		SubscriptionEnabled:    in.SubscriptionEnabled,
		ProxyEnabled:           in.ProxyEnabled,
		TLSInsecureSkipVerify:  in.TLSInsecureSkipVerify,
		CaptchaConfigID:        in.CaptchaConfigID,
		BalanceThreshold:       in.BalanceThreshold,
		RechargeMultiplier:     normalizeRechargeMultiplier(in.RechargeMultiplier),
		RechargeMultiplierMode: connector.NormalizeRechargeMultiplierMode(in.RechargeMultiplierMode),
		MonitorEnabled:         in.MonitorEnabled,
	}
	if mode == storage.CredentialModeToken {
		// token 模式不依赖打码 provider
		c.CaptchaConfigID = nil
	}
	if err := s.Channels.Create(c); err != nil {
		return nil, err
	}
	return c, nil
}

// UpdateInput 编辑渠道的可选字段。Password / TokenCredential 为空表示不修改凭据。
type UpdateInput struct {
	Name                   *string
	SiteURL                *string
	APIBaseURL             *string
	Username               *string
	SortOrder              *int
	Password               *string
	CredentialMode         *storage.CredentialMode
	TokenCredential        *string // JSON
	LoginExtraParams       *string
	TurnstileEnabled       *bool
	IgnoreAnnouncements    *bool
	SubscriptionEnabled    *bool
	ProxyEnabled           *bool
	TLSInsecureSkipVerify  *bool
	CaptchaConfigID        *uint
	BalanceThreshold       *float64
	RechargeMultiplier     *float64
	RechargeMultiplierMode *string
	MonitorEnabled         *bool
}

func (s *Service) Update(id uint, in UpdateInput) (*storage.Channel, error) {
	c, err := s.Channels.FindByID(id)
	if err != nil {
		return nil, err
	}
	if in.Name != nil {
		c.Name = *in.Name
	}
	if in.SiteURL != nil {
		c.SiteURL = strings.TrimRight(strings.TrimSpace(*in.SiteURL), "/")
	}
	if in.APIBaseURL != nil {
		c.APIBaseURL = strings.TrimRight(strings.TrimSpace(*in.APIBaseURL), "/")
	}
	if in.Username != nil {
		c.Username = *in.Username
	}
	if in.SortOrder != nil {
		c.SortOrder = normalizeSortOrder(*in.SortOrder)
	}

	// 决定本次更新后的最终凭据模式。
	finalMode := c.CredentialMode
	if in.CredentialMode != nil && *in.CredentialMode != "" {
		finalMode = *in.CredentialMode
	}
	if finalMode == "" {
		finalMode = storage.CredentialModePassword
	}

	// 是否切换了模式 → 强制重写凭据并清空 session
	modeChanged := finalMode != c.CredentialMode

	var rawCred string
	switch finalMode {
	case storage.CredentialModePassword:
		if in.Password != nil && *in.Password != "" {
			rawCred = *in.Password
		} else if modeChanged {
			return nil, errors.New("切换到账号密码模式时必须填写密码")
		}
	case storage.CredentialModeToken:
		if in.TokenCredential != nil && *in.TokenCredential != "" {
			rawCred = *in.TokenCredential
		} else if modeChanged {
			return nil, errors.New("切换到 token 模式时必须填写凭据")
		}
	default:
		return nil, fmt.Errorf("unknown credential mode: %s", finalMode)
	}

	if rawCred != "" {
		if err := validateCredential(c.Type, finalMode, rawCred); err != nil {
			return nil, err
		}
		enc, err := s.Cipher.Encrypt(rawCred)
		if err != nil {
			return nil, fmt.Errorf("encrypt credential: %w", err)
		}
		c.PasswordCipher = enc
		c.CredentialMode = finalMode
		// 凭据或模式变了，强制下次重新构造 session
		_ = s.AuthSessions.Delete(c.ID)
	} else if modeChanged {
		// 理论上面已挡住，这里兜底
		return nil, errors.New("凭据模式变更必须同时提供新凭据")
	}
	if in.LoginExtraParams != nil {
		loginExtraParams, err := normalizeLoginExtraParams(*in.LoginExtraParams)
		if err != nil {
			return nil, err
		}
		if loginExtraParams != c.LoginExtraParams {
			c.LoginExtraParams = loginExtraParams
			_ = s.AuthSessions.Delete(c.ID)
		}
	}

	if in.TurnstileEnabled != nil {
		c.TurnstileEnabled = *in.TurnstileEnabled && finalMode == storage.CredentialModePassword
	}
	if in.IgnoreAnnouncements != nil {
		c.IgnoreAnnouncements = *in.IgnoreAnnouncements
	}
	if in.SubscriptionEnabled != nil {
		c.SubscriptionEnabled = *in.SubscriptionEnabled
	}
	if in.ProxyEnabled != nil {
		c.ProxyEnabled = *in.ProxyEnabled
	}
	if in.TLSInsecureSkipVerify != nil {
		c.TLSInsecureSkipVerify = *in.TLSInsecureSkipVerify
	}
	if in.CaptchaConfigID != nil {
		if finalMode == storage.CredentialModePassword {
			c.CaptchaConfigID = in.CaptchaConfigID
		} else {
			c.CaptchaConfigID = nil
		}
	} else if finalMode == storage.CredentialModeToken {
		// token 模式强制清空打码绑定
		c.CaptchaConfigID = nil
	}
	if in.BalanceThreshold != nil {
		c.BalanceThreshold = *in.BalanceThreshold
	}
	if in.RechargeMultiplier != nil {
		c.RechargeMultiplier = normalizeRechargeMultiplier(in.RechargeMultiplier)
	}
	if in.RechargeMultiplierMode != nil {
		c.RechargeMultiplierMode = connector.NormalizeRechargeMultiplierMode(*in.RechargeMultiplierMode)
	}
	if in.MonitorEnabled != nil {
		c.MonitorEnabled = *in.MonitorEnabled
	}
	if err := s.Channels.Update(c); err != nil {
		return nil, err
	}
	return c, nil
}

func normalizeRechargeMultiplier(v *float64) *float64 {
	if v == nil || *v <= 0 {
		return nil
	}
	return v
}

func normalizeSortOrder(v int) int {
	if v == 0 {
		return 1
	}
	return v
}

func normalizeLoginExtraParams(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return "", fmt.Errorf("解析附加表单参数 JSON 失败：%w", err)
	}
	if obj == nil {
		return "", errors.New("附加表单参数必须是 JSON 对象")
	}
	return raw, nil
}

func parseLoginExtraParams(raw string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return nil, fmt.Errorf("解析附加表单参数 JSON 失败：%w", err)
	}
	if obj == nil {
		return nil, errors.New("附加表单参数必须是 JSON 对象")
	}
	return obj, nil
}

// selectRawCredential 在 Create 时根据 mode 决定要落库的明文凭据字符串。
func selectRawCredential(mode storage.CredentialMode, password, tokenCredential string) (string, error) {
	switch mode {
	case storage.CredentialModePassword:
		if password == "" {
			return "", errors.New("账号密码模式下密码不能为空")
		}
		return password, nil
	case storage.CredentialModeToken:
		if tokenCredential == "" {
			return "", errors.New("token 模式下必须提供凭据")
		}
		return tokenCredential, nil
	default:
		return "", fmt.Errorf("unknown credential mode: %s", mode)
	}
}

// validateCredential 在保存前对凭据做语法 / 必填字段校验，能尽早把无效输入挡在 connector 外。
//
// 注意：这里只做语法层校验，不做"凭据是否真的有效"的网络验证——
// 那个交给后续 TestLogin / 第一次同步去发现。
func validateCredential(channelType storage.ChannelType, mode storage.CredentialMode, raw string) error {
	if mode != storage.CredentialModeToken {
		return nil
	}
	switch channelType {
	case storage.ChannelTypeNewAPI:
		var cred NewAPITokenCredential
		if err := json.Unmarshal([]byte(raw), &cred); err != nil {
			return fmt.Errorf("解析 NewAPI 凭据 JSON 失败：%w", err)
		}
		cookie := strings.TrimSpace(cred.Cookie)
		accessToken := strings.TrimSpace(cred.AccessToken)
		if cookie == "" && accessToken == "" {
			return errors.New("NewAPI token 模式需要 Cookie 或系统访问令牌（二选一）")
		}
		if cookie != "" && accessToken != "" {
			return errors.New("NewAPI token 模式 Cookie 与系统访问令牌只能二选一")
		}
		if strings.TrimSpace(cred.UserID) == "" {
			return errors.New("NewAPI token 模式需要 User ID（在 NewAPI 个人设置页查看）")
		}
	case storage.ChannelTypeSub2API:
		var cred Sub2APITokenCredential
		if err := json.Unmarshal([]byte(raw), &cred); err != nil {
			return fmt.Errorf("解析 Sub2API 凭据 JSON 失败：%w", err)
		}
		if strings.TrimSpace(cred.AccessToken) == "" {
			return errors.New("Sub2API token 模式需要 access_token")
		}
	default:
		return fmt.Errorf("unknown channel type: %s", channelType)
	}
	return nil
}

func (s *Service) Delete(id uint) error {
	_ = s.AuthSessions.Delete(id)
	return s.Channels.Delete(id)
}

// ClearLoginInfo 清空渠道当前保存的登录信息。
//
// password 模式：只删除登录后缓存的 AuthSession（access_token / refresh_token / cookie / csrf）。
// token 模式：同时清空用户直接保存的 token/cookie JSON，避免继续复用旧凭据。
func (s *Service) ClearLoginInfo(id uint) (*storage.Channel, error) {
	c, err := s.Channels.FindByID(id)
	if err != nil {
		return nil, err
	}
	if err := s.AuthSessions.Delete(c.ID); err != nil {
		return nil, err
	}
	if c.CredentialMode == storage.CredentialModeToken {
		c.PasswordCipher = ""
		c.LastError = ""
		if err := s.Channels.Update(c); err != nil {
			return nil, err
		}
		return c, nil
	}
	c.LastError = ""
	if err := s.Channels.SetLastError(c.ID, ""); err != nil {
		return nil, err
	}
	return c, nil
}

// Resolve 把存储层的加密渠道解密成 connector 可用的 Channel。
//
// 注意：这一步**不**求解 Turnstile —— 打码只在真正要登录时做（见 prepareTurnstile），
// 复用现有 session 的路径无需任何打码消耗。
//
// token 模式下 connector.Channel.Password 留空——connector 永远不会读到它。
func (s *Service) Resolve(ctx context.Context, c *storage.Channel) (*connector.Channel, error) {
	_ = ctx
	raw, err := s.Cipher.Decrypt(c.PasswordCipher)
	if err != nil {
		return nil, fmt.Errorf("decrypt credential: %w", err)
	}
	resolved := &connector.Channel{
		ID:                     c.ID,
		Name:                   c.Name,
		Type:                   connector.ChannelType(c.Type),
		SiteURL:                c.SiteURL,
		APIBaseURL:             c.APIBaseURL,
		Username:               c.Username,
		LoginExtraParams:       nil,
		TurnstileEnabled:       c.TurnstileEnabled,
		TLSInsecureSkipVerify:  c.TLSInsecureSkipVerify,
		RechargeMultiplier:     c.RechargeMultiplier,
		RechargeMultiplierMode: connector.NormalizeRechargeMultiplierMode(c.RechargeMultiplierMode),
	}
	loginExtraParams, err := parseLoginExtraParams(c.LoginExtraParams)
	if err != nil {
		return nil, err
	}
	resolved.LoginExtraParams = loginExtraParams
	if c.ProxyEnabled {
		proxyURL, err := s.proxyURL()
		if err != nil {
			return nil, err
		}
		resolved.ProxyURL = proxyURL
	}
	if c.CredentialMode == storage.CredentialModeToken {
		// token 模式：raw 是 JSON，Password 留空避免被 connector 误用
		resolved.Password = ""
	} else {
		resolved.Password = raw
	}
	return resolved, nil
}

// buildSessionFromToken 在 token 模式下，把用户提供的凭据 JSON 解析成 AuthSession。
// 不发任何 HTTP 请求——失效检测留给 connector.CheckAuth + 后续 GetBalance / GetRates。
func (s *Service) buildSessionFromToken(c *storage.Channel) (*connector.AuthSession, error) {
	raw, err := s.Cipher.Decrypt(c.PasswordCipher)
	if err != nil {
		return nil, fmt.Errorf("decrypt credential: %w", err)
	}
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("登录信息已清空，请重新编辑渠道填写凭据")
	}
	switch c.Type {
	case storage.ChannelTypeNewAPI:
		var cred NewAPITokenCredential
		if err := json.Unmarshal([]byte(raw), &cred); err != nil {
			return nil, fmt.Errorf("parse newapi token credential: %w", err)
		}
		return &connector.AuthSession{
			UserID:      cred.UserID,
			Cookie:      cred.Cookie,
			AccessToken: cred.AccessToken,
			ExpiresAt:   time.Now().Add(tokenSessionTTL),
		}, nil
	case storage.ChannelTypeSub2API:
		var cred Sub2APITokenCredential
		if err := json.Unmarshal([]byte(raw), &cred); err != nil {
			return nil, fmt.Errorf("parse sub2api token credential: %w", err)
		}
		return &connector.AuthSession{
			AccessToken:  strings.TrimSpace(cred.AccessToken),
			RefreshToken: strings.TrimSpace(cred.RefreshToken),
			ExpiresAt:    time.Now().Add(tokenSessionTTL),
		}, nil
	default:
		return nil, fmt.Errorf("unknown channel type: %s", c.Type)
	}
}

// prepareTurnstile 在调用 conn.Login 之前求解 Turnstile token。
// 没启用 turnstile 或者上游 site 公开接口说"未开启 Turnstile"时是空操作。
//
// CloakBrowser：浏览器过 CF + 拉 sitekey + 打码 + 注入 cookie（仅该 provider）。
// 商业打码：普通 HTTP 被 CF 拦截时，用 Windows Chrome 获取 sitekey 并提交登录。
func (s *Service) prepareTurnstile(
	ctx context.Context,
	c *storage.Channel,
	resolved *connector.Channel,
	conn connector.Connector,
) error {
	if !c.TurnstileEnabled || c.CaptchaConfigID == nil {
		return nil
	}
	cfg, err := s.Captchas.FindByID(*c.CaptchaConfigID)
	if err != nil {
		return err
	}
	if !cfg.Enabled {
		return errors.New("captcha config disabled")
	}

	// CloakBrowser 自行完成清障与打码；商业打码按下方流程按需调用 Windows Chrome。
	if cfg.Type == storage.CaptchaCloakBrowser {
		return s.prepareTurnstileCloakBrowser(ctx, c, resolved, conn, cfg)
	}

	progress.Start(ctx, progress.StageCaptcha, "求解 Turnstile…")
	siteKey := manualTurnstileSiteKey(resolved)
	if siteKey == "" {
		siteKey, err = conn.GetTurnstileSiteKey(ctx, resolved)
	}
	if err != nil && isCloudflareAccessError(err) {
		progress.Start(ctx, progress.StageCaptcha, "Cloudflare 已拦截，调用 Windows Chrome…")
		// BootstrapWindowsChrome 需独占全局浏览器租约；先释放本作用域可能持有的回退会话。
		s.releaseBrowserFallbackSession(conn)
		boot, browserErr := s.windowsChromeBootstrap(ctx, c, resolved)
		if browserErr != nil {
			progress.Fail(ctx, progress.StageCaptcha, browserErr.Error())
			return fmt.Errorf("fetch turnstile site key: %w; %v", err, browserErr)
		}
		applyBrowserSession(conn, boot)
		siteKey = strings.TrimSpace(boot.SiteKey)
		err = nil
	}
	if err != nil {
		progress.Fail(ctx, progress.StageCaptcha, err.Error())
		return fmt.Errorf("fetch turnstile site key: %w", err)
	}
	if siteKey == "" {
		progress.OK(ctx, progress.StageCaptcha, "上游未开启 Turnstile，跳过")
		return nil
	}
	token, err := s.solveCaptcha(ctx, *c.CaptchaConfigID, siteKey, resolved.APIURL())
	if err != nil {
		progress.Fail(ctx, progress.StageCaptcha, err.Error())
		return fmt.Errorf("solve captcha: %w", err)
	}
	resolved.TurnstileToken = token
	progress.OK(ctx, progress.StageCaptcha, "打码完成")
	return nil
}

func (s *Service) windowsChromeBootstrap(
	ctx context.Context,
	c *storage.Channel,
	resolved *connector.Channel,
) (*captcha.BootstrapResult, error) {
	proxyURL := ""
	if resolved != nil {
		proxyURL = strings.TrimSpace(resolved.ProxyURL)
	}
	return captcha.BootstrapWindowsChrome(ctx, captcha.BootstrapRequest{
		SiteURL:     resolved.APIURL(),
		SettingsURL: publicSettingsURL(resolved.Type, resolved.APIURL()),
		ProxyURL:    proxyURL,
		Timeout:     120 * time.Second,
	})
}

func isCloudflareAccessError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	markers := []string{
		"just a moment",
		"attention required",
		"cloudflare",
		"sorry, you have been blocked",
		"unexpected eof",
		": eof",
		"connection reset by peer",
		"tls handshake timeout",
	}
	for _, marker := range markers {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func (s *Service) prepareTurnstileCloakBrowser(
	ctx context.Context,
	c *storage.Channel,
	resolved *connector.Channel,
	conn connector.Connector,
	cfg *storage.CaptchaConfig,
) error {
	progress.Start(ctx, progress.StageCaptcha, "CloakBrowser：过 CF + 拉 sitekey + 打码…")
	// CloakBrowser 清障（captcha.Bootstrap）需独占全局浏览器租约；先释放本作用域的回退会话。
	s.releaseBrowserFallbackSession(conn)
	boot, err := s.cloakBootstrap(ctx, c, resolved, cfg, manualTurnstileSiteKey(resolved), true)
	if err != nil {
		progress.Fail(ctx, progress.StageCaptcha, err.Error())
		return err
	}
	applyBrowserSession(conn, boot)
	if boot.TurnstileEnabled != nil && !*boot.TurnstileEnabled {
		progress.OK(ctx, progress.StageCaptcha, "上游未开启 Turnstile，已注入 CF Cookie")
		return nil
	}
	if strings.TrimSpace(boot.Token) == "" {
		// 上游开了 turnstile 但没出 token
		if strings.TrimSpace(boot.SiteKey) == "" {
			progress.Fail(ctx, progress.StageCaptcha, "未拿到 sitekey/token")
			return errors.New("cloakbrowser: empty sitekey and token")
		}
		progress.Fail(ctx, progress.StageCaptcha, "已拿到 sitekey 但 Turnstile token 为空")
		return errors.New("cloakbrowser: empty turnstile token")
	}
	resolved.TurnstileToken = boot.Token
	progress.OK(ctx, progress.StageCaptcha, "CloakBrowser 打码完成（含 CF 清障）")
	return nil
}

func (s *Service) cloakBootstrap(
	ctx context.Context,
	c *storage.Channel,
	resolved *connector.Channel,
	cfg *storage.CaptchaConfig,
	siteKey string,
	solveToken bool,
) (*captcha.BootstrapResult, error) {
	proxyURL := ""
	// 与登录同一出口，否则 CF cookie 对不上
	if resolved != nil && strings.TrimSpace(resolved.ProxyURL) != "" {
		proxyURL = resolved.ProxyURL
	} else if c.ProxyEnabled {
		var err error
		proxyURL, err = s.proxyURL()
		if err != nil {
			return nil, err
		}
	} else if cfg.ProxyEnabled {
		var err error
		proxyURL, err = s.proxyURL()
		if err != nil {
			return nil, err
		}
	}
	// 只有显式配置为浏览器 UA 时才传给 CloakBrowser；默认产品 UA 会被过滤，
	// 让 Chromium 使用自身 UA，随后仅在该 CloakBrowser 会话中注入登录请求。
	ua := browserLikeUserAgent(s.upstreamConfig().WithDefaults().UserAgent)
	ignoreHTTPS := false
	if resolved != nil {
		ignoreHTTPS = resolved.TLSInsecureSkipVerify
	} else if c != nil {
		ignoreHTTPS = c.TLSInsecureSkipVerify
	}
	return captcha.BootstrapWithConfig(ctx, cfg, captcha.BootstrapRequest{
		SiteURL:           resolved.APIURL(),
		SettingsURL:       publicSettingsURL(resolved.Type, resolved.APIURL()),
		SiteKey:           siteKey,
		SolveToken:        solveToken,
		ProxyURL:          proxyURL,
		UserAgent:         ua,
		IgnoreHTTPSErrors: ignoreHTTPS,
	})
}

// browserLikeUserAgent 仅当 UA 看起来像真实浏览器时才交给 CloakBrowser；
// 否则返回空，让 Chromium 使用自身默认 UA（CloakBrowser 指纹补丁更一致）。
func browserLikeUserAgent(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return ""
	}
	low := strings.ToLower(ua)
	if strings.HasPrefix(low, "upstream-ops") || strings.HasPrefix(low, "go-resty") {
		return ""
	}
	if strings.Contains(low, "mozilla/") && (strings.Contains(low, "chrome/") || strings.Contains(low, "firefox/")) {
		return ua
	}
	return ""
}

func publicSettingsURL(channelType connector.ChannelType, baseURL string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	switch channelType {
	case connector.TypeSub2API:
		return base + "/api/v1/settings/public"
	case connector.TypeNewAPI:
		return base + "/api/status"
	default:
		return base
	}
}

func applyBrowserSession(conn connector.Connector, boot *captcha.BootstrapResult) {
	if boot == nil {
		return
	}
	if setter, ok := conn.(connector.BrowserSessionSetter); ok {
		setter.SetBrowserSession(boot.UserAgent, boot.Cookies)
	}
}

// manualTurnstileSiteKey 从 LoginExtraParams 读取可选覆盖。
// 当公开 settings 被 Cloudflare 拦（Just a moment）时，可在浏览器 F12 看到 sitekey 后填入：
//
//	{"turnstile_site_key":"0x4AAAA..."}
func manualTurnstileSiteKey(resolved *connector.Channel) string {
	if resolved == nil || resolved.LoginExtraParams == nil {
		return ""
	}
	for _, key := range []string{"turnstile_site_key", "turnstileSiteKey", "sitekey", "site_key"} {
		if v, ok := resolved.LoginExtraParams[key]; ok {
			if s := strings.TrimSpace(fmt.Sprint(v)); s != "" && s != "<nil>" {
				return s
			}
		}
	}
	return ""
}

func (s *Service) solveCaptcha(ctx context.Context, captchaID uint, siteKey, pageURL string) (string, error) {
	cfg, err := s.Captchas.FindByID(captchaID)
	if err != nil {
		return "", err
	}
	if !cfg.Enabled {
		return "", errors.New("captcha config disabled")
	}
	apiKey, err := s.Cipher.Decrypt(cfg.APIKeyCipher)
	if err != nil {
		return "", err
	}
	proxyURL := ""
	if cfg.ProxyEnabled {
		var proxyErr error
		proxyURL, proxyErr = s.proxyURL()
		if proxyErr != nil {
			return "", proxyErr
		}
	}
	provider, err := captcha.BuildWithProxy(cfg, apiKey, proxyURL)
	if err != nil {
		return "", err
	}
	return provider.SolveTurnstile(ctx, siteKey, pageURL)
}

// EnsureSession 优先复用未过期的 session，否则重新登录并加密回写。
//
// token 模式：
//   - 跳过 AuthSessions 表与 Login 调用
//   - 每次构造一个临时 AuthSession（基于用户提供的凭据）返回
//   - CheckAuth 用来发现 token 是否还有效；失效会在 last_error 显示
func (s *Service) EnsureSession(
	ctx context.Context,
	c *storage.Channel,
	resolved *connector.Channel,
	conn connector.Connector,
) (*connector.AuthSession, error) {
	if c.CredentialMode == storage.CredentialModeToken {
		progress.Start(ctx, progress.StageSession, "使用用户提供的 token…")
		session, err := s.buildSessionFromToken(c)
		if err != nil {
			progress.Fail(ctx, progress.StageSession, err.Error())
			_ = s.Channels.SetLastError(c.ID, err.Error())
			return nil, err
		}
		// 走一次 CheckAuth 确认 token 仍有效。失败时如果有 refresh_token，先尝试刷新并回写。
		if err := conn.CheckAuth(ctx, resolved, session); err != nil {
			if refreshed, ok, refreshErr := s.refreshProvidedTokenSession(ctx, c, resolved, conn, session); refreshErr != nil {
				progress.Fail(ctx, progress.StageSession, refreshErr.Error())
				_ = s.Channels.SetLastError(c.ID, refreshErr.Error())
				return nil, refreshErr
			} else if ok {
				return refreshed, nil
			}
			msg := "token 校验失败：" + err.Error()
			if connector.IsUnauthorized(err) {
				msg = "token 已失效，请重新粘贴凭据：" + err.Error()
			}
			progress.Fail(ctx, progress.StageSession, msg)
			_ = s.Channels.SetLastError(c.ID, msg)
			return nil, errors.New(msg)
		}
		_ = s.Channels.SetLastError(c.ID, "")
		progress.OK(ctx, progress.StageSession, "token 有效，跳过登录")
		return session, nil
	}
	release, err := s.acquireSessionGate(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	defer release()

	saved, err := s.AuthSessions.FindByChannel(c.ID)
	if err != nil {
		return nil, err
	}
	if saved != nil {
		session, err := s.decryptSession(saved)
		if err != nil {
			return nil, err
		}
		if saved.ExpiresAt != nil && time.Until(*saved.ExpiresAt) > SessionRefreshThreshold {
			// 轻量校验现有 session，不通过则继续尝试 refresh_token / 重新登录。
			progress.Start(ctx, progress.StageSession, "校验已有会话…")
			if err := conn.CheckAuth(ctx, resolved, session); err == nil {
				progress.OK(ctx, progress.StageSession, "复用现有会话")
				return session, nil
			}
			progress.OK(ctx, progress.StageSession, "会话校验失败，尝试刷新")
		}
		if refreshed, ok, err := s.refreshStoredSession(ctx, c, resolved, conn, session); err != nil {
			return nil, err
		} else if ok {
			return refreshed, nil
		}
	}
	return s.login(ctx, c, resolved, conn)
}

// acquireSessionGate prevents concurrent scans from purchasing duplicate captcha
// solutions for the same channel. Waiting remains cancelable through ctx.
func (s *Service) acquireSessionGate(ctx context.Context, channelID uint) (func(), error) {
	s.sessionGateMu.Lock()
	if s.sessionGates == nil {
		s.sessionGates = make(map[uint]chan struct{})
	}
	gate := s.sessionGates[channelID]
	if gate == nil {
		gate = make(chan struct{}, 1)
		s.sessionGates[channelID] = gate
	}
	s.sessionGateMu.Unlock()
	select {
	case gate <- struct{}{}:
		return func() { <-gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) refreshStoredSession(
	ctx context.Context,
	c *storage.Channel,
	resolved *connector.Channel,
	conn connector.Connector,
	session *connector.AuthSession,
) (*connector.AuthSession, bool, error) {
	if strings.TrimSpace(session.RefreshToken) == "" {
		return nil, false, nil
	}
	progress.Start(ctx, progress.StageSession, "使用 refresh_token 刷新会话…")
	refreshed, err := refreshSession(ctx, resolved, conn, session)
	if err != nil {
		progress.OK(ctx, progress.StageSession, "刷新失败，重新登录")
		return nil, false, nil
	}
	if err := s.persistSession(c.ID, refreshed); err != nil {
		progress.Fail(ctx, progress.StageSession, err.Error())
		return nil, false, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	progress.OK(ctx, progress.StageSession, "会话刷新成功")
	return refreshed, true, nil
}

func (s *Service) refreshProvidedTokenSession(
	ctx context.Context,
	c *storage.Channel,
	resolved *connector.Channel,
	conn connector.Connector,
	session *connector.AuthSession,
) (*connector.AuthSession, bool, error) {
	if strings.TrimSpace(session.RefreshToken) == "" {
		return nil, false, nil
	}
	progress.Start(ctx, progress.StageSession, "使用 refresh_token 刷新 token…")
	refreshed, err := refreshSession(ctx, resolved, conn, session)
	if err != nil {
		return nil, false, err
	}
	if err := conn.CheckAuth(ctx, resolved, refreshed); err != nil {
		return nil, false, fmt.Errorf("刷新后的 token 校验失败：%w", err)
	}
	if err := s.persistTokenCredential(c, refreshed); err != nil {
		return nil, false, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	progress.OK(ctx, progress.StageSession, "token 刷新成功")
	return refreshed, true, nil
}

func refreshSession(
	ctx context.Context,
	resolved *connector.Channel,
	conn connector.Connector,
	session *connector.AuthSession,
) (*connector.AuthSession, error) {
	refresher, ok := conn.(connector.SessionRefresher)
	if !ok {
		return nil, errors.New("connector does not support refresh_token")
	}
	refreshed, err := refresher.RefreshSession(ctx, resolved, session)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(refreshed.AccessToken) == "" {
		return nil, errors.New("refresh token returned empty access_token")
	}
	if strings.TrimSpace(refreshed.RefreshToken) == "" {
		refreshed.RefreshToken = session.RefreshToken
	}
	return refreshed, nil
}

func (s *Service) persistTokenCredential(c *storage.Channel, session *connector.AuthSession) error {
	switch c.Type {
	case storage.ChannelTypeSub2API:
		cred := Sub2APITokenCredential{
			AccessToken:  strings.TrimSpace(session.AccessToken),
			RefreshToken: strings.TrimSpace(session.RefreshToken),
		}
		if cred.AccessToken == "" {
			return errors.New("Sub2API token 模式需要 access_token")
		}
		raw, err := json.Marshal(cred)
		if err != nil {
			return fmt.Errorf("marshal sub2api token credential: %w", err)
		}
		enc, err := s.Cipher.Encrypt(string(raw))
		if err != nil {
			return fmt.Errorf("encrypt token credential: %w", err)
		}
		c.PasswordCipher = enc
		return s.Channels.Update(c)
	default:
		return fmt.Errorf("%s token 模式不支持 refresh_token", c.Type)
	}
}

func (s *Service) login(
	ctx context.Context,
	c *storage.Channel,
	resolved *connector.Channel,
	conn connector.Connector,
) (*connector.AuthSession, error) {
	if err := s.prepareTurnstile(ctx, c, resolved, conn); err != nil {
		return nil, err
	}
	progress.Start(ctx, progress.StageLogin, "登录上游…")
	started := time.Now()
	session, err := conn.Login(ctx, resolved)
	verifiedInBrowser := false
	if err != nil && c.Type == storage.ChannelTypeSub2API && isTencentCaptchaVerificationError(err) {
		progress.Start(ctx, progress.StageCaptcha, "腾讯验证码校验失败，调用打码平台…")
		if captchaErr := s.prepareTencentCaptcha(ctx, c, resolved, conn); captchaErr != nil {
			err = fmt.Errorf("%w; solve Tencent captcha: %v", err, captchaErr)
			progress.Fail(ctx, progress.StageCaptcha, captchaErr.Error())
		} else {
			progress.OK(ctx, progress.StageCaptcha, "腾讯验证码打码完成，重试登录")
			session, err = conn.Login(ctx, resolved)
		}
	}
	if err != nil && c.Type == storage.ChannelTypeSub2API && isCloudflareAccessError(err) {
		progress.Start(ctx, progress.StageLogin, "登录接口被 Cloudflare 拦截，切换 Windows Chrome…")
		// LoginWindowsChrome 需独占全局浏览器租约；先释放本作用域可能持有的回退会话。
		s.releaseBrowserFallbackSession(conn)
		session, err = s.loginWithWindowsChrome(ctx, c, resolved, conn)
		verifiedInBrowser = err == nil
	}
	if err == nil {
		if verifiedInBrowser {
			progress.OK(ctx, progress.StageSession, "Windows Chrome 登录会话有效")
		} else {
			progress.Start(ctx, progress.StageSession, "验证登录会话…")
			if checkErr := conn.CheckAuth(ctx, resolved, session); checkErr != nil {
				err = fmt.Errorf("登录后鉴权失败：%w", checkErr)
				progress.Fail(ctx, progress.StageSession, err.Error())
			} else {
				progress.OK(ctx, progress.StageSession, "登录会话有效")
			}
		}
	}
	finished := time.Now()
	_ = s.MonitorLogs.Append(&storage.MonitorLog{
		ChannelID:    c.ID,
		Job:          storage.MonitorJobLogin,
		Success:      err == nil,
		ErrorMessage: errString(err),
		StartedAt:    started,
		FinishedAt:   finished,
	})
	if err != nil {
		progress.Fail(ctx, progress.StageLogin, err.Error())
		_ = s.AuthSessions.Delete(c.ID)
		_ = s.Channels.SetLastError(c.ID, err.Error())
		return nil, err
	}
	if err := s.persistSession(c.ID, session); err != nil {
		progress.Fail(ctx, progress.StageLogin, err.Error())
		return nil, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	progress.OK(ctx, progress.StageLogin, "登录成功")
	return session, nil
}

func isTencentCaptchaVerificationError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "tencent captcha verification failed")
}

func (s *Service) prepareTencentCaptcha(
	ctx context.Context,
	c *storage.Channel,
	resolved *connector.Channel,
	conn connector.Connector,
) error {
	if c.CaptchaConfigID == nil {
		return errors.New("未绑定支持腾讯验证码的打码配置")
	}
	settings, ok := conn.(connector.TencentCaptchaSettingsGetter)
	if !ok {
		return errors.New("connector does not expose Tencent captcha settings")
	}
	appID, err := settings.GetTencentCaptchaAppID(ctx, resolved)
	if err != nil {
		return err
	}
	if appID == "" {
		return errors.New("上游未返回 Tencent captcha app ID")
	}
	solution, err := s.solveTencentCaptcha(ctx, *c.CaptchaConfigID, appID, resolved.APIURL()+"/login")
	if err != nil {
		return err
	}
	if resolved.LoginExtraParams == nil {
		resolved.LoginExtraParams = make(map[string]any)
	}
	resolved.LoginExtraParams["tencent_captcha_ticket"] = solution.Ticket
	resolved.LoginExtraParams["tencent_captcha_randstr"] = solution.RandStr
	return nil
}

func (s *Service) solveTencentCaptcha(ctx context.Context, captchaID uint, appID, pageURL string) (*captcha.TencentSolution, error) {
	cfg, err := s.Captchas.FindByID(captchaID)
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		return nil, errors.New("captcha config disabled")
	}
	apiKey, err := s.Cipher.Decrypt(cfg.APIKeyCipher)
	if err != nil {
		return nil, err
	}
	proxyURL := ""
	if cfg.ProxyEnabled {
		proxyURL, err = s.proxyURL()
		if err != nil {
			return nil, err
		}
	}
	provider, err := captcha.BuildWithProxy(cfg, apiKey, proxyURL)
	if err != nil {
		return nil, err
	}
	tencentProvider, ok := provider.(captcha.TencentProvider)
	if !ok {
		return nil, fmt.Errorf("captcha provider %s does not support Tencent captcha", cfg.Type)
	}
	return tencentProvider.SolveTencent(ctx, appID, pageURL)
}

func (s *Service) loginWithWindowsChrome(
	ctx context.Context,
	c *storage.Channel,
	resolved *connector.Channel,
	conn connector.Connector,
) (*connector.AuthSession, error) {
	result, err := captcha.LoginWindowsChrome(ctx, captcha.BootstrapRequest{
		SiteURL:     resolved.APIURL(),
		SettingsURL: publicSettingsURL(resolved.Type, resolved.APIURL()),
		ProxyURL:    strings.TrimSpace(resolved.ProxyURL),
		Timeout:     120 * time.Second,
	}, captcha.WindowsChromeLoginInput{
		Email:          resolved.Username,
		Password:       resolved.Password,
		Extra:          resolved.LoginExtraParams,
		TurnstileToken: resolved.TurnstileToken,
	})
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(result.AccessToken) == "" {
		return nil, errors.New("Windows Chrome login returned empty access_token")
	}
	if setter, ok := conn.(connector.BrowserSessionSetter); ok {
		setter.SetBrowserSession(result.UserAgent, result.Cookies)
	}
	expires := time.Now().Add(time.Duration(result.ExpiresIn) * time.Second)
	if result.ExpiresIn <= 0 {
		expires = time.Now().Add(time.Hour)
	}
	return &connector.AuthSession{
		AccessToken:  strings.TrimSpace(result.AccessToken),
		RefreshToken: strings.TrimSpace(result.RefreshToken),
		Cookie:       strings.TrimSpace(result.Cookies),
		ExpiresAt:    expires,
	}, nil
}

func (s *Service) persistSession(channelID uint, session *connector.AuthSession) error {
	acc, err := s.Cipher.Encrypt(session.AccessToken)
	if err != nil {
		return fmt.Errorf("encrypt access token: %w", err)
	}
	refresh, err := s.Cipher.Encrypt(session.RefreshToken)
	if err != nil {
		return fmt.Errorf("encrypt refresh token: %w", err)
	}
	cookie, err := s.Cipher.Encrypt(session.Cookie)
	if err != nil {
		return fmt.Errorf("encrypt cookie: %w", err)
	}
	csrf, err := s.Cipher.Encrypt(session.CSRFToken)
	if err != nil {
		return fmt.Errorf("encrypt csrf: %w", err)
	}
	now := time.Now()
	expires := session.ExpiresAt
	return s.AuthSessions.Upsert(&storage.AuthSession{
		ChannelID:          channelID,
		UserID:             session.UserID,
		AccessTokenCipher:  acc,
		RefreshTokenCipher: refresh,
		CookieCipher:       cookie,
		CSRFTokenCipher:    csrf,
		ExpiresAt:          &expires,
		LastLoginAt:        &now,
	})
}

func (s *Service) decryptSession(saved *storage.AuthSession) (*connector.AuthSession, error) {
	acc, err := s.Cipher.Decrypt(saved.AccessTokenCipher)
	if err != nil {
		return nil, fmt.Errorf("decrypt access token: %w", err)
	}
	refresh, err := s.Cipher.Decrypt(saved.RefreshTokenCipher)
	if err != nil {
		return nil, fmt.Errorf("decrypt refresh token: %w", err)
	}
	cookie, err := s.Cipher.Decrypt(saved.CookieCipher)
	if err != nil {
		return nil, fmt.Errorf("decrypt cookie: %w", err)
	}
	csrf, err := s.Cipher.Decrypt(saved.CSRFTokenCipher)
	if err != nil {
		return nil, fmt.Errorf("decrypt csrf: %w", err)
	}
	expires := time.Time{}
	if saved.ExpiresAt != nil {
		expires = *saved.ExpiresAt
	}
	return &connector.AuthSession{
		UserID:       saved.UserID,
		AccessToken:  acc,
		RefreshToken: refresh,
		Cookie:       cookie,
		CSRFToken:    csrf,
		ExpiresAt:    expires,
	}, nil
}

// TestLogin 手动测试登录：
//   - password 模式：复用 login() 的完整流程（打码 → 登录 → 持久化）
//   - token 模式：直接走 EnsureSession，等同于检查 CheckAuth 是否通过
func (s *Service) TestLogin(ctx context.Context, channelID uint) error {
	c, err := s.Channels.FindByID(channelID)
	if err != nil {
		return err
	}
	resolved, err := s.Resolve(ctx, c)
	if err != nil {
		return err
	}
	conn, err := connector.For(connector.ChannelType(c.Type))
	if err != nil {
		return err
	}
	// 会话作用域配置：作用域内的 Cloudflare 回退复用同一浏览器会话，而不是每个
	// HTTP 重试都整开整关一次 Chrome。cleanup 立即 defer，任何返回/panic 路径
	// 都会释放浏览器租约。
	cleanup := s.ConfigureConnector(conn, resolved)
	defer cleanup()
	if c.CredentialMode == storage.CredentialModeToken {
		_, err = s.EnsureSession(ctx, c, resolved, conn)
		return err
	}
	_, err = s.login(ctx, c, resolved, conn)
	return err
}

func (s *Service) RedeemCode(ctx context.Context, channelID uint, code string) (*connector.RedeemResult, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, errors.New("兑换码不能为空")
	}

	c, err := s.Channels.FindByID(channelID)
	if err != nil {
		return nil, err
	}
	resolved, err := s.Resolve(ctx, c)
	if err != nil {
		return nil, err
	}
	conn, err := connector.For(connector.ChannelType(c.Type))
	if err != nil {
		return nil, err
	}
	// 会话作用域配置（见 TestLogin 处说明），cleanup 覆盖全部返回路径。
	cleanup := s.ConfigureConnector(conn, resolved)
	defer cleanup()
	session, err := s.EnsureSession(ctx, c, resolved, conn)
	if err != nil {
		return nil, err
	}

	result, err := conn.RedeemCode(ctx, resolved, session, code)
	if err != nil {
		return nil, err
	}
	_ = s.Channels.SetLastError(c.ID, "")

	if result != nil && result.NewBalance != nil {
		sampledAt := time.Now()
		_ = s.Channels.UpdateBalance(c.ID, *result.NewBalance, &sampledAt, "")
		if s.Rates != nil {
			_ = s.Rates.AppendBalance(&storage.BalanceSnapshot{
				ChannelID: c.ID,
				Balance:   *result.NewBalance,
				SampledAt: sampledAt,
			})
		}
		return result, nil
	}

	if result != nil && result.Type == "balance" && s.Rates != nil {
		bal, balErr := conn.GetBalance(ctx, resolved, session)
		if balErr == nil && bal != nil {
			sampledAt := bal.SampledAt
			if sampledAt.IsZero() {
				sampledAt = time.Now()
			}
			_ = s.Channels.UpdateBalance(c.ID, bal.Balance, &sampledAt, "")
			if s.Rates != nil {
				_ = s.Rates.AppendBalance(&storage.BalanceSnapshot{
					ChannelID: c.ID,
					Balance:   bal.Balance,
					SampledAt: sampledAt,
				})
			}
			result.NewBalance = &bal.Balance
		}
	}

	return result, nil
}

func (s *Service) GetRechargeInfo(ctx context.Context, channelID uint) (*connector.RechargeInfo, error) {
	c, err := s.Channels.FindByID(channelID)
	if err != nil {
		return nil, err
	}
	resolved, err := s.Resolve(ctx, c)
	if err != nil {
		return nil, err
	}
	conn, err := connector.For(connector.ChannelType(c.Type))
	if err != nil {
		return nil, err
	}
	// 会话作用域配置（见 TestLogin 处说明），cleanup 覆盖全部返回路径。
	cleanup := s.ConfigureConnector(conn, resolved)
	defer cleanup()
	session, err := s.EnsureSession(ctx, c, resolved, conn)
	if err != nil {
		return nil, err
	}
	info, err := conn.GetRechargeInfo(ctx, resolved, session)
	if err != nil {
		return nil, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	return info, nil
}

func (s *Service) CreateRecharge(ctx context.Context, channelID uint, req connector.RechargeRequest) (*connector.RechargeLaunch, error) {
	c, err := s.Channels.FindByID(channelID)
	if err != nil {
		return nil, err
	}
	resolved, err := s.Resolve(ctx, c)
	if err != nil {
		return nil, err
	}
	conn, err := connector.For(connector.ChannelType(c.Type))
	if err != nil {
		return nil, err
	}
	// 会话作用域配置（见 TestLogin 处说明），cleanup 覆盖全部返回路径。
	cleanup := s.ConfigureConnector(conn, resolved)
	defer cleanup()
	session, err := s.EnsureSession(ctx, c, resolved, conn)
	if err != nil {
		return nil, err
	}
	launch, err := conn.CreateRecharge(ctx, resolved, session, req)
	if err != nil {
		return nil, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	return launch, nil
}

func (s *Service) GetSubscriptionInfo(ctx context.Context, channelID uint) (*connector.SubscriptionInfo, error) {
	c, resolved, conn, session, cleanup, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if c.Type != storage.ChannelTypeSub2API {
		return nil, errors.New("仅 Sub2API 支持订阅购买")
	}
	info, err := conn.GetSubscriptionInfo(ctx, resolved, session)
	if err != nil {
		return nil, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	return info, nil
}

func (s *Service) CreateSubscription(ctx context.Context, channelID uint, req connector.SubscriptionRequest) (*connector.SubscriptionLaunch, error) {
	req.PlanID = strings.TrimSpace(req.PlanID)
	req.PaymentMethod = strings.TrimSpace(req.PaymentMethod)
	if req.PlanID == "" {
		return nil, errors.New("请选择订阅套餐")
	}
	if req.PaymentMethod == "" {
		return nil, errors.New("请选择支付方式")
	}
	c, resolved, conn, session, cleanup, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if c.Type != storage.ChannelTypeSub2API {
		return nil, errors.New("仅 Sub2API 支持订阅购买")
	}
	launch, err := conn.CreateSubscription(ctx, resolved, session, req)
	if err != nil {
		return nil, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	return launch, nil
}

func (s *Service) GetSubscriptionUsage(ctx context.Context, channelID uint) (*connector.SubscriptionUsageInfo, error) {
	c, resolved, conn, session, cleanup, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if c.Type != storage.ChannelTypeSub2API {
		return nil, errors.New("仅 Sub2API 支持订阅用量")
	}
	info, err := conn.GetSubscriptionUsage(ctx, resolved, session)
	if err != nil {
		return nil, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	// 顺手落缓存：首页瓦片读缓存即可展示，避免每次挂载都实时打上游。
	if data, err := json.Marshal(info); err == nil {
		_ = s.Channels.SetSubscriptionUsage(c.ID, string(data), time.Now())
	}
	return info, nil
}

// GetUpstreamMonitors 读取上游站点自己维护的监控结果，不主动调用模型探活。
func (s *Service) GetUpstreamMonitors(ctx context.Context, channelID uint) (*connector.UpstreamMonitorInfo, error) {
	c, resolved, conn, session, cleanup, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	reader, ok := conn.(connector.UpstreamMonitorReader)
	if !ok {
		return nil, fmt.Errorf("%s 暂未提供可读取的渠道监控接口", c.Type)
	}
	return reader.GetUpstreamMonitors(ctx, resolved, session)
}

func (s *Service) ListAPIKeys(ctx context.Context, channelID uint, query connector.APIKeyQuery) (*connector.APIKeyPage, error) {
	c, resolved, conn, session, cleanup, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	page, err := conn.ListAPIKeys(ctx, resolved, session, query)
	if err != nil {
		return nil, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	return page, nil
}

func (s *Service) ListAPIKeyGroups(ctx context.Context, channelID uint) ([]connector.APIKeyGroup, error) {
	c, resolved, conn, session, cleanup, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	groups, err := conn.ListAPIKeyGroups(ctx, resolved, session)
	if err != nil {
		return nil, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	return groups, nil
}

func (s *Service) CreateAPIKey(ctx context.Context, channelID uint, req connector.APIKeyCreateRequest) (*connector.APIKey, error) {
	c, resolved, conn, session, cleanup, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	key, err := conn.CreateAPIKey(ctx, resolved, session, req)
	if err != nil {
		return nil, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	return key, nil
}

func (s *Service) UpdateAPIKey(ctx context.Context, channelID uint, keyID int64, req connector.APIKeyUpdateRequest) (*connector.APIKey, error) {
	c, resolved, conn, session, cleanup, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	key, err := conn.UpdateAPIKey(ctx, resolved, session, keyID, req)
	if err != nil {
		return nil, err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	return key, nil
}

func (s *Service) DeleteAPIKey(ctx context.Context, channelID uint, keyID int64) error {
	c, resolved, conn, session, cleanup, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := conn.DeleteAPIKey(ctx, resolved, session, keyID); err != nil {
		return err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	return nil
}

func (s *Service) RevealAPIKey(ctx context.Context, channelID uint, keyID int64) (string, error) {
	c, resolved, conn, session, cleanup, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return "", err
	}
	defer cleanup()
	key, err := conn.RevealAPIKey(ctx, resolved, session, keyID)
	if err != nil {
		return "", err
	}
	_ = s.Channels.SetLastError(c.ID, "")
	return key, nil
}

// prepareConnectorCall 一次性完成渠道解析、连接器会话作用域配置与会话确保。
// 成功时返回 cleanup，调用方必须在所有路径上执行（作用域内的 Cloudflare 回退
// 会话可能持有全局浏览器租约，泄漏会阻塞进程内所有后续桥接调用）。
func (s *Service) prepareConnectorCall(ctx context.Context, channelID uint) (*storage.Channel, *connector.Channel, connector.Connector, *connector.AuthSession, func(), error) {
	c, err := s.Channels.FindByID(channelID)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	resolved, err := s.Resolve(ctx, c)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	conn, err := connector.For(connector.ChannelType(c.Type))
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	cleanup := s.ConfigureConnector(conn, resolved)
	// EnsureSession 可能经浏览器回退占用全局浏览器租约，panic 时也必须 cleanup，
	// 否则会话泄漏会永久阻塞后续桥接调用；成功路径改由调用方 defer cleanup()。
	// （与 monitor/service.go 的 prepare 相同的 prepared 标记模式。）
	prepared := false
	defer func() {
		if !prepared {
			cleanup()
		}
	}()
	session, err := s.EnsureSession(ctx, c, resolved, conn)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	prepared = true
	return c, resolved, conn, session, cleanup, nil
}

// OpenAPIKeyScope 打开一个 API Key 操作作用域：一次性完成渠道解析、连接器配置与
// 会话确保（仅一次 CheckAuth），作用域内的各操作复用同一连接器实例与会话，也因此
// 复用同一 HTTP 客户端的底层连接。供 syncer 等需要对同一渠道连续做多个 API Key
// 操作的调用方使用。成功时调用方必须在所有路径上执行返回的 cleanup。
func (s *Service) OpenAPIKeyScope(ctx context.Context, channelID uint) (connector.APIKeyScope, func(), error) {
	c, resolved, conn, session, cleanup, err := s.prepareConnectorCall(ctx, channelID)
	if err != nil {
		return nil, nil, err
	}
	return &apiKeyScope{svc: s, c: c, resolved: resolved, conn: conn, session: session}, cleanup, nil
}

// apiKeyScope connector.APIKeyScope 的实现；各方法与同名的按渠道 ID 包装方法
// 行为一致（含成功后清空渠道错误状态），只是不再按操作重复准备连接器。
type apiKeyScope struct {
	svc      *Service
	c        *storage.Channel
	resolved *connector.Channel
	conn     connector.Connector
	session  *connector.AuthSession
}

func (a *apiKeyScope) ListAPIKeys(ctx context.Context, query connector.APIKeyQuery) (*connector.APIKeyPage, error) {
	page, err := a.conn.ListAPIKeys(ctx, a.resolved, a.session, query)
	if err != nil {
		return nil, err
	}
	_ = a.svc.Channels.SetLastError(a.c.ID, "")
	return page, nil
}

func (a *apiKeyScope) ListAPIKeyGroups(ctx context.Context) ([]connector.APIKeyGroup, error) {
	groups, err := a.conn.ListAPIKeyGroups(ctx, a.resolved, a.session)
	if err != nil {
		return nil, err
	}
	_ = a.svc.Channels.SetLastError(a.c.ID, "")
	return groups, nil
}

func (a *apiKeyScope) CreateAPIKey(ctx context.Context, req connector.APIKeyCreateRequest) (*connector.APIKey, error) {
	key, err := a.conn.CreateAPIKey(ctx, a.resolved, a.session, req)
	if err != nil {
		return nil, err
	}
	_ = a.svc.Channels.SetLastError(a.c.ID, "")
	return key, nil
}

func (a *apiKeyScope) UpdateAPIKey(ctx context.Context, id int64, req connector.APIKeyUpdateRequest) (*connector.APIKey, error) {
	key, err := a.conn.UpdateAPIKey(ctx, a.resolved, a.session, id, req)
	if err != nil {
		return nil, err
	}
	_ = a.svc.Channels.SetLastError(a.c.ID, "")
	return key, nil
}

func (a *apiKeyScope) RevealAPIKey(ctx context.Context, id int64) (string, error) {
	key, err := a.conn.RevealAPIKey(ctx, a.resolved, a.session, id)
	if err != nil {
		return "", err
	}
	_ = a.svc.Channels.SetLastError(a.c.ID, "")
	return key, nil
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
