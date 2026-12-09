package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/gofrs/flock"
)

// 额度试探的唤醒（quota_probe.go 开头）：名额空出只唤醒被额度试探挡下、登记了等待的选号，状态变化才广播。
// 这里的测试都在 testing/synctest 气泡里按假时钟走

// selfWakeFuse 为一次选号对冷启动账号的尝试（或放开名额的行）超过这个数即取消请求：回归为没有时间流逝的空转时测试失败而不是卡住
const selfWakeFuse = 50

// selfWakeDeadline 为请求期限：不落在每秒复查的整秒上，到期与复查不会同时发生
const selfWakeDeadline = 4500 * time.Millisecond

// selfWakeEnv 为一次 NoSelfWake 场景：分区峰值 2，a、b 驻留，c 为备用账号（冷启动的就是它）
type selfWakeEnv struct {
	t       *testing.T
	manager *accountWorkerManager
	pool    *aistudio.AccountPool
	ipPool  *proxyPool
}

// selfWakeCase 为一个早返回或拒绝：expand 为后台扩容（否则现场冷启动）；prepare 在选号之前改状态，inject 在 ensureWorker 第 n 次
// 为 c 开始时（ensureHook，第一步之前）改状态；loops 为 P2 之前这次选号约每秒再试一次 c、直到请求期限（否则只试一次，之后不再选 c）；
// busy 为取租约就失败（不经 ensureWorker），尝试按放开名额的行数；line 为额度试探下每次尝试写的那一行的前缀；
// want 为额度试探下每次放开名额的原因里应有的错误（核对场景走到的就是这个早返回）
type selfWakeCase struct {
	name    string
	expand  bool
	busy    bool
	loops   bool
	line    string
	want    string
	prepare func(env *selfWakeEnv)
	inject  func(env *selfWakeEnv, n int)
}

// selfWakeOutcome 为一次选号的结果：attempts 为对 c 的尝试时刻（距选号开始），lines 为额度试探写 line 前缀那一行的时刻
type selfWakeOutcome struct {
	err      error
	elapsed  time.Duration
	attempts []time.Duration
	lines    []time.Duration
	// whys 为额度试探放开名额的原因（onChange 的 released 事件）
	whys []string
}

// counted 返回按场景计的尝试：取租约就失败的场景按放开名额的行（P2 之前没有可数的东西，为 nil），其余按 ensureWorker 的调用
func (outcome selfWakeOutcome) counted(test selfWakeCase) []time.Duration {
	if test.busy {
		return outcome.lines
	}
	return outcome.attempts
}

const (
	selfWakePromoteLine = "额度试探没有额度证据，放开名额 | 原因=冷启动失败："
	selfWakeExpandLine  = "额度试探：后台扩容账号作为试探 | 账号=" + partitionNormalC + " | "
)

// selfWakeOpening 为 c 登记一个不会结束的启动占位（另一个启动正在进行），测试结束时撤掉
func (env *selfWakeEnv) selfWakeOpening() {
	holdOpening(env.t, env.manager, partitionNormalC)
}

// holdOpening 为账号登记一个不会结束的启动占位（另一个启动正在进行，不发调度信号），测试结束时撤掉；已有时什么也不做
func holdOpening(t *testing.T, manager *accountWorkerManager, accountID string) {
	manager.rebalanceMu.Lock()
	defer manager.rebalanceMu.Unlock()
	if manager.openings[accountID] != nil {
		return
	}
	opening := make(chan struct{})
	manager.openings[accountID] = opening
	manager.openingSet.Store(accountID, struct{}{})
	t.Cleanup(func() {
		manager.rebalanceMu.Lock()
		defer manager.rebalanceMu.Unlock()
		if manager.openings[accountID] == opening {
			delete(manager.openings, accountID)
			manager.openingSet.Delete(accountID)
			close(opening)
		}
	})
}

// selfWakeFixedPool 给管理器接上固定分配的 IP 池（每个账户一个固定端口）
func (env *selfWakeEnv) selfWakeFixedPool() {
	ipPool, _ := newTestProxyPool(env.t, newProxyPoolTestClock(), "", "")
	env.manager.proxyPool = ipPool
	ipPool.configure(fixedStaticPool(10001, 10003), proxyPoolTestGlobal, 3)
	ipPool.attach(env.pool)
	env.ipPool = ipPool
}

// selfWakeCoolPort 冷却 c 的固定端口（同端口连续两次上游失败的启动，见 coolFixedPort；可以在后台协程里调用，不调 FailNow）
func (env *selfWakeEnv) selfWakeCoolPort() {
	for range proxyPoolUpstreamFails {
		lease := env.ipPool.acquire(partitionNormalC, partitionNormalC, proxyPoolKindWorker, partitionNormalC, proxyPoolTestGlobal)
		if lease.Refused() != nil {
			env.t.Errorf("冷却前申请被拒：%v", lease.Refused())
			return
		}
		lease.launchFailed(upstreamFailure, false)
	}
	if env.ipPool.fixedPausedError(partitionNormalC) == nil {
		env.t.Error("前提：c 的固定端口应已暂停")
	}
}

// selfWakeCases 列出受限选号（不是排查、指定账号、固定账号或补充池的重放）为该模型冷启动时，现场冷启动（promote）与选号发起的
// 后台扩容（expandInBackgroundThen）能遇到的每一种早返回或拒绝（按 runtime.go 的 acquireLease、ensureWorker、startAuthenticatedWorker、
// startReservedWorker 逐个列出；括号里为场景编号，现场冷启动 / 后台扩容）：
//
//	取租约（TryAcquireFor，现场冷启动之前）：
//	  - 返回空：账号忙碌，其他进程占着账户文件锁 .leases/<账户>.lock，分类时看不出来（1）
//	  - ErrAccountNotFound：账号已移除，放开名额、立即重选，账号已不在候选里，不会再试（不列）
//	ensureWorker 登记启动之前（这次尝试本身不发任何调度信号）：
//	  - BootstrapModel：实时目录没有可用 WAA 初始化模型（6 / 14）
//	  - checkReadyWorker：账户不存在，账户池里有、Worker 管理器里没有（7 / 15）
//	  - checkReadyWorker：errAccountWorkerCleanupPending，上一个 Worker 的清理未完成（5 / 13）
//	  - checkReadyWorker：WAA worker manager 已关闭，只在停止服务时，请求随之结束（不列）
//	  - errAccountWorkerOpening：同一账号已在启动（4 / 16）
//	  - 补充池的 errAccountWorkerOpening、errExtraMemberGone：只有带 withExtraStart 的重放，固定账号、不受限（不列）
//	  - errAccountWorkerCapacity：没有替换对象（同分区正在回收 2；每分钟按需替换已满 11，现场冷启动在选号时就不提升）
//	  - errEgressColdStartPaused：出口冷启动闸门暂停，也满足 errAccountWorkerCapacity（3 / 12）
//	  - 不等待的选号、替补与补充池预热的 errAccountWorkerCapacity：不等待、立即返回，不会重复（不列）
//	ensureWorker 登记启动之后（结束时 finishOpening 发调度信号，与 P2 之前相同）：
//	  - startAuthenticatedWorker：所属组织停用，调度本来不挑它，竞态的兜底（不列，与 8 同一出口）
//	  - startAuthenticatedWorker：errProxyPoolPortPaused，IP 池固定端口暂停（8 / 17）
//	  - startReservedWorker：账户 runtime 被其他进程占用，errAccountRuntimeBusy（9 / 18）
//	  - startReservedWorker：等冷启动名额时排队预算用尽，errAccountWorkerCapacity（见 TestQuotaProbeIntegrationWakeLatency）
//	  - 浏览器启动失败（10）
//
// 后台扩容的浏览器启动失败不列：账号仍是备用账号，P2 之前 finishOpening 的信号与扩容协程关闭通道谁先谁后不确定，
// 发起扩容的选号是立即再扩容还是 1 秒后再扩容本来就不确定；额度试探在那里不多发任何信号（同 17、18）
func selfWakeCases() []selfWakeCase {
	const c = partitionNormalC
	busyLine := "额度试探没有额度证据，放开名额 | 原因=账号忙碌"
	holdFileLease := func(env *selfWakeEnv) {
		account, err := env.pool.Account(c)
		if err != nil {
			env.t.Fatal(err)
		}
		directory := filepath.Dir(account.StoragePath)
		leases := filepath.Join(filepath.Dir(directory), ".leases")
		if err := os.MkdirAll(leases, 0o700); err != nil {
			env.t.Fatal(err)
		}
		lock := flock.New(filepath.Join(leases, filepath.Base(directory)+".lock"))
		if locked, err := lock.TryLock(); err != nil || !locked {
			env.t.Fatalf("占住账户文件锁：locked=%t err=%v", locked, err)
		}
		env.t.Cleanup(func() { _ = lock.Unlock() })
	}
	reaping := func(env *selfWakeEnv) {
		env.manager.rebalanceMu.Lock()
		defer env.manager.rebalanceMu.Unlock()
		if env.manager.reaping == nil {
			env.manager.reaping = make(map[aistudio.PoolScope]int)
		}
		env.manager.reaping[aistudio.PoolScopeNormal]++
	}
	replacementsFull := func(env *selfWakeEnv) {
		env.manager.replacements.limit.Store(1)
		env.manager.noteReplacement(context.Background(), aistudio.PoolScopeNormal)
	}
	egressPaused := func(env *selfWakeEnv) {
		gate := coldStartGateFunc(func(string, string, coldStartPath) (func(bool), bool) { return nil, false })
		env.manager.coldStartGate.Store(&gate)
	}
	opening := func(env *selfWakeEnv, n int) {
		if n == 1 {
			env.selfWakeOpening()
		}
	}
	cleanupPending := func(env *selfWakeEnv) {
		account := env.manager.accounts[c]
		account.mu.Lock()
		account.runtimeLease = &aistudio.AccountRuntimeLease{}
		account.mu.Unlock()
		env.t.Cleanup(func() {
			account.mu.Lock()
			account.runtimeLease = nil
			account.mu.Unlock()
		})
	}
	noBootstrap := func(env *selfWakeEnv) {
		if err := env.pool.SetCatalog(c, aistudio.BenefitTierFree, []aistudio.Model{{
			ID: testRuntimeModel, Methods: []string{"generateContent", "countTokens"},
		}}); err != nil {
			env.t.Fatal(err)
		}
		if _, err := env.pool.BootstrapModel(c); err == nil {
			env.t.Fatal("前提：c 没有可用的 WAA 初始化模型")
		}
	}
	missing := func(env *selfWakeEnv) {
		env.manager.mu.Lock()
		delete(env.manager.accounts, c)
		env.manager.mu.Unlock()
	}
	portPaused := func(env *selfWakeEnv, n int) {
		if n == 1 {
			env.selfWakeCoolPort()
		}
	}
	runtimeBusy := func(env *selfWakeEnv) {
		lease, err := aistudio.AcquireAccountRuntimeLease(c)
		if err != nil {
			env.t.Fatal(err)
		}
		env.t.Cleanup(func() { _ = lease.Release() })
	}
	launchFails := func(env *selfWakeEnv) {
		launch := env.manager.launch
		env.manager.launch = func(ctx context.Context, accountID string, options camoufoxnative.Options) (*aistudio.NativeWorker, error) {
			if accountID == c {
				return nil, errors.New("模拟浏览器启动失败")
			}
			return launch(ctx, accountID, options)
		}
	}
	return []selfWakeCase{
		{name: "1 现场冷启动 账号忙碌", want: "账号忙碌", busy: true, loops: true, line: busyLine, prepare: holdFileLease},
		{name: "2 现场冷启动 容量已满 同分区正在回收", want: errAccountWorkerCapacity.Error(), loops: true, line: selfWakePromoteLine, prepare: reaping},
		{name: "3 现场冷启动 出口冷启动闸门暂停", want: errEgressColdStartPaused.Error(), loops: true, line: selfWakePromoteLine, prepare: egressPaused},
		{name: "4 现场冷启动 账号已在启动", want: errAccountWorkerOpening.Error(), line: selfWakePromoteLine, inject: opening},
		{name: "5 现场冷启动 清理未完成", want: errAccountWorkerCleanupPending.Error(), line: selfWakePromoteLine, prepare: cleanupPending},
		{name: "6 现场冷启动 没有 WAA 初始化模型", want: "实时目录没有可用 WAA 初始化模型", line: selfWakePromoteLine, prepare: noBootstrap},
		{name: "7 现场冷启动 Worker 管理器里没有这个账户", want: "账户不存在: " + c, line: selfWakePromoteLine, prepare: missing},
		{name: "8 现场冷启动 IP 池固定端口暂停（登记启动之后）", want: "IP 池固定端口 10003 暂停使用", line: selfWakePromoteLine,
			prepare: func(env *selfWakeEnv) { env.selfWakeFixedPool() }, inject: portPaused},
		{name: "9 现场冷启动 runtime 被其他进程占用（登记启动之后）", want: errAccountRuntimeBusy.Error(), line: selfWakePromoteLine, prepare: runtimeBusy},
		{name: "10 现场冷启动 浏览器启动失败（登记启动之后）", want: "模拟浏览器启动失败", line: selfWakePromoteLine, prepare: launchFails},
		{name: "11 后台扩容 容量已满 每分钟按需替换已满", want: errAccountWorkerCapacity.Error(), expand: true, loops: true, line: selfWakeExpandLine, prepare: replacementsFull},
		{name: "12 后台扩容 出口冷启动闸门暂停", want: errEgressColdStartPaused.Error(), expand: true, loops: true, line: selfWakeExpandLine, prepare: egressPaused},
		{name: "13 后台扩容 清理未完成", want: errAccountWorkerCleanupPending.Error(), expand: true, loops: true, line: selfWakeExpandLine, prepare: cleanupPending},
		{name: "14 后台扩容 没有 WAA 初始化模型", want: "实时目录没有可用 WAA 初始化模型", expand: true, loops: true, line: selfWakeExpandLine, prepare: noBootstrap},
		{name: "15 后台扩容 Worker 管理器里没有这个账户", want: "账户不存在: " + c, expand: true, loops: true, line: selfWakeExpandLine, prepare: missing},
		{name: "16 后台扩容 账号已在启动", want: errAccountWorkerOpening.Error(), expand: true, line: selfWakeExpandLine, inject: opening},
		{name: "17 后台扩容 IP 池固定端口暂停（登记启动之后）", want: "IP 池固定端口 10003 暂停使用", expand: true, line: selfWakeExpandLine,
			prepare: func(env *selfWakeEnv) { env.selfWakeFixedPool() }, inject: portPaused},
		{name: "18 后台扩容 runtime 被其他进程占用（登记启动之后）", want: errAccountRuntimeBusy.Error(), expand: true, line: selfWakeExpandLine, prepare: runtimeBusy},
	}
}

