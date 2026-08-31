// Package config 定义应用配置结构体与默认值（含 gateway 运行时参数）。
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bejix/upstream-ops/backend/storage"
	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

type Config struct {
	App           AppConfig           `mapstructure:"app" yaml:"app" json:"app"`
	Server        ServerConfig        `mapstructure:"server" yaml:"server" json:"server"`
	Database      DatabaseConfig      `mapstructure:"database" yaml:"database" json:"database"`
	Security      SecurityConfig      `mapstructure:"security" yaml:"security" json:"security"`
	Auth          AuthConfig          `mapstructure:"auth" yaml:"auth" json:"auth"`
	Scheduler     SchedulerConfig     `mapstructure:"scheduler" yaml:"scheduler" json:"scheduler"`
	Notifications NotificationsConfig `mapstructure:"notifications" yaml:"notifications" json:"notifications"`
	Proxy         ProxyConfig         `mapstructure:"proxy" yaml:"proxy" json:"proxy"`
	Upstream      UpstreamConfig      `mapstructure:"upstream" yaml:"upstream" json:"upstream"`
	Gateway       GatewayConfig       `mapstructure:"gateway" yaml:"gateway" json:"gateway"`
	Log           LogConfig           `mapstructure:"log" yaml:"log" json:"log"`
}

type AppConfig struct {
	Title              string `mapstructure:"title" yaml:"title" json:"title"`
	NotificationPrefix string `mapstructure:"notificationPrefix" yaml:"notificationPrefix" json:"notificationPrefix"`
}

type ServerConfig struct {
	Port           int      `mapstructure:"port" yaml:"port" json:"port"`
	Mode           string   `mapstructure:"mode" yaml:"mode" json:"mode"`
	TrustedProxies []string `mapstructure:"trustedProxies" yaml:"trustedProxies" json:"trustedProxies"`
	BaseURL        string   `mapstructure:"baseURL" yaml:"baseURL" json:"baseURL"`
}

type DatabaseConfig struct {
	Driver       string `mapstructure:"driver" yaml:"driver" json:"driver"`
	Path         string `mapstructure:"path" yaml:"path" json:"path"`
	Host         string `mapstructure:"host" yaml:"host" json:"host"`
	Port         int    `mapstructure:"port" yaml:"port" json:"port"`
	User         string `mapstructure:"user" yaml:"user" json:"user"`
	Password     string `mapstructure:"password" yaml:"password" json:"password"`
	Name         string `mapstructure:"name" yaml:"name" json:"name"`
	MaxOpenConns int    `mapstructure:"maxOpenConns" yaml:"maxOpenConns" json:"maxOpenConns"`
	MaxIdleConns int    `mapstructure:"maxIdleConns" yaml:"maxIdleConns" json:"maxIdleConns"`
}

func (d DatabaseConfig) ToStorageConfig() storage.DBConfig {
	return storage.DBConfig{
		Driver:       storage.DBDriver(d.Driver),
		Path:         d.Path,
		Host:         d.Host,
		Port:         d.Port,
		User:         d.User,
		Password:     d.Password,
		Name:         d.Name,
		MaxOpenConns: d.MaxOpenConns,
		MaxIdleConns: d.MaxIdleConns,
	}
}

type SecurityConfig struct {
	// AppSecret 主密钥，用于 AES-GCM。优先从 APP_SECRET 环境变量读取。
	AppSecret string `mapstructure:"appSecret" yaml:"appSecret" json:"appSecret"`
}

// AuthConfig 后台单用户登录配置。
//
// Enabled = false（默认）时整套鉴权被关掉：/api/* 全部免 token，前端检测后跳过登录页。
// 适合纯内网 / 反代后面的部署。需要公网暴露时必须显式 Enabled=true 并设强密码。
//
// Enabled=true 时 Username/Password 是写死的管理员凭据，TokenSecret 用于签发 HMAC token。
// 如果 TokenSecret 为空，会回退使用 Security.AppSecret，保证有合理默认。
type AuthConfig struct {
	Enabled         bool   `mapstructure:"enabled" yaml:"enabled" json:"enabled"`
	Username        string `mapstructure:"username" yaml:"username" json:"username"`
	Password        string `mapstructure:"password" yaml:"password" json:"password"`
	TokenSecret     string `mapstructure:"tokenSecret" yaml:"tokenSecret" json:"tokenSecret"`
	SessionTTLHours int    `mapstructure:"sessionTTLHours" yaml:"sessionTTLHours" json:"sessionTTLHours"`
}

