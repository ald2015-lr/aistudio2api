package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 首个事件之前的等待：响应头扣到首个事件或 50 秒，响应头已写出（200 已发出）、还没有内容时继续等，不提前放弃；工具续调排在新问题前面，并且可以等得更久。
//
// 流式请求的响应头一旦写出，之后的错误只能放进流里：前面的中转已经收到 200，不会退款也不会重试，客户端那边整次对话中断。原先主用模型只扣到
// 排队上限加 5 秒、其他模型只在尝试进行中扣住，尝试跨过这个时刻才失败、随后号池又忙时，错误就成了 200 之后的流内 429；而响应头写出之后，
// 请求仍按原来的排队上限与换号上限立即结束，明明还有十几分钟的首事件前期限可用。另外，工具续调（客户端把函数结果送回来接着生成，
// aistudio.FollowUpRequest，含用文字协议调工具的客户端）原先与新问题一起先到先得，等满排队上限就 429，整条工具链作废，前面几步白做。现在：
//   - 带排队上限的运行从开始就扣住流式响应头（pin，见 aistudio.StreamStartHold.Pin），只受 API 层 50 秒的总上限约束：号池侧的失败尽量以
//     HTTP 状态返回。首个事件来得慢的请求随之晚一些才收到响应头；
//   - 新问题的响应头还没写出时，排队截止、换号上限与结束的时刻都不变，只有等每日额度重置时例外（见下）；
//   - 工具续调与响应头已写出的请求（受保护的）在等待队列里排在新问题前面（见 dispatch.go）；
//   - 工具续调不按排队上限结束，排到分界线（line：响应头总上限与首事件前期限中较早的一个之前 5 秒，不早于配置的排队上限；一般为到达后 45 秒），
//     那时要一个占位（stay）：有占位就继续排队，最晚到首事件前期限之前 1 分钟（lastTurn），没有占位就以 HTTP 429 结束。其他模型按出口限速
//     排队时同样如此，不按出口排队自己的 30 秒上限结束。整个请求只有一条分界线，抵扣（现场冷启动等）不延后它；
//   - 新问题的响应头已写出、还没有交出任何事件时，到了排队截止时间同样要一个占位，没有占位就照原来在流内报错；
//   - 以额度不足、候选全部冷却、出口限速、等额度试探结果、租约账号发出前已冷却或模型过载结束时，等一会儿用同一个模型再来一轮（again，一轮为完整走一次
//     generateForModel；模型过载只再来一轮）：响应头已写出的请求都可以；工具续调在响应头写出之前也可以，下一轮最晚在分界线前 10 秒开始的不占位，
//     结果多半还能是 HTTP 状态；更晚的要越过分界线（crossing），取一个占位、等到恢复，响应头在 50 秒时按 200 写出：工具链断了前几步的钱就白花了。
//     越过只给一次机会（crossed）、等恢复最多 2 分钟，之后与在分界线拿到占位的一样接着排到最晚一轮；号池多半已经用完时（futile）与期限太短时
//     （crossable）不越过，照原规则以 HTTP 429 结束；
//   - 每日额度重置（aistudio.NextQuotaDay）就在眼前、那时有已启动的候选一起恢复时，等到重置，不返回 429（nearReset）：新问题最多提前 3 分钟，
//     在到了排队截止时间或遇到候选全部冷却时判断；工具续调最多提前 5 分钟，遇到候选全部冷却时判断（到分界线时本来就可以占位）。重置早于分界线
//     5 秒以上的不占位，排到分界线为止，仍以 HTTP 状态结束；否则要一个占位。
//
// 占位限制过了截止时间还在等的请求数：按（号池，模型）计数，取得租约或请求结束时归还。数量为槽位数 × 时间 ÷ 一个槽位平均多久接一个请求
// （poolWaitSlotTime），与最近 2 分钟实际放行的速度 × 时间（poolWaitRateLimit）取较多的，这段时间内每日额度重置的另加那时恢复的槽位数，限制在 2 到 100。
// 持有过占位的请求取得租约、这次尝试失败又要排队时，重新取不看上限（placedOnce）：等得最久、钱多半已经花了的请求不被后来的挤掉。响应头已写出的请求钱已经花了，按到最晚一轮为止能轮到多少个
// 给；工具续调按 5 分钟内（poolWaitPlaceWait）能轮到多少个给：等得更久，用户多半会按停止，而那时停止照样扣费。等重置的新问题只在用掉的占位不到恢复的
// 槽位的三分之二时才给，其余留给工具续调。
//
// MODEL_FALLBACKS 改用的目标模型的运行：工具续调与响应头已写出的请求在目标模型上同样排在新问题前面、可以占位（forTarget，占位与组按目标模型计），
// 响应头照样扣住；再来一轮、轮数与扣住还看源模型的那一份。新问题的目标模型运行按目标自己的排队上限。
// 不套用优先、占位与再来一轮的（只扣住响应头，或与原先完全相同）：指定账号的请求、long- 的续写运行、带着续写状态的运行、没有排队上限
// （OTHER_QUEUE_WAIT=0）与不排队（主用模型的排队上限为 0）的请求。配置的排队上限本身大于 45 秒的
// 新问题到配置的上限结束，不占位；响应头写出之后改用的目标模型按目标自己的上限算（target.attach），目标的上限不大于 45 秒时在那里照样占位。非流式请求没有先写出的响应头：新问题与原先相同，工具续调同样排到分界线、有占位就接着排，始终以 HTTP 状态结束

