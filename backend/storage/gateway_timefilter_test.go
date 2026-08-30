package storage

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// mustCreateUsageAt 按指定 created_at 插入一条用量日志，返回 id。
func mustCreateUsageAt(t *testing.T, db *gorm.DB, requestID string, attempt int, kind string, success bool, at time.Time) uint {
	t.Helper()
	row := GatewayUsageLog{
		RequestID:   requestID,
		Attempt:     attempt,
		AttemptKind: kind,
		Success:     success,
		CreatedAt:   at,
	}
	if row.AttemptKind == "" {
		row.AttemptKind = "primary"
	}
	if err := db.Create(&row).Error; err != nil {
		t.Fatalf("create usage log: %v", err)
	}
	return row.ID
}

// TestGatewayUsageCreatedAtStorageFormat 固化 glebarez 驱动下 created_at 的真实存储格式：
// 带偏移的本地文本 "2006-01-02 15:04:05.999999999-07:00"（偏移取写入值自身时区，
// 小数位截尾零）。sqliteTimeFloor 的文本比较正确性依赖该格式，格式变了此测试会先红。
func TestGatewayUsageCreatedAtStorageFormat(t *testing.T) {
	db := openTestDB(t)

	ts := time.Date(2026, 7, 14, 18, 40, 18, 123456789, time.Local)
	id := mustCreateUsageAt(t, db, "fmt-probe", 1, "", true, ts)

	var raw struct {
		Raw  string
		Type string
	}
	if err := db.Raw(
		"SELECT CAST(created_at AS TEXT) AS raw, typeof(created_at) AS type FROM gateway_usage_logs WHERE id = ?",
		id,
	).Scan(&raw).Error; err != nil {
		t.Fatalf("select raw: %v", err)
	}
	if raw.Type != "text" {
		t.Fatalf("created_at 应存为 text，实际 %q（raw=%q）", raw.Type, raw.Raw)
	}
	want := ts.Format("2006-01-02 15:04:05.999999999-07:00")
	if raw.Raw != want {
		t.Fatalf("存储格式与驱动写格式不一致：raw=%q want=%q", raw.Raw, want)
	}
	// strftime 能正确解析该格式（含小数秒与偏移），这是新旧谓词等价判定的前提
	var epoch int64
	if err := db.Raw(
		"SELECT CAST(strftime('%s', created_at) AS INTEGER) FROM gateway_usage_logs WHERE id = ?", id,
	).Scan(&epoch).Error; err != nil {
		t.Fatalf("strftime: %v", err)
	}
	if epoch != ts.Unix() {
		t.Fatalf("strftime epoch=%d, want %d", epoch, ts.Unix())
	}
}

