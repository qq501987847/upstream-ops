package sub2api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/connector"
)

func TestSetHTTPConfigAppliesUserAgentAndTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != "custom-agent" {
			t.Fatalf("user agent = %q", got)
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{}}`))
	}))
	defer srv.Close()

	c := New()
	c.SetHTTPConfig(connector.HTTPConfig{
		Timeout:   45 * time.Second,
		UserAgent: "custom-agent",
	})
	if c.http.GetClient().Timeout != 45*time.Second {
		t.Fatalf("timeout = %s", c.http.GetClient().Timeout)
	}
	if got := transportOf(t, c).ResponseHeaderTimeout; got != 45*time.Second {
		t.Fatalf("response header timeout = %s, want configured 45s", got)
	}
	if _, err := c.getJSON(context.Background(), srv.URL, nil); err != nil {
		t.Fatalf("getJSON: %v", err)
	}
}

func TestNewUsesOriginalDefaultUserAgentUntilBrowserSessionIsApplied(t *testing.T) {
	c := New()
	if got := c.http.Header.Get("User-Agent"); got != "upstream-ops/0.1" {
		t.Fatalf("default user agent = %q", got)
	}

	c.SetBrowserSession("Mozilla/5.0 test-browser", "cf_clearance=test")
	if got := c.http.Header.Get("User-Agent"); got != "Mozilla/5.0 test-browser" {
		t.Fatalf("browser user agent = %q", got)
	}
	if got := c.http.Header.Get("Cookie"); got != "cf_clearance=test" {
		t.Fatalf("browser cookie = %q", got)
	}
}

func TestGetJSONFallsBackToBrowserOnCloudflareChallenge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html><title>Just a moment...</title></html>`))
	}))
	defer srv.Close()

	c := New()
	c.cloudflareRetryDelay = 0
	browserCalls := 0
	c.SetBrowserRequestFallback(func(_ context.Context, req connector.BrowserHTTPRequest) (*connector.BrowserHTTPResponse, error) {
		browserCalls++
		if req.Method != http.MethodGet || req.URL != srv.URL {
			t.Fatalf("browser request = %#v", req)
		}
		if req.Headers["Authorization"] != "Bearer valid-token" {
			t.Fatalf("authorization = %q", req.Headers["Authorization"])
		}
		return &connector.BrowserHTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"code":0,"message":"success","data":{"balance":12.5}}`),
		}, nil
	})

	body, err := c.getJSON(context.Background(), srv.URL, &connector.AuthSession{AccessToken: "valid-token"})
	if err != nil {
		t.Fatalf("getJSON: %v", err)
	}
	if browserCalls != 1 {
		t.Fatalf("browser calls = %d, want 1", browserCalls)
	}
	if string(body) != `{"balance":12.5}` {
		t.Fatalf("body = %s", body)
	}
}

func TestGetJSONRetriesTransientCloudflareChallenge(t *testing.T) {
	requestCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requestCount++
		if requestCount == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html><title>Just a moment...</title></html>`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"today_actual_cost":1.25,"total_actual_cost":8.5}}`))
	}))
	defer srv.Close()

	c := New()
	c.cloudflareRetryDelay = 0
	body, err := c.getJSON(context.Background(), srv.URL, &connector.AuthSession{AccessToken: "valid-token"})
	if err != nil {
		t.Fatalf("getJSON: %v", err)
	}
	if requestCount != 2 {
		t.Fatalf("request count = %d, want 2", requestCount)
	}
	if !strings.Contains(string(body), `"today_actual_cost":1.25`) {
		t.Fatalf("body = %s", body)
	}
}

func TestGetJSONRetriesOnceAfterStaleConnectionEOF(t *testing.T) {
	requestCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requestCount++
		if requestCount == 1 {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("response writer does not support hijacking")
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Fatalf("hijack: %v", err)
			}
			_ = conn.Close()
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"balance":12.5}}`))
	}))
	defer srv.Close()

	c := New()
	body, err := c.getJSON(context.Background(), srv.URL, nil)
	if err != nil {
		t.Fatalf("getJSON: %v", err)
	}
	if requestCount != 2 {
		t.Fatalf("request count = %d, want one retry", requestCount)
	}
	if string(body) != `{"balance":12.5}` {
		t.Fatalf("body = %s", body)
	}
}

func TestGetJSONRetriesBrowserFallbackCloudflareChallenge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html><title>Just a moment...</title></html>`))
	}))
	defer srv.Close()

	c := New()
	c.cloudflareRetryDelay = 0
	browserCalls := 0
	c.SetBrowserRequestFallback(func(_ context.Context, _ connector.BrowserHTTPRequest) (*connector.BrowserHTTPResponse, error) {
		browserCalls++
		if browserCalls == 1 {
			return &connector.BrowserHTTPResponse{
				StatusCode: http.StatusForbidden,
				Body:       []byte(`<html><title>Just a moment...</title></html>`),
			}, nil
		}
		return &connector.BrowserHTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"code":0,"message":"success","data":{"today_actual_cost":1.25,"total_actual_cost":8.5}}`),
		}, nil
	})

	body, err := c.getJSON(context.Background(), srv.URL, &connector.AuthSession{AccessToken: "valid-token"})
	if err != nil {
		t.Fatalf("getJSON: %v", err)
	}
	if browserCalls != 2 {
		t.Fatalf("browser calls = %d, want 2", browserCalls)
	}
	if !strings.Contains(string(body), `"total_actual_cost":8.5`) {
		t.Fatalf("body = %s", body)
	}
}

