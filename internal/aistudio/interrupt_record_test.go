package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// 中断记录与帧形态（interrupt_record.go、frame_shape.go，抗截断第 1 步的观测）的测试

// shapeFrame 为一个带正文的流帧：role 为 content 带角色 "model"，usage 为帧带用量（frame[2]），marker 为帧带生成标记（frame[4]）
func shapeFrame(text string, role, usage, marker bool) string {
	return shapeFinishFrame(text, role, usage, marker, 0)
}

// shapeFinishFrame 与 shapeFrame 相同，finish 大于 0 时候选同时带结束原因编号（candidate[1]）
func shapeFinishFrame(text string, role, usage, marker bool, finish int) string {
	content := fmt.Sprintf(`[[[null,%q]]`, text)
	if role {
		content += `,"model"`
	}
	content += `]`
	if finish > 0 {
		content += fmt.Sprintf(`,%d`, finish)
	}
	usageRaw, markerRaw := "null", "null"
	if usage {
		usageRaw = `[10,2,12]`
	}
	if marker {
		markerRaw = `["gen-1",1]`
	}
	return fmt.Sprintf(`[[[%s]],null,%s,null,%s]`, content, usageRaw, markerRaw)
}

// infoRecorder 收集 INFO 级的请求信息（app 层写进请求进度日志的那些）
type infoRecorder struct {
	mu    sync.Mutex
	infos []string
}

func (recorder *infoRecorder) context(ctx context.Context) context.Context {
	return ContextWithRequestInfoObserver(ctx, func(message string) {
		recorder.mu.Lock()
		recorder.infos = append(recorder.infos, message)
		recorder.mu.Unlock()
	})
}

func (recorder *infoRecorder) matching(marker string) []string {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	var matched []string
	for _, info := range recorder.infos {
		if strings.Contains(info, marker) {
			matched = append(matched, info)
		}
	}
	return matched
}

// interruptLines 返回说明里的“中断记录”日志行，耗时换成 <时长>（随运行变化）
func interruptLines(notes *noteRecorder) []string {
	elapsed := regexp.MustCompile(`耗时=[^|]+ \|`)
	notes.mu.Lock()
	defer notes.mu.Unlock()
	var lines []string
	for _, note := range notes.notes {
		if strings.HasPrefix(note, "中断记录 | ") {
			lines = append(lines, elapsed.ReplaceAllString(note, "耗时=<时长> |"))
		}
	}
	return lines
}

// recordContext 挂上请求的中断记录（请求标志为 flags），返回 context 与每次追加后交出的序列化结果
func recordContext(ctx context.Context, flags string) (context.Context, *InterruptRecord, func() []string) {
	var mu sync.Mutex
	var published []string
	record := NewInterruptRecord(flags, func(text string) {
		mu.Lock()
		published = append(published, text)
		mu.Unlock()
	})
	return ContextWithInterruptRecord(ctx, record), record, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), published...)
	}
}

