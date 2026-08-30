package syncer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/bejix/upstream-ops/backend/connector"
	"github.com/bejix/upstream-ops/backend/connector/sub2api"
	"github.com/bejix/upstream-ops/backend/storage"
	"gorm.io/gorm"
)

const (
	healthProbeTotalTimeoutFloor      = 45 * time.Second
	healthUpstreamStatusReadTimeout   = 45 * time.Second
	healthUpstreamStatusDefaultMaxAge = 5 * time.Minute
)

type healthProbeJob struct {
	group       storage.UpstreamSyncGroup
	account     storage.UpstreamSyncAccount
	target      storage.UpstreamSyncTarget
	managed     storage.UpstreamSyncManagedAccount
	adminTarget sub2api.AdminTarget
}

// upstreamMonitorStatusReader 是 channel.Service 暴露的可选只读能力。这里故意
// 不把它并入 channelSvc：健康检查在不支持状态页的渠道上必须自然回退到真实探测。
type upstreamMonitorStatusReader interface {
	GetUpstreamMonitors(ctx context.Context, channelID uint) (*connector.UpstreamMonitorInfo, error)
}

type healthLinkedMonitor struct {
	monitorItemID int64
	rate          storage.RateSnapshot
}

type healthMonitorRead struct {
	done chan struct{}
	info *connector.UpstreamMonitorInfo
	err  error
}

// healthUpstreamStatusCache 在一次后台健康检查中按源渠道合并读取状态页，避免
// 同一渠道下多个同步账号重复请求 /channel-monitors。缓存只存本轮内存，不把可能
// 已过期的结果跨周期复用。
type healthUpstreamStatusCache struct {
	reader         upstreamMonitorStatusReader
	linksByChannel map[uint][]healthLinkedMonitor
	mu             sync.Mutex
	readsByChannel map[uint]*healthMonitorRead
}

type healthObservation struct {
	model               string
	firstTokenMS        *int
	totalLatencyMS      *int
	passed              bool
	err                 error
	checkSource         string
	upstreamMonitorName string
	upstreamCheckedAt   *time.Time
	startedAt           time.Time
	finishedAt          time.Time
}

// RunHealthChecks 探测所有启用了健康保护、且已完成远端同步的账号。调度器本身
// 已防重入；这里额外串行化手动与后台探测，避免同一账号同时被两次测试和调度更新覆盖。
func (s *Service) RunHealthChecks(ctx context.Context, workers int) {
	if s.health == nil || !s.healthMu.TryLock() {
		return
	}
	defer s.healthMu.Unlock()

	jobs, err := s.healthProbeJobs(ctx)
	if err != nil {
		if s.log != nil {
			s.log.Warn("build sync account health probe jobs", "err", err)
		}
		return
	}
	if len(jobs) == 0 {
		return
	}
	statusCache := s.newHealthUpstreamStatusCache(jobs)

	workers = positiveOrDefault(workers, 1)
	if workers > len(jobs) {
		workers = len(jobs)
	}
	queue := make(chan healthProbeJob)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range queue {
				if _, err := s.probeManagedSyncAccountWithStatusCache(ctx, job, "scheduled", true, statusCache); err != nil && s.log != nil {
					s.log.Warn("sync account health probe failed", "syncGroupID", job.group.ID, "syncAccountID", job.account.ID, "err", err)
				}
			}
		}()
	}
enqueue:
	for _, job := range jobs {
		select {
		case <-ctx.Done():
			break enqueue
		case queue <- job:
		}
	}
	close(queue)
	wg.Wait()
}

