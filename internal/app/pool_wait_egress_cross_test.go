package app

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 出口限流期间工具续调越不越过分界线（pool_wait.go 的 crossFutile、egressUsable，proxy_pool.go 的 startEgress）：一轮之内的等待与一轮结束时同一口径，
// 下一轮只能用受限出口上的账号时在响应头之前以 HTTP 429 结束，不越过之后在流内失败计费；每组都有一个越过、接上的对照

// poolWaitDriveBodies 为带需要 Drive 的内联视频的工具续调（Interaction 模型按 Drive 选号，见 drive_select.go）
var poolWaitDriveBodies = map[string][2]string{
	"gemini+video+tool": {"/v1beta/models/M:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[` +
		`{"inlineData":{"mimeType":"video/mp4","data":"AAAAGGZ0eXBtcDQydmlkZW8="}},{"text":"hi"}]},` +
		`{"role":"model","parts":[{"functionCall":{"id":"a","name":"lookup","args":{}}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"id":"a","name":"lookup","response":{"ok":1}}}]}]}`},
}

// wireLimitedEgress 像 newRuntime 一样把出口限流判定接到 IP 池（挑空闲端口时受限出口上的排最后）；测试里 forceEgress 会换掉判定，按调用时的读
func wireLimitedEgress(env *poolWaitEnv, ipPool *proxyPool) {
	ipPool.setLimitedEgress(func() map[string]struct{} { return env.service.egress.limitedKeys() })
}

// replyByEgress 在受限出口 limited 上的账号 delay 之后裸 429，其余立即成功
func replyByEgress(env **poolWaitEnv, limited map[string]bool, delay time.Duration) func(poolWaitCall) (time.Duration, error) {
	return func(call poolWaitCall) (time.Duration, error) {
		if key, _ := (*env).pool.EgressKeyOf(call.account); limited[key] {
			return delay, bareRateFailure()
		}
		return 0, nil
	}
}

// crossCalls 把发往上游的调用写成“账号@时刻”
func crossCalls(env *poolWaitEnv) []string {
	calls := []string{}
	for _, call := range env.upstream.calls {
		calls = append(calls, fmt.Sprintf("%s@%s", call.account, call.at))
	}
	return calls
}

// checkCross 断言请求的结束方式：served 时在 at 写出 200 并接上，否则在 at 以 status（响应头在 at 写出，即响应头之前结束）结束
func checkCross(t *testing.T, env *poolWaitEnv, result poolWaitResult, served bool, status int, at time.Duration) {
	t.Helper()
	if result.served() != served || result.status != status || result.headerAt != at || result.endAt != at {
		t.Fatalf("状态=%d 响应头=%s 结束=%s 接上=%v 错误=%q 调用=%v，期望状态=%d、响应头与结束都在 %s、接上=%v",
			result.status, result.headerAt, result.endAt, result.served(), result.entry.Error, crossCalls(env), status, at, served)
	}
}

// TestPoolWaitEgressStayBlocked 工具续调唯一的账号 A 被别的请求占到 60 秒：A 在受限直连上时排到分界线（45 秒）不再占位越过，HTTP 429
// 在响应头之前结束（原先 stay 不看出口，越过之后 50 秒写出 200，A 空出之后接连裸 429，在流内失败计费）；A 在另一个出口上时照常越过、60 秒接上
func TestPoolWaitEgressStayBlocked(t *testing.T) {
	const s = time.Second
	for _, onLimited := range []bool{true, false} {
		for _, kind := range poolWaitKinds[1:] {
			t.Run(fmt.Sprintf("%s/A在受限出口=%v", kind, onLimited), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var env *poolWaitEnv
					env = newPoolWaitEnv(t, kind, replyByEgress(&env, map[string]bool{"": true}, s), []string{poolWaitA}, nil, 2*s)
					if !onLimited {
						setAccountProxy(t, env.pool, poolWaitA, egressTestProxy)
					}
					limitDirect(env)
					env.free(t, poolWaitA, 60*s)
					result := env.post(t, t.Context(), "gemini+tool")
					if onLimited {
						checkCross(t, env, result, false, 429, 45*s)
						if len(env.upstream.calls) != 0 {
							t.Fatalf("不应发往上游：%v", crossCalls(env))
						}
						return
					}
					if !result.served() || result.headerAt != 50*s || result.endAt != 60*s {
						t.Fatalf("状态=%d 响应头=%s 结束=%s 接上=%v 错误=%q，期望越过、50s 写出响应头、60s 接上",
							result.status, result.headerAt, result.endAt, result.served(), result.entry.Error)
					}
				})
			})
		}
	}
}

