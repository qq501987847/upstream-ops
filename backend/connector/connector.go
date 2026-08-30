// Package connector 定义上游渠道连接器接口与公共类型，由 newapi / sub2api 等子包注册具体实现。
//
// 使用方法：
//
//	import _ "github.com/bejix/upstream-ops/backend/connector/newapi"
//	import _ "github.com/bejix/upstream-ops/backend/connector/sub2api"
//
//	c, err := connector.For("newapi")
//	session, err := c.Login(ctx, channel)
package connector

import (
	"context"
	"crypto/tls"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ChannelType 渠道类型枚举，与 storage.ChannelType 同步。
type ChannelType string

const (
	TypeNewAPI  ChannelType = "newapi"
	TypeSub2API ChannelType = "sub2api"
)

// Channel 已解密的渠道连接信息，由 channel 层负责构造。
type Channel struct {
	ID               uint
	Name             string
	Type             ChannelType
	SiteURL          string
	APIBaseURL       string
	Username         string
	Password         string
	LoginExtraParams map[string]any
	TurnstileEnabled bool
	ProxyURL         string
	// TLSInsecureSkipVerify 跳过上游 HTTPS 证书校验（按渠道）。
	TLSInsecureSkipVerify  bool
	RechargeMultiplier     *float64
	RechargeMultiplierMode string
	// TurnstileToken 由调用方在 Login 前预先求解打码后填入；为空则直接发起登录。
	TurnstileToken string
}

// TencentCaptchaSettingsGetter 是启用腾讯验证码的上游可选实现。
type TencentCaptchaSettingsGetter interface {
	GetTencentCaptchaAppID(ctx context.Context, ch *Channel) (string, error)
}

// APIURL 返回渠道 API 请求使用的基础地址。独立 API 端点为空时回退到站点地址，
// 让普通站点无需额外配置，同时保留 SiteURL 供前台页面和验证码流程使用。
func (c *Channel) APIURL() string {
	if c == nil {
		return ""
	}
	if base := strings.TrimRight(strings.TrimSpace(c.APIBaseURL), "/"); base != "" {
		return base
	}
	return strings.TrimRight(strings.TrimSpace(c.SiteURL), "/")
}

const (
	RechargeMultiplierModeDivide   = "divide"
	RechargeMultiplierModeMultiply = "multiply"
)

func NormalizeRechargeMultiplierMode(mode string) string {
	switch strings.TrimSpace(mode) {
	case RechargeMultiplierModeMultiply:
		return RechargeMultiplierModeMultiply
	default:
		return RechargeMultiplierModeDivide
	}
}

func ApplyRechargeMultiplier(value float64, multiplier *float64, mode string) float64 {
	if multiplier == nil || *multiplier <= 0 {
		return value
	}
	if NormalizeRechargeMultiplierMode(mode) == RechargeMultiplierModeMultiply {
		return round4(value * *multiplier)
	}
	return round4(value / *multiplier)
}

func round4(value float64) float64 {
	return math.Round(value*10000) / 10000
}

// AuthSession 登录后产生的会话凭据。明文，由 channel 层负责加密落库。
type AuthSession struct {
	// UserID 上游账号 ID 字符串。NewAPI 必须在后续请求头里附带 `New-Api-User: <id>`。
	// 不是机密信息，channel 层按明文存。
	UserID       string
	AccessToken  string
	RefreshToken string
	Cookie       string
	CSRFToken    string
	ExpiresAt    time.Time
}

// BalanceResult 一次余额采集结果。Balance 已经换算成显示单位（一般是 USD 等值）。
type BalanceResult struct {
	Balance   float64
	SampledAt time.Time
}

// CostResult 一次消费采集结果。单位统一为展示货币（通常是 USD）。
type CostResult struct {
	TodayCost float64
	TotalCost float64
}

// RateResult 一条倍率记录。ModelName 在两个上游分别是"分组名"，Description 是该分组的描述（来自上游接口）。
type RateResult struct {
	GroupID         *int64
	ModelName       string
	Description     string
	Platforms       []string
	Ratio           float64
	CompletionRatio float64
}

// platformNameSignals 分组名中的明确平台信号。分组名是站长手写的语义标注，
// 比接口协议 / 模型清单更接近"这个分组实际卖的是什么"。
// 只认品牌词，不收 vertex / cc 这类既可能指平台也可能指客户端的模糊词。
var platformNameSignals = []struct {
	platform string
	pattern  *regexp.Regexp
}{
	{"antigravity", regexp.MustCompile(`(?i)antigravity|反重力`)},
	{"anthropic", regexp.MustCompile(`(?i)claude|anthropic|kiro`)},
	{"gemini", regexp.MustCompile(`(?i)gemini`)},
	{"grok", regexp.MustCompile(`(?i)grok|x\.ai|\bxai\b`)},
	{"openai", regexp.MustCompile(`(?i)chatgpt|openai|codex|\bgpt\b`)},
}

// RefinePlatforms 用分组名里的明确平台信号修正接口层推断的平台归类。
// 不少 Grok / Claude 分组通过 OpenAI 兼容接口暴露，仅按接口或模型清单推断会归错平台，
// 因此名字点名了平台（可多个）就以名字为准；名字没有信号则保留传入的判定。
// 刻意不看 Description：描述常顺带提到其他平台（如"Gemini 都在这里"），当信号误报率太高。
func RefinePlatforms(groupName string, platforms []string) []string {
	named := make([]string, 0, 2)
	for _, sig := range platformNameSignals {
		if sig.pattern.MatchString(groupName) {
			named = append(named, sig.platform)
		}
	}
	if len(named) == 0 {
		return platforms
	}
	return named
}

// AnnouncementResult 一条从上游同步到的公告。
type AnnouncementResult struct {
	SourceKey       string
	Title           string
	Content         string
	Type            string
	Link            string
	PublishedAt     *time.Time
	SourceUpdatedAt *time.Time
}

// RedeemResult 一次兑换的统一结果。
type RedeemResult struct {
	Message        string   `json:"message"`
	Type           string   `json:"type"`
	Value          float64  `json:"value"`
	NewBalance     *float64 `json:"new_balance,omitempty"`
	NewConcurrency *int     `json:"new_concurrency,omitempty"`
	GroupName      *string  `json:"group_name,omitempty"`
	ValidityDays   *int     `json:"validity_days,omitempty"`
}

type RechargeMethod struct {
	Type      string  `json:"type"`
	Name      string  `json:"name"`
	MinAmount float64 `json:"min_amount"`
	MaxAmount float64 `json:"max_amount"`
}

type RechargeInfo struct {
	AmountLabel       string           `json:"amount_label"`
	AmountStep        float64          `json:"amount_step"`
	MinAmount         float64          `json:"min_amount"`
	MaxAmount         float64          `json:"max_amount"`
	PresetAmounts     []float64        `json:"preset_amounts"`
	HelpText          string           `json:"help_text,omitempty"`
	HelpImageURL      string           `json:"help_image_url,omitempty"`
	AlipayForceQRCode bool             `json:"alipay_force_qrcode"`
	Methods           []RechargeMethod `json:"methods"`
}

type RechargeRequest struct {
	Amount        float64 `json:"amount"`
	PaymentMethod string  `json:"payment_method"`
	IsMobile      bool    `json:"is_mobile"`
}

type RechargeLaunch struct {
	Mode       string            `json:"mode"`
	QRCode     string            `json:"qr_code,omitempty"`
	PayURL     string            `json:"pay_url,omitempty"`
	FormAction string            `json:"form_action,omitempty"`
	FormFields map[string]string `json:"form_fields,omitempty"`
	ExpiresAt  *time.Time        `json:"expires_at,omitempty"`
}

type SubscriptionMethod struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type SubscriptionPlan struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Description     string   `json:"description,omitempty"`
	Price           float64  `json:"price"`
	Currency        string   `json:"currency,omitempty"`
	Validity        string   `json:"validity,omitempty"`
	GroupName       string   `json:"group_name,omitempty"`
	Quota           float64  `json:"quota,omitempty"`
	DailyLimitUSD   *float64 `json:"daily_limit_usd,omitempty"`
	WeeklyLimitUSD  *float64 `json:"weekly_limit_usd,omitempty"`
	MonthlyLimitUSD *float64 `json:"monthly_limit_usd,omitempty"`
	Features        []string `json:"features,omitempty"`
	PaymentMethods  []string `json:"payment_methods,omitempty"`
}

