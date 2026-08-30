// 数据面：公开 HTTP 端点（models / count_tokens / gemini 等）。
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/bejix/upstream-ops/backend/gateway/protocol"
	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

// HandleModels 返回 OpenAI 风格模型列表。
func (rt *Runtime) HandleModels(c *gin.Context) {
	_ = rt.ensureGatewayRequestID(c)
	auth, err := rt.Authenticate(c)
	if err != nil {
		rt.writeAuthError(c, protocolOpenAI, err.Error())
		return
	}
	key, group := auth.Key, auth.Group
	_ = rt.Keys.TouchLastUsed(key.ID, time.Now())

	rt.modelsCacheMu.Lock()
	if ent, ok := rt.modelsCache[group.ID]; ok && time.Since(ent.at) < rt.gatewayRuntime().ModelsCacheTTL() {
		body := ent.body
		rt.modelsCacheMu.Unlock()
		c.Data(http.StatusOK, "application/json", body)
		return
	}
	rt.modelsCacheMu.Unlock()

	type modelObj struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	seen := map[string]struct{}{}
	data := make([]modelObj, 0)
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		data = append(data, modelObj{
			ID:      id,
			Object:  "model",
			Created: time.Now().Unix(),
			OwnedBy: "upstream-ops",
		})
	}

	mode := group.ModelsMode
	if mode == "" {
		mode = storage.GatewayModelsModeAuto
	}
	stored := rt.ParseModelsJSON(group.ModelsJSON)

	if mode == storage.GatewayModelsModeManual {
		for _, it := range stored {
			add(it.ID)
		}
	} else {
		// auto / hybrid: live aggregate
		routes, err := rt.Routes.ListByGroupID(group.ID)
		if err != nil {
			rt.writeGatewayError(c, protocolOpenAI, http.StatusInternalServerError, "api_error", err.Error())
			return
		}
		groupsByChannel := rt.loadGroupsByChannel(c.Request.Context(), routes)
		candidates := SortRoutes(routes, groupsByChannel, group.RateSortDirection, time.Now(), nil)
		groupMapping := ParseModelMapping(group.ModelMappingJSON)

		for _, cand := range candidates {
			route := cand.Route
			// 与 pullRouteModels / 转发一致：监控渠道与直连 provider 都走 resolveUpstreamTarget。
			// 旧逻辑只 FindByID(SourceChannelID)，直连路由 channel_id=0 会被整段跳过 → /v1/models 空列表。
			target, err := rt.resolveUpstreamTarget(&route)
			if err != nil {
				continue
			}
			ch := target.Channel
			if ch == nil {
				label := ""
				if target.Provider != nil {
					label = target.Provider.Name
				}
				ch = &storage.Channel{
					Name:    label,
					SiteURL: target.BaseURL,
				}
			}
			// 拉模型：组+路由 UA，空则默认 UA（与模型测试一致；转发仍透传客户端）
			models, err := rt.fetchUpstreamModels(c.Request.Context(), ch, target.APIKey, rt.resolveAdminUserAgent(group, &route))
			if err != nil {
				continue
			}
			routeMapping := ParseModelMapping(route.ModelMappingJSON)
			for _, m := range models {
				// 映射按转发顺序叠加（路由 → 组）；逐层反向扫描显式
				// alias，避免只反解一层时丢失客户端模型名。
				for _, id := range ReverseModelIDs(m, routeMapping, groupMapping) {
					// 白名单针对实际发送给该渠道的模型，而不是客户端
					// 别名；否则映射后会把不支持的模型误发布出去。
					if !RouteAllowsResolvedModel(&route, id, m) {
						continue
					}
					add(id)
				}
			}
		}
		if mode == storage.GatewayModelsModeHybrid {
			for _, it := range stored {
				if it.Source == "custom" {
					add(it.ID)
				}
			}
		}
	}

	payload, _ := json.Marshal(gin.H{"object": "list", "data": data})
	rt.modelsCacheMu.Lock()
	rt.modelsCache[group.ID] = modelsCacheEntry{at: time.Now(), body: payload}
	rt.modelsCacheMu.Unlock()
	c.Data(http.StatusOK, "application/json", payload)
}

// fetchUpstreamModels 拉取上游 /v1/models。
// userAgent 为组+路由解析结果；空则回落默认 UA（无客户端可透传）。

