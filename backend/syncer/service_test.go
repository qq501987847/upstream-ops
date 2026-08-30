package syncer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/bejix/upstream-ops/backend/connector/sub2api"
	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/notify"
	"github.com/bejix/upstream-ops/backend/storage"
	"gorm.io/gorm"
)

type fakeChannelService struct {
	keys         []connector.APIKey
	groups       []connector.APIKeyGroup
	searchMiss   bool
	createCount  int
	updateCount  int
	deleteCount  int
	deleteErr    error
	scopeOpens   int
	groupCalls   int
	lastCreate   connector.APIKeyCreateRequest
	lastUpdate   connector.APIKeyUpdateRequest
	monitorInfo  *connector.UpstreamMonitorInfo
	monitorErr   error
	monitorCalls int
}

func TestAPIKeyNeedsUpdate(t *testing.T) {
	groupID := int64(7)
	name := "sync-2"
	group := "临时特惠GPT"
	unlimited := true
	expired := int64(-1)
	key := &connector.APIKey{
		ID:             911,
		Name:           name,
		GroupName:      group,
		GroupID:        &groupID,
		UnlimitedQuota: true,
		ExpiredTime:    -1,
	}
	req := connector.APIKeyUpdateRequest{
		Name:           &name,
		Group:          &group,
		GroupID:        &groupID,
		UnlimitedQuota: &unlimited,
		ExpiredTime:    &expired,
	}
	if apiKeyNeedsUpdate(key, req) {
		t.Fatal("unchanged managed key should not be updated")
	}
	otherGroupID := int64(8)
	req.GroupID = &otherGroupID
	if !apiKeyNeedsUpdate(key, req) {
		t.Fatal("changed group should require an update")
	}
}

func (f *fakeChannelService) RevealAPIKey(ctx context.Context, channelID uint, keyID int64) (string, error) {
	for _, key := range f.keys {
		if key.ID == keyID {
			return key.Key, nil
		}
	}
	return "", fmt.Errorf("key not found: %d", keyID)
}

func (f *fakeChannelService) CreateAPIKey(ctx context.Context, channelID uint, req connector.APIKeyCreateRequest) (*connector.APIKey, error) {
	f.createCount++
	f.lastCreate = req
	key := connector.APIKey{ID: int64(len(f.keys) + 1), Name: req.Name, Key: "sk-created", GroupID: req.GroupID, ModelLimits: req.ModelLimits}
	f.keys = append(f.keys, key)
	return &key, nil
}

func (f *fakeChannelService) UpdateAPIKey(ctx context.Context, channelID uint, keyID int64, req connector.APIKeyUpdateRequest) (*connector.APIKey, error) {
	f.updateCount++
	f.lastUpdate = req
	for i := range f.keys {
		if f.keys[i].ID == keyID {
			if req.Name != nil {
				f.keys[i].Name = *req.Name
			}
			f.keys[i].GroupID = req.GroupID
			if req.ModelLimits != nil {
				f.keys[i].ModelLimits = *req.ModelLimits
			}
			return &f.keys[i], nil
		}
	}
	return nil, fmt.Errorf("key not found: %d", keyID)
}

func (f *fakeChannelService) DeleteAPIKey(ctx context.Context, channelID uint, keyID int64) error {
	f.deleteCount++
	return f.deleteErr
}

func (f *fakeChannelService) ListAPIKeys(ctx context.Context, channelID uint, query connector.APIKeyQuery) (*connector.APIKeyPage, error) {
	items := make([]connector.APIKey, 0, len(f.keys))
	if query.Search != "" && f.searchMiss {
		return &connector.APIKeyPage{Items: items, Total: 0, Page: 1, PageSize: 100}, nil
	}
	for _, key := range f.keys {
		if query.Search == "" || strings.Contains(key.Name, query.Search) {
			items = append(items, key)
		}
	}
	return &connector.APIKeyPage{Items: items, Total: int64(len(items)), Page: 1, PageSize: 100}, nil
}

func (f *fakeChannelService) ListAPIKeyGroups(ctx context.Context, channelID uint) ([]connector.APIKeyGroup, error) {
	f.groupCalls++
	return f.groups, nil
}

func (f *fakeChannelService) GetUpstreamMonitors(ctx context.Context, channelID uint) (*connector.UpstreamMonitorInfo, error) {
	f.monitorCalls++
	if f.monitorErr != nil {
		return nil, f.monitorErr
	}
	if f.monitorInfo == nil {
		return &connector.UpstreamMonitorInfo{Items: []connector.UpstreamMonitor{}}, nil
	}
	return f.monitorInfo, nil
}

// OpenAPIKeyScope 测试桩：作用域直接委托回按渠道 ID 的各方法，cleanup 为空操作。
func (f *fakeChannelService) OpenAPIKeyScope(ctx context.Context, channelID uint) (connector.APIKeyScope, func(), error) {
	f.scopeOpens++
	return &fakeAPIKeyScope{f: f, channelID: channelID}, func() {}, nil
}

type fakeAPIKeyScope struct {
	f         *fakeChannelService
	channelID uint
}

func (s *fakeAPIKeyScope) ListAPIKeys(ctx context.Context, query connector.APIKeyQuery) (*connector.APIKeyPage, error) {
	return s.f.ListAPIKeys(ctx, s.channelID, query)
}

func (s *fakeAPIKeyScope) ListAPIKeyGroups(ctx context.Context) ([]connector.APIKeyGroup, error) {
	return s.f.ListAPIKeyGroups(ctx, s.channelID)
}

func (s *fakeAPIKeyScope) CreateAPIKey(ctx context.Context, req connector.APIKeyCreateRequest) (*connector.APIKey, error) {
	return s.f.CreateAPIKey(ctx, s.channelID, req)
}

func (s *fakeAPIKeyScope) UpdateAPIKey(ctx context.Context, id int64, req connector.APIKeyUpdateRequest) (*connector.APIKey, error) {
	return s.f.UpdateAPIKey(ctx, s.channelID, id, req)
}

func (s *fakeAPIKeyScope) RevealAPIKey(ctx context.Context, id int64) (string, error) {
	return s.f.RevealAPIKey(ctx, s.channelID, id)
}

type adminServerState struct {
	t                *testing.T
	mu               sync.Mutex
	groups           []map[string]any
	accounts         map[int64]map[string]any
	nextAccountID    int64
	createCount      int
	updateCount      int
	accountListCount int
	groupListCount   int
	deleteAccounts   []int64
	deleteGroups     []int64
	updateGroups     []int64
	syncModels       []int64
	failSyncModels   map[int64]bool
	testModels       []string
	failTests        map[int64]string
}

