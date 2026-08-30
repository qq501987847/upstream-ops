package captcha

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bejix/upstream-ops/backend/config"
	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/go-resty/resty/v2"
)

type BalanceResult struct {
	Balance float64 `json:"balance"`
	Unit    string  `json:"unit"`
}

type BalanceRefreshResult struct {
	Config *storage.CaptchaConfig
	Error  error
}

type balanceResp struct {
	ErrorID          int      `json:"errorId"`
	ErrorCode        string   `json:"errorCode"`
	ErrorDescription string   `json:"errorDescription"`
	Balance          *float64 `json:"balance"`
}

const (
	// balanceHTTPTimeout 单次 getBalance 的 HTTP 超时。
	balanceHTTPTimeout = 30 * time.Second
	// balanceRefreshWorkers 批量刷新余额的最大并发。各打码平台的余额接口相互独立，
	// 小并发即可把总耗时从"逐家 30s 累加"压到"最慢一家"，又不至于瞬间打满出口 / 代理。
	balanceRefreshWorkers = 4
)

// newBalanceClient 构造 getBalance 用的 HTTP 客户端；proxyURL 为空表示直连。
func newBalanceClient(proxyURL string) *resty.Client {
	client := resty.New().SetTimeout(balanceHTTPTimeout)
	if proxyURL != "" {
		client.SetProxy(proxyURL)
	}
	return client
}

func FetchBalance(ctx context.Context, cfg *storage.CaptchaConfig, apiKey string) (*BalanceResult, error) {
	return FetchBalanceWithProxy(ctx, cfg, apiKey, "")
}

func FetchBalanceWithProxy(ctx context.Context, cfg *storage.CaptchaConfig, apiKey string, proxyURL string) (*BalanceResult, error) {
	return fetchBalanceWithClient(ctx, cfg, apiKey, newBalanceClient(proxyURL))
}

// fetchBalanceWithClient 用给定 client 拉取余额；批量刷新场景由调用方复用同一 client，
// 避免每个配置各建一个 resty.Client。resty.Client 本身支持并发使用。
func fetchBalanceWithClient(ctx context.Context, cfg *storage.CaptchaConfig, apiKey string, client *resty.Client) (*BalanceResult, error) {
	if cfg == nil {
		return nil, errors.New("captcha config is nil")
	}
	// 自建 CloakBrowser 无远程余额；返回 local 单位供 UI 展示。
	if cfg.Type == storage.CaptchaCloakBrowser {
		return &BalanceResult{Balance: 0, Unit: "local"}, nil
	}
	if apiKey == "" {
		return nil, fmt.Errorf("%s: api key is empty", cfg.Type)
	}
	base, unit, err := balanceEndpoint(cfg)
	if err != nil {
		return nil, err
	}
	resp, err := client.R().
		SetContext(ctx).
		SetHeader("Content-Type", "application/json").
		SetBody(map[string]any{"clientKey": apiKey}).
		Post(strings.TrimRight(base, "/") + "/getBalance")
	if err != nil {
		return nil, fmt.Errorf("%s getBalance http: %w", cfg.Type, err)
	}
	var r balanceResp
	if err := json.Unmarshal(resp.Body(), &r); err != nil {
		return nil, fmt.Errorf("%s getBalance decode: %w", cfg.Type, err)
	}
	if r.ErrorID != 0 {
		msg := strings.TrimSpace(r.ErrorCode + " " + r.ErrorDescription)
		if msg == "" {
			msg = fmt.Sprintf("errorId=%d", r.ErrorID)
		}
		return nil, fmt.Errorf("%s getBalance: %s", cfg.Type, msg)
	}
	if r.Balance == nil {
		return nil, fmt.Errorf("%s getBalance: missing balance", cfg.Type)
	}
	return &BalanceResult{Balance: *r.Balance, Unit: unit}, nil
}

func RefreshBalance(ctx context.Context, repo *storage.Captchas, cipher *crypto.Cipher, cfg *storage.CaptchaConfig) (*storage.CaptchaConfig, error) {
	return RefreshBalanceWithProxy(ctx, repo, cipher, cfg, config.ProxyConfig{})
}

func RefreshBalanceWithProxy(ctx context.Context, repo *storage.Captchas, cipher *crypto.Cipher, cfg *storage.CaptchaConfig, proxyCfg config.ProxyConfig) (*storage.CaptchaConfig, error) {
	proxyURL := ""
	var proxyErr error
	if cfg.ProxyEnabled {
		proxyURL, proxyErr = proxyCfg.ActiveURL()
	}
	return refreshBalanceWithClient(ctx, repo, cipher, cfg, newBalanceClient(proxyURL), proxyErr)
}

