package api

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/gin-gonic/gin"
)

const (
	upstreamMonitorWorkers  = 4
	upstreamMonitorTimeout  = 45 * time.Second
	upstreamMonitorCacheTTL = time.Minute
)

type upstreamMonitorReader interface {
	GetUpstreamMonitors(ctx context.Context, channelID uint) (*connector.UpstreamMonitorInfo, error)
}

type upstreamMonitorSource struct {
	ChannelID   uint                        `json:"channel_id"`
	ChannelName string                      `json:"channel_name"`
	ChannelType storage.ChannelType         `json:"channel_type"`
	SiteURL     string                      `json:"site_url"`
	Supported   bool                        `json:"supported"`
	Refreshing  bool                        `json:"refreshing"`
	Items       []connector.UpstreamMonitor `json:"items"`
	Error       string                      `json:"error,omitempty"`
	FetchedAt   *time.Time                  `json:"fetched_at,omitempty"`
}

type upstreamMonitorResponseItem struct {
	connector.UpstreamMonitor
	RateLinkState string                `json:"rate_link_state"`
	RateMatch     *storage.RateSnapshot `json:"rate_match,omitempty"`
}

type upstreamMonitorResponseSource struct {
	ChannelID   uint                          `json:"channel_id"`
	ChannelName string                        `json:"channel_name"`
	ChannelType storage.ChannelType           `json:"channel_type"`
	SiteURL     string                        `json:"site_url"`
	Supported   bool                          `json:"supported"`
	Refreshing  bool                          `json:"refreshing"`
	Items       []upstreamMonitorResponseItem `json:"items"`
	Error       string                        `json:"error,omitempty"`
	FetchedAt   *time.Time                    `json:"fetched_at,omitempty"`
}

type upstreamMonitorRateCandidate struct {
	storage.RateSnapshot
	Confidence string  `json:"confidence"`
	Score      float64 `json:"score"`
}

// upstreamMonitorAggregator 把慢上游读取从管理端 HTTP 请求中解耦：请求只读内存
// 快照并触发后台刷新，绝不等待最慢渠道。相同渠道同时最多有一个刷新任务。
type upstreamMonitorAggregator struct {
	reader  upstreamMonitorReader
	timeout time.Duration
	ttl     time.Duration
	now     func() time.Time
	sem     chan struct{}

	mu      sync.Mutex
	entries map[uint]upstreamMonitorSource
}

func newUpstreamMonitorAggregator(reader upstreamMonitorReader) *upstreamMonitorAggregator {
	return &upstreamMonitorAggregator{
		reader:  reader,
		timeout: upstreamMonitorTimeout,
		ttl:     upstreamMonitorCacheTTL,
		now:     time.Now,
		sem:     make(chan struct{}, upstreamMonitorWorkers),
		entries: make(map[uint]upstreamMonitorSource),
	}
}

// snapshot 立即返回当前快照。缺失或过期的 Sub2API 来源在后台刷新，调用方通过
// Refreshing 得知仍有结果在路上；旧快照刷新期间继续可见，不回退到骨架屏。
func (a *upstreamMonitorAggregator) snapshot(channels []storage.Channel) ([]upstreamMonitorSource, bool) {
	now := a.now()
	sources := make([]upstreamMonitorSource, len(channels))
	launch := make([]uint, 0, len(channels))

	a.mu.Lock()
	for i := range channels {
		ch := channels[i]
		base := upstreamMonitorSource{
			ChannelID:   ch.ID,
			ChannelName: ch.Name,
			ChannelType: ch.Type,
			SiteURL:     ch.SiteURL,
			Items:       []connector.UpstreamMonitor{},
		}
		if ch.Type != storage.ChannelTypeSub2API {
			sources[i] = base
			continue
		}

		base.Supported = true
		entry, exists := a.entries[ch.ID]
		if exists {
			// 渠道名称或地址修改后，保留数据但立即更新展示元信息。
			entry.ChannelName = base.ChannelName
			entry.ChannelType = base.ChannelType
			entry.SiteURL = base.SiteURL
			entry.Supported = true
			if entry.Items == nil {
				entry.Items = []connector.UpstreamMonitor{}
			}
		} else {
			entry = base
		}
		stale := entry.FetchedAt == nil || now.Sub(*entry.FetchedAt) >= a.ttl
		if stale && !entry.Refreshing {
			entry.Refreshing = true
			launch = append(launch, ch.ID)
		}
		a.entries[ch.ID] = entry
		sources[i] = entry
	}
	a.mu.Unlock()

	for _, channelID := range launch {
		go a.refresh(channelID)
	}
	refreshing := false
	for i := range sources {
		refreshing = refreshing || sources[i].Refreshing
	}
	return sources, refreshing
}

