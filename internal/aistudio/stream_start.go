package aistudio

import (
	"context"
	"sync"
	"time"
)

// StreamStartHold 让生成服务在请求自己现场冷启动 Worker 时推迟流式请求写出响应头：API 层写出响应头前最多等首个事件一段时间
// （StreamStartWait 给出的下限），到时还没有事件就先回 200 再推流，之后的错误只能放进流里。请求自己现场冷启动的浏览器启动
// 要 10–30 秒以上，比这个下限长：启动结束后上游才回的额度 429 原先成了 200 之后的流内错误，没有 Retry-After，用量账本也记 200。
// 生成服务在启动开始时调用 BeginColdStart 并给出这次启动最多还能延长的等待（排队预算还能抵扣的启动时长），结束时调用 EndColdStart
// 并给出按实测时长延长的等待（不超过开始时给出的上限）；API 层在启动进行中把等待截止时间先延后这个上限，启动结束后改为按实测时长延后
// （见 api.awaitStreamStart）：推迟的总时长不超过排队预算能抵扣的启动时长（INIT_TIMEOUT），抵扣用完后的启动不再推迟；API 层另把
// 推迟限制在开始等首个事件后 50 秒内（api.streamStartHoldMax），免得前面的反向代理按读超时断开。
// 只有需要这样做的请求（Ultra 主用模型，见 app 包 primary_models.go；不在主用列表里的模型用 Extend 与 BeginAway/EndAway，
// 见 other_queue.go；带排队上限的请求从开始就用 Pin 扣住，见 pool_wait.go，模型过载的试探、收紧与刹车中的请求同样，见 overload_run.go）由生成服务调用；API 层只为流式请求创建，
// 同一时间只有一个等待方；API 层按等待到期写出响应头时经 CommitIfDue 记下，生成服务据 Committed 知道之后的错误只能放进流里。
// nil 安全：方法都可以在 nil 上调用
type StreamStartHold struct {
	mu sync.Mutex
	// extension 为已结束的现场冷启动按实测时长延长的等待（另加 Extend、EndAway 给出的延长），starting 为进行中的现场冷启动数，
	// pending 为进行中的现场冷启动最多还能延长的等待（开始时给出的上限中最大的一个，全部结束后清零）
	extension time.Duration
	starting  int
	pending   time.Duration
	// awaySince 为进行中的不在排队的一段的开始时刻（见 BeginAway），零值表示没有：这期间 API 层不按等待到期写出响应头
	awaySince time.Time
	// restartedAt 为生成服务改用其他模型（额度用完，见 RestartWait）的时刻，零值表示没有改用；restartWait 为目标模型要等首个事件多久，
	// restartBase 为改用时已有的延长（改用之后只再加之后的延长：已结束的现场冷启动，以及改用时进行中的不在排队的一段在改用之前的部分，
	// 见 RestartWait）
	restartedAt time.Time
	restartWait time.Duration
	restartBase time.Duration
	// pinned 为生成服务扣住响应头的次数（见 Pin），与不在排队的一段、现场冷启动各自计数：大于 0 时 API 层不按等待到期写出响应头
	pinned int
	// scheduledAt、holdMax 为 API 层调用生成服务的时刻与扣住响应头的总上限（见 SetSchedule），零值为没有设置
	scheduledAt time.Time
	holdMax     time.Duration
	// committed 为 API 层已按等待到期写出响应头（见 CommitIfDue），之后的错误只能放进流里
	committed bool
	// changed 在状态变化时非阻塞地写入（容量 1），唤醒等待方复查
	changed chan struct{}
}

// NewStreamStartHold 创建一份写出响应头前的等待延长记录
func NewStreamStartHold() *StreamStartHold {
	return &StreamStartHold{changed: make(chan struct{}, 1)}
}

type streamStartHoldKey struct{}

// WithStreamStartHold 把等待延长记录放进请求 context，交给生成服务；hold 为 nil 时原样返回
func WithStreamStartHold(ctx context.Context, hold *StreamStartHold) context.Context {
	if hold == nil {
		return ctx
	}
	return context.WithValue(ctx, streamStartHoldKey{}, hold)
}

