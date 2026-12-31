package app

import (
	"fmt"
	"maps"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"
)

// 等待队列按（号池，模型）的组（dispatch.go 开头）的测试：只测队列本身，不起协程，唤醒逐个取走，随机用例用固定的种子

// takeWake 取走一个唤醒（记录随之取走），返回有没有
func takeWake(waiter *dispatchWaiter) bool {
	select {
	case <-waiter.wake:
		waiter.takeDispatched()
		return true
	default:
		return false
	}
}

// wokenOf 取走并返回被唤醒的等待者
func wokenOf(waiters []*dispatchWaiter) []*dispatchWaiter {
	var woken []*dispatchWaiter
	for _, waiter := range waiters {
		if takeWake(waiter) {
			woken = append(woken, waiter)
		}
	}
	return woken
}

func without(waiters []*dispatchWaiter, left *dispatchWaiter) []*dispatchWaiter {
	return slices.DeleteFunc(slices.Clone(waiters), func(waiter *dispatchWaiter) bool { return waiter == left })
}

// TestDispatchGroupChain 随机生成 400 组队列（4 个键，两类请求，三成带排除账号），逐个放出槽位直到排空：两类都在等时一次变化一次只唤醒一个，
// 用不上就交给下一个，到末尾为止，每个该问的正好问一次（排在前面的同键请求不带排除账号时后面的不问）；第一个问到的是受保护的，连续 8 个之后是最早的
// 新问题；取得槽位的离开之后一定还有人被唤醒；全部离开后不留下队列与组
func TestDispatchGroupChain(t *testing.T) {
	random := rand.New(rand.NewSource(1))
	granted, longest := map[bool]int{}, 0
	for round := range 400 {
		queue := newDispatchQueue()
		var waiting []*dispatchWaiter
		share := []float64{0.2, 0.5, 0.95}[round%3]
		for index := range 1 + random.Intn(40) {
			waiting = append(waiting, queue.joinClass(fmt.Sprint("key-", random.Intn(4)), "group", uint64(index+1), random.Float64() < share, random.Float64() < 0.3))
		}
		inRow := 0
		for len(waiting) > 0 {
			wokenOf(waiting)
			group := queue.groups["group"]
			if !group.mixed() {
				waiter := waiting[random.Intn(len(waiting))]
				queue.leaveWith(waiter, random.Intn(2) == 0)
				waiting = without(waiting, waiter)
				if inRow = 0; len(waiting) > 0 {
					inRow = group.run
				}
				continue
			}
			queue.wakeHeads()
			var asked []*dispatchWaiter
			for woken := wokenOf(waiting); len(woken) > 0; woken = wokenOf(waiting) {
				if len(woken) != 1 || slices.Contains(asked, woken[0]) {
					t.Fatalf("第 %d 组：两类都在等时一次唤醒了 %d 个，或同一个问了两次", round, len(woken))
				}
				asked = append(asked, woken[0])
				queue.passOn(woken[0])
			}
			lead := asked[0]
			oldest := group.waiters[slices.IndexFunc(group.waiters, func(waiter *dispatchWaiter) bool { return waiter.first == (inRow < dispatchFollowUpRun) })]
			if lead != oldest {
				t.Fatalf("第 %d 组：已连续给了 %d 个受保护的，先问到 first=%v order=%d，期望 order=%d", round, inRow, lead.first, lead.order, oldest.order)
			}
			blocked, want := map[string]bool{}, 0
			for _, waiter := range append([]*dispatchWaiter{lead}, without(group.waiters, lead)...) {
				if !blocked[waiter.key] {
					want++
				}
				blocked[waiter.key] = blocked[waiter.key] || !waiter.excluded
			}
			if len(asked) != want {
				t.Fatalf("第 %d 组：一次变化问了 %d 个，期望 %d 个", round, len(asked), want)
			}
			longest = max(longest, len(asked))
			granted[lead.first]++
			if inRow++; !lead.first {
				inRow = 0
			}
			queue.leaveWith(lead, true)
			waiting = without(waiting, lead)
			if !slices.ContainsFunc(waiting, func(waiter *dispatchWaiter) bool { return len(waiter.wake) > 0 }) {
				t.Fatalf("第 %d 组：取得槽位的离开之后没有人被唤醒", round)
			}
			if random.Intn(5) == 0 {
				waiter := waiting[random.Intn(len(waiting))]
				queue.leave(waiter)
				waiting = without(waiting, waiter)
				if len(waiting) == 0 {
					break
				}
				inRow = group.run
			}
		}
		if len(queue.queues) != 0 || len(queue.groups) != 0 {
			t.Fatalf("第 %d 组：全部离开后还有 %d 个队列、%d 个组", round, len(queue.queues), len(queue.groups))
		}
	}
	if granted[true] < 1000 || granted[false] < 100 || longest < 10 {
		t.Fatalf("随机用例覆盖不够：受保护的 %d 个、新问题 %d 个、最长问了 %d 个", granted[true], granted[false], longest)
	}
}

