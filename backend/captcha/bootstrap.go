package captcha

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bejix/upstream-ops/backend/storage"
)

// BootstrapResult is the JSON stdout from scripts/cf_bootstrap.py.
type BootstrapResult struct {
	OK               bool   `json:"ok"`
	SiteKey          string `json:"site_key"`
	Token            string `json:"token"`
	Cookies          string `json:"cookies"`
	UserAgent        string `json:"user_agent"`
	TurnstileEnabled *bool  `json:"turnstile_enabled"`
	SettingsStatus   int    `json:"settings_status"`
	Error            string `json:"error"`
}

// BootstrapRequest drives one CloakBrowser session: CF clear + sitekey + optional Turnstile.
type BootstrapRequest struct {
	SiteURL           string
	SettingsURL       string
	SiteKey           string // optional pre-known key
	SolveToken        bool
	ProxyURL          string
	Mode              string
	Timeout           time.Duration
	UserAgent         string
	Python            string
	Script            string
	Chrome            string
	IgnoreHTTPSErrors bool // self-signed / IP HTTPS
}

// BootstrapWithConfig runs cf_bootstrap.py using the same python/chrome resolution as cloakbrowser mint.
func BootstrapWithConfig(ctx context.Context, cfg *storage.CaptchaConfig, req BootstrapRequest) (*BootstrapResult, error) {
	if cfg == nil {
		return nil, errors.New("captcha config is nil")
	}
	ext := cloakBrowserExtra{}
	if strings.TrimSpace(cfg.Extra) != "" {
		_ = json.Unmarshal([]byte(cfg.Extra), &ext)
	}
	if req.Mode == "" {
		req.Mode = ext.Mode
	}
	if req.Mode == "" {
		req.Mode = "offscreen"
	}
	if req.Timeout <= 0 {
		if ext.TimeoutSec > 0 {
			req.Timeout = time.Duration(ext.TimeoutSec * float64(time.Second))
		} else {
			req.Timeout = 120 * time.Second
		}
	}
	if req.Python == "" {
		req.Python = ext.Python
	}
	if req.Chrome == "" {
		req.Chrome = ext.Chrome
	}
	if req.Script == "" {
		// Endpoint may point at mint script; prefer sibling cf_bootstrap.py
		if ep := strings.TrimSpace(cfg.Endpoint); ep != "" {
			dir := filepath.Dir(ep)
			cand := filepath.Join(dir, "cf_bootstrap.py")
			if fileExists(cand) {
				req.Script = cand
			}
		}
		if req.Script == "" && strings.TrimSpace(ext.Script) != "" {
			dir := filepath.Dir(ext.Script)
			cand := filepath.Join(dir, "cf_bootstrap.py")
			if fileExists(cand) {
				req.Script = cand
			}
		}
	}
	return Bootstrap(ctx, req)
}