func newAdminServer(t *testing.T) (*httptest.Server, *adminServerState) {
	state := &adminServerState{
		t: t,
		groups: []map[string]any{
			{"id": 101, "name": "tg-low", "platform": "openai", "ratio": 0.06, "status": "active", "sort": 1},
			{"id": 102, "name": "tg-high", "platform": "openai", "ratio": 1.1, "status": "active", "sort": 2},
		},
		accounts:      map[int64]map[string]any{},
		nextAccountID: 10,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/admin/groups/all", state.handleGroups)
	mux.HandleFunc("/api/v1/admin/accounts", state.handleAccounts)
	mux.HandleFunc("/api/v1/admin/accounts/", state.handleAccount)
	mux.HandleFunc("/api/v1/admin/groups/", state.handleGroup)
	srv := httptest.NewServer(mux)
	return srv, state
}

func (s *adminServerState) requireAdminKey(r *http.Request) {
	if r.Header.Get("x-api-key") != "admin-key" {
		s.t.Fatalf("x-api-key = %q", r.Header.Get("x-api-key"))
	}
}

func (s *adminServerState) handleGroups(w http.ResponseWriter, r *http.Request) {
	s.requireAdminKey(r)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.groupListCount++
	respondJSON(w, map[string]any{"code": 0, "data": s.groups})
}

func (s *adminServerState) handleAccounts(w http.ResponseWriter, r *http.Request) {
	s.requireAdminKey(r)
	switch r.Method {
	case http.MethodGet:
		s.mu.Lock()
		defer s.mu.Unlock()
		s.accountListCount++
		items := make([]map[string]any, 0, len(s.accounts))
		for _, account := range s.accounts {
			items = append(items, account)
		}
		respondJSON(w, map[string]any{"code": 0, "data": map[string]any{"items": items}})
	case http.MethodPost:
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.t.Fatalf("decode create body: %v", err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		body["id"] = s.nextAccountID
		body["status"] = "active"
		body["schedulable"] = true
		s.accounts[s.nextAccountID] = body
		s.nextAccountID++
		s.createCount++
		respondJSON(w, map[string]any{"code": 0, "data": body})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *adminServerState) handleAccount(w http.ResponseWriter, r *http.Request) {
	s.requireAdminKey(r)
	id := int64(10)
	rawID := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/accounts/")
	rawID = strings.TrimSuffix(rawID, "/models/sync-upstream")
	rawID = strings.TrimSuffix(rawID, "/schedulable")
	rawID = strings.TrimSuffix(rawID, "/models")
	rawID = strings.TrimSuffix(rawID, "/test")
	if _, err := fmt.Sscanf(rawID, "%d", &id); err != nil {
		s.t.Fatalf("parse account id: %v", err)
	}
	if strings.HasSuffix(r.URL.Path, "/schedulable") {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			Schedulable bool `json:"schedulable"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.t.Fatalf("decode schedulable body: %v", err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		account, ok := s.accounts[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			respondJSON(w, map[string]any{"code": 1, "message": "account not found"})
			return
		}
		account["schedulable"] = body.Schedulable
		respondJSON(w, map[string]any{"code": 0, "data": account})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/models/sync-upstream") {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.failSyncModels[id] {
			respondJSON(w, map[string]any{"code": 1, "message": "sync upstream models failed"})
			return
		}
		s.syncModels = append(s.syncModels, id)
		respondJSON(w, map[string]any{
			"code": 0,
			"data": map[string]any{"models": []map[string]any{{"id": "gpt-a"}, {"id": "gpt-b"}}},
		})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/models") {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		respondJSON(w, map[string]any{
			"code": 0,
			"data": []map[string]any{{"id": "gpt-a"}, {"id": "gpt-b"}},
		})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/test") {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			ModelID string `json:"model_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.t.Fatalf("decode test body: %v", err)
		}
		s.mu.Lock()
		s.testModels = append(s.testModels, fmt.Sprintf("%d:%s", id, body.ModelID))
		failReason := s.failTests[id]
		s.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: {\"type\":\"test_start\",\"model\":%q}\n\n", body.ModelID)
		if failReason != "" {
			_, _ = fmt.Fprintf(w, "data: {\"type\":\"error\",\"error\":%q}\n\n", failReason)
			return
		}
		_, _ = w.Write([]byte("data: {\"type\":\"content\",\"text\":\"pong\"}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"test_complete\",\"success\":true}\n\n"))
		return
	}
	switch r.Method {
	case http.MethodPut:
		s.mu.Lock()
		defer s.mu.Unlock()
		if _, ok := s.accounts[id]; !ok {
			w.WriteHeader(http.StatusNotFound)
			respondJSON(w, map[string]any{"code": 1, "message": "account not found"})
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.t.Fatalf("decode update body: %v", err)
		}
		if schedulable, ok := s.accounts[id]["schedulable"]; ok {
			body["schedulable"] = schedulable
		}
		body["id"] = id
		s.accounts[id] = body
		s.updateCount++
		respondJSON(w, map[string]any{"code": 0, "data": body})
	case http.MethodDelete:
		s.mu.Lock()
		defer s.mu.Unlock()
		s.deleteAccounts = append(s.deleteAccounts, id)
		delete(s.accounts, id)
		respondJSON(w, map[string]any{"code": 0, "data": map[string]any{}})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (s *adminServerState) handleGroup(w http.ResponseWriter, r *http.Request) {
	s.requireAdminKey(r)
	id := int64(0)
	if _, err := fmt.Sscanf(strings.TrimPrefix(r.URL.Path, "/api/v1/admin/groups/"), "%d", &id); err != nil {
		s.t.Fatalf("parse group id: %v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.Method {
	case http.MethodDelete:
		s.deleteGroups = append(s.deleteGroups, id)
		respondJSON(w, map[string]any{"code": 0, "data": map[string]any{}})
	case http.MethodPut:
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			s.t.Fatalf("decode group update body: %v", err)
		}
		if rate, ok := body["rate_multiplier"]; ok {
			body["ratio"] = rate
		}
		body["id"] = id
		for i := range s.groups {
			if fmt.Sprint(s.groups[i]["id"]) == fmt.Sprint(id) {
				s.groups[i] = body
				break
			}
		}
		s.updateGroups = append(s.updateGroups, id)
		respondJSON(w, map[string]any{"code": 0, "data": body})
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func respondJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func openSyncerTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := storage.Open(storage.DBConfig{
		Driver: storage.DBDriverSQLite,
		Path:   filepath.Join(t.TempDir(), "syncer-test.db"),
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := storage.AutoMigrate(db); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func newTestService(t *testing.T, db *gorm.DB, fake *fakeChannelService) *Service {
	t.Helper()
	c, err := crypto.NewCipher("test-secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	return New(
		storage.NewChannels(db),
		storage.NewRates(db),
		c,
		fake,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		storage.NewUpstreamSyncTargets(db),
		storage.NewUpstreamSyncTargetGroups(db),
		storage.NewUpstreamSyncGroups(db),
		storage.NewUpstreamSyncAccounts(db),
		storage.NewUpstreamSyncManagedAccounts(db),
		storage.NewUpstreamSyncLogs(db),
		storage.NewUpstreamSyncHealth(db),
	)
}

func TestSyncAllOnRateScanSkipsWhenNoChangedChannels(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)
	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "rate-scan-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	// 无变化：整轮跳过，不打 Admin。
	svc.SyncAllOnRateScan(context.Background(), nil)
	svc.SyncAllOnRateScan(context.Background(), []uint{})
	if admin.createCount != 0 {
		t.Fatalf("empty changed should not create accounts, createCount=%d", admin.createCount)
	}

	// 无关渠道变化：不同步本分组。
	svc.SyncAllOnRateScan(context.Background(), []uint{ch.ID + 99})
	if admin.createCount != 0 {
		t.Fatalf("unrelated channel change should not apply group, createCount=%d", admin.createCount)
	}

	// 源渠道有变化：才 Apply。
	svc.SyncAllOnRateScan(context.Background(), []uint{ch.ID})
	if admin.createCount != 1 {
		t.Fatalf("matching channel change should apply once, createCount=%d", admin.createCount)
	}
	logs, total, err := storage.NewUpstreamSyncLogs(db).ListPageBySyncGroupID(rule.ID, 1, 10)
	if err != nil {
		t.Fatalf("list logs: %v", err)
	}
	if total != 1 || len(logs) != 1 || !logs[0].Success {
		t.Fatalf("logs after matching change = total %d %#v", total, logs)
	}
}

func TestSyncAllOnRateScanRetriesPersistedTransientFailureWithoutNewRateChange(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)
	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "retry-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID: ch.ID,
			SourceGroupID:   &sourceGroupID,
			RateConvertMode: "raw",
			Enabled:         true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	failedAt := time.Now().Add(-10 * time.Minute)
	if err := storage.NewUpstreamSyncGroups(db).UpdateStatus(rule.ID, "failed", "status 502: upstream unavailable", nil); err != nil {
		t.Fatalf("mark sync group failed: %v", err)
	}
	if err := storage.NewUpstreamSyncLogs(db).Append(&storage.UpstreamSyncLog{
		SyncGroupID: rule.ID,
		TargetID:    target.ID,
		Action:      "apply",
		Success:     false,
		Message:     "status 502: upstream unavailable",
		CreatedAt:   failedAt,
	}); err != nil {
		t.Fatalf("append failed sync log: %v", err)
	}

	// No channel is newly changed, but the persisted transient failure must be
	// compensated automatically after its backoff window.
	svc.SyncAllOnRateScan(context.Background(), nil)
	if admin.createCount != 1 {
		t.Fatalf("transient failed sync was not retried, createCount=%d", admin.createCount)
	}
	stored, err := storage.NewUpstreamSyncGroups(db).FindByID(rule.ID)
	if err != nil {
		t.Fatalf("find sync group: %v", err)
	}
	if stored.ApplyStatus != "applied" {
		t.Fatalf("apply status = %q, want applied", stored.ApplyStatus)
	}
}

func TestSyncAllOnRateScanUsesLocalDesiredHashBeforeCallingAdmin(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)
	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:    "local-hash-{同步分组ID}",
		TargetID:        target.ID,
		TargetGroupIDs:  []uint{groups[0].ID},
		Platform:        "openai",
		ModelLimitsMode: "custom",
		ModelLimits:     "gpt-4o",
		Accounts: []SyncAccountDTO{{
			SourceChannelID: ch.ID,
			SourceGroupID:   &sourceGroupID,
			RateConvertMode: "raw",
			Enabled:         true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	now := time.Now()
	rates := storage.NewRates(db)
	if _, err := rates.Upsert(&storage.RateSnapshot{
		ChannelID: ch.ID, RemoteGroupID: &sourceGroupID, ModelName: "source-low", Ratio: 0.06, LastSeenAt: now,
	}, nil); err != nil {
		t.Fatalf("seed rate: %v", err)
	}

	svc.SyncAllOnRateScan(context.Background(), []uint{ch.ID})
	if admin.createCount != 1 {
		t.Fatalf("first scan createCount=%d, want 1", admin.createCount)
	}
	accountLists := admin.accountListCount
	groupLists := admin.groupListCount
	scopeOpens := fake.scopeOpens

	// 扫描器可能报告同一渠道内其它分组变化；本账号本地期望状态没变时，
	// 不应再登录源站，也不应访问 Sub2API Admin。
	svc.SyncAllOnRateScan(context.Background(), []uint{ch.ID})
	if admin.accountListCount != accountLists || admin.groupListCount != groupLists {
		t.Fatalf("unchanged local desired state still called admin: accounts %d->%d, groups %d->%d", accountLists, admin.accountListCount, groupLists, admin.groupListCount)
	}
	if fake.scopeOpens != scopeOpens {
		t.Fatalf("unchanged local desired state opened source scope: %d->%d", scopeOpens, fake.scopeOpens)
	}

	current, err := rates.ListByChannel(ch.ID)
	if err != nil || len(current) != 1 {
		t.Fatalf("load current rate: %#v, %v", current, err)
	}
	fake.groups[0].Ratio = 0.12
	if _, err := rates.Upsert(&storage.RateSnapshot{
		ChannelID: ch.ID, RemoteGroupID: &sourceGroupID, ModelName: "source-low", Ratio: 0.12, LastSeenAt: now.Add(time.Second),
	}, &current[0]); err != nil {
		t.Fatalf("update rate: %v", err)
	}
	svc.SyncAllOnRateScan(context.Background(), []uint{ch.ID})
	if admin.updateCount != 1 {
		t.Fatalf("changed desired rate updateCount=%d, want 1", admin.updateCount)
	}
	stored, err := storage.NewUpstreamSyncGroups(db).FindByID(rule.ID)
	if err != nil || stored.RateScanDesiredHash == "" {
		t.Fatalf("stored desired hash = %q, err=%v", stored.RateScanDesiredHash, err)
	}
}

func TestAdminAccountConfigChanged(t *testing.T) {
	loadFactor := 50
	base := sub2api.AdminAccount{
		Name:           "acc",
		Platform:       "openai",
		Type:           "apikey",
		Status:         "active",
		Priority:       1,
		RateMultiplier: 0.06,
		LoadFactor:     &loadFactor,
		Concurrency:    2,
		GroupIDs:       []int64{101},
	}
	same := base
	if adminAccountConfigChanged(&base, &same) {
		t.Fatal("identical config should not be changed")
	}
	// Notes 不参与比较
	withNotes := base
	withNotes.Notes = "不同备注"
	if adminAccountConfigChanged(&base, &withNotes) {
		t.Fatal("notes-only diff should not count as config change")
	}
	rateChanged := base
	rateChanged.RateMultiplier = 0.12
	if !adminAccountConfigChanged(&base, &rateChanged) {
		t.Fatal("rate multiplier change should count")
	}
	if !adminAccountConfigChanged(nil, &base) {
		t.Fatal("nil previous should count as changed")
	}
}

func TestSyncAllOnRateScanSkipsDisabledTarget(t *testing.T) {
	db := openSyncerTestDB(t)
	svc := newTestService(t, db, &fakeChannelService{})
	target, err := svc.CreateTarget(context.Background(), TargetInput{
		Name:        "target",
		BaseURL:     "https://sub2api.example",
		AdminAPIKey: "admin-key",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	target, err = svc.UpdateTarget(context.Background(), target.ID, TargetInput{
		Name:    target.Name,
		BaseURL: target.BaseURL,
		Enabled: false,
	})
	if err != nil {
		t.Fatalf("disable target: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:    "cron-{同步分组ID}",
		TargetID:        target.ID,
		Platform:        "openai",
		ModelLimitsMode: "all",
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	svc.SyncAllOnRateScan(context.Background(), []uint{1})

	logs, total, err := storage.NewUpstreamSyncLogs(db).ListPageBySyncGroupID(rule.ID, 1, 10)
	if err != nil {
		t.Fatalf("list logs: %v", err)
	}
	if total != 0 || len(logs) != 0 {
		t.Fatalf("logs = total %d %#v", total, logs)
	}
}

func TestSyncAllOnRateScanSkipsDisabledSyncGroupOnly(t *testing.T) {
	db := openSyncerTestDB(t)
	svc := newTestService(t, db, &fakeChannelService{})
	target, err := svc.CreateTarget(context.Background(), TargetInput{
		Name:        "target",
		BaseURL:     "https://sub2api.example",
		AdminAPIKey: "admin-key",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:    "cron-{同步分组ID}",
		TargetID:        target.ID,
		Platform:        "openai",
		ModelLimitsMode: "all",
		Enabled:         ptrBool(false),
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	svc.SyncAllOnRateScan(context.Background(), []uint{1})

	logs, total, err := storage.NewUpstreamSyncLogs(db).ListPageBySyncGroupID(rule.ID, 1, 10)
	if err != nil {
		t.Fatalf("list logs: %v", err)
	}
	if total != 0 || len(logs) != 0 {
		t.Fatalf("logs = total %d %#v", total, logs)
	}

	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("manual apply: %v", err)
	}
	logs, total, err = storage.NewUpstreamSyncLogs(db).ListPageBySyncGroupID(rule.ID, 1, 10)
	if err != nil {
		t.Fatalf("list logs after manual apply: %v", err)
	}
	if total != 1 || len(logs) != 1 || logs[0].Message != "no sync accounts" {
		t.Fatalf("manual apply logs = total %d %#v", total, logs)
	}
}

func seedChannel(t *testing.T, db *gorm.DB) *storage.Channel {
	return seedChannelWithType(t, db, storage.ChannelTypeSub2API)
}

func seedChannelWithType(t *testing.T, db *gorm.DB, typ storage.ChannelType) *storage.Channel {
	t.Helper()
	ch := &storage.Channel{
		Name:           "source",
		Type:           typ,
		SiteURL:        "https://source.example",
		PasswordCipher: "cipher",
	}
	if err := storage.NewChannels(db).Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	return ch
}

func TestListSourceModelsUsesSourceChannelKey(t *testing.T) {
	db := openSyncerTestDB(t)
	sourceGroupID := int64(21)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Fatalf("path = %q, want /v1/models", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sk-source" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		respondJSON(w, map[string]any{"data": []map[string]any{{"id": "gpt-a"}, {"id": "gpt-b"}}})
	}))
	defer gateway.Close()

	ch := &storage.Channel{
		Name:    "source",
		Type:    storage.ChannelTypeSub2API,
		SiteURL: gateway.URL,
	}
	if err := storage.NewChannels(db).Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	fake := &fakeChannelService{
		keys: []connector.APIKey{{
			ID:      7,
			Name:    "source-key",
			Key:     "sk-source",
			Status:  "active",
			GroupID: &sourceGroupID,
		}},
	}
	svc := newTestService(t, db, fake)

	models, err := svc.ListSourceModels(context.Background(), SourceModelsInput{
		ChannelID:     ch.ID,
		SourceGroupID: &sourceGroupID,
		Platform:      "openai",
	})
	if err != nil {
		t.Fatalf("list source models: %v", err)
	}
	if strings.Join(models, ",") != "gpt-a,gpt-b" {
		t.Fatalf("models = %#v", models)
	}
	// 列 Key + 取明文应只打开一次作用域（即只做一次连接器准备）。
	if fake.scopeOpens != 1 {
		t.Fatalf("scopeOpens = %d, want 1", fake.scopeOpens)
	}
}

func TestListSourceModelsUsesChannelAPIBaseURL(t *testing.T) {
	db := openSyncerTestDB(t)
	sourceGroupID := int64(21)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Fatalf("path = %q, want /v1/models", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sk-source" {
			t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
		}
		respondJSON(w, map[string]any{"data": []map[string]any{{"id": "gpt-api-base"}}})
	}))
	defer gateway.Close()

	ch := &storage.Channel{
		Name:       "source-api-base",
		Type:       storage.ChannelTypeSub2API,
		SiteURL:    "http://127.0.0.1:1/site",
		APIBaseURL: gateway.URL,
	}
	if err := storage.NewChannels(db).Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	fake := &fakeChannelService{
		keys: []connector.APIKey{{
			ID:      7,
			Name:    "source-key",
			Key:     "sk-source",
			Status:  "active",
			GroupID: &sourceGroupID,
		}},
	}
	svc := newTestService(t, db, fake)

	models, err := svc.ListSourceModels(context.Background(), SourceModelsInput{
		ChannelID:     ch.ID,
		SourceGroupID: &sourceGroupID,
		Platform:      "openai",
	})
	if err != nil {
		t.Fatalf("list source models: %v", err)
	}
	if strings.Join(models, ",") != "gpt-api-base" {
		t.Fatalf("models = %#v", models)
	}
}

func TestListSourceModelsDoesNotFallbackToOtherGroupKey(t *testing.T) {
	db := openSyncerTestDB(t)
	sourceGroupID := int64(8)
	otherGroupID := int64(2)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, map[string]any{"data": []map[string]any{{"id": "gpt-a"}}})
	}))
	defer gateway.Close()

	ch := &storage.Channel{
		Name:    "source",
		Type:    storage.ChannelTypeSub2API,
		SiteURL: gateway.URL,
	}
	if err := storage.NewChannels(db).Create(ch); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	fake := &fakeChannelService{
		keys: []connector.APIKey{{
			ID:      7,
			Name:    "other-group-key",
			Key:     "sk-other",
			Status:  "active",
			GroupID: &otherGroupID,
		}},
	}
	svc := newTestService(t, db, fake)

	_, err := svc.ListSourceModels(context.Background(), SourceModelsInput{
		ChannelID:     ch.ID,
		SourceGroupID: &sourceGroupID,
		Platform:      "openai",
	})
	if err == nil || err.Error() != "当前源分组没有可用 API Key，请先创建或应用同步账号" {
		t.Fatalf("error = %v", err)
	}
}

func TestEnsureSourceAPIKeySetsNewAPIDefaults(t *testing.T) {
	db := openSyncerTestDB(t)
	ch := seedChannelWithType(t, db, storage.ChannelTypeNewAPI)
	fake := &fakeChannelService{}
	svc := newTestService(t, db, fake)

	syncGroup := &storage.UpstreamSyncGroup{Name: "sync-1"}
	syncAccount := &storage.UpstreamSyncAccount{
		SourceChannelID: ch.ID,
		SourceGroupName: "Codex Plus",
	}

	scope := &fakeAPIKeyScope{f: fake, channelID: ch.ID}
	if _, _, err := svc.ensureSourceAPIKey(context.Background(), scope, syncGroup, syncAccount, syncGroup.Name); err != nil {
		t.Fatalf("create ensureSourceAPIKey: %v", err)
	}
	if fake.lastCreate.UnlimitedQuota == nil || !*fake.lastCreate.UnlimitedQuota {
		t.Fatalf("create unlimited_quota = %#v", fake.lastCreate.UnlimitedQuota)
	}
	if fake.lastCreate.ExpiredTime == nil || *fake.lastCreate.ExpiredTime != -1 {
		t.Fatalf("create expired_time = %#v", fake.lastCreate.ExpiredTime)
	}

	if _, _, err := svc.ensureSourceAPIKey(context.Background(), scope, syncGroup, syncAccount, syncGroup.Name); err != nil {
		t.Fatalf("update ensureSourceAPIKey: %v", err)
	}
	if fake.lastUpdate.UnlimitedQuota == nil || !*fake.lastUpdate.UnlimitedQuota {
		t.Fatalf("update unlimited_quota = %#v", fake.lastUpdate.UnlimitedQuota)
	}
	if fake.lastUpdate.ExpiredTime == nil || *fake.lastUpdate.ExpiredTime != -1 {
		t.Fatalf("update expired_time = %#v", fake.lastUpdate.ExpiredTime)
	}
}

func TestEnsureSourceAPIKeyFallsBackToFullListWhenSearchMisses(t *testing.T) {
	db := openSyncerTestDB(t)
	ch := seedChannelWithType(t, db, storage.ChannelTypeNewAPI)
	fake := &fakeChannelService{
		searchMiss: true,
		keys: []connector.APIKey{{
			ID:   1864,
			Name: "Plus-4",
			Key:  "sk-existing",
		}},
	}
	svc := newTestService(t, db, fake)

	syncGroup := &storage.UpstreamSyncGroup{Name: "Plus-4"}
	syncAccount := &storage.UpstreamSyncAccount{
		SourceChannelID: ch.ID,
		SourceGroupName: "Codex Plus",
	}

	key, secret, err := svc.ensureSourceAPIKey(context.Background(), &fakeAPIKeyScope{f: fake, channelID: ch.ID}, syncGroup, syncAccount, syncGroup.Name)
	if err != nil {
		t.Fatalf("ensureSourceAPIKey: %v", err)
	}
	if key.ID != 1864 || secret != "sk-existing" {
		t.Fatalf("reused key = %#v, secret = %q", key, secret)
	}
	if fake.createCount != 0 || fake.updateCount != 1 {
		t.Fatalf("createCount=%d updateCount=%d", fake.createCount, fake.updateCount)
	}
}

func TestEnsureSourceAPIKeyMigratesLegacySharedKeyWithoutRebindingIt(t *testing.T) {
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	legacyGroupID := int64(44)
	desiredGroupID := int64(59)
	fake := &fakeChannelService{keys: []connector.APIKey{{
		ID: 20047, Name: "sync-2", Key: "sk-legacy", GroupID: &legacyGroupID,
	}}}
	svc := newTestService(t, db, fake)
	syncGroup := &storage.UpstreamSyncGroup{ID: 2, Name: "sync-2"}
	syncAccount := &storage.UpstreamSyncAccount{
		ID: 24, SourceChannelID: ch.ID,
		SourceGroupID: &desiredGroupID, SourceGroupName: "low",
	}
	if err := storage.NewUpstreamSyncManagedAccounts(db).Upsert(&storage.UpstreamSyncManagedAccount{
		SyncGroupID: 2, SyncAccountID: syncAccount.ID,
		SourceAPIKeyID: 20047, SourceAPIKeyName: "sync-2",
		TargetAccountID: 2036,
	}); err != nil {
		t.Fatalf("seed legacy mapping: %v", err)
	}
	desiredName := sourceAPIKeyName(syncGroup, syncAccount)
	key, _, err := svc.ensureSourceAPIKey(context.Background(), &fakeAPIKeyScope{f: fake, channelID: ch.ID}, syncGroup, syncAccount, desiredName)
	if err != nil {
		t.Fatalf("ensure source key: %v", err)
	}
	if fake.createCount != 1 || fake.updateCount != 0 {
		t.Fatalf("legacy key must stay untouched; create/update = %d/%d", fake.createCount, fake.updateCount)
	}
	if key.ID == 20047 || key.Name != desiredName || key.GroupID == nil || *key.GroupID != desiredGroupID {
		t.Fatalf("migrated key = %#v", key)
	}
	if fake.keys[0].Name != "sync-2" || fake.keys[0].GroupID == nil || *fake.keys[0].GroupID != legacyGroupID {
		t.Fatalf("legacy shared key was modified: %#v", fake.keys[0])
	}
}

func TestApplySyncGroupCreatesThenUpdatesManagedAccount(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	lowerSourceGroupID := int64(2)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{
			{ID: &lowerSourceGroupID, Name: "source-lower", Ratio: 0.01},
			{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06},
		},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:    "sync-{同步分组ID}-{渠道ID}-{源分组ID}",
		TargetID:        target.ID,
		TargetGroupIDs:  []uint{groups[0].ID},
		Platform:        "openai",
		ModelLimitsMode: "custom",
		ModelLimits:     "gpt-4o\nclaude-3",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			Concurrency:      2,
			Weight:           50,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	if rule.Name != fmt.Sprintf("sync-%d-%d-%d", rule.ID, ch.ID, sourceGroupID) {
		t.Fatalf("sync group name = %q", rule.Name)
	}
	if len(rule.Accounts) != 1 || rule.Accounts[0].RateConvertMode != "raw" {
		t.Fatalf("accounts = %#v", rule.Accounts)
	}

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if !log.Success {
		t.Fatalf("first apply log = %#v", log)
	}
	if admin.createCount != 1 || admin.updateCount != 0 {
		t.Fatalf("after create: account create/update = %d/%d, want 1/0", admin.createCount, admin.updateCount)
	}

	// 配置未变：应跳过 UpdateAccount，且不追加变动日志。
	log, err = svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group again: %v", err)
	}
	if !log.Success {
		t.Fatalf("second apply log = %#v", log)
	}
	for _, want := range []string{"同步分组", "目标上游", "成功账号", "账号1", "倍率 0.06", "权重 50", "并发 2", "跳过"} {
		if !strings.Contains(log.Message, want) {
			t.Fatalf("unchanged apply log missing %q: %s", want, log.Message)
		}
	}
	if admin.updateCount != 0 {
		t.Fatalf("unchanged apply should not update remote account, updateCount=%d", admin.updateCount)
	}
	logs, _, err := svc.ListSyncGroupLogs(rule.ID, 1, 10)
	if err != nil {
		t.Fatalf("list logs: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("logs len = %d, want 1 (unchanged apply does not append)", len(logs))
	}

	// 源分组倍率变化后应真正 Update。
	fake.groups = []connector.APIKeyGroup{
		{ID: &lowerSourceGroupID, Name: "source-lower", Ratio: 0.01},
		{ID: &sourceGroupID, Name: "source-low", Ratio: 0.12},
	}
	log, err = svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply after rate change: %v", err)
	}
	if !log.Success {
		t.Fatalf("rate-change apply log = %#v", log)
	}
	if admin.updateCount != 1 {
		t.Fatalf("rate-change apply updateCount=%d, want 1", admin.updateCount)
	}
	if !strings.Contains(log.Message, "倍率 0.12") {
		t.Fatalf("rate-change apply missing new rate: %s", log.Message)
	}
	if fake.createCount != 1 || fake.updateCount != 0 {
		t.Fatalf("unchanged source key create/update = %d/%d, want 1/0", fake.createCount, fake.updateCount)
	}
	if fake.lastCreate.GroupID == nil || *fake.lastCreate.GroupID != sourceGroupID {
		t.Fatalf("create group id = %#v", fake.lastCreate.GroupID)
	}
	wantSourceKeyName := fmt.Sprintf("%s-account-%d", rule.Name, rule.Accounts[0].ID)
	if fake.lastCreate.Name != wantSourceKeyName {
		t.Fatalf("source key name = %q, want %q", fake.lastCreate.Name, wantSourceKeyName)
	}
	if fake.lastCreate.ModelLimitsEnabled != nil || fake.lastCreate.ModelLimits != "" || fake.lastUpdate.ModelLimits != nil {
		t.Fatalf("source key model limits should not be written: create=%#v/%q update=%#v", fake.lastCreate.ModelLimitsEnabled, fake.lastCreate.ModelLimits, fake.lastUpdate.ModelLimits)
	}
	account := admin.accounts[10]
	if account["name"] != "同步-source-source-low-0.12" {
		t.Fatalf("account name = %#v", account["name"])
	}
	if account["priority"] != float64(1) {
		t.Fatalf("priority = %#v, want 1", account["priority"])
	}
	if account["rate_multiplier"] != float64(0.12) {
		t.Fatalf("rate multiplier = %#v, want 0.12", account["rate_multiplier"])
	}
	if account["load_factor"] != float64(0) {
		t.Fatalf("load factor = %#v, want 0 to clear the override", account["load_factor"])
	}
	credentials := account["credentials"].(map[string]any)
	if credentials["api_key"] != "sk-created" || credentials["base_url"] != ch.SiteURL {
		t.Fatalf("credentials = %#v", credentials)
	}
	modelMapping := credentials["model_mapping"].(map[string]any)
	if modelMapping["gpt-4o"] != "gpt-4o" || modelMapping["claude-3"] != "claude-3" {
		t.Fatalf("model mapping = %#v", modelMapping)
	}
}

func TestApplySyncGroupRenamesLegacyRemoteAccountWithoutMapping(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:    "legacy-{同步分组ID}",
		TargetID:        target.ID,
		TargetGroupIDs:  []uint{groups[0].ID},
		Platform:        "openai",
		ModelLimitsMode: "custom",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	legacyName := fmt.Sprintf("%s-账号1 [%s]", rule.Name, ch.Name)
	admin.accounts[99] = map[string]any{
		"id":          int64(99),
		"name":        legacyName,
		"platform":    "openai",
		"type":        "apikey",
		"status":      "active",
		"schedulable": true,
		"credentials": map[string]any{},
		"group_ids":   []int64{101},
	}

	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if admin.createCount != 0 || admin.updateCount != 1 {
		t.Fatalf("remote account create/update = %d/%d, want 0/1", admin.createCount, admin.updateCount)
	}
	if len(admin.deleteAccounts) != 0 {
		t.Fatalf("deleted accounts = %#v, want none", admin.deleteAccounts)
	}
	account, ok := admin.accounts[99]
	if !ok {
		t.Fatal("legacy remote account was recreated instead of updated")
	}
	if account["name"] != "同步-source-source-low-0.06" {
		t.Fatalf("renamed account = %#v", account["name"])
	}
	if _, ok := admin.accounts[10]; ok {
		t.Fatal("new remote account was created during legacy rename")
	}
	managed, err := storage.NewUpstreamSyncManagedAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list managed accounts: %v", err)
	}
	if len(managed) != 1 || managed[0].TargetAccountID != 99 {
		t.Fatalf("managed account mapping = %#v", managed)
	}
}

func TestApplySyncGroupRestoresSchedulableAfterReEnableAccount(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "reenable-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("first apply: %v", err)
	}

	rule.Accounts[0].Enabled = false
	rule, err = svc.UpdateSyncGroup(rule.ID, *rule)
	if err != nil {
		t.Fatalf("disable sync account: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("disable apply: %v", err)
	}
	if admin.accounts[10]["status"] != "inactive" || admin.accounts[10]["schedulable"] != false {
		t.Fatalf("disabled remote account = %#v", admin.accounts[10])
	}
	updateCountAfterDisable := admin.updateCount
	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("repeat disabled apply: %v", err)
	}
	if strings.Contains(log.Message, "已自动禁用") || strings.Contains(log.Message, "变动账号") {
		t.Fatalf("repeat disabled apply should not report changes: %q", log.Message)
	}
	if admin.updateCount != updateCountAfterDisable {
		t.Fatalf("repeat disabled apply updated remote account %d times, want %d", admin.updateCount, updateCountAfterDisable)
	}

	rule.Accounts[0].Enabled = true
	rule, err = svc.UpdateSyncGroup(rule.ID, *rule)
	if err != nil {
		t.Fatalf("enable sync account: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("reenable apply: %v", err)
	}
	if admin.accounts[10]["status"] != "active" || admin.accounts[10]["schedulable"] != true {
		t.Fatalf("reenabled remote account = %#v", admin.accounts[10])
	}
}

func TestApplySyncGroupKeepsActiveAccountPausedBySchedulingPolicy(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "schedule-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
			SchedulingPolicy: storage.UpstreamSyncSchedulingPaused,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply paused policy: %v", err)
	}
	if admin.accounts[10]["status"] != "active" || admin.accounts[10]["schedulable"] != false {
		t.Fatalf("paused remote account = %#v", admin.accounts[10])
	}
	if !strings.Contains(log.Message, "按调度策略保持暂停") {
		t.Fatalf("paused apply log = %q", log.Message)
	}
	stored, err := storage.NewUpstreamSyncAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil || len(stored) != 1 || stored[0].SchedulingPolicy != storage.UpstreamSyncSchedulingPaused {
		t.Fatalf("stored scheduling policy = %#v, err=%v", stored, err)
	}

	rule.Accounts[0].SchedulingPolicy = storage.UpstreamSyncSchedulingAuto
	rule, err = svc.UpdateSyncGroup(rule.ID, *rule)
	if err != nil {
		t.Fatalf("resume scheduling policy: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("apply auto policy: %v", err)
	}
	if admin.accounts[10]["status"] != "active" || admin.accounts[10]["schedulable"] != true {
		t.Fatalf("resumed remote account = %#v", admin.accounts[10])
	}
}

func TestApplySyncGroupRateProtectionUsesPauseAndResumeThresholds(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source", Ratio: 0.09}},
	}
	svc := newTestService(t, db, fake)
	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:                 "rate-guard-{同步分组ID}",
		TargetID:                     target.ID,
		TargetGroupIDs:               []uint{groups[0].ID},
		Platform:                     "openai",
		ModelLimitsMode:              "custom",
		ModelLimits:                  "gpt-a",
		AccountRateProtectionEnabled: true,
		AccountRatePauseThreshold:    0.08,
		AccountRateResumeThreshold:   0.06,
		Accounts:                     []SyncAccountDTO{{SourceChannelID: ch.ID, SourceGroupID: &sourceGroupID, RateConvertMode: "raw", RateConvertValue: 1, Enabled: true}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply above pause threshold: %v", err)
	}
	if admin.accounts[10]["status"] != "active" || admin.accounts[10]["schedulable"] != false {
		t.Fatalf("rate-protected account = %#v", admin.accounts[10])
	}
	if !strings.Contains(log.Message, "达到暂停阈值") {
		t.Fatalf("pause log = %q", log.Message)
	}

	fake.groups[0].Ratio = 0.07
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("apply in hysteresis range: %v", err)
	}
	if admin.accounts[10]["schedulable"] != false {
		t.Fatalf("hysteresis should preserve pause: %#v", admin.accounts[10])
	}

	fake.groups[0].Ratio = 0.05
	log, err = svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply below resume threshold: %v", err)
	}
	if admin.accounts[10]["schedulable"] != true {
		t.Fatalf("rate-protected account did not resume: %#v", admin.accounts[10])
	}
	if !strings.Contains(log.Message, "回落到恢复阈值") {
		t.Fatalf("resume log = %q", log.Message)
	}
}

