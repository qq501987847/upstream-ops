// Package sub2api 实现 sub2api 风格上游站点的 connector，参考 docs/USER_BALANCE_GROUP_RATE_AUTH_API_CN-sub2api.md。
package sub2api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/go-resty/resty/v2"
)

func init() {
	connector.Register(connector.TypeSub2API, func() connector.Connector { return New() })
}

type Client struct {
	http                   *resty.Client
	browserRequestFallback connector.BrowserRequestFunc
	cloudflareRetryDelay   time.Duration

	// —— 共享 Transport 组合键 ——
	// Transport 取自 connector 包的共享池（按 (代理, 跳过证书校验) 组合共享，
	// 池内实例只读），这里记录本实例当前生效的组合：SetProxy 与
	// SetTLSInsecureSkipVerify 任一被调用时按最新组合整体换用对应池内实例，
	// 绝不通过 resty 的 SetProxy / TLS 接口原地修改共享 Transport。
	proxyURL              string
	tlsInsecure           bool
	responseHeaderTimeout time.Duration

	// —— 实例内请求缓存 ——
	// connector.For 每次都返回全新实例（monitor.prepare / channel 各入口均按次创建），
	// 实例只存活一次采集或一次 API 调用，缓存不会跨周期变陈旧，也不会跨渠道复用。
	// 同一采集周期内 CheckAuth / GetBalance 重复拉 /api/v1/auth/me，
	// GetBalance / GetCosts 又各自拉一次 /api/v1/payment/checkout-info，按凭据记忆化去重。
	cacheMu       sync.Mutex
	meCache       map[string][]byte // /api/v1/auth/me 的 data，按“站点+凭据”缓存
	checkoutCache map[string][]byte // /api/v1/payment/checkout-info 的 data，按“站点+凭据”缓存
}

func (c *Client) SetBrowserRequestFallback(fallback connector.BrowserRequestFunc) {
	c.browserRequestFallback = fallback
}

func New() *Client {
	c := resty.New().
		SetTimeout(30*time.Second).
		SetHeader("User-Agent", "upstream-ops/0.1").
		SetHeader("Accept", "application/json")
	// 默认组合（无代理、正常校验证书）也走共享池，替换 resty.New() 自建的
	// 一次性 Transport，让每周期新建的短命客户端之间复用 TCP/TLS 连接。
	client := &Client{
		http:                  c,
		cloudflareRetryDelay:  500 * time.Millisecond,
		responseHeaderTimeout: 15 * time.Second,
	}
	client.applySharedTransport()
	return client
}

func (c *Client) SetProxy(proxyURL string) {
	if strings.TrimSpace(proxyURL) == "" {
		return
	}
	transport, err := connector.SharedProxyTransportWithResponseHeaderTimeout(proxyURL, c.tlsInsecure, c.responseHeaderTimeout)
	if err != nil {
		// 对齐 resty.SetProxy 对非法代理地址的处理：记录错误并保持现有 Transport。
		slog.Error("sub2api: 代理地址无效，忽略代理设置", "proxy", proxyURL, "err", err)
		return
	}
	c.proxyURL = proxyURL
	c.http.SetTransport(transport)
}

func (c *Client) SetHTTPConfig(cfg connector.HTTPConfig) {
	if cfg.Timeout > 0 {
		c.http.SetTimeout(cfg.Timeout)
		c.responseHeaderTimeout = cfg.Timeout
		c.applySharedTransport()
	}
	if strings.TrimSpace(cfg.UserAgent) != "" {
		c.http.SetHeader("User-Agent", cfg.UserAgent)
	}
}

func (c *Client) SetBrowserSession(userAgent, cookieHeader string) {
	if ua := strings.TrimSpace(userAgent); ua != "" {
		c.http.SetHeader("User-Agent", ua)
	}
	if cookie := strings.TrimSpace(cookieHeader); cookie != "" {
		c.http.SetHeader("Cookie", cookie)
	}
}

func (c *Client) SetTLSInsecureSkipVerify(skip bool) {
	transport, err := connector.SharedProxyTransportWithResponseHeaderTimeout(c.proxyURL, skip, c.responseHeaderTimeout)
	if err != nil {
		// c.proxyURL 要么为空要么已在 SetProxy 中校验通过，理论上不会到这里；防御性记录。
		slog.Error("sub2api: 获取共享 transport 失败", "proxy", c.proxyURL, "err", err)
		return
	}
	c.tlsInsecure = skip
	c.http.SetTransport(transport)
}

func (c *Client) applySharedTransport() {
	transport, err := connector.SharedProxyTransportWithResponseHeaderTimeout(c.proxyURL, c.tlsInsecure, c.responseHeaderTimeout)
	if err != nil {
		slog.Error("sub2api: 获取共享 transport 失败", "proxy", c.proxyURL, "err", err)
		return
	}
	c.http.SetTransport(transport)
}

// sub2Resp sub2api 统一响应外壳：{ code, message, data }。code 0 = 成功。
type sub2Resp struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (c *Client) GetTurnstileSiteKey(ctx context.Context, ch *connector.Channel) (string, error) {
	body, err := c.getJSON(ctx, ch.APIURL()+"/api/v1/settings/public", nil)
	if err != nil {
		return "", fmt.Errorf("sub2api public settings: %w", err)
	}
	var settings struct {
		TurnstileEnabled bool   `json:"turnstile_enabled"`
		TurnstileSiteKey string `json:"turnstile_site_key"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		return "", fmt.Errorf("sub2api public settings decode: %w", err)
	}
	if !settings.TurnstileEnabled {
		return "", nil
	}
	return settings.TurnstileSiteKey, nil
}

func (c *Client) GetTencentCaptchaAppID(ctx context.Context, ch *connector.Channel) (string, error) {
	body, err := c.getJSON(ctx, ch.APIURL()+"/api/v1/settings/public", nil)
	if err != nil {
		return "", fmt.Errorf("sub2api public settings: %w", err)
	}
	var settings struct {
		Enabled bool   `json:"tencent_captcha_enabled"`
		AppID   string `json:"tencent_captcha_app_id"`
	}
	if err := json.Unmarshal(body, &settings); err != nil {
		return "", fmt.Errorf("sub2api public settings decode: %w", err)
	}
	if !settings.Enabled {
		return "", nil
	}
	return strings.TrimSpace(settings.AppID), nil
}

func (c *Client) Login(ctx context.Context, ch *connector.Channel) (*connector.AuthSession, error) {
	site := ch.APIURL()
	body := map[string]any{
		"email":    ch.Username,
		"password": ch.Password,
	}
	for k, v := range ch.LoginExtraParams {
		body[k] = v
	}
	if ch.TurnstileToken != "" {
		body["turnstile_token"] = ch.TurnstileToken
	}

	resp, err := c.http.R().
		SetContext(ctx).
		SetHeader("Content-Type", "application/json").
		SetBody(body).
		Post(site + "/api/v1/auth/login")
	if err != nil {
		return nil, fmt.Errorf("sub2api login http: %w", err)
	}
	if resp.IsError() {
		return nil, fmt.Errorf("sub2api login: %w", connector.HTTPStatusError(resp.StatusCode(), resp.Body()))
	}
	var wrapped sub2Resp
	if err := json.Unmarshal(resp.Body(), &wrapped); err != nil {
		return nil, fmt.Errorf("sub2api login decode: %w", err)
	}
	if wrapped.Code != 0 {
		return nil, fmt.Errorf("sub2api login: %s", wrapped.Message)
	}

	var data struct {
		Requires2FA  bool   `json:"requires_2fa"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(wrapped.Data, &data); err != nil {
		return nil, fmt.Errorf("sub2api login data: %w", err)
	}
	if data.Requires2FA {
		return nil, errors.New("sub2api account requires 2FA; please disable it for monitoring accounts")
	}
	if data.AccessToken == "" {
		return nil, errors.New("sub2api login: empty access_token")
	}

	expires := time.Now().Add(time.Duration(data.ExpiresIn) * time.Second)
	if data.ExpiresIn <= 0 {
		expires = time.Now().Add(time.Hour)
	}
	return &connector.AuthSession{
		AccessToken:  data.AccessToken,
		RefreshToken: data.RefreshToken,
		ExpiresAt:    expires,
	}, nil
}

func (c *Client) RefreshSession(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) (*connector.AuthSession, error) {
	if session == nil || strings.TrimSpace(session.RefreshToken) == "" {
		return nil, errors.New("missing sub2api refresh_token")
	}
	site := ch.APIURL()
	refreshURL := site + "/api/v1/auth/refresh"
	requestBody := map[string]string{"refresh_token": strings.TrimSpace(session.RefreshToken)}
	resp, err := c.http.R().
		SetContext(ctx).
		SetHeader("Content-Type", "application/json").
		SetBody(requestBody).
		Post(refreshURL)
	if err != nil {
		return nil, fmt.Errorf("sub2api refresh token http: %w", err)
	}
	statusCode := resp.StatusCode()
	body := resp.Body()
	if connector.IsCloudflareChallenge(statusCode, body) && c.browserRequestFallback != nil {
		browserResp, browserErr := c.browserRequestFallback(ctx, connector.BrowserHTTPRequest{
			Method:  http.MethodPost,
			URL:     refreshURL,
			Headers: map[string]string{"Content-Type": "application/json"},
			Body:    requestBody,
		})
		if browserErr != nil {
			return nil, fmt.Errorf("sub2api refresh token browser fallback: %w", browserErr)
		}
		statusCode = browserResp.StatusCode
		body = browserResp.Body
	}
	if statusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("sub2api refresh token: %w", connector.HTTPStatusError(statusCode, body))
	}
	var wrapped sub2Resp
	if err := json.Unmarshal(body, &wrapped); err != nil {
		return nil, fmt.Errorf("sub2api refresh token decode: %w", err)
	}
	if wrapped.Code != 0 {
		return nil, fmt.Errorf("sub2api refresh token: %s", wrapped.Message)
	}
	var data struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(wrapped.Data, &data); err != nil {
		return nil, fmt.Errorf("sub2api refresh token data: %w", err)
	}
	if strings.TrimSpace(data.AccessToken) == "" {
		return nil, errors.New("sub2api refresh token: empty access_token")
	}
	expires := time.Now().Add(time.Duration(data.ExpiresIn) * time.Second)
	if data.ExpiresIn <= 0 {
		expires = time.Now().Add(time.Hour)
	}
	refreshToken := strings.TrimSpace(data.RefreshToken)
	if refreshToken == "" {
		refreshToken = strings.TrimSpace(session.RefreshToken)
	}
	return &connector.AuthSession{
		AccessToken:  strings.TrimSpace(data.AccessToken),
		RefreshToken: refreshToken,
		ExpiresAt:    expires,
	}, nil
}

