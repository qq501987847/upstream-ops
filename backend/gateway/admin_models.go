// 管理面：组模型预览、同步与探测。
package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bejix/upstream-ops/backend/gateway/protocol"
	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

func (a *AdminService) collectGroupModels(
	ctx context.Context,
	groupID uint,
) (preview []ModelPreviewItem, routeResults []ModelSyncRouteResult, err error) {
	group, err := a.Groups.FindByID(groupID)
	if err != nil {
		return nil, nil, err
	}
	routes, err := a.Routes.ListByGroupID(groupID)
	if err != nil {
		return nil, nil, err
	}
	if len(routes) == 0 {
		return nil, nil, nil
	}

	// 多路由并发 GET /v1/models；结果按下标写回，合并阶段再串行去重。
	pulls := make([]routeModelPull, len(routes))
	if len(routes) == 1 {
		pulls[0] = a.pullRouteModels(ctx, group, routes[0])
	} else {
		sem := make(chan struct{}, a.gatewayRuntime().RouteBatchConcurrency)
		var wg sync.WaitGroup
		for i := range routes {
			i, route := i, routes[i]
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					pulls[i] = routeModelPull{
						rr: ModelSyncRouteResult{
							RouteID:    route.ID,
							SourceKind: route.NormalizeSourceKind(),
							ChannelID:  route.SourceChannelID,
							ProviderID: route.GatewayProviderID,
							Label:      fmt.Sprintf("route#%d", route.ID),
							Error:      ctx.Err().Error(),
						},
					}
					return
				}
				pulls[i] = a.pullRouteModels(ctx, group, route)
			}()
		}
		wg.Wait()
	}

	byModel := map[string]map[string]ModelSource{}
	routeResults = make([]ModelSyncRouteResult, 0, len(pulls))
	for i, pull := range pulls {
		routeResults = append(routeResults, pull.rr)
		if !pull.merge {
			continue
		}
		route := routes[i]
		srcKey := fmt.Sprintf("%d:%d:%d:%v:%s",
			pull.src.RouteID, pull.src.ChannelID, route.GatewayProviderID,
			pull.src.SourceGroupID, pull.src.SourceGroupName)
		for _, m := range pull.models {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}
			if _, ok := byModel[m]; !ok {
				byModel[m] = map[string]ModelSource{}
			}
			byModel[m][srcKey] = pull.src
		}
	}

	preview = make([]ModelPreviewItem, 0, len(byModel))
	for id, srcMap := range byModel {
		sources := make([]ModelSource, 0, len(srcMap))
		for _, src := range srcMap {
			sources = append(sources, src)
		}
		preview = append(preview, ModelPreviewItem{
			ID:         id,
			ChannelIDs: a.channelIDsFromSources(sources),
			Sources:    sources,
		})
	}
	return preview, routeResults, nil
}

// pullRouteModels 单路由拉取上游模型清单（禁用/缺密钥记 skip，HTTP 失败记 error）。
// group 用于解析路由 UA 策略（与转发/模型测试一致）。