// selfWakeOptions 为一次场景的变体：n 为同时选号的请求数（同一个键，0 即 1），excluded 为选号带排除列表（换号重试，与同模型的请求同队，
// 见 dispatchKey），held 为开始时另一个选号占着名额、到这个时刻放开（0 为不占；上限为 0 时没有名额可占），budget 为其他模型排队上限
// （0 为没有排队预算：试探进行中的现场冷启动立即 429），instantFuse 为没有时间流逝的空转的保险丝：同一个假时刻对 c 的尝试超过它即取消请求
// （0 为不设；另有按全部尝试计的 selfWakeFuse）
type selfWakeOptions struct {
	n           int
	excluded    bool
	held        time.Duration
	budget      time.Duration
	instantFuse int
}

// selfWakeHeldWhy 为占位选号放开名额的原因（不算场景的尝试）
const selfWakeHeldWhy = "占位的选号放开"

// runSelfWake 在 synctest 气泡里跑一次场景：QUOTA_PROBE_LIMIT 为 limit（0 即 P2 之前的行为；1 时键在学习期、名额空着），
// 一次受限的选号（期限 selfWakeDeadline）
func runSelfWake(t *testing.T, test selfWakeCase, limit int) selfWakeOutcome {
	t.Helper()
	return runSelfWakeWith(t, test, limit, selfWakeOptions{})
}

// runSelfWakeWith 同 runSelfWake，按 options 的变体：n 个选号同时开始（结果取第一个的；尝试、行与放开的原因是全部的），
// 保险丝按 n 倍
func runSelfWakeWith(t *testing.T, test selfWakeCase, limit int, options selfWakeOptions) selfWakeOutcome {
	t.Helper()
	const a, b, c = partitionNormalA, partitionNormalB, partitionNormalC
	n := max(options.n, 1)
	manager, pool, requests := partitionTestManager(t, []string{a, b, c}, nil, 2, 2, 0, 1)
	noReplacement := func() bool { return false }
	manager.serviceActive.Store(&noReplacement)
	for _, accountID := range []string{a, b} {
		if _, err := manager.promote(context.Background(), accountID, testRuntimeModel); err != nil {
			t.Fatal(err)
		}
	}
	service := &trackedService{
		lifecycle: manager.lifecycle, pool: pool, requests: requests, workers: manager,
		forbidden: newForbiddenTracker(), quota: newQuotaSharing("", requests),
	}
	service.setQuotaProbeLimit(limit)
	guard := service.quotaProbeGuard()
	guard.observeDaily(quotaProbeTestKey)
	env := &selfWakeEnv{t: t, manager: manager, pool: pool}
	if test.expand {
		// a 在忙（热 Worker 都忙），b 在该模型上冷却 30 分钟（空闲、可替换）：选号为 c 发起后台扩容、等这次扩容
		pool.SetPerAccountConcurrency(1)
		t.Cleanup(holdLease(t, pool, a))
		coolModelFor(t, pool, b, testRuntimeModel, 30*time.Minute)
	} else {
		// a、b 在该模型上冷却 30s（空闲、可替换，不是死槽位）：没有热候选，现场冷启动 c（替换 a 或 b）
		coolModelFor(t, pool, a, testRuntimeModel, 30*time.Second)
		coolModelFor(t, pool, b, testRuntimeModel, 30*time.Second)
	}
	if test.prepare != nil {
		test.prepare(env)
	}
	if options.budget > 0 {
		service.setOtherQueueWait(options.budget)
	}
	// 准备时的账户池变化（冷却、租约）经后台协程转成调度信号：先让它们送完，不落到选号第一次排队之后、多唤醒一次
	synctest.Wait()
	ctx, cancel := context.WithTimeout(service.lifecycle, selfWakeDeadline)
	defer cancel()
	startedAt := time.Now()
	var mu sync.Mutex
	var outcome selfWakeOutcome
	fuse := selfWakeFuse * n
	instant := make(map[time.Duration]int)
	manager.ensureHook = func(accountID string) {
		if accountID != c {
			return
		}
		at := time.Since(startedAt)
		mu.Lock()
		outcome.attempts = append(outcome.attempts, at)
		k := len(outcome.attempts)
		instant[at]++
		burst := instant[at]
		mu.Unlock()
		if k > fuse || (options.instantFuse > 0 && burst > options.instantFuse) {
			cancel()
		}
		if test.expand && !test.loops && n == 1 {
			// 只试一次的后台扩容场景（16、17、18）：扩容协程先等 1ns 假时间，让发起它的选号走完手上那一轮（第一次排队时队首唤醒自己的那次复查）、
			// 在等待里阻塞了再继续。不等时那一轮的候选快照可能取在扩容开始之前（c 不在启动中、也还没被标记），到判断要不要再扩容时扩容却已失败
			// 结束，同一时刻又为 c 扩容一次（与额度试探无关：P2 之前那一遍同样会，-race 下约一两百次里一次）
			time.Sleep(time.Nanosecond)
		}
		if test.inject != nil {
			test.inject(env, k)
		}
	}
	note := func(_ string, message string) {
		if !strings.HasPrefix(message, test.line) {
			return
		}
		mu.Lock()
		outcome.lines = append(outcome.lines, time.Since(startedAt))
		k := len(outcome.lines)
		mu.Unlock()
		if k > fuse {
			cancel()
		}
	}
	guard.onChange = func(events []quotaProbeEvent) {
		mu.Lock()
		defer mu.Unlock()
		for _, event := range events {
			if event.kind == quotaProbeReleased && event.why != selfWakeHeldWhy {
				outcome.whys = append(outcome.whys, event.why)
			}
		}
	}
	if options.held > 0 && limit > 0 {
		holder := guard.begin(aistudio.PoolScopeAll, testRuntimeModel, "req-self-wake-holder", false, nil)
		holder.beginSelection()
		holder.beginRound()
		if decision := holder.claim(); decision.verdict != quotaProbeClaimed {
			t.Fatalf("前提：占位的选号领到名额，实际 %+v", decision)
		}
		time.AfterFunc(options.held, func() { holder.endSelection(selfWakeHeldWhy) })
	}
	selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}
	if options.excluded {
		selection.ExcludedAccountIDs = []string{"self-wake-tried@example.com"}
	}
	errs := make([]error, n)
	elapsed := make([]time.Duration, n)
	var group sync.WaitGroup
	for i := range n {
		run := guard.begin(aistudio.PoolScopeAll, testRuntimeModel, fmt.Sprintf("req-self-wake-%d", i), false, note)
		if (run != nil) != (limit > 0) {
			t.Fatalf("前提：上限 %d 时运行存在=%t", limit, run != nil)
		}
		selectCtx := withQuotaProbeRun(ctx, run)
		if options.budget > 0 {
			selectCtx = withLeaseWaitBudget(selectCtx, service.otherBudget(testRuntimeModel, aistudio.PoolScopeAll))
		}
		group.Go(func() {
			lease, err := service.acquireWarmLease(selectCtx, selection)
			errs[i], elapsed[i] = err, time.Since(startedAt)
			if lease != nil {
				_ = lease.Release()
				t.Errorf("不应取得租约：%s", lease.Account().ID)
			}
		})
	}
	group.Wait()
	outcome.err, outcome.elapsed = errs[0], elapsed[0]
	synctest.Wait()
	if t.Failed() {
		t.FailNow()
	}
	if limit > 0 {
		if status := guard.snapshot(); len(status) != 1 || status[0].state != "learning" || status[0].inflight != 0 {
			t.Fatalf("快照 = %+v，期望仍在学习期、名额已放开", status)
		}
	} else if len(outcome.lines) != 0 {
		t.Fatalf("P2 之前不应有额度试探的行：%v", outcome.lines)
	}
	mu.Lock()
	defer mu.Unlock()
	outcome.attempts = append([]time.Duration(nil), outcome.attempts...)
	outcome.lines = append([]time.Duration(nil), outcome.lines...)
	outcome.whys = append([]string(nil), outcome.whys...)
	return outcome
}

