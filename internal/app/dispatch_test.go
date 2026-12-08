package app

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"
)

// TestDispatchJoinAtArrivalOrder 等待队列按请求的到达序号排列：换号重试带着请求到达时的序号重新排队，排回之后到达的请求前面；
// 没有序号的排到末尾；插到队首的请求被唤醒复查
func TestDispatchJoinAtArrivalOrder(t *testing.T) {
	queue := newDispatchQueue()
	retried := dispatchOrderFromContext(withDispatchOrder(context.Background()))
	if retried == 0 {
		t.Fatal("到达序号不应为 0")
	}
	if got := dispatchOrderFromContext(context.Background()); got != 0 {
		t.Fatalf("没有到达序号的上下文应返回 0，实际 %d", got)
	}
	const key = "model"
	first := queue.join(key)
	second := queue.join(key)
	<-first.wake
	order := func() []*dispatchWaiter {
		queue.mu.Lock()
		defer queue.mu.Unlock()
		return slices.Clone(queue.queues[key])
	}
	head := queue.joinAt(key, retried)
	if got := order(); !slices.Equal(got, []*dispatchWaiter{head, first, second}) {
		t.Fatal("换号重试应排回之后到达的请求前面")
	}
	select {
	case <-head.wake:
	default:
		t.Fatal("插到队首的请求应被唤醒复查")
	}
	tail := queue.joinAt(key, 0)
	if got := order(); got[len(got)-1] != tail {
		t.Fatal("没有到达序号的请求应排到末尾")
	}
	for _, waiter := range []*dispatchWaiter{head, first, second, tail} {
		queue.leave(waiter)
	}
	if len(order()) != 0 {
		t.Fatal("全部离开后队列应为空")
	}
}

// TestPoolChangeAfterWakeNotLost 账户池变化的转发协程（forwardPoolChanges）唤醒队首之后、回去等下一次变化之前又发生的变化
// （紧接着另一个请求释放租约）照样转发，再唤醒一次队首。原先唤醒之后才取下一次变化的通道，其间的变化关掉的是还没取的那个通道，
// 转发协程取到的已是新通道，这次变化就丢了：队首已按上一次变化复查过、回去等待，空出的账号要等兜底复查（1s）才被看到，
// 主用模型的请求可能因此排队超限 429。钩子让转发协程停在唤醒之后，变化确定地落在这段间隙里
func TestPoolChangeAfterWakeNotLost(t *testing.T) {
	service, pool := primaryBusyService(t, nil, primaryTestA, primaryTestB)
	manager := service.workers
	waiter := manager.dispatch.join("pool-change-after-wake")
	defer manager.dispatch.leave(waiter)
	paused, resume := make(chan struct{}), make(chan struct{})
	var pauseOnce sync.Once
	hook := func() {
		pauseOnce.Do(func() {
			close(paused)
			<-resume
		})
	}
	manager.poolChangesForwarded.Store(&hook)
	release := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(func() {
		release()
		manager.poolChangesForwarded.Store(nil)
	})
	// 释放 A 的租约（账户池变化），直到转发协程唤醒队首后停在钩子里（转发协程还没开始等时的变化不转发，再释放一次即可）
	if !waitUntil(5*time.Second, func() bool {
		holdLease(t, pool, primaryTestA)()
		select {
		case <-paused:
			return true
		default:
			return false
		}
	}) {
		t.Fatal("账户池变化没有转发")
	}
	// 队首已被唤醒、复查后回去等待；转发协程还停在唤醒之后时 B 的租约释放
	drainWake(waiter)
	holdLease(t, pool, primaryTestB)()
	release()
	select {
	case <-waiter.wake:
	case <-time.After(5 * time.Second):
		t.Fatal("转发协程唤醒队首之后发生的账户池变化丢了：队首没有再被唤醒，空出的账号要等兜底复查")
	}
}
