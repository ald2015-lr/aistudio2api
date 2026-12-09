package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// reviewTestEnv 为后台浏览器复核的测试环境：Camoufox 后端（路径只是占位，Worker 启动由 launch 替换），每个账户都有可初始化的模型目录，
// 需要登录登记表在内存，接口复核由 prober 给出；复核器不等启动延迟与首轮预热、两次开始不间隔，每次 reviewOnce 只做一轮
type reviewTestEnv struct {
	manager  *accountWorkerManager
	pool     *aistudio.AccountPool
	requests *requestRegistry
	service  *trackedService
	review   *authReview
	prober   *probeTestService
	ctx      context.Context
	// launch 按账户给出 Worker 启动的结果；launches 为启动次数，running 与 peak 为同时进行的启动数与其最大值
	launchMu sync.Mutex
	launch   func(accountID string) (*aistudio.NativeWorker, error)
	launches atomic.Int32
	running  atomic.Int32
	peak     atomic.Int32
	// cookies 为浏览器导出的 Cookie（成功启动的 stub Worker 返回它）
	cookies []aistudio.StateCookie
}

func newReviewTestEnv(t *testing.T, camoufox string, accounts ...string) *reviewTestEnv {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	pool, accountList := testAccountPool(t, accounts...)
	requests := newRequestRegistry(ctx)
	manager := newAccountWorkerManager(pool, accountList, requests, camoufox, "", time.Minute, 2, 4, 2, false)
	t.Cleanup(func() { _ = manager.Close() })
	env := &reviewTestEnv{manager: manager, pool: pool, requests: requests, ctx: ctx}
	env.launch = func(accountID string) (*aistudio.NativeWorker, error) {
		cookies := env.cookies
		worker, _ := aistudio.NewStubWorkerWithHooks(accountID, aistudio.StubWorkerHooks{
			StorageCookies: func(context.Context) ([]byte, error) { return json.Marshal(cookies) },
		})
		return worker, nil
	}
	manager.launch = func(_ context.Context, accountID string, _ camoufoxnative.Options) (*aistudio.NativeWorker, error) {
		env.launches.Add(1)
		running := env.running.Add(1)
		defer env.running.Add(-1)
		for {
			peak := env.peak.Load()
			if running <= peak || env.peak.CompareAndSwap(peak, running) {
				break
			}
		}
		env.launchMu.Lock()
		launch := env.launch
		env.launchMu.Unlock()
		return launch(accountID)
	}
	service := unschedulableTestService(ctx, manager, pool, requests)
	service.authRequired = newAuthRequiredRegistry("", requests)
	service.authRequired.random = func() float64 { return 0.5 }
	env.prober = newProbeTestService(nil)
	service.service = env.prober
	ready := service.noteWorkerBrowserReady
	manager.browserReady.Store(&ready)
	env.service = service
	review := newAuthReview(service)
	review.startDelay, review.interval, review.round0 = time.Nanosecond, time.Nanosecond, time.Hour
	review.warmPending = func() bool { return false }
	service.authReview = review
	env.review = review
	return env
}

// setLaunch 替换 Worker 启动的结果
func (env *reviewTestEnv) setLaunch(launch func(accountID string) (*aistudio.NativeWorker, error)) {
	env.launchMu.Lock()
	env.launch = launch
	env.launchMu.Unlock()
}

// reviewOnce 让复核器从头开一轮（复核时间已到的记录全部入队）并做完，返回后本轮的汇总已写
func (env *reviewTestEnv) reviewOnce(t *testing.T) {
	t.Helper()
	env.review.mu.Lock()
	env.review.startedAt = time.Now().Add(-time.Hour)
	env.review.opened = false
	env.review.lastStart = time.Time{}
	env.review.mu.Unlock()
	env.review.dispatch(env.ctx)
}

// markLogin 让账户像 Worker 启动停在 Google 登录页那样被记为需要重新登录（浏览器证据），并把复核时间改为已到
func (env *reviewTestEnv) markLogin(t *testing.T, accountID string) {
	t.Helper()
	if marked, err := env.manager.markStartupAuthRequired(accountID, env.pool.AuthGeneration(accountID), time.Now(),
		startupPageError(authTestLoginPage, "")); err != nil || !marked {
		t.Fatalf("启动停在登录页应标记：marked=%t err=%v", marked, err)
	}
	env.due(t, accountID)
}

// markAPI 让账户像生成 401 经复核仍失效那样被记下（接口证据：本次运行内需要登录，重启后停放），并把复核时间改为已到
func (env *reviewTestEnv) markAPI(t *testing.T, accountID string) {
	t.Helper()
	if marked, err := env.pool.MarkAuthenticationRequiredIfGeneration(accountID, env.pool.AuthGeneration(accountID), time.Now(),
		authFailureError().Error()); err != nil || !marked {
		t.Fatalf("标需要登录 marked=%t err=%v", marked, err)
	}
	env.manager.confirmAuthRequiredWith(accountID, accountID, apiMark(authFromGeneration, authFailureError()), "复核=仍失效")
	env.due(t, accountID)
}

// park 记一条停放的疑似（接口证据，账户保持就绪，如重启后恢复的接口证据），并把复核时间改为已到
func (env *reviewTestEnv) park(t *testing.T, accountID string) {
	t.Helper()
	env.service.recordAuthMark(accountID, accountID, apiMark(authFromGeneration, authFailureError()), time.Now())
	if status := testStatus(t, env.pool, accountID); status.State != aistudio.AccountReady {
		t.Fatalf("%s 停放后应仍就绪：%+v", accountID, status)
	}
	env.due(t, accountID)
}

func (env *reviewTestEnv) due(t *testing.T, accountID string) {
	t.Helper()
	if !env.service.authRequired.postponeReview(accountID, time.Now().Add(-time.Second)) {
		t.Fatalf("%s 应有需要登录记录", accountID)
	}
}

func (env *reviewTestEnv) entry(t *testing.T, accountID string) authRequiredEntry {
	t.Helper()
	entry, ok := env.service.authRequired.entryOf(accountID)
	if !ok {
		t.Fatalf("%s 应有需要登录记录", accountID)
	}
	return entry
}

func (env *reviewTestEnv) hasLog(fragments ...string) bool {
	return hasLogContaining(env.requests, fragments...)
}

