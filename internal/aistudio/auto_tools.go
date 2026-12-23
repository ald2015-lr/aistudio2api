package aistudio

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// 自动打开内置工具（AUTO_BUILTIN_TOOLS，docs/auto-tools.md）：客户端没声明任何函数与内置工具、模型目录支持时，由本服务替请求打开 google_search（谷歌搜索）、
// url_context（读网页）、code_execution（代码执行）。app 层只在请求开始时取一份设置（GenerateRequest.AutoTools，off 时为 nil），判断与打开在 Generate 里
// 按这次尝试的模型目录与通道做（3.3）：validateRequestedTools 之后、截断与续写计划之前调 applyInitial，截断计数、续写计划、包裹判断与 reportSentInput
// 都看到带工具的请求。AutoTools 为 nil 时这里什么都不做，请求、响应、事件与日志与原先逐字节相同。
//
// 本文件：配置快照之后的适用条件（3.1 的 12 条）、编码与安全网（3.2）、提前开的三类词表与敏感链接（4.1–4.4）、扣住思考的提示词表（4.8）、每请求状态与
// 救援换号时的原样恢复（3.4）、失败兜底的信号与取名（5.1、5.2）、上游因自动工具报错时的分类、退路与拒绝记忆（5.8）、日志 L1–L8、L10 与请求标志 auto_*、
// regen_*、want_*、auto_used、auto_off。失败兜底的观察器（思考扣住、幽灵调用截住与提交重新生成）见 auto_tools_watch.go，打开工具重新生成与 5.8 的退路、
// 停用在 generate.go 的重发循环里（5.4、5.8），抗截断范围（建出续写计划的 long-/full-）的第一轮钩子与每轮末观测在 continuation.go 的续写循环里（5.5、5.6）。

// AutoToolsOptions 为一个请求的自动打开内置工具参数（生成服务在请求开始时按配置填写，进行中的请求不随保存改变）
type AutoToolsOptions struct {
	// Early 为提前开 + 失败兜底（AUTO_BUILTIN_TOOLS=early）：最后一条用户消息命中提前开的词表时第一次发送就打开；为假时（fallback）只做失败兜底
	Early bool
}

// 自动工具的名称（与 Tools.Google 的写法相同），按提前开的固定顺序（3.2）
const (
	autoToolSearch = "google_search"
	autoToolURL    = "url_context"
	autoToolCode   = "code_execution"
)

// autoToolOrder 为自动工具的固定顺序：提前开按它追加，兜底打开的追加在已有自动工具之后
var autoToolOrder = []string{autoToolSearch, autoToolURL, autoToolCode}

// autoToolCapability 返回自动工具在模型目录里的能力名（url_context 的能力名是 browse，tool_validation.go）
func autoToolCapability(tool string) string {
	if tool == autoToolURL {
		return "browse"
	}
	return tool
}

// 请求形态标志（7.3，经 InterruptRecord.addFlag 补进访问日志、账本 req_flags 与 request.finished；顺序见 request_flags.go 的 requestFlagOrder）
const (
	flagAutoSearch = "auto_search"
	flagAutoURL    = "auto_url"
	flagAutoCode   = "auto_code"
	flagAutoUsed   = "auto_used"
	// flagAutoOff 为本请求因上游报错停用了自动工具（5.8 三种情形任一）
	flagAutoOff = "auto_off"
)

// autoToolFlagSuffix 返回工具在 regen_*、want_* 标志里的写法（search、url、code）
func autoToolFlagSuffix(tool string) string {
	switch tool {
	case autoToolSearch:
		return "search"
	case autoToolURL:
		return "url"
	case autoToolCode:
		return "code"
	}
	return ""
}

// autoRegenFlag 返回兜底打开某个工具时补的标志（regen_*：每个即多发了一次）
func autoRegenFlag(tool string) string {
	if suffix := autoToolFlagSuffix(tool); suffix != "" {
		return "regen_" + suffix
	}
	return ""
}

// autoWantFlag 返回模型想调某个工具但没打开时补的标志（want_*，原因见 L4）
func autoWantFlag(tool string) string {
	if suffix := autoToolFlagSuffix(tool); suffix != "" {
		return "want_" + suffix
	}
	return ""
}

// autoFlagFor 返回提前打开某个工具时补的标志
func autoFlagFor(tool string) string {
	switch tool {
	case autoToolSearch:
		return flagAutoSearch
	case autoToolURL:
		return flagAutoURL
	case autoToolCode:
		return flagAutoCode
	}
	return ""
}

// 日志行（7.2）：只写类别名、工具名与判断原因，不写用户文字、链接与上游结束说明
const (
	autoToolsLogPrefix = "自动打开内置工具 | "
	// autoToolsEarlyTrail 为 L1 的末尾一段
	autoToolsEarlyTrail = "客户端没声明工具（AUTO_BUILTIN_TOOLS=early）"
	// 3.1 条件表与 4.3 的“不打开原因”原文（只在词表命中或出现兜底信号时写）
	autoReasonNonText     = "不是纯文本请求"
	autoReasonStructured  = "结构化输出"
	autoReasonToolHistory = "历史里有函数调用或函数结果"
	autoReasonSensitive   = "请求里有带凭据或一次性参数的链接"
	autoReasonLegacy      = "抗截断关闭的 long- 只做失败兜底"
	autoReasonValidation  = "编码前校验不通过，已去掉自动工具"
)

// 失败兜底“有信号但没兜底”的原因原文（L4，docs/auto-tools.md 7.2；其余原因取 3.1 的原文、regenerationTimeShort 与 ReserveRegeneration 的原文）
const (
	autoReasonDelivered = "客户端已收到内容（不改工具，救援轮的工具与第一轮逐字节相同）"
	autoReasonNoHint    = "流式请求没有查资料类字眼，思考未扣住"
	autoReasonEnded     = "请求已结束"
	// autoReasonNoReturn 为抗截断范围第一轮的钩子保留了信号、续写循环的判定却没有交回 Generate（5.5 判定后核对，按构造不出现）
	autoReasonNoReturn = "续写循环没有交回第一轮"
	// autoReasonResentOnce 为 5.8 的退路每请求只有一次、本请求已用过（L7 的不重发写法）
	autoReasonResentOnce = "本请求已重发过一次"
)

// autoReasonOpened 为信号的工具已在这次发送的请求里时的原因（本请求已打开过，模型的调用格式坏了，照原有规则处理）
func autoReasonOpened(tool string) string {
	return "本请求已打开过 " + tool
}

// autoReasonHoldExpired 为流式请求扣住满上限之后才出现信号时的原因（默认“思考已扣住满 15 秒”）
func autoReasonHoldExpired() string {
	return "思考已扣住满 " + autoHoldLimitText()
}

// autoReasonBudget 为重新生成次数用完时的原因
func autoReasonBudget() string {
	return fmt.Sprintf("重新生成次数已用完（%d 次）", regenerationLimit)
}

// autoHoldLimitText 返回扣住上限的中文写法：整秒时写“15 秒”，否则照时长原样（测试把上限调小时）
func autoHoldLimitText() string {
	if limit := autoToolThoughtHoldLimit; limit > 0 && limit%time.Second == 0 {
		return fmt.Sprintf("%d 秒", int64(limit/time.Second))
	}
	return autoToolThoughtHoldLimit.String()
}

// autoFallbackNote 为兜底重新生成的日志行（L3，WARN，每次一行）：不附上游结束说明原文
func autoFallbackNote(signal autoSignal, sequence int, elapsed time.Duration, input string) string {
	return fmt.Sprintf("%s客户端还没收到内容，模型去调没开的 %s：同账号打开它重新生成 | 第 %d/%d 次 | 迹象=%s | 本次耗时=%s | 输入=%s",
		autoToolsLogPrefix, signal.tool, sequence, regenerationLimit, signal.sign, elapsed.Round(time.Millisecond), input)
}

// autoSkipFallbackInfo 为有信号但没兜底的日志行（L4，每请求每工具一行）
func autoSkipFallbackInfo(signal autoSignal, reason string) string {
	return autoToolsLogPrefix + "模型去调 " + signal.tool + "，但" + reason + "，按原有规则处理 | 迹象=" + signal.sign
}

// autoHoldInfo 为第一次扣住思考的日志行（L5，每请求最多一行）：after 为本次发送到第一个放进缓冲的事件的耗时
func autoHoldInfo(after time.Duration) string {
	return autoToolsLogPrefix + "思考先扣住，等正文开始或本次生成结束再交出（模型若去调没开的内置工具，可同账号打开它重新生成） | 首个上游事件=" +
		after.Round(time.Millisecond).String()
}

// autoHoldExpiredInfo 为流式请求扣住满上限、先交出时的日志行（L6，每请求最多一行）
func autoHoldExpiredInfo() string {
	return autoToolsLogPrefix + "思考已扣住 " + autoToolThoughtHoldLimit.String() + "，先交出；这次生成之后不再因模型调内置工具而重新生成"
}

// autoErrorFallbackNote 为上游拒绝了带自动工具的请求、去掉自动工具原样重发时的日志行（L7，WARN，每请求最多一行；5.8 情形一、二）：label 为
// “HTTP 400”或“搜索额度 HTTP 429”，tools 为去掉的自动工具；denied 不为空时为不在本账号重发的原因：switching 为真时是 ReserveRegeneration 原文（每分钟
// 名额已满、出口限速、账号冷却），交给 app 层再试、不冷却账号，之后的尝试不带自动工具（去向由 app 层的进度行写明：不固定账号的请求换号、没有其他可用账号时
// 在原账号排队，指定账号的请求在原账号，所以这里不写“换号”）；为假时是“本请求已重发过一次”，按原规则返回错误。不附上游错误文案
func autoErrorFallbackNote(label string, tools []string, denied string, switching bool) string {
	line := autoToolsLogPrefix + "上游拒绝了带自动工具的请求（" + label + "）"
	switch {
	case denied != "" && switching:
		return line + "，但" + denied + "，不在本账号马上重发，交给生成服务再试（不冷却账号，之后的尝试不带自动工具）"
	case denied != "":
		return line + "，但" + denied + "，按原规则返回错误"
	}
	return line + "，去掉 " + strings.Join(tools, "、") + " 原样重发"
}

