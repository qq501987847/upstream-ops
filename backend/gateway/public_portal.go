// 对外只读门户：匿名模型状态 + API Key 持有者的脱敏用量查询。
//
// 设计约束：
//   - 不复用管理 API 或原始 GatewayUsageLog DTO；它们包含内部供应链和请求指纹。
//   - 余额真实来源仍是 GatewayKey.Quota / QuotaUsed（USD），积分仅做当前汇率折算。
//   - 浏览器提交 API Key 后只保存一个进程内、短期、HttpOnly 的随机会话；之后不再传 Key。
package gateway

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/bejix/upstream-ops/backend/config"
	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

const (
	publicPortalCookieName         = "uh_portal"
	publicPortalSessionTTL         = 8 * time.Hour
	publicPortalStatusCacheTTL     = 30 * time.Second
	publicPortalStatusLookback     = 15 * time.Minute
	publicPortalUsageLookback      = 90 * 24 * time.Hour
	publicPortalRateWindowDuration = time.Minute
	publicPortalAuthLimit          = 10
	publicPortalAnonymousLimit     = 120
	publicPortalClientConfigLimit  = 30
	publicPortalExportLimit        = 5
)

type publicPortalSession struct {
	keyID     uint
	expiresAt time.Time
}

type publicPortalRateWindow struct {
	startedAt time.Time
	count     int
}

type publicStatusCacheEntry struct {
	at      time.Time
	payload publicStatusResponse
}

// publicModelStatus 是刻意窄化的匿名 DTO。永不加入 route/channel/provider/url/error 字段。
type publicModelStatus struct {
	Model       string     `json:"model"`
	Status      string     `json:"status"` // available | degraded | unavailable | unknown
	LatencyBand string     `json:"latency_band"`
	ObservedAt  *time.Time `json:"observed_at,omitempty"`
}

type publicStatusResponse struct {
	Object            string              `json:"object"`
	UpdatedAt         time.Time           `json:"updated_at"`
	BaseURL           string              `json:"base_url"`
	ClientDownloadURL string              `json:"client_download_url,omitempty"`
	ClientFallbackURL string              `json:"client_fallback_url,omitempty"`
	Models            []publicModelStatus `json:"models"`
}

type publicPortalBalance struct {
	Limited         bool     `json:"limited"`
	QuotaUSD        float64  `json:"quota_usd,omitempty"`
	UsedUSD         float64  `json:"used_usd"`
	RemainingUSD    *float64 `json:"remaining_usd,omitempty"`
	PointsPerUSD    float64  `json:"points_per_usd"`
	QuotaPoints     *float64 `json:"quota_points,omitempty"`
	UsedPoints      float64  `json:"used_points"`
	RemainingPoints *float64 `json:"remaining_points,omitempty"`
}

type publicPortalAccountResponse struct {
	Object       string                      `json:"object"`
	KeyName      string                      `json:"key_name"`
	KeyPrefix    string                      `json:"key_prefix"`
	Balance      publicPortalBalance         `json:"balance"`
	Usage        *storage.GatewayPortalUsage `json:"usage"`
	Models       []string                    `json:"models"`
	UsageFrom    time.Time                   `json:"usage_from"`
	UsageTo      time.Time                   `json:"usage_to"`
	ExchangeNote string                      `json:"exchange_note"`
}

// publicPortalModel 是门户模型测试接口的窄 DTO。只返回客户端需要的模型
// 标识，不复用内部模型目录中的来源、路由或渠道字段。
type publicPortalModel struct {
	ID     string `json:"id"`
	Object string `json:"object"`
}

type publicPortalModelsResponse struct {
	Object string              `json:"object"`
	Data   []publicPortalModel `json:"data"`
}

