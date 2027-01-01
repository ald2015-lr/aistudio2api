package app

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

// 出口限流期间越不越过分界线的其余几条路径（pool_wait.go 的 again、stay、coolingBlocked、resetFutile、egressBlocked）：出口排队再排、
// 等每日额度重置、越过等待的窗口从分界线算起、非流式照旧等。与 pool_wait_egress_cross_test.go 相同的环境

// TestPoolWaitEgressQueueNoCross 工具续调的账号都在受限直连上、出口每分钟只放行一个（下一个令牌在 60 秒）：排到分界线时按出口限速结束这次选号，
// 之后 again 也不越过，HTTP 429 在响应头之前结束（原先 stay 不给占位之后 again 照样越过，50 秒写出 200，60 秒取到令牌的 A 又是裸 429，在流内失败计费）
func TestPoolWaitEgressQueueNoCross(t *testing.T) {
	const s = time.Second
	for _, kind := range poolWaitKinds[1:] {
		t.Run(kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var env *poolWaitEnv
				env = newPoolWaitEnv(t, kind, replyByEgress(&env, map[string]bool{"": true}, s), []string{poolWaitA, poolWaitC}, nil, 2*s)
				env.limitEgress(t, 0)
				limitDirect(env)
				result := env.post(t, t.Context(), "gemini+tool")
				checkCross(t, env, result, false, 429, 45*s)
				if len(env.upstream.calls) != 0 {
					t.Fatalf("调用=%v，期望没有发往上游", crossCalls(env))
				}
			})
		})
	}
}

// TestPoolWaitEgressCrossWindowFromLine 越过的等待从分界线算起（最多 2 分钟，到 165 秒）：受限直连上的 A 冷却到 50 秒（一开始就判断原地等不等）、
// 冷却到 70 秒（冷却排队上限之外，一开始就以全部冷却结束、again 判断）或被占到 60 秒（排到分界线判断），另一个出口上的 B 在 130 秒恢复时照常越过、
// B 接上（原先前两种从此刻算到 120 秒，看不到 B，一开始就 429）；B 在 180 秒恢复时越过多半白等，HTTP 429 在响应头之前结束
func TestPoolWaitEgressCrossWindowFromLine(t *testing.T) {
	const s = time.Second
	rows := []struct {
		name   string
		setup  func(*testing.T, *poolWaitEnv)
		decide time.Duration
	}{
		{"A冷却到50秒", func(t *testing.T, env *poolWaitEnv) { env.cool(t, 50*s, poolWaitA) }, 0},
		{"A冷却到70秒", func(t *testing.T, env *poolWaitEnv) { env.cool(t, 70*s, poolWaitA) }, 0},
		{"A被占到60秒", func(t *testing.T, env *poolWaitEnv) { env.free(t, poolWaitA, 60*s) }, 45 * s},
	}
	for _, row := range rows {
		for _, bAt := range []time.Duration{130 * s, 180 * s} {
			for _, kind := range poolWaitKinds[1:] {
				t.Run(fmt.Sprintf("%s/%s/B恢复=%s", kind, row.name, bAt), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						var env *poolWaitEnv
						env = newPoolWaitEnv(t, kind, replyByEgress(&env, map[string]bool{"": true}, s), []string{poolWaitA, poolWaitB}, nil, 2*s)
						setAccountProxy(t, env.pool, poolWaitB, egressTestProxy)
						limitDirect(env)
						row.setup(t, env)
						env.cool(t, bAt, poolWaitB)
						result := env.post(t, t.Context(), "gemini+tool")
						if bAt > 165*s {
							checkCross(t, env, result, false, 429, row.decide)
							return
						}
						if !result.served() || result.endAt != bAt {
							t.Fatalf("状态=%d 响应头=%s 结束=%s 接上=%v 错误=%q 调用=%v，期望越过、B 在 %s 接上",
								result.status, result.headerAt, result.endAt, result.served(), result.entry.Error, crossCalls(env), bAt)
						}
					})
				})
			}
		}
	}
}

// TestPoolWaitEgressNonStreamWaits 非流式工具续调没有先写出的响应头，越过之后的失败照样以 HTTP 状态结束、不计费：出口限流期间唯一的账号 A 在受限直连上
// 时照旧排过分界线、原地等冷却，A 接得上时接上（原先一轮之内的等待看出口同样用于非流式，在 45 秒或一开始就 429）
func TestPoolWaitEgressNonStreamWaits(t *testing.T) {
	const s = time.Second
	rows := []struct {
		name  string
		setup func(*testing.T, *poolWaitEnv)
		at    time.Duration
	}{
		{"A被占到60秒", func(t *testing.T, env *poolWaitEnv) { env.free(t, poolWaitA, 60*s) }, 60 * s},
		{"A冷却到55秒", func(t *testing.T, env *poolWaitEnv) { env.cool(t, 55*s, poolWaitA) }, 55 * s},
		{"A冷却到70秒", func(t *testing.T, env *poolWaitEnv) { env.cool(t, 70*s, poolWaitA) }, 70 * s},
	}
	for _, row := range rows {
		for _, kind := range poolWaitKinds[1:] {
			t.Run(fmt.Sprintf("%s/%s", kind, row.name), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					env := newPoolWaitEnv(t, kind, replyOK, []string{poolWaitA}, nil, 2*s)
					limitDirect(env)
					row.setup(t, env)
					result := env.post(t, t.Context(), "gemini-once+tool")
					if !result.served() || result.endAt < row.at || result.endAt > row.at+2*s {
						t.Fatalf("状态=%d 结束=%s 接上=%v 错误=%q 调用=%v，期望照旧等、%s 左右接上",
							result.status, result.endAt, result.served(), result.entry.Error, crossCalls(env), row.at)
					}
				})
			})
		}
	}
}

