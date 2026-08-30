package storage

import "testing"

func TestUpstreamMonitorRateLinksUpsertAndReplace(t *testing.T) {
	db := openTestDB(t)
	repo := NewUpstreamMonitorRateLinks(db)

	first, err := repo.Upsert(7, 91, 101)
	if err != nil {
		t.Fatalf("create link: %v", err)
	}
	second, err := repo.Upsert(7, 91, 202)
	if err != nil {
		t.Fatalf("replace link: %v", err)
	}
	if second.ID != first.ID || second.RateSnapshotID != 202 {
		t.Fatalf("replaced link = %#v, first = %#v", second, first)
	}

	list, err := repo.ListByChannels([]uint{7})
	if err != nil {
		t.Fatalf("list links: %v", err)
	}
	if len(list) != 1 || list[0].RateSnapshotID != 202 {
		t.Fatalf("links = %#v", list)
	}
	if err := repo.Delete(7, 91); err != nil {
		t.Fatalf("delete link: %v", err)
	}
	list, _ = repo.ListByChannels([]uint{7})
	if len(list) != 0 {
		t.Fatalf("links after delete = %#v", list)
	}
}
