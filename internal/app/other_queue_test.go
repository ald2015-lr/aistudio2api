package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 其他模型的排队上限（OTHER_QUEUE_WAIT，见 other_queue.go）的测试：用例里的请求模型都是 testRuntimeModel，它不在任何主用列表里
// （drain 场景的主用列表只有 drainProModel）

// acquireOther 按 generateWithRetry 的方式为请求的模型选号：选择条件带号池，上下文带 requestBudget 给出的排队预算
func acquireOther(ctx context.Context, service *trackedService, pool aistudio.PoolScope) (*aistudio.AccountLease, error, time.Duration) {
	selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent", Pool: pool}
	startedAt := time.Now()
	lease, err := service.acquireWarmLease(withLeaseWaitBudget(ctx, service.requestBudget(selection.ModelID, selection.Pool)), selection)
	return lease, err, time.Since(startedAt)
}

// runOtherRequest 执行一次 testRuntimeModel 的生成请求（请求期限为 timeout），返回正文、错误与用时
func runOtherRequest(t *testing.T, service *trackedService, requestID string, timeout time.Duration) (string, error, time.Duration) {
	t.Helper()
	request := aistudio.GenerateRequest{
		ID: requestID, Model: testRuntimeModel,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	}
	requestCtx, requestCancel := context.WithTimeout(service.lifecycle, timeout)
	defer requestCancel()
	events := make(chan aistudio.Event, 8)
	startedAt := time.Now()
	go service.generateWithRetry(service.lifecycle, requestCtx, requestCancel, startedAt, request, "", events, newGenerationDiagnostics(request, "未发送"))
	var text string
	var err error
	for event := range events {
		switch event.Kind {
		case aistudio.EventText:
			text += event.Text
		case aistudio.EventError:
			err = event.Err
		}
	}
	return text, err, time.Since(startedAt)
}

// noSlotOtherEnv 准备 S3 的缩小版：分区已满，驻留 Worker a、b 都在 testRuntimeModel 上冷却、又都在服务主用模型（drainProModel）的请求，
// 备用账号 c 没有冷却。testRuntimeModel 的请求只能等槽位（没有空闲的 Worker 槽位）
func noSlotOtherEnv(t *testing.T) (*drainEnv, *channelRecorder) {
	t.Helper()
	env := newDrainEnv(t, slotWaitAccounts, 2, 2)
	fullPartitionCooledWarm(t, env, slotWaitAccounts, 5*time.Minute)
	recorder := &channelRecorder{}
	env.service.service = recorder
	env.service.timeout.Store(int64(time.Minute))
	return env, recorder
}

// TestOtherQueueWaitBoundedNoSlot ①：分区满且驻留 Worker 全忙（S3 的情形），其他模型的请求排队累计超过 OTHER_QUEUE_WAIT（300ms）
// 即以号池繁忙结束：原因为没有空闲的 Worker 槽位、已排队约 300ms、建议重试 1 秒（上限不足 1 秒按 1 秒），不向上游发送、不留下等待者；
// 请求进度写“其他模型排队超过 300ms，立即返回 429”（带候选快照），不写成主用模型。
// 在 synctest 气泡里按假时钟走：请求正好在 300ms 时以号池繁忙结束，已排队与用时都正好 300ms，建议重试正好在结束后 1s。
// 原先按墙钟计、各留 400ms 误差，排队中或请求结束到量用时之间停顿超过 400ms 时用时超过上限加误差，
// 结束到读建议重试之间停顿超过 500ms 时剩余不足 500ms，CI 上会偶发失败
func TestOtherQueueWaitBoundedNoSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env, recorder := noSlotOtherEnv(t)
		env.service.setOtherQueueWait(300 * time.Millisecond)
		text, err, elapsed := runOtherRequest(t, env.service, "req-other-noslot", 20*time.Second)
		var busy *aistudio.CapacityBusyError
		var cooling *aistudio.AllCoolingError
		if text != "" || !errors.As(err, &busy) || errors.As(err, &cooling) {
			t.Fatalf("text=%q err=%v，期望号池繁忙", text, err)
		}
		if busy.Reason != waitReasonNoSlot || busy.Limit != 300*time.Millisecond || busy.ModelID != testRuntimeModel {
			t.Fatalf("号池繁忙错误 = %+v，期望原因为没有空闲的 Worker 槽位、上限 300ms", busy)
		}
		if busy.Waited != 300*time.Millisecond {
			t.Fatalf("已排队 %s，期望 300ms", busy.Waited)
		}
		if elapsed != 300*time.Millisecond {
			t.Fatalf("请求用时 %s，期望 300ms 后返回", elapsed)
		}
		if retry := time.Until(busy.RetryAt()); retry != time.Second {
			t.Fatalf("建议重试间隔 = %s，期望上限不足 1s 时按 1s", retry)
		}
		if busy.HTTPStatus() != http.StatusTooManyRequests || !strings.HasPrefix(err.Error(), "号池繁忙：模型 "+testRuntimeModel) {
			t.Fatalf("公开状态 = %d、错误文案 = %q，期望 429 与号池繁忙文案", busy.HTTPStatus(), err.Error())
		}
		if calls := recorder.called(); len(calls) != 0 {
			t.Fatalf("排队超限不应向上游发送，实际 %v", calls)
		}
		if !progressLoggedAll(env.service, "其他模型排队超过 300ms，立即返回 429 | 原因="+waitReasonNoSlot, " | 模型="+testRuntimeModel, " | 备用=1") {
			t.Fatal("请求进度应写明其他模型排队超过上限与候选快照")
		}
		if progressLogged(env.service, "主用模型排队超过") {
			t.Fatal("其他模型的排队超限不应写成主用模型")
		}
		if waiters := dispatchWaiters(env.service); waiters != 0 {
			t.Fatalf("排队超限退出后仍有 %d 个等待者", waiters)
		}
		if count := env.service.requests.count(); count != 0 {
			t.Fatalf("请求结束后仍有 %d 个活动请求", count)
		}
	})
}

// TestOtherQueueWaitConcurrentFlood S3 的小规模复现：20 个并发的其他模型请求在分区满时全部在上限（300ms）时以号池繁忙结束，
// 没有一个排到请求期限，结束后没有留下等待者。在 synctest 气泡里按假时钟走：20 个请求同时开始，都正好在 300ms 时结束。
// 原先按墙钟计、留 800ms 误差，任何一个请求在排队中或结束到量用时之间停顿超过约 800ms 时最慢的用时超过上限加误差，CI 上会偶发失败
func TestOtherQueueWaitConcurrentFlood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env, recorder := noSlotOtherEnv(t)
		env.service.setOtherQueueWait(300 * time.Millisecond)
		const requests = 20
		var busyCount, otherCount atomic.Int32
		var slowest atomic.Int64
		var wg sync.WaitGroup
		for index := range requests {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err, elapsed := runOtherRequest(t, env.service, fmt.Sprintf("req-other-flood-%d", index), 20*time.Second)
				var busy *aistudio.CapacityBusyError
				if errors.As(err, &busy) {
					busyCount.Add(1)
				} else {
					otherCount.Add(1)
				}
				for {
					old := slowest.Load()
					if int64(elapsed) <= old || slowest.CompareAndSwap(old, int64(elapsed)) {
						break
					}
				}
			}()
		}
		wg.Wait()
		if busyCount.Load() != requests || otherCount.Load() != 0 {
			t.Fatalf("号池繁忙 %d 个、其他结果 %d 个，期望 %d 个全部号池繁忙", busyCount.Load(), otherCount.Load(), requests)
		}
		if max := time.Duration(slowest.Load()); max != 300*time.Millisecond {
			t.Fatalf("最慢的请求用了 %s，期望都在上限 300ms 时返回", max)
		}
		if calls := recorder.called(); len(calls) != 0 {
			t.Fatalf("排队超限不应向上游发送，实际 %v", calls)
		}
		if waiters := dispatchWaiters(env.service); waiters != 0 {
			t.Fatalf("请求都结束后仍有 %d 个等待者", waiters)
		}
	})
}