// TestAuthReviewRecoversLogin 需要重新登录（浏览器证据、挂着保持）的记录到了复核时间：浏览器能登录时先把浏览器 Cookie 写回认证文件、
// 立即关闭浏览器（不发布 Worker，复核名额与冷启动名额都归还），接口复核通过，清除记录、撤下保持、恢复就绪；写一行结果与一轮汇总，
// 不另写“已清除需要重新登录记录”。浏览器能登录同样计入同一出口成批判定的成功次数
func TestAuthReviewRecoversLogin(t *testing.T) {
	const accountID = "rv1-login@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", accountID)
	env.cookies = []aistudio.StateCookie{{
		Name: "__Secure-1PSIDTS", Value: "rotated-by-browser", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, SameSite: "None",
	}}
	env.markLogin(t, accountID)
	if env.pool.AuthHold(accountID) == "" {
		t.Fatal("需要重新登录的账户应挂着保持")
	}
	env.reviewOnce(t)
	if env.launches.Load() != 1 {
		t.Fatalf("应启动一次浏览器，实际 %d 次", env.launches.Load())
	}
	if _, recorded := env.service.authRequired.entryOf(accountID); recorded || env.pool.AuthHold(accountID) != "" {
		t.Fatal("浏览器能登录时应清除记录与保持")
	}
	if status := testStatus(t, env.pool, accountID); status.State != aistudio.AccountReady {
		t.Fatalf("应恢复就绪：%+v", status)
	}
	state, _ := env.pool.StorageStateOf(accountID)
	if !slices.ContainsFunc(state.Cookies, func(cookie aistudio.StateCookie) bool {
		return cookie.Name == "__Secure-1PSIDTS" && cookie.Value == "rotated-by-browser"
	}) {
		t.Fatalf("应先把浏览器 Cookie 写回认证文件：%+v", state.Cookies)
	}
	if env.prober.probed(accountID) != 1 {
		t.Fatalf("写回之后应接口复核一次，实际 %d 次", env.prober.probed(accountID))
	}
	if warm := env.manager.WarmAccountIDs(); len(warm) != 0 {
		t.Fatalf("复核的浏览器不应发布为 Worker：%v", warm)
	}
	if env.manager.reviewSlots.Load() != 0 {
		t.Fatal("复核名额应已归还")
	}
	if active, _, _ := env.manager.startupSlots.usage(); active != 0 {
		t.Fatalf("复核不应占冷启动名额：%d", active)
	}
	if !env.hasLog("后台登录复核结果 | 结果=恢复 | 方式=浏览器已登录、接口通过 | 恢复就绪=是 | 原记录=需要重新登录/浏览器登录页 | 耗时=") {
		t.Fatalf("应写复核结果，日志 = %v", serviceLogMessages(env.requests))
	}
	if env.hasLog("已清除需要重新登录记录") {
		t.Fatal("复核恢复不应另写“已清除需要重新登录记录”")
	}
	if !env.hasLog("后台登录复核 | 恢复=1 | 仍停在登录页=0 | 确认身份页=0 | 接口仍401=0 | 组织停用=0 | 出错=0 | 跳过=0 | 无目录=0 | 待复核=0 | 其中不可调度=0 | 下一轮=") {
		t.Fatalf("应写一轮的汇总，日志 = %v", serviceLogMessages(env.requests))
	}
	status := env.service.authRecordsStatus()
	if status == nil || status.Recovered1h != 1 || status.Login != 0 || status.ReviewRunning != 0 {
		t.Fatalf("状态接口：%+v", status)
	}
	env.service.authRequired.mu.RLock()
	_, success := env.service.authRequired.batches[aistudio.EgressID("")].counts(time.Now())
	env.service.authRequired.mu.RUnlock()
	if success != 1 {
		t.Fatalf("浏览器能登录应计入成批判定的成功次数，实际 %d", success)
	}
}

// TestAuthReviewLoginPage 复核时浏览器停在 Google 登录页：停放的疑似（就绪）先标需要登录，再按浏览器证据记为需要重新登录（来源=后台复核，
// 挂上保持），种类变了、复核次数按新种类从头计，24 小时后复核（不按之前的复核次数翻倍）；需要重新登录的账户复核次数加一、按退避再复核
// （24 小时×2）。都不计入同一出口成批判定的登录页次数
func TestAuthReviewLoginPage(t *testing.T) {
	const parkedID, loginID = "rv2-parked@example.com", "rv3-login@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", parkedID, loginID)
	env.park(t, parkedID)
	env.markLogin(t, loginID)
	env.setLaunch(func(string) (*aistudio.NativeWorker, error) {
		return nil, fmt.Errorf("%w url=%s", camoufoxnative.ErrLoginPageRedirect, authTestLoginPage)
	})
	startedAt := time.Now()
	env.reviewOnce(t)
	for accountID, want := range map[string]struct {
		reviews int
		delay   time.Duration
	}{parkedID: {0, 24 * time.Hour}, loginID: {1, 48 * time.Hour}} {
		entry := env.entry(t, accountID)
		if entry.Kind != authKindLogin || entry.Basis != authBasisLoginPage || entry.Source != "后台复核" || entry.Reviews != want.reviews {
			t.Fatalf("%s 应记为需要重新登录（后台复核、复核次数 %d）：%+v", accountID, want.reviews, entry)
		}
		if delay := entry.ReviewAt.Sub(startedAt); delay < want.delay-time.Hour || delay > want.delay+time.Hour+time.Minute {
			t.Fatalf("%s 下次复核应在约 %s 后，实际 %s", accountID, want.delay, delay)
		}
		if strings.Contains(entry.Message, "someone") || entry.Page != "accounts.google.com/v3/signin/identifier" {
			t.Fatalf("%s 记录不应留下查询参数：%+v", accountID, entry)
		}
		if status := testStatus(t, env.pool, accountID); status.State != aistudio.AccountAuthRequired || env.pool.AuthHold(accountID) == "" {
			t.Fatalf("%s 应为需要登录并挂着保持：%+v", accountID, status)
		}
	}
	if !env.hasLog("账号需要登录 | 来源=后台复核 | 证据=浏览器登录页 | 重启后=仍需要登录") {
		t.Fatalf("应写“账号需要登录 | 来源=后台复核”，日志 = %v", serviceLogMessages(env.requests))
	}
	if !env.hasLog("后台登录复核结果 | 结果=仍停在登录页 | 页面=accounts.google.com/v3/signin/identifier | 重启后=仍需要登录 | 下次复核=",
		"原记录=停放的疑似/接口 401") {
		t.Fatalf("应写复核结果，日志 = %v", serviceLogMessages(env.requests))
	}
	env.service.authRequired.mu.RLock()
	login, _ := env.service.authRequired.batches[aistudio.EgressID("")].counts(time.Now())
	env.service.authRequired.mu.RUnlock()
	if login != 1 {
		t.Fatalf("复核来源的登录页不计入成批判定，只有最初启动那一次：%d", login)
	}
	if env.prober.probed(parkedID)+env.prober.probed(loginID) != 0 {
		t.Fatal("浏览器停在登录页时不做接口复核")
	}
}

