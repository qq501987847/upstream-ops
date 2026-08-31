package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/config"
	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

func newPublicPortalTestService(t *testing.T) (*Service, *storage.GatewayKey, string) {
	t.Helper()
	db := openGatewayTestDB(t)
	groups := storage.NewGatewayGroups(db)
	keys := storage.NewGatewayKeys(db)
	usage := storage.NewGatewayUsageLogs(db)

	group := &storage.GatewayGroup{
		Name:              "portal-group",
		Status:            storage.GatewayGroupStatusActive,
		ModelsMode:        storage.GatewayModelsModeManual,
		ModelsJSON:        `[{"id":"visible","vision_enabled":true},{"id":"private-for-key"}]`,
		RateSortDirection: "asc",
	}
	if err := groups.Create(group); err != nil {
		t.Fatalf("create group: %v", err)
	}
	plainKey := "sk-portal-test-key"
	key := &storage.GatewayKey{
		GroupID:   group.ID,
		Name:      "portal-user",
		KeyHash:   HashAPIKey(plainKey),
		KeyPrefix: KeyPrefix(plainKey),
		Status:    storage.GatewayKeyStatusActive,
		Quota:     1,
		// 特意让它超额：调用面会拒绝，但门户必须仍能告诉持有者余额已归零。
		QuotaUsed: 1.25,
	}
	if err := keys.Create(key); err != nil {
		t.Fatalf("create key: %v", err)
	}
	now := time.Now()
	logs := []storage.GatewayUsageLog{
		{
			GatewayKeyID: key.ID, RequestedModel: "visible", Success: true, StatusCode: 200,
			InputTokens: 12, OutputTokens: 8, ActualCost: 0.2, DurationMS: 800,
			CreatedAt: now.Add(-time.Minute), UpstreamURL: "https://secret-upstream.example/v1/chat",
			ErrorDetail: "do not expose", IPAddress: "198.51.100.3", UserAgent: "private-client",
		},
		{
			GatewayKeyID: key.ID, RequestedModel: "failing", Success: false, StatusCode: 503,
			InputTokens: 1, OutputTokens: 0, DurationMS: 9_000, CreatedAt: now.Add(-2 * time.Minute),
			UpstreamURL: "https://another-secret.example", UpstreamErrorBody: "internal failure body",
		},
	}
	for i := range logs {
		if err := usage.Create(&logs[i]); err != nil {
			t.Fatalf("create usage log: %v", err)
		}
	}

	svc := NewService(groups, keys, storage.NewGatewayRoutes(db), usage, nil, nil, nil, nil, nil)
	svc.UpdateGatewayConfig(config.GatewayConfig{
		PublicPortalEnabled:     true,
		PublicModels:            []string{"visible", "failing", "unknown"},
		PublicBaseURL:           "https://gateway.example.com/",
		PublicClientDownloadURL: "https://downloads.example.com/upstreamops-client",
		PublicClientFallbackURL: "https://github.com/example/upstream-ops/releases/latest",
		PointsPerUSD:            10_000,
	})
	return svc, key, plainKey
}

func TestPublicPortalStatusIsPassiveAndDoesNotLeakInternals(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, _, _ := newPublicPortalTestService(t)
	r := gin.New()
	RegisterPublicWithoutRoot(r, svc)

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "secret-upstream") ||
		strings.Contains(rec.Body.String(), "internal failure") ||
		strings.Contains(rec.Body.String(), "198.51.100.3") {
		t.Fatalf("public status leaked internal field: %s", rec.Body.String())
	}
	var payload publicStatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if len(payload.Models) != 3 {
		t.Fatalf("models=%#v", payload.Models)
	}
	if payload.BaseURL != "https://gateway.example.com" {
		t.Fatalf("base URL = %q", payload.BaseURL)
	}
	if payload.ClientDownloadURL != "https://downloads.example.com/upstreamops-client" {
		t.Fatalf("client download URL = %q", payload.ClientDownloadURL)
	}
	if payload.ClientFallbackURL != "https://github.com/example/upstream-ops/releases/latest" {
		t.Fatalf("client fallback URL = %q", payload.ClientFallbackURL)
	}
	got := map[string]publicModelStatus{}
	for _, item := range payload.Models {
		got[item.Model] = item
	}
	if got["visible"].Status != "available" || got["visible"].LatencyBand != "fast" {
		t.Fatalf("visible status=%#v", got["visible"])
	}
	// 没有成功请求的模型不伪造延迟值；故障状态与延迟未知应同时成立。
	if got["failing"].Status != "unavailable" || got["failing"].LatencyBand != "unknown" {
		t.Fatalf("failing status=%#v", got["failing"])
	}
	if got["unknown"].Status != "unknown" || got["unknown"].ObservedAt != nil {
		t.Fatalf("unknown status=%#v", got["unknown"])
	}
}