const (
	// poolWaitHeaderMax 为 API 层扣住流式响应头的总上限（api 包的 streamStartHoldMax），poolWaitLineMargin 为最后一次复查与写出错误要的时间：
	// 两者之差（45 秒）为工具续调的分界线；配置的排队上限比它大时，新问题的排队超限本来就晚于写出响应头，到配置的上限就结束
	poolWaitHeaderMax  = 50 * time.Second
	poolWaitLineMargin = primaryStreamStartGrace
	// poolWaitTurnMargin 为首事件前期限（REQUEST_TIMEOUT）之前留给最后一次发送等首个事件的时间：再晚发出的请求等不到首个事件
	poolWaitTurnMargin = time.Minute
	// poolWaitRerunMargin 为响应头还没写出的工具续调不占位地再来一轮时，下一轮的开始最晚要早于分界线多久（更晚的要越过分界线，见 crossable）
	poolWaitRerunMargin = 10 * time.Second
	// poolWaitCrossMin 为响应头还没写出的工具续调越过分界线等下去（占位、50 秒时先回 200）的前提：最晚一轮比写出响应头至少晚这么久。
	// 期限很短时只多等十来秒，却把可退款的 HTTP 429 换成照样计费的流内 429
	poolWaitCrossMin = time.Minute
	// poolWaitCrossWait 为越过分界线等恢复时最多等多久：短冷却（裸限流第一档 30 秒、分钟限额、出口限速）都在它之内；更久的（第二档 5 分钟起）
	// 多半就是额度用完，等到了照样失败
	poolWaitCrossWait = 2 * time.Minute
	// poolWaitYieldMax 为新问题让路时，同一个账号一直空着多久之后照常取它（见 dispatch.go 的 idleAged 与 runtime.go 的 acquireLease）：受保护的请求
	// 能用它时调度当即唤醒它，没有调度信号的空出它的每秒复查也会在 1 秒内取走；过了这么久还空着，多半是它用不上（例如它排除了这个账号，或这次选号里
	// 这个账号现场启动失败过），新问题照常取
	poolWaitYieldMax = 2 * time.Second
	// poolWaitPlaceWait 为工具续调占位时预计多久之内能轮到
	poolWaitPlaceWait = 5 * time.Minute
	// poolWaitSlotTime 为一个槽位平均多久接一个请求（一次较长的生成，另加余量）
	poolWaitSlotTime = 5 * time.Minute
	// poolWaitFreshReset 为响应头还没写出的新问题最多提前多久开始等每日额度重置（工具续调为 poolWaitPlaceWait）
	poolWaitFreshReset = 3 * time.Minute
	// poolWaitPlacesMin、poolWaitPlacesMax 为占位数的下限与上限
	poolWaitPlacesMin = 2
	poolWaitPlacesMax = 100
	// poolWaitRateWindow 为按实测放行速度算占位数时看多久之内的放行（见 poolWaitRateLimit），poolWaitRateKeep 为每个（号池，模型）最多记多少次
	poolWaitRateWindow = 2 * time.Minute
	poolWaitRateKeep   = 512
	// poolWaitRounds 为发往过上游的一轮结束后最多再来的轮数，相邻两轮的间隔从 poolWaitRoundDelay 起每次加倍（5、10、20 秒）
	poolWaitRounds     = 3
	poolWaitRoundDelay = 5 * time.Second
	// poolWaitRecoverMin 为等候选恢复的一轮至少等多久：冷却到期没有调度信号，恢复时刻已过时也不立即重来。排满出口排队上限、一次都没发出去的一轮
	// 之后也只隔这么久
	poolWaitRecoverMin = time.Second
	// poolWaitJitter 为再来一轮之前的随机延后上限，错开同时结束的请求；poolWaitResetJitter 为等每日额度重置的一轮的上限：等着它的请求都在同一刻恢复
	poolWaitJitter      = 500 * time.Millisecond
	poolWaitResetJitter = 2 * time.Second
)

// poolWaitPlaces 为各（号池，模型）正在使用的占位数（挂在 trackedService 上，零值可用）；减到 0 时删掉键。served 为最近放行（首个事件已到、开始转发）
// 的时刻，按到达先后，只留 poolWaitRateWindow 之内的、最多 poolWaitRateKeep 个
type poolWaitPlaces struct {
	mu     sync.Mutex
	used   map[string]int
	served map[string][]time.Time
}

// take 在用掉的占位少于 limit 时取一个（keep 为真时不看上限：已经持有过占位的请求失败回来重新排队，见 poolWait.placedOnce）；used 为取到之后
// （没取到时为当前）用掉的占位数
func (places *poolWaitPlaces) take(key string, limit int, keep bool) (used int, ok bool) {
	places.mu.Lock()
	defer places.mu.Unlock()
	if places.used[key] >= limit && !keep {
		return places.used[key], false
	}
	if places.used == nil {
		places.used = make(map[string]int)
	}
	places.used[key]++
	return places.used[key], true
}

// serve 记一次放行（首个事件已到、开始转发），占位数据此按实测放行速度算（见 poolWait.take）
func (places *poolWaitPlaces) serve(key string, now time.Time) {
	places.mu.Lock()
	defer places.mu.Unlock()
	times := places.served[key]
	stale := 0
	for stale < len(times) && now.Sub(times[stale]) > poolWaitRateWindow {
		stale++
	}
	times = append(times[stale:], now)
	if len(times) > poolWaitRateKeep {
		times = times[len(times)-poolWaitRateKeep:]
	}
	if places.served == nil {
		places.served = make(map[string][]time.Time)
	}
	places.served[key] = times
}

// recent 返回最近 poolWaitRateWindow 之内放行的个数
func (places *poolWaitPlaces) recent(key string, now time.Time) int {
	places.mu.Lock()
	defer places.mu.Unlock()
	count := 0
	for _, at := range places.served[key] {
		if now.Sub(at) <= poolWaitRateWindow {
			count++
		}
	}
	return count
}

// release 归还一个占位
func (places *poolWaitPlaces) release(key string) {
	places.mu.Lock()
	defer places.mu.Unlock()
	if places.used[key]--; places.used[key] <= 0 {
		delete(places.used, key)
	}
}

// poolWait 为一个客户端请求在首个事件之前的等待状态：generateWithRetry 建一份，各轮共用；只在请求 goroutine 里使用，不加锁。
// nil 安全：没有它的调用（测试直接调用 generateForModel 等）与原先相同
type poolWait struct {
	service *trackedService
	// followUp 为请求是工具续调
	followUp bool
	// hold 为流式请求写出响应头前的等待延长记录（非流式请求为 nil）
	hold *aistudio.StreamStartHold
	// key 为占位计数与等待队列分组的键（号池与模型），pool、model 为其中的号池与模型 ID（号池级限流按它们查，见 futile）；startedAt 为请求到达的时刻，
	// line 为工具续调的分界线，lastTurn 为最晚还能开始一次发送的时刻（首事件前期限之前 1 分钟；没有期限时为零值）
	key       string
	pool      aistudio.PoolScope
	model     string
	startedAt time.Time
	line      time.Time
	lastTurn  time.Time
	// budget 为源模型的排队预算，order 为请求的到达序号：第一轮创建，之后各轮沿用（整个请求只有一个到达时间，再来一轮排回原来的位置）
	budget *leaseWaitBudget
	order  uint64
	// attached 为能占位与再来一轮（见 attach）；queued 为挂到了排队预算上（attach 调用过：预算有排队上限、不是指定账号的请求），上限大于 45 秒的
	// 新问题 queued 为真、attached 为假
	attached, queued bool
	// pinned 为已扣住响应头（改用其他模型时撤销）
	pinned bool
	// place 为持有占位，placedOnce 为持有过占位（取得租约时归还，这次尝试失败、又要排队时重新取不看上限：等得最久、钱多半已经花了的请求不被后来的挤掉）；
	// full 为最近一次没取到占位时的“已用/上限”（写进排队超限一行）；waitsReset 为不占位地等过每日额度重置：排队截止时间不早于分界线
	place      bool
	placedOnce bool
	full       string
	waitsReset bool
	// rounds 为发往过上游的一轮结束后已再来的轮数，overloadRound 为已因模型过载再来过一轮，fellBack 为已按 MODEL_FALLBACKS 走过一次，crossed 为已越过
	// 一次分界线（不论那一轮发没发往上游，见 again）
	rounds        int
	overloadRound bool
	fellBack      bool
	crossed       bool
	// crossUntil 为越过那一次等恢复的期限（越过时的时刻加 poolWaitCrossWait）：避开受限出口时，之后没发往上游、只因未受限出口上的候选还在冷却
	// 结束的一轮在这之前接着等（见 again）
	crossUntil time.Time
	// sent 为上一次再来一轮之后取得过租约（发往过上游，改用的目标模型的运行同样算），rejected 不为 nil 时为那之后以出口原因在本地结束的选号所在的出口
	// （见 noteLocalReject）：leased 与 again 更新
	sent     bool
	rejected *string
	// source 为改用的目标模型那一份的源模型等待状态（见 forTarget），源模型自己为 nil
	source *poolWait
	// slots 返回能服务该模型、已启动、没冷却的槽位数（选号每轮复查时更新，要占位时才计算）；没有选过号时为 nil
	slots func() int
	// recovering 返回每日额度重置（参数为重置的时刻）时恢复的槽位数：已启动、对该模型冷却到那时的候选；与 slots 同时更新，要等重置时才计算
	recovering func(reset time.Time) int
	// outside 返回下一轮选号的候选里不在 blocked 出口上、现在可用或在 by 之前恢复、接得上的账号（只用来看有没有，见 egressUsable、egressBlocked
	// 与 runtime.go 的 acquireLease）；与 slots 同时更新，Build 试探的选号不更新。fileBound 为这次选号绑定了文件（outside 恒为空：下一轮照样只能用那个账号）
	outside   func(blocked map[string]struct{}, by time.Time) []string
	fileBound bool
	// avoid 为以出口限流结束的一轮之后再来了一轮、当时未受限的出口上有接得上的候选（见 again）：之后的选号只用这些候选（见 avoids）
	avoid bool
	// note 写一行请求进度（WARN，排查记录同样记下）
	note func(message string)
}

