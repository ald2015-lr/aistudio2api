package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 首个事件之前的等待（pool_wait.go）的测试：真实的 API 处理与选号代码、假上游，都在 synctest 气泡里按假时钟走，断言写出响应头与请求结束的
// 准确时刻

// poolWaitLimit 为各用例的排队上限，poolWaitTimeout 为 REQUEST_TIMEOUT：最晚一轮为到达后 14 分钟
const (
	poolWaitLimit   = 30 * time.Second
	poolWaitTimeout = 15 * time.Minute
)

// poolWaitKind 为请求的模型属于哪一类：Ultra 主用模型（经 /ultra）、普通号池的主用模型、不在主用列表里的其他模型
type poolWaitKind uint8

const (
	poolWaitUltra poolWaitKind = iota
	poolWaitNormal
	poolWaitOther
)

func (kind poolWaitKind) String() string {
	return [...]string{"Ultra 主用", "普通主用", "其他模型"}[kind]
}

var poolWaitKinds = []poolWaitKind{poolWaitUltra, poolWaitNormal, poolWaitOther}

// poolWaitCall 为假上游收到的一次生成：第几次（从 0 起）、请求 ID、模型、账号与发出的时刻（从请求开始算）
type poolWaitCall struct {
	index   int
	id      string
	model   string
	account string
	at      time.Duration
}

// poolWaitUpstream 为假上游：每次调用按 reply 等一段时间，再以它给出的错误结束（nil 为正常回复一段文字）
type poolWaitUpstream struct {
	mu        sync.Mutex
	startedAt time.Time
	calls     []poolWaitCall
	reply     func(call poolWaitCall) (time.Duration, error)
	// tail 非空时正常回复的文字之后以它给出的错误结束（已经转发过事件），signature 不为空时文字之前先交出这个思考签名
	tail      func() error
	signature string
	// length 为正常回复从首个事件到结束的时长（这期间占着槽位），默认立即结束
	length time.Duration
}

func (upstream *poolWaitUpstream) Models(context.Context) ([]aistudio.Model, error) { return nil, nil }

func (upstream *poolWaitUpstream) CountTokens(context.Context, aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	return aistudio.TokenCount{}, nil
}

func (upstream *poolWaitUpstream) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	upstream.mu.Lock()
	call := poolWaitCall{index: len(upstream.calls), id: request.ID, model: request.Model, account: request.AccountID, at: time.Since(upstream.startedAt)}
	upstream.calls = append(upstream.calls, call)
	upstream.mu.Unlock()
	delay, err := upstream.reply(call)
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	events := make(chan aistudio.Event, 3)
	if upstream.signature != "" {
		events <- aistudio.Event{Kind: aistudio.EventThoughtSignature, ThoughtSignature: upstream.signature}
	}
	events <- aistudio.Event{Kind: aistudio.EventText, Text: "hello"}
	if upstream.length > 0 {
		go func() {
			defer close(events)
			select {
			case <-time.After(upstream.length):
				events <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "STOP"}
			case <-ctx.Done():
			}
		}()
		return events, nil
	}
	if upstream.tail != nil {
		events <- aistudio.Event{Kind: aistudio.EventError, Err: upstream.tail()}
	} else {
		events <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "STOP"}
	}
	close(events)
	return events, nil
}

// times 返回各次发送的时刻
func (upstream *poolWaitUpstream) times() []time.Duration {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	times := make([]time.Duration, 0, len(upstream.calls))
	for _, call := range upstream.calls {
		times = append(times, call.at)
	}
	return times
}

// replyEvery 每次调用都在 delay 之后以 failure 结束
func replyEvery(delay time.Duration, failure func() error) func(poolWaitCall) (time.Duration, error) {
	return func(poolWaitCall) (time.Duration, error) { return delay, failure() }
}

// replyFirst 第一次调用在 delay 之后以 failure 结束，之后都立即成功
func replyFirst(delay time.Duration, failure func() error) func(poolWaitCall) (time.Duration, error) {
	return func(call poolWaitCall) (time.Duration, error) {
		if call.index == 0 {
			return delay, failure()
		}
		return 0, nil
	}
}

// replyAccount 发到 accountID 的调用都在 delay 之后以 failure 结束，其余账号立即成功
func replyAccount(accountID string, delay time.Duration, failure func() error) func(poolWaitCall) (time.Duration, error) {
	return func(call poolWaitCall) (time.Duration, error) {
		if call.account == accountID {
			return delay, failure()
		}
		return 0, nil
	}
}

func replyOK(poolWaitCall) (time.Duration, error) { return 0, nil }

// poolWaitEnv 为一个用例的环境：每个账号并发 1
type poolWaitEnv struct {
	service  *trackedService
	pool     *aistudio.AccountPool
	upstream *poolWaitUpstream
	kind     poolWaitKind
	model    string
	launches []time.Duration
	mu       sync.Mutex
	// others 为别的请求一直占着的占位数（见 usePlaces）
	others int
}

// newPoolWaitEnv 建立环境：warm 为有已就绪 Worker 的账号，standby 为要现场冷启动的备用账号（每次启动耗时 launch，failLaunch 里的账号启动失败）
func newPoolWaitEnv(t *testing.T, kind poolWaitKind, reply func(poolWaitCall) (time.Duration, error), warm []string, standby []string, launch time.Duration, failLaunch ...string) *poolWaitEnv {
	t.Helper()
	all := slices.Concat(warm, standby)
	service := coldStartTestService(t, launch, nil, all...)
	env := &poolWaitEnv{service: service, pool: service.pool, upstream: &poolWaitUpstream{reply: reply, startedAt: time.Now()}, kind: kind, model: testRuntimeModel}
	service.service = env.upstream
	service.workers.launch = func(ctx context.Context, accountID string, _ camoufoxnative.Options) (*aistudio.NativeWorker, error) {
		env.mu.Lock()
		env.launches = append(env.launches, time.Since(env.upstream.startedAt))
		env.mu.Unlock()
		select {
		case <-time.After(launch):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if slices.Contains(failLaunch, accountID) {
			return nil, fmt.Errorf("模拟浏览器启动失败")
		}
		worker, _ := aistudio.NewStubWorker(accountID, 0)
		return worker, nil
	}
	service.workers.initTimeout.Store(int64(2 * time.Minute))
	for _, accountID := range warm {
		worker, _ := aistudio.NewStubWorker(accountID, 0)
		service.workers.accounts[accountID].worker = worker
		service.workers.accounts[accountID].warm.Store(true)
	}
	noReplacement := func() bool { return false }
	service.workers.serviceActive.Store(&noReplacement)
	service.state.Store(serviceRunning)
	service.dataContext = service.lifecycle
	service.timeout.Store(int64(poolWaitTimeout))
	service.quotaJitter = func() time.Duration { return 0 }
	service.waitJitter = func(time.Duration) time.Duration { return 0 }
	env.setLimit(poolWaitLimit)
	if kind == poolWaitUltra {
		service.workers.setUltraCapacity(len(all), len(all))
		markUltra(t, env.pool, all...)
	}
	return env
}

// setLimit 设置这一类模型的排队上限
func (env *poolWaitEnv) setLimit(limit time.Duration) {
	switch env.kind {
	case poolWaitUltra:
		setUltraPrimaryModels(env.service, []string{env.model}, limit)
	case poolWaitNormal:
		env.service.setPrimaryModels([]string{env.model}, limit)
	default:
		env.service.setOtherQueueWait(limit)
	}
}

// busy 让账号一直被别的请求占着；free 让它在 at 时空出
func (env *poolWaitEnv) busy(t *testing.T, accountIDs ...string) {
	for _, accountID := range accountIDs {
		t.Cleanup(holdLease(t, env.pool, accountID))
	}
}

func (env *poolWaitEnv) free(t *testing.T, accountID string, at time.Duration) {
	timer := time.AfterFunc(at, holdLease(t, env.pool, accountID))
	t.Cleanup(func() { timer.Stop() })
}

// cool 让账号对这个模型冷却 d
func (env *poolWaitEnv) cool(t *testing.T, d time.Duration, accountIDs ...string) {
	for _, accountID := range accountIDs {
		coolModelFor(t, env.pool, accountID, env.model, d)
	}
}

// poolWaitResult 为一次请求的结果：status 为响应头的状态码，headerAt、endAt 为写出响应头与请求结束的时刻（从请求开始算）
type poolWaitResult struct {
	status   int
	headerAt time.Duration
	endAt    time.Duration
	header   http.Header
	body     string
	entry    api.AccessLog
}

// served 为以内容结束（没有错误）
func (result poolWaitResult) served() bool {
	return result.status == http.StatusOK && strings.Contains(result.body, "hello") && result.entry.Error == ""
}

// poolWaitRecorder 记下写出响应头的假时刻
type poolWaitRecorder struct {
	*httptest.ResponseRecorder
	startedAt time.Time
	headerAt  time.Duration
	written   bool
}

func (recorder *poolWaitRecorder) mark() {
	if !recorder.written {
		recorder.written, recorder.headerAt = true, time.Since(recorder.startedAt)
	}
}

func (recorder *poolWaitRecorder) WriteHeader(status int) {
	recorder.mark()
	recorder.ResponseRecorder.WriteHeader(status)
}

func (recorder *poolWaitRecorder) Write(data []byte) (int, error) {
	recorder.mark()
	return recorder.ResponseRecorder.Write(data)
}

// poolWaitBodies 为各流式入口的路径与正文，M 为模型名
var poolWaitBodies = map[string][2]string{
	"gemini":       {"/v1beta/models/M:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	"gemini-array": {"/v1beta/models/M:streamGenerateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	"gemini-once":  {"/v1beta/models/M:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	"chat":         {"/v1/chat/completions", `{"model":"M","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
	"messages":     {"/v1/messages", `{"model":"M","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`},
	"responses":    {"/v1/responses", `{"model":"M","stream":true,"input":"hi"}`},
	"interactions": {"/v1beta/interactions", `{"model":"M","stream":true,"input":"hi"}`},
}

// post 经真实的公开 API 发一次请求，返回结果；ctx 为客户端连接的 context
func (env *poolWaitEnv) post(t *testing.T, ctx context.Context, protocol string) poolWaitResult {
	t.Helper()
	startedAt := time.Now()
	env.upstream.mu.Lock()
	env.upstream.startedAt = startedAt
	env.upstream.mu.Unlock()
	return env.postTo(t, ctx, env.service, protocol)
}

// postTo 与 post 相同，请求交给 service（包装过的生成服务），不重置假上游的开始时刻（与别的请求同时进行时用）
func (env *poolWaitEnv) postTo(t *testing.T, ctx context.Context, service aistudio.Service, protocol string) poolWaitResult {
	t.Helper()
	admin := &accessLogCapture{}
	handler := api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin})
	target := cmp.Or(poolWaitBodies[protocol], poolWaitToolBodies[protocol], poolWaitLongBodies[protocol], poolWaitDriveBodies[protocol])
	fill := strings.NewReplacer("/M:", "/"+env.model+":", `"M"`, `"`+env.model+`"`, `"long-M"`, `"long-`+env.model+`"`, `"full-M"`, `"full-`+env.model+`"`)
	path := fill.Replace(target[0])
	if env.kind == poolWaitUltra {
		path = "/ultra" + path
	}
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(fill.Replace(target[1]))).WithContext(ctx)
	for _, name := range []string{"X-Api-Key", "X-Goog-Api-Key"} {
		request.Header.Set(name, "sk-test")
	}
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("Anthropic-Version", "2023-06-01")
	request.Header.Set("Content-Type", "application/json")
	startedAt := time.Now()
	recorder := &poolWaitRecorder{ResponseRecorder: httptest.NewRecorder(), startedAt: startedAt}
	handler.ServeHTTP(recorder, request)
	result := poolWaitResult{
		status: recorder.Code, headerAt: recorder.headerAt, endAt: time.Since(startedAt), header: recorder.Header(), body: recorder.Body.String(),
	}
	admin.mu.Lock()
	defer admin.mu.Unlock()
	if len(admin.entries) != 1 {
		t.Fatalf("访问日志 %d 条，期望每个请求正好一条", len(admin.entries))
	}
	result.entry = admin.entries[0]
	return result
}

// poolWaitWant 为期望的结果：status 为响应头状态码，headerAt、endAt 为写出响应头与请求结束的时刻，served 为以内容结束，否则错误（访问日志里的
// 内部文案）含 reason；sends 为各次发送的时刻，nil 时不核对
type poolWaitWant struct {
	status   int
	headerAt time.Duration
	endAt    time.Duration
	served   bool
	reason   string
	sends    []time.Duration
}