// TestAuthReviewChallengeAndStillAPI 确认身份页与“浏览器已登录、写回 Cookie 后接口仍 401”：都改为停放的疑似（确认身份页 / 接口 401），
// 原来是需要重新登录的撤下保持（本次运行内仍是需要登录），复核次数加一、按停放的退避（2 小时）排下一次；接口仍 401 的交还接口定期复核
func TestAuthReviewChallengeAndStillAPI(t *testing.T) {
	const challengeID, stillID = "rv4-challenge@example.com", "rv5-still@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", challengeID, stillID)
	env.service.authRecheck = newAuthRecheck(env.service)
	env.markLogin(t, challengeID)
	env.markLogin(t, stillID)
	env.setLaunch(func(accountID string) (*aistudio.NativeWorker, error) {
		if accountID == challengeID {
			return nil, fmt.Errorf("%w url=%s", camoufoxnative.ErrLoginPageRedirect, authTestChallengePage)
		}
		worker, _ := aistudio.NewStubWorker(accountID, 0)
		return worker, nil
	})
	env.prober.set(stillID, authFailureError())
	startedAt := time.Now()
	env.reviewOnce(t)
	for accountID, basis := range map[string]string{challengeID: authBasisChallenge, stillID: authBasisAPI} {
		entry := env.entry(t, accountID)
		if entry.Kind != authKindSuspect || entry.Basis != basis || entry.Source != "后台复核" || entry.Reviews != 1 {
			t.Fatalf("%s 应改为停放（%s）：%+v", accountID, basis, entry)
		}
		if delay := entry.ReviewAt.Sub(startedAt); delay < 2*time.Hour || delay > 2*time.Hour+time.Minute {
			t.Fatalf("%s 下次复核应在 2 小时后，实际 %s", accountID, delay)
		}
		if status := testStatus(t, env.pool, accountID); status.State != aistudio.AccountAuthRequired || env.pool.AuthHold(accountID) != "" {
			t.Fatalf("%s 本次运行内仍需要登录、保持撤下：%+v hold=%q", accountID, status, env.pool.AuthHold(accountID))
		}
		if _, parked := env.manager.parkedOf(accountID); !parked {
			t.Fatalf("%s 应进停放集合", accountID)
		}
	}
	if entry := env.entry(t, challengeID); entry.Evidence != authEvidenceBrowserName || entry.Page != "accounts.google.com/v3/signin/confirmidentifier" {
		t.Fatalf("确认身份页的记录：%+v", entry)
	}
	if entry := env.entry(t, stillID); entry.Evidence != authEvidenceAPIName || entry.Page != "" {
		t.Fatalf("接口仍 401 的记录：%+v", entry)
	}
	env.service.authRecheck.mu.Lock()
	stillBrowser := env.service.authRecheck.records[stillID] != nil && env.service.authRecheck.records[stillID].browserEvidence
	challengeBrowser := env.service.authRecheck.records[challengeID] != nil && env.service.authRecheck.records[challengeID].browserEvidence
	env.service.authRecheck.mu.Unlock()
	if stillBrowser || !challengeBrowser {
		t.Fatalf("接口仍 401 的交还接口定期复核、确认身份页仍按浏览器证据不复核：still=%t challenge=%t", stillBrowser, challengeBrowser)
	}
	// 两个都是停放的疑似，但本次运行内仍是需要登录：状态接口与目录同步的停放数只算状态不是需要登录的
	if status := env.service.authRecordsStatus(); status == nil || status.Parked != 2 || status.ParkedAuthRequired != 2 {
		t.Fatalf("状态接口应分出本次运行内仍是需要登录的停放记录：%+v", status)
	}
	if parked := env.service.parkedTotal(); parked != 0 {
		t.Fatalf("本次运行内仍是需要登录的不算停放，实际 %d", parked)
	}
	for _, fragment := range []string{
		"后台登录复核结果 | 结果=确认身份页 | 页面=accounts.google.com/v3/signin/confirmidentifier | 下次复核=",
		"后台登录复核结果 | 结果=接口仍 401 | 下次复核=",
		"后台登录复核 | 恢复=0 | 仍停在登录页=0 | 确认身份页=1 | 接口仍401=1 |",
	} {
		if !env.hasLog(fragment) {
			t.Fatalf("缺少日志 %q，日志 = %v", fragment, serviceLogMessages(env.requests))
		}
	}
}

// TestAuthReviewPausesOnEgressLimit 账户所在出口判定限流时不启动浏览器：推后 30 分钟、计为跳过，状态里暂停原因为出口限流
func TestAuthReviewPausesOnEgressLimit(t *testing.T) {
	const accountID = "rv6-egress@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", accountID)
	env.markLogin(t, accountID)
	env.review.egressPaused = func(string) bool { return true }
	startedAt := time.Now()
	env.reviewOnce(t)
	if env.launches.Load() != 0 {
		t.Fatalf("出口限流时不应启动浏览器，实际 %d 次", env.launches.Load())
	}
	entry := env.entry(t, accountID)
	if delay := entry.ReviewAt.Sub(startedAt); delay < 30*time.Minute || delay > 31*time.Minute || entry.Reviews != 0 || entry.ReviewFailures != 0 {
		t.Fatalf("应推后 30 分钟、不计复核与出错：%+v（%s）", entry, delay)
	}
	status := env.service.authRecordsStatus()
	if status == nil || status.PauseReason != authReviewPauseEgress || status.Skipped1h != 1 {
		t.Fatalf("状态接口：%+v", status)
	}
	if !env.hasLog("后台登录复核 | 恢复=0 | 仍停在登录页=0 | 确认身份页=0 | 接口仍401=0 | 组织停用=0 | 出错=0 | 跳过=1 |") {
		t.Fatalf("应写一轮的汇总，日志 = %v", serviceLogMessages(env.requests))
	}
}