type SchedulerConfig struct {
	BalanceCron string `mapstructure:"balanceCron" yaml:"balanceCron" json:"balanceCron"`
	RateCron    string `mapstructure:"rateCron" yaml:"rateCron" json:"rateCron"`
	// HealthCron 控制已开启健康保护的同步账号探测频率；留空则关闭定时探测。
	HealthCron  string          `mapstructure:"healthCron" yaml:"healthCron" json:"healthCron"`
	Concurrency int             `mapstructure:"concurrency" yaml:"concurrency" json:"concurrency"`
	Retention   RetentionConfig `mapstructure:"retention" yaml:"retention" json:"retention"`
}

// RetentionConfig 历史数据保留策略。
//
// 字段为 0 表示该表不清理，永久保留（默认 rate_change_logs 永远保留，是核心业务数据）。
// Cron 为空时不启动清理任务。
type RetentionConfig struct {
	Cron                 string `mapstructure:"cron" yaml:"cron" json:"cron"`
	MonitorLogsDays      int    `mapstructure:"monitorLogsDays" yaml:"monitorLogsDays" json:"monitorLogsDays"`
	BalanceSnapshotsDays int    `mapstructure:"balanceSnapshotsDays" yaml:"balanceSnapshotsDays" json:"balanceSnapshotsDays"`
	NotificationLogsDays int    `mapstructure:"notificationLogsDays" yaml:"notificationLogsDays" json:"notificationLogsDays"`
	AnnouncementsDays    int    `mapstructure:"announcementsDays" yaml:"announcementsDays" json:"announcementsDays"`
	GatewayUsageLogsDays int    `mapstructure:"gatewayUsageLogsDays" yaml:"gatewayUsageLogsDays" json:"gatewayUsageLogsDays"`
}

// NotificationsConfig 通知去抖策略。所有字段都是"少烦我"取向，默认不丢消息只合并。
//
//   - BatchRateChanges：同次扫描中将多个分组的变化合并成 1 条消息，避免上游一次大调价
//     瞬间发出 30+ 条通知刷屏。默认 true。
//   - MinChangePct：涨跌幅 < X% 的 rate_changed 跳过推送（仍会写入 rate_change_logs）。
//     0 = 全发，对应原始行为。
//   - BalanceLowCooldownMinutes：同一渠道的 balance_low 在 X 分钟内不重复推送。
//     0 = 不冷却（每次扫描发现仍 < 阈值都发）。冷却状态持久化在数据库的
//     notification_cooldowns 表，跨重启生效。
//   - SendMaxAttempts：单条通知发送失败时最多尝试次数（含首次）。
//     1 = 不重试。重试采用指数退避：1s / 2s / 4s …，上限 30s。
type NotificationsConfig struct {
	BatchRateChanges                         bool    `mapstructure:"batchRateChanges" yaml:"batchRateChanges" json:"batchRateChanges"`
	MinChangePct                             float64 `mapstructure:"minChangePct" yaml:"minChangePct" json:"minChangePct"`
	BalanceLowCooldownMinutes                int     `mapstructure:"balanceLowCooldownMinutes" yaml:"balanceLowCooldownMinutes" json:"balanceLowCooldownMinutes"`
	SubscriptionDailyRemainingThresholdPct   float64 `mapstructure:"subscriptionDailyRemainingThresholdPct" yaml:"subscriptionDailyRemainingThresholdPct" json:"subscriptionDailyRemainingThresholdPct"`
	SubscriptionWeeklyRemainingThresholdPct  float64 `mapstructure:"subscriptionWeeklyRemainingThresholdPct" yaml:"subscriptionWeeklyRemainingThresholdPct" json:"subscriptionWeeklyRemainingThresholdPct"`
	SubscriptionMonthlyRemainingThresholdPct float64 `mapstructure:"subscriptionMonthlyRemainingThresholdPct" yaml:"subscriptionMonthlyRemainingThresholdPct" json:"subscriptionMonthlyRemainingThresholdPct"`
	SubscriptionExpiryThresholdHours         int     `mapstructure:"subscriptionExpiryThresholdHours" yaml:"subscriptionExpiryThresholdHours" json:"subscriptionExpiryThresholdHours"`
	SubscriptionAlertCooldownMinutes         int     `mapstructure:"subscriptionAlertCooldownMinutes" yaml:"subscriptionAlertCooldownMinutes" json:"subscriptionAlertCooldownMinutes"`
	SendMaxAttempts                          int     `mapstructure:"sendMaxAttempts" yaml:"sendMaxAttempts" json:"sendMaxAttempts"`
}

