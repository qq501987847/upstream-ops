package config

import (
	"path/filepath"
	"testing"
)

func TestDefaultUpstreamUserAgentKeepsProductIdentity(t *testing.T) {
	if DefaultUpstreamUserAgent != "upstream-ops/0.1" {
		t.Fatalf("default user agent = %q", DefaultUpstreamUserAgent)
	}
}

func TestLoadAppliesUpstreamDefaults(t *testing.T) {
	cfg, err := LoadFile(filepath.Join(t.TempDir(), "missing.yaml"))
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if cfg.Upstream.TimeoutSeconds != DefaultUpstreamTimeoutSeconds {
		t.Fatalf("timeout seconds = %d", cfg.Upstream.TimeoutSeconds)
	}
	if cfg.Upstream.UserAgent != DefaultUpstreamUserAgent {
		t.Fatalf("user agent = %q", cfg.Upstream.UserAgent)
	}
	if cfg.App.Title != "中转上游监控" {
		t.Fatalf("app title = %q", cfg.App.Title)
	}
	// 保留策略默认值：网关用量日志与监控日志同为 30 天。
	if cfg.Scheduler.Retention.GatewayUsageLogsDays != 30 {
		t.Fatalf("gateway usage logs retention days = %d", cfg.Scheduler.Retention.GatewayUsageLogsDays)
	}
	if cfg.Scheduler.Retention.MonitorLogsDays != 30 {
		t.Fatalf("monitor logs retention days = %d", cfg.Scheduler.Retention.MonitorLogsDays)
	}
	if cfg.Scheduler.HealthCron != "23 * * * * *" {
		t.Fatalf("health cron = %q", cfg.Scheduler.HealthCron)
	}
}

func TestUpstreamConfigWithDefaultsKeepsCustomUserAgent(t *testing.T) {
	cfg := UpstreamConfig{
		TimeoutSeconds: 0,
		UserAgent:      "custom-agent",
	}.WithDefaults()
	if cfg.TimeoutSeconds != DefaultUpstreamTimeoutSeconds {
		t.Fatalf("timeout seconds = %d", cfg.TimeoutSeconds)
	}
	if cfg.UserAgent != "custom-agent" {
		t.Fatalf("user agent = %q", cfg.UserAgent)
	}
}

func TestGatewayConfigWithDefaults(t *testing.T) {
	cfg := GatewayConfig{}.WithDefaults()
	if cfg.TempPauseSeconds != DefaultGatewayTempPauseSeconds {
		t.Fatalf("temp pause = %d", cfg.TempPauseSeconds)
	}
	if cfg.ForwardTimeoutSeconds != DefaultGatewayForwardTimeoutSeconds {
		t.Fatalf("forward timeout = %d", cfg.ForwardTimeoutSeconds)
	}
	if cfg.RouteBatchConcurrency != DefaultGatewayRouteBatchConcurrency {
		t.Fatalf("batch concurrency = %d", cfg.RouteBatchConcurrency)
	}
	if cfg.StreamKeepaliveSeconds != DefaultGatewayStreamKeepaliveSeconds {
		t.Fatalf("stream keepalive = %d", cfg.StreamKeepaliveSeconds)
	}
	if cfg.StreamIdleTimeoutSeconds != DefaultGatewayStreamIdleTimeoutSeconds {
		t.Fatalf("stream idle timeout = %d", cfg.StreamIdleTimeoutSeconds)
	}
	if cfg.StreamMaxLineBytes != DefaultGatewayStreamMaxLineBytes {
		t.Fatalf("stream max line = %d", cfg.StreamMaxLineBytes)
	}
	custom := GatewayConfig{RouteBatchConcurrency: 16, ForwardTimeoutSeconds: 120}.WithDefaults()
	if custom.RouteBatchConcurrency != 16 || custom.ForwardTimeoutSeconds != 120 {
		t.Fatalf("custom = %#v", custom)
	}
	if custom.ModelsCacheTTLSeconds != DefaultGatewayModelsCacheTTLSeconds {
		t.Fatalf("models cache ttl = %d", custom.ModelsCacheTTLSeconds)
	}
	if custom.PointsPerUSD != DefaultGatewayPointsPerUSD {
		t.Fatalf("points per USD = %v", custom.PointsPerUSD)
	}
	custom = GatewayConfig{
		StreamKeepaliveSeconds:   7,
		StreamIdleTimeoutSeconds: 45,
		StreamMaxLineBytes:       4096,
	}.WithDefaults()
	if custom.StreamKeepaliveSeconds != 7 || custom.StreamIdleTimeoutSeconds != 45 || custom.StreamMaxLineBytes != 4096 {
		t.Fatalf("custom stream config = %#v", custom)
	}
}

