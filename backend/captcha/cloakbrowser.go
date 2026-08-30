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
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/bejix/upstream-ops/backend/storage"
)

func init() {
	Register(storage.CaptchaCloakBrowser, func(c Config) Provider { return newCloakBrowser(c) })
}

// cloakBrowserExtra is optional JSON in CaptchaConfig.Extra.
//
//	{
//	  "python": "/path/to/python",
//	  "script": "/path/to/turnstile_mint.py",
//	  "chrome": "/path/to/chrome",
//	  "mode": "offscreen",
//	  "timeout_sec": 90
//	}
type cloakBrowserExtra struct {
	Python     string  `json:"python"`
	Script     string  `json:"script"`
	Chrome     string  `json:"chrome"`
	Mode       string  `json:"mode"`
	TimeoutSec float64 `json:"timeout_sec"`
}

// cloakBrowser shells out to scripts/turnstile_mint.py (Playwright + CloakBrowser),
// same approach as Grok-Register's PlaywrightBridge.
//
// Config fields:
//   - Endpoint: optional path to turnstile_mint.py (overrides Extra.script / auto-detect)
//   - APIKey: unused (self-hosted; may be empty)
//   - Extra: optional JSON (python/script/chrome/mode/timeout_sec)
//   - ProxyURL: optional HTTP(S)/SOCKS proxy passed to the mint script
type cloakBrowser struct {
	cfg Config
	ext cloakBrowserExtra

	// Serialize browser launches — concurrent Chromium on a desktop is fragile.
	mu sync.Mutex
}

func newCloakBrowser(c Config) *cloakBrowser {
	p := &cloakBrowser{cfg: c}
	if strings.TrimSpace(c.Extra) != "" {
		_ = json.Unmarshal([]byte(c.Extra), &p.ext)
	}
	return p
}

func (p *cloakBrowser) SetProxy(proxyURL string) {
	p.cfg.ProxyURL = proxyURL
}

func (p *cloakBrowser) SolveTurnstile(ctx context.Context, siteKey, pageURL string) (string, error) {
	if siteKey == "" {
		return "", errors.New("cloakbrowser: siteKey is empty")
	}
	if strings.TrimSpace(pageURL) == "" {
		return "", errors.New("cloakbrowser: pageURL is empty")
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	script := p.resolveScript()
	if script == "" {
		return "", errors.New("cloakbrowser: turnstile_mint.py not found; set endpoint to script path or place scripts/turnstile_mint.py next to the binary / set UPSTREAM_OPS_TURNSTILE_SCRIPT")
	}
	python := p.resolvePython()
	if python == "" {
		return "", errors.New("cloakbrowser: python not found; install cloakbrowser venv or set Extra.python / UPSTREAM_OPS_TURNSTILE_PYTHON")
	}

	timeout := p.resolveTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout+25*time.Second)
	defer cancel()

	mode := strings.ToLower(strings.TrimSpace(p.ext.Mode))
	if mode == "" || mode == "auto" {
		mode = "offscreen"
	}

	args := []string{
		script,
		"--site-key", siteKey,
		"--url", pageURL,
		"--timeout", fmt.Sprintf("%.0f", timeout.Seconds()),
		"--mode", mode,
	}
	if proxy := strings.TrimSpace(p.cfg.ProxyURL); proxy != "" {
		args = append(args, "--proxy", proxy)
	}
	if chrome := p.resolveChrome(); chrome != "" {
		args = append(args, "--chrome", chrome)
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
	if err != nil {
		if errText == "" {
			errText = err.Error()
		}
		return "", fmt.Errorf("cloakbrowser mint: %s", truncateRunes(errText, 400))
	}
	if len(out) <= 10 {
		return "", fmt.Errorf("cloakbrowser mint: empty token %s", truncateRunes(errText, 200))
	}
	if i := strings.IndexByte(out, '\n'); i >= 0 {
		out = strings.TrimSpace(out[:i])
	}
	return out, nil
}

func (p *cloakBrowser) resolveTimeout() time.Duration {
	if p.ext.TimeoutSec > 0 {
		return time.Duration(p.ext.TimeoutSec * float64(time.Second))
	}
	return 90 * time.Second
}

func (p *cloakBrowser) resolveScript() string {
	if ep := strings.TrimSpace(p.cfg.Endpoint); ep != "" && fileExists(ep) {
		return absOrSelf(ep)
	}
	if s := strings.TrimSpace(p.ext.Script); s != "" && fileExists(s) {
		return absOrSelf(s)
	}
	return findMintScript()
}

func (p *cloakBrowser) resolvePython() string {
	if s := strings.TrimSpace(p.ext.Python); s != "" {
		if path, err := exec.LookPath(s); err == nil {
			return path
		}
		if fileExists(s) {
			return s
		}
	}
	return findPython()
}

func (p *cloakBrowser) resolveChrome() string {
	if s := strings.TrimSpace(p.ext.Chrome); s != "" {
		return s
	}
	return strings.TrimSpace(os.Getenv("CHROME_PATH"))
}

func findPython() string {
	home, _ := os.UserHomeDir()
	candidates := []string{
		os.Getenv("UPSTREAM_OPS_TURNSTILE_PYTHON"),
		os.Getenv("GROK_TURNSTILE_PYTHON"),
		os.Getenv("GROK_PYTHON"),
		filepath.Join(home, ".local/share/cloakbrowser-venv/bin/python"),
		"/opt/cloakbrowser-venv/bin/python",
		"/home/wei/.local/share/cloakbrowser-venv/bin/python",
		"python3",
		"python",
	}
	for _, name := range candidates {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
		if strings.Contains(name, string(os.PathSeparator)) && fileExists(name) {
			return name
		}
	}
	return ""
}

func findMintScript() string {
	if p := strings.TrimSpace(os.Getenv("UPSTREAM_OPS_TURNSTILE_SCRIPT")); p != "" && fileExists(p) {
		return absOrSelf(p)
	}
	if p := strings.TrimSpace(os.Getenv("GROK_TURNSTILE_SCRIPT")); p != "" && fileExists(p) {
		return absOrSelf(p)
	}

	var candidates []string
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, "scripts", "turnstile_mint.py"),
			filepath.Join(dir, "turnstile_mint.py"),
			filepath.Join(dir, "..", "scripts", "turnstile_mint.py"),
		)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates,
			filepath.Join(wd, "scripts", "turnstile_mint.py"),
			filepath.Join(wd, "..", "scripts", "turnstile_mint.py"),
		)
	}
	// Common local / install paths (incl. sibling Grok-Register checkout).
	home, _ := os.UserHomeDir()
	candidates = append(candidates,
		filepath.Join(home, "upstream-ops-pure", "scripts", "turnstile_mint.py"),
		filepath.Join(home, "Grok-Register", "scripts", "turnstile_mint.py"),
		"/home/wei/upstream-ops-pure/scripts/turnstile_mint.py",
		"/home/wei/Grok-Register/scripts/turnstile_mint.py",
		"/usr/local/share/upstream-ops/turnstile_mint.py",
		"/usr/local/share/grok-reg/turnstile_mint.py",
	)
	_ = runtime.GOOS
	for _, c := range candidates {
		if fileExists(c) {
			return absOrSelf(c)
		}
	}
	return ""
}

func fileExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func absOrSelf(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func truncateRunes(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	return s[:n]
}

// maybeXvfb wraps python with xvfb-run for headed offscreen mint (Grok-Register pattern).
//
// Default: isolate on private Xvfb even when $DISPLAY is set, so Chromium does not
// steal focus on the real desktop. Opt into real display:
//
//	UPSTREAM_OPS_TURNSTILE_USE_REAL_DISPLAY=1
//
// Opt out of xvfb:
//
//	UPSTREAM_OPS_TURNSTILE_NO_XVFB=1
func maybeXvfb(python string, args []string, mode string) (string, []string) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" || mode == "auto" {
		mode = "offscreen"
	}
	if mode == "headless" {
		return python, args
	}
	if envTruthy("UPSTREAM_OPS_TURNSTILE_USE_REAL_DISPLAY") || envTruthy("GROK_TURNSTILE_USE_REAL_DISPLAY") {
		return python, args
	}
	if envTruthy("UPSTREAM_OPS_TURNSTILE_NO_XVFB") || envTruthy("GROK_TURNSTILE_NO_XVFB") {
		return python, args
	}
	xvfb, err := exec.LookPath("xvfb-run")
	if err != nil {
		return python, args
	}
	out := []string{"-a", "-s", "-screen 0 1280x720x24 -nolisten tcp", python}
	out = append(out, args...)
	return xvfb, out
}

func mintEnv(mode string) []string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" || mode == "auto" {
		mode = "offscreen"
	}
	base := os.Environ()
	if mode == "headless" ||
		envTruthy("UPSTREAM_OPS_TURNSTILE_USE_REAL_DISPLAY") ||
		envTruthy("GROK_TURNSTILE_USE_REAL_DISPLAY") ||
		envTruthy("UPSTREAM_OPS_TURNSTILE_NO_XVFB") ||
		envTruthy("GROK_TURNSTILE_NO_XVFB") {
		return base
	}
	if _, err := exec.LookPath("xvfb-run"); err != nil {
		return base
	}
	out := make([]string, 0, len(base)+2)
	for _, e := range base {
		if strings.HasPrefix(e, "DISPLAY=") || strings.HasPrefix(e, "WAYLAND_DISPLAY=") {
			continue
		}
		out = append(out, e)
	}
	out = append(out, "UPSTREAM_OPS_TURNSTILE_ISOLATED=1")
	return out
}

func envTruthy(key string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	return v == "1" || v == "true" || v == "yes" || v == "on"
}