type poolWaitKey struct{}

// withPoolWait 给生成请求的上下文挂上首个事件之前的等待状态，返回的函数在请求结束时归还占位（取消、出错与 panic 时同样要调用）
func (service *trackedService) withPoolWait(
	requestCtx context.Context, clientCtx context.Context, request aistudio.GenerateRequest,
) (context.Context, func()) {
	trace := aistudio.TraceFromContext(requestCtx)
	now := time.Now()
	pool := aistudio.PoolScopeFromContext(requestCtx)
	pw := &poolWait{
		service: service, followUp: aistudio.FollowUpRequest(request), hold: aistudio.StreamStartHoldFromContext(clientCtx),
		startedAt: now, line: now.Add(poolWaitHeaderMax - poolWaitLineMargin),
		key: pool.String() + "\x00" + normalizeGuardModel(request.Model), pool: pool,
		model: strings.TrimPrefix(strings.TrimSpace(request.Model), "models/"),
		note: func(message string) {
			trace.Note(message)
			service.requests.logRequestProgress(request.ID, "service", "WARN", message)
		},
	}
	if left, ok := pw.hold.CapRemaining(now); ok {
		pw.line = now.Add(left - poolWaitLineMargin)
	}
	if deadline, ok := requestCtx.Deadline(); ok {
		pw.line = earlierTime(pw.line, deadline.Add(-poolWaitLineMargin))
		pw.lastTurn = deadline.Add(-poolWaitTurnMargin)
	}
	return context.WithValue(requestCtx, poolWaitKey{}, pw), pw.release
}

// poolWaitFrom 返回请求上下文里的等待状态；没有时为 nil
func poolWaitFrom(ctx context.Context) *poolWait {
	pw, _ := ctx.Value(poolWaitKey{}).(*poolWait)
	return pw
}

// requestBudget 返回源模型的排队预算：第一轮创建，之后各轮沿用同一份（截止时间、抵扣与尝试次数接着算，不会每轮又多出一份排队上限）
func (pw *poolWait) requestBudget(create func() *leaseWaitBudget) *leaseWaitBudget {
	if pw == nil {
		return create()
	}
	if pw.budget == nil {
		pw.budget = create()
	}
	return pw.budget
}

// withQueueOrder 给选号上下文挂上到达序号：源模型的运行（source）第一轮取一个，之后各轮沿用，再来一轮排回原来的位置；改用的目标模型有自己的
// 等待状态时（forTarget）同样沿用源模型的到达序号，其余目标模型的运行与 long- 的续写运行照旧各取一个新的
func (pw *poolWait) withQueueOrder(ctx context.Context, source bool) context.Context {
	if pw == nil || !source {
		return withDispatchOrder(ctx)
	}
	if pw.order == 0 {
		pw.order = dispatchOrders.Add(1)
	}
	return context.WithValue(ctx, dispatchOrderKey{}, pw.order)
}

// attach 把等待状态挂到源模型的排队预算上（budget 有排队上限、不是指定账号的请求时调用）：请求编进等待队列的组，能占位与再来一轮；分界线不早于配置的
// 排队上限。配置的排队上限大于 45 秒的新问题排队超限本来就晚于写出响应头，照配置的上限结束，只编进组
func (pw *poolWait) attach(budget *leaseWaitBudget) {
	if pw == nil {
		return
	}
	budget.pw = pw
	pw.queued = true
	pw.attached = pw.followUp || budget.limit <= poolWaitHeaderMax-poolWaitLineMargin
	pw.line = laterTime(pw.line, pw.startedAt.Add(budget.limit))
}

// forTarget 返回 MODEL_FALLBACKS 改用的目标模型 model 那次运行的等待状态：工具续调与响应头已写出的请求（protected）在目标模型上同样排在新问题前面、
// 可以占位，沿用到达时刻、到达序号、分界线与最晚一轮，占位与等待队列的组按目标模型另计；其余请求为 nil（照目标自己的排队上限）。只用于选号时的等待：
// 再来一轮、扣住响应头与轮数都还看源模型的那一份
func (pw *poolWait) forTarget(model string, budget *leaseWaitBudget) *poolWait {
	// 源模型没有挂上排队预算（queued 为假：不排队，主用模型的排队上限为 0，没有扣住响应头）时同样不套用：源模型本来就照原规则。上限大于 45 秒的
	// 新问题挂上了（扣住响应头、在源模型上写出响应头之后同样排在新问题前面），写出响应头之后改用时照样套用
	if pw == nil || !pw.queued || !pw.protected() || budget == nil || budget.limit <= 0 {
		return nil
	}
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	target := &poolWait{
		service: pw.service, followUp: pw.followUp, hold: pw.hold, key: pw.pool.String() + "\x00" + normalizeGuardModel(model), pool: pw.pool, model: model,
		startedAt: pw.startedAt, line: pw.line, lastTurn: pw.lastTurn, budget: budget, order: pw.order, note: pw.note, source: pw,
	}
	target.attach(budget)
	return target
}

// group 返回请求在等待队列里的组（见 dispatch.go），不套用的为空串
func (pw *poolWait) group() string {
	if pw == nil {
		return ""
	}
	return pw.key
}

// yields 判断让路键为 key 的新问题此刻要让路（见 dispatch.go 的 pressured 与 runtime.go 的 acquireLease）：同一个号池同一个模型里有同条件、占着位
// 等待的受保护请求。受保护的请求与不进组的选号不让
func (pw *poolWait) yields(key string) bool {
	return pw != nil && !pw.protected() && pw.service.workers.dispatch.pressured(pw.group(), key)
}