// CheckSyncAccountHealth 供管理端手动立即探测。即使分组健康保护暂时关闭，也会记录
// 本次结果；只有保护实际启用时才会依据结果修改远端 schedulable。
func (s *Service) CheckSyncAccountHealth(ctx context.Context, syncGroupID, syncAccountID uint) (*SyncAccountHealthDTO, error) {
	if s.health == nil {
		return nil, errors.New("健康保护存储未初始化")
	}
	if !s.healthMu.TryLock() {
		return nil, errors.New("健康探测正在执行，请稍后重试")
	}
	defer s.healthMu.Unlock()

	group, err := s.syncGroups.FindByID(syncGroupID)
	if err != nil {
		return nil, err
	}
	account, err := s.findSyncAccount(syncGroupID, syncAccountID)
	if err != nil {
		return nil, err
	}
	target, err := s.targets.FindByID(group.TargetID)
	if err != nil {
		return nil, err
	}
	if !target.Enabled {
		return nil, errors.New("目标 Sub2API 已禁用")
	}
	managed, err := s.managedAccounts.FindByAccountID(account.ID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, errors.New("账号尚未同步到目标 Sub2API，无法探测")
		}
		return nil, err
	}
	adminTarget, err := s.healthAdminTarget(target)
	if err != nil {
		return nil, err
	}
	state, err := s.probeManagedSyncAccount(ctx, healthProbeJob{
		group:       *group,
		account:     *account,
		target:      *target,
		managed:     *managed,
		adminTarget: adminTarget,
	}, "manual", isHealthProtectionEnabled(group, account))
	if err != nil {
		return nil, err
	}
	return toSyncAccountHealthDTO(*state), nil
}

func (s *Service) healthProbeJobs(ctx context.Context) ([]healthProbeJob, error) {
	groups, err := s.syncGroups.List()
	if err != nil {
		return nil, err
	}
	jobs := make([]healthProbeJob, 0)
	for _, group := range groups {
		if !group.Enabled || !group.HealthCheckEnabled {
			continue
		}
		target, err := s.targets.FindByID(group.TargetID)
		if err != nil {
			s.appendHealthSetupLog(group.ID, group.TargetID, "健康探测跳过：目标 Sub2API 不存在："+err.Error())
			continue
		}
		if !target.Enabled {
			continue
		}
		adminTarget, err := s.healthAdminTarget(target)
		if err != nil {
			s.appendHealthSetupLog(group.ID, target.ID, "健康探测跳过：无法读取目标鉴权："+err.Error())
			continue
		}
		accounts, err := s.syncAccounts.ListBySyncGroupID(group.ID)
		if err != nil {
			return nil, err
		}
		for _, account := range accounts {
			if !account.Enabled || !isHealthProtectionEnabled(&group, &account) {
				continue
			}
			managed, err := s.managedAccounts.FindByAccountID(account.ID)
			if err != nil {
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					s.appendHealthSetupLog(group.ID, target.ID, fmt.Sprintf("账号%d健康探测跳过：读取远端映射失败：%v", account.Position+1, err))
				}
				continue
			}
			jobs = append(jobs, healthProbeJob{
				group:       group,
				account:     account,
				target:      *target,
				managed:     *managed,
				adminTarget: adminTarget,
			})
		}
	}
	return jobs, nil
}

func (s *Service) healthAdminTarget(target *storage.UpstreamSyncTarget) (sub2api.AdminTarget, error) {
	if target == nil {
		return sub2api.AdminTarget{}, errors.New("target is nil")
	}
	if s.cipher == nil {
		return sub2api.AdminTarget{}, errors.New("cipher is nil")
	}
	apiKey, err := s.cipher.Decrypt(target.AdminAPIKeyCipher)
	if err != nil {
		return sub2api.AdminTarget{}, err
	}
	return sub2api.AdminTarget{BaseURL: target.BaseURL, APIKey: apiKey}, nil
}

