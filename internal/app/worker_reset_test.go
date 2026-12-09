package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

const (
	resetTestAlice = "alice@example.com"
	resetTestBob   = "bob@example.com"
)

// waaRuntimeFailure 返回上游的协议 Code 5（WAA 运行态失效，DefinitiveWAARuntimeFailure），需要关闭当前 Worker 版本
func waaRuntimeFailure(method string) error {
	return &aistudio.RPCError{Method: method, StatusCode: http.StatusNotFound, Code: 5, Message: "Ambiguous request for service ''"}
}

// workerFailureService 是测试用的上游：failures 中账户的前几次调用先执行 beforeFail（模拟同账号还有请求在输出、等其他请求到齐等），
// 再返回协议 Code 5；serverErrors 中账户的前几次调用返回 HTTP 500（与 Worker 无关的一般失败）；其余调用正常返回一段正文
type workerFailureService struct {
	mu           sync.Mutex
	failures     map[string]int
	serverErrors map[string]int
	beforeFail   func(accountID string)
	calls        []string
}

func newWorkerFailureService(failures map[string]int) *workerFailureService {
	return &workerFailureService{failures: failures}
}

func (service *workerFailureService) Models(context.Context) ([]aistudio.Model, error) {
	return nil, nil
}

func (service *workerFailureService) CountTokens(context.Context, aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	return aistudio.TokenCount{}, nil
}

func (service *workerFailureService) Generate(_ context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	service.mu.Lock()
	service.calls = append(service.calls, request.AccountID)
	fail := service.failures[request.AccountID] > 0
	if fail {
		service.failures[request.AccountID]--
	}
	serverError := !fail && service.serverErrors[request.AccountID] > 0
	if serverError {
		service.serverErrors[request.AccountID]--
	}
	hook := service.beforeFail
	service.mu.Unlock()
	if serverError {
		return nil, &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Message: "internal error"}
	}
	if fail {
		if hook != nil {
			hook(request.AccountID)
		}
		return nil, waaRuntimeFailure("GenerateContent")
	}
	events := make(chan aistudio.Event, 2)
	events <- aistudio.Event{Kind: aistudio.EventText, Text: "hello", ProviderModel: testRuntimeModel}
	events <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "STOP", ProviderModel: testRuntimeModel}
	close(events)
	return events, nil
}

func (service *workerFailureService) called() []string {
	service.mu.Lock()
	defer service.mu.Unlock()
	return slices.Clone(service.calls)
}

// workerResetTestService 返回带就绪 stub Worker 的生成服务：账号按 ID 顺序优先填满（不轮询），Worker 关闭后现场冷启动新的 stub Worker；
// 不固定账号的请求等待关闭 50ms。返回各账号原 Worker 的成功关闭次数
func workerResetTestService(t *testing.T, upstream aistudio.Service, accountIDs ...string) (*trackedService, map[string]func() int) {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	requests := newRequestRegistry(ctx)
	pool, accounts := testAccountPool(t, accountIDs...)
	pool.SetRoutingStrategy("fill-first")
	manager := newAccountWorkerManager(pool, accounts, requests, "camoufox-test", "", time.Minute,
		len(accounts), len(accounts), 8, false)
	manager.launch = func(_ context.Context, accountID string, _ camoufoxnative.Options) (*aistudio.NativeWorker, error) {
		worker, _ := aistudio.NewStubWorker(accountID, 0)
		return worker, nil
	}
	t.Cleanup(func() { _ = manager.Close() })
	closed := make(map[string]func() int, len(accounts))
	for _, account := range accounts {
		worker, closedCount := aistudio.NewStubWorker(account.ID, 0)
		manager.accounts[account.ID].worker = worker
		manager.accounts[account.ID].warm.Store(true)
		closed[account.ID] = closedCount
	}
	service := &trackedService{
		lifecycle: ctx, service: upstream, pool: pool, requests: requests, workers: manager,
		forbidden: newForbiddenTracker(), quota: newQuotaSharing("", requests),
	}
	service.timeout.Store(int64(time.Minute))
	setWorkerResetWait(service, 50*time.Millisecond)
	return service, closed
}

func setWorkerResetWait(service *trackedService, wait time.Duration) {
	service.resetWait.Store(&wait)
}

// resetTestResult 为一次生成的结果
type resetTestResult struct {
	text    string
	err     error
	elapsed time.Duration
}

// startResetTestRequest 在后台执行一次生成（accountID 非空时固定账号），返回结果通道
func startResetTestRequest(ctx context.Context, service *trackedService, id string, accountID string) <-chan resetTestResult {
	return startResetTestRequestWithin(ctx, service, id, accountID, 20*time.Second)
}

// startResetTestRequestWithin 与 startResetTestRequest 相同，请求上下文 timeout 后超时
func startResetTestRequestWithin(
	ctx context.Context, service *trackedService, id string, accountID string, timeout time.Duration,
) <-chan resetTestResult {
	request := aistudio.GenerateRequest{
		ID: id, Model: testRuntimeModel, AccountID: accountID,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	}
	results := make(chan resetTestResult, 1)
	startedAt := time.Now()
	go func() {
		requestCtx, requestCancel := context.WithTimeout(ctx, timeout)
		defer requestCancel()
		events := make(chan aistudio.Event, 8)
		done := make(chan struct{})
		go func() {
			defer close(done)
			service.generateWithRetry(service.lifecycle, requestCtx, requestCancel, time.Now(), request, "", events,
				newGenerationDiagnostics(request, "未发送"))
		}()
		var result resetTestResult
		for event := range events {
			switch event.Kind {
			case aistudio.EventText:
				result.text += event.Text
			case aistudio.EventError:
				result.err = event.Err
			}
		}
		<-done
		result.elapsed = time.Since(startedAt)
		results <- result
	}()
	return results
}

func awaitResetTestResult(t *testing.T, results <-chan resetTestResult, timeout time.Duration) resetTestResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(timeout):
		t.Fatalf("请求 %s 内没有结束", timeout)
		return resetTestResult{}
	}
}

// siblingHolder 在上游返回失败前占住同账号的另一个并发槽位，模拟同账号还有请求在输出
type siblingHolder struct {
	pool  *aistudio.AccountPool
	held  chan *aistudio.AccountLease
	fails chan error
}

func newSiblingHolder(pool *aistudio.AccountPool) *siblingHolder {
	return newSiblingHolderFor(pool, 4)
}

// newSiblingHolderFor 返回最多占住 capacity 个槽位的 siblingHolder（多个账号依次失败时使用）
func newSiblingHolderFor(pool *aistudio.AccountPool, capacity int) *siblingHolder {
	return &siblingHolder{pool: pool, held: make(chan *aistudio.AccountLease, capacity), fails: make(chan error, capacity)}
}

func (holder *siblingHolder) hold(accountID string) {
	lease, err := holder.pool.AcquireFor(context.Background(), aistudio.AccountSelection{AccountID: accountID})
	if err != nil {
		holder.fails <- err
		return
	}
	holder.held <- lease
}

// lease 返回已占住的槽位
func (holder *siblingHolder) lease(t *testing.T) *aistudio.AccountLease {
	t.Helper()
	select {
	case lease := <-holder.held:
		return lease
	case err := <-holder.fails:
		t.Fatalf("占住同账号槽位失败: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("上游没有收到失败的调用")
	}
	return nil
}

// tryLease 在 timeout 内取得指定账户的租约，取得后立即释放
func tryLease(pool *aistudio.AccountPool, accountID string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	lease, err := pool.AcquireFor(ctx, aistudio.AccountSelection{AccountID: accountID})
	if err != nil {
		return err
	}
	return lease.Release()
}

// pendingResets 返回登记中的后台关闭数
func pendingResets(manager *accountWorkerManager) int {
	manager.resetMu.Lock()
	defer manager.resetMu.Unlock()
	return len(manager.resets)
}

// waitResetsSettled 等全部后台关闭结束
func waitResetsSettled(t *testing.T, manager *accountWorkerManager) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for pendingResets(manager) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("后台关闭没有结束")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func currentWorker(manager *accountWorkerManager, accountID string) *aistudio.NativeWorker {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	return account.worker
}

// returnsWithin 断言 call 在 limit 内返回且没有错误
func returnsWithin(t *testing.T, limit time.Duration, what string, call func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(limit):
		t.Fatalf("%s 超过 %s 没有返回", what, limit)
	}
}

// workerResetLogged 判断管理日志里是否有包含 text 的一行
func workerResetLogged(service *trackedService, text string) bool {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	for _, entry := range service.requests.logs {
		if strings.Contains(entry.Message, text) {
			return true
		}
	}
	return false
}

