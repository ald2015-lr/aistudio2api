package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// 上游因自动工具报错时的退路与停用（docs/auto-tools.md 5.8、10.H1–H7 的 aistudio 部分）：情形一 HTTP 400（发送阶段与流尾）、情形二能认出是搜索额度的 429
// 去掉自动工具在同账号原样重发一次，重发成功后按模型 + 通道记忆；情形三分不清原因的 429 与 5xx 照原规则把错误交出，但本请求停用自动工具；带额度指标的
// 模型额度 429 与过载照原规则、不停用；原生续写被拒的 400 仍按原规则。app 层的冷却与换号见 internal/app 的同名测试。假上游，不联网

// 上游错误
func autoRejected400() *RPCError {
	return &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Request contains an invalid argument."}
}

// autoSearchQuota429 为额度指标含 search/grounding 的 429（情形二），retry 为上游给的重试时间
func autoSearchQuota429(retry time.Duration) *RPCError {
	return &RPCError{
		Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota).",
		Metadata:   map[string]string{"quota_metric": "generativelanguage.googleapis.com/search_grounding_requests", "quota_limit": "SearchGroundingPerDay"},
		RetryDelay: retry,
	}
}

// autoGroundingText429 为只有文案含 grounding 的 429（情形二的另一种认法）
func autoGroundingText429() *RPCError {
	return &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Quota exceeded for Grounding with Google Search requests."}
}

// autoBare429 为裸限流 429（没有额度指标，情形三）
func autoBare429() *RPCError {
	return &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
}

// autoTextQuota429 为只靠文案判出的额度 429（情形三）
func autoTextQuota429() *RPCError {
	return &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8,
		Message: "You exceeded your current quota, please check your plan and billing details."}
}

// autoModelQuota429 为带 quota_metric 的模型额度 429（与工具无关，不停用）
func autoModelQuota429() *RPCError {
	return &RPCError{
		Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8,
		Message:  "Quota exceeded for quota metric 'Generate requests' and limit 'Generate requests per minute per user'.",
		Metadata: map[string]string{"quota_metric": "alkalimakersuite-pa.googleapis.com/generate_requests_global", "quota_limit": "GeneratePerMinutePerProjectPerUser"},
	}
}

// autoInternal500 为过载策略认不出的 5xx（情形三）；autoOverload503 为模型过载（协议错误码 14，不停用）
func autoInternal500() *RPCError {
	return &RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13, Message: "Internal error encountered."}
}

func autoOverload503() *RPCError {
	return &RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14, Message: "This model is currently experiencing high demand."}
}

// autoTrailer 为只有流尾状态（没有任何帧）的 Playground 响应
func autoTrailer(status string) string {
	return regenStream(status)
}

const (
	autoL7Search400 = "自动打开内置工具 | 上游拒绝了带自动工具的请求（HTTP 400），去掉 google_search 原样重发"
	autoL7Quota     = "自动打开内置工具 | 上游拒绝了带自动工具的请求（搜索额度 HTTP 429），去掉 google_search 原样重发"
)

// autoL8 返回 L8 原文（时刻按服务器本地时区写）
func autoL8(until time.Time) string {
	return "自动打开内置工具 | 去掉自动工具后上游接受：auto-test（Playground）暂不自动打开内置工具（至 " + until.Local().Format("15:04:05") + "）"
}

// autoL10 返回 L10 原文
func autoL10(status int) string {
	return fmt.Sprintf("自动打开内置工具 | 带自动工具的发送遇到 HTTP %d（分不清是否由自动工具引起）：照原规则处理，本请求之后不再自动打开内置工具", status)
}

// autoUpstreamClient 返回带可注入时钟的 Client（拒绝记忆按它计时）与时钟的设置函数
func autoUpstreamClient(t *testing.T, setup autoFallbackSetup, rounds ...parityRound) (*Client, *autoFallbackUpstream, func(time.Time)) {
	t.Helper()
	client, upstream := autoFallbackClient(t, setup, rounds...)
	// clock 为只放一个时刻的通道（取出再放回，读写都不用另加锁）
	clock := make(chan time.Time, 1)
	clock <- time.Date(2026, 12, 14, 10, 0, 0, 0, time.Local)
	client.autoToolRejections.now = func() time.Time {
		now := <-clock
		clock <- now
		return now
	}
	return client, upstream, func(now time.Time) {
		<-clock
		clock <- now
	}
}

// autoNoTools 判断请求没带任何工具（Playground 请求第 7 项缺省或为 null）
func autoNoTools(t *testing.T, call autoFallbackCall) bool {
	t.Helper()
	wire := autoWire6(t, call)
	return wire == "<absent>" || wire == "null"
}

// autoWithState 返回把 state 挂在上下文上的环境（同一请求的几次尝试共用，与 app 层的换号循环相同）
func autoWithState(setup autoFallbackSetup, state *AutoToolState) autoFallbackSetup {
	inner := setup.wrap
	setup.wrap = func(ctx context.Context) context.Context {
		if inner != nil {
			ctx = inner(ctx)
		}
		return ContextWithAutoToolState(ctx, state)
	}
	return setup
}

