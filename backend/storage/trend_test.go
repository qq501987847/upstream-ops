package storage

import (
	"math"
	"testing"
	"time"

	"gorm.io/gorm"
)

// ---- 旧实现原样移植，作为 oracle ----
// 与重写前的 AggregateBalanceTrend / AggregateCostTrend 逐行相同：
// 把窗口内全部快照拉进内存，按 (channel, 趋势时区自然日) 取最后一条，再按天求和。

func oracleBalanceTrend(t *testing.T, db *gorm.DB, days int) []DailyAggregate {
	t.Helper()
	if days <= 0 {
		days = 7
	}
	today := dayStart(trendNow())
	since := today.AddDate(0, 0, -(days - 1))

	var snapshots []BalanceSnapshot
	if err := db.
		Where("sampled_at >= ?", since).
		Order("sampled_at ASC").
		Find(&snapshots).Error; err != nil {
		t.Fatalf("oracle load: %v", err)
	}
	if len(snapshots) == 0 {
		return []DailyAggregate{}
	}

	type key struct {
		ChannelID uint
		Day       time.Time
	}
	latest := make(map[key]BalanceSnapshot, len(snapshots))
	for _, snapshot := range snapshots {
		day := dayStart(snapshot.SampledAt)
		latest[key{ChannelID: snapshot.ChannelID, Day: day}] = snapshot
	}
	byDay := make(map[string]float64, days)
	for _, snapshot := range latest {
		day := dayStart(snapshot.SampledAt)
		byDay[dayKey(day)] += snapshot.Balance
	}
	out := make([]DailyAggregate, 0, days)
	for day := since; !day.After(today); day = day.AddDate(0, 0, 1) {
		out = append(out, DailyAggregate{Day: day, Balance: byDay[dayKey(day)]})
	}
	return out
}

func oracleCostTrend(t *testing.T, db *gorm.DB, days int) []DailyCostAggregate {
	t.Helper()
	if days <= 0 {
		days = 7
	}
	today := dayStart(trendNow())
	since := today.AddDate(0, 0, -(days - 1))

	var snapshots []CostSnapshot
	if err := db.
		Where("sampled_at >= ?", since).
		Order("sampled_at ASC").
		Find(&snapshots).Error; err != nil {
		t.Fatalf("oracle load: %v", err)
	}
	if len(snapshots) == 0 {
		return []DailyCostAggregate{}
	}

	type key struct {
		ChannelID uint
		Day       time.Time
	}
	latest := make(map[key]CostSnapshot, len(snapshots))
	for _, snapshot := range snapshots {
		day := dayStart(snapshot.SampledAt)
		latest[key{ChannelID: snapshot.ChannelID, Day: day}] = snapshot
	}
	byDay := make(map[string]float64, days)
	for _, snapshot := range latest {
		day := dayStart(snapshot.SampledAt)
		byDay[dayKey(day)] += snapshot.TodayCost
	}
	out := make([]DailyCostAggregate, 0, days)
	for day := since; !day.After(today); day = day.AddDate(0, 0, 1) {
		out = append(out, DailyCostAggregate{Day: day, Cost: byDay[dayKey(day)]})
	}
	return out
}

// withTrendNow 固定趋势“现在”，测试结束后还原。
func withTrendNow(t *testing.T, fixed time.Time) {
	t.Helper()
	old := trendNow
	trendNow = func() time.Time { return fixed }
	t.Cleanup(func() { trendNow = old })
}