// refreshBalanceWithClient 单个配置的刷新核心。client 由调用方传入以便批量场景复用；
// proxyErr 非 nil 表示该配置启用代理但全局代理配置无效，按采集失败落库后返回。
func refreshBalanceWithClient(ctx context.Context, repo *storage.Captchas, cipher *crypto.Cipher, cfg *storage.CaptchaConfig, client *resty.Client, proxyErr error) (*storage.CaptchaConfig, error) {
	apiKey, err := cipher.Decrypt(cfg.APIKeyCipher)
	if err != nil {
		return cfg, err
	}

	now := time.Now()
	if proxyErr != nil {
		_ = repo.UpdateBalance(cfg.ID, cfg.LastBalance, cfg.BalanceUnit, proxyErr.Error(), now)
		cfg.BalanceAt = &now
		cfg.BalanceError = proxyErr.Error()
		return cfg, proxyErr
	}
	res, err := fetchBalanceWithClient(ctx, cfg, apiKey, client)
	if err != nil {
		_ = repo.UpdateBalance(cfg.ID, cfg.LastBalance, cfg.BalanceUnit, err.Error(), now)
		cfg.BalanceAt = &now
		cfg.BalanceError = err.Error()
		return cfg, err
	}

	balance := res.Balance
	if err := repo.UpdateBalance(cfg.ID, &balance, res.Unit, "", now); err != nil {
		return cfg, err
	}
	cfg.LastBalance = &balance
	cfg.BalanceUnit = res.Unit
	cfg.BalanceAt = &now
	cfg.BalanceError = ""
	return cfg, nil
}

func RefreshAllBalances(ctx context.Context, repo *storage.Captchas, cipher *crypto.Cipher, log *slog.Logger) ([]BalanceRefreshResult, error) {
	return RefreshAllBalancesWithProxy(ctx, repo, cipher, log, config.ProxyConfig{})
}

func RefreshAllBalancesWithProxy(ctx context.Context, repo *storage.Captchas, cipher *crypto.Cipher, log *slog.Logger, proxyCfg config.ProxyConfig) ([]BalanceRefreshResult, error) {
	list, err := repo.List()
	if err != nil {
		return nil, err
	}
	results := make([]BalanceRefreshResult, len(list))
	if len(list) == 0 {
		return results, nil
	}

	// 代理是全局唯一 URL（每个配置只有开 / 关开关，没有各自的代理地址），
	// 因此最多两种 client：直连与走代理各一个，所有配置复用，不再逐配置新建。
	directClient := newBalanceClient("")
	proxyClient := directClient
	var proxyErr error
	for i := range list {
		if !list[i].ProxyEnabled {
			continue
		}
		proxyURL, err := proxyCfg.ActiveURL()
		if err != nil {
			proxyErr = err
		} else if proxyURL != "" {
			proxyClient = newBalanceClient(proxyURL)
		}
		break
	}

	// 各平台余额接口相互独立，用小并发并行刷新，避免逐家 30s 超时串行累加吃光调度预算。
	sem := make(chan struct{}, balanceRefreshWorkers)
	var wg sync.WaitGroup
	for i := range list {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			cfg := &list[i]
			client := directClient
			var perr error
			if cfg.ProxyEnabled {
				perr = proxyErr
				client = proxyClient
			}
			updated, err := refreshBalanceWithClient(ctx, repo, cipher, cfg, client, perr)
			if err != nil && log != nil {
				log.Warn("refresh captcha balance failed", "captcha", cfg.Name, "type", cfg.Type, "err", err)
			}
			// 每个 goroutine 只写自己的下标，results 无需加锁，顺序与 list 一致。
			results[i] = BalanceRefreshResult{Config: updated, Error: err}
		}(i)
	}
	wg.Wait()
	return results, nil
}

func balanceEndpoint(cfg *storage.CaptchaConfig) (string, string, error) {
	if cfg.Endpoint != "" {
		return cfg.Endpoint, balanceUnit(cfg.Type), nil
	}
	switch cfg.Type {
	case storage.CaptchaCapSolver:
		return "https://api.capsolver.com", "usd", nil
	case storage.CaptchaTwoCaptcha:
		return "https://api.2captcha.com", "usd", nil
	case storage.CaptchaAntiCaptcha:
		return "https://api.anti-captcha.com", "usd", nil
	case storage.CaptchaYesCaptcha:
		return "https://api.yescaptcha.com", "points", nil
	case storage.CaptchaCloakBrowser:
		return "", "local", nil
	default:
		return "", "", fmt.Errorf("unknown captcha provider: %s", cfg.Type)
	}
}

func balanceUnit(t storage.CaptchaProviderType) string {
	switch t {
	case storage.CaptchaYesCaptcha:
		return "points"
	case storage.CaptchaCloakBrowser:
		return "local"
	default:
		return "usd"
	}
}