// TestAutoToolUpstreamRejected 见 docs/auto-tools.md 10.H1、H2：提前开的请求发送阶段 400 → 先停用、去掉自动工具在同账号原样重发一次（不占重新生成次数）：
// 重发成功 → 写 L7、L8，补 auto_off，同模型同通道下一个请求不提前开（L2 原因为记忆期），30 分钟后（注入时钟）恢复；重发仍 400 → 照原样返回这次的错误
// （对外文案与 off 相同），不记忆
func TestAutoToolUpstreamRejected(t *testing.T) {
	setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.errs = map[int]error{0: autoRejected400()} }}
	client, upstream, setClock := autoUpstreamClient(t, setup, parityRound{}, autoAnswer("想", "答"), autoAnswer("想", "答"), autoAnswer("想", "答"))
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.Local)
	request := autoToolRequest("auto-test", "网络搜索最新新闻")
	first := autoFallbackGenerate(t, client, upstream, request, setup)
	if first.err != nil || len(first.calls) != 2 || autoWire6(t, first.calls[0]) != autoSearchWire || !autoNoTools(t, first.calls[1]) {
		t.Fatalf("H1：错误 %v，上游 %d 次", first.err, len(first.calls))
	}
	if got := autoEventDigest(first.events); got != "reasoning=想| ; text=答| ; usage=10/5/15 ; finish=stop|||false" {
		t.Fatalf("H1：事件 = %s", got)
	}
	infos, notes := autoAutoLines(first)
	if fmt.Sprint(notes) != "["+autoL7Search400+"]" || len(infos) != 2 || infos[1] != autoL8(now.Add(30*time.Minute)) {
		t.Fatalf("H1：INFO %q，WARN %q", infos, notes)
	}
	if first.record.requestFlags() != "no_tools,auto_search,auto_off" || first.budget.Used() != 0 {
		t.Fatalf("H1：标志 %s，重新生成 %d 次", first.record.requestFlags(), first.budget.Used())
	}
	// 记忆期内：同模型同通道的下一个请求不提前开，L2 写记忆期
	second := autoFallbackGenerate(t, client, upstream, request, setup)
	infos, _ = autoAutoLines(second)
	if second.err != nil || len(second.calls) != 1 || !autoNoTools(t, second.calls[0]) || len(infos) != 1 ||
		infos[0] != "自动打开内置工具 | 不提前打开 google_search：本模型在 Playground 上暂不自动打开（上游拒绝过，至 "+now.Add(30*time.Minute).Format("15:04:05")+"） | 依据=联网/搜索类词语、时效信息类词语" {
		t.Fatalf("H1 记忆期：上游 %d 次，INFO %q", len(second.calls), infos)
	}
	// 30 分钟后恢复
	setClock(now.Add(30 * time.Minute))
	third := autoFallbackGenerate(t, client, upstream, request, setup)
	if third.err != nil || len(third.calls) != 1 || autoWire6(t, third.calls[0]) != autoSearchWire {
		t.Fatalf("H1 记忆到期：上游 %d 次", len(third.calls))
	}

	// H2：重发仍 400 → 返回这次的错误，不记忆
	twice := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
		upstream.errs = map[int]error{0: autoRejected400(), 1: autoRejected400()}
	}}
	client, upstream, _ = autoUpstreamClient(t, twice, parityRound{}, parityRound{}, autoAnswer("想", "答"))
	got := autoFallbackGenerate(t, client, upstream, request, twice)
	off := autoFallbackRun2(t, autoOff(request), autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
		upstream.errs = map[int]error{0: autoRejected400()}
	}})
	var rpcError *RPCError
	if got.err == nil || off.err == nil || got.err.Error() != off.err.Error() || !errors.As(got.err, &rpcError) || rpcError.StatusCode != http.StatusBadRequest ||
		len(got.calls) != 2 {
		t.Fatalf("H2：错误 %v / off %v，上游 %d 次", got.err, off.err, len(got.calls))
	}
	infos, notes = autoAutoLines(got)
	if fmt.Sprint(notes) != "["+autoL7Search400+"]" || len(infos) != 1 || got.record.requestFlags() != "no_tools,auto_search,auto_off" {
		t.Fatalf("H2：INFO %q，WARN %q，标志 %s", infos, notes, got.record.requestFlags())
	}
	if next := autoFallbackGenerate(t, client, upstream, request, twice); next.err != nil || len(next.calls) != 1 || autoWire6(t, next.calls[0]) != autoSearchWire {
		t.Fatalf("H2：重发仍失败时不应记忆：错误 %v，上游 %d 次", next.err, len(next.calls))
	}

	// H2（流尾）：发送阶段 400 去掉自动工具重发、重发的流尾仍是 400；发送阶段搜索额度 429 重发、流尾仍是搜索额度 429（settleAutoRetry 看到同类错误）→ 错误
	// 照原规则交出（客户端事件与 off 下同样流尾时相同），不记忆（没有 L8），同一 Client 的下一个请求照常提前开
	for name, test := range map[string]struct {
		err     error
		trailer string
		l7      string
	}{
		"400":      {autoRejected400(), `[3,"Request contains an invalid argument."]`, autoL7Search400},
		"搜索额度 429": {autoSearchQuota429(0), `[8,"Quota exceeded for Grounding with Google Search requests."]`, autoL7Quota},
	} {
		setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
			upstream.errs = map[int]error{0: test.err}
			upstream.raw = map[int]string{1: autoTrailer(test.trailer)}
		}}
		client, upstream, _ := autoUpstreamClient(t, setup, parityRound{}, parityRound{}, autoAnswer("想", "答"))
		got := autoFallbackGenerate(t, client, upstream, request, setup)
		off := autoFallbackRun2(t, autoOff(request), autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
			upstream.raw = map[int]string{0: autoTrailer(test.trailer)}
		}})
		if got.err != nil || len(got.calls) != 2 || !autoNoTools(t, got.calls[1]) || len(summarizeLong(got.events).errs) != 1 ||
			autoEventDigest(got.events) != autoEventDigest(off.events) {
			t.Fatalf("H2 流尾 %s：错误 %v，上游 %d 次，事件 %s / off %s", name, got.err, len(got.calls), autoEventDigest(got.events), autoEventDigest(off.events))
		}
		infos, notes := autoAutoLines(got)
		if fmt.Sprint(notes) != "["+test.l7+"]" || slices.ContainsFunc(infos, func(line string) bool { return strings.Contains(line, "去掉自动工具后上游接受") }) ||
			got.record.requestFlags() != "no_tools,auto_search,auto_off" {
			t.Fatalf("H2 流尾 %s：INFO %q，WARN %q，标志 %s", name, infos, notes, got.record.requestFlags())
		}
		if next := autoFallbackGenerate(t, client, upstream, request, setup); next.err != nil || len(next.calls) != 1 || autoWire6(t, next.calls[0]) != autoSearchWire {
			t.Fatalf("H2 流尾 %s：重发的流尾仍是同类错误时不应记忆：错误 %v，上游 %d 次", name, next.err, len(next.calls))
		}
	}
}

// autoFallbackRun2 与 autoFallbackRun 相同，但 Generate 返回错误时记进结果、不让测试失败
func autoFallbackRun2(t *testing.T, request GenerateRequest, setup autoFallbackSetup, rounds ...parityRound) autoFallbackResult {
	t.Helper()
	client, upstream := autoFallbackClient(t, setup, rounds...)
	return autoFallbackGenerate(t, client, upstream, request, setup)
}

// TestAutoToolUpstreamRejectedLater 见 docs/auto-tools.md 10.H3：兜底打开搜索的那次发送在发送阶段 400、提前开的请求流尾 400（普通请求与 long- 第一轮，
// long- 经续写循环原样交回）都同 H1：去掉自动工具在同账号原样重发一次，成功后写 L7、L8、补 auto_off；流尾那次的中断记录下一步为“去掉自动工具重发”。
// 对照：带了工具的请求思考先交出之后流尾 400，算已交出，照原规则以错误结束、不走退路
func TestAutoToolUpstreamRejectedLater(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.Local)
	// 兜底那次发送阶段 400
	setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.errs = map[int]error{1: autoRejected400()} }}
	client, upstream, _ := autoUpstreamClient(t, setup, autoRound(pThought("第一次"), autoSearchFinish), parityRound{}, autoAnswer("第三次", "答"))
	result := autoFallbackGenerate(t, client, upstream, autoToolRequest("auto-test", "最新新闻"), setup)
	if result.err != nil || len(result.calls) != 3 || autoWire6(t, result.calls[1]) != autoSearchWire || !autoNoTools(t, result.calls[2]) {
		t.Fatalf("兜底那次 400：错误 %v，上游 %d 次", result.err, len(result.calls))
	}
	infos, notes := autoAutoLines(result)
	if len(notes) != 2 || notes[0] != autoL3First || notes[1] != autoL7Search400 || !slices.Contains(infos, autoL8(now.Add(30*time.Minute))) ||
		result.record.requestFlags() != "no_tools,regen_search,auto_off" || summarizeLong(result.events).reasoning != "第三次" {
		t.Fatalf("兜底那次 400：INFO %q，WARN %q，标志 %s，事件 %s", infos, notes, result.record.requestFlags(), autoEventDigest(result.events))
	}
	// 流尾 400（普通请求与 long-）
	for name, request := range map[string]GenerateRequest{
		"普通请求":       autoToolRequest("auto-test", "网络搜索最新新闻"),
		"普通请求（流式）":   autoStreaming(autoToolRequest("auto-test", "网络搜索最新新闻")),
		"long-":      autoLongRequest("网络搜索最新新闻"),
		"不包裹的 full-": autoFullRequest("网络搜索最新新闻", false),
	} {
		setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
			upstream.raw = map[int]string{0: autoTrailer(`[3,"Request contains an invalid argument."]`)}
		}}
		client, upstream, _ := autoUpstreamClient(t, setup, parityRound{}, autoAnswer("想", "答"))
		result := autoFallbackGenerate(t, client, upstream, request, setup)
		if result.err != nil || len(result.calls) != 2 || autoWire6(t, result.calls[0]) != autoSearchWire || !autoNoTools(t, result.calls[1]) {
			t.Fatalf("%s 流尾 400：错误 %v，上游 %d 次", name, result.err, len(result.calls))
		}
		infos, notes := autoAutoLines(result)
		if fmt.Sprint(notes) != "["+autoL7Search400+"]" || !slices.Contains(infos, autoL8(now.Add(30*time.Minute))) ||
			!strings.HasSuffix(result.record.requestFlags(), "auto_search,auto_off") || summarizeLong(result.events).text != "答" {
			t.Fatalf("%s 流尾 400：INFO %q，WARN %q，标志 %s，事件 %s", name, infos, notes, result.record.requestFlags(), autoEventDigest(result.events))
		}
		if lines := interruptLines(result.notes); len(lines) != 1 || !strings.HasSuffix(lines[0], "下一步=去掉自动工具重发") {
			t.Fatalf("%s 流尾 400：中断记录 %q", name, lines)
		}
	}
	// 对照：思考先交出（这次发送已带工具，不扣思考）之后流尾 400：算已交出，照原规则以错误结束
	setup = autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
		upstream.raw = map[int]string{0: regenStream(`[3,"Request contains an invalid argument."]`, longTextFrame("想", true))}
	}}
	result = autoFallbackRun2(t, autoToolRequest("auto-test", "网络搜索最新新闻"), setup, parityRound{}, autoAnswer("不应", "发出"))
	_, notes = autoAutoLines(result)
	if result.err != nil || len(result.calls) != 1 || len(notes) != 0 || strings.Contains(result.record.requestFlags(), "auto_off") ||
		len(summarizeLong(result.events).errs) != 1 {
		t.Fatalf("思考之后流尾 400：错误 %v，上游 %d 次，WARN %q，标志 %s，事件 %s", result.err, len(result.calls), notes, result.record.requestFlags(), autoEventDigest(result.events))
	}
}

