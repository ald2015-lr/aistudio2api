package aistudio

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// 非流式请求在过载功能开启时交出前扣住（reply_hold.go）

const (
	replyFirstFrame  = `[[[[[[null,"first"]],"model"]]]]`
	replyOverload14  = `[14,"This model is currently experiencing high demand. Spikes in demand are usually temporary. Please try again later."]`
	replyInternal13  = `[13,"Internal error encountered."]`
	replyDiscardMark = "非流式请求：上游在输出中途报模型过载"
)

type replyInfoRecorder struct{ noteRecorder }

func (recorder *replyInfoRecorder) context(ctx context.Context) context.Context {
	return ContextWithRequestInfoObserver(ctx, func(note string) {
		recorder.mu.Lock()
		recorder.notes = append(recorder.notes, note)
		recorder.mu.Unlock()
	})
}

type replyRun struct {
	events   []Event
	sends    int
	notes    *noteRecorder
	infos    *replyInfoRecorder
	budget   *RegenerationBudget
	clock    *fakeFirstEventClock
	observed []int64
	// held 为收到的 EventReplyHeld 个数（每次扣住的发送一个）
	held int
}

// runReply 发一次 Generate：policy 为 nil 时不挂过载策略（功能关闭）；stream 为客户端要求流式；usedBudget 先用掉的重新生成次数
func runReply(t *testing.T, responses []func() (*RPCResponse, error), policy *fakeOverloadPolicy, stream bool, usedBudget int,
	mutate func(*GenerateRequest)) replyRun {
	t.Helper()
	upstream := &regenUpstream{responses: responses}
	run := replyRun{notes: &noteRecorder{}, infos: &replyInfoRecorder{}, budget: NewRegenerationBudget(),
		clock: &fakeFirstEventClock{window: time.Minute, restartOK: true}}
	for range usedBudget {
		run.budget.take()
	}
	ctx := run.infos.context(run.notes.context(context.Background()))
	ctx = ContextWithRegenerationBudget(ctx, run.budget)
	ctx = ContextWithFirstEventClock(ctx, run.clock)
	if policy != nil {
		ctx = ContextWithOverloadPolicy(ctx, policy)
	}
	request := regenRequest("test")
	request.Stream = stream
	if mutate != nil {
		mutate(&request)
	}
	events, err := regenClient(t, "test", upstream).Generate(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	run.events, run.held = splitReplyHeld(collectEvents(t, events))
	run.sends = upstream.calls()
	if policy != nil {
		run.observed = policy.observations()
	}
	return run
}

// splitReplyHeld 把 EventReplyHeld（扣住第一个事件时交给 app 层的提示，不是回复内容，每次扣住的发送一个）分出来：返回其余事件与提示的个数
func splitReplyHeld(events []Event) ([]Event, int) {
	out, held := make([]Event, 0, len(events)), 0
	for index, event := range events {
		if event.Kind != EventReplyHeld {
			out = append(out, event)
			continue
		}
		held++
		for _, earlier := range events[:index] {
			if earlier.Kind != EventReplyHeld {
				panic("EventReplyHeld 出现在回复内容之后：" + string(earlier.Kind))
			}
		}
	}
	return out, held
}

// replyEvents 收齐事件并去掉 EventReplyHeld（见 splitReplyHeld）
func replyEvents(t *testing.T, events <-chan Event) []Event {
	t.Helper()
	out, _ := splitReplyHeld(collectEvents(t, events))
	return out
}

// shape 为比较用的事件摘要（不含 ReceivedAt：扣住时记下上游到达时刻，是有意的差别）
func shape(events []Event) []string {
	out := make([]string, 0, len(events))
	for _, event := range events {
		line := string(event.Kind) + ":" + event.Text
		if event.ToolCall != nil {
			line += "call=" + event.ToolCall.Name
		}
		if event.Kind == EventFinish {
			line += "finish=" + event.FinishReason
			if event.TrailingError != nil {
				line += "+trailing"
			}
		}
		if event.Err != nil {
			var rpcError *RPCError
			if errors.As(event.Err, &rpcError) {
				line += "code=" + string(rune('0'+rpcError.Code/10)) + string(rune('0'+rpcError.Code%10))
			} else {
				line += "err=" + event.Err.Error()
			}
		}
		out = append(out, line)
	}
	return out
}

func errCode(event Event) int64 {
	var rpcError *RPCError
	if event.Kind != EventError || !errors.As(event.Err, &rpcError) {
		return -1
	}
	return rpcError.Code
}

// (1) 非流式 + 功能开启 + 正文之后流尾码 14：同账号重发成功，客户端只收到第二次的内容
func TestReplyHoldOverloadAfterTextResends(t *testing.T) {
	for name, first := range map[string]string{
		"正文之后":    regenStream(replyOverload14, replyFirstFrame),
		"思考之后":    regenStream(replyOverload14, regenThoughtFrame),
		"思考和正文之后": regenStream(replyOverload14, regenThoughtFrame, replyFirstFrame),
	} {
		t.Run(name, func(t *testing.T) {
			policy := &fakeOverloadPolicy{allow: true}
			run := runReply(t, []func() (*RPCResponse, error){
				streamResponse(first), streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
			}, policy, false, 0, nil)
			if run.sends != 2 {
				t.Fatalf("发送 %d 次，期望 2", run.sends)
			}
			// 两次发送各扣住一次、各交出一个 EventReplyHeld（app 层按收到首个上游事件记成功）；丢弃的那次告诉策略是输出中途的过载。
			// 每次扣住都先同步告诉策略（H），在这次发送的丢弃（D）与重发前的记录（R）之前：app 层据此让成功先于这次发送自己的过载记入判定
			if run.held != 2 || policy.discards != 1 || !slices.Equal(policy.midOutput, []bool{true}) || policy.calls != "HDRH" {
				t.Fatalf("扣住提示 %d 个，ObserveDiscard %d 次，ObserveResend 的输出中途 %v，调用顺序 %s（期望 HDRH）",
					run.held, policy.discards, policy.midOutput, policy.calls)
			}
			got := shape(run.events)
			want := []string{"text:hi", "usage:", "finish:finish=stop"}
			if strings.Join(got, "|") != strings.Join(want, "|") {
				t.Fatalf("事件 = %v，期望 %v", got, want)
			}
			if len(run.observed) != 1 || run.observed[0] != 14 || run.budget.Used() != 1 {
				t.Fatalf("ObserveResend = %v、已用 %d 次，期望一次码 14、已用 1 次", run.observed, run.budget.Used())
			}
			if run.infos.count(replyDiscardMark) != 1 || run.notes.count("客户端还没收到内容，同账号重新生成 | 第 1/2 次 | 流尾错误=HTTP 503") != 1 {
				t.Fatalf("说明 = %v / %v", run.infos.notes, run.notes.notes)
			}
			if run.clock.pauses.Load() < 1 || run.clock.restarts.Load() < 1 {
				t.Fatalf("首事件计时：暂停 %d 次、重新起算 %d 次", run.clock.pauses.Load(), run.clock.restarts.Load())
			}
			for _, event := range run.events {
				if event.Kind == EventText && event.ReceivedAt.IsZero() {
					t.Fatal("扣住放出的正文应带上游到达时刻")
				}
			}
		})
	}
}

// (2) 次数用完或策略不允许：错误作为首个事件交给 app 层（换号），扣住的正文不交出
func TestReplyHoldOverloadBudgetExhaustedHandsErrorFirst(t *testing.T) {
	for _, test := range []struct {
		name  string
		allow bool
		used  int
		note  string
	}{
		{name: "次数用完", allow: true, used: regenerationLimit, note: "重新生成次数已用完"},
		{name: "过载收紧中", allow: false, used: 0, note: "过载收紧中不在同账号重发，交给换号规则"},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := runReply(t, []func() (*RPCResponse, error){
				streamResponse(regenStream(replyOverload14, regenThoughtFrame, replyFirstFrame)),
				streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
			}, &fakeOverloadPolicy{allow: test.allow}, false, test.used, nil)
			if run.sends != 1 || len(run.events) != 1 || errCode(run.events[0]) != 14 {
				t.Fatalf("发送 %d 次，事件 %v：期望只有一个码 14 的错误事件", run.sends, shape(run.events))
			}
			if !ModelOverloadFailure(run.events[0].Err) {
				t.Fatal("首个事件应能被 app 层认成模型过载（换号、wrapEnd 包装）")
			}
			if run.notes.count(test.note) != 1 || len(run.observed) != 0 {
				t.Fatalf("说明 = %v，ObserveResend = %v", run.notes.notes, run.observed)
			}
		})
	}
}

