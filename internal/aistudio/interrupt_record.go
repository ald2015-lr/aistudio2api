package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// 中断记录（抗截断第 1 步的观测，见 docs/anti-truncation.md 3.17）：排查“续写也不断中断”的依据。
//
// 每次上游生成记一段：Playground 上每次 Generate 的第一次发送（f）、之后的重发（g：被放弃后的重新生成、改回补用户消息的重发）与
// long- 续写的后续轮次（e：第 1 步只有写到单轮上限后的延长轮；r 救援轮第 2 步起才有）。一个请求一份（生成服务在 generateWithRetry 里建、
// 挂在请求上下文上，换号的各次尝试与额度用完改用其他模型共用），请求里一次中断都没有时整列为空，避免刷屏。
// 每段写法 `<序号>.<阶段>=<原因>[,标志…]`，用 `;` 连接、最长 1 KB；只记原因码、字节数与被调用的名字（只取标识符，不取参数），
// 不记正文、思考、提示词与错误原文。Build 通道第 4 步起只在抗截断范围内（建出了续写计划、经续写循环解码，见 build.go 的 sendBuild）记，
// 没有计划的 Build 请求与 Interaction 通道不记

// interruptRecordLimit 为中断记录序列化后的最大字节数
const interruptRecordLimit = 1024

// interruptNameLimit 为中断记录里被调名字、函数名的最大字符数
const interruptNameLimit = 64

// InterruptRecord 为一个请求的中断记录。方法都 nil 安全，可以在多个 goroutine 里调用
type InterruptRecord struct {
	mu sync.Mutex
	// flags 为请求形态标志（见 RequestFlags，逗号分隔），写进“中断记录”日志行
	flags    string
	segments []interruptSegment
	// publish 在每次追加一段之后以序列化结果调用（生成服务写进访问日志）；可以为 nil
	publish func(string)
	// publishFlags 在请求形态标志补上一项之后以新的标志调用（生成服务写进访问日志的 req_flags）；可以为 nil
	publishFlags func(string)
}

// NewInterruptRecord 创建一个请求的中断记录：flags 为请求形态标志（逗号分隔），publish 在每次追加一段之后以序列化结果调用（可以为 nil）
func NewInterruptRecord(flags string, publish func(string)) *InterruptRecord {
	return &InterruptRecord{flags: flags, publish: publish}
}

type interruptRecordKey struct{}

// ContextWithInterruptRecord 把请求的中断记录挂到 context 上（record 为 nil 时原样返回）
func ContextWithInterruptRecord(ctx context.Context, record *InterruptRecord) context.Context {
	if record == nil {
		return ctx
	}
	return context.WithValue(ctx, interruptRecordKey{}, record)
}

// interruptRecordFrom 返回 context 上的中断记录，没有时为 nil
func interruptRecordFrom(ctx context.Context) *InterruptRecord {
	record, _ := ctx.Value(interruptRecordKey{}).(*InterruptRecord)
	return record
}

// add 追加一段，返回它的序号（从 1 计）
func (record *InterruptRecord) add(segment interruptSegment) int {
	if record == nil {
		return 0
	}
	record.mu.Lock()
	record.segments = append(record.segments, segment)
	sequence := len(record.segments)
	text := record.encodeLocked()
	publish := record.publish
	record.mu.Unlock()
	if publish != nil {
		publish(text)
	}
	return sequence
}

// setDelivered 改第 sequence 段（从 1 计）的“已交出”，再以新的序列化结果调用 publish（见 generationTrail.undeliverPending、deliverPending）
func (record *InterruptRecord) setDelivered(sequence int, delivered bool) {
	if record == nil || sequence <= 0 {
		return
	}
	record.mu.Lock()
	if sequence > len(record.segments) {
		record.mu.Unlock()
		return
	}
	record.segments[sequence-1].delivered = delivered
	text := record.encodeLocked()
	publish := record.publish
	record.mu.Unlock()
	if publish != nil {
		publish(text)
	}
}

// OnFlags 登记请求形态标志补上一项（第 3 步起 Generate 决定用工具包裹时补 wrap，见 addFlag）之后的接收方（生成服务写进访问日志）
func (record *InterruptRecord) OnFlags(publish func(string)) {
	if record == nil {
		return
	}
	record.mu.Lock()
	record.publishFlags = publish
	record.mu.Unlock()
}

// addFlag 给请求形态标志补上一项（已有时不变），按 RequestFlags 的顺序插入，再以新的标志调用 publishFlags
func (record *InterruptRecord) addFlag(flag string) {
	if record == nil || flag == "" {
		return
	}
	record.mu.Lock()
	flags, changed := insertRequestFlag(record.flags, flag)
	record.flags = flags
	publish := record.publishFlags
	record.mu.Unlock()
	if changed && publish != nil {
		publish(flags)
	}
}

