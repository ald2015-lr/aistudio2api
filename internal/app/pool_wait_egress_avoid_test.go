package app

import (
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 出口限流判定成立期间越过分界线之后避开受限出口（poolWait.avoids、acquireLease 里的 avoiding）与越不越过的候选口径的边界：
// Playground 优先的选号、IP 池只剩共用端口、不在受限出口上的候选很多、只能由补充池服务的请求、借来的账户重放、不等待的选号、尝试期间归还的借出 Worker

// avoidEnv 把补充池测试的环境接成会走续调等待的请求：回复、请求超时、抖动、排队上限与直连出口判定成立
func avoidEnv(t *testing.T, env *borrowEnv, model string, reply func(call poolWaitCall) (time.Duration, error)) *poolWaitEnv {
	t.Helper()
	waitEnv := &poolWaitEnv{service: env.service, pool: env.pool, kind: poolWaitOther, model: model,
		upstream: &poolWaitUpstream{reply: reply, startedAt: time.Now()}}
	env.service.service = waitEnv.upstream
	env.service.timeout.Store(int64(poolWaitTimeout))
	env.service.quotaJitter = func() time.Duration { return 0 }
	env.service.waitJitter = func(time.Duration) time.Duration { return 0 }
	env.service.setOtherQueueWait(poolWaitLimit)
	env.service.egress = newEgressGuard(env.pool, env.service.requests)
	limitDirect(waitEnv)
	return waitEnv
}

// TestPoolWaitEgressAvoidPlaygroundFirst 降级判定覆盖的模型（每次选号带 PlaygroundFirst、会等待）：A 只有 Playground、在受限直连上，5 秒裸 429；
// B 只有 Build、在另一个出口上，70 秒恢复。以出口限流结束的一轮之后避开受限出口，Playground 上一个接得上的都没有、不限通道时有 B：
// 按没有已启动的 Worker 返回，调用方改为不限通道，等到 B 恢复接上（原先 keep 只有 B、又不在 Playground 候选里，按没有空闲槽位一直等到最晚一轮）
func TestPoolWaitEgressAvoidPlaygroundFirst(t *testing.T) {
	const s = time.Second
	synctest.Test(t, func(t *testing.T) {
		saved := conversationMemory
		conversationMemory = &downgradeMemory{entries: make(map[string][]downgradeMemoryEntry)}
		t.Cleanup(func() { conversationMemory = saved })
		service, pool, _ := streamChannelService(t, []string{streamPlaygroundA}, []string{streamBuildA}, nil)
		setAccountProxy(t, pool, streamBuildA, egressTestProxy)
		guard := config.DefaultDowngradeGuard()
		guard.Models = []string{streamTestModel}
		guard.MemoryMinutes = 0
		service.setDowngradeGuard(guard)
		env := &poolWaitEnv{service: service, pool: pool, kind: poolWaitOther, model: streamTestModel,
			upstream: &poolWaitUpstream{reply: replyAccount(streamPlaygroundA, 5*s, bareRateFailure), startedAt: time.Now()}}
		service.service = env.upstream
		noReplacement := func() bool { return false }
		service.workers.serviceActive.Store(&noReplacement)
		service.state.Store(serviceRunning)
		service.dataContext = service.lifecycle
		service.timeout.Store(int64(poolWaitTimeout))
		service.quotaJitter = func() time.Duration { return 0 }
		service.waitJitter = func(time.Duration) time.Duration { return 0 }
		service.setOtherQueueWait(poolWaitLimit)
		service.egress = newEgressGuard(pool, service.requests)
		limitDirect(env)
		if err := pool.MarkCooldownIfGeneration(streamBuildA, aistudio.ChannelCooldownScope(aistudio.ChannelBuild, streamTestModel),
			pool.ModelAccessGeneration(streamBuildA), time.Now().Add(2*time.Hour), time.Now().Add(70*s), "每日限额"); err != nil {
			t.Fatal(err)
		}
		result := env.post(t, t.Context(), "gemini+tool")
		want := servedAt(70*s, 0, 70*s)
		want.check(t, env, result)
	})
}

// TestPoolWaitEgressOutsideSharedPort 由 IP 池分配出口的备用账号 C 在 A 的端口受限时算不算越过的理由：只有一个端口、被 A 占着时 C 启动出来
// 与 A 共用受限端口，不越过，36 秒 HTTP 429（配置了 PROXY 时 C 的默认出口退回 PROXY、不在受限出口上，同样按启动时会分到的端口判断）；
// 有两个端口时 C 启动在另一个端口上，越过、41 秒接上
func TestPoolWaitEgressOutsideSharedPort(t *testing.T) {
	const s = time.Second
	const fixed, standby = poolWaitA, poolWaitC
	const global = "http://203.0.113.9:3128"
	for _, variant := range []struct {
		ports int
		proxy string
	}{{1, ""}, {1, global}, {2, ""}} {
		for _, kind := range poolWaitKinds[1:] {
			t.Run(fmt.Sprintf("%d 个端口、PROXY=%q/%s", variant.ports, variant.proxy, kind), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var env *poolWaitEnv
					limited := map[string]bool{}
					reply := func(call poolWaitCall) (time.Duration, error) {
						if call.account == fixed {
							return 36 * s, bareRateFailure()
						}
						if key, _ := env.pool.EgressKeyOf(call.account); limited[key] {
							return s, bareRateFailure()
						}
						return 0, nil
					}
					env = newPoolWaitEnv(t, kind, reply, []string{fixed}, []string{standby}, 2*s)
					if variant.proxy != "" {
						env.pool.SetGlobalProxy(variant.proxy)
					}
					ipPool, _ := newTestProxyPool(t, newProxyPoolTestClock(), "", "")
					ipPool.configure(staticProxyPool(10001, 10000+variant.ports), variant.proxy, 2)
					ipPool.attach(env.pool)
					env.service.workers.proxyPool = ipPool
					worker := ipPool.acquire(fixed, fixed, proxyPoolKindWorker, "fixed", variant.proxy)
					worker.attach(&fakeProxyCloser{})
					defer worker.release()
					portKey, _ := env.pool.EgressKeyOf(fixed)
					if key, _ := env.pool.EgressKeyOf(standby); variant.proxy != "" && key != aistudio.EgressKey(variant.proxy) {
						t.Fatalf("C 的默认出口 = %q，期望退回 PROXY", key)
					}
					limited[portKey] = true
					env.service.egress = newEgressGuard(env.pool, env.service.requests)
					env.service.egress.forceVerdictForTest(portKey, egressVerdict{
						Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "端口", RetryAt: time.Now().Add(s),
					})
					result := env.post(t, t.Context(), "gemini+tool")
					want := httpEnd(429, 36*s, primaryQuotaReasonNoWarm, 0)
					if variant.ports == 2 {
						want = servedAt(41*s, 0, 41*s)
					}
					want.check(t, env, result)
				})
			})
		}
	}
}