// (3) 非过载的中途错误、正常完成、函数调用之后的过载：与功能关闭时事件序列相同（只是更晚交出）
func TestReplyHoldNonOverloadOutcomesUnchanged(t *testing.T) {
	for name, first := range map[string]string{
		"正文之后流尾码 13": regenStream(replyInternal13, replyFirstFrame),
		"正常完成":       regenStream("", regenThoughtFrame, replyFirstFrame, regenStopFrame),
		"函数调用之后码 14": regenStream(replyOverload14, replyFirstFrame, regenFunctionFrame),
		"正文之后流尾码 8":  regenStream(`[8,"Resource has been exhausted (e.g. check quota)."]`, replyFirstFrame),
	} {
		t.Run(name, func(t *testing.T) {
			responses := func() []func() (*RPCResponse, error) {
				return []func() (*RPCResponse, error){
					streamResponse(first), streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
				}
			}
			off := runReply(t, responses(), nil, false, 0, nil)
			on := runReply(t, responses(), &fakeOverloadPolicy{allow: true}, false, 0, nil)
			if strings.Join(shape(on.events), "|") != strings.Join(shape(off.events), "|") || on.sends != off.sends {
				t.Fatalf("开启 %v（%d 次）与关闭 %v（%d 次）不同", shape(on.events), on.sends, shape(off.events), off.sends)
			}
			if on.infos.count(replyDiscardMark) != 0 || on.budget.Used() != off.budget.Used() {
				t.Fatalf("不应丢弃：%v", on.infos.notes)
			}
			t.Logf("事件 %v，发送 %d 次", shape(on.events), on.sends)
		})
	}
}

