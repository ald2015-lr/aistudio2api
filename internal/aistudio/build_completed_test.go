package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Build 通道“回答已完整后断开按完成”（抗截断第 4 步 at4a，docs/anti-truncation.md 判定表第 15 行、第 5 节第 4 步“先单独测”）：完成 chunk 的
// finishReason 为 STOP、之后没有再交出内容时，读流出错、断开、EOF 异常或流尾报错按正常完成；对所有经 Build 的请求生效（普通请求原先按断流
// 重发或对外报错，是方案要修的误报），long-、full- 请求同样不续写

// buildTestClient 返回 Build 通道用的 Client（模型 test，单轮上限 65536，支持函数调用）；unary 为只限付费权益的模型（经单次代理调用）
func buildTestClient(t *testing.T, upstream ProtectedTransport, unary bool) *Client {
	t.Helper()
	client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
	if err != nil {
		t.Fatal(err)
	}
	model := Model{
		ID: "test", Methods: []string{"generateContent"}, InputTokenLimit: 1048576, OutputTokenLimit: 65536,
		Capabilities: map[string]bool{"chat_model": true, "function_declarations": true},
	}
	if unary {
		model.AccessModes = []int64{int64(BenefitTierUltra)}
		if !buildUsesUnary(model) {
			t.Fatal("只限付费权益的模型在 Build 通道应走单次调用")
		}
	}
	client.catalogs["alice@example.com"] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{"test": {model: model, defaults: GenerationDefaults{MaxOutputTokens: 65536}}}}
	return client
}

// buildTestContext 在 ctx 上挂 Build 通道的租约
func buildTestContext(ctx context.Context) context.Context {
	return ContextWithAccountLease(ctx, &AccountLease{channel: ChannelBuild, account: &Account{ID: "alice@example.com"}})
}

// buildTextChunk、buildStopChunk 为带正文的 chunk 与只带 finishReason=STOP 与用量的完成 chunk
func buildTextChunk(text string) string {
	return buildPlainChunk(`{"text":`+jsonQuote(text)+`}`, "")
}

func buildStopChunk() string {
	return `{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":4,"totalTokenCount":16}}`
}

// jsonQuote 返回字符串的 JSON 写法
func jsonQuote(text string) string {
	quoted, _ := json.Marshal(text)
	return string(quoted)
}

