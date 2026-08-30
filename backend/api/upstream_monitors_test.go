package api

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/bejix/upstream-ops/backend/storage"
)

type delayedUpstreamMonitorReader struct {
	release <-chan struct{}
}

func (r delayedUpstreamMonitorReader) GetUpstreamMonitors(ctx context.Context, channelID uint) (*connector.UpstreamMonitorInfo, error) {
	select {
	case <-r.release:
		return &connector.UpstreamMonitorInfo{Items: []connector.UpstreamMonitor{{ID: int64(channelID), Name: "ready"}}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestUpstreamMonitorSnapshotDoesNotWaitForSlowUpstream(t *testing.T) {
	release := make(chan struct{})
	aggregator := newUpstreamMonitorAggregator(delayedUpstreamMonitorReader{release: release})
	aggregator.timeout = time.Second
	channels := []storage.Channel{{ID: 7, Name: "slow", Type: storage.ChannelTypeSub2API}}

	started := time.Now()
	sources, refreshing := aggregator.snapshot(channels)
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("snapshot blocked for %v", elapsed)
	}
	if !refreshing || len(sources) != 1 || !sources[0].Refreshing {
		t.Fatalf("initial snapshot = %#v, refreshing=%v", sources, refreshing)
	}

	close(release)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		sources, refreshing = aggregator.snapshot(channels)
		if !refreshing && len(sources[0].Items) == 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("background result not published: %#v", sources)
}

func TestEnrichUpstreamMonitorSourcesKeepsConfirmedAndInvalidLinksExplicit(t *testing.T) {
	db, err := storage.Open(storage.DBConfig{Driver: storage.DBDriverSQLite, Path: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := storage.AutoMigrate(db); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	rates := storage.NewRates(db)
	links := storage.NewUpstreamMonitorRateLinks(db)
	now := time.Now()
	if _, err := rates.Upsert(&storage.RateSnapshot{ChannelID: 7, ModelName: "Codex 企业级超稳定分组", Ratio: .28, LastSeenAt: now}, nil); err != nil {
		t.Fatalf("seed rate: %v", err)
	}
	rateList, _ := rates.ListByChannel(7)
	if _, err := links.Upsert(7, 91, rateList[0].ID); err != nil {
		t.Fatalf("seed link: %v", err)
	}
	if _, err := links.Upsert(7, 92, 999999); err != nil {
		t.Fatalf("seed invalid link: %v", err)
	}

	sources := []upstreamMonitorSource{{
		ChannelID: 7,
		Items: []connector.UpstreamMonitor{
			{ID: 91, Name: "Codex-超稳定企业分组"},
			{ID: 92, Name: "已消失倍率"},
			{ID: 93, Name: "未关联"},
		},
	}}
	got, err := enrichUpstreamMonitorSources(sources, rates, links)
	if err != nil {
		t.Fatalf("enrich: %v", err)
	}
	if got[0].Items[0].RateLinkState != "confirmed" || got[0].Items[0].RateMatch == nil || got[0].Items[0].RateMatch.Ratio != .28 {
		t.Fatalf("confirmed item = %#v", got[0].Items[0])
	}
	if got[0].Items[1].RateLinkState != "invalid" || got[0].Items[1].RateMatch != nil {
		t.Fatalf("invalid item = %#v", got[0].Items[1])
	}
	if got[0].Items[2].RateLinkState != "unmatched" {
		t.Fatalf("unmatched item = %#v", got[0].Items[2])
	}
}

func TestMonitorRateCandidatesHandleKnownNameDifferences(t *testing.T) {
	if score := nameSimilarity("Codex-超稳定企业分组", "Codex 企业级超稳定分组"); score < .72 {
		t.Fatalf("codex score = %v", score)
	}
	if score := nameSimilarity("满血Pro渠道", "满血Pro"); score < .72 {
		t.Fatalf("pro score = %v", score)
	}
	if monitorProviderCompatible("openai", []string{"anthropic"}) {
		t.Fatal("cross-platform candidate unexpectedly accepted")
	}
}