// TestOtherQueueWaitDisabled ②：OTHER_QUEUE_WAIT=0 为关闭，与原先相同：不创建预算，一直排到请求期限，以请求超时（对外 504）结束，
// 错误带最后的等待原因；流式请求写出响应头前不多等。在 synctest 气泡里按假时钟走：请求正好在 800ms 的期限结束。
// 原先按墙钟计、留 400ms 误差，期限到后到量用时之间停顿超过 400ms 时用时超过期限加误差，CI 上会偶发失败
func TestOtherQueueWaitDisabled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env, recorder := noSlotOtherEnv(t)
		env.service.setOtherQueueWait(0)
		if budget := env.service.requestBudget(testRuntimeModel, aistudio.PoolScopeNormal); budget != nil {
			t.Fatalf("关闭时不应创建预算：%+v", budget)
		}
		if wait := env.service.StreamStartWait(normalPoolContext(), testRuntimeModel); wait != 0 {
			t.Fatalf("关闭时流式首事件等待下限 = %s，期望 0", wait)
		}
		_, err, elapsed := runOtherRequest(t, env.service, "req-other-off", 800*time.Millisecond)
		var busy *aistudio.CapacityBusyError
		if errors.As(err, &busy) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err=%v，关闭时应排到请求期限、以超时结束", err)
		}
		if !strings.Contains(err.Error(), "最后原因="+waitReasonNoSlot) {
			t.Fatalf("超时错误应带最后的等待原因：%q", err.Error())
		}
		if elapsed != 800*time.Millisecond {
			t.Fatalf("用时 %s，期望等于请求期限 800ms", elapsed)
		}
		if calls := recorder.called(); len(calls) != 0 {
			t.Fatalf("不应向上游发送，实际 %v", calls)
		}
		if progressLogged(env.service, "其他模型排队超过") {
			t.Fatal("关闭时不应写排队超限")
		}
	})
}

// TestOtherQueueWaitCoolingNotCounted ③：候选全部冷却、1 分钟内恢复时照常原地等，等待不计入其他模型的排队上限。
// 上限 1s、冷却 900ms（冷却到期后的最后一次复查另有不到 500ms 的随机延后），账号一直被占到 1.7s：冷却结束后的忙碌等待（容量原因，
// 计入上限）不到 1s，冷却不计入时截止时间在 1.9s 以后，请求等到账号空出后成功；冷却若被计入，截止时间在 1s，冷却结束后的忙碌等待
// 立即或很快按号池繁忙结束。在 synctest 气泡里按假时钟走：写入冷却到开始排队之间假时钟不前进，900ms 的冷却整段落在排队里，
// 账号正好在开始排队后 1.7s 空出，用时不少于 1.7s。原先按墙钟计，写入冷却（含写盘）到开始排队之间停顿超过 200ms 时，
// 不计入上限的冷却等待（剩余冷却加随机延后）可能不到 700ms，截止时间早于账号空出，请求按号池繁忙结束，CI 上会偶发失败
func TestOtherQueueWaitCoolingNotCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := &channelRecorder{}
		service, pool := primaryBusyService(t, recorder, primaryTestA)
		service.setOtherQueueWait(time.Second)
		coolModelFor(t, pool, primaryTestA, testRuntimeModel, 900*time.Millisecond)
		// 账号在冷却期间就被占着（冷却中的候选按冷却等待，不按忙碌），1.7s 时才空出
		release := holdLease(t, pool, primaryTestA)
		timer := time.AfterFunc(1700*time.Millisecond, release)
		defer timer.Stop()
		text, err, elapsed := runOtherRequest(t, service, "req-other-cooling", 20*time.Second)
		if err != nil || text != "hello" {
			t.Fatalf("text=%q err=%v，冷却等待不计入上限，期望冷却结束、账号空出后成功", text, err)
		}
		if elapsed < 1700*time.Millisecond {
			t.Fatalf("用时 %s，期望等到冷却结束、账号空出（1.7s）", elapsed)
		}
		if calls := recorder.called(); len(calls) != 1 {
			t.Fatalf("上游调用 = %v，期望冷却结束后发送一次", calls)
		}
	})
}

// TestOtherQueueWaitCreditsColdStart ④：请求自己现场冷启动的浏览器启动时长延后截止时间（规则与主用模型相同）：600ms 的冷启动失败后，
// 300ms 的上限还剩 300ms，期间账号空闲就取得租约；一直没有空闲账号时在 冷启动 + 上限 时返回号池繁忙，错误写明含现场冷启动。
// 两个子测试各在自己的 synctest 气泡里按假时钟走：冷启动正好 600ms，抵扣后的截止时间在 900ms，账号正好在 700ms 空出；
// 一直没有空闲账号时用时正好 900ms、冷启动 600ms、已排队 300ms。原先按墙钟计，放出账号的协程（AfterFunc）晚了超过约 200ms 时
// 截止时间先到、请求按号池繁忙结束；冷启动或排队中停顿超过 400ms 时用时超过 冷启动 + 上限 + 误差（冷启动中的停顿还让记下的
// 冷启动时长超过误差），CI 上会偶发失败
func TestOtherQueueWaitCreditsColdStart(t *testing.T) {
	const launch = 600 * time.Millisecond
	const limit = 300 * time.Millisecond
	t.Run("抵扣后等到空闲账号", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			service := coldStartTestService(t, launch, map[string]bool{"c@example.com": true}, "a@example.com", "c@example.com")
			service.setOtherQueueWait(limit)
			release := holdLease(t, service.pool, "a@example.com")
			timer := time.AfterFunc(launch+100*time.Millisecond, release)
			defer timer.Stop()
			ctx, cancel := context.WithTimeout(service.lifecycle, 10*time.Second)
			defer cancel()
			lease, err, elapsed := acquireOther(ctx, service, aistudio.PoolScopeNormal)
			if err != nil {
				t.Fatalf("冷启动抵扣后应等到空闲账号，err=%v 用时 %s", err, elapsed)
			}
			defer func() { _ = lease.Release() }()
			if lease.Account().ID != "a@example.com" {
				t.Fatalf("取得 %s，期望空闲后的 a", lease.Account().ID)
			}
		})
	})
	t.Run("没有空闲账号", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			service := coldStartTestService(t, launch, map[string]bool{"c@example.com": true}, "a@example.com", "c@example.com")
			service.setOtherQueueWait(limit)
			release := holdLease(t, service.pool, "a@example.com")
			defer release()
			ctx, cancel := context.WithTimeout(service.lifecycle, 10*time.Second)
			defer cancel()
			lease, err, elapsed := acquireOther(ctx, service, aistudio.PoolScopeNormal)
			var busy *aistudio.CapacityBusyError
			if lease != nil || !errors.As(err, &busy) {
				t.Fatalf("lease=%v err=%v，期望号池繁忙", lease, err)
			}
			if elapsed != launch+limit {
				t.Fatalf("用时 %s，期望 冷启动 %s + 上限 %s", elapsed, launch, limit)
			}
			if busy.ColdStart != launch || !strings.Contains(err.Error(), "含现场冷启动") {
				t.Fatalf("号池繁忙错误 = %+v（%q），期望记录现场冷启动时长", busy, err.Error())
			}
			if busy.Waited != limit {
				t.Fatalf("已排队 %s，期望不含冷启动时长", busy.Waited)
			}
		})
	})
}

