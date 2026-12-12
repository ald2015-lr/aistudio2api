package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

var errIncompleteStream = errors.New("upstream stream closed before finish")
var errUpstreamStream = errors.New("upstream stream error")

const streamHeartbeatInterval = 10 * time.Second

// heartbeatIntervalOverride 非 0 时代替 streamHeartbeatInterval 作为流式心跳间隔（纳秒），只供测试缩短；写出响应头前的等待不受影响
var heartbeatIntervalOverride atomic.Int64

// heartbeatInterval 返回流式心跳间隔：上一次输出（事件或心跳）之后这么久没有新事件就写一次心跳
func heartbeatInterval() time.Duration {
	if override := heartbeatIntervalOverride.Load(); override > 0 {
		return time.Duration(override)
	}
	return streamHeartbeatInterval
}

// streamStartHoldMax 为首个事件之前扣住流式响应头的总时长上限，从调用生成服务算起：包括生成服务自己阻塞的时间（降级判定严格模式
// 等到判定出结果才返回）、写出响应头前的等待（主用模型为排队上限加余量，PRIMARY_QUEUE_WAIT 配得很大时也不超过它）、现场冷启动推迟的等待
// 与不在主用列表里的模型尝试进行中扣住的等待（见 aistudio.StreamStartHold.BeginAway）。
// 扣住期间连接上没有任何字节，前面的反向代理与中转读不到响应头时按读超时断开（nginx 默认 60 秒，Cloudflare 100 秒），断开还会取消
// 请求与进行中的启动，客户端重试又要从头冷启动。到时照常先回 200 再推流（之后有心跳），更晚的错误在流内返回
const streamStartHoldMax = 50 * time.Second

// streamStartHoldMaxOverride 非 0 时代替 streamStartHoldMax 作为 server.generate 扣住响应头的上限（纳秒），只供测试缩短
var streamStartHoldMaxOverride atomic.Int64

// streamStartHoldLimit 返回 server.generate 扣住流式响应头的总时长上限
func streamStartHoldLimit() time.Duration {
	if override := streamStartHoldMaxOverride.Load(); override > 0 {
		return time.Duration(override)
	}
	return streamStartHoldMax
}

type generationResult struct {
	events        []aistudio.Event
	text          strings.Builder
	reasoning     strings.Builder
	toolCalls     []aistudio.FunctionCall
	citations     []aistudio.Citation
	grounding     *aistudio.GroundingMetadata
	media         []aistudio.Media
	usage         *aistudio.Usage
	finishReason  string
	stopSequence  string
	providerModel string
	finished      bool
	// providerReason 为结束事件带的真实原因（aistudio.Event.ProviderReason）：只在抗截断救不回、按 max_tokens 体面结束时有，
	// 各格式写进 provider_finish_reason（Gemini 写 finishMessage），见 docs/anti-truncation.md 3.15
	providerReason string
	// promptBlocked 为结束事件带 aistudio.Event.PromptBlocked（long- 救援轮的请求被拦截，结束原因为 prompt_<原因>），见 promptBlockedReason
	promptBlocked bool
	// groundingBase 为之前各轮合并后的搜索来源，roundGrounding 为 groundingRound 这一轮最后一份来源：long- 续写的来源事件带轮次
	// （aistudio.Event.Round），下标只指向这个事件自己的 Chunks，非流式按轮次合并成 grounding（见 mergeRoundGrounding）。普通请求与只有
	// 一轮的请求只有第 0 轮，grounding 与原先一样是最后一份
	groundingBase  *aistudio.GroundingMetadata
	roundGrounding *aistudio.GroundingMetadata
	groundingRound int
	// multiRoundSources 为出现过第 1 轮起的来源或引用事件（long- 续写合并了多轮）：citations 去掉完全相同的重复项（普通请求与只有一轮的
	// 请求照原先逐事件追加，不去重）
	multiRoundSources bool
}