// portalRequestDefaults 是客户端可以安全展示的请求默认值。nil 表示不向
// 下游请求注入该参数，让具体模型/上游自行决定；只有 stream 有明确的网关
// 默认值。把它放进客户端配置，避免客户端凭经验给推理模型塞入不兼容参数。
type portalRequestDefaults struct {
	Stream          bool     `json:"stream"`
	Temperature     *float64 `json:"temperature,omitempty"`
	TopP            *float64 `json:"top_p,omitempty"`
	MaxTokens       *int     `json:"max_tokens,omitempty"`
	ReasoningEffort string   `json:"reasoning_effort,omitempty"`
}

type portalClientModel struct {
	ID               string                `json:"id"`
	Name             string                `json:"name"`
	Vendor           string                `json:"vendor"`
	ChatCompletions  string                `json:"chat_completions_url"`
	SupportsToolCall bool                  `json:"supports_tool_call"`
	SupportsImages   bool                  `json:"supports_images"`
	Defaults         portalRequestDefaults `json:"defaults"`
}

type portalClientAPI struct {
	Models            string `json:"models"`
	Usage             string `json:"usage"`
	ChatCompletions   string `json:"chat_completions"`
	Responses         string `json:"responses"`
	AnthropicMessages string `json:"anthropic_messages"`
}

// portalClientConfigResponse 是给本地客户端导入的配置文件格式。
// APIKey 只在显式 client-config 请求中返回，普通门户 DTO 永远不带它。
type portalClientConfigResponse struct {
	Object       string                      `json:"object"`
	Version      int                         `json:"version"`
	GeneratedAt  time.Time                   `json:"generated_at"`
	BaseURL      string                      `json:"base_url"`
	APIKey       string                      `json:"api_key"`
	KeyName      string                      `json:"key_name"`
	KeyPrefix    string                      `json:"key_prefix"`
	PointsPerUSD float64                     `json:"points_per_usd"`
	Balance      publicPortalBalance         `json:"balance"`
	Usage        *storage.GatewayPortalUsage `json:"usage"`
	Models       []portalClientModel         `json:"models"`
	Available    []string                    `json:"available_models"`
	API          portalClientAPI             `json:"api"`
	Defaults     portalRequestDefaults       `json:"defaults"`
}

// workBuddyConfig mirrors the documented ~/.workbuddy/models.json shape.
// The API key is intentionally only emitted from the explicit export endpoint;
// it is never part of the normal portal account DTO.
type workBuddyConfig struct {
	Models          []workBuddyModel `json:"models"`
	AvailableModels []string         `json:"availableModels"`
}

type workBuddyModel struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Vendor           string `json:"vendor"`
	APIKey           string `json:"apiKey"`
	URL              string `json:"url"`
	SupportsToolCall bool   `json:"supportsToolCall"`
	SupportsImages   bool   `json:"supportsImages"`
}

func (rt *Runtime) publicPortalConfig() config.GatewayConfig {
	return rt.gatewayRuntime()
}

func (rt *Runtime) publicPortalEnabled() bool {
	return rt.publicPortalConfig().PublicPortalEnabled
}

