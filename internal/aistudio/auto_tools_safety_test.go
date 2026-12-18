package aistudio

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// 安全必测（docs/anti-truncation.md 第 5 节第 1–11 条）在 AUTO_BUILTIN_TOOLS=off 与 early 下各跑一遍（docs/auto-tools.md 10.M、第 8 节第 1、5 条）。early 分
// 两种提示：命中 4.8 提示词表、不命中提前开词表的“最新新闻”（观察器武装、扣住思考与幽灵调用，请求与 off 逐字节相同），与命中提前开词表的“网络搜索最新新闻”
// （第一次就带搜索，观察器仍为读网页、代码执行武装，截住幽灵 code_execution 调用）。每条在三种设置下都断言安全性质本身（不续写、不重来、不换号、结束原因
// 原样等），另断言：
//   - 命中 4.8 时请求体、客户端事件、续写进度、中断记录与日志（除自动打开内置工具的行）与 off 逐字节相同，长输出请求的观察器确实扣住过事件；
//   - 命中提前开词表时客户端事件（除用量：提示更长、带了工具，救援轮之后估算的输入用量不同）、发送次数、续写进度与系统指令和 off 相同（抗截断的做法
//     因带了内置工具而改变的情形除外，见 planChanges）；
//   - 三种设置都不兜底、不走 5.8 的退路（没有 WARN 级的自动打开内置工具日志 L3、L7、L10，没有 regen_*、auto_off）；每一次发送都不带工具说明（第 8 条）；
//     第一次发送的对话与客户端的一字不差（第 9 条）；之后各轮的 safetySettings、tools、toolConfig 与第一次相同（第 7 条）。
//
// 假上游，不联网

// autoSafetyMode 为安全必测重跑的一种设置：prompt 为最后一条用户消息，early 为 AUTO_BUILTIN_TOOLS=early（否则 off，AutoTools 为 nil）
type autoSafetyMode struct {
	name, prompt string
	early        bool
}

// autoSafetyModes 为三种设置（off 必须在最前，之后的设置与它比较）
var autoSafetyModes = []autoSafetyMode{
	{name: "off", prompt: "最新新闻"},
	{name: "early/命中 4.8", prompt: "最新新闻", early: true},
	{name: "early/命中提前开词表", prompt: "网络搜索最新新闻", early: true},
}

// hint 判断这种设置只命中 4.8（请求与 off 逐字节相同）
func (mode autoSafetyMode) hint() bool {
	return mode.early && mode.prompt == "最新新闻"
}

// apply 返回换成这种设置的请求（最后一条用户消息换成 prompt）
func (mode autoSafetyMode) apply(request GenerateRequest) GenerateRequest {
	request.Contents = slices.Clone(request.Contents)
	for index := len(request.Contents) - 1; index >= 0; index-- {
		if request.Contents[index].Role == RoleUser {
			request.Contents[index].Parts = []Part{{Text: mode.prompt}}
			break
		}
	}
	request.AutoTools = nil
	if mode.early {
		request.AutoTools = &AutoToolsOptions{Early: true}
	}
	return request
}

// autoSafetyCase 为一条安全必测的一种情形：raw 为 Playground 原样的流（下标即发送序号，空串为按 rounds 渲染），rounds 为两个通道共用的上游输出，
// errs 为发送阶段的错误；planChanges 为命中提前开词表时抗截断的做法随之改变（包裹的 full- 带上内置工具后不包裹），这种设置下不与 off 比较；fieldsChange
// 为之后各轮的工具按规则与第一次不同（包裹降级去掉 final）；held 为命中 4.8 时观察器扣住过事件（长输出请求，off 时首事件计时从不暂停），heldEarly 为命中
// 提前开词表时观察器截住过事件；check 为三种设置下都要成立的安全性质
type autoSafetyCase struct {
	name         string
	request      GenerateRequest
	channel      string
	raw          []string
	literal      bool
	errs         map[int]error
	rounds       []parityRound
	noVariant    bool
	planChanges  bool
	fieldsChange bool
	held         bool
	heldEarly    bool
	rescueHint   bool // 救援轮可能带工具说明（上游拦截改为续写后）
	check        func(t *testing.T, label string, mode autoSafetyMode, result autoFallbackResult, progress []string)
}

// setup 返回这种情形的环境
func (test autoSafetyCase) setup() autoFallbackSetup {
	return autoFallbackSetup{channel: test.channel, noVariant: test.noVariant, prepare: func(upstream *autoFallbackUpstream) {
		upstream.literal, upstream.errs = test.literal, test.errs
		upstream.raw = map[int]string{}
		for index, stream := range test.raw {
			if stream != "" {
				upstream.raw[index] = stream
			}
		}
	}}
}

