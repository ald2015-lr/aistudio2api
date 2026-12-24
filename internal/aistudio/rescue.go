package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/Mag1cFall/AIStudio2API/internal/replytail"
)

// 抗截断的判定（docs/anti-truncation.md 3.4 判定表与护栏；续写循环见 continuation.go 的 decodeRounds）
//
// 范围：模型名带 long-、full- 前缀、经 Playground 或 Build 发送（第 4 步起）、建出了续写计划的请求（newContinuationPlanFor）。普通请求与没有计划的
// 请求不经过这里。
// 每一轮结束时按这一轮的完成帧或错误给出动作：照上游结束、延长轮、救援轮、按 3.16 体面结束（按 max_tokens 交出已写内容并附真实原因
// Event.ProviderReason）、读不出的结束原因如实结束，或把错误原样交回 Generate（第一轮还没向下游交出内容时，由 Generate 按现有规则重新生成、
// 换号或报错）。上游拦截类结束原因（含本服务不认识、解码器保留的名称）与救援轮的请求被 promptFeedback 拦截交出后断点续写（第 16、17 行）：已交出
// 可见正文之后以内容类原因（safety、recitation、blocklist、prohibited_content、spii）被拦截时按拦截救援阶梯（3.14.6，见 ladderVerdict）在同一断点
// 逐级换一种写法续写（原样续写 → 用自己的话、一般读者可读 → 只写概要 → 略过这一段，最多 1+ANTI_TRUNCATION_BLOCK_RETRIES 轮），只换本服务自己写的
// 续写提示（第 4 级在 ANTI_TRUNCATION_BLOCK_SWITCH 打开时可改在新账号上发，每请求 1 次，见 blockSwitchVerdict）；其他拦截原因、第 17 行与
// ANTI_TRUNCATION_BLOCK_RETRIES=0 时同一拦截原因连续 2 次就停；第 17 行的重发与被拦的那次逐字节相同。读不出的
// 结束原因如实结束。本轮最后一个带内容的帧形态异常（策略提示帧嫌疑，第 21 行）压住一切续写、延长、重来与换号，只让位于上游拦截类结束原因（照第 16 行
// 续写）、读不出的结束原因与第 16a、18、19、20 行。
//
// 带函数声明与 Google 内置工具（联网搜索、URL Context、代码执行、-online）的请求同样续写：本轮有客户端函数调用或媒体输出照旧停（第 18 行），
// 代码执行与搜索来源不再停止续写（方案 3.10）。模型已经表现出想调工具之后，重新生成与救援轮在系统指令末尾加工具说明（tool_unavailable_hint.go）；
// 同样的原因反复出现就停（同因护栏，same_cause.go）；救援轮因断流、静默等传输失败没写出正文时先把同一轮原样再发，连续最多 2 次
// （emptyRetry）。加了结束标记的请求（end_marker.go）以 stop 结束却缺标记时发一轮标记核对（第 2 行，每请求 1 次；有官网续写能力的模型上核对没问成
// 或没有发出时怎样结束见 checkEnding、checkUnsent）。模型已表示写完
// （标记在结尾，或包裹 more=false）而结尾的代码块或自定义标签没闭合时，在护栏之后另发一轮结尾核对（第 1a 行，每请求 1 次，不经 guard、发不出就照
// stop，见 tail_check.go）；缺标记、包裹 W7 而结构没闭合时标记核对、包裹核对改发结尾核对（合并成一轮）。
// full- 请求的判定与 long- 相同，交付由 Generate 扣住、一次放出（full_output.go）；用了工具包裹的 full- 另按判定增量 W1–W11
// （wrap.go 的 judgeWrap）判定。long-、full- 已得到可见正文后的 429（额度类）、401 与由 429 写入的额度类冷却换号接着写（第 7 步，判定表第 14a 行，见
// resume.go 的 switchVerdict）：full- 在扣住阶段回到换号循环，long- 已交出后由生成服务另开续写运行

const (
	// AntiTruncationDefaultRounds 为每请求最多的救援轮数的默认值（ANTI_TRUNCATION_MAX_ROUNDS 的默认值，docs/anti-truncation.md 1.1 第 15 条）：
	// 请求没有带抗截断参数（AntiTruncation 为 nil）时按它
	AntiTruncationDefaultRounds = 5
	// rescueMinBudget 为发救援轮至少要剩下的输出额度（token，本请求总上限减去已计入的输出，见 decodeRounds 的 spent）：思考耗尽重发不受它限制
	rescueMinBudget = 256
	// rescueSamePlaceBytes 为“同一位置反复断”的新增正文字节数：救援轮新增不到这么多又以同一原因结束时立即停
	rescueSamePlaceBytes = 64
	// rescueProgressBytes 为一轮“有明显进展”的新增正文字节数：这样的一轮之后再以同一类断流、other/unspecified 结束不算同因重复；
	// 这样的救援轮不占 ANTI_TRUNCATION_MAX_ROUNDS 的名额（docs/anti-truncation.md 3.4 护栏）
	rescueProgressBytes = 1024
	// rescueHardCap 为每请求救援轮数的硬上限（含退还了名额的救援轮）
	rescueHardCap = 16
	// rescueEmptyRetries 为救援轮因传输失败没写出正文时，同一轮连续最多原样再发几次（每次照占一轮救援名额，见 emptyRetry）
	rescueEmptyRetries = 2
	// timeoutRoundFloor 为流尾 504 之后那一轮输出上限减半时的下限（token）
	timeoutRoundFloor = 4096
	// AntiTruncationDefaultBlockRetries 为拦截救援阶梯在原样续写之后最多再换几种写法的默认值（ANTI_TRUNCATION_BLOCK_RETRIES 的默认值，
	// docs/anti-truncation.md 3.14.6）：同一断点最多 1+3 轮
	AntiTruncationDefaultBlockRetries = 3
	// maxBlockRetries 为 ANTI_TRUNCATION_BLOCK_RETRIES 的上限（换写法的提示只有 3 种，见 BlockedContinuationPrompts）
	maxBlockRetries = 3
)

// Event.ProviderReason 的取值（救不回、按 max_tokens 体面结束时的真实原因，docs/anti-truncation.md 3.15）
const (
	// ProviderReasonInterrupted 为断流类：断流、浏览器无回应、空闲期限、静默、504、4xx、期限、换号失败
	ProviderReasonInterrupted = "interrupted"
	// ProviderReasonPolicyFrame 为策略提示帧嫌疑（判定表第 21 行）
	ProviderReasonPolicyFrame = "policy_frame"
	// ProviderReasonMalformedResponse 为 MALFORMED_RESPONSE 第二次出现（或交出前已因它重新生成过）
	ProviderReasonMalformedResponse = "malformed_response"
)

// 抗截断救援轮的方式（写进请求日志的“方式”，docs/anti-truncation.md 3.17 第 3 条）
const (
	ContinuationRescueBreak    = "断点续写"
	ContinuationRescueAbnormal = "异常结束续写"
	ContinuationRescueThought  = "思考耗尽重发"
	ContinuationRescueMarker   = "标记核对"
	// ContinuationRescueShape 为结尾核对（docs/anti-truncation.md 3.5.5）：结尾的代码块或自定义标签没闭合时请模型补上闭合或接着写
	ContinuationRescueShape = "结尾核对"
)

// ContinuationPrefillPlain 为救援轮不带模型轮、不加提示的重发（只交出了思考、还没有正文时，docs/anti-truncation.md 3.4 表前）
const ContinuationPrefillPlain = "不带模型轮"

// RoundDeadlineStage 为本服务结束续写某一轮的期限阶段（生成服务经 ContinuationProgress.Interrupt 传入，不比对文字）
type RoundDeadlineStage string

const (
	// RoundDeadlineIdle 为首事件后空闲期限：结束这一轮，断点续写
	RoundDeadlineIdle RoundDeadlineStage = "idle"
	// RoundDeadlineQuiet 为正文开始后上游静默（第 5 步）：结束这一轮，断点续写
	RoundDeadlineQuiet RoundDeadlineStage = "quiet"
	// RoundDeadlineTotal 为总时长上限：结束这一轮，保留内容体面结束
	RoundDeadlineTotal RoundDeadlineStage = "total"
	// RoundDeadlineCeiling 为 long- 的绝对总时长上限（含离它不到一个空闲期限时不再发下一轮）：保留内容体面结束
	RoundDeadlineCeiling RoundDeadlineStage = "ceiling"
)

// RoundDeadlineError 为本服务的期限到期、结束了续写的某一轮（ContinuationInterruptedError 的 Cause）：Stage 区分能否接着写，
// Reason 为写进日志的说明（例如“本服务首事件后空闲期限 5m0s 到期”）
type RoundDeadlineError struct {
	Stage  RoundDeadlineStage
	Reason string
}

func (e *RoundDeadlineError) Error() string {
	if e.Reason != "" {
		return e.Reason
	}
	return "本服务的期限到期（" + string(e.Stage) + "）"
}

// roundErrorClass 为一轮以错误结束时的分类
type roundErrorClass struct {
	// cause 为中断记录的原因码（见 generationCause）
	cause string
	// continuable 为可续写（断点续写，见 continuableRoundError）；stall 为浏览器无回应（每请求最多 1 轮）；timeout 为流尾 504：交出后断点续写
	// 每请求最多 1 轮、这一轮的输出上限减半（judgeError），其余场合（完成帧之后的流尾 504、交出前）照不可续写处理
	continuable, stall, timeout bool
	// blocked 为输入被拦截（promptFeedback，判定表第 17 行）；passthrough 为本服务自己的结束原因（工具约束、停止序列等），原样交回
	blocked, passthrough bool
	// trigger 为账本 recovery 的触发码，label 为写进日志的中文原因
	trigger, label string
}