func (rt *Runtime) fetchUpstreamModels(ctx context.Context, ch *storage.Channel, apiKey, userAgent string) ([]string, error) {
	client := rt.httpClientForChannel(ch)
	client.Timeout = 30 * time.Second
	url := channelAPIBaseURL(ch) + "/v1/models"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build GET %s: %w", url, err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", withDefaultUserAgent(userAgent, rt.defaultUpstreamUserAgent()))
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("GET %s: read body: %w", url, err)
	}
	if resp.StatusCode >= 400 {
		// 保留 URL + 状态码 + 上游 body 摘要，便于模型同步结果页排查（如 base_url 多写/少写 /v1）
		return nil, fmt.Errorf("GET %s: %w", url, connector.HTTPStatusError(resp.StatusCode, body))
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		snippet := rt.extractUpstreamErrorSnippet(body)
		if snippet == "" {
			snippet = rt.truncateRunes(string(body), 200)
		}
		if snippet == "" {
			return nil, fmt.Errorf("GET %s: HTTP %d invalid models JSON: %w", url, resp.StatusCode, err)
		}
		return nil, fmt.Errorf("GET %s: HTTP %d invalid models JSON (%v): %s", url, resp.StatusCode, err, snippet)
	}
	out := make([]string, 0, len(parsed.Data))
	for _, d := range parsed.Data {
		if strings.TrimSpace(d.ID) != "" {
			out = append(out, d.ID)
		}
	}
	return out, nil
}

// HandleCountTokens POST /v1/messages/count_tokens
// 对齐 sub2api：优先透传上游；失败则本地粗估。

func (rt *Runtime) HandleCountTokens(c *gin.Context) {
	_ = rt.ensureGatewayRequestID(c)
	auth, err := rt.Authenticate(c)
	if err != nil {
		rt.writeAuthError(c, protocolAnthropic, err.Error())
		return
	}
	releaseConcurrency, acquired := rt.acquireKeyConcurrency(auth.Key)
	if !acquired {
		rt.writeGatewayError(c, protocolAnthropic, http.StatusTooManyRequests, "rate_limit_error", "api key concurrency limit reached")
		return
	}
	defer releaseConcurrency()
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		rt.writeGatewayError(c, protocolAnthropic, http.StatusBadRequest, "invalid_request_error", "failed to read body")
		return
	}
	// 尝试转发到第一条可用路由的 /v1/messages/count_tokens
	routes, _ := rt.Routes.ListByGroupID(auth.Group.ID)
	groupsByChannel := rt.loadGroupsByChannel(c.Request.Context(), routes)
	cands := SortRoutes(routes, groupsByChannel, auth.Group.RateSortDirection, time.Now(), nil)
	for _, cand := range cands {
		route := cand.Route
		target, rerr := rt.resolveUpstreamTarget(&route)
		if rerr != nil {
			continue
		}
		rt.applyRouteUserAgent(target, auth.Group, &route)
		status, _, respBody, _, ferr := rt.forwardOnce(
			c.Request.Context(), c, target, "/v1/messages/count_tokens",
			http.MethodPost, c.Request.Header, body, false, protocol.KindAnthropic, 0,
		)
		if ferr == nil && status >= 200 && status < 300 && len(respBody) > 0 {
			c.Data(status, "application/json", respBody)
			return
		}
	}
	// 本地粗估（字符/4）
	inputTokens := rt.estimateTokenCount(body)
	c.JSON(http.StatusOK, gin.H{
		"input_tokens": inputTokens,
		"type":         "message_count_tokens_result",
	})
}

// HandleUsage GET /v1/usage — 当前 API Key 的安全用量摘要。
//
// 历史实现直接返回 GatewayUsageLogItem；该 DTO 含 upstream_url、路由、IP、UA 与
// 原始错误正文，不能作为持有者接口。这里统一使用门户的脱敏聚合，即使管理员未打开
// 匿名状态页也不重新暴露原始字段。
func (rt *Runtime) HandleUsage(c *gin.Context) {
	_ = rt.ensureGatewayRequestID(c)
	auth, err := rt.authenticatePortal(c)
	if err != nil {
		rt.writeAuthError(c, protocolOpenAI, err.Error())
		return
	}
	if rt.Usage == nil {
		c.JSON(http.StatusOK, gin.H{
			"object":   "usage",
			"balance":  makePortalBalance(auth.Key, rt.gatewayRuntime().PointsPerUSD),
			"summary":  storage.GatewayPortalUsageSummary{},
			"by_model": []storage.GatewayPortalUsageModel{},
			"recent":   []storage.GatewayPortalUsageRecord{},
		})
		return
	}
	to := time.Now()
	from := to.Add(-publicPortalUsageLookback)
	usage, err := rt.Usage.PortalUsage(auth.Key.ID, from, to, 50)
	if err != nil {
		rt.writeGatewayError(c, protocolOpenAI, http.StatusInternalServerError, "api_error", err.Error())
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"object":     "usage",
		"balance":    makePortalBalance(auth.Key, rt.gatewayRuntime().PointsPerUSD),
		"summary":    usage.Summary,
		"by_model":   usage.Models,
		"recent":     usage.Recent,
		"usage_from": from,
		"usage_to":   to,
	})
}

