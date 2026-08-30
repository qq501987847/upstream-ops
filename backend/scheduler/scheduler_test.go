package scheduler

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/config"
	"github.com/bejix/upstream-ops/backend/gateway"
	"github.com/bejix/upstream-ops/backend/monitor"
	"github.com/bejix/upstream-ops/backend/storage"
	"gorm.io/gorm"
)

func TestCoalescingJobRunsOnceMoreWhenTriggeredWhileRunning(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	job := newCoalescingJob(func() {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		job.Run()
	}()
	<-started

	// Multiple ticks during one slow run are collapsed into one catch-up run.
	job.Run()
	job.Run()
	close(release)
	wg.Wait()

	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want initial run plus one coalesced catch-up", got)
	}
}

func TestCoalescingJobCanRunAgainAfterPanic(t *testing.T) {
	var calls atomic.Int32
	job := newCoalescingJob(func() {
		if calls.Add(1) == 1 {
			panic("boom")
		}
	})
	func() {
		defer func() { _ = recover() }()
		job.Run()
	}()
	job.Run()
	if got := calls.Load(); got != 2 {
		t.Fatalf("calls = %d, want a fresh run after panic", got)
	}
}

type fakeUpstreamSync struct {
	called  int
	changed []uint
}

func (f *fakeUpstreamSync) SyncAllOnRateScan(ctx context.Context, changedChannelIDs []uint) {
	f.called++
	f.changed = append([]uint(nil), changedChannelIDs...)
}

type fakeHealthSync struct {
	fakeUpstreamSync
	healthCalls int
	workers     int
}

func (f *fakeHealthSync) RunHealthChecks(ctx context.Context, workers int) {
	f.healthCalls++
	f.workers = workers
}

func (f *fakeHealthSync) DeleteHealthLogsBefore(cutoff time.Time) (int64, error) {
	return 0, nil
}

type fakeGatewayResort struct {
	called int
}

func (f *fakeGatewayResort) ResortRoutesOnRateScan(ctx context.Context) {
	f.called++
}

