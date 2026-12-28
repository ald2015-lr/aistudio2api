package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 等每日额度重置（pool_wait.go 的 nearReset、awaitReset）的测试：与 pool_wait_test.go 相同的环境，真实的 API 处理与选号代码、假上游、假时钟，
// 请求从重置之前 reset 开始

// coolToReset 让账号对这个模型冷却到每日额度重置
func coolToReset(accountIDs ...string) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) {
		env.cool(t, time.Until(aistudio.NextQuotaDay(time.Now())), accountIDs...)
	}
}

// both 依次做几步准备
func both(steps ...func(*testing.T, *poolWaitEnv)) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) {
		for _, step := range steps {
			step(t, env)
		}
	}
}

// outsidePool 把账号改到请求用不到的号池：Ultra 请求为免费账号，其余为 Ultra 账号
func outsidePool(accountID string) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) {
		tier := aistudio.BenefitTierUltra
		if env.kind == poolWaitUltra {
			tier = aistudio.BenefitTierFree
		}
		if err := env.pool.SetCatalog(accountID, tier, []aistudio.Model{{
			ID: env.model, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true},
		}}); err != nil {
			t.Fatal(err)
		}
	}
}

// quotaGoneFailure 为没有给出恢复时间的每日限额：账号冷却到每日额度重置
func quotaGoneFailure() error {
	return &aistudio.RPCError{
		Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "You exceeded your current quota",
		Metadata: map[string]string{"quota_limit": "GenerateRequestsPerDayPerProjectPerModel-FreeTier"},
	}
}