// TestAutoToolUpstreamPrefill 见 docs/auto-tools.md 10.H4：原生续写被拒的 400（发送阶段与流尾）仍按原规则改回补用户消息重发，不当成工具被拒：不写 L7、
// 不补 auto_off、不记忆，重发照样带提前开的搜索
func TestAutoToolUpstreamPrefill(t *testing.T) {
	rejected := &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Requests ending with a model turn are not supported."}
	for name, setup := range map[string]autoFallbackSetup{
		"发送阶段": {prepare: func(upstream *autoFallbackUpstream) { upstream.errs = map[int]error{0: rejected} }},
		"流尾": {prepare: func(upstream *autoFallbackUpstream) {
			upstream.raw = map[int]string{0: autoTrailer(`[3,"Requests ending with a model turn are not supported."]`)}
		}},
	} {
		forgetPrefillRejection(t, "auto-test")
		request := autoToolRequest("auto-test", "网络搜索最新新闻")
		request.Contents = append(request.Contents, Content{Role: RoleAssistant, Parts: []Part{{Text: "前面写了一半"}}})
		request.PrefillTail = true
		result := autoFallbackRun2(t, request, setup, parityRound{}, autoAnswer("想", "答"))
		if result.err != nil || len(result.calls) != 2 || autoWire6(t, result.calls[0]) != autoSearchWire || autoWire6(t, result.calls[1]) != autoSearchWire {
			t.Fatalf("%s：错误 %v，上游 %d 次", name, result.err, len(result.calls))
		}
		last := result.calls[1].request.Contents
		if last[len(last)-1].Role != RoleUser {
			t.Fatalf("%s：应改回补用户消息", name)
		}
		infos, notes := autoAutoLines(result)
		if len(notes) != 0 || len(infos) != 1 || result.record.requestFlags() != "no_tools,auto_search" {
			t.Fatalf("%s：INFO %q，WARN %q，标志 %s", name, infos, notes, result.record.requestFlags())
		}
		forgetPrefillRejection(t, "auto-test")
	}
}

// TestAutoToolUpstreamDisabled 见 docs/auto-tools.md 10.H5（复查意见第 3 条）：①400 退路重发后模型再以 10 + call:google_search 结束 → 不再兜底（观察器不武装，
// 不扣思考），结果与 off 时同样的上游输出相同；②退路重发遇裸限流 429 → 照原规则交出错误（不写 L10：重发已不带自动工具），同一请求之后的尝试（app 层换号，
// 共用 AutoToolState）不带任何自动工具、不扣思考；③本请求已用过退路再遇 400 → 照原规则返回错误，L7 写“本请求已重发过一次”
func TestAutoToolUpstreamDisabled(t *testing.T) {
	request := autoToolRequest("auto-test", "网络搜索最新新闻")
	// ①
	setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.errs = map[int]error{0: autoRejected400()} }}
	result := autoFallbackRun2(t, request, setup, parityRound{}, autoRound(pThought("想"), autoSearchFinish), autoAnswer("不应", "发出"))
	off := autoFallbackRun2(t, autoOff(request), autoFallbackSetup{}, autoRound(pThought("想"), autoSearchFinish), autoAnswer("不应", "发出"))
	_, notes := autoAutoLines(result)
	if result.err != nil || len(result.calls) != 2 || autoEventDigest(result.events) != autoEventDigest(off.events) || fmt.Sprint(notes) != "["+autoL7Search400+"]" ||
		result.clock.pauses.Load() != 0 || result.record.requestFlags() != "no_tools,auto_search,auto_off" {
		t.Fatalf("①：错误 %v，上游 %d 次，事件 %s / off %s，WARN %q，暂停 %d，标志 %s", result.err, len(result.calls), autoEventDigest(result.events),
			autoEventDigest(off.events), notes, result.clock.pauses.Load(), result.record.requestFlags())
	}
	// ②
	state := NewAutoToolState()
	setup = autoWithState(autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
		upstream.errs = map[int]error{0: autoRejected400(), 1: autoBare429()}
	}}, state)
	client, upstream, _ := autoUpstreamClient(t, setup, parityRound{}, parityRound{}, autoAnswer("想", "答"))
	result = autoFallbackGenerate(t, client, upstream, request, setup)
	var rpcError *RPCError
	if !errors.As(result.err, &rpcError) || rpcError.StatusCode != http.StatusTooManyRequests || len(result.calls) != 2 {
		t.Fatalf("②：错误 %v，上游 %d 次", result.err, len(result.calls))
	}
	infos, notes := autoAutoLines(result)
	if fmt.Sprint(notes) != "["+autoL7Search400+"]" || len(infos) != 1 {
		t.Fatalf("②：重发失败不记忆、不写 L10：INFO %q，WARN %q", infos, notes)
	}
	next := autoFallbackGenerate(t, client, upstream, request, setup)
	infos, notes = autoAutoLines(next)
	if next.err != nil || len(next.calls) != 1 || !autoNoTools(t, next.calls[0]) || next.clock.pauses.Load() != 0 || len(infos)+len(notes) != 0 {
		t.Fatalf("②之后的尝试：错误 %v，上游 %d 次，暂停 %d，INFO %q，WARN %q", next.err, len(next.calls), next.clock.pauses.Load(), infos, notes)
	}
	// ③
	used := NewAutoToolState()
	used.takeFallback()
	setup = autoWithState(autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.errs = map[int]error{0: autoRejected400()} }}, used)
	result = autoFallbackRun2(t, request, setup, parityRound{}, autoAnswer("不应", "发出"))
	_, notes = autoAutoLines(result)
	if result.err == nil || len(result.calls) != 1 || fmt.Sprint(notes) != "[自动打开内置工具 | 上游拒绝了带自动工具的请求（HTTP 400），但本请求已重发过一次，按原规则返回错误]" ||
		result.record.requestFlags() != "no_tools,auto_search,auto_off" || !used.isDisabled() {
		t.Fatalf("③：错误 %v，上游 %d 次，WARN %q，标志 %s", result.err, len(result.calls), notes, result.record.requestFlags())
	}
}