// yieldAged 返回让路的新问题这一次看到的空闲账号 accounts 里已经一直空着满 poolWaitYieldMax 的（见 dispatch.go 的 idleAged）：有时新问题只取这些，
// 没有时接着让
func (pw *poolWait) yieldAged(accounts []string) []string {
	return pw.service.workers.dispatch.idleAged(pw.group(), accounts, time.Now())
}

// protected 判断请求排在新问题前面：工具续调，或响应头已写出
func (pw *poolWait) protected() bool {
	return pw != nil && (pw.followUp || pw.committed())
}

// pin 扣住流式响应头，直到首个事件或 API 层的总上限（已扣住时不重复扣）；非流式请求与响应头已写出时不做任何事
func (pw *poolWait) pin() {
	if pw != nil && !pw.pinned {
		pw.pinned = pw.hold.Pin()
	}
}

// unpin 撤销扣住（新问题改用其他模型之前：目标模型按自己的等待写出响应头；受保护的请求改用时不撤销）；目标没有成功、源模型再来一轮时重新扣住（见 again）
func (pw *poolWait) unpin() {
	if pw != nil && pw.pinned {
		pw.pinned = false
		pw.hold.Unpin()
	}
}

// committed 判断流式响应头已写出（或到了 API 层的总上限、这一刻就要写出）：之后的错误只能放进流里。只看 Committed 时，排队截止恰好落在总上限上的
// 请求会抢在 API 层写出响应头之前以号池繁忙结束，错误仍落在流里
func (pw *poolWait) committed() bool {
	if pw == nil {
		return false
	}
	if pw.hold.Committed() {
		return true
	}
	remaining, scheduled := pw.hold.CapRemaining(time.Now())
	return scheduled && remaining <= 0
}

// open 判断请求还能占位与再来一轮：套用这些规则，还没到最晚一轮
func (pw *poolWait) open(now time.Time) bool {
	return pw != nil && pw.attached && now.Before(pw.lastTurn)
}

// waits 判断这一轮结束之后可能再来一轮：响应头已写出，或工具续调离分界线还有 10 秒以上、或者能越过分界线（候选全部冷却的另见 resetNear）
func (pw *poolWait) waits(now time.Time) bool {
	return pw.open(now) && (pw.committed() || pw.followUp && (pw.beforeRerunEnd(now) || pw.crossable()))
}

// crossable 判断响应头还没写出的工具续调能不能越过分界线等下去（占位，之后响应头在 50 秒时按 200 写出）：非流式没有先写出的响应头，一律可以；
// 流式要求最晚一轮比写出响应头晚 poolWaitCrossMin 以上
func (pw *poolWait) crossable() bool {
	return pw.hold == nil || !pw.lastTurn.Before(pw.line.Add(poolWaitLineMargin+poolWaitCrossMin))
}

// futile 判断以额度或冷却原因结束的这一轮说明号池对这个模型多半已经用完、越过分界线等下去多半白等（之后的失败在流内、照样计费），这时照原规则以
// HTTP 429 结束：号池级裸限流成立（10 分钟内至少 5 个账号裸限流、没有成功，冷却一直停在 30 秒，看起来恢复得快，见 rateLimitGuard.systemicNow），
// 这一轮的额度失败全是每日类、达到换号上限，这一轮最近一次限流类失败时出口判定为限流（PrimaryQuotaError.EgressLimited，不论以限流换号用完、
// 其余候选全部冷却还是没有其他可换的账号结束：号池级裸限流在这时看不见，判定成立时裸 429 不进 rateLimits）、而且未受限的出口上没有接得上的
// 候选（egressBlocked），或额度试探暂停中（冷启动出来的账号接连用完了每日额度）；别的额度、冷却原因（候选全部冷却、租约账号发出前已冷却）同样按
// crossFutile 看出口：出口限流期间下一轮的候选都在受限出口上时不越过（原先只在这一轮最近一次限流类失败时出口判定为限流才看，全部冷却的受限出口上的
// 账号越过分界线等它恢复，恢复之后又是裸 429，失败在流内、照样计费）
func (pw *poolWait) futile(err error) bool {
	var quota *aistudio.PrimaryQuotaError
	if errors.As(err, &quota) && (quota.Kind == aistudio.QuotaFailProbePause || quota.EgressLimited && pw.egressBlocked(time.Now()) ||
		quota.Reason == primaryQuotaReasonLimit && quota.RateHits == 0 && quota.QuotaHits > 0) {
		return true
	}
	if pw.hold == nil {
		// 非流式没有先写出的响应头，越过之后的失败照样以 HTTP 状态结束：不另看出口
		return pw.service.rateLimits.systemicNow(pw.pool, pw.model, time.Now())
	}
	return pw.crossFutile(time.Now())
}

// crossFutile 判断还没结束一轮的等待（账号忙碌、出口限速时的 stay，全部冷却时原地等的 coolingBlocked）现在越过分界线多半白等，与一轮结束时的
// futile 里不看这一轮失败的部分同一口径：号池级裸限流成立，或出口限流期间下一轮的候选里没有不在受限出口上、接得上的账号（egressBlocked）。
// 等的是受限出口上的账号时，它空出或恢复之后多半又是裸 429，响应头已在等待中写出，失败在流内、照样计费；原先只在一轮结束时这样判断，
// 等在一轮之内的直接越过。还没有选过号、只选过固定账户或 Build 试探（outside 为空）与绑定文件的选号（下一轮照样只能用那个账号，这里看不出它的出口）
// 不按出口判断。只对流式请求适用（调用方看 streamFutile）：非流式没有先写出的响应头，越过之后的失败照样以 HTTP 状态结束、不计费，照旧等
func (pw *poolWait) crossFutile(now time.Time) bool {
	if pw.service.rateLimits.systemicNow(pw.pool, pw.model, now) {
		return true
	}
	return pw.outside != nil && !pw.fileBound && pw.egressBlocked(now)
}

// streamFutile 为流式请求的 crossFutile；非流式为假
func (pw *poolWait) streamFutile(now time.Time) bool {
	return pw.hold != nil && pw.crossFutile(now)
}

// coolingBlocked 判断响应头还没写出的流式工具续调（lined）原地等候选全部冷却、最早在 until 恢复时会越过分界线，而越过多半白等（streamFutile）：
// 这时不等，调用方按全部冷却以 HTTP 429 在响应头之前结束。原地等冷却原先只受整个请求的冷却排队上限约束，等过写出响应头的时刻之后，
// 恢复的账号在受限出口上又是裸 429，请求在流内失败、照样计费
func (pw *poolWait) coolingBlocked(until time.Time) bool {
	return pw.lined() && !until.Before(pw.line) && pw.streamFutile(time.Now())
}

// resetFutile 判断响应头还没写出的流式请求等每日额度重置（下一轮不早于 at）会越过分界线（要占位，响应头在等待中写出，见 awaitReset）、
// 而越过多半白等（streamFutile）：出口限流期间重置只恢复账号的每日额度，受限出口照样限流，恢复的账号都在受限出口上时重置之后又是裸 429，
// 失败在流内、照样计费（recovering 数的是全部候选，不看出口）。这时不等重置：工具续调交给越过的判断（futile 为真，以 HTTP 429 结束），
// 新问题照常结束
func (pw *poolWait) resetFutile(at time.Time, now time.Time) bool {
	return !pw.committed() && !at.Add(poolWaitLineMargin).Before(pw.line) && pw.streamFutile(now)
}

