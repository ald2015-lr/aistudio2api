package aistudio

import (
	"math"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// 试用档记录（订阅不含此模型）
//
// Google 从 12 月中起按渠道限制 Pro / Ultra 会员：免费试用、运营商捆绑、免费学生、促销合作等“试用档”（AI Studio 用量页标 PRO TRIAL）调
// gemini-4-neon 等模型时，上游返回 403 “Your Google AI subscription does not include access to this model.”。原先这句与普通的
// 403 无权限一样按阶梯冷却（30 分钟、6 小时、次日零点）反复重试，每个号每天在每个不能用的模型、每个通道上白打两三次。现在按
// “号 × 模型 × 通道”记在账户自己的运行态里（PlanLimits，键与冷却键相同：Playground 为模型 ID，Build 为 build:<模型>），选号时跳过：
//   - 两档：有把握（同权益里这个模型的起点以后没成功过）第一次被拒就记长记录，到 TRIAL_PLAN_RECHECK_DAYS（默认 7 天）后放行一次复查；
//     没把握（起点以后成功过，多半是付费号或时好时坏的家庭组成员）先挡 planShortHold（1 小时），隔 planEscalateGap（30 分钟）以上
//     再被拒才转长记录。起点为同权益里第 PlanOriginRank 早的首次被拒，还没形成时看 planUnconfidentWindow（7 天）内成功过没有；
//   - 闸门（planAllowsLocked）只放在权益规则放的四处：Playground 选号（accountSupportsSelectionLocked）、channelSupportsLocked 的 Build 分支、
//     预热覆盖数（accountWarmCoverageLocked）与没有候选时的原因计数（no_serving.go）；只挡不带文件绑定的 generateContent 选号。
//     已取得租约的发送前校验（SupportsModel、buildSupportsModelLocked）、状态口径的冷却与模型是否存在的判断都不看它：在途请求照常发出，
//     Build 独有模型被挡光时不当成目录里没有而去补读目录；
//   - 长记录到期后等账户下一次日常目录同步（SetCatalog）才标为待复查，同一格只放一个请求出去（复查单飞，见 planProbeKeyLocked），
//     以 403 结束就续期、成功就清，其他结局收回。复查起止不加版本：按版本缓存的模型列表通道与预热覆盖数把待复查的格算作能接（planState.steady）；
//   - 学到或清除时按租约校验：租约取得以后目录或权益变了（modelAccessGeneration），或者被清除过（PlanClearedAt 晚于租约取得时刻），迟到的
//     403 不写，免得把刚清掉的记录写回；app 那边这样的 403 也不进 403 登记（off 时照旧登记，另把清除时间推到登记时刻，见 VoidPlanDenial），
//     启动播种不会把它种回；
//   - 上游异常保险（见 planGuardObserveLocked）：同一模型 planGuardWindow 内 planGuardAccounts 个以上不同的号新学到、其中至少
//     planGuardSucceeded 个在 planGuardSuccessWindow 内成功过，这一批撤回成 1 小时暂挡，之后 planGuardHold 内只挡 1 小时；
//   - 渠道受限模型集合（PlanRestrictedModels）按权益分开算，只用于认定“试用档（已实测）”与显示，不做连带；
//   - 模型在一个号池里只剩试用档号能接普通生成时不列出（模型列表与闸门同口径），没有候选的核对按试用档写原因、对外 404（见 no_serving.go 的
//     PlanOnly）；ModelPlanLimitedIn 供 MODEL_FALLBACKS 与默认地址借用补充池时判断“只因试用档”，PlanLimitedModelsIn 供公开 API 的别名目录
//     （带前缀或后缀的写法照样解析到这类模型）。
//
// TRIAL_PLAN_MODE=off 时闸门、补充池成员判定、原因计数全部与改动前相同（记录照记）。补充池（EXTRA_POOL）把生效的试用档记录与模型冷却
// 同等看待（同一通道口径：模型在账户每个可用通道上都被挡才算，见 planHoldUntilLocked）：还有别的初始化模型能用的账户算补充池成员
// （见 extra_pool.go），借出时闸门照常

const (
	// planShortHold 为没把握的第一次被拒（以及上游异常保险期间）的暂挡时长
	planShortHold = time.Hour
	// planEscalateGap 为暂挡记录转长记录的间隔：离第一次被拒不少于它时再被拒才转长记录
	planEscalateGap = 30 * time.Minute
	// PlanOriginRank 为起点取同权益里第几早的首次被拒（启动播种按 403 登记算起点时同样用它）；planRestrictedMinAccounts 为渠道受限模型
	// 至少要几个同权益的号被拒过
	PlanOriginRank            = 3
	planRestrictedMinAccounts = 3
	// planUnconfidentWindow 为起点还没形成时判断“成功过”的回看时长
	planUnconfidentWindow = 7 * 24 * time.Hour
	// 上游异常保险：planGuardWindow 内 planGuardAccounts 个以上不同的号新学到、其中至少 planGuardSucceeded 个在 planGuardSuccessWindow 内
	// 成功过即触发；触发后 planGuardHold 内只挡 1 小时；planGuardDay 内第二次触发时有把握的号照常记长记录
	planGuardWindow        = 10 * time.Minute
	planGuardAccounts      = 20
	planGuardSucceeded     = 5
	planGuardSuccessWindow = 24 * time.Hour
	planGuardHold          = time.Hour
	planGuardDay           = 24 * time.Hour
	// DefaultPlanRecheckDays 为长记录放行复查的默认天数（TRIAL_PLAN_RECHECK_DAYS），MaxPlanRecheckDays 为上限；0 表示不复查
	DefaultPlanRecheckDays = 7
	MaxPlanRecheckDays     = 90
	// PlanSourceDenied 与 PlanSourceSeed 为记录的来源：生成请求的 403 与启动（或集群迁入）时从 403 登记播种
	PlanSourceDenied = "403"
	PlanSourceSeed   = "seed"
)

// PlanLimit 为账户在一个模型一个通道上的试用档记录：FirstAt、LastAt、Count 为首次与最近一次被拒的时间与次数；Short 为没把握的暂挡
// （挡到 Until），否则为长记录（Until 为写入时按复查天数算出的复查日，不复查时为零值；是否放行看 Recheck）；Recheck 为长记录已到期、
// 等待放行一次复查；Source 为来源（PlanSourceDenied、PlanSourceSeed）。时间一律存 UTC
type PlanLimit struct {
	FirstAt time.Time `json:"first_at"`
	LastAt  time.Time `json:"last_at"`
	Count   int       `json:"count"`
	Until   time.Time `json:"until,omitzero"`
	Short   bool      `json:"short,omitempty"`
	Source  string    `json:"source,omitempty"`
	Recheck bool      `json:"recheck,omitempty"`
}

// planState 为账户池里与试用档记录有关的状态，受账户池 mu 保护（offLive 无锁读取）
type planState struct {
	// off 为 TRIAL_PLAN_MODE=off：闸门、补充池成员与原因计数都不看记录；offLive 为它的无锁副本
	off     bool
	offLive atomic.Bool
	// recheckDays 为 TRIAL_PLAN_RECHECK_DAYS
	recheckDays int
	// version 在任一账户的记录、模式或复查天数变化时加一（预热覆盖数按它作废）
	version uint64
	// validating 为 refreshAndValidateLease 正在核对的租约：它自己占着的复查不挡它自己
	validating *AccountLease
	// ignore 为原因计数核对“不看记录时能不能接”（见 planLimitedLocked）
	ignore bool
	// steady 为正在计算按版本缓存的派生结果（模型列表的通道 modelChannelsInLocked、预热覆盖数）：待复查的长记录按能接算，不看此刻有没有
	// 复查在途。复查的起止不加版本，这些缓存若随它变，复查在途时重算的结果会一直留到下一次无关的版本变化
	steady bool
	// short 为有生效暂挡的账户与其中最早的到期时刻（UnixNano）；wake 为指向最早到期时刻的计时器，wakeAt 为它的触发时刻：暂挡到期没有
	// 别的事件，到期时作废这些账户的候选状态与按版本缓存的模型通道
	short  map[*Account]int64
	wake   *time.Timer
	wakeAt int64
	// guards 为上游异常保险按模型的状态
	guards map[string]*planGuard
	// runtimeSeq 在任一账户的运行态变化时加一（syncAccountRuntimeLocked）；classView、catalogMemo 为按版本缓存的管理页分类汇总与目录计数
	// （见 plan_status.go）
	runtimeSeq  uint64
	classView   *planClassView
	catalogMemo *planCatalogMemo
	// statusEpoch 为缓存的状态列表按哪一份汇总算（见 planStatusCacheCheckLocked）
	statusEpoch uint64
}

// planGuardLearn 为保险统计窗口里的一次新学到
type planGuardLearn struct {
	accountID string
	key       string
	lastAt    time.Time
	confident bool
	succeeded bool
}

// planGuard 为一个模型的上游异常保险：recent 为 planGuardWindow 内新学到的（每个号每格只留最近一次），until 为保险生效到的时刻，
// second 为当前这次是 planGuardDay 内第二次（及以后）触发，firstAt 为 planGuardDay 内第一次触发的时刻
type planGuard struct {
	recent  []planGuardLearn
	until   time.Time
	second  bool
	firstAt time.Time
}

// PlanGuardTrigger 为一次上游异常保险触发：Accounts 为窗口内新学到的不同账户数，Succeeded 为其中 24 小时内在这个模型上成功过的，
// Reverted 为撤回成 1 小时暂挡的记录数，Second 为同一模型 24 小时内第二次（及以后）触发（有把握的号照常记长记录）
type PlanGuardTrigger struct {
	Model     string
	Accounts  int
	Succeeded int
	Reverted  int
	Second    bool
	Until     time.Time
}

// PlanLearn 为一次学到的结果：Written 为写入或续期了记录；Skip 为没写的原因（目录或权益已变、租约取得之后清除过）；Short 与 Until 为写入
// 的档位与挡到的时刻（长记录为复查日，不复查时为零值）；Confident 为依据“有把握”；Renewed 为这一格原来就有记录；Guard 为这次触发的
// 上游异常保险（没有时为 nil），Guarded 为这次写入因保险只挡 1 小时
type PlanLearn struct {
	Key       string
	Written   bool
	Skip      string
	Short     bool
	Until     time.Time
	Confident bool
	Renewed   bool
	Guarded   bool
	Guard     *PlanGuardTrigger
}

// PlanSeed 为启动播种（或集群迁入）从 403 登记补种的一格：FirstAt、LastAt、Count 为登记里这个模型的首次、最近被拒时间与次数，Origin 为
// 同权益这个模型的起点（零值为还没形成）
type PlanSeed struct {
	ModelID string
	Channel Channel
	FirstAt time.Time
	LastAt  time.Time
	Count   int
	Origin  time.Time
}

// PlanSeedResult 为一个账户播种的计数：Written 为新写的记录（其中 Short 为暂挡、Recheck 为已到期待复查），Existing 为已有记录的格，
// Cleared 为最近一次清除晚于最近一次被拒、不补的格，Ladders 为删掉的阶梯冷却
type PlanSeedResult struct {
	Written, Short, Recheck, Existing, Cleared, Ladders int
}

// PlanKey 返回试用档记录的键（与冷却键相同）：Playground 为模型 ID，Build 为 build:<模型>
func PlanKey(channel Channel, modelID string) string {
	return ChannelCooldownScope(channel, strings.TrimPrefix(strings.TrimSpace(modelID), "models/"))
}

// planGatedSelection 判断选择受试用档闸门约束：不带文件绑定的 generateContent 选号（普通对话、流式、Interaction、长输出续写；
// 复制文件的请求选号时不带绑定，照常挡）。CountTokens、Live、视频、embedContent 与绑定文件的选号不挡
func planGatedSelection(selection AccountSelection) bool {
	return selection.Method == "generateContent" && strings.TrimSpace(selection.ResourceID) == "" &&
		strings.TrimSpace(selection.ModelID) != ""
}

// clonePlanLimits 复制记录表，没有记录时为 nil（与读盘时省略的写法一致，运行态比较不因空表与 nil 不同而认为变化）
func clonePlanLimits(limits map[string]PlanLimit) map[string]PlanLimit {
	if len(limits) == 0 {
		return nil
	}
	cloned := make(map[string]PlanLimit, len(limits))
	for key, limit := range limits {
		cloned[key] = limit
	}
	return cloned
}

// planLimitsEqual 判断两份运行态的试用档记录与清除时间相同（时间按 Equal 比较）
func planLimitsEqual(left accountRuntimeState, right accountRuntimeState) bool {
	if !left.PlanClearedAt.Equal(right.PlanClearedAt) || len(left.PlanLimits) != len(right.PlanLimits) {
		return false
	}
	for key, limit := range left.PlanLimits {
		other, exists := right.PlanLimits[key]
		if !exists || !limit.FirstAt.Equal(other.FirstAt) || !limit.LastAt.Equal(other.LastAt) || !limit.Until.Equal(other.Until) ||
			limit.Count != other.Count || limit.Short != other.Short || limit.Source != other.Source || limit.Recheck != other.Recheck {
			return false
		}
	}
	return true
}

// SetPlanLimitMode 设置 TRIAL_PLAN_MODE：off 为真时闸门、补充池成员判定与原因计数都不看试用档记录（记录照记）。返回是否变化；
// 变化时与权益规则一样作废候选索引与按版本缓存的派生结果，唤醒等待的请求
func (p *AccountPool) SetPlanLimitMode(off bool) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.plan.off == off {
		return false
	}
	p.plan.off = off
	p.plan.offLive.Store(off)
	p.plan.version++
	p.eligibilityVersion++
	p.invalidateSchedulingLocked()
	p.invalidateStatusLocked()
	p.poolRuleVersion.Add(1)
	p.notifyLocked()
	return true
}