func TestGetJSONRetriesTransientBrowserBridgeError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html><title>Just a moment...</title></html>`))
	}))
	defer srv.Close()

	c := New()
	c.cloudflareRetryDelay = 0
	browserCalls := 0
	c.SetBrowserRequestFallback(func(_ context.Context, _ connector.BrowserHTTPRequest) (*connector.BrowserHTTPResponse, error) {
		browserCalls++
		if browserCalls == 1 {
			return nil, errors.New("Windows Chrome request decode: unexpected end of JSON input")
		}
		return &connector.BrowserHTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"code":0,"message":"success","data":{"balance":12.5}}`),
		}, nil
	})

	body, err := c.getJSON(context.Background(), srv.URL, nil)
	if err != nil {
		t.Fatalf("getJSON: %v", err)
	}
	if browserCalls != 2 {
		t.Fatalf("browser calls = %d, want one retry after the transient bridge error", browserCalls)
	}
	if string(body) != `{"balance":12.5}` {
		t.Fatalf("body = %s", body)
	}
}

func TestCloudflareBackoffDelayGrowsWithAttempts(t *testing.T) {
	c := New() // 默认基准间隔 500ms
	for i := 0; i < 32; i++ {
		// 第 1 次重试：2×基准 + 0~50% 抖动 = [1s, 1.5s]
		if d := c.cloudflareBackoffDelay(1); d < time.Second || d > 1500*time.Millisecond {
			t.Fatalf("attempt 1 delay = %s, want [1s, 1.5s]", d)
		}
		// 第 2 次重试：4×基准 + 抖动 = [2s, 3s]
		if d := c.cloudflareBackoffDelay(2); d < 2*time.Second || d > 3*time.Second {
			t.Fatalf("attempt 2 delay = %s, want [2s, 3s]", d)
		}
		// 深攻击位次也必须被上限压住：[3s, 4.5s]
		if d := c.cloudflareBackoffDelay(9); d < 3*time.Second || d > 4500*time.Millisecond {
			t.Fatalf("attempt 9 delay = %s, want [3s, 4.5s]", d)
		}
	}
	c.cloudflareRetryDelay = 0
	if d := c.cloudflareBackoffDelay(1); d != 0 {
		t.Fatalf("zero base delay = %s, want 0", d)
	}
}

func TestCheckAuthBalanceAndCostsShareMeAndCheckoutRequests(t *testing.T) {
	meCalls, checkoutCalls, statsCalls := 0, 0, 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		meCalls++
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"balance":50}}`))
	})
	mux.HandleFunc("/api/v1/payment/checkout-info", func(w http.ResponseWriter, r *http.Request) {
		checkoutCalls++
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"balance_recharge_multiplier":2}}`))
	})
	mux.HandleFunc("/api/v1/usage/dashboard/stats", func(w http.ResponseWriter, r *http.Request) {
		statsCalls++
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"today_actual_cost":10,"total_actual_cost":20}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	ch := &connector.Channel{SiteURL: srv.URL, RechargeMultiplierMode: connector.RechargeMultiplierModeDivide}
	session := &connector.AuthSession{AccessToken: "token"}

	// 模拟一次完整采集周期：EnsureSession(CheckAuth) → GetBalance → GetCosts 共用同一实例。
	if err := c.CheckAuth(context.Background(), ch, session); err != nil {
		t.Fatalf("CheckAuth: %v", err)
	}
	bal, err := c.GetBalance(context.Background(), ch, session)
	if err != nil {
		t.Fatalf("GetBalance: %v", err)
	}
	costs, err := c.GetCosts(context.Background(), ch, session)
	if err != nil {
		t.Fatalf("GetCosts: %v", err)
	}

	if bal.Balance != 25 {
		t.Fatalf("balance = %v, want 25", bal.Balance)
	}
	if costs.TodayCost != 5 || costs.TotalCost != 10 {
		t.Fatalf("costs = %#v, want today 5 / total 10", costs)
	}
	// 记忆化后整个周期 auth/me 与 checkout-info 各只应命中上游一次。
	if meCalls != 1 {
		t.Fatalf("auth/me calls = %d, want 1", meCalls)
	}
	if checkoutCalls != 1 {
		t.Fatalf("checkout-info calls = %d, want 1", checkoutCalls)
	}
	if statsCalls != 1 {
		t.Fatalf("dashboard stats calls = %d, want 1", statsCalls)
	}
}