// egressBlocked 判断出口限流使越过分界线多半白等：现在有判定成立的出口，这次选号的候选（号池、模型、限定的账号集合，见 outside）里又没有
// 不在这些出口上、现在能用或在越过的等待（poolWaitCrossWait）之内恢复的账号。判定已解除时为假；多出口时未受限的出口上有接得上的候选才越过
// （那里的裸 429 照样进号池级限流的统计），那边只有停用的、别的号池的、长冷却的账号时照原规则 HTTP 429。还没有选过号（outside 为空）时按全部受限。
// 越过的等待从分界线算起（分界线之前判断时不从此刻算：全部冷却的工具续调在一开始就判断原地等不等，从此刻算时分界线之后 2 分钟之内恢复的那一部分
// 看不到，误按白等在一开始就 429）
func (pw *poolWait) egressBlocked(now time.Time) bool {
	limited := pw.service.egress.limitedKeys()
	if len(limited) == 0 {
		return false
	}
	return pw.outside == nil || len(pw.outside(limited, laterTime(now, pw.line).Add(poolWaitCrossWait))) == 0
}

// avoids 判断这次请求的选号避开判定限流的出口：以出口限流结束的一轮之后再来一轮（越过分界线或已回 200），
// 理由是未受限的出口上有接得上的候选，之后却照样选到受限出口上的账号时多半又是裸 429：热 Worker 在受限出口上的冷却很短（出口限流不升档），
// 轮询几乎总有一个空着，未受限出口上的备用账号不会被冷启动，那边的热 Worker 要等轮询轮到，请求多半在流内失败、照样计费
func (pw *poolWait) avoids() bool {
	return pw != nil && pw.avoid
}

// egressOutsideLimit 为只看有没有时先从账户池取的候选数（不在受限出口上的、在上面的各最多这么多，见 aistudio.EgressCandidates）：
// 取到的都用不上（没启动的坏号、启动时会分到受限端口的备用账号、调用方筛掉的）又还有没取的时再取全看一次（见 egressUsable）；限定账号集合时取全
const egressOutsideLimit = 256

// egressUsable 返回选择条件 selection（allowed 不为 nil 时只看其中的账户，见 aistudio.EgressCandidates）的候选里下一轮接得上、
// 不在 blocked 出口上的账号（现在能用或在 by 之前恢复，按 egressOutside 筛，keep 不为 nil 时再只留它为真的）。allowed 为 nil 时只用来看有没有：
// 先最多取 egressOutsideLimit 个，取到的都用不上、又有一份取满了时再取全（候选上万、前面几百个都是启动时会与受限出口上的 Worker 共用端口的
// 备用账号时，后面的热 Worker 原先看不到，误按下一轮只能用受限出口 429 结束）
func (service *trackedService) egressUsable(
	selection aistudio.AccountSelection, allowed []string, blocked map[string]struct{}, by time.Time, keep func(string) bool,
) []string {
	limit := egressOutsideLimit
	if allowed != nil {
		limit = len(allowed)
	}
	for {
		outside, inside := service.pool.EgressCandidates(selection, allowed, blocked, by, limit)
		usable := service.egressOutside(outside, inside, blocked)
		if keep != nil {
			usable = slices.DeleteFunc(usable, func(accountID string) bool { return !keep(accountID) })
		}
		if len(usable) > 0 || allowed != nil || limit == math.MaxInt || len(outside) < limit && len(inside) < limit {
			return usable
		}
		limit = math.MaxInt
	}
}

// egressOutside 返回 EgressCandidates 给出的候选里下一轮接得上、不在受限出口 blocked 上的账号：已启动 Worker 的账户（判断时的 WarmAccountIDs，
// 含补充池的）出口就是现在挂着的，坏号照常算（选号照常用）；没启动的坏号（bad_accounts.go）不算：裸限流之后同一账号下一次仍有六成以上被拒，
// 为它越过分界线多半又在流内失败计费（选号在备用账号全是坏号时照样会启动它，那是多出来的机会，不作为越过的理由）；没启动的账号由 IP 池
// 分配出口时按启动时会分到的出口判断（proxyPool.startEgress，与 filterLimitedStandby 同一口径：现在的默认出口不在受限出口上、启动时却与受限出口
// 上的 Worker 共用端口的不算，反过来的算），不由 IP 池分配出口的按现在的出口
func (service *trackedService) egressOutside(outside []string, inside []string, blocked map[string]struct{}) []string {
	if len(outside) == 0 && len(inside) == 0 {
		return nil
	}
	started := service.workers.WarmAccountIDs()
	startedSet := make(map[string]struct{}, len(started))
	for _, accountID := range started {
		startedSet[accountID] = struct{}{}
	}
	memory := service.workers.badAccountMemory()
	all := slices.Concat(outside, inside)
	fresh := make([]bool, len(all))
	standby := make([]string, 0, len(all))
	for index, accountID := range all {
		if fresh[index] = !hasKey(startedSet, accountID) && !memory.bad(accountID); fresh[index] {
			standby = append(standby, accountID)
		}
	}
	// starts 与 standby 一一对应（nil 时都不由 IP 池分配出口），按 all 的顺序逐个对上
	starts := service.workers.ipPool().startEgress(standby, blocked)
	var usable []string
	next := 0
	for index, accountID := range all {
		listed := index < len(outside)
		if !fresh[index] {
			if listed && hasKey(startedSet, accountID) {
				usable = append(usable, accountID)
			}
			continue
		}
		start := proxyPoolStartOwn
		if starts != nil {
			start = starts[next]
		}
		next++
		if listed && start != proxyPoolStartLimited || !listed && start == proxyPoolStartOutside {
			usable = append(usable, accountID)
		}
	}
	return usable
}

// beforeRerunEnd 判断响应头还没写出时，at 开始的一轮离分界线还有 10 秒以上
func (pw *poolWait) beforeRerunEnd(at time.Time) bool {
	return !at.Add(poolWaitRerunMargin).After(pw.line)
}

// nextReset 返回下一次每日额度重置的时刻与那时恢复的槽位数；重置晚于 by 时槽位数为 0（用不上，不去数）
func (pw *poolWait) nextReset(now time.Time, by time.Time) (reset time.Time, back int) {
	reset = aistudio.NextQuotaDay(now)
	if pw.recovering == nil || reset.After(by) {
		return reset, 0
	}
	return reset, pw.recovering(reset)
}

// nearReset 与 nextReset 相同，只看响应头还没写出的请求愿意提前等的时间：新问题 3 分钟、工具续调 5 分钟，不晚于最晚一轮；back 为 0 时不等
func (pw *poolWait) nearReset(now time.Time) (reset time.Time, back int) {
	ahead := poolWaitFreshReset
	if pw.followUp {
		ahead = poolWaitPlaceWait
	}
	return pw.nextReset(now, earlierTime(now.Add(ahead), pw.lastTurn))
}