// TestPoolWaitEgressAvoidManyOutside 另一个出口上有 260 个没启动的备用账号（账户池顺序在前、启动都会失败）与一个空闲的热 Worker W（在最后）：
// 避开受限出口时热 Worker 按现在挂着的出口筛，不按取候选时的个数上限截，W 接上（原先只留前 256 个备用账号，W 被筛掉，挨个冷启动备用账号，
// 一直排到首事件前期限在流内失败）
func TestPoolWaitEgressAvoidManyOutside(t *testing.T) {
	const s = time.Second
	synctest.Test(t, func(t *testing.T) {
		standby := make([]string, 260)
		for index := range standby {
			standby[index] = fmt.Sprintf("many-p-%03d@example.com", index)
		}
		const w = "zzz-w@example.com"
		env := newPoolWaitEnv(t, poolWaitNormal, replyAccount(poolWaitA, 36*s, bareRateFailure), []string{poolWaitA}, append(standby, w), 20*s, standby...)
		worker, _ := aistudio.NewStubWorker(w, 0)
		env.service.workers.accounts[w].worker = worker
		env.service.workers.accounts[w].warm.Store(true)
		for _, accountID := range append(standby, w) {
			setAccountProxy(t, env.pool, accountID, egressTestProxy)
		}
		env.cool(t, 40*s, w)
		env.service.workers.warmTarget.Store(2)
		env.service.workers.maxActive.Store(2)
		limitDirect(env)
		result := env.post(t, t.Context(), "gemini+tool")
		servedAt(41*s, 0, 41*s).check(t, env, result)
		if len(env.upstream.calls) != 2 || env.upstream.calls[1].account != w || len(env.launches) != 0 {
			t.Fatalf("calls=%v launches=%v, want the second call on %s and no launch", env.upstream.calls, env.launches, w)
		}
	})
}

