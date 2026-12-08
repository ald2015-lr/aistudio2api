package app

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 模型过载判定窗口（overload_guard.go 的 overloadKey.condition 与 observeOverload）的测试：全部用假时钟。
// 统计用例的生成器与规格第 8 节相同：泊松到达；每次尝试 0.2s 选号后以 p 过载（耗时对数正态，中位 9s、σ0.6），否则收到首事件
// （中位 4s、σ0.5）；过载后按换号退避 0.2/0.4/0.8/1.6s 再试，最多 5 次；math/rand/v2 PCG 固定种子

const overloadTestModel = "gemini-test-overload"

// overloadTestHarness 为判定测试环境：假时钟、记下的运行日志与排定的定时器
type overloadTestHarness struct {
	t     *testing.T
	clock *fakeClock
	guard *overloadGuard

	mu        sync.Mutex
	logs      []string
	timers    []time.Duration
	callbacks []func()
}

// newOverloadHarness 用给定常量建立过载判定，设置为 retry 与 pause
func newOverloadHarness(t *testing.T, params overloadParams, retry int, pause time.Duration) *overloadTestHarness {
	t.Helper()
	harness := &overloadTestHarness{t: t, clock: newFakeClock(gateTestStart)}
	guard := newOverloadGuard(nil, nil, nil)
	guard.params = params
	guard.now = harness.clock.Now
	guard.logf = func(level string, message string) {
		harness.mu.Lock()
		harness.logs = append(harness.logs, level+" "+message)
		harness.mu.Unlock()
	}
	guard.afterFunc = func(delay time.Duration, run func()) func() bool {
		harness.mu.Lock()
		harness.timers = append(harness.timers, delay)
		harness.callbacks = append(harness.callbacks, run)
		harness.mu.Unlock()
		return func() bool { return true }
	}
	guard.setSettings(retry, pause)
	harness.guard = guard
	return harness
}

// takeLogs 返回并清空记下的运行日志
func (harness *overloadTestHarness) takeLogs() []string {
	harness.mu.Lock()
	defer harness.mu.Unlock()
	logs := harness.logs
	harness.logs = nil
	return logs
}

// overloadRPC 为测试用的上游过载错误
func overloadRPC() *aistudio.RPCError {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: 503, Code: 14,
		Message: "This model is currently experiencing high demand. Spikes in demand are usually temporary. Please try again later."}
}

// observeAt 在 end 时刻记一次观测（尝试开始于 start）：account、request 为编号
func (harness *overloadTestHarness) observeAt(partition aistudio.PoolScope, start time.Time, end time.Time, overload bool, account int, request int) {
	harness.clock.Set(end)
	accountID := fmt.Sprintf("ov-%03d@example.com", account)
	requestID := fmt.Sprintf("req-%04d", request)
	if overload {
		harness.guard.observeOverload(partition, overloadTestModel, accountID, requestID, start, overloadRPC())
		return
	}
	harness.guard.observeSuccess(partition, overloadTestModel, accountID, requestID, start, overloadOriginInflight)
}

// windowKey 为直接按窗口判定的测试键
type windowKey struct {
	params overloadParams
	key    *overloadKey
}

func newWindowKey(params overloadParams) *windowKey {
	return &windowKey{params: params, key: newOverloadKey(&params)}
}

// add 记一次观测：尝试开始于 start、耗时 duration
func (window *windowKey) add(start time.Time, duration time.Duration, overload bool, account int, request int) {
	window.key.add(&window.params, start, start.Add(duration), overload, fmt.Sprintf("ov-%03d@example.com", account), fmt.Sprintf("req-%04d", request))
}

// spread 在 [from, from+span) 内均匀记 count 次观测（耗时 9s），pattern 给出第 i 次是否过载、账号与请求
func (window *windowKey) spread(from time.Time, span time.Duration, count int, pattern func(index int) (bool, int, int)) {
	for index := range count {
		overload, account, request := pattern(index)
		window.add(from.Add(span*time.Duration(index)/time.Duration(count)), 9*time.Second, overload, account, request)
	}
}

// allOverloads 为全部过载、账号与请求轮换（accounts、requests 个）
func allOverloads(accounts int, requests int) func(int) (bool, int, int) {
	return func(index int) (bool, int, int) { return true, index % accounts, index % requests }
}

func (window *windowKey) condition(now time.Time, lower float64) overloadCondition {
	return window.key.condition(&window.params, now, lower)
}

