package app

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/requestdb"
)

// activeTraces 为正在记录的排查请求（请求 ID → 排查记录）：该请求的进度日志同步写进排查记录的时间线
var activeTraces sync.Map

// trailingErrorPrefix 为函数调用之后上游结束生成的原因写进请求日志与用量账本错误详情时的前缀
const trailingErrorPrefix = "函数调用之后上游结束生成（已按正常完成交给客户端）: "

// completedTrailerPrefix 为回答已完整（完成帧 stop）之后上游流尾报错、按正常完成（stop）交给客户端时，原因写进请求日志与用量账本错误详情的
// 前缀（抗截断判定表第 15 行）
const completedTrailerPrefix = "回答已完整后上游流尾报错（已按正常完成交给客户端）: "

// completedTrailerDetailPrefix 返回完成帧之后流尾报错写进错误详情的前缀：完成帧 stop、交给客户端的也是 stop 时为 completedTrailerPrefix；
// 完成帧是其他结束原因（交出前的上游拦截、读不出、写满总上限等），或交给客户端的结束原因不同（策略提示帧嫌疑压住第 15 行改按 max_tokens 结束）时
// 写明两者，不写“回答已完整”。frame 为完成帧的结束原因（空为 stop），delivered 为交给客户端的结束原因（空为与完成帧相同）
func completedTrailerDetailPrefix(frame, delivered string) string {
	frame = cmp.Or(frame, "stop")
	delivered = cmp.Or(delivered, frame)
	if frame == "stop" && delivered == "stop" {
		return completedTrailerPrefix
	}
	return "上游已结束生成（完成帧 " + frame + "）后流尾报错（按 " + delivered + " 交给客户端）: "
}

// requestLogData 投影请求身份、参数与端到端用量
func requestLogData(entry api.AccessLog) *api.RequestLog {
	data := &api.RequestLog{
		ID: entry.RequestID, Model: entry.Model, Method: entry.Method, Path: entry.Path,
		Status: entry.Status, DurationMS: float64(entry.Latency) / float64(time.Millisecond),
		ToolCalls: entry.ToolCalls, FinishReason: entry.FinishReason, ReplyHash: entry.ReplyHash, Error: entry.Error, ServedModel: entry.ServedModel, Downgrade: entry.Downgrade,
		InputMessages: entry.InputMessages, InputTextChars: entry.InputTextChars,
		InputMedia: entry.InputMedia, InputMediaBytes: entry.InputMediaBytes, InputFiles: entry.InputFiles,
		FirstEventMS: float64(entry.FirstEvent) / float64(time.Millisecond), UpstreamBytes: entry.UpstreamBytes,
		QueueMS: float64(entry.QueueWait) / float64(time.Millisecond), ProofMS: float64(entry.Proof) / float64(time.Millisecond),
		Channel: entry.Channel, Pool: entry.Pool, Disconnect: entry.Disconnect, FallbackFrom: entry.FallbackFrom, Extra: entry.Extra,
	}
	if data.Error == "" && entry.TrailingError != "" {
		// 函数调用之后上游结束生成：请求按正常完成记录（状态照常为工具调用完成等），原因作为错误详情写进请求日志与用量账本
		data.Error = trailingErrorPrefix + entry.TrailingError
	}
	if data.Error == "" && entry.CompletedTrailer != "" {
		// 完成帧之后流尾报错：请求按交给客户端的结束事件记录，原因作为错误详情写进请求日志与用量账本
		data.Error = completedTrailerDetailPrefix(entry.CompletedTrailerFinish, entry.FinishReason) + entry.CompletedTrailer
	}
	// 客户端请求的模型名与最终模型不同时（请求了目录别名、经 MODEL_FALLBACKS 改用等）另记 requested_model；只有请求结果日志带
	if requested := entry.RequestedModel; requested != "" && requested != entry.Model {
		data.RequestedModel = requested
	}
	if entry.Generation {
		data.Parameters = map[string]string{
			"temperature": entry.Temperature, "top_p": entry.TopP, "top_k": entry.TopK,
			"thinking": strings.ToLower(entry.Thinking), "max_output_tokens": entry.MaxOutputTokens,
			"seed": entry.Seed,
		}
		// 抗截断观测（见 docs/anti-truncation.md 3.17）：只在生成服务观测过的请求上投影（音频转写等不经过生成服务的不写），
		// 零值一律不写（字段都是 omitempty），轮数只在大于 1 时写
		if entry.TruncationObserved {
			data.Recovery, data.Tail, data.TailKind = entry.Recovery, entry.Tail, entry.TailKind
			data.Stream, data.Delivered = entry.Stream, entry.Delivered
			data.RequestFlags, data.Interrupts = entry.RequestFlags, entry.Interrupts
			if entry.Rounds > 1 {
				data.Rounds = entry.Rounds
			}
		}
	}
	if usage := entry.Usage; usage != nil {
		output := usage.OutputTokens + usage.ReasoningTokens
		data.Usage = &api.RequestLogUsage{
			InputTokens: usage.InputTokens + usage.ToolTokens, ReasoningTokens: usage.ReasoningTokens,
			ReplyTokens: usage.OutputTokens, OutputTokens: output, TotalTokens: usage.TotalTokens,
		}
		if entry.Latency > 0 {
			data.Usage.AverageTokensPerSecond = float64(output) / entry.Latency.Seconds()
		}
		// 生成速度只计首个上游分块之后：排队、WAA、等首个分块与被放弃的重新生成都不算（见 forwardEvents 的 firstChunkAt）
		if window := entry.Latency - entry.FirstOutput; entry.FirstOutput > 0 && window > 0 && output > 0 {
			data.Usage.GenerationTokensPerSecond = float64(output) / window.Seconds()
		}
	}
	return data
}

