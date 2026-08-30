package gateway

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/bejix/upstream-ops/backend/storage"
)

// PricingCurrency identifies the unit used when an administrator entered a
// price. The gateway deliberately treats CNY_EQ_USD as a numeric 1:1 unit:
// no exchange-rate lookup is performed at request time.
const (
	PricingCurrencyUSD        = "USD"
	PricingCurrencyCNY        = "CNY_EQ_USD"
	PricingCurrencyRMB        = PricingCurrencyCNY
	PricingDefaultTimezone    = "Asia/Shanghai"
	PricingMaxTierCount       = 64
	PricingMaxPeakWindowCount = 32
)

// PricingTier is an input-context tier. MinInputTokens is inclusive and
// MaxInputTokens is exclusive; MaxInputTokens=0 means no upper bound. The
// input count includes fresh input, cache reads and cache creation tokens.
type PricingTier struct {
	MinInputTokens             int64   `json:"min_input_tokens"`
	MaxInputTokens             int64   `json:"max_input_tokens"`
	InputPricePerToken         float64 `json:"input_price_per_token"`
	OutputPricePerToken        float64 `json:"output_price_per_token"`
	CacheCreationPricePerToken float64 `json:"cache_creation_price_per_token"`
	CacheReadPricePerToken     float64 `json:"cache_read_price_per_token"`
}

// Aliases keep the type discoverable for callers that use the storage naming
// convention while retaining one canonical JSON representation.
type ModelPriceTier = PricingTier
type PriceTier = PricingTier

// PeakPriceWindow describes a local-time price multiplier. Weekdays use ISO
// values 1=Monday through 7=Sunday; an empty list means every day. A window
// may cross midnight (for example 22:00-08:00).
type PeakPriceWindow struct {
	Weekdays    []int   `json:"weekdays,omitempty"`
	StartMinute int     `json:"start_minute"`
	EndMinute   int     `json:"end_minute"`
	Timezone    string  `json:"timezone,omitempty"`
	Multiplier  float64 `json:"multiplier"`
}

type PricingPeakWindow = PeakPriceWindow
type ModelPeakWindow = PeakPriceWindow

// PricingSelection contains optional audit information for callers that need
// to explain why a price was selected. ResolveForUsage returns only the
// ModelPricing for compatibility with the existing billing path.
type PricingSelection struct {
	Pricing          ModelPricing
	Currency         string
	TierMinTokens    int64
	TierMaxTokens    int64
	PeakMultiplier   float64
	PeakWindowActive bool
}

func normalizePricingCurrency(raw string) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CNY", "RMB", "CNY_EQ_USD", "RMB_EQ_USD", "CNY- EQ-USD":
		return PricingCurrencyCNY
	case "", "USD", "USD_EQ_USD":
		return PricingCurrencyUSD
	default:
		return strings.ToUpper(strings.TrimSpace(raw))
	}
}

func finiteNonNegativePrice(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

func validateTierList(raw string) ([]PricingTier, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" || raw == "[]" {
		return nil, nil
	}
	var tiers []PricingTier
	if err := json.Unmarshal([]byte(raw), &tiers); err != nil {
		return nil, fmt.Errorf("tiers_json must be a JSON array: %w", err)
	}
	if len(tiers) > PricingMaxTierCount {
		return nil, fmt.Errorf("tiers_json contains too many tiers (max %d)", PricingMaxTierCount)
	}
	for i := range tiers {
		t := &tiers[i]
		if t.MinInputTokens < 0 || t.MaxInputTokens < 0 {
			return nil, fmt.Errorf("tiers_json[%d] token bounds must be non-negative", i)
		}
		if t.MaxInputTokens > 0 && t.MaxInputTokens <= t.MinInputTokens {
			return nil, fmt.Errorf("tiers_json[%d] max_input_tokens must be greater than min_input_tokens", i)
		}
		for _, p := range []float64{
			t.InputPricePerToken,
			t.OutputPricePerToken,
			t.CacheCreationPricePerToken,
			t.CacheReadPricePerToken,
		} {
			if !finiteNonNegativePrice(p) {
				return nil, fmt.Errorf("tiers_json[%d] prices must be finite non-negative numbers", i)
			}
		}
	}
	sort.SliceStable(tiers, func(i, j int) bool {
		if tiers[i].MinInputTokens != tiers[j].MinInputTokens {
			return tiers[i].MinInputTokens < tiers[j].MinInputTokens
		}
		return tiers[i].MaxInputTokens < tiers[j].MaxInputTokens
	})
	for i := 1; i < len(tiers); i++ {
		prev, cur := tiers[i-1], tiers[i]
		if prev.MaxInputTokens == 0 || cur.MinInputTokens < prev.MaxInputTokens {
			return nil, fmt.Errorf("tiers_json ranges overlap at index %d", i)
		}
	}
	return tiers, nil
}

