package aistudio

import (
	"context"
	"fmt"
)

// 这次发送采用的最大输出与客户端给出的值不同时留下的记录：日志写真正发送的值，不写下限本身（所选账户的模型上限比下限小时，两者不同）。
//   - 被最大输出下限（MIN_OUTPUT_TOKENS）提高：交给生成服务写进访问日志的“已提高到 N”（ContextWithRaisedOutputObserver），排查记录写一行；
//   - 超过模型单轮上限、又不接着写下一轮：只发到单轮上限为止，在请求日志写一行。
//
// 都按这次选中账户的模型目录与通道判断，编码本身不看这里（见 applyOutputFloor、encodeGenerationConfig）

type raisedOutputContextKey struct{}

// ContextWithRaisedOutputObserver 接收每次尝试（换号的各次尝试、改用其他模型）最大输出被下限提高到的实际值，没有提高时为 0；
// 选中账户之后、发送之前报告一次
func ContextWithRaisedOutputObserver(ctx context.Context, observer func(raised int64)) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, raisedOutputContextKey{}, observer)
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

// outputTruncated 判断客户端给出的最大输出超过模型单轮上限、这次又不接着写下一轮（plan 为 long-、full- 的续写计划；抗截断关闭的 long- 与按官网分段的
// 普通请求只在 Playground 续写，见 newLegacyLongPlan）：客户端最多只能收到单轮上限那么多
func outputTruncated(request GenerateRequest, entry modelEntry, channel Channel, interaction bool, plan *longOutputPlan) bool {
	client, limit := request.Config.MaxOutputTokens, entry.defaults.MaxOutputTokens
	if client == nil || limit <= 0 || *client <= limit || entry.defaults.NoMaxOutputTokens {
		return false
	}
	if plan != nil {
		return !plan.extend
	}
	if interaction || channel == ChannelBuild {
		return true
	}
	_, wire := playgroundWireRequest(request, entry)
	legacy, _ := newLegacyLongPlan(wire, entry.defaults, entry.model.ID)
	return legacy == nil
}

// raisedOutputNote 为最大输出被下限提高时写进排查记录的说明
func raisedOutputNote(client, raised int64) string {
	return fmt.Sprintf("客户端设置的最大输出 %d 低于下限，发送时已提高到 %d（不超过模型上限）", client, raised)
}

// truncatedOutputInfo 为客户端的最大输出被截到模型单轮上限时写进请求日志的一行（INFO，见 docs/logging.md “API 请求”一节）
func truncatedOutputInfo(client, limit int64) string {
	return fmt.Sprintf("客户端最大输出 %d 超过模型单轮上限 %d，按 %d 发送（官网分段只在 Playground、能力码 91 的模型上进行）", client, limit, limit)
}

// reportOutputLimit 在选中账户、定下通道与续写计划之后报告这次发送的最大输出（见文件开头）。同样的一行每个请求只写一次（guard 为请求的同因护栏状态，
// 换号的各次尝试与改用其他模型共用）
func reportOutputLimit(
	ctx context.Context, request GenerateRequest, entry modelEntry, channel Channel, interaction bool, plan *longOutputPlan, guard *SameCauseGuard,
) {
	raised := raisedOutputLimit(request, entry.defaults, interaction)
	if observer, _ := ctx.Value(raisedOutputContextKey{}).(func(int64)); observer != nil {
		observer(raised)
	}
	if raised > 0 {
		if note := raisedOutputNote(*request.Config.MaxOutputTokens, raised); guard.noteOnce(note) {
			TraceFromContext(ctx).Note(note)
		}
	}
	if outputTruncated(request, entry, channel, interaction, plan) {
		if info := truncatedOutputInfo(*request.Config.MaxOutputTokens, entry.defaults.MaxOutputTokens); guard.noteOnce(info) {
			ReportRequestInfo(ctx, info)
		}
	}
}