// TestOtherQueueWaitEgressSeparate ⑤：出口限流判定成立期间，其他模型按出口排队仍按出口自己的上限（测试改小为 400ms），
// 不因 OTHER_QUEUE_WAIT（150ms）更短而提前结束：超限的 429 原因为出口限速、上限与建议重试都是出口的；出口排队的时间从其他模型的
// 预算里扣除（延后截止时间）
func TestOtherQueueWaitEgressSeparate(t *testing.T) {
	env := newEgressEnv(t, []string{"a@example.com"}, []string{"b@example.com"}, 1, 2, 0)
	verdict := forceEgressLimited(env.service, 9*time.Second)
	coolModel(t, env.pool, "a@example.com", testRuntimeModel, egressLimitedCooldown, "限流: 出口限流短冷却，Quota exceeded")
	env.service.egressQueueWait = 400 * time.Millisecond
	env.service.setOtherQueueWait(150 * time.Millisecond)
	budget := env.service.requestBudget(testRuntimeModel, aistudio.PoolScopeNormal)
	if budget == nil || budget.primaryModel() || budget.limit != 150*time.Millisecond {
		t.Fatalf("预算 = %+v，期望其他模型的 150ms 预算", budget)
	}
	// 流式请求：出口排队延后了截止时间，写出响应头前的等待同步延长（否则先排出口、再排容量时 429 晚于写出响应头的时刻）
	hold := aistudio.NewStreamStartHold()
	budget.holdStreamStart(hold)
	ctx, cancel := context.WithTimeout(env.service.lifecycle, 10*time.Second)
	defer cancel()
	selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}
	startedAt := time.Now()
	_, err := env.service.acquireWarmLease(withLeaseWaitBudget(ctx, budget), selection)
	elapsed := time.Since(startedAt)
	var busy *aistudio.CapacityBusyError
	if !errors.As(err, &busy) || busy.Reason != waitReasonEgress || busy.Limit != 400*time.Millisecond || busy.Waited < 400*time.Millisecond {
		t.Fatalf("err=%v，期望按出口限速排队满出口的上限 400ms 后返回", err)
	}
	if elapsed < 350*time.Millisecond || elapsed > 3*time.Second || !busy.Until.Equal(verdict.RetryAt) {
		t.Fatalf("用时 %s、建议重试偏差 %s，期望出口上限与判定的建议重试", elapsed, busy.Until.Sub(verdict.RetryAt))
	}
	if budget.egress < 350*time.Millisecond {
		t.Fatalf("出口排队 %s 应从其他模型的预算里扣除", budget.egress)
	}
	if got := hold.Extension(); got != budget.egress {
		t.Fatalf("写出响应头前的等待延长 %s，期望与出口排队 %s 相同", got, budget.egress)
	}
}

// TestOtherBudgetIsNotPrimary 预算的身份：主用模型的预算（含测试里直接构造的字面量）按主用模型处理，其他模型的预算不是；
// 出口令牌优先、出口排队计入预算与容量排队不写进度都只对主用模型成立；出口排队只从其他模型的预算里扣除。
// 在 synctest 气泡里按假时钟走：创建预算到读剩余之间假时钟不前进，扣除 1s 出口排队后剩余正好 31s。
// 原先按墙钟计，创建预算到读剩余之间停顿 1s 以上时剩余不到 30s，CI 上会偶发失败
func TestOtherBudgetIsNotPrimary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, _ := primaryBusyService(t, nil, primaryTestA)
		service.setPrimaryModels([]string{drainProModel}, 10*time.Second)
		service.setOtherQueueWait(30 * time.Second)
		primary := service.requestBudget(drainProModel, aistudio.PoolScopeNormal)
		other := service.requestBudget(testRuntimeModel, aistudio.PoolScopeNormal)
		if !primary.primaryModel() || primary.other || primary.limit != 10*time.Second {
			t.Fatalf("主用模型的预算 = %+v", primary)
		}
		if other == nil || other.primaryModel() || !other.other || other.limit != 30*time.Second || other.quotaFailFast {
			t.Fatalf("其他模型的预算 = %+v，期望 30s、非主用、没有额度快速失败", other)
		}
		if other.expansionCredit != time.Duration(service.workers.initTimeout.Load()) || other.modelID != testRuntimeModel {
			t.Fatalf("其他模型的预算 = %+v，期望扩容抵扣上限为 INIT_TIMEOUT", other)
		}
		var none *leaseWaitBudget
		if none.primaryModel() || (&leaseWaitBudget{}).primaryModel() != true {
			t.Fatal("没有预算不算主用模型，字面量（零值）按主用模型")
		}
		if policy := service.quotaPolicyFor(other, true); policy.ultra || policy.dailyLimit != normalQuotaSwitchLimit {
			t.Fatalf("其他模型的额度换号规则 = %+v，期望与没有预算时相同（普通号池规则）", policy)
		}
		primary.creditEgress(time.Second)
		other.creditEgress(time.Second)
		none.creditEgress(time.Second)
		if primary.egress != 0 || other.egress != time.Second {
			t.Fatalf("出口排队只从其他模型的预算里扣除：主用 %s、其他 %s", primary.egress, other.egress)
		}
		if remaining := other.remaining(); remaining != 31*time.Second {
			t.Fatalf("扣除 1s 出口排队后剩余 %s，期望 31s", remaining)
		}
		// 关闭后新请求不再有预算，已创建的预算不变（进行中的请求沿用开始时的那一份）
		service.setOtherQueueWait(0)
		if budget := service.requestBudget(testRuntimeModel, aistudio.PoolScopeNormal); budget != nil {
			t.Fatalf("关闭后不应创建预算：%+v", budget)
		}
		if other.limit != 30*time.Second {
			t.Fatalf("已创建的预算上限 = %s，期望不随设置改变", other.limit)
		}
		service.setOtherQueueWait(-time.Second)
		if got := service.otherQueueWaitValue(); got != 0 {
			t.Fatalf("负数应按 0 处理，得到 %s", got)
		}
	})
}

// TestOtherBudgetRetryAfter 其他模型排队超限的建议重试为上限，限定在 1 到 30 秒（API 层另加抖动）；已排队不含出口排队与冷却等待。
// 在 synctest 气泡里按假时钟走：构造预算、exhausted 与读建议重试在同一时刻，建议重试正好是期望值、已排队正好等于上限。
// 原先按墙钟计，构造预算到 exhausted 之间停顿超过 400ms 时已排队超过上限加误差，CI 上会偶发失败
func TestOtherBudgetRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, test := range []struct {
			limit time.Duration
			want  time.Duration
		}{
			{limit: 300 * time.Millisecond, want: time.Second},
			{limit: 10 * time.Second, want: 10 * time.Second},
			{limit: 30 * time.Second, want: 30 * time.Second},
			{limit: 45 * time.Second, want: 30 * time.Second},
		} {
			budget := &leaseWaitBudget{limit: test.limit, startedAt: time.Now().Add(-test.limit - 3*time.Second), other: true, modelID: testRuntimeModel}
			budget.egress, budget.cooling = 2*time.Second, time.Second
			var busy *aistudio.CapacityBusyError
			if err := budget.exhausted(waitReasonNoSlot); !errors.As(err, &busy) {
				t.Fatalf("上限 %s：err=%v，期望号池繁忙", test.limit, err)
			}
			if retry := time.Until(busy.RetryAt()); retry != test.want {
				t.Fatalf("上限 %s：建议重试 %s，期望 %s", test.limit, retry, test.want)
			}
			if busy.Waited != test.limit {
				t.Fatalf("上限 %s：已排队 %s，期望不含 2s 出口排队与 1s 冷却等待", test.limit, busy.Waited)
			}
		}
	})
}

// TestOtherBudgetWorkerResetWait 其他模型带预算时等待同账号关闭失败 Worker 沿用默认上限（2 秒），不按主用模型的 1 秒，
// 同样不超过剩余预算的四分之一，预算用完时不等待；主用模型（预算字面量）不变。
// 在 synctest 气泡里按假时钟走：构造预算到计算等待之间假时钟不前进，剩余预算 800ms 时等待正好 200ms。
// 原先按墙钟计，构造 800ms 的预算到计算等待之间停顿超过 200ms 时等待不到 150ms，CI 上会偶发失败
func TestOtherBudgetWorkerResetWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service := &trackedService{}
		long := &leaseWaitBudget{limit: 20 * time.Second, startedAt: time.Now(), other: true}
		if got := service.workerResetWaitFor(long); got != defaultWorkerResetWait {
			t.Fatalf("其他模型预算充足时等待 = %s，期望 %s", got, defaultWorkerResetWait)
		}
		short := &leaseWaitBudget{limit: 800 * time.Millisecond, startedAt: time.Now(), other: true}
		if got := service.workerResetWaitFor(short); got != 200*time.Millisecond {
			t.Fatalf("剩余预算 800ms 时等待 = %s，期望 200ms", got)
		}
		expired := &leaseWaitBudget{limit: time.Second, startedAt: time.Now().Add(-2 * time.Second), other: true}
		if got := service.workerResetWaitFor(expired); got != 0 {
			t.Fatalf("预算用完时等待 = %s，期望不等待", got)
		}
		if got := service.workerResetWaitFor(&leaseWaitBudget{limit: 20 * time.Second, startedAt: time.Now()}); got != primaryWorkerResetWait {
			t.Fatalf("主用模型预算充足时等待 = %s，期望 %s", got, primaryWorkerResetWait)
		}
	})
}