// TestOverloadWilsonReference Wilson 下界（z=2.576）的参考值
func TestOverloadWilsonReference(t *testing.T) {
	for _, test := range []struct {
		overloads, total int
		want             float64
	}{
		{40, 40, 0.8577}, {39, 40, 0.8178}, {38, 40, 0.7818}, {37, 40, 0.7482},
		{144, 160, 0.8221}, {135, 150, 0.8190}, {5, 5, 0.4297},
	} {
		if got := wilsonLower(test.overloads, test.total, 2.576); math.Abs(got-test.want) > 0.00005 {
			t.Fatalf("LB(%d,%d) = %.5f，期望 %.4f", test.overloads, test.total, got, test.want)
		}
	}
	if wilsonLower(0, 0, 2.576) != 0 {
		t.Fatal("没有样本时下界为 0")
	}
}

// TestOverloadWindowMinimum 开始于一分钟以前的 40 次尝试全部过载（2 个账号、2 个请求）即成立；39 次不成立（最少样本）；
// 40 次里 1 次成功时下界 0.8178 不到首次的 0.82、够得上再次成立的 0.75；38/40 够 0.75，37/40 不够
func TestOverloadWindowMinimum(t *testing.T) {
	params := defaultOverloadParams()
	now := gateTestStart.Add(10 * time.Minute)
	from := now.Add(-115 * time.Second) // 开始时刻落在整桶都开始于一分钟以前的 [now−120s, now−60s)
	for _, test := range []struct {
		name      string
		count     int
		successes int
		trip      bool
		retrip    bool
	}{
		{name: "40 次全过载", count: 40, trip: true, retrip: true},
		{name: "39 次全过载", count: 39},
		{name: "39 过载 1 成功", count: 40, successes: 1, retrip: true},
		{name: "38 过载 2 成功", count: 40, successes: 2, retrip: true},
		{name: "37 过载 3 成功", count: 40, successes: 3},
	} {
		window := newWindowKey(params)
		window.spread(from, 50*time.Second, test.count, func(index int) (bool, int, int) {
			// 成功放在最前面（结束时刻早于最近 60 秒），不影响按结束时刻的比例
			return index >= test.successes, index % 2, index % 2
		})
		// 最近 60 秒（按结束时刻）有过载：另记几次开始于最近一分钟的过载（还没成熟，不进样本）
		for index := range 3 {
			window.add(now.Add(-20*time.Second+time.Duration(index)*time.Second), 9*time.Second, true, 5, 9)
		}
		first := window.condition(now, params.lowerTrip)
		again := window.condition(now, params.lowerRetrip)
		if first.holds != test.trip || again.holds != test.retrip {
			t.Fatalf("%s：首次=%v 再次=%v（样本 %d、过载 %d、下界 %.4f），期望 %v %v", test.name, first.holds, again.holds,
				first.samples, first.overloads, first.lowerBound, test.trip, test.retrip)
		}
		if first.samples != test.count && test.count >= params.minSamples {
			t.Fatalf("%s：样本应只取开始于一分钟以前的 %d 个，得到 %d", test.name, test.count, first.samples)
		}
	}
}

// TestOverloadWindowSources 过载只来自 1 个账号或 1 个请求时不成立
func TestOverloadWindowSources(t *testing.T) {
	params := defaultOverloadParams()
	now := gateTestStart.Add(10 * time.Minute)
	for name, pattern := range map[string]func(int) (bool, int, int){
		"1 个账号":    allOverloads(1, 7),
		"1 个请求":    allOverloads(7, 1),
		"2 个账号与请求": allOverloads(2, 2),
	} {
		window := newWindowKey(params)
		window.spread(now.Add(-115*time.Second), 50*time.Second, 40, pattern)
		// 最近 60 秒（按结束时刻）的一次过载：同一个账号与请求（不让它凑出第二个来源）
		overload, account, request := pattern(0)
		window.add(now.Add(-15*time.Second), 9*time.Second, overload, account, request)
		result := window.condition(now, params.lowerTrip)
		if want := name == "2 个账号与请求"; result.holds != want {
			t.Fatalf("%s：成立=%v（账号 %d、请求 %d），期望 %v", name, result.holds, result.accounts, result.requests, want)
		}
	}
}

// TestOverloadWindowRatio 过载比例 0.9 的边界：400 个样本里 360 个过载（0.9）成立，359 个（0.8975）不成立
func TestOverloadWindowRatio(t *testing.T) {
	params := defaultOverloadParams()
	now := gateTestStart.Add(10 * time.Minute)
	for overloads, want := range map[int]bool{360: true, 359: false} {
		window := newWindowKey(params)
		// 开始时刻都在 [now−120s, now−60s) 的整桶里（now 为整 10 秒，不需要往前补）；成功分散在其中（每 10 个 1 个，359 时另把第一个改成成功）
		window.spread(now.Add(-110*time.Second), 49*time.Second, 400, func(index int) (bool, int, int) {
			success := index%10 == 9 || overloads == 359 && index == 0
			return !success, index % 37, index % 41
		})
		window.add(now.Add(-15*time.Second), 9*time.Second, true, 1, 1)
		result := window.condition(now, params.lowerTrip)
		if result.holds != want || result.samples != 400 {
			t.Fatalf("400 个里 %d 个过载：成立=%v（样本 %d、下界 %.4f），期望 %v", overloads, result.holds, result.samples, result.lowerBound, want)
		}
	}
}

