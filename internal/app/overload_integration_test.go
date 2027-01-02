package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 模型过载快速失败与刹车的请求路径集成测试（规格第 5、6 节）：真实的 PooledService、Client、app 层与 API 层（api.NewHandler），只把浏览器发送
// 换成假上游（overloadTransport）；判定用小常量（overloadIntegrationParams：5 个样本、没有成熟延迟、Wilson z 取 0.5），两项设置经
// setOverloadSettings 注入

// overloadUpstreamMessage 为上游过载的原文（现网 high demand 文案）
const overloadUpstreamMessage = "This model is currently experiencing high demand. Spikes in demand are usually temporary. Please try again later."

// overloadReply 为假上游一次发送的结果
type overloadReply uint8

const (
	// overloadReplyHeader 为响应头 503、错误体 [14,…]
	overloadReplyHeader overloadReply = iota
	// overloadReplyTrailer 为 HTTP 200、流尾 [14,…]
	overloadReplyTrailer
	// overloadReplySuccess 为正常回复
	overloadReplySuccess
	// overloadReplyBare 为裸限流 429（没有额度信息）
	overloadReplyBare
	// overloadReplyPartialTrailer 为 HTTP 200、先交出正文 "first"、再以流尾 [14,…] 结束（非流式交出前扣住的测试用，见 reply_hold_app_test.go）
	overloadReplyPartialTrailer
)

// overloadSend 为假上游收到的一次发送：model 为请求的模型（去掉 models/）
type overloadSend struct {
	at      time.Time
	account string
	request string
	model   string
}

// overloadTransport 为假的受保护上游：每次发送先等 latency（模拟上游多久才回响应头），再按 reply 返回（为 nil 时一律响应头 503 [14,…]）；
// index 为全部发送的序号（从 1 起）
type overloadTransport struct {
	mu      sync.Mutex
	latency time.Duration
	reply   func(send overloadSend, index int) overloadReply
	sends   []overloadSend
	// block 不为 nil 时每次发送先等它关闭（或这次发送的 ctx 结束）；delay 不为 nil 时按发送序号给出等待（代替 latency）
	block chan struct{}
	delay func(index int) time.Duration
}

func (transport *overloadTransport) DoProtected(ctx context.Context, request aistudio.GenerateRequest, _ aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
	if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
		lease.RecordGenerationSent()
	}
	transport.mu.Lock()
	send := overloadSend{at: time.Now(), account: request.AccountID, request: request.ID, model: strings.TrimPrefix(request.Model, "models/")}
	transport.sends = append(transport.sends, send)
	index := len(transport.sends)
	latency, reply, block := transport.latency, transport.reply, transport.block
	if transport.delay != nil {
		latency = transport.delay(index)
	}
	transport.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if latency > 0 {
		timer := time.NewTimer(latency)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	kind := overloadReplyHeader
	if reply != nil {
		kind = reply(send, index)
	}
	switch kind {
	case overloadReplyTrailer:
		return playgroundResponse(http.StatusOK, io.NopCloser(strings.NewReader(`[[],[14,"`+overloadUpstreamMessage+`"]]`))), nil
	case overloadReplySuccess:
		return playgroundResponse(http.StatusOK, io.NopCloser(strings.NewReader(regenTestText))), nil
	case overloadReplyPartialTrailer:
		return playgroundResponse(http.StatusOK, io.NopCloser(strings.NewReader(`[[[[[[[[null,"first"]],"model"]]]]],[14,"`+overloadUpstreamMessage+`"]]`))), nil
	case overloadReplyBare:
		return playgroundResponse(http.StatusTooManyRequests, io.NopCloser(strings.NewReader(`[8,"Quota exceeded"]`))), nil
	default:
		return playgroundResponse(http.StatusServiceUnavailable, io.NopCloser(strings.NewReader(`[14,"`+overloadUpstreamMessage+`"]`))), nil
	}
}

// setReply 换掉之后各次发送的结果
func (transport *overloadTransport) setReply(reply func(send overloadSend, index int) overloadReply) {
	transport.mu.Lock()
	transport.reply = reply
	transport.mu.Unlock()
}

// replyAlways 返回一律为 kind 的结果
func replyAlways(kind overloadReply) func(overloadSend, int) overloadReply {
	return func(overloadSend, int) overloadReply { return kind }
}

// count 返回已收到的发送数
func (transport *overloadTransport) count() int {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	return len(transport.sends)
}

// snapshot 返回已收到的发送
func (transport *overloadTransport) snapshot() []overloadSend {
	transport.mu.Lock()
	defer transport.mu.Unlock()
	return append([]overloadSend(nil), transport.sends...)
}