// HandlePublicStatus GET /v1/status。禁用门户时统一返回 404，避免暴露未启用能力。
func (rt *Runtime) HandlePublicStatus(c *gin.Context) {
	if !rt.publicPortalEnabled() {
		c.Status(http.StatusNotFound)
		return
	}
	if !rt.allowPublicPortalRequest(c, publicPortalAnonymousLimit) {
		c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many requests"})
		return
	}

	rt.publicPortalMu.Lock()
	cache := rt.publicStatusCache
	rt.publicPortalMu.Unlock()
	if !cache.at.IsZero() && time.Since(cache.at) < publicPortalStatusCacheTTL {
		c.Header("Cache-Control", "public, max-age=15")
		c.JSON(http.StatusOK, cache.payload)
		return
	}

	cfg := rt.publicPortalConfig()
	now := time.Now()
	rows, err := rt.Usage.PublicModelHealth(cfg.PublicModels, now.Add(-publicPortalStatusLookback))
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "status temporarily unavailable"})
		return
	}
	byModel := make(map[string]storage.GatewayPublicModelHealth, len(rows))
	for _, row := range rows {
		byModel[row.Model] = row
	}
	models := make([]publicModelStatus, 0, len(cfg.PublicModels))
	for _, model := range cfg.PublicModels {
		row, observed := byModel[model]
		status := publicModelStatus{Model: model, Status: "unknown", LatencyBand: "unknown"}
		if observed && !row.LastObservedAt.IsZero() {
			at := row.LastObservedAt
			status.ObservedAt = &at
			status.LatencyBand = publicLatencyBand(row.AverageDurationMS)
			switch {
			case row.SuccessCount == 0 && row.FailureCount > 0:
				status.Status = "unavailable"
			case row.FailureCount > row.SuccessCount || row.FailureCount >= 3:
				status.Status = "degraded"
			case row.SuccessCount > 0:
				status.Status = "available"
			}
		}
		models = append(models, status)
	}
	payload := publicStatusResponse{
		Object:            "gateway_status",
		UpdatedAt:         now,
		BaseURL:           cfg.PublicBaseURL,
		ClientDownloadURL: cfg.PublicClientDownloadURL,
		ClientFallbackURL: cfg.PublicClientFallbackURL,
		Models:            models,
	}
	rt.publicPortalMu.Lock()
	rt.publicStatusCache = publicStatusCacheEntry{at: now, payload: payload}
	rt.publicPortalMu.Unlock()
	c.Header("Cache-Control", "public, max-age=15")
	c.JSON(http.StatusOK, payload)
}

func publicLatencyBand(ms float64) string {
	switch {
	case ms <= 0:
		return "unknown"
	case ms < 2_000:
		return "fast"
	case ms < 8_000:
		return "normal"
	default:
		return "slow"
	}
}

// HandlePortalSession POST /v1/portal/session。
// Key 只接受 Authorization: Bearer 或 X-API-Key；禁止 JSON/URL 字段，以免落入日志或历史。
func (rt *Runtime) HandlePortalSession(c *gin.Context) {
	if !rt.publicPortalEnabled() {
		c.Status(http.StatusNotFound)
		return
	}
	if !rt.allowPublicPortalRequest(c, publicPortalAuthLimit) {
		c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many requests"})
		return
	}
	auth, err := rt.authenticatePortal(c)
	if err != nil {
		// 为避免枚举 Key，统一认证失败信息，不回显具体的 disabled/quota/group 原因。
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid or unavailable api key"})
		return
	}
	token, err := randomPublicPortalToken()
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "unable to create portal session"})
		return
	}
	now := time.Now()
	rt.publicPortalMu.Lock()
	rt.ensurePublicPortalStateLocked()
	rt.prunePublicPortalStateLocked(now)
	rt.publicPortalSessions[token] = publicPortalSession{keyID: auth.Key.ID, expiresAt: now.Add(publicPortalSessionTTL)}
	rt.publicPortalMu.Unlock()
	// Lax 足以满足同站点 SPA 登录；HttpOnly 保证浏览器脚本无法读取会话 token。
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(publicPortalCookieName, token, int(publicPortalSessionTTL.Seconds()), "/", "", publicPortalCookieSecure(c), true)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"object": "portal_session", "expires_at": now.Add(publicPortalSessionTTL)})
}

