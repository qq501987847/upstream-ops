package protocol

// Gemini compatibility helpers. The gateway uses OpenAI Chat as its internal
// representation for Gemini HTTP requests, then adapts the response back to
// the GenerateContent wire shape so a model alias never leaks to the client.

import (
	"encoding/json"
	"fmt"
	"strings"
)

// GeminiToOpenAIChatRequest converts a Gemini generateContent request to an
// OpenAI Chat Completions request. Unsupported Gemini-only options are left out
// deliberately; the conversation, generation settings and function tools are
// preserved in the common subset.
func GeminiToOpenAIChatRequest(body []byte, model string, stream bool) ([]byte, error) {
	var in map[string]any
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("invalid gemini request: %w", err)
	}
	if model == "" {
		model, _ = in["model"].(string)
	}
	out := map[string]any{
		"model":    strings.TrimPrefix(strings.TrimSpace(model), "models/"),
		"messages": []any{},
		"stream":   stream,
	}

	if instruction := geminiPartsToText(in["systemInstruction"]); instruction != "" {
		out["messages"] = append(out["messages"].([]any), map[string]any{
			"role": "system", "content": instruction,
		})
	}

	for _, raw := range asAnySlice(in["contents"]) {
		content, _ := raw.(map[string]any)
		if content == nil {
			continue
		}
		role, _ := content["role"].(string)
		if role == "model" {
			role = "assistant"
		}
		if role == "" {
			role = "user"
		}
		parts := asAnySlice(content["parts"])
		var textParts []any
		var toolCalls []any
		var toolMessages []any
		for _, rawPart := range parts {
			part, _ := rawPart.(map[string]any)
			if part == nil {
				continue
			}
			if text, ok := part["text"].(string); ok {
				textParts = append(textParts, text)
				continue
			}
			if call, ok := part["functionCall"].(map[string]any); ok && call != nil {
				name, _ := call["name"].(string)
				args := call["args"]
				argText := "{}"
				if args != nil {
					if b, err := json.Marshal(args); err == nil && len(b) > 0 {
						argText = string(b)
					}
				}
				callID, _ := call["id"].(string)
				if callID == "" {
					callID, _ = call["name"].(string)
				}
				toolCalls = append(toolCalls, map[string]any{
					"id": callID, "type": "function",
					"function": map[string]any{"name": name, "arguments": argText},
				})
				continue
			}
			if result, ok := part["functionResponse"].(map[string]any); ok && result != nil {
				callID, _ := result["id"].(string)
				if callID == "" {
					callID, _ = result["name"].(string)
				}
				rawResponse := result["response"]
				var output string
				if response, ok := rawResponse.(string); ok {
					output = response
				} else if rawResponse != nil {
					if b, err := json.Marshal(rawResponse); err == nil {
						output = string(b)
					}
				}
				toolMessages = append(toolMessages, map[string]any{
					"role": "tool", "tool_call_id": callID, "content": output,
				})
				continue
			}
			if inline, ok := part["inlineData"].(map[string]any); ok && inline != nil {
				mime, _ := inline["mimeType"].(string)
				data, _ := inline["data"].(string)
				if data != "" {
					textParts = append(textParts, map[string]any{
						"type": "image_url",
						"image_url": map[string]any{
							"url": "data:" + mime + ";base64," + data,
						},
					})
				}
			}
		}
		var contentValue any
		if len(textParts) == 0 {
			contentValue = ""
		} else if len(textParts) == 1 {
			if s, ok := textParts[0].(string); ok {
				contentValue = s
			} else {
				contentValue = textParts
			}
		} else {
			contentValue = textParts
		}
		message := map[string]any{"role": role, "content": contentValue}
		if len(toolCalls) > 0 {
			message["tool_calls"] = toolCalls
			if role == "assistant" && contentValue == "" {
				message["content"] = nil
			}
		}
		messages := out["messages"].([]any)
		if len(toolMessages) > 0 {
			if role != "tool" && (len(textParts) > 0 || len(toolCalls) > 0 || role != "user") {
				messages = append(messages, message)
			}
			messages = append(messages, toolMessages...)
		} else {
			messages = append(messages, message)
		}
		out["messages"] = messages
	}

	if len(out["messages"].([]any)) == 0 {
		out["messages"] = []any{map[string]any{"role": "user", "content": ""}}
	}

	if cfg, ok := in["generationConfig"].(map[string]any); ok && cfg != nil {
		if v, ok := asFloat(cfg["temperature"]); ok {
			out["temperature"] = v
		}
		if v, ok := asFloat(cfg["topP"]); ok {
			out["top_p"] = v
		}
		if v, ok := asInt(cfg["maxOutputTokens"]); ok && v > 0 {
			out["max_tokens"] = v
		}
		if stops := asAnySlice(cfg["stopSequences"]); len(stops) > 0 {
			out["stop"] = stops
		}
		if mime, _ := cfg["responseMimeType"].(string); strings.EqualFold(mime, "application/json") {
			out["response_format"] = map[string]any{"type": "json_object"}
		}
	}
	if tools := geminiFunctionTools(in["tools"]); len(tools) > 0 {
		out["tools"] = tools
	}
	if choice := geminiToolChoice(in["toolConfig"]); choice != nil {
		out["tool_choice"] = choice
	}
	return json.Marshal(out)
}

