package app

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 生成请求的上下文（generateContext）把原来整条请求一个 REQUEST_TIMEOUT 拆成三段：
//   - 首事件前总期限 = REQUEST_TIMEOUT：从 startGenerate 建立上下文算起，排队、选号、冷启动、文件复制、附件上传、WAA proof、
//     等首个上游事件与首事件前的换号重试都计入；到期时 Err() 为 context.DeadlineExceeded，对外 504、换号规则与原来相同；
//   - 收到首个非错误上游事件、转发之前 generateWithRetry 调用 beginStreaming：期限在原对象上延长到总时长上限，
//     之前派生的上下文（本次尝试、上游连接、响应体）随之延长，不需要逐个通知；
//   - 首事件后空闲期限 = REQUEST_TIMEOUT：由 forwardEvents 的看门狗判断，到期调用 expire；
//   - 总时长上限 = max(generateMaxDuration, REQUEST_TIMEOUT)：从建立上下文算起；long- 自动续写每开始一轮从此刻重新计算，
//     整段不超过总时长上限的 longOutputDurationFactor 倍（见 renewTotal）。long- 自动续写登记了这一轮的结束函数（第二轮起
//     beginLongRound、第一轮 beginFirstRound）时，首事件后空闲期限与总时长上限（含绝对总时长上限）到期只结束这一轮（结束原因为
//     aistudio.RoundDeadlineError：空闲期限断点续写，总时长上限保留已输出的内容按 max_tokens 体面结束），longRoundGrace 后整个请求
//     仍没有结束时才按期限到期结束。
//   - 扣住上游事件（holdUpstream）：工具约束要求必须调用时生成服务把上游已经返回的正文、思考扣住到调用出现（见 aistudio/tool_guard.go），
//     full- 请求扣住整篇回复直到写完（见 aistudio/full_output.go），app 层收不到首事件，但上游正在输出。这时仍在首事件前（换号、首事件
//     判定不变），只是退出首事件前的固定期限：期限（Deadline）改为总时长上限，上游连续 REQUEST_TIMEOUT 既没有网络字节也没有新的发送
//     （同一尝试内的重新生成，touchHold）时按扣住期间空闲到期；long- 续写的各轮照常重新计算总时长上限（只带 full- 时不重新计算，见
//     beginFullRound），登记的这一轮结束函数同样生效（full- 请求的第一轮也是：扣住期间到期只结束这一轮，按判定表体面结束或断点续写，
//     不丢扣住的内容；还没得到可见正文时按原规则结束整个请求，见 expireHeldRound；自动打开内置工具的观察器扣住思考的 long- 第一轮同样只结束
//     这一轮，扣住的思考先放出、按判定表断点续写，与 off 时思考已交出的结果相同）。扣住的尝试没有交出首事件就结束（换号再试）时
//     退出扣住（endHold），首事件前期限恢复，扣住的时间不计入（期限顺延扣住的时长，不超过总时长上限）。
//   - 正文开始后的上游静默（upstreamQuietLimit = 90 秒，第 5 步，docs/anti-truncation.md 3.13）：long-、full- 请求在本请求第一个可见正文之后
//     上游连续 90 秒没有活动（与空闲期限同一来源：网络字节、事件、新的发送）时只结束当前这一轮（aistudio.RoundDeadlineError{Stage: quiet}），
//     生成服务断点续写；只有思考时不算，仍按 REQUEST_TIMEOUT。首事件后由 forwardEvents 从第一个正文事件起检查（见 quietTimeout）；full- 扣住期间
//     从生成服务通知“扣住缓冲里有了第一个可见正文”（markHeldContent）起在扣住分支里检查。只结束登记了结束函数的这一轮，不结束整个请求
//     （没有登记、这一轮已结束过一次时照旧按空闲期限）；阈值不短于空闲期限时不另查。普通请求不计时；Build 单次调用的各轮整段生成完才一次返回、
//     生成期间没有任何上游字节，同样不计时（见 setUnaryRounds）
//
// 三种期限到期时 Err() 都是 context.DeadlineExceeded 本身（不包装），deadlineCause 给出是哪一段；
// 父上下文取消、管理端取消、生成服务停止时为父上下文的错误或 context.Canceled。三段期限都在创建时取值，热更新只影响新请求。
//
// 实现 AfterFunc(func()) func() bool：标准库的 WithCancel、WithCancelCause、context.AfterFunc 直接登记在这里，不起 goroutine
// （context.propagateCancel 的 afterFuncer 分支）。done 通道是自己的，不能复用内部标准 cancelCtx 的通道：否则标准库会把子上下文
// 直接挂到那个 cancelCtx 上，到期时子上下文拿到的是它的取消错误（Canceled），对外变成 503。
//
// 注意：首事件前 Deadline() 返回首事件前期限。不要在首事件前把 Deadline() 快照成绝对时间，用在首事件后仍在使用的连接或计时器上；
// 首事件前派生的 WithTimeout/WithDeadline 若期限晚于当时的首事件前期限，标准库直接返回 WithCancel（不带自己的计时器），
// 延长后它跟着延长、不再有自己的期限。现有的这类派生都在首事件前同步结束

// generateMaxDuration 为生成请求总时长上限的默认值：从建立请求上下文算起，含排队、冷启动、首事件前的换号与整段输出。
// 正常的长回复不受它影响，它只防上游以极低速率一直输出（空闲期限截不断）时请求长期占着账号与 Worker。
// 暂不做成配置项：需要更长时调大 REQUEST_TIMEOUT，总上限随之变大
const generateMaxDuration = time.Hour

// generateMaxDurationFor 返回 REQUEST_TIMEOUT 为 requestTimeout 时生成请求的总时长上限（不短于首事件前期限）。
// Worker 层“进行中的请求最长持续多久”的估计（排空超时、后台关闭失败 Worker 的上限）同样按它；账号上有 long- 自动续写的租约时
// 按 longOutputMaxDurationFor
func generateMaxDurationFor(requestTimeout time.Duration) time.Duration {
	return max(generateMaxDuration, requestTimeout)
}

// longOutputDurationFactor 为 long- 自动续写的绝对总时长上限相对总时长上限的倍数：续写每开始一轮从此刻重新计算总时长上限，
// 但从建立请求上下文算起不超过总时长上限的这个倍数（默认 6 小时）。按官网续写约 100 万 token、每秒几十到一百多 token 估计，
// 多数长输出在这之内写完；没有这个上限时一个请求最多 64 轮、每轮各 1 小时，可以持续几十小时，排空与后台关闭等不到它结束
const longOutputDurationFactor = 6

// upstreamQuietLimit 为正文开始后上游静默的阈值（docs/anti-truncation.md 3.13，所有者第 18 条：90 秒，代码常量，不做成配置）：long-、full- 请求
// 有了第一个可见正文之后上游连续这么久没有任何活动（网络字节、事件）就只结束这一轮、断点续写（包裹轮里 final 参数生成期间没有正文事件，
// 所以按上游活动计，不按正文事件计）。不短于首事件后空闲期限（REQUEST_TIMEOUT 调小时）时不另查，按空闲期限
const upstreamQuietLimit = 90 * time.Second

// longRoundGrace 为 long- 自动续写第二轮起总时长上限到期、只结束当前这一轮之后，等整个请求体面结束（交出扣住的正文、用量与
// max_tokens 结束）的时间：过后仍没有结束时按总时长上限到期结束整个请求
const longRoundGrace = 30 * time.Second

