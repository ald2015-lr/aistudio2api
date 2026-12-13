package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 救援时换号（第 7 步，docs/anti-truncation.md 3.12；所有者第 22 条）的生成服务一侧，本期为 full- 的扣住阶段（long- 已交出后的续写运行在后续子步）：
//   - 生成服务（aistudio 的续写循环）在 full- 扣住期间已得到可见正文后，某一轮因 429（额度类）、401（登录失效）或发出前被由 429 写入的额度类冷却拦下
//     而请求允许换号（GenerateRequest.ResumeSwitch，3.12.4：指定账号、带已上传文件、Interaction 带图绑定、借自补充池的跨号池账号不允许）时，先报告
//     “准备换号”的进度（只写日志），再交出 *aistudio.ResumableError（续写状态 + 原因），它就是这次尝试的首个事件错误；
//   - 换号循环（generateForModel）认出它：账号状态只处理一次（4xx 证据一行、401 照常复核、额度 429 写一次冷却且不升档、端口限流计数与坏号记忆各记一次，
//     3.12.2 共同部分第 3 条），被换下的账号留在排除名单里，续写状态挂到之后每次尝试的 request.Resume 上（每次尝试开头恢复 request.Contents 不影响它），
//     带它的尝试一律限定 Playground；新账号选到后写一行“救援换号”（resumeSwitchMessage）。换号次数以状态里的 2 次为准，循环原有的额度换号上限、
//     登录失效换号上限与每请求 8 个账号的上限同时生效，先到先停；
//   - 循环以任何错误结束而带着续写状态时，不走写错误事件的出口、不改用其他模型（MODEL_FALLBACKS）：失败方式 partial 时把状态里的已写内容、
//     合并用量与 max_tokens 结束（provider_finish_reason=interrupted）交给下游，error 时按 *aistudio.AntiTruncationFailedError 结束（finishResumeState）；
//   - 换到的账号一个字都没写出就以不换号的错误体面结束（续写失败进度带 NoOwnOutput）：这个账号按首事件错误的规则处理一次（见
//     continuationFailureState），换号循环不记它的成功侧（resumeNoOutput）；
//   - 账本 account 列与访问日志的目标账号是最后一个账号（换不成时为最后一个出过字的账号），之前的账号在 attempts 里；recovery 触发码 switch；
//     换号接着写完时请求日志的生成速度从第一个账号扣住第一个上游事件起算。

// resumeSwitchAllowed 判断这次尝试的请求允许救援换号（docs/anti-truncation.md 3.12.4）：只有不固定账号的请求（unbound：指定账号、带已上传文件的
// 请求不允许，文件在原账号的 Drive 上）；Interaction 带图绑定（interaction）不允许；租约借自补充池的跨号池账号（borrowed 且 cross）不允许。只能经 Build
// 处理的请求（buildOnly）由调用方另外排除。降级判定请求不在此列（默认配置下最常用的模型都在降级判定里，排除它等于第 22 条不生效；换号循环本来就对它
// 换号，只是不借补充池）
func resumeSwitchAllowed(unbound, interaction, borrowed, cross bool) bool {
	return unbound && !interaction && !(borrowed && cross)
}

// resumeNoOutput 判断这次尝试带着续写状态、新账号一个字都没有就以续写失败结束（aistudio.ContinuationProgress.NoOwnOutput）：交出的是之前账号写的
// 内容，这个账号已按首事件错误的规则处理过一次（见 continuationFailureState），换号循环不记它的成功侧
func resumeNoOutput(request aistudio.GenerateRequest, signals *continuationSignals) bool {
	return request.Resume != nil && signals != nil && signals.noOwnOutput.Load()
}

// resumeSwitchMessage 为救援换号的那一行（docs/anti-truncation.md 3.12.5，WARN）：from 为原账号、to 为新账号（都按管理页的显示名，不写密码与代理凭据）
func resumeSwitchMessage(switched *aistudio.ResumableError, from string, to string) string {
	return fmt.Sprintf("救援换号 | 第 %d 轮 | 原账号=%s | 原因=%s | 已输出=%d 字节 | 新账号=%s",
		switched.Round, from, switched.Reason, switched.Bytes, to)
}

