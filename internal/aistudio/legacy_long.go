package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

// 抗截断关闭（ANTI_TRUNCATION_ENABLED=false，AntiTruncationOptions.Disabled）时 long- 请求的自动续写：与抗截断之前（docs/anti-truncation.md 第 2 步
// 之前）的规则逐字节相同，代码按那时的 continuation.go 冻结，不随抗截断的改动变化（docs/anti-truncation.md 3.2.3：“long- 回到现在的行为，只在写到
// 单轮上限时续写”）：
//
//   - 只在 Playground GenerateContent 通道续写（Build 与 Interaction 按普通请求处理），整个过程在同一个租约上完成，不换号；
//   - 官网续写（能力码 91）照官网分段；模拟续写只在本轮以 max_tokens 结束、有新的正文且没有工具调用、代码执行、媒体与搜索来源时把已输出的正文
//     作为模型轮再发一轮（补用户消息方式补 PrefillContinuationPrompt），新一轮开头与已输出正文末尾重复的部分去掉（legacySeamGuard）；
//     结构化输出、带 Google 内置工具、总上限不超过单轮上限时不续写（按普通请求发送，报告一次原因）；
//   - 总上限与抗截断开着时相同（longOutputTotal：固定取 LONG_OUTPUT_MAX_TOKENS，客户端给出的最大输出不改变它；所有者 12-23 改，抗截断之前以客户端
//     的值为准）：不续写、只发一轮时同样按它发送，不按客户端的值（见 legacySingleRequest）。这里没有救援轮，也就没有白耗的输出：第二轮起失败就结束，
//     客户端还没收到内容时整个请求重来、总上限从头算；
//   - 第一轮失败与普通请求相同；第二轮起发送失败或输出中途失败时不报错，交出已输出的内容，按 max_tokens 结束（不附 provider_finish_reason）。
//     客户端还没收到任何内容时例外（必须调用工具而扣着的内容不交出、只写了不返回的思考）：没有内容可交，把错误交回 Generate，照第一轮失败处理（同账号
//     重新生成，或由生成服务冷却、换号、报错，见 legacyHandBackRound；抗截断之前这时按 max_tokens 结束，必须调用工具的请求因此变成 502）；
//   - 不加结束标记、不包裹、不发救援轮、不加工具说明、不按空回复或只有思考重新生成、完成帧之后的流尾报错照普通请求处理，都与普通请求相同
//     （Generate 对这样的请求不建续写计划，longOutputRounds.antiTruncation 为假，见 generate.go）；
//   - 续写判断上唯一的例外是安全边界：本来要发延长轮而本轮最后一个带内容的帧形态异常（策略提示帧嫌疑，见 frame_shape.go）时不发（见
//     legacyPolicyFrameStop），本来就不续写的轮次原因照抗截断之前写。
//     明确拦截的结束原因（SAFETY 等）本来就不是 max_tokens，不续写，与那时相同；
//   - 用量上唯一的例外是官网续写第二轮起上游没有给出用量的一轮（中途出错或正常写完）：按模拟方式并入，合并后保留之前各轮的输入（那时输入变成 0，见
//     decodeLegacyLongRounds 的 mergeRound）；
//   - 官网续写各轮的搜索来源与引用带轮次，非流式的 Gemini 回复合并各轮的来源（那时只留最后一轮的），与续写循环相同。
//
// 不带前缀、客户端最大输出超过 32768 的请求在能力码 91 的模型上也走这里的官网续写分支（与官网 Output length 超过 32768 时相同，见
// PlainOfficialCandidate、plainOfficialRequest）：编码、续写判断、第二轮起失败的处理与用量合并都与抗截断关闭的 long- 相同，与两个开关
// （LONG_OUTPUT_ENABLED、ANTI_TRUNCATION_ENABLED）无关；不同的只有三处：总上限封顶在 plainOfficialTotalTokens（客户端给得再大也一样，见
// newLegacyLongPlan）；建不出计划时不报告原因，按普通请求发送；写了几段之后客户端仍没收到任何内容时（必须调用工具却一直没有调用等），与只发一段的
// 普通请求一样照常判断要不要重新生成，long- 则按续写已发第二轮不再重新生成
//
// 抗截断开着时（默认）long- 走 continuation.go 的续写循环；full- 请求在抗截断关闭时由生成服务去掉标记，不会走到这里

// legacyPolicyFrameStop 为抗截断关闭的 long- 本来要发延长轮、而本轮最后一个带内容的帧形态异常（策略提示帧嫌疑）时不续写的原因（写进每轮进度
// 与中断记录的下一步）。抗截断关闭时的安全边界：明确拦截不续写、策略提示帧嫌疑不发延长轮，这是续写判断上与抗截断之前不同的唯一一处（抗截断之前只按
// 结束原因判断，以 max_tokens 结束时照样续写）；本来就不续写的轮次（stop 写完、工具调用、达到总上限等）原因照抗截断之前写
const legacyPolicyFrameStop = "本轮最后一个带内容的帧形态异常（策略提示帧嫌疑），不续写"

// legacyLongRequest 判断请求按抗截断之前的规则续写：只带 long-（不带 full-）且抗截断关闭
func legacyLongRequest(request GenerateRequest) bool {
	return request.LongOutput && !request.FullOutput && request.AntiTruncation != nil && request.AntiTruncation.Disabled
}