// StreamStartHoldFromContext 返回请求 context 里的等待延长记录；非流式请求与没有经过 API 层的调用为 nil
func StreamStartHoldFromContext(ctx context.Context) *StreamStartHold {
	if ctx == nil {
		return nil
	}
	hold, _ := ctx.Value(streamStartHoldKey{}).(*StreamStartHold)
	return hold
}

// BeginColdStart 标记请求自己的现场冷启动开始，之后必须调用 EndColdStart：结束前 API 层写出响应头前的等待最多再延长 limit
// （这次启动还能抵扣的时长；不大于 0 时不延长，调用方可以不调用）。上限不随启动时长增加：启动比它久时到时照常写出响应头，
// 不让一次抵扣不了的启动把响应头一直压着
func (hold *StreamStartHold) BeginColdStart(limit time.Duration) {
	if hold == nil {
		return
	}
	hold.mu.Lock()
	hold.starting++
	hold.pending = max(hold.pending, limit)
	hold.mu.Unlock()
	hold.notify()
}

// EndColdStart 标记现场冷启动结束（成功或失败都要调用），并把写出响应头前的等待延长 extend（不大于 0 时不延长；调用方保证不超过
// 开始时给出的 limit，结束后的截止时间因此不会晚于启动进行中的）
func (hold *StreamStartHold) EndColdStart(extend time.Duration) {
	if hold == nil {
		return
	}
	hold.mu.Lock()
	if hold.starting > 0 {
		hold.starting--
	}
	if hold.starting == 0 {
		hold.pending = 0
	}
	hold.extension += max(extend, 0)
	hold.mu.Unlock()
	hold.notify()
}

// Extend 把写出响应头前的等待再延长 d（不大于 0 时不延长），与现场冷启动的延长累加：生成服务把一段时间从排队预算里扣除（延后了
// 排队截止时间），又要让之后的排队超限仍以 HTTP 状态返回时调用（不在主用列表里的模型的出口排队，见 app 包 other_queue.go）。
// 合计同样不超过 API 层的上限（streamStartHoldMax）
func (hold *StreamStartHold) Extend(d time.Duration) {
	if hold == nil || d <= 0 {
		return
	}
	hold.mu.Lock()
	hold.extension += d
	hold.mu.Unlock()
	hold.notify()
}

// awayLimit 为不在排队的一段进行中时 Limit 额外加上的等待：远大于 API 层的总上限（streamStartHoldMax），由 API 层按总上限截断
const awayLimit = 24 * time.Hour

// BeginAway 标记生成服务开始一段不在排队、之后仍可能排队超限的时间，之后由 EndAway 结束：不在主用列表里的模型（app 包 other_queue.go）
// 取得租约后的尝试本身、随后的失败处理与换号退避都不计入排队上限，排队截止时间随这段时间延后，尝试失败后回到排队、排满剩下的排队时间
// 才以号池繁忙 429 结束。这段进行中 API 层不按等待到期写出响应头，只受总上限（streamStartHoldMax）约束：原先只在回到排队时按这段的
// 时长延长，尝试跨过写出响应头的时刻（例如先排二十多秒、再有一次十几秒后才失败的尝试）时响应头已按时提交，之后的排队超限只能在流内
// 返回。代价是首个事件来得慢的请求要到首个事件或总上限才写出响应头。已在这样一段里时不重新开始
func (hold *StreamStartHold) BeginAway() {
	if hold == nil {
		return
	}
	hold.mu.Lock()
	if hold.awaySince.IsZero() {
		hold.awaySince = time.Now()
	}
	hold.mu.Unlock()
	hold.notify()
}

// EndAway 结束 BeginAway 开始的一段，并把写出响应头前的等待延长 extend（这段的时长，与排队截止时间延后的时长相同；不大于 0 时不延长）：
// 结束后距写出响应头的剩余时间与这段开始时相同，不会因结束而立即写出响应头。不在这样一段里时只延长
func (hold *StreamStartHold) EndAway(extend time.Duration) {
	if hold == nil {
		return
	}
	hold.mu.Lock()
	hold.awaySince = time.Time{}
	hold.extension += max(extend, 0)
	hold.mu.Unlock()
	hold.notify()
}