// requests 返回到达上游的不同请求数
func (transport *overloadTransport) requests() int {
	seen := make(map[string]struct{})
	for _, send := range transport.snapshot() {
		seen[send.request] = struct{}{}
	}
	return len(seen)
}

// overloadIntegrationParams 为集成测试的判定常量：5 个样本即可判定、没有成熟延迟、Wilson z 取 0.5（小样本时下界接近比例），
// 过载来自 2 个账号与 2 个请求；试探认领后 1s 没有结论即解除
func overloadIntegrationParams() overloadParams {
	params := defaultOverloadParams()
	params.window, params.bucket, params.maturity = 10*time.Second, time.Second, 0
	params.minSamples, params.sampleMaxAge = 5, time.Minute
	params.wilsonZ = 0.5
	params.probeHardCap, params.idleRelease = time.Second, 30*time.Second
	params.logInterval = time.Millisecond
	return params
}

// overloadEnv 为集成测试的环境：运行中的生成服务（真实 PooledService 与 Client，上游为 transport）、过载判定、访问日志与公开 API
// （server，post 经 client 发请求）
type overloadEnv struct {
	service   *trackedService
	pool      *aistudio.AccountPool
	guard     *overloadGuard
	admin     *accessLogCapture
	server    *httptest.Server
	client    *http.Client
	transport *overloadTransport
}

// newOverloadEnv 建立环境：accounts 个 Free 账号都有已启动的 Worker（普通分区），过载设置为 retry 与 pause（都为 0 时关闭），判定常量为 params；
// 公开 API 经本机回环 TCP 的 httptest 服务器与 http.DefaultClient
func newOverloadEnv(t *testing.T, transport *overloadTransport, params overloadParams, retry int, pause time.Duration, accounts ...string) *overloadEnv {
	t.Helper()
	env := overloadEnvService(t, transport, params, retry, pause, accounts...)
	env.serve(t, false)
	return env
}

// newOverloadBubbleEnv 同 newOverloadEnv，但公开 API 经内存管道（见 serve），供 testing/synctest 气泡里的测试用
func newOverloadBubbleEnv(t *testing.T, transport *overloadTransport, params overloadParams, retry int, pause time.Duration, accounts ...string) *overloadEnv {
	t.Helper()
	env := overloadEnvService(t, transport, params, retry, pause, accounts...)
	env.serve(t, true)
	return env
}

// overloadEnvService 建立环境里公开 API 以外的部分（见 newOverloadEnv）
func overloadEnvService(t *testing.T, transport *overloadTransport, params overloadParams, retry int, pause time.Duration, accounts ...string) *overloadEnv {
	t.Helper()
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: transport})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, catalogTestRow(testRuntimeModel, 0.7))))
	if err != nil {
		t.Fatal(err)
	}
	for _, accountID := range accounts {
		client.PrimeAccountCatalog(accountID, aistudio.BenefitTierFree, catalog)
	}
	service, pool := runningGenerateService(t, nil, context.Background(), 15*time.Minute, accounts...)
	pooled, err := aistudio.NewPooledService(pool, client)
	if err != nil {
		t.Fatal(err)
	}
	service.service = pooled
	service.egress = newEgressGuard(pool, service.requests)
	guard := service.overloadGuard()
	guard.params = params
	service.setOverloadSettings(retry, pause)
	return &overloadEnv{service: service, pool: pool, guard: guard, transport: transport}
}

// serve 让公开 API（api.NewHandler，访问日志记进 env.admin）开始服务。inMemory 为假时是本机回环 TCP 的 httptest 服务器与 http.DefaultClient；
// 为真时同样的 httptest 服务器（同样的 http.Server 与关闭时等连接结束）改经内存管道（net.Pipe）接受连接，客户端也经它拨号，没有网络 I/O。
// synctest 气泡里要用后者：假时钟要等气泡里的协程都持久阻塞才前进，阻塞在回环 TCP 的 Accept 与读写上的协程不算持久阻塞，假时钟永不前进
// （测试挂到 -timeout）；内存管道的读写阻塞在气泡里创建的通道上，是持久阻塞
func (env *overloadEnv) serve(t *testing.T, inMemory bool) {
	t.Helper()
	env.admin = &accessLogCapture{}
	handler := api.NewHandler(env.service, api.Config{APIKey: "sk-test", Admin: env.admin, TraceDir: t.TempDir()})
	if !inMemory {
		env.server = httptest.NewServer(handler)
		t.Cleanup(env.server.Close)
		env.client = http.DefaultClient
		return
	}
	listener := newPipeListener()
	env.server = &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	env.server.Start()
	transport := &http.Transport{DialContext: listener.dial}
	env.client = &http.Client{Transport: transport}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		env.server.Close()
	})
}

