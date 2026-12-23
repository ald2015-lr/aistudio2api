package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/replytail"
)

// 模型名带 long-、full- 前缀的自动续写与抗截断（续写与判定见 aistudio/continuation.go、rescue.go，full- 的一次性交付见 aistudio/full_output.go，
// 前缀解析见 api/model_alias.go，方案见 docs/anti-truncation.md）。生成服务这一侧负责：
//   - 开关、总上限与抗截断设置（LONG_OUTPUT_ENABLED、LONG_OUTPUT_MAX_TOKENS 与 ANTI_TRUNCATION_ENABLED、ANTI_TRUNCATION_MAX_ROUNDS、
//     ANTI_TRUNCATION_NONSTREAM_FAILURE、ANTI_TRUNCATION_BLOCK_RETRIES、ANTI_TRUNCATION_BLOCK_SWITCH、ANTI_TRUNCATION_TAIL_CHECK、FULL_OUTPUT_WRAP，
//     都可热更新、每个请求开始时取一份）：LONG_OUTPUT_ENABLED=false 时 long- 按普通请求处理，
//     ANTI_TRUNCATION_ENABLED=false 时 full- 按普通请求处理、long- 回到抗截断之前的规则（见 aistudio/legacy_long.go）；其余照设置给请求填上抗截断参数
//     （见 prepareAntiTruncation）；
//   - 在 Playground GenerateContent 与 Build 通道续写（第 4 步起 Build 也挂续写计划，各轮按 Gemini API 格式发送，见 aistudio/build.go）：
//     选号先在所有账号的 Playground 里选（PlaygroundFirst，没有可用的 Playground 账号时去掉再选，见 generateWithRetry），不拿来做 Build 试探；
//     经 Build 发送的尝试写一行说明（照常续写与抗截断）；Interaction 模型按普通请求处理，写一行说明；按模型目录建不出续写计划时同样写一行原因；
//   - 期限：首事件前期限与首事件超时只管第一轮（收到首事件后就停了；full- 扣住期间首事件计时暂停，按上游活动判空闲）；long- 决定发下一轮时
//     总时长上限从此刻重新计算、开始发送时再算一次（照上游每轮重新计时），但不超过续写的绝对总时长上限（总时长上限的 longOutputDurationFactor 倍，
//     见 generate_context.go）；只带 full- 时不重新计算（整个请求以第一轮开始时算出的总时长上限为准，见 beginFullRound），两个前缀叠加时按 long-；
//     轮与轮之间等号池准入时暂停首事件后空闲期限的计时，开始发送下一轮时从此刻重新计（准备 WAA proof、等响应头各刷新一次），
//     不会把两轮之间的准备误判为上游空闲。每一轮（第一轮起）本服务的首事件后空闲期限、正文开始后上游静默（90 秒，第 5 步；Build 单次调用的各轮
//     生成期间没有任何上游字节，不查）、总时长上限或绝对
//     总时长上限到期时只结束当前这一轮（第一轮 generateContext.beginFirstRound、第二轮起 beginLongRound 登记这一轮的结束函数，结束原因按阶段传入
//     aistudio.RoundDeadlineError）：空闲期限与上游静默到期断点续写（静默另写一行 WARN，见 quietLoggedInterrupt），总时长上限到期保留已输出的
//     内容按 max_tokens 结束；离绝对总时长上限不到一个首事件后空闲期限时不再发下一轮；
//   - 每一轮结束写一行请求进度：续写第 N 轮、方式、本轮结束原因、本轮与累计输出 token、下一步；救不回体面结束时写一行原因，
//     并照流内错误的规则写上游 4xx 证据行、处理账号状态（额度冷却、登录失效），请求按 max_tokens 正常结束；最后写一行抗截断的结果
//     （已救回、未救回、救援轮结束原因读不出或不续写的原因），recovery 写进访问日志。
//
// 续写在同一个租约上进行：不换号、不重新排队（主用模型的排队预算只在第一轮选号时生效），租约在整段输出结束后才释放（因 429/401 换号接着写——
// full- 扣住期间回到换号循环、long- 已交出后另开续写运行——见 resume_switch.go）；
// 用量账本、重复回复检测与降级判定只看合并后的一条事件流，各记一次

// longOutputBuildNote 为 long-、full- 请求的尝试经 Build 通道发送时写的说明（%s 为前缀写法，见 antiTruncationPrefix）：第 4 步起 Build 上同样续写与
// 抗截断，只说明这次走了哪个通道（选号先在所有账号的 Playground 里选，选不到才落到 Build）
const longOutputBuildNote = "模型名带 %s 前缀，本次经 Build 通道发送：自动续写与抗截断照常进行（各轮按 Gemini API 格式发送）"

// legacyLongBuildNote 为抗截断关闭（ANTI_TRUNCATION_ENABLED=false）的 long- 请求的尝试经 Build 通道发送时写的说明：按抗截断之前的规则只在 Playground
// 续写，经 Build 按普通请求处理（措辞与那时相同）
const legacyLongBuildNote = "模型名带 long- 前缀，但本次经 Build 通道发送：自动续写只在 Playground 通道进行，按普通请求处理"

// legacyLongOutput 判断请求是抗截断关闭的 long- 请求（只带 long-，见 aistudio/legacy_long.go）：按抗截断之前的规则续写，生成服务这一侧同样照那时
// 的做法（经 Build 写 legacyLongBuildNote、不标记 long- 租约；续写各轮登记结束函数时不开上游静默计时，结束原因按文字传入）
func legacyLongOutput(request aistudio.GenerateRequest) bool {
	return request.LongOutput && !request.FullOutput && request.AntiTruncation != nil && request.AntiTruncation.Disabled
}

// fullOutputStackedNote 为模型名同时带 long- 与 full- 时写的说明（docs/anti-truncation.md 3.2.2）
const fullOutputStackedNote = "同时带 long- 与 full-：一次性交付，总时长按 long-"