// TestPoolWaitResetCooling 候选全部冷却、每日额度重置就在眼前：新问题最多提前 3 分钟、工具续调最多提前 5 分钟等到重置，用同一个模型再来一轮；重置早于
// 分界线 5 秒以上的不占位（占位已满也等），否则要占位。更早就开始等、不是冷却到重置的、别的号池的账号都照旧立即以 HTTP 429 结束
func TestPoolWaitResetCooling(t *testing.T) {
	const s, m = time.Second, time.Minute
	one, two := []string{poolWaitA}, []string{poolWaitA, poolWaitB}
	ultra, others := poolWaitKinds[:1], poolWaitKinds[1:]
	refused := []poolWaitWant{httpEnd(429, 0, "可用账户均在冷却")}
	all := coolToReset(two...)
	rows := []poolWaitRow{
		{name: "39 秒，占位已满", kinds: ultra, reset: 39 * s, setup: full(all), want: []poolWaitWant{servedAt(39*s, 39*s)}, logged: []string{
			"Ultra 主用模型候选全部冷却，" + poolWaitEnding + " | 最早恢复=39s", "每日额度 39s 后重置，39s 后再试（等恢复）| 原因=候选全部冷却"}},
		{name: "40 秒", kinds: ultra, reset: 40 * s, setup: all, want: []poolWaitWant{servedAt(40*s, 40*s)}},
		{name: "40 秒，占位已满", kinds: ultra, reset: 40 * s, setup: full(all), want: refused,
			logged: []string{"每日额度 40s 后重置，占位已满，不再试 | 原因=候选全部冷却 | 占位=100/1"}},
		{name: "40 秒，原地等", kinds: others, reset: 40 * s, setup: full(all), want: []poolWaitWant{servedAt(40*s, 40*s)}},
		{name: "2 分钟", reset: 2 * m, setup: all, want: []poolWaitWant{servedAt(2*m, 2*m)},
			logged: []string{"每日额度 2m0s 后重置，2m0s 后再试（等恢复）| 原因=候选全部冷却"}},
		{name: "3 分钟", reset: 3 * m, setup: all, want: []poolWaitWant{servedAt(3*m, 3*m)}},
		{name: "3 分 1 秒", reset: 3*m + s, setup: all, want: refused},
		{name: "4 分钟", reset: 4 * m, setup: all, want: refused},
		{name: "2 分钟，3 小时才恢复", reset: 2 * m, setup: coolFor(3*time.Hour, two...), want: refused},
		{name: "2 分钟，冷却到重置前 2 秒", reset: 2 * m, setup: coolFor(2*m-2*s, two...), want: refused},
		{name: "2 分钟，冷却到重置后 1 秒", reset: 2 * m, setup: coolFor(2*m+s, two...), want: []poolWaitWant{servedAt(2*m+s, 2*m+s)}},
		{name: "2 分钟，冷却到重置后 2 秒", reset: 2 * m, setup: coolFor(2*m+2*s, two...), want: refused},
		{name: "2 分钟，冷却到重置的在别的号池", reset: 2 * m, setup: both(outsidePool(poolWaitB), coolToReset(poolWaitB), coolFor(3*time.Hour, poolWaitA)), want: refused},
		{name: "2 分钟，另有 70 秒的短冷却", reset: 2 * m, setup: both(coolFor(70*s, poolWaitA), coolToReset(poolWaitB)), want: []poolWaitWant{servedAt(2*m, 2*m)}},
		{name: "2 分钟，之后一直忙", kinds: ultra, reset: 2 * m, setup: both(allBusy(two...), all),
			want: []poolWaitWant{streamEnd(14*m, "上限 14m0s，总耗时 14m0s，第 2 次尝试，最后等待原因：账号全部忙碌")}},
		{name: "30 秒，之后一直忙", kinds: ultra, reset: 30 * s, setup: both(allBusy(two...), all),
			want: []poolWaitWant{httpEnd(429, 45*s, "上限 45s，总耗时 45s，第 2 次尝试，最后等待原因：账号全部忙碌")}},
		{name: "2 分钟，REQUEST_TIMEOUT 2.5 分钟", kinds: ultra, reset: 2 * m, setup: both(all, requestTimeout(150*s)), want: refused},
		{name: "2 分钟，REQUEST_TIMEOUT 3 分钟", kinds: ultra, reset: 2 * m, setup: both(all, requestTimeout(3*m)), want: []poolWaitWant{servedAt(2*m, 2*m)}},
		{name: "2 分钟，配置的上限 60 秒", reset: 2 * m, setup: both(all, queueLimit(m)), want: refused},
		{name: "2 分钟，不排队", kinds: poolWaitKinds[:2], reset: 2 * m, setup: both(all, queueLimit(0)), want: refused},
		{name: "2 分钟，等人工验证", reset: 2 * m, setup: both(verifyParked(0, poolWaitA), verifyParked(0, poolWaitB)), want: []poolWaitWant{httpEnd(503, 0, "验证")}},
	}
	for index := range rows {
		rows[index].reply, rows[index].warm = replyOK, two
	}
	runPoolWaitRows(t, rows)
	followUps := []poolWaitRow{
		{name: "续调，35 秒", setup: full(all), reset: 35 * s, want: []poolWaitWant{servedAt(35*s, 35*s)}},
		{name: "续调，39 秒，占位已满", kinds: ultra, setup: full(all), reset: 39 * s, want: []poolWaitWant{servedAt(39*s, 39*s)},
			logged: []string{"每日额度 39s 后重置，39s 后再试（等恢复）| 原因=候选全部冷却"}},
		{name: "续调，40 秒，占位已满", kinds: ultra, setup: full(all), reset: 40 * s, want: refused},
		{name: "续调，5 分钟", setup: all, reset: 5 * m, want: []poolWaitWant{servedAt(5*m, 5*m)},
			logged: []string{"每日额度 5m0s 后重置，5m0s 后再试（等恢复）| 原因=候选全部冷却"}},
		{name: "续调，5 分 1 秒", setup: all, reset: 5*m + s, want: refused},
		{name: "续调，2 分钟，另有 70 秒的短冷却", setup: both(coolFor(70*s, poolWaitA), coolToReset(poolWaitB)), reset: 2 * m, want: []poolWaitWant{servedAt(2*m, 2*m)}},
	}
	for index := range followUps {
		followUps[index].reply, followUps[index].warm = replyOK, two
	}
	runPoolWaitRows(t, followUpRows(followUps))
	// 发往过上游之后才全部冷却：A 5 秒后遇到每日限额、冷却到重置，其余候选早已冷却到那时，或者没有其余候选。计入轮数，下一轮用上刚恢复的账号
	gone := replyFirst(5*s, quotaGoneFailure)
	coolB := coolToReset(poolWaitB)
	runPoolWaitRows(t, []poolWaitRow{
		{name: "额度 429 之后", reply: gone, warm: two, setup: coolB, reset: 2 * m, want: []poolWaitWant{servedAt(2*m, 0, 2*m)},
			logged: []string{"每日额度 1m55s 后重置，1m55s 后再试（第 1/3 轮）| 原因=额度不足：" + primaryQuotaReasonCooling, poolWaitEnding + " | 原因=" + primaryQuotaReasonCooling}},
		{name: "额度 429 之后，只有一个账号", reply: gone, warm: one, reset: m, want: []poolWaitWant{servedAt(m, 0, m)},
			logged: []string{"每日额度 55s 后重置，55s 后再试（第 1/3 轮）| 原因=额度不足：" + primaryQuotaReasonNoOther, poolWaitEnding + " | 原因=" + primaryQuotaReasonNoOther}},
		{name: "额度 429 之后，重置只剩 1 秒", kinds: ultra, reply: gone, warm: two, setup: coolB, reset: 6 * s, want: []poolWaitWant{servedAt(10*s, 0, 10*s)}},
		{name: "额度 429 之后，重置在 4 分钟后", reply: gone, warm: two, setup: coolB, reset: 4 * m, want: []poolWaitWant{httpEnd(429, 5*s, primaryQuotaReasonCooling, 0)}},
		{name: "额度换号用完", reply: replyEvery(5*s, quotaGoneFailure), warm: switchTestIDs(9), reset: m, kinds: ultra,
			want: []poolWaitWant{httpEnd(429, 15*s, primaryQuotaReasonLimit, 0, 5*s, 10*s)}, logged: []string{"Ultra 主用模型额度不足，立即返回 429"}},
	})
}