func (rt *Runtime) HandlePortalSessionLogout(c *gin.Context) {
	if !rt.publicPortalEnabled() {
		c.Status(http.StatusNotFound)
		return
	}
	if token, err := c.Cookie(publicPortalCookieName); err == nil && token != "" {
		rt.publicPortalMu.Lock()
		delete(rt.publicPortalSessions, token)
		rt.publicPortalMu.Unlock()
	}
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(publicPortalCookieName, "", -1, "/", "", publicPortalCookieSecure(c), true)
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// HandlePortalAccount GET /v1/portal/account。优先短期 HttpOnly session；
// 程序化客户端可继续使用 Header Key，因此不需要模拟网页登录流程。
func (rt *Runtime) HandlePortalAccount(c *gin.Context) {
	if !rt.publicPortalEnabled() {
		c.Status(http.StatusNotFound)
		return
	}
	if !rt.allowPublicPortalRequest(c, publicPortalAnonymousLimit) {
		c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many requests"})
		return
	}
	key, group, err := rt.portalAuthenticatedKey(c)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "portal authentication required"})
		return
	}
	// group 只用于检验存活和当前状态，不包含在响应 DTO 中。
	if group == nil || group.Status != storage.GatewayGroupStatusActive {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "portal authentication required"})
		return
	}
	to := time.Now()
	from := to.Add(-publicPortalUsageLookback)
	usage, err := rt.Usage.PortalUsage(key.ID, from, to, 50)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "usage temporarily unavailable"})
		return
	}
	models, err := rt.portalModelsForGroup(group)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "models temporarily unavailable"})
		return
	}
	cfg := rt.publicPortalConfig()
	balance := makePortalBalance(key, cfg.PointsPerUSD)
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, publicPortalAccountResponse{
		Object:       "gateway_portal_account",
		KeyName:      key.Name,
		KeyPrefix:    key.KeyPrefix,
		Balance:      balance,
		Usage:        usage,
		Models:       models,
		UsageFrom:    from,
		UsageTo:      to,
		ExchangeNote: "积分按当前管理员设置的兑换比例折算；真实配额与扣费以 USD 为准。",
	})
}

// HandlePortalModels GET /v1/portal/models。
//
// 这是门户里的安全模型目录测试接口：它只读取当前 Key 所属组已保存的
// 模型目录，不调用上游 /v1/models，因此不会因为用户点击测试而增加探测成本。
// 返回值保持 OpenAI 模型列表格式，便于直接核对调用地址是否可用。
func (rt *Runtime) HandlePortalModels(c *gin.Context) {
	if !rt.publicPortalEnabled() {
		c.Status(http.StatusNotFound)
		return
	}
	if !rt.allowPublicPortalRequest(c, publicPortalAnonymousLimit) {
		c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many requests"})
		return
	}
	_, group, err := rt.portalAuthenticatedKey(c)
	if err != nil || group == nil || group.Status != storage.GatewayGroupStatusActive {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "portal authentication required"})
		return
	}
	models, err := rt.portalModelsForGroup(group)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "models temporarily unavailable"})
		return
	}
	data := make([]publicPortalModel, 0, len(models))
	for _, model := range models {
		data = append(data, publicPortalModel{ID: model, Object: "model"})
	}
	c.Header("Cache-Control", "private, no-store")
	c.JSON(http.StatusOK, publicPortalModelsResponse{Object: "list", Data: data})
}