// resetNear 判断以候选全部冷却结束的一轮可能等到每日额度重置再来（见 nearReset）
func (pw *poolWait) resetNear(now time.Time) bool {
	if !pw.open(now) {
		return false
	}
	_, back := pw.nearReset(now)
	return back > 0
}

// bound 返回排队截止时间，base 为按排队上限与抵扣算的（见 leaseWaitBudget.deadline）：持有占位时延到最晚一轮；工具续调为分界线，响应头已写出之后
// 不早于 base（没有占位时不比原来更早放弃）；新问题为 base，不占位地等每日额度重置的不早于分界线
func (pw *poolWait) bound(base time.Time) time.Time {
	switch {
	case pw.holding():
		return laterTime(base, pw.lastTurn)
	case pw == nil || !pw.followUp && !pw.waitsReset:
		return base
	case !pw.followUp || pw.committed():
		return laterTime(base, pw.line)
	}
	return pw.line
}

// rebound 判断排队截止时间不按配置的排队上限算（见 bound）：排队超限的错误随之写实际用的上限
func (pw *poolWait) rebound() bool {
	return pw.holding() || pw != nil && (pw.followUp || pw.waitsReset)
}

// holding 判断请求持有占位
func (pw *poolWait) holding() bool {
	return pw != nil && pw.place
}

// stay 在排队截止时间已过时问一次能不能继续排队，能时截止时间随之改变（见 bound）：工具续调与响应头已写出的请求取一个占位（响应头还没写出、
// 最晚一轮又离写出响应头太近的不取，见 crossable）；新问题只在每日额度重置就在眼前时等（见 awaitReset）。等额度试探结果不占位：先照常结束，
// 交给 MODEL_FALLBACKS 或再来一轮
func (pw *poolWait) stay(reason string) bool {
	now := time.Now()
	if pw.holding() || reason == waitReasonQuotaProbe || !pw.open(now) {
		return false
	}
	limit, basis, end := pw.budget.limit, pw.basis(), pw.lastTurn
	places, ok := "", false
	if pw.protected() {
		if !pw.committed() && (!pw.crossable() || pw.streamFutile(now)) {
			return false
		}
		if pw.followUp {
			limit = pw.line.Sub(pw.startedAt).Round(time.Second)
		}
		until := pw.lastTurn
		if !pw.committed() {
			until = earlierTime(now.Add(poolWaitPlaceWait), pw.lastTurn)
		}
		places, ok = pw.take(until)
	} else {
		// 出口限速照旧：重置之后同一出口照样限速
		reset, back := pw.nearReset(now)
		if back == 0 || poolWaitRequeues(reason) || pw.resetFutile(reset, now) {
			return false
		}
		basis = resetBasis(reset, now)
		if places, ok = pw.awaitReset(reset, back); ok && !pw.place {
			end = pw.line
		}
	}
	if !ok {
		return false
	}
	if places != "" {
		places = " | 占位=" + places
	}
	pw.note(fmt.Sprintf("排队超过 %s，继续等待 | 依据=%s | 原因=%s%s | 最晚=%s", limit, basis, reason, places, end.Sub(pw.startedAt).Round(time.Second)))
	return true
}

// basis 为进度里写的依据：已回 200，否则为响应头还没写出的工具续调；新问题响应头写出之前只会等每日额度重置
func (pw *poolWait) basis() string {
	switch {
	case pw.committed():
		return "已回 200"
	case pw.followUp:
		return "工具续调"
	}
	return "等每日额度重置"
}

// resetBasis 为等每日额度重置时进度里写的依据
func resetBasis(reset time.Time, now time.Time) string {
	return fmt.Sprintf("每日额度 %s 后重置", reset.Sub(now).Round(time.Second))
}

// awaitReset 判断响应头还没写出的请求能不能等到 at（每日额度重置的时刻，那时恢复 back 个槽位）：at 早于分界线 5 秒以上时不占位，等到之后最多排到分界线，
// 仍以 HTTP 状态结束；否则要一个占位：工具续调与平时一样按 5 分钟内能轮到多少个给，新问题只在用掉的占位不到恢复的槽位的三分之二时才给。
// 返回占位的“已用/上限”（没有问过占位时为空串）与能不能等
func (pw *poolWait) awaitReset(at time.Time, back int) (places string, ok bool) {
	switch {
	case pw.place:
		return "", true
	case at.Add(poolWaitLineMargin).Before(pw.line):
		pw.waitsReset = true
		return "", true
	case pw.followUp:
		return pw.take(earlierTime(time.Now().Add(poolWaitPlaceWait), pw.lastTurn))
	}
	return pw.takeWithin(poolWaitResetLimit(back))
}

// take 取一个占位（数量按到 until 为止能轮到多少个请求算：槽位数按每 5 分钟接一个，与最近 2 分钟实际放行的速度，取较多的），返回“已用/上限”与是否取到
func (pw *poolWait) take(until time.Time) (string, bool) {
	slots := 0
	if pw.slots != nil {
		slots = pw.slots()
	}
	now := time.Now()
	_, back := pw.nextReset(now, until)
	span := until.Sub(now)
	limit := max(poolWaitPlaceLimit(slots, back, span), poolWaitRateLimit(pw.service.waitPlaces.recent(pw.key, now), back, span))
	return pw.takeWithin(limit)
}

// takeWithin 在用掉的占位少于 limit 时取一个（持有过占位的不看上限），返回“已用/上限”与是否取到
func (pw *poolWait) takeWithin(limit int) (string, bool) {
	used, ok := pw.service.waitPlaces.take(pw.key, limit, pw.placedOnce)
	places := fmt.Sprintf("%d/%d", used, limit)
	if pw.place, pw.full = ok, ""; !ok {
		pw.full = places
	}
	pw.placedOnce = pw.placedOnce || ok
	return places, ok
}

// lined 判断请求的等待现在受分界线限制：响应头还没写出、还没有占位的工具续调
func (pw *poolWait) lined() bool {
	return pw != nil && pw.followUp && !pw.place && !pw.committed()
}

// outlasts 判断其他模型的出口排队不按整个请求的上限（egressQueueWaitMax，30 秒）结束：响应头还没写出的工具续调排到分界线，持有占位的续调排到最晚一轮。
// 新问题与响应头已写出、没有占位的续调仍按那个上限
func (pw *poolWait) outlasts() bool {
	return pw.lined() || pw.holding() && pw.followUp
}

// egressLeft 返回其他模型的请求还能按出口限速排多久（不大于 0 时结束），left 为整个请求的出口排队上限的剩余。出口排队不经过排队预算的截止时间，工具续调
// 在这里排到分界线，那时取到占位的排到最晚一轮（见 outlasts）
func (pw *poolWait) egressLeft(left time.Duration, reason string) time.Duration {
	if pw.lined() {
		if until := time.Until(pw.line); until > 0 || !pw.stay(reason) {
			return until
		}
	}
	if pw.outlasts() {
		return max(left, time.Until(pw.lastTurn))
	}
	return left
}