// peakWindowInput accepts the current schema plus a few names used by older
// hand-written configurations (days / price_multiplier / start / end).
type peakWindowInput struct {
	Weekdays        []int    `json:"weekdays"`
	Days            []int    `json:"days"`
	DaysOfWeek      []int    `json:"days_of_week"`
	StartMinute     *int     `json:"start_minute"`
	EndMinute       *int     `json:"end_minute"`
	Start           *int     `json:"start"`
	End             *int     `json:"end"`
	Timezone        string   `json:"timezone"`
	Multiplier      *float64 `json:"multiplier"`
	PriceMultiplier *float64 `json:"price_multiplier"`
}

func parseMinuteAlias(v *int, fallback *int) int {
	if v != nil {
		return *v
	}
	if fallback != nil {
		return *fallback
	}
	return 0
}

func validatePeakWindowList(raw string) ([]PeakPriceWindow, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" || raw == "[]" {
		return nil, nil
	}
	var in []peakWindowInput
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return nil, fmt.Errorf("peak_windows_json must be a JSON array: %w", err)
	}
	if len(in) > PricingMaxPeakWindowCount {
		return nil, fmt.Errorf("peak_windows_json contains too many windows (max %d)", PricingMaxPeakWindowCount)
	}
	out := make([]PeakPriceWindow, 0, len(in))
	for i, item := range in {
		days := item.Weekdays
		if len(days) == 0 {
			days = item.Days
		}
		if len(days) == 0 {
			days = item.DaysOfWeek
		}
		seenDays := make(map[int]struct{}, len(days))
		normalizedDays := make([]int, 0, len(days))
		for _, day := range days {
			// Accept Go's Sunday=0 convention as an input convenience, but
			// persist it as ISO Sunday=7.
			if day == 0 {
				day = 7
			}
			if day < 1 || day > 7 {
				return nil, fmt.Errorf("peak_windows_json[%d] weekdays must be 1..7", i)
			}
			if _, ok := seenDays[day]; ok {
				continue
			}
			seenDays[day] = struct{}{}
			normalizedDays = append(normalizedDays, day)
		}
		sort.Ints(normalizedDays)
		start := parseMinuteAlias(item.StartMinute, item.Start)
		end := parseMinuteAlias(item.EndMinute, item.End)
		if start < 0 || start > 1440 || end < 0 || end > 1440 {
			return nil, fmt.Errorf("peak_windows_json[%d] minutes must be between 0 and 1440", i)
		}
		multiplier := 0.0
		if item.Multiplier != nil {
			multiplier = *item.Multiplier
		} else if item.PriceMultiplier != nil {
			multiplier = *item.PriceMultiplier
		} else {
			multiplier = 1
		}
		if math.IsNaN(multiplier) || math.IsInf(multiplier, 0) || multiplier <= 0 {
			return nil, fmt.Errorf("peak_windows_json[%d] multiplier must be a finite number greater than 0", i)
		}
		tz := strings.TrimSpace(item.Timezone)
		if tz == "" {
			tz = PricingDefaultTimezone
		}
		if _, err := time.LoadLocation(tz); err != nil {
			return nil, fmt.Errorf("peak_windows_json[%d] invalid timezone %q: %w", i, tz, err)
		}
		out = append(out, PeakPriceWindow{
			Weekdays: normalizedDays, StartMinute: start, EndMinute: end,
			Timezone: tz, Multiplier: multiplier,
		})
	}
	return out, nil
}

