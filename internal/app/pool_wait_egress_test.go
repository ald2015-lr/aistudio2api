package app

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 出口限流判定成立期间工具续调越不越过分界线（poolWait.egressBlocked 与 acquireLease 里的 pw.outside）：按下一轮选号接得上的候选判断，
// 与 acquireLease 的筛法一致。基本的几种（单出口、另一个出口上的账号停用、冷却更久、只在 Ultra 号池、2 分钟之内恢复）见 pool_wait_follow_up_test.go

// egressTestProxy 为测试里另一个（未受限的）代理出口
const egressTestProxy = "http://203.0.113.50:3128"

// limitDirect 把直连出口写成判定成立、限速生效
func limitDirect(env *poolWaitEnv) {
	forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(time.Second)})
}

// markBadAccounts 经真实路径（连续两次裸限流）把账号记成坏号
func markBadAccounts(env *poolWaitEnv, accountIDs ...string) {
	memory := openBadAccountMemory("", nil)
	for _, accountID := range accountIDs {
		memory.observe(accountID, "", egressBare)
		memory.observe(accountID, "", egressBare)
	}
	env.service.workers.badAccounts.Store(memory)
}

// TestPoolWaitEgressOutside 另一个出口上的候选下一轮接不接得上：没启动的坏号不算（下一次多半仍被拒，为它越过多半在流内失败计费）；
// 由 IP 池分配出口的备用账号启动时池另分出口，算；Worker 重建后在原账号上的重放是固定账户的选号，下一轮照样从头选号，不因它不越过
func TestPoolWaitEgressOutside(t *testing.T) {
	const s = time.Second
	const otherStandby = "wait-d@example.com"
	// switchA 在直连上 36 秒回裸 429，其余账号立即成功
	switchA := replyAccount(poolWaitA, 36*s, bareRateFailure)
	runPoolWaitRows(t, followUpRows([]poolWaitRow{
		{name: "另一个出口上的备用账号正常，越过", kinds: poolWaitKinds[1:], reply: switchA, warm: []string{poolWaitA},
			standby: []string{poolWaitC, otherStandby}, launch: 2 * s, exact: true, setup: func(t *testing.T, env *poolWaitEnv) {
				setAccountProxy(t, env.pool, poolWaitC, egressTestProxy)
				limitDirect(env)
			}, want: []poolWaitWant{servedAt(41*s, 0, 41*s)}},
		{name: "另一个出口上的备用账号是坏号、是唯一的备用账号，不越过", kinds: poolWaitKinds[1:], reply: switchA, warm: []string{poolWaitA},
			standby: []string{poolWaitC}, launch: 2 * s, exact: true, setup: func(t *testing.T, env *poolWaitEnv) {
				// 备用账号全是坏号时选号照常会启动它（withoutBadAccounts 原样返回），但它下一次多半仍被拒：不作为越过的理由，照原规则 HTTP 429
				setAccountProxy(t, env.pool, poolWaitC, egressTestProxy)
				markBadAccounts(env, poolWaitC)
				limitDirect(env)
			}, want: []poolWaitWant{httpEnd(429, 36*s, primaryQuotaReasonNoWarm, 0)}},
		{name: "另一个出口上的备用账号是坏号、直连上还有别的备用账号，不越过", kinds: poolWaitKinds[1:], reply: switchA, warm: []string{poolWaitA},
			standby: []string{poolWaitC, otherStandby}, launch: 2 * s, exact: true, setup: func(t *testing.T, env *poolWaitEnv) {
				// 选号时坏号在还有别的备用账号时去掉（withoutBadAccounts），直连上的备用账号又因出口受限去掉：越过之后只剩 A，3 分钟后在流内失败计费
				setAccountProxy(t, env.pool, poolWaitC, egressTestProxy)
				markBadAccounts(env, poolWaitC)
				limitDirect(env)
			}, want: []poolWaitWant{httpEnd(429, 36*s, primaryQuotaReasonNoWarm, 0)}},
		{name: "另一个出口上的备用账号是坏号、直连上的备用账号在冷却，不越过", kinds: poolWaitKinds[1:], reply: switchA, warm: []string{poolWaitA},
			standby: []string{poolWaitC, otherStandby}, launch: 2 * s, exact: true, setup: func(t *testing.T, env *poolWaitEnv) {
				// 直连上的备用账号冷却 60 秒：下一轮选号时备用账号只剩坏号，会启动它，但与上一行一样不作为越过的理由（与冷却多久无关）
				setAccountProxy(t, env.pool, poolWaitC, egressTestProxy)
				markBadAccounts(env, poolWaitC)
				env.cool(t, time.Minute, otherStandby)
				limitDirect(env)
			}, want: []poolWaitWant{httpEnd(429, 36*s, primaryQuotaReasonNoWarm, 0)}},
		{name: "Worker 重建后在原账号上重放、重放以限流结束这一轮，越过、等另一个出口上的账号恢复", kinds: poolWaitKinds[1:], warm: []string{switchTestIDs(2)[0], switchTestIDs(2)[1], poolWaitA, poolWaitB},
			launch: 2 * s, exact: true, reply: func(call poolWaitCall) (time.Duration, error) {
				switch {
				case call.account == poolWaitB:
					return 0, nil
				case call.account == poolWaitA && call.index == 2:
					return s, waaRuntimeFailure("GenerateContent")
				case call.account == poolWaitA:
					return 10 * s, bareRateFailure()
				}
				return 12 * s, bareRateFailure()
			}, setup: func(t *testing.T, env *poolWaitEnv) {
				// 这一轮最后一次选号是在 A 上的重放（固定账户）；下一轮从头选号，B 在另一个出口上 1 分钟恢复。越过之后只用 B（见 poolWait.avoids）：
				// 不再发往受限直连上的三个账号（它们的冷却只有 10 秒，轮询总有一个空着），等到 B 恢复就接上
				setAccountProxy(t, env.pool, poolWaitB, egressTestProxy)
				env.cool(t, time.Minute, poolWaitB)
				limitDirect(env)
			}, want: []poolWaitWant{servedAt(60*s, 0, 12*s, 24*s, 27*s, 60*s)}},
		{name: "受限直连上有三个热 Worker、另一个出口上的备用账号可用，越过之后冷启动它", kinds: poolWaitKinds[1:], warm: switchTestIDs(3),
			standby: []string{poolWaitC}, launch: 2 * s, exact: true, reply: func(call poolWaitCall) (time.Duration, error) {
				if call.account == poolWaitC {
					return 0, nil
				}
				return 12 * s, bareRateFailure()
			}, setup: func(t *testing.T, env *poolWaitEnv) {
				// 直连上的热 Worker 冷却只有 10 秒，不避开时轮询总有一个空着、备用账号不会被冷启动，请求在流内失败计费
				setAccountProxy(t, env.pool, poolWaitC, egressTestProxy)
				limitDirect(env)
			}, want: []poolWaitWant{servedAt(43*s, 0, 12*s, 24*s, 43*s)}},
		{name: "越过之后避开受限出口，不在受限出口上补覆盖", kinds: poolWaitKinds[1:], reply: switchA, warm: []string{poolWaitA, poolWaitB},
			standby: []string{otherStandby}, launch: 2 * s, exact: true, setup: func(t *testing.T, env *poolWaitEnv) {
				// 直连上的备用账号因出口受限剔除；越过之后只用 B（1 分 30 秒恢复）。热候选因避开而为空时不把剔除的备用账号放回去补覆盖
				// （它在受限直连上，冷启动出来多半又是裸 429），等 B 恢复
				setAccountProxy(t, env.pool, poolWaitB, egressTestProxy)
				env.cool(t, 90*s, poolWaitB)
				limitDirect(env)
			}, want: []poolWaitWant{servedAt(90*s, 0, 90*s)}},
		{name: "越过之后另一个出口上唯一的账号在这次尝试里失败，照常换号", kinds: poolWaitKinds[1:], warm: []string{poolWaitA, poolWaitB}, exact: true,
			reply: func(call poolWaitCall) (time.Duration, error) {
				// A 在受限直连上 36 秒裸 429；B 在另一个出口上 40 秒恢复，第一次 1 秒裸 429，第二次成功
				switch {
				case call.account == poolWaitA:
					return 36 * s, bareRateFailure()
				case call.index == 1:
					return s, bareRateFailure()
				}
				return 0, nil
			}, setup: func(t *testing.T, env *poolWaitEnv) {
				// B 在这次尝试里已排除：避开受限出口没有可用的，照常换号到 A（与不避开时相同），A 失败后 B 恢复、接上
				setAccountProxy(t, env.pool, poolWaitB, egressTestProxy)
				env.cool(t, 40*s, poolWaitB)
				limitDirect(env)
			}, want: []poolWaitWant{servedAt(82*s, 0, 40*s, 46*s, 82*s)}},
		{name: "这一轮另一个出口上的账号失败过、换号用完，下一轮只用它", kinds: poolWaitKinds[1:], warm: []string{poolWaitA, poolWaitB, poolWaitC}, exact: true,
			reply: func(call poolWaitCall) (time.Duration, error) {
				// A、C 在受限直连上各 12 秒裸 429；B 在另一个出口上第一次 1 秒裸 429、之后成功。这一轮最后一次选号排除了 A、B，下一轮从头选号：
				// 仍算 B（不按这一次的排除），等它恢复（43 秒）接上
				switch {
				case call.account == poolWaitB && call.index == 1:
					return s, bareRateFailure()
				case call.account == poolWaitB:
					return 0, nil
				}
				return 12 * s, bareRateFailure()
			}, setup: func(t *testing.T, env *poolWaitEnv) {
				setAccountProxy(t, env.pool, poolWaitB, egressTestProxy)
				limitDirect(env)
			}, want: []poolWaitWant{servedAt(43*s, 0, 12*s, 13*s, 43*s)}},
		{name: "越过之后接着等另一个出口上的账号，最多等到越过时的期限", kinds: poolWaitKinds[1:], reply: switchA, warm: []string{poolWaitA, poolWaitB},
			exact: true, setup: func(t *testing.T, env *poolWaitEnv) {
				// 36 秒越过时 B 在 2 分 30 秒恢复（2 分钟之内）；40 秒时 B 的冷却延到 2 分 40 秒，晚于越过时的期限（2 分 36 秒）：不再接着等，
				// 响应头还没写出（50 秒），照原规则 HTTP 429
				setAccountProxy(t, env.pool, poolWaitB, egressTestProxy)
				env.cool(t, 150*s, poolWaitB)
				limitDirect(env)
				go func() {
					time.Sleep(40 * s)
					env.cool(t, 120*s, poolWaitB)
				}()
			}, want: []poolWaitWant{httpEnd(429, 46*s, "均在冷却", 0)}},
		{name: "越过之后另一个出口上唯一的备用账号现场启动失败，照常用受限出口上的账号", kinds: poolWaitKinds[1:], reply: switchA,
			warm: []string{poolWaitA}, standby: []string{poolWaitC}, launch: 2 * s, failLaunch: []string{poolWaitC}, exact: true,
			setup: func(t *testing.T, env *poolWaitEnv) {
				// 越过时看不出 C 会启动失败（已知的局限，与不避开时相同：之后照常用 A，响应头 50 秒写出，3 分 8 秒在流内失败）；C 启动失败之后
				// 避开没有可用的，不因只剩启动失败的 C 而空等到最晚一轮
				setAccountProxy(t, env.pool, poolWaitC, egressTestProxy)
				limitDirect(env)
			}, want: []poolWaitWant{streamEnd(188*s, primaryQuotaReasonNoWarm, 0, 46*s, 94*s, 152*s)}},
		{name: "同上、备用账号 90 秒恢复，等到它", kinds: poolWaitKinds[1:], warm: switchTestIDs(3),
			standby: []string{poolWaitC}, launch: 2 * s, exact: true, reply: func(call poolWaitCall) (time.Duration, error) {
				if call.account == poolWaitC {
					return 0, nil
				}
				return 12 * s, bareRateFailure()
			}, setup: func(t *testing.T, env *poolWaitEnv) {
				setAccountProxy(t, env.pool, poolWaitC, egressTestProxy)
				env.cool(t, 90*s, poolWaitC)
				limitDirect(env)
			}, want: []poolWaitWant{servedAt(92*s, 0, 12*s, 24*s, 92*s)}},
	}))
}