func (s *Service) findSyncAccount(syncGroupID, accountID uint) (*storage.UpstreamSyncAccount, error) {
	accounts, err := s.syncAccounts.ListBySyncGroupID(syncGroupID)
	if err != nil {
		return nil, err
	}
	for i := range accounts {
		if accounts[i].ID == accountID {
			return &accounts[i], nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}

func (s *Service) probeManagedSyncAccount(ctx context.Context, job healthProbeJob, origin string, enforceScheduling bool) (*storage.UpstreamSyncAccountHealth, error) {
	return s.probeManagedSyncAccountWithStatusCache(ctx, job, origin, enforceScheduling, nil)
}

// probeManagedSyncAccountWithStatusCache 在定时任务中优先使用已经由源 Sub2API
// 采集完成的状态。手动“立即检测”始终传 nil，因此仍会发起一次真实模型探测。
func (s *Service) probeManagedSyncAccountWithStatusCache(
	ctx context.Context,
	job healthProbeJob,
	origin string,
	enforceScheduling bool,
	statusCache *healthUpstreamStatusCache,
) (*storage.UpstreamSyncAccountHealth, error) {
	if s.health == nil {
		return nil, errors.New("健康保护存储未初始化")
	}
	group := job.group
	normalizeSyncGroupHealthPolicy(&group)
	if origin == "scheduled" && statusCache != nil && group.HealthUseUpstreamStatus {
		startedAt := time.Now()
		if observation, ok := statusCache.observation(ctx, &group, &job.account); ok {
			observation.startedAt = startedAt
			observation.finishedAt = time.Now()
			return s.recordHealthObservation(ctx, job, origin, enforceScheduling, nil, observation)
		}
	}

	threshold := time.Duration(group.HealthFirstTokenThresholdMS) * time.Millisecond
	totalTimeout := healthProbeTotalTimeoutFloor
	if candidate := threshold + 30*time.Second; candidate > totalTimeout {
		totalTimeout = candidate
	}
	probeCtx, cancel := context.WithTimeout(ctx, totalTimeout)
	defer cancel()

	startedAt := time.Now()
	client := sub2api.NewAdminClient()
	model, modelErr := s.healthProbeModel(probeCtx, client, job.adminTarget, job.managed.TargetAccountID, &job.account)
	var result *sub2api.AdminAccountTestResult
	var probeErr error
	if modelErr != nil {
		probeErr = modelErr
	} else {
		result, probeErr = client.ProbeAccount(probeCtx, job.adminTarget, job.managed.TargetAccountID, model, threshold)
	}
	finishedAt := time.Now()

	firstTokenMS, totalLatencyMS := probeDurations(result, startedAt, finishedAt)
	if model == "" && result != nil {
		model = strings.TrimSpace(result.Model)
	}
	passed := probeErr == nil && firstTokenMS != nil && *firstTokenMS <= group.HealthFirstTokenThresholdMS
	if probeErr == nil && firstTokenMS == nil {
		probeErr = errors.New("测试未返回首个内容片段")
	}
	if probeErr == nil && firstTokenMS != nil && *firstTokenMS > group.HealthFirstTokenThresholdMS {
		probeErr = fmt.Errorf("首字延迟 %dms 超过阈值 %dms", *firstTokenMS, group.HealthFirstTokenThresholdMS)
	}
	passed = probeErr == nil
	return s.recordHealthObservation(ctx, job, origin, enforceScheduling, client, healthObservation{
		model:          strings.TrimSpace(model),
		firstTokenMS:   firstTokenMS,
		totalLatencyMS: totalLatencyMS,
		passed:         passed,
		err:            probeErr,
		checkSource:    "real_probe",
		startedAt:      startedAt,
		finishedAt:     finishedAt,
	})
}

// recordHealthObservation 统一处理真实探测和上游状态页结果的迟滞、调度变更与审计。
// 这样两种来源的调度语义完全一致，前端则通过 provenance 字段区分延迟含义。
func (s *Service) recordHealthObservation(
	ctx context.Context,
	job healthProbeJob,
	origin string,
	enforceScheduling bool,
	client *sub2api.AdminClient,
	observation healthObservation,
) (*storage.UpstreamSyncAccountHealth, error) {
	group := job.group
	normalizeSyncGroupHealthPolicy(&group)
	finishedAt := observation.finishedAt
	if finishedAt.IsZero() {
		finishedAt = time.Now()
	}
	startedAt := observation.startedAt
	if startedAt.IsZero() {
		startedAt = finishedAt
	}
	passed := observation.passed && observation.err == nil

	state := s.currentHealthState(job.account.ID, job.group.ID)
	wasPaused := state.Paused
	if passed {
		state.Status = storage.UpstreamSyncHealthHealthy
		state.FailureStreak = 0
		state.SuccessStreak++
		state.LastHealthyAt = ptrTime(finishedAt)
		state.LastError = ""
		if enforceScheduling && state.Paused && state.SuccessStreak >= group.HealthRecoveryThreshold {
			state.Paused = false
		}
	} else {
		state.Status = storage.UpstreamSyncHealthUnhealthy
		state.SuccessStreak = 0
		state.FailureStreak++
		state.LastError = healthErrorText(observation.err)
		if enforceScheduling && !state.Paused && state.FailureStreak >= group.HealthFailureThreshold {
			state.Paused = true
		}
	}
	state.LastCheckedAt = ptrTime(finishedAt)
	state.LastModel = strings.TrimSpace(observation.model)
	state.LastFirstTokenLatencyMS = observation.firstTokenMS
	state.LastTotalLatencyMS = observation.totalLatencyMS
	state.LastCheckSource = strings.TrimSpace(observation.checkSource)
	state.LastUpstreamMonitorName = strings.TrimSpace(observation.upstreamMonitorName)
	state.LastUpstreamCheckedAt = observation.upstreamCheckedAt

	schedulingChanged := false
	if enforceScheduling && (wasPaused != state.Paused || state.SchedulingPending) {
		if client == nil {
			client = sub2api.NewAdminClient()
		}
		rate := s.currentRateForHealthAccount(&job.account)
		// 从健康暂停恢复时，保守地认为远端仍处于不可调度状态，交给倍率迟滞规则决定是否恢复。
		currentSchedulable := !wasPaused
		if !state.Paused {
			currentSchedulable = false
		}
		desired, reason := desiredAccountSchedulable(&group, &job.account, rate, currentSchedulable, managedAccountTestOutcome{}, state.Paused)
		if _, err := client.SetAccountSchedulable(ctx, job.adminTarget, job.managed.TargetAccountID, desired); err != nil {
			state.SchedulingPending = true
			state.LastSchedulingError = err.Error()
			if s.log != nil {
				s.log.Warn("set health-protected account schedulable", "syncGroupID", group.ID, "syncAccountID", job.account.ID, "desired", desired, "reason", reason, "err", err)
			}
		} else {
			state.SchedulingPending = false
			state.LastSchedulingError = ""
			schedulingChanged = true
		}
	}
	if err := s.health.UpsertState(state); err != nil {
		return nil, err
	}
	if err := s.health.AppendLog(&storage.UpstreamSyncHealthLog{
		SyncGroupID:         job.group.ID,
		SyncAccountID:       job.account.ID,
		TargetID:            job.target.ID,
		TargetAccountID:     job.managed.TargetAccountID,
		Model:               strings.TrimSpace(observation.model),
		CheckSource:         strings.TrimSpace(observation.checkSource),
		UpstreamMonitorName: strings.TrimSpace(observation.upstreamMonitorName),
		UpstreamCheckedAt:   observation.upstreamCheckedAt,
		Success:             passed,
		FirstTokenMS:        observation.firstTokenMS,
		TotalLatencyMS:      observation.totalLatencyMS,
		ErrorMessage:        healthErrorText(observation.err),
		SchedulingChanged:   schedulingChanged,
		StartedAt:           startedAt,
		FinishedAt:          finishedAt,
	}); err != nil && s.log != nil {
		s.log.Warn("append sync health log", "syncGroupID", job.group.ID, "syncAccountID", job.account.ID, "err", err)
	}
	s.appendHealthProbeSummary(job, origin, state, passed, observation.firstTokenMS, observation.totalLatencyMS, schedulingChanged)
	return state, nil
}

func (s *Service) newHealthUpstreamStatusCache(jobs []healthProbeJob) *healthUpstreamStatusCache {
	reader, ok := s.channelSvc.(upstreamMonitorStatusReader)
	if !ok || reader == nil || s.monitorRateLinks == nil || s.rates == nil {
		return nil
	}
	channelIDs := make([]uint, 0)
	seen := make(map[uint]struct{})
	for _, job := range jobs {
		if !job.group.HealthUseUpstreamStatus || job.account.SourceChannelID == 0 {
			continue
		}
		if _, exists := seen[job.account.SourceChannelID]; exists {
			continue
		}
		seen[job.account.SourceChannelID] = struct{}{}
		channelIDs = append(channelIDs, job.account.SourceChannelID)
	}
	if len(channelIDs) == 0 {
		return nil
	}
	links, err := s.monitorRateLinks.ListByChannels(channelIDs)
	if err != nil {
		if s.log != nil {
			s.log.Warn("load upstream monitor links for health checks", "err", err)
		}
		return nil
	}
	snapshots, err := s.rates.ListByChannels(channelIDs)
	if err != nil {
		if s.log != nil {
			s.log.Warn("load rate snapshots for upstream health checks", "err", err)
		}
		return nil
	}
	ratesByID := make(map[uint]storage.RateSnapshot, len(snapshots))
	for _, snapshot := range snapshots {
		ratesByID[snapshot.ID] = snapshot
	}
	linksByChannel := make(map[uint][]healthLinkedMonitor)
	for _, link := range links {
		rate, exists := ratesByID[link.RateSnapshotID]
		if !exists || rate.ChannelID != link.ChannelID {
			continue
		}
		linksByChannel[link.ChannelID] = append(linksByChannel[link.ChannelID], healthLinkedMonitor{
			monitorItemID: link.MonitorItemID,
			rate:          rate,
		})
	}
	if len(linksByChannel) == 0 {
		return nil
	}
	return &healthUpstreamStatusCache{
		reader:         reader,
		linksByChannel: linksByChannel,
		readsByChannel: make(map[uint]*healthMonitorRead),
	}
}

func (c *healthUpstreamStatusCache) observation(ctx context.Context, group *storage.UpstreamSyncGroup, account *storage.UpstreamSyncAccount) (healthObservation, bool) {
	if c == nil || group == nil || account == nil || !group.HealthUseUpstreamStatus {
		return healthObservation{}, false
	}
	links := c.linksByChannel[account.SourceChannelID]
	if len(links) == 0 {
		return healthObservation{}, false
	}
	info, err := c.read(ctx, account.SourceChannelID)
	if err != nil || info == nil {
		return healthObservation{}, false
	}
	maxAge := time.Duration(group.HealthUpstreamStatusMaxAgeSecond) * time.Second
	if maxAge <= 0 {
		maxAge = healthUpstreamStatusDefaultMaxAge
	}
	now := time.Now()
	var best healthObservation
	found := false
	for _, link := range links {
		if !rateSnapshotMatchesSyncAccount(link.rate, account) {
			continue
		}
		for _, monitor := range info.Items {
			if monitor.ID != link.monitorItemID {
				continue
			}
			point, exists := latestUpstreamMonitorPoint(monitor)
			if !exists || point.CheckedAt.IsZero() {
				continue
			}
			age := now.Sub(point.CheckedAt)
			if age > maxAge || age < -time.Minute {
				continue
			}
			observation, confident := healthObservationFromUpstreamMonitor(monitor, point, group.HealthFirstTokenThresholdMS)
			if !confident {
				continue
			}
			if !found || observation.upstreamCheckedAt.After(*best.upstreamCheckedAt) {
				best = observation
				found = true
			}
		}
	}
	return best, found
}

func (c *healthUpstreamStatusCache) read(ctx context.Context, channelID uint) (*connector.UpstreamMonitorInfo, error) {
	c.mu.Lock()
	entry, exists := c.readsByChannel[channelID]
	if !exists {
		entry = &healthMonitorRead{done: make(chan struct{})}
		c.readsByChannel[channelID] = entry
	}
	c.mu.Unlock()
	if !exists {
		readCtx, cancel := context.WithTimeout(ctx, healthUpstreamStatusReadTimeout)
		entry.info, entry.err = c.reader.GetUpstreamMonitors(readCtx, channelID)
		cancel()
		close(entry.done)
	} else {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-entry.done:
		}
	}
	return entry.info, entry.err
}

func rateSnapshotMatchesSyncAccount(rate storage.RateSnapshot, account *storage.UpstreamSyncAccount) bool {
	if account == nil {
		return false
	}
	if account.SourceGroupID != nil {
		return rate.RemoteGroupID != nil && *rate.RemoteGroupID == *account.SourceGroupID
	}
	name := strings.TrimSpace(account.SourceGroupName)
	return name != "" && strings.EqualFold(name, strings.TrimSpace(rate.ModelName))
}

func latestUpstreamMonitorPoint(monitor connector.UpstreamMonitor) (connector.UpstreamMonitorTimelinePoint, bool) {
	var latest connector.UpstreamMonitorTimelinePoint
	found := false
	for _, point := range monitor.Timeline {
		if point.CheckedAt.IsZero() || (found && !point.CheckedAt.After(latest.CheckedAt)) {
			continue
		}
		latest = point
		found = true
	}
	return latest, found
}

func healthObservationFromUpstreamMonitor(monitor connector.UpstreamMonitor, point connector.UpstreamMonitorTimelinePoint, thresholdMS int) (healthObservation, bool) {
	checkedAt := point.CheckedAt
	model := strings.TrimSpace(monitor.PrimaryModel)
	if model == "" {
		model = strings.TrimSpace(monitor.Name)
	}
	base := healthObservation{
		model:               model,
		firstTokenMS:        point.LatencyMs,
		checkSource:         "upstream_status",
		upstreamMonitorName: strings.TrimSpace(monitor.Name),
		upstreamCheckedAt:   &checkedAt,
	}
	switch strings.ToLower(strings.TrimSpace(point.Status)) {
	case "operational", "success", "healthy", "ok", "available", "up":
		if point.LatencyMs == nil || *point.LatencyMs < 0 {
			return healthObservation{}, false
		}
		if thresholdMS > 0 && *point.LatencyMs > thresholdMS {
			base.err = fmt.Errorf("上游状态延迟 %dms 超过阈值 %dms", *point.LatencyMs, thresholdMS)
			return base, true
		}
		base.passed = true
		return base, true
	case "failed", "failure", "error", "down", "unhealthy", "offline":
		base.err = fmt.Errorf("上游状态异常：%s", strings.TrimSpace(point.Status))
		return base, true
	default:
		return healthObservation{}, false
	}
}

func (s *Service) healthProbeModel(ctx context.Context, client *sub2api.AdminClient, target sub2api.AdminTarget, targetAccountID int64, account *storage.UpstreamSyncAccount) (string, error) {
	if model := strings.TrimSpace(account.HealthTestModel); model != "" {
		return model, nil
	}
	models, err := client.ListAccountModels(ctx, target, targetAccountID)
	if err != nil {
		return "", fmt.Errorf("读取目标账号模型失败：%w", err)
	}
	if len(models) == 0 {
		return "", errors.New("目标账号没有可探测模型")
	}
	return strings.TrimSpace(models[0]), nil
}

func (s *Service) currentHealthState(syncAccountID, syncGroupID uint) *storage.UpstreamSyncAccountHealth {
	state := &storage.UpstreamSyncAccountHealth{
		SyncAccountID: syncAccountID,
		SyncGroupID:   syncGroupID,
		Status:        storage.UpstreamSyncHealthUnknown,
	}
	if s.health == nil {
		return state
	}
	if existing, err := s.health.FindStateBySyncAccountID(syncAccountID); err == nil && existing != nil {
		return existing
	}
	return state
}

func (s *Service) currentRateForHealthAccount(account *storage.UpstreamSyncAccount) float64 {
	if account == nil {
		return 1
	}
	var channel *storage.Channel
	if s.channels != nil {
		channel, _ = s.channels.FindByID(account.SourceChannelID)
	}
	if s.rates == nil {
		return rateMultiplierForAccount(account, nil, channel)
	}
	snapshots, err := s.rates.ListByChannel(account.SourceChannelID)
	if err != nil {
		return rateMultiplierForAccount(account, nil, channel)
	}
	groups := make([]connector.APIKeyGroup, 0, len(snapshots))
	for _, snapshot := range snapshots {
		groups = append(groups, connector.APIKeyGroup{
			ID: snapshot.RemoteGroupID, Name: snapshot.ModelName, Ratio: snapshot.Ratio,
		})
	}
	return rateMultiplierForAccount(account, groups, channel)
}

func (s *Service) healthPausedForAccount(group *storage.UpstreamSyncGroup, account *storage.UpstreamSyncAccount) bool {
	if s.health == nil || !isHealthProtectionEnabled(group, account) {
		return false
	}
	state, err := s.health.FindStateBySyncAccountID(account.ID)
	return err == nil && state != nil && state.Paused
}

func isHealthProtectionEnabled(group *storage.UpstreamSyncGroup, account *storage.UpstreamSyncAccount) bool {
	return group != nil && account != nil && group.HealthCheckEnabled &&
		normalizeHealthCheckMode(account.HealthCheckMode) != storage.UpstreamSyncHealthCheckDisabled
}

func (s *Service) DeleteHealthLogsBefore(cutoff time.Time) (int64, error) {
	if s.health == nil {
		return 0, nil
	}
	return s.health.DeleteLogsBefore(cutoff)
}

func (s *Service) appendHealthSetupLog(syncGroupID, targetID uint, message string) {
	if s.logs == nil {
		return
	}
	if _, err := s.appendLog(syncGroupID, targetID, "health_check", false, message); err != nil && s.log != nil {
		s.log.Warn("append health setup log", "syncGroupID", syncGroupID, "err", err)
	}
}

func (s *Service) appendHealthProbeSummary(job healthProbeJob, origin string, state *storage.UpstreamSyncAccountHealth, success bool, firstTokenMS, totalLatencyMS *int, schedulingChanged bool) {
	if s.logs == nil || state == nil {
		return
	}
	result := "失败"
	if success {
		result = "通过"
	}
	parts := []string{
		fmt.Sprintf("账号%d健康探测%s", job.account.Position+1, result),
		"触发=" + origin,
	}
	if source := strings.TrimSpace(state.LastCheckSource); source != "" {
		parts = append(parts, "判定="+source)
	}
	if monitorName := strings.TrimSpace(state.LastUpstreamMonitorName); monitorName != "" {
		parts = append(parts, "上游监控="+monitorName)
	}
	if model := strings.TrimSpace(state.LastModel); model != "" {
		parts = append(parts, "模型="+model)
	}
	if firstTokenMS != nil {
		latencyLabel := "首字"
		if state.LastCheckSource == "upstream_status" {
			latencyLabel = "上游延迟"
		}
		parts = append(parts, fmt.Sprintf("%s=%dms", latencyLabel, *firstTokenMS))
	}
	if totalLatencyMS != nil {
		parts = append(parts, fmt.Sprintf("总耗时=%dms", *totalLatencyMS))
	}
	parts = append(parts, fmt.Sprintf("连续失败=%d", state.FailureStreak), fmt.Sprintf("连续成功=%d", state.SuccessStreak))
	if state.Paused {
		parts = append(parts, "健康保护=暂停调度")
	}
	if schedulingChanged {
		parts = append(parts, "已同步远端调度状态")
	}
	if state.LastError != "" {
		parts = append(parts, "原因="+state.LastError)
	}
	if state.LastSchedulingError != "" {
		parts = append(parts, "远端调度更新失败="+state.LastSchedulingError)
	}
	item := &storage.UpstreamSyncLog{
		SyncGroupID: job.group.ID,
		TargetID:    job.target.ID,
		Action:      "health_check",
		Success:     success,
		Message:     strings.Join(parts, "，"),
		Detail:      fmt.Sprintf("sync_account_id=%d target_account_id=%d", job.account.ID, job.managed.TargetAccountID),
	}
	if err := s.logs.Append(item); err != nil && s.log != nil {
		s.log.Warn("append health summary log", "syncGroupID", job.group.ID, "syncAccountID", job.account.ID, "err", err)
	}
}

func probeDurations(result *sub2api.AdminAccountTestResult, startedAt, finishedAt time.Time) (*int, *int) {
	total := finishedAt.Sub(startedAt)
	if result != nil && result.TotalLatency > 0 {
		total = result.TotalLatency
	}
	totalMS := durationMilliseconds(total)
	if result == nil || result.FirstContentLatency <= 0 {
		return nil, totalMS
	}
	return durationMilliseconds(result.FirstContentLatency), totalMS
}

func durationMilliseconds(value time.Duration) *int {
	if value < 0 {
		return nil
	}
	milliseconds := int(value.Milliseconds())
	return &milliseconds
}

func healthErrorText(err error) string {
	if err == nil {
		return ""
	}
	return strings.TrimSpace(err.Error())
}
