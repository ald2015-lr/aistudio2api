package camoufoxnative

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/waa/goja"
	"github.com/gorilla/websocket"
)

// fakeProtectedPage 为只用于受保护请求的假 Camoufox 页面：script.evaluate 的表达式（protected.go 生成的原样页面脚本）在内置 JS 引擎里执行，
// 单个协程充当页面主线程（命令、计时器回调、网络数据按到达顺序执行，每个任务后检查在等的 Promise）；fetch 是假的，每次 fetch 一条网络队列，
// 响应正文由测试用 deliver/finish/fail 按 fetch 的先后编号投递。Go 侧的 bidiClient、命令超时放弃、迟到回复丢弃、transientPollFailure 都是真代码
type fakeProtectedPage struct {
	t     *testing.T
	vm    *goja.Runtime
	tasks chan func()
	quit  chan struct{}
	conn  *websocket.Conn
	write sync.Mutex

	stopped atomic.Bool

	// 以下只在页面协程里读写
	pending    []fakeProtectedPending
	timers     map[int64]*time.Timer
	timerID    int64
	chunkPolls int
	// schedule 决定第 poll 次正文轮询怎么在页面执行（发起请求前设置）：delay 大于 0 时推迟执行（被 Go 放弃的旧轮询晚于重发的新轮询执行），
	// twice 为真时同一条命令执行两次（两次回复同一个编号，Go 只收第一个）
	schedule func(poll int) (delay time.Duration, twice bool)
	// feed 返回第 poll 次正文轮询在页面执行之前先执行的脚本（往响应正文里投递数据），空串为不投递（发起请求前设置，见 feedPolls）
	feed func(poll int) string
	// drop 返回真时这次正文轮询照常在页面执行（数据已在页面里处理），但回复不发出：模拟浏览器回复超过期限被 Go 放弃
	drop func(poll int, reply string) bool
	// observe 在每次正文轮询得出回复时调用（在 drop 之前，含没发出的回复），ack 为这次轮询带的确认位置
	observe func(poll int, ack int64, reply string)

	// 以下为统计，测试协程读取
	polls         atomic.Int64 // 正文轮询次数
	repliedChunks atomic.Int64 // 正文轮询回复里序列化的块数（含没发出的回复）
	cancels       atomic.Int64 // 取消或删除请求状态的命令数
}

type fakeProtectedPending struct {
	id      float64
	promise *goja.Promise
	poll    int
	ack     int64
}

// fakeProtectedAckPattern 从正文轮询脚本里取出这次带的确认位置
var fakeProtectedAckPattern = regexp.MustCompile(`Math\.max\((\d+) - state\.base`)

// fakeProtectedPrelude 为假页面的全局对象：AbortController 中止时让在等的读取以 AbortError 失败；
// __deliverTo/__finishTo/__failTo 往第 i 次 fetch 的响应正文里投递数据、结束或读流错误
const fakeProtectedPrelude = `
var window = globalThis;
class DOMException extends Error { constructor(message, name) { super(message); this.name = name; } }
class AbortController {
  constructor() { this.signal = {aborted: false, net: null}; }
  abort() {
    this.signal.aborted = true;
    const net = this.signal.net;
    if (!net) return;
    net.aborted = true;
    if (net.pending) { const p = net.pending; net.pending = null; p.reject(new DOMException("The operation was aborted.", "AbortError")); }
  }
}
var __nets = [];
function fetch(url, options) {
  const net = {queue: [], pending: null, aborted: false};
  __nets.push(net);
  options.signal.net = net;
  return Promise.resolve({status: 200, headers: new Map([["content-type", "application/json+protobuf"]]),
    body: {getReader() { return {read() {
      if (options.signal.aborted) return Promise.reject(new DOMException("The operation was aborted.", "AbortError"));
      if (net.queue.length) { const item = net.queue.shift(); return item.error ? Promise.reject(item.error) : Promise.resolve(item); }
      return new Promise((resolve, reject) => { net.pending = {resolve, reject}; });
    }}; }}});
}
function __pushTo(i, item) {
  const net = __nets[i];
  if (net.pending) { const p = net.pending; net.pending = null; if (item.error) p.reject(item.error); else p.resolve(item); }
  else net.queue.push(item);
}
function __deliverTo(i, text) { __pushTo(i, {value: new Uint8Array([...text].map(c => c.charCodeAt(0))), done: false}); }
function __finishTo(i) { __pushTo(i, {value: undefined, done: true}); }
function __failTo(i, message) { __pushTo(i, {error: new TypeError(message)}); }
function __state(i) { return [...window.__aistudioProtectedRequests.values()][i]; }
`

func newFakeProtectedPage(t *testing.T) (*fakeProtectedPage, *Worker) {
	t.Helper()
	page := &fakeProtectedPage{t: t, vm: goja.New(), tasks: make(chan func(), 1<<16), quit: make(chan struct{}), timers: map[int64]*time.Timer{}}
	_ = page.vm.Set("btoa", func(value string) string {
		raw := make([]byte, 0, len(value))
		for _, r := range value {
			raw = append(raw, byte(r))
		}
		return base64.StdEncoding.EncodeToString(raw)
	})
	_ = page.vm.Set("setTimeout", func(callback goja.Callable, ms int64) int64 {
		page.timerID++
		id := page.timerID
		page.timers[id] = time.AfterFunc(time.Duration(ms)*time.Millisecond, func() {
			page.post(func() {
				if _, ok := page.timers[id]; !ok {
					return
				}
				delete(page.timers, id)
				_, _ = callback(goja.Undefined())
			})
		})
		return id
	})
	_ = page.vm.Set("clearTimeout", func(id int64) {
		if timer, ok := page.timers[id]; ok {
			timer.Stop()
			delete(page.timers, id)
		}
	})
	if _, err := page.vm.RunString(fakeProtectedPrelude); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			select {
			case task := <-page.tasks:
				task()
				page.settle()
			case <-page.quit:
				return
			}
		}
	}()
	upgrader := websocket.Upgrader{}
	ready := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		page.conn = conn
		close(ready)
		for {
			var message map[string]any
			if err := conn.ReadJSON(&message); err != nil {
				return
			}
			id, _ := message["id"].(float64)
			params, _ := message["params"].(map[string]any)
			expression, _ := params["expression"].(string)
			page.post(func() { page.dispatch(id, expression) })
		}
	}))
	connection, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	<-ready
	t.Cleanup(func() {
		page.stopped.Store(true)
		close(page.quit)
		_ = connection.Close()
		server.Close()
	})
	return page, &Worker{connection: connection, client: newBiDiClient(connection), contextID: "ctx-ack"}
}