// requestPoolLabel 返回活动请求与请求日志使用的号池标记：经 /ultra 进入的请求为 ultra，经 /pro 进入的为 pro，其余（普通路径）为空
func requestPoolLabel(ctx context.Context) string {
	if scope := aistudio.PoolScopeFromContext(ctx); scope == aistudio.PoolScopeUltra || scope == aistudio.PoolScopePro {
		return scope.String()
	}
	return ""
}

// RecordAccessStart 保存可与后续事件关联的请求开始记录
func (admin *runtimeAdmin) RecordAccessStart(entry api.AccessLog) {
	data := requestLogData(entry)
	data.State = "running"
	admin.recordRequestLog(entry.Account, "INFO", "request.started", "请求开始", data)
}

// requestOutcome 判定请求结果状态、日志级别与摘要，区分工具调用、限制与失败。模型过载刹车拒绝（没有发往上游的 503，见
// api.MarkAccessLogOverloadPaused）单独记为 overload_paused：汇总键本来就含状态，不需要迁移；用量汇总里同样计入失败（见 requestdb 的 aggregate）
func requestOutcome(entry api.AccessLog) (string, string, string) {
	switch {
	case entry.Canceled || entry.Status == 499:
		return "cancelled", "WARN", "请求已取消"
	case entry.OverloadPaused && entry.Status == http.StatusServiceUnavailable:
		return "overload_paused", "WARN", "模型过载刹车中，未发往上游"
	case entry.Status >= http.StatusBadRequest || entry.Error != "":
		return "failed", "ERROR", "请求失败"
	case entry.Warmup:
		// 预热没有调用上游：单独写明，不与普通的“请求完成”混在一起
		return "completed", "INFO", "预热完成（max_tokens 为 0，未调用上游，不计入用量账本）"
	case entry.FinishReason == "max_tokens" || entry.FinishReason == "max_output_tokens" || entry.FinishReason == "length":
		return "limited", "WARN", "达到输出上限"
	case entry.FinishReason != "" && entry.FinishReason != "stop" && entry.FinishReason != "stop_sequence":
		return "blocked", "WARN", "上游终止生成"
	case entry.ToolCalls > 0:
		return "tool_calls", "INFO", "工具调用完成"
	}
	return "completed", "INFO", "请求完成"
}