type ProxyConfig struct {
	Enabled             bool   `mapstructure:"enabled" yaml:"enabled" json:"enabled"`
	VersionCheckEnabled bool   `mapstructure:"versionCheckEnabled" yaml:"versionCheckEnabled" json:"versionCheckEnabled"`
	Protocol            string `mapstructure:"protocol" yaml:"protocol" json:"protocol"`
	Host                string `mapstructure:"host" yaml:"host" json:"host"`
	Port                int    `mapstructure:"port" yaml:"port" json:"port"`
	Username            string `mapstructure:"username" yaml:"username" json:"username"`
	Password            string `mapstructure:"password" yaml:"password" json:"password"`
}

const (
	DefaultUpstreamTimeoutSeconds = 30
	DefaultUpstreamUserAgent      = "upstream-ops/0.1"

	// 网关默认值（设置页可改；0/空表示使用下列默认）。
	DefaultGatewayTempPauseSeconds           = 30
	DefaultGatewayForwardTimeoutSeconds      = 600 // 10 分钟
	DefaultGatewayModelsCacheTTLSeconds      = 60
	DefaultGatewayMaxFailoverSwitches        = 8
	DefaultGatewayRouteBatchConcurrency      = 8
	DefaultGatewayUsageErrorBodyBytes        = 32 * 1024
	DefaultGatewayUsageErrorMsgRunes         = 500
	DefaultGatewayUsageErrorHeaderValueRunes = 8 * 1024
	DefaultGatewayUsageErrorHeadersJSONBytes = 64 * 1024
	// 流式网关硬化默认值：已提交流保活、上游有效数据空闲超时、SSE 单行上限。
	DefaultGatewayStreamKeepaliveSeconds   = 15
	DefaultGatewayStreamIdleTimeoutSeconds = 120
	DefaultGatewayStreamMaxLineBytes       = 8 << 20
	// DefaultGatewayPointsPerUSD 是对外只读门户展示用的积分折算比例。
	// 网关真实配额仍以 USD 保存；积分只是一层可由管理员调整的展示单位。
	DefaultGatewayPointsPerUSD = 10_000
)

type UpstreamConfig struct {
	TimeoutSeconds int    `mapstructure:"timeoutSeconds" yaml:"timeoutSeconds" json:"timeoutSeconds"`
	UserAgent      string `mapstructure:"userAgent" yaml:"userAgent" json:"userAgent"`
}

func (u UpstreamConfig) WithDefaults() UpstreamConfig {
	if u.TimeoutSeconds <= 0 {
		u.TimeoutSeconds = DefaultUpstreamTimeoutSeconds
	}
	if strings.TrimSpace(u.UserAgent) == "" {
		u.UserAgent = DefaultUpstreamUserAgent
	}
	return u
}