// longOutputMaxDurationFor 返回 REQUEST_TIMEOUT 为 requestTimeout 时 long- 自动续写请求最长持续的时间：绝对总时长上限加上
// 到期后体面结束的等待（longRoundGrace）
func longOutputMaxDurationFor(requestTimeout time.Duration) time.Duration {
	return generateMaxDurationFor(requestTimeout)*longOutputDurationFactor + longRoundGrace
}

// serviceDeadlineStage 为本服务自己的哪一段期限到期
type serviceDeadlineStage uint8

const (
	serviceDeadlineStart serviceDeadlineStage = iota + 1 // 首事件前总期限
	serviceDeadlineIdle                                  // 首事件后空闲期限
	serviceDeadlineTotal                                 // 总时长上限
)

// label 为写进进度日志的阶段名
func (stage serviceDeadlineStage) label() string {
	switch stage {
	case serviceDeadlineStart:
		return "首事件前"
	case serviceDeadlineIdle:
		return "首事件后空闲"
	default:
		return "总时长上限"
	}
}

// serviceDeadlineError 为本服务自己的期限到期（不是上游的“协议错误码 4”，也不是上游断流 “stream closed before finish”）：
// 只解包为 context.DeadlineExceeded（或包装的、本身满足 DeadlineExceeded 的等待错误），对外仍是 504 官方文案、状态记 failed，
// 首事件前照常按超时处理、不换号。首事件前期限在两次尝试之间的等待中到期时例外（见 prior）：解包为上一次尝试的错误，对外照旧按它返回。
// 错误链里绝不能有 context.Canceled：statusFromError、访问日志与 finalRequestState 都先判断取消
type serviceDeadlineError struct {
	stage   serviceDeadlineStage
	limit   time.Duration
	elapsed time.Duration // 从建立请求上下文到期限到期
	// reasoning、content 为首事件后已输出的推理与正文事件数
	reasoning, content int
	// where 为首事件前到期时本次尝试停在哪一步（见 startCutStage），不在尝试中时为空
	where string
	// inner 为首事件前到期时原来的错误（带等待原因的 ctx 错误，如“排队 … 后请求超时（最后原因=…）”）；只在它满足
	// DeadlineExceeded 且不含 context.Canceled 时保留
	inner error
	// prior 为首事件前期限在两次尝试之间的等待（换号退避、限流换号前等待）中到期时上一次尝试的错误（见 betweenAttemptsDeadlineError）：
	// 原文写在前缀之后；不含 context.Canceled 时同时是错误链的下一环，对外的状态码与文案、Retry-After、MODEL_FALLBACKS 的判断都与
	// 原来一样按它（协议错误码 4 与超时类仍是 504 官方原句，上游 503、429 照旧是 503、429，其他 5xx（如 500 INTERNAL）与断流
	// 照旧是 500，见 api 包的 upstreamPublicError）。含 context.Canceled 时（上一次的尝试被取消）错误链只到 context.DeadlineExceeded，
	// 与原来 startDeadlineError 的处理一致，请求状态不会记成 cancelled
	prior error
	// held 为期限在生成服务扣住上游事件期间到期（还没有交出首事件，见 holdUpstream）：stage 为空闲或总时长上限；full 为扣住的是 full- 请求的
	// 一次性交付（不是等工具调用），auto 为扣住的是自动打开内置工具的观察器扣住的思考（同样不是等工具调用），都只改写进文本的说法
	held bool
	full bool
	auto bool
	// reply 为扣住的是非流式请求到本次生成结束的输出（aistudio/reply_hold.go），只改写进文本的说法
	reply bool
	// heldFor 为首事件前期限到期时此前扣住上游事件的累计时长（不计入首事件前期限，见 endHold）
	heldFor time.Duration
}

func (e *serviceDeadlineError) Error() string {
	if e.prior != nil {
		return e.head() + ": " + e.prior.Error()
	}
	return e.head() + ": " + e.Unwrap().Error()
}

// head 为错误文本里原错误之前的部分：哪一段期限、多长，首事件前期限到期时停在哪一步（扣住期间到期时文本已写明，不另写）
func (e *serviceDeadlineError) head() string {
	var head string
	switch {
	case e.held && e.full && e.stage == serviceDeadlineIdle:
		head = fmt.Sprintf("本服务扣住期间空闲期限 %s 到期（full- 一次性交付扣住输出，上游没有动静）", e.limit)
	case e.held && e.full:
		head = fmt.Sprintf("本服务总时长上限 %s 到期（full- 一次性交付扣住输出）", e.limit)
	case e.held && e.reply && e.stage == serviceDeadlineIdle:
		head = fmt.Sprintf("本服务扣住期间空闲期限 %s 到期（非流式请求扣住输出到本次生成结束，上游没有动静）", e.limit)
	case e.held && e.reply:
		head = fmt.Sprintf("本服务总时长上限 %s 到期（非流式请求扣住输出到本次生成结束）", e.limit)
	case e.held && e.auto && e.stage == serviceDeadlineIdle:
		head = fmt.Sprintf("本服务扣住期间空闲期限 %s 到期（自动打开内置工具扣住思考，上游没有动静）", e.limit)
	case e.held && e.auto:
		head = fmt.Sprintf("本服务总时长上限 %s 到期（自动打开内置工具扣住思考）", e.limit)
	case e.held && e.stage == serviceDeadlineIdle:
		head = fmt.Sprintf("本服务扣住期间空闲期限 %s 到期（生成服务扣住上游事件等待工具调用，上游没有动静）", e.limit)
	case e.held:
		head = fmt.Sprintf("本服务总时长上限 %s 到期（生成服务扣住上游事件等待工具调用）", e.limit)
	case e.stage == serviceDeadlineStart:
		head = fmt.Sprintf("本服务首事件前期限 %s 到期", e.limit)
		if e.heldFor > 0 {
			head += fmt.Sprintf("（扣住上游事件的 %s 不计入）", e.heldFor.Round(time.Millisecond))
		}
		if e.where != "" {
			head += "（停在 " + e.where + "）"
		}
	case e.stage == serviceDeadlineIdle:
		head = fmt.Sprintf("本服务首事件后空闲期限 %s 到期（已输出 推理=%d 正文=%d）", e.limit, e.reasoning, e.content)
	default:
		head = fmt.Sprintf("本服务总时长上限 %s 到期（已输出 推理=%d 正文=%d）", e.limit, e.reasoning, e.content)
	}
	return head
}

func (e *serviceDeadlineError) Unwrap() error {
	if e.inner != nil {
		return e.inner
	}
	if e.prior != nil && !errors.Is(e.prior, context.Canceled) {
		return e.prior
	}
	return context.DeadlineExceeded
}

// label 为写进进度日志的阶段名：扣住上游事件期间到期时另标出
func (e *serviceDeadlineError) label() string {
	if !e.held {
		return e.stage.label()
	}
	if e.stage == serviceDeadlineIdle {
		return "扣住期间空闲"
	}
	return "扣住期间总时长上限"
}

// beforeFirstEvent 判断期限在交出首事件之前到期：首事件前期限，或扣住上游事件期间的空闲、总时长上限
func (e *serviceDeadlineError) beforeFirstEvent() bool {
	return e != nil && (e.stage == serviceDeadlineStart || e.held)
}