type SubscriptionInfo struct {
	Plans   []SubscriptionPlan   `json:"plans"`
	Methods []SubscriptionMethod `json:"methods"`
}

type SubscriptionRequest struct {
	PlanID        string `json:"plan_id"`
	PaymentMethod string `json:"payment_method"`
	IsMobile      bool   `json:"is_mobile"`
}

type SubscriptionLaunch = RechargeLaunch

type SubscriptionUsageWindow struct {
	LimitUSD         float64    `json:"limit_usd"`
	UsedUSD          float64    `json:"used_usd"`
	RemainingUSD     float64    `json:"remaining_usd"`
	RemainingPercent float64    `json:"remaining_percent"`
	UsedPercent      float64    `json:"used_percent"`
	WindowStart      *time.Time `json:"window_start,omitempty"`
	ResetsAt         *time.Time `json:"resets_at,omitempty"`
	ResetsInSeconds  int64      `json:"resets_in_seconds"`
}

type SubscriptionUsage struct {
	ID            int64                    `json:"id"`
	GroupID       int64                    `json:"group_id"`
	GroupName     string                   `json:"group_name"`
	Status        string                   `json:"status"`
	StartsAt      *time.Time               `json:"starts_at,omitempty"`
	ExpiresAt     *time.Time               `json:"expires_at,omitempty"`
	ExpiresInDays int                      `json:"expires_in_days"`
	Daily         *SubscriptionUsageWindow `json:"daily,omitempty"`
	Weekly        *SubscriptionUsageWindow `json:"weekly,omitempty"`
	Monthly       *SubscriptionUsageWindow `json:"monthly,omitempty"`
}