// PlanLimitsActive 返回试用档记录是否生效（TRIAL_PLAN_MODE 不是 off），无锁读取
func (p *AccountPool) PlanLimitsActive() bool {
	return p != nil && !p.plan.offLive.Load()
}

// SetPlanRecheckDays 设置长记录放行复查的天数（TRIAL_PLAN_RECHECK_DAYS，0 为不复查），返回是否变化。对已有记录同样生效：
// 是否到期按最近一次被拒加当前的天数算（见 planRecheckDueLocked）
func (p *AccountPool) SetPlanRecheckDays(days int) bool {
	if p == nil {
		return false
	}
	days = min(max(days, 0), MaxPlanRecheckDays)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.plan.recheckDays == days {
		return false
	}
	p.plan.recheckDays = days
	p.plan.version++
	// 补充池成员按长记录的复查日判断（见 planHoldUntilLocked），候选索引的数组随之重建
	p.invalidateSchedulingLocked()
	p.notifyLocked()
	return true
}

// planRecheckLocked 返回当前的复查时长：0 为不复查；调用方持有 p.mu
func (p *AccountPool) planRecheckLocked() time.Duration {
	return time.Duration(p.plan.recheckDays) * 24 * time.Hour
}

// planAllowsLocked 判断试用档记录允许账户经通道接选择（闸门，见文件开头）：TRIAL_PLAN_MODE=off、不受闸门约束的选择、没有这一格记录时都允许；
// 暂挡在 Until 之前挡住；长记录在标为待复查之前挡住，待复查时只放一个请求（已有复查在途时挡住，核对它自己的租约除外）。调用方持有 p.mu
func (p *AccountPool) planAllowsLocked(account *Account, channel Channel, selection AccountSelection) bool {
	if p.plan.off || p.plan.ignore || len(account.runtime.PlanLimits) == 0 || !planGatedSelection(selection) {
		return true
	}
	key := PlanKey(channel, selection.ModelID)
	limit, exists := account.runtime.PlanLimits[key]
	if !exists {
		return true
	}
	return !p.planBlockingLocked(account, key, limit, time.Now())
}