// GatewayConfig 网关运行时参数（转发超时、批量运维并发、用量错误落库截断等）。
// 可在设置页保存并「应用配置」后立即生效；字段 ≤0 时回退默认值。
type GatewayConfig struct {
	// TempPauseSeconds 新建组默认临时暂停时长（秒），对应路由冷却。
	TempPauseSeconds int `mapstructure:"tempPauseSeconds" yaml:"tempPauseSeconds" json:"tempPauseSeconds"`
	// ForwardTimeoutSeconds 单次上游转发/流式 drain 超时（秒）。
	ForwardTimeoutSeconds int `mapstructure:"forwardTimeoutSeconds" yaml:"forwardTimeoutSeconds" json:"forwardTimeoutSeconds"`
	// ModelsCacheTTLSeconds 公开 /v1/models 列表缓存 TTL（秒）。
	ModelsCacheTTLSeconds int `mapstructure:"modelsCacheTTLSeconds" yaml:"modelsCacheTTLSeconds" json:"modelsCacheTTLSeconds"`
	// MaxFailoverSwitches 新建组默认最大顺延切换次数。
	MaxFailoverSwitches int `mapstructure:"maxFailoverSwitches" yaml:"maxFailoverSwitches" json:"maxFailoverSwitches"`
	// RouteBatchConcurrency 批量运维并发（探测模型 / ensure 密钥 / 同步模型 / 拉源分组）。
	RouteBatchConcurrency int `mapstructure:"routeBatchConcurrency" yaml:"routeBatchConcurrency" json:"routeBatchConcurrency"`
	// UsageError* 用量错误明细落库截断上限（字节或 rune）。
	UsageErrorBodyBytes        int `mapstructure:"usageErrorBodyBytes" yaml:"usageErrorBodyBytes" json:"usageErrorBodyBytes"`
	UsageErrorMsgRunes         int `mapstructure:"usageErrorMsgRunes" yaml:"usageErrorMsgRunes" json:"usageErrorMsgRunes"`
	UsageErrorHeaderValueRunes int `mapstructure:"usageErrorHeaderValueRunes" yaml:"usageErrorHeaderValueRunes" json:"usageErrorHeaderValueRunes"`
	UsageErrorHeadersJSONBytes int `mapstructure:"usageErrorHeadersJSONBytes" yaml:"usageErrorHeadersJSONBytes" json:"usageErrorHeadersJSONBytes"`
	// StreamKeepaliveSeconds 已提交 SSE 流的下游保活间隔（秒）。
	StreamKeepaliveSeconds int `mapstructure:"streamKeepaliveSeconds" yaml:"streamKeepaliveSeconds" json:"streamKeepaliveSeconds"`
	// StreamIdleTimeoutSeconds 上游 SSE 收到有效数据后的最大空闲时长（秒）。
	StreamIdleTimeoutSeconds int `mapstructure:"streamIdleTimeoutSeconds" yaml:"streamIdleTimeoutSeconds" json:"streamIdleTimeoutSeconds"`
	// StreamMaxLineBytes 上游单条 SSE 行最大字节数。
	StreamMaxLineBytes int `mapstructure:"streamMaxLineBytes" yaml:"streamMaxLineBytes" json:"streamMaxLineBytes"`
	// PublicPortalEnabled 打开对外只读门户。开启时必须同时启用管理员鉴权，
	// 否则 /api/* 管理面会在公网裸露，启动与 Apply 都会拒绝该组合。
	PublicPortalEnabled bool `mapstructure:"publicPortalEnabled" yaml:"publicPortalEnabled" json:"publicPortalEnabled"`
	// PublicModels 是允许匿名状态页展示的网关模型白名单；空数组即不公开模型。
	PublicModels []string `mapstructure:"publicModels" yaml:"publicModels" json:"publicModels"`
	// PublicBaseURL 是展示给 API Key 持有者的公开调用地址。为空时门户提示管理员设置。
	PublicBaseURL string `mapstructure:"publicBaseURL" yaml:"publicBaseURL" json:"publicBaseURL"`
	// PublicClientDownloadURL 是门户展示的桌面客户端下载页或安装包地址。
	PublicClientDownloadURL string `mapstructure:"publicClientDownloadURL" yaml:"publicClientDownloadURL" json:"publicClientDownloadURL"`
	// PublicClientFallbackURL 是门户展示的桌面客户端备用下载地址，通常指向 GitHub Release。
	PublicClientFallbackURL string `mapstructure:"publicClientFallbackURL" yaml:"publicClientFallbackURL" json:"publicClientFallbackURL"`
	// PointsPerUSD 是展示折算比例：1 USD = N 积分。不是独立的储值账本。
	PointsPerUSD float64 `mapstructure:"pointsPerUSD" yaml:"pointsPerUSD" json:"pointsPerUSD"`
}