func (c *Client) CheckAuth(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) error {
	if session == nil || session.AccessToken == "" {
		return errors.New("missing sub2api access_token")
	}
	site := ch.APIURL()
	// CheckAuth 必须真实外呼确认 token 有效，因此不读缓存；
	// 但成功响应写穿缓存，供同实例随后的 GetBalance 复用，省一次 /api/v1/auth/me。
	body, err := c.getJSON(ctx, site+"/api/v1/auth/me", session)
	if err != nil {
		return err
	}
	c.cacheMu.Lock()
	c.storeMeCacheLocked(sub2CacheKey(site, session), body)
	c.cacheMu.Unlock()
	return nil
}

// sub2CacheKey 计算实例内缓存键：站点 + access_token。
// EnsureSession 可能在实例存活期内刷新 token（CheckAuth 失败 → 刷新 → 重试），
// 凭据一变键就变，绝不会把旧 token 的响应错配给新 session。
func sub2CacheKey(site string, session *connector.AuthSession) string {
	token := ""
	if session != nil {
		token = session.AccessToken
	}
	return site + "\x00" + token
}

// fetchMeCached 拉取 /api/v1/auth/me 的 data，同一实例同一凭据只发一次请求；
// CheckAuth 成功后会写穿缓存，GetBalance 直接复用同周期的结果。
// 持锁期间外呼：并发时只有第一个调用者真正发请求，其余等待后直接复用结果。
func (c *Client) fetchMeCached(ctx context.Context, site string, session *connector.AuthSession) ([]byte, error) {
	key := sub2CacheKey(site, session)
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if body, ok := c.meCache[key]; ok {
		return body, nil
	}
	body, err := c.getJSON(ctx, site+"/api/v1/auth/me", session)
	if err != nil {
		// 失败不缓存：下一个调用方重新尝试，避免把一次抖动固化成整个周期的失败。
		return nil, err
	}
	c.storeMeCacheLocked(key, body)
	return body, nil
}

// storeMeCacheLocked 写入 /api/v1/auth/me 缓存，调用方必须已持有 cacheMu。
func (c *Client) storeMeCacheLocked(key string, body []byte) {
	if c.meCache == nil {
		c.meCache = map[string][]byte{}
	}
	c.meCache[key] = body
}

// invalidateMeCache 在余额被修改（如兑换成功）后清空 /api/v1/auth/me 缓存，
// 让同实例随后的 GetBalance（channel.RedeemCode 会立即回读余额）拿到变更后的余额。
func (c *Client) invalidateMeCache() {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	c.meCache = nil
}

// fetchCheckoutInfoCached 拉取 /api/v1/payment/checkout-info 的 data，
// 同一实例同一凭据只发一次请求：充值倍率属于站点配置，
// GetBalance / GetCosts 同一周期内各自查一次纯属浪费。
func (c *Client) fetchCheckoutInfoCached(ctx context.Context, site string, session *connector.AuthSession) ([]byte, error) {
	key := sub2CacheKey(site, session)
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if body, ok := c.checkoutCache[key]; ok {
		return body, nil
	}
	body, err := c.getJSON(ctx, site+"/api/v1/payment/checkout-info", session)
	if err != nil {
		return nil, err
	}
	if c.checkoutCache == nil {
		c.checkoutCache = map[string][]byte{}
	}
	c.checkoutCache[key] = body
	return body, nil
}

func (c *Client) GetBalance(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) (*connector.BalanceResult, error) {
	// CheckAuth（EnsureSession 内）刚拉过 /api/v1/auth/me 时直接复用同实例缓存。
	body, err := c.fetchMeCached(ctx, ch.APIURL(), session)
	if err != nil {
		return nil, fmt.Errorf("sub2api me: %w", err)
	}
	var me struct {
		Balance float64 `json:"balance"`
	}
	if err := json.Unmarshal(body, &me); err != nil {
		return nil, fmt.Errorf("sub2api me decode: %w", err)
	}
	multiplier := c.rechargeMultiplier(ctx, ch, session)
	return &connector.BalanceResult{
		Balance:   connector.ApplyRechargeMultiplier(me.Balance, multiplier, ch.RechargeMultiplierMode),
		SampledAt: time.Now(),
	}, nil
}

func (c *Client) GetCosts(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) (*connector.CostResult, error) {
	body, err := c.getJSON(ctx, ch.APIURL()+"/api/v1/usage/dashboard/stats", session)
	if err != nil {
		return nil, fmt.Errorf("sub2api dashboard stats: %w", err)
	}
	var stats struct {
		TodayActualCost float64 `json:"today_actual_cost"`
		TotalActualCost float64 `json:"total_actual_cost"`
	}
	if err := json.Unmarshal(body, &stats); err != nil {
		return nil, fmt.Errorf("sub2api dashboard stats decode: %w", err)
	}
	multiplier := c.rechargeMultiplier(ctx, ch, session)
	return &connector.CostResult{
		TodayCost: connector.ApplyRechargeMultiplier(stats.TodayActualCost, multiplier, ch.RechargeMultiplierMode),
		TotalCost: connector.ApplyRechargeMultiplier(stats.TotalActualCost, multiplier, ch.RechargeMultiplierMode),
	}, nil
}

