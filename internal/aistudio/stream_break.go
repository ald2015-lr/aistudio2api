package aistudio

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// 回答已经完整之后的读流中断
//
// 上游（或浏览器取数）在回答已经完整之后才断开时，原先照样判失败：完成帧（带结束原因与用量）已经收到、只差结尾括号，或者根数组已经闭合、
// 只是 HTTP/2 流还没结束，这时读出的错误（页面 fetch 读流报错、BiDi 连接断开、浏览器无回应）或干净 EOF 让整个回答作废，
// 已交出内容的请求对外 500，账本记失败。现在这两种情形按正常完成处理，结束原因、用量与交给客户端的结束块与正常完成完全相同，
// 在该请求的管理日志写一行 WARN（streamBreakNote 开头，带方法、情形、位置与原错误摘要），诊断脚本据此统计。Playground 的这一行
// 在请求按正常完成结束时才写（见 streamBreakNotes）：被同账号重新生成放弃、或以工具约束错误结束的尝试不写：
//   - 根数组已经闭合（GenerateContent 的 ]] 已收到）之后读流出错：根数组后面只有空白、收到过完成帧（或读不出的结束原因，与干净结束一样
//     按 unspecified 结束）时按完成处理；没有完成帧时照旧交出原错误（协议位置 $: <原错误>）
//   - 完成帧已经收到（GenerateContent 帧里有能识别的结束原因，long- 续写要求下一轮的那一帧同样算；Interaction 收到最终 interaction）、
//     之后在两个值之间（两帧之间、结尾括号之前）读流出错或提前结束：按完成处理
//
// 还没向客户端交出内容就收到完成帧（空回复的 stop、内容拦截类原因、可重新生成的结束原因）、之后才读流中断的，同样与干净结束相同：
// 是否同账号重新生成按结束原因判断（regenerationReason 的 err 为 nil），不再按“流中断”原样重发（原先按流中断重新生成，最多 2 次）。
// 必须调用工具（tool_choice 为 required 或指定函数）而上游没有调用就结束的，同样按工具约束判断（toolGuard.violation 的 err 为 nil）：
// 加强工具要求重新生成，仍不满足时以 *ToolContractError 结束（对外 502），原先按“流中断”原样重发、最后报 EOF（对外 500）。
// 已交出函数调用、完成帧也已收到之后才读流中断的，同样按这里正常完成，不再经 trailingAfterCall：结束事件不带 TrailingError（不写
// “函数调用之后上游结束生成”、用量账本的 error 为空、按模型资格验证成功计），内容拦截类完成帧之后断流的 ContentPolicyFinishError
// 不带 Cause；交给客户端的内容与原先相同。trailingAfterCall 只管还没有完成帧时的断流与流尾错误。
//
// Build 通道（ProxyStreamedCall、ProxyUnaryCall，第 4 步起）对所有请求同样按正常完成，但只认完成 chunk 的结束原因为 stop、之后没有再交出内容：
// 两块之间、响应列表结尾之前、下一块或流尾读到一半读流出错或提前结束，单次调用读响应体出错而已读到完整响应，见 BuildStreamDecoder.breakAfterStop
// 与 settleBuildStreamBreak（WARN 照这里的写法，方法为 ProxyStreamedCall 或 ProxyUnaryCall，情形为“完成帧之后”）。long-、full- 的续写循环里与
// Playground 相同：完成 chunk 已经收到（不论结束原因，读不出的除外）、之后在两个值之间读流出错或提前结束，单次调用读完完整的响应之后读响应体出错，
// 都按这一轮正常完成（见 buildRoundDecoder.decodeRound 与 unaryReadFailure）。
//
// 不放宽：没有完成帧时照旧报错；流尾状态里明确的上游错误照旧返回；JSON 语法错误、形状不符照旧报错；读到一半的值（帧或流尾只收到一部分）
// 照旧报错；完成帧之后又交出了内容（帧里有正文、工具调用、来源等事件）的不按完成处理（那时回答还没有完整）。本服务自己结束了请求
// （ctx 已取消或到期）时交回原错误，按请求结束的原因记录，不写这一行

// streamBreakNote 为回答已经完整之后读流中断、按正常完成处理时写进请求日志的 WARN 开头（诊断脚本按它匹配，改动时同步 tools/diag_regen.sh）
const streamBreakNote = "回答已完整，之后读流中断，按正常完成"

// streamBreakErrorLimit 为 WARN 里原错误摘要的最大字符数
const streamBreakErrorLimit = 200

// streamBreak 记录一次按正常完成处理的读流中断
type streamBreak struct {
	method string
	// after 为回答在什么时候已经完整：根数组结束之后、完成帧之后、最终 interaction 之后
	after string
	// path 为出错的协议位置；cause 为读流的原错误（干净结束时为 io.EOF）
	path  string
	cause error
	// err 为原本要返回的错误，本服务自己结束了请求时原样交回
	err error
}

// newStreamBreak 按原本要返回的协议证据错误记下一次读流中断：位置与原错误取自错误本身
func newStreamBreak(method string, after string, err error) *streamBreak {
	brk := &streamBreak{method: method, after: after, cause: err, err: err}
	var evidence *ProtocolEvidenceError
	if errors.As(err, &evidence) {
		brk.path = evidence.Path
		if evidence.Err != nil {
			brk.cause = evidence.Err
		}
	}
	return brk
}