// TestWorkerResetTimeoutSwitchesAccount 不固定账号的请求遇到 Code 5、同账号还有请求在输出时只等一小会儿就换号成功，不再干等同账号的关闭；
// 关闭在后台继续：期间账号不发出新租约（并发槽位还有空也不行），其他请求结束后失败的 Worker 只关闭一次，账号恢复接受请求
func TestWorkerResetTimeoutSwitchesAccount(t *testing.T) {
	upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
	service, closed := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
	manager := service.workers
	holder := newSiblingHolder(service.pool)
	upstream.beforeFail = holder.hold
	generation := manager.WorkerGeneration(resetTestAlice)

	result := awaitResetTestResult(t, startResetTestRequest(service.lifecycle, service, "req-reset-switch", ""), 10*time.Second)
	sibling := holder.lease(t)
	if result.err != nil || result.text != "hello" {
		t.Fatalf("text=%q err=%v，期望换号后成功", result.text, result.err)
	}
	if result.elapsed > 2*time.Second {
		t.Fatalf("请求用时 %s，期望只等一小会儿就换号", result.elapsed)
	}
	if calls := upstream.called(); !slices.Equal(calls, []string{resetTestAlice, resetTestBob}) {
		t.Fatalf("上游调用 = %v，期望 alice 失败后换到 bob", calls)
	}
	if !progressLogged(service, "后台继续关闭失败的 Worker，换号重试") {
		t.Fatal("请求进度应写明后台继续关闭、换号重试")
	}
	if got := closed[resetTestAlice](); got != 0 {
		t.Fatalf("同账号还有请求在输出时关闭了 %d 次 Worker", got)
	}
	if err := tryLease(service.pool, resetTestAlice, 200*time.Millisecond); err == nil {
		t.Fatal("后台关闭期间账号不应发出新租约")
	}
	if err := sibling.Release(); err != nil {
		t.Fatal(err)
	}
	waitResetsSettled(t, manager)
	if got := closed[resetTestAlice](); got != 1 {
		t.Fatalf("Worker 关闭 %d 次，期望 1 次", got)
	}
	if got := manager.WorkerGeneration(resetTestAlice); got != generation+1 {
		t.Fatalf("Worker 版本 = %d，期望 %d", got, generation+1)
	}
	if currentWorker(manager, resetTestAlice) != nil {
		t.Fatal("失败的 Worker 应已移除")
	}
	if err := tryLease(service.pool, resetTestAlice, 2*time.Second); err != nil {
		t.Fatalf("关闭结束后账号应恢复接受请求: %v", err)
	}
}

// TestWorkerResetFastPathReplaysOnSameAccount 同账号没有其他请求时关闭在等待时间内完成，照旧在原账号的新 Worker 上重放
func TestWorkerResetFastPathReplaysOnSameAccount(t *testing.T) {
	upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
	service, closed := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
	// 使用默认等待（2 秒）：-race 下关闭也来得及完成
	service.resetWait.Store(nil)
	generation := service.workers.WorkerGeneration(resetTestAlice)

	result := awaitResetTestResult(t, startResetTestRequest(service.lifecycle, service, "req-reset-fast", ""), 10*time.Second)
	if result.err != nil || result.text != "hello" {
		t.Fatalf("text=%q err=%v，期望在原账号重放成功", result.text, result.err)
	}
	if calls := upstream.called(); !slices.Equal(calls, []string{resetTestAlice, resetTestAlice}) {
		t.Fatalf("上游调用 = %v，期望在 alice 上重放", calls)
	}
	if got := closed[resetTestAlice](); got != 1 {
		t.Fatalf("Worker 关闭 %d 次，期望 1 次", got)
	}
	if got := service.workers.WorkerGeneration(resetTestAlice); got != generation+1 {
		t.Fatalf("Worker 版本 = %d，期望 %d", got, generation+1)
	}
	if !workerResetLogged(service, "WAA Worker 重建") {
		t.Fatal("应记录 Worker 重建、重放当前请求")
	}
}

// TestPinnedRequestWaitsForWorkerReset 固定账号的请求只能用这个账号：照旧等同账号其他请求结束、关闭完成后在原账号重放
func TestPinnedRequestWaitsForWorkerReset(t *testing.T) {
	upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
	service, closed := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
	holder := newSiblingHolder(service.pool)
	upstream.beforeFail = holder.hold

	results := startResetTestRequest(service.lifecycle, service, "req-reset-pinned", resetTestAlice)
	sibling := holder.lease(t)
	select {
	case result := <-results:
		t.Fatalf("固定账号的请求不应在关闭完成前结束: text=%q err=%v", result.text, result.err)
	case <-time.After(300 * time.Millisecond):
	}
	if calls := upstream.called(); !slices.Equal(calls, []string{resetTestAlice}) {
		t.Fatalf("上游调用 = %v，期望只在 alice 上失败一次、没有换号", calls)
	}
	if err := sibling.Release(); err != nil {
		t.Fatal(err)
	}
	result := awaitResetTestResult(t, results, 10*time.Second)
	if result.err != nil || result.text != "hello" {
		t.Fatalf("text=%q err=%v，期望关闭后在原账号重放成功", result.text, result.err)
	}
	if calls := upstream.called(); !slices.Equal(calls, []string{resetTestAlice, resetTestAlice}) {
		t.Fatalf("上游调用 = %v，期望在 alice 上重放", calls)
	}
	if got := closed[resetTestAlice](); got != 1 {
		t.Fatalf("Worker 关闭 %d 次，期望 1 次", got)
	}
}

// TestWorkerResetFallsBackWhenSwitchFindsNothing 只有原账号支持该模型时，没等到关闭就换号会找不到账号：回到原账号，
// 一直等后台关闭结束后在原账号重放，不按 Code 5 失败（原先在原账号等完关闭再重放能成功）
func TestWorkerResetFallsBackWhenSwitchFindsNothing(t *testing.T) {
	upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
	service, closed := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
	// bob 不支持该模型，但仍是启用账号：换号次数按启用账号数计为 2
	if err := service.pool.SetCatalog(resetTestBob, aistudio.BenefitTierFree, []aistudio.Model{{
		ID: "other-model", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
	}}); err != nil {
		t.Fatal(err)
	}
	holder := newSiblingHolder(service.pool)
	upstream.beforeFail = holder.hold

	results := startResetTestRequest(service.lifecycle, service, "req-reset-fallback", "")
	sibling := holder.lease(t)
	deadline := time.Now().Add(5 * time.Second)
	for !progressLogged(service, "换号没有可用账号，回到原账号等待 Worker 恢复后重放") {
		if time.Now().After(deadline) {
			t.Fatal("换号找不到账号时应回到原账号等待")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case result := <-results:
		t.Fatalf("关闭完成前请求不应结束: text=%q err=%v", result.text, result.err)
	case <-time.After(100 * time.Millisecond):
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
	if got := closed[resetTestAlice](); got != 1 {
		t.Fatalf("Worker 关闭 %d 次，期望 1 次", got)
	}
}

// resetTestAccounts 返回 n 个按 ID 排序的测试账户（fill-first 下依次使用）
func resetTestAccounts(n int) []string {
	accountIDs := make([]string, n)
	for index := range accountIDs {
		accountIDs[index] = fmt.Sprintf("acct%02d@example.com", index)
	}
	return accountIDs
}

// TestWorkerResetAtFailureLimitWaitsForReset 连续 Code 5、每个账号都还有其他请求在输出：前 4 次只等一小会儿就换号，
// 第 5 次失败计入连续失败上限后就不能再换号，一直等这个账号关闭结束后在原账号重放，不按 Code 5 结束。
// 原先"还能换号"只看换号次数（启用账号数），第 5 次同样只等一小会儿，随后到上限按 Code 5 失败（约 250ms、5 次调用）
func TestWorkerResetAtFailureLimitWaitsForReset(t *testing.T) {
	accountIDs := resetTestAccounts(generateFailureLimit + 1)
	failures := make(map[string]int, len(accountIDs))
	for _, accountID := range accountIDs {
		failures[accountID] = 1
	}
	upstream := newWorkerFailureService(failures)
	service, _ := workerResetTestService(t, upstream, accountIDs...)
	holder := newSiblingHolderFor(service.pool, len(accountIDs))
	upstream.beforeFail = holder.hold

	results := startResetTestRequest(service.lifecycle, service, "req-reset-limit", "")
	siblings := make([]*aistudio.AccountLease, 0, generateFailureLimit)
	for range generateFailureLimit {
		siblings = append(siblings, holder.lease(t))
	}
	select {
	case result := <-results:
		t.Fatalf("到连续失败上限的请求不应在关闭完成前结束: text=%q err=%v calls=%v", result.text, result.err, upstream.called())
	case <-time.After(500 * time.Millisecond):
	}
	if calls := upstream.called(); !slices.Equal(calls, accountIDs[:generateFailureLimit]) {
		t.Fatalf("上游调用 = %v，期望前 %d 个账号各失败一次", calls, generateFailureLimit)
	}
	if got := queueProgressCount(service, "WARN", "后台继续关闭失败的 Worker，换号重试"); got != generateFailureLimit-1 {
		t.Fatalf("没等到关闭就换号 %d 次，期望 %d 次（第 %d 次失败已不能再换号）", got, generateFailureLimit-1, generateFailureLimit)
	}
	for _, sibling := range siblings {
		if err := sibling.Release(); err != nil {
			t.Fatal(err)
		}
	}
	result := awaitResetTestResult(t, results, 10*time.Second)
	if result.err != nil || result.text != "hello" {
		t.Fatalf("text=%q err=%v，期望关闭后在原账号重放成功", result.text, result.err)
	}
	last := accountIDs[generateFailureLimit-1]
	if calls := upstream.called(); !slices.Equal(calls, append(slices.Clone(accountIDs[:generateFailureLimit]), last)) {
		t.Fatalf("上游调用 = %v，期望在 %s 上重放", calls, last)
	}
	if progressLogged(service, "不再换号") {
		t.Fatal("等到关闭后在原账号重放，不应按连续失败上限结束")
	}
	waitResetsSettled(t, service.workers)
}

// TestWorkerResetReturnsWhenSwitchingEnds 没等到关闭就换号之后其他账号接连一般失败（HTTP 500）：到连续失败上限或换号次数用完时
// 回到原账号一直等关闭结束后重放，不按最后一次的失败结束（原先只在换号没有可用账号时回去）
func TestWorkerResetReturnsWhenSwitchingEnds(t *testing.T) {
	for _, test := range []struct {
		name     string
		accounts int
		why      string
	}{
		// 6 个账号：第 5 次失败到连续失败上限
		{name: "failure-limit", accounts: generateFailureLimit + 1, why: fmt.Sprintf("已连续 %d 次失败", generateFailureLimit)},
		// 3 个账号：最后一次尝试换号次数用完
		{name: "attempts", accounts: 3, why: "换号次数已用完"},
	} {
		t.Run(test.name, func(t *testing.T) {
			accountIDs := resetTestAccounts(test.accounts)
			upstream := newWorkerFailureService(map[string]int{accountIDs[0]: 1})
			upstream.serverErrors = make(map[string]int)
			for _, accountID := range accountIDs[1:] {
				upstream.serverErrors[accountID] = 1
			}
			service, closed := workerResetTestService(t, upstream, accountIDs...)
			holder := newSiblingHolder(service.pool)
			upstream.beforeFail = holder.hold

			results := startResetTestRequest(service.lifecycle, service, "req-reset-ends-"+test.name, "")
			sibling := holder.lease(t)
			if !waitUntil(10*time.Second, func() bool {
				return progressLogged(service, test.why+"，回到原账号等待 Worker 恢复后重放")
			}) {
				t.Fatalf("应写明%s后回到原账号等待，上游调用 = %v", test.why, upstream.called())
			}
			select {
			case result := <-results:
				t.Fatalf("关闭完成前请求不应结束: text=%q err=%v", result.text, result.err)
			case <-time.After(100 * time.Millisecond):
			}
			if err := sibling.Release(); err != nil {
				t.Fatal(err)
			}
			result := awaitResetTestResult(t, results, 10*time.Second)
			if result.err != nil || result.text != "hello" {
				t.Fatalf("text=%q err=%v，期望回到原账号重放成功", result.text, result.err)
			}
			want := append(slices.Clone(accountIDs[:min(test.accounts, generateFailureLimit)]), accountIDs[0])
			if calls := upstream.called(); !slices.Equal(calls, want) {
				t.Fatalf("上游调用 = %v，期望 %v（最后在 %s 上重放）", calls, want, accountIDs[0])
			}
			if got := closed[accountIDs[0]](); got != 1 {
				t.Fatalf("Worker 关闭 %d 次，期望 1 次", got)
			}
		})
	}
}

// TestWorkerResetFallbackWaitEndsWithRequest 回到原账号等关闭结束时请求超时或被取消：按请求结束的错误结束（errors.Is 的 504/499、
// cancelled 状态不变），错误写明在等 WAA Worker 恢复；原先丢掉 ctx 错误，按上次的 Code 5 失败对外 502。
// 各子测试在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：“timeout”的 1 秒请求期限一定在请求已回到原账号等待之后才到期。
// 原先按墙钟计，请求开始到回到原账号等待之间（中间只等 50ms 的关闭，例如上游返回 Code 5 之前）一次约 950ms 以上的调度或 GC 停顿
// 就让请求先超时，进度里没有“回到原账号等待”，CI 上会偶发失败
func TestWorkerResetFallbackWaitEndsWithRequest(t *testing.T) {
	for _, test := range []struct {
		name    string
		timeout time.Duration
		cancel  bool
		want    error
		outcome string
		state   string
	}{
		{name: "timeout", timeout: time.Second, want: context.DeadlineExceeded, outcome: "请求超时", state: "failed"},
		{name: "cancel", timeout: 20 * time.Second, cancel: true, want: context.Canceled, outcome: "请求已取消", state: "cancelled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
				service, _ := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
				// bob 不支持该模型：换号找不到账号，回到原账号等待
				if err := service.pool.SetCatalog(resetTestBob, aistudio.BenefitTierFree, []aistudio.Model{{
					ID: "other-model", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
				}}); err != nil {
					t.Fatal(err)
				}
				holder := newSiblingHolder(service.pool)
				upstream.beforeFail = holder.hold
				ctx, cancel := context.WithCancel(service.lifecycle)
				defer cancel()

				results := startResetTestRequestWithin(ctx, service, "req-reset-fallback-"+test.name, "", test.timeout)
				sibling := holder.lease(t)
				defer func() { _ = sibling.Release() }()
				if !waitUntil(5*time.Second, func() bool {
					return progressLogged(service, "换号没有可用账号，回到原账号等待 Worker 恢复后重放")
				}) {
					t.Fatal("换号找不到账号时应回到原账号等待")
				}
				if test.cancel {
					cancel()
				}
				result := awaitResetTestResult(t, results, 10*time.Second)
				if !errors.Is(result.err, test.want) || finalRequestState(result.err) != test.state {
					t.Fatalf("err = %v，期望满足 %v、状态 %s", result.err, test.want, test.state)
				}
				if message := result.err.Error(); !strings.HasPrefix(message, "回到原账号等待 ") ||
					!strings.Contains(message, "后"+test.outcome+"（最后原因=WAA Worker 恢复，上次失败=") ||
					!strings.Contains(message, "协议错误码 5") {
					t.Fatalf("错误文案 = %q，期望写明在等 WAA Worker 恢复与上次的失败", message)
				}
				if calls := upstream.called(); !slices.Equal(calls, []string{resetTestAlice}) {
					t.Fatalf("上游调用 = %v，期望请求结束后不再重放", calls)
				}
			})
		})
	}
}

