package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/captcha"
	"github.com/bejix/upstream-ops/backend/channel"
	"github.com/bejix/upstream-ops/backend/connector"
	_ "github.com/bejix/upstream-ops/backend/connector/newapi"
	_ "github.com/bejix/upstream-ops/backend/connector/sub2api"
	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/notify"
	"github.com/bejix/upstream-ops/backend/storage"
	"gorm.io/gorm"
)

func TestCloudflareFailureRequiresConsecutiveFailuresBeforeNotification(t *testing.T) {
	svc := &Service{}
	err := errors.New("sub2api me: status 403: Just a moment...")

	if svc.shouldNotifyError(4, "余额采集失败", err) {
		t.Fatal("first Cloudflare failure should be suppressed")
	}
	if !svc.shouldNotifyError(4, "余额采集失败", err) {
		t.Fatal("second consecutive Cloudflare failure should notify")
	}
	if svc.shouldNotifyError(4, "余额采集失败", err) {
		t.Fatal("same failure streak should not notify repeatedly")
	}

	svc.resetFailure(4, "余额采集失败")
	if svc.shouldNotifyError(4, "余额采集失败", err) {
		t.Fatal("success should reset the failure streak")
	}
	if !svc.shouldNotifyError(4, "余额采集失败", errors.New("connection refused")) {
		t.Fatal("non-Cloudflare failures should notify immediately")
	}

	timeoutErr := errors.New(`sub2api login http: Post "https://mdkj.lol/api/v1/auth/login": net/http: timeout awaiting response headers`)
	if svc.shouldNotifyError(4, "登录失败", timeoutErr) {
		t.Fatal("first upstream timeout should be suppressed")
	}
	if !svc.shouldNotifyError(4, "登录失败", timeoutErr) {
		t.Fatal("second consecutive upstream timeout should notify")
	}
	if svc.shouldNotifyError(4, "登录失败", timeoutErr) {
		t.Fatal("same upstream timeout streak should not notify repeatedly")
	}
}

func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := storage.Open(storage.DBConfig{
		Driver: storage.DBDriverSQLite,
		Path:   filepath.Join(t.TempDir(), "monitor-test.db"),
	})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := storage.AutoMigrate(db); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func TestRefreshBalanceUsesBrowserFallbackForCloudflare(t *testing.T) {
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	authSessions := storage.NewAuthSessions(db)
	captchas := storage.NewCaptchas(db)
	announcements := storage.NewUpstreamAnnouncements(db)
	rates := storage.NewRates(db)
	monitorLogs := storage.NewMonitorLogs(db)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<html><title>Just a moment...</title></html>`))
	}))
	defer apiSrv.Close()

	bridgePath := filepath.Join(t.TempDir(), "chrome-bridge.mjs")
	bridgeScript := `
import { appendFileSync } from "node:fs";
const actionIndex = process.argv.indexOf("--action");
const action = actionIndex >= 0 ? process.argv[actionIndex + 1] : "";
appendFileSync(new URL("./bridge-actions.log", import.meta.url), action + "\n");
if (action === "close") {
  process.stdout.write(JSON.stringify({ ok: true, error: "" }));
  process.exit(0);
}

let raw = "";
for await (const chunk of process.stdin) raw += chunk;
const request = JSON.parse(raw);
let data = {};
if (request.url.endsWith("/api/v1/auth/me")) data = { balance: 12.5 };
if (request.url.endsWith("/api/v1/usage/dashboard/stats")) data = { today_actual_cost: 1.25, total_actual_cost: 3.5 };
if (request.url.endsWith("/api/v1/payment/checkout-info")) data = { balance_recharge_multiplier: 1 };
process.stdout.write(JSON.stringify({
  ok: true,
  status_code: 200,
  body: JSON.stringify({ code: 0, message: "success", data })
}));
`
	if err := os.WriteFile(bridgePath, []byte(bridgeScript), 0o600); err != nil {
		t.Fatalf("write browser bridge: %v", err)
	}
	t.Setenv("UPSTREAM_OPS_WINDOWS_CHROME_BRIDGE", bridgePath)

	ch := &storage.Channel{
		Name:           "cloudflare-sub2api",
		Type:           storage.ChannelTypeSub2API,
		SiteURL:        apiSrv.URL,
		PasswordCipher: mustEncrypt(t, cipher, `{"access_token":"valid-token"}`),
		CredentialMode: storage.CredentialModeToken,
		MonitorEnabled: true,
	}
	if err := channels.Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}

	channelSvc := channel.NewService(channels, authSessions, captchas, rates, monitorLogs, cipher)
	dispatcher := notify.NewDispatcher(notifies, cipher, slog.New(slog.NewTextHandler(io.Discard, nil)), notify.Policy{SendMaxAttempts: 1})
	svc := NewService(channels, announcements, rates, monitorLogs, channelSvc, dispatcher, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err := svc.RefreshBalance(context.Background(), ch); err != nil {
		t.Fatalf("RefreshBalance through browser fallback: %v", err)
	}
	stored, err := channels.FindByID(ch.ID)
	if err != nil {
		t.Fatalf("find channel: %v", err)
	}
	if stored.LastBalance == nil || *stored.LastBalance != 12.5 ||
		stored.TodayCost == nil || *stored.TodayCost != 1.25 ||
		stored.TotalCost == nil || *stored.TotalCost != 3.5 {
		t.Fatalf("stored values = balance %v, today %v, total %v", stored.LastBalance, stored.TodayCost, stored.TotalCost)
	}
	actionLog, err := os.ReadFile(filepath.Join(filepath.Dir(bridgePath), "bridge-actions.log"))
	if err != nil {
		t.Fatalf("read bridge action log: %v", err)
	}
	actions := strings.Fields(string(actionLog))
	requestSessions := 0
	closes := 0
	for _, action := range actions {
		switch action {
		case "request-session":
			requestSessions++
		case "close":
			closes++
		case "request":
			t.Fatalf("bridge actions contain unscoped request: %v", actions)
		}
	}
	if requestSessions < 2 || closes != 1 || actions[len(actions)-1] != "close" {
		t.Fatalf("bridge actions = %v, want multiple request-session actions followed by one close", actions)
	}
}

func TestRefreshRatesRelogsInAfterBusinessRequestRejectsSession(t *testing.T) {
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	authSessions := storage.NewAuthSessions(db)
	captchas := storage.NewCaptchas(db)
	announcements := storage.NewUpstreamAnnouncements(db)
	rates := storage.NewRates(db)
	monitorLogs := storage.NewMonitorLogs(db)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	var logins atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/auth/login":
			n := logins.Add(1)
			_, _ = fmt.Fprintf(w, `{"code":0,"message":"success","data":{"access_token":"token-%d","refresh_token":"","expires_in":3600}}`, n)
		case "/api/v1/auth/me":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"balance":10}}`))
		case "/api/v1/groups/available":
			if r.Header.Get("Authorization") == "Bearer token-1" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"message":"Session network fingerprint changed, please login again"}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[{"id":1,"name":"default","platform":"openai","rate_multiplier":1}]}`))
		case "/api/v1/groups/rates":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{}}`))
		case "/api/v1/announcements":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	ch := &storage.Channel{
		Name:           "fingerprint-relogin",
		Type:           storage.ChannelTypeSub2API,
		SiteURL:        apiSrv.URL,
		Username:       "user@example.com",
		PasswordCipher: mustEncrypt(t, cipher, "password"),
		CredentialMode: storage.CredentialModePassword,
		MonitorEnabled: true,
	}
	if err := channels.Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}

	channelSvc := channel.NewService(channels, authSessions, captchas, rates, monitorLogs, cipher)
	dispatcher := notify.NewDispatcher(notifies, cipher, slog.New(slog.NewTextHandler(io.Discard, nil)), notify.Policy{SendMaxAttempts: 1})
	svc := NewService(channels, announcements, rates, monitorLogs, channelSvc, dispatcher, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err := svc.RefreshRates(context.Background(), ch); err != nil {
		t.Fatalf("RefreshRates should recover from fingerprint rejection: %v", err)
	}
	if got := logins.Load(); got != 2 {
		t.Fatalf("login calls = %d, want one initial login and one automatic relogin", got)
	}
	storedRates, err := rates.ListByChannel(ch.ID)
	if err != nil {
		t.Fatalf("list rates: %v", err)
	}
	if len(storedRates) != 1 || storedRates[0].ModelName != "default" {
		t.Fatalf("stored rates = %#v", storedRates)
	}
	logs, err := monitorLogs.List(ch.ID, 20)
	if err != nil {
		t.Fatalf("list monitor logs: %v", err)
	}
	for _, entry := range logs {
		if entry.Job == storage.MonitorJobRates && !entry.Success {
			t.Fatalf("recovered attempt should not be recorded as a final failure: %#v", entry)
		}
	}
}