// fullOutputHoldNote 为 full- 请求扣住输出、首事件等待时写的说明（代替“等待工具调用”，docs/anti-truncation.md 3.17 第 15 条）
const fullOutputHoldNote = "full- 一次性交付：扣住输出直到写完"

// antiTruncationPrefix 返回请求带的前缀写法（long-、full-，两个都带时为“long- 与 full-”）：Interactions 入口的 full- 流式请求退回边写边发、
// 按 long- 生成（Alias.FullStreamed）时仍写 full-；名称同时带 long- 时（Alias.Long）写 long-（按 long- 生成；只关了 long- 时 prepareAntiTruncation
// 已把 Alias.Long 去掉，写 full-）
func antiTruncationPrefix(request aistudio.GenerateRequest) string {
	long, full := request.LongOutput, request.FullOutput
	if alias := request.Alias; alias != nil && alias.FullStreamed && !alias.Long {
		long, full = false, true
	}
	switch {
	case long && full:
		return "long- 与 full-"
	case full:
		return "full-"
	}
	return "long-"
}

// setLongOutput 应用自动续写设置（启动时与服务配置页保存后，之后开始的请求立即生效）
func (service *trackedService) setLongOutput(enabled bool, maxTokens int) {
	service.longOutputEnabled.Store(enabled)
	service.longOutputMaxTokens.Store(int64(maxTokens))
}

// antiTruncationSettings 为抗截断的 7 项设置（docs/anti-truncation.md 3.2.3）：enabled 为总开关（ANTI_TRUNCATION_ENABLED），maxRounds 为每个请求
// 最多的救援轮数（ANTI_TRUNCATION_MAX_ROUNDS，0 到 8），failureError 为救不回时返回错误（ANTI_TRUNCATION_NONSTREAM_FAILURE=error），blockRetries 为
// 内容拦截后同一断点最多再换几种写法（ANTI_TRUNCATION_BLOCK_RETRIES，0 到 3，0 按原规则，3.14.6），blockSwitch 为拦截救援阶梯第 4 级改在新账号上发
// （ANTI_TRUNCATION_BLOCK_SWITCH，默认 false，3.12），tailCheckOff、tailChecks 为结尾核对关闭与开着的类别（ANTI_TRUNCATION_TAIL_CHECK，默认 fence,tag，
// 3.5.5；off 时 tailChecks 为 0，类别为 0 而没有关闭时按默认），wrap 为 full- 用工具包裹（FULL_OUTPUT_WRAP）。结束标记、上游静默 90 秒与换号 2 次
// 是代码常量，不在这里。结构体保持可用 == 比较（setAntiTruncation 据此判断有没有变化）
type antiTruncationSettings struct {
	enabled      bool
	maxRounds    int
	failureError bool
	blockRetries int
	blockSwitch  bool
	tailCheckOff bool
	tailChecks   replytail.Classes
	wrap         bool
}

// defaultAntiTruncationSettings 为没有应用过配置时的设置（与 config.Default 相同：开启、5 轮、partial、换写法 3 种、拦截不换号、结尾核对 fence,tag、
// 包裹）
var defaultAntiTruncationSettings = antiTruncationSettings{
	enabled: true, maxRounds: aistudio.AntiTruncationDefaultRounds, blockRetries: aistudio.AntiTruncationDefaultBlockRetries,
	tailChecks: replytail.DefaultClasses, wrap: true,
}

// antiTruncationSettingsOf 返回配置里的抗截断设置。结尾核对类别按 replytail.ParseClasses 转成位集（配置包只存校验过的规范写法；万一解析不了按默认）
func antiTruncationSettingsOf(cfg config.Config) antiTruncationSettings {
	tailChecks, tailCheckOff, ok := replytail.ParseClasses(config.AntiTruncationTailCheckOrDefault(cfg.AntiTruncationTailCheck))
	if !ok {
		tailChecks, tailCheckOff = replytail.DefaultClasses, false
	}
	return antiTruncationSettings{
		enabled:      cfg.AntiTruncationEnabled,
		maxRounds:    cfg.AntiTruncationMaxRounds,
		failureError: config.AntiTruncationFailureOrDefault(cfg.AntiTruncationNonstreamFailure) == config.AntiTruncationFailureError,
		blockRetries: cfg.AntiTruncationBlockRetries,
		blockSwitch:  cfg.AntiTruncationBlockSwitch,
		tailCheckOff: tailCheckOff,
		tailChecks:   tailChecks,
		wrap:         cfg.FullOutputWrap,
	}
}

// tailCheck 返回结尾核对类别的规范写法（off、fence、tag 或 fence,tag；类别为 0 而没有关闭时按默认 fence,tag，与 aistudio 的零值约定相同）
func (settings antiTruncationSettings) tailCheck() string {
	switch {
	case settings.tailCheckOff:
		return config.AntiTruncationTailCheckOff
	case settings.tailChecks == 0:
		return replytail.DefaultClasses.String()
	}
	return settings.tailChecks.String()
}

// summary 为设置更新日志里的写法（键=值，与 .env 的写法相同；后加的项接在末尾，前面各项的写法不变）
func (settings antiTruncationSettings) summary() string {
	failure := config.AntiTruncationFailurePartial
	if settings.failureError {
		failure = config.AntiTruncationFailureError
	}
	return fmt.Sprintf("ANTI_TRUNCATION_ENABLED=%t | ANTI_TRUNCATION_MAX_ROUNDS=%d | ANTI_TRUNCATION_NONSTREAM_FAILURE=%s | FULL_OUTPUT_WRAP=%t"+
		" | ANTI_TRUNCATION_BLOCK_RETRIES=%d | ANTI_TRUNCATION_BLOCK_SWITCH=%t | ANTI_TRUNCATION_TAIL_CHECK=%s", settings.enabled, settings.maxRounds,
		failure, settings.wrap, settings.blockRetries, settings.blockSwitch, settings.tailCheck())
}