// withOutput 返回带已输出事件数的副本
func (e *serviceDeadlineError) withOutput(reasoning, content int) *serviceDeadlineError {
	cut := *e
	cut.reasoning, cut.content = reasoning, content
	return &cut
}

type generateStage uint8

const (
	generateStarting  generateStage = iota // 首事件前：期限为 REQUEST_TIMEOUT
	generateStreaming                      // 首事件后：期限为总时长上限，空闲由 forwardEvents 的看门狗判断
)

type generateContextKey struct{}

type generateAfterFunc struct{ f func() }

// generateContext 为一次生成请求的上下文（见文件开头说明）。可变字段只在 mu 内读写；done 只在 finishLocked 里关闭一次；
// parent、startedAt 与三个期限构造后不再改变。锁顺序固定为“子上下文的锁 → mu”：标准库 propagateCancel 持有子上下文的锁调用
// AfterFunc，这里持有 mu 时从不调用子上下文（结束时的收尾都在锁外执行）
type generateContext struct {
	parent      context.Context
	done        chan struct{}
	startedAt   time.Time
	startLimit  time.Duration // 首事件前总期限（创建时的 REQUEST_TIMEOUT）
	idleLimit   time.Duration // 首事件后空闲期限（同一个值）
	maxDuration time.Duration // 总时长上限（不小于 startLimit）
	longLimit   time.Duration // long- 自动续写的绝对总时长上限（maxDuration × longOutputDurationFactor，见 renewTotal）

	mu         sync.Mutex
	stage      generateStage
	deadline   time.Time
	totalLimit time.Duration // 首事件后当前期限对应的上限（总时长上限，或 renewTotal 截到绝对总时长上限时的 longLimit），写进到期原因
	timer      *time.Timer
	timerGen   uint64 // 计时器代数：延长、结束时加一，旧计时器的回调作废
	err        error
	cause      *serviceDeadlineError
	funcs      map[*generateAfterFunc]struct{} // 结束时置 nil
	stopParent func() bool
	// longRound 为 long-、full- 自动续写当前这一轮的结束函数（第二轮起见 beginLongRound、beginFullRound，第一轮见 beginFirstRound，没有时为 nil）；
	// longRoundFired 为已经为这一轮调用过（之后到期按原规则结束整个请求）；longRoundFirst 为登记的是第一轮（或 beginLegacyLongRound 登记的后续轮，
	// 而工具约束扣着、还没交出任何事件：与第一轮一样没有已写内容可保留）
	longRound      func(error)
	longRoundFired bool
	longRoundFirst bool
	// fullOutput 为 full- 请求（生成服务扣住整篇回复，见 setFullOutput）：扣住期间到期时第一轮登记的结束函数同样调用（只结束这一轮，按判定表
	// 体面结束或断点续写，不丢扣住的内容；autoTools 同样）；heldRoundCause 为第一轮在扣住期间被这样结束时的期限原因：这一轮还没得到可见正文
	// （自动打开内置工具时为什么都没交出）、生成服务把结束原样交回时按它结束整个请求（与原规则相同，见 expireHeldRound），开始新的一轮或交出首事件
	// 时清掉
	fullOutput     bool
	heldRoundCause *serviceDeadlineError
	// autoTools 为这次运行里生成服务扣住上游事件只可能来自自动打开内置工具的观察器（见 setAutoToolsHold、autoToolsHolding）：扣住期间到期时错误
	// 文本据此换掉“等待工具调用”的说法；long- 第一轮扣住期间到期时与 full- 一样只结束这一轮（扣住的思考先放出、断点续写，与 off 相同）
	autoTools bool
	// replyHold 为这次尝试已收到 EventReplyHeld（生成服务的非流式交出前扣住了某次发送的第一个事件，见 aistudio/reply_hold.go、setReplyHold）：
	// 尝试开始时清零、收到提示时置真，只改扣住期间期限到期时错误文本的说法
	replyHold bool
	// held 为首事件前生成服务扣住了上游已经返回的事件（见 holdUpstream）：期限（deadline）为总时长上限，计时器按上游活动判空闲；
	// heldSince 为这次扣住的开始时刻，heldProgress 为最近一次新的发送（扣住开始、同一尝试内重新生成，见 touchHold），
	// heldQuiet 返回上游从 progress 起连续没有活动的时间（本次尝试的网络字节，long- 两轮之间暂停计时）；
	// heldFor 为此前各次扣住的累计时长（退出扣住后不计入首事件前期限）
	held         bool
	heldSince    time.Time
	heldProgress time.Time
	heldQuiet    func(now, progress time.Time) time.Duration
	heldFor      time.Duration
	// serviceStopped 为结束这个请求的是生成服务停止或重启（见 stopService）：Err() 照旧是 context.Canceled，换号循环、取消诊断不变，
	// 只在请求的最终出口经 endedRequestError 换成 serviceStoppedError
	serviceStopped bool
	// quietLimit 为正文开始后上游静默的阈值（创建时为 upstreamQuietLimit，包内测试经 setQuietLimit 调小）；roundsSeen 为本请求登记过续写各轮的
	// 结束函数（long-、full- 请求，见 beginFirstRound：forwardEvents 据此决定是否计静默，普通请求不计）；heldContent 为本次尝试的 full- 扣住缓冲里
	// 已有第一个可见正文（见 markHeldContent）：扣住期间另按 quietLimit 判断，只扣住了思考时仍按空闲期限；unaryRounds 为本次尝试的续写各轮都经单次调用
	// （Build 只限付费权益的模型，见 aistudio.ContinuationProgress.Unary，每次尝试的第一轮开始解码时设置）：每一轮整段生成完才一次返回、生成期间没有
	// 任何上游字节，不按静默判断（quietTimeout 为 0、heldQuietRoundLocked 为假），仍按空闲期限
	quietLimit  time.Duration
	roundsSeen  bool
	heldContent bool
	unaryRounds bool
}

var _ context.Context = (*generateContext)(nil)

// newGenerateContext 建立生成请求的上下文：首事件前期限与首事件后空闲期限为 requestTimeout，总时长上限为 maxDuration
// （不小于 requestTimeout），都从 startedAt 算起；父上下文结束时随之结束
func newGenerateContext(parent context.Context, startedAt time.Time, requestTimeout, maxDuration time.Duration) *generateContext {
	maxDuration = max(maxDuration, requestTimeout)
	c := &generateContext{
		parent: parent, done: make(chan struct{}), startedAt: startedAt,
		startLimit: requestTimeout, idleLimit: requestTimeout, maxDuration: maxDuration,
		longLimit: maxDuration * longOutputDurationFactor, totalLimit: maxDuration,
		funcs: make(map[*generateAfterFunc]struct{}), quietLimit: upstreamQuietLimit,
	}
	c.mu.Lock()
	c.armLocked(startedAt.Add(requestTimeout))
	// 父上下文已结束时 context.AfterFunc 在新 goroutine 里调用 finish，不会在这里持锁重入
	c.stopParent = context.AfterFunc(parent, func() { c.finish(parent.Err(), nil) })
	c.mu.Unlock()
	if err := parent.Err(); err != nil {
		c.finish(err, nil)
	}
	return c
}