func TestApplySyncGroupAdjustsAndRestoresTargetGroupRate(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	firstGroupID := int64(1)
	secondGroupID := int64(2)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{
			{ID: &firstGroupID, Name: "source-high", Ratio: 0.12},
			{ID: &secondGroupID, Name: "source-low", Ratio: 0.08},
		},
	}
	svc := newTestService(t, db, fake)
	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:                     "group-rate-{同步分组ID}",
		TargetID:                         target.ID,
		TargetGroupIDs:                   []uint{groups[0].ID},
		Platform:                         "openai",
		ModelLimitsMode:                  "custom",
		ModelLimits:                      "gpt-a",
		TargetGroupRateAdjustmentEnabled: true,
		TargetGroupRateAverageThreshold:  0.11,
		TargetGroupRateHighThreshold:     0.1,
		TargetGroupRateHighPercentage:    50,
		TargetGroupRateAdjustedValue:     0.2,
		TargetGroupRateRestoreEnabled:    true,
		TargetGroupRateCooldownMinutes:   10,
		Accounts: []SyncAccountDTO{
			{SourceChannelID: ch.ID, SourceGroupID: &firstGroupID, RateConvertMode: "raw", RateConvertValue: 1, Enabled: true},
			{SourceChannelID: ch.ID, SourceGroupID: &secondGroupID, RateConvertMode: "raw", RateConvertValue: 1, Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply triggered adjustment: %v", err)
	}
	if got := admin.groups[0]["ratio"]; got != float64(0.2) {
		t.Fatalf("adjusted target group ratio = %#v", got)
	}
	if len(admin.updateGroups) != 1 || !strings.Contains(log.Message, "自动调价已触发") {
		t.Fatalf("adjustment updates/log = %#v / %q", admin.updateGroups, log.Message)
	}
	stored, err := storage.NewUpstreamSyncGroups(db).FindByID(rule.ID)
	if err != nil || !stored.TargetGroupRateAdjustmentActive || !strings.Contains(stored.TargetGroupRateBaselineJSON, "0.06") {
		t.Fatalf("active adjustment state = %#v, err=%v", stored, err)
	}

	fake.groups[0].Ratio = 0.04
	fake.groups[1].Ratio = 0.05
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("apply during adjustment cooldown: %v", err)
	}
	if got := admin.groups[0]["ratio"]; got != float64(0.2) || len(admin.updateGroups) != 1 {
		t.Fatalf("cooldown should keep adjusted ratio: ratio=%#v updates=%#v", got, admin.updateGroups)
	}
	changedAt := time.Now().Add(-11 * time.Minute)
	if err := storage.NewUpstreamSyncGroups(db).UpdateRateAdjustmentState(rule.ID, stored.TargetGroupRateBaselineJSON, true, &changedAt); err != nil {
		t.Fatalf("backdate adjustment cooldown: %v", err)
	}
	log, err = svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply restored adjustment: %v", err)
	}
	if got := admin.groups[0]["ratio"]; got != float64(0.06) {
		state, _ := storage.NewUpstreamSyncGroups(db).FindByID(rule.ID)
		t.Fatalf("restored target group ratio = %#v, log=%q, updates=%#v, state=%#v", got, log.Message, admin.updateGroups, state)
	}
	if len(admin.updateGroups) != 2 || !strings.Contains(log.Message, "目标分组倍率已恢复") {
		t.Fatalf("restore updates/log = %#v / %q", admin.updateGroups, log.Message)
	}
	stored, err = storage.NewUpstreamSyncGroups(db).FindByID(rule.ID)
	if err != nil || stored.TargetGroupRateAdjustmentActive || stored.TargetGroupRateBaselineJSON != "{}" {
		t.Fatalf("restored adjustment state = %#v, err=%v", stored, err)
	}
}

