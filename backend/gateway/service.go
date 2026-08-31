// Package gateway 实现 OpenAI / Anthropic / Responses 兼容的请求转发网关。
//
// 分层：
//   - Service：组装根，持有仓储与配置，对外 API 通过薄委托保持兼容；
//   - AdminService：管理面（分组 / 密钥 / 路由 / 直连渠道 / 模型同步）；
//   - Runtime：数据面（鉴权 / 转发 / 流式 / 公开端点 / 用量落库）。
//
// 协议互转见子包 protocol；运行时默认值见 config.DefaultGateway*，可由设置页 gateway 段覆盖。
package gateway

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/bejix/upstream-ops/backend/config"
	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/storage"
)

// 使用记录 attempt_kind
const (
	attemptKindPrimary  = "primary"
	attemptKindRetry    = "retry"
	attemptKindFailover = "failover"
)

// ChannelAPI 上游密钥管理能力（由 channel.Service 实现）。
type ChannelAPI interface {
	ListAPIKeys(ctx context.Context, channelID uint, query connector.APIKeyQuery) (*connector.APIKeyPage, error)
	ListAPIKeyGroups(ctx context.Context, channelID uint) ([]connector.APIKeyGroup, error)
	CreateAPIKey(ctx context.Context, channelID uint, req connector.APIKeyCreateRequest) (*connector.APIKey, error)
	UpdateAPIKey(ctx context.Context, channelID uint, keyID int64, req connector.APIKeyUpdateRequest) (*connector.APIKey, error)
	RevealAPIKey(ctx context.Context, channelID uint, keyID int64) (string, error)
}

// Service 网关领域服务组装根。
// 管理面操作见 Admin；数据面转发见 Runtime；公开方法多为委托以保持调用方兼容。
type Service struct {
	Groups     *storage.GatewayGroups
	Keys       *storage.GatewayKeys
	Routes     *storage.GatewayRoutes
	Providers  *storage.GatewayProviders
	Usage      *storage.GatewayUsageLogs
	Prices     *storage.ModelPriceOverrides
	Channels   *storage.Channels
	ChannelAPI ChannelAPI
	Cipher     *crypto.Cipher
	Pricing    *PricingCatalog
	Log        *slog.Logger

	// Admin 管理面；嵌入 *Service 共享依赖。
	Admin *AdminService
	// Runtime 数据面；嵌入 *Service 共享依赖。
	Runtime *Runtime

	mu          sync.RWMutex
	proxyConfig config.ProxyConfig
	upstream    config.UpstreamConfig
	gatewayCfg  config.GatewayConfig
	// clientDownloadDir 是服务器本地安装包目录，只能通过启动组装设置。
	clientDownloadDir string

	modelsCacheMu sync.Mutex
	modelsCache   map[uint]modelsCacheEntry // keyed by group id

	// 公开门户是一个独立、只读的边界：短期会话、状态缓存与轻量限流都只在
	// 进程内保存，重启即撤销会话，不把 API Key 明文或门户令牌写入数据库。
	publicPortalMu       sync.Mutex
	publicPortalSessions map[string]publicPortalSession
	publicPortalRates    map[string]publicPortalRateWindow
	publicStatusCache    publicStatusCacheEntry

	// 源分组列表缓存（ListAPIKeyGroups 远程调用昂贵；列表接口不再实时拉，运行时/保存仍可复用缓存）
	channelGroupsCacheMu sync.Mutex
	channelGroupsCache   map[uint]channelGroupsCacheEntry // keyed by channel id

	// keyConcurrencyInFlight is intentionally process-local. A slot is held
	// until forwarding finishes (for streams, including an upstream drain after
	// a client disconnect), so one API key cannot bypass its limit with SSE.
	keyConcurrencyMu       sync.Mutex
	keyConcurrencyInFlight map[uint]int // keyed by gateway key id
}

type modelsCacheEntry struct {
	at   time.Time
	body []byte
}

type channelGroupsCacheEntry struct {
	at     time.Time
	groups []connector.APIKeyGroup
}

// NewService 构造网关服务并初始化 Admin / Runtime。
func NewService(
	groups *storage.GatewayGroups,
	keys *storage.GatewayKeys,
	routes *storage.GatewayRoutes,
	usage *storage.GatewayUsageLogs,
	prices *storage.ModelPriceOverrides,
	channels *storage.Channels,
	channelAPI ChannelAPI,
	cipher *crypto.Cipher,
	log *slog.Logger,
) *Service {
	s := &Service{
		Groups:                 groups,
		Keys:                   keys,
		Routes:                 routes,
		Usage:                  usage,
		Prices:                 prices,
		Channels:               channels,
		ChannelAPI:             channelAPI,
		Cipher:                 cipher,
		Pricing:                NewPricingCatalog(prices),
		Log:                    log,
		gatewayCfg:             config.GatewayConfig{}.WithDefaults(),
		modelsCache:            map[uint]modelsCacheEntry{},
		publicPortalSessions:   map[string]publicPortalSession{},
		publicPortalRates:      map[string]publicPortalRateWindow{},
		channelGroupsCache:     map[uint]channelGroupsCacheEntry{},
		keyConcurrencyInFlight: map[uint]int{},
	}
	s.Admin = &AdminService{Service: s}
	s.Runtime = &Runtime{Service: s}
	return s
}

// SetProviders 注入直连渠道仓储（main 组装时调用，保持 NewService 签名兼容）。
func (s *Service) SetProviders(p *storage.GatewayProviders) {
	s.Providers = p
}

// ListDefaultPrices 返回内置模型价目（管理端只读）。
func (s *Service) ListDefaultPrices(query string) []DefaultPriceItem {
	if s.Pricing == nil {
		return nil
	}
	return s.Pricing.ListDefaults(query)
}

func (s *Service) UpdateProxyConfig(cfg config.ProxyConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.proxyConfig = cfg
}

func (s *Service) UpdateUpstreamConfig(cfg config.UpstreamConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.upstream = cfg.WithDefaults()
}

func (s *Service) UpdateGatewayConfig(cfg config.GatewayConfig) {
	s.mu.Lock()
	s.gatewayCfg = cfg.WithDefaults()
	s.mu.Unlock()
	// 配置中的公开模型白名单或积分比例一旦变化，不能继续返回上一份状态快照。
	s.runtime().invalidatePublicStatusCache()
}