// OpenAIToGeminiResponse converts a Chat Completions JSON response to the
// Gemini GenerateContent response shape. model is always the client-visible
// alias, never the mapped upstream model.
func OpenAIToGeminiResponse(body []byte, model string) ([]byte, error) {
	var in map[string]any
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	if errObj, ok := in["error"].(map[string]any); ok {
		return geminiErrorResponse(errObj), nil
	}
	if _, ok := in["candidates"]; ok {
		return rewriteGeminiResponseModel(body, model), nil
	}

	candidates := make([]any, 0)
	choices, _ := in["choices"].([]any)
	for _, raw := range choices {
		choice, _ := raw.(map[string]any)
		if choice == nil {
			continue
		}
		candidate := map[string]any{
			"index":   choice["index"],
			"content": map[string]any{"role": "model", "parts": []any{}},
		}
		msg, _ := choice["message"].(map[string]any)
		if msg == nil {
			msg = map[string]any{}
		}
		parts := geminiPartsFromChatMessage(msg)
		candidate["content"].(map[string]any)["parts"] = parts
		if reason := openAIToGeminiFinishReason(choice["finish_reason"]); reason != "" {
			candidate["finishReason"] = reason
		}
		candidates = append(candidates, candidate)
	}

	out := map[string]any{
		"candidates":   candidates,
		"modelVersion": strings.TrimPrefix(strings.TrimSpace(model), "models/"),
	}
	if id, _ := in["id"].(string); id != "" {
		out["responseId"] = id
	}
	if usage, ok := geminiUsageFromChat(in["usage"]); ok {
		out["usageMetadata"] = usage
	}
	if pf, ok := in["prompt_feedback"]; ok {
		out["promptFeedback"] = pf
	}
	return json.Marshal(out)
}

// OpenAIChatSSEToGeminiSSE converts Chat Completions SSE to Gemini alt=sse.
// It intentionally emits only Gemini data frames; the Chat [DONE] sentinel is
// a transport detail and is not valid Gemini payload data.
func OpenAIChatSSEToGeminiSSE(body []byte, model string) []byte {
	var out strings.Builder
	argsByTool := map[int]string{}
	nameByTool := map[int]string{}
	for _, event := range parseSSEEvents(string(body)) {
		data := strings.TrimSpace(event.Data)
		if data == "" || data == "[DONE]" {
			continue
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(data), &chunk) != nil {
			continue
		}
		if errObj, ok := chunk["error"].(map[string]any); ok {
			out.WriteString("data: ")
			out.Write(geminiErrorResponse(errObj))
			out.WriteString("\n\n")
			continue
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) == 0 {
			// OpenAI sends stream_options.include_usage as a final chunk with
			// an empty choices array. Gemini clients expect that accounting in a
			// normal GenerateContentResponse frame, rather than silently losing
			// it together with the OpenAI-specific terminal chunk.
			if usage, ok := geminiUsageFromChat(chunk["usage"]); ok {
				payload := map[string]any{
					"candidates":    []any{},
					"modelVersion":  strings.TrimPrefix(strings.TrimSpace(model), "models/"),
					"usageMetadata": usage,
				}
				if id, _ := chunk["id"].(string); id != "" {
					payload["responseId"] = id
				}
				raw, _ := json.Marshal(payload)
				out.WriteString("data: ")
				out.Write(raw)
				out.WriteString("\n\n")
			}
			continue
		}
		choice, _ := choices[0].(map[string]any)
		if choice == nil {
			continue
		}
		candidate := map[string]any{
			"index":   0,
			"content": map[string]any{"role": "model", "parts": []any{}},
		}
		content := candidate["content"].(map[string]any)
		parts := content["parts"].([]any)
		delta, _ := choice["delta"].(map[string]any)
		if delta != nil {
			if text, ok := delta["content"].(string); ok && text != "" {
				parts = append(parts, map[string]any{"text": text})
			}
			if calls, ok := delta["tool_calls"].([]any); ok {
				for _, rawCall := range calls {
					call, _ := rawCall.(map[string]any)
					if call == nil {
						continue
					}
					idx, _ := asInt(call["index"])
					fn, _ := call["function"].(map[string]any)
					if fn == nil {
						continue
					}
					if name, ok := fn["name"].(string); ok && name != "" {
						nameByTool[idx] = name
					}
					if a, ok := fn["arguments"].(string); ok {
						argsByTool[idx] += a
					}
					args := map[string]any{}
					if json.Unmarshal([]byte(argsByTool[idx]), &args) != nil {
						continue
					}
					parts = append(parts, map[string]any{
						"functionCall": map[string]any{"name": nameByTool[idx], "args": args},
					})
				}
			}
		}
		content["parts"] = parts
		if reason := openAIToGeminiFinishReason(choice["finish_reason"]); reason != "" {
			candidate["finishReason"] = reason
		}
		payload := map[string]any{
			"candidates":   []any{candidate},
			"modelVersion": strings.TrimPrefix(strings.TrimSpace(model), "models/"),
		}
		if id, _ := chunk["id"].(string); id != "" {
			payload["responseId"] = id
		}
		if usage, ok := geminiUsageFromChat(chunk["usage"]); ok {
			payload["usageMetadata"] = usage
		}
		raw, _ := json.Marshal(payload)
		out.WriteString("data: ")
		out.Write(raw)
		out.WriteString("\n\n")
	}
	return []byte(out.String())
}