// TestPoolWaitEgressOutsidePooled 受限的是 IP 池端口用完时退回的默认代理：由 IP 池分配出口的备用账号启动时池另分端口（与 filterLimitedStandby、
// 冷启动闸门一致），越过之后现场启动它接上；不由 IP 池分配出口的同一个账号在受限代理上，不越过
func TestPoolWaitEgressOutsidePooled(t *testing.T) {
	const s = time.Second
	const proxy = "http://203.0.113.9:3128"
	const fixed, held, standby = poolWaitA, poolWaitB, poolWaitC
	for _, mode := range []string{"IP 池分配出口", "不经 IP 池", "已启动的也由 IP 池分配出口"} {
		pooled := mode != "不经 IP 池"
		for _, kind := range poolWaitKinds[1:] {
			name := mode + "/" + kind.String()
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					// fixed 固定在默认代理上（判定限流）、36 秒裸 429；held 占着 IP 池唯一的端口、这个模型冷却 3 小时
					// 最后一种：fixed 自己也由 IP 池分配出口（端口被 held 占着、退回默认代理），没有备用账号：已启动的 Worker 出口就是现在挂着的，不越过
					standbyIDs := []string{standby}
					if mode == "已启动的也由 IP 池分配出口" {
						standbyIDs = nil
					}
					env := newPoolWaitEnv(t, kind, replyAccount(fixed, 36*s, bareRateFailure), []string{fixed, held}, standbyIDs, 2*s)
					env.pool.SetGlobalProxy(proxy)
					if standbyIDs != nil {
						setAccountProxy(t, env.pool, fixed, proxy)
					}
					if !pooled {
						setAccountProxy(t, env.pool, standby, proxy)
					}
					ipPool, _ := newTestProxyPool(t, newProxyPoolTestClock(), "", "")
					ipPool.configure(staticProxyPool(10001, 10001), proxy, 2)
					ipPool.attach(env.pool)
					env.service.workers.proxyPool = ipPool
					worker := ipPool.acquire(held, held, proxyPoolKindWorker, "held", "")
					worker.attach(&fakeProxyCloser{})
					defer worker.release()
					env.cool(t, 3*time.Hour, held)
					env.service.egress = newEgressGuard(env.pool, env.service.requests)
					env.service.egress.forceVerdictForTest(aistudio.EgressKey(proxy), egressVerdict{
						Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "代理", RetryAt: time.Now().Add(s),
					})
					result := env.post(t, t.Context(), "gemini+tool")
					want := servedAt(41*s, 0, 41*s)
					if !pooled {
						want = httpEnd(429, 36*s, primaryQuotaReasonNoWarm, 0)
					}
					if standbyIDs == nil {
						want = httpEnd(429, 36*s, primaryQuotaReasonCooling, 0)
					}
					want.check(t, env, result)
				})
			})
		}
	}
}