func TestApplySyncGroupSyncsTargetModelsFromUpstream(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:    "models-{同步分组ID}",
		TargetID:        target.ID,
		TargetGroupIDs:  []uint{groups[0].ID},
		Platform:        "openai",
		ModelLimitsMode: "sync_upstream",
		ModelLimits:     "should-be-cleared",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if !log.Success {
		t.Fatalf("apply log = %#v", log)
	}
	if fake.lastCreate.ModelLimitsEnabled != nil || fake.lastCreate.ModelLimits != "" {
		t.Fatalf("source key model limits should not be written: %#v/%q", fake.lastCreate.ModelLimitsEnabled, fake.lastCreate.ModelLimits)
	}
	if len(admin.syncModels) != 1 || admin.syncModels[0] != 10 {
		t.Fatalf("sync models = %#v", admin.syncModels)
	}
	account := admin.accounts[10]
	if account["concurrency"] != float64(10) {
		t.Fatalf("concurrency = %#v, want 10", account["concurrency"])
	}
	if account["load_factor"] != float64(0) {
		t.Fatalf("load factor = %#v, want 0 to clear the override", account["load_factor"])
	}
	credentials := account["credentials"].(map[string]any)
	modelMapping := credentials["model_mapping"].(map[string]any)
	if modelMapping["gpt-a"] != "gpt-a" || modelMapping["gpt-b"] != "gpt-b" {
		t.Fatalf("model mapping = %#v", modelMapping)
	}
	stored, err := storage.NewUpstreamSyncGroups(db).FindByID(rule.ID)
	if err != nil {
		t.Fatalf("find sync group: %v", err)
	}
	if stored.ModelLimitsText != "gpt-a,gpt-b" {
		t.Fatalf("stored model limits = %q, want gpt-a,gpt-b", stored.ModelLimitsText)
	}

	// 手动再次 Apply 即使账号配置没有变化，也必须重新从上游刷新模型；
	// 上游模型列表可能在两次 Apply 之间发生变化。
	delete(admin.accounts[10], "load_factor")
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("re-apply sync group: %v", err)
	}
	if len(admin.syncModels) != 2 || admin.syncModels[1] != 10 {
		t.Fatalf("re-apply sync models = %#v, want a second refresh for account 10", admin.syncModels)
	}
}