// TestInterruptRecordEncode 中断记录的写法：每段 `<序号>.<阶段>=<原因>[,标志…]`，以 ; 连接；一次中断都没有时为空；超过 1 KB 只保留
// 前面放得下的段、以 ;… 结尾
func TestInterruptRecordEncode(t *testing.T) {
	record := NewInterruptRecord("no_tools", nil)
	record.add(interruptSegment{stage: 'f', cause: "stop", code: 1, textBytes: 300, thoughtBytes: 20})
	record.add(interruptSegment{stage: 'e', cause: "max_tokens", code: 2, delivered: true, textBytes: 10})
	if got := record.String(); got != "" {
		t.Fatalf("没有中断时应为空，得到 %q", got)
	}
	record.add(interruptSegment{
		stage: 'g', cause: "malformed_function_call", code: 10, thoughtBytes: 640, call: "default_api.google_search",
		functions: []string{"google_search"}, functionParts: 1, ghost: "google_search", executed: true, shapeAnomalous: true,
	})
	want := "1.f=stop,v300,t20;2.e=max_tokens,d,v10,t0;3.g=malformed_function_call,v0,t640,call:default_api.google_search," +
		"fc:google_search,ghost,code,shape"
	if got := record.String(); got != want {
		t.Fatalf("中断记录 = %q，期望 %q", got, want)
	}
	// 空回复、只有思考也算中断；请求被取消、命中停止序列不算
	for _, test := range []struct {
		segment interruptSegment
		want    bool
	}{
		{interruptSegment{cause: "stop", thoughtBytes: 812}, true},
		{interruptSegment{cause: "max_tokens"}, true},
		{interruptSegment{cause: "stop", functionParts: 1}, false},
		{interruptSegment{cause: "stop", media: true}, false},
		{interruptSegment{cause: "canceled"}, false},
		{interruptSegment{cause: "stop_sequence", textBytes: 3}, false},
		{interruptSegment{cause: "other", textBytes: 3}, true},
		{interruptSegment{cause: "no_finish_frame", textBytes: 3}, true},
	} {
		if got := test.segment.interrupted(); got != test.want {
			t.Errorf("%+v：interrupted = %v，期望 %v", test.segment, got, test.want)
		}
	}
	// 1 KB 截断
	long := NewInterruptRecord("", nil)
	for index := 0; index < 200; index++ {
		long.add(interruptSegment{stage: 'r', cause: "trailer_5xx:503", textBytes: 12345, thoughtBytes: 678})
	}
	got := long.String()
	if len(got) > interruptRecordLimit || !strings.HasSuffix(got, ";…") || !strings.HasPrefix(got, "1.r=trailer_5xx:503,v12345,t678;2.r=") {
		t.Fatalf("超长中断记录 = %d 字节 %q…，期望不超过 1 KB、以 ;… 结尾", len(got), got[:min(len(got), 80)])
	}
	if strings.Contains(strings.TrimSuffix(got, ";…"), "…") {
		t.Fatalf("截断只在段与段之间：%q", got)
	}
}

// TestFinishCallName 结束说明里被调用的名字只取 print( 之后、( 之前的标识符（最长 64 字符），不取参数
func TestFinishCallName(t *testing.T) {
	long := strings.Repeat("a", 80)
	for message, want := range map[string]string{
		"Malformed function call: print(default_api.google_search(query=\"秘密的问题\"))": "default_api.google_search",
		"Malformed function call: print( default_api.lookup (id=))":                  "default_api.lookup",
		"print(" + long + "(x=1))":                         strings.Repeat("a", 64),
		"Malformed function call: default_api.lookup(id=)": "",
		"print(value)": "",
		"":             "",
	} {
		if got := finishCallName(message); got != want {
			t.Errorf("%q：被调名字 = %q，期望 %q", message, got, want)
		}
	}
	if got := recordName("fn;x=1,y"); got != "fn_x_1_y" {
		t.Fatalf("函数名里的分隔符应换成 _：%q", got)
	}
}