func TestPublicPortalQuotaExhaustedKeyCanReadOwnSanitizedUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, key, plainKey := newPublicPortalTestService(t)
	r := gin.New()
	RegisterPublicWithoutRoot(r, svc)

	// 额度已超限，但创建只读门户会话仍应成功，方便用户看到余额为零。
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/v1/portal/session", nil)
	loginReq.Header.Set("Authorization", "Bearer "+plainKey)
	r.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("session status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	cookies := loginRec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly {
		t.Fatalf("expected one HttpOnly session cookie, got %#v", cookies)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/portal/account", nil)
	req.AddCookie(cookies[0])
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("account status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, forbidden := range []string{
		"secret-upstream", "another-secret", "internal failure", "private-client", "198.51.100.3", "error_detail", "upstream_url",
	} {
		if strings.Contains(rec.Body.String(), forbidden) {
			t.Fatalf("portal account leaked %q: %s", forbidden, rec.Body.String())
		}
	}
	var payload publicPortalAccountResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode account: %v", err)
	}
	if payload.KeyName != "portal-user" || payload.KeyPrefix != key.KeyPrefix {
		t.Fatalf("identity=%#v", payload)
	}
	if !payload.Balance.Limited || payload.Balance.RemainingPoints == nil || *payload.Balance.RemainingPoints != 0 {
		t.Fatalf("balance=%#v", payload.Balance)
	}
	if payload.Balance.UsedPoints != 12_500 || payload.Balance.PointsPerUSD != 10_000 {
		t.Fatalf("points=%#v", payload.Balance)
	}
	if payload.Usage == nil || payload.Usage.Summary.TotalRequests != 2 || len(payload.Usage.Recent) != 2 {
		t.Fatalf("usage=%#v", payload.Usage)
	}

	// 模型测试接口只读当前分组目录，返回标准 OpenAI list DTO，不触发上游请求。
	modelsRec := httptest.NewRecorder()
	modelsReq := httptest.NewRequest(http.MethodGet, "/v1/portal/models", nil)
	modelsReq.AddCookie(cookies[0])
	r.ServeHTTP(modelsRec, modelsReq)
	if modelsRec.Code != http.StatusOK {
		t.Fatalf("portal models status=%d body=%s", modelsRec.Code, modelsRec.Body.String())
	}
	for _, forbidden := range []string{"secret-upstream", "private-client", "upstream_url"} {
		if strings.Contains(modelsRec.Body.String(), forbidden) {
			t.Fatalf("portal models leaked %q: %s", forbidden, modelsRec.Body.String())
		}
	}
	var modelsPayload publicPortalModelsResponse
	if err := json.Unmarshal(modelsRec.Body.Bytes(), &modelsPayload); err != nil {
		t.Fatalf("decode portal models: %v", err)
	}
	if modelsPayload.Object != "list" || len(modelsPayload.Data) != 2 {
		t.Fatalf("portal models payload=%#v", modelsPayload)
	}
	if modelsPayload.Data[0].ID != "private-for-key" || modelsPayload.Data[1].ID != "visible" {
		t.Fatalf("portal models data=%#v", modelsPayload.Data)
	}
	for _, model := range modelsPayload.Data {
		if model.Object != "model" {
			t.Fatalf("portal model object=%#v", model)
		}
	}
	headerModelsRec := httptest.NewRecorder()
	headerModelsReq := httptest.NewRequest(http.MethodGet, "/v1/portal/models", nil)
	headerModelsReq.Header.Set("X-API-Key", plainKey)
	r.ServeHTTP(headerModelsRec, headerModelsReq)
	if headerModelsRec.Code != http.StatusOK {
		t.Fatalf("header portal models status=%d body=%s", headerModelsRec.Code, headerModelsRec.Body.String())
	}

	// 没有会话或请求头时，测试接口与门户账户接口一样不公开模型目录。
	unauthModelsRec := httptest.NewRecorder()
	r.ServeHTTP(unauthModelsRec, httptest.NewRequest(http.MethodGet, "/v1/portal/models", nil))
	if unauthModelsRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated portal models status=%d body=%s", unauthModelsRec.Code, unauthModelsRec.Body.String())
	}

	// 直接 Header 查询同样可用，满足脚本/API 场景且不依赖浏览器 Cookie。
	directRec := httptest.NewRecorder()
	directReq := httptest.NewRequest(http.MethodGet, "/v1/portal/account", nil)
	directReq.Header.Set("X-API-Key", plainKey)
	r.ServeHTTP(directRec, directReq)
	if directRec.Code != http.StatusOK {
		t.Fatalf("direct account status=%d body=%s", directRec.Code, directRec.Body.String())
	}

	// 兼容 /v1/usage 也必须走同一套脱敏 DTO，不能把旧的原始 usage log 暴露回去。
	usageRec := httptest.NewRecorder()
	usageReq := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	usageReq.Header.Set("Authorization", "Bearer "+plainKey)
	r.ServeHTTP(usageRec, usageReq)
	if usageRec.Code != http.StatusOK {
		t.Fatalf("usage status=%d body=%s", usageRec.Code, usageRec.Body.String())
	}
	for _, forbidden := range []string{"secret-upstream", "another-secret", "error_detail", "upstream_url", "ip_address"} {
		if strings.Contains(usageRec.Body.String(), forbidden) {
			t.Fatalf("/v1/usage leaked %q: %s", forbidden, usageRec.Body.String())
		}
	}

	// 管理员停用 Key 后，既有会话也必须立即失效。
	key.Status = storage.GatewayKeyStatusDisabled
	if err := svc.Keys.Update(key); err != nil {
		t.Fatalf("disable key: %v", err)
	}
	disabledRec := httptest.NewRecorder()
	disabledReq := httptest.NewRequest(http.MethodGet, "/v1/portal/account", nil)
	disabledReq.AddCookie(cookies[0])
	r.ServeHTTP(disabledRec, disabledReq)
	if disabledRec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled key should revoke session: status=%d body=%s", disabledRec.Code, disabledRec.Body.String())
	}
}