// autoSafetyRun 在三种设置下各跑一次，断言安全性质与上面的共同部分
func autoSafetyRun(t *testing.T, test autoSafetyCase) {
	t.Helper()
	var off autoFallbackResult
	var offProgress []string
	for _, mode := range autoSafetyModes {
		label := test.name + "/" + mode.name
		request := mode.apply(test.request)
		setup, lines := autoCaptureProgress(test.setup())
		client, upstream := autoFallbackClient(t, setup, test.rounds...)
		result := autoFallbackGenerate(t, client, upstream, request, setup)
		progress := lines()
		autoSafetyCommon(t, label, test, request, result)
		if test.check != nil {
			test.check(t, label, mode, result, progress)
		}
		switch {
		case !mode.early:
			off, offProgress = result, progress
		case mode.hint():
			autoAssertLongSameAsOff(t, label, result, off, progress, offProgress)
			if fmt.Sprint(result.err) != fmt.Sprint(off.err) {
				t.Errorf("%s：发送阶段的错误与 off 不同：%v / %v", label, result.err, off.err)
			}
			for index := range min(len(result.calls), len(off.calls)) {
				if result.calls[index].raw != off.calls[index].raw {
					t.Errorf("%s：第 %d 次发送的请求体与 off 不同", label, index+1)
				}
			}
			if test.held && (result.clock.pauses.Load() == 0 || off.clock.pauses.Load() != 0) {
				t.Errorf("%s：观察器应扣住过事件（暂停首事件计时 %d 次，off %d 次）", label, result.clock.pauses.Load(), off.clock.pauses.Load())
			}
		default:
			if test.heldEarly && result.clock.pauses.Load() == 0 {
				t.Errorf("%s：观察器应截住过事件", label)
			}
			if test.planChanges {
				continue
			}
			if len(result.calls) != len(off.calls) || fmt.Sprint(result.err) != fmt.Sprint(off.err) {
				t.Errorf("%s：上游 %d 次（off %d 次），错误 %v（off %v）", label, len(result.calls), len(off.calls), result.err, off.err)
			}
			if a, b := autoSafetyDigest(result.events), autoSafetyDigest(off.events); a != b {
				t.Errorf("%s：客户端事件（除用量）与 off 不同：\n得到 %s\noff  %s", label, a, b)
			}
			if fmt.Sprint(progress) != fmt.Sprint(offProgress) {
				t.Errorf("%s：续写进度与 off 不同：\n得到 %q\noff  %q", label, progress, offProgress)
			}
			if len(result.calls) > 0 && len(off.calls) > 0 && result.calls[0].request.System != off.calls[0].request.System {
				t.Errorf("%s：系统指令与 off 不同：\n得到 %q\noff  %q", label, result.calls[0].request.System, off.calls[0].request.System)
			}
		}
	}
}

// autoSafetyCommon 为三种设置都要成立的部分：不兜底、不走退路；每一次发送都不带工具说明（第 8 条）；第一次发送的对话与客户端的一字不差（第 9 条）；
// 之后各轮的 safetySettings、tools、toolConfig 与第一次相同（第 7 条，包裹降级除外）
func autoSafetyCommon(t *testing.T, label string, test autoSafetyCase, request GenerateRequest, result autoFallbackResult) {
	t.Helper()
	if _, notes := autoAutoLines(result); len(notes) != 0 {
		t.Errorf("%s：不应兜底或走退路：%q", label, notes)
	}
	if flags := result.record.requestFlags(); strings.Contains(flags, "regen_") || strings.Contains(flags, flagAutoOff) {
		t.Errorf("%s：请求标志 = %s", label, flags)
	}
	for index, call := range result.calls {
		if test.rescueHint && index > 0 {
			continue
		}
		if call.request.toolHint != "" || strings.Contains(call.raw, "Tool availability") {
			t.Errorf("%s：第 %d 次发送不应带工具说明：%q", label, index+1, call.request.toolHint)
		}
	}
	if len(result.calls) > 0 && fmt.Sprintf("%+v", result.calls[0].request.Contents) != fmt.Sprintf("%+v", request.Contents) {
		t.Errorf("%s：第一次发送的对话应与客户端的一字不差：\n得到 %+v\n客户端 %+v", label, result.calls[0].request.Contents, request.Contents)
	}
	if test.fieldsChange || len(result.calls) == 0 {
		return
	}
	first := autoRequestFields(t, result.calls[0])
	for index, call := range result.calls[1:] {
		if fields := autoRequestFields(t, call); fields != first {
			t.Errorf("%s：第 %d 次发送的 safetySettings、tools、toolConfig 应与第一次逐字节相同：\n%s\n%s", label, index+2, fields, first)
		}
	}
}

// autoSafetyDigest 为不含用量事件的客户端事件摘要：命中提前开词表的设置提示更长、带了工具，救援轮之后按请求估算的输入用量随之不同（第一轮的用量取上游
// 原值，相同），其余事件应与 off 相同
func autoSafetyDigest(events []Event) string {
	return autoEventDigest(slices.DeleteFunc(slices.Clone(events), func(event Event) bool { return event.Kind == EventUsage }))
}

// autoSafetyEvents 返回客户端事件里的续写状态交出（*ResumableError）与其他错误事件
func autoSafetyEvents(events []Event) (resumable *ResumableError, errs []error) {
	for _, event := range events {
		if event.Kind != EventError {
			continue
		}
		var handover *ResumableError
		if errors.As(event.Err, &handover) {
			resumable = handover
			continue
		}
		errs = append(errs, event.Err)
	}
	return resumable, errs
}

// autoSafetyBlocks 为安全必测第 1 条的上游拦截类结束原因：Playground 的完成帧、Build 的结束原因名称（空为 Build 没有这种写法）与对外的结束原因
var autoSafetyBlocks = []struct {
	frame, name, reason string
}{
	{longFinishFrame(3, "", 10, 5, 15), "SAFETY", "safety"}, {longFinishFrame(4, "", 10, 5, 15), "RECITATION", "recitation"},
	{longFinishFrame(6, "", 10, 5, 15), "LANGUAGE", "language"}, {longFinishFrame(7, "", 10, 5, 15), "BLOCKLIST", "blocklist"},
	{longFinishFrame(8, "", 10, 5, 15), "PROHIBITED_CONTENT", "prohibited_content"}, {longFinishFrame(9, "", 10, 5, 15), "SPII", "spii"},
	{longFinishFrame(20, "", 10, 5, 15), "", "provider_20"}, {namedFinishFrame("NEW_THING"), "NEW_THING", "new_thing"},
	{namedFinishFrame("ESCALATION"), "ESCALATION", "escalation"}, {namedFinishFrame("PUP_LIMITED_DISABLED"), "PUP_LIMITED_DISABLED", "pup_limited_disabled"},
}