func TestMeCacheNotSharedAcrossSessions(t *testing.T) {
	meCalls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		meCalls++
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"balance":50}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	multiplier := 1.0
	ch := &connector.Channel{SiteURL: srv.URL, RechargeMultiplier: &multiplier}
	if err := c.CheckAuth(context.Background(), ch, &connector.AuthSession{AccessToken: "token-a"}); err != nil {
		t.Fatalf("CheckAuth: %v", err)
	}
	// EnsureSession 可能中途刷新 token：换了凭据必须重新外呼，不得复用旧响应。
	if _, err := c.GetBalance(context.Background(), ch, &connector.AuthSession{AccessToken: "token-b"}); err != nil {
		t.Fatalf("GetBalance: %v", err)
	}
	if meCalls != 2 {
		t.Fatalf("auth/me calls = %d, want 2 (per-credential cache)", meCalls)
	}
}

func TestRedeemCodeInvalidatesMeCache(t *testing.T) {
	meCalls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		meCalls++
		if meCalls == 1 {
			_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"balance":50}}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"balance":60}}`))
	})
	mux.HandleFunc("/api/v1/payment/checkout-info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"balance_recharge_multiplier":0}}`))
	})
	mux.HandleFunc("/api/v1/redeem", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"message":"ok","type":"balance","value":10}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	ch := &connector.Channel{SiteURL: srv.URL}
	session := &connector.AuthSession{AccessToken: "token"}
	if err := c.CheckAuth(context.Background(), ch, session); err != nil {
		t.Fatalf("CheckAuth: %v", err)
	}
	if _, err := c.RedeemCode(context.Background(), ch, session, "gift"); err != nil {
		t.Fatalf("RedeemCode: %v", err)
	}
	// 兑换后余额已变：GetBalance 必须重新外呼拿到新值，而不是吃 CheckAuth 的缓存。
	bal, err := c.GetBalance(context.Background(), ch, session)
	if err != nil {
		t.Fatalf("GetBalance: %v", err)
	}
	if meCalls != 2 {
		t.Fatalf("auth/me calls = %d, want 2 (cache invalidated after redeem)", meCalls)
	}
	if bal.Balance != 60 {
		t.Fatalf("balance = %v, want 60 (post-redeem value)", bal.Balance)
	}
}

func TestLoginAddsExtraParams(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["email"] != "u" || body["password"] != "p" || body["device_id"] != "d1" {
			t.Fatalf("body = %#v", body)
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"access_token":"token","refresh_token":"refresh","expires_in":3600}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	session, err := c.Login(context.Background(), &connector.Channel{
		SiteURL:          srv.URL,
		Username:         "u",
		Password:         "p",
		LoginExtraParams: map[string]any{"device_id": "d1"},
	})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if session.AccessToken != "token" {
		t.Fatalf("session = %#v", session)
	}
	if session.RefreshToken != "refresh" {
		t.Fatalf("refresh token = %q, want refresh", session.RefreshToken)
	}
}

func TestRefreshSession(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/refresh", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["refresh_token"] != "old-refresh" {
			t.Fatalf("refresh_token = %q", body["refresh_token"])
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"access_token":"new-token","refresh_token":"new-refresh","expires_in":3600}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	session, err := c.RefreshSession(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{RefreshToken: "old-refresh"})
	if err != nil {
		t.Fatalf("RefreshSession: %v", err)
	}
	if session.AccessToken != "new-token" {
		t.Fatalf("access token = %q, want new-token", session.AccessToken)
	}
	if session.RefreshToken != "new-refresh" {
		t.Fatalf("refresh token = %q, want new-refresh", session.RefreshToken)
	}
	if time.Until(session.ExpiresAt) <= 0 {
		t.Fatalf("expires at = %s, want future", session.ExpiresAt)
	}
}

func TestRefreshSessionFallsBackToBrowserOnCloudflareChallenge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html><title>Just a moment...</title></html>`))
	}))
	defer srv.Close()

	c := New()
	browserCalls := 0
	c.SetBrowserRequestFallback(func(_ context.Context, req connector.BrowserHTTPRequest) (*connector.BrowserHTTPResponse, error) {
		browserCalls++
		if req.Method != http.MethodPost || req.URL != srv.URL+"/api/v1/auth/refresh" {
			t.Fatalf("browser request = %#v", req)
		}
		body, ok := req.Body.(map[string]string)
		if !ok || body["refresh_token"] != "old-refresh" {
			t.Fatalf("browser body = %#v", req.Body)
		}
		return &connector.BrowserHTTPResponse{
			StatusCode: http.StatusOK,
			Body:       []byte(`{"code":0,"message":"success","data":{"access_token":"new-token","refresh_token":"new-refresh","expires_in":3600}}`),
		}, nil
	})

	session, err := c.RefreshSession(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{RefreshToken: "old-refresh"})
	if err != nil {
		t.Fatalf("RefreshSession: %v", err)
	}
	if browserCalls != 1 {
		t.Fatalf("browser calls = %d, want 1", browserCalls)
	}
	if session.AccessToken != "new-token" || session.RefreshToken != "new-refresh" {
		t.Fatalf("session = %#v", session)
	}
}

func TestGetCosts(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/usage/dashboard/stats", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"today_actual_cost":1.23,"total_actual_cost":45.67}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	res, err := c.GetCosts(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{
		AccessToken: "token",
	})
	if err != nil {
		t.Fatalf("GetCosts: %v", err)
	}
	if res.TodayCost != 1.23 {
		t.Fatalf("today cost = %v, want 1.23", res.TodayCost)
	}
	if res.TotalCost != 45.67 {
		t.Fatalf("total cost = %v, want 45.67", res.TotalCost)
	}
}

func TestGetCostsAppliesUpstreamRechargeMultiplier(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/usage/dashboard/stats", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"today_actual_cost":14.4,"total_actual_cost":72}}`))
	})
	mux.HandleFunc("/api/v1/payment/checkout-info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"balance_recharge_multiplier":7.2}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	res, err := c.GetCosts(context.Background(), &connector.Channel{
		SiteURL:                srv.URL,
		RechargeMultiplierMode: connector.RechargeMultiplierModeDivide,
	}, &connector.AuthSession{
		AccessToken: "token",
	})
	if err != nil {
		t.Fatalf("GetCosts: %v", err)
	}
	if res.TodayCost != 2 {
		t.Fatalf("today cost = %v, want 2", res.TodayCost)
	}
	if res.TotalCost != 10 {
		t.Fatalf("total cost = %v, want 10", res.TotalCost)
	}
}