// NormalizeModelPriceOverride validates and canonicalizes an override before
// persistence. It is exported so HTTP handlers and import jobs share exactly
// the same safety checks.
func NormalizeModelPriceOverride(item *storage.ModelPriceOverride) error {
	if item == nil {
		return fmt.Errorf("price override is required")
	}
	item.ModelName = strings.TrimSpace(item.ModelName)
	if item.ModelName == "" {
		return fmt.Errorf("model_name is required")
	}
	if len(item.ModelName) > 256 {
		return fmt.Errorf("model_name is too long")
	}
	for name, p := range map[string]float64{
		"input_price_per_token":          item.InputPricePerToken,
		"output_price_per_token":         item.OutputPricePerToken,
		"cache_creation_price_per_token": item.CacheCreationPricePerToken,
		"cache_read_price_per_token":     item.CacheReadPricePerToken,
	} {
		if !finiteNonNegativePrice(p) {
			return fmt.Errorf("%s must be a finite non-negative number", name)
		}
	}
	item.Currency = normalizePricingCurrency(item.Currency)
	if len(item.Currency) > 16 {
		return fmt.Errorf("currency is too long")
	}
	tiers, err := validateTierList(item.TiersJSON)
	if err != nil {
		return err
	}
	peaks, err := validatePeakWindowList(item.PeakWindowsJSON)
	if err != nil {
		return err
	}
	if len(tiers) == 0 {
		item.TiersJSON = "[]"
	} else if b, e := json.Marshal(tiers); e != nil {
		return fmt.Errorf("encode tiers_json: %w", e)
	} else {
		item.TiersJSON = string(b)
	}
	if len(peaks) == 0 {
		item.PeakWindowsJSON = "[]"
	} else if b, e := json.Marshal(peaks); e != nil {
		return fmt.Errorf("encode peak_windows_json: %w", e)
	} else {
		item.PeakWindowsJSON = string(b)
	}
	return nil
}

// ValidateModelPriceOverride is the validation-only spelling used by callers
// that do not want normalization side effects.
func ValidateModelPriceOverride(item *storage.ModelPriceOverride) error {
	clone := storage.ModelPriceOverride{}
	if item != nil {
		clone = *item
	}
	return NormalizeModelPriceOverride(&clone)
}

func pricingFromTier(t PricingTier) ModelPricing {
	return ModelPricing{
		InputPricePerToken:         t.InputPricePerToken,
		OutputPricePerToken:        t.OutputPricePerToken,
		CacheCreationPricePerToken: t.CacheCreationPricePerToken,
		CacheReadPricePerToken:     t.CacheReadPricePerToken,
	}
}

func (p ModelPricing) scalePrice(multiplier float64) ModelPricing {
	if multiplier == 1 {
		return p
	}
	return ModelPricing{
		InputPricePerToken:         p.InputPricePerToken * multiplier,
		OutputPricePerToken:        p.OutputPricePerToken * multiplier,
		CacheCreationPricePerToken: p.CacheCreationPricePerToken * multiplier,
		CacheReadPricePerToken:     p.CacheReadPricePerToken * multiplier,
	}
}

func (c *PricingCatalog) overrideForModel(model string) *storage.ModelPriceOverride {
	if c == nil || c.overrides == nil {
		return nil
	}
	for _, candidate := range []string{strings.TrimSpace(model), strings.ToLower(strings.TrimSpace(model))} {
		if candidate == "" {
			continue
		}
		item, err := c.overrides.FindByModel(candidate)
		if err == nil && item != nil && item.Enabled {
			return item
		}
	}
	return nil
}

