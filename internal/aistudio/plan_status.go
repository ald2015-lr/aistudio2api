package aistudio

import (
	"slices"
	"sort"
	"strings"
	"time"
)

// 试用档的管理页分类（第 2 步，见 plan_limits.go）
//
// Pro、Ultra 账户分三类，口径与认定“试用档（已实测）”相同（渠道受限模型按权益分开算，见 planRestrictedLocked）：
//   - 试用档（trial）：在同权益的某个渠道受限模型上有长记录（含待复查的）；
//   - 付费（已实测）（paid）：在同权益的某个渠道受限模型上，起点以后成功过，而且现在没有这个模型的记录（与集合的第 2 条同一判断）；
//   - 未确认（unconfirmed）：其余的 Pro、Ultra（多半是还没调过这些模型）。
//
// Free、Plus 不分类（记录照样列出，只挡它自己那一格）。账户状态（AccountStatus.PlanClass、PlanEvidence、PlanLimits）、/api/status 的
// 试用档计数（PlanClassCounts）与 PlanTrialMeasured 都经 planClassLocked 判断，管理页的权益筛选、页头计数与权益标签都按账户状态里的
// 分类计数，几处数字同一来源。TRIAL_PLAN_MODE=off 时分类照算（记录照记），只是不挡，管理页另标“未生效”。
// 分类要按权益汇总全部账户（渠道受限模型与它的起点），按版本缓存在 planState.classView：试用档记录、权益、账户增删、目录与权益规则任一
// 变化时重算；只有运行态（成功记录、冷却等）变化时，账户多于 statusCacheMinAccounts 的号池沿用不到 statusCacheTTL 的旧汇总（与状态列表的
// 缓存同一口径：运行态每秒变化多次，每次都重扫全部账户会长时间占用账户池锁），账户少时立即重算。状态列表在账户池锁内逐个账户构建，同一次
// 构建只汇总一次；状态接口的计数直接读汇总里的数，不逐个访问账户

// PlanClass 为 Pro、Ultra 账户的试用档分类
type PlanClass string

const (
	// PlanClassPaid 为付费（已实测）：在同权益的某个渠道受限模型上起点以后成功过，现在没有这个模型的记录
	PlanClassPaid PlanClass = "paid"
	// PlanClassTrial 为试用档（已实测）：在同权益的某个渠道受限模型上有长记录
	PlanClassTrial PlanClass = "trial"
	// PlanClassUnconfirmed 为未确认：其余的 Pro、Ultra
	PlanClassUnconfirmed PlanClass = "unconfirmed"
)

const (
	// PlanBasisDenied 为分类依据是实测被拒（试用档：渠道受限模型上的长记录）
	PlanBasisDenied = "denied"
	// PlanBasisSucceeded 为分类依据是实测成功（付费（已实测）：渠道受限模型上起点以后的成功）
	PlanBasisSucceeded = "succeeded"
)

// PlanEvidence 为分类的依据（认出方式）：Basis 为 PlanBasisDenied 时是认出试用档的那一格（渠道受限模型上的长记录里最近一次被拒的：模型、
// 通道、最近一次被拒的时间与次数）；为 PlanBasisSucceeded 时是起点以后成功过的渠道受限模型、成功所在通道与最近一次成功的时间（Count 为 0）
type PlanEvidence struct {
	Basis   string    `json:"basis"`
	Model   string    `json:"model"`
	Channel Channel   `json:"channel,omitempty"`
	At      time.Time `json:"at"`
	Count   int       `json:"count,omitempty"`
}

// PlanLimitStatus 为账户状态里的一格试用档记录（按模型、通道排序）：FirstAt、LastAt、Count 为首次与最近一次被拒的时间与次数；Short 为
// 1 小时暂挡（Until 为挡到的时刻）；长记录的 Until 为复查日（最近一次被拒加当前的复查天数，不复查时为零值），Recheck 为已到期、等下一个
// 请求放行一次复查；Restricted 为模型在同权益的渠道受限模型集合里（长记录即据此认作试用档）；Source 为来源（403 或启动播种）
type PlanLimitStatus struct {
	Model      string    `json:"model"`
	Channel    Channel   `json:"channel"`
	FirstAt    time.Time `json:"first_at"`
	LastAt     time.Time `json:"last_at"`
	Count      int       `json:"count"`
	Short      bool      `json:"short,omitempty"`
	Until      time.Time `json:"until,omitzero"`
	Recheck    bool      `json:"recheck,omitempty"`
	Restricted bool      `json:"restricted,omitempty"`
	Source     string    `json:"source,omitempty"`
}