func (c *Client) rechargeMultiplier(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) *float64 {
	if ch.RechargeMultiplier != nil && *ch.RechargeMultiplier > 0 {
		return ch.RechargeMultiplier
	}
	site := ch.APIURL()
	body, err := c.fetchCheckoutInfoCached(ctx, site, session)
	if err != nil {
		// 保持优雅回退（按无倍率上报），但绝不静默：checkout-info 抖动会让余额/消费口径
		// 悄悄变化，必须留下日志痕迹。connector 未注入 logger，用进程默认 slog 兜底。
		slog.Warn("sub2api 获取充值倍率失败，本次按无倍率上报余额/消费", "site", site, "err", err)
		return nil
	}
	var raw struct {
		BalanceRechargeMultiplier float64 `json:"balance_recharge_multiplier"`
	}
	if err := json.Unmarshal(body, &raw); err != nil || raw.BalanceRechargeMultiplier <= 0 {
		return nil
	}
	return &raw.BalanceRechargeMultiplier
}

func (c *Client) GetRates(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) ([]connector.RateResult, error) {
	site := ch.APIURL()

	availBody, err := c.getJSON(ctx, site+"/api/v1/groups/available", session)
	if err != nil {
		return nil, fmt.Errorf("sub2api groups available: %w", err)
	}
	var groups []struct {
		ID             uint64  `json:"id"`
		Name           string  `json:"name"`
		Description    string  `json:"description"`
		Platform       string  `json:"platform"`
		RateMultiplier float64 `json:"rate_multiplier"`
	}
	if err := json.Unmarshal(availBody, &groups); err != nil {
		return nil, fmt.Errorf("sub2api groups available decode: %w", err)
	}

	overrides := map[string]float64{}
	if ratesBody, err := c.getJSON(ctx, site+"/api/v1/groups/rates", session); err == nil {
		_ = json.Unmarshal(ratesBody, &overrides)
	}

	out := make([]connector.RateResult, 0, len(groups))
	for _, g := range groups {
		rate := g.RateMultiplier
		if v, ok := overrides[strconv.FormatUint(g.ID, 10)]; ok {
			rate = v
		}
		out = append(out, connector.RateResult{
			GroupID:     ptrInt64(g.ID),
			ModelName:   g.Name,
			Description: g.Description,
			Platforms:   normalizePlatforms(g.Platform),
			Ratio:       rate,
		})
	}
	return out, nil
}

func normalizePlatforms(values ...string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		platform := strings.ToLower(strings.TrimSpace(value))
		switch platform {
		case "claude":
			platform = "anthropic"
		case "xai", "x.ai":
			platform = "grok"
		}
		if platform == "" {
			continue
		}
		if _, ok := seen[platform]; ok {
			continue
		}
		seen[platform] = struct{}{}
		out = append(out, platform)
	}
	return out
}

func ptrInt64(v uint64) *int64 {
	id := int64(v)
	return &id
}

func (c *Client) GetAnnouncements(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) ([]connector.AnnouncementResult, error) {
	body, err := c.getJSON(ctx, ch.APIURL()+"/api/v1/announcements", session)
	if err != nil {
		return nil, fmt.Errorf("sub2api announcements: %w", err)
	}
	var raw []struct {
		ID         int64  `json:"id"`
		Title      string `json:"title"`
		Content    string `json:"content"`
		NotifyMode string `json:"notify_mode"`
		StartsAt   string `json:"starts_at"`
		EndsAt     string `json:"ends_at"`
		CreatedAt  string `json:"created_at"`
		UpdatedAt  string `json:"updated_at"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sub2api announcements decode: %w", err)
	}
	out := make([]connector.AnnouncementResult, 0, len(raw))
	for _, a := range raw {
		if a.ID == 0 && strings.TrimSpace(a.Content) == "" && strings.TrimSpace(a.Title) == "" {
			continue
		}
		publishedAt := parseAnnouncementTime(a.StartsAt, a.CreatedAt)
		updatedAt := parseAnnouncementTime(a.UpdatedAt)
		sourceKey := strconv.FormatInt(a.ID, 10)
		if a.ID == 0 {
			sourceKey = hashAnnouncementKey(a.Title, a.Content, a.CreatedAt, a.UpdatedAt)
		}
		out = append(out, connector.AnnouncementResult{
			SourceKey:       sourceKey,
			Title:           strings.TrimSpace(a.Title),
			Content:         strings.TrimSpace(a.Content),
			Type:            strings.TrimSpace(a.NotifyMode),
			PublishedAt:     publishedAt,
			SourceUpdatedAt: updatedAt,
		})
	}
	return out, nil
}

func (c *Client) RedeemCode(ctx context.Context, ch *connector.Channel, session *connector.AuthSession, code string) (*connector.RedeemResult, error) {
	site := ch.APIURL()
	resp, err := c.http.R().
		SetContext(ctx).
		SetHeader("Content-Type", "application/json").
		SetHeader("Authorization", "Bearer "+session.AccessToken).
		SetBody(map[string]string{"code": code}).
		Post(site + "/api/v1/redeem")
	if err != nil {
		return nil, fmt.Errorf("sub2api redeem http: %w", err)
	}
	if resp.IsError() {
		return nil, fmt.Errorf("sub2api redeem: %w", connector.HTTPStatusError(resp.StatusCode(), resp.Body()))
	}
	var wrapped sub2Resp
	if err := json.Unmarshal(resp.Body(), &wrapped); err != nil {
		return nil, fmt.Errorf("sub2api redeem decode: %w", err)
	}
	if wrapped.Code != 0 {
		return nil, fmt.Errorf("sub2api redeem: %s", wrapped.Message)
	}
	// 兑换成功即余额已变，失效 /api/v1/auth/me 缓存，
	// channel.RedeemCode 随后会在同一实例上调 GetBalance 回读新余额。
	c.invalidateMeCache()

	var raw struct {
		Message        string   `json:"message"`
		Type           string   `json:"type"`
		Value          float64  `json:"value"`
		NewBalance     *float64 `json:"new_balance"`
		NewConcurrency *int     `json:"new_concurrency"`
		GroupName      *string  `json:"group_name"`
		ValidityDays   *int     `json:"validity_days"`
		Group          *struct {
			Name string `json:"name"`
		} `json:"group"`
	}
	if err := json.Unmarshal(wrapped.Data, &raw); err != nil {
		return nil, fmt.Errorf("sub2api redeem data: %w", err)
	}

	res := &connector.RedeemResult{
		Message:        raw.Message,
		Type:           raw.Type,
		Value:          raw.Value,
		NewBalance:     raw.NewBalance,
		NewConcurrency: raw.NewConcurrency,
		GroupName:      raw.GroupName,
		ValidityDays:   raw.ValidityDays,
	}
	if res.GroupName == nil && raw.Group != nil && raw.Group.Name != "" {
		name := raw.Group.Name
		res.GroupName = &name
	}
	if res.Type == "" {
		if raw.Group != nil && raw.ValidityDays != nil {
			res.Type = "subscription"
		} else if raw.NewConcurrency != nil {
			res.Type = "concurrency"
		} else {
			res.Type = "balance"
		}
	}
	if res.Message == "" {
		res.Message = "兑换成功"
	}
	if res.Type == "balance" {
		multiplier := c.rechargeMultiplier(ctx, ch, session)
		res.Value = connector.ApplyRechargeMultiplier(res.Value, multiplier, ch.RechargeMultiplierMode)
		if res.NewBalance != nil {
			balance := connector.ApplyRechargeMultiplier(*res.NewBalance, multiplier, ch.RechargeMultiplierMode)
			res.NewBalance = &balance
		}
	}
	return res, nil
}

func (c *Client) GetRechargeInfo(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) (*connector.RechargeInfo, error) {
	body, err := c.getJSON(ctx, ch.APIURL()+"/api/v1/payment/checkout-info", session)
	if err != nil {
		return nil, fmt.Errorf("sub2api checkout info: %w", err)
	}
	var raw struct {
		Methods           map[string]sub2MethodLimit `json:"methods"`
		GlobalMin         float64                    `json:"global_min"`
		GlobalMax         float64                    `json:"global_max"`
		HelpText          string                     `json:"help_text"`
		HelpImageURL      string                     `json:"help_image_url"`
		AlipayForceQRCode bool                       `json:"alipay_force_qrcode"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sub2api checkout info decode: %w", err)
	}
	methods := make([]connector.RechargeMethod, 0, 2)
	addMethod := func(visibleType, name string) {
		best, ok := pickVisibleMethodLimit(raw.Methods, visibleType)
		if !ok || (best.Available != nil && !*best.Available) {
			return
		}
		methods = append(methods, connector.RechargeMethod{
			Type:      visibleType,
			Name:      name,
			MinAmount: best.SingleMin,
			MaxAmount: best.SingleMax,
		})
	}
	addMethod("alipay", "支付宝")
	addMethod("wxpay", "微信支付")
	if len(methods) == 0 {
		return nil, errors.New("上游未配置可用的支付宝/微信支付方式")
	}
	return &connector.RechargeInfo{
		AmountLabel:       "充值金额",
		AmountStep:        0.01,
		MinAmount:         raw.GlobalMin,
		MaxAmount:         raw.GlobalMax,
		PresetAmounts:     []float64{},
		HelpText:          raw.HelpText,
		HelpImageURL:      raw.HelpImageURL,
		AlipayForceQRCode: raw.AlipayForceQRCode,
		Methods:           methods,
	}, nil
}