// (4) 功能关闭（没挂策略）：正文之后码 14 照旧交出正文再交出错误，不暂停首事件计时
func TestReplyHoldFeatureOffUnchanged(t *testing.T) {
	run := runReply(t, []func() (*RPCResponse, error){
		streamResponse(regenStream(replyOverload14, replyFirstFrame)), streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
	}, nil, false, 0, nil)
	if got := strings.Join(shape(run.events), "|"); got != "text:first|error:code=14" || run.sends != 1 {
		t.Fatalf("事件 %s，发送 %d 次", got, run.sends)
	}
	if run.clock.pauses.Load() != 0 || !run.events[0].ReceivedAt.IsZero() {
		t.Fatal("功能关闭时不应扣住")
	}
}

// (5) 流式：功能开启也不扣住
func TestReplyHoldStreamingUnchanged(t *testing.T) {
	run := runReply(t, []func() (*RPCResponse, error){
		streamResponse(regenStream(replyOverload14, replyFirstFrame)), streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
	}, &fakeOverloadPolicy{allow: true}, true, 0, nil)
	if got := strings.Join(shape(run.events), "|"); got != "text:first|error:code=14" || run.sends != 1 {
		t.Fatalf("事件 %s，发送 %d 次", got, run.sends)
	}
	if run.clock.pauses.Load() != 0 || !run.events[0].ReceivedAt.IsZero() {
		t.Fatal("流式请求不应扣住")
	}
	// long-/full- 同样不扣住（long- 为抗截断范围，正文之后的码 14 由续写循环处理，这里只确认首事件计时没有因扣住暂停）
	long := runReply(t, []func() (*RPCResponse, error){
		streamResponse(regenStream(replyOverload14, replyFirstFrame)), streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
	}, &fakeOverloadPolicy{allow: true}, false, 0, func(request *GenerateRequest) { request.LongOutput = true })
	if long.infos.count(replyDiscardMark) != 0 {
		t.Fatalf("long- 不应按非流式扣住丢弃：%v", long.infos.notes)
	}
	t.Logf("long- 事件 %v，发送 %d 次", shape(long.events), long.sends)
}

// 扣住期间事件不交给 app 层：上游写出正文、还没结束时事件流里什么也没有；结束后一次交出
func TestReplyHoldHoldsUntilAttemptEnds(t *testing.T) {
	reader, writer := io.Pipe()
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){func() (*RPCResponse, error) {
		return &RPCResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: reader}, nil
	}}}
	clock := &fakeFirstEventClock{window: time.Minute, restartOK: true}
	ctx := ContextWithOverloadPolicy(ContextWithFirstEventClock(context.Background(), clock), &fakeOverloadPolicy{allow: true})
	events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = writer.Write([]byte("[[" + replyFirstFrame + ",")) }()
	// 扣住第一个事件时暂停首事件计时，并只交出一个 EventReplyHeld（带扣住的时刻），回复内容一个也不交出
	deadline := time.After(time.Second)
	held := 0
	for clock.pauses.Load() == 0 || held == 0 {
		select {
		case event := <-events:
			if event.Kind != EventReplyHeld || event.ReceivedAt.IsZero() || held > 0 {
				t.Fatalf("扣住期间只应交出一个带时刻的 EventReplyHeld：%v", event.Kind)
			}
			held++
		case <-deadline:
			t.Fatal("正文到达后应暂停首事件计时并交出 EventReplyHeld")
		case <-time.After(5 * time.Millisecond):
		}
	}
	select {
	case event := <-events:
		t.Fatalf("扣住期间不应交出事件：%v", event.Kind)
	case <-time.After(100 * time.Millisecond):
	}
	_, _ = writer.Write([]byte(regenStopFrame + "]]"))
	_ = writer.Close()
	if got := strings.Join(shape(replyEvents(t, events)), "|"); got != "text:first|usage:|finish:finish=stop" {
		t.Fatalf("事件 %s", got)
	}
}