// TestOverloadWindowMaturity 成熟延迟：开始于最近 60 秒内的尝试不计入样本，过 60 秒后才计入；进程刚启动时一分钟内即使 40 次全过载也不成立
func TestOverloadWindowMaturity(t *testing.T) {
	params := defaultOverloadParams()
	now := gateTestStart.Add(10 * time.Minute)
	window := newWindowKey(params)
	// 开始于 now−50s 起（整桶在 now−60s 所在的桶之后）
	window.spread(now.Add(-50*time.Second), 40*time.Second, 40, allOverloads(4, 4))
	if result := window.condition(now, params.lowerTrip); result.holds || result.samples != 0 {
		t.Fatalf("开始于最近 60 秒内的尝试不应计入：%+v", result)
	}
	later := now.Add(70 * time.Second)
	window.add(later.Add(-10*time.Second), 9*time.Second, true, 9, 9)
	if result := window.condition(later, params.lowerTrip); !result.holds || result.samples != 40 {
		t.Fatalf("70 秒后这 40 次应计入并成立：%+v", result)
	}
	// 不取包含 now−60s 的那一桶：now−60s 落在桶中间时，这一桶里有开始于 now−60s 之后（还不到一分钟）的尝试，过载回得快、成功首事件慢时
	// 样本偏向过载；整桶都开始于一分钟以前后才计入。40 次过载都开始于同一个 10 秒桶 [bucket, bucket+10s)
	window = newWindowKey(params)
	bucket := now.Add(10 * time.Minute)
	window.spread(bucket, 10*time.Second, 40, allOverloads(4, 4))
	at := bucket.Add(65 * time.Second) // now−60s 为桶起点之后 5 秒：桶里开始于 bucket+5s 之后的尝试还不到一分钟
	window.add(at.Add(-2*time.Second), time.Second, true, 9, 9)
	if result := window.condition(at, params.lowerTrip); result.holds || result.samples != 0 {
		t.Fatalf("包含 now−60s 的那一桶不应计入：%+v", result)
	}
	at = bucket.Add(70 * time.Second) // 整桶都开始于一分钟以前
	window.add(at.Add(-2*time.Second), time.Second, true, 9, 9)
	if result := window.condition(at, params.lowerTrip); !result.holds || result.samples != 40 {
		t.Fatalf("整桶都开始于一分钟以前时应计入并成立：%+v", result)
	}
}

// TestOverloadWindowBackfill 60 秒窗口里样本不够时往前补整桶，不早于 30 分钟：低流量键靠它攒够 40 个样本
func TestOverloadWindowBackfill(t *testing.T) {
	params := defaultOverloadParams()
	now := gateTestStart.Add(time.Hour)
	recent := func(window *windowKey) {
		window.add(now.Add(-12*time.Second), 9*time.Second, true, 99, 99)
	}
	// 40 次过载分散在开始于 25 分钟前到 2 分钟前之间：补样本后成立
	window := newWindowKey(params)
	window.spread(now.Add(-25*time.Minute), 23*time.Minute, 40, allOverloads(5, 5))
	recent(window)
	if result := window.condition(now, params.lowerTrip); !result.holds || result.samples != 40 {
		t.Fatalf("30 分钟内补够 40 个样本应成立：%+v", result)
	}
	// 一半在 30 分钟以前：不补那么早，样本不够
	window = newWindowKey(params)
	window.spread(now.Add(-40*time.Minute), 30*time.Minute, 40, allOverloads(5, 5))
	recent(window)
	if result := window.condition(now, params.lowerTrip); result.holds || result.samples >= 40 {
		t.Fatalf("不应补 30 分钟以前的样本：%+v", result)
	}
}