func (result *generationResult) apply(event aistudio.Event) error {
	if event.ProviderModel != "" {
		result.providerModel = event.ProviderModel
	}
	if event.Usage != nil {
		usage := *event.Usage
		result.usage = &usage
	}
	if event.Kind == aistudio.EventError {
		if event.Err != nil {
			return event.Err
		}
		return errUpstreamStream
	}
	switch event.Kind {
	case aistudio.EventText:
		result.text.WriteString(event.Text)
	case aistudio.EventReasoning:
		result.reasoning.WriteString(event.Text)
	case aistudio.EventToolCall:
		if event.ToolCall != nil {
			call := *event.ToolCall
			if len(call.Arguments) == 0 {
				call.Arguments = json.RawMessage(`{}`)
			}
			if !json.Valid(call.Arguments) {
				return fmt.Errorf("upstream tool call %q arguments are not JSON", call.Name)
			}
			event.ToolCall = &call
			result.toolCalls = append(result.toolCalls, call)
		}
	case aistudio.EventGrounding:
		if event.Grounding != nil {
			grounding := *event.Grounding
			result.addGrounding(event.Round, grounding)
			result.addCitations(event.Round, groundingCitations(grounding))
		}
	case aistudio.EventCitation:
		if event.Citation != nil {
			result.addCitations(event.Round, []aistudio.Citation{*event.Citation})
		}
	case aistudio.EventMedia:
		if event.Media != nil {
			if event.Media.MIME == "" || (len(event.Media.Data) == 0 && event.Media.URL == "") {
				return fmt.Errorf("upstream media is missing MIME or content")
			}
			media := *event.Media
			media.Data = append([]byte(nil), media.Data...)
			// 只拼接前后都不带签名的 PCM（audio/l16）分片：裸采样数据可以直接相接，其他格式的分片各自带文件头或帧结构；
			// 带签名的分片保持独立，否则合并后只剩前一片的签名
			if isPCMAudio(media.MIME) && len(media.Data) > 0 && media.URL == "" && event.ThoughtSignature == "" && len(result.events) > 0 {
				previous := &result.events[len(result.events)-1]
				if previous.Kind == aistudio.EventMedia && previous.Media != nil && previous.Media.MIME == media.MIME && previous.Media.URL == "" &&
					previous.ThoughtSignature == "" {
					previous.Media.Data = append(previous.Media.Data, media.Data...)
					result.media[len(result.media)-1].Data = append(result.media[len(result.media)-1].Data, media.Data...)
					return nil
				}
			}
			event.Media = &media
			result.media = append(result.media, media)
		}
	case aistudio.EventFinish:
		result.finishReason = event.FinishReason
		result.providerReason = event.ProviderReason
		result.promptBlocked = event.PromptBlocked
		result.stopSequence = event.StopSequence
		result.finished = true
	}
	result.events = append(result.events, event)
	return nil
}

// addGrounding 记下第 round 轮的一份搜索来源（docs/anti-truncation.md 3.10.3）：同一轮里取最后一份（与原先相同），换到新的一轮时先把上一轮
// 的最后一份并入之前各轮的合并结果；grounding 为之前各轮与这一轮合并后的结果（只有一轮时就是这一份）
func (result *generationResult) addGrounding(round int, grounding aistudio.GroundingMetadata) {
	if result.roundGrounding != nil && round != result.groundingRound {
		merged := mergeRoundGrounding(result.groundingBase, *result.roundGrounding)
		result.groundingBase = &merged
	}
	current := grounding
	result.roundGrounding, result.groundingRound = &current, round
	merged := mergeRoundGrounding(result.groundingBase, grounding)
	result.grounding = &merged
}

// addCitations 追加引用：出现第 1 轮起的来源或引用事件之后（合并了多轮）去掉完全相同的重复项，之前已追加的也一并去重；普通请求与只有一轮的
// 请求逐事件追加（不去重：对所有请求去重会改变普通 -online 请求的输出）
func (result *generationResult) addCitations(round int, citations []aistudio.Citation) {
	if round > 0 && !result.multiRoundSources {
		result.multiRoundSources = true
		unique := result.citations[:0:0]
		for _, citation := range result.citations {
			if !slices.Contains(unique, citation) {
				unique = append(unique, citation)
			}
		}
		result.citations = unique
	}
	for _, citation := range citations {
		if result.multiRoundSources && slices.Contains(result.citations, citation) {
			continue
		}
		result.citations = append(result.citations, citation)
	}
}

// mergeRoundGrounding 把后一轮的搜索来源并入之前各轮的合并结果（base 为 nil 时原样返回 next）：Chunks 依次追加，后一轮的 ChunkIndices
// 加上之前各轮的 Chunks 数（片段位置在续写循环里已换算到合并后的正文），WebSearchQueries 去重，SearchEntryPoint、MapsWidgetContextToken 与
// 动态检索分数取后一轮的（后一轮没有时保留之前的）
func mergeRoundGrounding(base *aistudio.GroundingMetadata, next aistudio.GroundingMetadata) aistudio.GroundingMetadata {
	if base == nil {
		return next
	}
	merged := aistudio.GroundingMetadata{
		SearchEntryPoint: base.SearchEntryPoint, DynamicRetrievalScore: base.DynamicRetrievalScore, MapsWidgetContextToken: base.MapsWidgetContextToken,
	}
	if next.SearchEntryPoint != nil {
		merged.SearchEntryPoint = next.SearchEntryPoint
	}
	if next.DynamicRetrievalScore != nil {
		merged.DynamicRetrievalScore = next.DynamicRetrievalScore
	}
	if next.MapsWidgetContextToken != "" {
		merged.MapsWidgetContextToken = next.MapsWidgetContextToken
	}
	merged.Chunks = append(slices.Clone(base.Chunks), next.Chunks...)
	offset := len(base.Chunks)
	merged.Supports = slices.Clone(base.Supports)
	for _, support := range next.Supports {
		indices := make([]int, len(support.ChunkIndices))
		for index, value := range support.ChunkIndices {
			indices[index] = value + offset
		}
		if support.ChunkIndices == nil {
			indices = nil
		}
		support.ChunkIndices = indices
		merged.Supports = append(merged.Supports, support)
	}
	for _, query := range append(slices.Clone(base.WebSearchQueries), next.WebSearchQueries...) {
		if !slices.Contains(merged.WebSearchQueries, query) {
			merged.WebSearchQueries = append(merged.WebSearchQueries, query)
		}
	}
	return merged
}