// classifyRound 返回以错误结束的一轮的分类：续写的一轮在发送时网络就断了（页面 NetworkError、连接重置、浏览器断开或无回应，见 sendBreakCause）与
// 读流时断开相同，可断点续写（原先只认上游状态与流内的断开，这几种直接体面结束）；其余照 classifyRoundError
func classifyRound(outcome roundOutcome) roundErrorClass {
	class := classifyRoundError(outcome.err)
	cause := sendBreakCause(class, outcome)
	if cause == "" {
		return class
	}
	class.cause, class.label, class.continuable = cause, roundCauseLabel(cause), true
	if cause == "browser_stall" {
		class.stall, class.trigger = true, "stall"
	}
	return class
}

// sendBreakCause 返回发送阶段就失败的这一轮的断流类别（breakCauses 的键），不是断开时为空串：上游状态与本服务的期限另有分类（class.cause 不是
// error）；冷却、登录失效、输入超过上限、上游已经拒绝（见 refusedUnread）与认不出的错误照旧不续写
func sendBreakCause(class roundErrorClass, outcome roundOutcome) string {
	var cooling *AccountCoolingDownError
	if !outcome.sendFailed || class.cause != "error" || errors.As(outcome.err, &cooling) || DefinitiveAuthenticationFailure(outcome.err) ||
		InputTokenLimitError(outcome.err) || refusedUnread(outcome.err) {
		return ""
	}
	if cause := sendFailureCause(outcome.err); cause != "read_error" {
		return cause
	}
	return ""
}

// refusedUnread 判断上游已经以 4xx 或 504 拒绝了这次发送、只是错误正文没读完（ResponseReadError）：读错误正文时断开不算断流
func refusedUnread(err error) bool {
	var unread *ResponseReadError
	return errors.As(err, &unread) && (unread.StatusCode < 500 || unread.StatusCode == 504)
}

// classifyRoundError 按错误的类型分类（不比对文字；本服务期限按 RoundDeadlineError 的阶段）。调用方已经排除了请求本身结束
// （客户端断开、取消）的情形
func classifyRoundError(err error) roundErrorClass {
	cause, _ := generationCause(context.Background(), err, nil, nil)
	class := roundErrorClass{cause: cause, trigger: "interrupted", label: roundCauseLabel(cause)}
	var cooling *AccountCoolingDownError
	var syntax *json.SyntaxError
	var mismatch *json.UnmarshalTypeError
	switch {
	case cause == "tool_contract", cause == "stop_sequence", cause == "canceled":
		class.passthrough = true
	case strings.HasPrefix(cause, "prompt_"):
		class.blocked = true
	case cause == "idle", cause == "quiet":
		class.continuable, class.trigger = true, cause
	case cause == "browser_stall":
		class.continuable, class.stall, class.trigger = true, true, "stall"
	case cause == "trailer_504":
		class.trigger, class.timeout = "timeout", true
	case cause == "deadline":
		class.trigger = "deadline"
	case cause == "429", cause == "401", strings.HasPrefix(cause, "trailer_4xx:"):
		// 429/401 不能断点续写：允许救援换号的 full- 请求由 judgeError 换号接着写（判定表第 14a 行，见 switchVerdict），其余与其他 4xx 一样体面结束，
		// 账号状态照流内错误处理
		class.trigger = "4xx"
	case strings.HasPrefix(cause, "trailer_5xx:"):
		class.continuable = true
	case errors.As(err, &syntax):
		// JSON 语法错误是确定性的格式不符（docs/anti-truncation.md 3.4 “不算”），不续写，按错误体面结束。中断记录的原因码照第 1 步的写法
		// （协议证据错误带着 *json.SyntaxError 时落到 read_error），这里只改抗截断的分类与写进进度日志的原因
		class.label = "协议解析错误（JSON 语法错误）"
	case errors.As(err, &mismatch):
		// JSON 值的类型不符（Build 的 chunk 某个字段不是期望的类型，如用量写成字符串）同样是确定性的格式不符：重发得到的还是同样的写法，不续写。
		// 结束原因不是字符串的情形另由解码器按读不出的结束原因交出（见 build.go 的 lenientFinishResponse），不到这里
		class.label = "协议解析错误（JSON 类型不符）"
	case breakCauses[cause] != "":
		class.continuable = true
	case errors.As(err, &cooling), InputTokenLimitError(err):
		// 发出前被冷却拦下、续写后的输入超过账号上限：体面结束
		class.trigger = "4xx"
	}
	return class
}

// continuableRoundError 判断一轮的错误可以断点续写（docs/anti-truncation.md 3.4）：流在完成帧之前中断（没有完成帧、JSON 中途 EOF）、
// 非 EOF 的读流错误、流尾 5xx（504 除外）、浏览器无回应（每请求最多 1 轮，由调用方计数）、本服务的首事件后空闲期限或上游静默
// （RoundDeadlineError 的阶段为 idle、quiet）。不算：504、总时长与绝对总时长到期、确定性的格式不符、其他 4xx、输入被拦截、工具约束、
// 原生续写被拒改换号、停止序列、请求已结束
func continuableRoundError(err error) bool {
	return err != nil && classifyRoundError(err).continuable
}

// roundCauseLabel 返回一轮结束原因写进进度日志的写法：断流写“流中断（…）”，其他按中断记录的写法
func roundCauseLabel(cause string) string {
	segment := interruptSegment{cause: cause, code: -1}
	label := segment.causeLabel()
	if _, ok := breakCauses[cause]; ok {
		return "流中断（" + label + "）"
	}
	return label
}

// roundAction 为一轮结束后的动作
type roundAction int

const (
	// actionEnd 为照上游结束：本轮的结束事件原样交出（第一轮还没交出内容时 Generate 可能据此重新生成）
	actionEnd roundAction = iota
	// actionExtend 为延长轮（写到单轮上限、总上限还没到；模拟续写或官网续写的下一轮）
	actionExtend
	// actionRescue 为抗截断的救援轮
	actionRescue
	// actionGraceful 为按 3.16 体面结束：交出已写内容，按 max_tokens 结束并附真实原因
	actionGraceful
	// actionBlocked 为结束原因读不出（可能是没读懂的拦截原因）时如实结束；上游拦截类原因按第 16、17 行断点续写，不走这里
	actionBlocked
	// actionReturn 为把错误原样交回 Generate（第一轮还没向下游交出内容、本服务自己的结束原因等）
	actionReturn
)

// rescueKind 为救援轮的种类
type rescueKind int

const (
	rescueBreak     rescueKind = iota + 1 // 断点续写（第 10、11、13 行）
	rescueAbnormal                        // 异常结束续写（第 7 行，other/unspecified 与工具类各 1 轮）
	rescueMalformed                       // MALFORMED_RESPONSE 续写（第 7a 行，每请求 1 轮）
	rescueThought                         // 思考耗尽重发（第 3 行，每请求 1 次）
	rescueMarker                          // 标记核对轮（第 2 行，每请求 1 次，与包裹核对共用）
	rescueWrapMore                        // 包裹的 stop 而 more=true：直接续写（3.6.5 的 W5，不占核对次数）
	rescueWrapCheck                       // 包裹核对轮（3.6.5 的 W6 绕过、W7 未表态，与标记核对共用每请求 1 次）
	rescueShape                           // 结尾核对轮（第 1a 行与第 2 行、W7 的合并，3.5.5，每请求 1 次，同时算一次核对）
)

// mode 返回救援轮写进日志的方式
func (kind rescueKind) mode() string {
	switch kind {
	case rescueBreak:
		return ContinuationRescueBreak
	case rescueThought:
		return ContinuationRescueThought
	case rescueMarker:
		return ContinuationRescueMarker
	case rescueWrapMore:
		return ContinuationWrapContinue
	case rescueWrapCheck:
		return ContinuationWrapCheck
	case rescueShape:
		return ContinuationRescueShape
	default:
		return ContinuationRescueAbnormal
	}
}

// roundOutcome 为判定一轮所需的观察结果
type roundOutcome struct {
	round int
	// err 为这一轮的错误（被生成服务结束的已换成 *ContinuationInterruptedError），sendFailed 为发送阶段就失败（没有任何输出）
	err        error
	sendFailed bool
	// finish 为这一轮的结束事件；continuationRequired 为官网续写要求下一轮（终止原因 22 或带续写 token 的 max_tokens）
	finish               *Event
	continuationRequired bool
	// delivered 为 D：Generate 已向下游交出过事件
	delivered bool
	// visible 为 S：各轮累计放行的正文字节数（含本轮）；roundText 为本轮放行的正文字节数；progress 为 V 去掉空白后不为空
	visible, roundText int
	progress           bool
	// tools 为 T：本轮有客户端函数调用或媒体输出；reasoning 为 R：本轮有思考（交出或丢弃都算）
	tools, reasoning bool
	// policy 为本轮最后一个带内容的帧形态异常（策略提示帧嫌疑，第 21 行）
	policy bool
	// unreadable 为本轮只出现过读不出的结束原因、因出错没有补成 unspecified（流正常结束时由 flushPendingFinish 补，见 FrameDecoder.pendingFinish）：
	// 如实结束（与 FinishUnreadable 相同）
	unreadable bool
	// extendStop 为这一轮写到单轮上限时不发延长轮的原因（达到输出总上限、没有续写 token 又不能改用模拟续写、本轮没有新的正文等，见 decodeRounds），
	// 空为可以延长
	extendStop string
	// thoughtCapped 为这一轮只有思考就写到单轮上限（没有正文与正文 token）、模拟续写的输出总上限还没到：用了工具包裹的 full- 在已有正文之后
	// 据此发思考耗尽重发（3.6.5 的 W11，见 wrap.go 的 judgeWrap）
	thoughtCapped bool
	// marker 为这一轮的请求加了结束标记（end_marker.go），markerAtEnd 为本轮结束时标记在结尾（已删掉）；checkRound 为这一轮是标记核对轮
	marker, markerAtEnd, checkRound bool
	// received 为这一轮收到过用量与结束之外的事件（救援换号时没有任何输出的这一轮换号后原样重发，见 switchVerdict）
	received bool
	// called 为之前各轮交出过客户端函数调用或媒体输出（只有官网续写的各段会在调用之后接着写）：最后一段以 stop 结束时不核对，调用由客户端去执行
	called bool
	// continued 为模型有官网续写能力（longOutputPlan.continued）：核对轮被上游拦截时不进拦截救援阶梯、不重发（见 guard）
	continued bool
	// tokenLost 为官网续写的这一段写到了本段上限、总上限还没写满，上游却没有给续写凭证，模拟续写又接得下去（见 decodeRounds）
	tokenLost bool
	// recorded 为这一轮有代码执行片段或包裹的批次记进了下一轮的请求（正文另看 roundText）：同一轮再发时请求已经不同，不能原样再发（见 emptyRetry）
	recorded bool
	// shape 为这一轮结束时本条回复（接上客户端预填充）的结尾形态（新口径，replytail.Classify；只在结尾核对开着、本轮以完成帧 stop 结束或这一轮是
	// 结尾核对轮时算）；shapeCand 为按触发口径要核对的结构（没有时为 nil），shapeSkip 为结构没闭合、却被触发口径的附加规则拦下的原因（写 LT2）；
	// shapeRound 为这一轮是结尾核对轮（docs/anti-truncation.md 3.5.5，见 tail_check.go）
	shape      replytail.Result
	shapeCand  *shapeCheck
	shapeSkip  string
	shapeRound bool
}