// TestOtherQueueWritesQueueProgress 其他模型容量原因的排队照常写“排队等待”进度（满 2 秒宽限后），超限时另写“其他模型排队超过 …”一句。
// 在 synctest 气泡里按假时钟走：每 1s 一次的兜底复查正好在排队 2s 时写出第一条进度，2.5s 时超限。原先按墙钟计，宽限与上限之间只有
// 500ms：排队头 2 秒里的复查晚了超过 500ms 时，下一次复查已到 2.5s 的上限、直接按号池繁忙结束，不写进度，CI 上会偶发失败
func TestOtherQueueWritesQueueProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, pool := primaryBusyService(t, nil, primaryTestA)
		release := holdLease(t, pool, primaryTestA)
		defer release()
		service.setOtherQueueWait(2500 * time.Millisecond)
		text, err, _ := runOtherRequest(t, service, "req-other-progress", 20*time.Second)
		var busy *aistudio.CapacityBusyError
		if text != "" || !errors.As(err, &busy) {
			t.Fatalf("text=%q err=%v，期望号池繁忙", text, err)
		}
		if lines := queueProgressLines(service, "req-other-progress", "排队等待 | 原因=账号全部忙碌"); len(lines) == 0 {
			t.Fatal("其他模型容量原因的排队应照常写排队进度")
		}
		if !progressLoggedAll(service, "其他模型排队超过 2.5s，立即返回 429 | 原因=账号全部忙碌", " | 热忙碌=1") {
			t.Fatal("应写其他模型排队超限的一句（带候选快照）")
		}
		if progressLogged(service, "主用模型排队超过") {
			t.Fatal("其他模型不应写主用模型排队超限")
		}
	})
}

// TestOtherQueueBusyNoModelFallback 其他模型排队超限（号池繁忙）不交给 MODEL_FALLBACKS：账号有额度只是都在忙，改用其他模型只会多排一轮。
// 对照：同一个模型候选全部冷却时照常改用
func TestOtherQueueBusyNoModelFallback(t *testing.T) {
	accounts := ultraTestIDs(2)
	t.Run("对照：全部冷却照常改用", func(t *testing.T) {
		upstream := &fallbackUpstream{}
		service, pool := fallbackService(t, upstream, aistudio.BenefitTierUltra, config.ModelFallbackScopeUltra, accounts...)
		setUltraPrimaryModels(service, nil, 0)
		service.setOtherQueueWait(150 * time.Millisecond)
		coolAll(t, pool, fallbackSource, 3*time.Hour, accounts...)
		result := runFallbackRequest(t, service, aistudio.PoolScopeUltra, aistudio.GenerateRequest{Model: fallbackSource})
		if result.err != nil || result.served != fallbackTarget {
			t.Fatalf("err=%v served=%q，全部冷却时应改用目标模型", result.err, result.served)
		}
	})
	t.Run("号池繁忙不改用", func(t *testing.T) {
		upstream := &fallbackUpstream{}
		service, pool := fallbackService(t, upstream, aistudio.BenefitTierUltra, config.ModelFallbackScopeUltra, accounts...)
		setUltraPrimaryModels(service, nil, 0)
		service.setOtherQueueWait(150 * time.Millisecond)
		pool.SetPerAccountConcurrency(1)
		for _, accountID := range accounts {
			release := holdLease(t, pool, accountID)
			defer release()
		}
		result := runFallbackRequest(t, service, aistudio.PoolScopeUltra, aistudio.GenerateRequest{Model: fallbackSource})
		var busy *aistudio.CapacityBusyError
		if !errors.As(result.err, &busy) || len(upstream.models()) != 0 || progressLogged(service, "MODEL_FALLBACKS") || result.served != fallbackSource {
			t.Fatalf("err=%v 上游=%v served=%q，其他模型排队超限应照原样按号池繁忙返回", result.err, upstream.models(), result.served)
		}
		if !progressLogged(service, "其他模型排队超过 150ms，立即返回 429") {
			t.Fatal("应写其他模型排队超限的一句")
		}
	})
}

// countAcquireUpstream 为计数请求的上游：像 PooledService 一样用请求的 context 经 AcquireFor 取租约，记下 context 里有没有排队预算
type countAcquireUpstream struct {
	channelRecorder
	pool      *aistudio.AccountPool
	budgeted  atomic.Bool
	acquiring atomic.Int32
}

func (upstream *countAcquireUpstream) CountTokens(ctx context.Context, request aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	if leaseWaitBudgetFromContext(ctx) != nil {
		upstream.budgeted.Store(true)
	}
	upstream.acquiring.Add(1)
	lease, err := upstream.pool.AcquireFor(ctx, aistudio.AccountSelection{
		ModelID: strings.TrimPrefix(request.Model, "models/"), Method: "countTokens",
	})
	if err != nil {
		return aistudio.TokenCount{}, err
	}
	_ = lease.Release()
	return aistudio.TokenCount{InputTokens: 7}, nil
}

// TestOtherQueueSkipsDataRequests ⑧：非生成请求（CountTokens）不经生成的选号，不带排队预算：账号忙碌时照原样等账号空闲
// （超过 OTHER_QUEUE_WAIT 也不按号池繁忙结束）。在 synctest 气泡里按假时钟走：占住账号到开始计数之间假时钟不前进，
// 600ms 的占用整段落在计数请求里，用时正好 600ms。原先按墙钟计，占住账号（AfterFunc 开始计时）到开始计数之间停顿超过约 100ms 时，
// 计数请求只等到剩下的不到 500ms，CI 上会偶发失败
func TestOtherQueueSkipsDataRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &countAcquireUpstream{}
		service, pool := runningGenerateService(t, upstream, context.Background(), time.Minute, primaryTestA)
		upstream.pool = pool
		pool.SetPerAccountConcurrency(1)
		service.setOtherQueueWait(150 * time.Millisecond)
		release := holdLease(t, pool, primaryTestA)
		timer := time.AfterFunc(600*time.Millisecond, release)
		defer timer.Stop()
		startedAt := time.Now()
		count, err := service.CountTokens(service.lifecycle, aistudio.TokenCountRequest{Model: testRuntimeModel})
		elapsed := time.Since(startedAt)
		if err != nil || count.InputTokens != 7 {
			t.Fatalf("count=%+v err=%v，计数请求应等到账号空闲后成功", count, err)
		}
		if elapsed != 600*time.Millisecond {
			t.Fatalf("用时 %s，期望等到账号在 600ms 空闲，没有按 150ms 的上限提前结束", elapsed)
		}
		if upstream.budgeted.Load() || upstream.acquiring.Load() != 1 {
			t.Fatalf("计数请求不应带排队预算：budgeted=%v acquiring=%d", upstream.budgeted.Load(), upstream.acquiring.Load())
		}
	})
}

// TestOtherQueueStreamStartWait 流式请求写出响应头前的等待：其他模型为 max(OTHER_QUEUE_WAIT, 出口限流时的出口上限) + 5s；
// 两者都没有时为 0（API 层按心跳间隔）；主用模型不受 OTHER_QUEUE_WAIT 影响；runtimeManager 转交同样的结果
func TestOtherQueueStreamStartWait(t *testing.T) {
	service, pool := firstEventTestService(t, &channelRecorder{}, 0, "a@example.com")
	service.egress = newEgressGuard(pool, service.requests)
	manager := &runtimeManager{current: &runtimeGeneration{service: service}}
	ctx := normalPoolContext()
	check := func(name string, model string, want time.Duration) {
		t.Helper()
		if got := service.StreamStartWait(ctx, model); got != want {
			t.Fatalf("%s：StreamStartWait = %s，期望 %s", name, got, want)
		}
		if got := manager.StreamStartWait(ctx, model); got != want {
			t.Fatalf("%s：runtimeManager.StreamStartWait = %s，期望 %s", name, got, want)
		}
	}
	check("关闭、没有出口判定", testRuntimeModel, 0)
	service.setOtherQueueWait(30 * time.Second)
	check("默认 30s", testRuntimeModel, 35*time.Second)
	service.setOtherQueueWait(40 * time.Second)
	check("40s", testRuntimeModel, 45*time.Second)
	forceEgressLimited(service, 7*time.Second)
	check("出口限流、40s 大于出口上限", testRuntimeModel, 45*time.Second)
	service.setOtherQueueWait(10 * time.Second)
	check("出口限流、10s 小于出口上限", testRuntimeModel, egressQueueWaitMax+primaryStreamStartGrace)
	service.setOtherQueueWait(0)
	check("出口限流、关闭", testRuntimeModel, egressQueueWaitMax+primaryStreamStartGrace)
	service.egressQueueWait = 2 * time.Second
	service.setOtherQueueWait(10 * time.Second)
	check("出口上限 2s、10s", testRuntimeModel, 15*time.Second)
	service.setPrimaryModels([]string{testRuntimeModel}, 3*time.Second)
	check("主用模型", testRuntimeModel, 3*time.Second+primaryStreamStartGrace)
}

