package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
)

// RewriteResponseModel restores the model name requested by the client in a
// successful (or error) response. Only protocol-defined model locations are
// touched; arbitrary nested fields and message text remain unchanged.
//
// The upstream model is intentionally matched exactly. This prevents a
// response that happens to mention another model from being rewritten, while
// still hiding the model used by a configured mapping.
func RewriteResponseModel(body []byte, fromModel, toModel string) []byte {
	fromModel = strings.TrimSpace(fromModel)
	toModel = strings.TrimSpace(toModel)
	if len(body) == 0 || fromModel == "" || toModel == "" || fromModel == toModel {
		return body
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return body
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return rewriteResponseModelJSON(body, fromModel, toModel)
	}
	if bytes.Contains(trimmed, []byte("data:")) {
		return RewriteResponseModelSSE(body, fromModel, toModel)
	}
	return body
}

// RewriteResponseModelSSE rewrites JSON payloads in SSE data lines while
// preserving event names, comments, IDs, and the original event boundaries.
// Multi-line data events are joined according to the SSE specification and
// emitted as one valid JSON data line after a successful rewrite.
func RewriteResponseModelSSE(body []byte, fromModel, toModel string) []byte {
	fromModel = strings.TrimSpace(fromModel)
	toModel = strings.TrimSpace(toModel)
	if len(body) == 0 || fromModel == "" || toModel == "" || fromModel == toModel {
		return body
	}

	text := string(body)
	var out strings.Builder
	out.Grow(len(text))
	for len(text) > 0 {
		boundary, delimiterLen := sseEventBoundary(text)
		if boundary < 0 {
			out.WriteString(rewriteSSEEvent(strings.Split(text, "\n"), fromModel, toModel))
			break
		}
		eventText := text[:boundary]
		out.WriteString(rewriteSSEEvent(strings.Split(eventText, "\n"), fromModel, toModel))
		out.WriteString(text[boundary : boundary+delimiterLen])
		text = text[boundary+delimiterLen:]
	}
	return []byte(out.String())
}

func sseEventBoundary(text string) (index, delimiterLen int) {
	lf := strings.Index(text, "\n\n")
	crlf := strings.Index(text, "\r\n\r\n")
	switch {
	case lf < 0 && crlf < 0:
		return -1, 0
	case crlf >= 0 && (lf < 0 || crlf < lf):
		return crlf, 4
	default:
		return lf, 2
	}
}

func rewriteSSEEvent(lines []string, fromModel, toModel string) string {
	var dataParts []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "data:") {
			dataParts = append(dataParts, strings.TrimSpace(strings.TrimPrefix(trimmed, "data:")))
		}
	}
	if len(dataParts) == 0 {
		return strings.Join(lines, "\n")
	}
	data := strings.Join(dataParts, "\n")
	if data == "[DONE]" {
		return strings.Join(lines, "\n")
	}
	rewritten := rewriteResponseModelJSON([]byte(data), fromModel, toModel)
	if bytes.Equal(rewritten, []byte(data)) {
		return strings.Join(lines, "\n")
	}

	// Rebuild only the data lines. SSE permits one or more data lines, and a
	// single JSON line is the most interoperable representation after editing.
	var outLines []string
	replaced := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "data:") {
			if !replaced {
				prefix := line[:strings.Index(line, "data:")]
				outLines = append(outLines, prefix+"data: "+string(rewritten))
				replaced = true
			}
			continue
		}
		outLines = append(outLines, line)
	}
	return strings.Join(outLines, "\n")
}

func rewriteResponseModelJSON(body []byte, fromModel, toModel string) []byte {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil || root == nil {
		return body
	}

	modelRaw, _ := json.Marshal(toModel)
	// OpenAI/Anthropic use `model`; Gemini's native GenerateContent response
	// calls the same client-visible value `modelVersion`.  Both are response
	// identity fields, while arbitrary nested metadata must remain untouched.
	changed := rewriteModelField(root, "model", fromModel, modelRaw)
	changed = rewriteModelField(root, "modelVersion", fromModel, modelRaw) || changed
	for _, parent := range []string{"response", "message"} {
		raw, ok := root[parent]
		if !ok {
			continue
		}
		var nested map[string]json.RawMessage
		if err := json.Unmarshal(raw, &nested); err != nil || nested == nil {
			continue
		}
		nestedChanged := rewriteModelField(nested, "model", fromModel, modelRaw)
		nestedChanged = rewriteModelField(nested, "modelVersion", fromModel, modelRaw) || nestedChanged
		if nestedChanged {
			updated, err := json.Marshal(nested)
			if err != nil {
				return body
			}
			root[parent] = updated
			changed = true
		}
	}
	if !changed {
		return body
	}
	updated, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return updated
}

func rewriteModelField(object map[string]json.RawMessage, field, fromModel string, replacement []byte) bool {
	raw, ok := object[field]
	if !ok {
		return false
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || value != fromModel {
		return false
	}
	object[field] = replacement
	return true
}
