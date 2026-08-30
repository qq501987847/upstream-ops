// Package syncer 上游同步服务（公告/余额等相关任务）。
package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/bejix/upstream-ops/backend/connector/sub2api"
	"github.com/bejix/upstream-ops/backend/crypto"
	"github.com/bejix/upstream-ops/backend/notify"
	"github.com/bejix/upstream-ops/backend/pkg/rateconvert"
	"github.com/bejix/upstream-ops/backend/storage"
	"gorm.io/gorm"
)

type channelSvc interface {
	DeleteAPIKey(ctx context.Context, channelID uint, keyID int64) error
	ListAPIKeyGroups(ctx context.Context, channelID uint) ([]connector.APIKeyGroup, error)
	// OpenAPIKeyScope 打开一个复用同一连接器与会话的 API Key 操作作用域
	//（只做一次会话确保）。成功时返回的 cleanup 必须在所有路径上执行。
	OpenAPIKeyScope(ctx context.Context, channelID uint) (connector.APIKeyScope, func(), error)
}

type Service struct {
	channels   *storage.Channels
	rates      *storage.Rates
	cipher     *crypto.Cipher
	channelSvc channelSvc
	log        *slog.Logger
	dispatcher *notify.Dispatcher

	targets          *storage.UpstreamSyncTargets
	groups           *storage.UpstreamSyncTargetGroups
	syncGroups       *storage.UpstreamSyncGroups
	syncAccounts     *storage.UpstreamSyncAccounts
	managedAccounts  *storage.UpstreamSyncManagedAccounts
	logs             *storage.UpstreamSyncLogs
	health           *storage.UpstreamSyncHealth
	monitorRateLinks *storage.UpstreamMonitorRateLinks
	healthMu         sync.Mutex
}

func New(
	channels *storage.Channels,
	rates *storage.Rates,
	cipher *crypto.Cipher,
	channelSvc channelSvc,
	log *slog.Logger,
	targets *storage.UpstreamSyncTargets,
	groups *storage.UpstreamSyncTargetGroups,
	syncGroups *storage.UpstreamSyncGroups,
	syncAccounts *storage.UpstreamSyncAccounts,
	managedAccounts *storage.UpstreamSyncManagedAccounts,
	logs *storage.UpstreamSyncLogs,
	health *storage.UpstreamSyncHealth,
) *Service {
	return &Service{
		channels:        channels,
		rates:           rates,
		cipher:          cipher,
		channelSvc:      channelSvc,
		log:             log,
		targets:         targets,
		groups:          groups,
		syncGroups:      syncGroups,
		syncAccounts:    syncAccounts,
		managedAccounts: managedAccounts,
		logs:            logs,
		health:          health,
	}
}

func (s *Service) SetDispatcher(dispatcher *notify.Dispatcher) {
	s.dispatcher = dispatcher
}

// SetUpstreamMonitorRateLinks 注入“上游状态项目 ↔ 本地倍率分组”的显式关联仓库。
// 健康检查只会使用这张表确认过的关系，绝不根据名称做猜测性关联。
func (s *Service) SetUpstreamMonitorRateLinks(links *storage.UpstreamMonitorRateLinks) {
	s.monitorRateLinks = links
}

type TargetDTO struct {
	ID              uint       `json:"id"`
	Name            string     `json:"name"`
	BaseURL         string     `json:"base_url"`
	Enabled         bool       `json:"enabled"`
	LastCheckStatus string     `json:"last_check_status,omitempty"`
	LastCheckAt     *time.Time `json:"last_check_at,omitempty"`
	LastCheckError  string     `json:"last_check_error,omitempty"`
}

type TargetGroupDTO struct {
	ID            uint       `json:"id"`
	TargetID      uint       `json:"target_id"`
	RemoteGroupID int64      `json:"remote_group_id"`
	Name          string     `json:"name"`
	Platform      string     `json:"platform,omitempty"`
	Ratio         float64    `json:"ratio"`
	Status        string     `json:"status"`
	Sort          int        `json:"sort"`
	Description   string     `json:"description,omitempty"`
	LastSyncAt    *time.Time `json:"last_sync_at,omitempty"`
}

type TargetProxyDTO struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Protocol string `json:"protocol"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Status   string `json:"status"`
}

type SyncGroupDTO struct {
	ID                               uint             `json:"id"`
	DisplayName                      string           `json:"display_name"`
	NameTemplate                     string           `json:"name_template"`
	Name                             string           `json:"name"`
	TargetID                         uint             `json:"target_id"`
	TargetGroupIDs                   []uint           `json:"target_group_ids"`
	Platform                         string           `json:"platform"`
	ModelLimitsMode                  string           `json:"model_limits_mode"`
	ModelLimits                      string           `json:"model_limits,omitempty"`
	PoolModeEnabled                  bool             `json:"pool_mode_enabled"`
	PoolModeRetryCount               int              `json:"pool_mode_retry_count"`
	PoolModeRetryStatusCodes         string           `json:"pool_mode_retry_status_codes,omitempty"`
	CustomErrorCodesEnabled          bool             `json:"custom_error_codes_enabled"`
	CustomErrorCodes                 string           `json:"custom_error_codes,omitempty"`
	RateSortDirection                string           `json:"rate_sort_direction"`
	AccountRateProtectionEnabled     bool             `json:"account_rate_protection_enabled"`
	AccountRatePauseThreshold        float64          `json:"account_rate_pause_threshold"`
	AccountRateResumeThreshold       float64          `json:"account_rate_resume_threshold"`
	HealthCheckEnabled               bool             `json:"health_check_enabled"`
	HealthFirstTokenThresholdMS      int              `json:"health_first_token_threshold_ms"`
	HealthFailureThreshold           int              `json:"health_failure_threshold"`
	HealthRecoveryThreshold          int              `json:"health_recovery_threshold"`
	HealthUseUpstreamStatus          bool             `json:"health_use_upstream_status"`
	HealthUpstreamStatusMaxAgeSecond int              `json:"health_upstream_status_max_age_seconds"`
	TargetGroupRateAdjustmentEnabled bool             `json:"target_group_rate_adjustment_enabled"`
	TargetGroupRateAverageThreshold  float64          `json:"target_group_rate_average_threshold"`
	TargetGroupRateHighThreshold     float64          `json:"target_group_rate_high_threshold"`
	TargetGroupRateHighPercentage    float64          `json:"target_group_rate_high_percentage"`
	TargetGroupRateAdjustedValue     float64          `json:"target_group_rate_adjusted_value"`
	TargetGroupRateRestoreEnabled    bool             `json:"target_group_rate_restore_enabled"`
	TargetGroupRateCooldownMinutes   int              `json:"target_group_rate_cooldown_minutes"`
	TargetGroupRateAdjustmentActive  bool             `json:"target_group_rate_adjustment_active"`
	TargetGroupRateLastChangedAt     *time.Time       `json:"target_group_rate_last_changed_at,omitempty"`
	Accounts                         []SyncAccountDTO `json:"accounts"`
	Enabled                          *bool            `json:"enabled"`
	ApplyStatus                      string           `json:"apply_status,omitempty"`
	ApplyError                       string           `json:"apply_error,omitempty"`
	LastAppliedAt                    *time.Time       `json:"last_applied_at,omitempty"`
}

type SyncAccountDTO struct {
	ID              uint `json:"id,omitempty"`
	SourceChannelID uint `json:"source_channel_id"`
	// 以下三个字段是只读展示信息，避免管理端用“账号 1 / 账号 2”这类无意义标签。
	SourceChannelName       string                `json:"source_channel_name,omitempty"`
	SourceGroupID           *int64                `json:"source_group_id,omitempty"`
	SourceGroupName         string                `json:"source_group_name,omitempty"`
	SourceGroupDisplayName  string                `json:"source_group_display_name,omitempty"`
	EffectiveRateMultiplier float64               `json:"effective_rate_multiplier"`
	ProxyID                 *int64                `json:"proxy_id,omitempty"`
	Concurrency             int                   `json:"concurrency"`
	Weight                  int                   `json:"weight"`
	RateConvertMode         string                `json:"rate_convert_mode"`
	RateConvertValue        float64               `json:"rate_convert_value"`
	Enabled                 bool                  `json:"enabled"`
	SchedulingPolicy        string                `json:"scheduling_policy"`
	TestEnabled             bool                  `json:"test_enabled"`
	TestModel               string                `json:"test_model,omitempty"`
	HealthCheckMode         string                `json:"health_check_mode"`
	HealthTestModel         string                `json:"health_test_model,omitempty"`
	Health                  *SyncAccountHealthDTO `json:"health,omitempty"`
	ModelWhitelist          []string              `json:"model_whitelist"`
}

// SyncAccountHealthDTO 是管理端展示账号健康保护状态的只读摘要。
type SyncAccountHealthDTO struct {
	Status                  string     `json:"status"`
	Paused                  bool       `json:"paused"`
	FailureStreak           int        `json:"failure_streak"`
	SuccessStreak           int        `json:"success_streak"`
	LastCheckedAt           *time.Time `json:"last_checked_at,omitempty"`
	LastHealthyAt           *time.Time `json:"last_healthy_at,omitempty"`
	LastModel               string     `json:"last_model,omitempty"`
	LastFirstTokenLatencyMS *int       `json:"last_first_token_latency_ms,omitempty"`
	LastTotalLatencyMS      *int       `json:"last_total_latency_ms,omitempty"`
	LastCheckSource         string     `json:"last_check_source,omitempty"`
	LastUpstreamMonitorName string     `json:"last_upstream_monitor_name,omitempty"`
	LastUpstreamCheckedAt   *time.Time `json:"last_upstream_checked_at,omitempty"`
	LastError               string     `json:"last_error,omitempty"`
	SchedulingPending       bool       `json:"scheduling_pending"`
	LastSchedulingError     string     `json:"last_scheduling_error,omitempty"`
}

type SourceModelsInput struct {
	ChannelID       uint
	SyncAccountID   uint
	SourceGroupID   *int64
	SourceGroupName string
	Platform        string
}

type ManagedAccountDTO struct {
	ID                uint       `json:"id"`
	SyncGroupID       uint       `json:"sync_group_id"`
	SyncAccountID     uint       `json:"sync_account_id"`
	SourceAPIKeyID    int64      `json:"source_api_key_id"`
	SourceAPIKeyName  string     `json:"source_api_key_name"`
	TargetAccountID   int64      `json:"target_account_id"`
	TargetAccountName string     `json:"target_account_name"`
	TargetGroupIDs    []uint     `json:"target_group_ids"`
	LastAppliedAt     *time.Time `json:"last_applied_at,omitempty"`
}

type LogDTO struct {
	ID          uint      `json:"id"`
	SyncGroupID uint      `json:"sync_group_id"`
	TargetID    uint      `json:"target_id"`
	Action      string    `json:"action"`
	Success     bool      `json:"success"`
	Message     string    `json:"message,omitempty"`
	Detail      string    `json:"detail,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

type accountApplyResult struct {
	SyncedModels []string
	Message      string
	Changes      []string
}

type managedAccountTestOutcome struct {
	Message     string
	Change      string
	Tested      bool
	Passed      bool
	Model       string
	FailureText string
}

const (
	applyAccountWorkerLimit        = 5
	applySortRemoteFallbackTimeout = 3 * time.Second
)
const sourceModelsBodyLimit int64 = 8 << 20

type syncAccountApplyOutcome struct {
	Index        int
	Applied      bool
	Failure      string
	Success      string
	Changes      []string
	SyncedModels []string
}

type TargetInput struct {
	Name        string `json:"name"`
	BaseURL     string `json:"base_url"`
	AdminAPIKey string `json:"admin_api_key"`
	Enabled     bool   `json:"enabled"`
}

func (s *Service) ListTargets() ([]TargetDTO, error) {
	list, err := s.targets.List()
	if err != nil {
		return nil, err
	}
	out := make([]TargetDTO, 0, len(list))
	for _, item := range list {
		out = append(out, TargetDTO{
			ID:              item.ID,
			Name:            item.Name,
			BaseURL:         item.BaseURL,
			Enabled:         item.Enabled,
			LastCheckStatus: item.LastCheckStatus,
			LastCheckAt:     item.LastCheckAt,
			LastCheckError:  item.LastCheckError,
		})
	}
	return out, nil
}

func (s *Service) CreateTarget(ctx context.Context, in TargetInput) (*TargetDTO, error) {
	enc, err := s.cipher.Encrypt(strings.TrimSpace(in.AdminAPIKey))
	if err != nil {
		return nil, err
	}
	item := &storage.UpstreamSyncTarget{
		Name:              strings.TrimSpace(in.Name),
		BaseURL:           strings.TrimSpace(in.BaseURL),
		AdminAPIKeyCipher: enc,
		Enabled:           in.Enabled,
	}
	if err := s.targets.Create(item); err != nil {
		return nil, err
	}
	return s.toTargetDTO(item), nil
}

func (s *Service) UpdateTarget(ctx context.Context, id uint, in TargetInput) (*TargetDTO, error) {
	item, err := s.targets.FindByID(id)
	if err != nil {
		return nil, err
	}
	item.Name = strings.TrimSpace(in.Name)
	item.BaseURL = strings.TrimSpace(in.BaseURL)
	if strings.TrimSpace(in.AdminAPIKey) != "" {
		enc, err := s.cipher.Encrypt(strings.TrimSpace(in.AdminAPIKey))
		if err != nil {
			return nil, err
		}
		item.AdminAPIKeyCipher = enc
	}
	item.Enabled = in.Enabled
	if err := s.targets.Update(item); err != nil {
		return nil, err
	}
	return s.toTargetDTO(item), nil
}

func (s *Service) DeleteTarget(id uint) error {
	return s.targets.Delete(id)
}

func (s *Service) CheckTarget(ctx context.Context, id uint) error {
	item, err := s.targets.FindByID(id)
	if err != nil {
		return err
	}
	client := sub2api.NewAdminClient()
	plain, err := s.cipher.Decrypt(item.AdminAPIKeyCipher)
	if err != nil {
		_ = s.targets.UpdateCheck(id, "failed", ptrTime(time.Now()), err.Error())
		return err
	}
	err = client.Ping(ctx, sub2api.AdminTarget{BaseURL: item.BaseURL, APIKey: plain})
	status := "ok"
	errText := ""
	if err != nil {
		status = "failed"
		errText = err.Error()
	}
	now := time.Now()
	_ = s.targets.UpdateCheck(id, status, &now, errText)
	return err
}

func (s *Service) SyncTargetGroups(ctx context.Context, targetID uint) ([]TargetGroupDTO, error) {
	target, err := s.targets.FindByID(targetID)
	if err != nil {
		return nil, err
	}
	plain, err := s.cipher.Decrypt(target.AdminAPIKeyCipher)
	if err != nil {
		return nil, err
	}
	client := sub2api.NewAdminClient()
	groups, err := client.ListGroups(ctx, sub2api.AdminTarget{BaseURL: target.BaseURL, APIKey: plain}, true)
	if err != nil {
		_ = s.targets.UpdateCheck(targetID, "failed", ptrTime(time.Now()), err.Error())
		return nil, err
	}
	seen := make([]int64, 0, len(groups))
	now := time.Now()
	out := make([]TargetGroupDTO, 0, len(groups))
	for _, g := range groups {
		seen = append(seen, g.ID)
		item, err := s.groups.FindByTargetAndRemote(targetID, g.ID)
		if err != nil {
			item = &storage.UpstreamSyncTargetGroup{TargetID: targetID, RemoteGroupID: g.ID}
		}
		item.TargetID = targetID
		item.RemoteGroupID = g.ID
		item.Name = g.Name
		item.Platform = g.Platform
		item.Ratio = g.Ratio
		item.Sort = g.Sort
		item.Description = g.Description
		item.Status = strings.TrimSpace(g.Status)
		if item.Status == "" {
			item.Status = "active"
		}
		item.LastSyncAt = &now
		if err := s.groups.Upsert(item); err != nil {
			return nil, err
		}
		out = append(out, s.toGroupDTO(item))
	}
	_ = s.groups.DeleteMissing(targetID, seen)
	return out, nil
}

func (s *Service) ListTargetGroups(targetID uint, includeMissing bool) ([]TargetGroupDTO, error) {
	list, err := s.groups.ListByTarget(targetID, includeMissing)
	if err != nil {
		return nil, err
	}
	out := make([]TargetGroupDTO, 0, len(list))
	for _, item := range list {
		out = append(out, s.toGroupDTO(&item))
	}
	return out, nil
}

func (s *Service) ListTargetProxies(ctx context.Context, targetID uint) ([]TargetProxyDTO, error) {
	target, err := s.targets.FindByID(targetID)
	if err != nil {
		return nil, err
	}
	plain, err := s.cipher.Decrypt(target.AdminAPIKeyCipher)
	if err != nil {
		return nil, err
	}
	client := sub2api.NewAdminClient()
	proxies, err := client.ListProxies(ctx, sub2api.AdminTarget{BaseURL: target.BaseURL, APIKey: plain})
	if err != nil {
		_ = s.targets.UpdateCheck(targetID, "failed", ptrTime(time.Now()), err.Error())
		return nil, err
	}
	out := make([]TargetProxyDTO, 0, len(proxies))
	for _, proxy := range proxies {
		out = append(out, TargetProxyDTO{
			ID:       proxy.ID,
			Name:     proxy.Name,
			Protocol: proxy.Protocol,
			Host:     proxy.Host,
			Port:     proxy.Port,
			Status:   strings.TrimSpace(proxy.Status),
		})
	}
	return out, nil
}

func (s *Service) ListSourceModels(ctx context.Context, in SourceModelsInput) ([]string, error) {
	if in.ChannelID == 0 {
		return nil, errors.New("source channel is required")
	}
	ch, err := s.channels.FindByID(in.ChannelID)
	if err != nil {
		return nil, err
	}
	// 列 Key 与取明文都走同一个作用域：只做一次连接器准备（建客户端 + CheckAuth），
	// 替代旧的两次独立按操作准备。
	scope, cleanupScope, err := s.channelSvc.OpenAPIKeyScope(ctx, in.ChannelID)
	if err != nil {
		return nil, err
	}
	defer cleanupScope()
	page, err := scope.ListAPIKeys(ctx, connector.APIKeyQuery{Page: 1, PageSize: 100})
	if err != nil {
		return nil, err
	}
	var managedKeyID int64
	if in.SyncAccountID > 0 {
		if managed, findErr := s.managedAccounts.FindByAccountID(in.SyncAccountID); findErr == nil && managed != nil {
			managedKeyID = managed.SourceAPIKeyID
		}
	}
	key := selectSourceModelKey(page.Items, managedKeyID, in.SourceGroupID, in.SourceGroupName)
	if key == nil {
		if sourceModelGroupSpecified(in.SourceGroupID, in.SourceGroupName) {
			return nil, errors.New("当前源分组没有可用 API Key，请先创建或应用同步账号")
		}
		return nil, errors.New("该渠道没有可用于获取模型的 API Key")
	}
	secret, err := scope.RevealAPIKey(ctx, key.ID)
	if err != nil {
		return nil, err
	}
	modelBaseURL := strings.TrimSpace(ch.APIBaseURL)
	if modelBaseURL == "" {
		modelBaseURL = ch.SiteURL
	}
	return fetchGatewayModels(ctx, modelBaseURL, in.Platform, secret)
}

func (s *Service) ListSyncGroups() ([]SyncGroupDTO, error) {
	list, err := s.syncGroups.List()
	if err != nil {
		return nil, err
	}
	// 一次性批量取回所有分组的账号（单条 IN 查询），替代旧的逐组 ListBySyncGroupID（1+N 查询）。
	groupIDs := make([]uint, 0, len(list))
	for _, item := range list {
		groupIDs = append(groupIDs, item.ID)
	}
	accountsByGroup, err := s.syncAccounts.ListBySyncGroupIDs(groupIDs)
	if err != nil {
		return nil, err
	}
	healthByAccount := s.healthStatesForAccountGroups(accountsByGroup)
	presentation := s.syncAccountPresentationForAccountGroups(accountsByGroup)
	out := make([]SyncGroupDTO, 0, len(list))
	for _, item := range list {
		ids, _ := s.syncGroups.ParseTargetGroupIDs(&item)
		out = append(out, s.toSyncGroupDTOWithHealthAndPresentation(&item, ids, accountsByGroup[item.ID], healthByAccount, presentation))
	}
	return out, nil
}

