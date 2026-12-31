package app

import (
	"context"
	"fmt"
	"maps"
	"math/rand"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 工具续调排在新问题前面（dispatch.go）的测试：真实的 API 处理与选号代码、假上游、假时钟。槽位空出的时刻都与每秒一次的复查错开：两者重合时，
// 假时钟下新问题自己的复查可能碰巧先跑

// arrival 为一个请求：name 写进取得槽位的先后，at 为到达的时刻
type arrival struct {
	name     string
	protocol string
	at       time.Duration
}

// serveOrder 让请求各自到达，返回以内容结束的先后；其余的必须以 HTTP 429 结束
func (env *poolWaitEnv) serveOrder(t *testing.T, arrivals []arrival) []string {
	t.Helper()
	var mu sync.Mutex
	var served []string
	var group sync.WaitGroup
	for _, request := range arrivals {
		group.Go(func() {
			time.Sleep(request.at)
			result := env.postTo(t, t.Context(), env.service, request.protocol)
			if long := slices.Contains(strings.Split(result.entry.RequestFlags, ","), "long"); long != strings.HasPrefix(request.protocol, "long") {
				t.Errorf("%s 的标志 %q，long- 前缀没有按预期生效", request.name, result.entry.RequestFlags)
			}
			mu.Lock()
			defer mu.Unlock()
			if result.served() {
				served = append(served, request.name)
			} else if result.status != http.StatusTooManyRequests {
				t.Errorf("%s status=%d 结束=%s 错误=%q", request.name, result.status, result.endAt, result.entry.Error)
			}
		})
	}
	group.Wait()
	return served
}

// TestFollowUpServedFirst 只有一个槽位、每 5.3 秒空出一次：先到的新问题与后到的工具续调一起排队时先给工具续调，同类按到达先后，不论它们是不是同一个
// 队列键：同是流式请求（同键），新问题带 long-、续调不带或相反，以及模型在 STREAM_PLAYGROUND_MODELS 里、流式与非流式各一个键
func TestFollowUpServedFirst(t *testing.T) {
	for _, test := range []struct {
		name            string
		fresh, followUp string
		listed          bool
	}{
		{"同键", "gemini", "gemini+tool", false}, {"long- 新问题", "long", "gemini+tool", false}, {"long- 续调", "gemini", "long+tool", false},
		{"流式优先 Playground 的非流式新问题", "gemini-once", "gemini+tool", true}, {"流式优先 Playground 的非流式续调", "gemini", "gemini-once+tool", true},
	} {
		for _, kind := range poolWaitKinds {
			t.Run(test.name+"/"+kind.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					env := newPoolWaitEnv(t, kind, replyEvery(5300*time.Millisecond, func() error { return nil }), []string{poolWaitA}, nil, 0)
					env.service.replaceModelSnapshot([]aistudio.Model{{
						ID: env.model, Name: env.model, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
					}})
					env.pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild})
					if test.listed {
						env.service.setStreamPlaygroundModels([]string{env.model})
					}
					env.free(t, poolWaitA, 10500*time.Millisecond)
					served := env.serveOrder(t, []arrival{
						{"新1", test.fresh, 0}, {"新2", test.fresh, 10 * time.Millisecond}, {"续1", test.followUp, 20 * time.Millisecond},
						{"新3", test.fresh, 30 * time.Millisecond}, {"续2", test.followUp, 40 * time.Millisecond}, {"续3", test.followUp, 50 * time.Millisecond},
					})
					if got := strings.Join(served, ","); got != "续1,续2,续3,新1" {
						t.Fatalf("取得槽位的先后 = %s，期望 续1,续2,续3,新1（其余的新问题排满 30 秒）", got)
					}
					env.expectSettled(t)
				})
			})
		}
	}
}

// TestFollowUpKeepsPosition 工具续调换号之后、再来一轮之后都排回原来的位置：后到的工具续调在它离开队列期间先排上，空出的槽位仍先给它
func TestFollowUpKeepsPosition(t *testing.T) {
	const s, ms = time.Second, time.Millisecond
	arrivals := []arrival{{"续1", "gemini+tool", 0}, {"续2", "gemini+tool", 12 * s}, {"新1", "gemini", 13 * s}}
	for name, test := range map[string]struct {
		failures int
		logged   string
	}{"换号": {1, "限流失败=1/2"}, "再来一轮": {3, "工具续调，5s 后再试（第 1/3 轮）"}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// 开头的几次发送都是续1 的，每次 3 秒后遇到限流：第 1 次之后换号，第 3 次（9 秒）时换号上限用完、14 秒时再来一轮；B 忙到 16.3 秒
				env := newPoolWaitEnv(t, poolWaitNormal, func(call poolWaitCall) (time.Duration, error) {
					if call.index < test.failures {
						return 3 * s, bareRateFailure()
					}
					return 5300 * ms, nil
				}, append(switchTestIDs(test.failures), poolWaitB), nil, 0)
				env.free(t, poolWaitB, 16300*ms)
				if served := env.serveOrder(t, arrivals); !slices.Equal(served, []string{"续1", "续2", "新1"}) {
					t.Fatalf("取得槽位的先后 = %v，期望 续1、续2、新1", served)
				}
				expectProgress(t, env.service, test.logged)
				env.expectSettled(t)
			})
		})
	}
}