// planBlockingLocked 判断一格记录此刻挡住账户：暂挡到期以计时器处理过为准（见 planShortPendingLocked）；待复查的长记录只在有复查在途时挡
// （计算缓存的派生结果时不挡，见 planState.steady）；调用方持有 p.mu
func (p *AccountPool) planBlockingLocked(account *Account, key string, limit PlanLimit, now time.Time) bool {
	if limit.Short {
		return now.Before(limit.Until) || p.planShortPendingLocked(account, limit)
	}
	if !limit.Recheck {
		return true
	}
	if p.plan.steady {
		return false
	}
	probe := account.planProbes[key]
	return probe != nil && probe != p.plan.validating
}

// planShortPendingLocked 判断已过 Until 的暂挡还在等计时器处理：候选索引里账户的候选状态要等 planWakeFired 拿到账户池锁、
// 调用 accountChangedLocked 才更新，这之前仍按挡住算，逐个账户核对（no_serving.go）与候选索引结论一致。p.plan.short 记的是账户
// 登记（或计时器上次处理）时还没到期的暂挡里最早的到期时刻：不晚于这一格的 Until 说明这一格还没处理到；处理后删除或推后，启动时载入的
// 已过期暂挡不在表里。调用方持有 p.mu
func (p *AccountPool) planShortPendingLocked(account *Account, limit PlanLimit) bool {
	pending, exists := p.plan.short[account]
	return exists && pending <= limit.Until.UnixNano()
}

// planLimitedLocked 判断账户只因试用档记录接不了选择（没有候选时的原因计数，见 no_serving.go）：不看记录时有通道支持；调用方持有 p.mu
func (p *AccountPool) planLimitedLocked(account *Account, selection AccountSelection) bool {
	if p.plan.off || len(account.runtime.PlanLimits) == 0 || !planGatedSelection(selection) {
		return false
	}
	p.plan.ignore = true
	supported := p.accountSupportsAnyChannelLocked(account, selection)
	p.plan.ignore = false
	return supported
}

// ModelPlanLimitedIn 判断模型在号池里只因试用档记录而没有账户能接普通生成：按模型列表的口径（不带文件绑定的 generateContent，见
// modelGenerationServableInLocked）没有启用账户能经某个启用的通道接它，不看试用档记录时却有（只查有记录的账户）。TRIAL_PLAN_MODE=off 时
// 总为假。供 MODEL_FALLBACKS 写跳过原因、默认地址借用补充池时的 404 原因（见 app 的 model_fallback.go、plan_limits.go），只在错误路径上调用
func (p *AccountPool) ModelPlanLimitedIn(scope PoolScope, modelID string) bool {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if p == nil || modelID == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.plan.off || p.modelGenerationServableInLocked(scope, modelID) {
		return false
	}
	// 与 modelChannelsInLocked 同一选择（不看 Build 生成暂停），不看试用档记录；不写按版本记忆的模型通道
	selection := AccountSelection{ModelID: modelID, Method: "generateContent", BuildProbe: true}
	p.plan.ignore = true
	defer func() { p.plan.ignore = false }()
	for _, channel := range p.selectionChannelsLocked(selection) {
		for _, account := range p.accounts {
			if account != nil && account.Config.Enabled && len(account.runtime.PlanLimits) > 0 && p.inPoolLocked(scope, account) &&
				p.channelSupportsLocked(account, channel, selection) {
				return true
			}
		}
	}
	return false
}