// roundVerdict 为一轮的判定结果
type roundVerdict struct {
	action roundAction
	kind   rescueKind
	// trigger 为账本 recovery 的触发码（不触发救援、延长与体面结束时为空），label 为写进日志的中文原因
	trigger, label string
	// reason 为体面结束的 ProviderReason，或读不出时如实结束的结束原因
	reason string
	// stop 为不续写或停止救援的原因（写进日志），空为没有特别的原因
	stop string
	// plain 为救援轮不带模型轮、不加提示（只交出了思考、还没有正文）；keepThinking 为保留原思考配置（断流类的这种重发）
	plain, keepThinking bool
	// exempt 为体面结束不受非流式失败开关影响（策略提示帧嫌疑、MALFORMED_RESPONSE）
	exempt bool
	// breakKind 为断点续写的断流类别（同一类断流连续 2 次就停，见 breakKind；上游拦截为 blocked:<原因>，见 blockedVerdict），stall 为浏览器无回应
	// （每请求最多 1 轮）；retryBlocked 为救援轮的请求被 promptFeedback 拦截（判定表第 17 行）：这一轮必然没有新正文，不算无进展
	breakKind    string
	stall        bool
	retryBlocked bool
	// retryEmpty 为这一轮救援因传输失败没写出正文，同一轮原样再发（guard 按 emptyRetry 设置）
	retryEmpty bool
	// timeout 为流尾 504 之后的断点续写（每请求最多 1 轮）：这一轮的输出上限减半（不低于 timeoutRoundFloor），让生成在上游期限内写完
	timeout bool
	// tokenLost 为官网续写的这一段写到上限却没有续写凭证，下一轮改用模拟续写（延长轮，或还没有正文时的思考耗尽重发；写到上限之后流尾又出错的照断开
	// 处理，不设）
	tokenLost bool
	// recordCause 为写进中断记录的原因（覆盖解码结果，策略提示帧嫌疑时为 policy_frame），空为不覆盖
	recordCause string
	// flags 为写进账本 recovery 的标志（official_break 等）
	flags []string
	// checkPassed 为标记核对轮只回了标记（去掉后没有正文）：核对通过，按 stop 结束（之后的断流、异常结束原因不再算，这一轮的错误挂在结束事件上
	// 交给生成服务，见 decodeRounds），不追加任何内容
	checkPassed bool
	// complete 为按 stop 结束：包裹的最后一个有效调用 more=false（3.6.5 的 W2，写完了），或包裹核对轮什么都没回（核对过了，W6、W7 的“核对过后按 stop
	// 结束”）。与 checkPassed 一样这一轮的错误挂在结束事件上
	complete bool
	// noteStop 为照上游结束而 stop 要写进最终结果（“抗截断 | 不续写：<原因>”，如包裹核对后仍未表态）
	noteStop bool
	// wrapTool 为包裹的工具类中断（W8 第 1 次）：回执的指令末尾加“没有其他工具”；degrade 为 W8 第 2 次、“发一段就停”或包裹轮静默断流连续第 2 次：
	// 降级为不包裹再续写 1 轮（只放行这一次：不受“无进展”“同一位置反复断”与同因护栏限制，docs/anti-truncation.md 3.6.8）；oneChunk 为“发一段就停”
	// （包裹轮以 stop 结束、本轮恰好 1 个有效 final 且 more=true，见 wrap.go 的 judgeWrap）：降级原因与标志 one_chunk，计入进程内的包裹暂停记忆（wrap_pause.go）；
	// quietDegrade 为包裹轮因上游静默被判断流连续第 2 次（第 5 步，见 judgeWrap）：降级为不包裹再续写 1 轮（断点续写、续写提示），降级原因为
	// wrapDegradeQuiet，不计入包裹暂停记忆，工具说明按普通请求的规则判断
	wrapTool, degrade, oneChunk, quietDegrade bool
	// switchAccount 为这一轮因账号失败（429、401、由 429 写入的额度类冷却，判定表第 14a 行）换号接着写（第 7 步，见 resume.go 的 switchVerdict）：
	// 发救援轮之前交出 *ResumableError；resend 为这一轮没有任何输出（发送阶段就失败、或一个事件都没收到），换号后原样重发这一轮（救援轮不另占救援轮数，
	// 延长轮这时占一轮救援，见 decodeRounds）
	switchAccount, resend bool
	// ladder 为这一轮按上游内容拦截救援阶梯续写（docs/anti-truncation.md 3.14.6，见 ladderVerdict）：不受无进展、同因重复、同一位置反复断限制，
	// 超过最高级时由 guard 按同因重复停；rung 为要发的这一轮的级（1–4，1 为原样续写，2–4 换写法）；blockReason 为拦截原因（label 在拦截换号时
	// 改成“上游拦截（<原因>）”）；blockSwitch 为阶梯第 4 级改在新账号上发（ANTI_TRUNCATION_BLOCK_SWITCH，见 blockSwitchVerdict）：与 switchAccount
	// 同时为真，交出的 *ResumableError 的 Cause 为 *BlockedSwitchError
	ladder      bool
	rung        int
	blockReason string
	blockSwitch bool
	// shape 为结尾核对轮要点名的结构（kind 为 rescueShape 时不为 nil，docs/anti-truncation.md 3.5.5）
	shape *shapeCheck
}

// rescueRun 为一次 Generate 里抗截断的计数与记录（救援轮数、触发码；每请求 1 次的各类续写与同一类断流记在请求的同因护栏上）。
// 只在解码 goroutine 里读写
type rescueRun struct {
	maxRounds    int
	failureError bool
	// held 为 full- 请求（Generate 扣住整篇回复，见 full_output.go）：按失败方式 error 结束时错误作为首个事件交给生成服务、不经流内错误的处理，
	// 续写失败进度照常处理账号状态（不只写日志，见 finishGraceful）
	held bool
	// rescues 为已发出的救援轮数，extensions 为已发出的延长轮数；refunded 为其中写出了明显进展、退还了名额的救援轮数（见 noteRoundProgress）
	rescues, extensions, refunded int
	// emptyRetries 为同一轮连续原样再发的次数（见 emptyRetry），有一轮写出正文就清零；换号后接着算
	emptyRetries int
	// same 为请求的同因护栏状态（异常结束续写的 other/unspecified 与工具类、MALFORMED_RESPONSE 续写、浏览器无回应续写、思考耗尽重发各 1 次，
	// 同一类断流连续 2 次就停，是否加过工具说明；换号的各次尝试与改用其他模型共用，见 same_cause.go）。不为 nil
	same *SameCauseGuard
	// malformedRegenerated 为本请求交出前已因 MALFORMED_RESPONSE 重新生成过（换号之前的尝试与改用其他模型之前的运行也算，记在同因护栏上；
	// 交出后再出现视为“再次出现”，不续写）
	malformedRegenerated bool
	// triggers、labels 为各次触发的触发码与中文原因（按发生顺序）；flags 为 recovery 的标志
	triggers, labels, flags []string
	// prevTrigger 为上一轮的触发码，prevRescue 为上一轮是救援轮（同一位置反复断、无进展只看救援轮）
	prevTrigger string
	prevRescue  bool
	// reported 为已报告过最终结果（ContinuationResult，见 report）
	reported bool
	// switchAllowed 为这个请求允许救援换号（第 7 步：long-、full- 请求，GenerateRequest.ResumeSwitch 由生成服务按 docs/anti-truncation.md 3.12.4
	// 设置；换号后按接手那次尝试的请求重新设置）；switches 为已换号的次数（每请求最多 resumeMaxSwitches 次，随续写状态交出、接着算，见 countsSwitch）
	switchAllowed bool
	switches      int
	// ownOutput 为这次 Generate（这个账号）已收到过上游输出（用量与结束之外的事件）：不是换号接着写时恒为真；换号接着写时从假起，第 0 轮还没有任何
	// 输出就又遇到账号失败时交出的 *ResumableError 不带“已有上游输出”标记、不占换号次数（见 decodeRounds 的 handoff），以别的错误体面结束时失败进度
	// 带 NoOwnOutput（生成服务按首事件错误的规则处理这个账号一次，不记成功侧）
	ownOutput bool
	// ladderOn 为上游内容拦截按拦截救援阶梯续写（docs/anti-truncation.md 3.14.6；ANTI_TRUNCATION_BLOCK_RETRIES=0 即 BlockLegacy 时为假，按原规则同一
	// 拦截原因连续 2 次就停，与之前逐字节相同）；blockRetries 为同一断点在原样续写之后最多再换几种写法（1–3，最高级为 1+blockRetries）
	ladderOn     bool
	blockRetries int
	// blockSwitchOn 为阶梯第 4 级可以改在新账号上发（ANTI_TRUNCATION_BLOCK_SWITCH）；blockSwitches 为本请求已因拦截换号的次数（每请求最多
	// blockMaxSwitches 次，同时计入 switches；随续写状态交出、接着算）
	blockSwitchOn bool
	blockSwitches int
	// shapeClasses 为结尾核对开着的类别（ANTI_TRUNCATION_TAIL_CHECK，0 为关闭，docs/anti-truncation.md 3.5.5）；shapeSent 为本请求发过结尾核对
	// （随续写状态交出、接着算：请求结束时据此记 tail_unclosed）；shapeBase 为发结尾核对时已写正文的字节数（核对轮新正文按它算），shapeBefore
	// 为那时的结尾形态（收口检查与内容标志按它判断）；tagNames、tagScanned 为成对证据的缓存（见 tagEvidence）
	shapeClasses replytail.Classes
	shapeSent    bool
	shapeBase    int
	shapeBefore  replytail.Result
	tagNames     map[string]bool
	tagScanned   bool
}