// selfWakeRate 检查尝试的节奏不快于 P2 之前：第 0 秒内最多 2 次（第一次，加第一次排队时队首唤醒自己的那一次复查），
// 之后每秒最多 1 次（每秒一次的复查）；loops 为真时第 1 到第 4 秒每秒至少一次（照常每秒复查），否则一共一次
func selfWakeRate(t *testing.T, label string, attempts []time.Duration, loops bool) {
	t.Helper()
	buckets := make(map[int]int)
	for _, at := range attempts {
		buckets[int(at/time.Second)]++
	}
	for second, count := range buckets {
		limit := 1
		if second == 0 {
			limit = 2
		}
		if count > limit {
			t.Fatalf("%s：第 %d 秒内尝试 %d 次（全部 %v），期望最多 %d 次", label, second, count, attempts, limit)
		}
	}
	if !loops {
		if len(attempts) != 1 {
			t.Fatalf("%s：尝试 %v，期望只试一次", label, attempts)
		}
		return
	}
	for second := 1; second <= 4; second++ {
		if buckets[second] == 0 {
			t.Fatalf("%s：第 %d 秒没有尝试（全部 %v），期望每秒复查一次", label, second, attempts)
		}
	}
}

// selfWakeCompare 检查一个场景两遍的结果：额度试探下对 c 的尝试不快于 P2 之前的节奏（selfWakeRate）、每次尝试都领名额写一行并放开一次
// （放开的原因是这次的失败），结果（错误与假时钟用时）与 P2 之前相同，会重试的到请求期限才结束。delay 为额度试探下第一次尝试推迟的时长
// （名额先被占着）：P2 之前不到期限就结束的，额度试探下晚这么久结束
func selfWakeCompare(t *testing.T, test selfWakeCase, before, probed selfWakeOutcome, delay time.Duration) {
	t.Helper()
	selfWakeRate(t, "额度试探", probed.counted(test), test.loops)
	if !test.busy && len(probed.lines) != len(probed.attempts) {
		t.Fatalf("额度试探下每次尝试应写一行 %q：%d 行、%d 次尝试", test.line, len(probed.lines), len(probed.attempts))
	}
	prefix := "冷启动失败："
	switch {
	case test.busy:
		prefix = ""
	case test.expand:
		prefix = "后台扩容没有启动 Worker："
	}
	if len(probed.whys) != len(probed.counted(test)) {
		t.Fatalf("每次尝试应放开一次名额：放开 %q，尝试 %d 次", probed.whys, len(probed.counted(test)))
	}
	for _, why := range probed.whys {
		if !strings.HasPrefix(why, prefix) || !strings.Contains(why, test.want) {
			t.Fatalf("放开名额的原因 %q，期望 %q 开头、含 %q（场景应走到这个早返回）", why, prefix, test.want)
		}
	}
	if before.err == nil || probed.err == nil || before.err.Error() != probed.err.Error() ||
		probed.elapsed != min(before.elapsed+delay, selfWakeDeadline) {
		t.Fatalf("结果不同：P2 之前 err=%v 用时 %s；额度试探 err=%v 用时 %s（第一次尝试推迟 %s）", before.err, before.elapsed,
			probed.err, probed.elapsed, delay)
	}
	if test.loops && (!errors.Is(probed.err, context.DeadlineExceeded) || probed.elapsed != selfWakeDeadline) {
		t.Fatalf("err=%v 用时 %s，期望每秒复查到 %s 的请求期限才结束", probed.err, probed.elapsed, selfWakeDeadline)
	}
}

// TestQuotaProbeIntegrationNoSelfWake 选号放开自己领的名额之后不会被自己唤醒，不论冷启动、扩容或取租约以什么错误失败
// （selfWakeCases 列出全部早返回与拒绝）：每个场景先按 QUOTA_PROBE_LIMIT=0（P2 之前的行为）跑一遍，再在键处于学习期、名额空着时跑一遍；
// 两遍对 c 的尝试都不快于 P2 之前的节奏（selfWakeRate），结果（错误与假时钟用时）相同，会重试的到请求期限才结束。
// 额度试探下每次尝试都领名额、写一行、放开（行数与尝试数相同，放开的原因是这次的失败），结束时名额已放开、仍在学习期。
// 放开名额若也广播唤醒（或按错误列一份不唤醒的名单、漏掉清理未完成等），会重试的场景在同一假时刻空转到保险丝
func TestQuotaProbeIntegrationNoSelfWake(t *testing.T) {
	for _, test := range selfWakeCases() {
		t.Run(test.name, func(t *testing.T) {
			var before, probed selfWakeOutcome
			t.Run("P2 之前", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { before = runSelfWake(t, test, 0) })
			})
			t.Run("额度试探", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { probed = runSelfWake(t, test, 1) })
			})
			if t.Failed() {
				return
			}
			if !test.busy {
				selfWakeRate(t, "P2 之前", before.attempts, test.loops)
			}
			selfWakeCompare(t, test, before, probed, 0)
		})
	}
}

// selfWakeHeldAt 为 NoSelfWakeHeld 里占位的选号放开名额的时刻：不落在整秒上，之后每秒一次的复查也不与请求期限（4.5s）同时
const selfWakeHeldAt = 250 * time.Millisecond

// TestQuotaProbeIntegrationNoSelfWakeHeld 同 NoSelfWake 的每个场景，但开始时另一个选号占着名额、在 250ms 放开：选号先被额度试探拒绝
// （现场冷启动的 peek、后台扩容的 expansion 被拒）、登记等待，名额空出的同一时刻被唤醒、领到名额，第一次尝试正好在 250ms
// （被拒没有登记时要等 1s 的复查）；之后放开自己的名额同样不唤醒自己（领到名额即撤掉登记），节奏与结果同 NoSelfWake 的检查
// （P2 之前不到期限就结束的，额度试探下晚 250ms 结束）。
// 现场冷启动被拒时要排队等试探结果，两遍都带 30s 的其他模型排队上限
func TestQuotaProbeIntegrationNoSelfWakeHeld(t *testing.T) {
	options := selfWakeOptions{held: selfWakeHeldAt, budget: 30 * time.Second}
	for _, test := range selfWakeCases() {
		t.Run(test.name, func(t *testing.T) {
			var before, probed selfWakeOutcome
			t.Run("P2 之前", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { before = runSelfWakeWith(t, test, 0, options) })
			})
			t.Run("额度试探", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { probed = runSelfWakeWith(t, test, 1, options) })
			})
			if t.Failed() {
				return
			}
			if attempts := probed.counted(test); len(attempts) == 0 || attempts[0] != selfWakeHeldAt {
				t.Fatalf("尝试 %v，期望第一次正好在名额空出的 %s（被拒后登记的等待在空出时被唤醒）", attempts, selfWakeHeldAt)
			}
			selfWakeCompare(t, test, before, probed, selfWakeHeldAt)
		})
	}
}

// selfWakePeak 返回同一个假时刻的最多尝试次数
func selfWakePeak(attempts []time.Duration) int {
	counts, peak := make(map[time.Duration]int), 0
	for _, at := range attempts {
		counts[at]++
		peak = max(peak, counts[at])
	}
	return peak
}

// fanoutSeconds 返回第 1 到第 4 秒（[k s, (k+1) s)，第一个假时刻之后）每秒的尝试次数
func fanoutSeconds(attempts []time.Duration) [4]int {
	var seconds [4]int
	for _, at := range attempts {
		if k := int(at / time.Second); k >= 1 && k <= len(seconds) {
			seconds[k-1]++
		}
	}
	return seconds
}