// TestDecodeBuildStreamCompletedBreak 解码层：完成 chunk stop 之后两块之间干净结束、读流出错、下一块读到一半出错、流尾读到一半出错时按正常完成
// （返回 nil，事件与正常结束相同，读流中断记在 streamBreak）；流尾为上游错误（5xx、429）时记在 trailerAfterStop；结束原因不是 stop、没有完成 chunk、
// 完成 chunk 之后又交出了内容、JSON 语法错误时照旧报错
func TestDecodeBuildStreamCompletedBreak(t *testing.T) {
	ctx := context.Background()
	head := "[[" + buildPlainItems(buildTextChunk("完整的回答。"), buildStopChunk())
	decode := func(source io.Reader) ([]Event, *BuildStreamDecoder, error) {
		decoder := &BuildStreamDecoder{}
		var events []Event
		err := DecodeBuildStream(source, decoder, func(event Event) error {
			events = append(events, event)
			return nil
		})
		return events, decoder, err
	}
	normal, _, err := decode(strings.NewReader(head + "]]"))
	if err != nil || len(normal) != 3 || normal[2].Kind != EventFinish || normal[2].FinishReason != "stop" {
		t.Fatalf("正常结束：事件 = %+v，错误 = %v", normal, err)
	}
	for _, test := range []struct {
		name, path string
		source     io.Reader
		cause      error
	}{
		{name: "两块之间干净结束", path: "$[0]", source: streamSource(ctx, newOnceErrorBody(nil, head)), cause: io.EOF},
		{name: "两块之间读流出错", path: "$[0]", source: streamSource(ctx, newOnceErrorBody(syscall.ECONNRESET, head)), cause: syscall.ECONNRESET},
		{name: "两块之间浏览器断开", path: "$[0]", source: streamSource(ctx, newOnceErrorBody(breakBiDiLost, head)), cause: breakBiDiLost},
		{name: "下一块读到一半出错", path: "$[0][2]", source: streamSource(ctx, newOnceErrorBody(syscall.ECONNRESET, head+`,["{\"cand`)), cause: syscall.ECONNRESET},
		{name: "下一块读到一半干净结束", path: "$[0][2]", source: streamSource(ctx, newOnceErrorBody(nil, head+`,["{\"cand`)), cause: io.ErrUnexpectedEOF},
		{name: "流尾读到一半出错", path: "$", source: streamSource(ctx, newOnceErrorBody(syscall.ECONNRESET, head+`],[13`)), cause: syscall.ECONNRESET},
	} {
		events, decoder, err := decode(test.source)
		brk := decoder.streamBreak
		if err != nil || !reflect.DeepEqual(events, normal) || brk == nil || brk.method != buildProxyStreamedMethod || brk.after != "完成帧之后" ||
			brk.path != test.path || !errors.Is(brk.cause, test.cause) || decoder.trailerAfterStop != nil {
			t.Fatalf("%s：错误 = %v，事件 = %v，读流中断 = %+v", test.name, err, eventKinds(events), brk)
		}
		if note := brk.note(0); !strings.HasPrefix(note, streamBreakNote+" | 方法=ProxyStreamedCall | 情形=完成帧之后 | 位置="+test.path+" | 原错误=") {
			t.Fatalf("%s：WARN = %q", test.name, note)
		}
	}
	for _, test := range []struct {
		trailer string
		status  int
	}{{`[13,"internal error"]`, http.StatusInternalServerError}, {`[14,"unavailable"]`, http.StatusServiceUnavailable}, {`[8,"Resource has been exhausted (e.g. check quota)."]`, http.StatusTooManyRequests}} {
		events, decoder, err := decode(strings.NewReader(head + "]," + test.trailer + "]"))
		var rpcError *RPCError
		if err != nil || !reflect.DeepEqual(events, normal) || decoder.streamBreak != nil || decoder.trailerAfterStop == nil ||
			!errors.As(decoder.trailerAfterStop.Err, &rpcError) || rpcError.StatusCode != test.status {
			t.Fatalf("流尾 %s：错误 = %v，记下 %+v", test.trailer, err, decoder.trailerAfterStop)
		}
	}
	// 不放宽：结束原因不是 stop、没有完成 chunk、完成 chunk 之后又交出了内容、JSON 语法错误、流尾状态形状不对
	maxTokens := "[[" + buildPlainItems(buildPlainChunk(`{"text":"写到上限"}`, "MAX_TOKENS"))
	unfinished := "[[" + buildPlainItems(buildTextChunk("写到一半"))
	afterFinish := head + "," + buildPlainItems(buildTextChunk("完成之后又来一段"))
	for _, test := range []struct {
		name   string
		source io.Reader
	}{
		{name: "写到上限之后断开", source: streamSource(ctx, newOnceErrorBody(syscall.ECONNRESET, maxTokens))},
		{name: "写到上限之后流尾 503", source: strings.NewReader(maxTokens + `],[14,"unavailable"]]`)},
		{name: "没有完成 chunk 断开", source: streamSource(ctx, newOnceErrorBody(syscall.ECONNRESET, unfinished))},
		{name: "完成 chunk 之后又有正文再断开", source: streamSource(ctx, newOnceErrorBody(syscall.ECONNRESET, afterFinish))},
		{name: "完成 chunk 之后又有正文、流尾 503", source: strings.NewReader(afterFinish + `],[14,"unavailable"]]`)},
		{name: "JSON 语法错误", source: strings.NewReader(head + "}")},
		{name: "流尾不是数组", source: strings.NewReader(head + `],"weird"]`)},
	} {
		_, decoder, err := decode(test.source)
		if err == nil || decoder.streamBreak != nil || decoder.trailerAfterStop != nil {
			t.Fatalf("%s：应照旧报错，错误 = %v，读流中断 = %+v，流尾 = %+v", test.name, err, decoder.streamBreak, decoder.trailerAfterStop)
		}
	}
}

