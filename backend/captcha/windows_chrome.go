package captcha

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// BootstrapWindowsChrome reads public provider settings through a real Windows
// Chrome session. It is a WSL-only fallback for Cloudflare-blocked HTTP clients.
func BootstrapWindowsChrome(ctx context.Context, req BootstrapRequest) (*BootstrapResult, error) {
	stdout, stderr, err := runWindowsChromeBridge(ctx, req, "settings", nil)
	var result BootstrapResult
	if decodeErr := json.Unmarshal(stdout, &result); decodeErr != nil {
		message := strings.TrimSpace(stderr)
		if message == "" && err != nil {
			message = err.Error()
		}
		if message == "" {
			message = decodeErr.Error()
		}
		if len(bytes.TrimSpace(stdout)) == 0 && err != nil {
			return nil, fmt.Errorf("Windows Chrome bridge: %s", message)
		}
		return nil, fmt.Errorf("Windows Chrome bridge decode: %s", message)
	}
	if err != nil || !result.OK {
		message := strings.TrimSpace(result.Error)
		if message == "" {
			message = strings.TrimSpace(stderr)
		}
		if message == "" && err != nil {
			message = err.Error()
		}
		return &result, fmt.Errorf("Windows Chrome bridge: %s", message)
	}
	return &result, nil
}

type WindowsChromeLoginInput struct {
	Email          string         `json:"email"`
	Password       string         `json:"password"`
	Extra          map[string]any `json:"extra,omitempty"`
	TurnstileToken string         `json:"turnstile_token,omitempty"`
}

