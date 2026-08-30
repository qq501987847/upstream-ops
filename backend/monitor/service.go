// Package monitor 周期性扫描渠道，采集余额 / 倍率并写入快照、变化日志和通知。
package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bejix/upstream-ops/backend/captcha"
	"github.com/bejix/upstream-ops/backend/channel"
	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/bejix/upstream-ops/backend/notify"
	"github.com/bejix/upstream-ops/backend/progress"
	"github.com/bejix/upstream-ops/backend/storage"
)

// perChannelScanTimeout 单个渠道的扫描超时。
// 验证码浏览器引导单次最长约 155s（captcha/bootstrap.go：默认 120s 超时 + 35s 余量），
// 超时必须明显高于该值，这里取 3 分钟。
const perChannelScanTimeout = 3 * time.Minute

var automaticScanBackoffSteps = [...]time.Duration{
	2 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
}

// Service 监控扫描服务。
type Service struct {
	channels      *storage.Channels
	announcements *storage.UpstreamAnnouncements
	rates         *storage.Rates
	monitorLogs   *storage.MonitorLogs
	channelSvc    *channel.Service
	dispatcher    *notify.Dispatcher
	log           *slog.Logger
	failureMu     sync.Mutex
	failureStreak map[monitorFailureKey]int
	autoBackoffMu sync.Mutex
	autoBackoff   map[autoScanKey]autoScanBackoff
	now           func() time.Time
}

type monitorFailureKey struct {
	channelID uint
	subject   string
}

type autoScanKey struct {
	channelID uint
	job       storage.MonitorJob
}

type autoScanBackoff struct {
	failures   int
	retryAfter time.Time
}

func NewService(
	channels *storage.Channels,
	announcements *storage.UpstreamAnnouncements,
	rates *storage.Rates,
	monitorLogs *storage.MonitorLogs,
	channelSvc *channel.Service,
	dispatcher *notify.Dispatcher,
	log *slog.Logger,
) *Service {
	return &Service{
		channels:      channels,
		announcements: announcements,
		rates:         rates,
		monitorLogs:   monitorLogs,
		channelSvc:    channelSvc,
		dispatcher:    dispatcher,
		log:           log,
		failureStreak: make(map[monitorFailureKey]int),
		autoBackoff:   make(map[autoScanKey]autoScanBackoff),
		now:           time.Now,
	}
}

// ScanAllBalances 扫描所有启用监控的渠道余额。单个失败不影响其他。
// workers 来自 scheduler.concurrency 配置：<= 1 保持严格串行，> 1 时并行扫描。
func (s *Service) ScanAllBalances(ctx context.Context, workers int) {
	list, err := s.channels.ListMonitorEnabled()
	if err != nil {
		s.log.Error("list channels", "err", err)
		return
	}
	s.scanChannels(ctx, list, workers, "余额扫描预算耗尽，跳过剩余渠道", storage.MonitorJobBalance, func(cctx context.Context, c *storage.Channel) error {
		if err := s.RefreshBalance(cctx, c); err != nil {
			// 浏览器忙属跳过而非失败：notifyError 已记过一条跳过日志，这里不再按失败留痕。
			if !isBrowserBusy(err) {
				s.log.Warn("refresh balance failed", "channel", c.Name, "err", err)
			}
			return err
		}
		if err := s.CheckSubscriptionUsageAlerts(cctx, c); err != nil {
			if !isBrowserBusy(err) {
				s.log.Warn("check subscription usage failed", "channel", c.Name, "err", err)
			}
		}
		return nil
	})
}

