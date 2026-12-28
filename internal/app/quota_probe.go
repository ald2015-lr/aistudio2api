package app

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 额度试探（P2，QUOTA_PROBE_LIMIT，默认 1，0 到 4，0 关闭）：冷启动学习期的闸门。
//
// 某个模型在一个号池里每日额度用完时，号池里的备用账号多半也已用完；原先需要冷启动的请求挨个冷启动备用账号（每个 10～30 秒），
// 冷启动完又是每日额度 429。这里按“请求号池 × 模型”（键为 gateKey{请求号池, overloadModelKey(模型)}，补充池借来的账号不算）学习：
//   - 学习期：该键 learnWindow（10 分钟）内出现过每日类额度失败、之后没有成功时进入；之后任何一次成功（收到首个上游事件，含排查与指定账号
//     的请求）立即退出并清掉连续失败与级别；最后一次每日额度失败（或暂停结束）learnWindow 之后没有新的每日额度失败即退出
//   - 学习期内为该模型冷启动（请求现场冷启动，或选号发起的后台扩容）先领名额：同时最多 QUOTA_PROBE_LIMIT 个试探，名额被占着时
//     其他需要冷启动的请求等试探结果（计入排队上限；已有空闲 Worker 的请求不受影响，Worker 都在忙的请求照常等，只是不再为这个模型后台扩容）
//   - 冷启动的账号（每次冷启动只算第一次尝试）连续 tripStreak（3）次每日额度用完：经闸门（probe_gate.go，另一个实例，与过载刹车互不影响）
//     暂停为这个模型冷启动 pauseBase（2 分钟），到期后只放一个试探（试探票），失败翻倍（最长 maxPause，30 分钟），成功清零；
//     暂停期间需要冷启动的请求立即以 PrimaryQuotaError（QuotaFailProbePause）返回 429，MODEL_FALLBACKS 照常
//   - 没有额度证据的结论（限流类 429、403、5xx、码 14、超时、取消、冷启动失败、发出前已冷却等）放开名额或试探票，不改连续失败；
//     试探票没有证据即解除暂停、回到学习期（再 learnWindow，连续失败与级别保留，下一次冷启动的每日失败按级别 +1 再暂停）
//   - 兜底：名额或试探票 hardCap（5 分钟）没有结论即收回；后台扩容占的名额在 Worker 就绪后 markIdle（30 秒）内没有被这个键用上即收回；
//     暂停到期后 idleRelease（10 分钟）没有请求来试探即整个清掉（之后从头学习）
//
// 判断与名额见 decide；请求一侧的记录（本次选号领到的名额、冷启动的账号、本次尝试是不是冷启动）见 quota_probe_run.go。
// 记录（quotaProbeKey）在刹车中（braking 与闸门同步）、正在 Trip（tripping）或有名额在途时不删，长暂停期间级别不会丢。
// 名额与记录、代（gen）绑定：记录被删或设置关闭之后放开旧名额什么也不做，每个名额只出一次结论。
//
// 唤醒按发生了什么、而不是按错误区分。选号某一轮被额度试探拒绝（peek、claim 或后台扩容被拒）之后要等待时，它排队用的等待者按到达序号
// 登记在这个键上（parked，见 park），下一轮开始或选号结束时撤掉；领到名额的那一轮从不登记，所以放开自己名额的选号不会被自己唤醒，不论
// 现场冷启动、后台扩容或取租约以什么错误失败，它之后的等待与 P2 之前相同（Worker 状态真的变了或每秒复查时醒来）。放开名额若也广播，
// 放开的选号自己的等待会立即结束，再领、再被拒、再放开，没有时间流逝地空转；按错误列一份不唤醒的名单又会漏掉新的早返回。
//   - 名额空出（学习期名额、后台扩容名额没有结论地放开或到时收回，后台扩容的账号先被其他键用上，冷启动账号每日额度失败但没有进入暂停，
//     试探票交还、回到学习期）不广播，每个名额只交给登记在这个键上、最早到达的一个等待者（freeLocked，不论它是不是同队的队首）：
//     它下一轮领到名额或再被拒即用掉，没有用上（Worker 已就绪、在等别的、选号结束）就在等待或选号结束时交给下一个（quotaProbeRun.baton）。
//     全部唤醒时后登记的多半先跑、先领，最早到、排队预算剩得最少的请求反而等不到
//   - 状态变化唤醒登记的、被挡下冷启动的等待者（openLocked）：成功或学习期结束（键不再受限）、进入或延长暂停（立即按暂停返回）、
//     设置变化（全部键，openAll）。只被挡下后台扩容的（quotaProbePark.expansion：还有忙碌的热 Worker，等的是它们）留着登记、不唤醒：
//     状态变化不影响这次等待，一起唤醒时同一时刻空出的热 Worker 会被醒来的任何一个抢先取走，不再是 P2 之前只唤醒的队首。
//     成功、暂停与解除、设置变化另调 wake 广播（notifySchedulingIfAny：关闭调度信号、唤醒每个队列的队首）
//   - 调度队列的转交（带排除列表的换号重试复查后仍要等待时把唤醒交给同队的下一个，runtime.go 的 wait 里的 passOn）按唤醒的来源：
//     这一轮键在学习期或刹车中时，只转交调度系统的唤醒（dispatchWaiter.notify：账户池或 Worker 的变化、排队的变化、上一个的转交，
//     以及上面状态变化另调的 wake 广播），不论这一轮是否被拒，所以账号或 Worker 空出时照常传到第一个用得上的请求，被拒的换号重试挡不住
//     后面的请求；这一轮以额度试探的拒绝结束（拒绝块 D，P2 之前这一轮是现场冷启动、冷启动前 yieldQueue 交下去）时，还没转交的调度系统唤醒
//     在离开队列之前交下去（dispatchQueue.passOnDispatched），否则不在队首的它离开队列时这次唤醒就丢了。额度试探唤醒登记的等待者
//     （上面两种，只经 signal、不记来源）与每秒复查不转交（quotaProbeRun.forwards）：同队的请求同一个键，传下去的多半同样被拒，
//     每次空出名额都会沿队列唤醒一串、刚放开名额的选号再领再放开，同一时刻的冷启动尝试随选号数成倍增长；状态变化的 wake 广播
//     每次最多沿队列传一串。键不在学习期与刹车中的一轮与 P2 之前相同。工具续调与新问题都在等时不论带不带排除列表都转交
//     （见 dispatch.go 开头），同样只交调度系统的唤醒
//
// 锁顺序：持有 mu 时不调用闸门的方法、wake 与 onChange（闸门的通知 onGateEvents 会取 mu），也不唤醒登记的等待者；
// 唯一的嵌套是 settingsMu → 闸门 → mu。
// 没有定时器：到时的收回与记录清理在 decide 里按 sweepEvery 顺带做；P3 另由 keepWarm 每 5 秒的 quotaProbeTick 按同一个 sweepEvery
// 顺带清理（没有冷启动判断时，学习期结束、暂停到期后长时间没有请求的退出照样发生、照样写运行日志）。进程内状态，不持久化

// quotaProbeParams 为额度试探的常量（见 defaultQuotaProbeParams）；生产不做配置，测试可以整份替换为小值
type quotaProbeParams struct {
	// learnWindow 为学习期：持续到 max(最后一次每日额度失败, 暂停结束) + learnWindow
	learnWindow time.Duration
	// tripStreak 为第一次暂停所需的冷启动账号连续每日额度失败次数
	tripStreak int
	// pauseBase 为第 0 级暂停，maxLevel 为最高级别，maxPause 为暂停上限（2m、4m、8m、16m、30m、30m…）
	pauseBase time.Duration
	maxLevel  int
	maxPause  time.Duration
	// hardCap 为名额或试探票没有结论时收回的兜底上限
	hardCap time.Duration
	// markIdle 为后台扩容占的名额在 Worker 就绪后没有被这个键用上即收回的时长
	markIdle time.Duration
	// idleRelease 为暂停到期后没有请求认领试探即整个清掉的时长
	idleRelease time.Duration
	// retryHint 为试探进行中、没有排队上限时立即返回的 429 的建议重试间隔
	retryHint time.Duration
	// sweepEvery 为 decide 顺带做到时清理的最小间隔
	sweepEvery time.Duration
}