// HandleResponsesWebSocket GET /v1/responses — Codex/CLI 可能升级 WebSocket。
// 完整 WS 桥接工作量大；先返回明确错误（非 404），避免客户端误判「路由不存在」。

func (rt *Runtime) HandleResponsesWebSocket(c *gin.Context) {
	reqID := rt.ensureGatewayRequestID(c)
	if strings.EqualFold(c.GetHeader("Upgrade"), "websocket") {
		c.JSON(http.StatusNotImplemented, gin.H{
			"error": gin.H{
				"type":    "not_implemented_error",
				"message": "Responses WebSocket is not implemented yet; use POST /v1/responses (SSE/HTTP) instead",
			},
			jsonKeyUpstreamOpsRequestID: reqID,
		})
		return
	}
	// 非 WS：当作发现说明
	c.JSON(http.StatusOK, gin.H{
		"message":                   "Use POST /v1/responses for Responses API",
		"websocket":                 "not_implemented",
		jsonKeyUpstreamOpsRequestID: reqID,
	})
}

// HandleGeminiModels handles GET /v1beta/models and /v1beta/models/{model}.
// It intentionally serves the persisted group directory: calling models must
// not launch an upstream probe or expose a mapped upstream model name.
func (rt *Runtime) HandleGeminiModels(c *gin.Context) {
	reqID := rt.ensureGatewayRequestID(c)
	auth, err := rt.Authenticate(c)
	if err != nil {
		rt.writeGeminiError(c, http.StatusUnauthorized, 401, "UNAUTHENTICATED", err.Error(), reqID)
		return
	}
	list := rt.ParseModelsJSON(auth.Group.ModelsJSON)
	models := make([]gin.H, 0, len(list))
	for _, m := range list {
		models = append(models, rt.geminiModelDescriptor(m.ID))
	}

	requested := strings.TrimPrefix(strings.TrimSpace(c.Param("model")), "/")
	requested = strings.TrimPrefix(requested, "models/")
	if requested != "" {
		for _, model := range models {
			name, _ := model["name"].(string)
			if strings.TrimPrefix(name, "models/") == requested {
				c.JSON(http.StatusOK, model)
				return
			}
		}
		rt.writeGeminiError(c, http.StatusNotFound, 404, "NOT_FOUND", "model not found", reqID)
		return
	}
	c.JSON(http.StatusOK, gin.H{"models": models})
}

func (rt *Runtime) geminiModelDescriptor(model string) gin.H {
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	return gin.H{
		"name":                       "models/" + model,
		"displayName":                model,
		"supportedGenerationMethods": []string{"generateContent", "streamGenerateContent", "countTokens"},
	}
}

