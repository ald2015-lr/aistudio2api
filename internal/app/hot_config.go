package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// restartDrainTimeout 为应用新配置前等待进行中请求结束的最长时间
const restartDrainTimeout = 30 * time.Second

// apiKeyHolder 保存当前生效的公开 API 密钥，可在运行中原子替换
type apiKeyHolder struct {
	value atomic.Pointer[string]
}

func newAPIKeyHolder(key string) *apiKeyHolder {
	holder := &apiKeyHolder{}
	key = config.EffectiveProxyAPIKey(key)
	holder.value.Store(&key)
	return holder
}

func (holder *apiKeyHolder) get() string {
	if holder == nil {
		return ""
	}
	if value := holder.value.Load(); value != nil {
		return *value
	}
	return ""
}

func (holder *apiKeyHolder) set(key string) {
	key = config.EffectiveProxyAPIKey(key)
	holder.value.Store(&key)
}

// activeAPIKey 返回公开 API 当前使用的密钥
func (manager *runtimeManager) activeAPIKey() string {
	return manager.apiKey.get()
}

// activeUltraExclusive 返回当前是否独占 Ultra 号池的账户：为真时普通路径的请求不使用 Ultra 号池的账户
func (manager *runtimeManager) activeUltraExclusive() bool {
	return manager.ultraExclusive.Load()
}

// applyUltraExclusive 立即切换 Ultra 独占设置：之后进入的请求按新设置划分号池，进行中的请求不受影响
func (manager *runtimeManager) applyUltraExclusive(exclusive bool) {
	if manager.ultraExclusive.Swap(exclusive) == exclusive {
		return
	}
	manager.requests.log("service", "INFO", fmt.Sprintf("Ultra 独占设置已更新并立即生效 | 独占=%t", exclusive))
}

// activeStreamDataHeartbeat 返回当前是否使用数据型心跳（STREAM_DATA_HEARTBEAT）：公开 API 在每个流式请求开始时读取
func (manager *runtimeManager) activeStreamDataHeartbeat() bool {
	return manager.streamDataHeartbeat.Load()
}

// applyStreamDataHeartbeat 立即切换数据型心跳：之后开始的流式请求按新设置写心跳，进行中的请求不受影响
func (manager *runtimeManager) applyStreamDataHeartbeat(enabled bool) {
	if manager.streamDataHeartbeat.Swap(enabled) == enabled {
		return
	}
	manager.requests.log("service", "INFO", fmt.Sprintf("数据型心跳设置已更新并立即生效 | 开启=%t", enabled))
}

// activeOmniIgnoreSystemPrompt 返回当前是否对能输出视频的 Omni 模型去掉系统提示（OMNI_IGNORE_SYSTEM_PROMPT）：公开 API 在每个生成请求整理时读取
func (manager *runtimeManager) activeOmniIgnoreSystemPrompt() bool {
	return manager.omniIgnoreSystemPrompt.Load()
}

// applyOmniIgnoreSystemPrompt 立即切换视频模型忽略系统提示：之后进入的请求按新设置整理，进行中的请求不受影响
func (manager *runtimeManager) applyOmniIgnoreSystemPrompt(enabled bool) {
	if manager.omniIgnoreSystemPrompt.Swap(enabled) == enabled {
		return
	}
	manager.requests.log("service", "INFO", fmt.Sprintf("视频模型忽略系统提示设置已更新并立即生效 | 开启=%t", enabled))
}

// applyAPIKey 立即切换公开 API 密钥，无需重启管理进程
func (manager *runtimeManager) applyAPIKey(key string) {
	key = config.EffectiveProxyAPIKey(key)
	if key == manager.apiKey.get() {
		return
	}
	manager.apiKey.set(key)
	manager.mu.Lock()
	manager.activeManagement.ProxyAPIKey = key
	manager.mu.Unlock()
	manager.requests.log("service", "INFO", "API 密钥已更新并立即生效")
}

