package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 后台浏览器复核（需要登录记录不能永久卡死，见 auth_required.go）：记录到了复核时间（ReviewAt）时，用 Worker 的方式低速启动一次浏览器，
// 只判定登录：
//   - 浏览器能登录（停在 AI Studio 输入框）：先把浏览器的 Cookie 与 localStorage 写回认证文件（与 Worker 启动成功相同：浏览器轮换过的 Cookie
//     写回后，磁盘 Cookie 过期的账户随之自愈），立即关闭浏览器（不发布 Worker、不占分区槽位），再取空闲独占租约用磁盘 Cookie 做一次接口复核
//     （ProbeLogin）：接口通过、出错或取不到租约都按恢复处理（清除记录：需要重新登录的撤下保持、接口证据的需要登录改回就绪、停放的恢复正常排序）；
//     写回之后接口仍是 401 时改为接口证据的停放；
//   - 浏览器停在 Google 登录页：就绪（停放）的账户先标需要登录，再按浏览器证据记下（复核来源不计入同一出口成批判定，需要重新登录的按退避
//     再复核）；停在确认身份或挑战页：改为确认身份页的停放，本次运行内状态不变；
//   - 组织停用：照常进入组织停用状态（会话本身有效），清除需要登录记录；网络、代理、超时、页面没有就绪等出错：按 authReviewRetry×连续出错次数
//     （最多 authReviewRetrySteps 倍）推后，不计入复核次数。
//
// 不复用管理页“验证”：不清 403 与组织停用登记、Drive 记忆，不改新账户自动处理的记录，不 ResetModelAccess。纯 Go 后端没有浏览器，只做接口复核。
// 账户没有可初始化的模型目录（需要登录的账户不进目录同步，补不上目录；目录缓存缺失、损坏或权益不符）时用默认的初始化模型
// （aistudio.DefaultBootstrapModel）启动：复核只判定登录，停在 Google 登录或确认身份页在核对初始化模型之前就已判定，能登录时照常写回 Cookie，
// 恢复就绪后由目录同步补上目录。
// 速度（常量，不加配置）：同时 authReviewConcurrency 个，用独立的复核名额（不占 WARM_STARTUP_CONCURRENCY 的冷启动名额）；两次开始至少间隔
// authReviewInterval；每 authReviewRound 一轮、每轮最多复核 authReviewRoundLimit 个到期的记录（按复核时间先后；推后、没有启动浏览器的
// 不占两次开始的间隔，也不占本轮的名额）；生成服务进入运行满 authReviewStartDelay、各分区首轮预热都出了结果才开始；账户所在出口判定限流、
// 固定端口暂停、账户正在启动时推后 authReviewRetry。每轮结束写一行持久汇总“后台登录复核 | 恢复=… | …”，每个复核过的账户写一行
// “后台登录复核结果 | …”（非持久，推后的不写）

const (
	// authReviewConcurrency 为同时进行的后台复核数（复核名额的容量，见 accountWorkerManager.tryAcquireReviewSlot）
	authReviewConcurrency = 1
	// authReviewInterval 为两次复核开始的最短间隔
	authReviewInterval = 10 * time.Second
	// authReviewRound 与 authReviewRoundLimit 为每轮的间隔与每轮最多复核的到期记录数（推后的不算）：每个复核 10–40 秒，约每小时 100–240 个
	authReviewRound      = 10 * time.Minute
	authReviewRoundLimit = 40
	// authReviewQueueFactor 为每轮取到期记录的倍数（每轮最多取 authReviewRoundLimit×4 个入队）：推后的记录不占本轮名额，由后面的补上
	authReviewQueueFactor = 4
	// authReviewStartDelay 为生成服务进入运行后开始第一轮之前至少等的时间（另要求各分区首轮预热都已出结果）
	authReviewStartDelay = 10 * time.Minute
	// authReviewRetry 与 authReviewRetrySteps 为推后与出错的间隔：推后（出口限流、端口暂停、账户正在启动或忙、复核名额已满）固定 30 分钟，
	// 出错按 30 分钟×min(连续出错次数, 4)
	authReviewRetry      = 30 * time.Minute
	authReviewRetrySteps = 4
	// authReviewGrace 为单次复核在 INIT_TIMEOUT 之外的余量（写回 Cookie、关闭浏览器、接口复核）
	authReviewGrace = 45 * time.Second
	// authReviewPauseShown 为出口限流推后复核后，状态里“暂停原因=出口限流”保留的时间
	authReviewPauseShown = time.Minute
	// authReviewWarmPoll 为等首轮预热出结果时的检查间隔，authReviewIdle 为复核循环最长的等待
	authReviewWarmPoll = 5 * time.Second
	authReviewIdle     = time.Minute
)

// 后台复核暂停的原因（状态接口）
const (
	authReviewPauseFirstWarm = "等首轮预热"
	authReviewPauseEgress    = "出口限流"
)

// authReviewKind 为一次后台复核的结论
type authReviewKind uint8