func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := storage.Open(storage.DBConfig{
		Driver: storage.DBDriverSQLite,
		Path:   filepath.Join(t.TempDir(), "scheduler-test.db"),
	})
	if err != nil {
		t.Fatalf("open test db: %v", err)
	}
	if err := storage.AutoMigrate(db); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func TestRunRetentionDeletesAnnouncements(t *testing.T) {
	db := openTestDB(t)
	announcements := storage.NewUpstreamAnnouncements(db)
	notifies := storage.NewNotifications(db)
	monLogs := storage.NewMonitorLogs(db)
	rates := storage.NewRates(db)
	syncLogs := storage.NewUpstreamSyncLogs(db)

	oldTime := time.Now().AddDate(0, 0, -10)
	if _, err := announcements.Sync(1, []storage.UpstreamAnnouncement{{
		ChannelID:   1,
		SourceKey:   "old",
		Content:     "old",
		FirstSeenAt: oldTime,
	}}); err != nil {
		t.Fatalf("sync announcement: %v", err)
	}

	s := New(
		config.SchedulerConfig{
			Retention: config.RetentionConfig{
				AnnouncementsDays: 1,
			},
		},
		&monitor.Service{},
		monLogs,
		syncLogs,
		rates,
		notifies,
		announcements,
		nil,
		nil,
		nil,
		nil,
		config.ProxyConfig{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	s.runRetention()

	list, total, err := announcements.ListPage(1, 10)
	if err != nil {
		t.Fatalf("list announcements: %v", err)
	}
	if total != 0 || len(list) != 0 {
		t.Fatalf("announcements not cleaned: total=%d list=%#v", total, list)
	}
}

func TestRunRetentionDeletesUpstreamSyncLogsWithMonitorLogDays(t *testing.T) {
	db := openTestDB(t)
	monLogs := storage.NewMonitorLogs(db)
	syncLogs := storage.NewUpstreamSyncLogs(db)
	rates := storage.NewRates(db)
	notifies := storage.NewNotifications(db)

	if err := syncLogs.Append(&storage.UpstreamSyncLog{
		SyncGroupID: 1,
		TargetID:    1,
		Action:      "apply",
		Success:     true,
		Message:     "old",
		CreatedAt:   time.Now().AddDate(0, 0, -10),
	}); err != nil {
		t.Fatalf("append old sync log: %v", err)
	}
	if err := syncLogs.Append(&storage.UpstreamSyncLog{
		SyncGroupID: 1,
		TargetID:    1,
		Action:      "apply",
		Success:     true,
		Message:     "new",
		CreatedAt:   time.Now(),
	}); err != nil {
		t.Fatalf("append new sync log: %v", err)
	}

	s := New(
		config.SchedulerConfig{
			Retention: config.RetentionConfig{
				MonitorLogsDays: 1,
			},
		},
		&monitor.Service{},
		monLogs,
		syncLogs,
		rates,
		notifies,
		nil,
		nil,
		nil,
		nil,
		nil,
		config.ProxyConfig{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	s.runRetention()

	list, total, err := syncLogs.ListPage(1, 10)
	if err != nil {
		t.Fatalf("list sync logs: %v", err)
	}
	if total != 1 || len(list) != 1 || list[0].Message != "new" {
		t.Fatalf("sync logs not cleaned: total=%d list=%#v", total, list)
	}
}

func TestRunRetentionDeletesGatewayUsageLogs(t *testing.T) {
	db := openTestDB(t)
	monLogs := storage.NewMonitorLogs(db)
	syncLogs := storage.NewUpstreamSyncLogs(db)
	rates := storage.NewRates(db)
	notifies := storage.NewNotifications(db)
	usage := storage.NewGatewayUsageLogs(db)

	if err := usage.Create(&storage.GatewayUsageLog{CreatedAt: time.Now().AddDate(0, 0, -10)}); err != nil {
		t.Fatalf("create old usage log: %v", err)
	}
	if err := usage.Create(&storage.GatewayUsageLog{CreatedAt: time.Now()}); err != nil {
		t.Fatalf("create new usage log: %v", err)
	}

	s := New(
		config.SchedulerConfig{
			Retention: config.RetentionConfig{
				GatewayUsageLogsDays: 1,
			},
		},
		&monitor.Service{},
		monLogs,
		syncLogs,
		rates,
		notifies,
		nil,
		nil,
		nil,
		nil,
		// 生产环境即通过 *gateway.Service 传入，保留清理从其 Usage 仓储上取。
		&gateway.Service{Usage: usage},
		config.ProxyConfig{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	if !s.hasRetention() {
		t.Fatal("gatewayUsageLogsDays should enable retention")
	}
	s.runRetention()

	n, err := usage.CountAll()
	if err != nil {
		t.Fatalf("count usage logs: %v", err)
	}
	if n != 1 {
		t.Fatalf("gateway usage logs not cleaned: n=%d, want 1", n)
	}
}

func TestCronSlogLoggerLogsSkipsAtWarn(t *testing.T) {
	var buf bytes.Buffer
	l := cronSlogLogger{log: slog.New(slog.NewTextHandler(&buf, nil))}
	// SkipIfStillRunning 跳过时调用 Info("skip")，适配后应升级为 Warn 级别。
	l.Info("skip")
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "cron: skip") {
		t.Fatalf("skip log = %q, want WARN level with cron: skip", out)
	}
}

func TestRunRatesTriggersUpstreamSync(t *testing.T) {
	syncSvc := &fakeUpstreamSync{}
	gatewayResort := &fakeGatewayResort{}
	s := New(
		config.SchedulerConfig{},
		nil, // monitor 为 nil 时 changed 为空
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		syncSvc,
		gatewayResort,
		config.ProxyConfig{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	s.runRates()

	if syncSvc.called != 1 {
		t.Fatalf("sync calls = %d, want 1", syncSvc.called)
	}
	// 无倍率变化时不再重排网关路由。
	if gatewayResort.called != 0 {
		t.Fatalf("gateway resort calls = %d, want 0 when no rate changes", gatewayResort.called)
	}
	if len(syncSvc.changed) != 0 {
		t.Fatalf("changed channels = %#v, want empty", syncSvc.changed)
	}
}

func TestRunHealthUsesSchedulerConcurrency(t *testing.T) {
	healthSync := &fakeHealthSync{}
	s := New(
		config.SchedulerConfig{Concurrency: 3},
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		healthSync,
		nil,
		config.ProxyConfig{},
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	s.runHealth()

	if healthSync.healthCalls != 1 || healthSync.workers != 3 {
		t.Fatalf("health calls/workers = %d/%d, want 1/3", healthSync.healthCalls, healthSync.workers)
	}
}