func TestScanAllSkipsChannelsWhenBudgetExhausted(t *testing.T) {
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	authSessions := storage.NewAuthSessions(db)
	captchas := storage.NewCaptchas(db)
	announcements := storage.NewUpstreamAnnouncements(db)
	rates := storage.NewRates(db)
	monitorLogs := storage.NewMonitorLogs(db)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	var upstreamHits atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		upstreamHits.Add(1)
		_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{}}`))
	}))
	defer apiSrv.Close()

	ch := &storage.Channel{
		Name:           "budget-skip",
		Type:           storage.ChannelTypeSub2API,
		SiteURL:        apiSrv.URL,
		PasswordCipher: mustEncrypt(t, cipher, `{"access_token":"valid-token"}`),
		CredentialMode: storage.CredentialModeToken,
		MonitorEnabled: true,
	}
	if err := channels.Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}

	channelSvc := channel.NewService(channels, authSessions, captchas, rates, monitorLogs, cipher)
	dispatcher := notify.NewDispatcher(notifies, cipher, slog.New(slog.NewTextHandler(io.Discard, nil)), notify.Policy{SendMaxAttempts: 1})
	svc := NewService(channels, announcements, rates, monitorLogs, channelSvc, dispatcher, slog.New(slog.NewTextHandler(io.Discard, nil)))

	// 预算已耗尽的父 ctx：未开始扫描的渠道不应留下任何失败痕迹（日志 / last_error / 通知）。
	// 串行与并行两种模式都必须满足"预算耗尽不投放新渠道"。
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc.ScanAllBalances(ctx, 1)
	svc.ScanAllRates(ctx, 1)
	svc.ScanAllBalances(ctx, 4)
	svc.ScanAllRates(ctx, 4)

	logs, err := monitorLogs.List(ch.ID, 10)
	if err != nil {
		t.Fatalf("list monitor logs: %v", err)
	}
	if len(logs) != 0 {
		t.Fatalf("skipped channel should not record failures, got %#v", logs)
	}
	stored, err := channels.FindByID(ch.ID)
	if err != nil {
		t.Fatalf("find channel: %v", err)
	}
	if stored.LastError != "" {
		t.Fatalf("skipped channel should not record last error, got %q", stored.LastError)
	}
	noteLogs, err := notifies.ListLogs(10)
	if err != nil {
		t.Fatalf("list notification logs: %v", err)
	}
	if len(noteLogs) != 0 {
		t.Fatalf("skipped channel should not dispatch notifications, got %#v", noteLogs)
	}
	if n := upstreamHits.Load(); n != 0 {
		t.Fatalf("skipped channel should not contact upstream, hits=%d", n)
	}
}

func TestRefreshRatesSyncAnnouncementsAndNotify(t *testing.T) {
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	authSessions := storage.NewAuthSessions(db)
	captchas := storage.NewCaptchas(db)
	announcements := storage.NewUpstreamAnnouncements(db)
	rates := storage.NewRates(db)
	monitorLogs := storage.NewMonitorLogs(db)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	var webhookHits atomic.Int32
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		var body struct {
			Event string `json:"event"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode webhook: %v", err)
		}
		if body.Event != string(storage.EventAnnouncement) {
			t.Fatalf("webhook event = %q, want announcement", body.Event)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer webhookSrv.Close()

	if err := notifies.CreateChannel(&storage.NotificationChannel{
		Name:         "webhook",
		Type:         storage.NotifyWebhook,
		ConfigCipher: mustEncrypt(t, cipher, `{"url":"`+webhookSrv.URL+`"}`),
	}); err != nil {
		t.Fatalf("create notify channel: %v", err)
	}

	var statusCalls atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/status":
			call := statusCalls.Add(1)
			id := 1
			title := "公告一"
			content := "首次公告"
			if call >= 2 {
				id = 2
				title = "公告二"
				content = "新增公告"
			}
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota_per_unit":500000,"announcements":[{"id":` +
				jsonNumber(id) + `,"title":"` + title + `","content":"` + content + `","type":"warning","publishDate":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z"}]}}`))
		case "/api/user/self":
			if got := r.Header.Get("Cookie"); got != "session=1" {
				t.Fatalf("cookie = %q", got)
			}
			if got := r.Header.Get("New-Api-User"); got != "7" {
				t.Fatalf("New-Api-User = %q", got)
			}
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota":1000000,"used_quota":500000}}`))
		case "/api/user/self/groups":
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"default":{"ratio":1,"desc":"default"}}}`))
		case "/api/notice":
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":""}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	ch := &storage.Channel{
		Name:           "demo",
		Type:           storage.ChannelTypeNewAPI,
		SiteURL:        apiSrv.URL,
		Username:       "u",
		PasswordCipher: mustEncrypt(t, cipher, `{"cookie":"session=1","user_id":"7"}`),
		CredentialMode: storage.CredentialModeToken,
		MonitorEnabled: true,
	}
	if err := channels.Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}

	channelSvc := channel.NewService(channels, authSessions, captchas, rates, monitorLogs, cipher)
	dispatcher := notify.NewDispatcher(notifies, cipher, slog.New(slog.NewTextHandler(io.Discard, nil)), notify.Policy{
		SendMaxAttempts: 1,
	})
	svc := NewService(channels, announcements, rates, monitorLogs, channelSvc, dispatcher, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err := svc.RefreshRates(context.Background(), ch); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if got := webhookHits.Load(); got != 0 {
		t.Fatalf("first refresh webhook hits = %d, want 0", got)
	}

	if err := svc.RefreshRates(context.Background(), ch); err != nil {
		t.Fatalf("second refresh: %v", err)
	}
	if got := webhookHits.Load(); got != 1 {
		t.Fatalf("second refresh webhook hits = %d, want 1", got)
	}

	logs, err := notifies.ListLogs(10)
	if err != nil {
		t.Fatalf("list logs: %v", err)
	}
	if len(logs) != 1 || logs[0].Event != storage.EventAnnouncement || !logs[0].Success {
		t.Fatalf("logs = %#v", logs)
	}
}

func TestRefreshRatesSkipsAnnouncementsWhenIgnored(t *testing.T) {
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	authSessions := storage.NewAuthSessions(db)
	captchas := storage.NewCaptchas(db)
	announcements := storage.NewUpstreamAnnouncements(db)
	rates := storage.NewRates(db)
	monitorLogs := storage.NewMonitorLogs(db)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	var webhookHits atomic.Int32
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer webhookSrv.Close()

	if err := notifies.CreateChannel(&storage.NotificationChannel{
		Name:         "webhook",
		Type:         storage.NotifyWebhook,
		ConfigCipher: mustEncrypt(t, cipher, `{"url":"`+webhookSrv.URL+`"}`),
	}); err != nil {
		t.Fatalf("create notify channel: %v", err)
	}

	var statusCalls atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/status":
			statusCalls.Add(1)
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota_per_unit":500000,"announcements":[{"id":1,"title":"公告一","content":"首次公告","type":"warning","publishDate":"2026-01-02T03:04:05Z","updated_at":"2026-01-02T03:04:05Z"}]}}`))
		case "/api/user/self":
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"quota":1000000,"used_quota":500000}}`))
		case "/api/user/self/groups":
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":{"default":{"ratio":1,"desc":"default"}}}`))
		case "/api/notice":
			_, _ = w.Write([]byte(`{"success":true,"message":"","data":""}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	ch := &storage.Channel{
		Name:                "demo",
		Type:                storage.ChannelTypeNewAPI,
		SiteURL:             apiSrv.URL,
		Username:            "u",
		PasswordCipher:      mustEncrypt(t, cipher, `{"cookie":"session=1","user_id":"7"}`),
		CredentialMode:      storage.CredentialModeToken,
		MonitorEnabled:      true,
		IgnoreAnnouncements: true,
	}
	if err := channels.Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}

	channelSvc := channel.NewService(channels, authSessions, captchas, rates, monitorLogs, cipher)
	dispatcher := notify.NewDispatcher(notifies, cipher, slog.New(slog.NewTextHandler(io.Discard, nil)), notify.Policy{SendMaxAttempts: 1})
	svc := NewService(channels, announcements, rates, monitorLogs, channelSvc, dispatcher, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err := svc.RefreshRates(context.Background(), ch); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	list, total, err := announcements.ListPage(1, 10)
	if err != nil {
		t.Fatalf("list announcements: %v", err)
	}
	if total != 0 || len(list) != 0 {
		t.Fatalf("announcements should be skipped: total=%d list=%#v", total, list)
	}
	if got := statusCalls.Load(); got != 0 {
		t.Fatalf("status calls = %d, want 0", got)
	}
	logs, err := notifies.ListLogs(10)
	if err != nil {
		t.Fatalf("list logs: %v", err)
	}
	if len(logs) != 0 {
		t.Fatalf("notification logs = %#v", logs)
	}
}

func TestRefreshRatesEmitsRateAddedAndRemoved(t *testing.T) {
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	authSessions := storage.NewAuthSessions(db)
	captchas := storage.NewCaptchas(db)
	announcements := storage.NewUpstreamAnnouncements(db)
	rates := storage.NewRates(db)
	monitorLogs := storage.NewMonitorLogs(db)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	var webhookHits atomic.Int32
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer webhookSrv.Close()

	if err := notifies.CreateChannel(&storage.NotificationChannel{
		Name:         "webhook",
		Type:         storage.NotifyWebhook,
		ConfigCipher: mustEncrypt(t, cipher, `{"url":"`+webhookSrv.URL+`"}`),
	}); err != nil {
		t.Fatalf("create notify channel: %v", err)
	}

	var call atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"balance":50}}`))
		case "/api/v1/usage/dashboard/stats":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"today_actual_cost":1,"total_actual_cost":2}}`))
		case "/api/v1/groups/available":
			n := call.Add(1)
			if n == 1 {
				_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[
					{"id":1,"name":"alpha","description":"a","rate_multiplier":1.0},
					{"id":2,"name":"beta","description":"b","rate_multiplier":2.0}
				]}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[
				{"id":2,"name":"beta","description":"b","rate_multiplier":2.0},
				{"id":3,"name":"gamma","description":"c","rate_multiplier":3.0}
			]}`))
		case "/api/v1/groups/rates":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{}}`))
		case "/api/v1/announcements":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	ch := &storage.Channel{
		Name:                "sub",
		Type:                storage.ChannelTypeSub2API,
		SiteURL:             apiSrv.URL,
		Username:            "u",
		PasswordCipher:      mustEncrypt(t, cipher, `{"access_token":"token"}`),
		CredentialMode:      storage.CredentialModeToken,
		MonitorEnabled:      true,
		SubscriptionEnabled: true,
	}
	if err := channels.Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}

	channelSvc := channel.NewService(channels, authSessions, captchas, rates, monitorLogs, cipher)
	dispatcher := notify.NewDispatcher(notifies, cipher, slog.New(slog.NewTextHandler(io.Discard, nil)), notify.Policy{
		BatchRateChanges: true,
		SendMaxAttempts:  1,
	})
	svc := NewService(channels, announcements, rates, monitorLogs, channelSvc, dispatcher, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err := svc.RefreshRates(context.Background(), ch); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	logs, err := notifies.ListLogs(10)
	if err != nil {
		t.Fatalf("list logs: %v", err)
	}
	if len(logs) != 0 {
		t.Fatalf("first refresh logs = %#v", logs)
	}
	snapshots, err := rates.ListByChannel(ch.ID)
	if err != nil {
		t.Fatalf("list snapshots: %v", err)
	}
	remoteGroupIDs := map[string]int64{}
	for _, snapshot := range snapshots {
		if snapshot.RemoteGroupID != nil {
			remoteGroupIDs[snapshot.ModelName] = *snapshot.RemoteGroupID
		}
	}
	if remoteGroupIDs["alpha"] != 1 || remoteGroupIDs["beta"] != 2 {
		t.Fatalf("remote group ids = %#v", remoteGroupIDs)
	}

	if err := svc.RefreshRates(context.Background(), ch); err != nil {
		t.Fatalf("second refresh: %v", err)
	}
	logs, err = notifies.ListLogs(20)
	if err != nil {
		t.Fatalf("list logs: %v", err)
	}
	var structureChanged int
	for _, log := range logs {
		if log.Event == storage.EventRateStructureChanged {
			structureChanged++
			if !strings.Contains(log.Subject, "[分组变动通知]") ||
				!strings.Contains(log.Subject, "新增 1 / 删除 1") ||
				!strings.Contains(log.Body, "gamma") ||
				!strings.Contains(log.Body, "alpha") {
				t.Fatalf("unexpected structure change log = %#v", log)
			}
		}
	}
	if structureChanged != 1 {
		t.Fatalf("structureChanged=%d logs=%#v", structureChanged, logs)
	}
	if got := webhookHits.Load(); got != 1 {
		t.Fatalf("webhook hits = %d, want 1", got)
	}

	list, err := rates.ListByChannel(ch.ID)
	if err != nil {
		t.Fatalf("list rates: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("rate snapshots len = %d, want 2", len(list))
	}
	got := map[string]bool{}
	for _, item := range list {
		got[item.ModelName] = true
	}
	if !got["beta"] || !got["gamma"] || got["alpha"] {
		t.Fatalf("rate snapshots = %#v", got)
	}
}

func TestRefreshRatesAfterChannelReuseDoesNotEmitOldStructureChange(t *testing.T) {
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	authSessions := storage.NewAuthSessions(db)
	captchas := storage.NewCaptchas(db)
	announcements := storage.NewUpstreamAnnouncements(db)
	rates := storage.NewRates(db)
	monitorLogs := storage.NewMonitorLogs(db)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	var webhookHits atomic.Int32
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer webhookSrv.Close()

	if err := notifies.CreateChannel(&storage.NotificationChannel{
		Name:         "webhook",
		Type:         storage.NotifyWebhook,
		ConfigCipher: mustEncrypt(t, cipher, `{"url":"`+webhookSrv.URL+`"}`),
	}); err != nil {
		t.Fatalf("create notify channel: %v", err)
	}

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"balance":50}}`))
		case "/api/v1/groups/available":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[
				{"id":1,"name":"new","description":"n","rate_multiplier":1.0}
			]}`))
		case "/api/v1/groups/rates":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{}}`))
		case "/api/v1/announcements":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	old := &storage.Channel{
		ID:             1,
		Name:           "old",
		Type:           storage.ChannelTypeSub2API,
		SiteURL:        apiSrv.URL,
		Username:       "u",
		PasswordCipher: mustEncrypt(t, cipher, `{"access_token":"token"}`),
		CredentialMode: storage.CredentialModeToken,
		MonitorEnabled: true,
	}
	if err := channels.Create(old); err != nil {
		t.Fatalf("create old channel: %v", err)
	}
	if _, err := rates.Upsert(&storage.RateSnapshot{
		ChannelID:  old.ID,
		ModelName:  "old",
		Ratio:      1,
		LastSeenAt: time.Now(),
	}, nil); err != nil {
		t.Fatalf("upsert old snapshot: %v", err)
	}
	if err := channels.Delete(old.ID); err != nil {
		t.Fatalf("delete old channel: %v", err)
	}

	ch := &storage.Channel{
		ID:             old.ID,
		Name:           "new",
		Type:           storage.ChannelTypeSub2API,
		SiteURL:        apiSrv.URL,
		Username:       "u",
		PasswordCipher: mustEncrypt(t, cipher, `{"access_token":"token"}`),
		CredentialMode: storage.CredentialModeToken,
		MonitorEnabled: true,
	}
	if err := channels.Create(ch); err != nil {
		t.Fatalf("create new channel: %v", err)
	}

	channelSvc := channel.NewService(channels, authSessions, captchas, rates, monitorLogs, cipher)
	dispatcher := notify.NewDispatcher(notifies, cipher, slog.New(slog.NewTextHandler(io.Discard, nil)), notify.Policy{
		BatchRateChanges: true,
		SendMaxAttempts:  1,
	})
	svc := NewService(channels, announcements, rates, monitorLogs, channelSvc, dispatcher, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err := svc.RefreshRates(context.Background(), ch); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	logs, err := notifies.ListLogs(10)
	if err != nil {
		t.Fatalf("list logs: %v", err)
	}
	for _, log := range logs {
		if log.Event == storage.EventRateStructureChanged {
			t.Fatalf("unexpected structure change log: %#v", log)
		}
	}
	if got := webhookHits.Load(); got != 0 {
		t.Fatalf("webhook hits = %d, want 0", got)
	}
}