// TestOverloadWindowGap 往前补遇到连续 5 分钟没有任何尝试开始即停：空档以前的样本已陈旧（客户端停了一阵，上游可能早已恢复），不再参与；
// 空档不到 5 分钟时照常往前补。不看空档（sampleGap=0）时照旧补到 30 分钟
func TestOverloadWindowGap(t *testing.T) {
	params := defaultOverloadParams()
	now := gateTestStart.Add(time.Hour)
	recent := func(window *windowKey) {
		// 最近 60 秒（按结束时刻）的一次过载，开始于最近一分钟（不进样本）
		window.add(now.Add(-12*time.Second), 9*time.Second, true, 99, 99)
	}
	for _, test := range []struct {
		name  string
		quiet time.Duration // 最后一次尝试开始到 now−70s（整桶都开始于一分钟以前的最近一桶的起点）之间的空档
		gap   time.Duration
		want  bool
	}{
		{name: "空档 4 分钟", quiet: 4 * time.Minute, gap: params.sampleGap, want: true},
		{name: "空档 6 分钟", quiet: 6 * time.Minute, gap: params.sampleGap, want: false},
		{name: "空档 12 分钟", quiet: 12 * time.Minute, gap: params.sampleGap, want: false},
		{name: "空档 12 分钟、不看空档", quiet: 12 * time.Minute, gap: 0, want: true},
	} {
		window := newWindowKey(params)
		window.params.sampleGap = test.gap
		last := now.Add(-70*time.Second - test.quiet)
		// 40 次过载开始于 last−4m～last（2 个账号、2 个请求），之后到 now 没有任何尝试开始
		window.spread(last.Add(-4*time.Minute), 4*time.Minute, 40, allOverloads(2, 2))
		recent(window)
		result := window.condition(now, params.lowerTrip)
		if result.holds != test.want {
			t.Fatalf("%s：成立=%v（样本 %d、过载 %d），期望 %v", test.name, result.holds, result.samples, result.overloads, test.want)
		}
		if !test.want && result.samples != 0 {
			t.Fatalf("%s：空档以前的样本不应参与，得到 %d 个", test.name, result.samples)
		}
	}
	// 空档之后的样本不够 40 个时不拿空档以前的补（不看空档时补上即成立）；空档之后攒够 40 个即成立
	for _, gap := range []time.Duration{params.sampleGap, 0} {
		window := newWindowKey(params)
		window.params.sampleGap = gap
		window.spread(now.Add(-25*time.Minute), 4*time.Minute, 40, allOverloads(2, 2))
		window.spread(now.Add(-4*time.Minute), 175*time.Second, 39, allOverloads(3, 3))
		recent(window)
		result := window.condition(now, params.lowerTrip)
		if want := gap == 0; result.holds != want || gap > 0 && result.samples != 39 {
			t.Fatalf("空档之后只有 39 个样本（sampleGap=%s）：成立=%v（样本 %d），期望 %v", gap, result.holds, result.samples, want)
		}
		if gap == 0 {
			continue
		}
		window.add(now.Add(-62*time.Second), 9*time.Second, true, 4, 4)
		if result := window.condition(now, params.lowerTrip); !result.holds || result.samples != 40 {
			t.Fatalf("空档之后攒够 40 个应成立：%+v", result)
		}
	}
}

// TestOverloadWindowRecentSuccess 按结束时刻最近 60 秒里有成功（比例低于 0.9）即挡住；成功滑出 60 秒后不再挡
func TestOverloadWindowRecentSuccess(t *testing.T) {
	params := defaultOverloadParams()
	now := gateTestStart.Add(10 * time.Minute)
	window := newWindowKey(params)
	window.spread(now.Add(-115*time.Second), 50*time.Second, 40, allOverloads(3, 3))
	// 最近 60 秒（按结束时刻）：4 次过载、1 次成功（0.8）
	for index := range 4 {
		window.add(now.Add(-40*time.Second+time.Duration(index)*time.Second), 9*time.Second, true, 7, 7)
	}
	window.add(now.Add(-20*time.Second), 4*time.Second, false, 8, 8)
	if result := window.condition(now, params.lowerTrip); result.holds {
		t.Fatalf("最近 60 秒有成功、比例 0.8 时不应成立：%+v", result)
	}
	// 70 秒后那次成功滑出按结束时刻的窗口；再有一次过载即成立（样本仍是开始于更早的那批过载）
	later := now.Add(70 * time.Second)
	window.add(later.Add(-10*time.Second), 9*time.Second, true, 9, 9)
	if result := window.condition(later, params.lowerTrip); !result.holds {
		t.Fatalf("成功滑出 60 秒后应成立：%+v", result)
	}
	// 没有任何最近的过载（最近 60 秒为空）不成立
	if result := window.condition(later.Add(2*time.Minute), params.lowerTrip); result.holds {
		t.Fatalf("最近 60 秒没有过载时不应成立：%+v", result)
	}
}