func (g GatewayConfig) WithDefaults() GatewayConfig {
	if g.TempPauseSeconds <= 0 {
		g.TempPauseSeconds = DefaultGatewayTempPauseSeconds
	}
	if g.ForwardTimeoutSeconds <= 0 {
		g.ForwardTimeoutSeconds = DefaultGatewayForwardTimeoutSeconds
	}
	if g.ModelsCacheTTLSeconds <= 0 {
		g.ModelsCacheTTLSeconds = DefaultGatewayModelsCacheTTLSeconds
	}
	if g.MaxFailoverSwitches <= 0 {
		g.MaxFailoverSwitches = DefaultGatewayMaxFailoverSwitches
	}
	if g.RouteBatchConcurrency <= 0 {
		g.RouteBatchConcurrency = DefaultGatewayRouteBatchConcurrency
	}
	if g.RouteBatchConcurrency > 64 {
		g.RouteBatchConcurrency = 64
	}
	if g.UsageErrorBodyBytes <= 0 {
		g.UsageErrorBodyBytes = DefaultGatewayUsageErrorBodyBytes
	}
	if g.UsageErrorMsgRunes <= 0 {
		g.UsageErrorMsgRunes = DefaultGatewayUsageErrorMsgRunes
	}
	if g.UsageErrorHeaderValueRunes <= 0 {
		g.UsageErrorHeaderValueRunes = DefaultGatewayUsageErrorHeaderValueRunes
	}
	if g.UsageErrorHeadersJSONBytes <= 0 {
		g.UsageErrorHeadersJSONBytes = DefaultGatewayUsageErrorHeadersJSONBytes
	}
	if g.StreamKeepaliveSeconds <= 0 {
		g.StreamKeepaliveSeconds = DefaultGatewayStreamKeepaliveSeconds
	}
	if g.StreamIdleTimeoutSeconds <= 0 {
		g.StreamIdleTimeoutSeconds = DefaultGatewayStreamIdleTimeoutSeconds
	}
	if g.StreamMaxLineBytes <= 0 {
		g.StreamMaxLineBytes = DefaultGatewayStreamMaxLineBytes
	}
	if g.PointsPerUSD <= 0 {
		g.PointsPerUSD = DefaultGatewayPointsPerUSD
	}
	// 配置文件和管理端输入都可能携带空白或重复模型名；统一在边界处归一，
	// 公开状态页绝不因为配置格式问题暴露空项。
	seenModels := make(map[string]struct{}, len(g.PublicModels))
	models := make([]string, 0, len(g.PublicModels))
	for _, model := range g.PublicModels {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		if _, seen := seenModels[model]; seen {
			continue
		}
		seenModels[model] = struct{}{}
		models = append(models, model)
	}
	g.PublicModels = models
	g.PublicBaseURL = strings.TrimRight(strings.TrimSpace(g.PublicBaseURL), "/")
	g.PublicClientDownloadURL = strings.TrimSpace(g.PublicClientDownloadURL)
	g.PublicClientFallbackURL = strings.TrimSpace(g.PublicClientFallbackURL)
	return g
}