// TestGenerationCause 一次生成的原因：结束原因带编号；断流按原错误分类（与 tools/diag_regen.sh 同一口径）；本服务期限与请求取消看上下文
func TestGenerationCause(t *testing.T) {
	background := context.Background()
	canceled, cancel := context.WithCancel(background)
	cancel()
	expired, cancelExpired := context.WithTimeout(background, 0)
	defer cancelExpired()
	<-expired.Done()
	evidence := func(err error, between bool) error {
		return &ProtocolEvidenceError{Method: "GenerateContent", Path: "$[0]", Detail: "x", Err: err, betweenFrames: between}
	}
	decoder := &FrameDecoder{finishCode: 12}
	for _, test := range []struct {
		name   string
		ctx    context.Context
		err    error
		finish *Event
		want   string
		code   int64
	}{
		{name: "结束原因", ctx: background, finish: &Event{FinishReason: "unexpected_tool_call"}, want: "unexpected_tool_call", code: 12},
		{name: "名称不在表里", ctx: background, finish: &Event{FinishReason: "escalation"}, want: "escalation", code: -1},
		{name: "没有完成帧", ctx: background, err: (&FrameDecoder{}).End(), want: "no_finish_frame", code: -1},
		{name: "帧间 EOF", ctx: background, err: evidence(io.EOF, true), want: "eof_between_frames", code: -1},
		{name: "帧中途 EOF", ctx: background, err: evidence(io.ErrUnexpectedEOF, false), want: "eof_mid_frame", code: -1},
		{name: "页面读流报错", ctx: background, err: evidence(breakTypeError, true), want: "page_read_error", code: -1},
		{name: "浏览器连接断开", ctx: background, err: evidence(errors.New("BiDi 连接已断开: TypeError: x"), true), want: "browser_disconnected", code: -1},
		{name: "浏览器无回应", ctx: background, err: evidence(breakStalled, true), want: "browser_stall", code: -1},
		{name: "连接重置", ctx: background, err: evidence(errors.New("read: connection reset by peer"), true), want: "conn_reset", code: -1},
		{name: "协议解析错误", ctx: background, err: &ProtocolEvidenceError{Method: "GenerateContent", Path: "$", Detail: "根值不是数组"}, want: "protocol", code: -1},
		{name: "流尾 504", ctx: background, err: &RPCError{StatusCode: http.StatusGatewayTimeout}, want: "trailer_504", code: -1},
		{name: "流尾 503", ctx: background, err: &RPCError{StatusCode: http.StatusServiceUnavailable}, want: "trailer_5xx:503", code: -1},
		{name: "流尾 429", ctx: background, err: &RPCError{StatusCode: http.StatusTooManyRequests}, want: "429", code: -1},
		{name: "流尾 401", ctx: background, err: &RPCError{StatusCode: http.StatusUnauthorized}, want: "401", code: -1},
		{name: "流尾 400", ctx: background, err: &RPCError{StatusCode: http.StatusBadRequest}, want: "trailer_4xx:400", code: -1},
		{name: "输入被拦截", ctx: background, err: &PromptFeedbackError{Reason: "safety"}, want: "prompt_safety", code: -1},
		{name: "工具约束", ctx: background, err: &ToolContractError{}, want: "tool_contract", code: -1},
		{name: "命中停止序列", ctx: background, err: errStopSequenceMatched, want: "stop_sequence", code: -1},
		{name: "续写某一轮被本服务结束", ctx: background, err: &ContinuationInterruptedError{Cause: errors.New("期限")}, want: "deadline", code: -1},
		{name: "请求取消", ctx: canceled, err: evidence(errors.New("TypeError: x"), true), want: "canceled", code: -1},
		{name: "本服务期限", ctx: expired, err: evidence(errors.New("TypeError: x"), true), want: "deadline", code: -1},
	} {
		cause, code := generationCause(test.ctx, test.err, decoder, test.finish)
		if cause != test.want || code != test.code {
			t.Errorf("%s：原因 = %s(%d)，期望 %s(%d)", test.name, cause, code, test.want, test.code)
		}
	}
	// 结束原因读不出、流结束时由 flushPendingFinish 补成的 unspecified 不带编号（finishCode 的 0 不是上游给的）；上游真实给出的 0 号带编号
	unspecified := &Event{FinishReason: "unspecified"}
	if cause, code := generationCause(background, nil, &FrameDecoder{pendingFinish: true, finishPadded: true}, unspecified); cause != "unspecified" || code != -1 {
		t.Errorf("补出的结束：原因 = %s(%d)，期望 unspecified(-1)", cause, code)
	}
	if cause, code := generationCause(background, nil, &FrameDecoder{pendingFinish: true}, unspecified); cause != "unspecified" || code != 0 {
		t.Errorf("读不出之后又给了 0 号：原因 = %s(%d)，期望 unspecified(0)", cause, code)
	}
}