type SubscriptionUsageInfo struct {
	Items []SubscriptionUsage `json:"items"`
}

// UpstreamMonitorTimelinePoint 是上游自身已经采集完成的一次监控结果。
// 这里只读取状态页数据，不会向模型接口发起探活请求。
type UpstreamMonitorTimelinePoint struct {
	Status        string    `json:"status"`
	LatencyMs     *int      `json:"latency_ms"`
	PingLatencyMs *int      `json:"ping_latency_ms"`
	CheckedAt     time.Time `json:"checked_at"`
}

type UpstreamMonitorExtraModel struct {
	Model     string `json:"model"`
	Status    string `json:"status"`
	LatencyMs *int   `json:"latency_ms"`
}

type UpstreamMonitor struct {
	ID                   int64                          `json:"id"`
	Name                 string                         `json:"name"`
	Provider             string                         `json:"provider"`
	GroupName            string                         `json:"group_name"`
	PrimaryModel         string                         `json:"primary_model"`
	PrimaryStatus        string                         `json:"primary_status"`
	PrimaryLatencyMs     *int                           `json:"primary_latency_ms"`
	PrimaryPingLatencyMs *int                           `json:"primary_ping_latency_ms"`
	Availability7d       float64                        `json:"availability_7d"`
	ExtraModels          []UpstreamMonitorExtraModel    `json:"extra_models"`
	Timeline             []UpstreamMonitorTimelinePoint `json:"timeline"`
}

type UpstreamMonitorInfo struct {
	Items []UpstreamMonitor `json:"items"`
}

// UpstreamMonitorReader 是连接器的可选能力。实现方只能读取上游已经生成的
// 监控结果，不能自行向模型端点发请求做主动探活。
type UpstreamMonitorReader interface {
	GetUpstreamMonitors(ctx context.Context, channel *Channel, session *AuthSession) (*UpstreamMonitorInfo, error)
}

