package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 抗截断第 1 步（观测）在生成服务与请求日志上的测试：访问日志的新字段、request.finished 的投影（零值不写）、账本行、结尾形态与中断记录

// observeRequest 经 API 层发一次 OpenAI Chat 请求，返回写下的访问日志
func observeRequest(t *testing.T, service aistudio.Service, stream bool, content string) api.AccessLog {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"model": testRuntimeModel, "stream": stream, "messages": []map[string]string{{"role": "user", "content": content}},
	})
	return observeBody(t, service, string(body))
}

// observeBody 经 API 层发一次请求体为 body 的 OpenAI Chat 请求，返回写下的访问日志
func observeBody(t *testing.T, service aistudio.Service, body string) api.AccessLog {
	t.Helper()
	admin := &accessLogCapture{}
	handler := api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin})
	request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(httptest.NewRecorder(), request)
	admin.mu.Lock()
	defer admin.mu.Unlock()
	if len(admin.entries) != 1 {
		t.Fatalf("访问日志条数 = %d，期望 1", len(admin.entries))
	}
	return admin.entries[0]
}

// observeService 返回经真实 Client 解码上游流的生成服务（上游按 streams 依次返回）
func observeService(t *testing.T, streams ...string) *trackedService {
	t.Helper()
	service, _ := longRuntimeService(t, &longRuntimeUpstream{streams: streams}, 0)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	service.timeout.Store(int64(time.Minute))
	return service
}

// TestTruncationObservationAccessLog 交出正文后上游流结束前没有完成帧（流式请求以错误结束）：访问日志带 stream、delivered、out_bytes
// （失败的请求也有值）、结尾形态、请求标志与中断记录；request.finished 与账本行同步。正常完成的非流式请求：stream 不写、没有中断记录
func TestTruncationObservationAccessLog(t *testing.T) {
	text := "半截回复，没有写完"
	cut := observeService(t, `[[`+longTextOnlyFrame(text)+`]]`)
	entry := observeRequest(t, cut, true, "请联网搜一下今天的新闻")
	if entry.Error == "" || !entry.Generation {
		t.Fatalf("访问日志 error=%q generation=%t，期望生成请求以错误结束", entry.Error, entry.Generation)
	}
	if !entry.Stream || !entry.Delivered || entry.OutBytes != int64(len(text)) || entry.Tail != "open" || entry.TailKind != "cjk_prose" ||
		entry.RequestFlags != "no_tools,ask_search" || entry.Interrupts != "1.f=no_finish_frame,d,v27,t0" || entry.Rounds != 0 {
		t.Fatalf("访问日志 stream=%t delivered=%t out_bytes=%d tail=%q tail_kind=%q flags=%q interrupts=%q rounds=%d", entry.Stream,
			entry.Delivered, entry.OutBytes, entry.Tail, entry.TailKind, entry.RequestFlags, entry.Interrupts, entry.Rounds)
	}
	// “中断记录”日志行：已交出与访问日志一致（是），请求标志取自 startGenerate 算出的标志（generateWithRetry 建中断记录时带上）
	if progressCount(cut, "中断记录 | 第 1 次 | 阶段=首轮 | 原因=流结束前没有完成帧 | 已交出=是 | 本次正文=27 字节 |") != 1 ||
		progressCount(cut, "| 请求标志=no_tools,ask_search |") != 1 {
		t.Fatalf("中断记录日志行应写已交出=是与请求标志：%v", serviceLogMessages(cut.requests))
	}
	data, _, _ := finishedRequestLog(entry)
	encoded, _ := json.Marshal(data)
	for _, want := range []string{`"tail":"open","tail_kind":"cjk_prose"`, `"stream":true`, `"delivered":true`, `"req_flags":"no_tools,ask_search"`,
		`"interrupts":"1.f=no_finish_frame,d,v27,t0"`} {
		if !strings.Contains(string(encoded), want) {
			t.Fatalf("request.finished 缺少 %s：%s", want, encoded)
		}
	}
	if strings.Contains(string(encoded), `"rounds"`) || strings.Contains(string(encoded), `"recovery"`) || strings.Contains(string(encoded), "新闻") {
		t.Fatalf("request.finished 不应写零值字段或提示词：%s", encoded)
	}
	row := requestRow(entry, time.Now())
	if row.Stream == nil || !*row.Stream || row.Delivered == nil || !*row.Delivered || row.OutBytes != int64(len(text)) ||
		row.Tail != "open" || row.TailKind != "cjk_prose" || row.ReqFlags != "no_tools,ask_search" || row.Interrupts != entry.Interrupts ||
		row.State != "failed" {
		t.Fatalf("账本行 = %+v", row)
	}

	complete := observeService(t, longFrames("完整的回答。", 1, [3]int64{10, 5, 15}))
	entry = observeRequest(t, complete, false, "写一句话")
	if entry.Error != "" || entry.Stream || !entry.Delivered || entry.Tail != "end" || entry.Interrupts != "" ||
		entry.RequestFlags != "no_tools" || entry.FinishReason != "stop" {
		t.Fatalf("正常完成：访问日志 error=%q stream=%t delivered=%t tail=%q interrupts=%q flags=%q finish=%q", entry.Error, entry.Stream,
			entry.Delivered, entry.Tail, entry.Interrupts, entry.RequestFlags, entry.FinishReason)
	}
	data, _, _ = finishedRequestLog(entry)
	encoded, _ = json.Marshal(data)
	if strings.Contains(string(encoded), `"stream"`) || strings.Contains(string(encoded), `"interrupts"`) {
		t.Fatalf("零值字段不应写进 request.finished：%s", encoded)
	}
	row = requestRow(entry, time.Now())
	if row.Stream == nil || *row.Stream || row.FinishReason != "stop" || row.Rounds != 0 {
		t.Fatalf("账本行 stream=%v finish=%q rounds=%d，期望非流式为 0、结束原因 stop", row.Stream, row.FinishReason, row.Rounds)
	}
}