// PlanLimitedModelsIn 返回目录 models 里在号池中只因试用档记录不在模型列表里的模型（按目录顺序，与 ModelPlanLimitedIn 同口径），可用通道按
// 不看记录时计算（与模型列表 EligibleModelsIn 的通道同一扫描）。TRIAL_PLAN_MODE=off 或没有账户有记录时为空。供公开 API 的别名目录（app 的
// AliasModels）：模型只因试用档不在列时，带 long-、full- 前缀或后缀的写法照样解析到目录模型，进入选号按试用档的 404 返回、照常触发
// MODEL_FALLBACKS。只读：不写按版本记忆的模型通道，只查在那个通道上有这个模型记录的账户（模型不在列时能接的账户一定有这一格记录）
func (p *AccountPool) PlanLimitedModelsIn(scope PoolScope, models []Model) []Model {
	if p == nil || len(models) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.plan.off {
		return nil
	}
	var recorded []*Account
	for _, account := range p.accounts {
		if account != nil && account.Config.Enabled && len(account.runtime.PlanLimits) > 0 && p.inPoolLocked(scope, account) {
			recorded = append(recorded, account)
		}
	}
	if len(recorded) == 0 {
		return nil
	}
	var limited []Model
	for _, model := range models {
		// 与 callableChannelsInLocked 相同：没有方法的条目按生成请求查；有方法却不支持 generateContent 的不受闸门约束，不会只因试用档不在列
		if len(model.Methods) > 0 && !hasMethod(model, "generateContent") || len(p.callableChannelsInLocked(model, scope)) > 0 {
			continue
		}
		selection := AccountSelection{ModelID: model.ID, Method: "generateContent", BuildProbe: true}
		var channels []string
		p.plan.ignore = true
		for _, channel := range p.selectionChannelsLocked(selection) {
			key := PlanKey(channel, model.ID)
			for _, account := range recorded {
				if _, exists := account.runtime.PlanLimits[key]; exists && p.channelSupportsLocked(account, channel, selection) {
					channels = append(channels, string(channel))
					break
				}
			}
		}
		p.plan.ignore = false
		if len(channels) > 0 {
			model.Channels = channels
			limited = append(limited, model)
		}
	}
	return limited
}

// planProbeKeyLocked 返回租约是否要占一格复查：受闸门约束的选择、这一格是待复查的长记录、还没有复查在途；调用方持有 p.mu
func (p *AccountPool) planProbeKeyLocked(account *Account, channel Channel, selection AccountSelection) (string, bool) {
	if p.plan.off || len(account.runtime.PlanLimits) == 0 || !planGatedSelection(selection) {
		return "", false
	}
	key := PlanKey(channel, selection.ModelID)
	limit, exists := account.runtime.PlanLimits[key]
	if !exists || limit.Short || !limit.Recheck || account.planProbes[key] != nil {
		return "", false
	}
	return key, true
}

// planStartProbeLocked 记下租约占着这一格的复查（同号同格的其他请求选号时照挡），更新它在各候选集里的状态；调用方持有 p.mu。
// 只在 leaseCandidateLocked 返回租约之前调用：之后调用方立即返回，候选集在遍历结束后才改
func (p *AccountPool) planStartProbeLocked(account *Account, key string, lease *AccountLease) {
	if account.planProbes == nil {
		account.planProbes = make(map[string]*AccountLease, 1)
	}
	account.planProbes[key] = lease
	lease.planProbe = key
	p.accountChangedLocked(account)
}

// planEndProbeLocked 在占着复查的租约释放时收回标记（以 403 结束时记录已续期、成功时已清除，其他结局下一个请求再放）；调用方持有 p.mu
func (p *AccountPool) planEndProbeLocked(lease *AccountLease) {
	account, key := lease.account, lease.planProbe
	lease.planProbe = ""
	if account == nil || account.planProbes[key] != lease {
		return
	}
	delete(account.planProbes, key)
	if p.byID[account.ID] == account {
		p.accountChangedLocked(account)
	}
}

// planHoldUntilLocked 返回账户有试用档记录的模型被挡到的最晚时刻（UnixNano，补充池成员判定用）：与模型冷却同等看待，按冷却的通道口径
// （planModelHoldUntilLocked）逐个模型算，模型在账户每个可用通道上都被挡（试用档记录或冷却）才计入。TRIAL_PLAN_MODE=off 或没有记录时
// 为 0。调用方持有 p.mu
func (p *AccountPool) planHoldUntilLocked(account *Account) int64 {
	if p.plan.off || len(account.runtime.PlanLimits) == 0 {
		return 0
	}
	recheck := p.planRecheckLocked()
	var until int64
	for key := range account.runtime.PlanLimits {
		until = max(until, p.planModelHoldUntilLocked(account, cooldownModelID(key), recheck))
	}
	return until
}

// planModelHoldUntilLocked 返回模型在账户每个可用通道上都被挡到的时刻：各可用通道 max(冷却期限, 试用档记录挡到的时刻) 中最早的；没有可用
// 通道、或任一可用通道既没有冷却也没有生效的记录时为 0（只在 Playground 被拒、Build 仍能接的号与只在 Playground 冷却的号一样不算；
// Build 已关闭时残留的 build: 记录、目录里已没有的模型不算）。通道是否可用与 accountModelCoolingUntilLocked 相同；调用方持有 p.mu
func (p *AccountPool) planModelHoldUntilLocked(account *Account, modelID string, recheck time.Duration) int64 {
	until := int64(-1)
	if p.channelEnabledLocked(ChannelPlayground) && !p.modelVerifyChannelLocked(account, modelID) {
		if model, exists := accountModelLocked(account, modelID); exists && modelAllowedByTier(model, account.BenefitTier) {
			until = max(cooldownNanos(account.runtime.Cooldowns[modelID]), planLimitHoldNanos(account.runtime.PlanLimits, modelID, recheck))
			if until <= 0 {
				return 0
			}
		}
	}
	buildKey := ChannelCooldownScope(ChannelBuild, modelID)
	if p.buildGenerationOpenLocked(account) && p.buildSupportsModelLocked(account, modelID) && !p.modelVerifyChannelLocked(account, buildKey) {
		channelUntil := max(cooldownNanos(account.runtime.Cooldowns[buildKey]), planLimitHoldNanos(account.runtime.PlanLimits, buildKey, recheck))
		if channelUntil <= 0 {
			return 0
		}
		if until < 0 || channelUntil < until {
			until = channelUntil
		}
	}
	return max(until, 0)
}