// PlainOfficialCandidate 判断请求可能按官网分段续写（不看模型目录，生成服务据此决定挂不挂续写进度的接收方）：不带 long-、full-（含被开关去掉前缀、
// 按普通请求处理的），客户端给出的最大输出（套用最大输出下限之前的原值）超过官网每段的 32768。是否真的分段还要看发送的通道与模型目录
// （见 plainOfficialRequest、newLegacyLongPlan）
func PlainOfficialCandidate(request GenerateRequest) bool {
	return !request.LongOutput && !request.FullOutput && request.Config.MaxOutputTokens != nil &&
		*request.Config.MaxOutputTokens > continuationRoundTokens
}

// plainOfficialRequest 判断不带前缀的请求按官网分段续写：PlainOfficialCandidate 且模型有官网续写能力（能力码 91）。只在 Playground 发送时判断（见
// sendPlayground）：Build 的编码没有 field 46 与续写 token，照旧截到模型目录的单轮上限、只发一轮
func plainOfficialRequest(request GenerateRequest, defaults GenerationDefaults) bool {
	return PlainOfficialCandidate(request) && defaults.ContinuedOutputTokens > 0
}

// plainOfficialTotalTokens 为按官网分段的普通请求的输出总上限：客户端给得再大也只写到这里（单轮上限本身更高的模型按单轮上限，见
// newLegacyLongPlan）。固定值，不随 LONG_OUTPUT_MAX_TOKENS 变
const plainOfficialTotalTokens int64 = 65536

// legacyLongPlan 为抗截断关闭的 long- 请求与按官网分段的普通请求（见 plainOfficialRequest，official 恒为真）的续写计划
type legacyLongPlan struct {
	official bool
	// model 为目录模型 ID（原生续写的名单、拒绝记忆与准入的冷却范围都按它）
	model string
	// total 为输出总上限（正文与思考合计）；roundLimit 为单轮上限（官网续写为 32768，模拟续写为模型目录的输出上限）
	total, roundLimit int64
	// prefill 为模拟续写下一轮原样以模型轮结尾（能原生预填充的模型；上游拒绝后改为假）
	prefill bool
}

// newLegacyLongPlan 按请求与模型目录生成续写计划（modelID 为目录模型 ID）；不续写时返回 nil 与原因（按普通请求发送，long- 的最大输出另见
// legacySingleRequest）：不是抗截断关闭的 long- 请求、也不是按官网分段的普通请求（原因为空），见 longOutputUnsupported，以及总上限不超过单轮上限
// （LONG_OUTPUT_MAX_TOKENS 为 0 或不超过单轮上限）。模拟续写另外不用于结构化输出（JSON 模式或 response schema：
// 上游按约束解码要求回复从头就是一个完整的 JSON，第二轮不会接着写半截的 JSON）与带 Google 内置工具的请求（来源列表、引用位置与工具结果
// 按单轮给出）；官网续写由上游接着同一次生成往下写，不受这两条影响。官网续写总上限超过 32768 就分轮（与官网 Output length 超过 32768 时相同）。
// long- 的总上限见 longOutputTotal，与客户端给出的最大输出无关；按官网分段的普通请求总上限为客户端的值，封顶在 plainOfficialTotalTokens（单轮上限更高
// 的模型为单轮上限）
func newLegacyLongPlan(request GenerateRequest, defaults GenerationDefaults, modelID string) (*legacyLongPlan, string) {
	if !legacyLongRequest(request) && !plainOfficialRequest(request, defaults) {
		return nil, ""
	}
	config := request.Config
	if skip := longOutputUnsupported(config, defaults); skip != "" {
		return nil, skip
	}
	if !legacyLongRequest(request) {
		// 客户端给出的最大输出按普通请求的规则先套用最大输出下限（MIN_OUTPUT_TOKENS，不超过模型单轮上限），再封顶
		config = applyOutputFloor(config, request.MinOutputTokens, defaults.MaxOutputTokens)
		total := min(*config.MaxOutputTokens, max(defaults.MaxOutputTokens, min(defaults.ContinuedOutputTokens, plainOfficialTotalTokens)))
		if total <= continuationRoundTokens {
			return nil, fmt.Sprintf("总上限 %d 不超过官网续写的单轮上限 %d", total, continuationRoundTokens)
		}
		return &legacyLongPlan{official: true, model: modelID, total: total, roundLimit: continuationRoundTokens}, ""
	}
	if request.LongOutputDefaultTokens <= 0 {
		return nil, "LONG_OUTPUT_MAX_TOKENS=0（不延长）"
	}
	if defaults.ContinuedOutputTokens > 0 {
		total := officialOutputTotal(request, defaults)
		if total <= continuationRoundTokens {
			return nil, fmt.Sprintf("总上限 %d 不超过官网续写的单轮上限 %d", total, continuationRoundTokens)
		}
		return &legacyLongPlan{official: true, model: modelID, total: total, roundLimit: continuationRoundTokens}, ""
	}
	if structuredOutput(config) {
		return nil, "结构化输出（JSON Schema 或 JSON 模式）不能模拟续写"
	}
	if len(request.Tools.Google) > 0 || request.Tools.GoogleSearch != nil {
		return nil, "请求带 Google 内置工具（联网搜索、URL Context、地图、代码执行），来源与引用位置按单轮给出，不能模拟续写"
	}
	total := longOutputTotal(request, defaults)
	if total <= defaults.MaxOutputTokens {
		return nil, fmt.Sprintf("总上限 %d 不超过模型单轮上限 %d", total, defaults.MaxOutputTokens)
	}
	// 原样以模型轮结尾与客户端预填充共用名单与拒绝记忆（prefill.go）：近期在 Playground 被拒过的模型直接补用户消息
	prefill := NativePrefillModel(modelID) && !prefillRecentlyRejected(ChannelPlayground, modelID, time.Now())
	return &legacyLongPlan{model: modelID, total: total, roundLimit: defaults.MaxOutputTokens, prefill: prefill}, ""
}