// TestTruncationObservationToolFollowUp 工具续调的标志进访问日志、request.finished 与账本行；模型答完之后另问一句的只有 tool_history
func TestTruncationObservationToolFollowUp(t *testing.T) {
	const chain = `{"role":"user","content":"查一下"},{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function",` +
		`"function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"ok"}`
	for _, test := range []struct{ name, messages, flags string }{
		{"工具续调", chain, "no_tools,tool_followup,tool_history"},
		{"答完之后另问", chain + `,{"role":"assistant","content":"查到了"},{"role":"user","content":"谢谢"}`, "no_tools,tool_history"},
	} {
		service := observeService(t, longFrames("好的。", 1, [3]int64{10, 5, 15}))
		entry := observeBody(t, service, `{"model":"`+testRuntimeModel+`","messages":[`+test.messages+`]}`)
		if entry.Error != "" || entry.RequestFlags != test.flags {
			t.Fatalf("%s：访问日志 error=%q flags=%q，期望 %q", test.name, entry.Error, entry.RequestFlags, test.flags)
		}
		data, _, _ := finishedRequestLog(entry)
		if row := requestRow(entry, time.Now()); data.RequestFlags != test.flags || row.ReqFlags != test.flags {
			t.Fatalf("%s：request.finished=%q 账本行=%q，期望 %q", test.name, data.RequestFlags, row.ReqFlags, test.flags)
		}
	}
}