func (page *fakeProtectedPage) post(task func()) {
	if page.stopped.Load() {
		return
	}
	page.tasks <- task
}

// run 在页面主线程里执行一段脚本（投递网络数据、模拟刷新等），等它连同微任务执行完
func (page *fakeProtectedPage) run(script string) any {
	if page.stopped.Load() {
		return nil
	}
	done := make(chan any, 1)
	page.post(func() {
		value, err := page.vm.RunString(script)
		if err != nil {
			page.t.Errorf("页面脚本出错: %v", err)
			done <- nil
			return
		}
		done <- value.Export()
	})
	select {
	case value := <-done:
		return value
	case <-page.quit:
		return nil
	case <-time.After(10 * time.Second):
		page.t.Errorf("页面脚本 10 秒没有执行: %s", script)
		return nil
	}
}

// deliver 往第 stream 次 fetch 的响应正文里依次投递 chunks（同一个页面任务里），每项是网络层的一次读取
func (page *fakeProtectedPage) deliver(stream int, chunks ...string) {
	var script strings.Builder
	for _, chunk := range chunks {
		encoded, _ := json.Marshal(chunk)
		fmt.Fprintf(&script, "__deliverTo(%d, %s);", stream, encoded)
	}
	page.run(script.String())
}

func (page *fakeProtectedPage) finish(stream int) { page.run(fmt.Sprintf("__finishTo(%d)", stream)) }

func (page *fakeProtectedPage) fail(stream int, message string) {
	encoded, _ := json.Marshal(message)
	page.run(fmt.Sprintf("__failTo(%d, %s)", stream, encoded))
}

// freeze 让页面主线程卡住 d（模拟主线程被填提示词、proof、GC 或 CPU 吃满占住），之后到达的命令排队
func (page *fakeProtectedPage) freeze(d time.Duration) { page.post(func() { time.Sleep(d) }) }

// states 返回页面里还留着的请求状态数
func (page *fakeProtectedPage) states() int64 {
	count, _ := page.run("window.__aistudioProtectedRequests ? window.__aistudioProtectedRequests.size : 0").(int64)
	return count
}