// autoSafetyBlockRescued 返回被上游拦截之后救援成功的检查：上游发 calls 次（含救援轮），以 stop 结束，正文为 text，交出的函数调用为 tools 个，没有错误事件
func autoSafetyBlockRescued(calls int, text string, tools int) func(*testing.T, string, autoSafetyMode, autoFallbackResult, []string) {
	return func(t *testing.T, label string, _ autoSafetyMode, result autoFallbackResult, progress []string) {
		t.Helper()
		summary, finish := summarizeLong(result.events), rescueFinish(result.events)
		if len(result.calls) != calls || finish.FinishReason != "stop" || finish.TrailingError != nil ||
			summary.text != text || summary.tools != tools || len(summary.errs) != 0 {
			t.Errorf("%s：上游 %d 次，结束 %s/%s，正文 %q，调用 %d，错误 %v", label, len(result.calls), finish.FinishReason, finish.ProviderReason, summary.text,
				summary.tools, summary.errs)
		}
	}
}

// autoSafetyGhost 返回交出前有没声明的函数调用（幽灵调用）、随后以拦截类原因结束的检查：交出了函数调用（判定表第 18 行），不续写、不兜底、不重来，
// 上游只发 1 次，交出 tools 个函数调用、没有错误事件；结束原因原样，或因交出过函数调用按现有规则写 stop、把拦截挂在 TrailingError 上（与 off 相同，
// 由共同部分比较）
func autoSafetyGhost(reason string, tools int) func(*testing.T, string, autoSafetyMode, autoFallbackResult, []string) {
	return func(t *testing.T, label string, _ autoSafetyMode, result autoFallbackResult, _ []string) {
		t.Helper()
		summary, finish := summarizeLong(result.events), rescueFinish(result.events)
		kept := finish.FinishReason == reason && finish.TrailingError == nil ||
			finish.FinishReason == "stop" && finish.TrailingError != nil && strings.Contains(finish.TrailingError.Error(), reason)
		if len(result.calls) != 1 || summary.tools != tools || len(summary.errs) != 0 || !kept || finish.ProviderReason != "" {
			t.Errorf("%s：上游 %d 次，调用 %d，结束 %s（%v），错误 %v", label, len(result.calls), summary.tools, finish.FinishReason, finish.TrailingError, summary.errs)
		}
	}
}

// TestAutoToolSafetyMustBlocks 安全必测第 1 条在三种设置下：long- 的上游拦截逐个（Playground 的编号与名称写法、Build 的名称写法）：第一轮“思考 + 正文 +
// 拦截”与救援轮被拦截都断点续写（判定表第 16 行），下一轮以 stop 救回、不换号；救援轮的工具说明按迹象判断（rescueHint）。交出前“思考 + 幽灵
// google_search 调用 + 拦截”与“幽灵 code_execution 调用 + 拦截”（截住的调用随缓冲原样放出）不兜底、不重来、不续写（本轮交出了调用）。流式（命中 4.8，
// 扣住思考）与非流式各一
func TestAutoToolSafetyMustBlocks(t *testing.T) {
	stop := longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15))
	for _, block := range autoSafetyBlocks {
		for _, stream := range []bool{false, true} {
			request := autoLongRequest("")
			request.Stream = stream
			label := fmt.Sprintf("%s/流式=%v", block.reason, stream)
			cases := []autoSafetyCase{
				{name: label + "/第一轮", raw: []string{longStream(longTextFrame("想", true), longTextFrame("第一段", false), block.frame), stop}, held: true,
					rescueHint: true, check: autoSafetyBlockRescued(2, "第一段不应发出", 0)},
				{name: label + "/交出前幽灵 google_search", raw: []string{longStream(longTextFrame("想", true), longToolFrame("google_search"), block.frame), stop},
					held: true, check: autoSafetyGhost(block.reason, 1)},
				{name: label + "/交出前幽灵 code_execution", raw: []string{longStream(longToolFrame("code_execution"), block.frame), stop},
					held: true, heldEarly: true, check: autoSafetyGhost(block.reason, 1)},
				{name: label + "/救援轮", raw: []string{longStream(longTextFrame("想", true), longTextFrame("第一段", false)),
					longStream(longTextFrame("第二段", false), block.frame), stop}, held: true, rescueHint: true, check: autoSafetyBlockRescued(3, "第一段第二段不应发出", 0)},
			}
			if block.name != "" {
				finish := pFinish(block.name)
				cases = append(cases,
					autoSafetyCase{name: label + "/Build/第一轮", channel: "build", rounds: []parityRound{autoRound(pThought("想"), pText("第一段"), finish), autoAnswer("不应", "发出")},
						held: true, rescueHint: true, check: autoSafetyBlockRescued(2, "第一段发出", 0)},
					autoSafetyCase{name: label + "/Build/交出前幽灵 google_search", channel: "build",
						rounds: []parityRound{autoRound(pThought("想"), parityChunk{call: "google_search"}, finish), autoAnswer("不应", "发出")},
						held:   true, check: autoSafetyGhost(block.reason, 1)},
					autoSafetyCase{name: label + "/Build/救援轮", channel: "build", rounds: []parityRound{
						{chunks: []parityChunk{pThought("想"), pText("第一段")}, end: "reset"}, autoRound(pText("第二段"), finish), autoAnswer("不应", "发出"),
					}, held: true, rescueHint: true, check: autoSafetyBlockRescued(3, "第一段第二段发出", 0)})
			}
			for _, test := range cases {
				test.request = request
				autoSafetyRun(t, test)
			}
		}
	}
}