// StreamStartWaitProvider 由生成服务实现：返回模型在写出流式响应头前至少要等首个事件多久（主用模型为排队上限加余量），
// 保证排队超限、额度不足的 429 以 HTTP 状态返回，不是 200 之后的流内错误；返回 0 表示按默认心跳间隔。
// ctx 为请求的 context：主用模型按号池分两份列表（普通号池与 Ultra 号池），生成服务从中读取请求的号池。
// 这里按接口类型断言，签名不一致不会编译报错、只会静默退回心跳间隔：接口导出给 app 包，实现方各有一条
// var _ api.StreamStartWaitProvider 的编译期断言，改签名时两边一起报错
type StreamStartWaitProvider interface {
	StreamStartWait(ctx context.Context, model string) time.Duration
}

// streamStartWait 返回写出流式响应头前等待首个事件的时间：默认一个心跳间隔，生成服务要求更久时按它
func (s *server) streamStartWait(ctx context.Context, model string) time.Duration {
	wait := streamHeartbeatInterval
	if provider, ok := s.service.(StreamStartWaitProvider); ok {
		wait = max(wait, provider.StreamStartWait(ctx, model))
	}
	return wait
}

// generate 调用生成服务。流式请求在写出响应头前等首个事件（见 awaitStreamStart）：首个事件前的错误按非流式返回 HTTP 状态，
// 不先回 200 再在流里报错；交给生成服务的 context 带一份 aistudio.StreamStartHold，生成服务为请求现场冷启动 Worker 时用它推迟
// 写出响应头（Ultra 主用模型，启动结束后才遇到的额度不足仍以 429 返回）。从调用生成服务起扣住响应头合计不超过 streamStartHoldMax：
// 生成服务到时还没返回（降级判定严格模式在判定出结果前不返回）时同样照常开始推流，见 generateWithin。非流式请求原样调用
func (s *server) generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	events, _, err := s.generateStream(ctx, request)
	return events, err
}

// generateStream 与 generate 相同，另返回写出响应头前是否已收到首个事件（eventReady，非流式请求总为假）：已收到时真实数据紧随响应头写出，
// 协议层不在提交响应头时另写数据型心跳块（见 geminiChunkWriter、chatHeartbeat），快速返回的流里没有心跳块
func (s *server) generateStream(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, bool, error) {
	if !request.Stream {
		events, err := s.service.Generate(ctx, request)
		return events, false, err
	}
	startedAt := time.Now()
	holdMax := streamStartHoldLimit()
	// 生成服务据调用时刻与总上限算出距写出响应头还剩多久（模型过载时判断还来不来得及再试一次，见 aistudio.StreamStartHold.CapRemaining）
	hold := aistudio.NewStreamStartHold()
	hold.SetSchedule(startedAt, holdMax)
	ctx = aistudio.WithStreamStartHold(ctx, hold)
	wait := s.streamStartWait(ctx, request.Model)
	events, err := generateWithin(ctx, s.service, request, startedAt.Add(holdMax))
	if err != nil {
		return nil, false, err
	}
	return awaitStreamStartSince(ctx, events, wait, holdMax, startedAt)
}