// TestDispatchGroupOrder 几种随机用例不容易走到的先后：连续给了 8 个之后最早的新问题在现场冷启动时由下一个新问题顶上；与组同键、不进组的请求自己
// 先到先得，转交时跳过组里的；同条件队列的位置按取得槽位的先后；加入与离开的唤醒
func TestDispatchGroupOrder(t *testing.T) {
	queue := newDispatchQueue()
	expect := func(when string, waiters []*dispatchWaiter, want ...*dispatchWaiter) {
		t.Helper()
		if woken := wokenOf(waiters); !slices.Equal(woken, want) {
			t.Fatalf("%s：唤醒了 %d 个，期望 %d 个", when, len(woken), len(want))
		}
	}
	const key, other, group = "key", "other", "group"
	outsideA := queue.joinClass(key, "", 1, false, true)
	fresh := queue.joinClass(key, group, 2, false, false)
	outsideB := queue.joinClass(key, "", 4, false, false)
	freshOther := queue.joinClass(other, group, 5, false, false)
	followUp := queue.joinClass(key, group, 6, true, false)
	all := []*dispatchWaiter{outsideA, fresh, outsideB, freshOther, followUp}
	wokenOf(all)
	queue.wakeHeads()
	expect("一次变化", all, outsideA, followUp)
	queue.passOn(outsideA)
	expect("不进组的转交", all, outsideB)
	queue.passOn(followUp)
	expect("组里的转交，同键的新问题不问", all, freshOther)
	for waiter, want := range map[*dispatchWaiter]int{outsideA: 1, fresh: 3, outsideB: 3, followUp: 3} {
		if position, total := queue.position(waiter); position != want || total != 4 {
			t.Errorf("到达序号 %d 的位置 = %d/%d，期望 %d/4", waiter.order, position, total, want)
		}
	}
	queue.groups[group].run = dispatchFollowUpRun
	queue.stepAside(fresh)
	expect("最早的新问题去冷启动", all, freshOther)
	queue.refresh(fresh, false)
	expect("冷启动回来", all, fresh)
	queue.leaveWith(fresh, true)
	expect("新问题取得槽位", all, followUp)
	queue.leave(followUp)
	expect("只剩一类", all, freshOther)
	queue.leave(outsideA)
	expect("不进组的队首离开", all, outsideB)
	queue.leave(outsideB)
	queue.leave(freshOther)
	expect("全部离开", all)

	first, second := queue.joinClass(key, group, 1, true, false), queue.joinClass(other, group, 2, true, false)
	freshA, freshB := queue.joinClass("key-a", group, 3, false, false), queue.joinClass("key-b", group, 4, false, false)
	all = []*dispatchWaiter{first, second, freshA, freshB}
	wokenOf(all)
	queue.leave(second)
	expect("不是第一个、手里没有唤醒的离开", all)
	second = queue.joinClass(other, group, 2, true, false)
	all[1] = second
	wokenOf(all)
	queue.leave(first)
	expect("第一个离开", all, second)
	queue.wakeHeads()
	expect("又一次变化", all, second)
	queue.passOn(second)
	queue.leave(second)
	expect("转交在途时只剩一类，各键的队首都问", all, freshA, freshB)
	queue.leave(freshA)
	queue.leave(freshB)

	first, second = queue.joinClass(key, group, 1, true, false), queue.joinClass(other, group, 2, true, false)
	freshA = queue.joinClass("key-a", group, 3, false, false)
	all = []*dispatchWaiter{first, second, freshA}
	wokenOf(all)
	queue.leave(freshA)
	expect("最后一个新问题离开，不是第一个，只剩的一类各键的队首都问", all, first, second)
	queue.leave(first)
	queue.leave(second)
	if len(queue.queues) != 0 || len(queue.groups) != 0 {
		t.Fatal("全部离开后应为空")
	}
}