// TestAutoToolUpstreamDenied 见 docs/auto-tools.md 5.8 第 3 步与第 13 节合并后整体复查第 4 条：情形一（400）与情形二（搜索额度 429）去掉自动工具重发之前
// ReserveRegeneration 不准入（ACCOUNT_RPM_LIMIT 已满）时，先停用本请求的自动工具、补 auto_off，写 L7 的换号写法，把上游错误包成 *AutoToolRetryError 交出
// （Unwrap 为上游原错误，app 层据此换号再试、不冷却），不在本账号重发。三处都核对：第一次发送阶段、流尾、兜底打开搜索之后那次重新生成的发送阶段。
// 本请求已用过退路时照旧按原规则交出上游原错误（不包），L7 写“本请求已重发过一次”（见 TestAutoToolUpstreamDisabled ③）
func TestAutoToolUpstreamDenied(t *testing.T) {
	model, _ := autoToolModel("auto-test")
	leased := func(t *testing.T, limit int, prepare func(upstream *autoFallbackUpstream)) autoFallbackSetup {
		pool := newRateTestPool(t, time.Minute, limit, 2, indexTestAccount(longTestAccount, BenefitTierFree, []Model{model}))
		lease := mustTryAcquire(t, pool, AccountSelection{ModelID: model.ID, Method: "generateContent"})
		t.Cleanup(func() { _ = lease.Release() })
		return autoFallbackSetup{
			wrap: func(ctx context.Context) context.Context { return ContextWithAccountLease(ctx, lease) },
			prepare: func(upstream *autoFallbackUpstream) {
				upstream.send = func(context.Context, int) { lease.RecordGenerationSent() }
				prepare(upstream)
			},
		}
	}
	retryOf := func(result autoFallbackResult) *AutoToolRetryError {
		err := result.err
		for _, event := range result.events {
			if event.Kind == EventError {
				err = event.Err
			}
		}
		var retry *AutoToolRetryError
		if errors.As(err, &retry) {
			return retry
		}
		return nil
	}
	for _, test := range []struct {
		name, label string
		limit       int
		prepare     func(upstream *autoFallbackUpstream)
		rounds      []parityRound
		prompt      string
		calls       int
		flags       string
		status      int
	}{
		{"第一次发送阶段 400", "HTTP 400", 1, func(upstream *autoFallbackUpstream) { upstream.errs = map[int]error{0: autoRejected400()} },
			[]parityRound{{}, autoAnswer("不应", "发出")}, "网络搜索最新新闻", 1, "no_tools,auto_search,auto_off", http.StatusBadRequest},
		{"第一次发送阶段搜索额度 429", "搜索额度 HTTP 429", 1, func(upstream *autoFallbackUpstream) { upstream.errs = map[int]error{0: autoSearchQuota429(0)} },
			[]parityRound{{}, autoAnswer("不应", "发出")}, "网络搜索最新新闻", 1, "no_tools,auto_search,auto_off", http.StatusTooManyRequests},
		{"流尾 400", "HTTP 400", 1, func(upstream *autoFallbackUpstream) {
			upstream.raw = map[int]string{0: regenStream(`[3,"Request contains an invalid argument."]`)}
		}, []parityRound{{}, autoAnswer("不应", "发出")}, "网络搜索最新新闻", 1, "no_tools,auto_search,auto_off", http.StatusBadRequest},
		{"兜底之后的发送阶段 400", "HTTP 400", 2, func(upstream *autoFallbackUpstream) { upstream.errs = map[int]error{1: autoRejected400()} },
			[]parityRound{autoRound(autoSearchFinish), {}, autoAnswer("不应", "发出")}, "最新新闻", 2, "no_tools,regen_search,auto_off", http.StatusBadRequest},
	} {
		state := NewAutoToolState()
		setup := autoWithState(leased(t, test.limit, test.prepare), state)
		result := autoFallbackRun2(t, autoToolRequest(model.ID, test.prompt), setup, test.rounds...)
		retry := retryOf(result)
		var rpcError *RPCError
		if retry == nil || !strings.HasPrefix(retry.Denied, "每分钟名额 ") || !errors.As(retry, &rpcError) || rpcError.StatusCode != test.status ||
			len(result.calls) != test.calls {
			t.Fatalf("%s：应交出 AutoToolRetryError（上游 %d）：错误 %v，事件 %s，上游 %d 次", test.name, test.status, result.err, autoEventDigest(result.events),
				len(result.calls))
		}
		_, notes := autoAutoLines(result)
		want := "自动打开内置工具 | 上游拒绝了带自动工具的请求（" + test.label + "），但" + retry.Denied + "，不在本账号马上重发，交给生成服务再试（不冷却账号，之后的尝试不带自动工具）"
		if !slices.Contains(notes, want) || result.record.requestFlags() != test.flags || !state.isDisabled() {
			t.Fatalf("%s：WARN %q，标志 %s，停用 %v", test.name, notes, result.record.requestFlags(), state.isDisabled())
		}
	}
	if autoErrorFallbackNote("HTTP 400", []string{autoToolSearch}, autoReasonResentOnce, false) !=
		"自动打开内置工具 | 上游拒绝了带自动工具的请求（HTTP 400），但本请求已重发过一次，按原规则返回错误" {
		t.Fatal("本请求已重发过一次的 L7 写法不应改变")
	}
}

// TestAutoToolUpstreamSearchQuota 见 docs/auto-tools.md 10.H6：能认出是搜索额度的 429（quota_metric 含 search/grounding、文案含 grounding，发送阶段与流尾）：
// 去掉自动工具在同账号原样重发一次（错误不交给 app 层：不冷却、不换号），成功后记忆（有重试时间时按它，没有时 30 分钟，最长到次日额度重置）；重发仍是
// 搜索额度 429 → 照原样返回错误、不记忆；这次发送不带 google_search（只带代码执行）时不算搜索额度，按情形三
func TestAutoToolUpstreamSearchQuota(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.Local)
	request := autoToolRequest("auto-test", "网络搜索最新新闻")
	for _, test := range []struct {
		name  string
		err   error
		raw   string
		until time.Time
	}{
		{"额度指标含 search（RetryDelay 90s）", autoSearchQuota429(90 * time.Second), "", now.Add(90 * time.Second)},
		{"文案含 grounding", autoGroundingText429(), "", now.Add(30 * time.Minute)},
		{"重试时间超过次日额度重置", autoSearchQuota429(48 * time.Hour), "", nextQuotaDay(now)},
		{"流尾（ErrorInfo 的 quota_metric 含 grounding）", nil, autoTrailer(`[8,"Resource has been exhausted (e.g. check quota).",[["type.googleapis.com/google.rpc.ErrorInfo",` +
			`["RATE_LIMIT_EXCEEDED","googleapis.com",[["quota_metric","generativelanguage.googleapis.com/grounding_requests"]]]]]]`), now.Add(30 * time.Minute)},
	} {
		setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
			if test.err != nil {
				upstream.errs = map[int]error{0: test.err}
			} else {
				upstream.raw = map[int]string{0: test.raw}
			}
		}}
		client, upstream, _ := autoUpstreamClient(t, setup, parityRound{}, autoAnswer("想", "答"))
		result := autoFallbackGenerate(t, client, upstream, request, setup)
		if result.err != nil || len(result.calls) != 2 || !autoNoTools(t, result.calls[1]) || summarizeLong(result.events).text != "答" {
			t.Fatalf("%s：错误 %v，上游 %d 次，事件 %s", test.name, result.err, len(result.calls), autoEventDigest(result.events))
		}
		infos, notes := autoAutoLines(result)
		if fmt.Sprint(notes) != "["+autoL7Quota+"]" || len(infos) != 2 || infos[1] != autoL8(test.until) ||
			result.record.requestFlags() != "no_tools,auto_search,auto_off" {
			t.Fatalf("%s：INFO %q，WARN %q，标志 %s", test.name, infos, notes, result.record.requestFlags())
		}
	}
	// 重发仍是搜索额度 429：返回错误、不记忆
	setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) {
		upstream.errs = map[int]error{0: autoSearchQuota429(0), 1: autoSearchQuota429(0)}
	}}
	client, upstream, _ := autoUpstreamClient(t, setup, parityRound{}, parityRound{}, autoAnswer("想", "答"))
	result := autoFallbackGenerate(t, client, upstream, request, setup)
	if !searchQuotaError(result.err) || len(result.calls) != 2 {
		t.Fatalf("重发仍失败：错误 %v，上游 %d 次", result.err, len(result.calls))
	}
	if next := autoFallbackGenerate(t, client, upstream, request, setup); next.err != nil || autoWire6(t, next.calls[0]) != autoSearchWire {
		t.Fatalf("重发仍失败时不应记忆：错误 %v", next.err)
	}
	// 只带代码执行：不算搜索额度，按情形三（停用、写 L10、错误照原规则交出）
	state := NewAutoToolState()
	setup = autoWithState(autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.errs = map[int]error{0: autoSearchQuota429(0)} }}, state)
	result = autoFallbackRun2(t, autoToolRequest("auto-test", "运行这段代码"), setup, parityRound{}, autoAnswer("不应", "发出"))
	_, notes := autoAutoLines(result)
	if result.err == nil || len(result.calls) != 1 || autoWire6(t, result.calls[0]) != `[[[]]]` || fmt.Sprint(notes) != "["+autoL10(http.StatusTooManyRequests)+"]" ||
		result.record.requestFlags() != "no_tools,auto_code,auto_off" || !state.isDisabled() {
		t.Fatalf("只带代码执行：错误 %v，上游 %d 次，WARN %q，标志 %s", result.err, len(result.calls), notes, result.record.requestFlags())
	}
}