// TestPoolWaitEgressCoolingBlocked 工具续调唯一的账号 A 冷却到 55 秒（晚于分界线）：A 在受限直连上时不原地等过写出响应头的时刻，按全部冷却
// HTTP 429 在响应头之前结束、这一轮也不再越过（原先等到 55 秒，50 秒已写出 200，A 接连裸 429，在流内失败计费）；A 在另一个出口上时越过、55 秒接上。
// 在分界线之前恢复的照常原地等：受限出口上的 A 冷却到 40 秒（离分界线不到再来一轮的 10 秒，不等就只能按越不越过判断、以 429 结束）、
// 那时接得上时 40 秒接上
func TestPoolWaitEgressCoolingBlocked(t *testing.T) {
	t.Run("分界线之前恢复", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newPoolWaitEnv(t, poolWaitNormal, replyOK, []string{poolWaitA}, nil, 2*time.Second)
			limitDirect(env)
			env.cool(t, 40*time.Second, poolWaitA)
			result := env.post(t, t.Context(), "gemini+tool")
			if !result.served() || result.endAt < 40*time.Second || result.endAt > 42*time.Second {
				t.Fatalf("状态=%d 响应头=%s 结束=%s 接上=%v 错误=%q，期望原地等到 A 恢复、接上",
					result.status, result.headerAt, result.endAt, result.served(), result.entry.Error)
			}
		})
	})
	const s = time.Second
	for _, onLimited := range []bool{true, false} {
		for _, kind := range poolWaitKinds[1:] {
			t.Run(fmt.Sprintf("%s/A在受限出口=%v", kind, onLimited), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var env *poolWaitEnv
					env = newPoolWaitEnv(t, kind, replyByEgress(&env, map[string]bool{"": true}, s), []string{poolWaitA}, nil, 2*s)
					if !onLimited {
						setAccountProxy(t, env.pool, poolWaitA, egressTestProxy)
					}
					limitDirect(env)
					env.cool(t, 55*s, poolWaitA)
					result := env.post(t, t.Context(), "gemini+tool")
					if onLimited {
						checkCross(t, env, result, false, 429, 0)
						return
					}
					if !result.served() || result.endAt < 55*s || result.endAt > 57*s || len(env.upstream.calls) != 1 {
						t.Fatalf("状态=%d 响应头=%s 结束=%s 接上=%v 错误=%q 调用=%v，期望越过、A 恢复后接上",
							result.status, result.headerAt, result.endAt, result.served(), result.entry.Error, crossCalls(env))
					}
				})
			})
		}
	}
}