// legacySingleLimit 返回抗截断关闭的 long- 请求建不出续写计划、只发一轮时的最大输出：min(单轮上限, 总上限)，与客户端给出的最大输出无关；
// longOutputUnsupported 的情形照普通请求（客户端的值），为 0
func legacySingleLimit(request GenerateRequest, defaults GenerationDefaults) int64 {
	if !legacyLongRequest(request) || longOutputUnsupported(request.Config, defaults) != "" {
		return 0
	}
	return min(longOutputTotal(request, defaults), defaults.MaxOutputTokens)
}

// legacySingleRequest 返回抗截断关闭的 long- 请求只发一轮时的请求：最大输出改为 legacySingleLimit，其余与普通请求相同
func legacySingleRequest(request GenerateRequest, defaults GenerationDefaults) GenerateRequest {
	if limit := legacySingleLimit(request, defaults); limit > 0 {
		request.Config.MaxOutputTokens = &limit
		request.MinOutputTokens = 0
	}
	return request
}

// mode 返回续写方式
func (plan *legacyLongPlan) mode() string {
	if plan.official {
		return ContinuationOfficial
	}
	return ContinuationSimulated
}

// prefillMode 返回模拟续写下一轮的接续方式
func (plan *legacyLongPlan) prefillMode() string {
	if plan.official {
		return ""
	}
	if plan.prefill {
		return ContinuationPrefillNative
	}
	return ContinuationPrefillPrompt
}

// firstRequest 返回第一轮的请求：官网续写按第 0 轮编码；模拟续写第一轮的输出上限为 min(单轮上限, 总上限)（与普通请求按模型上限发送相同）
func (plan *legacyLongPlan) firstRequest(request GenerateRequest) GenerateRequest {
	if plan.official {
		request.continuation = &officialContinuation{total: plan.total}
		return request
	}
	limit := min(plan.roundLimit, plan.total)
	request.Config.MaxOutputTokens = &limit
	request.MinOutputTokens = 0
	return request
}

// officialRound 返回官网续写第 round 轮（从 0 计）的请求
func (plan *legacyLongPlan) officialRound(request GenerateRequest, round int, token string) GenerateRequest {
	request.continuation = &officialContinuation{round: round, token: token, total: plan.total}
	return request
}

// simulatedRound 返回模拟续写下一轮的请求：已输出的正文作为模型轮接在历史末尾（历史本来以模型轮结尾时并进那一轮），
// 不能原生预填充时再补一条请模型接着写的用户消息（PrefillContinuationPrompt）；输出上限为 limit，思考强度降到最低
func (plan *legacyLongPlan) simulatedRound(request GenerateRequest, text string, limit int64) GenerateRequest {
	contents := slices.Clone(request.Contents)
	if count := len(contents); count > 0 && contents[count-1].Role == RoleAssistant {
		last := contents[count-1]
		last.Parts = append(slices.Clone(last.Parts), Part{Text: text})
		contents[count-1] = last
	} else {
		contents = append(contents, Content{Role: RoleAssistant, Parts: []Part{{Text: text}}})
	}
	if !plan.prefill {
		contents = append(contents, Content{Role: RoleUser, Parts: []Part{{Text: PrefillContinuationPrompt}}})
	}
	request.Contents = contents
	request.Config.MaxOutputTokens = &limit
	request.MinOutputTokens = 0
	request.Config = lowerContinuationThinking(request.Config)
	return request
}

// legacySeamGuard 为模拟续写新一轮开头的接缝处理：扣住开头最多 seamWindow 字节的正文，与已输出正文的末尾比对，去掉重复的部分后放行
// （只按末尾重叠，不做 seam.go 的其他规则）
type legacySeamGuard struct {
	tail    string
	pending strings.Builder
	// held 为最后一个被扣住的正文事件（放行时沿用它的模型名与累计正文数）
	held   Event
	active bool
	// trimmed 为比对后去掉的重复字节数（本轮正文开头与已输出正文末尾相同的部分）
	trimmed int
}

// newLegacySeamGuard 以已输出正文的末尾（最多 seamWindow 字节）建立接缝处理
func newLegacySeamGuard(text string) *legacySeamGuard {
	if len(text) > seamWindow {
		text = text[len(text)-seamWindow:]
	}
	return &legacySeamGuard{tail: text, active: text != ""}
}

// hold 扣住一个正文事件，返回是否已凑够比对窗口
func (seam *legacySeamGuard) hold(event Event) bool {
	seam.pending.WriteString(event.Text)
	seam.held = event
	return seam.pending.Len() >= seamWindow
}

// release 比对并返回放行的正文事件（没有可放行的正文时 ok 为假）；之后不再扣住
func (seam *legacySeamGuard) release() (Event, bool) {
	if !seam.active {
		return Event{}, false
	}
	seam.active = false
	text := seam.pending.String()
	seam.pending.Reset()
	if text == "" {
		return Event{}, false
	}
	seam.trimmed = seamOverlap(seam.tail, text)
	text = text[seam.trimmed:]
	if text == "" {
		return Event{}, false
	}
	event := seam.held
	event.Text = text
	return event, true
}