// newRescueRun 按请求的抗截断参数建立这一次 Generate 的计数
func newRescueRun(request GenerateRequest, rounds *longOutputRounds) *rescueRun {
	run := &rescueRun{
		maxRounds: AntiTruncationDefaultRounds, held: request.FullOutput, switchAllowed: resumeSwitchAllowed(request), ownOutput: true,
		ladderOn: true, blockRetries: AntiTruncationDefaultBlockRetries, shapeClasses: replytail.DefaultClasses,
	}
	if options := request.AntiTruncation; options != nil {
		run.maxRounds = min(max(options.MaxRounds, 0), 8)
		// 救不回时返回错误对全部 full- 请求（一次性交付，客户端要求流式也管）与客户端要求非流式的 long- 请求生效（long- 的流式请求固定交出
		// 已写内容，docs/anti-truncation.md 1.1 第 4 条）
		run.failureError = options.FailureError && (!request.Stream || request.FullOutput)
		// 拦截救援阶梯（3.14.6）：BlockLegacy 按原规则；BlockRetries 只认 1–3，其余（含零值）按默认 3
		run.ladderOn = !options.BlockLegacy
		if options.BlockRetries >= 1 && options.BlockRetries <= maxBlockRetries {
			run.blockRetries = options.BlockRetries
		}
		run.blockSwitchOn = options.BlockSwitch
		// 结尾核对（3.5.5）：off 时为 0；类别零值按默认 fence,tag
		switch {
		case options.TailCheckOff:
			run.shapeClasses = 0
		case options.TailChecks != 0:
			run.shapeClasses = options.TailChecks & replytail.DefaultClasses
		}
	}
	if rounds != nil {
		run.same = rounds.same
	}
	if run.same == nil {
		// 没有挂请求的同因护栏状态时这次 Generate 自己建一份：每请求 1 轮的各类上限（含 MALFORMED_RESPONSE 交出后续写最多 1 轮这条安全边界）
		// 不能因为少传了状态就放行
		run.same = NewSameCauseGuard()
	}
	run.malformedRegenerated = run.same.malformedRegeneratedBefore()
	if run.same.hintedBefore() {
		// 交出前的重新生成已加过工具说明（本次 Generate 或换号之前的尝试）：之后有救援记录时带上标志
		run.addFlag("hint")
	}
	return run
}

// resumeSwitchAllowed 判断请求允许救援换号（第 7 步）：生成服务按 docs/anti-truncation.md 3.12.4 允许（ResumeSwitch），并且是 long- 或 full- 请求
// （full- 在扣住阶段回到换号循环接着写；long- 已交出，生成服务另开一次续写运行接着写，见 app 包 resume_switch.go）；抗截断关闭的 long- 不换号
func resumeSwitchAllowed(request GenerateRequest) bool {
	return request.ResumeSwitch && (request.LongOutput || request.FullOutput) && !legacyLongRequest(request)
}

// countsSwitch 判断这次交出续写状态占每请求的换号次数（与触发码 switch）：这个账号出过字之后的账号失败都占；换号后第 0 轮一个字都没有就又失败时，
// full-（扣住，held）回到换号循环、由循环按自己的额度换号上限与登录失效换号上限再换，不占；long-（已交出）的一次续写运行只试一个新账号（429 可能是
// 出口限流，换到同出口还会 429），失败就计一次换号（docs/anti-truncation.md 3.12.3）
func (run *rescueRun) countsSwitch() bool {
	return run.ownOutput || !run.held
}

// clone 返回计数与记录的独立副本（同因护栏是请求级的同一个对象，不复制；救援换号接着写时从续写状态取，见 decodeRounds）
func (run *rescueRun) clone() *rescueRun {
	copied := *run
	copied.triggers, copied.labels, copied.flags = slices.Clone(run.triggers), slices.Clone(run.labels), slices.Clone(run.flags)
	return &copied
}

// noteRoundProgress 在一轮结束时记下进展：写出了正文时连续原样再发的次数清零；任何一轮（延长轮、救援轮都算）写出了明显进展（rescueProgressBytes）时
// 拦截救援阶梯从级 1 重新算（新断点，docs/anti-truncation.md 3.14.6）；这一轮是救援轮、写出了明显进展时退还它占的名额
func (run *rescueRun) noteRoundProgress(outcome roundOutcome) {
	if outcome.progress {
		run.emptyRetries = 0
	}
	if outcome.roundText >= rescueProgressBytes {
		run.same.setBlockRung(0)
	}
	if run.prevRescue && outcome.roundText >= rescueProgressBytes && run.refunded < run.rescues {
		run.refunded++
	}
}

// budgetStop 返回救援轮数用完的原因，没用完时为空串：占名额的救援轮达到 ANTI_TRUNCATION_MAX_ROUNDS，或合计达到硬上限
func (run *rescueRun) budgetStop() string {
	switch {
	case run.rescues-run.refunded >= run.maxRounds:
		return fmt.Sprintf("救援轮数已用完（%d）", run.maxRounds)
	case run.rescues >= rescueHardCap:
		return fmt.Sprintf("救援轮数达到硬上限（%d）", rescueHardCap)
	}
	return ""
}

// addTrigger 记下一次触发
func (run *rescueRun) addTrigger(trigger, label string) {
	if trigger == "" {
		return
	}
	run.triggers = append(run.triggers, trigger)
	run.labels = append(run.labels, label)
}

// addFlag 记下一个 recovery 标志（去重）
func (run *rescueRun) addFlag(flag string) {
	if flag != "" && !containsString(run.flags, flag) {
		run.flags = append(run.flags, flag)
	}
}

// recovery 返回写进账本 recovery 列的整串：<结果>:<触发码,…>[;标志,…]；没有触发时为空
func (run *rescueRun) recovery(result string) string {
	if result == "" || len(run.triggers) == 0 {
		return ""
	}
	text := result + ":" + strings.Join(run.triggers, ",")
	if len(run.flags) > 0 {
		text += ";" + strings.Join(run.flags, ",")
	}
	return text
}

// blockedFinish 判断结束原因是否为上游拦截类（safety、recitation、language、blocklist、prohibited_content、
// spii、image_*、provider_N 与解码器保留的未知名称等，判定表第 16 行：交出后断点续写）
func blockedFinish(reason string) bool {
	switch reason {
	case "stop", "max_tokens", "continuation", "other", "unspecified", "malformed_function_call", "unexpected_tool_call",
		"malformed_response", "too_many_tool_calls", "missing_thought_signature":
		return false
	}
	return true
}

// blockedVerdict 返回上游拦截（判定表第 16 行的拦截类结束原因、第 17 行的 promptFeedback，name 为结束原因或 prompt_<原因>）的断点续写：
// 触发码与日志原因按中断记录的写法整理；不进拦截救援阶梯的（非内容类原因、第 17 行、ANTI_TRUNCATION_BLOCK_RETRIES=0）同一拦截原因连续 2 次就停
// （同因护栏按断流类别 blocked:<原因> 记，3.14.2），内容类原因由 ladderVerdict 改按阶梯（3.14.6）；救不回时 provider_finish_reason 为 interrupted，
// 不把拦截原因写给客户端（解码器保留的未知名称可能含中转禁用词，3.15）
func blockedVerdict(name string) roundVerdict {
	name = recordName(name)
	return roundVerdict{action: actionRescue, kind: rescueBreak, trigger: name, label: name, reason: ProviderReasonInterrupted, breakKind: blockedBreakPrefix + name}
}

// blockedBreakPrefix 为上游拦截在同因护栏里的断流类别前缀
const blockedBreakPrefix = "blocked:"

// blockedBreak 判断断流类别是上游拦截（不进拦截救援阶梯的同一拦截原因连续 2 次就停，不因这一轮有进展放宽；阶梯轮不经同因护栏，见 guard）
func blockedBreak(kind string) bool {
	return strings.HasPrefix(kind, blockedBreakPrefix)
}

// ladderReason 判断结束原因进拦截救援阶梯（docs/anti-truncation.md 3.14.6）：内容类拦截（safety、recitation、blocklist、prohibited_content、spii，
// 即 contentBlockedFinish 去掉 image_*）。language、image_*、provider_N、解码器保留的未知名称（escalation、pup_limited_disabled 等）不进，照原规则
func ladderReason(name string) bool {
	return contentBlockedFinish(name) && !strings.HasPrefix(name, "image_")
}

// ladderTop 返回拦截救援阶梯的最高级（1+ANTI_TRUNCATION_BLOCK_RETRIES）：超过它就按同因重复停
func (run *rescueRun) ladderTop() int {
	return 1 + run.blockRetries
}