// ScanAllRates 扫描所有启用监控的渠道倍率。
// workers 来自 scheduler.concurrency 配置：<= 1 保持严格串行，> 1 时并行扫描。
// 返回本轮发生倍率数值变化或分组增减的渠道 ID，供上游同步「有变化才 Apply」。
func (s *Service) ScanAllRates(ctx context.Context, workers int) []uint {
	list, err := s.channels.ListMonitorEnabled()
	if err != nil {
		s.log.Error("list channels", "err", err)
		return nil
	}
	var (
		mu      sync.Mutex
		changed []uint
	)
	s.scanChannels(ctx, list, workers, "倍率扫描预算耗尽，跳过剩余渠道", storage.MonitorJobRates, func(cctx context.Context, c *storage.Channel) error {
		rateChanged, err := s.refreshRates(cctx, c)
		if err != nil {
			// 浏览器忙属跳过而非失败：notifyError 已记过一条跳过日志，这里不再按失败留痕。
			if !isBrowserBusy(err) {
				s.log.Warn("refresh rates failed", "channel", c.Name, "err", err)
			}
			return err
		}
		if rateChanged {
			mu.Lock()
			changed = append(changed, c.ID)
			mu.Unlock()
		}
		return nil
	})
	return changed
}

// scanChannels 逐渠道执行扫描任务，统一承载预算早停与单渠道超时：
//
//   - workers <= 1：保持原有严格串行行为（顺序、预算早停、单渠道 3 分钟超时完全不变）。
//   - workers > 1：用大小为 workers 的信号量并行扫描；总预算耗尽时"提前收手"
//     指停止投放新渠道，已在扫描中的渠道按各自的单渠道超时 / 父 ctx 自行结束。
//     未开始扫描的渠道不算失败，只记一条汇总日志，避免逐渠道误报。
//
// 并发安全依据：connector.For 每次返回全新实例；notify.Dispatcher / progress /
// storage 仓储（SQLite 单连接串行）均可并发调用；failureStreak 由 failureMu 保护；
// 浏览器渠道会在 captcha 全局浏览器锁上排队，属预期行为；排队期间 ctx 到期
// 返回 captcha.ErrBrowserBusy，按「跳过」处理而不是渠道故障（见 isBrowserBusy）。
func (s *Service) scanChannels(ctx context.Context, list []storage.Channel, workers int, budgetMsg string, job storage.MonitorJob, scan func(ctx context.Context, c *storage.Channel) error) {
	runOne := func(c *storage.Channel) {
		if retryAfter, skip := s.automaticScanCoolingDown(c.ID); skip {
			s.log.Debug("automatic channel scan cooling down", "channel", c.Name, "job", job, "retryAfter", retryAfter)
			return
		}
		// 单渠道超时：避免个别慢渠道吃光整个扫描预算，连累后续渠道。
		cctx, cancel := context.WithTimeout(ctx, perChannelScanTimeout)
		defer cancel()
		err := scan(cctx, c)
		s.recordAutomaticScanResult(c.ID, job, err)
	}

	if workers <= 1 {
		for i := range list {
			// 总预算耗尽时立即收手：未开始扫描的渠道不算失败，只记一条汇总日志，
			// 避免为每个渠道写失败日志并触发一连串误报通知。
			if ctx.Err() != nil {
				s.log.Warn(budgetMsg, "skipped", len(list)-i, "total", len(list))
				break
			}
			c := list[i]
			runOne(&c)
		}
		return
	}

	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
launch:
	for i := range list {
		// 预算耗尽：停止投放新渠道，已投放的由 wg 收尾。
		if ctx.Err() != nil {
			s.log.Warn(budgetMsg, "skipped", len(list)-i, "total", len(list))
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			// 等待空闲 worker 期间预算耗尽，同样只停止投放。
			s.log.Warn(budgetMsg, "skipped", len(list)-i, "total", len(list))
			break launch
		}
		c := list[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			runOne(&c)
		}()
	}
	wg.Wait()
}

// automaticScanCoolingDown 以渠道为断路器边界：余额或倍率任一任务仍在冷却时，
// 该渠道的所有自动扫描都暂缓，避免两个 cron 交替校验会话/重新登录。
// 手动 RefreshBalance / RefreshRates 不经过 scanChannels，因此始终可以立即探测恢复。
func (s *Service) automaticScanCoolingDown(channelID uint) (time.Time, bool) {
	now := s.currentTime()
	s.autoBackoffMu.Lock()
	defer s.autoBackoffMu.Unlock()
	for key, state := range s.autoBackoff {
		if key.channelID == channelID && now.Before(state.retryAfter) {
			return state.retryAfter, true
		}
	}
	return time.Time{}, false
}

