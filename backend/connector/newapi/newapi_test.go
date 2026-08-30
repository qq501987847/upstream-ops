package newapi

import (
	"context"
	"encoding/json"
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
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{}}`))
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

func TestLoginAddsExtraParams(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/user/login", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if body["username"] != "u" || body["password"] != "p" || body["device_id"] != "d1" {
			t.Fatalf("body = %#v", body)
		}
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "abc"})
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"id":7}}`))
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
	if session.UserID != "7" || session.Cookie == "" {
		t.Fatalf("session = %#v", session)
	}
}

func TestCheckAuthBalanceAndCostsShareStatusAndSelfRequests(t *testing.T) {
	statusCalls, selfCalls, statCalls := 0, 0, 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		statusCalls++
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota_per_unit":500000}}`))
	})
	mux.HandleFunc("/api/user/self", func(w http.ResponseWriter, r *http.Request) {
		selfCalls++
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota":1000000,"used_quota":2000000}}`))
	})
	mux.HandleFunc("/api/log/self/stat", func(w http.ResponseWriter, r *http.Request) {
		statCalls++
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota":500000}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	ch := &connector.Channel{SiteURL: srv.URL}
	session := &connector.AuthSession{Cookie: "session=1", UserID: "7"}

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

	if bal.Balance != 2 {
		t.Fatalf("balance = %v, want 2", bal.Balance)
	}
	if costs.TodayCost != 1 || costs.TotalCost != 4 {
		t.Fatalf("costs = %#v, want today 1 / total 4", costs)
	}
	// 记忆化后整个周期 /api/status 与 /api/user/self 各只应命中上游一次。
	if statusCalls != 1 {
		t.Fatalf("status calls = %d, want 1", statusCalls)
	}
	if selfCalls != 1 {
		t.Fatalf("self calls = %d, want 1", selfCalls)
	}
	if statCalls != 1 {
		t.Fatalf("log stat calls = %d, want 1", statCalls)
	}
}

func TestSelfCacheNotSharedAcrossSessions(t *testing.T) {
	selfCalls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota_per_unit":500000}}`))
	})
	mux.HandleFunc("/api/user/self", func(w http.ResponseWriter, r *http.Request) {
		selfCalls++
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota":1000000}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	ch := &connector.Channel{SiteURL: srv.URL}
	if err := c.CheckAuth(context.Background(), ch, &connector.AuthSession{Cookie: "session=a", UserID: "7"}); err != nil {
		t.Fatalf("CheckAuth: %v", err)
	}
	// EnsureSession 可能中途刷新 session：换了凭据必须重新外呼，不得复用旧响应。
	if _, err := c.GetBalance(context.Background(), ch, &connector.AuthSession{Cookie: "session=b", UserID: "7"}); err != nil {
		t.Fatalf("GetBalance: %v", err)
	}
	if selfCalls != 2 {
		t.Fatalf("self calls = %d, want 2 (per-credential cache)", selfCalls)
	}
}

func TestRedeemCodeInvalidatesSelfCache(t *testing.T) {
	selfCalls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota_per_unit":500000}}`))
	})
	mux.HandleFunc("/api/user/self", func(w http.ResponseWriter, r *http.Request) {
		selfCalls++
		if selfCalls == 1 {
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota":500000}}`))
			return
		}
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota":1500000}}`))
	})
	mux.HandleFunc("/api/user/topup", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":1000000}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	ch := &connector.Channel{SiteURL: srv.URL}
	session := &connector.AuthSession{Cookie: "session=1", UserID: "7"}
	if err := c.CheckAuth(context.Background(), ch, session); err != nil {
		t.Fatalf("CheckAuth: %v", err)
	}
	if _, err := c.RedeemCode(context.Background(), ch, session, "gift"); err != nil {
		t.Fatalf("RedeemCode: %v", err)
	}
	// 兑换后额度已变：GetBalance 必须重新外呼拿到新值，而不是吃 CheckAuth 的缓存。
	bal, err := c.GetBalance(context.Background(), ch, session)
	if err != nil {
		t.Fatalf("GetBalance: %v", err)
	}
	if selfCalls != 2 {
		t.Fatalf("self calls = %d, want 2 (cache invalidated after redeem)", selfCalls)
	}
	if bal.Balance != 3 {
		t.Fatalf("balance = %v, want 3 (post-redeem value)", bal.Balance)
	}
}

