package connector

import (
	"strings"
	"testing"
)

func TestIsCloudflareChallengeJustAMoment(t *testing.T) {
	body := []byte(`<!DOCTYPE html><html><title>Just a moment...</title><body>Enable JavaScript and cookies to continue</body></html>`)
	if !IsCloudflareChallenge(403, body) {
		t.Fatal("expected CF challenge")
	}
	// 原文案：只摘要 title，不附加操作指南
	err := HTTPStatusError(403, body)
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "Just a moment") {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(msg, "CloakBrowser") || strings.Contains(msg, "turnstile_site_key") {
		t.Fatalf("should not append CF guidance: %v", err)
	}
}

func TestIsCloudflareChallengeNormalJSON(t *testing.T) {
	body := []byte(`{"message":"unauthorized"}`)
	if IsCloudflareChallenge(403, body) {
		t.Fatal("plain API 403 should not be CF challenge")
	}
}