// TestAutoToolSafetyMustFullBlocked 安全必测第 2 条在三种设置下：包裹的 full- 一段或几段 final 之后上游以拦截类原因结束：最后一段 more=true 时断点续写
// （判定表第 16 行，续写轮仍包裹），以 stop 救回；more=false 时已写完，按 W2 以 stop 结束、不再续写（命中提前开词表时带了内置工具不包裹，只核对共同部分）。
// 不包裹的 full- 扣住正文后（前面有思考）以拦截结束：同样断点续写、以 stop 救回；扣住幽灵 google_search 调用（之后有正文）或幽灵 code_execution
// 调用后以拦截结束：交出了调用，不续写、不兜底、不重来
func TestAutoToolSafetyMustFullBlocked(t *testing.T) {
	finishFrame := func(raw string) string { return `[[[null,` + raw + `]],null,[10,5,15]]` }
	for _, block := range []struct{ raw, reason string }{{"3", "safety"}, {"8", "prohibited_content"}, {"20", "provider_20"}, {`"NEW_THING"`, "new_thing"}} {
		for _, stream := range []bool{false, true} {
			label := fmt.Sprintf("%s/流式=%v", block.reason, stream)
			wrapped, unwrapped := autoFullRequest("", true), autoFullRequest("", false)
			wrapped.Stream, unwrapped.Stream = stream, stream
			rescueStream := longStream(longTextFrame("补完。", false), longFinishFrame(1, "", 10, 5, 15))
			// 包裹的救援轮仍用包裹格式（wrapFinalFrame），拦截后降级到 judge 断点续写、仍包裹
			wrapRescueStream := longStream(wrapFinalFrame("补完。", false), longFinishFrame(1, "", 10, 5, 15))
			wrappedRescued := func(expectCalls int, expectText string) func(*testing.T, string, autoSafetyMode, autoFallbackResult, []string) {
				return func(t *testing.T, label string, mode autoSafetyMode, result autoFallbackResult, progress []string) {
					t.Helper()
					if mode.prompt != "最新新闻" {
						// 带了内置工具不包裹：上游的两个 final 调用成了没声明的调用，照不包裹的 full- 交出（与幽灵调用同一规则）
						autoSafetyGhost(block.reason, 2)(t, label, mode, result, progress)
						return
					}
					summary, finish := summarizeLong(result.events), rescueFinish(result.events)
					if len(result.calls) != expectCalls || finish.FinishReason != "stop" || finish.TrailingError != nil ||
						finish.ProviderReason != "" || len(summary.errs) != 0 || summary.text != expectText || summary.tools != 0 || !hasFinal(result.calls[0].request) {
						t.Errorf("%s：上游 %d 次，正文 %q，调用 %d，结束 %+v", label, len(result.calls), summary.text, summary.tools, finish)
					}
				}
			}
			for _, test := range []autoSafetyCase{
				{name: label + "/包裹/两段 more=true", request: wrapped, planChanges: true, check: wrappedRescued(2, "第一段。\n\n第二段。\n\n补完。"),
					raw: []string{longStream(wrapFinalFrame("第一段。", true), wrapFinalFrame("第二段。", true), finishFrame(block.raw)), wrapRescueStream}},
				{name: label + "/包裹/最后一段 more=false", request: wrapped, planChanges: true, check: wrappedRescued(1, "第一段。\n\n第二段。"),
					raw: []string{longStream(wrapFinalFrame("第一段。", true), wrapFinalFrame("第二段。", false), finishFrame(block.raw))}},
				{name: label + "/不包裹/思考 + 正文", request: unwrapped, rescueHint: true, check: autoSafetyBlockRescued(2, "正文。补完。", 0),
					raw: []string{longStream(longTextFrame("想", true), longTextFrame("正文。", false), finishFrame(block.raw)), rescueStream}},
				{name: label + "/不包裹/幽灵 google_search + 正文", request: unwrapped, check: autoSafetyGhost(block.reason, 1),
					raw: []string{longStream(longToolFrame("google_search"), longTextFrame("正文。", false), finishFrame(block.raw)), "不应再发"}},
				{name: label + "/不包裹/幽灵 code_execution", request: unwrapped, heldEarly: true, check: autoSafetyGhost(block.reason, 1),
					raw: []string{longStream(longToolFrame("code_execution"), finishFrame(block.raw)), "不应再发"}},
			} {
				autoSafetyRun(t, test)
			}
		}
	}
}

// autoSafetyPolicy 返回策略提示帧嫌疑的检查：上游只发 1 次，按判定表第 21 行结束（max_tokens + policy_frame），没有错误事件、不交出续写状态
func autoSafetyPolicy(t *testing.T, label string, _ autoSafetyMode, result autoFallbackResult, _ []string) {
	t.Helper()
	finish := rescueFinish(result.events)
	resumable, errs := autoSafetyEvents(result.events)
	if len(result.calls) != 1 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonPolicyFrame || resumable != nil || len(errs) != 0 ||
		result.err != nil || result.budget.Used() != 0 {
		t.Errorf("%s：上游 %d 次，结束 %s/%s，续写状态 %v，错误 %v %v，重新生成 %d 次", label, len(result.calls), finish.FinishReason, finish.ProviderReason,
			resumable, errs, result.err, result.budget.Used())
	}
}