// ladderVerdict 把上游拦截的断点续写改为拦截救援阶梯（docs/anti-truncation.md 3.14.6）：阶梯打开、这一轮要发救援轮、不是第 17 行的重发、原因是内容类、
// 已交出可见正文（S>0；只交出了思考时救援轮不带模型轮，加不上写法要求）时，级为当前断点已发到的级加 1（不同的内容类原因交替出现共用同一条阶梯）。
// 纯函数，不写状态（judgeAfterFinish 与 judgeAfterLimit 可能重复判定），级在决定发这一轮时写进同因护栏（见 decodeRounds）
func (run *rescueRun) ladderVerdict(verdict roundVerdict, outcome roundOutcome) roundVerdict {
	if !run.ladderOn || verdict.action != actionRescue || verdict.retryBlocked || !ladderReason(verdict.label) || outcome.visible == 0 {
		return verdict
	}
	verdict.ladder, verdict.rung, verdict.blockReason = true, run.same.blockRungValue()+1, verdict.label
	return verdict
}

// blockSwitchRung 为拦截换号的级：阶梯第 4 级（略过这一段，ANTI_TRUNCATION_BLOCK_RETRIES=3 时的最高级）。ANTI_TRUNCATION_BLOCK_RETRIES 为 1、2 时阶梯
// 到不了这一级，不因拦截换号（换号不改变上游对同样输入的回复，只在最克制的写法也被拦之前给另一份请求一次机会，docs/anti-truncation.md 3.14.6）
const blockSwitchRung = 1 + maxBlockRetries

// blockSwitchVerdict 在护栏与 64 轮检查之后给拦截救援阶梯的一轮加上拦截换号（docs/anti-truncation.md 3.12、3.14.6）：要发的是阶梯第 4 级、这一级是
// 最高级、ANTI_TRUNCATION_BLOCK_SWITCH 打开、请求允许救援换号、每请求 2 次救援换号与 1 次拦截换号都没用完、这个账号已有上游输出、不是结构化输出时，
// 改为交出续写状态、在新账号上发这一级（触发码 switch，原因“上游拦截（<原因>）”，标志 block_switch）。只在护栏放行之后改：被护栏拦下的不记 switch，
// 管理页不会误显示“换号未成功”。因 429/401 换号的判定（switchAccount 已为真）不改。官网续写已交出调用的情形在护栏之前已经停，不到这里
func (run *rescueRun) blockSwitchVerdict(plan *longOutputPlan, verdict roundVerdict) roundVerdict {
	if verdict.action != actionRescue || !verdict.ladder || verdict.switchAccount || verdict.rung != blockSwitchRung || verdict.rung != run.ladderTop() ||
		!run.blockSwitchOn || !run.switchAllowed || run.switches >= resumeMaxSwitches || run.blockSwitches >= blockMaxSwitches || !run.ownOutput ||
		plan.structured {
		return verdict
	}
	verdict.switchAccount, verdict.blockSwitch = true, true
	verdict.trigger, verdict.label = "switch", fmt.Sprintf(ResumeCauseBlockedFormat, verdict.blockReason)
	verdict.flags = append(slices.Clone(verdict.flags), "block_switch")
	return verdict
}

// ladderExhaustedStop 为拦截救援阶梯用完（超过最高级）时的停止原因（写进日志）：拦截原因与同一断点连续被拦的次数
const ladderExhaustedStop = "同因重复：%s 连续 %d 次（换写法已用完）"

// unfinishedFinish 判断判定表第 16a 行：不是拦截理由、第一期不续写，交出后按“没写完”结束
func unfinishedFinish(reason string) bool {
	return reason == "too_many_tool_calls" || reason == "missing_thought_signature"
}

// providerReasonFor 返回体面结束时的 ProviderReason：断流类为 interrupted，异常结束类与第 16a 行为原结束原因，策略提示帧为 policy_frame
func providerReasonFor(trigger, finishReason string) string {
	switch trigger {
	case "policy_frame":
		return ProviderReasonPolicyFrame
	case "other", "unspecified", "malformed", "malformed_response", "too_many_tool_calls", "missing_thought_signature":
		if finishReason != "" {
			return finishReason
		}
	}
	return ProviderReasonInterrupted
}

// judge 按判定表给出一轮结束后的动作（护栏另由 guard 检查）
func (run *rescueRun) judge(plan *longOutputPlan, outcome roundOutcome) roundVerdict {
	if outcome.err != nil {
		return run.judgeError(plan, outcome)
	}
	finish := outcome.finish
	reason := ""
	if finish != nil {
		reason = finish.FinishReason
	} else if outcome.continuationRequired {
		reason = "continuation"
	}
	switch {
	case reason == "":
		return roundVerdict{action: actionEnd}
	case plan.official && (reason == "max_tokens" || reason == "continuation"):
		// 官网续写：由上游接着同一次生成往下写，本轮有函数调用也照官网续写（与原来相同）；策略提示帧嫌疑时不发延长轮（第 21 行）
		if outcome.policy {
			return run.policyVerdict(reason)
		}
		switch {
		case !outcome.tokenLost:
		case outcome.visible > 0:
			// 没有续写凭证，官网续写接不下去：改发模拟续写的延长轮（第 8 行）
			return roundVerdict{action: actionExtend, trigger: "extend", label: "写到单轮上限", tokenLost: true}
		case outcome.reasoning && (outcome.delivered || outcome.round > 0):
			// 还没有正文：照第 3 行思考耗尽重发。这一段没有断开，不记 official_break
			verdict := run.thoughtVerdict(plan, reason)
			verdict.flags, verdict.tokenLost = nil, true
			return verdict
		}
		return run.extendVerdict(plan, outcome)
	case outcome.tools:
		// 第 18 行：本轮有函数调用或媒体输出，不再续写（调用交出后这一回合该由客户端去执行工具）
		return roundVerdict{action: actionEnd, stop: "本轮有工具调用或媒体输出，不续写"}
	case finish != nil && finish.FinishUnreadable:
		// 结束原因读不出：可能是本服务没读懂的拦截原因，按第 16 行如实结束
		return roundVerdict{action: actionBlocked, reason: reason, stop: "结束原因读不出"}
	case blockedFinish(reason):
		// 第 16 行：上游以拦截类原因结束，交出后断点续写（优先于第 21 行；内容类原因按拦截救援阶梯，见 ladderVerdict）；第一轮还没交出内容时照上游结束
		// （内容类原因由 Generate 降低思考重新生成 1 次，见 regenerate.go 的 regenerateBlocked）
		if !outcome.delivered && outcome.round == 0 {
			return roundVerdict{action: actionEnd}
		}
		return run.ladderVerdict(run.rescueVerdict(plan, blockedVerdict(reason)), outcome)
	case unfinishedFinish(reason):
		// 第 16a 行：交出后不续写、不重来、不换号，按“没写完”结束；交出前照现在结束
		if !outcome.delivered && outcome.round == 0 {
			return roundVerdict{action: actionEnd}
		}
		return roundVerdict{action: actionGraceful, trigger: reason, label: reason, reason: reason, stop: strings.ToUpper(reason)}
	case outcome.policy:
		return run.policyVerdict(reason)
	}
	thoughtOnly := outcome.visible == 0 && outcome.reasoning
	switch {
	case (reason == "max_tokens" || reason == "continuation") && (plan.official || !thoughtOnly):
		// 写到单轮上限：是否延长与是否已交出无关（与原来相同）
		return run.extendVerdict(plan, outcome)
	case !outcome.delivered && outcome.round == 0:
		// 第一轮还没向下游交出内容：照上游结束，由 Generate 按现有规则（加空回复、只有思考）决定是否同账号重新生成
		return roundVerdict{action: actionEnd}
	}
	switch reason {
	case "stop":
		if thoughtOnly {
			return run.thoughtVerdict(plan, reason)
		}
		return run.markerVerdict(plan, outcome)
	case "max_tokens":
		return run.thoughtVerdict(plan, reason)
	case "other", "unspecified":
		switch {
		case thoughtOnly:
			return run.thoughtVerdict(plan, reason)
		case outcome.visible == 0:
			return roundVerdict{action: actionGraceful, trigger: reason, label: reason, reason: reason}
		}
		return run.rescueVerdict(plan, roundVerdict{action: actionRescue, kind: rescueAbnormal, trigger: reason, label: reason, reason: reason})
	case "malformed_function_call", "unexpected_tool_call":
		switch {
		case outcome.visible == 0:
			// 只交出了思考：工具类原因不发救援轮（判定表第 7 行）
			return roundVerdict{action: actionGraceful, trigger: "malformed", label: reason, reason: reason}
		}
		return run.rescueVerdict(plan, roundVerdict{action: actionRescue, kind: rescueAbnormal, trigger: "malformed", label: reason, reason: reason})
	case "malformed_response":
		// 每请求 1 轮（交出前已因它重新生成过的为 0 轮）由同因护栏检查（见 sameCause）
		return run.rescueVerdict(plan, roundVerdict{
			action: actionRescue, kind: rescueMalformed, trigger: reason, label: reason, reason: reason, exempt: true,
			plain: outcome.visible == 0,
		})
	}
	return roundVerdict{action: actionEnd}
}