// options 返回按这份设置填写的请求抗截断参数（ANTI_TRUNCATION_BLOCK_RETRIES=0 为 BlockLegacy：上游内容拦截按原规则，与加入拦截救援阶梯之前逐字节相同；
// ANTI_TRUNCATION_BLOCK_SWITCH 为 BlockSwitch；ANTI_TRUNCATION_TAIL_CHECK 为 TailCheckOff 与 TailChecks）
func (settings antiTruncationSettings) options() aistudio.AntiTruncationOptions {
	return aistudio.AntiTruncationOptions{
		MaxRounds: settings.maxRounds, FailureError: settings.failureError, WrapDisabled: !settings.wrap, Disabled: !settings.enabled,
		BlockLegacy: settings.blockRetries == 0, BlockRetries: settings.blockRetries, BlockSwitch: settings.blockSwitch,
		TailCheckOff: settings.tailCheckOff, TailChecks: settings.tailChecks,
	}
}

// setAntiTruncation 应用抗截断设置（启动时与服务配置页保存后，之后开始的请求立即生效，进行中的请求沿用开始时取的那一份），返回值是否有变化
func (service *trackedService) setAntiTruncation(settings antiTruncationSettings) bool {
	previous := service.antiTruncation.Swap(&settings)
	if previous == nil {
		return settings != defaultAntiTruncationSettings
	}
	return *previous != settings
}

// antiTruncationSettings 返回当前的抗截断设置（没有应用过配置时为默认值）
func (service *trackedService) antiTruncationSettings() antiTruncationSettings {
	if settings := service.antiTruncation.Load(); settings != nil {
		return *settings
	}
	return defaultAntiTruncationSettings
}

// 开关关闭时写进请求日志的说明（docs/anti-truncation.md 3.2.3：LONG_OUTPUT_ENABLED 只决定认不认 long-，ANTI_TRUNCATION_ENABLED 决定 full- 与
// long- 的抗截断；措辞照 long- 关闭时的原有写法）
const (
	longOutputDisabledNote     = "模型名带 long- 前缀，但自动续写已关闭（LONG_OUTPUT_ENABLED=false），按普通请求处理"
	fullOutputDisabledNote     = "模型名带 full- 前缀，但抗截断已关闭（ANTI_TRUNCATION_ENABLED=false），按普通请求处理"
	stackedBothDisabledNote    = "模型名带 long- 与 full- 前缀，但自动续写与抗截断都已关闭（LONG_OUTPUT_ENABLED=false、ANTI_TRUNCATION_ENABLED=false），按普通请求处理"
	stackedLongDisabledNote    = "模型名带 long- 与 full- 前缀，但自动续写已关闭（LONG_OUTPUT_ENABLED=false）：去掉 long-，按 full- 处理（总时长不按 long- 重新计算）"
	stackedFullDisabledNote    = "模型名带 long- 与 full- 前缀，但抗截断已关闭（ANTI_TRUNCATION_ENABLED=false）：去掉 full-，long- 只在写到单轮上限时续写"
	interactionPrefixNoteHead  = "模型名带 "
	interactionPrefixNoteTrail = " 前缀，但该模型经 Interaction 通道生成：自动续写只在 Playground GenerateContent 进行，按普通请求处理"
	// stackedLongDisabledStreamedNote 为 Interactions 入口的 long-full- 流式请求（叠加后退回边写边发）只关了 long- 时的说明：full- 在这个入口本来就
	// 边写边发、按 long- 抗截断（总时长同样按 long-），去掉 long- 不改变生成方式
	stackedLongDisabledStreamedNote = "模型名带 long- 与 full- 前缀，但自动续写已关闭（LONG_OUTPUT_ENABLED=false）：去掉 long-，按 full- 处理" +
		"（Interactions 入口的流式请求边写边发，按 long- 抗截断）"
)