// TestAuthReviewWaitsForFirstWarm 生成服务进入运行不满 10 分钟、或还有分区的首轮预热没出结果时不开始，状态里暂停原因为等首轮预热；
// 都满足后才开始第一轮
func TestAuthReviewWaitsForFirstWarm(t *testing.T) {
	const accountID = "rv7-warm@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", accountID)
	env.markLogin(t, accountID)
	env.review.startDelay = 0
	env.review.mu.Lock()
	env.review.startedAt = time.Now()
	env.review.mu.Unlock()
	if wait := env.review.dispatch(env.ctx); wait <= 0 || env.launches.Load() != 0 {
		t.Fatalf("不满 10 分钟不应开始：wait=%s 启动=%d", wait, env.launches.Load())
	}
	// 不满 10 分钟：不是在等首轮预热（首轮预热已出结果），状态给第一轮最早开始的时间，没有暂停原因
	env.review.mu.Lock()
	firstRound := env.review.startedAt.Add(authReviewStartDelay)
	env.review.mu.Unlock()
	if status := env.service.authRecordsStatus(); status == nil || status.PauseReason != "" || !status.NextRound.Equal(firstRound) {
		t.Fatalf("不满 10 分钟时的状态接口：%+v（期望下一轮 %s）", status, firstRound)
	}
	pending := true
	env.review.warmPending = func() bool { return pending }
	env.review.mu.Lock()
	env.review.startedAt = time.Now().Add(-time.Hour)
	env.review.mu.Unlock()
	if wait := env.review.dispatch(env.ctx); wait != authReviewWarmPoll || env.launches.Load() != 0 {
		t.Fatalf("首轮预热没出结果时不应开始：wait=%s 启动=%d", wait, env.launches.Load())
	}
	if status := env.service.authRecordsStatus(); status == nil || status.PauseReason != authReviewPauseFirstWarm || !status.NextRound.IsZero() {
		t.Fatalf("满 10 分钟仍在等首轮预热时的状态接口：%+v", status)
	}
	pending = false
	env.review.dispatch(env.ctx)
	if env.launches.Load() != 1 {
		t.Fatalf("首轮预热出了结果、满 10 分钟后应开始，启动 %d 次", env.launches.Load())
	}
}

// TestAuthReviewConcurrencyAndSlot 复核名额：容量为 authReviewConcurrency，已满时复核的启动立即按容量已满返回（复核名额已满）、不排队，
// 也不占冷启动名额；复核循环同时只做一个，两次开始至少间隔 authReviewInterval（测试里改小）。
// 在 synctest 气泡里按假时钟走：复核循环从上次开始（lastStart）起算间隔，浏览器启动在同一假时刻记下开始时间，两次开始正好相隔 100ms，
// 间隔下限由“三分之一、三次合计七成”收紧为正好一个间隔。原先按墙钟计，调度器记下 lastStart 之后、启动记下开始时间之前停顿超过 100ms
// （例如 350ms 的调度或 GC 停顿）时，下一次复核到点立即开始，记下的间隔只剩约 5ms，CI 上会偶发失败
func TestAuthReviewConcurrencyAndSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		accounts := []string{"rv8-a@example.com", "rv8-b@example.com", "rv8-c@example.com"}
		env := newReviewTestEnv(t, "/opt/camoufox/camoufox", accounts...)
		release, ok := env.manager.tryAcquireReviewSlot()
		if !ok {
			t.Fatal("应能取得复核名额")
		}
		if _, again := env.manager.tryAcquireReviewSlot(); again {
			t.Fatalf("复核名额容量应为 %d", authReviewConcurrency)
		}
		ctx := withAuthReviewStartup(withWorkerStartSource(env.ctx, workerStartReview))
		if _, err := env.manager.startReservedWorker(ctx, accounts[0], testRuntimeModel); !errors.Is(err, errAccountWorkerCapacity) ||
			!strings.Contains(err.Error(), "复核名额已满") {
			t.Fatalf("复核名额已满时应立即按容量已满返回，实际 %v", err)
		}
		if active, queued, deferred := env.manager.startupSlots.usage(); active+queued+deferred != 0 || env.launches.Load() != 0 {
			t.Fatalf("不应占冷启动名额或启动浏览器：%d/%d/%d", active, queued, deferred)
		}
		release()
		release()
		if env.manager.reviewSlots.Load() != 0 {
			t.Fatal("重复释放只应释放一次")
		}
		// 复核循环：三个到期的账户逐个复核，浏览器启动每次只有一个，两次开始至少间隔 interval
		const interval = 100 * time.Millisecond
		env.review.interval = interval
		starts := make(chan time.Time, len(accounts))
		env.setLaunch(func(accountID string) (*aistudio.NativeWorker, error) {
			starts <- time.Now()
			time.Sleep(5 * time.Millisecond)
			worker, _ := aistudio.NewStubWorker(accountID, 0)
			return worker, nil
		})
		for _, accountID := range accounts {
			env.park(t, accountID)
		}
		runCtx, cancel := context.WithCancel(env.ctx)
		defer cancel()
		env.review.startDelay = time.Nanosecond
		done := make(chan struct{})
		go func() {
			env.review.run(runCtx)
			close(done)
		}()
		var times []time.Time
		for range accounts {
			select {
			case at := <-starts:
				times = append(times, at)
			case <-time.After(10 * time.Second):
				t.Fatalf("复核没有全部开始，已开始 %d 个", len(times))
			}
		}
		waitFor(t, "停放的记录全部复核完", func() bool { return env.service.authRequired.stats(time.Now(), time.Time{}).parked == 0 })
		cancel()
		<-done
		if env.peak.Load() != authReviewConcurrency {
			t.Fatalf("同时进行的复核应不超过 %d，实际 %d", authReviewConcurrency, env.peak.Load())
		}
		// 气泡里浏览器启动与开始复核（记下 lastStart）在同一假时刻（中间取模型、取名额不花假时间），每次的间隔正好是 interval
		for index := 1; index < len(times); index++ {
			if gap := times[index].Sub(times[index-1]); gap != interval {
				t.Fatalf("两次开始的间隔 %s，应正好为 %s", gap, interval)
			}
		}
		if total := times[len(times)-1].Sub(times[0]); total != time.Duration(len(times)-1)*interval {
			t.Fatalf("%d 次开始共用 %s，应正好为 %d 个间隔 %s", len(times), total, len(times)-1, interval)
		}
		if status := env.service.authRecordsStatus(); status == nil || status.Recovered1h != len(accounts) || !status.NextRound.IsZero() {
			t.Fatalf("状态接口（循环已退出）：%+v", status)
		}
	})
}

