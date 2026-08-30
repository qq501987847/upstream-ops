package captcha

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/go-resty/resty/v2"
)

func init() {
	Register(storage.CaptchaTwoCaptcha, func(c Config) Provider { return newTwoCaptcha(c) })
}

// twoCaptcha 对接 https://2captcha.com 的新 JSON API（createTask / getTaskResult）。
//
// 流程：
//
//	POST /createTask     -> { errorId, taskId }
//	POST /getTaskResult  -> { status: "ready", solution: { token } } 或 status: "processing"
//
// 与 CapSolver 形状几乎一致，区别只在 task.type 取 "TurnstileTaskProxyless"。
type twoCaptcha struct {
	cfg  Config
	http *resty.Client
	base string
}

func newTwoCaptcha(c Config) *twoCaptcha {
	base := c.Endpoint
	if base == "" {
		base = "https://api.2captcha.com"
	}
	return &twoCaptcha{
		cfg:  c,
		http: resty.New().SetTimeout(30 * time.Second),
		base: base,
	}
}

func (p *twoCaptcha) SetProxy(proxyURL string) {
	if proxyURL != "" {
		p.http.SetProxy(proxyURL)
	}
}

// transientPollError 标记 getTaskResult 单次轮询的瞬时失败（网络抖动 / 网关 5xx / 响应非 JSON）。
// createTask 成功即已计费，四家同协议 Provider（2Captcha / CapSolver / AntiCaptcha / YesCaptcha）
// 均不应因单次轮询失败而丢弃任务：应继续轮询直到总超时，只有平台明确返回任务失败才提前放弃。
type transientPollError struct{ cause error }

func (e *transientPollError) Error() string { return e.cause.Error() }
func (e *transientPollError) Unwrap() error { return e.cause }

// transientPoll 把一次轮询错误标记为可重试的瞬时失败。
func transientPoll(err error) error { return &transientPollError{cause: err} }

// isTransientPoll 判断错误是否为可继续轮询的瞬时失败。
func isTransientPoll(err error) bool {
	var te *transientPollError
	return errors.As(err, &te)
}

type twoCaptchaCreateResp struct {
	ErrorID          int    `json:"errorId"`
	ErrorCode        string `json:"errorCode"`
	ErrorDescription string `json:"errorDescription"`
	TaskID           any    `json:"taskId"` // 文档同时见过 string / int，做兼容
}

type twoCaptchaResultResp struct {
	ErrorID          int    `json:"errorId"`
	ErrorCode        string `json:"errorCode"`
	ErrorDescription string `json:"errorDescription"`
	Status           string `json:"status"` // "ready" | "processing"
	Solution         struct {
		Token   string `json:"token"`
		Ticket  string `json:"ticket"`
		RandStr string `json:"randstr"`
	} `json:"solution"`
}

func (p *twoCaptcha) SolveTurnstile(ctx context.Context, siteKey, pageURL string) (string, error) {
	if p.cfg.APIKey == "" {
		return "", errors.New("2captcha: api key is empty")
	}
	if siteKey == "" {
		return "", errors.New("2captcha: siteKey is empty")
	}

	taskID, err := p.createTask(ctx, siteKey, pageURL)
	if err != nil {
		return "", err
	}

	deadline := time.Now().Add(120 * time.Second)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	var lastPollErr error
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
			if time.Now().After(deadline) {
				if lastPollErr != nil {
					return "", fmt.Errorf("2captcha: timed out waiting for solution, last poll error: %w", lastPollErr)
				}
				return "", errors.New("2captcha: timed out waiting for solution")
			}
			token, ready, err := p.fetchResult(ctx, taskID)
			if err != nil {
				// 任务已计费：瞬时失败不放弃任务，继续轮询到总超时；
				// 只有平台明确返回任务失败才立即退出。
				if isTransientPoll(err) {
					lastPollErr = err
					continue
				}
				return "", err
			}
			if ready {
				return token, nil
			}
		}
	}
}

func (p *twoCaptcha) SolveTencent(ctx context.Context, appID, pageURL string) (*TencentSolution, error) {
	if p.cfg.APIKey == "" {
		return nil, errors.New("2captcha: api key is empty")
	}
	if appID == "" {
		return nil, errors.New("2captcha: Tencent appId is empty")
	}
	taskID, err := p.createTencentTask(ctx, appID, pageURL)
	if err != nil {
		return nil, err
	}

	deadline := time.Now().Add(120 * time.Second)
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var lastPollErr error
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			if time.Now().After(deadline) {
				if lastPollErr != nil {
					return nil, fmt.Errorf("2captcha: timed out waiting for Tencent solution, last poll error: %w", lastPollErr)
				}
				return nil, errors.New("2captcha: timed out waiting for Tencent solution")
			}
			solution, ready, pollErr := p.fetchTencentResult(ctx, taskID)
			if pollErr != nil {
				if isTransientPoll(pollErr) {
					lastPollErr = pollErr
					continue
				}
				return nil, pollErr
			}
			if ready {
				return solution, nil
			}
		}
	}
}