func usageInputTokenCount(tokens UsageTokens) int64 {
	input := int64(tokens.InputTokens)
	creation := int64(tokens.CacheCreationTokens)
	if creation == 0 {
		creation = int64(tokens.CacheCreation5mTokens + tokens.CacheCreation1hTokens)
	}
	read := int64(tokens.CacheReadTokens)
	if input < 0 {
		input = 0
	}
	if creation < 0 {
		creation = 0
	}
	if read < 0 {
		read = 0
	}
	return input + creation + read
}

func weekdayMatches(days []int, weekday time.Weekday) bool {
	if len(days) == 0 {
		return true
	}
	iso := int(weekday)
	if iso == 0 {
		iso = 7
	}
	for _, day := range days {
		if day == iso {
			return true
		}
	}
	return false
}

func peakWindowMatches(window PeakPriceWindow, at time.Time) bool {
	loc, err := time.LoadLocation(window.Timezone)
	if err != nil {
		return false
	}
	local := at.In(loc)
	minute := local.Hour()*60 + local.Minute()
	start, end := window.StartMinute, window.EndMinute
	if start == end {
		return weekdayMatches(window.Weekdays, local.Weekday())
	}
	if start < end {
		return weekdayMatches(window.Weekdays, local.Weekday()) && minute >= start && minute < end
	}
	// Cross-midnight: the after-midnight portion belongs to the previous
	// day's window, so inspect both the current and previous weekday.
	if minute >= start && weekdayMatches(window.Weekdays, local.Weekday()) {
		return true
	}
	previous := local.AddDate(0, 0, -1)
	return minute < end && weekdayMatches(window.Weekdays, previous.Weekday())
}

func selectPeakWindow(windows []PeakPriceWindow, at time.Time) (float64, bool) {
	multiplier := 1.0
	active := false
	for _, window := range windows {
		if !peakWindowMatches(window, at) {
			continue
		}
		if !active || window.Multiplier > multiplier {
			multiplier = window.Multiplier
		}
		active = true
	}
	return multiplier, active
}

func (c *PricingCatalog) resolveSelection(model string, tokens UsageTokens, at time.Time) PricingSelection {
	item := c.overrideForModel(model)
	if item == nil {
		return PricingSelection{Pricing: c.Resolve(model), Currency: PricingCurrencyUSD, PeakMultiplier: 1}
	}
	p := ModelPricing{
		InputPricePerToken:         item.InputPricePerToken,
		OutputPricePerToken:        item.OutputPricePerToken,
		CacheCreationPricePerToken: item.CacheCreationPricePerToken,
		CacheReadPricePerToken:     item.CacheReadPricePerToken,
	}
	selection := PricingSelection{Pricing: p, Currency: normalizePricingCurrency(item.Currency), PeakMultiplier: 1}
	if tiers, err := validateTierList(item.TiersJSON); err == nil {
		input := usageInputTokenCount(tokens)
		for _, tier := range tiers {
			if input < tier.MinInputTokens {
				continue
			}
			if tier.MaxInputTokens > 0 && input >= tier.MaxInputTokens {
				continue
			}
			selection.Pricing = pricingFromTier(tier)
			selection.TierMinTokens = tier.MinInputTokens
			selection.TierMaxTokens = tier.MaxInputTokens
			break
		}
	}
	if windows, err := validatePeakWindowList(item.PeakWindowsJSON); err == nil && len(windows) > 0 {
		multiplier, active := selectPeakWindow(windows, at)
		selection.PeakMultiplier = multiplier
		selection.PeakWindowActive = active
		selection.Pricing = selection.Pricing.scalePrice(multiplier)
	}
	return selection
}

// ResolveForUsage selects an override tier and peak/off-peak multiplier for a
// completed usage record. The timestamp should be the request start time so a
// slow response cannot move a request across a peak boundary.
func (c *PricingCatalog) ResolveForUsage(model string, tokens UsageTokens, at time.Time) ModelPricing {
	if c == nil {
		return ModelPricing{}
	}
	return c.resolveSelection(model, tokens, at).Pricing
}

