// Package scheduler 用 robfig/cron 触发周期性扫描。
package scheduler

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/bejix/upstream-ops/backend/captcha"
	"github.com/bejix/upstream-ops/backend/config"
	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/gateway"
	"github.com/bejix/upstream-ops/backend/monitor"
	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/robfig/cron/v3"
)

// cronSlogLogger 把 robfig/cron 的 Logger 适配到 slog。
// SkipIfStillRunning 通过 Info 上报跳过事件，这里统一按 Warn 记录，便于发现任务堆积。
type cronSlogLogger struct {
	log *slog.Logger
}

func (l cronSlogLogger) Info(msg string, keysAndValues ...any) {
	l.log.Warn("cron: "+msg, keysAndValues...)
}

func (l cronSlogLogger) Error(err error, msg string, keysAndValues ...any) {
	l.log.Error("cron: "+msg, append([]any{"err", err}, keysAndValues...)...)
}

// Scheduler 周期性任务调度器。
type Scheduler struct {
	cfg           config.SchedulerConfig
	log           *slog.Logger
	cron          *cron.Cron
	monitor       *monitor.Service
	monLogs       *storage.MonitorLogs
	syncLogs      *storage.UpstreamSyncLogs
	rates         *storage.Rates
	notifies      *storage.Notifications
	announcements *storage.UpstreamAnnouncements
	captchas      *storage.Captchas
	cipher        *crypto.Cipher
	upstreamSync  upstreamSyncService
	healthSync    upstreamHealthService
	gatewayResort gatewayRateResortService
	gatewayUsage  *storage.GatewayUsageLogs
	proxy         config.ProxyConfig
	balanceJob    *coalescingJob
	rateJob       *coalescingJob
	healthJob     *coalescingJob
	retentionJob  *coalescingJob
}

// coalescingJob never overlaps executions. Ticks received while a run is in
// progress are collapsed into exactly one catch-up run instead of being lost.
type coalescingJob struct {
	mu      sync.Mutex
	running bool
	pending bool
	run     func()
}

func newCoalescingJob(run func()) *coalescingJob {
	return &coalescingJob{run: run}
}

func (j *coalescingJob) Run() {
	j.mu.Lock()
	if j.running {
		j.pending = true
		j.mu.Unlock()
		return
	}
	j.running = true
	j.mu.Unlock()
	defer func() {
		if recovered := recover(); recovered != nil {
			j.mu.Lock()
			j.running = false
			j.pending = false
			j.mu.Unlock()
			panic(recovered)
		}
	}()

	for {
		j.run()
		j.mu.Lock()
		if !j.pending {
			j.running = false
			j.mu.Unlock()
			return
		}
		j.pending = false
		j.mu.Unlock()
	}
}

type upstreamSyncService interface {
	// changedChannelIDs 为本轮倍率扫描中有数值/结构变化的源渠道；
	// 空切片表示无需推 Sub2API（有变化才同步）。
	SyncAllOnRateScan(ctx context.Context, changedChannelIDs []uint)
}

// upstreamHealthService 由同步服务可选实现。保留在独立接口中，让旧的同步测试桩
// 和未启用健康保护的部署无需感知该能力。
type upstreamHealthService interface {
	RunHealthChecks(ctx context.Context, workers int)
	DeleteHealthLogsBefore(cutoff time.Time) (int64, error)
}

// gatewayRateResortService 倍率扫描后重排开启了「渠道分组价格倍率重排」的网关组。
type gatewayRateResortService interface {
	ResortRoutesOnRateScan(ctx context.Context)
}