// TestQuotaProbeIntegrationFanout 同一个键上 32 个受限选号同时进行、都带排除列表（换号重试：与同模型的请求同队，复查后仍要等待时
// 把唤醒交给同队的下一个，见 runtime.go 的 wait），后台扩容在登记启动之前就失败（13、14、15：不发任何调度信号）。每个场景先按
// QUOTA_PROBE_LIMIT=0 跑一遍、再在学习期名额空着时跑一遍，都到请求期限才结束（没有触发保险丝），检查对 c 的尝试：
//   - 第一个假时刻之后的每一秒，额度试探下最多 n 次（每个选号一次）。原因：第一个假时刻之后这里没有任何调度系统的唤醒（扩容失败不发信号、
//     没有租约变化），键在学习期时只有调度系统的唤醒沿队列传，每秒复查与名额空出的接力都不传；选号每秒只有自己的一次复查，被拒了才登记、
//     至多再被接力唤醒一次，领到名额的不再登记，所以每个选号每秒至多试一次（实测每秒多为 30～32 次）。转交不按唤醒的来源时（一律传，即 P2 之前
//     的规则；只有被拒的一轮不传、其余照传；被拒的一轮只传调度系统的唤醒、其余照传），复查与接力唤醒的选号领到名额后照样沿队列传，
//     后面的再领再放开，这一秒的尝试随选号数成倍增长、超过 n（实测约 1.3n 到 11n）
//   - 第 1 到第 4 秒合计不多于 P2 之前：P2 之前每个选号自己的复查多半各扩容一次，复查还沿队列传下去、再唤醒后面的每一个（实测每秒多为约 2n 次，
//     合计约 7n 到 19n 次；额度试探下合计约 3n 到 4n 次）。不逐秒比：P2 之前有的选号某一秒的复查没有扩容、推到下一秒，并行跑别的测试时
//     见过一秒只有 22 次、下一秒 82 次。第一个假时刻（32 个选号陆续排队，每次排队都唤醒队首，这些调度唤醒照常沿队列传；领到名额的扩容
//     失败即放开、接力给下一个登记的）额度试探下的次数随调度先后在 n 到约 5n 之间，可能多于 P2 之前同一时刻（并行跑别的测试时见过
//     P2 之前 59 次、额度试探 152 次），那一刻只由保险丝约束，总数也不比
//   - 保险丝：额度试探下同一个假时刻的尝试超过 P2 之前那一遍最拥挤时刻的 4 倍（至少 8n）即取消请求：回归为没有时间流逝的空转时
//     测试很快失败（以取消结束、不到期限），而不是空转到全部尝试的保险丝
func TestQuotaProbeIntegrationFanout(t *testing.T) {
	const n = 32
	for _, test := range selfWakeCases() {
		if !strings.HasPrefix(test.name, "13 ") && !strings.HasPrefix(test.name, "14 ") && !strings.HasPrefix(test.name, "15 ") {
			continue
		}
		var seconds [2][4]int
		// basePeak 为 P2 之前那一遍最拥挤的一个假时刻的尝试次数（额度试探那一遍的保险丝按它定）
		basePeak := 0
		for limit := range 2 {
			options := selfWakeOptions{n: n, excluded: true, budget: 30 * time.Second}
			if limit > 0 {
				options.instantFuse = 4 * max(basePeak, 2*n)
			}
			var outcome selfWakeOutcome
			t.Run(fmt.Sprintf("%s/上限 %d", test.name, limit), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { outcome = runSelfWakeWith(t, test, limit, options) })
			})
			if t.Failed() {
				return
			}
			if !errors.Is(outcome.err, context.DeadlineExceeded) || outcome.elapsed != selfWakeDeadline {
				t.Fatalf("%s 上限 %d：err=%v 用时 %s，期望到 %s 的请求期限才结束（保险丝 %d）", test.name, limit, outcome.err, outcome.elapsed,
					selfWakeDeadline, options.instantFuse)
			}
			seconds[limit] = fanoutSeconds(outcome.attempts)
			if limit == 0 {
				basePeak = selfWakePeak(outcome.attempts)
			}
		}
		var sums [2]int
		for k := range seconds[1] {
			if seconds[1][k] > n {
				t.Fatalf("%s：第 %d 秒额度试探下对 c 的尝试 %d 次，期望最多 %d 次（每个选号一次；每秒 P2 之前 %v、额度试探 %v）",
					test.name, k+1, seconds[1][k], n, seconds[0], seconds[1])
			}
			sums[0] += seconds[0][k]
			sums[1] += seconds[1][k]
		}
		if sums[1] > sums[0] {
			t.Fatalf("%s：第 1 到第 4 秒对 c 的尝试 P2 之前 %d 次、额度试探 %d 次，期望不多于 P2 之前（每秒 %v 与 %v）",
				test.name, sums[0], sums[1], seconds[0], seconds[1])
		}
	}
}

// parityVariant 为 TestQuotaProbeIntegrationDispatchParity 的一种设置：busyWarm 为排在前面的换号重试还有自己的热 Worker（w2，一直在忙；
// 它的后台扩容被额度试探拒绝，等的是忙碌的热 Worker），否则它没有热候选、只能现场冷启动（被“试探进行中”挡下）；primary 为排队上限是
// PRIMARY_QUEUE_WAIT（模型在主用列表里），否则为 OTHER_QUEUE_WAIT；budget 为排队上限，hold 为每个请求占着 w1 的时长
type parityVariant struct {
	busyWarm bool
	primary  bool
	budget   time.Duration
	hold     time.Duration
}

// parityServed 为一个后到的请求的结果：at 为取得 w1 的时刻（距开始），err 为没有取得时的错误
type parityServed struct {
	id  string
	at  time.Duration
	err error
}

// parityOutcome 为一遍的结果：served 为后到的请求（见 runDispatchParity），retries 为换号重试的错误，launches 为冷启动次数，
// skipped 为换号重试写“不为该模型后台扩容”的次数（后台扩容被额度试探拒绝）
type parityOutcome struct {
	served   []parityServed
	retries  []error
	launches int
	skipped  int
}

// parityRetries、parityLater 为排在前面的换号重试数（都排除了 w1）与后到、能用 w1 的请求数
const (
	parityRetries = 2
	parityLater   = 6
)

// parityW1At 为 w1 第一次空出的时刻
const parityW1At = 100 * time.Millisecond

// runDispatchParity 在 synctest 气泡里跑一次：热 Worker w1 在忙（parityW1At 空出），备用账号 c 冷启动要一分钟（测试期间不会就绪）。
// 同一假时刻依次到来 parityRetries 个换号重试（排除了 w1，同队、排在前面）与 parityLater 个能用 w1 的请求（同队、排在后面）；
// 后到的请求取得 w1 后占用 variant.hold 再放开。QUOTA_PROBE_LIMIT 为 limit，为 1 时键在学习期、唯一的名额一直被别的选号占着：
// 换号重试每一轮都被额度试探拒绝（冷启动被挡下，或后台扩容被挡下、等忙碌的热 Worker），后到的请求的后台扩容同样被拒。
// 后到的请求按取得 w1 的先后排列（没有取得的按到达先后排在后面）
func runDispatchParity(t *testing.T, variant parityVariant, limit int) parityOutcome {
	t.Helper()
	const w1, w2, c = "parity-w1@example.com", "parity-w2@example.com", "parity-c@example.com"
	warm := []string{w1}
	if variant.busyWarm {
		warm = append(warm, w2)
	}
	env := newQuotaProbeEnv(t, time.Minute, limit, warm, []string{c})
	service := env.service
	budgetFor := func() *leaseWaitBudget {
		if variant.primary {
			return service.primaryBudget(testRuntimeModel, aistudio.PoolScopeAll)
		}
		return service.otherBudget(testRuntimeModel, aistudio.PoolScopeAll)
	}
	if variant.primary {
		service.setPrimaryModels([]string{testRuntimeModel}, variant.budget)
	} else {
		service.setOtherQueueWait(variant.budget)
	}
	releaseW1 := holdLease(t, env.pool, w1)
	if variant.busyWarm {
		releaseW2 := holdLease(t, env.pool, w2)
		defer releaseW2()
	}
	if limit > 0 {
		env.guard.observeDaily(quotaProbeTestKey)
		held := env.guard.decide(quotaProbeTestKey, true)
		if held.verdict != quotaProbeClaimed {
			t.Fatalf("前提：别的选号占住唯一的名额，实际 %+v", held)
		}
		defer env.guard.release(held.slot, "测试结束")
	}
	synctest.Wait()
	origin := time.Now()
	time.AfterFunc(parityW1At, releaseW1)
	deadline := origin.Add(variant.budget + time.Second)
	var group sync.WaitGroup
	var mu sync.Mutex
	var outcome parityOutcome
	note := func(_ string, message string) {
		if strings.Contains(message, "不为该模型后台扩容") {
			mu.Lock()
			outcome.skipped++
			mu.Unlock()
		}
	}
	start := func(id string, selection aistudio.AccountSelection, done func(*aistudio.AccountLease, error)) {
		ctx, cancel := context.WithDeadline(withDispatchOrder(withLeaseWaitBudget(service.lifecycle, budgetFor())), deadline)
		var write func(string, string)
		if len(selection.ExcludedAccountIDs) > 0 {
			write = note
		}
		run := env.guard.begin(aistudio.PoolScopeAll, testRuntimeModel, id, false, write)
		if (run != nil) != (limit > 0) {
			t.Fatalf("前提：上限 %d 时运行存在=%t", limit, run != nil)
		}
		group.Go(func() {
			defer cancel()
			defer run.settle("测试结束")
			done(service.acquireWarmLease(withQuotaProbeRun(ctx, run), selection))
		})
		synctest.Wait()
	}
	base := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}
	retry := base
	retry.ExcludedAccountIDs = []string{w1}
	for i := range parityRetries {
		start(fmt.Sprintf("req-parity-retry-%d", i+1), retry, func(lease *aistudio.AccountLease, err error) {
			if lease != nil {
				t.Errorf("换号重试不应取得租约：%s", lease.Account().ID)
				_ = lease.Release()
			}
			mu.Lock()
			outcome.retries = append(outcome.retries, err)
			mu.Unlock()
		})
	}
	for i := range parityLater {
		id := fmt.Sprintf("L%d", i+1)
		start("req-parity-"+id, base, func(lease *aistudio.AccountLease, err error) {
			result := parityServed{id: id, at: time.Since(origin), err: err}
			if lease != nil {
				if account := lease.Account().ID; account != w1 {
					t.Errorf("%s 取得 %s，期望 w1", id, account)
				}
				time.Sleep(variant.hold)
				_ = lease.Release()
			}
			mu.Lock()
			outcome.served = append(outcome.served, result)
			mu.Unlock()
		})
	}
	group.Wait()
	outcome.launches = int(env.launches.Load())
	slices.SortStableFunc(outcome.served, func(a, b parityServed) int {
		if (a.err == nil) != (b.err == nil) {
			if a.err == nil {
				return -1
			}
			return 1
		}
		if a.err == nil {
			return cmp.Compare(a.at, b.at)
		}
		return strings.Compare(a.id, b.id)
	})
	return outcome
}

// parityText 为结果的可读形式
func parityText(served []parityServed) string {
	parts := make([]string, 0, len(served))
	for _, result := range served {
		if result.err != nil {
			parts = append(parts, fmt.Sprintf("%s:%s(%v)", result.id, result.at, result.err))
		} else {
			parts = append(parts, fmt.Sprintf("%s@%s", result.id, result.at))
		}
	}
	return strings.Join(parts, " ")
}

