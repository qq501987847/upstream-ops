package gateway

import (
	"encoding/json"
	"strings"

	"github.com/bejix/upstream-ops/backend/storage"
)

// normalizeModelWhitelistJSON accepts the persisted JSON array format and a
// comma/newline separated value for hand-written API requests. Empty means no
// route-level restriction. Invalid JSON is treated as a list of raw tokens so
// a malformed edit cannot silently broaden a configured allow-list.
func normalizeModelWhitelistJSON(raw string) string {
	items := parseModelWhitelist(raw)
	if len(items) == 0 {
		return ""
	}
	b, err := json.Marshal(items)
	if err != nil {
		return ""
	}
	return string(b)
}

func parseModelWhitelist(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" || raw == "[]" {
		return nil
	}
	var values []string
	if strings.HasPrefix(raw, "[") {
		if err := json.Unmarshal([]byte(raw), &values); err == nil {
			return uniqueModelIDs(values)
		}
	}
	return uniqueModelIDs(strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	}))
}

func uniqueModelIDs(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// RouteAllowsModel uses a model ID directly. It is kept for compatibility with
// callers that already have the model name they want to compare.
func RouteAllowsModel(route *storage.GatewayRoute, requestedModel string) bool {
	if route == nil {
		return false
	}
	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" {
		return true
	}
	allowed := parseModelWhitelist(route.ModelWhitelistJSON)
	if len(allowed) == 0 {
		return true
	}
	for _, model := range allowed {
		if model == "*" || model == requestedModel {
			return true
		}
	}
	return false
}

// RouteAllowsResolvedModel applies a route's model mapping before checking its
// whitelist. A whitelist is therefore expressed in the model ID that will be
// sent to the upstream provider. This prevents a route advertising client
// model A from being selected when its mapping actually sends unsupported
// model B. When there is no mapping, requested and upstream are identical and
// existing whitelist configurations keep their behavior.
func RouteAllowsResolvedModel(route *storage.GatewayRoute, requestedModel, upstreamModel string) bool {
	if route == nil {
		return false
	}
	requestedModel = strings.TrimSpace(requestedModel)
	upstreamModel = strings.TrimSpace(upstreamModel)
	if upstreamModel == "" {
		upstreamModel = requestedModel
	}
	if upstreamModel == "" {
		return true
	}
	allowed := parseModelWhitelist(route.ModelWhitelistJSON)
	if len(allowed) == 0 {
		return true
	}
	for _, model := range allowed {
		if model == "*" || model == upstreamModel {
			return true
		}
	}
	return false
}

// ResolveRouteModel resolves route-local mapping followed by group mapping.
// The returned chain is useful for usage diagnostics and mirrors the runtime
// forwarding order.
func ResolveRouteModel(requestedModel string, route *storage.GatewayRoute, groupMaps ...map[string]string) (string, string) {
	if route == nil {
		return strings.TrimSpace(requestedModel), ""
	}
	maps := make([]map[string]string, 0, 1+len(groupMaps))
	maps = append(maps, map[string]string(ParseModelMapping(route.ModelMappingJSON)))
	maps = append(maps, groupMaps...)
	return ResolveModel(requestedModel, maps...)
}

// FilterRoutesByModel removes routes whose explicit model allow-list does not
// contain requestedModel while preserving the scheduler's existing order.
func FilterRoutesByModel(routes []ScoredRoute, requestedModel string) []ScoredRoute {
	if strings.TrimSpace(requestedModel) == "" {
		return routes
	}
	out := make([]ScoredRoute, 0, len(routes))
	for _, scored := range routes {
		if RouteAllowsModel(&scored.Route, requestedModel) {
			out = append(out, scored)
		}
	}
	return out
}

// FilterRoutesByResolvedModel resolves each route independently and then
// applies its whitelist. Mapping layers are supplied in runtime order after
// the route-local mapping (normally just the group mapping).
func FilterRoutesByResolvedModel(routes []ScoredRoute, requestedModel string, groupMaps ...map[string]string) []ScoredRoute {
	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" {
		return routes
	}
	out := make([]ScoredRoute, 0, len(routes))
	for _, scored := range routes {
		upstreamModel, _ := ResolveRouteModel(requestedModel, &scored.Route, groupMaps...)
		if RouteAllowsResolvedModel(&scored.Route, requestedModel, upstreamModel) {
			out = append(out, scored)
		}
	}
	return out
}

// AnyRouteAllowsResolvedModel is the allocation-free form used by the
// runtime's early model validation before route scoring.
func AnyRouteAllowsResolvedModel(routes []storage.GatewayRoute, requestedModel string, groupMaps ...map[string]string) bool {
	requestedModel = strings.TrimSpace(requestedModel)
	if requestedModel == "" {
		return true
	}
	for i := range routes {
		upstreamModel, _ := ResolveRouteModel(requestedModel, &routes[i], groupMaps...)
		if RouteAllowsResolvedModel(&routes[i], requestedModel, upstreamModel) {
			return true
		}
	}
	return false
}