// TestPoolWaitEgressOutsideExtraNonMember 只能由补充池服务的请求：借出的三个 Worker 在受限直连上各 15 秒裸 429、限流换号用完；另一个出口上
// 唯一的账号借用通道用不上：不是补充池成员的 Pro 账号（没冷却、没借出），或是成员、却在本号池里有 Worker（没借出，也不能再冷启动）。
// 都不算，照原规则 45 秒 HTTP 429（原先按补充池圈定的整个候选集算，越过之后借不到，在流内以补充池此刻没有可借出的 Worker 失败计费）
func TestPoolWaitEgressOutsideExtraNonMember(t *testing.T) {
	const s = time.Second
	for _, member := range []bool{false, true} {
		t.Run(fmt.Sprintf("成员、在本号池有 Worker=%v", member), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lent := []string{"egress-pro-x1@example.com", "egress-pro-x2@example.com", "egress-pro-x3@example.com"}
				healthy := "egress-pro-h@example.com"
				env := newBorrowEnvFor(t, 20*time.Minute, []string{"egress-n-a@example.com"}, nil, append(slices.Clone(lent), healthy), 3, 6)
				setAccountProxy(t, env.pool, healthy, egressTestProxy)
				env.cool(t, lent...)
				env.promote(t, "egress-n-a@example.com")
				if member {
					env.promote(t, healthy)
				}
				env.lend(t, lent...)
				if member {
					// 成员：对补充池判定用的模型冷却（拿到 Worker 之后才冷却，补充池不接手已在本号池服务的 Worker）
					env.cool(t, healthy)
					env.pass(t)
					if view := env.manager.extraView.Load(); view == nil || !hasKey(view.memberSet, healthy) {
						t.Fatalf("%s 应是补充池成员", healthy)
					}
					if slices.Contains(env.manager.extraLendableIDs(), healthy) {
						t.Fatalf("%s 不应可借出", healthy)
					}
				}
				waitEnv := avoidEnv(t, env, borrowPaidModel, func(poolWaitCall) (time.Duration, error) { return 15 * s, bareRateFailure() })
				result := waitEnv.post(t, t.Context(), "gemini+tool")
				httpEnd(429, 45*s, "正在限流", 0, 15*s, 30*s).check(t, waitEnv, result)
			})
		})
	}
}