// TestCommittedServedFirst 排队期间响应头写出的新问题换到前一类：先到的非流式请求没有先写出的响应头，后到的流式请求 51 秒时写出，60.5 秒空出的槽位先给它
func TestCommittedServedFirst(t *testing.T) {
	const s = time.Second
	synctest.Test(t, func(t *testing.T) {
		env := newPoolWaitEnv(t, poolWaitOther, func(call poolWaitCall) (time.Duration, error) {
			if call.index < 2 {
				return 36 * s, forbiddenFailure()
			}
			return 3300 * time.Millisecond, nil
		}, []string{poolWaitA, poolWaitB, poolWaitC}, nil, 0)
		// 两个请求第一次尝试各在 A、B 上 36 秒后失败，那时 A、B 已停用，只剩忙到 60.5 秒的 C
		env.free(t, poolWaitC, 60500*time.Millisecond)
		noCandidate(35*s, poolWaitA)(t, env)
		noCandidate(35*s, poolWaitB)(t, env)
		if served := env.serveOrder(t, []arrival{{"非流式", "gemini-once", 0}, {"已回 200", "gemini", s}}); !slices.Equal(served, []string{"已回 200", "非流式"}) {
			t.Fatalf("取得槽位的先后 = %v，期望 已回 200、非流式", served)
		}
		env.expectSettled(t)
	})
}

// leaseCall 为一个直接选号的请求：followUp 为工具续调，selection 为它的选择条件（模型与号池由 env 补上）
type leaseCall struct {
	followUp  bool
	selection aistudio.AccountSelection
}

// acquire 以生成请求的选号上下文（排队预算与首个事件之前的等待状态，见 generateForModel）取租约，返回账号与取得的时刻（从调用开始算）
func (env *poolWaitEnv) acquire(t *testing.T, call leaseCall) (string, time.Duration) {
	t.Helper()
	scope := env.scope()
	ctx, cancel := context.WithTimeout(aistudio.ContextWithPoolScope(env.service.lifecycle, scope), poolWaitTimeout)
	defer cancel()
	request := aistudio.GenerateRequest{Model: env.model}
	if call.followUp {
		request.Contents = []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{FunctionResult: &aistudio.FunctionResult{Name: "lookup"}}}}}
	}
	ctx, release := env.service.withPoolWait(ctx, ctx, request)
	defer release()
	pw := poolWaitFrom(ctx)
	budget := pw.requestBudget(func() *leaseWaitBudget { return env.service.requestBudget(env.model, scope) })
	pw.attach(budget)
	call.selection.ModelID, call.selection.Method, call.selection.Pool = env.model, "generateContent", scope
	startedAt := time.Now()
	lease, err := env.service.acquireWarmLease(pw.withQueueOrder(withLeaseWaitBudget(ctx, budget), true), call.selection)
	if err != nil {
		t.Errorf("选号失败：%v", err)
		return "", 0
	}
	defer lease.Release()
	return lease.Account().ID, time.Since(startedAt)
}

// companion 往组里放一个一直等着、与用例里的请求同类的请求（另一个队列键，不挡别人），返回读出组的计数的函数：组不会因为别的请求离开而删掉
func (env *poolWaitEnv) companion(t *testing.T, first bool, run int) func() int {
	ctx, _ := env.service.withPoolWait(aistudio.ContextWithPoolScope(t.Context(), env.scope()), t.Context(), aistudio.GenerateRequest{Model: env.model})
	queue, key := env.service.workers.dispatch, poolWaitFrom(ctx).key
	waiter := queue.joinClass("companion", key, 0, first, true)
	t.Cleanup(func() { queue.leave(waiter) })
	queue.mu.Lock()
	defer queue.mu.Unlock()
	queue.groups[key].run = run
	return func() int {
		queue.mu.Lock()
		defer queue.mu.Unlock()
		return queue.groups[key].run
	}
}