// TestTruncationObservationTailKind 账本与 request.finished 的 tail_kind（新口径，接上客户端预填充，open 细分）与 tail（v1 口径）并存：
// 正文以全角冒号结尾为 colon（tail 为 open）；“我来查一下：”之后交出函数调用为 call（tail 为 open）；客户端预填充了 ```json、模型写完并
// 闭合为 end（tail 看不到预填充，按栅栏行的奇偶为 fence）。都只记类别，request.finished 里没有正文与提示词
func TestTruncationObservationTailKind(t *testing.T) {
	colon := observeService(t, longFrames("下面是具体步骤：", 1, [3]int64{10, 5, 15}))
	call := &speedService{stallingService: newStallingService(), events: []speedEvent{
		{event: aistudio.Event{Kind: aistudio.EventText, Text: "我来查一下："}},
		{event: aistudio.Event{Kind: aistudio.EventToolCall, ToolCall: &aistudio.FunctionCall{ID: "call-1", Name: "lookup", Arguments: []byte(`{}`)}}},
		{event: aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}},
	}}
	called, _ := runningGenerateService(t, call, context.Background(), time.Minute, "alice@example.com")
	closed := observeService(t, longFrames("{\"a\": 1}\n```", 1, [3]int64{10, 5, 15}))
	message := func(role, content string) map[string]string {
		return map[string]string{"role": role, "content": content}
	}
	body := func(messages []map[string]string, tools bool) string {
		request := map[string]any{"model": testRuntimeModel, "stream": false, "messages": messages}
		if tools {
			request["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{
				"name": "lookup", "parameters": map[string]any{"type": "object", "properties": map[string]any{}},
			}}}
		}
		data, _ := json.Marshal(request)
		return string(data)
	}
	for _, test := range []struct {
		name, body, tail, kind string
		service                aistudio.Service
	}{
		{name: "冒号结尾", service: colon, body: body([]map[string]string{message("user", "列一下步骤")}, false), tail: "open", kind: "colon"},
		{name: "正文之后交出函数调用", service: called, body: body([]map[string]string{message("user", "查一下天气")}, true), tail: "open",
			kind: "call"},
		{name: "预填充的代码块由模型闭合", service: closed, body: body([]map[string]string{message("user", "给一个 JSON"),
			message("assistant", "```json\n")}, false), tail: "fence", kind: "end"},
	} {
		entry := observeBody(t, test.service, test.body)
		if entry.Error != "" || entry.Tail != test.tail || entry.TailKind != test.kind {
			t.Fatalf("%s：访问日志 error=%q tail=%q tail_kind=%q，期望 %q、%q", test.name, entry.Error, entry.Tail, entry.TailKind, test.tail,
				test.kind)
		}
		data, _, _ := finishedRequestLog(entry)
		encoded, _ := json.Marshal(data)
		if !strings.Contains(string(encoded), `"tail":"`+test.tail+`","tail_kind":"`+test.kind+`"`) || strings.Contains(string(encoded), "步骤") ||
			strings.Contains(string(encoded), "json") {
			t.Fatalf("%s：request.finished = %s，期望带两个结尾形态、不带正文", test.name, encoded)
		}
		if row := requestRow(entry, time.Now()); row.Tail != test.tail || row.TailKind != test.kind {
			t.Fatalf("%s：账本行 tail=%q tail_kind=%q", test.name, row.Tail, row.TailKind)
		}
	}
	// 没有观测过的请求不投影 tail_kind；零值不写
	if data, _, _ := finishedRequestLog(api.AccessLog{Path: "/v1/models", TailKind: "colon"}); data.TailKind != "" {
		t.Fatalf("没有观测过的请求不应投影 tail_kind：%+v", data)
	}
	data, _, _ := finishedRequestLog(api.AccessLog{Path: "/v1/chat/completions", Generation: true, TruncationObserved: true})
	if encoded, _ := json.Marshal(data); strings.Contains(string(encoded), "tail") {
		t.Fatalf("没有正文时不写 tail、tail_kind：%s", encoded)
	}
}

