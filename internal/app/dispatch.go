package app

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 调度等待队列：账号池或 Worker 变化（以及排队的变化）时唤醒谁去复查。
//
// 每个队列键（dispatchKey：选择条件相同、可互相替代的请求）按到达先后排一队，变化时各键只唤醒队首；带排除账号的队首用不上时把唤醒交给同队的下一个。
//
// 同一个模型在同一个号池里会有几个键（long-/full-、流式优先 Playground、只走 Build、绑定文件），它们抢的是同一批槽位。带排队预算的生成请求（见
// poolWait.attach）因此另按（号池，模型）编成一组，跨所有键：工具续调与响应头已写出的请求（受保护的，first）排在新问题前面，同类按到达先后。
//   - 组里两类都在等时（mixed），一次变化只唤醒组里的第一个，它复查后仍要等待就把唤醒交给下一个（passOn），直到有人用上或到末尾，不回头。每个键只问
//     一个，除非排在它前面的同键请求都带排除账号：选择条件相同，前一个用不上，后面的也用不上。
//   - 连续 dispatchFollowUpRun 个槽位给了受保护的请求之后，下一个先问最早的新问题（dispatchGroup.run，从上一次给新问题起算，没有新问题在等时同样累计）。
//   - 组里有同条件（dispatchPressureKey）、占着位等待的受保护请求时（placedFirst：过了截止时间、持有占位、不在现场冷启动，见 pool_wait.go），新问题
//     看到空闲的热 Worker 也不在到达时的第一次选号与每秒复查里直接取，先等受保护的请求被唤醒取走（见 runtime.go 的 acquireLease 与 poolWait.yields）；
//     份额轮到它（上面那条照旧）时照常取，同一个账号一直空着满 poolWaitYieldMax 还没人取时也取，只取这样的账号（idleAged）。同键的新问题在 next 里
//     只在排在它前面的同键请求都带排除账号时才问，所以压力期间调度多半只经份额交到它手上
//   - 组里只有一类时没有先后可言，各键照原来的方式唤醒队首。
//   - 不进组的请求（计数、转写等没有排队预算的选号，指定账号的请求，新问题改用的 MODEL_FALLBACKS 目标模型，long- 的续写运行）照原来的方式唤醒；与两类都在等的
//     组同键时，它们自己按到达先后排（headLocked、passOn 跳过组里的），与组里的第一个同时被唤醒。
//
// 唤醒不会丢：两类都在等时，每次变化从组里的第一个问起；手里有还没转交的唤醒（dispatched）的请求要么再次等待时转交，要么离开时从头再问一遍；
// 顺序会变的时候（加入、换类、取得槽位后计数变化、从现场冷启动回来）同样从头问；从两类变成一类时唤醒组里各键的队首，从一类变成两类时另唤醒同键里
// 不进组的第一个。组里的第一个总在听唤醒：现场冷启动期间不听的请求标记 aside，转交时跳过

// dispatchFollowUpRun 为组里连续多少个槽位给了受保护的请求之后，下一个先问最早的新问题：续调一直排满时新问题约拿到 1/9 的槽位
const dispatchFollowUpRun = 8

// dispatchQueue 按账户选择条件分组，按请求到达的先后唤醒等待账户槽位的请求；groups 为按（号池，模型）的组（见本文件开头）
type dispatchQueue struct {
	mu     sync.Mutex
	queues map[string][]*dispatchWaiter
	groups map[string]*dispatchGroup
}

// dispatchGroup 为同一个号池与模型、带排队预算的等待者，跨所有队列键：waiters 按服务顺序排列（受保护的在前，同类按到达先后）；
// run 为上一次给新问题槽位之后给了受保护的请求多少个。组空了就删掉
type dispatchGroup struct {
	key     string
	waiters []*dispatchWaiter
	run     int
	// idle 为让路的新问题看到的空闲账号从什么时候起一直空着（见 idleAged），组里没有人等时随组一起丢掉
	idle map[string]dispatchIdle
}

// dispatchIdle 为一个账号最早与最近一次被让路的新问题看到空着的时刻
type dispatchIdle struct{ first, last time.Time }