// TestLeaseGrantsCounted 排队之后取得租约的每条路径都计入组的计数（见 dispatchGroup.run）：直接取热 Worker、主用模型的死槽位、现场冷启动
// （不带排除账号的留在队列里、带的先让出队列）；没有取得的不计
func TestLeaseGrantsCounted(t *testing.T) {
	const freed = 10500 * time.Millisecond
	slotAfter := func(t *testing.T, env *poolWaitEnv) {
		// A 对这个模型冷却、忙到 10.5 秒，占着唯一的槽位：那时才能替换成备用的 B
		noSlot(freed)(t, env)
		env.cool(t, 3*time.Hour, poolWaitA)
	}
	for _, test := range []struct {
		name          string
		kind          poolWaitKind
		warm, standby []string
		setup         func(*testing.T, *poolWaitEnv)
		selection     aistudio.AccountSelection
		account       string
		at            time.Duration
	}{
		{name: "热 Worker", warm: []string{poolWaitA}, setup: freeAt(freed, poolWaitA), account: poolWaitA, at: freed},
		{name: "死槽位", kind: poolWaitOther, warm: []string{poolWaitA, poolWaitB}, setup: func(t *testing.T, env *poolWaitEnv) {
			env.service.setPrimaryModels([]string{"other-primary-model"}, poolWaitLimit)
			coolModelFor(t, env.pool, poolWaitB, "other-primary-model", 3*time.Hour)
			first, second := holdLease(t, env.pool, poolWaitA), holdLease(t, env.pool, poolWaitB)
			timer := time.AfterFunc(freed, func() {
				second()
				first()
			})
			t.Cleanup(func() { timer.Stop() })
		}, account: poolWaitB, at: freed},
		{name: "现场冷启动", warm: []string{poolWaitA}, standby: []string{poolWaitB}, setup: slotAfter, account: poolWaitB, at: freed + 2*time.Second},
		{name: "现场冷启动，带排除账号", warm: []string{poolWaitA}, standby: []string{poolWaitB}, setup: slotAfter,
			selection: aistudio.AccountSelection{ExcludedAccountIDs: []string{poolWaitA}}, account: poolWaitB, at: freed + 2*time.Second},
	} {
		for _, followUp := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/续调=%v", test.name, followUp), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					env := newPoolWaitEnv(t, test.kind, replyOK, test.warm, test.standby, 2*time.Second)
					test.setup(t, env)
					run := env.companion(t, followUp, 5)
					account, at := env.acquire(t, leaseCall{followUp: followUp, selection: test.selection})
					if account != test.account || at != test.at {
						t.Fatalf("%s 时取得 %s，期望 %s 时取得 %s", at, account, test.at, test.account)
					}
					if want := map[bool]int{true: 6, false: 0}[followUp]; run() != want {
						t.Fatalf("计数 = %d，期望 %d", run(), want)
					}
				})
			})
		}
	}
	synctest.Test(t, func(t *testing.T) {
		env := newPoolWaitEnv(t, poolWaitUltra, replyOK, []string{poolWaitA}, nil, 0)
		env.busy(t, poolWaitA)
		run := env.companion(t, false, 5)
		if result := env.post(t, t.Context(), "gemini"); result.status != http.StatusTooManyRequests || run() != 5 {
			t.Fatalf("status=%d 计数=%d，排队超限的不应计数", result.status, run())
		}
	})
}