// httpEnd 为响应头没有写出、以 HTTP 状态 status 在 at 结束
func httpEnd(status int, at time.Duration, reason string, sends ...time.Duration) poolWaitWant {
	return poolWaitWant{status: status, headerAt: at, endAt: at, reason: reason, sends: append([]time.Duration{}, sends...)}
}

// streamEnd 为 50 秒时写出响应头、之后在 at 以流内错误结束
func streamEnd(at time.Duration, reason string, sends ...time.Duration) poolWaitWant {
	return poolWaitWant{status: http.StatusOK, headerAt: poolWaitHeaderMax, endAt: at, reason: reason, sends: append([]time.Duration{}, sends...)}
}

// servedAt 为在 at 拿到内容（50 秒之后才有内容时响应头在 50 秒写出）
func servedAt(at time.Duration, sends ...time.Duration) poolWaitWant {
	return poolWaitWant{status: http.StatusOK, headerAt: min(at, poolWaitHeaderMax), endAt: at, served: true, sends: append([]time.Duration{}, sends...)}
}

// check 核对结果，请求结束后不留下占位、等待者与活动请求
func (want poolWaitWant) check(t *testing.T, env *poolWaitEnv, result poolWaitResult) {
	t.Helper()
	actual := fmt.Sprintf("status=%d 响应头=%s 结束=%s 有内容=%v 发送=%v 错误=%q", result.status, result.headerAt, result.endAt,
		result.served(), env.upstream.times(), result.entry.Error)
	if result.status != want.status || result.headerAt != want.headerAt || result.endAt != want.endAt || result.served() != want.served {
		t.Fatalf("%s\n期望 status=%d 响应头=%s 结束=%s 有内容=%v 发送=%v", actual, want.status, want.headerAt, want.endAt, want.served, want.sends)
	}
	if !want.served && (want.reason == "" || !strings.Contains(result.entry.Error, want.reason)) {
		t.Fatalf("%s\n期望错误含 %q", actual, want.reason)
	}
	if want.sends != nil && !slices.Equal(env.upstream.times(), want.sends) {
		t.Fatalf("%s\n期望发送=%v", actual, want.sends)
	}
	env.expectSettled(t)
}

// expectSettled 断言请求结束后占位全部归还、没有留下等待者与活动请求（先等请求的协程做完收尾）
func (env *poolWaitEnv) expectSettled(t *testing.T) {
	t.Helper()
	synctest.Wait()
	places := &env.service.waitPlaces
	places.mu.Lock()
	left := -env.others
	for _, used := range places.used {
		left += used
	}
	places.mu.Unlock()
	if left != 0 {
		t.Fatalf("请求结束后还有 %d 个占位没有归还", left)
	}
	if waiters := dispatchWaiters(env.service); waiters != 0 {
		t.Fatalf("请求结束后仍有 %d 个等待者", waiters)
	}
	env.service.requests.mu.Lock()
	active := len(env.service.requests.active)
	env.service.requests.mu.Unlock()
	if active != 0 {
		t.Fatalf("请求结束后仍登记着 %d 个活动请求", active)
	}
}

const (
	poolWaitA = "wait-a@example.com"
	poolWaitB = "wait-b@example.com"
	poolWaitC = "wait-c@example.com"
)

func badRequestFailure() error {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Request contains an invalid argument."}
}

// antiTruncationFailure 为抗截断救不回、按失败方式 error 返回的错误，原因是额度类冷却
func antiTruncationFailure() error {
	return &aistudio.AntiTruncationFailedError{Reason: "quota", Cause: &aistudio.AllCoolingError{ModelID: testRuntimeModel, Until: time.Now().Add(time.Second)}}
}

// cooledFailure 为租约账号发出前已进入冷却（剩余 left）
func cooledFailure(left time.Duration) func() error {
	return func() error {
		return &aistudio.AccountCoolingDownError{AccountID: poolWaitA, ModelID: testRuntimeModel, Until: time.Now().Add(left), Reason: "每日限额: x"}
	}
}

// failUntil 前 count 次调用都在 delay 之后以 failure 结束，之后立即成功
func failUntil(count int, delay time.Duration, failure func() error) func(poolWaitCall) (time.Duration, error) {
	return func(call poolWaitCall) (time.Duration, error) {
		if call.index < count {
			return delay, failure()
		}
		return 0, nil
	}
}

// scope 为请求的号池
func (env *poolWaitEnv) scope() aistudio.PoolScope {
	if env.kind == poolWaitUltra {
		return aistudio.PoolScopeUltra
	}
	return aistudio.PoolScopeNormal
}

// usePlaces 让别的请求一直占着这个号池与模型的 count 个占位
func (env *poolWaitEnv) usePlaces(t *testing.T, count int) {
	ctx, _ := env.service.withPoolWait(aistudio.ContextWithPoolScope(t.Context(), env.scope()), t.Context(), aistudio.GenerateRequest{Model: env.model})
	places := &env.service.waitPlaces
	places.mu.Lock()
	defer places.mu.Unlock()
	places.used = map[string]int{poolWaitFrom(ctx).key: count}
	env.others = count
}

// placeKey 返回这个号池与模型的占位计数键
func (env *poolWaitEnv) placeKey(t *testing.T) string {
	return env.placeKeyFor(t, env.model)
}

// placeKeyFor 返回这个号池与 model 的占位计数键
func (env *poolWaitEnv) placeKeyFor(t *testing.T, model string) string {
	ctx, _ := env.service.withPoolWait(aistudio.ContextWithPoolScope(t.Context(), env.scope()), t.Context(), aistudio.GenerateRequest{Model: model})
	return poolWaitFrom(ctx).key
}

// occupyPlaces 让别的请求另外占着 count 个占位（请求开始之后也可以调用）
func (env *poolWaitEnv) occupyPlaces(t *testing.T, count int) {
	env.occupyPlacesFor(t, env.model, count)
}

// occupyPlacesFor 让别的请求另外占着 model 的 count 个占位
func (env *poolWaitEnv) occupyPlacesFor(t *testing.T, model string, count int) {
	key := env.placeKeyFor(t, model)
	places := &env.service.waitPlaces
	places.mu.Lock()
	defer places.mu.Unlock()
	if places.used == nil {
		places.used = make(map[string]int)
	}
	places.used[key] += count
	env.others += count
}

// poolWaitLag 为各行另跑一遍时从 API 层开始计时到开始选号的耗时：线上总有这么一点，假时钟下为 0，两个时刻恰好相等时看不出差一点就赶不上
const poolWaitLag = time.Millisecond

// startLag 让之后的请求在登记之后隔 lag 才开始选号
func startLag(t *testing.T, lag time.Duration) {
	hook := func(string) { time.Sleep(lag) }
	startGeneratePanicHook.Store(&hook)
	t.Cleanup(func() { startGeneratePanicHook.Store(nil) })
}

// checkLagged 核对晚开始 poolWaitLag 的一遍：状态、有没有内容、错误与发送次数不变，各时刻差不到 1 秒（每秒一次的复查随之错开）
func (want poolWaitWant) checkLagged(t *testing.T, env *poolWaitEnv, result poolWaitResult) {
	t.Helper()
	times := append(env.upstream.times(), result.headerAt, result.endAt)
	wanted := append(slices.Clone(want.sends), want.headerAt, want.endAt)
	if result.status != want.status || result.served() != want.served || !want.served && !strings.Contains(result.entry.Error, want.reason) ||
		!slices.EqualFunc(times, wanted, func(got, want time.Duration) bool { return (got - want).Abs() < time.Second }) {
		t.Fatalf("晚 %s 开始选号：status=%d 有内容=%v 发送、响应头与结束=%v 错误=%q，期望 status=%d 有内容=%v 时刻约为 %v 错误含 %q",
			poolWaitLag, result.status, result.served(), times, result.entry.Error, want.status, want.served, wanted, want.reason)
	}
	env.expectSettled(t)
}

// poolWaitRow 为一行用例：protocol 为空时用 gemini 的新问题；want 按三类模型给出（只给一个时三类相同），kinds 为空时三类都跑
type poolWaitRow struct {
	name       string
	protocol   string
	kinds      []poolWaitKind
	reply      func(poolWaitCall) (time.Duration, error)
	warm       []string
	standby    []string
	launch     time.Duration
	failLaunch []string
	setup      func(t *testing.T, env *poolWaitEnv)
	// reset 不为 0 时请求在每日额度重置之前这么久开始（默认离重置 8 小时，见 bubbleEpoch）
	reset time.Duration
	want  []poolWaitWant
	// logged 为请求进度里应有的片段
	logged []string
	// exact 为恰好落在某个上限上，晚一点开始就赶不上：不另跑晚 poolWaitLag 开始的一遍
	exact bool
	// after 在核对结果之后运行
	after func(t *testing.T, env *poolWaitEnv)
}

func runPoolWaitRows(t *testing.T, rows []poolWaitRow) {
	for _, row := range rows {
		kinds := row.kinds
		if len(kinds) == 0 {
			kinds = poolWaitKinds
		}
		for index, kind := range kinds {
			want := row.want[min(index, len(row.want)-1)]
			run := func(t *testing.T, check func(*testing.T, *poolWaitEnv, poolWaitResult)) {
				synctest.Test(t, func(t *testing.T) {
					beforeReset(row.reset)
					env := newPoolWaitEnv(t, kind, row.reply, row.warm, row.standby, row.launch, row.failLaunch...)
					if row.setup != nil {
						row.setup(t, env)
					}
					check(t, env, env.post(t, t.Context(), cmp.Or(row.protocol, "gemini")))
					if row.after != nil {
						row.after(t, env)
					}
				})
			}
			t.Run(row.name+"/"+kind.String(), func(t *testing.T) {
				run(t, func(t *testing.T, env *poolWaitEnv, result poolWaitResult) {
					want.check(t, env, result)
					expectProgress(t, env.service, row.logged...)
				})
			})
			if !row.exact {
				t.Run(row.name+"/"+kind.String()+"/晚 1 毫秒", func(t *testing.T) {
					startLag(t, poolWaitLag)
					run(t, want.checkLagged)
				})
			}
		}
	}
}

// beforeReset 让假时钟走到下一次每日额度重置之前 lead（已经晚于那时的走到再下一次，0 为不动）
func beforeReset(lead time.Duration) {
	if lead == 0 {
		return
	}
	reset := aistudio.NextQuotaDay(time.Now())
	if time.Until(reset) < lead {
		reset = aistudio.NextQuotaDay(reset)
	}
	time.Sleep(time.Until(reset) - lead)
}

func allBusy(accountIDs ...string) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) { env.busy(t, accountIDs...) }
}

func coolFor(d time.Duration, accountIDs ...string) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) { env.cool(t, d, accountIDs...) }
}

// limitEgress 从 at 起让出口每分钟只放行一个请求（令牌桶从空开始，下一个令牌在 at + 1 分钟）：选号按“出口限速”排队
func (env *poolWaitEnv) limitEgress(t *testing.T, at time.Duration) {
	env.service.egress = newEgressGuard(env.pool, env.service.requests)
	lane := aistudio.EgressLaneNormal
	if env.kind == poolWaitUltra {
		lane = aistudio.EgressLaneUltra
	}
	start := func() {
		env.pool.SetEgressRateLimit("", lane, 1)
		if env.kind != poolWaitOther {
			// 主用模型可以先取留给它们的那个令牌：让 C 上的另一个请求取走，用例里的请求同样要等下一个
			env.takeToken(t, poolWaitC)
		}
	}
	if at == 0 {
		start()
	} else {
		timer := time.AfterFunc(at, start)
		t.Cleanup(func() { timer.Stop() })
	}
	t.Cleanup(func() { env.pool.SetEgressRateLimit("", lane, 0) })
}

// takeToken 让 accountIDs 中一个空闲账号上的另一个主用模型请求取走出口留给它们的那个令牌，占着账号到用例结束：下一个令牌随之推迟 1 分钟
func (env *poolWaitEnv) takeToken(t *testing.T, accountIDs ...string) {
	lease, _, err := env.pool.TryAcquireFor(env.service.lifecycle, aistudio.AccountSelection{
		ModelID: env.model, Method: "generateContent", Pool: env.scope(), EgressPriority: true, AllowedAccountIDs: accountIDs,
	})
	if err != nil || lease == nil {
		t.Errorf("取走主用模型的令牌：lease=%v err=%v", lease, err)
		return
	}
	t.Cleanup(func() { _ = lease.Release() })
}

// delayEgress 在 at 时把其他模型的下一个令牌推迟 1 分钟（见 takeToken）。先关掉限速再打开也能推迟，但两步之间等着的请求可能正好取得账号
func (env *poolWaitEnv) delayEgress(t *testing.T, at time.Duration, accountIDs ...string) {
	timer := time.AfterFunc(at, func() { env.takeToken(t, accountIDs...) })
	t.Cleanup(func() { timer.Stop() })
}

