package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

const (
	geminiTestClientModel = "client-alias"
	geminiTestUpstream    = "vendor-real"
	geminiTestKey         = "sk-gemini-gateway-test"
)

func newGeminiGatewayTestService(t *testing.T, upstreamURL string) *Service {
	t.Helper()
	db := openGatewayTestDB(t)
	groups := storage.NewGatewayGroups(db)
	keys := storage.NewGatewayKeys(db)
	routes := storage.NewGatewayRoutes(db)
	providers := storage.NewGatewayProviders(db)
	cipher, err := crypto.NewCipher("gemini-gateway-test-secret")
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}

	group := &storage.GatewayGroup{
		Name:              "gemini-test-group",
		Status:            storage.GatewayGroupStatusActive,
		ModelsMode:        storage.GatewayModelsModeManual,
		ModelsJSON:        `[{"id":"client-alias"}]`,
		RateSortDirection: "asc",
	}
	if err := groups.Create(group); err != nil {
		t.Fatalf("create group: %v", err)
	}
	upstreamKey, err := cipher.Encrypt("sk-upstream-gemini-test")
	if err != nil {
		t.Fatalf("encrypt upstream key: %v", err)
	}
	provider := &storage.GatewayProvider{
		Name:         "gemini-test-provider",
		BaseURL:      upstreamURL,
		APIKeyCipher: upstreamKey,
		APIKeyHint:   "sk-u…test",
		Enabled:      true,
	}
	if err := providers.Create(provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	if err := routes.SaveForGroup(group.ID, []storage.GatewayRoute{{
		SourceKind:        storage.GatewayRouteSourceProvider,
		GatewayProviderID: provider.ID,
		Weight:            1,
		Enabled:           true,
		RateConvertMode:   "custom",
		RateConvertValue:  1,
		UpstreamProtocol:  storage.GatewayUpstreamProtocolOpenAIChat,
		ModelMappingJSON:  `{"client-alias":"vendor-real"}`,
	}}); err != nil {
		t.Fatalf("save routes: %v", err)
	}
	key := &storage.GatewayKey{
		GroupID:   group.ID,
		Name:      "gemini-client",
		KeyHash:   HashAPIKey(geminiTestKey),
		KeyPrefix: KeyPrefix(geminiTestKey),
		Status:    storage.GatewayKeyStatusActive,
	}
	if err := keys.Create(key); err != nil {
		t.Fatalf("create key: %v", err)
	}

	svc := NewService(groups, keys, routes, storage.NewGatewayUsageLogs(db), nil, nil, nil, cipher, nil)
	svc.SetProviders(providers)
	return svc
}

func newGeminiGatewayTestRouter(t *testing.T, upstreamURL string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	RegisterPublicWithoutRoot(r, newGeminiGatewayTestService(t, upstreamURL))
	return r
}

func TestGeminiGatewayGenerateContentMapsUpstreamAndRestoresAlias(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-upstream-gemini-test" {
			http.Error(w, "wrong upstream credential", http.StatusUnauthorized)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var request map[string]any
		if err := json.Unmarshal(body, &request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request["model"] != geminiTestUpstream {
			http.Error(w, "wrong mapped model", http.StatusBadRequest)
			return
		}
		if request["stream"] != false {
			http.Error(w, "expected non-stream request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl_gemini","model":"vendor-real","choices":[{"index":0,"message":{"role":"assistant","content":"hello Gemini"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
	}))
	t.Cleanup(upstream.Close)
	r := newGeminiGatewayTestRouter(t, upstream.URL)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/client-alias:generateContent", strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Goog-Api-Key", geminiTestKey)
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), geminiTestUpstream) {
		t.Fatalf("upstream model leaked: %s", rec.Body.String())
	}
	var payload struct {
		ModelVersion string `json:"modelVersion"`
		Candidates   []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		UsageMetadata struct {
			Total int `json:"totalTokenCount"`
		} `json:"usageMetadata"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode Gemini response: %v body=%s", err, rec.Body.String())
	}
	if payload.ModelVersion != geminiTestClientModel || len(payload.Candidates) != 1 ||
		len(payload.Candidates[0].Content.Parts) != 1 || payload.Candidates[0].Content.Parts[0].Text != "hello Gemini" ||
		payload.UsageMetadata.Total != 5 {
		t.Fatalf("unexpected Gemini response: %#v", payload)
	}
}

func TestGeminiGatewayStreamGenerateContentRestoresAliasAndUsage(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var request map[string]any
		body, _ := io.ReadAll(r.Body)
		if json.Unmarshal(body, &request) != nil || request["model"] != geminiTestUpstream || request["stream"] != true {
			http.Error(w, "invalid mapped stream request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl_gemini_stream\",\"model\":\"vendor-real\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello \"},\"finish_reason\":null}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl_gemini_stream\",\"model\":\"vendor-real\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Gemini\"},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl_gemini_stream\",\"model\":\"vendor-real\",\"choices\":[],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2,\"total_tokens\":5}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	t.Cleanup(upstream.Close)
	r := newGeminiGatewayTestRouter(t, upstream.URL)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/client-alias:streamGenerateContent?alt=sse", strings.NewReader(`{"contents":[{"parts":[{"text":"hello"}]}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Goog-Api-Key", geminiTestKey)
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if contentType := rec.Header().Get("Content-Type"); !strings.Contains(contentType, "text/event-stream") {
		t.Fatalf("content type=%q body=%s", contentType, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"data:", `"modelVersion":"client-alias"`, `"text":"hello "`, `"text":"Gemini"`, `"totalTokenCount":5`} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream missing %q: %s", want, body)
		}
	}
	for _, forbidden := range []string{geminiTestUpstream, "[DONE]"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("stream leaked %q: %s", forbidden, body)
		}
	}
}

func TestGeminiGatewayModelsDirectoryUsesClientAliases(t *testing.T) {
	r := newGeminiGatewayTestRouter(t, "http://unused.example")

	for _, path := range []string{"/v1beta/models", "/v1beta/models/client-alias"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Goog-Api-Key", geminiTestKey)
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"models/client-alias"`) ||
			!strings.Contains(rec.Body.String(), `"streamGenerateContent"`) ||
			strings.Contains(rec.Body.String(), geminiTestUpstream) {
			t.Fatalf("%s wrong Gemini model directory: %s", path, rec.Body.String())
		}
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1beta/models/missing", nil)
	req.Header.Set("X-Goog-Api-Key", geminiTestKey)
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"status":"NOT_FOUND"`) {
		t.Fatalf("missing model status=%d body=%s", rec.Code, rec.Body.String())
	}
}