// PlanClassCounts 为状态接口（/api/status）的试用档计数：ProTrial、UltraTrial 为认作试用档的 Pro、Ultra 账户数（与账户状态的 PlanClass
// 同一判断），Limited 为有试用档记录的账户数（各权益）；Off 为 TRIAL_PLAN_MODE=off（分类照算，记录不挡）
type PlanClassCounts struct {
	ProTrial, UltraTrial, Limited int
	Off                           bool
}

// planClassView 为一次分类用到的按权益汇总：pro、ultra 为各自的渠道受限模型与起点；limited 为有试用档记录的账户，proTrial、ultraTrial
// 为其中认作试用档的 Pro、Ultra 账户数；epoch 在渠道受限模型或起点与上一份不同时加一（账户的分类只取决于这两份集合与账户自己的运行态，
// 见 planStatusCacheCheckLocked）；at 为计算时刻，其余为计算时各版本号（见 planClassViewLocked）
type planClassView struct {
	pro, ultra                                               map[string]time.Time
	limited                                                  []*Account
	proTrial, ultraTrial                                     int
	epoch                                                    uint64
	at                                                       time.Time
	plan, runtime, eligibility, accounts, catalog, tierRules uint64
}

// restrictedOf 返回权益 tier 的渠道受限模型与起点；Free、Plus 为 nil
func (view *planClassView) restrictedOf(tier BenefitTier) map[string]time.Time {
	switch tier {
	case BenefitTierPro:
		return view.pro
	case BenefitTierUltra:
		return view.ultra
	default:
		return nil
	}
}

// planClassViewLocked 返回当前的按权益汇总：试用档记录、权益、账户增删、目录与权益规则的版本都没变，运行态也没变（或账户多于
// statusCacheMinAccounts、汇总不到 statusCacheTTL）时复用，否则重算（O(账户数)）。调用方持有 p.mu
func (p *AccountPool) planClassViewLocked() *planClassView {
	view := p.plan.classView
	now := time.Now()
	if view != nil && view.plan == p.plan.version && view.eligibility == p.eligibilityVersion && view.accounts == p.accountsVersion &&
		view.catalog == p.catalogVersion && view.tierRules == p.tierRulesVersion &&
		(view.runtime == p.plan.runtimeSeq || len(p.accounts) > statusCacheMinAccounts && now.Sub(view.at) < statusCacheTTL) {
		return view
	}
	previous := view
	view = &planClassView{
		pro: p.planRestrictedLocked(BenefitTierPro), ultra: p.planRestrictedLocked(BenefitTierUltra), at: now,
		plan: p.plan.version, runtime: p.plan.runtimeSeq, eligibility: p.eligibilityVersion,
		accounts: p.accountsVersion, catalog: p.catalogVersion, tierRules: p.tierRulesVersion,
	}
	if previous != nil {
		view.epoch = previous.epoch
		if !planRestrictedEqual(previous.pro, view.pro) || !planRestrictedEqual(previous.ultra, view.ultra) {
			view.epoch++
		}
	}
	for _, account := range p.accounts {
		if account == nil || len(account.runtime.PlanLimits) == 0 {
			continue
		}
		view.limited = append(view.limited, account)
		if class, _ := p.planClassLocked(account, view); class == PlanClassTrial && account.BenefitTier == BenefitTierPro {
			view.proTrial++
		} else if class == PlanClassTrial {
			view.ultraTrial++
		}
	}
	p.plan.classView = view
	return view
}

// planRestrictedEqual 判断两份渠道受限模型集合相同（起点按时刻比较）
func planRestrictedEqual(left, right map[string]time.Time) bool {
	if len(left) != len(right) {
		return false
	}
	for modelID, origin := range left {
		if other, exists := right[modelID]; !exists || !other.Equal(origin) {
			return false
		}
	}
	return true
}

// planStatusCacheCheckLocked 在 Status() 取缓存的状态列表之前调用：按权益汇总的渠道受限模型或起点变了（别的账户被拒、清除或成功使它变化）时
// 作废缓存的列表。缓存里各账户的分类按当时的汇总算，账户自己的运行态变化时就地更新（refreshStatusEntryLocked），只有汇总变化影响别的账户，
// 这里统一作废，列表与单个账户状态、状态接口的计数一致。调用方持有 p.mu
func (p *AccountPool) planStatusCacheCheckLocked() {
	if view := p.planClassViewLocked(); view.epoch != p.plan.statusEpoch {
		p.invalidateStatusLocked()
		p.plan.statusEpoch = view.epoch
	}
}

