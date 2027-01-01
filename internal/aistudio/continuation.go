package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/replytail"
)

// 模型名带 long- 前缀的请求的自动续写与抗截断（long- 前缀的解析见 api 包 model_alias.go，开关与总上限见 LONG_OUTPUT_*；
// 抗截断的判定见 rescue.go 与 docs/anti-truncation.md）。
//
// 在 Playground GenerateContent 与 Build（Gemini API 经代理，第 4 步起，各轮按 Gemini API 格式编码，见 build.go 的 buildRoundWire）通道进行
// （Interaction 通道按普通请求处理），整个过程在同一个租约（同一账号、同一 Worker）上完成，不换号（full- 扣住期间因 429/401 换号接着写见 resume.go）；每一轮都是一次新的生成请求，经 doProtected
// （Build 为 DoProtected）照常取新的 WAA proof、计入每账号每分钟上限，发送前遵守号池的准入
// （每分钟窗口含其他租约的预占、出口令牌桶、账号短冷却，与重新生成共用同一套准入，见 resend_admission.go）。续写计划按模型能力与请求三选一：
//
//   - 官网续写（只在 Playground：Build 的编码没有这两个字段，经 Build 发送时按模拟续写，见 newContinuationPlanFor）：模型目录有能力码 91
//     （output_continuation，如 gemini-4-argon），总上限超过 32768、也超过目录的单轮上限（结构化输出与必须调用函数的请求不看后一条，见
//     officialSegmentsOnly）时照官网发送。目录的单轮上限不低于总上限的（如 gemini-4-neon）一轮普通请求就写得到总上限，按下面的模拟续写建计划。
//     编码为 generation config field 46 写 1、根 field 11 省略，第 N 轮（从 0 计）的输出上限为 min(总上限, (N+1)×32768)；上游以终止原因 22 结束，
//     或以 max_tokens 结束且同一帧带续写
//     token（候选 field 9）而本轮上限低于总上限时，下一轮复制原请求、根 field 17 写入最近的续写 token。某一轮中途断开（断流、异常结束等需要
//     救援的情形，判定表第 22 行）、又允许救援时，本请求从下一轮起永久改用模拟续写的编码与规则（中途断开时没有续写凭证，官网续写接不下去，
//     不再切回；见 afterOfficialBreak 与 docs/anti-truncation.md 3.11）：救援轮不写 field 46、恢复根 field 11，已写正文作为模型轮发回，
//     单轮上限按模型目录的单轮上限，用量、接缝、停止规则与预填充都按模拟续写。结束标记（end_marker.go）从第一段起就加，之后各段与切换后的各轮照样
//     带着，不在中途改系统指令；带续写凭证结束的一段放行标记过滤器扣住的全部内容（下一段接着同一次生成写，见 roundMarker.endSegment）。某一段以 stop
//     结束而缺标记、或结尾结构没闭合时，核对轮同样是模拟续写的一轮（stop 没有续写凭证），之后不再切回，但不算中途断开；某一段写到上限、总上限还没写满，
//     上游却没有给续写 token 时同样改用模拟续写接着写（延长轮，还没有正文时为思考耗尽重发），也不算中途断开（recovery 标志 token_lost，见
//     decodeRounds 的 tokenLost）；工具包裹都不加（一次调用整段到达，被切断时整段都没了，见 wrap.go）；
//   - 模拟续写：其他模型（或能力码 91 的模型总上限不超过 32768 或目录的单轮上限）。总上限超过单轮上限时，本轮以 max_tokens 结束（达到单轮上限、
//     总输出还没到总上限）、有新的正文且没有客户端函数调用与媒体输出时发延长轮（代码执行与搜索来源不再停止续写）；总上限不超过单轮上限时为“只救援”
//     的计划（不延长，第一轮请求与没给最大输出的普通请求逐字节相同，总上限更小时只有最大输出不同；能力码 91 的模型一轮停在 32768 附近、没写到发送的
//     上限时例外，照样延长，见 decodeRounds 的 stepped）。上游断流、空闲期限到期、以 other/unspecified/工具类原因或 MALFORMED_RESPONSE 半截
//     结束、只交出了思考等情形按判定表发救援轮（每请求最多 ANTI_TRUNCATION_MAX_ROUNDS 轮，默认 5，0 到 8，见 rescue.go）；续写的一轮在发送时网络就断了
//     同样按断流，救援轮因断流、静默等没写出正文时把同一轮原样再发（见 emptyRetry）。延长轮与救援轮都把已输出的正文
//     （与代码执行片段，按片段，去掉签名）作为模型轮放在历史末尾（只交出了思考、还没有正文时不带模型轮），是否原样以模型轮结尾与客户端预填充
//     共用 prefill.go 的同一套规则：名单与判断函数
//     （NativePrefillModel）、拒绝的识别（prefillRejectedError）与按“模型 + 通道”记 prefillRejectionTTL 的记忆。能原生预填充、近期没被拒过的
//     模型原样以模型轮结尾；上游以 400 拒绝时（发送时或流尾）记住这个模型，在这一轮内改为补用户消息重发（不换号，重发前同样预占、
//     等号池准入，不经 PrefillRetryError 换号：那只用于普通请求与 long- 请求的第一轮），之后各轮与之后的请求直接补用户消息；
//     其余模型在末尾补一条请模型从断开处接着写的用户消息（ContinuationPrompt）。新一轮开头按接缝规则处理（末尾重叠、重写半句、词中断开、
//     补空格、从头重写检测，见 seam.go），后续轮次的思考与思考签名不输出（工具调用的签名保留），思考强度降到最低（只降不升，见
//     lowerContinuationThinking；只交出了思考后断流的重发保留原思考配置），搜索来源里正文片段的位置换算到合并后的正文（见 shiftGrounding；
//     来源与引用事件带轮次 Event.Round，下标不偏移，多轮来源的合并在协议层的非流式累积处）。带函数声明与 Google 内置工具（联网搜索、URL Context、
//     代码执行、-online）的请求同样续写，救援轮保留原工具与工具配置；救援轮与交出前的重新生成在模型表现出想调工具之后加工具说明
//     （见 tool_unavailable_hint.go）；
//   - 结构化输出（JSON 模式或 response schema）：“只体面结束”的计划，不延长、不发救援轮（第二轮会从头再出一个 JSON），需要救援时交出已写内容、
//     按 max_tokens 结束；写到单轮上限照现在如实 max_tokens。
//
// 与客户端还没收到内容时的重新生成（regenerate.go）的嵌套：重新生成只在还没向下游交出任何事件时发生，只可能落在第一轮；续写计划在 Generate 里
// 按请求算一次（每次重发复用），官网续写的编码（config[45]、省略根 field 11）照旧，各轮的合并用量在每次发送的解码里从头计，被放弃那次的
// 用量不会并进来；第一轮还没交出事件就以可重新生成的原因结束（regenerableFinish、空回复、只有思考、内容拦截）时不报告这一轮结束（这次结果可能被放弃，
// 见 longOutputRounds.mayRegenerate）。续写决定发第二轮之后（longOutputRounds）不再重新生成，失败按判定表结束；重新生成次数与续写轮数各算各的。
// 续写的后续轮次在 Generate 的原始上下文上发送（不用重发的上下文）：首事件计时不因续写的各轮重新起算。
//
// 流尾：每一轮的流尾 google.rpc 状态（见 decoder.go 的 playgroundTrailerError）在这一轮的帧之后、续写判断之前处理：完成帧 stop 之后的流尾错误
// 按回答已完整处理（判定表第 15 行，见 completed_trailer.go）；完成帧为上游拦截类、读不出、第 16a 行或只许有限几轮的结束原因时按结束原因判定
// （错误不可续写时不在刚报错的账号上续写），错误只交给生成服务处理账号状态（见 rescue.go 的 judgeAfterFinish）；其他流尾错误按判定表（5xx 断点续写、504 与 4xx 体面结束）。
//
// 对客户端无感：各轮的正文、思考与工具事件按顺序接成一条流，用量与结束事件只在最后发一次（各轮用量合并，见 mergeContinuedUsage），
// 不再续写时上游的 22 按 max_tokens 结束。第一轮还没向下游交出内容就失败时与普通请求相同（以该错误结束，由 Generate 重新生成、app 层换号）；
// 已交出内容之后救不回时不报错，先交出已收到的正文，再按 max_tokens 结束、带合并后的用量与真实原因（Event.ProviderReason，流式与非流式都完整
// 返回已输出的内容，见 finishGraceful；客户端要求非流式、抗截断参数要求返回错误时交出 *AntiTruncationFailedError）。每一轮（含第一轮）
// 经 ContextWithContinuationObserver 报告进度：生成服务写请求日志，并在开始下一轮时重新计算总时长上限、刷新空闲期限的计时；本服务的
// 期限到期时生成服务经 ContinuationProgress.Interrupt 只结束这一轮（首事件后空闲期限到期按断点续写，总时长上限到期体面结束）。

const (
	// continuationRoundTokens 为官网自动续写每轮增加的输出上限
	continuationRoundTokens = 32768
	// longOutputMaxRounds 为一次 long- 请求最多的轮数（含第一轮），防止上游每轮只输出很少时无限续写
	longOutputMaxRounds = 64
	// seamWindow 为模拟续写在新一轮开头最多扣住、与已输出正文末尾比对的字节数
	seamWindow = 1024
	// seamMinOverlap 为认定新一轮开头重复了已输出正文末尾的最少字节数：更短的相同前后缀按巧合处理，原样保留
	seamMinOverlap = 20
	// continuationWaitStep 为等待号池准入时报告进度的间隔（生成服务据此刷新空闲期限的计时）
	continuationWaitStep = 5 * time.Second
)

// 自动续写方式（写进请求日志）
const (
	ContinuationOfficial  = "官网续写"
	ContinuationSimulated = "模拟续写"
	// ContinuationSimulatedAfterOfficial 为官网续写某一轮中途断开之后改用的模拟续写（docs/anti-truncation.md 3.11、3.17 第 3 条）：
	// 切换后的第一轮与之后的延长轮写这个方式，之后的救援轮照各自的种类写
	ContinuationSimulatedAfterOfficial = "模拟续写（官网续写中断后）"
)

// 模拟续写下一轮的接续方式（写进请求日志）
const (
	ContinuationPrefillNative = "原生预填充"
	ContinuationPrefillPrompt = "补用户消息"
)

// ContinuationStage 为自动续写进度的阶段
type ContinuationStage int

const (
	// ContinuationRoundEnd 为一轮结束：Next 为真时接着发下一轮，否则整个请求在这一轮结束（Stop 为原因）
	ContinuationRoundEnd ContinuationStage = iota + 1
	// ContinuationWaiting 为下一轮在等号池准入（WaitReason：账号每分钟窗口、出口令牌或账号短冷却），Wait 为还要等的时间；
	// 等待中每 5 秒报告一次
	ContinuationWaiting
	// ContinuationSending 为下一轮开始发送（准备 WAA proof 之前）
	ContinuationSending
	// ContinuationFailed 为第二轮起发送失败（Sending 为真）或输出中途失败：不报错，已输出的内容完整返回，按 max_tokens 结束；
	// Err 为原因（生成服务据此照常处理账号状态：额度冷却、登录失效），Stop 为写进日志的说明
	ContinuationFailed
	// ContinuationSkipped 为 long- 请求这次建不出续写计划（Stop 为原因，例如模型经 Interaction 生成），按普通请求发送
	ContinuationSkipped
	// ContinuationFirstRound 为第一轮开始解码：Interrupt 为结束第一轮的函数（生成服务登记，期限到期时只结束这一轮，不重新计算总时长上限）
	ContinuationFirstRound
	// ContinuationResult 为抗截断的最终结果（每次解码结束时报告一次；没有结果、也没有不续写的原因时 Result、Recovery 与 Stop 都为空，
	// 生成服务只据此清除登记的结束函数）：Result、Recovery、Triggers、Rescues、Finish 与 Stop 见 ContinuationProgress
	ContinuationResult
	// ContinuationSwitching 为这一轮（Round）因账号失败（429 额度类、401 登录失效或发出前被由 429 写入的额度类冷却拦下，Stop 为中文原因，Err 为错误）
	// 准备换号接着写（第 7 步，docs/anti-truncation.md 3.12.2 共同部分第 2 条）：之后交出 *ResumableError。只写日志，不处理账号状态（由接手的一方
	// 处理一次：full- 在换号循环里，共同部分第 3 条）；RoundFinish 为这一轮的结束原因，VisibleBytes 为已写的可见正文字节数
	ContinuationSwitching
)

// ContinuationProgress 为自动续写的进度
type ContinuationProgress struct {
	Stage ContinuationStage
	// Mode 为续写方式（ContinuationOfficial、ContinuationSimulated、官网续写中途断开之后的 ContinuationSimulatedAfterOfficial，救援轮另有各自的方式）
	Mode string
	// Round 为刚结束（RoundEnd）或即将发送（Waiting、Sending、Failed）的轮次，从 1 计
	Round int
	// RoundFinish 为刚结束这一轮的上游结束原因（22 为 continuation）
	RoundFinish string
	// RoundInput 为这一轮上游报告的输入 token（模拟续写的后续轮次含发回上游的已输出正文）；RoundOutput 为这一轮的输出 token
	// （正文与思考），Output 为到这一轮为止各轮累计，Total 为输出总上限；Uncounted 为累计里不计入总上限的部分（救援轮的思考、没有交给客户端的
	// 正文，与从头重写之前的各轮，见 decodeRounds 的 spent），没有时为 0
	RoundInput, RoundOutput, Output, Total, Uncounted int64
	// Next 为接着发下一轮；Stop 为不再续写的原因（Next 为假时）
	Next bool
	Stop string
	// Prefill 为模拟续写下一轮的接续方式（ContinuationPrefillNative、ContinuationPrefillPrompt）
	Prefill    string
	Wait       time.Duration
	WaitReason ContinuationWaitReason
	// WaitDetail 为等待的具体原因（每分钟名额、出口令牌或冷却截止，写法与重新生成不准入时的说明相同，见 resend_admission.go）
	WaitDetail string
	// Sending 为 ContinuationFailed 发生在发送阶段（这一轮还没有任何输出）
	Sending bool
	Err     error
	// FrameShape 为 ContinuationFailed 的这一轮读流中断时最后一个带内容的帧的形态摘要（字段有无与字节数，不含内容，见 frame_shape.go），
	// 其他情况为空串：生成服务附在这一行日志末尾
	FrameShape string
	// Interrupt 在 FirstRound、以及 RoundEnd 且 Next 为真时给出：结束正在进行（或即将开始）的这一轮（等号池准入、发送与输出都算），按判定表
	// 处理（Err 为 *ContinuationInterruptedError，cause 为 *RoundDeadlineError：首事件后空闲期限、上游静默断点续写，总时长上限、绝对总时长上限
	// 体面结束）。生成服务在本服务的期限到期时调用它，不结束整个请求；这一轮结束后调用不再有作用
	Interrupt func(cause error)
	// Trigger 为 RoundEnd 时这一轮的触发码（账本 recovery 的写法，如 interrupted、extend），没有触发时为空
	Trigger string
	// Unary 在 FirstRound 与 RoundEnd 时给出：本次 Generate 的各轮都经单次调用（Build 只限付费权益的模型，见 BuildUsesUnary），每一轮整段生成完才
	// 一次返回、生成期间没有任何上游字节。生成服务据此不按正文开始后上游静默判断（第 5 步，docs/anti-truncation.md 3.13），这些轮次仍按首事件后
	// 空闲期限（REQUEST_TIMEOUT）
	Unary bool
	// LogOnly 为 ContinuationFailed 只写日志、不处理账号状态（long- 请求按配置返回错误时：错误另作为流内错误交给生成服务处理一次；抗截断关闭的 long- 与
	// 按官网分段的请求在客户端还没收到任何内容时把错误交回 Generate 时同样，见 legacyHandBackRound）。
	// full- 请求恒为假：按配置返回错误时错误作为首个事件交给生成服务，账号状态只在这里按流内错误的规则处理一次（生成服务对这个错误不再按
	// 首事件错误处理，见 app 包 generateForModel）
	LogOnly bool
	// Result 为 ContinuationResult 的结果：recovered（救回）、partial（救不回，交出已写内容）、failed（救不回，按配置返回错误）、
	// blocked（救援轮的结束原因读不出，如实结束）、extended（只有延长轮）；没有结果、只有不续写的原因时为空。Recovery 为写进账本 recovery 列的整串
	// （如 recovered:interrupted）；Triggers 为各次触发的中文原因；Rescues 为发过的救援轮数；Finish 为最终的结束原因
	Result, Recovery string
	Triggers         []string
	Rescues          int
	Finish           string
	// VisibleBytes 为 ContinuationSwitching 时已写的可见正文字节数（各轮累计，判定表的 S）
	VisibleBytes int
	// NoOwnOutput 为 ContinuationFailed 时这次 Generate（这个账号）没有任何上游输出（第 7 步：换号接着写的新账号第 0 轮一个字都没有就以不换号的错误
	// 结束，交出的是之前账号写的内容）：生成服务按首事件错误的规则处理这个账号一次（429 可以升档、403 照单模型 403 的规则），不记成功侧
	NoOwnOutput bool
}

// ContinuationInterruptedError 为生成服务经 ContinuationProgress.Interrupt 结束了续写的某一轮（第二轮起），Cause 为原因
// （本服务的首事件后空闲期限、总时长上限到期等）
type ContinuationInterruptedError struct {
	Cause error
}

func (e *ContinuationInterruptedError) Error() string {
	if e.Cause == nil {
		return "本服务结束了自动续写的这一轮"
	}
	return e.Cause.Error()
}

func (e *ContinuationInterruptedError) Unwrap() error {
	return e.Cause
}

type continuationContextKey struct{}

// ContextWithContinuationObserver 登记自动续写进度的接收方（生成服务写请求日志、续期请求期限）
func ContextWithContinuationObserver(ctx context.Context, observer func(ContinuationProgress)) context.Context {
	if observer == nil {
		return ctx
	}
	return context.WithValue(ctx, continuationContextKey{}, observer)
}

func reportContinuation(ctx context.Context, progress ContinuationProgress) {
	if observer, ok := ctx.Value(continuationContextKey{}).(func(ContinuationProgress)); ok {
		observer(progress)
	}
}

// officialContinuation 为官网自动续写本轮的编码设置：round 从 0 计，token 为上一轮给出的续写 token（第一轮为空），total 为输出总上限
type officialContinuation struct {
	round int
	token string
	total int64
}

// continueGenerationConfig 为官网自动续写开启续写（generation config field 46 为 1），并把输出上限换算为第 round 轮的累计上限
func continueGenerationConfig(config []any, round int, total int64) []any {
	for len(config) < 46 {
		config = append(config, nil)
	}
	config[45] = int64(1)
	if _, ok := config[3].(int64); ok {
		config[3] = min(total, int64(round+1)*continuationRoundTokens)
	}
	return config
}

// longOutputPlan 为一次 long-、full- 请求的续写计划
type longOutputPlan struct {
	official bool
	// full 为 full- 请求（一次性交付，Generate 扣住整篇回复，见 full_output.go）：只带 full- 时第一轮就结束不报告这一轮结束（时间线不多一行，
	// 见 decodeRounds），延长轮不标记租约服务 long- 请求
	full bool
	// extend 为允许延长轮（总上限超过单轮上限；官网续写恒为真）；为假时是“只救援”的计划（或结构化输出的“只体面结束”计划），一轮就能写到总上限
	extend bool
	// refill 为“只救援”的计划里，这一轮有白耗的输出（没有计入总上限）时写到本轮上限仍可再写一轮，补足到总上限；有官网续写能力的模型没写到本轮上限就停
	// 在 32768 附近时同样（见 decodeRounds 的 fullRound）。LONG_OUTPUT_MAX_TOKENS=0（不延长）时为假
	refill bool
	// structured 为结构化输出的“只体面结束”计划：不延长、不发救援轮，需要救援时按 3.16 体面结束
	structured bool
	// model 为目录模型 ID（原生续写的名单、拒绝记忆与准入的冷却范围都按它）
	model string
	// total 为输出总上限（正文与思考合计，见 longOutputTotal；不延长的计划为 min(总上限, 单轮上限)，即第一轮发送的上限）；roundLimit 为单轮上限
	// （官网续写为 32768，模拟续写为模型目录的输出上限）；catalogLimit 为模型目录的单轮输出上限（官网续写计划记下，中途断开改用模拟续写之后按它，见 afterOfficialBreak）
	total, roundLimit, catalogLimit int64
	// prefill 为模拟续写下一轮原样以模型轮结尾（能原生预填充的模型；上游拒绝后改为假）
	prefill bool
	// continued 为模型有官网续写能力（能力码 91）并经 Playground 发送，不论这次按不按官网分段：不用工具包裹（见 wrapEligible），核对轮被拦截或没问成时
	// 另有规则（见 guard 与 checkEnding）
	continued bool
	// broken 为官网续写中途断开之后改用的模拟续写计划（official 为假，见 afterOfficialBreak）：方式写“模拟续写（官网续写中断后）”
	broken bool
}

