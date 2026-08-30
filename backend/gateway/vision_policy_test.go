package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

func TestRequestHasVisualInputRecognizesSupportedProtocols(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"chat image_url", `{"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}]}]}`, true},
		{"responses input_image", `{"input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}]}`, true},
		{"anthropic image", `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]}]}`, true},
		{"gemini inline data", `{"contents":[{"parts":[{"inlineData":{"mimeType":"image/png","data":"AA=="}}]}]}`, true},
		{"text mentioning image", `{"messages":[{"role":"user","content":"please describe an image_url field"}]}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RequestHasVisualInput([]byte(tc.body)); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestVisionEnabledForModelDefaultsClosedAndUsesStoredAlias(t *testing.T) {
	svc := &Service{}
	rt := &Runtime{Service: svc}
	group := &storage.GatewayGroup{ModelsJSON: `[{"id":"client-alias","source":"sync","vision_enabled":true},{"id":"text-only","source":"custom"}]`}
	if !rt.visionEnabledForModel(group, "client-alias") {
		t.Fatal("stored enabled model should allow vision")
	}
	if rt.visionEnabledForModel(group, "text-only") {
		t.Fatal("unset model should remain closed")
	}
	if rt.visionEnabledForModel(group, "missing") {
		t.Fatal("unknown model should remain closed")
	}
}

func TestGatewayVisionPolicyBlocksBeforeUpstreamUntilModelIsEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"chatcmpl_vision","model":"vendor-real","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	t.Cleanup(upstream.Close)

	svc := newGeminiGatewayTestService(t, upstream.URL)
	r := gin.New()
	RegisterPublicWithoutRoot(r, svc)
	body := `{"model":"client-alias","messages":[{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`

	blocked := httptest.NewRecorder()
	blockedReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	blockedReq.Header.Set("Authorization", "Bearer "+geminiTestKey)
	r.ServeHTTP(blocked, blockedReq)
	if blocked.Code != http.StatusBadRequest || !strings.Contains(blocked.Body.String(), "visual input is not enabled") {
		t.Fatalf("blocked status=%d body=%s", blocked.Code, blocked.Body.String())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("blocked visual request reached upstream %d times", upstreamCalls.Load())
	}

	key, err := svc.Keys.FindByName("gemini-client")
	if err != nil {
		t.Fatalf("find test key: %v", err)
	}
	group, err := svc.Groups.FindByID(key.GroupID)
	if err != nil {
		t.Fatalf("find group: %v", err)
	}
	group.ModelsJSON = `[{"id":"client-alias","source":"sync","vision_enabled":true}]`
	if err := svc.Groups.Update(group); err != nil {
		t.Fatalf("enable vision: %v", err)
	}

	allowed := httptest.NewRecorder()
	allowedReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	allowedReq.Header.Set("Authorization", "Bearer "+geminiTestKey)
	r.ServeHTTP(allowed, allowedReq)
	if allowed.Code != http.StatusOK {
		t.Fatalf("allowed status=%d body=%s", allowed.Code, allowed.Body.String())
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("allowed visual request upstream calls=%d", upstreamCalls.Load())
	}
}