// TestAutoToolUpstreamUnclear 见 docs/auto-tools.md 10.H7：分不清原因的错误（裸限流 429、只靠文案判出的额度 429、发送阶段 500）照原规则交出（app 层冷却、
// 换号），写 L10、补 auto_off，本请求之后的尝试不带自动工具；流尾 5xx 的同账号原样重发去掉自动工具。对照：带 quota_metric（不含 search/grounding）的模型
// 额度 429、过载 503 照原规则，不停用（之后的尝试照常提前开，流尾过载的原样重发仍带工具），不写 L10。long- 第一轮还没交出时的流尾 500 经续写循环原样
// 交回 Generate，同样停用、原样重发不带自动工具
func TestAutoToolUpstreamUnclear(t *testing.T) {
	request := autoToolRequest("auto-test", "网络搜索最新新闻")
	for _, test := range []struct {
		name    string
		err     *RPCError
		disable bool
	}{
		{"裸限流 429", autoBare429(), true},
		{"只靠文案判出的额度 429", autoTextQuota429(), true},
		{"发送阶段 500", autoInternal500(), true},
		{"模型额度 429", autoModelQuota429(), false},
		{"过载 503", autoOverload503(), false},
	} {
		state := NewAutoToolState()
		setup := autoWithState(autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.errs = map[int]error{0: test.err} }}, state)
		client, upstream, _ := autoUpstreamClient(t, setup, parityRound{}, autoAnswer("想", "答"))
		result := autoFallbackGenerate(t, client, upstream, request, setup)
		var rpcError *RPCError
		if !errors.As(result.err, &rpcError) || rpcError != test.err || len(result.calls) != 1 {
			t.Fatalf("%s：错误应照原样交出：%v，上游 %d 次", test.name, result.err, len(result.calls))
		}
		_, notes := autoAutoLines(result)
		flags := result.record.requestFlags()
		if test.disable && (fmt.Sprint(notes) != "["+autoL10(test.err.StatusCode)+"]" || flags != "no_tools,auto_search,auto_off" || !state.isDisabled()) ||
			!test.disable && (len(notes) != 0 || flags != "no_tools,auto_search" || state.isDisabled()) {
			t.Fatalf("%s：WARN %q，标志 %s，停用 %v", test.name, notes, flags, state.isDisabled())
		}
		// 同一请求之后的尝试（app 层换号）
		next := autoFallbackGenerate(t, client, upstream, request, setup)
		if next.err != nil || len(next.calls) != 1 || autoNoTools(t, next.calls[0]) != test.disable {
			t.Fatalf("%s：之后的尝试：错误 %v，带工具 %s", test.name, next.err, autoWire6(t, next.calls[0]))
		}
	}
	// 流尾 5xx：写 L10，同一 Generate 里的原样重发去掉自动工具；流尾过载照原样重发、仍带工具。普通请求与 long-（第一轮还没交出，经续写循环原样交回
	// Generate）各一
	for name, test := range map[string]struct {
		trailer string
		disable bool
		request GenerateRequest
	}{
		"流尾 500":          {`[13,"Internal error encountered."]`, true, request},
		"流尾过载":            {`[14,"This model is currently experiencing high demand."]`, false, request},
		"long- 第一轮流尾 500": {`[13,"Internal error encountered."]`, true, autoLongRequest("网络搜索最新新闻")},
	} {
		setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.raw = map[int]string{0: autoTrailer(test.trailer)} }}
		result := autoFallbackRun2(t, test.request, setup, parityRound{}, autoAnswer("想", "答"))
		if result.err != nil || len(result.calls) != 2 || autoWire6(t, result.calls[0]) != autoSearchWire || autoNoTools(t, result.calls[1]) != test.disable ||
			summarizeLong(result.events).text != "答" {
			t.Fatalf("%s：错误 %v，上游 %d 次，事件 %s", name, result.err, len(result.calls), autoEventDigest(result.events))
		}
		_, notes := autoAutoLines(result)
		flags := strings.TrimPrefix(result.record.requestFlags(), "long,")
		if test.disable && (fmt.Sprint(notes) != "["+autoL10(http.StatusInternalServerError)+"]" || flags != "no_tools,auto_search,auto_off") ||
			!test.disable && (len(notes) != 0 || flags != "no_tools,auto_search") {
			t.Fatalf("%s：WARN %q，标志 %s", name, notes, result.record.requestFlags())
		}
		// 重新生成说明与中断记录的“输入”照实写：停用之后的原样重发去掉了自动工具时写“已去掉自动工具”，不再写“原样重发”
		input := map[bool]string{true: "输入=已去掉自动工具", false: "输入=原样重发"}[test.disable]
		lines := interruptLines(result.notes)
		result.notes.mu.Lock()
		regenerated := slices.ContainsFunc(result.notes.notes, func(line string) bool {
			return strings.HasPrefix(line, "客户端还没收到内容，同账号重新生成 | 第 1/2 次 | ") && strings.HasSuffix(line, "| "+input)
		})
		result.notes.mu.Unlock()
		if !regenerated || len(lines) != 1 || !strings.HasSuffix(lines[0], "下一步=同账号重新生成（"+input+"）") {
			t.Fatalf("%s：重新生成说明应写 %s：中断记录 %q", name, input, lines)
		}
	}
}

// TestAutoToolUpstreamClassify 5.8 的分类（autoUpstreamError、searchQuotaError）逐个：情形一 400（原生续写被拒的 400 只在这次发送以模型轮结尾时除外）、情形二
// 搜索额度 429（只在这次发送带 google_search 时）、情形三裸限流 429、只靠文案判出的额度 429、过载策略认不出的 5xx；带额度指标的模型额度 429、过载、Build
// 停用（PROXY_GENERATION_DISABLED 的 400，流式与单次代理）、401、403、输入超过上限（429 与 400）、*PrefillRetryError、不是上游 HTTP 错误的照原规则
func TestAutoToolUpstreamClassify(t *testing.T) {
	search, code := []string{autoToolSearch}, []string{autoToolCode}
	inputLimit := &RPCError{StatusCode: http.StatusTooManyRequests, Message: "The input token count (2000000) exceeds the maximum number of tokens allowed (1048576)."}
	prefill := &RPCError{StatusCode: http.StatusBadRequest, Message: "Requests ending with a model turn are not supported."}
	// 输入超过上限上游有时按 400 INVALID_ARGUMENT 返回（input_limit.go）：去掉工具声明也放不下，照原规则，不走情形一
	inputLimit400 := &RPCError{StatusCode: http.StatusBadRequest, Code: 3,
		Message: "The input token count (2000000) exceeds the maximum number of tokens allowed (1048576)."}
	buildStreamDisabled := &RPCError{Method: buildProxyStreamedMethod, StatusCode: http.StatusBadRequest, Code: 3, Message: buildPauseStreamMessage}
	buildUnaryDisabled := &RPCError{Method: buildProxyUnaryMethod, StatusCode: http.StatusBadRequest, Code: 3, Message: buildPauseUnaryMessage}
	for _, test := range []struct {
		name        string
		err         error
		sent        []string
		prefillTail bool
		want        autoErrorKind
	}{
		{"400", autoRejected400(), search, false, autoErrorRejected},
		{"原生续写被拒的 400（以模型轮结尾）", prefill, search, true, autoErrorUnrelated},
		{"同样文案的 400（不以模型轮结尾）", prefill, search, false, autoErrorRejected},
		{"搜索额度 429", autoSearchQuota429(0), search, false, autoErrorSearchQuota},
		{"文案含 grounding 的 429", autoGroundingText429(), search, false, autoErrorSearchQuota},
		{"quota_id 含 search", &RPCError{StatusCode: 429, Metadata: map[string]string{"quota_id": "SearchRequestsPerDay"}}, search, false, autoErrorSearchQuota},
		{"quota_limit 含 Grounding", &RPCError{StatusCode: 429, Metadata: map[string]string{"quota_limit": "GroundingPerMinute"}}, search, false, autoErrorSearchQuota},
		{"文案只含 research 的 429", &RPCError{StatusCode: 429, Message: "research quota"}, search, false, autoErrorUnclear},
		{"搜索额度 429 而这次只带代码执行", autoSearchQuota429(0), code, false, autoErrorUnclear},
		{"裸限流 429", autoBare429(), search, false, autoErrorUnclear},
		{"只靠文案判出的额度 429", autoTextQuota429(), search, false, autoErrorUnclear},
		{"模型额度 429", autoModelQuota429(), search, false, autoErrorUnrelated},
		{"quota_id 的模型额度 429", &RPCError{StatusCode: 429, Metadata: map[string]string{"quota_id": "GenerateRequestsPerDay"}}, search, false, autoErrorUnrelated},
		{"输入超过上限", inputLimit, search, false, autoErrorUnrelated},
		{"输入超过上限的 400", inputLimit400, search, false, autoErrorUnrelated},
		{"Build 停用（流式代理，400）", buildStreamDisabled, search, false, autoErrorUnrelated},
		{"Build 停用（单次代理，400）", buildUnaryDisabled, search, false, autoErrorUnrelated},
		{"Build 停用（包装后）", fmt.Errorf("外层: %w", buildStreamDisabled), search, false, autoErrorUnrelated},
		{"Playground 的同名文案 400", &RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: buildPauseStreamMessage},
			search, false, autoErrorRejected},
		{"500", autoInternal500(), search, false, autoErrorUnclear},
		{"502", &RPCError{StatusCode: http.StatusBadGateway}, search, false, autoErrorUnclear},
		{"504", &RPCError{StatusCode: http.StatusGatewayTimeout, Code: 4}, search, false, autoErrorUnclear},
		{"过载 503", autoOverload503(), search, false, autoErrorUnrelated},
		{"401", &RPCError{StatusCode: http.StatusUnauthorized, Code: 16}, search, false, autoErrorUnrelated},
		{"403", &RPCError{StatusCode: http.StatusForbidden, Code: 7}, search, false, autoErrorUnrelated},
		{"PrefillRetryError", &PrefillRetryError{Err: autoRejected400(), Denied: "x"}, search, false, autoErrorUnrelated},
		{"不是上游 HTTP 错误", errors.New("连接重置"), search, false, autoErrorUnrelated},
		{"nil", nil, search, false, autoErrorUnrelated},
	} {
		if got, _ := autoUpstreamError(test.err, test.sent, test.prefillTail); got != test.want {
			t.Errorf("%s：分类 = %d，期望 %d", test.name, got, test.want)
		}
	}
	if searchQuotaError(&RPCError{StatusCode: http.StatusBadRequest, Message: "grounding"}) || searchQuotaError(inputLimit) {
		t.Fatal("不是 429 或输入超过上限时不算搜索额度")
	}
}