// 停止序列暂存的正文属于丢弃的这次：次数用完时只交出错误，不在出口前把暂存的片段交出
func TestReplyHoldDiscardsStopSequencePending(t *testing.T) {
	first := regenStream(replyOverload14, `[[[[[[null,"first z"]],"model"]]]]`)
	withStop := func(request *GenerateRequest) { request.Config.StopSequences = []string{"zz"} }
	off := runReply(t, []func() (*RPCResponse, error){streamResponse(first)}, nil, false, 0, withStop)
	on := runReply(t, []func() (*RPCResponse, error){streamResponse(first)}, &fakeOverloadPolicy{allow: true}, false, regenerationLimit, withStop)
	t.Logf("关闭：%v；开启：%v", shape(off.events), shape(on.events))
	if len(on.events) != 1 || errCode(on.events[0]) != 14 {
		t.Fatalf("开启时应只交出错误：%v", shape(on.events))
	}
}

// 按官网分段的普通请求（模型有官网续写能力、客户端最大输出超过 32768）不扣住：续写各轮的期限规则另有约定
func TestReplyHoldSkipsPlainOfficial(t *testing.T) {
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
		streamResponse(regenStream(replyOverload14, replyFirstFrame)), streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
	}}
	client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
	if err != nil {
		t.Fatal(err)
	}
	model := Model{ID: "test", Methods: []string{"generateContent"}, OutputTokenLimit: 65536, Capabilities: map[string]bool{"chat_model": true}}
	entry := modelEntry{model: model, defaults: GenerationDefaults{MaxOutputTokens: 65536, ContinuedOutputTokens: 65536}}
	client.catalogs["alice@example.com"] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{"test": entry}}
	infos := &replyInfoRecorder{}
	clock := &fakeFirstEventClock{window: time.Minute, restartOK: true}
	ctx := ContextWithOverloadPolicy(ContextWithFirstEventClock(infos.context(context.Background()), clock), &fakeOverloadPolicy{allow: true})
	request := regenRequest("test")
	limit := int64(40000)
	request.Config.MaxOutputTokens = &limit
	events, err := client.Generate(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	got := replyEvents(t, events)
	if infos.count(replyDiscardMark) != 0 || clock.pauses.Load() != 0 {
		t.Fatalf("按官网分段的请求不应扣住：%v，暂停 %d 次，事件 %v", infos.notes, clock.pauses.Load(), shape(got))
	}
	t.Logf("事件 %v，发送 %d 次", shape(got), upstream.calls())
}

// 以下为边界：完成帧之后的过载、其他结果不变、隐藏思考、重新生成次数用完、响应头形式、工具约束、自动工具观察器、Build、条件与首事件超时

func replyShapes(events []Event) string { return strings.Join(shape(events), "|") }

// 完成帧 stop 之后流尾码 14（不在抗截断范围）：关闭时 [正文, 错误]；开启时丢弃重发，客户端拿到第二次的完整回答
func TestReplyHoldEdgeCompletedThenOverload(t *testing.T) {
	first := regenStream(replyOverload14, replyFirstFrame, regenStopFrame)
	responses := func() []func() (*RPCResponse, error) {
		return []func() (*RPCResponse, error){streamResponse(first), streamResponse(regenStream("", regenTextFrame, regenStopFrame))}
	}
	off := runReply(t, responses(), nil, false, 0, nil)
	on := runReply(t, responses(), &fakeOverloadPolicy{allow: true}, false, 0, nil)
	if replyShapes(off.events) != "text:first|error:code=14" || off.sends != 1 {
		t.Fatalf("关闭：%s（%d 次）", replyShapes(off.events), off.sends)
	}
	if replyShapes(on.events) != "text:hi|usage:|finish:finish=stop" || on.sends != 2 {
		t.Fatalf("开启：%s（%d 次）", replyShapes(on.events), on.sends)
	}
}

// 过载以外的结果（更多情形）：开启与关闭的事件序列、发送次数相同
func TestReplyHoldEdgeMoreOutcomesUnchanged(t *testing.T) {
	withStop := func(request *GenerateRequest) { request.Config.StopSequences = []string{"zz"} }
	hide := func(request *GenerateRequest) { request.Config.HideThinking = true }
	for _, test := range []struct {
		name   string
		first  func() (*RPCResponse, error)
		mutate func(*GenerateRequest)
	}{
		{name: "命中停止序列", first: streamResponse(regenStream("", `[[[[[[null,"first zz rest"]],"model"]]]]`, regenStopFrame)), mutate: withStop},
		{name: "停止序列暂存之后码 13", first: streamResponse(regenStream(replyInternal13, `[[[[[[null,"first z"]],"model"]]]]`)), mutate: withStop},
		{name: "正文之后连接重置", first: interruptedResponse("[[" + replyFirstFrame)},
		{name: "隐藏思考、只有思考之后码 14（本来就没交出）", first: streamResponse(regenStream(replyOverload14, regenThoughtFrame)), mutate: hide},
		{name: "正文之后流尾码 4（504 不重来）", first: streamResponse(regenStream(`[4,"Deadline expired before operation could complete."]`, replyFirstFrame))},
	} {
		t.Run(test.name, func(t *testing.T) {
			responses := func() []func() (*RPCResponse, error) {
				return []func() (*RPCResponse, error){test.first, streamResponse(regenStream("", regenTextFrame, regenStopFrame))}
			}
			off := runReply(t, responses(), nil, false, 0, test.mutate)
			on := runReply(t, responses(), &fakeOverloadPolicy{allow: true}, false, 0, test.mutate)
			if replyShapes(on.events) != replyShapes(off.events) || on.sends != off.sends || on.budget.Used() != off.budget.Used() {
				t.Fatalf("开启 %s（%d 次）与关闭 %s（%d 次）不同", replyShapes(on.events), on.sends, replyShapes(off.events), off.sends)
			}
			if on.infos.count(replyDiscardMark) != 0 {
				t.Fatalf("不应丢弃：%v", on.infos.notes)
			}
			t.Logf("%s（%d 次）", replyShapes(on.events), on.sends)
		})
	}
}