// TestFollowUpHandsOn 两类都在等时一次变化只唤醒组里的第一个，它用不上时同一时刻就交给下一个：
//   - 工具续调只能用 A（绑定文件之类，另一个队列键，不带排除账号），空出的是 B：新问题在 B 空出的同一时刻取得
//   - 排在最前的工具续调是换号重试，空出的 A 正好是它排除的：同键的下一个工具续调取得，不轮到新问题
//   - 工具续调正在现场冷启动、不听唤醒：别的账号可用时新问题同样当时取得，不等它冷启动完，也不等每秒一次的复查
//   - 每秒一次的复查不是号池变化：工具续调复查后仍要等待时不唤醒新问题
func TestFollowUpHandsOn(t *testing.T) {
	const s, ms = time.Second, time.Millisecond
	run := func(t *testing.T, env *poolWaitEnv, followUp leaseCall, fresh leaseCall) (string, time.Duration, string, time.Duration) {
		var first, second string
		var firstAt, secondAt time.Duration
		var group sync.WaitGroup
		group.Go(func() { first, firstAt = env.acquire(t, followUp) })
		group.Go(func() {
			time.Sleep(10 * ms)
			second, secondAt = env.acquire(t, fresh)
			secondAt += 10 * ms
		})
		group.Wait()
		return first, firstAt, second, secondAt
	}
	t.Run("用不上", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newPoolWaitEnv(t, poolWaitUltra, replyOK, []string{poolWaitA, poolWaitB}, nil, 0)
			env.free(t, poolWaitA, 20500*ms)
			env.free(t, poolWaitB, 10500*ms)
			first, firstAt, second, secondAt := run(t, env, leaseCall{followUp: true, selection: aistudio.AccountSelection{AllowedAccountIDs: []string{poolWaitA}}}, leaseCall{})
			if first != poolWaitA || firstAt != 20500*ms || second != poolWaitB || secondAt != 10500*ms {
				t.Fatalf("续调 %s 取得 %s，新问题 %s 取得 %s", firstAt, first, secondAt, second)
			}
		})
	})
	t.Run("排除了空出的账号", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newPoolWaitEnv(t, poolWaitUltra, replyOK, []string{poolWaitA, poolWaitB}, nil, 0)
			env.free(t, poolWaitA, 10500*ms)
			env.free(t, poolWaitB, 20500*ms)
			var group sync.WaitGroup
			for index, want := range []struct {
				call    leaseCall
				account string
				at      time.Duration
			}{
				{leaseCall{followUp: true, selection: aistudio.AccountSelection{ExcludedAccountIDs: []string{poolWaitA}}}, poolWaitB, 20500 * ms},
				{leaseCall{followUp: true, selection: aistudio.AccountSelection{ExcludedAccountIDs: []string{poolWaitA}}}, poolWaitB, 20500 * ms},
				{leaseCall{followUp: true}, poolWaitA, 10500 * ms},
			} {
				group.Go(func() {
					time.Sleep(time.Duration(index) * 10 * ms)
					account, at := env.acquire(t, want.call)
					if at += time.Duration(index) * 10 * ms; account != want.account || at != want.at {
						t.Errorf("第 %d 个续调 %s 取得 %s，期望 %s 取得 %s", index+1, at, account, want.at, want.account)
					}
				})
			}
			group.Go(func() {
				time.Sleep(50 * ms)
				_, _ = env.acquire(t, leaseCall{})
			})
			group.Wait()
		})
	})
	t.Run("现场冷启动", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// 分区两个槽位：A 对这个模型冷却、忙到 10.5 秒，C 停用、忙到 15.8 秒；续调在 10.5 秒替换 A、冷启动 B 20 秒
			env := newPoolWaitEnv(t, poolWaitUltra, replyOK, []string{poolWaitA, poolWaitC}, []string{poolWaitB}, 20*s)
			env.service.workers.setUltraCapacity(2, 2)
			env.free(t, poolWaitA, 10500*ms)
			env.cool(t, 3*time.Hour, poolWaitA)
			release := holdLease(t, env.pool, poolWaitC)
			noCandidate(0, poolWaitC)(t, env)
			timer := time.AfterFunc(15800*ms, func() {
				release()
				if _, _, err := env.pool.SetEnabled(poolWaitC, true); err != nil {
					t.Error(err)
				}
			})
			defer timer.Stop()
			first, firstAt, second, secondAt := run(t, env, leaseCall{followUp: true}, leaseCall{selection: aistudio.AccountSelection{PreferPlayground: true}})
			if first != poolWaitB || firstAt != 30500*ms || second != poolWaitC || secondAt != 15800*ms {
				t.Fatalf("续调 %s 取得 %s，新问题 %s 取得 %s，期望 30.5 秒 B 与 15.8 秒 C", firstAt, first, secondAt, second)
			}
		})
	})
	t.Run("每秒复查", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newPoolWaitEnv(t, poolWaitUltra, replyOK, []string{poolWaitA}, nil, 0)
			env.free(t, poolWaitA, 10500*ms)
			var group sync.WaitGroup
			group.Go(func() { _, _ = env.acquire(t, leaseCall{followUp: true}) })
			time.Sleep(300 * ms)
			// 另一个键的新问题只登记、不复查：数它被唤醒几次
			ctx, _ := env.service.withPoolWait(aistudio.ContextWithPoolScope(t.Context(), env.scope()), t.Context(), aistudio.GenerateRequest{Model: env.model})
			queue := env.service.workers.dispatch
			waiter := queue.joinClass("fresh", poolWaitFrom(ctx).key, 0, false, false)
			defer queue.leave(waiter)
			woken := 0
			for step := range 60 {
				time.Sleep(100 * ms)
				synctest.Wait()
				select {
				case <-waiter.wake:
					if step > 0 {
						woken++
					}
				default:
				}
			}
			if woken != 0 {
				t.Fatalf("号池没有变化的 6 秒里新问题被唤醒 %d 次", woken)
			}
			group.Wait()
		})
	})
}