type WindowsChromeLoginResult struct {
	OK           bool   `json:"ok"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Verified     bool   `json:"verified"`
	Cookies      string `json:"cookies"`
	UserAgent    string `json:"user_agent"`
	Error        string `json:"error"`
}

type WindowsChromeRequestInput struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    any               `json:"body,omitempty"`
}

type WindowsChromeRequestResult struct {
	OK         bool   `json:"ok"`
	StatusCode int    `json:"status_code"`
	Body       string `json:"body"`
	Error      string `json:"error"`
}

// RequestWindowsChrome executes an upstream HTTP request in the persistent
// provider page and returns the raw response to the connector.
func RequestWindowsChrome(
	ctx context.Context,
	req BootstrapRequest,
	input WindowsChromeRequestInput,
) (*WindowsChromeRequestResult, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("Windows Chrome request input: %w", err)
	}
	stdout, stderr, runErr := runWindowsChromeBridge(ctx, req, "request", body)
	var result WindowsChromeRequestResult
	if decodeErr := json.Unmarshal(stdout, &result); decodeErr != nil {
		message := strings.TrimSpace(stderr)
		if message == "" && runErr != nil {
			message = runErr.Error()
		}
		if message == "" {
			message = decodeErr.Error()
		}
		if len(bytes.TrimSpace(stdout)) == 0 && runErr != nil {
			return nil, fmt.Errorf("Windows Chrome request: %s", message)
		}
		return nil, fmt.Errorf("Windows Chrome request decode: %s", message)
	}
	if runErr != nil || !result.OK || result.StatusCode == 0 {
		message := strings.TrimSpace(result.Error)
		if message == "" {
			message = strings.TrimSpace(stderr)
		}
		if message == "" && runErr != nil {
			message = runErr.Error()
		}
		return &result, fmt.Errorf("Windows Chrome request: %s", message)
	}
	return &result, nil
}

// WindowsChromeRequestSession reuses one isolated Chrome across related
// Cloudflare fallback requests. Close releases the global browser lease.
type WindowsChromeRequestSession struct {
	req    BootstrapRequest
	mu     sync.Mutex
	closed bool
}

// OpenWindowsChromeRequestSession 取得全局浏览器租约并打开请求会话，租约由
// Close 释放。等待租约期间 ctx 到期返回 ErrBrowserBusy，此时未持有任何资源，
// 调用方无需（也不能）Close。
func OpenWindowsChromeRequestSession(ctx context.Context, req BootstrapRequest) (*WindowsChromeRequestSession, error) {
	if err := acquireBrowserLock(ctx); err != nil {
		return nil, err
	}
	return &WindowsChromeRequestSession{req: req}, nil
}

func (s *WindowsChromeRequestSession) Request(
	ctx context.Context,
	input WindowsChromeRequestInput,
) (*WindowsChromeRequestResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, errors.New("Windows Chrome request session is closed")
	}
	body, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("Windows Chrome request input: %w", err)
	}
	stdout, stderr, runErr := runWindowsChromeBridgeUnlocked(ctx, s.req, "request-session", body)
	return decodeWindowsChromeRequestResult(stdout, stderr, runErr)
}

func (s *WindowsChromeRequestSession) Close(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	// closed 已置位，重复 Close 不会二次释放；defer 保证即使桥接 close
	// 调用出错或 panic，全局浏览器锁也一定释放（channel 实现允许跨 goroutine
	// 释放），否则所有桥接调用方将永久阻塞。
	defer releaseBrowserLock()
	_, stderr, err := runWindowsChromeBridgeUnlocked(ctx, s.req, "close", nil)
	if err != nil {
		if message := strings.TrimSpace(stderr); message != "" {
			return fmt.Errorf("Windows Chrome session close: %s", message)
		}
		return fmt.Errorf("Windows Chrome session close: %w", err)
	}
	return nil
}

func decodeWindowsChromeRequestResult(
	stdout []byte,
	stderr string,
	runErr error,
) (*WindowsChromeRequestResult, error) {
	var result WindowsChromeRequestResult
	if decodeErr := json.Unmarshal(stdout, &result); decodeErr != nil {
		// 优先暴露桥接真实失败原因（例如 script not found），避免只看到
		// "unexpected end of JSON input"。
		message := strings.TrimSpace(stderr)
		if message == "" && runErr != nil {
			message = runErr.Error()
		}
		if message == "" {
			message = decodeErr.Error()
		}
		if len(bytes.TrimSpace(stdout)) == 0 && runErr != nil {
			return nil, fmt.Errorf("Windows Chrome request: %s", message)
		}
		return nil, fmt.Errorf("Windows Chrome request decode: %s", message)
	}
	if runErr != nil || !result.OK || result.StatusCode == 0 {
		message := strings.TrimSpace(result.Error)
		if message == "" {
			message = strings.TrimSpace(stderr)
		}
		if message == "" && runErr != nil {
			message = runErr.Error()
		}
		return &result, fmt.Errorf("Windows Chrome request: %s", message)
	}
	return &result, nil
}

// LoginWindowsChrome submits credentials inside the provider page. Credentials
// are passed over stdin so they never appear in the process command line.
func LoginWindowsChrome(
	ctx context.Context,
	req BootstrapRequest,
	input WindowsChromeLoginInput,
) (*WindowsChromeLoginResult, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return nil, fmt.Errorf("Windows Chrome login input: %w", err)
	}
	stdout, stderr, runErr := runWindowsChromeBridge(ctx, req, "login", body)
	var result WindowsChromeLoginResult
	if decodeErr := json.Unmarshal(stdout, &result); decodeErr != nil {
		message := strings.TrimSpace(stderr)
		if message == "" && runErr != nil {
			message = runErr.Error()
		}
		if message == "" {
			message = decodeErr.Error()
		}
		if len(bytes.TrimSpace(stdout)) == 0 && runErr != nil {
			return nil, fmt.Errorf("Windows Chrome login: %s", message)
		}
		return nil, fmt.Errorf("Windows Chrome login decode: %s", message)
	}
	if runErr != nil || !result.OK || !result.Verified {
		message := strings.TrimSpace(result.Error)
		if message == "" {
			message = strings.TrimSpace(stderr)
		}
		if message == "" && runErr != nil {
			message = runErr.Error()
		}
		return &result, fmt.Errorf("Windows Chrome login: %s", message)
	}
	return &result, nil
}

func runWindowsChromeBridge(
	ctx context.Context,
	req BootstrapRequest,
	action string,
	stdin []byte,
) ([]byte, string, error) {
	// 等待全局浏览器锁期间 ctx 到期返回 ErrBrowserBusy，
	// 避免排队本身耗尽调用方超时预算后被误判为渠道故障。
	if err := acquireBrowserLock(ctx); err != nil {
		return nil, "", err
	}
	defer releaseBrowserLock()
	return runWindowsChromeBridgeUnlocked(ctx, req, action, stdin)
}

func runWindowsChromeBridgeUnlocked(
	ctx context.Context,
	req BootstrapRequest,
	action string,
	stdin []byte,
) ([]byte, string, error) {
	// Docker Desktop 无法直接拉起 Windows Chrome：优先走宿主机 agent。
	if agent := strings.TrimSpace(os.Getenv("UPSTREAM_OPS_WINDOWS_CHROME_AGENT")); agent != "" {
		return runWindowsChromeBridgeViaAgent(ctx, agent, req, action, stdin)
	}

	script := findWindowsChromeBridgeScript()
	if script == "" {
		return nil, "", errors.New("Windows Chrome bridge script not found (set UPSTREAM_OPS_WINDOWS_CHROME_BRIDGE or UPSTREAM_OPS_WINDOWS_CHROME_AGENT)")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		return nil, "", errors.New("Windows Chrome bridge requires node")
	}
	if action == "request" || action == "request-session" || action == "close" {
		if windowsNode, lookupErr := exec.LookPath("node.exe"); lookupErr == nil {
			windowsScript, pathErr := exec.Command("wslpath", "-w", script).Output()
			if pathErr == nil && strings.TrimSpace(string(windowsScript)) != "" {
				node = windowsNode
				script = strings.TrimSpace(string(windowsScript))
			}
		}
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	args := []string{
		script,
		"--url", strings.TrimRight(req.SiteURL, "/"),
		"--settings-url", req.SettingsURL,
		"--timeout", fmt.Sprintf("%.0f", timeout.Seconds()),
		"--action", action,
	}
	if proxy := strings.TrimSpace(req.ProxyURL); proxy != "" {
		args = append(args, "--proxy", proxy)
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout+20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(runCtx, node, args...)
	// 与 bootstrap/mint 一致的进程组隔离：超时时把 node 及其 Chrome 子进程一并杀掉。
	// 局限：当上面切换到 Windows 侧 node.exe（WSL interop）时，Unix 进程组只覆盖
	// WSL 侧的 interop 代理进程——杀掉它会终止 node.exe 本身，但 Windows 侧由
	// node.exe 拉起的 Chrome 子进程无法从 Linux 侧回收，只能靠桥接脚本自行清理。
	isolateCmd(cmd)
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil && runCtx.Err() != nil {
		forceKillCmd(cmd)
	}
	return bytes.TrimSpace(stdout.Bytes()), strings.TrimSpace(stderr.String()), err
}

// runWindowsChromeBridgeViaAgent 通过宿主机 HTTP agent 调用 bridge。
// Docker Desktop 容器无法 exec Windows chrome.exe，必须由 WSL/宿主机代理执行。
func runWindowsChromeBridgeViaAgent(
	ctx context.Context,
	agentBase string,
	req BootstrapRequest,
	action string,
	stdin []byte,
) ([]byte, string, error) {
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	payload := map[string]any{
		"action":          action,
		"site_url":        strings.TrimRight(req.SiteURL, "/"),
		"settings_url":    req.SettingsURL,
		"timeout_seconds": int(timeout.Seconds()),
	}
	if proxy := strings.TrimSpace(req.ProxyURL); proxy != "" {
		// 容器内 host.docker.internal 对宿主机 agent 无意义；宿主机应使用 127.0.0.1。
		payload["proxy"] = rewriteDockerInternalProxy(proxy)
	}
	if len(stdin) > 0 {
		var raw any
		if err := json.Unmarshal(stdin, &raw); err == nil {
			payload["stdin"] = raw
		} else {
			payload["stdin"] = string(stdin)
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, "", fmt.Errorf("Windows Chrome agent payload: %w", err)
	}

	endpoint := strings.TrimRight(agentBase, "/") + "/v1/run"
	runCtx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(runCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, "", fmt.Errorf("Windows Chrome agent request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return nil, "", fmt.Errorf("Windows Chrome agent: %w", err)
	}
	defer resp.Body.Close()
	stdout, readErr := io.ReadAll(resp.Body)
	stderrHeader := ""
	if enc := resp.Header.Get("X-Bridge-Stderr"); enc != "" {
		if decoded, decErr := url.QueryUnescape(enc); decErr == nil {
			stderrHeader = decoded
		} else {
			stderrHeader = enc
		}
	}
	stdout = bytes.TrimSpace(stdout)
	if readErr != nil {
		return stdout, stderrHeader, fmt.Errorf("Windows Chrome agent read: %w", readErr)
	}
	if resp.StatusCode >= 300 {
		msg := strings.TrimSpace(stderrHeader)
		if msg == "" && len(stdout) > 0 {
			msg = string(stdout)
		}
		if msg == "" {
			msg = fmt.Sprintf("agent HTTP %d", resp.StatusCode)
		}
		return stdout, stderrHeader, fmt.Errorf("Windows Chrome agent: %s", msg)
	}
	if len(stdout) == 0 {
		msg := strings.TrimSpace(stderrHeader)
		if msg == "" {
			msg = "empty response from agent"
		}
		return nil, stderrHeader, fmt.Errorf("Windows Chrome agent: %s", msg)
	}
	return stdout, stderrHeader, nil
}

// rewriteDockerInternalProxy 把容器侧 host.docker.internal 代理改写为宿主机 loopback，
// 供 Windows Chrome（跑在宿主机/WSL）使用。
func rewriteDockerInternalProxy(proxyURL string) string {
	proxyURL = strings.TrimSpace(proxyURL)
	if proxyURL == "" {
		return proxyURL
	}
	return strings.ReplaceAll(proxyURL, "host.docker.internal", "127.0.0.1")
}

func findWindowsChromeBridgeScript() string {
	if configured := strings.TrimSpace(os.Getenv("UPSTREAM_OPS_WINDOWS_CHROME_BRIDGE")); configured != "" {
		if info, err := os.Stat(configured); err == nil && !info.IsDir() {
			return configured
		}
	}
	candidates := []string{}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates,
			filepath.Join(wd, "scripts", "windows_chrome_bridge.mjs"),
			filepath.Join(wd, "..", "scripts", "windows_chrome_bridge.mjs"),
		)
	}
	home, _ := os.UserHomeDir()
	candidates = append(candidates,
		filepath.Join(home, "upstream-ops-pure", "scripts", "windows_chrome_bridge.mjs"),
		"/home/wei/upstream-ops-pure/scripts/windows_chrome_bridge.mjs",
	)
	for _, candidate := range candidates {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
	}
	return ""
}