// Deadline 返回当前期限：首事件前为首事件前期限（扣住上游事件期间为总时长上限，见 holdUpstream），首事件后为总时长上限；
// 父上下文的期限更早时按父上下文
func (c *generateContext) Deadline() (time.Time, bool) {
	c.mu.Lock()
	deadline := c.deadline
	c.mu.Unlock()
	if parentDeadline, ok := c.parent.Deadline(); ok && parentDeadline.Before(deadline) {
		return parentDeadline, true
	}
	return deadline, true
}

func (c *generateContext) Done() <-chan struct{} {
	return c.done
}

// Err 只可能是 nil、context.DeadlineExceeded、context.Canceled 或父上下文的错误本身（不包装）
func (c *generateContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *generateContext) Value(key any) any {
	if _, ok := key.(generateContextKey); ok {
		return c
	}
	return c.parent.Value(key)
}

// AfterFunc 登记结束时调用的 f（标准库 context.propagateCancel 与 context.AfterFunc 经它登记子上下文，不起 goroutine）；
// 返回的 stop 在 f 还没被调用时取消登记并返回 true
func (c *generateContext) AfterFunc(f func()) func() bool {
	c.mu.Lock()
	if c.funcs == nil {
		c.mu.Unlock()
		// 已结束：不能同步调用 f。propagateCancel 持有子上下文的锁调用这里，f 又要取这把锁（取消子上下文），同步调用会死锁
		go f()
		return func() bool { return false }
	}
	entry := &generateAfterFunc{f: f}
	c.funcs[entry] = struct{}{}
	c.mu.Unlock()
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		if _, ok := c.funcs[entry]; !ok {
			return false
		}
		delete(c.funcs, entry)
		return true
	}
}

// cancel 以 context.Canceled 结束（管理端取消、降级判定拒绝、转发结束；生成服务停止用 stopService）
func (c *generateContext) cancel() {
	c.finish(context.Canceled, nil)
}

// stopService 为生成服务停止或重启时结束请求：与 cancel 一样以 context.Canceled 结束，另记下是服务停止结束的（stoppedByService）。
// 已经因为别的原因结束（客户端先断开、期限先到期、管理端先取消）时什么都不做，那些请求照旧按原来的原因结束。父上下文的结束经
// context.AfterFunc 在新 goroutine 里才传到这里（见 newGenerateContext）：父上下文已经结束、回调还没执行时按父上下文的原因结束，
// 不记成服务停止（客户端先断开的请求仍按 499 取消，不按 503 service_stopped）
func (c *generateContext) stopService() {
	// 在 mu 外读父上下文（与 newGenerateContext 登记的回调相同），不在持有 mu 时取父上下文的锁
	if err := c.parent.Err(); err != nil {
		c.finish(err, nil)
		return
	}
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return
	}
	c.serviceStopped = true
	after := c.finishLocked(context.Canceled, nil)
	c.mu.Unlock()
	after()
}

// stoppedByService 判断请求是不是被生成服务停止或重启结束的（见 stopService）；nil 安全
func (c *generateContext) stoppedByService() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.serviceStopped
}

// finish 以 err 结束，cause 为本服务期限到期时是哪一段（其他原因为 nil）；已结束时什么都不做并返回 false
func (c *generateContext) finish(err error, cause *serviceDeadlineError) bool {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return false
	}
	after := c.finishLocked(err, cause)
	c.mu.Unlock()
	after()
	return true
}

// finishLocked 在 mu 内记下结束原因、停止计时器、关闭 done，返回要在锁外执行的收尾（解除父上下文的登记、调用登记的 f）
func (c *generateContext) finishLocked(err error, cause *serviceDeadlineError) func() {
	c.err = err
	c.cause = cause
	c.timerGen++
	if c.timer != nil {
		c.timer.Stop()
	}
	funcs := c.funcs
	c.funcs = nil
	stopParent := c.stopParent
	c.stopParent = nil
	close(c.done)
	return func() {
		if stopParent != nil {
			stopParent()
		}
		for entry := range funcs {
			entry.f()
		}
	}
}

// armLocked 把期限设为 deadline 并重设计时器；旧计时器的回调因代数改变而作废
func (c *generateContext) armLocked(deadline time.Time) {
	c.deadline = deadline
	c.armTimerLocked(deadline)
}

// armTimerLocked 只重设计时器（到 at 时检查期限），不改期限
func (c *generateContext) armTimerLocked(at time.Time) {
	c.timerGen++
	gen := c.timerGen
	if c.timer != nil {
		c.timer.Stop()
	}
	c.timer = time.AfterFunc(time.Until(at), func() { c.deadlineReached(gen) })
}

// heldQuietLocked 返回扣住期间上游从最近一次新的发送起连续没有活动的时间
func (c *generateContext) heldQuietLocked(now time.Time) time.Duration {
	if c.heldQuiet != nil {
		return c.heldQuiet(now, c.heldProgress)
	}
	return now.Sub(c.heldProgress)
}

// armHeldLocked 扣住期间重设计时器：到空闲期限（按上游实际活动算出的剩余；扣住缓冲里已有第一个可见正文、这一轮可以只结束时为上游静默阈值，
// 见 heldQuietRoundLocked）与总时长上限中较早的一个时检查
func (c *generateContext) armHeldLocked(now time.Time) {
	limit := c.idleLimit
	if _, ok := c.heldQuietRoundLocked(); ok {
		limit = c.quietLimit
	}
	at := c.deadline
	if idleAt := now.Add(max(limit-c.heldQuietLocked(now), 0)); idleAt.Before(at) {
		at = idleAt
	}
	c.armTimerLocked(at)
}

// heldQuietRoundLocked 返回扣住期间按上游静默阈值只结束这一轮所用的结束函数（第 5 步）：full- 扣住缓冲里已有第一个可见正文（markHeldContent）、
// 各轮不是单次调用（unaryRounds）、阈值短于空闲期限、登记了这一轮的结束函数且这一轮还没被结束过（第一轮只在 full- 请求时，与扣住期间的空闲期限
// 相同）时 ok 为真。调用方持有 mu
func (c *generateContext) heldQuietRoundLocked() (func(error), bool) {
	if !c.heldContent || c.unaryRounds || c.quietLimit <= 0 || c.quietLimit >= c.idleLimit || c.longRound == nil || c.longRoundFired ||
		c.longRoundFirst && !c.fullOutput {
		return nil, false
	}
	return c.longRound, true
}