// ValidatePublicPortal 校验公开门户与管理鉴权的硬安全边界。
// 公开状态/API Key 自助查询可以匿名或按 Key 访问，但管理面绝不能同时处于无鉴权状态。
func (c Config) ValidatePublicPortal() error {
	if c.Gateway.PublicPortalEnabled && !c.Auth.Enabled {
		return fmt.Errorf("gateway.publicPortalEnabled requires auth.enabled=true")
	}
	if baseURL := c.Gateway.WithDefaults().PublicBaseURL; baseURL != "" {
		parsed, err := url.Parse(baseURL)
		if err != nil || parsed.Host == "" || (!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return fmt.Errorf("gateway.publicBaseURL must be an absolute http(s) URL without credentials, query, or fragment")
		}
	}
	if downloadURL := c.Gateway.WithDefaults().PublicClientDownloadURL; downloadURL != "" {
		parsed, err := url.Parse(downloadURL)
		if err != nil || parsed.Host == "" || (!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) || parsed.User != nil {
			return fmt.Errorf("gateway.publicClientDownloadURL must be an absolute http(s) URL without credentials")
		}
	}
	if fallbackURL := c.Gateway.WithDefaults().PublicClientFallbackURL; fallbackURL != "" {
		parsed, err := url.Parse(fallbackURL)
		if err != nil || parsed.Host == "" || (!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) || parsed.User != nil {
			return fmt.Errorf("gateway.publicClientFallbackURL must be an absolute http(s) URL without credentials")
		}
	}
	return nil
}

func (g GatewayConfig) TempPause() time.Duration {
	g = g.WithDefaults()
	return time.Duration(g.TempPauseSeconds) * time.Second
}

func (g GatewayConfig) ForwardTimeout() time.Duration {
	g = g.WithDefaults()
	return time.Duration(g.ForwardTimeoutSeconds) * time.Second
}

func (g GatewayConfig) ModelsCacheTTL() time.Duration {
	g = g.WithDefaults()
	return time.Duration(g.ModelsCacheTTLSeconds) * time.Second
}

func (g GatewayConfig) StreamKeepalive() time.Duration {
	g = g.WithDefaults()
	return time.Duration(g.StreamKeepaliveSeconds) * time.Second
}

func (g GatewayConfig) StreamIdleTimeout() time.Duration {
	g = g.WithDefaults()
	return time.Duration(g.StreamIdleTimeoutSeconds) * time.Second
}

func (g GatewayConfig) StreamMaxLineSize() int {
	return g.WithDefaults().StreamMaxLineBytes
}

type LogConfig struct {
	Level  string `mapstructure:"level" yaml:"level" json:"level"`
	Format string `mapstructure:"format" yaml:"format" json:"format"`
}

// Load 读取 config.yaml（可选）+ APP_SECRET / * 环境变量覆盖。
//
// 关键映射：
//
//	APP_SECRET                       -> security.appSecret
//	DATABASE_DRIVER      -> database.driver
//	DATABASE_PATH        -> database.path
//	DATABASE_HOST        -> database.host
//	SERVER_PORT          -> server.port
//	SCHEDULER_BALANCECRON-> scheduler.balanceCron
func Load(path string) (*Config, error) {
	cfg, _, err := load(path, true)
	return cfg, err
}

func LoadWithPath(path string) (*Config, string, error) {
	return load(path, true)
}

func LoadFile(path string) (*Config, error) {
	cfg, _, err := load(path, false)
	return cfg, err
}