// defaultQuotaProbeParams 返回生产常量
func defaultQuotaProbeParams() quotaProbeParams {
	return quotaProbeParams{
		learnWindow: 10 * time.Minute, tripStreak: 3, pauseBase: 2 * time.Minute, maxLevel: 4, maxPause: 30 * time.Minute,
		hardCap: 5 * time.Minute, markIdle: 30 * time.Second, idleRelease: 10 * time.Minute, retryHint: 5 * time.Second,
		sweepEvery: 30 * time.Second,
	}
}

// quotaProbeReasonWaiting 为试探进行中（名额被占着，或暂停到期后的试探票已被领走）的原因：立即选号与 Playground 优先选号的
// noImmediateLeaseError、改用其他模型时 modelQuotaEnd 的原因都写它；暂停中为 aistudio.QuotaReasonProbePaused
const quotaProbeReasonWaiting = "额度试探进行中"

// quotaProbeVerdict 为 decide 的结论
type quotaProbeVerdict uint8

const (
	// quotaProbeOpen 为不受限（不在学习期，或功能关闭）
	quotaProbeOpen quotaProbeVerdict = iota
	// quotaProbeClaimable 为可以领名额（只查询、没有领）
	quotaProbeClaimable
	// quotaProbeClaimed 为领到了名额或试探票（decision.slot）
	quotaProbeClaimed
	// quotaProbeWait 为试探进行中：等结果
	quotaProbeWait
	// quotaProbePaused 为暂停中：不冷启动
	quotaProbePaused
)

// quotaProbeDecision 为一次判断：until 为暂停到期（Paused）或建议重试时刻（Wait）；level、streak、inflight、limit 为当时的级别、
// 连续失败、在途试探数与上限，写进请求时间线；ticket 为领到的是暂停到期后的试探票；woke 为判断时这个键最近一次唤醒登记的等待者
// （空出名额或状态变化）的序号（被拒的选号登记等待时据此补上判断之后、登记之前的唤醒，见 park）
type quotaProbeDecision struct {
	verdict  quotaProbeVerdict
	key      gateKey
	slot     *quotaProbeSlot
	until    time.Time
	level    int
	streak   int
	inflight int
	limit    int
	ticket   bool
	woke     uint64
}

// denied 判断结论是不让这次冷启动（等结果或暂停中）
func (d quotaProbeDecision) denied() bool {
	return d.verdict == quotaProbeWait || d.verdict == quotaProbePaused
}

// reasonText 返回拒绝的原因：试探进行中或暂停中；不是拒绝时为空
func (d quotaProbeDecision) reasonText() string {
	switch d.verdict {
	case quotaProbeWait:
		return quotaProbeReasonWaiting
	case quotaProbePaused:
		return aistudio.QuotaReasonProbePaused
	}
	return ""
}

// quotaProbeEventKind 为状态变化的种类（P3 的运行日志、状态与计数经 onChange 接收：onChange 接到 quotaProbeWatch.observe
// （newTrackedService）；onChange 为 nil 时不构造事件）
type quotaProbeEventKind uint8

const (
	// quotaProbeLearningStarted 为进入学习期（建立记录）
	quotaProbeLearningStarted quotaProbeEventKind = iota + 1
	// quotaProbeLearningEnded 为退出学习期（删掉记录：成功、学习期到时、暂停到期后长时间没有请求或设置关闭），why 为原因
	quotaProbeLearningEnded
	// quotaProbeTripped 为进入暂停
	quotaProbeTripped
	// quotaProbeProbeFailed 为试探票每日额度失败、暂停延长
	quotaProbeProbeFailed
	// quotaProbeReleased 为暂停解除或名额没有证据放开，why 为原因
	quotaProbeReleased
	// quotaProbeBlocked 为一次选号被挡下（每次选号每个键最多一次，见 quotaProbeRun.noteDenied）
	quotaProbeBlocked
	// quotaProbeCleared 为设置关闭清掉全部状态
	quotaProbeCleared
)

// quotaProbeEvent 为一次状态变化：level、streak、inflight 为变化后的级别、连续失败与在途数（cleared 的 inflight 为解除的学习期或暂停数），
// verdict 只在 blocked 里有意义
type quotaProbeEvent struct {
	kind     quotaProbeEventKind
	key      gateKey
	at       time.Time
	until    time.Time
	why      string
	level    int
	streak   int
	inflight int
	verdict  quotaProbeVerdict
	// seq 为状态变化在守卫里的序号（持有 mu 时由 event 分配，单调递增；blocked 为 0）：事件在放锁之后交出，
	// 不同协程交出的顺序可能与发生顺序不同，观察方按它丢弃过时的状态变化
	seq uint64
	// pause 为闸门的暂停解除（onGateEvents 的 gateReleased）；为假的 released 是名额没有证据放开，键的状态不变
	pause bool
	// exits 只在 cleared 里有：设置关闭时清掉的各条记录的连续失败与退出原因（观察方写退出行用，见 quotaProbeExit）
	exits map[gateKey]quotaProbeExit
}

// quotaProbeExit 为设置关闭时清掉的一条记录：streak 为清掉时的连续失败（不是每次连续失败加一都有事件）；why 为退出原因，
// 与 setLimit 返回的解除数一致：仍在学习期的（计入解除数）为设置关闭，学习期已结束、还没等到清理的（不计入）与清理（sweep）的原因相同
type quotaProbeExit struct {
	streak int
	why    string
}

// quotaProbeKeyStatus 为一个键的快照（测试使用，P3 与 C4 以后读取）：state 为 learning、paused、expired 或 probing
type quotaProbeKeyStatus struct {
	key      gateKey
	state    string
	since    time.Time
	until    time.Time
	level    int
	streak   int
	inflight int
	limit    int
}

// quotaProbeGuard 为额度试探（规则见文件开头），每个生成服务一个
type quotaProbeGuard struct {
	params quotaProbeParams
	// now 为时钟（nil 为 time.Now，测试替换）；wake 唤醒排队的请求（service.workers.notifySchedulingIfAny，可以为 nil）；
	// onChange 接收状态变化（P3：onChange 接到 quotaProbeWatch.observe（newTrackedService）；为 nil 时不构造事件），在全部锁之外调用
	now      func() time.Time
	wake     func()
	onChange func([]quotaProbeEvent)
	// limit 为 QUOTA_PROBE_LIMIT；active 为记录数、markCount 为后台扩容占着的名额数（请求路径的快速判断，为 0 时不加锁）
	limit     atomic.Int64
	active    atomic.Int64
	markCount atomic.Int64
	// nextSweep 为下一次顺带清理的时刻（UnixNano，0 为尽快）
	nextSweep atomic.Int64
	// settingsMu 串行化设置变化
	settingsMu sync.Mutex

	gate *probeGate

	mu   sync.Mutex
	keys map[gateKey]*quotaProbeKey
	// marks 为后台扩容占着的名额：账号 ID → 名额（slot.background）
	marks map[string][]*quotaProbeSlot
	// gen 为设置关闭的代数：关闭时 +1，旧名额作废
	gen uint64
	// parked 为被额度试探挡在各键上、正在等的选号（排队用的等待者，按到达序号排列，见 park）；wakeSeq 为唤醒登记的等待者的序号
	// （单调递增），wokeAt 为各键最近一次唤醒（空出名额或状态变化）时的序号，wokeAll 为最近一次唤醒全部键（设置变化）时的序号
	parked  map[gateKey][]*quotaProbePark
	wakeSeq uint64
	wokeAt  map[gateKey]uint64
	wokeAll uint64
	// eventSeq 为最近一次分配的状态变化序号（quotaProbeEvent.seq，见 event）
	eventSeq uint64
	// tripHook 与 stepHook 只给测试：在 Trip 的决定与 gate.Trip 之间、decide 的闸门一步与学习期一步之间调用（不持有任何锁）
	tripHook func(gateKey)
	stepHook func(gateKey)
}