// TestStreamedOtherBusyReturnsHTTPStatus API 测试：其他模型的流式请求排队超过 OTHER_QUEUE_WAIT（11s，大于 API 层默认的 10 秒心跳间隔）时
// 以 HTTP 429 返回，不是先回 200 再在流内报错：带 Retry-After、X-AIStudio2API-Reason: local_queue 与官方限流文案，在 上限 + 5 秒之前返回。
// 在 synctest 气泡里按假时钟走（-short 的跳过与 t.Parallel 不变，在气泡外）：正好在 11s 时以 429 返回，排队超限到写 Retry-After 之间
// 假时钟不前进，建议间隔正好 11s。原先按墙钟计，排队超限到写 Retry-After 之间停顿 1s 以上时建议间隔不到 10s、向上取整为 10 秒，
// 随机抖动为 0 时 Retry-After 小于 11，CI 上会偶发失败
func TestStreamedOtherBusyReturnsHTTPStatus(t *testing.T) {
	if testing.Short() {
		t.Skip("需要约 11 秒")
	}
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const limit = 11 * time.Second
		service, pool := primaryBusyService(t, nil, primaryTestA)
		release := holdLease(t, pool, primaryTestA)
		defer release()
		service.setOtherQueueWait(limit)
		service.state.Store(serviceRunning)
		service.dataContext = service.lifecycle
		if wait := service.StreamStartWait(normalPoolContext(), testRuntimeModel); wait != limit+primaryStreamStartGrace {
			t.Fatalf("StreamStartWait = %s", wait)
		}
		handler := api.NewHandler(service, api.Config{APIKey: "sk-test"})
		body := `{"model":"` + testRuntimeModel + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		request.Header.Set("Authorization", "Bearer sk-test")
		request.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		startedAt := time.Now()
		handler.ServeHTTP(recorder, request)
		elapsed := time.Since(startedAt)
		if recorder.Code != http.StatusTooManyRequests || strings.Contains(recorder.Header().Get("Content-Type"), "event-stream") {
			t.Fatalf("status=%d content-type=%q 用时 %s body=%s，期望以 HTTP 429 返回", recorder.Code,
				recorder.Header().Get("Content-Type"), elapsed, recorder.Body.String())
		}
		if elapsed != limit {
			t.Fatalf("用时 %s，期望正好在上限 %s 时返回", elapsed, limit)
		}
		if seconds, err := strconv.Atoi(recorder.Header().Get("Retry-After")); err != nil || seconds < 11 || seconds > 13 {
			t.Fatalf("Retry-After = %q，期望上限 11 秒加不超过 2 秒的抖动", recorder.Header().Get("Retry-After"))
		}
		if reason := recorder.Header().Get(api.LimitReasonHeader); reason != api.LimitReasonLocalQueue {
			t.Fatalf("%s = %q，期望 %s", api.LimitReasonHeader, reason, api.LimitReasonLocalQueue)
		}
		var payload struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil || payload.Error.Code != "rate_limit_exceeded" ||
			!strings.HasPrefix(payload.Error.Message, "Resource has been exhausted (e.g. check quota).") ||
			strings.Contains(recorder.Body.String(), "号池繁忙") {
			t.Fatalf("错误对象 = %s err=%v，期望与号池繁忙相同的官方限流文案", recorder.Body.String(), err)
		}
	})
}

// TestOtherBudgetNoEgressPriority 出口令牌优先权按“是否主用模型”判断，不因其他模型带了排队预算而改变：出口令牌桶受限、桶为空时，
// 其他模型（带 OTHER_QUEUE_WAIT 的预算）不能取得留给主用模型的令牌，按出口限速排队到出口上限后 429；同一模型列为主用模型后立即取得。
// 在 synctest 气泡里按假时钟走（requireEgressPool 的跳过留在气泡里）：其他模型正好排 300ms 后 429，主用模型在同一时刻（用时正好 0）
// 取得令牌。原先按墙钟计，第二次选号中或返回到量用时之间停顿 1s 以上时用时超过 1s，CI 上会偶发失败
func TestOtherBudgetNoEgressPriority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		service, pool := firstEventTestService(t, &channelRecorder{}, 0, "a@example.com")
		requireEgressPool(t, pool)
		service.egress = newEgressGuard(pool, service.requests)
		service.egressQueueWait = 300 * time.Millisecond
		service.setOtherQueueWait(30 * time.Second)
		pool.SetEgressRateLimit("", aistudio.EgressLaneNormal, 1)
		defer pool.SetEgressRateLimit("", aistudio.EgressLaneNormal, 0)
		ctx, cancel := context.WithTimeout(service.lifecycle, 10*time.Second)
		defer cancel()

		lease, err, elapsed := acquireOther(ctx, service, aistudio.PoolScopeNormal)
		var busy *aistudio.CapacityBusyError
		if lease != nil || !errors.As(err, &busy) || busy.Reason != waitReasonEgress || busy.Limit != 300*time.Millisecond {
			t.Fatalf("lease=%v err=%v，其他模型在空桶时不应取得主用模型的预留令牌，期望按出口限速排队超限", lease, err)
		}
		if elapsed != 300*time.Millisecond {
			t.Fatalf("用时 %s，期望按出口上限正好排队 300ms", elapsed)
		}

		service.setPrimaryModels([]string{testRuntimeModel}, 5*time.Second)
		lease, err, elapsed = acquireOther(ctx, service, aistudio.PoolScopeNormal)
		if err != nil || lease == nil || elapsed != 0 {
			t.Fatalf("lease=%v err=%v 用时 %s，主用模型应立即取得预留的令牌（假时钟下用时 0）", lease, err, elapsed)
		}
		_ = lease.Release()
	})
}