type APIKeyQuery struct {
	Page     int    `json:"page"`
	PageSize int    `json:"page_size"`
	Search   string `json:"search"`
	Status   string `json:"status"`
	GroupID  string `json:"group_id"`
}

type APIKeyPage struct {
	Items    []APIKey `json:"items"`
	Total    int64    `json:"total"`
	Page     int      `json:"page"`
	PageSize int      `json:"page_size"`
	Pages    int      `json:"pages"`
}

type APIKeyGroup struct {
	ID          *int64  `json:"id,omitempty"`
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	Ratio       float64 `json:"ratio"`
}

type APIKey struct {
	ID                 int64      `json:"id"`
	Key                string     `json:"key"`
	Name               string     `json:"name"`
	Status             string     `json:"status"`
	Group              string     `json:"group,omitempty"`
	GroupName          string     `json:"group_name,omitempty"`
	GroupDescription   string     `json:"group_description,omitempty"`
	GroupRatio         float64    `json:"group_ratio"`
	GroupID            *int64     `json:"group_id,omitempty"`
	Quota              float64    `json:"quota"`
	QuotaUsed          float64    `json:"quota_used"`
	UnlimitedQuota     bool       `json:"unlimited_quota"`
	ExpiredTime        int64      `json:"expired_time"`
	ExpiresAt          *time.Time `json:"expires_at,omitempty"`
	CreatedAt          *time.Time `json:"created_at,omitempty"`
	UpdatedAt          *time.Time `json:"updated_at,omitempty"`
	LastUsedAt         *time.Time `json:"last_used_at,omitempty"`
	AllowIPs           string     `json:"allow_ips,omitempty"`
	IPWhitelist        []string   `json:"ip_whitelist,omitempty"`
	IPBlacklist        []string   `json:"ip_blacklist,omitempty"`
	ModelLimitsEnabled bool       `json:"model_limits_enabled"`
	ModelLimits        string     `json:"model_limits,omitempty"`
	CrossGroupRetry    bool       `json:"cross_group_retry"`
	RateLimit5h        float64    `json:"rate_limit_5h"`
	RateLimit1d        float64    `json:"rate_limit_1d"`
	RateLimit7d        float64    `json:"rate_limit_7d"`
	Usage5h            float64    `json:"usage_5h"`
	Usage1d            float64    `json:"usage_1d"`
	Usage7d            float64    `json:"usage_7d"`
}

type APIKeyCreateRequest struct {
	Name               string   `json:"name"`
	CustomKey          string   `json:"custom_key,omitempty"`
	Group              string   `json:"group,omitempty"`
	GroupID            *int64   `json:"group_id,omitempty"`
	RemainQuota        *int     `json:"remain_quota,omitempty"`
	Quota              *float64 `json:"quota,omitempty"`
	UnlimitedQuota     *bool    `json:"unlimited_quota,omitempty"`
	ExpiredTime        *int64   `json:"expired_time,omitempty"`
	ExpiresInDays      *int     `json:"expires_in_days,omitempty"`
	ModelLimitsEnabled *bool    `json:"model_limits_enabled,omitempty"`
	ModelLimits        string   `json:"model_limits,omitempty"`
	AllowIPs           string   `json:"allow_ips,omitempty"`
	IPWhitelist        []string `json:"ip_whitelist,omitempty"`
	IPBlacklist        []string `json:"ip_blacklist,omitempty"`
	CrossGroupRetry    *bool    `json:"cross_group_retry,omitempty"`
	RateLimit5h        *float64 `json:"rate_limit_5h,omitempty"`
	RateLimit1d        *float64 `json:"rate_limit_1d,omitempty"`
	RateLimit7d        *float64 `json:"rate_limit_7d,omitempty"`
}

