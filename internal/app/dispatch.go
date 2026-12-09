package app

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// dispatchQueue 按账户选择条件分组，按请求到达的先后唤醒等待账户槽位的请求
type dispatchQueue struct {
	mu     sync.Mutex
	queues map[string][]*dispatchWaiter
}

// dispatchWaiter 表示一个等待账户槽位的请求；order 为请求的到达序号，队列按它从小到大排列。
// dispatched 为调度系统（账户池或 Worker 状态变化的 wakeHeads、排队变化的 joinAt 与 leave、转交的 passOn）唤醒过它、还没被取走
// （见 notify、takeDispatched）；额度试探（quota_probe.go）唤醒登记的等待者（空出名额的接力、状态变化）只经 signal，不置位。
// 额度试探的状态变化另经 wakeHeads 广播（notifySchedulingIfAny），那一次与账户池的变化一样置位
type dispatchWaiter struct {
	key        string
	order      uint64
	wake       chan struct{}
	dispatched atomic.Bool
}

// dispatchOrders 为请求的到达序号：generateWithRetry 在第一次选号前取一个，换号重试共用，重新排队时按它插回原来的位置
var dispatchOrders atomic.Uint64

type dispatchOrderKey struct{}

// withDispatchOrder 为整个请求取一个到达序号放进选号上下文
func withDispatchOrder(ctx context.Context) context.Context {
	return context.WithValue(ctx, dispatchOrderKey{}, dispatchOrders.Add(1))
}

// dispatchOrderFromContext 返回选号上下文中的到达序号，没有时为 0
func dispatchOrderFromContext(ctx context.Context) uint64 {
	order, _ := ctx.Value(dispatchOrderKey{}).(uint64)
	return order
}

func newDispatchQueue() *dispatchQueue {
	return &dispatchQueue{queues: make(map[string][]*dispatchWaiter)}
}

// dispatchKey 返回可互相替代的请求共用的队列键；号池不同的请求分开排队，Ultra 请求不会排在普通请求之后，反之亦然。
// 排除列表（ExcludedAccountIDs，换号重试排除已尝试的账户）不进键：换号重试的请求与同模型的请求同队先到先得
// （按请求到达的先后，换号重试排回原来的位置，见 joinAt），不再各占一个队列、每次号池变化都被唤醒
func dispatchKey(selection aistudio.AccountSelection) string {
	allowed := slices.Clone(selection.AllowedAccountIDs)
	slices.Sort(allowed)
	return strings.Join([]string{
		selection.ModelID, selection.Method, selection.Capability, selection.AccountID, selection.ResourceID,
		strings.Join(allowed, ","), strconv.FormatBool(selection.PlaygroundOnly),
		strconv.FormatBool(selection.BuildOnly), strconv.FormatBool(selection.PlaygroundFirst),
		strconv.FormatBool(selection.PreferPlayground), strconv.FormatBool(selection.BuildProbe), selection.Pool.String(),
	}, "\x00")
}

// join 把请求排到同条件队列末尾（取新的到达序号），见 joinAt
func (queue *dispatchQueue) join(key string) *dispatchWaiter {
	return queue.joinAt(key, 0)
}

// joinAt 按到达序号排队：换号重试排回请求到达时的位置（排在之后到达的请求前面），否则它的主用模型截止时间照常从请求开始计，
// 却排在重试期间新到的请求之后，最早到的请求反而最容易 429。order 为 0 时取新序号排到末尾。排好后唤醒队首以复查空闲槽位
func (queue *dispatchQueue) joinAt(key string, order uint64) *dispatchWaiter {
	if order == 0 {
		order = dispatchOrders.Add(1)
	}
	waiter := &dispatchWaiter{key: key, order: order, wake: make(chan struct{}, 1)}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	waiters := queue.queues[key]
	index := len(waiters)
	for index > 0 && waiters[index-1].order > order {
		index--
	}
	waiters = slices.Insert(waiters, index, waiter)
	queue.queues[key] = waiters
	waiters[0].notify()
	return waiter
}

// leave 移除请求并在其位于队首时唤醒下一个请求
func (queue *dispatchQueue) leave(waiter *dispatchWaiter) {
	if waiter == nil {
		return
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	waiters := queue.queues[waiter.key]
	index := slices.Index(waiters, waiter)
	if index < 0 {
		return
	}
	waiters = slices.Delete(waiters, index, index+1)
	if len(waiters) == 0 {
		delete(queue.queues, waiter.key)
		return
	}
	queue.queues[waiter.key] = waiters
	if index == 0 {
		waiters[0].notify()
	}
}

// passOn 唤醒同队里排在 waiter 之后的下一个请求。带排除列表的请求（换号重试）被唤醒复查后仍要等待时调用：
// 刚空出的槽位可能在它排除的账户上，而号池变化只唤醒队首，不传下去时后面能用这个槽位的请求要等到兜底复查
func (queue *dispatchQueue) passOn(waiter *dispatchWaiter) {
	if waiter == nil {
		return
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	waiters := queue.queues[waiter.key]
	if index := slices.Index(waiters, waiter); index >= 0 && index+1 < len(waiters) {
		waiters[index+1].notify()
	}
}

// passOnDispatched 在 waiter 上次取走记录之后被调度系统唤醒过时（takeDispatched，记录随之取走）把唤醒交给同队的下一个（passOn）。
// 额度试探受限的选号以额度试探的拒绝结束、离开队列之前调用（见 runtime.go 的拒绝块 D）
func (queue *dispatchQueue) passOnDispatched(waiter *dispatchWaiter) {
	if waiter != nil && waiter.takeDispatched() {
		queue.passOn(waiter)
	}
}

// position 返回 waiter 在同条件队列中的位置（从 1 开始）与队列长度，不在队列中时位置为 0：
// 队列内逐个查找，只在真正写排队进度时调用，不在每次等待时调用
func (queue *dispatchQueue) position(waiter *dispatchWaiter) (int, int) {
	if waiter == nil {
		return 0, 0
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	waiters := queue.queues[waiter.key]
	return slices.Index(waiters, waiter) + 1, len(waiters)
}

// wakeHeads 在账户或 Worker 状态变化后唤醒每个队列的队首
func (queue *dispatchQueue) wakeHeads() {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	for _, waiters := range queue.queues {
		waiters[0].notify()
	}
}

// notify 为调度系统的唤醒：先记下来源（dispatched）再唤醒，等待者醒来时一定看得到这次的来源
func (waiter *dispatchWaiter) notify() {
	waiter.dispatched.Store(true)
	waiter.signal()
}

// takeDispatched 返回上次取走之后调度系统是否唤醒过这个等待者，并清掉记录。额度试探受限的选号在等待时与以额度试探的拒绝结束时
// 据此只把调度系统的唤醒交给同队的下一个（见 runtime.go 的 wait、quotaProbeRun.forwards 与 passOnDispatched）；不读时记录没有任何作用
func (waiter *dispatchWaiter) takeDispatched() bool {
	return waiter.dispatched.Swap(false)
}

// signal 只唤醒、不记来源（额度试探唤醒登记的等待者时直接调用，见 quota_probe.go 的 signalAll）
func (waiter *dispatchWaiter) signal() {
	select {
	case waiter.wake <- struct{}{}:
	default:
	}
}
