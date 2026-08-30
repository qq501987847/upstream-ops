package monitor

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/storage"
)

func TestAutomaticScanBackoffIsChannelWideAndResetsAfterSuccess(t *testing.T) {
	now := time.Date(2026, 8, 4, 10, 0, 0, 0, time.Local)
	svc := &Service{
		log:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		autoBackoff: make(map[autoScanKey]autoScanBackoff),
		now:         func() time.Time { return now },
	}
	channels := []storage.Channel{{ID: 3, Name: "麻豆01"}}
	rateCalls := 0
	balanceCalls := 0

	failedRates := func(context.Context, *storage.Channel) error {
		rateCalls++
		return errors.New("timeout awaiting response headers")
	}
	successfulRates := func(context.Context, *storage.Channel) error {
		rateCalls++
		return nil
	}
	successfulBalance := func(context.Context, *storage.Channel) error {
		balanceCalls++
		return nil
	}

	// 第一次失败后进入 2 分钟冷却；同渠道的余额自动扫描也必须被挡住。
	svc.scanChannels(context.Background(), channels, 1, "budget", storage.MonitorJobRates, failedRates)
	svc.scanChannels(context.Background(), channels, 1, "budget", storage.MonitorJobRates, failedRates)
	svc.scanChannels(context.Background(), channels, 1, "budget", storage.MonitorJobBalance, successfulBalance)
	if rateCalls != 1 || balanceCalls != 0 {
		t.Fatalf("calls during first cooldown: rates=%d balance=%d, want 1/0", rateCalls, balanceCalls)
	}

	// 冷却到期后再次失败，下一档应升到 5 分钟。
	now = now.Add(2 * time.Minute)
	svc.scanChannels(context.Background(), channels, 1, "budget", storage.MonitorJobRates, failedRates)
	now = now.Add(4*time.Minute + 59*time.Second)
	svc.scanChannels(context.Background(), channels, 1, "budget", storage.MonitorJobRates, failedRates)
	if rateCalls != 2 {
		t.Fatalf("rate calls before second cooldown expires = %d, want 2", rateCalls)
	}

	// 到期后的成功探测清除倍率任务连击，下一轮不再受冷却影响。
	now = now.Add(time.Second)
	svc.scanChannels(context.Background(), channels, 1, "budget", storage.MonitorJobRates, successfulRates)
	svc.scanChannels(context.Background(), channels, 1, "budget", storage.MonitorJobRates, successfulRates)
	if rateCalls != 4 {
		t.Fatalf("rate calls after recovery = %d, want 4", rateCalls)
	}
}