// oldPredicateIDs 用旧的 strftime 谓词取 id 集合，作为等价性对照（oracle）。
func oldPredicateIDs(t *testing.T, db *gorm.DB, from, to, before *time.Time) map[uint]bool {
	t.Helper()
	q := db.Model(&GatewayUsageLog{})
	if from != nil {
		q = q.Where("CAST(strftime('%s', created_at) AS INTEGER) >= ?", from.Unix())
	}
	if to != nil {
		q = q.Where("CAST(strftime('%s', created_at) AS INTEGER) <= ?", to.Unix())
	}
	if before != nil {
		q = q.Where("CAST(strftime('%s', created_at) AS INTEGER) < ?", before.Unix())
	}
	var ids []uint
	if err := q.Pluck("id", &ids).Error; err != nil {
		t.Fatalf("old predicate query: %v", err)
	}
	set := make(map[uint]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

// newPredicateIDs 走生产代码 applyFilters 的新谓词取 id 集合。
func newPredicateIDs(t *testing.T, db *gorm.DB, q GatewayUsageQuery) map[uint]bool {
	t.Helper()
	repo := NewGatewayUsageLogs(db)
	var ids []uint
	if err := repo.applyFilters(db.Model(&GatewayUsageLog{}), q).Pluck("id", &ids).Error; err != nil {
		t.Fatalf("new predicate query: %v", err)
	}
	set := make(map[uint]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

func assertSameIDSet(t *testing.T, name string, oldSet, newSet map[uint]bool) {
	t.Helper()
	for id := range oldSet {
		if !newSet[id] {
			t.Errorf("%s: 旧谓词包含 id=%d 但新谓词丢失", name, id)
		}
	}
	for id := range newSet {
		if !oldSet[id] {
			t.Errorf("%s: 新谓词多选了 id=%d", name, id)
		}
	}
}

// TestGatewayUsageTimeFilterEquivalence 新旧时间谓词逐行等价：
// 在 From/To 边界前后（含同秒亚秒、整秒、跨秒）铺行，断言两种谓词选出的行完全一致。
func TestGatewayUsageTimeFilterEquivalence(t *testing.T) {
	db := openTestDB(t)

	// 注意：亚秒偏移刻意与整秒边界保持 ≥1ms 距离——SQLite 解析小数秒只有毫秒精度
	// 且会四舍五入，贴界 <1ms 的行旧谓词会被舍入进下一秒（见
	// TestGatewayUsageTimeFilterSubMillisecondBoundary），排除该已知舍入差后新旧完全等价。
	base := time.Date(2026, 7, 20, 12, 0, 0, 0, time.Local)
	offsets := []time.Duration{
		-2 * time.Second,
		-time.Second,
		-500 * time.Millisecond, // 边界前一秒的亚秒
		-2 * time.Millisecond,
		0,
		100 * time.Millisecond, // 与边界同秒、早于边界纳秒值：旧谓词按秒取整仍包含
		700 * time.Millisecond,
		time.Second,
		time.Second + 300*time.Millisecond,
		2 * time.Second,
		time.Hour,
	}
	for i, d := range offsets {
		mustCreateUsageAt(t, db, fmt.Sprintf("eq-%d", i), 1, "", true, base.Add(d))
	}

	// 边界取带纳秒的时间（真实调用里 time.Now()、前端 toISOString 都带亚秒）
	from := base.Add(500 * time.Millisecond)
	to := base.Add(time.Second + 500*time.Millisecond)
	// 前端 from/to 以 UTC 时区传入（JS toISOString），驱动会按参数自身时区写偏移文本，
	// 用 UTC 参数验证 sqliteTimeFloor 的本地时区归一是否生效
	fromUTC := from.UTC()
	toUTC := to.UTC()

	cases := []struct {
		name     string
		from, to *time.Time
	}{
		{"仅From", &from, nil},
		{"仅To", nil, &to},
		{"From+To", &from, &to},
		{"UTC参数From+To", &fromUTC, &toUTC},
		{"整秒边界", &base, nil},
	}
	for _, tc := range cases {
		oldSet := oldPredicateIDs(t, db, tc.from, tc.to, nil)
		newSet := newPredicateIDs(t, db, GatewayUsageQuery{From: tc.from, To: tc.to})
		if len(oldSet) == 0 {
			t.Fatalf("%s: 旧谓词选中 0 行，测试数据无效", tc.name)
		}
		assertSameIDSet(t, tc.name, oldSet, newSet)
	}
}

// TestGatewayUsageTimeFilterSubMillisecondBoundary 固化新旧谓词唯一的已知差异：
// SQLite 解析小数秒仅毫秒精度且四舍五入，旧谓词（strftime）会把贴界 <1ms 的行
// 舍入进下一秒（如 11:59:59.999999999 被当作 12:00:00，相对真实时刻是错的）；
// 新谓词按存储文本纳秒精确比较，把该行留在它真实所属的秒内。这是刻意的精度修正。
func TestGatewayUsageTimeFilterSubMillisecondBoundary(t *testing.T) {
	db := openTestDB(t)

	boundary := time.Date(2026, 7, 20, 12, 0, 0, 0, time.Local)
	id := mustCreateUsageAt(t, db, "subms", 1, "", true, boundary.Add(-time.Nanosecond))

	// 旧谓词：SQLite 把 .999999999 舍成下一秒 → 误包含
	var oldEpoch int64
	if err := db.Raw(
		"SELECT CAST(strftime('%s', created_at) AS INTEGER) FROM gateway_usage_logs WHERE id = ?", id,
	).Scan(&oldEpoch).Error; err != nil {
		t.Fatalf("strftime: %v", err)
	}
	if oldEpoch != boundary.Unix() {
		t.Skipf("此 SQLite 版本未发生毫秒舍入（epoch=%d），跳过差异断言", oldEpoch)
	}

	newSet := newPredicateIDs(t, db, GatewayUsageQuery{From: &boundary})
	if newSet[id] {
		t.Fatalf("新谓词不应包含真实时刻早于边界的行 id=%d", id)
	}
	oldSet := oldPredicateIDs(t, db, &boundary, nil, nil)
	if !oldSet[id] {
		t.Fatalf("预期旧谓词因舍入误包含 id=%d（用于说明差异），实际未包含", id)
	}
}

// TestGatewayUsageCountDeleteBeforeEquivalence CountBefore/DeleteBefore 与旧谓词等价。
func TestGatewayUsageCountDeleteBeforeEquivalence(t *testing.T) {
	db := openTestDB(t)
	repo := NewGatewayUsageLogs(db)

	base := time.Date(2026, 7, 20, 12, 0, 0, 0, time.Local)
	for i, d := range []time.Duration{
		-time.Second, -2 * time.Millisecond, 0,
		400 * time.Millisecond, // 与边界同秒：旧「秒取整 <」不删
		time.Second,
	} {
		mustCreateUsageAt(t, db, fmt.Sprintf("del-%d", i), 1, "", true, base.Add(d))
	}

	before := base.Add(600 * time.Millisecond) // 带亚秒的删除边界
	oldSet := oldPredicateIDs(t, db, nil, nil, &before)

	n, err := repo.CountBefore(before)
	if err != nil {
		t.Fatalf("CountBefore: %v", err)
	}
	if n != int64(len(oldSet)) {
		t.Fatalf("CountBefore=%d, 旧谓词=%d", n, len(oldSet))
	}

	deleted, err := repo.DeleteBefore(before)
	if err != nil {
		t.Fatalf("DeleteBefore: %v", err)
	}
	if deleted != int64(len(oldSet)) {
		t.Fatalf("DeleteBefore 删除 %d 行, 旧谓词应删 %d 行", deleted, len(oldSet))
	}
	var remain []uint
	if err := db.Model(&GatewayUsageLog{}).Pluck("id", &remain).Error; err != nil {
		t.Fatalf("pluck remain: %v", err)
	}
	for _, id := range remain {
		if oldSet[id] {
			t.Errorf("id=%d 按旧谓词应被删除但仍存在", id)
		}
	}
}

// TestGatewayUsageTimeFilterUsesIndex 新谓词的真实生成 SQL 走 created_at 索引范围查找
// （SEARCH），而旧写法只能全索引扫描（SCAN）。SQLite 单连接模式下这决定了 30s 轮询
// 是否会串行拖住整个进程。
func TestGatewayUsageTimeFilterUsesIndex(t *testing.T) {
	db := openTestDB(t)
	repo := NewGatewayUsageLogs(db)
	mustCreateUsageAt(t, db, "plan-1", 1, "", true, time.Now())

	from := time.Now().Add(-5 * time.Minute)
	q := GatewayUsageQuery{From: &from}

	// DryRun 拿到生产代码真实生成的 SQL 与参数
	tx := repo.applyFilters(
		db.Session(&gorm.Session{DryRun: true}).Model(&GatewayUsageLog{}), q,
	).Find(&[]GatewayUsageLog{})
	if tx.Error != nil {
		t.Fatalf("dry run: %v", tx.Error)
	}
	sql := tx.Statement.SQL.String()

	var plans []struct{ Detail string }
	if err := db.Raw("EXPLAIN QUERY PLAN "+sql, tx.Statement.Vars...).Scan(&plans).Error; err != nil {
		t.Fatalf("explain: %v", err)
	}
	joined := ""
	for _, p := range plans {
		joined += p.Detail + "\n"
	}
	if !strings.Contains(joined, "SEARCH") || !strings.Contains(joined, "created_at") {
		t.Fatalf("期望走 created_at 索引范围查找（SEARCH …created_at…），实际计划：\n%s", joined)
	}
	if strings.Contains(joined, "SCAN gateway_usage_logs") {
		t.Fatalf("不应出现对 gateway_usage_logs 的全表/全索引 SCAN：\n%s", joined)
	}
}

// TestGatewayUsageMultiFilterWindowed result=multi* 内层子查询带时间窗后的行为：
//   - 窗口内完整的重试链仍被识别；
//   - 单次请求不被识别；
//   - 跨窗链路：窗口内含 attempt>1（或 retry/failover）行时仍可识别，
//     窗口内只剩首个 primary 行时不再识别（文档化的边界语义）。
func TestGatewayUsageMultiFilterWindowed(t *testing.T) {
	db := openTestDB(t)
	repo := NewGatewayUsageLogs(db)

	base := time.Date(2026, 7, 20, 12, 0, 0, 0, time.Local)
	from := base
	to := base.Add(time.Hour)

	// chain-in: 两次尝试都在窗口内 → multi
	mustCreateUsageAt(t, db, "chain-in", 1, "primary", false, base.Add(time.Minute))
	mustCreateUsageAt(t, db, "chain-in", 2, "retry", true, base.Add(2*time.Minute))
	// single: 窗口内单次成功 → 非 multi
	mustCreateUsageAt(t, db, "single", 1, "primary", true, base.Add(3*time.Minute))
	// chain-head-out: attempt1 在窗口前，attempt2（retry）在窗口内 → 凭 MAX(attempt)>1 仍识别
	mustCreateUsageAt(t, db, "chain-head-out", 1, "primary", false, base.Add(-time.Minute))
	mustCreateUsageAt(t, db, "chain-head-out", 2, "retry", true, base.Add(time.Minute))
	// chain-tail-out: attempt1 在窗口内，attempt2 在窗口后 → 窗口内只剩 primary 单行，不识别
	mustCreateUsageAt(t, db, "chain-tail-out", 1, "primary", false, base.Add(30*time.Minute))
	mustCreateUsageAt(t, db, "chain-tail-out", 2, "retry", true, to.Add(30*time.Minute))
	// chain-out: 整条链在窗口外 → 外层时间过滤本就排除
	mustCreateUsageAt(t, db, "chain-out", 1, "primary", false, to.Add(time.Hour))
	mustCreateUsageAt(t, db, "chain-out", 2, "retry", true, to.Add(2*time.Hour))

	page, err := repo.List(GatewayUsageQuery{ResultMode: "multi", From: &from, To: &to, PageSize: 100})
	if err != nil {
		t.Fatalf("list multi: %v", err)
	}
	got := map[string]int{}
	for _, item := range page.Items {
		got[item.RequestID]++
	}
	want := map[string]int{"chain-in": 2, "chain-head-out": 1}
	if len(got) != len(want) {
		t.Fatalf("multi 结果集不符：got=%v want=%v", got, want)
	}
	for rid, n := range want {
		if got[rid] != n {
			t.Errorf("request_id=%s 期望 %d 行, 实际 %d（got=%v）", rid, n, got[rid], got)
		}
	}

	// 无时间窗时行为与旧实现一致：所有含多次尝试的链路（含窗口外）都识别
	pageAll, err := repo.List(GatewayUsageQuery{ResultMode: "multi", PageSize: 100})
	if err != nil {
		t.Fatalf("list multi all: %v", err)
	}
	gotAll := map[string]int{}
	for _, item := range pageAll.Items {
		gotAll[item.RequestID]++
	}
	wantAll := map[string]int{"chain-in": 2, "chain-head-out": 2, "chain-tail-out": 2, "chain-out": 2}
	if len(gotAll) != len(wantAll) {
		t.Fatalf("无窗口 multi 结果集不符：got=%v want=%v", gotAll, wantAll)
	}
	for rid, n := range wantAll {
		if gotAll[rid] != n {
			t.Errorf("无窗口 request_id=%s 期望 %d 行, 实际 %d", rid, n, gotAll[rid])
		}
	}

	// multi_success / multi_fail 在时间窗内同样生效
	okPage, err := repo.List(GatewayUsageQuery{ResultMode: "multi_success", From: &from, To: &to, PageSize: 100})
	if err != nil {
		t.Fatalf("list multi_success: %v", err)
	}
	for _, item := range okPage.Items {
		if item.RequestID != "chain-in" && item.RequestID != "chain-head-out" {
			t.Errorf("multi_success 不应包含 %s", item.RequestID)
		}
	}
	failPage, err := repo.List(GatewayUsageQuery{ResultMode: "multi_fail", From: &from, To: &to, PageSize: 100})
	if err != nil {
		t.Fatalf("list multi_fail: %v", err)
	}
	// chain-in 窗口内含成功行、chain-head-out 窗口内 retry 成功 → multi_fail 应为空
	if len(failPage.Items) != 0 {
		t.Errorf("multi_fail 应为空, 实际 %d 行", len(failPage.Items))
	}
}