func (a *upstreamMonitorAggregator) refresh(channelID uint) {
	a.sem <- struct{}{}
	defer func() { <-a.sem }()

	ctx, cancel := context.WithTimeout(context.Background(), a.timeout)
	defer cancel()
	info, err := a.reader.GetUpstreamMonitors(ctx, channelID)
	now := a.now()

	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.entries[channelID]
	if !ok {
		return
	}
	entry.Refreshing = false
	entry.FetchedAt = &now
	if err != nil {
		entry.Error = err.Error()
		a.entries[channelID] = entry
		return
	}
	entry.Error = ""
	entry.Items = []connector.UpstreamMonitor{}
	if info != nil && info.Items != nil {
		entry.Items = info.Items
	}
	a.entries[channelID] = entry
}

func (a *upstreamMonitorAggregator) item(channelID uint, itemID int64) (connector.UpstreamMonitor, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.entries[channelID]
	if !ok {
		return connector.UpstreamMonitor{}, false
	}
	for _, item := range entry.Items {
		if item.ID == itemID {
			return item, true
		}
	}
	return connector.UpstreamMonitor{}, false
}

func enrichUpstreamMonitorSources(
	sources []upstreamMonitorSource,
	rates *storage.Rates,
	links *storage.UpstreamMonitorRateLinks,
) ([]upstreamMonitorResponseSource, error) {
	channelIDs := make([]uint, 0, len(sources))
	for _, source := range sources {
		channelIDs = append(channelIDs, source.ChannelID)
	}
	rateList, err := rates.ListByChannels(channelIDs)
	if err != nil {
		return nil, err
	}
	linkList, err := links.ListByChannels(channelIDs)
	if err != nil {
		return nil, err
	}
	ratesByID := make(map[uint]storage.RateSnapshot, len(rateList))
	for _, rate := range rateList {
		ratesByID[rate.ID] = rate
	}
	linksByItem := make(map[string]storage.UpstreamMonitorRateLink, len(linkList))
	for _, link := range linkList {
		linksByItem[fmt.Sprintf("%d:%d", link.ChannelID, link.MonitorItemID)] = link
	}

	out := make([]upstreamMonitorResponseSource, 0, len(sources))
	for _, source := range sources {
		entry := upstreamMonitorResponseSource{
			ChannelID: source.ChannelID, ChannelName: source.ChannelName, ChannelType: source.ChannelType,
			SiteURL: source.SiteURL, Supported: source.Supported, Refreshing: source.Refreshing,
			Error: source.Error, FetchedAt: source.FetchedAt,
			Items: make([]upstreamMonitorResponseItem, 0, len(source.Items)),
		}
		for _, item := range source.Items {
			responseItem := upstreamMonitorResponseItem{UpstreamMonitor: item, RateLinkState: "unmatched"}
			if link, ok := linksByItem[fmt.Sprintf("%d:%d", source.ChannelID, item.ID)]; ok {
				if rate, exists := ratesByID[link.RateSnapshotID]; exists && rate.ChannelID == source.ChannelID {
					copy := rate
					responseItem.RateMatch = &copy
					responseItem.RateLinkState = "confirmed"
				} else {
					responseItem.RateLinkState = "invalid"
				}
			}
			entry.Items = append(entry.Items, responseItem)
		}
		out = append(out, entry)
	}
	return out, nil
}

func normalizedMonitorName(value string) string {
	value = strings.ToLower(value)
	for _, ignored := range []string{"openai", "anthropic", "渠道", "分组", "线路", "倍率", "稳定"} {
		value = strings.ReplaceAll(value, ignored, "")
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return -1
	}, value)
}