// TestPoolWaitEgressOutsideCrossPoolReplay 一起分担：n1、n2 在受限直连上各 12 秒裸 429；借来的 Pro 账户 x（跨号池）也在直连上，24 秒空出，
// 第一次是 Worker 运行时失败、重建后在 x 上重放（固定账户、号池为补充池）又是裸 429，限流换号用完。另一个出口上只有不是成员的 Pro 账号 h：
// 重放的选号不更新越不越过的候选，按这次请求上一次不固定账户的选号（本路由加可借的 Worker）判断，h 不算，37 秒 HTTP 429
// （原先按补充池圈定的整个候选集算，越过之后又发往受限直连，3 分钟后在流内失败计费）
func TestPoolWaitEgressOutsideCrossPoolReplay(t *testing.T) {
	const s = time.Second
	for _, proxied := range []bool{false, true} {
		t.Run(fmt.Sprintf("h 在另一个出口上=%v", proxied), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n1, n2, x, h := "cross-n1@example.com", "cross-n2@example.com", "cross-pro-x@example.com", "cross-pro-h@example.com"
				env := newBorrowEnvFor(t, 20*time.Minute, []string{n1, n2}, nil, []string{x, h}, 1, 3)
				if proxied {
					setAccountProxy(t, env.pool, h, egressTestProxy)
				}
				env.cool(t, x)
				env.promote(t, n1, n2)
				env.lend(t, x)
				freeX := occupy(t, env.pool, x)
				go func() {
					time.Sleep(24 * s)
					freeX()
				}()
				xCalls := 0
				waitEnv := avoidEnv(t, env, testRuntimeModel, func(call poolWaitCall) (time.Duration, error) {
					if call.account == x {
						if xCalls++; xCalls == 1 {
							return s, waaRuntimeFailure("GenerateContent")
						}
					}
					return 12 * s, bareRateFailure()
				})
				result := waitEnv.post(t, t.Context(), "gemini+tool")
				httpEnd(429, 37*s, "正在限流", 0, 12*s, 24*s, 25*s).check(t, waitEnv, result)
			})
		})
	}
}

// TestPoolWaitEgressAvoidImmediate 避开受限出口时，流式优先 Playground 不等待的那一次（不借用）同样看补充池：另一个出口上可借的 Worker 空着时
// 不取受限直连上空着的本路由 Worker，取不到、改为等待的选号借到它（原先不等待的选号看不到补充池，照常取了受限直连上的 Worker）
func TestPoolWaitEgressAvoidImmediate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		normal, lent := "imm-n@example.com", "imm-pro-x@example.com"
		env := newBorrowEnvFor(t, 20*time.Minute, []string{normal}, nil, []string{lent}, 1, 3)
		setAccountProxy(t, env.pool, lent, egressTestProxy)
		env.cool(t, lent)
		env.promote(t, normal)
		env.lend(t, lent)
		env.service.egress = newEgressGuard(env.pool, env.service.requests)
		forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(time.Second)})
		env.service.setOtherQueueWait(time.Minute)
		request := aistudio.GenerateRequest{ID: "imm", Model: testRuntimeModel, Stream: true, Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}}}
		base := aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal)
		ctx, release := env.service.withPoolWait(base, base, request)
		defer release()
		pw := poolWaitFrom(ctx)
		budget := pw.requestBudget(func() *leaseWaitBudget { return env.service.requestBudget(testRuntimeModel, aistudio.PoolScopeNormal) })
		pw.attach(budget)
		ctx = withLeaseWaitBudget(ctx, budget)
		ctx = withExtraPlan(ctx, env.service.newExtraPlan(ctx, aistudio.PoolScopeNormal, testRuntimeModel, true))
		// 以出口限流结束的一轮之后
		pw.avoid = true
		selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent", Pool: aistudio.PoolScopeNormal}
		for name, acquire := range map[string]func() (*aistudio.AccountLease, error){
			"等待的选号": func() (*aistudio.AccountLease, error) { return env.service.acquireWarmLease(ctx, selection) },
			"流式优先 Playground 的选号": func() (*aistudio.AccountLease, error) {
				return env.service.acquireStreamPlaygroundLease(ctx, "imm", selection)
			},
		} {
			lease, err := acquire()
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			got := lease.Account().ID
			_ = lease.Release()
			if got != lent {
				t.Fatalf("%s 取到 %s，want 另一个出口上可借的 %s", name, got, lent)
			}
		}
	})
}