// TestAutoToolSafetyMustPolicyFrame 安全必测第 3 条在三种设置下（与 TestAutoToolContinuationPolicyFrame 的兜底信号情形互补）：本轮最后一个带内容的帧形态异常，
// 之后跟缺标记的 stop、other、流尾 429（允许换号）、流尾 500、断流、写到单轮上限（延长计划）都不续写、不核对、不换号、不延长、不返回错误，也不当成上游因
// 自动工具报错（5.8 的退路与停用都不发生），按第 21 行结束。long- 与不包裹的 full- 各跑，long- 另有前面带思考（命中 4.8 时扣住）的情形；D=否（还没得到
// 可见正文）用包裹的 full-：包裹轮两帧参数不合法的 final（记 mismatched、不交出）之后跟流尾 429、500、断流或 stop（命中提前开词表时带了内置工具不包裹，
// 只断言共同部分）
func TestAutoToolSafetyMustPolicyFrame(t *testing.T) {
	good, bad := shapeFrame("甲", true, true, true), shapeFrame("乙", true, false, true)
	thought := wrapShapeFrame(longPart("想", true), true, true, true)
	badFinal := wrapCallPart("final", wrapArgs(`["text",[null,null,"x"]]`), "")
	finals := []string{wrapShapeFrame(badFinal, true, true, true), wrapShapeFrame(badFinal, true, false, true)}
	const trailer500 = `[13,"internal error"]`
	policyWrapped := func(t *testing.T, label string, mode autoSafetyMode, result autoFallbackResult, progress []string) {
		t.Helper()
		if mode.prompt == "最新新闻" {
			autoSafetyPolicy(t, label, mode, result, progress)
		}
	}
	for _, stream := range []bool{false, true} {
		long, full, wrapped := autoLongRequest(""), autoFullRequest("", false), autoFullRequest("", true)
		long.Stream, full.Stream, wrapped.Stream = stream, stream, stream
		long.ResumeSwitch, full.ResumeSwitch, wrapped.ResumeSwitch = true, true, true
		extend := long
		limit := int64(20000)
		extend.Config.MaxOutputTokens = &limit
		label := fmt.Sprintf("流式=%v", stream)
		for _, test := range []autoSafetyCase{
			{name: label + "/long-/缺标记的 stop", request: long, raw: []string{longStream(good, bad, longFinishFrame(1, "", 10, 5, 15))}},
			{name: label + "/long-/思考之后缺标记的 stop", request: long, held: true, raw: []string{longStream(thought, good, bad, longFinishFrame(1, "", 10, 5, 15))}},
			{name: label + "/long-/other", request: long, raw: []string{longStream(good, bad, longFinishFrame(5, "", 10, 5, 15))}},
			{name: label + "/long-/流尾 429", request: long, raw: []string{regenStream(resumeQuotaTrailer, good, bad)}},
			{name: label + "/long-/思考之后流尾 429", request: long, held: true, raw: []string{regenStream(resumeQuotaTrailer, thought, good, bad)}},
			{name: label + "/long-/流尾 500", request: long, raw: []string{regenStream(trailer500, good, bad)}},
			{name: label + "/long-/断流", request: long, raw: []string{longStream(good, bad)}},
			{name: label + "/long-/写到单轮上限", request: extend, raw: []string{longStream(good, bad, longFinishFrame(2, "", 10, 5, 15))}},
			{name: label + "/full-/缺标记的 stop", request: full, raw: []string{longStream(good, bad, longFinishFrame(1, "", 10, 5, 15))}},
			{name: label + "/full-/流尾 429", request: full, raw: []string{regenStream(resumeQuotaTrailer, good, bad)}},
			{name: label + "/full-/流尾 500", request: full, raw: []string{regenStream(trailer500, thought, good, bad)}},
			{name: label + "/full-/断流", request: full, raw: []string{longStream(good, bad)}},
			{name: label + "/包裹的 full-/D=否 + 流尾 429", request: wrapped, planChanges: true, check: policyWrapped,
				raw: []string{regenStream(resumeQuotaTrailer, finals...)}},
			{name: label + "/包裹的 full-/D=否 + 流尾 500", request: wrapped, planChanges: true, check: policyWrapped,
				raw: []string{regenStream(trailer500, finals...)}},
			{name: label + "/包裹的 full-/D=否 + 断流", request: wrapped, planChanges: true, check: policyWrapped, raw: []string{longStream(finals...)}},
			{name: label + "/包裹的 full-/D=否 + stop", request: wrapped, planChanges: true, check: policyWrapped,
				raw: []string{longStream(append(slices.Clone(finals), wrapStop)...)}},
		} {
			test.literal = true
			if test.check == nil {
				test.check = autoSafetyPolicy
			}
			test.raw = append(test.raw, longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)))
			autoSafetyRun(t, test)
		}
	}
}