func (s *Service) recordAutomaticScanResult(channelID uint, job storage.MonitorJob, scanErr error) {
	if isBrowserBusy(scanErr) {
		return
	}
	key := autoScanKey{channelID: channelID, job: job}
	s.autoBackoffMu.Lock()
	defer s.autoBackoffMu.Unlock()
	if s.autoBackoff == nil {
		s.autoBackoff = make(map[autoScanKey]autoScanBackoff)
	}
	if scanErr == nil {
		delete(s.autoBackoff, key)
		return
	}
	state := s.autoBackoff[key]
	state.failures++
	step := state.failures - 1
	if step >= len(automaticScanBackoffSteps) {
		step = len(automaticScanBackoffSteps) - 1
	}
	state.retryAfter = s.currentTime().Add(automaticScanBackoffSteps[step])
	s.autoBackoff[key] = state
}

func (s *Service) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// RefreshBalance 单个渠道余额刷新，可被 API 手动触发。
func (s *Service) RefreshBalance(ctx context.Context, c *storage.Channel) error {
	resolved, conn, session, cleanup, err := s.prepare(ctx, c)
	if err != nil {
		s.notifyError(ctx, c, storage.EventLoginFailed, "登录失败", err)
		return err
	}
	defer cleanup()
	s.resetFailure(c.ID, "登录失败")

	progress.Start(ctx, progress.StageBalance, "拉取余额…")
	started := time.Now()
	res, err := conn.GetBalance(ctx, resolved, session)
	finished := time.Now()
	// 落库失败不阻断采集流程，但必须留痕，否则监控历史悄悄断档难以排查。
	// 浏览器忙导致的跳过除外：渠道本轮实际未执行，记失败日志会造成误报。
	if apErr := appendUnlessBrowserBusy(s.monitorLogs, err, &storage.MonitorLog{
		ChannelID:    c.ID,
		Job:          storage.MonitorJobBalance,
		Success:      err == nil,
		ErrorMessage: errString(err),
		StartedAt:    started,
		FinishedAt:   finished,
	}); apErr != nil {
		s.log.Warn("append monitor log failed", "channel", c.Name, "job", storage.MonitorJobBalance, "err", apErr)
	}
	if err != nil {
		progress.Fail(ctx, progress.StageBalance, err.Error())
		s.notifyError(ctx, c, storage.EventMonitorFailed, "余额采集失败", err)
		return err
	}
	s.resetFailure(c.ID, "余额采集失败")

	sampledAt := res.SampledAt
	if sampledAt.IsZero() {
		sampledAt = time.Now()
	}
	if err := s.channels.UpdateBalance(c.ID, res.Balance, &sampledAt, ""); err != nil {
		return err
	}
	if apErr := s.rates.AppendBalance(&storage.BalanceSnapshot{
		ChannelID: c.ID,
		Balance:   res.Balance,
		SampledAt: sampledAt,
	}); apErr != nil {
		s.log.Warn("append balance snapshot failed", "channel", c.Name, "err", apErr)
	}
	progress.OK(ctx, progress.StageBalance, fmt.Sprintf("当前余额 %.4f", res.Balance),
		map[string]any{"balance": res.Balance})

	progress.Start(ctx, progress.StageCost, "拉取消费…")
	costRes, err := conn.GetCosts(ctx, resolved, session)
	if err != nil {
		progress.Fail(ctx, progress.StageCost, err.Error())
		s.notifyError(ctx, c, storage.EventMonitorFailed, "消费采集失败", err)
		return err
	}
	s.resetFailure(c.ID, "消费采集失败")
	if err := s.channels.UpdateCosts(c.ID, costRes.TodayCost, costRes.TotalCost); err != nil {
		progress.Fail(ctx, progress.StageCost, err.Error())
		return err
	}
	if apErr := s.rates.AppendCost(&storage.CostSnapshot{
		ChannelID: c.ID,
		TodayCost: costRes.TodayCost,
		SampledAt: sampledAt,
	}); apErr != nil {
		s.log.Warn("append cost snapshot failed", "channel", c.Name, "err", apErr)
	}
	progress.OK(ctx, progress.StageCost, fmt.Sprintf("今日 %0.4f / 累计 %0.4f", costRes.TodayCost, costRes.TotalCost),
		map[string]any{"today_cost": costRes.TodayCost, "total_cost": costRes.TotalCost})

	if c.BalanceThreshold > 0 && res.Balance < c.BalanceThreshold {
		body := fmt.Sprintf("当前余额: %.4f，阈值: %.4f", res.Balance, c.BalanceThreshold)
		_ = s.dispatcher.Dispatch(ctx, notify.Message{
			Event:     storage.EventBalanceLow,
			ChannelID: c.ID,
			Subject:   fmt.Sprintf("%s 余额低于阈值", c.Name),
			Body:      body,
		})
	}
	return nil
}