func TestGetCosts(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota_per_unit":500000}}`))
	})
	mux.HandleFunc("/api/log/self/stat", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("type"); got != "0" {
			t.Fatalf("type = %q, want 0", got)
		}
		if r.URL.Query().Get("start_timestamp") == "" || r.URL.Query().Get("end_timestamp") == "" {
			t.Fatalf("expected start/end timestamp")
		}
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota":1000000,"rpm":0,"tpm":0}}`))
	})
	mux.HandleFunc("/api/user/self", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota":3416846,"used_quota":39091119}}`))
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	res, err := c.GetCosts(context.Background(), &connector.Channel{
		SiteURL: srv.URL,
	}, &connector.AuthSession{
		Cookie: "session=1",
		UserID: "7",
	})
	if err != nil {
		t.Fatalf("GetCosts: %v", err)
	}
	if res.TodayCost != 2 {
		t.Fatalf("today cost = %v, want 2", res.TodayCost)
	}
	if res.TotalCost != 78.1822 {
		t.Fatalf("total cost = %v, want 78.1822", res.TotalCost)
	}
}

func TestGetCostsAppliesManualRechargeMultiplier(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota_per_unit":500000}}`))
	})
	mux.HandleFunc("/api/log/self/stat", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota":1000000}}`))
	})
	mux.HandleFunc("/api/user/self", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"used_quota":5000000}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	multiplier := 2.0
	res, err := c.GetCosts(context.Background(), &connector.Channel{
		SiteURL:                srv.URL,
		RechargeMultiplier:     &multiplier,
		RechargeMultiplierMode: connector.RechargeMultiplierModeDivide,
	}, &connector.AuthSession{
		Cookie: "session=1",
		UserID: "7",
	})
	if err != nil {
		t.Fatalf("GetCosts: %v", err)
	}
	if res.TodayCost != 1 {
		t.Fatalf("today cost = %v, want 1", res.TodayCost)
	}
	if res.TotalCost != 5 {
		t.Fatalf("total cost = %v, want 5", res.TotalCost)
	}
}

func TestGetCostsAppliesUpstreamRechargeMultiplier(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota_per_unit":500000,"price":7.2}}`))
	})
	mux.HandleFunc("/api/log/self/stat", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota":1000000}}`))
	})
	mux.HandleFunc("/api/user/self", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"used_quota":5000000}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	res, err := c.GetCosts(context.Background(), &connector.Channel{
		SiteURL:                srv.URL,
		RechargeMultiplierMode: connector.RechargeMultiplierModeDivide,
	}, &connector.AuthSession{
		Cookie: "session=1",
		UserID: "7",
	})
	if err != nil {
		t.Fatalf("GetCosts: %v", err)
	}
	if res.TodayCost != 14.4 {
		t.Fatalf("today cost = %v, want 14.4", res.TodayCost)
	}
	if res.TotalCost != 72 {
		t.Fatalf("total cost = %v, want 72", res.TotalCost)
	}
}