// RestartService 等待进行中的请求结束（最多 restartDrainTimeout）后重建生成服务，
// 使已保存的配置与账户目录的变化立即生效；服务未运行时只返回当前状态
func (manager *runtimeManager) RestartService(ctx context.Context) (api.AdminStatus, error) {
	status, err := manager.Status(ctx)
	if err != nil {
		return api.AdminStatus{}, err
	}
	if status.State == "STOPPED" {
		return status, nil
	}
	// 等待期间用户按了停止或进程开始退出时不再重启：原先等完之后照常停止再启动，把用户的停止覆盖掉
	stops := manager.intent.stops.Load()
	if active := manager.requests.count(); active > 0 {
		manager.requests.log("service", "INFO", "应用新配置 | 等待进行中的请求结束")
	}
	deadline := time.Now().Add(restartDrainTimeout)
	for manager.requests.count() > 0 && time.Now().Before(deadline) {
		timer := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return api.AdminStatus{}, ctx.Err()
		case <-timer.C:
		}
	}
	manager.mu.RLock()
	abort := manager.shuttingDown || manager.intent.stops.Load() != stops || !manager.intent.running.Load()
	manager.mu.RUnlock()
	if abort {
		return manager.Status(ctx)
	}
	// 进入重启后不再受页面请求取消影响，避免停在已停止状态
	detached := context.WithoutCancel(ctx)
	// 生命周期分界行（诊断脚本据此把失败归因到重启），热更新常在负载下发生，控制台队列满时也不丢
	manager.requests.logDurable("service", "INFO", "应用新配置 | 重启生成服务")
	// 重启内部的停止不改变用户期望的运行状态；随后的启动不会覆盖期间用户按下的停止
	if _, err := manager.stopCurrent(detached); err != nil {
		return api.AdminStatus{}, err
	}
	return manager.startService(detached, false)
}

// ---------- 配置热更新 ----------

func (manager *accountWorkerManager) warmTargetValue() int {
	return int(manager.warmTarget.Load())
}

func (manager *accountWorkerManager) maxActiveValue() int {
	return int(manager.maxActive.Load())
}

func (manager *accountWorkerManager) warmConcurrencyValue() int {
	return int(manager.warmConcurrency.Load())
}

// applyLiveSettings 更新 Worker 容量与启动参数；调小的常驻数由空闲回收逐步收敛，
// 冷启动名额立即按新的启动预热并发放行排队的启动。普通、Ultra 与 Pro 分区的常驻数、峰值数分别更新，平均调用开关同时切换
func (manager *accountWorkerManager) applyLiveSettings(cfg config.Config) {
	manager.warmTarget.Store(int64(cfg.WarmWorkerLimit))
	manager.maxActive.Store(int64(cfg.MaxActiveWorkers))
	manager.setUltraCapacity(cfg.UltraWarmWorkerLimit, cfg.UltraMaxActiveWorkers)
	manager.setProCapacity(cfg.ProWarmWorkerLimit, cfg.ProMaxActiveWorkers)
	// 补充池（见 extra_pool.go）的常驻数、峰值与开关同样先于号池规则更新
	manager.setExtraSettings(extraSettingsOf(cfg))
	manager.warmConcurrency.Store(int64(cfg.WarmStartupConcurrency))
	manager.startupSlots.resized()
	manager.initTimeout.Store(int64(cfg.InitTimeout))
	manager.temporaryChat.Store(cfg.TemporaryChat)
	// 平均调用（ROUTING_STRATEGY=balanced，见 balanced.go）立即生效；从开切到关时唤醒淘汰循环，让还在等待的轮换登记按已关闭处理
	balanced := cfg.RoutingStrategy == aistudio.RoutingBalanced
	if manager.setBalanced(balanced) && !balanced {
		manager.wakeRetire()
	}
}

// prewarmIfRunning 服务运行中时按最新常驻数补齐预热 Worker
func (service *trackedService) prewarmIfRunning() {
	service.lifecycleMu.Lock()
	dataContext := service.dataContext
	running := service.state.Load() == serviceRunning && dataContext != nil && dataContext.Err() == nil
	service.lifecycleMu.Unlock()
	if running {
		service.workers.StartPrewarm(dataContext)
	}
}

