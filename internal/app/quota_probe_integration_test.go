package app

import (
	"context"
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
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 额度试探（QUOTA_PROBE_LIMIT，规格第 4、5 节）的请求路径集成测试：真实的 acquireLease 与 generateForModel、Worker 管理器（假的浏览器启动，
// 每次冷启动耗时 launchDelay）、账户池与假上游（switchUpstream）。全部在 testing/synctest 气泡里按假时钟走，没有墙钟等待

// quotaProbeTestKey 为经 runModelRequest（context 不带号池）的请求的键：请求号池为 PoolScopeAll
var quotaProbeTestKey = gateKey{partition: aistudio.PoolScopeAll, model: testRuntimeModel}

// quotaProbeEnv 为集成测试的环境：warm 中的账号已有驻留 Worker，其余没有；launches、peak 为冷启动次数与同时冷启动的最多个数
type quotaProbeEnv struct {
	service  *trackedService
	pool     *aistudio.AccountPool
	upstream *switchUpstream
	guard    *quotaProbeGuard
	launches atomic.Int32
	inflight atomic.Int32
	peak     atomic.Int32
	// launched 为冷启动过的账号（按启动顺序）
	mu       sync.Mutex
	launched []string
}

// newQuotaProbeEnv 建立环境：每次冷启动耗时 launchDelay，QUOTA_PROBE_LIMIT 为 limit；上游每次调用耗时 switchLatency，默认都成功
func newQuotaProbeEnv(t *testing.T, launchDelay time.Duration, limit int, warm []string, standby []string) *quotaProbeEnv {
	t.Helper()
	all := append(append([]string(nil), warm...), standby...)
	service := coldStartTestService(t, launchDelay, nil, all...)
	upstream := newSwitchUpstream().withLatency(switchLatency)
	service.service = upstream
	for _, accountID := range warm {
		worker, _ := aistudio.NewStubWorker(accountID, 0)
		service.workers.accounts[accountID].worker = worker
		service.workers.accounts[accountID].warm.Store(true)
	}
	env := &quotaProbeEnv{service: service, pool: service.pool, upstream: upstream}
	launch := service.workers.launch
	service.workers.launch = func(ctx context.Context, accountID string, options camoufoxnative.Options) (*aistudio.NativeWorker, error) {
		env.launches.Add(1)
		env.mu.Lock()
		env.launched = append(env.launched, accountID)
		env.mu.Unlock()
		current := env.inflight.Add(1)
		for {
			peak := env.peak.Load()
			if current <= peak || env.peak.CompareAndSwap(peak, current) {
				break
			}
		}
		defer env.inflight.Add(-1)
		return launch(ctx, accountID, options)
	}
	service.setQuotaProbeLimit(limit)
	env.guard = service.quotaProbeGuard()
	// 经 Generate（startGenerate）与公开 API 的请求要求服务在运行中
	service.state.Store(serviceRunning)
	service.dataContext = service.lifecycle
	// 冷却淘汰后的替补（后台、不受额度试探限制）不启动：只看请求路径上的冷启动，冷启动次数与由谁服务按假时钟确定
	noReplacement := func() bool { return false }
	service.workers.serviceActive.Store(&noReplacement)
	return env
}

// launchedAccounts 返回冷启动过的账号
func (env *quotaProbeEnv) launchedAccounts() []string {
	env.mu.Lock()
	defer env.mu.Unlock()
	return slices.Clone(env.launched)
}

// setEnabled 启用或停用账号（停用的账号不是候选）
func (env *quotaProbeEnv) setEnabled(t *testing.T, enabled bool, accountIDs ...string) {
	t.Helper()
	for _, accountID := range accountIDs {
		if _, _, err := env.pool.SetEnabled(accountID, enabled); err != nil {
			t.Fatal(err)
		}
	}
}

// status 返回键的快照（不在学习期或刹车中时 ok 为假）
func (env *quotaProbeEnv) status(key gateKey) (quotaProbeKeyStatus, bool) {
	for _, status := range env.guard.snapshot() {
		if status.key == key {
			return status, true
		}
	}
	return quotaProbeKeyStatus{}, false
}

// mustStatus 返回键的快照，状态不是 state 时报错
func (env *quotaProbeEnv) mustStatus(t *testing.T, key gateKey, state string) quotaProbeKeyStatus {
	t.Helper()
	status, ok := env.status(key)
	if !ok || status.state != state {
		t.Fatalf("键 %+v 的快照 = %+v（存在=%v），期望 %s", key, status, ok, state)
	}
	return status
}

// stage 让键进入学习期：备用账号先停用，一个请求在热账号上遇到每日额度用完、没有其他账号可换就结束，之后再启用备用账号
func (env *quotaProbeEnv) stage(t *testing.T, warm string, standby []string) {
	t.Helper()
	env.upstream.failAll(dailyQuotaFailure, warm)
	env.setEnabled(t, false, standby...)
	if _, err, _ := runModelRequest(t, env.service, "req-stage", "", testRuntimeModel); err == nil {
		t.Fatal("学习期之前的请求应以额度失败结束")
	}
	env.setEnabled(t, true, standby...)
	if launches := env.launches.Load(); launches != 0 {
		t.Fatalf("学习期之前的请求冷启动了 %d 次", launches)
	}
	env.mustStatus(t, quotaProbeTestKey, "learning")
}

// quotaProbeIDs 返回 count 个备用账号
func quotaProbeIDs(prefix string, count int) []string {
	ids := make([]string, count)
	for index := range ids {
		ids[index] = fmt.Sprintf("%s-%02d@example.com", prefix, index)
	}
	return ids
}

// quotaProbeResult 为一个请求的结果
type quotaProbeResult struct {
	id      string
	text    string
	err     error
	elapsed time.Duration
}

// runConcurrent 在同一假时刻依次发出 count 个请求（ID 为 prefix-序号），等全部结束。每发出一个先 synctest.Wait()，等它在冷启动、
// 排队或上游调用里阻塞住再发下一个：同一时刻的选号按发出顺序进行，前一个请求冷启动的账号已在启动中，下一个自然选下一个账号。
// 不这样时 count 个请求的选号交给调度器排先后，一个请求可能在同一个备用账号上输给另一个、1s 复查后才冷启动或改为等忙碌的 Worker，
// 冷启动的时刻、次数与连续失败随之变化（-race 与并行测试的负载下偶发）。只能在 synctest 气泡里调用
func runConcurrent(t *testing.T, service *trackedService, prefix string, count int) []quotaProbeResult {
	t.Helper()
	results := make([]quotaProbeResult, count)
	var group sync.WaitGroup
	for index := range results {
		group.Go(func() {
			id := fmt.Sprintf("%s-%d", prefix, index)
			text, err, elapsed := runModelRequest(t, service, id, "", testRuntimeModel)
			results[index] = quotaProbeResult{id: id, text: text, err: err, elapsed: elapsed}
		})
		synctest.Wait()
	}
	group.Wait()
	return results
}

// requestProgress 返回请求的进度记录（按写入顺序）
func requestProgress(service *trackedService, requestID string) []string {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	var messages []string
	for _, entry := range service.requests.logs {
		if entry.Event == "request.progress" && entry.Request != nil && entry.Request.ID == requestID {
			messages = append(messages, entry.Message)
		}
	}
	return messages
}

// expectProbePause 断言 err 为额度试探暂停中的额度不足（429），返回它
func expectProbePause(t *testing.T, err error) *aistudio.PrimaryQuotaError {
	t.Helper()
	var quota *aistudio.PrimaryQuotaError
	if !errors.As(err, &quota) || quota.Kind != aistudio.QuotaFailProbePause || quota.Reason != aistudio.QuotaReasonProbePaused {
		t.Fatalf("err=%v，期望额度试探暂停中", err)
	}
	if quota.HTTPStatus() != 429 || quota.ErrorCode() != "rate_limit_exceeded" {
		t.Fatalf("公开状态 = %d %s", quota.HTTPStatus(), quota.ErrorCode())
	}
	if message := quota.Error(); !strings.HasPrefix(message, "额度不足：") || !strings.Contains(message, "额度试探暂停中") ||
		strings.Contains(message, "换号重试已达上限") || strings.Contains(message, "主用模型") {
		t.Fatalf("错误文案 = %q", message)
	}
	return quota
}

// expectProbeWaitBusy 断言 err 为等额度试探结果的号池繁忙（429 local_queue），返回它
func expectProbeWaitBusy(t *testing.T, err error) *aistudio.CapacityBusyError {
	t.Helper()
	var busy *aistudio.CapacityBusyError
	if !errors.As(err, &busy) || busy.Reason != waitReasonQuotaProbe {
		t.Fatalf("err=%v，期望等额度试探结果的号池繁忙", err)
	}
	return busy
}

// noProbeText 断言请求进度里没有任何额度试探的文字
func noProbeText(t *testing.T, service *trackedService) {
	t.Helper()
	if count := progressCount(service, "额度试探"); count != 0 {
		t.Fatalf("请求进度里有 %d 行额度试探的文字，期望没有", count)
	}
	if count := progressCount(service, waitReasonQuotaProbe); count != 0 {
		t.Fatalf("请求进度里有 %d 行等额度试探结果，期望没有", count)
	}
}

// TestQuotaProbeIntegrationStagedPause I1：键已在学习期（热账号每日额度用完）；4 个请求同时到来，6 个备用账号也都每日额度用完、
// OTHER_QUEUE_WAIT=30s：同时最多 1 个冷启动；冷启动的账号连续 3 次每日额度用完后暂停 2 分钟，全部请求以额度试探暂停中结束
// （Until 正好是暂停到期），一共只冷启动 3 次；时间线写明试探、失败与暂停
func TestQuotaProbeIntegrationStagedPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 6)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		env.service.setOtherQueueWait(30 * time.Second)
		env.stage(t, warm, standby)
		env.upstream.failAll(dailyQuotaFailure, standby...)
		startedAt := time.Now()
		results := runConcurrent(t, env.service, "req-burst", 4)
		status := env.mustStatus(t, quotaProbeTestKey, "paused")
		if status.level != 0 || status.streak != 3 || status.inflight != 0 {
			t.Fatalf("暂停的快照 = %+v，期望第 0 级、连续失败 3、没有在途", status)
		}
		for _, result := range results {
			quota := expectProbePause(t, result.err)
			if !quota.Until.Equal(status.until) {
				t.Fatalf("%s 的 Until = %s，期望暂停到期 %s", result.id, quota.Until, status.until)
			}
		}
		if launches, peak := env.launches.Load(), env.peak.Load(); launches != 3 || peak != 1 {
			t.Fatalf("冷启动 %d 次、同时最多 %d 个，期望 3 次、最多 1 个", launches, peak)
		}
		// 3 次冷启动依次进行（每次冷启动 2s、上游调用 switchLatency），第 3 次失败时暂停 2 分钟
		if trippedAt := startedAt.Add(3 * (2*time.Second + switchLatency)); !status.until.Equal(trippedAt.Add(2 * time.Minute)) {
			t.Fatalf("暂停到期 = %s，期望第 3 次失败（%s）后 2 分钟", status.until, trippedAt)
		}
		expectProgress(t, env.service,
			"额度试探：冷启动账号作为试探 | 模型="+testRuntimeModel+" | 号池=默认 | 在途=1/1 | 连续失败=0",
			"额度试探失败（每日额度用完）| 连续失败=1 | 模型="+testRuntimeModel+" | 号池=默认",
			"额度试探失败（每日额度用完）| 连续失败=3 | 模型="+testRuntimeModel+" | 号池=默认 | 暂停=2m0s | 恢复="+overloadClockText(status.until),
			"额度试探暂停中，不为该模型冷启动，立即返回 429 | 模型="+testRuntimeModel+" | 号池=默认 | 恢复="+overloadClockText(status.until)+" | 级别=0",
		)
		if count := env.service.requests.count(); count != 0 {
			t.Fatalf("请求结束后仍有 %d 个活动请求", count)
		}
	})
}