// upstreamFinishMessageLimit 为管理日志里上游结束说明的最大字数：MALFORMED_FUNCTION_CALL 的说明会带上整段出错的调用
const upstreamFinishMessageLimit = 2000

// upstreamFinishLog 返回上游结束说明（finishMessage）的管理日志级别与内容：正常结束为 INFO，其余为 WARN；过长的说明截断
func upstreamFinishLog(reason string, message string) (string, string) {
	level := "WARN"
	if strings.EqualFold(reason, "stop") || strings.EqualFold(reason, "stop_sequence") {
		level = "INFO"
	}
	if runes := []rune(message); len(runes) > upstreamFinishMessageLimit {
		message = string(runes[:upstreamFinishMessageLimit]) + "…"
	}
	return level, "上游结束说明 | 结束原因=" + reason + " | 说明=" + message
}

// finishReasonAdvice 为需要写清原因与建议的上游结束原因返回一行管理日志，其余原因返回空串。客户端经 new-api 等中转时只看到
// content_filter 或空回复（中转把不认识的结束原因一律当作内容拦截），原因只能在这里看
func finishReasonAdvice(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "missing_thought_signature":
		// 官方对这个结束原因的定义是请求里至少缺一个思考签名，不限于函数调用
		return "上游以缺少思考签名结束（MISSING_THOUGHT_SIGNATURE） | 原因=历史里的函数调用，或图片模型生成的图片与图片前的文字，没有带回生成时的思考签名" +
			"（中转丢掉了签名、客户端改写了内容，或服务重启后本服务记的签名已不在）" +
			" | 建议=让客户端或中转原样回传签名：函数调用与图片都是所在 part 的 thoughtSignature（OpenAI 格式的函数调用为 " +
			"extra_content.google.thought_signature，Interactions 为前面的 thought 步骤）；不能回传时保留调用 ID、不要改动图片，" +
			"本服务按调用 ID 与图片内容还原本进程登记的签名（服务重启后还原不到）"
	case "malformed_response":
		return "上游以响应格式异常结束（MALFORMED_RESPONSE，AI Studio 页面显示 Content blocked） | 原因=上游生成的响应格式异常，通常没有正文；" +
			"不算内容拦截，客户端还没收到内容时本服务会换随机后缀同账号重新生成（每请求最多 2 次，是否重新生成与原因见上面的请求说明）" +
			" | 建议=重试一次；反复出现时缩短或拆分输入、减少附件，或换一个模型"
	case "too_many_tool_calls":
		return "上游以工具调用过多结束（TOO_MANY_TOOL_CALLS） | 原因=模型在这一轮连续或并行调用工具的次数超过上游上限" +
			" | 建议=减少一次回复内的工具调用（限制客户端的检索轮数、合并工具或缩小每次返回的结果），或在提示词里要求先根据已有结果作答"
	case "other":
		return "上游以其他原因结束（OTHER） | 原因=上游没有给出具体理由就停止了生成，可能是输出侧审核、上游内部异常或其他未公开的原因；" +
			"已写出的内容可能没有写完，客户端经中转时多半当作正常结束或内容拦截" +
			" | 建议=重试一次；反复出现时缩短输入或换一个模型"
	case "unspecified":
		// 结束原因读不出时解码器也补成 unspecified（见 aistudio/event.go 的 flushPendingFinish），可能是本服务没有识别的拦截原因：不下结论
		return "上游以未指明的原因结束（FINISH_REASON_UNSPECIFIED） | 原因=上游给出结束原因 0（未指明），或本服务读不出上游的结束原因" +
			"（可能是没有识别的拦截原因）；已写出的内容可能没有写完" +
			" | 建议=重试一次；反复出现时换一个模型"
	default:
		return ""
	}
}

// finishedRequestLog 投影请求结果日志，失败且没有错误信息时记录 HTTP 状态；取消的请求在摘要后附上断开现场（见 disconnectSummary）
func finishedRequestLog(entry api.AccessLog) (*api.RequestLog, string, string) {
	data := requestLogData(entry)
	state, level, message := requestOutcome(entry)
	data.State = state
	if state == "failed" && data.Error == "" {
		data.Error = fmt.Sprintf("HTTP %d", entry.Status)
	}
	if state == "cancelled" && entry.Disconnect != nil {
		message += " | " + disconnectSummary(entry.Disconnect)
	}
	return data, level, message
}