// RefreshRates 单个渠道倍率刷新，可被 API 手动触发。
func (s *Service) RefreshRates(ctx context.Context, c *storage.Channel) error {
	_, err := s.refreshRates(ctx, c)
	return err
}

// refreshRates 拉取并落库倍率；changed 表示本轮出现倍率数值变化或分组增减
// （首次建基线不算变化，避免新渠道第一次扫描触发无意义的全量上游同步）。
func (s *Service) refreshRates(ctx context.Context, c *storage.Channel) (changed bool, err error) {
	resolved, conn, session, cleanup, err := s.prepare(ctx, c)
	if err != nil {
		s.notifyError(ctx, c, storage.EventLoginFailed, "登录失败", err)
		return false, err
	}
	defer func() { cleanup() }()
	s.resetFailure(c.ID, "登录失败")

	progress.Start(ctx, progress.StageRates, "拉取分组倍率…")
	started := time.Now()
	results, err := conn.GetRates(ctx, resolved, session)
	if connector.IsUnauthorized(err) && c.CredentialMode == storage.CredentialModePassword {
		// CheckAuth and the first business request are separate upstream calls. Some
		// Sub2API deployments can invalidate a network-bound session between them.
		// Clear only the cached password-mode session and retry the whole prepare
		// path once; 403/5xx/network errors are deliberately not treated as auth loss.
		cleanup()
		cleanup = func() {}
		if deleteErr := s.channelSvc.AuthSessions.Delete(c.ID); deleteErr != nil {
			err = fmt.Errorf("invalidate rejected session: %w", deleteErr)
		} else {
			s.log.Info("upstream rejected session during rate scan, relogging once", "channel", c.Name)
			resolved, conn, session, cleanup, err = s.prepare(ctx, c)
			if err == nil {
				results, err = conn.GetRates(ctx, resolved, session)
			}
		}
	}
	finished := time.Now()
	// 落库失败不阻断采集流程，但必须留痕，否则监控历史悄悄断档难以排查。
	// 浏览器忙导致的跳过除外：渠道本轮实际未执行，记失败日志会造成误报。
	if apErr := appendUnlessBrowserBusy(s.monitorLogs, err, &storage.MonitorLog{
		ChannelID:    c.ID,
		Job:          storage.MonitorJobRates,
		Success:      err == nil,
		ErrorMessage: errString(err),
		StartedAt:    started,
		FinishedAt:   finished,
	}); apErr != nil {
		s.log.Warn("append monitor log failed", "channel", c.Name, "job", storage.MonitorJobRates, "err", apErr)
	}
	if err != nil {
		progress.Fail(ctx, progress.StageRates, err.Error())
		s.notifyError(ctx, c, storage.EventMonitorFailed, "倍率采集失败", err)
		return false, err
	}
	s.resetFailure(c.ID, "倍率采集失败")

	now := time.Now()
	existing, err := s.rates.ListByChannel(c.ID)
	if err != nil {
		return false, err
	}
	isFirstSync := len(existing) == 0
	existingByName := make(map[string]storage.RateSnapshot, len(existing))
	for _, snapshot := range existing {
		existingByName[snapshot.ModelName] = snapshot
	}
	seen := make(map[string]struct{}, len(results))
	changes := make([]notify.RateChange, 0, len(results))
	added := make([]notify.RateChange, 0)
	for _, r := range results {
		seen[r.ModelName] = struct{}{}
		// 旧值在上面 ListByChannel 时已全量加载，直接传给 Upsert 免去逐模型查询。
		var prevSnapshot *storage.RateSnapshot
		if p, ok := existingByName[r.ModelName]; ok {
			prevSnapshot = &p
		}
		prev, err := s.rates.Upsert(&storage.RateSnapshot{
			ChannelID:       c.ID,
			RemoteGroupID:   r.GroupID,
			ModelName:       r.ModelName,
			Description:     r.Description,
			Platforms:       connector.RefinePlatforms(r.ModelName, r.Platforms),
			Ratio:           r.Ratio,
			CompletionRatio: r.CompletionRatio,
			LastSeenAt:      now,
		}, prevSnapshot)
		if err != nil {
			s.log.Warn("rate upsert failed", "channel", c.Name, "model", r.ModelName, "err", err)
			continue
		}
		if prev == nil {
			if !isFirstSync {
				added = append(added, notify.RateChange{
					GroupName: r.ModelName,
					NewRatio:  r.Ratio,
					NewComp:   r.CompletionRatio,
					ChangedAt: now,
				})
			}
			continue
		}
		if prev.Ratio == r.Ratio && prev.CompletionRatio == r.CompletionRatio {
			continue
		}
		oldRatio := prev.Ratio
		oldComp := prev.CompletionRatio
		// 变更日志是核心业务数据，写失败必须留痕（流程仍继续，下一轮扫描会再次对比出差异）。
		if apErr := s.rates.AppendChange(&storage.RateChangeLog{
			ChannelID:          c.ID,
			ModelName:          r.ModelName,
			OldRatio:           &oldRatio,
			NewRatio:           r.Ratio,
			OldCompletionRatio: &oldComp,
			NewCompletionRatio: r.CompletionRatio,
			ChangedAt:          now,
		}); apErr != nil {
			s.log.Warn("append rate change log failed", "channel", c.Name, "model", r.ModelName, "err", apErr)
		}
		changes = append(changes, notify.RateChange{
			GroupName: r.ModelName,
			OldRatio:  oldRatio,
			NewRatio:  r.Ratio,
			OldComp:   oldComp,
			NewComp:   r.CompletionRatio,
			ChangedAt: now,
		})
	}
	removed := make([]notify.RateChange, 0)
	stale := make([]storage.RateSnapshot, 0)
	for _, snapshot := range existingByName {
		if _, ok := seen[snapshot.ModelName]; ok {
			continue
		}
		stale = append(stale, snapshot)
	}
	if len(stale) > 0 {
		names := make([]string, len(stale))
		for i, snapshot := range stale {
			names[i] = snapshot.ModelName
		}
		// 一条 IN 删除全部消失的分组；失败则本轮不记 removed，下轮扫描会重试。
		if err := s.rates.DeleteSnapshots(c.ID, names); err != nil {
			s.log.Warn("rate delete failed", "channel", c.Name, "models", names, "err", err)
		} else {
			for _, snapshot := range stale {
				removed = append(removed, notify.RateChange{
					GroupName: snapshot.ModelName,
					OldRatio:  snapshot.Ratio,
					OldComp:   snapshot.CompletionRatio,
					ChangedAt: now,
				})
			}
		}
	}
	// 一次扫描的所有变化打包推送：去抖策略（合并 / 涨跌幅过滤）由 Dispatcher.Policy 决定。
	if len(changes) > 0 {
		_ = s.dispatcher.DispatchRateBatch(ctx, c, changes)
	}
	if len(added)+len(removed) > 0 {
		_ = s.dispatcher.DispatchRateStructureBatch(ctx, c, notify.RateStructureChange{
			Added:   added,
			Removed: removed,
		})
	}
	if err := s.syncAnnouncements(ctx, c, resolved, conn, session); err != nil {
		s.log.Warn("sync announcements failed", "channel", c.Name, "err", err)
	}
	progress.OK(ctx, progress.StageRates, fmt.Sprintf("拉到 %d 个分组", len(results)),
		map[string]any{"count": len(results)})
	return len(changes)+len(added)+len(removed) > 0, nil
}