func (c *Client) GetSubscriptionInfo(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) (*connector.SubscriptionInfo, error) {
	body, err := c.getJSON(ctx, ch.APIURL()+"/api/v1/payment/checkout-info", session)
	if err != nil {
		return nil, fmt.Errorf("sub2api checkout info: %w", err)
	}
	var raw struct {
		Methods map[string]sub2MethodLimit     `json:"methods"`
		Plans   []sub2SubscriptionCheckoutPlan `json:"plans"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sub2api checkout info decode: %w", err)
	}

	methods := make([]connector.SubscriptionMethod, 0, 2)
	availableTypes := map[string]bool{}
	addMethod := func(visibleType, name string) {
		best, ok := pickVisibleMethodLimit(raw.Methods, visibleType)
		if !ok || (best.Available != nil && !*best.Available) {
			return
		}
		availableTypes[visibleType] = true
		methods = append(methods, connector.SubscriptionMethod{
			Type: visibleType,
			Name: name,
		})
	}
	addMethod("alipay", "支付宝")
	addMethod("wxpay", "微信支付")

	plans := make([]connector.SubscriptionPlan, 0, len(raw.Plans))
	for _, plan := range raw.Plans {
		if plan.ID <= 0 {
			continue
		}
		paymentMethods := make([]string, 0, len(methods))
		for _, method := range methods {
			if availableTypes[method.Type] {
				paymentMethods = append(paymentMethods, method.Type)
			}
		}
		plans = append(plans, connector.SubscriptionPlan{
			ID:              strconv.FormatInt(plan.ID, 10),
			Name:            strings.TrimSpace(plan.Name),
			Description:     strings.TrimSpace(plan.Description),
			Price:           plan.Price,
			Currency:        "CNY",
			Validity:        formatSub2SubscriptionValidity(plan.ValidityDays, plan.ValidityUnit),
			GroupName:       strings.TrimSpace(plan.GroupName),
			DailyLimitUSD:   plan.DailyLimitUSD,
			WeeklyLimitUSD:  plan.WeeklyLimitUSD,
			MonthlyLimitUSD: plan.MonthlyLimitUSD,
			Features:        safeStringSlice(plan.Features),
			PaymentMethods:  paymentMethods,
		})
	}
	return &connector.SubscriptionInfo{Plans: plans, Methods: methods}, nil
}

func (c *Client) CreateRecharge(ctx context.Context, ch *connector.Channel, session *connector.AuthSession, req connector.RechargeRequest) (*connector.RechargeLaunch, error) {
	if req.PaymentMethod != "alipay" && req.PaymentMethod != "wxpay" {
		return nil, errors.New("sub2api 仅支持 alipay 或 wxpay")
	}
	if req.Amount <= 0 {
		return nil, errors.New("充值金额必须大于 0")
	}
	resp, err := c.http.R().
		SetContext(ctx).
		SetHeader("Content-Type", "application/json").
		SetHeader("Authorization", "Bearer "+session.AccessToken).
		SetBody(map[string]any{
			"amount":         round2(req.Amount),
			"payment_type":   req.PaymentMethod,
			"order_type":     "balance",
			"is_mobile":      req.IsMobile,
			"payment_source": "hosted_redirect",
		}).
		Post(ch.APIURL() + "/api/v1/payment/orders")
	if err != nil {
		return nil, fmt.Errorf("sub2api create recharge http: %w", err)
	}
	if resp.IsError() {
		return nil, fmt.Errorf("sub2api create recharge: %w", connector.HTTPStatusError(resp.StatusCode(), resp.Body()))
	}
	raw, err := decodeSub2OrderPaymentResult(resp.Body(), "sub2api create recharge")
	if err != nil {
		return nil, err
	}
	return raw.toLaunch(req.IsMobile)
}

func (c *Client) CreateSubscription(ctx context.Context, ch *connector.Channel, session *connector.AuthSession, req connector.SubscriptionRequest) (*connector.SubscriptionLaunch, error) {
	planID, err := strconv.ParseInt(strings.TrimSpace(req.PlanID), 10, 64)
	if err != nil || planID <= 0 {
		return nil, errors.New("sub2api 订阅套餐 ID 无效")
	}
	method := strings.TrimSpace(req.PaymentMethod)
	if method != "alipay" && method != "wxpay" {
		return nil, errors.New("sub2api 订阅仅支持 alipay 或 wxpay")
	}
	resp, err := c.http.R().
		SetContext(ctx).
		SetHeader("Content-Type", "application/json").
		SetHeader("Authorization", "Bearer "+session.AccessToken).
		SetBody(map[string]any{
			"payment_type":   method,
			"order_type":     "subscription",
			"plan_id":        planID,
			"is_mobile":      req.IsMobile,
			"payment_source": "hosted_redirect",
		}).
		Post(ch.APIURL() + "/api/v1/payment/orders")
	if err != nil {
		return nil, fmt.Errorf("sub2api create subscription http: %w", err)
	}
	if resp.IsError() {
		return nil, fmt.Errorf("sub2api create subscription: %w", connector.HTTPStatusError(resp.StatusCode(), resp.Body()))
	}
	raw, err := decodeSub2OrderPaymentResult(resp.Body(), "sub2api create subscription")
	if err != nil {
		return nil, err
	}
	return raw.toLaunch(req.IsMobile)
}

func (c *Client) GetSubscriptionUsage(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) (*connector.SubscriptionUsageInfo, error) {
	body, err := c.getJSON(ctx, ch.APIURL()+"/api/v1/subscriptions/progress", session)
	if err != nil {
		return nil, fmt.Errorf("sub2api subscription progress: %w", err)
	}
	var raw []sub2SubscriptionProgressItem
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sub2api subscription progress decode: %w", err)
	}
	items := make([]connector.SubscriptionUsage, 0, len(raw))
	for _, item := range raw {
		usage := item.toConnector()
		if usage.ID <= 0 {
			continue
		}
		items = append(items, usage)
	}
	return &connector.SubscriptionUsageInfo{Items: items}, nil
}

// GetUpstreamMonitors 读取 Sub2API 已采集的渠道状态。该接口本身不会产生
// 任何模型调用费用；探活请求由上游 Sub2API 的监控任务承担。
func (c *Client) GetUpstreamMonitors(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) (*connector.UpstreamMonitorInfo, error) {
	body, err := c.getJSON(ctx, ch.APIURL()+"/api/v1/channel-monitors", session)
	if err != nil {
		return nil, fmt.Errorf("sub2api upstream monitors: %w", err)
	}
	var info connector.UpstreamMonitorInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("sub2api upstream monitors data: %w", err)
	}
	if info.Items == nil {
		info.Items = []connector.UpstreamMonitor{}
	}
	return &info, nil
}

func (c *Client) ListAPIKeys(ctx context.Context, ch *connector.Channel, session *connector.AuthSession, query connector.APIKeyQuery) (*connector.APIKeyPage, error) {
	page, pageSize := normalizeAPIKeyPage(query.Page, query.PageSize)
	params := url.Values{}
	params.Set("page", strconv.Itoa(page))
	params.Set("page_size", strconv.Itoa(pageSize))
	params.Set("sort_by", "created_at")
	params.Set("sort_order", "desc")
	if search := strings.TrimSpace(query.Search); search != "" {
		params.Set("search", search)
	}
	if status := strings.TrimSpace(query.Status); status != "" {
		params.Set("status", status)
	}
	if groupID := strings.TrimSpace(query.GroupID); groupID != "" {
		params.Set("group_id", groupID)
	}
	body, err := c.getJSON(ctx, ch.APIURL()+"/api/v1/keys?"+params.Encode(), session)
	if err != nil {
		return nil, fmt.Errorf("sub2api api keys: %w", err)
	}
	var raw struct {
		Items    []sub2APIKey `json:"items"`
		Total    int64        `json:"total"`
		Page     int          `json:"page"`
		PageSize int          `json:"page_size"`
		Pages    int          `json:"pages"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sub2api api keys decode: %w", err)
	}
	groups, _ := c.sub2APIGroupMap(ctx, ch, session)
	items := make([]connector.APIKey, 0, len(raw.Items))
	for _, item := range raw.Items {
		key := item.toConnector()
		if key.GroupID != nil {
			if g, ok := groups[*key.GroupID]; ok {
				key.GroupName = g.Name
				key.GroupDescription = g.Description
				key.GroupRatio = g.Ratio
			}
		}
		items = append(items, key)
	}
	if raw.Page <= 0 {
		raw.Page = page
	}
	if raw.PageSize <= 0 {
		raw.PageSize = pageSize
	}
	if raw.Pages <= 0 {
		raw.Pages = pagesFromTotal(raw.Total, raw.PageSize)
	}
	return &connector.APIKeyPage{
		Items:    items,
		Total:    raw.Total,
		Page:     raw.Page,
		PageSize: raw.PageSize,
		Pages:    raw.Pages,
	}, nil
}