// legacyRound 为续写循环中一轮的观察结果
type legacyRound struct {
	usage  *Usage
	finish *Event
	parts  generatedOutputParts
	// textBytes 为这一轮放行的正文字节数；tools 为有工具调用；otherOutput 为有代码执行或媒体输出；grounding 为有搜索来源
	textBytes   int
	tools       bool
	otherOutput bool
	grounding   bool
	// received 为这一轮收到过用量与结束之外的事件（流尾拒绝原生续写时据此判断这一轮还没有任何输出）
	received bool
}

// usageOrEstimate 返回这一轮的用量：上游没有给出时按本地估算（第一轮估算输入，之后各轮只估算输出）
func (round *legacyRound) usageOrEstimate(request GenerateRequest, first bool) Usage {
	if round.usage != nil {
		return completeOutputTokens(*round.usage)
	}
	estimate := localCompleteUsage(request, round.parts)
	if !first {
		estimate.InputTokens, estimate.ToolTokens = 0, 0
		estimate.TotalTokens = estimate.OutputTokens + estimate.ReasoningTokens
	}
	return *estimate
}

// legacyMayRegenerate 判断只有一轮就结束的第一轮可能被 Generate 重新生成放弃（finish 为这一轮的结束事件，没有时为 nil）：还没向下游交出任何事件
// （自动打开内置工具的观察器扣着的事件按已交出算：不兜底时随后原样放出，与 off 相同），结束原因又是 Generate 因之重新生成的（regenerableFinish），或
// 工具约束要求必须调用（扣住事件时还没交出事件就是还没有调用）；或者观察器扣着的事件在解码结束后还可能兜底放弃这一轮（mayFallback：legacy 不扣思考，
// 扣着的是截住的幽灵调用或代码执行片段；兜底时不写这一轮的轮末报告，免得与随后的 L3 前后矛盾，docs/auto-tools.md 5.5 的口径。只有 commit 不通过——
// 次数用完、准入被拒、期限不够——而没兜底时与“第一轮可能重新生成却没有重新生成”一样不报告）。不看抗截断的空回复、只有思考
func legacyMayRegenerate(rounds *longOutputRounds, finishReason string, finish *Event) bool {
	if rounds == nil {
		return false
	}
	return (!rounds.deliveredOrHeld() && (regenerableFinish(finishReason) || rounds.holdsTools)) || (!rounds.delivered.Load() && rounds.auto.mayFallback(finish))
}

// legacyRoundDecoder 为中断记录读这一轮解码状态的视图：官网续写编码的这一轮不另记“中间帧续写凭证”（抗截断之后才有的观测），其余照 FrameDecoder
type legacyRoundDecoder struct {
	*FrameDecoder
}

func (d legacyRoundDecoder) finishState() roundFinishState {
	state := d.FrameDecoder.finishState()
	state.official, state.midToken = false, 0
	return state
}