// TestOverloadWindowEmptyStart 空窗口（新建的判定、两项设置先关再开）：首批只有过载、样本不到 40 个时不成立；先关再开会清空窗口
func TestOverloadWindowEmptyStart(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	base := gateTestStart
	feed := func(offset time.Duration, count int, firstRequest int) {
		for index := range count {
			start := base.Add(offset + time.Duration(index)*2*time.Second)
			harness.observeAt(aistudio.PoolScopePro, start, start.Add(1500*time.Millisecond), true, index%7, firstRequest+index%5)
		}
	}
	// 39 次过载（开始于 0～78s），3 分钟时再来一次：成熟的样本只有 39 个
	feed(0, 39, 0)
	harness.observeAt(aistudio.PoolScopePro, base.Add(170*time.Second), base.Add(180*time.Second), true, 50, 50)
	if harness.guard.keyState(aistudio.PoolScopePro, overloadTestModel) != overloadNormal {
		t.Fatal("空窗口首批只有 39 个样本，不应成立")
	}
	// 先关再开：窗口清空，再来 39 次过载同样不成立（不清空时累计已超过 40 个）
	harness.guard.setSettings(0, 0)
	harness.guard.setSettings(1, 15*time.Second)
	base = base.Add(4 * time.Minute)
	feed(0, 39, 100)
	harness.observeAt(aistudio.PoolScopePro, base.Add(170*time.Second), base.Add(180*time.Second), true, 60, 160)
	if harness.guard.keyState(aistudio.PoolScopePro, overloadTestModel) != overloadNormal {
		t.Fatal("先关再开后窗口应从空开始")
	}
	// 第 40 个成熟的过载到了即成立（不是先关再开前的样本）
	harness.observeAt(aistudio.PoolScopePro, base.Add(80*time.Second), base.Add(190*time.Second), true, 61, 161)
	if harness.guard.keyState(aistudio.PoolScopePro, overloadTestModel) != overloadBraking {
		t.Fatal("攒够 40 个成熟样本后应成立")
	}
}

// overloadSimEvent 为模拟里的一个事件：send 为发出一次尝试，否则为尝试的结果
type overloadSimEvent struct {
	at       float64
	seq      int
	send     bool
	request  int
	hard     int
	overload bool
	start    float64
}

type overloadSimQueue []overloadSimEvent

func (queue overloadSimQueue) Len() int { return len(queue) }
func (queue overloadSimQueue) Less(i, j int) bool {
	return queue[i].at < queue[j].at || queue[i].at == queue[j].at && queue[i].seq < queue[j].seq
}
func (queue overloadSimQueue) Swap(i, j int) { queue[i], queue[j] = queue[j], queue[i] }
func (queue *overloadSimQueue) Push(value any) {
	*queue = append(*queue, value.(overloadSimEvent))
}
func (queue *overloadSimQueue) Pop() any {
	old := *queue
	value := old[len(old)-1]
	*queue = old[:len(old)-1]
	return value
}

// overloadSimCase 为一个模拟情形：rate 为 t 秒时每分钟的请求数，p 为每次尝试过载的概率，overloadMedian 与 successMedian 为过载与首事件的
// 耗时中位数（秒）
type overloadSimCase struct {
	rate           func(at float64) float64
	p              float64
	minutes        float64
	accounts       int
	overloadMedian float64
	successMedian  float64
}

// simulateOverloadTrip 按生成器把观测交给判定（默认常量、刹车开启），返回首次成立的时刻（秒）；在 minutes 内没有成立时为 -1
func simulateOverloadTrip(t *testing.T, test overloadSimCase, seed uint64) float64 {
	t.Helper()
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	lognormal := func(median, sigma float64) float64 { return median * math.Exp(rng.NormFloat64()*sigma) }
	horizon := test.minutes * 60
	queue := &overloadSimQueue{}
	seq := 0
	push := func(event overloadSimEvent) {
		event.seq = seq
		seq++
		heap.Push(queue, event)
	}
	for at, request := 0.0, 0; ; request++ {
		at += rng.ExpFloat64() / (test.rate(at) / 60)
		if at >= horizon {
			break
		}
		push(overloadSimEvent{at: at, send: true, request: request})
	}
	clock := func(seconds float64) time.Time {
		return gateTestStart.Add(time.Duration(seconds * float64(time.Second)))
	}
	for queue.Len() > 0 {
		event := heap.Pop(queue).(overloadSimEvent)
		if event.at > horizon {
			return -1
		}
		if event.send {
			start := event.at + 0.2
			result := overloadSimEvent{request: event.request, hard: event.hard, start: start, overload: rng.Float64() < test.p}
			if result.overload {
				result.at = start + lognormal(test.overloadMedian, 0.6)
			} else {
				result.at = start + lognormal(test.successMedian, 0.5)
			}
			push(result)
			continue
		}
		account := rng.IntN(test.accounts)
		harness.observeAt(aistudio.PoolScopeUltra, clock(event.start), clock(event.at), event.overload, account, event.request)
		if !event.overload {
			continue
		}
		if harness.guard.gate.engaged.Load() {
			return event.at
		}
		if hard := event.hard + 1; hard < generateFailureLimit {
			push(overloadSimEvent{at: event.at + generateRetryBackoff(hard).Seconds(), send: true, request: event.request, hard: hard})
		}
	}
	return -1
}

// flatRate 为恒定的每分钟请求数
func flatRate(perMinute float64) func(float64) float64 {
	return func(float64) float64 { return perMinute }
}