// hasFlag 判断请求形态标志里有 flag。nil 安全
func (record *InterruptRecord) hasFlag(flag string) bool {
	if record == nil || flag == "" {
		return false
	}
	record.mu.Lock()
	defer record.mu.Unlock()
	return slices.Contains(strings.Split(record.flags, ","), flag)
}

// requestFlags 返回请求形态标志，没有时为“无”
func (record *InterruptRecord) requestFlags() string {
	if record == nil || record.flags == "" {
		return "无"
	}
	return record.flags
}

// String 返回中断记录的序列化结果：一次中断都没有时为空串；超过 1 KB 时只保留前面放得下的段，末尾为 ";…"
func (record *InterruptRecord) String() string {
	if record == nil {
		return ""
	}
	record.mu.Lock()
	defer record.mu.Unlock()
	return record.encodeLocked()
}

func (record *InterruptRecord) encodeLocked() string {
	interrupted := false
	for index := range record.segments {
		interrupted = interrupted || record.segments[index].interrupted()
	}
	if !interrupted {
		return ""
	}
	const ellipsis = ";…"
	var text strings.Builder
	for index := range record.segments {
		item := record.segments[index].encode(index + 1)
		separator := 0
		if text.Len() > 0 {
			separator = 1
		}
		if text.Len()+separator+len(item) > interruptRecordLimit || index < len(record.segments)-1 &&
			text.Len()+separator+len(item)+len(ellipsis) > interruptRecordLimit {
			// 放不下这一段（不是最后一段时还要留出省略号的位置）：省略之后各段
			if text.Len()+len(ellipsis) <= interruptRecordLimit {
				text.WriteString(ellipsis)
			}
			break
		}
		if separator > 0 {
			text.WriteByte(';')
		}
		text.WriteString(item)
	}
	return text.String()
}

// interruptSegment 为一次上游生成的记录
type interruptSegment struct {
	// stage 为阶段：f 第一轮、g 重发（被放弃后的重新生成、改回补用户消息的重发）、r 救援轮、e 延长轮
	stage byte
	// cause 为原因：结束原因名（stop、unexpected_tool_call 等）或断流分类（见 generationCause）；code 为结束原因编号，没有时为 -1
	cause string
	code  int64
	// delivered 为到这次生成结束时已向下游交出过内容（判定表 3.4 的 D：Generate 放行给下游的事件，toolGuard 扣住的事件、停止序列暂存的
	// 正文不算），首轮交出正文后断流也为真
	delivered bool
	// textBytes、thoughtBytes 为这次生成的正文与思考字节数
	textBytes, thoughtBytes int
	// call 为结束说明里被调用的名字（只取标识符）；callLength 为包裹轮被改写的结束说明的原字数（包裹轮只记名字与长度，不截取原文：final 的参数
	// 就是回复正文，docs/anti-truncation.md 3.17 第 13 条），其他情况为 0
	call       string
	callLength int
	// functions 为这次生成的函数调用名（去重，最多 3 个），functionParts 为函数调用 Part 数；ghost 为第一个没有声明的函数名
	functions     []string
	functionParts int
	ghost         string
	// executed 为有代码执行片段，media 为有媒体输出
	executed, media bool
	// hint 为这次发送加了抗截断的工具说明（类型，见 toolHintKind），没有时为空
	hint string
	// rung 为这次发送按上游内容拦截救援阶梯第几级发出（2–4，写 bp<k>；docs/anti-truncation.md 3.14.6），不是换写法的阶梯轮时为 0
	rung int
	// rolledBack 为这次生成被内容拦截、判定按阶梯续写时丢掉的未交出残句字节数（写 rb<N>；尾部扣住，3.9.1），没有丢掉时为 0
	rolledBack int
	// sameClass 为抗截断范围内这次生成的同因类别（见 sameCauseClass；范围外恒为空），streak 为写下一步时这一类连续出现的次数
	// （同因护栏按发生顺序计，交出前的各次发送与交出后的各轮都算），只写进“中断记录”日志行，不进序列化结果
	sameClass string
	streak    int
	// shapeSeen 为这次生成有带内容（有正文）的帧，shapeAnomalous 为最后一个带内容的帧形态异常，shapeSummary 为它的形态摘要
	shapeSeen, shapeAnomalous bool
	shapeSummary              string
	elapsed                   time.Duration
	// credential 为这次生成按官网续写编码时中间帧（没有结束原因的帧）有没有带过续写凭证（“无”，或“有（第 N 帧）”，只记有无与帧序号、不记内容；
	// 官网续写中途断开时据此研究以后能否带最近的凭证重发，docs/anti-truncation.md 3.11.2）。不是官网续写编码时为空：只写进“中断记录”日志行，
	// 不进序列化结果
	credential string
}