// TestTruncationFieldsOnlyOnGeneration 抗截断字段只在生成服务观测过的请求上投影：其他请求（模型列表等）与写了生成参数、却不经过生成
// 服务的请求（音频转写）的 request.finished 不带，账本的 stream、delivered 为未知（nil，写 -1）；rounds 只在大于 1 时写
func TestTruncationFieldsOnlyOnGeneration(t *testing.T) {
	for _, entry := range []api.AccessLog{
		{Method: http.MethodGet, Path: "/v1/models", Status: 200, Tail: "open", Stream: true, Rounds: 3, Recovery: "extended:extend"},
		{Method: http.MethodPost, Path: "/v1/audio/transcriptions", Status: 200, Generation: true, Tail: "open", Stream: true, Rounds: 3},
	} {
		data, _, _ := finishedRequestLog(entry)
		if data.Tail != "" || data.Stream || data.Rounds != 0 || data.Recovery != "" {
			t.Fatalf("%s：没有观测过的请求不应投影抗截断字段：%+v", entry.Path, data)
		}
		if row := requestRow(entry, time.Now()); row.Stream != nil || row.Delivered != nil {
			t.Fatalf("%s：没有观测过的请求的 stream、delivered 应为未知：%+v", entry.Path, row)
		}
	}
	entry := api.AccessLog{Method: http.MethodPost, Path: "/v1/chat/completions", Status: 200, Generation: true, TruncationObserved: true, Rounds: 1}
	if row := requestRow(entry, time.Now()); row.Stream == nil || *row.Stream || row.Delivered == nil || *row.Delivered {
		t.Fatalf("观测过的生成请求 stream、delivered 应写 0：%+v", row)
	}
	if data, _, _ := finishedRequestLog(entry); data.Rounds != 0 {
		t.Fatalf("没有续写时 rounds 不写：%+v", data)
	}
	entry.Rounds, entry.Recovery = 3, "extended:extend,extend"
	data, _, _ := finishedRequestLog(entry)
	if encoded, _ := json.Marshal(data); !strings.Contains(string(encoded), `"rounds":3,"recovery":"extended:extend,extend"`) {
		t.Fatalf("request.finished = %s，期望带轮数与结果", encoded)
	}
}

// TestFinishReasonAdviceOtherUnspecified other、unspecified 写一行原因与建议（写法同 malformed_response），其余原因不变。第 1 步的 long-
// 不因 other、unspecified 续写，建议里不承诺“加 long- 接着写”；unspecified 也可能是读不出的结束原因（可能是没有识别的拦截），不下结论
func TestFinishReasonAdviceOtherUnspecified(t *testing.T) {
	for reason, want := range map[string]string{
		"other": "上游以其他原因结束（OTHER） | 原因=上游没有给出具体理由就停止了生成，可能是输出侧审核、上游内部异常或其他未公开的原因；" +
			"已写出的内容可能没有写完，客户端经中转时多半当作正常结束或内容拦截 | 建议=重试一次；反复出现时缩短输入或换一个模型",
		"UNSPECIFIED": "上游以未指明的原因结束（FINISH_REASON_UNSPECIFIED） | 原因=上游给出结束原因 0（未指明），或本服务读不出上游的结束原因" +
			"（可能是没有识别的拦截原因）；已写出的内容可能没有写完 | 建议=重试一次；反复出现时换一个模型",
		"stop":   "",
		"safety": "",
	} {
		if got := finishReasonAdvice(reason); got != want {
			t.Errorf("%s：建议 = %q\n期望 %q", reason, got, want)
		}
	}
}

// observerService 在生成时调用 run（拿到挂着访问日志的请求上下文），之后交出一段正文并按 max_tokens 结束
type observerService struct {
	run func(ctx context.Context)
}

func (service *observerService) Models(context.Context) ([]aistudio.Model, error) { return nil, nil }

func (service *observerService) CountTokens(context.Context, aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	return aistudio.TokenCount{}, nil
}

func (service *observerService) Generate(ctx context.Context, _ aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	service.run(ctx)
	events := make(chan aistudio.Event, 2)
	events <- aistudio.Event{Kind: aistudio.EventText, Text: "已写出的内容"}
	events <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "max_tokens"}
	close(events)
	return events, nil
}