func TestGetBalanceAppliesManualRechargeMultiplier(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/auth/me", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"balance":12.5}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	multiplier := 3.0
	res, err := c.GetBalance(context.Background(), &connector.Channel{
		SiteURL:                srv.URL,
		RechargeMultiplier:     &multiplier,
		RechargeMultiplierMode: connector.RechargeMultiplierModeMultiply,
	}, &connector.AuthSession{
		AccessToken: "token",
	})
	if err != nil {
		t.Fatalf("GetBalance: %v", err)
	}
	if res.Balance != 37.5 {
		t.Fatalf("balance = %v, want 37.5", res.Balance)
	}
}

func TestGetRechargeInfo(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/checkout-info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"methods":{"alipay_direct":{"payment_type":"alipay","currency":"CNY","fee_rate":0,"single_min":5,"single_max":100},"wxpay":{"payment_type":"wxpay","currency":"CNY","fee_rate":0,"single_min":8,"single_max":80},"stripe":{"payment_type":"stripe","single_min":10,"single_max":90}},"global_min":5,"global_max":100,"help_text":"请联系客服","help_image_url":"https://img.example/help.png","alipay_force_qrcode":true}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	info, err := c.GetRechargeInfo(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"})
	if err != nil {
		t.Fatalf("GetRechargeInfo: %v", err)
	}
	if len(info.Methods) != 2 {
		t.Fatalf("methods len = %d, want 2", len(info.Methods))
	}
	if info.Methods[0].Type != "alipay" || info.Methods[1].Type != "wxpay" {
		t.Fatalf("methods = %#v", info.Methods)
	}
	if !info.AlipayForceQRCode {
		t.Fatal("want force qrcode")
	}
}

func TestGetRechargeInfoFiltersUnavailable(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/checkout-info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"methods":{"alipay":{"single_min":5,"single_max":100,"available":false},"wxpay":{"single_min":8,"single_max":80,"available":true}},"global_min":5,"global_max":100}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	info, err := c.GetRechargeInfo(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"})
	if err != nil {
		t.Fatalf("GetRechargeInfo: %v", err)
	}
	if len(info.Methods) != 1 || info.Methods[0].Type != "wxpay" {
		t.Fatalf("methods = %#v", info.Methods)
	}
}

func TestGetRechargeInfoFallsBackToAvailableAlias(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/checkout-info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"methods":{"alipay":{"single_min":50,"single_max":60,"available":false},"alipay_direct":{"single_min":5,"single_max":100,"available":true}},"global_min":5,"global_max":100}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	info, err := c.GetRechargeInfo(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"})
	if err != nil {
		t.Fatalf("GetRechargeInfo: %v", err)
	}
	if len(info.Methods) != 1 || info.Methods[0].Type != "alipay" || info.Methods[0].MinAmount != 5 {
		t.Fatalf("methods = %#v", info.Methods)
	}
}

func TestCreateRechargePrefersQRCodeOnDesktop(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/orders", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"pay_url":"https://pay.example.com/redirect","qr_code":"weixin://wxpay/bizpayurl?pr=test","expires_at":"2026-01-02T03:04:05Z"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	launch, err := c.CreateRecharge(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"}, connector.RechargeRequest{
		Amount:        12.5,
		PaymentMethod: "wxpay",
		IsMobile:      false,
	})
	if err != nil {
		t.Fatalf("CreateRecharge: %v", err)
	}
	if launch.Mode != "qrcode" || launch.QRCode == "" {
		t.Fatalf("launch = %#v", launch)
	}
}

func TestCreateRechargePrefersRedirectOnMobile(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/orders", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"pay_url":"https://pay.example.com/redirect","qr_code":"weixin://wxpay/bizpayurl?pr=test"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	launch, err := c.CreateRecharge(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"}, connector.RechargeRequest{
		Amount:        12.5,
		PaymentMethod: "wxpay",
		IsMobile:      true,
	})
	if err != nil {
		t.Fatalf("CreateRecharge: %v", err)
	}
	if launch.Mode != "redirect" || launch.PayURL != "https://pay.example.com/redirect" {
		t.Fatalf("launch = %#v", launch)
	}
}