func (a *AdminService) pullRouteModels(ctx context.Context, group *storage.GatewayGroup, route storage.GatewayRoute) routeModelPull {
	rr := ModelSyncRouteResult{
		RouteID:    route.ID,
		SourceKind: route.NormalizeSourceKind(),
		ChannelID:  route.SourceChannelID,
		ProviderID: route.GatewayProviderID,
	}
	if !route.Enabled {
		rr.Skipped = true
		rr.SkipReason = "路由已禁用"
		rr.Label = fmt.Sprintf("route#%d", route.ID)
		return routeModelPull{rr: rr}
	}

	var models []string
	var src ModelSource
	// 拉模型无客户端 UA：组+路由解析后为空则用默认 UA
	ua := a.resolveAdminUserAgent(group, &route)

	if route.NormalizeSourceKind() == storage.GatewayRouteSourceProvider {
		target, resolveErr := a.resolveUpstreamTarget(&route)
		if resolveErr != nil {
			rr.Error = resolveErr.Error()
			rr.Label = fmt.Sprintf("直连 route#%d", route.ID)
			return routeModelPull{rr: rr}
		}
		name := ""
		if target.Provider != nil {
			name = target.Provider.Name
			rr.ProviderName = name
		}
		rr.Label = name
		if rr.Label == "" {
			rr.Label = fmt.Sprintf("直连 #%d", route.GatewayProviderID)
		}
		// 用 provider base + key 拉 /v1/models
		pseudo := &storage.Channel{
			ID:      0,
			Name:    rr.Label,
			SiteURL: target.BaseURL,
		}
		var fetchErr error
		models, fetchErr = a.fetchUpstreamModels(ctx, pseudo, target.APIKey, ua)
		if fetchErr != nil {
			rr.Error = fetchErr.Error()
			return routeModelPull{rr: rr}
		}
		src = ModelSource{
			RouteID:     route.ID,
			ChannelName: rr.Label,
		}
	} else {
		ch, chErr := a.Channels.FindByID(route.SourceChannelID)
		if chErr != nil {
			rr.Error = "渠道不存在: " + chErr.Error()
			rr.Label = fmt.Sprintf("渠道 #%d", route.SourceChannelID)
			return routeModelPull{rr: rr}
		}
		rr.ChannelName = ch.Name
		rr.Label = a.formatChannelGroupLabel(ch.Name, route.SourceGroupName, route.SourceChannelID)
		secret, decErr := a.Cipher.Decrypt(route.SourceAPIKeyCipher)
		if decErr != nil || strings.TrimSpace(secret) == "" {
			rr.Skipped = true
			rr.SkipReason = "未确保上游密钥"
			return routeModelPull{rr: rr}
		}
		var fetchErr error
		models, fetchErr = a.fetchUpstreamModels(ctx, ch, secret, ua)
		if fetchErr != nil {
			rr.Error = fetchErr.Error()
			return routeModelPull{rr: rr}
		}
		src = ModelSource{
			RouteID:         route.ID,
			ChannelID:       route.SourceChannelID,
			ChannelName:     ch.Name,
			SourceGroupID:   route.SourceGroupID,
			SourceGroupName: strings.TrimSpace(route.SourceGroupName),
		}
	}

	rr.OK = true
	rr.ModelCount = len(models)
	return routeModelPull{rr: rr, models: models, src: src, merge: true}
}

// PreviewGroupModels 预览聚合模型。
func (a *AdminService) PreviewGroupModels(ctx context.Context, groupID uint) ([]ModelPreviewItem, error) {
	preview, _, err := a.collectGroupModels(ctx, groupID)
	return preview, err
}

// SyncGroupModelsInput 同步组模型时可附带前端本地尚未落库的自定义模型。