// tripKey 让键直接进入暂停（三次冷启动账号的每日额度失败，不经请求），返回暂停到期
func (env *quotaProbeEnv) tripKey(t *testing.T, key gateKey) time.Time {
	t.Helper()
	var failure quotaProbeFailure
	for range 3 {
		failure = env.guard.coldFailure(nil, key)
	}
	if !failure.paused {
		t.Fatalf("三次冷启动的每日额度失败应进入暂停：%+v", failure)
	}
	return failure.until
}

// runTracedRequest 与 runModelRequest 相同，请求带排查记录（/trace/）
func runTracedRequest(t *testing.T, service *trackedService, requestID string) (string, error, time.Duration) {
	t.Helper()
	request := aistudio.GenerateRequest{
		ID: requestID, Model: testRuntimeModel,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	}
	requestCtx, requestCancel := context.WithTimeout(aistudio.ContextWithTrace(service.lifecycle, aistudio.NewTrace()), 20*time.Second)
	defer requestCancel()
	events := make(chan aistudio.Event, 8)
	startedAt := time.Now()
	go service.generateWithRetry(service.lifecycle, requestCtx, requestCancel, startedAt, request, "", events, newGenerationDiagnostics(request, "未发送"))
	var text string
	var err error
	for event := range events {
		switch event.Kind {
		case aistudio.EventText:
			text += event.Text
		case aistudio.EventError:
			err = event.Err
		}
	}
	return text, err, time.Since(startedAt)
}

// TestQuotaProbeIntegrationUnstagedBurst I1b：学习期之前 4 个请求同时现场冷启动 4 个备用账号，冷启动的账号都每日额度用完：连续失败计入
// 全部 4 次（学习期之前开始的现场冷启动同样计入），第 3 次即进入暂停（第 0 级），一共冷启动 4 次
func TestQuotaProbeIntegrationUnstagedBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		standby := quotaProbeIDs("probe-burst", 4)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, nil, standby)
		env.upstream.failAll(dailyQuotaFailure, standby...)
		startedAt := time.Now()
		results := runConcurrent(t, env.service, "req-unstaged", 4)
		status := env.mustStatus(t, quotaProbeTestKey, "paused")
		if status.streak != 4 || status.level != 0 {
			t.Fatalf("暂停的快照 = %+v，期望连续失败 4、第 0 级", status)
		}
		if want := startedAt.Add(2*time.Second + switchLatency + 2*time.Minute); !status.until.Equal(want) {
			t.Fatalf("暂停到期 = %s，期望 4 个冷启动同时失败后 2 分钟（%s）", status.until, want)
		}
		for _, result := range results {
			expectQuotaError(t, result.err)
		}
		if launches, peak := env.launches.Load(), env.peak.Load(); launches != 4 || peak != 4 {
			t.Fatalf("冷启动 %d 次、同时最多 %d 个，期望 4 个同时冷启动", launches, peak)
		}
		if got := len(env.upstream.called()); got != 4 {
			t.Fatalf("上游调用 %d 次，期望 4 次", got)
		}
	})
}

// TestQuotaProbeIntegrationWarmUnaffected I2：学习期内有空闲热 Worker（有额度）的请求照常由它服务：不等待、不冷启动，没有额度试探的文字
func TestQuotaProbeIntegrationWarmUnaffected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm, healthy = "probe-warm@example.com", "probe-healthy@example.com"
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm, healthy}, standby)
		env.service.setOtherQueueWait(30 * time.Second)
		env.stage(t, warm, append([]string{healthy}, standby...))
		env.guard.decide(quotaProbeTestKey, true) // 名额被占着：需要冷启动的请求只能等
		text, err, elapsed := runModelRequest(t, env.service, "req-warm", "", testRuntimeModel)
		if err != nil || text != "hello" {
			t.Fatalf("空闲热 Worker 应照常服务：text=%q err=%v", text, err)
		}
		if elapsed != switchLatency || env.launches.Load() != 0 {
			t.Fatalf("用时 %s、冷启动 %d 次，期望不等待（%s）、不冷启动", elapsed, env.launches.Load(), switchLatency)
		}
		if accounts := env.upstream.accounts(); accounts[len(accounts)-1] != healthy {
			t.Fatalf("上游调用 = %v，期望由空闲热 Worker 服务", accounts)
		}
		for _, message := range requestProgress(env.service, "req-warm") {
			if strings.Contains(message, "额度试探") || strings.Contains(message, waitReasonQuotaProbe) {
				t.Fatalf("有空闲热 Worker 的请求不应有额度试探的文字：%q", message)
			}
		}
		if _, ok := env.status(quotaProbeTestKey); ok {
			t.Fatal("任何成功应退出学习期")
		}
	})
}

// heldUpstream 包一层 switchUpstream：成功的调用先交出首个事件，再等 hold(账号, 序号) 才交出其余事件（租约一直占着）；序号为全部调用的序号（从 1 起）
type heldUpstream struct {
	*switchUpstream
	hold  func(accountID string, index int) time.Duration
	calls atomic.Int32
}

func (upstream *heldUpstream) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	index := int(upstream.calls.Add(1))
	events, err := upstream.switchUpstream.Generate(ctx, request)
	if err != nil {
		return nil, err
	}
	hold := upstream.hold(request.AccountID, index)
	if hold <= 0 {
		return events, nil
	}
	out := make(chan aistudio.Event)
	go func() {
		defer close(out)
		first := true
		for event := range events {
			select {
			case out <- event:
			case <-ctx.Done():
				return
			}
			if first {
				first = false
				timer := time.NewTimer(hold)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return
				}
			}
		}
	}()
	return out, nil
}

// TestQuotaProbeIntegrationSuccessReleases I3、I24：试探账号有额度：试探成功（首个事件）立即退出学习期、唤醒等结果的请求，没有 429。
// 试探请求的回复要再过 10s 才结束（租约一直占着）：试探账号的 Worker 就绪后是忙碌的热 Worker，等待者照原有规则为备用账号发起后台扩容、
// 等它就绪（试探成功之前这次扩容被拒绝：名额被试探占着）。两个等待者都在试探收到首个事件的时刻（假时钟 2.001s）醒来（键不再受限，
// 登记的等待者全部唤醒，不只是队首）、各自发起扩容，4.001s 就绪后完成（两次扩容挑到同一个账号时第二个等第一个的 Worker 用完，4.003s）；
// 没有唤醒时要到 3s 的兜底复查才扩容、5.002s 才完成
func TestQuotaProbeIntegrationSuccessReleases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 4)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		const hold = 10 * time.Second
		held := &heldUpstream{switchUpstream: env.upstream, hold: func(_ string, index int) time.Duration {
			if index == 2 { // 第 1 次为学习期之前在热账号上的每日额度失败，第 2 次为试探
				return hold
			}
			return 0
		}}
		env.service.service = held
		env.service.setOtherQueueWait(30 * time.Second)
		env.stage(t, warm, standby)
		results := runConcurrent(t, env.service, "req-success", 3)
		elapsed := make([]time.Duration, 0, len(results))
		for _, result := range results {
			if result.err != nil || result.text != "hello" {
				t.Fatalf("%s：text=%q err=%v，期望试探成功后照常完成", result.id, result.text, result.err)
			}
			elapsed = append(elapsed, result.elapsed)
		}
		slices.Sort(elapsed)
		// 试探：冷启动 2s + 上游 switchLatency 后收到首个事件；等待者在这一刻发起扩容（2s）再调用上游，挑到同一个账号的等它用完同一个 Worker
		probe := 2*time.Second + switchLatency
		if elapsed[0] != 2*probe || (elapsed[1] != 2*probe && elapsed[1] != 2*probe+switchLatency) || elapsed[2] != probe+hold {
			t.Fatalf("用时 = %v（假时钟），期望 [%s %s 或 %s %s]：等待者在试探成功的同一时刻离开", elapsed, 2*probe, 2*probe,
				2*probe+switchLatency, probe+hold)
		}
		// 试探 1 次，之后至少有第一个等待者的扩容（第二个等待者复查时可能再扩容一个：原有规则，每次选号各扩容一个）
		if launches := env.launches.Load(); launches < 2 {
			t.Fatalf("冷启动 %d 次，期望试探之后至少一次扩容", launches)
		}
		expectProgress(t, env.service, "额度试探进行中，不为该模型后台扩容，等已有 Worker 空出 | 模型="+testRuntimeModel+" | 号池=默认")
		if _, ok := env.status(quotaProbeTestKey); ok {
			t.Fatal("试探成功应退出学习期")
		}
		expectProgress(t, env.service, "额度试探成功，退出学习期 | 模型="+testRuntimeModel+" | 号池=默认")
		if got := progressCount(env.service, "额度试探：冷启动账号作为试探"); got != 1 {
			t.Fatalf("试探行 %d 行，期望 1 行（成功后的冷启动不再是试探）", got)
		}
	})
}