func (s *Service) CreateSyncGroup(in SyncGroupDTO) (*SyncGroupDTO, error) {
	if err := validateSyncGroupRatePolicies(in); err != nil {
		return nil, err
	}
	accounts := accountItems(in.Accounts)
	sourceGroupID := int64(0)
	sourceChannelID := uint(0)
	if len(accounts) > 0 {
		sourceChannelID = accounts[0].SourceChannelID
		if accounts[0].SourceGroupID != nil {
			sourceGroupID = *accounts[0].SourceGroupID
		}
	}
	name := renderSyncGroupName(in.NameTemplate, 0, sourceChannelID, sourceGroupID)
	displayName := strings.TrimSpace(in.DisplayName)
	if displayName == "" {
		displayName = name
	}
	item := &storage.UpstreamSyncGroup{
		DisplayName:                      displayName,
		NameTemplate:                     strings.TrimSpace(in.NameTemplate),
		Name:                             name,
		TargetID:                         in.TargetID,
		TargetGroupIDsJSON:               marshalUintArray(in.TargetGroupIDs),
		Platform:                         strings.TrimSpace(in.Platform),
		ModelLimitsMode:                  normalizeModelLimitsMode(in.ModelLimitsMode),
		ModelLimitsText:                  strings.TrimSpace(in.ModelLimits),
		PoolModeEnabled:                  in.PoolModeEnabled,
		PoolModeRetryCount:               in.PoolModeRetryCount,
		PoolModeRetryStatusCodes:         strings.TrimSpace(in.PoolModeRetryStatusCodes),
		CustomErrorCodesEnabled:          in.CustomErrorCodesEnabled,
		CustomErrorCodes:                 strings.TrimSpace(in.CustomErrorCodes),
		RateSortDirection:                strings.TrimSpace(in.RateSortDirection),
		AccountRateProtectionEnabled:     in.AccountRateProtectionEnabled,
		AccountRatePauseThreshold:        in.AccountRatePauseThreshold,
		AccountRateResumeThreshold:       in.AccountRateResumeThreshold,
		HealthCheckEnabled:               in.HealthCheckEnabled,
		HealthFirstTokenThresholdMS:      in.HealthFirstTokenThresholdMS,
		HealthFailureThreshold:           in.HealthFailureThreshold,
		HealthRecoveryThreshold:          in.HealthRecoveryThreshold,
		HealthUseUpstreamStatus:          in.HealthUseUpstreamStatus,
		HealthUpstreamStatusMaxAgeSecond: in.HealthUpstreamStatusMaxAgeSecond,
		TargetGroupRateAdjustmentEnabled: in.TargetGroupRateAdjustmentEnabled,
		TargetGroupRateAverageThreshold:  in.TargetGroupRateAverageThreshold,
		TargetGroupRateHighThreshold:     in.TargetGroupRateHighThreshold,
		TargetGroupRateHighPercentage:    in.TargetGroupRateHighPercentage,
		TargetGroupRateAdjustedValue:     in.TargetGroupRateAdjustedValue,
		TargetGroupRateRestoreEnabled:    in.TargetGroupRateRestoreEnabled,
		TargetGroupRateCooldownMinutes:   in.TargetGroupRateCooldownMinutes,
		TargetGroupRateBaselineJSON:      "{}",
		Enabled:                          boolValue(in.Enabled, true),
	}
	if item.RateSortDirection == "" {
		item.RateSortDirection = "asc"
	}
	if item.PoolModeRetryCount == 0 {
		item.PoolModeRetryCount = 10
	}
	normalizeSyncGroupHealthPolicy(item)
	if err := s.syncGroups.Create(item); err != nil {
		return nil, err
	}
	// 同步分组 ID 只有入库后才确定；这里立刻回写最终名称，保证后续远端对象命名稳定。
	item.Name = renderSyncGroupName(item.NameTemplate, item.ID, sourceChannelID, sourceGroupID)
	if strings.TrimSpace(in.DisplayName) == "" {
		item.DisplayName = item.Name
	}
	item.Enabled = boolValue(in.Enabled, true)
	if err := s.syncGroups.Update(item); err != nil {
		return nil, err
	}
	if err := s.syncAccounts.SaveForGroup(item.ID, accounts); err != nil {
		return nil, err
	}
	s.notifySyncGroupChanged("新增", item, accounts)
	return s.syncGroupDTOByItem(item), nil
}

func (s *Service) UpdateSyncGroup(id uint, in SyncGroupDTO) (*SyncGroupDTO, error) {
	if err := validateSyncGroupRatePolicies(in); err != nil {
		return nil, err
	}
	item, err := s.syncGroups.FindByID(id)
	if err != nil {
		return nil, err
	}
	if item.TargetGroupRateAdjustmentActive {
		currentIDs, _ := s.syncGroups.ParseTargetGroupIDs(item)
		if !sameUintSet(currentIDs, in.TargetGroupIDs) {
			return nil, errors.New("目标分组正在使用自动调价，请先关闭调价、应用恢复原倍率后再修改目标分组")
		}
	}
	item.TargetID = in.TargetID
	item.DisplayName = strings.TrimSpace(in.DisplayName)
	item.TargetGroupIDsJSON = marshalUintArray(in.TargetGroupIDs)
	item.ModelLimitsMode = normalizeModelLimitsMode(in.ModelLimitsMode)
	item.ModelLimitsText = strings.TrimSpace(in.ModelLimits)
	item.PoolModeEnabled = in.PoolModeEnabled
	item.PoolModeRetryCount = in.PoolModeRetryCount
	item.PoolModeRetryStatusCodes = strings.TrimSpace(in.PoolModeRetryStatusCodes)
	item.CustomErrorCodesEnabled = in.CustomErrorCodesEnabled
	item.CustomErrorCodes = strings.TrimSpace(in.CustomErrorCodes)
	item.RateSortDirection = strings.TrimSpace(in.RateSortDirection)
	item.AccountRateProtectionEnabled = in.AccountRateProtectionEnabled
	item.AccountRatePauseThreshold = in.AccountRatePauseThreshold
	item.AccountRateResumeThreshold = in.AccountRateResumeThreshold
	item.HealthCheckEnabled = in.HealthCheckEnabled
	item.HealthFirstTokenThresholdMS = in.HealthFirstTokenThresholdMS
	item.HealthFailureThreshold = in.HealthFailureThreshold
	item.HealthRecoveryThreshold = in.HealthRecoveryThreshold
	item.HealthUseUpstreamStatus = in.HealthUseUpstreamStatus
	item.HealthUpstreamStatusMaxAgeSecond = in.HealthUpstreamStatusMaxAgeSecond
	item.TargetGroupRateAdjustmentEnabled = in.TargetGroupRateAdjustmentEnabled
	item.TargetGroupRateAverageThreshold = in.TargetGroupRateAverageThreshold
	item.TargetGroupRateHighThreshold = in.TargetGroupRateHighThreshold
	item.TargetGroupRateHighPercentage = in.TargetGroupRateHighPercentage
	item.TargetGroupRateAdjustedValue = in.TargetGroupRateAdjustedValue
	item.TargetGroupRateRestoreEnabled = in.TargetGroupRateRestoreEnabled
	item.TargetGroupRateCooldownMinutes = in.TargetGroupRateCooldownMinutes
	item.Enabled = boolValue(in.Enabled, item.Enabled)
	if item.DisplayName == "" {
		item.DisplayName = item.Name
	}
	if item.RateSortDirection == "" {
		item.RateSortDirection = "asc"
	}
	normalizeSyncGroupHealthPolicy(item)
	if err := s.syncGroups.Update(item); err != nil {
		return nil, err
	}
	// 旧版本创建的托管映射没有 source_channel_id。账号行可能会在下面的
	// SaveForGroup 中被移除，先补齐来源才能在下一次 Apply 回收它的源 Key。
	existingAccounts, err := s.syncAccounts.ListBySyncGroupID(item.ID)
	if err != nil {
		return nil, err
	}
	if err := s.managedAccounts.BackfillSourceChannelIDs(existingAccounts); err != nil {
		return nil, err
	}
	if err := s.syncAccounts.SaveForGroup(item.ID, accountItems(in.Accounts)); err != nil {
		return nil, err
	}
	ids, _ := s.syncGroups.ParseTargetGroupIDs(item)
	accounts, err := s.syncAccounts.ListBySyncGroupID(item.ID)
	if err != nil {
		return nil, err
	}
	s.notifySyncGroupChanged("更新", item, accounts)
	dto := s.toSyncGroupDTO(item, ids, accounts)
	return &dto, nil
}

func validateSyncGroupRatePolicies(in SyncGroupDTO) error {
	if in.AccountRateProtectionEnabled {
		if in.AccountRatePauseThreshold <= 0 {
			return errors.New("账号倍率保护的暂停阈值必须大于 0")
		}
		if in.AccountRateResumeThreshold < 0 || in.AccountRateResumeThreshold >= in.AccountRatePauseThreshold {
			return errors.New("账号倍率保护的恢复阈值必须大于等于 0 且小于暂停阈值")
		}
	}
	if in.HealthCheckEnabled {
		if in.HealthFirstTokenThresholdMS <= 0 {
			return errors.New("健康保护的首字延迟阈值必须大于 0")
		}
		if in.HealthFailureThreshold <= 0 {
			return errors.New("健康保护的连续失败暂停次数必须大于 0")
		}
		if in.HealthRecoveryThreshold <= 0 {
			return errors.New("健康保护的连续成功恢复次数必须大于 0")
		}
	}
	if !in.TargetGroupRateAdjustmentEnabled {
		return nil
	}
	if in.TargetGroupRateAdjustedValue <= 0 {
		return errors.New("目标分组调价后的倍率必须大于 0")
	}
	averageRule := in.TargetGroupRateAverageThreshold > 0
	shareRule := in.TargetGroupRateHighThreshold > 0 && in.TargetGroupRateHighPercentage > 0 && in.TargetGroupRateHighPercentage <= 100
	if !averageRule && !shareRule {
		return errors.New("目标分组调价至少需要配置平均倍率规则或高倍率占比规则")
	}
	if in.TargetGroupRateHighPercentage < 0 || in.TargetGroupRateHighPercentage > 100 {
		return errors.New("高倍率账号占比必须在 0 到 100 之间")
	}
	if in.TargetGroupRateCooldownMinutes < 0 {
		return errors.New("目标分组调价冷却时间不能小于 0")
	}
	return nil
}

func normalizeSyncGroupHealthPolicy(group *storage.UpstreamSyncGroup) {
	if group == nil {
		return
	}
	if group.HealthFirstTokenThresholdMS <= 0 {
		group.HealthFirstTokenThresholdMS = 10000
	}
	if group.HealthFailureThreshold <= 0 {
		group.HealthFailureThreshold = 2
	}
	if group.HealthRecoveryThreshold <= 0 {
		group.HealthRecoveryThreshold = 2
	}
	if group.HealthUpstreamStatusMaxAgeSecond <= 0 {
		group.HealthUpstreamStatusMaxAgeSecond = 300
	}
}

func (s *Service) SetSyncGroupEnabled(id uint, enabled bool) (*SyncGroupDTO, error) {
	if err := s.syncGroups.SetEnabled(id, enabled); err != nil {
		return nil, err
	}
	item, err := s.syncGroups.FindByID(id)
	if err != nil {
		return nil, err
	}
	return s.syncGroupDTOByItem(item), nil
}

func (s *Service) DeleteSyncGroup(id uint) error {
	item, err := s.syncGroups.FindByID(id)
	if err != nil {
		return err
	}
	managed, err := s.managedAccounts.ListBySyncGroupID(id)
	if err != nil {
		return err
	}
	if len(managed) > 0 {
		return errors.New("同步分组仍有关联的托管账号或源 API Key；请先执行“删除托管对象”，确认清理完成后再删除分组")
	}
	accounts, _ := s.syncAccounts.ListBySyncGroupID(id)
	if err := s.syncGroups.Delete(id); err != nil {
		return err
	}
	s.notifySyncGroupChanged("删除", item, accounts)
	return nil
}

func (s *Service) notifySyncGroupChanged(action string, item *storage.UpstreamSyncGroup, accounts []storage.UpstreamSyncAccount) {
	if s.dispatcher == nil || item == nil {
		return
	}
	targetName := fmt.Sprintf("目标 ID %d", item.TargetID)
	if target, err := s.targets.FindByID(item.TargetID); err == nil {
		targetName = target.Name
	}
	targetGroupIDs, _ := s.syncGroups.ParseTargetGroupIDs(item)
	displayName := strings.TrimSpace(item.DisplayName)
	if displayName == "" {
		displayName = item.Name
	}
	body := fmt.Sprintf(
		"动作：%s\n同步分组：%s\n同步名称：%s\n目标上游：%s\n平台：%s\n目标分组数：%d\n同步账号数：%d\n时间：%s",
		action,
		displayName,
		item.Name,
		targetName,
		item.Platform,
		len(targetGroupIDs),
		len(accounts),
		time.Now().Format("2006-01-02 15:04:05"),
	)
	if err := s.dispatcher.Dispatch(context.Background(), notify.Message{
		Event:   storage.EventUpstreamSyncGroupChanged,
		Subject: fmt.Sprintf("[同步分组变动] %s · %s", action, displayName),
		Body:    body,
		Extra: map[string]any{
			"sync_group_id": item.ID,
			"action":        action,
		},
	}); err != nil && s.log != nil {
		s.log.Warn("dispatch sync group change notification", "err", err)
	}
}

func (s *Service) notifySyncGroupApplyChanged(ctx context.Context, item *storage.UpstreamSyncGroup, target *storage.UpstreamSyncTarget, applied int, failures []string, changes []string) {
	if s.dispatcher == nil || item == nil || target == nil || (len(changes) == 0 && len(failures) == 0) {
		return
	}
	displayName := strings.TrimSpace(item.DisplayName)
	if displayName == "" {
		displayName = item.Name
	}
	details := make([]string, 0, 2)
	if len(changes) > 0 {
		details = append(details, "变动账号：\n"+strings.Join(prefixLines(changes, "- "), "\n"))
	}
	if len(failures) > 0 {
		details = append(details, "失败账号：\n"+strings.Join(prefixLines(failures, "- "), "\n"))
	}
	body := fmt.Sprintf(
		"动作：应用同步\n同步分组：%s\n同步名称：%s\n目标上游：%s\n应用账号数：%d\n变动账号数：%d\n失败账号数：%d\n时间：%s\n\n%s",
		displayName,
		item.Name,
		target.Name,
		applied,
		len(changes),
		len(failures),
		time.Now().Format("2006-01-02 15:04:05"),
		strings.Join(details, "\n\n"),
	)
	subject := fmt.Sprintf("[同步账号变动] %s · %d 项", displayName, len(changes))
	if len(failures) > 0 {
		subject = fmt.Sprintf("[同步账号异常] %s · 失败 %d / 变动 %d", displayName, len(failures), len(changes))
	}
	if err := s.dispatcher.Dispatch(ctx, notify.Message{
		Event:   storage.EventUpstreamSyncGroupChanged,
		Subject: subject,
		Body:    body,
		Extra: map[string]any{
			"sync_group_id": item.ID,
			"action":        "apply",
		},
	}); err != nil && s.log != nil {
		s.log.Warn("dispatch sync apply change notification", "err", err)
	}
}

func (s *Service) ApplySyncGroup(ctx context.Context, syncGroupID uint) (*LogDTO, error) {
	syncGroup, err := s.syncGroups.FindByID(syncGroupID)
	if err != nil {
		return nil, err
	}
	if normalized := normalizeModelLimitsMode(syncGroup.ModelLimitsMode); syncGroup.ModelLimitsMode != normalized {
		syncGroup.ModelLimitsMode = normalized
		if err := s.syncGroups.Update(syncGroup); err != nil {
			return nil, err
		}
	}
	target, err := s.targets.FindByID(syncGroup.TargetID)
	if err != nil {
		return nil, err
	}
	if !target.Enabled {
		return s.appendLog(syncGroup.ID, target.ID, "apply", false, "target disabled")
	}
	accounts, err := s.syncAccounts.ListBySyncGroupID(syncGroup.ID)
	if err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		_ = s.syncGroups.UpdateStatus(syncGroup.ID, "failed", "no sync accounts", nil)
		return s.appendLog(syncGroup.ID, target.ID, "apply", false, "no sync accounts")
	}
	accounts = s.sortAccountsForApply(ctx, syncGroup, accounts)
	if err := s.syncAccounts.SaveForGroup(syncGroup.ID, accounts); err != nil {
		_ = s.syncGroups.UpdateStatus(syncGroup.ID, "failed", err.Error(), nil)
		return s.appendLog(syncGroup.ID, target.ID, "apply", false, err.Error())
	}
	targetGroups, selectedGroups, remoteGroupIDs, err := s.selectedTargetGroups(syncGroup)
	if err != nil {
		_ = s.syncGroups.UpdateStatus(syncGroup.ID, "blocked_missing_group", err.Error(), nil)
		return s.appendLog(syncGroup.ID, target.ID, "apply", false, err.Error())
	}
	plain, err := s.cipher.Decrypt(target.AdminAPIKeyCipher)
	if err != nil {
		return nil, err
	}
	client := sub2api.NewAdminClient()
	adminTarget := sub2api.AdminTarget{BaseURL: target.BaseURL, APIKey: plain}
	// 一次读取完成连通性校验和后续远端差异比较；不要先 Ping 再重复读取账号列表。
	if _, err := client.ListGroups(ctx, adminTarget, true); err != nil {
		_ = s.targets.UpdateCheck(target.ID, "failed", ptrTime(time.Now()), err.Error())
		return s.appendLog(syncGroup.ID, target.ID, "apply", false, err.Error())
	}
	remoteAccounts, err := client.ListAccounts(ctx, adminTarget, 1, 1000)
	if err != nil {
		_ = s.syncGroups.UpdateStatus(syncGroup.ID, "failed", err.Error(), nil)
		return s.appendLog(syncGroup.ID, target.ID, "apply", false, err.Error())
	}
	deletedManaged, err := s.cleanupDeletedManagedAccounts(ctx, syncGroup, accounts, adminTarget, client)
	if err != nil {
		_ = s.syncGroups.UpdateStatus(syncGroup.ID, "failed", err.Error(), nil)
		return s.appendLog(syncGroup.ID, target.ID, "apply", false, err.Error())
	}
	deletedUnmanaged, err := s.cleanupUnmanagedRemoteAccounts(ctx, syncGroup, accounts, adminTarget, client, remoteAccounts)
	if err != nil {
		_ = s.syncGroups.UpdateStatus(syncGroup.ID, "failed", err.Error(), nil)
		return s.appendLog(syncGroup.ID, target.ID, "apply", false, err.Error())
	}
	remoteBeforeByID := make(map[int64]sub2api.AdminAccount, len(remoteAccounts))
	for _, account := range remoteAccounts {
		remoteBeforeByID[account.ID] = account
	}
	applied := 0
	failures := make([]string, 0)
	successes := make([]string, 0)
	changes := make([]string, 0)
	if deletedManaged+deletedUnmanaged > 0 {
		changes = append(changes, fmt.Sprintf("清理：删除失效托管账号 %d 个，重复远端账号 %d 个", deletedManaged, deletedUnmanaged))
	}
	syncedModels := make([]string, 0)
	now := time.Now()
	outcomes := s.applyAccountsConcurrently(ctx, syncGroup, accounts, adminTarget, client, targetGroups, selectedGroups, remoteGroupIDs, remoteBeforeByID, now)
	for _, outcome := range outcomes {
		if outcome.Applied {
			applied++
		}
		if outcome.Failure != "" {
			failures = append(failures, outcome.Failure)
		}
		if outcome.Success != "" {
			successes = append(successes, outcome.Success)
		}
		syncedModels = append(syncedModels, outcome.SyncedModels...)
		changes = append(changes, outcome.Changes...)
	}
	if applied > 0 {
		policyChanges, policyErr := s.applyTargetGroupRatePolicy(ctx, syncGroup, accounts, selectedGroups, adminTarget, client, now)
		changes = append(changes, policyChanges...)
		if policyErr != nil {
			failures = append(failures, "目标分组自动调价: "+policyErr.Error())
		}
	}
	if applied == 0 {
		msg := buildApplyLogMessage(syncGroup, target, selectedGroups, applied, failures, successes, changes, deletedManaged, deletedUnmanaged)
		status := "failed"
		if strings.Contains(msg, "missing") {
			status = "blocked_missing_group"
		}
		_ = s.syncGroups.UpdateStatus(syncGroup.ID, status, msg, nil)
		s.notifySyncGroupApplyChanged(ctx, syncGroup, target, applied, failures, changes)
		return s.appendLog(syncGroup.ID, target.ID, "apply", false, msg)
	}
	if len(failures) > 0 {
		if err := s.cacheSyncedModels(syncGroup, syncedModels); err != nil {
			failures = append(failures, err.Error())
		}
		msg := buildApplyLogMessage(syncGroup, target, selectedGroups, applied, failures, successes, changes, deletedManaged, deletedUnmanaged)
		_ = s.syncGroups.UpdateStatus(syncGroup.ID, "failed", msg, &now)
		s.notifySyncGroupApplyChanged(ctx, syncGroup, target, applied, failures, changes)
		return s.appendLog(syncGroup.ID, target.ID, "apply", false, msg)
	}
	if err := s.cacheSyncedModels(syncGroup, syncedModels); err != nil {
		_ = s.syncGroups.UpdateStatus(syncGroup.ID, "failed", err.Error(), &now)
		s.notifySyncGroupApplyChanged(ctx, syncGroup, target, applied, []string{err.Error()}, changes)
		return s.appendLog(syncGroup.ID, target.ID, "apply", false, err.Error())
	}
	_ = s.syncGroups.UpdateStatus(syncGroup.ID, "applied", "", &now)
	s.refreshRateScanDesiredHash(syncGroup.ID, now)
	msg := buildApplyLogMessage(syncGroup, target, selectedGroups, applied, failures, successes, changes, deletedManaged, deletedUnmanaged)
	if len(changes) == 0 {
		return &LogDTO{
			SyncGroupID: syncGroup.ID,
			TargetID:    target.ID,
			Action:      "apply",
			Success:     true,
			Message:     msg,
			CreatedAt:   now,
		}, nil
	}
	s.notifySyncGroupApplyChanged(ctx, syncGroup, target, applied, failures, changes)
	return s.appendLog(
		syncGroup.ID,
		target.ID,
		"apply",
		true,
		msg,
	)
}