func TestApplySyncGroupFiltersTargetModelsByAccountWhitelist(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}}}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate: "whitelist-{同步分组ID}", TargetID: target.ID,
		TargetGroupIDs: []uint{groups[0].ID}, Platform: "openai", ModelLimitsMode: "sync_upstream",
		Accounts: []SyncAccountDTO{{
			SourceChannelID: ch.ID, SourceGroupID: &sourceGroupID,
			RateConvertMode: "raw", RateConvertValue: 1, Enabled: true,
			ModelWhitelist: []string{"gpt-b", "not-supported"},
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if !log.Success || !strings.Contains(log.Message, "白名单选择 2 个，上游当前支持 1 个") {
		t.Fatalf("apply log = %#v", log)
	}
	credentials := admin.accounts[10]["credentials"].(map[string]any)
	mapping := credentials["model_mapping"].(map[string]any)
	if len(mapping) != 1 || mapping["gpt-b"] != "gpt-b" {
		t.Fatalf("model mapping = %#v, want only gpt-b", mapping)
	}
	storedGroup, err := storage.NewUpstreamSyncGroups(db).FindByID(rule.ID)
	if err != nil || storedGroup.ModelLimitsText != "gpt-b" {
		t.Fatalf("cached group models = %#v, err=%v", storedGroup, err)
	}
	storedAccounts, err := storage.NewUpstreamSyncAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil || len(storedAccounts) != 1 || storedAccounts[0].ModelWhitelistJSON != `["gpt-b","not-supported"]` {
		t.Fatalf("stored accounts = %#v, err=%v", storedAccounts, err)
	}
	got := svc.toSyncGroupDTO(storedGroup, rule.TargetGroupIDs, storedAccounts)
	if len(got.Accounts) != 1 || !slices.Equal(got.Accounts[0].ModelWhitelist, []string{"gpt-b", "not-supported"}) {
		t.Fatalf("whitelist DTO = %#v", got.Accounts)
	}

	// 清空白名单必须触发一次重新同步，并恢复“全部上游模型”的默认行为。
	got.Accounts[0].ModelWhitelist = nil
	if _, err := svc.UpdateSyncGroup(rule.ID, got); err != nil {
		t.Fatalf("clear whitelist: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("apply cleared whitelist: %v", err)
	}
	credentials = admin.accounts[10]["credentials"].(map[string]any)
	mapping = credentials["model_mapping"].(map[string]any)
	if len(mapping) != 2 || mapping["gpt-a"] != "gpt-a" || mapping["gpt-b"] != "gpt-b" {
		t.Fatalf("cleared whitelist mapping = %#v, want all upstream models", mapping)
	}
}

func TestApplySyncGroupTestsSelectedTargetModel(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "test-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
			TestEnabled:      true,
			TestModel:        "gpt-b",
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if !log.Success || !strings.Contains(log.Message, "测试模型 gpt-b 通过，调度已启用") {
		t.Fatalf("apply log = %#v", log)
	}
	if len(admin.testModels) != 1 || admin.testModels[0] != "10:gpt-b" {
		t.Fatalf("test models = %#v", admin.testModels)
	}
	if admin.accounts[10]["schedulable"] != true {
		t.Fatalf("schedulable = %#v, want true", admin.accounts[10]["schedulable"])
	}
	stored, err := storage.NewUpstreamSyncAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list sync accounts: %v", err)
	}
	if len(stored) != 1 || !stored[0].TestEnabled || stored[0].TestModel != "gpt-b" {
		t.Fatalf("stored accounts = %#v", stored)
	}
}

func TestApplySyncGroupDisablesSchedulableWhenTestFails(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	admin.failTests = map[int64]string{10: "upstream unavailable"}
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "test-fail-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
			TestEnabled:      true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if !log.Success || !strings.Contains(log.Message, "测试模型 gpt-a 失败，调度已禁用") {
		t.Fatalf("apply log = %#v", log)
	}
	if admin.accounts[10]["status"] != "active" {
		t.Fatalf("status = %#v, want active", admin.accounts[10]["status"])
	}
	if admin.accounts[10]["schedulable"] != false {
		t.Fatalf("schedulable = %#v, want false", admin.accounts[10]["schedulable"])
	}
}

func TestApplySyncGroupNotifiesWhenTestRestoresSchedulable(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	admin.failTests = map[int64]string{10: "upstream unavailable"}
	received := make(chan map[string]any, 2)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode webhook body: %v", err)
		}
		received <- body
		respondJSON(w, map[string]any{"ok": true})
	}))
	defer webhook.Close()

	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	c, err := crypto.NewCipher("notify-secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	cfg, err := c.Encrypt(fmt.Sprintf(`{"url":%q}`, webhook.URL))
	if err != nil {
		t.Fatalf("encrypt config: %v", err)
	}
	notifications := storage.NewNotifications(db)
	if err := notifications.CreateChannel(&storage.NotificationChannel{
		Name:          "sync-webhook",
		Type:          storage.NotifyWebhook,
		ConfigCipher:  cfg,
		Subscriptions: `[{"channel_id":999,"mode":"all","events":["upstream_sync_group_changed"]}]`,
		Enabled:       true,
	}); err != nil {
		t.Fatalf("create notification channel: %v", err)
	}
	svc.SetDispatcher(notify.NewDispatcher(
		notifications,
		c,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		notify.Policy{},
	))

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		DisplayName:    "测试恢复通知",
		NameTemplate:   "test-restore-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
			TestEnabled:      true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	var body map[string]any
	select {
	case body = <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("create notification not received")
	}
	if !strings.Contains(fmt.Sprint(body["subject"]), "新增") {
		t.Fatalf("create notification body = %#v", body)
	}

	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("first apply sync group: %v", err)
	}
	select {
	case body = <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("failure notification not received")
	}
	if !strings.Contains(fmt.Sprint(body["body"]), "测试模型 gpt-a 失败，调度已禁用") {
		t.Fatalf("failure notification body = %#v", body)
	}

	admin.failTests = nil
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("second apply sync group: %v", err)
	}
	select {
	case body = <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("restore notification not received")
	}
	if !strings.Contains(fmt.Sprint(body["body"]), "测试模型 gpt-a 通过，调度已启用") {
		t.Fatalf("restore notification body = %#v", body)
	}
}

func TestApplySyncGroupSkipsFailedModelSyncAndPausesRemoteScheduling(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	admin.failSyncModels = map[int64]bool{10: true}
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	otherGroupID := int64(2)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{
			{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06},
			{ID: &otherGroupID, Name: "source-other", Ratio: 0.01},
		},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:    "skip-{同步分组ID}",
		TargetID:        target.ID,
		TargetGroupIDs:  []uint{groups[0].ID},
		Platform:        "openai",
		ModelLimitsMode: "sync_upstream",
		Accounts: []SyncAccountDTO{
			{
				SourceChannelID:  ch.ID,
				SourceGroupID:    &sourceGroupID,
				RateConvertMode:  "raw",
				RateConvertValue: 1,
				Enabled:          true,
			},
			{
				SourceChannelID:  ch.ID,
				SourceGroupID:    &otherGroupID,
				RateConvertMode:  "raw",
				RateConvertValue: 1,
				Enabled:          true,
			},
		},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if log.Success || !strings.Contains(log.Message, "applied 1, failed 1") {
		t.Fatalf("apply log = %#v", log)
	}
	if !strings.Contains(log.Message, "已停止调度") || !strings.Contains(log.Message, "sync upstream models failed") {
		t.Fatalf("apply log missing scheduling pause = %#v", log.Message)
	}
	if len(admin.deleteAccounts) != 0 {
		t.Fatalf("deleted accounts = %#v, want none", admin.deleteAccounts)
	}
	if admin.accounts[10]["status"] != "active" {
		t.Fatalf("failed account status = %#v, want active", admin.accounts[10]["status"])
	}
	if admin.accounts[10]["schedulable"] != false {
		t.Fatalf("failed account schedulable = %#v, want false", admin.accounts[10]["schedulable"])
	}
	if !strings.Contains(fmt.Sprint(admin.accounts[10]["notes"]), "sync upstream models failed") {
		t.Fatalf("failed account notes = %#v", admin.accounts[10]["notes"])
	}
	if !strings.Contains(fmt.Sprint(admin.accounts[10]["notes"]), "同步时间：") {
		t.Fatalf("failed account notes missing sync time = %#v", admin.accounts[10]["notes"])
	}
	if _, ok := admin.accounts[11]; !ok {
		t.Fatalf("second account was not synced")
	}
	managed, err := storage.NewUpstreamSyncManagedAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list managed accounts: %v", err)
	}
	if len(managed) != 2 || managed[0].TargetAccountID != 10 || managed[1].TargetAccountID != 11 {
		t.Fatalf("managed accounts = %#v", managed)
	}
}