func requestTimeout(timeout time.Duration) func(*testing.T, *poolWaitEnv) {
	return func(_ *testing.T, env *poolWaitEnv) { env.service.timeout.Store(int64(timeout)) }
}

func queueLimit(limit time.Duration) func(*testing.T, *poolWaitEnv) {
	return func(_ *testing.T, env *poolWaitEnv) { env.setLimit(limit) }
}

// TestPoolWaitResetQueued 新问题到了排队截止时间、每日额度重置就在 3 分钟内、那时有已启动的候选恢复时接着排：重置早于分界线 5 秒以上的不占位、最多排到
// 分界线，否则要占位。B 冷却到重置，A 一直忙；备用账号、短冷却、别的号池的账号与出口限速、等额度试探结果都不算，照旧 30 秒时以 HTTP 429 结束
func TestPoolWaitResetQueued(t *testing.T) {
	const s, m = time.Second, time.Minute
	two := []string{poolWaitA, poolWaitB}
	ready := both(allBusy(poolWaitA), coolToReset(poolWaitB))
	refused := []poolWaitWant{httpEnd(429, 30*s, "上限 30s，总耗时 30s，第 1 次尝试，最后等待原因：账号全部忙碌")}
	stayed := "排队超过 30s，继续等待 | 依据=每日额度 "
	rows := []poolWaitRow{
		{name: "39 秒，占位已满", reset: 39 * s, setup: full(ready), want: []poolWaitWant{servedAt(39*s, 39*s)},
			logged: []string{stayed + "9s 后重置 | 原因=账号全部忙碌 | 最晚=45s"}},
		{name: "39 秒，之后仍然忙", reset: 39 * s, setup: full(both(allBusy(two...), coolToReset(poolWaitB))),
			want: []poolWaitWant{httpEnd(429, 45*s, "上限 45s，总耗时 45s，第 1 次尝试，最后等待原因：账号全部忙碌")}},
		{name: "40 秒", reset: 40 * s, setup: ready, want: []poolWaitWant{servedAt(40*s, 40*s)}, logged: []string{stayed + "10s 后重置 | 原因=账号全部忙碌 | 占位=1/1 | 最晚=14m0s"}},
		{name: "40 秒，占位已满", reset: 40 * s, setup: full(ready), want: refused, logged: []string{"模型排队超过 30s，立即返回 429 | 原因=账号全部忙碌", " | 占位=100/1"}},
		{name: "2 分钟", reset: 2 * m, setup: ready, want: []poolWaitWant{servedAt(2*m, 2*m)}, logged: []string{stayed + "1m30s 后重置 | 原因=账号全部忙碌 | 占位=1/1 | 最晚=14m0s"}},
		{name: "2 分钟，之后仍然忙", reset: 2 * m, setup: both(allBusy(two...), coolToReset(poolWaitB)), want: []poolWaitWant{streamEnd(14*m, "上限 14m0s")}},
		{name: "3.5 分钟", reset: 210 * s, setup: ready, want: []poolWaitWant{servedAt(210*s, 210*s)}},
		{name: "3 分 31 秒", reset: 211 * s, setup: ready, want: refused},
		{name: "2 分钟，短冷却", reset: 2 * m, setup: both(allBusy(poolWaitA), coolFor(100*s, poolWaitB)), want: refused},
		{name: "2 分钟，3 小时才恢复", reset: 2 * m, setup: both(allBusy(poolWaitA), coolFor(3*time.Hour, poolWaitB)), want: refused},
		{name: "2 分钟，别的号池的账号", reset: 2 * m, setup: both(outsidePool(poolWaitB), ready), want: refused},
		{name: "2 分钟，REQUEST_TIMEOUT 2.5 分钟", reset: 2 * m, setup: both(ready, requestTimeout(150*s)), want: refused},
		{name: "2 分钟，配置的上限 60 秒", reset: 2 * m, setup: both(ready, queueLimit(m)), want: []poolWaitWant{streamEnd(m, "上限 1m0s")}},
		{name: "2 分钟，主用模型不排队", kinds: poolWaitKinds[:2], reset: 2 * m, setup: both(ready, queueLimit(0)), want: []poolWaitWant{httpEnd(429, 0, "上限 0s")}},
	}
	for index := range rows {
		rows[index].reply, rows[index].warm = replyOK, two
	}
	runPoolWaitRows(t, append(rows,
		poolWaitRow{name: "2 分钟，没有启动的备用账号", reset: 2 * m, reply: replyOK, warm: two[:1], standby: two[1:], launch: s, setup: ready, want: refused},
		poolWaitRow{name: "没有空闲槽位", reset: 2 * m, reply: replyOK, warm: two[:1], standby: two[1:], launch: s, setup: func(t *testing.T, env *poolWaitEnv) {
			noSlot(0)(t, env)
			coolToReset(poolWaitA)(t, env)
		}, want: []poolWaitWant{servedAt(2*m, 2*m)}, logged: []string{"继续等待 | 依据=每日额度 1m30s 后重置 | 原因=" + waitReasonNoSlot}},
		// 出口每分钟一个令牌、下一个在 60 秒时：重置之后同一出口照样限速，照旧 30 秒结束
		poolWaitRow{name: "出口限速", reset: 40 * s, reply: replyOK, warm: []string{poolWaitA, poolWaitB, poolWaitC}, setup: both(egressLimitedAt(0), coolToReset(poolWaitB)),
			want: []poolWaitWant{httpEnd(429, 30*s, "出口限速：")}, logged: []string{"立即返回 429 | 原因=" + waitReasonEgress}},
		poolWaitRow{name: "等额度试探结果", reset: 40 * s, reply: replyOK, warm: two[:1], standby: []string{poolWaitB, poolWaitC}, launch: m, setup: both(probeBusyAt(0), coolToReset(poolWaitA)),
			want: []poolWaitWant{httpEnd(429, 30*s, "最后等待原因："+waitReasonQuotaProbe)}},
	))
}