// normalEndings 为不算中断的结束：正常结束、写到上限、官网续写要求下一轮、命中停止序列、请求被取消（客户端断开或管理端取消）
var normalEndings = map[string]bool{"stop": true, "max_tokens": true, "continuation": true, "stop_sequence": true, "canceled": true}

// interrupted 判断这次生成算中断：不是正常结束；或以 stop、max_tokens 结束却没有任何正文、调用、代码执行与媒体（空回复、只有思考）；
// 或最后一个带内容的帧形态异常；或调用了没有声明的函数
func (segment *interruptSegment) interrupted() bool {
	if !normalEndings[segment.cause] || segment.shapeAnomalous || segment.ghost != "" {
		return true
	}
	content := segment.textBytes > 0 || segment.functionParts > 0 || segment.executed || segment.media
	return !content && (segment.cause == "stop" || segment.cause == "max_tokens")
}

// encode 返回这一段的写法 `<序号>.<阶段>=<原因>[,标志…]`
func (segment *interruptSegment) encode(sequence int) string {
	fields := []string{fmt.Sprintf("%d.%c=%s", sequence, segment.stage, segment.cause)}
	if segment.delivered {
		fields = append(fields, "d")
	}
	fields = append(fields, fmt.Sprintf("v%d", segment.textBytes), fmt.Sprintf("t%d", segment.thoughtBytes))
	if segment.call != "" {
		fields = append(fields, "call:"+segment.call)
	}
	for _, name := range segment.functions {
		fields = append(fields, "fc:"+name)
	}
	if segment.ghost != "" {
		fields = append(fields, "ghost")
	}
	if segment.executed {
		fields = append(fields, "code")
	}
	if segment.hint != "" {
		fields = append(fields, "hint")
	}
	if segment.rung >= 2 {
		fields = append(fields, fmt.Sprintf("bp%d", segment.rung))
	}
	if segment.rolledBack > 0 {
		fields = append(fields, fmt.Sprintf("rb%d", segment.rolledBack))
	}
	if segment.shapeAnomalous {
		fields = append(fields, "shape")
	}
	return strings.Join(fields, ",")
}

// stageLabel 返回阶段的中文名
func (segment *interruptSegment) stageLabel() string {
	switch segment.stage {
	case 'f':
		return "首轮"
	case 'g':
		return "重新生成"
	case 'r':
		return "救援轮"
	case 'e':
		return "延长轮"
	}
	return string(segment.stage)
}

// breakCauses 为读流中断（流结束前断开）的分类与写进日志的名称：这几种的“断流前最后一帧”附在日志行末尾
var breakCauses = map[string]string{
	"no_finish_frame":      "流结束前没有完成帧",
	"eof_between_frames":   "帧间 EOF（上游干净收流）",
	"eof_mid_frame":        "帧中途 EOF",
	"page_read_error":      "页面读流报错",
	"browser_disconnected": "浏览器连接断开",
	"browser_stall":        "浏览器无回应",
	"browser_error":        "浏览器取数出错",
	"conn_reset":           "连接重置",
	"read_error":           "读流出错",
}

// causeLabel 返回原因写进日志的写法：结束原因带编号（如 unexpected_tool_call(12)），断流与错误写中文名称
func (segment *interruptSegment) causeLabel() string {
	if label, ok := breakCauses[segment.cause]; ok {
		return label
	}
	switch cause := segment.cause; {
	case cause == "trailer_504":
		return "流尾 HTTP 504"
	case strings.HasPrefix(cause, "trailer_5xx:"), strings.HasPrefix(cause, "trailer_4xx:"):
		return "流尾 HTTP " + cause[strings.IndexByte(cause, ':')+1:]
	case cause == "429", cause == "401":
		return "流尾 HTTP " + cause
	case cause == "deadline":
		return "本服务期限到期"
	case cause == "idle":
		return "本服务首事件后空闲期限到期"
	case cause == "quiet":
		return "正文开始后上游静默"
	case cause == "policy_frame":
		return "策略提示帧嫌疑"
	case cause == "rewrite":
		return "续写轮从头重写"
	case cause == "canceled":
		return "请求已取消"
	case cause == "protocol":
		return "协议解析错误"
	case cause == "tool_contract":
		return "工具约束未满足"
	case cause == "error":
		return "其他错误"
	case strings.HasPrefix(cause, "prompt_"):
		return "输入被拦截（" + strings.TrimPrefix(cause, "prompt_") + "）"
	}
	if segment.code >= 0 {
		return fmt.Sprintf("%s(%d)", segment.cause, segment.code)
	}
	return segment.cause
}