// deadlineReached 为第 gen 代计时器到时：首事件前为首事件前期限到期（扣住上游事件期间为空闲或总时长上限，见 holdUpstream），
// 首事件后为总时长上限到期
func (c *generateContext) deadlineReached(gen uint64) {
	c.mu.Lock()
	if c.err != nil || gen != c.timerGen {
		c.mu.Unlock()
		return
	}
	now := time.Now()
	cause := &serviceDeadlineError{stage: serviceDeadlineStart, limit: c.startLimit, elapsed: now.Sub(c.startedAt), heldFor: c.heldFor}
	if c.stage == generateStarting && c.held {
		// 扣住上游事件期间：上游仍有活动时只把检查推后；空闲或到总时长上限时到期
		cause.held, cause.heldFor, cause.full, cause.auto, cause.reply = true, 0, c.fullOutput, c.autoTools, c.replyHold
		if now.Before(c.deadline) {
			quiet := c.heldQuietLocked(now)
			if interrupt, ok := c.heldQuietRoundLocked(); ok && quiet >= c.quietLimit {
				// 扣住缓冲里已有第一个可见正文之后上游静默满阈值（第 5 步）：只结束这一轮，生成服务断点续写（判定表第 13 行）；之后仍没有结束时照
				// 空闲期限按原规则处理（这一轮已结束过一次）
				c.longRoundFired = true
				c.heldProgress = now
				c.armHeldLocked(now)
				limit := c.quietLimit
				c.mu.Unlock()
				interrupt(&aistudio.RoundDeadlineError{Stage: aistudio.RoundDeadlineQuiet, Reason: upstreamQuietReason(limit)})
				return
			}
			if quiet < c.idleLimit {
				c.armHeldLocked(now)
				c.mu.Unlock()
				return
			}
			cause.stage, cause.limit = serviceDeadlineIdle, c.idleLimit
		} else {
			cause.stage, cause.limit = serviceDeadlineTotal, c.totalLimit
		}
		if interrupt := c.longRound; interrupt != nil && !c.longRoundFired && (!c.longRoundFirst || c.fullOutput || c.autoTools) {
			// long- 自动续写第二轮起、full- 请求的第一轮起：只结束当前这一轮（与首事件后相同），之后仍没有结束时再按原规则结束整个请求。
			// full- 第一轮还没得到可见正文时生成服务把结束原样交回，由 expireHeldRound 按原规则结束整个请求。自动打开内置工具的观察器扣住思考的
			// long- 第一轮（autoTools）同样只结束这一轮：off 时思考已经交出、同样的停顿只结束第一轮并断点续写，这里续写循环的钩子以错误结束、没有
			// 兜底信号，先把扣住的思考按原顺序放出（交出首事件时 beginStreaming 清掉 heldRoundCause），之后的判定与 off 相同（docs/auto-tools.md 5.3
			// “不兜底时与原来的差别只有交给 app 层的时刻”）；什么都没扣住（兜底重新生成之后的那次发送在任何事件之前停住）时生成服务把结束原样交回，
			// 同样由 expireHeldRound 按原规则结束整个请求（对外 504，与改动前相同）。其他请求的第一轮在扣住期间（工具约束要求必须调用）还没交出任何
			// 事件，按原规则结束整个请求（与普通请求相同；抗截断关闭的 long- 与按官网分段的请求后续各轮同样，见 beginLegacyLongRound）
			if c.longRoundFirst {
				held := *cause
				c.heldRoundCause = &held
			}
			c.longRoundFired = true
			if cause.stage == serviceDeadlineTotal {
				c.deadline = now.Add(longRoundGrace)
			}
			c.heldProgress = now
			c.armHeldLocked(now)
			stage := c.roundDeadlineStageLocked(cause.stage)
			c.mu.Unlock()
			interrupt(&aistudio.RoundDeadlineError{Stage: stage, Reason: cause.head()})
			return
		}
		after := c.finishLocked(context.DeadlineExceeded, cause)
		c.mu.Unlock()
		after()
		return
	}
	if c.stage == generateStreaming {
		cause.stage, cause.limit = serviceDeadlineTotal, c.totalLimit
		if interrupt := c.longRound; interrupt != nil && !c.longRoundFired {
			// long- 自动续写（第一轮起）：只结束当前这一轮，保留内容体面结束；longRoundGrace 后仍没有结束时再按总时长上限结束整个请求
			c.longRoundFired = true
			c.armLocked(time.Now().Add(longRoundGrace))
			stage := c.roundDeadlineStageLocked(serviceDeadlineTotal)
			c.mu.Unlock()
			interrupt(&aistudio.RoundDeadlineError{Stage: stage, Reason: fmt.Sprintf("本服务总时长上限 %s 到期", cause.limit)})
			return
		}
	}
	after := c.finishLocked(context.DeadlineExceeded, cause)
	c.mu.Unlock()
	after()
}

// roundDeadlineStageLocked 把本服务的期限阶段换成结束续写这一轮的阶段（不比对文字）：空闲为 idle；总时长上限为 total，当前上限已截到
// long- 的绝对总时长上限（renewTotal）时为 ceiling。调用方持有 mu
func (c *generateContext) roundDeadlineStageLocked(stage serviceDeadlineStage) aistudio.RoundDeadlineStage {
	switch {
	case stage == serviceDeadlineIdle:
		return aistudio.RoundDeadlineIdle
	case c.totalLimit == c.longLimit && c.longLimit != c.maxDuration:
		return aistudio.RoundDeadlineCeiling
	}
	return aistudio.RoundDeadlineTotal
}

// beginStreaming 在收到首个非错误上游事件、转发之前调用：切到首事件后，期限延长到总时长上限。与首事件前期限到期在同一把锁内互斥：
// 已经结束（期限到期或被取消）时返回 false，这个首事件不能再转发。nil（测试直接传普通 context）返回 true
func (c *generateContext) beginStreaming() bool {
	if c == nil {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return false
	}
	if c.stage == generateStarting {
		c.stage = generateStreaming
		c.heldRoundCause, c.heldContent = nil, false
		if c.held {
			// 扣住上游事件之后交出首事件：期限已是总时长上限（long- 续写的各轮可能已重新计算过），照用
			c.held, c.heldQuiet = false, nil
			c.armLocked(c.deadline)
		} else {
			c.armLocked(c.startedAt.Add(c.maxDuration))
		}
	}
	return true
}

// holdUpstream 在生成服务扣住上游已经返回的事件时调用（app 层经 firstEventDeadline.PauseFirstEvent，见 aistudio/tool_guard.go）：
// 仍在首事件前，但退出首事件前的固定期限，期限改为总时长上限，上游连续一个 REQUEST_TIMEOUT 没有活动（quiet 返回从 progress 起
// 连续没有活动的时间）时按扣住期间空闲到期。同一尝试内再次扣住（重新生成之后）只刷新空闲计时。首事件后、已结束或为 nil 时
// 不做任何事并返回 false
func (c *generateContext) holdUpstream(quiet func(now, progress time.Time) time.Duration) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil || c.stage != generateStarting {
		return false
	}
	now := time.Now()
	if !c.held {
		// 新的一次扣住：扣住缓冲里还没有可见正文（上一次尝试残留的标记不算，见 markHeldContent）
		c.held, c.heldSince, c.heldContent = true, now, false
		c.deadline, c.totalLimit = c.startedAt.Add(c.maxDuration), c.maxDuration
	}
	c.heldQuiet, c.heldProgress = quiet, now
	c.armHeldLocked(now)
	return true
}

// touchHold 在扣住上游事件的尝试内重新发送时调用（重新生成、续写回退的重发，见 firstEventDeadline.RestartFirstEvent）：
// 空闲计时从此刻重新计（准备 WAA proof、等响应头与首个字节合计仍受 REQUEST_TIMEOUT 约束）。没有扣住或为 nil 时不做任何事
func (c *generateContext) touchHold() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil || c.stage != generateStarting || !c.held {
		return
	}
	c.heldProgress = time.Now()
}