func (s *Service) CheckSubscriptionUsageAlerts(ctx context.Context, c *storage.Channel) error {
	if c == nil || !c.MonitorEnabled || !c.SubscriptionEnabled || c.Type != storage.ChannelTypeSub2API {
		return nil
	}
	// 即使没配告警阈值也要拉一次：GetSubscriptionUsage 会把结果写入渠道缓存，
	// 首页订阅瓦片靠这份缓存展示，不再挂载即实时打上游。
	policy := s.dispatcher.Policy()
	info, err := s.channelSvc.GetSubscriptionUsage(ctx, c.ID)
	if err != nil {
		progress.Fail(ctx, progress.StageSubscription, err.Error())
		s.notifyError(ctx, c, storage.EventMonitorFailed, "订阅用量采集失败", err)
		return err
	}
	s.resetFailure(c.ID, "订阅用量采集失败")
	s.dispatchSubscriptionWindowAlert(ctx, c, storage.EventSubscriptionDailyLow, "每日", policy.SubscriptionDailyRemainingThresholdPct, info.Items, func(item connector.SubscriptionUsage) *connector.SubscriptionUsageWindow {
		return item.Daily
	})
	s.dispatchSubscriptionWindowAlert(ctx, c, storage.EventSubscriptionWeeklyLow, "每周", policy.SubscriptionWeeklyRemainingThresholdPct, info.Items, func(item connector.SubscriptionUsage) *connector.SubscriptionUsageWindow {
		return item.Weekly
	})
	s.dispatchSubscriptionWindowAlert(ctx, c, storage.EventSubscriptionMonthlyLow, "每月", policy.SubscriptionMonthlyRemainingThresholdPct, info.Items, func(item connector.SubscriptionUsage) *connector.SubscriptionUsageWindow {
		return item.Monthly
	})
	s.dispatchSubscriptionExpiryAlert(ctx, c, policy.SubscriptionExpiryThreshold, info.Items)
	progress.OK(ctx, progress.StageSubscription, fmt.Sprintf("检查订阅用量 %d 项", len(info.Items)),
		map[string]any{"count": len(info.Items)})
	return nil
}