// TestQuotaProbeIntegrationQueueLimit I4：OTHER_QUEUE_WAIT=1s、试探账号冷启动 3s：等结果的请求正好在 1s 时以等额度试探结果的号池繁忙
// 结束（没有改用规则），建议 1s 后重试；进度写明排队超过上限与原因
func TestQuotaProbeIntegrationQueueLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 3*time.Second, 1, []string{warm}, standby)
		env.service.setOtherQueueWait(time.Second)
		env.stage(t, warm, standby)
		results := runConcurrent(t, env.service, "req-queue", 2)
		var waiter, probe quotaProbeResult
		for _, result := range results {
			if result.err != nil {
				waiter = result
			} else {
				probe = result
			}
		}
		if probe.text != "hello" || probe.elapsed != 3*time.Second+switchLatency {
			t.Fatalf("试探请求 = %+v，期望冷启动后完成", probe)
		}
		busy := expectProbeWaitBusy(t, waiter.err)
		if waiter.elapsed != time.Second || busy.Limit != time.Second || busy.Waited != time.Second {
			t.Fatalf("等待者用时 %s、号池繁忙 %+v，期望正好 1s 时超过排队上限", waiter.elapsed, busy)
		}
		if retry := busy.Until.Sub(time.Now().Add(-(3*time.Second + switchLatency - time.Second))); retry != time.Second {
			t.Fatalf("建议重试 %s，期望排队上限 1s", retry)
		}
		expectProgress(t, env.service, "其他模型排队超过 1s，立即返回 429 | 原因="+waitReasonQuotaProbe)
		if got := env.launches.Load(); got != 1 {
			t.Fatalf("冷启动 %d 次，期望只有试探 1 次", got)
		}
	})
}

// TestQuotaProbeIntegrationNoQueueLimit I5：OTHER_QUEUE_WAIT=0（其他模型不限排队）时试探进行中、需要冷启动的请求立即以号池繁忙结束：
// 上限 0、建议 5s 后重试、用时 0，进度写明上限已关闭
func TestQuotaProbeIntegrationNoQueueLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		env.stage(t, warm, standby)
		env.guard.decide(quotaProbeTestKey, true) // 名额被占着
		startedAt := time.Now()
		_, err, elapsed := runModelRequest(t, env.service, "req-no-limit", "", testRuntimeModel)
		busy := expectProbeWaitBusy(t, err)
		if elapsed != 0 || busy.Limit != 0 || !busy.Until.Equal(startedAt.Add(5*time.Second)) {
			t.Fatalf("用时 %s、号池繁忙 %+v，期望立即返回、上限 0、5s 后重试", elapsed, busy)
		}
		expectProgress(t, env.service,
			"其他模型排队上限已关闭（OTHER_QUEUE_WAIT=0），额度试探进行中不排队，立即返回 429 | 原因="+waitReasonQuotaProbe+" | 总耗时=0s")
		if env.launches.Load() != 0 {
			t.Fatal("不应冷启动")
		}
	})
}

// TestQuotaProbeIntegrationPrimaryNoQueue I6：主用模型 PRIMARY_QUEUE_WAIT=0：试探进行中、需要冷启动的请求立即以号池繁忙结束
func TestQuotaProbeIntegrationPrimaryNoQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		env.service.setPrimaryModels([]string{testRuntimeModel}, 0)
		env.stage(t, warm, standby)
		env.guard.decide(quotaProbeTestKey, true)
		_, err, elapsed := runModelRequest(t, env.service, "req-primary", "", testRuntimeModel)
		busy := expectProbeWaitBusy(t, err)
		if elapsed != 0 || busy.Limit != 0 {
			t.Fatalf("用时 %s、号池繁忙 %+v，期望立即返回", elapsed, busy)
		}
		expectProgress(t, env.service, "主用模型不排队，立即返回 429 | 原因="+waitReasonQuotaProbe)
	})
}

// TestQuotaProbeIntegrationBackgroundMark I12（第一部分）：学习期内热 Worker 都在忙、名额空着：选号为备用账号发起一次后台扩容并占名额，
// 扩容出来的账号第一次被这个键用上时就是试探，每日额度用完计入连续失败（+1）；之后照原有规则再扩容一个、成功后退出学习期
func TestQuotaProbeIntegrationBackgroundMark(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm, busy = "probe-warm@example.com", "probe-busy@example.com"
		standby := quotaProbeIDs("probe-standby", 3)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm, busy}, standby)
		env.service.setOtherQueueWait(30 * time.Second)
		env.stage(t, warm, append([]string{busy}, standby...))
		release := holdLease(t, env.pool, busy)
		defer release()
		env.upstream.failAll(dailyQuotaFailure, standby[0])
		text, err, _ := runModelRequest(t, env.service, "req-mark", "", testRuntimeModel)
		if err != nil || text != "hello" {
			t.Fatalf("text=%q err=%v，期望扩容出来的第二个账号完成", text, err)
		}
		// 先扩容第一个备用账号（占名额）；它每日额度用完后，这次请求再发起一次扩容（再占名额），扩容出来的 Worker 完成请求
		launched := env.launchedAccounts()
		if len(launched) != 2 || launched[0] != standby[0] {
			t.Fatalf("冷启动 = %v，期望先扩容 %s、再扩容一个", launched, standby[0])
		}
		if got := progressCount(env.service, "额度试探：后台扩容的账号第一次使用"); got != 2 {
			t.Fatalf("扩容账号的试探行 %d 行，期望 2 行（两次扩容各一行）", got)
		}
		expectProgress(t, env.service,
			"额度试探：后台扩容账号作为试探 | 账号="+standby[0]+" | 模型="+testRuntimeModel+" | 号池=默认 | 在途=1/1",
			"额度试探：后台扩容的账号第一次使用，作为试探 | 模型="+testRuntimeModel+" | 号池=默认",
			"额度试探失败（每日额度用完）| 连续失败=1 | 模型="+testRuntimeModel+" | 号池=默认",
		)
		if accounts := env.upstream.accounts(); accounts[len(accounts)-1] == standby[0] {
			t.Fatalf("上游调用 = %v，期望最后由另一个账号完成", accounts)
		}
		if _, ok := env.status(quotaProbeTestKey); ok {
			t.Fatal("成功后应退出学习期")
		}
	})
}

// TestQuotaProbeIntegrationBusyNoExpansion I12（第二部分）：学习期内热 Worker 都在忙、名额被占着：不为该模型后台扩容（每次选号只写一行），
// 请求照常按账号全部忙碌排队，5s 后热 Worker 空出时由它服务，没有 429、没有冷启动
func TestQuotaProbeIntegrationBusyNoExpansion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm, busy = "probe-warm@example.com", "probe-busy@example.com"
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm, busy}, standby)
		env.service.setOtherQueueWait(30 * time.Second)
		env.stage(t, warm, append([]string{busy}, standby...))
		release := holdLease(t, env.pool, busy)
		timer := time.AfterFunc(5*time.Second, release)
		defer timer.Stop()
		env.guard.decide(quotaProbeTestKey, true) // 名额被占着
		text, err, elapsed := runModelRequest(t, env.service, "req-busy", "", testRuntimeModel)
		if err != nil || text != "hello" || elapsed != 5*time.Second+switchLatency {
			t.Fatalf("text=%q err=%v 用时 %s，期望热 Worker 5s 后空出时完成", text, err, elapsed)
		}
		if got := env.launches.Load(); got != 0 {
			t.Fatalf("冷启动 %d 次，期望不扩容", got)
		}
		if got := progressCount(env.service, "额度试探进行中，不为该模型后台扩容，等已有 Worker 空出 | 模型="+testRuntimeModel+" | 号池=默认"); got != 1 {
			t.Fatalf("不扩容的说明 %d 行，期望每次选号 1 行", got)
		}
		expectProgress(t, env.service, "排队等待 | 原因=账号全部忙碌")
	})
}

