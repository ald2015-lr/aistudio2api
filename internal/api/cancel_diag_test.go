package api

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// stallingService 先按 before 发出事件（每个事件同时像生成服务一样记下上游事件时刻与首事件耗时），之后一直不再有事件，直到请求结束
type stallingService struct {
	modelListService
	before []aistudio.Event
}

func (service *stallingService) Generate(ctx context.Context, _ aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	events := make(chan aistudio.Event)
	go func() {
		defer close(events)
		for index, event := range service.before {
			if index == 0 {
				SetAccessLogFirstEvent(ctx, time.Millisecond)
			}
			MarkAccessLogUpstreamEvent(ctx)
			select {
			case events <- event:
			case <-ctx.Done():
				return
			}
		}
		<-ctx.Done()
	}()
	return events, nil
}

// awaitFinished 等请求日志写出一条完成记录
func awaitFinished(t *testing.T, admin *capturingAdmin) AccessLog {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if entries := admin.finished(); len(entries) > 0 {
			return entries[0]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("没有写出请求完成记录")
	return AccessLog{}
}

// startStream 经真实 TCP 发起一次流式请求，返回响应与取消函数（取消即断开连接）
func startStream(t *testing.T, server *httptest.Server, path string, body string) (*http.Response, context.CancelFunc, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	return response, cancel, err
}

// startStreamVia 同 startStream，但经 client 发起请求：synctest 气泡里的测试经内存管道的服务器与它自己的客户端（见 newPipeServer）
func startStreamVia(t *testing.T, client *http.Client, server *httptest.Server, path string, body string) (*http.Response, context.CancelFunc, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	request, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	return response, cancel, err
}

// newPipeServer 启动与 httptest.NewServer 相同的服务器（同样的 http.Server，关闭时同样等连接结束），只把监听换成内存管道（net.Pipe），
// 返回经同一个监听拨号的客户端，没有网络 I/O。synctest 气泡里要用它：假时钟要等气泡里的协程都持久阻塞才前进，阻塞在回环 TCP 的
// Accept 与读写上的协程不算持久阻塞，假时钟永不前进；内存管道的读写阻塞在气泡里创建的通道上，是持久阻塞。清理时先关客户端空闲连接再关服务器
func newPipeServer(t *testing.T, handler http.Handler) (*httptest.Server, *http.Client) {
	t.Helper()
	listener := newPipeListener()
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	transport := &http.Transport{DialContext: listener.dial}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		server.Close()
	})
	return server, &http.Client{Transport: transport}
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

