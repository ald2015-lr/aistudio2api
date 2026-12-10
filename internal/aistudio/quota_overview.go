package aistudio

import (
	"errors"
	"math"
	"slices"
	"strings"
	"time"
)

// 号池额度一览（docs/upstream-port.md 第七节“并入 P3：号池额度一览”）：按（号池，模型）统计候选账号此刻可用、冷却、用尽、
// 403/验证与其他冷却的个数和最早恢复时间。上游不给剩余次数，只能看出用尽与否和恢复时间。
//
// 统计只读候选索引里已有的候选集（调度增量维护的成员与冷却期限），一次持锁扫完：不新建、不重建候选集，不更新 lastUsed，
// 不弹出已到期的冷却（按 now 判断已到期的算可用，与先到期再统计的结果相同）。冷却原因在锁内逐个读要 10～20 毫秒（1.5 万个账户、
// 1.2 万个冷却），因此候选集另存与 until 平行的类别数组 class，由 candidateStateLocked 在写 until 时一并算出，统计时只扫两个数组

// CooldownClass 为冷却原因的类别，按决定账户恢复时间的那一条冷却（见 candidateStateLocked）
type CooldownClass uint8

const (
	// CooldownClassNone 为没有冷却（或不是候选）
	CooldownClassNone CooldownClass = iota
	// CooldownClassDaily 用尽：每日限额（含“与另一通道共用额度，同步冷却”）
	CooldownClassDaily
	// CooldownClassRate 冷却：分钟限额、限流（含连续限流逐级、出口限流短冷却、按账号冷却、出口限流撤回）
	CooldownClassRate
	// CooldownClassForbidden 403 无权限与需要验证账号（单模型 403、多模型连续 403 自动暂停、整户与单模型的需要验证）
	CooldownClassForbidden
	// CooldownClassOther 其他（疑似登录失效等待复核、暂时故障 30 秒等）
	CooldownClassOther
)

const (
	// ForbiddenModelReasonPrefix 为单模型 403 冷却原因的固定开头（app 的 forbidden_guard.go 写入，认证文件更新后按它清除）。
	// 已持久化的冷却只能按这串逐字识别：不能改动文字
	ForbiddenModelReasonPrefix = "无权限（模型）: "
	// ForbiddenPauseReasonSuffix 为多模型连续 403 自动暂停与两种需要验证账号的冷却原因的固定结尾（VerifyRequiredPauseReason、
	// ModelVerifyRequiredReason 都以它结尾）。已持久化的冷却只能按这串逐字识别：不能改动文字
	ForbiddenPauseReasonSuffix = "次返回 403 无权限，自动暂停"
)

// CooldownClassOf 返回冷却原因的类别：先看 403（单模型 403 的开头、自动暂停与需要验证账号的结尾），再看每日限额（开头，
// 含共用额度的同步冷却），再看分钟限额与限流（裸类型名或“类型: 原文”，见 rateCooldownReason），其余为其他
func CooldownClassOf(reason string) CooldownClass {
	switch {
	case strings.HasPrefix(reason, ForbiddenModelReasonPrefix) || strings.HasSuffix(reason, ForbiddenPauseReasonSuffix):
		return CooldownClassForbidden
	case strings.HasPrefix(reason, DailyQuotaKind):
		return CooldownClassDaily
	case reason == MinuteQuotaKind || reason == RateLimitKind || rateCooldownReason(reason):
		return CooldownClassRate
	default:
		return CooldownClassOther
	}
}

// QuotaOverviewRow 为一个（号池，模型）的统计。Pool 为账户所在号池（分区：普通、Pro、Ultra），不是请求入口；
// Total = 其余五项之和。Available 含正在忙、每分钟窗口已满与出口限流中的账户（只看冷却）；RecoverAt 为冷却中候选最早的恢复时间
// （与 ClassifyCandidates 的 EarliestCooldown 同口径），ExhaustedUntil、CoolingUntil 为用尽、冷却两类各自最早的恢复时间；零值为没有
type QuotaOverviewRow struct {
	Pool    PoolScope
	ModelID string

	Total, Available, Exhausted, Cooling, Forbidden, Other int

	RecoverAt, ExhaustedUntil, CoolingUntil time.Time
}

// QuotaOverview 为一次统计的结果。Rows 含本次扫到的每一个（号池，模型），Total 可以为 0（集存在但没有候选），按号池（普通、Pro、
// Ultra）再按模型排；Sets 为扫描的候选集数，Hold 为持锁时长（lockClock）。时间都是 UTC
type QuotaOverview struct {
	At   time.Time
	Rows []QuotaOverviewRow
	Sets int
	Hold time.Duration
}

