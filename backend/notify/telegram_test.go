package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestTelegramSendsUntrustedUpstreamErrorsAsPlainText(t *testing.T) {
	var payload map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	n := &telegram{
		cfg:     telegramConfig{BotToken: "token", ChatID: "chat"},
		http:    newTelegramHTTPClient(),
		baseURL: srv.URL,
	}
	errText := `Chrome bridge: unexpected_end <html class="no-js"> [broken]`
	if err := n.Send(context.Background(), Message{Subject: "同步失败", Body: errText}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if _, exists := payload["parse_mode"]; exists {
		t.Fatalf("unescaped upstream content must not use Telegram parse_mode: %#v", payload)
	}
	if payload["text"] != "同步失败\n"+errText {
		t.Fatalf("text = %#v", payload["text"])
	}
}