// TestCancelDiagnosticsBeforeFirstEvent 客户端在首个事件之前、响应头提交之前断开：记为 499，断开现场为客户端断开、首事件前、
// 响应头未提交、没有写出任何字节、没有上游事件，距最近写出从请求进入服务算起。
// 在 synctest 气泡里按假时钟走（服务器经内存管道，见 newPipeServer）：请求在假时刻 0 进入服务、200ms 断开，距最近写出与用时都正好 200ms。
// 原先按墙钟计，客户端协程起来后 200ms 断开，要求请求在这之前已进入服务并记下开始时刻、两者都不少于 150ms；请求送达之前
// （客户端协程发请求前、服务端记开始时刻前）停顿超过 50ms 时两者不到 150ms，停顿 350ms 时请求还没进服务就被取消、没有完成记录，CI 上会偶发失败
func TestCancelDiagnosticsBeforeFirstEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		admin := &capturingAdmin{}
		server, client := newPipeServer(t, NewHandler(&stallingService{}, Config{APIKey: "sk-test", Admin: admin}))
		ctx, cancel := context.WithCancel(context.Background())
		request, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse",
			strings.NewReader(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`))
		request.Header.Set("Authorization", "Bearer sk-test")
		done := make(chan struct{})
		go func() {
			defer close(done)
			if response, err := client.Do(request); err == nil {
				response.Body.Close()
			}
		}()
		time.Sleep(200 * time.Millisecond)
		cancel()
		<-done
		entry := awaitFinished(t, admin)
		disconnect := entry.Disconnect
		if entry.Status != 499 || disconnect == nil {
			t.Fatalf("status=%d disconnect=%+v，期望 499 并带断开现场", entry.Status, disconnect)
		}
		if disconnect.Initiator != "client" || disconnect.Phase != "before_first_event" || disconnect.HeadersSent ||
			disconnect.WrittenBytes != 0 || disconnect.WrittenChunks != 0 || disconnect.SinceUpstreamEventMS != nil ||
			disconnect.SinceLastDataWriteMS != nil || disconnect.SinceHeadersSentMS != nil {
			t.Fatalf("断开现场 = %+v", disconnect)
		}
		if disconnect.SinceLastWriteMS != 200 || disconnect.ElapsedMS != 200 {
			t.Fatalf("没有写出过时距最近写出应从请求进入服务算起，与用时都正好 200ms: %+v", disconnect)
		}
	})
}

// TestCancelDiagnosticsMidStream 客户端收到首个事件后断开：断开现场为客户端断开、流中、响应头已提交、写出的字节与块数（首个事件很快到达，
// 提交响应头时不写心跳块，只有思考这一块），最后一次写出、最后一次数据写出、响应头提交与上游最近一次事件都在断开前约 200ms
func TestCancelDiagnosticsMidStream(t *testing.T) {
	admin := &capturingAdmin{}
	service := &stallingService{before: []aistudio.Event{{Kind: aistudio.EventReasoning, Text: "思考中"}}}
	server := httptest.NewServer(NewHandler(service, Config{APIKey: "sk-test", Admin: admin}))
	defer server.Close()
	response, cancel, err := startStream(t, server, "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(response.Body)
	received := 0
	for received < 1 {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("读取失败: %v", err)
		}
		if strings.HasPrefix(line, "data: ") {
			received++
		}
	}
	time.Sleep(200 * time.Millisecond)
	cancel()
	response.Body.Close()
	entry := awaitFinished(t, admin)
	disconnect := entry.Disconnect
	if entry.Status != 499 || disconnect == nil {
		t.Fatalf("status=%d disconnect=%+v", entry.Status, disconnect)
	}
	if disconnect.Initiator != "client" || disconnect.Phase != "mid_stream" || !disconnect.HeadersSent ||
		disconnect.WrittenBytes <= 0 || disconnect.WrittenChunks != 1 {
		t.Fatalf("断开现场 = %+v，期望流中、已提交响应头、写出 1 块（思考）", disconnect)
	}
	if disconnect.SinceLastWriteMS < 150 || disconnect.SinceUpstreamEventMS == nil || *disconnect.SinceUpstreamEventMS < 150 ||
		disconnect.SinceLastDataWriteMS == nil || *disconnect.SinceLastDataWriteMS < 150 ||
		disconnect.SinceHeadersSentMS == nil || *disconnect.SinceHeadersSentMS < 150 {
		t.Fatalf("最后一次写出、数据写出、响应头提交与上游最近一次事件应在断开前约 200ms: %+v", disconnect)
	}
}

// TestCancelDiagnosticsRightAfterHeaders 写响应头后立即断开与阶段无关：首个事件在等待内就到、响应头随它提交，客户端（经 new-api 时是 new-api
// 发现手机已走）一收到响应头就断开，阶段为“流中”，right_after_headers 为真；收到数据 1 秒以后才断开的不算；服务端取消的不算。
// 两个子测试各在 synctest 气泡里按假时钟走（服务器经内存管道，见 newPipeServer）：断开距提交响应头正好 0 与 1.2s。原先按墙钟计，
// “收到响应头就断开”要求提交响应头到服务端发现断开不到 1 秒，收到响应头之后、断开之前停顿 1s 时记成 false，CI 上会偶发失败
func TestCancelDiagnosticsRightAfterHeaders(t *testing.T) {
	for _, test := range []struct {
		name    string
		delay   time.Duration
		want    bool
		sinceMS float64
	}{
		{name: "收到响应头就断开", delay: 0, want: true, sinceMS: 0},
		{name: "1 秒以后才断开", delay: 1200 * time.Millisecond, want: false, sinceMS: 1200},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				admin := &capturingAdmin{}
				service := &stallingService{before: []aistudio.Event{{Kind: aistudio.EventReasoning, Text: "思考中"}}}
				server, client := newPipeServer(t, NewHandler(service, Config{APIKey: "sk-test", Admin: admin}))
				response, cancel, err := startStreamVia(t, client, server, "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse",
					`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(test.delay)
				cancel()
				response.Body.Close()
				disconnect := awaitFinished(t, admin).Disconnect
				if disconnect == nil || disconnect.Initiator != "client" || disconnect.Phase != "mid_stream" || !disconnect.HeadersSent {
					t.Fatalf("断开现场 = %+v，期望客户端断开、流中、响应头已提交", disconnect)
				}
				if disconnect.RightAfterHeaders != test.want {
					t.Fatalf("right_after_headers = %v，期望 %v: %+v（提交响应头后 %v）", disconnect.RightAfterHeaders, test.want, disconnect, *disconnect.SinceHeadersSentMS)
				}
				if *disconnect.SinceHeadersSentMS != test.sinceMS {
					t.Fatalf("提交响应头后 %vms 断开，期望正好 %vms", *disconnect.SinceHeadersSentMS, test.sinceMS)
				}
			})
		})
	}
	// 只按现场推算：服务端取消、没提交响应头的都不算
	now := time.Now()
	for _, moment := range []accessDisconnect{
		{at: now, client: false, headersSent: true, headerAt: now.Add(-100 * time.Millisecond), started: now.Add(-time.Second)},
		{at: now, client: true, started: now.Add(-time.Second)},
	} {
		if report := moment.report(); report.RightAfterHeaders {
			t.Fatalf("不应算写响应头后立即断开: %+v", report)
		}
	}
	right := accessDisconnect{at: now, client: true, headersSent: true, headerAt: now.Add(-999 * time.Millisecond), firstEvent: true, started: now.Add(-3 * time.Second)}
	if report := right.report(); !report.RightAfterHeaders || report.Phase != "mid_stream" {
		t.Fatalf("提交响应头后 999ms 断开应算写响应头后立即断开: %+v", report)
	}
}