// TestFrameShapeTracker 本轮至少两个带内容的帧，最后一个缺少之前带内容的帧都有的角色、用量或生成标记时形态异常；摘要只有字段有无与字节数
func TestFrameShapeTracker(t *testing.T) {
	full := frameShape{role: true, usage: true, marker: true, parts: 1, textBytes: 3}
	var tracker frameShapeTracker
	if tracker.seen() || tracker.anomalous() || tracker.summary() != "" {
		t.Fatal("没有带内容的帧时不应有形态")
	}
	tracker.observe(frameShape{role: true, parts: 1, textBytes: 3})
	if tracker.anomalous() {
		t.Fatal("只有一个带内容的帧时不比较")
	}
	tracker = frameShapeTracker{}
	tracker.observe(full)
	tracker.observe(full)
	tracker.observe(frameShape{role: true, marker: true, finish: true, parts: 2, textBytes: 312})
	if !tracker.anomalous() {
		t.Fatal("最后一帧缺用量应判为形态异常")
	}
	if got, want := tracker.summary(), "断流前最后一帧：角色=有 | 用量=无 | 生成标记=有 | 结束原因=有 | 片段=2 | 正文=312 字节"; got != want {
		t.Fatalf("摘要 = %q，期望 %q", got, want)
	}
	// 前面的帧本来就不都有用量：不算异常
	tracker = frameShapeTracker{}
	tracker.observe(frameShape{role: true, marker: true})
	tracker.observe(full)
	tracker.observe(frameShape{role: true, marker: true})
	if tracker.anomalous() {
		t.Fatal("之前的帧不都有用量时最后一帧缺用量不算异常")
	}
}

// TestInterruptRecordFirstRoundBreak 普通请求交出正文后连接重置：记一段首轮中断，已交出按这一轮结束时取（d、“已交出=是”，判定表 3.4
// 的 D），写一行“中断记录”（末尾附断流前最后一帧），每次追加后把序列化结果交出（app 层写进访问日志）；不含正文
func TestInterruptRecordFirstRoundBreak(t *testing.T) {
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
		interruptedResponse("[[" + shapeFrame("secret", true, true, true) + "," + shapeFrame("text!", true, true, true)),
	}}
	notes := &noteRecorder{}
	ctx, record, published := recordContext(notes.context(context.Background()), "no_tools,ask_search")
	events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
	if err != nil {
		t.Fatal(err)
	}
	got := collectEvents(t, events)
	if kinds := eventKinds(got); upstream.calls() != 1 || kinds[len(kinds)-1] != EventError {
		t.Fatalf("发送 %d 次、事件 %v，期望已交出正文后以错误结束、不重新生成", upstream.calls(), kinds)
	}
	if text := record.String(); text != "1.f=conn_reset,d,v11,t0" {
		t.Fatalf("中断记录 = %q", text)
	}
	if list := published(); len(list) != 1 || list[0] != "1.f=conn_reset,d,v11,t0" {
		t.Fatalf("交出的中断记录 = %q", list)
	}
	want := "中断记录 | 第 1 次 | 阶段=首轮 | 原因=连接重置 | 已交出=是 | 本次正文=11 字节 | 本次思考=0 字节 | 工具调用片段=无 | " +
		"函数调用 Part=0 | 帧形态=正常 | 请求标志=no_tools,ask_search | 耗时=<时长> | 下一步=交出错误 | " +
		"断流前最后一帧：角色=有 | 用量=有 | 生成标记=有 | 结束原因=无 | 片段=1 | 正文=5 字节"
	if lines := interruptLines(notes); len(lines) != 1 || lines[0] != want {
		t.Fatalf("中断记录日志行 = %q\n期望 %q", lines, want)
	}
	if notes.count("secret") != 0 || notes.count("text!") != 0 {
		t.Fatalf("日志里不应出现正文：%v", notes.notes)
	}
}