func TestCreateRechargeUsesPaymentModeRedirect(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/orders", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"payment_mode":"redirect","pay_url":"https://pay.example.com/redirect","qr_code":"weixin://wxpay/bizpayurl?pr=test"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	launch, err := c.CreateRecharge(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"}, connector.RechargeRequest{
		Amount:        12.5,
		PaymentMethod: "wxpay",
		IsMobile:      false,
	})
	if err != nil {
		t.Fatalf("CreateRecharge: %v", err)
	}
	if launch.Mode != "redirect" || launch.PayURL != "https://pay.example.com/redirect" {
		t.Fatalf("launch = %#v", launch)
	}
}

func TestCreateRechargeUsesPaymentModeQRCode(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/orders", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"payment_mode":"native","pay_url":"https://pay.example.com/redirect","qr_code":"weixin://wxpay/bizpayurl?pr=test"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	launch, err := c.CreateRecharge(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"}, connector.RechargeRequest{
		Amount:        12.5,
		PaymentMethod: "wxpay",
		IsMobile:      true,
	})
	if err != nil {
		t.Fatalf("CreateRecharge: %v", err)
	}
	if launch.Mode != "qrcode" || launch.QRCode == "" {
		t.Fatalf("launch = %#v", launch)
	}
}

func TestCreateRechargeRejectsComplexFlow(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/orders", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"result_type":"oauth_required","oauth":{"authorize_url":"/api/v1/auth/oauth/wechat/payment/start"}}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	_, err := c.CreateRecharge(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"}, connector.RechargeRequest{
		Amount:        12.5,
		PaymentMethod: "wxpay",
	})
	if err == nil || !strings.Contains(err.Error(), "暂不支持") {
		t.Fatalf("err = %v, want unsupported error", err)
	}
}

func TestGetSubscriptionInfo(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/checkout-info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"methods":{"alipay_direct":{"payment_type":"alipay","currency":"CNY","single_min":5,"single_max":100,"available":true},"wxpay":{"payment_type":"wxpay","currency":"CNY","single_min":8,"single_max":80,"available":true},"stripe":{"payment_type":"stripe","available":true}},"plans":[{"id":7,"group_id":3,"group_name":"pro","name":"Pro","description":"专业版","price":29.9,"daily_limit_usd":10,"weekly_limit_usd":50,"monthly_limit_usd":200,"validity_days":30,"validity_unit":"day","features":["高速","独享"],"for_sale":true}]}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	info, err := c.GetSubscriptionInfo(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"})
	if err != nil {
		t.Fatalf("GetSubscriptionInfo: %v", err)
	}
	if len(info.Plans) != 1 || info.Plans[0].ID != "7" || info.Plans[0].GroupName != "pro" || len(info.Plans[0].Features) != 2 {
		t.Fatalf("plans = %#v", info.Plans)
	}
	if info.Plans[0].DailyLimitUSD == nil || *info.Plans[0].DailyLimitUSD != 10 || info.Plans[0].WeeklyLimitUSD == nil || *info.Plans[0].WeeklyLimitUSD != 50 || info.Plans[0].MonthlyLimitUSD == nil || *info.Plans[0].MonthlyLimitUSD != 200 {
		t.Fatalf("limits = %#v", info.Plans[0])
	}
	if len(info.Methods) != 2 || info.Methods[0].Type != "alipay" || info.Methods[1].Type != "wxpay" {
		t.Fatalf("methods = %#v", info.Methods)
	}
	if got := strings.Join(info.Plans[0].PaymentMethods, ","); got != "alipay,wxpay" {
		t.Fatalf("payment methods = %q", got)
	}
}

func TestGetSubscriptionUsage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/subscriptions/progress", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[{"subscription":{"id":9,"group_id":3,"status":"active","starts_at":"2026-01-01T00:00:00Z","expires_at":"2026-02-01T00:00:00Z","group":{"id":3,"name":"pro"}},"progress":{"id":9,"group_name":"pro","expires_at":"2026-02-01T00:00:00Z","expires_in_days":12,"daily":{"limit_usd":10,"used_usd":8,"remaining_usd":2,"percentage":80,"window_start":"2026-01-02T00:00:00Z","resets_at":"2026-01-03T00:00:00Z","resets_in_seconds":3600},"weekly":{"limit_usd":0,"used_usd":0,"remaining_usd":0,"percentage":0},"monthly":{"limit_usd":100,"used_usd":95,"remaining_usd":5,"percentage":95,"window_start":"2026-01-01T00:00:00Z","resets_at":"2026-02-01T00:00:00Z","resets_in_seconds":86400}}}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	info, err := c.GetSubscriptionUsage(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"})
	if err != nil {
		t.Fatalf("GetSubscriptionUsage: %v", err)
	}
	if len(info.Items) != 1 {
		t.Fatalf("items = %#v", info.Items)
	}
	item := info.Items[0]
	if item.ID != 9 || item.GroupID != 3 || item.GroupName != "pro" || item.Status != "active" {
		t.Fatalf("item = %#v", item)
	}
	if item.Daily == nil || item.Daily.UsedPercent != 80 || item.Daily.RemainingPercent != 20 || item.Daily.RemainingUSD != 2 {
		t.Fatalf("daily = %#v", item.Daily)
	}
	if item.Weekly != nil {
		t.Fatalf("weekly should be hidden for unlimited limit: %#v", item.Weekly)
	}
	if item.Monthly == nil || item.Monthly.RemainingPercent != 5 {
		t.Fatalf("monthly = %#v", item.Monthly)
	}
}