// TestCancelDiagnosticsServiceInitiated 客户端没有断开、请求以取消结束（管理端取消）：仍记 499，断开现场标为服务端取消
func TestCancelDiagnosticsServiceInitiated(t *testing.T) {
	admin := &capturingAdmin{}
	service := &scriptedService{events: []aistudio.Event{{Kind: aistudio.EventError, Err: context.Canceled}}}
	handler := NewHandler(service, Config{APIKey: "sk-test", Admin: admin})
	postJSON(t, handler, "/v1beta/models/gemini-3.8-flash:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, nil)
	entry := awaitFinished(t, admin)
	if entry.Status != 499 || entry.Disconnect == nil || entry.Disconnect.Initiator != "service" || !entry.Disconnect.HeadersSent {
		t.Fatalf("status=%d disconnect=%+v，期望 499 并标为服务端取消（错误响应已写出）", entry.Status, entry.Disconnect)
	}
	// 正常完成的请求没有断开现场
	admin = &capturingAdmin{}
	handler = NewHandler(&scriptedService{events: []aistudio.Event{{Kind: aistudio.EventText, Text: "ok"}, {Kind: aistudio.EventFinish}}}, Config{APIKey: "sk-test", Admin: admin})
	postJSON(t, handler, "/v1beta/models/gemini-3.8-flash:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, nil)
	if entry := awaitFinished(t, admin); entry.Status != http.StatusOK || entry.Disconnect != nil {
		t.Fatalf("status=%d disconnect=%+v", entry.Status, entry.Disconnect)
	}
}

// panickingService 的 Generate 直接 panic
type panickingService struct {
	modelListService
}

func (panickingService) Generate(context.Context, aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	panic("测试用 panic")
}

// TestHandlerPanicRecovered 处理请求时 panic：进程不退出，响应头还没提交时按请求的协议返回官方结构的 500，请求日志记 500 与 panic 说明。
// 流式请求在 generateWithin 的 goroutine 里调用生成服务，那里的 panic 同样转成 500
func TestHandlerPanicRecovered(t *testing.T) {
	for _, test := range []struct {
		name, path, body, errorField string
	}{
		{name: "Gemini 非流式", path: "/v1beta/models/gemini-3.8-flash:generateContent", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, errorField: `"status":"INTERNAL"`},
		{name: "Gemini 流式", path: "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, errorField: `"status":"INTERNAL"`},
		{name: "OpenAI", path: "/v1/chat/completions", body: `{"model":"gemini-3.8-flash","messages":[{"role":"user","content":"hi"}]}`, errorField: `"type":"server_error"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			admin := &capturingAdmin{}
			handler := NewHandler(panickingService{}, Config{APIKey: "sk-test", Admin: admin})
			recorder := postJSON(t, handler, test.path, test.body, nil)
			if recorder.Code != http.StatusInternalServerError || !strings.Contains(recorder.Body.String(), test.errorField) ||
				strings.Contains(recorder.Body.String(), "测试用 panic") {
				t.Fatalf("status=%d body=%s，期望官方结构的 500、不带 panic 原文", recorder.Code, recorder.Body.String())
			}
			entry := awaitFinished(t, admin)
			if entry.Status != http.StatusInternalServerError || !strings.Contains(entry.Error, "panic") || !strings.Contains(entry.Error, "测试用 panic") {
				t.Fatalf("请求日志 status=%d error=%q", entry.Status, entry.Error)
			}
		})
	}
}

// TestHandlerPanicAfterHeadersCommitted 响应头提交后 panic：请求日志记 500，随后中止连接（不写 chunked 结尾），客户端读到意外断开、
// 知道回复不完整；原先恢复后正常收尾，客户端读到干净的 EOF，把截断的流当成完整回复（Gemini SSE 没有结束标记，JSON 数组模式还会被
// 收尾的 "]" 补成合法 JSON）。处理函数主动中止连接（http.ErrAbortHandler）时写完请求日志后照旧向上 panic
func TestHandlerPanicAfterHeadersCommitted(t *testing.T) {
	for _, test := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{name: "SSE", handler: func(w http.ResponseWriter, r *http.Request) {
			_ = streamHeaders(w)
			_ = writeSSEText(w, "partial")
			panic(errors.New("写到一半出错"))
		}},
		{name: "Gemini JSON 数组", handler: func(w http.ResponseWriter, r *http.Request) {
			chunks, err := newGeminiChunkWriter(w, r, "resp_1", "m", true, false)
			if err != nil {
				return
			}
			defer chunks.close()
			_ = chunks.chunk(map[string]any{"responseId": "resp_1"})
			panic(errors.New("写到一半出错"))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			admin := &capturingAdmin{}
			server := httptest.NewServer(requestLoggingMiddleware(admin, test.handler))
			defer server.Close()
			response, err := http.Post(server.URL+"/v1beta/models/m:streamGenerateContent", "application/json", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, readErr := io.ReadAll(response.Body)
			if response.StatusCode != http.StatusOK || len(body) == 0 || readErr == nil {
				t.Fatalf("status=%d body=%q readErr=%v，期望已写出的数据之后连接被中止（读取返回错误）", response.StatusCode, body, readErr)
			}
			if entry := awaitFinished(t, admin); entry.Status != http.StatusInternalServerError || !strings.Contains(entry.Error, "写到一半出错") {
				t.Fatalf("请求日志 status=%d error=%q", entry.Status, entry.Error)
			}
		})
	}

	admin := &capturingAdmin{}
	aborting := requestLoggingMiddleware(admin, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	func() {
		defer func() {
			if value := recover(); value != http.ErrAbortHandler {
				t.Fatalf("recover = %v，期望照旧向上 panic http.ErrAbortHandler", value)
			}
		}()
		aborting.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil))
	}()
	if len(admin.finished()) != 1 {
		t.Fatal("中止连接前应写出请求日志")
	}
}

// TestCancelDiagnosticsDataWrite 距最近数据写出只算中转会转发的数据：换行与 ": ping" 心跳不算（中转丢掉它们），数据型心跳与内容块算。
// 关闭数据型心跳时一直只写换行心跳：距最近写出很短，距最近数据写出从最后一块内容算起。
// 断开的部分在 synctest 气泡里按假时钟走（服务器经内存管道，见 newPipeServer）：30ms 的换行心跳在 300ms 断开时正好写了第 10 次，
// 距最近写出正好 0、距最近数据写出（首个事件）正好 300ms。原先按墙钟计，要求断开前 150ms 内还写过心跳，服务端写心跳的协程在断开前
// 150ms 以上开始停顿 350ms 时，停顿期间没有心跳，距最近写出超过 150ms，CI 上会偶发失败
func TestCancelDiagnosticsDataWrite(t *testing.T) {
	for _, test := range []struct {
		data string
		want bool
	}{
		{"\n", false}, {": ping\n\n", false}, {"\r\n", false}, {"data: {}\n\n", true}, {"event: ping\ndata: {}\n\n", true},
		{": ping\ndata: x\n\n", true}, {"[", true}, {"\r\n]", true}, {"", false},
	} {
		if got := dataWrite([]byte(test.data)); got != test.want {
			t.Fatalf("dataWrite(%q) = %v，期望 %v", test.data, got, test.want)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		withHeartbeatInterval(t, 30*time.Millisecond)
		admin := &capturingAdmin{}
		service := &stallingService{before: []aistudio.Event{{Kind: aistudio.EventReasoning, Text: "思考中"}}}
		server, client := newPipeServer(t, NewHandler(service, Config{APIKey: "sk-test", Admin: admin, StreamDataHeartbeat: func() bool { return false }}))
		response, cancel, err := startStreamVia(t, client, server, "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse",
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`)
		if err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(response.Body)
		if line, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, "data: ") {
			t.Fatalf("首行 = %q err=%v", line, err)
		}
		// 内存管道没有 TCP 的接收缓冲：另起协程一直读走心跳，否则服务端第一次心跳就阻塞在刷新上
		drained := make(chan struct{})
		go func() {
			defer close(drained)
			_, _ = io.Copy(io.Discard, reader)
		}()
		time.Sleep(300 * time.Millisecond)
		// 第 10 次心跳与断开在同一假时刻：等它写完再断开，否则它的刷新与关闭管道赛跑，写失败时处理函数补写一块错误（数据），抢在断开现场之前
		synctest.Wait()
		cancel()
		<-drained
		response.Body.Close()
		disconnect := awaitFinished(t, admin).Disconnect
		if disconnect == nil || disconnect.SinceLastDataWriteMS == nil {
			t.Fatalf("断开现场 = %+v，期望带距最近数据写出", disconnect)
		}
		if disconnect.SinceLastWriteMS != 0 || *disconnect.SinceLastDataWriteMS != 300 {
			t.Fatalf("换行心跳一直在写：距最近写出应正好 0（%.1fms），距最近数据写出应正好 300ms（%.1fms）", disconnect.SinceLastWriteMS, *disconnect.SinceLastDataWriteMS)
		}
	})
}

// TestGenerateWithinLateResult 生成服务到时还没返回时照常开始推流，之后返回的错误转成流内的错误事件，返回的事件流原样转发；
// 按时返回时原样返回（错误仍由调用方按 HTTP 状态返回）。
// 在 synctest 气泡里按假时钟走：30ms 期限到时正好用时 30ms 返回，1s 期限也一定晚于立即返回的生成服务。原先按墙钟计，期限后只留
// 90ms 余量（用时不超过 120ms），开始计时到 generateWithin 返回之间停顿 350ms 时用时超限；算出 1s 期限到 generateWithin 等结果之间
// 停顿 1s 时到期与生成服务返回同时就绪、select 随机选，“按时返回”可能变成迟到的事件流，CI 上会偶发失败
func TestGenerateWithinLateResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 断言失败提前结束时取消：迟到结果的转发协程随之退出，气泡照常结束、报告失败（不留下阻塞的协程）
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		slow := &delayedService{delay: 150 * time.Millisecond, err: aistudio.ErrInvalidArgument}
		startedAt := time.Now()
		events, err := generateWithin(ctx, slow, aistudio.GenerateRequest{}, time.Now().Add(30*time.Millisecond))
		if elapsed := time.Since(startedAt); err != nil || events == nil || elapsed != 30*time.Millisecond {
			t.Fatalf("到时应正好用时 30ms 立即返回之后接上的事件流: events=%v err=%v 用时 %s", events, err, elapsed)
		}
		event, ok := <-events
		if !ok || event.Kind != aistudio.EventError || !errors.Is(event.Err, aistudio.ErrInvalidArgument) {
			t.Fatalf("迟到的错误应转成错误事件: %+v ok=%v", event, ok)
		}
		if _, ok := <-events; ok {
			t.Fatal("错误事件之后事件流应关闭")
		}

		late := &delayedService{delay: 100 * time.Millisecond, events: []aistudio.Event{{Kind: aistudio.EventText, Text: "a"}, {Kind: aistudio.EventFinish}}}
		events, err = generateWithin(ctx, late, aistudio.GenerateRequest{}, time.Now().Add(20*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		var kinds []aistudio.EventKind
		for event := range events {
			kinds = append(kinds, event.Kind)
		}
		if len(kinds) != 2 || kinds[0] != aistudio.EventText || kinds[1] != aistudio.EventFinish {
			t.Fatalf("迟到的事件流应原样转发: %v", kinds)
		}

		quick := &delayedService{err: aistudio.ErrInvalidArgument}
		if _, err := generateWithin(ctx, quick, aistudio.GenerateRequest{}, time.Now().Add(time.Second)); !errors.Is(err, aistudio.ErrInvalidArgument) {
			t.Fatalf("按时返回的错误应原样返回: %v", err)
		}
	})
}