// TestQuotaProbeIntegrationDispatchParity 账号空出的唤醒照常沿队列传到第一个用得上的请求，不论它前面的换号重试是不是被额度试探拒绝：
// 同队排在前面的两个换号重试排除了热 Worker w1、每一轮都被额度试探拒绝（“冷启动”：没有热候选，冷启动被“试探进行中”挡下；“热 Worker
// 在忙”：等自己忙碌的热 Worker，后台扩容被挡下），后面的 6 个请求等 w1。w1 每次空出时账户池的唤醒只到队首的换号重试，它用不上，
// 这一轮又被拒；它把这次调度唤醒交给下一个（第二个换号重试同样交下去），w1 在空出的同一时刻由最早到的后到请求取得。
// 每种设置先按 QUOTA_PROBE_LIMIT=0 跑一遍、再在学习期名额一直被占着时跑一遍：后到的请求取得 w1 的个数、先后与假时刻都与 P2 之前相同，
// 并且就是 100ms、200ms…（先到先得、一个接一个）。被拒的一轮不传调度唤醒时，后到的请求只能等各自每秒一次的复查：100ms 占用、3s 排队上限时
// 只有 2 个在 1s、2s 取得，其余以号池繁忙的 429 结束；3s 占用、30s 上限时 L1 晚几秒到十几秒才取得，先后颠倒。
// 前提也一并检查：P2 之前排在最前的换号重试为 c 冷启动或后台扩容一次，额度试探下一次也没有、换号重试每一轮都被拒
func TestQuotaProbeIntegrationDispatchParity(t *testing.T) {
	variants := map[string]parityVariant{
		"冷启动/OTHER_QUEUE_WAIT":           {budget: 3 * time.Second, hold: 100 * time.Millisecond},
		"冷启动/PRIMARY_QUEUE_WAIT":         {primary: true, budget: 3 * time.Second, hold: 100 * time.Millisecond},
		"热 Worker 在忙/OTHER_QUEUE_WAIT":   {busyWarm: true, budget: 3 * time.Second, hold: 100 * time.Millisecond},
		"热 Worker 在忙/PRIMARY_QUEUE_WAIT": {busyWarm: true, primary: true, budget: 3 * time.Second, hold: 100 * time.Millisecond},
		"冷启动/占用 3s、上限 30s":               {budget: 30 * time.Second, hold: 3 * time.Second},
		"热 Worker 在忙/占用 3s、上限 30s":       {busyWarm: true, budget: 30 * time.Second, hold: 3 * time.Second},
	}
	names := slices.Sorted(maps.Keys(variants))
	for _, name := range names {
		variant := variants[name]
		t.Run(name, func(t *testing.T) {
			var before, probed parityOutcome
			t.Run("P2 之前", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { before = runDispatchParity(t, variant, 0) })
			})
			t.Run("额度试探", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { probed = runDispatchParity(t, variant, 1) })
			})
			if t.Failed() {
				return
			}
			// 前提：P2 之前排在最前的换号重试为 c 冷启动或后台扩容（一次）；额度试探下一次也没有，换号重试每一轮都被拒
			// （冷启动：等额度试探结果到排队上限；热 Worker 在忙：后台扩容被跳过、等忙碌的热 Worker 到排队上限）
			wantReason := waitReasonQuotaProbe
			if variant.busyWarm {
				wantReason = "账号全部忙碌"
			}
			if before.launches != 1 || probed.launches != 0 || (variant.busyWarm && probed.skipped != parityRetries) {
				t.Fatalf("前提：冷启动 P2 之前 %d 次、额度试探 %d 次（期望 1 与 0），后台扩容被跳过 %d 次", before.launches, probed.launches, probed.skipped)
			}
			for _, err := range probed.retries {
				var busy *aistudio.CapacityBusyError
				if !errors.As(err, &busy) || busy.Reason != wantReason {
					t.Fatalf("前提：额度试探下换号重试 err=%v，期望排队超限、最后等待原因 %s", err, wantReason)
				}
			}
			for i, result := range before.served {
				want := parityW1At + time.Duration(i)*variant.hold
				if result.err != nil || result.id != fmt.Sprintf("L%d", i+1) || result.at != want {
					t.Fatalf("P2 之前：%s，期望 L1..L%d 依次在 %s 起每 %s 取得 w1", parityText(before.served), parityLater, parityW1At, variant.hold)
				}
			}
			if len(before.served) != parityLater || parityText(probed.served) != parityText(before.served) {
				t.Fatalf("后到的请求取得 w1 的个数、先后与时刻不同：\nP2 之前 %s\n额度试探 %s", parityText(before.served), parityText(probed.served))
			}
		})
	}
}

// handOnVariant 为 TestQuotaProbeIntegrationRefusalHandsOn 的一种设置：额度试探下排在第二的换号重试在 handOnAt 失去最后的热候选，
// 只剩要冷启动的备用账号，以拒绝块 D 的哪一个返回结束：paused 为键在暂停中（pausedError），否则在学习期、唯一的名额被别的选号占着
// （试探进行中）；budget 为 OTHER_QUEUE_WAIT（0 时没有排队上限，试探进行中立即返回 waitBusyError）；playgroundFirst 为四个请求都是
// Playground 优先的选号（立即返回 noImmediateLeaseError）。want 检查它在额度试探下的错误。
// lease 为对照（TestQuotaProbeIntegrationLeaseEndsHandOn）：H2 在这一轮取得空出槽位的 w2、以租约结束选号，不交唤醒（与 P2 之前相同）
type handOnVariant struct {
	paused          bool
	budget          time.Duration
	playgroundFirst bool
	lease           bool
	want            func(err error) bool
}

// handOnAt 为排在第二的换号重试失去最后的热候选（w2 停用）、同时 w1 空出的时刻
const handOnAt = 500 * time.Millisecond

// handOnOutcome 为一遍的结果：served 为后到的请求（按取得 w1 的先后），second 与 secondAt 为排在第二的换号重试的错误与结束时刻
// （lease 时为取得 w2 的时刻）
type handOnOutcome struct {
	served   []parityServed
	second   error
	secondAt time.Duration
}

// runRefusalHandOn 在 synctest 气泡里跑一次：热 Worker w1、w2、w3 都在忙，备用账号 c 冷启动要一分钟（测试期间不会就绪）。同一假时刻依次到来
// H1（排除 w1）、H2（排除 w1 与 w3）与能用 w1 的 L1、L2（取得后占用 100ms），四个同队。handOnAt 时同一个回调里停用 w2、放开 w1：
// 账户池的唤醒到队首 H1，它用不上 w1、还有忙碌的 w3，要等待时把这次调度唤醒交给 H2；H2 这一轮失去了最后的热候选（只剩 c）。
// QUOTA_PROBE_LIMIT 为 limit：为 0 时 H1 一开始就为 c 后台扩容，H2 等“Worker 正在启动”、把唤醒交下去；为 1 时 H2 被额度试探拒绝、
// 以拒绝结束选号，离开队列之前把唤醒交下去（拒绝块 D 的 refuse）。两种情况下 L1 都在 w1 空出的同一时刻取得。
// variant.lease 时 H1 排除 w1 与 w2、H2 只排除 w1，只有 L1 一个后到的请求；w1、w2 各占着一个槽位，w3 占着两个（单账户并发上限
// 临时调到 2 再取，取完调回 1）。handOnAt 时把单账户并发上限调到 2：w1、w2 同时各空出一个槽位（w3 仍满），账户池只发一次变化通知，
// 调度系统只唤醒队首一次：H1 把这次唤醒交给 H2，H2 取得 w2（占用 2s，测试期间不再放开）、以租约结束选号，不把唤醒交下去（P2 之前如此，
// 取得租约的选号离开队列时只在队首时唤醒下一个），L1 在自己的每秒复查（1s）取得 w1，两种上限相同。
// 不分两次放开 w2 与 w1：那是两次通知，H1 可能在两次之间醒来，第一次的唤醒经 H1 交给 H2、H2 取得 w2 离开后，第二次再唤醒 H1，
// 它交给已排到它后面的 L1，L1 在 500ms 取得 w1（-race 下 1000 次里 5～9 次），与要检查的“在 leave 里交下”分不出来
func runRefusalHandOn(t *testing.T, variant handOnVariant, limit int) handOnOutcome {
	t.Helper()
	const w1, w2, w3, c = "handon-w1@example.com", "handon-w2@example.com", "handon-w3@example.com", "handon-c@example.com"
	env := newQuotaProbeEnv(t, time.Minute, limit, []string{w1, w2, w3}, []string{c})
	service := env.service
	service.setOtherQueueWait(variant.budget)
	if variant.lease {
		// w3 的第二个槽位：之后单账户并发上限调到 2 时 w3 仍满
		env.pool.SetPerAccountConcurrency(2)
		releaseW3Second := holdLease(t, env.pool, w3)
		defer releaseW3Second()
	}
	releaseW1 := holdLease(t, env.pool, w1)
	releaseW2 := holdLease(t, env.pool, w2)
	releaseW3 := holdLease(t, env.pool, w3)
	if variant.lease {
		env.pool.SetPerAccountConcurrency(1)
	}
	defer releaseW1()
	defer releaseW2()
	defer releaseW3()
	if limit > 0 {
		if variant.paused {
			env.tripKey(t, quotaProbeTestKey)
		} else {
			env.guard.observeDaily(quotaProbeTestKey)
			held := env.guard.decide(quotaProbeTestKey, true)
			if held.verdict != quotaProbeClaimed {
				t.Fatalf("前提：别的选号占住唯一的名额，实际 %+v", held)
			}
			defer env.guard.release(held.slot, "测试结束")
		}
	}
	synctest.Wait()
	origin := time.Now()
	time.AfterFunc(handOnAt, func() {
		if variant.lease {
			// 一次账户池操作、一次变化通知：w1、w2 同时空出一个槽位
			env.pool.SetPerAccountConcurrency(2)
			return
		}
		env.setEnabled(t, false, w2)
		releaseW1()
	})
	deadline := origin.Add(4 * time.Second)
	var group sync.WaitGroup
	var mu sync.Mutex
	var outcome handOnOutcome
	start := func(id string, selection aistudio.AccountSelection, done func(*aistudio.AccountLease, error)) {
		ctx, cancel := context.WithDeadline(withDispatchOrder(withLeaseWaitBudget(service.lifecycle,
			service.otherBudget(testRuntimeModel, aistudio.PoolScopeAll))), deadline)
		run := env.guard.begin(aistudio.PoolScopeAll, testRuntimeModel, id, false, nil)
		if (run != nil) != (limit > 0) {
			t.Fatalf("前提：上限 %d 时运行存在=%t", limit, run != nil)
		}
		group.Go(func() {
			defer cancel()
			defer run.settle("测试结束")
			done(service.acquireWarmLease(withQuotaProbeRun(ctx, run), selection))
		})
		synctest.Wait()
	}
	base := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent", PlaygroundFirst: variant.playgroundFirst}
	retry := func(id string, excluded []string, second bool) {
		selection := base
		selection.ExcludedAccountIDs = excluded
		start(id, selection, func(lease *aistudio.AccountLease, err error) {
			if second {
				mu.Lock()
				outcome.second, outcome.secondAt = err, time.Since(origin)
				mu.Unlock()
			}
			if lease != nil {
				if !second || !variant.lease || lease.Account().ID != w2 {
					t.Errorf("%s 不应取得租约：%s", id, lease.Account().ID)
				} else {
					time.Sleep(2 * time.Second)
				}
				_ = lease.Release()
			} else if second && variant.lease {
				t.Errorf("%s 应取得 w2：%v", id, err)
			}
		})
	}
	later := []string{"L1", "L2"}
	if variant.lease {
		retry("req-handon-H1", []string{w1, w2}, false)
		retry("req-handon-H2", []string{w1}, true)
		later = later[:1]
	} else {
		retry("req-handon-H1", []string{w1}, false)
		retry("req-handon-H2", []string{w1, w3}, true)
	}
	for _, id := range later {
		start("req-handon-"+id, base, func(lease *aistudio.AccountLease, err error) {
			result := parityServed{id: id, at: time.Since(origin), err: err}
			if lease != nil {
				if account := lease.Account().ID; account != w1 {
					t.Errorf("%s 取得 %s，期望 w1", id, account)
				}
				time.Sleep(100 * time.Millisecond)
				_ = lease.Release()
			}
			mu.Lock()
			outcome.served = append(outcome.served, result)
			mu.Unlock()
		})
	}
	group.Wait()
	slices.SortStableFunc(outcome.served, func(a, b parityServed) int {
		if (a.err == nil) != (b.err == nil) {
			if a.err == nil {
				return -1
			}
			return 1
		}
		if a.err == nil {
			return cmp.Compare(a.at, b.at)
		}
		return strings.Compare(a.id, b.id)
	})
	return outcome
}

