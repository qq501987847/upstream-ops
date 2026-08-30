package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
