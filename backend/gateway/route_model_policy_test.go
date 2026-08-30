package gateway

import (
	"testing"

	"github.com/bejix/upstream-ops/backend/storage"
)

func TestRouteAllowsModel(t *testing.T) {
	tests := []struct {
		name      string
		whitelist string
		model     string
		want      bool
	}{
		{name: "empty allows all", model: "gpt-5", want: true},
		{name: "json exact match", whitelist: `["gpt-5","kimi-k2.6"]`, model: "kimi-k2.6", want: true},
		{name: "json rejects other model", whitelist: `["gpt-5"]`, model: "kimi-k2.6", want: false},
		{name: "wildcard allows all", whitelist: `["*"]`, model: "anything", want: true},
		{name: "csv compatibility", whitelist: "gpt-5, kimi-k2.6", model: "kimi-k2.6", want: true},
		{name: "empty request allows all", whitelist: `["gpt-5"]`, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			route := &storage.GatewayRoute{ModelWhitelistJSON: tt.whitelist}
			if got := RouteAllowsModel(route, tt.model); got != tt.want {
				t.Fatalf("RouteAllowsModel() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNormalizeModelWhitelistJSON(t *testing.T) {
	if got := normalizeModelWhitelistJSON("gpt-5, gpt-5\nkimi-k2.6"); got != `["gpt-5","kimi-k2.6"]` {
		t.Fatalf("normalized whitelist = %q", got)
	}
	if got := normalizeModelWhitelistJSON("[]"); got != "" {
		t.Fatalf("empty whitelist = %q, want empty", got)
	}
}

func TestFilterRoutesByModelPreservesOrder(t *testing.T) {
	routes := []ScoredRoute{
		{Route: storage.GatewayRoute{ID: 1, ModelWhitelistJSON: `["gpt-5"]`}},
		{Route: storage.GatewayRoute{ID: 2}},
		{Route: storage.GatewayRoute{ID: 3, ModelWhitelistJSON: `["kimi-k2.6"]`}},
	}
	got := FilterRoutesByModel(routes, "gpt-5")
	if len(got) != 2 || got[0].Route.ID != 1 || got[1].Route.ID != 2 {
		t.Fatalf("filtered route order = %#v", got)
	}
}

func TestFilterRoutesByResolvedModelAppliesMappingBeforeWhitelist(t *testing.T) {
	routes := []ScoredRoute{
		{
			Route: storage.GatewayRoute{
				ID:                 1,
				ModelWhitelistJSON: `["gpt-5.6-luna"]`,
			},
		},
		{
			Route: storage.GatewayRoute{
				ID:                 2,
				ModelWhitelistJSON: `["deepseek-v4-flash"]`,
			},
		},
	}

	got := FilterRoutesByResolvedModel(
		routes,
		"deepseek-v4-flash",
		map[string]string{"deepseek-v4-flash": "gpt-5.6-luna"},
	)
	if len(got) != 1 || got[0].Route.ID != 1 {
		t.Fatalf("resolved-model routes = %#v, want only route 1", got)
	}
}