// HandlePortalClientConfig GET /v1/portal/client-config。
//
// 这是本地客户端的导入契约。与只读门户会话不同，它必须再次携带原始
// API Key，因为响应会写入本机配置文件并包含可调用凭据。响应禁止缓存。
func (rt *Runtime) HandlePortalClientConfig(c *gin.Context) {
	if !rt.publicPortalEnabled() {
		c.Status(http.StatusNotFound)
		return
	}
	if !rt.allowPublicPortalRequest(c, publicPortalClientConfigLimit) {
		c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many requests"})
		return
	}
	rawKey := portalRawAPIKey(c)
	if rawKey == "" {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "api key required for client config"})
		return
	}
	auth, err := rt.authenticatePortal(c)
	if err != nil || auth == nil || auth.Key == nil || auth.Group == nil {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "portal authentication required"})
		return
	}
	if HashAPIKey(rawKey) != auth.Key.KeyHash {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "portal authentication required"})
		return
	}

	baseURL := strings.TrimRight(strings.TrimSpace(rt.publicPortalConfig().PublicBaseURL), "/")
	if baseURL == "" {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "public api base url is not configured"})
		return
	}
	items := rt.portalModelItemsForGroup(auth.Group)
	if len(items) == 0 {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "no models are configured for this gateway group"})
		return
	}

	to := time.Now()
	from := to.Add(-publicPortalUsageLookback)
	usage, err := rt.Usage.PortalUsage(auth.Key.ID, from, to, 50)
	if err != nil {
		c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "usage temporarily unavailable"})
		return
	}
	cfg := rt.publicPortalConfig()
	defaults := portalRequestDefaults{Stream: false}
	models := make([]portalClientModel, 0, len(items))
	available := make([]string, 0, len(items))
	for _, item := range items {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		models = append(models, portalClientModel{
			ID:               id,
			Name:             id,
			Vendor:           "UpstreamOps",
			ChatCompletions:  baseURL + "/v1/chat/completions",
			SupportsToolCall: true,
			SupportsImages:   item.VisionEnabled,
			Defaults:         defaults,
		})
		available = append(available, id)
	}
	if len(models) == 0 {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "no models are configured for this gateway group"})
		return
	}

	payload := portalClientConfigResponse{
		Object:       "upstream_ops_client_config",
		Version:      1,
		GeneratedAt:  to,
		BaseURL:      baseURL,
		APIKey:       rawKey,
		KeyName:      auth.Key.Name,
		KeyPrefix:    auth.Key.KeyPrefix,
		PointsPerUSD: cfg.PointsPerUSD,
		Balance:      makePortalBalance(auth.Key, cfg.PointsPerUSD),
		Usage:        usage,
		Models:       models,
		Available:    available,
		API: portalClientAPI{
			Models:            baseURL + "/v1/models",
			Usage:             baseURL + "/v1/usage",
			ChatCompletions:   baseURL + "/v1/chat/completions",
			Responses:         baseURL + "/v1/responses",
			AnthropicMessages: baseURL + "/v1/messages",
		},
		Defaults: defaults,
	}
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Disposition", `attachment; filename="upstreamops-client-profile.json"`)
	c.JSON(http.StatusOK, payload)
}

// HandlePortalWorkBuddy POST /v1/portal/workbuddy。
//
// WorkBuddy reads custom models from ~/.workbuddy/models.json; it has no
// stable remote-import API. Generate that file on demand, but require the
// caller to send the raw key again. A stolen HttpOnly portal session therefore
// cannot be exchanged for the gateway key without re-authentication.
func (rt *Runtime) HandlePortalWorkBuddy(c *gin.Context) {
	if !rt.publicPortalEnabled() {
		c.Status(http.StatusNotFound)
		return
	}
	if !rt.allowPublicPortalRequest(c, publicPortalExportLimit) {
		c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"error": "too many requests"})
		return
	}

	key, group, err := rt.portalAuthenticatedKey(c)
	if err != nil || key == nil || group == nil || group.Status != storage.GatewayGroupStatusActive {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "portal authentication required"})
		return
	}
	rawKey := portalRawAPIKey(c)
	if rawKey == "" {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "api key required for export"})
		return
	}
	// portalAuthenticatedKey already checked the hash. Keep this comparison
	// explicit so future auth changes cannot accidentally export another key.
	if HashAPIKey(rawKey) != key.KeyHash {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "portal authentication required"})
		return
	}

	baseURL := strings.TrimRight(strings.TrimSpace(rt.publicPortalConfig().PublicBaseURL), "/")
	if baseURL == "" {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "public api base url is not configured"})
		return
	}
	items := rt.portalModelItemsForGroup(group)
	if len(items) == 0 {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "no models are configured for this gateway group"})
		return
	}

	models := make([]workBuddyModel, 0, len(items))
	available := make([]string, 0, len(items))
	for _, item := range items {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			continue
		}
		models = append(models, workBuddyModel{
			ID:               id,
			Name:             id,
			Vendor:           "UpstreamOps",
			APIKey:           rawKey,
			URL:              baseURL + "/v1/chat/completions",
			SupportsToolCall: true,
			SupportsImages:   item.VisionEnabled,
		})
		available = append(available, id)
	}
	if len(models) == 0 {
		c.AbortWithStatusJSON(http.StatusConflict, gin.H{"error": "no models are configured for this gateway group"})
		return
	}

	// This response contains a live credential by design. Prevent browser,
	// intermediary, and content-sniffing caches from retaining it.
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Disposition", `attachment; filename="models.json"`)
	c.JSON(http.StatusOK, workBuddyConfig{Models: models, AvailableModels: available})
}