// generateWithin 调用生成服务，最多等到 deadline。生成服务按时返回时原样返回它的结果（错误照旧由调用方按 HTTP 状态返回）；
// 到时还没返回时不再等，返回一个之后才接上的事件流：生成服务随后返回的错误转成流内的错误事件，返回的事件流原样转发。
// 原先降级判定严格模式在判定出结果前一直不返回，写出响应头前的等待要等它返回后才开始计时，响应头可能扣住几十秒到上游结束。
// 生成服务在这里 panic 时转成错误（见 recoveredPanic），不让进程退出
func generateWithin(ctx context.Context, service aistudio.Service, request aistudio.GenerateRequest, deadline time.Time) (<-chan aistudio.Event, error) {
	type started struct {
		events <-chan aistudio.Event
		err    error
	}
	done := make(chan started, 1)
	go func() {
		var result started
		defer func() {
			if value := recover(); value != nil {
				result = started{err: recoveredPanic(ctx, "调用生成服务", value)}
			}
			done <- result
		}()
		result.events, result.err = service.Generate(ctx, request)
	}()
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case result := <-done:
		return result.events, result.err
	case <-ctx.Done():
		// 客户端已断开：生成服务随后返回的事件流照常读完，让生产方正常结束
		go func() {
			if result := <-done; result.events != nil {
				drainEvents(result.events)
			}
		}()
		return nil, ctx.Err()
	case <-timer.C:
	}
	late := make(chan aistudio.Event)
	go func() {
		defer close(late)
		result := <-done
		if result.err != nil {
			select {
			case late <- aistudio.Event{Kind: aistudio.EventError, Err: result.err}:
			case <-ctx.Done():
			}
			return
		}
		for event := range result.events {
			select {
			case late <- event:
			case <-ctx.Done():
				drainEvents(result.events)
				return
			}
		}
	}()
	return late, nil
}

// awaitStreamStart 在写出流式响应头前最多等待 wait 等首个事件：首个事件为错误时返回该错误，由调用方按非流式返回
// HTTP 状态和错误对象（参数错误、无可用账号、全部冷却、号池繁忙、降级拒绝等不再变成 200 之后的流内错误）；
// wait 内没有事件时照常开始推流，返回的事件流从首个事件开始重放。ctx 里有 aistudio.StreamStartHold 时，等待截止时间按它当前要延长的
// 等待延后（生成服务现场冷启动进行中为这次启动最多还能延长的等待，结束后为实测时长；额度用完改用其他模型时从改用时刻起按目标模型重新等；
// 不在主用列表里的模型取得租约后、回到排队之前不按等待到期，见 StreamStartHold.Limit），合计不超过 streamStartHoldMax
func awaitStreamStart(ctx context.Context, events <-chan aistudio.Event, wait time.Duration) (<-chan aistudio.Event, error) {
	return awaitStreamStartWithin(ctx, events, wait, streamStartHoldMax)
}

// awaitStreamStartWithin 与 awaitStreamStart 相同，推迟写出响应头最多到开始等待后 holdMax
func awaitStreamStartWithin(ctx context.Context, events <-chan aistudio.Event, wait time.Duration, holdMax time.Duration) (<-chan aistudio.Event, error) {
	// 起点在创建计时器之前取（单调时钟）：没有延长时计时器第一次到期就判定为已到
	stream, _, err := awaitStreamStartSince(ctx, events, wait, holdMax, time.Now())
	return stream, err
}

// awaitStreamStartSince 与 awaitStreamStartWithin 相同，等待与上限都从 startedAt（调用生成服务的时刻）算起。等待本身也不超过 holdMax：
// 原先上限取 max(holdMax, wait)，主用模型的等待（排队上限加 5 秒）在 PRIMARY_QUEUE_WAIT 配到 45 秒以上时没有上限；
// 排队超限的 429 晚于上限时改在流内返回。eventReady 为返回前已收到首个事件（返回的是重放首个事件的流）；等待到时还没有事件时为假
func awaitStreamStartSince(
	ctx context.Context, events <-chan aistudio.Event, wait time.Duration, holdMax time.Duration, startedAt time.Time,
) (stream <-chan aistudio.Event, eventReady bool, err error) {
	hold := aistudio.StreamStartHoldFromContext(ctx)
	wait = min(wait, holdMax)
	timer := time.NewTimer(max(wait-time.Since(startedAt), 0))
	defer timer.Stop()
	// expired 复查等待是否已到：截止时间为 wait 加当前要延长的等待、不超过 holdMax；没到时按它重设计时器，已到时返回 true
	expired := func() bool {
		remaining := min(hold.Limit(startedAt, wait), holdMax) - time.Since(startedAt)
		if remaining <= 0 {
			return true
		}
		timer.Reset(remaining)
		return false
	}
	var first aistudio.Event
	ok, received := false, false
	for !received {
		select {
		case <-ctx.Done():
			go drainEvents(events)
			return nil, false, ctx.Err()
		case <-timer.C:
			if !expired() {
				continue
			}
		case <-hold.Changed():
			if !expired() {
				continue
			}
		case first, ok = <-events:
			received = true
			continue
		}
		// 等待已到：恰好已有事件时仍先按首个事件处理（生成服务很晚才返回时事件往往已在等待），首个事件为错误时照旧按 HTTP 状态返回；
		// 没有事件时照常开始推流。开始推流之前在等待延长记录的锁内复查并记下响应头已写出（CommitIfDue）：生成服务刚扣住响应头
		// （模型过载的请求，见 aistudio.StreamStartHold.Pin）而还没到总上限时继续等，之后的 503 仍以 HTTP 状态返回
		select {
		case first, ok = <-events:
			received = true
		default:
			if hold.CommitIfDue(startedAt, holdMax) {
				return events, false, nil
			}
			// 刚被扣住：按新的截止时间重设计时器继续等（复查与重设之间恰好到期时让计时器立即再到一次）
			if expired() {
				timer.Reset(0)
			}
		}
	}
	if !ok {
		return nil, false, errIncompleteStream
	}
	if first.Kind == aistudio.EventError {
		go drainEvents(events)
		if first.Err != nil {
			return nil, false, first.Err
		}
		return nil, false, errUpstreamStream
	}
	replay := make(chan aistudio.Event)
	go func() {
		defer close(replay)
		for event, ok := first, true; ok; event, ok = <-events {
			select {
			case replay <- event:
			case <-ctx.Done():
				// 客户端已断开：继续读完上游，让生产方正常结束
				drainEvents(events)
				return
			}
		}
	}()
	return replay, true, nil
}