// ResolveForInputTokens is a convenience for callers that only have a total
// input count (for example an estimate or an admin preview).
func (c *PricingCatalog) ResolveForInputTokens(model string, inputTokens int64, at time.Time) ModelPricing {
	if inputTokens < 0 {
		inputTokens = 0
	}
	return c.ResolveForUsage(model, UsageTokens{InputTokens: int(inputTokens)}, at)
}

// ResolveForUsageSelection exposes the selected tier and multiplier for admin
// previews without duplicating the matching logic in another package.
func (c *PricingCatalog) ResolveForUsageSelection(model string, tokens UsageTokens, at time.Time) PricingSelection {
	if c == nil {
		return PricingSelection{}
	}
	return c.resolveSelection(model, tokens, at)
}

type domesticPriceSeed struct {
	model string
	in    float64
	read  float64
	out   float64
}

func domesticPeakWindowsJSON() string {
	windows := []PeakPriceWindow{
		{Weekdays: []int{1, 2, 3, 4, 5}, StartMinute: 9 * 60, EndMinute: 12 * 60, Timezone: PricingDefaultTimezone, Multiplier: 2},
		{Weekdays: []int{1, 2, 3, 4, 5}, StartMinute: 14 * 60, EndMinute: 18 * 60, Timezone: PricingDefaultTimezone, Multiplier: 2},
	}
	b, _ := json.Marshal(windows)
	return string(b)
}

// DomesticPriceSeeds returns the domestic RMB price set requested for the
// gateway. Values are yuan per million token, then converted to per-token
// numbers while preserving the deliberate 1:1 internal numeric convention.
func DomesticPriceSeeds() []storage.ModelPriceOverride {
	seeds := []domesticPriceSeed{
		{model: "glm-5.3", in: 8, read: 2, out: 28},
		{model: "glm-5.3-flash", in: 0.4, read: 0.115, out: 1.4},
		{model: "minimax-m3", in: 2.1, read: 0.42, out: 8.4},
		{model: "kimi-k2.6", in: 6.5, read: 1.1, out: 27},
		{model: "kimi-k3", in: 20, read: 2, out: 100},
		{model: "deepseek-v4-flash", in: 1.5, read: 0.05, out: 4.5},
		{model: "deepseek-v4-pro", in: 4.5, read: 0.15, out: 13.5},
	}
	peakJSON := domesticPeakWindowsJSON()
	out := make([]storage.ModelPriceOverride, 0, len(seeds))
	for _, seed := range seeds {
		item := storage.ModelPriceOverride{
			ModelName:                  seed.model,
			InputPricePerToken:         seed.in / 1_000_000,
			OutputPricePerToken:        seed.out / 1_000_000,
			CacheCreationPricePerToken: seed.in / 1_000_000,
			CacheReadPricePerToken:     seed.read / 1_000_000,
			Currency:                   PricingCurrencyCNY,
			TiersJSON:                  "[]",
			PeakWindowsJSON:            "[]",
			Enabled:                    true,
		}
		if strings.HasPrefix(strings.ToLower(seed.model), "deepseek-v4-") {
			item.PeakWindowsJSON = peakJSON
		}
		out = append(out, item)
	}
	return out
}

// SeedDomesticPriceOverrides inserts the domestic prices that are missing.
// Existing rows, including user-customized values, are never overwritten.
func SeedDomesticPriceOverrides(repo *storage.ModelPriceOverrides) (int, error) {
	if repo == nil {
		return 0, fmt.Errorf("model price repository is required")
	}
	existing, err := repo.List()
	if err != nil {
		return 0, err
	}
	seen := make(map[string]struct{}, len(existing))
	for _, item := range existing {
		seen[strings.ToLower(strings.TrimSpace(item.ModelName))] = struct{}{}
	}
	inserted := 0
	for _, item := range DomesticPriceSeeds() {
		key := strings.ToLower(strings.TrimSpace(item.ModelName))
		if _, ok := seen[key]; ok {
			continue
		}
		if err := NormalizeModelPriceOverride(&item); err != nil {
			return inserted, err
		}
		if err := repo.Upsert(&item); err != nil {
			return inserted, err
		}
		seen[key] = struct{}{}
		inserted++
	}
	return inserted, nil
}