const (
	// authReviewRecovered 为浏览器能登录（或已有驻留 Worker、只做接口复核时接口通过）
	authReviewRecovered authReviewKind = iota
	// authReviewLoginPage 为浏览器停在 Google 登录页
	authReviewLoginPage
	// authReviewChallengePage 为浏览器停在确认身份或挑战页
	authReviewChallengePage
	// authReviewUnauthorized 为浏览器已登录、写回 Cookie 后接口仍是 401（只做接口复核时为接口 401）
	authReviewUnauthorized
	// authReviewOrgDisabled 为账户所属组织停用了 AI Studio（会话有效）
	authReviewOrgDisabled
	// authReviewFailed 为出错：网络、代理、超时、页面没有就绪、本机中转连上游代理失败、地区不支持等，不说明登录状态
	authReviewFailed
	// authReviewDeferred 为推后、没有复核（没有启动浏览器）：出口限流、固定端口暂停、账户正在启动或忙、复核名额已满、账户被其他进程占用
	authReviewDeferred
)

// authReviewResult 为一次后台复核的结论：how 为恢复的方式（日志），cause 为浏览器证据的启动错误或接口、出错的错误；
// noCatalog 为账户没有模型目录、用默认初始化模型启动了浏览器；notStarted 为推后、既没有启动浏览器也没有发出接口请求
// （复核名额已满、账户被其他进程占用、Worker 清理未完成、固定端口暂停、接口复核时账户忙）：不占两次开始的间隔与本轮的名额
type authReviewResult struct {
	kind       authReviewKind
	how        string
	cause      error
	noCatalog  bool
	notStarted bool
}

// authReviewCounts 为后台复核的结论计数（一分钟的桶与一轮的汇总共用）；noCatalog 不是单独的结论，为其中账户没有模型目录、用默认
// 初始化模型启动浏览器的复核数
type authReviewCounts struct {
	recovered, loginPage, challenge, unauthorized, orgDisabled, failed, skipped int
	noCatalog                                                                   int
}

// add 计入一个结论
func (counts *authReviewCounts) add(kind authReviewKind) {
	switch kind {
	case authReviewRecovered:
		counts.recovered++
	case authReviewLoginPage:
		counts.loginPage++
	case authReviewChallengePage:
		counts.challenge++
	case authReviewUnauthorized:
		counts.unauthorized++
	case authReviewOrgDisabled:
		counts.orgDisabled++
	case authReviewFailed:
		counts.failed++
	default:
		counts.skipped++
	}
}

// plus 返回两份计数之和
func (counts authReviewCounts) plus(other authReviewCounts) authReviewCounts {
	return authReviewCounts{
		recovered: counts.recovered + other.recovered, loginPage: counts.loginPage + other.loginPage,
		challenge: counts.challenge + other.challenge, unauthorized: counts.unauthorized + other.unauthorized,
		orgDisabled: counts.orgDisabled + other.orgDisabled, failed: counts.failed + other.failed, skipped: counts.skipped + other.skipped,
		noCatalog: counts.noCatalog + other.noCatalog,
	}
}

func (counts authReviewCounts) empty() bool {
	return counts == authReviewCounts{}
}

// authReviewBucket 为一分钟内的复核计数
type authReviewBucket struct {
	minute int64
	counts authReviewCounts
}

// authReview 为后台浏览器复核器（见文件开头）；方法全部 nil 安全（测试直接构造的服务没有复核器）
type authReview struct {
	service *trackedService
	mu      sync.Mutex
	// running 为进行中的复核数（不超过 authReviewConcurrency）；runs 为启动过的复核循环数（停止再启动时上一代循环可能还在收尾）
	running int
	runs    int
	// startedAt 为本次复核循环开始（生成服务进入运行）的时刻；opened 为已开始过第一轮（之后不再看首轮预热）
	startedAt time.Time
	opened    bool
	// nextRound 为下一轮取到期记录的时间，lastStart 为最近一次开始复核的时间（推后、没有启动浏览器的不算）；queue 为本轮待复核的账户，
	// roundOpen 为本轮入过队、还没写汇总，roundStarted 为本轮已复核的个数（推后的不算，满 authReviewRoundLimit 个时本轮剩下的留到下一轮）
	nextRound    time.Time
	lastStart    time.Time
	queue        []string
	roundOpen    bool
	roundStarted int
	round        authReviewCounts
	buckets      [60]authReviewBucket
	// egressPausedAt 为最近一次因出口限流推后复核的时间（状态里的暂停原因）
	egressPausedAt time.Time
	// lastSweep 为最近一次放开没有对应记录的需要登录保持的时间（见 sweepHolds）
	lastSweep time.Time
	wake      chan struct{}
	// 以下只给包内测试替换（零值取默认）
	now                                 func() time.Time
	interval, round0, startDelay, retry time.Duration
	roundLimit                          int
	egressPaused                        func(key string) bool
	warmPending                         func() bool
}

// newAuthReview 创建后台复核器；服务没有账户池时返回 nil
func newAuthReview(service *trackedService) *authReview {
	if service == nil || service.pool == nil {
		return nil
	}
	return &authReview{service: service, wake: make(chan struct{}, 1)}
}

func (review *authReview) clock() time.Time {
	if review.now != nil {
		return review.now()
	}
	return time.Now()
}

func (review *authReview) intervalValue() time.Duration {
	if review.interval > 0 {
		return review.interval
	}
	return authReviewInterval
}

func (review *authReview) roundValue() time.Duration {
	if review.round0 > 0 {
		return review.round0
	}
	return authReviewRound
}