// TestDecodeBuildStreamPlainStartBreak 普通请求（没有续写计划的解码器）在响应开头的左括号读流出错或提前结束（零字节就连接重置、浏览器无回应、干净结束，
// 响应列表的左括号读到一半）时报错写法不变：不带原错误的“根值不是数组”“响应列表不是数组”（续写循环另按原错误分类，见 TestBuildRescueParityStartBreak）；
// 写到上限之后两块之间断开照旧报带原错误的“响应列表没有正常结束”位置的错误，不按完成处理
func TestDecodeBuildStreamPlainStartBreak(t *testing.T) {
	stall := fmt.Errorf("等待回复超时: %w", context.DeadlineExceeded)
	for _, test := range []struct {
		name, want string
		source     io.Reader
	}{
		{name: "零字节连接重置", want: "AI Studio ProxyStreamedCall 协议位置 $: 根值不是数组", source: &interruptedBody{data: strings.NewReader("")}},
		{name: "零字节浏览器无回应", want: "AI Studio ProxyStreamedCall 协议位置 $: 根值不是数组", source: &parityFailBody{data: strings.NewReader(""), err: stall}},
		{name: "零字节干净结束", want: "AI Studio ProxyStreamedCall 协议位置 $: 根值不是数组", source: strings.NewReader("")},
		{name: "响应列表的左括号读到一半", want: "AI Studio ProxyStreamedCall 协议位置 $[0]: 响应列表不是数组", source: &interruptedBody{data: strings.NewReader(`["`)}},
	} {
		decoder := &BuildStreamDecoder{}
		err := DecodeBuildStream(test.source, decoder, func(Event) error { return nil })
		if err == nil || err.Error() != test.want || errors.Unwrap(err) != nil || decoder.streamBreak != nil {
			t.Fatalf("%s：错误 = %v（期望 %q，不带原错误）", test.name, err, test.want)
		}
	}
	decoder := &BuildStreamDecoder{}
	maxTokens := "[[" + buildPlainItems(buildPlainChunk(`{"text":"写到上限"}`, "MAX_TOKENS"))
	err := DecodeBuildStream(&interruptedBody{data: strings.NewReader(maxTokens)}, decoder, func(Event) error { return nil })
	if err == nil || err.Error() != "AI Studio ProxyStreamedCall 协议位置 $[0]: connection reset by peer" || !errors.Is(err, syscall.ECONNRESET) || decoder.streamBreak != nil {
		t.Fatalf("写到上限之后两块之间断开应照旧报错：%v", err)
	}
}

// TestDecodeBuildUnaryCompletedBreak 单次代理调用：读响应体出错、但已读到的是一个完整的响应且带完成 chunk stop 时按正常完成（事件照常交出，读流中断
// 记在 streamBreak）；读到一半、或结束原因不是 stop 时照旧报错，错误写法与原来相同（“读取 AI Studio ProxyUnaryCall: <原错误>”），错误链上是原错误
func TestDecodeBuildUnaryCompletedBreak(t *testing.T) {
	complete := buildPlainUnary(buildPlainChunk(`{"text":"完整的回答。"}`, "STOP"))
	decode := func(body io.Reader) ([]Event, *BuildStreamDecoder, error) {
		decoder := &BuildStreamDecoder{}
		var events []Event
		err := DecodeBuildUnary(body, decoder, func(event Event) error {
			events = append(events, event)
			return nil
		})
		return events, decoder, err
	}
	normal, _, err := decode(strings.NewReader(complete))
	if err != nil || len(normal) != 3 {
		t.Fatalf("正常结束：%+v %v", normal, err)
	}
	events, decoder, err := decode(newOnceErrorBody(syscall.ECONNRESET, complete))
	if brk := decoder.streamBreak; err != nil || !reflect.DeepEqual(events, normal) || brk == nil || brk.method != buildProxyUnaryMethod ||
		brk.path != "$" || !errors.Is(brk.cause, syscall.ECONNRESET) || brk.err.Error() != "读取 AI Studio ProxyUnaryCall: connection reset by peer" {
		t.Fatalf("完整响应之后读流出错：错误 = %v，事件 = %v，读流中断 = %+v", err, eventKinds(events), decoder.streamBreak)
	}
	for _, body := range []string{complete[:len(complete)/2], buildPlainUnary(buildPlainChunk(`{"text":"写到上限"}`, "MAX_TOKENS")), buildPlainUnary(buildTextChunk("没有完成"))} {
		events, decoder, err := decode(newOnceErrorBody(syscall.ECONNRESET, body))
		var unaryRead *buildUnaryReadError
		if err == nil || err.Error() != "读取 AI Studio ProxyUnaryCall: connection reset by peer" || !errors.Is(err, syscall.ECONNRESET) ||
			!errors.As(err, &unaryRead) || len(events) != 0 || decoder.streamBreak != nil {
			t.Fatalf("应照旧报错：错误 = %v，事件 = %v", err, eventKinds(events))
		}
		if cause, _ := generationCause(context.Background(), err, nil, nil); cause != "conn_reset" {
			t.Fatalf("单次调用读流出错的中断原因 = %q，期望按原错误分类为 conn_reset", cause)
		}
	}
}