// TestSwitchQueueReturnsWhenDeferredResetFinishes 没等到关闭就换号、其他账号都满了而排队：原账号的关闭结束后不再排除它，
// 重新选号时在原账号冷启动新 Worker 重放（bob 一直满着）。原先原账号在这次选号里一直被排除，关闭完成后也用不上，
// 只能等 bob 空出槽位或请求超时
func TestSwitchQueueReturnsWhenDeferredResetFinishes(t *testing.T) {
	upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
	service, closed := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
	// 占满 bob 的两个并发槽位：换号后的选号只能排队
	releaseBob := []func(){holdLease(t, service.pool, resetTestBob), holdLease(t, service.pool, resetTestBob)}
	defer func() {
		for _, release := range releaseBob {
			release()
		}
	}()
	holder := newSiblingHolder(service.pool)
	upstream.beforeFail = holder.hold

	results := startResetTestRequest(service.lifecycle, service, "req-reset-switch-queue", "")
	sibling := holder.lease(t)
	if !waitUntil(5*time.Second, func() bool {
		return progressLogged(service, "后台继续关闭失败的 Worker，换号重试") && dispatchWaiters(service) > 0
	}) {
		t.Fatal("换号后应在 bob 上排队")
	}
	select {
	case result := <-results:
		t.Fatalf("bob 满着、alice 关闭前请求不应结束: text=%q err=%v", result.text, result.err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := sibling.Release(); err != nil {
		t.Fatal(err)
	}
	result := awaitResetTestResult(t, results, 5*time.Second)
	if result.err != nil || result.text != "hello" {
		t.Fatalf("text=%q err=%v，期望 alice 关闭后回到 alice 重放成功", result.text, result.err)
	}
	if calls := upstream.called(); !slices.Equal(calls, []string{resetTestAlice, resetTestAlice}) {
		t.Fatalf("上游调用 = %v，期望在 alice 上重放（bob 一直满着）", calls)
	}
	if !progressLogged(service, "换号排队中原账号的 WAA Worker 已关闭完成，原账号重新参与选号") {
		t.Fatal("请求进度应写明换号排队中原账号重新参与选号")
	}
	if got := closed[resetTestAlice](); got != 1 {
		t.Fatalf("Worker 关闭 %d 次，期望 1 次", got)
	}
	if waiters := dispatchWaiters(service); waiters != 0 {
		t.Fatalf("请求结束后仍有 %d 个等待者", waiters)
	}
}

// requestRecordingService 包装 workerFailureService：按请求 ID 记下每次调用的账号；blockID 的请求在上游一直等到 release 关闭
// （模拟同时还在输出的长请求，占着它分到的那个并发槽位）
type requestRecordingService struct {
	*workerFailureService
	blockID   string
	release   chan struct{}
	mu        sync.Mutex
	byRequest map[string][]string
}

func (service *requestRecordingService) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	service.mu.Lock()
	service.byRequest[request.ID] = append(service.byRequest[request.ID], request.AccountID)
	service.mu.Unlock()
	if request.ID == service.blockID {
		select {
		case <-service.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return service.workerFailureService.Generate(ctx, request)
}

func (service *requestRecordingService) calledBy(requestID string) []string {
	service.mu.Lock()
	defer service.mu.Unlock()
	return slices.Clone(service.byRequest[requestID])
}

// TestSwitchQueueWakeKeepsUnpinnedSelection 换号排队中原账号关闭结束的唤醒不把请求固定到原账号。原账号关闭后没有 Worker，
// 要冷启动并占一个 Worker 槽位：分区满（MAX_ACTIVE_WORKERS=2）时固定到它只能等槽位，而空出的槽位已被这次排队为备用账号发起的
// 扩容占用，那个新 Worker 的空闲并发又被后面排队的请求拿走，请求一直等到超时（发现里 10 次有 5 次 4 秒后 504）。
// 现在唤醒只是不再排除原账号，按原来的排队位置重新选号，哪个账号先能用就用哪个。
// recheck-first 持有 resetMu，把关闭结束的通知推迟到请求按号池变化复查、发起扩容之后，固定复现发现里的先后顺序；natural 为自然顺序。
// 各子测试在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：扩容的 300ms 冷启动要到气泡里的协程都阻塞才推进，
// 原账号关闭结束的通知一定先于扩容出来的 Worker 就绪送到排队的请求（recheck-first 放开 resetMu 靠号池变化触发的复查与扩容，不靠计时）。
// 原先按墙钟计，后台关闭失败的 Worker 之后、关闭结束的通知送出之前一次 350ms 以上的调度或 GC 停顿就让扩容先就绪、请求用上它，
// 进度里没有“原账号重新参与选号”，CI 上会偶发失败
func TestSwitchQueueWakeKeepsUnpinnedSelection(t *testing.T) {
	const (
		// standby 为备用账号（没有 Worker），fill-first 下排在最前；failing 为热账号，有其他请求在输出时返回一次 Code 5；
		// full 为热账号，两个并发槽位都被占满
		standby = "wake-a@example.com"
		failing = "wake-b@example.com"
		full    = "wake-c@example.com"
	)
	for _, test := range []struct {
		name       string
		holdNotice bool
	}{
		{name: "recheck-first", holdNotice: true},
		{name: "natural"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				inner := newWorkerFailureService(map[string]int{failing: 1})
				upstream := &requestRecordingService{
					workerFailureService: inner, blockID: "req-wake-queued", release: make(chan struct{}),
					byRequest: make(map[string][]string),
				}
				service, closed := workerResetTestService(t, upstream, standby, failing, full)
				manager := service.workers
				manager.maxActive.Store(2)
				manager.warmTarget.Store(2)
				standbyWorker := manager.accounts[standby]
				standbyWorker.mu.Lock()
				standbyWorker.worker = nil
				standbyWorker.mu.Unlock()
				standbyWorker.warm.Store(false)
				// 冷启动 300ms（假时钟）：扩容的 Worker 就绪前原账号的关闭已经结束
				launches := make(chan string, 8)
				manager.launch = func(ctx context.Context, accountID string, _ camoufoxnative.Options) (*aistudio.NativeWorker, error) {
					select {
					case launches <- accountID:
					default:
					}
					timer := time.NewTimer(300 * time.Millisecond)
					defer timer.Stop()
					select {
					case <-timer.C:
					case <-ctx.Done():
						return nil, ctx.Err()
					}
					worker, _ := aistudio.NewStubWorker(accountID, 0)
					return worker, nil
				}
				releaseFull := []func(){holdLease(t, service.pool, full), holdLease(t, service.pool, full)}
				defer func() {
					for _, release := range releaseFull {
						release()
					}
				}()
				releaseQueued := sync.OnceFunc(func() { close(upstream.release) })
				defer releaseQueued()
				holder := newSiblingHolder(service.pool)
				inner.beforeFail = holder.hold

				results := startResetTestRequestWithin(service.lifecycle, service, "req-wake", "", 4*time.Second)
				sibling := holder.lease(t)
				if !waitUntil(5*time.Second, func() bool {
					return progressLogged(service, "后台继续关闭失败的 Worker，换号重试") && dispatchWaiters(service) == 1
				}) {
					t.Fatalf("换号后应排队（分区已满、full 占满），上游调用 = %v", upstream.calledBy("req-wake"))
				}
				// 后到的请求排在它后面：之后扩容出来的 Worker 它也能用
				queued := startResetTestRequestWithin(service.lifecycle, service, "req-wake-queued", "", 20*time.Second)
				if !waitUntil(5*time.Second, func() bool { return dispatchWaiters(service) == 2 }) {
					t.Fatal("后到的请求应同队排队")
				}
				if test.holdNotice {
					manager.resetMu.Lock()
				}
				if err := sibling.Release(); err != nil {
					if test.holdNotice {
						manager.resetMu.Unlock()
					}
					t.Fatal(err)
				}
				if test.holdNotice {
					// failing 的 Worker 关闭、分区空出槽位后请求复查并为备用账号发起扩容，之后才放行关闭结束的通知（扩容还没就绪）
					select {
					case <-launches:
						manager.resetMu.Unlock()
					case <-time.After(5 * time.Second):
						manager.resetMu.Unlock()
						t.Fatal("failing 关闭后排队的请求应发起扩容")
					}
				}
				result := awaitResetTestResult(t, results, 10*time.Second)
				if result.err != nil || result.text != "hello" {
					t.Fatalf("text=%q err=%v 用时=%s 上游调用=%v，期望不固定到原账号、用先就绪的 Worker 成功",
						result.text, result.err, result.elapsed, upstream.calledBy("req-wake"))
				}
				if calls := upstream.calledBy("req-wake"); test.holdNotice && !slices.Equal(calls, []string{failing, standby}) {
					t.Fatalf("上游调用 = %v，期望 failing 失败后用扩容出来的 %s", calls, standby)
				}
				if !progressLogged(service, "换号排队中原账号的 WAA Worker 已关闭完成，原账号重新参与选号") {
					t.Fatal("请求进度应写明原账号重新参与选号")
				}
				releaseQueued()
				if other := awaitResetTestResult(t, queued, 10*time.Second); other.err != nil || other.text != "hello" {
					t.Fatalf("后到的请求 text=%q err=%v，期望成功", other.text, other.err)
				}
				if got := closed[failing](); got != 1 {
					t.Fatalf("failing 的 Worker 关闭 %d 次，期望 1 次", got)
				}
				waitResetsSettled(t, manager)
			})
		})
	}
}