// TestPoolWaitEgressOutsideExtra 只能由补充池服务的请求（默认地址的付费模型）：借出的三个 Worker 在受限直连上各 12 秒裸 429、限流换号用完；
// 第四个在另一个出口上 45 秒恢复时越过、只借它（没借出时扩容冷启动它），恢复时接上；也在直连上时照原规则 36 秒 HTTP 429
func TestPoolWaitEgressOutsideExtra(t *testing.T) {
	const s = time.Second
	lent := []string{"egress-pro-x1@example.com", "egress-pro-x2@example.com", "egress-pro-x3@example.com"}
	spare := "egress-pro-y@example.com"
	// cold 为没借出的直连成员（只在“没借出”一种里有）：避开受限出口时补充池扩容不冷启动它
	cold := "egress-pro-x4@example.com"
	for _, mode := range []string{"另一个出口上的 Worker 45 秒恢复", "都在直连上", "另一个出口上的账号没借出、45 秒恢复"} {
		other := mode != "都在直连上"
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				unlent := mode == "另一个出口上的账号没借出、45 秒恢复"
				all := append(append([]string(nil), lent...), spare)
				if unlent {
					all = append(all, cold)
				}
				warm := 4
				if unlent {
					// 补充池只预热前三个，第四个没启动：只能由补充池服务的请求整个补充池都可以借，热 Worker 不够时借用通道冷启动它
					warm = 3
				}
				env := newBorrowEnvFor(t, 20*time.Minute, []string{"egress-n-a@example.com"}, nil, all, warm, 6)
				if other {
					setAccountProxy(t, env.pool, spare, egressTestProxy)
				}
				env.cool(t, all...)
				env.promote(t, "egress-n-a@example.com")
				if unlent {
					env.lend(t, lent...)
				} else {
					env.lend(t, all...)
				}
				reply := func(call poolWaitCall) (time.Duration, error) {
					if call.account == spare {
						return 0, nil
					}
					return 12 * s, bareRateFailure()
				}
				waitEnv := &poolWaitEnv{service: env.service, pool: env.pool, kind: poolWaitOther, model: borrowPaidModel,
					upstream: &poolWaitUpstream{reply: reply, startedAt: time.Now()}}
				env.service.service = waitEnv.upstream
				env.service.timeout.Store(int64(poolWaitTimeout))
				env.service.quotaJitter = func() time.Duration { return 0 }
				env.service.waitJitter = func(time.Duration) time.Duration { return 0 }
				env.service.setOtherQueueWait(poolWaitLimit)
				coolModelFor(t, env.pool, spare, borrowPaidModel, 45*s)
				env.service.egress = newEgressGuard(env.pool, env.service.requests)
				env.service.egress.forceVerdictForTest("", egressVerdict{
					Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s),
				})
				result := waitEnv.post(t, t.Context(), "gemini+tool")
				if other {
					// 越过之后只借另一个出口上的（见 poolWait.avoids），它 45 秒恢复（没借出的由补充池扩容冷启动）时就接上，不再发往直连
					if !result.served() || result.endAt != 45*s || len(waitEnv.upstream.times()) != 4 {
						t.Fatalf("status=%d 结束=%s 有内容=%v 发送=%v 错误=%q，期望越过、45 秒借另一个出口上的 Worker 接上",
							result.status, result.endAt, result.served(), waitEnv.upstream.times(), result.entry.Error)
					}
					return
				}
				if result.served() || result.status != 429 || result.endAt != 36*s {
					t.Fatalf("status=%d 结束=%s 有内容=%v 错误=%q，期望 36 秒 HTTP 429", result.status, result.endAt, result.served(), result.entry.Error)
				}
			})
		})
	}
}