func (review *authReview) startDelayValue() time.Duration {
	if review.startDelay > 0 {
		return review.startDelay
	}
	return authReviewStartDelay
}

func (review *authReview) retryValue() time.Duration {
	if review.retry > 0 {
		return review.retry
	}
	return authReviewRetry
}

func (review *authReview) roundLimitValue() int {
	if review.roundLimit > 0 {
		return review.roundLimit
	}
	return authReviewRoundLimit
}

// timeoutValue 返回单次复核的上限：INIT_TIMEOUT + authReviewGrace
func (review *authReview) timeoutValue() time.Duration {
	if workers := review.service.workers; workers != nil {
		if initTimeout := time.Duration(workers.initTimeout.Load()); initTimeout > 0 {
			return initTimeout + authReviewGrace
		}
	}
	return authRecheckTimeout + authReviewGrace
}

// kick 唤醒复核循环
func (review *authReview) kick() {
	if review == nil {
		return
	}
	select {
	case review.wake <- struct{}{}:
	default:
	}
}

// firstWarmPending 返回是否还有分区的首轮预热没出结果
func (review *authReview) firstWarmPending() bool {
	if review.warmPending != nil {
		return review.warmPending()
	}
	workers := review.service.workers
	return workers != nil && len(workers.firstWarmPendingIn(aistudio.PoolScopeAll)) > 0
}

// egressPausedFor 返回出口上的复核是否暂停（出口限流判定成立期间）
func (review *authReview) egressPausedFor(key string) bool {
	if review.egressPaused != nil {
		return review.egressPaused(key)
	}
	return review.service.egress.catalogPaused(key)
}

// run 为复核循环（Start 进入运行后与 keepWarm 一起启动，dataContext 结束时退出；同时只做一个复核，复核在循环里同步执行）。
// 退出时把本轮已有的结果写成汇总
func (review *authReview) run(ctx context.Context) {
	if review == nil {
		return
	}
	review.mu.Lock()
	review.runs++
	run := review.runs
	review.startedAt = review.clock()
	review.opened = false
	review.nextRound = time.Time{}
	review.queue = nil
	review.mu.Unlock()
	defer func() {
		review.mu.Lock()
		round := review.takeRoundLocked(review.clock())
		if review.runs == run {
			// 服务停止：状态里不再显示下一轮与暂停原因（停止再启动时新的循环已经开始的不动）
			review.startedAt, review.opened, review.nextRound, review.queue = time.Time{}, false, time.Time{}, nil
		}
		review.mu.Unlock()
		review.logRound(round)
	}()
	for ctx.Err() == nil {
		wait := review.dispatch(ctx)
		timer := time.NewTimer(max(wait, 0))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-review.wake:
		case <-timer.C:
		}
		timer.Stop()
	}
}

// dispatch 尽量开始复核（同步执行），返回到下次需要检查的时间。每次进来先按间隔放开没有对应记录的需要登录保持（见 sweepHolds），
// 不等启动延迟与首轮预热
func (review *authReview) dispatch(ctx context.Context) time.Duration {
	for ctx.Err() == nil {
		now := review.clock()
		review.sweepHolds(now)
		review.mu.Lock()
		if !review.opened {
			if wait := review.startedAt.Add(review.startDelayValue()).Sub(now); wait > 0 {
				review.mu.Unlock()
				return min(wait, authReviewIdle)
			}
			if review.firstWarmPending() {
				review.mu.Unlock()
				return authReviewWarmPoll
			}
			review.opened = true
			review.nextRound = now
		}
		roundDue := !now.Before(review.nextRound)
		var previous authReviewSummary
		if roundDue {
			// 先占下这一轮（复核循环可能短暂重叠：停止再启动时上一代循环还在收尾），上一轮还没做完的并入本轮重新取
			review.nextRound = now.Add(review.roundValue())
			previous = review.takeRoundLocked(now)
		}
		review.mu.Unlock()
		review.logRound(previous)
		if roundDue {
			// 到期的记录在锁外取（要查账户池）；多取几倍：推后、没有启动浏览器的不占本轮名额，由后面的补上。此刻不可调度的排在前面
			// （见 authRequiredRegistry.dueForReview）
			queue := review.service.authRequired.dueForReview(
				now, review.roundLimitValue()*authReviewQueueFactor, review.eligibleFunc(), review.blockedFunc(),
			)
			review.mu.Lock()
			review.queue = queue
			review.roundOpen = len(queue) > 0
			review.roundStarted = 0
			review.mu.Unlock()
		}
		review.mu.Lock()
		if review.running >= authReviewConcurrency {
			review.mu.Unlock()
			return authReviewIdle
		}
		if !review.lastStart.IsZero() {
			if next := review.lastStart.Add(review.intervalValue()); now.Before(next) {
				review.mu.Unlock()
				return next.Sub(now)
			}
		}
		if review.roundStarted >= review.roundLimitValue() {
			// 本轮已复核满：剩下的到期记录留到下一轮（复核时间不变，下一轮按先后重新取）
			review.queue = nil
		}
		if len(review.queue) == 0 {
			finished := review.finishRoundIfDoneLocked(now)
			wait := review.nextRound.Sub(now)
			review.mu.Unlock()
			review.logRound(finished)
			return min(max(wait, time.Second), authReviewIdle)
		}
		accountID := review.queue[0]
		review.queue = review.queue[1:]
		review.mu.Unlock()
		entry, recorded := review.service.authRequired.entryOf(accountID)
		if !recorded || entry.ReviewAt.After(now) {
			// 入队之后记录已清除或改了复核时间
			continue
		}
		if review.precheck(accountID, entry, now) {
			continue
		}
		review.mu.Lock()
		if review.running >= authReviewConcurrency {
			review.queue = append([]string{accountID}, review.queue...)
			review.mu.Unlock()
			return authReviewIdle
		}
		previousStart := review.lastStart
		review.running++
		review.lastStart = now
		review.mu.Unlock()
		result := review.execute(ctx, accountID, entry)
		review.mu.Lock()
		review.running--
		if result.notStarted {
			// 推后、既没有启动浏览器也没有发出接口请求（见 authReviewResult.notStarted）：不占两次开始的间隔，也不占本轮的名额
			if review.lastStart.Equal(now) {
				review.lastStart = previousStart
			}
		} else {
			review.roundStarted++
		}
		review.mu.Unlock()
		review.kick()
	}
	return authReviewIdle
}