// endHold 在扣住过上游事件的尝试没有交出首事件就结束时调用（以错误结束、换号再试）：退出扣住，首事件前期限恢复并顺延扣住的时长
// （扣住期间上游在正常输出，不算等首事件的时间），不超过总时长上限；已到时立即按首事件前期限到期。没有扣住或为 nil 时不做任何事
func (c *generateContext) endHold() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil || c.stage != generateStarting || !c.held {
		return
	}
	c.heldFor += time.Since(c.heldSince)
	c.held, c.heldQuiet, c.heldRoundCause, c.heldContent = false, nil, nil, false
	c.totalLimit = c.maxDuration
	deadline := c.startedAt.Add(c.startLimit + c.heldFor)
	if ceiling := c.startedAt.Add(c.maxDuration); deadline.After(ceiling) {
		deadline = ceiling
	}
	c.armLocked(deadline)
}

// resumeSwitchWait 在 full- 扣住期间某一轮因账号失败交出续写状态、回到换号循环时调用（救援换号，第 7 步，docs/anti-truncation.md 3.12；在 endHold
// 之后）：换号等待（选号、排队、冷启动与新账号的第一次发送）期间不算之前的等待——到此为止的时间都不计入首事件前期限，从此刻起重新给一个完整的
// 首事件前期限（REQUEST_TIMEOUT），不超过总时长上限。新账号的尝试一开始就扣住（续写状态里的已写内容先放进扣住缓冲），之后照扣住期间的规则按上游
// 活动判空闲、登记续写这一轮的结束函数。首事件后、扣住中、已结束或为 nil 时不做任何事
func (c *generateContext) resumeSwitchWait() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil || c.stage != generateStarting || c.held {
		return
	}
	if elapsed := time.Since(c.startedAt); elapsed > c.heldFor {
		c.heldFor = elapsed
	}
	deadline := c.startedAt.Add(c.startLimit + c.heldFor)
	if ceiling := c.startedAt.Add(c.maxDuration); deadline.After(ceiling) {
		deadline = ceiling
	}
	c.armLocked(deadline)
}

// relayIdleWatch 为 long- 救援换号的续写运行在新账号交出首个事件之前的空闲看守（见 watchRelayIdle）
type relayIdleWatch struct {
	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
	// expired 为第二次到期（这一轮已结束过一次、或没有登记这一轮）时结束这次尝试的错误
	expired error
}

// watchRelayIdle 在 long- 救援换号的续写运行取得新租约后调用（第 7 步，docs/anti-truncation.md 3.12.2 long- 部分）：续写运行在首事件之后，没有首事件前
// 期限，转发的空闲与静默计时也要等新账号的首个事件交出才开始，这一段由它按同样的规则看守。quiet 为这次尝试的上游活动（upstreamActivity.quietFor）：
// 调用方先暂停计时（activity.pause()，换号等待——等号池准入——不算空闲），新账号这一轮开始发送时恢复（续写进度 ContinuationSending）。本请求早已有
// 正文，按正文开始后的上游静默阈值查（quietTimeout，第 5 步；不查静默时按首事件后空闲期限），到期只结束登记的这一轮（新账号的第 0 轮照常登记结束函数，
// beginFirstRound；原因 RoundDeadlineError，续写循环按判定表断点续写），从此刻再过一个阈值仍没有首个事件（或没有登记这一轮）时以本服务的期限错误结束
// 这次尝试（cancel），stop 返回这个错误。新账号交出首个事件或这次尝试结束时调用 stop。为 nil 或没有空闲期限时返回 nil（nil 的方法都是空操作）
func (c *generateContext) watchRelayIdle(quiet func(now, progress time.Time) time.Duration, cancel context.CancelCauseFunc) *relayIdleWatch {
	if c == nil || c.idleLimit <= 0 || quiet == nil {
		return nil
	}
	watch := &relayIdleWatch{}
	progress := time.Now()
	limitNow := func() (time.Duration, aistudio.RoundDeadlineStage) {
		if limit := c.quietTimeout(); limit > 0 {
			return limit, aistudio.RoundDeadlineQuiet
		}
		return c.idleLimit, aistudio.RoundDeadlineIdle
	}
	var check func()
	check = func() {
		watch.mu.Lock()
		if watch.stopped {
			watch.mu.Unlock()
			return
		}
		now := time.Now()
		limit, stage := limitNow()
		if remaining := limit - quiet(now, progress); remaining > 0 {
			watch.timer.Reset(remaining)
			watch.mu.Unlock()
			return
		}
		reason := fmt.Sprintf("本服务首事件后空闲期限 %s 到期", limit)
		if stage == aistudio.RoundDeadlineQuiet {
			reason = upstreamQuietReason(limit)
		}
		if c.interruptLongRound(&aistudio.RoundDeadlineError{Stage: stage, Reason: reason}) {
			// 只结束了这一轮（续写循环接着发下一轮）：从此刻再过一个阈值复查
			progress = now
			watch.timer.Reset(limit)
			watch.mu.Unlock()
			return
		}
		watch.stopped = true
		watch.expired = fmt.Errorf("%s（救援换号的新账号还没交出首个事件）: %w", reason, context.DeadlineExceeded)
		err := watch.expired
		watch.mu.Unlock()
		cancel(err)
	}
	watch.mu.Lock()
	limit, _ := limitNow()
	watch.timer = time.AfterFunc(limit, check)
	watch.mu.Unlock()
	return watch
}

// stop 停止看守（新账号交出首个事件或这次尝试结束），返回到期时结束这次尝试的错误（没有到期时为 nil）。nil 安全
func (watch *relayIdleWatch) stop() error {
	if watch == nil {
		return nil
	}
	watch.mu.Lock()
	defer watch.mu.Unlock()
	watch.stopped = true
	watch.timer.Stop()
	return watch.expired
}

// renewTotal 在 long- 自动续写开始新一轮时调用（见 long_output.go）：首事件后的总时长上限从此刻重新计算（照上游每轮重新计时的做法），
// 多轮续写的长输出不会被按整段计算的总时长上限截断；每一轮仍受总时长上限约束，整段从建立上下文算起不超过绝对总时长上限
// （longLimit，到期按总时长上限截断，原因里的期限为它）。首事件前、已结束或为 nil 时不做任何事并返回 false
func (c *generateContext) renewTotal() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.renewTotalLocked()
}

// renewTotalLocked 为 renewTotal 在 mu 内的部分；扣住上游事件期间（见 holdUpstream）同样重新计算总时长上限
func (c *generateContext) renewTotalLocked() bool {
	held := c.stage == generateStarting && c.held
	if c.err != nil || c.stage != generateStreaming && !held {
		return false
	}
	now := time.Now()
	deadline, limit := now.Add(c.maxDuration), c.maxDuration
	if ceiling := c.startedAt.Add(c.longLimit); deadline.After(ceiling) {
		deadline, limit = ceiling, c.longLimit
	}
	c.totalLimit = limit
	if held {
		c.deadline = deadline
		c.armHeldLocked(now)
		return true
	}
	c.armLocked(deadline)
	return true
}