func (s *Service) dispatchSubscriptionWindowAlert(ctx context.Context, c *storage.Channel, event storage.NotificationEvent, label string, threshold float64, items []connector.SubscriptionUsage, pick func(connector.SubscriptionUsage) *connector.SubscriptionUsageWindow) {
	if threshold <= 0 {
		return
	}
	lines := make([]string, 0)
	for _, item := range items {
		w := pick(item)
		if w == nil || w.LimitUSD <= 0 || w.RemainingPercent > threshold {
			continue
		}
		reset := "—"
		if w.ResetsAt != nil && !w.ResetsAt.IsZero() {
			reset = w.ResetsAt.Format("01-02 15:04")
		}
		lines = append(lines, fmt.Sprintf("· %s：已用 $%.4f / $%.4f，剩余 $%.4f（%.1f%%），重置 %s",
			subscriptionGroupName(item), w.UsedUSD, w.LimitUSD, w.RemainingUSD, w.RemainingPercent, reset))
	}
	if len(lines) == 0 {
		return
	}
	body := fmt.Sprintf("渠道：%s\n维度：%s\n阈值：剩余 %.1f%%\n%s", c.Name, label, threshold, strings.Join(lines, "\n"))
	_ = s.dispatcher.Dispatch(ctx, notify.Message{
		Event:     event,
		ChannelID: c.ID,
		Subject:   fmt.Sprintf("%s 订阅%s剩余额度不足", c.Name, label),
		Body:      body,
	})
}