// quotaProbeKey 为一个键的学习期记录：since 为进入学习期，lastDaily 为最近一次每日额度失败，resumedAt 为最近一次暂停解除（保留级别）；
// streak 为冷启动的账号连续每日额度失败次数，level 为暂停级别（-1 为建立记录以来没有暂停过），probes 为在途的学习期名额（不含试探票）；
// braking 与闸门同步（进入暂停、领票与试探失败时置位，解除时清掉），tripping 为正在 Trip；slots 为在途的名额与试探票
type quotaProbeKey struct {
	since     time.Time
	lastDaily time.Time
	resumedAt time.Time
	streak    int
	level     int
	probes    int
	braking   bool
	tripping  bool
	slots     map[*quotaProbeSlot]struct{}
}

// quotaProbeSlot 为一个名额（学习期名额或试探票）：key、rec、gen、ticket 建立后不变；其余字段在 mu 内读写。
// background 为后台扩容占着、还没有被请求用上（在 marks 里，account 为扩容的账号），readyAt 为它的 Worker 就绪的时刻；concluded 为已出结论
type quotaProbeSlot struct {
	key        gateKey
	rec        *quotaProbeKey
	gen        uint64
	ticket     *gateTicket
	claimedAt  time.Time
	readyAt    time.Time
	account    string
	background bool
	concluded  bool
}

// quotaProbeFailure 为一次冷启动账号的每日额度失败的结果：streak 为之后的连续失败，paused 为这次进入或延长了暂停（pause、until、level
// 为暂停时长、到期时刻与级别）
type quotaProbeFailure struct {
	streak int
	paused bool
	pause  time.Duration
	until  time.Time
	level  int
}

// quotaProbePark 为一次登记的等待（见 park）：baton 为已把一个空出的名额交给它（已唤醒、还没开始下一轮），
// 它下一轮开始时取走（quotaProbeRun.baton），没有用上时交给下一个。expansion 为这一轮被拒的只是后台扩容：选号还有忙碌的热 Worker，
// 等的是它们空出（与 P2 之前相同，由调度系统唤醒），额度试探只挡下了它的后台扩容；它只接空出的名额，状态变化不唤醒它（见 openParkedLocked）
type quotaProbePark struct {
	waiter    *dispatchWaiter
	baton     bool
	expansion bool
}

// quotaProbeRelease 为放锁后要交给闸门的试探票（没有额度证据）
type quotaProbeRelease struct {
	ticket *gateTicket
	why    string
}

// newQuotaProbeGuard 创建额度试探（上限为 0，即关闭；启动时与保存设置后经 setLimit 应用）；wake 唤醒排队的请求，可以为 nil
func newQuotaProbeGuard(wake func()) *quotaProbeGuard {
	guard := &quotaProbeGuard{
		params: defaultQuotaProbeParams(), wake: wake,
		keys: make(map[gateKey]*quotaProbeKey), marks: make(map[string][]*quotaProbeSlot),
		parked: make(map[gateKey][]*quotaProbePark), wokeAt: make(map[gateKey]uint64),
	}
	guard.gate = newProbeGate("额度试探暂停", guard.gateParams, guard.clock, guard.onGateEvents)
	return guard
}

// quotaProbeGuard 返回生成服务的额度试探；测试直接构造的 trackedService 在第一次使用时建立（上限 0，即关闭），wake 同样接到
// service.workers（为 nil 时不唤醒）
func (service *trackedService) quotaProbeGuard() *quotaProbeGuard {
	service.quotaProbeOnce.Do(func() {
		if service.quotaProbe == nil {
			service.quotaProbe = newQuotaProbeGuard(service.workers.notifySchedulingIfAny)
		}
	})
	return service.quotaProbe
}

// setQuotaProbeLimit 应用 QUOTA_PROBE_LIMIT（启动时与服务配置页保存后，立即生效），返回设置是否变化与随之解除的学习期或暂停数
func (service *trackedService) setQuotaProbeLimit(limit int) (changed bool, released int) {
	return service.quotaProbeGuard().setLimit(limit)
}

func (guard *quotaProbeGuard) clock() time.Time {
	if guard.now != nil {
		return guard.now()
	}
	return time.Now()
}

// limitValue 返回生效的 QUOTA_PROBE_LIMIT（nil 上为 0）
func (guard *quotaProbeGuard) limitValue() int {
	if guard == nil {
		return 0
	}
	return int(guard.limit.Load())
}

// gateParams 为闸门的参数（闸门在持有它的锁时读取）：上限为 0 时 base 为 0（闸门关闭）；levelHold 为 0：级别由这里的记录保管，成功即清零
func (guard *quotaProbeGuard) gateParams() gateParams {
	base := time.Duration(0)
	if guard.limit.Load() > 0 {
		base = guard.params.pauseBase
	}
	return gateParams{
		base: base, maxLevel: guard.params.maxLevel, maxPause: guard.params.maxPause, hardCap: guard.params.hardCap,
		levelHold: 0, idleRelease: guard.params.idleRelease, probeRetry: guard.params.retryHint,
	}
}

// learnUntil 返回学习期的结束时刻：max(最近一次每日额度失败, 最近一次暂停解除) + window
func (rec *quotaProbeKey) learnUntil(window time.Duration) time.Time {
	at := rec.lastDaily
	if rec.resumedAt.After(at) {
		at = rec.resumedAt
	}
	return at.Add(window)
}

// learning 判断记录在 now 仍在学习期（到时之前，或还有名额在途）
func (rec *quotaProbeKey) learning(now time.Time, window time.Duration) bool {
	return now.Before(rec.learnUntil(window)) || rec.probes > 0
}

// inflight 返回在途的名额与试探票数
func (rec *quotaProbeKey) inflight() int {
	tickets := 0
	for slot := range rec.slots {
		if slot.ticket != nil {
			tickets++
		}
	}
	return rec.probes + tickets
}

// quotaProbeSpan 返回日志里的时长：整分钟写“N 分钟”，其余按 Go 的写法
func quotaProbeSpan(span time.Duration) string {
	return strings.TrimSpace(gateSpanText(span))
}

// wakeUp 广播唤醒排队的请求（状态变化，不持有任何锁时调用）
func (guard *quotaProbeGuard) wakeUp() {
	if guard.wake != nil {
		guard.wake()
	}
}

// bumpLocked 记下键的一次唤醒（空出名额或状态变化）：判断在这之前、登记在这之后的等待者登记时补上（见 park）。调用方持有 mu
func (guard *quotaProbeGuard) bumpLocked(key gateKey) {
	guard.wakeSeq++
	guard.wokeAt[key] = guard.wakeSeq
}

// wokeLocked 返回键最近一次唤醒的序号（含唤醒全部键的设置变化）。调用方持有 mu
func (guard *quotaProbeGuard) wokeLocked(key gateKey) uint64 {
	return max(guard.wokeAt[key], guard.wokeAll)
}

// batonLocked 把一个空出的名额交给登记在键上、最早到达、还没有拿到名额的等待者（标记并追加到 waiters，放锁之后唤醒）；没有时什么也不做。
// 调用方持有 mu
func (guard *quotaProbeGuard) batonLocked(key gateKey, waiters []*dispatchWaiter) []*dispatchWaiter {
	for _, entry := range guard.parked[key] {
		if !entry.baton {
			entry.baton = true
			return append(waiters, entry.waiter)
		}
	}
	return waiters
}

// freeLocked 记下键空出了 count 个名额（没有结论地放开或收回学习期名额、后台扩容名额，冷启动账号每日额度失败但没有进入暂停，
// 试探票交还后回到学习期）：按到达先后交给登记在这个键上的等待者，每个名额一个（见 batonLocked）。调用方持有 mu
func (guard *quotaProbeGuard) freeLocked(key gateKey, count int, waiters []*dispatchWaiter) []*dispatchWaiter {
	guard.bumpLocked(key)
	for range count {
		waiters = guard.batonLocked(key, waiters)
	}
	return waiters
}