func TestGetRechargeInfo(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/user/topup/info", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"pay_methods":"[{\"name\":\"支付宝\",\"type\":\"alipay\",\"min_topup\":\"10\"},{\"name\":\"微信\",\"type\":\"wxpay\",\"min_topup\":\"12\"},{\"name\":\"Stripe\",\"type\":\"stripe\",\"min_topup\":\"30\"}]","min_topup":8,"amount_options":"[10,20,50]"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	info, err := c.GetRechargeInfo(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{
		Cookie: "session=1",
		UserID: "7",
	})
	if err != nil {
		t.Fatalf("GetRechargeInfo: %v", err)
	}
	if len(info.Methods) != 2 {
		t.Fatalf("methods len = %d, want 2", len(info.Methods))
	}
	if info.Methods[0].Type != "alipay" || info.Methods[0].MinAmount != 10 {
		t.Fatalf("alipay method = %#v", info.Methods[0])
	}
	if info.AmountStep != 1 {
		t.Fatalf("amount step = %v, want 1", info.AmountStep)
	}
	if len(info.PresetAmounts) != 3 || info.PresetAmounts[2] != 50 {
		t.Fatalf("preset amounts = %#v", info.PresetAmounts)
	}
}

func TestCreateRecharge(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/user/pay", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Cookie"); got != "session=1" {
			t.Fatalf("cookie = %q", got)
		}
		if got := r.Header.Get("New-Api-User"); got != "7" {
			t.Fatalf("user header = %q", got)
		}
		_, _ = w.Write([]byte(`{"message":"success","data":{"pid":"123","type":"alipay"},"url":"https://pay.example.com/submit"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	launch, err := c.CreateRecharge(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{
		Cookie: "session=1",
		UserID: "7",
	}, connector.RechargeRequest{
		Amount:        20,
		PaymentMethod: "alipay",
	})
	if err != nil {
		t.Fatalf("CreateRecharge: %v", err)
	}
	if launch.Mode != "form" {
		t.Fatalf("mode = %q, want form", launch.Mode)
	}
	if launch.FormAction != "https://pay.example.com/submit" {
		t.Fatalf("action = %q", launch.FormAction)
	}
	if launch.FormFields["pid"] != "123" {
		t.Fatalf("pid = %q", launch.FormFields["pid"])
	}
}

func TestCreateRechargeReturnsDataError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/user/pay", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"message":"error","data":"支付方式不存在"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	_, err := c.CreateRecharge(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{
		Cookie: "session=1",
		UserID: "7",
	}, connector.RechargeRequest{
		Amount:        20,
		PaymentMethod: "alipay",
	})
	if err == nil || !strings.Contains(err.Error(), "支付方式不存在") {
		t.Fatalf("err = %v, want data error", err)
	}
}

func TestCreateRechargeRejectsFloatAmount(t *testing.T) {
	c := New()
	_, err := c.CreateRecharge(context.Background(), &connector.Channel{}, &connector.AuthSession{}, connector.RechargeRequest{
		Amount:        1.5,
		PaymentMethod: "alipay",
	})
	if err == nil || !strings.Contains(err.Error(), "正整数") {
		t.Fatalf("err = %v, want integer error", err)
	}
}

func TestSubscriptionUnsupported(t *testing.T) {
	c := New()
	_, err := c.GetSubscriptionInfo(context.Background(), &connector.Channel{}, &connector.AuthSession{})
	if err == nil || !strings.Contains(err.Error(), "不支持订阅") {
		t.Fatalf("GetSubscriptionInfo err = %v, want unsupported error", err)
	}
	_, err = c.CreateSubscription(context.Background(), &connector.Channel{}, &connector.AuthSession{}, connector.SubscriptionRequest{})
	if err == nil || !strings.Contains(err.Error(), "不支持订阅") {
		t.Fatalf("CreateSubscription err = %v, want unsupported error", err)
	}
	_, err = c.GetSubscriptionUsage(context.Background(), &connector.Channel{}, &connector.AuthSession{})
	if err == nil || !strings.Contains(err.Error(), "不支持订阅") {
		t.Fatalf("GetSubscriptionUsage err = %v, want unsupported error", err)
	}
}

func TestListAPIKeys(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/user/self/groups", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"default":{"ratio":1.25,"desc":"默认分组"}}}`))
	})
	mux.HandleFunc("/api/token/", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("p"); got != "2" {
			t.Fatalf("p = %q, want 2", got)
		}
		if got := r.URL.Query().Get("page_size"); got != "10" {
			t.Fatalf("page_size = %q, want 10", got)
		}
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"items":[{"id":9,"key":"sk**********abcd","status":1,"name":"main","created_time":1700000000,"accessed_time":1700000100,"expired_time":-1,"remain_quota":100,"used_quota":5,"unlimited_quota":false,"model_limits_enabled":true,"model_limits":"gpt-4","allow_ips":"1.1.1.1","group":"default","cross_group_retry":true}],"total":1,"page":2,"page_size":10,"pages":1}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	page, err := c.ListAPIKeys(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{
		Cookie: "session=1",
		UserID: "7",
	}, connector.APIKeyQuery{Page: 2, PageSize: 10})
	if err != nil {
		t.Fatalf("ListAPIKeys: %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Status != "active" || page.Items[0].AllowIPs != "1.1.1.1" || page.Items[0].GroupName != "default" || page.Items[0].GroupRatio != 1.25 {
		t.Fatalf("page = %#v", page)
	}
}

func TestListAPIKeyGroups(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/user/self/groups", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"default":{"ratio":1.25,"desc":"默认分组"},"auto":{"ratio":"自动","desc":"跳过"}}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	groups, err := c.ListAPIKeyGroups(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{
		Cookie: "session=1",
		UserID: "7",
	})
	if err != nil {
		t.Fatalf("ListAPIKeyGroups: %v", err)
	}
	if len(groups) != 1 || groups[0].Name != "default" || groups[0].Description != "默认分组" || groups[0].Ratio != 1.25 {
		t.Fatalf("groups = %#v", groups)
	}
}