// TestAuthReviewFailureBackoff 浏览器启动出错（网络、代理、超时、页面没有就绪等）不说明登录状态：记录不变，连续出错次数加一，
// 按 30 分钟×连续出错次数推后；之后能登录时清零（记录清除）
func TestAuthReviewFailureBackoff(t *testing.T) {
	const accountID = "rv9-fail@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", accountID)
	env.markLogin(t, accountID)
	env.setLaunch(func(string) (*aistudio.NativeWorker, error) {
		return nil, errors.New("页面没有就绪：等待输入框超时")
	})
	for attempt := 1; attempt <= 2; attempt++ {
		startedAt := time.Now()
		env.reviewOnce(t)
		entry := env.entry(t, accountID)
		want := time.Duration(attempt) * authReviewRetry
		if delay := entry.ReviewAt.Sub(startedAt); entry.ReviewFailures != attempt || entry.Reviews != 0 || entry.Kind != authKindLogin ||
			delay < want || delay > want+time.Minute {
			t.Fatalf("第 %d 次出错：%+v（%s）", attempt, entry, delay)
		}
		env.due(t, accountID)
	}
	if !env.hasLog("后台登录复核结果 | 结果=出错 | 连续出错=2 | 下次复核=", "错误=页面没有就绪：等待输入框超时") {
		t.Fatalf("应写出错的结果，日志 = %v", serviceLogMessages(env.requests))
	}
	if status := testStatus(t, env.pool, accountID); status.State != aistudio.AccountAuthRequired {
		t.Fatalf("出错不改状态：%+v", status)
	}
}

// TestAuthReviewPureGoBackend 纯 Go 后端没有浏览器，只用磁盘 Cookie 做接口复核：通过时清除记录、接口证据的需要登录改回就绪；
// 401 时改为接口证据的停放、按退避推后；账户忙时推后，不计复核
func TestAuthReviewPureGoBackend(t *testing.T) {
	const okID, deniedID, busyID = "rv10-ok@example.com", "rv10-denied@example.com", "rv10-busy@example.com"
	env := newReviewTestEnv(t, "", okID, deniedID, busyID)
	for _, accountID := range []string{okID, deniedID, busyID} {
		env.markAPI(t, accountID)
	}
	env.prober.set(deniedID, authFailureError())
	release := holdExclusive(t, env.pool, busyID)
	startedAt := time.Now()
	env.reviewOnce(t)
	release()
	if env.launches.Load() != 0 {
		t.Fatal("纯 Go 后端不启动浏览器")
	}
	if _, recorded := env.service.authRequired.entryOf(okID); recorded || testStatus(t, env.pool, okID).State != aistudio.AccountReady {
		t.Fatal("接口复核通过应清除记录、恢复就绪")
	}
	if entry := env.entry(t, deniedID); entry.Basis != authBasisAPI || entry.Reviews != 1 || entry.ReviewAt.Sub(startedAt) < 2*time.Hour {
		t.Fatalf("接口仍 401：%+v", entry)
	}
	if entry := env.entry(t, busyID); entry.Reviews != 0 || entry.ReviewFailures != 0 || entry.ReviewAt.Sub(startedAt) < 30*time.Minute {
		t.Fatalf("账户忙应推后、不计复核：%+v", entry)
	}
	if !env.hasLog("后台登录复核结果 | 结果=恢复 | 方式=接口通过 | 恢复就绪=是 | 原记录=停放的疑似/接口 401") {
		t.Fatalf("应写复核结果，日志 = %v", serviceLogMessages(env.requests))
	}
}

// TestAuthReviewSkipsIneligible 停用、组织停用的账户不复核：不出队，复核时间不变；已有驻留 Worker 的账户不启动浏览器，按已登录恢复
func TestAuthReviewSkipsIneligible(t *testing.T) {
	const disabledID, warmID = "rv11-disabled@example.com", "rv11-warm@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", disabledID, warmID)
	env.markLogin(t, disabledID)
	if _, _, err := env.pool.SetEnabled(disabledID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := env.manager.promote(env.ctx, warmID, testRuntimeModel); err != nil {
		t.Fatal(err)
	}
	env.park(t, warmID)
	launched := env.launches.Load()
	before := env.entry(t, disabledID).ReviewAt
	env.reviewOnce(t)
	if env.launches.Load() != launched {
		t.Fatal("不应为停用账户或已有 Worker 的账户启动浏览器")
	}
	if entry := env.entry(t, disabledID); !entry.ReviewAt.Equal(before) || entry.Reviews != 0 {
		t.Fatalf("停用账户不复核、复核时间不变：%+v", entry)
	}
	if _, recorded := env.service.authRequired.entryOf(warmID); recorded {
		t.Fatal("已有驻留 Worker 的账户应按已登录恢复")
	}
	if !env.hasLog("后台登录复核结果 | 结果=恢复 | 方式=已有驻留 Worker") {
		t.Fatalf("应写复核结果，日志 = %v", serviceLogMessages(env.requests))
	}
}

// TestAuthReviewOrgDisabled 复核时浏览器停在组织停用页：进入组织停用状态（会话本身有效），清除需要登录记录，账户状态不改
func TestAuthReviewOrgDisabled(t *testing.T) {
	const accountID = "rv12-org@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", accountID)
	withOrgDisabled(t, env.service, t.TempDir())
	env.markLogin(t, accountID)
	env.setLaunch(func(string) (*aistudio.NativeWorker, error) { return nil, serviceNotAllowedStartupError() })
	env.reviewOnce(t)
	if _, recorded := env.service.authRequired.entryOf(accountID); recorded {
		t.Fatal("组织停用时应清除需要登录记录")
	}
	if !env.pool.OrgDisabled(accountID) {
		t.Fatal("应进入组织停用状态")
	}
	if !env.hasLog("后台登录复核结果 | 结果=组织停用 | 原记录=需要重新登录/浏览器登录页") {
		t.Fatalf("应写复核结果，日志 = %v", serviceLogMessages(env.requests))
	}
}

