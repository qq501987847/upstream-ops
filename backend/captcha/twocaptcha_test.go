package captcha

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestTwoCaptchaSolveTencent(t *testing.T) {
	var createBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/createTask":
			if err := json.NewDecoder(r.Body).Decode(&createBody); err != nil {
				t.Fatalf("decode create task: %v", err)
			}
			_, _ = w.Write([]byte(`{"errorId":0,"taskId":"tencent-42"}`))
		case "/getTaskResult":
			_, _ = w.Write([]byte(`{"errorId":0,"status":"ready","solution":{"ticket":"ticket-1","randstr":"@ABC"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	p := newTwoCaptcha(Config{APIKey: "k", Endpoint: srv.URL})
	solution, err := p.SolveTencent(context.Background(), "191200979", "https://example.com/login")
	if err != nil {
		t.Fatalf("SolveTencent: %v", err)
	}
	if solution.Ticket != "ticket-1" || solution.RandStr != "@ABC" {
		t.Fatalf("solution = %#v", solution)
	}
	task, _ := createBody["task"].(map[string]any)
	if task["type"] != "TencentTaskProxyless" || task["appId"] != "191200979" || task["websiteURL"] != "https://example.com/login" {
		t.Fatalf("task = %#v", task)
	}
}

// TestTwoCaptchaSolveTurnstileToleratesPollBlip 验证已计费任务不因单次轮询失败被丢弃：
// 第一次 getTaskResult 撞上网关 502 HTML 页，继续轮询后应正常拿到 token。
func TestTwoCaptchaSolveTurnstileToleratesPollBlip(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/createTask":
			_, _ = w.Write([]byte(`{"errorId":0,"taskId":"42"}`))
		case "/getTaskResult":
			if polls.Add(1) == 1 {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`<html>502 Bad Gateway</html>`))
				return
			}
			_, _ = w.Write([]byte(`{"errorId":0,"status":"ready","solution":{"token":"tok-1"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	p := newTwoCaptcha(Config{APIKey: "k", Endpoint: srv.URL})
	token, err := p.SolveTurnstile(context.Background(), "site-key", "https://example.com")
	if err != nil {
		t.Fatalf("SolveTurnstile: %v", err)
	}
	if token != "tok-1" {
		t.Fatalf("token = %q, want tok-1", token)
	}
	if got := polls.Load(); got < 2 {
		t.Fatalf("polls = %d, want >= 2 (502 之后应继续轮询)", got)
	}
}

// TestTwoCaptchaSolveTurnstileStopsOnTaskFailure 平台明确返回任务失败时应立即放弃，不再轮询。
func TestTwoCaptchaSolveTurnstileStopsOnTaskFailure(t *testing.T) {
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/createTask":
			_, _ = w.Write([]byte(`{"errorId":0,"taskId":"42"}`))
		case "/getTaskResult":
			polls.Add(1)
			_, _ = w.Write([]byte(`{"errorId":12,"errorCode":"ERROR_CAPTCHA_UNSOLVABLE","errorDescription":"unsolvable"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	p := newTwoCaptcha(Config{APIKey: "k", Endpoint: srv.URL})
	_, err := p.SolveTurnstile(context.Background(), "site-key", "https://example.com")
	if err == nil || !strings.Contains(err.Error(), "ERROR_CAPTCHA_UNSOLVABLE") {
		t.Fatalf("err = %v, want task failure", err)
	}
	if got := polls.Load(); got != 1 {
		t.Fatalf("polls = %d, want 1 (任务级失败应立即退出)", got)
	}
}

// TestTwoCaptchaFetchResultClassifiesErrors 网关 5xx / 非 JSON 响应属瞬时失败；
// errorId != 0 属任务级失败；processing 无错误继续。
func TestTwoCaptchaFetchResultClassifiesErrors(t *testing.T) {
	var mode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`<html>502</html>`))
		case 1:
			_, _ = w.Write([]byte(`not-json`))
		case 2:
			_, _ = w.Write([]byte(`{"errorId":12,"errorCode":"ERROR_CAPTCHA_UNSOLVABLE","errorDescription":"unsolvable"}`))
		default:
			_, _ = w.Write([]byte(`{"errorId":0,"status":"processing"}`))
		}
	}))
	t.Cleanup(srv.Close)

	p := newTwoCaptcha(Config{APIKey: "k", Endpoint: srv.URL})

	_, _, err := p.fetchResult(context.Background(), "t1")
	if !isTransientPoll(err) || !strings.Contains(err.Error(), "502") {
		t.Fatalf("502 err = %v, want transient with http status", err)
	}
	mode.Store(1)
	if _, _, err = p.fetchResult(context.Background(), "t1"); !isTransientPoll(err) {
		t.Fatalf("decode err = %v, want transient", err)
	}
	mode.Store(2)
	_, _, err = p.fetchResult(context.Background(), "t1")
	if err == nil || isTransientPoll(err) || !strings.Contains(err.Error(), "ERROR_CAPTCHA_UNSOLVABLE") {
		t.Fatalf("task failure err = %v, want fatal", err)
	}
	mode.Store(3)
	token, ready, err := p.fetchResult(context.Background(), "t1")
	if err != nil || ready || token != "" {
		t.Fatalf("processing = (%q, %v, %v), want keep polling", token, ready, err)
	}
}

// TestTwoCaptchaCreateTaskReportsHTTPStatus 非 2xx 时报清状态码，而不是 JSON 解码错误。
func TestTwoCaptchaCreateTaskReportsHTTPStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`<html>503</html>`))
	}))
	t.Cleanup(srv.Close)

	p := newTwoCaptcha(Config{APIKey: "k", Endpoint: srv.URL})
	_, err := p.createTask(context.Background(), "site-key", "https://example.com")
	if err == nil || !strings.Contains(err.Error(), "unexpected http status") || !strings.Contains(err.Error(), "503") {
		t.Fatalf("createTask err = %v, want clear http status error", err)
	}
}