// TestFollowUpLoad 6 个账号各 2 个槽位，每次占 100 秒，10 分钟里按槽位数两倍的速度到达（随机间隔，固定的种子）：两成是工具续调时没有一个丢失，
// 新问题的失败全是 HTTP 429，不论新问题里有多少是 long-（另一个队列键）、首个事件要 5 秒还是 60 秒；八成是工具续调（光续调就超过槽位数）时，
// 新问题仍拿到不少于 8% 的槽位
func TestFollowUpLoad(t *testing.T) {
	const s = time.Second
	for _, test := range []struct {
		name            string
		followUps, long float64
		first           time.Duration
	}{
		{"两成续调", 0.2, 0, 5 * s}, {"新问题两成 long-", 0.2, 0.2, 5 * s}, {"新问题一半 long-", 0.2, 0.5, 5 * s},
		{"首个事件 60 秒", 0.2, 0.2, 60 * s}, {"八成续调", 0.8, 0.2, 5 * s},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				random := rand.New(rand.NewSource(7))
				env := newPoolWaitEnv(t, poolWaitUltra, func(poolWaitCall) (time.Duration, error) { return test.first, nil }, switchTestIDs(6), nil, 0)
				env.pool.SetPerAccountConcurrency(2)
				env.service.replaceModelSnapshot([]aistudio.Model{{
					ID: env.model, Name: env.model, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
				}})
				env.upstream.length = 100*s - test.first
				var mu sync.Mutex
				served, lost := map[bool]int{}, map[bool]int{}
				var group sync.WaitGroup
				for at := time.Duration(0); at < 10*time.Minute; at += time.Duration(random.ExpFloat64() * float64(100*s/24)) {
					protocol, followUp := "gemini", random.Float64() < test.followUps
					if followUp {
						protocol = "gemini+tool"
					} else if random.Float64() < test.long {
						protocol = "long"
					}
					group.Go(func() {
						time.Sleep(at)
						result := env.postTo(t, t.Context(), env.service, protocol)
						mu.Lock()
						defer mu.Unlock()
						if result.served() {
							served[followUp]++
						} else if lost[followUp]++; result.status != http.StatusTooManyRequests {
							t.Errorf("%s 在流内失败：结束=%s 错误=%q", protocol, result.endAt, result.entry.Error)
						}
					})
				}
				group.Wait()
				share := float64(served[false]) / float64(served[true]+served[false])
				t.Logf("续调 %d 个完成、%d 个失败，新问题 %d 个完成、%d 个失败，新问题占 %.0f%%", served[true], lost[true], served[false], lost[false], share*100)
				if test.followUps < 0.5 && lost[true] != 0 || served[true] < 10 || served[false] < 5 || lost[false] < 10 || share < 0.08 {
					t.Fatal("续调不应丢失，新问题应拿到不少于 8% 的槽位")
				}
				env.expectSettled(t)
			})
		})
	}
}

// standInFollowUp 代替一个过了分界线、在等账号的工具续调：以 key 排进组里，placed 为持有占位（让路键为 pressure）；takes 时被唤醒就用掉 takes
// 这个账号，否则一直不取（用不上空着的账号）。返回离开队列的函数
func (env *poolWaitEnv) standInFollowUp(t *testing.T, key, pressure string, placed bool, takes string) func() {
	t.Helper()
	dispatch := env.service.workers.dispatch
	followUp := dispatch.joinClass(key, env.placeKey(t), 1, true, false)
	dispatch.place(followUp, placed, pressure, false)
	// 加入时它是自己队列的队首、已被唤醒过一次：取走，只看之后的唤醒
	<-followUp.wake
	followUp.takeDispatched()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-followUp.wake:
				if takes != "" {
					env.busy(t, takes)
					return
				}
			case <-t.Context().Done():
				return
			}
		}
	}()
	t.Cleanup(func() { <-done })
	return func() { dispatch.leave(followUp) }
}

// TestFreshYieldsUnderPressure 同条件里有占着位等待的工具续调时，新问题看到空闲的热 Worker 也不直接取，先等续调被唤醒取走：续调取走时新问题排满自己
// 的上限以 HTTP 429 结束（不让时到达就取得）；续调用不上时放 poolWaitYieldMax 之后照常取。续调没有占位时照常立即取得。流式优先 Playground 的模型
// 同样让路（不等待的那次选号与排队时的键不同）
func TestFreshYieldsUnderPressure(t *testing.T) {
	const s = time.Second
	for _, test := range []struct {
		name   string
		listed bool
		placed bool
		takes  string
		want   poolWaitWant
	}{
		{name: "续调占着位等、被唤醒取走", placed: true, takes: poolWaitA, want: httpEnd(429, 30*s, "最后等待原因：账号全部忙碌")},
		// 读队列键的那次试跑用掉了 1 秒：发送的时刻按整个测试算
		{name: "续调用不上空着的账号", placed: true, want: servedAt(poolWaitYieldMax, s+poolWaitYieldMax)},
		{name: "续调没有占位", placed: false, takes: poolWaitA, want: servedAt(0, s)},
		{name: "流式优先 Playground", listed: true, placed: true, takes: poolWaitA, want: httpEnd(429, 30*s, "最后等待原因：账号全部忙碌")},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newPoolWaitEnv(t, poolWaitOther, replyOK, []string{poolWaitA}, nil, 0)
				if test.listed {
					env.service.replaceModelSnapshot([]aistudio.Model{{
						ID: env.model, Name: env.model, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
					}})
					env.pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild})
					env.service.setStreamPlaygroundModels([]string{env.model})
				}
				key, pressure := env.freshKey(t, "gemini")
				leave := env.standInFollowUp(t, key, pressure, test.placed, test.takes)
				result := env.postTo(t, t.Context(), env.service, "gemini")
				leave()
				test.want.check(t, env, result)
			})
		})
	}
}