// prepareAntiTruncation 在选号前处理 long-、full- 请求（自动续写与抗截断，见 docs/anti-truncation.md 3.2.3）：
//   - 抗截断设置每个请求取一份（保存后对新请求立即生效，进行中的请求按开始时的值）：名称带过前缀（Alias.Long、Alias.Full）而源模型不适用、
//     标记没设的请求也在开始时取，存进 request.AntiTruncation（已经带着时保留：改用其他模型按目标模型重新判断时沿用这一份；协议层不设，
//     测试可以经它直接给出参数）；
//   - LONG_OUTPUT_ENABLED=false 只关 long-（去掉标记、写一行说明），ANTI_TRUNCATION_ENABLED=false 时 full- 去掉标记按普通请求处理（写一行说明），
//     long- 回到抗截断之前的规则（只在写到单轮上限时续写，AntiTruncationOptions.Disabled，见 aistudio/legacy_long.go；总上限同样是
//     LONG_OUTPUT_MAX_TOKENS），不另写说明；
//     两个前缀叠加、只关一个开关时只去掉对应的前缀（写一行说明）；Interactions 入口的 full- 流式请求（按 long- 生成、Alias.FullStreamed）名称带的
//     是 full-，按 full- 的开关判断，名称同时带 long- 时（Alias.Long）两个开关都看，与其他入口的同名请求一致；
//   - 模型经 Interaction 生成时清除两个标记并写一行说明（措辞两种前缀相同）；
//   - 否则填上总上限（LONG_OUTPUT_MAX_TOKENS）与抗截断参数，写一行“已识别”（是否续写在发送时按该账号的模型目录决定，建不出计划
//     时另写原因），两个前缀叠加时另写一行。
//
// request.Model 已是规范模型 ID
func (service *trackedService) prepareAntiTruncation(request *aistudio.GenerateRequest) {
	// 名称带过 long-、full- 的请求（含源模型对前缀不适用、协议层没设标记的：额度用完改用能续写的目标模型时 Retarget 才设标记）都在开始时取一份，
	// 去掉标记按普通请求处理的同样带着（改用其他模型按目标模型重新判断时沿用，不按保存后的新值）。aistudio 只在 LongOutput、FullOutput 为真时
	// 读它，普通请求的发送不变
	if request.AntiTruncation == nil &&
		(request.LongOutput || request.FullOutput || request.Alias != nil && (request.Alias.Long || request.Alias.Full)) {
		snapshot := service.antiTruncationSettings().options()
		request.AntiTruncation = &snapshot
	}
	if !request.LongOutput && !request.FullOutput {
		return
	}
	options := request.AntiTruncation
	// 请求名称带的前缀：Interactions 入口的 full- 流式请求退回边写边发、按 long- 生成时（Alias.FullStreamed）LongOutput 承载的是 full- 的生成，
	// 按 full- 的开关判断；名称同时带 long- 时（Alias.Long，叠加后退回边写边发）LongOutput 同时承载 long-，两个开关都要看，与其他入口的同名请求
	// 一致：只关一个时只去掉对应的前缀
	fullStreamed := request.Alias != nil && request.Alias.FullStreamed
	stackedStreamed := fullStreamed && request.Alias.Long
	longPrefix := request.LongOutput && (!fullStreamed || stackedStreamed)
	fullPrefix := request.FullOutput || request.LongOutput && fullStreamed
	longOff := longPrefix && !service.longOutputEnabled.Load()
	fullOff := fullPrefix && options.Disabled
	switch {
	case longOff && fullOff:
		request.LongOutput, request.FullOutput = false, false
		service.requests.logRequestProgress(request.ID, "service", "INFO", stackedBothDisabledNote)
		return
	case longOff && !fullPrefix:
		request.LongOutput = false
		service.requests.logRequestProgress(request.ID, "service", "INFO", longOutputDisabledNote)
		return
	case fullOff && !longPrefix:
		request.LongOutput, request.FullOutput = false, false
		service.requests.logRequestProgress(request.ID, "service", "INFO", fullOutputDisabledNote)
		return
	case longOff && stackedStreamed:
		// 叠加后退回边写边发、只关了 long-：LongOutput 承载的是 full- 的边写边发生成，不清；去掉的是名称里的 long-（Alias 换一份 Long 为假的副本，
		// 之后的前缀写法与改用其他模型时都按只带 full- 的同类请求，请求形态标志已在此前取过、仍记名称带的 long-）
		alias := *request.Alias
		alias.Long = false
		request.Alias = &alias
		service.requests.logRequestProgress(request.ID, "service", "INFO", stackedLongDisabledStreamedNote)
	case longOff:
		// 两个前缀叠加、只关了 long-：按 full- 处理
		request.LongOutput = false
		service.requests.logRequestProgress(request.ID, "service", "INFO", stackedLongDisabledNote)
	case fullOff:
		// 两个前缀叠加、只关了抗截断：去掉 full-，long- 按抗截断之前的规则（叠加后退回边写边发的 FullOutput 本来就是 false，LongOutput 保留）
		request.FullOutput = false
		service.requests.logRequestProgress(request.ID, "service", "INFO", stackedFullDisabledNote)
	}
	prefix := antiTruncationPrefix(*request)
	if service.pool.InteractionModel(request.Model) {
		request.LongOutput, request.FullOutput = false, false
		service.requests.logRequestProgress(request.ID, "service", "INFO", interactionPrefixNoteHead+prefix+interactionPrefixNoteTrail)
		return
	}
	request.LongOutputDefaultTokens = service.longOutputMaxTokens.Load()
	limit := "未给出"
	if request.Config.MaxOutputTokens != nil {
		limit = fmt.Sprintf("%d（不改变总上限）", *request.Config.MaxOutputTokens)
		if legacyLongOutput(*request) {
			// 抗截断关闭的 long- 只在 Playground 按总上限发送：之后经 Build 发送的尝试按普通请求处理，用客户端的值（另写 legacyLongBuildNote）
			limit = fmt.Sprintf("%d（不改变总上限，经 Build 发送时除外）", *request.Config.MaxOutputTokens)
		}
	}
	service.requests.logRequestProgress(request.ID, "service", "INFO", fmt.Sprintf(
		"模型名带 %s 前缀已识别，发送时按模型目录决定是否自动续写 | 客户端输出上限=%s | LONG_OUTPUT_MAX_TOKENS=%d",
		prefix, limit, request.LongOutputDefaultTokens))
	if request.LongOutput && request.FullOutput {
		service.requests.logRequestProgress(request.ID, "service", "INFO", fullOutputStackedNote)
	}
}

// longOutputNotes 为一个 long- 请求在各次尝试之间共用的日志去重：不续写的原因最多写一次
type longOutputNotes struct {
	skipped atomic.Bool
}