// TestPoolWaitEgressOutsideBeyondLimit 静态 IP 池只有一个端口、被受限出口上的 A 占着，配置了 PROXY：260 个由 IP 池分配出口的备用账号默认出口
// 退回 PROXY（不受限），启动时却只能与 A 共用端口（受限），排在账户池前面；另一个出口上的热 Worker W 冷却 40 秒、排在最后。A 36 秒裸 429 之后越过、
// 41 秒由 W 接上：先取的 256 个候选都用不上时再取全（原先只看前 256 个，误按下一轮只能用受限出口 429 结束）
func TestPoolWaitEgressOutsideBeyondLimit(t *testing.T) {
	const s = time.Second
	const global, w = "http://203.0.113.9:3128", "zzz-w@example.com"
	for _, kind := range poolWaitKinds[1:] {
		t.Run(kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				standby := make([]string, 260)
				for index := range standby {
					standby[index] = fmt.Sprintf("many-p-%03d@example.com", index)
				}
				limited := map[string]bool{}
				var env *poolWaitEnv
				env = newPoolWaitEnv(t, kind, func(call poolWaitCall) (time.Duration, error) {
					if call.account == poolWaitA {
						return 36 * s, bareRateFailure()
					}
					return replyByEgress(&env, limited, s)(call)
				}, []string{poolWaitA}, append(standby, w), 2*s)
				stub, _ := aistudio.NewStubWorker(w, 0)
				env.service.workers.accounts[w].worker = stub
				env.service.workers.accounts[w].warm.Store(true)
				env.pool.SetGlobalProxy(global)
				setAccountProxy(t, env.pool, w, egressTestProxy)
				env.cool(t, 40*s, w)
				ipPool, _ := newTestProxyPool(t, newProxyPoolTestClock(), "", "")
				ipPool.configure(staticProxyPool(10001, 10001), global, 2)
				ipPool.attach(env.pool)
				env.service.workers.proxyPool = ipPool
				wireLimitedEgress(env, ipPool)
				worker := ipPool.acquire(poolWaitA, poolWaitA, proxyPoolKindWorker, "a", global)
				worker.attach(&fakeProxyCloser{})
				t.Cleanup(worker.release)
				portKey, _ := env.pool.EgressKeyOf(poolWaitA)
				if key, _ := env.pool.EgressKeyOf(standby[0]); key != aistudio.EgressKey(global) {
					t.Fatalf("备用账号的默认出口 = %q，期望退回 PROXY", key)
				}
				limited[portKey] = true
				env.service.egress = newEgressGuard(env.pool, env.service.requests)
				env.service.egress.forceVerdictForTest(portKey, egressVerdict{
					Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "端口", RetryAt: time.Now().Add(s),
				})
				result := env.post(t, t.Context(), "gemini+tool")
				checkCross(t, env, result, true, 200, 41*s)
				if calls := crossCalls(env); !slices.Equal(calls, []string{poolWaitA + "@0s", w + "@41s"}) {
					t.Fatalf("调用=%v，期望 A 之后由 W 接上", calls)
				}
			})
		})
	}
}

// proxyPoolForeignLock 为跨进程端口锁的假实现：foreign 为别的进程锁着的端口
type proxyPoolForeignLock struct {
	mu      sync.Mutex
	foreign int
	held    map[int]bool
}

type proxyPoolForeignHeld struct {
	locks *proxyPoolForeignLock
	port  int
}

func (held *proxyPoolForeignHeld) Release() error {
	held.locks.mu.Lock()
	defer held.locks.mu.Unlock()
	delete(held.locks.held, held.port)
	return nil
}

func (locks *proxyPoolForeignLock) tryLock(_, _ string, port int) (proxyPoolPortLock, bool, error) {
	locks.mu.Lock()
	defer locks.mu.Unlock()
	if port == locks.foreign {
		return nil, false, nil
	}
	locks.held[port] = true
	return &proxyPoolForeignHeld{locks: locks, port: port}, true, nil
}

// TestPoolWaitEgressLockedElsewhereStart 静态 IP 池两个端口、跨进程加锁：A 的 Worker 占着一个（受限），另一个在本进程空着。备用账号 C 由 IP 池分配出口。
// A 启动之后别的进程锁住了另一个端口（本进程没试过锁它，没有记录）时，C 启动锁不到、只能与 A 共用：预测时检测到（只检测、不持有），不越过，
// HTTP 429 在响应头之前结束（原先按空闲端口预测、越过，C 在受限端口上裸 429，在流内失败计费）；没被锁住时越过、41 秒由 C 接上
func TestPoolWaitEgressLockedElsewhereStart(t *testing.T) {
	const s = time.Second
	const fixed, standby = poolWaitA, poolWaitC
	for _, foreign := range []bool{true, false} {
		for _, kind := range poolWaitKinds[1:] {
			t.Run(fmt.Sprintf("%s/别的进程锁着=%v", kind, foreign), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					limited := map[string]bool{}
					var env *poolWaitEnv
					env = newPoolWaitEnv(t, kind, func(call poolWaitCall) (time.Duration, error) {
						if call.account == fixed {
							return 36 * s, bareRateFailure()
						}
						return replyByEgress(&env, limited, s)(call)
					}, []string{fixed}, []string{standby}, 2*s)
					ctx, cancel := context.WithCancel(context.Background())
					t.Cleanup(cancel)
					locks := &proxyPoolForeignLock{held: map[int]bool{}}
					ipPool := newProxyPool(proxyPoolOptions{
						lockDir: "locks", requests: newRequestRegistry(ctx), now: newProxyPoolTestClock().Now,
						relayLimit: func() int { return 1 << 20 }, tryLock: locks.tryLock,
					})
					ipPool.configure(staticProxyPool(10001, 10002), "", 2)
					ipPool.attach(env.pool)
					env.service.workers.proxyPool = ipPool
					wireLimitedEgress(env, ipPool)
					worker := ipPool.acquire(fixed, fixed, proxyPoolKindWorker, "fixed", "")
					worker.attach(&fakeProxyCloser{})
					t.Cleanup(worker.release)
					if foreign {
						locks.mu.Lock()
						locks.foreign = 10001 + 10002 - worker.port
						locks.mu.Unlock()
					}
					portKey, _ := env.pool.EgressKeyOf(fixed)
					limited[portKey] = true
					env.service.egress = newEgressGuard(env.pool, env.service.requests)
					env.service.egress.forceVerdictForTest(portKey, egressVerdict{
						Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "端口", RetryAt: time.Now().Add(s),
					})
					result := env.post(t, t.Context(), "gemini+tool")
					if foreign {
						checkCross(t, env, result, false, 429, 36*s)
						return
					}
					checkCross(t, env, result, true, 200, 41*s)
				})
			})
		}
	}
}