// probeKey 打开额度试探（学习期同时最多 1 个冷启动试探），返回请求号池与模型的键
func (env *poolWaitEnv) probeKey() (*quotaProbeGuard, gateKey) {
	env.service.setQuotaProbeLimit(1)
	scope := aistudio.PoolScopeNormal
	if env.kind == poolWaitUltra {
		scope = aistudio.PoolScopeUltra
	}
	return env.service.quotaProbeGuard(), gateKey{partition: scope, model: overloadModelKey(env.model)}
}

// occupyProbe 让键进入学习期，并让另一个请求从 at 起占着唯一的试探名额 1 分钟（没有出结论，之后放开）
func (env *poolWaitEnv) occupyProbe(t *testing.T, at time.Duration) {
	guard, key := env.probeKey()
	guard.observeDaily(key)
	run := guard.begin(key.partition, env.model, "req-other-probe", false, func(string, string) {})
	run.beginSelection()
	occupy := func() {
		if decision := run.claim(); decision.denied() {
			t.Errorf("占用试探名额被拒：%+v", decision)
		}
		// 运行只在一个协程里用：占到之后才定下放开的时刻，两步有先后
		timer := time.AfterFunc(time.Minute, func() { run.dropPending("测试放开名额") })
		t.Cleanup(func() { timer.Stop() })
	}
	if at == 0 {
		occupy()
	} else {
		timer := time.AfterFunc(at, occupy)
		t.Cleanup(func() { timer.Stop() })
	}
}

// noSlot 让分区只有一个槽位、被 A 的 Worker 占着：A 在服务别的请求（不能回收或替换），备用的 B 没有槽位可用；freeAt 不为 0 时那个请求在
// freeAt 结束。账号并发为 2：A 自己还能接这个请求
func noSlot(freeAt time.Duration) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) {
		env.pool.SetPerAccountConcurrency(2)
		if env.kind == poolWaitUltra {
			env.service.workers.setUltraCapacity(1, 1)
		} else {
			env.service.workers.warmTarget.Store(1)
			env.service.workers.maxActive.Store(1)
		}
		release := holdLease(t, env.pool, poolWaitA)
		if freeAt == 0 {
			t.Cleanup(release)
			return
		}
		timer := time.AfterFunc(freeAt, release)
		t.Cleanup(func() { timer.Stop() })
	}
}

// startingAt 让备用账号的 Worker 从 at 起由别的请求在后台启动
func startingAt(at time.Duration, accountID string) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) {
		start := func() { env.service.workers.expandInBackgroundThen(accountID, env.model, nil) }
		if at == 0 {
			start()
			synctest.Wait()
			return
		}
		timer := time.AfterFunc(at, start)
		t.Cleanup(func() { timer.Stop() })
	}
}

func egressLimitedAt(at time.Duration) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) { env.limitEgress(t, at) }
}

func probeBusyAt(at time.Duration) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) { env.occupyProbe(t, at) }
}

func probePaused(at time.Duration) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) {
		guard, key := env.probeKey()
		trip := func() {
			for range 3 {
				guard.coldFailure(nil, key)
			}
		}
		if at == 0 {
			trip()
			return
		}
		timer := time.AfterFunc(at, trip)
		t.Cleanup(func() { timer.Stop() })
	}
}

// overloadGuarded 打开模型过载快速失败（默认的 OVERLOAD_RETRY、OVERLOAD_PAUSE）
func overloadGuarded(_ *testing.T, env *poolWaitEnv) {
	env.service.setOverloadSettings(1, 15*time.Second)
}

// verifyParked 让账号从 at 起在等人工验证
func verifyParked(at time.Duration, accountID string) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) {
		park := func() {
			if err := env.pool.MarkCooldownIfGeneration(accountID, env.model, env.pool.ModelAccessGeneration(accountID), time.Now(),
				time.Now().Add(verifyRequiredPause), aistudio.ModelVerifyRequiredReason); err != nil {
				t.Error(err)
			}
		}
		if at == 0 {
			park()
			return
		}
		timer := time.AfterFunc(at, park)
		t.Cleanup(func() { timer.Stop() })
	}
}

// noCandidate 从 at 起停用账号
func noCandidate(at time.Duration, accountID string) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) {
		disable := func() {
			if _, _, err := env.pool.SetEnabled(accountID, false); err != nil {
				t.Error(err)
			}
		}
		if at == 0 {
			disable()
			return
		}
		timer := time.AfterFunc(at, disable)
		t.Cleanup(func() { timer.Stop() })
	}
}

// TestPoolWaitFreshRequest 响应头还没写出的新问题：每种结束原因都在与原先相同的时刻、以相同的 HTTP 状态结束（只有响应头扣得更久：原先 35 秒
// 之后结束的在流内报错，现在都是 HTTP 状态）
func TestPoolWaitFreshRequest(t *testing.T) {
	const s, ms = time.Second, time.Millisecond
	many := switchTestIDs(9)
	runPoolWaitRows(t, []poolWaitRow{
		{name: "账号全部忙碌", reply: replyOK, warm: []string{poolWaitA, poolWaitB}, setup: allBusy(poolWaitA, poolWaitB),
			want: []poolWaitWant{httpEnd(429, 30*s, "最后等待原因：账号全部忙碌")}},
		{name: "没有空闲槽位", reply: replyOK, warm: []string{poolWaitA}, standby: []string{poolWaitB}, launch: s, setup: func(t *testing.T, env *poolWaitEnv) {
			noSlot(0)(t, env)
			env.cool(t, 3*time.Hour, poolWaitA)
		},
			want: []poolWaitWant{httpEnd(429, 30*s, "最后等待原因："+waitReasonNoSlot)}},
		{name: "Worker 启动中", reply: replyOK, standby: []string{poolWaitA}, launch: 40 * s, setup: startingAt(0, poolWaitA),
			want: []poolWaitWant{httpEnd(429, 30*s, "最后等待原因：Worker 正在启动")}},
		{name: "出口限速", reply: replyOK, warm: []string{poolWaitA, poolWaitC}, setup: egressLimitedAt(0),
			want: []poolWaitWant{httpEnd(429, 30*s, "出口限速：")}},
		{name: "等额度试探结果", reply: replyOK, standby: []string{poolWaitA, poolWaitB}, launch: 60 * s, setup: probeBusyAt(0),
			want: []poolWaitWant{httpEnd(429, 30*s, "最后等待原因："+waitReasonQuotaProbe)}},
		{name: "额度试探暂停中", reply: replyOK, standby: []string{poolWaitA}, launch: s, setup: probePaused(0),
			want: []poolWaitWant{httpEnd(429, 0, "额度试探暂停中")}},
		{name: "候选全部冷却 3 小时", reply: replyOK, warm: []string{poolWaitA}, setup: coolFor(3*time.Hour, poolWaitA),
			want: []poolWaitWant{httpEnd(429, 0, "可用账户均在冷却")}},
		{name: "候选全部冷却 40 秒", reply: replyOK, warm: []string{poolWaitA}, setup: coolFor(40*s, poolWaitA),
			want: []poolWaitWant{httpEnd(429, 0, "可用账户均在冷却"), servedAt(40*s, 40*s), servedAt(40*s, 40*s)}},
		{name: "每日额度换号用完", reply: replyEvery(9*s, dailyQuotaFailure), warm: many, want: []poolWaitWant{
			httpEnd(429, 27*s, primaryQuotaReasonLimit, 0, 9*s, 18*s),
			httpEnd(429, 45*s, primaryQuotaReasonLimit, 0, 9*s, 18*s, 27*s, 36*s),
			httpEnd(429, 45*s, primaryQuotaReasonLimit, 0, 9*s, 18*s, 27*s, 36*s),
		}},
		{name: "每日额度换号在 35 秒之后用完", kinds: []poolWaitKind{poolWaitUltra}, reply: replyEvery(12*s, dailyQuotaFailure), warm: many,
			want: []poolWaitWant{httpEnd(429, 36*s, primaryQuotaReasonLimit, 0, 12*s, 24*s)}},
		{name: "限流换号用完", reply: replyEvery(8*s, bareRateFailure), warm: many, want: []poolWaitWant{
			httpEnd(429, 48*s, primaryQuotaReasonRateLimit, 0, 8*s, 16*s, 24*s, 32*s, 40*s),
			httpEnd(429, 24*s, primaryQuotaReasonRateLimit, 0, 8*s, 16*s),
			httpEnd(429, 24*s, primaryQuotaReasonRateLimit, 0, 8*s, 16*s),
		}},
		{name: "没有已启动的 Worker", kinds: []poolWaitKind{poolWaitUltra}, reply: replyEvery(3*s, dailyQuotaFailure),
			standby: []string{poolWaitA, poolWaitB}, launch: 40 * s, want: []poolWaitWant{httpEnd(429, 43*s, primaryQuotaReasonNoWarm, 40*s)}},
		{name: "租约账号发出前已冷却", reply: replyEvery(5*s, cooledFailure(23*time.Minute)), warm: many, want: []poolWaitWant{
			httpEnd(429, 15*s, primaryQuotaReasonLimit, 0, 5*s, 10*s),
			httpEnd(429, 40*s, "账户已进入冷却", 0, 5*s, 10*s, 15*s, 20*s, 25*s, 30*s, 35*s),
			httpEnd(429, 40*s, "账户已进入冷却", 0, 5*s, 10*s, 15*s, 20*s, 25*s, 30*s, 35*s),
		}},
		{name: "模型过载", reply: replyEvery(9*s, overloadedFailure), warm: many, setup: overloadGuarded, want: []poolWaitWant{
			httpEnd(503, 46400*ms, "换号用尽仍过载", 0, 9200*ms, 18600*ms, 28400*ms, 37400*ms),
			httpEnd(503, 46400*ms, "换号用尽仍过载", 0, 9200*ms, 18600*ms, 28400*ms, 37400*ms),
			httpEnd(503, 48*s, "换号用尽仍过载", 0, 9200*ms, 18600*ms, 28400*ms, 39*s),
		}},
		{name: "上游 500", reply: replyEvery(9*s, serverFailure), warm: many, want: []poolWaitWant{
			httpEnd(500, 46400*ms, "HTTP 500", 0, 9200*ms, 18600*ms, 28400*ms, 37400*ms),
			httpEnd(500, 46400*ms, "HTTP 500", 0, 9200*ms, 18600*ms, 28400*ms, 37400*ms),
			httpEnd(500, 48*s, "HTTP 500", 0, 9200*ms, 18600*ms, 28400*ms, 39*s),
		}},
		{name: "上游 400", reply: replyEvery(42*s, badRequestFailure), warm: many, want: []poolWaitWant{httpEnd(400, 42*s, "HTTP 400", 0)}},
		{name: "抗截断失败", reply: replyEvery(42*s, antiTruncationFailure), warm: many, want: []poolWaitWant{httpEnd(502, 42*s, "抗截断未能补全回复", 0)}},
		{name: "等人工验证", reply: replyOK, warm: []string{poolWaitA}, setup: verifyParked(0, poolWaitA),
			want: []poolWaitWant{httpEnd(503, 0, "验证")}},
		{name: "没有候选", reply: replyOK, warm: []string{poolWaitA}, setup: noCandidate(0, poolWaitA),
			want: []poolWaitWant{httpEnd(503, 0, "没有符合条件")}},
	})
}