// openLocked 记下键的状态变了、被挡下冷启动的等待者都要重新判断（成功或学习期结束，键不再受限；进入或延长暂停，被挡的选号立即按暂停返回）：
// 见 openParkedLocked。调用方持有 mu
func (guard *quotaProbeGuard) openLocked(key gateKey, waiters []*dispatchWaiter) []*dispatchWaiter {
	guard.bumpLocked(key)
	return guard.openParkedLocked(key, waiters)
}

// openParkedLocked 撤掉键上被挡下冷启动的登记、追加到 waiters（放锁之后唤醒，状态变化时它们都要重新判断）。只被挡下后台扩容的登记
// （expansion）留着、不唤醒：它们等的是忙碌的热 Worker，状态变化对这次等待没有影响（暂停中照样等；键不再受限时它们的下一轮扩容，
// 与 P2 之前一样在调度唤醒或每秒复查时开始），之后空出的名额照常按到达先后交给它们。一起唤醒时，同一时刻空出的热 Worker 会被醒来的
// 任何一个抢先取走（synctest 里多半是后到的），不再是 P2 之前只唤醒的队首。调用方持有 mu
func (guard *quotaProbeGuard) openParkedLocked(key gateKey, waiters []*dispatchWaiter) []*dispatchWaiter {
	list := guard.parked[key]
	kept := list[:0]
	for _, entry := range list {
		if entry.expansion {
			kept = append(kept, entry)
		} else {
			waiters = append(waiters, entry.waiter)
		}
	}
	clear(list[len(kept):])
	if len(kept) == 0 {
		delete(guard.parked, key)
	} else {
		guard.parked[key] = kept
	}
	return waiters
}

// signalAll 在放锁之后唤醒 waiters
func signalAll(waiters []*dispatchWaiter) {
	for _, waiter := range waiters {
		waiter.signal()
	}
}

// park 登记一次被额度试探挡在 key 上的选号的等待（waiter 为它排队用的等待者，woke 为被拒那次判断的 decision.woke，expansion 为被拒的
// 只是后台扩容），按到达序号排在同一个键的登记里：这个键之后空出名额时按到达先后唤醒（freeLocked），状态变化时唤醒被挡下冷启动的
// （openLocked）。判断之后、登记之前已经唤醒过时补一个空出的名额（交给最早到达、还没有拿到的，多半就是它；不丢唤醒，最多多醒一次）
func (guard *quotaProbeGuard) park(key gateKey, waiter *dispatchWaiter, woke uint64, expansion bool) {
	guard.mu.Lock()
	list := guard.parked[key]
	index := len(list)
	for index > 0 && list[index-1].waiter.order > waiter.order {
		index--
	}
	guard.parked[key] = slices.Insert(list, index, &quotaProbePark{waiter: waiter, expansion: expansion})
	var waiters []*dispatchWaiter
	if guard.wokeLocked(key) != woke {
		waiters = guard.batonLocked(key, waiters)
	}
	guard.mu.Unlock()
	signalAll(waiters)
}

// unpark 撤掉 park 的登记，返回登记期间是否拿到了空出的名额（之后由选号用掉或交给下一个，见 passBaton）
func (guard *quotaProbeGuard) unpark(key gateKey, waiter *dispatchWaiter) bool {
	guard.mu.Lock()
	defer guard.mu.Unlock()
	list := guard.parked[key]
	index := slices.IndexFunc(list, func(entry *quotaProbePark) bool { return entry.waiter == waiter })
	if index < 0 {
		return false
	}
	baton := list[index].baton
	list = slices.Delete(list, index, index+1)
	if len(list) == 0 {
		delete(guard.parked, key)
	} else {
		guard.parked[key] = list
	}
	return baton
}

// passBaton 把选号拿到、没有用上的空出名额交给登记在键上的下一个等待者（见 batonLocked）
func (guard *quotaProbeGuard) passBaton(key gateKey) {
	guard.mu.Lock()
	waiters := guard.batonLocked(key, nil)
	guard.mu.Unlock()
	signalAll(waiters)
}

// event 在 onChange 不为 nil 时追加一个事件并分配序号（为 nil 时不构造）。调用方持有 mu
func (guard *quotaProbeGuard) event(events []quotaProbeEvent, event quotaProbeEvent) []quotaProbeEvent {
	if guard.onChange == nil {
		return events
	}
	guard.eventSeq++
	event.seq = guard.eventSeq
	return append(events, event)
}

// emit 在全部锁之外把事件交给 onChange
func (guard *quotaProbeGuard) emit(events []quotaProbeEvent) {
	if len(events) > 0 && guard.onChange != nil {
		guard.onChange(events)
	}
}

// finish 在放锁之后交出事件、把收回的试探票交给闸门（没有额度证据；闸门的解除事件在名额的事件之后，解除的广播与唤醒见 onGateEvents），
// 再唤醒 waiters（freeLocked、openLocked 收集的、登记在这些键上的选号）
func (guard *quotaProbeGuard) finish(releases []quotaProbeRelease, waiters []*dispatchWaiter, events []quotaProbeEvent) {
	guard.emit(events)
	for _, release := range releases {
		guard.gate.ProbeInconclusive(release.ticket, "试探没有额度证据（"+release.why+"）")
	}
	signalAll(waiters)
}

// newRecordLocked 为键建立学习期记录。调用方持有 mu
func (guard *quotaProbeGuard) newRecordLocked(key gateKey, now time.Time, events []quotaProbeEvent) (*quotaProbeKey, []quotaProbeEvent) {
	rec := &quotaProbeKey{since: now, lastDaily: now, level: -1, slots: make(map[*quotaProbeSlot]struct{})}
	guard.keys[key] = rec
	guard.active.Store(int64(len(guard.keys)))
	events = guard.event(events, quotaProbeEvent{kind: quotaProbeLearningStarted, key: key, at: now, until: now.Add(guard.params.learnWindow), level: -1})
	return rec, events
}

// deleteRecordLocked 删掉键的记录（退出学习期，why 为原因）：在途的名额全部作废（之后放开什么也不做），后台扩容占着的从 marks 里去掉；
// 键不再受限，登记在键上的等待者全部唤醒（openLocked，追加到 waiters）。调用方持有 mu
func (guard *quotaProbeGuard) deleteRecordLocked(key gateKey, rec *quotaProbeKey, why string, now time.Time, events []quotaProbeEvent,
	waiters []*dispatchWaiter) ([]quotaProbeEvent, []*dispatchWaiter) {
	if guard.keys[key] == rec {
		delete(guard.keys, key)
		guard.active.Store(int64(len(guard.keys)))
	}
	for slot := range rec.slots {
		slot.concluded = true
		if slot.background {
			guard.removeMarkLocked(slot)
		}
	}
	clear(rec.slots)
	rec.probes = 0
	waiters = guard.openLocked(key, waiters)
	return guard.event(events, quotaProbeEvent{kind: quotaProbeLearningEnded, key: key, at: now, why: why, level: rec.level, streak: rec.streak}), waiters
}

// removeMarkLocked 把后台扩容占着的名额从 marks 里去掉（background 清掉）。调用方持有 mu
func (guard *quotaProbeGuard) removeMarkLocked(slot *quotaProbeSlot) {
	slot.background = false
	list := guard.marks[slot.account]
	index := slices.Index(list, slot)
	if index < 0 {
		return
	}
	list = slices.Delete(list, index, index+1)
	guard.markCount.Add(-1)
	if len(list) == 0 {
		delete(guard.marks, slot.account)
	} else {
		guard.marks[slot.account] = list
	}
}