func TestPublicPortalClientConfigContainsBootstrapDataAndNoCache(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, _, plainKey := newPublicPortalTestService(t)
	r := gin.New()
	RegisterPublicWithoutRoot(r, svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/portal/client-config", nil)
	req.Header.Set("Authorization", "Bearer "+plainKey)
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("client config status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control=%q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); !strings.Contains(got, "upstreamops-client-profile.json") {
		t.Fatalf("content-disposition=%q", got)
	}
	var payload portalClientConfigResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode client config: %v", err)
	}
	if payload.Object != "upstream_ops_client_config" || payload.Version != 1 {
		t.Fatalf("identity=%#v", payload)
	}
	if payload.APIKey != plainKey || payload.BaseURL != "https://gateway.example.com" {
		t.Fatalf("bootstrap credentials/url=%#v", payload)
	}
	if payload.API.ChatCompletions != "https://gateway.example.com/v1/chat/completions" ||
		payload.API.Models != "https://gateway.example.com/v1/models" {
		t.Fatalf("api endpoints=%#v", payload.API)
	}
	if payload.Defaults.Stream || payload.Defaults.Temperature != nil {
		t.Fatalf("unsafe request defaults=%#v", payload.Defaults)
	}
	if len(payload.Models) != 2 || payload.Models[1].ID != "visible" || !payload.Models[1].SupportsImages {
		t.Fatalf("models=%#v", payload.Models)
	}
	if payload.Usage == nil || payload.Usage.Summary.TotalRequests != 2 || payload.Balance.RemainingPoints == nil {
		t.Fatalf("account snapshot=%#v", payload)
	}

	// A portal cookie alone cannot be exchanged for a credential-bearing profile.
	loginRec := httptest.NewRecorder()
	loginReq := httptest.NewRequest(http.MethodPost, "/v1/portal/session", nil)
	loginReq.Header.Set("Authorization", "Bearer "+plainKey)
	r.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("session status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	cookieOnly := httptest.NewRecorder()
	cookieReq := httptest.NewRequest(http.MethodGet, "/v1/portal/client-config", nil)
	cookieReq.AddCookie(loginRec.Result().Cookies()[0])
	r.ServeHTTP(cookieOnly, cookieReq)
	if cookieOnly.Code != http.StatusUnauthorized || strings.Contains(cookieOnly.Body.String(), plainKey) {
		t.Fatalf("cookie-only export should be rejected: status=%d body=%s", cookieOnly.Code, cookieOnly.Body.String())
	}
}

func TestPublicPortalClientConfigRequiresBaseURL(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, _, plainKey := newPublicPortalTestService(t)
	svc.UpdateGatewayConfig(config.GatewayConfig{PublicPortalEnabled: true, PointsPerUSD: 10_000})
	r := gin.New()
	RegisterPublicWithoutRoot(r, svc)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/portal/client-config", nil)
	req.Header.Set("X-API-Key", plainKey)
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "base url") {
		t.Fatalf("missing base URL status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPublicPortalWorkBuddyExportMatchesDocumentedShape(t *testing.T) {
	gin.SetMode(gin.TestMode)
	svc, _, plainKey := newPublicPortalTestService(t)
	r := gin.New()
	RegisterPublicWithoutRoot(r, svc)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/portal/workbuddy", nil)
	req.Header.Set("Authorization", "Bearer "+plainKey)
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("workbuddy status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("cache-control=%q", got)
	}
	if got := rec.Header().Get("Content-Disposition"); !strings.Contains(got, "models.json") {
		t.Fatalf("content-disposition=%q", got)
	}
	var payload workBuddyConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode workbuddy config: %v", err)
	}
	if len(payload.Models) != 2 || len(payload.AvailableModels) != 2 {
		t.Fatalf("workbuddy models=%#v", payload)
	}
	if payload.Models[0].APIKey != plainKey || payload.Models[0].URL != "https://gateway.example.com/v1/chat/completions" {
		t.Fatalf("workbuddy connection=%#v", payload.Models[0])
	}
	if !payload.Models[1].SupportsImages || !payload.Models[1].SupportsToolCall {
		t.Fatalf("workbuddy capabilities=%#v", payload.Models[1])
	}

	missingKey := httptest.NewRecorder()
	r.ServeHTTP(missingKey, httptest.NewRequest(http.MethodPost, "/v1/portal/workbuddy", nil))
	if missingKey.Code != http.StatusUnauthorized || strings.Contains(missingKey.Body.String(), plainKey) {
		t.Fatalf("credential-less export status=%d body=%s", missingKey.Code, missingKey.Body.String())
	}
}

func TestPublicPortalDisabledIsNotDiscoverable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openGatewayTestDB(t)
	svc := NewService(
		storage.NewGatewayGroups(db), storage.NewGatewayKeys(db), storage.NewGatewayRoutes(db),
		storage.NewGatewayUsageLogs(db), nil, nil, nil, nil, nil,
	)
	r := gin.New()
	RegisterPublicWithoutRoot(r, svc)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	modelsRec := httptest.NewRecorder()
	r.ServeHTTP(modelsRec, httptest.NewRequest(http.MethodGet, "/v1/portal/models", nil))
	if modelsRec.Code != http.StatusNotFound {
		t.Fatalf("portal models status=%d body=%s", modelsRec.Code, modelsRec.Body.String())
	}
}