// buildBreakRun 为一次经 Build 通道的 Generate：返回事件、请求日志说明与发送次数
func buildBreakRun(t *testing.T, unary bool, request GenerateRequest, responses ...func() (*RPCResponse, error)) ([]Event, *noteRecorder, int) {
	t.Helper()
	upstream := &regenUpstream{responses: responses}
	notes := &noteRecorder{}
	ctx := buildTestContext(ContextWithRegenerationBudget(notes.context(context.Background()), NewRegenerationBudget()))
	events, err := buildTestClient(t, upstream, unary).Generate(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	return collectEvents(t, events), notes, upstream.calls()
}

// buildBreakRequest 为经 Build 发送的请求：prefix 为 long-、full- 或空（普通请求，客户端给出的上限 8192）。总上限 8192 一轮就够（只救援的计划）
func buildBreakRequest(prefix string) GenerateRequest {
	request := regenRequest("test")
	limit := int64(8192)
	request.Config.MaxOutputTokens = &limit
	request.LongOutput, request.FullOutput, request.LongOutputDefaultTokens = prefix == "long-", prefix == "full-", 8192
	return request
}

// TestBuildCompletedBreakGenerate 经 Client.Generate 走 Build 通道（流式与单次调用；普通请求与 long-、full- 各一）：完成 chunk stop 之后两块之间
// 干净结束（EOF）、读流出错、流尾读到一半出错、单次调用读完响应后出错：只发送 1 次、不续写、不重发，交给下游的事件与正常结束逐事件相同（full-
// 一次放出），写一行 WARN（续写循环里另带“续写轮次=1”）；流尾 5xx、429：结束事件照常是 stop，流尾错误挂在 CompletedTrailer 上（生成服务据此写 WARN、
// 照流内错误处理账号状态，429 写冷却），没有错误事件。long- 的回复照指令带结束标记（结尾的标记删掉，不发核对轮）；full- 自第 4 步 at4b 起在 Build
// 上同样包裹（ANY + ["final"]），回复为一个 more=false 的 final 调用（还原成正文，按写完了结束）
func TestBuildCompletedBreakGenerate(t *testing.T) {
	for _, prefix := range []string{"", "long-", "full-"} {
		text := "完整的回答。"
		if prefix != "" {
			// 加了结束标记规则的请求：听话的模型在结尾写 [[END]]
			text += "\n[[END]]"
		}
		part := `{"text":` + jsonQuote(text) + `}`
		if prefix == "full-" {
			// 包裹的 full-：模型只能输出 final 调用
			part = `{"functionCall":{"name":"final","args":{"content":"完整的回答。","more":false}}}`
		}
		items := buildPlainItems(buildPlainChunk(part, ""), buildStopChunk())
		unaryBody := buildPlainUnary(buildPlainChunk(part, "STOP"))
		round := ""
		if prefix != "" {
			round = " | 续写轮次=1"
		}
		for _, unary := range []bool{false, true} {
			normalResponse := streamResponse("[[" + items + "]]")
			if unary {
				normalResponse = streamResponse(unaryBody)
			}
			normal, normalNotes, calls := buildBreakRun(t, unary, buildBreakRequest(prefix), normalResponse)
			if calls != 1 || summarizeLong(normal).text != "完整的回答。" || rescueFinish(normal).FinishReason != "stop" || normalNotes.count(streamBreakNote) != 0 {
				t.Fatalf("%s unary=%v 正常结束：发送 %d 次，事件 %+v", prefix, unary, calls, normal)
			}
			type breakCase struct {
				name     string
				response func() (*RPCResponse, error)
				note     string
			}
			cases := []breakCase{
				{name: "两块之间干净结束", response: onceErrorResponse(nil, "[["+items), note: "方法=ProxyStreamedCall | 情形=完成帧之后 | 位置=$[0]" + round + " | 原错误=EOF"},
				{name: "两块之间读流出错", response: onceErrorResponse(syscall.ECONNRESET, "[["+items),
					note: "方法=ProxyStreamedCall | 情形=完成帧之后 | 位置=$[0]" + round + " | 原错误=connection reset by peer"},
				{name: "流尾读到一半出错", response: onceErrorResponse(syscall.ECONNRESET, "[["+items+"],[13"),
					note: "方法=ProxyStreamedCall | 情形=完成帧之后 | 位置=$" + round + " | 原错误=connection reset by peer"},
			}
			if unary {
				cases = []breakCase{{name: "单次调用读完响应后出错", response: onceErrorResponse(syscall.ECONNRESET, unaryBody),
					note: "方法=ProxyUnaryCall | 情形=完成帧之后 | 位置=$" + round + " | 原错误=connection reset by peer"}}
			}
			for _, test := range cases {
				got, notes, calls := buildBreakRun(t, unary, buildBreakRequest(prefix), test.response, streamResponse("不应再发"))
				if calls != 1 || !reflect.DeepEqual(stripReceived(got), stripReceived(normal)) {
					t.Fatalf("%s %s：发送 %d 次，事件 %+v，期望与正常结束相同 %+v", prefix, test.name, calls, got, normal)
				}
				if want := streamBreakNote + " | " + test.note; notes.count(want) != 1 || notes.count(streamBreakNote) != 1 {
					t.Fatalf("%s %s：说明 = %v，期望一行 %q", prefix, test.name, notes.notes, want)
				}
			}
			if unary {
				// 单次调用没有流尾状态
				continue
			}
			for _, trailer := range []struct {
				body   string
				status int
			}{{`[13,"internal error"]`, http.StatusInternalServerError}, {`[8,"Resource has been exhausted (e.g. check quota)."]`, http.StatusTooManyRequests}} {
				got, notes, calls := buildBreakRun(t, false, buildBreakRequest(prefix), streamResponse("[["+items+"],"+trailer.body+"]"), streamResponse("不应再发"))
				finish := rescueFinish(got)
				var completed *CompletedTrailerError
				var rpcError *RPCError
				if calls != 1 || len(summarizeLong(got).errs) != 0 || summarizeLong(got).text != "完整的回答。" || finish.FinishReason != "stop" ||
					finish.ProviderReason != "" || !errors.As(finish.CompletedTrailer, &completed) || completed.Finish != "" ||
					!errors.As(completed, &rpcError) || rpcError.StatusCode != trailer.status || finish.TrailingError != nil {
					t.Fatalf("%s 流尾 %d：发送 %d 次，事件 %+v", prefix, trailer.status, calls, got)
				}
				if notes.count(streamBreakNote) != 0 || notes.count("同账号重新生成") != 0 {
					t.Fatalf("%s 流尾 %d：不应写读流中断或重新生成：%v", prefix, trailer.status, notes.notes)
				}
			}
		}
	}
}

// TestBuildCompletedTrailerNotDelivered 普通 Build 请求的完成 chunk stop 之前没有可见正文（空回复）、之后流尾 429：回答谈不上完整，照原来的错误处理
// （交出流尾的上游错误，不挂 CompletedTrailer）；已交出函数调用、完成 chunk stop 之后流尾 500：与 Playground 抗截断范围内相同按回答已完整处理
// （CompletedTrailer，不再经 trailingAfterCall 写“函数调用之后”）
func TestBuildCompletedTrailerNotDelivered(t *testing.T) {
	empty := "[[" + buildPlainItems(buildStopChunk()) + `],[8,"Resource has been exhausted (e.g. check quota)."]]`
	got, _, _ := buildBreakRun(t, false, buildBreakRequest(""), streamResponse(empty), streamResponse(empty), streamResponse(empty))
	var rpcError *RPCError
	if last := got[len(got)-1]; last.Kind != EventError || !errors.As(last.Err, &rpcError) || rpcError.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("空回复之后流尾 429 应照旧交出上游错误：%+v", got)
	}
	call := buildPlainChunk(`{"text":"先说明"},{"functionCall":{"name":"Kei_Search","args":{"q":"go"}}}`, "STOP")
	request := buildBreakRequest("")
	request.Tools = guardTools("auto", "", false)
	got, _, calls := buildBreakRun(t, false, request, streamResponse("[["+buildPlainItems(call)+`],[13,"internal error"]]`))
	finish := rescueFinish(got)
	var completed *CompletedTrailerError
	if calls != 1 || summarizeLong(got).tools != 1 || finish.FinishReason != "stop" || !errors.As(finish.CompletedTrailer, &completed) || finish.TrailingError != nil {
		t.Fatalf("函数调用之后流尾 500：发送 %d 次，事件 %+v", calls, got)
	}
}

// stripReceived 去掉事件的交出时刻（full- 扣住时放进缓冲的时刻每次不同）
func stripReceived(events []Event) []Event {
	stripped := make([]Event, len(events))
	for index, event := range events {
		event.ReceivedAt = time.Time{}
		stripped[index] = event
	}
	return stripped
}