// dispatchIdleGap 为两次看到之间隔多久以内算一直空着：让路的新问题每秒复查一次（schedulingRecheck），留半次的余量
const dispatchIdleGap = schedulingRecheck + schedulingRecheck/2

// mixed 判断两类请求都在等；nil 为假
func (group *dispatchGroup) mixed() bool {
	return group != nil && len(group.waiters) > 1 && group.waiters[0].first && !group.waiters[len(group.waiters)-1].first
}

// next 返回 after 之后该唤醒的等待者（nil 表示从头），没有时返回 nil：服务顺序，连续给了 dispatchFollowUpRun 个受保护的之后最早的新问题排在最前；
// 每个键只问一个，除非排在前面的同键等待者都带排除账号（含这次选号里有账号现场启动失败的，见 place）；跳过正在现场冷启动的。只在两类都在等时有意义
func (group *dispatchGroup) next(after *dispatchWaiter) *dispatchWaiter {
	lead := 0
	if group.run >= dispatchFollowUpRun {
		lead = max(slices.IndexFunc(group.waiters, func(waiter *dispatchWaiter) bool { return !waiter.first && !waiter.aside }), 0)
	}
	asked, found := make(map[string]bool, 4), after == nil
	for step := range group.waiters {
		index := step
		switch {
		case step == 0:
			index = lead
		case step <= lead:
			index = step - 1
		}
		waiter := group.waiters[index]
		switch {
		case waiter == after:
			found = true
		case waiter.aside:
			continue
		case found && !asked[waiter.key]:
			return waiter
		}
		if !waiter.excluded {
			asked[waiter.key] = true
		}
	}
	return nil
}

// insertWaiter 把 waiter 插进按 before 排好的等待者，与它不分先后的排在它前面
func insertWaiter(waiters []*dispatchWaiter, waiter *dispatchWaiter, before func(*dispatchWaiter, *dispatchWaiter) bool) []*dispatchWaiter {
	index := len(waiters)
	for index > 0 && before(waiter, waiters[index-1]) {
		index--
	}
	return slices.Insert(waiters, index, waiter)
}

// arrivedBefore 判断 left 先于 right 到达；servedBefore 判断 left 该先于 right 取得槽位：都在组里、类别不同时受保护的在前，否则按到达先后
func arrivedBefore(left *dispatchWaiter, right *dispatchWaiter) bool { return left.order < right.order }

func servedBefore(left *dispatchWaiter, right *dispatchWaiter) bool {
	if left.group != nil && right.group != nil && left.first != right.first {
		return left.first
	}
	return arrivedBefore(left, right)
}