func TestApplySyncGroupCreatesAccountsForMultipleAccounts(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	otherGroupID := int64(2)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{
			{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06},
			{ID: &otherGroupID, Name: "source-other", Ratio: 0.01},
		},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "multi-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{
			{
				SourceChannelID:  ch.ID,
				SourceGroupID:    &sourceGroupID,
				RateConvertMode:  "raw",
				RateConvertValue: 1,
				Concurrency:      1,
				Weight:           10,
				Enabled:          true,
			},
			{
				SourceChannelID:  ch.ID,
				SourceGroupID:    &otherGroupID,
				RateConvertMode:  "multiply_100",
				RateConvertValue: 1,
				Concurrency:      3,
				Weight:           20,
				Enabled:          true,
			},
		},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if !log.Success {
		t.Fatalf("apply log = %#v", log)
	}
	if fake.createCount != 2 || fake.updateCount != 0 || admin.createCount != 2 {
		t.Fatalf("key create/update and account create = %d/%d/%d, want 2/0/2", fake.createCount, fake.updateCount, admin.createCount)
	}
	if fake.scopeOpens != 1 {
		t.Fatalf("source channel scopes = %d, want 1 shared scope for both accounts", fake.scopeOpens)
	}
	if len(fake.keys) != 2 || fake.keys[0].Name == fake.keys[1].Name {
		t.Fatalf("source accounts must use distinct API keys: %#v", fake.keys)
	}
	if fake.keys[0].GroupID == nil || *fake.keys[0].GroupID != sourceGroupID || fake.keys[1].GroupID == nil || *fake.keys[1].GroupID != otherGroupID {
		t.Fatalf("source key groups = %#v / %#v", fake.keys[0].GroupID, fake.keys[1].GroupID)
	}
	first := admin.accounts[10]
	second := admin.accounts[11]
	if first["name"] != "同步-source-source-low-0.06" || second["name"] != "同步-source-source-other-1" {
		t.Fatalf("account names = %#v / %#v", first["name"], second["name"])
	}
	if first["rate_multiplier"] != float64(0.06) {
		t.Fatalf("first multiplier = %#v, want 0.06", first["rate_multiplier"])
	}
	if second["rate_multiplier"] != float64(1) {
		t.Fatalf("second multiplier = %#v, want 1", second["rate_multiplier"])
	}
	if !strings.Contains(fmt.Sprint(first["notes"]), "同步时间：") || !strings.Contains(fmt.Sprint(second["notes"]), "同步时间：") {
		t.Fatalf("account notes = %#v / %#v", first["notes"], second["notes"])
	}
	if first["priority"] != float64(1) || second["priority"] != float64(2) {
		t.Fatalf("priorities = %#v / %#v, want 1 / 2", first["priority"], second["priority"])
	}
}

func TestApplySyncGroupAppliesChannelRechargeMultiplierToAccountRate(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	multiplier := 10.0
	ch.RechargeMultiplier = &multiplier
	ch.RechargeMultiplierMode = connector.RechargeMultiplierModeDivide
	if err := storage.NewChannels(db).Update(ch); err != nil {
		t.Fatalf("update channel multiplier: %v", err)
	}
	sourceGroupID := int64(7)
	fake := &fakeChannelService{groups: []connector.APIKeyGroup{{
		ID: &sourceGroupID, Name: "temporary", Ratio: 0.68,
	}}}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate: "rate-{同步分组ID}", TargetID: target.ID,
		TargetGroupIDs: []uint{groups[0].ID}, Platform: "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID: ch.ID, SourceGroupID: &sourceGroupID,
			RateConvertMode: "raw", RateConvertValue: 1,
			Concurrency: 10, Weight: 1, Enabled: true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	account := admin.accounts[10]
	if account["rate_multiplier"] != float64(0.068) {
		t.Fatalf("rate multiplier = %#v, want 0.068 (0.68 / 10)", account["rate_multiplier"])
	}
	if account["name"] != "同步-source-temporary-0.068" {
		t.Fatalf("account name = %#v", account["name"])
	}
}

func TestApplySyncGroupResortsAccountsByLatestSourceGroupRate(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	firstGroupID := int64(1)
	secondGroupID := int64(2)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{
			{ID: &firstGroupID, Name: "source-1", Ratio: 0.2},
			{ID: &secondGroupID, Name: "source-2", Ratio: 0.3},
		},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:      "resort-{同步分组ID}",
		TargetID:          target.ID,
		TargetGroupIDs:    []uint{groups[0].ID},
		Platform:          "openai",
		RateSortDirection: "asc",
		Accounts: []SyncAccountDTO{
			{
				SourceChannelID:  ch.ID,
				SourceGroupID:    &firstGroupID,
				RateConvertMode:  "raw",
				RateConvertValue: 1,
				Weight:           1,
				Enabled:          true,
			},
			{
				SourceChannelID:  ch.ID,
				SourceGroupID:    &secondGroupID,
				RateConvertMode:  "raw",
				RateConvertValue: 1,
				Weight:           1,
				Enabled:          true,
			},
		},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if admin.accounts[10]["priority"] != float64(1) || admin.accounts[11]["priority"] != float64(2) {
		t.Fatalf("initial priorities = %#v / %#v", admin.accounts[10]["priority"], admin.accounts[11]["priority"])
	}

	fake.groups = []connector.APIKeyGroup{
		{ID: &firstGroupID, Name: "source-1", Ratio: 0.2},
		{ID: &secondGroupID, Name: "source-2", Ratio: 0.1},
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if admin.accounts[11]["name"] != "同步-source-source-2-0.1" || admin.accounts[11]["priority"] != float64(1) || admin.accounts[11]["rate_multiplier"] != float64(0.1) {
		t.Fatalf("second account after resort = %#v", admin.accounts[11])
	}
	if admin.accounts[10]["name"] != "同步-source-source-1-0.2" || admin.accounts[10]["priority"] != float64(2) || admin.accounts[10]["rate_multiplier"] != float64(0.2) {
		t.Fatalf("first account after resort = %#v", admin.accounts[10])
	}
	stored, err := storage.NewUpstreamSyncAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list sync accounts: %v", err)
	}
	if stored[0].SourceGroupID == nil || *stored[0].SourceGroupID != secondGroupID || stored[1].SourceGroupID == nil || *stored[1].SourceGroupID != firstGroupID {
		t.Fatalf("stored order = %#v", stored)
	}
}

func TestSortAccountsForApplyUsesLocalRateSnapshotsWithoutRemoteLookup(t *testing.T) {
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	firstGroupID := int64(10)
	secondGroupID := int64(46)
	now := time.Now()
	rates := storage.NewRates(db)
	for _, snapshot := range []storage.RateSnapshot{
		{ChannelID: ch.ID, RemoteGroupID: &firstGroupID, ModelName: "满血Pro", Ratio: 0.1, LastSeenAt: now},
		{ChannelID: ch.ID, RemoteGroupID: &secondGroupID, ModelName: "Codex 企业级超稳定分组", Ratio: 0.28, LastSeenAt: now},
	} {
		if _, err := rates.Upsert(&snapshot, nil); err != nil {
			t.Fatalf("seed rate snapshot: %v", err)
		}
	}
	fake := &fakeChannelService{groups: []connector.APIKeyGroup{
		{ID: &firstGroupID, Name: "满血Pro", Ratio: 9},
		{ID: &secondGroupID, Name: "Codex 企业级超稳定分组", Ratio: 8},
	}}
	svc := newTestService(t, db, fake)
	accounts := []storage.UpstreamSyncAccount{
		{ID: 1, Position: 0, SourceChannelID: ch.ID, SourceGroupID: &secondGroupID, SourceGroupName: "Codex 企业级超稳定分组", RateConvertMode: "raw", RateConvertValue: 1, Enabled: true},
		{ID: 2, Position: 1, SourceChannelID: ch.ID, SourceGroupID: &firstGroupID, SourceGroupName: "满血Pro", RateConvertMode: "raw", RateConvertValue: 1, Enabled: true},
	}

	ordered := svc.sortAccountsForApply(context.Background(), &storage.UpstreamSyncGroup{RateSortDirection: "asc"}, accounts)

	if fake.groupCalls != 0 {
		t.Fatalf("remote group lookups = %d, want 0 when local snapshots exist", fake.groupCalls)
	}
	if len(ordered) != 2 || ordered[0].SourceGroupID == nil || *ordered[0].SourceGroupID != firstGroupID || ordered[1].SourceGroupID == nil || *ordered[1].SourceGroupID != secondGroupID {
		t.Fatalf("ordered accounts = %#v, want local rates 0.1 then 0.28", ordered)
	}
}

func TestApplySyncGroupKeepsMissingSourceGroupAccountSlot(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	firstGroupID := int64(1)
	secondGroupID := int64(2)
	thirdGroupID := int64(3)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{
			{ID: &firstGroupID, Name: "source-1", Ratio: 0.1},
			{ID: &secondGroupID, Name: "source-2", Ratio: 0.2},
			{ID: &thirdGroupID, Name: "source-3", Ratio: 0.3},
		},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:      "missing-slot-{同步分组ID}",
		TargetID:          target.ID,
		TargetGroupIDs:    []uint{groups[0].ID},
		Platform:          "openai",
		RateSortDirection: "asc",
		Accounts: []SyncAccountDTO{
			{SourceChannelID: ch.ID, SourceGroupID: &firstGroupID, RateConvertMode: "raw", RateConvertValue: 1, Enabled: true},
			{SourceChannelID: ch.ID, SourceGroupID: &secondGroupID, RateConvertMode: "raw", RateConvertValue: 1, Enabled: true},
			{SourceChannelID: ch.ID, SourceGroupID: &thirdGroupID, RateConvertMode: "raw", RateConvertValue: 1, Enabled: true},
		},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("first apply: %v", err)
	}

	fake.groups = []connector.APIKeyGroup{
		{ID: &secondGroupID, Name: "source-2", Ratio: 0.2},
		{ID: &thirdGroupID, Name: "source-3", Ratio: 0.3},
	}
	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if log.Success || !strings.Contains(log.Message, "source group missing") {
		t.Fatalf("log = %#v", log)
	}
	if len(admin.deleteAccounts) != 0 {
		t.Fatalf("deleted accounts = %#v, want none", admin.deleteAccounts)
	}
	if admin.accounts[10]["name"] != "同步-source-分组1-1" || admin.accounts[10]["status"] != "active" || admin.accounts[10]["schedulable"] != false {
		t.Fatalf("first account = %#v", admin.accounts[10])
	}
	if admin.accounts[11]["name"] != "同步-source-source-2-0.2" || admin.accounts[11]["priority"] != float64(2) {
		t.Fatalf("second account = %#v", admin.accounts[11])
	}
	if admin.accounts[12]["name"] != "同步-source-source-3-0.3" || admin.accounts[12]["priority"] != float64(3) {
		t.Fatalf("third account = %#v", admin.accounts[12])
	}
	stored, err := storage.NewUpstreamSyncAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list sync accounts: %v", err)
	}
	if stored[0].SourceGroupID == nil || *stored[0].SourceGroupID != firstGroupID {
		t.Fatalf("stored order = %#v", stored)
	}
}

func TestApplySyncGroupRecreatesMissingMappedRemoteAccount(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "recreate-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	delete(admin.accounts, 10)
	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if !log.Success {
		t.Fatalf("apply log = %#v", log)
	}
	if admin.createCount != 2 {
		t.Fatalf("create count = %d, want 2", admin.createCount)
	}
	managed, err := storage.NewUpstreamSyncManagedAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list managed accounts: %v", err)
	}
	if len(managed) != 1 || managed[0].TargetAccountID != 11 {
		t.Fatalf("managed accounts = %#v", managed)
	}
}