func makePortalBalance(key *storage.GatewayKey, pointsPerUSD float64) publicPortalBalance {
	if pointsPerUSD <= 0 {
		pointsPerUSD = config.DefaultGatewayPointsPerUSD
	}
	used := key.QuotaUsed
	out := publicPortalBalance{
		Limited:      key.Quota > 0,
		UsedUSD:      used,
		PointsPerUSD: pointsPerUSD,
		UsedPoints:   used * pointsPerUSD,
	}
	if key.Quota <= 0 {
		return out
	}
	quota := key.Quota
	remaining := quota - used
	if remaining < 0 {
		remaining = 0
	}
	quotaPoints := quota * pointsPerUSD
	remainingPoints := remaining * pointsPerUSD
	out.QuotaUSD = quota
	out.RemainingUSD = &remaining
	out.QuotaPoints = &quotaPoints
	out.RemainingPoints = &remainingPoints
	return out
}

func (rt *Runtime) portalAuthenticatedKey(c *gin.Context) (*storage.GatewayKey, *storage.GatewayGroup, error) {
	if portalRawAPIKey(c) != "" {
		auth, err := rt.authenticatePortal(c)
		if err != nil {
			return nil, nil, err
		}
		return auth.Key, auth.Group, nil
	}
	token, err := c.Cookie(publicPortalCookieName)
	if err != nil || token == "" {
		return nil, nil, errors.New("missing portal session")
	}
	now := time.Now()
	rt.publicPortalMu.Lock()
	session, ok := rt.publicPortalSessions[token]
	if ok && !session.expiresAt.After(now) {
		delete(rt.publicPortalSessions, token)
		ok = false
	}
	rt.publicPortalMu.Unlock()
	if !ok {
		return nil, nil, errors.New("expired portal session")
	}
	key, err := rt.Keys.FindByID(session.keyID)
	if err != nil || key.Status != storage.GatewayKeyStatusActive {
		return nil, nil, errors.New("unavailable api key")
	}
	group, err := rt.Groups.FindByID(key.GroupID)
	if err != nil {
		return nil, nil, errors.New("unavailable group")
	}
	return key, group, nil
}

// authenticatePortal 与数据面 Authenticate 的唯一区别是：不把「额度已用完」当成
// 身份无效。额度耗尽的持有者仍需要看见剩余为 0 的解释，而不是无法登录门户。
func (rt *Runtime) authenticatePortal(c *gin.Context) (*AuthResult, error) {
	raw := portalRawAPIKey(c)
	if raw == "" {
		return nil, errors.New("missing api key")
	}
	key, err := rt.Keys.FindByHash(HashAPIKey(raw))
	if err != nil || key.Status != storage.GatewayKeyStatusActive {
		return nil, errors.New("invalid api key")
	}
	if err := rt.checkIPAccess(c.ClientIP(), key.IPWhitelistJSON, key.IPBlacklistJSON); err != nil {
		return nil, err
	}
	group, err := rt.Groups.FindByID(key.GroupID)
	if err != nil || group.Status != storage.GatewayGroupStatusActive {
		return nil, errors.New("gateway group unavailable")
	}
	return &AuthResult{Key: key, Group: group}, nil
}