// AutoToolRetryError 表示带自动工具的发送被上游以 HTTP 400 或能认出是搜索额度的 429 拒绝（docs/auto-tools.md 5.8 情形一、二），本请求已停用自动工具，
// 但本账号不能马上去掉自动工具重发（Denied 为 ReserveRegeneration 给出的原因：每分钟名额已满、出口限速、账号冷却）。照 PrefillRetryError 的先例，app 层
// 按可换号的错误处理：不写额度冷却、不计入额度失败、连续失败上限与出口判定，换号（没有其他可用账号时在原账号排队；指定账号的请求在原账号）再试；之后的尝试
// 已停用自动工具，按 off 发送。
// Unwrap 返回上游的错误，不能再试时照旧按它交给客户端
type AutoToolRetryError struct {
	Err    error
	Denied string
}

func (e *AutoToolRetryError) Error() string {
	if e == nil || e.Err == nil {
		return "上游拒绝了带自动工具的请求"
	}
	return e.Err.Error()
}

func (e *AutoToolRetryError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// autoRememberInfo 为退路重发成功、开始记忆时的日志行（L8，INFO）：本模型在这个通道上到 until 之前不自动打开内置工具。时刻按服务器本地时区写（搜索额度
// 截到次日额度重置时 until 带太平洋时区，与账号冷却的写法一致先转本地）
func autoRememberInfo(model string, channel Channel, until time.Time) string {
	return autoToolsLogPrefix + "去掉自动工具后上游接受：" + model + "（" + autoToolChannelName(channel) + "）暂不自动打开内置工具（至 " +
		until.Local().Format("15:04:05") + "）"
}

// autoUnclearErrorNote 为带自动工具的发送遇到分不清原因的 429 或 5xx 时的日志行（L10，WARN，每请求最多一行；5.8 情形三）：状态码照实写，不附错误文案
func autoUnclearErrorNote(status int) string {
	return autoUnclearNote(fmt.Sprintf("HTTP %d", status))
}

// autoUnclearNote 为 L10 原文：label 为状态（HTTP 状态码或“首事件超时”这类类别，不附错误文案）
func autoUnclearNote(label string) string {
	return autoToolsLogPrefix + "带自动工具的发送遇到 " + label + "（分不清是否由自动工具引起）：照原规则处理，本请求之后不再自动打开内置工具"
}

// autoReasonCapability 为模型目录没有某个工具的能力时的原因（第 9 条，写能力名：url_context 写 browse）
func autoReasonCapability(tool string) string {
	return "模型目录没有 " + autoToolCapability(tool) + " 能力"
}

// autoReasonRejected 为本模型在这个通道上处于“上游拒绝过自动工具”的记忆期内时的原因（第 10 条），时刻按服务器本地时区写
func autoReasonRejected(channel Channel, until time.Time) string {
	return "本模型在 " + autoToolChannelName(channel) + " 上暂不自动打开（上游拒绝过，至 " + until.Local().Format("15:04:05") + "）"
}

// autoReasonFallbackUnsupported 为之后的尝试（换号、改用其他模型）的模型不支持兜底打开过的工具时的原因（3.4）
func autoReasonFallbackUnsupported(tool string) string {
	return "这次的模型不支持兜底打开过的 " + tool
}

// autoToolChannelName 返回日志里的通道写法
func autoToolChannelName(channel Channel) string {
	if channel == ChannelBuild {
		return "Build"
	}
	return "Playground"
}

// autoToolsEarlyInfo 为提前打开的日志行（L1，每请求一行；换号后的尝试决定相同不重复）：多个工具与依据用顿号连接
func autoToolsEarlyInfo(tools, categories []string) string {
	return autoToolsLogPrefix + "提前打开 " + strings.Join(tools, "、") + " | 依据=" + strings.Join(categories, "、") + " | " + autoToolsEarlyTrail
}

// autoToolsSkipInfo 为词表命中但不打开、兜底打开过的工具这次加不上、安全网去掉时的日志行（L2，每请求每工具一行）；categories 为空时不写依据
func autoToolsSkipInfo(tools []string, reason string, categories []string) string {
	line := autoToolsLogPrefix + "不提前打开 " + strings.Join(tools, "、") + "：" + reason
	if len(categories) > 0 {
		line += " | 依据=" + strings.Join(categories, "、")
	}
	return line
}

// AutoToolState 为一个请求的自动工具状态（3.4）：app 层在 generateWithRetry 里与同因护栏一起建、挂在上下文上，换号的各次尝试与改用其他模型共用；
// 没有挂时每次 Generate 各建一份。记兜底打开过的工具（按顺序，之后的尝试一开始就带上）、已写过的每请求一行日志、本请求是否已用过去掉自动工具的
// 那一次重发（fallbackUsed，400 与搜索额度 429 共用）与本请求是否停用了自动工具（disabled：上游因自动工具报错时先置真，之后的尝试不加任何自动工具）
type AutoToolState struct {
	mu sync.Mutex
	// fallback 为兜底打开过的工具（按打开顺序）
	fallback []string
	// noted 为已写过的每请求一行日志（按键）
	noted map[string]bool
	// fallbackUsed 为本请求已用过去掉自动工具的那一次重发；disabled 为本请求停用了自动工具
	fallbackUsed bool
	disabled     bool
	// sentAuto 为最近一次发送带着本服务自动加的工具（每次发送前由 Generate 记下，救援换号接着写不记）：app 层判首事件超时时据此决定要不要停用
	// （见 DisableAutoToolsAfterFirstEventTimeout）
	sentAuto bool
}

// NewAutoToolState 返回一个请求的自动工具状态
func NewAutoToolState() *AutoToolState {
	return &AutoToolState{noted: make(map[string]bool)}
}

type autoToolStateContextKey struct{}

// ContextWithAutoToolState 把请求的自动工具状态挂到上下文上；没有挂时每次 Generate 各自建一份
func ContextWithAutoToolState(ctx context.Context, state *AutoToolState) context.Context {
	if state == nil {
		return ctx
	}
	return context.WithValue(ctx, autoToolStateContextKey{}, state)
}

// autoToolStateFrom 返回上下文上的自动工具状态，没有挂时新建一份
func autoToolStateFrom(ctx context.Context) *AutoToolState {
	if state, _ := ctx.Value(autoToolStateContextKey{}).(*AutoToolState); state != nil {
		return state
	}
	return NewAutoToolState()
}

// noteOnce 记下一行每请求只写一次的日志，返回这一次是否应该写（之前没写过）
func (state *AutoToolState) noteOnce(key string) bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.noted[key] {
		return false
	}
	if state.noted == nil {
		state.noted = make(map[string]bool)
	}
	state.noted[key] = true
	return true
}

// noteFallback 记下兜底打开的工具（之后的尝试一开始就带上，同一工具只记一次）
func (state *AutoToolState) noteFallback(tool string) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if !slices.Contains(state.fallback, tool) {
		state.fallback = append(state.fallback, tool)
	}
}

// fallbackTools 返回兜底打开过的工具（按打开顺序，副本）
func (state *AutoToolState) fallbackTools() []string {
	state.mu.Lock()
	defer state.mu.Unlock()
	return slices.Clone(state.fallback)
}

// disable 停用本请求的自动工具（上游因自动工具报错时先置真，再改请求与重发；docs/auto-tools.md 5.8）
func (state *AutoToolState) disable() {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.disabled = true
}

// takeFallback 占用本请求去掉自动工具的那一次重发（5.8 情形一、二共用，每请求最多一次）：已用过时返回假
func (state *AutoToolState) takeFallback() bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.fallbackUsed {
		return false
	}
	state.fallbackUsed = true
	return true
}

// noteSent 记下这次发送带不带本服务自动加的工具（见 sentAuto）
func (state *AutoToolState) noteSent(auto bool) {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.sentAuto = auto
}

// DisableAutoToolsAfterFirstEventTimeout 在 app 层判这次尝试首事件超时（FIRST_EVENT_TIMEOUT）时调用（docs/auto-tools.md 11.R8，第 13 节合并后整体复查第 3 条）：
// 这次尝试最近一次发送带着本服务自动加的工具、本请求还没停用时，先停用本请求的自动工具（之后换号的尝试不加自动工具、不扣思考，按 off 发送，不会比 off
// 更差），写 L10（状态写“首事件超时”，不附错误文案，与 5.8 情形三共用每请求一行）、补 auto_off，返回真；off（上下文上没有状态）、这次发送没带自动工具、
// 已停用时什么都不做。ctx 为这次尝试的上下文（带请求说明的观察者与中断记录）
func DisableAutoToolsAfterFirstEventTimeout(ctx context.Context) bool {
	state, _ := ctx.Value(autoToolStateContextKey{}).(*AutoToolState)
	if state == nil {
		return false
	}
	state.mu.Lock()
	if !state.sentAuto || state.disabled {
		state.mu.Unlock()
		return false
	}
	state.disabled = true
	state.mu.Unlock()
	if state.noteOnce("L10") {
		ReportRequestNote(ctx, autoUnclearNote("首事件超时"))
	}
	interruptRecordFrom(ctx).addFlag(flagAutoOff)
	return true
}

// isDisabled 判断本请求已停用自动工具（条件表第 11 条）
func (state *AutoToolState) isDisabled() bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.disabled
}

// autoToolRejectionKey 为“上游拒绝过自动工具”记忆的键：目录模型 ID 与发送通道
type autoToolRejectionKey struct {
	model   string
	channel Channel
}

// autoToolRejectionMemory 为进程内的“本模型在这个通道上暂不自动打开内置工具”的记忆（条件表第 10 条；由上游报错时的退路在去掉自动工具重发成功后写入：
// 400 记 30 分钟，搜索额度 429 按重试时间，docs/auto-tools.md 5.8）。挂在 Client 上，零值可用，并发安全，时钟可注入（now 为空时用 time.Now）
type autoToolRejectionMemory struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[autoToolRejectionKey]time.Time
}