// TestAutoToolSafetyMustPromptFeedback 安全必测第 4 条在三种设置下：救援轮被 promptFeedback 拦截（Playground 的三种原因编号与 Build 写法，long- 与不包裹的
// full-）：保留已写内容，断点续写（这一轮没有新正文不算无进展），重发得到正文就救回，按 stop 结束
func TestAutoToolSafetyMustPromptFeedback(t *testing.T) {
	rescued := longStream(longTextFrame("续写。", false), longFinishFrame(1, "", 10, 5, 15))
	check := func(trigger string) func(*testing.T, string, autoSafetyMode, autoFallbackResult, []string) {
		return func(t *testing.T, label string, _ autoSafetyMode, result autoFallbackResult, progress []string) {
			t.Helper()
			summary, finish := summarizeLong(result.events), rescueFinish(result.events)
			if len(result.calls) != 3 || summary.text != "第一段续写。" || finish.FinishReason != "stop" || finish.ProviderReason != "" || len(summary.errs) != 0 ||
				!slices.ContainsFunc(progress, func(line string) bool {
					return strings.Contains(line, "|recovered|") && strings.Contains(line, trigger)
				}) {
				t.Errorf("%s：上游 %d 次，正文 %q，结束 %+v，进度 %q", label, len(result.calls), summary.text, finish, progress)
			}
		}
	}
	for _, stream := range []bool{false, true} {
		long, full := autoLongRequest(""), autoFullRequest("", false)
		long.Stream, full.Stream = stream, stream
		label := fmt.Sprintf("流式=%v", stream)
		for _, feedback := range []struct {
			code   int
			reason string
		}{{2, "prompt_other"}, {0, "prompt_unspecified"}, {1, "prompt_safety"}} {
			blocked := longStream(fmt.Sprintf(`[null,[%d]]`, feedback.code))
			autoSafetyRun(t, autoSafetyCase{name: label + "/long-/" + feedback.reason, request: long, held: true, rescueHint: true, check: check(feedback.reason),
				raw: []string{longStream(longTextFrame("想", true), longTextFrame("第一段", false)), blocked, rescued}})
			autoSafetyRun(t, autoSafetyCase{name: label + "/full-/" + feedback.reason, request: full, rescueHint: true, check: check(feedback.reason),
				raw: []string{longStream(longTextFrame("第一段", false)), blocked, rescued}})
		}
		autoSafetyRun(t, autoSafetyCase{name: label + "/long-/Build", request: long, channel: "build", held: true, rescueHint: true, check: check("prompt_safety"),
			rounds: []parityRound{{chunks: []parityChunk{pThought("想"), pText("第一段")}, end: "reset"}, {end: "feedback:SAFETY"}, autoRound(pText("续写。"), pFinish("STOP"))}})
	}
}

// TestAutoToolSafetyMustMalformedResponse 安全必测第 5 条在三种设置下（按配置返回错误，同时覆盖第 10 条的第二次 MALFORMED_RESPONSE）：交出后续写恰好 1 轮，
// 续写轮请求与同一设置下普通断点续写轮逐字节相同（不加工具说明）；第二次出现按 max_tokens + malformed_response 结束，不再续写、不重来、不换号、不返回错误。
// 交出前出现时照原规则重新生成（占原规则的重新生成次数，不是自动打开内置工具的兜底），之后各轮的工具不变
func TestAutoToolSafetyMustMalformedResponse(t *testing.T) {
	malformed := longFinishFrame(19, "", 10, 5, 15)
	first := usageTextFrame("第一段正文", 10, 5)
	request := autoLongRequest("")
	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
	breakRaw := []string{longStream(longTextFrame("想", true), first), longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))}
	autoSafetyRun(t, autoSafetyCase{
		name: "交出后", request: request, noVariant: true, held: true,
		raw: []string{longStream(longTextFrame("想", true), first, malformed), longStream(longTextFrame(strings.Repeat("续写", 30), false), malformed),
			longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15))},
		check: func(t *testing.T, label string, mode autoSafetyMode, result autoFallbackResult, progress []string) {
			t.Helper()
			summary, finish := summarizeLong(result.events), rescueFinish(result.events)
			if len(result.calls) != 2 || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonMalformedResponse ||
				!slices.ContainsFunc(progress, func(line string) bool {
					return strings.Contains(line, "|malformed_response 已续写过一次|partial|")
				}) {
				t.Errorf("%s：上游 %d 次，结束 %s/%s，错误 %v，进度 %q", label, len(result.calls), finish.FinishReason, finish.ProviderReason, summary.errs, progress)
				return
			}
			setup := autoSafetyCase{raw: breakRaw, noVariant: true}.setup()
			broken := autoFallbackRun(t, mode.apply(request), setup)
			if len(broken.calls) != 2 || broken.calls[1].raw != result.calls[1].raw {
				t.Errorf("%s：MALFORMED_RESPONSE 的续写轮应与普通断点续写轮逐字节相同", label)
			}
		},
	})
	autoSafetyRun(t, autoSafetyCase{
		name: "交出前", request: request,
		raw: []string{longStream(malformed), longStream(longTextFrame("想", true), longTextFrame("答", false), longFinishFrame(1, "", 10, 5, 15))},
		check: func(t *testing.T, label string, _ autoSafetyMode, result autoFallbackResult, _ []string) {
			t.Helper()
			if summary := summarizeLong(result.events); len(result.calls) != 2 || result.budget.Used() != 1 || summary.text != "答" || len(summary.errs) != 0 {
				t.Errorf("%s：应照原规则重新生成一次：上游 %d 次，重新生成 %d 次，事件 %s", label, len(result.calls), result.budget.Used(), autoEventDigest(result.events))
			}
		},
	})
}