// TestQuotaProbeIntegrationWarmOnly I13：只用已启动 Worker 的选号（限流类 429 之后）没有热候选：学习期内名额空着时为备用账号发起一次后台扩容
// （占名额）后按没有已启动的 Worker 返回（5s）；名额被占着时不扩容；暂停中按暂停返回 429，Retry-After 为暂停到期与最早恢复中较早者
func TestQuotaProbeIntegrationWarmOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		rated := quotaProbeIDs("probe-rated", 3)
		standby := quotaProbeIDs("probe-standby", 3)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, append([]string{warm}, rated...), standby)
		env.stage(t, warm, append(slices.Clone(rated), standby...))
		env.upstream.failAll(bareRateFailure, rated...)
		countJitter(env.service)
		// 每个请求只有一个热账号（限流类 429 后限流冷却），其余热账号先停用，轮到时再启用
		env.setEnabled(t, false, rated[1:]...)
		expectNoWarm := func(requestID string) {
			t.Helper()
			_, err, _ := runModelRequest(t, env.service, requestID, "", testRuntimeModel)
			quota := expectQuotaError(t, err)
			if quota.Kind != aistudio.QuotaFailSwitchLimit || quota.Reason != primaryQuotaReasonNoWarm {
				t.Fatalf("%s 的额度不足 = %+v，期望没有已启动的 Worker", requestID, quota)
			}
			expectRetryAfter(t, quota, primaryRetryFallback, primaryRetryFallback)
		}
		// 名额空着：扩容一个备用账号（不等它）
		expectNoWarm("req-warm-only-1")
		synctest.Wait()
		if got := env.launches.Load(); got != 1 {
			t.Fatalf("冷启动 %d 次，期望一次后台扩容", got)
		}
		expectProgress(t, env.service, "额度试探：后台扩容账号作为试探 | 账号=")
		// 扩容还在进行（占着名额）：下一个限流后的请求不扩容
		env.setEnabled(t, true, rated[1])
		expectNoWarm("req-warm-only-2")
		synctest.Wait()
		if got := env.launches.Load(); got != 1 {
			t.Fatalf("冷启动 %d 次，期望名额被占着时不再扩容", got)
		}
		expectProgress(t, env.service, "额度试探进行中，不为该模型后台扩容，等已有 Worker 空出")
		// 暂停中：按暂停返回
		// 扩容就绪后对该模型冷却（不是候选），暂停中这个请求只能冷启动其余备用账号
		time.Sleep(3 * time.Second)
		launched := env.launchedAccounts()
		coolModelFor(t, env.pool, launched[0], testRuntimeModel, time.Hour)
		pauseEnd := env.tripKey(t, quotaProbeTestKey)
		env.setEnabled(t, true, rated[2])
		_, err, elapsed := runModelRequest(t, env.service, "req-warm-only-3", "", testRuntimeModel)
		quota := expectProbePause(t, err)
		earliest := pauseEnd
		for _, accountID := range append(append([]string{warm}, rated...), standby...) {
			if until, _, ok := modelCooldownUntil(t, env.pool, accountID, testRuntimeModel); ok && until.Before(earliest) {
				earliest = until
			}
		}
		if !quota.Until.Equal(earliest) || !quota.Until.After(time.Now().Add(primaryRetryFallback)) {
			t.Fatalf("建议重试 = %s，期望暂停到期 %s 与最早恢复中较早者 %s（晚于 5s）", quota.Until, pauseEnd, earliest)
		}
		if elapsed != switchLatency || quota.RateHits != 1 {
			t.Fatalf("用时 %s、额度不足 %+v，期望限流一次后立即返回", elapsed, quota)
		}
	})
}

// TestQuotaProbeIntegrationWarmOnlyWorkerReady I13（暂停中的竞态）：只用已启动 Worker 的选号没有热候选、键暂停中，本轮读热 Worker 快照之后
// 备用账号的 Worker 刚好启动完成（不再在启动中，也还不在快照里）：重新选号由它服务，不按暂停返回 429（Retry-After 要等到暂停到期）。
// 时机由守卫的时钟给出：acquireLease 里第一次读守卫的时钟是 engaged（在热 Worker 快照与启动中的判断之后），钩子在那一刻为备用账号
// 发布就绪的 Worker（与 Worker 启动完成时相同：先挂上 Worker，再置热标志）
func TestQuotaProbeIntegrationWarmOnlyWorkerReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		coolModelFor(t, env.pool, warm, testRuntimeModel, time.Hour)
		env.tripKey(t, quotaProbeTestKey)
		selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}
		acquire := func(requestID string) (*aistudio.AccountLease, error) {
			t.Helper()
			run := env.guard.begin(aistudio.PoolScopeAll, testRuntimeModel, requestID, false, nil)
			return env.service.acquireWarmLease(withoutColdStart(withQuotaProbeRun(env.service.lifecycle, run)), selection)
		}
		// 前提：备用账号的 Worker 一直没有启动时按暂停返回 429
		if lease, err := acquire("req-warm-only-paused"); lease != nil {
			t.Fatalf("没有热候选时不应取得租约：%s", lease.Account().ID)
		} else {
			expectProbePause(t, err)
		}
		var armed atomic.Bool
		armed.Store(true)
		env.guard.now = func() time.Time {
			if armed.CompareAndSwap(true, false) {
				account := env.service.workers.accounts[standby[0]]
				worker, _ := aistudio.NewStubWorker(standby[0], 0)
				account.mu.Lock()
				account.worker = worker
				account.mu.Unlock()
				account.warm.Store(true)
			}
			return time.Now()
		}
		lease, err := acquire("req-warm-only-ready")
		if err != nil || lease == nil {
			t.Fatalf("lease=%v err=%v，期望重新选号后由刚就绪的 Worker 服务", lease, err)
		}
		defer func() { _ = lease.Release() }()
		if armed.Load() || lease.Account().ID != standby[0] {
			t.Fatalf("租约 %s（钩子未触发=%t），期望刚就绪的 %s", lease.Account().ID, armed.Load(), standby[0])
		}
		if got := env.launches.Load(); got != 0 {
			t.Fatalf("冷启动 %d 次，期望不冷启动", got)
		}
	})
}

// TestQuotaProbeIntegrationImmediate I14：不等待的选号（acquireWarmLeaseNow）要现场冷启动：试探进行中时返回 noImmediateLeaseError
// （额度试探进行中），暂停中返回 noImmediateLeaseError（额度试探暂停中），都不冷启动
func TestQuotaProbeIntegrationImmediate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		env.stage(t, warm, standby)
		selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}
		acquire := func(want string) {
			t.Helper()
			run := env.guard.begin(aistudio.PoolScopeAll, testRuntimeModel, "req-immediate", false, nil)
			lease, err := env.service.acquireWarmLeaseNow(withQuotaProbeRun(env.service.lifecycle, run), selection, nil)
			var noImmediate *noImmediateLeaseError
			if lease != nil || !errors.As(err, &noImmediate) || noImmediate.reason != want {
				t.Fatalf("lease=%v err=%v，期望没有立即可用的账号：%s", lease, err, want)
			}
			if !quotaProbeDenied(err) {
				t.Fatal("应认作额度试探的拒绝")
			}
		}
		env.guard.decide(quotaProbeTestKey, true)
		acquire(quotaProbeReasonWaiting)
		env.tripKey(t, quotaProbeTestKey)
		acquire(aistudio.QuotaReasonProbePaused)
		if got := env.launches.Load(); got != 0 {
			t.Fatalf("冷启动 %d 次，期望不冷启动", got)
		}
	})
}

// TestQuotaProbeIntegrationPauseRetryAfter I18：暂停中需要冷启动的请求：热 Worker 在 10s 的冷却中（多半是短暂限流）时 Retry-After 取它的恢复
// （10s，不是 2 分钟）；有 Worker 正在启动时不返回 429，等它就绪后由它服务
func TestQuotaProbeIntegrationPauseRetryAfter(t *testing.T) {
	t.Run("更早恢复的候选", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const warm, cooled = "probe-warm@example.com", "probe-cooled@example.com"
			standby := quotaProbeIDs("probe-standby", 2)
			env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm, cooled}, standby)
			env.stage(t, warm, append([]string{cooled}, standby...))
			env.tripKey(t, quotaProbeTestKey)
			coolModelFor(t, env.pool, cooled, testRuntimeModel, 10*time.Second)
			startedAt := time.Now()
			_, err, elapsed := runModelRequest(t, env.service, "req-retry-after", "", testRuntimeModel)
			quota := expectProbePause(t, err)
			if !quota.Until.Equal(startedAt.Add(10*time.Second)) || elapsed != 0 {
				t.Fatalf("建议重试 %s、用时 %s，期望 10s 后（冷却中的热 Worker 先恢复）、立即返回", quota.Until.Sub(startedAt), elapsed)
			}
			if env.launches.Load() != 0 {
				t.Fatal("暂停中不应冷启动")
			}
		})
	})
	t.Run("有 Worker 正在启动", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const warm = "probe-warm@example.com"
			standby := quotaProbeIDs("probe-standby", 3)
			env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
			env.stage(t, warm, standby)
			env.tripKey(t, quotaProbeTestKey)
			env.service.workers.expandInBackground(standby[0], testRuntimeModel)
			synctest.Wait()
			text, err, elapsed := runModelRequest(t, env.service, "req-opening", "", testRuntimeModel)
			if err != nil || text != "hello" || elapsed != 2*time.Second+switchLatency {
				t.Fatalf("text=%q err=%v 用时 %s，期望等正在启动的 Worker 就绪后完成", text, err, elapsed)
			}
			if accounts := env.upstream.accounts(); accounts[len(accounts)-1] != standby[0] {
				t.Fatalf("上游调用 = %v，期望由正在启动的 %s 服务", accounts, standby[0])
			}
			if got := env.launches.Load(); got != 1 {
				t.Fatalf("冷启动 %d 次，期望只有那次扩容", got)
			}
			if _, ok := env.status(quotaProbeTestKey); ok {
				t.Fatal("成功后应解除暂停")
			}
		})
	})
}

// TestQuotaProbeIntegrationBypass I11：暂停中指定账号的请求与排查请求（/trace/）照常现场冷启动；指定账号的成功解除暂停；排查请求冷启动的账号
// 每日额度用完计入连续失败（刹车中不再 Trip），之后的成功同样解除
func TestQuotaProbeIntegrationBypass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 4)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		env.stage(t, warm, standby)
		env.tripKey(t, quotaProbeTestKey)
		text, err, _ := runModelRequest(t, env.service, "req-pinned", standby[0], testRuntimeModel)
		if err != nil || text != "hello" {
			t.Fatalf("指定账号的请求应照常冷启动完成：text=%q err=%v", text, err)
		}
		if _, ok := env.status(quotaProbeTestKey); ok {
			t.Fatal("指定账号的成功应解除暂停")
		}
		env.tripKey(t, quotaProbeTestKey)
		// 指定账号冷启动出来的 Worker 对该模型冷却：排查请求没有热候选，要现场冷启动
		coolModelFor(t, env.pool, standby[0], testRuntimeModel, time.Hour)
		env.upstream.failAll(dailyQuotaFailure, standby[1])
		text, err, _ = runTracedRequest(t, env.service, "req-traced")
		if err != nil || text != "hello" {
			t.Fatalf("排查请求应照常冷启动完成：text=%q err=%v", text, err)
		}
		// 指定账号 1 个；排查请求现场冷启动第二个（每日额度用完），再冷启动一个完成
		if launched := env.launchedAccounts(); len(launched) != 3 || launched[0] != standby[0] || launched[1] != standby[1] {
			t.Fatalf("冷启动 = %v，期望指定账号 1 个、排查请求 2 个", launched)
		}
		expectProgress(t, env.service, "额度试探失败（每日额度用完）| 连续失败=4 | 模型="+testRuntimeModel)
		if _, ok := env.status(quotaProbeTestKey); ok {
			t.Fatal("排查请求的成功应解除暂停")
		}
	})
}