// TestOtherBudgetOutsideQueue 其他模型的预算只计选号里的排队：离开排队（取得租约开始尝试、回到原账号等 Worker 关闭）期间截止时间随时间延后、
// 剩余预算不变，下一次选号开始时回到排队，离开的时长记进 outside，流式请求写出响应头前的等待同步延长；出口排队同样延长。
// 已离开时不重复记；主用模型的预算按墙钟计（离开不做任何事，Ultra 主用模型只为现场冷启动推迟写出响应头），没有预算时都安全。
// 在 synctest 气泡里按假时钟走：sleep 只推进假时钟，离开排队正好 200ms、回到排队后正好 100ms，剩余预算、离开的时长、已排队与总耗时
// 都是确定的值。原先按墙钟计，回到排队之后到构造排队超限之间停顿超过约 400ms 时已排队超过 200ms，CI 上会偶发失败
func TestOtherBudgetOutsideQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := aistudio.NewStreamStartHold()
		budget := &leaseWaitBudget{limit: time.Second, startedAt: time.Now(), other: true, modelID: testRuntimeModel}
		budget.holdStreamStart(hold)
		if budget.creditHold != hold || budget.streamHold != nil {
			t.Fatalf("其他模型的预算应只记下延长用的等待记录：%+v", budget)
		}
		streamStarted := time.Now()
		if !budget.leaveQueue() || budget.leaveQueue() {
			t.Fatal("第一次离开排队应开始一段，已离开时不重复记")
		}
		if got := hold.Limit(streamStarted, 5*time.Second); got < time.Hour {
			t.Fatalf("离开排队期间写出响应头前的等待上限 %s，期望不按等待到期（只受 API 层的总上限约束）", got)
		}
		time.Sleep(200 * time.Millisecond)
		if remaining := budget.remaining(); remaining != time.Second {
			t.Fatalf("离开排队期间剩余预算 %s，期望保持 1s", remaining)
		}
		budget.beginAttempt()
		if budget.attempts != 1 || !budget.awaySince.IsZero() || budget.outside != 200*time.Millisecond {
			t.Fatalf("下一次选号开始时应回到排队并记下离开的时长：%+v", budget)
		}
		if got := hold.Extension(); got != budget.outside {
			t.Fatalf("写出响应头前的等待延长 %s，期望与离开排队的 %s 相同", got, budget.outside)
		}
		if got := hold.Limit(streamStarted, 5*time.Second); got != 5*time.Second+budget.outside {
			t.Fatalf("回到排队后写出响应头前的等待上限 %s，期望恢复按到期判断：5s + 离开的 %s", got, budget.outside)
		}
		// 回到排队后照常计时
		before := budget.remaining()
		time.Sleep(100 * time.Millisecond)
		if after := budget.remaining(); before-after != 100*time.Millisecond {
			t.Fatalf("回到排队后剩余预算 %s → %s，期望照常减少 100ms", before, after)
		}
		budget.rejoinQueue()
		budget.creditEgress(300 * time.Millisecond)
		if got := hold.Extension(); got != budget.outside+300*time.Millisecond {
			t.Fatalf("出口排队后写出响应头前的等待延长 %s，期望 %s", got, budget.outside+300*time.Millisecond)
		}
		var busy *aistudio.CapacityBusyError
		if err := budget.exhausted(waitReasonNoSlot); !errors.As(err, &busy) || busy.Waited != 0 || busy.Elapsed != 300*time.Millisecond {
			t.Fatalf("err=%v，已排队应不含离开排队与出口排队的时长", err)
		}

		// 主用模型：按墙钟计，离开排队不做任何事；普通号池的主用模型不记等待记录，Ultra 主用模型只记现场冷启动用的那份
		primaryHold := aistudio.NewStreamStartHold()
		primary := &leaseWaitBudget{limit: time.Second, startedAt: time.Now()}
		primary.holdStreamStart(primaryHold)
		if primary.leaveQueue() || primary.creditHold != nil || primary.streamHold != nil {
			t.Fatalf("普通号池主用模型的预算不应离开排队或记等待记录：%+v", primary)
		}
		time.Sleep(100 * time.Millisecond)
		primary.beginAttempt()
		primary.creditEgress(time.Second)
		if primary.outside != 0 || primary.egress != 0 || primaryHold.Extension() != 0 || primary.remaining() != 900*time.Millisecond {
			t.Fatalf("主用模型的预算按墙钟计：%+v 延长 %s", primary, primaryHold.Extension())
		}
		ultra := &leaseWaitBudget{limit: time.Second, startedAt: time.Now(), quotaFailFast: true}
		ultra.holdStreamStart(primaryHold)
		if ultra.streamHold != primaryHold || ultra.creditHold != nil || ultra.leaveQueue() {
			t.Fatalf("Ultra 主用模型的预算 = %+v", ultra)
		}
		var none *leaseWaitBudget
		none.holdStreamStart(hold)
		none.rejoinQueue()
		if none.leaveQueue() {
			t.Fatal("没有预算时不应离开排队")
		}
	})
}

// TestOtherBudgetExcludesFailedAttempts 其他模型的排队预算不计失败的尝试（与主用模型不同，主用模型见 TestPrimaryBudgetSharedAcrossAttempts）：
// 第一次尝试在 a-bad 上 600ms 后 403（换号，不退避），b-good 正忙。b-good 在上限之内空出时等到它、请求成功（原先按墙钟计，600ms 的尝试
// 就用完了 500ms 的上限，换号时立即 429）；一直忙时在失败后再排满上限才以号池繁忙结束，已排队不含那次尝试。
// 两个子测试各在自己的 synctest 气泡里按假时钟走：失败的尝试正好 600ms，换号排队的截止时间在 1.1s，b-good 正好在 900ms 空出；
// 一直忙时请求正好在 1.1s 结束、已排队正好 500ms。原先按墙钟计，放出 b-good 的协程（AfterFunc）晚了超过约 200ms 时截止时间先到、
// 请求按号池繁忙结束；尝试中或请求结束到量用时之间停顿超过 400ms 时用时超过 尝试 + 上限 + 误差，CI 上会偶发失败
func TestOtherBudgetExcludesFailedAttempts(t *testing.T) {
	const limit = 500 * time.Millisecond
	const delay = 600 * time.Millisecond
	t.Run("失败后等到空闲账号", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			upstream := &forbiddenUpstream{denied: map[string]bool{forbiddenBad: true}, quota: map[string]bool{}, delay: delay}
			service, pool := primaryBusyService(t, upstream, forbiddenBad, forbiddenGood)
			service.setOtherQueueWait(limit)
			release := holdLease(t, pool, forbiddenGood)
			// 失败后约 300ms（不到上限）空出
			timer := time.AfterFunc(delay+300*time.Millisecond, release)
			defer timer.Stop()
			text, err, elapsed := runOtherRequest(t, service, "req-other-attempt-ok", 20*time.Second)
			if err != nil || text != "hello" {
				t.Fatalf("text=%q err=%v 用时 %s，失败的尝试不计入上限，期望换号排队约 300ms 后成功", text, err, elapsed)
			}
			if calls := upstream.called(); len(calls) != 2 || calls[0] != forbiddenBad || calls[1] != forbiddenGood {
				t.Fatalf("上游调用 = %v，期望先 a-bad 后 b-good", calls)
			}
			if progressLogged(service, "其他模型排队超过") {
				t.Fatal("没有排队超限，不应写排队超过上限")
			}
		})
	})
	t.Run("失败后一直忙", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			upstream := &forbiddenUpstream{denied: map[string]bool{forbiddenBad: true}, quota: map[string]bool{}, delay: delay}
			service, pool := primaryBusyService(t, upstream, forbiddenBad, forbiddenGood)
			service.setOtherQueueWait(limit)
			release := holdLease(t, pool, forbiddenGood)
			defer release()
			text, err, elapsed := runOtherRequest(t, service, "req-other-attempt-busy", 20*time.Second)
			var busy *aistudio.CapacityBusyError
			if text != "" || !errors.As(err, &busy) {
				t.Fatalf("text=%q err=%v，期望号池繁忙", text, err)
			}
			if elapsed != delay+limit {
				t.Fatalf("用时 %s，期望 尝试 %s + 上限 %s", elapsed, delay, limit)
			}
			if busy.Attempt != 2 || busy.Elapsed != delay+limit || busy.Waited != limit {
				t.Fatalf("号池繁忙错误 = %+v，期望第 2 次尝试、已排队 %s（不含 %s 的尝试）", busy, limit, delay)
			}
			if calls := upstream.called(); len(calls) != 1 || calls[0] != forbiddenBad {
				t.Fatalf("上游调用 = %v，期望只有 a-bad 一次", calls)
			}
		})
	})
}