// longOutputTotal 返回 long-、full- 请求的输出总上限（正文与思考合计）：对所有模型都固定取 LONG_OUTPUT_MAX_TOKENS（默认 65536，即官网单次请求最多的
// 输出），客户端给出的最大输出不论大小都不改变它，也不改变单轮发给上游的上限；0 为不延长，按模型的单轮上限（所有者 12-23，docs/anti-truncation.md
// 3.4“每个请求的总上限”）
func longOutputTotal(request GenerateRequest, defaults GenerationDefaults) int64 {
	if request.LongOutputDefaultTokens > 0 {
		return request.LongOutputDefaultTokens
	}
	return defaults.MaxOutputTokens
}

// officialOutputTotal 返回 long-、full- 请求在有官网续写能力（能力码 91）的模型上的总上限（longOutputTotal，不超过官网对这个模型的续写总量）：抗截断
// 关闭的 long- 超过官网每段的 32768 就按官网分段，其余另看目录的单轮上限（见 newContinuationPlan）。模型没有官网续写能力，或
// LONG_OUTPUT_MAX_TOKENS=0（不延长）时为 0
func officialOutputTotal(request GenerateRequest, defaults GenerationDefaults) int64 {
	if defaults.ContinuedOutputTokens <= 0 || request.LongOutputDefaultTokens <= 0 {
		return 0
	}
	return min(longOutputTotal(request, defaults), max(defaults.MaxOutputTokens, defaults.ContinuedOutputTokens))
}

// longOutputUnsupported 返回 long-、full- 请求建不出续写计划的原因（按普通请求发送，客户端的最大输出照普通请求的规则），能建时为空串：模型经 Interaction
// 生成，图片、语音、转写请求或要求非文本输出，模型目录没有单轮上限
func longOutputUnsupported(config GenerationConfig, defaults GenerationDefaults) string {
	switch {
	case defaults.InteractionStream:
		return "该模型经 Interaction 通道生成"
	case defaults.ImageRoute:
		return "该模型是图片模型"
	case defaults.MaxOutputTokens <= 0:
		return "模型目录没有单轮输出上限"
	case config.SpeechConfig != nil || config.TranscriptionConfig != nil || config.ImageConfig != nil:
		return "语音、转写或图片请求"
	}
	for _, modality := range config.ResponseModalities {
		if modality != ResponseModalityText {
			return "请求要求非文本输出"
		}
	}
	return ""
}

// newContinuationPlan 按请求与模型目录生成续写计划（modelID 为目录模型 ID）；建不出时返回 nil 与原因（按普通请求发送，与不带前缀的请求
// 逐字节相同；full- 请求照样扣住、一次性交付，见 full_output.go）：不是 long-、full- 请求（原因为空），或见 longOutputUnsupported。
// 带函数声明与 Google 内置工具（联网搜索、URL Context、地图、代码执行、-online）的请求照常建计划（所有者第 5、6 条，方案 3.10）：
// 来源按轮次交出、在协议层合并，代码执行片段进入救援轮的模型轮。
//
// 总上限见 longOutputTotal，与客户端给出的最大输出无关。有官网续写能力的模型分两类：
//   - 目录的单轮上限不低于总上限（如 gemini-4-neon，65536）：只发一轮普通请求，不分段。这一类的各个模型都有普通请求一轮写到 32768 以上的线上记录
//     （docs/anti-truncation.md 3.11.1）；不分段就不依赖续写 token。目录的上限写高了、一轮实际只写到 32768 时照样延长（见 decodeRounds 的 stepped）；
//   - 单轮上限低于总上限（如 gemini-4-argon，32768；LONG_OUTPUT_MAX_TOKENS 配得比目录高时同样）：总上限超过 32768 就按官网的分段方式分轮（官网
//     Output length 超过 32768 时同样分多段续写），思考由上游接着，不像模拟续写那样丢掉。
//
// 结构化输出与必须调用函数的请求不看目录的单轮上限，超过 32768 就分段（见 officialSegmentsOnly）。
//
// 其余按模拟续写：结构化输出（JSON 模式或 response schema：上游按约束解码要求回复从头就是一个完整的 JSON，第二轮不会接着写半截的 JSON）建
// “只体面结束”的计划；总上限超过单轮上限时建可延长的计划；否则（LONG_OUTPUT_MAX_TOKENS 为 0 或不超过单轮上限）建“只救援”的计划。不延长的计划
// 总上限为第一轮发送的上限 min(总上限, 单轮上限)
func newContinuationPlan(request GenerateRequest, defaults GenerationDefaults, modelID string) (*longOutputPlan, string) {
	return newContinuationPlanFor(request, defaults, modelID, ChannelPlayground)
}

// newContinuationPlanFor 按发送通道生成续写计划（见 newContinuationPlan）：经 Build 发送时不建官网续写计划（Build 的 Gemini API 编码没有官网续写的
// field 46 与续写 token，能力码 91 的模型按模拟续写），原生预填充的拒绝记忆按“模型 + 通道”
func newContinuationPlanFor(request GenerateRequest, defaults GenerationDefaults, modelID string, channel Channel) (*longOutputPlan, string) {
	if channel == ChannelBuild {
		defaults.ContinuedOutputTokens = 0
	}
	if !request.LongOutput && !request.FullOutput || legacyLongRequest(request) {
		// 抗截断关闭的 long- 请求不建抗截断的续写计划（按抗截断之前的规则，见 legacy_long.go）
		return nil, ""
	}
	if skip := longOutputUnsupported(request.Config, defaults); skip != "" {
		return nil, skip
	}
	structured := structuredOutput(request.Config)
	// oneRound 为不分段时一轮写得到的输出：总上限不超过它就只发一轮普通请求。不低于 32768：目录写得更低的模型，总上限不超过 32768 时照旧不分段
	oneRound := max(continuationRoundTokens, defaults.MaxOutputTokens)
	if officialSegmentsOnly(request) {
		oneRound = continuationRoundTokens
	}
	total := longOutputTotal(request, defaults)
	switch official := officialOutputTotal(request, defaults); {
	case official > oneRound:
		return &longOutputPlan{
			official: true, full: request.FullOutput, extend: true, structured: structured, model: modelID, total: official,
			roundLimit: continuationRoundTokens, catalogLimit: defaults.MaxOutputTokens, continued: true,
		}, ""
	case official > continuationRoundTokens:
		// 只是改成一轮，总上限与分段时相同
		total = official
	}
	// 原样以模型轮结尾与客户端预填充共用名单与拒绝记忆（prefill.go）：近期在这个通道被拒过的模型直接补用户消息
	prefill := NativePrefillModel(modelID) && !prefillRecentlyRejected(channel, modelID, time.Now())
	plan := &longOutputPlan{
		model: modelID, full: request.FullOutput, total: min(total, defaults.MaxOutputTokens), roundLimit: defaults.MaxOutputTokens, prefill: prefill,
		continued: defaults.ContinuedOutputTokens > 0,
	}
	switch {
	case structured:
		plan.structured = true
	case total > defaults.MaxOutputTokens:
		plan.total, plan.extend = total, true
	default:
		plan.refill = request.LongOutputDefaultTokens > 0
	}
	return plan, ""
}

// officialSegmentsOnly 判断请求写到单轮上限之后只有官网分段能接着写：结构化输出（第二轮会从头再出一个 JSON）与必须调用函数的请求不加结束标记，也不能
// 模拟续写，在有官网续写能力的模型上总上限超过 32768 就照官网分段，不看目录的单轮上限（一轮普通请求停在 32768 附近时就没有别的接法了）
func officialSegmentsOnly(request GenerateRequest) bool {
	return structuredOutput(request.Config) || request.Tools.ToolConfig.Mode == "required"
}

// structuredOutput 判断请求要求结构化输出：带 response schema，或输出 MIME 类型不是普通文本（application/json、text/x.enum 等）
func structuredOutput(config GenerationConfig) bool {
	if len(config.ResponseSchema) > 0 {
		return true
	}
	mime := strings.ToLower(strings.TrimSpace(config.ResponseMIMEType))
	return mime != "" && mime != "text/plain"
}

// shiftGrounding 把模拟续写后续轮次的搜索来源（groundingMetadata）里正文片段的位置换算到合并后的正文：上游按本轮的正文给出位置
// （字节），offset 为本轮正文第 0 字节在合并正文中的位置（之前各轮放行的正文字节数减去接缝去掉的、加上补上的字节数）。没有位置
// （EndIndex 为 0）的片段原样保留。Playground 的引用（citationMetadata）只有地址与标题、不带位置，不需要换算
func shiftGrounding(grounding GroundingMetadata, offset int) *GroundingMetadata {
	if offset != 0 && len(grounding.Supports) > 0 {
		supports := slices.Clone(grounding.Supports)
		for index := range supports {
			if segment := &supports[index].Segment; segment.EndIndex > 0 {
				segment.StartIndex = max(0, segment.StartIndex+offset)
				segment.EndIndex = max(0, segment.EndIndex+offset)
			}
		}
		grounding.Supports = supports
	}
	return &grounding
}

// roundHistory 为模拟续写各轮放行的片段（下一轮的模型轮按它构造，docs/anti-truncation.md 3.10.3 第 4 条）：相邻的正文并成一个文字 part，
// 代码执行与执行结果按出现的顺序各一个 part，都不带签名（与已在生产运行的模拟续写相同，模型轮是纯内容）。没有代码执行时只有一个文字 part，
// 与原先按合并正文构造的模型轮相同；函数调用与媒体输出所在的一轮之后不再续写，不进模型轮
type roundHistory struct {
	parts []Part
	text  *strings.Builder
}

// addText 并入一段正文
func (history *roundHistory) addText(text string) {
	if text == "" {
		return
	}
	if history.text == nil {
		history.text = &strings.Builder{}
		history.parts = append(history.parts, Part{})
	}
	history.text.WriteString(text)
	history.parts[len(history.parts)-1].Text = history.text.String()
}

// addPart 追加一个代码执行或执行结果片段（去掉签名），之后的正文另起一个文字 part
func (history *roundHistory) addPart(part Part) {
	part.ThoughtSignature = ""
	history.parts = append(history.parts, part)
	history.text = nil
}

// clone 返回独立的副本（救援换号接着写时从续写状态取：这次尝试在交出新的状态之前失败时，换号循环把原状态挂到下一次尝试上，原状态不能被改）
func (history roundHistory) clone() roundHistory {
	copied := roundHistory{parts: slices.Clone(history.parts)}
	if history.text != nil {
		copied.text = &strings.Builder{}
		copied.text.WriteString(history.text.String())
	}
	return copied
}

// snapshot 返回当前的片段（副本）
func (history *roundHistory) snapshot() []Part {
	return slices.Clone(history.parts)
}

// mode 返回续写方式
func (plan *longOutputPlan) mode() string {
	switch {
	case plan.official:
		return ContinuationOfficial
	case plan.broken:
		return ContinuationSimulatedAfterOfficial
	}
	return ContinuationSimulated
}

// afterOfficialBreak 返回官网续写某一轮中途断开（判定表第 22 行）之后改用的模拟续写计划（docs/anti-truncation.md 3.11.2）：本请求从下一轮起
// 永久按模拟续写的编码与规则（中途断开时没有续写凭证，不再切回官网续写）。单轮上限按模型目录的单轮上限（不再用官网的 32768），总上限与
// 能否延长不变；能否原样以模型轮结尾按 prefill.go 的名单与拒绝记忆（按“模型 + 通道”）现算，不在名单里的模型（如 gemini-4-argon）补用户消息
// 加续写提示。结构化输出照样只体面结束（第二轮会从头再出一个 JSON）；结束标记照第一段的注入带着（不在中途改系统指令），工具包裹照样不加。核对轮，
// 与写到上限却没有续写凭证的一段之后的那一轮，同样经这里改用模拟续写，但上一段是写完或写满了、没有断开：由调用方把 broken 改回假
func (plan *longOutputPlan) afterOfficialBreak(channel Channel, now time.Time) *longOutputPlan {
	switched := *plan
	switched.official, switched.broken = false, true
	if plan.catalogLimit > 0 {
		switched.roundLimit = plan.catalogLimit
	}
	switched.prefill = NativePrefillModel(plan.model) && !prefillRecentlyRejected(channel, plan.model, now)
	return &switched
}

// prefillMode 返回模拟续写下一轮的接续方式
func (plan *longOutputPlan) prefillMode() string {
	if plan.official {
		return ""
	}
	if plan.prefill {
		return ContinuationPrefillNative
	}
	return ContinuationPrefillPrompt
}