func TestApplySyncGroupDeletesRemoteAccountWhenLocalAccountRemoved(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	otherGroupID := int64(2)
	thirdGroupID := int64(3)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{
			{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06},
			{ID: &otherGroupID, Name: "source-other", Ratio: 0.01},
			{ID: &thirdGroupID, Name: "source-third", Ratio: 0.07},
		},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "remove-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{
			{
				SourceChannelID:  ch.ID,
				SourceGroupID:    &sourceGroupID,
				RateConvertMode:  "raw",
				RateConvertValue: 1,
				Enabled:          true,
			},
			{
				SourceChannelID:  ch.ID,
				SourceGroupID:    &otherGroupID,
				RateConvertMode:  "raw",
				RateConvertValue: 1,
				Enabled:          true,
			},
			{
				SourceChannelID:  ch.ID,
				SourceGroupID:    &thirdGroupID,
				RateConvertMode:  "raw",
				RateConvertValue: 1,
				Enabled:          true,
			},
		},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if len(admin.accounts) != 3 {
		t.Fatalf("accounts len = %d, want 3", len(admin.accounts))
	}
	rule.Accounts = []SyncAccountDTO{rule.Accounts[0], rule.Accounts[2]}
	if _, err := svc.UpdateSyncGroup(rule.ID, *rule); err != nil {
		t.Fatalf("update sync group: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if len(admin.deleteAccounts) != 1 || admin.deleteAccounts[0] != 10 {
		t.Fatalf("deleted accounts = %#v, want [10]", admin.deleteAccounts)
	}
	if _, ok := admin.accounts[10]; ok {
		t.Fatalf("removed remote account still exists")
	}
	if fake.deleteCount != 1 {
		t.Fatalf("removed account source key deletes = %d, want 1", fake.deleteCount)
	}
	if admin.accounts[11]["name"] != "同步-source-source-low-0.06" {
		t.Fatalf("first remaining account name = %#v", admin.accounts[11]["name"])
	}
	if admin.accounts[12]["name"] != "同步-source-source-third-0.07" {
		t.Fatalf("shifted account name = %#v", admin.accounts[12]["name"])
	}
	if admin.accounts[12]["rate_multiplier"] != float64(0.07) {
		t.Fatalf("shifted account multiplier = %#v, want 0.07", admin.accounts[12]["rate_multiplier"])
	}
	if admin.accounts[12]["priority"] != float64(2) {
		t.Fatalf("shifted account priority = %#v, want 2", admin.accounts[12]["priority"])
	}
	managed, err := storage.NewUpstreamSyncManagedAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list managed accounts: %v", err)
	}
	if len(managed) != 2 || managed[0].TargetAccountID != 11 || managed[1].TargetAccountID != 12 {
		t.Fatalf("managed accounts = %#v", managed)
	}
}

func TestApplySyncGroupDeletesUnmanagedRemoteDuplicate(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "orphan-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	admin.accounts[99] = map[string]any{
		"id":       int64(99),
		"name":     rule.Name + "-账号1",
		"priority": float64(-1),
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if len(admin.deleteAccounts) != 1 || admin.deleteAccounts[0] != 99 {
		t.Fatalf("deleted accounts = %#v, want [99]", admin.deleteAccounts)
	}
	if _, ok := admin.accounts[99]; ok {
		t.Fatalf("unmanaged duplicate still exists")
	}
}

func TestApplySyncGroupBlocksWhenSourceGroupMissing(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	missingGroupID := int64(999)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{Name: "other", Ratio: 1}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "blocked-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &missingGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Concurrency:      1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if log.Success || !strings.Contains(log.Message, "source group missing") {
		t.Fatalf("log = %#v", log)
	}
	stored, err := storage.NewUpstreamSyncGroups(db).FindByID(rule.ID)
	if err != nil {
		t.Fatalf("find sync group: %v", err)
	}
	if stored.ApplyStatus != "blocked_missing_group" {
		t.Fatalf("status = %q", stored.ApplyStatus)
	}
	if admin.createCount != 1 || fake.createCount != 0 {
		t.Fatalf("create counts: account=%d key=%d, want 1/0", admin.createCount, fake.createCount)
	}
	account := admin.accounts[10]
	if account["name"] != "同步-source-分组999-1" || account["status"] != "active" || account["schedulable"] != false {
		t.Fatalf("placeholder account = %#v", account)
	}
	credentials := account["credentials"].(map[string]any)
	if credentials["api_key"] != "1234" {
		t.Fatalf("placeholder api key = %#v", credentials["api_key"])
	}
	if !strings.Contains(fmt.Sprint(account["notes"]), "source group missing") {
		t.Fatalf("placeholder notes = %#v", account["notes"])
	}
	if !strings.Contains(fmt.Sprint(account["notes"]), "同步时间：") {
		t.Fatalf("placeholder notes missing sync time = %#v", account["notes"])
	}
}

func TestApplySyncGroupRejectsConflictingSourceGroupIDAndName(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	legacyGroupID := int64(1)
	latestGroupID := int64(10)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{
			{ID: &legacyGroupID, Name: "sys-1", Ratio: 0.01},
			{ID: &latestGroupID, Name: "sys-10", Ratio: 0.10},
		},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "legacy-source-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID: ch.ID,
			// This is the legacy/stale ID; the current configured group name is sys-10.
			SourceGroupID:    &legacyGroupID,
			SourceGroupName:  "sys-10",
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if log.Success || !strings.Contains(log.Message, "source group") || !strings.Contains(log.Message, "conflict") {
		t.Fatalf("conflicting source group should be rejected, log = %#v", log)
	}
	if admin.createCount != 0 || fake.createCount != 0 {
		t.Fatalf("conflicting source group must not create remote objects, account=%d key=%d", admin.createCount, fake.createCount)
	}
}

func TestApplySyncGroupCreatesPausedPlaceholderWhenSourceGroupNotBound(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	fake := &fakeChannelService{}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "unbound-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if log.Success || !strings.Contains(log.Message, "source group not bound") {
		t.Fatalf("log = %#v", log)
	}
	if admin.createCount != 1 || fake.createCount != 0 {
		t.Fatalf("create counts: account=%d key=%d, want 1/0", admin.createCount, fake.createCount)
	}
	account := admin.accounts[10]
	if account["name"] != "同步-source-未绑定-1" || account["status"] != "active" || account["schedulable"] != false {
		t.Fatalf("placeholder account = %#v", account)
	}
	credentials := account["credentials"].(map[string]any)
	if credentials["api_key"] != "1234" {
		t.Fatalf("placeholder api key = %#v", credentials["api_key"])
	}
	if !strings.Contains(fmt.Sprint(account["notes"]), "源分组未绑定") {
		t.Fatalf("placeholder notes = %#v", account["notes"])
	}
	if !strings.Contains(fmt.Sprint(account["notes"]), "同步时间：") {
		t.Fatalf("placeholder notes missing sync time = %#v", account["notes"])
	}
	managed, err := storage.NewUpstreamSyncManagedAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list managed accounts: %v", err)
	}
	if len(managed) != 1 || managed[0].TargetAccountID != 10 || managed[0].SourceAPIKeyID != 0 || managed[0].SourceAPIKeyName != "" {
		t.Fatalf("managed accounts = %#v", managed)
	}
}

func TestApplySyncGroupPausesManagedAccountWhenSourceGroupUnbound(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "unbound-clean-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("first apply: %v", err)
	}

	rule.Accounts[0].SourceGroupID = nil
	if _, err := svc.UpdateSyncGroup(rule.ID, *rule); err != nil {
		t.Fatalf("update sync group: %v", err)
	}
	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if log.Success || !strings.Contains(log.Message, "source group not bound") {
		t.Fatalf("log = %#v", log)
	}
	if !strings.Contains(log.Message, "已停止调度") || !strings.Contains(log.Message, "源分组未绑定") {
		t.Fatalf("log missing scheduling pause = %#v", log.Message)
	}
	if len(admin.deleteAccounts) != 0 {
		t.Fatalf("deleted accounts = %#v, want none", admin.deleteAccounts)
	}
	if admin.accounts[10]["status"] != "active" {
		t.Fatalf("remote account status = %#v, want active", admin.accounts[10]["status"])
	}
	if admin.accounts[10]["schedulable"] != false {
		t.Fatalf("remote account schedulable = %#v, want false", admin.accounts[10]["schedulable"])
	}
	if !strings.Contains(fmt.Sprint(admin.accounts[10]["notes"]), "源分组未绑定") {
		t.Fatalf("remote account notes = %#v", admin.accounts[10]["notes"])
	}
	if !strings.Contains(fmt.Sprint(admin.accounts[10]["notes"]), "同步时间：") {
		t.Fatalf("remote account notes missing sync time = %#v", admin.accounts[10]["notes"])
	}
	managed, err := storage.NewUpstreamSyncManagedAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list managed accounts: %v", err)
	}
	if len(managed) != 1 || managed[0].TargetAccountID != 10 || managed[0].SourceAPIKeyID != 0 || managed[0].SourceAPIKeyName != "" {
		t.Fatalf("managed accounts = %#v", managed)
	}
	if fake.deleteCount != 1 {
		t.Fatalf("source group disappeared should delete managed source key once, got %d", fake.deleteCount)
	}
	accounts, err := storage.NewUpstreamSyncAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list sync accounts: %v", err)
	}
	if len(accounts) != 1 || !accounts[0].Enabled {
		t.Fatalf("sync accounts = %#v", accounts)
	}

	rule.Accounts[0].SourceGroupID = &sourceGroupID
	if _, err := svc.UpdateSyncGroup(rule.ID, *rule); err != nil {
		t.Fatalf("restore sync group: %v", err)
	}
	log, err = svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("third apply: %v", err)
	}
	if !log.Success {
		t.Fatalf("restore log = %#v", log)
	}
	if admin.accounts[10]["status"] != "active" {
		t.Fatalf("restored account status = %#v, want active", admin.accounts[10]["status"])
	}
	if admin.accounts[10]["schedulable"] != true {
		t.Fatalf("restored account schedulable = %#v, want true", admin.accounts[10]["schedulable"])
	}
	if !strings.Contains(fmt.Sprint(admin.accounts[10]["notes"]), "Upstream Ops 同步") || !strings.Contains(fmt.Sprint(admin.accounts[10]["notes"]), "同步时间：") {
		t.Fatalf("restored account notes = %#v", admin.accounts[10]["notes"])
	}
}

func TestApplySyncGroupPausesManagedAccountWhenSourceChannelDeleted(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "deleted-channel-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if err := storage.NewChannels(db).Delete(ch.ID); err != nil {
		t.Fatalf("delete channel: %v", err)
	}

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if log.Success || !strings.Contains(log.Message, "source channel missing") {
		t.Fatalf("log = %#v", log)
	}
	if !strings.Contains(log.Message, "已停止调度") || !strings.Contains(log.Message, "source channel missing") {
		t.Fatalf("log missing scheduling pause = %#v", log.Message)
	}
	if len(admin.deleteAccounts) != 0 {
		t.Fatalf("deleted accounts = %#v, want none", admin.deleteAccounts)
	}
	if admin.accounts[10]["status"] != "active" {
		t.Fatalf("remote account status = %#v, want active", admin.accounts[10]["status"])
	}
	if admin.accounts[10]["schedulable"] != false {
		t.Fatalf("remote account schedulable = %#v, want false", admin.accounts[10]["schedulable"])
	}
	if !strings.Contains(fmt.Sprint(admin.accounts[10]["notes"]), "source channel missing") {
		t.Fatalf("remote account notes = %#v", admin.accounts[10]["notes"])
	}
	if !strings.Contains(fmt.Sprint(admin.accounts[10]["notes"]), "同步时间：") {
		t.Fatalf("remote account notes missing sync time = %#v", admin.accounts[10]["notes"])
	}
	managed, err := storage.NewUpstreamSyncManagedAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list managed accounts: %v", err)
	}
	if len(managed) != 1 || managed[0].TargetAccountID != 10 {
		t.Fatalf("managed accounts = %#v", managed)
	}
	accounts, err := storage.NewUpstreamSyncAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list sync accounts: %v", err)
	}
	if len(accounts) != 1 || !accounts[0].Enabled {
		t.Fatalf("sync accounts = %#v", accounts)
	}
}