// TestPoolWaitEgressOutsideNextSelection 越不越过按下一轮选号的候选判断：流式优先 Playground 不等待的那一次只在 Playground 里选号，受限直连上只有
// Playground 账号、另一个出口上只有 Build 账号时，下一轮不限通道照样用得上 Build 账号，不算受限；Build 账号也在直连上时才算
func TestPoolWaitEgressOutsideNextSelection(t *testing.T) {
	for _, proxied := range []bool{true, false} {
		service, pool, _ := streamChannelService(t, []string{streamPlaygroundA}, []string{streamBuildA}, nil)
		if proxied {
			setAccountProxy(t, pool, streamBuildA, egressTestProxy)
		}
		service.setOtherQueueWait(time.Minute)
		service.egress = newEgressGuard(pool, service.requests)
		service.egress.forceVerdictForTest("", egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(time.Minute)})
		request := aistudio.GenerateRequest{ID: "next-selection", Model: streamTestModel, Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}}}
		ctx, release := service.withPoolWait(service.lifecycle, service.lifecycle, request)
		pw := poolWaitFrom(ctx)
		budget := pw.requestBudget(func() *leaseWaitBudget { return service.requestBudget(streamTestModel, aistudio.PoolScopeNormal) })
		pw.attach(budget)
		lease, err := service.acquireWarmLeaseNow(withLeaseWaitBudget(ctx, budget), aistudio.AccountSelection{
			ModelID: streamTestModel, Method: "generateContent", PlaygroundFirst: true,
		}, nil)
		if err == nil {
			_ = lease.Release()
		}
		if blocked := pw.egressBlocked(time.Now()); blocked == proxied {
			t.Errorf("Build 账号在另一个出口上=%v：出口受限=%v，期望 %v（选号错误 %v）", proxied, blocked, !proxied, err)
		}
		release()
	}
}