// TestPoolWaitCommittedRequest 响应头已写出、还没有内容的请求：第一次尝试拖过 50 秒之后，每种结束原因要么占位继续排队、等过之后再来一轮，
// 要么（重来也没有用的）照原来的时刻在流内报错
func TestPoolWaitCommittedRequest(t *testing.T) {
	const s, ms, m = time.Second, time.Millisecond, time.Minute
	many := switchTestIDs(9)
	two := []string{poolWaitA, poolWaitB}
	// 第一次尝试在 A 上 2 分钟后才以 403 结束，之后立即成功
	first := replyFirst(2*m, forbiddenFailure)
	stayed := "继续等待 | 依据=已回 200 | 原因="
	runPoolWaitRows(t, []poolWaitRow{
		{name: "账号全部忙碌，之后空出", reply: first, warm: two, want: []poolWaitWant{servedAt(5*m, 0, 5*m)},
			setup:  func(t *testing.T, env *poolWaitEnv) { env.free(t, poolWaitB, 5*m) },
			logged: []string{"排队超过 30s，" + stayed + "账号全部忙碌 | 占位=1/3 | 最晚=14m0s"}},
		{name: "账号全部忙碌，一直没有空出", reply: first, warm: two, setup: allBusy(poolWaitB),
			want: []poolWaitWant{streamEnd(14*m, "上限 14m0s，总耗时 14m0s，第 2 次尝试，最后等待原因：账号全部忙碌", 0),
				streamEnd(14*m, "上限 14m0s，总耗时 14m0s，第 2 次尝试，最后等待原因：账号全部忙碌", 0),
				streamEnd(14*m, "上限 12m0s，总耗时 14m0s，第 2 次尝试，最后等待原因：账号全部忙碌", 0)}},
		{name: "占位按槽位数算，每账号 2 个", reply: first, warm: two, setup: func(t *testing.T, env *poolWaitEnv) {
			env.pool.SetPerAccountConcurrency(2)
			env.busy(t, poolWaitB)
			env.free(t, poolWaitB, 5*m)
		}, want: []poolWaitWant{servedAt(5*m, 0, 5*m)}, logged: []string{"占位=1/5"}},
		{name: "占位按整个号池算，这个请求失败过的账号没有冷却也算槽位", reply: failUntil(3, 20*s, serverFailure), warm: many[:5], setup: func(t *testing.T, env *poolWaitEnv) {
			env.usePlaces(t, 6)
			env.free(t, many[3], 5*m)
			env.free(t, many[4], 5*m)
		}, want: []poolWaitWant{servedAt(5*m, 0, 20200*ms, 40200*ms, 5*m), servedAt(5*m, 0, 20200*ms, 40200*ms, 5*m), servedAt(5*m, 0, 20200*ms, 40600*ms, 5*m)},
			logged: []string{"占位=7/13"}},
		{name: "没有空闲槽位，之后空出", reply: replyFirst(2*m, serverFailure), warm: []string{poolWaitA}, standby: []string{poolWaitB}, launch: 2 * s,
			setup: noSlot(5 * m), want: []poolWaitWant{servedAt(5*m+2*s, 0, 5*m+2*s)}, logged: []string{stayed + waitReasonNoSlot}},
		{name: "Worker 启动中", reply: first, warm: []string{poolWaitA}, standby: []string{poolWaitB}, launch: 60 * s, setup: startingAt(110*s, poolWaitB),
			want: []poolWaitWant{servedAt(170*s, 0, 170*s)}, logged: []string{stayed + "Worker 正在启动"}},
		{name: "出口限速", kinds: poolWaitKinds[:2], reply: first, warm: []string{poolWaitA, poolWaitB, poolWaitC}, setup: egressLimitedAt(110 * s),
			want: []poolWaitWant{servedAt(170*s, 0, 170*s)}, logged: []string{stayed + waitReasonEgress}},
		{name: "出口限速，排满出口排队上限后再来一轮", kinds: poolWaitKinds[2:], reply: first, warm: two, setup: egressLimitedAt(110 * s),
			want: []poolWaitWant{servedAt(170*s, 0, 170*s)}, logged: []string{
				"其他模型排队超过 30s，" + poolWaitEnding + " | 原因=" + waitReasonEgress, "5s 后再试（第 1/3 轮）| 原因=" + waitReasonEgress}},
		{name: "等额度试探结果", reply: first, warm: []string{poolWaitA}, standby: []string{poolWaitB}, launch: 2 * s, setup: probeBusyAt(110 * s),
			want:   []poolWaitWant{servedAt(172*s, 0, 172*s)},
			logged: []string{"5s 后再试（第 1/3 轮）| 原因=" + waitReasonQuotaProbe, poolWaitEnding + " | 原因=" + waitReasonQuotaProbe}},
		{name: "额度试探暂停中", reply: first, warm: []string{poolWaitA}, standby: []string{poolWaitB}, launch: s, setup: probePaused(110 * s),
			want:   []poolWaitWant{servedAt(231*s, 0, 231*s)},
			logged: []string{"1m50s 后再试（第 1/3 轮）| 原因=额度不足：" + aistudio.QuotaReasonProbePaused}},
		{name: "候选全部冷却，13 分 59 秒恢复", reply: first, warm: two, setup: coolFor(13*m+59*s, poolWaitB),
			want: []poolWaitWant{servedAt(13*m+59*s, 0, 13*m+59*s)}, logged: []string{"已回 200 还没有内容，11m59s 后再试（第 1/3 轮）| 原因=候选全部冷却"}},
		{name: "恢复时间一再推迟，只等恢复的轮不计数", kinds: poolWaitKinds[:1], reply: first, warm: two, setup: func(t *testing.T, env *poolWaitEnv) {
			env.cool(t, 3*m, poolWaitB)
			for minute := time.Duration(3); minute < 9; minute++ {
				timer := time.AfterFunc(minute*m-s, func() { env.cool(t, m+s, poolWaitB) })
				t.Cleanup(func() { timer.Stop() })
			}
		}, want: []poolWaitWant{servedAt(9*m, 0, 9*m)}, logged: []string{"1m0s 后再试（第 1/3 轮）", "1m0s 后再试（等恢复）| 原因=候选全部冷却"}},
		{name: "候选全部冷却，14 分 1 秒恢复", reply: first, warm: two, setup: coolFor(14*m+s, poolWaitB),
			want: []poolWaitWant{streamEnd(2*m, "可用账户均在冷却", 0)}},
		{name: "每日额度 429 之后其余候选全部冷却", reply: replyFirst(2*m, dailyQuotaFailure), warm: two, setup: coolFor(200*s, poolWaitB),
			want: []poolWaitWant{servedAt(200*s, 0, 200*s)}, logged: []string{"已回 200 还没有内容，1m20s 后再试（第 1/3 轮）| 原因=额度不足：" + primaryQuotaReasonCooling}},
		{name: "每日额度换号用完", kinds: []poolWaitKind{poolWaitUltra}, reply: failUntil(3, 20*s, dailyQuotaFailure), warm: many,
			want: []poolWaitWant{servedAt(65*s, 0, 20*s, 40*s, 65*s)}, logged: []string{"Ultra 主用模型额度不足，" + poolWaitEnding + " | 原因=" + primaryQuotaReasonLimit}},
		{name: "每日额度换号用完", kinds: []poolWaitKind{poolWaitNormal, poolWaitOther}, reply: failUntil(5, 20*s, dailyQuotaFailure), warm: many,
			want: []poolWaitWant{servedAt(105*s, 0, 20*s, 40*s, 60*s, 80*s, 105*s)}, logged: []string{"换号上限，" + poolWaitEnding}},
		{name: "限流换号用完，最多再来 3 轮", kinds: []poolWaitKind{poolWaitNormal, poolWaitOther}, reply: replyEvery(20*s, bareRateFailure), warm: switchTestIDs(20),
			want:   []poolWaitWant{streamEnd(275*s, primaryQuotaReasonRateLimit, 0, 20*s, 40*s, 65*s, 85*s, 105*s, 135*s, 155*s, 175*s, 215*s, 235*s, 255*s)},
			logged: []string{"5s 后再试（第 1/3 轮）| 原因=额度不足：" + primaryQuotaReasonRateLimit, "10s 后再试（第 2/3 轮）", "20s 后再试（第 3/3 轮）"}},
		{name: "再来一轮的占位同样按到最晚一轮为止算", kinds: []poolWaitKind{poolWaitUltra}, reply: failUntil(3, 20*s, dailyQuotaFailure),
			warm: append(switchTestIDs(3), poolWaitB), setup: func(t *testing.T, env *poolWaitEnv) {
				env.usePlaces(t, 2)
				env.free(t, poolWaitB, 90*s)
			}, want: []poolWaitWant{servedAt(90*s, 0, 20*s, 40*s, 90*s)}},
		{name: "没有已启动的 Worker", kinds: []poolWaitKind{poolWaitUltra}, reply: replyFirst(3*s, dailyQuotaFailure), standby: two, launch: 48 * s,
			want: []poolWaitWant{servedAt(99*s, 48*s, 99*s)}, logged: []string{"5s 后再试（第 1/3 轮）| 原因=额度不足：" + primaryQuotaReasonNoWarm}},
		{name: "租约账号发出前已冷却", reply: failUntil(8, 12*s, cooledFailure(30*s)), warm: many,
			want: []poolWaitWant{servedAt(101*s, 0, 12*s, 24*s, 36*s, 48*s, 60*s, 72*s, 84*s, 101*s)}, logged: []string{"原因=租约账号发出前已冷却"}},
		{name: "模型过载，再来一轮", reply: failUntil(5, 12*s, overloadedFailure), warm: many, setup: overloadGuarded, want: []poolWaitWant{
			servedAt(65600*ms, 0, 12200*ms, 24600*ms, 36600*ms, 48600*ms, 65600*ms), servedAt(65600*ms, 0, 12200*ms, 24600*ms, 36600*ms, 48600*ms, 65600*ms), servedAt(68*s, 0, 12200*ms, 24600*ms, 37400*ms, 51*s, 68*s),
		}, logged: []string{"5s 后再试（第 1/3 轮）| 原因=模型过载"}},
		{name: "模型过载，不早于刹车给出的时间", kinds: poolWaitKinds[:1], reply: failUntil(5, 12*s, overloadedFailure), warm: many, setup: func(t *testing.T, env *poolWaitEnv) {
			overloadGuarded(t, env)
			timer := time.AfterFunc(55*s, func() { env.service.overloadGuard().gate.Trip(overloadKeyOf(aistudio.PoolScopeUltra), 0) })
			t.Cleanup(func() { timer.Stop() })
		}, want: []poolWaitWant{servedAt(70*s, 0, 12200*ms, 24600*ms, 36600*ms, 48600*ms, 70*s)}},
		{name: "再来的一轮里又排到最晚一轮", kinds: poolWaitKinds[:1], reply: failUntil(4, 20*s, dailyQuotaFailure), warm: append(switchTestIDs(4), poolWaitB), setup: allBusy(poolWaitB),
			want: []poolWaitWant{streamEnd(14*m, "上限 14m0s，总耗时 14m0s，第 5 次尝试", 0, 20*s, 40*s, 65*s)}},
		{name: "模型过载只再来一轮", kinds: []poolWaitKind{poolWaitUltra}, reply: replyEvery(12*s, overloadedFailure), warm: switchTestIDs(12), setup: overloadGuarded,
			want: []poolWaitWant{streamEnd(125600*ms, "换号用尽仍过载",
				0, 12200*ms, 24600*ms, 36600*ms, 48600*ms, 65600*ms, 77600*ms, 89600*ms, 101600*ms, 113600*ms)}},
		{name: "等人工验证", reply: first, warm: two, setup: func(t *testing.T, env *poolWaitEnv) {
			verifyParked(110*s, poolWaitB)(t, env)
		}, want: []poolWaitWant{streamEnd(2*m, "验证", 0)}},
		{name: "没有候选", reply: first, warm: []string{poolWaitA}, want: []poolWaitWant{streamEnd(2*m, "HTTP 403", 0)}},
		{name: "上游 500", reply: replyEvery(12*s, serverFailure), warm: many, want: []poolWaitWant{
			streamEnd(60600*ms, "HTTP 500", 0, 12200*ms, 24600*ms, 36600*ms, 48600*ms), streamEnd(60600*ms, "HTTP 500", 0, 12200*ms, 24600*ms, 36600*ms, 48600*ms),
			streamEnd(63*s, "HTTP 500", 0, 12200*ms, 24600*ms, 37400*ms, 51*s),
		}},
		{name: "上游 400", reply: replyEvery(2*m, badRequestFailure), warm: many, want: []poolWaitWant{streamEnd(2*m, "HTTP 400", 0)}},
		{name: "抗截断失败", reply: replyEvery(2*m, antiTruncationFailure), warm: many, want: []poolWaitWant{streamEnd(2*m, "抗截断未能补全回复", 0)}},
		{name: "已经转发过事件", reply: func(poolWaitCall) (time.Duration, error) { return 2 * m, nil }, warm: two,
			setup: func(_ *testing.T, env *poolWaitEnv) { env.upstream.tail = dailyQuotaFailure },
			want:  []poolWaitWant{streamEnd(2*m, "HTTP 429", 0)}},
	})
}