// continuationAttempt 为一次尝试的续写进度接收方所需的上下文
type continuationAttempt struct {
	requestID, accountLabel string
	// modelID 为请求的模型（额度冷却的范围），pool 为请求的号池
	modelID  string
	pool     aistudio.PoolScope
	lease    *aistudio.AccountLease
	phase    *generateContext
	activity *upstreamActivity
	notes    *longOutputNotes
	// prefix 为请求带的前缀写法（见 antiTruncationPrefix）；full 为 full- 请求（建不出续写计划时仍扣住输出、一次性交付）；fullOnly 为只带 full-
	// 的请求（不叠加 long-）：续写的后续轮次不重新计算总时长上限
	prefix         string
	full, fullOnly bool
	// rounds 为本次尝试进入了续写的后续轮次（与收到首个上游事件共用一个标记）：之后的请求阶段只来自续写的后续轮次，
	// 阶段观察者只刷新空闲计时，不再逐阶段写日志，也不启动首事件计时（首事件计时只管第一轮，见 generateWithRetry）
	rounds *atomic.Bool
	// ctx 为请求上下文：合并进回复的轮数与 extended 写进它的访问日志（账本 rounds、recovery 列，见 longOutputRecovery）；为 nil 时不写
	ctx context.Context
	// scope 为这次尝试的号池范围（借自补充池的跨号池账号为补充池，与换号循环处理首事件错误时相同）；deniedRequest 返回 403 无权限登记的请求概况。
	// 只在换号接着写的新账号没有任何上游输出就以续写失败结束时用（按首事件错误的规则处理这个账号，见 continuationFailureState）
	scope         aistudio.PoolScope
	deniedRequest func() *permissionDeniedRequest
	// signals 为续写失败交给换号循环的标记（见 continuationSignals）；为 nil 时不记
	signals *continuationSignals
	// legacy 为抗截断关闭的 long- 请求（见 legacyLongOutput），或不带前缀、可能按官网分段的请求（见 aistudio.PlainOfficialCandidate）：续写各轮按
	// 抗截断之前的做法登记结束函数（generateContext.beginLegacyLongRound：不开正文开始后上游静默的计时），本服务的期限结束这一轮时把
	// aistudio.RoundDeadlineError 换成同样文字的普通错误再交给生成服务（中断记录按“本服务期限到期”记，与那时相同）
	legacy bool
}

// continuationSignals 为一次尝试的续写失败交给换号循环的标记（解码 goroutine 写、换号循环在收到首个事件或这次尝试结束后读；full- 扣住的内容在续写
// 失败之后才放出，标记总在首事件之前写好）：
//   - noOwnOutput：换号接着写的新账号一个字都没有就以续写失败结束（aistudio.ContinuationProgress.NoOwnOutput，第 7 步）：交出的是之前账号写的内容，
//     这个账号已按首事件错误的规则处理过一次，换号循环收到首事件时不再记成功侧（不清连续 403 计数、需要登录记录、限流档位与坏号记忆）；
//   - authFailed：续写失败是登录失效、已复核标记过（full- 扣住时的救援轮 401）：换号循环收到首事件时照常记成功侧，但不清登录复核的退避与
//     需要登录记录（否则刚写下的记录被这次请求的“成功”清掉）
type continuationSignals struct {
	noOwnOutput, authFailed atomic.Bool
}

// longOutputRecovery 把续写（long- 或不带前缀的官网分段）合并进回复的上游生成轮数与结果写进访问日志：轮数大于 1（发过写到单轮上限之后的延长轮）
// 时结果为 extended，触发码为每个延长轮一个 extend（如 3 轮为 extended:extend,extend）；只有一轮时结果为空，0 为清掉（之前各轮作废）
func longOutputRecovery(ctx context.Context, rounds int) {
	if ctx == nil {
		return
	}
	recovery := ""
	if rounds > 1 {
		recovery = "extended:" + strings.TrimSuffix(strings.Repeat("extend,", rounds-1), ",")
	}
	api.SetAccessLogRecovery(ctx, rounds, recovery)
}