// pipeListener 为内存管道的监听：dial 建一对 net.Pipe，服务端一端交给 Accept
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (listener *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-listener.conns:
		return conn, nil
	case <-listener.closed:
		return nil, net.ErrClosed
	}
}

func (listener *pipeListener) Close() error {
	listener.once.Do(func() { close(listener.closed) })
	return nil
}

func (listener *pipeListener) Addr() net.Addr {
	return pipeAddr{}
}

// dial 为客户端拨号（http.Transport.DialContext）：不看地址，建一对管道，等 Accept 取走服务端一端
func (listener *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	server, client := net.Pipe()
	select {
	case listener.conns <- server:
		return client, nil
	case <-listener.closed:
		server.Close()
		client.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		server.Close()
		client.Close()
		return nil, ctx.Err()
	}
}

// pipeAddr 为内存管道监听的地址（服务器 URL 为 http://pipe）
type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// overloadKeyOf 返回测试模型在普通分区上的闸门键（测试账号都是 Free，经公开 API 的普通路径为普通号池）
func overloadKeyOf(partition aistudio.PoolScope) gateKey {
	return gateKey{partition: partition, model: testRuntimeModel}
}

// overloadResponse 为一次公开 API 请求的结果：状态、响应头、正文、写出响应头与读完正文的用时
type overloadResponse struct {
	status   int
	header   http.Header
	body     string
	headerAt time.Duration
	elapsed  time.Duration
}

// reason 返回原因响应头
func (response overloadResponse) reason() string {
	return response.header.Get(api.LimitReasonHeader)
}

// retryAfter 返回 Retry-After 的秒数（没有时为 0）
func (response overloadResponse) retryAfter() int {
	seconds, _ := strconv.Atoi(response.header.Get("Retry-After"))
	return seconds
}