// eligibleFunc 返回复核的资格：启用、不是组织停用、在账户池里（一次加锁取全部账户的轻量状态）
func (review *authReview) eligibleFunc() func(accountID string) bool {
	summaries := review.service.pool.LoginSummaries()
	eligible := make(map[string]bool, len(summaries))
	for _, summary := range summaries {
		eligible[summary.ID] = summary.Enabled && !summary.OrgDisabled
	}
	return func(accountID string) bool { return eligible[accountID] }
}

// blockedFunc 返回到期账户里此刻不可调度（需要登录）的，排队时排在前面（见 authRequiredRegistry.dueForReview）；一次加锁查账户池
func (review *authReview) blockedFunc() func(accountIDs []string) map[string]bool {
	return review.service.authBlocked
}

// sweepHolds 每 authHoldSweepInterval 放开一次没有对应记录的需要登录保持（见 releaseOrphanHolds）：在复核循环里做，生成服务进入运行即开始，
// 不等启动延迟与首轮预热（进程内重建时旧一代在新一代装配之后、关闭之前清除的记录，新一代 1 分钟内放开）
func (review *authReview) sweepHolds(now time.Time) {
	review.mu.Lock()
	due := review.lastSweep.IsZero() || now.Sub(review.lastSweep) >= authHoldSweepInterval
	if due {
		review.lastSweep = now
	}
	review.mu.Unlock()
	if due {
		review.service.releaseOrphanHolds(nil, authClearSweep)
	}
}

// precheck 在开始复核之前检查（不启动浏览器、不计入两次开始的间隔），返回是否已经处理：账户已有就绪或忙碌的驻留 Worker 时按浏览器已登录
// 恢复；账户正在启动、所在出口判定限流、固定端口暂停时推后
func (review *authReview) precheck(accountID string, entry authRequiredEntry, now time.Time) bool {
	service := review.service
	workers := service.workers
	generation := service.pool.AuthGeneration(accountID)
	if workers.liveWorker(accountID) {
		review.apply(accountID, entry, generation, now, authReviewResult{kind: authReviewRecovered, how: "已有驻留 Worker"})
		return true
	}
	var deferred error
	key, _ := service.pool.EgressKeyOf(accountID)
	switch {
	case workers != nil && workers.opening(accountID):
		deferred = errors.New("账户正在启动 Worker")
	case review.egressPausedFor(key):
		review.mu.Lock()
		review.egressPausedAt = now
		review.mu.Unlock()
		deferred = errors.New("出口限流")
	default:
		deferred = workers.ipPool().fixedPausedError(accountID)
	}
	if deferred == nil {
		return false
	}
	review.apply(accountID, entry, generation, now, authReviewResult{kind: authReviewDeferred, cause: deferred})
	return true
}

// execute 复核一个账户（单次上限 INIT_TIMEOUT + authReviewGrace），返回结论；停止服务时不记结果、复核时间不变（返回出错）
func (review *authReview) execute(ctx context.Context, accountID string, entry authRequiredEntry) authReviewResult {
	startedAt := review.clock()
	generation := review.service.pool.AuthGeneration(accountID)
	reviewCtx, cancel := context.WithTimeout(ctx, review.timeoutValue())
	result := review.check(reviewCtx, accountID)
	cancel()
	if ctx.Err() != nil {
		return authReviewResult{kind: authReviewFailed, cause: ctx.Err()}
	}
	review.apply(accountID, entry, generation, startedAt, result)
	return result
}

// check 按后端复核：纯 Go 后端只做接口复核；Camoufox 后端启动一次浏览器。账户没有可初始化的模型目录时用默认的初始化模型
// （aistudio.DefaultBootstrapModel）启动：需要登录的账户不进目录同步、补不上目录（目录缓存缺失、损坏或权益不符时同样），原先这类记录
// 只能一直推后、永远复核不了；复核只判定登录，页面停在 Google 登录或确认身份页在核对初始化模型之前就已判定
func (review *authReview) check(ctx context.Context, accountID string) authReviewResult {
	workers := review.service.workers
	if workers == nil || workers.camoufox == "" {
		return review.probeOnly(ctx, accountID)
	}
	model, err := review.service.pool.BootstrapModel(accountID)
	if err != nil {
		result := review.browser(ctx, accountID, aistudio.DefaultBootstrapModel)
		result.noCatalog = true
		return result
	}
	return review.browser(ctx, accountID, model)
}