// clock 返回当前时刻（调用方持有锁）
func (memory *autoToolRejectionMemory) clock() time.Time {
	if memory.now != nil {
		return memory.now()
	}
	return time.Now()
}

// rejectedUntil 返回这个模型在这个通道上暂不自动打开到什么时候；没有记忆或已到期时为零值（到期即清掉）
func (memory *autoToolRejectionMemory) rejectedUntil(model string, channel Channel) time.Time {
	memory.mu.Lock()
	defer memory.mu.Unlock()
	key := autoToolRejectionKey{model: model, channel: channel}
	until, found := memory.entries[key]
	if !found {
		return time.Time{}
	}
	if !memory.clock().Before(until) {
		delete(memory.entries, key)
		return time.Time{}
	}
	return until
}

// autoToolRejectionTTL 为上游拒绝过自动工具之后的记忆时长（400；搜索额度 429 没有重试时间时同样用它，5.8）
const autoToolRejectionTTL = 30 * time.Minute

// rememberAfter 在退路重发成功后记下这个模型在这个通道上暂不自动打开内置工具（5.8 第 4 步），返回实际生效的到期时刻（已有更晚的记忆时为那个更晚的）：
// 400 记 30 分钟；搜索额度 429（searchQuota）按上游给的重试时间（RetryDelay），没有时 30 分钟，最长到次日额度重置（太平洋时间零点）
func (memory *autoToolRejectionMemory) rememberAfter(model string, channel Channel, searchQuota bool, retryDelay time.Duration) time.Time {
	memory.mu.Lock()
	now := memory.clock()
	memory.mu.Unlock()
	until := now.Add(autoToolRejectionTTL)
	if searchQuota {
		if retryDelay > 0 {
			until = now.Add(retryDelay)
		}
		if reset := nextQuotaDay(now); until.After(reset) {
			until = reset
		}
	}
	return memory.remember(model, channel, until)
}

// remember 记下这个模型在这个通道上暂不自动打开到 until（已有更晚的记忆时保留更晚的），返回实际存下的到期时刻
func (memory *autoToolRejectionMemory) remember(model string, channel Channel, until time.Time) time.Time {
	memory.mu.Lock()
	defer memory.mu.Unlock()
	key := autoToolRejectionKey{model: model, channel: channel}
	if previous, found := memory.entries[key]; found && previous.After(until) {
		return previous
	}
	if memory.entries == nil {
		memory.entries = make(map[autoToolRejectionKey]time.Time)
	}
	memory.entries[key] = until
	return until
}

// autoToolPlan 为这次尝试（一次 Generate）按客户端的请求算出的自动工具判断（3.1“判断时机”）：加任何自动工具之前、按客户端的请求每次尝试算一次，
// 之后不再对已加了自动工具的请求重判第 5 条。失败兜底的观察器（auto_tools_watch.go）按它武装
type autoToolPlan struct {
	// options 为请求开始时取的设置，state 为每请求状态
	options *AutoToolsOptions
	state   *AutoToolState
	// eligible 为总条件（第 1–8、10、11 条）成立；reason 为第一条不满足的原因（静默的条件为空串：客户端自己决定了工具等，不写日志）
	eligible bool
	reason   string
	// failedBefore9 为不满足的总条件在第 9 条之前（第 3–8 条）：这时任何工具都按它的原因；第 10、11 条在第 9 条之后，先报模型目录没有能力与敏感链接
	failedBefore9 bool
	// openable 为可开集合（第 9 条，按固定顺序）；sensitive 为请求里有带凭据或一次性参数的链接（url_context 不在可开集合）
	openable  []string
	sensitive bool
	// added 为这次尝试一开始就加上的自动工具（兜底打开过的在前、提前开的在后，按加入顺序）
	added []string
	// model 为这次尝试的目录模型（兜底信号的“开不了”原因按它判断）
	model Model
	// holdHint 为最后一条用户消息命中扣住思考的提示词表（4.8，只在总条件成立时算）：流式请求只在命中时扣住思考（12.Q4）
	holdHint bool
}

// opens 判断工具在可开集合里
func (plan *autoToolPlan) opens(tool string) bool {
	return plan != nil && slices.Contains(plan.openable, tool)
}

// toolReason 返回某个工具这次不能打开的原因（按条件表的先后取第一条不满足的；能打开时为空串，静默的条件也为空串、silent 为真）
func (plan *autoToolPlan) toolReason(tool string, model Model) (reason string, silent bool) {
	switch {
	case !plan.eligible && plan.failedBefore9:
		return plan.reason, plan.reason == ""
	case !model.Capabilities[autoToolCapability(tool)]:
		return autoReasonCapability(tool), false
	case tool == autoToolURL && plan.sensitive:
		return autoReasonSensitive, false
	case !plan.eligible:
		return plan.reason, plan.reason == ""
	}
	return "", false
}

// clientDeclaredTools 判断客户端的请求声明了任何工具（第 5 条）：函数、Google 内置工具、搜索选项、协议层映射时丢掉的工具写法（Tools.Dropped），
// 或模型名带 -online（-online 而模型不支持搜索时静默不加，同样视为客户端已决定工具）。空声明（映射后什么都没有）视为没声明
func clientDeclaredTools(request GenerateRequest) bool {
	tools := request.Tools
	return len(tools.Functions) > 0 || len(tools.Google) > 0 || tools.GoogleSearch != nil || tools.Dropped ||
		request.Alias != nil && request.Alias.Online
}

// autoNonText 判断请求不是纯文本（第 4 条，与 wrapEligible 的 nonText 相同）：图片路由、语音、转写、图片设置，或要求非文本输出
func autoNonText(request GenerateRequest, defaults GenerationDefaults) bool {
	config := request.Config
	nonText := request.ImageRoute || defaults.ImageRoute || config.SpeechConfig != nil || config.TranscriptionConfig != nil || config.ImageConfig != nil
	for _, modality := range config.ResponseModalities {
		nonText = nonText || modality != ResponseModalityText
	}
	return nonText
}