func nameSimilarity(left, right string) float64 {
	left, right = normalizedMonitorName(left), normalizedMonitorName(right)
	if left == "" || right == "" {
		return 0
	}
	if left == right {
		return 1
	}
	if strings.Contains(left, right) || strings.Contains(right, left) {
		shorter := len([]rune(left))
		if n := len([]rune(right)); n < shorter {
			shorter = n
		}
		if shorter >= 4 {
			return .82
		}
	}
	bigrams := func(value string) map[string]struct{} {
		runes := []rune(value)
		out := map[string]struct{}{}
		for i := 0; i+1 < len(runes); i++ {
			out[string(runes[i:i+2])] = struct{}{}
		}
		return out
	}
	a, b := bigrams(left), bigrams(right)
	intersection := 0
	for token := range a {
		if _, ok := b[token]; ok {
			intersection++
		}
	}
	union := len(a) + len(b) - intersection
	if union == 0 {
		return 0
	}
	bigramScore := float64(intersection) / float64(union)
	// 中文分组名称经常只是词序不同（如“超稳定企业”与“企业级超稳定”）。
	// 字符集合分数只用于候选排序且乘以 0.9 降权，不会自动建立关联。
	runeSet := func(value string) map[rune]struct{} {
		out := map[rune]struct{}{}
		for _, r := range value {
			out[r] = struct{}{}
		}
		return out
	}
	ra, rb := runeSet(left), runeSet(right)
	runeIntersection := 0
	for token := range ra {
		if _, ok := rb[token]; ok {
			runeIntersection++
		}
	}
	runeUnion := len(ra) + len(rb) - runeIntersection
	runeScore := 0.0
	if runeUnion > 0 {
		runeScore = float64(runeIntersection) / float64(runeUnion) * .9
	}
	if runeScore > bigramScore {
		return runeScore
	}
	return bigramScore
}

func monitorProviderCompatible(provider string, platforms []string) bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" || len(platforms) == 0 {
		return true
	}
	for _, platform := range platforms {
		if strings.EqualFold(strings.TrimSpace(platform), provider) {
			return true
		}
	}
	return false
}

func confidenceForScore(score float64) string {
	if score >= .72 {
		return "high"
	}
	if score >= .42 {
		return "medium"
	}
	return "low"
}