// planLimitHoldNanos 返回一格记录挡到的时刻（UnixNano）：暂挡按 Until；没有待复查的长记录按最近一次被拒加复查天数（不复查时为最大值）；
// 待复查的长记录与没有记录时为 0
func planLimitHoldNanos(limits map[string]PlanLimit, key string, recheck time.Duration) int64 {
	limit, exists := limits[key]
	switch {
	case !exists || !limit.Short && limit.Recheck:
		return 0
	case limit.Short:
		return cooldownNanos(CooldownState{Until: limit.Until})
	case recheck <= 0:
		return math.MaxInt64
	default:
		return cooldownNanos(CooldownState{Until: limit.LastAt.Add(recheck)})
	}
}

// planNoteAccountLocked 在账户的记录变化（或载入）后更新暂挡到期的计时；调用方持有 p.mu（构造账户池时尚未共享，不必持锁）
func (p *AccountPool) planNoteAccountLocked(account *Account, now time.Time) {
	if account == nil {
		return
	}
	next := planNextShortExpiry(account, now)
	if next == 0 {
		if _, exists := p.plan.short[account]; !exists {
			return
		}
		delete(p.plan.short, account)
	} else {
		if p.plan.short == nil {
			p.plan.short = make(map[*Account]int64)
		}
		p.plan.short[account] = next
	}
	p.planScheduleWakeLocked()
}

// planNextShortExpiry 返回账户还没到期的暂挡里最早的到期时刻（UnixNano），没有时为 0
func planNextShortExpiry(account *Account, now time.Time) int64 {
	var next int64
	for _, limit := range account.runtime.PlanLimits {
		if limit.Short && limit.Until.After(now) {
			if until := limit.Until.UnixNano(); next == 0 || until < next {
				next = until
			}
		}
	}
	return next
}

// planScheduleWakeLocked 把计时器对准最早的暂挡到期时刻；没有暂挡时停掉；调用方持有 p.mu
func (p *AccountPool) planScheduleWakeLocked() {
	var earliest int64
	for _, until := range p.plan.short {
		if earliest == 0 || until < earliest {
			earliest = until
		}
	}
	if earliest == p.plan.wakeAt && (earliest == 0) == (p.plan.wake == nil) {
		return
	}
	if p.plan.wake != nil {
		p.plan.wake.Stop()
		p.plan.wake = nil
	}
	p.plan.wakeAt = earliest
	if earliest != 0 {
		p.plan.wake = time.AfterFunc(time.Until(time.Unix(0, earliest)), p.planWakeFired)
	}
}

// planWakeFired 在暂挡到期时更新这些账户的候选状态，并让按版本缓存的模型通道等重建
func (p *AccountPool) planWakeFired() {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	nowNanos := now.UnixNano()
	p.plan.wake, p.plan.wakeAt = nil, 0
	expired := false
	for account, until := range p.plan.short {
		if until > nowNanos {
			continue
		}
		if p.byID[account.ID] != account {
			delete(p.plan.short, account)
			continue
		}
		expired = true
		if next := planNextShortExpiry(account, now); next != 0 {
			p.plan.short[account] = next
		} else {
			delete(p.plan.short, account)
		}
		p.accountChangedLocked(account)
	}
	if expired {
		p.plan.version++
		p.eligibilityVersion++
		p.notifyLocked()
	}
	p.planScheduleWakeLocked()
}

// planRuntimeChangedLocked 在同步运行态时账户的试用档记录变化后调用（syncAccountRuntimeLocked）：作废按版本缓存的派生结果，更新暂挡计时；
// 已经不是待复查的格收回复查标记（租约仍在途，释放时不再动它）。调用方持有 p.mu，之后由调用方调用 accountChangedLocked
func (p *AccountPool) planRuntimeChangedLocked(account *Account) {
	p.plan.version++
	p.eligibilityVersion++
	for key, lease := range account.planProbes {
		if limit, exists := account.runtime.PlanLimits[key]; !exists || limit.Short || !limit.Recheck {
			delete(account.planProbes, key)
			if lease != nil && lease.planProbe == key {
				lease.planProbe = ""
			}
		}
	}
	p.planNoteAccountLocked(account, time.Now())
}

// planSucceededSince 判断账户在模型上（Playground 与 Build 两个通道的成功记录）有晚于 since 的成功
func planSucceededSince(access map[string]ModelAccess, modelID string, since time.Time) bool {
	for _, key := range []string{modelID, PlanKey(ChannelBuild, modelID)} {
		if record, exists := access[key]; exists && record.State == ModelAccessVerified && record.CheckedAt.After(since) {
			return true
		}
	}
	return false
}

// planFirstDenied 返回账户在模型上（任一通道）最早的首次被拒时间，没有记录时为零值
func planFirstDenied(limits map[string]PlanLimit, modelID string) time.Time {
	var first time.Time
	for _, key := range []string{modelID, PlanKey(ChannelBuild, modelID)} {
		if limit, exists := limits[key]; exists && (first.IsZero() || limit.FirstAt.Before(first)) {
			first = limit.FirstAt
		}
	}
	return first
}

// planOriginLocked 返回权益 tier 里模型的起点：同权益各账户在这个模型上最早的首次被拒时间，排第 PlanOriginRank 早的；不足 PlanOriginRank 个
// 账户时 formed 为假。self 为正在学到的账户，selfFirst 为它这次之后的首次被拒时间（代替内存里的记录）。调用方持有 p.mu
func (p *AccountPool) planOriginLocked(tier BenefitTier, modelID string, self *Account, selfFirst time.Time) (time.Time, bool) {
	var firsts []time.Time
	for _, account := range p.accounts {
		if account == nil || account.BenefitTier != tier || account == self {
			continue
		}
		if first := planFirstDenied(account.runtime.PlanLimits, modelID); !first.IsZero() {
			firsts = append(firsts, first)
		}
	}
	if self != nil && !selfFirst.IsZero() {
		firsts = append(firsts, selfFirst)
	}
	if len(firsts) < PlanOriginRank {
		return time.Time{}, false
	}
	slices.SortFunc(firsts, func(a, b time.Time) int { return a.Compare(b) })
	return firsts[PlanOriginRank-1], true
}

// planConfidentSince 返回判断“成功过”的起点：起点已形成时为起点，否则为 now 之前 planUnconfidentWindow
func planConfidentSince(origin time.Time, formed bool, now time.Time) time.Time {
	if formed {
		return origin
	}
	return now.Add(-planUnconfidentWindow)
}