// requiresRebuild 判断配置差异是否只能通过重建生成服务生效：
// 账户目录、默认代理与 WAA 后端决定了运行时的装配方式，其余字段都可热更新
// （包括单账户每分钟上限 ACCOUNT_RPM_LIMIT：applyLiveFields 经 SetAccountRateLimit 立即生效，不在这里比较；
// 媒体设置 MEDIA_* 与 ULTRA_EXCLUSIVE 一样是进程级设置，applyLiveFields 先于这里的判断经 applyMediaSettings 应用；
// 上游通道 UPSTREAM_CHANNELS 经 SetUpstreamChannels 立即生效，候选索引按新的通道顺序重建，见 applyUpstreamChannels）
func requiresRebuild(saved config.Config, active config.Config) bool {
	return saved.AuthStates != active.AuthStates || saved.Proxy != active.Proxy || saved.WAABackend != active.WAABackend
}

// liveFieldsEqual 判断可热更新的字段是否一致
func liveFieldsEqual(saved config.Config, active config.Config) bool {
	return saved.InitTimeout == active.InitTimeout && saved.RequestTimeout == active.RequestTimeout &&
		saved.FirstEventTimeout == active.FirstEventTimeout &&
		saved.WarmWorkerLimit == active.WarmWorkerLimit && saved.MaxActiveWorkers == active.MaxActiveWorkers &&
		saved.UltraExclusive == active.UltraExclusive && saved.UltraIncludePro == active.UltraIncludePro &&
		saved.UltraWarmWorkerLimit == active.UltraWarmWorkerLimit &&
		saved.UltraMaxActiveWorkers == active.UltraMaxActiveWorkers &&
		saved.ProPool == active.ProPool && saved.ProWarmWorkerLimit == active.ProWarmWorkerLimit &&
		saved.ProMaxActiveWorkers == active.ProMaxActiveWorkers && extraFieldsEqual(saved, active) &&
		saved.WarmStartupConcurrency == active.WarmStartupConcurrency &&
		saved.PerAccountConcurrency == active.PerAccountConcurrency && saved.AccountRPMLimit == active.AccountRPMLimit &&
		saved.RoutingStrategy == active.RoutingStrategy && slices.Equal(saved.UpstreamChannels, active.UpstreamChannels) &&
		saved.TemporaryChat == active.TemporaryChat &&
		saved.IgnoreClientSeed == active.IgnoreClientSeed && saved.RepeatPromptNonce == active.RepeatPromptNonce &&
		saved.AbnormalFinishError == active.AbnormalFinishError &&
		saved.MinOutputTokens == active.MinOutputTokens && saved.DowngradeGuard.Equal(active.DowngradeGuard) &&
		saved.StreamDataHeartbeat == active.StreamDataHeartbeat && saved.OmniIgnoreSystemPrompt == active.OmniIgnoreSystemPrompt &&
		saved.OmniImageBinding == active.OmniImageBinding &&
		saved.LongOutputEnabled == active.LongOutputEnabled && saved.LongOutputMaxTokens == active.LongOutputMaxTokens &&
		antiTruncationFieldsEqual(saved, active) && autoBuiltinToolsEqual(saved, active) && trialPlanFieldsEqual(saved, active) &&
		slices.Equal(saved.StreamPlaygroundModels, active.StreamPlaygroundModels) &&
		slices.Equal(saved.PrimaryModels, active.PrimaryModels) && saved.PrimaryQueueWait == active.PrimaryQueueWait &&
		slices.Equal(saved.UltraPrimaryModels, active.UltraPrimaryModels) && saved.UltraPrimaryQueueWait == active.UltraPrimaryQueueWait &&
		saved.OtherQueueWait == active.OtherQueueWait &&
		saved.OverloadRetry == active.OverloadRetry && saved.OverloadPause == active.OverloadPause &&
		saved.QuotaProbeLimit == active.QuotaProbeLimit &&
		slices.Equal(saved.UltraOnlyModels, active.UltraOnlyModels) && slices.Equal(saved.PaidOnlyModels, active.PaidOnlyModels) &&
		saved.ModelFallbacks == active.ModelFallbacks && saved.ModelFallbackScope == active.ModelFallbackScope &&
		saved.StudioKeyDelaySeconds == active.StudioKeyDelaySeconds &&
		saved.ProxyPool.Equal(active.ProxyPool) && saved.Media.Equal(active.Media) &&
		saved.ProxyPoolFixedAutoReplace == active.ProxyPoolFixedAutoReplace
}