// panicUpstream 包一层 switchUpstream：发给 account 的调用 panic
type panicUpstream struct {
	*switchUpstream
	account string
}

func (upstream *panicUpstream) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	if request.AccountID == upstream.account {
		panic("模拟上游 panic")
	}
	return upstream.switchUpstream.Generate(ctx, request)
}

// TestQuotaProbeIntegrationPanicReleases I23：占着学习期名额的尝试 panic：名额立即放开（在途为 0），不等 5 分钟的兜底上限
func TestQuotaProbeIntegrationPanicReleases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 1)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		env.stage(t, warm, standby)
		env.service.service = &panicUpstream{switchUpstream: env.upstream, account: standby[0]}
		_, err, _ := runModelRequest(t, env.service, "req-panic", "", testRuntimeModel)
		if err == nil {
			t.Fatal("panic 的请求应以错误结束")
		}
		status := env.mustStatus(t, quotaProbeTestKey, "learning")
		if status.inflight != 0 || status.streak != 0 {
			t.Fatalf("快照 = %+v，期望名额已放开、连续失败不变", status)
		}
		expectProgress(t, env.service, "额度试探没有额度证据，放开名额 | 原因=生成重试 panic")
		if decision := env.guard.decide(quotaProbeTestKey, false); decision.verdict != quotaProbeClaimable {
			t.Fatalf("判断 = %+v，期望下一个冷启动立即能领名额", decision)
		}
	})
}

// TestQuotaProbeIntegrationColdStartFailure 规格第 4.1 节：占着学习期名额的现场冷启动失败（浏览器没有启动）：名额立即放开（没有额度证据），
// 同一次选号接着为下一个备用账号领名额、冷启动后完成，只多了失败的那次启动（立即失败）。不放开时这次选号自己的名额挡住自己的下一次冷启动，
// 按等额度试探结果一直等到排队上限或请求期限，同一键的其他冷启动也都被挡到 5 分钟的兜底上限
func TestQuotaProbeIntegrationColdStartFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		env.service.setOtherQueueWait(30 * time.Second)
		env.stage(t, warm, standby)
		launch := env.service.workers.launch
		env.service.workers.launch = func(ctx context.Context, accountID string, options camoufoxnative.Options) (*aistudio.NativeWorker, error) {
			if accountID == standby[0] {
				return nil, errors.New("模拟浏览器启动失败")
			}
			return launch(ctx, accountID, options)
		}
		text, err, elapsed := runModelRequest(t, env.service, "req-launch-failed", "", testRuntimeModel)
		if err != nil || text != "hello" || elapsed != 2*time.Second+switchLatency {
			t.Fatalf("text=%q err=%v 用时 %s，期望冷启动失败后立即冷启动下一个备用账号、%s 完成", text, err, elapsed, 2*time.Second+switchLatency)
		}
		if launched := env.launchedAccounts(); !slices.Equal(launched, standby[1:]) {
			t.Fatalf("成功的冷启动 = %v，期望 %v", launched, standby[1:])
		}
		if accounts := env.upstream.accounts(); accounts[len(accounts)-1] != standby[1] {
			t.Fatalf("上游调用 = %v，期望由 %s 完成", accounts, standby[1])
		}
		expectProgress(t, env.service,
			"额度试探没有额度证据，放开名额 | 原因=冷启动失败：模拟浏览器启动失败",
			"额度试探：冷启动账号作为试探 | 模型="+testRuntimeModel+" | 号池=默认 | 在途=1/1 | 连续失败=0",
			"额度试探成功，退出学习期 | 模型="+testRuntimeModel+" | 号池=默认",
		)
		if count := progressCount(env.service, waitReasonQuotaProbe); count != 0 {
			t.Fatalf("请求进度里有 %d 行等额度试探结果，期望不等自己的名额", count)
		}
		if _, ok := env.status(quotaProbeTestKey); ok {
			t.Fatal("试探成功应退出学习期")
		}
	})
}

// TestQuotaProbeIntegrationRateClass 规格第 1 节：普通号池里裸的限流类 429（不是每日类）没有每日额度证据：不进入学习期，请求进度里
// 没有额度试探的文字；同样的请求遇到每日类额度失败才进入学习期
func TestQuotaProbeIntegrationRateClass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const rated, daily = "probe-rated@example.com", "probe-daily@example.com"
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{rated, daily}, nil)
		env.upstream.failAll(bareRateFailure, rated)
		env.upstream.failAll(dailyQuotaFailure, daily)
		env.setEnabled(t, false, daily)
		if _, err, _ := runModelRequest(t, env.service, "req-rate", "", testRuntimeModel); err == nil {
			t.Fatal("限流类 429 的请求应以错误结束")
		}
		if accounts := env.upstream.accounts(); len(accounts) == 0 || accounts[0] != rated || slices.Contains(accounts, daily) {
			t.Fatalf("上游调用 = %v，期望只有限流的热账号", accounts)
		}
		if status, ok := env.status(quotaProbeTestKey); ok {
			t.Fatalf("限流类 429 不应进入学习期：%+v", status)
		}
		noProbeText(t, env.service)
		// 对照：每日类额度失败进入学习期
		env.setEnabled(t, true, daily)
		env.setEnabled(t, false, rated)
		_, err, _ := runModelRequest(t, env.service, "req-daily", "", testRuntimeModel)
		expectQuotaError(t, err)
		env.mustStatus(t, quotaProbeTestKey, "learning")
	})
}

// TestQuotaProbeIntegrationNoReclaimWhenDenied 规格第 4.1 节 G1：分区已满、驻留 Worker 对该模型都是死槽位（账号全局冷却）时，原本现场回收一个
// 再冷启动备用账号（TestAcquireLeaseReclaimsDeadWorker）；键在额度试探暂停中、这次冷启动会被拒时不回收（不在请求路径上白关一个浏览器），
// 直接按暂停返回 429
func TestQuotaProbeIntegrationNoReclaimWhenDenied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		manager, pool, requests := partitionTestManager(t, []string{partitionNormalA, partitionNormalB, partitionNormalC}, nil, 2, 2, 0, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		service := retireTestService(ctx, manager, pool, requests)
		for _, accountID := range []string{partitionNormalA, partitionNormalB} {
			if _, err := manager.promote(ctx, accountID, testRuntimeModel); err != nil {
				t.Fatal(err)
			}
			coolGlobally(t, pool, accountID)
		}
		service.setQuotaProbeLimit(1)
		guard := service.quotaProbeGuard()
		for range 3 {
			guard.coldFailure(nil, quotaProbeTestKey)
		}
		run := guard.begin(aistudio.PoolScopeAll, testRuntimeModel, "req-no-reclaim", false, nil)
		lease, err := service.acquireWarmLease(withQuotaProbeRun(ctx, run), aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"})
		if lease != nil {
			_ = lease.Release()
			t.Fatalf("暂停中不应取得租约：%s", lease.Account().ID)
		}
		expectProbePause(t, err)
		if got := sortedWarm(manager); !slices.Equal(got, []string{partitionNormalA, partitionNormalB}) {
			t.Fatalf("驻留 Worker = %v，期望暂停中不回收死槽位", got)
		}
		if hasLogContaining(requests, "回收冷却占位") {
			t.Fatal("暂停中不应回收冷却占位")
		}
	})
}

// useFallbackCatalog 让全部账号按 tier 使用改用测试的模型目录（fallbackCatalog），改用规则为默认值、范围为 scope
func (env *quotaProbeEnv) useFallbackCatalog(t *testing.T, tier aistudio.BenefitTier, scope string, accountIDs ...string) {
	t.Helper()
	for _, accountID := range accountIDs {
		if err := env.pool.SetCatalog(accountID, tier, fallbackCatalog()); err != nil {
			t.Fatal(err)
		}
	}
	env.service.replaceModelSnapshot(fallbackCatalog())
	env.service.setModelFallbacks(config.DefaultModelFallbacks, scope)
}

// tripModel 让（号池，模型）的键直接进入暂停，返回暂停到期
func (env *quotaProbeEnv) tripModel(t *testing.T, scope aistudio.PoolScope, model string) time.Time {
	t.Helper()
	return env.tripKey(t, gateKey{partition: scope, model: overloadModelKey(model)})
}

// TestQuotaProbeIntegrationFallback I7：MODEL_FALLBACKS（范围 all）：源模型暂停中、需要冷启动 → 按额度不足（额度试探暂停中）改用目标模型，
// 由热 Worker 服务；源模型与目标模型都暂停中 → 按源模型的 429 结束，Retry-After 取两者中较早的暂停到期
func TestQuotaProbeIntegrationFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		env.useFallbackCatalog(t, aistudio.BenefitTierFree, config.ModelFallbackScopeAll, append([]string{warm}, standby...)...)
		coolModelFor(t, env.pool, warm, fallbackSource, 3*time.Hour)
		env.tripModel(t, aistudio.PoolScopeNormal, fallbackSource)
		result := runFallbackRequest(t, env.service, aistudio.PoolScopeNormal, aistudio.GenerateRequest{ID: "req-fallback-1", Model: fallbackSource})
		if result.err != nil || result.text != "hello" || result.served != fallbackTarget {
			t.Fatalf("结果 = %+v（%v），期望改用目标模型完成", result, result.err)
		}
		if !progressLoggedAll(env.service, "模型 "+fallbackSource+" 额度用完（额度不足："+aistudio.QuotaReasonProbePaused+"，最早恢复 ",
			"按 MODEL_FALLBACKS 改用 "+fallbackTarget) {
			t.Fatal("改用说明应写明额度不足：额度试探暂停中")
		}
		expectProgress(t, env.service, "额度试探暂停中，不为该模型冷启动，"+modelFallbackEnding+" | 模型="+fallbackSource+" | 号池=默认")
		if env.launches.Load() != 0 {
			t.Fatal("不应冷启动")
		}
		// 两个模型都暂停中：目标先进入暂停，10s 后源模型（还要冷启动）再进入，目标先到期
		coolModelFor(t, env.pool, warm, fallbackTarget, 3*time.Hour)
		targetEnd := env.tripModel(t, aistudio.PoolScopeNormal, fallbackTarget)
		time.Sleep(10 * time.Second)
		env.guard.observeSuccess(gateKey{partition: aistudio.PoolScopeNormal, model: overloadModelKey(fallbackSource)})
		env.tripModel(t, aistudio.PoolScopeNormal, fallbackSource)
		result = runFallbackRequest(t, env.service, aistudio.PoolScopeNormal, aistudio.GenerateRequest{ID: "req-fallback-2", Model: fallbackSource})
		expectProbePause(t, result.err)
		var retry interface{ RetryAt() time.Time }
		if !errors.As(result.err, &retry) || !retry.RetryAt().Equal(targetEnd) {
			t.Fatalf("err=%v，期望建议重试为较早的目标模型暂停到期 %s", result.err, targetEnd)
		}
		if env.launches.Load() != 0 {
			t.Fatal("不应冷启动")
		}
	})
}