// decodeLegacyLongRounds 解码抗截断关闭的 long- 请求（或按官网分段的普通请求）的第一轮并按计划续写（见文件开头说明），各轮输出依次交给 emit；
// 用量与结束事件只在最后发出一次。ctx 为 Generate 的原始上下文（续写的后续轮次在它上面发送），rounds 为本次 Generate 的续写记录；first 为第一轮的
// 响应体（source 读的就是它，Generate 持有，可以为 nil；sendPlayground 已换成只关一次的包装）：发送第二轮之前先关闭它
func (c *Client) decodeLegacyLongRounds(
	ctx context.Context, plan *legacyLongPlan, request GenerateRequest, defaults GenerationDefaults, runtime RequestContext,
	source io.Reader, first io.Closer, emit func(Event) error, rounds *longOutputRounds, firstSent time.Time,
) error {
	// trail 为本次 Generate 的中断记录登记（见 interrupt_record.go）：每一轮解码结束时记一段；roundSent 为当前这一轮的发送时刻
	trail := generationTrailFrom(ctx)
	roundSent := firstSent
	// attached 为第二轮起正在读的这一轮的响应体（关闭时一并注销取消时关闭的登记），请求结束时关闭；reading 记它的读流错误
	var attached io.Closer
	var reading *streamReadFailure
	// plain 为按官网分段的普通请求（不是抗截断关闭的 long-）；unseen 判断客户端还没收到任何内容（自动打开内置工具的观察器扣着的思考随后会放出，
	// 不算）
	plain := !legacyLongRequest(request)
	unseen := func() bool { return !rounds.deliveredOrHeld() }
	rounds.finalSegment = false
	defer func() {
		if attached != nil {
			_ = attached.Close()
		}
	}()
	// closePrevious 在发送下一轮（含模拟续写的预填充被拒、在同一轮内的重发）之前关闭上一轮已读完的响应体：第一轮为 Generate 持有的响应，
	// 第二轮起为 attach 接上的那一轮。每个响应体的底层只关一次（见 onceCloseBody）
	closePrevious := func() {
		switch {
		case attached != nil:
			_ = attached.Close()
			attached = nil
		case first != nil:
			_ = first.Close()
			first = nil
		}
	}
	var merged *Usage
	var text strings.Builder
	// output 为之前各轮的输出 token（正文与思考），计入总上限
	var output int64
	roundLimit := min(plan.roundLimit, plan.total)
	// roundCtx 为第二轮起当前这一轮的上下文（等号池准入、发送与关闭响应体都用它）：生成服务经 ContinuationProgress.Interrupt
	// 结束这一轮时取消它，续写按这一轮失败体面结束；ctx 本身结束（客户端断开、取消）时随之结束
	roundCtx, cancelRound := ctx, context.CancelCauseFunc(func(error) {})
	defer func() { cancelRound(nil) }()
	// roundError 在这一轮被生成服务结束时把错误换成结束的原因（*ContinuationInterruptedError），其他情形原样返回
	roundError := func(err error) error {
		var interrupted *ContinuationInterruptedError
		if roundCtx.Err() != nil && errors.As(context.Cause(roundCtx), &interrupted) {
			return interrupted
		}
		return err
	}
	// handsBack 判断续写的后续轮次以 err 失败时把错误交回 Generate（见 legacyHandBackRound）：客户端还没收到任何内容。这一轮被生成服务结束（本服务的
	// 期限）、续写后的输入超过账号输入上限（请求本身没有超限，不能照输入超限报错）时除外，照旧按 max_tokens 结束
	handsBack := func(err error) bool {
		return unseen() && roundCtx.Err() == nil && !InputTokenLimitError(err)
	}
	// mergeRound 把一轮的用量并入合并用量与累计输出，返回这一轮的用量。官网续写的这一轮上游没有给出读得出的用量（中途出错，或正常写完却没带用量、
	// 用量解不出）时，本地估算只有输出、没有输入，按模拟方式并入，保留之前各轮的输入与总量基准（不然合并后的输入变成 0，交给客户端与账本），与续写
	// 循环相同（见 decodeRounds 的 mergeRound）；给出了用量的官网续写各轮照抗截断之前合并
	mergeRound := func(state *legacyRound, decoder *FrameDecoder, first bool) Usage {
		if state.usage == nil && decoder.usage != nil {
			// 官网续写转入下一轮的这一轮不发用量事件，用量留在解码器里
			usage := *decoder.usage
			state.usage = &usage
		}
		estimated := state.usage == nil
		usage := state.usageOrEstimate(request, first)
		output += usage.OutputTokens + usage.ReasoningTokens
		switch {
		case merged != nil:
			value := mergeContinuedUsage(*merged, usage, plan.official && !estimated)
			merged = &value
		case state.usage != nil:
			value := *state.usage
			merged = &value
		default:
			merged = &usage
		}
		return usage
	}
	// sendRound 发送续写的第 round 轮（从 1 计，至少第 2 轮）：先为租约预占、等号池准入，再发送
	sendRound := func(round int, nextRequest GenerateRequest) (*RPCResponse, error) {
		closePrevious()
		if err := legacyWaitNextRound(roundCtx, plan, round); err != nil {
			return nil, err
		}
		reportContinuation(ctx, ContinuationProgress{Stage: ContinuationSending, Mode: plan.mode(), Round: round, Prefill: plan.prefillMode()})
		roundSent = time.Now()
		return c.sendLongRound(roundCtx, nextRequest, defaults, runtime)
	}
	// prefillRejected 处理模拟续写的这一轮原样以模型轮结尾被上游拒绝（发送时的 HTTP 400 或流尾 400，判断与客户端预填充相同，见 prefill.go）：
	// 记住这个模型与通道，之后各轮与之后的请求直接补用户消息；在这一轮内改为补用户消息重发。返回重发的响应
	prefillRejected := func(round int, cause error) (*RPCResponse, error) {
		plan.prefill = false
		rememberPrefillRejected(ChannelPlayground, plan.model, time.Now())
		ReportRequestNote(ctx, fmt.Sprintf("自动续写第 %d 轮：", round)+prefillFallbackNote(plan.model, ChannelPlayground, cause))
		return sendRound(round, plan.simulatedRound(request, text.String(), roundLimit))
	}
	// attach 把续写一轮的响应接上（上一轮的响应体已在发送这一轮之前关闭）：取消这一轮时关闭它的响应体，发送下一轮之前或整个请求结束时关闭
	attach := func(response *RPCResponse) {
		closePrevious()
		body := newOnceCloseBody(response.Body)
		stopClose := context.AfterFunc(roundCtx, func() {
			_ = body.Close()
		})
		attached = closerFunc(func() error {
			stopClose()
			return body.Close()
		})
		reading = &streamReadFailure{source: streamSource(roundCtx, body)}
		source = reading
	}
	for round := 0; ; round++ {
		decoder := NewFrameDecoder()
		// 各轮共用本请求的解码容错记录：同一种容错整个请求只写一行
		decoder.tolerance = decodeToleranceFrom(ctx)
		if plan.official {
			decoder.continuable = true
			decoder.continueAtMaxTokens = int64(round+1)*continuationRoundTokens < plan.total
		}
		simulatedFollowUp := !plan.official && round > 0
		var seam *legacySeamGuard
		// roundBase 为之前各轮放行的正文字节数（模拟续写的后续轮次据此换算搜索来源里正文片段的位置）
		roundBase := text.Len()
		if simulatedFollowUp {
			seam = newLegacySeamGuard(text.String())
		}
		state := &legacyRound{}
		// tap 统计这一轮解码出的事件（中断记录，第二轮起的思考在丢弃之前统计；后续轮次记为延长轮 e）
		var stage byte
		if round > 0 {
			stage = 'e'
		}
		tap := trail.begin(request, roundSent, stage)
		// emitFailed 为 emit 本身返回了错误（客户端已断开、命中停止序列）：这时原样返回，不按续写失败处理
		emitFailed := false
		pass := func(event Event) error {
			state.parts.observe(event)
			switch event.Kind {
			case EventText:
				state.textBytes += len(event.Text)
				if !plan.official {
					text.WriteString(event.Text)
				}
			case EventToolCall:
				state.tools = true
			case EventMedia, EventExecutableCode, EventCodeExecutionResult:
				state.otherOutput = true
			case EventGrounding:
				state.grounding = true
			}
			if err := emit(event); err != nil {
				emitFailed = true
				return err
			}
			return nil
		}
		releaseSeam := func() error {
			if seam == nil {
				return nil
			}
			event, ok := seam.release()
			if !ok {
				return nil
			}
			return pass(event)
		}
		forward := func(event Event) error {
			tap.observe(event)
			if plan.official && (event.Kind == EventGrounding || event.Kind == EventCitation) {
				// 来源与引用带轮次，协议层的非流式累积按轮次合并（见 Event.Round），与续写循环相同。上游每一段只给本段的来源还是累计，没有抓包核实
				event.Round = round
			}
			switch event.Kind {
			case EventUsage:
				if event.Usage != nil {
					usage := *event.Usage
					state.usage = &usage
				}
				return nil
			case EventFinish:
				finish := event
				state.finish = &finish
				return nil
			}
			state.received = true
			// 各轮上游报告的累计正文数（UpstreamOutputTokens）原样交给降级判定：判定窗口在第一轮内就结束，上游结束时的复核取合并后的用量
			if simulatedFollowUp {
				switch event.Kind {
				case EventReasoning, EventThoughtSignature:
					// 后续轮次的思考与独立签名不输出：思考只保留在第一轮
					return nil
				case EventToolCall:
					// 工具调用的签名保留（下一轮对话发回上游时需要）
				default:
					event.ThoughtSignature = ""
				}
				if event.Kind == EventText && seam.active {
					if seam.hold(event) {
						return releaseSeam()
					}
					return nil
				}
				if err := releaseSeam(); err != nil {
					return err
				}
				if event.Kind == EventGrounding && event.Grounding != nil {
					// 正文片段的位置按本轮正文给出：换算到合并后的正文。有搜索来源的一轮之后不再续写，合并后的回复里最多只有一轮的来源
					event.Grounding = shiftGrounding(*event.Grounding, roundBase-seam.trimmed)
				}
			}
			return pass(event)
		}
		// 流尾 google.rpc 状态在这一轮的帧之后、续写判断之前（DecodeGenerateStream 内）处理：流尾是错误时不论帧里是否要求续写都按错误处理
		err := DecodeGenerateStream(source, decoder, forward)
		if err == nil {
			err = releaseSeam()
		}
		if err == nil {
			err = decoder.End()
		}
		if err == nil {
			// 这一轮的回答已经完整之后才读流中断（见 stream_break.go）：与普通请求一样按这一轮正常结束，写一行 WARN；
			// 这一轮被生成服务结束或请求已结束时交回原错误，照下面这一轮失败的规则处理
			err = settleStreamBreak(roundCtx, decoder.streamBreak, round+1)
		}
		// 自动打开内置工具（docs/auto-tools.md 附录 A28）：这一轮只出现过读不出的结束原因、之后以错误结束时记下，5.8 的退路不走，与普通请求的解码
		// 闭包相同（官网续写计划不看 Google 工具，兜底打开工具后的那次发送也在这里解码）。第二轮起同样要记：不带前缀按官网分段的请求在客户端还没收到
		// 任何内容时把错误交回 Generate 并清掉续写标记（见 legacyHandBackRound），之后会走到退路的判断
		rounds.noteUnreadableTail(err, decoder)
		// 中断记录：第二轮起被生成服务结束的这一轮按结束的原因记
		if round > 0 {
			trail.end(roundCtx, tap, legacyRoundDecoder{decoder}, roundError(err), "")
		} else {
			trail.end(roundCtx, tap, legacyRoundDecoder{decoder}, err, "")
		}
		if err != nil {
			if round == 0 || emitFailed || ctx.Err() != nil {
				// 第一轮失败与普通请求相同；客户端断开、命中停止序列、工具约束违约或请求已结束时原样返回
				if round > 0 && plain && unseen() {
					rounds.continued.Store(false)
				}
				return err
			}
			if !plan.official && plan.prefill && !state.received && roundCtx.Err() == nil && prefillRejectedError(err) {
				// 流尾 400：上游不接受以模型轮结尾的请求（这一轮还没有任何输出），与发送时被拒一样在这一轮内改补用户消息重发
				trail.settle(ctx, "改回补用户消息重发")
				response, sendErr := prefillRejected(round+1, err)
				if sendErr != nil {
					if ctx.Err() != nil {
						return sendErr
					}
					if handsBack(sendErr) {
						return legacyHandBackRound(ctx, plan, round+1, true, sendErr, output, "", rounds)
					}
					return legacyFinishFailedRound(ctx, plan, round+1, true, roundError(sendErr), merged, output, emit, "")
				}
				attach(response)
				round--
				continue
			}
			// 续写的后续轮次输出中途失败：先交出扣住待比对接缝的正文，再按 max_tokens 结束，这一轮的用量按已收到的输出估算
			if releaseErr := releaseSeam(); releaseErr != nil {
				return releaseErr
			}
			mergeRound(state, decoder, false)
			// 读流中断时附上这一轮最后一个带内容的帧的形态（见 frame_shape.go）
			shape := trail.breakShape()
			if handsBack(err) {
				// 中断记录的下一步由 Generate 写（重新生成或交出错误）
				if reading.err != nil {
					err = &laterRoundReadError{err: err}
				}
				return legacyHandBackRound(ctx, plan, round+1, false, err, output, shape, rounds)
			}
			// 生成服务结束了这一轮（本服务的期限到期）时按结束的原因报告
			err = roundError(err)
			trail.settle(ctx, "结束（按 max_tokens 返回已写内容）")
			return legacyFinishFailedRound(ctx, plan, round+1, false, err, merged, output, emit, shape)
		}
		usage := mergeRound(state, decoder, round == 0)
		roundOutput := usage.OutputTokens + usage.ReasoningTokens
		finishReason := ""
		if state.finish != nil {
			finishReason = state.finish.FinishReason
		} else if decoder.continuationRequired {
			finishReason = decodeFinishReason(decoder.finishCode)
		}
		// lastSegment 为官网续写的这一段已是最后一段（累计上限就是总上限）。exhausted 为总上限已经写满：剩余额度不足 rescueMinBudget 就算（上游报告的用量
		// 可能比发送的上限少几个 token，不为它再发一轮，见 decodeRounds）；按官网分段的普通请求照客户端给的值分段，还没到最后一段时剩得再少也接着写
		lastSegment := plan.official && int64(round+1)*continuationRoundTokens >= plan.total
		exhausted := output >= plan.total || plan.total-output < rescueMinBudget && (!plain || lastSegment)
		next, stop := false, ""
		switch {
		case plan.official && !decoder.continuationRequired:
			stop = "上游结束"
		case plan.official && decoder.continuation == "":
			stop = "上游要求续写但没有续写 token，按 max_tokens 结束"
		case !plan.official && finishReason != "max_tokens":
			stop = "上游结束"
		case !plan.official && state.tools:
			stop = "本轮有工具调用，不续写"
		case !plan.official && state.otherOutput:
			stop = "本轮有代码执行或媒体输出，不续写"
		case !plan.official && state.grounding:
			stop = "本轮有搜索来源（groundingMetadata），不续写"
		case !plan.official && state.textBytes == 0:
			stop = "本轮没有新的正文（思考占满单轮上限），不续写"
		case !plan.official && roundLimit < plan.roundLimit, exhausted:
			stop = "达到输出总上限"
		case round+1 >= longOutputMaxRounds:
			stop = "达到最多轮数"
		case decoder.shapes().anomalous():
			// 安全边界（docs/anti-truncation.md 判定表第 21 行）：本来要发延长轮（官网续写带续写 token、模拟续写满足上面全部条件）而本轮最后一个
			// 带内容的帧形态异常（策略提示帧嫌疑）时不发，结束事件照上游原样（不附 provider_finish_reason）。这是续写判断上与抗截断之前不同的唯一一处；
			// 本来就不续写的轮次排在前面，原因照抗截断之前写
			stop = legacyPolicyFrameStop
		default:
			next = true
		}
		progress := ContinuationProgress{
			Stage: ContinuationRoundEnd, Mode: plan.mode(), Round: round + 1, RoundFinish: finishReason,
			RoundInput: usage.InputTokens, RoundOutput: roundOutput, Output: output, Total: plan.total, Next: next, Stop: stop,
		}
		if next {
			// 决定发第二轮起：本次 Generate 不再重新生成（见 longOutputRounds）
			rounds.continued.Store(true)
			progress.Prefill = plan.prefillMode()
			// 下一轮的上下文：上一轮已经读完，结束它的上下文（关闭它的响应体）
			cancelRound(nil)
			var cancel context.CancelCauseFunc
			roundCtx, cancel = context.WithCancelCause(ctx)
			cancelRound = cancel
			progress.Interrupt = func(cause error) {
				cancel(&ContinuationInterruptedError{Cause: cause})
			}
		}
		// 第一轮就结束、还可能被重新生成放弃时不报告这一轮结束（不重新生成时只有一轮，等同普通请求）
		if next || round > 0 || !legacyMayRegenerate(rounds, finishReason, state.finish) {
			reportContinuation(ctx, progress)
		}
		// 中断记录的下一步：第一轮就结束时由 Generate 写（还可能重新生成）
		switch {
		case next:
			trail.settle(ctx, fmt.Sprintf("续写第 %d 轮", round+2))
		case round > 0 && plain && unseen():
			// 不带前缀的请求写了几段、客户端仍没收到任何内容：与只发一段时一样由 Generate 判断要不要重新生成（工具约束违约、函数调用格式错误等），
			// 下一步同样由它写
			rounds.continued.Store(false)
		case round > 0:
			trail.settle(ctx, "结束（"+stop+"）")
		}
		if !next {
			rounds.finalSegment = lastSegment
			if merged != nil && (round > 0 || state.usage != nil) {
				if err := emit(Event{Kind: EventUsage, Usage: merged}); err != nil {
					return err
				}
			}
			finish := Event{Kind: EventFinish, FinishReason: "max_tokens"}
			if state.finish != nil {
				finish = *state.finish
			}
			if finish.FinishReason == "continuation" {
				finish.FinishReason = "max_tokens"
			}
			return emit(finish)
		}
		var nextRequest GenerateRequest
		if plan.official {
			nextRequest = plan.officialRound(request, round+1, decoder.continuation)
		} else {
			roundLimit = min(plan.roundLimit, plan.total-output)
			nextRequest = plan.simulatedRound(request, text.String(), roundLimit)
		}
		response, err := sendRound(round+2, nextRequest)
		if err != nil && !plan.official && plan.prefill && roundCtx.Err() == nil && prefillRejectedError(err) {
			// 发送时上游不接受以模型轮结尾的请求：在这一轮内改为补用户消息重发
			response, err = prefillRejected(round+2, err)
		}
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			if handsBack(err) {
				return legacyHandBackRound(ctx, plan, round+2, true, err, output, "", rounds)
			}
			// 等号池准入或发送时失败，或这一轮被生成服务结束（本服务的期限到期）
			return legacyFinishFailedRound(ctx, plan, round+2, true, roundError(err), merged, output, emit, "")
		}
		attach(response)
	}
}