// TestPoolWaitFreshCredits 新问题的抵扣不因扣住响应头而缩短：其他模型的尝试、首轮预热与候选冷却照原来延后排队截止时间，槽位在新的截止时间之前
// 空出就照常完成；响应头在这期间写出、到了截止时间仍没有槽位时占位继续排
func TestPoolWaitFreshCredits(t *testing.T) {
	const s, m = time.Second, time.Minute
	two := []string{poolWaitA, poolWaitB}
	other := []poolWaitKind{poolWaitOther}
	freeB := func(at time.Duration) func(*testing.T, *poolWaitEnv) {
		return func(t *testing.T, env *poolWaitEnv) { env.free(t, poolWaitB, at) }
	}
	rows := []poolWaitRow{
		{name: "尝试 25 秒，48 秒空出", kinds: other, reply: replyFirst(25*s, forbiddenFailure), warm: two, setup: freeB(48 * s), want: []poolWaitWant{servedAt(48*s, 0, 48*s)}},
		{name: "尝试 40 秒，47 秒空出", kinds: other, reply: replyFirst(40*s, forbiddenFailure), warm: two, setup: freeB(47 * s), want: []poolWaitWant{servedAt(47*s, 0, 47*s)}},
		{name: "尝试 44 秒，49 秒空出", kinds: other, reply: replyFirst(44*s, forbiddenFailure), warm: two, setup: freeB(49 * s), want: []poolWaitWant{servedAt(49*s, 0, 49*s)}},
		{name: "尝试 15 秒，一直没有空出", kinds: other, reply: replyFirst(15*s, forbiddenFailure), warm: two, setup: allBusy(poolWaitB),
			want: []poolWaitWant{httpEnd(429, 45*s, "最后等待原因：账号全部忙碌", 0)}},
		{name: "尝试 36 秒，5 分钟时空出", kinds: other, reply: replyFirst(36*s, forbiddenFailure), warm: two, setup: freeB(5 * m), want: []poolWaitWant{servedAt(5*m, 0, 5*m)},
			logged: []string{"排队超过 30s，继续等待 | 依据=已回 200 | 原因=账号全部忙碌"}},
		{name: "主用模型尝试 36 秒", kinds: poolWaitKinds[:2], reply: replyFirst(36*s, forbiddenFailure), warm: two, setup: freeB(40 * s),
			want: []poolWaitWant{httpEnd(429, 36*s, "最后等待原因：账号全部忙碌", 0)}},
		{name: "主用模型尝试 48 秒", kinds: poolWaitKinds[:2], reply: replyFirst(48*s, forbiddenFailure), warm: two, setup: freeB(5 * m),
			want: []poolWaitWant{httpEnd(429, 48*s, "最后等待原因：账号全部忙碌", 0)}},
		{name: "首轮预热 30 秒，48 秒空出", reply: replyOK, standby: []string{poolWaitA}, launch: s, setup: func(t *testing.T, env *poolWaitEnv) {
			// 30 秒时首轮预热的 Worker 就绪，却先被别的请求占到 48 秒
			env.service.workers.beginFirstWarm()
			timer := time.AfterFunc(30*s, func() {
				env.free(t, poolWaitA, 18*s)
				worker, _ := aistudio.NewStubWorker(poolWaitA, 0)
				account := env.service.workers.accounts[poolWaitA]
				account.mu.Lock()
				account.worker = worker
				account.mu.Unlock()
				account.warm.Store(true)
				env.service.workers.settleAllFirstWarm()
			})
			t.Cleanup(func() { timer.Stop() })
		}, want: []poolWaitWant{servedAt(48*s, 48*s)}},
		{name: "候选冷却 55 秒，200 秒空出", kinds: poolWaitKinds[1:], reply: replyOK, warm: []string{poolWaitA}, setup: func(t *testing.T, env *poolWaitEnv) {
			env.free(t, poolWaitA, 200*s)
			env.cool(t, 55*s, poolWaitA)
		}, want: []poolWaitWant{servedAt(200*s, 200*s)}},
		{name: "自己冷启动 20 秒失败，截止正好在 50 秒", reply: replyOK, standby: two, launch: 20 * s, failLaunch: []string{poolWaitA},
			setup: freeB(60 * s), want: []poolWaitWant{servedAt(80*s, 80*s)}, logged: []string{"排队超过 30s，继续等待 | 依据=已回 200"}},
	}
	runPoolWaitRows(t, rows)
}

// TestPoolWaitLimits 排队上限与 REQUEST_TIMEOUT 的边界：
//   - 配置的上限大于 45 秒的新问题到配置的上限就结束，不占位、不再来一轮；正好 45 秒的照常占位；
//   - 上限为 0 时与原先完全相同：主用模型不排队、不扣住响应头（10 秒时写出），其他模型一直排到首事件前期限；
//   - 离首事件前期限不到 1 分钟时不再等
func TestPoolWaitLimits(t *testing.T) {
	const s, m = time.Second, time.Minute
	two := []string{poolWaitA, poolWaitB}
	busyB := func(limit, timeout time.Duration) func(*testing.T, *poolWaitEnv) {
		return func(t *testing.T, env *poolWaitEnv) {
			env.busy(t, poolWaitB)
			env.setLimit(limit)
			env.service.timeout.Store(int64(timeout))
		}
	}
	runPoolWaitRows(t, []poolWaitRow{
		{name: "上限 60 秒，一直忙", reply: replyOK, warm: []string{poolWaitB}, setup: busyB(m, 15*m), want: []poolWaitWant{streamEnd(m, "上限 1m0s")}},
		{name: "上限 60 秒，尝试 2 分钟", reply: replyFirst(2*m, forbiddenFailure), warm: two, setup: busyB(m, 15*m), want: []poolWaitWant{
			streamEnd(2*m, "上限 1m0s", 0), streamEnd(2*m, "上限 1m0s", 0), streamEnd(3*m, "上限 1m0s", 0)}},
		{name: "上限 60 秒，额度换号用完", kinds: poolWaitKinds[:1], reply: replyEvery(20*s, dailyQuotaFailure), warm: switchTestIDs(9),
			setup: func(_ *testing.T, env *poolWaitEnv) { env.setLimit(m) },
			want:  []poolWaitWant{streamEnd(60*s, primaryQuotaReasonLimit, 0, 20*s, 40*s)}, logged: []string{"Ultra 主用模型额度不足，立即返回 429"}},
		{name: "上限 45 秒，尝试 2 分钟", reply: replyFirst(2*m, forbiddenFailure), warm: two, setup: busyB(45*s, 15*m),
			want: []poolWaitWant{streamEnd(14*m, "最后等待原因：账号全部忙碌", 0)}},
		{name: "主用模型不排队", kinds: poolWaitKinds[:2], reply: replyFirst(12*s, forbiddenFailure), warm: two, setup: busyB(0, 15*m),
			want: []poolWaitWant{{status: 200, headerAt: 10 * s, endAt: 12 * s, reason: "上限 0s", sends: []time.Duration{0}}}},
		{name: "其他模型不限时", kinds: poolWaitKinds[2:], reply: replyFirst(12*s, forbiddenFailure), warm: two, setup: busyB(0, 5*m),
			want: []poolWaitWant{{status: 200, headerAt: 10 * s, endAt: 5 * m, reason: "首事件前期限 5m0s 到期", sends: []time.Duration{0}}}},
		{name: "REQUEST_TIMEOUT 5 分钟", reply: replyFirst(2*m, forbiddenFailure), warm: two, setup: busyB(30*s, 5*m),
			want: []poolWaitWant{streamEnd(4*m, "最后等待原因：账号全部忙碌", 0)}},
		{name: "REQUEST_TIMEOUT 2 分钟，尝试 61 秒", kinds: poolWaitKinds[:2], reply: replyFirst(61*s, forbiddenFailure), warm: two, setup: busyB(30*s, 2*m),
			want: []poolWaitWant{streamEnd(61*s, "最后等待原因：账号全部忙碌", 0)}},
		{name: "REQUEST_TIMEOUT 40 秒", reply: replyOK, warm: []string{poolWaitB}, setup: busyB(30*s, 40*s),
			want: []poolWaitWant{httpEnd(429, 30*s, "最后等待原因：账号全部忙碌")}},
	})
}

// poolWaitPinned 把请求固定到 A（指定账号的请求）
type poolWaitPinned struct{ *trackedService }

func (service poolWaitPinned) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	request.AccountID = poolWaitA
	return service.trackedService.Generate(ctx, request)
}

// TestPoolWaitPinnedAccount 指定账号的请求只扣住响应头：结束的时刻与原先相同，响应头写出之后不占位、不再来一轮
func TestPoolWaitPinnedAccount(t *testing.T) {
	const s, m = time.Second, time.Minute
	for _, kind := range poolWaitKinds {
		t.Run("忙碌/"+kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newPoolWaitEnv(t, kind, replyOK, []string{poolWaitA, poolWaitB}, nil, 0)
				env.busy(t, poolWaitA)
				httpEnd(429, 30*s, "最后等待原因：账号全部忙碌").check(t, env, env.postTo(t, t.Context(), poolWaitPinned{env.service}, "gemini"))
			})
		})
		t.Run("尝试 2 分钟/"+kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newPoolWaitEnv(t, kind, replyEvery(2*m, cooledFailure(10*s)), []string{poolWaitA, poolWaitB}, nil, 0)
				streamEnd(2*m, "账户已进入冷却", 0).check(t, env, env.postTo(t, t.Context(), poolWaitPinned{env.service}, "gemini"))
			})
		})
	}
}

// TestPoolWaitProtocols 六种流式格式规则相同：尝试 48 秒后失败、随后号池忙时以 HTTP 429 返回，带 Retry-After 与原因头；2 分钟后才失败时占位、
// 等到槽位空出后照常交出内容。非流式请求没有先写出的响应头，与原先相同：到排队截止时间以 HTTP 429 结束
func TestPoolWaitProtocols(t *testing.T) {
	const s, m = time.Second, time.Minute
	for protocol := range poolWaitBodies {
		run := func(name string, delay time.Duration, want poolWaitWant) {
			t.Run(protocol+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					env := newPoolWaitEnv(t, poolWaitNormal, replyFirst(delay, forbiddenFailure), []string{poolWaitA, poolWaitB}, nil, 0)
					env.free(t, poolWaitB, 5*m)
					result := env.post(t, t.Context(), protocol)
					want.check(t, env, result)
					if want.served {
						return
					}
					seconds, err := strconv.Atoi(result.header.Get("Retry-After"))
					if reason := result.header.Get(api.LimitReasonHeader); err != nil || seconds < 30 || seconds > 33 || reason != api.LimitReasonLocalQueue {
						t.Fatalf("Retry-After=%q %s=%q，期望 30～33 秒与 %s", result.header.Get("Retry-After"), api.LimitReasonHeader, reason, api.LimitReasonLocalQueue)
					}
				})
			})
		}
		run("48 秒失败", 48*s, httpEnd(429, 48*s, "最后等待原因：账号全部忙碌", 0))
		if protocol == "gemini-once" {
			run("2 分钟失败", 2*m, httpEnd(429, 2*m, "最后等待原因：账号全部忙碌", 0))
		} else {
			run("2 分钟失败", 2*m, servedAt(5*m, 0, 5*m))
		}
	}
}