// logLine 返回“中断记录”日志行（WARN）。例：
// "中断记录 | 第 1 次 | 阶段=首轮 | 原因=unexpected_tool_call(12) | 已交出=否 | 本次正文=0 字节 | 本次思考=812 字节 | 工具调用片段=无 |
// 函数调用 Part=0 | 帧形态=正常 | 请求标志=no_tools,ask_search | 耗时=9.2s | 下一步=同账号重新生成（输入=已换随机后缀）"。
// 抗截断范围内这次加了工具说明时带“说明=<类型>”，同一类原因连续出现 2 次起带“同因连续=N”（范围外两项都不写）；这次按官网续写编码时带
// “中间帧续写凭证=无”或“中间帧续写凭证=有（第 N 帧）”（只记有无与帧序号）。
// 读流中断时末尾另附“断流前最后一帧”的形态摘要；不含正文、思考、提示词与错误原文
func (segment *interruptSegment) logLine(sequence int, flags string, next string) string {
	delivered := "否"
	if segment.delivered {
		delivered = "是"
	}
	call := "无"
	if segment.call != "" {
		call = "结束说明里的调用 " + segment.call
		if segment.callLength > 0 {
			call += fmt.Sprintf("（结束说明共 %d 字）", segment.callLength)
		}
	}
	fields := []string{
		"中断记录", fmt.Sprintf("第 %d 次", sequence), "阶段=" + segment.stageLabel(), "原因=" + segment.causeLabel(),
		"已交出=" + delivered, fmt.Sprintf("本次正文=%d 字节", segment.textBytes), fmt.Sprintf("本次思考=%d 字节", segment.thoughtBytes),
		"工具调用片段=" + call, fmt.Sprintf("函数调用 Part=%d", segment.functionParts),
	}
	if segment.ghost != "" {
		fields = append(fields, "未声明的函数调用="+segment.ghost)
	}
	if segment.hint != "" {
		fields = append(fields, "说明="+segment.hint)
	}
	if segment.streak >= 2 {
		fields = append(fields, fmt.Sprintf("同因连续=%d", segment.streak))
	}
	if segment.credential != "" {
		fields = append(fields, "中间帧续写凭证="+segment.credential)
	}
	shape := "无"
	switch {
	case segment.shapeAnomalous:
		shape = "异常"
	case segment.shapeSeen:
		shape = "正常"
	}
	if next == "" {
		next = "-"
	}
	fields = append(fields, "帧形态="+shape, "请求标志="+flags, "耗时="+segment.elapsed.Round(100*time.Millisecond).String(), "下一步="+next)
	if _, ok := breakCauses[segment.cause]; ok && segment.shapeSummary != "" {
		fields = append(fields, segment.shapeSummary)
	}
	return strings.Join(fields, " | ")
}

// finishCallPattern 匹配结束说明里被调用的名字：`print(` 之后、`(` 之前的标识符（如 MALFORMED_FUNCTION_CALL 的说明
// “Malformed function call: print(default_api.google_search(query=...))”）
var finishCallPattern = regexp.MustCompile(`print\(\s*([A-Za-z_][A-Za-z0-9_.]*)\s*\(`)

// finishCallName 返回结束说明里被调用的名字（只取标识符，最长 64 字符，不取参数），没有时为空串
func finishCallName(message string) string {
	match := finishCallPattern.FindStringSubmatch(message)
	if match == nil {
		return ""
	}
	return truncateName(match[1])
}

// truncateName 把名字截到 interruptNameLimit 个字符
func truncateName(name string) string {
	if runes := []rune(name); len(runes) > interruptNameLimit {
		return string(runes[:interruptNameLimit])
	}
	return name
}

// recordName 把函数名整理成中断记录里的写法：只保留字母、数字与 _.:-（其余换成 _，免得与分隔符混淆），最长 64 字符
func recordName(name string) string {
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '.', r == ':', r == '-':
			return r
		}
		return '_'
	}, name)
	return truncateName(cleaned)
}