func (s *Service) sortAccountsForApply(ctx context.Context, syncGroup *storage.UpstreamSyncGroup, accounts []storage.UpstreamSyncAccount) []storage.UpstreamSyncAccount {
	channelIDs := make([]uint, 0, len(accounts))
	seenChannels := make(map[uint]struct{}, len(accounts))
	for _, account := range accounts {
		if account.SourceChannelID == 0 {
			continue
		}
		if _, ok := seenChannels[account.SourceChannelID]; ok {
			continue
		}
		seenChannels[account.SourceChannelID] = struct{}{}
		channelIDs = append(channelIDs, account.SourceChannelID)
	}

	groupsByChannel := make(map[uint][]connector.APIKeyGroup)
	if snapshots, err := s.rates.ListByChannels(channelIDs); err == nil {
		for i := range snapshots {
			snapshot := snapshots[i]
			groupsByChannel[snapshot.ChannelID] = append(groupsByChannel[snapshot.ChannelID], connector.APIKeyGroup{
				ID: snapshot.RemoteGroupID, Name: snapshot.ModelName, Description: snapshot.Description, Ratio: snapshot.Ratio,
			})
		}
	} else if s.log != nil {
		s.log.Warn("load local rate snapshots for sync account sorting", "err", err)
	}

	channelsByID := make(map[uint]*storage.Channel)
	for _, channelID := range channelIDs {
		// A fresh rate scan already persisted the data needed for sorting. Only
		// channels with no local snapshot use the legacy remote lookup, and that
		// optional metadata lookup must not hold the whole Apply operation open.
		if len(groupsByChannel[channelID]) == 0 {
			fallbackCtx, cancel := context.WithTimeout(ctx, applySortRemoteFallbackTimeout)
			groups, err := s.channelSvc.ListAPIKeyGroups(fallbackCtx, channelID)
			cancel()
			if err == nil {
				groupsByChannel[channelID] = groups
			}
		}
		if ch, err := s.channels.FindByID(channelID); err == nil {
			channelsByID[channelID] = ch
		}
	}
	return s.sortAccountsWithGroups(syncGroup, accounts, groupsByChannel, channelsByID)
}

func (s *Service) sortAccountsWithGroups(
	syncGroup *storage.UpstreamSyncGroup,
	accounts []storage.UpstreamSyncAccount,
	groupsByChannel map[uint][]connector.APIKeyGroup,
	channelsByID map[uint]*storage.Channel,
) []storage.UpstreamSyncAccount {
	fixed := make(map[int]storage.UpstreamSyncAccount)
	sortable := make([]storage.UpstreamSyncAccount, 0, len(accounts))
	for _, account := range accounts {
		if !account.Enabled || sourceGroupMissingForSort(&account, groupsByChannel[account.SourceChannelID]) {
			pos := account.Position
			if mapped, err := s.managedAccounts.FindByAccountID(account.ID); err == nil && mapped != nil {
				if mappedPos, ok := managedAccountPosition(syncGroup, mapped.TargetAccountName); ok && mappedPos >= 0 && mappedPos < len(accounts) {
					pos = mappedPos
				}
			}
			for {
				if _, exists := fixed[pos]; !exists {
					break
				}
				pos++
			}
			fixed[pos] = account
			continue
		}
		sortable = append(sortable, account)
	}
	direction := 1.0
	if strings.EqualFold(syncGroup.RateSortDirection, "desc") {
		direction = -1
	}
	sort.SliceStable(sortable, func(i, j int) bool {
		leftRate := rateMultiplierForAccount(&sortable[i], groupsByChannel[sortable[i].SourceChannelID], channelsByID[sortable[i].SourceChannelID])
		rightRate := rateMultiplierForAccount(&sortable[j], groupsByChannel[sortable[j].SourceChannelID], channelsByID[sortable[j].SourceChannelID])
		if leftRate != rightRate {
			return (leftRate-rightRate)*direction < 0
		}
		if sortable[i].Weight != sortable[j].Weight {
			return sortable[i].Weight > sortable[j].Weight
		}
		return sortable[i].Position < sortable[j].Position
	})
	out := make([]storage.UpstreamSyncAccount, 0, len(accounts))
	sortableIndex := 0
	for pos := 0; len(out) < len(accounts); pos++ {
		if account, ok := fixed[pos]; ok {
			account.Position = len(out)
			out = append(out, account)
			continue
		}
		if sortableIndex >= len(sortable) {
			break
		}
		account := sortable[sortableIndex]
		sortableIndex++
		account.Position = len(out)
		out = append(out, account)
	}
	for i := range out {
		out[i].Position = i
	}
	return out
}

func sourceGroupMissingForSort(account *storage.UpstreamSyncAccount, groups []connector.APIKeyGroup) bool {
	sourceGroupName := strings.TrimSpace(account.SourceGroupName)
	if account.SourceGroupID == nil && sourceGroupName == "" {
		return true
	}
	if err := sourceGroupIdentityConflict(account.SourceGroupID, sourceGroupName, groups); err != nil {
		return true
	}
	for _, group := range groups {
		if account.SourceGroupID != nil && group.ID != nil && *group.ID == *account.SourceGroupID {
			return false
		}
		if sourceGroupName != "" && strings.EqualFold(group.Name, sourceGroupName) {
			return false
		}
	}
	return true
}

// sourceGroupIdentityConflict detects stale legacy data where the persisted
// source group ID and name resolve to two different current groups. Silently
// accepting either side can route an account to an older group (for example,
// sys-1 instead of sys-10), so callers must reject the configuration.
func sourceGroupIdentityConflict(sourceGroupID *int64, sourceGroupName string, groups []connector.APIKeyGroup) error {
	name := strings.TrimSpace(sourceGroupName)
	if sourceGroupID == nil || name == "" {
		return nil
	}
	var byID *connector.APIKeyGroup
	var byName *connector.APIKeyGroup
	for i := range groups {
		group := &groups[i]
		if group.ID != nil && *group.ID == *sourceGroupID {
			byID = group
		}
		if strings.EqualFold(strings.TrimSpace(group.Name), name) {
			byName = group
		}
	}
	if byID == nil || byName == nil || byName.ID == nil || *byName.ID == *sourceGroupID {
		return nil
	}
	return fmt.Errorf(
		"source group id/name conflict: ID %d is %s, name %s is ID %d",
		*sourceGroupID,
		strings.TrimSpace(byID.Name),
		name,
		*byName.ID,
	)
}

func (s *Service) applyAccountsConcurrently(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	accounts []storage.UpstreamSyncAccount,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	targetGroups []storage.UpstreamSyncTargetGroup,
	selectedGroups []storage.UpstreamSyncTargetGroup,
	remoteGroupIDs []int64,
	remoteBeforeByID map[int64]sub2api.AdminAccount,
	now time.Time,
) []syncAccountApplyOutcome {
	// 同一源渠道的登录、Key 管理与模型探测按账号顺序处理，避免并发写同一上游；
	// 不同源渠道之间仍可并行。
	indexesBySourceChannel := make(map[uint][]int)
	sourceChannelIDs := make([]uint, 0)
	for i, account := range accounts {
		if _, ok := indexesBySourceChannel[account.SourceChannelID]; !ok {
			sourceChannelIDs = append(sourceChannelIDs, account.SourceChannelID)
		}
		indexesBySourceChannel[account.SourceChannelID] = append(indexesBySourceChannel[account.SourceChannelID], i)
	}
	workerCount := len(sourceChannelIDs)
	if workerCount > applyAccountWorkerLimit {
		workerCount = applyAccountWorkerLimit
	}
	if workerCount <= 0 {
		return nil
	}
	jobs := make(chan uint)
	results := make(chan syncAccountApplyOutcome, len(accounts))
	var wg sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for sourceChannelID := range jobs {
				func() {
					// 同一源渠道的所有账号共享一个连接器、认证会话和浏览器回退
					// 作用域，避免每个账号重复 CheckAuth / Cloudflare 清障。
					var scope connector.APIKeyScope
					var cleanupScope func()
					var scopeErr error
					defer func() {
						if cleanupScope != nil {
							cleanupScope()
						}
					}()
					for _, index := range indexesBySourceChannel[sourceChannelID] {
						// 父 ctx 已取消时不再对剩余账号逐个发起注定失败的上游调用。
						// 跳过的账号保持零值 outcome（既不计成功也不计失败）；
						// 继续消费 jobs，避免生产端阻塞。
						if ctx.Err() != nil {
							continue
						}
						account := accounts[index]
						needsScope := account.Enabled && (account.SourceGroupID != nil || strings.TrimSpace(account.SourceGroupName) != "")
						if needsScope && scope == nil && scopeErr == nil {
							scope, cleanupScope, scopeErr = s.channelSvc.OpenAPIKeyScope(ctx, sourceChannelID)
						}
						outcome := s.applyAccountWithCleanup(ctx, syncGroup, &account, scope, scopeErr, adminTarget, client, targetGroups, selectedGroups, remoteGroupIDs, remoteBeforeByID, now)
						outcome.Index = index
						results <- outcome
					}
				}()
			}
		}()
	}
	for _, sourceChannelID := range sourceChannelIDs {
		jobs <- sourceChannelID
	}
	close(jobs)
	wg.Wait()
	close(results)

	ordered := make([]syncAccountApplyOutcome, len(accounts))
	for outcome := range results {
		ordered[outcome.Index] = outcome
	}
	return ordered
}

func (s *Service) applyAccountWithCleanup(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	account *storage.UpstreamSyncAccount,
	scope connector.APIKeyScope,
	scopeErr error,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	targetGroups []storage.UpstreamSyncTargetGroup,
	selectedGroups []storage.UpstreamSyncTargetGroup,
	remoteGroupIDs []int64,
	remoteBeforeByID map[int64]sub2api.AdminAccount,
	now time.Time,
) syncAccountApplyOutcome {
	if !account.Enabled {
		change, err := s.disableManagedTargetForSkippedAccount(ctx, syncGroup, account, adminTarget, client, remoteBeforeByID, now, "同步账号已禁用")
		if err != nil {
			msg := fmt.Sprintf("同步账号%d: disable managed target: %s", account.Position+1, err.Error())
			return syncAccountApplyOutcome{Failure: msg}
		}
		return syncAccountApplyOutcome{Changes: singleChange(change)}
	}
	if account.SourceGroupID == nil && strings.TrimSpace(account.SourceGroupName) == "" {
		msg := fmt.Sprintf("同步账号%d: source group not bound", account.Position+1)
		change, err := s.ensurePausedPlaceholderTargetForAccount(ctx, syncGroup, account, adminTarget, client, selectedGroups, remoteGroupIDs, remoteBeforeByID, now, "源分组未绑定")
		if err != nil {
			msg = msg + "; create paused placeholder: " + err.Error()
		}
		return syncAccountApplyOutcome{Failure: msg, Changes: singleChange(change)}
	}
	var result *accountApplyResult
	var err error
	if scopeErr != nil {
		err = scopeErr
	} else if scope == nil {
		err = errors.New("source API key scope unavailable")
	} else {
		result, err = s.applyAccount(ctx, syncGroup, account, scope, adminTarget, client, targetGroups, selectedGroups, remoteGroupIDs, remoteBeforeByID, now)
	}
	if err != nil {
		msg := fmt.Sprintf("同步账号%d: %s", account.Position+1, err.Error())
		changes := changesFromApplyError(err)
		if shouldCreatePausedPlaceholderOnApplyError(err) {
			change, placeholderErr := s.ensurePausedPlaceholderTargetForAccount(ctx, syncGroup, account, adminTarget, client, selectedGroups, remoteGroupIDs, remoteBeforeByID, now, err.Error())
			if placeholderErr != nil {
				msg = msg + "; create paused placeholder: " + placeholderErr.Error()
			}
			changes = append(changes, singleChange(change)...)
		} else if shouldPauseManagedTargetOnApplyError(err) {
			change, pauseErr := s.pauseManagedTargetAfterApplyFailure(ctx, syncGroup, account, adminTarget, client, remoteBeforeByID, now, err.Error())
			if pauseErr != nil {
				msg = msg + "; pause managed target: " + pauseErr.Error()
			}
			changes = append(changes, singleChange(change)...)
		}
		return syncAccountApplyOutcome{Failure: msg, Changes: changes}
	}
	return syncAccountApplyOutcome{
		Applied:      true,
		Success:      result.Message,
		Changes:      result.Changes,
		SyncedModels: result.SyncedModels,
	}
}