// 隐藏思考：思考不交出、正文之后码 14，开启时同样丢弃重发
func TestReplyHoldEdgeHiddenThinkingText(t *testing.T) {
	hide := func(request *GenerateRequest) { request.Config.HideThinking = true }
	responses := func() []func() (*RPCResponse, error) {
		return []func() (*RPCResponse, error){
			streamResponse(regenStream(replyOverload14, regenThoughtFrame, replyFirstFrame)),
			streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
		}
	}
	off := runReply(t, responses(), nil, false, 0, hide)
	on := runReply(t, responses(), &fakeOverloadPolicy{allow: true}, false, 0, hide)
	if replyShapes(off.events) != "text:first|error:code=14" || replyShapes(on.events) != "text:hi|usage:|finish:finish=stop" || on.sends != 2 {
		t.Fatalf("关闭 %s；开启 %s（%d 次）", replyShapes(off.events), replyShapes(on.events), on.sends)
	}
}

// 重发又在正文之后过载，直到次数用完：同账号共 3 次，ObserveResend 两次，最后错误作为唯一事件交出
func TestReplyHoldEdgeRepeatedOverloadExhaustsBudget(t *testing.T) {
	partial := streamResponse(regenStream(replyOverload14, regenThoughtFrame, replyFirstFrame))
	run := runReply(t, []func() (*RPCResponse, error){partial, partial, partial, streamResponse(regenStream("", regenTextFrame, regenStopFrame))},
		&fakeOverloadPolicy{allow: true}, false, 0, nil)
	if run.sends != 3 || len(run.events) != 1 || errCode(run.events[0]) != 14 {
		t.Fatalf("发送 %d 次，事件 %s", run.sends, replyShapes(run.events))
	}
	if len(run.observed) != 2 || run.budget.Used() != regenerationLimit || run.infos.count(replyDiscardMark) != 3 {
		t.Fatalf("ObserveResend=%v 已用=%d 丢弃说明=%d", run.observed, run.budget.Used(), run.infos.count(replyDiscardMark))
	}
	if run.clock.pauses.Load() != 3 || run.clock.restarts.Load() != 2 {
		t.Fatalf("首事件计时：暂停 %d 次、重新起算 %d 次，期望 3、2", run.clock.pauses.Load(), run.clock.restarts.Load())
	}
}

// 重发在响应头就是 503 [14,…]：发送阶段失败，错误作为唯一事件交出（app 层换号、包装）
func TestReplyHoldEdgeResendHeaderOverload(t *testing.T) {
	run := runReply(t, []func() (*RPCResponse, error){
		streamResponse(regenStream(replyOverload14, replyFirstFrame)),
		errorResponse(http.StatusServiceUnavailable, replyOverload14),
	}, &fakeOverloadPolicy{allow: true}, false, 0, nil)
	if run.sends != 2 || len(run.events) != 1 || errCode(run.events[0]) != 14 || !ModelOverloadFailure(run.events[0].Err) {
		t.Fatalf("发送 %d 次，事件 %s", run.sends, replyShapes(run.events))
	}
	if len(run.observed) != 1 {
		t.Fatalf("ObserveResend=%v", run.observed)
	}
}