// concludeLocked 给名额出结论（每个名额只出一次）：学习期名额 probes 减一，后台扩容占着的从 marks 里去掉；返回名额仍属于当前的记录与代
// （为假时是已出过结论或旧名额，调用方不再做任何事）。调用方持有 mu
func (guard *quotaProbeGuard) concludeLocked(slot *quotaProbeSlot) bool {
	if slot == nil || slot.concluded {
		return false
	}
	slot.concluded = true
	if slot.background {
		guard.removeMarkLocked(slot)
	}
	current := slot.gen == guard.gen && slot.rec != nil && guard.keys[slot.key] == slot.rec
	if rec := slot.rec; rec != nil {
		if _, ok := rec.slots[slot]; ok {
			delete(rec.slots, slot)
			if slot.ticket == nil && current {
				rec.probes = max(rec.probes-1, 0)
			}
		}
	}
	return current
}

// concludeTicketsLocked 让记录的试探票全部作废：闸门已解除或已按试探失败重新暂停（epoch 已变，旧票在闸门里同样作废）。调用方持有 mu
func (guard *quotaProbeGuard) concludeTicketsLocked(rec *quotaProbeKey) {
	for slot := range rec.slots {
		if slot.ticket != nil {
			guard.concludeLocked(slot)
		}
	}
}

// reclaimLocked 收回到时没有结论的名额：后台扩容占着、Worker 就绪后 markIdle 内没有被这个键用上的（含试探票，放锁后交给闸门），
// 以及认领后 hardCap 没有结论的学习期名额（试探票的兜底由闸门的 hardCap 做）。返回要交给闸门的试探票与要唤醒的等待者
// （收回了学习期名额或后台扩容名额时，见 freeLocked）。调用方持有 mu
func (guard *quotaProbeGuard) reclaimLocked(key gateKey, rec *quotaProbeKey, now time.Time, releases []quotaProbeRelease,
	waiters []*dispatchWaiter, events []quotaProbeEvent) ([]quotaProbeRelease, []*dispatchWaiter, []quotaProbeEvent) {
	for slot := range rec.slots {
		why := ""
		switch {
		case slot.background && !slot.readyAt.IsZero():
			if !now.Before(slot.readyAt.Add(guard.params.markIdle)) {
				why = "后台扩容的 Worker 就绪后 " + quotaProbeSpan(guard.params.markIdle) + " 没有被这个模型用上"
			}
		case slot.ticket == nil:
			if !now.Before(slot.claimedAt.Add(guard.params.hardCap)) {
				why = "认领后 " + quotaProbeSpan(guard.params.hardCap) + " 没有结论"
			}
		}
		if why == "" || !guard.concludeLocked(slot) {
			continue
		}
		if slot.ticket != nil {
			releases = append(releases, quotaProbeRelease{ticket: slot.ticket, why: why})
		} else {
			waiters = guard.freeLocked(key, 1, waiters)
		}
		events = guard.event(events, quotaProbeEvent{kind: quotaProbeReleased, key: key, at: now, why: why, level: rec.level,
			streak: rec.streak, inflight: rec.inflight()})
	}
	return releases, waiters, events
}

// decisionLocked 按记录填写判断（rec 可以为 nil）。调用方持有 mu
func (guard *quotaProbeGuard) decisionLocked(key gateKey, rec *quotaProbeKey, verdict quotaProbeVerdict, until time.Time, limit int) quotaProbeDecision {
	decision := quotaProbeDecision{verdict: verdict, key: key, until: until, limit: limit, woke: guard.wokeLocked(key)}
	if rec != nil {
		decision.level, decision.streak, decision.inflight = max(rec.level, 0), rec.streak, rec.inflight()
	}
	return decision
}

// lockedDecision 在 mu 内按当前记录填写判断
func (guard *quotaProbeGuard) lockedDecision(key gateKey, verdict quotaProbeVerdict, until time.Time, limit int) quotaProbeDecision {
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.decisionLocked(key, guard.keys[key], verdict, until, limit)
}

// waitDecision 返回试探进行中的判断：建议 retryHint 后重试
func (guard *quotaProbeGuard) waitDecision(key gateKey, limit int) quotaProbeDecision {
	return guard.lockedDecision(key, quotaProbeWait, guard.clock().Add(guard.params.retryHint), limit)
}

// decide 判断键的一次冷启动（claim 为假时只查询、不领名额，也不领试探票）：
//  1. 功能关闭为 Open
//  2. 到了 sweepEvery 时顺带做到时清理；收回这个键到时的名额（含后台扩容占着的试探票：试探中时第 3 步就返回，不能等第 4 步）
//  3. 闸门在刹车中：暂停中为 Paused（until 为到期时刻）；试探中为 Wait；到期未认领时查询为 Claimable，领时经 AdmitAny 领试探票（Claimed），
//     没领到按闸门的状态为 Wait 或 Paused
//  4. 学习期：收回到时的名额；没有记录为 Open；闸门在第 3 步之后才变化（braking、tripping）时重做第 3 步（最多两次，之后为 Wait）；
//     学习期已结束且没有名额在途时删掉记录、为 Open；名额已满为 Wait；查询为 Claimable，领时占一个名额（Claimed）
//
// 只判断与领名额，不计拦下的次数（P3 的计数经 quotaProbeRun.noteDenied）
func (guard *quotaProbeGuard) decide(key gateKey, claim bool) quotaProbeDecision {
	open := quotaProbeDecision{verdict: quotaProbeOpen, key: key}
	limit := guard.limitValue()
	if limit <= 0 {
		return open
	}
	guard.maybeSweep()
	guard.reclaimKey(key)
	for redo := 0; ; redo++ {
		if guard.gate.engaged.Load() {
			if decision, done := guard.decideGate(key, claim, limit); done {
				return decision
			}
		}
		if guard.stepHook != nil {
			guard.stepHook(key)
		}
		decision, again := guard.decideLearning(key, claim, limit)
		if !again {
			return decision
		}
		if redo >= 2 {
			return guard.waitDecision(key, limit)
		}
	}
}

// reclaimKey 收回键到时的名额（见 reclaimLocked）
func (guard *quotaProbeGuard) reclaimKey(key gateKey) {
	if guard.active.Load() == 0 {
		return
	}
	now := guard.clock()
	guard.mu.Lock()
	rec := guard.keys[key]
	if rec == nil || len(rec.slots) == 0 {
		guard.mu.Unlock()
		return
	}
	releases, waiters, events := guard.reclaimLocked(key, rec, now, nil, nil, nil)
	guard.mu.Unlock()
	guard.finish(releases, waiters, events)
}

// decideGate 为 decide 的第 3 步：done 为假时闸门对这个键正常（或领票时放行而没有票），接着做第 4 步
func (guard *quotaProbeGuard) decideGate(key gateKey, claim bool, limit int) (quotaProbeDecision, bool) {
	for pass := 0; pass < 2; pass++ {
		switch guard.gate.State(key) {
		case gatePaused:
			until := guard.gate.RetryAt(key)
			if pass == 0 && !until.After(guard.clock()) {
				// 两次读取之间恰好到期：再看一次（多半已是到期未认领）
				continue
			}
			return guard.lockedDecision(key, quotaProbePaused, until, limit), true
		case gateProbing:
			return guard.waitDecision(key, limit), true
		case gateExpired:
			if !claim {
				// 只查询时不能调用 AdmitAny：它会领走试探票
				return guard.lockedDecision(key, quotaProbeClaimable, time.Time{}, limit), true
			}
			admit := guard.gate.AdmitAny([]gateKey{key})
			switch {
			case admit.ticket != nil:
				return guard.registerTicket(key, admit, limit)
			case !admit.pass && admit.state == gateProbing:
				return guard.waitDecision(key, limit), true
			case !admit.pass:
				decision := guard.lockedDecision(key, quotaProbePaused, admit.until, limit)
				decision.level = admit.level
				return decision, true
			}
			return quotaProbeDecision{}, false
		default:
			return quotaProbeDecision{}, false
		}
	}
	return guard.lockedDecision(key, quotaProbePaused, guard.clock(), limit), true
}