func TestRateEventSubscriptionFiltersGroups(t *testing.T) {
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	authSessions := storage.NewAuthSessions(db)
	captchas := storage.NewCaptchas(db)
	announcements := storage.NewUpstreamAnnouncements(db)
	rates := storage.NewRates(db)
	monitorLogs := storage.NewMonitorLogs(db)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	var webhookHits atomic.Int32
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer webhookSrv.Close()

	if err := notifies.CreateChannel(&storage.NotificationChannel{
		Name:          "webhook",
		Type:          storage.NotifyWebhook,
		ConfigCipher:  mustEncrypt(t, cipher, `{"url":"`+webhookSrv.URL+`"}`),
		Subscriptions: `[{"channel_id":1,"mode":"groups","groups":["beta"]}]`,
	}); err != nil {
		t.Fatalf("create notify channel: %v", err)
	}

	var call atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"balance":50}}`))
		case "/api/v1/usage/dashboard/stats":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"today_actual_cost":1,"total_actual_cost":2}}`))
		case "/api/v1/groups/available":
			n := call.Add(1)
			if n == 1 {
				_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[
					{"id":1,"name":"alpha","description":"a","rate_multiplier":1.0}
				]}`))
				return
			}
			if n == 2 {
				_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[
					{"id":1,"name":"alpha","description":"a","rate_multiplier":1.0},
					{"id":2,"name":"beta","description":"b","rate_multiplier":2.0},
					{"id":3,"name":"gamma","description":"c","rate_multiplier":3.0}
				]}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[
				{"id":1,"name":"alpha","description":"a","rate_multiplier":1.0},
				{"id":3,"name":"gamma","description":"c","rate_multiplier":3.0}
			]}`))
		case "/api/v1/groups/rates":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{}}`))
		case "/api/v1/announcements":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	ch := &storage.Channel{
		Name:                "sub",
		Type:                storage.ChannelTypeSub2API,
		SiteURL:             apiSrv.URL,
		Username:            "u",
		PasswordCipher:      mustEncrypt(t, cipher, `{"access_token":"token"}`),
		CredentialMode:      storage.CredentialModeToken,
		MonitorEnabled:      true,
		SubscriptionEnabled: true,
	}
	if err := channels.Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}

	channelSvc := channel.NewService(channels, authSessions, captchas, rates, monitorLogs, cipher)
	dispatcher := notify.NewDispatcher(notifies, cipher, slog.New(slog.NewTextHandler(io.Discard, nil)), notify.Policy{
		BatchRateChanges: true,
		SendMaxAttempts:  1,
	})
	svc := NewService(channels, announcements, rates, monitorLogs, channelSvc, dispatcher, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if err := svc.RefreshRates(context.Background(), ch); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if err := svc.RefreshRates(context.Background(), ch); err != nil {
		t.Fatalf("second refresh: %v", err)
	}
	if err := svc.RefreshRates(context.Background(), ch); err != nil {
		t.Fatalf("third refresh: %v", err)
	}
	logs, err := notifies.ListLogs(20)
	if err != nil {
		t.Fatalf("list logs: %v", err)
	}
	var foundAddedBeta, foundRemovedBeta bool
	for _, log := range logs {
		if log.Event != storage.EventRateStructureChanged {
			continue
		}
		if strings.Contains(log.Subject, "新增 1 / 删除 0") &&
			strings.Contains(log.Body, "beta") {
			foundAddedBeta = true
		}
		if strings.Contains(log.Subject, "新增 0 / 删除 1") &&
			strings.Contains(log.Body, "beta") {
			foundRemovedBeta = true
		}
	}
	if !foundAddedBeta || !foundRemovedBeta {
		t.Fatalf("logs = %#v", logs)
	}
	if got := webhookHits.Load(); got != 2 {
		t.Fatalf("webhook hits = %d, want 2", got)
	}
}

func TestSubscriptionUsageAlertsAndCooldown(t *testing.T) {
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	authSessions := storage.NewAuthSessions(db)
	captchas := storage.NewCaptchas(db)
	announcements := storage.NewUpstreamAnnouncements(db)
	rates := storage.NewRates(db)
	monitorLogs := storage.NewMonitorLogs(db)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	var webhookHits atomic.Int32
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		webhookHits.Add(1)
		var body struct {
			Event string `json:"event"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode webhook: %v", err)
		}
		if body.Event != string(storage.EventSubscriptionDailyLow) &&
			body.Event != string(storage.EventSubscriptionMonthlyLow) &&
			body.Event != string(storage.EventSubscriptionExpiring) {
			t.Fatalf("unexpected event = %q", body.Event)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer webhookSrv.Close()

	if err := notifies.CreateChannel(&storage.NotificationChannel{
		Name:         "webhook",
		Type:         storage.NotifyWebhook,
		ConfigCipher: mustEncrypt(t, cipher, `{"url":"`+webhookSrv.URL+`"}`),
	}); err != nil {
		t.Fatalf("create notify channel: %v", err)
	}

	expiresAt := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"balance":50}}`))
		case "/api/v1/usage/dashboard/stats":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"today_actual_cost":1,"total_actual_cost":2}}`))
		case "/api/v1/subscriptions/progress":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":[{"subscription":{"id":9,"group_id":3,"status":"active","starts_at":"2026-01-01T00:00:00Z","expires_at":"` + expiresAt + `","group":{"id":3,"name":"pro"}},"progress":{"id":9,"group_name":"pro","expires_at":"` + expiresAt + `","expires_in_days":0,"daily":{"limit_usd":10,"used_usd":9,"remaining_usd":1,"percentage":90,"window_start":"2026-01-01T00:00:00Z","resets_at":"2026-01-02T00:00:00Z","resets_in_seconds":3600},"weekly":{"limit_usd":0,"used_usd":0,"remaining_usd":0,"percentage":0},"monthly":{"limit_usd":100,"used_usd":96,"remaining_usd":4,"percentage":96,"window_start":"2026-01-01T00:00:00Z","resets_at":"2026-02-01T00:00:00Z","resets_in_seconds":3600}}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	ch := &storage.Channel{
		Name:                "sub",
		Type:                storage.ChannelTypeSub2API,
		SiteURL:             apiSrv.URL,
		Username:            "u",
		PasswordCipher:      mustEncrypt(t, cipher, `{"access_token":"token"}`),
		CredentialMode:      storage.CredentialModeToken,
		MonitorEnabled:      true,
		SubscriptionEnabled: true,
	}
	if err := channels.Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}

	channelSvc := channel.NewService(channels, authSessions, captchas, rates, monitorLogs, cipher)
	dispatcher := notify.NewDispatcher(notifies, cipher, slog.New(slog.NewTextHandler(io.Discard, nil)), notify.Policy{
		SubscriptionDailyRemainingThresholdPct:   15,
		SubscriptionWeeklyRemainingThresholdPct:  15,
		SubscriptionMonthlyRemainingThresholdPct: 5,
		SubscriptionExpiryThreshold:              3 * time.Hour,
		SubscriptionAlertCooldown:                time.Hour,
		SendMaxAttempts:                          1,
	})
	svc := NewService(channels, announcements, rates, monitorLogs, channelSvc, dispatcher, slog.New(slog.NewTextHandler(io.Discard, nil)))

	svc.ScanAllBalances(context.Background(), 1)
	if got := webhookHits.Load(); got != 3 {
		t.Fatalf("webhook hits = %d, want 3", got)
	}
	svc.ScanAllBalances(context.Background(), 1)
	if got := webhookHits.Load(); got != 3 {
		t.Fatalf("webhook hits after cooldown = %d, want 3", got)
	}

	logs, err := notifies.ListLogs(10)
	if err != nil {
		t.Fatalf("list logs: %v", err)
	}
	seen := map[storage.NotificationEvent]bool{}
	for _, log := range logs {
		seen[log.Event] = true
	}
	if !seen[storage.EventSubscriptionDailyLow] || seen[storage.EventSubscriptionWeeklyLow] || !seen[storage.EventSubscriptionMonthlyLow] || !seen[storage.EventSubscriptionExpiring] {
		t.Fatalf("events = %#v", seen)
	}

	// 采集顺带写入订阅用量缓存，首页瓦片靠它展示
	stored, err := channels.FindByID(ch.ID)
	if err != nil {
		t.Fatalf("find channel: %v", err)
	}
	if stored.LastSubscriptionUsage == "" || stored.LastSubscriptionUsageAt == nil {
		t.Fatalf("subscription usage cache not written: %q / %v", stored.LastSubscriptionUsage, stored.LastSubscriptionUsageAt)
	}
	var cached connector.SubscriptionUsageInfo
	if err := json.Unmarshal([]byte(stored.LastSubscriptionUsage), &cached); err != nil {
		t.Fatalf("decode cached usage: %v", err)
	}
	if len(cached.Items) != 1 || cached.Items[0].Daily == nil || cached.Items[0].Daily.LimitUSD != 10 {
		t.Fatalf("cached usage = %#v", cached)
	}
}