// TestPoolWaitEgressOutsideLendableReturned 一起分担：n1～n3 在受限直连上各 12 秒裸 429；借出的 Pro Worker x 在另一个出口上、忙到 90 秒。
// x 一直可借时越过、等它空出接上；最后一次尝试期间 x 的补充池冷却结束、被标为归还时，越不越过按调用时可借的 Worker 判断，x 不算，
// 36 秒 HTTP 429（原先按选号时记下的可借列表算，越过之后借不到，又发往受限直连，3 分钟后在流内失败计费）
func TestPoolWaitEgressOutsideLendableReturned(t *testing.T) {
	const s = time.Second
	for _, returned := range []bool{false, true} {
		t.Run(fmt.Sprintf("尝试期间归还=%v", returned), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n1, n2, n3, x := "ret-n1@example.com", "ret-n2@example.com", "ret-n3@example.com", "ret-pro-x@example.com"
				env := newBorrowEnvFor(t, 20*time.Minute, []string{n1, n2, n3}, nil, []string{x}, 1, 3)
				env.manager.setProCapacity(0, 1)
				setAccountProxy(t, env.pool, x, egressTestProxy)
				env.cool(t, x)
				env.promote(t, n1, n2, n3)
				env.lend(t, x)
				freeX := occupy(t, env.pool, x)
				done := make(chan struct{})
				go func() {
					defer close(done)
					if returned {
						time.Sleep(30 * s)
						env.recover(t, x)
						env.service.extraPass(env.ctx)
						time.Sleep(60 * s)
					} else {
						time.Sleep(90 * s)
					}
					freeX()
				}()
				waitEnv := avoidEnv(t, env, testRuntimeModel, func(call poolWaitCall) (time.Duration, error) {
					if call.account == x {
						return 0, nil
					}
					return 12 * s, bareRateFailure()
				})
				result := waitEnv.post(t, t.Context(), "gemini+tool")
				<-done
				want := servedAt(90*s, 0, 12*s, 24*s, 90*s)
				if returned {
					want = httpEnd(429, 36*s, "正在限流", 0, 12*s, 24*s)
				}
				want.check(t, waitEnv, result)
			})
		})
	}
}

