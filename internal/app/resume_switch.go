package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 救援时换号（第 7 步，docs/anti-truncation.md 3.12；所有者第 22 条）的生成服务一侧。full- 的扣住阶段（at7a）：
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
//   - 拦截换号（ANTI_TRUNCATION_BLOCK_SWITCH，默认关闭，docs/anti-truncation.md 3.12、3.14.6）：内容类拦截救援阶梯第 4 级改在新账号上发时，
//     ResumableError.Cause 为 *aistudio.BlockedSwitchError（不是账号失败）。换号循环认它可以换号（retryableGenerateAccountError），旧账号照“正常响应”
//     记成功侧：不冷却、不复核、不记 4xx 证据、不计连续失败、不退避、不计出口失败，下一次选号只用已启动的 Worker，运行日志不写“账号切换”；
//     “准备换号”一行写“被上游拦截，准备换号接着写”，“救援换号”一行的原因为“上游拦截（<原因>）”。long- 的转发不经 settleStreamError。
//
// long- 已交出后（at7b，3.12.2 long- 部分与“不推荐的备选”：不在同一个 Generate 内换租约，一次 Generate 仍对应一个租约）：
//   - 生成服务交出的 *aistudio.ResumableError 是流内错误，forwardEvents 不转发：按 settleStreamError 处理旧账号一次（不升档；4xx 证据一行、401 复核一次、
//     端口限流计数与坏号记忆各记一次），读完旧事件流、释放旧租约，返回“需要续写”（relayCarry：续写状态与这次转发的累计）；请求级的取消、访问日志的
//     结果字段、请求登记的结束与关闭事件流都不做；
//   - generateForModel 补一条失败的尝试记录，照 MODEL_FALLBACKS 的先例再调用一次自己（续写运行，longRelay）：同一个 destination 与 requestCtx，续写状态
//     挂在尝试上（一律限定 Playground），之前取得过租约的账号显式排除并计入每请求 8 个账号的上限，登录失效与额度换号的计数接着算；只试一个新账号
//     （429 可能是出口限流，3.12.3），只用已启动的 Worker，不再结算流式响应头的等待，不改用其他模型；选号失败、过载刹车拒绝或换号上限用完时不按错误
//     结束，交出合并用量并标“没写完”（finishResumeState，写 `救援换号 | 未换成：<原因>，交出已写内容`）；新账号还没交出首个事件就又因账号失败交出
//     续写状态时（续写状态里计一次换号）再开一次续写运行；
//   - 续写运行的 forwardEvents 以“续写模式”进入（relayCarry）：工具调用数、回复指纹、可见正文字节数与事件数、首个分块时间与交出观测接着累计，
//     首事件时间不覆盖，用量不累计（新一次交出的用量已含续写状态里的合并用量），ABNORMAL_FINISH_ERROR 的闸门不再生效，降级判定接到新租约上，
//     本请求已有正文、上游静默按阈值查；客户端只看到一条回复。

// relayCarry 为 long- 已交出后的救援换号在各次转发之间接着累计的东西（docs/anti-truncation.md 3.12.2 long- 第 4 点“续写模式”）：forwardEvents 需要
// 续写时返回（switched 为交出续写状态的错误），续写运行的 forwardEvents 从它接着算。各次转发与续写运行先后进行，不并发
type relayCarry struct {
	switched *aistudio.ResumableError
	// toolCalls 为已交出的客户端函数调用数，replyDigest 为回复正文的指纹（不保存内容），replyBytes、contentEvents、reasoningEvents 为可见正文字节数、
	// 正文与思考事件数
	toolCalls, replyBytes, contentEvents, reasoningEvents int
	replyDigest                                           hash.Hash
	// firstChunkAt 为第一个上游分块到达的时刻（生成速度从它起算），laterOutput 为之后还有交出内容的分块
	firstChunkAt time.Time
	laterOutput  bool
	// outcome 为交给下游的回复的抗截断观测（见 reply_tail.go），upstreamBytes 为之前各次转发的上游网络字节
	outcome       *replyOutcome
	upstreamBytes int64
}

// longRelay 为交给 long- 续写运行的东西（docs/anti-truncation.md 3.12.2 long- 部分、3.12.3，见 generateForModel）
type longRelay struct {
	// switched 为交出续写状态的错误（State 为续写状态；Round、Reason、Bytes 写“救援换号”那一行），from、fromID 为它的账号（显示名与 ID）
	switched     *aistudio.ResumableError
	from, fromID string
	// counted 为 switched 已由换号循环按首事件错误计入登录失效与额度换号的计数（续写运行的新账号还没交出首个事件就又失败）；为假时（转发收到的流内
	// 错误）续写运行开始时补计（countRelayedSwitch）
	counted bool
	// label、channel 为最后一个出过字的账号与通道（换不成时账本 account 列与访问日志的目标账号、回复指纹）
	label, channel string
	// tried 为本请求之前各次运行取得过租约的不同账号：续写运行显式放进排除名单，并计入每请求 generateSwitchCeiling 个账号的上限
	tried map[string]struct{}
	// authFailures、quota 为之前各次运行的登录失效次数与额度失败计数（每请求的登录失效换号上限与额度换号上限照常生效）
	authFailures int
	quota        primaryQuotaTracker
	// carry 为各次转发的累计（续写模式）
	carry *relayCarry
}

