package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bejix/upstream-ops/backend/gateway/protocol"
	"github.com/gin-gonic/gin"
)

func TestRewriteResponseModelJSONFields(t *testing.T) {
	body := []byte(`{"id":"r1","model":"upstream-model","response":{"model":"upstream-model"},"message":{"model":"upstream-model"},"metadata":{"model":"upstream-model"},"text":"upstream-model"}`)
	got := RewriteResponseModel(body, "upstream-model", "client-alias")

	var decoded map[string]any
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("decode rewritten response: %v", err)
	}
	if decoded["model"] != "client-alias" {
		t.Fatalf("top-level model=%v", decoded["model"])
	}
	if decoded["response"].(map[string]any)["model"] != "client-alias" {
		t.Fatalf("response.model=%v", decoded["response"].(map[string]any)["model"])
	}
	if decoded["message"].(map[string]any)["model"] != "client-alias" {
		t.Fatalf("message.model=%v", decoded["message"].(map[string]any)["model"])
	}
	if decoded["metadata"].(map[string]any)["model"] != "upstream-model" {
		t.Fatalf("metadata.model was rewritten: %v", decoded["metadata"].(map[string]any)["model"])
	}
	if decoded["text"] != "upstream-model" {
		t.Fatalf("text was rewritten: %v", decoded["text"])
	}
}

func TestRewriteResponseModelMismatchLeavesBodyUnchanged(t *testing.T) {
	body := []byte(`{"model":"another-upstream","response":{"model":"another-upstream"}}`)
	got := RewriteResponseModel(body, "upstream-model", "client-alias")
	if string(got) != string(body) {
		t.Fatalf("mismatch changed body: got %s", got)
	}
}

func TestRewriteResponseModelGeminiModelVersion(t *testing.T) {
	body := []byte(`{"candidates":[],"modelVersion":"gemini-upstream","metadata":{"modelVersion":"gemini-upstream"}}`)
	got := RewriteResponseModel(body, "gemini-upstream", "gemini-alias")
	var decoded map[string]any
	if err := json.Unmarshal(got, &decoded); err != nil {
		t.Fatalf("decode rewritten Gemini response: %v", err)
	}
	if decoded["modelVersion"] != "gemini-alias" {
		t.Fatalf("modelVersion=%v", decoded["modelVersion"])
	}
	if decoded["metadata"].(map[string]any)["modelVersion"] != "gemini-upstream" {
		t.Fatalf("metadata.modelVersion was rewritten: %v", decoded["metadata"].(map[string]any)["modelVersion"])
	}
}

func TestRewriteResponseModelSSEFields(t *testing.T) {
	body := []byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"model\":\"upstream-model\"}}\n\ndata: {\"model\":\"upstream-model\",\"choices\":[]}\n\ndata: [DONE]\n\n")
	got := string(RewriteResponseModel(body, "upstream-model", "client-alias"))
	if strings.Contains(got, "upstream-model") {
		t.Fatalf("upstream model leaked: %s", got)
	}
	if strings.Count(got, `"model":"client-alias"`) != 2 {
		t.Fatalf("rewritten model count=%d body=%s", strings.Count(got, `"model":"client-alias"`), got)
	}
	if !strings.Contains(got, "event: response.completed\n") || !strings.Contains(got, "data: [DONE]\n\n") {
		t.Fatalf("SSE framing changed: %s", got)
	}
}

func TestRewriteResponseModelSSEMultilineData(t *testing.T) {
	body := "event: response.completed\ndata: {\ndata: \"model\": \"upstream-model\", \"choices\": []\ndata: }\n\n"
	got := string(RewriteResponseModelSSE([]byte(body), "upstream-model", "client-alias"))
	if !strings.Contains(got, `"model":"client-alias"`) {
		t.Fatalf("multiline payload was not rewritten: %q", got)
	}
	if strings.Contains(got, "upstream-model") {
		t.Fatalf("upstream model leaked in multiline payload: %q", got)
	}
}

func TestForwardStreamWithModelsRestoresMappedModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"chat-1\",\"object\":\"chat.completion.chunk\",\"model\":\"gpt-4o-2024-08-06\",\"choices\":[]}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	svc := &Service{}
	result := svc.runtime().forwardStreamWithModels(
		c.Request.Context(), c,
		&upstreamTarget{BaseURL: upstream.URL, APIKey: "k"},
		"/v1/chat/completions", http.MethodPost,
		http.Header{"Content-Type": []string{"application/json"}},
		[]byte(`{"model":"gpt-4o-2024-08-06","stream":true}`),
		protocol.KindOpenAIChat, protocol.KindOpenAIChat,
		"gpt-4o", "gpt-4o-2024-08-06", false, 0,
	)
	if result.Err != nil || result.StreamErr != nil {
		t.Fatalf("stream result: err=%v stream_err=%v", result.Err, result.StreamErr)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"model":"gpt-4o"`) {
		t.Fatalf("client model missing: %s", body)
	}
	if strings.Contains(body, "gpt-4o-2024-08-06") {
		t.Fatalf("mapped upstream model leaked: %s", body)
	}
}

func TestForwardConvertedStreamWithModelsRestoresMappedModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-1\",\"model\":\"claude-sonnet-4-20250514\",\"content\":[]}}\n\n")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n")
		_, _ = io.WriteString(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer upstream.Close()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	svc := &Service{}
	result := svc.runtime().forwardStreamWithModels(
		c.Request.Context(), c,
		&upstreamTarget{BaseURL: upstream.URL, APIKey: "k"},
		"/v1/chat/completions", http.MethodPost,
		http.Header{"Content-Type": []string{"application/json"}},
		[]byte(`{"model":"claude-sonnet-4-20250514","stream":true}`),
		protocol.KindOpenAIChat, protocol.KindAnthropic,
		"client-alias", "claude-sonnet-4-20250514", true, 0,
	)
	if result.Err != nil || result.StreamErr != nil {
		t.Fatalf("stream result: err=%v stream_err=%v", result.Err, result.StreamErr)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"model":"client-alias"`) {
		t.Fatalf("client model missing after conversion: %s", body)
	}
	if strings.Contains(body, "claude-sonnet-4-20250514") {
		t.Fatalf("upstream model leaked after conversion: %s", body)
	}
}