// delayedService 等 delay 后返回 err 或 events
type delayedService struct {
	modelListService
	delay  time.Duration
	err    error
	events []aistudio.Event
}

func (service *delayedService) Generate(ctx context.Context, _ aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	select {
	case <-time.After(service.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if service.err != nil {
		return nil, service.err
	}
	events := make(chan aistudio.Event, len(service.events))
	for _, event := range service.events {
		events <- event
	}
	close(events)
	return events, nil
}

// TestStreamHoldCappedWhenGenerateBlocks 生成服务一直不返回（降级判定严格模式在判定出结果前不返回）时，扣住响应头最多到上限，
// 之后照常提交响应头开始推流；原先要等生成服务返回后才开始计时。
// 在 synctest 气泡里按假时钟走：80ms 上限到时正好用时 80ms 开始推流。原先按墙钟计，用时只要在 70ms～1s 之间，开始计时到开始推流之间
// 停顿 1s 时用时超过 1s，CI 上会偶发失败
func TestStreamHoldCappedWhenGenerateBlocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		blocking := &delayedService{delay: time.Minute}
		s := &server{service: blocking}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		startedAt := time.Now()
		events, err := generateWithin(ctx, s.service, aistudio.GenerateRequest{Stream: true}, startedAt.Add(80*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		stream, _, err := awaitStreamStartSince(ctx, events, 40*time.Millisecond, 80*time.Millisecond, startedAt)
		elapsed := time.Since(startedAt)
		if err != nil || stream == nil || elapsed != 80*time.Millisecond {
			t.Fatalf("stream=%v err=%v 用时 %s，期望正好 80ms 时开始推流", stream, err, elapsed)
		}
	})
}

// lateWatchContext 模拟 r.Context() 取消时断开观察还没被通知到：它实现 AfterFunc，context.AfterFunc 经 propagateCancel
// 把观察登记在这里，登记了却一直不调用（标准库先关闭 Done、再按子 context 的 map 顺序逐个通知，处理函数可能先看到取消并返回）。
// 直接作为请求的 context 使用：外面再包一层 WithValue 就不再转发 AfterFunc，标准库会改起 goroutine 等 Done，测试不再确定
type lateWatchContext struct {
	context.Context
	done       chan struct{}
	canceled   atomic.Bool
	registered atomic.Int32
}

func (ctx *lateWatchContext) Done() <-chan struct{} { return ctx.done }

func (ctx *lateWatchContext) Err() error {
	if ctx.canceled.Load() {
		return context.Canceled
	}
	return nil
}

// AfterFunc 只登记不调用，context.AfterFunc 的 stop 因此总是返回 true（观察被停下、从未运行）
func (ctx *lateWatchContext) AfterFunc(func()) func() bool {
	ctx.registered.Add(1)
	return func() bool { return true }
}

func (ctx *lateWatchContext) disconnect() {
	ctx.canceled.Store(true)
	close(ctx.done)
}

// TestCancelDiagnosticsWatchNotStarted 客户端断开时处理函数先返回、断开观察还没被通知到就被停下：仍记为客户端断开（不是服务端取消），
// 现场与观察正常运行时相同
func TestCancelDiagnosticsWatchNotStarted(t *testing.T) {
	for _, test := range []struct {
		name  string
		write bool
		phase string
	}{
		{name: "首事件前", phase: "before_first_event"},
		{name: "流中", write: true, phase: "mid_stream"},
	} {
		t.Run(test.name, func(t *testing.T) {
			admin := &capturingAdmin{}
			ctx := &lateWatchContext{Context: context.Background(), done: make(chan struct{})}
			handler := requestLoggingMiddleware(admin, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if test.write {
					SetAccessLogFirstEvent(r.Context(), time.Millisecond)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: {}\n\n")
					_ = http.NewResponseController(w).Flush()
				}
				ctx.disconnect()
				<-r.Context().Done()
			}))
			request := httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-3.8-flash:streamGenerateContent?alt=sse", nil)
			handler.ServeHTTP(httptest.NewRecorder(), request.WithContext(ctx))
			if registered := ctx.registered.Load(); registered != 1 {
				t.Fatalf("断开观察登记了 %d 次，期望经 AfterFunc 恰好登记 1 次（请求 context 被包了一层时测试不再确定）", registered)
			}
			entries := admin.finished()
			if len(entries) != 1 {
				t.Fatalf("请求完成记录 %d 条，期望 1 条", len(entries))
			}
			entry := entries[0]
			disconnect := entry.Disconnect
			if entry.Status != 499 || disconnect == nil {
				t.Fatalf("status=%d disconnect=%+v，期望 499 并带断开现场", entry.Status, disconnect)
			}
			if disconnect.Initiator != "client" || disconnect.Phase != test.phase || disconnect.HeadersSent != test.write {
				t.Fatalf("断开现场 = %+v，期望客户端断开、%s", disconnect, test.phase)
			}
		})
	}
}
