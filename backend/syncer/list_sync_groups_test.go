package syncer

import (
	"encoding/json"
	"testing"
)

// TestListSyncGroupsMatchesPerGroupDTO 验证列表接口改为批量取账号后，产出的 DTO 与
// 逐组构造（syncGroupDTOByItem，仍走单组 ListBySyncGroupID）的 JSON 完全一致，
// 覆盖多账号分组的顺序与空账号分组的 [] 形态，保证接口响应结构不变。
func TestListSyncGroupsMatchesPerGroupDTO(t *testing.T) {
	db := openSyncerTestDB(t)
	s := newTestService(t, db, &fakeChannelService{})

	if _, err := s.CreateSyncGroup(SyncGroupDTO{
		DisplayName:  "组一",
		NameTemplate: "g-a",
		TargetID:     1,
		Accounts: []SyncAccountDTO{
			{SourceChannelID: 11},
			{SourceChannelID: 12},
		},
	}); err != nil {
		t.Fatalf("create sync group 1: %v", err)
	}
	if _, err := s.CreateSyncGroup(SyncGroupDTO{
		DisplayName:  "组二",
		NameTemplate: "g-b",
		TargetID:     1,
	}); err != nil {
		t.Fatalf("create sync group 2: %v", err)
	}

	list, err := s.ListSyncGroups()
	if err != nil {
		t.Fatalf("ListSyncGroups: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 sync groups, got %d", len(list))
	}

	accountCounts := map[string]int{}
	for _, dto := range list {
		if dto.Accounts == nil {
			t.Fatalf("group %d accounts should be [] instead of null", dto.ID)
		}
		accountCounts[dto.DisplayName] = len(dto.Accounts)

		item, err := s.syncGroups.FindByID(dto.ID)
		if err != nil {
			t.Fatalf("find sync group %d: %v", dto.ID, err)
		}
		want := s.syncGroupDTOByItem(item)
		gotJSON, err := json.Marshal(dto)
		if err != nil {
			t.Fatalf("marshal list dto %d: %v", dto.ID, err)
		}
		wantJSON, err := json.Marshal(want)
		if err != nil {
			t.Fatalf("marshal single dto %d: %v", dto.ID, err)
		}
		if string(gotJSON) != string(wantJSON) {
			t.Fatalf("group %d DTO mismatch:\nlist:   %s\nsingle: %s", dto.ID, gotJSON, wantJSON)
		}
	}
	if accountCounts["组一"] != 2 || accountCounts["组二"] != 0 {
		t.Fatalf("unexpected account counts: %+v", accountCounts)
	}

	// 组一账号顺序按 position 保持创建时顺序。
	for _, dto := range list {
		if dto.DisplayName != "组一" {
			continue
		}
		if dto.Accounts[0].SourceChannelID != 11 || dto.Accounts[1].SourceChannelID != 12 {
			t.Fatalf("group 1 account order mismatch: %+v", dto.Accounts)
		}
	}
}