// TestQuotaProbeIntegrationDefaultFallback I19：默认配置的形状：/ultra 的 Ultra 主用模型（排队上限 10s）有改用目标；源模型的试探在途（冷启动 20s）
// 时需要冷启动的第二个请求等 10s 后以等额度试探结果超限结束这个模型的选号，改用目标模型完成；排队行结尾交给 MODEL_FALLBACKS
func TestQuotaProbeIntegrationDefaultFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 3)
		env := newQuotaProbeEnv(t, 20*time.Second, 1, []string{warm}, standby)
		env.useFallbackCatalog(t, aistudio.BenefitTierUltra, config.ModelFallbackScopeUltra, append([]string{warm}, standby...)...)
		setUltraPrimaryModels(env.service, []string{fallbackSource}, 10*time.Second)
		coolModelFor(t, env.pool, warm, fallbackSource, 3*time.Hour)
		key := gateKey{partition: aistudio.PoolScopeUltra, model: overloadModelKey(fallbackSource)}
		env.guard.observeDaily(key)
		probeDone := make(chan fallbackResult, 1)
		go func() {
			probeDone <- runConcurrentScoped(t, env.service, aistudio.PoolScopeUltra, aistudio.GenerateRequest{ID: "req-default-probe", Model: fallbackSource})
		}()
		synctest.Wait() // 第一个请求领到名额、开始冷启动（20s）
		startedAt := time.Now()
		result := runConcurrentScoped(t, env.service, aistudio.PoolScopeUltra, aistudio.GenerateRequest{ID: "req-default-wait", Model: fallbackSource})
		if result.err != nil || result.text != "hello" || result.served != fallbackTarget {
			t.Fatalf("结果 = %+v，期望等 10s 后改用目标模型完成", result)
		}
		if elapsed := time.Since(startedAt); elapsed != 10*time.Second+switchLatency {
			t.Fatalf("用时 %s（假时钟），期望排队上限 10s 后改用", elapsed)
		}
		expectProgress(t, env.service, "主用模型排队超过 10s，"+modelFallbackEnding+" | 原因="+waitReasonQuotaProbe)
		if !progressLoggedAll(env.service, "模型 "+fallbackSource+" 额度用完（"+quotaProbeReasonWaiting, "按 MODEL_FALLBACKS 改用 "+fallbackTarget) {
			t.Fatal("改用说明应写明额度试探进行中")
		}
		if probe := <-probeDone; probe.err != nil || probe.served != fallbackSource {
			t.Fatalf("试探请求 = %+v，期望冷启动后由源模型完成", probe)
		}
	})
}

// runConcurrentScoped 与 runFallbackRequest 相同（以号池 scope 经 Generate 发起、读完事件流），但不检查活动请求数：与其他请求同时进行时用
func runConcurrentScoped(t *testing.T, service *trackedService, scope aistudio.PoolScope, request aistudio.GenerateRequest) fallbackResult {
	t.Helper()
	record := aistudio.NewModelSwitch()
	ctx, cancel := context.WithTimeout(aistudio.ContextWithModelSwitch(aistudio.ContextWithPoolScope(service.lifecycle, scope), record), 60*time.Second)
	defer cancel()
	request.Contents = []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}}
	events, err := service.Generate(ctx, request)
	if err != nil {
		return fallbackResult{err: err, served: record.Model(request.Model)}
	}
	var result fallbackResult
	for event := range events {
		switch event.Kind {
		case aistudio.EventText:
			result.text += event.Text
		case aistudio.EventError:
			result.err = event.Err
		}
	}
	result.served = record.Model(request.Model)
	return result
}

// overloadKeyCount 返回过载判定里键的样本数
func overloadKeyCount(guard *overloadGuard, key gateKey) int {
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if entry := guard.keys[key]; entry != nil {
		return entry.recentCount
	}
	return 0
}

// overloadedFailure 为上游模型过载（503、协议错误码 14）
func overloadedFailure() error {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: 503, Code: 14, Message: overloadUpstreamMessage}
}

// TestQuotaProbeIntegrationOverload I8：与过载刹车互不挡死：过载刹车的试探请求被额度试探暂停挡下（额度不足）→ 刹车按没有过载证据解除；
// 额度试探的试探账号返回码 14 → 额度试探没有证据（放开名额、连续失败不变），过载照常计入观测
func TestQuotaProbeIntegrationOverload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 3)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		overload := env.service.overloadGuard()
		overload.params = overloadIntegrationParams()
		env.service.setOverloadSettings(1, time.Second)
		env.stage(t, warm, standby)
		brake := gateKey{partition: aistudio.PoolScopeNormal, model: testRuntimeModel}
		overload.gate.Trip(brake, 0)
		time.Sleep(2 * time.Second) // 过载暂停到期，下一个请求领试探票
		env.tripKey(t, quotaProbeTestKey)
		_, err, _ := runModelRequest(t, env.service, "req-overload-probe", "", testRuntimeModel)
		expectProbePause(t, err)
		if state := overload.gate.State(brake); state != gateNormal {
			t.Fatalf("过载刹车状态 = %d，期望按没有过载证据解除", state)
		}
		if overloadLogged(env.service, "模型过载暂停解除 | 分区=普通 | 模型="+testRuntimeModel+" | 原因=试探没有过载证据（额度试探暂停中）") != 1 {
			t.Fatal("应写明过载刹车按额度试探暂停中没有过载证据解除")
		}
		// 额度试探的试探账号返回码 14：放开名额，不计入连续失败；过载照常计入
		env.guard.observeSuccess(quotaProbeTestKey)
		env.guard.observeDaily(quotaProbeTestKey)
		env.upstream.failAll(overloadedFailure, standby[0])
		before := overloadKeyCount(overload, brake)
		text, err, _ := runModelRequest(t, env.service, "req-probe-14", "", testRuntimeModel)
		if err != nil || text != "hello" {
			t.Fatalf("text=%q err=%v，期望换号后完成", text, err)
		}
		if after := overloadKeyCount(overload, brake); after <= before {
			t.Fatalf("过载样本 %d → %d，期望计入码 14", before, after)
		}
		expectProgress(t, env.service, "额度试探没有额度证据，放开名额 | 原因=模型过载（协议错误码 14），没有额度证据")
		if progressCount(env.service, "额度试探失败") != 0 {
			t.Fatal("码 14 不应计入连续失败")
		}
	})
}