// overloadBodies 为三种协议的请求：路径与正文（stream 为流式）
func overloadRequestFor(protocol string, stream bool) (string, string) {
	switch protocol {
	case "messages":
		return "/v1/messages", fmt.Sprintf(`{"model":"%s","stream":%v,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, testRuntimeModel, stream)
	case "gemini":
		path := "/v1beta/models/" + testRuntimeModel + ":generateContent"
		if stream {
			path = "/v1beta/models/" + testRuntimeModel + ":streamGenerateContent?alt=sse"
		}
		return path, `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	default:
		return "/v1/chat/completions", fmt.Sprintf(`{"model":"%s","stream":%v,"messages":[{"role":"user","content":"hi"}]}`, testRuntimeModel, stream)
	}
}

// post 经公开 API 发一个请求并读完响应
func (env *overloadEnv) post(t *testing.T, path string, body string) overloadResponse {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, env.server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("X-Api-Key", "sk-test")
	request.Header.Set("Anthropic-Version", "2023-06-01")
	request.Header.Set("Content-Type", "application/json")
	startedAt := time.Now()
	response, err := env.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	headerAt := time.Since(startedAt)
	var text strings.Builder
	reader := bufio.NewReader(response.Body)
	if _, err := io.Copy(&text, reader); err != nil {
		t.Fatal(err)
	}
	return overloadResponse{status: response.StatusCode, header: response.Header, body: text.String(), headerAt: headerAt, elapsed: time.Since(startedAt)}
}

// chat 经公开 API 发一个 Chat Completions 请求
func (env *overloadEnv) chat(t *testing.T, stream bool) overloadResponse {
	t.Helper()
	path, body := overloadRequestFor("chat", stream)
	return env.post(t, path, body)
}

// entries 等访问日志到 count 条后返回
func (env *overloadEnv) entries(t *testing.T, count int) []api.AccessLog {
	t.Helper()
	var entries []api.AccessLog
	if !waitUntil(5*time.Second, func() bool {
		env.admin.mu.Lock()
		entries = append([]api.AccessLog(nil), env.admin.entries...)
		env.admin.mu.Unlock()
		return len(entries) >= count
	}) {
		t.Fatalf("访问日志 %d 条，期望 %d 条", len(entries), count)
	}
	return entries
}

// last 返回第 count 条访问日志（从 1 起）
func (env *overloadEnv) last(t *testing.T, count int) api.AccessLog {
	t.Helper()
	return env.entries(t, count)[count-1]
}

// overloadLogged 返回管理日志（运行日志与请求进度）里同时包含全部片段的行数
func overloadLogged(service *trackedService, fragments ...string) int {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	count := 0
	for _, entry := range service.requests.logs {
		matched := true
		for _, fragment := range fragments {
			matched = matched && strings.Contains(entry.Message, fragment)
		}
		if matched {
			count++
		}
	}
	return count
}

// waitGateState 等闸门键到 state（暂停到期等）
func waitGateState(t *testing.T, guard *overloadGuard, key gateKey, state gateState) {
	t.Helper()
	if !waitUntil(10*time.Second, func() bool { return guard.gate.State(key) == state }) {
		t.Fatalf("闸门状态 = %d，期望 %d", guard.gate.State(key), state)
	}
}

// expectOverloadResponse 断言响应为模型过载的 503：原因头为 reason、Retry-After 在 [low, high] 秒、正文是官方过载文案并带同样秒数的重试提示
func expectOverloadResponse(t *testing.T, response overloadResponse, reason string, low int, high int) {
	t.Helper()
	seconds := response.retryAfter()
	if response.status != http.StatusServiceUnavailable || response.reason() != reason || seconds < low || seconds > high {
		t.Fatalf("status=%d %s=%q Retry-After=%q body=%s，期望 503、%s、Retry-After 在 %d～%d 秒", response.status, api.LimitReasonHeader,
			response.reason(), response.header.Get("Retry-After"), response.body, reason, low, high)
	}
	want := fmt.Sprintf("The model is overloaded. Please try again later. Please try again in %ds.", seconds)
	if !strings.Contains(response.body, want) {
		t.Fatalf("正文 %s 应带 %q", response.body, want)
	}
}

// TestOverloadBrakeFlow 非流式请求经公开 API 的完整过程（规格 3.1、5.2、6.1、6.2）：
//  1. 正常状态按原有规则换 5 个账号仍过载：换号用尽仍过载（503、model_overloaded、Retry-After 约 5s），文案不写“快速失败”
//  2. 第二个请求的第一次过载让判定成立（过载来自 2 个请求），刹车中遇过载即停：过载快速失败，只发 1 次
//  3. 暂停中立即拒绝：503、model_overload_pause、Retry-After 为剩余，没有发往上游，账本 state=overload_paused，attempts 为空、排队为 0
//  4. 到期后的第一个请求作为试探：过载后再换 1 个账号仍过载即停（503、model_overloaded），暂停翻倍
//  5. 上游恢复后到期的试探成功：解除（写解除结论行），之后照常
//
// 在 testing/synctest 的气泡里按假时钟走（公开 API 经内存管道，见 newOverloadBubbleEnv）：第 2 步成立的 1s 暂停到第 3 步的请求时一定还在，
// 第 4 步的试探认领后 1s 内一定出结论（overloadIntegrationParams 的 probeHardCap），试探失败后 2s 的暂停到下一个请求时也还在。原先按墙钟计，
// 第 2 步之后读账本与日志、到发出第 3 步的请求之间停顿 1s，暂停已到期，第 3 步的请求作为试探发往上游、以 model_overloaded 结束。
// 不靠改大暂停时长；第 3 步的用时与排队由不超过 1s、100ms 收紧为假时钟下的确定值 0
func TestOverloadBrakeFlow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &overloadTransport{}
		env := newOverloadBubbleEnv(t, transport, overloadIntegrationParams(), 1, time.Second, switchTestIDs(6)...)
		key := overloadKeyOf(aistudio.PoolScopeNormal)

		exhausted := env.chat(t, false)
		expectOverloadResponse(t, exhausted, api.LimitReasonModelOverloaded, 5, 8)
		if sends := transport.count(); sends != 5 {
			t.Fatalf("正常状态应按原有规则换 5 个账号，上游收到 %d 次", sends)
		}
		if state := env.guard.gate.State(key); state != gateNormal {
			t.Fatalf("过载只来自一个请求时不应成立：状态 %d", state)
		}
		entry := env.last(t, 1)
		if state, _, _ := requestOutcome(entry); state != "failed" || !strings.HasPrefix(entry.Error, "换号用尽仍过载 | 号池=默认 | 模型="+testRuntimeModel+" | 分区=普通 | 本请求过载 5 次、试过 5 个账号 | 建议重试=") ||
			!strings.Contains(entry.Error, "协议错误码 14") || strings.Contains(entry.Error, "快速失败") || len(entry.Attempts) != 5 {
			t.Fatalf("换号用尽仍过载的账本：state=%s error=%q attempts=%d", state, entry.Error, len(entry.Attempts))
		}

		fast := env.chat(t, false)
		expectOverloadResponse(t, fast, api.LimitReasonModelOverloaded, 1, 2)
		if sends := transport.count(); sends != 6 {
			t.Fatalf("刹车成立后遇过载即停，上游应只多收到 1 次，实际共 %d 次", sends)
		}
		if state := env.guard.gate.State(key); state != gatePaused {
			t.Fatalf("应成立刹车：状态 %d", state)
		}
		entry = env.last(t, 2)
		if state, _, _ := requestOutcome(entry); state != "failed" || !strings.HasPrefix(entry.Error, "模型过载快速失败 | 号池=默认 | 模型="+testRuntimeModel+" | 分区=普通 | 原因=刹车中遇过载即停 | 本请求过载 1 次、试过 1 个账号") ||
			!strings.Contains(entry.Error, "协议错误码 14") {
			t.Fatalf("过载快速失败的账本：state=%s error=%q", state, entry.Error)
		}
		if overloadLogged(env.service, "模型过载，暂停新请求 | 分区=普通 | 模型="+testRuntimeModel) != 1 ||
			overloadLogged(env.service, "模型过载，不再换号，返回 503 | 原因=刹车中遇过载即停") != 1 {
			t.Fatal("应写成立日志与不再换号的请求进度")
		}

		paused := env.chat(t, false)
		expectOverloadResponse(t, paused, api.LimitReasonOverloadPause, 1, 2)
		if sends := transport.count(); sends != 6 || paused.elapsed != 0 {
			t.Fatalf("暂停中应立即拒绝、不发往上游：上游共 %d 次，用时 %s", sends, paused.elapsed)
		}
		entry = env.last(t, 3)
		if state, level, message := requestOutcome(entry); state != "overload_paused" || level != "WARN" || message != "模型过载刹车中，未发往上游" ||
			!strings.HasPrefix(entry.Error, "模型过载刹车中，未发往上游 | 号池=默认 | 模型="+testRuntimeModel+" | 分区=普通（恢复 ") ||
			strings.Contains(entry.Error, "协议错误码 14") || len(entry.Attempts) != 0 || entry.QueueWait != 0 || entry.Account != "" {
			t.Fatalf("刹车拒绝的账本：state=%s error=%q attempts=%d queue=%s account=%q", state, entry.Error, len(entry.Attempts), entry.QueueWait, entry.Account)
		}
		if row := requestRow(entry, time.Now()); row.State != "overload_paused" || row.Status != http.StatusServiceUnavailable {
			t.Fatalf("账本记录 state=%s status=%d", row.State, row.Status)
		}
		if overloadLogged(env.service, "模型过载刹车中，未发往上游，返回 503 | 分区=普通 | 恢复=") != 1 {
			t.Fatal("拒绝应写进请求进度")
		}

		waitGateState(t, env.guard, key, gateExpired)
		probe := env.chat(t, false)
		expectOverloadResponse(t, probe, api.LimitReasonModelOverloaded, 2, 4)
		if sends := transport.count(); sends != 8 {
			t.Fatalf("试探过载后应再换 1 个账号，上游共收到 %d 次，期望 8", sends)
		}
		entry = env.last(t, 4)
		if !strings.Contains(entry.Error, "原因=已再换 1 个账号 | 本请求过载 2 次、试过 2 个账号") {
			t.Fatalf("试探的快速失败文案 %q", entry.Error)
		}
		statuses := env.guard.gate.Snapshot()
		if len(statuses) != 1 || statuses[0].level != 1 || statuses[0].state != gatePaused || statuses[0].probes != 1 {
			t.Fatalf("试探失败应翻倍为第 1 级、重新暂停：%+v", statuses)
		}
		if overloadLogged(env.service, "本请求作为模型过载试探发送 | 分区=普通 | 级别=0") != 1 ||
			overloadLogged(env.service, "模型过载，按收紧规则换号 | 本请求过载=1 | 还能再换=0 个") != 1 ||
			overloadLogged(env.service, "模型过载试探失败，暂停延长 | 分区=普通 | 模型="+testRuntimeModel+" | 级别=1（暂停 2s）") != 1 {
			t.Fatal("试探、收紧换号与试探失败应写日志")
		}
		again := env.chat(t, false)
		expectOverloadResponse(t, again, api.LimitReasonOverloadPause, 1, 3)
		if transport.count() != 8 {
			t.Fatal("试探失败后的暂停中应立即拒绝")
		}

		transport.setReply(replyAlways(overloadReplySuccess))
		waitGateState(t, env.guard, key, gateExpired)
		recovered := env.chat(t, false)
		if recovered.status != http.StatusOK || recovered.reason() != "" || recovered.header.Get("Retry-After") != "" {
			t.Fatalf("上游恢复后试探应成功：status=%d body=%s", recovered.status, recovered.body)
		}
		if state := env.guard.gate.State(key); state != gateNormal {
			t.Fatalf("试探成功应解除：状态 %d", state)
		}
		if overloadLogged(env.service, "模型过载暂停解除 | 分区=普通 | 模型="+testRuntimeModel+" | 原因=试探成功") != 1 {
			t.Fatal("解除应写一行结论")
		}
		if level, _, ok := env.guard.gate.LastRelease(key); !ok || level != 1 {
			t.Fatalf("解除后 10 分钟内保留级别：%d %v", level, ok)
		}
		normal := env.chat(t, false)
		if normal.status != http.StatusOK || transport.count() != 10 {
			t.Fatalf("解除后照常：status=%d 上游共 %d 次", normal.status, transport.count())
		}
		status, _ := env.guard.snapshot()
		if status.hour.rejected != 2 || status.hour.fastFailed != 2 || status.hour.exhausted != 1 || status.hour.trips != 1 {
			t.Fatalf("最近一小时计数 %+v", status.hour)
		}
	})
}