// TestScanChannelsSerialWhenWorkersLTEOne workers <= 1 必须保持严格串行：
// 顺序与列表一致、同一时刻只有一个渠道在扫、每个渠道有单渠道超时。
func TestScanChannelsSerialWhenWorkersLTEOne(t *testing.T) {
	svc := &Service{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	list := make([]storage.Channel, 6)
	for i := range list {
		list[i] = storage.Channel{ID: uint(i + 1), Name: fmt.Sprintf("c%d", i+1)}
	}

	for _, workers := range []int{1, 0, -3} {
		var inFlight atomic.Int32
		order := make([]uint, 0, len(list)) // 串行路径由单 goroutine 追加，无需加锁
		svc.scanChannels(context.Background(), list, workers, "预算耗尽", storage.MonitorJobBalance, func(ctx context.Context, c *storage.Channel) error {
			if cur := inFlight.Add(1); cur != 1 {
				t.Errorf("workers=%d in-flight = %d, want 1（必须严格串行）", workers, cur)
			}
			defer inFlight.Add(-1)
			if _, ok := ctx.Deadline(); !ok {
				t.Errorf("workers=%d 缺少单渠道超时 deadline", workers)
			}
			order = append(order, c.ID)
			return nil
		})
		if len(order) != len(list) {
			t.Fatalf("workers=%d scanned = %d, want %d", workers, len(order), len(list))
		}
		for i, id := range order {
			if id != uint(i+1) {
				t.Fatalf("workers=%d order = %v, want列表顺序", workers, order)
			}
		}
	}
}

// TestScanChannelsParallelKeepsFailureBookkeeping workers > 1 时真实并行，
// 且 failureStreak 账本不被并发破坏：每个渠道连续两次 Cloudflare 失败后，
// 第一次抑制、第二次放行，账本里每个渠道的连击数恰为 2，无串扰。
func TestScanChannelsParallelKeepsFailureBookkeeping(t *testing.T) {
	svc := &Service{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	const n = 8
	list := make([]storage.Channel, n)
	for i := range list {
		list[i] = storage.Channel{ID: uint(i + 1), Name: fmt.Sprintf("c%d", i+1)}
	}

	cfErr := errors.New("sub2api me: status 403: Just a moment...")
	var arrived atomic.Int32
	barrier := make(chan struct{})
	var inFlight, maxInFlight atomic.Int32
	type outcome struct{ first, second bool }
	var mu sync.Mutex
	outcomes := make(map[uint]outcome, n)

	svc.scanChannels(context.Background(), list, 4, "预算耗尽", storage.MonitorJobBalance, func(ctx context.Context, c *storage.Channel) error {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			old := maxInFlight.Load()
			if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
				break
			}
		}
		// 栅栏：前两个到场的渠道互相等待，确定性证明并行调度；若意外串行则超时报错。
		if arrived.Add(1) == 2 {
			close(barrier)
		}
		select {
		case <-barrier:
		case <-time.After(5 * time.Second):
			t.Error("扫描从未重叠，并行模式疑似退化为串行")
		}
		first := svc.shouldNotifyError(c.ID, "余额采集失败", cfErr)
		second := svc.shouldNotifyError(c.ID, "余额采集失败", cfErr)
		mu.Lock()
		outcomes[c.ID] = outcome{first: first, second: second}
		mu.Unlock()
		return nil
	})

	if got := maxInFlight.Load(); got < 2 {
		t.Fatalf("max in-flight = %d, want >= 2", got)
	}
	if len(outcomes) != n {
		t.Fatalf("outcomes = %d, want %d", len(outcomes), n)
	}
	for id, o := range outcomes {
		if o.first || !o.second {
			t.Fatalf("channel %d = %+v, want 第一次抑制、第二次放行", id, o)
		}
	}
	svc.failureMu.Lock()
	defer svc.failureMu.Unlock()
	if len(svc.failureStreak) != n {
		t.Fatalf("failureStreak len = %d, want %d", len(svc.failureStreak), n)
	}
	for key, streak := range svc.failureStreak {
		if streak != 2 {
			t.Fatalf("failureStreak[%+v] = %d, want 2（并发下账本串扰）", key, streak)
		}
	}
}