// registerTicket 记下领到的试探票：记录已被删掉（成功恰好在领票前解除了学习期）时把票交还闸门（没有证据），接着做第 4 步
func (guard *quotaProbeGuard) registerTicket(key gateKey, admit gateDecision, limit int) (quotaProbeDecision, bool) {
	now := guard.clock()
	guard.mu.Lock()
	rec := guard.keys[key]
	if rec == nil {
		guard.mu.Unlock()
		guard.gate.ProbeInconclusive(admit.ticket, "试探没有额度证据（学习期已结束）")
		return quotaProbeDecision{}, false
	}
	slot := &quotaProbeSlot{key: key, rec: rec, gen: guard.gen, ticket: admit.ticket, claimedAt: now}
	rec.slots[slot] = struct{}{}
	decision := guard.decisionLocked(key, rec, quotaProbeClaimed, admit.until, limit)
	decision.slot, decision.ticket, decision.level = slot, true, admit.level
	guard.mu.Unlock()
	return decision, true
}

// decideLearning 为 decide 的第 4 步：again 为闸门在第 3 步之后变化，要重做第 3 步
func (guard *quotaProbeGuard) decideLearning(key gateKey, claim bool, limit int) (decision quotaProbeDecision, again bool) {
	now := guard.clock()
	guard.mu.Lock()
	rec := guard.keys[key]
	if rec == nil {
		guard.mu.Unlock()
		return quotaProbeDecision{verdict: quotaProbeOpen, key: key}, false
	}
	releases, waiters, events := guard.reclaimLocked(key, rec, now, nil, nil, nil)
	switch {
	case rec.braking || rec.tripping:
		again = true
	case !rec.learning(now, guard.params.learnWindow):
		events, waiters = guard.deleteRecordLocked(key, rec, quotaProbeSpan(guard.params.learnWindow)+"内没有每日额度失败", now, events, waiters)
		decision = quotaProbeDecision{verdict: quotaProbeOpen, key: key}
	case rec.probes >= limit:
		decision = guard.decisionLocked(key, rec, quotaProbeWait, now.Add(guard.params.retryHint), limit)
	case !claim:
		decision = guard.decisionLocked(key, rec, quotaProbeClaimable, time.Time{}, limit)
	default:
		rec.probes++
		slot := &quotaProbeSlot{key: key, rec: rec, gen: guard.gen, claimedAt: now}
		rec.slots[slot] = struct{}{}
		decision = guard.decisionLocked(key, rec, quotaProbeClaimed, time.Time{}, limit)
		decision.slot = slot
	}
	guard.mu.Unlock()
	guard.finish(releases, waiters, events)
	return decision, again
}

// maybeSweep 距上一次清理已过 sweepEvery 时做一次（并发调用时只有一个做）
func (guard *quotaProbeGuard) maybeSweep() {
	now := guard.clock().UnixNano()
	next := guard.nextSweep.Load()
	if next != 0 && now < next {
		return
	}
	if !guard.nextSweep.CompareAndSwap(next, now+int64(guard.params.sweepEvery)) {
		return
	}
	guard.sweep()
}

// sweep 做到时清理：闸门的到时解除（试探超过兜底上限、到期后长时间没有请求），收回到时的名额，删掉学习期已结束、没有名额在途、
// 不在刹车中的记录
func (guard *quotaProbeGuard) sweep() {
	if guard == nil {
		return
	}
	guard.gate.Sweep()
	now := guard.clock()
	guard.nextSweep.Store(now.Add(guard.params.sweepEvery).UnixNano())
	guard.mu.Lock()
	var releases []quotaProbeRelease
	var waiters []*dispatchWaiter
	var events []quotaProbeEvent
	for key, rec := range guard.keys {
		releases, waiters, events = guard.reclaimLocked(key, rec, now, releases, waiters, events)
		if !rec.braking && !rec.tripping && !rec.learning(now, guard.params.learnWindow) {
			events, waiters = guard.deleteRecordLocked(key, rec, guard.learningEndedReason(), now, events, waiters)
		}
	}
	guard.mu.Unlock()
	guard.finish(releases, waiters, events)
}

// learningEndedReason 为学习期结束、没有新的每日额度失败时退出的原因（清理与设置关闭时还没清理的记录共用）
func (guard *quotaProbeGuard) learningEndedReason() string {
	return quotaProbeSpan(guard.params.learnWindow) + "内没有每日额度失败"
}

// onGateEvents 接收闸门的状态变化（在闸门放锁之后、调用方的协程里）：记录的 braking 与级别随之同步；试探失败记为每日额度失败的时刻；
// 解除时保留级别的回到学习期（resumedAt，再学习 learnWindow），不保留级别的（到期后长时间没有请求、设置关闭）删掉记录。
// 没有记录的键（成功已删掉）忽略。领票之外的变化都广播唤醒排队的请求，并唤醒登记在这个键上的等待者：进入暂停、试探失败与删掉记录时
// 全部唤醒（被挡的选号立即按暂停返回，或不再受限），回到学习期时按到达先后、每个空着的名额唤醒一个（见 freeLocked）
func (guard *quotaProbeGuard) onGateEvents(events []gateEvent) {
	limit := guard.limitValue()
	guard.mu.Lock()
	wake := false
	var waiters []*dispatchWaiter
	var out []quotaProbeEvent
	for _, event := range events {
		rec := guard.keys[event.key]
		if rec == nil {
			continue
		}
		switch event.kind {
		case gateTripped:
			rec.braking, rec.level = true, event.level
			wake = true
			waiters = guard.openLocked(event.key, waiters)
			out = guard.event(out, quotaProbeEvent{kind: quotaProbeTripped, key: event.key, at: event.at, until: event.until,
				level: event.level, streak: rec.streak, inflight: rec.inflight()})
		case gateProbeClaimed:
			rec.braking = true
		case gateProbeFailed:
			rec.braking, rec.level, rec.lastDaily = true, event.level, event.at
			guard.concludeTicketsLocked(rec)
			wake = true
			waiters = guard.openLocked(event.key, waiters)
			out = guard.event(out, quotaProbeEvent{kind: quotaProbeProbeFailed, key: event.key, at: event.at, until: event.until,
				level: event.level, streak: rec.streak, inflight: rec.inflight()})
		case gateReleased:
			guard.concludeTicketsLocked(rec)
			wake = true
			out = guard.event(out, quotaProbeEvent{kind: quotaProbeReleased, key: event.key, at: event.at, until: event.until,
				why: event.why, level: event.level, streak: rec.streak, inflight: rec.inflight(), pause: true})
			if event.levelKept {
				rec.braking, rec.resumedAt = false, event.at
				waiters = guard.freeLocked(event.key, limit-rec.probes, waiters)
			} else {
				out, waiters = guard.deleteRecordLocked(event.key, rec, event.why, event.at, out, waiters)
			}
		}
	}
	guard.mu.Unlock()
	if wake {
		guard.wakeUp()
	}
	signalAll(waiters)
	guard.emit(out)
}

// observeDaily 记该键一次不是冷启动的每日类额度失败：没有记录时进入学习期，有记录时刷新最近一次每日额度失败的时刻
func (guard *quotaProbeGuard) observeDaily(key gateKey) {
	if guard.limitValue() <= 0 {
		return
	}
	now := guard.clock()
	guard.mu.Lock()
	// 锁内再看一次：设置关闭先改上限、再在锁内清掉记录，这里不会在清掉之后又建一条
	if guard.limit.Load() <= 0 {
		guard.mu.Unlock()
		return
	}
	var events []quotaProbeEvent
	rec := guard.keys[key]
	if rec == nil {
		rec, events = guard.newRecordLocked(key, now, events)
	}
	rec.lastDaily = now
	guard.mu.Unlock()
	guard.emit(events)
}