// TestPoolWaitEgressResetNoCross 每日额度 2 分钟后重置，唯一的账号 A 冷却到重置：A 在受限直连上时不等重置（重置不解除出口限流，之后又是裸 429，
// 响应头已在 50 秒写出，失败在流内计费），HTTP 429 在响应头之前结束；A 在另一个出口上时照常等到重置、接上
func TestPoolWaitEgressResetNoCross(t *testing.T) {
	const s = time.Second
	for _, onLimited := range []bool{true, false} {
		for _, kind := range poolWaitKinds[1:] {
			t.Run(fmt.Sprintf("%s/A在受限出口=%v", kind, onLimited), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					beforeReset(2 * time.Minute)
					var env *poolWaitEnv
					env = newPoolWaitEnv(t, kind, replyByEgress(&env, map[string]bool{"": true}, s), []string{poolWaitA}, nil, 2*s)
					if !onLimited {
						setAccountProxy(t, env.pool, poolWaitA, egressTestProxy)
					}
					limitDirect(env)
					coolToReset(poolWaitA)(t, env)
					result := env.post(t, t.Context(), "gemini+tool")
					if onLimited {
						checkCross(t, env, result, false, 429, 0)
						return
					}
					if !result.served() || result.endAt < 2*time.Minute || result.endAt > 2*time.Minute+5*s {
						t.Fatalf("状态=%d 响应头=%s 结束=%s 接上=%v 错误=%q 调用=%v，期望等到重置、接上",
							result.status, result.headerAt, result.endAt, result.served(), result.entry.Error, crossCalls(env))
					}
				})
			})
		}
	}
}

// TestPoolWaitEgressResetNewQuestion 流式新问题同样：每日额度 2 分钟后重置，A 冷却到重置（另一个账号 B 被占到 100 秒时排到排队上限再看），A、B 都在
// 受限直连上时不等重置（等下去要占位、50 秒写出 200，重置之后受限出口上又是裸 429，在流内失败计费），HTTP 429 在响应头之前结束；都在另一个出口上时照常等、接上
func TestPoolWaitEgressResetNewQuestion(t *testing.T) {
	const s = time.Second
	for _, busy := range []bool{false, true} {
		for _, onLimited := range []bool{true, false} {
			for _, kind := range poolWaitKinds[1:] {
				t.Run(fmt.Sprintf("%s/B被占=%v/在受限出口=%v", kind, busy, onLimited), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						beforeReset(2 * time.Minute)
						accounts := []string{poolWaitA}
						if busy {
							accounts = append(accounts, poolWaitB)
						}
						var env *poolWaitEnv
						env = newPoolWaitEnv(t, kind, replyByEgress(&env, map[string]bool{"": true}, s), accounts, nil, 2*s)
						if !onLimited {
							for _, accountID := range accounts {
								setAccountProxy(t, env.pool, accountID, egressTestProxy)
							}
						}
						limitDirect(env)
						coolToReset(poolWaitA)(t, env)
						if busy {
							env.free(t, poolWaitB, 100*s)
						}
						result := env.post(t, t.Context(), "gemini")
						if onLimited {
							if result.status != 429 || result.headerAt != result.endAt || result.endAt >= 45*s || len(env.upstream.calls) != 0 {
								t.Fatalf("状态=%d 响应头=%s 结束=%s 错误=%q 调用=%v，期望 45 秒之前以 HTTP 429 在响应头之前结束、没有发往上游",
									result.status, result.headerAt, result.endAt, result.entry.Error, crossCalls(env))
							}
							return
						}
						if !result.served() {
							t.Fatalf("状态=%d 响应头=%s 结束=%s 错误=%q 调用=%v，期望等到重置（或 B 空出）接上",
								result.status, result.headerAt, result.endAt, result.entry.Error, crossCalls(env))
						}
					})
				})
			}
		}
	}
}

// TestPoolWaitEgressResetBeforeLine 重置在分界线之前（38 秒后）：等重置不越过分界线、不写出响应头，照常等；受限直连上的 A 那时接得上时接上。
// 工具续调原地等 A 的冷却；新问题的另一个账号 B 被占到 100 秒，排到排队上限时看要不要等重置（stay）
func TestPoolWaitEgressResetBeforeLine(t *testing.T) {
	const s = time.Second
	for _, protocol := range []string{"gemini+tool", "gemini"} {
		for _, kind := range poolWaitKinds[1:] {
			t.Run(fmt.Sprintf("%s/%s", kind, protocol), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					beforeReset(38 * s)
					accounts := []string{poolWaitA}
					if protocol == "gemini" {
						accounts = append(accounts, poolWaitB)
					}
					env := newPoolWaitEnv(t, kind, replyOK, accounts, nil, 2*s)
					limitDirect(env)
					coolToReset(poolWaitA)(t, env)
					if protocol == "gemini" {
						env.free(t, poolWaitB, 100*s)
					}
					result := env.post(t, t.Context(), protocol)
					if !result.served() || result.endAt < 38*s || result.endAt > 43*s {
						t.Fatalf("状态=%d 响应头=%s 结束=%s 错误=%q 调用=%v，期望等到 38 秒的重置、接上",
							result.status, result.headerAt, result.endAt, result.entry.Error, crossCalls(env))
					}
				})
			})
		}
	}
}