// TestPoolWaitPlaceLimit 占位数为到最晚一轮为止能轮到的请求数：槽位数 × 时间 ÷ 5 分钟，向上取整，限制在 2 到 100
func TestPoolWaitPlaceLimit(t *testing.T) {
	for _, test := range []struct {
		slots, back int
		span        time.Duration
		want        int
	}{
		{15, 0, 5 * time.Minute, 15}, {9, 0, 5 * time.Minute, 9}, {16, 0, 195 * time.Second, 11}, {15, 0, 13 * time.Minute, 39}, {3, 0, 195 * time.Second, 2},
		{9, 0, 195 * time.Second, 6}, {1, 0, 12 * time.Minute, 3}, {0, 0, 13 * time.Minute, 2}, {1, 0, time.Second, 2}, {60, 0, 13 * time.Minute, 100},
		{3, 0, -time.Second, 2}, {16, 8, 195 * time.Second, 19}, {0, 8, time.Minute, 8}, {0, 1, time.Minute, 2}, {1, 1, time.Second, 2}, {60, 60, 5 * time.Minute, 100},
	} {
		if got := poolWaitPlaceLimit(test.slots, test.back, test.span); got != test.want {
			t.Errorf("%d 个槽位、恢复 %d 个、%s = %d，期望 %d", test.slots, test.back, test.span, got, test.want)
		}
	}
	// 按实测放行速度：最近 2 分钟放行 served 个，照这个速度在 span 内还能放行多少个，另加重置时恢复的槽位，限制在 2 到 100
	for _, test := range []struct {
		served, back int
		span         time.Duration
		want         int
	}{
		{0, 0, 3 * time.Minute, 2}, {1, 0, time.Second, 2}, {24, 0, 195 * time.Second, 39}, {12, 0, 2 * time.Minute, 12}, {12, 3, 2 * time.Minute, 15},
		{512, 0, 4 * time.Minute, 100}, {5, 0, -time.Second, 2},
	} {
		if got := poolWaitRateLimit(test.served, test.back, test.span); got != test.want {
			t.Errorf("放行 %d 个、恢复 %d 个、%s = %d，期望 %d", test.served, test.back, test.span, got, test.want)
		}
	}
	// 放行记录只留 2 分钟之内的、最多 512 个
	var places poolWaitPlaces
	start := time.Unix(1700000000, 0)
	for index := range 600 {
		places.serve("k", start.Add(time.Duration(index)*time.Millisecond))
	}
	if got := places.recent("k", start.Add(time.Second)); got != poolWaitRateKeep {
		t.Errorf("放行记录 = %d，期望最多 %d 个", got, poolWaitRateKeep)
	}
	places.serve("k", start.Add(3*time.Minute))
	if got := places.recent("k", start.Add(3*time.Minute)); got != 1 || len(places.served["k"]) != 1 {
		t.Errorf("2 分钟之前的放行应丢掉：最近 %d 个、记着 %d 个", got, len(places.served["k"]))
	}
	// 等重置的新问题最多用恢复的槽位的三分之二
	for back, want := range map[int]int{1: 1, 2: 1, 3: 2, 6: 4, 8: 5, 60: 40, 400: 100} {
		if got := poolWaitResetLimit(back); got != want {
			t.Errorf("恢复 %d 个槽位时新问题的占位上限 = %d，期望 %d", back, got, want)
		}
	}
	// 能借的补充池 Worker 也算，主号池的忙碌数不含它们，只算一次；补充池没有生效时只算主号池
	hot := aistudio.AccountCandidateGroups{WarmReady: []string{poolWaitA}, WarmBusy: []string{poolWaitB, poolWaitC}}
	run := &extraRun{active: true, hotDone: true, mainBusy: 2, hot: hot}
	if got := run.startedCount(t.Context(), 1, 4); got != 6 {
		t.Errorf("借用生效时能用的 Worker = %d，期望 主号池空闲 1 + 忙碌 2 + 补充池 3", got)
	}
	if got := (&extraRun{hotDone: true, mainBusy: 2, hot: hot}).startedCount(t.Context(), 1, 4); got != 5 {
		t.Errorf("借用不生效时能用的 Worker = %d，期望主号池的 5", got)
	}
	if got := (*extraRun)(nil).startedCount(t.Context(), 1, 4); got != 5 {
		t.Errorf("没有补充池时能用的 Worker = %d，期望主号池的 5", got)
	}
}

// TestPoolWaitPlacesExcluded 换号时排除的账号照样算槽位，每个 Worker 只算一次：主号池的、能借的补充池 Worker（不在这个号池里的，与同时是这个号池成员的）
// 都一样；忙碌的也算，本次选号启动失败的不算，这一轮的借用状态不变
func TestPoolWaitPlacesExcluded(t *testing.T) {
	normal, lent := []string{"places-n-a@example.com", "places-n-b@example.com"}, []string{"places-pro-a@example.com", "places-pro-b@example.com", "places-pro-c@example.com"}
	env := newBorrowEnv(t, normal, nil, lent, 3, 4)
	env.cool(t, lent...)
	env.promote(t, normal...)
	env.lend(t, lent...)
	t.Cleanup(occupy(t, env.pool, normal[0]))
	t.Cleanup(occupy(t, env.pool, lent[0]))
	warm := env.manager.ReadyWarmAccountIDs()
	for _, test := range []struct {
		name     string
		scope    aistudio.PoolScope
		excluded []string
		failed   string
		want     int
	}{
		{"默认地址，借补充池", aistudio.PoolScopeNormal, slices.Concat(normal, lent), "", 5}, {"默认地址，排除一部分", aistudio.PoolScopeNormal, []string{normal[0], lent[1]}, "", 5},
		{"默认地址，启动失败的", aistudio.PoolScopeNormal, slices.Concat(normal, lent), normal[1], 4}, {"补充池成员就在这个号池里", aistudio.PoolScopePro, lent, "", 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := aistudio.ContextWithPoolScope(env.ctx, test.scope)
			ctx = withExtraPlan(ctx, env.service.newExtraPlan(ctx, test.scope, testRuntimeModel, true))
			selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent", Pool: test.scope, ExcludedAccountIDs: test.excluded}
			failed := map[string]struct{}{test.failed: {}}
			run := env.service.extraRunFor(ctx, selection, false, false, failed)
			run.begin(warm)
			before := run.startedCount(ctx, 0, 0)
			if !run.active || len(run.lendable) != len(lent) {
				t.Fatalf("借用没有生效：active=%v 能借的 %v", run.active, run.lendable)
			}
			if got := env.service.startedWithExcluded(ctx, run, selection, warm, failed); got != test.want {
				t.Fatalf("已启动的 Worker = %d，期望 %d", got, test.want)
			}
			if !slices.Equal(run.selection.ExcludedAccountIDs, test.excluded) || run.startedCount(ctx, 0, 0) != before {
				t.Fatal("不应改动这一轮的借用状态")
			}
		})
	}
	selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent", Pool: aistudio.PoolScopeNormal, ExcludedAccountIDs: normal}
	if got := env.service.startedWithExcluded(env.ctx, nil, selection, warm, nil); got != 2 {
		t.Fatalf("不借用时已启动的 Worker = %d，期望主号池的 2", got)
	}
}

// TestPoolWaitPlacesFull 占位有上限：5 个响应头已写出的请求同时失败，只剩 1 个忙碌的槽位、到最晚一轮还有 12 分钟，占位 3 个：3 个继续排队、
// 等到槽位，其余 2 个照原来在流内结束，那一行写明占位已满。占位按号池与模型分别计：别的模型的请求不受影响
func TestPoolWaitPlacesFull(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const m = time.Minute
		ids := switchTestIDs(5)
		env := newPoolWaitEnv(t, poolWaitNormal, func(call poolWaitCall) (time.Duration, error) {
			if call.index < len(ids) {
				return 2 * m, dailyQuotaFailure()
			}
			return 0, nil
		}, append(slices.Clone(ids), poolWaitB), nil, 0)
		env.free(t, poolWaitB, 5*m)
		// 五个账号在请求进行中就对这个模型冷却：失败时能算作槽位的只有 B
		timer := time.AfterFunc(m, func() { env.cool(t, 3*time.Hour, ids...) })
		defer timer.Stop()
		results := make(chan poolWaitResult, len(ids))
		for range ids {
			go func() { results <- env.postTo(t, t.Context(), env.service, "gemini") }()
		}
		served, refused := 0, 0
		for range ids {
			result := <-results
			switch {
			case result.served() && result.headerAt == poolWaitHeaderMax && result.endAt >= 5*m && result.endAt < 5*m+time.Second:
				served++
			case result.status == http.StatusOK && result.headerAt == poolWaitHeaderMax && result.endAt == 2*m && result.entry.Status == http.StatusTooManyRequests:
				refused++
			default:
				t.Errorf("status=%d 响应头=%s 结束=%s 错误=%q", result.status, result.headerAt, result.endAt, result.entry.Error)
			}
		}
		if served != 3 || refused != 2 {
			t.Fatalf("等到槽位 %d 个、在流内结束 %d 个，期望 3 个与 2 个", served, refused)
		}
		expectProgress(t, env.service, "| 占位=1/3 |", "| 占位=2/3 |", "| 占位=3/3 | 最晚=14m0s")
		if !progressLoggedAll(env.service, "主用模型排队超过 30s，立即返回 429", "| 占位=3/3") {
			t.Fatal("占位已满时排队超限一行应写明占位")
		}
		env.expectSettled(t)
	})
	// 以候选全部冷却结束、要再来一轮的同样要占位：没有没冷却的槽位时占位 2 个
	synctest.Test(t, func(t *testing.T) {
		const m = time.Minute
		ids := switchTestIDs(5)
		env := newPoolWaitEnv(t, poolWaitNormal, func(call poolWaitCall) (time.Duration, error) {
			if call.index < len(ids) {
				return 2 * m, dailyQuotaFailure()
			}
			return 0, nil
		}, append(slices.Clone(ids), poolWaitB), nil, 0)
		env.cool(t, 4*m, poolWaitB)
		timer := time.AfterFunc(m, func() { env.cool(t, 3*time.Hour, ids...) })
		defer timer.Stop()
		results := make(chan poolWaitResult, len(ids))
		for range ids {
			go func() { results <- env.postTo(t, t.Context(), env.service, "gemini") }()
		}
		served, refused := 0, 0
		for range ids {
			switch result := <-results; {
			case result.served() && result.endAt >= 4*m:
				served++
			case result.status == http.StatusOK && result.endAt == 2*m && result.entry.Status == http.StatusTooManyRequests:
				refused++
			}
		}
		if served != 2 || refused != 3 {
			t.Fatalf("等到恢复 %d 个、在流内结束 %d 个，期望 2 个与 3 个", served, refused)
		}
		expectProgress(t, env.service, "已回 200 还没有内容，占位已满，不再试 | 原因=额度不足："+primaryQuotaReasonCooling+" | 占位=2/2")
		env.expectSettled(t)
	})
	keyOf := func(scope aistudio.PoolScope, model string) string {
		service := &trackedService{}
		ctx, _ := service.withPoolWait(aistudio.ContextWithPoolScope(t.Context(), scope), t.Context(), aistudio.GenerateRequest{Model: model})
		return poolWaitFrom(ctx).key
	}
	if key := keyOf(aistudio.PoolScopeUltra, "models/Model-A"); key != keyOf(aistudio.PoolScopeUltra, "model-a") ||
		key == keyOf(aistudio.PoolScopeUltra, "model-b") || key == keyOf(aistudio.PoolScopeNormal, "model-a") {
		t.Fatal("占位应按号池与模型分别计")
	}
	var places poolWaitPlaces
	if used, ok := places.take("a", 1, false); !ok || used != 1 {
		t.Fatalf("取第一个占位 = %d %v", used, ok)
	}
	if used, ok := places.take("a", 1, false); ok || used != 1 {
		t.Fatalf("占位已满时 = %d %v", used, ok)
	}
	if used, ok := places.take("a", 1, true); !ok || used != 2 {
		t.Fatalf("持有过占位的请求重新取时不看上限 = %d %v", used, ok)
	}
	places.release("a")
	if used, ok := places.take("b", 1, false); !ok || used != 1 {
		t.Fatalf("另一个键 = %d %v，期望各自计数", used, ok)
	}
	places.release("a")
	places.release("b")
	if len(places.used) != 0 {
		t.Fatalf("归还之后还有 %d 个键", len(places.used))
	}
}

// TestPoolWaitCancel 占位排队与等待再来一轮期间客户端断开：立即按取消结束（499），占位归还、不留下等待者，也不再发往上游
func TestPoolWaitCancel(t *testing.T) {
	const m = time.Minute
	for _, test := range []struct {
		name  string
		setup func(*testing.T, *poolWaitEnv)
	}{
		{"占位排队", allBusy(poolWaitB)}, {"等待再来一轮", coolFor(10*m, poolWaitB)},
	} {
		for _, kind := range poolWaitKinds {
			t.Run(test.name+"/"+kind.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					env := newPoolWaitEnv(t, kind, replyFirst(2*m, forbiddenFailure), []string{poolWaitA, poolWaitB}, nil, 0)
					test.setup(t, env)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					timer := time.AfterFunc(3*m, cancel)
					defer timer.Stop()
					result := env.post(t, ctx, "gemini")
					if result.endAt != 3*m || result.entry.Status != 499 {
						t.Fatalf("结束=%s 访问日志 status=%d error=%q，期望断开时立即按 499 结束", result.endAt, result.entry.Status, result.entry.Error)
					}
					env.expectSettled(t)
					if sends := env.upstream.times(); len(sends) != 1 {
						t.Fatalf("断开之后仍发往上游：%v", sends)
					}
					env.expectSettled(t)
				})
			})
		}
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeoutCause(t.Context(), m, nil)
		defer cancel()
		startedAt := time.Now()
		hold := aistudio.NewStreamStartHold()
		hold.SetSchedule(startedAt, 0)
		err := (&poolWait{hold: hold}).pause(ctx, startedAt.Add(8*m), &aistudio.AllCoolingError{ModelID: testRuntimeModel, Until: startedAt.Add(8 * m)})
		if time.Since(startedAt) != m || !errors.Is(err, context.DeadlineExceeded) ||
			!strings.HasPrefix(err.Error(), "已回 200，等待再试 1m0s 后请求结束（上一轮：模型 test-model 的可用账户均在冷却") {
			t.Fatalf("用时 %s err=%v，期望请求结束时立即返回、写明上一轮的原因", time.Since(startedAt), err)
		}
		if err := (&poolWait{}).pause(t.Context(), time.Now().Add(m), nil); err != nil || time.Since(startedAt) != 2*m {
			t.Fatalf("用时 %s err=%v，期望等到下一轮的时刻", time.Since(startedAt), err)
		}
	})
}

