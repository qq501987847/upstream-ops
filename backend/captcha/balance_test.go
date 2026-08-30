package captcha

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/config"
	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/storage"
)

func TestFetchBalance(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"errorId":0,"balance":12.3456}`))
	}))
	t.Cleanup(srv.Close)

	res, err := FetchBalance(context.Background(), &storage.CaptchaConfig{
		Type:     storage.CaptchaTwoCaptcha,
		Endpoint: srv.URL,
	}, "key")
	if err != nil {
		t.Fatalf("fetch balance: %v", err)
	}
	if gotPath != "/getBalance" {
		t.Fatalf("path = %q, want /getBalance", gotPath)
	}
	if res.Balance != 12.3456 || res.Unit != "usd" {
		t.Fatalf("result = %#v", res)
	}
}

func TestFetchBalanceYesCaptchaUnit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errorId":0,"balance":1071810}`))
	}))
	t.Cleanup(srv.Close)

	res, err := FetchBalance(context.Background(), &storage.CaptchaConfig{
		Type:     storage.CaptchaYesCaptcha,
		Endpoint: srv.URL,
	}, "key")
	if err != nil {
		t.Fatalf("fetch balance: %v", err)
	}
	if res.Balance != 1071810 || res.Unit != "points" {
		t.Fatalf("result = %#v", res)
	}
}

func TestFetchBalanceReturnsProviderError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"errorId":1,"errorCode":"ERROR_KEY_DOES_NOT_EXIST","errorDescription":"bad key"}`))
	}))
	t.Cleanup(srv.Close)

	_, err := FetchBalance(context.Background(), &storage.CaptchaConfig{
		Type:     storage.CaptchaAntiCaptcha,
		Endpoint: srv.URL,
	}, "key")
	if err == nil {
		t.Fatal("expected error")
	}
}

// TestRefreshAllBalancesParallelKeepsResultsIntact 验证批量刷新并行执行且结果不串位：
// 每个配置的 API key 对应不同余额，任何并发串扰都会导致余额与配置错配。
func TestRefreshAllBalancesParallelKeepsResultsIntact(t *testing.T) {
	db, err := storage.Open(storage.DBConfig{
		Driver: storage.DBDriverSQLite,
		Path:   filepath.Join(t.TempDir(), "captcha-balance-test.db"),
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

	repo := storage.NewCaptchas(db)
	cipher, err := crypto.NewCipher("secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}

	var inFlight, maxInFlight atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			old := maxInFlight.Load()
			if cur <= old || maxInFlight.CompareAndSwap(old, cur) {
				break
			}
		}
		// 人为放慢响应，给并行请求留出重叠窗口。
		time.Sleep(80 * time.Millisecond)
		var body struct {
			ClientKey string `json:"clientKey"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		// key-N -> 余额 N：用于验证并发下配置与结果不串位。
		_, _ = fmt.Fprintf(w, `{"errorId":0,"balance":%s}`, body.ClientKey[len("key-"):])
	}))
	t.Cleanup(srv.Close)

	const n = 3
	for i := 1; i <= n; i++ {
		keyCipher, err := cipher.Encrypt(fmt.Sprintf("key-%d", i))
		if err != nil {
			t.Fatalf("encrypt: %v", err)
		}
		if err := repo.Create(&storage.CaptchaConfig{
			Name:         fmt.Sprintf("cfg-%d", i),
			Type:         storage.CaptchaTwoCaptcha,
			Endpoint:     srv.URL,
			APIKeyCipher: keyCipher,
		}); err != nil {
			t.Fatalf("create config: %v", err)
		}
	}

	results, err := RefreshAllBalancesWithProxy(context.Background(), repo, cipher,
		slog.New(slog.NewTextHandler(io.Discard, nil)), config.ProxyConfig{})
	if err != nil {
		t.Fatalf("refresh all: %v", err)
	}
	if len(results) != n {
		t.Fatalf("results len = %d, want %d", len(results), n)
	}
	for _, res := range results {
		if res.Error != nil {
			t.Fatalf("config %s error: %v", res.Config.Name, res.Error)
		}
		want := float64(res.Config.Name[len("cfg-"):][0] - '0')
		if res.Config.LastBalance == nil || *res.Config.LastBalance != want {
			t.Fatalf("config %s balance = %v, want %v", res.Config.Name, res.Config.LastBalance, want)
		}
		if res.Config.BalanceUnit != "usd" || res.Config.BalanceError != "" {
			t.Fatalf("config %s = unit %q err %q", res.Config.Name, res.Config.BalanceUnit, res.Config.BalanceError)
		}
	}
	stored, err := repo.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, cfg := range stored {
		want := float64(cfg.Name[len("cfg-"):][0] - '0')
		if cfg.LastBalance == nil || *cfg.LastBalance != want {
			t.Fatalf("stored %s balance = %v, want %v", cfg.Name, cfg.LastBalance, want)
		}
	}
	if got := maxInFlight.Load(); got < 2 {
		t.Fatalf("max in-flight = %d, want >= 2（余额刷新应并行进行）", got)
	}
}

func TestFetchBalanceCloakBrowserLocal(t *testing.T) {
	res, err := FetchBalance(context.Background(), &storage.CaptchaConfig{
		Type: storage.CaptchaCloakBrowser,
	}, "")
	if err != nil {
		t.Fatalf("fetch balance: %v", err)
	}
	if res.Unit != "local" {
		t.Fatalf("unit = %q, want local", res.Unit)
	}
}