// TestPoolWaitResetPlaces 重置在占位的时间范围内时占位数另加恢复的槽位数：工具续调看 5 分钟内，响应头已写出的看到最晚一轮为止
func TestPoolWaitResetPlaces(t *testing.T) {
	const s, m = time.Second, time.Minute
	four := switchTestIDs(4)
	setup := func(t *testing.T, env *poolWaitEnv) {
		// 每个账号 4 个槽位：两个账号忙到 2 分钟，另两个冷却到重置
		env.pool.SetPerAccountConcurrency(4)
		busy := four[:2]
		freeAt(2*m, slices.Concat(busy, busy, busy, busy)...)(t, env)
		coolToReset(four[2:]...)(t, env)
	}
	runPoolWaitRows(t, followUpRows([]poolWaitRow{
		{name: "5 分 45 秒", kinds: poolWaitKinds[:1], reply: replyOK, warm: four, reset: 5*m + 45*s, setup: setup, want: []poolWaitWant{servedAt(2*m, 2*m)}, logged: []string{"占位=1/16 | 最晚=14m0s"}},
		{name: "5 分 46 秒", kinds: poolWaitKinds[:1], reply: replyOK, warm: four, reset: 5*m + 46*s, setup: setup, want: []poolWaitWant{servedAt(2*m, 2*m)}, logged: []string{"占位=1/8 | 最晚=14m0s"}},
	}))
	// A 上的尝试 1 分钟后失败：B 忙到 5 分钟，C 冷却到重置。到最晚一轮还有 13 分钟，A、B 两个槽位能轮到 6 个
	committed := both(freeAt(5*m, poolWaitB), coolToReset(poolWaitC))
	three := []string{poolWaitA, poolWaitB, poolWaitC}
	runPoolWaitRows(t, []poolWaitRow{
		{name: "已回 200，14 分钟", kinds: poolWaitKinds[:1], reply: replyFirst(m, forbiddenFailure), warm: three, reset: 14 * m, setup: committed,
			want: []poolWaitWant{servedAt(5*m, 0, 5*m)}, logged: []string{"依据=已回 200 | 原因=账号全部忙碌 | 占位=1/4"}},
		{name: "已回 200，14 分 1 秒", kinds: poolWaitKinds[:1], reply: replyFirst(m, forbiddenFailure), warm: three, reset: 14*m + s, setup: committed,
			want: []poolWaitWant{servedAt(5*m, 0, 5*m)}, logged: []string{"依据=已回 200 | 原因=账号全部忙碌 | 占位=1/3"}},
	})
}