func TestGetSubscriptionUsageDirectSubscriptionList(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/subscriptions/progress", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[{"id":21,"user_id":1,"group_id":14,"starts_at":"2026-06-17T20:08:51.441599+08:00","expires_at":"2026-06-18T20:08:51.441599+08:00","status":"active","daily_window_start":null,"weekly_window_start":null,"monthly_window_start":null,"daily_usage_usd":25,"weekly_usage_usd":0,"monthly_usage_usd":0,"group":{"id":14,"name":"Codex 100刀","daily_limit_usd":100,"weekly_limit_usd":0,"monthly_limit_usd":0}}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	info, err := c.GetSubscriptionUsage(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"})
	if err != nil {
		t.Fatalf("GetSubscriptionUsage: %v", err)
	}
	if len(info.Items) != 1 {
		t.Fatalf("items = %#v", info.Items)
	}
	item := info.Items[0]
	if item.ID != 21 || item.GroupID != 14 || item.GroupName != "Codex 100刀" || item.Status != "active" {
		t.Fatalf("item = %#v", item)
	}
	if item.Daily == nil || item.Daily.LimitUSD != 100 || item.Daily.UsedUSD != 25 || item.Daily.RemainingUSD != 75 || item.Daily.RemainingPercent != 75 {
		t.Fatalf("daily = %#v", item.Daily)
	}
	if item.Weekly != nil || item.Monthly != nil {
		t.Fatalf("unlimited windows should be hidden: weekly=%#v monthly=%#v", item.Weekly, item.Monthly)
	}
}

func TestGetSubscriptionUsageSubscriptionFallbackLimits(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/subscriptions/progress", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[{"subscription":{"id":21,"group_id":14,"status":"active","starts_at":"2026-06-17T20:08:51.441599+08:00","expires_at":"2026-06-18T20:08:51.441599+08:00","daily_usage_usd":0,"weekly_usage_usd":0,"monthly_usage_usd":0,"group":{"id":14,"name":"Codex 100刀","daily_limit_usd":100,"weekly_limit_usd":0,"monthly_limit_usd":0}},"progress":{"id":21,"group_name":"Codex 100刀","expires_at":"2026-06-18T20:08:51.441599+08:00","expires_in_days":1}}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	info, err := c.GetSubscriptionUsage(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"})
	if err != nil {
		t.Fatalf("GetSubscriptionUsage: %v", err)
	}
	if len(info.Items) != 1 {
		t.Fatalf("items = %#v", info.Items)
	}
	item := info.Items[0]
	if item.Daily == nil || item.Daily.LimitUSD != 100 || item.Daily.UsedUSD != 0 || item.Daily.RemainingUSD != 100 || item.Daily.RemainingPercent != 100 {
		t.Fatalf("daily = %#v", item.Daily)
	}
	if item.Weekly != nil || item.Monthly != nil {
		t.Fatalf("unlimited windows should be hidden: weekly=%#v monthly=%#v", item.Weekly, item.Monthly)
	}
}

func TestCreateSubscriptionQRCode(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/orders", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["order_type"] != "subscription" || body["plan_id"] != float64(7) || body["payment_type"] != "wxpay" {
			t.Fatalf("body = %#v", body)
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"payment_mode":"native","pay_url":"https://pay.example.com/redirect","qr_code":"weixin://wxpay/bizpayurl?pr=test","expires_at":"2026-01-02T03:04:05Z"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	launch, err := c.CreateSubscription(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"}, connector.SubscriptionRequest{
		PlanID:        "7",
		PaymentMethod: "wxpay",
		IsMobile:      true,
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	if launch.Mode != "qrcode" || launch.QRCode == "" {
		t.Fatalf("launch = %#v", launch)
	}
}

func TestCreateSubscriptionRedirect(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/orders", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"payment_mode":"redirect","pay_url":"https://pay.example.com/redirect","qr_code":"weixin://wxpay/bizpayurl?pr=test"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	launch, err := c.CreateSubscription(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"}, connector.SubscriptionRequest{
		PlanID:        "7",
		PaymentMethod: "alipay",
	})
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}
	if launch.Mode != "redirect" || launch.PayURL != "https://pay.example.com/redirect" {
		t.Fatalf("launch = %#v", launch)
	}
}

func TestCreateSubscriptionRejectsComplexFlow(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/payment/orders", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"client_secret":"secret"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	_, err := c.CreateSubscription(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{AccessToken: "token"}, connector.SubscriptionRequest{
		PlanID:        "7",
		PaymentMethod: "wxpay",
	})
	if err == nil || !strings.Contains(err.Error(), "暂不支持") {
		t.Fatalf("err = %v, want unsupported error", err)
	}
}