func (p *twoCaptcha) createTencentTask(ctx context.Context, appID, pageURL string) (string, error) {
	body := map[string]any{
		"clientKey": p.cfg.APIKey,
		"task": map[string]any{
			"type":       "TencentTaskProxyless",
			"appId":      appID,
			"websiteURL": pageURL,
		},
	}
	resp, err := p.http.R().
		SetContext(ctx).
		SetHeader("Content-Type", "application/json").
		SetBody(body).
		Post(p.base + "/createTask")
	if err != nil {
		return "", fmt.Errorf("2captcha Tencent createTask http: %w", err)
	}
	if resp.IsError() {
		return "", fmt.Errorf("2captcha Tencent createTask: unexpected http status %s", resp.Status())
	}
	var r twoCaptchaCreateResp
	if err := json.Unmarshal(resp.Body(), &r); err != nil {
		return "", fmt.Errorf("2captcha Tencent createTask decode: %w", err)
	}
	if r.ErrorID != 0 || r.TaskID == nil {
		return "", fmt.Errorf("2captcha Tencent createTask: %s %s", r.ErrorCode, r.ErrorDescription)
	}
	switch v := r.TaskID.(type) {
	case string:
		if v == "" {
			return "", errors.New("2captcha Tencent createTask: empty taskId")
		}
		return v, nil
	case float64:
		return fmt.Sprintf("%.0f", v), nil
	default:
		return fmt.Sprint(v), nil
	}
}

func (p *twoCaptcha) fetchTencentResult(ctx context.Context, taskID string) (*TencentSolution, bool, error) {
	resp, err := p.http.R().
		SetContext(ctx).
		SetHeader("Content-Type", "application/json").
		SetBody(map[string]any{"clientKey": p.cfg.APIKey, "taskId": taskID}).
		Post(p.base + "/getTaskResult")
	if err != nil {
		return nil, false, transientPoll(fmt.Errorf("2captcha Tencent getTaskResult http: %w", err))
	}
	if resp.IsError() {
		return nil, false, transientPoll(fmt.Errorf("2captcha Tencent getTaskResult: unexpected http status %s", resp.Status()))
	}
	var r twoCaptchaResultResp
	if err := json.Unmarshal(resp.Body(), &r); err != nil {
		return nil, false, transientPoll(fmt.Errorf("2captcha Tencent getTaskResult decode: %w", err))
	}
	if r.ErrorID != 0 {
		return nil, false, fmt.Errorf("2captcha Tencent getTaskResult: %s %s", r.ErrorCode, r.ErrorDescription)
	}
	if r.Status != "ready" {
		return nil, false, nil
	}
	if strings.TrimSpace(r.Solution.Ticket) == "" || strings.TrimSpace(r.Solution.RandStr) == "" {
		return nil, false, errors.New("2captcha: ready but Tencent ticket/randstr is empty")
	}
	return &TencentSolution{Ticket: strings.TrimSpace(r.Solution.Ticket), RandStr: strings.TrimSpace(r.Solution.RandStr)}, true, nil
}

func (p *twoCaptcha) createTask(ctx context.Context, siteKey, pageURL string) (string, error) {
	body := map[string]any{
		"clientKey": p.cfg.APIKey,
		"task": map[string]any{
			"type":       "TurnstileTaskProxyless",
			"websiteURL": pageURL,
			"websiteKey": siteKey,
		},
	}
	resp, err := p.http.R().
		SetContext(ctx).
		SetHeader("Content-Type", "application/json").
		SetBody(body).
		Post(p.base + "/createTask")
	if err != nil {
		return "", fmt.Errorf("2captcha createTask http: %w", err)
	}
	// 网关 / CDN 返回非 2xx（常见 502 HTML 页）时直接报状态码，避免 JSON 解码错误误导排查。
	if resp.IsError() {
		return "", fmt.Errorf("2captcha createTask: unexpected http status %s", resp.Status())
	}
	var r twoCaptchaCreateResp
	if err := json.Unmarshal(resp.Body(), &r); err != nil {
		return "", fmt.Errorf("2captcha createTask decode: %w", err)
	}
	if r.ErrorID != 0 || r.TaskID == nil {
		return "", fmt.Errorf("2captcha createTask: %s %s", r.ErrorCode, r.ErrorDescription)
	}
	// taskId 兼容字符串 / 数字
	switch v := r.TaskID.(type) {
	case string:
		if v == "" {
			return "", errors.New("2captcha createTask: empty taskId")
		}
		return v, nil
	case float64:
		return fmt.Sprintf("%.0f", v), nil
	default:
		return fmt.Sprint(v), nil
	}
}

func (p *twoCaptcha) fetchResult(ctx context.Context, taskID string) (string, bool, error) {
	resp, err := p.http.R().
		SetContext(ctx).
		SetHeader("Content-Type", "application/json").
		SetBody(map[string]any{
			"clientKey": p.cfg.APIKey,
			"taskId":    taskID,
		}).
		Post(p.base + "/getTaskResult")
	if err != nil {
		return "", false, transientPoll(fmt.Errorf("2captcha getTaskResult http: %w", err))
	}
	// 非 2xx（常见网关 502 HTML 页）按瞬时失败处理并报清状态码，而不是让 JSON 解码错误误导排查。
	if resp.IsError() {
		return "", false, transientPoll(fmt.Errorf("2captcha getTaskResult: unexpected http status %s", resp.Status()))
	}
	var r twoCaptchaResultResp
	if err := json.Unmarshal(resp.Body(), &r); err != nil {
		return "", false, transientPoll(fmt.Errorf("2captcha getTaskResult decode: %w", err))
	}
	if r.ErrorID != 0 {
		return "", false, fmt.Errorf("2captcha getTaskResult: %s %s", r.ErrorCode, r.ErrorDescription)
	}
	if r.Status == "ready" {
		if r.Solution.Token == "" {
			return "", false, errors.New("2captcha: ready but empty token")
		}
		return r.Solution.Token, true, nil
	}
	return "", false, nil
}