// browser 用 Worker 的方式启动一次浏览器（独立的复核名额，不经请求的选号与冷启动闸门，不续签、不标需要登录）：
// 能登录时写回浏览器 Cookie 与 localStorage、立即关闭浏览器，计入同一出口成批判定的浏览器成功次数，再做一次接口复核
func (review *authReview) browser(ctx context.Context, accountID string, model string) authReviewResult {
	workers, pool := review.service.workers, review.service.pool
	generation := pool.AuthGeneration(accountID)
	preparer, err := workers.startOrgCheckedWorker(withAuthReviewStartup(withWorkerStartSource(ctx, workerStartReview)), accountID, model)
	if err != nil {
		return authReviewStartResult(ctx, err)
	}
	if !preparer.pending {
		// 期间账户已有了驻留 Worker（复用的不是这次启动的）：浏览器已登录
		return authReviewResult{kind: authReviewRecovered, how: "已有驻留 Worker"}
	}
	if ctx.Err() == nil {
		workers.persistStartupCookies(accountID, generation, preparer)
		workers.persistStartupLocalStorage(accountID, generation, preparer)
	}
	egress := preparer.egress
	if closeErr := discardAccountWorker(preparer); closeErr != nil && review.service.requests != nil {
		review.service.requests.log(review.service.accountLabel(accountID), "WARN",
			"后台登录复核 | 关闭浏览器失败，稍后清理 | 错误="+strings.TrimSpace(closeErr.Error()))
	}
	if err := ctx.Err(); err != nil {
		return authReviewResult{kind: authReviewFailed, cause: err}
	}
	review.service.noteBrowserLoggedIn(egress)
	probe, probeErr := review.probe(ctx, accountID)
	switch probe {
	case authProbeUnauthorized:
		return authReviewResult{kind: authReviewUnauthorized, cause: probeErr}
	case authProbeOrgDisabled:
		return authReviewResult{kind: authReviewOrgDisabled, cause: probeErr}
	case authProbeOK:
		return authReviewResult{kind: authReviewRecovered, how: "浏览器已登录、接口通过"}
	case authProbeSkipped:
		return authReviewResult{kind: authReviewRecovered, how: "浏览器已登录、接口复核跳过"}
	default:
		return authReviewResult{kind: authReviewRecovered, how: "浏览器已登录、接口复核出错", cause: probeErr}
	}
}

// authReviewStartResult 按浏览器启动的错误给出结论：复核名额已满、账户被其他进程占用、Worker 清理未完成、固定端口暂停为推后；组织停用
// （启动已进入组织停用状态）；停在 Google 页面时按页面分登录页与确认身份页（本机中转记到连上游代理失败的不算）；其他登录失效为接口证据；
// 其余为出错
func authReviewStartResult(ctx context.Context, err error) authReviewResult {
	switch {
	case ctx.Err() != nil:
		return authReviewResult{kind: authReviewFailed, cause: errors.Join(err, ctx.Err())}
	case errors.Is(err, errAccountWorkerCapacity), errors.Is(err, errAccountRuntimeBusy),
		errors.Is(err, errAccountWorkerCleanupPending), errors.Is(err, errProxyPoolPortPaused):
		// 都在启动浏览器之前返回：不占两次开始的间隔与本轮的名额
		return authReviewResult{kind: authReviewDeferred, cause: err, notStarted: true}
	case aistudio.OrgDisabledFailure(err):
		return authReviewResult{kind: authReviewOrgDisabled, cause: err}
	case errors.Is(err, aistudio.ErrLoginPageRedirect) && aistudio.DefinitiveAuthenticationFailure(err):
		if authPageKindOf(authPageOf(err)) == authPageLogin {
			return authReviewResult{kind: authReviewLoginPage, cause: err}
		}
		return authReviewResult{kind: authReviewChallengePage, cause: err}
	case aistudio.DefinitiveAuthenticationFailure(err):
		return authReviewResult{kind: authReviewUnauthorized, cause: err}
	default:
		return authReviewResult{kind: authReviewFailed, cause: err}
	}
}

// probeOnly 只用磁盘 Cookie 做一次接口复核（纯 Go 后端）：通过为恢复，401 为接口仍失效，组织停用照常进入，出错或账户忙推后
// （账户忙、服务不支持接口复核时没有发出请求，不占两次开始的间隔与本轮的名额）
func (review *authReview) probeOnly(ctx context.Context, accountID string) authReviewResult {
	probe, err := review.probe(ctx, accountID)
	switch probe {
	case authProbeOK:
		return authReviewResult{kind: authReviewRecovered, how: "接口通过"}
	case authProbeUnauthorized:
		return authReviewResult{kind: authReviewUnauthorized, cause: err}
	case authProbeOrgDisabled:
		return authReviewResult{kind: authReviewOrgDisabled, cause: err}
	case authProbeSkipped:
		if err == nil {
			err = errors.New("服务不支持接口复核")
		}
		return authReviewResult{kind: authReviewDeferred, cause: err, notStarted: true}
	default:
		return authReviewResult{kind: authReviewDeferred, cause: err}
	}
}