// firstRequest 返回第一轮的请求：官网续写按第 0 轮编码；其余第一轮的输出上限为 min(单轮上限, 总上限)，不看客户端给出的最大输出（总上限不低于单轮上限
// 时与没给最大输出的普通请求逐字节相同）
func (plan *longOutputPlan) firstRequest(request GenerateRequest) GenerateRequest {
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
func (plan *longOutputPlan) officialRound(request GenerateRequest, round int, token string) GenerateRequest {
	request.continuation = &officialContinuation{round: round, token: token, total: plan.total}
	return request
}

// simulatedRound 返回模拟续写下一轮（延长轮与救援轮）的请求：已输出的片段（正文与代码执行，见 roundHistory）作为模型轮接在历史末尾
// （历史本来以模型轮结尾时并进那一轮），不能原生预填充时再补一条请模型接着写的用户消息（ContinuationPrompt，加了结束标记时后面接一句，
// 见 continuationPrompt）；parts 为空（只交出了思考、还没有正文）时不带模型轮、不加提示（空正文的模型轮编码直接失败，见 encodeContents）。
// 输出上限为 limit，思考强度降到最低（续写只需要接着写，思考只保留在第一轮）。工具、工具配置、安全设置与系统指令照原请求（工具说明由调用方
// 按轮设置；结束标记规则与历史补的标记随请求带着）
func (plan *longOutputPlan) simulatedRound(request GenerateRequest, parts []Part, limit int64) GenerateRequest {
	prompt := ""
	if !plan.prefill {
		prompt = continuationPrompt(request)
	}
	return plan.roundWithPrompt(request, parts, limit, prompt)
}

// roundWithPrompt 为 simulatedRound 的构造：prompt 为补在最后的用户消息，为空时原样以模型轮结尾（原生预填充）。标记核对轮一律补
// MarkerCheckPrompt（docs/anti-truncation.md 3.8.1），拦截救援阶梯第 2–4 级一律补那一级的写法要求（3.8.6）。官网续写中途断开之后的救援轮
// （afterOfficialBreak）收到的是按官网续写编码的第一轮请求：一律去掉官网续写的设置（不写 generation config field 46、恢复根 field 11、不带续写
// token），按模拟续写编码
func (plan *longOutputPlan) roundWithPrompt(request GenerateRequest, parts []Part, limit int64, prompt string) GenerateRequest {
	request.continuation = nil
	if len(parts) > 0 {
		contents := slices.Clone(request.Contents)
		if count := len(contents); count > 0 && contents[count-1].Role == RoleAssistant {
			last := contents[count-1]
			last.Parts = append(slices.Clone(last.Parts), parts...)
			contents[count-1] = last
		} else {
			contents = append(contents, Content{Role: RoleAssistant, Parts: parts})
		}
		if prompt != "" {
			contents = append(contents, Content{Role: RoleUser, Parts: []Part{{Text: prompt}}})
		}
		request.Contents = contents
	}
	request.Config.MaxOutputTokens = &limit
	request.MinOutputTokens = 0
	request.Config = lowerContinuationThinking(request.Config)
	return request
}

// nextRound 为续写循环决定发的下一轮
type nextRound struct {
	// kind 为救援轮的种类，0 为延长轮
	kind rescueKind
	// plain 为不带模型轮、不加提示（只交出了思考、还没有正文）；keepThinking 为保留原思考配置（断流类的这种重发）
	plain, keepThinking bool
	// limit 为这一轮的输出上限（模拟续写）；shrunk 为它比单轮上限与剩余额度都小（流尾 504 之后减半了的上限，官网续写中断后的思考耗尽重发照第一轮的
	// 上限），写到它照样延长，不按“达到输出总上限”结束；
	// official、token 为官网续写的轮次（从 0 计）与续写 token
	limit    int64
	shrunk   bool
	official int
	token    string
	// hint 为救援轮加在系统指令末尾的工具说明（见 tool_unavailable_hint.go），不加时为空；延长轮恒为空。hintSign 为加说明的迹象（写日志，第 17 行的
	// 重发沿用说明时照写）
	hint, hintSign string
	// wrap 为下一轮仍用工具包裹（回执续接，见 wrap.go），instruction 为最新一批最后一条回执带的指令；degrade 为下一轮是包裹降级之后的第一轮
	// （合并成纯文本模型轮、补用户消息，docs/anti-truncation.md 3.6.8）；wrapPrefill 为包裹的下一轮写进日志的接续方式
	wrap, degrade bool
	instruction   string
	wrapPrefill   string
	// switched 为官网续写中途断开之后改用模拟续写的第一轮（docs/anti-truncation.md 3.11）：方式写“模拟续写（官网续写中断后）”；核对轮与没有续写凭证的
	// 一段之后的那一轮不算断开，恒为假
	switched bool
	// rung 为这一轮按上游内容拦截救援阶梯发的级（docs/anti-truncation.md 3.14.6；0 为不是阶梯轮，1 为原样续写）：2–4 级的最后一条用户轮换成
	// BlockedContinuationPrompts（原生预填充名单内的模型也补用户轮），包裹的回执指令另接写法句（见 wrapInstructionFor）；blockReason 为拦截原因。
	// 第 17 行的重发沿用被拦那一轮的级
	rung        int
	blockReason string
	// shape 为结尾核对轮要点名的结构（kind 为 rescueShape 时不为 nil，docs/anti-truncation.md 3.5.5）：补用户消息方式按它渲染 TailCheck*Prompt，
	// 包裹的回执指令按它渲染 wrapInstructionTail*；merged 为假（P2）时这一轮另做收口检查与失败退回
	shape *shapeCheck
}

// mode 返回下一轮写进日志的方式（仍包裹的回执续接轮为包裹续写或包裹核对，包裹降级之后的轮不算包裹）
func (next nextRound) mode(plan *longOutputPlan) string {
	switch {
	case next.kind == rescueShape:
		// 结尾核对轮（包裹时也是回执续接，方式照样写结尾核对）
		return ContinuationRescueShape
	case next.switched:
		return ContinuationSimulatedAfterOfficial
	case next.wrap && next.kind == rescueWrapCheck:
		return ContinuationWrapCheck
	case next.wrap && next.kind != rescueThought:
		return ContinuationWrapContinue
	case next.kind == 0, next.degrade && next.kind == rescueWrapMore:
		// “发一段就停”的降级轮（docs/anti-truncation.md 3.6.8）已去掉 final 声明、是纯文本续写，记为模拟续写（接续方式补用户消息），不记包裹续写；
		// W8 第 2 次的降级轮按它的触发记为异常结束续写
		return plan.mode()
	}
	return next.kind.mode()
}

// prefill 返回下一轮写进日志的接续方式（标记核对轮、结尾核对轮与拦截救援阶梯第 2–4 级一律补用户消息）
func (next nextRound) prefill(plan *longOutputPlan) string {
	switch {
	case next.plain:
		return ContinuationPrefillPlain
	case next.wrap:
		return next.wrapPrefill
	case next.kind == rescueMarker, next.kind == rescueShape, next.degrade, next.rung >= 2:
		return ContinuationPrefillPrompt
	}
	return plan.prefillMode()
}

// native 判断下一轮原样以模型轮结尾（模拟续写、能原生预填充、带模型轮，不是标记核对轮、结尾核对轮与拦截救援阶梯第 2–4 级，也不是包裹的回执续接与
// 降级轮）：上游以 400 拒绝时在这一轮内改补用户消息重发
func (next nextRound) native(plan *longOutputPlan) bool {
	return !plan.official && plan.prefill && !next.plain && next.kind != rescueMarker && next.kind != rescueShape && !next.wrap && !next.degrade &&
		next.rung < 2
}

// roundRequest 返回下一轮的请求（parts 为之前各轮放行的片段）。官网续写的延长轮复制原请求（含第一轮的工具说明：同一次生成由上游接着写）；
// 模拟续写的各轮按这一轮的决定设置工具说明（救援轮按上一轮的迹象，延长轮不加），不沿用第一轮的。拦截救援阶梯第 2–4 级（docs/anti-truncation.md
// 3.14.6）只把最后一条用户轮换成那一级的写法要求（原生预填充名单内的模型也补），其余与原样续写逐字节相同
func (plan *longOutputPlan) roundRequest(request GenerateRequest, parts []Part, next nextRound) GenerateRequest {
	if plan.official && next.kind == 0 {
		return plan.officialRound(request, next.official, next.token)
	}
	if next.plain {
		parts = nil
	}
	var round GenerateRequest
	switch {
	case next.kind == rescueMarker:
		round = plan.roundWithPrompt(request, parts, next.limit, MarkerCheckPrompt)
	case next.kind == rescueShape:
		// 结尾核对轮（docs/anti-truncation.md 3.5.5、3.8.7）：一律补用户消息，点名没闭合的结构
		round = plan.roundWithPrompt(request, parts, next.limit, shapeCheckPrompt(request, *next.shape))
	case next.rung >= 2:
		round = plan.roundWithPrompt(request, parts, next.limit, blockedContinuationPrompt(request, next.rung))
	default:
		round = plan.simulatedRound(request, parts, next.limit)
	}
	round.toolHint = next.hint
	if next.keepThinking {
		// 断流类的不带模型轮重发：断流不是预算问题，按原思考配置（docs/anti-truncation.md 3.4 第 10 行）
		round.Config.ReasoningEffort, round.Config.ThinkingBudget = request.Config.ReasoningEffort, request.Config.ThinkingBudget
	}
	return round
}

// lowerContinuationThinking 把模拟续写后续轮次的思考强度降到最低，只降不升：客户端已经要求不思考或最低思考（思考强度 none、minimal，
// 或思考预算 0 到 128，即 minimal 换算的预算）时保留客户端的设置；否则按 minimal 发送（只支持预算的模型换算为 128，见 encodeGenerationConfig）。
// 原先一律改成 minimal，客户端关闭思考（预算 0）时只支持预算的模型反而从第二轮起按 128 思考
func lowerContinuationThinking(config GenerationConfig) GenerationConfig {
	switch normalizeReasoningEffort(config.ReasoningEffort) {
	case "none", "minimal":
		return config
	}
	if budget := config.ThinkingBudget; budget != nil && *budget >= 0 && *budget <= thinkingBudgetForLevel(4) {
		return config
	}
	config.ReasoningEffort = "minimal"
	config.ThinkingBudget = nil
	return config
}

// thinkingLowered 判断 lowerContinuationThinking 改变了思考设置（客户端本来就是最低或关闭思考时为假）
func thinkingLowered(before, after GenerationConfig) bool {
	if before.ReasoningEffort != after.ReasoningEffort {
		return true
	}
	switch {
	case before.ThinkingBudget == nil && after.ThinkingBudget == nil:
		return false
	case before.ThinkingBudget == nil || after.ThinkingBudget == nil:
		return true
	}
	return *before.ThinkingBudget != *after.ThinkingBudget
}

// completeOutputTokens 在上游没有给出正文 token 时按总量减去输入、工具与思考补上
func completeOutputTokens(usage Usage) Usage {
	if usage.OutputTokensMissing {
		usage.OutputTokens = max(0, usage.TotalTokens-usage.InputTokens-usage.ToolTokens-usage.ReasoningTokens)
		usage.OutputTokensMissing = false
	}
	return usage
}

// mergeContinuedUsage 合并续写前后两轮的用量：正文、思考与工具用量逐轮累加。官网续写以新一轮为基础（与上游一致：输入取新一轮，
// 总量为新一轮总量加之前各轮的这三项）；模拟续写以第一轮为基础：后续轮次的输入含已输出的正文（作为模型轮发回上游），
// 不是客户端的输入，输入取第一轮，总量为之前的总量加新一轮的这三项（各轮实际的输入写在请求日志的每轮进度里）。official 按新一轮的编码：
// 官网续写中途断开之后改用模拟续写的各轮按模拟方式，输入取之前（官网续写各轮合并后）的基准；官网续写编码而上游没有给出用量的一轮
// 同样按模拟方式（见 decodeRounds 与 decodeLegacyLongRounds 的 mergeRound）
func mergeContinuedUsage(previous Usage, next Usage, official bool) Usage {
	previous = completeOutputTokens(previous)
	next = completeOutputTokens(next)
	merged := Usage{
		OutputTokens:    previous.OutputTokens + next.OutputTokens,
		ReasoningTokens: previous.ReasoningTokens + next.ReasoningTokens,
		ToolTokens:      previous.ToolTokens + next.ToolTokens,
	}
	if official {
		merged.InputTokens = next.InputTokens
		merged.TotalTokens = next.TotalTokens + previous.OutputTokens + previous.ReasoningTokens + previous.ToolTokens
	} else {
		merged.InputTokens = previous.InputTokens
		merged.TotalTokens = previous.TotalTokens + next.OutputTokens + next.ReasoningTokens + next.ToolTokens
	}
	return merged
}

// longRound 为续写循环中一轮的观察结果
type longRound struct {
	usage  *Usage
	finish *Event
	parts  generatedOutputParts
	// textBytes 为这一轮放行的正文字节数，progress 为放行的正文去掉空白后不为空；tools 为有工具调用，media 为有媒体输出
	// （代码执行与搜索来源不再停止续写，不另记）；reasoning 为有思考（后续轮次在丢弃之前统计）
	textBytes              int
	progress, tools, media bool
	reasoning              bool
	// received 为这一轮收到过用量与结束之外的事件（流尾拒绝原生续写时据此判断这一轮还没有任何输出）
	received bool
}

// usageOrEstimate 返回这一轮的用量：上游没有给出时按本地估算（第一轮估算输入，之后各轮只估算输出）
func (round *longRound) usageOrEstimate(request GenerateRequest, first bool) Usage {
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

// countedOutput 返回这一轮计入输出总上限的 token（usage 为这一轮的用量，见 decodeRounds 的 spent）。rescued 为救援轮，plain 为它从头写（还没有正文），
// wrapped 为这一轮用了工具包裹：
//   - 思考：第一轮、官网续写各轮与延长轮照官网单次请求的算法计入；救援轮的不计（不交给客户端，单次请求也不会再想一遍），从头写的除外（就是这条
//     回复自己的思考）；
//   - 正文：救援轮与包裹轮什么都没交给客户端时不计。包裹轮里整段丢失的 final 调用、重发的段等客户端没有收到的部分达到 rescueMinBudget、且不低于这一轮
//     正文的八分之一时，按真正交出的部分（本地分词）计；更小的差别（分词差异、调用本身的几个 token）照上游的数目。不包裹的救援轮丢掉的正文（接缝的重叠、
//     退回的残句）每轮不超过 1KB，照上游的数目
//
// lost 为其中没有计入的正文（包裹的轮写到上限时另有合计的限度，见 wrapRun.waive）
func (round *longRound) countedOutput(usage Usage, rescued, plain, wrapped bool) (counted, lost int64) {
	counted = usage.OutputTokens
	switch {
	case (rescued || wrapped) && len(round.parts.visible) == 0:
		counted = 0
	case wrapped:
		delivered := localPartsTokens(round.parts.visible)
		if counted-delivered >= max(rescueMinBudget, counted/8) {
			counted = delivered
		}
	}
	lost = usage.OutputTokens - counted
	if !rescued || plain {
		counted += usage.ReasoningTokens
	}
	return counted, lost
}

// longOutputRounds 记录一次 Generate 里 long- 请求的续写是否已决定发第二轮：之后 Generate 不再重新生成（重新生成只在第一轮、
// 还没向下游交出任何事件时发生），也不再按原生续写被拒改回补用户消息（续写轮内自己处理，见 decodeRounds）。
// delivered 为 Generate 已经向下游交出过事件（与它判断能否重新生成的标记相同：隐藏的思考、停止序列暂存的正文不算）。
// 每次 Generate 一个，重新生成的各次发送共用。例外：按官网分段的请求（与抗截断关闭的 long- 的断流）续写几轮之后客户端仍没收到任何内容时清掉
// continued，Generate 照第一轮判断要不要重新生成（见 decodeLegacyLongRounds、legacyHandBackRound）
type longOutputRounds struct {
	continued atomic.Bool
	delivered atomic.Bool
	// holdsTools 为工具约束要求必须调用（Generate 扣住事件到第一个通过核对的调用，见 tool_guard.go）：还没调用就结束的第一轮
	// 是违约，可能被重新生成放弃
	holdsTools bool
	// antiTruncation 为这次 Generate 建出了续写计划（抗截断范围内，见 newContinuationPlan）：交出前另按空回复、只有思考重新生成
	antiTruncation bool
	// blockRegenerate 为交出前被上游内容拦截（拦截救援阶梯的 5 个原因，ladderReason）时降低思考重新生成（docs/anti-truncation.md 3.14.6 的第 0 轮）：
	// 抗截断范围内且 ANTI_TRUNCATION_BLOCK_RETRIES 不为 0（BlockLegacy 时为假，与之前逐字节相同）
	blockRegenerate bool
	// same 为请求的同因护栏状态（换号的各次尝试与改用其他模型共用，见 same_cause.go）：本请求交出前已因 MALFORMED_RESPONSE 重新生成过时，
	// 交出后再出现视为“再次出现”，不续写（判定表第 7a 行）
	same *SameCauseGuard
	// wrapLast 为用了工具包裹的这次发送最近一轮的摘要（幽灵调用、参数不符、结束说明里被调用的名字，见 wrap.go）：Generate 交出前重新生成时据此
	// 决定加不加包裹专用说明。只在解码 goroutine 里读写
	wrapLast wrapRoundInfo
	// auto 为这次 Generate 的自动打开内置工具观察器（见 auto_tools_watch.go，没有时为 nil）：Generate 在解码 goroutine 里挂上，只在那里读（续写循环在
	// 同一个 goroutine 里运行：第一轮的钩子 settleAuto、判定后核对与每轮末观测都经它）
	auto *autoToolWatch
	// unreadableTail 为普通请求（或抗截断关闭的 long-、不带前缀按官网分段的请求最近的一轮，见 legacy_long.go）这次发送的解码以错误结束、而之前
	// 只出现过读不出的结束原因（还没补成 unspecified，见 FrameDecoder.pendingFinish）：流尾报错时 DecodeGenerateStream 不放出待定的结束事件，
	// Generate 的 finish 为 nil，hintExcludedFinish 排除不掉，自动打开内置工具的 5.8 退路据此不走（docs/auto-tools.md 附录 A28：读不出的结束原因
	// 可能是没认出的拦截原因，之后的流尾错误不重来）。只在解码 goroutine 里读写，每次发送的解码（legacy 为每一轮的解码）结束时重写；off 时没有读者
	// （autoErrorFallback 只在这次发送带自动工具时动作）。legacy 遇 Google 工具只是不建模拟续写计划、走普通解码；能力码 91 的模型照样建官网续写
	// 计划，由 decodeLegacyLongRounds 记下。抗截断范围由续写循环按 outcome.unreadable 判定
	unreadableTail bool
	// finalSegment 为按官网分段的普通请求最近一次发送结束在最后一段（这一段的累计上限已是总上限，见 decodeLegacyLongRounds）：以 max_tokens 结束时就是
	// 写到了总上限。要求必须调用工具而没有调用时，Generate 据此判断是不是被客户端给出的最大输出截断的（clientLimitReached）。只在解码 goroutine 里写，
	// 每次发送开始解码时清掉
	finalSegment bool
	// stopSequences 为客户端请求带停止序列（Playground 的停止序列由 Generate 在本地匹配、不发往上游，续写循环拿到的请求里没有它）：尾部扣住不启用
	// （判定之后再放出时可能命中停止序列这条出口，见 tailHoldWanted）
	stopSequences bool
}

// noteUnreadableTail 在普通请求的解码、legacy 的每一轮结束时记下 unreadableTail（见该字段）。nil 安全
func (rounds *longOutputRounds) noteUnreadableTail(err error, decoder *FrameDecoder) {
	if rounds == nil {
		return
	}
	rounds.unreadableTail = err != nil && decoder != nil && decoder.pendingFinish && !decoder.finished
}

// unreadableTailSeen 判断这次发送只出现过读不出的结束原因、之后以错误结束（见 unreadableTail）。nil 安全
func (rounds *longOutputRounds) unreadableTailSeen() bool {
	return rounds != nil && rounds.unreadableTail
}

// autoVerdictHook 只在测试里赋值（默认 nil，生产路径只多一次判空）：续写循环判定之后以这一轮的轮次（从 0 计）与判定调用，返回值代替判定。测试借它让
// 第一轮的钩子保留了兜底信号、判定却不是“照上游结束”（按构造不会发生），核对判定后的放出（docs/auto-tools.md 5.5、10.F10）
var autoVerdictHook func(round int, verdict roundVerdict) roundVerdict

// settleAuto 为抗截断范围第一轮的钩子（docs/auto-tools.md 5.5）：在判定之前按这一轮的结束求自动打开内置工具的兜底信号（即观察器的 resolve；excluded 为
// 抗截断范围另有的三条排除条件）。保留信号时扣住的事件留在观察器里、delivered 仍为假，判定交回 Generate 打开工具重新生成；否则扣住的事件按到达顺序放出，
// 判定与 AUTO_BUILTIN_TOOLS=off 时相同。返回放出时的错误（客户端已断开）
func (rounds *longOutputRounds) settleAuto(finish *Event, parts *generatedOutputParts, wrapLast wrapRoundInfo, err error, excluded bool) error {
	if rounds == nil {
		return nil
	}
	return rounds.auto.resolve(finish, parts, wrapLast, err, excluded)
}

// autoPending 判断第一轮的钩子保留了已提交、还没消费的兜底信号
func (rounds *longOutputRounds) autoPending() bool {
	return rounds != nil && rounds.auto.pending()
}

// started 判断续写已决定发第二轮
func (rounds *longOutputRounds) started() bool {
	return rounds != nil && rounds.continued.Load()
}

// deliveredOrHeld 判断 Generate 已经向下游交出过事件，或自动打开内置工具的观察器还扣着事件（不兜底时随后原样放出，原来这时已经交出；兜底放弃这次时
// Generate 把中断记录的这一段改回未交出，见 generationTrail.undeliverPending）：这次生成结束时读“已交出”的几处（中断记录、legacy 的轮末报告、Build 的
// 流尾判断）按它判断，观察器不兜底时与原来相同。只在解码 goroutine 里调用
func (rounds *longOutputRounds) deliveredOrHeld() bool {
	return rounds != nil && (rounds.delivered.Load() || rounds.auto.holding())
}

// markDelivered 记下 Generate 已经向下游交出过事件
func (rounds *longOutputRounds) markDelivered() {
	if rounds != nil {
		rounds.delivered.Store(true)
	}
}

// undeliver 把“已交出”改回假：非流式请求交出前扣住的事件在这次发送以模型过载结束时整段丢弃（见 reply_hold.go），这次发送按还没交出处理。nil 安全
func (rounds *longOutputRounds) undeliver() {
	if rounds != nil {
		rounds.delivered.Store(false)
	}
}

// mayRegenerate 判断只有一轮就结束的第一轮可能被 Generate 重新生成放弃：还没向下游交出任何事件，结束原因又是 Generate 因之重新生成的
// （regenerableFinish：函数调用格式错误、意外的工具调用、响应格式异常；抗截断范围内另有空回复、只有思考与内容拦截，见 outputRegeneration），或工具约束要求必须调用
// （扣住事件时还没交出事件就是还没有调用），或第一轮的钩子保留了自动打开内置工具的兜底信号（Generate 一定打开工具重新生成，docs/auto-tools.md 5.5）
func (rounds *longOutputRounds) mayRegenerate(finish *Event, parts generatedOutputParts) bool {
	if rounds == nil || rounds.delivered.Load() {
		return false
	}
	if rounds.holdsTools || rounds.autoPending() {
		return true
	}
	if finish == nil {
		return false
	}
	return regenerableFinish(finish.FinishReason) || rounds.antiTruncation && outputRegeneration(finish, &parts, rounds.blockRegenerate) != regenerateNone
}

// roundWire 为续写循环各轮的编码、发送与解码方式：Playground 为 GenerateContent 帧（playgroundRoundWire），Build 为 Gemini API 经代理
// （buildRoundWire，见 build.go）。判定表、护栏、接缝、结束标记与工具说明都在续写循环里，两个通道共用
type roundWire interface {
	// channel 返回发送通道（原生预填充的拒绝记忆按“模型 + 通道”）
	channel() Channel
	// send 编码并发送续写的下一轮（同一租约）
	send(ctx context.Context, request GenerateRequest) (*RPCResponse, error)
	// newDecoder 返回一轮的解码器（各轮共用本请求的解码容错记录）
	newDecoder(ctx context.Context, setup roundSetup) roundDecoder
	// streamed 判断各轮的响应是否边生成边到达：Playground 与 Build 流式为真；Build 单次调用整段生成完才一次返回、生成期间没有任何上游字节，为假
	// （生成服务据此不按正文开始后上游静默判断，见 ContinuationProgress.Unary）
	streamed() bool
}

// roundSetup 为一轮解码的设置：official 为按官网续写编码（continueAtMaxTokens 为本轮的累计上限低于总上限），wrapCalls 为这一轮发出的请求用了
// 工具包裹（带 final 调用的帧也记形态）。Build 没有官网续写
type roundSetup struct {
	official, continueAtMaxTokens, wrapCalls bool
}

// roundFinishState 为一轮完成帧的结束状态
type roundFinishState struct {
	// code 为完成帧的结束原因编号（中断记录写编号，见 generationCause；没有编号时为 -1），padded 为由 flushPendingFinish 补出的 unspecified
	code   int64
	padded bool
	// continuationRequired 为官网续写要求下一轮（终止原因 22 或带续写 token 的 max_tokens），token 为下一轮的续写 token
	continuationRequired bool
	token                string
	// unreadable 为这一轮只出现过读不出的结束原因、因出错没有补成 unspecified（如实结束，与 FinishUnreadable 相同），unreadableMessage 为那一帧的结束说明
	unreadable        bool
	unreadableMessage string
	// official 为这一轮按官网续写编码解码（读续写 token）；midToken 为这一轮第一个带续写 token 的中间帧的序号（从 1 计，没有时为 0），只作观测
	// （官网续写中途断开时上游有没有在中间帧给过续写凭证，写进中断记录，见 interrupt_record.go）。Build 没有官网续写，恒为零值
	official bool
	midToken int
}

// roundDecoder 为续写循环里一轮的解码（Playground 为 FrameDecoder，Build 为 BuildStreamDecoder）：续写循环与中断记录只经它读这一轮的状态
type roundDecoder interface {
	// decodeRound 解码这一轮的响应（含流尾状态），事件依次交给 emit。回答已经完整之后的读流中断与完成帧 stop 之后的流尾错误记在解码器上
	// （pendingBreak、stopTrailer），返回 nil
	decodeRound(source io.Reader, emit func(Event) error) error
	// End 校验这一轮出现了完成帧
	End() error
	// stopCompleted 判断这一轮已经以 stop 完成、之后没有再交出内容
	stopCompleted() bool
	// noteCompletedBreak 记下完成帧 stop 之后读流出错（读到一半的值，不是上游的流尾状态）按正常完成
	noteCompletedBreak(err error)
	// pendingBreak 返回按正常完成处理的读流中断（没有时为 nil）；stopTrailer 返回完成帧 stop 之后的流尾错误（没有时为 nil）
	pendingBreak() *streamBreak
	stopTrailer() *CompletedTrailerError
	// shapes 返回这一轮带内容的帧的形态（判定表第 21 行，见 frame_shape.go）
	shapes() *frameShapeTracker
	// retainedUsage 返回解码器里留着的用量（官网续写转入下一轮的这一轮不发用量事件；断流的这一轮为最近一帧的用量）
	retainedUsage() *Usage
	// finishState 返回这一轮完成帧的结束状态
	finishState() roundFinishState
}

// playgroundRoundWire 为 Playground 通道续写各轮的编码、发送与解码（GenerateContent 帧）
type playgroundRoundWire struct {
	client   *Client
	defaults GenerationDefaults
	runtime  RequestContext
}

func (wire *playgroundRoundWire) channel() Channel {
	return ChannelPlayground
}

func (wire *playgroundRoundWire) streamed() bool {
	return true
}

func (wire *playgroundRoundWire) send(ctx context.Context, request GenerateRequest) (*RPCResponse, error) {
	return wire.client.sendLongRound(ctx, request, wire.defaults, wire.runtime)
}

func (wire *playgroundRoundWire) newDecoder(ctx context.Context, setup roundSetup) roundDecoder {
	decoder := NewFrameDecoder()
	// 各轮共用本请求的解码容错记录：同一种容错整个请求只写一行
	decoder.tolerance = decodeToleranceFrom(ctx)
	// 抗截断范围内：完成帧 stop 之后的流尾错误按回答已完整处理（判定表第 15 行，见 completed_trailer.go）
	decoder.acceptCompletedTrailer = true
	decoder.continuable, decoder.continueAtMaxTokens = setup.official, setup.official && setup.continueAtMaxTokens
	decoder.wrapCalls = setup.wrapCalls
	return decoder
}

func (d *FrameDecoder) decodeRound(source io.Reader, emit func(Event) error) error {
	return DecodeGenerateStream(source, d, emit)
}

func (d *FrameDecoder) noteCompletedBreak(err error) {
	d.streamBreak = newStreamBreak(gcMethod, "完成帧之后", err)
}

func (d *FrameDecoder) pendingBreak() *streamBreak { return d.streamBreak }

func (d *FrameDecoder) stopTrailer() *CompletedTrailerError { return d.trailerAfterStop }

func (d *FrameDecoder) shapes() *frameShapeTracker { return &d.shape }

func (d *FrameDecoder) retainedUsage() *Usage { return d.usage }

func (d *FrameDecoder) finishState() roundFinishState {
	return roundFinishState{
		code: d.finishCode, padded: d.finishPadded, continuationRequired: d.continuationRequired, token: d.continuation,
		unreadable: d.pendingFinish && !d.finished, unreadableMessage: d.pendingFinishMessage,
		official: d.continuable, midToken: d.midTokenFrame,
	}
}

// errSeamRewrite 为续写轮开头与本条回复的开头相同（从头重写，见 seam.go 的规则 4）：丢弃这一轮，停止续写
var errSeamRewrite = errors.New("续写轮从头重写")

// officialBreakAfterCallStop 为官网续写在之前的轮次已交出客户端函数调用或媒体输出之后中途断开、不改用模拟续写的原因（写进日志）
const officialBreakAfterCallStop = "官网续写中途断开，之前的轮次已交出函数调用或媒体输出，不改用模拟续写"

// decodeRounds 解码 long- 请求的第一轮并按计划续写与救援（见文件开头说明与 rescue.go），各轮输出依次交给 emit；用量与结束事件只在最后发出一次。
// ctx 为 Generate 的原始上下文（续写的后续轮次在它上面发送，不用重发的上下文，见文件开头说明），rounds 为本次 Generate 的续写记录；wire 为发送
// 通道的编码、发送与解码方式（Playground 或 Build，见 roundWire）；first 为第一轮的响应体（source 读的就是它，Generate 持有，可以为 nil；
// sendPlayground、sendBuild 已换成只关一次的包装，见 onceCloseBody）：发送第二轮之前先关闭它（见 closePrevious），第一轮被生成服务结束时也关闭它
func (c *Client) decodeRounds(
	ctx context.Context, plan *longOutputPlan, request GenerateRequest, wire roundWire,
	source io.Reader, first io.Closer, emit func(Event) error, rounds *longOutputRounds, firstSent time.Time,
) error {
	// resume 为救援换号交出的续写状态（第 7 步，见 resume.go）：这次 Generate 在新账号上接着写，第 0 轮直接发状态里的续写轮（first 为 nil，由下面的
	// sendRound 预占、等准入并发送），计数、用量与已写内容从状态接着算
	resume := request.Resume
	request.Resume = nil
	// trail 为本次 Generate 的中断记录登记（见 interrupt_record.go）：每一轮解码结束时记一段；roundSent 为当前这一轮的发送时刻
	trail := generationTrailFrom(ctx)
	roundSent := firstSent
	// attached 为第二轮起正在读的这一轮的响应体（关闭时一并注销取消时关闭的登记），请求结束时关闭
	var attached io.Closer
	defer func() {
		if attached != nil {
			_ = attached.Close()
		}
	}()
	// closePrevious 在发送下一轮（含模拟续写的预填充被拒、在同一轮内的重发）之前关闭上一轮已读完的响应体：第一轮为 Generate 持有的响应
	// （Generate 结束或取消时还会再关，包装保证底层只关一次），第二轮起为 attach 接上的那一轮。原先各轮的响应体都留到整个请求结束才关
	// （第二轮起要等下一轮的上下文取消后在另一个 goroutine 里关），N 轮续写在等号池准入、准备 WAA proof 与发送时一直挂着前面已读完的连接。
	// 每个响应体的底层只关一次：WAA_BACKEND=go 的 HTTP/2 响应体（fhttp transportResponseBody）的 Close 不能重复，第二次会对已结束的流
	// 再写一个 RST_STREAM(CANCEL)，浏览器不会这样发帧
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
	// text 为之前各轮放行的正文（合并后，接缝比对与搜索来源的位置换算用）；history 为之前各轮放行的片段（正文与代码执行，下一轮的
	// 模型轮按它构造）；visible 为各轮累计放行的正文字节数（判定表的 S）。官网续写的各轮同样累计：中途断开改用模拟续写时（afterOfficialBreak）
	// 已写的片段作为救援轮的模型轮发回，接缝按已写的正文比对（docs/anti-truncation.md 3.11.2）
	var text strings.Builder
	var history roundHistory
	visible := 0
	// called 为之前各轮交出过客户端函数调用或媒体输出（官网续写的延长轮在有函数调用的一轮之后照样接着写）：模拟续写的模型轮放不进函数调用，
	// 官网续写之后中途断开时不改用模拟续写（见 officialBreakAfterCallStop）
	called := false
	// replyStart 为第一轮之前本条回复已有的正文（客户端预填充或“继续”的那条模型消息）：结束标记过滤器据此与之前各轮放行的正文接上代码栅栏状态
	replyStart := prefillText(request.Contents)
	// output 为各轮累计的输出 token（正文与思考，写日志）；spent 为其中计入总上限的部分：白耗的输出不计入，不让前几轮白耗的输出把回复提前截断
	// （docs/anti-truncation.md 3.4“每个请求的总上限”）——救援轮的思考（不交给客户端）、没有交给客户端的正文（见 countedOutput）不计；还没有正文就
	// 从头重写时，之前各轮（只有思考，或整段丢失）全部作废。total 为本请求的输出总上限，全程不变
	var output, spent int64
	total := plan.total
	firstLimit := min(plan.roundLimit, plan.total)
	roundLimit := firstLimit
	run := newRescueRun(request, rounds)
	// wrap 为工具包裹的跨轮状态（第一轮发出的请求用了包裹时才有，见 wrap.go）：拆包、回执续接、拼接与去重、降级
	wrap := newWrapRun(ctx, request)
	// fullOnly 为只带 full- 的请求（不叠加 long-）：只在决定发下一轮或已经是第 2 轮起时报告“这一轮结束”
	fullOnly := plan.full && !request.LongOutput
	// next 为决定发的下一轮（第一轮为 nil）；startRound 为这次解码的第一轮的轮次（从 0 计；换号接着写时为状态里的续写轮）
	var next *nextRound
	startRound := 0
	if resume != nil {
		// 换号接着写（docs/anti-truncation.md 3.12.2 共同部分第 4 条）：计数、同因护栏、包裹状态、合并用量、已写内容与总上限从状态接着算；
		// 这次 Generate 的续写记录按内容已交出、续写已发过第二轮处理（不再交出前重新生成）。这个账号还没有任何上游输出（rescueRun.ownOutput）
		run = resume.run.clone()
		run.reported, run.ownOutput = false, false
		run.switchAllowed = resumeSwitchAllowed(request)
		if run.same == nil {
			run.same = rounds.same
		}
		wrap = resume.rebaseWrap(ctx, request)
		merged = resume.merged
		text.WriteString(resume.text)
		history = resume.history.clone()
		visible, called = resume.visible, resume.called
		output, spent, total, firstLimit = resume.output, resume.spent, resume.total, resume.firstLimit
		upcoming := resume.next
		if upcoming.rung >= 4 {
			// 拦截换号交出的第 4 级（略过这一段，3.14.6）在这个账号上才真正发出：block_skip 记在这里，换不成号时（GiveUp）recovery 不带它。
			// 第 4 级那一轮因 429/401 原样重发的，决定时已记过（标志去重）
			run.addFlag("block_skip")
		}
		if resume.plan.official {
			// 交出时还是官网续写（官网续写的延长轮在发送阶段就因账号失败结束）：换号后没有续写凭证，从这一轮起改用模拟续写（与官网续写中途断开
			// 同一条路径，3.11；计划已由 Generate 按 planFor 换成模拟续写）
			upcoming.official, upcoming.token, upcoming.switched = 0, "", true
			if visible == 0 {
				// 还没有正文：改用模拟续写之后从头写，之前各段的思考作废
				spent = 0
			}
			upcoming.limit = min(plan.roundLimit, max(total-spent, 0))
			run.addFlag("official_break")
			// 与这一轮输出中途断开时相同，写一行改用模拟续写的说明（docs/anti-truncation.md 3.17 第 17 条；已有输出之后换号的在交出前写过，交出时计划已改成
			// 模拟续写，不到这里）。写在真正接着写的这次：换不成号时不写
			written := int64(0)
			if merged != nil {
				written = merged.OutputTokens
			}
			ReportRequestNote(ctx, fmt.Sprintf("自动续写 | 官网续写第 %d 轮中途断开，之后改用模拟续写 | 已写=%d token", resume.round+1, written))
		}
		roundLimit = upcoming.limit
		next = &upcoming
		startRound = resume.round
		rounds.markDelivered()
		rounds.continued.Store(true)
	}
	// 每个出口都报告一次最终结果（没报告过时补报一个空结果，见 report）：交回错误、命中停止序列以外的 emit 失败、请求已结束等出口原先不报告，
	// 生成服务登记的第一轮结束函数不会清除，之后到期时仍调用这个已作废的函数（多给一段宽限、吞掉一次空闲到期）
	defer func() {
		if !run.reported {
			run.report(ctx, plan, "", 0, "", "", nil)
		}
	}()
	// roundCtx 为当前这一轮的上下文（第二轮起等号池准入、发送与关闭响应体都用它）：生成服务经 ContinuationProgress.Interrupt
	// 结束这一轮时取消它，按判定表处理；ctx 本身结束（客户端断开、取消）时随之结束。第一轮读的是 Generate 发出的响应，取消时关闭它
	roundCtx, cancelRound := context.WithCancelCause(ctx)
	defer func() { cancelRound(nil) }()
	if firstBody := first; firstBody != nil {
		stopFirst := context.AfterFunc(roundCtx, func() { _ = firstBody.Close() })
		defer stopFirst()
	}
	interruptFirst := cancelRound
	firstMode := plan.mode()
	if next != nil {
		firstMode = next.mode(plan)
	}
	reportContinuation(ctx, ContinuationProgress{
		Stage: ContinuationFirstRound, Mode: firstMode, Round: startRound + 1, Total: total, Unary: !wire.streamed(),
		Interrupt: func(cause error) { interruptFirst(&ContinuationInterruptedError{Cause: cause}) },
	})
	// roundError 在这一轮被生成服务结束时把错误换成结束的原因（*ContinuationInterruptedError），其他情形原样返回
	roundError := func(err error) error {
		var interrupted *ContinuationInterruptedError
		if err != nil && roundCtx.Err() != nil && errors.As(context.Cause(roundCtx), &interrupted) {
			return interrupted
		}
		return err
	}
	// mergeRound 把一轮的用量并入合并用量与累计输出，返回这一轮的用量。official 为这一轮按官网续写编码（roundOfficial）：官网续写中途断开之后
	// 改用模拟续写的各轮按模拟方式合并（输入取之前的基准，docs/anti-truncation.md 3.11.2）。官网续写编码的这一轮上游没有给出读得出的用量（中途
	// 出错，或正常写完却没带用量、用量解不出）时，本地估算只有输出、没有输入，同样按模拟方式并入，保留之前的输入与总量基准（不然合并后的输入变成
	// 0，切换后各轮又以它为基准，一路带到交给客户端与账本的用量里）；给出了用量的官网续写各轮照原来合并
	mergeRound := func(state *longRound, decoder roundDecoder, first, official bool) Usage {
		if retained := decoder.retainedUsage(); state.usage == nil && retained != nil {
			// 官网续写转入下一轮的这一轮不发用量事件，用量留在解码器里
			usage := *retained
			state.usage = &usage
		}
		estimated := state.usage == nil
		usage := state.usageOrEstimate(request, first)
		output += usage.OutputTokens + usage.ReasoningTokens
		switch {
		case merged != nil:
			value := mergeContinuedUsage(*merged, usage, official && !estimated)
			merged = &value
		case state.usage != nil:
			value := *state.usage
			merged = &value
		default:
			merged = &usage
		}
		return usage
	}
	// sendRound 发送续写的第 round 轮（从 1 计，至少第 2 轮）：先为租约预占、等号池准入，再发送。延长轮的预占标记租约服务 long- 请求，
	// 救援轮不标记（只有救援的请求排空超时不变）
	// sentRequest 为这一轮实际发出的请求（中断记录据此判断函数是否声明、是否加了工具说明）：第一轮为 Generate 发出的请求，之后为 sendRound
	// 构造的
	sentRequest := request
	sendRound := func(round int, next nextRound) (*RPCResponse, error) {
		closePrevious()
		if err := waitNextRound(roundCtx, plan, round, next.kind == 0 && request.LongOutput); err != nil {
			return nil, err
		}
		reportContinuation(ctx, ContinuationProgress{Stage: ContinuationSending, Mode: next.mode(plan), Round: round, Prefill: next.prefill(plan)})
		roundSent = time.Now()
		switch {
		case next.wrap:
			// 包裹的下一轮：回执续接（docs/anti-truncation.md 3.6.6）
			sentRequest = wrap.roundRequest(next)
		case next.degrade:
			// 包裹降级之后的第一轮：合并成纯文本模型轮、补用户消息（3.6.8）
			sentRequest = wrap.degradeRequest(plan, history.snapshot(), next)
		case wrap != nil && wrap.degraded:
			// 降级之后的各轮按去掉包裹、加了结束标记的请求续写
			sentRequest = plan.roundRequest(wrap.plain, history.snapshot(), next)
		default:
			sentRequest = plan.roundRequest(request, history.snapshot(), next)
		}
		return wire.send(roundCtx, sentRequest)
	}
	// prefillRejected 处理模拟续写的这一轮原样以模型轮结尾被上游拒绝（发送时的 HTTP 400 或流尾 400，判断与客户端预填充相同，见 prefill.go）：
	// 记住这个模型与通道，之后各轮与之后的请求直接补用户消息；在这一轮内改为补用户消息重发（不换号，重发前照样重新预占、等号池准入，
	// 被拒的那次已经计入账号每分钟窗口）。返回重发的响应
	prefillRejected := func(round int, cause error, next nextRound) (*RPCResponse, error) {
		plan.prefill = false
		rememberPrefillRejected(wire.channel(), plan.model, time.Now())
		ReportRequestNote(ctx, fmt.Sprintf("自动续写第 %d 轮：", round)+prefillFallbackNote(plan.model, wire.channel(), cause))
		return sendRound(round, next)
	}
	// attach 把续写一轮的响应接上（上一轮的响应体已在发送这一轮之前关闭，见 closePrevious）：取消这一轮时关闭它的响应体，
	// 发送下一轮之前或整个请求结束时关闭。两处关的是同一个只关一次的包装：转入下一轮时先取消这一轮的上下文（回调在另一个 goroutine 里关），
	// 紧接着 closePrevious 又关，原先两次关闭几乎同时、底层并发 Close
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
		source = streamSource(roundCtx, body)
	}
	// handoff 交出续写状态、请生成服务换号接着写（第 7 步，docs/anti-truncation.md 3.12.2 共同部分第 2 条，见 resume.go）：先报告一次“准备换号”的进度
	// （只写日志、不处理账号状态：由接手的一方处理一次），关闭这一轮的响应体，交出 *ResumableError；这一轮及以前的用量、结束事件都不发出，留在状态里。
	// upcoming 为换号后的第 0 轮、nextIndex 为它的轮次（从 0 计）；failed 为出错的这一轮（从 0 计），progress 为它的轮末进度（方式、结束原因与输出）
	// failedCheck、checkHolds 为出错的这一轮是有官网续写能力的模型的核对轮、核对前的 stop 仍然成立（换不成号时怎样结束，见 ResumeState.GiveUp）
	failedCheck, checkHolds := false, false
	handoff := func(upcoming nextRound, nextIndex int, failed int, err error, cause string, progress ContinuationProgress) error {
		reportContinuation(ctx, ContinuationProgress{
			Stage: ContinuationSwitching, Mode: progress.Mode, Round: failed + 1, RoundFinish: progress.RoundFinish,
			RoundInput: progress.RoundInput, RoundOutput: progress.RoundOutput, Output: output, Total: total, Uncounted: output - spent,
			Stop: cause, Err: err, VisibleBytes: visible, Unary: progress.Unary,
		})
		trail.settle(ctx, "换号接着写（"+cause+"）")
		closePrevious()
		if run.countsSwitch() {
			// 这个账号出过字之后的账号失败占换号次数；换号后第 0 轮一个字都没有就又失败时 full- 由换号循环按自己的规则再换（不占这 2 次），long- 的
			// 续写运行只试一个新账号、照样计一次（见 countsSwitch）
			run.switches++
		}
		snapshot := *plan
		state := &ResumeState{
			plan: &snapshot, run: run, wrap: wrap, merged: merged, text: text.String(), history: history, visible: visible, called: called,
			output: output, spent: spent, total: total, firstLimit: firstLimit, next: upcoming, round: nextIndex, endMarker: request.endMarker,
			checkRound: failedCheck, checkStands: checkHolds,
			autoTools: slices.Clone(request.autoTools), autoSearchHandled: request.autoSearchHandled,
		}
		return &ResumableError{State: state, Cause: err, Reason: cause, Round: failed + 1, Bytes: visible, Output: run.ownOutput}
	}
	// resent 为这一轮已在流尾被拒后补用户消息重发过（响应已接上，不再发送）
	resent := false
	for round := startRound; ; round++ {
		var sendErr error
		if next != nil && !resent {
			response, err := sendRound(round+1, *next)
			if err != nil && next.native(plan) && roundCtx.Err() == nil && prefillRejectedError(err) {
				// 发送时上游不接受以模型轮结尾的请求：在这一轮内改为补用户消息重发
				response, err = prefillRejected(round+1, err, *next)
			}
			if err != nil {
				sendErr = err
			} else {
				attach(response)
			}
		}
		resent = false
		// 解码器各轮共用本请求的解码容错记录（同一种容错整个请求只写一行）；Playground 的完成帧 stop 之后的流尾错误按回答已完整处理（判定表
		// 第 15 行，见 completed_trailer.go），Build 的解码器一律记下。这一轮按官网续写编码（roundOfficial：官网续写计划、还没有中途断开改用
		// 模拟续写）时才读续写 token、按 22 与带 token 的 max_tokens 转入下一轮
		roundOfficial := plan.official
		setup := roundSetup{
			official: roundOfficial, continueAtMaxTokens: roundOfficial && int64(round+1)*continuationRoundTokens < plan.total,
			wrapCalls: sentRequest.wrap != nil,
		}
		decoder := wire.newDecoder(ctx, setup)
		followUp := !roundOfficial && round > 0
		// wrapRound 为这一轮的包裹状态（这一轮发出的请求用了包裹时拆包；降级之后的各轮只把函数调用按幽灵调用拦下，见 wrap.go），没有包裹时为 nil
		wrapRound := wrap.begin(round, sentRequest.wrap != nil)
		var seam *seamGuard
		// roundBase 为之前各轮放行的正文字节数（模拟续写的后续轮次据此换算搜索来源里正文片段的位置）
		roundBase := text.Len()
		// roundEntries 为这一轮开始时下一轮的请求要带的已写内容的项数（模型轮的片段与包裹的批次）
		roundEntries := len(history.parts) + wrap.batches()
		// roundFence 为这一轮开始时本条回复已有正文（客户端预填充与之前各轮放行的正文）结束时仍打开的代码栅栏：接缝、结束标记过滤器与尾部扣住共用
		roundFence := openFence(replyStart + text.String())
		if followUp {
			// 补用户消息方式（规则 3、5 只在这种方式下）：不能原生预填充，或这一轮是标记核对轮、拦截救援阶梯第 2–4 级（一律补用户消息）；这一轮加了
			// 结束标记时比对不看结尾的标记
			// 包裹的回执续接轮按原生续写处理（段间另有分隔，规则 3、5 不适用），降级之后的第一轮补用户消息。栅栏状态接上客户端预填充（规则 5 在预填充
			// 打开的代码块里同样不补空格，规则 6 在它里面同样补换行）
			prompt := !plan.prefill || next.kind == rescueMarker || next.kind == rescueShape || next.rung >= 2
			switch {
			case next.wrap:
				prompt = false
			case next.degrade:
				prompt = true
			}
			seam = newSeamGuard(text.String(), roundFence, prompt, sentRequest.endMarker)
			if next.kind == rescueShape {
				// 结尾核对轮（P1、P2，docs/anti-truncation.md 3.5.5）：代码块按发出时的新口径（run.shapeBefore，replytail）判断：列表里、引用里与缩进 4 格以上
				// 的栅栏 openFence 认不出，点名的闭合栅栏不能粘在上一行末尾（规则 6），也不在里面补空格（规则 5）；停在写到一半的标签头里时规则 5 不补空格
				if run.shapeBefore.Kind == "fence" {
					seam.useShapeFence(run.shapeBefore.Fence)
				}
				seam.tagHead = next.shape.head
			}
			if next.degrade && next.kind == rescueWrapMore {
				// “发一段就停”的降级轮（docs/anti-truncation.md 3.6.7、3.6.8）：之前各轮的正文都是包裹交出的整段（有效 final 或绕过的正文），结尾正是
				// 段的边界；接缝规则 1–4、6 都没命中、开头没有空白时照包裹的段间分隔另起一段（栅栏外 \n\n、栅栏内 \n），与回执续接时相同。W8 第 2 次的
				// 降级轮照接缝规则 1–6
				seam.separator = wrap.separator("")
			}
		}
		// gate 为结尾核对轮（P2，不是与标记核对或包裹 W7 合并的那种）的收口检查（docs/anti-truncation.md 3.5.5，见 tail_check.go 的 shapeGate）：这一轮
		// 整轮落在接缝窗口里时，没有收住任何核对前没闭合的结构的回复丢掉。base 为核对前已写的正文（判定时的结尾形态就按它算），before 为那时的结尾形态
		var gate *shapeGate
		if seam != nil && next.kind == rescueShape && !next.shape.merged {
			gate = &shapeGate{prefill: replyStart, base: text.String(), before: run.shapeBefore, marker: sentRequest.endMarker}
			seam.gated = true
		}
		if wrapRound != nil && next != nil && next.wrap && next.kind == rescueShape {
			switch {
			case next.shape.head:
				// 结尾核对轮、上一段停在写到一半的标签头里：这一轮第一段直接接上，不补段间分隔（补 "\n\n" 会把标签头拆开）
				wrapRound.glue = true
			case run.shapeBefore.Kind == "fence":
				// 结尾核对轮、上一段停在没闭合的代码块里（新口径）：第一段前面只补一个换行（"\n\n" 会结束引用块，引用里的闭合栅栏随之另开一个代码块；
				// 在列表里、缩进 4 格以上的代码块里会多出一个空行）
				wrapRound.lineBreak = true
			}
		}
		// marker 为这一轮的结束标记处理（这一轮实际发出的请求加了标记时才有，见 end_marker.go）：在丢掉后续轮次的思考与接缝处理之后、放行之前，
		// 看到的正是客户端收到的正文（接缝去掉的重写部分不再经过它，里面的代码栅栏不会被重复计入）。代码栅栏状态接上客户端预填充与之前各轮放行的
		// 正文（上一段停在没闭合的代码块里时，这一轮的闭合栅栏不会被当成打开）
		var marker *roundMarker
		if sentRequest.endMarker {
			marker = newRoundMarker(roundFence)
		}
		// tail 为这一轮的尾部扣住（拦截救援阶梯期间的回退，docs/anti-truncation.md 3.9.1，见 rollback.go）：在结束标记过滤器之后、pass 之前扣住最后
		// 一个句子边界之后的残句，这一轮被内容拦截、判定按阶梯续写时丢掉。启用条件见 tailHoldWanted
		tailOn := tailHoldWanted(run, plan, request, rounds, round, startRound, roundOfficial, wrapRound != nil && wrapRound.active)
		// checkRound 为这一轮是核对轮（标记核对、包裹核对、结尾核对）
		checkRound := next != nil && (next.kind == rescueMarker || next.kind == rescueWrapCheck || next.kind == rescueShape)
		if plan.continued && checkRound {
			// 有官网续写能力的模型：核对轮被拦截时不进阶梯（见 guard），没有要丢掉的残句；怎样结束要看它写出的全部正文（见 checkEnding）
			tailOn = false
		}
		tail := newTailHold(tailOn, roundFence, text.String())
		state := &longRound{}
		var tap *generationTap
		// emitFailed 为 emit 本身返回了错误（客户端已断开、命中停止序列）：这时原样返回，不按续写失败处理
		emitFailed := false
		// rewriteCause 为这一轮在接缝扣住窗口内被判为从头重写（接缝规则 4）时、这一轮原有的错误（流尾 429、401、5xx，完成帧 stop 之后的
		// 流尾错误等）：重写丢弃这一轮，错误仍随体面结束交给生成服务处理账号状态（冷却、登录复核与 4xx 证据）
		var rewriteCause error
		var decodeErr error
		// ungated 为结尾核对轮（P2）有正文没经收口检查就放行了（接缝窗口凑满：去掉重叠之后仍有 1KB 以上，按真续写放行）：失败退回据此不按核对前的
		// stop 结束，照判定表处理（已经交出的不只是闭合写法）
		ungated := false
		// pass 为这一轮放行一个事件（计入正文、模型历史与可见字节数，交给 emit）；尾部扣住的残句在判定之后经它放出（发送失败的这一轮没有事件，为 nil）
		var pass func(Event) error
		if sendErr == nil {
			// tap 统计这一轮解码出的事件（中断记录，第二轮起的思考在丢弃之前统计）：延长轮记 e、救援轮记 r
			stage := byte(0)
			if next != nil {
				stage = 'e'
				if next.kind != 0 {
					stage = 'r'
				}
			}
			tap = trail.begin(sentRequest, roundSent, stage)
			if next != nil && next.rung >= 2 {
				// 中断记录：这一段按拦截救援阶梯第几级发出（bp<k>）
				tap.noteRung(next.rung)
			}
			pass = func(event Event) error {
				state.parts.observe(event)
				switch event.Kind {
				case EventText:
					state.textBytes += len(event.Text)
					visible += len(event.Text)
					state.progress = state.progress || visibleProgress(event.Text)
					text.WriteString(event.Text)
					history.addText(event.Text)
				case EventToolCall:
					state.tools = true
				case EventMedia:
					state.media = true
				case EventExecutableCode:
					if event.ExecutableCode != nil {
						code := *event.ExecutableCode
						history.addPart(Part{ExecutableCode: &code})
					}
				case EventCodeExecutionResult:
					if event.CodeExecutionResult != nil {
						result := *event.CodeExecutionResult
						history.addPart(Part{CodeExecutionResult: &result})
					}
				}
				if err := emit(event); err != nil {
					emitFailed = true
					return err
				}
				return nil
			}
			// hpass 为放行之前的尾部扣住（不扣的轮直通 pass）
			hpass := func(event Event) error { return tail.forward(event, pass) }
			// filtered 为接缝处理之后的一步：过滤结束标记（正文扣住结尾可能是标记的几个字节，思考只删字面量，见 end_marker.go），再经尾部扣住放行
			filtered := func(event Event) error {
				if marker != nil {
					return marker.forward(event, hpass)
				}
				return hpass(event)
			}
			// roundComplete 为这一轮以完成帧 stop 结束（finishRound 在轮末设置）：结尾核对轮的收口检查据此决定放行的口径
			roundComplete := false
			// nonText 放行接缝之后的一个非正文事件：来源里正文片段的位置按本轮正文给出，换算到合并后的正文（接缝去掉或补上的部分、收口检查去掉的前言
			// 在比对放行后才知道，非正文事件之前已经放行）。来源的下标（ChunkIndices）不偏移，指向这个事件自己的 Chunks
			nonText := func(event Event) error {
				if event.Kind == EventGrounding && event.Grounding != nil && seam != nil {
					shift := roundBase - seam.trimmed + seam.added
					if gate != nil {
						shift -= gate.trimmed
					}
					event.Grounding = shiftGrounding(*event.Grounding, shift)
				}
				return filtered(event)
			}
			// deferred 为结尾核对轮（P2）接缝还扣着开头时到达的非正文事件（来源、引用、代码执行、函数调用、媒体）与它到达时接缝已扣住的正文字节数（at）：
			// 不提前放行接缝（那样扣住的正文会绕过收口检查），等接缝放行时按到达顺序插回放行的正文中间（位置算上接缝与收口检查对开头的增删），结束标记
			// 过滤器看到的先后与上游相同（代码执行、函数调用会让过滤器把之前扣着的结尾当成正文中间）。窗口凑满按真续写放行时照样交出；本轮结束时的那一次
			// 只在收口检查真放行了回复（shapeGate.passed：收住了核对前没闭合的结构，或包裹 more=true 交给 W5）、并且这一轮以完成帧 stop 结束时交出，
			// 否则一起丢掉：只有函数调用、只有来源或空白加函数调用的回复不能给已经写完的回复添上闭合以外的东西
			type deferredEvent struct {
				event Event
				at    int
			}
			var deferred []deferredEvent
			// releaseSeam 放行接缝扣住的开头；final 为这一轮结束时（finishRound）的那一次：结尾核对轮在这里做收口检查（窗口凑满时不做：按 gatedFull 的
			// 口径已写出 1KB 以上的新正文，按真续写放行）
			releaseSeam := func(final bool) error {
				if seam == nil {
					return nil
				}
				wasActive := seam.active
				event, ok := seam.release()
				switch {
				case ok && final && gate != nil:
					event.Text = gate.apply(event.Text, roundComplete, wrapRound.judgement().more == wrapMoreTrue)
					ok = event.Text != ""
					if gate.changed() {
						// 收口检查去掉了前言或丢掉了回复：接缝的前言观测不再成立，不记“疑似前言（未删除）”
						seam.preamble = false
					}
				case ok && gate != nil:
					ungated = true
				}
				if wasActive {
					noteSeam(ctx, run, round+1, seam)
					gate.note(ctx, round+1)
				}
				held := deferred
				deferred = nil
				if gate != nil && final && (!gate.passed || !roundComplete) {
					held = nil
				}
				if seam.rewrite {
					return errSeamRewrite
				}
				// 扣着的非正文事件按到达顺序插回放行的正文中间：到达时扣住的字节数换算到放行的正文（接缝只改开头，收口检查只去掉开头的前言）
				done := 0
				piece := func(end int) error {
					if !ok || end <= done {
						return nil
					}
					part := event
					part.Text = event.Text[done:end]
					done = end
					return filtered(part)
				}
				for _, item := range held {
					at := seam.offset(item.at)
					if gate != nil {
						at -= gate.trimmed
					}
					if err := piece(min(max(at, 0), len(event.Text))); err != nil {
						return err
					}
					if err := nonText(item.event); err != nil {
						return err
					}
				}
				return piece(len(event.Text))
			}
			// deliver 为拆包之后的一步（包裹时交给它的是还原后的事件，见 wrap.go）：后续轮次丢掉思考与独立签名、正文去签名，接缝处理与来源位置换算，
			// 再过滤结束标记、放行
			var deliver func(Event) error
			forward := func(event Event) error {
				if event.Kind == EventFinish && wrapRound != nil {
					// 包裹轮：含函数调用的结束说明在结束事件到达 Generate 之前改写，只留函数名与长度（docs/anti-truncation.md 3.6.4），被调用的
					// 名字与原说明的字数交给中断记录
					event = wrapRound.rewriteFinish(event)
					tap.noteWrapCall(wrapRound.call, wrapRound.callLength)
				}
				tap.observe(event)
				if event.Kind == EventGrounding || event.Kind == EventCitation {
					// 来源与引用带轮次：下标只指向这个事件自己的 Chunks，协议层的非流式累积按轮次合并（docs/anti-truncation.md 3.10.3）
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
				case EventReasoning:
					state.reasoning = true
				}
				state.received = true
				if wrapRound != nil {
					// 工具包裹的拆包（位置是硬要求：在 pass 设置 state.tools 之前，final 绝不以函数调用事件到达 Generate，见 wrap.go）
					fromCall := event.Kind == EventToolCall
					return wrapRound.unpack(event, func(restored Event) error {
						if fromCall {
							tap.addRestoredText(len(restored.Text))
						}
						return deliver(restored)
					})
				}
				return deliver(event)
			}
			deliver = func(event Event) error {
				// 各轮上游报告的累计正文数（UpstreamOutputTokens）原样交给降级判定：判定窗口在第一轮内就结束，上游结束时的复核取合并后的用量
				if followUp {
					switch event.Kind {
					case EventReasoning, EventThoughtSignature:
						// 后续轮次的思考与独立签名不输出：思考只保留在第一轮
						return nil
					case EventToolCall:
						// 工具调用的签名保留（下一轮对话发回上游时需要）
					default:
						event.ThoughtSignature = ""
					}
					// 接缝处理与来源位置换算，之后过滤结束标记、放行
					if event.Kind == EventText && seam.active {
						if seam.hold(event) {
							return releaseSeam(false)
						}
						return nil
					}
					if gate != nil && seam.active {
						// 结尾核对轮（P2）：接缝还扣着开头时非正文事件先扣着（见 deferred），之后的正文照样进接缝，等到窗口凑满或本轮结束
						deferred = append(deferred, deferredEvent{event: event, at: seam.pending.Len()})
						return nil
					}
					if err := releaseSeam(false); err != nil {
						return err
					}
					return nonText(event)
				}
				return filtered(event)
			}
			// 流尾 google.rpc 状态在这一轮的帧之后、续写判断之前（DecodeGenerateStream、DecodeBuildStream 内）处理
			decodeErr = decoder.decodeRound(source, forward)
			var rpcErr *RPCError
			if decodeErr != nil && !emitFailed && !errors.Is(decodeErr, errSeamRewrite) && !errors.As(decodeErr, &rpcErr) &&
				decoder.stopCompleted() && state.finish != nil {
				// 完成帧 stop 已经收到、之后没有再输出，之后读流出错落在一个值的中间（流尾读到一半等，不是上游的流尾状态）：回答已经完整，
				// 与两个值之间读流中断一样按这一轮正常结束（见 stream_break.go，下面经 settleStreamBreak 写 WARN），不当成断流续写
				decoder.noteCompletedBreak(decodeErr)
				decodeErr = nil
			}
			// finishRound 在这一轮结束时先处理接缝扣住的开头（短的一轮到这里才比对），再放行结束标记扣住的正文与思考（结尾的标记删掉，
			// 见 end_marker.go）。这一轮不是以完成帧 stop 结束（断流、出错、写到单轮上限等）时，结尾写到一半的标记丢掉，不交出也不写进
			// 下一轮的模型轮。最后处理尾部扣住：这一轮以阶梯资格原因被拦截、已交出内容、没有调用与媒体时，句末之后的残句留着等判定之后决定去留
			// （不计入 visible、roundText 与进展），其余全部放出（与不扣时字节相同）
			// complete 为这一轮以完成帧 stop 结束（成功路径；输出中途失败时为假）
			finishRound := func(complete bool) error {
				roundComplete = complete
				if gate != nil {
					gate.keep = plan.continued && run.blockedBefore()
				}
				// 包裹轮的普通正文缓冲：策略提示帧嫌疑那一帧的正文不算正文，其余有有效 final 就丢掉，没有就是本轮输出（绕过），见 wrap.go
				if err := wrapRound.end(decoder.shapes().anomalousPlainBytes(), deliver); err != nil {
					return err
				}
				if err := releaseSeam(true); err != nil {
					return err
				}
				if marker != nil {
					if decoder.finishState().token != "" {
						// 官网续写带着续写凭证结束的一段（凭证只在上游要求下一轮时才有）：下一段接着同一次生成写，扣住的不是结尾
						if err := marker.endSegment(hpass); err != nil {
							return err
						}
					} else if err := marker.finish(hpass, state.finish == nil || state.finish.FinishReason != "stop"); err != nil {
						return err
					}
				}
				keep := state.finish != nil && !state.finish.FinishUnreadable && ladderReason(recordName(state.finish.FinishReason)) &&
					rounds != nil && rounds.delivered.Load() && !state.tools && !state.media
				return tail.end(pass, keep)
			}
			if decodeErr == nil {
				decodeErr = finishRound(state.finish != nil && state.finish.FinishReason == "stop")
				if trailer := decoder.stopTrailer(); errors.Is(decodeErr, errSeamRewrite) && trailer != nil {
					rewriteCause = trailer.Err
				}
			} else if !emitFailed && !errors.Is(decodeErr, errSeamRewrite) {
				// 输出中途失败：先交出扣住待比对接缝的正文（属于已写内容，体面结束或断点续写都接在它后面）
				releaseErr := finishRound(false)
				if releaseErr != nil {
					if errors.Is(releaseErr, errSeamRewrite) {
						rewriteCause = decodeErr
					}
					decodeErr = releaseErr
				}
			}
			if decodeErr == nil {
				decodeErr = decoder.End()
			}
			if decodeErr == nil {
				// 这一轮的回答已经完整之后才读流中断（见 stream_break.go）：与普通请求一样按这一轮正常结束，写一行 WARN。按请求本身的上下文
				// 判断：只有请求已结束（客户端断开、取消）时交回原错误；这一轮被生成服务按期限结束（读出的多半就是关闭响应体的错误）而完成帧
				// 早已收到时，照完成帧走判定表（stop 照上游结束、max_tokens 照常判断延长），不当成断流续写，也不把完整的回答标成没写完
				decodeErr = settleStreamBreak(ctx, decoder.pendingBreak(), round+1)
			}
			if trailer := decoder.stopTrailer(); decodeErr == nil && trailer != nil && state.finish != nil {
				// 自动打开内置工具的观察器还扣着的事件（不兜底时随后原样放出）按已交出算，与 off 时相同；钩子把挂着流尾错误的结束当作以错误结束，不兜底
				if (rounds.deliveredOrHeld() || round > 0) && (visible > 0 || state.tools || state.media) {
					// 完成帧 stop 之后流尾报错：按正常完成，流尾错误挂在结束事件上（判定表第 15 行）
					state.finish.CompletedTrailer = trailer
				} else {
					// 空回复、只有思考（还没有可见正文、工具调用与媒体），或第一轮还没向下游交出内容：回答谈不上完整，流尾错误照原来的错误
					// 处理（交出前原样交回，由 Generate 与 app 层换号、写冷却；已交出思考时按判定表），不在同一账号上按空回复重新生成或重发
					decodeErr = trailer.Err
				}
			}
			if wrapRound != nil && wrapRound.active {
				// 每轮一行包裹日志（段数、各段字数、段间最长间隔、绕过与通道冲突的字节数、幽灵调用名，不含正文）
				ReportRequestInfo(ctx, wrapRound.logLine())
			}
			if rounds != nil {
				rounds.wrapLast = wrapRound.info()
			}
		}
		if decodeErr != nil && next != nil && next.native(plan) && !state.received && !emitFailed &&
			roundCtx.Err() == nil && ctx.Err() == nil && prefillRejectedError(decodeErr) {
			// 流尾 400：上游不接受以模型轮结尾的请求（这一轮还没有任何输出），与发送时被拒一样在这一轮内改补用户消息重发
			trail.end(roundCtx, tap, decoder, decodeErr, "")
			trail.settle(ctx, "改回补用户消息重发")
			response, err := prefillRejected(round+1, decodeErr, *next)
			if err == nil {
				attach(response)
				resent = true
				round--
				continue
			}
			// 重发失败：按这一轮发送失败处理
			sendErr, decodeErr, tap = err, nil, nil
			decoder, state = wire.newDecoder(ctx, setup), &longRound{}
		}
		err := roundError(sendErr)
		if sendErr == nil {
			err = roundError(decodeErr)
		}
		run.ownOutput = run.ownOutput || state.received
		if err != nil && (emitFailed || ctx.Err() != nil) {
			// 客户端断开、命中停止序列或请求已结束：原样返回
			trail.end(roundCtx, tap, decoder, err, "")
			if emitFailed && errors.Is(decodeErr, errStopSequenceMatched) {
				// 命中停止序列（判定表第 19 行）是正常完成：报告最终结果（发过救援轮为已救回、只有延长轮为 extended），合并进回复的轮数含这一轮
				result := ""
				switch {
				case run.rescues > 0:
					result = "recovered"
				case run.extensions > 0:
					result = "extended"
				}
				run.report(ctx, plan, result, round+1, "stop_sequence", "", nil)
			}
			return err
		}
		// 第一轮的用量估算输入，之后各轮只估算输出；发送阶段就失败的这一轮没有输出
		var usage Usage
		if sendErr == nil {
			usage = mergeRound(state, decoder, round == 0, roundOfficial)
		}
		roundOutput := usage.OutputTokens + usage.ReasoningTokens
		// counted 为这一轮计入总上限的部分，wasted 为这一轮白耗的部分（见 countedOutput）
		counted, lost := state.countedOutput(
			usage, next != nil && next.kind != 0, next != nil && next.plain, wrapRound != nil && wrapRound.active,
		)
		if wrapRound != nil && wrapRound.active && state.finish != nil && state.finish.FinishReason == "max_tokens" {
			// 包裹轮写到上限丢掉的部分合计最多一个总上限不计入，之后照计：延长轮不占救援轮数，模型每轮只写完一小段、接着写一个装不下的调用时，全都不计入
			// 的话会一轮接一轮地延长到最多轮数
			counted += wrap.waive(lost, total)
		}
		spent += counted
		wasted := roundOutput - counted
		// exhausted 为总上限已经写满：剩余额度不足 rescueMinBudget 就算，与救援轮、结尾核对的护栏相同。上游报告的用量可能比发送的上限少几个 token，为这几个
		// token 再发一轮只会白付一次请求，它失败时写满的回复还会被标成没写完；官网续写的最后一段（累计上限就是总上限）以 22 加续写 token 结束时同样不再发
		exhausted := total-spent < rescueMinBudget
		// wrapLost 为包裹轮写到单轮上限、被切断的那段调用整段丢失（有正文 token 却没有还原出正文，docs/anti-truncation.md 3.6.5 的 W3）：照常延长，
		// 但只放行连续 1 次——上一次还原出正文以来已经整段丢失过一次时不再延长，按 3.16 体面结束（wrapLostAgainStop）。延长轮不受“无进展”护栏约束、
		// 不占救援轮数，不然模型每轮都写一个超过单轮上限的调用时会一轮接一轮地延长到输出总上限，最后按 length 交出空回复
		wrapLost := wrapRound != nil && wrapRound.active && state.textBytes == 0 && usage.OutputTokens > 0 &&
			state.finish != nil && state.finish.FinishReason == "max_tokens"
		// extendStop 为写到单轮上限（max_tokens，官网续写为 22）时不发延长轮的原因：模拟续写要有新的正文、总上限还没到（本轮有函数调用或
		// 媒体输出时判定表第 18 行先不续写；代码执行与搜索来源不再停止续写，方案 3.10.3）；官网续写要有续写 token（没有时看 tokenLost）、总上限还没写满
		// （上游在累计输出已达总上限时仍可能给出 22 与续写 token）；都不超过最多轮数。空为可以延长
		finished := decoder.finishState()
		// fullRound 为这一轮按单轮上限发送（写到上限就是写满了这一轮、不是写满了总上限）：流尾 504 之后减半了上限等上限另外减小的一轮（shrunk）同样算，
		// 写到减小了的上限而总上限还没到时照样延长（只救援、不延长的计划也是）；这一轮有白耗的输出时，写到按剩余额度发送的上限也不等于写满总上限
		// （LONG_OUTPUT_MAX_TOKENS=0 不延长时除外）。各处都另看总上限写满没有（exhausted）。
		// stepped 为有官网续写能力的模型按普通编码发的一轮至少写到了 32768 附近（官网每段的长度，差不到 rescueMinBudget 就算；官网分段的一轮上限就是它，算不到
		// 这里），离这一轮发送的上限却还差 rescueMinBudget 以上：这样的一轮以 max_tokens 结束，说明目录写的单轮上限比实际给的高，写满的只是这一轮，照样延长。
		// 只看上游报告的用量，估算的不准；只能官网分段的请求（见 officialSegmentsOnly）中途断开之后仍照原来的规则
		shrunk := next != nil && next.shrunk
		stepped := plan.continued && !officialSegmentsOnly(request) && state.usage != nil &&
			roundOutput >= continuationRoundTokens-rescueMinBudget && roundOutput < roundLimit-rescueMinBudget
		fullRound := plan.extend && roundLimit >= plan.roundLimit || shrunk || (plan.extend || plan.refill) && (wasted > 0 || stepped)
		// tokenLost 为官网续写的这一段写到了本段上限、总上限还没写满，上游却没有给续写凭证（以 22 结束，或以 max_tokens 结束而本段的累计上限低于总上限）：
		// 改用模拟续写接着写（见 judge）。最后一段（累计上限就是总上限）以 max_tokens 结束时写满的是总上限，有没有凭证都不算。模拟续写接不了的也不算，照旧
		// 按 max_tokens 结束：结构化输出、必须调用函数的请求，以及之前或这一轮交出过函数调用、媒体输出的。最后一行的两个条件都只在按官网续写编码的一轮才成立
		tokenLost := finished.token == "" && !exhausted && !officialSegmentsOnly(request) && !called && !state.tools && !state.media &&
			(finished.continuationRequired || setup.continueAtMaxTokens && state.finish != nil && state.finish.FinishReason == "max_tokens")
		extendStop := ""
		switch {
		case tokenLost && visible > 0:
			// 改发模拟续写的延长轮。这一段只有思考、之前已有正文时同样发：下一轮的思考降到最低，多半能写出正文
		case plan.official && finished.token == "":
			extendStop = "上游要求续写但没有续写 token，按 max_tokens 结束"
		case plan.official && exhausted:
			extendStop = "达到输出总上限"
		case plan.official:
		case wrapLost && wrap.lost > 0 && fullRound && !exhausted:
			extendStop = wrapLostAgainStop
		case state.textBytes == 0 && !wrapLost:
			extendStop = "本轮没有新的正文（思考占满单轮上限），不续写"
		case !fullRound, exhausted:
			extendStop = "达到输出总上限"
		}
		if extendStop == "" && round+1 >= longOutputMaxRounds {
			extendStop = "达到最多轮数"
		}
		if wrapRound != nil && wrapRound.active {
			// 连续整段丢失的计数：还原出正文（含绕过的普通正文）就清零
			switch {
			case state.textBytes > 0:
				wrap.lost = 0
			case wrapLost:
				wrap.lost++
			}
		}
		// thoughtCapped 为这一轮只有思考就写到单轮上限、输出总上限还没写满（包裹的 W11 在已有正文之后据此发思考耗尽重发，见 wrap.go）
		thoughtCapped := !plan.official && fullRound && state.textBytes == 0 && state.reasoning && usage.OutputTokens == 0 && !exhausted
		// autoExcluded 为自动打开内置工具在抗截断范围另有的三条排除条件（docs/auto-tools.md 5.1 第 3 条）：本轮最后一个带内容的帧形态异常（策略提示帧嫌疑，
		// 判定表第 21 行；钩子在判定之前，结束事件上还没有 policy_frame）、本轮只出现过读不出的结束原因（第 16 行）、写到单轮上限或上游要求续写（判定会走
		// 延长，不交回 Generate）。第一轮的钩子与每轮末的观测共用
		roundFinishReason := ""
		if state.finish != nil {
			roundFinishReason = state.finish.FinishReason
		}
		autoExcluded := decoder.shapes().anomalous() || finished.unreadable || roundFinishReason == "max_tokens" ||
			roundFinishReason == "continuation" || finished.continuationRequired
		if round == 0 && rounds != nil && rounds.auto != nil {
			// 第一轮的钩子（5.5）：判定之前求兜底信号。挂着流尾错误的结束（完成帧 stop 之后流尾报错）按以错误结束处理，没有信号。保留信号时 delivered 仍为假：
			// 工具类结束走“第一轮还没交出 → 照上游结束”，幽灵调用走第 18 行，代码执行片段以 stop 等结束时同样照上游结束，都交回 Generate 打开工具重新
			// 生成（期限、次数、准入已在钩子里提交）；不保留时扣住的事件在判定之前按到达顺序放出，判定与 off 时相同
			autoErr := err
			if autoErr == nil && state.finish != nil && state.finish.CompletedTrailer != nil {
				autoErr = state.finish.CompletedTrailer
			}
			if releaseErr := rounds.settleAuto(state.finish, &state.parts, wrapRound.info(), autoErr, autoExcluded); releaseErr != nil {
				// 放出时客户端已断开：原样返回
				trail.end(roundCtx, tap, decoder, releaseErr, "")
				return releaseErr
			}
		}
		outcome := roundOutcome{
			round: round, err: err, sendFailed: sendErr != nil, finish: state.finish, continuationRequired: finished.continuationRequired,
			delivered: rounds.delivered.Load(), visible: visible, roundText: state.textBytes, progress: state.progress,
			tools: state.tools || state.media || wrapRound != nil && wrapRound.other, reasoning: state.reasoning, policy: decoder.shapes().anomalous(),
			unreadable: finished.unreadable, extendStop: extendStop, thoughtCapped: thoughtCapped,
			marker: marker != nil, markerAtEnd: marker != nil && marker.text.atEnd,
			checkRound: checkRound,
			received:   state.received,
			called:     called,
			continued:  plan.continued,
			tokenLost:  tokenLost,
			recorded:   len(history.parts)+wrap.batches() > roundEntries,
			shapeRound: next != nil && next.kind == rescueShape,
		}
		if run.shapeClasses != 0 && state.finish != nil && state.finish.FinishReason == "stop" && (marker != nil || wrapRound != nil && wrapRound.active) ||
			outcome.shapeRound {
			// 结尾形态（docs/anti-truncation.md 3.5.5）：只在以完成帧 stop 结束、模型有办法表示写完（加了结束标记或仍包裹）时，或这一轮是结尾核对轮时，
			// 按本条回复（接上客户端预填充）的全文算一次；text 在这里已去掉标记、过了接缝与尾部扣住（以 stop 结束的轮已全部放出），含包裹还原出的正文
			outcome.shape = replytail.Classify(replyStart, text.String())
			outcome.shapeCand, outcome.shapeSkip = shapeCandidate(outcome.shape, run.shapeClasses, run.tagEvidence(request))
		}
		if marker != nil && marker.text.middle() {
			// 放行的正文里出现过结束标记（正文中间、不独占一行或在代码栅栏内）：原样保留，每请求最多写一行
			noteEndMarker(ctx, run.same, endMarkerMiddleInfo)
		}
		if marker != nil && marker.text.fencedEnd {
			// 本轮以 stop 结束、结尾是没闭合的代码块里独占一行的标记：已按结尾删掉（3.5.2 例外 3），每请求最多写一行
			noteEndMarker(ctx, run.same, endMarkerFencedEndInfo)
		}
		// 这一轮是救援轮、写出了明显进展：退还它占的救援名额（在判定与护栏之前）
		run.noteRoundProgress(outcome)
		// shapeRewrite 为这一轮被接缝判为从头重写；shapeClean 为这一轮以完成帧 stop 干净结束（没有错误、没有流尾错误；结尾核对轮的失败退回据此
		// 另记 tail_failed）
		shapeRewrite := errors.Is(err, errSeamRewrite)
		shapeClean := state.finish != nil && state.finish.FinishReason == "stop" && state.finish.CompletedTrailer == nil &&
			(err == nil || shapeRewrite && rewriteCause == nil)
		var verdict roundVerdict
		if shapeRewrite {
			// 续写轮从头重写（接缝规则 4）：丢弃这一轮，停止续写，按 3.16 结束（原因取最后一次触发）
			last := ""
			if count := len(run.triggers); count > 0 {
				last = run.triggers[count-1]
			}
			verdict = roundVerdict{action: actionGraceful, reason: providerReasonFor(last, ""), stop: "续写轮从头重写，已放弃", recordCause: "rewrite"}
			if last == "" {
				verdict.reason = ProviderReasonInterrupted
			}
			// 这一轮原有的错误（没有时为 nil）随体面结束报告（ContinuationFailed），生成服务照流内错误处理账号状态
			outcome.err, err = nil, rewriteCause
			// 这一轮整轮作废：尾部扣住的部分不放出（按构造接缝还扣着这一轮的开头，这里为空，只是兜底）
			tail.discard()
		} else if wrapVerdict, ok := run.judgeWrap(plan, outcome, wrapRound.judgement()); ok {
			// 工具包裹的判定增量（docs/anti-truncation.md 3.6.5，见 wrap.go）
			verdict = wrapVerdict
		} else {
			verdict = run.judge(plan, outcome)
		}
		if autoVerdictHook != nil {
			verdict = autoVerdictHook(round, verdict)
		}
		// shapeState 为这一轮结尾核对的结局（内容标志与失败退回，见 noteShapeOutcome）；接缝判为从头重写的结尾核对轮按回复被丢掉算
		shapeState := shapeRoundState{dropped: shapeRewrite}
		// shapeRetry 为结尾核对轮（P2）因传输失败没写出正文、同一轮可以原样再发：先不退回核对前的 stop，照常走下面的护栏（护栏不写状态，这里先问一次）。
		// 收口检查丢掉了回复的不算没写出正文
		shapeRetry := false
		if outcome.shapeRound && !next.shape.merged && verdict.action == actionRescue && (gate == nil || gate.dropped == 0) &&
			round+1 < longOutputMaxRounds {
			guarded := run.guard(ctx, verdict, outcome, total-spent)
			shapeRetry = guarded.action == actionRescue && guarded.retryEmpty
		}
		if outcome.shapeRound && !next.shape.merged && !shapeRetry {
			// 结尾核对轮（P2）的失败退回（docs/anti-truncation.md 3.5.5）：新正文不到 1KB 就失败、或回复被丢掉时按核对前的 stop 结束。在换号重发、护栏与
			// 拦截救援阶梯的状态写入之前：这一轮遇到 429 不换号，被拦截不进阶梯
			dropped := gate != nil && gate.dropped > 0
			before, state := shapeAfter(verdict, outcome, text.Len()-run.shapeBase, ungated, dropped, shapeRewrite, shapeClean)
			if state.failed && !dropped && plan.continued && run.blockedBefore() && !run.checkClosed(outcome, text.String()[roundBase:]) {
				// 有官网续写能力的模型、本请求之前被内容拦截过，这一轮又没问成、结构还开着：不能说成写完了，不退回核对前的 stop。照原判定往下走：断开的
				// 接着续写，被拦截的由护栏停下（见 guard、checkEnding）；照旧不换号
				if verdict.switchAccount {
					verdict = run.errorGraceful(plan, classifyRoundError(err), outcome)
				}
			} else {
				verdict, shapeState = before, state
			}
		}
		if round == 0 && rounds.autoPending() && verdict.action != actionEnd {
			// 判定后核对（docs/auto-tools.md 5.5，按构造不会发生：保留信号的第一轮一定照上游结束、交回 Generate）：先把扣住的事件按到达顺序放出、退还占用的
			// 次数（写 L4、补 want_*），保证它们先于这一轮的结束事件交出，再照判定执行
			if releaseErr := rounds.auto.giveUp(ctx, rounds.auto.committed(), autoReasonNoReturn); releaseErr != nil {
				trail.end(roundCtx, tap, decoder, releaseErr, "")
				return releaseErr
			}
		}
		if wrapRound != nil && wrapRound.active {
			// 进程内的包裹暂停记忆（按“目录模型 ID + 通道”，见 wrap_pause.go）：这一轮“发一段就停”记一次（连续第 3 次起暂停包裹 30 分钟）；交出 ≥2 个
			// 有效 final、或第一轮就 more=false 写完时计数清零。其他情形（W8 等其他原因的降级、拦截等）不影响计数。认出即记、在下面的护栏之前：护栏
			// （救援轮数用完、剩余输出额度不足、过载收紧、达到最多轮数）不让发降级轮时本请求不降级、账本不记 wrap_degraded 与 one_chunk、不写降级的
			// WARN，按 3.16 体面结束，但模型照样“发一段就停”了，仍计入记忆（触发原因写在最终结果行里）
			key := wrapPauseKey{model: plan.model, channel: wire.channel()}
			judged := wrapRound.judgement()
			switch {
			case verdict.oneChunk:
				c.wrapPause.noteOneChunk(key)
			case judged.calls >= 2, round == 0 && judged.calls == 1 && judged.more == wrapMoreFalse:
				c.wrapPause.reset(key)
			}
		}
		class := roundErrorClass{}
		switch {
		case sendErr != nil:
			class = classifyRound(outcome)
		case err != nil:
			class = classifyRoundError(err)
		}
		finishReason := ""
		switch {
		case state.finish != nil && err != nil:
			// 完成帧之后才出错：两样都写（判定按完成帧，见 judgeAfterFinish）
			finishReason = state.finish.FinishReason + "（之后" + class.label + "）"
		case err != nil:
			finishReason = class.label
		case state.finish != nil:
			finishReason = state.finish.FinishReason
		case finished.continuationRequired:
			finishReason = decodeFinishReason(finished.code)
		}
		if verdict.action == actionExtend && extendStop != "" {
			verdict = extendStopVerdict(extendStop)
		}
		if verdict.action == actionRescue && plan.official && called {
			// 官网续写在交出函数调用或媒体输出的一轮之后照样接着写（同一次生成），之后中途断开：改用模拟续写的模型轮放不进已交出的调用，按模拟续写的
			// 规则这时也早已不再续写（判定表第 18 行），按 3.16 体面结束（前面已交出调用、这一轮以错误中断时 Generate 再改按 stop，见 trailing.go；
			// 以 other、malformed_response 等完成帧结束、没有错误时照实际原因按 max_tokens 结束）
			if verdict.switchAccount {
				// 换号接着写同样要改用模拟续写（换号后没有续写凭证），一样放不进已交出的调用：这时不能换号，与不允许换号时相同按账号失败体面结束
				// （判定表第 14 行，官网续写的 429/401 照样记 official_break），不记 switch
				verdict = run.errorGraceful(plan, classifyRoundError(err), outcome)
			} else {
				verdict = stopVerdict(verdict, officialBreakAfterCallStop)
			}
		}
		called = called || state.tools || state.media
		failedCheck = plan.continued && checkRound
		checkHolds = failedCheck && run.checkStands(outcome, text.String()[roundBase:])
		// resendExtension 为换号后要原样重发的是这个账号上决定的延长轮（模拟续写或官网续写的延长轮、包裹的 W3 延长轮，决定时只计入了延长轮数）：
		// 换号接着写占一轮救援（判定表第 14a 行）。换号后第 0 轮一个字都没有就又失败的（这个账号没有出过字）是交出前已计过的那一轮，不重复计
		resendExtension := verdict.action == actionRescue && verdict.switchAccount && verdict.resend && next != nil && next.kind == 0 && run.ownOutput
		if stop := run.budgetStop(); resendExtension && stop != "" {
			// 救援轮数已用完：不换号，按账号失败体面结束（判定表第 14 行），不记 switch
			verdict = run.errorGraceful(plan, classifyRoundError(err), outcome)
			verdict.stop = stop
		}
		if verdict.action == actionRescue && verdict.switchAccount && verdict.resend && next != nil {
			// 救援换号（第 7 步）：这一轮没有任何输出就因账号失败结束（发送失败、发出前被由 429 写入的额度类冷却拦下，或一个事件都没收到）：
			// 换号后原样重发这一轮，不再过护栏。救援轮在决定时已计入救援轮数与每请求 1 次的计数，不另占；延长轮这时占一轮救援（resendExtension）
			trail.end(roundCtx, tap, decoder, err, "")
			if resendExtension {
				run.rescues++
				run.prevTrigger, run.prevRescue = verdict.trigger, true
			}
			if run.countsSwitch() {
				// 触发码 switch 只记占换号次数的换号（这个账号出过字之后的账号失败，与 long- 续写运行的每次换号）；full- 换号后第 0 轮一个字都没有就又失败、
				// 由换号循环按自己的规则再换的不记
				run.addTrigger(verdict.trigger, verdict.label)
			}
			for _, flag := range verdict.flags {
				run.addFlag(flag)
			}
			mode := plan.mode()
			if next.kind != 0 || next.wrap {
				mode = next.mode(plan)
			}
			return handoff(*next, round, round, err, verdict.label, ContinuationProgress{
				Mode: mode, RoundFinish: finishReason, Unary: !wire.streamed(),
			})
		}
		if verdict.action == actionRescue {
			remaining := total - spent
			if verdict.plain {
				// 还没有正文、从头重写：之前各轮作废（见下面的 spent），可用的是整个总上限
				remaining = total
			}
			guarded := run.guard(ctx, verdict, outcome, remaining)
			if guarded.action == actionRescue && round+1 >= longOutputMaxRounds {
				guarded.action, guarded.stop = actionGraceful, "达到最多轮数"
			}
			if verdict.switchAccount && !verdict.blockSwitch && guarded.action == actionGraceful {
				// 换号接着写被护栏拦下（救援轮数用完、无进展、剩余输出额度不足等）：按账号失败体面结束（判定表第 14 行），不记 switch。拦截换号在护栏之后
				// 才加（见下），到不了这里，排除它只是防御
				stop := guarded.stop
				guarded = run.errorGraceful(plan, classifyRoundError(err), outcome)
				guarded.stop = stop
			}
			// 拦截换号（ANTI_TRUNCATION_BLOCK_SWITCH，docs/anti-truncation.md 3.12、3.14.6）：护栏与 64 轮检查放行之后，阶梯第 4 级改在新账号上发
			verdict = run.blockSwitchVerdict(plan, guarded)
			if plan.continued && verdict.action == actionGraceful && (verdict.kind == rescueMarker || verdict.kind == rescueShape) {
				// 有官网续写能力的模型：要发的标记核对被拦下、没有发出（写完之后的结尾核对不经这里，见下）
				verdict = run.checkUnsent(verdict)
			}
		}
		if plan.continued && checkRound {
			// 有官网续写能力的模型：核对没问成时怎样结束（docs/anti-truncation.md 3.5.3、3.5.5）
			verdict = run.checkEnding(verdict, outcome, text.String()[roundBase:])
		}
		if tail.pendingBytes() > 0 {
			// 尾部扣住的残句的去留（docs/anti-truncation.md 3.9.1），在护栏、64 轮检查之后、这一段中断记录之前：最终按阶梯续写时丢掉（模型从上一个完整
			// 句子接着写，客户端、text、history 与 visible 都没有它）；其他一切动作（体面结束、照上游结束等）照常放出，在结束事件之前，客户端拿到的
			// 与不扣时相同。放出时客户端已断开：原样返回
			if verdict.action == actionRescue && verdict.ladder {
				dropped, dropErr := tail.drop(pass)
				if dropErr != nil {
					trail.end(roundCtx, tap, decoder, dropErr, "")
					return dropErr
				}
				run.addFlag("rollback")
				tap.noteRollback(dropped)
				ReportRequestInfo(ctx, fmt.Sprintf(blockRollbackInfo, round+1, dropped))
			} else if releaseErr := tail.release(pass); releaseErr != nil {
				trail.end(roundCtx, tap, decoder, releaseErr, "")
				return releaseErr
			}
		}
		// 结尾核对（P2，判定表第 1a 行，docs/anti-truncation.md 3.5.5）：照上游结束、模型表示写完了（标记在结尾，或包裹 W2：最后一个有效 final 为
		// more=false），结尾的代码块或自定义标签却没闭合时另发一轮。在护栏、拦截换号与尾部扣住的去留之后（以 stop 结束的轮在尾部扣住里已全部放出，这里
		// 看到的 text 是完整的），不经 guard：只看救援轮数、剩余输出额度与 64 轮，发不出就照 stop 结束并写 LT2
		if wrapJudged := wrapRound.judgement(); verdict.action == actionEnd && run.shapeClasses != 0 && run.maxRounds > 0 &&
			(outcome.marker && outcome.markerAtEnd || verdict.complete && wrapJudged.active && wrapJudged.calls > 0 && wrapJudged.more == wrapMoreFalse) {
			if check, skip := run.shapeVerdict(plan, request, outcome, total-spent, round, rounds.autoPending()); check != nil {
				verdict = roundVerdict{
					action: actionRescue, kind: rescueShape, trigger: check.trigger(), label: check.label(), reason: ProviderReasonInterrupted,
					shape: check, flags: slices.Clone(verdict.flags),
				}
			} else {
				noteShapeSkip(ctx, run.same, skip)
			}
		}
		if outcome.delivered && err == nil && rounds != nil {
			// 自动打开内置工具（docs/auto-tools.md 5.6）：客户端已收到内容之后模型仍去调没开的内置工具时只记不动（L4、want_*，每请求每工具最多一行），
			// 救援轮、核对轮、延长轮的工具不变。工具包裹的 full- 按这一轮的包裹摘要认出包裹轮里的调用（5.1 第 3 项）
			rounds.auto.noteAfterDelivery(state.finish, state.parts, wrapRound.info(), autoExcluded)
		}
		// resendSame 为下一轮原样重发这一轮（请求逐字节相同）：第 17 行（救援轮的请求被 promptFeedback 拦截，拦截救援阶梯打开时；
		// ANTI_TRUNCATION_BLOCK_RETRIES=0 时照原规则），或救援轮因传输失败没写出正文（emptyRetry）。这一轮按官网续写编码时改用模拟续写（3.11），
		// 谈不上逐字节相同，照原规则
		resendSame := verdict.action == actionRescue && next != nil && !roundOfficial && (verdict.retryBlocked && run.ladderOn || verdict.retryEmpty)
		if outcome.shapeRound && !resendSame {
			// 结尾核对轮结束：内容标志（kept、closed、more、dropped 四选一，more 另可带 short）与 P2 的失败退回 tail_failed（docs/anti-truncation.md 3.17）。
			// 要原样重发同一轮核对的（见 resendSame）不记：重发的那一轮才是这次核对的结局
			run.noteShapeOutcome(text.String()[roundBase:], shapeState)
		}
		trail.end(roundCtx, tap, decoder, err, verdict.recordCause)
		if verdict.recordCause == "" && verdict.action != actionBlocked {
			// 中断记录的“同因连续”：这一段有想调工具的迹象（结束原因不是工具类时也算）就按工具类计，只看这一段本身，不看之后发不发
			// 带说明的救援轮（与交出前的重新生成一致）。读不出的结束原因、MALFORMED_RESPONSE 与策略提示帧没有迹象（见 hintExcludedFinish；包裹轮的幽灵调用
			// 与参数不符同样不算）
			hintBase := request
			if wrap != nil {
				hintBase = wrap.client
			}
			if _, sign := toolHintFor(hintBase, state.finish, &state.parts, state.reasoning, false); sign != "" ||
				!hintExcludedFinish(state.finish) && wrapRound.info().toolSign() != "" {
				trail.markSameCauseTool()
			}
		}
		progress := ContinuationProgress{
			Stage: ContinuationRoundEnd, Mode: plan.mode(), Round: round + 1, RoundFinish: finishReason,
			RoundInput: usage.InputTokens, RoundOutput: roundOutput, Output: output, Total: total, Uncounted: output - spent,
			Trigger: verdict.trigger, Unary: !wire.streamed(),
		}
		if next != nil && (next.kind != 0 || next.wrap) {
			progress.Mode = next.mode(plan)
		}
		switch verdict.action {
		case actionReturn:
			// 第一轮还没向下游交出内容（或本服务自己的结束原因）：原样交回，由 Generate 按现有规则处理；中断记录的下一步由 Generate 写
			return err
		case actionGraceful:
			current := gracefulRound{
				round: round, sending: sendErr != nil, err: err, merged: merged, output: output, total: total, uncounted: output - spent,
				shape: trail.breakShape(), progress: progress, report: round > 0 || plan.extend && !fullOnly, rewrite: verdict.recordCause == "rewrite",
			}
			if err == nil && state.finish != nil {
				// 完成帧 stop 之后流尾报错（第 15 行）被策略提示帧嫌疑、包裹的 W5、W8、W11 等改按体面结束：流尾错误照样挂在结束事件上（按配置返回错误时
				// 作为这一轮的错误随失败进度与返回的错误交出），生成服务照常处理账号状态
				current.trailer = state.finish.CompletedTrailer
			}
			// 发过结尾核对、结束时仍有结构没闭合：记 tail_unclosed（停止原因照体面结束的原因）
			run.shapeUnclosed(replyStart, text.String())
			return run.finishGraceful(ctx, plan, verdict, current, emit)
		case actionExtend, actionRescue:
			// 决定发第二轮起：本次 Generate 不再重新生成（见 longOutputRounds）
			rounds.continued.Store(true)
			if visible == 0 && (verdict.action == actionRescue || !roundOfficial) {
				// 还没有正文（只有思考，或包裹的那段整段丢失）：下一轮从头写，之前各轮作废，不占总上限；官网续写的下一段接着同一次生成写，照计
				spent = 0
				if wrap != nil {
					wrap.waived = 0
				}
			}
			upcoming := nextRound{
				kind: verdict.kind, plain: verdict.plain, keepThinking: verdict.keepThinking, rung: verdict.rung, blockReason: verdict.blockReason,
				shape: verdict.shape,
			}
			if resendSame {
				// 沿用这一轮的级别与续写提示、标记核对提示、带不带模型轮、思考配置、输出上限、工具说明、包裹的回执指令，以及它是不是包裹降级之后的
				// 第一轮；不进阶梯、不改级（docs/anti-truncation.md 3.14.6）
				upcoming.rung, upcoming.blockReason = next.rung, next.blockReason
				upcoming.plain, upcoming.keepThinking = next.plain, next.keepThinking
				// 这一轮是包裹降级之后的第一轮（3.6.8）：重发照样按降级轮构造（补续写提示的用户轮；原样按 plan.roundRequest 构造时原生预填充名单内的
				// 模型以模型轮结尾，与这一轮不同）。“发一段就停”的降级轮另沿用种类，接缝照样按包裹的段间分隔另起一段
				upcoming.degrade = next.degrade
				if next.kind == rescueMarker || next.kind == rescueShape || next.degrade && next.kind == rescueWrapMore {
					upcoming.kind, upcoming.shape = next.kind, next.shape
				}
			}
			if verdict.retryEmpty {
				// 没写出正文的重发是同一件事再做一次：种类（日志的方式、包裹核对等）与官网续写中断后的写法都沿用。换号后重发的延长轮（种类为 0，已占一轮救援）
				// 照断点续写记
				if next.kind != 0 {
					upcoming.kind = next.kind
				}
				upcoming.switched = next.switched
				run.emptyRetries++
				run.addFlag("break_retry")
			}
			if verdict.ladder {
				// 拦截救援阶梯（3.14.6）：记下这一断点已发到的级（之后有一轮写出明显进展时清零，见 noteRoundProgress）；标志只记真发出的级
				run.same.setBlockRung(verdict.rung)
				// 本请求出现过阶梯判定：从下一轮起尾部扣住（3.9.1）
				run.same.markBlockSeen()
				if verdict.rung >= 2 {
					run.addFlag("block_rewrite")
				}
				if verdict.rung >= 4 && !verdict.blockSwitch {
					// 拦截换号的第 4 级不在这个账号上发：block_skip 记在新账号真正接着写的这次（见上面接手状态的一段），换不成号时不记
					run.addFlag("block_skip")
				}
			}
			// 同一类断流连续 2 次就停：记下这一轮发断点续写的断流类别（其他情形清掉，见 same_cause.go）
			run.same.setLastBreak(verdict.breakKind)
			hintSign := ""
			// switchNote 为官网续写这一轮中途断开或没有续写凭证、之后改用模拟续写时写的一行说明（docs/anti-truncation.md 3.17 第 17、27 条），不切换时为空
			switchNote := ""
			if plan.official && (verdict.action == actionRescue || verdict.tokenLost) {
				// 判定表第 22 行：官网续写中途断开（没有续写凭证，官网续写接不下去）而允许救援：从下一轮起本请求永久改用模拟续写的编码与规则
				// （每轮方式 roundOfficial 随之为假；不再切回）。这一轮的用量已按官网方式并入，之后各轮按模拟方式合并（输入取之前的基准）
				plan = plan.afterOfficialBreak(wire.channel(), time.Now())
				switch {
				case verdict.kind == rescueMarker || verdict.kind == rescueShape:
					// 核对轮：这一段已以 stop 写完，没有断开（stop 没有续写凭证，核对只能按模拟续写发），方式与说明都不写成中断
					plan.broken = false
				case verdict.tokenLost:
					// 没有续写凭证：这一段写到了上限，同样没有断开；说明另有写法。标志只在真的改用模拟续写时记
					plan.broken = false
					run.addFlag("token_lost")
					switchNote = fmt.Sprintf(officialTokenLostNote, round+1)
				default:
					upcoming.switched = true
					written := int64(0)
					if merged != nil {
						written = merged.OutputTokens
					}
					switchNote = fmt.Sprintf("自动续写 | 官网续写第 %d 轮中途断开，之后改用模拟续写 | 已写=%d token", round+1, written)
				}
			}
			if verdict.action == actionRescue {
				run.take(verdict)
				if verdict.kind == rescueShape {
					// 结尾核对轮（docs/anti-truncation.md 3.5.5）：核对轮的新正文按发出时已写的正文算，收口检查与内容标志按发出时的结尾形态判断
					run.shapeBase, run.shapeBefore = text.Len(), outcome.shape
				}
				switch {
				case verdict.kind == rescueMalformed:
					// MALFORMED_RESPONSE 的续写轮不加任何说明
				case verdict.kind == rescueShape && !verdict.shape.merged:
					// 结尾核对轮（P2）不加工具说明（模型已表示写完，只请它补闭合）；与标记核对、包裹核对合并的（P1）照它们的规则
				case verdict.oneChunk, verdict.quietDegrade:
					// 包裹降级（发一段就停或包裹轮静默断流连续第 2 次，不是工具类中断引起）：之后不再包裹，按普通请求的规则判断（这一轮只有有效 final，
					// 通常不加）。迹象按去掉包裹的客户端请求判断（wrap.plain 要到下面的 wrap.degrade 才设置，与它只差系统指令末尾的结束标记规则，不影响
					// 迹象）：这一段为空串或只重发已送达的段、本轮没有可见正文时，要求联网等按请求判断的迹象照样认得出
					upcoming.hint, hintSign = toolHintFor(wrap.client, state.finish, &state.parts, state.reasoning, verdict.plain)
				case verdict.degrade:
					// 包裹降级（W8 第 2 次，工具类中断引起）：之后不再包裹，按普通请求的规则加前两段工具说明（docs/anti-truncation.md 3.14.1）
					upcoming.hint, hintSign = toolUnavailableHint, verdict.label
					if verdict.plain {
						upcoming.hint += "\n" + toolUnavailableAnswerHint
					}
				case wrap != nil && !wrap.degraded:
					// 仍包裹：续写轮靠回执里的“没有其他工具”，一律不加“本次没有可用工具”那三段；不带模型轮的重发与思考耗尽重发只加包裹专用说明（3.14.1）
					if verdict.plain || verdict.kind == rescueThought {
						upcoming.hint, hintSign = wrapRegenerationHint(request, state.finish, &state.parts, state.reasoning, wrapRound.info())
					}
				case wrap != nil:
					upcoming.hint, hintSign = toolHintFor(wrap.plain, state.finish, &state.parts, state.reasoning, verdict.plain)
				default:
					// 工具说明（3.14.1）：这一轮表现出想调工具时，救援轮的系统指令末尾加说明。不带模型轮与提示的重发（只交出了思考，还没写出正文）与
					// 交出前的重新生成同样另接第二段
					upcoming.hint, hintSign = toolHintFor(request, state.finish, &state.parts, state.reasoning, verdict.plain)
				}
				if resendSame {
					// 原样重发：工具说明与这一轮相同（这一轮没有输出，按它算不出迹象）
					upcoming.hint, hintSign = next.hint, next.hintSign
				}
				upcoming.hintSign = hintSign
				if upcoming.hint != "" {
					run.addFlag("hint")
					run.same.markHinted(verdict.kind == rescueAbnormal && verdict.trigger == "malformed")
				}
				roundLimit = min(plan.roundLimit, total-spent)
				if verdict.kind == rescueThought && verdict.plain && firstLimit < roundLimit {
					// 思考耗尽重发的输出上限等于第一轮实际发送的上限（官网续写中断后仍为 32768）：写到它时总上限还没到，照样延长。包裹在已有正文之后的
					// 思考耗尽重发（回到上一批的回执）与其他救援轮相同
					roundLimit, upcoming.shrunk = firstLimit, true
				}
				if verdict.timeout {
					// 流尾 504 之后的断点续写：这一轮的输出上限减半（不低于 timeoutRoundFloor），生成短一些、在上游期限内写完；写到这个上限照样延长
					roundLimit, upcoming.shrunk = max(roundLimit/2, min(timeoutRoundFloor, roundLimit)), true
				}
				if resendSame {
					// 原样重发：输出上限与这一轮相同（这一轮没有输出，已输出不变）
					roundLimit, upcoming.shrunk = next.limit, next.shrunk
				}
			} else {
				run.extensions++
				roundLimit = min(plan.roundLimit, total-spent)
				upcoming.official, upcoming.token = round+1, finished.token
			}
			upcoming.limit = roundLimit
			if wrap != nil && !wrap.degraded {
				if verdict.degrade {
					// W8 第 2 次、发一段就停或包裹轮静默断流连续第 2 次：降级为不包裹，再续写 1 轮（合并成纯文本模型轮、去掉 final 声明、加结束标记、
					// 补续写提示，docs/anti-truncation.md 3.6.8）
					reason := "工具类中断第 2 次（" + verdict.label + "）"
					switch {
					case verdict.oneChunk:
						reason = wrapDegradeOneChunk
					case verdict.quietDegrade:
						reason = wrapDegradeQuiet
					}
					wrap.degrade(ctx, reason, run.same)
					run.addFlag("wrap_degraded")
					if verdict.oneChunk {
						run.addFlag("one_chunk")
					}
					upcoming.degrade = true
				} else {
					// 仍包裹：回执续接，最新一批最后一条回执带指令（3.6.6）。已有正文之后的思考耗尽重发回到上一批的回执，指令与上一轮相同
					upcoming.wrap = true
					upcoming.instruction = wrapInstructionFor(verdict)
					if verdict.kind == rescueThought && wrap.instruction != "" {
						upcoming.instruction = wrap.instruction
					}
					if resendSame && next.wrap {
						// 原样重发：回执指令与这一轮相同（含拦截救援阶梯的写法句）
						upcoming.instruction = next.instruction
					}
					if !upcoming.plain {
						wrap.instruction = upcoming.instruction
					}
					upcoming.wrapPrefill = wrap.prefillMode(upcoming.plain)
				}
			}
			run.addTrigger(verdict.trigger, verdict.label)
			for _, flag := range verdict.flags {
				run.addFlag(flag)
			}
			run.prevTrigger, run.prevRescue = verdict.trigger, verdict.action == actionRescue
			if verdict.switchAccount {
				// 救援换号（第 7 步）：这一轮已有输出之后因账号失败结束，换号后的第 0 轮就是这一轮之后的续写轮（断点续写的写法，已计入救援轮数），
				// 交出续写状态，不在这个账号上再发。拦截换号（blockSwitch）：换号后的第 0 轮就是阶梯第 4 级（补用户轮），原因为 *BlockedSwitchError
				// （不是账号失败，生成服务不冷却、不复核、不记 4xx 证据、不计连续失败、不退避），每请求最多 blockMaxSwitches 次
				if verdict.ladder && verdict.rung >= 2 {
					// L1 写在交出之前（新账号上的第 0 轮不再写）
					ReportRequestInfo(ctx, ladderInfo(round+2, verdict.rung, verdict.blockReason, verdict.blockSwitch))
				}
				if switchNote != "" {
					ReportRequestNote(ctx, switchNote)
				}
				if upcoming.hint != "" {
					ReportRequestInfo(ctx, toolHintInfo(hintSign, upcoming.hint))
				}
				cause := err
				if verdict.blockSwitch {
					cause = &BlockedSwitchError{Reason: verdict.blockReason}
					run.blockSwitches++
				}
				return handoff(upcoming, round+1, round, cause, verdict.label, progress)
			}
			progress.Next, progress.Prefill, progress.Uncounted = true, upcoming.prefill(plan), output-spent
			progress.Mode = upcoming.mode(plan)
			// 下一轮的上下文：上一轮已经读完，结束它的上下文（关闭它的响应体）
			cancelRound(nil)
			var cancel context.CancelCauseFunc
			roundCtx, cancel = context.WithCancelCause(ctx)
			cancelRound = cancel
			progress.Interrupt = func(cause error) {
				cancel(&ContinuationInterruptedError{Cause: cause})
			}
			reportContinuation(ctx, progress)
			if verdict.retryEmpty {
				ReportRequestInfo(ctx, fmt.Sprintf(rescueEmptyRetryInfo, round+1, verdict.label, run.emptyRetries))
			}
			if verdict.ladder && verdict.rung >= 2 {
				// 拦截救援阶梯换写法的一轮（L1，INFO）：只记轮次、写法、原因码与级，不记正文
				ReportRequestInfo(ctx, ladderInfo(round+2, verdict.rung, verdict.blockReason, false))
			}
			if switchNote != "" {
				ReportRequestNote(ctx, switchNote)
			}
			if upcoming.hint != "" {
				ReportRequestInfo(ctx, toolHintInfo(hintSign, upcoming.hint))
			}
			if upcoming.kind == 0 && !upcoming.wrap {
				trail.settle(ctx, fmt.Sprintf("续写第 %d 轮", round+2))
			} else {
				trail.settle(ctx, fmt.Sprintf("%s第 %d 轮", upcoming.mode(plan), round+2))
			}
			next = &upcoming
			continue
		}
		// 照上游结束，或读不出的结束原因如实结束。发过结尾核对、结束时仍有结构没闭合：记 tail_unclosed，照上游结束而没有特别的原因（或只是核对通过、
		// 写完了一类的说明）时写明“结尾核对后仍没闭合”（docs/anti-truncation.md 3.5.5；“核对后仍缺标记”、失败退回等原因照原样）
		if run.shapeUnclosed(replyStart, text.String()) && verdict.action == actionEnd && shapeStopRewritable(verdict.stop) {
			verdict.stop, verdict.noteStop = shapeStillOpenStop, true
		}
		stop := verdict.stop
		if stop == "" {
			stop = "上游结束"
		}
		progress.Stop = stop
		finish := Event{Kind: EventFinish, FinishReason: "max_tokens"}
		if state.finish != nil {
			finish = *state.finish
		}
		if finish.FinishReason == "continuation" {
			finish.FinishReason = "max_tokens"
		}
		if verdict.complete && finish.FinishReason != "stop" {
			// 包裹的最后一个有效调用 more=false（W2）：写完了，按 stop 结束；之后才出错的，错误与核对通过时一样挂在结束事件上（下面的 default）
			finish = Event{Kind: EventFinish, FinishReason: "stop"}
		}
		if verdict.checkPassed {
			// 标记核对轮只回了标记：核对通过，按 stop 结束，不追加任何内容（这一轮之后的断流或异常结束原因不再算，docs/anti-truncation.md 3.5.3）。
			// 这一轮的错误（断流、流尾 5xx、503 等）不丢：与回答已完整之后流尾报错（第 15 行）一样挂在结束事件上（下面的 default），客户端照样
			// 看到 stop，生成服务写 WARN、照流内错误处理账号状态，这次结束也不算模型资格验证成功
			passed := Event{Kind: EventFinish, FinishReason: "stop"}
			if plan.continued && state.finish != nil {
				// 核对轮以完成帧 stop 结束、回复却被收口检查丢掉时，之后的流尾错误（429、401 等）在它的结束事件上，照样挂着。没有官网续写能力的模型照旧不挂
				passed.CompletedTrailer = state.finish.CompletedTrailer
			}
			finish = passed
		}
		if err != nil {
			// 完成帧（或读不出的结束原因）之后才出错、按完成帧如实结束或照上游结束（见 judgeAfterFinish，写满总上限之后才出错见
			// judgeAfterLimit）：错误挂在结束事件上，生成服务照流内错误处理账号状态（冷却、登录复核），这次结束也不算模型资格验证成功。
			// 有官网续写能力的模型上核对通过、照核对前的 stop 结束的（checkPassed）仍是 stop：读不出的是核对轮的结束原因，不是整条回复的（见 checkEnding）。
			// 没有官网续写能力的模型照旧报 unspecified
			if state.finish == nil && outcome.unreadable && !(plan.continued && verdict.checkPassed) {
				finish = wrapRound.rewriteFinish(Event{
					Kind: EventFinish, FinishReason: "unspecified", FinishMessage: finished.unreadableMessage, FinishUnreadable: true,
				})
			}
			finish.CompletedTrailer = &CompletedTrailerError{Err: err, Finish: finish.FinishReason}
		}
		// 第一轮就结束、还可能被重新生成放弃时不报告这一轮结束：先写“下一步=结束”、重新生成后又从第 1 轮写起会让同一请求的时间线
		// 前后矛盾；不重新生成时只有一轮，等同普通请求，最终结果与不重新生成的原因由 Generate 的请求说明与 app 层写清（与第一轮失败时
		// 不报告相同）。不延长的计划（只救援、结构化输出）与只带 full- 的请求第一轮就结束时同样不报告（时间线里不多一行，docs/anti-truncation.md
		// 3.4 的“轮末报告”）
		if round > 0 || plan.extend && !fullOnly && !rounds.mayRegenerate(state.finish, state.parts) {
			reportContinuation(ctx, progress)
		}
		// 中断记录的下一步：第一轮就结束时由 Generate 写（还可能重新生成）
		if round > 0 {
			trail.settle(ctx, "结束（"+stop+"）")
		}
		result := ""
		switch {
		case verdict.action == actionBlocked && round > 0:
			result = "blocked"
		case run.rescues > 0:
			result = "recovered"
		case run.extensions > 0:
			result = "extended"
		}
		resultStop := ""
		if verdict.action == actionBlocked && verdict.stop != "" || verdict.stop == markerStillMissingStop || verdict.noteStop {
			// 结束原因读不出；核对后仍缺标记、包裹核对后仍未表态或仍是绕过（按 stop 结束）写“不续写：<原因>”
			resultStop = verdict.stop
		}
		for _, flag := range verdict.flags {
			// 照上游结束而带标志（包裹核对过后仍是绕过的 bypass）
			run.addFlag(flag)
		}
		// 合并进回复的轮数：发送阶段就失败的这一轮没有输出，不算（与 finishGraceful 相同）。没有官网续写能力的模型照旧算进去
		reported := round + 1
		if plan.continued && sendErr != nil {
			reported = round
		}
		run.report(ctx, plan, result, reported, finish.FinishReason, resultStop, nil)
		if merged != nil && (round > 0 || state.usage != nil) {
			if err := emit(Event{Kind: EventUsage, Usage: merged}); err != nil {
				return err
			}
		}
		return emit(finish)
	}
}

// tailHoldWanted 判断这一轮要尾部扣住（docs/anti-truncation.md 3.9.1 的启用条件，每轮现算）：拦截救援阶梯打开、救援轮数不为 0（为 0 时没有阶梯轮）、
// 本请求出现过阶梯判定（没有被拦过的请求零影响；请求级，换号后照样带着），且不是这个 Generate 的第一轮（round 与 startRound 都从 0 计；含第 0 轮与
// 换号接手的第一轮：full- 的降级判定按放进扣住缓冲的时刻计速、判定窗口在第一轮，首事件计时在扣住第一个事件时暂停，第一轮按句子突发会干扰它们）。
// 官网续写编码的轮（official）、结构化输出（只体面结束）、带停止序列的请求（判定之后再放出时可能命中停止序列这条出口；Playground 的停止序列在
// 本地匹配、不在 request 里，看 rounds.stopSequences）与包裹激活轮（wrapActive：拆包在交出之前已改写回执，被拦的那段 final 本来就整段到不了，
// 天然是段级回退）不扣
func tailHoldWanted(
	run *rescueRun, plan *longOutputPlan, request GenerateRequest, rounds *longOutputRounds, round, startRound int, official, wrapActive bool,
) bool {
	stopSequences := len(request.Config.StopSequences) > 0 || rounds != nil && rounds.stopSequences
	return run.ladderOn && run.maxRounds > 0 && round > startRound && run.same.blockSeenBefore() && !official && !plan.structured &&
		!stopSequences && !wrapActive
}

// officialTokenLostNote 为官网续写的一段写到上限却没有续写凭证、改用模拟续写时写进请求日志的说明（WARN，docs/anti-truncation.md 3.17）：这一段的轮次
// （从 1 计）
const officialTokenLostNote = "自动续写 | 官网续写第 %d 轮写到上限却没有续写凭证，之后改用模拟续写"

// rescueEmptyRetryInfo 为救援轮因传输失败没写出正文、同一轮原样再发时写进请求日志的说明（INFO，docs/anti-truncation.md 3.17）：没写出正文的这一轮
// （从 1 计）、原因与连续第几次
const rescueEmptyRetryInfo = "抗截断 | 第 %d 轮没有写出正文（%s），同一轮再发一次 | 连续第 %d 次"

// blockRollbackInfo 为尾部扣住的残句在判定按阶梯续写之后丢掉时写进请求日志的说明（INFO，L2，docs/anti-truncation.md 3.9.1、3.17）：被拦的这一轮
// （从 1 计）与丢掉的字节数，不记正文
const blockRollbackInfo = "抗截断 | 第 %d 轮被上游拦截，退回到上一个完整句子 | 丢掉未交出的 %d 字节"

// ladderStyles 为拦截救援阶梯第 2、3、4 级写进日志的写法；ladderSwitchStyle 接在拦截换号那一级的写法后面
var ladderStyles = [3]string{"概括写法", "只写概要", "略过这一段"}

const ladderSwitchStyle = "，换号"

// ladderInfo 返回拦截救援阶梯换写法的一轮写进请求日志的说明（INFO，docs/anti-truncation.md 3.17）：round 为要发的这一轮（从 1 计），rung 为级（2–4），
// reason 为拦截原因码，switched 为这一级改在新账号上发（拦截换号，写法后面接“，换号”）。只记轮次、写法、原因码与级，不记正文
func ladderInfo(round, rung int, reason string, switched bool) string {
	style := ladderStyles[min(max(rung, 2), 4)-2]
	if switched {
		style += ladderSwitchStyle
	}
	return fmt.Sprintf("抗截断 | 上游拦截后换写法续写 | 第 %d 轮 | 写法=%s | 原因=%s | 同一断点第 %d 次", round, style, reason, rung)
}

// noteSeam 写这一轮接缝处理的请求日志（规则名与去掉或补上的字节数，不记内容）与前言观测，记下 recovery 的标志
func noteSeam(ctx context.Context, run *rescueRun, round int, seam *seamGuard) {
	switch {
	case seam.rule == seamRuleSpace:
		run.addFlag("seam_space")
		ReportRequestInfo(ctx, fmt.Sprintf("自动续写 | 第 %d 轮接缝处理 | 规则=%s | 补上=%d 字节", round, seam.rule, seam.added))
	case seam.rule == seamRuleSeparator, seam.rule == seamRuleFenceBreak:
		ReportRequestInfo(ctx, fmt.Sprintf("自动续写 | 第 %d 轮接缝处理 | 规则=%s | 补上=%d 字节", round, seam.rule, seam.added))
	case seam.rule != "":
		ReportRequestInfo(ctx, fmt.Sprintf("自动续写 | 第 %d 轮接缝处理 | 规则=%s | 去掉=%d 字节", round, seam.rule, seam.trimmed))
	}
	if seam.preamble && !seam.rewrite {
		run.addFlag("preamble")
		ReportRequestInfo(ctx, fmt.Sprintf("自动续写 | 第 %d 轮开头疑似前言（未删除）", round))
	}
}

// gracefulRound 为体面结束时这一轮的情况
type gracefulRound struct {
	// round 为这一轮（从 0 计）；sending 为发送阶段就失败；err 为这一轮的错误（没有时为 nil）
	round   int
	sending bool
	err     error
	merged  *Usage
	// output 为累计输出，total 为输出总上限，uncounted 为累计里不计入总上限的部分；shape 为读流中断时这一轮最后一个带内容的帧的形态摘要
	output, total, uncounted int64
	shape                    string
	// progress 为这一轮结束的进度（没有错误时报告），report 为这一轮结束要报告（第二轮起或可延长的计划）
	progress ContinuationProgress
	report   bool
	// trailer 为完成帧 stop 之后的流尾错误（CompletedTrailerError，没有时为 nil）：挂在体面结束的结束事件上；按配置返回错误时它就是这一轮的错误
	// （见 finishGraceful）
	trailer error
	// rewrite 为这一轮从头重写（接缝规则 4）被丢弃：err 为这一轮原有的错误
	rewrite bool
}

// finishGraceful 按 3.16 体面结束整个请求（判定表里救不回、不续写的情形）：不报错，先报告进度（有错误时报告 ContinuationFailed，生成服务写日志、
// 照常处理账号状态），再发合并后的用量与 max_tokens 结束、附真实原因（ProviderReason）。已输出的内容（含前面各轮）由此完整交给客户端：
// 按错误结束时非流式会丢掉全部已生成的内容、流式没有用量。前面的轮次已交出函数调用时，Generate 再把这个结束改按 stop（见 trailing.go 的
// finishAfterCall）。客户端要求非流式、抗截断参数要求返回错误（策略提示帧嫌疑与 MALFORMED_RESPONSE 除外）时丢掉已写内容，
// 交出 *AntiTruncationFailedError
func (run *rescueRun) finishGraceful(ctx context.Context, plan *longOutputPlan, verdict roundVerdict, current gracefulRound, emit func(Event) error) error {
	run.addTrigger(verdict.trigger, verdict.label)
	for _, flag := range verdict.flags {
		run.addFlag(flag)
	}
	failure := run.failureError && !verdict.exempt
	result := "partial"
	if failure {
		result = "failed"
	}
	round := current.round + 1
	// cause 为这一轮的错误。按配置返回错误时结束事件不再交出，完成帧 stop 之后的流尾错误（trailer）就是这一轮的错误：随失败进度与返回的错误交给
	// 生成服务（429 写冷却、401 复核），不能丢；交出已写内容时照旧只挂在结束事件上（免得账号状态处理两次）
	cause, trailing := current.err, false
	if failure && cause == nil && current.trailer != nil {
		cause, trailing = current.trailer, true
		var trailer *CompletedTrailerError
		if errors.As(current.trailer, &trailer) && trailer.Err != nil {
			cause = trailer.Err
		}
	}
	if cause != nil {
		name := fmt.Sprintf("续写第 %d 轮", round)
		if round == 1 {
			name = "第 1 轮"
		}
		ending := "按 max_tokens 结束（已输出的内容完整返回）"
		if failure {
			ending = "按配置返回错误"
		}
		stop := name + "输出中断，" + ending
		var interrupted *ContinuationInterruptedError
		switch {
		case current.rewrite:
			stop = name + "从头重写，已放弃，" + ending
		case trailing:
			stop = name + "完成帧 stop 之后流尾报错，" + ending
		case errors.As(cause, &interrupted):
			stop = fmt.Sprintf("%s被本服务结束（%s），%s", name, interrupted.Error(), ending)
		case InputTokenLimitError(cause):
			stop = "续写后的输入超过账号输入上限，不再续写，" + ending
		case current.sending:
			stop = name + "发送失败，" + ending
		}
		reportContinuation(ctx, ContinuationProgress{
			Stage: ContinuationFailed, Mode: current.progress.Mode, Round: round, Output: current.output, Total: current.total,
			Uncounted: current.uncounted, Stop: stop, Sending: current.sending, Err: cause, FrameShape: current.shape,
			LogOnly: failure && !run.held, NoOwnOutput: !run.ownOutput,
		})
	} else if current.report {
		progress := current.progress
		progress.Stop = verdict.stop
		if progress.Stop == "" {
			progress.Stop = "未救回，按 max_tokens 返回已写内容"
		}
		reportContinuation(ctx, progress)
	}
	if trail := generationTrailFrom(ctx); failure {
		trail.settle(ctx, "结束（按配置返回错误）")
	} else {
		trail.settle(ctx, "结束（按 max_tokens 返回已写内容）")
	}
	stop := verdict.stop
	if stop == "" && cause == nil {
		stop = verdict.label
	}
	// 合并进回复的轮数：发送阶段就失败的这一轮没有输出
	rounds := round
	if current.sending {
		rounds--
	}
	run.report(ctx, plan, result, rounds, "max_tokens", stop, cause)
	if failure {
		return &AntiTruncationFailedError{Reason: verdict.reason, Cause: cause}
	}
	if current.merged != nil {
		if err := emit(Event{Kind: EventUsage, Usage: current.merged}); err != nil {
			return err
		}
	}
	return emit(Event{
		Kind: EventFinish, FinishReason: "max_tokens", ProviderReason: verdict.reason, ContinuationErr: current.err, CompletedTrailer: current.trailer,
	})
}

// report 报告抗截断的最终结果（ContinuationResult）。没有结果、也没有不续写的原因时同样报告（Result、Recovery、Stop 都为空）：生成服务据此
// 清除第一轮起登记的结束函数（之后的期限按原规则结束整个请求），不写日志、不改访问日志（与普通请求相同）。rounds 为合并进回复的上游生成轮数
func (run *rescueRun) report(ctx context.Context, plan *longOutputPlan, result string, rounds int, finish string, stop string, err error) {
	run.reported = true
	reportContinuation(ctx, ContinuationProgress{
		Stage: ContinuationResult, Mode: plan.mode(), Round: rounds, Result: result, Recovery: run.recovery(result),
		Triggers: slices.Clone(run.labels), Rescues: run.rescues, Finish: finish, Stop: stop, Err: err,
	})
}

// sendLongRound 编码并发送续写的下一轮（同一租约，经 doProtected 照常取新的 WAA proof、计入每账号每分钟上限）
func (c *Client) sendLongRound(ctx context.Context, request GenerateRequest, defaults GenerationDefaults, runtime RequestContext) (*RPCResponse, error) {
	body, err := EncodeGenerateContentRequest(request, defaults, runtime)
	if err != nil {
		return nil, err
	}
	return c.doProtected(ctx, request, body)
}

// waitNextRound 在发送续写的第 round 轮之前为租约重新预占并等号池准入（与重新生成共用的准入，见 resend_admission.go）：这一轮同样计入
// 账号每分钟上限与出口令牌桶，不等就发多半换来 429；等待中每 continuationWaitStep 报告一次进度（含与重新生成不准入时写法相同的原因）。
// markLongOutput 为预占时标记租约服务 long- 请求（延长轮；救援轮不标记，见 ReserveContinuation）。
// 没有租约（测试替身）时不等。ctx（这一轮的上下文）已经结束时返回它的错误，不再发送：生成服务在决定续写时就结束了这一轮
// （离绝对总时长上限不到一个空闲期限）
func waitNextRound(ctx context.Context, plan *longOutputPlan, round int, markLongOutput bool) error {
	lease, ok := AccountLeaseFromContext(ctx)
	if !ok {
		return ctx.Err()
	}
	lease.ReserveContinuation(markLongOutput)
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

// closerFunc 把函数包装成 io.Closer
type closerFunc func() error

func (f closerFunc) Close() error {
	return f()
}

// onceCloseBody 为只关一次的响应体：读取原样转发，Close 只在第一次关闭底层响应体，之后（含并发调用，等第一次关完）返回第一次的结果。
// long- 续写的响应体有几处会关（发送下一轮之前、取消时的回调、请求结束），底层的 Close 不一定能重复：WAA_BACKEND=go 的 HTTP/2 响应体
// （fhttp transportResponseBody）第一次 Close 后流的状态变成“已关闭”，第二次 Close 会把读完的流当成没结束，再写一个 RST_STREAM(CANCEL)；
// 并发 Close 还会同时改写同一个 trailer。默认 Camoufox 后端的响应体自己记着是否已关，包一层不改它的行为
type onceCloseBody struct {
	io.ReadCloser
	once sync.Once
	err  error
}

func newOnceCloseBody(body io.ReadCloser) *onceCloseBody {
	return &onceCloseBody{ReadCloser: body}
}

func (body *onceCloseBody) Close() error {
	body.once.Do(func() {
		body.err = body.ReadCloser.Close()
	})
	return body.err
}