// TestOverloadInflightStops 刹车成立时进行中的非流式请求在下一次过载处停下（响应头还没写出）：以过载快速失败结束，不再按原有规则换满 5 个；
// 刹车关闭时同样的请求照旧换 5 个账号。
// 每个子测试在 testing/synctest 的气泡里按假时钟走（公开 API 经内存管道，见 newOverloadBubbleEnv）：150ms 时成立的刹车一定落在请求已过入口、
// 第一次发送（400ms）还没回来的时候。原先按墙钟计，建好定时器到请求过入口之间停顿超过约 150ms 时刹车已先成立，请求在入口被拒
// （model_overload_pause），测的就不再是进行中的请求；刹车关闭的子测试与它共用同一段代码，一起放进气泡
func TestOverloadInflightStops(t *testing.T) {
	for _, braking := range []bool{false, true} {
		t.Run(fmt.Sprintf("刹车=%v", braking), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &overloadTransport{latency: 400 * time.Millisecond}
				env := newOverloadBubbleEnv(t, transport, defaultOverloadParams(), 1, 5*time.Second, switchTestIDs(6)...)
				if braking {
					timer := time.AfterFunc(150*time.Millisecond, func() { env.guard.gate.Trip(overloadKeyOf(aistudio.PoolScopeNormal), 0) })
					defer timer.Stop()
				}
				response := env.chat(t, false)
				if response.status != http.StatusServiceUnavailable || response.reason() != api.LimitReasonModelOverloaded {
					t.Fatalf("status=%d reason=%q", response.status, response.reason())
				}
				entry := env.last(t, 1)
				if braking {
					if transport.count() != 1 || !strings.HasPrefix(entry.Error, "模型过载快速失败") || !strings.Contains(entry.Error, "原因=刹车中遇过载即停") {
						t.Fatalf("进行中的请求应在下一次过载处停下：上游 %d 次 error=%q", transport.count(), entry.Error)
					}
					return
				}
				if transport.count() != 5 || !strings.HasPrefix(entry.Error, "换号用尽仍过载") {
					t.Fatalf("没有刹车时照旧换 5 个账号：上游 %d 次 error=%q", transport.count(), entry.Error)
				}
			})
		})
	}
}