// observeSuccess 记该键的一次成功（收到首个上游事件，含排查与指定账号的请求）：退出学习期（连续失败与级别清掉），刹车中即解除；
// 有变化时广播唤醒排队的请求，并唤醒登记在这个键上的全部等待者（键不再受限）。返回是否有变化
func (guard *quotaProbeGuard) observeSuccess(key gateKey) bool {
	if guard == nil || guard.active.Load() == 0 && !guard.gate.engaged.Load() {
		return false
	}
	now := guard.clock()
	guard.mu.Lock()
	var events []quotaProbeEvent
	var waiters []*dispatchWaiter
	rec := guard.keys[key]
	if rec != nil {
		events, waiters = guard.deleteRecordLocked(key, rec, "成功", now, events, waiters)
	}
	guard.mu.Unlock()
	released := guard.gate.Succeeded(key, "成功")
	changed := rec != nil || released
	if changed {
		guard.wakeUp()
	}
	signalAll(waiters)
	guard.emit(events)
	return changed
}

// coldFailure 记该键一次冷启动账号的每日类额度失败（slot 为这次冷启动占的名额或试探票，可以为 nil）：连续失败 +1、名额出结论
// （学习期名额空出时最后按到达先后唤醒登记在这个键上的一个等待者，见 freeLocked；进入暂停时闸门的通知唤醒全部，见 onGateEvents）；
// 试探票为试探失败（暂停翻倍；票已作废时按下面的规则）；否则连续失败达到 tripStreak 且不在刹车中时进入暂停
// （级别：建立记录以来没有暂停过为 0，否则上一段 +1，不超过 maxLevel）。没有记录时先进入学习期
func (guard *quotaProbeGuard) coldFailure(slot *quotaProbeSlot, key gateKey) quotaProbeFailure {
	var out quotaProbeFailure
	if guard == nil {
		return out
	}
	now := guard.clock()
	guard.mu.Lock()
	if guard.limit.Load() <= 0 {
		guard.concludeLocked(slot)
		guard.mu.Unlock()
		return out
	}
	var events []quotaProbeEvent
	rec := guard.keys[key]
	if rec == nil {
		rec, events = guard.newRecordLocked(key, now, events)
	}
	rec.lastDaily = now
	rec.streak++
	// P3：这次失败新建的记录，进入学习期的事件带上加一之后的连续失败（onChange 为 nil 时 events 为空）
	if n := len(events); n > 0 && events[n-1].kind == quotaProbeLearningStarted {
		events[n-1].streak = rec.streak
	}
	out.streak = rec.streak
	var ticket *gateTicket
	var waiters []*dispatchWaiter
	if slot != nil && guard.concludeLocked(slot) {
		if slot.ticket != nil {
			ticket = slot.ticket
		} else {
			// 学习期名额空出：进入暂停时（下面 Trip 之后）被挡的选号醒来即按暂停处理，否则去领这个名额
			waiters = guard.freeLocked(key, 1, waiters)
		}
	}
	tripLevel := -1
	if ticket == nil {
		tripLevel = guard.tripLevelLocked(rec)
	}
	guard.mu.Unlock()
	guard.emit(events)
	if ticket != nil {
		if until, ok := guard.gate.ProbeFailed(ticket); ok {
			guard.mu.Lock()
			out.level = max(rec.level, 0)
			guard.mu.Unlock()
			out.paused, out.until, out.pause = true, until, until.Sub(now)
			return out
		}
		// 票已作废（试探超过兜底上限已解除等）：按连续失败的规则
		guard.mu.Lock()
		if guard.keys[key] == rec {
			tripLevel = guard.tripLevelLocked(rec)
		}
		guard.mu.Unlock()
	}
	if tripLevel >= 0 {
		if event, ok := guard.trip(key, rec, tripLevel); ok {
			out.paused, out.until, out.pause, out.level = true, event.until, event.until.Sub(event.at), event.level
		}
	}
	signalAll(waiters)
	return out
}

// tripLevelLocked 判断记录是否进入暂停：连续失败达到 tripStreak、不在刹车中也不在 Trip 中时置 tripping 并返回级别，否则返回 -1。调用方持有 mu
func (guard *quotaProbeGuard) tripLevelLocked(rec *quotaProbeKey) int {
	if rec.streak < guard.params.tripStreak || rec.braking || rec.tripping {
		return -1
	}
	rec.tripping = true
	if rec.level < 0 {
		return 0
	}
	return min(rec.level+1, guard.params.maxLevel)
}

// trip 在放锁之后让闸门进入暂停，再清掉 tripping：期间成功已删掉这条记录时立即解除（暂停成立前已有成功），返回是否成立了暂停
func (guard *quotaProbeGuard) trip(key gateKey, rec *quotaProbeKey, level int) (gateEvent, bool) {
	if guard.tripHook != nil {
		guard.tripHook(key)
	}
	event, ok := guard.gate.Trip(key, level)
	guard.mu.Lock()
	rec.tripping = false
	stale := guard.keys[key] != rec
	guard.mu.Unlock()
	if stale && ok {
		guard.gate.Succeeded(key, "暂停成立前已有成功")
		return event, false
	}
	return event, ok
}