type APIKeyUpdateRequest struct {
	Name                *string  `json:"name,omitempty"`
	Group               *string  `json:"group,omitempty"`
	GroupID             *int64   `json:"group_id,omitempty"`
	Status              *string  `json:"status,omitempty"`
	RemainQuota         *int     `json:"remain_quota,omitempty"`
	Quota               *float64 `json:"quota,omitempty"`
	UnlimitedQuota      *bool    `json:"unlimited_quota,omitempty"`
	ExpiredTime         *int64   `json:"expired_time,omitempty"`
	ExpiresAt           *string  `json:"expires_at,omitempty"`
	ModelLimitsEnabled  *bool    `json:"model_limits_enabled,omitempty"`
	ModelLimits         *string  `json:"model_limits,omitempty"`
	AllowIPs            *string  `json:"allow_ips,omitempty"`
	IPWhitelist         []string `json:"ip_whitelist,omitempty"`
	IPBlacklist         []string `json:"ip_blacklist,omitempty"`
	CrossGroupRetry     *bool    `json:"cross_group_retry,omitempty"`
	RateLimit5h         *float64 `json:"rate_limit_5h,omitempty"`
	RateLimit1d         *float64 `json:"rate_limit_1d,omitempty"`
	RateLimit7d         *float64 `json:"rate_limit_7d,omitempty"`
	ResetQuota          *bool    `json:"reset_quota,omitempty"`
	ResetRateLimitUsage *bool    `json:"reset_rate_limit_usage,omitempty"`
}

// Connector 上游连接器统一接口。
//
//   - GetTurnstileSiteKey  从上游公开接口读取 Turnstile site key（无需鉴权）
//   - Login                登录获取 session
//   - CheckAuth            使用现有 session 做一次轻量校验，确认未过期
//   - GetBalance           拉取当前余额
//   - GetRates             拉取当前所有可见的倍率
//   - RedeemCode           在线兑换兑换码
type Connector interface {
	// GetTurnstileSiteKey 返回上游当前的 Turnstile site key。
	// 站点没有开启 Turnstile 时返回 ""（不视作错误）。
	GetTurnstileSiteKey(ctx context.Context, channel *Channel) (string, error)

	Login(ctx context.Context, channel *Channel) (*AuthSession, error)
	CheckAuth(ctx context.Context, channel *Channel, session *AuthSession) error
	GetBalance(ctx context.Context, channel *Channel, session *AuthSession) (*BalanceResult, error)
	GetCosts(ctx context.Context, channel *Channel, session *AuthSession) (*CostResult, error)
	GetRates(ctx context.Context, channel *Channel, session *AuthSession) ([]RateResult, error)
	GetAnnouncements(ctx context.Context, channel *Channel, session *AuthSession) ([]AnnouncementResult, error)
	RedeemCode(ctx context.Context, channel *Channel, session *AuthSession, code string) (*RedeemResult, error)
	GetRechargeInfo(ctx context.Context, channel *Channel, session *AuthSession) (*RechargeInfo, error)
	CreateRecharge(ctx context.Context, channel *Channel, session *AuthSession, req RechargeRequest) (*RechargeLaunch, error)
	GetSubscriptionInfo(ctx context.Context, channel *Channel, session *AuthSession) (*SubscriptionInfo, error)
	CreateSubscription(ctx context.Context, channel *Channel, session *AuthSession, req SubscriptionRequest) (*SubscriptionLaunch, error)
	GetSubscriptionUsage(ctx context.Context, channel *Channel, session *AuthSession) (*SubscriptionUsageInfo, error)
	ListAPIKeys(ctx context.Context, channel *Channel, session *AuthSession, query APIKeyQuery) (*APIKeyPage, error)
	ListAPIKeyGroups(ctx context.Context, channel *Channel, session *AuthSession) ([]APIKeyGroup, error)
	CreateAPIKey(ctx context.Context, channel *Channel, session *AuthSession, req APIKeyCreateRequest) (*APIKey, error)
	UpdateAPIKey(ctx context.Context, channel *Channel, session *AuthSession, id int64, req APIKeyUpdateRequest) (*APIKey, error)
	DeleteAPIKey(ctx context.Context, channel *Channel, session *AuthSession, id int64) error
	RevealAPIKey(ctx context.Context, channel *Channel, session *AuthSession, id int64) (string, error)
}