// disconnectSummary 为取消请求的断开现场：谁断开、断开阶段、是否已提交响应头（提交后多久断开）、已写出多少、最后一次写出（含心跳）、
// 最后一次写出中转会转发的数据与上游最近一次事件距断开多久。
// 例："客户端断开 | 阶段=首事件前 | 响应头=已提交（断开前 9.8s） | 已写出=2 块 312 B | 距最近写出=9.8s | 距最近数据=9.8s | 距上游最近事件=无 | 已用时=20s"；
// 写响应头后 1 秒内断开时末尾另附“写响应头后立即断开（经中转时多为下游在响应头之前已断开）”（见 RequestDisconnect.RightAfterHeaders）
func disconnectSummary(disconnect *api.RequestDisconnect) string {
	who := "客户端断开"
	if disconnect.Initiator != "client" {
		// 停止或重启生成服务时进行中的请求按 503 service_stopped 记为失败（见 service_stopped.go），不经这里；
		// 已经建立的 Live 会话被关闭时会话上下文的取消仍可能落到这里
		who = "服务端取消（管理端取消请求，或服务停止、重启时关闭的 Live 会话）"
	}
	phase := "首事件前"
	if disconnect.Phase == "mid_stream" {
		phase = "流中"
	}
	headers := "未提交"
	if disconnect.HeadersSent {
		headers = "已提交"
		if since := disconnect.SinceHeadersSentMS; since != nil {
			headers += "（断开前 " + formatLogMS(*since) + "）"
		}
	}
	data := "无"
	if since := disconnect.SinceLastDataWriteMS; since != nil {
		data = formatLogMS(*since)
	}
	upstream := "无"
	if since := disconnect.SinceUpstreamEventMS; since != nil {
		upstream = formatLogMS(*since)
	}
	summary := fmt.Sprintf("%s | 阶段=%s | 响应头=%s | 已写出=%d 块 %s | 距最近写出=%s | 距最近数据=%s | 距上游最近事件=%s | 已用时=%s",
		who, phase, headers, disconnect.WrittenChunks, formatLogBytes(disconnect.WrittenBytes),
		formatLogMS(disconnect.SinceLastWriteMS), data, upstream, formatLogMS(disconnect.ElapsedMS))
	if disconnect.RightAfterHeaders {
		summary += " | 写响应头后立即断开（经中转时多为下游在响应头之前已断开）"
	}
	return summary
}

// formatLogMS 把毫秒写成管理日志里的时长（秒，保留一位小数）
func formatLogMS(ms float64) string {
	return (time.Duration(ms * float64(time.Millisecond))).Round(100 * time.Millisecond).String()
}

// formatLogBytes 把字节数写成管理日志里的大小
func formatLogBytes(bytes int64) string {
	switch {
	case bytes >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(bytes)/(1<<20))
	case bytes >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(bytes)/(1<<10))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

// RecordAccessLog 保存请求结果日志
func (admin *runtimeAdmin) RecordAccessLog(entry api.AccessLog) {
	data, level, message := finishedRequestLog(entry)
	admin.recordRequestLog(entry.Account, level, "request.finished", message, data)
}

// ledgerEntry 判断请求是否写入用量账本：通过 API key 校验的 POST 请求，token 计数请求与 Anthropic max_tokens 为 0 的预热请求
// （不调用上游，见 api.MarkAccessLogWarmup）除外
func ledgerEntry(entry api.AccessLog) bool {
	return entry.Method == http.MethodPost && entry.Authorized && !entry.Warmup && requestProtocol(entry.Path) != "count_tokens"
}