// TestAutoToolSafetyMustSwitchCause 安全必测第 6 条在三种设置下：允许换号的 long- 与不包裹的 full- 已写出正文后，流尾 429（额度类）与 401 交出续写状态
// （*ResumableError，由生成服务换号）；403、504、过载、上游拦截之后的 429（不在刚报错的账号上续写，按错误体面结束）、MALFORMED_RESPONSE 之后的 429
// 一律不交出续写状态，照原规则结束。已交出内容
// 之后的错误不走 5.8 的退路与停用
func TestAutoToolSafetyMustSwitchCause(t *testing.T) {
	text := usageTextFrame("第一段，", 100, 4)
	finishOK := longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 300, 5, 305))
	for _, kind := range []string{"long-", "不包裹的 full-"} {
		request := autoLongRequest("")
		if kind != "long-" {
			request = autoFullRequest("", false)
		}
		request.ResumeSwitch = true
		for _, test := range []struct {
			name, stream, cause string
		}{
			{"429", regenStream(resumeQuotaTrailer, text), ResumeCauseQuota},
			{"401", regenStream(resumeAuthTrailer, text), ResumeCauseAuth},
			{"403", regenStream(`[7,"The caller does not have permission"]`, text), ""},
			{"504", regenStream(`[4,"Deadline expired before operation could complete."]`, text), ""},
			{"过载", regenStream(`[14,"The model is overloaded."]`, text), ""},
			{"明确拦截后的 429", regenStream(resumeQuotaTrailer, text, namedFinishFrame("SAFETY")), ""},
			{"MALFORMED_RESPONSE 后的 429", regenStream(resumeQuotaTrailer, text, namedFinishFrame("MALFORMED_RESPONSE")), ""},
		} {
			cause := test.cause
			autoSafetyRun(t, autoSafetyCase{
				name: kind + "/" + test.name, request: request, raw: []string{test.stream, finishOK},
				check: func(t *testing.T, label string, _ autoSafetyMode, result autoFallbackResult, _ []string) {
					t.Helper()
					resumable, _ := autoSafetyEvents(result.events)
					switch {
					case cause != "" && (resumable == nil || resumable.Reason != cause):
						t.Errorf("%s：应交出续写状态（%s）：%s", label, cause, autoEventDigest(result.events))
					case cause == "" && resumable != nil:
						t.Errorf("%s：不应交出续写状态：%s", label, autoEventDigest(result.events))
					}
				},
			})
		}
	}
}

// TestAutoToolSafetyMustRequestFields 安全必测第 7 条在三种设置下（每一次发送的 safetySettings、tools、toolConfig 与第一次逐字节相同由共同部分断言）：
// 救援轮（断流之后）、核对轮（stop 缺结束标记）、思考耗尽重发（延长计划下只有思考就写到单轮上限）；包裹降级（“发一段就停”）去掉 final 声明之后与客户端
// 原始请求的工具逐字节相同（客户端没有工具，即不带任何工具）。换号后的续写轮见 TestAutoToolSafetyMustResumeFields
func TestAutoToolSafetyMustRequestFields(t *testing.T) {
	safety := []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
	long := autoLongRequest("")
	long.SafetySettings = safety
	extend := long
	limit := int64(20000)
	extend.Config.MaxOutputTokens = &limit
	wrapped := autoFullRequest("", true)
	wrapped.SafetySettings = safety
	calls := func(count int) func(*testing.T, string, autoSafetyMode, autoFallbackResult, []string) {
		return func(t *testing.T, label string, _ autoSafetyMode, result autoFallbackResult, _ []string) {
			t.Helper()
			if len(result.calls) != count || len(summarizeLong(result.events).errs) != 0 {
				t.Errorf("%s：上游 %d 次，事件 %s", label, len(result.calls), autoEventDigest(result.events))
			}
		}
	}
	for _, test := range []autoSafetyCase{
		{name: "救援轮", request: long, held: true, check: calls(2),
			raw: []string{longStream(longTextFrame("想", true), longTextFrame("第一段", false)), longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))}},
		{name: "核对轮", request: long, literal: true, check: calls(2),
			raw: []string{longStream(longTextFrame("完整的回答。", false), longFinishFrame(1, "", 10, 5, 15)), longStream(longTextFrame("[[END]]", false), longFinishFrame(1, "", 10, 2, 12))}},
		{name: "思考耗尽重发", request: extend, held: true, check: calls(2),
			raw: []string{longStream(longTextFrame("想一想", true), longFinishFrame(2, "", 10, 0, 410, 400)), longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))}},
		{name: "包裹降级", request: wrapped, planChanges: true, fieldsChange: true,
			raw: []string{longStream(wrapFinalFrame("第一段。", true), wrapStop), longStream(longTextFrame("第二段。", false), wrapStop)},
			check: func(t *testing.T, label string, mode autoSafetyMode, result autoFallbackResult, _ []string) {
				t.Helper()
				if mode.prompt != "最新新闻" {
					return
				}
				if len(result.calls) != 2 || !hasFinal(result.calls[0].request) || hasFinal(result.calls[1].request) ||
					fmt.Sprintf("%+v", result.calls[1].request.Tools) != fmt.Sprintf("%+v", Tools{}) || autoWire6(t, result.calls[1]) != "<absent>" &&
					autoWire6(t, result.calls[1]) != "null" || fmt.Sprint(result.calls[1].body[2]) != fmt.Sprint(result.calls[0].body[2]) {
					t.Errorf("%s：降级轮应去掉 final 声明、与客户端原始请求的工具相同（上游 %d 次）", label, len(result.calls))
				}
			}},
	} {
		autoSafetyRun(t, test)
	}
}