// TestPoolWaitResetShare 6 个账号都冷却到 2 分钟后的重置：等重置的新问题最多 4 个（恢复的槽位的三分之二），多出来的立即以 HTTP 429 结束；余下的留给工具续调，
// 两类合计不超过恢复的 6 个。等到重置的都完成，占位全部归还
func TestPoolWaitResetShare(t *testing.T) {
	for _, kind := range poolWaitKinds {
		t.Run(kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const s, m = time.Second, time.Minute
				beforeReset(2 * m)
				ids := switchTestIDs(6)
				env := newPoolWaitEnv(t, kind, replyOK, ids, nil, 0)
				coolToReset(ids...)(t, env)
				var mu sync.Mutex
				outcome := map[string]int{}
				var group sync.WaitGroup
				post := func(protocol string, count int) {
					for range count {
						group.Go(func() {
							arrivedAt := time.Until(aistudio.NextQuotaDay(time.Now()))
							result := env.postTo(t, t.Context(), env.service, protocol)
							name := fmt.Sprintf("status=%d 结束=%s", result.status, result.endAt)
							switch {
							case result.served() && result.endAt == arrivedAt && result.headerAt == poolWaitHeaderMax:
								name = "等到重置"
							case result.status == http.StatusTooManyRequests && result.endAt == 0:
								name = "立即 429"
							}
							mu.Lock()
							defer mu.Unlock()
							outcome[protocol+" "+name]++
						})
					}
					time.Sleep(s)
				}
				post("gemini", 6)
				post("gemini+tool", 3)
				group.Wait()
				if want := map[string]int{"gemini 等到重置": 4, "gemini 立即 429": 2, "gemini+tool 等到重置": 2, "gemini+tool 立即 429": 1}; fmt.Sprint(outcome) != fmt.Sprint(want) {
					t.Fatalf("结果 = %v，期望 %v", outcome, want)
				}
				expectProgress(t, env.service, "占位已满，不再试 | 原因=候选全部冷却 | 占位=4/4", "占位已满，不再试 | 原因=候选全部冷却 | 占位=6/6")
				env.expectSettled(t)
			})
		})
	}
}

// TestPoolWaitResetProtocols 各入口等重置的规则相同：响应头 50 秒时写出，重置时拿到内容。非流式没有先写出的响应头，同样要占位，一直忙时到最晚一轮以
// HTTP 429 结束
func TestPoolWaitResetProtocols(t *testing.T) {
	const m = time.Minute
	for protocol := range poolWaitBodies {
		run := func(name string, setup func(*testing.T, *poolWaitEnv), want poolWaitWant) {
			t.Run(protocol+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					beforeReset(2 * m)
					env := newPoolWaitEnv(t, poolWaitUltra, replyOK, []string{poolWaitA}, nil, 0)
					setup(t, env)
					want.check(t, env, env.post(t, t.Context(), protocol))
				})
			})
		}
		served := servedAt(2*m, 2*m)
		if protocol == "gemini-once" {
			served.headerAt = 2 * m
			run("之后一直忙", both(allBusy(poolWaitA), coolToReset(poolWaitA)), httpEnd(429, 14*m, "上限 14m0s，总耗时 14m0s"))
		}
		run("2 分钟", coolToReset(poolWaitA), served)
	}
}

// TestPoolWaitResetExcluded 不套用的照旧立即结束：指定账号的请求、MODEL_FALLBACKS 改用的目标模型；源模型先照常交给 MODEL_FALLBACKS，目标不可用时
// 才等重置，目标不再调用第二次
func TestPoolWaitResetExcluded(t *testing.T) {
	const s, m = time.Second, time.Minute
	for _, kind := range poolWaitKinds {
		t.Run("指定账号/"+kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				beforeReset(2 * m)
				env := newPoolWaitEnv(t, kind, replyOK, []string{poolWaitA, poolWaitB}, nil, 0)
				coolToReset(poolWaitA, poolWaitB)(t, env)
				httpEnd(429, 0, "冷却").check(t, env, env.postTo(t, t.Context(), poolWaitPinned{env.service}, "gemini"))
			})
		})
	}
	for name, failure := range map[string]error{"改用成功": nil, "目标不可用": targetGoneFailure()} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				beforeReset(2 * m)
				env := poolWaitFallbackEnv(t, func(call poolWaitCall) (time.Duration, error) {
					if call.model == fallbackTarget {
						return s, failure
					}
					return 0, nil
				}, poolWaitA)
				coolToReset(poolWaitA)(t, env)
				result := env.post(t, t.Context(), "gemini")
				want, source := s, 0
				if failure != nil {
					want, source = 2*m, 1
				}
				if !result.served() || result.endAt != want || env.upstream.count(fallbackTarget) != 1 || env.upstream.count(fallbackSource) != source {
					t.Fatalf("status=%d 结束=%s 目标 %d 次 源 %d 次 错误=%q，期望 %s 完成", result.status, result.endAt,
						env.upstream.count(fallbackTarget), env.upstream.count(fallbackSource), result.entry.Error, want)
				}
				env.expectSettled(t)
			})
		})
	}
}

