package gateway

import (
	"testing"
	"time"

	"github.com/bejix/upstream-ops/backend/storage"
)

func TestPricingCatalogResolveForUsageTierAndPeak(t *testing.T) {
	db := openGatewayTestDB(t)
	repo := storage.NewModelPriceOverrides(db)
	item := &storage.ModelPriceOverride{
		ModelName:                  "tiered-model",
		InputPricePerToken:         1e-6,
		OutputPricePerToken:        2e-6,
		CacheCreationPricePerToken: 3e-6,
		CacheReadPricePerToken:     4e-7,
		Currency:                   PricingCurrencyCNY,
		TiersJSON: `[
			{"min_input_tokens":0,"max_input_tokens":1000,"input_price_per_token":0.000001,"output_price_per_token":0.000002,"cache_creation_price_per_token":0.000003,"cache_read_price_per_token":0.0000004},
			{"min_input_tokens":1000,"max_input_tokens":0,"input_price_per_token":0.000002,"output_price_per_token":0.000004,"cache_creation_price_per_token":0.000006,"cache_read_price_per_token":0.0000008}
		]`,
		PeakWindowsJSON: `[{"weekdays":[1,2,3,4,5],"start_minute":540,"end_minute":600,"timezone":"Asia/Shanghai","multiplier":2}]`,
		Enabled:         true,
	}
	if err := NormalizeModelPriceOverride(item); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if err := repo.Upsert(item); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	cat := NewPricingCatalog(repo)
	// 900 fresh + 100 cache-read = exactly 1000, so the second tier applies.
	peak := time.Date(2026, time.January, 5, 9, 30, 0, 0, mustLocation(t, PricingDefaultTimezone))
	p := cat.ResolveForUsage("tiered-model", UsageTokens{InputTokens: 900, CacheReadTokens: 100, OutputTokens: 10}, peak)
	if p.InputPricePerToken != 4e-6 || p.OutputPricePerToken != 8e-6 || p.CacheReadPricePerToken != 1.6e-6 {
		t.Fatalf("peak tier pricing = %+v", p)
	}
	offPeak := time.Date(2026, time.January, 5, 10, 0, 0, 0, mustLocation(t, PricingDefaultTimezone))
	p = cat.ResolveForUsage("tiered-model", UsageTokens{InputTokens: 999}, offPeak)
	if p.InputPricePerToken != 1e-6 || p.OutputPricePerToken != 2e-6 {
		t.Fatalf("off-peak base tier pricing = %+v", p)
	}
}

func TestPeakPriceWindowCrossMidnightUsesStartingWeekday(t *testing.T) {
	window := PeakPriceWindow{Weekdays: []int{1}, StartMinute: 22 * 60, EndMinute: 2 * 60, Timezone: PricingDefaultTimezone, Multiplier: 2}
	monLate := time.Date(2026, time.January, 5, 23, 0, 0, 0, mustLocation(t, PricingDefaultTimezone))
	tueEarly := time.Date(2026, time.January, 6, 1, 0, 0, 0, mustLocation(t, PricingDefaultTimezone))
	tueLate := time.Date(2026, time.January, 6, 23, 0, 0, 0, mustLocation(t, PricingDefaultTimezone))
	if !peakWindowMatches(window, monLate) || !peakWindowMatches(window, tueEarly) || peakWindowMatches(window, tueLate) {
		t.Fatal("cross-midnight weekday matching is incorrect")
	}
}

func TestSelectPeakWindowAppliesOffPeakDiscount(t *testing.T) {
	at := time.Date(2026, time.January, 5, 9, 30, 0, 0, mustLocation(t, PricingDefaultTimezone))
	windows := []PeakPriceWindow{
		{Weekdays: []int{1}, StartMinute: 9 * 60, EndMinute: 10 * 60, Timezone: PricingDefaultTimezone, Multiplier: 0.5},
	}
	multiplier, active := selectPeakWindow(windows, at)
	if !active || multiplier != 0.5 {
		t.Fatalf("discount window = (%v, %v), want (0.5, true)", multiplier, active)
	}
}

func TestNormalizeModelPriceOverrideRejectsOverlappingTiers(t *testing.T) {
	item := &storage.ModelPriceOverride{
		ModelName:       "bad-tier",
		TiersJSON:       `[{"min_input_tokens":0,"max_input_tokens":100,"input_price_per_token":1},{"min_input_tokens":50,"max_input_tokens":0,"input_price_per_token":1}]`,
		PeakWindowsJSON: "[]",
	}
	if err := NormalizeModelPriceOverride(item); err == nil {
		t.Fatal("expected overlapping tiers to be rejected")
	}
}

func TestSeedDomesticPriceOverridesDoesNotOverwriteExisting(t *testing.T) {
	db := openGatewayTestDB(t)
	repo := storage.NewModelPriceOverrides(db)
	custom := &storage.ModelPriceOverride{ModelName: "kimi-k3", InputPricePerToken: 99, Enabled: true}
	if err := repo.Upsert(custom); err != nil {
		t.Fatalf("insert custom: %v", err)
	}
	inserted, err := SeedDomesticPriceOverrides(repo)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if inserted == 0 {
		t.Fatal("expected domestic prices to be seeded")
	}
	got, err := repo.FindByModel("kimi-k3")
	if err != nil {
		t.Fatalf("find custom: %v", err)
	}
	if got.InputPricePerToken != 99 {
		t.Fatalf("existing price overwritten: %+v", got)
	}
}

func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load location %q: %v", name, err)
	}
	return loc
}