// TestAuthReviewNoCatalog 账户没有可初始化的模型目录（需要登录的账户不进目录同步、补不上目录）：复核用默认初始化模型启动浏览器、照常判定登录：
// 能登录时写回 Cookie、清除记录、恢复就绪；仍停在登录页的按退避再复核。结果行带“目录=无”，每轮汇总另计“无目录”。原先这类记录（依据为
// 登录页、确认身份页、成批）一直推后、永远复核不了
func TestAuthReviewNoCatalog(t *testing.T) {
	const okID, deadID = "rv13-nocat-ok@example.com", "rv13-nocat-dead@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", okID, deadID)
	models := make(chan string, 4)
	launch := env.manager.launch
	env.manager.launch = func(ctx context.Context, accountID string, options camoufoxnative.Options) (*aistudio.NativeWorker, error) {
		models <- options.Model
		return launch(ctx, accountID, options)
	}
	for _, accountID := range []string{okID, deadID} {
		if err := env.pool.SetCatalog(accountID, aistudio.BenefitTierFree, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := env.pool.BootstrapModel(accountID); err == nil {
			t.Fatalf("%s 应没有可初始化的模型", accountID)
		}
		// 管理验证时浏览器停在登录页：需要重新登录（挂着保持，不进目录同步）
		if err := env.pool.MarkAuthRequired(accountID, verifyLoginExpiredReason); err != nil {
			t.Fatal(err)
		}
		env.service.noteAuthRequired(accountID, accountID, browserMark(authFromVerify, authTestLoginPage, "", errors.New(verifyLoginExpiredReason)))
		if entry := env.entry(t, accountID); entry.Kind != authKindLogin || env.pool.AuthHold(accountID) == "" {
			t.Fatalf("%s 应记为需要重新登录并挂上保持：%+v", accountID, entry)
		}
		if catalogEligible(testStatus(t, env.pool, accountID)) {
			t.Fatalf("%s 需要登录时不应进目录同步", accountID)
		}
		env.due(t, accountID)
	}
	env.setLaunch(func(accountID string) (*aistudio.NativeWorker, error) {
		if accountID == deadID {
			return nil, fmt.Errorf("%w url=%s", camoufoxnative.ErrLoginPageRedirect, authTestLoginPage)
		}
		worker, _ := aistudio.NewStubWorker(accountID, 0)
		return worker, nil
	})
	startedAt := time.Now()
	env.reviewOnce(t)
	if env.launches.Load() != 2 {
		t.Fatalf("两个没有目录的账户都应启动浏览器复核，实际 %d 次", env.launches.Load())
	}
	for range 2 {
		if model := <-models; model != aistudio.DefaultBootstrapModel {
			t.Fatalf("没有目录时应用默认初始化模型 %s，实际 %s", aistudio.DefaultBootstrapModel, model)
		}
	}
	if _, recorded := env.service.authRequired.entryOf(okID); recorded || testStatus(t, env.pool, okID).State != aistudio.AccountReady {
		t.Fatal("能登录的应清除记录、恢复就绪")
	}
	entry := env.entry(t, deadID)
	if delay := entry.ReviewAt.Sub(startedAt); entry.Kind != authKindLogin || entry.Reviews != 1 || delay < 47*time.Hour || delay > 49*time.Hour+time.Minute {
		t.Fatalf("仍停在登录页的应按退避再复核：%+v（%s）", entry, delay)
	}
	for _, fragment := range [][]string{
		{"WAA Worker 启动 | 1/7 | 初始化页面 | 页面模型=" + aistudio.DefaultBootstrapModel + " | 来源=登录复核"},
		{"后台登录复核结果 | 结果=恢复 | 方式=浏览器已登录、接口通过 | 恢复就绪=是 | 原记录=需要重新登录/浏览器登录页 | 耗时=", "| 目录=无"},
		{"后台登录复核结果 | 结果=仍停在登录页 | ", "| 目录=无"},
		{"后台登录复核 | 恢复=1 | 仍停在登录页=1 | 确认身份页=0 | 接口仍401=0 | 组织停用=0 | 出错=0 | 跳过=0 | 无目录=2 | 待复核=0 | 其中不可调度=0 | 下一轮="},
	} {
		if !env.hasLog(fragment...) {
			t.Fatalf("缺少日志 %q，日志 = %v", fragment, serviceLogMessages(env.requests))
		}
	}
}

// TestAuthReviewDeferredKeepsPace 推后、没有启动浏览器的复核（账户被其他进程占用、复核名额已满、端口暂停等）不占两次开始的间隔，也不占
// 本轮的名额：排在它后面的到期记录在同一轮里照常复核；本轮复核满 authReviewRoundLimit 个后，剩下的留到下一轮
func TestAuthReviewDeferredKeepsPace(t *testing.T) {
	const busyID, nextID, lastID = "rv14-busy@example.com", "rv14-next@example.com", "rv14-last@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", busyID, nextID, lastID)
	for index, accountID := range []string{busyID, nextID, lastID} {
		env.park(t, accountID)
		env.service.authRequired.postponeReview(accountID, time.Now().Add(time.Duration(index-10)*time.Second))
	}
	// busyID 的 WAA runtime 被“其他进程”占用：复核启动时推后，不启动浏览器
	lease, err := aistudio.AcquireAccountRuntimeLease(busyID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Release() })
	// 每轮只复核 1 个：推后的不占名额，nextID 照常复核；之后本轮已满，lastID 留到下一轮
	env.review.roundLimit = 1
	startedAt := time.Now()
	env.reviewOnce(t)
	if env.launches.Load() != 1 {
		t.Fatalf("推后的不占本轮名额，应启动 1 次浏览器（nextID），实际 %d 次", env.launches.Load())
	}
	if entry := env.entry(t, busyID); entry.Reviews != 0 || entry.ReviewAt.Sub(startedAt) < authReviewRetry {
		t.Fatalf("被占用的账户应推后、不计复核：%+v", entry)
	}
	if _, recorded := env.service.authRequired.entryOf(nextID); recorded {
		t.Fatal("排在推后之后的账户应在同一轮复核（能登录，记录清除）")
	}
	if entry := env.entry(t, lastID); entry.ReviewAt.After(time.Now()) {
		t.Fatalf("本轮复核满 1 个后剩下的应留到下一轮（复核时间不变）：%+v", entry)
	}
	if !env.hasLog("后台登录复核 | 恢复=1 | 仍停在登录页=0 | 确认身份页=0 | 接口仍401=0 | 组织停用=0 | 出错=0 | 跳过=1 |") {
		t.Fatalf("应写一轮的汇总，日志 = %v", serviceLogMessages(env.requests))
	}
	// 两次开始至少间隔 1 小时：推后的不算一次开始，排在它后面的 lastID 照常开始（busyID 排在最前）
	env.service.authRequired.postponeReview(busyID, time.Now().Add(-time.Hour))
	env.review.roundLimit = 0
	env.review.interval = time.Hour
	env.reviewOnce(t)
	if env.launches.Load() != 2 {
		t.Fatalf("推后的不占两次开始的间隔，lastID 应开始复核，实际共启动 %d 次", env.launches.Load())
	}
	if _, recorded := env.service.authRequired.entryOf(lastID); recorded {
		t.Fatal("lastID 应复核为能登录、记录清除")
	}
	env.review.mu.Lock()
	lastStart := env.review.lastStart
	env.review.mu.Unlock()
	if lastStart.Before(startedAt) {
		t.Fatalf("最近一次开始应是 lastID 的复核：%s", lastStart)
	}
}