// requestRow 将 POST 请求结果投影为用量账本记录；账户、错误与请求日志显示的内容相同，不含密钥与请求头
func requestRow(entry api.AccessLog, finished time.Time) requestdb.Row {
	data, _, _ := finishedRequestLog(entry)
	row := requestdb.Row{
		ID: entry.RequestID, Time: finished, Protocol: requestProtocol(entry.Path), Path: entry.Path,
		Model: entry.Model, Account: entry.Account, Channel: entry.Channel, Status: entry.Status, State: data.State,
		Duration: entry.Latency, FirstEvent: entry.FirstEvent, Queue: entry.QueueWait, ToolCalls: entry.ToolCalls, Error: data.Error,
		Attempts: entry.Attempts, ServedModel: entry.ServedModel, ReplyHash: entry.ReplyHash, Pool: entry.Pool, Extra: entry.Extra,
	}
	if entry.Downgrade != nil {
		row.Downgrade = entry.Downgrade.Verdict
	}
	// 抗截断观测（见 docs/anti-truncation.md 3.17）：stream、delivered 只在生成服务观测过的请求上写 0 或 1，其余请求（包括同样写了生成参数、
	// 却不经过生成服务的音频转写）写 -1（未知）
	row.FinishReason, row.Rounds, row.Recovery = entry.FinishReason, entry.Rounds, entry.Recovery
	row.Tail, row.TailKind = entry.Tail, entry.TailKind
	row.OutBytes, row.ReqFlags, row.Interrupts = entry.OutBytes, entry.RequestFlags, entry.Interrupts
	if entry.TruncationObserved {
		stream, delivered := entry.Stream, entry.Delivered
		row.Stream, row.Delivered = &stream, &delivered
	}
	if usage := data.Usage; usage != nil {
		row.InputTokens, row.ReasoningTokens, row.ReplyTokens, row.TotalTokens =
			usage.InputTokens, usage.ReasoningTokens, usage.ReplyTokens, usage.TotalTokens
	}
	return row
}

// requestProtocol 按公开 API 路径归类请求协议；排查路由 /trace/、Ultra 路由 /ultra/ 与 Pro 路由 /pro/ 的请求先去掉前缀，与主路由归为同一协议
// （/pro 只在后面跟着 / 时去掉）
func requestProtocol(path string) string {
	path = strings.TrimPrefix(strings.TrimPrefix(path, "/trace"), "/ultra")
	if strings.HasPrefix(path, "/pro/") {
		path = strings.TrimPrefix(path, "/pro")
	}
	switch {
	case api.CountTokensPath(path):
		return "count_tokens"
	case path == "/v1/chat/completions":
		return "openai-chat"
	case path == "/v1/responses":
		return "openai-responses"
	case strings.HasPrefix(path, "/v1/messages"):
		return "anthropic"
	case path == "/v1/interactions" || path == "/v1beta/interactions":
		// Interactions API 在 /v1 与 /v1beta 下各有一个入口，单独归类，不并入 gemini
		return "interactions"
	case strings.HasPrefix(path, "/v1beta/"):
		return "gemini"
	case strings.HasPrefix(path, "/v1/images/"):
		return "images"
	case strings.HasPrefix(path, "/v1/audio/"):
		return "audio"
	case strings.HasPrefix(path, "/v1/videos"):
		return "videos"
	case strings.HasPrefix(path, "/v1/files"):
		return "files"
	}
	return "other"
}

// recordRequestLog 统一请求日志的账户来源与事件载荷
func (admin *runtimeAdmin) recordRequestLog(source, level, event, message string, data *api.RequestLog) {
	if source == "" {
		source = "request"
	}
	admin.requests.recordLog(api.AdminLog{Source: source, Level: level, Event: event, Message: message, Request: data})
}

// logRequestProgress 将等待与恢复事件关联到所属请求
func (registry *requestRegistry) logRequestProgress(id, source, level, message string) {
	registry.recordLog(api.AdminLog{Source: source, Level: level, Event: "request.progress", Message: message,
		Request: &api.RequestLog{ID: id, State: "running"}})
	if value, ok := activeTraces.Load(id); ok {
		value.(*aistudio.Trace).Timeline(level, source, message)
	}
}