// TestFreshYieldsOnlyForIdle 新问题只在有空闲热 Worker 时让路：没有时照常往下走，后台扩容的发起时刻、等额度试探之后交给 MODEL_FALLBACKS 的时刻与续调
// 没有占位时相同。扩容出来的 Worker 空闲时同样先让给占着位的续调（这里的续调用不上它，新问题最多晚 poolWaitYieldMax 拿到）
func TestFreshYieldsOnlyForIdle(t *testing.T) {
	const s = time.Second
	pressureOf := func(env *poolWaitEnv) string {
		return dispatchPressureKey(aistudio.AccountSelection{ModelID: env.model, Method: "generateContent", Pool: env.scope()})
	}
	t.Run("热 Worker 都忙时照常后台扩容", func(t *testing.T) {
		var launched [2]time.Duration
		var ended [2]time.Duration
		for index, placed := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				// 扩容出来的 Worker 5.5 秒就绪，与每秒复查错开（同一时刻谁先看到要看协程的先后）
				env := newPoolWaitEnv(t, poolWaitOther, replyOK, []string{poolWaitA}, []string{poolWaitB, poolWaitC}, 5*s+s/2)
				env.busy(t, poolWaitA)
				leave := env.standInFollowUp(t, pressureOf(env), pressureOf(env), placed, "")
				result := env.postTo(t, t.Context(), env.service, "gemini")
				leave()
				env.mu.Lock()
				launches := len(env.launches)
				env.mu.Unlock()
				if !result.served() || result.endAt > 10*s || launches == 0 {
					t.Fatalf("续调占位=%v：status=%d 结束=%s 启动=%d 错误=%q，期望扩容出来的 Worker 10 秒内给了新问题", placed, result.status, result.endAt, launches, result.entry.Error)
				}
				env.mu.Lock()
				launched[index], ended[index] = env.launches[0], result.endAt
				env.mu.Unlock()
			})
		}
		// 占着位时新问题最晚在下一次复查看到它、再放 poolWaitYieldMax
		if launched[1] != launched[0] || ended[1] > ended[0]+schedulingRecheck+poolWaitYieldMax {
			t.Fatalf("续调占着位时 %s 发起扩容、%s 结束，没有占位时 %s、%s", launched[1], ended[1], launched[0], ended[0])
		}
	})
	t.Run("等额度试探之后交给 MODEL_FALLBACKS", func(t *testing.T) {
		var outcome [2]string
		for index, placed := range []bool{false, true} {
			synctest.Test(t, func(t *testing.T) {
				env := newPoolWaitEnv(t, poolWaitUltra, replyOK, []string{poolWaitA}, []string{poolWaitB}, s)
				env.model = fallbackSource
				for _, accountID := range []string{poolWaitA, poolWaitB} {
					if err := env.pool.SetCatalog(accountID, aistudio.BenefitTierUltra, fallbackCatalog()); err != nil {
						t.Fatal(err)
					}
				}
				env.service.replaceModelSnapshot(fallbackCatalog())
				setUltraPrimaryModels(env.service, []string{fallbackSource, fallbackTarget}, poolWaitLimit)
				env.service.setModelFallbacks(fallbackSource+"="+fallbackTarget, config.ModelFallbackScopeUltra)
				// A 的源模型额度用完；B 要冷启动，额度试探的名额被别的请求占着
				env.cool(t, 3*time.Hour, poolWaitA)
				env.occupyProbe(t, 0)
				leave := env.standInFollowUp(t, pressureOf(env), pressureOf(env), placed, "")
				result := env.postTo(t, t.Context(), env.service, "gemini")
				leave()
				if !result.served() || env.upstream.count(fallbackTarget) != 1 {
					t.Fatalf("续调占位=%v：status=%d 结束=%s 目标=%d 错误=%q，期望改用目标模型拿到内容", placed, result.status, result.endAt, env.upstream.count(fallbackTarget), result.entry.Error)
				}
				outcome[index] = fmt.Sprint(result.headerAt, result.endAt, env.upstream.times())
			})
		}
		if outcome[0] != outcome[1] {
			t.Fatalf("续调占着位时 %s，没有占位时 %s，应相同", outcome[1], outcome[0])
		}
	})
}