func (s *Service) applyAccount(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	syncAccount *storage.UpstreamSyncAccount,
	scope connector.APIKeyScope,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	targetGroups []storage.UpstreamSyncTargetGroup,
	selectedGroups []storage.UpstreamSyncTargetGroup,
	remoteGroupIDs []int64,
	remoteBeforeByID map[int64]sub2api.AdminAccount,
	now time.Time,
) (*accountApplyResult, error) {
	ch, err := s.channels.FindByID(syncAccount.SourceChannelID)
	if err != nil {
		return nil, fmt.Errorf("source channel missing: %d", syncAccount.SourceChannelID)
	}
	sourceGroups, err := s.checkSourceGroup(ctx, scope, syncAccount)
	if err != nil {
		return nil, err
	}
	keyName := sourceAPIKeyName(syncGroup, syncAccount)
	key, secret, err := s.ensureSourceAPIKey(ctx, scope, syncGroup, syncAccount, keyName)
	if err != nil {
		return nil, err
	}
	accountBaseName := managedObjectBaseName(syncGroup, syncAccount)
	legacyAccountName := legacyManagedObjectName(syncGroup, syncAccount, ch)
	rateMultiplier := rateMultiplierForAccount(syncAccount, sourceGroups, ch)
	accountName := managedObjectName(syncAccount, ch, sourceGroups, rateMultiplier)
	accountReq := s.buildAdminAccount(
		syncGroup,
		syncAccount,
		ch,
		secret,
		remoteGroupIDs,
		syncAccount.Position+1,
		rateMultiplier,
	)
	accountReq.Name = accountName
	accountReq.Notes = syncedAccountNotes(now)
	var account *sub2api.AdminAccount
	var mapped *storage.UpstreamSyncManagedAccount
	var previous *sub2api.AdminAccount
	action := "创建"
	skippedUnchanged := false
	if found, err := s.managedAccounts.FindByAccountID(syncAccount.ID); err == nil && found != nil {
		mapped = found
		action = "更新"
		if before, ok := remoteBeforeByID[mapped.TargetAccountID]; ok {
			previous = &before
			// 远端关键配置字段（倍率/优先级/权重等）已与期望一致则跳过 UpdateAccount，
			// 避免倍率扫描后无变化仍反复写 Sub2API。Notes 含时间戳，不参与比较。
			whitelistUnchanged := normalizeStringArrayJSON(mapped.AppliedModelWhitelistJSON) == normalizeStringArrayJSON(syncAccount.ModelWhitelistJSON)
			if !adminAccountConfigChanged(&before, &accountReq) && whitelistUnchanged {
				copied := before
				account = &copied
				action = "跳过"
				skippedUnchanged = true
			}
		}
		if !skippedUnchanged {
			var err error
			account, err = client.UpdateAccount(ctx, adminTarget, mapped.TargetAccountID, accountReq)
			if err != nil && !isHTTPNotFound(err) {
				return nil, err
			}
			if err != nil && isHTTPNotFound(err) {
				action = "重建"
				account = nil
			}
		}
	}
	if account == nil {
		existing, err := client.FindAccountByName(ctx, adminTarget, legacyAccountName)
		if err != nil {
			return nil, err
		}
		if existing == nil && legacyAccountName != accountBaseName {
			existing, err = client.FindAccountByName(ctx, adminTarget, accountBaseName)
			if err != nil {
				return nil, err
			}
		}
		if existing != nil {
			before := *existing
			previous = &before
			if !adminAccountConfigChanged(&before, &accountReq) {
				account = existing
				action = "跳过"
				skippedUnchanged = true
			} else {
				if action == "创建" {
					action = "复用更新"
				} else {
					action = "重建更新"
				}
				account, err = client.UpdateAccount(ctx, adminTarget, existing.ID, accountReq)
				if err != nil {
					return nil, err
				}
			}
		} else {
			account, err = client.CreateAccount(ctx, adminTarget, accountReq)
			if err != nil {
				return nil, err
			}
		}
	}
	syncedModels := []string(nil)
	// 账号配置无变化时可以跳过第一次 UpdateAccount，但模型列表是上游动态
	// 状态，手动 Apply 仍必须重新拉取并写回 model_mapping。
	whitelistSelected := parseStringArray(syncAccount.ModelWhitelistJSON)
	whitelistRequestedCount := len(whitelistSelected)
	if syncGroup.ModelLimitsMode == "sync_upstream" {
		models, syncErr := client.SyncAccountModelsFromUpstream(ctx, adminTarget, account.ID)
		if syncErr != nil {
			change, _ := s.pauseManagedTargetAfterModelFailure(ctx, syncGroup, syncAccount, adminTarget, client, account, accountName, selectedGroups, key, keyName, now, syncErr.Error())
			return nil, errorWithChanges(syncErr, change)
		}
		if len(models) == 0 {
			emptyErr := errors.New("synced upstream models is empty")
			change, _ := s.pauseManagedTargetAfterModelFailure(ctx, syncGroup, syncAccount, adminTarget, client, account, accountName, selectedGroups, key, keyName, now, emptyErr.Error())
			return nil, errorWithChanges(emptyErr, change)
		}
		if whitelistRequestedCount > 0 {
			models = filterModelsByWhitelist(models, whitelistSelected)
			if len(models) == 0 {
				emptyErr := errors.New("模型白名单与上游当前支持模型没有交集")
				change, _ := s.pauseManagedTargetAfterModelFailure(ctx, syncGroup, syncAccount, adminTarget, client, account, accountName, selectedGroups, key, keyName, now, emptyErr.Error())
				return nil, errorWithChanges(emptyErr, change)
			}
		}
		syncedModels = models
		accountReq.Credentials["model_mapping"] = modelMappingFromModels(models)
		account, syncErr = client.UpdateAccount(ctx, adminTarget, account.ID, accountReq)
		if syncErr != nil {
			change, _ := s.pauseManagedTargetAfterModelFailure(ctx, syncGroup, syncAccount, adminTarget, client, account, accountName, selectedGroups, key, keyName, now, syncErr.Error())
			return nil, errorWithChanges(syncErr, change)
		}
	}
	if err := s.managedAccounts.Upsert(&storage.UpstreamSyncManagedAccount{
		SyncGroupID:               syncGroup.ID,
		SyncAccountID:             syncAccount.ID,
		SourceChannelID:           syncAccount.SourceChannelID,
		SourceAPIKeyID:            key.ID,
		SourceAPIKeyName:          keyName,
		TargetAccountID:           account.ID,
		TargetAccountName:         accountName,
		TargetGroupIDsJSON:        marshalUintArray(groupIDs(selectedGroups)),
		AppliedModelWhitelistJSON: normalizeStringArrayJSON(syncAccount.ModelWhitelistJSON),
		LastAppliedAt:             &now,
	}); err != nil {
		return nil, err
	}
	testOutcome, err := s.testManagedTargetAccount(ctx, adminTarget, client, syncAccount, account, syncedModels)
	if err != nil {
		return nil, err
	}
	currentSchedulable := true
	if previous != nil {
		currentSchedulable = previous.Schedulable
	}
	healthPaused := s.healthPausedForAccount(syncGroup, syncAccount)
	desiredSchedulable, schedulingMessage := desiredAccountSchedulable(syncGroup, syncAccount, rateMultiplier, currentSchedulable, testOutcome, healthPaused)
	if _, err := client.SetAccountSchedulable(ctx, adminTarget, account.ID, desiredSchedulable); err != nil {
		return nil, err
	}
	testMessage := testOutcome.Message
	testChange := testOutcome.Change
	if testOutcome.Passed && !desiredSchedulable {
		testMessage = strings.Replace(testMessage, "，调度已启用", "", 1)
	}
	if schedulingMessage != "" {
		if testMessage == "" {
			testMessage = schedulingMessage
		} else {
			testMessage += "，" + schedulingMessage
		}
	}
	if testOutcome.Tested && testOutcome.Passed && desiredSchedulable && !currentSchedulable {
		testChange = testRemoteAccountChange(syncAccount, account.Name, account.ID, testOutcome.Model, true, "")
	} else if desiredSchedulable != currentSchedulable && testChange == "" {
		testChange = accountSchedulingChange(syncAccount, account.Name, account.ID, desiredSchedulable, schedulingMessage)
	}
	msg := fmt.Sprintf(
		"账号%d：%s远端账号 %s(ID %d)，源渠道 %s(ID %d)，源分组 %s，倍率 %s，权重 %d，并发 %d",
		syncAccount.Position+1,
		action,
		accountName,
		account.ID,
		ch.Name,
		ch.ID,
		sourceGroupLabel(syncAccount.SourceGroupID, syncAccount.SourceGroupName, sourceGroups),
		formatNumber(accountReq.RateMultiplier),
		syncAccount.Weight,
		positiveOrDefault(syncAccount.Concurrency, 10),
	)
	if syncAccount.ProxyID != nil {
		msg += fmt.Sprintf("，代理 ID %d", *syncAccount.ProxyID)
	}
	if syncGroup.ModelLimitsMode == "sync_upstream" {
		msg += fmt.Sprintf("，同步模型 %d 个", len(syncedModels))
		if whitelistRequestedCount > 0 {
			msg += fmt.Sprintf("（白名单选择 %d 个，上游当前支持 %d 个）", whitelistRequestedCount, len(syncedModels))
		}
	}
	if testMessage != "" {
		msg += "，" + testMessage
	}
	return &accountApplyResult{
		SyncedModels: syncedModels,
		Message:      msg,
		Changes:      append(accountChangeDetails(syncAccount, previous, accountReq, account.ID), singleChange(testChange)...),
	}, nil
}

func (s *Service) testManagedTargetAccount(
	ctx context.Context,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	syncAccount *storage.UpstreamSyncAccount,
	account *sub2api.AdminAccount,
	allowedModels []string,
) (managedAccountTestOutcome, error) {
	if syncAccount == nil || account == nil || !syncAccount.TestEnabled {
		return managedAccountTestOutcome{}, nil
	}
	model := strings.TrimSpace(syncAccount.TestModel)
	if model == "" && len(allowedModels) > 0 {
		model = allowedModels[0]
	}
	if model == "" {
		models, err := client.ListAccountModels(ctx, adminTarget, account.ID)
		if err != nil {
			change := testRemoteAccountChange(syncAccount, account.Name, account.ID, "", false, err.Error())
			return managedAccountTestOutcome{Message: fmt.Sprintf("测试失败，调度已禁用：%s", err.Error()), Change: change, Tested: true, FailureText: err.Error()}, nil
		}
		if len(models) == 0 {
			err := errors.New("account models is empty")
			change := testRemoteAccountChange(syncAccount, account.Name, account.ID, "", false, err.Error())
			return managedAccountTestOutcome{Message: fmt.Sprintf("测试失败，调度已禁用：%s", err.Error()), Change: change, Tested: true, FailureText: err.Error()}, nil
		}
		model = models[0]
	}
	if _, err := client.TestAccount(ctx, adminTarget, account.ID, model); err != nil {
		change := testRemoteAccountChange(syncAccount, account.Name, account.ID, model, false, err.Error())
		return managedAccountTestOutcome{Message: fmt.Sprintf("测试模型 %s 失败，调度已禁用：%s", model, err.Error()), Change: change, Tested: true, Model: model, FailureText: err.Error()}, nil
	}
	return managedAccountTestOutcome{Message: fmt.Sprintf("测试模型 %s 通过，调度已启用", model), Tested: true, Passed: true, Model: model}, nil
}

func desiredAccountSchedulable(syncGroup *storage.UpstreamSyncGroup, account *storage.UpstreamSyncAccount, rate float64, current bool, test managedAccountTestOutcome, healthPaused bool) (bool, string) {
	if schedulingPaused(account) {
		return false, "按调度策略保持暂停"
	}
	if healthPaused {
		return false, "健康保护暂停中"
	}
	if test.Tested && !test.Passed {
		return false, ""
	}
	if syncGroup == nil || !syncGroup.AccountRateProtectionEnabled || syncGroup.AccountRatePauseThreshold <= 0 {
		return true, ""
	}
	if rate >= syncGroup.AccountRatePauseThreshold {
		return false, fmt.Sprintf("账号计费倍率 %s 达到暂停阈值 %s，已停止调度", formatNumber(rate), formatNumber(syncGroup.AccountRatePauseThreshold))
	}
	if rate <= syncGroup.AccountRateResumeThreshold {
		return true, fmt.Sprintf("账号计费倍率 %s 已回落到恢复阈值 %s", formatNumber(rate), formatNumber(syncGroup.AccountRateResumeThreshold))
	}
	return current, fmt.Sprintf("账号计费倍率 %s 位于保护迟滞区间，保持当前调度状态", formatNumber(rate))
}

type targetGroupRateStats struct {
	Rates          []float64
	Average        float64
	HighCount      int
	HighPercentage float64
}

func (s *Service) applyTargetGroupRatePolicy(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	accounts []storage.UpstreamSyncAccount,
	selectedGroups []storage.UpstreamSyncTargetGroup,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	now time.Time,
) ([]string, error) {
	if syncGroup == nil || (!syncGroup.TargetGroupRateAdjustmentEnabled && !syncGroup.TargetGroupRateAdjustmentActive) {
		return nil, nil
	}
	if len(selectedGroups) == 0 {
		return nil, errors.New("没有可调价的目标分组")
	}
	rates := s.eligibleAccountRates(ctx, accounts)
	if len(rates) == 0 {
		return nil, errors.New("没有可用于判断调价策略的有效同步账号倍率")
	}
	stats, triggered := evaluateTargetGroupRatePolicy(syncGroup, rates)
	desiredActive := syncGroup.TargetGroupRateAdjustmentEnabled && triggered
	if syncGroup.TargetGroupRateAdjustmentActive && !desiredActive && !syncGroup.TargetGroupRateRestoreEnabled {
		return nil, nil
	}

	remoteGroups, err := client.ListGroups(ctx, adminTarget, true)
	if err != nil {
		return nil, err
	}
	remoteByID := make(map[int64]sub2api.AdminGroup, len(remoteGroups))
	for _, group := range remoteGroups {
		remoteByID[group.ID] = group
	}
	baseline := parseRateBaseline(syncGroup.TargetGroupRateBaselineJSON)
	if desiredActive && len(baseline) == 0 {
		for _, selected := range selectedGroups {
			remote, ok := remoteByID[selected.RemoteGroupID]
			if !ok {
				return nil, fmt.Errorf("目标分组 %s(ID %d) 不存在", selected.Name, selected.RemoteGroupID)
			}
			baseline[strconv.FormatInt(selected.RemoteGroupID, 10)] = remote.Ratio
		}
	}

	desiredRatios := make(map[int64]float64, len(selectedGroups))
	if desiredActive {
		for _, selected := range selectedGroups {
			desiredRatios[selected.RemoteGroupID] = syncGroup.TargetGroupRateAdjustedValue
		}
	} else if syncGroup.TargetGroupRateAdjustmentActive {
		for _, selected := range selectedGroups {
			value, ok := baseline[strconv.FormatInt(selected.RemoteGroupID, 10)]
			if !ok {
				return nil, fmt.Errorf("目标分组 %s(ID %d) 缺少原倍率基线", selected.Name, selected.RemoteGroupID)
			}
			desiredRatios[selected.RemoteGroupID] = value
		}
	}
	needsWrite := desiredActive != syncGroup.TargetGroupRateAdjustmentActive
	for remoteID, desired := range desiredRatios {
		remote, ok := remoteByID[remoteID]
		if !ok {
			return nil, fmt.Errorf("目标分组 ID %d 不存在", remoteID)
		}
		if !almostEqualFloat(remote.Ratio, desired) {
			needsWrite = true
		}
	}
	if !needsWrite {
		return nil, nil
	}
	if syncGroup.TargetGroupRateLastChangedAt != nil && syncGroup.TargetGroupRateCooldownMinutes > 0 {
		nextAllowed := syncGroup.TargetGroupRateLastChangedAt.Add(time.Duration(syncGroup.TargetGroupRateCooldownMinutes) * time.Minute)
		if now.Before(nextAllowed) {
			return nil, nil
		}
	}

	baselineJSON := marshalRateBaseline(baseline)
	if desiredActive && !syncGroup.TargetGroupRateAdjustmentActive {
		// 先保存恢复基线并标记 active；即使远端发生部分写入，下一轮也能依据基线恢复。
		if err := s.syncGroups.UpdateRateAdjustmentState(syncGroup.ID, baselineJSON, true, nil); err != nil {
			return nil, err
		}
	}
	changes := make([]string, 0, len(desiredRatios))
	for _, selected := range selectedGroups {
		desired, ok := desiredRatios[selected.RemoteGroupID]
		if !ok {
			continue
		}
		remote, ok := remoteByID[selected.RemoteGroupID]
		if !ok || almostEqualFloat(remote.Ratio, desired) {
			continue
		}
		before := remote.Ratio
		remote.Ratio = desired
		remote.RateMultiplier = desired
		updated, err := client.UpdateGroup(ctx, adminTarget, remote.ID, remote)
		if err != nil {
			return changes, err
		}
		selected.Ratio = desired
		if updated != nil && updated.Ratio > 0 {
			selected.Ratio = updated.Ratio
		}
		if err := s.groups.Upsert(&selected); err != nil {
			return changes, err
		}
		changes = append(changes, fmt.Sprintf("目标分组 %s(ID %d) 倍率 %s -> %s", selected.Name, selected.RemoteGroupID, formatNumber(before), formatNumber(selected.Ratio)))
	}
	if desiredActive {
		if err := s.syncGroups.UpdateRateAdjustmentState(syncGroup.ID, baselineJSON, true, &now); err != nil {
			return changes, err
		}
		changes = append(changes, fmt.Sprintf("自动调价已触发：有效账号 %d 个，平均倍率 %s，高倍率账号 %d 个（%s%%）", len(stats.Rates), formatNumber(stats.Average), stats.HighCount, formatNumber(stats.HighPercentage)))
	} else {
		if err := s.syncGroups.UpdateRateAdjustmentState(syncGroup.ID, "{}", false, &now); err != nil {
			return changes, err
		}
		changes = append(changes, "自动调价条件已解除，目标分组倍率已恢复")
	}
	return changes, nil
}

func (s *Service) eligibleAccountRates(ctx context.Context, accounts []storage.UpstreamSyncAccount) []float64 {
	groupsByChannel := make(map[uint][]connector.APIKeyGroup)
	failedChannels := make(map[uint]struct{})
	rates := make([]float64, 0, len(accounts))
	for i := range accounts {
		account := &accounts[i]
		if !account.Enabled || account.SourceChannelID == 0 || (account.SourceGroupID == nil && strings.TrimSpace(account.SourceGroupName) == "") {
			continue
		}
		groups, ok := groupsByChannel[account.SourceChannelID]
		if !ok {
			if _, failed := failedChannels[account.SourceChannelID]; failed {
				continue
			}
			loaded, err := s.channelSvc.ListAPIKeyGroups(ctx, account.SourceChannelID)
			if err != nil {
				failedChannels[account.SourceChannelID] = struct{}{}
				continue
			}
			groups = loaded
			groupsByChannel[account.SourceChannelID] = groups
		}
		if sourceGroupMissingForSort(account, groups) {
			continue
		}
		ch, err := s.channels.FindByID(account.SourceChannelID)
		if err != nil {
			continue
		}
		rates = append(rates, rateMultiplierForAccount(account, groups, ch))
	}
	return rates
}

func evaluateTargetGroupRatePolicy(syncGroup *storage.UpstreamSyncGroup, rates []float64) (targetGroupRateStats, bool) {
	stats := targetGroupRateStats{Rates: append([]float64(nil), rates...)}
	if syncGroup == nil || len(rates) == 0 {
		return stats, false
	}
	for _, rate := range rates {
		stats.Average += rate
		if syncGroup.TargetGroupRateHighThreshold > 0 && rate >= syncGroup.TargetGroupRateHighThreshold {
			stats.HighCount++
		}
	}
	stats.Average /= float64(len(rates))
	stats.HighPercentage = float64(stats.HighCount) * 100 / float64(len(rates))
	averageTriggered := syncGroup.TargetGroupRateAverageThreshold > 0 && stats.Average >= syncGroup.TargetGroupRateAverageThreshold
	shareTriggered := syncGroup.TargetGroupRateHighThreshold > 0 && syncGroup.TargetGroupRateHighPercentage > 0 && stats.HighPercentage >= syncGroup.TargetGroupRateHighPercentage
	return stats, averageTriggered || shareTriggered
}

func parseRateBaseline(raw string) map[string]float64 {
	out := make(map[string]float64)
	_ = json.Unmarshal([]byte(strings.TrimSpace(raw)), &out)
	return out
}

func marshalRateBaseline(values map[string]float64) string {
	if len(values) == 0 {
		return "{}"
	}
	body, err := json.Marshal(values)
	if err != nil {
		return "{}"
	}
	return string(body)
}

func schedulingPaused(account *storage.UpstreamSyncAccount) bool {
	return account != nil && strings.EqualFold(strings.TrimSpace(account.SchedulingPolicy), storage.UpstreamSyncSchedulingPaused)
}

func (s *Service) ensurePausedPlaceholderTargetForAccount(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	syncAccount *storage.UpstreamSyncAccount,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	selectedGroups []storage.UpstreamSyncTargetGroup,
	remoteGroupIDs []int64,
	remoteBeforeByID map[int64]sub2api.AdminAccount,
	now time.Time,
	reason string,
) (string, error) {
	ch, err := s.channels.FindByID(syncAccount.SourceChannelID)
	if err != nil {
		return "", err
	}
	accountBaseName := managedObjectBaseName(syncGroup, syncAccount)
	legacyAccountName := legacyManagedObjectName(syncGroup, syncAccount, ch)
	rateMultiplier := rateMultiplierForAccount(syncAccount, nil, ch)
	accountName := managedObjectName(syncAccount, ch, nil, rateMultiplier)
	accountReq := s.buildAdminAccount(
		syncGroup,
		syncAccount,
		ch,
		"1234",
		remoteGroupIDs,
		syncAccount.Position+1,
		rateMultiplier,
	)
	accountReq.Name = accountName
	accountReq.Status = "active"
	accountReq.Notes = pausedManagedAccountDescription(reason, now)

	var account *sub2api.AdminAccount
	if mapped, err := s.managedAccounts.FindByAccountID(syncAccount.ID); err == nil && mapped != nil {
		if before, ok := remoteBeforeByID[mapped.TargetAccountID]; ok {
			account, err = client.UpdateAccount(ctx, adminTarget, before.ID, accountReq)
			if err != nil && !isHTTPNotFound(err) {
				return "", err
			}
			if err == nil {
				if _, err := client.SetAccountSchedulable(ctx, adminTarget, account.ID, false); err != nil {
					return "", err
				}
				return s.upsertPausedPlaceholderMapping(ctx, syncGroup, syncAccount, selectedGroups, account, accountName, now, reason)
			}
		}
	}
	existing, err := client.FindAccountByName(ctx, adminTarget, legacyAccountName)
	if err != nil {
		return "", err
	}
	if existing == nil && legacyAccountName != accountBaseName {
		existing, err = client.FindAccountByName(ctx, adminTarget, accountBaseName)
		if err != nil {
			return "", err
		}
	}
	if existing != nil {
		account, err = client.UpdateAccount(ctx, adminTarget, existing.ID, accountReq)
	} else {
		account, err = client.CreateAccount(ctx, adminTarget, accountReq)
	}
	if err != nil {
		return "", err
	}
	if _, err := client.SetAccountSchedulable(ctx, adminTarget, account.ID, false); err != nil {
		return "", err
	}
	return s.upsertPausedPlaceholderMapping(ctx, syncGroup, syncAccount, selectedGroups, account, accountName, now, reason)
}