// legacyDispatch 为没有组时的等待队列（按键先到先得，变化时唤醒各键队首）：只给下面的对照用
type legacyDispatch map[string][]*dispatchWaiter

func (queue legacyDispatch) join(key string, order uint64) *dispatchWaiter {
	waiter := &dispatchWaiter{key: key, order: order, wake: make(chan struct{}, 1)}
	index := len(queue[key])
	for index > 0 && queue[key][index-1].order > order {
		index--
	}
	queue[key] = slices.Insert(queue[key], index, waiter)
	queue[key][0].notify()
	return waiter
}

func (queue legacyDispatch) leave(waiter *dispatchWaiter) {
	index := slices.Index(queue[waiter.key], waiter)
	queue[waiter.key] = slices.Delete(queue[waiter.key], index, index+1)
	if len(queue[waiter.key]) == 0 {
		delete(queue, waiter.key)
	} else if index == 0 {
		queue[waiter.key][0].notify()
	}
}

func (queue legacyDispatch) passOn(waiter *dispatchWaiter) {
	if index := slices.Index(queue[waiter.key], waiter); index+1 < len(queue[waiter.key]) {
		queue[waiter.key][index+1].notify()
	}
}

func (queue legacyDispatch) wakeHeads() {
	for _, waiters := range queue {
		waiters[0].notify()
	}
}

// TestDispatchGroupSingleClassUnchanged 组里只有一类请求在等时（都是新问题，或都是续调；另有同键不进组的），每个操作唤醒的人、唤醒的来源记录与
// 队列位置都与没有组时逐项相同：随机操作（加入、离开、取得槽位、转交、变化、现场冷启动前后）同时作用于两份队列，每步之后比较
func TestDispatchGroupSingleClassUnchanged(t *testing.T) {
	for seed := range int64(300) {
		random := rand.New(rand.NewSource(seed))
		first := seed%2 == 0
		queue, legacy := newDispatchQueue(), legacyDispatch{}
		var waiting, before []*dispatchWaiter
		for step := range 300 {
			index := 0
			if len(waiting) > 0 {
				index = random.Intn(len(waiting))
			}
			switch action := random.Intn(9); {
			case action < 3 || len(waiting) == 0:
				key, order, group := fmt.Sprint("key-", random.Intn(3)), uint64((1000+step-random.Intn(40))*1000+step), "group"
				grouped := random.Intn(4) > 0
				if !grouped {
					group = ""
				}
				waiting = append(waiting, queue.joinClass(key, group, order, first && grouped, random.Intn(3) == 0))
				before = append(before, legacy.join(key, order))
			case action < 5:
				queue.leaveWith(waiting[index], action == 3)
				legacy.leave(before[index])
				waiting, before = slices.Delete(waiting, index, index+1), slices.Delete(before, index, index+1)
			case action == 5:
				queue.passOn(waiting[index])
				legacy.passOn(before[index])
			case action == 6:
				queue.stepAside(waiting[index])
			case action == 7:
				queue.refresh(waiting[index], waiting[index].first)
			default:
				queue.wakeHeads()
				legacy.wakeHeads()
			}
			for index, waiter := range waiting {
				woken, dispatched := len(waiter.wake) > 0, waiter.dispatched.Load()
				if woken != (len(before[index].wake) > 0) || dispatched != before[index].dispatched.Load() {
					t.Fatalf("种子 %d 第 %d 步：第 %d 个等待者 唤醒=%v 来源=%v，没有组时不同", seed, step, index, woken, dispatched)
				}
				position, total := queue.position(waiter)
				if waiters := legacy[waiter.key]; position != slices.Index(waiters, before[index])+1 || total != len(waiters) {
					t.Fatalf("种子 %d 第 %d 步：位置 %d/%d，没有组时为 %d/%d", seed, step, position, total, slices.Index(waiters, before[index])+1, len(waiters))
				}
				if random.Intn(3) == 0 && woken {
					<-waiter.wake
					<-before[index].wake
				}
				if random.Intn(4) == 0 && waiter.takeDispatched() != before[index].takeDispatched() {
					t.Fatalf("种子 %d 第 %d 步：来源记录不同", seed, step)
				}
			}
		}
	}
}