func load(path string, withEnv bool) (*Config, string, error) {
	v := viper.New()
	v.SetConfigType("yaml")

	if path != "" {
		v.SetConfigFile(path)
	} else {
		v.SetConfigName("config")
		for _, p := range configSearchPaths() {
			v.AddConfigPath(p)
		}
		v.AddConfigPath("/etc/upstream-ops")
	}

	setDefaults(v)

	if withEnv {
		v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
		v.AutomaticEnv()
		// APP_SECRET / ADMIN_USERNAME / ADMIN_PASSWORD / AUTH_ENABLED 是独立约定的环境变量名，不带前缀。
		_ = v.BindEnv("security.appSecret", "APP_SECRET")
		_ = v.BindEnv("auth.enabled", "AUTH_ENABLED")
		_ = v.BindEnv("auth.username", "ADMIN_USERNAME")
		_ = v.BindEnv("auth.password", "ADMIN_PASSWORD")
		_ = v.BindEnv("auth.tokenSecret", "AUTH_TOKEN_SECRET")
		// Viper 坑：AutomaticEnv 只对已通过 SetDefault / BindEnv / 配置文件注册过的 key 生效；
		// 数据库的 user/password 没有合理的默认值（拒绝写"change-me"作默认），
		// 因此显式 BindEnv 以确保从环境变量读取。
		_ = v.BindEnv("database.driver", "DATABASE_DRIVER")
		_ = v.BindEnv("database.path", "DATABASE_PATH")
		_ = v.BindEnv("database.host", "DATABASE_HOST")
		_ = v.BindEnv("database.port", "DATABASE_PORT")
		_ = v.BindEnv("database.user", "DATABASE_USER")
		_ = v.BindEnv("database.password", "DATABASE_PASSWORD")
		_ = v.BindEnv("database.name", "DATABASE_NAME")
		_ = v.BindEnv("server.port", "SERVER_PORT")
		_ = v.BindEnv("server.mode", "SERVER_MODE")
		_ = v.BindEnv("log.level", "LOG_LEVEL")
	}

	if err := v.ReadInConfig(); err != nil {
		if path != "" {
			if !os.IsNotExist(err) {
				return nil, "", fmt.Errorf("read config: %w", err)
			}
		} else {
			if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
				return nil, "", fmt.Errorf("read config: %w", err)
			}
		}
	}

	cfg := &Config{}
	if err := v.Unmarshal(cfg); err != nil {
		return nil, "", fmt.Errorf("unmarshal config: %w", err)
	}
	cfg.Upstream = cfg.Upstream.WithDefaults()
	cfg.Gateway = cfg.Gateway.WithDefaults()
	return cfg, v.ConfigFileUsed(), nil
}