func (s *Service) upsertPausedPlaceholderMapping(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	syncAccount *storage.UpstreamSyncAccount,
	selectedGroups []storage.UpstreamSyncTargetGroup,
	account *sub2api.AdminAccount,
	accountName string,
	now time.Time,
	reason string,
) (string, error) {
	if account == nil {
		return "", nil
	}
	var existing *storage.UpstreamSyncManagedAccount
	if mapped, err := s.managedAccounts.FindByAccountID(syncAccount.ID); err == nil {
		existing = mapped
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}

	sourceChannelID := syncAccount.SourceChannelID
	var sourceAPIKeyID int64
	var sourceAPIKeyName string
	var cleanupErr error
	if existing != nil {
		sourceChannelID = existing.SourceChannelID
		if sourceChannelID == 0 {
			sourceChannelID = syncAccount.SourceChannelID
		}
		sourceAPIKeyID = existing.SourceAPIKeyID
		sourceAPIKeyName = existing.SourceAPIKeyName
		if deleted, err := s.deleteManagedSourceAPIKey(ctx, syncGroup, existing, sourceChannelID); err != nil {
			cleanupErr = err
		} else if deleted {
			sourceAPIKeyID = 0
			sourceAPIKeyName = ""
		}
	}
	if err := s.managedAccounts.Upsert(&storage.UpstreamSyncManagedAccount{
		SyncGroupID:        syncGroup.ID,
		SyncAccountID:      syncAccount.ID,
		SourceChannelID:    sourceChannelID,
		SourceAPIKeyID:     sourceAPIKeyID,
		SourceAPIKeyName:   sourceAPIKeyName,
		TargetAccountID:    account.ID,
		TargetAccountName:  accountName,
		TargetGroupIDsJSON: marshalUintArray(groupIDs(selectedGroups)),
		LastAppliedAt:      &now,
	}); err != nil {
		return "", err
	}
	change := pausedRemoteAccountChange(syncAccount, accountName, account.ID, reason)
	if cleanupErr != nil {
		return change + "；源 API Key 清理失败（已保留映射，下次应用会重试）", cleanupErr
	}
	return change, nil
}

// deleteManagedSourceAPIKey 只删除本系统按明确命名创建的源 Key。返回 true
// 表示远端 Key 已不存在、对应映射可以安全清空；失败时调用方必须保留映射供重试。
func (s *Service) deleteManagedSourceAPIKey(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	managed *storage.UpstreamSyncManagedAccount,
	fallbackChannelID uint,
) (bool, error) {
	if managed == nil || managed.SourceAPIKeyID <= 0 || !isManagedSourceAPIKeyName(syncGroup, managed.SourceAPIKeyName) {
		return false, nil
	}
	channelID := managed.SourceChannelID
	if channelID == 0 {
		channelID = fallbackChannelID
	}
	if channelID == 0 {
		return false, fmt.Errorf("无法清理源 API Key %s(ID %d)：缺少源渠道记录", managed.SourceAPIKeyName, managed.SourceAPIKeyID)
	}
	if s.channelSvc == nil {
		return false, errors.New("无法清理源 API Key：渠道服务未初始化")
	}
	if err := s.channelSvc.DeleteAPIKey(ctx, channelID, managed.SourceAPIKeyID); err != nil && !isHTTPNotFound(err) {
		return false, fmt.Errorf("删除源 API Key %s(ID %d) 失败：%w", managed.SourceAPIKeyName, managed.SourceAPIKeyID, err)
	}
	return true, nil
}

func (s *Service) disableManagedTargetForSkippedAccount(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	syncAccount *storage.UpstreamSyncAccount,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	remoteBeforeByID map[int64]sub2api.AdminAccount,
	now time.Time,
	reason string,
) (string, error) {
	mapped, err := s.managedAccounts.FindByAccountID(syncAccount.ID)
	if err != nil {
		return "", nil
	}
	if !isManagedAccountName(syncGroup, mapped.TargetAccountName) {
		return "", nil
	}
	account, ok := remoteBeforeByID[mapped.TargetAccountID]
	if !ok {
		return "", nil
	}
	if isRemoteAccountDisabledForReason(account, reason) {
		return "", nil
	}
	if err := s.disableRemoteAccount(ctx, adminTarget, client, account, now, reason); err != nil {
		return "", err
	}
	return disabledRemoteAccountChange(syncAccount, account.Name, account.ID, reason), nil
}

func (s *Service) pauseManagedTargetAfterApplyFailure(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	syncAccount *storage.UpstreamSyncAccount,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	remoteBeforeByID map[int64]sub2api.AdminAccount,
	now time.Time,
	reason string,
) (string, error) {
	mapped, err := s.managedAccounts.FindByAccountID(syncAccount.ID)
	if err != nil || mapped == nil || !isManagedAccountName(syncGroup, mapped.TargetAccountName) {
		return "", nil
	}
	account, ok := remoteBeforeByID[mapped.TargetAccountID]
	if !ok || isRemoteAccountPausedForReason(account, reason) {
		return "", nil
	}
	if err := s.pauseRemoteAccount(ctx, adminTarget, client, account, now, reason); err != nil {
		return "", err
	}
	return pausedRemoteAccountChange(syncAccount, account.Name, account.ID, reason), nil
}

func (s *Service) pauseManagedTargetAfterModelFailure(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	syncAccount *storage.UpstreamSyncAccount,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	account *sub2api.AdminAccount,
	accountName string,
	selectedGroups []storage.UpstreamSyncTargetGroup,
	key *connector.APIKey,
	keyName string,
	now time.Time,
	reason string,
) (string, error) {
	if account == nil {
		return "", nil
	}
	if err := s.pauseRemoteAccount(ctx, adminTarget, client, *account, now, reason); err != nil {
		return "", err
	}
	if err := s.managedAccounts.Upsert(&storage.UpstreamSyncManagedAccount{
		SyncGroupID:        syncGroup.ID,
		SyncAccountID:      syncAccount.ID,
		SourceChannelID:    syncAccount.SourceChannelID,
		SourceAPIKeyID:     key.ID,
		SourceAPIKeyName:   keyName,
		TargetAccountID:    account.ID,
		TargetAccountName:  accountName,
		TargetGroupIDsJSON: marshalUintArray(groupIDs(selectedGroups)),
		LastAppliedAt:      &now,
	}); err != nil {
		return "", err
	}
	return pausedRemoteAccountChange(syncAccount, accountName, account.ID, reason), nil
}

func (s *Service) disableRemoteAccount(
	ctx context.Context,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	account sub2api.AdminAccount,
	now time.Time,
	reason string,
) error {
	account.Status = "inactive"
	disabledDescription := disabledManagedAccountDescription(reason, now)
	account.Notes = disabledDescription
	updated, err := client.UpdateAccount(ctx, adminTarget, account.ID, account)
	if err != nil && isHTTPNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if updated == nil {
		updated = &account
	}
	return s.syncRemoteAccountSchedulable(ctx, adminTarget, client, updated)
}

func (s *Service) pauseRemoteAccount(
	ctx context.Context,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	account sub2api.AdminAccount,
	now time.Time,
	reason string,
) error {
	account.Status = "active"
	account.Notes = pausedManagedAccountDescription(reason, now)
	updated, err := client.UpdateAccount(ctx, adminTarget, account.ID, account)
	if err != nil && isHTTPNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if updated != nil {
		account = *updated
	}
	_, err = client.SetAccountSchedulable(ctx, adminTarget, account.ID, false)
	return err
}

func (s *Service) syncRemoteAccountSchedulable(
	ctx context.Context,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	account *sub2api.AdminAccount,
) error {
	if account == nil {
		return nil
	}
	schedulable := strings.EqualFold(strings.TrimSpace(account.Status), "active")
	_, err := client.SetAccountSchedulable(ctx, adminTarget, account.ID, schedulable)
	return err
}

func disabledManagedAccountDescription(reason string, at time.Time) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "同步失败"
	}
	return "Upstream Ops 自动禁用：" + reason + "\n同步时间：" + formatSyncNoteTime(at)
}

func pausedManagedAccountDescription(reason string, at time.Time) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "同步失败"
	}
	return "Upstream Ops 停止调度：" + reason + "\n同步时间：" + formatSyncNoteTime(at)
}

func isRemoteAccountDisabledForReason(account sub2api.AdminAccount, reason string) bool {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "同步失败"
	}
	if !strings.EqualFold(strings.TrimSpace(account.Status), "inactive") || account.Schedulable {
		return false
	}
	return strings.Contains(account.Notes, "Upstream Ops 自动禁用："+reason) ||
		strings.Contains(account.Notes, "Upstream Hub 自动禁用："+reason)
}

func isRemoteAccountPausedForReason(account sub2api.AdminAccount, reason string) bool {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "同步失败"
	}
	return strings.EqualFold(strings.TrimSpace(account.Status), "active") &&
		!account.Schedulable &&
		strings.Contains(account.Notes, "Upstream Ops 停止调度："+reason)
}

func disabledRemoteAccountChange(syncAccount *storage.UpstreamSyncAccount, accountName string, accountID int64, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "同步失败"
	}
	return fmt.Sprintf("账号%d：%s(ID %d) 已自动禁用，原因：%s", syncAccount.Position+1, accountName, accountID, reason)
}

func pausedRemoteAccountChange(syncAccount *storage.UpstreamSyncAccount, accountName string, accountID int64, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "同步失败"
	}
	return fmt.Sprintf("账号%d：%s(ID %d) 已停止调度，原因：%s", syncAccount.Position+1, accountName, accountID, reason)
}

func testRemoteAccountChange(syncAccount *storage.UpstreamSyncAccount, accountName string, accountID int64, model string, success bool, reason string) string {
	model = strings.TrimSpace(model)
	if model == "" {
		model = "未获取"
	}
	if success {
		return fmt.Sprintf("账号%d：%s(ID %d) 测试模型 %s 通过，调度已启用", syncAccount.Position+1, accountName, accountID, model)
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "测试失败"
	}
	return fmt.Sprintf("账号%d：%s(ID %d) 测试模型 %s 失败，调度已禁用，原因：%s", syncAccount.Position+1, accountName, accountID, model, reason)
}

func accountSchedulingChange(syncAccount *storage.UpstreamSyncAccount, accountName string, accountID int64, schedulable bool, reason string) string {
	action := "已停止调度"
	if schedulable {
		action = "已恢复调度"
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fmt.Sprintf("账号%d：%s(ID %d) %s", syncAccount.Position+1, accountName, accountID, action)
	}
	return fmt.Sprintf("账号%d：%s(ID %d) %s，原因：%s", syncAccount.Position+1, accountName, accountID, action, reason)
}

func syncedAccountNotes(at time.Time) string {
	return "Upstream Ops 同步\n同步时间：" + formatSyncNoteTime(at)
}

func formatSyncNoteTime(at time.Time) string {
	if at.IsZero() {
		at = time.Now()
	}
	return at.Format("2006-01-02 15:04:05")
}

func singleChange(change string) []string {
	if strings.TrimSpace(change) == "" {
		return nil
	}
	return []string{change}
}

type applyErrorWithChanges struct {
	err     error
	changes []string
}

func (e applyErrorWithChanges) Error() string { return e.err.Error() }
func (e applyErrorWithChanges) Unwrap() error { return e.err }

func errorWithChanges(err error, change string) error {
	changes := singleChange(change)
	if len(changes) == 0 {
		return err
	}
	return applyErrorWithChanges{err: err, changes: changes}
}

func changesFromApplyError(err error) []string {
	var wrapped applyErrorWithChanges
	if errors.As(err, &wrapped) {
		return wrapped.changes
	}
	return nil
}

func shouldPauseManagedTargetOnApplyError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "source group missing") || strings.Contains(msg, "source channel missing")
}

func shouldCreatePausedPlaceholderOnApplyError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "source group missing")
}

func buildApplyLogMessage(
	syncGroup *storage.UpstreamSyncGroup,
	target *storage.UpstreamSyncTarget,
	selectedGroups []storage.UpstreamSyncTargetGroup,
	applied int,
	failures []string,
	successes []string,
	changes []string,
	deletedManaged int,
	deletedUnmanaged int,
) string {
	displayName := strings.TrimSpace(syncGroup.DisplayName)
	if displayName == "" {
		displayName = syncGroup.Name
	}
	var b strings.Builder
	if len(failures) == 0 {
		fmt.Fprintf(&b, "applied %d accounts", applied)
	} else {
		fmt.Fprintf(&b, "applied %d, failed %d", applied, len(failures))
	}
	fmt.Fprintf(&b, "\n同步分组：%s (%s)", displayName, syncGroup.Name)
	fmt.Fprintf(&b, "\n目标上游：%s", target.Name)
	fmt.Fprintf(&b, "\n目标分组：%s", targetGroupNames(selectedGroups))
	fmt.Fprintf(&b, "\n排序方向：%s", rateSortDirectionLabel(syncGroup.RateSortDirection))
	if deletedManaged+deletedUnmanaged > 0 {
		fmt.Fprintf(&b, "\n清理：已删除失效托管账号 %d 个，重复远端账号 %d 个", deletedManaged, deletedUnmanaged)
	}
	if len(changes) > 0 {
		b.WriteString("\n\n变动账号：")
		for _, item := range changes {
			b.WriteString("\n- ")
			b.WriteString(item)
		}
	}
	if len(successes) > 0 {
		b.WriteString("\n\n成功账号：")
		for _, item := range successes {
			b.WriteString("\n- ")
			b.WriteString(item)
		}
	}
	if len(failures) > 0 {
		b.WriteString("\n\n失败账号：")
		for _, item := range failures {
			b.WriteString("\n- ")
			b.WriteString(item)
		}
	}
	return b.String()
}

func targetGroupNames(groups []storage.UpstreamSyncTargetGroup) string {
	if len(groups) == 0 {
		return "未选择"
	}
	out := make([]string, 0, len(groups))
	for _, group := range groups {
		out = append(out, fmt.Sprintf("%s(ID %d，倍率 %s)", group.Name, group.RemoteGroupID, formatNumber(group.Ratio)))
	}
	return strings.Join(out, "、")
}

func sourceGroupLabel(sourceGroupID *int64, sourceGroupName string, groups []connector.APIKeyGroup) string {
	sourceGroupName = strings.TrimSpace(sourceGroupName)
	if sourceGroupID == nil && sourceGroupName == "" {
		return "未绑定"
	}
	for _, group := range groups {
		if sourceGroupID != nil && group.ID != nil && *group.ID == *sourceGroupID {
			return fmt.Sprintf("%s(ID %d，倍率 %s)", group.Name, *group.ID, formatNumber(group.Ratio))
		}
		if sourceGroupName != "" && strings.EqualFold(group.Name, sourceGroupName) {
			return fmt.Sprintf("%s，倍率 %s", group.Name, formatNumber(group.Ratio))
		}
	}
	if sourceGroupName != "" {
		return sourceGroupName
	}
	return fmt.Sprintf("ID %d", *sourceGroupID)
}

func accountChangeDetails(syncAccount *storage.UpstreamSyncAccount, previous *sub2api.AdminAccount, next sub2api.AdminAccount, nextID int64) []string {
	prefix := fmt.Sprintf("账号%d：%s(ID %d)", syncAccount.Position+1, next.Name, nextID)
	if previous == nil {
		return []string{prefix + " 新增"}
	}
	parts := adminAccountConfigDiffParts(previous, &next)
	if len(parts) == 0 {
		return nil
	}
	return []string{prefix + " " + strings.Join(parts, "，")}
}

// adminAccountConfigChanged 比较会推到 Sub2API 的关键配置字段。
// 不含 Notes（含同步时间戳）、Credentials（密钥轮换走手动 Apply / 源 Key 变更场景）。
func adminAccountConfigChanged(previous, next *sub2api.AdminAccount) bool {
	if previous == nil || next == nil {
		return true
	}
	return len(adminAccountConfigDiffParts(previous, next)) > 0
}

func adminAccountConfigDiffParts(previous, next *sub2api.AdminAccount) []string {
	parts := make([]string, 0)
	if previous.Name != next.Name {
		parts = append(parts, fmt.Sprintf("名称 %s -> %s", previous.Name, next.Name))
	}
	if !sameAdminAccountStatus(previous.Status, next.Status) {
		parts = append(parts, fmt.Sprintf("状态 %s -> %s", previous.Status, next.Status))
	}
	if previous.Platform != next.Platform {
		parts = append(parts, fmt.Sprintf("平台 %s -> %s", previous.Platform, next.Platform))
	}
	if previous.Type != next.Type {
		parts = append(parts, fmt.Sprintf("类型 %s -> %s", previous.Type, next.Type))
	}
	if previous.Priority != next.Priority {
		parts = append(parts, fmt.Sprintf("优先级 %d -> %d", previous.Priority, next.Priority))
	}
	if !almostEqualFloat(previous.RateMultiplier, next.RateMultiplier) {
		parts = append(parts, fmt.Sprintf("倍率 %s -> %s", formatNumber(previous.RateMultiplier), formatNumber(next.RateMultiplier)))
	}
	if !sameOptionalInt(previous.LoadFactor, next.LoadFactor) {
		parts = append(parts, fmt.Sprintf("负载上限 %s -> %s", formatOptionalInt(previous.LoadFactor), formatOptionalInt(next.LoadFactor)))
	}
	if previous.Concurrency != next.Concurrency {
		parts = append(parts, fmt.Sprintf("并发 %d -> %d", previous.Concurrency, next.Concurrency))
	}
	if !sameInt64Slice(previous.GroupIDs, next.GroupIDs) {
		parts = append(parts, fmt.Sprintf("目标分组 %s -> %s", int64SliceLabel(previous.GroupIDs), int64SliceLabel(next.GroupIDs)))
	}
	if !sameInt64Ptr(previous.ProxyID, next.ProxyID) {
		parts = append(parts, fmt.Sprintf("代理 %s -> %s", int64PtrLabel(previous.ProxyID), int64PtrLabel(next.ProxyID)))
	}
	return parts
}

func sameAdminAccountStatus(a, b string) bool {
	normalize := func(s string) string {
		s = strings.TrimSpace(strings.ToLower(s))
		if s == "disabled" {
			return "inactive"
		}
		if s == "" {
			return "active"
		}
		return s
	}
	return normalize(a) == normalize(b)
}

func sameOptionalInt(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func formatOptionalInt(v *int) string {
	if v == nil {
		return "并发"
	}
	return strconv.Itoa(*v)
}

func almostEqualFloat(a, b float64) bool {
	if a == b {
		return true
	}
	return math.Abs(a-b) < 1e-9
}

func sameInt64Slice(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func sameInt64Ptr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func int64SliceLabel(list []int64) string {
	if len(list) == 0 {
		return "空"
	}
	parts := make([]string, 0, len(list))
	for _, v := range list {
		parts = append(parts, strconv.FormatInt(v, 10))
	}
	return strings.Join(parts, ",")
}

func int64PtrLabel(v *int64) string {
	if v == nil {
		return "不使用"
	}
	return strconv.FormatInt(*v, 10)
}

func prefixLines(list []string, prefix string) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, prefix+item)
	}
	return out
}

func rateSortDirectionLabel(direction string) string {
	if strings.EqualFold(direction, "desc") {
		return "倍率降序，倍率相同按权重从大到小"
	}
	return "倍率升序，倍率相同按权重从大到小"
}