// TestQuotaProbeIntegrationAPI I9：暂停中经公开 API 的请求（Chat Completions 流式与非流式、原生 generateContent/streamGenerateContent、
// Messages）都以 HTTP 429 返回（不是 200 加流内错误）：官方额度文案带重试秒数，Retry-After 在 [剩余暂停, 剩余暂停 + 抖动] 内，
// 原因头为 upstream_quota
func TestQuotaProbeIntegrationAPI(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		coolModelFor(t, env.pool, warm, testRuntimeModel, 3*time.Hour)
		api := &overloadEnv{service: env.service}
		api.serve(t, true)
		// 公开 API 默认地址的请求号池：没有配置读取函数时按独占 Ultra（ULTRA_EXCLUSIVE 默认），为普通号池
		key := gateKey{partition: aistudio.PoolScopeNormal, model: testRuntimeModel}
		native := "/v1beta/models/" + testRuntimeModel
		nativeBody := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
		for _, request := range []struct{ protocol, path, body string }{
			{"chat", "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"stream":false,"messages":[{"role":"user","content":"hi"}]}`, testRuntimeModel)},
			{"chat stream", "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, testRuntimeModel)},
			{"generateContent", native + ":generateContent", nativeBody},
			{"streamGenerateContent", native + ":streamGenerateContent?alt=sse", nativeBody},
			{"messages", "/v1/messages", fmt.Sprintf(`{"model":%q,"stream":false,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, testRuntimeModel)},
			{"messages stream", "/v1/messages", fmt.Sprintf(`{"model":%q,"stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, testRuntimeModel)},
		} {
			env.guard.observeSuccess(key)
			until := env.tripKey(t, key)
			response := api.post(t, request.path, request.body)
			low := int(time.Until(until) / time.Second)
			seconds := response.retryAfter()
			if response.status != 429 || response.reason() != "upstream_quota" || seconds < low || seconds > low+3 {
				t.Fatalf("%s：status=%d reason=%q Retry-After=%d body=%s，期望 429、upstream_quota、Retry-After 在 %d～%d",
					request.protocol, response.status, response.reason(), seconds, response.body, low, low+3)
			}
			want := fmt.Sprintf("Resource has been exhausted (e.g. check quota). Please try again in %ds.", seconds)
			if !strings.Contains(response.body, want) || strings.Contains(response.body, "额度") {
				t.Fatalf("%s 正文 = %s，期望官方额度文案 %q", request.protocol, response.body, want)
			}
		}
		if env.launches.Load() != 0 {
			t.Fatal("暂停中不应冷启动")
		}
	})
}

// TestQuotaProbeIntegrationTicket I16：时间线文案（规格第 7 节）逐字：领学习期名额、连续失败与暂停、暂停中的 429；暂停到期后领试探票的请求、
// 试探票失败翻倍（4 分钟）；试探票没有证据时放开（回到学习期）
func TestQuotaProbeIntegrationTicket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 6)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		env.service.setOtherQueueWait(30 * time.Second)
		env.stage(t, warm, standby)
		env.upstream.failAll(dailyQuotaFailure, standby...)
		_, err, elapsed := runModelRequest(t, env.service, "req-line-1", "", testRuntimeModel)
		paused := expectProbePause(t, err)
		until := paused.Until
		exact := func(requestID string, want ...string) {
			t.Helper()
			progress := requestProgress(env.service, requestID)
			for _, line := range want {
				if !slices.Contains(progress, line) {
					t.Fatalf("%s 的进度 = %q，缺少 %q", requestID, progress, line)
				}
			}
		}
		exact("req-line-1",
			"额度试探：冷启动账号作为试探 | 模型="+testRuntimeModel+" | 号池=默认 | 在途=1/1 | 连续失败=0",
			"额度试探失败（每日额度用完）| 连续失败=1 | 模型="+testRuntimeModel+" | 号池=默认",
			"额度试探：冷启动账号作为试探 | 模型="+testRuntimeModel+" | 号池=默认 | 在途=1/1 | 连续失败=2",
			"额度试探失败（每日额度用完）| 连续失败=3 | 模型="+testRuntimeModel+" | 号池=默认 | 暂停=2m0s | 恢复="+overloadClockText(until),
			fmt.Sprintf("额度试探暂停中，不为该模型冷启动，立即返回 429 | 模型=%s | 号池=默认 | 恢复=%s | 级别=0 | 额度失败=3 | 尝试账号=3 | 总耗时=%s | 建议重试=%s",
				testRuntimeModel, overloadClockText(until), elapsed.Round(time.Millisecond), retryAfterText(until)),
		)
		// 暂停到期：第一个需要冷启动的请求领试探票；试探票每日额度用完，暂停翻倍为 4 分钟
		time.Sleep(time.Until(until))
		_, err, _ = runModelRequest(t, env.service, "req-line-2", "", testRuntimeModel)
		paused = expectProbePause(t, err)
		status := env.mustStatus(t, quotaProbeTestKey, "paused")
		if status.level != 1 || !paused.Until.Equal(status.until) {
			t.Fatalf("快照 = %+v、Until = %s，期望第 1 级、4 分钟", status, paused.Until)
		}
		exact("req-line-2",
			"额度试探：暂停到期，冷启动账号作为试探 | 模型="+testRuntimeModel+" | 号池=默认 | 级别=0",
			"额度试探失败（每日额度用完）| 连续失败=4 | 模型="+testRuntimeModel+" | 号池=默认 | 暂停=4m0s | 恢复="+overloadClockText(status.until),
		)
		// 再到期：试探票的账号返回 5xx（没有额度证据）：放开试探票，回到学习期（连续失败保留）
		time.Sleep(time.Until(status.until))
		env.upstream.failAll(serverFailure, standby...)
		_, _, _ = runModelRequest(t, env.service, "req-line-3", "", testRuntimeModel)
		exact("req-line-3",
			"额度试探：暂停到期，冷启动账号作为试探 | 模型="+testRuntimeModel+" | 号池=默认 | 级别=1",
			"额度试探没有额度证据，放开名额 | 原因=其他失败："+quotaProbeReasonText(serverFailure()),
		)
		if status := env.mustStatus(t, quotaProbeTestKey, "learning"); status.streak != 4 || status.level != 1 {
			t.Fatalf("快照 = %+v，期望回到学习期、连续失败 4、级别 1", status)
		}
	})
}

// TestQuotaProbeIntegrationExtraPool I10：补充池（一起分担与不够时补充）照常借用与扩容，额度试探不挡：键暂停中、主号池能现场冷启动时，
// 空闲的可借补充池 Worker 照常借出；没有空闲、补充池有空槽时照常为补充池后台扩容（不为主号池冷启动）并由它服务；借来的成功不结束主号池的暂停
func TestQuotaProbeIntegrationExtraPool(t *testing.T) {
	for _, mode := range []string{config.ExtraPoolModeShare, config.ExtraPoolModeOverflow} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				normal := "probe-extra-normal@example.com"
				lent, cold := "probe-extra-a@example.com", "probe-extra-b@example.com"
				env := newBorrowEnv(t, []string{normal}, nil, []string{lent, cold}, 1, 2)
				env.configure(mode, true, false, 1, 2)
				env.cool(t, lent)
				env.lend(t, lent)
				env.cool(t, cold)
				env.pass(t) // cold 加入补充池（常驻已满，不预热它）
				env.service.setQuotaProbeLimit(1)
				guard := env.service.quotaProbeGuard()
				key := gateKey{partition: aistudio.PoolScopeNormal, model: testRuntimeModel}
				for range 3 {
					guard.coldFailure(nil, key)
				}
				paused := func() bool { return guard.gate.State(key) == gatePaused }
				if !paused() {
					t.Fatal("键应在暂停中")
				}
				launches := len(env.launches())
				account, err := env.generate(t, aistudio.PoolScopeNormal, testRuntimeModel, 20*time.Second)
				if err != nil || account != lent {
					t.Fatalf("服务账户 %q、错误 %v，期望借补充池的 %s", account, err, lent)
				}
				if got := env.launches()[launches:]; len(got) != 0 {
					t.Fatalf("借到空闲补充池 Worker 时不应冷启动：%v", got)
				}
				if !paused() {
					t.Fatal("借来的成功不应结束主号池的暂停")
				}
				// 可借的补充池 Worker 在忙：照常为补充池后台扩容（冷成员），不为主号池冷启动
				release := occupy(t, env.pool, lent)
				defer release()
				account, err = env.generate(t, aistudio.PoolScopeNormal, testRuntimeModel, 20*time.Second)
				if err != nil || account != cold {
					t.Fatalf("服务账户 %q、错误 %v，期望补充池扩容出来的 %s", account, err, cold)
				}
				if got := env.launches()[launches:]; !slices.Equal(got, []string{cold}) {
					t.Fatalf("冷启动 = %v，期望只为补充池扩容 %s", got, cold)
				}
				if !paused() {
					t.Fatal("借来的成功不应结束主号池的暂停")
				}
			})
		})
	}
}

// TestQuotaProbeIntegrationPlaygroundFirst I17：Playground 优先的选号（long- 请求）：热 Worker 的 Playground 冷却、Build 空闲，要冷启动备用账号
// 而键在暂停中或试探进行中：额度试探的拒绝让调用方去掉 Playground 优先、不限通道再选，由 Build 上的热 Worker 服务，只有这一次上游调用，
// 没有 429、没有冷启动。试探进行中时（其他模型没有排队上限）这一步不可少：拒绝处理里没有它就按等额度试探结果立即返回号池繁忙
func TestQuotaProbeIntegrationPlaygroundFirst(t *testing.T) {
	cases := []struct {
		name    string
		verdict quotaProbeVerdict
		engage  func(env *quotaProbeEnv, t *testing.T)
	}{
		{name: "暂停中", verdict: quotaProbePaused, engage: func(env *quotaProbeEnv, t *testing.T) { env.tripKey(t, quotaProbeTestKey) }},
		{name: "试探进行中", verdict: quotaProbeWait, engage: func(env *quotaProbeEnv, t *testing.T) {
			env.guard.observeDaily(quotaProbeTestKey)
			if decision := env.guard.decide(quotaProbeTestKey, true); decision.verdict != quotaProbeClaimed {
				t.Fatalf("前提：名额被占着，实际 %+v", decision)
			}
		}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const warm = "probe-warm@example.com"
				standby := quotaProbeIDs("probe-standby", 2)
				env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
				env.pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild})
				chat := []aistudio.Model{{ID: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}}
				for _, accountID := range append([]string{warm}, standby...) {
					if err := env.pool.SetCatalog(accountID, aistudio.BenefitTierFree, chat); err != nil {
						t.Fatal(err)
					}
					if err := env.pool.SetBuildCatalog(accountID, chat); err != nil {
						t.Fatal(err)
					}
				}
				coolModelFor(t, env.pool, warm, testRuntimeModel, time.Hour) // 只冷却 Playground
				test.engage(env, t)
				var blocked atomic.Int32
				env.guard.onChange = func(events []quotaProbeEvent) {
					for _, event := range events {
						if event.kind == quotaProbeBlocked && event.verdict == test.verdict {
							blocked.Add(1)
						}
					}
				}
				request := aistudio.GenerateRequest{
					ID: "req-long", Model: testRuntimeModel, LongOutput: true,
					Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
				}
				requestCtx, requestCancel := context.WithTimeout(env.service.lifecycle, 20*time.Second)
				defer requestCancel()
				events := make(chan aistudio.Event, 8)
				go env.service.generateWithRetry(env.service.lifecycle, requestCtx, requestCancel, time.Now(), request, "", events,
					newGenerationDiagnostics(request, "未发送"))
				var text string
				var err error
				for event := range events {
					switch event.Kind {
					case aistudio.EventText:
						text += event.Text
					case aistudio.EventError:
						err = event.Err
					}
				}
				if err != nil || text == "" {
					t.Fatalf("text=%q err=%v，期望不限通道再选后由 Build 上的热 Worker 完成", text, err)
				}
				if calls := env.upstream.called(); len(calls) != 1 || calls[0] != warm+"/"+string(aistudio.ChannelBuild) {
					t.Fatalf("上游调用 = %v，期望只有热 Worker 的 Build", calls)
				}
				if got := blocked.Load(); got != 1 {
					t.Fatalf("被挡下的选号 %d 次，期望 Playground 优先的那次选号 1 次", got)
				}
				if env.launches.Load() != 0 {
					t.Fatal("不应冷启动")
				}
			})
		})
	}
}