// antiTruncationEnded 判断错误是抗截断已经给出的最终结果（按失败方式 error 返回的 *aistudio.AntiTruncationFailedError）：带着续写状态的尝试以它结束时
// 照它返回（接手的那次 Generate 已按判定表结束），不再交出更早的续写状态里的内容
func antiTruncationEnded(err error) bool {
	var failed *aistudio.AntiTruncationFailedError
	return errors.As(err, &failed)
}

// finishResumeState 在换号循环以错误结束而请求带着续写状态时按失败方式结束（docs/anti-truncation.md 3.12.2 full- 第 3 条）：写一行
// `救援换号 | 未换成：<原因>，交出已写内容`（WARN）、抗截断的最终结果行与账本 recovery；partial 时把状态里扣住的已写内容（之前各轮的正文与来源）、
// 合并用量与 max_tokens 结束（ProviderReason=interrupted）交给下游，返回 delivered 为真（调用方照成功结束登记、关闭事件流）；error 时返回
// *aistudio.AntiTruncationFailedError（调用方按错误出口结束，对外 502）。err 为循环的结束错误，outputLabel、outputChannel 为最后一个出过字的账号与
// 它的通道。交出时与 forwardEvents 的收尾口径相同：有正文时写回复指纹（账本 reply_hash 与重复回复检测）、交出观测经降级判定的闸门写
// （判定为降级时按闸门实际放给协议层的内容），返回降级判定的拒绝（rejected，不为空时调用方按失败登记、写进访问日志的错误）
func (service *trackedService) finishResumeState(
	clientCtx context.Context, requestCtx context.Context, requestID string, modelID string, resume *aistudio.ResumeState,
	outputLabel string, outputChannel string, err error, destination chan<- aistudio.Event, startedAt time.Time, diag *generationDiagnostics,
) (delivered bool, rejected error, failed error) {
	reason := progressReason(err)
	events, progress, failErr := resume.GiveUp(reason, err)
	ending := "交出已写内容"
	if failErr != nil {
		ending = "按配置返回错误"
	}
	message := "救援换号 | 未换成：" + reason + "，" + ending
	trace := aistudio.TraceFromContext(requestCtx)
	trace.Note(message)
	service.requests.logRequestProgress(requestID, "service", "WARN", message)
	api.SetAccessLogRecovery(requestCtx, progress.Round, progress.Recovery)
	if level, line := recoveryResultMessage(progress); line != "" {
		service.requests.logRequestProgress(requestID, "service", level, line)
	}
	if failErr != nil {
		return false, nil, failErr
	}
	if outputLabel != "" {
		// 用量全记在最后一个出过字的账号名下（之前的账号在 attempts 里）
		api.SetAccessLogTarget(requestCtx, modelID, outputLabel)
	}
	api.SetAccessLogFirstEvent(requestCtx, time.Since(startedAt))
	outcome := newReplyOutcome()
	guard := diag.guard()
	var usage *aistudio.Usage
	// replyDigest 对回复正文计算指纹（与 forwardEvents 相同，不保存内容本身）
	replyDigest := sha256.New()
	replyBytes, contentEvents := 0, 0
	for _, event := range events {
		if event.ProviderModel == "" {
			// 与生成服务交出的事件一样标上请求的模型（扣住的事件在放出时才标）
			event.ProviderModel = modelID
		}
		switch event.Kind {
		case aistudio.EventText:
			contentEvents++
			replyDigest.Write([]byte(event.Text))
			replyBytes += len(event.Text)
			outcome.write(event.Text)
		case aistudio.EventUsage:
			usage = event.Usage
		case aistudio.EventFinish:
			api.SetAccessLogFinishReason(requestCtx, event.FinishReason)
			if contentEvents > 0 {
				replyHash := hex.EncodeToString(replyDigest.Sum(nil))[:12]
				api.SetAccessLogReplyHash(requestCtx, replyHash)
				service.recordReplyFingerprint(requestID, outputLabel, outputChannel, modelID, replyHash, replyBytes, usage, diag, trace != nil)
			}
		}
		outcome.delivered = outcome.delivered || deliversContent(event)
		select {
		case destination <- event:
		case <-clientCtx.Done():
			return true, nil, nil
		}
	}
	api.SetAccessLogGenerationResult(requestCtx, usage, 0)
	api.SetAccessLogFirstOutput(requestCtx, time.Time{})
	guard.publishDelivery(requestCtx, outcome.delivered, outcome.bytes, outcome.tail())
	return true, guard.rejection(), nil
}
