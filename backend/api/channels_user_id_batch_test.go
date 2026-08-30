package api

import (
	"testing"

	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/storage"
)

// TestChannelOutputsBatchSessionMatchesSinglePath 验证列表路径（批量预取 session）与
// 单渠道路径（channelOutputFor，按需 FindByChannel）产出的 user_id 完全一致，
// 覆盖 token 模式、session 回落、无 session、非 NewAPI 渠道四种情况。
func TestChannelOutputsBatchSessionMatchesSinglePath(t *testing.T) {
	db := openTestDB(t)
	cipher, err := crypto.NewCipher("test-secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	channels := storage.NewChannels(db)
	sessions := storage.NewAuthSessions(db)

	tokenCipher, err := cipher.Encrypt(`{"access_token":"tok","user_id":"42"}`)
	if err != nil {
		t.Fatalf("encrypt token credential: %v", err)
	}

	// 1) token 模式：user_id 直接来自凭据 JSON，不查 session。
	tokenCh := &storage.Channel{Name: "token", Type: storage.ChannelTypeNewAPI, SiteURL: "https://a.example", CredentialMode: storage.CredentialModeToken, PasswordCipher: tokenCipher}
	// 2) password 模式 + session：user_id 回落到已保存的登录 session。
	sessionCh := &storage.Channel{Name: "session", Type: storage.ChannelTypeNewAPI, SiteURL: "https://b.example", CredentialMode: storage.CredentialModePassword, PasswordCipher: "x"}
	// 3) password 模式无 session：user_id 为空。
	bareCh := &storage.Channel{Name: "bare", Type: storage.ChannelTypeNewAPI, SiteURL: "https://c.example", CredentialMode: storage.CredentialModePassword, PasswordCipher: "x"}
	// 4) 非 NewAPI 渠道：永远为空，也不应触发 session 查询。
	subCh := &storage.Channel{Name: "sub", Type: storage.ChannelTypeSub2API, SiteURL: "https://d.example", CredentialMode: storage.CredentialModePassword, PasswordCipher: "x"}
	for _, ch := range []*storage.Channel{tokenCh, sessionCh, bareCh, subCh} {
		if err := channels.Create(ch); err != nil {
			t.Fatalf("create channel %s: %v", ch.Name, err)
		}
	}
	// session 里的 user_id 带空白，验证 Trim 行为与单渠道路径一致。
	if err := sessions.Upsert(&storage.AuthSession{ChannelID: sessionCh.ID, UserID: " u-7 "}); err != nil {
		t.Fatalf("upsert session: %v", err)
	}

	d := &Deps{Cipher: cipher, Sessions: sessions}
	list, err := channels.List()
	if err != nil {
		t.Fatalf("list channels: %v", err)
	}
	if len(list) != 4 {
		t.Fatalf("expected 4 channels, got %d", len(list))
	}

	outs := channelOutputs(d, list)
	if len(outs) != 4 {
		t.Fatalf("expected 4 outputs, got %d", len(outs))
	}
	byName := map[string]string{}
	for i, ch := range list {
		single := channelOutputFor(d, ch)
		if outs[i].UserID != single.UserID {
			t.Fatalf("channel %s user_id mismatch: batch %q, single %q", ch.Name, outs[i].UserID, single.UserID)
		}
		byName[ch.Name] = outs[i].UserID
	}

	// 关键取值直接断言，避免两条路径同时坏掉时互相掩盖。
	want := map[string]string{"token": "42", "session": "u-7", "bare": "", "sub": ""}
	for name, expected := range want {
		if byName[name] != expected {
			t.Fatalf("channel %s user_id = %q, want %q", name, byName[name], expected)
		}
	}
}