// TestScanAllBalancesParallelUpdatesAllChannels 并行模式全链路：3 个渠道并行扫余额，
// 每个渠道的余额 / 消费 / 监控日志都完整落库，互不串扰。
func TestScanAllBalancesParallelUpdatesAllChannels(t *testing.T) {
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	authSessions := storage.NewAuthSessions(db)
	captchas := storage.NewCaptchas(db)
	announcements := storage.NewUpstreamAnnouncements(db)
	rates := storage.NewRates(db)
	monitorLogs := storage.NewMonitorLogs(db)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/auth/me":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"balance":12.5}}`))
		case "/api/v1/usage/dashboard/stats":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"today_actual_cost":1.25,"total_actual_cost":3.5}}`))
		case "/api/v1/payment/checkout-info":
			_, _ = w.Write([]byte(`{"code":0,"message":"success","data":{"balance_recharge_multiplier":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	ids := make([]uint, 0, 3)
	for i := 1; i <= 3; i++ {
		ch := &storage.Channel{
			Name:           fmt.Sprintf("parallel-%d", i),
			Type:           storage.ChannelTypeSub2API,
			SiteURL:        apiSrv.URL,
			PasswordCipher: mustEncrypt(t, cipher, `{"access_token":"valid-token"}`),
			CredentialMode: storage.CredentialModeToken,
			MonitorEnabled: true,
		}
		if err := channels.Create(ch); err != nil {
			t.Fatalf("create channel: %v", err)
		}
		ids = append(ids, ch.ID)
	}

	channelSvc := channel.NewService(channels, authSessions, captchas, rates, monitorLogs, cipher)
	dispatcher := notify.NewDispatcher(notifies, cipher, slog.New(slog.NewTextHandler(io.Discard, nil)), notify.Policy{SendMaxAttempts: 1})
	svc := NewService(channels, announcements, rates, monitorLogs, channelSvc, dispatcher, slog.New(slog.NewTextHandler(io.Discard, nil)))

	svc.ScanAllBalances(context.Background(), 3)

	for _, id := range ids {
		stored, err := channels.FindByID(id)
		if err != nil {
			t.Fatalf("find channel %d: %v", id, err)
		}
		if stored.LastBalance == nil || *stored.LastBalance != 12.5 ||
			stored.TodayCost == nil || *stored.TodayCost != 1.25 ||
			stored.TotalCost == nil || *stored.TotalCost != 3.5 {
			t.Fatalf("channel %d stored = balance %v, today %v, total %v", id, stored.LastBalance, stored.TodayCost, stored.TotalCost)
		}
		if stored.LastError != "" {
			t.Fatalf("channel %d last error = %q, want empty", id, stored.LastError)
		}
		logs, err := monitorLogs.List(id, 10)
		if err != nil {
			t.Fatalf("list monitor logs %d: %v", id, err)
		}
		if len(logs) != 1 || !logs[0].Success || logs[0].Job != storage.MonitorJobBalance {
			t.Fatalf("channel %d monitor logs = %#v", id, logs)
		}
	}
}

// syncBuffer 并发安全的日志缓冲：并行扫描的多个 goroutine 会同时写日志。
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestParallelScanSkipsChannelWaitingOnBrowserLock 并行扫描中，浏览器渠道在被
// 占用的全局浏览器锁上排队直至单渠道 ctx 到期，必须按「跳过」处理：
// 不写 last_error、不发通知、不落失败监控日志、不计失败连击。
func TestParallelScanSkipsChannelWaitingOnBrowserLock(t *testing.T) {
	db := openTestDB(t)
	channels := storage.NewChannels(db)
	authSessions := storage.NewAuthSessions(db)
	captchas := storage.NewCaptchas(db)
	announcements := storage.NewUpstreamAnnouncements(db)
	rates := storage.NewRates(db)
	monitorLogs := storage.NewMonitorLogs(db)
	notifies := storage.NewNotifications(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	okBody := []byte(`{"code":0,"message":"success","data":{"balance":12.5,"today_actual_cost":1.25,"total_actual_cost":3.5,"balance_recharge_multiplier":1}}`)

	// 无 Cloudflare 拦截的快渠道：并行扫描下应正常完成，不受排队渠道影响。
	fastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(okBody)
	}))
	defer fastSrv.Close()

	// 排队渠道：鉴权 / 余额直连成功，仅消费接口被 Cloudflare 拦截，
	// 触发浏览器回退后在被占用的全局浏览器锁上排队直至 ctx 到期。
	waiterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/api/v1/usage/dashboard/stats") {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<html><title>Just a moment...</title></html>`))
			return
		}
		_, _ = w.Write(okBody)
	}))
	defer waiterSrv.Close()

	// 桥接脚本兜底：锁始终被占用，扫描侧的桥接不应被真正调用；
	// 只有测试末尾释放租约的 Close 会用到它。
	bridgePath := filepath.Join(t.TempDir(), "chrome-bridge.mjs")
	if err := os.WriteFile(bridgePath, []byte(`process.stdout.write(JSON.stringify({ ok: true, error: "" }));`), 0o600); err != nil {
		t.Fatalf("write browser bridge: %v", err)
	}
	t.Setenv("UPSTREAM_OPS_WINDOWS_CHROME_BRIDGE", bridgePath)

	fast := &storage.Channel{
		Name:           "fast-ok",
		Type:           storage.ChannelTypeSub2API,
		SiteURL:        fastSrv.URL,
		PasswordCipher: mustEncrypt(t, cipher, `{"access_token":"valid-token"}`),
		CredentialMode: storage.CredentialModeToken,
		MonitorEnabled: true,
	}
	waiter := &storage.Channel{
		Name:           "browser-waiter",
		Type:           storage.ChannelTypeSub2API,
		SiteURL:        waiterSrv.URL,
		PasswordCipher: mustEncrypt(t, cipher, `{"access_token":"valid-token"}`),
		CredentialMode: storage.CredentialModeToken,
		MonitorEnabled: true,
	}
	for _, ch := range []*storage.Channel{fast, waiter} {
		if err := channels.Create(ch); err != nil {
			t.Fatalf("create channel %s: %v", ch.Name, err)
		}
	}

	// 模拟另一并行渠道正占用浏览器：直接长期持有全局浏览器租约。
	heldSession, err := captcha.OpenWindowsChromeRequestSession(context.Background(), captcha.BootstrapRequest{
		SiteURL: waiterSrv.URL,
		Timeout: time.Second,
	})
	if err != nil {
		t.Fatalf("hold browser lease: %v", err)
	}
	defer func() { _ = heldSession.Close(context.Background()) }()

	logBuf := &syncBuffer{}
	channelSvc := channel.NewService(channels, authSessions, captchas, rates, monitorLogs, cipher)
	dispatcher := notify.NewDispatcher(notifies, cipher, slog.New(slog.NewTextHandler(io.Discard, nil)), notify.Policy{SendMaxAttempts: 1})
	svc := NewService(channels, announcements, rates, monitorLogs, channelSvc, dispatcher, slog.New(slog.NewTextHandler(logBuf, nil)))

	// 4 秒预算：足够覆盖 Cloudflare 直连重试（最坏约 1.5s）后进入浏览器回退，
	// 剩余预算全部耗在等锁上，到期必须按跳过处理而不是渠道故障。
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	svc.ScanAllBalances(ctx, 4)

	storedFast, err := channels.FindByID(fast.ID)
	if err != nil {
		t.Fatalf("find fast channel: %v", err)
	}
	if storedFast.LastBalance == nil || *storedFast.LastBalance != 12.5 ||
		storedFast.TodayCost == nil || *storedFast.TodayCost != 1.25 {
		t.Fatalf("fast channel should complete normally, balance=%v today=%v",
			storedFast.LastBalance, storedFast.TodayCost)
	}

	storedWaiter, err := channels.FindByID(waiter.ID)
	if err != nil {
		t.Fatalf("find waiter channel: %v", err)
	}
	if storedWaiter.LastError != "" {
		t.Fatalf("waiting channel should not record last error, got %q", storedWaiter.LastError)
	}
	logs, err := monitorLogs.List(waiter.ID, 10)
	if err != nil {
		t.Fatalf("list monitor logs: %v", err)
	}
	for _, entry := range logs {
		if !entry.Success {
			t.Fatalf("waiting channel should not record failure logs, got %#v", entry)
		}
	}
	noteLogs, err := notifies.ListLogs(10)
	if err != nil {
		t.Fatalf("list notification logs: %v", err)
	}
	if len(noteLogs) != 0 {
		t.Fatalf("waiting channel should not dispatch notifications, got %#v", noteLogs)
	}
	svc.failureMu.Lock()
	streaks := len(svc.failureStreak)
	svc.failureMu.Unlock()
	if streaks != 0 {
		t.Fatalf("waiting channel should not bump failure streak, got %d entries", streaks)
	}
	logText := logBuf.String()
	if !strings.Contains(logText, "等待浏览器空闲超时") {
		t.Fatalf("expected one skip warn in logs, got:\n%s", logText)
	}
	if strings.Contains(logText, "refresh balance failed") {
		t.Fatalf("waiting channel should not log scan failure, got:\n%s", logText)
	}
}

func mustEncrypt(t *testing.T, cipher *crypto.Cipher, plain string) string {
	t.Helper()
	out, err := cipher.Encrypt(plain)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	return out
}

func jsonNumber(v int) string {
	b, _ := json.Marshal(v)
	return string(b)
}