// wakeModel 为一个号池的模型：free 为空出的账号，waiters 为按选号循环（runtime.go 的 acquireLease）一步步走的请求。没有每秒一次的兜底复查：
// 一个请求只在被唤醒时才复查
type wakeModel struct {
	random  *rand.Rand
	queue   *dispatchQueue
	free    map[int]bool
	pending bool
	waiters []*modelWaiter
	order   uint64
	log     []string
}

// modelWaiter 为模型里的一个请求：key 为它的队列键（决定能用哪些账号），excluded 为排除的账号。phase 为它走到哪一步；seen 为这次复查看到的空闲账号
type modelWaiter struct {
	key       int
	group     string
	excluded  map[int]bool
	order     uint64
	protected bool
	waiter    *dispatchWaiter
	yielded   *dispatchWaiter
	phase     modelPhase
	seen      []int
}

type modelPhase uint8

const (
	modelListening modelPhase = iota
	modelChecking
	modelColdStart
)

const (
	modelAccounts = 6
	modelKeys     = 4
)

// usable 判断请求能不能用这个账号：键 0 能用全部账号，其余各键只能用其中一部分（绑定文件、只走一个通道等），再去掉排除的
func (request *modelWaiter) usable(account int) bool {
	return !request.excluded[account] && (request.key == 0 || account%modelKeys >= request.key-1)
}

func (model *wakeModel) note(format string, values ...any) {
	model.log = append(model.log, fmt.Sprintf(format, values...))
}

// check 开始一次复查：看到这一刻空闲的账号
func (model *wakeModel) check(request *modelWaiter) {
	request.phase, request.seen = modelChecking, slices.Sorted(maps.Keys(model.free))
}

// end 结束一个请求
func (model *wakeModel) end(request *modelWaiter, granted bool) {
	model.queue.leaveWith(orWaiter(request.waiter, request.yielded), granted)
	model.waiters = slices.DeleteFunc(model.waiters, func(other *modelWaiter) bool { return other == request })
}

func orWaiter(left *dispatchWaiter, right *dispatchWaiter) *dispatchWaiter {
	if left != nil {
		return left
	}
	return right
}

// finish 结束一次复查：看到的账号里有能用、还空着的就取走，否则再次等待（与 acquireLease 的 wait 相同的规则）
func (model *wakeModel) finish(request *modelWaiter) {
	for _, account := range request.seen {
		if model.free[account] && request.usable(account) {
			delete(model.free, account)
			model.note("%d 取得 %d", request.order, account)
			model.end(request, true)
			return
		}
	}
	if request.waiter == nil {
		request.waiter = model.queue.joinClass(fmt.Sprint("key-", request.key), request.group, request.order, request.protected, len(request.excluded) > 0)
		request.yielded = nil
	} else if model.queue.refresh(request.waiter, request.protected); model.queue.mixed(request.waiter) {
		model.queue.passOnDispatched(request.waiter)
	} else if len(request.excluded) > 0 {
		model.queue.passOn(request.waiter)
	}
	request.phase = modelListening
}

// coldStart 开始现场冷启动（与 acquireLease 的 yieldQueue 相同）
func (model *wakeModel) coldStart(request *modelWaiter) {
	request.phase = modelColdStart
	if request.waiter == nil {
		return
	}
	if len(request.excluded) == 0 {
		model.queue.stepAside(request.waiter)
		return
	}
	model.queue.passOn(request.waiter)
	model.queue.leave(request.waiter)
	request.waiter, request.yielded = nil, request.waiter
}