// TestLongOutputObserverRecovery long- 续写进度接收方把合并进回复的轮数与 extended 写进访问日志：发过延长轮时为 extended 加每个延长轮
// 一个 extend；发送阶段失败的一轮不算，输出中途失败的一轮算。续写失败的日志行末尾附上这一轮最后一个带内容的帧的形态
func TestLongOutputObserverRecovery(t *testing.T) {
	shape := "断流前最后一帧：角色=有 | 用量=无 | 生成标记=有 | 结束原因=无 | 片段=1 | 正文=312 字节"
	for _, test := range []struct {
		name     string
		progress []aistudio.ContinuationProgress
		rounds   int
		recovery string
	}{
		{name: "只有一轮", progress: []aistudio.ContinuationProgress{{Stage: aistudio.ContinuationRoundEnd, Round: 1}}, rounds: 1},
		{name: "三轮", progress: []aistudio.ContinuationProgress{
			{Stage: aistudio.ContinuationRoundEnd, Round: 1, Next: true}, {Stage: aistudio.ContinuationRoundEnd, Round: 2, Next: true},
			{Stage: aistudio.ContinuationRoundEnd, Round: 3},
		}, rounds: 3, recovery: "extended:extend,extend"},
		{name: "第 3 轮发送失败", progress: []aistudio.ContinuationProgress{
			{Stage: aistudio.ContinuationRoundEnd, Round: 1, Next: true}, {Stage: aistudio.ContinuationRoundEnd, Round: 2, Next: true},
			{Stage: aistudio.ContinuationFailed, Round: 3, Sending: true, Stop: "续写第 3 轮发送失败，按 max_tokens 结束（已输出的内容完整返回）"},
		}, rounds: 2, recovery: "extended:extend"},
		{name: "第 2 轮输出中断", progress: []aistudio.ContinuationProgress{
			{Stage: aistudio.ContinuationRoundEnd, Round: 1, Next: true},
			{Stage: aistudio.ContinuationFailed, Round: 2, Mode: aistudio.ContinuationSimulated, Output: 120, Total: 300, Uncounted: 20, FrameShape: shape,
				Stop: "续写第 2 轮输出中断，按 max_tokens 结束（已输出的内容完整返回）"},
		}, rounds: 2, recovery: "extended:extend"},
		// 抗截断的最终结果覆盖 RoundEnd 按延长轮写的 extended（救援轮救回时账本记 recovered，不是 extended:extend）
		{name: "救援轮救回", progress: []aistudio.ContinuationProgress{
			{Stage: aistudio.ContinuationRoundEnd, Round: 1, Next: true, Trigger: "idle"},
			{Stage: aistudio.ContinuationRoundEnd, Round: 2},
			{Stage: aistudio.ContinuationResult, Round: 2, Result: "recovered", Recovery: "recovered:idle", Rescues: 1, Finish: "stop"},
		}, rounds: 2, recovery: "recovered:idle"},
		// 空的最终结果（只用于清除登记的结束函数）不改访问日志
		{name: "空的最终结果", progress: []aistudio.ContinuationProgress{
			{Stage: aistudio.ContinuationRoundEnd, Round: 1, Next: true}, {Stage: aistudio.ContinuationRoundEnd, Round: 2},
			{Stage: aistudio.ContinuationResult, Finish: "stop"},
		}, rounds: 2, recovery: "extended:extend"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				service, _ := firstEventTestService(t, &pacedService{}, 0, "alice@example.com")
				upstream := &observerService{run: func(ctx context.Context) {
					gc := newGenerateContext(service.lifecycle, time.Now(), time.Second, 2*time.Second)
					defer gc.cancel()
					if !gc.beginStreaming() {
						t.Error("切到首事件后失败")
						return
					}
					observer := service.continuationObserver(continuationAttempt{
						requestID: "req-observer", accountLabel: "alice@example.com", phase: gc, activity: &upstreamActivity{}, ctx: ctx,
					})
					for _, progress := range test.progress {
						if progress.Next {
							progress.Interrupt = func(error) {}
						}
						observer(progress)
					}
				}}
				entry := observeRequest(t, upstream, false, "写一篇长文")
				if entry.Rounds != test.rounds || entry.Recovery != test.recovery {
					t.Fatalf("访问日志 rounds=%d recovery=%q，期望 %d %q", entry.Rounds, entry.Recovery, test.rounds, test.recovery)
				}
				if test.name == "第 2 轮输出中断" {
					want := "自动续写 | 续写第 2 轮输出中断，按 max_tokens 结束（已输出的内容完整返回） | 方式=" + aistudio.ContinuationSimulated +
						" | 累计输出=120（其中 20 不计入总上限） | 总上限=300 | 原因= | " + shape
					if progressCount(service, want) != 1 {
						t.Fatalf("续写失败的日志行应写明不计入总上限的输出、附帧形态：%v", serviceLogMessages(service.requests))
					}
				}
			})
		})
	}
}