// 工具约束必须调用：调用之后流尾码 14 照 trailing.go 按 stop 结束（不丢弃），开启与关闭相同
func TestReplyHoldEdgeToolGuardCallThenOverload(t *testing.T) {
	run := func(policy *fakeOverloadPolicy) ([]Event, int) {
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
			streamResponse(regenStream(replyOverload14, guardThoughtFrame, guardCallFrame)),
			streamResponse(regenStream("", guardCallFrame, regenStopFrame)),
		}}
		ctx := ContextWithFirstEventClock(context.Background(), &fakeFirstEventClock{window: time.Minute, restartOK: true})
		if policy != nil {
			ctx = ContextWithOverloadPolicy(ctx, policy)
		}
		events, err := guardClient(t, "test", upstream).Generate(ctx, guardRequest(t, guardTools("required", guardFunction, false)))
		if err != nil {
			t.Fatal(err)
		}
		return replyEvents(t, events), upstream.calls()
	}
	offEvents, offSends := run(nil)
	onEvents, onSends := run(&fakeOverloadPolicy{allow: true})
	if replyShapes(onEvents) != replyShapes(offEvents) || onSends != offSends || onSends != 1 {
		t.Fatalf("开启 %s（%d 次）与关闭 %s（%d 次）", replyShapes(onEvents), onSends, replyShapes(offEvents), offSends)
	}
	if last := onEvents[len(onEvents)-1]; last.Kind != EventFinish || last.TrailingError == nil {
		t.Fatalf("应按 stop 结束并挂流尾错误：%s", replyShapes(onEvents))
	}
}

// 工具约束必须调用、调用还没出现就码 14：扣住的事件本来就没交出，开启与关闭都同账号重发（不经 reply 丢弃）
func TestReplyHoldEdgeToolGuardOverloadBeforeCall(t *testing.T) {
	run := func(policy *fakeOverloadPolicy) ([]Event, int, *replyInfoRecorder) {
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
			streamResponse(regenStream(replyOverload14, guardThoughtFrame, guardTextFrame)),
			streamResponse(regenStream("", guardCallFrame, regenStopFrame)),
		}}
		infos := &replyInfoRecorder{}
		ctx := ContextWithFirstEventClock(infos.context(context.Background()), &fakeFirstEventClock{window: time.Minute, restartOK: true})
		if policy != nil {
			ctx = ContextWithOverloadPolicy(ctx, policy)
		}
		events, err := guardClient(t, "test", upstream).Generate(ctx, guardRequest(t, guardTools("required", guardFunction, false)))
		if err != nil {
			t.Fatal(err)
		}
		return replyEvents(t, events), upstream.calls(), infos
	}
	offEvents, offSends, _ := run(nil)
	onEvents, onSends, infos := run(&fakeOverloadPolicy{allow: true})
	if replyShapes(onEvents) != replyShapes(offEvents) || onSends != offSends || onSends != 2 || infos.count(replyDiscardMark) != 0 {
		t.Fatalf("开启 %s（%d 次）与关闭 %s（%d 次），丢弃说明 %d", replyShapes(onEvents), onSends, replyShapes(offEvents), offSends, infos.count(replyDiscardMark))
	}
}

// 自动打开内置工具的观察器扣着思考（非流式）、之后流尾码 14：观察器不兜底、把思考放进扣住缓冲，随后整段丢弃、同账号重发；关闭时照旧交出思考再交出错误
func TestReplyHoldEdgeAutoToolsWatchThenOverload(t *testing.T) {
	for _, test := range []struct {
		name  string
		first parityRound
	}{
		{name: "只有思考", first: parityRound{chunks: []parityChunk{pThought("第一次思考")}, end: "trailer:14"}},
		{name: "思考和正文", first: parityRound{chunks: []parityChunk{pThought("第一次思考"), pText("部分")}, end: "trailer:14"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := autoToolRequest("auto-test", "你好")
			off := autoFallbackRun(t, request, autoFallbackSetup{}, test.first, autoAnswer("第二次思考", "回答"))
			policy := &fakeOverloadPolicy{allow: true}
			on := autoFallbackRun(t, request, autoFallbackSetup{wrap: func(ctx context.Context) context.Context {
				return ContextWithOverloadPolicy(ctx, policy)
			}}, test.first, autoAnswer("第二次思考", "回答"))
			if len(off.calls) != 1 || off.events[len(off.events)-1].Kind != EventError {
				t.Fatalf("关闭：上游 %d 次，事件 %s", len(off.calls), autoEventDigest(off.events))
			}
			onEvents, held := splitReplyHeld(on.events)
			if len(on.calls) != 2 || held != 2 || autoEventDigest(onEvents) != "reasoning=第二次思考| ; text=回答| ; usage=10/5/15 ; finish=stop|||false" {
				t.Fatalf("开启：上游 %d 次，扣住提示 %d 个，事件 %s", len(on.calls), held, autoEventDigest(onEvents))
			}
			if len(policy.observations()) != 1 || on.budget.Used() != 1 {
				t.Fatalf("ObserveResend=%v 已用=%d", policy.observations(), on.budget.Used())
			}
			if flags := on.record.requestFlags(); strings.Contains(flags, "regen_") || strings.Contains(flags, "auto_off") {
				t.Fatalf("过载不应触发自动工具兜底或停用：%s", flags)
			}
			// 中断记录的段：已交出的段带 ",d,"（例如 2.g=stop,d,…）；丢弃的第 1 段不带
			if segments := strings.Split(on.record.String(), ";"); len(segments) != 2 || strings.Contains(segments[0], ",d,") ||
				!strings.Contains(segments[1], ",d,") {
				t.Fatalf("中断记录应为第 1 段未交出、第 2 段已交出：%s", on.record.String())
			}
		})
	}
}