// TestQuotaProbeIntegrationRefusalHandsOn 以额度试探的拒绝结束选号的换号重试不丢转交来的调度唤醒：同一时刻一个账号停用、另一个空出，
// 队首的换号重试把账户池的唤醒交给排在第二的换号重试，它这一轮失去最后的热候选、被额度试探拒绝，以拒绝块 D 的三个返回之一结束
// （暂停中 pausedError、没有排队上限时 waitBusyError、Playground 优先 noImmediateLeaseError）。它不在队首，离开队列（leave）不唤醒
// 任何人；离开之前把还没转交的调度唤醒交下去（refuse），后面的请求在 w1 空出的同一时刻取得，与 QUOTA_PROBE_LIMIT=0（P2 之前它等
// 队首发起的后台扩容、把唤醒交下去）相同。不交时 L1、L2 要等各自每秒一次的复查（1s、1.1s，先后还可能颠倒）
func TestQuotaProbeIntegrationRefusalHandsOn(t *testing.T) {
	isPaused := func(err error) bool {
		var quota *aistudio.PrimaryQuotaError
		return errors.As(err, &quota) && quota.Kind == aistudio.QuotaFailProbePause
	}
	isWaitBusy := func(err error) bool {
		var busy *aistudio.CapacityBusyError
		return errors.As(err, &busy) && busy.Reason == waitReasonQuotaProbe
	}
	isNoImmediate := func(err error) bool {
		var noImmediate *noImmediateLeaseError
		return errors.As(err, &noImmediate) && noImmediate.reason == quotaProbeReasonWaiting
	}
	variants := map[string]handOnVariant{
		"暂停中":                      {paused: true, budget: 3 * time.Second, want: isPaused},
		"试探进行中/OTHER_QUEUE_WAIT=0": {budget: 0, want: isWaitBusy},
		"试探进行中/Playground 优先":      {budget: 3 * time.Second, playgroundFirst: true, want: isNoImmediate},
	}
	for _, name := range slices.Sorted(maps.Keys(variants)) {
		variant := variants[name]
		t.Run(name, func(t *testing.T) {
			var before, probed handOnOutcome
			t.Run("P2 之前", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { before = runRefusalHandOn(t, variant, 0) })
			})
			t.Run("额度试探", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { probed = runRefusalHandOn(t, variant, 1) })
			})
			if t.Failed() {
				return
			}
			// 前提：额度试探下排在第二的换号重试在 handOnAt 以这种拒绝结束；P2 之前它不是这样结束的
			if !variant.want(probed.second) || probed.secondAt != handOnAt {
				t.Fatalf("前提：额度试探下 H2 err=%v 在 %s 结束，期望在 %s 以这种拒绝结束", probed.second, probed.secondAt, handOnAt)
			}
			if variant.want(before.second) || before.secondAt == handOnAt {
				t.Fatalf("前提：P2 之前 H2 err=%v 在 %s 结束，不应在 %s 以额度试探的拒绝结束", before.second, before.secondAt, handOnAt)
			}
			want := fmt.Sprintf("L1@%s L2@%s", handOnAt, handOnAt+100*time.Millisecond)
			if parityText(before.served) != want {
				t.Fatalf("P2 之前：%s，期望 %s", parityText(before.served), want)
			}
			if parityText(probed.served) != parityText(before.served) {
				t.Fatalf("后到的请求取得 w1 的先后与时刻不同：\nP2 之前 %s\n额度试探 %s", parityText(before.served), parityText(probed.served))
			}
		})
	}
}

// TestQuotaProbeIntegrationLeaseEndsHandOn 拒绝时交下唤醒（refuse）只在额度试探拒绝的返回上，不在选号的每个出口（离开队列的 leave）：
// w1、w2 由一次账户池操作同时空出一个槽位（单账户并发上限调到 2，只有一次变化通知、一次调度唤醒，见 runRefusalHandOn），
// 队首的换号重试 H1 把这次唤醒交给 H2，H2 取得 w2、以租约结束选号，P2 之前它不把唤醒交下去（leave 只在队首离开时唤醒下一个），
// 后到的 L1 在自己的每秒复查（1s）取得同时空出的 w1。额度试探下（暂停中、学习期名额被占着）与 QUOTA_PROBE_LIMIT=0
// 相同，QUOTA_PROBE_LIMIT=0 也与 P2 之前相同：在 leave 里交下调度唤醒时两种上限的 L1 都在 500ms 取得（QUOTA_PROBE_LIMIT=0 时
// 调度唤醒的记录从不取走，P2 之前没有这次转交）
func TestQuotaProbeIntegrationLeaseEndsHandOn(t *testing.T) {
	variants := map[string]handOnVariant{
		"暂停中":   {paused: true, budget: 3 * time.Second, lease: true},
		"试探进行中": {budget: 3 * time.Second, lease: true},
	}
	want := "L1@" + schedulingRecheck.String()
	for _, name := range slices.Sorted(maps.Keys(variants)) {
		variant := variants[name]
		t.Run(name, func(t *testing.T) {
			for _, limit := range []int{0, 1} {
				t.Run(fmt.Sprintf("QUOTA_PROBE_LIMIT=%d", limit), func(t *testing.T) {
					var outcome handOnOutcome
					synctest.Test(t, func(t *testing.T) { outcome = runRefusalHandOn(t, variant, limit) })
					if t.Failed() {
						return
					}
					if outcome.second != nil || outcome.secondAt != handOnAt {
						t.Fatalf("前提：H2 err=%v 在 %s 结束，期望在 %s 取得 w2", outcome.second, outcome.secondAt, handOnAt)
					}
					if got := parityText(outcome.served); got != want {
						t.Fatalf("L1：%s，期望 %s（取得租约的 H2 不把唤醒交下去，与 P2 之前相同）", got, want)
					}
				})
			}
		})
	}
}

// stateOrderAt 为 TestQuotaProbeIntegrationStateWakeOrder 里 w1 空出、键的状态同时变化的时刻
const stateOrderAt = 500 * time.Millisecond

// runStateWakeOrder 在 synctest 气泡里跑一次：热 Worker w1、w2 在忙（w2 一直在忙），备用账号 c 冷启动要一分钟（测试期间不会就绪），
// OTHER_QUEUE_WAIT=3s。同一假时刻依次到来 6 个同队的请求，取得 w1 后占用 100ms。QUOTA_PROBE_LIMIT 为 limit，为 1 时键在学习期、
// 唯一的名额被别的选号占着：6 个请求的后台扩容都被拒（各写一行“不为该模型后台扩容”），只被挡下后台扩容、等忙碌的热 Worker。
// stateOrderAt 时同一个回调里放开 w1 并调用 change（上限为 0 时不调；first 为先调 change 再放开），这之前检查 6 个请求的后台扩容都被拒。
// 返回按取得 w1 的先后排列的结果
func runStateWakeOrder(t *testing.T, limit int, change func(*testing.T, *quotaProbeEnv), first bool) []parityServed {
	t.Helper()
	const w1, w2, c = "order-w1@example.com", "order-w2@example.com", "order-c@example.com"
	env := newQuotaProbeEnv(t, time.Minute, limit, []string{w1, w2}, []string{c})
	service := env.service
	service.setOtherQueueWait(3 * time.Second)
	releaseW1 := holdLease(t, env.pool, w1)
	releaseW2 := holdLease(t, env.pool, w2)
	defer releaseW2()
	if limit > 0 {
		env.guard.observeDaily(quotaProbeTestKey)
		held := env.guard.decide(quotaProbeTestKey, true)
		if held.verdict != quotaProbeClaimed {
			t.Fatalf("前提：别的选号占住唯一的名额，实际 %+v", held)
		}
		defer env.guard.release(held.slot, "测试结束")
	}
	synctest.Wait()
	origin := time.Now()
	var mu sync.Mutex
	skipped := 0
	time.AfterFunc(stateOrderAt, func() {
		mu.Lock()
		parked := skipped
		mu.Unlock()
		if limit > 0 && parked != parityLater {
			t.Errorf("前提：状态变化之前 %d 个请求的后台扩容被拒，期望 %d 个", parked, parityLater)
		}
		if first && limit > 0 {
			change(t, env)
		}
		releaseW1()
		if !first && limit > 0 {
			change(t, env)
		}
	})
	note := func(_ string, message string) {
		if strings.Contains(message, "不为该模型后台扩容") {
			mu.Lock()
			skipped++
			mu.Unlock()
		}
	}
	deadline := origin.Add(4 * time.Second)
	var group sync.WaitGroup
	var served []parityServed
	for i := range parityLater {
		id := fmt.Sprintf("L%d", i+1)
		ctx, cancel := context.WithDeadline(withDispatchOrder(withLeaseWaitBudget(service.lifecycle,
			service.otherBudget(testRuntimeModel, aistudio.PoolScopeAll))), deadline)
		run := env.guard.begin(aistudio.PoolScopeAll, testRuntimeModel, "req-order-"+id, false, note)
		group.Go(func() {
			defer cancel()
			defer run.settle("测试结束")
			lease, err := service.acquireWarmLease(withQuotaProbeRun(ctx, run), aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"})
			result := parityServed{id: id, at: time.Since(origin), err: err}
			if lease != nil {
				if account := lease.Account().ID; account != w1 {
					t.Errorf("%s 取得 %s，期望 w1", id, account)
				}
				time.Sleep(100 * time.Millisecond)
				_ = lease.Release()
			}
			mu.Lock()
			served = append(served, result)
			mu.Unlock()
		})
		synctest.Wait()
	}
	group.Wait()
	slices.SortStableFunc(served, func(a, b parityServed) int {
		if (a.err == nil) != (b.err == nil) {
			if a.err == nil {
				return -1
			}
			return 1
		}
		if a.err == nil {
			return cmp.Compare(a.at, b.at)
		}
		return strings.Compare(a.id, b.id)
	})
	return served
}

// TestQuotaProbeIntegrationStateWakeOrder 状态变化不打乱等忙碌热 Worker 的请求的先后：6 个请求都有忙碌的热 Worker，额度试探只挡下了
// 它们的后台扩容（登记为 quotaProbePark.expansion）。w1 空出的同一时刻键的状态变化（成功、进入暂停、设置变化、设置改为 0；先后两种顺序）：
// 状态变化不唤醒它们，w1 照常由账户池唤醒的队首取得，6 个请求在 500ms、600ms…1s 依次取得，与 QUOTA_PROBE_LIMIT=0 相同。
// 状态变化若唤醒全部登记的等待者，醒来的任何一个都能抢在队首之前取走 w1（变异检查里是 L6 或 L4 在 500ms 取得）
func TestQuotaProbeIntegrationStateWakeOrder(t *testing.T) {
	changes := map[string]func(*testing.T, *quotaProbeEnv){
		"成功": func(t *testing.T, env *quotaProbeEnv) {
			if !env.guard.observeSuccess(quotaProbeTestKey) {
				t.Error("前提：成功应退出学习期")
			}
		},
		"进入暂停": func(t *testing.T, env *quotaProbeEnv) {
			var failure quotaProbeFailure
			for range env.guard.params.tripStreak {
				failure = env.guard.coldFailure(nil, quotaProbeTestKey)
			}
			if !failure.paused {
				t.Errorf("前提：连续冷启动的每日额度失败应进入暂停：%+v", failure)
			}
		},
		"设置变化":   func(_ *testing.T, env *quotaProbeEnv) { env.service.setQuotaProbeLimit(2) },
		"设置改为 0": func(_ *testing.T, env *quotaProbeEnv) { env.service.setQuotaProbeLimit(0) },
	}
	var want string
	for i := range parityLater {
		if i > 0 {
			want += " "
		}
		want += fmt.Sprintf("L%d@%s", i+1, stateOrderAt+time.Duration(i)*100*time.Millisecond)
	}
	var before []parityServed
	t.Run("P2 之前", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { before = runStateWakeOrder(t, 0, nil, false) })
	})
	if got := parityText(before); got != want {
		t.Fatalf("P2 之前：%s，期望 %s", got, want)
	}
	for _, name := range slices.Sorted(maps.Keys(changes)) {
		for _, first := range []bool{false, true} {
			order := "先放开 w1"
			if first {
				order = "先变化"
			}
			t.Run(name+"/"+order, func(t *testing.T) {
				var probed []parityServed
				synctest.Test(t, func(t *testing.T) { probed = runStateWakeOrder(t, 1, changes[name], first) })
				if got := parityText(probed); got != want {
					t.Fatalf("额度试探：%s，期望与 P2 之前相同：%s", got, want)
				}
			})
		}
	}
}