// TestOverloadTraceBypass 排查路由（/trace/）与指定账号的请求不受刹车拦截：暂停中照常发往上游；排查请求成功即解除（排查请求成功）
func TestOverloadTraceBypass(t *testing.T) {
	transport := &overloadTransport{reply: replyAlways(overloadReplySuccess)}
	env := newOverloadEnv(t, transport, overloadIntegrationParams(), 1, time.Minute, switchTestIDs(3)...)
	key := overloadKeyOf(aistudio.PoolScopeNormal)
	env.guard.gate.Trip(key, 0)
	if response := env.chat(t, false); response.status != http.StatusServiceUnavailable || response.reason() != api.LimitReasonOverloadPause || transport.count() != 0 {
		t.Fatalf("主路由应被拒绝：status=%d reason=%q 上游 %d 次", response.status, response.reason(), transport.count())
	}
	path, body := overloadRequestFor("chat", false)
	traced := env.post(t, "/trace"+path, body)
	if traced.status != http.StatusOK || transport.count() != 1 {
		t.Fatalf("排查请求应发往上游：status=%d body=%s 上游 %d 次", traced.status, traced.body, transport.count())
	}
	if state := env.guard.gate.State(key); state != gateNormal ||
		overloadLogged(env.service, "模型过载暂停解除 | 分区=普通 | 模型="+testRuntimeModel+" | 原因=排查请求成功") != 1 {
		t.Fatalf("排查请求成功应解除：状态 %d", state)
	}
	// 指定账号的请求（不经公开 API，直接调用生成服务）同样不拦截
	env.guard.gate.Trip(key, 0)
	accounts := switchTestIDs(3)
	request := aistudio.GenerateRequest{ID: "req-pinned-account", Model: testRuntimeModel, AccountID: accounts[1],
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}}}
	result := <-startGenerated(t, env.service, request, nil)
	if result.err != nil || transport.count() != 2 {
		t.Fatalf("指定账号的请求应照常发送：err=%v 上游 %d 次", result.err, transport.count())
	}
}