// beginLongRound 在 long- 自动续写决定发下一轮（第二轮起）时调用（见 long_output.go）：登记这一轮的结束函数 interrupt（之后本服务的
// 首事件后空闲期限（interruptLongRound）与总时长上限、绝对总时长上限到期时只结束这一轮），首事件后再从此刻重新计算总时长上限
// （同 renewTotal，等号池准入的时间不占下一轮的总时长）。第一轮很短时解码可能先于转发首个事件就决定续写：这时还在首事件前，
// 只登记、不改期限（转发首个事件时 beginStreaming 照常设总时长上限），之后的期限到期同样只结束这一轮。
// 返回离绝对总时长上限的剩余时间；已结束或为 nil 时不做任何事，ok 为假
func (c *generateContext) beginLongRound(interrupt func(error)) (remaining time.Duration, ok bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return 0, false
	}
	// 先登记再重设计时器（同一把锁内）：已过绝对总时长上限时计时器立即到时，到时的回调看得到这一轮的登记，只结束这一轮
	c.longRound, c.longRoundFired, c.longRoundFirst, c.heldRoundCause = interrupt, false, false, nil
	c.roundsSeen = c.roundsSeen || interrupt != nil
	c.renewTotalLocked()
	return time.Until(c.startedAt.Add(c.longLimit)), true
}

// beginLegacyLongRound 为抗截断关闭的 long- 请求（按抗截断之前的规则续写，见 aistudio/legacy_long.go）决定发下一轮（第二轮起）时调用，代替
// beginLongRound：同样登记这一轮的结束函数并从此刻重新计算总时长上限，但不记“登记过续写各轮”（quietTimeout 为 0：不按正文开始后上游静默结束
// 这一轮，与那时相同，只按首事件后空闲期限与总时长上限）。必须调用工具、扣着的内容还没交出时期限到期按原规则结束整个请求（对外 504，与第一轮
// 相同）：扣着的内容不交出，只结束这一轮会变成“没有调用要求的工具”。返回离绝对总时长上限的剩余时间；已结束或为 nil 时不做任何事，ok 为假
func (c *generateContext) beginLegacyLongRound(interrupt func(error)) (remaining time.Duration, ok bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return 0, false
	}
	// 还没交出首个事件时按第一轮登记（见 longRoundFirst；这时可能还没扣住：前一段只有不返回的思考）。观察器扣着思考的（autoTools）到期照旧只结束这一轮
	undelivered := c.stage == generateStarting
	c.longRound, c.longRoundFired, c.longRoundFirst, c.heldRoundCause = interrupt, false, undelivered, nil
	c.renewTotalLocked()
	return time.Until(c.startedAt.Add(c.longLimit)), true
}

// beginFullRound 在只带 full- 的请求决定发下一轮（第二轮起）时调用（见 long_output.go，代替 beginLongRound）：只登记这一轮的结束函数，
// 不重新计算总时长上限（整个请求以第一轮开始时算出的总时长上限为准，docs/anti-truncation.md 3.7.5、3.13）。返回离总时长上限
// （startedAt+maxDuration）的剩余时间；已结束或为 nil 时不做任何事，ok 为假
func (c *generateContext) beginFullRound(interrupt func(error)) (remaining time.Duration, ok bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return 0, false
	}
	c.longRound, c.longRoundFired, c.longRoundFirst, c.heldRoundCause = interrupt, false, false, nil
	c.roundsSeen = c.roundsSeen || interrupt != nil
	c.rearmHeldLocked()
	return time.Until(c.startedAt.Add(c.maxDuration)), true
}

// rearmHeldLocked 在扣住期间登记了新一轮的结束函数时重设计时器：扣住缓冲里已有可见正文时新一轮按上游静默阈值检查（上一轮被结束后计时器按空闲期限
// 设的，见 heldQuietRoundLocked）。没有扣住时不做任何事。调用方持有 mu
func (c *generateContext) rearmHeldLocked() {
	if c.stage == generateStarting && c.held {
		c.armHeldLocked(time.Now())
	}
}

// setFullOutput 记下请求是不是 full- 请求（生成服务扣住整篇回复，每个模型的运行开始时设置：额度用完改用其他模型时按目标模型重新判断）。nil 安全
func (c *generateContext) setFullOutput(full bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.fullOutput = full
	c.mu.Unlock()
}

// setReplyHold 记下这次尝试是否已由生成服务的非流式交出前扣住（尝试开始时置假，收到 EventReplyHeld 时置真；只改扣住期间期限到期时错误文本的
// 说法）。nil 安全
func (c *generateContext) setReplyHold(reply bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.replyHold = reply
	c.mu.Unlock()
}

// setAutoToolsHold 记下这次运行里生成服务扣住上游事件只可能来自自动打开内置工具的观察器（见 autoToolsHolding；每个模型的运行开始时与 setFullOutput
// 一同设置）。nil 安全
func (c *generateContext) setAutoToolsHold(auto bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.autoTools = auto
	c.mu.Unlock()
}

// expireHeldRound 在 full- 请求的第一轮于扣住期间被本服务的期限结束、生成服务把结束原样交回（这一轮还没得到可见正文，只扣住了思考或什么都
// 没有，判定表的 D=否；自动打开内置工具扣住思考的 long- 第一轮为什么都没交出）时调用：按原规则以那次期限到期结束整个请求（对外 504，
// 首事件前期限的处理照旧），返回 true。第一轮没有这样被结束过、或请求已因别的原因结束时返回 false（期限本身已到期结束时为 true）。nil 安全
func (c *generateContext) expireHeldRound() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	cause := c.heldRoundCause
	c.heldRoundCause = nil
	if cause == nil {
		c.mu.Unlock()
		return false
	}
	if c.err != nil {
		expired := c.cause != nil
		c.mu.Unlock()
		return expired
	}
	after := c.finishLocked(context.DeadlineExceeded, cause)
	c.mu.Unlock()
	after()
	return true
}

// beginFirstRound 在 long-、full- 请求的第一轮开始解码时调用（见 long_output.go）：登记这一轮的结束函数 interrupt，不重新计算总时长上限。
// 之后首事件后空闲期限（interruptLongRound）与总时长上限到期只结束第一轮（生成服务按判定表断点续写或保留内容体面结束，
// docs/anti-truncation.md 3.13）；首事件前扣住上游事件期间到期时，full- 请求（扣住整篇回复）与自动打开内置工具的观察器扣住思考的请求
// （setAutoToolsHold，扣住的思考先放出、判定与 off 相同）同样只结束第一轮，其他请求（工具约束要求必须调用、还没交出任何事件）不调用它，
// 按原规则结束整个请求（还没交出内容，与普通请求相同）。已结束、interrupt 为 nil 或为 nil 时不做任何事
func (c *generateContext) beginFirstRound(interrupt func(error)) {
	if c == nil || interrupt == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return
	}
	c.longRound, c.longRoundFired, c.longRoundFirst, c.heldRoundCause = interrupt, false, true, nil
	c.roundsSeen = true
	c.rearmHeldLocked()
}

// setQuietLimit 调整正文开始后上游静默的阈值（只给包内测试调小，在请求开始之前调用；0 为不查）。nil 安全
func (c *generateContext) setQuietLimit(limit time.Duration) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.quietLimit = limit
	c.mu.Unlock()
}