// LearnPlanLimit 记下账户在模型这个通道上一次“订阅不含此模型”的 403（见文件开头的两档规则）。generation 与 checkedAt 为租约取得时的目录代际
// 与时刻：之后目录或权益变了、或被清除过时不写（Skip 写明原因）。TRIAL_PLAN_MODE=off 时照样记（不挡）。新学到的计入上游异常保险，
// 触发时在后台撤回这一批（结果的 Guard）
func (p *AccountPool) LearnPlanLimit(
	accountID string, modelID string, channel Channel, generation uint64, checkedAt time.Time, now time.Time,
) (PlanLearn, error) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	now = now.UTC()
	result := PlanLearn{Key: PlanKey(channel, modelID)}
	if p == nil || modelID == "" {
		return result, nil
	}
	var succeeded bool
	_, err := p.updateRuntime(accountID, func(account *Account, state *accountRuntimeState) (bool, func(*Account), error) {
		result = PlanLearn{Key: result.Key}
		if generation != account.modelAccessGeneration {
			result.Skip = "租约取得之后目录或权益已变"
			return false, nil, nil
		}
		if state.PlanClearedAt.After(checkedAt) {
			result.Skip = "租约取得之后清除过试用档记录"
			return false, nil, nil
		}
		existing, had := state.PlanLimits[result.Key]
		first := now
		if had {
			first = existing.FirstAt
		}
		selfFirst := planFirstDenied(state.PlanLimits, modelID)
		if selfFirst.IsZero() || first.Before(selfFirst) {
			selfFirst = first
		}
		origin, formed := p.planOriginLocked(account.BenefitTier, modelID, account, selfFirst)
		result.Confident = !planSucceededSince(state.ModelAccess, modelID, planConfidentSince(origin, formed, now))
		succeeded = planSucceededSince(state.ModelAccess, modelID, now.Add(-planGuardSuccessWindow))
		short := !result.Confident
		switch {
		case had && existing.Short:
			short = now.Sub(existing.FirstAt) < planEscalateGap
		case had:
			short = false
		}
		if guard := p.planGuardActiveLocked(modelID, now); guard != nil && (!guard.second || !result.Confident) {
			short, result.Guarded = true, true
		}
		limit := PlanLimit{FirstAt: first.UTC(), LastAt: now, Count: 1, Source: PlanSourceDenied}
		if had {
			limit.Count = existing.Count + 1
		}
		if short {
			limit.Short = true
			limit.Until = now.Add(planShortHold)
			if had && existing.Short && existing.Until.After(limit.Until) {
				limit.Until = existing.Until.UTC()
			}
		} else if recheck := p.planRecheckLocked(); recheck > 0 {
			limit.Until = now.Add(recheck)
		}
		if state.PlanLimits == nil {
			state.PlanLimits = make(map[string]PlanLimit, 1)
		}
		state.PlanLimits[result.Key] = limit
		result.Written, result.Renewed, result.Short, result.Until = true, had, limit.Short, limit.Until
		return true, nil, nil
	})
	if err != nil || !result.Written {
		return result, err
	}
	p.mu.Lock()
	trigger, reverts := p.planGuardObserveLocked(modelID, planGuardLearn{
		accountID: accountID, key: result.Key, lastAt: now, confident: result.Confident, succeeded: succeeded,
	}, now)
	p.mu.Unlock()
	if trigger != nil {
		result.Guard = trigger
		p.planGuardRevert(reverts, now.Add(planShortHold))
	}
	return result, nil
}

// planGuardActiveLocked 返回模型此刻生效的上游异常保险（没有时为 nil）；调用方持有 p.mu
func (p *AccountPool) planGuardActiveLocked(modelID string, now time.Time) *planGuard {
	guard := p.plan.guards[modelID]
	if guard == nil || !now.Before(guard.until) {
		return nil
	}
	return guard
}

// planGuardObserveLocked 把一次新学到记进模型的保险窗口，成立时触发：返回触发说明与要撤回的记录（第一次触发撤回窗口内全部，
// planGuardDay 内第二次只撤回没把握的）。调用方持有 p.mu
func (p *AccountPool) planGuardObserveLocked(modelID string, learn planGuardLearn, now time.Time) (*PlanGuardTrigger, []planGuardLearn) {
	if p.plan.guards == nil {
		p.plan.guards = make(map[string]*planGuard)
	}
	guard := p.plan.guards[modelID]
	if guard == nil {
		guard = &planGuard{}
		p.plan.guards[modelID] = guard
	}
	kept := guard.recent[:0]
	for _, item := range guard.recent {
		if now.Sub(item.lastAt) <= planGuardWindow && (item.accountID != learn.accountID || item.key != learn.key) {
			kept = append(kept, item)
		}
	}
	guard.recent = append(kept, learn)
	accounts := make(map[string]bool, len(guard.recent))
	for _, item := range guard.recent {
		accounts[item.accountID] = accounts[item.accountID] || item.succeeded
	}
	succeeded := 0
	for _, ok := range accounts {
		if ok {
			succeeded++
		}
	}
	if len(accounts) < planGuardAccounts || succeeded < planGuardSucceeded {
		return nil, nil
	}
	second := !guard.firstAt.IsZero() && now.Sub(guard.firstAt) < planGuardDay
	if !second {
		guard.firstAt = now
	}
	guard.second = second
	guard.until = now.Add(planGuardHold)
	var reverts []planGuardLearn
	for _, item := range guard.recent {
		if !second || !item.confident {
			reverts = append(reverts, item)
		}
	}
	guard.recent = nil
	return &PlanGuardTrigger{
		Model: modelID, Accounts: len(accounts), Succeeded: succeeded, Reverted: len(reverts), Second: second, Until: guard.until,
	}, reverts
}

// planGuardRevert 在后台把保险触发时窗口内新学到的长记录撤回成暂挡（挡到 until）：只改最近一次被拒还是那一次的格（之后续期或清除过的不动）。
// 登记为后台写入，WaitBackground 等它结束
func (p *AccountPool) planGuardRevert(reverts []planGuardLearn, until time.Time) {
	if len(reverts) == 0 {
		return
	}
	finish := p.background.begin()
	go func() {
		defer finish()
		for _, item := range reverts {
			_, _ = p.updateRuntime(item.accountID, func(_ *Account, state *accountRuntimeState) (bool, func(*Account), error) {
				limit, exists := state.PlanLimits[item.key]
				if !exists || !limit.LastAt.Equal(item.lastAt) || limit.Short {
					return false, nil, nil
				}
				limit.Short, limit.Until, limit.Recheck = true, until.UTC(), false
				state.PlanLimits[item.key] = limit
				return true, nil, nil
			})
		}
	}()
}