// TestPoolWaitResetHoldsAgain 目标模型不可用之后等重置的新问题重新扣住响应头：重置早于分界线、不占位的仍以 HTTP 状态结束，不在目标模型自己的等待（排队上限
// 10 秒加 5 秒）到时先回 200
func TestPoolWaitResetHoldsAgain(t *testing.T) {
	const s = time.Second
	synctest.Test(t, func(t *testing.T) {
		beforeReset(39 * s)
		env := poolWaitFallbackEnv(t, func(call poolWaitCall) (time.Duration, error) {
			if call.model == fallbackTarget {
				return s, targetGoneFailure()
			}
			return s, quotaGoneFailure()
		}, poolWaitA)
		setUltraPrimaryModels(env.service, []string{fallbackSource, fallbackTarget}, 10*s)
		coolToReset(poolWaitA)(t, env)
		httpEnd(429, 40*s, primaryQuotaReasonNoOther, 0, 39*s).check(t, env, env.post(t, t.Context(), "gemini"))
	})
}

// TestPoolWaitResetHeldPlace 已持有占位的请求排队期间遇到候选全部冷却、改为等重置时沿用那个占位，不另取一个：新问题在排队上限、工具续调在分界线取到占位，
// 47 秒时最后一个账号也冷却到重置
func TestPoolWaitResetHeldPlace(t *testing.T) {
	const s, m = time.Second, time.Minute
	for _, protocol := range []string{"gemini", "gemini+tool"} {
		runPoolWaitRows(t, []poolWaitRow{{
			name: protocol, protocol: protocol, kinds: poolWaitKinds[:1], reset: 2 * m, reply: replyOK, warm: []string{poolWaitA, poolWaitB},
			setup: func(t *testing.T, env *poolWaitEnv) {
				coolToReset(poolWaitB)(t, env)
				release := holdLease(t, env.pool, poolWaitA)
				timer := time.AfterFunc(47*s, func() {
					coolToReset(poolWaitA)(t, env)
					release()
				})
				t.Cleanup(func() { timer.Stop() })
			}, want: []poolWaitWant{servedAt(2*m, 2*m)}, logged: []string{"继续等待 | 依据=", "每日额度 1m13s 后重置，1m13s 后再试（等恢复）| 原因=候选全部冷却"},
		}})
	}
}

// TestPoolWaitResetCandidates 恢复的槽位只数这次选号能用的账号：固定账户（绑定文件、Worker 重建后的重放）的选号不看别的账号，限定账号集合的只看集合里的
func TestPoolWaitResetCandidates(t *testing.T) {
	const s, m = time.Second, time.Minute
	for name, test := range map[string]struct {
		selection aistudio.AccountSelection
		waits     bool
	}{
		"不限定":        {waits: true},
		"固定账户":       {selection: aistudio.AccountSelection{AccountID: poolWaitA}},
		"集合里没有要恢复的":  {selection: aistudio.AccountSelection{AllowedAccountIDs: []string{poolWaitA, poolWaitC}}},
		"集合里有要恢复的":   {selection: aistudio.AccountSelection{AllowedAccountIDs: []string{poolWaitA, poolWaitB}}, waits: true},
		"换号时排除的账号照数": {selection: aistudio.AccountSelection{ExcludedAccountIDs: []string{poolWaitB}}, waits: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				beforeReset(2 * m)
				env := newPoolWaitEnv(t, poolWaitUltra, replyOK, []string{poolWaitA, poolWaitB, poolWaitC}, nil, 0)
				both(freeAt(3*m, poolWaitA, poolWaitC), coolToReset(poolWaitB))(t, env)
				ctx, cancel := context.WithTimeout(aistudio.ContextWithPoolScope(env.service.lifecycle, aistudio.PoolScopeUltra), poolWaitTimeout)
				defer cancel()
				ctx, release := env.service.withPoolWait(ctx, ctx, aistudio.GenerateRequest{Model: env.model})
				defer release()
				pw := poolWaitFrom(ctx)
				budget := pw.requestBudget(func() *leaseWaitBudget { return env.service.requestBudget(env.model, aistudio.PoolScopeUltra) })
				pw.attach(budget)
				selection := test.selection
				selection.ModelID, selection.Method, selection.Pool = env.model, "generateContent", aistudio.PoolScopeUltra
				startedAt := time.Now()
				lease, err := env.service.acquireWarmLease(withLeaseWaitBudget(ctx, budget), selection)
				if lease != nil {
					_ = lease.Release()
				}
				var busy *aistudio.CapacityBusyError
				if elapsed := time.Since(startedAt); test.waits && (err != nil || elapsed < 2*m) || !test.waits && (!errors.As(err, &busy) || elapsed != 30*s) {
					t.Fatalf("%s 后 err=%v，等重置应为 %v", elapsed, err, test.waits)
				}
			})
		})
	}
}

