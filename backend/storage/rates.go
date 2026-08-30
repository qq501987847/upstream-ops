package storage

import (
	"fmt"
	"time"

	"gorm.io/gorm"
)

type Rates struct{ db *gorm.DB }

func NewRates(db *gorm.DB) *Rates { return &Rates{db: db} }

var trendNow = time.Now
var trendLocation = loadTrendLocation()

func loadTrendLocation() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("Asia/Shanghai", 8*60*60)
	}
	return loc
}

// ListByChannel 返回渠道当前所有倍率快照。
func (r *Rates) ListByChannel(channelID uint) ([]RateSnapshot, error) {
	var list []RateSnapshot
	if err := r.db.Where("channel_id = ?", channelID).Order("model_name ASC").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

// ListByChannels 一次返回多个渠道的倍率快照，供首页渠道卡片批量拉取，避免逐卡 N+1。
func (r *Rates) ListByChannels(channelIDs []uint) ([]RateSnapshot, error) {
	if len(channelIDs) == 0 {
		return []RateSnapshot{}, nil
	}
	var list []RateSnapshot
	if err := r.db.Where("channel_id IN ?", channelIDs).Order("model_name ASC").Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (r *Rates) FindByID(id uint) (*RateSnapshot, error) {
	var item RateSnapshot
	if err := r.db.First(&item, id).Error; err != nil {
		return nil, err
	}
	return &item, nil
}

// Upsert 更新或插入倍率快照，返回此前的记录（若有），调用方据此判断是否变化。
// prev 是调用方已加载的现有快照（无则传 nil）：倍率扫描开始时已 ListByChannel
// 拿到全量旧值，这里直接复用，省去逐模型的 First 查询。
func (r *Rates) Upsert(snapshot *RateSnapshot, prev *RateSnapshot) (*RateSnapshot, error) {
	if prev == nil {
		snapshot.FirstSeenAt = snapshot.LastSeenAt
		if err := r.db.Create(snapshot).Error; err != nil {
			return nil, err
		}
		return nil, nil
	}
	old := *prev
	next := *prev
	next.Ratio = snapshot.Ratio
	next.CompletionRatio = snapshot.CompletionRatio
	next.RemoteGroupID = snapshot.RemoteGroupID
	next.Description = snapshot.Description
	next.Platforms = snapshot.Platforms
	next.LastSeenAt = snapshot.LastSeenAt
	if err := r.db.Save(&next).Error; err != nil {
		return nil, err
	}
	return &old, nil
}

func (r *Rates) AppendChange(log *RateChangeLog) error {
	if log.ChangedAt.IsZero() {
		log.ChangedAt = time.Now()
	}
	return r.db.Create(log).Error
}

// DeleteSnapshots 一次删除渠道下多个分组的倍率快照（分组在上游消失时调用）。
func (r *Rates) DeleteSnapshots(channelID uint, modelNames []string) error {
	if len(modelNames) == 0 {
		return nil
	}
	return r.db.Where("channel_id = ? AND model_name IN ?", channelID, modelNames).Delete(&RateSnapshot{}).Error
}

// ListChanges 倒序拉取倍率变化日志。channelID 为 0 表示不过滤。
func (r *Rates) ListChanges(channelID uint, limit int) ([]RateChangeLog, error) {
	if limit <= 0 {
		limit = 50
	}
	q := r.db.Model(&RateChangeLog{}).Order("changed_at DESC").Limit(limit)
	if channelID != 0 {
		q = q.Where("channel_id = ?", channelID)
	}
	var list []RateChangeLog
	if err := q.Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

// CountChangesToday 统计今日（趋势时区零点起）的倍率变化条数，供首页 KPI 使用。
func (r *Rates) CountChangesToday() (int64, error) {
	var n int64
	since := dayStart(trendNow())
	if err := r.db.Model(&RateChangeLog{}).Where("changed_at >= ?", since).Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

func (r *Rates) ListChangesPage(channelID uint, page, pageSize int) ([]RateChangeLog, int64, error) {
	if page < 1 {
		page = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}

	q := r.db.Model(&RateChangeLog{})
	if channelID != 0 {
		q = q.Where("channel_id = ?", channelID)
	}

	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	var list []RateChangeLog
	if err := q.Order("changed_at DESC").
		Offset((page - 1) * pageSize).
		Limit(pageSize).
		Find(&list).Error; err != nil {
		return nil, 0, err
	}
	return list, total, nil
}

func (r *Rates) AppendBalance(s *BalanceSnapshot) error {
	if s.SampledAt.IsZero() {
		s.SampledAt = time.Now()
	}
	return r.db.Create(s).Error
}

func (r *Rates) AppendCost(s *CostSnapshot) error {
	if s.SampledAt.IsZero() {
		s.SampledAt = time.Now()
	}
	return r.db.Create(s).Error
}

// DeleteBalanceSnapshotsBefore 删除 sampled_at < cutoff 的余额快照，返回删除行数。
func (r *Rates) DeleteBalanceSnapshotsBefore(cutoff time.Time) (int64, error) {
	res := r.db.Where("sampled_at < ?", cutoff).Delete(&BalanceSnapshot{})
	return res.RowsAffected, res.Error
}

// DeleteCostSnapshotsBefore 删除 sampled_at < cutoff 的消费快照，返回删除行数。
func (r *Rates) DeleteCostSnapshotsBefore(cutoff time.Time) (int64, error) {
	res := r.db.Where("sampled_at < ?", cutoff).Delete(&CostSnapshot{})
	return res.RowsAffected, res.Error
}

// BalanceHistory 倒序拉取余额历史。
func (r *Rates) BalanceHistory(channelID uint, limit int) ([]BalanceSnapshot, error) {
	if limit <= 0 {
		limit = 100
	}
	var list []BalanceSnapshot
	if err := r.db.
		Where("channel_id = ?", channelID).
		Order("sampled_at DESC").
		Limit(limit).
		Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

// DailyAggregate 一天的聚合余额（所有渠道之和）。
type DailyAggregate struct {
	Day     time.Time `json:"day"`
	Balance float64   `json:"balance"`
}

// DailyCostAggregate 一天的聚合消费（所有渠道之和）。
type DailyCostAggregate struct {
	Day  time.Time `json:"day"`
	Cost float64   `json:"cost"`
}

// trendDayRow 趋势聚合的 SQL 返回行：DayIdx 为趋势时区自然日序号（见 aggregateTrendRows）。
type trendDayRow struct {
	DayIdx int64
	Total  float64
}

// aggregateTrendRows 在 SQL 侧完成「每 (channel_id, 天) 取最后一条采样，再按天求和」的重活，
// 只返回 ~渠道数×天数 行；旧实现把窗口内全部快照行加载进 Go 内存再归并，
// 首页每 30s 轮询一次趋势时会反复整表物化，SQLite 单连接下还会串行化整个进程。
//
// 天的划分与旧 Go 实现严格一致：按 trendLocation（Asia/Shanghai，固定 +8、无夏令时）
// 的自然日分桶。SQLite 的 date() 默认按 UTC、'localtime' 又是服务器时区，均不等于趋势时区，
// 因此用「unix 秒 + 固定偏移」整除分桶：day_idx = (epoch + off) / 86400。
// strftime('%s', …) 与时区无关，能正确解析驱动写入的任意偏移文本（含纳秒小数），
// 且该表达式只出现在 SELECT / GROUP BY 中，不影响 WHERE sampled_at >= ? 走索引。
// 依赖 trendLocation 为固定偏移时区（Asia/Shanghai 自 1991 年起恒为 +8）。
//
// 「最后一条」用窗口函数取 sampled_at 最大的一行（并列时取 id 较大者），
// 与旧实现「按 sampled_at 升序遍历、后写覆盖先写」的取值一致，且并列时不会重复计数。
func (r *Rates) aggregateTrendRows(table, valueColumn string, since time.Time) ([]trendDayRow, error) {
	_, off := since.Zone()
	var dayExpr string
	if isSQLite(r.db) {
		dayExpr = fmt.Sprintf("(CAST(strftime('%%s', sampled_at) AS INTEGER) + %d) / 86400", off)
	} else {
		// MySQL（8.0+，窗口函数）：UNIX_TIMESTAMP 按会话时区解析 DATETIME，
		// 与驱动写入时区一致（默认配置）时得到正确 epoch。
		dayExpr = fmt.Sprintf("(UNIX_TIMESTAMP(sampled_at) + %d) DIV 86400", off)
	}
	query := fmt.Sprintf(`
		SELECT day_idx, SUM(val) AS total
		FROM (
			SELECT %s AS val, %s AS day_idx,
			       ROW_NUMBER() OVER (
			           PARTITION BY channel_id, %s
			           ORDER BY sampled_at DESC, id DESC
			       ) AS rn
			FROM %s
			WHERE sampled_at >= ?
		) t
		WHERE rn = 1
		GROUP BY day_idx`,
		valueColumn, dayExpr, dayExpr, table)
	var rows []trendDayRow
	if err := r.db.Raw(query, since).Scan(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// trendDayIdx 计算某时刻在趋势时区的自然日序号，与 aggregateTrendRows 的 SQL 表达式对应。
func trendDayIdx(t time.Time) int64 {
	_, off := t.Zone()
	return (t.Unix() + int64(off)) / 86400
}

// AggregateBalanceTrend 取最近 N 天的"日内最后一次余额"按渠道之和，作为总余额趋势。
//
// 实现：对每个 (channel_id, day) 取该天最后一次 BalanceSnapshot 的余额，再按 day 求和
// （重活在 SQL 里完成，见 aggregateTrendRows），然后补齐窗口内缺失的日期。
// 窗口内完全没有采样时返回空数组。
func (r *Rates) AggregateBalanceTrend(days int) ([]DailyAggregate, error) {
	if days <= 0 {
		days = 7
	}
	today := dayStart(trendNow())
	since := today.AddDate(0, 0, -(days - 1))

	rows, err := r.aggregateTrendRows((BalanceSnapshot{}).TableName(), "balance", since)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return []DailyAggregate{}, nil
	}

	byDay := make(map[int64]float64, len(rows))
	for _, row := range rows {
		byDay[row.DayIdx] = row.Total
	}

	out := make([]DailyAggregate, 0, days)
	for day := since; !day.After(today); day = day.AddDate(0, 0, 1) {
		out = append(out, DailyAggregate{Day: day, Balance: byDay[trendDayIdx(day)]})
	}
	return out, nil
}

// AggregateCostTrend 取最近 N 天的"日内最后一次今日消费"按渠道之和，作为总消费趋势。
func (r *Rates) AggregateCostTrend(days int) ([]DailyCostAggregate, error) {
	if days <= 0 {
		days = 7
	}
	today := dayStart(trendNow())
	since := today.AddDate(0, 0, -(days - 1))

	rows, err := r.aggregateTrendRows((CostSnapshot{}).TableName(), "today_cost", since)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return []DailyCostAggregate{}, nil
	}

	byDay := make(map[int64]float64, len(rows))
	for _, row := range rows {
		byDay[row.DayIdx] = row.Total
	}

	out := make([]DailyCostAggregate, 0, days)
	for day := since; !day.After(today); day = day.AddDate(0, 0, 1) {
		out = append(out, DailyCostAggregate{Day: day, Cost: byDay[trendDayIdx(day)]})
	}
	return out, nil
}

func dayStart(t time.Time) time.Time {
	local := t.In(trendLocation)
	y, m, d := local.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, trendLocation)
}

func dayKey(t time.Time) string {
	return t.Format("2006-01-02")
}