// planClassTier 判断权益分试用档（只有 Pro、Ultra）
func planClassTier(tier BenefitTier) bool {
	return tier == BenefitTierPro || tier == BenefitTierUltra
}

// planClassLocked 返回账户的试用档分类与依据（见文件开头）：Free、Plus 为空。按模型 ID 排序逐个看，依据取最近的一次（时刻相同时取排在前面的）。
// 调用方持有 p.mu
func (p *AccountPool) planClassLocked(account *Account, view *planClassView) (PlanClass, *PlanEvidence) {
	if account == nil || account.BenefitTier != BenefitTierPro && account.BenefitTier != BenefitTierUltra {
		return "", nil
	}
	restricted := view.restrictedOf(account.BenefitTier)
	var trial *PlanEvidence
	for _, key := range sortedPlanKeys(account.runtime.PlanLimits) {
		limit := account.runtime.PlanLimits[key]
		modelID := cooldownModelID(key)
		if _, ok := restricted[modelID]; !ok || limit.Short {
			continue
		}
		if trial == nil || limit.LastAt.After(trial.At) {
			trial = &PlanEvidence{Basis: PlanBasisDenied, Model: modelID, Channel: planKeyChannel(key), At: limit.LastAt, Count: limit.Count}
		}
	}
	if trial != nil {
		return PlanClassTrial, trial
	}
	var paid *PlanEvidence
	models := make([]string, 0, len(restricted))
	for modelID := range restricted {
		models = append(models, modelID)
	}
	sort.Strings(models)
	for _, modelID := range models {
		if !planFirstDenied(account.runtime.PlanLimits, modelID).IsZero() {
			continue
		}
		origin := restricted[modelID]
		for _, channel := range []Channel{ChannelPlayground, ChannelBuild} {
			record, exists := account.runtime.ModelAccess[PlanKey(channel, modelID)]
			if !exists || record.State != ModelAccessVerified || !record.CheckedAt.After(origin) {
				continue
			}
			if paid == nil || record.CheckedAt.After(paid.At) {
				paid = &PlanEvidence{Basis: PlanBasisSucceeded, Model: modelID, Channel: channel, At: record.CheckedAt}
			}
		}
	}
	if paid != nil {
		return PlanClassPaid, paid
	}
	return PlanClassUnconfirmed, nil
}