// TestPrimaryBudgetLimitsWorkerResetWait 主用模型的请求带排队预算：等待关闭最多 1 秒且不超过剩余预算的四分之一，
// 不在等关闭上用完预算（用完后只接受立即可用的账号，否则按 429 结束）。
// 在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：1 秒的预算到算等待时一点没少，等关闭正好是四分之一 250ms，
// 请求用时由不超过 1 秒收紧为 250ms。原先按墙钟计，算等待之前的停顿吃掉预算、之后的停顿计入用时：等待之前一次 1 秒、
// 之后一次约 750ms 以上的调度或 GC 停顿就让用时超过 1 秒，CI 上会偶发失败
func TestPrimaryBudgetLimitsWorkerResetWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
		service, _ := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
		setWorkerResetWait(service, 5*time.Second)
		service.setPrimaryModels([]string{testRuntimeModel}, time.Second)
		holder := newSiblingHolder(service.pool)
		upstream.beforeFail = holder.hold

		result := awaitResetTestResult(t, startResetTestRequest(service.lifecycle, service, "req-reset-primary", ""), 10*time.Second)
		sibling := holder.lease(t)
		defer func() { _ = sibling.Release() }()
		if result.err != nil || result.text != "hello" {
			t.Fatalf("text=%q err=%v，期望换号后成功", result.text, result.err)
		}
		if result.elapsed != 250*time.Millisecond {
			t.Fatalf("请求用时 %s，期望按剩余预算的四分之一等待（250ms）后换号", result.elapsed)
		}
		if calls := upstream.called(); !slices.Equal(calls, []string{resetTestAlice, resetTestBob}) {
			t.Fatalf("上游调用 = %v，期望 alice 失败后换到 bob", calls)
		}
	})
}

// TestWorkerResetWaitFor 等待上限：默认 2 秒，可改为 0（不等待）；主用模型最多 1 秒且不超过剩余预算的四分之一，预算用完时不等待。
// 在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：建好 800ms 的预算到算等待之间假时钟不动，剩余预算正好 800ms，
// 等待由 [150ms, 200ms] 收紧为正好 200ms。原先按墙钟计，这两步之间一次 200ms 以上的调度或 GC 停顿就让等待不到 150ms
// （350ms 的停顿得到 112ms），CI 上会偶发失败
func TestWorkerResetWaitFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := &trackedService{}
		if got := service.workerResetWaitFor(nil); got != defaultWorkerResetWait {
			t.Fatalf("默认等待 = %s，期望 %s", got, defaultWorkerResetWait)
		}
		setWorkerResetWait(service, 0)
		if got := service.workerResetWaitFor(nil); got != 0 {
			t.Fatalf("设为 0 时等待 = %s，期望不等待", got)
		}
		service.resetWait.Store(nil)
		long := &leaseWaitBudget{limit: 20 * time.Second, startedAt: time.Now()}
		if got := service.workerResetWaitFor(long); got != primaryWorkerResetWait {
			t.Fatalf("预算充足时等待 = %s，期望 %s", got, primaryWorkerResetWait)
		}
		short := &leaseWaitBudget{limit: 800 * time.Millisecond, startedAt: time.Now()}
		if got := service.workerResetWaitFor(short); got != 200*time.Millisecond {
			t.Fatalf("剩余预算 800ms 时等待 = %s，期望 200ms", got)
		}
		expired := &leaseWaitBudget{limit: time.Second, startedAt: time.Now().Add(-2 * time.Second)}
		if got := service.workerResetWaitFor(expired); got != 0 {
			t.Fatalf("预算用完时等待 = %s，期望不等待", got)
		}
	})
}

