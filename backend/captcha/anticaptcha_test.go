package captcha

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// TestAntiCaptchaFetchResultClassifiesErrors 网关 5xx / 非 JSON 响应属瞬时失败；
// errorId != 0 属任务级失败；processing 无错误继续。
func TestAntiCaptchaFetchResultClassifiesErrors(t *testing.T) {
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

	p := newAntiCaptcha(Config{APIKey: "k", Endpoint: srv.URL})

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

// TestAntiCaptchaCreateTaskReportsHTTPStatus 非 2xx 时报清状态码，而不是 JSON 解码错误。
func TestAntiCaptchaCreateTaskReportsHTTPStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`<html>503</html>`))
	}))
	t.Cleanup(srv.Close)

	p := newAntiCaptcha(Config{APIKey: "k", Endpoint: srv.URL})
	_, err := p.createTask(context.Background(), "site-key", "https://example.com")
	if err == nil || !strings.Contains(err.Error(), "unexpected http status") || !strings.Contains(err.Error(), "503") {
		t.Fatalf("createTask err = %v, want clear http status error", err)
	}
}