// step 随机走一步，返回真为走了；quiet 为真时只让已经开始的事走完，不再有新的变化与请求
func (model *wakeModel) step(quiet bool) bool {
	var steps []func()
	if model.pending {
		steps = append(steps, func() {
			model.pending = false
			model.note("转发变化")
			model.queue.wakeHeads()
		})
	}
	for _, request := range model.waiters {
		switch request.phase {
		case modelListening:
			if len(request.waiter.wake) > 0 {
				steps = append(steps, func() {
					<-request.waiter.wake
					model.note("%d 醒来", request.order)
					model.check(request)
				})
			}
		case modelChecking:
			steps = append(steps, func() {
				model.note("%d 复查完", request.order)
				model.finish(request)
			})
		case modelColdStart:
			steps = append(steps, func() {
				if model.random.Intn(2) == 0 {
					model.note("%d 冷启动成功", request.order)
					model.end(request, true)
					return
				}
				model.note("%d 冷启动失败", request.order)
				model.check(request)
			})
		}
		if quiet {
			continue
		}
		switch model.random.Intn(12) {
		case 0:
			steps = append(steps, func() {
				model.note("%d 放弃", request.order)
				model.end(request, false)
			})
		case 1:
			steps = append(steps, func() { request.protected = request.group != "" })
		case 2:
			if request.phase == modelChecking {
				steps = append(steps, func() {
					model.note("%d 冷启动", request.order)
					model.coldStart(request)
				})
			}
		}
	}
	if group := model.queue.groups["group"]; !quiet && group != nil && group.run < dispatchFollowUpRun-1 {
		steps = append(steps, func() {
			// 当作之前已连续给了 7 个受保护的（先后不变）：再给一个，最早的新问题就排到最前
			group.run = dispatchFollowUpRun - 1
		})
	}
	if !quiet {
		steps = append(steps, func() {
			account := model.random.Intn(modelAccounts)
			model.note("%d 空出", account)
			model.free[account], model.pending = true, true
		}, func() {
			model.order++
			request := &modelWaiter{
				key: model.random.Intn(modelKeys), group: "group", order: model.order, protected: model.random.Intn(3) == 0, excluded: map[int]bool{},
			}
			if model.random.Intn(3) == 0 {
				request.excluded[model.random.Intn(modelAccounts)] = true
			}
			if model.random.Intn(8) == 0 {
				request.group, request.protected = "", false
			}
			model.note("%d 到达 键=%d 组=%q 受保护=%v 排除=%v", request.order, request.key, request.group, request.protected, slices.Sorted(maps.Keys(request.excluded)))
			model.waiters = append(model.waiters, request)
			model.check(request)
		})
	}
	if len(steps) == 0 {
		return false
	}
	steps[model.random.Intn(len(steps))]()
	return true
}

// TestDispatchGroupNoLostWake 两类请求都在等时唤醒不会丢：随机交错账号空出、变化的转发、到达、醒来、复查、取得、放弃、响应头写出（换成受保护的）与
// 现场冷启动，不带每秒一次的兜底复查；等到没有唤醒在途时，组里在听唤醒的请求没有一个能用空着的账号
func TestDispatchGroupNoLostWake(t *testing.T) {
	mixed := 0
	for seed := range int64(4000) {
		model := &wakeModel{random: rand.New(rand.NewSource(seed)), queue: newDispatchQueue(), free: map[int]bool{}}
		for range 60 {
			for range model.random.Intn(20) {
				model.step(false)
			}
			for model.step(true) {
			}
			if group := model.queue.groups["group"]; !group.mixed() {
				continue
			}
			mixed++
			for _, request := range model.waiters {
				for account := range model.free {
					if request.group != "" && request.usable(account) {
						t.Fatalf("种子 %d：没有唤醒在途，账号 %d 空着，请求 %d（受保护=%v）能用却没有被唤醒\n%v", seed, account, request.order,
							request.protected, model.log[max(len(model.log)-40, 0):])
					}
				}
			}
		}
	}
	if mixed < 10000 {
		t.Fatalf("两类都在等的时候只核对了 %d 次", mixed)
	}
}