// TestOverloadWindowStatistics 判定本身的统计用例（不含刹车，种子 1～10）：每分钟 5 个请求、23 个账号、p=0.75 持续 1 小时不成立；
// 每分钟 35 个、p=0.75 一小时不成立；neon 型每分钟 1 个、p=0.99 一小时内成立；p=0.95 三小时内成立。另有过载回得快、成功首事件慢的耗时
// （过载 1.5s 与 9s、成功首事件中位 20s）下每分钟 5 个请求、p=0.75 一小时不成立：1000 次模拟分别 1 次与 0 次成立（取包含 now−60s 的
// 那一桶时为 7 次与 1 次）；首事件中位 40s 时约 1%/小时，是已知边界（见 docs/development.md）
func TestOverloadWindowStatistics(t *testing.T) {
	for _, test := range []struct {
		name   string
		sim    overloadSimCase
		expect bool
	}{
		{name: "5/分钟 p=0.75 60 分钟", sim: overloadSimCase{rate: flatRate(5), p: 0.75, minutes: 60, accounts: 23}},
		{name: "35/分钟 p=0.75 60 分钟", sim: overloadSimCase{rate: flatRate(35), p: 0.75, minutes: 60, accounts: 3150}},
		{name: "1/分钟 p=0.99 60 分钟", sim: overloadSimCase{rate: flatRate(1), p: 0.99, minutes: 60, accounts: 3150}, expect: true},
		{name: "1/分钟 p=0.95 180 分钟", sim: overloadSimCase{rate: flatRate(1), p: 0.95, minutes: 180, accounts: 3150}, expect: true},
		{name: "5/分钟 p=0.75 过载 1.5s 首事件 20s 60 分钟", sim: overloadSimCase{rate: flatRate(5), p: 0.75, minutes: 60, accounts: 23,
			overloadMedian: 1.5, successMedian: 20}},
		{name: "5/分钟 p=0.75 过载 9s 首事件 20s 60 分钟", sim: overloadSimCase{rate: flatRate(5), p: 0.75, minutes: 60, accounts: 23,
			overloadMedian: 9, successMedian: 20}},
	} {
		if test.sim.overloadMedian == 0 {
			test.sim.overloadMedian, test.sim.successMedian = 9, 4
		}
		for seed := uint64(1); seed <= 10; seed++ {
			at := simulateOverloadTrip(t, test.sim, seed)
			if tripped := at >= 0; tripped != test.expect {
				t.Fatalf("%s 种子 %d：成立=%v（%.1f 分钟），期望 %v", test.name, seed, tripped, at/60, test.expect)
			}
		}
	}
}

// TestOverloadWindowStartupBias 启动与流量突增时过载回得快、成功首事件慢：按开始时刻取样并等一分钟后，10 分钟内不成立（种子 1～10）：
// 启动后每分钟 105 个、p=0.6、过载 1.5s、首事件 20s；p=0.75、首事件 40s；每分钟 35 个第 5 分钟突增到 105 个、p=0.75、首事件 40s
func TestOverloadWindowStartupBias(t *testing.T) {
	surge := func(at float64) float64 {
		if at >= 300 {
			return 105
		}
		return 35
	}
	for _, test := range []struct {
		name string
		sim  overloadSimCase
	}{
		{name: "启动 105/分钟 p=0.6 首事件 20s", sim: overloadSimCase{rate: flatRate(105), p: 0.6, successMedian: 20}},
		{name: "启动 105/分钟 p=0.75 首事件 40s", sim: overloadSimCase{rate: flatRate(105), p: 0.75, successMedian: 40}},
		{name: "突增 35→105/分钟 p=0.75 首事件 40s", sim: overloadSimCase{rate: surge, p: 0.75, successMedian: 40}},
	} {
		test.sim.minutes, test.sim.accounts, test.sim.overloadMedian = 10, 3150, 1.5
		for seed := uint64(1); seed <= 10; seed++ {
			if at := simulateOverloadTrip(t, test.sim, seed); at >= 0 {
				t.Fatalf("%s 种子 %d：%.1f 分钟时误成立", test.name, seed, at/60)
			}
		}
	}
}

// overloadRecoveryEvent 为请求级模拟的一个事件：kind 为到达、尝试结束或 sweep
type overloadRecoveryEvent struct {
	at       float64
	seq      int
	kind     int
	request  int
	hard     int
	start    float64
	overload bool
}

const (
	overloadRecoveryArrive = iota
	overloadRecoveryEnd
	overloadRecoverySweep
)

type overloadRecoveryQueue []overloadRecoveryEvent