// quietThreshold 返回正文开始后上游静默的阈值（写日志用）；nil 时为 upstreamQuietLimit
func (c *generateContext) quietThreshold() time.Duration {
	if c == nil {
		return upstreamQuietLimit
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.quietLimit
}

// quietTimeout 返回首事件后按正文开始后上游静默判断的阈值（forwardEvents 在收到第一个正文事件时取一次，第 5 步）：本请求登记过续写各轮的结束函数
// （long-、full- 请求，见 beginFirstRound）、各轮不是单次调用（见 setUnaryRounds）且阈值短于首事件后空闲期限时为阈值，否则为 0（不查：普通请求、
// Build 单次调用，或 REQUEST_TIMEOUT 不长于阈值时按空闲期限）。nil 安全
func (c *generateContext) quietTimeout() time.Duration {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.roundsSeen || c.unaryRounds || c.quietLimit <= 0 || c.quietLimit >= c.idleLimit {
		return 0
	}
	return c.quietLimit
}

// setUnaryRounds 记下本次尝试的续写各轮是否都经单次调用（long_output.go 在第一轮开始解码与决定发下一轮时按 aistudio.ContinuationProgress.Unary 设置，
// 同一次尝试的各轮相同；换号再试的新尝试在它的第一轮重新设置）：单次调用的轮次整段生成完才一次返回、生成期间没有任何上游字节，不按正文开始后上游静默
// 判断，仍按空闲期限（第 5 步）。nil 安全
func (c *generateContext) setUnaryRounds(unary bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.unaryRounds = unary
}

// markHeldContent 在 full- 扣住缓冲里有了本次尝试第一个可见正文时调用（app 层经 firstEventDeadline.MarkHeldContent，见 aistudio/full_output.go）：
// 之后扣住期间另按上游静默阈值判断（到期只结束登记的这一轮，见 heldQuietRoundLocked），从此刻按上游活动计。首事件后、没有在扣住（扣住没有生效：
// 首事件计时恰好到期时 PauseFirstEvent 不通知 holdUpstream，这次尝试随后按首事件超时结束，标记不能留给下一次尝试）、已结束或为 nil 时不做任何事
func (c *generateContext) markHeldContent() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil || c.stage != generateStarting || !c.held || c.heldContent {
		return
	}
	c.heldContent = true
	c.rearmHeldLocked()
}

// upstreamQuietReason 为正文开始后上游静默结束这一轮时的原因（RoundDeadlineError.Reason，写进续写进度与中断说明）
func upstreamQuietReason(limit time.Duration) string {
	return "本服务正文开始后上游静默 " + quietSeconds(limit) + " 到期"
}

// quietSeconds 把静默阈值写成秒数（90s；测试调小时照实际阈值写，如 0.2s），日志与原因用同一写法
func quietSeconds(limit time.Duration) string {
	return strconv.FormatFloat(limit.Seconds(), 'f', -1, 64) + "s"
}

// endLongRound 在 long- 自动续写的一轮结束（或续写失败）时清除登记的结束函数：之后的期限到期按原规则结束整个请求。nil 安全
func (c *generateContext) endLongRound() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.longRound, c.longRoundFired, c.longRoundFirst = nil, false, false
	c.mu.Unlock()
}

// interruptLongRound 在首事件后空闲期限到期时调用（forwardEvents 的看门狗）：long- 自动续写第二轮起的这一轮还没有被结束过时
// 只结束这一轮并返回 true；没有登记（第一轮、普通请求）、这一轮已经结束过一次（之后仍没有动静）或请求已结束时返回 false，
// 由调用方按原规则结束整个请求。nil 安全
func (c *generateContext) interruptLongRound(reason error) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	interrupt := c.longRound
	if c.err != nil || interrupt == nil || c.longRoundFired {
		c.mu.Unlock()
		return false
	}
	c.longRoundFired = true
	c.mu.Unlock()
	interrupt(reason)
	return true
}

// expire 以本服务期限到期结束（forwardEvents 的空闲看门狗使用）；已结束或为 nil 时返回 false
func (c *generateContext) expire(cause *serviceDeadlineError) bool {
	if c == nil {
		return false
	}
	return c.finish(context.DeadlineExceeded, cause)
}

// deadlineCause 返回本服务哪一段期限到期：只在计时器或 expire 结束时非空，nil 安全
func (c *generateContext) deadlineCause() *serviceDeadlineError {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cause
}

// startExpired 判断是否在交出首事件之前因本服务期限到期而结束（首事件前期限，或扣住上游事件期间的空闲、总时长上限），nil 安全
func (c *generateContext) startExpired() bool {
	return c.deadlineCause().beforeFirstEvent()
}

// idleTimeout 返回首事件后空闲期限；nil 时为 0，表示不检查空闲
func (c *generateContext) idleTimeout() time.Duration {
	if c == nil {
		return 0
	}
	return c.idleLimit
}

// startDeadlineError 在首事件前期限到期时把请求的最终错误 err 标注为本服务的首事件前期限（where 为停在哪一步）：
// err 满足 context.Canceled 时（首事件超时或期限取消的尝试）不保留原错误，错误链里不能有 Canceled；满足 DeadlineExceeded 时
// 保留原错误（带等待原因）；其他错误（上游先返回的真实错误）、已经标注过的、不是首事件前期限到期时返回 false，保留原样。
// 期限在两次尝试之间的等待中到期时 err 是上一次尝试的错误，改用 betweenAttemptsDeadlineError
func (c *generateContext) startDeadlineError(err error, where string) (*serviceDeadlineError, bool) {
	if err == nil {
		return nil, false
	}
	cause := c.deadlineCause()
	if !cause.beforeFirstEvent() {
		return nil, false
	}
	var marked *serviceDeadlineError
	if errors.As(err, &marked) {
		return nil, false
	}
	cut := *cause
	cut.where = where
	switch {
	case errors.Is(err, context.Canceled):
		return &cut, true
	case errors.Is(err, context.DeadlineExceeded):
		cut.inner = err
		return &cut, true
	}
	return nil, false
}

// betweenAttemptsDeadlineError 在两次尝试之间的等待（换号退避、限流换号前等待）因首事件前期限到期而结束时，把请求的最终错误标注为
// 本服务的首事件前期限：where 为停在哪一步，err 为上一次尝试的错误（上游 RPC 错误如协议错误码 4、5xx，429，网络错误，超时类错误等），
// 原文写在前缀之后（“本服务首事件前期限 <期限> 到期（停在 换号退避）: <上一次错误>”），请求日志与账本据此分清是本服务的期限。
// 只改文本，客户端看到的不变：错误链接着上一次的错误（含 context.Canceled 时只到 context.DeadlineExceeded，见 prior），对外按它原来的
// 状态码与文案返回，码 4 与超时类仍是 504 官方原句。原先只有超时类的上一次错误加了前缀，上游 RPC 错误只留原文：码 4 时请求日志与
// 账本看起来像 Google 侧期限。不是首事件前期限到期（客户端断开、生成服务停止）、已经标注过或为 nil 时返回 false，保留原样
func (c *generateContext) betweenAttemptsDeadlineError(err error, where string) (*serviceDeadlineError, bool) {
	if err == nil {
		return nil, false
	}
	cause := c.deadlineCause()
	if !cause.beforeFirstEvent() {
		return nil, false
	}
	var marked *serviceDeadlineError
	if errors.As(err, &marked) {
		return nil, false
	}
	cut := *cause
	cut.where, cut.inner, cut.prior = where, nil, err
	return &cut, true
}

// generateContextFrom 返回 ctx 所属的生成请求上下文（经 WithValue 等包装也能取到）；不是生成请求时为 nil
func generateContextFrom(ctx context.Context) *generateContext {
	c, _ := ctx.Value(generateContextKey{}).(*generateContext)
	return c
}