// dispatchWaiter 表示一个等待账户槽位的请求；order 为请求的到达序号，队列按它从小到大排列。
// dispatched 为调度系统（账户池或 Worker 状态变化的 wakeHeads、排队变化的 joinAt 与 leave、转交的 passOn）唤醒过它、还没被取走
// （见 notify、takeDispatched）；额度试探（quota_probe.go）唤醒登记的等待者（空出名额的接力、状态变化）只经 signal，不置位。
// 额度试探的状态变化另经 wakeHeads 广播（notifySchedulingIfAny），那一次与账户池的变化一样置位。
// group 为所在的组（不进组时为 nil，创建后不变），first 为受保护的请求，excluded 为带排除账号、或这次选号里有账号现场启动失败的选号（后者见 place），
// aside 为正在现场冷启动、不听唤醒（见 stepAside），placed 为持有占位、pressure 为比较让路的键（见 place）；first、excluded、aside、placed 与 pressure
// 持有队列的锁时读写
type dispatchWaiter struct {
	key        string
	order      uint64
	group      *dispatchGroup
	first      bool
	excluded   bool
	aside      bool
	placed     bool
	pressure   string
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
	return &dispatchQueue{queues: make(map[string][]*dispatchWaiter), groups: make(map[string]*dispatchGroup)}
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
// 却排在重试期间新到的请求之后，最早到的请求反而最容易 429。order 为 0 时取新序号排到末尾。排好后唤醒队首以复查空闲槽位。不进组
func (queue *dispatchQueue) joinAt(key string, order uint64) *dispatchWaiter {
	return queue.joinClass(key, "", order, false, false)
}

// joinClass 与 joinAt 相同，另编进 group 的组（空串为不进组）：first 为受保护的请求，excluded 为带排除账号的选号
func (queue *dispatchQueue) joinClass(key string, group string, order uint64, first bool, excluded bool) *dispatchWaiter {
	if order == 0 {
		order = dispatchOrders.Add(1)
	}
	waiter := &dispatchWaiter{key: key, order: order, first: first, excluded: excluded, wake: make(chan struct{}, 1)}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	queue.queues[key] = insertWaiter(queue.queues[key], waiter, arrivedBefore)
	if group != "" {
		waiter.group = queue.groups[group]
		if waiter.group == nil {
			waiter.group = &dispatchGroup{key: group}
			queue.groups[group] = waiter.group
		}
	}
	mixed := waiter.group.mixed()
	if waiter.group != nil {
		waiter.group.waiters = insertWaiter(waiter.group.waiters, waiter, servedBefore)
	}
	if waiter.group.mixed() {
		queue.askAgainLocked(waiter.group, mixed)
	} else {
		queue.headLocked(key).notify()
	}
	return waiter
}

// askAgainLocked 在组里的等待者或顺序变化之后重新唤醒：两类都在等时从组里的第一个问起；两类都在等与只有一类之间转换时（mixed 为变化之前）另唤醒
// 组里各键的队首（headLocked），之后按新的方式唤醒。调用方持有锁
func (queue *dispatchQueue) askAgainLocked(group *dispatchGroup, mixed bool) {
	if group.mixed() {
		group.next(nil).notify()
	}
	if group.mixed() == mixed {
		return
	}
	woken := make(map[string]bool, 4)
	for _, waiter := range group.waiters {
		if !woken[waiter.key] {
			woken[waiter.key] = true
			queue.headLocked(waiter.key).notify()
		}
	}
}

// headLocked 返回一次变化时该键要唤醒的队首：最早到的一个；组里两类都在等时组里的由组唤醒，只在不进组的里取（没有时为 nil）。调用方持有锁
func (queue *dispatchQueue) headLocked(key string) *dispatchWaiter {
	for _, waiter := range queue.queues[key] {
		if !waiter.group.mixed() {
			return waiter
		}
	}
	return nil
}

// leave 移除请求并在其位于队首时唤醒下一个请求
func (queue *dispatchQueue) leave(waiter *dispatchWaiter) {
	queue.leaveWith(waiter, false)
}

// leaveWith 与 leave 相同，granted 为请求取得了槽位：记进组的计数（见 dispatchGroup.run）。组里两类都在等时，取得槽位、排在第一个，或手里还有没转交的
// 唤醒的请求离开后从头问起，其余的离开不影响别人。让出队列之后（yieldQueue）才取得槽位的请求已不在队列里，同样计数
func (queue *dispatchQueue) leaveWith(waiter *dispatchWaiter, granted bool) {
	if waiter == nil {
		return
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	group := waiter.group
	index := slices.Index(queue.queues[waiter.key], waiter)
	if index < 0 {
		if group != nil {
			group = queue.groups[group.key]
		}
		if granted && group != nil {
			group.count(waiter)
			if group.mixed() {
				group.next(nil).notify()
			}
		}
		return
	}
	mixed, head := group.mixed(), queue.headLocked(waiter.key) == waiter
	ask := mixed && (granted || group.next(nil) == waiter || waiter.takeDispatched())
	if granted {
		group.count(waiter)
	}
	if waiters := slices.Delete(queue.queues[waiter.key], index, index+1); len(waiters) == 0 {
		delete(queue.queues, waiter.key)
	} else {
		queue.queues[waiter.key] = waiters
	}
	if group != nil {
		group.remove(waiter)
		if len(group.waiters) == 0 {
			delete(queue.groups, group.key)
		}
	}
	switch {
	case ask || mixed && !group.mixed():
		queue.askAgainLocked(group, mixed)
	case head:
		queue.headLocked(waiter.key).notify()
	}
}

// count 记一个给了 waiter 的槽位；nil 时不做任何事
func (group *dispatchGroup) count(waiter *dispatchWaiter) {
	switch {
	case group == nil:
	case waiter.first:
		group.run++
	default:
		group.run = 0
	}
}

func (group *dispatchGroup) remove(waiter *dispatchWaiter) {
	if index := slices.Index(group.waiters, waiter); index >= 0 {
		group.waiters = slices.Delete(group.waiters, index, index+1)
	}
}

// passOn 唤醒同队里排在 waiter 之后的下一个请求。带排除列表的请求（换号重试）被唤醒复查后仍要等待时调用：
// 刚空出的槽位可能在它排除的账户上，而号池变化只唤醒队首，不传下去时后面能用这个槽位的请求要等到兜底复查。
// 组里两类都在等时交给组里的下一个（dispatchGroup.next），不论带不带排除账号都要转交（见 runtime.go 的 wait）
func (queue *dispatchQueue) passOn(waiter *dispatchWaiter) {
	if waiter == nil {
		return
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if waiter.group.mixed() {
		waiter.group.next(waiter).notify()
		return
	}
	waiters := queue.queues[waiter.key]
	index := slices.Index(waiters, waiter)
	if index < 0 {
		return
	}
	for _, next := range waiters[index+1:] {
		if !next.group.mixed() {
			next.notify()
			return
		}
	}
}

// mixed 判断 waiter 所在的组里两类请求都在等；不进组的为假
func (queue *dispatchQueue) mixed(waiter *dispatchWaiter) bool {
	if waiter == nil || waiter.group == nil {
		return false
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return waiter.group.mixed()
}

// stepAside 标记 waiter 开始现场冷启动、不听唤醒（十几秒以上），直到 refresh：组里两类都在等时跳过它，手里的唤醒交给别人。它仍在队列里：组里只有一类时
// 与原来相同，占着它的键的队首。不进组的不做任何事
func (queue *dispatchQueue) stepAside(waiter *dispatchWaiter) {
	if waiter == nil || waiter.group == nil {
		return
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	waiter.aside = true
	if waiter.group.mixed() {
		waiter.group.next(nil).notify()
	}
}

// refresh 在 waiter 再次等待之前更新它：从现场冷启动回来重新听唤醒，排队期间变成受保护的（first：响应头写出）换到前一类。有变化时从头问起；
// 不进组的与没有变化的不做任何事
func (queue *dispatchQueue) refresh(waiter *dispatchWaiter, first bool) {
	if waiter == nil || waiter.group == nil {
		return
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	if waiter.first == first && !waiter.aside {
		return
	}
	group, mixed := waiter.group, waiter.group.mixed()
	waiter.aside = false
	if waiter.first != first {
		group.remove(waiter)
		waiter.first = first
		group.waiters = insertWaiter(group.waiters, waiter, servedBefore)
	}
	queue.askAgainLocked(group, mixed)
}

// place 记下 waiter 是否持有占位、比较让路的键（每次等待之前调用，见 runtime.go 的 wait）：受保护的请求持有占位时同条件的新问题让路（见
// pressured）。failed 为这次选号里有账号现场启动失败、不再用它：之后按带排除账号处理（只置上、不清除），同键的新问题能用它用不上的账号，
// 一次唤醒落到它身上时接着交给同键的下一个（见 next），否则账号每空出一次让路的新问题都要再等 poolWaitYieldMax。不进组的不做任何事
func (queue *dispatchQueue) place(waiter *dispatchWaiter, placed bool, pressure string, failed bool) {
	if waiter == nil || waiter.group == nil {
		return
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	waiter.placed, waiter.pressure = placed, pressure
	waiter.excluded = waiter.excluded || failed
}

// dispatchPressureKey 为比较让路的键：dispatchKey 去掉流式优先 Playground 的两个标志。流式优先 Playground 的选号先以 PlaygroundFirst 不等待地选一次，
// 排队时改用 PreferPlayground（见 stream_channel.go），排着队的续调与刚到的新问题键不同，能用的账号却相同
func dispatchPressureKey(selection aistudio.AccountSelection) string {
	selection.PlaygroundFirst, selection.PreferPlayground = false, false
	return dispatchKey(selection)
}

// pressured 判断 group 组里有让路键为 key、占着位等待的受保护请求（见 placedFirst）：这时同条件的新问题让路（见 runtime.go 的 acquireLease）
func (queue *dispatchQueue) pressured(group string, key string) bool {
	if group == "" {
		return false
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	return queue.groups[group].placedFirst(key)
}

// placedFirst 判断组里有让路键为 key、占着位等待的受保护请求（已过截止时间、持有占位，多半已经等了很久；不在现场冷启动）。nil 为假。带排除账号、
// 这次选号里有账号现场启动失败的同样算：它们多半正是中途 429、换过号的续调；它们用不上的账号空着满 poolWaitYieldMax 之后新问题照常取（见 idleAged）。
// 调用方持有锁
func (group *dispatchGroup) placedFirst(key string) bool {
	return group != nil && slices.ContainsFunc(group.waiters, func(waiter *dispatchWaiter) bool {
		return waiter.first && waiter.placed && !waiter.aside && waiter.pressure == key
	})
}

// idleAged 记下让路的新问题这一次看到 group 组里空着的账号 accounts，返回其中已经一直空着满 poolWaitYieldMax 的（这么久还没有受保护的请求取走，
// 多半是它们用不上）。一直空着按组里所有让路的新问题看到的算：两次看到之间隔了 dispatchIdleGap 以上的从这一次重新算；所以账号空出、被取走、
// 又空出时都从空出算起，一个接一个空出的账号不会因为新问题让了很久就被它取走。没有这个组（不进组）时都算满
func (queue *dispatchQueue) idleAged(group string, accounts []string, now time.Time) []string {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	target := queue.groups[group]
	if target == nil {
		return accounts
	}
	if target.idle == nil {
		target.idle = make(map[string]dispatchIdle, len(accounts))
	}
	for accountID, seen := range target.idle {
		if now.Sub(seen.last) > dispatchIdleGap {
			delete(target.idle, accountID)
		}
	}
	var aged []string
	for _, accountID := range accounts {
		seen, ok := target.idle[accountID]
		if !ok {
			seen.first = now
		}
		seen.last = now
		target.idle[accountID] = seen
		if now.Sub(seen.first) >= poolWaitYieldMax {
			aged = append(aged, accountID)
		}
	}
	return aged
}

// passOnDispatched 在 waiter 上次取走记录之后被调度系统唤醒过时（takeDispatched，记录随之取走）把唤醒交给同队的下一个（passOn）。
// 额度试探受限的选号以额度试探的拒绝结束、离开队列之前调用（见 runtime.go 的拒绝块 D）
func (queue *dispatchQueue) passOnDispatched(waiter *dispatchWaiter) {
	if waiter != nil && waiter.takeDispatched() {
		queue.passOn(waiter)
	}
}

// position 返回 waiter 在同条件队列中的位置（从 1 开始，按取得槽位的先后：同组里受保护的在前）与队列长度，不在队列中时位置为 0：
// 队列内逐个查找，只在真正写排队进度时调用，不在每次等待时调用
func (queue *dispatchQueue) position(waiter *dispatchWaiter) (int, int) {
	if waiter == nil {
		return 0, 0
	}
	queue.mu.Lock()
	defer queue.mu.Unlock()
	waiters := queue.queues[waiter.key]
	if !slices.Contains(waiters, waiter) {
		return 0, len(waiters)
	}
	position := 1
	for _, other := range waiters {
		if other != waiter && servedBefore(other, waiter) {
			position++
		}
	}
	return position, len(waiters)
}

// wakeHeads 在账户或 Worker 状态变化后唤醒每个队列的队首；两类都在等的组只唤醒组里的第一个（见本文件开头）
func (queue *dispatchQueue) wakeHeads() {
	queue.mu.Lock()
	defer queue.mu.Unlock()
	for key := range queue.queues {
		queue.headLocked(key).notify()
	}
	for _, group := range queue.groups {
		if group.mixed() {
			group.next(nil).notify()
		}
	}
}

// notify 为调度系统的唤醒：先记下来源（dispatched）再唤醒，等待者醒来时一定看得到这次的来源；nil 时不做任何事
func (waiter *dispatchWaiter) notify() {
	if waiter == nil {
		return
	}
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