// note 返回写进请求日志的一行 WARN；round 为 long- 续写的第几轮（从 1 计），0 表示不是续写请求
func (brk *streamBreak) note(round int) string {
	fields := []string{streamBreakNote, "方法=" + brk.method, "情形=" + brk.after}
	if brk.path != "" {
		fields = append(fields, "位置="+brk.path)
	}
	if round > 0 {
		fields = append(fields, fmt.Sprintf("续写轮次=%d", round))
	}
	return strings.Join(append(fields, "原错误="+streamBreakSummary(brk.cause)), " | ")
}

// streamBreakSummary 把原错误整理成一行：errors.Join 的多行用“ / ”连接，竖线换成斜杠（免得与字段分隔混淆），超过 streamBreakErrorLimit
// 个字符截断
func streamBreakSummary(err error) string {
	if err == nil {
		return "-"
	}
	lines := strings.FieldsFunc(err.Error(), func(r rune) bool { return r == '\n' || r == '\r' })
	for index, line := range lines {
		lines[index] = strings.TrimSpace(line)
	}
	text := strings.ReplaceAll(strings.Join(lines, " / "), "|", "/")
	if runes := []rune(text); len(runes) > streamBreakErrorLimit {
		text = string(runes[:streamBreakErrorLimit]) + "…"
	}
	return text
}

// settleStreamBreak 在流按“回答已经完整”结束之后调用（brk 为 nil 时什么也不做）：本服务自己结束了请求（ctx 已取消或到期，读出的多半
// 就是这个原因）时交回原错误，与原来一样按请求结束的原因处理；否则返回 nil，并在该请求的管理日志写一行 WARN。round 见 streamBreak.note。
// ctx 上挂着 streamBreakNotes（Playground 的 Generate）时 WARN 先暂存，由 Generate 在请求按正常完成结束时写出（见 streamBreakNotes）；
// 没有挂时（Interaction）当场写
func settleStreamBreak(ctx context.Context, brk *streamBreak, round int) error {
	if brk == nil {
		return nil
	}
	if ctx.Err() != nil {
		return brk.err
	}
	if notes, ok := ctx.Value(streamBreakNotesKey{}).(*streamBreakNotes); ok {
		notes.lines = append(notes.lines, brk.note(round))
		return nil
	}
	ReportRequestNote(ctx, brk.note(round))
	return nil
}

// settleBuildStreamBreak 为 Build 版的 settleStreamBreak：没有续写计划的 Build 请求（ProxyStreamedCall、ProxyUnaryCall）解码按正常结束返回之后调用
// （续写循环里的各轮另由 decodeRounds 处理，与 Playground 相同）。Build 原先在完成 chunk 之后读流出错、断开或流尾报错时整个回答作废（已交出内容的
// 请求对外是流内错误，还没交出的按“流中断”同账号重发），对所有经 Build 的请求改为（只认完成 chunk 的结束原因为 stop、之后没有再交出内容，见
// BuildStreamDecoder.stopCompleted）：
//   - 读流中断（两块之间、响应列表结尾之前、流尾读到一半，单次调用读响应体出错而已读到完整响应）：照 settleStreamBreak 按正常完成，WARN 暂存在
//     Generate 的 streamBreakNotes 上、请求按正常完成结束时写出；本服务自己结束了请求时交回原错误；
//   - 流尾报错（判定表第 15 行）：complete 为回答确实已经交出（这次发送已向下游交出过事件，并且有可见正文、函数调用或媒体）时交回
//     *CompletedTrailerError，由 Generate 挂到结束事件上按正常完成（生成服务写 WARN、照流内错误处理账号状态，429 照常写冷却，不续写）；否则
//     （空回复、只有思考、还没向下游交出内容）交回流尾的原错误，照原来的规则重新生成、换号或冷却。
//
// 两种情形都没有时返回 nil，与原来逐字节、逐事件相同
func settleBuildStreamBreak(ctx context.Context, decoder *BuildStreamDecoder, complete bool) error {
	if err := settleStreamBreak(ctx, decoder.streamBreak, 0); err != nil {
		return err
	}
	if trailer := decoder.trailerAfterStop; trailer != nil {
		if complete {
			return trailer
		}
		return trailer.Err
	}
	return nil
}

type streamBreakNotesKey struct{}

// streamBreakNotes 暂存 Playground Generate 当前这次尝试里按正常完成处理的读流中断（WARN 行，long- 续写每一轮一行）。
// 这次尝试的解码结束之后，Generate 仍可能放弃它：同账号重新生成（可重新生成的结束原因、工具约束未满足等），或以工具约束错误结束；
// 这时这一行“按正常完成”不成立，先写出来会让时间线与统计把没有交出的尝试算成正常完成。Generate 每次重新生成时清空（reset），
// 请求按正常完成（含命中停止序列）结束时写出（flush），以错误结束时丢弃。只在解码 goroutine 里读写
type streamBreakNotes struct {
	lines []string
}

// contextWithStreamBreakNotes 在 ctx 上挂 notes：之后 settleStreamBreak 的 WARN 暂存在 notes 里
func contextWithStreamBreakNotes(ctx context.Context, notes *streamBreakNotes) context.Context {
	return context.WithValue(ctx, streamBreakNotesKey{}, notes)
}

// reset 丢掉被放弃的这次尝试暂存的 WARN
func (notes *streamBreakNotes) reset() {
	notes.lines = nil
}

// flush 把暂存的 WARN 写进该请求的管理日志并清空
func (notes *streamBreakNotes) flush(ctx context.Context) {
	for _, line := range notes.lines {
		ReportRequestNote(ctx, line)
	}
	notes.lines = nil
}