func (a *AdminService) SyncGroupModels(ctx context.Context, groupID uint, in SyncGroupModelsInput) (*ModelSyncResult, error) {
	group, err := a.Groups.FindByID(groupID)
	if err != nil {
		return nil, err
	}
	// 失败路由跳过，成功的照常合并；整体仅在读库/写库失败时返回 error
	preview, routeResults, err := a.collectGroupModels(ctx, groupID)
	if err != nil {
		return nil, err
	}
	existing := a.ParseModelsJSON(group.ModelsJSON)
	// 模态设置是管理员对「公开模型」的策略，不是上游同步元数据。同步时按
	// client-visible ID 回填，避免一次拉 /v1/models 悄悄重置视觉白名单。
	visionByModel := make(map[string]bool, len(existing)+len(in.CustomModels))
	for _, it := range existing {
		visionByModel[it.ID] = it.VisionEnabled
	}
	for _, it := range in.CustomModels {
		if strings.TrimSpace(it.ID) != "" {
			visionByModel[strings.TrimSpace(it.ID)] = it.VisionEnabled
		}
	}
	custom := make([]ModelListItem, 0)
	customSeen := map[string]struct{}{}
	appendCustom := func(id string, visionEnabled bool) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := customSeen[id]; ok {
			return
		}
		customSeen[id] = struct{}{}
		custom = append(custom, ModelListItem{ID: id, Source: "custom", VisionEnabled: visionEnabled})
	}
	// 库内已保存的自定义
	for _, it := range existing {
		if it.Source == "custom" {
			appendCustom(it.ID, it.VisionEnabled)
		}
	}
	// 前端本地未保存的自定义（同步时一并保留，避免点同步冲掉）
	for _, it := range in.CustomModels {
		appendCustom(it.ID, it.VisionEnabled)
	}
	merged := make([]ModelListItem, 0, len(preview)+len(custom))
	seen := map[string]struct{}{}
	for _, p := range preview {
		seen[p.ID] = struct{}{}
		merged = append(merged, ModelListItem{
			ID:            p.ID,
			VisionEnabled: visionByModel[p.ID],
			Source:        "sync",
			ChannelIDs:    p.ChannelIDs,
			Sources:       p.Sources,
		})
	}
	for _, c := range custom {
		if _, ok := seen[c.ID]; ok {
			continue
		}
		merged = append(merged, c)
	}
	group.ModelsJSON = a.ModelsJSONString(merged)
	if err := a.Groups.Update(group); err != nil {
		return nil, err
	}
	a.invalidateModelsCache(groupID)

	res := &ModelSyncResult{
		Group:      group,
		ModelCount: len(preview),
		Routes:     routeResults,
	}
	for _, r := range routeResults {
		if r.Skipped {
			res.SkipCount++
		} else if r.OK {
			res.OKCount++
		} else {
			res.FailCount++
		}
	}
	return res, nil
}

// DiscoverRouteModels 读取单条已保存路由的实际上游模型清单，不修改组模型列表或白名单。
// 返回的 Models 是上游原始模型 ID，正好对应路由白名单的比较值。
func (a *AdminService) DiscoverRouteModels(ctx context.Context, routeID uint) (*RouteModelDiscoveryResult, error) {
	if routeID == 0 {
		return nil, errors.New("route id is required")
	}
	if a.Routes == nil {
		return nil, errors.New("routes storage unavailable")
	}
	route, err := a.Routes.FindByID(routeID)
	if err != nil {
		return nil, err
	}
	if a.Groups == nil {
		return nil, errors.New("groups storage unavailable")
	}
	group, err := a.Groups.FindByID(route.GatewayGroupID)
	if err != nil {
		return nil, err
	}

	pull := a.pullRouteModels(ctx, group, *route)
	result := &RouteModelDiscoveryResult{
		RouteID:           pull.rr.RouteID,
		SourceKind:        pull.rr.SourceKind,
		ChannelID:         pull.rr.ChannelID,
		ChannelName:       pull.rr.ChannelName,
		GatewayProviderID: pull.rr.ProviderID,
		ProviderName:      pull.rr.ProviderName,
		Label:             pull.rr.Label,
		Models:            uniqueModelIDs(pull.models),
		OK:                pull.rr.OK,
		Skipped:           pull.rr.Skipped,
		Error:             pull.rr.Error,
		SkipReason:        pull.rr.SkipReason,
	}
	result.ModelCount = len(result.Models)
	return result, nil
}

// TestModelInput 模型可用性探测。

