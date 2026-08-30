package protocol

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGeminiToOpenAIChatRequest(t *testing.T) {
	in := []byte(`{
		"systemInstruction":{"parts":[{"text":"be precise"}]},
		"contents":[{"role":"user","parts":[{"text":"hello"}]}],
		"generationConfig":{"temperature":0.2,"maxOutputTokens":32},
		"tools":[{"functionDeclarations":[{"name":"lookup","description":"find","parameters":{"type":"object"}}]}]
	}`)
	out, err := GeminiToOpenAIChatRequest(in, "models/client-alias", true)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["model"] != "client-alias" || got["stream"] != true {
		t.Fatalf("wrong transport fields: %s", out)
	}
	messages, _ := got["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("messages=%v", messages)
	}
	if messages[0].(map[string]any)["role"] != "system" {
		t.Fatalf("system lost: %v", messages)
	}
	tools, _ := got["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools lost: %s", out)
	}
}

func TestOpenAIToGeminiResponseKeepsClientModel(t *testing.T) {
	in := []byte(`{
		"id":"chatcmpl_1","model":"vendor-real",
		"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}
	}`)
	out, err := OpenAIToGeminiResponse(in, "client-alias")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "vendor-real") {
		t.Fatalf("upstream model leaked: %s", out)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["modelVersion"] != "client-alias" {
		t.Fatalf("modelVersion=%v", got["modelVersion"])
	}
	candidates, _ := got["candidates"].([]any)
	content := candidates[0].(map[string]any)["content"].(map[string]any)
	parts := content["parts"].([]any)
	if parts[0].(map[string]any)["text"] != "hello" {
		t.Fatalf("content=%v", parts)
	}
	usage := got["usageMetadata"].(map[string]any)
	if usage["totalTokenCount"] != float64(5) {
		t.Fatalf("usage=%v", usage)
	}
}

func TestOpenAIChatSSEToGeminiSSEKeepsClientModel(t *testing.T) {
	in := []byte("data: {\"id\":\"chatcmpl_1\",\"model\":\"vendor-real\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"chatcmpl_1\",\"model\":\"vendor-real\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	out := string(OpenAIChatSSEToGeminiSSE(in, "client-alias"))
	if strings.Contains(out, "vendor-real") || !strings.Contains(out, `"modelVersion":"client-alias"`) {
		t.Fatalf("model mapping failed: %s", out)
	}
	if !strings.Contains(out, `"text":"hello"`) || !strings.Contains(out, `"finishReason":"STOP"`) {
		t.Fatalf("bad Gemini SSE: %s", out)
	}
}