// TestOtherQueueQuotaSwitchKeepsFallback 源模型是其他模型、额度快用完：第一次尝试 600ms 后每日额度 429，换号时另一个账号正忙、
// 在上限（300ms）之内空出。排队预算不计那次尝试：等到它、再 429、候选全部冷却后照常按 MODEL_FALLBACKS 改用目标模型
// （原先预算按墙钟计，换号时预算已被那次尝试用完，按号池繁忙结束、不改用）。在 synctest 气泡里按假时钟走：那次尝试正好 600ms、
// 不计入预算，换号排队的截止时间在 900ms，账号正好在 800ms 空出。原先测试按墙钟计，只留约 100ms 余量，放出账号的协程（AfterFunc）
// 晚了超过约 100ms 时截止时间先到、请求按号池繁忙结束、不改用，CI 上会偶发失败
func TestOtherQueueQuotaSwitchKeepsFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		accounts := ultraTestIDs(2)
		upstream := &fallbackUpstream{fail: map[string]func(string) error{fallbackSource: func(string) error {
			time.Sleep(600 * time.Millisecond)
			return ultraDailyQuotaError()
		}}}
		service, pool := fallbackService(t, upstream, aistudio.BenefitTierUltra, config.ModelFallbackScopeUltra, accounts...)
		setUltraPrimaryModels(service, nil, 0)
		service.setOtherQueueWait(300 * time.Millisecond)
		pool.SetPerAccountConcurrency(1)
		release := holdLease(t, pool, accounts[1])
		timer := time.AfterFunc(800*time.Millisecond, release)
		defer timer.Stop()
		result := runFallbackRequest(t, service, aistudio.PoolScopeUltra, aistudio.GenerateRequest{ID: "req-other-quota-fallback", Model: fallbackSource})
		if result.err != nil || result.served != fallbackTarget {
			t.Fatalf("err=%v served=%q，期望等到空出的账号、候选全部冷却后改用目标模型", result.err, result.served)
		}
		if models := upstream.models(); len(models) != 3 || models[0] != fallbackSource || models[1] != fallbackSource || models[2] != fallbackTarget {
			t.Fatalf("上游调用 = %v，期望源模型两次后改用目标模型", models)
		}
		if !progressLogged(service, "按 MODEL_FALLBACKS 改用") || progressLogged(service, "其他模型排队超过") {
			t.Fatal("应写改用一句，不应写排队超限")
		}
	})
}

// TestOtherQueueFallbackEndsAway 源模型是其他模型，每日额度失败超过换号上限（最后一次尝试失败后不再选号）后按 MODEL_FALLBACKS
// 改用目标模型（Ultra 主用模型，它的尝试不开始不在排队的一段）：源模型最后一次尝试开始的不在排队的一段在改用时结束，流式请求写出响应头前
// 的等待恢复按到期判断、从改用时刻起按目标模型计，不会因为这段一直没结束而扣到 API 层的总上限；那次尝试在改用之前的约 500ms 也不算进
// 改用之后的等待
func TestOtherQueueFallbackEndsAway(t *testing.T) {
	accounts := ultraTestIDs(normalQuotaSwitchLimit + 1)
	const lastAttempt = 500 * time.Millisecond
	var failures atomic.Int32
	var targetCalled atomic.Int64
	upstream := &fallbackUpstream{fail: map[string]func(string) error{
		fallbackSource: func(string) error {
			if failures.Add(1) == normalQuotaSwitchLimit+1 {
				time.Sleep(lastAttempt)
			}
			return ultraDailyQuotaError()
		},
		fallbackTarget: func(string) error {
			targetCalled.CompareAndSwap(0, time.Now().UnixNano())
			return nil
		},
	}}
	service, _ := fallbackService(t, upstream, aistudio.BenefitTierUltra, config.ModelFallbackScopeUltra, accounts...)
	setUltraPrimaryModels(service, []string{fallbackTarget}, 10*time.Second)
	service.setOtherQueueWait(30 * time.Second)
	hold := aistudio.NewStreamStartHold()
	ctx, cancel := context.WithTimeout(aistudio.WithStreamStartHold(aistudio.ContextWithPoolScope(service.lifecycle, aistudio.PoolScopeUltra), hold), 20*time.Second)
	defer cancel()
	startedAt := time.Now()
	events, err := service.Generate(ctx, aistudio.GenerateRequest{
		ID: "req-other-fallback-away", Model: fallbackSource,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for event := range events {
		switch event.Kind {
		case aistudio.EventText:
			text += event.Text
		case aistudio.EventError:
			err = event.Err
		}
	}
	if err != nil || text != "reply from "+fallbackTarget {
		t.Fatalf("text=%q err=%v 上游调用=%v，期望源模型每日额度失败超过换号上限后改用目标模型", text, err, upstream.models())
	}
	if models := upstream.models(); len(models) != normalQuotaSwitchLimit+2 || models[len(models)-1] != fallbackTarget {
		t.Fatalf("上游调用 = %v，期望源模型 %d 次后改用目标模型", models, normalQuotaSwitchLimit+1)
	}
	limit := hold.Limit(startedAt, time.Second)
	if limit > time.Hour {
		t.Fatal("改用之后写出响应头前的等待仍不按到期判断：源模型最后一次尝试开始的一段没有结束")
	}
	// 从改用时刻起按目标模型的等待（Ultra 主用模型的排队上限 10s 加 5s）；改用时刻不晚于目标模型的上游调用
	targetWait := 10*time.Second + primaryStreamStartGrace
	latest := time.Unix(0, targetCalled.Load()).Sub(startedAt) + targetWait + 100*time.Millisecond
	if limit < lastAttempt+targetWait || limit > latest {
		t.Fatalf("写出响应头前的等待上限 %s，期望在 %s 与 %s 之间（改用时刻起 %s，不含改用之前那次尝试的 %s）",
			limit, lastAttempt+targetWait, latest, targetWait, lastAttempt)
	}
}

// TestOtherQueueReturnToDeferredNotCounted 回到原账号等失败的 Worker 关闭（换号没有可用账号）不是因容量原因排队：其他模型的排队预算
// 不计这段时间，流式请求写出响应头前的等待同步延长同样的时长（在原账号重放后的排队超限仍以 HTTP 状态返回）
func TestOtherQueueReturnToDeferredNotCounted(t *testing.T) {
	upstream := newWorkerFailureService(map[string]int{resetTestAlice: 1})
	service, _ := workerResetTestService(t, upstream, resetTestAlice, resetTestBob)
	service.setOtherQueueWait(30 * time.Second)
	// bob 不支持该模型：没等到 alice 关闭就换号时找不到账号，回到 alice 等关闭结束
	if err := service.pool.SetCatalog(resetTestBob, aistudio.BenefitTierFree, []aistudio.Model{{
		ID: "other-model", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
	}}); err != nil {
		t.Fatal(err)
	}
	holder := newSiblingHolder(service.pool)
	upstream.beforeFail = holder.hold
	hold := aistudio.NewStreamStartHold()
	results := make(chan resetTestResult, 1)
	go func() {
		request := aistudio.GenerateRequest{
			ID: "req-other-deferred", Model: testRuntimeModel,
			Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
		}
		requestCtx, requestCancel := context.WithTimeout(service.lifecycle, 20*time.Second)
		defer requestCancel()
		events := make(chan aistudio.Event, 8)
		go service.generateWithRetry(aistudio.WithStreamStartHold(service.lifecycle, hold), requestCtx, requestCancel, time.Now(), request, "",
			events, newGenerationDiagnostics(request, "未发送"))
		var result resetTestResult
		for event := range events {
			switch event.Kind {
			case aistudio.EventText:
				result.text += event.Text
			case aistudio.EventError:
				result.err = event.Err
			}
		}
		results <- result
	}()
	sibling := holder.lease(t)
	deadline := time.Now().Add(5 * time.Second)
	for !progressLogged(service, "换号没有可用账号，回到原账号等待 Worker 恢复后重放") {
		if time.Now().After(deadline) {
			t.Fatal("换号找不到账号时应回到原账号等待")
		}
		time.Sleep(10 * time.Millisecond)
	}
	extensionBefore := hold.Extension()
	time.Sleep(600 * time.Millisecond)
	if err := sibling.Release(); err != nil {
		t.Fatal(err)
	}
	result := awaitResetTestResult(t, results, 10*time.Second)
	if result.err != nil || result.text != "hello" {
		t.Fatalf("text=%q err=%v，期望回到原账号重放成功", result.text, result.err)
	}
	if got := hold.Extension() - extensionBefore; got < 550*time.Millisecond {
		t.Fatalf("回到原账号等关闭的约 600ms 只让写出响应头前的等待延长了 %s，期望不计入排队预算、同步延长", got)
	}
}

// firstForbiddenUpstream 为出口令牌桶测试的上游：每次调用先记一次发往上游（消耗出口令牌，释放租约时不退还），第一次调用返回 403
// （单模型无权限，换号），之后正常回复
type firstForbiddenUpstream struct {
	mu    sync.Mutex
	calls []string
}

func (upstream *firstForbiddenUpstream) Models(context.Context) ([]aistudio.Model, error) {
	return nil, nil
}

func (upstream *firstForbiddenUpstream) CountTokens(context.Context, aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	return aistudio.TokenCount{}, nil
}

func (upstream *firstForbiddenUpstream) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
		lease.RecordGenerationSent()
	}
	upstream.mu.Lock()
	upstream.calls = append(upstream.calls, request.AccountID)
	first := len(upstream.calls) == 1
	upstream.mu.Unlock()
	if first {
		return nil, &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusForbidden, Code: 7, Message: "The caller does not have permission"}
	}
	events := make(chan aistudio.Event, 2)
	events <- aistudio.Event{Kind: aistudio.EventText, Text: "hello"}
	events <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "STOP"}
	close(events)
	return events, nil
}

