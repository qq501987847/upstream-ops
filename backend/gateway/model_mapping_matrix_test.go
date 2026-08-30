package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bejix/upstream-ops/backend/gateway/protocol"
	"github.com/gin-gonic/gin"
)

// Model mappings are an internal routing detail. Every protocol path must
// expose the model requested by the client, including converted SSE frames.
func TestMappedModelIsPreservedAcrossAllGatewayStreamProtocols(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		clientModel   = "client-visible"
		upstreamModel = "vendor-real"
	)

	type streamCase struct {
		name      string
		inbound   protocol.Kind
		upstream  protocol.Kind
		converted bool
	}
	cases := []streamCase{
		{name: "chat same", inbound: protocol.KindOpenAIChat, upstream: protocol.KindOpenAIChat},
		{name: "responses same", inbound: protocol.KindOpenAIResponses, upstream: protocol.KindOpenAIResponses},
		{name: "anthropic same", inbound: protocol.KindAnthropic, upstream: protocol.KindAnthropic},
		{name: "chat from anthropic", inbound: protocol.KindOpenAIChat, upstream: protocol.KindAnthropic, converted: true},
		{name: "chat from responses", inbound: protocol.KindOpenAIChat, upstream: protocol.KindOpenAIResponses, converted: true},
		{name: "responses from chat", inbound: protocol.KindOpenAIResponses, upstream: protocol.KindOpenAIChat, converted: true},
		{name: "responses from anthropic", inbound: protocol.KindOpenAIResponses, upstream: protocol.KindAnthropic, converted: true},
		{name: "anthropic from chat", inbound: protocol.KindAnthropic, upstream: protocol.KindOpenAIChat, converted: true},
		{name: "anthropic from responses", inbound: protocol.KindAnthropic, upstream: protocol.KindOpenAIResponses, converted: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				for _, frame := range mappedModelUpstreamFrames(tc.upstream, upstreamModel) {
					_, _ = io.WriteString(w, frame)
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				}
			}))
			defer upstream.Close()

			recorder := httptest.NewRecorder()
			ctx, _ := gin.CreateTestContext(recorder)
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/test", strings.NewReader(`{"model":"client-visible","stream":true}`))

			result := (&Service{}).runtime().forwardStreamWithModels(
				ctx.Request.Context(), ctx,
				&upstreamTarget{BaseURL: upstream.URL, APIKey: "test-key"},
				"/v1/test", http.MethodPost,
				http.Header{"Content-Type": []string{"application/json"}},
				[]byte(`{"model":"vendor-real","stream":true}`),
				tc.inbound, tc.upstream, clientModel, upstreamModel, tc.converted, 0,
			)
			if result.Err != nil || result.StreamErr != nil {
				t.Fatalf("stream result: err=%v stream_err=%v", result.Err, result.StreamErr)
			}
			if !result.Committed || !result.DownstreamComplete {
				t.Fatalf("incomplete stream result: committed=%v complete=%v body=%s", result.Committed, result.DownstreamComplete, recorder.Body.String())
			}

			body := recorder.Body.String()
			if !strings.Contains(body, clientModel) {
				t.Fatalf("client model missing from %s: %s", tc.name, body)
			}
			if strings.Contains(body, upstreamModel) {
				t.Fatalf("upstream model leaked from %s: %s", tc.name, body)
			}
		})
	}
}