func (queue overloadRecoveryQueue) Len() int { return len(queue) }
func (queue overloadRecoveryQueue) Less(i, j int) bool {
	return queue[i].at < queue[j].at || queue[i].at == queue[j].at && queue[i].seq < queue[j].seq
}
func (queue overloadRecoveryQueue) Swap(i, j int) { queue[i], queue[j] = queue[j], queue[i] }
func (queue *overloadRecoveryQueue) Push(value any) {
	*queue = append(*queue, value.(overloadRecoveryEvent))
}
func (queue *overloadRecoveryQueue) Pop() any {
	old := *queue
	value := old[len(old)-1]
	*queue = old[:len(old)-1]
	return value
}

// overloadRecoveryResult 为一次请求级模拟的结果：tripsA、tripsB 为前后两段的成立段数；后一段的请求数，以成功、刹车拒绝、过载快速失败与
// 换号用尽仍过载结束的请求数；firstTripB、firstTripLineB 为后一段第一次成立距这段开始的秒数与成立日志
type overloadRecoveryResult struct {
	tripsA, tripsB                     int
	requestsB, succeededB              int
	rejectedB, fastFailedB, exhaustedB int
	firstTripB                         float64
	firstTripLineB                     string
}

// simulateOverloadRecovery 为请求级模拟（/ultra 非流式，默认常量，OVERLOAD_RETRY=1、OVERLOAD_PAUSE=15s）：先 aMinutes 分钟每次尝试以 pA 过载，
// 再安静 quiet，再 bMinutes 分钟以 pB 过载；每分钟 rate 个请求（泊松）、accounts 个账号，走真实的 admit、overloaded、afterOverload、succeeded、
// wrapEnd 与 settle，每 5 秒 sweep 一次；过载耗时对数正态中位 9s、首事件中位 4s，换号退避与连续失败上限同生成服务
func simulateOverloadRecovery(t *testing.T, seed uint64, rate float64, accounts int, aMinutes float64, pA float64, quiet time.Duration,
	bMinutes float64, pB float64,
) overloadRecoveryResult {
	t.Helper()
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	guard := harness.guard
	type logged struct {
		at   time.Time
		line string
	}
	var mu sync.Mutex
	var lines []logged
	guard.logf = func(level string, message string) {
		mu.Lock()
		lines = append(lines, logged{at: harness.clock.Now(), line: level + " " + message})
		mu.Unlock()
	}
	rng := rand.New(rand.NewPCG(seed, seed^0x51ed270b27a5b1c3))
	lognormal := func(median, sigma float64) float64 { return median * math.Exp(rng.NormFloat64()*sigma) }
	bStart := aMinutes*60 + quiet.Seconds()
	horizon := bStart + bMinutes*60
	queue := &overloadRecoveryQueue{}
	seq := 0
	push := func(event overloadRecoveryEvent) {
		event.seq = seq
		seq++
		heap.Push(queue, event)
	}
	request := 0
	for _, phase := range [][2]float64{{0, aMinutes * 60}, {bStart, horizon}} {
		for at := phase[0]; ; request++ {
			at += rng.ExpFloat64() / (rate / 60)
			if at >= phase[1] {
				break
			}
			push(overloadRecoveryEvent{at: at, kind: overloadRecoveryArrive, request: request})
		}
	}
	for at := 5.0; at < horizon; at += 5 {
		push(overloadRecoveryEvent{at: at, kind: overloadRecoverySweep})
	}
	clock := func(seconds float64) time.Time {
		return gateTestStart.Add(time.Duration(seconds * float64(time.Second)))
	}
	attempt := func(request int, hard int, at float64, p float64) {
		start := at + 0.2
		overload := rng.Float64() < p
		end := start + lognormal(4, 0.5)
		if overload {
			end = start + lognormal(9, 0.6)
		}
		push(overloadRecoveryEvent{at: end, kind: overloadRecoveryEnd, request: request, hard: hard, start: start, overload: overload})
	}
	runs := make(map[int]*overloadRun)
	var result overloadRecoveryResult
	for queue.Len() > 0 {
		event := heap.Pop(queue).(overloadRecoveryEvent)
		harness.clock.Set(clock(event.at))
		inB := event.at >= bStart
		p := pA
		if inB {
			p = pB
		}
		switch event.kind {
		case overloadRecoverySweep:
			guard.sweep()
			continue
		case overloadRecoveryArrive:
			if inB {
				result.requestsB++
			}
			run := guard.admit(aistudio.PoolScopeUltra, overloadTestModel, fmt.Sprintf("req-%05d", event.request), false)
			if err := run.rejection(); err != nil {
				guard.noteEnd(aistudio.ModelOverloadKindPaused)
				if inB {
					result.rejectedB++
				}
				continue
			}
			runs[event.request] = run
			attempt(event.request, 0, event.at, p)
			continue
		}
		run := runs[event.request]
		account := fmt.Sprintf("ov-%03d@example.com", rng.IntN(accounts))
		if !event.overload {
			run.succeeded(aistudio.PoolScopeUltra, account, clock(event.start))
			run.settle(overloadSettleWhy(nil))
			delete(runs, event.request)
			if inB {
				result.succeededB++
			}
			continue
		}
		rpc := overloadRPC()
		run.overloaded(aistudio.PoolScopeUltra, account, clock(event.start), rpc)
		hard := event.hard + 1
		if !run.afterOverload(overloadAttempt{partition: aistudio.PoolScopeUltra, label: account, err: rpc, backoff: generateRetryBackoff(hard)}) &&
			hard < generateFailureLimit {
			attempt(event.request, hard, event.at+generateRetryBackoff(hard).Seconds(), p)
			continue
		}
		err := run.wrapEnd(context.Background(), rpc, false, hard)
		var overloaded *aistudio.ModelOverloadedError
		if errors.As(err, &overloaded) {
			guard.noteEnd(overloaded.Kind)
			if inB && overloaded.Kind == aistudio.ModelOverloadKindFastFail {
				result.fastFailedB++
			} else if inB {
				result.exhaustedB++
			}
		}
		run.settle(overloadSettleWhy(err))
		delete(runs, event.request)
	}
	result.firstTripB = -1
	mu.Lock()
	defer mu.Unlock()
	for _, entry := range lines {
		if !strings.Contains(entry.line, "模型过载，暂停新请求") {
			continue
		}
		if entry.at.Before(clock(bStart)) {
			result.tripsA++
			continue
		}
		if result.tripsB++; result.firstTripB < 0 {
			result.firstTripB, result.firstTripLineB = entry.at.Sub(clock(bStart)).Seconds(), entry.line
		}
	}
	return result
}