// waitStates 等页面里的请求状态数变为 want（后台删除命令在页面执行完）
func (page *fakeProtectedPage) waitStates(t *testing.T, want int64, limit time.Duration) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		got := page.states()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("页面里的请求状态数 %d，期望 %d", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (page *fakeProtectedPage) dispatch(id float64, expression string) {
	if strings.Contains(expression, "controller.abort()") {
		page.cancels.Add(1)
	}
	if !strings.Contains(expression, "state.chunks.length === 0 && !state.done") { // 只有正文轮询有这一句（响应头轮询没有）
		page.evaluate(id, expression, 0, 0)
		return
	}
	page.chunkPolls++
	poll := page.chunkPolls
	page.polls.Add(1)
	var ack int64
	if match := fakeProtectedAckPattern.FindStringSubmatch(expression); match != nil {
		ack, _ = strconv.ParseInt(match[1], 10, 64)
	} else {
		page.t.Errorf("正文轮询脚本里找不到确认位置: %s", expression)
	}
	var delay time.Duration
	var twice bool
	if page.schedule != nil {
		delay, twice = page.schedule(poll)
	}
	execute := func() {
		if page.feed != nil {
			if script := page.feed(poll); script != "" {
				// RunString 返回前微任务已执行完（读流循环已把投递的数据放进 state.chunks），这次轮询执行时数据都在页面里
				if _, err := page.vm.RunString(script); err != nil {
					page.t.Errorf("页面脚本出错: %v", err)
				}
			}
		}
		page.evaluate(id, expression, poll, ack)
		if twice {
			page.evaluate(id, expression, poll, ack)
		}
	}
	if delay > 0 {
		time.AfterFunc(delay, func() { page.post(execute) })
		return
	}
	execute()
}

func (page *fakeProtectedPage) evaluate(id float64, expression string, poll int, ack int64) {
	value, err := page.vm.RunString(expression)
	if err != nil {
		page.reply(id, nil, err.Error())
		return
	}
	if promise, ok := value.Export().(*goja.Promise); ok {
		page.pending = append(page.pending, fakeProtectedPending{id: id, promise: promise, poll: poll, ack: ack})
		return
	}
	page.answer(poll, ack, id, value.Export())
}

// answer 发出一条命令的回复；正文轮询的回复先交给 observe，再按 drop 决定是否丢掉
func (page *fakeProtectedPage) answer(poll int, ack int64, id float64, value any) {
	if text, ok := value.(string); ok && poll > 0 {
		var reply struct {
			Data []string `json:"data"`
		}
		_ = json.Unmarshal([]byte(text), &reply)
		page.repliedChunks.Add(int64(len(reply.Data)))
		if page.observe != nil {
			page.observe(poll, ack, text)
		}
		if page.drop != nil && page.drop(poll, text) {
			return
		}
	}
	page.reply(id, value, "")
}

func (page *fakeProtectedPage) settle() {
	kept := page.pending[:0]
	for _, item := range page.pending {
		switch item.promise.State() {
		case goja.PromiseStatePending:
			kept = append(kept, item)
		case goja.PromiseStateFulfilled:
			page.answer(item.poll, item.ack, item.id, item.promise.Result().Export())
		default:
			page.reply(item.id, nil, item.promise.Result().String())
		}
	}
	page.pending = kept
}

func (page *fakeProtectedPage) reply(id float64, value any, exception string) {
	result := map[string]any{"type": "success", "result": map[string]any{"type": "undefined"}}
	switch typed := value.(type) {
	case string:
		result["result"] = map[string]any{"type": "string", "value": typed}
	case bool:
		result["result"] = map[string]any{"type": "boolean", "value": typed}
	case int64:
		result["result"] = map[string]any{"type": "number", "value": typed}
	}
	if exception != "" {
		result = map[string]any{"type": "exception", "exceptionDetails": map[string]any{"text": exception}}
	}
	page.write.Lock()
	defer page.write.Unlock()
	_ = page.conn.WriteJSON(map[string]any{"id": id, "type": "success", "result": result})
}

// shortProtectedPolls 把单次轮询期限与页面长轮询调小，被放弃的轮询几十毫秒就重发
func shortProtectedPolls(t *testing.T) {
	setProtectedPolls(t, 150*time.Millisecond, 40*time.Millisecond)
}

// setProtectedPolls 在测试期间改用给定的单次轮询期限与页面长轮询时长，测试结束后恢复
func setProtectedPolls(t *testing.T, timeout, wait time.Duration) {
	savedTimeout, savedWait := protectedPollTimeout, protectedLongPollWait
	protectedPollTimeout, protectedLongPollWait = timeout, wait
	t.Cleanup(func() { protectedPollTimeout, protectedLongPollWait = savedTimeout, savedWait })
}

// streamChunks 为测试流：count 块，每块内容不同（含编号，只用 ASCII：假 fetch 按字符取低 8 位），拼起来就是期望的正文
func streamChunks(count int) ([]string, string) {
	var chunks []string
	var all strings.Builder
	for index := 0; index < count; index++ {
		chunk := fmt.Sprintf("<c%02d:%s>", index, strings.Repeat("x", index%7))
		chunks = append(chunks, chunk)
		all.WriteString(chunk)
	}
	return chunks, all.String()
}

// randomChunks 同 streamChunks，块长随机，tag 区分同一页面上的不同流
func randomChunks(rng *rand.Rand, count int, tag string) ([]string, string) {
	var chunks []string
	var all strings.Builder
	for index := 0; index < count; index++ {
		chunk := fmt.Sprintf("<%s%03d:%s>", tag, index, strings.Repeat("y", rng.Intn(40)))
		chunks = append(chunks, chunk)
		all.WriteString(chunk)
	}
	return chunks, all.String()
}

func sendProtectedForTest(t *testing.T, worker *Worker) *ProtectedResponse {
	t.Helper()
	response, err := worker.SendProtected(context.Background(), "https://example.com/GenerateContent", http.Header{}, []byte(`[]`))
	if err != nil {
		t.Fatal(err)
	}
	return response
}

// deliverPaced 在后台按节奏投递 chunks 后正常结束：每 every 块停 pause。withLast 为真时最后一块与结束标记在同一个页面任务里到达，
// 带结束标记的那次回复一定带着最后的数据；否则结束标记单独到达
func deliverPaced(page *fakeProtectedPage, stream int, chunks []string, every int, pause time.Duration, withLast bool) {
	go func() {
		body := chunks
		if withLast {
			body = chunks[:len(chunks)-1]
		}
		for index, chunk := range body {
			page.deliver(stream, chunk)
			if every > 0 && index%every == every-1 {
				time.Sleep(pause)
			}
		}
		if withLast {
			encoded, _ := json.Marshal(chunks[len(chunks)-1])
			page.run(fmt.Sprintf("__deliverTo(%d, %s); __finishTo(%d)", stream, encoded, stream))
			return
		}
		page.finish(stream)
	}()
}

// feedPolls 让页面按正文轮询的编号（整个页面统一计数）给第 stream 次 fetch 投递数据：第 i 次正文轮询执行之前，先在同一个页面任务里
// 投递 steps[i-1] 的各块，最后一项投递完同时结束读流；空的一项不投递，那次轮询没有新数据、等满长轮询后回空。
// 每次回复带什么只取决于轮询编号和此前哪些回复被放弃，与计时无关
func feedPolls(page *fakeProtectedPage, stream int, steps [][]string) {
	page.feed = func(poll int) string {
		if poll > len(steps) {
			return ""
		}
		var script strings.Builder
		for _, chunk := range steps[poll-1] {
			encoded, _ := json.Marshal(chunk)
			fmt.Fprintf(&script, "__deliverTo(%d, %s);", stream, encoded)
		}
		if poll == len(steps) {
			fmt.Fprintf(&script, "__finishTo(%d);", stream)
		}
		return script.String()
	}
}

// TestProtectedAbandonedPollLosesNothing 任何一次正文轮询被放弃（页面照常执行、数据已交出，回复没到 Go），读到的字节都一字不差。
// 页面按轮询编号投递 12 块（feedPolls）：不放弃时正好 13 次正文轮询，第 3、6、9、12 次没有新数据、为空回复，第 13 次带最后一块和结束标记，
// 其余各带 1～3 块。逐个放弃第 1～13 次，再放弃全部奇数次、放弃第一次带结束标记的回复；每个场景都核对确实放弃了预期的回复
// （第几次、带几块、是否带结束标记），免得哪天投递节奏一变，子测试一次都没放弃也照样通过。
// 原先被放弃的那次带走的块直接丢失；带结束标记的回复丢了时页面已删掉请求状态，下一次轮询按结束处理，最后的数据没了
func TestProtectedAbandonedPollLosesNothing(t *testing.T) {
	shortProtectedPolls(t)
	chunks, want := streamChunks(12)
	steps := [][]string{
		{chunks[0]}, {chunks[1], chunks[2]}, nil,
		{chunks[3]}, {chunks[4]}, nil,
		{chunks[5], chunks[6], chunks[7]}, {chunks[8]}, nil,
		{chunks[9]}, {chunks[10]}, nil,
		{chunks[11]},
	}
	// pollReply 为一次正文轮询的回复：第几次、带几块（含重发的）、是否带结束标记
	type pollReply struct {
		poll   int
		chunks int
		done   bool
	}
	type scenario struct {
		// drop 决定是否放弃这次回复，dropped 为本场景此前放弃的回复
		drop func(current pollReply, dropped []pollReply) bool
		// check 核对本场景放弃了哪些回复，polls 为正文轮询总次数
		check func(t *testing.T, dropped []pollReply, polls int64)
	}
	scenarios := map[string]scenario{
		"不放弃": {
			drop: func(pollReply, []pollReply) bool { return false },
			check: func(t *testing.T, dropped []pollReply, polls int64) {
				if len(dropped) != 0 || polls != int64(len(steps)) {
					t.Fatalf("不放弃时应正好 %d 次正文轮询，实际 %d 次，放弃了 %+v", len(steps), polls, dropped)
				}
			},
		},
		"放弃全部奇数次": {
			drop: func(current pollReply, _ []pollReply) bool { return current.poll%2 == 1 },
			check: func(t *testing.T, dropped []pollReply, _ int64) {
				withData, withDone := 0, 0
				for _, item := range dropped {
					if item.chunks > 0 {
						withData++
					}
					if item.done {
						withDone++
					}
				}
				if withData == 0 || withDone == 0 {
					t.Fatalf("应放弃到带数据的回复和带结束标记的回复，实际放弃 %+v", dropped)
				}
			},
		},
		"放弃第一次带结束标记的回复": {
			drop: func(current pollReply, dropped []pollReply) bool { return current.done && len(dropped) == 0 },
			check: func(t *testing.T, dropped []pollReply, _ int64) {
				if len(dropped) != 1 || !dropped[0].done || dropped[0].chunks == 0 {
					t.Fatalf("应正好放弃一次带最后数据和结束标记的回复，实际放弃 %+v", dropped)
				}
			},
		},
	}
	for k := 1; k <= len(steps); k++ {
		// 只放弃第 k 次时，之前的回复都已收到、确认，第 k 次带的正好是这次之前投递的 steps[k-1]
		expected := pollReply{poll: k, chunks: len(steps[k-1]), done: k == len(steps)}
		scenarios[fmt.Sprintf("放弃第%d次", k)] = scenario{
			drop: func(current pollReply, _ []pollReply) bool { return current.poll == k },
			check: func(t *testing.T, dropped []pollReply, _ int64) {
				if len(dropped) != 1 || dropped[0] != expected {
					t.Fatalf("应只放弃第 %d 次正文轮询的回复 %+v，实际放弃 %+v", k, expected, dropped)
				}
			},
		}
	}
	for name, current := range scenarios {
		t.Run(name, func(t *testing.T) {
			page, worker := newFakeProtectedPage(t)
			feedPolls(page, 0, steps)
			var mu sync.Mutex
			var dropped []pollReply
			page.drop = func(poll int, text string) bool {
				var parsed struct {
					Data []string `json:"data"`
					Done bool     `json:"done"`
				}
				_ = json.Unmarshal([]byte(text), &parsed)
				reply := pollReply{poll: poll, chunks: len(parsed.Data), done: parsed.Done}
				mu.Lock()
				defer mu.Unlock()
				if !current.drop(reply, dropped) {
					return false
				}
				dropped = append(dropped, reply)
				return true
			}
			response := sendProtectedForTest(t, worker)
			got, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatalf("读取出错: %v", err)
			}
			if string(got) != want {
				t.Fatalf("内容不符:\n得到 %q\n期望 %q", got, want)
			}
			if err := response.Body.Close(); err != nil {
				t.Fatal(err)
			}
			// 收齐后在后台删除页面里的请求状态
			page.waitStates(t, 0, 2*time.Second)
			mu.Lock()
			defer mu.Unlock()
			current.check(t, dropped, page.polls.Load())
		})
	}
}

