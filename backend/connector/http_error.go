package connector

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const maxHTTPErrorSummaryRunes = 300

// HTTPError 保留状态码，让上层能区分明确的鉴权拒绝与超时、TLS、5xx 等故障，
// 同时维持原有的错误字符串格式。
type HTTPError struct {
	StatusCode int
	Summary    string
}

func (e *HTTPError) Error() string {
	if e == nil {
		return ""
	}
	if e.Summary == "" {
		return fmt.Sprintf("status %d", e.StatusCode)
	}
	return fmt.Sprintf("status %d: %s", e.StatusCode, e.Summary)
}

func HTTPStatusError(statusCode int, body []byte) error {
	summary := summarizeHTTPErrorBody(body)
	return &HTTPError{StatusCode: statusCode, Summary: summary}
}

// IsUnauthorized 只把明确的 HTTP 401 视为凭据被拒绝。403 也可能是
// Cloudflare 挑战或账号权限不足，不能据此要求用户更换 token。
func IsUnauthorized(err error) bool {
	var httpErr *HTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == 401
}

// IsCloudflareChallenge 判断响应是否为 CF 边缘挑战页（与登录表单 Turnstile 不是同一层）。
// 仅作探测用，不改变 HTTPStatusError 的原文案。
func IsCloudflareChallenge(statusCode int, body []byte) bool {
	if statusCode != 403 && statusCode != 503 && statusCode != 429 {
		// 有些站 200 仍返回挑战 HTML
		if statusCode != 200 {
			return false
		}
	}
	text := strings.ToLower(string(body))
	if text == "" {
		return false
	}
	markers := []string{
		"just a moment",
		"cf-browser-verification",
		"cf-challenge",
		"challenge-platform",
		"cdn-cgi/challenge",
		"attention required! | cloudflare",
		"enable javascript and cookies to continue",
		"checking your browser",
	}
	for _, m := range markers {
		if strings.Contains(text, m) {
			return true
		}
	}
	return false
}

func summarizeHTTPErrorBody(body []byte) string {
	text := strings.TrimSpace(string(body))
	if text == "" {
		return ""
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err == nil {
		for _, key := range []string{"message", "error", "detail", "msg"} {
			if value, ok := payload[key]; ok {
				msg := strings.TrimSpace(fmt.Sprint(value))
				if msg != "" {
					return truncateHTTPErrorSummary(collapseHTTPErrorWhitespace(msg))
				}
			}
		}
	}

	if title := htmlTagText(text, "title"); title != "" {
		return truncateHTTPErrorSummary(collapseHTTPErrorWhitespace(title))
	}
	if h1 := htmlTagText(text, "h1"); h1 != "" {
		return truncateHTTPErrorSummary(collapseHTTPErrorWhitespace(h1))
	}

	return truncateHTTPErrorSummary(collapseHTTPErrorWhitespace(text))
}

func htmlTagText(text string, tag string) string {
	lower := strings.ToLower(text)
	open := "<" + tag
	start := strings.Index(lower, open)
	if start < 0 {
		return ""
	}
	gt := strings.Index(lower[start:], ">")
	if gt < 0 {
		return ""
	}
	contentStart := start + gt + 1
	closeTag := "</" + tag + ">"
	end := strings.Index(lower[contentStart:], closeTag)
	if end < 0 {
		return ""
	}
	return strings.TrimSpace(text[contentStart : contentStart+end])
}

func collapseHTTPErrorWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateHTTPErrorSummary(s string) string {
	runes := []rune(s)
	if len(runes) <= maxHTTPErrorSummaryRunes {
		return s
	}
	return string(runes[:maxHTTPErrorSummaryRunes]) + "..."
}