// TestPoolWaitEgressMovableStandby 由 IP 池分配出口的备用账号 C 在出口限流期间留不留（filterLimitedStandby）、算不算越过的理由（egressOutside）
// 看它现在启动时会分到的出口（proxyPool.startEgress，顺序同 allocateStaticLocked），不看现在的默认出口（IP 池像 newRuntime 一样接到出口限流判定）：
//   - 静态 IP 只有一个端口、被受限出口上的 A 占着时只能共用它，剔除（配置了 PROXY、C 的默认出口退回不受限的 PROXY 时同样剔除）；
//   - 另有空闲、未受限的端口时留下；按原来的挑选次序首选的空闲端口受限、另有未受限的空闲端口时启动分到后者，留下；空闲端口都受限时剔除；
//   - C 的亲和端口空着但受限时不回去、分到另一个未受限的空闲端口，留下；只剩它可分时照样回到它，剔除（受限的是别的端口时留下）；
//   - 唯一的端口被其他进程锁住、本进程没有持有者时启动照样共用它：PROXY 受限、C 的默认出口是 PROXY 也留下；
//   - C 的登录租约在受限端口上时 Worker 启动加入它（同账号），剔除；端口都被外部占用时启动改用 PROXY，PROXY 受限时剔除；
//   - 动态 IP 用自己的会话，留下
func TestPoolWaitEgressMovableStandby(t *testing.T) {
	const fixed, standby = poolWaitA, poolWaitC
	const global = "http://203.0.113.9:3128"
	// holdA 让 A 在 IP 池里启动 Worker，返回它的出口键
	holdA := func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool, proxy string) string {
		worker := ipPool.acquire(fixed, fixed, proxyPoolKindWorker, "fixed", proxy)
		worker.attach(&fakeProxyCloser{})
		t.Cleanup(worker.release)
		key, _ := env.pool.EgressKeyOf(fixed)
		return key
	}
	portKey := func(ipPool *proxyPool, port int) string {
		ipPool.mu.Lock()
		defer ipPool.mu.Unlock()
		return aistudio.EgressKey(ipPool.staticURLLocked(port))
	}
	for _, row := range []struct {
		name  string
		cfg   config.ProxyPool
		proxy string
		setup func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) (limited []string)
		kept  bool
	}{
		{name: "单端口被受限出口上的 Worker 占着", cfg: staticProxyPool(10001, 10001), kept: false,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				return []string{holdA(t, env, ipPool, "")}
			}},
		{name: "单端口被受限出口上的 Worker 占着、默认出口退回 PROXY", cfg: staticProxyPool(10001, 10001), proxy: global, kept: false,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				limited := holdA(t, env, ipPool, global)
				if key, _ := env.pool.EgressKeyOf(standby); key != aistudio.EgressKey(global) {
					t.Fatalf("C 的默认出口 = %q，期望退回 PROXY", key)
				}
				return []string{limited}
			}},
		{name: "另有空闲未受限的端口", cfg: staticProxyPool(10001, 10002), kept: true,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				return []string{holdA(t, env, ipPool, "")}
			}},
		{name: "首选的空闲端口受限、另有未受限的空闲端口", cfg: staticProxyPool(10001, 10003), kept: true,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				limited := []string{holdA(t, env, ipPool, "")}
				own, _ := env.pool.EgressKeyOf(standby)
				ipPool.mu.Lock()
				first := ipPool.pickFreeLocked(ipPool.now())
				ipPool.mu.Unlock()
				for port := 10001; port <= 10003; port++ {
					if key := portKey(ipPool, port); key != own && key != limited[0] {
						limited = append(limited, key)
						if port != first {
							t.Fatalf("没有受限出口时首选 %d，期望受限的另一个空闲端口 %d", first, port)
						}
					}
				}
				if len(limited) != 2 || slices.Contains(limited, own) {
					t.Fatalf("受限出口 %v，C 的默认出口 %q：期望另一个空闲端口受限、C 的默认出口不受限", limited, own)
				}
				return limited
			}},
		{name: "空闲端口都受限", cfg: staticProxyPool(10001, 10003), kept: false,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				holdA(t, env, ipPool, "")
				return []string{portKey(ipPool, 10001), portKey(ipPool, 10002), portKey(ipPool, 10003)}
			}},
		{name: "亲和端口空着但受限、另有未受限的空闲端口", cfg: staticProxyPool(10001, 10003), kept: true,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				ipPool.acquire(standby, standby, proxyPoolKindWorker, "standby", "").release()
				holdA(t, env, ipPool, "")
				return []string{portKey(ipPool, 10001)}
			}},
		{name: "亲和端口空着但受限、只剩它可分", cfg: staticProxyPool(10001, 10002), kept: false,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				ipPool.acquire(standby, standby, proxyPoolKindWorker, "standby", "").release()
				if affinity := ipPool.affinity[standby]; affinity.port != 10001 {
					t.Fatalf("C 的亲和端口 = %d，期望 10001", affinity.port)
				}
				holdA(t, env, ipPool, "")
				return []string{portKey(ipPool, 10001)}
			}},
		{name: "受限的不是亲和端口", cfg: staticProxyPool(10001, 10003), kept: true,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				ipPool.acquire(standby, standby, proxyPoolKindWorker, "standby", "").release()
				return []string{holdA(t, env, ipPool, "")}
			}},
		{name: "唯一的端口被其他进程锁住、PROXY 受限", cfg: staticProxyPool(10001, 10001), proxy: global, kept: true,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				ipPool.mu.Lock()
				ipPool.lockedElsewhere[10001] = ipPool.now().Add(time.Hour)
				ipPool.mu.Unlock()
				ipPool.attach(env.pool)
				setAccountProxy(t, env.pool, fixed, global)
				if key, _ := env.pool.EgressKeyOf(standby); key != aistudio.EgressKey(global) {
					t.Fatalf("C 的默认出口 = %q，期望退回 PROXY", key)
				}
				return []string{aistudio.EgressKey(global)}
			}},
		{name: "同账号的登录租约在受限端口上", cfg: staticProxyPool(10001, 10003), kept: false,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				// Worker 启动时加入同一账户已有的端口（同账号），不另找空闲端口
				login := ipPool.acquire(standby, standby, proxyPoolKindLogin, "login", "")
				t.Cleanup(login.release)
				return []string{portKey(ipPool, login.port)}
			}},
		{name: "端口都被外部占用、PROXY 受限", cfg: staticProxyPool(10001, 10001), proxy: global, kept: false,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				// 一个端口都分不到时改用 PROXY
				ipPool.mu.Lock()
				ipPool.external[10001] = 1
				ipPool.mu.Unlock()
				return []string{aistudio.EgressKey(global)}
			}},
		{name: "动态 IP", cfg: dynamicProxyPool(), kept: true,
			setup: func(t *testing.T, env *poolWaitEnv, ipPool *proxyPool) []string {
				return []string{holdA(t, env, ipPool, "")}
			}},
	} {
		t.Run(row.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newPoolWaitEnv(t, poolWaitNormal, nil, []string{fixed}, []string{standby}, time.Second)
				if row.proxy != "" {
					env.pool.SetGlobalProxy(row.proxy)
				}
				ipPool, _ := newTestProxyPool(t, newProxyPoolTestClock(), "", "")
				ipPool.configure(row.cfg, row.proxy, 2)
				ipPool.attach(env.pool)
				env.service.workers.proxyPool = ipPool
				limited := make(map[string]struct{})
				ipPool.setLimitedEgress(func() map[string]struct{} { return limited })
				keys := row.setup(t, env, ipPool)
				ipPool.mu.Lock()
				for _, key := range keys {
					limited[key] = struct{}{}
				}
				ipPool.mu.Unlock()
				kept, _ := env.service.filterLimitedStandby([]string{standby}, limited)
				own, _ := env.pool.EgressKeyOf(standby)
				outside, inside := []string{standby}, []string(nil)
				if hasKey(limited, own) {
					outside, inside = nil, outside
				}
				counted := slices.Contains(env.service.egressOutside(outside, inside, limited), standby)
				if got := slices.Contains(kept, standby); got != row.kept || counted != row.kept {
					t.Fatalf("留下=%v 算作接得上=%v，期望都是 %v（C 的默认出口 %q，受限 %v）", got, counted, row.kept, own, limited)
				}
			})
		})
	}
}