// HandleGeminiGenerate adapts the Gemini GenerateContent HTTP API to the
// gateway's canonical Chat path. The rest of the request stays in HandleForward
// so Gemini receives the same route selection, mapping, retry and billing
// semantics as every other public protocol.
func (rt *Runtime) HandleGeminiGenerate(c *gin.Context) {
	reqID := rt.ensureGatewayRequestID(c)
	modelName, action := splitGeminiModelAction(c.Param("modelAction"))
	if modelName == "" || action == "" {
		rt.writeGeminiError(c, http.StatusBadRequest, 400, "INVALID_ARGUMENT", "expected /models/{model}:generateContent", reqID)
		return
	}
	switch action {
	case "countTokens":
		rt.HandleGeminiCountTokens(c, modelName)
		return
	case "generateContent", "streamGenerateContent":
	default:
		rt.writeGeminiError(c, http.StatusNotImplemented, 501, "UNIMPLEMENTED", "Gemini action "+action+" is not implemented", reqID)
		return
	}

	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		rt.writeGeminiError(c, http.StatusBadRequest, 400, "INVALID_ARGUMENT", "failed to read body", reqID)
		return
	}
	stream := action == "streamGenerateContent"
	chatBody, err := protocol.GeminiToOpenAIChatRequest(body, modelName, stream)
	if err != nil {
		rt.writeGeminiError(c, http.StatusBadRequest, 400, "INVALID_ARGUMENT", err.Error(), reqID)
		return
	}
	// Gemini SDKs normally use X-Goog-Api-Key. Keep API keys out of query
	// strings, but accept that header as the safe header equivalent of X-API-Key.
	if c.GetHeader("Authorization") == "" && c.GetHeader("x-api-key") == "" && c.GetHeader("x-goog-api-key") != "" {
		c.Request.Header.Set("x-api-key", c.GetHeader("x-goog-api-key"))
	}
	c.Request.Body = io.NopCloser(bytes.NewReader(chatBody))
	c.Request.ContentLength = int64(len(chatBody))
	c.Request.Header.Set("Content-Type", "application/json")
	previousWriter := c.Writer
	c.Writer = newGeminiResponseWriter(previousWriter, stream, modelName)
	defer func() { c.Writer = previousWriter }()
	rt.HandleForward(c, "/v1/chat/completions", protocol.KindOpenAIChat)
}

// HandleGeminiCountTokens offers the native Gemini response shape. There is no
// common upstream count endpoint across Chat, Responses and Anthropic, so it
// uses the same local estimate fallback as the existing gateway count handler.
func (rt *Runtime) HandleGeminiCountTokens(c *gin.Context, model string) {
	reqID := rt.ensureGatewayRequestID(c)
	auth, err := rt.Authenticate(c)
	if err != nil {
		rt.writeGeminiError(c, http.StatusUnauthorized, 401, "UNAUTHENTICATED", err.Error(), reqID)
		return
	}
	releaseConcurrency, acquired := rt.acquireKeyConcurrency(auth.Key)
	if !acquired {
		rt.writeGeminiError(c, http.StatusTooManyRequests, 429, "RESOURCE_EXHAUSTED", "api key concurrency limit reached", reqID)
		return
	}
	defer releaseConcurrency()
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		rt.writeGeminiError(c, http.StatusBadRequest, 400, "INVALID_ARGUMENT", "failed to read body", reqID)
		return
	}
	if RequestHasVisualInput(body) && !rt.visionEnabledForModel(auth.Group, model) {
		rt.writeGeminiError(c, http.StatusBadRequest, 400, "INVALID_ARGUMENT", "visual input is not enabled for this model", reqID)
		return
	}
	chatBody, err := protocol.GeminiToOpenAIChatRequest(body, model, false)
	if err != nil {
		rt.writeGeminiError(c, http.StatusBadRequest, 400, "INVALID_ARGUMENT", err.Error(), reqID)
		return
	}
	c.JSON(http.StatusOK, gin.H{"totalTokens": rt.estimateTokenCount(chatBody)})
}

func splitGeminiModelAction(raw string) (model, action string) {
	raw = strings.TrimPrefix(strings.TrimSpace(raw), "/")
	model, action, _ = strings.Cut(raw, ":")
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	action = strings.TrimSpace(action)
	return model, action
}

func (rt *Runtime) writeGeminiError(c *gin.Context, httpStatus, code int, status, message, reqID string) {
	if reqID == "" {
		reqID = rt.ensureGatewayRequestID(c)
	}
	c.JSON(httpStatus, gin.H{
		"error": gin.H{
			"code":    code,
			"status":  status,
			"message": message,
		},
		jsonKeyUpstreamOpsRequestID: reqID,
	})
}

// JSON / Header 中的网关请求 ID 字段（与使用记录 request_id 一致，便于排查）
const (
	ctxKeyUpstreamOpsRequestID  = "upstream_ops_request_id"
	headerUpstreamOpsRequestID  = "X-Upstream-Ops-Request-Id"
	jsonKeyUpstreamOpsRequestID = "upstream_ops_request_id"
)

// clientRequestIDHeaders 客户端请求相关 ID 头：原样透传到上游，网关不改写、不采纳为 usage.request_id。
var clientRequestIDHeaders = []string{
	"X-Request-Id",
	"X-Client-Request-Id",
	"X-Openai-Request-Id",
	"X-Correlation-Id",
	"Request-Id",
}

// copyClientRequestIDHeaders 把入站请求相关 ID 原样写到上游请求；不碰 X-Upstream-Ops-Request-Id。