func (a *AdminService) TestGroupModel(ctx context.Context, groupID uint, in TestModelInput) ([]ModelTestResult, error) {
	model := strings.TrimSpace(in.Model)
	if model == "" {
		return nil, errors.New("model is required")
	}
	group, err := a.Groups.FindByID(groupID)
	if err != nil {
		return nil, err
	}
	routes, err := a.Routes.ListByGroupID(groupID)
	if err != nil {
		return nil, err
	}
	groupMapping := ParseModelMapping(group.ModelMappingJSON)
	now := time.Now()

	targets := make([]storage.GatewayRoute, 0, len(routes))
	for _, r := range routes {
		if in.RouteID != nil {
			if r.ID != *in.RouteID {
				continue
			}
			// 单测时允许已暂停路由，便于手动验证
			if !r.Enabled {
				return nil, errors.New("route is disabled")
			}
			if r.NormalizeSourceKind() == storage.GatewayRouteSourceMonitor &&
				strings.TrimSpace(r.SourceAPIKeyCipher) == "" {
				return nil, errors.New("route missing upstream api key; run ensure-keys")
			}
			if r.NormalizeSourceKind() == storage.GatewayRouteSourceProvider && r.GatewayProviderID == 0 {
				return nil, errors.New("route missing gateway_provider_id")
			}
			targets = append(targets, r)
			break
		}
		cp := r
		if !IsRouteSchedulable(&cp, now) {
			continue
		}
		targets = append(targets, r)
	}
	if len(targets) == 0 {
		if in.RouteID != nil {
			return nil, errors.New("route not found in group")
		}
		return nil, errors.New("no schedulable routes")
	}

	// 批量探测：并发打各路由（单路由仍最多 30s），结果按 targets 顺序返回。
	// 限制并发避免瞬时打爆上游或本机连接池。
	results := make([]ModelTestResult, len(targets))
	if len(targets) == 1 {
		results[0] = a.probeRouteModel(ctx, group, targets[0], model, groupMapping)
		return results, nil
	}
	sem := make(chan struct{}, a.gatewayRuntime().RouteBatchConcurrency)
	var wg sync.WaitGroup
	for i := range targets {
		i, route := i, targets[i]
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i] = ModelTestResult{
					RouteID:         route.ID,
					SourceKind:      route.NormalizeSourceKind(),
					ChannelID:       route.SourceChannelID,
					SourceGroupID:   route.SourceGroupID,
					SourceGroupName: strings.TrimSpace(route.SourceGroupName),
					RequestedModel:  model,
					Error:           ctx.Err().Error(),
				}
				return
			}
			results[i] = a.probeRouteModel(ctx, group, route, model, groupMapping)
		}()
	}
	wg.Wait()
	return results, nil
}

