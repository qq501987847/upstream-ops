package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/storage"
)

func TestDiscoverRouteModelsUsesChannelAPIBaseURLAndReturnsRawIDs(t *testing.T) {
	var gotPath, gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{
				{"id": "upstream-a"},
				{"id": "upstream-a"},
				{"id": "upstream-b"},
			},
		})
	}))
	defer upstream.Close()

	db := openGatewayTestDB(t)
	groups := storage.NewGatewayGroups(db)
	routes := storage.NewGatewayRoutes(db)
	channels := storage.NewChannels(db)
	cipher, err := crypto.NewCipher("discover-route-models-test")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	keyCipher, err := cipher.Encrypt("sk-source")
	if err != nil {
		t.Fatalf("encrypt key: %v", err)
	}
	channel := &storage.Channel{
		Name:           "discover-channel",
		Type:           storage.ChannelTypeNewAPI,
		SiteURL:        "https://website.example",
		APIBaseURL:     upstream.URL,
		Username:       "user",
		PasswordCipher: keyCipher,
		CredentialMode: storage.CredentialModePassword,
	}
	if err := channels.Create(channel); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	group := &storage.GatewayGroup{
		Name:              "discover-group",
		Status:            storage.GatewayGroupStatusActive,
		RateSortDirection: "asc",
	}
	if err := groups.Create(group); err != nil {
		t.Fatalf("create group: %v", err)
	}
	if err := routes.SaveForGroup(group.ID, []storage.GatewayRoute{{
		SourceKind:         storage.GatewayRouteSourceMonitor,
		SourceChannelID:    channel.ID,
		SourceAPIKeyCipher: keyCipher,
		SourceAPIKeyName:   "source-key",
		Enabled:            true,
		Weight:             1,
	}}); err != nil {
		t.Fatalf("save route: %v", err)
	}
	saved, err := routes.ListByGroupID(group.ID)
	if err != nil || len(saved) != 1 {
		t.Fatalf("list route: %v (%d)", err, len(saved))
	}
	// SaveForGroup intentionally does not accept/overwrite managed key fields for
	// a new route; model discovery uses the same persisted key as runtime routing.
	if err := routes.UpdateSourceKey(saved[0].ID, 7, "source-key", keyCipher); err != nil {
		t.Fatalf("bind source key: %v", err)
	}

	svc := NewService(groups, nil, routes, nil, nil, channels, nil, cipher, nil)
	result, err := svc.DiscoverRouteModels(context.Background(), saved[0].ID)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if !result.OK || result.ModelCount != 2 {
		t.Fatalf("result = %#v", result)
	}
	if len(result.Models) != 2 || result.Models[0] != "upstream-a" || result.Models[1] != "upstream-b" {
		t.Fatalf("raw models = %#v", result.Models)
	}
	if gotPath != "/v1/models" || gotAuth != "Bearer sk-source" {
		t.Fatalf("upstream request path/auth = %q / %q", gotPath, gotAuth)
	}
}