// TestQuotaProbeIntegrationSameAccountChannel I20：冷启动的账号 Playground 每日额度 429 → 同账号改走 Build 又是每日额度 429：
// 连续失败只 +1（每次冷启动只算第一次尝试），之后换号照常
func TestQuotaProbeIntegrationSameAccountChannel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, nil, standby)
		env.pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild})
		base := aistudio.Model{ID: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}
		target := aistudio.Model{ID: rateLadderModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}
		for _, accountID := range standby {
			if err := env.pool.SetCatalog(accountID, aistudio.BenefitTierFree, []aistudio.Model{base, target}); err != nil {
				t.Fatal(err)
			}
			if err := env.pool.SetBuildCatalog(accountID, []aistudio.Model{target}); err != nil {
				t.Fatal(err)
			}
		}
		env.service.quota.mu.Lock()
		env.service.quota.models[quotaStatsKey(rateLadderModel, aistudio.PoolScopeNormal)] = &quotaSharingStats{Independent: 1}
		env.service.quota.mu.Unlock()
		key := gateKey{partition: aistudio.PoolScopeAll, model: rateLadderModel}
		env.guard.observeDaily(key)
		env.upstream.failAll(dailyQuotaFailure, standby[0])
		text, err, _ := runModelRequest(t, env.service, "req-same-account", "", rateLadderModel)
		if err != nil || text != "hello" {
			t.Fatalf("text=%q err=%v，期望换号后完成", text, err)
		}
		calls := env.upstream.called()
		if len(calls) != 3 || !strings.HasPrefix(calls[0], standby[0]+"/") || !strings.HasPrefix(calls[1], standby[0]+"/") || calls[0] == calls[1] {
			t.Fatalf("上游调用 = %v，期望冷启动的账号两个通道各一次、再换号", calls)
		}
		expectProgress(t, env.service, "额度试探失败（每日额度用完）| 连续失败=1 | 模型="+rateLadderModel)
		if progressCount(env.service, "连续失败=2") != 0 {
			t.Fatal("同账号换通道的每日额度失败不应再计入连续失败")
		}
	})
}

// TestQuotaProbeIntegrationInputLimitBypass I21：暂停中输入超过账号上限，改用更高权益的账号再试（只取立即可用的账号）：不受额度试探限制，
// 现场冷启动 Ultra 备用账号完成，不按输入超限的 400 结束
func TestQuotaProbeIntegrationInputLimitBypass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const free, ultra = "probe-free@example.com", "probe-ultra@example.com"
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{free}, []string{ultra})
		markUltra(t, env.pool, ultra)
		env.upstream.failAll(func() error {
			return &aistudio.RPCError{Method: "GenerateContent", StatusCode: 429, Code: 8, Message: inputCapMessage}
		}, free)
		env.tripKey(t, quotaProbeTestKey)
		text, err, _ := runModelRequest(t, env.service, "req-input-limit", "", testRuntimeModel)
		if err != nil || text != "hello" {
			t.Fatalf("text=%q err=%v，期望更高权益账号冷启动后完成", text, err)
		}
		if launched := env.launchedAccounts(); !slices.Equal(launched, []string{ultra}) {
			t.Fatalf("冷启动 = %v，期望 %s", launched, ultra)
		}
		expectProgress(t, env.service, "改用更高权益的账号再试一次")
	})
}

// TestQuotaProbeIntegrationDeferredReset I22：没等到关闭失败的 Worker 就换号，换号的选号要冷启动而键暂停中：回到原账号等关闭结束后重放
// （固定账号的重放不受额度试探限制），不以 429 结束，也不冷启动
func TestQuotaProbeIntegrationDeferredReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
		service, closed := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
		// bob 没有 Worker：换号要冷启动它
		service.workers.accounts[resetTestBob].worker = nil
		service.workers.accounts[resetTestBob].warm.Store(false)
		var launches atomic.Int32
		launch := service.workers.launch
		service.workers.launch = func(ctx context.Context, accountID string, options camoufoxnative.Options) (*aistudio.NativeWorker, error) {
			if accountID == resetTestBob {
				launches.Add(1)
			}
			return launch(ctx, accountID, options)
		}
		service.setQuotaProbeLimit(1)
		guard := service.quotaProbeGuard()
		for range 3 {
			guard.coldFailure(nil, quotaProbeTestKey)
		}
		holder := newSiblingHolder(service.pool)
		upstream.beforeFail = holder.hold
		results := startResetTestRequest(service.lifecycle, service, "req-reset-paused", "")
		sibling := holder.lease(t)
		deadline := time.Now().Add(5 * time.Second)
		for !progressLogged(service, "换号需要冷启动，额度试探暂停中，回到原账号等待 Worker 恢复后重放") {
			if time.Now().After(deadline) {
				t.Fatal("换号要冷启动而暂停中时应回到原账号等待")
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := sibling.Release(); err != nil {
			t.Fatal(err)
		}
		result := awaitResetTestResult(t, results, 10*time.Second)
		if result.err != nil || result.text != "hello" {
			t.Fatalf("text=%q err=%v，期望回到原账号重放成功", result.text, result.err)
		}
		if calls := upstream.called(); !slices.Equal(calls, []string{resetTestAlice, resetTestAlice}) {
			t.Fatalf("上游调用 = %v，期望在 alice 上重放", calls)
		}
		if got := closed[resetTestAlice](); got != 1 || launches.Load() != 0 {
			t.Fatalf("Worker 关闭 %d 次、bob 冷启动 %d 次，期望关闭 1 次、不冷启动 bob", got, launches.Load())
		}
	})
}

// TestQuotaProbeIntegrationDataPaths I15：暂停中不经 generateForModel 的选号（context 上没有额度试探的运行：countTokens、转录、Live、
// 预热等数据与后台路径）不受限：照常现场冷启动备用账号；countTokens 照常返回
func TestQuotaProbeIntegrationDataPaths(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 2)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		coolModelFor(t, env.pool, warm, testRuntimeModel, time.Hour)
		env.tripKey(t, quotaProbeTestKey)
		if _, err := env.service.CountTokens(env.service.lifecycle, aistudio.TokenCountRequest{Model: testRuntimeModel}); err != nil {
			t.Fatalf("countTokens 不应受额度试探影响：%v", err)
		}
		lease, err := env.service.acquireWarmLease(env.service.lifecycle, aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"})
		if err != nil {
			t.Fatalf("没有额度试探运行的选号不应受限：%v", err)
		}
		defer func() { _ = lease.Release() }()
		if got := env.launches.Load(); got != 1 || !slices.Contains(standby, lease.Account().ID) {
			t.Fatalf("冷启动 %d 次、租约 %s，期望现场冷启动一个备用账号", got, lease.Account().ID)
		}
		noProbeText(t, env.service)
		if _, ok := env.status(quotaProbeTestKey); !ok {
			t.Fatal("不经生成请求的选号不观测，暂停不变")
		}
	})
}

// TestQuotaProbeIntegrationDenyRecheck 第 4.1 节 D：选号判定暂停中（G1）之后、返回 429 之前情况变了时重新选号，不按旧的判断返回 429：
//   - 暂停已解除（并发的成功、设置改为 0）：重新选号，现场冷启动备用账号服务（否则 Retry-After 是一个已不存在的暂停的到期，可达 30 分钟）
//   - 备用账号的 Worker 刚好启动完成（不再在启动中，也还不在本轮的热 Worker 快照里）：重新选号由它服务，不冷启动
//
// 时机由 onChange 给出：D 里的 noteDenied 在全部锁之外交出被挡下的事件（每次选号一次），钩子在那一刻改变状态
func TestQuotaProbeIntegrationDenyRecheck(t *testing.T) {
	cases := []struct {
		name     string
		change   func(env *quotaProbeEnv, standby []string)
		elapsed  time.Duration
		launches int32
	}{
		{name: "期间成功", change: func(env *quotaProbeEnv, _ []string) { env.guard.observeSuccess(quotaProbeTestKey) },
			elapsed: 2*time.Second + switchLatency, launches: 1},
		{name: "期间设置关闭", change: func(env *quotaProbeEnv, _ []string) { env.service.setQuotaProbeLimit(0) },
			elapsed: 2*time.Second + switchLatency, launches: 1},
		{name: "期间 Worker 就绪", change: func(env *quotaProbeEnv, standby []string) {
			account := env.service.workers.accounts[standby[0]]
			worker, _ := aistudio.NewStubWorker(standby[0], 0)
			account.mu.Lock()
			account.worker = worker
			account.mu.Unlock()
			account.warm.Store(true)
		}, elapsed: switchLatency, launches: 0},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const warm = "probe-warm@example.com"
				standby := quotaProbeIDs("probe-standby", 2)
				env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
				env.stage(t, warm, standby)
				env.tripKey(t, quotaProbeTestKey)
				var fired atomic.Bool
				env.guard.onChange = func(events []quotaProbeEvent) {
					for _, event := range events {
						if event.kind == quotaProbeBlocked && event.verdict == quotaProbePaused && fired.CompareAndSwap(false, true) {
							test.change(env, standby)
						}
					}
				}
				text, err, elapsed := runModelRequest(t, env.service, "req-deny-recheck", "", testRuntimeModel)
				if !fired.Load() {
					t.Fatal("前提：选号应在暂停中被挡下一次")
				}
				if err != nil || text != "hello" || elapsed != test.elapsed {
					t.Fatalf("text=%q err=%v 用时 %s，期望重新选号后 %s 完成", text, err, elapsed, test.elapsed)
				}
				if got := env.launches.Load(); got != test.launches {
					t.Fatalf("冷启动 %d 次，期望 %d 次", got, test.launches)
				}
				if accounts := env.upstream.accounts(); accounts[len(accounts)-1] != standby[0] {
					t.Fatalf("上游调用 = %v，期望由 %s 服务", accounts, standby[0])
				}
				if _, ok := env.status(quotaProbeTestKey); ok {
					t.Fatal("成功后应不在学习期或暂停中")
				}
			})
		})
	}
}