// applyInitial 在这次尝试里给请求加上自动工具（docs/auto-tools.md 4.6 的步骤①–⑥，在 validateRequestedTools 之后、截断与续写计划之前调用）：
//
//	① 救援换号接着写（request.Resume）时照续写状态原样加回原来自动打开的工具、恢复“搜索由自动工具负责”的判断并返回（不按新账号重新判断，续写各轮的
//	  工具与之前逐字节相同）；
//	② 按客户端的请求算总条件与可开集合（3.1），不满足总条件时返回（只在词表命中时写不打开的原因）；
//	③ 加上兜底打开过、这次模型支持的工具（url_context 另查敏感链接；加不上时写 L2）；
//	④ 模式为 early 且不是抗截断关闭的 long- 时跑提前开的词表（只看最后一条用户消息），命中且在可开集合里的工具按固定顺序追加；
//	⑤ validateRequestedTools 安全网：万一不通过，去掉全部自动工具照原请求发送、写 L2（绝不因自动工具返回 400）；
//	⑥ 写 L1/L2、补 auto_* 标志，记下这次的搜索是否由自动工具负责（GenerateRequest.autoSearchHandled，见 autoToolPlan.searchHandled）。
//
// request.AutoTools 为 nil（off）且不是救援换号时原样返回、计划为 nil。channel 为这次发送的通道，interaction 为模型经 Interaction 通道生成
func (c *Client) applyInitial(ctx context.Context, request GenerateRequest, entry modelEntry, channel Channel, interaction bool) (GenerateRequest, *autoToolPlan) {
	// ① 救援换号接着写：原样恢复（与之前各轮逐字节相同），不重新判断
	if resume := request.Resume; resume != nil {
		if len(resume.autoTools) > 0 {
			request.Tools.Google = append(slices.Clone(request.Tools.Google), resume.autoTools...)
			request.autoTools = slices.Clone(resume.autoTools)
		}
		request.autoSearchHandled = resume.autoSearchHandled
		return request, nil
	}
	// 第 1 条：配置为 off 时不判断、不写
	options := request.AutoTools
	if options == nil {
		return request, nil
	}
	state := autoToolStateFrom(ctx)
	model := entry.model
	// ② 总条件与可开集合（按客户端的请求，加任何自动工具之前）。静默的第 5、6 条先于带原因的第 4 条判断：客户端自己声明了工具的请求
	// （含 Tools.Dropped、-online、tool_choice=none）无论配置如何都不写任何原因，与 off 逐字节相同
	plan := &autoToolPlan{options: options, state: state, eligible: true, failedBefore9: true, model: model}
	switch {
	case interaction:
		// 第 3 条：Omni 等经 Interaction 生成的模型没有工具能力码，生成服务已清空工具
		plan.eligible = false
	case clientDeclaredTools(request):
		// 第 5 条：客户端自己决定工具，不写
		plan.eligible = false
	case request.Tools.ToolConfig.Mode != "" && request.Tools.ToolConfig.Mode != "auto":
		// 第 6 条：tool_choice=none 等，不写
		plan.eligible = false
	case autoNonText(request, entry.defaults):
		// 第 4 条（排在第 5、6 条之后，只对客户端没声明工具、tool_choice 为 auto 的请求写原因）
		plan.eligible, plan.reason = false, autoReasonNonText
	case structuredOutput(request.Config):
		plan.eligible, plan.reason = false, autoReasonStructured
	case toolHistory(request.Contents):
		plan.eligible, plan.reason = false, autoReasonToolHistory
	default:
		plan.failedBefore9 = false
		if until := c.autoToolRejections.rejectedUntil(model.ID, channel); !until.IsZero() {
			// 第 10 条
			plan.eligible, plan.reason = false, autoReasonRejected(channel, until)
		} else if state.isDisabled() {
			// 第 11 条：停用时已写过 L7 或 L10，不再写
			plan.eligible = false
		}
	}
	plan.sensitive = model.Capabilities[autoToolCapability(autoToolURL)] && requestHasSensitiveLink(request)
	for _, tool := range autoToolOrder {
		if model.Capabilities[autoToolCapability(tool)] && !(tool == autoToolURL && plan.sensitive) {
			plan.openable = append(plan.openable, tool)
		}
	}
	type skipped struct {
		tool, reason string
		categories   []string
	}
	var skips []skipped
	var early []string
	var earlyCategories []string
	// wantURL 为提前开的词表要求读网页、请求里却有敏感链接（4.3：写 L2 并补 want_url）
	wantURL := false
	if plan.eligible {
		// 扣住思考的提示词表（4.8）按客户端的请求在这里算一次，失败兜底的观察器据此决定流式请求扣不扣思考
		plan.holdHint = len(autoHoldHints(lastUserText(request.Contents))) > 0
		// ③ 兜底打开过的工具（换号、改用其他模型之后的尝试一开始就带上；这次的模型不支持时跳过并写 L2）
		for _, tool := range state.fallbackTools() {
			if plan.opens(tool) {
				plan.added = append(plan.added, tool)
				continue
			}
			reason := autoReasonFallbackUnsupported(tool)
			if tool == autoToolURL && plan.sensitive && model.Capabilities[autoToolCapability(tool)] {
				reason = autoReasonSensitive
			}
			skips = append(skips, skipped{tool: tool, reason: reason})
		}
	}
	// ④ 提前开：只在 early 模式下跑词表（fallback 模式不提前开，只做失败兜底）
	if options.Early {
		legacy := legacyLongRequest(request)
		for _, hit := range autoTriggers(lastUserText(request.Contents)) {
			reason, silent := plan.toolReason(hit.tool, model)
			if reason == "" && !silent && legacy {
				// 第 12 条：抗截断关闭的 long- 只做失败兜底（legacy 的模拟续写遇 Google 工具不续写）
				reason = autoReasonLegacy
			}
			switch {
			case silent:
			case reason != "":
				skips = append(skips, skipped{tool: hit.tool, reason: reason, categories: hit.categories})
				wantURL = wantURL || hit.tool == autoToolURL && reason == autoReasonSensitive
			case slices.Contains(plan.added, hit.tool):
				// 兜底打开过、这次已经带上
			default:
				early = append(early, hit.tool)
				for _, category := range hit.categories {
					if !slices.Contains(earlyCategories, category) {
						earlyCategories = append(earlyCategories, category)
					}
				}
			}
		}
	}
	// 兜底打开过的在前、提前开的按固定顺序追加在后（客户端没声明任何工具，Tools.Google 原本为空）
	added := append(slices.Clone(plan.added), early...)
	if len(added) > 0 {
		next := request
		next.Tools.Google = append(slices.Clone(request.Tools.Google), added...)
		// ⑤ 安全网：按这次尝试的模型目录再校验一次；不通过时去掉全部自动工具，照原请求发送
		if err := validateRequestedTools(next.Tools, model); err != nil {
			skips = append(skips, skipped{tool: strings.Join(added, "、"), reason: autoReasonValidation})
			early, plan.added = nil, nil
		} else {
			request = next
			request.autoTools = slices.Clone(added)
			plan.added = slices.Clone(added)
		}
	}
	// ⑥ 日志与标志：L1 每请求一行（换号后的尝试决定相同不重复），L2 每请求每工具一行
	for _, skip := range skips {
		if state.noteOnce("L2:" + skip.tool) {
			ReportRequestInfo(ctx, autoToolsSkipInfo([]string{skip.tool}, skip.reason, skip.categories))
		}
	}
	if wantURL {
		interruptRecordFrom(ctx).addFlag(autoWantFlag(autoToolURL))
	}
	if len(early) > 0 {
		line := autoToolsEarlyInfo(early, earlyCategories)
		if state.noteOnce("L1:" + line) {
			ReportRequestInfo(ctx, line)
		}
		record := interruptRecordFrom(ctx)
		for _, tool := range early {
			record.addFlag(autoFlagFor(tool))
		}
	}
	request.autoSearchHandled = plan.searchHandled()
	return request, plan
}

// autoSearchSent 判断这次发送的 google_search 是本服务自动加的（交出来源事件时据此置 Event.AutoSearch）
func autoSearchSent(request GenerateRequest) bool {
	return slices.Contains(request.autoTools, autoToolSearch)
}

// autoToolUsed 判断交出的事件用上了这次发送自动加的工具（auto_used，7.3）：带查询或来源的来源事件（自动加了搜索或读网页），或代码执行片段（自动加了
// 代码执行）
func autoToolUsed(request GenerateRequest, event Event) bool {
	return autoToolUsedBy(request.autoTools, event)
}

// autoToolUsedBy 判断事件用上了 tools（自动加的工具）里的某一个（见 autoToolUsed）
func autoToolUsedBy(tools []string, event Event) bool {
	if len(tools) == 0 {
		return false
	}
	switch event.Kind {
	case EventGrounding:
		grounding := event.Grounding
		return grounding != nil && (len(grounding.WebSearchQueries) > 0 || len(grounding.Chunks) > 0) &&
			(slices.Contains(tools, autoToolSearch) || slices.Contains(tools, autoToolURL))
	case EventExecutableCode, EventCodeExecutionResult:
		return slices.Contains(tools, autoToolCode)
	}
	return false
}

// heldAutoUsed 判断续写状态里扣住、还没交出的内容（full- 之前各次 Generate 的正文与来源）用上了原请求自动打开的工具：接手的 Generate 从它起算
// auto_used（这些事件经 preload 放进扣住缓冲、不经 emitEvent），换不成号按 partial 交出时（GiveUp）据此补标志
func (state *ResumeState) heldAutoUsed() bool {
	return state != nil && slices.ContainsFunc(state.held, func(event Event) bool { return autoToolUsedBy(state.autoTools, event) })
}

// autoSearchOpened 判断本请求自动打开过谷歌搜索（提前开或兜底打开）：中断记录的请求标志有 auto_search 或 regen_search，或这次发送、每请求状态里
// 带着自动加的 google_search（没挂中断记录时）。“要求联网但没开工具”在这时不写；另外提前打开了读网页或代码执行时请求已带工具，noteAskSearchWithoutTools
// 的 requestNoTools 前提不成立、同样不写。管理页标签与 diag_truncation.sh 按这两条合起来的口径排除（docs/auto-tools.md 4.6）
func autoSearchOpened(ctx context.Context, source GenerateRequest, plan *autoToolPlan) bool {
	record := interruptRecordFrom(ctx)
	if record.hasFlag(flagAutoSearch) || record.hasFlag(autoRegenFlag(autoToolSearch)) || slices.Contains(source.autoTools, autoToolSearch) {
		return true
	}
	return plan != nil && slices.Contains(plan.state.fallbackTools(), autoToolSearch)
}

// searchHandled 判断这次尝试的搜索可能由自动打开内置工具接手：总条件成立、google_search 在可开集合里（不论这次是否已提前打开；fallback 模式同样算，
// 失败兜底可能接手）。这时抗截断范围内的“要求联网但没开工具”留到这次 Generate 结束再看本请求是否真的自动打开了搜索（autoSearchOpened，docs/auto-tools.md
// 4.6）；客户端声明过工具、结构化输出、历史有函数调用、拒绝记忆期内、已停用、模型不支持搜索等不会由自动工具接手搜索的请求照原样当场写
func (plan *autoToolPlan) searchHandled() bool {
	return plan != nil && plan.eligible && plan.opens(autoToolSearch)
}

// ---- 提前开的词表（docs/auto-tools.md 4.1–4.4，Go RE2 原文；附录 B 的探针逐条测过）----

// 类别名（只返回类别，不返回命中的文字；日志、标志、中断记录都只写类别名）
const (
	autoCategorySearch = "联网/搜索类词语"
	autoCategoryFresh  = "时效信息类词语"
	autoCategoryURL    = "网页链接"
	autoCategoryCode   = "运行代码/计算类词语"
)

// searchNounExclude 为排除后缀（S1、S1b、S3 共用，作为该式的第 3 组）：搜索引擎、搜索功能等名词，以及“查到/找了/搜过”等叙述
const searchNounExclude = `(引擎|算法|功能|框|栏|结果|接口|服务|优化|排名|技术|系统|模块|组件|api|API|课|费|速|到|了|过|不到)?`

