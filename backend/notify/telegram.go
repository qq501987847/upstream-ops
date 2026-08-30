package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/go-resty/resty/v2"
)

func init() {
	Register(storage.NotifyTelegram, func(raw string) (Notifier, error) { return newTelegram(raw) })
}

type telegramConfig struct {
	BotToken string `json:"bot_token"`
	ChatID   string `json:"chat_id"`
}

type telegram struct {
	cfg     telegramConfig
	http    *resty.Client
	baseURL string
}

func newTelegramHTTPClient() *resty.Client { return resty.New() }

func newTelegram(raw string) (*telegram, error) {
	var cfg telegramConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, err
	}
	if cfg.BotToken == "" || cfg.ChatID == "" {
		return nil, errors.New("telegram bot_token and chat_id are required")
	}
	return &telegram{cfg: cfg, http: newTelegramHTTPClient(), baseURL: "https://api.telegram.org"}, nil
}

func (t *telegram) Type() storage.NotificationChannelType { return storage.NotifyTelegram }

func (t *telegram) SetProxy(proxyURL string) {
	if proxyURL != "" {
		t.http.SetProxy(proxyURL)
	}
}

func (t *telegram) Send(ctx context.Context, msg Message) error {
	baseURL := strings.TrimRight(t.baseURL, "/")
	if baseURL == "" {
		baseURL = "https://api.telegram.org"
	}
	url := fmt.Sprintf("%s/bot%s/sendMessage", baseURL, t.cfg.BotToken)
	// Subjects and bodies contain arbitrary upstream error text. Sending it as
	// unescaped Markdown makes Telegram reject otherwise valid alerts with 400.
	text := fmt.Sprintf("%s\n%s", msg.Subject, msg.Body)
	resp, err := t.http.R().
		SetContext(ctx).
		SetBody(map[string]any{
			"chat_id": t.cfg.ChatID,
			"text":    text,
		}).
		Post(url)
	if err != nil {
		return err
	}
	if resp.IsError() {
		var result struct {
			Description string `json:"description"`
		}
		_ = json.Unmarshal(resp.Body(), &result)
		detail := strings.TrimSpace(result.Description)
		if detail == "" {
			detail = strings.TrimSpace(string(resp.Body()))
		}
		if len(detail) > 500 {
			detail = detail[:500] + "..."
		}
		if detail != "" {
			return fmt.Errorf("telegram returned %s: %s", resp.Status(), detail)
		}
		return errors.New("telegram returned " + resp.Status())
	}
	return nil
}