// ErrQuotaOverviewUnavailable 表示候选索引还没有建立（服务刚启动、还没有调度过）或已作废（账户增删、通道或号池规则变化等），
// 统计不为它建立索引：调用方保留上一次的结果，稍后再试
var ErrQuotaOverviewUnavailable = errors.New("候选索引还没有建立或已作废")

// quotaOverviewPartitions 为一览的号池顺序：普通、Pro、Ultra
var quotaOverviewPartitions = [...]PoolScope{PoolScopeNormal, PoolScopePro, PoolScopeUltra}

// quotaOverviewCounts 为扫描时的累加结果：恢复时间为 UnixNano，0 为没有
type quotaOverviewCounts struct {
	pool                                    PoolScope
	model                                   string
	total, available, exhausted, cooling    int
	forbidden, other                        int
	recoverAt, exhaustedUntil, coolingUntil int64
}

// quotaOverviewScan 为一个要扫描的候选集：exact 为号池正好是一个分区的集，结果写进 counts[slot[分区]]；
// 覆盖多个分区的集（不限号池、普通与 Ultra 号池）只为没有对应分区精确集、按号池规则有权益属于它的分区统计，按账户权益推导分区后写进对应的槽
type quotaOverviewScan struct {
	set   *candidateSet
	model string
	exact bool
	slot  [PoolScopeCount]int // 分区 → counts 下标，-1 为不统计
}

// QuotaOverview 一次持锁统计候选索引里每个规范生成候选集（generateContent、没有能力与资格范围限定、不限定通道）的额度状态。
// 只读：不建立或重建候选集，不更新 lastUsed、不弹出到期冷却、不标热账户；索引不存在或账户版本不符时返回 ErrQuotaOverviewUnavailable。
// 普通、Pro、Ultra 号池的候选集按原样统计；不限号池与“普通与 Ultra 号池”的候选集只为同一模型没有精确集、按当前号池规则有权益
// 属于它的分区统计（不限号池优先；PRO_POOL=false 时不推导 Pro）。
// 统计的是调度增量维护的成员与冷却期限：账户自身的变化立即反映，Build 通道依赖其他账户 Playground 目录的部分在该模型下一次被请求
// 或预热分类时更新
func (p *AccountPool) QuotaOverview(now time.Time) (QuotaOverview, error) {
	if p == nil {
		return QuotaOverview{}, ErrQuotaOverviewUnavailable
	}
	nowNanos := now.UnixNano()
	counts, sets, hold, err := p.quotaOverviewLocked(nowNanos)
	if err != nil {
		return QuotaOverview{}, err
	}
	rows := make([]QuotaOverviewRow, 0, len(counts))
	for _, count := range counts {
		rows = append(rows, QuotaOverviewRow{
			Pool: count.pool, ModelID: count.model,
			Total: count.total, Available: count.available, Exhausted: count.exhausted, Cooling: count.cooling,
			Forbidden: count.forbidden, Other: count.other,
			RecoverAt: quotaOverviewTime(count.recoverAt), ExhaustedUntil: quotaOverviewTime(count.exhaustedUntil),
			CoolingUntil: quotaOverviewTime(count.coolingUntil),
		})
	}
	slices.SortFunc(rows, func(left, right QuotaOverviewRow) int {
		if order := quotaOverviewPoolOrder(left.Pool) - quotaOverviewPoolOrder(right.Pool); order != 0 {
			return order
		}
		return strings.Compare(left.ModelID, right.ModelID)
	})
	return QuotaOverview{At: now.UTC(), Rows: rows, Sets: sets, Hold: hold}, nil
}

// quotaOverviewLocked 加锁一次，规划并扫描候选集，返回累加结果、扫描的集数与持锁时长；只有加锁本身是修改
func (p *AccountPool) quotaOverviewLocked(nowNanos int64) (counts []quotaOverviewCounts, sets int, hold time.Duration, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	start := lockClock()
	// 先于解锁执行（defer 后进先出）
	defer func() { hold = lockClock() - start }()
	index := p.sched
	if index == nil || index.accountsVersion != p.accountsVersion || len(index.tier) != len(p.accounts) {
		return nil, 0, 0, ErrQuotaOverviewUnavailable
	}
	scans, counts := p.quotaOverviewPlanLocked(index)
	for _, scan := range scans {
		if scan.exact {
			scanExactQuotaSet(scan.set, &counts[scan.slot[scan.set.key.pool]], nowNanos)
		} else {
			p.scanCoveringQuotaSet(index, scan, counts, nowNanos)
		}
	}
	return counts, len(scans), 0, nil
}