func TestGetRatesDiscoversAllGroupPlatformsFromUserModels(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/user/self/groups", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"mixed":{"ratio":1.5,"desc":"混合分组"},"grok":{"ratio":0.8,"desc":"Grok"}}}`))
	})
	mux.HandleFunc("/api/user/models", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("New-Api-User"); got != "7" {
			t.Errorf("New-Api-User = %q, want 7", got)
		}
		switch r.URL.Query().Get("group") {
		case "mixed":
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":["gpt-4.1","claude-sonnet-4","gemini-2.5-pro"]}`))
		case "grok":
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":["grok-4"]}`))
		default:
			t.Errorf("unexpected group %q", r.URL.Query().Get("group"))
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	rates, err := New().GetRates(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{
		Cookie: "session=1",
		UserID: "7",
	})
	if err != nil {
		t.Fatalf("GetRates: %v", err)
	}
	byName := make(map[string]connector.RateResult, len(rates))
	for _, rate := range rates {
		byName[rate.ModelName] = rate
	}
	if got := byName["mixed"].Platforms; !reflect.DeepEqual(got, []string{"anthropic", "openai", "gemini"}) {
		t.Fatalf("mixed platforms = %#v", got)
	}
	if got := byName["grok"].Platforms; !reflect.DeepEqual(got, []string{"grok"}) {
		t.Fatalf("grok platforms = %#v", got)
	}
}

func TestGetRatesKeepsRatesWhenPlatformDiscoveryFails(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/user/self/groups", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"default":{"ratio":1,"desc":"默认"}}}`))
	})
	mux.HandleFunc("/api/user/models", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	rates, err := New().GetRates(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{Cookie: "session=1", UserID: "7"})
	if err != nil {
		t.Fatalf("GetRates: %v", err)
	}
	if len(rates) != 1 || rates[0].ModelName != "default" || len(rates[0].Platforms) != 0 {
		t.Fatalf("rates = %#v", rates)
	}
}

func TestGetAnnouncements(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"announcements":[{"id":12,"title":"平台公告","content":"维护通知","type":"warning","publishDate":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T04:04:05Z"}]}}`))
	})
	mux.HandleFunc("/api/notice", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":"站点公告"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	items, err := c.GetAnnouncements(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{})
	if err != nil {
		t.Fatalf("GetAnnouncements: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("items len = %d, want 2", len(items))
	}
	if items[0].SourceKey != "id:12" || items[0].Title != "平台公告" || items[0].Type != "warning" {
		t.Fatalf("first item = %#v", items[0])
	}
	if !strings.HasPrefix(items[1].SourceKey, "hash:") || items[1].Content != "站点公告" {
		t.Fatalf("second item = %#v", items[1])
	}
}

func TestGetAnnouncementsFromNoticeOnly(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"announcements":[]}}`))
	})
	mux.HandleFunc("/api/notice", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":"文本公告"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	items, err := c.GetAnnouncements(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{})
	if err != nil {
		t.Fatalf("GetAnnouncements: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items len = %d, want 1", len(items))
	}
	if !strings.HasPrefix(items[0].SourceKey, "hash:") || items[0].Content != "文本公告" {
		t.Fatalf("item = %#v", items[0])
	}
}

func TestGetAnnouncementsEmpty(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"announcements":[]}}`))
	})
	mux.HandleFunc("/api/notice", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":""}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	items, err := c.GetAnnouncements(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{})
	if err != nil {
		t.Fatalf("GetAnnouncements: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("items len = %d, want 0", len(items))
	}
}

func TestSearchAPIKeys(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/token/search", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("keyword"); got != "main" {
			t.Fatalf("keyword = %q, want main", got)
		}
		if got := r.URL.Query().Get("token"); got != "main" {
			t.Fatalf("token = %q, want main", got)
		}
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"items":[],"total":0,"page":1,"page_size":20,"pages":1}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	_, err := c.ListAPIKeys(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{
		Cookie: "session=1",
		UserID: "7",
	}, connector.APIKeyQuery{Search: "main"})
	if err != nil {
		t.Fatalf("ListAPIKeys search: %v", err)
	}
}