// TestInterruptRecordRegeneration 交出前因 MALFORMED_FUNCTION_CALL 同账号重新生成：每次生成各记一段（首轮 f、重新生成 g），
// 被调名字只取标识符；首轮没有交出（不带 d、“已交出=否”），之后正常结束、交出正文的那次带 d，也记进中断记录（请求里有过中断），
// 但不写“中断记录”日志行
func TestInterruptRecordRegeneration(t *testing.T) {
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
		streamResponse(regenStream("", regenMalformedFrame)), streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
	}}
	notes := &noteRecorder{}
	ctx, record, _ := recordContext(variantContext(notes.context(context.Background())), "")
	events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
	if err != nil {
		t.Fatal(err)
	}
	collectEvents(t, events)
	if text := record.String(); text != "1.f=malformed_function_call,v0,t0,call:default_api.lookup;2.g=stop,d,v2,t0" {
		t.Fatalf("中断记录 = %q", text)
	}
	want := "中断记录 | 第 1 次 | 阶段=首轮 | 原因=malformed_function_call(10) | 已交出=否 | 本次正文=0 字节 | 本次思考=0 字节 | " +
		"工具调用片段=结束说明里的调用 default_api.lookup | 函数调用 Part=0 | 帧形态=无 | 请求标志=无 | 耗时=<时长> | " +
		"下一步=同账号重新生成（输入=已换随机后缀）"
	if lines := interruptLines(notes); len(lines) != 1 || lines[0] != want {
		t.Fatalf("中断记录日志行 = %q\n期望 %q", lines, want)
	}
	for _, line := range interruptLines(notes) {
		if strings.Contains(line, "id=") {
			t.Fatalf("中断记录不应带调用参数：%q", line)
		}
	}
}

// TestInterruptRecordNormalRequest 正常结束的请求：中断记录为空、不写“中断记录”与帧形态日志（只多记录，不改变行为）
func TestInterruptRecordNormalRequest(t *testing.T) {
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
		streamResponse(regenStream("", shapeFrame("a", true, true, true), shapeFrame("b", true, true, true), regenStopFrame)),
	}}
	notes, infos := &noteRecorder{}, &infoRecorder{}
	ctx, record, published := recordContext(infos.context(notes.context(context.Background())), "no_tools")
	events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
	if err != nil {
		t.Fatal(err)
	}
	collectEvents(t, events)
	if record.String() != "" || len(published()) != 1 || published()[0] != "" {
		t.Fatalf("中断记录 = %q，交出 %q，期望为空", record.String(), published())
	}
	if len(interruptLines(notes)) != 0 || len(infos.matching("帧形态异常")) != 0 {
		t.Fatalf("正常结束不应写中断记录或帧形态日志：%v %v", notes.notes, infos.infos)
	}
}

// TestInterruptRecordFrameShapeAnomaly 最后一个带内容的帧缺少前面的帧都有的用量、同时带着结束原因 stop：另写一行“帧形态异常”（INFO，
// 摘要里结束原因=有，经解码器取帧形态），中断记录带 shape 标志；行为不变（照常按 stop 结束）
func TestInterruptRecordFrameShapeAnomaly(t *testing.T) {
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
		streamResponse(regenStream("", shapeFrame("one", true, true, true), shapeFrame("two", true, true, true),
			shapeFinishFrame("notice", true, false, true, 1))),
	}}
	notes, infos := &noteRecorder{}, &infoRecorder{}
	ctx, record, _ := recordContext(infos.context(notes.context(context.Background())), "")
	events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
	if err != nil {
		t.Fatal(err)
	}
	got := collectEvents(t, events)
	if finish := got[len(got)-1]; finish.Kind != EventFinish || finish.FinishReason != "stop" {
		t.Fatalf("结束 = %+v，期望照常按 stop 结束", finish)
	}
	want := "帧形态异常 | 阶段=首轮 | 本轮结束=stop(1) | 断流前最后一帧：角色=有 | 用量=无 | 生成标记=有 | 结束原因=有 | 片段=1 | 正文=6 字节"
	if matched := infos.matching("帧形态异常"); len(matched) != 1 || matched[0] != want {
		t.Fatalf("帧形态日志 = %q\n期望 %q", matched, want)
	}
	if text := record.String(); text != "1.f=stop,d,v12,t0,shape" {
		t.Fatalf("中断记录 = %q", text)
	}
	if lines := interruptLines(notes); len(lines) != 1 || !strings.Contains(lines[0], "帧形态=异常") || strings.Contains(lines[0], "断流前最后一帧") {
		t.Fatalf("中断记录日志行 = %q，期望帧形态=异常、不附摘要（不是读流中断）", lines)
	}
}