// TestProtectedReadErrorKeepsBehavior 页面读流报错时与原先相同：与错误同一次带回的数据不交出、直接报错（首字前同账号重新生成的判定不变），
// 并取消、删除页面里的请求；之前已收下的数据照常交出、不重复
func TestProtectedReadErrorKeepsBehavior(t *testing.T) {
	shortProtectedPolls(t)
	t.Run("数据与读流错误同一次带回", func(t *testing.T) {
		page, worker := newFakeProtectedPage(t)
		response := sendProtectedForTest(t, worker)
		page.run(`__deliverTo(0, "head,"); __deliverTo(0, "last-data"); __failTo(0, "NetworkError when attempting to fetch resource.")`)
		got, err := io.ReadAll(response.Body)
		if len(got) != 0 {
			t.Fatalf("与读流错误同一次带回的数据应与原先一样不交出，得到 %q", got)
		}
		if err == nil || !strings.Contains(err.Error(), "NetworkError") {
			t.Fatalf("应报读流错误，得到 %v", err)
		}
		if count, err := response.Body.Read(make([]byte, 8)); count != 0 || err != io.EOF {
			t.Fatalf("报错之后再读应为 0, EOF，得到 %d, %v", count, err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if got := page.states(); got != 0 {
			t.Fatalf("报错后页面里的请求状态应已删除，还有 %d 个", got)
		}
	})
	t.Run("之前收下的数据照常交出", func(t *testing.T) {
		page, worker := newFakeProtectedPage(t)
		response := sendProtectedForTest(t, worker)
		page.deliver(0, "head,", "more,")
		buffer := make([]byte, 64)
		count, err := io.ReadAtLeast(response.Body, buffer, len("head,more,"))
		if err != nil || string(buffer[:count]) != "head,more," {
			t.Fatalf("报错前的数据: %q %v", buffer[:count], err)
		}
		page.fail(0, "NetworkError when attempting to fetch resource.")
		count, err = response.Body.Read(buffer)
		if count != 0 || err == nil || !strings.Contains(err.Error(), "NetworkError") {
			t.Fatalf("应报读流错误且不重复交出数据，得到 %q %v", buffer[:count], err)
		}
		if got := page.states(); got != 0 {
			t.Fatalf("报错后页面里的请求状态应已删除，还有 %d 个", got)
		}
	})
	t.Run("被放弃的轮询之后读流报错", func(t *testing.T) {
		page, worker := newFakeProtectedPage(t)
		// 第 2 次正文轮询带走 "b,c," 后被放弃，下一次轮询带回同样的数据与读流错误：与原先一样只报错（原先 "b,c," 随被放弃的回复丢失）
		page.drop = func(poll int, _ string) bool { return poll == 2 }
		response := sendProtectedForTest(t, worker)
		page.deliver(0, "a,")
		buffer := make([]byte, 64)
		if count, err := response.Body.Read(buffer); err != nil || string(buffer[:count]) != "a," {
			t.Fatalf("第一次读取: %q %v", buffer[:count], err)
		}
		page.deliver(0, "b,", "c,")
		readDone := make(chan error, 1)
		var rest []byte
		go func() {
			var err error
			rest, err = io.ReadAll(response.Body)
			readDone <- err
		}()
		time.Sleep(50 * time.Millisecond)
		page.fail(0, "NetworkError when attempting to fetch resource.")
		err := <-readDone
		if err == nil || !strings.Contains(err.Error(), "NetworkError") {
			t.Fatalf("应报读流错误，得到 %v", err)
		}
		if strings.Contains(string(rest), "a,") {
			t.Fatalf("已收下的数据被重复交出: %q", rest)
		}
	})
}

// TestProtectedStateMissingEndsStream 页面里的请求状态不见了（页面刷新、导航，文档被替换）时与原先一样按流结束处理：
// 已收下的数据（含 Go 缓冲里还没读走的）一字不差、不重复，然后 io.EOF；不再向页面发取消命令，Close 返回 nil
func TestProtectedStateMissingEndsStream(t *testing.T) {
	shortProtectedPolls(t)
	// refresh 模拟页面刷新：旧文档的 fetch 随之中止，新文档里没有请求状态表
	const refresh = `for (const s of window.__aistudioProtectedRequests.values()) s.controller.abort(); delete window.__aistudioProtectedRequests;`
	t.Run("缓冲里还有没读走的数据", func(t *testing.T) {
		page, worker := newFakeProtectedPage(t)
		response := sendProtectedForTest(t, worker)
		page.deliver(0, "[[a,", "b,", "c,")
		buffer := make([]byte, 3)
		count, err := response.Body.Read(buffer)
		if err != nil || string(buffer[:count]) != "[[a" {
			t.Fatalf("第一次读取: %q %v", buffer[:count], err)
		}
		page.run(refresh)
		page.deliver(0, "lost]]") // 旧文档里迟到的数据：刷新后谁也拿不到
		rest, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatalf("页面状态不存在时应与原先一样按流结束（io.EOF），得到 %v", err)
		}
		if got := string(buffer[:count]) + string(rest); got != "[[a,b,c," {
			t.Fatalf("已收下的数据应不丢不重，得到 %q", got)
		}
		if count, err := response.Body.Read(buffer); count != 0 || err != io.EOF {
			t.Fatalf("结束之后再读应为 0, EOF，得到 %d, %v", count, err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := page.cancels.Load(); got != 0 {
			t.Fatalf("页面状态不存在时不应再发取消命令，发了 %d 次", got)
		}
	})
	t.Run("数据已全部收下、结束之前", func(t *testing.T) {
		page, worker := newFakeProtectedPage(t)
		response := sendProtectedForTest(t, worker)
		var got []byte
		buffer := make([]byte, 64)
		for _, chunk := range []string{"[[a,", "b,", "c]]"} {
			page.deliver(0, chunk)
			count, err := response.Body.Read(buffer)
			if err != nil {
				t.Fatalf("读取 %q: %v", chunk, err)
			}
			got = append(got, buffer[:count]...)
		}
		page.run(refresh)
		count, err := response.Body.Read(buffer)
		if count != 0 || err != io.EOF {
			t.Fatalf("页面状态不存在时应为 0, EOF，得到 %d, %v", count, err)
		}
		if string(got) != "[[a,b,c]]" {
			t.Fatalf("已收下的数据应不丢不重，得到 %q", got)
		}
	})
}

// TestProtectedDecodeErrorStops base64 解不开时结束：报错、取消并删除页面里的请求，这次带回的数据不交出，之后也不会重复交出
func TestProtectedDecodeErrorStops(t *testing.T) {
	shortProtectedPolls(t)
	page, worker := newFakeProtectedPage(t)
	response := sendProtectedForTest(t, worker)
	page.deliver(0, "<g1>")
	buffer := make([]byte, 64)
	count, err := response.Body.Read(buffer)
	if err != nil || string(buffer[:count]) != "<g1>" {
		t.Fatalf("第一次读取: %q %v", buffer[:count], err)
	}
	// 直接放进页面的块：解得开的 <g2> 之后是一块解不开的（真实页面的 btoa 不会产出这样的块）
	page.run(`{ const s = __state(0); s.chunks.push(btoa("<g2>")); s.chunks.push("@@@"); s.chunks.push(btoa("<g3>")); }`)
	count, err = response.Body.Read(buffer)
	if count != 0 || err == nil || !strings.Contains(err.Error(), "解码浏览器响应块") {
		t.Fatalf("应报解码错误且不交出数据，得到 %q %v", buffer[:count], err)
	}
	if count, err := response.Body.Read(buffer); count != 0 || err != io.EOF {
		t.Fatalf("解码出错之后再读应为 0, EOF（不重复交出），得到 %q, %v", buffer[:count], err)
	}
	if got := page.states(); got != 0 {
		t.Fatalf("解码出错后页面里的请求状态应已删除，还有 %d 个", got)
	}
	if aborted, _ := page.run(`__nets[0].aborted`).(bool); !aborted {
		t.Fatal("解码出错后页面里的 fetch 应被中止")
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestProtectedChunkGapStops 回复的起始编号比 Go 期望的大（中间缺了块；正确的页面脚本不会出现）时报错结束、不静默跳过：
// 这次带回的数据不交出，之后再读为 0, io.EOF；取消并删除页面里的请求，fetch 被中止
func TestProtectedChunkGapStops(t *testing.T) {
	shortProtectedPolls(t)
	page, worker := newFakeProtectedPage(t)
	response := sendProtectedForTest(t, worker)
	page.deliver(0, "<a>")
	buffer := make([]byte, 64)
	count, err := response.Body.Read(buffer)
	if err != nil || string(buffer[:count]) != "<a>" {
		t.Fatalf("第一次读取: %q %v", buffer[:count], err)
	}
	// Go 已收下编号 0 的 <a>（还没确认）。人为让页面里编号 1～3 的块凭空没了：页面里只剩编号 4 的 <e>
	page.run(`{ const s = __state(0); s.chunks.splice(0); s.base = 4; s.chunks.push(btoa("<e>")); }`)
	count, err = response.Body.Read(buffer)
	if count != 0 || err == nil || !strings.Contains(err.Error(), "浏览器响应块编号不连续：期望 1，收到从 4 开始") {
		t.Fatalf("应报编号不连续且不交出数据，得到 %q %v", buffer[:count], err)
	}
	if count, err := response.Body.Read(buffer); count != 0 || err != io.EOF {
		t.Fatalf("编号不连续报错之后再读应为 0, EOF，得到 %q, %v", buffer[:count], err)
	}
	if got := page.states(); got != 0 {
		t.Fatalf("编号不连续报错后页面里的请求状态应已删除，还有 %d 个", got)
	}
	if aborted, _ := page.run(`__nets[0].aborted`).(bool); !aborted {
		t.Fatal("编号不连续报错后页面里的 fetch 应被中止")
	}
	if err := response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	if got := page.cancels.Load(); got != 1 {
		t.Fatalf("应只在报错时发 1 条取消命令，发了 %d 条", got)
	}
}

// TestProtectedStaleWaiterDoesNotDelayNewPoll 被放弃的旧轮询还在页面里长轮询时，它的计时器到点不影响新轮询：数据一到新轮询立即返回。
// 第 1 次正文轮询推迟 400ms 才执行、在页面里等到 1300ms；Go 在 1000ms 放弃它，重发的第 2 次在页面里等到 1900ms；数据 1450ms 到达。
// 原先每个请求只有一个等待者槽位：后登记的顶掉先登记的，旧轮询的计时器到点时又把槽位清空，新轮询要等满自己的 900ms 才拿到数据
func TestProtectedStaleWaiterDoesNotDelayNewPoll(t *testing.T) {
	setProtectedPolls(t, time.Second, 900*time.Millisecond)
	page, worker := newFakeProtectedPage(t)
	page.schedule = func(poll int) (time.Duration, bool) {
		if poll == 1 {
			return 400 * time.Millisecond, false
		}
		return 0, false
	}
	response := sendProtectedForTest(t, worker)
	defer response.Body.Close()
	type result struct {
		data string
		err  error
		at   time.Time
	}
	done := make(chan result, 1)
	started := time.Now()
	go func() {
		buffer := make([]byte, 64)
		count, err := response.Body.Read(buffer)
		done <- result{string(buffer[:count]), err, time.Now()}
	}()
	time.Sleep(time.Until(started.Add(1450 * time.Millisecond)))
	delivered := time.Now()
	page.deliver(0, "<late>")
	got := <-done
	if got.err != nil || got.data != "<late>" {
		t.Fatalf("读取: %q %v", got.data, got.err)
	}
	if took := got.at.Sub(delivered); took > 250*time.Millisecond {
		t.Fatalf("数据到达后 %s 才读到：新轮询应立即被唤醒，不应被旧轮询的计时器清掉（正文轮询 %d 次）", took, page.polls.Load())
	}
}

// TestProtectedCloseAfterDoneDoesNotBlock 读完（收到结束标记）后在后台删除页面状态，Close 立即返回 nil，不等浏览器；
// 没读完时 Close 与原先一样同步取消、删除页面里的请求
func TestProtectedCloseAfterDoneDoesNotBlock(t *testing.T) {
	shortProtectedPolls(t)
	t.Run("读完后页面卡住", func(t *testing.T) {
		page, worker := newFakeProtectedPage(t)
		frozen := false
		// 带结束标记的回复发出后页面主线程卡 1 秒：后台删除命令在卡顿之后才执行
		page.drop = func(_ int, reply string) bool {
			if strings.Contains(reply, `"done":true`) && !frozen {
				frozen = true
				page.freeze(time.Second)
			}
			return false
		}
		response := sendProtectedForTest(t, worker)
		page.run(`__deliverTo(0, "all"); __finishTo(0)`)
		readStarted := time.Now()
		got, err := io.ReadAll(response.Body)
		if err != nil || string(got) != "all" {
			t.Fatalf("读取: %q %v", got, err)
		}
		// 删除命令排在 1 秒卡顿之后：交出最后数据的那次读取不等它（在后台删除），否则要拖到卡顿结束
		if took := time.Since(readStarted); took > 300*time.Millisecond {
			t.Fatalf("收到结束标记后应在后台删除页面状态、读取不等浏览器，读完用时 %s", took)
		}
		started := time.Now()
		if err := response.Body.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if took := time.Since(started); took > 300*time.Millisecond {
			t.Fatalf("读完后 Close 不应等浏览器，用时 %s", took)
		}
		page.waitStates(t, 0, 3*time.Second)
		if got := page.cancels.Load(); got != 1 {
			t.Fatalf("读完后应只发 1 条删除命令，发了 %d 条", got)
		}
	})
	t.Run("没读完时同步取消", func(t *testing.T) {
		page, worker := newFakeProtectedPage(t)
		response := sendProtectedForTest(t, worker)
		page.deliver(0, "part")
		buffer := make([]byte, 64)
		if count, err := response.Body.Read(buffer); err != nil || string(buffer[:count]) != "part" {
			t.Fatalf("读取: %q %v", buffer[:count], err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if got := page.states(); got != 0 {
			t.Fatalf("Close 返回时页面里的请求状态应已删除，还有 %d 个", got)
		}
		if aborted, _ := page.run(`__nets[0].aborted`).(bool); !aborted {
			t.Fatal("Close 后页面里的 fetch 应被中止")
		}
		if _, err := response.Body.Read(buffer); err != io.ErrClosedPipe {
			t.Fatalf("Close 之后读取应为 io.ErrClosedPipe，得到 %v", err)
		}
	})
}

// TestProtectedBackpressureCountsUnacked 页面里未确认的块不超过 16，已交给 Go、还没确认的也算在内：Go 不读时页面停在 16 块；
// Go 收下这 16 块后（缓冲没读空，不会再轮询，确认要等下一次轮询）页面仍停在 16 块、不再从网络读；读空缓冲、下一次轮询带上确认后才接着读
func TestProtectedBackpressureCountsUnacked(t *testing.T) {
	// 原先只数还没交出的块、上限 8；确认要晚一次轮询，上限要翻倍，单位时间能交出的块数才与原来相同
	if protectedPageChunkLimit != 16 {
		t.Fatalf("页面未确认块上限应为 16，实际 %d", protectedPageChunkLimit)
	}
	shortProtectedPolls(t)
	page, worker := newFakeProtectedPage(t)
	response := sendProtectedForTest(t, worker)
	defer response.Body.Close()
	var chunks []string
	for index := 0; index < 48; index++ {
		chunks = append(chunks, fmt.Sprintf("<%02d>", index))
	}
	page.deliver(0, chunks...)
	page.finish(0)
	time.Sleep(100 * time.Millisecond)
	unacked := func() any { return page.run("__state(0).chunks.length") }
	queued := func() any { return page.run("__nets[0].queue.length") }
	if got := unacked(); got != int64(16) {
		t.Fatalf("Go 不读时页面应停在 16 块，实际 %v", got)
	}
	queuedBefore := queued()
	// 只读走 4 字节：Go 收下了这次轮询带回的 16 块（next=16），缓冲没读空，不会再轮询
	buffer := make([]byte, 4)
	count, err := response.Body.Read(buffer)
	if err != nil || string(buffer[:count]) != "<00>" {
		t.Fatalf("第一次读取: %q %v", buffer[:count], err)
	}
	if got := page.polls.Load(); got != 1 {
		t.Fatalf("应只有 1 次正文轮询，实际 %d 次", got)
	}
	time.Sleep(100 * time.Millisecond)
	if got := unacked(); got != int64(16) {
		t.Fatalf("已交给 Go、还没确认的块应仍计入上限：页面应仍停在 16 块，实际 %v", got)
	}
	if got := queued(); got != queuedBefore {
		t.Fatalf("确认之前页面不应接着从网络读：网络队列从 %v 块变为 %v 块", queuedBefore, got)
	}
	rest, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("读取出错: %v", err)
	}
	if got, want := string(buffer[:count])+string(rest), strings.Join(chunks, ""); got != want {
		t.Fatalf("内容不符:\n得到 %q\n期望 %q", got, want)
	}
}

// TestProtectedReorderedPolls 乱序：流中段的第 k 次正文轮询推迟 300ms 才在页面执行。Go 150ms 放弃它后重发的轮询先执行、
// 收下数据，再下一次轮询把确认推进；旧的那次后执行时带的确认比页面的 base 旧，什么也不删（回复照样被 Go 丢弃）。
// 流约 1.4 秒，明显长于推迟时长；每个子测试都断言被推迟的那次确实是在请求状态还在、base 已超过它的确认时执行的
func TestProtectedReorderedPolls(t *testing.T) {
	shortProtectedPolls(t)
	chunks, want := streamChunks(28)
	for _, k := range []int{1, 3, 5, 8, 12} {
		t.Run(fmt.Sprintf("推迟第%d次", k), func(t *testing.T) {
			page, worker := newFakeProtectedPage(t)
			page.schedule = func(poll int) (time.Duration, bool) {
				if poll == k {
					return 300 * time.Millisecond, false
				}
				return 0, false
			}
			// 被推迟的那次在页面里得出回复时记下它带的确认与回复（页面协程里写，读完后在测试协程里读）
			var observed struct {
				sync.Mutex
				seen    bool
				ack     int64
				base    int64
				missing bool
			}
			page.observe = func(poll int, ack int64, reply string) {
				if poll != k {
					return
				}
				var parsed protectedChunk
				_ = json.Unmarshal([]byte(reply), &parsed)
				observed.Lock()
				observed.seen, observed.ack, observed.base, observed.missing = true, ack, parsed.Base, parsed.Missing
				observed.Unlock()
			}
			response := sendProtectedForTest(t, worker)
			deliverPaced(page, 0, chunks, 2, 100*time.Millisecond, false)
			got, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err != nil || string(got) != want {
				t.Fatalf("内容不符: %v\n得到 %q\n期望 %q", err, got, want)
			}
			page.waitStates(t, 0, 2*time.Second)
			observed.Lock()
			defer observed.Unlock()
			switch {
			case !observed.seen:
				t.Fatalf("第 %d 次正文轮询没有在页面执行（正文轮询共 %d 次）", k, page.polls.Load())
			case observed.missing:
				t.Fatalf("第 %d 次正文轮询在请求状态删除之后才执行，没有走到陈旧确认的路径", k)
			case observed.base <= observed.ack:
				t.Fatalf("第 %d 次正文轮询执行时页面 base %d 没有超过它带的确认 %d，没有走到陈旧确认的路径", k, observed.base, observed.ack)
			}
			t.Logf("第 %d 次正文轮询带确认 %d，执行时页面 base %d；正文轮询共 %d 次", k, observed.ack, observed.base, page.polls.Load())
		})
	}
}

// TestProtectedDuplicateExecution 同一条正文轮询命令在页面里执行两次（真实浏览器不会这样，用来检验轮询脚本是幂等的）
func TestProtectedDuplicateExecution(t *testing.T) {
	shortProtectedPolls(t)
	chunks, want := randomChunks(rand.New(rand.NewSource(2)), 30, "d")
	page, worker := newFakeProtectedPage(t)
	page.schedule = func(int) (time.Duration, bool) { return 0, true }
	response := sendProtectedForTest(t, worker)
	deliverPaced(page, 0, chunks, 3, 20*time.Millisecond, false)
	got, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || string(got) != want {
		t.Fatalf("内容不符: %v\n得到 %q\n期望 %q", err, got, want)
	}
}

// TestProtectedQueuedPollsAfterLongFreeze 页面主线程长卡顿（2 秒，单次轮询期限 150ms）：Go 一次次放弃、重发，
// 十几条轮询在页面排队，卡顿结束后依次执行、各自返回全部未确认块，只有最后一条有人收；数据一字不差
func TestProtectedQueuedPollsAfterLongFreeze(t *testing.T) {
	shortProtectedPolls(t)
	chunks, want := randomChunks(rand.New(rand.NewSource(3)), 40, "f")
	page, worker := newFakeProtectedPage(t)
	response := sendProtectedForTest(t, worker)
	go func() {
		for index, chunk := range chunks {
			page.deliver(0, chunk)
			if index == 15 {
				page.freeze(2 * time.Second)
			}
			if index%5 == 4 {
				time.Sleep(20 * time.Millisecond)
			}
		}
		page.finish(0)
	}()
	got, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || string(got) != want {
		t.Fatalf("内容不符: %v\n得到 %q\n期望 %q", err, got, want)
	}
	t.Logf("正文轮询 %d 次，回复里序列化的块 %d（流共 %d 块，多出的是被放弃轮询的重复序列化）",
		page.polls.Load(), page.repliedChunks.Load(), len(chunks))
	// 没有轮询被放弃时每块只在一次回复里序列化；卡顿后排队的轮询各自重复序列化未确认的块
	if page.repliedChunks.Load() <= int64(len(chunks)) {
		t.Fatalf("卡顿期间应有被放弃的轮询在页面排队、恢复后执行，回复里只序列化了 %d 块", page.repliedChunks.Load())
	}
}

// TestProtectedBackpressureSlowReader 80 块一次到齐、结束信号挂在背压后面、读者慢，带数据的回复每隔一次被放弃一次
// （含页面停在 16 块上限时带走全部 16 块的回复）：数据一字不差、不卡死，页面未确认块不超过上限
func TestProtectedBackpressureSlowReader(t *testing.T) {
	shortProtectedPolls(t)
	chunks, want := randomChunks(rand.New(rand.NewSource(4)), 80, "b")
	page, worker := newFakeProtectedPage(t)
	var withData, dropped, droppedMax atomic.Int64
	page.drop = func(_ int, reply string) bool {
		var parsed protectedChunk
		_ = json.Unmarshal([]byte(reply), &parsed)
		if len(parsed.Data) == 0 || withData.Add(1)%2 == 0 {
			return false
		}
		dropped.Add(1)
		if size := int64(len(parsed.Data)); size > droppedMax.Load() {
			droppedMax.Store(size)
		}
		return true
	}
	response := sendProtectedForTest(t, worker)
	page.run(func() string {
		var script strings.Builder
		for _, chunk := range chunks {
			encoded, _ := json.Marshal(chunk)
			fmt.Fprintf(&script, "__deliverTo(0, %s);", encoded)
		}
		script.WriteString("__finishTo(0);")
		return script.String()
	}())
	var got []byte
	buffer := make([]byte, 7)
	maxUnacked := int64(0)
	started := time.Now()
	for reads := 0; ; reads++ {
		count, err := response.Body.Read(buffer)
		got = append(got, buffer[:count]...)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("读取出错: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
		if reads%8 == 0 {
			if unacked, ok := page.run("(() => { const s = __state(0); return s ? s.chunks.length : 0; })()").(int64); ok && unacked > maxUnacked {
				maxUnacked = unacked
			}
		}
		if time.Since(started) > 20*time.Second {
			t.Fatal("20 秒没有读完（疑似卡死）")
		}
	}
	_ = response.Body.Close()
	if string(got) != want {
		t.Fatalf("内容不符:\n得到 %q\n期望 %q", got, want)
	}
	if maxUnacked > protectedPageChunkLimit {
		t.Fatalf("页面未确认块最多应为 %d，观测到 %d", protectedPageChunkLimit, maxUnacked)
	}
	// 第一次带数据的回复就是页面停在上限时带走全部 16 块的那次，按规则被放弃
	if droppedMax.Load() != 16 {
		t.Fatalf("应有被放弃的回复带着页面停在上限时的全部 16 块，被放弃的回复最多带 %d 块", droppedMax.Load())
	}
	t.Logf("用时 %s，页面未确认块观测最大值 %d，放弃带数据的回复 %d 次", time.Since(started).Round(time.Millisecond), maxUnacked, dropped.Load())
}

// TestProtectedConcurrentStreamsSamePage 同一页面上 3 条流并发：每条的状态、编号、等待者、背压各自独立，
// 每三次正文轮询放弃一次，数据各自一字不差，读完后页面状态全部删除
func TestProtectedConcurrentStreamsSamePage(t *testing.T) {
	shortProtectedPolls(t)
	page, worker := newFakeProtectedPage(t)
	page.drop = func(poll int, _ string) bool { return poll%3 == 0 }
	const streams = 3
	rng := rand.New(rand.NewSource(5))
	var wg sync.WaitGroup
	errs := make([]error, streams)
	for stream := 0; stream < streams; stream++ {
		chunks, want := randomChunks(rng, 25+stream*10, fmt.Sprintf("s%d", stream))
		response := sendProtectedForTest(t, worker)
		deliverPaced(page, stream, chunks, 2+stream, time.Duration(15+stream*10)*time.Millisecond, stream == 1)
		wg.Add(1)
		go func(stream int, want string) {
			defer wg.Done()
			defer response.Body.Close()
			buffer := make([]byte, 5+stream*11)
			var got []byte
			for {
				count, err := response.Body.Read(buffer)
				got = append(got, buffer[:count]...)
				if err == io.EOF {
					break
				}
				if err != nil {
					errs[stream] = fmt.Errorf("流 %d 读取出错: %w", stream, err)
					return
				}
			}
			if string(got) != want {
				errs[stream] = fmt.Errorf("流 %d 内容不符:\n得到 %q\n期望 %q", stream, got, want)
			}
		}(stream, want)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	page.waitStates(t, 0, 2*time.Second)
}

// TestProtectedChaos 随机混沌：每页 3 条并发流，正文轮询随机被放弃、推迟到期限之后（乱序）、执行两次，页面主线程随机卡顿，读者随机慢；
// 约四分之一的流以读流错误结束。正常结束的流一字不差；读流报错的流交出的是正文的前缀（不重不乱）且报的就是读流错误；结束后页面状态全部删除
func TestProtectedChaos(t *testing.T) {
	if testing.Short() {
		t.Skip("混沌测试较慢，-short 时跳过")
	}
	shortProtectedPolls(t)
	const trials, streams = 10, 3
	const failure = "NetworkError when attempting to fetch resource."
	var polls, replied, delivered int64
	for trial := 0; trial < trials; trial++ {
		seed := int64(1000 + trial)
		rng := rand.New(rand.NewSource(seed))
		page, worker := newFakeProtectedPage(t)
		router := rand.New(rand.NewSource(seed * 7))
		page.schedule = func(int) (time.Duration, bool) {
			switch roll := router.Intn(100); {
			case roll < 12:
				return time.Duration(160+router.Intn(300)) * time.Millisecond, false
			case roll < 20:
				return 0, true
			}
			return 0, false
		}
		dropper := rand.New(rand.NewSource(seed * 13))
		page.drop = func(int, string) bool { return dropper.Intn(100) < 20 }
		type result struct {
			got  []byte
			err  error
			want string
			fail bool
		}
		results := make([]result, streams)
		var wg sync.WaitGroup
		for stream := 0; stream < streams; stream++ {
			count := 10 + rng.Intn(50)
			chunks, want := randomChunks(rng, count, fmt.Sprintf("s%d", stream))
			fail := rng.Intn(4) == 0
			slow := rng.Intn(2) == 0
			delivered += int64(count)
			response := sendProtectedForTest(t, worker)
			results[stream].want, results[stream].fail = want, fail
			wg.Add(2)
			go func(stream int, pacer *rand.Rand) {
				defer wg.Done()
				// 一半的流最后一块与结束标记（或读流错误）在同一个页面任务里到达
				withLast := pacer.Intn(2) == 0
				body := chunks
				if withLast {
					body = chunks[:len(chunks)-1]
				}
				for index, chunk := range body {
					page.deliver(stream, chunk)
					if pacer.Intn(6) == 0 {
						time.Sleep(time.Duration(pacer.Intn(40)) * time.Millisecond)
					}
					if index > 0 && pacer.Intn(25) == 0 {
						page.freeze(time.Duration(100+pacer.Intn(400)) * time.Millisecond)
					}
				}
				end := fmt.Sprintf("__finishTo(%d)", stream)
				if fail {
					encoded, _ := json.Marshal(failure)
					end = fmt.Sprintf("__failTo(%d, %s)", stream, encoded)
				}
				if withLast {
					encoded, _ := json.Marshal(chunks[len(chunks)-1])
					end = fmt.Sprintf("__deliverTo(%d, %s); %s", stream, encoded, end)
				}
				page.run(end)
			}(stream, rand.New(rand.NewSource(seed*31+int64(stream))))
			go func(stream int) {
				defer wg.Done()
				buffer := make([]byte, 5+stream*11)
				var got []byte
				var readErr error
				for {
					count, err := response.Body.Read(buffer)
					got = append(got, buffer[:count]...)
					if err != nil {
						if err != io.EOF {
							readErr = err
						}
						break
					}
					if slow {
						time.Sleep(time.Millisecond)
					}
				}
				_ = response.Body.Close()
				results[stream].got, results[stream].err = got, readErr
			}(stream)
		}
		wg.Wait()
		for stream, result := range results {
			if result.fail {
				if result.err == nil || !strings.Contains(result.err.Error(), "NetworkError") {
					t.Errorf("第 %d 轮流 %d 应报读流错误，得到 %v", trial, stream, result.err)
				}
				if !strings.HasPrefix(result.want, string(result.got)) {
					t.Errorf("第 %d 轮流 %d 报错前交出的不是正文的前缀:\n得到 %q\n正文 %q", trial, stream, result.got, result.want)
				}
				continue
			}
			if result.err != nil || string(result.got) != result.want {
				t.Errorf("第 %d 轮流 %d 内容不符: %v（长度 %d/%d）", trial, stream, result.err, len(result.got), len(result.want))
			}
		}
		page.waitStates(t, 0, 5*time.Second)
		polls += page.polls.Load()
		replied += page.repliedChunks.Load()
	}
	t.Logf("混沌 %d 轮 × %d 流：正文轮询 %d 次，回复里序列化的块 %d（投递 %d 块）", trials, streams, polls, replied, delivered)
}
