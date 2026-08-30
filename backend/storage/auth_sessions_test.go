package storage

import "testing"

// TestAuthSessionsListByChannels 验证批量取 session 与逐个 FindByChannel 的结果一致，
// 且未请求 / 无 session 的渠道不会出现在返回的 map 中。
func TestAuthSessionsListByChannels(t *testing.T) {
	db := openTestDB(t)
	repo := NewAuthSessions(db)

	if err := repo.Upsert(&AuthSession{ChannelID: 1, UserID: "u-1"}); err != nil {
		t.Fatalf("upsert session 1: %v", err)
	}
	if err := repo.Upsert(&AuthSession{ChannelID: 2, UserID: "u-2"}); err != nil {
		t.Fatalf("upsert session 2: %v", err)
	}
	// 渠道 9 有 session 但不在查询列表里，不应被带回。
	if err := repo.Upsert(&AuthSession{ChannelID: 9, UserID: "u-9"}); err != nil {
		t.Fatalf("upsert session 9: %v", err)
	}

	got, err := repo.ListByChannels([]uint{1, 2, 3})
	if err != nil {
		t.Fatalf("ListByChannels: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 sessions, got %d", len(got))
	}
	for _, id := range []uint{1, 2} {
		want, err := repo.FindByChannel(id)
		if err != nil {
			t.Fatalf("FindByChannel(%d): %v", id, err)
		}
		batch, ok := got[id]
		if !ok || batch == nil {
			t.Fatalf("channel %d missing in batch result", id)
		}
		if batch.ChannelID != want.ChannelID || batch.UserID != want.UserID {
			t.Fatalf("channel %d mismatch: batch %+v, single %+v", id, batch, want)
		}
	}
	if _, ok := got[3]; ok {
		t.Fatalf("channel 3 has no session, should not be in map")
	}
	if _, ok := got[9]; ok {
		t.Fatalf("channel 9 was not requested, should not be in map")
	}

	// 空入参：直接返回空 map，不发查询也不报错。
	empty, err := repo.ListByChannels(nil)
	if err != nil {
		t.Fatalf("ListByChannels(nil): %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected empty map for empty input, got %d entries", len(empty))
	}
}