// TestPoolWaitPanic 持有占位时 panic（再来一轮的选号里）：请求按 500 结束，占位照样归还
func TestPoolWaitPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const s, m = time.Second, time.Minute
		env := newPoolWaitEnv(t, poolWaitNormal, replyFirst(2*m, forbiddenFailure), []string{poolWaitA, poolWaitB}, nil, 0)
		env.cool(t, 200*s, poolWaitB)
		hook := func(aistudio.AccountSelection) error {
			if env.service.waitPlaces.used != nil {
				panic("测试：选号里 panic")
			}
			return nil
		}
		selectionFailureHook.Store(&hook)
		t.Cleanup(func() { selectionFailureHook.Store(nil) })
		streamEnd(200*s, "panic", 0).check(t, env, env.post(t, t.Context(), "gemini"))
	})
}

// TestPoolWaitKeepsOrder 再来一轮沿用请求的到达序号：后来的请求在它等待期间先排进队列，空出的槽位仍先给它
func TestPoolWaitKeepsOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const s, m = time.Second, time.Minute
		env := newPoolWaitEnv(t, poolWaitNormal, replyFirst(2*m, dailyQuotaFailure), []string{poolWaitA, poolWaitB}, nil, 0)
		// B 冷却到 200 秒、又被别的请求占到 210.5 秒（与每秒一次的复查错开）：先到的请求 2 分钟时以其余候选全部冷却结束，200 秒时再来一轮
		env.free(t, poolWaitB, 210500*time.Millisecond)
		env.cool(t, 200*s, poolWaitB)
		second := make(chan poolWaitResult, 1)
		timer := time.AfterFunc(195*s, func() { second <- env.postTo(t, t.Context(), env.service, "chat") })
		defer timer.Stop()
		result := env.post(t, t.Context(), "gemini")
		if other := <-second; !other.served() || !result.served() || result.endAt != 210500*time.Millisecond {
			t.Fatalf("先到的请求 结束=%s 错误=%q，后到的 错误=%q", result.endAt, result.entry.Error, other.entry.Error)
		}
		env.upstream.mu.Lock()
		defer env.upstream.mu.Unlock()
		if calls := env.upstream.calls; len(calls) != 3 || calls[1].id != calls[0].id || !strings.HasPrefix(calls[2].id, "chatcmpl_") {
			t.Fatalf("发送 = %+v，期望槽位先给先到的请求", calls)
		}
	})
}

// TestPoolWaitSettlesBeforePause 一轮以没有证据的原因结束、等着再来一轮时，模型过载的试探票与额度试探的名额先放开：等待期间别的请求照常放行，
// 不被挡到它再来一轮
func TestPoolWaitSettlesBeforePause(t *testing.T) {
	const s, m = time.Second, time.Minute
	run := func(t *testing.T, env *poolWaitEnv, at time.Duration, within time.Duration) {
		first := make(chan poolWaitResult, 1)
		env.upstream.mu.Lock()
		env.upstream.startedAt = time.Now()
		env.upstream.mu.Unlock()
		go func() { first <- env.postTo(t, t.Context(), env.service, "gemini") }()
		time.Sleep(at)
		if result := env.postTo(t, t.Context(), env.service, "gemini"); !result.served() || result.endAt != within {
			t.Errorf("等待期间的请求 status=%d 结束=%s 错误=%q，期望 %s 完成", result.status, result.endAt, result.entry.Error, within)
		}
		if result := <-first; !result.served() || result.endAt <= at+within {
			t.Errorf("再来一轮的请求 结束=%s 错误=%q，期望在那之后完成", result.endAt, result.entry.Error)
		}
		env.expectSettled(t)
	}
	t.Run("模型过载的试探票", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// 第一轮 55 秒后结束、60 秒时再来；刹车 40 秒时成立、55 秒到期，第二轮领到试探票、立即以没有过载证据的原因结束，等到 70 秒
			env := newPoolWaitEnv(t, poolWaitNormal, func(call poolWaitCall) (time.Duration, error) {
				switch call.index {
				case 0:
					return 55 * s, cooledFailure(s)()
				case 1:
					return 0, cooledFailure(s)()
				}
				return 0, nil
			}, []string{poolWaitA}, nil, 0)
			overloadGuarded(t, env)
			timer := time.AfterFunc(40*s, func() { env.service.overloadGuard().gate.Trip(overloadKeyOf(aistudio.PoolScopeNormal), 0) })
			defer timer.Stop()
			run(t, env, 62*s, 0)
			expectProgress(t, env.service, "本请求作为模型过载试探发送")
		})
	})
	t.Run("额度试探的名额", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// 第一轮先在热的 A 上 55 秒，再领名额冷启动 B，立即以没有额度证据的原因结束，等到 61 秒；期间 A、B 对这个模型冷却，C 才可用、要冷启动
			env := newPoolWaitEnv(t, poolWaitNormal, func(call poolWaitCall) (time.Duration, error) {
				switch call.index {
				case 0:
					return 55 * s, cooledFailure(s)()
				case 1:
					return 0, cooledFailure(s)()
				}
				return 0, nil
			}, []string{poolWaitA}, []string{poolWaitB, poolWaitC}, s)
			guard, key := env.probeKey()
			guard.observeDaily(key)
			noCandidate(0, poolWaitC)(t, env)
			timer := time.AfterFunc(57*s, func() {
				env.cool(t, 3*m, poolWaitA, poolWaitB)
				if _, _, err := env.pool.SetEnabled(poolWaitC, true); err != nil {
					t.Error(err)
				}
			})
			defer timer.Stop()
			run(t, env, 58*s, s)
		})
	})
}

// poolWaitFallbackEnv 建立改用测试的环境：Ultra 主用模型 fallbackSource 与它的改用目标 fallbackTarget 都在列表里
func poolWaitFallbackEnv(t *testing.T, reply func(poolWaitCall) (time.Duration, error), warm ...string) *poolWaitEnv {
	t.Helper()
	env := newPoolWaitEnv(t, poolWaitUltra, reply, warm, nil, 0)
	env.model = fallbackSource
	for _, accountID := range warm {
		if err := env.pool.SetCatalog(accountID, aistudio.BenefitTierUltra, fallbackCatalog()); err != nil {
			t.Fatal(err)
		}
	}
	env.service.replaceModelSnapshot(fallbackCatalog())
	setUltraPrimaryModels(env.service, []string{fallbackSource, fallbackTarget}, poolWaitLimit)
	env.service.setModelFallbacks(fallbackSource+"="+fallbackTarget, config.ModelFallbackScopeUltra)
	return env
}

// count 返回发往 model 的次数
func (upstream *poolWaitUpstream) count(model string) int {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	count := 0
	for _, call := range upstream.calls {
		if call.model == model {
			count++
		}
	}
	return count
}

// TestPoolWaitFallbackOnce 每个客户端请求最多按 MODEL_FALLBACKS 走一次：目标在目录里却返回 404 或 403 时，源模型之后再来的各轮不再交给它，
// 目标的调用次数与没有再来一轮时相同（每个账号一次）；再来的是源模型，它交出的思考签名不记成目标模型签发的
func TestPoolWaitFallbackOnce(t *testing.T) {
	const s, m = time.Second, time.Minute
	notFound := func() error {
		return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusNotFound, Code: 5, Message: "Requested entity was not found."}
	}
	for name, failure := range map[string]func() error{"404": notFound, "403": forbiddenFailure} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				source := 0
				env := poolWaitFallbackEnv(t, func(call poolWaitCall) (time.Duration, error) {
					if call.model == fallbackTarget {
						return 0, failure()
					}
					source++
					if source <= 6 {
						return 20 * s, dailyQuotaFailure()
					}
					return 0, nil
				}, switchTestIDs(8)...)
				env.upstream.signature = "c2lnbmF0dXJlLW9mLXNvdXJjZQ=="
				result := env.post(t, t.Context(), "gemini")
				if !result.served() || result.headerAt != poolWaitHeaderMax {
					t.Fatalf("status=%d 响应头=%s 结束=%s 错误=%q，期望第三轮由源模型完成", result.status, result.headerAt, result.endAt, result.entry.Error)
				}
				if targets := env.upstream.count(fallbackTarget); targets != 5 || source != 7 {
					t.Fatalf("目标模型 %d 次、源模型 %d 次，期望目标只在第一轮之后走一遍（连续失败上限 5 次）、源模型 7 次", targets, source)
				}
				if issuer := env.service.fallbackSignatures.issuer(env.upstream.signature); issuer != "" {
					t.Fatalf("源模型的思考签名记成了 %s 签发的", issuer)
				}
				if !progressLoggedAll(env.service, "Ultra 主用模型额度不足，"+modelFallbackEnding) || !progressLoggedAll(env.service, "Ultra 主用模型额度不足，"+poolWaitEnding) {
					t.Fatal("第一轮的结尾应写交给 MODEL_FALLBACKS，之后的应写可能稍后再试")
				}
				env.expectSettled(t)
			})
		})
	}
	t.Run("目标没有可用账号", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// 源模型每次 20 秒后遇到每日额度 429：第一轮之后改用的目标模型一次都没发出去，这一轮照样算发往过上游，之后最多再来 3 轮
			ids := switchTestIDs(20)
			env := poolWaitFallbackEnv(t, replyEvery(20*s, dailyQuotaFailure), ids...)
			for _, id := range ids {
				coolModelFor(t, env.pool, id, fallbackTarget, 3*time.Hour)
			}
			streamEnd(275*s, primaryQuotaReasonLimit, 0, 20*s, 40*s, 65*s, 85*s, 105*s, 135*s, 155*s, 175*s, 215*s, 235*s, 255*s).
				check(t, env, env.post(t, t.Context(), "gemini"))
			expectProgress(t, env.service, "5s 后再试（第 1/3 轮）", "10s 后再试（第 2/3 轮）", "20s 后再试（第 3/3 轮）")
		})
	})
	t.Run("改用成功", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// 源模型候选全部冷却、立即改用：目标模型的运行照它自己的等待写出响应头（35 秒），不带着源模型的扣住
			env := poolWaitFallbackEnv(t, func(poolWaitCall) (time.Duration, error) { return 40 * s, nil }, poolWaitA)
			env.cool(t, 3*time.Hour, poolWaitA)
			want := servedAt(40*s, 0)
			want.headerAt = 35 * s
			want.check(t, env, env.post(t, t.Context(), "gemini"))
		})
	})
	t.Run("占位不带进目标模型的运行", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := poolWaitFallbackEnv(t, func(call poolWaitCall) (time.Duration, error) {
				if call.model == fallbackSource {
					return 2 * m, forbiddenFailure()
				}
				return m, nil
			}, poolWaitA, poolWaitB)
			// B 忙到 3 分钟、那时对源模型进入冷却：请求从 2 分钟起占位排队，3 分钟时以候选全部冷却结束、改用目标模型
			release := holdLease(t, env.pool, poolWaitB)
			timer := time.AfterFunc(3*m, func() {
				env.cool(t, 3*time.Hour, poolWaitB)
				release()
			})
			defer timer.Stop()
			check := time.AfterFunc(3*m+30*s, func() {
				env.service.waitPlaces.mu.Lock()
				defer env.service.waitPlaces.mu.Unlock()
				if len(env.service.waitPlaces.used) != 0 {
					t.Error("目标模型的运行期间源模型的占位应已归还")
				}
			})
			defer check.Stop()
			servedAt(4*m, 0, 3*m).check(t, env, env.post(t, t.Context(), "gemini"))
		})
	})
}