// legacyFinishFailedRound 在续写的第 round 轮（从 1 计，至少第 2 轮）发送失败（sending）或输出中途失败时结束整个请求（shape 为输出中途读流中断时
// 这一轮最后一个带内容的帧的形态摘要）：不报错，报告 ContinuationFailed（生成服务写日志、照常处理账号状态），再发合并后的用量与 max_tokens 结束
// （不附 provider_finish_reason）。前面的轮次已交出函数调用时，Generate 再把这个结束改按 stop（见 trailing.go 的 finishAfterCall）。
// 续写后的输入超过账号输入上限按停止续写处理
func legacyFinishFailedRound(
	ctx context.Context, plan *legacyLongPlan, round int, sending bool, err error, merged *Usage, output int64, emit func(Event) error,
	shape string,
) error {
	stop := fmt.Sprintf("续写第 %d 轮输出中断，按 max_tokens 结束（已输出的内容完整返回）", round)
	if sending {
		stop = fmt.Sprintf("续写第 %d 轮发送失败，按 max_tokens 结束（已输出的内容完整返回）", round)
	}
	var interrupted *ContinuationInterruptedError
	switch {
	case errors.As(err, &interrupted):
		stop = fmt.Sprintf("续写第 %d 轮被本服务结束（%s），按 max_tokens 结束（已输出的内容完整返回）", round, interrupted.Error())
	case InputTokenLimitError(err):
		stop = "续写后的输入超过账号输入上限，不再续写，按 max_tokens 结束"
	}
	reportContinuation(ctx, ContinuationProgress{
		Stage: ContinuationFailed, Mode: plan.mode(), Round: round, Output: output, Total: plan.total, Stop: stop, Sending: sending, Err: err,
		FrameShape: shape,
	})
	if merged != nil {
		if err := emit(Event{Kind: EventUsage, Usage: merged}); err != nil {
			return err
		}
	}
	return emit(Event{Kind: EventFinish, FinishReason: "max_tokens", ContinuationErr: err})
}