// TestPoolWaitEgressResume 越过之后避开受限出口、没发往上游、只因未受限出口上的候选还在冷却结束的一轮，在越过时的期限之内接着等；这一轮发往过上游、
// 不避开、那边已没有接得上的候选、超过期限或不是冷却原因时照原规则结束
func TestPoolWaitEgressResume(t *testing.T) {
	const s = time.Second
	synctest.Test(t, func(t *testing.T) {
		env := newPoolWaitEnv(t, poolWaitNormal, replyOK, []string{poolWaitA}, nil, 0)
		limitDirect(env)
		request := aistudio.GenerateRequest{ID: "resume", Model: env.model, Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}}}
		ctx, release := env.service.withPoolWait(t.Context(), t.Context(), request)
		defer release()
		base := *poolWaitFrom(ctx)
		now := time.Now()
		outside := []string{poolWaitB}
		cooling := func(until time.Duration) error { return &aistudio.AllCoolingError{Until: now.Add(until)} }
		for _, row := range []struct {
			name   string
			change func(pw *poolWait)
			err    error
			want   bool
		}{
			{name: "接着等", change: func(*poolWait) {}, err: cooling(60 * s), want: true},
			{name: "这一轮发往过上游", change: func(pw *poolWait) { pw.sent = true }, err: cooling(60 * s)},
			{name: "不避开", change: func(pw *poolWait) { pw.avoid = false }, err: cooling(60 * s)},
			{name: "那边已没有接得上的候选", change: func(pw *poolWait) { outside = nil }, err: cooling(60 * s)},
			{name: "恢复晚于越过时的期限", change: func(*poolWait) {}, err: cooling(90 * s)},
			{name: "不是冷却原因", change: func(*poolWait) {}, err: &aistudio.ModelOverloadedError{Until: now.Add(10 * s)}},
		} {
			outside = []string{poolWaitB}
			pw := base
			pw.followUp, pw.crossed, pw.avoid, pw.rounds, pw.place, pw.attached = true, true, true, 1, true, true
			pw.line, pw.lastTurn, pw.crossUntil = now.Add(-5*s), now.Add(10*time.Minute), now.Add(80*s)
			pw.outside = func(map[string]struct{}, time.Time) []string { return outside }
			row.change(&pw)
			if _, ok := pw.again(row.err); ok != row.want {
				t.Errorf("%s：再来一轮=%v，期望 %v", row.name, ok, row.want)
			}
		}
	})
}