// TestInterruptRecordGhostCall 请求没有声明函数，上游却给出函数调用：中断记录带 fc 与 ghost，日志行写“未声明的函数调用”；行为不变
func TestInterruptRecordGhostCall(t *testing.T) {
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
		streamResponse(regenStream("", longToolFrame("google_search"), regenStopFrame)),
	}}
	notes := &noteRecorder{}
	ctx, record, _ := recordContext(notes.context(context.Background()), "no_tools,ask_search")
	events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
	if err != nil {
		t.Fatal(err)
	}
	got := collectEvents(t, events)
	if got[0].Kind != EventToolCall || got[0].ToolCall.Name != "google_search" {
		t.Fatalf("事件 = %v，期望照常交出函数调用", eventKinds(got))
	}
	if text := record.String(); text != "1.f=stop,d,v0,t0,fc:google_search,ghost" {
		t.Fatalf("中断记录 = %q", text)
	}
	if lines := interruptLines(notes); len(lines) != 1 || !strings.Contains(lines[0], "| 函数调用 Part=1 | 未声明的函数调用=google_search | 帧形态=无 |") {
		t.Fatalf("中断记录日志行 = %q", lines)
	}
}

// TestRegenerationNoteFrameShape 必须调用工具时正文扣住、还没交出就连接重置：同账号重新生成的说明（“流中断”）在行尾（“输入=…”之后）
// 附断流前最后一帧；扣住的正文不算交出（首轮不带 d），重新生成交出了调用的那次带 d
func TestRegenerationNoteFrameShape(t *testing.T) {
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
		interruptedResponse("[[" + guardTextFrame),
		streamResponse(regenStream("", guardCallFrame, regenStopFrame)),
	}}
	notes := &noteRecorder{}
	ctx, record, _ := recordContext(notes.context(context.Background()), "functions,required")
	events, err := guardClient(t, "test", upstream).Generate(ctx, guardRequest(t, guardTools("required", guardFunction, false)))
	if err != nil {
		t.Fatal(err)
	}
	collectEvents(t, events)
	shape := "断流前最后一帧：角色=有 | 用量=无 | 生成标记=无 | 结束原因=无 | 片段=1 | 正文=12 字节"
	if upstream.calls() != 2 || notes.count("同账号重新生成 | 第 1/2 次 | 流中断 | 本次耗时=") != 1 || notes.count("| 输入=原样重发 | "+shape) != 1 {
		t.Fatalf("发送 %d 次，说明 %v", upstream.calls(), notes.notes)
	}
	if text := record.String(); text != "1.f=conn_reset,v12,t0;2.g=stop,d,v0,t0,fc:Kei_Workflow" {
		t.Fatalf("中断记录 = %q", text)
	}
	if lines := interruptLines(notes); len(lines) != 1 || !strings.Contains(lines[0], "下一步=同账号重新生成（输入=原样重发） | "+shape) {
		t.Fatalf("中断记录日志行 = %q", lines)
	}
}