// Extension 返回写出响应头前的等待当前要延长多久：已结束的现场冷启动按实测时长延长的等待，有启动在进行中时另加它最多还能延长的等待
func (hold *StreamStartHold) Extension() time.Duration {
	if hold == nil {
		return 0
	}
	hold.mu.Lock()
	defer hold.mu.Unlock()
	if hold.starting > 0 {
		return hold.extension + hold.pending
	}
	return hold.extension
}

// RestartWait 记下生成服务在首个事件之前改用了其他模型（额度用完，MODEL_FALLBACKS，见 app 包 model_fallback.go），或在首个事件之前
// 重发（ABNORMAL_FINISH_ERROR 打开时的同账号重新生成与续写回退，见 app 包 runtime.go 的 observeHold）：API 层写出响应头前的等待
// 从现在起重新计，至少再等 wait（这次生成的模型的 StreamStartWait；不大于 0 时按 API 层给请求的模型的等待）与 API 层原来的等待中较长的一个，
// 合计仍不超过 API 层的上限（streamStartHoldMax）。原先只按源模型等：源模型很晚才额度用完、或目标模型还要排队时，响应头先按源模型提交，
// 目标模型首事件前的错误也变成 200 之后的流内错误。改用时有不在排队的一段在进行中（见 BeginAway）时，这段在改用之前的部分不算改用之后的
// 延长：这段结束时 EndAway 按整段延长，改用时刻起的等待只再加改用之后的部分
func (hold *StreamStartHold) RestartWait(wait time.Duration) {
	if hold == nil {
		return
	}
	hold.mu.Lock()
	now := time.Now()
	hold.restartedAt = now
	hold.restartWait = max(wait, 0)
	hold.restartBase = hold.extension
	if !hold.awaySince.IsZero() {
		hold.restartBase += now.Sub(hold.awaySince)
	}
	hold.mu.Unlock()
	hold.notify()
}

// Limit 返回从 startedAt（调用生成服务的时刻）起写出响应头前最多等多久，不含 API 层的总上限：wait（API 层按请求的模型给出的等待）加当前要
// 延长的等待（见 Extension）；改用过其他模型时取它与“改用时刻起 max(wait, 目标模型的等待) 加改用之后的延长”中较晚的一个；不在排队的一段
// 进行中（见 BeginAway）或扣住响应头（见 Pin）时另加 awayLimit，实际只受 API 层的总上限约束。nil 上为 wait。各项在同一把锁内读取：EndAway 同时改两项，
// 分开读可能读到结束后的状态与结束前的延长，算出一个偏小的值、提前写出响应头
func (hold *StreamStartHold) Limit(startedAt time.Time, wait time.Duration) time.Duration {
	if hold == nil {
		return wait
	}
	hold.mu.Lock()
	defer hold.mu.Unlock()
	return hold.limitLocked(startedAt, wait)
}

// limitLocked 为 Limit 的计算（扣住响应头时同不在排队的一段一样另加 awayLimit，见 Pin）。调用方持有 mu
func (hold *StreamStartHold) limitLocked(startedAt time.Time, wait time.Duration) time.Duration {
	extension := hold.extension
	if hold.starting > 0 {
		extension += hold.pending
	}
	limit := wait + extension
	if !hold.restartedAt.IsZero() {
		limit = max(limit, hold.restartedAt.Sub(startedAt)+max(wait, hold.restartWait)+max(extension-hold.restartBase, 0))
	}
	if !hold.awaySince.IsZero() || hold.pinned > 0 {
		limit += awayLimit
	}
	return limit
}

// SetSchedule 记下 API 层调用生成服务的时刻与扣住响应头的总上限（API 层为流式请求创建这份记录后立即调用）：生成服务据此算出距写出
// 响应头还剩多久（见 CapRemaining）。只记下，不改变写出响应头的时刻
func (hold *StreamStartHold) SetSchedule(startedAt time.Time, holdMax time.Duration) {
	if hold == nil {
		return
	}
	hold.mu.Lock()
	hold.scheduledAt, hold.holdMax = startedAt, holdMax
	hold.mu.Unlock()
}

