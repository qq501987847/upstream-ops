package api

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/bejix/upstream-ops/backend/syncer"
	"github.com/gin-gonic/gin"
)

func TestToggleUpstreamSyncGroup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := openTestDB(t)
	targets := storage.NewUpstreamSyncTargets(db)
	targetGroups := storage.NewUpstreamSyncTargetGroups(db)
	syncGroups := storage.NewUpstreamSyncGroups(db)
	syncAccounts := storage.NewUpstreamSyncAccounts(db)
	managedAccounts := storage.NewUpstreamSyncManagedAccounts(db)
	logs := storage.NewUpstreamSyncLogs(db)
	health := storage.NewUpstreamSyncHealth(db)

	target := &storage.UpstreamSyncTarget{
		Name:              "target",
		BaseURL:           "https://target.example.com",
		AdminAPIKeyCipher: "cipher",
		Enabled:           true,
	}
	if err := targets.Create(target); err != nil {
		t.Fatalf("create target: %v", err)
	}
	group := &storage.UpstreamSyncGroup{
		DisplayName:        "group",
		NameTemplate:       "sync-{同步分组ID}",
		Name:               "sync-1",
		TargetID:           target.ID,
		TargetGroupIDsJSON: "[]",
		Platform:           "openai",
		ModelLimitsMode:    "sync_upstream",
		RateSortDirection:  "asc",
		Enabled:            true,
	}
	if err := syncGroups.Create(group); err != nil {
		t.Fatalf("create sync group: %v", err)
	}

	service := syncer.New(
		nil,
		nil,
		nil,
		nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		targets,
		targetGroups,
		syncGroups,
		syncAccounts,
		managedAccounts,
		logs,
		health,
	)
	router := gin.New()
	registerUpstreamSync(router.Group("/api"), &Deps{UpstreamSync: service})

	for _, tc := range []struct {
		name    string
		action  string
		enabled bool
	}{
		{name: "pause", action: "disable", enabled: false},
		{name: "resume", action: "enable", enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(
				http.MethodPost,
				"/api/upstream-sync/sync-groups/"+strconv.FormatUint(uint64(group.ID), 10)+"/"+tc.action,
				nil,
			)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
			}
			stored, err := syncGroups.FindByID(group.ID)
			if err != nil {
				t.Fatalf("find sync group: %v", err)
			}
			if stored.Enabled != tc.enabled {
				t.Fatalf("enabled = %v, want %v", stored.Enabled, tc.enabled)
			}
		})
	}
}