// quotaOverviewPlanLocked 选出要扫描的候选集并为每个（号池，模型）分好累加槽，按（模型，号池）排；调用方持有 p.mu
func (p *AccountPool) quotaOverviewPlanLocked(index *schedulingIndex) ([]quotaOverviewScan, []quotaOverviewCounts) {
	type modelSets struct {
		exact       [PoolScopeCount]*candidateSet
		all, normal *candidateSet // 不限号池、普通与 Ultra 号池
	}
	byModel := make(map[string]*modelSets)
	for key, set := range index.sets {
		if !quotaOverviewCanonical(key) || len(set.until) != len(p.accounts) || len(set.class) != len(set.until) {
			continue
		}
		entry := byModel[key.modelID]
		if entry == nil {
			entry = &modelSets{}
			byModel[key.modelID] = entry
		}
		switch key.pool {
		case PoolScopeNormal, PoolScopeUltra, PoolScopePro:
			entry.exact[key.pool] = set
		case PoolScopeAll:
			entry.all = set
		case PoolScopeNormalUltra:
			entry.normal = set
		}
	}
	models := make([]string, 0, len(byModel))
	for model := range byModel {
		models = append(models, model)
	}
	slices.Sort(models)
	var scans []quotaOverviewScan
	var counts []quotaOverviewCounts
	for _, model := range models {
		entry := byModel[model]
		var covering [2]quotaOverviewScan // 0 不限号池，1 普通与 Ultra 号池
		for at := range covering {
			covering[at] = quotaOverviewScan{model: model}
			for partition := range covering[at].slot {
				covering[at].slot[partition] = -1
			}
		}
		covering[0].set, covering[1].set = entry.all, entry.normal
		for _, partition := range quotaOverviewPartitions {
			slot := len(counts)
			switch {
			case entry.exact[partition] != nil:
				scan := quotaOverviewScan{set: entry.exact[partition], model: model, exact: true}
				scan.slot[partition] = slot
				scans = append(scans, scan)
			case p.rules.tiers[partition] == 0:
				// 按当前号池规则没有权益属于这个分区（PRO_POOL=false 时的 Pro）：覆盖集推导不出它的成员，
				// 不为一行总是 0 的统计扫一遍覆盖集
				continue
			case entry.all != nil:
				covering[0].slot[partition] = slot
			case entry.normal != nil && PoolScopeNormalUltra.Contains(partition):
				covering[1].slot[partition] = slot
			default:
				continue
			}
			counts = append(counts, quotaOverviewCounts{pool: partition, model: model})
		}
		for _, scan := range covering {
			if scan.set == nil {
				continue
			}
			for _, slot := range scan.slot {
				if slot >= 0 {
					scans = append(scans, scan)
					break
				}
			}
		}
	}
	return scans, counts
}

// quotaOverviewCanonical 判断候选集是否为规范的生成选择：generateContent、没有能力与资格范围限定、不限定或优先通道、不是 Build 试探，
// 号池为普通、Pro、Ultra、不限号池或普通与 Ultra 号池（补充池等跳过）
func quotaOverviewCanonical(key selectionKey) bool {
	if key.modelID == "" || key.method != "generateContent" || key.capability != "" || key.accessScope != "" ||
		key.playgroundOnly || key.buildOnly || key.playgroundFirst || key.buildProbe {
		return false
	}
	switch key.pool {
	case PoolScopeNormal, PoolScopeUltra, PoolScopePro, PoolScopeAll, PoolScopeNormalUltra:
		return true
	default:
		return false
	}
}