// TestInterruptRecordLongRoundBreak long- 第二轮（延长轮）输出中途连接重置：两轮各记一段（都已交出正文，都带 d），续写失败的进度带
// 这一轮最后一个带内容的帧的形态，按 max_tokens 结束、保留已写内容（行为不变）
func TestInterruptRecordLongRoundBreak(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	upstream := &longUpstream{
		streams: []string{longStream(longTextFrame("第一轮。", false), longFinishFrame(2, "", 10, 100, 110))},
		bodies:  map[int]io.ReadCloser{1: &interruptedBody{data: strings.NewReader(`[[` + longTextFrame("第二轮", false))}},
	}
	request := longRequest(model.ID, true)
	request.LongOutputDefaultTokens = 300
	notes := &noteRecorder{}
	ctx, record, _ := recordContext(notes.context(context.Background()), "long,no_tools")
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
	if len(calls) != 2 || summary.text != "第一轮。第二轮" || len(summary.errs) != 0 || summary.finishes[0] != "max_tokens" {
		t.Fatalf("调用=%d %+v，期望保留已写内容、按 max_tokens 结束", len(calls), summary)
	}
	shape := "断流前最后一帧：角色=有 | 用量=无 | 生成标记=无 | 结束原因=无 | 片段=1 | 正文=9 字节"
	failed := false
	for _, item := range progress {
		failed = failed || item.Stage == ContinuationFailed && item.Round == 2 && item.FrameShape == shape
	}
	if !failed {
		t.Fatalf("续写失败的进度应带帧形态：%+v", progress)
	}
	if text := record.String(); text != "1.f=max_tokens,d,v12,t0;2.e=conn_reset,d,v9,t0" {
		t.Fatalf("中断记录 = %q", text)
	}
	want := "中断记录 | 第 2 次 | 阶段=延长轮 | 原因=连接重置 | 已交出=是 | 本次正文=9 字节 | 本次思考=0 字节 | 工具调用片段=无 | " +
		"函数调用 Part=0 | 帧形态=正常 | 请求标志=long,no_tools | 耗时=<时长> | 下一步=结束（按 max_tokens 返回已写内容） | " + shape
	if lines := interruptLines(notes); len(lines) != 1 || lines[0] != want {
		t.Fatalf("中断记录日志行 = %q\n期望 %q", lines, want)
	}
}

// TestInterruptRecordUnreadableFinish 结束原因读不出（对象）、之后流正常结束，flushPendingFinish 补成 unspecified：中断记录照记 unspecified，
// “中断记录”日志行写“原因=unspecified”、不带编号，不把补出来的 0 当作上游给的（方案 3.4“unspecified 的口径”）；上游真实给出 0 号时
// （包括读不出之后又给了 0 号）照写“unspecified(0)”
func TestInterruptRecordUnreadableFinish(t *testing.T) {
	const unreadable = `[[[[[[null,"hi there"]],"model"],{"x":1}]]]`
	for _, test := range []struct {
		name   string
		frames []string
		cause  string
	}{
		{name: "读不出、流结束时补出", frames: []string{unreadable}, cause: "| 原因=unspecified | "},
		{name: "上游给了 0 号", frames: []string{`[[[[[[null,"hi there"]],"model"],0]]]`}, cause: "| 原因=unspecified(0) | "},
		{name: "读不出之后又给了 0 号", frames: []string{unreadable, `[[[null,0]]]`}, cause: "| 原因=unspecified(0) | "},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &regenUpstream{responses: []func() (*RPCResponse, error){streamResponse(regenStream("", test.frames...))}}
			notes := &noteRecorder{}
			ctx, record, _ := recordContext(notes.context(context.Background()), "")
			events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
			if err != nil {
				t.Fatal(err)
			}
			got := collectEvents(t, events)
			if finish := got[len(got)-1]; finish.Kind != EventFinish || finish.FinishReason != "unspecified" {
				t.Fatalf("结束 = %+v，期望按 unspecified 结束（行为不变）", finish)
			}
			if text := record.String(); text != "1.f=unspecified,d,v8,t0" {
				t.Fatalf("中断记录 = %q", text)
			}
			if lines := interruptLines(notes); len(lines) != 1 || !strings.Contains(lines[0], test.cause) {
				t.Fatalf("中断记录日志行 = %q，期望含 %q", lines, test.cause)
			}
		})
	}
}