// TestWorkerResetWakeWait 换号排队时原账号关闭结束的唤醒：结束且能重放时返回 errWorkerResetReady（已结束时不再等待），
// 结束但不能重放时按一次调度信号返回 nil；唤醒经派生的等待上下文，请求上下文不取消，请求超时时仍返回 context.DeadlineExceeded。
// 在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：50ms 的 AfterFunc 与请求期限要到 wakeWait 已在等待才到，
// 三段“等待中”一定走等待中的分支，用时都正好 50ms（新加的断言，确认测到的是等待中的唤醒）。原先按墙钟计，排上 AfterFunc 到调用 wakeWait
// 之间一次 50ms 以上的调度或 GC 停顿就让关闭先结束：能重放的一段改走“已结束”的分支照样通过（没测到等待中的唤醒），
// 后台放弃的一段原样调用 blockingWait、等一个不会取消的上下文，测试挂到包的超时，CI 上会偶发失败
func TestWorkerResetWakeWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		blockingWait := func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}
		waitCalled := false
		signalWait := func(context.Context) error {
			waitCalled = true
			return nil
		}

		// 没有要等的原账号：只是原来的等待
		var none *workerReset
		if err := none.wakeWait(context.Background(), signalWait); err != nil || !waitCalled {
			t.Fatalf("pending 为 nil 时 err=%v waitCalled=%v，期望原样等待", err, waitCalled)
		}
		base := context.Background()
		if withWorkerResetWake(base, nil) != base || workerResetWakeFromContext(base) != nil {
			t.Fatal("没有原账号时选号上下文应原样返回")
		}

		// 已经结束：能重放时不再等待，不能重放时照常等待、也不放进选号上下文
		waitCalled = false
		if err := finishedWorkerReset(true, false, nil).wakeWait(base, signalWait); !errors.Is(err, errWorkerResetReady) || waitCalled {
			t.Fatalf("已结束且能重放时 err=%v waitCalled=%v，期望不等待直接返回 errWorkerResetReady", err, waitCalled)
		}
		expired := finishedWorkerReset(false, true, nil)
		if err := expired.wakeWait(base, signalWait); err != nil || !waitCalled {
			t.Fatalf("已结束但不能重放时 err=%v waitCalled=%v，期望照常等待", err, waitCalled)
		}
		if withWorkerResetWake(base, expired) != base {
			t.Fatal("不能重放的关闭不应放进选号上下文")
		}

		// 等待中结束且能重放：提前返回 errWorkerResetReady，请求上下文不受影响
		ctx, cancel := context.WithCancel(base)
		defer cancel()
		pending := &workerReset{done: make(chan struct{})}
		if workerResetWakeFromContext(withWorkerResetWake(ctx, pending)) != pending {
			t.Fatal("还没结束的关闭应放进选号上下文")
		}
		startedAt := time.Now()
		time.AfterFunc(50*time.Millisecond, func() { pending.reset = true; close(pending.done) })
		if err := pending.wakeWait(ctx, blockingWait); !errors.Is(err, errWorkerResetReady) || ctx.Err() != nil {
			t.Fatalf("等待中关闭完成时 err=%v ctx.Err=%v，期望 errWorkerResetReady 且请求上下文不取消", err, ctx.Err())
		}
		if elapsed := time.Since(startedAt); elapsed != 50*time.Millisecond {
			t.Fatalf("等待中关闭完成时用时 %s，期望等到 50ms 后关闭完成才返回", elapsed)
		}

		// 等待中结束但后台放弃：按一次调度信号返回 nil，调用方复查候选
		gaveUp := &workerReset{done: make(chan struct{})}
		startedAt = time.Now()
		time.AfterFunc(50*time.Millisecond, func() { gaveUp.expired = true; close(gaveUp.done) })
		if err := gaveUp.wakeWait(ctx, blockingWait); err != nil {
			t.Fatalf("等待中后台放弃时 err=%v，期望 nil（复查候选）", err)
		}
		if elapsed := time.Since(startedAt); elapsed != 50*time.Millisecond {
			t.Fatalf("等待中后台放弃时用时 %s，期望等到 50ms 后放弃才返回", elapsed)
		}

		// 请求在等待中超时：返回请求的 ctx 错误
		startedAt = time.Now()
		timeout, cancelTimeout := context.WithTimeout(base, 50*time.Millisecond)
		defer cancelTimeout()
		open := &workerReset{done: make(chan struct{})}
		if err := open.wakeWait(timeout, blockingWait); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("请求超时时 err=%v，期望 context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(startedAt); elapsed != 50*time.Millisecond {
			t.Fatalf("请求超时时用时 %s，期望等到 50ms 的请求期限", elapsed)
		}
	})
}

// TestConcurrentWorkerFailuresResetOnce 同一 Worker 版本上并发失败的请求共用一次后台关闭：Worker 只关闭一次、版本只加一，两个请求都重放成功
func TestConcurrentWorkerFailuresResetOnce(t *testing.T) {
	upstream := newWorkerFailureService(map[string]int{resetTestAlice: 2})
	// 只有一个账号：两个请求都落在 alice 上
	service, closed := workerResetTestService(t, upstream, resetTestAlice)
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	upstream.beforeFail = func(string) {
		arrived <- struct{}{}
		<-release
	}
	generation := service.workers.WorkerGeneration(resetTestAlice)
	first := startResetTestRequest(service.lifecycle, service, "req-reset-concurrent-1", "")
	second := startResetTestRequest(service.lifecycle, service, "req-reset-concurrent-2", "")
	for range 2 {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			t.Fatal("两个请求没有同时落在 alice 上")
		}
	}
	close(release)
	for _, results := range []<-chan resetTestResult{first, second} {
		if result := awaitResetTestResult(t, results, 10*time.Second); result.err != nil || result.text != "hello" {
			t.Fatalf("text=%q err=%v，期望重放成功", result.text, result.err)
		}
	}
	if got := closed[resetTestAlice](); got != 1 {
		t.Fatalf("Worker 关闭 %d 次，期望同一版本只关闭一次", got)
	}
	if got := service.workers.WorkerGeneration(resetTestAlice); got != generation+1 {
		t.Fatalf("Worker 版本 = %d，期望 %d", got, generation+1)
	}
}

// TestQueuedRequestNotLeasedBeforeWorkerReset 失败请求释放租约时排队等这个账号的请求不会抢在后台关闭前取得租约：
// 释放与登记独占等待在同一次加锁内完成，排队的请求只在失败的 Worker 关闭之后才拿到账号
func TestQueuedRequestNotLeasedBeforeWorkerReset(t *testing.T) {
	upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
	service, closed := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
	holder := newSiblingHolder(service.pool)
	type queuedLease struct {
		lease  *aistudio.AccountLease
		closed int
	}
	queued := make(chan queuedLease, 1)
	queuedWaiting := make(chan struct{})
	upstream.beforeFail = func(accountID string) {
		holder.hold(accountID)
		// 两个并发槽位都被占用：排队的请求等这个账号
		go func() {
			lease, err := service.pool.AcquireFor(context.Background(), aistudio.AccountSelection{AccountID: accountID})
			if err == nil {
				queued <- queuedLease{lease: lease, closed: closed[accountID]()}
			}
		}()
		time.Sleep(50 * time.Millisecond)
		close(queuedWaiting)
	}

	result := awaitResetTestResult(t, startResetTestRequest(service.lifecycle, service, "req-reset-queued", ""), 10*time.Second)
	<-queuedWaiting
	sibling := holder.lease(t)
	if result.err != nil || result.text != "hello" {
		t.Fatalf("text=%q err=%v，期望换号后成功", result.text, result.err)
	}
	select {
	case got := <-queued:
		_ = got.lease.Release()
		t.Fatal("后台关闭前排队的请求取得了失败账号的租约")
	case <-time.After(200 * time.Millisecond):
	}
	if err := sibling.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-queued:
		defer func() { _ = got.lease.Release() }()
		if got.closed != 1 {
			t.Fatalf("排队的请求取得租约时 Worker 关闭了 %d 次，期望已经关闭", got.closed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("关闭结束后排队的请求应取得租约")
	}
}

// TestCanceledRequestSchedulesResetWithoutWaiting 失败时请求已经取消：只登记后台关闭、不等待（固定账号也不等），请求立即结束；
// 原先请求取消后完全不恢复，坏掉的 Worker 留到下一个请求再失败一次。
// 在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：“不等关闭就结束”是请求用时为 0（由不超过 1 秒收紧）。
// 原先按墙钟计，请求路径上（取消之后、登记后台关闭前后）一次 1 秒的调度或 GC 停顿就超过上限，CI 上会偶发失败
func TestCanceledRequestSchedulesResetWithoutWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
		service, closed := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
		holder := newSiblingHolder(service.pool)
		ctx, cancel := context.WithCancel(service.lifecycle)
		defer cancel()
		upstream.beforeFail = func(accountID string) {
			holder.hold(accountID)
			cancel()
		}

		result := awaitResetTestResult(t, startResetTestRequest(ctx, service, "req-reset-canceled", resetTestAlice), 5*time.Second)
		sibling := holder.lease(t)
		if result.err == nil {
			t.Fatal("取消的请求应以错误结束")
		}
		if result.elapsed != 0 {
			t.Fatalf("请求用时 %s，期望不等关闭就结束", result.elapsed)
		}
		if calls := upstream.called(); !slices.Equal(calls, []string{resetTestAlice}) {
			t.Fatalf("上游调用 = %v，期望取消后不重放", calls)
		}
		if pendingResets(service.workers) != 1 {
			t.Fatal("请求取消时仍应登记后台关闭")
		}
		if err := sibling.Release(); err != nil {
			t.Fatal(err)
		}
		waitResetsSettled(t, service.workers)
		if got := closed[resetTestAlice](); got != 1 {
			t.Fatalf("Worker 关闭 %d 次，期望 1 次", got)
		}
	})
}

// TestWorkerResetCloseErrorSwitchesAccount 不固定账号的请求遇到关闭失败（浏览器关不掉）时换号，不按关闭的错误结束请求
func TestWorkerResetCloseErrorSwitchesAccount(t *testing.T) {
	upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
	service, _ := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
	service.resetWait.Store(nil)
	account := service.workers.accounts[resetTestAlice]
	account.mu.Lock()
	account.worker, _ = aistudio.NewStubWorker(resetTestAlice, 1)
	account.mu.Unlock()

	result := awaitResetTestResult(t, startResetTestRequest(service.lifecycle, service, "req-reset-close-error", ""), 10*time.Second)
	if result.err != nil || result.text != "hello" {
		t.Fatalf("text=%q err=%v，期望关闭出错后换号成功", result.text, result.err)
	}
	if calls := upstream.called(); !slices.Equal(calls, []string{resetTestAlice, resetTestBob}) {
		t.Fatalf("上游调用 = %v，期望 alice 关闭出错后换到 bob", calls)
	}
	if !progressLogged(service, "关闭失败的 Worker 出错") {
		t.Fatal("请求进度应写明关闭出错后换号")
	}
}