// generationCause 返回一次生成的原因与结束原因编号（没有编号时为 -1）：解码没有出错时为结束原因；否则按错误分类（断流的几种、流尾错误、
// 本服务期限、请求取消、输入被拦截等）。ctx 为这次生成的上下文：它已经结束时按本服务结束（期限到期）或请求取消算，不看读出的错误。
// 结束原因读不出、由 flushPendingFinish 补成的 unspecified 不带编号：那个 0 不是上游给的（可能是没有识别的拦截原因，方案 3.4）
func generationCause(ctx context.Context, err error, decoder roundDecoder, finish *Event) (string, int64) {
	if err == nil {
		var state roundFinishState
		if decoder != nil {
			state = decoder.finishState()
		}
		reason := ""
		switch {
		case finish != nil:
			reason = finish.FinishReason
		case decoder != nil && state.continuationRequired:
			reason = decodeFinishReason(state.code)
		default:
			return "stop", -1
		}
		if decoder != nil && !state.padded && state.code >= 0 && decodeFinishReason(state.code) == reason {
			return reason, state.code
		}
		return reason, -1
	}
	var interrupted *ContinuationInterruptedError
	switch {
	case errors.Is(err, errStopSequenceMatched):
		return "stop_sequence", -1
	case errors.As(err, &interrupted):
		return roundDeadlineCause(interrupted), -1
	case ctx.Err() != nil:
		// 本服务的期限（首事件后空闲期限、总时长上限等，请求上下文以 DeadlineExceeded 结束）与续写某一轮被本服务结束算期限到期
		// （首事件后空闲期限与上游静默另记 idle、quiet）；客户端断开、管理端取消算请求已取消（不算中断）
		if cause := context.Cause(ctx); errors.As(cause, &interrupted) {
			return roundDeadlineCause(interrupted), -1
		} else if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(cause, context.DeadlineExceeded) {
			return "deadline", -1
		}
		return "canceled", -1
	}
	var violation *ToolContractError
	var feedback *PromptFeedbackError
	var rpcError *RPCError
	var evidence *ProtocolEvidenceError
	var unaryRead *buildUnaryReadError
	switch {
	case errors.As(err, &violation):
		return "tool_contract", -1
	case errors.As(err, &feedback):
		return "prompt_" + recordName(feedback.Reason), -1
	case errors.As(err, &rpcError):
		switch status := rpcError.StatusCode; {
		case status == 504:
			return "trailer_504", -1
		case status == 429, status == 401:
			return fmt.Sprint(status), -1
		case status >= 500:
			return fmt.Sprintf("trailer_5xx:%d", status), -1
		default:
			return fmt.Sprintf("trailer_4xx:%d", status), -1
		}
	case errors.Is(err, errMissingFinishFrame):
		return "no_finish_frame", -1
	case errors.As(err, &unaryRead):
		// Build 单次代理调用读响应体出错：按原错误分类（与流式的读流出错同一口径）
		return readFailureCause(unaryRead.Err), -1
	case errors.As(err, &evidence) && evidence.Err != nil:
		if evidence.Err == io.EOF {
			if evidence.betweenFrames {
				return "eof_between_frames", -1
			}
			return "eof_mid_frame", -1
		}
		return readFailureCause(evidence.Err), -1
	case errors.As(err, &evidence):
		return "protocol", -1
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "eof_mid_frame", -1
	}
	return "error", -1
}

// roundDeadlineCause 返回续写某一轮被本服务结束时的原因码：首事件后空闲期限为 idle、上游静默为 quiet（按 RoundDeadlineError 的阶段，
// 不比对文字），总时长与绝对总时长上限等为 deadline
func roundDeadlineCause(interrupted *ContinuationInterruptedError) string {
	var deadline *RoundDeadlineError
	if errors.As(interrupted.Cause, &deadline) {
		switch deadline.Stage {
		case RoundDeadlineIdle:
			return "idle"
		case RoundDeadlineQuiet:
			return "quiet"
		}
	}
	return "deadline"
}

// readErrorHead 匹配页面读流报错的开头（camoufoxnative 页面状态里的 JS 错误名：TypeError、AbortError 等）
var readErrorHead = regexp.MustCompile(`^[a-z]*error\b`)

// browserFetchFailure 匹配浏览器取数本身出错（页面表达式异常、响应块编号不连续、解码或解析响应块）
var browserFetchFailure = regexp.MustCompile(`^(页面表达式异常|浏览器响应块编号不连续|解码浏览器响应块|解析浏览器响应块)`)

// readFailureCause 按读流原错误的开头分类（与 tools/diag_regen.sh 的 browser_break_kind 同一口径）：BiDi 连接已断开、页面读流报错、
// 浏览器取数出错、浏览器无回应、连接重置，都不是时为 read_error。先看第一行：Camoufox 退出时的“BiDi 连接已断开”带着最近输出，
// 里面常有 TypeError，不能按全文先匹配
func readFailureCause(err error) string {
	return failureCause(err, err.Error())
}

// sendFailureCause 按同一口径给发送阶段的错误分类：错误外面包着“发送 AI Studio GenerateContent: ”等说明，浏览器控制连接的几种按“BiDi ”开头认，
// 先去掉第一行里它前面的说明；准备 WAA proof 失败时附的页面快照是页面上的文字，不拿来分类
func sendFailureCause(err error) string {
	text := camoufoxnative.StripPageSnapshots(err.Error())
	head, _, _ := strings.Cut(text, "\n")
	if start := strings.Index(head, "BiDi "); start > 0 {
		text = text[start:]
	}
	return failureCause(err, text)
}

