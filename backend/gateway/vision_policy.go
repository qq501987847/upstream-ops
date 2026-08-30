package gateway

import (
	"encoding/json"
	"strings"

	"github.com/bejix/upstream-ops/backend/storage"
)

// isVisionPolicyEndpoint limits this policy to inference endpoints that accept
// multimodal prompts. Image-generation endpoints are separate API products and
// must not be mistaken for "this chat model may read images".
func isVisionPolicyEndpoint(path string) bool {
	path = strings.TrimSpace(path)
	return path == "/v1/chat/completions" || path == "/v1/messages" || strings.HasPrefix(path, "/v1/responses")
}

// RequestHasVisualInput detects the standard image input blocks accepted by
// OpenAI Chat/Responses, Anthropic Messages and the supported Gemini adapter.
// It deliberately inspects the decoded request structure instead of searching
// text, so a user merely mentioning "image_url" is never blocked.
func RequestHasVisualInput(body []byte) bool {
	var payload any
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	return valueHasVisualInput(payload)
}

func valueHasVisualInput(value any) bool {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if valueHasVisualInput(item) {
				return true
			}
		}
	case map[string]any:
		if typ, _ := v["type"].(string); isVisualPartType(typ) {
			return true
		}
		// Some OpenAI-compatible providers omit the type discriminator but
		// retain the image_url property. Gemini inline/file data is recognised
		// too, before its request adapter turns inlineData into image_url.
		for key, child := range v {
			switch strings.ToLower(strings.ReplaceAll(key, "_", "")) {
			case "imageurl", "inlinedata", "filedata":
				if child != nil {
					return true
				}
			}
			if valueHasVisualInput(child) {
				return true
			}
		}
	}
	return false
}

func isVisualPartType(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "image", "image_url", "input_image", "image_file":
		return true
	default:
		return false
	}
}

// visionEnabledForModel returns false for unknown or unconfigured models.
// This is deliberate: an administrator must opt a public model into image
// input rather than trusting aliases or incomplete upstream model metadata.
func (rt *Runtime) visionEnabledForModel(group *storage.GatewayGroup, model string) bool {
	if rt == nil || group == nil {
		return false
	}
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	if model == "" {
		return false
	}
	for _, item := range rt.ParseModelsJSON(group.ModelsJSON) {
		if item.ID == model {
			return item.VisionEnabled
		}
	}
	return false
}