// driveCrossUpstream 在假上游之上记着各账号的 Drive 状态：有 Drive 的账号把内联附件换成 Drive 文件，没有的原样返回（生成循环随之记成不可用）
type driveCrossUpstream struct {
	*poolWaitUpstream
	mu     sync.Mutex
	drive  map[string]bool
	states map[string]aistudio.DriveState
	order  []string
}

func (upstream *driveCrossUpstream) DriveCandidates(_ context.Context, _ aistudio.AccountSelection) aistudio.DriveCandidates {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	var result aistudio.DriveCandidates
	for _, accountID := range upstream.order {
		switch upstream.states[accountID] {
		case aistudio.DriveStateAvailable:
			result.Available = append(result.Available, accountID)
		case aistudio.DriveStateUnavailable:
			result.Unavailable = append(result.Unavailable, accountID)
		default:
			result.Unknown = append(result.Unknown, accountID)
		}
	}
	return result
}

func (upstream *driveCrossUpstream) UploadInlineMediaToLease(
	_ context.Context, lease *aistudio.AccountLease, contents []aistudio.Content, temporary *aistudio.TemporaryFileCopies,
) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error) {
	accountID := lease.Account().ID
	upstream.mu.Lock()
	ok := upstream.drive[accountID]
	upstream.states[accountID] = aistudio.DriveStateUnavailable
	if ok {
		upstream.states[accountID] = aistudio.DriveStateAvailable
	}
	upstream.mu.Unlock()
	if temporary == nil {
		temporary = aistudio.NewTemporaryFileCopiesForTest(nil)
	}
	if !ok {
		return contents, temporary, nil
	}
	rewritten := make([]aistudio.Content, len(contents))
	for index, content := range contents {
		rewritten[index] = content
		rewritten[index].Parts = append([]aistudio.Part(nil), content.Parts...)
		for partIndex := range rewritten[index].Parts {
			if part := &rewritten[index].Parts[partIndex]; part.InlineData != nil {
				part.File = &aistudio.FileRef{ID: "drive-" + accountID, MIME: part.InlineData.MIME}
				part.InlineData = nil
			}
		}
	}
	return rewritten, temporary, nil
}