// TestOverloadBypassRetryHint 排查路由（/trace/）与指定账号的请求不受刹车拦截，以过载结束时的建议重试也不按刹车的恢复时刻（复查第 2 轮第 8 条）：
// 暂停 2 分钟中，两者都按换号用尽仍过载的 5s，重试照常发往上游
func TestOverloadBypassRetryHint(t *testing.T) {
	transport := &overloadTransport{}
	accounts := switchTestIDs(2)
	env := newOverloadEnv(t, transport, defaultOverloadParams(), 1, 2*time.Minute, accounts...)
	key := overloadKeyOf(aistudio.PoolScopeNormal)
	if _, ok := env.guard.gate.Trip(key, 0); !ok {
		t.Fatal("刹车应成立")
	}
	path, body := overloadRequestFor("chat", false)
	traced := env.post(t, "/trace"+path, body)
	expectOverloadResponse(t, traced, api.LimitReasonModelOverloaded, 4, 6)
	sent := transport.count()
	if sent == 0 {
		t.Fatal("排查请求应发往上游")
	}
	request := overloadTestRequest("req-bypass-hint")
	request.AccountID = accounts[0]
	result := <-startGenerated(t, env.service, request, nil)
	overloaded := requireOverloadError(t, result.err, aistudio.ModelOverloadKindExhausted)
	if wait := time.Until(overloaded.Until); wait <= 0 || wait > 6*time.Second || overloaded.Braking {
		t.Fatalf("指定账号的请求建议重试 %s 后（刹车=%v），期望约 5s、不按刹车：%v", wait, overloaded.Braking, result.err)
	}
	if transport.count() != sent+1 {
		t.Fatalf("指定账号的请求应照常发往上游：%d → %d", sent, transport.count())
	}
}

// TestOverloadConcurrentProbe 暂停到期时 200 个请求同时到达：只有 probeConcurrency（3）个作为试探发往上游，其余立即以 model_overload_pause 拒绝
// （试探的发送一直扣到其余 197 个都返回之后，不依赖机器快慢）
func TestOverloadConcurrentProbe(t *testing.T) {
	block := make(chan struct{})
	transport := &overloadTransport{block: block}
	params := overloadIntegrationParams()
	params.probeHardCap = time.Minute
	env := newOverloadEnv(t, transport, params, 1, 200*time.Millisecond, switchTestIDs(4)...)
	key := overloadKeyOf(aistudio.PoolScopeNormal)
	env.guard.gate.Trip(key, 0)
	waitGateState(t, env.guard, key, gateExpired)
	const total = 200
	var paused, overloaded, other atomic.Int32
	var group sync.WaitGroup
	start := make(chan struct{})
	for range total {
		group.Go(func() {
			<-start
			response := env.chat(t, false)
			switch {
			case response.status == http.StatusServiceUnavailable && response.reason() == api.LimitReasonOverloadPause:
				paused.Add(1)
			case response.status == http.StatusServiceUnavailable && response.reason() == api.LimitReasonModelOverloaded:
				overloaded.Add(1)
			default:
				other.Add(1)
			}
		})
	}
	close(start)
	probes := int32(params.probeConcurrency)
	if !waitUntil(30*time.Second, func() bool { return paused.Load()+other.Load() >= total-probes }) {
		close(block)
		t.Fatalf("其余请求没有立即返回：拒绝 %d、其他 %d", paused.Load(), other.Load())
	}
	close(block)
	group.Wait()
	if requests := transport.requests(); requests != int(probes) {
		t.Fatalf("应只有 %d 个请求到达上游，实际 %d 个（发送 %d 次）", probes, requests, transport.count())
	}
	if paused.Load() != total-probes || overloaded.Load() != probes || other.Load() != 0 {
		t.Fatalf("拒绝 %d、过载 %d、其他 %d，期望 %d、%d、0", paused.Load(), overloaded.Load(), other.Load(), total-probes, probes)
	}
}

// TestOverloadNoCooldownNoBadAccount 大量过载之后：账号不冷却、不计坏号（坏号记忆没有记录）、不进 403 无权限登记、不触发 Worker 重建
func TestOverloadNoCooldownNoBadAccount(t *testing.T) {
	transport := &overloadTransport{}
	accounts := switchTestIDs(6)
	env := newOverloadEnv(t, transport, overloadIntegrationParams(), 1, time.Second, accounts...)
	for range 4 {
		env.chat(t, false)
	}
	if transport.count() < 6 {
		t.Fatalf("上游只收到 %d 次", transport.count())
	}
	for _, status := range env.pool.Status() {
		if status.State != aistudio.AccountReady || len(status.Cooldowns) != 0 {
			t.Fatalf("账号 %s 状态 %s 冷却 %v，过载不应冷却", status.ID, status.State, status.Cooldowns)
		}
	}
	memory := env.service.workers.badAccountMemory()
	for _, accountID := range accounts {
		if memory.bad(accountID) {
			t.Fatalf("账号 %s 不应记为坏号", accountID)
		}
	}
	if memory.count() != 0 {
		t.Fatalf("坏号记忆 %d 个，期望 0", memory.count())
	}
	if registry := env.service.permissionDenied; registry != nil && len(registry.list()) != 0 {
		t.Fatalf("不应进 403 登记：%v", registry.list())
	}
	if overloadLogged(env.service, "WAA Worker 重建") != 0 {
		t.Fatal("过载不应触发 Worker 重建")
	}
}