// TestOverloadQuietRecovery 一段过载之后客户端停了一阵、上游已经减轻（复查第 2 轮第 1 条，请求级模拟，种子 1～20）：/ultra 每分钟 5 个请求、
// 23 个账号，先 15 分钟 p=0.95（刹车成立并翻倍），安静 13 分钟，再 20 分钟 p=0.5：后一段不再成立，没有刹车拒绝与快速失败（与没有前一段时相同）。
// 原先往前补不看空档、到期后空闲解除保留级别时 200 次里 85 次在后一段第一分钟左右用十几分钟前的旧样本再次成立并沿用第 3 级
func TestOverloadQuietRecovery(t *testing.T) {
	for seed := uint64(1); seed <= 20; seed++ {
		result := simulateOverloadRecovery(t, seed, 5, 23, 15, 0.95, 13*time.Minute, 20, 0.5)
		if result.tripsA == 0 {
			t.Fatalf("种子 %d：前一段 p=0.95 应成立", seed)
		}
		if result.tripsB != 0 || result.rejectedB != 0 || result.fastFailedB != 0 {
			t.Fatalf("种子 %d：安静 13 分钟后 p=0.5 不应再成立：成立 %d 段（第一次在 %.0fs：%s），刹车拒绝 %d，快速失败 %d", seed,
				result.tripsB, result.firstTripB, result.firstTripLineB, result.rejectedB, result.fastFailedB)
		}
		if result.requestsB == 0 || result.succeededB == 0 {
			t.Fatalf("种子 %d：后一段应有请求并成功：%+v", seed, result)
		}
	}
}

// TestOverloadTripLogLine 条件成立时写一行“暂停新请求”：样本、下界、账号与请求数、级别与暂停、恢复时刻、上游变体与 RetryInfo
func TestOverloadTripLogLine(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	base := gateTestStart
	for index := range 40 {
		start := base.Add(time.Duration(index) * time.Second)
		harness.observeAt(aistudio.PoolScopePro, start, start.Add(9*time.Second), true, index%4, index%3)
	}
	if harness.guard.keyState(aistudio.PoolScopePro, overloadTestModel) != overloadNormal {
		t.Fatal("还没成熟时不应成立")
	}
	harness.observeAt(aistudio.PoolScopePro, base.Add(100*time.Second), base.Add(110*time.Second), true, 9, 9)
	if harness.guard.keyState(aistudio.PoolScopePro, overloadTestModel) != overloadBraking {
		t.Fatal("成熟后的第一次过载应成立")
	}
	logs := harness.takeLogs()
	if len(logs) != 1 {
		t.Fatalf("应写一行成立日志：%q", logs)
	}
	until := base.Add(110*time.Second + 15*time.Second)
	want := "WARN 模型过载，暂停新请求 | 分区=Pro | 模型=" + overloadTestModel + " | 样本=40（过载 40、成功 0，下界 0.86）| 账号=5 | 请求=4 | " +
		"级别=0（暂停 15s）| 恢复=" + overloadClockText(until) + " | 上游=high_demand，RetryInfo=无"
	if logs[0] != want {
		t.Fatalf("成立日志=%q\n期望      %q", logs[0], want)
	}
	if strings.Contains(logs[0], "@") {
		t.Fatal("日志不应带账号")
	}
}