func (a *AdminService) probeRouteModel(
	parent context.Context,
	group *storage.GatewayGroup,
	route storage.GatewayRoute,
	requestedModel string,
	groupMapping map[string]string,
) (res ModelTestResult) {
	startedAt := time.Now()
	routeMapping := ParseModelMapping(route.ModelMappingJSON)
	upstreamModel, mappingChain := ResolveModel(requestedModel, routeMapping, groupMapping)
	if upstreamModel == "" {
		upstreamModel = requestedModel
	}
	kind := route.NormalizeSourceKind()
	res = ModelTestResult{
		RouteID:           route.ID,
		SourceKind:        kind,
		ChannelID:         route.SourceChannelID,
		GatewayProviderID: route.GatewayProviderID,
		SourceGroupID:     route.SourceGroupID,
		SourceGroupName:   strings.TrimSpace(route.SourceGroupName),
		RequestedModel:    requestedModel,
		UpstreamModel:     upstreamModel,
		ModelMappingChain: mappingChain,
		RequestID:         a.Service.newRequestID(),
	}

	var (
		target          *upstreamTarget
		errInfo         usageErrorInfo
		respHeaders     http.Header
		respBody        []byte
		firstTokenMS    *int64
		upstreamKind    protocol.Kind
		protocolChanged bool
		upstreamPath    string
	)
	defer func() {
		if res.LatencyMS <= 0 {
			res.LatencyMS = time.Since(startedAt).Milliseconds()
		}
		a.recordModelTestUsage(
			group, &route, target, res, errInfo, firstTokenMS, startedAt,
			protocol.KindOpenAIChat, upstreamKind, protocolChanged, upstreamPath,
		)
	}()

	var err error
	target, err = a.resolveUpstreamTarget(&route)
	if err != nil {
		res.Error = err.Error()
		res.Label = fmt.Sprintf("route#%d", route.ID)
		errInfo = usageErrorInfo{
			Type:    "config",
			Summary: err.Error(),
			Detail:  fmt.Sprintf("model test configuration error\nroute_id: %d\nerror: %s\n", route.ID, err.Error()),
		}
		return res
	}
	// 模型测试：组+路由 UA；无客户端，空则用默认 UA（与拉模型一致）
	a.runtime().applyRouteUserAgentForAdmin(target, group, &route)
	if target.Provider != nil {
		res.ChannelName = target.Provider.Name
		res.Label = target.Provider.Name
	} else if target.Channel != nil {
		res.ChannelName = target.Channel.Name
		res.Label = a.formatChannelGroupLabel(target.Channel.Name, route.SourceGroupName, route.SourceChannelID)
	}

	// 默认按 OpenAI Chat 入站协议探测
	inbound := protocol.KindOpenAIChat
	routeProto := a.normalizeUpstreamProtocol(route.UpstreamProtocol)
	if kind == storage.GatewayRouteSourceProvider && target.Provider != nil &&
		routeProto == storage.GatewayUpstreamProtocolAuto {
		if p := a.normalizeProviderProtocol(target.Provider.UpstreamProtocol); p != storage.GatewayUpstreamProtocolAuto {
			routeProto = p
		}
	}
	upstreamKind = protocol.ResolveUpstream(routeProto, inbound, upstreamModel)
	// 探测 body 统一用 chat 形态，再按上游协议转换
	chatBody := []byte(fmt.Sprintf(
		`{"model":%q,"max_tokens":1,"messages":[{"role":"user","content":"ping"}],"stream":false}`,
		upstreamModel,
	))
	body, path, converted, convErr := a.prepareUpstreamRequest(chatBody, inbound, upstreamKind, upstreamModel, false, "/v1/chat/completions")
	if convErr != nil {
		res.Error = "protocol convert: " + convErr.Error()
		errInfo = usageErrorInfo{
			Type:    "internal",
			Summary: res.Error,
			Detail:  fmt.Sprintf("model test protocol conversion error\nroute_id: %d\nerror: %s\n", route.ID, convErr.Error()),
		}
		return res
	}
	protocolChanged = converted
	upstreamPath = path
	res.UpstreamPath = upstreamPath
	res.UpstreamURL = strings.TrimRight(target.BaseURL, "/") + upstreamPath

	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	start := time.Now()
	// 探测不走 gin 客户端上下文写回，使用空 Header（UA 由 target.UserAgentOverride 注入）
	status, respHeaders, respBody, firstTokenMS, fwdErr := a.forwardOnce(
		ctx, &gin.Context{}, target, path, http.MethodPost, http.Header{}, body, false, upstreamKind, 0,
	)
	res.LatencyMS = time.Since(start).Milliseconds()
	res.StatusCode = status
	if fwdErr != nil {
		errInfo = a.Service.buildUpstreamErrorInfo(fwdErr, status, respHeaders, respBody, res.UpstreamURL, http.MethodPost)
		res.Error = errInfo.Summary
		return res
	}
	// 2xx 视为可用；部分上游对 max_tokens=1 仍可能 400（参数限制），但 401/403/404/5xx 明确不可用
	if status >= 200 && status < 300 {
		res.OK = true
		return res
	}
	// 业务层错误：尽量截取上游 message；完整详情由使用记录保存。
	errInfo = a.Service.buildUpstreamErrorInfo(nil, status, respHeaders, respBody, res.UpstreamURL, http.MethodPost)
	msg := a.truncateProbeError(respBody, 240)
	if msg == "" {
		msg = fmt.Sprintf("upstream status %d", status)
	}
	// 少数上游对探测 payload 不兼容但模型实际存在：4xx 且非鉴权/找不到模型时标注
	res.Error = msg
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		res.OK = false
		return res
	}
	if status == http.StatusNotFound {
		res.OK = false
		return res
	}
	if status >= 500 {
		res.OK = false
		return res
	}
	// 其它 4xx：仍记失败，但错误信息保留供排查
	res.OK = false
	return res
}