func (s *Service) dispatchSubscriptionExpiryAlert(ctx context.Context, c *storage.Channel, threshold time.Duration, items []connector.SubscriptionUsage) {
	if threshold <= 0 {
		return
	}
	now := time.Now()
	lines := make([]string, 0)
	for _, item := range items {
		if item.ExpiresAt == nil || item.ExpiresAt.IsZero() {
			continue
		}
		remaining := item.ExpiresAt.Sub(now)
		if remaining > threshold {
			continue
		}
		lines = append(lines, fmt.Sprintf("· %s：到期 %s，剩余 %s",
			subscriptionGroupName(item), item.ExpiresAt.Format("2006-01-02 15:04"), formatDurationHours(remaining)))
	}
	if len(lines) == 0 {
		return
	}
	body := fmt.Sprintf("渠道：%s\n类型：订阅即将到期\n阈值：剩余 %.0f 小时\n%s", c.Name, threshold.Hours(), strings.Join(lines, "\n"))
	_ = s.dispatcher.Dispatch(ctx, notify.Message{
		Event:     storage.EventSubscriptionExpiring,
		ChannelID: c.ID,
		Subject:   fmt.Sprintf("%s 订阅即将到期", c.Name),
		Body:      body,
	})
}

func subscriptionGroupName(item connector.SubscriptionUsage) string {
	if strings.TrimSpace(item.GroupName) != "" {
		return strings.TrimSpace(item.GroupName)
	}
	if item.GroupID > 0 {
		return fmt.Sprintf("分组 %d", item.GroupID)
	}
	return fmt.Sprintf("订阅 %d", item.ID)
}

func formatDurationHours(d time.Duration) string {
	if d <= 0 {
		return "已到期"
	}
	hours := d.Hours()
	if hours < 1 {
		return fmt.Sprintf("%.0f 分钟", d.Minutes())
	}
	return fmt.Sprintf("%.1f 小时", hours)
}

func (s *Service) prepare(ctx context.Context, c *storage.Channel) (*connector.Channel, connector.Connector, *connector.AuthSession, func(), error) {
	resolved, err := s.channelSvc.Resolve(ctx, c)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	conn, err := connector.For(resolved.Type)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	cleanup := s.channelSvc.ConfigureConnector(conn, resolved)
	// EnsureSession 可能经浏览器回退占用全局浏览器租约，panic 时也必须 cleanup，
	// 否则会话泄漏会永久阻塞后续桥接调用；成功路径改由调用方 defer cleanup()。
	prepared := false
	defer func() {
		if !prepared {
			cleanup()
		}
	}()
	session, err := s.channelSvc.EnsureSession(ctx, c, resolved, conn)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	prepared = true
	return resolved, conn, session, cleanup, nil
}

// isBrowserBusy 判断错误链上是否为「等待全局浏览器锁超时」哨兵（captcha.ErrBrowserBusy）。
// 该错误说明渠道本轮根本没轮到浏览器——是并行扫描下的资源排队，不是渠道故障，
// 统一按「跳过」处理：不落失败日志、不发通知、不计失败连击、不写 last_error。
func isBrowserBusy(err error) bool {
	return errors.Is(err, captcha.ErrBrowserBusy)
}

func (s *Service) notifyError(ctx context.Context, c *storage.Channel, event storage.NotificationEvent, subject string, err error) {
	// 所有失败路径（登录失败 / 各类采集失败）都汇聚到这里，浏览器忙的分类
	// 放在此处可一次覆盖全部路径：只记一条跳过日志，不通知也不动失败连击。
	if isBrowserBusy(err) {
		s.log.Warn("等待浏览器空闲超时，跳过", "channel", c.Name, "subject", subject)
		return
	}
	if !s.shouldNotifyError(c.ID, subject, err) {
		return
	}
	_ = s.dispatcher.Dispatch(ctx, notify.Message{
		Event:     event,
		ChannelID: c.ID,
		Subject:   fmt.Sprintf("%s %s", c.Name, subject),
		Body:      err.Error(),
	})
}

func (s *Service) shouldNotifyError(channelID uint, subject string, err error) bool {
	key := monitorFailureKey{channelID: channelID, subject: subject}
	if !isTransientUpstreamError(err) {
		s.resetFailure(channelID, subject)
		return true
	}

	s.failureMu.Lock()
	defer s.failureMu.Unlock()
	if s.failureStreak == nil {
		s.failureStreak = make(map[monitorFailureKey]int)
	}
	s.failureStreak[key]++
	return s.failureStreak[key] == 2
}