// legacyHandBackRound 在续写的第 round 轮（从 1 计，至少第 2 轮）发送失败（sending）或输出中途失败、而客户端还没收到任何内容时代替
// legacyFinishFailedRound：没有已写的内容可交（必须调用工具时扣着的内容不交出），把原错误交回，整个请求与第一轮失败时一样处理。报告的
// ContinuationFailed 只写日志（LogOnly）：账号状态由生成服务处理这个首事件错误时处理一次。输出中途断流或流尾 5xx 时另清掉“已续写”
// （rounds.continued），Generate 照第一轮同账号重新生成；发送失败与流尾 4xx 不清，直接交给生成服务（冷却、换号或报错）：前者与第一次发送失败相同，后者免得
// 把后续轮的 400 当成上游拒绝原生续写或自动工具
func legacyHandBackRound(
	ctx context.Context, plan *legacyLongPlan, round int, sending bool, err error, output int64, shape string, rounds *longOutputRounds,
) error {
	action := "输出中断"
	if sending {
		action = "发送失败"
	}
	reportContinuation(ctx, ContinuationProgress{
		Stage: ContinuationFailed, Mode: plan.mode(), Round: round, Output: output, Total: plan.total, Sending: sending, Err: err, FrameShape: shape,
		LogOnly: true, Stop: fmt.Sprintf("续写第 %d 轮%s，客户端还没收到任何内容，整个请求按失败处理（重新生成、换号或报错）", round, action),
	})
	var rpcError *RPCError
	if !sending && (!errors.As(err, &rpcError) || rpcError.StatusCode >= http.StatusInternalServerError) {
		rounds.continued.Store(false)
	}
	return err
}