// recordModelTestUsage 把管理端模型探测写入同一份使用记录，便于和真实网关请求
// 按 Request ID 对照排障。管理员探测没有下游 Key，因此 GatewayKeyID 固定为 0，
// 且所有 token / cost 都保持 0，不会扣除任何额度。
func (a *AdminService) recordModelTestUsage(
	group *storage.GatewayGroup,
	route *storage.GatewayRoute,
	target *upstreamTarget,
	result ModelTestResult,
	errInfo usageErrorInfo,
	firstTokenMS *int64,
	startedAt time.Time,
	inboundKind protocol.Kind,
	upstreamKind protocol.Kind,
	protocolChanged bool,
	upstreamPath string,
) {
	if a == nil || a.Service == nil || a.Usage == nil || group == nil || route == nil {
		return
	}
	channelID := route.SourceChannelID
	providerID := route.GatewayProviderID
	providerName := ""
	if target != nil {
		if target.Channel != nil {
			channelID = target.Channel.ID
		}
		if target.Provider != nil {
			providerID = target.Provider.ID
			providerName = target.Provider.Name
		}
	}
	requestID := strings.TrimSpace(result.RequestID)
	if requestID == "" {
		requestID = a.Service.newRequestID()
	}
	upstreamURL := strings.TrimSpace(result.UpstreamURL)
	if upstreamURL == "" && target != nil && strings.TrimSpace(upstreamPath) != "" {
		upstreamURL = strings.TrimRight(target.BaseURL, "/") + upstreamPath
	}
	errorSummary := strings.TrimSpace(errInfo.Summary)
	if errorSummary == "" && !result.OK {
		errorSummary = strings.TrimSpace(result.Error)
	}
	errorDetail := errInfo.Detail
	if errorDetail == "" && !result.OK {
		errorDetail = fmt.Sprintf(
			"model test error\nmethod: %s\nurl: %s\nstatus: %d\n",
			http.MethodPost, upstreamURL, result.StatusCode,
		)
	}
	durationMS := result.LatencyMS
	if durationMS < 0 {
		durationMS = 0
	}
	createdAt := startedAt
	if createdAt.IsZero() {
		createdAt = time.Now()
	}
	item := &storage.GatewayUsageLog{
		GatewayGroupID:        group.ID,
		GatewayKeyID:          0,
		RouteID:               route.ID,
		ChannelID:             channelID,
		GatewayProviderID:     providerID,
		ProviderName:          providerName,
		SourceAPIKeyID:        route.SourceAPIKeyID,
		SourceAPIKeyName:      strings.TrimSpace(route.SourceAPIKeyName),
		SourceGroupID:         route.SourceGroupID,
		SourceGroupName:       strings.TrimSpace(route.SourceGroupName),
		RequestID:             requestID,
		Attempt:               1,
		AttemptKind:           "test",
		RequestedModel:        result.RequestedModel,
		UpstreamModel:         result.UpstreamModel,
		ModelMappingChain:     result.ModelMappingChain,
		InboundEndpoint:       "/v1/chat/completions",
		UpstreamEndpoint:      upstreamPath,
		InboundProtocol:       string(inboundKind),
		UpstreamProtocol:      string(upstreamKind),
		ProtocolConverted:     protocolChanged,
		RequestType:           storage.GatewayRequestTypeModelTest,
		BillingMode:           storage.GatewayBillingModeToken,
		RateMultiplier:        1,
		BillingRateMultiplier: 1,
		AccountRateMultiplier: 1,
		Stream:                false,
		StatusCode:            result.StatusCode,
		Success:               result.OK,
		ErrorMessage:          a.Service.truncateRunes(errorSummary, 500),
		ErrorType:             errInfo.Type,
		ErrorDetail:           errorDetail,
		UpstreamURL:           upstreamURL,
		UpstreamErrorBody:     errInfo.UpstreamBody,
		UpstreamErrorHeaders:  errInfo.UpstreamHeaders,
		DurationMS:            durationMS,
		FirstTokenMS:          firstTokenMS,
		CreatedAt:             createdAt,
	}
	if err := a.Usage.Create(item); err != nil && a.Log != nil {
		a.Log.Warn("write model test usage log failed", "request_id", requestID, "route_id", route.ID, "err", err)
	}
}

func (a *AdminService) invalidateModelsCache(groupID uint) {
	a.modelsCacheMu.Lock()
	delete(a.modelsCache, groupID)
	a.modelsCacheMu.Unlock()
}

// ---------- forward ----------