// TestDispatchGroupPressured 组里有同键、持有占位的受保护请求在等时算在压力下（新问题让路，见 poolWait.yields）：只有受保护的请求持有占位才算，新问题持有
// 占位（等每日额度重置）不算；正在现场冷启动或键不同的不算；带排除账号的算（它用不上的账号由 idleAged 放行）；离开或归还占位之后解除
func TestDispatchGroupPressured(t *testing.T) {
	queue := newDispatchQueue()
	const group = "group"
	fresh := queue.joinClass("key", group, 1, false, false)
	followUp := queue.joinClass("key", group, 2, true, false)
	excluded := queue.joinClass("key", group, 3, true, true)
	otherKey := queue.joinClass("other", group, 4, true, false)
	outside := queue.joinClass("key", "", 5, false, false)
	if queue.pressured(group, "key") || queue.pressured("", "key") || queue.pressured("other", "key") {
		t.Fatal("还没有持有占位的受保护请求，不应算在压力下")
	}
	for _, waiter := range []*dispatchWaiter{fresh, otherKey, outside} {
		queue.place(waiter, true, waiter.key, false)
	}
	if queue.pressured(group, "key") {
		t.Fatal("新问题持有占位与别的键不算")
	}
	queue.place(excluded, true, excluded.key, false)
	if !queue.pressured(group, "key") {
		t.Fatal("带排除账号的受保护请求持有占位时同样算")
	}
	queue.place(excluded, false, excluded.key, false)
	if !queue.pressured(group, "other") {
		t.Fatal("别的键自己的受保护请求持有占位时，那个键应在压力下")
	}
	queue.place(followUp, true, followUp.key, false)
	if !queue.pressured(group, "key") || queue.pressured("other-group", "key") {
		t.Fatal("同键的受保护请求持有占位时应在压力下，别的组不受影响")
	}
	queue.stepAside(followUp)
	if queue.pressured(group, "key") {
		t.Fatal("正在现场冷启动的不算")
	}
	queue.refresh(followUp, true)
	queue.place(followUp, false, followUp.key, false)
	if queue.pressured(group, "key") {
		t.Fatal("归还占位之后应解除")
	}
	queue.place(followUp, true, followUp.key, false)
	queue.leave(followUp)
	if queue.pressured(group, "key") {
		t.Fatal("离开之后应解除")
	}
	for _, waiter := range []*dispatchWaiter{fresh, excluded, otherKey, outside} {
		queue.leave(waiter)
	}
}

// TestDispatchIdleAged 让路到期按账号算：同一个账号被看到一直空着满 poolWaitYieldMax 才算到期，组里几个新问题看到的合起来算；中间隔了 dispatchIdleGap
// 以上没看到的从头算（取走又空出、一个接一个空出的账号不会因为新问题让了很久就到期）；不进组时都算到期；组里没有人等之后随组丢掉
func TestDispatchIdleAged(t *testing.T) {
	queue := newDispatchQueue()
	const group = "group"
	first := queue.joinClass("key", group, 1, false, false)
	second := queue.joinClass("key", group, 2, false, false)
	start := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	at := func(offset time.Duration, accounts ...string) string {
		return strings.Join(queue.idleAged(group, accounts, start.Add(offset)), ",")
	}
	steps := []struct {
		offset   time.Duration
		accounts []string
		want     string
	}{
		{0, []string{"a"}, ""},
		{time.Second, []string{"a", "b"}, ""},
		{poolWaitYieldMax, []string{"a", "b"}, "a"},
		// 一个接一个空出：c 在 b 之后才空出，d 隔了很久才又看到
		{poolWaitYieldMax + time.Second, []string{"b", "c"}, "b"},
		{poolWaitYieldMax + 2*time.Second, []string{"c"}, ""},
		{poolWaitYieldMax + 2*time.Second + dispatchIdleGap + time.Millisecond, []string{"a", "c"}, ""},
	}
	for _, step := range steps {
		if got := at(step.offset, step.accounts...); got != step.want {
			t.Fatalf("%s 时看到 %v，到期 %q，期望 %q", step.offset, step.accounts, got, step.want)
		}
	}
	if got := strings.Join(queue.idleAged("", []string{"a", "b"}, start), ","); got != "a,b" {
		t.Fatalf("不进组时到期 %q，期望都到期", got)
	}
	queue.leave(first)
	queue.leave(second)
	if queue.groups[group] != nil {
		t.Fatal("组里没有人等之后应丢掉")
	}
	queue.joinClass("key", group, 3, false, false)
	if got := at(10*time.Second, "a"); got != "" {
		t.Fatalf("组重建之后到期 %q，应从头算", got)
	}
}