// TestPoolWaitResetJitter 等重置的一轮随机延后 2 秒以内（其余 0.5 秒），不论响应头写没写出；延后不影响要不要占位
func TestPoolWaitResetJitter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const s, m = time.Second, time.Minute
		for _, test := range []struct {
			name      string
			reset     time.Duration
			until     time.Duration
			followUp  bool
			committed bool
			spread    time.Duration
			place     bool
		}{
			{"新问题", 39 * s, 39 * s, false, false, poolWaitResetJitter, false},
			{"新问题，占位", 2 * m, 2 * m, false, false, poolWaitResetJitter, true},
			{"新问题，晚 0.5 秒恢复", 39 * s, 39*s + 500*time.Millisecond, false, false, poolWaitResetJitter, false},
			{"新问题，早 0.5 秒恢复", 39 * s, 38*s + 500*time.Millisecond, false, false, poolWaitResetJitter, false},
			{"新问题，另有短冷却", 39 * s, 20 * s, false, false, poolWaitResetJitter, false},
			{"新问题，其余 3 小时后才恢复", 39 * s, 3 * time.Hour, false, false, poolWaitResetJitter, false},
			{"工具续调，20 秒", 20 * s, 20 * s, true, false, poolWaitResetJitter, false},
			{"工具续调，短冷却", 2 * m, 20 * s, true, false, poolWaitJitter, false},
			{"已回 200", 2 * m, 2 * m, false, true, poolWaitResetJitter, true},
			{"已回 200，短冷却", 2 * m, m, false, true, poolWaitJitter, true},
		} {
			beforeReset(test.reset)
			var spreads []time.Duration
			hold := aistudio.NewStreamStartHold()
			limit := poolWaitHeaderMax
			if test.committed {
				limit = 0
			}
			now := time.Now()
			hold.SetSchedule(now, limit)
			pw := &poolWait{
				service: &trackedService{waitJitter: func(spread time.Duration) time.Duration {
					spreads = append(spreads, spread)
					return spread - time.Millisecond
				}},
				followUp: test.followUp, hold: hold, attached: true, startedAt: now, line: now.Add(45 * s), lastTurn: now.Add(14 * m),
				recovering: func(time.Time) int { return 3 }, note: func(string) {},
			}
			at, ok := pw.again(&aistudio.AllCoolingError{Until: now.Add(test.until)})
			// 恢复时间与重置只差不到 1 秒时等到较晚的一个，其余的照它（新问题只等重置）
			start := test.until
			if near := (test.until - test.reset).Abs() <= s; near || !test.followUp && !test.committed {
				start = test.reset
				if near {
					start = max(test.reset, test.until)
				}
			}
			want := now.Add(start + test.spread - time.Millisecond)
			if !ok || !at.Equal(want) || !slices.Equal(spreads, []time.Duration{test.spread}) || pw.place != test.place {
				t.Errorf("%s：%v 后（ok=%v）延后上限 %v 占位=%v，期望 %v 后、上限 %s、占位=%v", test.name, at.Sub(now), ok, spreads, pw.place, want.Sub(now), test.spread, test.place)
			}
			// 延后之后晚于最晚一轮的不来，也不留下占位
			pw.release()
			pw.lastTurn = want.Add(-time.Millisecond)
			if _, ok := pw.again(&aistudio.AllCoolingError{Until: now.Add(test.until)}); ok || pw.place {
				t.Errorf("%s：延后到最晚一轮之后仍再来一轮（占位=%v）", test.name, pw.place)
			}
		}
	})
}

// TestPoolWaitResetBound 不占位地等重置的新问题：排队截止时间不早于分界线，抵扣算出来更晚时照抵扣；没有恢复的候选、重置已过时不等
func TestPoolWaitResetBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const s, m = time.Second, time.Minute
		beforeReset(39 * s)
		now, back := time.Now(), 2
		pw := &poolWait{service: &trackedService{}, startedAt: now, line: now.Add(45 * s), lastTurn: now.Add(14 * m), attached: true, note: func(string) {},
			recovering: func(time.Time) int { return back }}
		pw.budget = &leaseWaitBudget{limit: poolWaitLimit, startedAt: now, pw: pw}
		tracker := &primaryQuotaTracker{pw: pw}
		if tracker.endingCooled() != quotaEndRerun || tracker.ending() != quotaEndReturn {
			t.Fatal("重置就在眼前时只有候选全部冷却的结尾写可能稍后再试")
		}
		if tracker.fallback = true; tracker.endingCooled() != quotaEndFallback {
			t.Fatal("还要交给 MODEL_FALLBACKS 时照原来的写")
		}
		tracker.fallback = false
		if back = 0; tracker.endingCooled() != quotaEndReturn || pw.stay("账号全部忙碌") {
			t.Fatal("没有候选恢复时不等")
		}
		back = 2
		if (&primaryQuotaTracker{}).endingCooled() != quotaEndReturn {
			t.Fatal("没有等待状态时照原来的写")
		}
		if base := now.Add(30 * s); !pw.bound(base).Equal(base) || pw.rebound() {
			t.Fatal("还没等重置时截止时间不变")
		}
		if !pw.stay("账号全部忙碌") || pw.place || !pw.rebound() {
			t.Fatal("重置早于分界线 5 秒以上时应不占位地等")
		}
		if early, late := now.Add(30*s), now.Add(48*s); !pw.bound(early).Equal(pw.line) || !pw.bound(late).Equal(late) {
			t.Fatal("截止时间应取分界线与抵扣算出来的较晚者")
		}
		time.Sleep(45 * s)
		if pw.stay("账号全部忙碌") || pw.resetNear(time.Now()) {
			t.Fatal("重置过后不再等")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := pw.pause(ctx, time.Now().Add(m), &aistudio.AllCoolingError{ModelID: testRuntimeModel, Until: time.Now().Add(m)})
		if !errors.Is(err, context.Canceled) || !strings.HasPrefix(err.Error(), "等每日额度重置，等待再试 0s 后请求结束（上一轮：") {
			t.Fatalf("err=%v，期望写明在等每日额度重置", err)
		}
	})
}