// TestAuthReviewBatchKeepsParked 同一出口成批停放的账户（出口被风控时成批跳登录页）：成批判定的窗口过去后复核仍停在登录页，而这个出口在那之后
// 没有浏览器成功登录，按出口还没恢复处理，仍记为成批停放（不挂保持、重启后不挡调度），按停放的退避（2 小时）再复核；出口有过浏览器成功之后
// 再复核仍停在登录页，才记为需要重新登录（24 小时后复核）
func TestAuthReviewBatchKeepsParked(t *testing.T) {
	ids := []string{"rv15-b1@example.com", "rv15-b2@example.com", "rv15-b3@example.com", "rv15-b4@example.com", "rv15-b5@example.com"}
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", ids...)
	for _, accountID := range ids {
		if marked, err := env.manager.markStartupAuthRequired(accountID, env.pool.AuthGeneration(accountID), time.Now(),
			startupPageError(authTestLoginPage, "")); err != nil || !marked {
			t.Fatalf("启动停在登录页应标记：marked=%t err=%v", marked, err)
		}
	}
	for _, accountID := range ids {
		if entry := env.entry(t, accountID); entry.Kind != authKindSuspect || entry.Basis != authBasisBatch {
			t.Fatalf("%s 应按同一出口成批停放：%+v", accountID, entry)
		}
		env.due(t, accountID)
	}
	// 成批判定的窗口已过（30 分钟后复核）：清掉窗口里的计数，成立的时刻挪到 2 小时前，只剩记录本身的成批依据
	env.service.authRequired.mu.Lock()
	for _, state := range env.service.authRequired.batches {
		state.buckets, state.active, state.batchAt = [10]authBatchBucket{}, false, time.Now().Add(-2*time.Hour)
	}
	env.service.authRequired.mu.Unlock()
	env.setLaunch(func(string) (*aistudio.NativeWorker, error) {
		return nil, fmt.Errorf("%w url=%s", camoufoxnative.ErrLoginPageRedirect, authTestLoginPage)
	})
	startedAt := time.Now()
	env.reviewOnce(t)
	for _, accountID := range ids {
		entry := env.entry(t, accountID)
		if entry.Kind != authKindSuspect || entry.Basis != authBasisBatch || entry.Reviews != 1 || env.pool.AuthHold(accountID) != "" {
			t.Fatalf("%s 出口还没恢复时应仍按成批停放、不挂保持：%+v 保持=%q", accountID, entry, env.pool.AuthHold(accountID))
		}
		if delay := entry.ReviewAt.Sub(startedAt); delay < authSuspectReviewBase || delay > authSuspectReviewBase+time.Minute {
			t.Fatalf("%s 应按停放的退避再复核，实际 %s 后", accountID, delay)
		}
	}
	if !env.hasLog("后台登录复核结果 | 结果=仍停在登录页 | 页面=accounts.google.com/v3/signin/identifier | 重启后=停放（同一出口成批）") {
		t.Fatalf("应写复核结果，日志 = %v", serviceLogMessages(env.requests))
	}
	// 出口有过浏览器成功（别的账户在这个出口上启动成功）：再复核仍停在登录页的记为需要重新登录
	env.service.noteBrowserLoggedIn("")
	for _, accountID := range ids {
		env.due(t, accountID)
	}
	startedAt = time.Now()
	env.reviewOnce(t)
	for _, accountID := range ids {
		entry := env.entry(t, accountID)
		if entry.Kind != authKindLogin || entry.Basis != authBasisLoginPage || entry.Reviews != 0 || env.pool.AuthHold(accountID) == "" {
			t.Fatalf("%s 出口恢复后仍停在登录页应记为需要重新登录：%+v", accountID, entry)
		}
		if delay := entry.ReviewAt.Sub(startedAt); delay < 21*time.Hour || delay > 27*time.Hour {
			t.Fatalf("%s 刚成为需要重新登录，应 24 小时后复核，实际 %s 后", accountID, delay)
		}
	}
}

// TestAuthReviewRefreshesRestoredReason 重启后按记录恢复的需要重新登录（账户行原因为“重启前已判定 · 来源=启动 · <旧时间>”）：后台复核再次确认
// 登录页后，账户行的原因换成这次的来源与时间，与记录一致
func TestAuthReviewRefreshesRestoredReason(t *testing.T) {
	const accountID = "rv16-restored@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", accountID)
	old := time.Now().Add(-48 * time.Hour)
	entry := env.service.authRequired.record(accountID, authRecordInput{
		evidence: authEvidenceBrowser, pageKind: authPageLogin, source: authFromStartup.String(),
		page: "accounts.google.com/v3/signin/identifier", message: "隔离登录态失效 url=accounts.google.com/v3/signin/identifier",
	}, old).entry
	restored := authHoldReason(entry, true)
	if changed, err := env.pool.SetAuthHold(accountID, restored); err != nil || !changed {
		t.Fatalf("恢复时挂上保持：changed=%t err=%v", changed, err)
	}
	env.due(t, accountID)
	env.setLaunch(func(string) (*aistudio.NativeWorker, error) {
		return nil, fmt.Errorf("%w url=%s", camoufoxnative.ErrLoginPageRedirect, authTestLoginPage)
	})
	env.reviewOnce(t)
	after := env.entry(t, accountID)
	status := testStatus(t, env.pool, accountID)
	if after.Source != "后台复核" || status.Message != authHoldReason(after, false) || strings.Contains(status.Message, "重启前已判定") {
		t.Fatalf("账户行的原因应换成复核的来源与时间：message=%q 记录=%+v", status.Message, after)
	}
}