func Save(path string, cfg *Config) error {
	if path == "" {
		return fmt.Errorf("config path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("mkdir config dir: %w", err)
	}
	body, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	return nil
}

func ResolvePath(requested, used string) string {
	if requested != "" {
		return requested
	}
	if used != "" {
		return used
	}
	for _, candidate := range configSearchPaths() {
		candidate = filepath.Join(candidate, "config.yaml")
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	if wd, err := os.Getwd(); err == nil && filepath.Base(wd) == "backend" {
		return "../config.yaml"
	}
	return "config.yaml"
}

func configSearchPaths() []string {
	if wd, err := os.Getwd(); err == nil && filepath.Base(wd) == "backend" {
		return []string{"..", "."}
	}
	return []string{"."}
}

func setDefaults(v *viper.Viper) {
	v.SetDefault("app.title", "中转上游监控")
	v.SetDefault("app.notificationPrefix", "[AI 聚合监控] ")

	v.SetDefault("server.port", 8418)
	v.SetDefault("server.mode", "debug")
	v.SetDefault("server.baseURL", "http://localhost:8418")

	v.SetDefault("database.driver", "sqlite")
	v.SetDefault("database.path", "./data/upstream-ops.db")
	v.SetDefault("database.host", "localhost")
	v.SetDefault("database.port", 3306)
	v.SetDefault("database.name", "upstreamops")
	v.SetDefault("database.maxOpenConns", 20)
	v.SetDefault("database.maxIdleConns", 5)

	// 默认：余额 15 分钟；倍率 10 分钟（扫描后会自动 Apply 同步分组到 Sub2API，
	// 间隔过长会导致上游调价后目标账号计费倍率/排序滞后）。
	v.SetDefault("scheduler.balanceCron", "37 */15 * * * *")
	v.SetDefault("scheduler.rateCron", "13 */10 * * * *")
	// 每分钟第 23 秒执行，避免和默认余额 / 倍率扫描同时抢占上游连接。
	v.SetDefault("scheduler.healthCron", "23 * * * * *")
	v.SetDefault("scheduler.concurrency", 4)

	// 历史清理：每天凌晨 3:17 跑一次（6 字段 cron 含秒），
	// monitor 30 天 / balance 90 天 / notify 90 天 / 网关用量 30 天。rate_change_logs 不清理（业务核心数据）。
	// gateway_usage_logs 每次转发尝试写一行，是增长最快的表，默认与 monitor_logs 同为 30 天。
	v.SetDefault("scheduler.retention.cron", "0 17 3 * * *")
	v.SetDefault("scheduler.retention.monitorLogsDays", 30)
	v.SetDefault("scheduler.retention.balanceSnapshotsDays", 90)
	v.SetDefault("scheduler.retention.notificationLogsDays", 90)
	v.SetDefault("scheduler.retention.announcementsDays", 90)
	v.SetDefault("scheduler.retention.gatewayUsageLogsDays", 30)

	v.SetDefault("auth.enabled", false)
	v.SetDefault("gateway.publicPortalEnabled", false)
	v.SetDefault("gateway.publicModels", []string{})
	v.SetDefault("gateway.publicBaseURL", "")
	v.SetDefault("gateway.publicClientDownloadURL", "")
	v.SetDefault("gateway.publicClientFallbackURL", "")
	v.SetDefault("gateway.pointsPerUSD", DefaultGatewayPointsPerUSD)
	v.SetDefault("auth.username", "admin")
	v.SetDefault("auth.sessionTTLHours", 168) // 7 天

	// 通知去抖：默认开合并、不过滤涨跌幅、balance_low 1h 内不重复、失败重试 3 次。
	// 即"默认行为是合并刷屏 + 不重复 balance_low + 抗短时网络抖动"，不丢任何 rate_changed 事件。
	v.SetDefault("notifications.batchRateChanges", true)
	v.SetDefault("notifications.minChangePct", 0)
	v.SetDefault("notifications.balanceLowCooldownMinutes", 60)
	v.SetDefault("notifications.subscriptionDailyRemainingThresholdPct", 0)
	v.SetDefault("notifications.subscriptionWeeklyRemainingThresholdPct", 0)
	v.SetDefault("notifications.subscriptionMonthlyRemainingThresholdPct", 0)
	v.SetDefault("notifications.subscriptionExpiryThresholdHours", 0)
	v.SetDefault("notifications.subscriptionAlertCooldownMinutes", 1440)
	v.SetDefault("notifications.sendMaxAttempts", 3)

	v.SetDefault("proxy.protocol", "http")
	v.SetDefault("proxy.port", 0)
	v.SetDefault("proxy.enabled", false)
	v.SetDefault("proxy.versionCheckEnabled", false)

	v.SetDefault("upstream.timeoutSeconds", DefaultUpstreamTimeoutSeconds)
	v.SetDefault("upstream.userAgent", DefaultUpstreamUserAgent)

	v.SetDefault("gateway.tempPauseSeconds", DefaultGatewayTempPauseSeconds)
	v.SetDefault("gateway.forwardTimeoutSeconds", DefaultGatewayForwardTimeoutSeconds)
	v.SetDefault("gateway.modelsCacheTTLSeconds", DefaultGatewayModelsCacheTTLSeconds)
	v.SetDefault("gateway.maxFailoverSwitches", DefaultGatewayMaxFailoverSwitches)
	v.SetDefault("gateway.routeBatchConcurrency", DefaultGatewayRouteBatchConcurrency)
	v.SetDefault("gateway.usageErrorBodyBytes", DefaultGatewayUsageErrorBodyBytes)
	v.SetDefault("gateway.usageErrorMsgRunes", DefaultGatewayUsageErrorMsgRunes)
	v.SetDefault("gateway.usageErrorHeaderValueRunes", DefaultGatewayUsageErrorHeaderValueRunes)
	v.SetDefault("gateway.usageErrorHeadersJSONBytes", DefaultGatewayUsageErrorHeadersJSONBytes)
	v.SetDefault("gateway.streamKeepaliveSeconds", DefaultGatewayStreamKeepaliveSeconds)
	v.SetDefault("gateway.streamIdleTimeoutSeconds", DefaultGatewayStreamIdleTimeoutSeconds)
	v.SetDefault("gateway.streamMaxLineBytes", DefaultGatewayStreamMaxLineBytes)

	v.SetDefault("log.level", "info")
	v.SetDefault("log.format", "text")
}