func drainEvents(events <-chan aistudio.Event) {
	for range events {
	}
}

func consumeEvents(ctx context.Context, events <-chan aistudio.Event, emit func(aistudio.Event) error) (result generationResult, resultErr error) {
	return consumeEventsWithHeartbeat(ctx, events, emit, nil)
}

func consumeStreamEvents(
	ctx context.Context,
	events <-chan aistudio.Event,
	emit func(aistudio.Event) error,
	heartbeat func() error,
) (generationResult, error) {
	return consumeEventsWithHeartbeat(ctx, events, emit, heartbeat)
}

func consumeEventsWithHeartbeat(
	ctx context.Context,
	events <-chan aistudio.Event,
	emit func(aistudio.Event) error,
	heartbeat func() error,
) (result generationResult, resultErr error) {
	defer func() {
		SetAccessLogError(ctx, resultErr)
	}()
	var heartbeatTimer *time.Timer
	var heartbeatTick <-chan time.Time
	if heartbeat != nil {
		heartbeatTimer = time.NewTimer(heartbeatInterval())
		heartbeatTick = heartbeatTimer.C
		defer heartbeatTimer.Stop()
	}
	resetHeartbeat := func() {
		if heartbeatTimer == nil {
			return
		}
		if !heartbeatTimer.Stop() {
			select {
			case <-heartbeatTimer.C:
			default:
			}
		}
		heartbeatTimer.Reset(heartbeatInterval())
	}
	for {
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-heartbeatTick:
			if err := heartbeat(); err != nil {
				return result, err
			}
			resetHeartbeat()
		case event, ok := <-events:
			if !ok {
				if !result.finished {
					return result, errIncompleteStream
				}
				return result, nil
			}
			if err := result.apply(event); err != nil {
				return result, err
			}
			if emit != nil {
				if err := emit(event); err != nil {
					return result, err
				}
			}
			resetHeartbeat()
		}
	}
}

func outputTokens(usage *aistudio.Usage) int64 {
	if usage == nil {
		return 0
	}
	return usage.OutputTokens + usage.ReasoningTokens
}

func inputTokens(usage *aistudio.Usage) int64 {
	if usage == nil {
		return 0
	}
	return usage.InputTokens + usage.ToolTokens
}

// providerFinishReason 返回需要原样告诉客户端的上游结束原因：标准原因（正常结束、长度、停止序列）之外的都返回，
// 例如 malformed_function_call、safety、provider_N，便于排查；标准原因返回空串
func providerFinishReason(reason string) string {
	switch normalized := strings.ToLower(strings.TrimSpace(reason)); normalized {
	case "", "stop", "max_tokens", "max_output_tokens", "length", "continuation", "stop_sequence", "pause_turn":
		return ""
	default:
		return normalized
	}
}

// finishProviderReason 返回写进 provider_finish_reason 的原因：抗截断救不回、按 max_tokens 体面结束时为结束事件带的真实原因
// （interrupted、other、unspecified、malformed_function_call、unexpected_tool_call、malformed_response、too_many_tool_calls、
// missing_thought_signature、policy_frame，docs/anti-truncation.md 3.15），让客户端与中转分得出“写到上限”与“没写完”；
// 其他结束照旧按结束原因（标准原因为空），普通请求的输出不变
func (result *generationResult) finishProviderReason() string {
	if reason := strings.ToLower(strings.TrimSpace(result.providerReason)); reason != "" {
		return reason
	}
	return providerFinishReason(result.finishReason)
}