// TestAutoToolUpstreamAfterBlock 见 docs/auto-tools.md 5.8 前提与第 8 节（安全边界）：提前开搜索的普通请求，上游先以明确拦截（SAFETY、BLOCKLIST、
// PROHIBITED_CONTENT、SPII）结束、之后流尾为 400 或能认出的搜索额度 429：明确拦截如实返回、不重来——不走 5.8 的退路（上游只发 1 次）、不停用自动工具，
// 客户端事件、中断记录与日志和 off 相同，不写 L7/L8/L10、不补 auto_off，同一 Client 的下一个请求照常提前开。流式与非流式各一
func TestAutoToolUpstreamAfterBlock(t *testing.T) {
	for _, trailer := range []string{`[3,"Request contains an invalid argument."]`, `[8,"Quota exceeded for Grounding with Google Search requests."]`} {
		for _, code := range []int{3, 7, 8, 9} {
			for _, stream := range []bool{false, true} {
				name := fmt.Sprintf("结束码 %d/流尾 %s/流式=%v", code, trailer, stream)
				request := autoToolRequest("auto-test", "网络搜索最新新闻")
				request.Stream = stream
				raw := regenStream(trailer, longFinishFrame(code, "", 10, 5, 15))
				setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.raw = map[int]string{0: raw} }}
				client, upstream, _ := autoUpstreamClient(t, setup, parityRound{}, autoAnswer("想", "答"))
				got := autoFallbackGenerate(t, client, upstream, request, setup)
				off := autoFallbackRun2(t, autoOff(request), setup, parityRound{}, autoAnswer("不应", "发出"))
				if got.err != nil || off.err != nil {
					t.Fatalf("%s：错误 %v / off %v", name, got.err, off.err)
				}
				// 与 off 比较：客户端事件、中断记录与说明（提前开的请求标志多 auto_search，L1 是提前开本来就写的）
				got.notes.mu.Lock()
				gotNotes := strings.ReplaceAll(fmt.Sprint(autoLines(got.notes.notes, true)), "请求标志=no_tools,auto_search", "请求标志=no_tools")
				got.notes.mu.Unlock()
				off.notes.mu.Lock()
				offNotes := fmt.Sprint(autoLines(off.notes.notes, true))
				off.notes.mu.Unlock()
				if autoEventDigest(got.events) != autoEventDigest(off.events) || got.record.String() != off.record.String() || gotNotes != offNotes {
					t.Fatalf("%s：与 off 不同：\n事件 %s\noff  %s\n说明 %s\noff  %s", name, autoEventDigest(got.events), autoEventDigest(off.events), gotNotes, offNotes)
				}
				infos, notes := autoAutoLines(got)
				if len(got.calls) != 1 || autoWire6(t, got.calls[0]) != autoSearchWire || len(notes) != 0 ||
					slices.ContainsFunc(infos, func(line string) bool { return strings.Contains(line, "去掉自动工具后上游接受") }) ||
					got.record.requestFlags() != "no_tools,auto_search" || got.budget.Used() != 0 {
					t.Fatalf("%s：明确拦截之后的流尾错误不应走退路：上游 %d 次，INFO %q，WARN %q，标志 %s，重新生成 %d 次", name, len(got.calls), infos, notes,
						got.record.requestFlags(), got.budget.Used())
				}
				if next := autoFallbackGenerate(t, client, upstream, request, setup); next.err != nil || len(next.calls) != 1 || autoWire6(t, next.calls[0]) != autoSearchWire {
					t.Fatalf("%s：不应记忆，下一个请求照常提前开：错误 %v，上游 %d 次", name, next.err, len(next.calls))
				}
			}
		}
	}
}