// requireOverloadError 断言 err 为模型过载的包装、情形为 kind，返回它
func requireOverloadError(t *testing.T, err error, kind aistudio.ModelOverloadKind) *aistudio.ModelOverloadedError {
	t.Helper()
	var overloaded *aistudio.ModelOverloadedError
	if !errors.As(err, &overloaded) || overloaded.Kind != kind {
		t.Fatalf("err=%v，期望模型过载（情形 %d）", err, kind)
	}
	return overloaded
}

// TestOverloadTightenOnly 只收紧（OVERLOAD_PAUSE=0、OVERLOAD_RETRY=1）：判定成立后不拒绝任何请求，进行中与新请求遇到过载后最多再换 1 个账号
// （过载快速失败，建议重试 15s）；判定成立之前照旧换 5 个
func TestOverloadTightenOnly(t *testing.T) {
	transport := &overloadTransport{}
	env := newOverloadEnv(t, transport, overloadIntegrationParams(), 1, 0, switchTestIDs(6)...)
	expectOverloadResponse(t, env.chat(t, false), api.LimitReasonModelOverloaded, 5, 8)
	if transport.count() != 5 {
		t.Fatalf("判定成立之前照旧换 5 个账号：%d 次", transport.count())
	}
	expectOverloadResponse(t, env.chat(t, false), api.LimitReasonModelOverloaded, 15, 18)
	if transport.count() != 7 || !strings.Contains(env.last(t, 2).Error, "原因=已再换 1 个账号") {
		t.Fatalf("成立后过载只再换 1 个账号：共 %d 次 error=%q", transport.count(), env.last(t, 2).Error)
	}
	if env.guard.keyState(aistudio.PoolScopeNormal, testRuntimeModel) != overloadHot || env.guard.gate.engaged.Load() {
		t.Fatal("只收紧时键应在过载中、闸门没有刹车")
	}
	expectOverloadResponse(t, env.chat(t, false), api.LimitReasonModelOverloaded, 15, 18)
	if transport.count() != 9 {
		t.Fatalf("入口时就在收紧中的请求同样只再换 1 个账号：共 %d 次", transport.count())
	}
	if overloadLogged(env.service, "模型过载比例高，收紧换号 | 分区=普通 | 模型="+testRuntimeModel) != 1 ||
		overloadLogged(env.service, "模型过载刹车中，未发往上游") != 0 {
		t.Fatal("应写收紧日志、不拒绝请求")
	}
}

// TestOverloadRequestOutcome 账本 state：刹车拒绝（没有发往上游的 503）为 overload_paused（WARN，摘要“模型过载刹车中，未发往上游”）；
// 客户端取消优先；到过上游的过载失败与其他失败仍为 failed
func TestOverloadRequestOutcome(t *testing.T) {
	paused := api.AccessLog{Status: http.StatusServiceUnavailable, OverloadPaused: true, Error: "模型过载刹车中，未发往上游 | 号池=/pro"}
	if state, level, message := requestOutcome(paused); state != "overload_paused" || level != "WARN" || message != "模型过载刹车中，未发往上游" {
		t.Fatalf("刹车拒绝：%s %s %s", state, level, message)
	}
	if data, _, _ := finishedRequestLog(paused); data.State != "overload_paused" || !strings.HasPrefix(data.Error, "模型过载刹车中，未发往上游") {
		t.Fatalf("请求日志 state=%s error=%q", data.State, data.Error)
	}
	canceled := paused
	canceled.Status, canceled.Canceled = 499, true
	if state, _, _ := requestOutcome(canceled); state != "cancelled" {
		t.Fatalf("取消优先：%s", state)
	}
	for _, entry := range []api.AccessLog{
		{Status: http.StatusServiceUnavailable, Error: "模型过载快速失败 | 号池=/pro"},
		{Status: http.StatusServiceUnavailable, Error: "换号用尽仍过载 | 号池=/pro"},
		{Status: http.StatusInternalServerError, OverloadPaused: true, Error: "内部错误"},
	} {
		if state, _, _ := requestOutcome(entry); state != "failed" {
			t.Fatalf("%q：state=%s，期望 failed", entry.Error, state)
		}
	}
}