// promptBlockedReason 返回 long- 救援轮的请求被 promptFeedback 拦截时的拦截原因（抗截断判定表第 17 行：结束原因为 prompt_<原因>，去掉标记）。
// 只认结束事件带 PromptBlocked 的（promptBlocked）：上游把结束原因写成 PROMPT_<X> 这类表外名称时，解码器保留的 prompt_<x> 与这个标记
// 同形，那是未知的非标准原因，照旧按 stop 加 provider_finish_reason 写出（Gemini 为 OTHER），普通请求的输出不变
func promptBlockedReason(reason string, promptBlocked bool) (string, bool) {
	if !promptBlocked {
		return "", false
	}
	return strings.CutPrefix(strings.ToLower(strings.TrimSpace(reason)), "prompt_")
}

// finishFiltered 判断结束原因是否为内容拦截（安全、版权背诵、屏蔽词、违禁内容、个人敏感信息、图片安全；long- 救援轮的请求被
// promptFeedback 拦截时的 prompt_<原因>，见 promptBlockedReason）。其他非标准原因（malformed_function_call、unexpected_tool_call、other、
// unspecified、provider_N 等）不是拒答：原先一律映射为 content_filter / refusal，Claude Code 会显示违反使用政策，Codex 会把回复当作不完整重试
func finishFiltered(reason string, promptBlocked bool) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "safety", "recitation", "blocklist", "prohibited_content", "spii",
		"image_safety", "image_prohibited_content", "image_recitation":
		return true
	}
	// 救援轮的请求被拦截：拦截原因为 other、unspecified 等也按内容拦截，不能落到 stop
	_, blocked := promptBlockedReason(reason, promptBlocked)
	return blocked
}

// splitFunctionResultMedia 取出工具结果中以 base64 内嵌的图片，作为真正的图片发给上游。
// 原先整个工具结果都按 JSON 发送，图片的 base64 会变成一大串文字：模型看不到图片，
// 输入 token 也会暴涨，连续读取两张图片基本必然超过上限而报错。
// 支持 OpenAI（image_url / input_image 的 data URL）、Anthropic（image + base64 source）、
// MCP（image + data + mimeType）格式，以及包在对象里的内容块：MCP 工具结果对象 {"content": [...]}，
// new-api 把 OpenAI 格式的数组结果转成 Gemini 时的 {"result": [...]}。
// 取出的图片在原位置替换为文字说明；网络地址形式的图片保持原样
func splitFunctionResultMedia(raw json.RawMessage) (json.RawMessage, []aistudio.Part, error) {
	return splitFunctionResultMediaDepth(raw, 0)
}

// functionResultMediaWrappers 为对象形式的工具结果里可能包着内容块的字段，按顺序查找
var functionResultMediaWrappers = []string{"content", "result"}

// functionResultMediaMaxDepth 为沿 {"content": ...}、{"result": ...} 向内查找附件的最大层数。真实工具结果（MCP 的 {"content":[...]}）只有一两层；
// 每层都要重新解析并复制剩余的 JSON，不设上限时几千层嵌套的请求体会让 CPU 与内存按层数平方增长。更深的部分原样按 JSON 发送
const functionResultMediaMaxDepth = 8

func splitFunctionResultMediaDepth(raw json.RawMessage, depth int) (json.RawMessage, []aistudio.Part, error) {
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "{") {
		if depth >= functionResultMediaMaxDepth {
			return raw, nil, nil
		}
		var object map[string]json.RawMessage
		if err := json.Unmarshal([]byte(trimmed), &object); err != nil {
			return raw, nil, nil
		}
		// 结果本身就是单个媒体内容块（MCP 只返回一张图的 {"type":"image","data":…,"mimeType":…}、{"type":"input_image","image_url":…} 等）
		// 时按只含它的块数组处理（与上游 Mag1cFall/AIStudio2API 529043e 相同），原位置换成同样的文字说明；原先整个对象连同 base64 按 JSON
		// 发送。解码失败时与原先一样原样发送（数组里的块解码失败照旧报错）
		if part, extracted, err := functionResultMediaPart(json.RawMessage(trimmed)); err == nil && extracted {
			part.FromToolResult = true
			placeholder, err := functionResultMediaPlaceholder(part, 1)
			if err != nil {
				return nil, nil, err
			}
			return placeholder, []aistudio.Part{part}, nil
		}
		var media []aistudio.Part
		for _, key := range functionResultMediaWrappers {
			value, exists := object[key]
			if !exists {
				continue
			}
			cleaned, extracted, err := splitFunctionResultMediaDepth(value, depth+1)
			if err != nil {
				return raw, nil, err
			}
			if len(extracted) > 0 {
				object[key] = cleaned
				media = append(media, extracted...)
			}
		}
		if len(media) == 0 {
			return raw, nil, nil
		}
		encoded, err := json.Marshal(object)
		if err != nil {
			return nil, nil, err
		}
		return encoded, media, nil
	}
	if !strings.HasPrefix(trimmed, "[") {
		return raw, nil, nil
	}
	var blocks []json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &blocks); err != nil {
		return raw, nil, nil
	}
	var media []aistudio.Part
	for index, block := range blocks {
		part, extracted, err := functionResultMediaPart(block)
		if err != nil {
			return nil, nil, err
		}
		if !extracted {
			continue
		}
		part.FromToolResult = true
		media = append(media, part)
		placeholder, err := functionResultMediaPlaceholder(part, len(media))
		if err != nil {
			return nil, nil, err
		}
		blocks[index] = placeholder
	}
	if len(media) == 0 {
		return raw, nil, nil
	}
	encoded, err := json.Marshal(blocks)
	if err != nil {
		return nil, nil, err
	}
	return encoded, media, nil
}