// TestAutoToolUpstreamAfterUnreadable 见 docs/auto-tools.md 附录 A28 与第 13 节合并后整体复查第 8 条：提前开搜索的普通请求，上游先只给出读不出的结束原因
// （前面没有思考，客户端还没收到任何内容）、之后流尾为 400 或能认出的搜索额度 429：读不出的结束原因可能是没认出的拦截原因，之后的流尾错误不走 5.8 的退路
// （上游只发 1 次）、不停用自动工具，客户端事件、中断记录与说明和 off 相同，不写 L7/L8/L10、不补 auto_off。流尾报错时 DecodeGenerateStream 不放出待定的
// 结束事件（Generate 的 finish 为 nil），所以另按解码器的 pendingFinish 排除。流式与非流式各一；抗截断关闭的 long-（legacy，不提前开）用兜底打开搜索的
// 那次发送同样核对一遍：没有官网续写能力的模型带了工具就不建模拟续写计划，走普通解码；能力码 91 的模型照样按官网续写编码，由 legacy 的第一轮解码
func TestAutoToolUpstreamAfterUnreadable(t *testing.T) {
	unreadable := `[[[null,{"x":1}]],null,[10,5,15]]`
	for _, trailer := range []string{`[3,"Request contains an invalid argument."]`, `[8,"Quota exceeded for Grounding with Google Search requests."]`} {
		for _, stream := range []bool{false, true} {
			name := fmt.Sprintf("流尾 %s/流式=%v", trailer, stream)
			request := autoToolRequest("auto-test", "网络搜索最新新闻")
			request.Stream = stream
			raw := regenStream(trailer, unreadable)
			setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.raw = map[int]string{0: raw} }}
			client, upstream, _ := autoUpstreamClient(t, setup, parityRound{}, autoAnswer("不应", "发出"))
			got := autoFallbackGenerate(t, client, upstream, request, setup)
			off := autoFallbackRun2(t, autoOff(request), setup, parityRound{}, autoAnswer("不应", "发出"))
			if got.err != nil || off.err != nil {
				t.Fatalf("%s：错误 %v / off %v", name, got.err, off.err)
			}
			got.notes.mu.Lock()
			gotNotes := strings.ReplaceAll(fmt.Sprint(autoLines(got.notes.notes, true)), "请求标志=no_tools,auto_search", "请求标志=no_tools")
			got.notes.mu.Unlock()
			off.notes.mu.Lock()
			offNotes := fmt.Sprint(autoLines(off.notes.notes, true))
			off.notes.mu.Unlock()
			if autoEventDigest(got.events) != autoEventDigest(off.events) || got.record.String() != off.record.String() || gotNotes != offNotes {
				t.Fatalf("%s：与 off 不同：\n事件 %s\noff  %s\n说明 %s\noff  %s", name, autoEventDigest(got.events), autoEventDigest(off.events), gotNotes, offNotes)
			}
			infos, notes := autoAutoLines(got)
			if len(got.calls) != 1 || len(off.calls) != 1 || autoWire6(t, got.calls[0]) != autoSearchWire || len(notes) != 0 ||
				slices.ContainsFunc(infos, func(line string) bool { return strings.Contains(line, "去掉自动工具后上游接受") }) ||
				got.record.requestFlags() != "no_tools,auto_search" || got.budget.Used() != 0 {
				t.Fatalf("%s：读不出的结束原因之后的流尾错误不应走退路：上游 %d 次（off %d），INFO %q，WARN %q，标志 %s，重新生成 %d 次", name, len(got.calls),
					len(off.calls), infos, notes, got.record.requestFlags(), got.budget.Used())
			}
			if !slices.ContainsFunc(got.events, func(event Event) bool { return event.Kind == EventError }) {
				t.Fatalf("%s：应照 off 以流尾错误结束：%s", name, autoEventDigest(got.events))
			}
			if next := autoFallbackGenerate(t, client, upstream, request, setup); next.err != nil || len(next.calls) != 1 || autoWire6(t, next.calls[0]) != autoSearchWire {
				t.Fatalf("%s：不应记忆、不应停用，下一个请求照常提前开：错误 %v，上游 %d 次", name, next.err, len(next.calls))
			}
		}
		// legacy long-：第 1 次无思考 10 + call:google_search → 兜底打开搜索；第 2 次只有读不出的结束原因、之后流尾报错 → 不走退路（不发第 3 次）。
		// 对照（同一模型、第 2 次没有读不出的结束原因）：照常走退路，第 3 次去掉搜索
		for _, official := range []bool{false, true} {
			setup, model := autoFallbackSetup{}, "auto-test"
			if official {
				setup = autoOfficialSetup()
				model = setup.model.ID
			}
			legacy := autoToolRequest(model, "最新新闻")
			legacy.LongOutput = true
			legacy.LongOutputDefaultTokens = 100000
			legacy.AntiTruncation = &AntiTruncationOptions{Disabled: true}
			for _, blocked := range []bool{true, false} {
				name := fmt.Sprintf("legacy 流尾 %s/官网续写=%v/读不出的结束原因=%v", trailer, official, blocked)
				raw := regenStream(trailer)
				if blocked {
					raw = regenStream(trailer, unreadable)
				}
				setup.prepare = func(upstream *autoFallbackUpstream) { upstream.raw = map[int]string{1: raw} }
				got := autoFallbackRun2(t, legacy, setup, autoRound(autoSearchFinish), parityRound{}, autoAnswer("重发", "得到的回答"))
				_, notes := autoAutoLines(got)
				rejected := slices.ContainsFunc(notes, func(line string) bool { return strings.Contains(line, "上游拒绝了带自动工具的请求") })
				failed := slices.ContainsFunc(got.events, func(event Event) bool { return event.Kind == EventError })
				if got.err != nil || len(got.calls) < 2 || autoWire6(t, got.calls[1]) != autoSearchWire {
					t.Fatalf("%s：第 2 次发送应由兜底打开搜索：错误 %v，上游 %d 次", name, got.err, len(got.calls))
				}
				if config := wireConfig(t, got.calls[1].body); (len(config) > 45 && config[45] == float64(1)) != official {
					t.Fatalf("%s：第 2 次发送的编码不对：%v", name, config)
				}
				if blocked && (len(got.calls) != 2 || got.record.requestFlags() != "no_tools,regen_search" || rejected || !failed) {
					t.Fatalf("%s：读不出的结束原因之后的流尾错误不应走退路：上游 %d 次，标志 %s，WARN %q，事件 %s", name, len(got.calls),
						got.record.requestFlags(), notes, autoEventDigest(got.events))
				}
				if !blocked && (len(got.calls) != 3 || !autoNoTools(t, got.calls[2]) || got.record.requestFlags() != "no_tools,regen_search,auto_off" ||
					!rejected || failed) {
					t.Fatalf("%s：没有读不出的结束原因时应走退路：上游 %d 次，标志 %s，WARN %q，事件 %s", name, len(got.calls),
						got.record.requestFlags(), notes, autoEventDigest(got.events))
				}
			}
		}
	}
	// 对照：同样的流尾错误、之前没有读不出的结束原因时照常走退路，去掉自动工具同账号重发一次
	raw := regenStream(`[3,"Request contains an invalid argument."]`)
	setup := autoFallbackSetup{prepare: func(upstream *autoFallbackUpstream) { upstream.raw = map[int]string{0: raw} }}
	got := autoFallbackRun2(t, autoToolRequest("auto-test", "网络搜索最新新闻"), setup, parityRound{}, autoAnswer("重发", "得到的回答"))
	if got.err != nil || len(got.calls) != 2 || !autoNoTools(t, got.calls[1]) || got.record.requestFlags() != "no_tools,auto_search,auto_off" {
		t.Fatalf("对照：没有读不出的结束原因时应走退路：错误 %v，上游 %d 次，标志 %s", got.err, len(got.calls), got.record.requestFlags())
	}
}

// TestAutoToolUpstreamAfterUnreadableSegment 见 docs/auto-tools.md 附录 A28：不带前缀、最大输出超过 32768 的请求按官网分段，提前开了搜索，第一段只有不返回的思考、
// 以续写 token 结束，第二段只有读不出的结束原因、之后流尾 500（客户端还没收到任何内容，错误交回 Generate、清掉续写标记）：与只发一段时相同，不走 5.8 的
// 退路、不停用自动工具，同账号原样重发。对照：第二段没有读不出的结束原因时照常走退路，去掉搜索重发
func TestAutoToolUpstreamAfterUnreadableSegment(t *testing.T) {
	const trailer = `[13,"Internal error encountered."]`
	unreadable := `[[[null,{"x":1}]],null,[10,5,15]]`
	answer := longStream(longTextFrame("重发得到的回答", false), longFinishFrame(1, "", 100, 100, 200))
	for _, test := range []struct {
		name     string
		segments int
		blocked  bool
	}{{"一段，读不出", 1, true}, {"两段，读不出", 2, true}, {"一段，对照", 1, false}, {"两段，对照", 2, false}} {
		failed := regenStream(trailer)
		if test.blocked {
			failed = regenStream(trailer, unreadable)
		}
		setup := autoOfficialSetup()
		setup.prepare = func(upstream *autoFallbackUpstream) {
			upstream.raw = map[int]string{0: failed, 1: answer}
			if test.segments == 2 {
				upstream.raw = map[int]string{0: longStream(longTextFrame("想一想", true), longFinishFrame(22, "tok-1", 100, 32000, 32100)), 1: failed, 2: answer}
			}
		}
		request := autoToolRequest(setup.model.ID, "网络搜索最新新闻")
		limit := int64(60000)
		request.Config.MaxOutputTokens = &limit
		request.Config.HideThinking = true
		state := NewAutoToolState()
		got := autoFallbackRun2(t, request, autoWithState(setup, state))
		if got.err != nil || len(got.calls) != test.segments+1 || !strings.Contains(summarizeLong(got.events).text, "重发得到的回答") {
			t.Fatalf("%s：错误 %v，上游 %d 次，事件 %s", test.name, got.err, len(got.calls), autoEventDigest(got.events))
		}
		_, notes := autoAutoLines(got)
		resent, flags := got.calls[test.segments], got.record.requestFlags()
		if test.blocked && (autoWire6(t, resent) != autoSearchWire || flags != "no_tools,auto_search" || state.isDisabled() || len(notes) != 0) {
			t.Fatalf("%s：读不出的结束原因之后不应走退路：标志 %s，停用 %v，WARN %q", test.name, flags, state.isDisabled(), notes)
		}
		if !test.blocked && (!autoNoTools(t, resent) || flags != "no_tools,auto_search,auto_off" || !state.isDisabled()) {
			t.Fatalf("%s：没有读不出的结束原因时应走退路：标志 %s，停用 %v，WARN %q", test.name, flags, state.isDisabled(), notes)
		}
	}
}