func (c *Client) ListAPIKeyGroups(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) ([]connector.APIKeyGroup, error) {
	groups, err := c.sub2APIGroupMap(ctx, ch, session)
	if err != nil {
		return nil, err
	}
	out := make([]connector.APIKeyGroup, 0, len(groups))
	for _, g := range groups {
		out = append(out, g)
	}
	return out, nil
}

func (c *Client) CreateAPIKey(ctx context.Context, ch *connector.Channel, session *connector.AuthSession, req connector.APIKeyCreateRequest) (*connector.APIKey, error) {
	if strings.TrimSpace(req.Name) == "" {
		return nil, errors.New("密钥名称不能为空")
	}
	headers := map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + session.AccessToken,
	}
	statusCode, body, err := c.requestWithCloudflareFallback(
		ctx, http.MethodPost, ch.APIURL()+"/api/v1/keys", headers, buildSub2CreateAPIKey(req),
	)
	if err != nil {
		return nil, fmt.Errorf("sub2api create api key http: %w", err)
	}
	if statusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("sub2api create api key: %w", connector.HTTPStatusError(statusCode, body))
	}
	data, err := decodeSub2WriteData(body, "sub2api create api key")
	if err != nil {
		return nil, err
	}
	var raw sub2APIKey
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("sub2api create api key data: %w", err)
	}
	out := raw.toConnector()
	return &out, nil
}

func (c *Client) UpdateAPIKey(ctx context.Context, ch *connector.Channel, session *connector.AuthSession, id int64, req connector.APIKeyUpdateRequest) (*connector.APIKey, error) {
	if id <= 0 {
		return nil, errors.New("密钥 ID 无效")
	}
	body, err := buildSub2UpdateAPIKey(req)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + session.AccessToken,
	}
	statusCode, responseBody, err := c.requestWithCloudflareFallback(
		ctx, http.MethodPut, ch.APIURL()+"/api/v1/keys/"+strconv.FormatInt(id, 10), headers, body,
	)
	if err != nil {
		return nil, fmt.Errorf("sub2api update api key http: %w", err)
	}
	if statusCode >= http.StatusBadRequest {
		return nil, fmt.Errorf("sub2api update api key: %w", connector.HTTPStatusError(statusCode, responseBody))
	}
	data, err := decodeSub2WriteData(responseBody, "sub2api update api key")
	if err != nil {
		return nil, err
	}
	var raw sub2APIKey
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("sub2api update api key data: %w", err)
	}
	out := raw.toConnector()
	return &out, nil
}

func (c *Client) DeleteAPIKey(ctx context.Context, ch *connector.Channel, session *connector.AuthSession, id int64) error {
	if id <= 0 {
		return errors.New("密钥 ID 无效")
	}
	headers := map[string]string{"Authorization": "Bearer " + session.AccessToken}
	statusCode, body, err := c.requestWithCloudflareFallback(
		ctx, http.MethodDelete, ch.APIURL()+"/api/v1/keys/"+strconv.FormatInt(id, 10), headers, nil,
	)
	if err != nil {
		return fmt.Errorf("sub2api delete api key http: %w", err)
	}
	if statusCode >= http.StatusBadRequest {
		return fmt.Errorf("sub2api delete api key: %w", connector.HTTPStatusError(statusCode, body))
	}
	return decodeSub2Write(body, "sub2api delete api key")
}

func (c *Client) RevealAPIKey(ctx context.Context, ch *connector.Channel, session *connector.AuthSession, id int64) (string, error) {
	if id <= 0 {
		return "", errors.New("密钥 ID 无效")
	}
	body, err := c.getJSON(ctx, ch.APIURL()+"/api/v1/keys/"+strconv.FormatInt(id, 10), session)
	if err != nil {
		return "", fmt.Errorf("sub2api reveal api key: %w", err)
	}
	var raw sub2APIKey
	if err := json.Unmarshal(body, &raw); err != nil {
		return "", fmt.Errorf("sub2api reveal api key data: %w", err)
	}
	if strings.TrimSpace(raw.Key) == "" {
		return "", errors.New("sub2api 未返回完整密钥")
	}
	return raw.Key, nil
}

func (c *Client) getJSON(ctx context.Context, url string, session *connector.AuthSession) ([]byte, error) {
	headers := map[string]string{}
	if session != nil && session.AccessToken != "" {
		headers["Authorization"] = "Bearer " + session.AccessToken
	}
	statusCode, body, err := c.requestWithCloudflareFallback(ctx, http.MethodGet, url, headers, nil)
	if err != nil {
		return nil, err
	}
	if statusCode >= http.StatusBadRequest {
		return nil, connector.HTTPStatusError(statusCode, body)
	}
	var wrapped sub2Resp
	if err := json.Unmarshal(body, &wrapped); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if wrapped.Code != 0 {
		return nil, errors.New(wrapped.Message)
	}
	return wrapped.Data, nil
}

// requestWithCloudflareFallback 为读写接口提供一致的 Cloudflare 处理：
// 普通 HTTP 先重试一次，仍是挑战页才调用本地浏览器；不接触商业打码服务。
func (c *Client) requestWithCloudflareFallback(
	ctx context.Context,
	method string,
	url string,
	headers map[string]string,
	requestBody any,
) (int, []byte, error) {
	statusCode, body, err := c.requestHTTP(ctx, method, url, headers, requestBody)
	if err != nil && method == http.MethodGet && isRetryableReadTransportError(ctx, err) {
		// A response-header timeout/EOF on HTTP/1.1 evicts the stale pooled
		// connection. Retry once so the same scan can use a freshly dialed socket.
		statusCode, body, err = c.requestHTTP(ctx, method, url, headers, requestBody)
	}
	if err != nil {
		return 0, nil, err
	}
	if connector.IsCloudflareChallenge(statusCode, body) {
		if err := c.waitCloudflareRetry(ctx, 1); err != nil {
			return 0, nil, err
		}
		statusCode, body, err = c.requestHTTP(ctx, method, url, headers, requestBody)
		if err != nil {
			return 0, nil, err
		}
	}
	if connector.IsCloudflareChallenge(statusCode, body) && c.browserRequestFallback != nil {
		for attempt := 0; attempt < 2; attempt++ {
			browserResp, browserErr := c.browserRequestFallback(ctx, connector.BrowserHTTPRequest{
				Method: method, URL: url, Headers: headers, Body: requestBody,
			})
			if browserErr != nil {
				// A failed scoped bridge session is closed by the channel layer. Give
				// the next attempt one chance to open a clean session, but never retry
				// cancellation/deadline or grow an unbounded retry queue.
				if attempt == 1 || ctx.Err() != nil || errors.Is(browserErr, context.Canceled) || errors.Is(browserErr, context.DeadlineExceeded) {
					return 0, nil, fmt.Errorf("browser request fallback: %w", browserErr)
				}
				if err := c.waitCloudflareRetry(ctx, attempt+2); err != nil {
					return 0, nil, err
				}
				continue
			}
			if browserResp == nil {
				return 0, nil, errors.New("browser request fallback: empty response")
			}
			statusCode, body = browserResp.StatusCode, browserResp.Body
			if !connector.IsCloudflareChallenge(statusCode, body) || attempt == 1 {
				break
			}
			if err := c.waitCloudflareRetry(ctx, attempt+2); err != nil {
				return 0, nil, err
			}
		}
	}
	return statusCode, body, nil
}

