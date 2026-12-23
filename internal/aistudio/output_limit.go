package aistudio

import (
	"context"
	"fmt"
)

// 这次发送采用的最大输出与客户端给出的值不同时留下的记录：日志写真正采用的值，不写下限本身（所选账户的模型上限比下限小时，两者不同）。
//   - 被最大输出下限（MIN_OUTPUT_TOKENS）提高：交给生成服务写进访问日志的“已提高到 N”（ContextWithAdjustedOutputObserver），排查记录写一行；
//   - 按官网分段的普通请求超过总上限（plainOfficialTotalTokens）：同样交给生成服务，访问日志写“已封顶到 N”，在请求日志写一行；
//   - 超过模型单轮上限、又不接着写下一轮：只发到单轮上限为止，在请求日志写一行。
//
// 都按这次选中账户的模型目录与通道判断，编码本身不看这里（见 applyOutputFloor、encodeGenerationConfig、newLegacyLongPlan）

type adjustedOutputContextKey struct{}

// ContextWithAdjustedOutputObserver 接收每次尝试（换号的各次尝试、改用其他模型）采用的最大输出：被下限提高到的值（比客户端的值大），或按官网分段时封顶到
// 的总上限（比客户端的值小），两样都没有时为 0；选中账户之后、发送之前报告一次
func ContextWithAdjustedOutputObserver(ctx context.Context, observer func(adjusted int64)) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, adjustedOutputContextKey{}, observer)
}

// raisedOutputLimit 返回最大输出下限把客户端给出的最大输出提高到的值（min(下限, 模型单轮上限)，与编码、续写计划的总上限相同，见 applyOutputFloor）。
// 没有提高时为 0：下限关闭，客户端没给或给的值不低于它，以及不套下限的 Interaction 请求（interaction）与不发最大输出的 NB3 范围
func raisedOutputLimit(request GenerateRequest, defaults GenerationDefaults, interaction bool) int64 {
	client := request.Config.MaxOutputTokens
	if client == nil || interaction || defaults.NoMaxOutputTokens {
		return 0
	}
	if sent := *applyOutputFloor(request.Config, request.MinOutputTokens, defaults.MaxOutputTokens).MaxOutputTokens; sent != *client {
		return sent
	}
	return 0
}

// playgroundLegacyPlan 返回这次发送由 sendPlayground 生成的续写计划（抗截断关闭的 long- 与按官网分段的普通请求，见 newLegacyLongPlan）：只在 Playground
// 续写，经 Build、Interaction 发送时为 nil
func playgroundLegacyPlan(request GenerateRequest, entry modelEntry, channel Channel, interaction bool) *legacyLongPlan {
	if interaction || channel == ChannelBuild {
		return nil
	}
	_, wire := playgroundWireRequest(request, entry)
	legacy, _ := newLegacyLongPlan(wire, entry.defaults, entry.model.ID)
	return legacy
}

// cappedOutputLimit 返回按官网分段的普通请求封顶到的总上限（客户端给出的值更大时），没有封顶时为 0
func cappedOutputLimit(request GenerateRequest, entry modelEntry, channel Channel, interaction bool) int64 {
	if !plainOfficialRequest(request, entry.defaults) {
		return 0
	}
	if legacy := playgroundLegacyPlan(request, entry, channel, interaction); legacy != nil && legacy.total < *request.Config.MaxOutputTokens {
		return legacy.total
	}
	return 0
}

// outputTruncated 判断客户端给出的最大输出超过模型单轮上限、这次又不接着写下一轮（plan 为 long-、full- 的续写计划）：客户端最多只能收到单轮上限那么多
func outputTruncated(request GenerateRequest, entry modelEntry, channel Channel, interaction bool, plan *longOutputPlan) bool {
	client, limit := request.Config.MaxOutputTokens, entry.defaults.MaxOutputTokens
	if client == nil || limit <= 0 || *client <= limit || entry.defaults.NoMaxOutputTokens {
		return false
	}
	if plan != nil {
		return !plan.extend
	}
	return playgroundLegacyPlan(request, entry, channel, interaction) == nil
}