// TestWorkerResetSurvivesClientCancel 固定账号的请求在等待关闭时取消：请求随之结束，后台关闭照常继续，其他请求结束后关闭失败的 Worker
func TestWorkerResetSurvivesClientCancel(t *testing.T) {
	upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
	service, closed := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
	holder := newSiblingHolder(service.pool)
	upstream.beforeFail = holder.hold
	ctx, cancel := context.WithCancel(service.lifecycle)
	defer cancel()

	results := startResetTestRequest(ctx, service, "req-reset-cancel", resetTestAlice)
	sibling := holder.lease(t)
	time.Sleep(100 * time.Millisecond)
	cancel()
	if result := awaitResetTestResult(t, results, 5*time.Second); result.err == nil {
		t.Fatal("取消后的请求应以错误结束")
	}
	if got := closed[resetTestAlice](); got != 0 {
		t.Fatalf("同账号还有请求在输出时关闭了 %d 次 Worker", got)
	}
	if pendingResets(service.workers) != 1 {
		t.Fatal("请求取消后后台关闭应继续登记")
	}
	if err := sibling.Release(); err != nil {
		t.Fatal(err)
	}
	waitResetsSettled(t, service.workers)
	if got := closed[resetTestAlice](); got != 1 {
		t.Fatalf("Worker 关闭 %d 次，期望请求取消后后台照常关闭一次", got)
	}
}

// TestScheduleWorkerResetDedupAndStaleGeneration 同一账户的同一 Worker 版本只登记一次后台关闭；版本已经关闭过时直接结束，
// 不再等独占租约
func TestScheduleWorkerResetDedupAndStaleGeneration(t *testing.T) {
	service, closed := workerResetTestService(t, nil, resetTestAlice)
	manager := service.workers
	generation := manager.WorkerGeneration(resetTestAlice)
	release := holdLease(t, service.pool, resetTestAlice)
	first, err := manager.scheduleWorkerReset(resetTestAlice, generation, nil, workerResetRequest)
	if err != nil {
		t.Fatal(err)
	}
	second, err := manager.scheduleWorkerReset(resetTestAlice, generation, nil, workerResetSweep)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("同一版本应沿用同一次后台关闭")
	}
	select {
	case <-first.done:
		t.Fatal("还有进行中的请求时后台关闭不应结束")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case <-first.done:
	case <-time.After(5 * time.Second):
		t.Fatal("请求结束后后台关闭应完成")
	}
	if !first.reset || first.err != nil || first.expired || closed[resetTestAlice]() != 1 {
		t.Fatalf("reset=%v expired=%v err=%v 关闭=%d，期望关闭一次", first.reset, first.expired, first.err, closed[resetTestAlice]())
	}
	if pendingResets(manager) != 0 {
		t.Fatal("结束的后台关闭应移出登记表")
	}

	release = holdLease(t, service.pool, resetTestAlice)
	defer release()
	stale, err := manager.scheduleWorkerReset(resetTestAlice, generation, nil, workerResetRequest)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-stale.done:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("已经关闭过的版本不应等独占租约")
	}
	if stale.reset || !stale.replayable() {
		t.Fatalf("reset=%v replayable=%v，期望不再关闭、可以重放", stale.reset, stale.replayable())
	}
}

// TestWorkerResetBackgroundLimit 后台等不到独占租约超过上限时放弃：失败的 Worker 不关闭，账号恢复接受请求，日志写明放弃
func TestWorkerResetBackgroundLimit(t *testing.T) {
	service, closed := workerResetTestService(t, nil, resetTestAlice)
	manager := service.workers
	manager.resetLimit.Store(int64(100 * time.Millisecond))
	release := holdLease(t, service.pool, resetTestAlice)
	defer release()
	pending, err := manager.scheduleWorkerReset(resetTestAlice, manager.WorkerGeneration(resetTestAlice), nil, workerResetRequest)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-pending.done:
	case <-time.After(2 * time.Second):
		t.Fatal("超过上限后后台关闭应放弃")
	}
	if !pending.expired || pending.reset || pending.err != nil || pending.replayable() {
		t.Fatalf("expired=%v reset=%v err=%v，期望放弃且不能重放", pending.expired, pending.reset, pending.err)
	}
	if got := closed[resetTestAlice](); got != 0 {
		t.Fatalf("放弃后关闭了 %d 次 Worker", got)
	}
	if pendingResets(manager) != 0 {
		t.Fatal("放弃的后台关闭应移出登记表")
	}
	if err := tryLease(service.pool, resetTestAlice, 200*time.Millisecond); err != nil {
		t.Fatalf("放弃后账号应恢复接受请求: %v", err)
	}
	if !workerResetLogged(service, "WAA Worker 后台恢复放弃") || !workerResetLogged(service, "再有请求失败时重新登记关闭") {
		t.Fatal("应记录后台恢复放弃，并写明 Worker 状态正常时由下次失败重新登记")
	}
}

// TestWorkerResetCanceledByResetAllAndClose ResetAll 与 Close 取消进行中的后台关闭并等它们退出；ResetAll 之后可以再登记
func TestWorkerResetCanceledByResetAllAndClose(t *testing.T) {
	t.Run("ResetAll", func(t *testing.T) {
		service, closed := workerResetTestService(t, nil, resetTestAlice)
		manager := service.workers
		release := holdLease(t, service.pool, resetTestAlice)
		defer release()
		pending, err := manager.scheduleWorkerReset(resetTestAlice, manager.WorkerGeneration(resetTestAlice), nil, workerResetRequest)
		if err != nil {
			t.Fatal(err)
		}
		returnsWithin(t, 2*time.Second, "ResetAll", manager.ResetAll)
		// ResetAll 等后台 goroutine 退出后才返回：这里先不经 done 同步直接读取结果，没有等待时 -race 会报告与后台写入的数据竞争
		if !pending.expired || pending.reset {
			t.Fatalf("expired=%v reset=%v，期望被取消", pending.expired, pending.reset)
		}
		select {
		case <-pending.done:
		default:
			t.Fatal("ResetAll 返回时后台关闭应已退出")
		}
		if got := closed[resetTestAlice](); got != 1 {
			t.Fatalf("Worker 关闭 %d 次，期望由 ResetAll 关闭一次", got)
		}
		manager.resetMu.Lock()
		holds := manager.resetHolds
		manager.resetMu.Unlock()
		if holds != 0 {
			t.Fatalf("ResetAll 之后 resetHolds=%d，期望恢复登记", holds)
		}
		manager.accounts[resetTestAlice].mu.Lock()
		worker, _ := aistudio.NewStubWorker(resetTestAlice, 0)
		manager.accounts[resetTestAlice].worker = worker
		manager.accounts[resetTestAlice].mu.Unlock()
		again, err := manager.scheduleWorkerReset(resetTestAlice, manager.WorkerGeneration(resetTestAlice), nil, workerResetRequest)
		if err != nil {
			t.Fatal(err)
		}
		release()
		select {
		case <-again.done:
		case <-time.After(5 * time.Second):
			t.Fatal("ResetAll 之后登记的后台关闭应正常完成")
		}
		if !again.reset {
			t.Fatalf("ResetAll 之后登记的后台关闭 reset=%v expired=%v err=%v", again.reset, again.expired, again.err)
		}
	})
	t.Run("Close", func(t *testing.T) {
		service, _ := workerResetTestService(t, nil, resetTestAlice)
		manager := service.workers
		release := holdLease(t, service.pool, resetTestAlice)
		defer release()
		pending, err := manager.scheduleWorkerReset(resetTestAlice, manager.WorkerGeneration(resetTestAlice), nil, workerResetRequest)
		if err != nil {
			t.Fatal(err)
		}
		returnsWithin(t, 2*time.Second, "Close", manager.Close)
		// 同上：Close 返回前已等后台 goroutine 退出，直接读取结果不会与后台写入竞争
		if !pending.expired {
			t.Fatalf("expired=%v，期望被取消", pending.expired)
		}
		select {
		case <-pending.done:
		default:
			t.Fatal("Close 返回时后台关闭应已退出")
		}
		late, _ := manager.scheduleWorkerReset(resetTestAlice, manager.WorkerGeneration(resetTestAlice), nil, workerResetRequest)
		select {
		case <-late.done:
		default:
			t.Fatal("Close 之后不应再登记后台关闭")
		}
	})
}

// TestSweepFailedWorkersDoesNotBlock 失败 Worker 巡检只登记后台关闭、不等待，不推迟 keepWarm 的其余步骤；
// 后台关闭期间账号一直不接新请求（原先每轮最多等 3 秒，等不到又放开账号），重复巡检沿用同一次，其他请求结束后关闭并写日志。
// 在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：“只登记不等待”是每轮巡检的假时钟用时为 0（原先只要求不超过 500ms），
// tryLease 的 200ms 与等后台关闭结束的轮询也按假时钟走。原先按墙钟计，巡检期间的调度或 GC 停顿超过 500ms 时失败，CI 上会偶发失败
func TestSweepFailedWorkersDoesNotBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, closed := workerResetTestService(t, nil, resetTestAlice)
		manager := service.workers
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// stub Worker 不生成 proof：准备失败后 Worker 进入失败状态
		if _, err := currentWorker(manager, resetTestAlice).Prepare(ctx, aistudio.ProtectedRequest{}); err == nil {
			t.Fatal("stub Worker 应准备失败")
		}
		if !manager.WorkerFailed(resetTestAlice) {
			t.Fatal("Worker 应处于失败状态")
		}
		release := holdLease(t, service.pool, resetTestAlice)
		for round := range 2 {
			startedAt := time.Now()
			manager.sweepFailedWorkers(ctx)
			if elapsed := time.Since(startedAt); elapsed != 0 {
				t.Fatalf("第 %d 轮巡检用时 %s，期望只登记不等待", round+1, elapsed)
			}
			if err := tryLease(service.pool, resetTestAlice, 200*time.Millisecond); err == nil {
				t.Fatalf("第 %d 轮：后台关闭期间账号不应发出新租约", round+1)
			}
			if got := pendingResets(manager); got != 1 {
				t.Fatalf("第 %d 轮登记了 %d 次后台关闭，期望沿用同一次", round+1, got)
			}
		}
		release()
		waitResetsSettled(t, manager)
		if got := closed[resetTestAlice](); got != 1 {
			t.Fatalf("Worker 关闭 %d 次，期望 1 次", got)
		}
		if !workerResetLogged(service, "常驻 Worker 已失败，后台关闭以便重新预热") {
			t.Fatal("巡检发起的关闭完成后应写日志")
		}
	})
}