// scanExactQuotaSet 统计精确集的全部成员：没有冷却成员时（可用数等于成员数）不扫数组。1.5 万个下标的热循环：计数与最早时间都是
// 局部变量（放在结构体里每次都要读写内存）；最早时间用很少成立的比较分支更新，不用 min（条件传送让每一步都等上一步的结果），
// 总的最早恢复时间最后由四类各自的最早时间求出
func scanExactQuotaSet(set *candidateSet, count *quotaOverviewCounts, nowNanos int64) {
	if len(set.available) == set.members {
		count.total, count.available = set.members, set.members
		return
	}
	until := set.until
	class := set.class[:len(until)]
	var available, exhausted, cooling, forbidden, other int
	exhaustedUntil, coolingUntil, forbiddenUntil, otherUntil := int64(math.MaxInt64), int64(math.MaxInt64), int64(math.MaxInt64), int64(math.MaxInt64)
	for position, value := range until {
		if value <= nowNanos {
			// 0 非候选；-1 没有冷却与已到期的冷却都算可用
			if value != 0 {
				available++
			}
			continue
		}
		switch class[position] {
		case CooldownClassDaily:
			exhausted++
			if value < exhaustedUntil {
				exhaustedUntil = value
			}
		case CooldownClassRate:
			cooling++
			if value < coolingUntil {
				coolingUntil = value
			}
		case CooldownClassForbidden:
			forbidden++
			if value < forbiddenUntil {
				forbiddenUntil = value
			}
		default:
			other++
			if value < otherUntil {
				otherUntil = value
			}
		}
	}
	total := available + exhausted + cooling + forbidden + other
	scan := quotaOverviewScanner{
		total: total, available: available, exhausted: exhausted, cooling: cooling, forbidden: forbidden, other: other,
		recoverAt: min(exhaustedUntil, coolingUntil, forbiddenUntil, otherUntil), exhaustedUntil: exhaustedUntil, coolingUntil: coolingUntil,
	}
	scan.into(count)
}

// scanCoveringQuotaSet 统计覆盖多个分区的集：按账户权益推导分区（与 inPoolLocked 同一张表），只统计要的分区；调用方持有 p.mu
func (p *AccountPool) scanCoveringQuotaSet(index *schedulingIndex, scan quotaOverviewScan, counts []quotaOverviewCounts, nowNanos int64) {
	var scanners [PoolScopeCount]quotaOverviewScanner
	for partition := range scanners {
		scanners[partition] = quotaOverviewScanner{recoverAt: math.MaxInt64, exhaustedUntil: math.MaxInt64, coolingUntil: math.MaxInt64}
	}
	until := scan.set.until
	class := scan.set.class[:len(until)]
	tier := index.tier[:len(until)]
	for position, value := range until {
		if value == 0 {
			continue
		}
		if partition := p.rules.partitionOf(tier[position]); scan.slot[partition] >= 0 {
			scanners[partition].add(value, class[position], nowNanos)
		}
	}
	for partition, slot := range scan.slot {
		if slot >= 0 {
			scanners[partition].into(&counts[slot])
		}
	}
}

// quotaOverviewScanner 为扫描覆盖集时每个分区的累加：恢复时间以 math.MaxInt64 表示没有
type quotaOverviewScanner struct {
	total, available, exhausted, cooling, forbidden, other int
	recoverAt, exhaustedUntil, coolingUntil                int64
}

// add 计入一个候选：期限不晚于 now（含没有冷却的 -1 与已到期还没移回可用列表的）为可用，其余按类别计入并更新最早恢复时间
func (scan *quotaOverviewScanner) add(until int64, class CooldownClass, nowNanos int64) {
	scan.total++
	if until <= nowNanos {
		scan.available++
		return
	}
	scan.recoverAt = min(scan.recoverAt, until)
	switch class {
	case CooldownClassDaily:
		scan.exhausted++
		scan.exhaustedUntil = min(scan.exhaustedUntil, until)
	case CooldownClassRate:
		scan.cooling++
		scan.coolingUntil = min(scan.coolingUntil, until)
	case CooldownClassForbidden:
		scan.forbidden++
	default:
		scan.other++
	}
}

// into 把局部累加写进结果（没有的恢复时间写 0）
func (scan *quotaOverviewScanner) into(count *quotaOverviewCounts) {
	none := func(nanos int64) int64 {
		if nanos == math.MaxInt64 {
			return 0
		}
		return nanos
	}
	count.total, count.available, count.exhausted = scan.total, scan.available, scan.exhausted
	count.cooling, count.forbidden, count.other = scan.cooling, scan.forbidden, scan.other
	count.recoverAt, count.exhaustedUntil, count.coolingUntil = none(scan.recoverAt), none(scan.exhaustedUntil), none(scan.coolingUntil)
}

// quotaOverviewTime 把 UnixNano 换成 UTC 时间，0 为零值
func quotaOverviewTime(nanos int64) time.Time {
	if nanos == 0 {
		return time.Time{}
	}
	return time.Unix(0, nanos).UTC()
}

// quotaOverviewPoolOrder 为号池在一览里的顺序：普通、Pro、Ultra
func quotaOverviewPoolOrder(pool PoolScope) int {
	for order, partition := range quotaOverviewPartitions {
		if partition == pool {
			return order
		}
	}
	return len(quotaOverviewPartitions)
}