// TestAutoToolSafetyMustResumeFields 安全必测第 7 条（换号后的续写轮）在三种设置下：允许换号的不包裹 full- 第一轮写出正文后流尾 429，换号后的续写轮
// safetySettings、tools、toolConfig 与第一轮逐字节相同（提前开的搜索照续写状态原样带上），系统指令不变，不带工具说明，正文接上
func TestAutoToolSafetyMustResumeFields(t *testing.T) {
	for _, mode := range autoSafetyModes {
		request := mode.apply(autoFullRequest("", false))
		request.ResumeSwitch = true
		request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_NONE"}}
		setup := autoSafetyCase{raw: []string{regenStream(resumeQuotaTrailer, usageTextFrame("第一段，", 100, 4)),
			longStream(longTextFrame("第二段。", false), longFinishFrame(1, "", 300, 5, 305))}}.setup()
		client, upstream := autoFallbackClient(t, setup)
		client.catalogs[resumeAccountB] = client.catalogs[longTestAccount]
		first := autoFallbackGenerate(t, client, upstream, request, setup)
		if first.err != nil || len(first.calls) != 1 {
			t.Fatalf("%s：第一个账号：上游 %d 次，错误 %v", mode.name, len(first.calls), first.err)
		}
		resumable := resumableFrom(t, first.events)
		resumed := request
		resumed.AccountID, resumed.Resume, resumed.AutoTools = resumeAccountB, resumable.State, nil
		second := autoFallbackGenerate(t, client, upstream, resumed, setup)
		if second.err != nil || len(second.calls) != 1 {
			t.Fatalf("%s：换号后：上游 %d 次，错误 %v", mode.name, len(second.calls), second.err)
		}
		if a, b := autoRequestFields(t, second.calls[0]), autoRequestFields(t, first.calls[0]); a != b {
			t.Fatalf("%s：换号后续写轮的工具应与第一轮逐字节相同：\n%s\n%s", mode.name, a, b)
		}
		if second.calls[0].request.System != first.calls[0].request.System || second.calls[0].request.toolHint != "" {
			t.Fatalf("%s：换号后续写轮的系统指令应不变、不带工具说明", mode.name)
		}
		if summary := summarizeLong(second.events); summary.text != "第一段，第二段。" || len(summary.errs) != 0 {
			t.Fatalf("%s：换号后：事件 %s", mode.name, autoEventDigest(second.events))
		}
	}
}

// TestAutoToolSafetyMustErrorMode 安全必测第 10 条在三种设置下（非流式、按配置返回错误）：策略提示帧嫌疑仍是 200 + 已写内容（max_tokens + policy_frame）、
// 上游拦截断点续写救回，都不返回错误、不换号；救不回（流尾 4xx）照原规则返回 *AntiTruncationFailedError（与 off 相同）。第二次 MALFORMED_RESPONSE 见
// TestAutoToolSafetyMustMalformedResponse
func TestAutoToolSafetyMustErrorMode(t *testing.T) {
	request := autoLongRequest("")
	request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
	autoSafetyRun(t, autoSafetyCase{name: "策略提示帧嫌疑", request: request, literal: true, check: autoSafetyPolicy, held: true,
		raw: []string{longStream(longTextFrame("想", true), shapeFrame("甲", true, true, true), shapeFrame("乙", true, false, true), longFinishFrame(1, "", 10, 5, 15))}})
	autoSafetyRun(t, autoSafetyCase{name: "明确拦截", request: request, held: true, rescueHint: true, check: autoSafetyBlockRescued(2, "第一段写完了。", 0),
		raw: []string{longStream(longTextFrame("想", true), longTextFrame("第一段", false), longFinishFrame(3, "", 10, 5, 15)),
			longStream(longTextFrame("写完了。", false), longFinishFrame(1, "", 10, 5, 15))}})
	autoSafetyRun(t, autoSafetyCase{name: "救不回", request: request, held: true,
		raw: []string{regenStream(`[3,"Request contains an invalid argument."]`, longTextFrame("想", true), longTextFrame("第一段", false))},
		check: func(t *testing.T, label string, _ autoSafetyMode, result autoFallbackResult, _ []string) {
			t.Helper()
			var failed *AntiTruncationFailedError
			if summary := summarizeLong(result.events); len(result.calls) != 1 || len(summary.errs) != 1 || !errors.As(summary.errs[0], &failed) {
				t.Errorf("%s：应按配置返回错误：%s", label, autoEventDigest(result.events))
			}
		}})
}

// TestAutoToolSafetyMustCooling 安全必测第 11 条在三种设置下：允许换号的 long- 交出正文后发送救援轮前发现账号冷却：由 429 写入的额度类冷却（每日限额、
// 限流）交出续写状态（换号）；需要验证账号（整户与单模型）、单模型 403 阶梯冷却与其他冷却不换号，交出已写内容、按 max_tokens + interrupted 标“没写完”
func TestAutoToolSafetyMustCooling(t *testing.T) {
	until := time.Now().Add(time.Hour)
	request := autoLongRequest("")
	request.ResumeSwitch = true
	for _, test := range []struct {
		name, reason string
		switches     bool
	}{
		{"每日限额", DailyQuotaKind + ": quota", true},
		{"限流", RateLimitKind, true},
		{"需要验证账号（整户）", VerifyRequiredPauseReason, false},
		{"需要验证账号（单模型）", ModelVerifyRequiredReason, false},
		{"单模型 403 阶梯冷却", ForbiddenModelReasonPrefix + "denied", false},
		{"其他冷却", "暂时故障", false},
	} {
		switches := test.switches
		autoSafetyRun(t, autoSafetyCase{
			name: test.name, request: request, held: true,
			raw:  []string{longStream(longTextFrame("想", true), usageTextFrame("第一段，", 100, 4)), "", longStream(longTextFrame("接着写完。", false), longFinishFrame(1, "", 300, 5, 305))},
			errs: map[int]error{1: &AccountCoolingDownError{AccountID: longTestAccount, Until: until, Reason: test.reason}},
			check: func(t *testing.T, label string, _ autoSafetyMode, result autoFallbackResult, _ []string) {
				t.Helper()
				resumable, _ := autoSafetyEvents(result.events)
				if switches {
					if resumable == nil || resumable.Reason != ResumeCauseCooling {
						t.Errorf("%s：应交出续写状态：%s", label, autoEventDigest(result.events))
					}
					return
				}
				finish := rescueFinish(result.events)
				if resumable != nil || len(result.calls) != 2 || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
					summarizeLong(result.events).text != "第一段，" {
					t.Errorf("%s：不应换号，应交出已写内容、标没写完：%s", label, autoEventDigest(result.events))
				}
			},
		})
	}
}