// Build 通道不扣住：开启与关闭的事件与发送次数相同
func TestReplyHoldEdgeBuildUnchanged(t *testing.T) {
	request := autoOff(autoToolRequest("auto-test", "你好"))
	first := parityRound{chunks: []parityChunk{pText("部分")}, end: "trailer:14"}
	off := autoFallbackRun(t, request, autoFallbackSetup{channel: "build"}, first, autoAnswer("想", "答"))
	on := autoFallbackRun(t, request, autoFallbackSetup{channel: "build", wrap: func(ctx context.Context) context.Context {
		return ContextWithOverloadPolicy(ctx, &fakeOverloadPolicy{allow: true})
	}}, first, autoAnswer("想", "答"))
	if autoEventDigest(on.events) != autoEventDigest(off.events) || len(on.calls) != len(off.calls) || on.clock.pauses.Load() != 0 {
		t.Fatalf("开启 %s（%d 次）与关闭 %s（%d 次）不同", autoEventDigest(on.events), len(on.calls), autoEventDigest(off.events), len(off.calls))
	}
	t.Logf("Build：%s（%d 次）", autoEventDigest(on.events), len(on.calls))
}

// 构造条件：只有非流式、挂了策略、Playground、不是 long-/full-/救援、不按官网分段时扣住
func TestReplyHoldEdgePredicate(t *testing.T) {
	policy := ContextWithOverloadPolicy(context.Background(), &fakeOverloadPolicy{allow: true})
	big := int64(40000)
	plain := GenerateRequest{}
	official := GenerationDefaults{ContinuedOutputTokens: 65536}
	for _, test := range []struct {
		name     string
		ctx      context.Context
		mutate   func(*GenerateRequest)
		build    bool
		resumed  bool
		defaults GenerationDefaults
		want     bool
	}{
		{name: "普通非流式", ctx: policy, want: true},
		{name: "功能关闭", ctx: context.Background()},
		{name: "流式", ctx: policy, mutate: func(r *GenerateRequest) { r.Stream = true }},
		{name: "long-", ctx: policy, mutate: func(r *GenerateRequest) { r.LongOutput = true }},
		{name: "full-", ctx: policy, mutate: func(r *GenerateRequest) { r.FullOutput = true }},
		{name: "Build", ctx: policy, build: true},
		{name: "救援换号", ctx: policy, resumed: true},
		{name: "按官网分段", ctx: policy, mutate: func(r *GenerateRequest) { r.Config.MaxOutputTokens = &big }, defaults: official},
		{name: "最大输出超过 32768 但模型没有官网续写", ctx: policy, mutate: func(r *GenerateRequest) { r.Config.MaxOutputTokens = &big }, want: true},
	} {
		request := plain
		if test.mutate != nil {
			test.mutate(&request)
		}
		if got := newReplyHold(test.ctx, request, test.build, test.resumed, test.defaults) != nil; got != test.want {
			t.Errorf("%s：扣住=%v，期望 %v", test.name, got, test.want)
		}
	}
}

// 首事件超时不够再来一次（按到扣住第一个事件的耗时判断）：不重发，错误作为唯一事件交出；假时钟
func TestReplyHoldEdgeFirstEventWindowShort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := func() (*RPCResponse, error) {
			time.Sleep(10 * time.Second)
			return streamResponse(regenStream(replyOverload14, replyFirstFrame))()
		}
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){slow, streamResponse(regenStream("", regenTextFrame, regenStopFrame))}}
		notes := &noteRecorder{}
		clock := &fakeFirstEventClock{window: 11 * time.Second, restartOK: true}
		ctx := ContextWithOverloadPolicy(ContextWithFirstEventClock(notes.context(context.Background()), clock), &fakeOverloadPolicy{allow: true})
		events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
		if err != nil {
			t.Fatal(err)
		}
		got := replyEvents(t, events)
		if upstream.calls() != 1 || len(got) != 1 || errCode(got[0]) != 14 || notes.count("首事件超时不到") != 1 {
			t.Fatalf("发送 %d 次，事件 %s，说明 %v", upstream.calls(), replyShapes(got), notes.notes)
		}
	})
}