// applyLiveConfig 读取已保存配置，把可热更新的字段直接应用到当前生成服务，不中断任何请求
func (manager *runtimeManager) applyLiveConfig() {
	admin, saved, applied := manager.applyLiveFields()
	if !applied {
		return
	}
	manager.requests.log("service", "INFO", fmt.Sprintf(
		"配置已热更新 | 常驻 Worker=%d | 峰值 Worker=%d | Ultra 常驻 Worker=%d | Ultra 峰值 Worker=%d | Ultra 独占=%t | Pro 并入 Ultra=%t | Pro 独立号池=%t | Pro 常驻 Worker=%d | Pro 峰值 Worker=%d | 权益规则=%s | 预热并发=%d | 单账户并发=%d | 单账户每分钟上限=%s | 策略=%s | 上游通道=%s | 请求超时=%s | 首事件超时=%s | 忽略客户端 seed=%t | 降级判定=%s | 流式优先 Playground=%s | 主用模型=%s | 自动续写=%s | IP 池=%s",
		saved.WarmWorkerLimit, saved.MaxActiveWorkers, saved.UltraWarmWorkerLimit, saved.UltraMaxActiveWorkers, saved.UltraExclusive,
		admin.pool.UltraIncludePro(), admin.pool.ProPool(), saved.ProWarmWorkerLimit, saved.ProMaxActiveWorkers,
		tierRulesSummary(admin.pool.ModelTierRules()), saved.WarmStartupConcurrency, saved.PerAccountConcurrency, rpmLimitSummary(saved.AccountRPMLimit),
		routingStrategySummary(saved.RoutingStrategy), strings.Join(saved.UpstreamChannels, ","), saved.RequestTimeout, saved.FirstEventTimeout,
		saved.IgnoreClientSeed, downgradeGuardSummary(saved.DowngradeGuard), streamPlaygroundSummary(saved.StreamPlaygroundModels),
		primaryModelsSummary(saved.PrimaryModels, saved.PrimaryQueueWait, saved.UltraPrimaryModels, saved.UltraPrimaryQueueWait),
		longOutputSummary(saved.LongOutputEnabled, saved.LongOutputMaxTokens), saved.ProxyPool.Summary(),
	))
	// 权益规则变化后立即对照账户目录：目录明确标注可用的写一行 WARN，只是没有标注的按配置项与模型合并写一行 INFO，
	// 不在任何目录里的名称写一行 WARN；同样的内容不重复写（见 checkTierRules）。PRO_POOL 默认开启的升级提示随设置同步检查（见 pro_pool.go）
	admin.service.checkTierRules()
	admin.service.checkProPoolNotice()
	admin.service.prewarmIfRunning()
	admin.syncModelCache()
}

// antiTruncationFieldsEqual 判断抗截断的 7 项设置（ANTI_TRUNCATION_ENABLED、ANTI_TRUNCATION_MAX_ROUNDS、ANTI_TRUNCATION_NONSTREAM_FAILURE、
// ANTI_TRUNCATION_BLOCK_RETRIES、ANTI_TRUNCATION_BLOCK_SWITCH、ANTI_TRUNCATION_TAIL_CHECK、FULL_OUTPUT_WRAP）一致：写出方式与结尾核对类别按规范写法
// 比较（空值按默认 partial、fence,tag）
func antiTruncationFieldsEqual(saved config.Config, active config.Config) bool {
	return saved.AntiTruncationEnabled == active.AntiTruncationEnabled && saved.AntiTruncationMaxRounds == active.AntiTruncationMaxRounds &&
		config.AntiTruncationFailureOrDefault(saved.AntiTruncationNonstreamFailure) ==
			config.AntiTruncationFailureOrDefault(active.AntiTruncationNonstreamFailure) &&
		saved.AntiTruncationBlockRetries == active.AntiTruncationBlockRetries && saved.AntiTruncationBlockSwitch == active.AntiTruncationBlockSwitch &&
		config.AntiTruncationTailCheckOrDefault(saved.AntiTruncationTailCheck) == config.AntiTruncationTailCheckOrDefault(active.AntiTruncationTailCheck) &&
		saved.FullOutputWrap == active.FullOutputWrap
}