// TestFreshYieldsPerAccount 让路到期按账号算：账号一个接一个在没有调度信号时空出（冷却到期），每个都被占着位的续调在 1 秒内取走时，新问题不因为
// 自己让了 2 秒就取走刚空出的那个；排除了账号的续调（中途 429 换过号）同样让新问题让路
func TestFreshYieldsPerAccount(t *testing.T) {
	const s = time.Second
	t.Run("账号一个接一个空出", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const (
				poolWaitD = "wait-d@example.com"
				poolWaitE = "wait-e@example.com"
				poolWaitG = "wait-g@example.com"
			)
			env := newPoolWaitEnv(t, poolWaitOther, replyOK, []string{poolWaitA, poolWaitB, poolWaitC, poolWaitD, poolWaitE, poolWaitG}, nil, 0)
			env.upstream.length = 30 * s
			env.busy(t, poolWaitA, poolWaitE, poolWaitG)
			// 三个续调 0.4～0.6 秒到达、过了分界线占着位；B、C、D 依次在 60.9、61.9、62.9 秒冷却到期，新问题 60 秒到达
			env.cool(t, 60*s+900*time.Millisecond, poolWaitB)
			env.cool(t, 61*s+900*time.Millisecond, poolWaitC)
			env.cool(t, 62*s+900*time.Millisecond, poolWaitD)
			var group sync.WaitGroup
			results := make([]poolWaitResult, 4)
			for index, at := range []time.Duration{400 * time.Millisecond, 500 * time.Millisecond, 600 * time.Millisecond} {
				group.Go(func() {
					time.Sleep(at)
					results[index] = env.postTo(t, t.Context(), env.service, "chat+tool")
				})
			}
			group.Go(func() {
				time.Sleep(60 * s)
				results[3] = env.postTo(t, t.Context(), env.service, "gemini")
			})
			group.Wait()
			for index, result := range results[:3] {
				if !result.served() {
					t.Fatalf("续调 %d 没有拿到内容：status=%d 结束=%s 错误=%q", index, result.status, result.endAt, result.entry.Error)
				}
			}
			if fresh := results[3]; fresh.served() || fresh.status != http.StatusTooManyRequests {
				t.Fatalf("新问题 status=%d 结束=%s，期望让给续调、排满上限以 HTTP 429 结束", fresh.status, fresh.endAt)
			}
			env.expectSettled(t)
		})
	})
	for _, order := range []string{"空着够久的排在前面", "空着够久的排在后面"} {
		t.Run("到期只取空着够久的账号/"+order, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// 占着位的续调用不上任何账号（被唤醒也不取）。新问题到达时只有 old 空着；fresh 在 1.9 秒冷却到期，2 秒时 old 已空了 2 秒、fresh 才 0.1 秒：
				// 只取 old，fresh 留给续调
				old, fresh := poolWaitA, poolWaitB
				if order == "空着够久的排在后面" {
					old, fresh = poolWaitB, poolWaitA
				}
				env := newPoolWaitEnv(t, poolWaitOther, replyOK, []string{poolWaitA, poolWaitB}, nil, 0)
				env.cool(t, s+900*time.Millisecond, fresh)
				pressure := dispatchPressureKey(aistudio.AccountSelection{ModelID: env.model, Method: "generateContent", Pool: env.scope()})
				leave := env.standInFollowUp(t, pressure, pressure, true, "")
				result := env.postTo(t, t.Context(), env.service, "gemini")
				leave()
				calls := env.upstream.times()
				env.upstream.mu.Lock()
				var used []string
				for _, call := range env.upstream.calls {
					used = append(used, call.account)
				}
				env.upstream.mu.Unlock()
				if !result.served() || len(used) != 1 || used[0] != old {
					t.Fatalf("status=%d 结束=%s 发送=%v 账号=%v，期望 2 秒时在空着够久的 %s 上拿到内容", result.status, result.endAt, calls, used, old)
				}
				env.expectSettled(t)
			})
		})
	}
	t.Run("续调排除了账号", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// 续调第一次在 A 上遇到每日额度 429、换号（之后的选号排除 A）；B 一直忙，C 60.2 秒冷却到期；新问题 60.3 秒到达
			env := newPoolWaitEnv(t, poolWaitOther, replyFirst(0, dailyQuotaFailure), []string{poolWaitA, poolWaitB, poolWaitC}, nil, 0)
			env.upstream.length = 30 * s
			env.busy(t, poolWaitB)
			env.cool(t, 60*s+200*time.Millisecond, poolWaitC)
			var group sync.WaitGroup
			results := make([]poolWaitResult, 2)
			group.Go(func() { results[0] = env.postTo(t, t.Context(), env.service, "chat+tool") })
			group.Go(func() {
				time.Sleep(60*s + 300*time.Millisecond)
				results[1] = env.postTo(t, t.Context(), env.service, "gemini")
			})
			group.Wait()
			if followUp := results[0]; !followUp.served() || followUp.endAt > 62*s+30*s {
				t.Fatalf("续调 status=%d 结束=%s 错误=%q，期望 C 空出后就拿到", followUp.status, followUp.endAt, followUp.entry.Error)
			}
			if fresh := results[1]; fresh.served() || fresh.status != http.StatusTooManyRequests {
				t.Fatalf("新问题 status=%d 结束=%s，期望让给续调、以 HTTP 429 结束", fresh.status, fresh.endAt)
			}
			env.expectSettled(t)
		})
	})
}