// failureCause 为 readFailureCause 与 sendFailureCause 共用的分类，text 为错误文字
func failureCause(err error, text string) string {
	low := strings.ToLower(strings.TrimSpace(text))
	head, _, _ := strings.Cut(low, "\n")
	bidi := strings.HasPrefix(head, "bidi ")
	switch {
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "eof_mid_frame"
	case bidi && strings.Contains(head, "连接已断开"):
		return "browser_disconnected"
	case readErrorHead.MatchString(head),
		!bidi && (strings.Contains(head, "typeerror") || strings.Contains(head, "networkerror") ||
			strings.Contains(head, "aborterror") || strings.Contains(head, "network error")):
		return "page_read_error"
	case bidi && strings.Contains(head, "失败"), browserFetchFailure.MatchString(head):
		return "browser_error"
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(low, "等待回复超时"), strings.Contains(low, "deadline exceeded"),
		strings.Contains(low, "没有回应"):
		return "browser_stall"
	case strings.Contains(low, "reset"), strings.Contains(low, "broken pipe"), strings.Contains(low, "stream error"),
		strings.Contains(low, "http2"), strings.Contains(low, "connection"), strings.Contains(low, "closed"):
		return "conn_reset"
	}
	return "read_error"
}

// generationTap 统计一次上游生成里解码出的事件（在解码器之后、交给 Generate 之前看到的，函数名为发往上游的截短名）
type generationTap struct {
	started time.Time
	stage   byte
	// declared 为发往上游的函数名（截短后的名字）；tool_choice=none 时为空（编码器一个函数都不发）
	declared                map[string]bool
	textBytes, thoughtBytes int
	functions               []string
	functionParts           int
	ghost                   string
	executed, media         bool
	// hint 为这次发送加了抗截断的工具说明（类型），没有时为空；rung 为这次发送按拦截救援阶梯第几级发出（2–4），不是时为 0；rolledBack 为被拦后
	// 丢掉的未交出残句字节数（尾部扣住），没有时为 0
	hint       string
	rung       int
	rolledBack int
	finish     *Event
	// wrapped 为这次发送用了工具包裹（final 与 default_api:final 都不算未声明）；wrapCall、wrapCallLength 为包裹轮改写前结束说明里被调用的名字与
	// 原说明的字数（结束说明在交给这里之前已改写，见 wrap.go）
	wrapped        bool
	wrapCall       string
	wrapCallLength int
}

// addRestoredText 记下包裹轮由 final 还原出的正文字节数（本次正文）
func (tap *generationTap) addRestoredText(bytes int) {
	if tap != nil {
		tap.textBytes += bytes
	}
}

// noteRung 记下这次发送按上游内容拦截救援阶梯第几级发出（中断记录写 bp<k>）
func (tap *generationTap) noteRung(rung int) {
	if tap != nil {
		tap.rung = rung
	}
}

// noteRollback 记下这次生成被内容拦截后丢掉的未交出残句字节数（中断记录写 rb<N>）
func (tap *generationTap) noteRollback(bytes int) {
	if tap != nil && bytes > 0 {
		tap.rolledBack += bytes
	}
}

// noteWrapCall 记下包裹轮改写前结束说明里被调用的名字与原说明的字数
func (tap *generationTap) noteWrapCall(call string, length int) {
	if tap != nil && length > 0 {
		tap.wrapCall, tap.wrapCallLength = call, length
	}
}

// observe 记下一个事件
func (tap *generationTap) observe(event Event) {
	if tap == nil {
		return
	}
	switch event.Kind {
	case EventText:
		tap.textBytes += len(event.Text)
	case EventReasoning:
		tap.thoughtBytes += len(event.Text)
	case EventToolCall:
		if event.ToolCall == nil {
			return
		}
		tap.functionParts++
		name := recordName(event.ToolCall.Name)
		if len(tap.functions) < 3 && !containsString(tap.functions, name) {
			tap.functions = append(tap.functions, name)
		}
		if tap.ghost == "" && !tap.declared[event.ToolCall.Name] && !(tap.wrapped && wrapFinalName(event.ToolCall.Name)) {
			tap.ghost = name
		}
	case EventExecutableCode, EventCodeExecutionResult:
		tap.executed = true
	case EventMedia:
		tap.media = true
	case EventFinish:
		finish := event
		tap.finish = &finish
	}
}

// wrap 返回先记下事件、再交给 emit 的函数
func (tap *generationTap) wrap(emit func(Event) error) func(Event) error {
	if tap == nil {
		return emit
	}
	return func(event Event) error {
		tap.observe(event)
		return emit(event)
	}
}