// bidiRecoveryService 是测试用的 Live 上游：打开会话时报告 Worker 版本后按协议 Code 5 失败，记录 RecoverWAARuntime 的结果
type bidiRecoveryService struct {
	workerFailureService
	generation uint64
	recovered  chan bidiRecoveryResult
}

type bidiRecoveryResult struct {
	recovered bool
	err       error
}

func (service *bidiRecoveryService) OpenBidi(ctx context.Context, request aistudio.BidiRequest) (*aistudio.BidiSession, error) {
	request.ObserveWAARuntime(request.AccountID, service.generation)
	recovered, err := request.RecoverWAARuntime(ctx, request.AccountID, waaRuntimeFailure("BidiGenerateContent"))
	service.recovered <- bidiRecoveryResult{recovered: recovered, err: err}
	return nil, errors.New("测试会话不建立")
}

// TestBidiRecoveryWaitsForWorkerReset 固定账号的 Live 会话的 Worker 恢复：等同账号其他请求结束（最多 REQUEST_TIMEOUT，见 TestBidiPinnedRecoveryBounded）、
// 关闭完成后返回可以重放；
// 等待中取消时返回取消错误，后台关闭照常继续
func TestBidiRecoveryWaitsForWorkerReset(t *testing.T) {
	for _, cancelEarly := range []bool{false, true} {
		name := "等待关闭完成"
		if cancelEarly {
			name = "等待中取消"
		}
		t.Run(name, func(t *testing.T) {
			upstream := &bidiRecoveryService{recovered: make(chan bidiRecoveryResult, 1)}
			service, closed := workerResetTestService(t, upstream, resetTestAlice)
			service.state.Store(serviceRunning)
			service.dataContext = service.lifecycle
			upstream.generation = service.workers.WorkerGeneration(resetTestAlice)
			release := holdLease(t, service.pool, resetTestAlice)
			ctx, cancel := context.WithCancel(service.lifecycle)
			defer cancel()
			opened := make(chan struct{})
			go func() {
				defer close(opened)
				_, _ = service.OpenBidi(ctx, aistudio.BidiRequest{Model: testRuntimeModel, AccountID: resetTestAlice})
			}()
			select {
			case result := <-upstream.recovered:
				t.Fatalf("关闭完成前恢复不应返回: %+v", result)
			case <-time.After(300 * time.Millisecond):
			}
			if cancelEarly {
				cancel()
			} else {
				release()
			}
			var result bidiRecoveryResult
			select {
			case result = <-upstream.recovered:
			case <-time.After(5 * time.Second):
				t.Fatal("恢复没有返回")
			}
			<-opened
			if cancelEarly {
				if !errors.Is(result.err, context.Canceled) || result.recovered {
					t.Fatalf("recovered=%v err=%v，期望返回取消错误", result.recovered, result.err)
				}
				release()
			} else if !result.recovered || result.err != nil {
				t.Fatalf("recovered=%v err=%v，期望关闭完成后可以重放", result.recovered, result.err)
			}
			waitResetsSettled(t, service.workers)
			if got := closed[resetTestAlice](); got != 1 {
				t.Fatalf("Worker 关闭 %d 次，期望 1 次", got)
			}
		})
	}
}

// bidiSwitchService 是 Live 换号测试的上游：按 order 依次尝试候选里的账号（固定账号时只有它），failing 中的账号报告 Worker 版本后
// 按协议 Code 5 失败并调用 RecoverWAARuntime，未恢复时换下一个账号；result 收到最终使用的账号、各次恢复的结果与用时。
// pool 不为空时每次尝试先像 aistudio 层的 resolveAccountLease 一样取得这个账号的租约（随即释放），取租约没有期限
type bidiSwitchService struct {
	workerFailureService
	order       []string
	failing     map[string]bool
	generations map[string]uint64
	result      chan bidiSwitchResult
	pool        *aistudio.AccountPool
}

type bidiSwitchResult struct {
	accountID  string
	recoveries []bidiRecoveryResult
	elapsed    time.Duration
	// acquiring 为进入了取租约的账号（pool 不为空时）
	acquiring []string
}

func (service *bidiSwitchService) OpenBidi(ctx context.Context, request aistudio.BidiRequest) (*aistudio.BidiSession, error) {
	startedAt := time.Now()
	result := bidiSwitchResult{}
	defer func() {
		result.elapsed = time.Since(startedAt)
		service.result <- result
	}()
	for _, accountID := range service.order {
		if request.AccountID != "" && accountID != request.AccountID ||
			request.AccountID == "" && !slices.Contains(request.AllowedAccountIDs, accountID) {
			continue
		}
		if service.pool != nil {
			result.acquiring = append(result.acquiring, accountID)
			lease, err := service.pool.AcquireFor(ctx, aistudio.AccountSelection{AccountID: accountID})
			if err != nil {
				return nil, err
			}
			_ = lease.Release()
		}
		if !service.failing[accountID] {
			result.accountID = accountID
			return nil, errors.New("测试会话不建立")
		}
		request.ObserveWAARuntime(accountID, service.generations[accountID])
		recovered, err := request.RecoverWAARuntime(ctx, accountID, waaRuntimeFailure("BidiGenerateContent"))
		result.recoveries = append(result.recoveries, bidiRecoveryResult{recovered: recovered, err: err})
		if err != nil {
			return nil, err
		}
		if recovered {
			result.accountID = accountID
			return nil, errors.New("测试会话不建立")
		}
	}
	return nil, errors.New("候选都失败")
}

// newBidiSwitchTest 返回 alice 遇到 Code 5、同账号有一直持有的租约（开始输出的长流）的 Live 测试环境，accountIDs 依次尝试
func newBidiSwitchTest(t *testing.T, accountIDs ...string) (*bidiSwitchService, *trackedService, map[string]func() int, func()) {
	t.Helper()
	upstream := &bidiSwitchService{
		order: accountIDs, failing: map[string]bool{resetTestAlice: true}, result: make(chan bidiSwitchResult, 1),
	}
	service, closed := workerResetTestService(t, upstream, accountIDs...)
	service.state.Store(serviceRunning)
	service.dataContext = service.lifecycle
	upstream.generations = map[string]uint64{resetTestAlice: service.workers.WorkerGeneration(resetTestAlice)}
	release := holdLease(t, service.pool, resetTestAlice)
	return upstream, service, closed, release
}

// TestBidiRecoverySwitchesAccount 不固定账号的 Live 会话遇到 Code 5、同账号有长流一直占着租约时，只等不固定账号的等待上限（这里 50ms），
// 等不到返回未恢复、换到另一个账号，不挂到长流结束；长流结束后后台关闭照常完成。
// 在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：用时正好是等待上限 50ms（由不超过 1 秒收紧）。原先按墙钟计，
// 假上游计时的这段里（恢复回调前后）一次约 950ms 以上的调度或 GC 停顿就超过上限，CI 上会偶发失败
func TestBidiRecoverySwitchesAccount(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream, service, closed, release := newBidiSwitchTest(t, resetTestAlice, resetTestBob)
		defer release()
		go func() { _, _ = service.OpenBidi(service.lifecycle, aistudio.BidiRequest{Model: testRuntimeModel}) }()
		var result bidiSwitchResult
		select {
		case result = <-upstream.result:
		case <-time.After(5 * time.Second):
			t.Fatal("同账号有长流时 Live 会话建立一直在等关闭，没有换号")
		}
		if result.accountID != resetTestBob || len(result.recoveries) != 1 || result.recoveries[0].recovered || result.recoveries[0].err != nil {
			t.Fatalf("结果 = %+v，期望 alice 未恢复后换到 bob", result)
		}
		if result.elapsed != 50*time.Millisecond {
			t.Fatalf("用时 %s，期望等满不固定账号的等待上限 50ms 后换号", result.elapsed)
		}
		release()
		waitResetsSettled(t, service.workers)
		if got := closed[resetTestAlice](); got != 1 {
			t.Fatalf("alice 的 Worker 关闭 %d 次，期望长流结束后关闭 1 次", got)
		}
	})
}

// TestBidiPinnedRecoveryBounded 固定账号（或只剩这个账号）的 Live 会话不能换号：最多等 REQUEST_TIMEOUT，到期按号池暂时不可用（503）结束，
// 不因为 Live 没有期限而一直挂到同账号的长流结束；后台关闭照常继续。
// 各子测试在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：用时正好是 REQUEST_TIMEOUT 300ms（由 [250ms, 1.3s] 收紧）。
// 原先按墙钟计有两个窗口：假上游不取租约、不经选号观察者，同为 300ms 的建立期限要到恢复回调才解除，OpenBidi 进入到调用恢复回调之间
// 一次 300ms 以上的停顿就让期限先到、恢复回调按请求已结束返回未恢复（350ms 的停顿就失败）；等满 300ms 之后一次约 1 秒的停顿
// 让用时超过 1.3s。CI 上会偶发失败
func TestBidiPinnedRecoveryBounded(t *testing.T) {
	for _, pinned := range []bool{true, false} {
		name := map[bool]string{true: "固定账号", false: "只剩这个账号"}[pinned]
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream, service, closed, release := newBidiSwitchTest(t, resetTestAlice)
				defer release()
				const limit = 300 * time.Millisecond
				service.timeout.Store(int64(limit))
				request := aistudio.BidiRequest{Model: testRuntimeModel}
				if pinned {
					request.AccountID = resetTestAlice
				}
				go func() { _, _ = service.OpenBidi(service.lifecycle, request) }()
				var result bidiSwitchResult
				select {
				case result = <-upstream.result:
				case <-time.After(5 * time.Second):
					t.Fatal("Live 会话建立一直在等关闭")
				}
				var notReady *aistudio.AccountsNotReadyError
				if len(result.recoveries) != 1 || result.recoveries[0].recovered || !errors.As(result.recoveries[0].err, &notReady) {
					t.Fatalf("结果 = %+v，期望等满上限后返回号池暂时不可用", result)
				}
				if result.elapsed != limit {
					t.Fatalf("用时 %s，期望等满 REQUEST_TIMEOUT %s", result.elapsed, limit)
				}
				release()
				waitResetsSettled(t, service.workers)
				if got := closed[resetTestAlice](); got != 1 {
					t.Fatalf("alice 的 Worker 关闭 %d 次，期望 1 次", got)
				}
			})
		})
	}
}