// TestPoolWaitResetCancel 占位等重置时客户端断开：立即按取消结束（499），占位归还，不再发往上游
func TestPoolWaitResetCancel(t *testing.T) {
	const m = time.Minute
	for name, setup := range map[string]func(*testing.T, *poolWaitEnv){
		"候选全部冷却": coolToReset(poolWaitA, poolWaitB), "排队": both(allBusy(poolWaitA), coolToReset(poolWaitB)),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				beforeReset(2 * m)
				env := newPoolWaitEnv(t, poolWaitUltra, replyOK, []string{poolWaitA, poolWaitB}, nil, 0)
				setup(t, env)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				timer := time.AfterFunc(m, cancel)
				defer timer.Stop()
				result := env.post(t, ctx, "gemini")
				if result.endAt != m || result.entry.Status != 499 || len(env.upstream.times()) != 0 {
					t.Fatalf("结束=%s 访问日志 status=%d error=%q，期望断开时立即按 499 结束", result.endAt, result.entry.Status, result.entry.Error)
				}
				env.expectSettled(t)
			})
		})
	}
}

// TestPoolWaitResetArrivals 全部账号的当日额度在重置前就用完：重置前 6 分钟起每 10 秒来一个请求、四个里有一个是工具续调，每次占 60 秒。没有一个在流内失败；
// 早于各自等待范围的照旧立即以 HTTP 429 结束，最后 3 分钟的新问题等到占位上限为止，5 分钟内的工具续调全部完成
func TestPoolWaitResetArrivals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const s, m = time.Second, time.Minute
		beforeReset(6 * m)
		ids := switchTestIDs(6)
		env := newPoolWaitEnv(t, poolWaitUltra, func(poolWaitCall) (time.Duration, error) { return 5 * s, nil }, ids, nil, 0)
		env.pool.SetPerAccountConcurrency(2)
		env.upstream.length = 55 * s
		coolToReset(ids...)(t, env)
		reset := aistudio.NextQuotaDay(time.Now())
		var mu sync.Mutex
		served, refused := map[string]int{}, map[string]int{}
		var group sync.WaitGroup
		for index := range 36 {
			group.Go(func() {
				time.Sleep(time.Duration(index) * 10 * s)
				protocol, ahead := "gemini", 3*m
				if index%4 == 3 {
					protocol, ahead = "gemini+tool", 5*m
				}
				left := time.Until(reset)
				result := env.postTo(t, t.Context(), env.service, protocol)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case result.served() && left <= ahead:
					served[protocol]++
				case result.status == http.StatusTooManyRequests && (result.endAt == 0 || protocol == "gemini" && result.endAt == 45*s):
					// 最后 39 秒不占位的新问题，重置后一起恢复的槽位都被占去时排到分界线
					refused[protocol]++
					if protocol == "gemini+tool" && left <= ahead {
						t.Errorf("重置前 %s 的工具续调被拒", left)
					}
				default:
					t.Errorf("重置前 %s 的 %s status=%d 结束=%s 错误=%q", left, protocol, result.status, result.endAt, result.entry.Error)
				}
			})
		}
		group.Wait()
		// 12 个槽位恢复：新问题在用掉的占位不到 8 个时才能等，排在前面的 3 个工具续调与 4 个新问题、1 个工具续调之后就满了；最后 39 秒的 2 个不占位
		if served["gemini+tool"] != 8 || refused["gemini+tool"] != 1 || served["gemini"] < 4 || served["gemini"] > 6 || served["gemini"]+refused["gemini"] != 27 {
			t.Fatalf("完成 %v，被拒 %v", served, refused)
		}
		env.expectSettled(t)
	})
}