// containsString 判断 values 里有 value
func containsString(values []string, value string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

// generationTrail 为一次 Generate 的中断记录登记（在 Playground 的解码处与续写循环里用，Build 只在续写循环里）：每次发送与 long- 续写的每一轮
// 在解码结束时记下一段（begin、end），决定下一步之后写“中断记录”日志行（settle）。record 为请求的中断记录，没有挂时为 nil：这时不记段、不写“中断记录”，
// 帧形态的观测照常。只在 Generate 的解码 goroutine 里调用，方法都 nil 安全
type generationTrail struct {
	record *InterruptRecord
	rounds *longOutputRounds
	// sends 为本次 Generate 已开始解码的发送次数：第一次为首轮（f），之后为重发（g）
	sends int
	// pending 为解码已结束、还没写下一步的那一段（sequence 为它的序号，0 为没有记进中断记录）
	pending *interruptSegment
	// sequence 为 pending 的序号
	sequence int
}

type generationTrailKey struct{}

// contextWithGenerationTrail 把本次 Generate 的中断记录登记挂到 context 上（发送与续写各轮的上下文都从它派生）
func contextWithGenerationTrail(ctx context.Context, trail *generationTrail) context.Context {
	return context.WithValue(ctx, generationTrailKey{}, trail)
}

// generationTrailFrom 返回 context 上的中断记录登记，没有时为 nil
func generationTrailFrom(ctx context.Context) *generationTrail {
	trail, _ := ctx.Value(generationTrailKey{}).(*generationTrail)
	return trail
}

// newGenerationTrail 创建本次 Generate 的中断记录登记：record 取自 ctx（没有时为 nil），rounds 为本次 Generate 的续写记录（读已交出标记）
func newGenerationTrail(ctx context.Context, rounds *longOutputRounds) *generationTrail {
	return &generationTrail{record: interruptRecordFrom(ctx), rounds: rounds}
}

// begin 开始记一次上游生成：request 为发往上游的请求（判断函数是否声明、是否加了工具说明），started 为这次发送的开始时刻；stage 为 long- 续写后续轮次的阶段
// （e 延长轮、r 救援轮），为 0 时按本次 Generate 的发送次数取首轮（f）或重发（g）
func (trail *generationTrail) begin(request GenerateRequest, started time.Time, stage byte) *generationTap {
	if trail == nil {
		return nil
	}
	tap := &generationTap{started: started, stage: stage, hint: toolHintKind(request.toolHint), wrapped: request.wrap != nil}
	if stage == 0 {
		tap.stage = 'f'
		if trail.sends > 0 {
			tap.stage = 'g'
		}
		trail.sends++
	}
	if request.Tools.ToolConfig.Mode != "none" && len(request.Tools.Functions) > 0 {
		tap.declared = make(map[string]bool, len(request.Tools.Functions))
		for _, declaration := range request.Tools.Functions {
			tap.declared[wireFunctionName(declaration.Name)] = true
		}
	}
	return tap
}

// end 在这次生成的解码结束后调用（err 为解码的结果，ctx 为这次生成的上下文）：记下一段，等 settle 写下一步；之前还有没写下一步的段时
// 按“-”先写掉。这次不是读流中断、最后一个带内容的帧又形态异常时另写一行 INFO（“断流前最后一帧”的观测，见 frame_shape.go）。
// recordCause 不为空时取代按解码结果得出的原因（抗截断判为策略提示帧嫌疑时为 policy_frame、续写轮从头重写时为 rewrite）
func (trail *generationTrail) end(ctx context.Context, tap *generationTap, decoder roundDecoder, err error, recordCause string) {
	if trail == nil || tap == nil {
		return
	}
	trail.settle(ctx, "")
	cause, code := generationCause(ctx, err, decoder, tap.finish)
	if recordCause != "" {
		cause, code = recordCause, -1
	}
	// 已交出按这次生成结束时取（判定表 3.4 的 D）：Generate 放行事件时调 rounds.markDelivered()，扣住与暂存的不算；自动打开内置工具的观察器扣着、
	// 不兜底时随后原样放出的事件算（兜底放弃这次时由 undeliverPending 改回）
	delivered := trail.rounds.deliveredOrHeld()
	segment := interruptSegment{
		stage: tap.stage, cause: cause, code: code, delivered: delivered,
		textBytes: tap.textBytes, thoughtBytes: tap.thoughtBytes, functions: tap.functions, functionParts: tap.functionParts,
		ghost: tap.ghost, executed: tap.executed, media: tap.media, hint: tap.hint, rung: tap.rung, rolledBack: tap.rolledBack,
		elapsed: time.Since(tap.started),
	}
	if tap.finish != nil {
		segment.call = finishCallName(tap.finish.FinishMessage)
	}
	if tap.wrapCallLength > 0 {
		segment.call, segment.callLength = recordName(tap.wrapCall), tap.wrapCallLength
	}
	if decoder != nil && decoder.shapes().seen() {
		shape := decoder.shapes()
		segment.shapeSeen, segment.shapeAnomalous, segment.shapeSummary = true, shape.anomalous(), shape.summary()
	}
	if decoder != nil {
		if state := decoder.finishState(); state.official {
			// 官网续写编码的这一轮：中间帧有没有带过续写凭证（只记有无与帧序号）
			segment.credential = "无"
			if state.midToken > 0 {
				segment.credential = fmt.Sprintf("有（第 %d 帧）", state.midToken)
			}
		}
	}
	if trail.antiTruncation() {
		segment.sameClass = segment.sameCauseClass()
	}
	if _, isBreak := breakCauses[cause]; !isBreak && segment.shapeAnomalous {
		ReportRequestInfo(ctx, "帧形态异常 | 阶段="+segment.stageLabel()+" | 本轮结束="+segment.causeLabel()+" | "+segment.shapeSummary)
	}
	trail.pending, trail.sequence = &segment, trail.record.add(segment)
}

// breakShape 返回还没写下一步的那一段是读流中断时最后一个带内容的帧的形态摘要（附在“流中断”日志行末尾），其他情况为空串
func (trail *generationTrail) breakShape() string {
	if trail == nil || trail.pending == nil {
		return ""
	}
	if _, ok := breakCauses[trail.pending.cause]; !ok {
		return ""
	}
	return trail.pending.shapeSummary
}

// antiTruncation 判断本次 Generate 在抗截断范围内（建出了续写计划）
func (trail *generationTrail) antiTruncation() bool {
	return trail != nil && trail.rounds != nil && trail.rounds.antiTruncation
}

// undeliverPending 把还没写下一步的那一段改为未交出：自动打开内置工具的观察器扣着的事件在这次生成结束时按已交出记（不兜底时随后原样放出，与原来
// 相同），兜底放弃这次发送时扣住的事件不交出（docs/auto-tools.md 5.3）。没有待定的段时什么也不做
func (trail *generationTrail) undeliverPending() {
	if trail == nil || trail.pending == nil || !trail.pending.delivered {
		return
	}
	trail.pending.delivered = false
	trail.record.setDelivered(trail.sequence, false)
}

// deliverPending 把还没写下一步的那一段改为已交出：工具约束扣住的事件在这次生成结束时按未交出记，回复被客户端给出的最大输出截断、不再等调用时随后原样
// 交出（见 toolGuard.yield）。没有待定的段时什么也不做
func (trail *generationTrail) deliverPending() {
	if trail == nil || trail.pending == nil || trail.pending.delivered {
		return
	}
	trail.pending.delivered = true
	trail.record.setDelivered(trail.sequence, true)
}

// markSameCauseTool 把还没写下一步的那一段的同因类别改为工具类：结束原因不是工具类、但这一段有想调工具的迹象时（续写循环在每段结束时、
// 交出前的重新生成判为工具类原因时，只按这一段本身判断，见 toolHintFor）。范围外或没有待定的段时什么也不做
func (trail *generationTrail) markSameCauseTool() {
	if trail.antiTruncation() && trail.pending != nil {
		trail.pending.sameClass = sameCauseTool
	}
}

// sameCauseClass 返回这一段的同因类别（“中断记录”日志行的“同因连续”）：工具类结束原因与幽灵调用为工具类，上游真实给出的
// other/unspecified、malformed_response 各为一类，断流按 breakKind 分类（流尾 5xx 不分状态码），浏览器无回应单独一类；其他结束
// （正常结束、写到上限、上游拦截、读不出的结束原因、期限到期等）为空，连续计数从头算
func (segment *interruptSegment) sameCauseClass() string {
	switch cause := segment.cause; {
	case toolFinishReason(cause):
		return sameCauseTool
	case (cause == "other" || cause == "unspecified") && segment.code >= 0:
		return sameCauseOther
	case cause == "malformed_response":
		return sameCauseMalformed
	case cause == "browser_stall":
		return sameCauseStall
	case breakKind(cause) != "":
		return "break:" + breakKind(cause)
	case segment.ghost != "" && normalEndings[cause]:
		return sameCauseTool
	}
	return ""
}

// settle 写下还没写下一步的那一段的下一步：它算中断、又记进了中断记录时写一行“中断记录”（WARN）。抗截断范围内先按发生顺序把这一段的
// 同因类别记进请求的同因护栏（日志行的“同因连续”）。没有待定的段时什么也不做
func (trail *generationTrail) settle(ctx context.Context, next string) {
	if trail == nil || trail.pending == nil {
		return
	}
	segment, sequence := trail.pending, trail.sequence
	trail.pending, trail.sequence = nil, 0
	if trail.antiTruncation() {
		segment.streak = trail.rounds.same.noteStreak(segment.sameClass)
	}
	if sequence > 0 && segment.interrupted() {
		ReportRequestNote(ctx, segment.logLine(sequence, trail.record.requestFlags(), next))
	}
}