// TestQuotaProbeDispatchWakeSource 唤醒的来源：调度系统的唤醒（joinAt 唤醒队首、passOn 唤醒下一个、wakeHeads 唤醒每个队列的队首、
// leave 唤醒新的队首）都记下来源，额度试探唤醒登记的等待者（空出名额的接力、状态变化）只唤醒、不记；状态变化另调的 wake 广播经
// wakeHeads，照常记下来源。passOnDispatched 只在调度系统唤醒过时交给下一个、取走记录。forwards：没有运行时一律交、不碰记录
// （功能关闭时与 P2 之前相同）；有运行时每次都取走记录，本轮键不在学习期或刹车中时一律交，受限的一轮只在调度系统唤醒过时交，
// 每轮开始（beginRound）清掉受限的标记
func TestQuotaProbeDispatchWakeSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		woken := func(waiter *dispatchWaiter) bool {
			select {
			case <-waiter.wake:
				return true
			default:
				return false
			}
		}
		// expect 检查等待者被唤醒了没有、调度来源记下了没有（取走记录）
		expect := func(label string, waiter *dispatchWaiter, wake, dispatched bool) {
			t.Helper()
			if got, source := woken(waiter), waiter.takeDispatched(); got != wake || source != dispatched {
				t.Fatalf("%s：唤醒=%t 调度来源=%t，期望 %t 与 %t", label, got, source, wake, dispatched)
			}
		}
		queue := newDispatchQueue()
		first := queue.joinAt("k", 1)
		expect("joinAt 唤醒队首（自己）", first, true, true)
		second := queue.joinAt("k", 2)
		expect("joinAt 唤醒队首", first, true, true)
		expect("joinAt 不唤醒排在后面的", second, false, false)
		queue.passOn(first)
		expect("passOn 唤醒下一个", second, true, true)
		queue.wakeHeads()
		expect("wakeHeads 唤醒队首", first, true, true)
		expect("wakeHeads 不唤醒队首之后的", second, false, false)

		guard := newQuotaProbeGuard(nil)
		guard.setLimit(1)
		guard.observeDaily(quotaProbeTestKey)
		held := guard.decide(quotaProbeTestKey, true)
		if held.verdict != quotaProbeClaimed {
			t.Fatalf("前提：领到名额，实际 %+v", held)
		}
		guard.park(quotaProbeTestKey, second, guard.decide(quotaProbeTestKey, false).woke, false)
		guard.release(held.slot, "测试放开")
		expect("名额空出的接力", second, true, false)
		guard.unpark(quotaProbeTestKey, second)
		guard.park(quotaProbeTestKey, second, guard.decide(quotaProbeTestKey, false).woke, false)
		guard.observeSuccess(quotaProbeTestKey)
		expect("状态变化（成功）", second, true, false)

		// 状态变化另经 wake 广播（生产为 notifySchedulingIfAny → wakeHeads）：那一次是调度系统的唤醒，队首记下来源
		wired := newQuotaProbeGuard(queue.wakeHeads)
		wired.setLimit(1)
		expect("设置变化的 wake 广播（wakeHeads）", first, true, true)
		wired.observeDaily(quotaProbeTestKey)
		wired.observeSuccess(quotaProbeTestKey)
		expect("成功的 wake 广播（wakeHeads）", first, true, true)
		expect("wake 广播不唤醒队首之后的", second, false, false)

		// passOnDispatched：调度系统唤醒过才交给下一个，并取走记录
		queue.passOnDispatched(first)
		expect("passOnDispatched：没有调度唤醒时不交", second, false, false)
		first.dispatched.Store(true)
		queue.passOnDispatched(first)
		expect("passOnDispatched：调度唤醒过时交给下一个", second, true, true)
		if first.dispatched.Load() {
			t.Fatal("passOnDispatched 应取走记录")
		}
		queue.passOnDispatched(nil)

		queue.leave(first)
		expect("leave 唤醒新的队首", second, true, true)

		var none *quotaProbeRun
		second.dispatched.Store(true)
		if !none.forwards(second) || !second.dispatched.Load() {
			t.Fatal("没有运行时应一律交、不碰记录")
		}
		guard.observeDaily(quotaProbeTestKey)
		run := guard.begin(aistudio.PoolScopeAll, testRuntimeModel, "req-source", false, nil)
		run.beginRound()
		if !run.forwards(second) || second.dispatched.Load() {
			t.Fatal("本轮不受限（没有调用 engaged）：应一律交，并取走记录")
		}
		run.beginRound()
		if !run.engaged() {
			t.Fatal("前提：键在学习期")
		}
		if run.forwards(second) {
			t.Fatal("受限的一轮、调度系统没有唤醒过：不应交（之前的唤醒已在不受限的一轮取走）")
		}
		second.dispatched.Store(true)
		if !run.forwards(second) || second.dispatched.Load() {
			t.Fatal("受限的一轮、调度系统唤醒过：应交，并取走记录")
		}
		run.beginRound()
		if !run.forwards(second) {
			t.Fatal("每轮开始应清掉受限的标记：之后不受限的一轮照常交")
		}
		queue.leave(second)
	})
}

// quotaProbeHeldEnv 为一个键处于学习期、名额被占着（held）的环境：备用账号 standby 冷启动 2s，没有热 Worker
func quotaProbeHeldEnv(t *testing.T, standby []string) (*quotaProbeEnv, *quotaProbeSlot) {
	t.Helper()
	env := newQuotaProbeEnv(t, 2*time.Second, 1, nil, standby)
	env.guard.observeDaily(quotaProbeTestKey)
	held := env.guard.decide(quotaProbeTestKey, true)
	if held.verdict != quotaProbeClaimed {
		t.Fatalf("前提：占住名额，实际 %+v", held)
	}
	return env, held.slot
}

// heldSelection 为一次受限的选号（到达序号此刻取，排在之前建立的后面）：期限 deadline、其他模型排队上限 budget
type heldSelection struct {
	ctx     context.Context
	run     *quotaProbeRun
	lease   *aistudio.AccountLease
	err     error
	elapsed time.Duration
}

// startHeld 开始一次选号（selection 为选择条件），结束后记下租约、错误与用时（距 origin）
func startHeld(t *testing.T, env *quotaProbeEnv, group *sync.WaitGroup, origin time.Time, id string, selection aistudio.AccountSelection,
	deadline time.Duration, budget time.Duration) *heldSelection {
	t.Helper()
	service := env.service
	service.setOtherQueueWait(budget)
	ctx := withDispatchOrder(withLeaseWaitBudget(service.lifecycle, service.otherBudget(selection.ModelID, aistudio.PoolScopeAll)))
	ctx, cancel := context.WithDeadline(ctx, origin.Add(deadline))
	run := env.guard.begin(aistudio.PoolScopeAll, selection.ModelID, id, false, nil)
	out := &heldSelection{ctx: withQuotaProbeRun(ctx, run), run: run}
	group.Go(func() {
		defer cancel()
		out.lease, out.err = service.acquireWarmLease(out.ctx, selection)
		out.elapsed = time.Since(origin)
	})
	t.Cleanup(func() {
		if out.lease != nil {
			_ = out.lease.Release()
		}
		run.settle("测试结束")
	})
	return out
}

// TestQuotaProbeIntegrationWakeOrder 名额空出按到达先后：R1、R2 同队（R1 先到、是队首），都被“试探进行中”挡下、登记了等待；占着的名额
// 在 500ms 放开（没有结论）。每次都是 R1 领到（2s 冷启动，2.5s 取得租约），R2 不被这次空出唤醒，R1 的冷启动一直占着名额、R2 到期限
// （3.5s）也没有轮到。空出时唤醒登记的全部等待者时，后登记的 R2 多半先跑、先领，最早到、排队预算剩得最少的请求反而等不到（重复 30 次）
func TestQuotaProbeIntegrationWakeOrder(t *testing.T) {
	selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}
	for round := range 30 {
		synctest.Test(t, func(t *testing.T) {
			env, held := quotaProbeHeldEnv(t, []string{"probe-order-1@example.com", "probe-order-2@example.com"})
			origin := time.Now()
			var group sync.WaitGroup
			r1 := startHeld(t, env, &group, origin, "req-order-1", selection, 3500*time.Millisecond, 30*time.Second)
			synctest.Wait()
			r2 := startHeld(t, env, &group, origin, "req-order-2", selection, 3500*time.Millisecond, 30*time.Second)
			synctest.Wait()
			time.Sleep(500 * time.Millisecond)
			env.guard.release(held, "测试放开")
			group.Wait()
			if r1.err != nil || r1.elapsed != 2500*time.Millisecond {
				t.Fatalf("第 %d 次：R1（先到）err=%v 用时 %s，期望 500ms 领到名额、2.5s 取得租约；R2 err=%v 用时 %s",
					round, r1.err, r1.elapsed, r2.err, r2.elapsed)
			}
			if !errors.Is(r2.err, context.DeadlineExceeded) || r2.elapsed != 3500*time.Millisecond {
				t.Fatalf("第 %d 次：R2（后到）err=%v 用时 %s，期望一直等到 3.5s 的期限", round, r2.err, r2.elapsed)
			}
		})
	}
}