// continuationObserver 返回一次尝试的续写进度接收方（建不出计划的原因在发送前、其余在该尝试的解码 goroutine 里依次调用）：第一轮开始解码时
// 登记这一轮的结束函数（期限到期只结束这一轮，按判定表断点续写或体面结束）；写每轮进度；一轮结束要接着续写时暂停首事件后空闲期限的计时
// （等号池准入不算空闲），开始发送下一轮时恢复计时并重新计算总时长上限；救不回体面结束时写原因并照流内错误处理账号状态；
// 最后写一行抗截断的结果并把 recovery 写进访问日志
func (service *trackedService) continuationObserver(attempt continuationAttempt) func(aistudio.ContinuationProgress) {
	requestID, accountLabel, activity := attempt.requestID, attempt.accountLabel, attempt.activity
	type waitKey struct {
		round  int
		reason aistudio.ContinuationWaitReason
	}
	var waitNoted waitKey
	return func(progress aistudio.ContinuationProgress) {
		if progress.Stage == aistudio.ContinuationSkipped {
			// 发送前报告（还没有上游活动），一个请求最多写一次
			if attempt.notes == nil || attempt.notes.skipped.CompareAndSwap(false, true) {
				prefix := attempt.prefix
				if prefix == "" {
					prefix = "long-"
				}
				ending := "，按普通请求处理"
				if attempt.full {
					// full- 请求建不出续写计划时仍扣住输出、写完一次性交付（见 aistudio/full_output.go），只是不续写、不加结束标记
					ending = "，仍扣住输出、写完一次性交付"
				}
				service.requests.logRequestProgress(requestID, accountLabel, "INFO",
					"模型名带 "+prefix+" 前缀，本次不自动续写："+progress.Stop+ending)
			}
			return
		}
		activity.touch()
		switch progress.Stage {
		case aistudio.ContinuationFirstRound:
			// 第一轮也登记这一轮的结束函数（不重新计算总时长上限）：首事件后空闲期限到期只结束第一轮、断点续写，总时长上限到期保留内容
			// 体面结束（docs/anti-truncation.md 3.13）；正文开始后上游静默到期同样只结束第一轮（第 5 步，写一行 WARN）。各轮经单次调用时
			// （Build 只限付费权益的模型，生成期间没有任何上游字节）不按静默判断，先于登记记下（本次尝试的各轮相同）
			attempt.phase.setUnaryRounds(progress.Unary)
			// 救援换号接着写（第 7 步）时这次尝试的第一轮就是续写轮，轮次按续写状态（progress.Round）
			attempt.phase.beginFirstRound(service.quietLoggedInterrupt(attempt, max(progress.Round, 1), progress.Interrupt))
		case aistudio.ContinuationResult:
			attempt.phase.endLongRound()
			if attempt.ctx != nil && progress.Recovery != "" {
				api.SetAccessLogRecovery(attempt.ctx, progress.Round, progress.Recovery)
			}
			if level, message := recoveryResultMessage(progress); message != "" {
				service.requests.logRequestProgress(requestID, accountLabel, level, message)
			}
		case aistudio.ContinuationRoundEnd:
			// 刚结束的这一轮不再登记结束函数：不续写时之后的期限到期按原规则结束（终态马上就发出）
			attempt.phase.endLongRound()
			service.requests.logRequestProgress(requestID, accountLabel, "INFO", continuationRoundMessage(progress))
			longOutputRecovery(attempt.ctx, progress.Round)
			if progress.Next {
				if attempt.rounds != nil {
					attempt.rounds.Store(true)
				}
				// 接着发下一轮：等号池准入的这段时间不算上游空闲，开始发送时恢复计时；总时长上限从此刻重新计算（只带 full- 时不重新计算），
				// 并登记这一轮的结束函数：本服务的期限到期时只结束这一轮
				activity.pause()
				if attempt.legacy {
					// 抗截断关闭的 long-：照抗截断之前的做法（第二轮起登记、不开上游静默计时，结束原因按文字）
					remaining, ok := attempt.phase.beginLegacyLongRound(plainRoundInterrupt(progress.Interrupt))
					if idle := attempt.phase.idleTimeout(); ok && progress.Interrupt != nil && remaining < idle {
						progress.Interrupt(fmt.Errorf("离续写的绝对总时长上限 %s 不到 %s，不再续写", attempt.phase.longLimit, idle))
					}
					break
				}
				begin, stage, limit := attempt.phase.beginLongRound, aistudio.RoundDeadlineCeiling, "续写的绝对总时长上限"
				if attempt.fullOnly {
					begin, stage, limit = attempt.phase.beginFullRound, aistudio.RoundDeadlineTotal, "总时长上限"
				}
				attempt.phase.setUnaryRounds(progress.Unary)
				remaining, ok := begin(service.quietLoggedInterrupt(attempt, progress.Round+1, progress.Interrupt))
				if idle := attempt.phase.idleTimeout(); ok && progress.Interrupt != nil && remaining < idle {
					// 离绝对总时长上限（只带 full- 时为总时长上限）不到一个首事件后空闲期限：下一轮多半来不及写出内容就被截断，白占一次请求额度
					// （按阶段传入，续写体面结束，不比对文字）
					span := attempt.phase.longLimit
					if attempt.fullOnly {
						span = attempt.phase.maxDuration
					}
					progress.Interrupt(&aistudio.RoundDeadlineError{
						Stage: stage, Reason: fmt.Sprintf("离%s %s 不到 %s，不再续写", limit, span, idle),
					})
				}
			}
		case aistudio.ContinuationWaiting:
			if key := (waitKey{progress.Round, progress.WaitReason}); waitNoted != key {
				waitNoted = key
				service.requests.logRequestProgress(requestID, accountLabel, "INFO", continuationWaitMessage(progress))
			}
		case aistudio.ContinuationSending:
			// 同一轮第二次发送（原生预填充被拒、改补用户消息重发）的说明由生成服务经请求说明写一行，与客户端预填充被拒时同一写法。
			// 只带 full- 时不重新计算总时长上限
			activity.resume()
			if !attempt.fullOnly {
				attempt.phase.renewTotal()
			}
		case aistudio.ContinuationSwitching:
			// 救援换号（第 7 步，docs/anti-truncation.md 3.12.2 共同部分第 2、3 条）：这一轮因账号失败准备换号接着写，只写日志，不处理账号状态
			// （不调 continuationFailureState：full- 由换号循环处理一次，long- 由转发按 settleStreamError 处理一次，免得同一个 429/401 被处理两次——
			// 出过字的账号被升档、端口限流计数与坏号记忆多记、4xx 证据写两遍）
			attempt.phase.endLongRound()
			activity.resume()
			service.requests.logRequestProgress(requestID, accountLabel, "WARN", continuationSwitchingMessage(progress))
		case aistudio.ContinuationFailed:
			attempt.phase.endLongRound()
			activity.resume()
			level := "WARN"
			if aistudio.InputTokenLimitError(progress.Err) {
				level = "INFO"
			}
			message := fmt.Sprintf("自动续写 | %s | 方式=%s | %s | 原因=%s", progress.Stop, progress.Mode, continuationOutput(progress), progressReason(progress.Err))
			if progress.FrameShape != "" {
				// 读流中断：附上这一轮最后一个带内容的帧的形态（字段有无与字节数，不含内容）
				message += " | " + progress.FrameShape
			}
			service.requests.logRequestProgress(requestID, accountLabel, level, message)
			if !progress.LogOnly {
				// long- 请求按配置返回错误时只写日志：错误另作为流内错误交给转发处理一次账号状态，不重复处理。full- 请求两种失败方式都在这里
				// 处理（按配置返回错误时错误作为首个事件到达，换号循环不再按首事件错误处理，见 generateForModel 的 antiTruncationFailed）
				service.continuationFailureState(attempt, progress.Round, progress.Err, progress.NoOwnOutput)
			}
			switch {
			case progress.LogOnly && attempt.legacy:
				// 客户端还没收到任何内容，错误交回生成服务（重新生成、换号或报错）：之前各轮都不在回复里，已写的轮数清掉
				longOutputRecovery(attempt.ctx, 0)
			case progress.Sending:
				// 发送阶段失败的这一轮没有输出，输出中途失败的这一轮已输出的部分合并进了回复
				longOutputRecovery(attempt.ctx, progress.Round-1)
			default:
				longOutputRecovery(attempt.ctx, progress.Round)
			}
		}
	}
}