// TestFreshYieldsPastFailedStart 续调这次选号里现场启动 X 失败、不再用它，之后 X 由别的启动拉起、空着：续调照样算压力（多半是中途出过错的），
// 第一个新问题让路到 X 空着满 2 秒，之后 X 每空出一次唤醒都接着交给同键的新问题，不再一次次重新等满 2 秒（原先唤醒停在续调身上、
// 新问题在 58 秒空出的 X 上等到 1 分 0.6 秒）
func TestFreshYieldsPastFailedStart(t *testing.T) {
	const s = time.Second
	synctest.Test(t, func(t *testing.T) {
		const poolWaitX = "wait-x@example.com"
		env := newPoolWaitEnv(t, poolWaitOther, replyOK, []string{poolWaitA}, []string{poolWaitX}, s)
		var mu sync.Mutex
		launches := 0
		env.service.workers.launch = func(ctx context.Context, accountID string, _ camoufoxnative.Options) (*aistudio.NativeWorker, error) {
			select {
			case <-time.After(s):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			mu.Lock()
			first := accountID == poolWaitX && launches == 0
			if accountID == poolWaitX {
				launches++
			}
			mu.Unlock()
			if first {
				return nil, fmt.Errorf("模拟浏览器启动失败")
			}
			worker, _ := aistudio.NewStubWorker(accountID, 0)
			return worker, nil
		}
		env.upstream.length = s
		// 续调只能用 A（先冷却 2 秒，现场启动 X 在 1 秒时失败，之后 A 一直忙），越过分界线占着位等
		env.cool(t, 2*s, poolWaitA)
		env.busy(t, poolWaitA)
		ctx, cancel := context.WithCancel(t.Context())
		var group sync.WaitGroup
		group.Go(func() { env.postTo(t, ctx, env.service, "chat+tool") })
		time.Sleep(50 * s)
		env.service.workers.expandInBackground(poolWaitX, env.model)
		results := make([]poolWaitResult, 3)
		for index, at := range []time.Duration{55 * s, 55*s + 600*time.Millisecond, 55*s + 700*time.Millisecond} {
			group.Go(func() {
				time.Sleep(at - 50*s)
				results[index] = env.postTo(t, t.Context(), env.service, "gemini")
			})
		}
		time.Sleep(25 * s)
		cancel()
		group.Wait()
		var sends []time.Duration
		env.upstream.mu.Lock()
		for _, call := range env.upstream.calls {
			if call.account == poolWaitX {
				sends = append(sends, call.at)
			}
		}
		env.upstream.mu.Unlock()
		for index, result := range results {
			if !result.served() {
				t.Fatalf("新问题 %d status=%d 错误=%q，期望用 X 完成", index+1, result.status, result.entry.Error)
			}
		}
		// 第一个新问题让路到 X 空着满 2 秒（或续调把唤醒交给它时立即取），之后每个在 X 空出时就取
		if len(sends) != 3 || sends[0] > 57*s || sends[1]-sends[0] != s || sends[2]-sends[1] != s {
			t.Fatalf("X 上的发送 %v，期望 3 次、一个接一个（间隔 1 秒，等于上游用时）", sends)
		}
		env.expectSettled(t)
	})
}

// freshKey 返回这个环境里新问题（protocol）排队选号的队列键与让路键：让一个新问题在账号忙碌时排进队列，读出它的键，再取消它
func (env *poolWaitEnv) freshKey(t *testing.T, protocol string) (string, string) {
	t.Helper()
	release := holdLease(t, env.pool, poolWaitA)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.postTo(t, ctx, env.service, protocol)
	}()
	time.Sleep(time.Second)
	dispatch := env.service.workers.dispatch
	dispatch.mu.Lock()
	keys := slices.Collect(maps.Keys(dispatch.queues))
	var pressure string
	for _, waiters := range dispatch.queues {
		for _, waiter := range waiters {
			pressure = waiter.pressure
		}
	}
	dispatch.mu.Unlock()
	cancel()
	<-done
	// 生成在处理函数返回之后还可能在收尾：等它看到取消、离开队列，再放开账号，否则它可能抢在取消之前用掉空出的账号、发往上游
	synctest.Wait()
	if waiters := dispatchWaiters(env.service); waiters != 0 {
		t.Fatalf("试跑的新问题取消后仍有 %d 个等待者", waiters)
	}
	release()
	// 号池变化的广播在后台转发：等它发完，之后加入的等待者不会再被这次释放唤醒
	synctest.Wait()
	if len(keys) != 1 {
		t.Fatalf("排队的新问题应只有一个队列键：%q", keys)
	}
	return keys[0], pressure
}