func (upstream *firstForbiddenUpstream) called() []string {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	return append([]string(nil), upstream.calls...)
}

// TestOtherQueueEgressBudgetPerRequest 默认配置（OTHER_QUEUE_WAIT>0）下其他模型按出口排队仍整个请求累计（egressQueueWait，测试改小为 1.5s），
// 换号不重新计时：出口令牌桶每秒一个令牌（非主用模型第一个令牌在 1 秒后），第一次选号按出口限速排约 1s 后取得租约，尝试 403 换号；
// 下一个令牌还要约 1s，第二次选号只剩约 0.5s 的出口排队额度，到时按出口限速 429 结束。若换号重新得到一份完整的 1.5s，
// 第二次选号会等到下一个令牌、在另一个账号上成功。在 synctest 气泡里按假时钟走：令牌桶同样按假时钟补令牌，
// 两次选号的出口排队合计正好 1.5s。原先按墙钟计、留 400ms 误差，排队中或请求结束到量用时之间停顿超过 400ms 时用时超过上限加误差，
// CI 上会偶发失败
func TestOtherQueueEgressBudgetPerRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const egressLimit = 1500 * time.Millisecond
		upstream := &firstForbiddenUpstream{}
		service, pool := firstEventTestService(t, upstream, 0, "a@example.com", "b@example.com")
		requireEgressPool(t, pool)
		service.egress = newEgressGuard(pool, service.requests)
		service.egressQueueWait = egressLimit
		service.setOtherQueueWait(30 * time.Second)
		pool.SetEgressRateLimit("", aistudio.EgressLaneNormal, 60)
		defer pool.SetEgressRateLimit("", aistudio.EgressLaneNormal, 0)
		text, err, elapsed := runOtherRequest(t, service, "req-other-egress-request", 20*time.Second)
		var busy *aistudio.CapacityBusyError
		if text != "" || !errors.As(err, &busy) || busy.Reason != waitReasonEgress || busy.Limit != egressLimit {
			t.Fatalf("text=%q err=%v calls=%v，期望第二次选号用完整个请求剩下的出口排队额度后按出口限速 429 结束", text, err, upstream.called())
		}
		if calls := upstream.called(); len(calls) != 1 {
			t.Fatalf("上游调用 = %v，期望只有第一次的 403", calls)
		}
		if elapsed != egressLimit {
			t.Fatalf("用时 %s，期望两次选号的出口排队合计 %s", elapsed, egressLimit)
		}
	})
}

// TestStreamedOtherBusyAfterFailedAttemptReturnsHTTPStatus API 测试：其他模型的流式请求一次尝试 403 后换号、号池一直忙，排队到
// OTHER_QUEUE_WAIT 后 429，两种情况都以 HTTP 429 返回，不是先回 200 再在流内报错。写出响应头前的等待为 API 层默认的 10 秒（上限加 5 秒
// 不到 10 秒），那次尝试不计入排队预算、截止时间随之延后：
//   - 尝试在 10 秒之前结束（第一次尝试 6 秒后 403，上限 5s，约 11 秒时 429）：回到排队时按那次尝试的时长同步延长；
//   - 尝试跨过 10 秒（先排约 0.5 秒才取得租约，尝试 10 秒后 403，上限 1s，约 11 秒时 429）：尝试进行中不按等待到期写出响应头。
//     原先只在回到排队时延长，响应头在 10 秒时已按时提交，之后的 429 成了 200 之后的流内错误（与总时长是否超过约 45 秒无关）
//
// 每个子测试在自己的 synctest 气泡里按假时钟走（-short 的跳过与 t.Parallel 不变，在气泡外）：a-bad 正好在 0.5s 空出，
// 两种情况都正好在 尝试 + 上限（11s）时以 429 返回。原先按墙钟计，放出 a-bad 的协程（AfterFunc）晚了超过 500ms 时 1s 的上限先到，
// 请求没有尝试就在约 1s 时以号池繁忙结束；请求结束到量用时之间停顿超过 2s 时用时超过上限，CI 上会偶发失败
func TestStreamedOtherBusyAfterFailedAttemptReturnsHTTPStatus(t *testing.T) {
	if testing.Short() {
		t.Skip("需要约 11 秒")
	}
	t.Parallel()
	cases := []struct {
		name        string
		queueBefore time.Duration
		delay       time.Duration
		limit       time.Duration
		// straddle 为尝试跨过原来写出响应头的时刻（API 层的等待为默认的 10 秒与 StreamStartWait 中较长者）
		straddle bool
	}{
		{name: "尝试在写出响应头之前结束", delay: 6 * time.Second, limit: 5 * time.Second},
		{name: "尝试跨过写出响应头的时刻", queueBefore: 500 * time.Millisecond, delay: 10 * time.Second, limit: time.Second, straddle: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				upstream := &forbiddenUpstream{denied: map[string]bool{forbiddenBad: true}, quota: map[string]bool{}, delay: test.delay}
				service, pool := primaryBusyService(t, upstream, forbiddenBad, forbiddenGood)
				release := holdLease(t, pool, forbiddenGood)
				defer release()
				if test.queueBefore > 0 {
					// a-bad 先被占着：请求排 queueBefore 才取得它的租约
					timer := time.AfterFunc(test.queueBefore, holdLease(t, pool, forbiddenBad))
					defer timer.Stop()
				}
				service.setOtherQueueWait(test.limit)
				service.state.Store(serviceRunning)
				service.dataContext = service.lifecycle
				commit := max(10*time.Second, service.StreamStartWait(normalPoolContext(), testRuntimeModel))
				if straddled := commit > test.queueBefore && commit < test.queueBefore+test.delay; straddled != test.straddle {
					t.Fatalf("原来写出响应头的时刻 %s，尝试从 %s 到 %s，与用例不符", commit, test.queueBefore, test.queueBefore+test.delay)
				}
				handler := api.NewHandler(service, api.Config{APIKey: "sk-test"})
				body := `{"model":"` + testRuntimeModel + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`
				request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
				request.Header.Set("Authorization", "Bearer sk-test")
				request.Header.Set("Content-Type", "application/json")
				recorder := httptest.NewRecorder()
				startedAt := time.Now()
				handler.ServeHTTP(recorder, request)
				elapsed := time.Since(startedAt)
				if recorder.Code != http.StatusTooManyRequests || strings.Contains(recorder.Header().Get("Content-Type"), "event-stream") {
					t.Fatalf("status=%d content-type=%q 用时 %s body=%s，期望以 HTTP 429 返回", recorder.Code,
						recorder.Header().Get("Content-Type"), elapsed, recorder.Body.String())
				}
				// 排队合计为上限（取得租约之前排的那一段也算），加上那次尝试
				if elapsed != test.delay+test.limit {
					t.Fatalf("用时 %s，期望正好 尝试 %s + 上限 %s", elapsed, test.delay, test.limit)
				}
				if reason := recorder.Header().Get(api.LimitReasonHeader); reason != api.LimitReasonLocalQueue || recorder.Header().Get("Retry-After") == "" {
					t.Fatalf("%s = %q、Retry-After = %q，期望 %s 与建议重试", api.LimitReasonHeader, reason, recorder.Header().Get("Retry-After"), api.LimitReasonLocalQueue)
				}
				if calls := upstream.called(); len(calls) != 1 || calls[0] != forbiddenBad {
					t.Fatalf("上游调用 = %v，期望只有 a-bad 一次", calls)
				}
			})
		})
	}
}