// plainRoundInterrupt 包装抗截断关闭的 long- 续写这一轮的结束函数：本服务的期限结束这一轮时（aistudio.RoundDeadlineError）换成同样文字的普通错误
// 再转交，生成服务按抗截断之前的规则体面结束、中断记录按“本服务期限到期”记；其他原因原样转交。interrupt 为 nil 时返回 nil（不登记）
func plainRoundInterrupt(interrupt func(error)) func(error) {
	if interrupt == nil {
		return nil
	}
	return func(cause error) {
		var deadline *aistudio.RoundDeadlineError
		if errors.As(cause, &deadline) {
			cause = errors.New(deadline.Error())
		}
		interrupt(cause)
	}
}

// quietLoggedInterrupt 包装第 round 轮的结束函数（登记到请求上下文，见 generateContext.beginFirstRound、beginLongRound、beginFullRound）：本服务因
// 正文开始后上游静默结束这一轮时（原因为 RoundDeadlineError{Stage: quiet}，forwardEvents 与扣住期间的计时器两处）先写一行
// `自动续写 | 第 N 轮正文开始后上游静默 90s，结束这一轮改为断点续写`（WARN，docs/anti-truncation.md 3.17 第 10 条；秒数按实际阈值写），其他原因原样转交。
// interrupt 为 nil 时返回 nil（不登记）
func (service *trackedService) quietLoggedInterrupt(attempt continuationAttempt, round int, interrupt func(error)) func(error) {
	if interrupt == nil {
		return nil
	}
	return func(cause error) {
		var deadline *aistudio.RoundDeadlineError
		if errors.As(cause, &deadline) && deadline.Stage == aistudio.RoundDeadlineQuiet {
			service.requests.logRequestProgress(attempt.requestID, attempt.accountLabel, "WARN", fmt.Sprintf(
				"自动续写 | 第 %d 轮正文开始后上游静默 %s，结束这一轮改为断点续写", round, quietSeconds(attempt.phase.quietThreshold())))
		}
		interrupt(cause)
	}
}

// continuationFailureState 对续写后续轮次（第 round 轮）的失败照流内错误的规则处理（见 forwardEvents）：上游 4xx（发送时或流内）同样
// 记一行证据，末尾加“自动续写第 N 轮”（这一轮的失败不走 forwardEvents，见 upstream_error_log.go）；上游 401 经账户池的复核标记登录失效，
// 额度 429 写回冷却（已输出内容后的失败，不升档）；发出前被冷却拦下、输入超过上限等其他错误不处理。
// noOwnOutput 为换号接着写的新账号一个字都没有就以这个错误结束（第 7 步，docs/anti-truncation.md 3.12.4“账号照常冷却或复核”）：这个账号这次没有
// 正常输出过，按首事件错误的规则处理一次——额度 429 可以升档（applyQuotaCooldown 的 escalate 为真），403 无权限照单模型 403 的规则（连续 403 计数与
// 自动暂停、号池级 403、登记、阶梯冷却与需要验证账号，见 applyModelDenied）；换号循环收到首事件时不再记它的成功侧（见 continuationSignals）
func (service *trackedService) continuationFailureState(attempt continuationAttempt, round int, err error, noOwnOutput bool) {
	if err == nil {
		return
	}
	if noOwnOutput && attempt.signals != nil {
		attempt.signals.noOwnOutput.Store(true)
	}
	service.logUpstreamClientError(attempt.requestID, attempt.accountLabel, err, fmt.Sprintf("自动续写第 %d 轮", round))
	lease := attempt.lease
	if lease == nil {
		return
	}
	var cooling *aistudio.AccountCoolingDownError
	if errors.As(err, &cooling) {
		return
	}
	if aistudio.DefinitiveAuthenticationFailure(err) {
		if attempt.signals != nil {
			attempt.signals.authFailed.Store(true)
		}
		marked, stateErr := lease.MarkAuthenticationFailure(err)
		switch {
		case stateErr != nil:
			service.requests.logRequestProgress(attempt.requestID, attempt.accountLabel, "WARN", "自动续写失败后写回账号状态失败 | 原因="+progressReason(stateErr))
		case marked:
			service.workers.releaseUnschedulable(lease.Account().ID, unschedulableAuthRequired)
			service.noteAuthRequired(lease.Account().ID, attempt.accountLabel, authMarkFromCause(authFromStream, err))
		}
		return
	}
	pool := attempt.pool
	if noOwnOutput {
		pool = attempt.scope
		if isPermissionDenied(err) && !aistudio.DefinitiveWAARuntimeFailure(err) {
			// 首事件错误的单模型 403（换号循环里同样的判断：这里没有文件绑定、不是带图 Interaction 请求）
			accountID := lease.Account().ID
			if !accountLevelPermissionDenied(err.Error()) && !service.planLimitedActive(err) {
				service.recordForbiddenPause(lease, accountID, attempt.accountLabel, attempt.modelID)
			}
			if attempt.ctx != nil && attempt.ctx.Err() == nil && attempt.deniedRequest != nil {
				denied := service.applyModelDenied(
					attempt.ctx, lease, attempt.requestID, accountID, attempt.accountLabel, attempt.modelID, pool, err, err, attempt.deniedRequest, nil,
				)
				for _, stateErr := range denied.stateErrs {
					service.requests.logRequestProgress(attempt.requestID, attempt.accountLabel, "WARN", "自动续写失败后写回账号状态失败 | 原因="+progressReason(stateErr))
				}
			}
			return
		}
	}
	if _, ok, stateErr := service.applyQuotaCooldown(
		lease, attempt.accountLabel, attempt.modelID, err, "自动续写的后续轮次", pool, noOwnOutput, true,
	); ok && stateErr != nil {
		service.requests.logRequestProgress(attempt.requestID, attempt.accountLabel, "WARN", "自动续写失败后写回账号冷却失败 | 原因="+progressReason(stateErr))
	}
}