func TestApplySyncGroupDispatchesFailureNotificationWithPausedPlaceholder(t *testing.T) {
	srv, _ := newAdminServer(t)
	defer srv.Close()
	received := make(chan map[string]any, 1)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode webhook body: %v", err)
		}
		received <- body
		respondJSON(w, map[string]any{"ok": true})
	}))
	defer webhook.Close()

	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	otherGroupID := int64(1)
	missingGroupID := int64(999)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &otherGroupID, Name: "other", Ratio: 1}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		DisplayName:    "失败通知",
		NameTemplate:   "failure-notify-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &missingGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	c, err := crypto.NewCipher("notify-secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	cfg, err := c.Encrypt(fmt.Sprintf(`{"url":%q}`, webhook.URL))
	if err != nil {
		t.Fatalf("encrypt config: %v", err)
	}
	notifications := storage.NewNotifications(db)
	if err := notifications.CreateChannel(&storage.NotificationChannel{
		Name:          "sync-webhook",
		Type:          storage.NotifyWebhook,
		ConfigCipher:  cfg,
		Subscriptions: `[{"channel_id":999,"mode":"all","events":["upstream_sync_group_changed"]}]`,
		Enabled:       true,
	}); err != nil {
		t.Fatalf("create notification channel: %v", err)
	}
	svc.SetDispatcher(notify.NewDispatcher(
		notifications,
		c,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		notify.Policy{},
	))

	log, err := svc.ApplySyncGroup(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("apply sync group: %v", err)
	}
	if log.Success || !strings.Contains(log.Message, "source group missing") {
		t.Fatalf("log = %#v", log)
	}

	var body map[string]any
	select {
	case body = <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("webhook notification not received")
	}
	if body["event"] != string(storage.EventUpstreamSyncGroupChanged) || !strings.Contains(fmt.Sprint(body["subject"]), "同步账号异常") {
		t.Fatalf("notification body = %#v", body)
	}
	bodyText := fmt.Sprint(body["body"])
	for _, want := range []string{"变动账号：", "失败账号：", "已停止调度", "source group missing", "变动账号数：1", "失败账号数：1"} {
		if !strings.Contains(bodyText, want) {
			t.Fatalf("notification body missing %q: %s", want, bodyText)
		}
	}
}

func TestDeleteManagedDeletesRemoteAccountAndSourceKeyOnly(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "delete-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Concurrency:      1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	if _, err := svc.ApplySyncGroup(context.Background(), rule.ID); err != nil {
		t.Fatalf("apply sync group: %v", err)
	}

	log, err := svc.DeleteManaged(context.Background(), rule.ID)
	if err != nil {
		t.Fatalf("delete managed: %v", err)
	}
	if !log.Success {
		t.Fatalf("delete log = %#v", log)
	}
	if len(admin.deleteAccounts) != 1 || admin.deleteAccounts[0] != 10 {
		t.Fatalf("deleted accounts = %#v", admin.deleteAccounts)
	}
	if len(admin.deleteGroups) != 0 {
		t.Fatalf("deleted groups = %#v", admin.deleteGroups)
	}
	if fake.deleteCount != 1 {
		t.Fatalf("source key delete count = %d", fake.deleteCount)
	}
	accounts, err := storage.NewUpstreamSyncManagedAccounts(db).ListBySyncGroupID(rule.ID)
	if err != nil {
		t.Fatalf("list sync account mappings: %v", err)
	}
	if len(accounts) != 0 {
		t.Fatalf("sync account mapping still exists")
	}
}

func TestDeleteManagedPreservesMappingWhenSourceKeyCleanupFails(t *testing.T) {
	db := openSyncerTestDB(t)
	fake := &fakeChannelService{deleteErr: fmt.Errorf("source key API temporarily unavailable")}
	svc := newTestService(t, db, fake)
	group := &storage.UpstreamSyncGroup{
		Name: "safe-delete", NameTemplate: "safe-delete", DisplayName: "safe-delete",
		TargetID: 1, TargetGroupIDsJSON: "[]", Platform: "openai", ModelLimitsMode: "sync_upstream", RateSortDirection: "asc",
	}
	if err := storage.NewUpstreamSyncGroups(db).Create(group); err != nil {
		t.Fatal(err)
	}
	if err := storage.NewUpstreamSyncManagedAccounts(db).Upsert(&storage.UpstreamSyncManagedAccount{
		SyncGroupID: group.ID, SyncAccountID: 999, SourceChannelID: 7,
		SourceAPIKeyID: 42, SourceAPIKeyName: "safe-delete-account-999",
		TargetAccountID: 100, TargetAccountName: "not-owned", TargetGroupIDsJSON: "[]",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteManaged(context.Background(), group.ID); err == nil {
		t.Fatal("delete should report source key cleanup failure")
	}
	mappings, err := storage.NewUpstreamSyncManagedAccounts(db).ListBySyncGroupID(group.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(mappings) != 1 || mappings[0].SourceAPIKeyID != 42 {
		t.Fatalf("failed cleanup must preserve mapping for retry, got %#v", mappings)
	}
	fake.deleteErr = nil
	if _, err := svc.DeleteManaged(context.Background(), group.ID); err != nil {
		t.Fatalf("retry delete managed: %v", err)
	}
	mappings, err = storage.NewUpstreamSyncManagedAccounts(db).ListBySyncGroupID(group.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(mappings) != 0 || fake.deleteCount != 2 {
		t.Fatalf("retry should remove mapping/key, mappings=%#v deletes=%d", mappings, fake.deleteCount)
	}
}

func TestDeleteSyncGroupRejectsWhenManagedObjectsRemain(t *testing.T) {
	db := openSyncerTestDB(t)
	svc := newTestService(t, db, &fakeChannelService{})
	group := &storage.UpstreamSyncGroup{
		Name: "protected-delete", NameTemplate: "protected-delete", DisplayName: "protected-delete",
		TargetID: 1, TargetGroupIDsJSON: "[]", Platform: "openai", ModelLimitsMode: "sync_upstream", RateSortDirection: "asc",
	}
	if err := storage.NewUpstreamSyncGroups(db).Create(group); err != nil {
		t.Fatal(err)
	}
	if err := storage.NewUpstreamSyncManagedAccounts(db).Upsert(&storage.UpstreamSyncManagedAccount{
		SyncGroupID: group.ID, SyncAccountID: 88, SourceChannelID: 7,
		SourceAPIKeyID: 42, SourceAPIKeyName: "protected-delete-account-88",
		TargetAccountID: 100, TargetAccountName: "protected-delete-source-88", TargetGroupIDsJSON: "[]",
	}); err != nil {
		t.Fatal(err)
	}

	err := svc.DeleteSyncGroup(group.ID)
	if err == nil || !strings.Contains(err.Error(), "删除托管对象") {
		t.Fatalf("delete sync group error = %v, want managed-object cleanup guard", err)
	}
	if _, err := storage.NewUpstreamSyncGroups(db).FindByID(group.ID); err != nil {
		t.Fatalf("protected sync group should remain: %v", err)
	}
	mappings, err := storage.NewUpstreamSyncManagedAccounts(db).ListBySyncGroupID(group.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(mappings) != 1 {
		t.Fatalf("managed mappings should remain for cleanup, got %#v", mappings)
	}
}

func TestSyncTargetGroupsDeletesLocalGroupsWhenRemoteIsEmpty(t *testing.T) {
	srv, admin := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	fake := &fakeChannelService{}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("groups len = %d, want 2", len(groups))
	}

	admin.groups = []map[string]any{}
	groups, err = svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync empty groups: %v", err)
	}
	if len(groups) != 0 {
		t.Fatalf("returned groups len = %d, want 0", len(groups))
	}
	stored, err := svc.ListTargetGroups(target.ID, true)
	if err != nil {
		t.Fatalf("list local groups: %v", err)
	}
	if len(stored) != 0 {
		t.Fatalf("local groups len = %d, want 0", len(stored))
	}
}

func TestUpdateSyncGroupDoesNotChangePlatform(t *testing.T) {
	srv, _ := newAdminServer(t)
	defer srv.Close()
	db := openSyncerTestDB(t)
	ch := seedChannel(t, db)
	sourceGroupID := int64(1)
	fake := &fakeChannelService{
		groups: []connector.APIKeyGroup{{ID: &sourceGroupID, Name: "source-low", Ratio: 0.06}},
	}
	svc := newTestService(t, db, fake)

	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: srv.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	groups, err := svc.SyncTargetGroups(context.Background(), target.ID)
	if err != nil {
		t.Fatalf("sync groups: %v", err)
	}
	rule, err := svc.CreateSyncGroup(SyncGroupDTO{
		NameTemplate:   "platform-{同步分组ID}",
		TargetID:       target.ID,
		TargetGroupIDs: []uint{groups[0].ID},
		Platform:       "openai",
		Accounts: []SyncAccountDTO{{
			SourceChannelID:  ch.ID,
			SourceGroupID:    &sourceGroupID,
			RateConvertMode:  "raw",
			RateConvertValue: 1,
			Enabled:          true,
		}},
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	rule.Platform = "gemini"
	updated, err := svc.UpdateSyncGroup(rule.ID, *rule)
	if err != nil {
		t.Fatalf("update sync group: %v", err)
	}
	if updated.Platform != "openai" {
		t.Fatalf("platform = %q, want openai", updated.Platform)
	}
}

func TestSyncGroupChangeDispatchesNotification(t *testing.T) {
	received := make(chan map[string]any, 3)
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode webhook body: %v", err)
		}
		received <- body
		respondJSON(w, map[string]any{"ok": true})
	}))
	defer webhook.Close()

	db := openSyncerTestDB(t)
	fake := &fakeChannelService{}
	svc := newTestService(t, db, fake)
	target, err := svc.CreateTarget(context.Background(), TargetInput{Name: "target", BaseURL: webhook.URL, AdminAPIKey: "admin-key", Enabled: true})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}

	c, err := crypto.NewCipher("notify-secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	cfg, err := c.Encrypt(fmt.Sprintf(`{"url":%q}`, webhook.URL))
	if err != nil {
		t.Fatalf("encrypt config: %v", err)
	}
	notifications := storage.NewNotifications(db)
	if err := notifications.CreateChannel(&storage.NotificationChannel{
		Name:          "sync-webhook",
		Type:          storage.NotifyWebhook,
		ConfigCipher:  cfg,
		Subscriptions: `[{"channel_id":999,"mode":"all","events":["upstream_sync_group_changed"]}]`,
		Enabled:       true,
	}); err != nil {
		t.Fatalf("create notification channel: %v", err)
	}
	svc.SetDispatcher(notify.NewDispatcher(
		notifications,
		c,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		notify.Policy{},
	))

	readWebhook := func() map[string]any {
		t.Helper()
		select {
		case body := <-received:
			return body
		case <-time.After(2 * time.Second):
			t.Fatal("webhook notification not received")
			return nil
		}
	}

	group, err := svc.CreateSyncGroup(SyncGroupDTO{
		DisplayName:  "通知分组",
		NameTemplate: "notify-{同步分组ID}",
		TargetID:     target.ID,
		Platform:     "openai",
	})
	if err != nil {
		t.Fatalf("create sync group: %v", err)
	}
	body := readWebhook()
	if body["event"] != string(storage.EventUpstreamSyncGroupChanged) || !strings.Contains(fmt.Sprint(body["subject"]), "新增") {
		t.Fatalf("create notification body = %#v", body)
	}

	group.DisplayName = "通知分组更新"
	if _, err := svc.UpdateSyncGroup(group.ID, *group); err != nil {
		t.Fatalf("update sync group: %v", err)
	}
	body = readWebhook()
	if body["event"] != string(storage.EventUpstreamSyncGroupChanged) || !strings.Contains(fmt.Sprint(body["subject"]), "更新") {
		t.Fatalf("update notification body = %#v", body)
	}

	if err := svc.DeleteSyncGroup(group.ID); err != nil {
		t.Fatalf("delete sync group: %v", err)
	}
	body = readWebhook()
	if body["event"] != string(storage.EventUpstreamSyncGroupChanged) || !strings.Contains(fmt.Sprint(body["subject"]), "删除") {
		t.Fatalf("delete notification body = %#v", body)
	}

	logs, err := notifications.ListLogs(10)
	if err != nil {
		t.Fatalf("list notification logs: %v", err)
	}
	if len(logs) != 3 {
		t.Fatalf("notification logs len = %d, want 3", len(logs))
	}
	for _, item := range logs {
		if item.Event != storage.EventUpstreamSyncGroupChanged || !item.Success {
			t.Fatalf("notification log = %#v", item)
		}
	}
}