// Bootstrap shells out to scripts/cf_bootstrap.py.
func Bootstrap(ctx context.Context, req BootstrapRequest) (*BootstrapResult, error) {
	if strings.TrimSpace(req.SiteURL) == "" {
		return nil, errors.New("cloakbrowser bootstrap: site URL is empty")
	}

	// 全局串行——与 mint 相同；桌面环境无法同时运行多个 Chromium。
	// 等待期间 ctx 到期返回 ErrBrowserBusy，避免排队耗尽调用方超时后误报失败。
	if err := acquireBrowserLock(ctx); err != nil {
		return nil, err
	}
	defer releaseBrowserLock()

	script := strings.TrimSpace(req.Script)
	if script == "" || !fileExists(script) {
		script = findBootstrapScript()
	}
	if script == "" {
		return nil, errors.New("cloakbrowser bootstrap: cf_bootstrap.py not found (place under scripts/)")
	}
	python := strings.TrimSpace(req.Python)
	if python == "" {
		python = findPython()
	} else if path, err := exec.LookPath(python); err == nil {
		python = path
	} else if !fileExists(python) {
		python = findPython()
	}
	if python == "" {
		return nil, errors.New("cloakbrowser bootstrap: python not found (cloakbrowser venv)")
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" || mode == "auto" {
		mode = "offscreen"
	}

	ctx, cancel := context.WithTimeout(ctx, timeout+35*time.Second)
	defer cancel()

	args := []string{
		script,
		"--url", strings.TrimRight(req.SiteURL, "/"),
		"--timeout", fmt.Sprintf("%.0f", timeout.Seconds()),
		"--mode", mode,
	}
	if u := strings.TrimSpace(req.SettingsURL); u != "" {
		args = append(args, "--settings-url", u)
	}
	if k := strings.TrimSpace(req.SiteKey); k != "" {
		args = append(args, "--site-key", k)
	}
	if req.SolveToken {
		args = append(args, "--solve-turnstile")
	}
	if p := strings.TrimSpace(req.ProxyURL); p != "" {
		args = append(args, "--proxy", p)
	}
	if ua := strings.TrimSpace(req.UserAgent); ua != "" {
		args = append(args, "--ua", ua)
	}
	chrome := strings.TrimSpace(req.Chrome)
	if chrome == "" {
		chrome = strings.TrimSpace(os.Getenv("CHROME_PATH"))
	}
	if chrome != "" {
		args = append(args, "--chrome", chrome)
	}
	if req.IgnoreHTTPSErrors {
		args = append(args, "--ignore-https-errors")
	}

	bin, binArgs := maybeXvfb(python, args, mode)
	cmd := exec.CommandContext(ctx, bin, binArgs...)
	isolateCmd(cmd)
	cmd.Env = mintEnv(mode)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil && ctx.Err() != nil {
		forceKillCmd(cmd)
	}
	out := strings.TrimSpace(stdout.String())
	errText := strings.TrimSpace(stderr.String())

	// Prefer stdout JSON; some failures only print JSON on stderr.
	raw := out
	if raw == "" {
		raw = errText
	} else if i := strings.LastIndex(raw, "{"); i >= 0 {
		raw = strings.TrimSpace(raw[i:])
	}
	if j := strings.Index(errText, "{"); j >= 0 && (out == "" || !strings.HasPrefix(strings.TrimSpace(out), "{")) {
		// merge: if stdout empty use stderr JSON object
		if out == "" {
			raw = strings.TrimSpace(errText[j:])
		}
	}

	var result BootstrapResult
	if raw != "" && strings.HasPrefix(strings.TrimSpace(raw), "{") {
		if uerr := json.Unmarshal([]byte(raw), &result); uerr != nil {
			if err != nil {
				return nil, fmt.Errorf("cloakbrowser bootstrap: %s", truncateRunes(firstNonEmpty(errText, err.Error()), 400))
			}
			return nil, fmt.Errorf("cloakbrowser bootstrap decode: %w (%s)", uerr, truncateRunes(raw, 200))
		}
	} else if err != nil {
		return nil, fmt.Errorf("cloakbrowser bootstrap: %s", truncateRunes(firstNonEmpty(errText, err.Error()), 400))
	} else {
		return nil, fmt.Errorf("cloakbrowser bootstrap: empty result %s", truncateRunes(errText, 200))
	}

	if !result.OK {
		msg := strings.TrimSpace(result.Error)
		if msg == "" {
			msg = firstNonEmpty(errText, "bootstrap failed")
		}
		return &result, fmt.Errorf("cloakbrowser bootstrap: %s", truncateRunes(msg, 400))
	}
	if err != nil && result.Token == "" && result.SiteKey == "" && result.Cookies == "" {
		return &result, fmt.Errorf("cloakbrowser bootstrap: %s", truncateRunes(firstNonEmpty(errText, err.Error()), 400))
	}
	return &result, nil
}

func findBootstrapScript() string {
	if p := strings.TrimSpace(os.Getenv("UPSTREAM_OPS_CF_BOOTSTRAP_SCRIPT")); p != "" && fileExists(p) {
		return absOrSelf(p)
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "scripts", "cf_bootstrap.py"),
			filepath.Join(dir, "cf_bootstrap.py"),
			filepath.Join(dir, "..", "scripts", "cf_bootstrap.py"),
		)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates,
			filepath.Join(wd, "scripts", "cf_bootstrap.py"),
			filepath.Join(wd, "..", "scripts", "cf_bootstrap.py"),
		)
	}
	home, _ := os.UserHomeDir()
	candidates = append(candidates,
		filepath.Join(home, "upstream-ops-pure", "scripts", "cf_bootstrap.py"),
		"/home/wei/upstream-ops-pure/scripts/cf_bootstrap.py",
		"/usr/local/share/upstream-ops/cf_bootstrap.py",
	)
	// next to mint script if found
	if mint := findMintScript(); mint != "" {
		candidates = append([]string{filepath.Join(filepath.Dir(mint), "cf_bootstrap.py")}, candidates...)
	}
	for _, c := range candidates {
		if fileExists(c) {
			return absOrSelf(c)
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