// APIKeyScope 已绑定渠道与会话的 API Key 操作作用域，由 channel 层实现。
// 打开作用域时只做一次渠道解析与会话确保（CheckAuth），作用域内的多次操作
// 复用同一个连接器实例与会话，避免每个操作重复建客户端 + 重复鉴权往返。
type APIKeyScope interface {
	ListAPIKeys(ctx context.Context, query APIKeyQuery) (*APIKeyPage, error)
	ListAPIKeyGroups(ctx context.Context) ([]APIKeyGroup, error)
	CreateAPIKey(ctx context.Context, req APIKeyCreateRequest) (*APIKey, error)
	UpdateAPIKey(ctx context.Context, id int64, req APIKeyUpdateRequest) (*APIKey, error)
	RevealAPIKey(ctx context.Context, id int64) (string, error)
}

// SessionRefresher 是支持 refresh_token 续期的 connector 可选能力。
type SessionRefresher interface {
	RefreshSession(ctx context.Context, channel *Channel, session *AuthSession) (*AuthSession, error)
}

type ProxySetter interface {
	SetProxy(proxyURL string)
}

// TLSConfigSetter 可选：按渠道关闭证书校验（自签 / IP HTTPS）。
type TLSConfigSetter interface {
	SetTLSInsecureSkipVerify(skip bool)
}

type HTTPConfig struct {
	Timeout   time.Duration
	UserAgent string
}

type HTTPConfigSetter interface {
	SetHTTPConfig(cfg HTTPConfig)
}

// BrowserSessionSetter 可选：注入浏览器清障后的 Cookie / UA（cf_clearance 等），
// 让后续 resty 请求能过 Cloudflare「Just a moment」边缘页。
type BrowserSessionSetter interface {
	SetBrowserSession(userAgent, cookieHeader string)
}

type BrowserHTTPRequest struct {
	Method  string
	URL     string
	Headers map[string]string
	Body    any
}

type BrowserHTTPResponse struct {
	StatusCode int
	Body       []byte
}

type BrowserRequestFunc func(context.Context, BrowserHTTPRequest) (*BrowserHTTPResponse, error)

// BrowserRequestSetter provides a real-browser fallback for requests blocked
// by Cloudflare. Connectors invoke it only after identifying a challenge page.
type BrowserRequestSetter interface {
	SetBrowserRequestFallback(BrowserRequestFunc)
}

// Factory 构造一个全新的 Connector 实例。
type Factory func() Connector

var (
	mu       sync.RWMutex
	registry = map[ChannelType]Factory{}
)

// Register 由子包在 init() 中调用，注册其类型对应的 Connector 构造器。
func Register(t ChannelType, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	registry[t] = f
}

// For 按 ChannelType 取一个新的 Connector。未注册返回错误。
func For(t ChannelType) (Connector, error) {
	mu.RLock()
	defer mu.RUnlock()
	f, ok := registry[t]
	if !ok {
		return nil, fmt.Errorf("connector %q is not registered (did you forget the blank import?)", t)
	}
	return f(), nil
}

// ---- 共享 HTTP Transport 池 ----
//
// resty.New() 每次都会新建独立的 *http.Transport，连接池随客户端一起被丢弃，
// 跨调用完全无法复用 TCP/TLS 连接。这里提供按 (代理, 跳过证书校验) 组合共享的
// Transport 池：代理与 InsecureSkipVerify 都是 Transport 级配置（resty 的
// SetProxy 会原地修改 Transport 的 Proxy 字段），不同组合必须用不同实例，
// 相同组合复用同一实例即可安全共享连接池。池内实例创建后视为只读，任何
// 调用方都不得再修改。键的数量由实际配置过的代理组合决定，天然有界。
//
// 注意：newapi / sub2api 连接器的 resty 客户端在各自子包内自建 Transport，
// 接入本池需要其构造与 SetProxy / SetTLSInsecureSkipVerify 改为按组合取
// SharedProxyTransport（子包改动不在本次范围内）。当前包内消费方：syncer
// 的网关模型探测客户端。
type sharedTransportKey struct {
	proxyURL              string
	insecure              bool
	responseHeaderTimeout time.Duration
}