// poolWaitPlaceLimit 返回占位数：slots 个槽位在 span 内能接多少个请求（向上取整），加上 span 内每日额度重置时恢复的 back 个槽位，限制在 2 到 100
func poolWaitPlaceLimit(slots int, back int, span time.Duration) int {
	turns := (time.Duration(slots)*max(span, 0) + poolWaitSlotTime - 1) / poolWaitSlotTime
	return min(max(int(turns)+back, poolWaitPlacesMin), poolWaitPlacesMax)
}

// poolWaitRateLimit 返回按实测放行速度算的占位数：最近 poolWaitRateWindow 之内放行了 served 个，照这个速度在 span 内还能放行多少个（向上取整），加上 span 内
// 每日额度重置时恢复的 back 个槽位，限制在 2 到 100。一步工具调用多半远短于 5 分钟，只按槽位数算会把放行能力估低好几倍
func poolWaitRateLimit(served int, back int, span time.Duration) int {
	turns := (time.Duration(served)*max(span, 0) + poolWaitRateWindow - 1) / poolWaitRateWindow
	return min(max(int(turns)+back, poolWaitPlacesMin), poolWaitPlacesMax)
}

// poolWaitResetLimit 返回等每日额度重置的新问题的占位上限：恢复的 back 个槽位的三分之二，至少 1 个，不超过 100
func poolWaitResetLimit(back int) int {
	return min(max(back*2/3, 1), poolWaitPlacesMax)
}

// release 归还占位（取得租约或请求结束时）；没有占位时不做任何事
func (pw *poolWait) release() {
	if pw != nil && pw.place {
		pw.place = false
		pw.service.waitPlaces.release(pw.key)
	}
}

// leased 在取得租约时调用（改用的目标模型的运行同样要调用）：归还占位，这次尝试失败后仍要排队时另取；记下这一轮发往过上游；之前以出口原因结束的
// 选号没有让请求结束，不计入
func (pw *poolWait) leased() {
	if pw != nil {
		pw.release()
		pw.sent, pw.rejected = true, nil
	}
}

// served 在首个事件已到、开始转发时调用：记一次放行（见 poolWaitPlaces.serve）
func (pw *poolWait) served() {
	if pw != nil {
		pw.service.waitPlaces.serve(pw.key, time.Now())
	}
}

// noteLocalReject 记下一次以出口限速或出口限流在本地结束的选号（侧栏的“本地限速拒绝”，见 egress_guard.go），key 为出口。生成请求（pw 不为 nil）先记在
// 等待状态上，请求真正以错误结束时才计入（countLocalReject）：再来一轮的还没有返回 429，等到账号后照常完成。其余的选号当场计入
func (service *trackedService) noteLocalReject(pw *poolWait, key string, now time.Time) {
	if pw == nil {
		service.egress.noteLocalReject(key, now)
		return
	}
	// 改用的目标模型的运行记在源模型那一份上：请求结束时只结算那一份（与新问题相同）
	pw = cmp.Or(pw.source, pw)
	pw.rejected = &key
}

// countLocalReject 在请求以错误结束时计入最后一轮记下的本地 429，每个请求最多一次
func (pw *poolWait) countLocalReject() {
	if pw != nil && pw.rejected != nil {
		pw.service.egress.noteLocalReject(*pw.rejected, time.Now())
		pw.rejected = nil
	}
}

// busyDetail 为排队超限一行的末尾：工具续调写明，占位已满、没有取到时写“已用/上限”
func (pw *poolWait) busyDetail() string {
	if pw == nil {
		return ""
	}
	text := ""
	if pw.followUp {
		text = " | 工具续调=是"
	}
	if pw.full != "" {
		text += " | 占位=" + pw.full
	}
	return text
}