// judgeError 判定以错误结束的一轮
func (run *rescueRun) judgeError(plan *longOutputPlan, outcome roundOutcome) roundVerdict {
	class := classifyRound(outcome)
	switch {
	case class.passthrough:
		return roundVerdict{action: actionReturn}
	case outcome.tools:
		// 第 18 行：交出调用之后出错，第一轮原样交回（Generate 按 trailing.go 的 stop 结束），之后各轮体面结束（同样改按 stop）
		if outcome.round == 0 {
			return roundVerdict{action: actionReturn}
		}
		return roundVerdict{action: actionGraceful, trigger: class.trigger, label: class.label, reason: ProviderReasonInterrupted, stop: "本轮有函数调用"}
	}
	if verdict, ok := run.judgeAfterFinish(plan, outcome); ok {
		return verdict
	}
	switch {
	case outcome.policy:
		// 第 21 行：以错误收尾也不交给换号循环、不回 HTTP 错误、不重新生成
		verdict := run.policyVerdict("")
		verdict.label = class.label + "，" + verdict.label
		return verdict
	case !outcome.delivered && outcome.round == 0:
		// 第一轮还没向下游交出内容：与现在完全相同，原样交回（重新生成、换号或报错）
		return roundVerdict{action: actionReturn}
	case class.blocked:
		// 第 17 行：救援轮的请求被 promptFeedback 拦截，断点续写（这一轮没有新正文，不算无进展）
		verdict := blockedVerdict(class.cause)
		verdict.retryBlocked = true
		return run.rescueVerdict(plan, verdict)
	case !class.continuable && !class.timeout:
		// 第 7 步：429（额度类）、401、发出前被由 429 写入的额度类冷却拦下，而请求允许换号、换号次数没用完时换号接着写（判定表第 14a 行）
		if verdict, ok := run.switchVerdict(plan, outcome, outcome.sendFailed || !outcome.received); ok {
			return verdict
		}
		return run.errorGraceful(plan, class, outcome)
	}
	// 浏览器无回应、流尾 504 每请求最多 1 轮，同一类断流在没有明显进展时连续 2 次就停，由同因护栏检查（见 sameCause）
	plain := outcome.visible == 0
	return run.rescueVerdict(plan, roundVerdict{
		action: actionRescue, kind: rescueBreak, trigger: class.trigger, label: class.label, reason: ProviderReasonInterrupted,
		plain: plain, keepThinking: plain, breakKind: breakKind(class.cause), stall: class.stall, timeout: class.timeout,
	})
}

// judgeAfterFinish 判定完成帧（或读不出的结束原因）已经收到、之后才出错的一轮（流尾报错、流尾读到一半断开、这一轮被本服务结束等）：
// 结束原因本身不许续写或只许有限几轮时按结束原因走判定表，错误不能把它变成断点续写（最多 ANTI_TRUNCATION_MAX_ROUNDS 轮），只交给生成服务处理账号状态（体面结束时
// 随 ContinuationFailed，如实结束时挂在结束事件上，见 decodeRounds）：
//   - 读不出的结束原因任何时候都如实结束，上游拦截类原因在第一轮还没向下游交出内容时如实结束（错误不能把它变成重新生成）；
//   - 第一轮还没向下游交出内容时其余照旧（策略提示帧嫌疑按第 21 行，其他原样交回 Generate）；
//   - 第 16a 行体面结束；本轮有策略提示帧嫌疑时其余按第 21 行（上游拦截类原因除外，照第 16 行续写）；
//   - 上游拦截类原因按第 16 行断点续写，other、unspecified、工具类与 MALFORMED_RESPONSE 按各自的计数（各 1 轮），错误不可续写（流尾 4xx、
//     504、本服务的总时长上限等）时不在同一账号上再发救援轮，按错误体面结束。
//
// 完成帧 stop 不在这里（ok 为假，按错误判定）：回答已完整之后的流尾错误在解码时已按第 15 行处理（空回复、只有思考与还没交出内容时按错误
// 处理）。写到上限（max_tokens、22）之后才出错见 judgeAfterLimit
func (run *rescueRun) judgeAfterFinish(plan *longOutputPlan, outcome roundOutcome) (roundVerdict, bool) {
	reason := ""
	switch {
	case outcome.finish != nil:
		reason = outcome.finish.FinishReason
	case outcome.continuationRequired:
		reason = "continuation"
	case outcome.unreadable:
		return roundVerdict{action: actionBlocked, reason: "unspecified", stop: "结束原因读不出"}, true
	}
	switch {
	case reason == "", reason == "stop":
		return roundVerdict{}, false
	case reason == "max_tokens", reason == "continuation":
		return run.judgeAfterLimit(plan, outcome)
	case outcome.finish != nil && outcome.finish.FinishUnreadable:
		return roundVerdict{action: actionBlocked, reason: reason, stop: "结束原因读不出"}, true
	case !outcome.delivered && outcome.round == 0 && blockedFinish(reason):
		// 交出前以拦截类原因结束：与没有错误时一样照上游结束（第 16 行交出前如实），错误挂在结束事件上，不因它重新生成
		return roundVerdict{action: actionEnd}, true
	case !outcome.delivered && outcome.round == 0:
		return roundVerdict{}, false
	case outcome.policy && !unfinishedFinish(reason) && !blockedFinish(reason):
		return roundVerdict{}, false
	}
	finished := outcome
	finished.err = nil
	verdict := run.judge(plan, finished)
	if verdict.action == actionRescue {
		if stop := run.sameCause(verdict, outcome); !verdict.ladder && stop != "" {
			// 这一类每请求 1 轮已经用过：按结束原因体面结束（与没有错误时相同），错误随体面结束交给生成服务。拦截救援阶梯的轮次不经同因护栏（用完由 guard 停）
			return run.sameCauseVerdict(verdict, stop), true
		}
		if class := classifyRoundError(outcome.err); !class.continuable {
			// 错误不可续写（流尾 4xx、504、本服务的总时长上限等）：不在刚报错的账号上再发救援轮，按错误体面结束（与 judgeError 相同）；结束原因
			// 本身是官网续写中途断开（判定表第 7 行等，第 22 行）时照样记下 official_break
			graceful := run.errorGraceful(plan, class, outcome)
			for _, flag := range verdict.flags {
				if !slices.Contains(graceful.flags, flag) {
					graceful.flags = append(graceful.flags, flag)
				}
			}
			return graceful, true
		}
	}
	return verdict, true
}

// errorGraceful 为以不可续写的错误结束的一轮按 3.16 体面结束（判定表第 12、14、14a 行）：保留已写内容，触发码与原因按错误的分类，
// provider_finish_reason 为 interrupted。官网续写计划上的流尾 429、401（第 14a 行；不换号的请求体面结束）同样是官网续写中途断开，
// 附加标志 official_break（第 22 行）；续写后的输入超过账号输入上限属第 14 行，不加
func (run *rescueRun) errorGraceful(plan *longOutputPlan, class roundErrorClass, outcome roundOutcome) roundVerdict {
	inputLimit := InputTokenLimitError(outcome.err)
	stop := class.label
	if inputLimit {
		stop = "续写后的输入超过账号输入上限"
	}
	verdict := roundVerdict{action: actionGraceful, trigger: class.trigger, label: class.label, reason: ProviderReasonInterrupted, stop: stop}
	if plan.official && (class.cause == "429" || class.cause == "401") && !inputLimit {
		verdict.flags = []string{"official_break"}
	}
	return verdict
}

// judgeAfterLimit 判定写到上限（完成帧 max_tokens，官网续写为 22）之后才出错的一轮：没有错误时本来也不再延长（达到输出总上限、没有续写
// token 又不能改用模拟续写、本轮没有新的正文等，或照上游结束）的，照上游结束（判定表第 9 行如实 length，不附 ProviderReason），错误挂在结束事件上交给生成服务
// 处理账号状态（见 decodeRounds）；还要延长的照原来按错误判定（可续写的错误断点续写，流尾 4xx、504 等体面结束并处理账号状态：不在刚报
// 额度用完的账号上再发延长轮）。第一轮还没向下游交出内容、还没有可见正文（只有思考或空回复，回答谈不上写满）时同样按错误判定；策略提示帧
// 嫌疑时 judge 给出的是第 21 行的体面结束（不是照上游结束或延长），同样回到按错误判定，由 judgeError 按第 21 行结束（压住第 9 行）
func (run *rescueRun) judgeAfterLimit(plan *longOutputPlan, outcome roundOutcome) (roundVerdict, bool) {
	if !outcome.delivered && outcome.round == 0 || outcome.visible == 0 {
		return roundVerdict{}, false
	}
	finished := outcome
	finished.err = nil
	verdict := run.judge(plan, finished)
	switch {
	case verdict.action == actionEnd:
	case verdict.action == actionExtend && outcome.extendStop != "":
		verdict = extendStopVerdict(outcome.extendStop)
	default:
		return roundVerdict{}, false
	}
	return verdict, true
}

// extendStopVerdict 为写到单轮上限而不发延长轮（stop 为 decodeRounds 给出的原因）：照上游结束（判定表第 9 行如实 length，不附 ProviderReason）；
// 包裹轮连续整段丢失（wrapLostAgainStop，3.6.5 的 W3）时回复并没有写满预算，按 3.16 体面结束（max_tokens + interrupted）
func extendStopVerdict(stop string) roundVerdict {
	if stop == wrapLostAgainStop {
		return roundVerdict{action: actionGraceful, reason: ProviderReasonInterrupted, stop: stop}
	}
	return roundVerdict{action: actionEnd, stop: stop}
}

// policyVerdict 为策略提示帧嫌疑（判定表第 21 行）：不续写、不发延长轮、不核对、不重来、不换号，按 max_tokens + policy_frame 结束，
// 不受非流式失败开关影响
func (run *rescueRun) policyVerdict(reason string) roundVerdict {
	label := "策略提示帧嫌疑"
	if reason != "" {
		label += "（本轮结束原因=" + reason + "）"
	}
	return roundVerdict{
		action: actionGraceful, trigger: "policy_frame", label: label, reason: ProviderReasonPolicyFrame, exempt: true,
		stop: "本轮最后一个带内容的帧形态异常（策略提示帧嫌疑）", recordCause: "policy_frame",
	}
}