// authProbe 为一次接口复核的结果
type authProbe uint8

const (
	authProbeOK authProbe = iota
	authProbeUnauthorized
	authProbeOrgDisabled
	authProbeSkipped
	authProbeError
)

// probe 取空闲独占租约（账户有进行中的请求时不等，按跳过），用磁盘 Cookie 发一次 GetAiStudioBenefitTier（ProbeLogin，不续签、不改账户状态）；
// 返回 app is disabled 时进入组织停用状态
func (review *authReview) probe(ctx context.Context, accountID string) (authProbe, error) {
	service := review.service
	prober, ok := service.service.(loginProber)
	if !ok {
		return authProbeSkipped, nil
	}
	lease, acquired, err := service.pool.TryAcquireIdleAccount(ctx, accountID)
	if err != nil {
		return authProbeError, err
	}
	if !acquired {
		return authProbeSkipped, errAuthRecheckBusy
	}
	probeCtx, cancel := context.WithTimeout(ctx, authRecheckTimeout)
	probeErr := prober.ProbeLogin(probeCtx, lease)
	cancel()
	if releaseErr := lease.Release(); releaseErr != nil && probeErr == nil {
		return authProbeError, releaseErr
	}
	switch {
	case probeErr == nil:
		return authProbeOK, nil
	case aistudio.DefinitiveAuthenticationFailure(probeErr):
		return authProbeUnauthorized, probeErr
	case aistudio.OrgDisabledFailure(probeErr):
		service.enterOrgDisabled(accountID, service.accountLabel(accountID), aistudio.OrgDisabledFromRecheck, probeErr)
		return authProbeOrgDisabled, probeErr
	default:
		return authProbeError, probeErr
	}
}

// apply 按结论处理（generation 为复核开始前读取的认证代际）：复核期间记录已被清除（请求成功、重新上传、管理员解除等）或保存过新登录时
// 结论作废；推后的只改复核时间。每个复核过的账户写一行“后台登录复核结果”。返回时标记管理页集中推送的状态与账户列表（见
// noteAuthRecordsChanged）：状态接口最近一小时的结论计数变了，推后与出错只改记录的复核时间，不经清除与标记的路径
func (review *authReview) apply(accountID string, before authRequiredEntry, generation uint64, startedAt time.Time, result authReviewResult) {
	service := review.service
	defer service.noteAuthRecordsChanged()
	now := review.clock()
	review.count(now, result)
	if result.kind == authReviewDeferred {
		service.authRequired.postponeReview(accountID, now.Add(review.retryValue()))
		return
	}
	label := service.accountLabel(accountID)
	fields := []string{"原记录=" + authRecordText(before), "耗时=" + now.Sub(startedAt).Round(time.Millisecond).String()}
	if result.noCatalog {
		// 账户没有模型目录：用默认初始化模型启动了浏览器（见 check）
		fields = append(fields, "目录=无")
	}
	logResult := func(outcome string, extra ...string) {
		if service.requests == nil {
			return
		}
		parts := append([]string{"后台登录复核结果", "结果=" + outcome}, extra...)
		service.requests.log(label, "INFO", strings.Join(append(parts, fields...), " | "))
	}
	if !service.authRequired.has(accountID) || service.pool.AuthGeneration(accountID) != generation {
		logResult("记录已清除或换了登录，不处理")
		return
	}
	switch result.kind {
	case authReviewRecovered:
		cleared := service.noteReviewRecovered(accountID)
		logResult("恢复", "方式="+result.how, "恢复就绪="+yesNo(cleared.released))
	case authReviewLoginPage:
		review.applyLoginPage(accountID, label, generation, now, result.cause)
		entry, _ := service.authRequired.entryOf(accountID)
		logResult("仍停在登录页", "页面="+orDash(authPageOf(result.cause)), "重启后="+authAfterRestartText(entry),
			"下次复核="+entry.ReviewAt.UTC().Format(time.RFC3339))
	case authReviewChallengePage, authReviewUnauthorized:
		outcome, text := authReviewStillAPI, "接口仍 401"
		input := authRecordInput{message: authRecordMessage(result.cause)}
		input.identity, _ = service.pool.LoginIdentity(accountID)
		if result.kind == authReviewChallengePage {
			outcome, text = authReviewChallenge, "确认身份页"
			mark := authMarkFromCause(authFromReview, result.cause)
			key := mark.egress
			if key == "" {
				key, _ = service.pool.EgressKeyOf(accountID)
			}
			input.page, input.egress = mark.page, aistudio.EgressID(key)
		}
		entry, _ := service.noteReviewOutcome(accountID, outcome, input, now)
		extra := []string{"下次复核=" + entry.ReviewAt.UTC().Format(time.RFC3339)}
		if input.page != "" {
			extra = append([]string{"页面=" + input.page}, extra...)
		}
		logResult(text, extra...)
	case authReviewOrgDisabled:
		// 组织停用已在启动或接口复核时进入（会话本身有效）：只清除需要登录记录，不改账户状态
		service.clearAuthRecord(accountID, authClearReviewOrg, false, false)
		logResult("组织停用")
	default:
		failures, next, _ := service.authRequired.reviewFailed(accountID, now, review.retryValue())
		logResult("出错", fmt.Sprintf("连续出错=%d", failures), "下次复核="+next.UTC().Format(time.RFC3339),
			"错误="+authRecordMessage(result.cause))
	}
	service.publishModelAccess()
}