// again 判断以错误 err 结束的一轮（还没有交出任何事件）之后要不要用同一个模型再来一轮：要时写一行请求进度，返回下一轮开始的时刻，调用方结算过载与
// 额度试探之后调用 pause 等到那时。响应头已写出的请求要取得占位（已有时沿用）。还没写出的工具续调下一轮在分界线前 10 秒之前开始时不占位
// （随机延后不算）；更晚的要越过分界线（crossable），像已写出的一样取一个占位，之后响应头在 50 秒时按 200 写出：工具链断了，前几步的钱已经白花，
// 能等到恢复就等。越过只给一次机会（crossed，那一轮没发往上游也算）、等恢复最多 2 分钟（poolWaitCrossWait，只限这一次等恢复：之后占着位接着排，
// 与在分界线拿到占位的相同），之前已经整轮失败再来过的、号池多半已经用完的（futile）不越过，照原规则以 HTTP 429 结束，免得白等之后在流内失败、照样计费。候选全部冷却、每日额度重置就在眼前的另算（见 nearReset 与 awaitReset）：工具续调与新问题都等到重置，
// 即使其中有更早恢复的短冷却。取得过租约的一轮（发往过上游，见 sent）才计入 poolWaitRounds，一次都没发出去、只是等恢复或排队的一轮不计，
// 仍受分界线、占位与最晚一轮限制。模型过载只再来一轮（响应头已写出，或工具续调）。不再来一轮的：账号要等人工验证、没有候选、请求本身或上游的错误、
// 抗截断救不回（AntiTruncationFailedError 可能包着冷却错误，先排除），以及响应头还没写出的新问题遇到模型过载（照常返回 HTTP 503）
func (pw *poolWait) again(err error) (time.Time, bool) {
	now := time.Now()
	if err == nil || !pw.open(now) || pw.sent && pw.rounds >= poolWaitRounds {
		return time.Time{}, false
	}
	committed := pw.committed()
	var failed *aistudio.AntiTruncationFailedError
	var busy *aistudio.CapacityBusyError
	var quota *aistudio.PrimaryQuotaError
	var cooling *aistudio.AllCoolingError
	var blocked *aistudio.AccountCoolingDownError
	var overloaded *aistudio.ModelOverloadedError
	// 下一轮不早于 at，也不早于恢复时间 until（不知道时为零值）；cooled 为候选全部冷却（选号一开始就是，或额度 429 之后，见 quotaCooled）
	at, until := now.Add(poolWaitRoundDelay<<min(pw.rounds, poolWaitRounds-1)), time.Time{}
	// exhausted 为以额度或冷却原因结束（越过分界线之前先看号池是不是已经用完，见 futile）
	reason, overload, cooled, exhausted := "", false, false, false
	switch {
	case errors.As(err, &failed):
		return time.Time{}, false
	case errors.As(err, &busy):
		// 其余的号池繁忙是排队截止时没有占位（见 stay），不再来一轮
		if !poolWaitRequeues(busy.Reason) {
			return time.Time{}, false
		}
		reason = busy.Reason
		if !pw.sent && reason != waitReasonQuotaProbe {
			// 只是排满了出口排队的上限（30 秒），没有要退避的失败，接着排
			at = now.Add(poolWaitRecoverMin)
		}
	case errors.As(err, &quota):
		until, reason, cooled, exhausted = quota.Until, "额度不足："+quota.Reason, quotaCooled(quota.Reason), true
	case errors.As(err, &cooling):
		if cooling.Parked {
			return time.Time{}, false
		}
		at, until, reason, cooled, exhausted = now.Add(poolWaitRecoverMin), cooling.Until, "候选全部冷却", true, true
	case errors.Is(err, aistudio.ErrAccountCoolingDown):
		if errors.As(err, &blocked) && blocked.VerifyParked() {
			return time.Time{}, false
		}
		reason, exhausted = "租约账号发出前已冷却", true
	case errors.As(err, &overloaded):
		// 模型过载只再来一轮，不早于刹车给出的恢复时间：响应头已写出的请求与工具续调（新问题的响应头还没写出时照常 503）
		if !committed && !pw.followUp || pw.overloadRound {
			return time.Time{}, false
		}
		until, reason, overload = overloaded.Until, "模型过载", true
	default:
		return time.Time{}, false
	}
	subject := "工具续调"
	if committed {
		subject = "已回 200 还没有内容"
	}
	// back 不为 0 时等每日额度重置：响应头还没写出，工具续调等不到分界线前 10 秒之内的恢复，新问题只有这一种等法；crossing 为工具续调不等重置、
	// 越过分界线等下去（要占位）
	reset, back, crossing, resumed := aistudio.NextQuotaDay(now), 0, false, false
	if !committed && !(pw.followUp && pw.beforeRerunEnd(laterTime(at, until))) {
		if cooled {
			if reset, back = pw.nearReset(now); back > 0 && pw.resetFutile(laterTime(at, reset), now) {
				back = 0
			}
		}
		if back == 0 {
			// 越过分界线只给一次机会：越过过一次（那一轮没发往上游也算），或之前已经整轮发出去、失败、再来过的，再失败说明额度普遍不够，照原规则以
			// HTTP 429 结束。越过之后避开受限出口（见 avoids）、这一轮没发往上游，只因未受限出口上的候选还在冷却结束的，仍是那一次等恢复：在越过时的
			// 期限（crossUntil）之内接着等它们恢复（越过时按的是受限出口上账号的短冷却，那边的候选恢复得晚）
			switch {
			case pw.crossed && !pw.sent && cooled && pw.avoids() && !pw.egressBlocked(now):
				resumed = true
			case !pw.followUp || pw.rounds > 0 || pw.crossed || !pw.crossable() || exhausted && pw.futile(err) ||
				busy != nil && pw.streamFutile(now):
				// 排满出口排队、驻留额度、等额度试探再排（busy）不是额度或冷却原因，同样先看越过是不是白等：排到分界线时 stay 已因此不给占位，
				// 这里原先照样越过，出口限速排到的受限出口上的账号又是裸 429
				return time.Time{}, false
			default:
				crossing = true
			}
		}
	}
	if back > 0 {
		// 恢复时间只差不到 1 秒的同样算在重置时恢复（见 CoolingCandidatesEndingAt），等到两者中较晚的；早得多或晚得多的都不看，只等重置
		if until.Sub(reset).Abs() > time.Second {
			until = reset
		}
		at, subject = laterTime(at, reset), resetBasis(reset, now)
	}
	at = laterTime(at, until)
	jitter := poolWaitJitter
	if cooled && until.Sub(reset).Abs() <= time.Second {
		jitter = poolWaitResetJitter
	}
	start := at.Add(pw.service.poolWaitJitterDelay(jitter))
	if start.After(pw.lastTurn) || crossing && start.Sub(now) > poolWaitCrossWait || resumed && start.After(pw.crossUntil) {
		return time.Time{}, false
	}
	places, ok := "", true
	switch {
	case back > 0:
		places, ok = pw.awaitReset(at, back)
	case committed && !pw.place:
		places, ok = pw.take(pw.lastTurn)
	case crossing && !pw.place:
		places, ok = pw.take(earlierTime(now.Add(poolWaitPlaceWait), pw.lastTurn))
	}
	if !ok {
		pw.note(fmt.Sprintf("%s，占位已满，不再试 | 原因=%s | 占位=%s", subject, reason, places))
		return time.Time{}, false
	}
	detail := ""
	if crossing {
		pw.crossUntil = now.Add(poolWaitCrossWait)
	}
	pw.crossed = pw.crossed || crossing
	if quota != nil && quota.EgressLimited && !pw.egressBlocked(now) {
		// 这一轮以出口限流结束、未受限的出口上有接得上的候选（越过分界线就是因为它们）：之后的选号只用它们（见 avoids）
		pw.avoid = true
	}
	if crossing {
		// 越过分界线等下去：写明占位（已持有时为“沿用”），与排队到分界线时继续等待的一行对应
		if places == "" {
			places = "沿用"
		}
		subject, detail = "工具续调，越过分界线", " | 占位="+places
	}
	if resumed {
		subject = "工具续调，越过分界线之后等未受限出口上的账号恢复"
	}
	pw.overloadRound = pw.overloadRound || overload
	round := "等恢复"
	if pw.sent {
		pw.rounds++
		round = fmt.Sprintf("第 %d/%d 轮", pw.rounds, poolWaitRounds)
	}
	pw.sent, pw.rejected = false, nil
	// 改用其他模型时撤销过扣住（见 unpin）：等待期间与源模型的下一轮照样扣住，不按目标模型的等待先写出响应头。其余的本来就扣住，或已写出
	pw.pin()
	pw.note(fmt.Sprintf("%s，%s 后再试（%s）| 原因=%s%s", subject, start.Sub(now).Round(time.Second), round, reason, detail))
	return start, true
}

// quotaCooled 判断以额度不足结束的原因是候选全部冷却：其余候选都在冷却，或能用的账号这一轮都试过、都遇到了额度 429
func quotaCooled(reason string) bool {
	return reason == primaryQuotaReasonCooling || reason == primaryQuotaReasonNoOther
}

// poolWaitRequeues 判断以号池繁忙结束的原因是否再来一轮：出口排队与等额度试探结果各有自己的上限，到上限时没有问过占位
func poolWaitRequeues(reason string) bool {
	return reason == waitReasonEgress || reason == waitReasonResidentExhausted || reason == waitReasonQuotaProbe
}

// pause 等到 at 再开始下一轮；请求在等待中取消（或到期）时返回带原因的 ctx 错误，请求按它结束
func (pw *poolWait) pause(ctx context.Context, at time.Time, last error) error {
	startedAt, basis := time.Now(), pw.basis()
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%s，等待再试 %s 后请求结束（上一轮：%s）: %w",
			basis, time.Since(startedAt).Round(time.Millisecond), progressReason(last), ctx.Err())
	}
}

// poolWaitJitterDelay 返回再来一轮之前的随机延后，小于 spread；waitJitter 不为 nil 时由它决定（只给包内测试替换）
func (service *trackedService) poolWaitJitterDelay(spread time.Duration) time.Duration {
	if service.waitJitter != nil {
		return service.waitJitter(spread)
	}
	return rand.N(spread)
}

// laterTime 返回两个时刻中较晚的一个
func laterTime(left time.Time, right time.Time) time.Time {
	if right.After(left) {
		return right
	}
	return left
}