// relayRequest 返回续写运行用的请求：这次运行的请求，内容恢复成这次运行每次尝试的起点 contents（originalContents：入口处的签名替换、恢复媒体换回
// 链接等整理已做，还没有按租约改写。尝试里内联附件已上传到旧账号的 Drive、改写成它的临时副本引用，旧转发返回时这些副本已清理，新账号也读不到；
// 续写运行在新账号上重新上传，与换号循环每次尝试开头恢复内容相同），账号恢复成入口时的（续写运行只给不固定账号的请求，入口时为空），续写状态与
// 允许换号由续写运行的尝试重新挂上
func relayRequest(request aistudio.GenerateRequest, entry aistudio.GenerateRequest, contents []aistudio.Content) aistudio.GenerateRequest {
	request.Contents = contents
	request.AccountID, request.Resume, request.ResumeSwitch = entry.AccountID, nil, false
	return request
}

// relayUpstreamBytes 返回续写运行收尾时访问日志的上游网络字节：之前各次转发的累计加上这次运行最后一次尝试的（relay 为 nil 时只有这次尝试的）
func relayUpstreamBytes(relay *longRelay, activity *upstreamActivity) int64 {
	var total int64
	if relay != nil && relay.carry != nil {
		total = relay.carry.upstreamBytes
	}
	if activity != nil {
		total += activity.bytes.Load()
	}
	return total
}

// resumeSwitchAllowed 判断这次尝试的请求允许救援换号（docs/anti-truncation.md 3.12.4，long-、full- 相同）：只有不固定账号的请求（unbound：指定账号、带已上传文件的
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

// finishResumeState 在换号循环以错误结束而请求带着续写状态时按失败方式结束（docs/anti-truncation.md 3.12.2 full- 第 3 条与 long- 续写运行）：写一行
// `救援换号 | 未换成：<原因>，交出已写内容`（WARN）、抗截断的最终结果行与账本 recovery；partial 时把状态里扣住的已写内容（之前各轮的正文与来源）、
// 合并用量与 max_tokens 结束（ProviderReason=interrupted）交给下游，返回 delivered 为真（调用方照成功结束登记、关闭事件流）；error 时返回
// *aistudio.AntiTruncationFailedError（调用方按错误出口结束，对外 502）。err 为循环的结束错误，outputLabel、outputChannel 为最后一个出过字的账号与
// 它的通道。交出时与 forwardEvents 的收尾口径相同：有正文时写回复指纹（账本 reply_hash 与重复回复检测）、交出观测经降级判定的闸门写
// （判定为降级时按闸门实际放给协议层的内容），返回降级判定的拒绝（rejected，不为空时调用方按失败登记、写进访问日志的错误）。
// carry 不为 nil 时为 long- 的续写运行：之前各轮早已交给客户端（状态里没有扣住的内容），回复指纹、交出观测、工具调用数与生成速度接着之前各次转发的
// 累计，首事件时间不改
func (service *trackedService) finishResumeState(
	clientCtx context.Context, requestCtx context.Context, requestID string, modelID string, resume *aistudio.ResumeState,
	outputLabel string, outputChannel string, err error, destination chan<- aistudio.Event, startedAt time.Time, diag *generationDiagnostics,
	carry *relayCarry,
) (delivered bool, rejected error, failed error) {
	reason := progressReason(err)
	events, progress, failErr := resume.GiveUp(requestCtx, reason, err)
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
	outcome := newReplyOutcome(diag.replyPrefill())
	guard := diag.guard()
	var usage *aistudio.Usage
	// replyDigest 对回复正文计算指纹（与 forwardEvents 相同，不保存内容本身）
	var replyDigest hash.Hash = sha256.New()
	replyBytes, contentEvents, toolCalls := 0, 0, 0
	var firstChunkAt time.Time
	laterOutput := false
	if carry != nil {
		// long- 续写运行：客户端早已收到之前各轮（首事件时间不改），指纹与观测按整条回复接着算
		outcome, replyDigest, replyBytes, contentEvents, toolCalls = carry.outcome, carry.replyDigest, carry.replyBytes, carry.contentEvents, carry.toolCalls
		firstChunkAt, laterOutput = carry.firstChunkAt, carry.laterOutput
	} else {
		api.SetAccessLogFirstEvent(requestCtx, time.Since(startedAt))
	}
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
		case aistudio.EventToolCall:
			if event.ToolCall != nil {
				outcome.noteCall()
			}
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
		laterOutput = laterOutput || !firstChunkAt.IsZero() && deliversContent(event)
		select {
		case destination <- event:
		case <-clientCtx.Done():
			return true, nil, nil
		}
	}
	api.SetAccessLogGenerationResult(requestCtx, usage, toolCalls)
	if carry != nil && laterOutput && !diag.hiddenThinkingTokens(usage) {
		// 与 forwardEvents 的 publishFirstOutput 相同：生成速度从第一个分块起算
		api.SetAccessLogFirstOutput(requestCtx, firstChunkAt)
	} else {
		api.SetAccessLogFirstOutput(requestCtx, time.Time{})
	}
	guard.publishDelivery(requestCtx, outcome.delivered, outcome.bytes, outcome.tail(), outcome.kind())
	return true, guard.rejection(), nil
}