func TestListAPIKeys(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/groups/available", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[{"id":3,"name":"pro","description":"专业组","platform":"grok","rate_multiplier":1.2}]}`))
	})
	mux.HandleFunc("/api/v1/groups/rates", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"3":1.5}}`))
	})
	mux.HandleFunc("/api/v1/keys", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("page"); got != "2" {
			t.Fatalf("page = %q, want 2", got)
		}
		if got := r.URL.Query().Get("page_size"); got != "10" {
			t.Fatalf("page_size = %q, want 10", got)
		}
		if got := r.URL.Query().Get("search"); got != "main" {
			t.Fatalf("search = %q, want main", got)
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"items":[{"id":8,"key":"sk-full","name":"main","group_id":3,"status":"active","ip_whitelist":["1.1.1.1"],"ip_blacklist":[],"quota":10,"quota_used":2,"rate_limit_5h":1,"usage_5h":0.5}],"total":1,"page":2,"page_size":10,"pages":1}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	page, err := c.ListAPIKeys(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{AccessToken: "token"}, connector.APIKeyQuery{
		Page:     2,
		PageSize: 10,
		Search:   "main",
	})
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Key != "sk-full" || page.Items[0].GroupID == nil || *page.Items[0].GroupID != 3 || page.Items[0].GroupName != "pro" || page.Items[0].GroupRatio != 1.5 {
		t.Fatalf("page = %#v", page)
	}
}

func TestListAPIKeyGroups(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/groups/available", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[{"id":3,"name":"pro","description":"专业组","platform":"grok","rate_multiplier":1.2}]}`))
	})
	mux.HandleFunc("/api/v1/groups/rates", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"3":1.5}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	groups, err := c.ListAPIKeyGroups(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{AccessToken: "token"})
	if err != nil {
		t.Fatalf("ListAPIKeyGroups: %v", err)
	}
	if len(groups) != 1 || groups[0].ID == nil || *groups[0].ID != 3 || groups[0].Name != "pro" || groups[0].Ratio != 1.5 {
		t.Fatalf("groups = %#v", groups)
	}
}

func TestGetRatesIncludesGroupPlatform(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/groups/available", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[{"id":3,"name":"pro","description":"专业组","platform":"xai","rate_multiplier":1.2}]}`))
	})
	mux.HandleFunc("/api/v1/groups/rates", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"3":1.5}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	rates, err := New().GetRates(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{AccessToken: "token"})
	if err != nil {
		t.Fatalf("GetRates: %v", err)
	}
	if len(rates) != 1 || !reflect.DeepEqual(rates[0].Platforms, []string{"grok"}) {
		t.Fatalf("rates = %#v", rates)
	}
}