// applyLoginPage 处理浏览器停在 Google 登录页：就绪（停放）的账户先按复核前读取的认证代际标需要登录（检查时间取这次失败的时刻，同
// markStartupAuthRequired），再登记释放可能的驻留 Worker、按浏览器证据记下（来源=后台复核，不计入同一出口成批判定；本来就是需要登录的
// 只是再次确认，不计入最近 10 分钟新增需要登录）。没能记下（期间已有更晚的认证结果）时推后，不在下一轮立即重复
func (review *authReview) applyLoginPage(accountID string, label string, generation uint64, now time.Time, cause error) {
	service := review.service
	already := service.pool.UnschedulableSet([]string{accountID})[accountID] == unschedulableAuthRequired
	if !already {
		if _, err := service.pool.MarkAuthenticationRequiredIfGeneration(accountID, generation, now, cause.Error()); err != nil &&
			service.requests != nil {
			service.requests.log(label, "WARN", "后台登录复核写回需要登录失败 | 错误="+err.Error())
		}
	}
	mark := authMarkFromCause(authFromReview, cause)
	mark.review = true
	mark.reconfirm = already
	service.workers.releaseUnschedulable(accountID, unschedulableAuthRequired)
	service.noteAuthRequired(accountID, label, mark)
	if entry, ok := service.authRequired.entryOf(accountID); ok && !entry.ReviewAt.After(now) {
		service.authRequired.postponeReview(accountID, now.Add(review.retryValue()))
	}
}

// count 记一个结论（一分钟的桶与本轮汇总）；没有模型目录、用默认初始化模型启动了浏览器的另计 noCatalog（推后的不算）
func (review *authReview) count(now time.Time, result authReviewResult) {
	review.mu.Lock()
	defer review.mu.Unlock()
	minute := now.Unix() / 60
	bucket := &review.buckets[minute%int64(len(review.buckets))]
	if bucket.minute != minute {
		*bucket = authReviewBucket{minute: minute}
	}
	bucket.counts.add(result.kind)
	review.round.add(result.kind)
	if result.noCatalog && result.kind != authReviewDeferred {
		bucket.counts.noCatalog++
		review.round.noCatalog++
	}
}

// authReviewSummary 为取走的一轮汇总（见 takeRoundLocked）：stats 为本轮的结论计数，next 为到下一轮的时间，at 为取走的时刻；
// stats 为空时不写
type authReviewSummary struct {
	stats authReviewCounts
	next  time.Duration
	at    time.Time
}

// finishRoundIfDoneLocked 在本轮入过队、队列做完、没有进行中的复核时取走汇总（调用方解锁后 logRound）。调用方持有 mu
func (review *authReview) finishRoundIfDoneLocked(now time.Time) authReviewSummary {
	if !review.roundOpen || len(review.queue) > 0 || review.running > 0 {
		return authReviewSummary{}
	}
	return review.takeRoundLocked(now)
}

// takeRoundLocked 取走一轮的汇总并清零（调用方解锁后 logRound：写日志要查登记表与账户池，不在 mu 内做）。调用方持有 mu
func (review *authReview) takeRoundLocked(now time.Time) authReviewSummary {
	review.roundOpen = false
	round := authReviewSummary{stats: review.round, next: max(review.nextRound.Sub(now), 0).Round(time.Second), at: now}
	review.round = authReviewCounts{}
	return round
}

// logRound 写一轮的汇总（持久行），没有任何结果时不写。无目录为其中账户没有模型目录、用默认初始化模型启动浏览器的复核数
// （已计入前面的结论），待复核为复核时间已到的记录数（含停用、组织停用的账户：它们不复核，复核时间不变），其中不可调度为其中账户此刻是需要登录、
// 完全不能调度的（复核排在前面，见 authRequiredRegistry.dueForReview），积压时据此看出它们等了多久。不持有 mu 调用
func (review *authReview) logRound(round authReviewSummary) {
	stats := round.stats
	if stats.empty() || review.service.requests == nil {
		return
	}
	due, blocked := review.service.authReviewBacklog(round.at)
	review.service.requests.logDurable("service", "INFO", fmt.Sprintf(
		"后台登录复核 | 恢复=%d | 仍停在登录页=%d | 确认身份页=%d | 接口仍401=%d | 组织停用=%d | 出错=%d | 跳过=%d | 无目录=%d | 待复核=%d | 其中不可调度=%d | 下一轮=%s",
		stats.recovered, stats.loginPage, stats.challenge, stats.unauthorized, stats.orgDisabled, stats.failed, stats.skipped, stats.noCatalog,
		due, blocked, round.next,
	))
}

// authReviewSnapshot 为状态接口的后台复核状态：running 为进行中的复核数，nextRound 为下一轮的时间（生成服务进入运行不满
// authReviewStartDelay 时为第一轮最早开始的时间；满了还没开始第一轮时为零），pauseReason 为暂停原因（满 authReviewStartDelay 后仍在等
// 首轮预热、出口限流），recent 为最近一小时的结论计数
type authReviewSnapshot struct {
	running     int
	nextRound   time.Time
	pauseReason string
	recent      authReviewCounts
}

