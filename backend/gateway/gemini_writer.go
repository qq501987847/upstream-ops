package gateway

import (
	"strings"

	"github.com/bejix/upstream-ops/backend/gateway/protocol"
	"github.com/gin-gonic/gin"
)

// geminiResponseWriter adapts the internal OpenAI Chat response at the outer
// edge only. Keeping routing, retry, billing and model mapping in HandleForward
// avoids a Gemini-only copy of the gateway execution path.
type geminiResponseWriter struct {
	gin.ResponseWriter
	stream bool
	model  string
}

func newGeminiResponseWriter(w gin.ResponseWriter, stream bool, model string) gin.ResponseWriter {
	return &geminiResponseWriter{
		ResponseWriter: w,
		stream:         stream,
		model:          strings.TrimPrefix(strings.TrimSpace(model), "models/"),
	}
}

func (w *geminiResponseWriter) Write(data []byte) (int, error) {
	// The payload is rebuilt, therefore a copied upstream content length is no
	// longer valid. Gin has not committed the headers yet at this point.
	w.Header().Del("Content-Length")

	var out []byte
	if w.stream {
		out = protocol.OpenAIChatSSEToGeminiSSE(data, w.model)
		// The OpenAI [DONE] sentinel deliberately becomes no Gemini frame. A
		// pre-stream gateway error, however, is regular JSON (not SSE) and must
		// still be emitted as a native Gemini error response.
		if len(out) == 0 {
			converted, convErr := protocol.OpenAIToGeminiResponse(data, w.model)
			if convErr != nil || string(converted) == string(data) {
				return len(data), nil
			}
			out = converted
		}
	} else {
		converted, err := protocol.OpenAIToGeminiResponse(data, w.model)
		if err != nil {
			// Do not replace an otherwise useful gateway error with a second
			// conversion failure. Normal gateway JSON is still valid JSON.
			out = data
		} else {
			out = converted
		}
	}
	_, err := w.ResponseWriter.Write(out)
	if err != nil {
		return 0, err
	}
	return len(data), nil
}

func (w *geminiResponseWriter) WriteString(value string) (int, error) {
	return w.Write([]byte(value))
}