func isRetryableReadTransportError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{
		"eof",
		"connection reset",
		"broken pipe",
		"server closed idle connection",
		"timeout awaiting response headers",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func (c *Client) requestHTTP(ctx context.Context, method, url string, headers map[string]string, body any) (int, []byte, error) {
	req := c.http.R().SetContext(ctx)
	for key, value := range headers {
		req.SetHeader(key, value)
	}
	if body != nil {
		req.SetBody(body)
	}
	resp, err := req.Execute(method, url)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode(), resp.Body(), nil
}

func (c *Client) getJSONHTTP(ctx context.Context, url string, headers map[string]string) (int, []byte, error) {
	return c.requestHTTP(ctx, http.MethodGet, url, headers, nil)
}

// cloudflareBackoffDelay 计算第 attempt 次（从 1 开始）Cloudflare 重试前的等待：
// 指数退避 + 随机抖动，退避模型参考 notify/dispatcher.backoffDelay。
// 以 cloudflareRetryDelay（默认 500ms）为基准按 2^attempt 放大：第 1 次约 1~1.5s、
// 第 2 次约 2~3s，指数部分上限 3s（叠加抖动最多 4.5s）。CF 边缘验证通常要数秒才放行，
// 原先固定 500ms 连打两枪几乎必然连吃两次失败（浏览器回退还会白拉起一次 Chrome）；
// 同时这是交互路径，总等待也必须压在几秒以内。
func (c *Client) cloudflareBackoffDelay(attempt int) time.Duration {
	base := c.cloudflareRetryDelay
	if base <= 0 {
		return 0 // 测试把基准间隔调成 0 时完全跳过等待
	}
	const maxDelay = 3 * time.Second
	if attempt < 1 {
		attempt = 1
	}
	delay := base << uint(attempt)
	if delay > maxDelay || delay <= 0 {
		delay = maxDelay
	}
	// 叠加 0~50% 抖动，错开多渠道对同一站点的同步重试。
	return delay + rand.N(delay/2+1)
}

func (c *Client) waitCloudflareRetry(ctx context.Context, attempt int) error {
	delay := c.cloudflareBackoffDelay(attempt)
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type sub2MethodLimit struct {
	PaymentType string  `json:"payment_type"`
	Currency    string  `json:"currency"`
	FeeRate     float64 `json:"fee_rate"`
	DailyLimit  float64 `json:"daily_limit"`
	SingleMin   float64 `json:"single_min"`
	SingleMax   float64 `json:"single_max"`
	Available   *bool   `json:"available"`
}

type sub2SubscriptionCheckoutPlan struct {
	ID              int64    `json:"id"`
	GroupID         int64    `json:"group_id"`
	GroupName       string   `json:"group_name"`
	Name            string   `json:"name"`
	Description     string   `json:"description"`
	Price           float64  `json:"price"`
	OriginalPrice   *float64 `json:"original_price"`
	DailyLimitUSD   *float64 `json:"daily_limit_usd"`
	WeeklyLimitUSD  *float64 `json:"weekly_limit_usd"`
	MonthlyLimitUSD *float64 `json:"monthly_limit_usd"`
	ValidityDays    int      `json:"validity_days"`
	ValidityUnit    string   `json:"validity_unit"`
	Features        []string `json:"features"`
}

type sub2OrderPaymentResult struct {
	PayURL       string          `json:"pay_url"`
	QRCode       string          `json:"qr_code"`
	ExpiresAt    string          `json:"expires_at"`
	ResultType   string          `json:"result_type"`
	PaymentMode  string          `json:"payment_mode"`
	PaymentEnv   string          `json:"payment_env"`
	ClientSecret string          `json:"client_secret"`
	IntentID     string          `json:"intent_id"`
	OAuth        json.RawMessage `json:"oauth"`
	JSAPI        json.RawMessage `json:"jsapi"`
	JSAPIPayload json.RawMessage `json:"jsapi_payload"`
}

type sub2SubscriptionProgressItem struct {
	Subscription sub2UserSubscription   `json:"subscription"`
	Progress     sub2Progress           `json:"progress"`
	ID           int64                  `json:"id"`
	GroupID      int64                  `json:"group_id"`
	Status       string                 `json:"status"`
	StartsAt     *time.Time             `json:"starts_at"`
	ExpiresAt    *time.Time             `json:"expires_at"`
	DailyStart   *time.Time             `json:"daily_window_start"`
	WeeklyStart  *time.Time             `json:"weekly_window_start"`
	MonthlyStart *time.Time             `json:"monthly_window_start"`
	DailyUsage   float64                `json:"daily_usage_usd"`
	WeeklyUsage  float64                `json:"weekly_usage_usd"`
	MonthlyUsage float64                `json:"monthly_usage_usd"`
	Group        *sub2SubscriptionGroup `json:"group"`
}

type sub2UserSubscription struct {
	ID              int64                  `json:"id"`
	GroupID         int64                  `json:"group_id"`
	Status          string                 `json:"status"`
	StartsAt        *time.Time             `json:"starts_at"`
	ExpiresAt       *time.Time             `json:"expires_at"`
	DailyStart      *time.Time             `json:"daily_window_start"`
	WeeklyStart     *time.Time             `json:"weekly_window_start"`
	MonthlyStart    *time.Time             `json:"monthly_window_start"`
	DailyUsageUSD   float64                `json:"daily_usage_usd"`
	WeeklyUsageUSD  float64                `json:"weekly_usage_usd"`
	MonthlyUsageUSD float64                `json:"monthly_usage_usd"`
	Group           *sub2SubscriptionGroup `json:"group"`
}

type sub2SubscriptionGroup struct {
	ID              int64   `json:"id"`
	Name            string  `json:"name"`
	DailyLimitUSD   float64 `json:"daily_limit_usd"`
	WeeklyLimitUSD  float64 `json:"weekly_limit_usd"`
	MonthlyLimitUSD float64 `json:"monthly_limit_usd"`
}

type sub2Progress struct {
	ID            int64            `json:"id"`
	GroupName     string           `json:"group_name"`
	ExpiresAt     *time.Time       `json:"expires_at"`
	ExpiresInDays int              `json:"expires_in_days"`
	Daily         *sub2UsageWindow `json:"daily"`
	Weekly        *sub2UsageWindow `json:"weekly"`
	Monthly       *sub2UsageWindow `json:"monthly"`
}

type sub2UsageWindow struct {
	LimitUSD        float64    `json:"limit_usd"`
	UsedUSD         float64    `json:"used_usd"`
	RemainingUSD    float64    `json:"remaining_usd"`
	Percentage      float64    `json:"percentage"`
	WindowStart     *time.Time `json:"window_start"`
	ResetsAt        *time.Time `json:"resets_at"`
	ResetsInSeconds int64      `json:"resets_in_seconds"`
}

func pickVisibleMethodLimit(methods map[string]sub2MethodLimit, visibleType string) (sub2MethodLimit, bool) {
	var first sub2MethodLimit
	found := false
	for _, key := range []string{visibleType, visibleType + "_direct"} {
		v, ok := methods[key]
		if !ok {
			continue
		}
		if !found {
			first = v
			found = true
		}
		if v.Available == nil || *v.Available {
			return v, true
		}
	}
	return first, found
}

func decodeSub2OrderPaymentResult(body []byte, prefix string) (*sub2OrderPaymentResult, error) {
	data, err := decodeSub2WriteData(body, prefix)
	if err != nil {
		return nil, err
	}
	var raw sub2OrderPaymentResult
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%s data: %w", prefix, err)
	}
	if raw.ResultType == "oauth_required" || raw.ResultType == "jsapi_ready" || strings.TrimSpace(raw.ClientSecret) != "" || hasJSONValue(raw.OAuth) || hasJSONValue(raw.JSAPI) || hasJSONValue(raw.JSAPIPayload) {
		return nil, errors.New("当前支付方式需要复杂支付流程，暂不支持")
	}
	return &raw, nil
}

func (r sub2OrderPaymentResult) toLaunch(isMobile bool) (*connector.RechargeLaunch, error) {
	var expiresAt *time.Time
	if r.ExpiresAt != "" {
		if parsed, err := time.Parse(time.RFC3339, r.ExpiresAt); err == nil {
			expiresAt = &parsed
		}
	}
	payURL := strings.TrimSpace(r.PayURL)
	qrCode := strings.TrimSpace(r.QRCode)
	switch strings.ToLower(strings.TrimSpace(r.PaymentMode)) {
	case "redirect", "popup":
		if payURL != "" {
			return &connector.RechargeLaunch{
				Mode:      "redirect",
				PayURL:    payURL,
				ExpiresAt: expiresAt,
			}, nil
		}
	case "qrcode", "native":
		if qrCode != "" {
			return &connector.RechargeLaunch{
				Mode:      "qrcode",
				QRCode:    qrCode,
				ExpiresAt: expiresAt,
			}, nil
		}
	}
	if qrCode != "" && !isMobile {
		return &connector.RechargeLaunch{
			Mode:      "qrcode",
			QRCode:    qrCode,
			ExpiresAt: expiresAt,
		}, nil
	}
	if payURL != "" {
		return &connector.RechargeLaunch{
			Mode:      "redirect",
			PayURL:    payURL,
			ExpiresAt: expiresAt,
		}, nil
	}
	if qrCode != "" {
		return &connector.RechargeLaunch{
			Mode:      "qrcode",
			QRCode:    qrCode,
			ExpiresAt: expiresAt,
		}, nil
	}
	return nil, errors.New("sub2api 未返回可用的支付二维码或跳转地址")
}

func (p sub2SubscriptionProgressItem) toConnector() connector.SubscriptionUsage {
	if p.Subscription.ID == 0 && p.ID > 0 {
		return p.directSubscriptionToConnector()
	}
	sub := p.Subscription
	progress := p.Progress
	groupID := sub.GroupID
	if groupID == 0 && sub.Group != nil {
		groupID = sub.Group.ID
	}
	groupName := strings.TrimSpace(progress.GroupName)
	if groupName == "" && sub.Group != nil {
		groupName = strings.TrimSpace(sub.Group.Name)
	}
	expiresAt := progress.ExpiresAt
	if expiresAt == nil {
		expiresAt = sub.ExpiresAt
	}
	daily := sub2WindowToConnector(progress.Daily)
	weekly := sub2WindowToConnector(progress.Weekly)
	monthly := sub2WindowToConnector(progress.Monthly)
	if sub.Group != nil {
		if daily == nil {
			daily = directSubscriptionWindow(sub.Group.DailyLimitUSD, sub.DailyUsageUSD, sub.DailyStart, nil)
		}
		if weekly == nil {
			weekly = directSubscriptionWindow(sub.Group.WeeklyLimitUSD, sub.WeeklyUsageUSD, sub.WeeklyStart, nil)
		}
		if monthly == nil {
			monthly = directSubscriptionWindow(sub.Group.MonthlyLimitUSD, sub.MonthlyUsageUSD, sub.MonthlyStart, nil)
		}
	}
	return connector.SubscriptionUsage{
		ID:            firstPositiveInt64(progress.ID, sub.ID),
		GroupID:       groupID,
		GroupName:     groupName,
		Status:        strings.TrimSpace(sub.Status),
		StartsAt:      sub.StartsAt,
		ExpiresAt:     expiresAt,
		ExpiresInDays: progress.ExpiresInDays,
		Daily:         daily,
		Weekly:        weekly,
		Monthly:       monthly,
	}
}

func (p sub2SubscriptionProgressItem) directSubscriptionToConnector() connector.SubscriptionUsage {
	groupID := p.GroupID
	groupName := ""
	if p.Group != nil {
		if groupID == 0 {
			groupID = p.Group.ID
		}
		groupName = strings.TrimSpace(p.Group.Name)
	}
	var daily, weekly, monthly *connector.SubscriptionUsageWindow
	if p.Group != nil {
		daily = directSubscriptionWindow(p.Group.DailyLimitUSD, p.DailyUsage, p.DailyStart, nil)
		weekly = directSubscriptionWindow(p.Group.WeeklyLimitUSD, p.WeeklyUsage, p.WeeklyStart, nil)
		monthly = directSubscriptionWindow(p.Group.MonthlyLimitUSD, p.MonthlyUsage, p.MonthlyStart, nil)
	}
	return connector.SubscriptionUsage{
		ID:        p.ID,
		GroupID:   groupID,
		GroupName: groupName,
		Status:    strings.TrimSpace(p.Status),
		StartsAt:  p.StartsAt,
		ExpiresAt: p.ExpiresAt,
		Daily:     daily,
		Weekly:    weekly,
		Monthly:   monthly,
	}
}

func directSubscriptionWindow(limit, used float64, windowStart, resetsAt *time.Time) *connector.SubscriptionUsageWindow {
	if limit <= 0 {
		return nil
	}
	if used < 0 {
		used = 0
	}
	remaining := limit - used
	if remaining < 0 {
		remaining = 0
	}
	usedPct := 0.0
	if limit > 0 {
		usedPct = used / limit * 100
	}
	if usedPct < 0 {
		usedPct = 0
	}
	if usedPct > 100 {
		usedPct = 100
	}
	return &connector.SubscriptionUsageWindow{
		LimitUSD:         limit,
		UsedUSD:          used,
		RemainingUSD:     remaining,
		RemainingPercent: 100 - usedPct,
		UsedPercent:      usedPct,
		WindowStart:      windowStart,
		ResetsAt:         resetsAt,
	}
}

func sub2WindowToConnector(w *sub2UsageWindow) *connector.SubscriptionUsageWindow {
	if w == nil || w.LimitUSD <= 0 {
		return nil
	}
	remaining := w.RemainingUSD
	if remaining < 0 {
		remaining = 0
	}
	usedPct := w.Percentage
	if usedPct < 0 {
		usedPct = 0
	}
	if usedPct > 100 {
		usedPct = 100
	}
	remainingPct := 100 - usedPct
	if remainingPct < 0 {
		remainingPct = 0
	}
	if remainingPct > 100 {
		remainingPct = 100
	}
	return &connector.SubscriptionUsageWindow{
		LimitUSD:         w.LimitUSD,
		UsedUSD:          w.UsedUSD,
		RemainingUSD:     remaining,
		RemainingPercent: remainingPct,
		UsedPercent:      usedPct,
		WindowStart:      w.WindowStart,
		ResetsAt:         w.ResetsAt,
		ResetsInSeconds:  w.ResetsInSeconds,
	}
}

func firstPositiveInt64(values ...int64) int64 {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

func hasJSONValue(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "{}"
}

func formatSub2SubscriptionValidity(days int, unit string) string {
	unit = strings.TrimSpace(unit)
	if days <= 0 {
		return unit
	}
	if unit == "" || unit == "day" || unit == "days" {
		return fmt.Sprintf("%d 天", days)
	}
	return fmt.Sprintf("%d %s", days, unit)
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

type sub2APIKey struct {
	ID      int64  `json:"id"`
	Key     string `json:"key"`
	Name    string `json:"name"`
	GroupID *int64 `json:"group_id"`
	Group   *struct {
		ID             int64   `json:"id"`
		Name           string  `json:"name"`
		Description    string  `json:"description"`
		RateMultiplier float64 `json:"rate_multiplier"`
	} `json:"group"`
	Status      string     `json:"status"`
	IPWhitelist []string   `json:"ip_whitelist"`
	IPBlacklist []string   `json:"ip_blacklist"`
	LastUsedAt  *time.Time `json:"last_used_at"`
	Quota       float64    `json:"quota"`
	QuotaUsed   float64    `json:"quota_used"`
	ExpiresAt   *time.Time `json:"expires_at"`
	CreatedAt   *time.Time `json:"created_at"`
	UpdatedAt   *time.Time `json:"updated_at"`
	RateLimit5h float64    `json:"rate_limit_5h"`
	RateLimit1d float64    `json:"rate_limit_1d"`
	RateLimit7d float64    `json:"rate_limit_7d"`
	Usage5h     float64    `json:"usage_5h"`
	Usage1d     float64    `json:"usage_1d"`
	Usage7d     float64    `json:"usage_7d"`
}

func (k sub2APIKey) toConnector() connector.APIKey {
	out := connector.APIKey{
		ID:          k.ID,
		Key:         k.Key,
		Name:        k.Name,
		Status:      normalizeSub2APIKeyStatus(k.Status),
		GroupID:     k.GroupID,
		Quota:       k.Quota,
		QuotaUsed:   k.QuotaUsed,
		ExpiresAt:   k.ExpiresAt,
		CreatedAt:   k.CreatedAt,
		UpdatedAt:   k.UpdatedAt,
		LastUsedAt:  k.LastUsedAt,
		IPWhitelist: safeStringSlice(k.IPWhitelist),
		IPBlacklist: safeStringSlice(k.IPBlacklist),
		RateLimit5h: k.RateLimit5h,
		RateLimit1d: k.RateLimit1d,
		RateLimit7d: k.RateLimit7d,
		Usage5h:     k.Usage5h,
		Usage1d:     k.Usage1d,
		Usage7d:     k.Usage7d,
	}
	if k.Group != nil {
		id := k.Group.ID
		if out.GroupID == nil {
			out.GroupID = &id
		}
		out.GroupName = k.Group.Name
		out.GroupDescription = k.Group.Description
		out.GroupRatio = k.Group.RateMultiplier
	}
	return out
}

func buildSub2CreateAPIKey(req connector.APIKeyCreateRequest) map[string]any {
	body := map[string]any{
		"name":         strings.TrimSpace(req.Name),
		"ip_whitelist": safeStringSlice(req.IPWhitelist),
		"ip_blacklist": safeStringSlice(req.IPBlacklist),
	}
	if req.GroupID != nil {
		body["group_id"] = *req.GroupID
	}
	if strings.TrimSpace(req.CustomKey) != "" {
		body["custom_key"] = strings.TrimSpace(req.CustomKey)
	}
	if req.Quota != nil {
		body["quota"] = *req.Quota
	}
	if req.ExpiresInDays != nil {
		body["expires_in_days"] = *req.ExpiresInDays
	}
	if req.RateLimit5h != nil {
		body["rate_limit_5h"] = *req.RateLimit5h
	}
	if req.RateLimit1d != nil {
		body["rate_limit_1d"] = *req.RateLimit1d
	}
	if req.RateLimit7d != nil {
		body["rate_limit_7d"] = *req.RateLimit7d
	}
	return body
}

func buildSub2UpdateAPIKey(req connector.APIKeyUpdateRequest) (map[string]any, error) {
	body := map[string]any{}
	if req.Name != nil {
		body["name"] = strings.TrimSpace(*req.Name)
	}
	if req.GroupID != nil {
		body["group_id"] = *req.GroupID
	}
	if req.Status != nil {
		status := normalizeSub2APIKeyStatus(*req.Status)
		if status != "active" && status != "disabled" {
			return nil, errors.New("sub2api 编辑状态仅支持 active 或 disabled")
		}
		body["status"] = sub2APIKeyStatusForUpdate(status)
	}
	if req.Quota != nil {
		body["quota"] = *req.Quota
	}
	if req.ExpiresAt != nil {
		body["expires_at"] = strings.TrimSpace(*req.ExpiresAt)
	}
	if req.IPWhitelist != nil {
		body["ip_whitelist"] = safeStringSlice(req.IPWhitelist)
	}
	if req.IPBlacklist != nil {
		body["ip_blacklist"] = safeStringSlice(req.IPBlacklist)
	}
	if req.ResetQuota != nil {
		body["reset_quota"] = *req.ResetQuota
	}
	if req.RateLimit5h != nil {
		body["rate_limit_5h"] = *req.RateLimit5h
	}
	if req.RateLimit1d != nil {
		body["rate_limit_1d"] = *req.RateLimit1d
	}
	if req.RateLimit7d != nil {
		body["rate_limit_7d"] = *req.RateLimit7d
	}
	if req.ResetRateLimitUsage != nil {
		body["reset_rate_limit_usage"] = *req.ResetRateLimitUsage
	}
	return body, nil
}

func decodeSub2Write(body []byte, prefix string) error {
	_, err := decodeSub2WriteData(body, prefix)
	return err
}

func decodeSub2WriteData(body []byte, prefix string) (json.RawMessage, error) {
	var wrapped sub2Resp
	if err := json.Unmarshal(body, &wrapped); err != nil {
		return nil, fmt.Errorf("%s decode: %w", prefix, err)
	}
	if wrapped.Code != 0 {
		msg := strings.TrimSpace(wrapped.Message)
		if msg == "" {
			msg = prefix + " failed"
		}
		return nil, errors.New(msg)
	}
	return wrapped.Data, nil
}

func normalizeSub2APIKeyStatus(status string) string {
	switch strings.TrimSpace(status) {
	case "inactive":
		return "disabled"
	case "active", "disabled", "quota_exhausted", "expired":
		return strings.TrimSpace(status)
	default:
		return strings.TrimSpace(status)
	}
}

func sub2APIKeyStatusForUpdate(status string) string {
	if status == "disabled" {
		return "inactive"
	}
	return status
}

func normalizeAPIKeyPage(page, pageSize int) (int, int) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	return page, pageSize
}

func pagesFromTotal(total int64, pageSize int) int {
	if pageSize <= 0 {
		pageSize = 20
	}
	pages := int(math.Ceil(float64(total) / float64(pageSize)))
	if pages < 1 {
		return 1
	}
	return pages
}

func safeStringSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func parseAnnouncementTime(values ...string) *time.Time {
	for _, raw := range values {
		raw = strings.TrimSpace(raw)
		if raw == "" || raw == "0" {
			continue
		}
		if t, ok := parseFlexibleTime(raw); ok {
			return &t
		}
	}
	return nil
}

func parseFlexibleTime(raw string) (time.Time, bool) {
	layouts := []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, true
		}
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		switch {
		case n > 1e12:
			return time.UnixMilli(n), true
		case n > 1e9:
			return time.Unix(n, 0), true
		}
	}
	return time.Time{}, false
}