// planLimitStatusesLocked 返回账户的试用档记录列表（按模型、通道排序），没有记录时为 nil；长记录的复查日按当前的复查天数算。调用方持有 p.mu
func (p *AccountPool) planLimitStatusesLocked(account *Account, view *planClassView) []PlanLimitStatus {
	if len(account.runtime.PlanLimits) == 0 {
		return nil
	}
	restricted := view.restrictedOf(account.BenefitTier)
	recheck := p.planRecheckLocked()
	statuses := make([]PlanLimitStatus, 0, len(account.runtime.PlanLimits))
	for _, key := range sortedPlanKeys(account.runtime.PlanLimits) {
		limit := account.runtime.PlanLimits[key]
		modelID := cooldownModelID(key)
		_, inSet := restricted[modelID]
		status := PlanLimitStatus{
			Model: modelID, Channel: planKeyChannel(key), FirstAt: limit.FirstAt, LastAt: limit.LastAt, Count: limit.Count,
			Short: limit.Short, Recheck: !limit.Short && limit.Recheck, Restricted: inSet, Source: limit.Source,
		}
		switch {
		case limit.Short:
			status.Until = limit.Until
		case recheck > 0:
			status.Until = limit.LastAt.Add(recheck)
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// sortedPlanKeys 返回记录键按模型、通道（Playground 在前）排序
func sortedPlanKeys(limits map[string]PlanLimit) []string {
	keys := make([]string, 0, len(limits))
	for key := range limits {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(left, right string) int {
		if order := strings.Compare(cooldownModelID(left), cooldownModelID(right)); order != 0 {
			return order
		}
		return planChannelRank(planKeyChannel(left)) - planChannelRank(planKeyChannel(right))
	})
	return keys
}

// planChannelRank 为记录列表里通道的先后：Playground 在前
func planChannelRank(channel Channel) int {
	if channel == ChannelBuild {
		return 1
	}
	return 0
}

// planKeyChannel 返回记录键的通道：build:<模型> 为 Build，其余为 Playground
func planKeyChannel(key string) Channel {
	if strings.HasPrefix(key, string(ChannelBuild)+":") {
		return ChannelBuild
	}
	return ChannelPlayground
}

// PlanClassCounts 一次加锁返回状态接口的试用档计数（读按权益汇总里的数，与账户状态的 PlanClass 同一判断，不逐个访问账户）
func (p *AccountPool) PlanClassCounts() PlanClassCounts {
	if p == nil {
		return PlanClassCounts{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	view := p.planClassViewLocked()
	return PlanClassCounts{ProTrial: view.proTrial, UltraTrial: view.ultraTrial, Limited: len(view.limited), Off: p.plan.off}
}

// planCatalogCount 为管理页目录里一个模型的试用档计数（见 CatalogModels）：limited 为在这个模型上有挡着的记录（长记录，或还没到期的
// 暂挡，任一通道）的启用 Pro、Ultra 账户数（试用档实测不可用）；serving 为能接这个模型普通生成请求的启用账户数（各权益；目录、权益规则与
// 试用档闸门都允许，不看状态与冷却，待复查的格按能接算）；blocked 为只因试用档记录接不了的启用 Pro、Ultra 账户数（试用档不派，
// TRIAL_PLAN_MODE=off 时为 0）。试用档只对 Pro、Ultra 定义：Free、Plus 的记录照样挡它自己那一格、照样在账户行列出与清除，但不进这两个数，
// 只有 Free、Plus 有记录的模型（如 argon 这类付费模型）不标“试用档实测不可用”，免得看成试用档 Pro 也不能用它
type planCatalogCount struct {
	limited, serving, blocked int
}

// planCatalogMemo 为按版本缓存的管理页目录计数：试用档记录（含暂挡到期）、资格（目录、权益、启用）、账户增删、目录与权益规则任一变化时重算
type planCatalogMemo struct {
	counts                                          map[string]planCatalogCount
	plan, eligibility, accounts, catalog, tierRules uint64
}

// planCatalogCountsLocked 返回有试用档记录的模型的计数（键为模型 ID），没有记录时为 nil：只为这几个模型逐个账户核对，别的模型不多花时间；
// 按版本缓存（planState.catalogMemo），模型目录每次推送都要整理，版本没变时不重扫。调用方持有 p.mu
func (p *AccountPool) planCatalogCountsLocked(now time.Time) map[string]planCatalogCount {
	if memo := p.plan.catalogMemo; memo != nil && memo.plan == p.plan.version && memo.eligibility == p.eligibilityVersion &&
		memo.accounts == p.accountsVersion && memo.catalog == p.catalogVersion && memo.tierRules == p.tierRulesVersion {
		return memo.counts
	}
	memo := &planCatalogMemo{
		plan: p.plan.version, eligibility: p.eligibilityVersion, accounts: p.accountsVersion, catalog: p.catalogVersion,
		tierRules: p.tierRulesVersion,
	}
	memo.counts = p.planCatalogScanLocked(now)
	p.plan.catalogMemo = memo
	return memo.counts
}

// planCatalogScanLocked 逐个账户算 planCatalogCountsLocked 的计数（有记录的账户取自按权益汇总）；调用方持有 p.mu
func (p *AccountPool) planCatalogScanLocked(now time.Time) map[string]planCatalogCount {
	var counts map[string]planCatalogCount
	for _, account := range p.planClassViewLocked().limited {
		if !account.Config.Enabled || len(account.runtime.PlanLimits) == 0 || !planClassTier(account.BenefitTier) {
			continue
		}
		seen := make(map[string]bool, len(account.runtime.PlanLimits))
		for key, limit := range account.runtime.PlanLimits {
			modelID := cooldownModelID(key)
			if seen[modelID] || limit.Short && !now.Before(limit.Until) {
				continue
			}
			seen[modelID] = true
			if counts == nil {
				counts = make(map[string]planCatalogCount)
			}
			count := counts[modelID]
			count.limited++
			counts[modelID] = count
		}
	}
	if len(counts) == 0 {
		return nil
	}
	// 与按版本缓存的模型通道同一口径：待复查的格按能接算，不看此刻有没有复查在途。steady 是选号闸门也读的全局标记，算完恢复原值
	// （不直接写 false，被嵌套调用时不改外层的状态）；漏恢复时复查单飞失效，见 TestPlanCatalogCountsKeepRecheckSingleFlight
	steady := p.plan.steady
	p.plan.steady = true
	defer func() { p.plan.steady = steady }()
	for modelID, count := range counts {
		selection := AccountSelection{ModelID: modelID, Method: "generateContent"}
		for _, account := range p.accounts {
			if account == nil || !account.Config.Enabled {
				continue
			}
			if p.accountSupportsAnyChannelLocked(account, selection) {
				count.serving++
			} else if planClassTier(account.BenefitTier) && p.planLimitedLocked(account, selection) {
				count.blocked++
			}
		}
		counts[modelID] = count
	}
	return counts
}