func portalRawAPIKey(c *gin.Context) string {
	raw := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(raw) >= 7 && strings.EqualFold(raw[:7], "bearer ") {
		return strings.TrimSpace(raw[7:])
	}
	return strings.TrimSpace(c.GetHeader("x-api-key"))
}

func (rt *Runtime) portalModelsForGroup(group *storage.GatewayGroup) ([]string, error) {
	items := rt.portalModelItemsForGroup(group)
	seen := make(map[string]struct{}, len(items))
	models := make([]string, 0, len(items))
	for _, item := range items {
		name := strings.TrimSpace(item.ID)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		models = append(models, name)
	}
	sort.Strings(models)
	return models, nil
}

// portalModelItemsForGroup returns the same saved, client-visible model list
// used by the portal model test, while retaining capability flags for exports.
func (rt *Runtime) portalModelItemsForGroup(group *storage.GatewayGroup) []ModelListItem {
	if group == nil {
		return []ModelListItem{}
	}
	items := rt.ParseModelsJSON(group.ModelsJSON)
	seen := make(map[string]struct{}, len(items))
	out := make([]ModelListItem, 0, len(items))
	for _, item := range items {
		name := strings.TrimSpace(item.ID)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		item.ID = name
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (rt *Runtime) allowPublicPortalRequest(c *gin.Context, limit int) bool {
	if limit <= 0 {
		return true
	}
	ip := publicPortalClientIP(c)
	now := time.Now()
	rt.publicPortalMu.Lock()
	defer rt.publicPortalMu.Unlock()
	rt.ensurePublicPortalStateLocked()
	rt.prunePublicPortalStateLocked(now)
	state := rt.publicPortalRates[ip]
	if state.startedAt.IsZero() || now.Sub(state.startedAt) >= publicPortalRateWindowDuration {
		state = publicPortalRateWindow{startedAt: now}
	}
	if state.count >= limit {
		rt.publicPortalRates[ip] = state
		return false
	}
	state.count++
	rt.publicPortalRates[ip] = state
	return true
}

func publicPortalClientIP(c *gin.Context) string {
	if ip := net.ParseIP(c.ClientIP()); ip != nil {
		return ip.String()
	}
	return "unknown"
}

// 反代在 TLS 终止后，Go 侧 Request.TLS 会是 nil；此时 X-Forwarded-Proto=https
// 只会让 Cookie 更严格，不会降低安全性。开发环境的纯 HTTP localhost 保持可用。
func publicPortalCookieSecure(c *gin.Context) bool {
	if c.Request.TLS != nil {
		return true
	}
	forwarded := strings.Split(c.GetHeader("X-Forwarded-Proto"), ",")
	return len(forwarded) > 0 && strings.EqualFold(strings.TrimSpace(forwarded[0]), "https")
}

func (rt *Runtime) prunePublicPortalStateLocked(now time.Time) {
	for token, session := range rt.publicPortalSessions {
		if !session.expiresAt.After(now) {
			delete(rt.publicPortalSessions, token)
		}
	}
	for ip, state := range rt.publicPortalRates {
		if now.Sub(state.startedAt) >= publicPortalRateWindowDuration {
			delete(rt.publicPortalRates, ip)
		}
	}
}

// 某些老单元测试会直接构造 Service 字面量而绕过 NewService；对外路径仍保持安全可用，
// 不因 nil map 发生 panic。生产实例在 NewService 时就已初始化。
func (rt *Runtime) ensurePublicPortalStateLocked() {
	if rt.publicPortalSessions == nil {
		rt.publicPortalSessions = make(map[string]publicPortalSession)
	}
	if rt.publicPortalRates == nil {
		rt.publicPortalRates = make(map[string]publicPortalRateWindow)
	}
}

func (rt *Runtime) invalidatePublicStatusCache() {
	if rt == nil || rt.Service == nil {
		return
	}
	rt.publicPortalMu.Lock()
	rt.publicStatusCache = publicStatusCacheEntry{}
	rt.publicPortalMu.Unlock()
}

func randomPublicPortalToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