var (
	// S1 联网动作：联网/上网/网上/网络上/互联网上/谷歌/百度/必应 + 搜/查/找/检索
	autoSearchAction = regexp.MustCompile(`(?i)(联网|上网|网上|网络上|互联网上?|谷歌|google|百度|必应|bing)\s*(搜索|搜一搜|搜一下|搜搜|搜下|搜|查一查|查一下|查查|查找|查询|查|检索|找一下|找找|找)` + searchNounExclude)
	// S1b 网络/在线只配强动词
	autoSearchOnline = regexp.MustCompile(`(网络|在线)\s*(搜索|搜一下|搜一搜|检索)` + searchNounExclude)
	// S1c 点名搜索引擎 + 一下
	autoSearchEngineOnce = regexp.MustCompile(`(?i)(谷歌|google|百度|必应|bing)\s*一下`)
	// S3 请求式搜索：只认“帮我/请/麻烦/替我/给我 + 搜索/检索”（单字“搜”有搜身、搜查、搜刮等实义，不收；“去搜”不收）
	autoSearchAsk = regexp.MustCompile(`(帮我|帮忙|请你?|麻烦你?|给我|替我)\s*(搜索|检索)` + searchNounExclude)
	// S4 带疑问的时效问题：时间词 + 不超过 6 个非标点字符（第 2 组）+ 时效名词，且第 2 组里有“有什么/有哪些/有啥/什么/哪些”，
	// 或名词后 6 个字符内有疑问词或问号（第 4 组）
	autoSearchFresh    = regexp.MustCompile(`(最新|今天|今日|明天|昨天|本周|这周|最近|近期|当前|目前|现在|实时)([^\s，。！？、,.!?;；:：]{0,6}?)(新闻|资讯|头条|热点|热搜|大事|天气|气温|股价|汇率|油价|金价|币价|比分|赛果|票房)([^\n，。！,.!]{0,6}?(怎么样|如何|多少|几度|是什么|是多少|有哪些|有什么|是啥|吗|呢|？|\?))?`)
	autoFreshAskBefore = regexp.MustCompile(`有什么|有哪些|有啥|什么|哪些`)
	// S5 明确的查找动作 + 时效名词：查一下/搜一下/搜索… + 8 个字符内的时间词 + 时效名词
	autoSearchLookupFresh = regexp.MustCompile(`(查一下|查查|查询|搜索|搜一下|搜搜|找一下)[^\s，。！？]{0,8}?(最新|今天|今日|最近|近期|当前|目前|现在|实时)[^\s，。！？]{0,6}?(新闻|资讯|头条|热点|热搜|大事|天气|气温|股价|汇率|油价|金价|币价|比分|赛果|票房)`)
	// E1 英文（整词）：search/look up + web/internet/online 一律算；check/browse + web/internet/online 只在后面紧接 for/about 或句末时算
	autoSearchEnglishAction = regexp.MustCompile(`(?i)\b(search|look\s+up)\s+(the\s+)?(web|internet|online)\b|\blook\s+(it|this|that)\s+up\s+online\b|\b(check|browse)\s+(the\s+)?(web|internet|online)\s*(for\b|about\b|[.!?]|$)`)
	// E2、E3 英文（整词）：时效新闻只认提问或要求的形式；天气、股价、汇率只认 what's/how's + 名词 + 时间词
	autoSearchEnglishFresh = regexp.MustCompile(`(?i)\b(what'?s|what\s+(is|are)|any|tell\s+me|give\s+me|show\s+me|find|get\s+me)\s+(the\s+)?(latest|today'?s|current|recent|breaking)\s+(news|headlines)\b|\b(what'?s|what\s+is|how'?s|how\s+is)\s+(the\s+)?(weather|forecast|temperature|stock\s+price|exchange\s+rate)\b[^.!?\n]{0,30}\b(today|now|tomorrow|this\s+week)\b`)
)

var (
	// autoURLPattern 为链接（遇中文标点与括号截止，末尾的 .,;:!? 另行去掉）
	autoURLPattern = regexp.MustCompile(`(?i)https?://[^\s<>"'()（）\[\]【】{}，。！？；、]+`)
	// autoURLAction 为阅读意图：动词，或“这篇/这个 + 文章/网页… + 讲了/说了/内容…”
	autoURLAction = regexp.MustCompile(`(?i)(打开|访问|看看|看一下|看下|读一下|读读|阅读|总结|概括|摘要|归纳|翻译|分析|解读|讲讲|说说|介绍一下)|(这篇|这个|该)(文章|网页|页面|帖子|博客|文档)?\s*(讲了|说了|写了|讲的|说的|主要|内容)|\b(open|visit|read|summari[sz]e|translate|analy[sz]e|explain|review|check\s+out|look\s+at|tl;?dr)\b`)
	// autoURLTrouble 为排障迹象：在问链接打不开或报错，不是要读内容
	autoURLTrouble = regexp.MustCompile(`(?i)(打不开|报错|错误|出错|失败|无法访问|访问不了|进不去|超时|挂了|\b[45]\d\d\b|\berror\b|\bbroken\b|\bdown\b|\btimeout\b|\bnot\s+working\b)`)
	// autoURLMediaExt 为图片、音视频扩展名（PDF 保留，读网页能读）
	autoURLMediaExt = regexp.MustCompile(`(?i)\.(png|jpe?g|gif|webp|bmp|svg|ico|avif|heic|mp3|wav|ogg|flac|m4a|mp4|mov|webm|mkv|avi)$`)
	// autoURLOneTimePath 为一次性用途的路径（子串匹配，宁可错杀）
	autoURLOneTimePath = regexp.MustCompile(`(?i)(reset|verify|verification|confirm|activate|activation|unsubscribe|magic|login|signin|sign-in|callback|oauth|password)`)
	// autoSensitiveScan 为敏感链接检查用的宽松提取式（4.3，第 13 节合并后整体复查第 7 条）：从 http(s):// 或 www. 起，到空白、尖括号或中文标点为止；ASCII 的
	// 圆括号、方括号、花括号与引号不截断（带签名的下载链接文件名里常有 (1)、查询参数里有 fields[]、IPv6 字面量带方括号）。与提前开的 autoURLPattern 分开：
	// 那个只决定“有没有可用的链接”，这里宁可多认，多认出的只会让读网页不打开
	autoSensitiveScan = regexp.MustCompile(`(?i)(?:https?://|\bwww\.)[^\s\p{Z}<>，。！？；：、（）【】「」『』《》“”‘’]+`)
	// autoSensitiveInnerStart 为宽松提取出的一段里另一个链接的起点（紧挨着的几个链接被取成一段时逐个检查）
	autoSensitiveInnerStart = regexp.MustCompile(`(?i)https?://|www\.`)
	// autoSensitiveUnescape 把 JSON 里转义的斜杠与参数分隔符还原（系统提示、预设里贴进来的 JSON 常写成 https:\/\/；Go 的 json.Marshal 默认把 & 写成 \u0026，
	// 合并后复查第二轮第 5 条），免得认不出链接或拆不开参数。只还原链接内部的分隔符（& = ? #），不还原 < > 等会让宽松提取式提前截断的字符
	autoSensitiveUnescape = strings.NewReplacer(`\/`, "/", `\u0026`, "&", `\U0026`, "&", `\u003d`, "=", `\u003D`, "=", `\u003f`, "?", `\u003F`, "?", `\u0023`, "#")
	// autoSensitiveKeyClean 为敏感键名比较前去掉的分隔符（accessToken、access-token、access_token、access.token 都按 accesstoken 比较）
	autoSensitiveKeyClean = strings.NewReplacer("-", "", "_", "", ".", "")
)

// autoSensitiveKeys 为凭据、令牌、签名与一次性用途的参数键（小写、去掉 - _ . 之后整键比较）；autoSensitiveKeySuffixes 为按后缀比较的写法（clientSecret、
// refreshToken、X-Goog-Signature、userPassword 等），autoSensitiveKeyPrefixes 为按前缀比较的写法（X-Amz-*、X-Goog-*）。宁可错杀
var (
	autoSensitiveKeys = map[string]bool{
		"token": true, "accesstoken": true, "idtoken": true, "refreshtoken": true, "authtoken": true, "oauthtoken": true, "privatetoken": true,
		"sessiontoken": true, "code": true, "key": true, "apikey": true, "accesskey": true, "accesskeyid": true, "secretkey": true, "privatekey": true,
		"authkey": true, "secret": true, "clientsecret": true, "sig": true, "signature": true, "hmac": true, "auth": true, "authorization": true,
		"session": true, "sessionid": true, "sid": true, "jsessionid": true, "phpsessid": true, "password": true, "passwd": true, "pwd": true,
		"pass": true, "otp": true, "ticket": true, "jwt": true, "credential": true, "credentials": true, "expires": true,
		// 一次性验证码（合并后复查第三轮第 1 条顺带补上；不按 code 后缀比较，否则 zipcode、countrycode 也算）
		"authcode": true, "authorizationcode": true, "verificationcode": true, "verifycode": true, "smscode": true, "otpcode": true,
		"mfacode": true, "passcode": true, "confirmationcode": true, "activationcode": true, "resetcode": true,
	}
	autoSensitiveKeySuffixes = []string{"token", "secret", "signature", "password", "passwd", "apikey", "sessid", "sessionid", "credential", "credentials"}
	autoSensitiveKeyPrefixes = []string{"xamz", "xgoog"}
)

// autoSensitiveKey 判断查询参数、片段参数或路径参数（;名=值）的键是凭据或一次性用途：键按 [ ] 拆成若干段（user[password]、data[access_token]、
// [token] 的下标同样查，合并后复查第二轮第 5 条；fields[]、fields[name] 不算），任一段改小写、去掉 - _ . 后按集合、后缀或前缀比较命中即算
func autoSensitiveKey(key string) bool {
	for _, segment := range strings.FieldsFunc(key, func(r rune) bool { return r == '[' || r == ']' }) {
		if autoSensitiveKeySegment(segment) {
			return true
		}
	}
	return false
}