func formatNumber(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func (s *Service) cacheSyncedModels(syncGroup *storage.UpstreamSyncGroup, models []string) error {
	if syncGroup.ModelLimitsMode != "sync_upstream" || len(models) == 0 {
		return nil
	}
	syncGroup.ModelLimitsText = strings.Join(uniqueStrings(models), ",")
	return s.syncGroups.Update(syncGroup)
}

func (s *Service) cleanupDeletedManagedAccounts(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	accounts []storage.UpstreamSyncAccount,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
) (int, error) {
	current := make(map[uint]struct{}, len(accounts))
	for _, account := range accounts {
		if account.ID != 0 {
			current[account.ID] = struct{}{}
		}
	}
	managedAccounts, err := s.managedAccounts.ListBySyncGroupID(syncGroup.ID)
	if err != nil {
		return 0, err
	}
	deleted := 0
	for _, account := range managedAccounts {
		if _, ok := current[account.SyncAccountID]; ok {
			continue
		}
		if isManagedAccountName(syncGroup, account.TargetAccountName) {
			if err := client.DeleteAccount(ctx, adminTarget, account.TargetAccountID); err != nil && !isHTTPNotFound(err) {
				return deleted, err
			}
		}
		if _, err := s.deleteManagedSourceAPIKey(ctx, syncGroup, &account, 0); err != nil {
			// 目标账号可能已经删掉，但不能因此丢失源 Key 的追踪；下次 Apply
			// 会以 404 视为目标已清理，只重试这把 Key。
			return deleted, err
		}
		if err := s.managedAccounts.Delete(account.ID); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

func (s *Service) cleanupUnmanagedRemoteAccounts(
	ctx context.Context,
	syncGroup *storage.UpstreamSyncGroup,
	accounts []storage.UpstreamSyncAccount,
	adminTarget sub2api.AdminTarget,
	client *sub2api.AdminClient,
	remoteAccounts []sub2api.AdminAccount,
) (int, error) {
	managedAccounts, err := s.managedAccounts.ListBySyncGroupID(syncGroup.ID)
	if err != nil {
		return 0, err
	}
	managedTargetIDs := make(map[int64]struct{}, len(managedAccounts))
	for _, account := range managedAccounts {
		managedTargetIDs[account.TargetAccountID] = struct{}{}
	}
	// 没有本地映射的旧命名账号仍可能是上一个版本留下的托管对象。
	// 先保留与当前同步账号槽位完全匹配的旧名称，让 applyAccount 按旧名找到后原地改名；
	// 已有映射的槽位不放入白名单，避免同一槽位的重复远端账号被误保留。
	managedSyncAccountIDs := make(map[uint]struct{}, len(managedAccounts))
	for _, managed := range managedAccounts {
		managedSyncAccountIDs[managed.SyncAccountID] = struct{}{}
	}
	legacyNames := make(map[string]struct{})
	nameKey := func(name string) string { return strings.ToLower(strings.TrimSpace(name)) }
	for _, syncAccount := range accounts {
		if _, ok := managedSyncAccountIDs[syncAccount.ID]; ok {
			continue
		}
		legacyNames[nameKey(managedObjectBaseName(syncGroup, &syncAccount))] = struct{}{}
		if ch, findErr := s.channels.FindByID(syncAccount.SourceChannelID); findErr == nil {
			legacyNames[nameKey(legacyManagedObjectName(syncGroup, &syncAccount, ch))] = struct{}{}
		}
	}
	deleted := 0
	for _, account := range remoteAccounts {
		if _, ok := managedTargetIDs[account.ID]; ok {
			continue
		}
		if !isLegacyManagedAccountName(syncGroup, account.Name) {
			continue
		}
		if _, ok := legacyNames[nameKey(account.Name)]; ok {
			continue
		}
		if err := client.DeleteAccount(ctx, adminTarget, account.ID); err != nil {
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

func (s *Service) DeleteManaged(ctx context.Context, syncGroupID uint) (*LogDTO, error) {
	syncGroup, err := s.syncGroups.FindByID(syncGroupID)
	if err != nil {
		return nil, err
	}
	managedAccounts, err := s.managedAccounts.ListBySyncGroupID(syncGroup.ID)
	if err != nil {
		return nil, err
	}
	if len(managedAccounts) == 0 {
		return s.appendLog(syncGroup.ID, syncGroup.TargetID, "delete_managed", true, "deleted")
	}

	var client *sub2api.AdminClient
	var adminTarget sub2api.AdminTarget
	var targetSetupErr error
	if target, findErr := s.targets.FindByID(syncGroup.TargetID); findErr != nil {
		targetSetupErr = fmt.Errorf("读取目标 Sub2API 失败：%w", findErr)
	} else if s.cipher == nil {
		targetSetupErr = errors.New("读取目标 Sub2API 鉴权失败：cipher 未初始化")
	} else if plain, decErr := s.cipher.Decrypt(target.AdminAPIKeyCipher); decErr != nil {
		targetSetupErr = fmt.Errorf("读取目标 Sub2API 鉴权失败：%w", decErr)
	} else {
		client = sub2api.NewAdminClient()
		adminTarget = sub2api.AdminTarget{BaseURL: target.BaseURL, APIKey: plain}
	}

	syncAccounts, _ := s.syncAccounts.ListBySyncGroupID(syncGroup.ID)
	channelByAccount := make(map[uint]uint, len(syncAccounts))
	for _, account := range syncAccounts {
		channelByAccount[account.ID] = account.SourceChannelID
	}
	failures := make([]string, 0)
	for _, managed := range managedAccounts {
		if isManagedAccountName(syncGroup, managed.TargetAccountName) {
			if targetSetupErr != nil {
				failures = append(failures, targetSetupErr.Error())
				continue
			}
			if err := client.DeleteAccount(ctx, adminTarget, managed.TargetAccountID); err != nil && !isHTTPNotFound(err) {
				failures = append(failures, fmt.Sprintf("删除目标账号 %s(ID %d) 失败：%v", managed.TargetAccountName, managed.TargetAccountID, err))
				continue
			}
		}
		if _, err := s.deleteManagedSourceAPIKey(ctx, syncGroup, &managed, channelByAccount[managed.SyncAccountID]); err != nil {
			failures = append(failures, err.Error())
			continue
		}
		if err := s.managedAccounts.Delete(managed.ID); err != nil {
			failures = append(failures, fmt.Sprintf("删除本地托管映射失败：%v", err))
		}
	}
	if len(failures) > 0 {
		message := "部分托管对象清理失败；保留未完成映射以便重试：" + strings.Join(uniqueStrings(failures), "；")
		if _, logErr := s.appendLog(syncGroup.ID, syncGroup.TargetID, "delete_managed", false, message); logErr != nil && s.log != nil {
			s.log.Warn("append failed delete-managed log", "syncGroupID", syncGroup.ID, "err", logErr)
		}
		return nil, errors.New(message)
	}
	return s.appendLog(syncGroup.ID, syncGroup.TargetID, "delete_managed", true, "deleted")
}

func (s *Service) ListSyncGroupLogs(syncGroupID uint, page, pageSize int) ([]LogDTO, int64, error) {
	list, total, err := s.logs.ListPageBySyncGroupID(syncGroupID, page, pageSize)
	if err != nil {
		return nil, 0, err
	}
	out := make([]LogDTO, 0, len(list))
	for _, item := range list {
		out = append(out, LogDTO{
			ID:          item.ID,
			SyncGroupID: item.SyncGroupID,
			TargetID:    item.TargetID,
			Action:      item.Action,
			Success:     item.Success,
			Message:     item.Message,
			CreatedAt:   item.CreatedAt,
		})
	}
	return out, total, nil
}

// SyncAllOnRateScan 在倍率扫描后，仅对「源渠道本轮有倍率/结构变化」的已启用同步分组重新 Apply。
// changedChannelIDs 为空时整轮跳过，避免无变化仍打 Sub2API Admin 写接口。
func (s *Service) SyncAllOnRateScan(ctx context.Context, changedChannelIDs []uint) {
	changed := make(map[uint]struct{}, len(changedChannelIDs))
	for _, id := range changedChannelIDs {
		changed[id] = struct{}{}
	}
	syncGroups, err := s.syncGroups.List()
	if err != nil {
		if s.log != nil {
			s.log.Warn("list sync groups for rate scan", "err", err)
		}
		return
	}
	for _, syncGroup := range syncGroups {
		if !syncGroup.Enabled {
			continue
		}
		target, err := s.targets.FindByID(syncGroup.TargetID)
		if err != nil {
			if s.log != nil {
				s.log.Warn("find sync target for rate scan", "syncGroupID", syncGroup.ID, "targetID", syncGroup.TargetID, "err", err)
			}
			continue
		}
		if !target.Enabled {
			continue
		}
		retryFailed := s.shouldRetryFailedRateSync(syncGroup)
		accounts, err := s.syncAccounts.ListBySyncGroupID(syncGroup.ID)
		if err != nil {
			if s.log != nil {
				s.log.Warn("list sync accounts for rate scan", "syncGroupID", syncGroup.ID, "err", err)
			}
			continue
		}
		if !retryFailed && !syncGroupTouchesChannels(accounts, changed) {
			continue
		}
		desiredHash, hashErr := s.rateScanDesiredHash(&syncGroup, accounts, time.Now())
		if hashErr != nil {
			if s.log != nil {
				s.log.Warn("build local desired hash for rate scan", "syncGroupID", syncGroup.ID, "err", hashErr)
			}
		} else if !retryFailed && syncGroup.RateScanDesiredHash != "" && syncGroup.RateScanDesiredHash == desiredHash {
			if s.log != nil {
				s.log.Info("skip upstream sync after rate scan: local desired state unchanged", "syncGroupID", syncGroup.ID)
			}
			continue
		}
		if _, err := s.ApplySyncGroup(ctx, syncGroup.ID); err != nil && s.log != nil {
			s.log.Warn("apply sync group after rate scan", "syncGroupID", syncGroup.ID, "err", err)
		}
	}
}

var failedRateSyncBackoff = [...]time.Duration{
	30 * time.Second,
	time.Minute,
	2 * time.Minute,
	5 * time.Minute,
}

// shouldRetryFailedRateSync restores edge-triggered rate sync after a transient
// Apply failure. Without this compensation, the next scan sees no new rate
// change and the failed desired state remains unapplied until a person retries.
func (s *Service) shouldRetryFailedRateSync(syncGroup storage.UpstreamSyncGroup) bool {
	if syncGroup.ApplyStatus != "failed" || s.logs == nil {
		return false
	}
	logs, err := s.logs.ListBySyncGroupID(syncGroup.ID, len(failedRateSyncBackoff))
	if err != nil {
		if s.log != nil {
			s.log.Warn("list failed sync history for automatic retry", "syncGroupID", syncGroup.ID, "err", err)
		}
		return false
	}
	if len(logs) == 0 || logs[0].Success || logs[0].Action != "apply" {
		return false
	}
	message := syncGroup.ApplyError + " " + logs[0].Message
	if !isTransientSyncFailure(message) {
		return false
	}
	consecutive := 0
	for _, item := range logs {
		if item.Action != "apply" || item.Success {
			break
		}
		consecutive++
	}
	step := consecutive - 1
	if step < 0 {
		step = 0
	}
	if step >= len(failedRateSyncBackoff) {
		step = len(failedRateSyncBackoff) - 1
	}
	return time.Since(logs[0].CreatedAt) >= failedRateSyncBackoff[step]
}

func isTransientSyncFailure(message string) bool {
	message = strings.ToLower(message)
	markers := []string{
		"status 429",
		"status 5",
		"http 429",
		"http 5",
		"timeout",
		"context canceled",
		"context deadline exceeded",
		"unexpected eof",
		"unexpected end of json",
		"connection reset",
		"connection refused",
		"temporary failure",
		"just a moment",
		"cloudflare",
		"chrome bridge",
		"upstream returned no supported models",
	}
	for _, marker := range markers {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

type rateScanDesiredGroup struct {
	Name                         string  `json:"name"`
	TargetID                     uint    `json:"target_id"`
	TargetGroupIDsJSON           string  `json:"target_group_ids"`
	Platform                     string  `json:"platform"`
	ModelLimitsMode              string  `json:"model_limits_mode"`
	CustomModelLimits            string  `json:"custom_model_limits,omitempty"`
	PoolModeEnabled              bool    `json:"pool_mode_enabled"`
	PoolModeRetryCount           int     `json:"pool_mode_retry_count"`
	PoolModeRetryStatusCodes     string  `json:"pool_mode_retry_status_codes"`
	CustomErrorCodesEnabled      bool    `json:"custom_error_codes_enabled"`
	CustomErrorCodes             string  `json:"custom_error_codes"`
	RateSortDirection            string  `json:"rate_sort_direction"`
	AccountRateProtectionEnabled bool    `json:"account_rate_protection_enabled"`
	AccountRatePauseThreshold    float64 `json:"account_rate_pause_threshold"`
	AccountRateResumeThreshold   float64 `json:"account_rate_resume_threshold"`
	TargetRateAdjustmentEnabled  bool    `json:"target_rate_adjustment_enabled"`
	TargetRateAverageThreshold   float64 `json:"target_rate_average_threshold"`
	TargetRateHighThreshold      float64 `json:"target_rate_high_threshold"`
	TargetRateHighPercentage     float64 `json:"target_rate_high_percentage"`
	TargetRateAdjustedValue      float64 `json:"target_rate_adjusted_value"`
	TargetRateRestoreEnabled     bool    `json:"target_rate_restore_enabled"`
	TargetRateAdjustmentActive   bool    `json:"target_rate_adjustment_active"`
	TargetRateBaselineJSON       string  `json:"target_rate_baseline"`
	TargetRateCooldownReady      bool    `json:"target_rate_cooldown_ready"`
}

type rateScanDesiredAccount struct {
	ID                     uint     `json:"id"`
	Position               int      `json:"position"`
	SourceChannelID        uint     `json:"source_channel_id"`
	SourceGroupID          *int64   `json:"source_group_id,omitempty"`
	SourceGroupName        string   `json:"source_group_name"`
	SourceGroupFound       bool     `json:"source_group_found"`
	SourceRatio            float64  `json:"source_ratio"`
	ChannelName            string   `json:"channel_name"`
	ChannelSiteURL         string   `json:"channel_site_url"`
	ChannelAPIBaseURL      string   `json:"channel_api_base_url"`
	RechargeMultiplier     *float64 `json:"recharge_multiplier,omitempty"`
	RechargeMultiplierMode string   `json:"recharge_multiplier_mode"`
	ProxyID                *int64   `json:"proxy_id,omitempty"`
	Concurrency            int      `json:"concurrency"`
	Weight                 int      `json:"weight"`
	RateConvertMode        string   `json:"rate_convert_mode"`
	RateConvertValue       float64  `json:"rate_convert_value"`
	EffectiveRate          float64  `json:"effective_rate"`
	Enabled                bool     `json:"enabled"`
	SchedulingPolicy       string   `json:"scheduling_policy"`
	TestEnabled            bool     `json:"test_enabled"`
	TestModel              string   `json:"test_model"`
	ModelWhitelistJSON     string   `json:"model_whitelist"`
}

// rateScanDesiredHash 只读取本地数据库。它覆盖倍率扫描可能改变的账号排序、
// 计费倍率、调度保护和目标分组调价输入；不包含更新时间等非期望状态字段。
func (s *Service) rateScanDesiredHash(syncGroup *storage.UpstreamSyncGroup, accounts []storage.UpstreamSyncAccount, now time.Time) (string, error) {
	channelIDs := make([]uint, 0, len(accounts))
	seenChannels := make(map[uint]struct{}, len(accounts))
	for _, account := range accounts {
		if account.SourceChannelID == 0 {
			continue
		}
		if _, ok := seenChannels[account.SourceChannelID]; ok {
			continue
		}
		seenChannels[account.SourceChannelID] = struct{}{}
		channelIDs = append(channelIDs, account.SourceChannelID)
	}
	snapshots, err := s.rates.ListByChannels(channelIDs)
	if err != nil {
		return "", err
	}
	groupsByChannel := make(map[uint][]connector.APIKeyGroup, len(channelIDs))
	for i := range snapshots {
		snapshot := snapshots[i]
		groupsByChannel[snapshot.ChannelID] = append(groupsByChannel[snapshot.ChannelID], connector.APIKeyGroup{
			ID: snapshot.RemoteGroupID, Name: snapshot.ModelName, Ratio: snapshot.Ratio,
		})
	}
	channelsByID := make(map[uint]*storage.Channel, len(channelIDs))
	for _, channelID := range channelIDs {
		channel, findErr := s.channels.FindByID(channelID)
		if findErr == nil {
			channelsByID[channelID] = channel
		}
	}
	ordered := s.sortAccountsWithGroups(syncGroup, accounts, groupsByChannel, channelsByID)
	cooldownReady := true
	if syncGroup.TargetGroupRateLastChangedAt != nil && syncGroup.TargetGroupRateCooldownMinutes > 0 {
		cooldownReady = !now.Before(syncGroup.TargetGroupRateLastChangedAt.Add(time.Duration(syncGroup.TargetGroupRateCooldownMinutes) * time.Minute))
	}
	groupState := rateScanDesiredGroup{
		Name: syncGroup.Name, TargetID: syncGroup.TargetID, TargetGroupIDsJSON: syncGroup.TargetGroupIDsJSON,
		Platform: syncGroup.Platform, ModelLimitsMode: normalizeModelLimitsMode(syncGroup.ModelLimitsMode),
		PoolModeEnabled: syncGroup.PoolModeEnabled, PoolModeRetryCount: syncGroup.PoolModeRetryCount,
		PoolModeRetryStatusCodes: syncGroup.PoolModeRetryStatusCodes,
		CustomErrorCodesEnabled:  syncGroup.CustomErrorCodesEnabled, CustomErrorCodes: syncGroup.CustomErrorCodes,
		RateSortDirection:            syncGroup.RateSortDirection,
		AccountRateProtectionEnabled: syncGroup.AccountRateProtectionEnabled,
		AccountRatePauseThreshold:    syncGroup.AccountRatePauseThreshold, AccountRateResumeThreshold: syncGroup.AccountRateResumeThreshold,
		TargetRateAdjustmentEnabled: syncGroup.TargetGroupRateAdjustmentEnabled,
		TargetRateAverageThreshold:  syncGroup.TargetGroupRateAverageThreshold,
		TargetRateHighThreshold:     syncGroup.TargetGroupRateHighThreshold,
		TargetRateHighPercentage:    syncGroup.TargetGroupRateHighPercentage,
		TargetRateAdjustedValue:     syncGroup.TargetGroupRateAdjustedValue,
		TargetRateRestoreEnabled:    syncGroup.TargetGroupRateRestoreEnabled,
		TargetRateAdjustmentActive:  syncGroup.TargetGroupRateAdjustmentActive,
		TargetRateBaselineJSON:      syncGroup.TargetGroupRateBaselineJSON,
		TargetRateCooldownReady:     cooldownReady,
	}
	if groupState.ModelLimitsMode == "custom" {
		groupState.CustomModelLimits = normalizeModelLimits(syncGroup.ModelLimitsText)
	}
	accountStates := make([]rateScanDesiredAccount, 0, len(ordered))
	for position := range ordered {
		account := ordered[position]
		channel := channelsByID[account.SourceChannelID]
		groups := groupsByChannel[account.SourceChannelID]
		matched, sourceRatio := localSourceGroupState(&account, groups)
		state := rateScanDesiredAccount{
			ID: account.ID, Position: position, SourceChannelID: account.SourceChannelID,
			SourceGroupID: account.SourceGroupID, SourceGroupName: strings.TrimSpace(account.SourceGroupName),
			SourceGroupFound: matched, SourceRatio: sourceRatio, ProxyID: account.ProxyID,
			Concurrency: positiveOrDefault(account.Concurrency, 10), Weight: positiveOrDefault(account.Weight, 1),
			RateConvertMode: strings.TrimSpace(account.RateConvertMode), RateConvertValue: account.RateConvertValue,
			EffectiveRate: rateMultiplierForAccount(&account, groups, channel), Enabled: account.Enabled,
			SchedulingPolicy: normalizeSchedulingPolicy(account.SchedulingPolicy), TestEnabled: account.TestEnabled,
			TestModel: strings.TrimSpace(account.TestModel), ModelWhitelistJSON: normalizeStringArrayJSON(account.ModelWhitelistJSON),
		}
		if channel != nil {
			state.ChannelName = channel.Name
			state.ChannelSiteURL = channel.SiteURL
			state.ChannelAPIBaseURL = channel.APIBaseURL
			state.RechargeMultiplier = channel.RechargeMultiplier
			state.RechargeMultiplierMode = channel.RechargeMultiplierMode
		}
		accountStates = append(accountStates, state)
	}
	body, err := json.Marshal(struct {
		Group    rateScanDesiredGroup     `json:"group"`
		Accounts []rateScanDesiredAccount `json:"accounts"`
	}{Group: groupState, Accounts: accountStates})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return fmt.Sprintf("%x", sum), nil
}

func localSourceGroupState(account *storage.UpstreamSyncAccount, groups []connector.APIKeyGroup) (bool, float64) {
	name := strings.TrimSpace(account.SourceGroupName)
	for _, group := range groups {
		if (account.SourceGroupID != nil && group.ID != nil && *account.SourceGroupID == *group.ID) ||
			(name != "" && strings.EqualFold(name, group.Name)) {
			return true, group.Ratio
		}
	}
	return false, 0
}

func (s *Service) refreshRateScanDesiredHash(syncGroupID uint, now time.Time) {
	group, err := s.syncGroups.FindByID(syncGroupID)
	if err != nil {
		return
	}
	accounts, err := s.syncAccounts.ListBySyncGroupID(syncGroupID)
	if err != nil {
		return
	}
	hash, err := s.rateScanDesiredHash(group, accounts, now)
	if err != nil {
		if s.log != nil {
			s.log.Warn("refresh local desired hash after apply", "syncGroupID", syncGroupID, "err", err)
		}
		return
	}
	if err := s.syncGroups.UpdateRateScanDesiredHash(syncGroupID, hash); err != nil && s.log != nil {
		s.log.Warn("store local desired hash after apply", "syncGroupID", syncGroupID, "err", err)
	}
}

// syncGroupTouchesChannels 判断同步分组是否引用了任一变更源渠道
// （任一路由账号的源渠道倍率变了，整组都可能因倍率排序/优先级重排而需要 Apply）。
func syncGroupTouchesChannels(accounts []storage.UpstreamSyncAccount, changed map[uint]struct{}) bool {
	if len(changed) == 0 || len(accounts) == 0 {
		return false
	}
	for _, account := range accounts {
		if _, ok := changed[account.SourceChannelID]; ok {
			return true
		}
	}
	return false
}

// checkSourceGroup 校验源分组仍存在。scope 由 applyAccount 统一准备并贯穿全程。
func (s *Service) checkSourceGroup(ctx context.Context, scope connector.APIKeyScope, syncAccount *storage.UpstreamSyncAccount) ([]connector.APIKeyGroup, error) {
	sourceGroupName := strings.TrimSpace(syncAccount.SourceGroupName)
	if syncAccount.SourceGroupID == nil && sourceGroupName == "" {
		return nil, nil
	}
	groups, err := scope.ListAPIKeyGroups(ctx)
	if err != nil {
		return nil, err
	}
	if err := sourceGroupIdentityConflict(syncAccount.SourceGroupID, sourceGroupName, groups); err != nil {
		return groups, err
	}
	for _, g := range groups {
		if syncAccount.SourceGroupID != nil && g.ID != nil && *g.ID == *syncAccount.SourceGroupID {
			return groups, nil
		}
		if sourceGroupName != "" && strings.EqualFold(g.Name, sourceGroupName) {
			return groups, nil
		}
	}
	if sourceGroupName != "" {
		return groups, fmt.Errorf("source group missing: %s", sourceGroupName)
	}
	return groups, fmt.Errorf("source group missing: %d", *syncAccount.SourceGroupID)
}

func (s *Service) selectedTargetGroups(syncGroup *storage.UpstreamSyncGroup) ([]storage.UpstreamSyncTargetGroup, []storage.UpstreamSyncTargetGroup, []int64, error) {
	all, err := s.groups.ListByTarget(syncGroup.TargetID, true)
	if err != nil {
		return nil, nil, nil, err
	}
	ids, err := s.syncGroups.ParseTargetGroupIDs(syncGroup)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(ids) == 0 {
		return nil, nil, nil, errors.New("target group missing")
	}
	byID := make(map[uint]storage.UpstreamSyncTargetGroup, len(all))
	for _, g := range all {
		byID[g.ID] = g
	}
	selected := make([]storage.UpstreamSyncTargetGroup, 0, len(ids))
	remoteIDs := make([]int64, 0, len(ids))
	for _, id := range ids {
		g, ok := byID[id]
		if !ok || g.Status == "missing" {
			return all, selected, remoteIDs, fmt.Errorf("target group missing: %d", id)
		}
		selected = append(selected, g)
		remoteIDs = append(remoteIDs, g.RemoteGroupID)
	}
	return all, selected, remoteIDs, nil
}

// ensureSourceAPIKey 确保源渠道上存在同步用的 API Key。scope 由 applyAccount
// 统一准备并贯穿全程，本函数内的 2~4 次上游调用不再各自重建连接器与会话。
func (s *Service) ensureSourceAPIKey(ctx context.Context, scope connector.APIKeyScope, syncGroup *storage.UpstreamSyncGroup, syncAccount *storage.UpstreamSyncAccount, keyName string) (*connector.APIKey, string, error) {
	sourceChannel, err := s.channels.FindByID(syncAccount.SourceChannelID)
	if err != nil {
		return nil, "", err
	}
	unlimitedQuota := boolPtrIf(sourceChannel.Type == storage.ChannelTypeNewAPI)
	neverExpire := int64PtrIf(sourceChannel.Type == storage.ChannelTypeNewAPI, -1)
	var managedKeyID int64
	if mapped, err := s.managedAccounts.FindByAccountID(syncAccount.ID); err == nil && mapped != nil && mapped.SourceAPIKeyID > 0 {
		managedKeyID = mapped.SourceAPIKeyID
	}
	page, err := scope.ListAPIKeys(ctx, connector.APIKeyQuery{
		Page:     1,
		PageSize: 100,
		Search:   keyName,
	})
	if err != nil {
		return nil, "", err
	}
	var key *connector.APIKey
	if managedKeyID > 0 {
		key = findAPIKeyByID(page.Items, managedKeyID)
		if key != nil && strings.TrimSpace(key.Name) != strings.TrimSpace(keyName) {
			// 旧版按同步分组共用一把 Key；不能把这把旧 Key 改名后继续复用，
			// 否则同一源渠道的多个同步账号会反复改绑彼此的源分组。
			key = nil
		}
	}
	if key == nil {
		key = findAPIKeyByName(page.Items, keyName)
	}
	if key == nil {
		page, err = scope.ListAPIKeys(ctx, connector.APIKeyQuery{
			Page:     1,
			PageSize: 100,
		})
		if err != nil {
			return nil, "", err
		}
		if managedKeyID > 0 {
			key = findAPIKeyByID(page.Items, managedKeyID)
			if key != nil && strings.TrimSpace(key.Name) != strings.TrimSpace(keyName) {
				key = nil
			}
		}
		if key == nil {
			key = findAPIKeyByName(page.Items, keyName)
		}
	}
	if key != nil {
		name := keyName
		groupName := strings.TrimSpace(syncAccount.SourceGroupName)
		updateReq := connector.APIKeyUpdateRequest{
			Name:           &name,
			Group:          stringPtrOrNil(groupName),
			GroupID:        syncAccount.SourceGroupID,
			UnlimitedQuota: unlimitedQuota,
			ExpiredTime:    neverExpire,
		}
		if apiKeyNeedsUpdate(key, updateReq) {
			updated, err := scope.UpdateAPIKey(ctx, key.ID, updateReq)
			if err != nil {
				return nil, "", err
			}
			key = updated
		}
	} else {
		groupName := strings.TrimSpace(syncAccount.SourceGroupName)
		key, err = scope.CreateAPIKey(ctx, connector.APIKeyCreateRequest{
			Name:           keyName,
			Group:          groupName,
			GroupID:        syncAccount.SourceGroupID,
			UnlimitedQuota: unlimitedQuota,
			ExpiredTime:    neverExpire,
		})
		if err != nil {
			return nil, "", err
		}
	}
	secret, err := scope.RevealAPIKey(ctx, key.ID)
	if err != nil {
		return nil, "", err
	}
	return key, secret, nil
}

func apiKeyNeedsUpdate(key *connector.APIKey, req connector.APIKeyUpdateRequest) bool {
	if key == nil {
		return true
	}
	if req.Name != nil && strings.TrimSpace(key.Name) != strings.TrimSpace(*req.Name) {
		return true
	}
	if req.GroupID != nil {
		if key.GroupID == nil || *key.GroupID != *req.GroupID {
			return true
		}
	} else if req.Group != nil {
		currentGroup := strings.TrimSpace(key.GroupName)
		if currentGroup == "" {
			currentGroup = strings.TrimSpace(key.Group)
		}
		if currentGroup != strings.TrimSpace(*req.Group) {
			return true
		}
	}
	if req.UnlimitedQuota != nil && key.UnlimitedQuota != *req.UnlimitedQuota {
		return true
	}
	if req.ExpiredTime != nil && key.ExpiredTime != *req.ExpiredTime {
		return true
	}
	return false
}

func findAPIKeyByName(items []connector.APIKey, name string) *connector.APIKey {
	for i := range items {
		if strings.TrimSpace(items[i].Name) == name {
			return &items[i]
		}
	}
	return nil
}

func findAPIKeyByID(items []connector.APIKey, id int64) *connector.APIKey {
	for i := range items {
		if items[i].ID == id {
			return &items[i]
		}
	}
	return nil
}

func (s *Service) buildAdminAccount(syncGroup *storage.UpstreamSyncGroup, syncAccount *storage.UpstreamSyncAccount, ch *storage.Channel, apiKey string, remoteGroupIDs []int64, priority int, rateMultiplier float64) sub2api.AdminAccount {
	credentials := map[string]any{
		"api_key":  apiKey,
		"base_url": ch.SiteURL,
	}
	if syncGroup.PoolModeEnabled {
		credentials["pool_mode"] = true
		credentials["pool_mode_retry_count"] = syncGroup.PoolModeRetryCount
		credentials["pool_mode_retry_status_codes"] = parseIntList(syncGroup.PoolModeRetryStatusCodes)
	}
	if syncGroup.CustomErrorCodesEnabled {
		credentials["custom_error_codes_enabled"] = true
		credentials["custom_error_codes"] = parseIntList(syncGroup.CustomErrorCodes)
	}
	if syncGroup.ModelLimitsMode == "custom" {
		if mapping := modelMappingFromModels(splitList(syncGroup.ModelLimitsText)); len(mapping) > 0 {
			credentials["model_mapping"] = mapping
		}
	}
	return sub2api.AdminAccount{
		Platform:       syncGroup.Platform,
		Type:           "apikey",
		Status:         "active",
		Notes:          "",
		Credentials:    credentials,
		ProxyID:        syncAccount.ProxyID,
		Concurrency:    positiveOrDefault(syncAccount.Concurrency, 10),
		Priority:       priority,
		RateMultiplier: rateMultiplier,
		// Do not map the local sorting weight to Sub2API's load factor. Leaving
		// this nil makes the remote scheduler use Concurrency as its load basis.
		LoadFactor: nil,
		GroupIDs:   remoteGroupIDs,
	}
}

func priorityForSourceGroup(syncGroup *storage.UpstreamSyncGroup, syncAccount *storage.UpstreamSyncAccount, groups []connector.APIKeyGroup) int {
	ratios := make([]float64, 0, len(groups))
	seen := map[string]struct{}{}
	selectedRatio := 0.0
	sourceGroupName := strings.TrimSpace(syncAccount.SourceGroupName)
	for _, g := range groups {
		ratio := convertRate(g.Ratio, syncAccount.RateConvertMode, syncAccount.RateConvertValue)
		if (syncAccount.SourceGroupID != nil && g.ID != nil && *g.ID == *syncAccount.SourceGroupID) ||
			(sourceGroupName != "" && strings.EqualFold(g.Name, sourceGroupName)) {
			selectedRatio = ratio
		}
		key := strconv.FormatFloat(ratio, 'f', 8, 64)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		ratios = append(ratios, ratio)
	}
	sort.Float64s(ratios)
	if strings.EqualFold(syncGroup.RateSortDirection, "desc") {
		sort.Sort(sort.Reverse(sort.Float64Slice(ratios)))
	}
	rank := 0
	for i, ratio := range ratios {
		if ratio == selectedRatio {
			rank = i
			break
		}
	}
	return rank*1000 - syncAccount.Weight
}

func convertRate(v float64, mode string, customValue float64) float64 {
	return rateconvert.Convert(v, mode, customValue)
}

func rateMultiplierForAccount(syncAccount *storage.UpstreamSyncAccount, groups []connector.APIKeyGroup, ch *storage.Channel) float64 {
	if strings.TrimSpace(syncAccount.RateConvertMode) == "custom" {
		return syncAccount.RateConvertValue
	}
	sourceGroupName := strings.TrimSpace(syncAccount.SourceGroupName)
	if syncAccount.SourceGroupID == nil && sourceGroupName == "" {
		return convertRate(applyChannelRechargeMultiplier(1, ch), syncAccount.RateConvertMode, syncAccount.RateConvertValue)
	}
	for _, group := range groups {
		if (syncAccount.SourceGroupID != nil && group.ID != nil && *group.ID == *syncAccount.SourceGroupID) ||
			(sourceGroupName != "" && strings.EqualFold(group.Name, sourceGroupName)) {
			return convertRate(applyChannelRechargeMultiplier(group.Ratio, ch), syncAccount.RateConvertMode, syncAccount.RateConvertValue)
		}
	}
	return convertRate(applyChannelRechargeMultiplier(1, ch), syncAccount.RateConvertMode, syncAccount.RateConvertValue)
}

func applyChannelRechargeMultiplier(rate float64, ch *storage.Channel) float64 {
	if ch == nil {
		return rate
	}
	return connector.ApplyRechargeMultiplier(rate, ch.RechargeMultiplier, ch.RechargeMultiplierMode)
}

func managedObjectBaseName(syncGroup *storage.UpstreamSyncGroup, syncAccount *storage.UpstreamSyncAccount) string {
	return fmt.Sprintf("%s-账号%d", syncGroup.Name, syncAccount.Position+1)
}

func legacyManagedObjectName(syncGroup *storage.UpstreamSyncGroup, syncAccount *storage.UpstreamSyncAccount, ch *storage.Channel) string {
	base := managedObjectBaseName(syncGroup, syncAccount)
	channelName := strings.TrimSpace(ch.Name)
	if channelName == "" {
		return base
	}
	return fmt.Sprintf("%s [%s]", base, channelName)
}

// managedObjectName 是传给目标 Sub2API 的账号名。
// 名称不再暴露同步分组 ID，而是保留实际来源和当前生效倍率，便于在目标端直接识别账号用途。
func managedObjectName(syncAccount *storage.UpstreamSyncAccount, ch *storage.Channel, groups []connector.APIKeyGroup, rateMultiplier float64) string {
	accountName := "未知账号"
	if ch != nil {
		accountName = strings.TrimSpace(ch.Name)
	}
	if accountName == "" {
		accountName = fmt.Sprintf("渠道%d", syncAccount.SourceChannelID)
	}
	return fmt.Sprintf("同步-%s-%s-%s", accountName, managedSourceGroupName(syncAccount, groups), formatNumber(rateMultiplier))
}

func managedSourceGroupName(syncAccount *storage.UpstreamSyncAccount, groups []connector.APIKeyGroup) string {
	configuredName := strings.TrimSpace(syncAccount.SourceGroupName)
	for _, group := range groups {
		if syncAccount.SourceGroupID != nil && group.ID != nil && *group.ID == *syncAccount.SourceGroupID {
			if name := strings.TrimSpace(group.Name); name != "" {
				return name
			}
		}
		if configuredName != "" && strings.EqualFold(group.Name, configuredName) {
			if name := strings.TrimSpace(group.Name); name != "" {
				return name
			}
		}
	}
	if configuredName != "" {
		return configuredName
	}
	if syncAccount.SourceGroupID != nil {
		return fmt.Sprintf("分组%d", *syncAccount.SourceGroupID)
	}
	return "未绑定"
}

func managedObjectMatchName(name string) string {
	if idx := strings.Index(name, " ["); idx >= 0 {
		return name[:idx]
	}
	return name
}

func isManagedAccountName(syncGroup *storage.UpstreamSyncGroup, name string) bool {
	return isLegacyManagedAccountName(syncGroup, name) || strings.HasPrefix(strings.TrimSpace(name), "同步-")
}

func isLegacyManagedAccountName(syncGroup *storage.UpstreamSyncGroup, name string) bool {
	return strings.HasPrefix(managedObjectMatchName(name), syncGroup.Name+"-账号")
}

func managedAccountPosition(syncGroup *storage.UpstreamSyncGroup, name string) (int, bool) {
	base := managedObjectMatchName(name)
	prefix := syncGroup.Name + "-账号"
	if !strings.HasPrefix(base, prefix) {
		return 0, false
	}
	rest := strings.TrimPrefix(base, prefix)
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(rest[:end])
	if err != nil || n <= 0 {
		return 0, false
	}
	return n - 1, true
}

func sourceAPIKeyName(syncGroup *storage.UpstreamSyncGroup, syncAccount *storage.UpstreamSyncAccount) string {
	accountID := syncAccount.ID
	if accountID == 0 {
		accountID = uint(syncAccount.Position + 1)
	}
	return fmt.Sprintf("%s-account-%d", syncGroup.Name, accountID)
}

func isManagedSourceAPIKeyName(syncGroup *storage.UpstreamSyncGroup, name string) bool {
	name = strings.TrimSpace(name)
	return name == syncGroup.Name ||
		strings.HasPrefix(name, syncGroup.Name+"-account-") ||
		strings.HasPrefix(name, syncGroup.Name+"-账号")
}

func normalizeModelLimits(raw string) string {
	parts := splitList(raw)
	return strings.Join(parts, ",")
}

func normalizeModelLimitsMode(raw string) string {
	if strings.EqualFold(strings.TrimSpace(raw), "custom") {
		return "custom"
	}
	return "sync_upstream"
}

func selectSourceModelKey(items []connector.APIKey, managedKeyID int64, groupID *int64, groupName string) *connector.APIKey {
	if managedKeyID > 0 {
		for i := range items {
			if items[i].ID == managedKeyID && apiKeyUsableForModels(items[i]) && sourceAPIKeyMatchesGroup(items[i], groupID, groupName) {
				return &items[i]
			}
		}
	}
	for i := range items {
		if !apiKeyUsableForModels(items[i]) {
			continue
		}
		if sourceAPIKeyMatchesGroup(items[i], groupID, groupName) {
			return &items[i]
		}
	}
	if sourceModelGroupSpecified(groupID, groupName) {
		return nil
	}
	for i := range items {
		if apiKeyUsableForModels(items[i]) {
			return &items[i]
		}
	}
	return nil
}

func sourceModelGroupSpecified(groupID *int64, groupName string) bool {
	return groupID != nil || strings.TrimSpace(groupName) != ""
}

func sourceAPIKeyMatchesGroup(key connector.APIKey, groupID *int64, groupName string) bool {
	if !sourceModelGroupSpecified(groupID, groupName) {
		return true
	}
	if groupID != nil && key.GroupID != nil && *key.GroupID == *groupID {
		return true
	}
	name := strings.TrimSpace(groupName)
	return name != "" && (strings.EqualFold(strings.TrimSpace(key.GroupName), name) || strings.EqualFold(strings.TrimSpace(key.Group), name))
}

func apiKeyUsableForModels(key connector.APIKey) bool {
	switch strings.ToLower(strings.TrimSpace(key.Status)) {
	case "disabled", "inactive", "expired", "quota_exhausted":
		return false
	default:
		return true
	}
}

// gatewayModelHTTPClient 模型探测共享客户端：探测通常反复请求同一网关域名，
// 使用 connector 的共享 Transport 复用 TCP/TLS 连接（代理仍跟随环境变量，
// 与之前每次新建 client 走 http.DefaultTransport 的行为一致）。
var gatewayModelHTTPClient = &http.Client{
	Timeout:   20 * time.Second,
	Transport: connector.SharedTransport(false),
}

func fetchGatewayModels(ctx context.Context, baseURL, platform, apiKey string) ([]string, error) {
	endpoint := buildGatewayModelsURL(baseURL, platform)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	apiKey = strings.TrimSpace(apiKey)
	req.Header.Set("Accept", "application/json")
	setGatewayModelAuthHeaders(req, platform, apiKey)
	resp, err := gatewayModelHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, sourceModelsBodyLimit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > sourceModelsBodyLimit {
		return nil, errors.New("model list response is too large")
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("model list request failed with HTTP %d", resp.StatusCode)
	}
	models, err := decodeGatewayModels(body)
	if err != nil {
		return nil, err
	}
	if len(models) == 0 {
		return nil, errors.New("model list is empty")
	}
	return models, nil
}

func buildGatewayModelsURL(base, platform string) string {
	normalized := strings.TrimRight(strings.TrimSpace(base), "/")
	if strings.EqualFold(strings.TrimSpace(platform), "gemini") {
		if strings.HasSuffix(normalized, "/v1beta/models") {
			return normalized
		}
		if strings.HasSuffix(normalized, "/v1beta") {
			return normalized + "/models"
		}
		return normalized + "/v1beta/models"
	}
	if strings.HasSuffix(normalized, "/v1/models") {
		return normalized
	}
	if strings.HasSuffix(normalized, "/v1") {
		return normalized + "/models"
	}
	return normalized + "/v1/models"
}

func setGatewayModelAuthHeaders(req *http.Request, platform, apiKey string) {
	switch strings.ToLower(strings.TrimSpace(platform)) {
	case "gemini":
		req.Header.Set("x-goog-api-key", apiKey)
	case "anthropic", "antigravity":
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	default:
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
}

func decodeGatewayModels(body []byte) ([]string, error) {
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	return uniqueStrings(collectGatewayModelIDs(raw)), nil
}

func collectGatewayModelIDs(raw any) []string {
	switch value := raw.(type) {
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			out = append(out, collectGatewayModelIDs(item)...)
		}
		return out
	case map[string]any:
		out := []string(nil)
		if models, ok := value["models"]; ok {
			if modelMap, ok := models.(map[string]any); ok {
				for id := range modelMap {
					out = append(out, id)
				}
			} else {
				out = append(out, collectGatewayModelIDs(models)...)
			}
		}
		if data, ok := value["data"]; ok {
			out = append(out, collectGatewayModelIDs(data)...)
		}
		for _, key := range []string{"id", "name", "model"} {
			if text, ok := value[key].(string); ok {
				out = append(out, text)
				break
			}
		}
		return out
	case string:
		return []string{value}
	default:
		return nil
	}
}

func parseIntList(raw string) []int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []int{}
	}
	var list []int
	if err := json.Unmarshal([]byte(trimmed), &list); err == nil {
		return list
	}
	parts := splitList(raw)
	list = make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err == nil {
			list = append(list, n)
		}
	}
	return list
}

func modelMappingFromModels(models []string) map[string]string {
	out := make(map[string]string, len(models))
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		out[model] = model
	}
	return out
}

func filterModelsByWhitelist(models, whitelist []string) []string {
	allowed := make(map[string]struct{}, len(whitelist))
	for _, model := range uniqueStrings(whitelist) {
		allowed[model] = struct{}{}
	}
	out := make([]string, 0, len(models))
	for _, model := range uniqueStrings(models) {
		if _, ok := allowed[model]; ok {
			out = append(out, model)
		}
	}
	return out
}

func marshalStringArray(list []string) string {
	raw, _ := json.Marshal(uniqueStrings(list))
	return string(raw)
}

func parseStringArray(raw string) []string {
	var list []string
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &list); err == nil {
		return uniqueStrings(list)
	}
	return splitList(raw)
}

func normalizeStringArrayJSON(raw string) string {
	return marshalStringArray(parseStringArray(raw))
}

func uniqueStrings(list []string) []string {
	out := make([]string, 0, len(list))
	seen := map[string]struct{}{}
	for _, item := range list {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

func isHTTPNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "status 404")
}

func splitList(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r' || r == '\t'
	})
	out := make([]string, 0, len(fields))
	seen := map[string]struct{}{}
	for _, field := range fields {
		item := strings.TrimSpace(field)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

func accountItems(list []SyncAccountDTO) []storage.UpstreamSyncAccount {
	out := make([]storage.UpstreamSyncAccount, 0, len(list))
	for i, item := range list {
		mode := strings.TrimSpace(item.RateConvertMode)
		if mode == "" {
			mode = "raw"
		}
		value := item.RateConvertValue
		if mode != "custom" && value == 0 {
			value = 1
		}
		concurrency := item.Concurrency
		if concurrency <= 0 {
			concurrency = 10
		}
		weight := item.Weight
		if weight <= 0 {
			weight = 1
		}
		out = append(out, storage.UpstreamSyncAccount{
			ID:                 item.ID,
			Position:           i,
			SourceChannelID:    item.SourceChannelID,
			SourceGroupID:      item.SourceGroupID,
			SourceGroupName:    strings.TrimSpace(item.SourceGroupName),
			ProxyID:            item.ProxyID,
			Concurrency:        concurrency,
			Weight:             weight,
			RateConvertMode:    mode,
			RateConvertValue:   value,
			Enabled:            item.Enabled,
			SchedulingPolicy:   normalizeSchedulingPolicy(item.SchedulingPolicy),
			TestEnabled:        item.TestEnabled,
			TestModel:          strings.TrimSpace(item.TestModel),
			HealthCheckMode:    normalizeHealthCheckMode(item.HealthCheckMode),
			HealthTestModel:    strings.TrimSpace(item.HealthTestModel),
			ModelWhitelistJSON: marshalStringArray(item.ModelWhitelist),
		})
	}
	return out
}

func normalizeSchedulingPolicy(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), storage.UpstreamSyncSchedulingPaused) {
		return storage.UpstreamSyncSchedulingPaused
	}
	return storage.UpstreamSyncSchedulingAuto
}

func normalizeHealthCheckMode(value string) string {
	if strings.EqualFold(strings.TrimSpace(value), storage.UpstreamSyncHealthCheckDisabled) {
		return storage.UpstreamSyncHealthCheckDisabled
	}
	return storage.UpstreamSyncHealthCheckInherit
}

func marshalUintArray(list []uint) string {
	if len(list) == 0 {
		return "[]"
	}
	body, _ := json.Marshal(list)
	return string(body)
}

func parseJSONUintArray(raw string) []uint {
	var list []uint
	_ = json.Unmarshal([]byte(raw), &list)
	return list
}

func groupIDs(groups []storage.UpstreamSyncTargetGroup) []uint {
	out := make([]uint, 0, len(groups))
	for _, g := range groups {
		out = append(out, g.ID)
	}
	return out
}

func boolValue(value *bool, fallback bool) bool {
	if value == nil {
		return fallback
	}
	return *value
}

func sameUintSet(left, right []uint) bool {
	if len(left) != len(right) {
		return false
	}
	counts := make(map[uint]int, len(left))
	for _, value := range left {
		counts[value]++
	}
	for _, value := range right {
		counts[value]--
		if counts[value] < 0 {
			return false
		}
	}
	return true
}

func ptrBool(value bool) *bool {
	return &value
}

func positiveOrDefault(v, fallback int) int {
	if v <= 0 {
		return fallback
	}
	return v
}

func positiveFloatOrDefault(v, fallback float64) float64 {
	if v <= 0 {
		return fallback
	}
	return v
}

func (s *Service) appendLog(syncGroupID, targetID uint, action string, success bool, msg string) (*LogDTO, error) {
	item := &storage.UpstreamSyncLog{
		SyncGroupID: syncGroupID,
		TargetID:    targetID,
		Action:      action,
		Success:     success,
		Message:     msg,
	}
	if err := s.logs.Append(item); err != nil {
		return nil, err
	}
	return &LogDTO{
		ID:          item.ID,
		SyncGroupID: item.SyncGroupID,
		TargetID:    item.TargetID,
		Action:      item.Action,
		Success:     item.Success,
		Message:     item.Message,
		CreatedAt:   item.CreatedAt,
	}, nil
}

func (s *Service) toTargetDTO(item *storage.UpstreamSyncTarget) *TargetDTO {
	return &TargetDTO{
		ID:              item.ID,
		Name:            item.Name,
		BaseURL:         item.BaseURL,
		Enabled:         item.Enabled,
		LastCheckStatus: item.LastCheckStatus,
		LastCheckAt:     item.LastCheckAt,
		LastCheckError:  item.LastCheckError,
	}
}

func (s *Service) toGroupDTO(item *storage.UpstreamSyncTargetGroup) TargetGroupDTO {
	return TargetGroupDTO{
		ID:            item.ID,
		TargetID:      item.TargetID,
		RemoteGroupID: item.RemoteGroupID,
		Name:          item.Name,
		Platform:      item.Platform,
		Ratio:         item.Ratio,
		Status:        item.Status,
		Sort:          item.Sort,
		Description:   item.Description,
		LastSyncAt:    item.LastSyncAt,
	}
}

func (s *Service) toSyncGroupDTO(item *storage.UpstreamSyncGroup, ids []uint, accounts []storage.UpstreamSyncAccount) SyncGroupDTO {
	healthByAccount := s.healthStatesForAccounts(accounts)
	presentation := s.syncAccountPresentation(accounts)
	return s.toSyncGroupDTOWithHealthAndPresentation(item, ids, accounts, healthByAccount, presentation)
}

func (s *Service) toSyncGroupDTOWithHealth(item *storage.UpstreamSyncGroup, ids []uint, accounts []storage.UpstreamSyncAccount, healthByAccount map[uint]storage.UpstreamSyncAccountHealth) SyncGroupDTO {
	return s.toSyncGroupDTOWithHealthAndPresentation(item, ids, accounts, healthByAccount, s.syncAccountPresentation(accounts))
}

func (s *Service) toSyncGroupDTOWithHealthAndPresentation(
	item *storage.UpstreamSyncGroup,
	ids []uint,
	accounts []storage.UpstreamSyncAccount,
	healthByAccount map[uint]storage.UpstreamSyncAccountHealth,
	presentation syncAccountPresentation,
) SyncGroupDTO {
	return SyncGroupDTO{
		ID:                               item.ID,
		DisplayName:                      item.DisplayName,
		NameTemplate:                     item.NameTemplate,
		Name:                             item.Name,
		TargetID:                         item.TargetID,
		TargetGroupIDs:                   ids,
		Platform:                         item.Platform,
		ModelLimitsMode:                  normalizeModelLimitsMode(item.ModelLimitsMode),
		ModelLimits:                      item.ModelLimitsText,
		PoolModeEnabled:                  item.PoolModeEnabled,
		PoolModeRetryCount:               item.PoolModeRetryCount,
		PoolModeRetryStatusCodes:         item.PoolModeRetryStatusCodes,
		CustomErrorCodesEnabled:          item.CustomErrorCodesEnabled,
		CustomErrorCodes:                 item.CustomErrorCodes,
		RateSortDirection:                item.RateSortDirection,
		AccountRateProtectionEnabled:     item.AccountRateProtectionEnabled,
		AccountRatePauseThreshold:        item.AccountRatePauseThreshold,
		AccountRateResumeThreshold:       item.AccountRateResumeThreshold,
		HealthCheckEnabled:               item.HealthCheckEnabled,
		HealthFirstTokenThresholdMS:      item.HealthFirstTokenThresholdMS,
		HealthFailureThreshold:           item.HealthFailureThreshold,
		HealthRecoveryThreshold:          item.HealthRecoveryThreshold,
		HealthUseUpstreamStatus:          item.HealthUseUpstreamStatus,
		HealthUpstreamStatusMaxAgeSecond: item.HealthUpstreamStatusMaxAgeSecond,
		TargetGroupRateAdjustmentEnabled: item.TargetGroupRateAdjustmentEnabled,
		TargetGroupRateAverageThreshold:  item.TargetGroupRateAverageThreshold,
		TargetGroupRateHighThreshold:     item.TargetGroupRateHighThreshold,
		TargetGroupRateHighPercentage:    item.TargetGroupRateHighPercentage,
		TargetGroupRateAdjustedValue:     item.TargetGroupRateAdjustedValue,
		TargetGroupRateRestoreEnabled:    item.TargetGroupRateRestoreEnabled,
		TargetGroupRateCooldownMinutes:   item.TargetGroupRateCooldownMinutes,
		TargetGroupRateAdjustmentActive:  item.TargetGroupRateAdjustmentActive,
		TargetGroupRateLastChangedAt:     item.TargetGroupRateLastChangedAt,
		Accounts:                         accountDTOs(accounts, healthByAccount, presentation),
		Enabled:                          ptrBool(item.Enabled),
		ApplyStatus:                      item.ApplyStatus,
		ApplyError:                       item.ApplyError,
		LastAppliedAt:                    item.LastAppliedAt,
	}
}

func (s *Service) syncGroupDTOByItem(item *storage.UpstreamSyncGroup) *SyncGroupDTO {
	ids, _ := s.syncGroups.ParseTargetGroupIDs(item)
	accounts, _ := s.syncAccounts.ListBySyncGroupID(item.ID)
	dto := s.toSyncGroupDTO(item, ids, accounts)
	return &dto
}

type syncAccountPresentation struct {
	channelsByID    map[uint]*storage.Channel
	groupsByChannel map[uint][]connector.APIKeyGroup
}

func (s *Service) syncAccountPresentationForAccountGroups(accountsByGroup map[uint][]storage.UpstreamSyncAccount) syncAccountPresentation {
	accounts := make([]storage.UpstreamSyncAccount, 0)
	for _, groupAccounts := range accountsByGroup {
		accounts = append(accounts, groupAccounts...)
	}
	return s.syncAccountPresentation(accounts)
}

func (s *Service) syncAccountPresentation(accounts []storage.UpstreamSyncAccount) syncAccountPresentation {
	presentation := syncAccountPresentation{
		channelsByID:    make(map[uint]*storage.Channel),
		groupsByChannel: make(map[uint][]connector.APIKeyGroup),
	}
	channelIDs := make([]uint, 0, len(accounts))
	seen := make(map[uint]struct{}, len(accounts))
	for _, account := range accounts {
		if account.SourceChannelID == 0 {
			continue
		}
		if _, exists := seen[account.SourceChannelID]; exists {
			continue
		}
		seen[account.SourceChannelID] = struct{}{}
		channelIDs = append(channelIDs, account.SourceChannelID)
	}
	if len(channelIDs) == 0 {
		return presentation
	}
	if s.channels != nil {
		if channels, err := s.channels.ListByIDs(channelIDs); err == nil {
			for i := range channels {
				channel := channels[i]
				presentation.channelsByID[channel.ID] = &channel
			}
		} else if s.log != nil {
			s.log.Warn("load channels for sync account presentation", "err", err)
		}
	}
	if s.rates != nil {
		if snapshots, err := s.rates.ListByChannels(channelIDs); err == nil {
			for _, snapshot := range snapshots {
				presentation.groupsByChannel[snapshot.ChannelID] = append(presentation.groupsByChannel[snapshot.ChannelID], connector.APIKeyGroup{
					ID: snapshot.RemoteGroupID, Name: snapshot.ModelName, Description: snapshot.Description, Ratio: snapshot.Ratio,
				})
			}
		} else if s.log != nil {
			s.log.Warn("load rate snapshots for sync account presentation", "err", err)
		}
	}
	return presentation
}

func accountDTOs(list []storage.UpstreamSyncAccount, healthByAccount map[uint]storage.UpstreamSyncAccountHealth, presentation syncAccountPresentation) []SyncAccountDTO {
	out := make([]SyncAccountDTO, 0, len(list))
	for _, item := range list {
		var health *SyncAccountHealthDTO
		if state, ok := healthByAccount[item.ID]; ok {
			health = toSyncAccountHealthDTO(state)
		}
		out = append(out, SyncAccountDTO{
			ID:                      item.ID,
			SourceChannelID:         item.SourceChannelID,
			SourceChannelName:       syncAccountChannelDisplayName(item.SourceChannelID, presentation.channelsByID[item.SourceChannelID]),
			SourceGroupID:           item.SourceGroupID,
			SourceGroupName:         item.SourceGroupName,
			SourceGroupDisplayName:  syncAccountSourceGroupDisplayName(&item, presentation.groupsByChannel[item.SourceChannelID]),
			EffectiveRateMultiplier: rateMultiplierForAccount(&item, presentation.groupsByChannel[item.SourceChannelID], presentation.channelsByID[item.SourceChannelID]),
			ProxyID:                 item.ProxyID,
			Concurrency:             item.Concurrency,
			Weight:                  item.Weight,
			RateConvertMode:         item.RateConvertMode,
			RateConvertValue:        item.RateConvertValue,
			Enabled:                 item.Enabled,
			SchedulingPolicy:        normalizeSchedulingPolicy(item.SchedulingPolicy),
			TestEnabled:             item.TestEnabled,
			TestModel:               item.TestModel,
			HealthCheckMode:         normalizeHealthCheckMode(item.HealthCheckMode),
			HealthTestModel:         item.HealthTestModel,
			Health:                  health,
			ModelWhitelist:          parseStringArray(item.ModelWhitelistJSON),
		})
	}
	return out
}

func syncAccountChannelDisplayName(channelID uint, channel *storage.Channel) string {
	if channel != nil && strings.TrimSpace(channel.Name) != "" {
		return strings.TrimSpace(channel.Name)
	}
	if channelID == 0 {
		return "未绑定渠道"
	}
	return fmt.Sprintf("渠道 %d", channelID)
}

func syncAccountSourceGroupDisplayName(account *storage.UpstreamSyncAccount, groups []connector.APIKeyGroup) string {
	if account == nil {
		return "未绑定分组"
	}
	return managedSourceGroupName(account, groups)
}

func (s *Service) healthStatesForAccountGroups(accountsByGroup map[uint][]storage.UpstreamSyncAccount) map[uint]storage.UpstreamSyncAccountHealth {
	ids := make([]uint, 0)
	for _, accounts := range accountsByGroup {
		for _, account := range accounts {
			ids = append(ids, account.ID)
		}
	}
	if s.health == nil {
		return map[uint]storage.UpstreamSyncAccountHealth{}
	}
	states, err := s.health.ListStatesBySyncAccountIDs(ids)
	if err != nil {
		return map[uint]storage.UpstreamSyncAccountHealth{}
	}
	return states
}

func (s *Service) healthStatesForAccounts(accounts []storage.UpstreamSyncAccount) map[uint]storage.UpstreamSyncAccountHealth {
	return s.healthStatesForAccountGroups(map[uint][]storage.UpstreamSyncAccount{0: accounts})
}

func toSyncAccountHealthDTO(state storage.UpstreamSyncAccountHealth) *SyncAccountHealthDTO {
	return &SyncAccountHealthDTO{
		Status:                  state.Status,
		Paused:                  state.Paused,
		FailureStreak:           state.FailureStreak,
		SuccessStreak:           state.SuccessStreak,
		LastCheckedAt:           state.LastCheckedAt,
		LastHealthyAt:           state.LastHealthyAt,
		LastModel:               state.LastModel,
		LastFirstTokenLatencyMS: state.LastFirstTokenLatencyMS,
		LastTotalLatencyMS:      state.LastTotalLatencyMS,
		LastCheckSource:         state.LastCheckSource,
		LastUpstreamMonitorName: state.LastUpstreamMonitorName,
		LastUpstreamCheckedAt:   state.LastUpstreamCheckedAt,
		LastError:               state.LastError,
		SchedulingPending:       state.SchedulingPending,
		LastSchedulingError:     state.LastSchedulingError,
	}
}

func renderSyncGroupName(tpl string, syncGroupID uint, channelID uint, sourceGroupID int64) string {
	out := strings.ReplaceAll(tpl, "{同步分组ID}", strconv.FormatUint(uint64(syncGroupID), 10))
	out = strings.ReplaceAll(out, "{渠道ID}", strconv.FormatUint(uint64(channelID), 10))
	out = strings.ReplaceAll(out, "{源分组ID}", strconv.FormatInt(sourceGroupID, 10))
	return strings.TrimSpace(out)
}

func stringPtrOrNil(value string) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

func boolPtrIf(value bool) *bool {
	if !value {
		return nil
	}
	return &value
}

func int64PtrIf(ok bool, value int64) *int64 {
	if !ok {
		return nil
	}
	return &value
}

func ptrTime(t time.Time) *time.Time { return &t }