func TestCreateUpdateDeleteRevealAPIKey(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/token/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"items":[],"total":0,"page":1,"page_size":100,"pages":0}}`))
		case http.MethodPost:
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode create: %v", err)
			}
			if body["name"] != "main" || body["custom_key"] != "sk-custom" {
				t.Fatalf("create body = %#v", body)
			}
			_, _ = w.Write([]byte(`{"success":true,"message":""}`))
		case http.MethodPut:
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode update: %v", err)
			}
			if body["id"] != float64(9) || body["status"] != float64(2) {
				t.Fatalf("update body = %#v", body)
			}
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"id":9,"status":2,"name":"main disabled"}}`))
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
	})
	mux.HandleFunc("/api/token/search", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Fatalf("method = %s, want GET", r.Method)
		}
		if got := r.URL.Query().Get("keyword"); got != "main" {
			t.Fatalf("keyword = %q, want main", got)
		}
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"items":[{"id":9,"status":1,"name":"main","expired_time":-1,"group":"default"}],"total":1,"page":1,"page_size":20,"pages":1}}`))
	})
	mux.HandleFunc("/api/token/9", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Fatalf("method = %s, want DELETE", r.Method)
		}
		_, _ = w.Write([]byte(`{"success":true,"message":""}`))
	})
	mux.HandleFunc("/api/token/9/key", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("method = %s, want POST", r.Method)
		}
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"key":"sk-full"}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := New()
	session := &connector.AuthSession{Cookie: "session=1", UserID: "7"}
	channel := &connector.Channel{SiteURL: "http://127.0.0.1:1", APIBaseURL: srv.URL}
	created, err := c.CreateAPIKey(context.Background(), channel, session, connector.APIKeyCreateRequest{
		Name:      "main",
		CustomKey: "sk-custom",
	})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if created.ID != 9 {
		t.Fatalf("created id = %d, want 9", created.ID)
	}
	updated, err := c.UpdateAPIKey(context.Background(), channel, session, 9, connector.APIKeyUpdateRequest{
		Status: strPtr("disabled"),
	})
	if err != nil {
		t.Fatalf("UpdateAPIKey: %v", err)
	}
	if updated.Status != "disabled" {
		t.Fatalf("updated status = %q", updated.Status)
	}
	if err := c.DeleteAPIKey(context.Background(), channel, session, 9); err != nil {
		t.Fatalf("DeleteAPIKey: %v", err)
	}
	key, err := c.RevealAPIKey(context.Background(), channel, session, 9)
	if err != nil {
		t.Fatalf("RevealAPIKey: %v", err)
	}
	if key != "sk-full" {
		t.Fatalf("key = %q", key)
	}
}

func TestBuildNewAPIUpdateTokenGroupOnly(t *testing.T) {
	group := "pro"
	body := buildNewAPIUpdateToken(9, connector.APIKeyUpdateRequest{Group: &group})
	if body["id"] != 9 || body["group"] != group {
		t.Fatalf("group update body = %#v", body)
	}
	if len(body) != 2 {
		t.Fatalf("group update contains unrelated fields: %#v", body)
	}
}

func TestCreateAPIKeyFallsBackToListWhenSearchMisses(t *testing.T) {
	mux := http.NewServeMux()
	listCalls := 0
	mux.HandleFunc("/api/user/self/groups", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"default":{"ratio":1,"desc":"default"}}}`))
	})
	mux.HandleFunc("/api/token/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			_, _ = w.Write([]byte(`{"success":true,"message":""}`))
		case http.MethodGet:
			listCalls++
			if listCalls == 1 {
				_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"items":[{"id":18,"status":1,"name":"old","expired_time":-1,"group":"default"}],"total":1,"page":1,"page_size":100,"pages":1}}`))
				return
			}
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"items":[{"id":19,"status":1,"name":"server-renamed","expired_time":-1,"group":"default"},{"id":18,"status":1,"name":"old","expired_time":-1,"group":"default"}],"total":2,"page":1,"page_size":100,"pages":1}}`))
		default:
			t.Fatalf("unexpected method %s", r.Method)
		}
	})
	mux.HandleFunc("/api/token/search", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"items":[],"total":0,"page":1,"page_size":20,"pages":0}}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	created, err := New().CreateAPIKey(context.Background(), &connector.Channel{SiteURL: srv.URL}, &connector.AuthSession{
		Cookie: "session=1",
		UserID: "7",
	}, connector.APIKeyCreateRequest{Name: "main"})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if created.ID != 19 {
		t.Fatalf("created id = %d, want 19", created.ID)
	}
}

func strPtr(v string) *string {
	return &v
}
