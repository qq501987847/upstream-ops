package storage

import (
	"reflect"
	"testing"
)

// TestUpstreamSyncAccountsListBySyncGroupIDs 验证批量取账号与逐组 ListBySyncGroupID
// 的分组、组内顺序（position ASC, id ASC）完全一致，且空分组不会出现在 map 中。
func TestUpstreamSyncAccountsListBySyncGroupIDs(t *testing.T) {
	db := openTestDB(t)
	repo := NewUpstreamSyncAccounts(db)

	if err := repo.SaveForGroup(1, []UpstreamSyncAccount{
		{SourceChannelID: 11},
		{SourceChannelID: 12},
		{SourceChannelID: 13},
	}); err != nil {
		t.Fatalf("save accounts for group 1: %v", err)
	}
	// 组 2 直接建两条 position 与 id 顺序相反的记录，验证组内按 position 排序而非插入顺序。
	if err := db.Create(&UpstreamSyncAccount{SyncGroupID: 2, Position: 1, SourceChannelID: 21}).Error; err != nil {
		t.Fatalf("create account 21: %v", err)
	}
	if err := db.Create(&UpstreamSyncAccount{SyncGroupID: 2, Position: 0, SourceChannelID: 22}).Error; err != nil {
		t.Fatalf("create account 22: %v", err)
	}

	got, err := repo.ListBySyncGroupIDs([]uint{1, 2, 3})
	if err != nil {
		t.Fatalf("ListBySyncGroupIDs: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected accounts for 2 groups, got %d", len(got))
	}
	for _, id := range []uint{1, 2} {
		want, err := repo.ListBySyncGroupID(id)
		if err != nil {
			t.Fatalf("ListBySyncGroupID(%d): %v", id, err)
		}
		if !reflect.DeepEqual(got[id], want) {
			t.Fatalf("group %d accounts mismatch:\nbatch:  %+v\nsingle: %+v", id, got[id], want)
		}
	}
	if len(got[2]) != 2 || got[2][0].SourceChannelID != 22 || got[2][1].SourceChannelID != 21 {
		t.Fatalf("group 2 should be ordered by position (22 before 21), got %+v", got[2])
	}
	if _, ok := got[3]; ok {
		t.Fatalf("group 3 has no accounts, should not be in map")
	}

	// 空入参：直接返回空 map，不发查询也不报错。
	empty, err := repo.ListBySyncGroupIDs(nil)
	if err != nil {
		t.Fatalf("ListBySyncGroupIDs(nil): %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected empty map for empty input, got %d entries", len(empty))
	}
}