// clientLimitReached 判断按普通请求处理的请求就是被客户端给出的最大输出截断的：这次以 max_tokens 结束，发送的上限等于客户端的值（没有被下限提高，也没有
// 截到单轮上限或总上限）；finalSegment 为按官网分段时结束在最后一段（见 longOutputRounds.finalSegment），没有分段时不看。按普通请求处理的有：不带前缀的，
// 建不出续写计划的 long-、full-（plan 为 nil），抗截断关闭的 long- 经 Build 发送的。这样的结果照官网如实返回，不为缺少的内容重新生成：换一次输入仍会写到
// 同一个上限
func clientLimitReached(request GenerateRequest, entry modelEntry, channel Channel, plan *longOutputPlan, finish *Event, finalSegment bool) bool {
	client := request.Config.MaxOutputTokens
	if plan != nil || legacyLongRequest(request) && channel != ChannelBuild {
		return false
	}
	if client == nil || *client <= 0 || finish == nil || finish.FinishReason != "max_tokens" ||
		entry.defaults.NoMaxOutputTokens || raisedOutputLimit(request, entry.defaults, false) > 0 {
		return false
	}
	if legacy := playgroundLegacyPlan(request, entry, channel, false); legacy != nil {
		return finalSegment && legacy.total == *client
	}
	return entry.defaults.MaxOutputTokens <= 0 || *client <= entry.defaults.MaxOutputTokens
}

// raisedOutputNote 为最大输出被下限提高时写进排查记录的说明
func raisedOutputNote(client, raised int64) string {
	return fmt.Sprintf("客户端设置的最大输出 %d 低于下限，发送时已提高到 %d（不超过模型上限）", client, raised)
}

// truncatedOutputInfo 为客户端的最大输出被截到模型单轮上限时写进请求日志的一行（INFO，见 docs/logging.md “API 请求”一节）
func truncatedOutputInfo(client, limit int64) string {
	return fmt.Sprintf("客户端最大输出 %d 超过模型单轮上限 %d，按 %d 发送（官网分段只在 Playground、能力码 91 的模型上进行）", client, limit, limit)
}

// cappedOutputInfo 为按官网分段的普通请求的最大输出被封顶时写进请求日志的一行（INFO，见 docs/logging.md “API 请求”一节）
func cappedOutputInfo(client, total int64) string {
	return fmt.Sprintf("客户端最大输出 %d 超过普通请求的总上限 %d，按 %d 分段发送", client, total, total)
}

// reportOutputLimit 在选中账户、定下通道与续写计划之后报告这次发送的最大输出（见文件开头）。同样的一行每个请求只写一次（guard 为请求的同因护栏状态，
// 换号的各次尝试与改用其他模型共用）
func reportOutputLimit(
	ctx context.Context, request GenerateRequest, entry modelEntry, channel Channel, interaction bool, plan *longOutputPlan, guard *SameCauseGuard,
) {
	// 被下限提高的值不超过单轮上限，封顶的总上限不低于单轮上限：两样不会同时出现
	raised, capped := raisedOutputLimit(request, entry.defaults, interaction), cappedOutputLimit(request, entry, channel, interaction)
	if observer, _ := ctx.Value(adjustedOutputContextKey{}).(func(int64)); observer != nil {
		observer(max(raised, capped))
	}
	if raised > 0 {
		if note := raisedOutputNote(*request.Config.MaxOutputTokens, raised); guard.noteOnce(note) {
			TraceFromContext(ctx).Note(note)
		}
	}
	info := ""
	switch {
	case capped > 0:
		info = cappedOutputInfo(*request.Config.MaxOutputTokens, capped)
	case outputTruncated(request, entry, channel, interaction, plan):
		info = truncatedOutputInfo(*request.Config.MaxOutputTokens, entry.defaults.MaxOutputTokens)
	}
	if info != "" && guard.noteOnce(info) {
		ReportRequestInfo(ctx, info)
	}
}