const defaultResponseHeaderTimeout = 15 * time.Second

var (
	sharedTransportMu sync.Mutex
	sharedTransports  = map[sharedTransportKey]*http.Transport{}
)

// SharedTransport 返回无渠道级代理场景下的共享 Transport（代理跟随环境变量，
// 与 http.DefaultTransport 行为一致）。空代理组合必定构造成功，因此不返回错误。
func SharedTransport(insecureSkipVerify bool) *http.Transport {
	transport, _ := SharedProxyTransport("", insecureSkipVerify)
	return transport
}

// SharedProxyTransport 按 (proxyURL, insecureSkipVerify) 组合取共享 Transport；
// 相同组合返回同一实例以复用底层连接池。返回值必须视为只读。
func SharedProxyTransport(proxyURL string, insecureSkipVerify bool) (*http.Transport, error) {
	return SharedProxyTransportWithResponseHeaderTimeout(proxyURL, insecureSkipVerify, defaultResponseHeaderTimeout)
}

// SharedProxyTransportWithResponseHeaderTimeout includes the response-header
// timeout in the pool key so callers can honor runtime HTTP configuration
// without mutating a Transport shared by other clients.
func SharedProxyTransportWithResponseHeaderTimeout(proxyURL string, insecureSkipVerify bool, responseHeaderTimeout time.Duration) (*http.Transport, error) {
	if responseHeaderTimeout <= 0 {
		responseHeaderTimeout = defaultResponseHeaderTimeout
	}
	key := sharedTransportKey{
		proxyURL: strings.TrimSpace(proxyURL), insecure: insecureSkipVerify,
		responseHeaderTimeout: responseHeaderTimeout,
	}
	sharedTransportMu.Lock()
	defer sharedTransportMu.Unlock()
	if transport, ok := sharedTransports[key]; ok {
		return transport, nil
	}
	transport, err := newSharedTransport(key.proxyURL, key.insecure, key.responseHeaderTimeout)
	if err != nil {
		return nil, err
	}
	sharedTransports[key] = transport
	return transport, nil
}

// newSharedTransport 生成池内新条目。上游操作通常反复请求同一站点，
// MaxIdleConnsPerHost 适度调大（默认值 2 太小）；其余超时对齐常规默认值。
//
// 两个超时设置是配套的、缺一不可：
//   - ResponseHeaderTimeout 必须显式设置：上游（或中间 NAT/LB）可能在客户端无感知的
//     情况下静默丢弃已建立的连接（不发 FIN/RST）。此时请求会一直等到客户端超时才失败。
//   - 必须禁 HTTP/2（ForceAttemptHTTP2=false）：ResponseHeaderTimeout 对 http/1.1
//     会关闭并驱逐池中连接，下次请求重新拨号即可自愈；对 http2 只取消当前流，
//     连接仍留在池里——只要下一次请求在 IdleConnTimeout 之前到来（实测监控 60s 周期
//     下连接只空闲 ~30~45s，永远轮不到空闲驱逐，也攒不够 TCP keepalive 探测失败），
//     就会反复复用这条僵尸连接，形成 100% 失败且永不恢复的假死（实测同一 socket
//     端口连续 4 次 15s 超时都不换）。本应用请求是低频顺序调用，无需 h2 多路复用。
func newSharedTransport(proxyURL string, insecure bool, responseHeaderTimeout time.Duration) (*http.Transport, error) {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		// http/1.1：ResponseHeaderTimeout 会真正关闭并驱逐连接（http2 不会），
		// 保证上游静默断连后下一轮请求自动重新拨号，见上方注释。
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if proxyURL != "" {
		parsed, err := url.Parse(proxyURL)
		if err != nil {
			return nil, fmt.Errorf("shared transport proxy url: %w", err)
		}
		transport.Proxy = http.ProxyURL(parsed)
	}
	if insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // 按渠道显式配置的自签/IP HTTPS 场景
	}
	return transport, nil
}