// TestPoolWaitEgressOutsideExtraNoRoom 只能由补充池服务的请求：借出的三个 Worker（补充池 warm=max=3）在受限直连上各 d 秒裸 429，另一个出口上
// 有一个还没有 Worker 的成员 m。第一轮结束时补充池已满、三个借出的 Worker 都被别的请求占着（没有可替换的空闲 Worker）：m 扩容不出来，
// 不越过，照原规则在 3d 时 HTTP 429（原先把 m 算作接得上，越过之后借不到，在流内以补充池此刻没有可借出的 Worker 失败计费）；
// 没有被占时替换空闲的借出 Worker 扩容出 m，越过、接上
func TestPoolWaitEgressOutsideExtraNoRoom(t *testing.T) {
	const s = time.Second
	for _, row := range []struct {
		d    time.Duration
		busy bool
		want poolWaitWant
	}{
		{12 * s, true, httpEnd(429, 36*s, "正在限流", 0, 12*s, 24*s)},
		{16 * s, true, httpEnd(429, 48*s, "正在限流", 0, 16*s, 32*s)},
		{12 * s, false, servedAt(41*s, 0, 12*s, 24*s, 41*s)},
	} {
		t.Run(fmt.Sprintf("d=%s、被占=%v", row.d, row.busy), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				lent := []string{"egress-pro-x1@example.com", "egress-pro-x2@example.com", "egress-pro-x3@example.com"}
				member := "egress-pro-m@example.com"
				env := newBorrowEnvFor(t, 20*time.Minute, []string{"egress-n-a@example.com"}, nil, append(slices.Clone(lent), member), 3, 3)
				setAccountProxy(t, env.pool, member, egressTestProxy)
				env.cool(t, lent...)
				env.promote(t, "egress-n-a@example.com")
				env.lend(t, lent...)
				env.cool(t, member)
				env.pass(t)
				var mu sync.Mutex
				var frees []func()
				done := make(chan struct{})
				if row.busy {
					go func() {
						defer close(done)
						// x1 在本请求用过之后被别的请求占满，x2 同样，x3 在本请求用着时另有一个请求：第一轮结束时补充池已满、没有可替换的空闲 Worker
						time.Sleep(row.d + s/2)
						mu.Lock()
						frees = append(frees, occupy(t, env.pool, lent[0]))
						mu.Unlock()
						time.Sleep(row.d)
						mu.Lock()
						frees = append(frees, occupy(t, env.pool, lent[1]), holdLease(t, env.pool, lent[2]))
						mu.Unlock()
					}()
				} else {
					close(done)
				}
				waitEnv := avoidEnv(t, env, borrowPaidModel, func(call poolWaitCall) (time.Duration, error) {
					if call.account == member {
						return 0, nil
					}
					return row.d, bareRateFailure()
				})
				result := waitEnv.post(t, t.Context(), "gemini+tool")
				<-done
				mu.Lock()
				for _, free := range frees {
					free()
				}
				mu.Unlock()
				row.want.check(t, waitEnv, result)
			})
		})
	}
}