// longOutputSummary 为热更新日志里的 long- 自动续写设置：关闭时写“关闭”，开启时带默认总上限
func longOutputSummary(enabled bool, maxTokens int) string {
	if !enabled {
		return "关闭"
	}
	return fmt.Sprintf("开启（默认总上限 %d）", maxTokens)
}

// rpmLimitSummary 为热更新日志里的单账户每分钟上限：0 为关闭
func rpmLimitSummary(limit int) string {
	if limit <= 0 {
		return "关闭"
	}
	return fmt.Sprintf("%d 次", limit)
}

// applyLiveFields 在 liveConfigMu 内读取 .env 并应用可热更新的字段，返回应用到的生成服务与配置；没有需要热更新的变化
// （或需要重建生成服务）时 applied 为 false。读取、应用与号池成员切换后的处理逐次进行（见 runtimeManager.liveConfigMu）；
// 日志、预热补齐与模型目录同步在锁外进行，同步较慢时不挡住下一次保存
func (manager *runtimeManager) applyLiveFields() (admin *runtimeAdmin, saved config.Config, applied bool) {
	manager.liveConfigMu.Lock()
	defer manager.liveConfigMu.Unlock()
	saved, err := config.Load(manager.configPath)
	if err != nil {
		return nil, saved, false
	}
	manager.effectiveOverrides().Apply(&saved)
	// 独占设置、数据型心跳、视频模型忽略系统提示与媒体设置按读取到的配置立即生效（进程环境变量覆盖 .env 时与读取配置显示的值一致），
	// 需要重建生成服务的配置变化也不例外
	manager.applyUltraExclusive(saved.UltraExclusive)
	manager.applyStreamDataHeartbeat(saved.StreamDataHeartbeat)
	manager.applyOmniIgnoreSystemPrompt(saved.OmniIgnoreSystemPrompt)
	manager.applyMediaSettings(saved.Media)

	// PRO_POOL 是否写在 .env 或进程环境变量里（默认开启的升级提示，见 pro_pool.go）：手动改 .env 后再保存同样更新，
	// 不论这次有没有需要热更新的字段
	proPoolConfigured := config.KeyConfigured(manager.configPath, "PRO_POOL")

	manager.mu.Lock()
	generation := manager.current
	if generation != nil {
		if current, ok := generation.admin.(*runtimeAdmin); ok && current.service != nil {
			current.service.proPoolConfigured.Store(proPoolConfigured)
		}
	}
	if generation == nil || requiresRebuild(saved, generation.config) || liveFieldsEqual(saved, generation.config) {
		manager.mu.Unlock()
		return nil, saved, false
	}
	admin, ok := generation.admin.(*runtimeAdmin)
	if !ok {
		manager.mu.Unlock()
		return nil, saved, false
	}
	admin.pool.SetPerAccountConcurrency(saved.PerAccountConcurrency)
	// 单账户每分钟上限：锁顺序 manager.mu 再到账户池锁，与 SetPerAccountConcurrency 相同；调大或关闭时唤醒排队的请求
	admin.pool.SetAccountRateLimit(saved.AccountRPMLimit)
	admin.pool.SetRoutingStrategy(saved.RoutingStrategy)
	// 上游通道：锁顺序 manager.mu 再到账户池锁，与 SetRoutingStrategy 相同；新启用 Build 时解锁后补 Build 目录
	buildAdded := applyUpstreamChannels(admin.pool, generation.config.UpstreamChannels, saved.UpstreamChannels)
	// 先更新各分区的容量再改号池成员：同一次保存调大 ULTRA_*（PRO_*）峰值时，换了分区的 Pro Worker 按新上限计数，不会被回收
	admin.workers.applyLiveSettings(saved)
	// PRO_POOL、ULTRA_INCLUDE_PRO 热切换：锁顺序 manager.mu 再到账户池锁，与 SetPerAccountConcurrency 相同。只在账户池里一次改成员规则，
	// Pro 账户整体换号池（不会同时在两个号池或不在任何号池），不重启 Worker；Pro Worker 改到新分区计数，候选索引与按号池的缓存在账户池内作废重建
	before := poolRuleState{includePro: admin.pool.UltraIncludePro(), proPool: admin.pool.ProPool()}
	membershipChanged := admin.pool.SetPoolRules(saved.UltraIncludePro, saved.ProPool)
	// 补充池规则（权益掩码与默认地址借付费模型）紧跟号池成员规则，锁顺序相同；容量已由上面的 applyLiveSettings 更新
	admin.pool.SetExtraPoolRules(extraRulesOf(saved))
	extraChanged := !extraFieldsEqual(saved, generation.config)
	change := poolRuleChange{includePro: admin.pool.UltraIncludePro() != before.includePro, proPool: admin.pool.ProPool() != before.proPool}
	// /pro 的开关与账户池的成员规则在同一段 manager.mu 内切换，只从账户池读取（唯一来源）：公开 API 读到开启时 Pro 账户已在 Pro 号池
	manager.proPool.Store(admin.pool.ProPool())
	// ULTRA_INCLUDE_PRO=true 在 PRO_POOL=true 时不生效：只在两项之一这次有变化时提示（启动时另提示一次，见 logPoolRuleNotes）
	rulesEdited := saved.ProPool != generation.config.ProPool || saved.UltraIncludePro != generation.config.UltraIncludePro
	// ULTRA_ONLY_MODELS、PAID_ONLY_MODELS 热更新：锁顺序与 SetPoolRules 相同。候选索引与按版本缓存的派生结果在账户池内作废重建，
	// 进行中的请求不受影响（已取得的租约发送前不看规则）
	tierRulesChanged := admin.pool.SetModelTierRules(saved.UltraOnlyModels, saved.PaidOnlyModels)
	// TRIAL_PLAN_MODE、TRIAL_PLAN_RECHECK_DAYS 热更新：锁顺序与权益规则相同。切换时候选索引与按版本缓存的派生结果在账户池内作废重建，
	// 记录不删，切回 learn 立即恢复；进行中的请求不受影响（已取得的租约发送前不看记录）
	planModeChanged := admin.pool.SetPlanLimitMode(config.TrialPlanOff(saved.TrialPlanMode))
	planDaysChanged := admin.pool.SetPlanRecheckDays(saved.TrialPlanRecheckDays)
	admin.service.setRequestTimeout(saved.RequestTimeout)
	admin.service.firstEventTimeout.Store(int64(saved.FirstEventTimeout))
	admin.service.ignoreSeed.Store(saved.IgnoreClientSeed)
	admin.service.repeatNonce.Store(saved.RepeatPromptNonce)
	admin.service.minOutputTokens.Store(int64(saved.MinOutputTokens))
	admin.service.setLongOutput(saved.LongOutputEnabled, saved.LongOutputMaxTokens)
	// 抗截断（ANTI_TRUNCATION_*、FULL_OUTPUT_WRAP）：下一个请求立即按新值，进行中的请求沿用开始时取的那一份（见 long_output.go 的 prepareAntiTruncation）
	antiTruncationChanged := admin.service.setAntiTruncation(antiTruncationSettingsOf(saved))
	// AUTO_BUILTIN_TOOLS：下一个请求立即按新值，进行中的请求沿用开始时取的那一份（见 auto_tools.go 的 prepareAutoTools）。生效值有变化、且与生效配置
	// 不同时写一行（L9）：生产路径启动时必定应用过配置，两者相同；直接构造的服务没有应用过设置（按 off），保存无关设置时不因此多写一行
	autoToolsChanged := admin.service.setAutoBuiltinTools(config.AutoBuiltinToolsOrDefault(saved.AutoBuiltinTools)) &&
		!autoBuiltinToolsEqual(saved, generation.config)
	// OMNI_IMAGE_BINDING：下一次尝试立即按新值计算 Interaction 带图请求的 binding（见 omni_image_binding.go）
	bindingChanged := admin.service.setOmniImageBinding(saved.OmniImageBinding)
	// ABNORMAL_FINISH_ERROR：下一个请求立即按新值（见 abnormal_finish.go）
	abnormalChanged := admin.service.setAbnormalFinishError(saved.AbnormalFinishError)
	admin.service.setDowngradeGuard(saved.DowngradeGuard)
	admin.service.setStreamPlaygroundModels(saved.StreamPlaygroundModels)
	admin.service.setPrimaryModelSettings(saved.PrimaryModels, saved.PrimaryQueueWait, saved.UltraPrimaryModels, saved.UltraPrimaryQueueWait)
	// OTHER_QUEUE_WAIT：下一个请求立即按保存的值创建排队预算，进行中的请求沿用开始时的那一份（见 other_queue.go）。与主用模型的设置
	// 一样每次保存都应用（生成服务里的值万一与生效配置不一致，保存任何设置即恢复）；与生效配置不同时另写一行更新日志
	// （“配置已热更新”汇总行的字段不变）
	otherQueueChanged := saved.OtherQueueWait != generation.config.OtherQueueWait
	admin.service.setOtherQueueWait(saved.OtherQueueWait)
	// MODEL_FALLBACKS、MODEL_FALLBACK_SCOPE：下一个以额度用完结束的请求立即按新规则（见 model_fallback.go）
	fallbackChanged := admin.service.setModelFallbacks(saved.ModelFallbacks, saved.ModelFallbackScope)
	// QUOTA_PROBE_LIMIT：与生效配置不同时另写一行（见下）
	quotaProbeChanged := saved.QuotaProbeLimit != generation.config.QuotaProbeLimit
	generation.config = saved
	manager.mu.Unlock()
	// QUOTA_PROBE_LIMIT：下一次冷启动立即按新值（见 quota_probe.go），改为 0 时立即解除全部学习期与暂停（唤醒等试探结果的请求）。
	// 与其他模型的排队上限一样每次保存都应用（生成服务里的值与生效配置不一致时随之恢复），只在生效配置变化时写一行（logDurable）；
	// 在 manager.mu 之外应用：解除会唤醒排队的请求
	if _, released := admin.service.setQuotaProbeLimit(saved.QuotaProbeLimit); quotaProbeChanged {
		manager.requests.logDurable("service", "INFO", quotaProbeSettingsLine(saved.QuotaProbeLimit, released))
	}
	// OVERLOAD_RETRY、OVERLOAD_PAUSE：下一次决定立即按新值（见 overload_guard.go），OVERLOAD_PAUSE 改为 0 时立即解除全部暂停（各写一行解除结论），
	// 两项都改为 0 时另清空判定窗口。与其他模型的排队上限一样每次保存都应用（生成服务里的值与生效配置不一致时随之恢复），设置变化时另写一行；
	// 在 manager.mu 之外应用：解除会写运行日志、标记管理页状态（仍在 liveConfigMu 内，与其他保存逐次进行）。设置行与守卫的状态变化行一样走
	// logDurable（很少出现又必须留下，控制台队列满也不丢）；OVERLOAD_PAUSE 改为 0 时各个暂停的解除结论行在应用时先写，这一行在它们之后
	overload := admin.service.overloadGuard()
	pausedBefore := overload.pauseValue() > 0
	if changed, released := admin.service.setOverloadSettings(saved.OverloadRetry, saved.OverloadPause); changed {
		manager.requests.logDurable("service", "INFO", overload.settingsLine(saved.OverloadRetry, saved.OverloadPause,
			pausedBefore && saved.OverloadPause <= 0, released))
		manager.requests.noteAdminFeed(feedStatus)
	}
	if otherQueueChanged {
		manager.requests.log("service", "INFO", "其他模型排队上限已更新并立即生效 | OTHER_QUEUE_WAIT="+otherQueueWaitSummary(saved.OtherQueueWait))
	}
	if bindingChanged {
		manager.requests.log("service", "INFO", fmt.Sprintf("视频模型带图校验值设置已更新并立即生效 | 开启=%t（OMNI_IMAGE_BINDING）", saved.OmniImageBinding))
	}
	if abnormalChanged {
		manager.requests.log("service", "INFO", fmt.Sprintf("异常结束按错误返回设置已更新并立即生效 | 开启=%t（ABNORMAL_FINISH_ERROR）", saved.AbnormalFinishError))
	}
	if antiTruncationChanged {
		manager.requests.log("service", "INFO", "抗截断设置已更新并立即生效 | "+antiTruncationSettingsOf(saved).summary())
	}
	if autoToolsChanged {
		manager.requests.log("service", "INFO", autoBuiltinToolsSettingsLine(config.AutoBuiltinToolsOrDefault(saved.AutoBuiltinTools)))
	}
	if fallbackChanged {
		manager.requests.log("service", "INFO", "额度用完改用其他模型的设置已更新并立即生效 | "+
			modelFallbackSummary(saved.ModelFallbacks, saved.ModelFallbackScope))
	}
	if tierRulesChanged {
		manager.requests.log("service", "INFO", "权益规则已更新并立即生效 | "+tierRulesSummary(saved.UltraOnlyModels, saved.PaidOnlyModels))
	}
	if planModeChanged || planDaysChanged {
		// 从 off 切回 learn：off 期间这句 403 照旧写了阶梯冷却，删掉有试用档记录的格上的这一种（记录照记，不用再补种）
		dropped := 0
		if planModeChanged && !config.TrialPlanOff(saved.TrialPlanMode) {
			dropped = admin.service.dropPlanLadders()
		}
		manager.requests.log("service", "INFO", trialPlanSettingsLine(saved.TrialPlanMode, saved.TrialPlanRecheckDays, dropped))
	}
	if extraChanged {
		// 补充池设置单独写一行（配置已热更新的汇总行不变），并唤醒排队的请求按新设置复查
		manager.requests.log("service", "INFO", "补充池设置已更新并立即生效 | "+extraSettingsSummary(extraSettingsOf(saved)))
		admin.workers.notifyScheduling()
	}

	// 坏 IP 自动换的上限（PROXY_POOL_FIXED_AUTO_REPLACE）先于 configure 设置；改小不回溯（已自动换过的不撤回），熔断不随设置改变
	if manager.proxyPool.setFixedAutoReplace(saved.ProxyPoolFixedAutoReplace) {
		manager.requests.log("service", "INFO", fmt.Sprintf(
			"IP 池自动换坏 IP 设置已更新并立即生效 | 30 分钟内最多自动换=%d 个（PROXY_POOL_FIXED_AUTO_REPLACE，0 为不自动换）", saved.ProxyPoolFixedAutoReplace))
	}
	// IP 池（进程级）在 manager.mu 外、liveConfigMu 内应用：每次热更新都调用，峰值、Ultra 与 Pro 峰值、PRO_POOL 与启动并发的变化同样要重新判断端口够不够。
	// 运行中的 Worker 不受影响，新启动的 Worker 立即按新设置；没有浏览器的账户立即切到新的默认出口
	manager.proxyPool.configure(saved.ProxyPool, saved.Proxy, proxyPoolCapacity(saved, admin.pool.PartitionMembers().Count(aistudio.PoolScopePro) > 0))
	if membershipChanged {
		// 解锁后的步骤都从当前状态重新推导（成员、开关、独占设置），不依赖上面捕获的 saved
		admin.workers.poolRuleChanged(manager.activeUltraExclusive(), change)
	}
	if rulesEdited {
		logPoolRuleNotes(manager.requests, saved)
	}
	if buildAdded {
		admin.service.catalogSync.buildChannelEnabled()
	}
	return admin, saved, true
}

// applyUpstreamChannels 热更新上游通道（UPSTREAM_CHANNELS）：通道顺序决定每个候选集的通道与冷却键，SetUpstreamChannels 会让候选索引
// 整个重建，之后的选号立即按新顺序，进行中的请求不受影响（已取得的 Build 租约照常发送，见 validateLeaseSelection）。返回是否新启用了 Build：
// 启动时没有启用 Build 的账户池里只有写盘缓存恢复的 Build 目录（见 catalogCache.restore），没有缓存的账户要由后台同步补上
// （catalogSyncer.buildChannelEnabled），补上之前这些账户只走 Playground
func applyUpstreamChannels(pool *aistudio.AccountPool, previous []string, next []string) bool {
	if slices.Equal(previous, next) {
		return false
	}
	pool.SetUpstreamChannels(upstreamChannels(next))
	build := string(aistudio.ChannelBuild)
	return !slices.Contains(previous, build) && slices.Contains(next, build)
}