// laterRoundReadError 标明错误来自续写后续轮次的响应体读流失败（连接重置等，文字与错误链不变）：Generate 的 streamReadFailure 只包着第一轮的响应体，
// 交回这样的错误时 regenerationReason 据此按流中断处理
type laterRoundReadError struct{ err error }

func (e *laterRoundReadError) Error() string { return e.err.Error() }

func (e *laterRoundReadError) Unwrap() error { return e.err }

// legacyWaitNextRound 在发送续写的第 round 轮之前为租约重新预占（并标记租约服务 long- 请求）、等号池准入（与重新生成共用的准入，见
// resend_admission.go）：等待中每 continuationWaitStep 报告一次进度。没有租约（测试替身）时不等。ctx（这一轮的上下文）已经结束时返回它的错误
func legacyWaitNextRound(ctx context.Context, plan *legacyLongPlan, round int) error {
	lease, ok := AccountLeaseFromContext(ctx)
	if !ok {
		return ctx.Err()
	}
	lease.ReserveContinuation(true)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		admission := lease.continuationAdmission(plan.model, time.Now())
		if admission.wait <= 0 {
			return nil
		}
		reportContinuation(ctx, ContinuationProgress{
			Stage: ContinuationWaiting, Mode: plan.mode(), Round: round, Wait: admission.wait, WaitReason: admission.reason, WaitDetail: admission.detail,
		})
		timer := time.NewTimer(min(admission.wait, continuationWaitStep))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
