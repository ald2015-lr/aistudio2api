package app

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 首个事件之前的等待：响应头扣到首个事件或 50 秒，响应头已写出（200 已发出）、还没有内容时继续等，不提前放弃。
//
// 流式请求的响应头一旦写出，之后的错误只能放进流里：前面的中转已经收到 200，不会退款也不会重试，客户端那边整次对话中断。原先主用模型只扣到
// 排队上限加 5 秒、其他模型只在尝试进行中扣住，尝试跨过这个时刻才失败、随后号池又忙时，错误就成了 200 之后的流内 429；而响应头写出之后，
// 请求仍按原来的排队上限与换号上限立即结束，明明还有十几分钟的首事件前期限可用。现在：
//   - 带排队上限的运行从开始就扣住流式响应头（pin，见 aistudio.StreamStartHold.Pin），只受 API 层 50 秒的总上限约束：号池侧的失败尽量以
//     HTTP 状态返回。首个事件来得慢的请求随之晚一些才收到响应头；
//   - 响应头还没写出的请求，排队截止、换号上限与结束的时刻都不变；
//   - 响应头已写出、还没有交出任何事件的请求到了排队截止时间时要一个占位（stay）：有占位就继续排队，最晚到首事件前期限之前 1 分钟（lastTurn），
//     没有占位就照原来在流内报错；以额度不足、候选全部冷却、出口限速、等额度试探结果、租约账号发出前已冷却或模型过载结束时，等一会儿用同一个模型
//     再来一轮（again，一轮为完整走一次 generateForModel）。
//
// 占位限制过了排队截止时间还在等的请求数：按（号池，模型）计数，取得租约或请求结束时归还。这些请求的钱已经花了，所以按“到最晚一轮为止能轮到多少个”
// 给：槽位数 × 到最晚一轮的时间 ÷ 一个槽位平均多久接一个请求（poolWaitSlotTime），限制在 2 到 100。
//
// 不套用占位与再来一轮的（只扣住响应头，或与原先完全相同）：指定账号的请求、long- 的续写运行、带着续写状态的运行、MODEL_FALLBACKS 改用的目标模型
// 的运行（按它自己的排队上限）、没有排队上限（OTHER_QUEUE_WAIT=0）与不排队（主用模型的排队上限为 0）的请求，以及配置的排队上限本身大于 45 秒的
// 请求（到配置的上限结束）。非流式请求没有先写出的响应头，同样与原先相同

const (
	// poolWaitHeaderMax 为 API 层扣住流式响应头的总上限（api 包的 streamStartHoldMax），poolWaitLineMargin 为最后一次复查与写出错误要的时间：
	// 配置的排队上限大于两者之差（45 秒）时，排队超限本来就晚于写出响应头，到配置的上限就结束
	poolWaitHeaderMax  = 50 * time.Second
	poolWaitLineMargin = primaryStreamStartGrace
	// poolWaitTurnMargin 为首事件前期限（REQUEST_TIMEOUT）之前留给最后一次发送等首个事件的时间：再晚发出的请求等不到首个事件
	poolWaitTurnMargin = time.Minute
	// poolWaitSlotTime 为一个槽位平均多久接一个请求（一次较长的生成，另加余量）
	poolWaitSlotTime = 5 * time.Minute
	// poolWaitPlacesMin、poolWaitPlacesMax 为占位数的下限与上限
	poolWaitPlacesMin = 2
	poolWaitPlacesMax = 100
	// poolWaitRounds 为发往过上游的一轮结束后最多再来的轮数，相邻两轮的间隔从 poolWaitRoundDelay 起每次加倍（5、10、20 秒）
	poolWaitRounds     = 3
	poolWaitRoundDelay = 5 * time.Second
	// poolWaitRecoverMin 为等候选恢复的一轮至少等多久：冷却到期没有调度信号，恢复时刻已过时也不立即重来
	poolWaitRecoverMin = time.Second
	// poolWaitJitter 为再来一轮之前的随机延后上限，错开同时结束的请求
	poolWaitJitter = 500 * time.Millisecond
)

// poolWaitPlaces 为各（号池，模型）正在使用的占位数（挂在 trackedService 上，零值可用）；减到 0 时删掉键
type poolWaitPlaces struct {
	mu   sync.Mutex
	used map[string]int
}