// current 判断名额仍有效：还没有出结论、也不是关闭功能（setLimit(0)）之前的旧名额
func (guard *quotaProbeGuard) current(slot *quotaProbeSlot) bool {
	if guard == nil || slot == nil {
		return false
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return !slot.concluded && slot.gen == guard.gen
}

// conclude 给名额出结论：success 为成功（名额作废，之后由 observeSuccess 退出学习期、解除刹车），否则同 release（没有额度证据）。
// 返回名额这次出了结论
func (guard *quotaProbeGuard) conclude(slot *quotaProbeSlot, success bool) bool {
	if guard == nil || slot == nil {
		return false
	}
	if !success {
		return guard.release(slot, "没有额度证据")
	}
	guard.mu.Lock()
	ok := guard.concludeLocked(slot)
	guard.mu.Unlock()
	return ok
}

// release 放开名额（没有额度证据，why 为原因）：学习期名额 probes 减一，试探票交还闸门（解除暂停、级别保留，广播与唤醒见 onGateEvents），
// 后台扩容占着的从 marks 里去掉；空出的学习期名额与后台扩容名额不广播，只按到达先后唤醒登记在这个键上的一个等待者（见 freeLocked）。
// 旧名额（记录已删、设置已关闭）或已出过结论时什么也不做，返回假
func (guard *quotaProbeGuard) release(slot *quotaProbeSlot, why string) bool {
	return guard.releaseSlot(slot, why, false)
}

// releaseSlot 为 release 的实现：markOnly 为真时只放开还没有被请求用上的后台扩容名额
func (guard *quotaProbeGuard) releaseSlot(slot *quotaProbeSlot, why string, markOnly bool) bool {
	if guard == nil || slot == nil {
		return false
	}
	now := guard.clock()
	guard.mu.Lock()
	if markOnly && !slot.background {
		guard.mu.Unlock()
		return false
	}
	current := guard.concludeLocked(slot)
	var events []quotaProbeEvent
	var waiters []*dispatchWaiter
	if current {
		rec := slot.rec
		events = guard.event(events, quotaProbeEvent{kind: quotaProbeReleased, key: slot.key, at: now, why: why, level: rec.level,
			streak: rec.streak, inflight: rec.inflight()})
		if slot.ticket == nil {
			waiters = guard.freeLocked(slot.key, 1, waiters)
		}
	}
	guard.mu.Unlock()
	if !current {
		return false
	}
	var releases []quotaProbeRelease
	if slot.ticket != nil {
		releases = append(releases, quotaProbeRelease{ticket: slot.ticket, why: why})
	}
	guard.finish(releases, waiters, events)
	return true
}

// claimExpansion 为选号发起的后台扩容领名额（学习期名额或试探票）：领到时记在账号上（marks，第一次被这个键用上时归那次尝试，见 adoptMark），
// done 在扩容结束时调用：没有启动 Worker 时（不论什么错误）放开名额（唤醒规则同 release：发起扩容的选号领到了名额、没有登记，
// 不会被自己的放开唤醒），启动了记下就绪的时刻（之后 markIdle 内没有用上即收回）；不受限时放行、done 为 nil；试探进行中或暂停中不放行
func (guard *quotaProbeGuard) claimExpansion(key gateKey, account string) (ok bool, done func(error), decision quotaProbeDecision) {
	decision = guard.decide(key, true)
	switch decision.verdict {
	case quotaProbeOpen:
		return true, nil, decision
	case quotaProbeClaimed:
	default:
		return false, nil, decision
	}
	slot := decision.slot
	guard.mu.Lock()
	if !slot.concluded && slot.gen == guard.gen {
		slot.background, slot.account = true, account
		guard.marks[account] = append(guard.marks[account], slot)
		guard.markCount.Add(1)
	}
	guard.mu.Unlock()
	done = func(err error) {
		if err != nil {
			guard.releaseSlot(slot, "后台扩容没有启动 Worker："+quotaProbeReasonText(err), true)
			return
		}
		now := guard.clock()
		guard.mu.Lock()
		if slot.background && !slot.concluded {
			slot.readyAt = now
		}
		guard.mu.Unlock()
	}
	return true, done, decision
}

// adoptMark 取走后台扩容为这个键占在账号上的名额（这次尝试就是它的试探）；同一账号上别的键（其他模型或号池）占的名额放开（没有额度证据）。
// 没有时为 nil
func (guard *quotaProbeGuard) adoptMark(key gateKey, account string) *quotaProbeSlot {
	if guard == nil || guard.markCount.Load() == 0 {
		return nil
	}
	now := guard.clock()
	guard.mu.Lock()
	list := guard.marks[account]
	if len(list) == 0 {
		guard.mu.Unlock()
		return nil
	}
	delete(guard.marks, account)
	guard.markCount.Add(-int64(len(list)))
	var mine *quotaProbeSlot
	var releases []quotaProbeRelease
	var waiters []*dispatchWaiter
	var events []quotaProbeEvent
	const why = "后台扩容的账号先被其他模型或号池的请求用了"
	for _, slot := range list {
		slot.background = false
		if mine == nil && slot.key == key && !slot.concluded && slot.gen == guard.gen {
			mine = slot
			continue
		}
		if !guard.concludeLocked(slot) {
			continue
		}
		if slot.ticket != nil {
			releases = append(releases, quotaProbeRelease{ticket: slot.ticket, why: why})
		} else {
			waiters = guard.freeLocked(slot.key, 1, waiters)
		}
		rec := slot.rec
		events = guard.event(events, quotaProbeEvent{kind: quotaProbeReleased, key: slot.key, at: now, why: why, level: rec.level,
			streak: rec.streak, inflight: rec.inflight()})
	}
	guard.mu.Unlock()
	guard.finish(releases, waiters, events)
	return mine
}

// noteBlocked 记一次被挡下的选号（P3 的计数；P2 里 onChange 为 nil，什么也不做）
func (guard *quotaProbeGuard) noteBlocked(decision quotaProbeDecision) {
	if guard == nil || guard.onChange == nil {
		return
	}
	guard.emit([]quotaProbeEvent{{kind: quotaProbeBlocked, key: decision.key, at: guard.clock(), until: decision.until,
		level: decision.level, streak: decision.streak, inflight: decision.inflight, verdict: decision.verdict}})
}

// setLimit 应用 QUOTA_PROBE_LIMIT（不校验范围：配置载入与管理页保存时校验，负数按 0），返回是否变化与随之解除的学习期或暂停数：
// 改为 0 时先改上限（之后的 Trip 读到闸门已关闭）、解除全部暂停，再清掉全部记录与名额（代 +1，旧名额作废）；改为其他值时进行中的状态不变，
// 调低时新的名额等在途的降到上限以下。变化时广播唤醒排队的请求，并唤醒全部键上登记的等待者（按新的设置重新判断）
func (guard *quotaProbeGuard) setLimit(limit int) (changed bool, released int) {
	limit = max(limit, 0)
	guard.settingsMu.Lock()
	defer guard.settingsMu.Unlock()
	old := guard.limit.Swap(int64(limit))
	changed = old != int64(limit)
	if limit == 0 {
		released = guard.gate.ClearAll("设置关闭")
		now := guard.clock()
		guard.mu.Lock()
		for _, rec := range guard.keys {
			if rec.learning(now, guard.params.learnWindow) {
				released++
			}
			for slot := range rec.slots {
				slot.concluded, slot.background = true, false
			}
		}
		for _, list := range guard.marks {
			for _, slot := range list {
				slot.concluded, slot.background = true, false
			}
		}
		cleared := len(guard.keys) > 0
		var exits map[gateKey]quotaProbeExit
		if guard.onChange != nil {
			// 退出原因与上面的解除数一致：仍在学习期的计入解除数、为设置关闭；学习期已结束、还没等到清理的不计入，按清理的原因退出
			exits = make(map[gateKey]quotaProbeExit, len(guard.keys))
			for key, rec := range guard.keys {
				why := quotaProbeSettingsOff
				if !rec.learning(now, guard.params.learnWindow) {
					why = guard.learningEndedReason()
				}
				exits[key] = quotaProbeExit{streak: rec.streak, why: why}
			}
		}
		clear(guard.keys)
		clear(guard.marks)
		guard.gen++
		guard.active.Store(0)
		guard.markCount.Store(0)
		var events []quotaProbeEvent
		if cleared || released > 0 {
			events = guard.event(events, quotaProbeEvent{kind: quotaProbeCleared, at: now, why: "设置关闭", inflight: released, exits: exits})
		}
		guard.mu.Unlock()
		guard.emit(events)
	}
	if changed {
		guard.wakeUp()
		signalAll(guard.openAll())
	}
	return changed, released
}

// openAll 撤掉全部键上被挡下冷启动的登记并返回这些等待者（设置变化：都按新的设置重新判断，放锁之后唤醒；只被挡下后台扩容的留着，
// 见 openParkedLocked）
func (guard *quotaProbeGuard) openAll() []*dispatchWaiter {
	guard.mu.Lock()
	defer guard.mu.Unlock()
	guard.wakeSeq++
	guard.wokeAll = guard.wakeSeq
	var waiters []*dispatchWaiter
	for key := range guard.parked {
		waiters = guard.openParkedLocked(key, waiters)
	}
	return waiters
}

// snapshot 返回在学习期或刹车中的键（按进入学习期的时刻、号池与模型排序）：state 为 learning、paused、expired 或 probing，
// until 为学习期结束或暂停到期
func (guard *quotaProbeGuard) snapshot() []quotaProbeKeyStatus {
	if guard == nil {
		return nil
	}
	gates := make(map[gateKey]gateStatus)
	for _, status := range guard.gate.Snapshot() {
		gates[status.key] = status
	}
	now := guard.clock()
	limit := guard.limitValue()
	guard.mu.Lock()
	statuses := make([]quotaProbeKeyStatus, 0, len(guard.keys))
	for key, rec := range guard.keys {
		status := quotaProbeKeyStatus{key: key, since: rec.since, level: max(rec.level, 0), streak: rec.streak,
			inflight: rec.inflight(), limit: limit}
		if gate, ok := gates[key]; ok {
			status.until = gate.until
			switch gate.state {
			case gateProbing:
				status.state = "probing"
			case gateExpired:
				status.state = "expired"
			default:
				status.state = "paused"
			}
		} else if rec.learning(now, guard.params.learnWindow) {
			status.state, status.until = "learning", rec.learnUntil(guard.params.learnWindow)
		} else {
			continue
		}
		statuses = append(statuses, status)
	}
	guard.mu.Unlock()
	slices.SortFunc(statuses, func(a, b quotaProbeKeyStatus) int {
		return cmp.Or(a.since.Compare(b.since), cmp.Compare(a.key.partition, b.key.partition), cmp.Compare(a.key.model, b.key.model))
	})
	return statuses
}

// quotaProbeReasonLimit 为日志里其他失败原因的最多字数
const quotaProbeReasonLimit = 60

// quotaProbeReasonText 把错误压成不超过 quotaProbeReasonLimit 个字的一段
func quotaProbeReasonText(err error) string {
	reason := []rune(progressReason(err))
	if len(reason) > quotaProbeReasonLimit {
		reason = append(reason[:quotaProbeReasonLimit], '…')
	}
	return string(reason)
}