// TestBidiPinnedRetryBounded 固定账号（指定账户、会话绑定，或只剩这个账号）的 Live 会话等满 REQUEST_TIMEOUT 得到 503 后，
// 客户端按同一账号重试：后台关闭仍登记着独占等待（同账号的长流还在输出），重试同样最多等 REQUEST_TIMEOUT 后以 503 结束，
// 不进入没有期限的取租约、挂到长流结束；长流结束、关闭完成后重试照常进入上游。
// 各子测试在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：重试用时正好是 REQUEST_TIMEOUT 300ms（由 [250ms, 1.3s] 收紧）。
// 原先按墙钟计有两个窗口：假上游经 pool.AcquireFor 取租约、不经选号观察者，同为 300ms 的建立期限要到恢复回调才解除，进入上游的
// 两次 OpenBidi（第一次与关闭完成后那次）里调用恢复回调之前一次 300ms 以上的停顿就让期限先到、恢复回调按请求已结束返回未恢复
// （350ms 的停顿就失败）；重试计时的这段里一次约 1 秒的停顿让用时超过 1.3s。CI 上会偶发失败
func TestBidiPinnedRetryBounded(t *testing.T) {
	const sessionToken = "bidi-session-reset-test"
	for _, mode := range []string{"指定账户", "会话绑定", "只剩这个账号"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				accountIDs := []string{resetTestAlice}
				if mode == "会话绑定" {
					accountIDs = append(accountIDs, resetTestBob)
				}
				upstream, service, closed, release := newBidiSwitchTest(t, accountIDs...)
				defer release()
				upstream.pool = service.pool
				const limit = 300 * time.Millisecond
				service.timeout.Store(int64(limit))
				request := aistudio.BidiRequest{Model: testRuntimeModel}
				switch mode {
				case "指定账户":
					request.AccountID = resetTestAlice
				case "会话绑定":
					// 会话绑定在 alice 上：候选有 bob，但只能用 alice
					lease, err := service.pool.AcquireFor(context.Background(), aistudio.AccountSelection{AccountID: resetTestAlice})
					if err != nil {
						t.Fatal(err)
					}
					if err := lease.BindResource(sessionToken, "bidi-session"); err != nil {
						t.Fatal(err)
					}
					_ = lease.Release()
					request.SessionToken = sessionToken
				}
				var notReady *aistudio.AccountsNotReadyError
				go func() { _, _ = service.OpenBidi(service.lifecycle, request) }()
				select {
				case result := <-upstream.result:
					if len(result.recoveries) != 1 || !errors.As(result.recoveries[0].err, &notReady) {
						t.Fatalf("第一次结果 = %+v，期望等满上限后返回号池暂时不可用", result)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("第一次 Live 会话建立一直在等关闭")
				}
				ctx, cancel := context.WithTimeout(service.lifecycle, 3*time.Second)
				defer cancel()
				startedAt := time.Now()
				_, err := service.OpenBidi(ctx, request)
				elapsed := time.Since(startedAt)
				if !errors.As(err, &notReady) || ctx.Err() != nil {
					t.Fatalf("重试 %s 后 err=%v，期望在 REQUEST_TIMEOUT 内以号池暂时不可用（503）结束", elapsed, err)
				}
				if elapsed != limit {
					t.Fatalf("重试用时 %s，期望等满 REQUEST_TIMEOUT %s", elapsed, limit)
				}
				select {
				case result := <-upstream.result:
					t.Fatalf("关闭没有结束时重试不应进入上游取租约: %+v", result)
				default:
				}
				release()
				waitResetsSettled(t, service.workers)
				if got := closed[resetTestAlice](); got != 1 {
					t.Fatalf("alice 的 Worker 关闭 %d 次，期望 1 次", got)
				}
				go func() { _, _ = service.OpenBidi(service.lifecycle, request) }()
				select {
				case result := <-upstream.result:
					if len(result.recoveries) != 1 || !result.recoveries[0].recovered || result.recoveries[0].err != nil {
						t.Fatalf("关闭完成后的重试结果 = %+v，期望 Worker 已重建、可以重放", result)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("关闭完成后的重试没有进入上游")
				}
			})
		})
	}
}

// TestBidiPinnedRecoveryReasons 固定账号的 Live 会话不能换号时，503 的原因按后台关闭的结果区分：ResetAll 期间不登记关闭（放弃）时
// 立即返回、写“后台关闭已放弃”，不说“在 … 内没有关闭重建”；关闭出错时写关闭出错并带上它的错误；关闭还没结束时才写等满上限。
// 在 synctest 气泡里按假时钟走（只在气泡里的协程都阻塞时前进）：“立即返回”是用时为 0（由不超过 1 秒收紧）。原先按墙钟计，
// 假上游计时的这段里（恢复回调前后）一次 1 秒的调度或 GC 停顿就超过上限，CI 上会偶发失败
func TestBidiPinnedRecoveryReasons(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream, service, _, release := newBidiSwitchTest(t, resetTestAlice)
		defer release()
		resume := service.workers.pauseWorkerResets()
		go func() {
			_, _ = service.OpenBidi(service.lifecycle, aistudio.BidiRequest{Model: testRuntimeModel, AccountID: resetTestAlice})
		}()
		var result bidiSwitchResult
		select {
		case result = <-upstream.result:
		case <-time.After(5 * time.Second):
			t.Fatal("Live 会话建立没有返回")
		}
		resume()
		var notReady *aistudio.AccountsNotReadyError
		if len(result.recoveries) != 1 || !errors.As(result.recoveries[0].err, &notReady) {
			t.Fatalf("结果 = %+v，期望号池暂时不可用", result)
		}
		if text := result.recoveries[0].err.Error(); !strings.Contains(text, "后台关闭已放弃") || strings.Contains(text, "内没有关闭重建") {
			t.Fatalf("ResetAll 期间的错误 = %q，期望写后台关闭已放弃", text)
		}
		if result.elapsed != 0 {
			t.Fatalf("用时 %s，后台关闭已放弃时不应等待", result.elapsed)
		}
		closeErr := errors.New("浏览器关不掉")
		failed := liveResetExpired(service.lifecycle, finishedWorkerReset(false, false, closeErr), time.Minute)
		if !errors.As(failed, &notReady) || !errors.Is(failed, closeErr) || !strings.Contains(failed.Error(), "关闭账号的失败 Worker 出错") ||
			strings.Contains(failed.Error(), "内没有关闭重建") {
			t.Fatalf("关闭出错时的错误 = %v，期望写关闭出错并带上它的错误", failed)
		}
		running := &workerReset{done: make(chan struct{})}
		if text := liveResetExpired(service.lifecycle, running, time.Minute).Error(); !strings.Contains(text, "在 1m0s 内没有关闭重建") {
			t.Fatalf("关闭还没结束时的错误 = %q，期望写等满上限", text)
		}
	})
}

// TestDataResetSwitchWait 转写与 Live 的恢复只在确实能换号时不等关闭完成：不固定账号、除已尝试的账号外还有能服务这次请求的候选
// （以转写的选号条件为例）时返回不固定账号的等待上限；固定账号、候选只剩已尝试的账号、其余候选都冷却时不能换号，照旧等关闭完成
func TestDataResetSwitchWait(t *testing.T) {
	service, _ := workerResetTestService(t, newWorkerFailureService(nil), resetTestAlice, resetTestBob)
	transcription := aistudio.AccountSelection{
		ModelID: testRuntimeModel, ModelAccessScope: testRuntimeModel, Method: "generateContent", Capability: "transcription_output",
		AllowedAccountIDs: []string{resetTestAlice, resetTestBob},
	}
	tried := map[string]uint64{resetTestAlice: 1}
	ctx := context.Background()
	if wait, ok := service.dataResetSwitchWait(ctx, false, transcription, tried, resetTestAlice); !ok || wait != 50*time.Millisecond {
		t.Fatalf("还有 bob 可换时 wait=%s ok=%v，期望不固定账号的等待上限 50ms", wait, ok)
	}
	if _, ok := service.dataResetSwitchWait(ctx, true, transcription, tried, resetTestAlice); ok {
		t.Fatal("固定账号时不能换号")
	}
	only := transcription
	only.AllowedAccountIDs = []string{resetTestAlice}
	if _, ok := service.dataResetSwitchWait(ctx, false, only, tried, resetTestAlice); ok {
		t.Fatal("候选只剩 alice 时不能换号")
	}
	if _, ok := service.dataResetSwitchWait(ctx, false, transcription, map[string]uint64{resetTestAlice: 1, resetTestBob: 1}, resetTestAlice); ok {
		t.Fatal("bob 也已尝试时不能换号")
	}
	coolGlobally(t, service.pool, resetTestBob)
	if _, ok := service.dataResetSwitchWait(ctx, false, transcription, tried, resetTestAlice); ok {
		t.Fatal("其余候选都冷却时不能换号")
	}
}