// take 在用掉的占位少于 limit 时取一个；used 为取到之后（没取到时为当前）用掉的占位数
func (places *poolWaitPlaces) take(key string, limit int) (used int, ok bool) {
	places.mu.Lock()
	defer places.mu.Unlock()
	if places.used[key] >= limit {
		return places.used[key], false
	}
	if places.used == nil {
		places.used = make(map[string]int)
	}
	places.used[key]++
	return places.used[key], true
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
	// hold 为流式请求写出响应头前的等待延长记录（非流式请求为 nil）
	hold *aistudio.StreamStartHold
	// key 为占位计数的键（号池与模型），startedAt 为请求到达的时刻，lastTurn 为最晚还能开始一次发送的时刻（首事件前期限之前 1 分钟；没有期限时为零值）
	key       string
	startedAt time.Time
	lastTurn  time.Time
	// budget 为源模型的排队预算，order 为请求的到达序号：第一轮创建，之后各轮沿用（整个请求只有一个到达时间，再来一轮排回原来的位置）
	budget *leaseWaitBudget
	order  uint64
	// attached 为能占位与再来一轮（见 attach）
	attached bool
	// pinned 为已扣住响应头（改用其他模型时撤销）
	pinned bool
	// place 为持有占位；full 为最近一次没取到占位时的“已用/上限”（写进排队超限一行）
	place bool
	full  string
	// rounds 为发往过上游的一轮结束后已再来的轮数，overloadRound 为已因模型过载再来过一轮，fellBack 为已按 MODEL_FALLBACKS 走过一次
	rounds        int
	overloadRound bool
	fellBack      bool
	// sent 为上一次再来一轮之后取得过租约（发往过上游，改用的目标模型的运行同样算），rejected 不为 nil 时为那之后以出口原因在本地结束的选号所在的出口
	// （见 noteLocalReject）：leased 与 again 更新
	sent     bool
	rejected *string
	// slots 返回能服务该模型、已启动、没冷却的槽位数（选号每轮复查时更新，要占位时才计算）；没有选过号时为 nil
	slots func() int
	// note 写一行请求进度（WARN，排查记录同样记下）
	note func(message string)
}

type poolWaitKey struct{}