func approxEqual(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// TestAggregateBalanceTrendMatchesOracle 新的 SQL 聚合与旧 Go 实现逐日一致：
// 多渠道、多天、含贴近趋势时区午夜的采样、同日多条采样、窗口外采样、
// 以 UTC 时区写入的采样（存储文本偏移不同）、以及 sampled_at 完全并列的行。
func TestAggregateBalanceTrendMatchesOracle(t *testing.T) {
	db := openTestDB(t)
	rates := NewRates(db)

	now := time.Date(2026, 7, 26, 15, 30, 0, 0, trendLocation)
	withTrendNow(t, now)
	day0 := dayStart(now) // 2026-07-26 00:00 +08

	seed := func(ch uint, at time.Time, balance float64) {
		t.Helper()
		if err := rates.AppendBalance(&BalanceSnapshot{ChannelID: ch, Balance: balance, SampledAt: at}); err != nil {
			t.Fatalf("seed balance: %v", err)
		}
	}

	// ch1：每天多条，取「最后一条」
	seed(1, day0.AddDate(0, 0, -4).Add(9*time.Hour), 100)
	seed(1, day0.AddDate(0, 0, -4).Add(21*time.Hour), 90) // 当天最后 → 90
	// 贴近午夜：23:59:59.5 归当天，次日 00:00:00.5 归次日
	seed(1, day0.AddDate(0, 0, -3).Add(24*time.Hour-500*time.Millisecond), 80)
	seed(1, day0.AddDate(0, 0, -2).Add(500*time.Millisecond), 70)
	seed(1, day0.AddDate(0, 0, -2).Add(10*time.Hour), 60)
	// 窗口外（更早）：不参与
	seed(1, day0.AddDate(0, 0, -10), 999)
	// ch2 正好落在窗口起点（since，即 day-4 零点）上：参与
	seed(2, day0.AddDate(0, 0, -4), 40)
	// ch2：以 UTC 时区值写入（存储文本为 +00:00 偏移），换算回上海时间应正确归日
	//   2026-07-23 15:59:59.9 UTC = 2026-07-23 23:59:59.9 +08 → 归 07-23
	seed(2, time.Date(2026, 7, 23, 15, 59, 59, 900000000, time.UTC), 41)
	//   2026-07-23 16:00:00.1 UTC = 2026-07-24 00:00:00.1 +08 → 归 07-24
	seed(2, time.Date(2026, 7, 23, 16, 0, 0, 100000000, time.UTC), 42)
	// ch2 今天
	seed(2, day0.Add(12*time.Hour), 43)
	// ch3：sampled_at 完全并列的两行（余额相同），验证不会重复计数
	tie := day0.AddDate(0, 0, -1).Add(8 * time.Hour)
	seed(3, tie, 55)
	seed(3, tie, 55)

	const days = 5
	want := oracleBalanceTrend(t, db, days)
	got, err := rates.AggregateBalanceTrend(days)
	if err != nil {
		t.Fatalf("AggregateBalanceTrend: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("长度不符 got=%d want=%d", len(got), len(want))
	}
	for i := range want {
		if !got[i].Day.Equal(want[i].Day) || dayKey(got[i].Day) != dayKey(want[i].Day) {
			t.Errorf("第 %d 天日期不符 got=%v want=%v", i, got[i].Day, want[i].Day)
		}
		if !approxEqual(got[i].Balance, want[i].Balance) {
			t.Errorf("%s 余额不符 got=%v want=%v", dayKey(want[i].Day), got[i].Balance, want[i].Balance)
		}
	}

	// 手工对账几个关键日，防止 oracle 与实现同错：
	// day-4: ch1 当天最后一条 90 + ch2 落在 since 零点的 40 ⇒ 130
	// day-3: ch1 23:59:59.5 → 80；ch2 UTC 写入 23:59:59.9 → 41 ⇒ 121
	// day-2: ch1 最后一条 60；ch2 UTC 写入 00:00:00.1 → 42 ⇒ 102
	// day-1: ch3 并列两行只记一次 ⇒ 55
	// day-0: ch2 → 43
	hand := []float64{130, 121, 102, 55, 43}
	for i, v := range hand {
		if !approxEqual(got[i].Balance, v) {
			t.Errorf("手工对账 %s got=%v want=%v", dayKey(got[i].Day), got[i].Balance, v)
		}
	}
}

// TestAggregateCostTrendMatchesOracle 消费趋势与旧实现一致（含午夜边界与空日）。
func TestAggregateCostTrendMatchesOracle(t *testing.T) {
	db := openTestDB(t)
	rates := NewRates(db)

	now := time.Date(2026, 7, 26, 9, 0, 0, 0, trendLocation)
	withTrendNow(t, now)
	day0 := dayStart(now)

	seed := func(ch uint, at time.Time, cost float64) {
		t.Helper()
		if err := rates.AppendCost(&CostSnapshot{ChannelID: ch, TodayCost: cost, SampledAt: at}); err != nil {
			t.Fatalf("seed cost: %v", err)
		}
	}
	seed(1, day0.AddDate(0, 0, -2).Add(23*time.Hour+59*time.Minute+59*time.Second), 3.5)
	seed(1, day0.AddDate(0, 0, -1).Add(time.Second), 0.25)
	seed(1, day0.AddDate(0, 0, -1).Add(20*time.Hour), 7.75) // 当天最后
	seed(2, day0.AddDate(0, 0, -1).Add(6*time.Hour), 1.5)
	// day-3、day0 无数据 → 补 0

	const days = 4
	want := oracleCostTrend(t, db, days)
	got, err := rates.AggregateCostTrend(days)
	if err != nil {
		t.Fatalf("AggregateCostTrend: %v", err)
	}
	if len(got) != days || len(want) != days {
		t.Fatalf("长度不符 got=%d want=%d", len(got), len(want))
	}
	for i := range want {
		if !got[i].Day.Equal(want[i].Day) {
			t.Errorf("第 %d 天日期不符 got=%v want=%v", i, got[i].Day, want[i].Day)
		}
		if !approxEqual(got[i].Cost, want[i].Cost) {
			t.Errorf("%s 消费不符 got=%v want=%v", dayKey(want[i].Day), got[i].Cost, want[i].Cost)
		}
	}
	hand := []float64{0, 3.5, 9.25, 0}
	for i, v := range hand {
		if !approxEqual(got[i].Cost, v) {
			t.Errorf("手工对账 %s got=%v want=%v", dayKey(got[i].Day), got[i].Cost, v)
		}
	}
}

// TestAggregateTrendEmptyWindow 窗口内无采样时返回空数组（与旧实现一致）。
func TestAggregateTrendEmptyWindow(t *testing.T) {
	db := openTestDB(t)
	rates := NewRates(db)

	now := time.Date(2026, 7, 26, 9, 0, 0, 0, trendLocation)
	withTrendNow(t, now)

	// 只有窗口外的旧数据
	if err := rates.AppendBalance(&BalanceSnapshot{
		ChannelID: 1, Balance: 5, SampledAt: dayStart(now).AddDate(0, 0, -30),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	got, err := rates.AggregateBalanceTrend(7)
	if err != nil {
		t.Fatalf("AggregateBalanceTrend: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("期望空数组, got=%v", got)
	}
	gotCost, err := rates.AggregateCostTrend(7)
	if err != nil {
		t.Fatalf("AggregateCostTrend: %v", err)
	}
	if gotCost == nil || len(gotCost) != 0 {
		t.Fatalf("期望空数组, got=%v", gotCost)
	}
}