// markerVerdict 为以完成帧 stop 结束、有正文的一轮（判定表第 1、2 行）：加了结束标记而结尾缺标记（本轮没有函数调用与媒体输出，调用方已排除；官网续写的
// 前几段也没有交出过，outcome.called）时
// 发标记核对轮（每请求最多 1 次，计数在请求的同因护栏上，换号与改用其他模型共享，第 3 步的包裹核对共用），占救援轮数；本请求已核对过时按 stop
// 结束并写明“核对后仍缺标记”。不加标记、标记在结尾、还没有正文（第 3、5 行另有处理）时照上游结束。完成帧之后流尾又报错（第 15 行，按正常完成）
// 而错误不可续写（流尾 4xx、504 等）时不核对，不在刚报错的账号上再发一轮；可续写（流尾 5xx、读到一半断开）时照常核对。本请求出现过 MALFORMED_RESPONSE（交出后续写过，或交出前因它重新生成过）时不核对，按 stop 结束（安全边界：
// 交出后续写每请求最多 1 轮）
func (run *rescueRun) markerVerdict(plan *longOutputPlan, outcome roundOutcome) roundVerdict {
	finish := outcome.finish
	if !outcome.marker || outcome.markerAtEnd || outcome.visible == 0 || outcome.called || finish == nil ||
		finish.CompletedTrailer != nil && !continuableRoundError(finish.CompletedTrailer) {
		return roundVerdict{action: actionEnd}
	}
	if run.same.usedClass(sameCauseCheck) {
		return roundVerdict{action: actionEnd, stop: markerStillMissingStop}
	}
	if run.same.usedClass(sameCauseMalformed) || run.malformedRegenerated {
		// 安全边界：MALFORMED_RESPONSE 交出后每请求最多续写 1 轮（交出前已因它重新生成过的同样算出现过），之后不再为缺标记多发一轮
		return roundVerdict{action: actionEnd, stop: markerAfterMalformedStop}
	}
	// 结尾的代码块或自定义标签没闭合、本请求还没发过结尾核对时，这一轮换成结尾核对（P1 合并，docs/anti-truncation.md 3.5.5：结构提示加标记句，
	// 一轮顶两轮，标志 tail_merged），失败语义与标记核对相同（照常经 guard）
	verdict := roundVerdict{action: actionRescue, kind: rescueMarker, trigger: "marker", label: "缺结束标记", reason: ProviderReasonInterrupted}
	return run.rescueVerdict(plan, run.mergeShape(verdict, outcome.shapeCand))
}

// thoughtVerdict 为只交出了思考、没有正文就结束（判定表第 3 行）：思考耗尽重发，每请求 1 次。救不回时的真实原因：other、unspecified 为原结束原因，
// stop、max_tokens 按断流类写 interrupted（provider_finish_reason 只用 docs/anti-truncation.md 3.15 列出的取值）
func (run *rescueRun) thoughtVerdict(plan *longOutputPlan, reason string) roundVerdict {
	provider := ProviderReasonInterrupted
	if reason == "other" || reason == "unspecified" {
		provider = reason
	}
	// 每请求 1 次由同因护栏检查（见 sameCause）
	return run.rescueVerdict(plan, roundVerdict{
		action: actionRescue, kind: rescueThought, trigger: "thought_only", label: "只有思考（" + reason + "，正文为空）", reason: provider,
		plain: true,
	})
}

// extendVerdict 为以 max_tokens（官网续写为 22）结束的一轮：写到单轮上限、总上限还没到时发延长轮（模拟续写的总上限、轮数、本轮有没有
// 新的正文等条件由调用方核对，见 decodeRounds）
func (run *rescueRun) extendVerdict(plan *longOutputPlan, outcome roundOutcome) roundVerdict {
	if plan.official && !outcome.continuationRequired {
		// 官网续写：上游没有要求下一轮（终止原因 22，或带续写 token 的 max_tokens）时照上游结束
		return roundVerdict{action: actionEnd}
	}
	return roundVerdict{action: actionExtend, trigger: "extend", label: "写到单轮上限"}
}

// rescueVerdict 按计划修正救援的判定：官网续写计划要发救援轮（中途断开，判定表第 22 行）时记 recovery 标志 official_break，救援轮由续写循环
// 改用模拟续写发送（第 6 步，见 continuation.go 的 afterOfficialBreak 与 docs/anti-truncation.md 3.11）；核对轮同样改用模拟续写，但那一段已以 stop
// 写完、没有断开，不记；结构化输出的“只体面结束”计划不发救援轮，
// 按 3.16 体面结束（官网续写计划原本允许结构化输出，中途断开后改成模拟续写同样救不了：第二轮会从头再出一个 JSON）
func (run *rescueRun) rescueVerdict(plan *longOutputPlan, verdict roundVerdict) roundVerdict {
	if plan.official && verdict.kind != rescueMarker && verdict.kind != rescueShape {
		verdict.flags = append(slices.Clone(verdict.flags), "official_break")
	}
	if plan.structured {
		verdict.action, verdict.stop = actionGraceful, "结构化输出"
	}
	return verdict
}

// guard 检查发救援轮之前的护栏（docs/anti-truncation.md 3.4，按方案的先后）：救援轮数用完（写出明显进展的救援轮已退还名额，合计不超过
// rescueHardCap）、拦截救援阶梯用完（超过最高级，3.14.6）、无进展、同因重复（3.14.2，见 sameCause）、同一位置反复断、剩余输出额度不足、过载收紧。
// 任何一条触发都改为体面结束并写明原因（同因重复与阶梯用完另记 recovery 标志 same_cause）。
// 例外：标记核对轮只回了标记时核对通过，按 stop 结束，不算无进展；有官网续写能力的模型上核对轮被上游拦截时就此结束（核对只是问一句写完没有，不是
// 接着写被拦的内容，不进阶梯、不重发）；救援轮因传输失败没写出正文、可以原样再发时（emptyRetry）不算无进展与同一位置反复断；拦截救援阶梯的轮次不受
// 无进展、同因重复、同一位置反复断限制（每一级的输入都不同，V=0 的再次拦截正是要换写法的时候）。remaining 为本请求剩余的输出额度（总上限减去
// 已计入的输出；还没有正文、从头写时为整个总上限）
func (run *rescueRun) guard(ctx context.Context, verdict roundVerdict, outcome roundOutcome, remaining int64) roundVerdict {
	if outcome.checkRound && outcome.markerAtEnd && !outcome.progress && !outcome.tools {
		// 无进展的例外：标记核对轮只回了标记（去掉后没有正文）是核对通过，按 stop 结束，不算无进展，也不再发下一轮（docs/anti-truncation.md 3.4、3.5.3）
		return roundVerdict{action: actionEnd, stop: markerCheckPassedStop, checkPassed: true}
	}
	if outcome.continued && outcome.checkRound && blockedBreak(verdict.breakKind) {
		return stopVerdict(verdict, checkBlockedStop)
	}
	if stop := run.budgetStop(); stop != "" {
		return stopVerdict(verdict, stop)
	}
	if verdict.ladder && verdict.rung > run.ladderTop() {
		return run.sameCauseVerdict(verdict, fmt.Sprintf(ladderExhaustedStop, verdict.blockReason, verdict.rung))
	}
	// 包裹降级的那一轮（W8 第 2 次、发一段就停或包裹轮静默断流连续第 2 次）只放行这一次：不受无进展、同因重复、同一位置反复断限制（W8 第 2 次常常
	// 整段丢失、V 为空；发一段就停的一段常常不到 64 字节或只是重发已送达的段；静默断流的这一轮常常只写出不到 64 字节）；拦截救援阶梯的轮次同样不受
	// 这三条限制（次数由阶梯的最高级管）；剩余额度与过载照常
	exempt := verdict.degrade || verdict.ladder
	if !exempt && !verdict.retryBlocked && verdict.kind != rescueThought && run.prevRescue && !outcome.progress && !outcome.tools {
		if !run.emptyRetry(verdict, outcome) {
			return stopVerdict(verdict, "无进展（救援轮没有新的正文）")
		}
		verdict.retryEmpty = true
	}
	if stop := run.sameCause(verdict, outcome); !exempt && stop != "" {
		return run.sameCauseVerdict(verdict, stop)
	}
	switch {
	case !exempt && !verdict.retryEmpty && verdict.kind != rescueThought && run.prevRescue && outcome.roundText < rescueSamePlaceBytes &&
		run.prevTrigger == verdict.trigger && !verdict.switchAccount:
		// 救援换号（第 7 步）不算“同一位置反复断”：429/401 是账号的问题、与断在哪里无关，每次都换到新账号；次数由每请求 2 次的换号上限管
		return stopVerdict(verdict, fmt.Sprintf("同一位置反复断（救援轮新增 %d 字节又以同一原因结束）", outcome.roundText))
	case (verdict.kind != rescueThought || !verdict.plain) && remaining < rescueMinBudget:
		// 思考耗尽重发（不带模型轮，第一轮作废）不受这一条限制；包裹在已有正文之后的思考耗尽重发（回到上一批的回执）照常
		return stopVerdict(verdict, fmt.Sprintf("剩余输出额度不足 %d", rescueMinBudget))
	case ModelOverloadFailure(outcome.err) && overloadDeniesResend(ctx):
		return stopVerdict(verdict, "过载收紧中不在同账号重发")
	}
	return verdict
}

// emptyRetry 判断没写出正文的救援轮可以把同一轮原样再发（docs/anti-truncation.md 3.4 的“无进展”）：因传输失败结束——断流（含流尾 5xx）、上游静默、
// 浏览器无回应——连续不超过 rescueEmptyRetries 次。不再发的：流尾 504、首事件后空闲期限、4xx、换号与上游拦截；同一类断流（breakKind，触发码分不开
// 断流与 5xx）连续第 2 次、浏览器无回应已续写过；这一轮交出过空白、代码执行或包裹的批次（再发时请求已经不同）；本请求出现过 MALFORMED_RESPONSE
// （与 markerVerdict 相同的安全边界）。纯函数，次数在决定发这一轮时记（见 decodeRounds）
func (run *rescueRun) emptyRetry(verdict roundVerdict, outcome roundOutcome) bool {
	switch verdict.trigger {
	case "interrupted", "quiet", "stall":
	default:
		return false
	}
	return verdict.kind == rescueBreak && !blockedBreak(verdict.breakKind) && !verdict.switchAccount && !refusedUnread(outcome.err) &&
		run.prevRescue && outcome.roundText == 0 && !outcome.recorded && run.sameCause(verdict, outcome) == "" &&
		!run.same.usedClass(sameCauseMalformed) && !run.malformedRegenerated && run.emptyRetries < rescueEmptyRetries
}

// markerCheckPassedStop 为核对轮只回了标记、之后断流或异常结束时按核对通过结束的原因（见 guard）
const markerCheckPassedStop = "标记核对通过"