// withPoolWait 给生成请求的上下文挂上首个事件之前的等待状态，返回的函数在请求结束时归还占位（取消、出错与 panic 时同样要调用）
func (service *trackedService) withPoolWait(
	requestCtx context.Context, clientCtx context.Context, request aistudio.GenerateRequest,
) (context.Context, func()) {
	trace := aistudio.TraceFromContext(requestCtx)
	pw := &poolWait{
		service: service, hold: aistudio.StreamStartHoldFromContext(clientCtx), startedAt: time.Now(),
		key: aistudio.PoolScopeFromContext(requestCtx).String() + "\x00" + normalizeGuardModel(request.Model),
		note: func(message string) {
			trace.Note(message)
			service.requests.logRequestProgress(request.ID, "service", "WARN", message)
		},
	}
	if deadline, ok := requestCtx.Deadline(); ok {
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

// withQueueOrder 给选号上下文挂上到达序号：源模型的运行（source）第一轮取一个，之后各轮沿用，再来一轮排回原来的位置；改用的目标模型与 long- 的
// 续写运行照旧各取一个新的
func (pw *poolWait) withQueueOrder(ctx context.Context, source bool) context.Context {
	if pw == nil || !source {
		return withDispatchOrder(ctx)
	}
	if pw.order == 0 {
		pw.order = dispatchOrders.Add(1)
	}
	return context.WithValue(ctx, dispatchOrderKey{}, pw.order)
}

// attach 让源模型的运行能占位与再来一轮（budget 有排队上限、不是指定账号的请求时调用）：配置的排队上限大于 45 秒的请求排队超限本来就晚于写出
// 响应头，照配置的上限结束，不套用
func (pw *poolWait) attach(budget *leaseWaitBudget) {
	if pw == nil || budget.limit > poolWaitHeaderMax-poolWaitLineMargin {
		return
	}
	pw.attached = true
	budget.pw = pw
}

// pin 扣住流式响应头，直到首个事件或 API 层的总上限（每个请求最多扣一次）；非流式请求与响应头已写出时不做任何事
func (pw *poolWait) pin() {
	if pw != nil && !pw.pinned {
		pw.pinned = pw.hold.Pin()
	}
}

// unpin 撤销扣住（改用其他模型之前：目标模型按自己的等待写出响应头）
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

// waits 判断请求现在能要占位、再来一轮：响应头已写出，还没到最晚一轮
func (pw *poolWait) waits(now time.Time) bool {
	return pw != nil && pw.attached && now.Before(pw.lastTurn) && pw.committed()
}

// bound 返回排队截止时间：持有占位时延到最晚一轮，否则为 base（见 leaseWaitBudget.deadline）
func (pw *poolWait) bound(base time.Time) time.Time {
	if pw.holding() {
		return laterTime(base, pw.lastTurn)
	}
	return base
}

// holding 判断请求持有占位
func (pw *poolWait) holding() bool {
	return pw != nil && pw.place
}

// stay 在排队截止时间已过时问一次：响应头已写出的请求取一个占位、继续排队时为真（截止时间随之改为最晚一轮，见 bound）。等额度试探结果不占位：
// 先照常结束，交给 MODEL_FALLBACKS 或再来一轮
func (pw *poolWait) stay(reason string) bool {
	if pw == nil || pw.place || reason == waitReasonQuotaProbe || !pw.waits(time.Now()) {
		return false
	}
	places, ok := pw.take()
	if ok {
		pw.note(fmt.Sprintf("排队超过 %s，继续等待 | 依据=已回 200 | 原因=%s | 占位=%s | 最晚=%s",
			pw.budget.limit, reason, places, pw.lastTurn.Sub(pw.startedAt).Round(time.Second)))
	}
	return ok
}

// take 取一个占位，返回“已用/上限”与是否取到
func (pw *poolWait) take() (string, bool) {
	slots := 0
	if pw.slots != nil {
		slots = pw.slots()
	}
	limit := poolWaitPlaceLimit(slots, time.Until(pw.lastTurn))
	used, ok := pw.service.waitPlaces.take(pw.key, limit)
	places := fmt.Sprintf("%d/%d", used, limit)
	if pw.place, pw.full = ok, ""; !ok {
		pw.full = places
	}
	return places, ok
}

// poolWaitPlaceLimit 返回占位数：slots 个槽位在 span 内能接多少个请求（向上取整），限制在 2 到 100
func poolWaitPlaceLimit(slots int, span time.Duration) int {
	turns := (time.Duration(slots)*max(span, 0) + poolWaitSlotTime - 1) / poolWaitSlotTime
	return int(min(max(turns, poolWaitPlacesMin), poolWaitPlacesMax))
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

// noteLocalReject 记下一次以出口限速或出口限流在本地结束的选号（侧栏的“本地限速拒绝”，见 egress_guard.go），key 为出口。生成请求（pw 不为 nil）先记在
// 等待状态上，请求真正以错误结束时才计入（countLocalReject）：再来一轮的还没有返回 429，等到账号后照常完成。其余的选号当场计入
func (service *trackedService) noteLocalReject(pw *poolWait, key string, now time.Time) {
	if pw == nil {
		service.egress.noteLocalReject(key, now)
		return
	}
	pw.rejected = &key
}

// countLocalReject 在请求以错误结束时计入最后一轮记下的本地 429，每个请求最多一次
func (pw *poolWait) countLocalReject() {
	if pw != nil && pw.rejected != nil {
		pw.service.egress.noteLocalReject(*pw.rejected, time.Now())
		pw.rejected = nil
	}
}

// busyDetail 为排队超限一行末尾的占位：占位已满、没有取到时写“已用/上限”
func (pw *poolWait) busyDetail() string {
	if pw == nil || pw.full == "" {
		return ""
	}
	return " | 占位=" + pw.full
}

// again 判断以错误 err 结束的一轮（还没有交出任何事件）之后要不要用同一个模型再来一轮：要时写一行请求进度、取得占位（已有时沿用），返回下一轮开始的
// 时刻，调用方结算过载与额度试探之后调用 pause 等到那时。取得过租约（发往过上游，见 sent）的一轮才计入 poolWaitRounds，一次都没发出去、
// 只是等恢复的一轮不计，仍受占位与最晚一轮限制。不再来一轮的：账号要等人工验证、没有候选、请求本身或上游的错误、抗截断救不回
// （AntiTruncationFailedError 可能包着冷却错误，先排除）
func (pw *poolWait) again(err error) (time.Time, bool) {
	now := time.Now()
	if err == nil || !pw.waits(now) || pw.sent && pw.rounds >= poolWaitRounds {
		return time.Time{}, false
	}
	var failed *aistudio.AntiTruncationFailedError
	var busy *aistudio.CapacityBusyError
	var quota *aistudio.PrimaryQuotaError
	var cooling *aistudio.AllCoolingError
	var blocked *aistudio.AccountCoolingDownError
	var overloaded *aistudio.ModelOverloadedError
	at, reason, overload := now.Add(poolWaitRoundDelay<<min(pw.rounds, poolWaitRounds-1)), "", false
	switch {
	case errors.As(err, &failed):
		return time.Time{}, false
	case errors.As(err, &busy):
		// 其余的号池繁忙是排队截止时没有占位（见 stay），不再来一轮
		if !poolWaitRequeues(busy.Reason) {
			return time.Time{}, false
		}
		reason = busy.Reason
	case errors.As(err, &quota):
		at, reason = laterTime(at, quota.Until), "额度不足："+quota.Reason
	case errors.As(err, &cooling):
		if cooling.Parked {
			return time.Time{}, false
		}
		at, reason = laterTime(now.Add(poolWaitRecoverMin), cooling.Until), "候选全部冷却"
	case errors.Is(err, aistudio.ErrAccountCoolingDown):
		if errors.As(err, &blocked) && blocked.VerifyParked() {
			return time.Time{}, false
		}
		reason = "租约账号发出前已冷却"
	case errors.As(err, &overloaded):
		// 模型过载只再来一轮，不早于刹车给出的恢复时间
		if pw.overloadRound {
			return time.Time{}, false
		}
		at, reason, overload = laterTime(at, overloaded.Until), "模型过载", true
	default:
		return time.Time{}, false
	}
	at = at.Add(pw.service.poolWaitJitterDelay())
	if at.After(pw.lastTurn) {
		return time.Time{}, false
	}
	if !pw.place {
		if places, ok := pw.take(); !ok {
			pw.note(fmt.Sprintf("已回 200 还没有内容，占位已满，不再试 | 原因=%s | 占位=%s", reason, places))
			return time.Time{}, false
		}
	}
	pw.overloadRound = pw.overloadRound || overload
	round := "等恢复"
	if pw.sent {
		pw.rounds++
		round = fmt.Sprintf("第 %d/%d 轮", pw.rounds, poolWaitRounds)
	}
	pw.sent, pw.rejected = false, nil
	pw.note(fmt.Sprintf("已回 200 还没有内容，%s 后再试（%s）| 原因=%s", at.Sub(now).Round(time.Second), round, reason))
	return at, true
}

// poolWaitRequeues 判断以号池繁忙结束的原因是否再来一轮：出口排队与等额度试探结果各有自己的上限，到上限时没有问过占位
func poolWaitRequeues(reason string) bool {
	return reason == waitReasonEgress || reason == waitReasonResidentExhausted || reason == waitReasonQuotaProbe
}

// pause 等到 at 再开始下一轮；请求在等待中取消（或到期）时返回带原因的 ctx 错误，请求按它结束
func (pw *poolWait) pause(ctx context.Context, at time.Time, last error) error {
	startedAt := time.Now()
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("已回 200，等待再试 %s 后请求结束（上一轮：%s）: %w",
			time.Since(startedAt).Round(time.Millisecond), progressReason(last), ctx.Err())
	}
}

// poolWaitJitterDelay 返回再来一轮之前的随机延后：poolWaitJitter 为 nil 时为 0 到 500 毫秒（只给包内测试替换）
func (service *trackedService) poolWaitJitterDelay() time.Duration {
	if service.waitJitter != nil {
		return service.waitJitter()
	}
	return rand.N(poolWaitJitter)
}

// laterTime 返回两个时刻中较晚的一个
func laterTime(left time.Time, right time.Time) time.Time {
	if right.After(left) {
		return right
	}
	return left
}