// TestQuotaProbeIntegrationBatonPass 空出的名额先交给最早登记的，它这一轮没有用上就交给下一个：R1（先到，只能用 c1）与 R2（后到，
// 只能用 c2；AllowedAccountIDs 不同，不同队，都是队首）都被“试探进行中”挡下、登记了等待；500ms 时 c1 由别处开始启动（不发调度信号）、
// 占着的名额同时放开。R1 先被唤醒，c1 正在启动、没有别的备用账号，按“Worker 正在启动”等待（这一轮没有领名额也没有被拒），等待前把名额
// 交给 R2：R2 在同一时刻领到、冷启动 c2，2.5s 取得租约。不交下去（或每轮开始没有撤掉登记、取不到交来的名额）时 R2 要等 1s 的复查，3s 才取得
func TestQuotaProbeIntegrationBatonPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const c1, c2 = "probe-baton-1@example.com", "probe-baton-2@example.com"
		env, held := quotaProbeHeldEnv(t, []string{c1, c2})
		origin := time.Now()
		var group sync.WaitGroup
		selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}
		selection.AllowedAccountIDs = []string{c1}
		r1 := startHeld(t, env, &group, origin, "req-baton-1", selection, 3500*time.Millisecond, 30*time.Second)
		synctest.Wait()
		selection.AllowedAccountIDs = []string{c2}
		r2 := startHeld(t, env, &group, origin, "req-baton-2", selection, 3500*time.Millisecond, 30*time.Second)
		synctest.Wait()
		time.Sleep(500 * time.Millisecond)
		holdOpening(t, env.service.workers, c1)
		env.guard.release(held, "测试放开")
		group.Wait()
		if r2.err != nil || r2.elapsed != 2500*time.Millisecond || r2.lease.Account().ID != c2 {
			t.Fatalf("R2：err=%v 用时 %s，期望 500ms 接到 R1 没有用上的名额、冷启动 c2、2.5s 取得租约", r2.err, r2.elapsed)
		}
		if !errors.Is(r1.err, context.DeadlineExceeded) || r1.elapsed != 3500*time.Millisecond {
			t.Fatalf("R1：err=%v 用时 %s，期望等 c1 的启动到 3.5s 的期限", r1.err, r1.elapsed)
		}
		if launched := env.launchedAccounts(); !slices.Equal(launched, []string{c2}) {
			t.Fatalf("冷启动 %v，期望只有 R2 的 c2", launched)
		}
	})
}

// TestQuotaProbeIntegrationWakeLatency 名额空出的唤醒按时到：R1 领到名额（学习期名额，或暂停到期后的试探票）现场冷启动，启动已登记
// （占着启动占位）之后在等冷启动名额时排队预算用尽（2.5s，errAccountWorkerCapacity），放开名额（试探票交还闸门，回到学习期）；R2 同一个键、
// 早已被“试探进行中”挡下、排着队，同队排在它前面的是一个在等别的东西的请求（finishOpening 与状态变化的广播只唤醒队首，这里用一个不复查的
// 等待者代替）。R2 在 R1 放开的同一假时刻被唤醒、领到名额，冷启动名额 1ns 后空出、2s 冷启动后取得租约（4.5s+1ns）；不按登记唤醒时要等
// 每秒一次的复查（3s），5s 才取得
func TestQuotaProbeIntegrationWakeLatency(t *testing.T) {
	for _, ticket := range []bool{false, true} {
		name := "学习期名额"
		if ticket {
			name = "试探票"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { quotaProbeWakeLatency(t, ticket) })
		})
	}
}

// quotaProbeWakeLatency 为 TestQuotaProbeIntegrationWakeLatency 的一遍：ticket 为键在暂停到期未认领（R1 领到的是试探票）
func quotaProbeWakeLatency(t *testing.T, ticket bool) {
	const c1, c2 = "probe-wake-1@example.com", "probe-wake-2@example.com"
	env := newQuotaProbeEnv(t, 2*time.Second, 1, nil, []string{c1, c2})
	service, guard, manager := env.service, env.guard, env.service.workers
	if ticket {
		env.tripKey(t, quotaProbeTestKey)
		time.Sleep(guard.params.pauseBase)
		if state := guard.gate.State(quotaProbeTestKey); state != gateExpired {
			t.Fatalf("前提：暂停到期未认领，实际 %v", state)
		}
	} else {
		guard.observeDaily(quotaProbeTestKey)
	}
	// 冷启动名额全部占满，2.5s+1ns 时空出（R1 等名额到 2.5s 的排队预算用尽，R2 在那之后领到名额才拿到）
	var held []func()
	for {
		release, ok := manager.startupSlots.tryAcquire(manager.warmConcurrencyValue)
		if !ok {
			break
		}
		held = append(held, release)
	}
	if len(held) == 0 {
		t.Fatal("前提：应占到冷启动名额")
	}
	time.AfterFunc(2500*time.Millisecond+time.Nanosecond, func() {
		for _, release := range held {
			release()
		}
	})
	selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}
	base := service.lifecycle
	service.setOtherQueueWait(2500 * time.Millisecond)
	ctx1 := withLeaseWaitBudget(base, service.otherBudget(testRuntimeModel, aistudio.PoolScopeAll))
	service.setOtherQueueWait(10 * time.Second)
	ctx2 := withLeaseWaitBudget(base, service.otherBudget(testRuntimeModel, aistudio.PoolScopeAll))
	run1 := guard.begin(aistudio.PoolScopeAll, testRuntimeModel, "req-wake-1", false, nil)
	run2 := guard.begin(aistudio.PoolScopeAll, testRuntimeModel, "req-wake-2", false, nil)
	ctx1, ctx2 = withQuotaProbeRun(ctx1, run1), withQuotaProbeRun(ctx2, run2)
	// 同队排在 R2 前面的等待者（不复查）：广播只唤醒它
	head := manager.dispatch.joinAt(dispatchKey(aistudio.ScopedSelection(ctx2, selection)), 1)
	defer manager.dispatch.leave(head)
	startedAt := time.Now()
	var err1 error
	var elapsed1 time.Duration
	var group sync.WaitGroup
	group.Go(func() {
		lease, err := service.acquireWarmLease(ctx1, selection)
		err1, elapsed1 = err, time.Since(startedAt)
		if lease != nil {
			_ = lease.Release()
		}
	})
	synctest.Wait()
	if ticket {
		if state := guard.gate.State(quotaProbeTestKey); state != gateProbing {
			t.Fatalf("前提：R1 领着试探票，闸门状态 %v", state)
		}
	} else if status := guard.snapshot(); len(status) != 1 || status[0].inflight != 1 {
		t.Fatalf("前提：R1 占着名额，快照 = %+v", status)
	}
	lease, err := service.acquireWarmLease(ctx2, selection)
	elapsed2 := time.Since(startedAt)
	group.Wait()
	var busy *aistudio.CapacityBusyError
	if !errors.As(err1, &busy) || elapsed1 != 2500*time.Millisecond {
		t.Fatalf("R1：err=%v 用时 %s，期望等冷启动名额到 2.5s 排队预算用尽", err1, elapsed1)
	}
	if err != nil || lease == nil {
		t.Fatalf("R2 应取得租约：%v", err)
	}
	defer func() { _ = lease.Release() }()
	if want := 4500*time.Millisecond + time.Nanosecond; elapsed2 != want {
		t.Fatalf("R2 用时 %s，期望 %s（R1 放开名额的同一时刻被唤醒、领到名额，冷启动名额空出后 2s 冷启动）", elapsed2, want)
	}
	if launches := env.launches.Load(); launches != 1 {
		t.Fatalf("浏览器启动 %d 次，期望只有 R2 的一次", launches)
	}
	run2.settle("测试结束")
}

// TestQuotaProbeIntegrationStateWake 状态变化唤醒登记的全部等待者，不只是队首：R1、R2（各只能用一个备用账号，不同队）都被“试探进行中”挡下，
// 各自队里排在前面的是一个在等别的东西的请求（广播只唤醒队首，这里用不复查的等待者代替），其他模型排队上限 900ms；500ms 时成功（键退出
// 学习期）或设置改为 0：两个都在这一刻醒来、各自冷启动，2.5s 取得租约；进入暂停：两个都在这一刻以暂停的 429 返回。只广播时两个都要到 900ms
// 才以等额度试探结果的号池繁忙返回
func TestQuotaProbeIntegrationStateWake(t *testing.T) {
	standby := quotaProbeIDs("probe-state", 2)
	for _, event := range []string{"成功", "设置改为 0", "进入暂停"} {
		t.Run(event, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env, _ := quotaProbeHeldEnv(t, standby)
				origin := time.Now()
				var group sync.WaitGroup
				var selected []*heldSelection
				for i, accountID := range standby {
					selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent", AllowedAccountIDs: []string{accountID}}
					head := env.service.workers.dispatch.joinAt(dispatchKey(aistudio.ScopedSelection(env.service.lifecycle, selection)), 1)
					defer env.service.workers.dispatch.leave(head)
					selected = append(selected, startHeld(t, env, &group, origin, fmt.Sprintf("req-state-%d", i+1), selection,
						10*time.Second, 900*time.Millisecond))
					synctest.Wait()
				}
				r1, r2 := selected[0], selected[1]
				time.Sleep(500 * time.Millisecond)
				switch event {
				case "成功":
					env.guard.observeSuccess(quotaProbeTestKey)
				case "设置改为 0":
					env.service.setQuotaProbeLimit(0)
				default:
					for range env.guard.params.tripStreak {
						env.guard.coldFailure(nil, quotaProbeTestKey)
					}
				}
				group.Wait()
				for _, selected := range selected {
					if event == "进入暂停" {
						var quota *aistudio.PrimaryQuotaError
						if !errors.As(selected.err, &quota) || quota.Kind != aistudio.QuotaFailProbePause || selected.elapsed != 500*time.Millisecond {
							t.Fatalf("R1 err=%v 用时 %s；R2 err=%v 用时 %s，期望都在 500ms 以暂停的 429 返回", r1.err, r1.elapsed, r2.err, r2.elapsed)
						}
					} else if selected.err != nil || selected.elapsed != 2500*time.Millisecond {
						t.Fatalf("R1 err=%v 用时 %s；R2 err=%v 用时 %s，期望都在 500ms 醒来、2.5s 取得租约", r1.err, r1.elapsed, r2.err, r2.elapsed)
					}
				}
			})
		})
	}
}