// TestPoolWaitEgressAvoidImmediateBuildRetry 取不到就结束的不等待选号（Playground 输入超限之后的 Build 再试）不看借用一侧：三个主号池账号在受限直连上
// 各 12 秒裸 429，越过分界线（另一个出口上有借出的 Pro x，忙到 occ），借到 x 之后 Playground 输入超限，不等待的 Build 再试照常取受限直连上空着的
// 热 Worker（仍被拒，输入超限的结果随之清掉），之后等待的 Build 选号借到 x 接上（原先只因补充池里有 x 就避开，主号池的热 Worker 被筛掉、又借不到，
// 按输入超限 400 结束：occ 在 50 秒之后时已写出响应头，在流内失败计费）
func TestPoolWaitEgressAvoidImmediateBuildRetry(t *testing.T) {
	const s = time.Second
	for _, occ := range []time.Duration{40 * s, 60 * s} {
		// 第一轮在 36 秒以出口限流结束、越过分界线，5 秒后（41 秒）再试：x 那时已空出就马上借到，还忙就等到它空出
		borrowAt := max(occ, 41*s)
		t.Run(occ.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				n1, n2, n3, x := "egress-n-1@example.com", "egress-n-2@example.com", "egress-n-3@example.com", "egress-pro-x@example.com"
				env := newBorrowEnvFor(t, 20*time.Minute, []string{n1, n2, n3}, nil, []string{x}, 1, 3)
				env.manager.setProCapacity(0, 1)
				env.pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild})
				for _, id := range []string{n1, n2, n3, x} {
					if err := env.pool.SetBuildCatalog(id, []aistudio.Model{borrowChat(testRuntimeModel)}); err != nil {
						t.Fatal(err)
					}
				}
				setAccountProxy(t, env.pool, x, egressTestProxy)
				env.cool(t, x)
				env.promote(t, n1, n2, n3)
				env.lend(t, x)
				freeX := occupy(t, env.pool, x)
				done := make(chan struct{})
				go func() {
					defer close(done)
					time.Sleep(occ)
					freeX()
				}()
				var mu sync.Mutex
				xCalls := 0
				waitEnv := avoidEnv(t, env, testRuntimeModel, func(call poolWaitCall) (time.Duration, error) {
					if call.account != x {
						return 12 * s, bareRateFailure()
					}
					mu.Lock()
					defer mu.Unlock()
					if xCalls++; xCalls == 1 {
						return 0, &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8,
							Message: "The input token count exceeds the maximum number of tokens allowed 131072"}
					}
					return 0, nil
				})
				result := waitEnv.post(t, t.Context(), "gemini+tool")
				<-done
				servedAt(borrowAt+12*s, 0, 12*s, 24*s, borrowAt, borrowAt, borrowAt+12*s).check(t, waitEnv, result)
			})
		})
	}
}