// New 构造调度器。
func New(
	cfg config.SchedulerConfig,
	m *monitor.Service,
	monLogs *storage.MonitorLogs,
	syncLogs *storage.UpstreamSyncLogs,
	rates *storage.Rates,
	notifies *storage.Notifications,
	announcements *storage.UpstreamAnnouncements,
	captchas *storage.Captchas,
	cipher *crypto.Cipher,
	upstreamSync upstreamSyncService,
	gatewayResort gatewayRateResortService,
	proxy config.ProxyConfig,
	log *slog.Logger,
) *Scheduler {
	s := &Scheduler{
		cfg: cfg,
		log: log,
		cron: cron.New(
			cron.WithSeconds(),
			cron.WithChain(cron.Recover(cronSlogLogger{log: log})),
		),
		monitor:       m,
		monLogs:       monLogs,
		syncLogs:      syncLogs,
		rates:         rates,
		notifies:      notifies,
		announcements: announcements,
		captchas:      captchas,
		cipher:        cipher,
		upstreamSync:  upstreamSync,
		gatewayResort: gatewayResort,
		proxy:         proxy,
	}
	if health, ok := upstreamSync.(upstreamHealthService); ok {
		s.healthSync = health
	}
	s.balanceJob = newCoalescingJob(s.runBalance)
	s.rateJob = newCoalescingJob(s.runRates)
	s.healthJob = newCoalescingJob(s.runHealth)
	s.retentionJob = newCoalescingJob(s.runRetention)
	// 网关服务持有 gateway_usage_logs 仓储，从具体实现上取出供保留清理使用，
	// 避免为此扩大构造函数签名（调用方仍只需传 gatewayRateResortService）。
	if gs, ok := gatewayResort.(*gateway.Service); ok && gs != nil {
		s.gatewayUsage = gs.Usage
	}
	return s
}

// Start 注册 cron 任务并启动。
func (s *Scheduler) Start() error {
	if s.cfg.BalanceCron != "" {
		if _, err := s.cron.AddFunc(s.cfg.BalanceCron, s.balanceJob.Run); err != nil {
			return err
		}
	}
	if s.cfg.RateCron != "" {
		if _, err := s.cron.AddFunc(s.cfg.RateCron, s.rateJob.Run); err != nil {
			return err
		}
	}
	if s.cfg.HealthCron != "" && s.healthSync != nil {
		if _, err := s.cron.AddFunc(s.cfg.HealthCron, s.healthJob.Run); err != nil {
			return err
		}
	}
	if s.cfg.Retention.Cron != "" && s.hasRetention() {
		if _, err := s.cron.AddFunc(s.cfg.Retention.Cron, s.retentionJob.Run); err != nil {
			return err
		}
	}
	s.cron.Start()
	s.log.Info("scheduler started",
		"balanceCron", s.cfg.BalanceCron,
		"rateCron", s.cfg.RateCron,
		"healthCron", s.cfg.HealthCron,
		"retentionCron", s.cfg.Retention.Cron,
		"concurrency", s.cfg.Concurrency,
	)
	return nil
}

// Stop 停止调度器。
func (s *Scheduler) Stop() {
	if s.cron != nil {
		<-s.cron.Stop().Done()
	}
}

func (s *Scheduler) runBalance() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// concurrency 配置在此生效：<= 1 串行，> 1 并行扫描（monitor 内部信号量限流）。
	s.monitor.ScanAllBalances(ctx, s.cfg.Concurrency)
	if s.captchas != nil && s.cipher != nil {
		if _, err := captcha.RefreshAllBalancesWithProxy(ctx, s.captchas, s.cipher, s.log, s.proxy); err != nil {
			s.log.Warn("refresh captcha balances failed", "err", err)
		}
	}
}

func (s *Scheduler) runRates() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var changed []uint
	if s.monitor != nil {
		changed = s.monitor.ScanAllRates(ctx, s.cfg.Concurrency)
	}
	if s.upstreamSync != nil {
		s.upstreamSync.SyncAllOnRateScan(ctx, changed)
	}
	// 网关倍率重排同样只在有倍率变化时值得跑。
	if s.gatewayResort != nil && len(changed) > 0 {
		s.gatewayResort.ResortRoutesOnRateScan(ctx)
	}
}