// TestPoolWaitAgainAt 再来一轮的时刻：恢复时间已过时至少等 1 秒，另加 0 到 500 毫秒的随机延后；抗截断失败与等人工验证的冷却不再来，
// 即使错误链上有会恢复的冷却
func TestPoolWaitAgainAt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := aistudio.NewStreamStartHold()
		hold.SetSchedule(time.Now(), 0)
		// 默认的随机延后上限为 0.5 秒；等每日额度重置的另见 TestPoolWaitResetJitter
		jitter := time.Duration(0)
		newWait := func() *poolWait {
			return &poolWait{service: &trackedService{waitJitter: func(spread time.Duration) time.Duration { return min(jitter, spread) }}, hold: hold, attached: true, startedAt: time.Now(), lastTurn: time.Now().Add(14 * time.Minute), note: func(string) {}}
		}
		now := time.Now()
		past := &aistudio.AllCoolingError{Until: now.Add(-time.Second)}
		if at, ok := newWait().again(past); !ok || at.Sub(now) != time.Second {
			t.Fatalf("恢复时间已过：%s 后 %v，期望 1 秒后", at.Sub(now), ok)
		}
		jitter = 300 * time.Millisecond
		if at, ok := newWait().again(past); !ok || at.Sub(now) != 1300*time.Millisecond {
			t.Fatalf("随机延后：%s 后 %v，期望 1.3 秒后", at.Sub(now), ok)
		}
		// 已经再来过 3 轮：发往过上游的不再来，一次都没发出去、只是等恢复的照常
		spent := newWait()
		spent.rounds, spent.sent = poolWaitRounds, true
		if _, ok := spent.again(past); ok {
			t.Fatal("发往过上游的一轮最多再来 3 轮")
		}
		spent.sent = false
		if _, ok := spent.again(past); !ok || spent.rounds != poolWaitRounds {
			t.Fatalf("只等恢复的一轮不受轮数限制（ok=%v rounds=%d）", ok, spent.rounds)
		}
		// 每一轮分别看取没取得过租约：取得过的来了一轮之后重新算
		counted := newWait()
		for index, want := range []int{1, 1, 2} {
			if index != 1 {
				counted.leased()
			}
			if _, ok := counted.again(past); !ok || counted.rounds != want || counted.sent {
				t.Fatalf("第 %d 次：ok=%v 轮数=%d sent=%v，期望轮数 %d", index+1, ok, counted.rounds, counted.sent, want)
			}
		}
		// 排满出口排队上限、一次都没发出去的接着排；等额度试探结果的到了排队上限就不再等，照常退避
		jitter = 0
		for reason, delay := range map[string]time.Duration{waitReasonEgress: time.Second, waitReasonResidentExhausted: time.Second, waitReasonQuotaProbe: 5 * time.Second} {
			for _, sent := range []bool{false, true} {
				if sent {
					delay = 5 * time.Second
				}
				pw := newWait()
				pw.sent = sent
				if at, ok := pw.again(&aistudio.CapacityBusyError{Reason: reason}); !ok || at.Sub(now) != delay {
					t.Errorf("以%s结束（发往过上游=%v）：%s 后 %v，期望 %s 后再来一轮", reason, sent, at.Sub(now), ok, delay)
				}
			}
		}
		for name, err := range map[string]error{
			"抗截断失败":     antiTruncationFailure(),
			"等人工验证":     &aistudio.AllCoolingError{Until: now, Parked: true},
			"租约账号等人工验证": &aistudio.AccountCoolingDownError{Until: now, Reason: aistudio.ModelVerifyRequiredReason},
			"号池繁忙":      &aistudio.CapacityBusyError{Reason: "账号全部忙碌"},
			"没有错误":      nil,
		} {
			if at, ok := newWait().again(err); ok {
				t.Errorf("%s 不应再来一轮（%s 后）", name, at.Sub(now))
			}
		}
		for range 200 {
			if delay := (&trackedService{}).poolWaitJitterDelay(poolWaitJitter); delay < 0 || delay >= poolWaitJitter {
				t.Fatalf("随机延后 = %s", delay)
			}
		}
	})
}

// localRejects 返回状态里最近一分钟的本地 429 数
func (env *poolWaitEnv) localRejects() int {
	count := 0
	for _, entry := range env.service.egress.status() {
		count += entry.LocalRejects1m
	}
	return count
}

// TestPoolWaitLocalRejects 状态里的“本地限速拒绝”只计真正以出口限速或出口限流结束的请求，每个请求一次：再来一轮、之后完成的不计
func TestPoolWaitLocalRejects(t *testing.T) {
	const s, m = time.Second, time.Minute
	limited := func(_ *testing.T, env *poolWaitEnv) {
		forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s)})
	}
	rejects := func(want int) func(*testing.T, *poolWaitEnv) {
		return func(t *testing.T, env *poolWaitEnv) {
			if got := env.localRejects(); got != want {
				t.Fatalf("本地限速拒绝 = %d，期望 %d", got, want)
			}
		}
	}
	two := []string{poolWaitA, poolWaitB}
	runPoolWaitRows(t, []poolWaitRow{
		{name: "新问题，出口限速", reply: replyOK, warm: []string{poolWaitA, poolWaitC}, setup: egressLimitedAt(0), after: rejects(1),
			want: []poolWaitWant{httpEnd(429, 30*s, "出口限速：")}},
		{name: "新问题，出口限流", kinds: poolWaitKinds[1:], reply: replyEvery(s, bareRateFailure), warm: switchTestIDs(9), setup: limited, after: rejects(1),
			want: []poolWaitWant{httpEnd(429, 3*s, "上游限流：", 0, s, 2*s)}},
		{name: "已回 200，出口限速，再来一轮后完成", kinds: poolWaitKinds[2:], reply: replyFirst(2*m, forbiddenFailure), warm: two, setup: egressLimitedAt(110 * s),
			after: rejects(0), want: []poolWaitWant{servedAt(170*s, 0, 170*s)}},
		{name: "已回 200，出口限流，再来一轮后完成", kinds: poolWaitKinds[1:], reply: failUntil(3, 20*s, bareRateFailure), warm: switchTestIDs(9), setup: limited,
			after: rejects(0), want: []poolWaitWant{servedAt(65*s, 0, 20*s, 40*s, 65*s)}},
		{name: "已回 200，两轮都以出口限速结束", kinds: poolWaitKinds[2:], reply: replyFirst(m, forbiddenFailure), warm: append(two, poolWaitC), setup: func(t *testing.T, env *poolWaitEnv) {
			// 每分钟一个令牌，下一个在 115 秒、到 105 秒时又推迟到 175 秒：第一轮 90 秒时排满，第二轮从 95 秒排到 125 秒，那时已过最晚一轮（2 分钟）
			env.service.timeout.Store(int64(3 * m))
			env.limitEgress(t, 55*s)
			env.delayEgress(t, 105*s, poolWaitC)
		}, after: rejects(1), want: []poolWaitWant{streamEnd(125*s, "出口限速：", 0)}},
	})
	synctest.Test(t, func(t *testing.T) {
		env := newPoolWaitEnv(t, poolWaitOther, replyOK, two, nil, 0)
		env.service.egress = newEgressGuard(env.pool, env.service.requests)
		pw := &poolWait{service: env.service}
		// 之后取得过租约的（Build 试探等另一次选号以它结束）不计，计过的不再计；没有等待状态的选号当场计入
		env.service.noteLocalReject(pw, "", time.Now())
		pw.leased()
		pw.countLocalReject()
		rejects(0)(t, env)
		env.service.noteLocalReject(pw, "", time.Now())
		rejects(0)(t, env)
		pw.countLocalReject()
		pw.countLocalReject()
		rejects(1)(t, env)
		env.service.noteLocalReject(nil, "", time.Now())
		(*poolWait)(nil).countLocalReject()
		rejects(2)(t, env)
	})
	synctest.Test(t, func(t *testing.T) {
		// 第一轮 150 秒时以出口限速结束，等着再来一轮时客户端断开：没有返回 429
		env := newPoolWaitEnv(t, poolWaitOther, replyFirst(2*m, forbiddenFailure), two, nil, 0)
		env.limitEgress(t, 110*s)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		timer := time.AfterFunc(152*s, cancel)
		defer timer.Stop()
		if result := env.post(t, ctx, "gemini"); result.endAt != 152*s || result.entry.Status != 499 {
			t.Fatalf("结束=%s 访问日志 status=%d", result.endAt, result.entry.Status)
		}
		rejects(0)(t, env)
	})
}

// TestPoolWaitMessages 响应头已写出、可能再来一轮时各句结尾写“结束这次选号，可能稍后再试”；等人工验证的不会再来，照写立即返回 503；
// 出口限流不交给 MODEL_FALLBACKS，之后可能再来一轮时同样写它；占位等到最晚一轮的排队超限写实际用的上限
func TestPoolWaitMessages(t *testing.T) {
	until := time.Now().Add(time.Minute)
	for name, message := range map[string]string{
		"额度不足":   primaryQuotaMessage(&aistudio.PrimaryQuotaError{Reason: primaryQuotaReasonLimit, Until: until}, quotaEndRerun),
		"换号上限":   primaryQuotaMessage(&aistudio.PrimaryQuotaError{Kind: aistudio.QuotaFailSwitchLimit, Reason: primaryQuotaReasonLimit, Until: until}, quotaEndRerun),
		"出口限流":   primaryQuotaMessage(&aistudio.PrimaryQuotaError{Kind: aistudio.QuotaFailEgress, Reason: aistudio.QuotaReasonEgress, Until: until}, quotaEndRerun),
		"全部冷却":   primaryAllCoolingMessage(&aistudio.AllCoolingError{Until: until}, quotaEndRerun),
		"试探暂停":   quotaProbePausedMessage(&aistudio.PrimaryQuotaError{Kind: aistudio.QuotaFailProbePause, Until: until}, quotaProbeDecision{}, quotaEndRerun),
		"等待试探结果": quotaProbeQueueMessage(&aistudio.CapacityBusyError{Reason: waitReasonQuotaProbe, Limit: time.Second}, &leaseWaitBudget{}, quotaEndRerun),
	} {
		if !strings.Contains(message, "，"+poolWaitEnding+" | ") || strings.Contains(message, "立即返回") {
			t.Errorf("%s = %q", name, message)
		}
	}
	if message := primaryAllCoolingMessage(&aistudio.AllCoolingError{Parked: true}, quotaEndRerun); !strings.HasSuffix(message, "立即返回 503") {
		t.Errorf("等人工验证 = %q", message)
	}
	synctest.Test(t, func(t *testing.T) {
		hold := aistudio.NewStreamStartHold()
		hold.SetSchedule(time.Now(), poolWaitHeaderMax)
		pw := &poolWait{service: &trackedService{}, hold: hold, startedAt: time.Now(), lastTurn: time.Now().Add(14 * time.Minute), note: func(string) {}}
		budget := pw.requestBudget(func() *leaseWaitBudget {
			return &leaseWaitBudget{limit: poolWaitLimit, startedAt: time.Now(), other: true, cooling: 10 * time.Second}
		})
		pw.attach(budget)
		tracker := &primaryQuotaTracker{pw: pw, fallback: true}
		if tracker.ending() != quotaEndFallback || tracker.endingFor(false) != quotaEndReturn {
			t.Fatal("响应头还没写出时应照原来的口径")
		}
		time.Sleep(poolWaitHeaderMax - time.Nanosecond)
		if pw.committed() || pw.stay("账号全部忙碌") {
			t.Fatal("还没到总上限时不应当成响应头已写出")
		}
		time.Sleep(time.Nanosecond)
		if !pw.committed() || tracker.ending() != quotaEndFallback || tracker.endingFor(false) != quotaEndRerun {
			t.Fatal("到了总上限（这一刻就要写出响应头）应按已写出处理")
		}
		if tracker.resume = true; tracker.endingFor(false) != quotaEndResume {
			t.Fatal("带着续写状态时优先")
		}
		if pw.stay(waitReasonQuotaProbe) || !pw.stay("账号全部忙碌") || pw.stay("账号全部忙碌") {
			t.Fatal("等额度试探结果不占位，其余原因占一次")
		}
		if want := time.Now().Add(14*time.Minute - poolWaitHeaderMax); !budget.deadline().Equal(want) {
			t.Fatalf("占位后的截止时间 = %s，期望最晚一轮 %s", budget.deadline(), want)
		}
		time.Sleep(time.Until(budget.deadline()))
		var busy *aistudio.CapacityBusyError
		if err := budget.exhausted("账号全部忙碌"); !errors.As(err, &busy) || busy.Limit != 13*time.Minute+50*time.Second || busy.Waited != busy.Limit ||
			busy.Elapsed != 14*time.Minute || time.Until(busy.Until) != poolWaitLimit {
			t.Fatalf("排队超限 = %+v，期望上限为实际用的 13m50s（去掉冷却等待）、建议重试仍按配置的 30s", busy)
		}
		if later := pw.lastTurn.Add(time.Minute); !pw.bound(later).Equal(later) {
			t.Fatal("占位不缩短原来的截止时间")
		}
		if _, again := pw.again(busy); again || pw.stay("账号全部忙碌") {
			t.Fatal("到了最晚一轮之后不再等")
		}
		pw.release()
		pw.release()
		if len(pw.service.waitPlaces.used) != 0 || budget.expired() != true {
			t.Fatal("归还占位可以重复调用，之后回到原来的截止时间")
		}
	})
}