func registerUpstreamMonitors(g *gin.RouterGroup, d *Deps) {
	reader, ok := d.ChannelSvc.(upstreamMonitorReader)
	var aggregator *upstreamMonitorAggregator
	if ok {
		aggregator = newUpstreamMonitorAggregator(reader)
	}
	var links *storage.UpstreamMonitorRateLinks
	if d.DB != nil {
		links = storage.NewUpstreamMonitorRateLinks(d.DB)
	}

	g.GET("/upstream-monitors", func(c *gin.Context) {
		if aggregator == nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "渠道服务未启用上游监控读取能力"})
			return
		}
		channels, err := d.Channels.List()
		if err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		sources, refreshing := aggregator.snapshot(channels)
		responseSources := any(sources)
		if d.Rates != nil && links != nil {
			enriched, err := enrichUpstreamMonitorSources(sources, d.Rates, links)
			if err != nil {
				fail(c, http.StatusInternalServerError, err)
				return
			}
			responseSources = enriched
		}
		c.JSON(http.StatusOK, gin.H{"data": gin.H{
			"sources":    responseSources,
			"refreshing": refreshing,
			"fetched_at": time.Now(),
		}})
	})

	g.GET("/upstream-monitors/:channel_id/items/:item_id/rate-candidates", func(c *gin.Context) {
		if aggregator == nil || d.Rates == nil {
			fail(c, http.StatusServiceUnavailable, fmt.Errorf("上游监控倍率关联未启用"))
			return
		}
		channelID, err := uintParam(c, "channel_id")
		if err != nil || channelID == 0 {
			fail(c, http.StatusBadRequest, fmt.Errorf("无效渠道 ID"))
			return
		}
		itemID, err := int64Param(c, "item_id")
		if err != nil || itemID <= 0 {
			fail(c, http.StatusBadRequest, fmt.Errorf("无效监控项目 ID"))
			return
		}
		item, exists := aggregator.item(channelID, itemID)
		if !exists {
			fail(c, http.StatusNotFound, fmt.Errorf("监控项目不存在或快照尚未完成"))
			return
		}
		rateList, err := d.Rates.ListByChannel(channelID)
		if err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		candidates := make([]upstreamMonitorRateCandidate, 0, len(rateList))
		for _, rate := range rateList {
			if !monitorProviderCompatible(item.Provider, rate.Platforms) {
				continue
			}
			score := nameSimilarity(item.Name+" "+item.GroupName, rate.ModelName+" "+rate.Description)
			candidates = append(candidates, upstreamMonitorRateCandidate{
				RateSnapshot: rate, Score: score, Confidence: confidenceForScore(score),
			})
		}
		sort.SliceStable(candidates, func(i, j int) bool {
			if candidates[i].Score != candidates[j].Score {
				return candidates[i].Score > candidates[j].Score
			}
			if candidates[i].Ratio != candidates[j].Ratio {
				return candidates[i].Ratio < candidates[j].Ratio
			}
			return candidates[i].ModelName < candidates[j].ModelName
		})
		c.JSON(http.StatusOK, gin.H{"data": candidates})
	})

	g.PUT("/upstream-monitors/:channel_id/items/:item_id/rate-link", func(c *gin.Context) {
		if aggregator == nil || d.Rates == nil || links == nil {
			fail(c, http.StatusServiceUnavailable, fmt.Errorf("上游监控倍率关联未启用"))
			return
		}
		channelID, err := uintParam(c, "channel_id")
		if err != nil || channelID == 0 {
			fail(c, http.StatusBadRequest, fmt.Errorf("无效渠道 ID"))
			return
		}
		itemID, err := int64Param(c, "item_id")
		if err != nil || itemID <= 0 {
			fail(c, http.StatusBadRequest, fmt.Errorf("无效监控项目 ID"))
			return
		}
		item, exists := aggregator.item(channelID, itemID)
		if !exists {
			fail(c, http.StatusNotFound, fmt.Errorf("监控项目不存在或快照尚未完成"))
			return
		}
		var input struct {
			RateSnapshotID uint `json:"rate_snapshot_id" binding:"required"`
		}
		if err := c.ShouldBindJSON(&input); err != nil || input.RateSnapshotID == 0 {
			fail(c, http.StatusBadRequest, fmt.Errorf("rate_snapshot_id 必填"))
			return
		}
		rate, err := d.Rates.FindByID(input.RateSnapshotID)
		if err != nil {
			fail(c, http.StatusBadRequest, fmt.Errorf("倍率分组不存在"))
			return
		}
		if rate.ChannelID != channelID {
			fail(c, http.StatusBadRequest, fmt.Errorf("不能关联其他渠道的倍率分组"))
			return
		}
		if !monitorProviderCompatible(item.Provider, rate.Platforms) {
			fail(c, http.StatusBadRequest, fmt.Errorf("监控平台与倍率分组平台不一致"))
			return
		}
		if _, err := links.Upsert(channelID, itemID, rate.ID); err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": rate})
	})

	g.DELETE("/upstream-monitors/:channel_id/items/:item_id/rate-link", func(c *gin.Context) {
		if links == nil {
			fail(c, http.StatusServiceUnavailable, fmt.Errorf("上游监控倍率关联未启用"))
			return
		}
		channelID, err := uintParam(c, "channel_id")
		if err != nil || channelID == 0 {
			fail(c, http.StatusBadRequest, fmt.Errorf("无效渠道 ID"))
			return
		}
		itemID, err := int64Param(c, "item_id")
		if err != nil || itemID <= 0 {
			fail(c, http.StatusBadRequest, fmt.Errorf("无效监控项目 ID"))
			return
		}
		if err := links.Delete(channelID, itemID); err != nil {
			fail(c, http.StatusInternalServerError, err)
			return
		}
		c.JSON(http.StatusOK, gin.H{"data": gin.H{"deleted": true}})
	})
}