// 首事件超时够不够再来一次按扣住第一个事件之前的耗时判断：正文 1 秒到、流尾码 14 在 61 秒，FIRST_EVENT_TIMEOUT 30 秒，仍同账号重发
// （按整次发送的耗时会判为不够、直接交出错误）
func TestReplyHoldFirstEventWindowUsesHeldTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := func() (*RPCResponse, error) {
			reader, writer := io.Pipe()
			go func() {
				time.Sleep(time.Second)
				_, _ = writer.Write([]byte("[[" + replyFirstFrame))
				time.Sleep(60 * time.Second)
				_, _ = writer.Write([]byte("]," + replyOverload14 + "]"))
				_ = writer.Close()
			}()
			return &RPCResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: reader}, nil
		}
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){slow, streamResponse(regenStream("", regenTextFrame, regenStopFrame))}}
		notes := &noteRecorder{}
		clock := &fakeFirstEventClock{window: 30 * time.Second, restartOK: true}
		ctx := ContextWithOverloadPolicy(ContextWithFirstEventClock(notes.context(context.Background()), clock), &fakeOverloadPolicy{allow: true})
		events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
		if err != nil {
			t.Fatal(err)
		}
		var all []Event
		for event := range events {
			all = append(all, event)
		}
		got, _ := splitReplyHeld(all)
		if upstream.calls() != 2 || replyShapes(got) != "text:hi|usage:|finish:finish=stop" {
			t.Fatalf("发送 %d 次，事件 %s，说明 %v", upstream.calls(), replyShapes(got), notes.notes)
		}
	})
}

// 丢弃之后中断记录的这一段改回未交出：第 1 次正文之后码 14（丢弃）、第 2 次没有输出就码 14、第 3 次写完，只有第 3 段带 ",d,"
func TestReplyHoldRoundsUndeliver(t *testing.T) {
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
		streamResponse(regenStream(replyOverload14, replyFirstFrame)),
		streamResponse(regenStream(replyOverload14)),
		streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
	}}
	record := NewInterruptRecord("", nil)
	clock := &fakeFirstEventClock{window: time.Minute, restartOK: true}
	ctx := ContextWithInterruptRecord(ContextWithFirstEventClock(context.Background(), clock), record)
	policy := &fakeOverloadPolicy{allow: true}
	ctx = ContextWithOverloadPolicy(ctx, policy)
	ctx = ContextWithRegenerationBudget(ctx, NewRegenerationBudget())
	events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
	if err != nil {
		t.Fatal(err)
	}
	got := replyEvents(t, events)
	segments := strings.Split(record.String(), ";")
	if upstream.calls() != 3 || replyShapes(got) != "text:hi|usage:|finish:finish=stop" || len(segments) != 3 ||
		strings.Contains(segments[0], ",d,") || strings.Contains(segments[1], ",d,") || !strings.Contains(segments[2], ",d,") {
		t.Fatalf("发送 %d 次，事件 %s，中断记录 %s", upstream.calls(), replyShapes(got), record.String())
	}
	// 第 1 次是输出中途的过载，第 2 次是首事件之前的过载（记它时计入过载耗时的估计）；第 2 次没有扣住任何事件，不调 ObserveHeld
	if !slices.Equal(policy.midOutput, []bool{true, false}) || policy.calls != "HDRRH" {
		t.Fatalf("ObserveResend 的输出中途 %v（期望 [true false]），调用顺序 %s（期望 HDRRH）", policy.midOutput, policy.calls)
	}
}

// 丢弃的那次用过自动打开的代码执行、之后错误交给 app 层（不允许同账号重发）：客户端什么都没收到，不记 auto_used；关闭时照旧记
func TestReplyHoldDiscardClearsAutoUsed(t *testing.T) {
	code := regenStream(replyOverload14, `[[[[[[null,null,null,null,null,null,null,[1,"print(2**10)"]],[null,null,null,null,null,null,null,null,[1,"1024"]]],"model"]]]]`,
		longTextFrame("结果是 1024", false))
	for _, test := range []struct {
		name   string
		policy *fakeOverloadPolicy
		want   string
	}{{name: "关闭", want: "no_tools,auto_code,auto_used"}, {name: "开启、不重发", policy: &fakeOverloadPolicy{allow: false}, want: "no_tools,auto_code"}} {
		t.Run(test.name, func(t *testing.T) {
			request := autoToolRequest("auto-test", "运行这段代码：print(2**10)")
			setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.raw = map[int]string{0: code} }}
			if test.policy != nil {
				policy := test.policy
				setup.wrap = func(ctx context.Context) context.Context { return ContextWithOverloadPolicy(ctx, policy) }
			}
			result := autoFallbackRun(t, request, setup)
			events, _ := splitReplyHeld(result.events)
			if len(result.calls) != 1 || len(events) == 0 || events[len(events)-1].Kind != EventError {
				t.Fatalf("上游 %d 次，事件 %s", len(result.calls), autoEventDigest(events))
			}
			if got := result.record.requestFlags(); got != test.want {
				t.Fatalf("标志 %s，期望 %s", got, test.want)
			}
		})
	}
}