// TestTruncationDeliveryBeforeErrorEvent 交出正文后上游流内出错、事件流在错误之后迟迟不关闭：API 层收到错误事件就写访问日志，
// delivered、out_bytes、tail 必须在错误事件交给下游之前写好（forwardEvents 的 publishResult），不能等事件流关闭后的兜底写入
func TestTruncationDeliveryBeforeErrorEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &lingeringService{events: []aistudio.Event{
			{Kind: aistudio.EventText, Text: "半截"},
			{Kind: aistudio.EventError, Err: errors.New("上游流内错误")},
		}, closeDelay: 300 * time.Millisecond, exited: make(chan struct{})}
		service, _ := runningGenerateService(t, upstream, context.Background(), 200*time.Millisecond, "alice@example.com")
		// 断言失败提前结束时也等上游退出（见 TestAccessLogResultBeforeErrorEvent）
		t.Cleanup(func() {
			select {
			case <-upstream.exited:
			case <-time.After(5 * time.Second):
			}
		})
		entry := observeRequest(t, service, true, "hi")
		if entry.Error == "" || !entry.Delivered || entry.OutBytes != int64(len("半截")) || entry.Tail != "open" {
			t.Fatalf("访问日志 error=%q delivered=%t out_bytes=%d tail=%q，期望错误事件之前已写入交出观测", entry.Error, entry.Delivered,
				entry.OutBytes, entry.Tail)
		}
		<-upstream.exited
	})
}

// longOutputService 把经过它的请求标成 long-（协议层解析前缀后的样子），交给生成服务
type longOutputService struct{ *trackedService }

func (service longOutputService) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	request.LongOutput, request.LongOutputDefaultTokens = true, 356
	return service.trackedService.Generate(ctx, request)
}

// TestTruncationLongOutputWiring 经生成服务真实接线的 long- 请求（generateForModel 把请求上下文交给续写进度接收方）：第一轮写到单轮上限、
// 发过一个延长轮时，访问日志带 rounds=2、recovery=extended:extend，请求标志带 long
func TestTruncationLongOutputWiring(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := observeService(t, longFrames("第一轮。", 2, [3]int64{10, 100, 110}), longFrames("第二轮。", 1, [3]int64{10, 50, 60}))
		entry := observeRequest(t, longOutputService{service}, false, "写一篇长文")
		if entry.Error != "" || entry.Rounds != 2 || entry.Recovery != "extended:extend" || entry.RequestFlags != "long,no_tools" {
			t.Fatalf("访问日志 error=%q rounds=%d recovery=%q flags=%q，期望 2 轮、extended:extend", entry.Error, entry.Rounds, entry.Recovery,
				entry.RequestFlags)
		}
	})
}

// guardPacedService 是降级判定测试的假上游：依次交出 events（ProviderModel 为空的按请求的模型），第二个事件之前隔 gap，之后关闭事件流
type guardPacedService struct {
	events []aistudio.Event
	gap    time.Duration
}

func (service *guardPacedService) Models(context.Context) ([]aistudio.Model, error) { return nil, nil }

func (service *guardPacedService) CountTokens(context.Context, aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	return aistudio.TokenCount{}, nil
}