func TestGatewayPublicPortalConfigSafetyAndNormalization(t *testing.T) {
	cfg := GatewayConfig{
		PointsPerUSD:            0,
		PublicModels:            []string{" gpt-4o ", "", "gpt-4o", " claude-sonnet "},
		PublicBaseURL:           " https://gateway.example.com/ ",
		PublicClientDownloadURL: " https://downloads.example.com/client?os=windows ",
		PublicClientFallbackURL: " https://github.com/example/project/releases/latest ",
	}.WithDefaults()
	if cfg.PointsPerUSD != DefaultGatewayPointsPerUSD {
		t.Fatalf("points default = %v", cfg.PointsPerUSD)
	}
	if len(cfg.PublicModels) != 2 || cfg.PublicModels[0] != "gpt-4o" || cfg.PublicModels[1] != "claude-sonnet" {
		t.Fatalf("public models = %#v", cfg.PublicModels)
	}
	if cfg.PublicBaseURL != "https://gateway.example.com" {
		t.Fatalf("public base URL = %q", cfg.PublicBaseURL)
	}
	if cfg.PublicClientDownloadURL != "https://downloads.example.com/client?os=windows" {
		t.Fatalf("public client download URL = %q", cfg.PublicClientDownloadURL)
	}
	if cfg.PublicClientFallbackURL != "https://github.com/example/project/releases/latest" {
		t.Fatalf("public client fallback URL = %q", cfg.PublicClientFallbackURL)
	}
	if err := (Config{Gateway: GatewayConfig{PublicPortalEnabled: true}}).ValidatePublicPortal(); err == nil {
		t.Fatal("public portal without admin auth should be rejected")
	}
	if err := (Config{Auth: AuthConfig{Enabled: true}, Gateway: GatewayConfig{PublicPortalEnabled: true}}).ValidatePublicPortal(); err != nil {
		t.Fatalf("public portal with admin auth should pass: %v", err)
	}
	if err := (Config{Gateway: GatewayConfig{PublicBaseURL: "ftp://gateway.example.com"}}).ValidatePublicPortal(); err == nil {
		t.Fatal("non-http public base URL should be rejected")
	}
	if err := (Config{Gateway: GatewayConfig{PublicClientDownloadURL: "javascript:alert(1)"}}).ValidatePublicPortal(); err == nil {
		t.Fatal("non-http public client download URL should be rejected")
	}
	if err := (Config{Gateway: GatewayConfig{PublicClientDownloadURL: "https://user:pass@example.com/client"}}).ValidatePublicPortal(); err == nil {
		t.Fatal("credential-bearing public client download URL should be rejected")
	}
	if err := (Config{Gateway: GatewayConfig{PublicClientFallbackURL: "file:///tmp/client"}}).ValidatePublicPortal(); err == nil {
		t.Fatal("non-http public client fallback URL should be rejected")
	}
	if err := (Config{Gateway: GatewayConfig{PublicClientFallbackURL: "https://user:pass@example.com/release"}}).ValidatePublicPortal(); err == nil {
		t.Fatal("credential-bearing public client fallback URL should be rejected")
	}
}
