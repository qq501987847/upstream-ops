package storage

import (
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// indexColumns 读取 SQLite 中某索引的列（按索引内顺序）。
func indexColumns(t *testing.T, db *gorm.DB, index string) []string {
	t.Helper()
	var rows []struct {
		Seqno int
		Name  string
	}
	if err := db.Raw("SELECT seqno, name FROM pragma_index_info(?) ORDER BY seqno", index).Scan(&rows).Error; err != nil {
		t.Fatalf("pragma_index_info(%s): %v", index, err)
	}
	cols := make([]string, 0, len(rows))
	for _, r := range rows {
		cols = append(cols, r.Name)
	}
	return cols
}

// TestCompositeIndexesCreated AutoMigrate 应创建三个热查询用的复合索引，
// 同时保留原有的单列索引。
func TestCompositeIndexesCreated(t *testing.T) {
	db := openTestDB(t)

	cases := []struct {
		index string
		cols  []string
		keep  []string // 需保留的单列索引
	}{
		{
			index: "idx_balance_snapshots_channel_sampled",
			cols:  []string{"channel_id", "sampled_at"},
			keep:  []string{"idx_balance_snapshots_channel_id", "idx_balance_snapshots_sampled_at"},
		},
		{
			index: "idx_monitor_logs_channel_started",
			cols:  []string{"channel_id", "started_at"},
			keep:  []string{"idx_monitor_logs_channel_id", "idx_monitor_logs_started_at"},
		},
		{
			index: "idx_rate_changes_channel_changed",
			cols:  []string{"channel_id", "changed_at"},
			keep:  []string{"idx_rate_change_logs_channel_id", "idx_rate_change_logs_changed_at"},
		},
	}
	for _, tc := range cases {
		got := indexColumns(t, db, tc.index)
		if len(got) != len(tc.cols) {
			t.Fatalf("%s 列不符 got=%v want=%v", tc.index, got, tc.cols)
		}
		for i := range tc.cols {
			if got[i] != tc.cols[i] {
				t.Errorf("%s 第 %d 列 got=%s want=%s", tc.index, i, got[i], tc.cols[i])
			}
		}
		for _, keep := range tc.keep {
			if cols := indexColumns(t, db, keep); len(cols) == 0 {
				t.Errorf("原单列索引 %s 不应被移除", keep)
			}
		}
	}
}

// TestChannelTimeQueriesUseCompositeIndex 三个热查询（channel 过滤 + 时间倒序）
// 的查询计划应命中复合索引，避免先过滤再全量排序。
func TestChannelTimeQueriesUseCompositeIndex(t *testing.T) {
	db := openTestDB(t)

	now := time.Now()
	if err := db.Create(&BalanceSnapshot{ChannelID: 1, Balance: 1, SampledAt: now}).Error; err != nil {
		t.Fatalf("seed balance: %v", err)
	}
	if err := db.Create(&MonitorLog{ChannelID: 1, Job: "balance", Success: true, StartedAt: now, FinishedAt: now}).Error; err != nil {
		t.Fatalf("seed monitor log: %v", err)
	}
	if err := db.Create(&RateChangeLog{ChannelID: 1, ModelName: "m", NewRatio: 1, ChangedAt: now}).Error; err != nil {
		t.Fatalf("seed rate change: %v", err)
	}

	cases := []struct {
		name  string
		sql   string
		index string
	}{
		{
			// storage/rates.go BalanceHistory
			name:  "balance_history",
			sql:   "SELECT * FROM balance_snapshots WHERE channel_id = 1 ORDER BY sampled_at DESC LIMIT 100",
			index: "idx_balance_snapshots_channel_sampled",
		},
		{
			// storage/monitor_logs.go List
			name:  "monitor_logs_list",
			sql:   "SELECT * FROM monitor_logs WHERE channel_id = 1 ORDER BY started_at DESC LIMIT 100",
			index: "idx_monitor_logs_channel_started",
		},
		{
			// storage/rates.go ListChanges / ListChangesPage
			name:  "rate_changes_list",
			sql:   "SELECT * FROM rate_change_logs WHERE channel_id = 1 ORDER BY changed_at DESC LIMIT 50",
			index: "idx_rate_changes_channel_changed",
		},
	}
	for _, tc := range cases {
		var plans []struct{ Detail string }
		if err := db.Raw("EXPLAIN QUERY PLAN " + tc.sql).Scan(&plans).Error; err != nil {
			t.Fatalf("%s explain: %v", tc.name, err)
		}
		joined := ""
		for _, p := range plans {
			joined += p.Detail + "\n"
		}
		if !strings.Contains(joined, tc.index) {
			t.Errorf("%s 未命中复合索引 %s，计划：\n%s", tc.name, tc.index, joined)
		}
		// 复合索引已覆盖排序，不应再出现临时排序步骤
		if strings.Contains(joined, "USE TEMP B-TREE FOR ORDER BY") {
			t.Errorf("%s 仍需临时排序，计划：\n%s", tc.name, joined)
		}
	}
}