func (s *Service) resetFailure(channelID uint, subject string) {
	s.failureMu.Lock()
	defer s.failureMu.Unlock()
	delete(s.failureStreak, monitorFailureKey{channelID: channelID, subject: subject})
}

func isTransientUpstreamError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var httpErr *connector.HTTPError
	if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusTooManyRequests || httpErr.StatusCode >= http.StatusInternalServerError) {
		return true
	}
	message := strings.ToLower(err.Error())
	markers := []string{
		"just a moment",
		"cf-browser-verification",
		"cf-challenge",
		"challenge-platform",
		"cdn-cgi/challenge",
		"checking your browser",
		"enable javascript and cookies to continue",
		"timeout awaiting response headers",
		"context deadline exceeded",
		": eof",
		"connection reset",
	}
	for _, marker := range markers {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

func (s *Service) syncAnnouncements(ctx context.Context, c *storage.Channel, resolved *connector.Channel, conn connector.Connector, session *connector.AuthSession) error {
	if s.announcements == nil {
		return nil
	}
	if c.IgnoreAnnouncements {
		return nil
	}
	items, err := conn.GetAnnouncements(ctx, resolved, session)
	if err != nil {
		return err
	}
	if len(items) == 0 {
		return nil
	}
	records := make([]storage.UpstreamAnnouncement, 0, len(items))
	for _, item := range items {
		records = append(records, storage.UpstreamAnnouncement{
			ChannelID:       c.ID,
			SourceKey:       item.SourceKey,
			Title:           item.Title,
			Content:         item.Content,
			Type:            item.Type,
			Link:            item.Link,
			PublishedAt:     item.PublishedAt,
			SourceUpdatedAt: item.SourceUpdatedAt,
		})
	}
	existingCount, err := s.announcements.CountByChannel(c.ID)
	if err != nil {
		return err
	}
	newRecords, err := s.announcements.Sync(c.ID, records)
	if err != nil {
		return err
	}
	if existingCount == 0 {
		return nil
	}
	for i := range newRecords {
		rec := newRecords[i]
		_ = s.dispatcher.Dispatch(ctx, notify.Message{
			Event:     storage.EventAnnouncement,
			ChannelID: c.ID,
			Subject:   announcementSubject(c, rec),
			Body:      announcementBody(c, rec),
			Extra: map[string]any{
				"announcement_id": rec.ID,
				"source_key":      rec.SourceKey,
				"title":           rec.Title,
				"type":            rec.Type,
				"link":            rec.Link,
			},
		})
	}
	return nil
}

func announcementSubject(c *storage.Channel, a storage.UpstreamAnnouncement) string {
	title := strings.TrimSpace(a.Title)
	if title == "" {
		title = strings.TrimSpace(a.Content)
	}
	if title == "" {
		title = "上游公告"
	}
	if len([]rune(title)) > 40 {
		title = string([]rune(title)[:40])
	}
	return fmt.Sprintf("%s 公告 · %s", c.Name, title)
}

func announcementBody(c *storage.Channel, a storage.UpstreamAnnouncement) string {
	var b strings.Builder
	if a.Content != "" {
		b.WriteString(a.Content)
	}
	if a.Link != "" {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("来源：")
		b.WriteString(a.Link)
	}
	if a.PublishedAt != nil {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("发布时间：")
		b.WriteString(a.PublishedAt.Format("2006-01-02 15:04"))
	}
	return b.String()
}

// appendUnlessBrowserBusy 写入监控日志；scanErr 为浏览器忙哨兵时直接跳过——
// 该渠道本轮从未真正执行采集，不该在监控历史里留下一条失败记录。
func appendUnlessBrowserBusy(logs *storage.MonitorLogs, scanErr error, entry *storage.MonitorLog) error {
	if isBrowserBusy(scanErr) {
		return nil
	}
	return logs.Append(entry)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