// functionResultMediaPlaceholder 返回工具结果里取出的第 number 个附件在原位置留下的文字说明块
func functionResultMediaPlaceholder(part aistudio.Part, number int) (json.RawMessage, error) {
	kind := mediaKind(part)
	return json.Marshal(map[string]string{"type": "text", "text": fmt.Sprintf("[%s %d：已作为%s附在随后的消息中]", kind, number, kind)})
}

// mediaKind 返回附件在说明文字里的称呼：图片或文件
func mediaKind(part aistudio.Part) string {
	if part.InlineData != nil && !strings.HasPrefix(part.InlineData.MIME, "image/") {
		return "文件"
	}
	return "图片"
}

// functionResultMediaPart 把工具结果中的一个内容块转成内嵌媒体；不是 base64 图片或文件时返回 false。
// 除图片外还支持 Anthropic document（如 Claude Code 读取 PDF）、MCP resource 的 blob 与 audio、
// OpenAI file / input_file 的 file_data，以及 Interactions 带 data 与 mime_type 的 image、audio、document 内容块：
// 原先这些按 JSON 文本发送，base64 会让输入 token 暴涨
func functionResultMediaPart(raw json.RawMessage) (aistudio.Part, bool, error) {
	var block struct {
		Type     string          `json:"type"`
		ImageURL json.RawMessage `json:"image_url"`
		Data     string          `json:"data"`
		MimeType string          `json:"mimeType"`
		// MimeTypeSnake 为 Interactions 内容块的写法 {"type":"image","data":...,"mime_type":...}
		MimeTypeSnake string `json:"mime_type"`
		Source        *struct {
			Type      string `json:"type"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
		} `json:"source"`
		Resource *struct {
			MimeType string `json:"mimeType"`
			Blob     string `json:"blob"`
			URI      string `json:"uri"`
		} `json:"resource"`
		Filename string `json:"filename"`
		FileData string `json:"file_data"`
		File     *struct {
			Filename string `json:"filename"`
			FileData string `json:"file_data"`
		} `json:"file"`
	}
	if err := json.Unmarshal(raw, &block); err != nil {
		return aistudio.Part{}, false, nil
	}
	block.MimeType = firstNonEmpty(block.MimeType, block.MimeTypeSnake)
	switch block.Type {
	case "image_url", "input_image":
		url, err := imageURLString(block.ImageURL)
		if err != nil || !strings.HasPrefix(url, "data:") {
			return aistudio.Part{}, false, nil
		}
		part, err := fileOrInlinePart(url, "")
		if err != nil {
			return aistudio.Part{}, false, fmt.Errorf("工具结果中的图片: %w", err)
		}
		return part, true, nil
	case "image":
		encoded, mimeType := block.Data, block.MimeType
		if block.Source != nil {
			if block.Source.Type != "base64" {
				return aistudio.Part{}, false, nil
			}
			encoded, mimeType = block.Source.Data, block.Source.MediaType
		}
		if encoded == "" {
			return aistudio.Part{}, false, nil
		}
		data, err := decodeBase64Flexible(encoded)
		if err != nil {
			return aistudio.Part{}, false, fmt.Errorf("工具结果中的图片: %w", err)
		}
		return aistudio.Part{InlineData: normalizedImageBlob(mimeType, data)}, true, nil
	case "document":
		// Interactions document 内容块直接带 data 与 mime_type
		if block.Source == nil && block.Data != "" && block.MimeType != "" {
			return inlineToolMedia(block.Data, block.MimeType)
		}
		// Anthropic document：只取 base64 来源；text、content 等来源本来就是文字，保持原样
		if block.Source == nil || block.Source.Type != "base64" || block.Source.Data == "" {
			return aistudio.Part{}, false, nil
		}
		return inlineToolMedia(block.Source.Data, firstNonEmpty(block.Source.MediaType, "application/pdf"))
	case "audio":
		if block.Data == "" || block.MimeType == "" {
			return aistudio.Part{}, false, nil
		}
		return inlineToolMedia(block.Data, block.MimeType)
	case "resource":
		if block.Resource == nil || block.Resource.Blob == "" {
			return aistudio.Part{}, false, nil
		}
		return inlineToolMedia(block.Resource.Blob, firstNonEmpty(block.Resource.MimeType, mimeForFilename(block.Resource.URI, "application/octet-stream")))
	case "file", "input_file":
		filename, fileData := block.Filename, block.FileData
		if block.File != nil {
			filename, fileData = firstNonEmpty(block.File.Filename, filename), firstNonEmpty(block.File.FileData, fileData)
		}
		if fileData == "" {
			return aistudio.Part{}, false, nil
		}
		part, err := fileDataPart(fileData, filename)
		if err != nil {
			return aistudio.Part{}, false, fmt.Errorf("工具结果中的文件: %w", err)
		}
		return part, part.InlineData != nil, nil
	}
	return aistudio.Part{}, false, nil
}

// inlineToolMedia 解码工具结果中的 base64 内容
func inlineToolMedia(encoded string, mimeType string) (aistudio.Part, bool, error) {
	data, err := decodeBase64Flexible(encoded)
	if err != nil {
		return aistudio.Part{}, false, fmt.Errorf("工具结果中的文件: %w", err)
	}
	if strings.HasPrefix(mimeType, "image/") {
		return aistudio.Part{InlineData: normalizedImageBlob(mimeType, data)}, true, nil
	}
	return aistudio.Part{InlineData: &aistudio.Blob{MIME: mimeType, Data: data}}, true, nil
}

func normalizeFunctionResultContent(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		raw = json.RawMessage("null")
	}
	if !json.Valid(raw) {
		return nil, fmt.Errorf("function result must be JSON")
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "{") {
		return raw, nil
	}
	return json.RawMessage(`{"result":` + trimmed + `}`), nil
}

func renderMediaMarkdown(media aistudio.Media) string {
	url := media.URL
	if len(media.Data) > 0 {
		url = "data:" + media.MIME + ";base64," + base64.StdEncoding.EncodeToString(media.Data)
	}
	label := media.Name
	if label == "" {
		label = "media"
	}
	if strings.HasPrefix(media.MIME, "image/") {
		return fmt.Sprintf("![%s](%s)", label, url)
	}
	return fmt.Sprintf("[%s](%s)", label, url)
}

func groundingCitations(metadata aistudio.GroundingMetadata) []aistudio.Citation {
	citations := make([]aistudio.Citation, 0)
	if len(metadata.Supports) == 0 {
		for _, chunk := range metadata.Chunks {
			if chunk.URI != "" {
				citations = append(citations, aistudio.Citation{URL: chunk.URI, Title: chunk.Title, Publisher: chunk.Source})
			}
		}
		return citations
	}
	for _, support := range metadata.Supports {
		for _, index := range support.ChunkIndices {
			if index < 0 || index >= len(metadata.Chunks) {
				continue
			}
			chunk := metadata.Chunks[index]
			if chunk.URI == "" {
				continue
			}
			citations = append(citations, aistudio.Citation{
				URL: chunk.URI, Title: chunk.Title, Publisher: chunk.Source,
				Start: support.Segment.StartIndex, End: support.Segment.EndIndex,
			})
		}
	}
	return citations
}

func renderCodeExecution(event aistudio.Event) string {
	switch event.Kind {
	case aistudio.EventExecutableCode:
		if event.ExecutableCode == nil {
			return ""
		}
		language := strings.ToLower(event.ExecutableCode.Language)
		if language == "language_unspecified" {
			language = "text"
		}
		return "```" + language + "\n" + strings.TrimSuffix(event.ExecutableCode.Code, "\n") + "\n```"
	case aistudio.EventCodeExecutionResult:
		if event.CodeExecutionResult == nil {
			return ""
		}
		value := event.CodeExecutionResult.Output
		if event.CodeExecutionResult.Outcome != "OUTCOME_OK" {
			value = event.CodeExecutionResult.Error
		}
		if value == "" {
			return ""
		}
		return "```text\n" + strings.TrimSuffix(value, "\n") + "\n```"
	default:
		return ""
	}
}

func renderCitationsMarkdown(citations []aistudio.Citation) string {
	if len(citations) == 0 {
		return ""
	}
	var output strings.Builder
	output.WriteString("Sources:\n")
	for _, citation := range citations {
		label := citation.Title
		if label == "" {
			label = citation.URL
		}
		fmt.Fprintf(&output, "- [%s](%s)\n", label, citation.URL)
	}
	return strings.TrimSuffix(output.String(), "\n")
}