// autoSensitiveKeySegment 判断键的一段（下标拆开之后）是凭据或一次性用途：改小写、去掉 - _ . 后按集合、后缀或前缀比较
func autoSensitiveKeySegment(key string) bool {
	key = autoSensitiveKeyClean.Replace(strings.ToLower(strings.TrimSpace(key)))
	if key == "" {
		return false
	}
	if autoSensitiveKeys[key] {
		return true
	}
	for _, suffix := range autoSensitiveKeySuffixes {
		if strings.HasSuffix(key, suffix) {
			return true
		}
	}
	for _, prefix := range autoSensitiveKeyPrefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// autoSensitiveParams 判断一段 名=值 参数（查询串、片段，或路径段里 ; 之后的部分）里有敏感键：& 与 ; 都当分隔符（url.Query() 会整对丢掉含 ; 的参数），
// 片段另把 ? 也当分隔符（fragment 为真：哈希路由 #/verify?code=123456 里 ? 之后才是参数）；键逐个解码（unescape 为对应的解码函数），解码出错一律按敏感处理
func autoSensitiveParams(raw string, unescape func(string) (string, error), fragment bool) bool {
	for _, pair := range strings.FieldsFunc(raw, func(r rune) bool { return r == '&' || r == ';' || fragment && r == '?' }) {
		key, _, _ := strings.Cut(pair, "=")
		decoded, err := unescape(key)
		if err != nil || autoSensitiveKey(decoded) {
			return true
		}
	}
	return false
}

var (
	// autoURLBlockedHosts 为读网页工具不读的主机（视频与 Workspace 文件，含子域）
	autoURLBlockedHosts = []string{"youtube.com", "youtu.be", "drive.google.com", "docs.google.com"}
)

var (
	// C1 运行代码（第 5 组为排除后缀：后面紧跟“时/报错/权限/会”等是在排障或提问，这一处不算）。宾语是“程序”时要求有明确的指代（这段、下面的、以下的、
	// 上面的、我的；不收可选的“这个”与没有指代的写法）：科幻、赛博设定的角色扮演里“AI，执行程序！”“他运行这个程序”是叙述（第 13 节合并后整体复查第 2 条）
	autoCodeRun        = regexp.MustCompile(`(?i)(运行|执行|跑一下|跑跑|跑下|跑一跑)\s*(一下)?\s*(这段|这个|下面的?|以下的?|上面的?|我的)?\s*(代码|脚本|python)(时|的时候|报错|出错|失败|权限|会|后|出现|一直|总是|很慢|太慢)?`)
	autoCodeRunProgram = regexp.MustCompile(`(运行|执行|跑一下|跑跑|跑下|跑一跑)\s*(一下)?\s*(这段|下面的?|以下的?|上面的?|我的)\s*(程序)(时|的时候|报错|出错|失败|权限|会|后|出现|一直|总是|很慢|太慢)?`)
	// C2 用代码算；C3 英文（宾语是 program 时同样要求明确的指代：following、below、above、my，不收 this、the——“Run the program, Jarvis.”是叙述）
	autoCodeUse = regexp.MustCompile(`(?i)(用|写)\s*(python|代码|程序)\s*(来|帮我)?\s*(算|计算|求|统计|画|绘制|模拟|验证)|\b(run|execute)\s+(this|the|my|(the\s+)?(following|below|above))\s+(code|script|snippet|python)\b|\b(run|execute)\s+(my|(the\s+)?(following|below|above))\s+program\b|\buse\s+(python|code)\s+to\b`)
	// 计算请求（第 2 组为排除后缀：计算机、计算器、计算量、计算力不算）
	autoCalcAsk = regexp.MustCompile(`(?i)(算一下|算算|计算一下|帮我算|帮我计算|精确计算|计算|求值|\bcalculate\b|\bcompute\b|\bevaluate\b)(机|器|量|力)?`)
	// 算式：二元运算两侧都要有数字，“-”与“%”不单独算（“第1-2章”“95%”“3000-3500”“2024-12-14”都不是算式）
	autoCalcExpr = regexp.MustCompile(`(?i)\d\s*(\*\*|[+*/×÷^])\s*\d|\d+(\.\d+)?\s*(次方|次幂|的阶乘|阶乘|开方|平方根|立方根)|\d+\s*(乘以|除以|加上|减去|\bmod\b)\s*\d|\d+\s*的\s*\d+\s*次(方|幂)|(sqrt|factorial|log)\s*\(?\s*\d`)
)

var (
	// autoFencedCode 为围栏代码块（``` 到下一个 ``` 或结尾），autoInlineCode 为行内代码
	autoFencedCode = regexp.MustCompile("(?s)```.*?(```|$)")
	autoInlineCode = regexp.MustCompile("`[^`\n]*`")
	// autoZeroWidth 去掉零宽字符（随机后缀就是零宽字符串，不能影响整词边界与链接识别）
	autoZeroWidth = strings.NewReplacer("\u200b", "", "\u200c", "", "\u200d", "", "\ufeff", "")
	// autoApostrophe 把排印撇号 ’ ‘ 换成 '（iOS 等输入法默认输入排印撇号，词表里的 what'?s、today'?s 只认直撇号；合并后复查第二轮第 3 条）
	autoApostrophe = strings.NewReplacer("\u2019", "'", "\u2018", "'")
)

// autoTriggerText 按 4.1 预处理提前开要看的文字：去掉零宽字符、排印撇号换成直撇号，去掉围栏代码块与行内代码（代码里的词与链接不算），超过 2000 个字符时
// 只看开头 500 与结尾 500 个字符
func autoTriggerText(text string) string {
	text = autoApostrophe.Replace(autoZeroWidth.Replace(text))
	text = autoFencedCode.ReplaceAllString(text, " ")
	text = autoInlineCode.ReplaceAllString(text, " ")
	return autoHeadTail(text)
}

// autoHeadTail 在文字超过 2000 个字符时只留开头 500 与结尾 500 个字符（贴进来的长文档、长角色卡里的词不算，指令通常在开头或结尾）
func autoHeadTail(text string) string {
	if utf8.RuneCountInString(text) <= 2000 {
		return text
	}
	runes := []rune(text)
	return string(runes[:500]) + "\n" + string(runes[len(runes)-500:])
}

// autoAnyMatch 判断 pattern 在 text 里有一处命中、且这一处的排除组（excluded，从 1 计；0 为没有）没有值
func autoAnyMatch(pattern *regexp.Regexp, text string, excluded int) bool {
	for _, match := range pattern.FindAllStringSubmatchIndex(text, -1) {
		if excluded > 0 && match[2*excluded] >= 0 {
			continue
		}
		return true
	}
	return false
}

// autoFreshMatch 判断 S4 有一处命中：第 2 组里有“有什么/有哪些”等，或第 4 组（名词后的疑问）有值
func autoFreshMatch(text string) bool {
	for _, match := range autoSearchFresh.FindAllStringSubmatchIndex(text, -1) {
		if match[8] >= 0 || autoFreshAskBefore.MatchString(text[match[4]:match[5]]) {
			return true
		}
	}
	return false
}

// autoSearchCategories 返回预处理后的文字命中的搜索类类别（4.2，按类别顺序）
func autoSearchCategories(text string) []string {
	var categories []string
	if autoAnyMatch(autoSearchAction, text, 3) || autoAnyMatch(autoSearchOnline, text, 3) || autoSearchEngineOnce.MatchString(text) ||
		autoAnyMatch(autoSearchAsk, text, 3) || autoSearchEnglishAction.MatchString(text) {
		categories = append(categories, autoCategorySearch)
	}
	if autoFreshMatch(text) || autoSearchLookupFresh.MatchString(text) || autoSearchEnglishFresh.MatchString(text) {
		categories = append(categories, autoCategoryFresh)
	}
	return categories
}

// autoSensitiveLink 判断链接带凭据或一次性参数（4.3 的敏感链接，宁可错杀）：带 userinfo 或解析失败；查询串、片段里有凭据类的键（& 与 ; 都当分隔符，
// 片段另按 ? 拆开，键解码出错按敏感）；路径段里 ;名=值 的键是凭据类（;jsessionid=）；或路径、片段（解码后与原样各查一次；片段是哈希路由 #/verify、
// #/oauth/callback 时同样是一次性用途）有一次性用途的字样。www. 开头、不带协议的按 http:// 解析
func autoSensitiveLink(raw string) bool {
	raw = strings.TrimRight(raw, ".,;:!?")
	if !strings.Contains(strings.ToLower(raw[:min(len(raw), 8)]), "://") {
		raw = "http://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil {
		return true
	}
	if autoSensitiveParams(parsed.RawQuery, url.QueryUnescape, false) || autoSensitiveParams(parsed.EscapedFragment(), url.QueryUnescape, true) {
		return true
	}
	for _, segment := range strings.Split(parsed.EscapedPath(), "/") {
		if _, params, ok := strings.Cut(segment, ";"); ok && autoSensitiveParams(params, url.PathUnescape, false) {
			return true
		}
	}
	for _, part := range []string{parsed.Path, parsed.EscapedPath(), parsed.Fragment, parsed.EscapedFragment()} {
		if autoURLOneTimePath.MatchString(part) {
			return true
		}
	}
	return false
}

// autoAnySensitive 判断文字里出现了敏感链接（代码块里的也算，模型同样看得到），宁可错杀，分两遍取链接：
//   - 去掉零宽字符、还原 JSON 转义后按宽松提取式 autoSensitiveScan 取：不借用提前开的 autoURLPattern 的截断规则，它遇 ASCII 括号、方括号、引号就截断，截断
//     之后的 access_token 等就看不到了。宽松提取式会把紧挨着的几个链接取成一段（紧凑 JSON 数组 ["…?x=1","…?token=…"]、相邻的 Markdown 链接 [a](…)[b](…)、
//     逗号连写），后面链接的键、路径都落进第一个链接某个参数的值里：段内每个 http(s):// 或 www. 起点各取一次子串分别检查（第 13 节合并后复查第三轮第 1 条；
//     查询值里嵌着的跳转链接 ?next=https://… 同样单独检查）
//   - 再按提前开的 autoURLPattern 在只去掉零宽字符的原文上取一遍（与改动前的取法相同），保证不比原先少认
func autoAnySensitive(text string) bool {
	text = autoZeroWidth.Replace(text)
	for _, raw := range autoSensitiveScan.FindAllString(autoSensitiveUnescape.Replace(text), -1) {
		for {
			if autoSensitiveLink(raw) {
				return true
			}
			next := autoSensitiveInnerStart.FindStringIndex(raw[1:])
			if next == nil {
				break
			}
			raw = raw[1+next[0]:]
		}
	}
	for _, raw := range autoURLPattern.FindAllString(text, -1) {
		if autoSensitiveLink(raw) {
			return true
		}
	}
	return false
}

// requestHasSensitiveLink 判断整个请求（系统提示与全部消息的文字 part）里有敏感链接：出现时既不提前开、也不兜底开 url_context（条件表第 9 条）
func requestHasSensitiveLink(request GenerateRequest) bool {
	if autoAnySensitive(request.System) {
		return true
	}
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			if part.Text != "" && autoAnySensitive(part.Text) {
				return true
			}
		}
	}
	return false
}

// autoUsableURL 判断 text 里从 start 起的链接 raw 是提前开读网页可用的链接：不是 Markdown 图片、不是敏感链接，主机不是本机、内网、不带点的主机名、
// 视频与 Workspace 文件，路径不以图片、音视频扩展名结尾
func autoUsableURL(raw string, text string, start int) bool {
	if start >= 2 && strings.HasSuffix(text[:start], "](") {
		open := strings.LastIndex(text[:start], "![")
		closing := strings.LastIndex(text[:start], "]")
		if open >= 0 && open < closing {
			return false
		}
	}
	raw = strings.TrimRight(raw, ".,;:!?")
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || autoSensitiveLink(raw) {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".lan") || !strings.Contains(host, ".") && net.ParseIP(host) == nil {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsLinkLocalUnicast()) {
		return false
	}
	for _, blocked := range autoURLBlockedHosts {
		if host == blocked || strings.HasSuffix(host, "."+blocked) {
			return false
		}
	}
	return !autoURLMediaExt.MatchString(parsed.Path)
}