// CapRemaining 返回 now 时距 API 层扣住响应头的总上限还剩多久（调用生成服务的时刻 + 总上限 − now，可能为负）：模型过载时流式请求按它判断
// 还来不来得及再试一次（见 app 包 overload_guard.go），排队用掉的时间自然算在里面。没有设置（非流式请求、没有经过 API 层的调用）时 ok 为假，
// 不套用这个上限
func (hold *StreamStartHold) CapRemaining(now time.Time) (time.Duration, bool) {
	if hold == nil {
		return 0, false
	}
	hold.mu.Lock()
	defer hold.mu.Unlock()
	if hold.scheduledAt.IsZero() {
		return 0, false
	}
	return hold.scheduledAt.Add(hold.holdMax).Sub(now), true
}

// Pin 扣住响应头（计数，与不在排队的一段、现场冷启动各自计数，Unpin 撤销一次）：扣住期间 API 层不按等待到期写出响应头，只受总上限
// （streamStartHoldMax）约束。带排队上限的请求从开始就扣住，号池侧的失败尽量以 HTTP 状态返回（见 app 包 pool_wait.go）；模型过载的试探、
// 收紧中与刹车中继续换号或不再换号的请求用它保证 503 以 HTTP 状态返回，不是 200 之后的流内错误（见 app 包 overload_run.go）。响应头已经写出时不扣住、返回假（调用方按已写出处理）；nil 上返回假
func (hold *StreamStartHold) Pin() bool {
	if hold == nil {
		return false
	}
	hold.mu.Lock()
	if hold.committed {
		hold.mu.Unlock()
		return false
	}
	hold.pinned++
	hold.mu.Unlock()
	hold.notify()
	return true
}

// Unpin 撤销一次 Pin（改用其他模型之前：目标模型按自己的等待写出响应头）；没有扣住时不做任何事
func (hold *StreamStartHold) Unpin() {
	if hold == nil {
		return
	}
	hold.mu.Lock()
	if hold.pinned > 0 {
		hold.pinned--
	}
	hold.mu.Unlock()
	hold.notify()
}

// CommitIfDue 由 API 层在判定等待已到、按到期写出响应头之前调用（startedAt 为调用生成服务的时刻，holdMax 为总上限）：在锁内复查，生成服务
// 刚扣住（Pin）而还没到总上限时返回假（API 层继续等），否则记下响应头已写出、返回真。判断与记下在同一把锁里：生成服务要么在写出之前扣住
// （之后的 503 仍以 HTTP 状态返回），要么看到已写出（Pin 返回假、Committed 为真，按原有规则继续换号），不会两边都以为对方没动。
// 只看扣住：没有扣住时与原先一样按 API 层的判定写出。nil 上为真
func (hold *StreamStartHold) CommitIfDue(startedAt time.Time, holdMax time.Duration) bool {
	if hold == nil {
		return true
	}
	hold.mu.Lock()
	defer hold.mu.Unlock()
	if hold.pinned > 0 && time.Since(startedAt) < holdMax {
		return false
	}
	hold.committed = true
	return true
}

// Committed 判断 API 层是否已按等待到期写出响应头（首个事件之前，之后的错误只能放进流里）；nil 上为假
func (hold *StreamStartHold) Committed() bool {
	if hold == nil {
		return false
	}
	hold.mu.Lock()
	defer hold.mu.Unlock()
	return hold.committed
}

// State 返回已延长的等待与是否有现场冷启动在进行中
func (hold *StreamStartHold) State() (time.Duration, bool) {
	if hold == nil {
		return 0, false
	}
	hold.mu.Lock()
	defer hold.mu.Unlock()
	return hold.extension, hold.starting > 0
}

// Changed 返回状态变化的通知通道；nil 上为 nil 通道（永远不就绪）
func (hold *StreamStartHold) Changed() <-chan struct{} {
	if hold == nil {
		return nil
	}
	return hold.changed
}

func (hold *StreamStartHold) notify() {
	select {
	case hold.changed <- struct{}{}:
	default:
	}
}