// TestPoolWaitEgressDriveExclusion 带内联视频的工具续调（Interaction 模型按 Drive 选号）：8 个有 Drive 的热 Worker 在受限直连上，另一个出口上有
// 2 个热 Worker。它们记着没有 Drive 时 Drive 选号以排除列表表达（可用的多），越不越过按下一轮的候选判断时这两个照样不算：不越过，第一轮以出口限流
// 结束时 HTTP 429 在响应头之前结束（原先清空排除列表时连 Drive 条件一起清掉，把它们算成接得上的候选而越过，之后只剩受限出口上的 Drive 账号，
// 在流内失败计费）；它们有 Drive 时越过、由它们接上
func TestPoolWaitEgressDriveExclusion(t *testing.T) {
	const s = time.Second
	for _, otherHasDrive := range []bool{false, true} {
		for _, kind := range poolWaitKinds[1:] {
			t.Run(fmt.Sprintf("%s/另一个出口上有Drive=%v", kind, otherHasDrive), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					drive := make([]string, 8)
					for index := range drive {
						drive[index] = fmt.Sprintf("d%d@example.com", index)
					}
					other := []string{"zn1@example.com", "zn2@example.com"}
					onDirect := map[string]bool{}
					for _, accountID := range drive {
						onDirect[accountID] = true
					}
					env := newPoolWaitEnv(t, kind, func(call poolWaitCall) (time.Duration, error) {
						if !onDirect[call.account] {
							return 0, nil
						}
						if call.index == 0 {
							return 36 * s, bareRateFailure()
						}
						return 3 * s, bareRateFailure()
					}, slices.Concat(drive, other), nil, 2*s)
					upstream := &driveCrossUpstream{poolWaitUpstream: env.upstream, drive: map[string]bool{}, states: map[string]aistudio.DriveState{}}
					upstream.order = slices.Concat(drive, other)
					for _, accountID := range drive {
						upstream.drive[accountID], upstream.states[accountID] = true, aistudio.DriveStateAvailable
					}
					for _, accountID := range other {
						upstream.drive[accountID], upstream.states[accountID] = otherHasDrive, aistudio.DriveStateUnavailable
						if otherHasDrive {
							upstream.states[accountID] = aistudio.DriveStateAvailable
						}
						setAccountProxy(t, env.pool, accountID, egressTestProxy)
					}
					env.service.service = upstream
					for _, accountID := range upstream.order {
						if err := env.pool.SetCatalog(accountID, aistudio.BenefitTierFree, []aistudio.Model{{
							ID: testRuntimeModel, Methods: []string{"generateContent", "countTokens"},
							Capabilities: map[string]bool{"chat_model": true, "interactions_api": true},
						}}); err != nil {
							t.Fatal(err)
						}
					}
					if !env.pool.InteractionModel(testRuntimeModel) {
						t.Fatal("测试模型应是 Interaction 模型")
					}
					limitDirect(env)
					result := env.post(t, t.Context(), "gemini+video+tool")
					if !otherHasDrive {
						if result.served() || result.status != 429 || result.headerAt != result.endAt || result.headerAt >= 45*s {
							t.Fatalf("状态=%d 响应头=%s 结束=%s 接上=%v 错误=%q 调用=%v，期望分界线之前 HTTP 429 结束",
								result.status, result.headerAt, result.endAt, result.served(), result.entry.Error, crossCalls(env))
						}
						for _, call := range env.upstream.calls {
							if !onDirect[call.account] {
								t.Fatalf("不应发往没有 Drive 的账号：%v", crossCalls(env))
							}
						}
						return
					}
					if !result.served() || result.headerAt >= 50*s {
						t.Fatalf("状态=%d 响应头=%s 结束=%s 接上=%v 错误=%q 调用=%v，期望越过、由另一个出口上的账号接上",
							result.status, result.headerAt, result.endAt, result.served(), result.entry.Error, crossCalls(env))
					}
				})
			})
		}
	}
}

// TestPoolWaitEgressFreePortLimitedLast 新问题：静态 IP 池三个端口，A 的 Worker 占着一个、一直被别的请求占着；另两个空着，其中 bad 的出口判定为限流、
// 按原来的挑选次序是首选，good 不受限。B、C 由 IP 池分配出口（没有亲和端口）。挑空闲端口时受限出口上的排最后、启动出口的预测与之一致：
// B 留在候选里、启动在 good 上接上（原先预测两人都会分到 bad、一直剔除，排到排队上限 429；再早以前 B 启动到 bad 上裸 429）
func TestPoolWaitEgressFreePortLimitedLast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const a, b, c = poolWaitA, poolWaitB, poolWaitC
		limited := map[string]bool{}
		var env *poolWaitEnv
		env = newPoolWaitEnv(t, poolWaitNormal, replyByEgress(&env, limited, time.Second), []string{a}, []string{b, c}, 2*time.Second)
		ipPool, _ := newTestProxyPool(t, newProxyPoolTestClock(), "", "")
		ipPool.configure(staticProxyPool(10001, 10003), "", 3)
		ipPool.attach(env.pool)
		env.service.workers.proxyPool = ipPool
		wireLimitedEgress(env, ipPool)
		worker := ipPool.acquire(a, a, proxyPoolKindWorker, "a", "")
		worker.attach(&fakeProxyCloser{})
		t.Cleanup(worker.release)
		portKey := func(port int) string {
			ipPool.mu.Lock()
			defer ipPool.mu.Unlock()
			return ipPool.portEgressKeyLocked(port)
		}
		good, _ := env.pool.EgressKeyOf(b)
		free := slices.DeleteFunc([]int{10001, 10002, 10003}, func(port int) bool { return port == worker.port })
		bad := free[0]
		if portKey(bad) == good {
			bad = free[1]
		}
		ipPool.mu.Lock()
		for _, port := range free {
			if ipPool.portEgressKeyLocked(port) == good {
				ipPool.portLocked(port).lastUsedAt = ipPool.now()
			}
		}
		pick := ipPool.pickFreeLocked(ipPool.now())
		ipPool.mu.Unlock()
		if pick != bad {
			t.Fatalf("没有受限出口时首选 %d，期望 bad=%d", pick, bad)
		}
		limited[portKey(bad)] = true
		env.service.egress = newEgressGuard(env.pool, env.service.requests)
		env.service.egress.forceVerdictForTest(portKey(bad), egressVerdict{
			Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "bad", RetryAt: time.Now().Add(time.Second),
		})
		env.busy(t, a)
		result := env.post(t, t.Context(), "gemini")
		if !result.served() || result.endAt > 5*time.Second {
			t.Fatalf("状态=%d 响应头=%s 结束=%s 接上=%v 错误=%q 调用=%v，期望启动一个备用账号接上",
				result.status, result.headerAt, result.endAt, result.served(), result.entry.Error, crossCalls(env))
		}
		for _, call := range env.upstream.calls {
			if key, _ := env.pool.EgressKeyOf(call.account); key == portKey(bad) {
				t.Fatalf("不应发往受限端口上的账号：%v", crossCalls(env))
			}
		}
	})
}