// SeedPlanLimits 按 403 登记给账户补种试用档记录（启动时与集群迁入时，见 app 的 seedPlanLimits）：只补最近一次被拒晚于账户最近一次清除、
// 而且这一格还没有记录的；只被拒过 1 次、起点以后成功过的挡 1 小时（从最近一次被拒起算），其余写长记录，最近一次被拒加复查天数已过的
// 标为待复查。ladder 不为空时（TRIAL_PLAN_MODE 不是 off）另删掉有记录的这几格上它认出的阶梯冷却。同一次写盘；不计入上游异常保险，
// 跑多次结果一样
func (p *AccountPool) SeedPlanLimits(
	accountID string, seeds []PlanSeed, ladder func(string, CooldownState) bool, now time.Time,
) (PlanSeedResult, error) {
	var result PlanSeedResult
	if p == nil || len(seeds) == 0 {
		return result, nil
	}
	now = now.UTC()
	_, err := p.updateRuntime(accountID, func(_ *Account, state *accountRuntimeState) (bool, func(*Account), error) {
		result = PlanSeedResult{}
		recheck := p.planRecheckLocked()
		changed := false
		for _, seed := range seeds {
			modelID := strings.TrimPrefix(strings.TrimSpace(seed.ModelID), "models/")
			if modelID == "" || seed.LastAt.IsZero() {
				continue
			}
			key := PlanKey(seed.Channel, modelID)
			if _, exists := state.PlanLimits[key]; exists {
				result.Existing++
			} else if !seed.LastAt.After(state.PlanClearedAt) {
				result.Cleared++
				continue
			} else {
				lastAt, firstAt := seed.LastAt.UTC(), seed.FirstAt.UTC()
				if firstAt.IsZero() || firstAt.After(lastAt) {
					firstAt = lastAt
				}
				limit := PlanLimit{FirstAt: firstAt, LastAt: lastAt, Count: max(seed.Count, 1), Source: PlanSourceSeed}
				since := planConfidentSince(seed.Origin, !seed.Origin.IsZero(), now)
				switch {
				case seed.Count <= 1 && planSucceededSince(state.ModelAccess, modelID, since):
					limit.Short, limit.Until = true, lastAt.Add(planShortHold)
					result.Short++
				case recheck <= 0:
				case now.Sub(lastAt) < recheck:
					limit.Until = lastAt.Add(recheck)
				default:
					limit.Until, limit.Recheck = lastAt.Add(recheck), true
					result.Recheck++
				}
				if state.PlanLimits == nil {
					state.PlanLimits = make(map[string]PlanLimit, len(seeds))
				}
				state.PlanLimits[key] = limit
				result.Written++
				changed = true
			}
			if ladder != nil {
				if cooldown, exists := state.Cooldowns[key]; exists && ladder(key, cooldown) {
					delete(state.Cooldowns, key)
					result.Ladders++
					changed = true
				}
			}
		}
		return changed, nil, nil
	})
	return result, err
}

// ClearPlanLimits 清除账户的试用档记录：models 为空时清全部，否则只清这些模型（两个通道）。清掉了记录时写下最近一次清除时间（之后迟到的
// 403 不写，启动播种不把它种回）。返回清除的格数
func (p *AccountPool) ClearPlanLimits(accountID string, models []string, now time.Time) (int, error) {
	if p == nil {
		return 0, ErrAccountNotFound
	}
	wanted := make(map[string]bool, len(models))
	for _, modelID := range models {
		if modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/"); modelID != "" {
			wanted[modelID] = true
		}
	}
	p.mu.Lock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		p.mu.Unlock()
		return 0, ErrAccountNotFound
	}
	found := planClearable(account.runtime.PlanLimits, wanted)
	p.mu.Unlock()
	if !found {
		return 0, nil
	}
	cleared := 0
	_, err := p.updateRuntime(accountID, func(_ *Account, state *accountRuntimeState) (bool, func(*Account), error) {
		cleared = 0
		for key := range state.PlanLimits {
			if len(wanted) == 0 || wanted[cooldownModelID(key)] {
				delete(state.PlanLimits, key)
				cleared++
			}
		}
		if cleared == 0 {
			return false, nil, nil
		}
		if len(state.PlanLimits) == 0 {
			state.PlanLimits = nil
		}
		state.PlanClearedAt = now.UTC()
		return true, nil, nil
	})
	if err != nil {
		return 0, err
	}
	return cleared, nil
}

// VoidPlanDenial 把账户最近一次清除时间推到 at（已不早于 at 时不动），返回是否改了。TRIAL_PLAN_MODE=off 时迟到的 403（LearnPlanLimit
// 跳过：租约取得之后清除过，或目录、权益已变）照旧登记（与改动前相同），登记的最近一次被拒（at）晚于清除时间，启动播种会把它种回；
// 推后清除时间让播种按清除之前的处理。learn 时这样的 403 不登记，不调用它。代价：at 之前取得、之后才返回这句 403 的租约同样按迟到跳过
// （off 时记录不挡；切回 learn 后再被拒一次即记下）
func (p *AccountPool) VoidPlanDenial(accountID string, at time.Time) (bool, error) {
	if p == nil {
		return false, nil
	}
	at = at.UTC()
	changed := false
	_, err := p.updateRuntime(accountID, func(_ *Account, state *accountRuntimeState) (bool, func(*Account), error) {
		changed = at.After(state.PlanClearedAt)
		if changed {
			state.PlanClearedAt = at
		}
		return changed, nil, nil
	})
	return changed && err == nil, err
}

// planClearable 判断记录表里有要清除的格（wanted 为空时为任一格）
func planClearable(limits map[string]PlanLimit, wanted map[string]bool) bool {
	for key := range limits {
		if len(wanted) == 0 || wanted[cooldownModelID(key)] {
			return true
		}
	}
	return false
}