func TestGetAnnouncements(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/announcements", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer token" {
			t.Fatalf("authorization = %q", got)
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[{"id":9,"title":"维护公告","content":"今晚维护","notify_mode":"popup","created_at":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T04:04:05Z"}]}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	items, err := c.GetAnnouncements(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{AccessToken: "token"})
	if err != nil {
		t.Fatalf("GetAnnouncements: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items len = %d, want 1", len(items))
	}
	if items[0].SourceKey != "9" || items[0].Title != "维护公告" || items[0].Type != "popup" {
		t.Fatalf("item = %#v", items[0])
	}
	if items[0].PublishedAt == nil || items[0].PublishedAt.Format("2006-01-02T15:04:05Z") != "2026-01-02T03:04:05Z" {
		t.Fatalf("published at = %#v", items[0].PublishedAt)
	}
	if items[0].SourceUpdatedAt == nil || items[0].SourceUpdatedAt.Format("2006-01-02T15:04:05Z") != "2026-01-02T04:04:05Z" {
		t.Fatalf("updated at = %#v", items[0].SourceUpdatedAt)
	}
}

func TestCreateUpdateDeleteRevealAPIKey(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/keys", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method = %s, want POST", r.Method)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode create: %v", err)
		}
		if body["name"] != "main" || body["custom_key"] != "sk-custom" {
			t.Fatalf("create body = %#v", body)
		}
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"id":8,"key":"sk-custom","name":"main","status":"active"}}`))
	})
	mux.HandleFunc("/api/v1/keys/8", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode update: %v", err)
			}
			if body["status"] != "inactive" {
				t.Fatalf("update body = %#v", body)
			}
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"id":8,"key":"sk-custom","name":"main","status":"disabled"}}`))
		case http.MethodDelete:
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"message":"ok"}}`))
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"id":8,"key":"sk-custom","name":"main","status":"active"}}`))
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	session := &connector.AuthSession{AccessToken: "token"}
	channel := &connector.Channel{SiteURL: "http://127.0.0.1:1", APIBaseURL: srv.URL}
	created, err := c.CreateAPIKey(context.Background(), channel, session, connector.APIKeyCreateRequest{
		Name:      "main",
		CustomKey: "sk-custom",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if created.Key != "sk-custom" {
		t.Fatalf("created = %#v", created)
	}
	updated, err := c.UpdateAPIKey(context.Background(), channel, session, 8, connector.APIKeyUpdateRequest{
		Status: strPtr("disabled"),
	})
	if err != nil {
		t.Fatalf("UpdateAPIKey: %v", err)
	}
	if updated.Status != "disabled" {
		t.Fatalf("updated status = %q", updated.Status)
	}
	if err := c.DeleteAPIKey(context.Background(), channel, session, 8); err != nil {
		t.Fatalf("DeleteAPIKey: %v", err)
	}
	key, err := c.RevealAPIKey(context.Background(), channel, session, 8)
	if err != nil {
		t.Fatalf("RevealAPIKey: %v", err)
	}
	if key != "sk-custom" {
		t.Fatalf("key = %q", key)
	}
}

func TestAPIKeyWritesFallBackToBrowserOnCloudflareChallenge(t *testing.T) {
	directCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		directCalls++
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html><title>Attention Required! | Cloudflare</title></html>`))
	}))
	defer srv.Close()

	c := New()
	c.cloudflareRetryDelay = 0
	browserMethods := make([]string, 0, 3)
	c.SetBrowserRequestFallback(func(_ context.Context, req connector.BrowserHTTPRequest) (*connector.BrowserHTTPResponse, error) {
		browserMethods = append(browserMethods, req.Method)
		if req.Headers["Authorization"] != "Bearer token" {
			t.Fatalf("authorization = %q", req.Headers["Authorization"])
		}
		switch req.Method {
		case http.MethodPost:
			if req.URL != srv.URL+"/api/v1/keys" {
				t.Fatalf("create URL = %q", req.URL)
			}
			body, ok := req.Body.(map[string]any)
			if !ok || body["name"] != "main" {
				t.Fatalf("create body = %#v", req.Body)
			}
			return &connector.BrowserHTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"code":0,"message":"success","data":{"id":8,"key":"sk-browser","name":"main","status":"active"}}`)}, nil
		case http.MethodPut:
			if req.URL != srv.URL+"/api/v1/keys/8" {
				t.Fatalf("update URL = %q", req.URL)
			}
			return &connector.BrowserHTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"code":0,"message":"success","data":{"id":8,"key":"sk-browser","name":"main","status":"disabled"}}`)}, nil
		case http.MethodDelete:
			if req.URL != srv.URL+"/api/v1/keys/8" {
				t.Fatalf("delete URL = %q", req.URL)
			}
			return &connector.BrowserHTTPResponse{StatusCode: http.StatusOK, Body: []byte(`{"code":0,"message":"success","data":{"message":"ok"}}`)}, nil
		default:
			t.Fatalf("unexpected browser method %q", req.Method)
			return nil, nil
		}
	})

	channel := &connector.Channel{SiteURL: srv.URL}
	session := &connector.AuthSession{AccessToken: "token"}
	created, err := c.CreateAPIKey(context.Background(), channel, session, connector.APIKeyCreateRequest{Name: "main"})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if created.Key != "sk-browser" {
		t.Fatalf("created = %#v", created)
	}
	updated, err := c.UpdateAPIKey(context.Background(), channel, session, 8, connector.APIKeyUpdateRequest{Status: strPtr("disabled")})
	if err != nil {
		t.Fatalf("UpdateAPIKey: %v", err)
	}
	if updated.Status != "disabled" {
		t.Fatalf("updated = %#v", updated)
	}
	if err := c.DeleteAPIKey(context.Background(), channel, session, 8); err != nil {
		t.Fatalf("DeleteAPIKey: %v", err)
	}
	if directCalls != 6 {
		t.Fatalf("direct calls = %d, want 6 (one retry per write)", directCalls)
	}
	if !reflect.DeepEqual(browserMethods, []string{http.MethodPost, http.MethodPut, http.MethodDelete}) {
		t.Fatalf("browser methods = %#v", browserMethods)
	}
}

func TestBuildSub2UpdateAPIKeyPreservesUnspecifiedIPLists(t *testing.T) {
	groupID := int64(3)
	body, err := buildSub2UpdateAPIKey(connector.APIKeyUpdateRequest{GroupID: &groupID})
	if err != nil {
		t.Fatalf("build group update: %v", err)
	}
	if body["group_id"] != groupID {
		t.Fatalf("group_id = %#v", body["group_id"])
	}
	if _, ok := body["ip_whitelist"]; ok {
		t.Fatalf("group-only update contains ip_whitelist: %#v", body)
	}
	if _, ok := body["ip_blacklist"]; ok {
		t.Fatalf("group-only update contains ip_blacklist: %#v", body)
	}

	body, err = buildSub2UpdateAPIKey(connector.APIKeyUpdateRequest{
		IPWhitelist: []string{},
		IPBlacklist: []string{},
	})
	if err != nil {
		t.Fatalf("build explicit empty ip update: %v", err)
	}
	if _, ok := body["ip_whitelist"]; !ok {
		t.Fatalf("explicit empty ip_whitelist omitted: %#v", body)
	}
	if _, ok := body["ip_blacklist"]; !ok {
		t.Fatalf("explicit empty ip_blacklist omitted: %#v", body)
	}
}

func strPtr(v string) *string {
	return &v
}
