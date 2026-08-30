package gateway

import (
	"strings"
	"testing"

	"github.com/bejix/upstream-ops/backend/storage"
)

func TestCalculateCostForGroupPerRequest(t *testing.T) {
	group := &storage.GatewayGroup{
		BillingMode:     storage.GatewayBillingModePerRequest,
		PerRequestPrice: 0.015,
	}
	// 固定售价不随上游账号倍率变化。
	got := CalculateCostForGroup(group, ModelPricing{
		InputPricePerToken:  1,
		OutputPricePerToken: 1,
	}, UsageTokens{InputTokens: 100, OutputTokens: 50}, 0.05, 0.2, true)
	if got.BillingMode != string(BillingModePerRequest) || got.TotalCost != 0.015 || got.ActualCost != 0.015 {
		t.Fatalf("success cost = %+v", got)
	}

	failed := CalculateCostForGroup(group, ModelPricing{InputPricePerToken: 1}, UsageTokens{InputTokens: 100}, 1, 1, false)
	if failed.BillingMode != string(BillingModePerRequest) || failed.TotalCost != 0 || failed.ActualCost != 0 {
		t.Fatalf("failed attempt cost = %+v", failed)
	}
}

func TestCalculateCostForGroupTokenKeepsMultiplier(t *testing.T) {
	group := &storage.GatewayGroup{BillingMode: storage.GatewayBillingModeToken}
	got := CalculateCostForGroup(group, ModelPricing{
		InputPricePerToken:  0.001,
		OutputPricePerToken: 0.002,
	}, UsageTokens{InputTokens: 10, OutputTokens: 5}, 0.06, 0.06, true)
	if got.BillingMode != string(BillingModeToken) || got.TotalCost != 0.02 || got.ActualCost != 0.0012 {
		t.Fatalf("token cost = %+v", got)
	}
}

func TestParseBillingMode(t *testing.T) {
	for _, raw := range []string{"", "token", "per_request", "per-request", "request"} {
		if _, err := parseBillingMode(raw); err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
	}
	if _, err := parseBillingMode("tokens"); err == nil || !strings.Contains(err.Error(), "billing_mode") {
		t.Fatalf("expected invalid billing mode error, got %v", err)
	}
}

func TestCreateGroupPerRequestBillingPersists(t *testing.T) {
	db := openGatewayTestDB(t)
	groups := storage.NewGatewayGroups(db)
	svc := NewService(groups, storage.NewGatewayKeys(db), storage.NewGatewayRoutes(db), nil, nil, nil, nil, nil, nil)

	g, err := svc.CreateGroup(CreateGroupInput{
		Name:            "fixed-price",
		BillingMode:     "per_request",
		PerRequestPrice: 0.02,
	})
	if err != nil {
		t.Fatalf("create group: %v", err)
	}
	if g.BillingMode != storage.GatewayBillingModePerRequest || g.PerRequestPrice != 0.02 {
		t.Fatalf("created group = %+v", g)
	}

	updated, err := svc.UpdateGroup(g.ID, UpdateGroupInput{BillingMode: stringPtr("token")})
	if err != nil {
		t.Fatalf("switch billing mode: %v", err)
	}
	if updated.BillingMode != storage.GatewayBillingModeToken || updated.PerRequestPrice != 0.02 {
		t.Fatalf("updated group = %+v", updated)
	}
}

func TestCreateGroupRejectsEmptyPerRequestPrice(t *testing.T) {
	db := openGatewayTestDB(t)
	svc := NewService(storage.NewGatewayGroups(db), storage.NewGatewayKeys(db), storage.NewGatewayRoutes(db), nil, nil, nil, nil, nil, nil)
	if _, err := svc.CreateGroup(CreateGroupInput{Name: "invalid-fixed", BillingMode: "per_request"}); err == nil {
		t.Fatal("expected empty per-request price to be rejected")
	}
}

func stringPtr(v string) *string { return &v }