// snapshot 返回状态接口的后台复核状态；复核器为空时为零值
func (review *authReview) snapshot() authReviewSnapshot {
	var snapshot authReviewSnapshot
	if review == nil {
		return snapshot
	}
	review.mu.Lock()
	defer review.mu.Unlock()
	now := review.clock()
	snapshot.running = review.running
	if review.opened {
		snapshot.nextRound = review.nextRound
	} else if !review.startedAt.IsZero() {
		if first := review.startedAt.Add(review.startDelayValue()); now.Before(first) {
			// 生成服务进入运行还不满 authReviewStartDelay：第一轮最早在那时开始（到时还有分区的首轮预热没出结果的再等），不是在等首轮预热
			snapshot.nextRound = first
		} else {
			snapshot.pauseReason = authReviewPauseFirstWarm
		}
	}
	if !review.egressPausedAt.IsZero() && now.Sub(review.egressPausedAt) < authReviewPauseShown {
		snapshot.pauseReason = authReviewPauseEgress
	}
	minute := now.Unix() / 60
	for _, bucket := range review.buckets {
		if age := minute - bucket.minute; age >= 0 && age < int64(len(review.buckets)) {
			snapshot.recent = snapshot.recent.plus(bucket.counts)
		}
	}
	return snapshot
}

// noteReviewRecovered 在后台复核确认浏览器能登录（或只做接口复核时接口通过）后调用：清除需要登录记录并放开账户（需要重新登录的撤下保持，
// 需要登录的启用账户改回就绪，停放的恢复正常排序；不另写“已清除需要重新登录记录”，由复核结果那一行写），清掉疑似登录失效冷却、登录复核的
// 记录与目录缓存里的需要登录记录（只为回退旧版本）。不清 403、组织停用与 Drive 记忆，不改新账户自动处理的记录，不 ResetModelAccess
// （与管理验证通过不同：这是自动任务，不是人工确认）
func (service *trackedService) noteReviewRecovered(accountID string) authClearResult {
	result := service.clearAuthRecord(accountID, authClearReviewOK, true, false)
	service.authRecheck.forget(accountID)
	service.catalogSync.noteAuthValid(accountID)
	if service.pool == nil {
		return result
	}
	cleared, err := service.pool.ClearCooldownsMatching(accountID, func(_ string, cooldown aistudio.CooldownState) bool {
		return strings.HasPrefix(cooldown.Reason, authSuspectReasonPrefix)
	})
	if err != nil && service.requests != nil {
		service.requests.log(accountID, "WARN", "疑似登录失效冷却清除失败 | 错误="+err.Error())
	}
	if cleared > 0 {
		service.workers.notifySchedulingIfAny()
	}
	return result
}

// noteReviewOutcome 记下后台复核没能恢复的结论（接口仍 401、确认身份页，见 authRequiredRegistry.reviewed）：原来是需要重新登录的撤下保持
// （本次运行内状态不变，重启后停放），重建停放集合，标记管理页集中推送的状态与账户列表；接口仍 401 时登录复核按接口证据照常复核。
// 返回写入后的记录与是否有记录
func (service *trackedService) noteReviewOutcome(
	accountID string, outcome authReviewOutcome, input authRecordInput, now time.Time,
) (authRequiredEntry, bool) {
	service.authRecordMu.Lock()
	entry, previous, ok := service.authRequired.reviewed(accountID, outcome, input, now)
	if ok {
		if previous == authKindLogin && service.pool != nil {
			_, _ = service.pool.SetAuthHold(accountID, "")
		}
		service.publishParked()
	}
	service.authRecordMu.Unlock()
	if ok {
		service.noteAuthRecordsChanged()
	}
	if ok && outcome == authReviewStillAPI {
		service.authRecheck.noteMarked(accountID, false)
	}
	return entry, ok
}

// liveWorker 返回账户是否有就绪或忙碌的驻留 Worker（后台复核据此按浏览器已登录处理）；manager 为 nil 时为否
func (manager *accountWorkerManager) liveWorker(accountID string) bool {
	if manager == nil {
		return false
	}
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return false
	}
	account.mu.Lock()
	worker := account.worker
	account.mu.Unlock()
	if worker == nil {
		return false
	}
	phase := worker.State().Phase
	return phase == aistudio.WorkerReady || phase == aistudio.WorkerBusy
}

// opening 返回账户是否正在启动 Worker（读无锁镜像 openingSet）
func (manager *accountWorkerManager) opening(accountID string) bool {
	if manager == nil {
		return false
	}
	_, opening := manager.openingSet.Load(accountID)
	return opening
}

// tryAcquireReviewSlot 不排队地取得一个后台复核名额（容量 authReviewConcurrency，与冷启动名额分开，见 acquireStartupSlot），
// 返回释放函数（重复调用只释放一次）；名额已满时返回 false
func (manager *accountWorkerManager) tryAcquireReviewSlot() (func(), bool) {
	for {
		current := manager.reviewSlots.Load()
		if current >= authReviewConcurrency {
			return nil, false
		}
		if manager.reviewSlots.CompareAndSwap(current, current+1) {
			break
		}
	}
	var once sync.Once
	return func() { once.Do(func() { manager.reviewSlots.Add(-1) }) }, true
}