func (s *Scheduler) runHealth() {
	if s.healthSync == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s.healthSync.RunHealthChecks(ctx, s.cfg.Concurrency)
}

func (s *Scheduler) hasRetention() bool {
	r := s.cfg.Retention
	return r.MonitorLogsDays > 0 ||
		r.BalanceSnapshotsDays > 0 ||
		r.NotificationLogsDays > 0 ||
		r.AnnouncementsDays > 0 ||
		r.GatewayUsageLogsDays > 0
}

// runRetention 按配置删除过期历史。任一表失败不影响其它，全部错误写日志。
func (s *Scheduler) runRetention() {
	r := s.cfg.Retention
	now := time.Now()

	if r.MonitorLogsDays > 0 {
		cutoff := now.AddDate(0, 0, -r.MonitorLogsDays)
		n, err := s.monLogs.DeleteBefore(cutoff)
		if err != nil {
			s.log.Warn("retention monitor_logs failed", "err", err)
		} else if n > 0 {
			s.log.Info("retention monitor_logs deleted", "rows", n, "before", cutoff)
		}
		if s.syncLogs != nil {
			n, err = s.syncLogs.DeleteBefore(cutoff)
			if err != nil {
				s.log.Warn("retention upstream_sync_logs failed", "err", err)
			} else if n > 0 {
				s.log.Info("retention upstream_sync_logs deleted", "rows", n, "before", cutoff)
			}
		}
		if s.healthSync != nil {
			n, err = s.healthSync.DeleteHealthLogsBefore(cutoff)
			if err != nil {
				s.log.Warn("retention upstream sync health logs failed", "err", err)
			} else if n > 0 {
				s.log.Info("retention upstream sync health logs deleted", "rows", n, "before", cutoff)
			}
		}
	}

	if r.BalanceSnapshotsDays > 0 {
		cutoff := now.AddDate(0, 0, -r.BalanceSnapshotsDays)
		n, err := s.rates.DeleteBalanceSnapshotsBefore(cutoff)
		if err != nil {
			s.log.Warn("retention balance_snapshots failed", "err", err)
		} else if n > 0 {
			s.log.Info("retention balance_snapshots deleted", "rows", n, "before", cutoff)
		}

		n, err = s.rates.DeleteCostSnapshotsBefore(cutoff)
		if err != nil {
			s.log.Warn("retention cost_snapshots failed", "err", err)
		} else if n > 0 {
			s.log.Info("retention cost_snapshots deleted", "rows", n, "before", cutoff)
		}
	}

	if r.NotificationLogsDays > 0 {
		cutoff := now.AddDate(0, 0, -r.NotificationLogsDays)
		n, err := s.notifies.DeleteLogsBefore(cutoff)
		if err != nil {
			s.log.Warn("retention notification_logs failed", "err", err)
		} else if n > 0 {
			s.log.Info("retention notification_logs deleted", "rows", n, "before", cutoff)
		}
	}

	if r.AnnouncementsDays > 0 && s.announcements != nil {
		cutoff := now.AddDate(0, 0, -r.AnnouncementsDays)
		n, err := s.announcements.DeleteBefore(cutoff)
		if err != nil {
			s.log.Warn("retention announcements failed", "err", err)
		} else if n > 0 {
			s.log.Info("retention announcements deleted", "rows", n, "before", cutoff)
		}
	}

	if r.GatewayUsageLogsDays > 0 && s.gatewayUsage != nil {
		cutoff := now.AddDate(0, 0, -r.GatewayUsageLogsDays)
		n, err := s.gatewayUsage.DeleteBefore(cutoff)
		if err != nil {
			s.log.Warn("retention gateway_usage_logs failed", "err", err)
		} else if n > 0 {
			s.log.Info("retention gateway_usage_logs deleted", "rows", n, "before", cutoff)
		}
	}
}