// PlanLimitSucceeded 账户在模型这个通道上请求成功（checkedAt 为这次成功的租约取得时刻）：这一格有记录、租约晚于最近一次被拒时清掉它并写下
// 最近一次清除时间（租约早于最近一次被拒的，以较晚的 403 为准）。没有这一格记录时只取一次账户池锁。返回是否清掉
func (p *AccountPool) PlanLimitSucceeded(accountID string, modelID string, channel Channel, checkedAt time.Time) (bool, error) {
	if p == nil {
		return false, nil
	}
	key := PlanKey(channel, modelID)
	p.mu.Lock()
	account := p.byID[strings.TrimSpace(accountID)]
	limit, exists := PlanLimit{}, false
	if account != nil {
		limit, exists = account.runtime.PlanLimits[key]
	}
	p.mu.Unlock()
	if !exists || !checkedAt.After(limit.LastAt) {
		return false, nil
	}
	cleared := false
	_, err := p.updateRuntime(accountID, func(_ *Account, state *accountRuntimeState) (bool, func(*Account), error) {
		current, exists := state.PlanLimits[key]
		if cleared = exists && checkedAt.After(current.LastAt); !cleared {
			return false, nil, nil
		}
		delete(state.PlanLimits, key)
		if len(state.PlanLimits) == 0 {
			state.PlanLimits = nil
		}
		if now := time.Now().UTC(); now.After(state.PlanClearedAt) {
			state.PlanClearedAt = now
		}
		return true, nil, nil
	})
	return cleared && err == nil, err
}

// planCatalogLocked 在目录同步写盘时整理账户的试用档记录（SetCatalog 的同一次写盘）：权益档变了（之前读到过权益）时清除全部记录；
// 否则把最近一次被拒加复查天数已过的长记录标为待复查（到期等日常目录同步才放，自然错开）。返回是否改了运行态；调用方持有 p.mu
func (p *AccountPool) planCatalogLocked(state *accountRuntimeState, tier BenefitTier, now time.Time) bool {
	if len(state.PlanLimits) == 0 {
		return false
	}
	if state.CatalogFingerprint != "" && state.BenefitTier != tier {
		state.PlanLimits = nil
		state.PlanClearedAt = now.UTC()
		return true
	}
	recheck := p.planRecheckLocked()
	if recheck <= 0 {
		return false
	}
	changed := false
	for key, limit := range state.PlanLimits {
		if !limit.Short && !limit.Recheck && !now.Before(limit.LastAt.Add(recheck)) {
			limit.Recheck = true
			state.PlanLimits[key] = limit
			changed = true
		}
	}
	return changed
}

// PlanLimitKeys 返回有试用档记录的账户与它们的记录键（按键排序），供从 off 切回 learn 时删掉对应的阶梯冷却
func (p *AccountPool) PlanLimitKeys() map[string][]string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	keys := make(map[string][]string)
	for _, account := range p.accounts {
		if account == nil || len(account.runtime.PlanLimits) == 0 {
			continue
		}
		list := make([]string, 0, len(account.runtime.PlanLimits))
		for key := range account.runtime.PlanLimits {
			list = append(list, key)
		}
		sort.Strings(list)
		keys[account.ID] = list
	}
	return keys
}

// PlanLimitsOf 返回账户的试用档记录副本（键为记录键）；账户不存在或没有记录时为 nil
func (p *AccountPool) PlanLimitsOf(accountID string) map[string]PlanLimit {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return nil
	}
	return clonePlanLimits(account.runtime.PlanLimits)
}

// BenefitTiers 返回账户的真实权益（启动播种按权益算起点用）；不在账户池里的不返回
func (p *AccountPool) BenefitTiers(accountIDs []string) map[string]BenefitTier {
	tiers := make(map[string]BenefitTier, len(accountIDs))
	if p == nil {
		return tiers
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, accountID := range accountIDs {
		if account := p.byID[strings.TrimSpace(accountID)]; account != nil {
			tiers[accountID] = account.BenefitTier
		}
	}
	return tiers
}

// planRestrictedLocked 返回权益 tier（只算 Pro、Ultra）的渠道受限模型与它的起点：至少 planRestrictedMinAccounts 个同权益的号有这个模型的记录；
// 同权益里有号在起点以后成功过、它自己没有这个模型的记录；权益规则与目录的访问方式允许这个权益（Pro 不收 ULTRA_ONLY_MODELS 里的模型）。
// Free、Plus 的记录只挡它自己那一格，不参与。管理页分类按版本缓存它（见 plan_status.go 的 planClassViewLocked）。调用方持有 p.mu
func (p *AccountPool) planRestrictedLocked(tier BenefitTier) map[string]time.Time {
	if tier != BenefitTierPro && tier != BenefitTierUltra {
		return nil
	}
	firsts := make(map[string][]time.Time)
	for _, account := range p.accounts {
		if account == nil || account.BenefitTier != tier || len(account.runtime.PlanLimits) == 0 {
			continue
		}
		seen := make(map[string]bool, len(account.runtime.PlanLimits))
		for key := range account.runtime.PlanLimits {
			modelID := cooldownModelID(key)
			if seen[modelID] {
				continue
			}
			seen[modelID] = true
			firsts[modelID] = append(firsts[modelID], planFirstDenied(account.runtime.PlanLimits, modelID))
		}
	}
	restricted := make(map[string]time.Time)
	for modelID, times := range firsts {
		if len(times) < planRestrictedMinAccounts {
			continue
		}
		model, exists := p.playgroundModelLocked(modelID)
		if !exists {
			model = Model{ID: modelID}
		}
		if p.tierRules.maskFor(model)&tierBit(tier) == 0 || exists && !modelAllowedByTier(model, tier) {
			continue
		}
		slices.SortFunc(times, func(a, b time.Time) int { return a.Compare(b) })
		origin := times[PlanOriginRank-1]
		for _, account := range p.accounts {
			if account == nil || account.BenefitTier != tier || !planFirstDenied(account.runtime.PlanLimits, modelID).IsZero() {
				continue
			}
			if planSucceededSince(account.runtime.ModelAccess, modelID, origin) {
				restricted[modelID] = origin
				break
			}
		}
	}
	return restricted
}

// PlanRestrictedModels 返回权益 tier 的渠道受限模型（按模型 ID 排序），只用于认定试用档（已实测）与显示；Free、Plus 为空
func (p *AccountPool) PlanRestrictedModels(tier BenefitTier) []string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	restricted := p.planClassViewLocked().restrictedOf(tier)
	p.mu.Unlock()
	models := make([]string, 0, len(restricted))
	for modelID := range restricted {
		models = append(models, modelID)
	}
	sort.Strings(models)
	return models
}

// PlanTrialMeasured 返回账户是否认定为试用档（已实测）：Pro 或 Ultra，在同权益的某个渠道受限模型上有长记录（含待复查的）。与管理页的
// 分类、权益筛选与页头计数同一个判断（planClassLocked）
func (p *AccountPool) PlanTrialMeasured(accountID string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return false
	}
	class, _ := p.planClassLocked(account, p.planClassViewLocked())
	return class == PlanClassTrial
}