// autoURLHit 判断预处理后的文字要求读某个链接（4.3）：有可用链接（同一条消息里有敏感链接时整条不算）、去掉链接后没有排障迹象，且有阅读意图或只发了链接
func autoURLHit(text string) bool {
	if autoAnySensitive(text) {
		return false
	}
	found := false
	for _, match := range autoURLPattern.FindAllStringIndex(text, -1) {
		if autoUsableURL(text[match[0]:match[1]], text, match[0]) {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	rest := autoURLPattern.ReplaceAllString(text, " ")
	if autoURLTrouble.MatchString(rest) {
		return false
	}
	if autoURLAction.MatchString(rest) {
		return true
	}
	bare := strings.TrimFunc(autoURLPattern.ReplaceAllString(text, ""), func(r rune) bool {
		return strings.ContainsRune(" \t\r\n,，.。:：;；!！?？", r)
	})
	return bare == ""
}

// autoCodeHit 判断预处理后的文字要求运行代码或带算式的计算（4.4）
func autoCodeHit(text string) bool {
	return autoAnyMatch(autoCodeRun, text, 5) || autoAnyMatch(autoCodeRunProgram, text, 5) || autoCodeUse.MatchString(text) ||
		autoAnyMatch(autoCalcAsk, text, 2) && autoCalcExpr.MatchString(text)
}

// autoTriggerHit 为提前开的词表在一个工具上的命中：tool 为工具名，categories 为依据的类别名（不含命中的文字）
type autoTriggerHit struct {
	tool       string
	categories []string
}

// autoTriggers 返回最后一条用户消息（lastUserText，不含思考）命中的提前开词表（按工具的固定顺序），只有类别名
func autoTriggers(text string) []autoTriggerHit {
	text = autoTriggerText(text)
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var hits []autoTriggerHit
	if categories := autoSearchCategories(text); len(categories) > 0 {
		hits = append(hits, autoTriggerHit{tool: autoToolSearch, categories: categories})
	}
	if autoURLHit(text) {
		hits = append(hits, autoTriggerHit{tool: autoToolURL, categories: []string{autoCategoryURL}})
	}
	if autoCodeHit(text) {
		hits = append(hits, autoTriggerHit{tool: autoToolCode, categories: []string{autoCategoryCode}})
	}
	return hits
}

// ---- 扣住思考的提示词表（docs/auto-tools.md 4.8，Go RE2 原文）----

// autoCategoryHoldHint 为扣住思考的提示词表的类别名（只返回类别，不返回命中的文字）
const autoCategoryHoldHint = "查资料类字眼"

var (
	// H1 搜索与联网动作（单字“查”有检查、调查、查看等实义，不收；单字“搜”收，但搜查、搜刮、搜身、搜肠刮肚、搜寻、搜罗、搜集是角色扮演里的叙述，不算）。
	// 英文只收短语：search the web/online/internet、look it up、web search 等（裸的 search、look up、browse、online、web、internet 在角色扮演叙述里
	// 太常见：“I search the room”“I look up at her”“spider web”，第 13 节合并后整体复查第 1 条）。带请求语气的 can/could/would/will you、please + search for、
	// look up（后面不是 at：“Could you look up at me?”是叙述）同样算（合并后复查第二轮第 3 条：“Please search for …”“Could you look up …”）。
	// 单独的“上网”“网上”“互联网”不收（“*在网上看到一个帖子*”“我在网上找了很久”是叙述；“网上查查”“上网搜一下”由 H0 的 S1 命中），后面 4 个字符内
	// 跟着看看、看一下、有没有、有什么、有哪些时算（“上网看看最近有什么新电影”“网上有没有这个手机的评价”，合并后复查第二轮第 9 条）
	autoHoldSearch = regexp.MustCompile(`(?i)(搜([^查刮身肠寻罗集]|$)|检索|帮我查|联网|(上网|网上|互联网上?)[^。！？\n]{0,4}?(看看|看一下|有没有|有什么|有哪些)|谷歌|百度|必应|\bgoogle\b|\bbing\b|\bsearch\s+(the\s+)?(web|internet|online)\b|\bsearch\s+(it|this|that)\s+up\b|\b(look|check)\s+(it|this|that)\s+up\b|\blook\s+up\s+(online|on\s+the\s+(web|internet))\b|\bweb\s+search\b|\bgo\s+online\s+to\s+(search|check|find|look)\b|\b((can|could|would|will)\s+you|please)\s+(please\s+)?(search\s+for|look\s+up\s+([^a\s]|a\s|a[^t\s]|at\S)))`)
	// H1b “查一下”等前面不是检、调、审、排、核、盘、复、普、抽（“检查一下”“调查”不算）
	autoHoldLookup = regexp.MustCompile(`(?:^|[^检调审排核盘复普抽])(查一下|查一查|查查|查询|查找)`)
	// H2 时效信息：中文信息名词单独出现即算；英文只收短语（latest news、weather today、what's/what is/how's/how is the weather、stock price、exchange rate
	// 等，裸的 news、weather、price(s)、score(s) 在角色扮演叙述里太常见）
	autoHoldFresh = regexp.MustCompile(`(?i)(新闻|资讯|头条|热搜|热点|快讯|天气|气温|预报|股价|股市|汇率|油价|金价|币价|行情|报价|价格|多少钱|比分|赛果|赛程|票房|\b(latest|today'?s|current|recent|breaking|live)\s+(news|headlines?|weather|forecast|prices?|scores?|stock\s+prices?|exchange\s+rates?)\b|\b(news|headlines|weather|forecast|prices?|scores?)\s+(today|tonight|right\s+now|this\s+(week|morning|evening))\b|\bweather\s+forecast\b|\bstock\s+(prices?|market)\b|\bexchange\s+rates?\b|\bwhat'?s\s+(the\s+)?(news|weather|forecast)\b|\b(what\s+is|how'?s|how\s+is)\s+the\s+(news|weather|forecast)\b)`)
	// H2b 时间词只在后面 8 个字符内跟这些名词时算；“情况”只跟在最新、最近、近期之后时算（“俄乌战争最新情况”是时效查询，“现在的情况”“目前的情况”在
	// 角色扮演里太常见，不收）
	autoHoldFreshTopic = regexp.MustCompile(`(最新|最近|近期|今天|今日|昨天|明天|本周|这周|今年|现在|目前|当前|实时)[^。！？\n]{0,8}?(消息|动态|进展|版本|发布|政策|数据|排名)|(最新|最近|近期)[^。！？\n]{0,8}?情况`)
	// H3 链接
	autoHoldLink = regexp.MustCompile(`(?i)(https?://|\bwww\.)`)
	// H4 代码与计算：中文收“代码”“计算”（计算机、计算器不算）与求值、问输出的说法，裸的“运行”“执行”“脚本”“程序”不收（“执行任务”“请严格执行”“运行这个
	// 程序”多是叙述或预设）；英文只收 python、calculate、compute 与 run this code、the following script、source code 等短语（裸的 run、execute、code、
	// script 太常见：“I run my fingers”“dress code”）。裸算式（3/4、35/100 这类状态栏数字）不单独算，须伴随“算一下”“计算”“calculate”等请求词（与 4.4 相同）
	autoHoldCode = regexp.MustCompile(`(?i)(代码|计算([^机器]|$)|算一下|算算|求值|输出(什么|是什么|结果)|运行结果|执行结果|\x60{3}|\bpython\b|\bcalculate\b|\bcompute\b|\b(run|execute|debug|fix|test)\s+(this|the|my|following|below|above)\s+(code|script|snippet)\b|\b(this|following|below|above)\s+(code|script|snippet)\b|\bsource\s+code\b|\bcode\s+(snippet|block)\b)`)
)

// autoHoldHints 返回最后一条用户消息（lastUserText，不含思考）命中的扣住思考提示词表（4.8，宁多勿漏），只有类别名：提前开的三类词表任一命中（H0，
// 按 4.1 的预处理）即算；其余各式只做 4.1 预处理的第 1、3 步（去零宽字符、排印撇号换成直撇号；超过 2000 字只看首尾各 500 字），代码块与行内代码保留，围栏代码块本身就算
// 命中。这个表不打开任何工具，只决定流式请求扣不扣思考（非流式不看它，一律扣）
func autoHoldHints(text string) []string {
	if len(autoTriggers(text)) > 0 {
		return []string{autoCategoryHoldHint}
	}
	text = autoHeadTail(autoApostrophe.Replace(autoZeroWidth.Replace(text)))
	if strings.TrimSpace(text) == "" {
		return nil
	}
	for _, pattern := range []*regexp.Regexp{autoHoldSearch, autoHoldLookup, autoHoldFresh, autoHoldFreshTopic, autoHoldLink, autoHoldCode} {
		if pattern.MatchString(text) {
			return []string{autoCategoryHoldHint}
		}
	}
	return nil
}

// ---- 失败兜底的信号与取名（docs/auto-tools.md 5.1、5.2）----

// builtinCallPattern 匹配结束说明里第一处 `call:名字{`（call: 与名字之间不许有空白，免得把 "function call: call:x{" 里的第一个 call: 当成名字）
// 或 `print(名字(`
var builtinCallPattern = regexp.MustCompile(`(?:(?:^|[^A-Za-z0-9_])call:|print\(\s*)([A-Za-z_][A-Za-z0-9_]*(?:[.:][A-Za-z_][A-Za-z0-9_]*)*)\s*[({]`)

// builtinCallName 返回结束说明里被调用的名字（新写法 call:名字{…} 与旧写法 print(名字(…)，只取标识符，不取参数），没有时为空串。不改 finishCallName：
// 它只认旧写法，改了会让 off 时的中断记录与工具说明判断变样（docs/auto-tools.md 11.R10）
func builtinCallName(message string) string {
	match := builtinCallPattern.FindStringSubmatch(message)
	if match == nil {
		return ""
	}
	return match[1]
}

// builtinWholeNames 为按整名映射到内置工具的写法，builtinHeadNames 为按头名（第一个 . 或 : 之前的部分）映射的写法（5.2 的表；推测的写法按 regen_*、
// want_* 与 L3/L4 日志里的名字补表）
var (
	builtinWholeNames = map[string]string{
		"search": autoToolSearch, "web_search": autoToolSearch, "google:search": autoToolSearch, "google.search": autoToolSearch,
	}
	builtinHeadNames = map[string]string{
		"google_search": autoToolSearch, "concise_search": autoToolSearch,
		"url_context": autoToolURL, "browse": autoToolURL,
		"code_execution": autoToolCode, "python": autoToolCode, "tool_code": autoToolCode, "code_interpreter": autoToolCode,
	}
)

// builtinToolFor 返回被调用的名字对应的内置工具（google_search、url_context、code_execution）：转小写、去掉 default_api. 或 default_api: 前缀，先查整名表，
// 再取第一个 . 或 : 之前的部分查头名表；查不到返回空串（不兜底，照原有规则）
func builtinToolFor(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.TrimPrefix(strings.TrimPrefix(name, "default_api."), "default_api:")
	if tool, ok := builtinWholeNames[name]; ok {
		return tool
	}
	head := name
	if index := strings.IndexAny(name, ".:"); index >= 0 {
		head = name[:index]
	}
	return builtinHeadNames[head]
}

// autoSignal 为“模型想调某个内置工具”的信号（5.1）：tool 为工具，sign 为日志里的迹象写法（只有类别、工具名与标识符，不含参数与上游说明原文），
// toolClass 为算作想调工具的迹象（中断记录的同因类别，抗截断范围内才生效）。已提交时 sequence 为占用的重新生成序号（从 1 计）
type autoSignal struct {
	tool      string
	sign      string
	toolClass bool
	sequence  int
}

// autoExcludedFinish 判断这次发送的结束不兜底（docs/auto-tools.md 5.1 第 1 条）：hintExcludedFinish 的几种，加上上游拦截类结束原因（交出前照上游如实结束，
// 不因它打开内置工具重来）
func autoExcludedFinish(finish *Event) bool {
	return hintExcludedFinish(finish) || finish != nil && finish.FinishReason != "" && blockedFinish(finish.FinishReason)
}

// autoSignalFor 按这次发送的结果求兜底信号（5.1）：先排除——结束事件属于 autoExcludedFinish（读不出的结束原因、策略提示帧、malformed_response、
// 上游拦截类结束原因与判定表第 16a 行）、以错误结束（断流、流尾 5xx 等）、excluded 为真（抗截断范围第一轮钩子另有的三条，由续写循环传入；普通请求与 legacy 恒为假）
// 时没有信号；其余按优先级取第一个：幽灵函数调用（名字映射到内置工具）、代码执行片段（这次发送没开代码执行）、包裹轮里的调用（工具包裹的 full-：幽灵调用
// 由 wrapRound.unpack 吞掉、结束说明在到达 Generate 之前被改写，名字记在 wrapLast.builtin）、工具类结束原因且结束说明里取出的名字映射到内置工具。sent 为这次
// 发送已带的自动工具：幽灵调用与结束说明的工具已在其中时照样返回（调用方按“本请求已打开过”处理），代码执行片段在已开代码执行时是工具正常用上，不算
func autoSignalFor(finish *Event, output *generatedOutputParts, wrapLast wrapRoundInfo, err error, excluded bool, sent []string) autoSignal {
	if excluded || err != nil || autoExcludedFinish(finish) {
		return autoSignal{}
	}
	if output != nil {
		for _, part := range output.visible {
			if part.FunctionCall == nil {
				continue
			}
			if tool := builtinToolFor(part.FunctionCall.Name); tool != "" {
				return autoSignal{tool: tool, sign: "幽灵函数调用 " + recordName(part.FunctionCall.Name), toolClass: true}
			}
		}
		if !slices.Contains(sent, autoToolCode) && slices.ContainsFunc(output.visible, func(part Part) bool {
			return part.ExecutableCode != nil || part.CodeExecutionResult != nil
		}) {
			return autoSignal{tool: autoToolCode, sign: "代码执行片段", toolClass: true}
		}
	}
	if wrapLast.builtin != "" {
		// 包裹轮里的调用（第 3 项）
		return autoSignal{tool: wrapLast.builtin, sign: "包裹轮里的调用 " + wrapLast.builtinName, toolClass: true}
	}
	if finish == nil || !toolFinishReason(finish.FinishReason) {
		// 结束原因为 other、unspecified 等时不按结束说明取名（由原有规则处理）
		return autoSignal{}
	}
	name := builtinCallName(finish.FinishMessage)
	if tool := builtinToolFor(name); tool != "" {
		return autoSignal{tool: tool, sign: "结束原因 " + finish.FinishReason + "，结束说明里的调用 " + recordName(name), toolClass: true}
	}
	return autoSignal{}
}

// ---- 上游因自动工具报错时的退路与停用（docs/auto-tools.md 5.8）----

// autoErrorKind 为带自动工具、还没交出任何内容的发送遇到上游错误时的处理
type autoErrorKind int

const (
	// autoErrorUnrelated 为与自动工具无关的错误（带额度指标、不含 search/grounding 的模型额度 429，过载策略认出的过载，401、403，原生续写被拒的 400，
	// 输入超过上限（400 与 429 都算），官网停用 Build 生成（PROXY_GENERATION_DISABLED，400），不是上游 HTTP 错误等）：照原规则，不停用
	autoErrorUnrelated autoErrorKind = iota
	// autoErrorRejected 为情形一：HTTP 400（发送阶段或流尾），去掉自动工具同账号原样重发一次
	autoErrorRejected
	// autoErrorSearchQuota 为情形二：能认出是搜索额度的 429（这次发送带 google_search），不交给 app 层、不冷却账号，去掉自动工具同账号原样重发一次
	autoErrorSearchQuota
	// autoErrorUnclear 为情形三：分不清原因的 429（裸限流、只靠文案判出的额度 429、这次发送不带搜索时的搜索额度 429）与过载策略认不出的 5xx：照原规则冷却、
	// 换号，但本请求停用自动工具
	autoErrorUnclear
)

// autoUpstreamError 把带自动工具的发送遇到的错误分成 5.8 的三种情形，返回情形与上游状态码。sent 为这次发送的自动工具（搜索额度 429 只在带 google_search
// 时算），prefillTail 为这次发送以模型轮结尾（原生续写被拒的 400 照原规则改回补用户消息，不当成工具被拒）。PrefillRetryError（原生续写被拒、本账号不能
// 马上重发）照原规则交给 app 层换号。在按状态码分情形之前先排除两类与工具无关、各有规则的错误：输入超过上限（上游有时按 400 INVALID_ARGUMENT、有时按
// 429 返回，见 input_limit.go；模型的输入上限不会因去掉几个工具声明而放得下，按情形一重发只会多发一次、误写 L7）与官网停用 Build 生成（400，见
// build_pause.go；生成服务随后改走 Playground，停用自动工具会让那次尝试既不提前开也不兜底）
func autoUpstreamError(err error, sent []string, prefillTail bool) (autoErrorKind, int) {
	var retry *PrefillRetryError
	var rpcError *RPCError
	if err == nil || errors.As(err, &retry) || !errors.As(err, &rpcError) || InputTokenLimitError(rpcError) || rpcError.buildGenerationDisabled() {
		return autoErrorUnrelated, 0
	}
	status := rpcError.StatusCode
	switch {
	case status == http.StatusBadRequest:
		if prefillTail && prefillRejectedError(err) {
			return autoErrorUnrelated, status
		}
		return autoErrorRejected, status
	case status == http.StatusTooManyRequests:
		if searchQuotaError(err) {
			if slices.Contains(sent, autoToolSearch) {
				return autoErrorSearchQuota, status
			}
			return autoErrorUnclear, status
		}
		if strings.TrimSpace(rpcError.Metadata["quota_metric"]) != "" || strings.TrimSpace(rpcError.Metadata["quota_id"]) != "" {
			// 带额度指标的模型级、项目级额度：不带工具也会一样
			return autoErrorUnrelated, status
		}
		return autoErrorUnclear, status
	case status >= http.StatusInternalServerError && status <= 599:
		if ModelOverloadFailure(err) {
			// 模型过载（协议错误码 14）照过载的规则
			return autoErrorUnrelated, status
		}
		return autoErrorUnclear, status
	}
	return autoErrorUnrelated, status
}

// autoErrorResendNext 为流尾错误走情形一、二的退路时中断记录日志行的“下一步”（与原生续写被拒的“改回补用户消息重发”同一写法）
const autoErrorResendNext = "去掉自动工具重发"

// autoErrorRetry 为情形一、二去掉自动工具、在同账号原样重发的那一次：kind 为情形，tools 为去掉的自动工具，retryDelay 为搜索额度 429 上游给的重试时间。
// 那次发送解码结束、没有再报同类错误时记下拒绝记忆（L8）
type autoErrorRetry struct {
	kind       autoErrorKind
	tools      []string
	retryDelay time.Duration
}

// withoutAutoTools 去掉请求里本服务自动加的工具（5.8；客户端自己的工具不动——按条件表，带自动工具的请求客户端本来就没声明工具），没有自动工具时原样返回
func withoutAutoTools(request GenerateRequest) GenerateRequest {
	if len(request.autoTools) == 0 {
		return request
	}
	var kept []string
	for _, tool := range request.Tools.Google {
		if !slices.Contains(request.autoTools, tool) {
			kept = append(kept, tool)
		}
	}
	request.Tools.Google = kept
	request.autoTools = nil
	return request
}