func (service *guardPacedService) Generate(ctx context.Context, _ aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	events := make(chan aistudio.Event, 1)
	go func() {
		defer close(events)
		for index, event := range service.events {
			if index == 1 {
				time.Sleep(service.gap)
			}
			if event.ProviderModel == "" {
				event.ProviderModel = testRuntimeModel
			}
			select {
			case events <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	return events, nil
}

// TestTruncationDowngradeRejectedDelivery 开了降级判定时 forwardEvents 的下游是判定闸门，访问日志的交出观测按闸门实际放给协议层的内容写，
// 不按交给闸门的事件：非流式在上游结束后按整段速度复核为降级，缓存的正文整段丢弃、客户端只收到错误，按没有交出写（delivered=false、
// out_bytes=0、tail 为空）；快速模式先放出了思考、正文缓存时上游标明了别的模型，已交出为是、正文字节数与结尾形态按没有正文写。
// 还没判定时上游出错（upstreamFailed 同样丢弃缓存的正文）与判为降级同一口径：严格模式与非流式按没有交出写，快速模式先放出了思考的已交出为是
func TestTruncationDowngradeRejectedDelivery(t *testing.T) {
	// failed 为还没判定（判定窗口不足 2.5 秒）时上游出错的事件序列，head 为排在正文前面的事件
	failed := func(head ...aistudio.Event) []aistudio.Event {
		return append(head,
			aistudio.Event{Kind: aistudio.EventText, Text: "开头", UpstreamOutputTokens: 10},
			aistudio.Event{Kind: aistudio.EventText, Text: "半截正文", UpstreamOutputTokens: 20},
			aistudio.Event{Kind: aistudio.EventError, Err: errors.New("stream closed before finish")})
	}
	const rejected, upstreamFailed = "因降级拒绝", "stream closed before finish"
	for _, test := range []struct {
		name      string
		stream    bool
		fast      bool
		events    []aistudio.Event
		gap       time.Duration
		err       string
		delivered bool
	}{
		// 0.9 秒内新增 390 token：判定窗口不足 2.5 秒、流中不判定，结束时复核约 430 tok/s，判为降级
		{name: "非流式结束时复核为降级", events: []aistudio.Event{
			{Kind: aistudio.EventText, Text: "开头", UpstreamOutputTokens: 10},
			{Kind: aistudio.EventText, Text: "很长的一段正文", UpstreamOutputTokens: 400},
			{Kind: aistudio.EventFinish, FinishReason: "stop"},
		}, gap: 900 * time.Millisecond, err: rejected},
		{name: "快速模式放出思考后判为降级", stream: true, fast: true, events: []aistudio.Event{
			{Kind: aistudio.EventReasoning, Text: "想一想"},
			{Kind: aistudio.EventText, Text: "降级模型写的正文", ProviderModel: "test-flash-lite"},
			{Kind: aistudio.EventFinish, FinishReason: "stop"},
		}, err: rejected, delivered: true},
		{name: "严格模式未判定时上游出错", stream: true, events: failed(), gap: 100 * time.Millisecond, err: upstreamFailed},
		{name: "非流式未判定时上游出错", events: failed(), gap: 100 * time.Millisecond, err: upstreamFailed},
		{name: "快速模式放出思考后未判定时上游出错", stream: true, fast: true, events: failed(aistudio.Event{Kind: aistudio.EventReasoning, Text: "想一想"}),
			gap: 100 * time.Millisecond, err: upstreamFailed, delivered: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			saved := conversationMemory
			conversationMemory = &downgradeMemory{entries: make(map[string][]downgradeMemoryEntry)}
			t.Cleanup(func() { conversationMemory = saved })
			synctest.Test(t, func(t *testing.T) {
				service, _ := runningGenerateService(t, &guardPacedService{events: test.events, gap: test.gap}, context.Background(),
					time.Minute, "alice@example.com")
				guard := config.DefaultDowngradeGuard()
				guard.Enabled, guard.Models, guard.FastMode = true, []string{testRuntimeModel}, test.fast
				service.setDowngradeGuard(guard)
				entry := observeRequest(t, service, test.stream, "写一段话")
				// 判为降级时闸门把错误交给协议层就返回，forwardEvents 可能稍后才读到结束事件并登记模型资格的后台写入，晚于清理里的
				// pool.WaitBackground：先等气泡内的协程都停下再清理，免得写入与删除账户目录交错
				synctest.Wait()
				if !strings.Contains(entry.Error, test.err) || test.err == upstreamFailed && strings.Contains(entry.Error, rejected) {
					t.Fatalf("访问日志 error=%q，期望以 %q 结束", entry.Error, test.err)
				}
				if entry.Delivered != test.delivered || entry.OutBytes != 0 || entry.Tail != "" {
					t.Fatalf("访问日志 delivered=%t out_bytes=%d tail=%q，期望 delivered=%t、没有正文", entry.Delivered, entry.OutBytes,
						entry.Tail, test.delivered)
				}
			})
		})
	}
}

// TestDowngradeGatePublishDelivery 判定闸门改写交出观测：没有判定为降级时照 forwardEvents 的统计写；判定为降级、什么都没放出时按没有交出写，
// 之后 forwardEvents 再写也不改回来；只放出过思考时已交出为是、正文字节数与两个结尾形态（tail、tail_kind）按没有正文写（都清空）；
// 放出过正文时照统计写（判定在 forwardEvents 写完之后才出来时也不改掉）。判定前上游出错丢弃缓存（setDiscarded）与判定为降级同一口径
func TestDowngradeGatePublishDelivery(t *testing.T) {
	thought := aistudio.Event{Kind: aistudio.EventReasoning, Text: "想一想"}
	text := aistudio.Event{Kind: aistudio.EventText, Text: "正文"}
	for _, test := range []struct {
		name      string
		passed    []aistudio.Event
		reject    bool
		discard   bool
		delivered bool
		outBytes  int64
		tail      string
	}{
		{name: "没有判定为降级", delivered: true, outBytes: 12, tail: "open"},
		{name: "判定为降级、什么都没放出", reject: true},
		{name: "判定为降级、只放出过思考", passed: []aistudio.Event{thought}, reject: true, delivered: true},
		{name: "判定为降级、放出过正文", passed: []aistudio.Event{thought, text}, reject: true, delivered: true, outBytes: 12, tail: "open"},
		{name: "丢弃缓存、什么都没放出", discard: true},
		{name: "丢弃缓存、只放出过思考", passed: []aistudio.Event{thought}, discard: true, delivered: true},
		{name: "丢弃缓存、放出过正文", passed: []aistudio.Event{thought, text}, discard: true, delivered: true, outBytes: 12, tail: "open"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// again 为判定之后 forwardEvents 又写了一次（为假时判定在 forwardEvents 写完之后才出来）：两种先后结果相同
			for _, again := range []bool{false, true} {
				upstream := &observerService{run: func(ctx context.Context) {
					gate := &downgradeGate{clientCtx: ctx}
					for _, event := range test.passed {
						gate.markPassed(event)
					}
					gate.publishDelivery(ctx, true, 12, "open", "colon")
					if test.reject {
						gate.setRejected(&aistudio.ModelDowngradedError{Model: testRuntimeModel})
					}
					if test.discard {
						gate.setDiscarded()
					}
					if again {
						gate.publishDelivery(ctx, true, 12, "open", "colon")
					}
				}}
				entry := observeRequest(t, upstream, false, "hi")
				kind := ""
				if test.tail != "" {
					kind = "colon"
				}
				if entry.Delivered != test.delivered || entry.OutBytes != test.outBytes || entry.Tail != test.tail || entry.TailKind != kind {
					t.Fatalf("again=%t：访问日志 delivered=%t out_bytes=%d tail=%q tail_kind=%q，期望 %t %d %q %q", again, entry.Delivered,
						entry.OutBytes, entry.Tail, entry.TailKind, test.delivered, test.outBytes, test.tail, kind)
				}
			}
		})
	}
}

// TestTruncationTranscriptionUnobserved 音频转写也写生成参数（访问日志 generation 为真），却不经过生成服务：账本的 stream、delivered
// 写 -1（未知），不写成 0
func TestTruncationTranscriptionUnobserved(t *testing.T) {
	service, _ := firstEventTestService(t, &pacedService{}, 0, "alice@example.com")
	admin := &accessLogCapture{}
	handler := api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin})
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	_ = form.WriteField("model", testRuntimeModel)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", `form-data; name="file"; filename="a.wav"`)
	header.Set("Content-Type", "audio/wav")
	part, _ := form.CreatePart(header)
	_, _ = part.Write([]byte("RIFF0000WAVEfmt "))
	_ = form.Close()
	request := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &body)
	request.Header.Set("Authorization", "Bearer sk-test")
	request.Header.Set("Content-Type", form.FormDataContentType())
	handler.ServeHTTP(httptest.NewRecorder(), request)
	admin.mu.Lock()
	entries := append([]api.AccessLog(nil), admin.entries...)
	admin.mu.Unlock()
	if len(entries) != 1 || !entries[0].Generation || entries[0].TruncationObserved {
		t.Fatalf("访问日志 = %+v，期望一条写了生成参数、没有经过生成服务的转写请求", entries)
	}
	if row := requestRow(entries[0], time.Now()); row.Stream != nil || row.Delivered != nil {
		t.Fatalf("转写请求账本 stream=%v delivered=%v，期望未知（-1）", row.Stream, row.Delivered)
	}
}