// TestPoolWaitCrossFutileGuards 一轮之内的等待看出口（crossFutile）只在知道下一轮候选时适用：还没有选过号、只选过固定账户或 Build 试探
// （outside 为空）与绑定文件的选号不按出口判断（等的可能是不在受限出口上的那一个账号），下一轮的候选里没有不在受限出口上的才算白等
func TestPoolWaitCrossFutileGuards(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newPoolWaitEnv(t, poolWaitNormal, replyOK, []string{poolWaitA}, nil, time.Second)
		limitDirect(env)
		pw := &poolWait{service: env.service, followUp: true, pool: aistudio.PoolScopeNormal, model: testRuntimeModel}
		none := func(map[string]struct{}, time.Time) []string { return nil }
		some := func(map[string]struct{}, time.Time) []string { return []string{poolWaitB} }
		for _, row := range []struct {
			name      string
			outside   func(map[string]struct{}, time.Time) []string
			fileBound bool
			want      bool
		}{
			{"还没有下一轮的候选", nil, false, false},
			{"绑定文件", none, true, false},
			{"下一轮只剩受限出口上的", none, false, true},
			{"下一轮有不在受限出口上的", some, false, false},
		} {
			pw.outside, pw.fileBound = row.outside, row.fileBound
			if got := pw.crossFutile(time.Now()); got != row.want {
				t.Errorf("%s：crossFutile = %v，期望 %v", row.name, got, row.want)
			}
		}
	})
}

// TestNewRuntimeWiresLimitedEgress 生成服务装配时把出口限流判定接到 IP 池（挑空闲端口时受限出口上的排最后）
func TestNewRuntimeWiresLimitedEgress(t *testing.T) {
	isolateDisableNotes(t)
	root := filepath.Join(t.TempDir(), "auth")
	writeEnableTestAccount(t, root, "wire@example.com", false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := newRequestRegistry(ctx)
	cfg := config.Default()
	cfg.AuthStates = root
	cfg.WAABackend = config.WAABackendGo
	lifecycle, stop := context.WithCancel(ctx)
	useTempCatalogCacheDir(t)
	ipPool, _ := newTestProxyPool(t, newProxyPoolTestClock(), "", "")
	service, admin, closeRuntime, err := newRuntime(ctx, lifecycle, cfg, requests, ipPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.pool.WaitBackground)
	defer func() {
		stop()
		if err := closeRuntime(); err != nil {
			t.Error(err)
		}
	}()
	service.egress.forceVerdictForTest("", egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(time.Minute)})
	ipPool.mu.Lock()
	limited := ipPool.limitedEgressLocked()
	ipPool.mu.Unlock()
	if _, ok := limited[""]; !ok {
		t.Fatalf("IP 池读到的受限出口 = %v，期望接到生成服务的出口限流判定", limited)
	}
}