func hashAnnouncementKey(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(strings.TrimSpace(p)))
		h.Write([]byte{0})
	}
	return "hash:" + hex.EncodeToString(h.Sum(nil))
}

func (c *Client) sub2APIGroupMap(ctx context.Context, ch *connector.Channel, session *connector.AuthSession) (map[int64]connector.APIKeyGroup, error) {
	site := ch.APIURL()
	body, err := c.getJSON(ctx, site+"/api/v1/groups/available", session)
	if err != nil {
		return nil, fmt.Errorf("sub2api api key groups: %w", err)
	}
	var raw []struct {
		ID             int64   `json:"id"`
		Name           string  `json:"name"`
		Description    string  `json:"description"`
		RateMultiplier float64 `json:"rate_multiplier"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("sub2api api key groups decode: %w", err)
	}
	overrides := map[string]float64{}
	if ratesBody, err := c.getJSON(ctx, site+"/api/v1/groups/rates", session); err == nil {
		_ = json.Unmarshal(ratesBody, &overrides)
	}
	out := make(map[int64]connector.APIKeyGroup, len(raw))
	for _, item := range raw {
		id := item.ID
		ratio := item.RateMultiplier
		if v, ok := overrides[strconv.FormatInt(id, 10)]; ok {
			ratio = v
		}
		out[id] = connector.APIKeyGroup{
			ID:          &id,
			Name:        item.Name,
			Description: item.Description,
			Ratio:       ratio,
		}
	}
	return out, nil
}