// TestAutoToolUpstreamAfterSecondRound 见 docs/auto-tools.md 5.8 前提、5.5（续写发了第二轮之后不再动工具）：提前开搜索、允许换号的不包裹 full- 走官网续写，
// 第一轮只有思考就写到上限（结束原因 continuation，思考不算交出，客户端还没收到可见内容），续写已发第二轮；第二轮流尾报 429、400、500：不走退路、不停用
// 自动工具（不写 L7/L10、不补 auto_off，AutoToolState 没有停用），上游发送次数、客户端事件与续写进度和 off 下同样输入相同（429 交出续写状态由生成服务
// 换号，400 体面结束，500 按续写规则救援）
func TestAutoToolUpstreamAfterSecondRound(t *testing.T) {
	for name, trailer := range map[string]string{
		"429": resumeQuotaTrailer, "400": `[3,"Request contains an invalid argument."]`, "500": `[13,"Internal error encountered."]`,
	} {
		setup := autoOfficialSetup()
		setup.prepare = func(upstream *autoFallbackUpstream) {
			upstream.raw = map[int]string{
				0: longStream(longTextFrame("想一想", true), longFinishFrame(22, "tok-1", 100, 32000, 32100)),
				1: regenStream(trailer),
				2: longStream(longTextFrame("第二段", false), longFinishFrame(1, "", 100, 100, 200)),
			}
		}
		request := autoToolRequest(setup.model.ID, "网络搜索最新新闻")
		request.FullOutput, request.ResumeSwitch, request.LongOutputDefaultTokens = true, true, 65536
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, WrapDisabled: true}
		state := NewAutoToolState()
		gotSetup, gotProgress := autoCaptureProgress(autoWithState(setup, state))
		got := autoFallbackRun2(t, request, gotSetup)
		offSetup, offProgress := autoCaptureProgress(setup)
		off := autoFallbackRun2(t, autoOff(request), offSetup)
		if got.err != nil || len(got.calls) < 2 || len(got.calls) != len(off.calls) || autoWire6(t, got.calls[0]) != autoSearchWire ||
			autoEventDigest(got.events) != autoEventDigest(off.events) || fmt.Sprint(gotProgress()) != fmt.Sprint(offProgress()) {
			t.Fatalf("第二轮流尾 %s：错误 %v，上游 %d/%d 次，事件 %s / off %s", name, got.err, len(got.calls), len(off.calls), autoEventDigest(got.events),
				autoEventDigest(off.events))
		}
		_, notes := autoAutoLines(got)
		if len(notes) != 0 || got.record.requestFlags() != "no_tools,auto_search" || state.isDisabled() {
			t.Fatalf("第二轮流尾 %s：续写已发第二轮时不应走退路或停用：WARN %q，标志 %s，停用 %v", name, notes, got.record.requestFlags(), state.isDisabled())
		}
	}
}

// TestAutoToolUpstreamBuildDisabled 官网停用 Build 生成（PROXY_GENERATION_DISABLED，HTTP 400、协议错误码 3；发送阶段与流尾各一，流式与非流式）与自动工具无关：
// 照原规则交出错误（生成服务随后改走 Playground，按 Build 停用的规则处理），上游只发 1 次、不停用自动工具（同一请求之后的尝试照常提前开）、不写 L7、
// 不补 auto_off，客户端看到的与 off 相同
func TestAutoToolUpstreamBuildDisabled(t *testing.T) {
	disabled := func() *RPCError {
		return &RPCError{Method: buildProxyStreamedMethod, StatusCode: http.StatusBadRequest, Code: 3, Message: buildPauseStreamMessage}
	}
	for _, stage := range []string{"发送阶段", "流尾"} {
		for _, stream := range []bool{false, true} {
			name := fmt.Sprintf("%s/流式=%v", stage, stream)
			prepare := func(upstream *autoFallbackUpstream) {
				if stage == "发送阶段" {
					upstream.errs = map[int]error{0: disabled()}
					return
				}
				upstream.bodies = map[int]io.ReadCloser{0: io.NopCloser(strings.NewReader(`[[],[3,"` + buildPauseStreamMessage + `"]]`))}
			}
			request := autoToolRequest("auto-test", "网络搜索最新新闻")
			request.Stream = stream
			state := NewAutoToolState()
			setup := autoWithState(autoFallbackSetup{channel: "build", prepare: prepare}, state)
			client, upstream, _ := autoUpstreamClient(t, setup, parityRound{}, autoAnswer("想", "答"))
			got := autoFallbackGenerate(t, client, upstream, request, setup)
			off := autoFallbackRun2(t, autoOff(request), autoFallbackSetup{channel: "build", prepare: prepare}, parityRound{}, autoAnswer("不应", "发出"))
			if (got.err == nil) != (off.err == nil) || got.err != nil && got.err.Error() != off.err.Error() ||
				autoEventDigest(got.events) != autoEventDigest(off.events) || len(got.calls) != 1 || len(off.calls) != 1 {
				t.Fatalf("%s：错误 %v / off %v，上游 %d/%d 次，事件 %s / off %s", name, got.err, off.err, len(got.calls), len(off.calls),
					autoEventDigest(got.events), autoEventDigest(off.events))
			}
			if stage == "发送阶段" && !BuildGenerationDisabledFailure(got.err) || stage == "流尾" && len(summarizeLong(got.events).errs) != 1 {
				t.Fatalf("%s：应照原样交出 Build 停用的错误：%v，事件 %s", name, got.err, autoEventDigest(got.events))
			}
			_, notes := autoAutoLines(got)
			if len(notes) != 0 || strings.Contains(got.record.requestFlags(), "auto_off") || state.isDisabled() {
				t.Fatalf("%s：Build 停用不应走退路或停用：WARN %q，标志 %s，停用 %v", name, notes, got.record.requestFlags(), state.isDisabled())
			}
			// 同一请求之后的尝试（生成服务改走 Playground 或换号）照常提前开
			next := autoFallbackGenerate(t, client, upstream, request, autoWithState(autoFallbackSetup{}, state))
			if next.err != nil || len(next.calls) != 1 || autoWire6(t, next.calls[0]) != autoSearchWire {
				t.Fatalf("%s：之后的尝试应照常提前开：错误 %v，上游 %d 次", name, next.err, len(next.calls))
			}
		}
	}
}

// TestAutoToolRejectionLocalTime L8 与记忆期内 L2 的时刻按服务器本地时区写（搜索额度截到次日额度重置时，到期时刻带太平洋时区）；已有更晚的记忆时
// rememberAfter 返回实际生效的那个更晚的时刻，L8 与真实记忆一致
func TestAutoToolRejectionLocalTime(t *testing.T) {
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.Local)
	_, offset := now.Zone()
	// 与本地时区相差 3 小时的时区：直接格式化与转本地后格式化一定不同
	until := time.Date(2026, 12, 15, 0, 0, 0, 0, time.FixedZone("other", offset+3*3600))
	want := until.Local().Format("15:04:05")
	if want == until.Format("15:04:05") {
		t.Fatal("测试时区构造错误")
	}
	if line := autoRememberInfo("auto-test", ChannelPlayground, until); !strings.HasSuffix(line, "（至 "+want+"）") {
		t.Fatalf("L8 应按本地时区写：%q", line)
	}
	if reason := autoReasonRejected(ChannelPlayground, until); reason != "本模型在 Playground 上暂不自动打开（上游拒绝过，至 "+want+"）" {
		t.Fatalf("L2 原因应按本地时区写：%q", reason)
	}
	// 次日额度重置（太平洋时间零点）
	memory := &autoToolRejectionMemory{now: func() time.Time { return now }}
	reset := memory.rememberAfter("auto-test", ChannelPlayground, true, 48*time.Hour)
	if !reset.Equal(nextQuotaDay(now)) || !strings.HasSuffix(autoRememberInfo("auto-test", ChannelPlayground, reset), "（至 "+nextQuotaDay(now).Local().Format("15:04:05")+"）") {
		t.Fatalf("截到次日额度重置：%v", reset)
	}
	// 已有更晚的记忆：返回实际生效的时刻
	later := now.Add(2 * time.Hour)
	other := &autoToolRejectionMemory{now: func() time.Time { return now }}
	other.remember("auto-test", ChannelPlayground, later)
	if got := other.rememberAfter("auto-test", ChannelPlayground, false, 0); !got.Equal(later) || !other.rejectedUntil("auto-test", ChannelPlayground).Equal(later) {
		t.Fatalf("已有更晚的记忆时应返回它：%v", got)
	}
}