func asAnySlice(v any) []any {
	items, _ := v.([]any)
	return items
}

func geminiPartsToText(v any) string {
	m, _ := v.(map[string]any)
	if m == nil {
		return ""
	}
	var b strings.Builder
	for _, raw := range asAnySlice(m["parts"]) {
		if part, ok := raw.(map[string]any); ok {
			if text, ok := part["text"].(string); ok {
				b.WriteString(text)
			}
		}
	}
	return b.String()
}

func geminiFunctionTools(v any) []any {
	var out []any
	for _, raw := range asAnySlice(v) {
		tool, _ := raw.(map[string]any)
		if tool == nil {
			continue
		}
		for _, rawDecl := range asAnySlice(tool["functionDeclarations"]) {
			decl, _ := rawDecl.(map[string]any)
			if decl == nil {
				continue
			}
			out = append(out, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name": decl["name"], "description": decl["description"],
					"parameters": decl["parameters"],
				},
			})
		}
	}
	return out
}

func geminiToolChoice(v any) any {
	m, _ := v.(map[string]any)
	if m == nil {
		return nil
	}
	fc, _ := m["functionCallingConfig"].(map[string]any)
	if fc == nil {
		return nil
	}
	mode, _ := fc["mode"].(string)
	switch strings.ToUpper(strings.TrimSpace(mode)) {
	case "NONE":
		return "none"
	case "ANY":
		return "required"
	default:
		return "auto"
	}
}

func geminiPartsFromChatMessage(msg map[string]any) []any {
	var parts []any
	if text, ok := msg["content"].(string); ok && text != "" {
		parts = append(parts, map[string]any{"text": text})
	} else if rawParts, ok := msg["content"].([]any); ok {
		for _, raw := range rawParts {
			part, _ := raw.(map[string]any)
			if part == nil {
				continue
			}
			if text, ok := part["text"].(string); ok {
				parts = append(parts, map[string]any{"text": text})
			}
		}
	}
	if calls, ok := msg["tool_calls"].([]any); ok {
		for _, raw := range calls {
			call, _ := raw.(map[string]any)
			if call == nil {
				continue
			}
			fn, _ := call["function"].(map[string]any)
			if fn == nil {
				continue
			}
			args := map[string]any{}
			if text, _ := fn["arguments"].(string); text != "" {
				if json.Unmarshal([]byte(text), &args) != nil {
					args = map[string]any{"_raw": text}
				}
			}
			parts = append(parts, map[string]any{"functionCall": map[string]any{
				"name": fn["name"], "args": args,
			}})
		}
	}
	if parts == nil {
		parts = []any{}
	}
	return parts
}

func openAIToGeminiFinishReason(v any) string {
	s, _ := v.(string)
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "stop", "tool_calls", "function_call":
		return "STOP"
	case "length":
		return "MAX_TOKENS"
	case "content_filter":
		return "SAFETY"
	default:
		return ""
	}
}

func geminiUsageFromChat(v any) (map[string]any, bool) {
	u, _ := v.(map[string]any)
	if u == nil {
		return nil, false
	}
	out := map[string]any{}
	if n, ok := asInt(u["prompt_tokens"]); ok {
		out["promptTokenCount"] = n
	}
	if n, ok := asInt(u["completion_tokens"]); ok {
		out["candidatesTokenCount"] = n
	}
	if n, ok := asInt(u["total_tokens"]); ok {
		out["totalTokenCount"] = n
	}
	return out, len(out) > 0
}

func geminiErrorResponse(errObj map[string]any) []byte {
	code := 500
	if n, ok := asInt(errObj["code"]); ok && n > 0 {
		code = n
	}
	message, _ := errObj["message"].(string)
	status, _ := errObj["type"].(string)
	out := map[string]any{"error": map[string]any{
		"code": code, "message": message,
	}}
	if status != "" {
		out["error"].(map[string]any)["status"] = status
	}
	raw, _ := json.Marshal(out)
	return raw
}

func rewriteGeminiResponseModel(body []byte, model string) []byte {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil || root == nil {
		return body
	}
	root["modelVersion"] = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	out, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return out
}