// continuationSwitchingMessage 为这一轮因账号失败准备换号接着写的进度行（WARN，只写日志，不含正文）；拦截救援阶梯第 4 级的拦截换号
// （aistudio.BlockedSwitchError，docs/anti-truncation.md 3.14.6）写“被上游拦截，准备换号接着写”，不写错误（原因已是“上游拦截（<原因>）”）
func continuationSwitchingMessage(progress aistudio.ContinuationProgress) string {
	finish := progress.RoundFinish
	if finish == "" {
		finish = "-"
	}
	if aistudio.BlockedSwitch(progress.Err) {
		return fmt.Sprintf("自动续写 | 第 %d 轮被上游拦截，准备换号接着写 | 方式=%s | 本轮结束原因=%s | 原因=%s | 已输出=%d 字节 | %s",
			progress.Round, progress.Mode, finish, progress.Stop, progress.VisibleBytes, continuationOutput(progress))
	}
	return fmt.Sprintf("自动续写 | 第 %d 轮因账号失败准备换号接着写 | 方式=%s | 本轮结束原因=%s | 原因=%s | 已输出=%d 字节 | %s | 错误=%s",
		progress.Round, progress.Mode, finish, progress.Stop, progress.VisibleBytes, continuationOutput(progress), progressReason(progress.Err))
}

// continuationWaitMessage 为下一轮等号池准入的进度行（同一轮同一原因最多一行）：原因的写法与重新生成、续写回退不准入时的请求说明相同
// （每分钟名额、出口令牌或冷却截止，见 aistudio/resend_admission.go）
func continuationWaitMessage(progress aistudio.ContinuationProgress) string {
	wait := progress.Wait.Round(100 * time.Millisecond)
	detail := progress.WaitDetail
	if detail == "" {
		detail = "-"
	}
	return fmt.Sprintf("自动续写第 %d 轮等待%s | 方式=%s | 原因=%s | 等待=%s", progress.Round, progress.WaitReason, progress.Mode, detail, wait)
}

// recoveryResultMessage 返回抗截断最终结果的日志级别与一行请求日志（docs/anti-truncation.md 3.17 第 6 条）：发过救援轮时写已救回、未救回或救援轮结束原因读不出；
// 没有发救援轮、因某个原因不续写时，以及标记核对之后仍缺标记（按 stop 结束）时写“不续写：<原因>”；只有延长轮、没有特别原因时不写
func recoveryResultMessage(progress aistudio.ContinuationProgress) (string, string) {
	reasons := strings.Join(progress.Triggers, ",")
	if reasons == "" {
		reasons = "-"
	}
	stop := progress.Stop
	if stop == "" {
		stop = "-"
	}
	lastError := ""
	if progress.Err != nil {
		lastError = " | 最后错误=" + progressReason(progress.Err)
	}
	switch {
	case progress.Result == "blocked":
		return "WARN", fmt.Sprintf("抗截断 | 救援轮结束原因读不出，如实返回 | 结束原因=%s | 轮数=%d", progress.Finish, progress.Round)
	case progress.Rescues == 0:
		if progress.Stop == "" {
			return "", ""
		}
		return "INFO", "抗截断 | 不续写：" + progress.Stop
	case progress.Result == "recovered" && progress.Stop != "":
		// 发过救援轮、按上游结束而另有不续写的原因（标记核对之后仍缺结束标记，按 stop 结束）
		return "INFO", "抗截断 | 不续写：" + progress.Stop
	case progress.Result == "recovered":
		return "INFO", fmt.Sprintf("抗截断 | 已救回 | 轮数=%d | 原因=%s | 最终结束原因=%s", progress.Round, reasons, progress.Finish)
	case progress.Result == "failed":
		return "WARN", fmt.Sprintf("抗截断 | 未救回，按配置返回错误（ANTI_TRUNCATION_NONSTREAM_FAILURE=error） | 轮数=%d | 原因=%s | 停止原因=%s%s",
			progress.Round, reasons, stop, lastError)
	case progress.Result == "partial":
		return "WARN", fmt.Sprintf("抗截断 | 未救回，按 max_tokens 返回已写内容 | 轮数=%d | 原因=%s | 停止原因=%s%s",
			progress.Round, reasons, stop, lastError)
	}
	return "", ""
}

// continuationRoundMessage 为一轮结束的进度行
func continuationRoundMessage(progress aistudio.ContinuationProgress) string {
	next := "结束（" + progress.Stop + "）"
	if progress.Next {
		next = fmt.Sprintf("第 %d 轮", progress.Round+1)
		if progress.Prefill != "" {
			next += "（" + progress.Prefill + "）"
		}
	}
	finish := progress.RoundFinish
	if finish == "" {
		finish = "-"
	}
	return fmt.Sprintf("自动续写 | 第 %d 轮结束 | 方式=%s | 本轮结束原因=%s | 本轮输入=%d | 本轮输出=%d | %s | 下一步=%s",
		progress.Round, progress.Mode, finish, progress.RoundInput, progress.RoundOutput, continuationOutput(progress), next)
}

// continuationOutput 返回续写进度行里的累计输出与总上限：有不计入总上限的输出（救援轮的思考、没有交给客户端的正文等，见 aistudio/continuation.go 的
// decodeRounds）时写明多少，累计输出因此可以超过总上限
func continuationOutput(progress aistudio.ContinuationProgress) string {
	uncounted := ""
	if progress.Uncounted > 0 {
		uncounted = fmt.Sprintf("（其中 %d 不计入总上限）", progress.Uncounted)
	}
	return fmt.Sprintf("累计输出=%d%s | 总上限=%d", progress.Output, uncounted, progress.Total)
}
