package syncer

import (
	"context"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/storage"
)

func TestSyncAccountHealthPausesAndRestoresSchedulableWithHysteresis(t *testing.T) {
	db := openSyncerTestDB(t)
	server, remote := newAdminServer(t)
	defer server.Close()
	remote.accounts[10] = map[string]any{
		"id": 10, "name": "managed", "status": "active", "schedulable": true,
	}

	fake := &fakeChannelService{}
	svc := newTestService(t, db, fake)
	cipher, err := crypto.NewCipher("test-secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	apiKeyCipher, err := cipher.Encrypt("admin-key")
	if err != nil {
		t.Fatalf("encrypt admin key: %v", err)
	}
	target := &storage.UpstreamSyncTarget{
		Name: "target", BaseURL: server.URL, AdminAPIKeyCipher: apiKeyCipher, Enabled: true,
	}
	if err := storage.NewUpstreamSyncTargets(db).Create(target); err != nil {
		t.Fatalf("create target: %v", err)
	}
	group := &storage.UpstreamSyncGroup{
		Name:                        "sync-health",
		NameTemplate:                "sync-{同步分组ID}",
		DisplayName:                 "health",
		TargetID:                    target.ID,
		TargetGroupIDsJSON:          "[]",
		Platform:                    "openai",
		ModelLimitsMode:             "sync_upstream",
		RateSortDirection:           "asc",
		Enabled:                     true,
		HealthCheckEnabled:          true,
		HealthFirstTokenThresholdMS: 10000,
		HealthFailureThreshold:      2,
		HealthRecoveryThreshold:     2,
	}
	if err := storage.NewUpstreamSyncGroups(db).Create(group); err != nil {
		t.Fatalf("create group: %v", err)
	}
	account := &storage.UpstreamSyncAccount{
		SyncGroupID: group.ID, SourceChannelID: 1, Enabled: true,
		SchedulingPolicy: storage.UpstreamSyncSchedulingAuto,
		HealthCheckMode:  storage.UpstreamSyncHealthCheckInherit,
		HealthTestModel:  "gpt-a",
	}
	if err := db.Create(account).Error; err != nil {
		t.Fatalf("create account: %v", err)
	}
	if err := storage.NewUpstreamSyncManagedAccounts(db).Upsert(&storage.UpstreamSyncManagedAccount{
		SyncGroupID: group.ID, SyncAccountID: account.ID, TargetAccountID: 10, TargetAccountName: "managed", TargetGroupIDsJSON: "[]",
	}); err != nil {
		t.Fatalf("create mapping: %v", err)
	}

	remote.failTests = map[int64]string{10: "upstream unavailable"}
	for attempt := 1; attempt <= 2; attempt++ {
		state, err := svc.CheckSyncAccountHealth(context.Background(), group.ID, account.ID)
		if err != nil {
			t.Fatalf("failure probe %d: %v", attempt, err)
		}
		if state.FailureStreak != attempt {
			t.Fatalf("failure streak = %d, want %d", state.FailureStreak, attempt)
		}
		if state.Paused != (attempt == 2) {
			t.Fatalf("paused after failure %d = %v", attempt, state.Paused)
		}
	}
	remote.mu.Lock()
	if schedulable, _ := remote.accounts[10]["schedulable"].(bool); schedulable {
		remote.mu.Unlock()
		t.Fatal("remote account should be unschedulable after second failure")
	}
	remote.failTests = nil
	remote.mu.Unlock()

	for attempt := 1; attempt <= 2; attempt++ {
		state, err := svc.CheckSyncAccountHealth(context.Background(), group.ID, account.ID)
		if err != nil {
			t.Fatalf("recovery probe %d: %v", attempt, err)
		}
		if state.SuccessStreak != attempt {
			t.Fatalf("success streak = %d, want %d", state.SuccessStreak, attempt)
		}
		if state.Paused != (attempt == 1) {
			t.Fatalf("paused after recovery %d = %v", attempt, state.Paused)
		}
	}
	remote.mu.Lock()
	defer remote.mu.Unlock()
	if schedulable, _ := remote.accounts[10]["schedulable"].(bool); !schedulable {
		t.Fatal("remote account should be schedulable after second healthy probe")
	}

	var logCount int64
	if err := db.Model(&storage.UpstreamSyncHealthLog{}).Where("sync_account_id = ?", account.ID).Count(&logCount).Error; err != nil {
		t.Fatalf("count health logs: %v", err)
	}
	if logCount != 4 {
		t.Fatalf("health log count = %d, want 4", logCount)
	}
}

func TestDesiredAccountSchedulableKeepsManualPauseAboveHealthState(t *testing.T) {
	group := &storage.UpstreamSyncGroup{HealthCheckEnabled: true}
	account := &storage.UpstreamSyncAccount{SchedulingPolicy: storage.UpstreamSyncSchedulingPaused}
	got, message := desiredAccountSchedulable(group, account, 1, true, managedAccountTestOutcome{}, false)
	if got || message != "按调度策略保持暂停" {
		t.Fatalf("manual pause decision = %v, %q", got, message)
	}
}

func TestScheduledHealthCheckUsesFreshExplicitLinkedUpstreamStatus(t *testing.T) {
	db := openSyncerTestDB(t)
	server, remote := newAdminServer(t)
	defer server.Close()
	remote.accounts[10] = map[string]any{
		"id": 10, "name": "managed", "status": "active", "schedulable": true,
	}

	groupID := int64(7)
	fake := &fakeChannelService{monitorInfo: &connector.UpstreamMonitorInfo{Items: []connector.UpstreamMonitor{{
		ID: 91, Name: "源站 OpenAI", PrimaryModel: "gpt-a",
		Timeline: []connector.UpstreamMonitorTimelinePoint{{
			Status: "operational", LatencyMs: intPtr(321), CheckedAt: time.Now(),
		}},
	}}}}
	svc := newTestService(t, db, fake)
	svc.SetUpstreamMonitorRateLinks(storage.NewUpstreamMonitorRateLinks(db))

	cipher, err := crypto.NewCipher("test-secret")
	if err != nil {
		t.Fatal(err)
	}
	adminKey, err := cipher.Encrypt("admin-key")
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.NewChannels(db).Create(&storage.Channel{ID: 1, Name: "源渠道", Type: storage.ChannelTypeSub2API, SiteURL: server.URL, Username: "u", PasswordCipher: "x"}); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	target := &storage.UpstreamSyncTarget{Name: "target", BaseURL: server.URL, AdminAPIKeyCipher: adminKey, Enabled: true}
	if err := storage.NewUpstreamSyncTargets(db).Create(target); err != nil {
		t.Fatal(err)
	}
	syncGroup := &storage.UpstreamSyncGroup{
		Name: "status-health", NameTemplate: "status-health", DisplayName: "状态健康", TargetID: target.ID,
		TargetGroupIDsJSON: "[]", Platform: "openai", ModelLimitsMode: "sync_upstream", RateSortDirection: "asc", Enabled: true,
		HealthCheckEnabled: true, HealthFirstTokenThresholdMS: 1000, HealthFailureThreshold: 1, HealthRecoveryThreshold: 1,
		HealthUseUpstreamStatus: true, HealthUpstreamStatusMaxAgeSecond: 300,
	}
	if err := storage.NewUpstreamSyncGroups(db).Create(syncGroup); err != nil {
		t.Fatal(err)
	}
	account := &storage.UpstreamSyncAccount{SyncGroupID: syncGroup.ID, SourceChannelID: 1, SourceGroupID: &groupID, SourceGroupName: "gpt", Enabled: true, SchedulingPolicy: storage.UpstreamSyncSchedulingAuto, HealthCheckMode: storage.UpstreamSyncHealthCheckInherit, HealthTestModel: "gpt-a"}
	if err := db.Create(account).Error; err != nil {
		t.Fatal(err)
	}
	rate := &storage.RateSnapshot{ChannelID: 1, RemoteGroupID: &groupID, ModelName: "gpt", Ratio: 1, FirstSeenAt: time.Now(), LastSeenAt: time.Now()}
	if _, err := storage.NewRates(db).Upsert(rate, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.NewUpstreamMonitorRateLinks(db).Upsert(1, 91, rate.ID); err != nil {
		t.Fatal(err)
	}
	if err := storage.NewUpstreamSyncManagedAccounts(db).Upsert(&storage.UpstreamSyncManagedAccount{SyncGroupID: syncGroup.ID, SyncAccountID: account.ID, SourceChannelID: 1, SourceAPIKeyID: 1, SourceAPIKeyName: "status-health-account-1", TargetAccountID: 10, TargetAccountName: "managed", TargetGroupIDsJSON: "[]"}); err != nil {
		t.Fatal(err)
	}

	svc.RunHealthChecks(context.Background(), 1)
	state, err := storage.NewUpstreamSyncHealth(db).FindStateBySyncAccountID(account.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Status != storage.UpstreamSyncHealthHealthy || state.LastCheckSource != "upstream_status" || state.LastFirstTokenLatencyMS == nil || *state.LastFirstTokenLatencyMS != 321 {
		t.Fatalf("state = %#v", state)
	}
	if fake.monitorCalls != 1 {
		t.Fatalf("monitor reads = %d, want 1", fake.monitorCalls)
	}
	remote.mu.Lock()
	gotTests := append([]string(nil), remote.testModels...)
	remote.mu.Unlock()
	if len(gotTests) != 0 {
		t.Fatalf("scheduled linked status must not run paid real probe, test calls = %#v", gotTests)
	}

	if _, err := svc.CheckSyncAccountHealth(context.Background(), syncGroup.ID, account.ID); err != nil {
		t.Fatalf("manual health check: %v", err)
	}
	remote.mu.Lock()
	gotTests = append([]string(nil), remote.testModels...)
	remote.mu.Unlock()
	if len(gotTests) != 1 {
		t.Fatalf("manual check must run real probe, test calls = %#v", gotTests)
	}
}

func TestScheduledHealthCheckFallsBackWhenLinkedStatusIsStaleOrUnlinked(t *testing.T) {
	for _, tc := range []struct {
		name      string
		linked    bool
		checkedAt time.Time
	}{
		{name: "stale", linked: true, checkedAt: time.Now().Add(-10 * time.Minute)},
		{name: "unlinked", linked: false, checkedAt: time.Now()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openSyncerTestDB(t)
			groupID := int64(1)
			fake := &fakeChannelService{monitorInfo: &connector.UpstreamMonitorInfo{Items: []connector.UpstreamMonitor{{
				ID: 1, Name: "source", Timeline: []connector.UpstreamMonitorTimelinePoint{{Status: "healthy", LatencyMs: intPtr(1), CheckedAt: tc.checkedAt}},
			}}}}
			svc := newTestService(t, db, fake)
			svc.SetUpstreamMonitorRateLinks(storage.NewUpstreamMonitorRateLinks(db))
			rate := &storage.RateSnapshot{ChannelID: 1, RemoteGroupID: &groupID, ModelName: "g", Ratio: 1, FirstSeenAt: time.Now(), LastSeenAt: time.Now()}
			if _, err := storage.NewRates(db).Upsert(rate, nil); err != nil {
				t.Fatal(err)
			}
			if tc.linked {
				if _, err := storage.NewUpstreamMonitorRateLinks(db).Upsert(1, 1, rate.ID); err != nil {
					t.Fatal(err)
				}
			}
			group := storage.UpstreamSyncGroup{HealthCheckEnabled: true, HealthFirstTokenThresholdMS: 1000, HealthUseUpstreamStatus: true, HealthUpstreamStatusMaxAgeSecond: 60}
			account := storage.UpstreamSyncAccount{SourceChannelID: 1, SourceGroupID: &groupID, HealthTestModel: "gpt-a"}
			job := healthProbeJob{group: group, account: account}
			cache := svc.newHealthUpstreamStatusCache([]healthProbeJob{job})
			if _, ok := cache.observation(context.Background(), &group, &account); ok {
				t.Fatal("stale/unlinked upstream monitor must not be accepted")
			}
		})
	}
}

func intPtr(value int) *int { return &value }