// TestAuthReviewPrioritizesBlocked 后台复核排队时此刻不可调度（需要登录）的记录排在前面，每 4 个名额里留 1 个给就绪的停放记录（第 2 轮复查：
// 原先只按复核时间排，重启时大批停放记录统一排到启动后 10 分钟，本次运行内被标记、完全不可调度的账户要等它们全部复核完）；
// 每轮汇总与状态接口单列待复核里不可调度的个数
func TestAuthReviewPrioritizesBlocked(t *testing.T) {
	t.Run("排队", func(t *testing.T) {
		registry := newAuthRequiredRegistry("", nil)
		now := time.Now()
		parked := make([]string, 0, 5)
		for index := range 5 {
			accountID := fmt.Sprintf("p%d@example.com", index)
			parked = append(parked, accountID)
			registry.record(accountID, authRecordInput{evidence: authEvidenceAPI, source: authFromGeneration.String()}, now)
			registry.postponeReview(accountID, now.Add(-time.Hour))
		}
		blockedIDs := []string{"b1@example.com", "b2@example.com", "b3@example.com", "b4@example.com", "b5@example.com"}
		for _, accountID := range blockedIDs {
			registry.record(accountID, authRecordInput{evidence: authEvidenceAPI, source: authFromGeneration.String()}, now)
			registry.postponeReview(accountID, now.Add(-time.Minute))
		}
		blocked := func(accountIDs []string) map[string]bool {
			result := make(map[string]bool)
			for _, accountID := range accountIDs {
				if strings.HasPrefix(accountID, "b") {
					result[accountID] = true
				}
			}
			return result
		}
		want := []string{blockedIDs[0], blockedIDs[1], blockedIDs[2], parked[0], blockedIDs[3], blockedIDs[4], parked[1], parked[2]}
		if got := registry.dueForReview(now, 8, nil, blocked); !slices.Equal(got, want) {
			t.Fatalf("排队 %v，期望 %v", got, want)
		}
		// 只有一类时全给它；不传 blocked 时只按复核时间
		if got := registry.dueForReview(now, 3, func(accountID string) bool { return strings.HasPrefix(accountID, "p") }, blocked); !slices.Equal(got, parked[:3]) {
			t.Fatalf("只有停放记录时 %v", got)
		}
		if got := registry.dueForReview(now, 2, nil, nil); !slices.Equal(got, parked[:2]) {
			t.Fatalf("不分类时应按复核时间 %v", got)
		}
	})
	t.Run("复核", func(t *testing.T) {
		const blockedID = "rv20-blocked@example.com"
		parked := []string{"rv20-p1@example.com", "rv20-p2@example.com", "rv20-p3@example.com"}
		env := newReviewTestEnv(t, "/opt/camoufox/camoufox", append([]string{blockedID}, parked...)...)
		for _, accountID := range parked {
			env.park(t, accountID)
			env.service.authRequired.postponeReview(accountID, time.Now().Add(-time.Hour))
		}
		// 本次运行内按接口证据标为需要登录（不可调度），复核时间晚于停放记录
		env.markAPI(t, blockedID)
		env.review.roundLimit = 1
		env.reviewOnce(t)
		if _, recorded := env.service.authRequired.entryOf(blockedID); recorded {
			t.Fatal("每轮只复核 1 个时应先复核不可调度的记录")
		}
		for _, accountID := range parked {
			if entry := env.entry(t, accountID); entry.ReviewAt.After(time.Now()) {
				t.Fatalf("%s 本轮不应复核：%+v", accountID, entry)
			}
		}
		if !env.hasLog("后台登录复核 | 恢复=1 | ", "| 待复核=3 | 其中不可调度=0 | 下一轮=") {
			t.Fatalf("每轮汇总应单列待复核里不可调度的个数，日志 = %v", serviceLogMessages(env.requests))
		}
		// 状态接口：待复核里不可调度的个数
		env.markAPI(t, blockedID)
		status := env.service.authRecordsStatus()
		if status == nil || status.ReviewDue != 4 || status.ReviewDueBlocked != 1 {
			t.Fatalf("状态接口应单列待复核里不可调度的个数：%+v", status)
		}
	})
}

// TestAuthReviewReconfirmNotCountedAsNew 后台复核仍停在登录页：本来就需要登录（挂着保持）的账户只是再次确认，不计入状态接口的最近 10 分钟
// 新增需要登录（第 2 轮复查：原先侧栏“10分钟新增需要登录”因此虚高）；就绪（停放）的账户由此变为需要登录，照常计入。两者的“账号需要登录”
// 日志都照写
func TestAuthReviewReconfirmNotCountedAsNew(t *testing.T) {
	const restoredID, parkedID = "rv21-restored@example.com", "rv21-parked@example.com"
	env := newReviewTestEnv(t, "/opt/camoufox/camoufox", restoredID, parkedID)
	entry := env.service.authRequired.record(restoredID, authRecordInput{
		evidence: authEvidenceBrowser, pageKind: authPageLogin, source: authFromStartup.String(),
		page: "accounts.google.com/v3/signin/identifier", egress: "e1",
	}, time.Now().Add(-48*time.Hour)).entry
	if _, err := env.pool.SetAuthHold(restoredID, authHoldReason(entry, true)); err != nil {
		t.Fatal(err)
	}
	env.due(t, restoredID)
	env.park(t, parkedID)
	env.setLaunch(func(string) (*aistudio.NativeWorker, error) {
		return nil, fmt.Errorf("%w url=%s", camoufoxnative.ErrLoginPageRedirect, authTestLoginPage)
	})
	env.reviewOnce(t)
	if got := env.service.authMarks.count(time.Now(), authRecentWindow); got != 1 {
		t.Fatalf("最近 10 分钟新增需要登录应只算停放变为需要登录的 1 个，实际 %d", got)
	}
	for _, accountID := range []string{restoredID, parkedID} {
		if !hasLogContaining(env.requests, "账号需要登录 | 来源=后台复核") || env.entry(t, accountID).Kind != authKindLogin {
			t.Fatalf("%s 应记为需要重新登录并写日志，日志 = %v", accountID, serviceLogMessages(env.requests))
		}
	}
	lines := 0
	for _, message := range serviceLogMessages(env.requests) {
		if strings.HasPrefix(message, "账号需要登录 | 来源=后台复核") {
			lines++
		}
	}
	if lines != 2 {
		t.Fatalf("两个账户都应写“账号需要登录 | 来源=后台复核”，实际 %d 条", lines)
	}
}