// 有官网续写能力的模型上核对没问成时的停止原因：checkBlockedStop 为核对轮被上游拦截（见 guard），checkFailedStop 为标记核对（含 P1）没问成、核对前的
// stop 仍然成立（%s 为没问成的原因，见 checkEnding），checkUnsentReason 为其中要发的核对没有发出（%s 为护栏的停止原因，见 checkUnsent）
const (
	checkBlockedStop  = "核对轮被上游拦截，不再续写"
	checkFailedStop   = "标记核对轮%s，按核对前的 stop 结束"
	checkUnsentReason = "没有发出：%s"
)

// blockedBefore 判断本请求之前有一轮被内容类原因拦截过：触发码（含救援轮的请求被 promptFeedback 拦截的 prompt_<原因>），或交出前被拦截、由 Generate
// 降低思考重新生成过（没有触发码，记在同因护栏上）。看触发码而不看 blockSeen：ANTI_TRUNCATION_BLOCK_RETRIES=0 时没有阶梯，同样要认得出
func (run *rescueRun) blockedBefore() bool {
	return run.same.blockRegeneratedBefore() ||
		slices.ContainsFunc(run.triggers, func(trigger string) bool { return ladderReason(strings.TrimPrefix(trigger, "prompt_")) })
}

// checkClosed 判断结尾核对轮已经收住了结构、没写别的（added 为这一轮放行的正文）：新正文只有闭合写法，之后没有要点名的结构还开着
func (run *rescueRun) checkClosed(outcome roundOutcome, added string) bool {
	return outcome.shapeRound && outcome.shapeCand == nil && visibleProgress(added) && replytail.ClosersOnly(added, run.shapeBefore)
}

// checkStands 判断标记核对没问成时核对前的 stop 仍然成立（docs/anti-truncation.md 3.5.3、3.5.5）：标记核对轮没写出正文、本请求之前没有被内容拦截过；
// 与结尾核对合并的（P1）已经收住了结构。其余——写了别的又没写完、结构还开着、之前已被拦截过——不能说成写完了
func (run *rescueRun) checkStands(outcome roundOutcome, added string) bool {
	if outcome.shapeRound {
		return run.checkClosed(outcome, added)
	}
	return !outcome.progress && !run.blockedBefore()
}

// checkEnding 给出有官网续写能力的模型上核对没问成（被上游拦截，或因断流、出错等失败而不再续写）时怎样结束，其他判定原样返回（docs/anti-truncation.md
// 3.5.3、3.5.5）。写完之后的结尾核对（P2）按核对前的 stop 结束的情形已由 shapeAfter 判定，到这里的都不成立；added 为这一轮放行的正文：
//   - 标记核对（含 P1）而核对前的 stop 仍然成立（checkStands）：照核对前的 stop 结束，记 check_failed；这一轮的错误与 checkPassed 一样挂在结束事件上，
//     冷却与登录复核照常；
//   - 其余按没写完体面结束。读不出的结束原因同样如此，不把核对轮的结束原因当成整条回复的；
//   - 都不受失败方式开关影响：不能因为多问了一句，把已写的回复变成错误。
//
// 写到上限而没有写出正文（只有思考）同样算没问成；写出了别的正文才写满的，照上游的 max_tokens 结束。只回了标记之后才写到上限或出错的是已经回答了，算核对
// 通过（与 guard 的例外相同）
func (run *rescueRun) checkEnding(verdict roundVerdict, outcome roundOutcome, added string) roundVerdict {
	switch {
	case verdict.action == actionGraceful:
	case verdict.action == actionBlocked:
		verdict = roundVerdict{action: actionGraceful, reason: ProviderReasonInterrupted, stop: verdict.stop, recordCause: verdict.recordCause}
	case verdict.action == actionEnd && outcome.extendStop != "" && verdict.stop == outcome.extendStop &&
		(!outcome.progress || run.checkStands(outcome, added)):
		verdict = roundVerdict{action: actionGraceful, reason: ProviderReasonInterrupted, stop: verdict.stop}
	default:
		return verdict
	}
	if outcome.markerAtEnd && !outcome.progress && !outcome.tools && !outcome.policy {
		return roundVerdict{action: actionEnd, stop: markerCheckPassedStop, checkPassed: true}
	}
	if !outcome.policy && run.checkStands(outcome, added) {
		reason := shapeFailReason(outcome, outcome.roundText)
		if verdict.recordCause == "rewrite" {
			reason = "从头重写，已丢弃"
		}
		return roundVerdict{
			action: actionEnd, checkPassed: true, noteStop: true, stop: fmt.Sprintf(checkFailedStop, reason), recordCause: verdict.recordCause,
			flags: []string{"check_failed"},
		}
	}
	verdict.exempt = true
	return verdict
}

// checkUnsent 给出有官网续写能力的模型上要发的标记核对（含 P1）没有发出（被护栏或 64 轮检查拦下）时怎样结束，verdict 为拦下之后的体面结束。与发出而没问成
// 同一规则（见 checkEnding）：没有结构开着、本请求之前没有被内容拦截过时，照这一轮的 stop 结束，记 check_failed，触发码不记（没有发出）；其余按没写完结束，
// 不受失败方式开关影响
func (run *rescueRun) checkUnsent(verdict roundVerdict) roundVerdict {
	if verdict.kind == rescueMarker && !run.blockedBefore() {
		return roundVerdict{
			action: actionEnd, noteStop: true, stop: fmt.Sprintf(checkFailedStop, fmt.Sprintf(checkUnsentReason, verdict.stop)), flags: []string{"check_failed"},
		}
	}
	verdict.exempt = true
	return verdict
}

// stopVerdict 把救援的判定改为体面结束，stop 为写进日志的原因
func stopVerdict(verdict roundVerdict, stop string) roundVerdict {
	verdict.action, verdict.stop = actionGraceful, stop
	return verdict
}

// sameCause 返回同因护栏（docs/anti-truncation.md 3.14.2）不许发这一轮救援的原因，许发时为空串：异常结束续写的工具类、MALFORMED_RESPONSE 续写
// （交出前已因它重新生成过的为 0 轮）、浏览器无回应续写、流尾 504 续写、思考耗尽重发每请求各 1 轮；other/unspecified 与同一类断流在这一轮
// 没有明显进展（新增正文不到 rescueProgressBytes）时连续第 2 次就停；同一上游拦截原因连续 2 次就停，不看进展（只管不进拦截救援阶梯的：非内容类原因、
// 第 17 行与 ANTI_TRUNCATION_BLOCK_RETRIES=0；阶梯轮由 guard 豁免）
func (run *rescueRun) sameCause(verdict roundVerdict, outcome roundOutcome) string {
	same := run.same
	progressed := outcome.roundText >= rescueProgressBytes
	switch verdict.kind {
	case rescueAbnormal:
		if verdict.trigger == "malformed" {
			if !same.usedClass(sameCauseTool) {
				return ""
			}
			stop := "同因重复：" + verdict.reason + " ×2"
			if same.toolRescueHinted() {
				stop += "，已加工具说明"
			}
			return stop
		}
		if same.usedClass(sameCauseOther) && !progressed {
			return "同因重复：" + verdict.reason + " ×2"
		}
	case rescueMalformed:
		if same.usedClass(sameCauseMalformed) || run.malformedRegenerated {
			return "malformed_response 已续写过一次"
		}
	case rescueThought:
		if same.usedClass(sameCauseThought) {
			return "思考耗尽重发已用过一次"
		}
	case rescueBreak:
		switch {
		case verdict.stall && same.usedClass(sameCauseStall):
			return "浏览器无回应已续写过一次"
		case verdict.timeout && same.usedClass(sameCauseTimeout):
			return "流尾 504 已续写过一次"
		case same.repeatedBreak(verdict.breakKind) && (!progressed || blockedBreak(verdict.breakKind)):
			return "同因重复：" + verdict.label + " 连续 2 次"
		}
	}
	return ""
}

// sameCauseVerdict 把救援的判定改为同因重复的体面结束：记 recovery 标志 same_cause
func (run *rescueRun) sameCauseVerdict(verdict roundVerdict, stop string) roundVerdict {
	verdict = stopVerdict(verdict, stop)
	verdict.flags = append(slices.Clone(verdict.flags), "same_cause")
	return verdict
}

// overloadDeniesResend 判断挂了过载策略、而策略不允许同账号重发（收紧、刹车或试探中）
func overloadDeniesResend(ctx context.Context) bool {
	policy := OverloadPolicyFromContext(ctx)
	return policy != nil && !policy.AllowSameAccountResend()
}

// take 在发出救援轮时记下计数（每请求 1 次的各类记在请求的同因护栏上）
func (run *rescueRun) take(verdict roundVerdict) {
	run.rescues++
	switch verdict.kind {
	case rescueThought:
		run.same.take(sameCauseThought)
	case rescueMalformed:
		run.same.take(sameCauseMalformed)
	case rescueAbnormal:
		if verdict.degrade {
			// 包裹降级的那一轮：工具类那 1 轮已经用过，不再重复记
			break
		}
		if verdict.trigger == "malformed" {
			run.same.take(sameCauseTool)
		} else {
			run.same.take(sameCauseOther)
		}
	case rescueBreak:
		switch {
		case verdict.stall:
			run.same.take(sameCauseStall)
		case verdict.timeout:
			run.same.take(sameCauseTimeout)
		}
	case rescueMarker, rescueWrapCheck:
		run.same.take(sameCauseCheck)
	case rescueShape:
		// 结尾核对每请求 1 次，同时算一次核对：之后不再发标记核对或包裹核对（docs/anti-truncation.md 3.5.5）
		run.same.take(sameCauseShape)
		run.same.take(sameCauseCheck)
		run.shapeSent = true
	}
}

// visibleProgress 判断正文去掉空白后不为空
func visibleProgress(text string) bool {
	return strings.IndexFunc(text, func(r rune) bool { return !unicode.IsSpace(r) }) >= 0
}