func TestTestGroupModelUsesAPIBaseURLAndPersistsAdminTestLog(t *testing.T) {
	var siteHits, apiHits int
	failAPI := false
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		siteHits++
		http.Error(w, "site URL must not be used for API requests", http.StatusInternalServerError)
	}))
	defer site.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiHits++
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if failAPI {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream test failure"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"probe","choices":[{"message":{"content":"pong"}}]}`))
	}))
	defer api.Close()

	db := openGatewayTestDB(t)
	groups := storage.NewGatewayGroups(db)
	routes := storage.NewGatewayRoutes(db)
	channels := storage.NewChannels(db)
	usage := storage.NewGatewayUsageLogs(db)
	cipher, err := crypto.NewCipher("admin-model-test-log-secret")
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	keyCipher, err := cipher.Encrypt("sk-admin-model-test")
	if err != nil {
		t.Fatalf("encrypt key: %v", err)
	}
	channel := &storage.Channel{
		Name:           "admin-model-test-channel",
		Type:           storage.ChannelTypeNewAPI,
		SiteURL:        site.URL,
		APIBaseURL:     api.URL,
		PasswordCipher: keyCipher,
		CredentialMode: storage.CredentialModeToken,
	}
	if err := channels.Create(channel); err != nil {
		t.Fatalf("create channel: %v", err)
	}
	group := &storage.GatewayGroup{
		Name:              "admin-model-test-group",
		Status:            storage.GatewayGroupStatusActive,
		RateSortDirection: "asc",
	}
	if err := groups.Create(group); err != nil {
		t.Fatalf("create group: %v", err)
	}
	if err := routes.SaveForGroup(group.ID, []storage.GatewayRoute{{
		SourceKind:       storage.GatewayRouteSourceMonitor,
		SourceChannelID:  channel.ID,
		SourceGroupName:  "deepseek",
		SourceAPIKeyName: "admin-test-key",
		Enabled:          true,
		Weight:           1,
		UpstreamProtocol: storage.GatewayUpstreamProtocolOpenAIChat,
	}}); err != nil {
		t.Fatalf("save route: %v", err)
	}
	saved, err := routes.ListByGroupID(group.ID)
	if err != nil || len(saved) != 1 {
		t.Fatalf("list route: %v (%d)", err, len(saved))
	}
	if err := routes.UpdateSourceKey(saved[0].ID, 17, "admin-test-key", keyCipher); err != nil {
		t.Fatalf("bind source key: %v", err)
	}

	svc := NewService(groups, nil, routes, usage, nil, channels, nil, cipher, nil)
	result, err := svc.TestGroupModel(context.Background(), group.ID, TestModelInput{
		Model:   "deepseek-v4-flash",
		RouteID: &saved[0].ID,
	})
	if err != nil {
		t.Fatalf("test model: %v", err)
	}
	if len(result) != 1 || !result[0].OK {
		t.Fatalf("result = %#v", result)
	}
	if apiHits != 1 || siteHits != 0 {
		t.Fatalf("upstream hits api=%d site=%d", apiHits, siteHits)
	}
	if result[0].RequestID == "" || result[0].UpstreamURL != api.URL+"/v1/chat/completions" {
		t.Fatalf("result trace fields = %#v", result[0])
	}

	page, err := usage.List(storage.GatewayUsageQuery{PageSize: 20})
	if err != nil {
		t.Fatalf("list usage: %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("usage items = %#v", page.Items)
	}
	row := page.Items[0]
	if row.RequestType != storage.GatewayRequestTypeModelTest || row.GatewayKeyID != 0 || !row.Success {
		t.Fatalf("admin test usage row = %#v", row)
	}
	if row.RequestID != result[0].RequestID || row.UpstreamURL != result[0].UpstreamURL {
		t.Fatalf("usage trace = %#v, result = %#v", row, result[0])
	}

	// 失败测试同样要留下可追踪记录，并固化上游错误摘要。
	failAPI = true
	failed, err := svc.TestGroupModel(context.Background(), group.ID, TestModelInput{
		Model:   "deepseek-v4-flash",
		RouteID: &saved[0].ID,
	})
	if err != nil {
		t.Fatalf("failed model test: %v", err)
	}
	if len(failed) != 1 || failed[0].OK || failed[0].StatusCode != http.StatusInternalServerError {
		t.Fatalf("failed result = %#v", failed)
	}
	page, err = usage.List(storage.GatewayUsageQuery{PageSize: 20})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("usage after failure: %v (%d)", err, len(page.Items))
	}
	failedRow := page.Items[0]
	if failedRow.Success || failedRow.RequestType != storage.GatewayRequestTypeModelTest ||
		failedRow.UpstreamURL != api.URL+"/v1/chat/completions" ||
		!strings.Contains(failedRow.ErrorMessage, "upstream test failure") {
		t.Fatalf("failed usage row = %#v", failedRow)
	}
}