func TestMappedModelIsPreservedAcrossAllGatewayJSONProtocols(t *testing.T) {
	const (
		clientModel   = "client-visible"
		upstreamModel = "vendor-real"
	)

	type responseCase struct {
		name      string
		inbound   protocol.Kind
		upstream  protocol.Kind
		converted bool
	}
	cases := []responseCase{
		{name: "chat same", inbound: protocol.KindOpenAIChat, upstream: protocol.KindOpenAIChat},
		{name: "responses same", inbound: protocol.KindOpenAIResponses, upstream: protocol.KindOpenAIResponses},
		{name: "anthropic same", inbound: protocol.KindAnthropic, upstream: protocol.KindAnthropic},
		{name: "chat from anthropic", inbound: protocol.KindOpenAIChat, upstream: protocol.KindAnthropic, converted: true},
		{name: "chat from responses", inbound: protocol.KindOpenAIChat, upstream: protocol.KindOpenAIResponses, converted: true},
		{name: "responses from chat", inbound: protocol.KindOpenAIResponses, upstream: protocol.KindOpenAIChat, converted: true},
		{name: "responses from anthropic", inbound: protocol.KindOpenAIResponses, upstream: protocol.KindAnthropic, converted: true},
		{name: "anthropic from chat", inbound: protocol.KindAnthropic, upstream: protocol.KindOpenAIChat, converted: true},
		{name: "anthropic from responses", inbound: protocol.KindAnthropic, upstream: protocol.KindOpenAIResponses, converted: true},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			upstreamBody := mappedModelJSONResponse(tc.upstream, upstreamModel)
			clientBody := (&Service{}).convertUpstreamResponse(
				upstreamBody, tc.inbound, tc.upstream, clientModel, false, tc.converted,
			)
			clientBody = RewriteResponseModel(clientBody, upstreamModel, clientModel)
			if !strings.Contains(string(clientBody), clientModel) {
				t.Fatalf("client model missing: %s", clientBody)
			}
			if strings.Contains(string(clientBody), upstreamModel) {
				t.Fatalf("upstream model leaked: %s", clientBody)
			}
			if !jsonBodyIsValid(clientBody) {
				t.Fatalf("invalid client JSON: %s", clientBody)
			}
		})
	}
}

func mappedModelJSONResponse(kind protocol.Kind, model string) []byte {
	modelJSON := fmt.Sprintf("%q", model)
	switch protocol.NormalizeKind(kind) {
	case protocol.KindAnthropic:
		return []byte(fmt.Sprintf(`{"id":"msg-1","type":"message","role":"assistant","model":%s,"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`, modelJSON))
	case protocol.KindOpenAIResponses:
		return []byte(fmt.Sprintf(`{"id":"resp-1","object":"response","model":%s,"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`, modelJSON))
	default:
		return []byte(fmt.Sprintf(`{"id":"chat-1","object":"chat.completion","model":%s,"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`, modelJSON))
	}
}

func jsonBodyIsValid(body []byte) bool {
	var value any
	return len(body) > 0 && json.Unmarshal(body, &value) == nil
}

func mappedModelUpstreamFrames(kind protocol.Kind, model string) []string {
	modelJSON := fmt.Sprintf("%q", model)
	switch protocol.NormalizeKind(kind) {
	case protocol.KindAnthropic:
		return []string{
			fmt.Sprintf("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-1\",\"model\":%s,\"role\":\"assistant\",\"content\":[]}}\n\n", modelJSON),
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n",
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
		}
	case protocol.KindOpenAIResponses:
		return []string{
			fmt.Sprintf("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp-1\",\"model\":%s,\"status\":\"in_progress\"}}\n\n", modelJSON),
			"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"type\":\"message\",\"role\":\"assistant\"}}\n\n",
			"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"output_index\":0,\"content_index\":0,\"delta\":\"ok\"}\n\n",
			"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"output_index\":0,\"content_index\":0,\"text\":\"ok\"}\n\n",
			fmt.Sprintf("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-1\",\"model\":%s,\"status\":\"completed\",\"output\":[]}}\n\n", modelJSON),
		}
	default:
		return []string{
			fmt.Sprintf("data: {\"id\":\"chat-1\",\"object\":\"chat.completion.chunk\",\"model\":%s,\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n", modelJSON),
			fmt.Sprintf("data: {\"id\":\"chat-1\",\"object\":\"chat.completion.chunk\",\"model\":%s,\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", modelJSON),
			"data: [DONE]\n\n",
		}
	}
}
