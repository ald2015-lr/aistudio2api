package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 模型过载判定与刹车（overload_guard.go、overload_run.go）的测试：换号决定、按分区的有效状态、建议重试时刻、运行日志的限频与补写、
// 设置热更新、入口判断与试探流程、只收紧模式、状态快照与定时器；全部用假时钟

// matureBatch 在键的窗口里直接放一批开始于 at−110s～at−71s 的样本（successes 次成功在前、overloads 次过载在后，每次耗时 9s；账号与请求轮换；
// 不逐个触发判定，只看 at 时刻的判定），结束时刻都早于按结束时刻计的最近 60 秒；再在 at 记一次刚结束的过载（开始于 at−10s，不进样本），
// 触发判定。at 取整 10 秒，判定的样本正好是这一批（整桶都开始于一分钟以前的 [at−120s, at−60s) 里已有 40 个，不往前补）。功能关闭时只记那一次观测（不做任何事）
func (harness *overloadTestHarness) matureBatch(partition aistudio.PoolScope, at time.Time, overloads int, successes int, firstRequest int) {
	guard := harness.guard
	if guard.enabled.Load() {
		total := overloads + successes
		guard.mu.Lock()
		key := guard.keyLocked(overloadTestKey(partition), at)
		for index := range total {
			start := at.Add(-110*time.Second + 40*time.Second*time.Duration(index)/time.Duration(total))
			key.add(&guard.params, start, start.Add(9*time.Second), index >= successes,
				fmt.Sprintf("ov-%03d@example.com", firstRequest+index%5), fmt.Sprintf("req-%04d", firstRequest+index%4))
		}
		guard.mu.Unlock()
	}
	harness.observeAt(partition, at.Add(-10*time.Second), at, true, firstRequest+97, firstRequest+97)
}

// state 返回测试模型在分区上的状态
func (harness *overloadTestHarness) state(partition aistudio.PoolScope) overloadKeyState {
	return harness.guard.keyState(partition, overloadTestModel)
}

// gk 返回测试模型在分区上的闸门键
func overloadTestKey(partition aistudio.PoolScope) gateKey {
	return gateKey{partition: partition, model: overloadTestModel}
}

// logsContaining 返回包含 part 的日志行
func logsContaining(logs []string, part string) []string {
	var matched []string
	for _, line := range logs {
		if strings.Contains(line, part) {
			matched = append(matched, line)
		}
	}
	return matched
}

// TestOverloadDecideAfterOverload 遇到过载后的决定（规格第 4 节规则 1～5）：retry∈{0,1,2} × 试探/收紧中/刹车中/过载中/正常 ×
// 非流式/流式剩余够/流式剩余不够 × 响应头已写出；另有排查请求
func TestOverloadDecideAfterOverload(t *testing.T) {
	params := defaultOverloadParams()
	type role struct {
		name      string
		probe     bool
		tightened bool
		effective overloadKeyState
	}
	roles := []role{
		{name: "试探", probe: true, effective: overloadBraking},
		{name: "收紧中", tightened: true, effective: overloadHot},
		{name: "刹车中", effective: overloadBraking},
		{name: "过载中", effective: overloadHot},
		{name: "正常", effective: overloadNormal},
	}
	type outcome struct {
		stop    bool
		reason  overloadStopReason
		pin     bool
		tighten bool
	}
	for _, retry := range []int{0, 1, 2} {
		for _, r := range roles {
			for _, streaming := range []string{"非流式", "流式剩余够", "流式剩余不够"} {
				for _, committed := range []bool{false, true} {
					for _, after := range []int{0, 1, 2} {
						if (after > 0) != (r.probe || r.tightened) && after > 0 {
							continue // 只有试探与收紧中的请求有已再换的计数
						}
						in := overloadDecisionInput{retry: retry, effective: r.effective, probe: r.probe, tightened: r.tightened,
							streaming: streaming != "非流式", committed: committed, after: after,
							estimate: 10 * time.Second, backoff: 200 * time.Millisecond, capRemaining: time.Minute}
						short := streaming == "流式剩余不够"
						if short {
							in.capRemaining = 15 * time.Second // < 10s + 0.2s + 5s
						}
						var want outcome
						switch {
						case committed:
						case r.probe || r.tightened || r.effective == overloadHot:
							switch {
							case retry > 0 && after >= retry:
								want = outcome{stop: true, reason: overloadStopRetried}
							case short:
								want = outcome{stop: true, reason: overloadStopHoldCap}
							default:
								want = outcome{pin: true, tighten: retry > 0}
							}
						case r.effective == overloadBraking:
							switch {
							case retry > 0:
								want = outcome{stop: true, reason: overloadStopBraking}
							case short:
								want = outcome{stop: true, reason: overloadStopHoldCap}
							default:
								want = outcome{pin: true}
							}
						}
						stop, reason, pin, tighten := decideAfterOverload(in, params)
						if got := (outcome{stop, reason, pin, tighten}); got != want {
							t.Fatalf("retry=%d %s %s 已写出=%v 已再换=%d：得到 %+v，期望 %+v", retry, r.name, streaming, committed, after, got, want)
						}
						// 排查请求、指定账号的请求一律按原有规则
						in.bypass = true
						if stop, _, pin, tighten := decideAfterOverload(in, params); stop || pin || tighten {
							t.Fatalf("排查请求应按原有规则：retry=%d %s %s", retry, r.name, streaming)
						}
					}
				}
			}
		}
	}
	// 几个具体的例子：默认 K=1 时收紧只再换 1 个账号；扣住上限按“估计耗时 + 退避 + 5s 余量”判断，等于时够
	exact := overloadDecisionInput{retry: 1, effective: overloadHot, streaming: true, capRemaining: 15200 * time.Millisecond,
		estimate: 10 * time.Second, backoff: 200 * time.Millisecond}
	if stop, _, pin, tighten := decideAfterOverload(exact, params); stop || !pin || !tighten {
		t.Fatal("剩余正好够再试一次时应继续")
	}
	exact.capRemaining -= time.Millisecond
	if stop, reason, _, _ := decideAfterOverload(exact, params); !stop || reason != overloadStopHoldCap {
		t.Fatal("剩余差 1ms 不够时应停")
	}
	if text := overloadStopText(overloadStopHoldCap, 1, 8400*time.Millisecond); text != "距写出响应头只剩 8s、不够再试一次" {
		t.Fatalf("扣住上限的原因 = %q", text)
	}
	if text := overloadStopText(overloadStopRetried, 2, 0); text != "已再换 2 个账号" {
		t.Fatalf("已再换的原因 = %q", text)
	}
	if text := overloadStopText(overloadStopBraking, 1, 0); text != "刹车中遇过载即停" {
		t.Fatalf("刹车中的原因 = %q", text)
	}
}

// TestOverloadEffectiveState 进行中的请求按租约分区与请求号池里最宽松分区的状态决定：租约分区不在刹车中按旧规则；请求号池还有正常的分区时
// （/pro 借来的 Free 号所在的普通分区在刹车中、混合号池里 Ultra 在刹车中而普通正常）同样按旧规则；全部在刹车中才按刹车中
func TestOverloadEffectiveState(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	guard := harness.guard
	normal, ultra, pro := aistudio.PoolScopeNormal, aistudio.PoolScopeUltra, aistudio.PoolScopePro
	guard.gate.Trip(overloadTestKey(normal), 0)
	for _, test := range []struct {
		name       string
		partitions []aistudio.PoolScope
		lease      aistudio.PoolScope
		want       overloadKeyState
	}{
		{name: "/pro 借来 Free 号、普通分区刹车", partitions: []aistudio.PoolScope{pro}, lease: normal, want: overloadNormal},
		{name: "/pro 自己的 Pro 号", partitions: []aistudio.PoolScope{pro}, lease: pro, want: overloadNormal},
		{name: "普通路径、普通分区刹车", partitions: []aistudio.PoolScope{normal}, lease: normal, want: overloadBraking},
	} {
		if got := guard.effectiveState(test.partitions, test.lease, overloadTestModel); got != test.want {
			t.Fatalf("%s：%v，期望 %v", test.name, got, test.want)
		}
	}
	guard.gate.Trip(overloadTestKey(ultra), 0)
	mixed := []aistudio.PoolScope{normal, ultra}
	if got := guard.effectiveState(mixed, ultra, overloadTestModel); got != overloadBraking {
		t.Fatalf("混合号池全部刹车时应按刹车中：%v", got)
	}
	guard.gate.Succeeded(overloadTestKey(normal), "进行中的请求成功")
	if got := guard.effectiveState(mixed, ultra, overloadTestModel); got != overloadNormal {
		t.Fatalf("混合号池里普通分区正常时 Ultra 号上的过载应按旧规则：%v", got)
	}
	run := guard.admit(aistudio.PoolScopeUltra, overloadTestModel, "req-eff", false)
	if run == nil || run.effective(ultra) != overloadBraking || run.effective(normal) != overloadNormal {
		t.Fatal("overloadRun.effective 应按入口记下的分区集合与租约分区判断")
	}
	// 只收紧模式：过载中按收紧，号池另有正常分区时按旧规则
	harness = newOverloadHarness(t, defaultOverloadParams(), 1, 0)
	guard = harness.guard
	guard.mu.Lock()
	key := guard.keyLocked(overloadTestKey(ultra), harness.clock.Now())
	key.hot, key.hotSince, key.lastSeen = true, harness.clock.Now(), harness.clock.Now()
	guard.hotKeys.Add(1)
	guard.mu.Unlock()
	if got := guard.effectiveState([]aistudio.PoolScope{ultra}, ultra, overloadTestModel); got != overloadHot {
		t.Fatalf("过载中的分区应按过载中：%v", got)
	}
	if got := guard.effectiveState(mixed, ultra, overloadTestModel); got != overloadNormal {
		t.Fatalf("号池另有正常分区时应按旧规则：%v", got)
	}
}

// TestOverloadRetryAt 建议重试时刻：刹车拒绝为各分区最早的恢复时刻（暂停到期，试探中为 +5s）；快速失败与换号用尽仍过载在重试也会被刹车拒绝时
// （租约分区与号池里其余分区都在刹车中）同样按闸门，号池另有正常分区时 +5s；快速失败时过载中 +15s、其余 +5s；换号用尽 +5s；
// 上游 RetryDelay 取较晚者，最多按 60s。只有按闸门给出的时刻标为刹车（改用其他模型的目标只有这时参与 Retry-After）；排查与指定账号的请求
// （bypass，重试不受刹车拦截）不按闸门，+5s
func TestOverloadRetryAt(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	guard := harness.guard
	now := harness.clock.Now()
	normal, pro := aistudio.PoolScopeNormal, aistudio.PoolScopePro
	only := []aistudio.PoolScope{pro}
	withDelay := func(delay time.Duration) *aistudio.RPCError {
		rpc := overloadRPC()
		rpc.RetryDelay = delay
		return rpc
	}
	expect := func(t *testing.T, guard *overloadGuard, kind aistudio.ModelOverloadKind, partitions []aistudio.PoolScope, rpc *aistudio.RPCError,
		bypass bool, want time.Time, wantBraking bool, name string,
	) {
		t.Helper()
		if got, braking := guard.retryAt(kind, partitions, pro, overloadTestModel, rpc, bypass); !got.Equal(want) || braking != wantBraking {
			t.Fatalf("%s（情形 %d）：%v 刹车=%v，期望 %v %v", name, kind, got, braking, want, wantBraking)
		}
	}
	expect(t, guard, aistudio.ModelOverloadKindExhausted, only, nil, false, now.Add(5*time.Second), false, "换号用尽仍过载")
	expect(t, guard, aistudio.ModelOverloadKindExhausted, only, withDelay(12*time.Second), false, now.Add(12*time.Second), false, "上游 RetryDelay 较晚时取它")
	expect(t, guard, aistudio.ModelOverloadKindExhausted, only, withDelay(time.Hour), false, now.Add(time.Minute), false, "上游 RetryDelay 最多按 60s")
	expect(t, guard, aistudio.ModelOverloadKindFastFail, only, nil, false, now.Add(5*time.Second), false, "正常状态的快速失败按 5s")
	event, _ := guard.gate.Trip(overloadTestKey(pro), 1) // 暂停 30s
	// 刹车中以换号用尽仍过载结束（响应头已写出、按原规则换号的流，或 OVERLOAD_RETRY=0）：与快速失败一样按暂停到期，不是 5s
	for _, kind := range []aistudio.ModelOverloadKind{aistudio.ModelOverloadKindPaused, aistudio.ModelOverloadKindFastFail, aistudio.ModelOverloadKindExhausted} {
		expect(t, guard, kind, only, withDelay(2*time.Second), false, event.until, true, "刹车中应按暂停到期")
	}
	// 排查与指定账号的请求不受刹车拦截：刹车中以过载结束也按 5s（上游 RetryDelay 较晚时取它），不标为刹车
	expect(t, guard, aistudio.ModelOverloadKindExhausted, only, nil, true, now.Add(5*time.Second), false, "排查请求不按刹车")
	expect(t, guard, aistudio.ModelOverloadKindExhausted, only, withDelay(12*time.Second), true, now.Add(12*time.Second), false, "排查请求取上游 RetryDelay")
	// 号池另有正常分区（重试会被放行）：快速失败与换号用尽按 5s
	mixed := []aistudio.PoolScope{normal, pro}
	for _, kind := range []aistudio.ModelOverloadKind{aistudio.ModelOverloadKindFastFail, aistudio.ModelOverloadKindExhausted} {
		expect(t, guard, kind, mixed, nil, false, now.Add(5*time.Second), false, "号池另有正常分区时应按 5s")
	}
	// 两个分区都在刹车中：取最早的恢复时刻
	other, _ := guard.gate.Trip(overloadTestKey(normal), 0) // 暂停 15s
	for _, kind := range []aistudio.ModelOverloadKind{aistudio.ModelOverloadKindPaused, aistudio.ModelOverloadKindExhausted} {
		expect(t, guard, kind, mixed, nil, false, other.until, true, "各分区都在刹车中应取最早的恢复时刻")
	}
	guard.gate.Succeeded(overloadTestKey(normal), "进行中的请求成功")
	harness.clock.Set(event.until)
	guard.gate.AdmitAny([]gateKey{overloadTestKey(pro)})
	for _, kind := range []aistudio.ModelOverloadKind{aistudio.ModelOverloadKindPaused, aistudio.ModelOverloadKindExhausted} {
		expect(t, guard, kind, only, nil, false, event.until.Add(5*time.Second), true, "试探中应建议 5s 后")
	}
	// 过载中（只收紧）：快速失败 15s，换号用尽 5s，都不是刹车
	hot := newOverloadHarness(t, defaultOverloadParams(), 1, 0)
	hot.guard.mu.Lock()
	key := hot.guard.keyLocked(overloadTestKey(pro), hot.clock.Now())
	key.hot, key.hotSince, key.lastSeen = true, hot.clock.Now(), hot.clock.Now()
	hot.guard.hotKeys.Add(1)
	hot.guard.mu.Unlock()
	expect(t, hot.guard, aistudio.ModelOverloadKindFastFail, only, nil, false, hot.clock.Now().Add(15*time.Second), false, "过载中的快速失败按 15s")
	expect(t, hot.guard, aistudio.ModelOverloadKindExhausted, only, nil, false, hot.clock.Now().Add(5*time.Second), false, "过载中的换号用尽按 5s")
}

// TestOverloadLogMerge 同一键两行运行日志至少隔 10 秒：成立、延长等行在期间只记最后状态，到时由 sweep 补写最后那一行并注明合并了几次变化；
// 刹车每一段暂停的解除结论行不受限频、立即写出（原则 9：每段都有原因、共暂停、试探数、拒绝数），积压的那一段的成立行先补写在它前面，
// 日志不会在解除之后又出现旧状态；补写时刻排给定时器
func TestOverloadLogMerge(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	guard := harness.guard
	key := overloadTestKey(aistudio.PoolScopeUltra)
	start := harness.clock.Now()
	guard.gate.Trip(key, 0)
	logs := harness.takeLogs()
	if len(logs) != 1 || !strings.HasPrefix(logs[0], "WARN 模型过载，暂停新请求 | 分区=Ultra | 模型="+overloadTestModel+" | 级别=0（暂停 15s）| 恢复=") {
		t.Fatalf("第一行立即写出：%q", logs)
	}
	// 2 秒后被进行中的请求成功解除：结论行不受限频，立即写出
	harness.clock.Set(start.Add(2 * time.Second))
	guard.observeSuccess(aistudio.PoolScopeUltra, overloadTestModel, "ov-1@example.com", "req-1", start, overloadOriginInflight)
	want := "INFO 模型过载暂停解除 | 分区=Ultra | 模型=" + overloadTestModel + " | 原因=进行中的请求成功 | 共暂停=2s | 试探=0 次 | 拒绝=0 个请求 | 级别=0"
	if logs := harness.takeLogs(); len(logs) != 1 || logs[0] != want {
		t.Fatalf("解除结论行应立即写出=%q\n期望 %q", logs, want)
	}
	// 再次成立：距上一行不到 10 秒，只记为最后状态，排定补写
	harness.clock.Set(start.Add(4 * time.Second))
	guard.gate.Trip(key, 0)
	if logs := harness.takeLogs(); len(logs) != 0 {
		t.Fatalf("10 秒内的成立不应立即写出：%q", logs)
	}
	harness.mu.Lock()
	timers := append([]time.Duration(nil), harness.timers...)
	harness.mu.Unlock()
	if !containsDuration(timers, 8*time.Second) {
		t.Fatalf("应为补写排定 8s 后的定时器（上一行 2 秒时写出）：%v", timers)
	}
	harness.clock.Set(start.Add(11 * time.Second))
	guard.sweep()
	if logs := harness.takeLogs(); len(logs) != 0 {
		t.Fatalf("不到 10 秒不补写：%q", logs)
	}
	harness.clock.Set(start.Add(12 * time.Second))
	guard.sweep()
	logs = harness.takeLogs()
	if len(logs) != 1 || !strings.HasPrefix(logs[0], "WARN 模型过载，暂停新请求 | 分区=Ultra") ||
		!strings.HasSuffix(logs[0], " | 10 秒内合并 1 次变化（成立 1、延长 0、解除 0）") {
		t.Fatalf("应补写最后状态（成立）并注明合并：%q", logs)
	}
	// 排查请求成功解除：同样立即写结论行（补写之后不到 10 秒）
	harness.clock.Set(start.Add(14 * time.Second))
	guard.observeSuccess(aistudio.PoolScopeUltra, overloadTestModel, "ov-2@example.com", "req-2", start, overloadOriginTrace)
	want = "INFO 模型过载暂停解除 | 分区=Ultra | 模型=" + overloadTestModel + " | 原因=排查请求成功 | 共暂停=10s | 试探=0 次 | 拒绝=0 个请求 | 级别=0"
	if logs := harness.takeLogs(); len(logs) != 1 || logs[0] != want {
		t.Fatalf("解除结论行=%q\n期望 %q", logs, want)
	}
	// 又一段：成立积压着、还没补写就被解除：先补写这一段的成立行，再写它的结论行，之后不再补写
	harness.clock.Set(start.Add(16 * time.Second))
	guard.gate.Trip(key, 0)
	harness.clock.Set(start.Add(18 * time.Second))
	guard.observeSuccess(aistudio.PoolScopeUltra, overloadTestModel, "ov-3@example.com", "req-3", start, overloadOriginInflight)
	logs = harness.takeLogs()
	if len(logs) != 2 || !strings.HasPrefix(logs[0], "WARN 模型过载，暂停新请求 | 分区=Ultra") ||
		!strings.HasSuffix(logs[0], " | 10 秒内合并 1 次变化（成立 1、延长 0、解除 0）") ||
		logs[1] != "INFO 模型过载暂停解除 | 分区=Ultra | 模型="+overloadTestModel+" | 原因=进行中的请求成功 | 共暂停=2s | 试探=0 次 | 拒绝=0 个请求 | 级别=0" {
		t.Fatalf("积压的成立行应先于结论行补写：%q", logs)
	}
	harness.clock.Set(start.Add(40 * time.Second))
	guard.sweep()
	if logs := harness.takeLogs(); len(logs) != 0 {
		t.Fatalf("结论行之后不应再补写旧状态：%q", logs)
	}
	// 隔够 10 秒且没有积压时立即写出
	harness.clock.Set(start.Add(41 * time.Second))
	guard.gate.Trip(key, 0)
	if logs := harness.takeLogs(); len(logs) != 1 || strings.Contains(logs[0], "合并") {
		t.Fatalf("隔够 10 秒应立即写出、不带合并说明：%q", logs)
	}
	// 其他键不受这一键的限频影响
	guard.gate.Trip(overloadTestKey(aistudio.PoolScopePro), 0)
	if logs := harness.takeLogs(); len(logs) != 1 || !strings.Contains(logs[0], "分区=Pro") {
		t.Fatalf("其他键应立即写出：%q", logs)
	}
}

// TestOverloadLogMergeChurn 高流量键反复成立、解除（原则 9）：每一段暂停都有自己的结论行，解除行数等于解除次数，最后一行是解除；
// 只收紧时的收紧、收紧解除行照旧受限频（合并计数），日志也停在最后状态
func TestOverloadLogMergeChurn(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	guard := harness.guard
	key := overloadTestKey(aistudio.PoolScopeUltra)
	start := harness.clock.Now()
	releases := 0
	for index := range 6 {
		at := start.Add(time.Duration(index) * 4 * time.Second)
		harness.clock.Set(at)
		guard.gate.Trip(key, 0)
		harness.clock.Set(at.Add(2 * time.Second))
		if guard.gate.Succeeded(key, overloadReleaseWhy(overloadOriginInflight)) {
			releases++
		}
	}
	harness.clock.Set(start.Add(time.Minute))
	guard.sweep()
	logs := harness.takeLogs()
	if got := len(logsContaining(logs, "模型过载暂停解除")); releases != 6 || got != releases {
		t.Fatalf("解除 %d 次，结论行 %d 行：%q", releases, got, logs)
	}
	if got := len(logsContaining(logs, "模型过载，暂停新请求")); got != 6 {
		t.Fatalf("每一段的成立行都应写出（积压的在结论行之前补写）：%d 行 %q", got, logs)
	}
	if last := logs[len(logs)-1]; !strings.HasPrefix(last, "INFO 模型过载暂停解除") {
		t.Fatalf("最后一行应是解除：%q", last)
	}
	// 只收紧：收紧解除不是暂停的结论行，照旧受限频
	hot := newOverloadHarness(t, defaultOverloadParams(), 1, 0)
	gk := overloadTestKey(aistudio.PoolScopePro)
	hot.guard.mu.Lock()
	var batch overloadLogBatch
	hot.guard.limitLocked(gk, hot.clock.Now(), overloadLogLine{level: "WARN", change: overloadChangeTrip, message: "收紧"}, &batch)
	hot.guard.limitLocked(gk, hot.clock.Now().Add(time.Second), overloadLogLine{level: "INFO", change: overloadChangeRelease, message: "收紧解除"}, &batch)
	hot.guard.mu.Unlock()
	if len(batch.writes) != 1 || batch.writes[0].message != "收紧" || !batch.due.Equal(hot.clock.Now().Add(10*time.Second)) {
		t.Fatalf("收紧解除应受限频：%+v", batch)
	}
}

func containsDuration(values []time.Duration, want time.Duration) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// TestOverloadReleaseLines 试探失败与解除的日志内容：级别与暂停、恢复时刻、本段拒绝数与试探数；级别大于 0 的解除注明 10 分钟内再次成立沿用
func TestOverloadReleaseLines(t *testing.T) {
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	// 单张试探票时的两行（多张票见 TestOverloadMultiProbeLines）
	params.probeConcurrency = 1
	harness := newOverloadHarness(t, params, 1, 15*time.Second)
	guard := harness.guard
	pro := aistudio.PoolScopePro
	guard.gate.Trip(overloadTestKey(pro), 0)
	harness.clock.Advance(3 * time.Second)
	guard.admit(pro, overloadTestModel, "req-r1", false)
	harness.clock.Advance(12 * time.Second)
	probe := guard.admit(pro, overloadTestModel, "req-p1", false)
	guard.admit(pro, overloadTestModel, "req-r2", false)
	harness.clock.Advance(4 * time.Second)
	probe.overloaded(pro, "ov-p@example.com", harness.clock.Now().Add(-3*time.Second), overloadRPC())
	until := harness.clock.Now().Add(30 * time.Second)
	harness.clock.Advance(5 * time.Second)
	guard.observeSuccess(pro, overloadTestModel, "ov-s@example.com", "req-s", harness.clock.Now().Add(-time.Second), overloadOriginInflight)
	logs := harness.takeLogs()
	failed := logsContaining(logs, "模型过载试探失败，暂停延长")
	released := logsContaining(logs, "模型过载暂停解除")
	wantFailed := "WARN 模型过载试探失败，暂停延长 | 分区=Pro | 模型=" + overloadTestModel + " | 级别=1（暂停 30s）| 恢复=" + overloadClockText(until) +
		" | 本段已拒绝=2 | 试探=1"
	wantReleased := "INFO 模型过载暂停解除 | 分区=Pro | 模型=" + overloadTestModel + " | 原因=进行中的请求成功 | 共暂停=24s | 试探=1 次 | 拒绝=2 个请求 | " +
		"级别=1（10 分钟内再次成立沿用）"
	if len(failed) != 1 || failed[0] != wantFailed || len(released) != 1 || released[0] != wantReleased {
		t.Fatalf("日志=%q\n期望 %q\n     %q", logs, wantFailed, wantReleased)
	}
}

// TestOverloadReleaseKeepsWindow 解除不清空窗口：成功解除后，最近 60 秒（按结束时刻）的过载比例回到 0.9 以上时，按 lowerRetrip 立即再次成立，
// 沿用上一段的级别（这里为 1），日志注明沿用
func TestOverloadReleaseKeepsWindow(t *testing.T) {
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	harness := newOverloadHarness(t, params, 1, 15*time.Second)
	guard := harness.guard
	pro := aistudio.PoolScopePro
	at := gateTestStart.Add(10 * time.Minute)
	harness.matureBatch(pro, at, 40, 0, 0)
	if harness.state(pro) != overloadBraking {
		t.Fatal("40 次成熟的过载应成立")
	}
	// 试探失败（级别 1），之后一次进行中的成功解除
	harness.clock.Set(at.Add(15 * time.Second))
	probe := guard.admit(pro, overloadTestModel, "req-probe", false)
	if !probe.isProbe() {
		t.Fatal("到期后应领到试探票")
	}
	harness.clock.Set(at.Add(20 * time.Second))
	probe.overloaded(pro, "ov-probe@example.com", at.Add(16*time.Second), overloadRPC())
	harness.clock.Set(at.Add(25 * time.Second))
	guard.observeSuccess(pro, overloadTestModel, "ov-ok@example.com", "req-ok", at.Add(21*time.Second), overloadOriginInflight)
	if harness.state(pro) != overloadNormal {
		t.Fatal("成功应立即解除")
	}
	harness.takeLogs()
	// 之后陆续的过载：最近 60 秒的过载比例回到 0.9 以上（需要约 7 次）时用保留的样本再次成立
	tripped := 0
	for index := range 12 {
		end := at.Add(26*time.Second + time.Duration(index)*time.Second)
		harness.observeAt(pro, end.Add(-9*time.Second), end, true, 200+index, 200+index)
		if harness.state(pro) == overloadBraking {
			tripped = index + 1
			break
		}
	}
	if tripped == 0 || tripped > 9 {
		t.Fatalf("解除后应按保留的样本很快再次成立：第 %d 次过载", tripped)
	}
	trips := logsContaining(harness.takeLogs(), "模型过载，暂停新请求")
	if len(trips) != 1 || !strings.Contains(trips[0], "级别=1（暂停 30s，10 分钟内再次成立沿用）") {
		t.Fatalf("再次成立应沿用级别 1：%q", trips)
	}
}

// TestOverloadLevelHold 解除后 10 分钟内再次成立用下界 0.75 并沿用级别（38/40 即成立）；超过 10 分钟后级别清零、下界回到 0.82（38/40 不成立，
// 40/40 从级别 0 成立）
func TestOverloadLevelHold(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	guard := harness.guard
	ultra := aistudio.PoolScopeUltra
	at := gateTestStart.Add(10 * time.Minute)
	harness.matureBatch(ultra, at, 40, 0, 0)
	harness.clock.Set(at.Add(15 * time.Second))
	probe := guard.admit(ultra, overloadTestModel, "req-probe", false)
	harness.clock.Set(at.Add(20 * time.Second))
	probe.overloaded(ultra, "ov-probe@example.com", at.Add(16*time.Second), overloadRPC())
	harness.clock.Set(at.Add(25 * time.Second))
	guard.observeSuccess(ultra, overloadTestModel, "ov-ok@example.com", "req-ok", at.Add(21*time.Second), overloadOriginInflight)
	if level, _, ok := guard.gate.LastRelease(overloadTestKey(ultra)); !ok || level != 1 {
		t.Fatalf("解除后应保留级别 1：%d %v", level, ok)
	}
	// 3 分钟后：38/40（下界 0.78）够得上 0.75，沿用级别 1（暂停 30s）
	second := at.Add(3 * time.Minute)
	harness.matureBatch(ultra, second, 38, 2, 100)
	if harness.state(ultra) != overloadBraking {
		t.Fatal("10 分钟内 38/40 应按 0.75 再次成立")
	}
	if got := guard.gate.RetryAt(overloadTestKey(ultra)).Sub(second); got != 30*time.Second {
		t.Fatalf("再次成立应沿用级别 1（暂停 30s），得到 %s", got)
	}
	releasedAt := second.Add(5 * time.Second)
	harness.clock.Set(releasedAt)
	guard.observeSuccess(ultra, overloadTestModel, "ov-ok@example.com", "req-ok2", releasedAt.Add(-time.Second), overloadOriginInflight)
	// 超过 10 分钟：38/40 不够 0.82
	third := releasedAt.Add(11*time.Minute - 5*time.Second)
	harness.matureBatch(ultra, third, 38, 2, 300)
	if harness.state(ultra) != overloadNormal {
		t.Fatal("超过 10 分钟后 38/40 不应成立（下界回到 0.82）")
	}
	fourth := third.Add(3 * time.Minute)
	harness.matureBatch(ultra, fourth, 40, 0, 500)
	if harness.state(ultra) != overloadBraking {
		t.Fatal("40/40 应成立")
	}
	if got := guard.gate.RetryAt(overloadTestKey(ultra)).Sub(fourth); got != 15*time.Second {
		t.Fatalf("超过 10 分钟后应从级别 0（15s）开始，得到 %s", got)
	}
}

// TestOverloadQuietRetrip 一段过载之后客户端停了一阵（复查第 2 轮第 1 条）：刹车两次试探失败（第 2 级）后再没有请求，到期后 10 分钟解除、
// 级别清掉（结论行不写沿用）；安静到 13 分钟时流量恢复、上游已减轻，第一次过载不按空档以前的旧样本再次成立，请求照旧换号；之后 p=0.5 的流量
// 同样不成立。只收紧时同理：闲置退出后安静 13 分钟，一次过载不再进入过载中，请求不按收紧处理
func TestOverloadQuietRetrip(t *testing.T) {
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	harness := newOverloadHarness(t, params, 1, 15*time.Second)
	guard := harness.guard
	ultra := aistudio.PoolScopeUltra
	key := overloadTestKey(ultra)
	at := gateTestStart.Add(10 * time.Minute)
	harness.matureBatch(ultra, at, 40, 0, 0)
	if harness.state(ultra) != overloadBraking {
		t.Fatal("40 次成熟的过载应成立")
	}
	for index := range 2 {
		harness.clock.Set(guard.gate.RetryAt(key))
		probe := guard.admit(ultra, overloadTestModel, fmt.Sprintf("req-probe-%d", index), false)
		if !probe.isProbe() {
			t.Fatal("到期后应领到试探票")
		}
		started := harness.clock.Now()
		harness.clock.Advance(5 * time.Second)
		probe.overloaded(ultra, fmt.Sprintf("ov-probe-%d@example.com", index), started, overloadRPC())
	}
	last := harness.clock.Now()
	until := guard.gate.RetryAt(key)
	if got := until.Sub(last); got != time.Minute {
		t.Fatalf("两次试探失败后应为第 2 级（暂停 60s），得到 %s", got)
	}
	harness.takeLogs()
	harness.clock.Set(until.Add(10 * time.Minute))
	guard.sweep()
	released := logsContaining(harness.takeLogs(), "模型过载暂停解除")
	if harness.state(ultra) != overloadNormal || len(released) != 1 || !strings.Contains(released[0], "原因=到期后 10 分钟没有请求") ||
		!strings.HasSuffix(released[0], "| 级别=2") {
		t.Fatalf("到期后 10 分钟没有请求应解除、不写沿用：%q", released)
	}
	if _, _, ok := guard.gate.LastRelease(key); ok {
		t.Fatal("到期后空闲解除应清掉级别")
	}
	// 安静到 13 分钟：新请求第一次尝试就过载
	resume := last.Add(13 * time.Minute)
	harness.clock.Set(resume)
	run := guard.admit(ultra, overloadTestModel, "req-resume", false)
	if run.rejection() != nil || run.isProbe() || run.tightened {
		t.Fatalf("解除后的请求应正常放行：%+v", run)
	}
	run.overloaded(ultra, "ov-resume@example.com", resume.Add(-9*time.Second), overloadRPC())
	if run.afterOverload(overloadAttempt{partition: ultra, label: "ov-resume@example.com", err: overloadRPC()}) || run.tightened {
		t.Fatal("安静后的第一次过载不应按旧样本成立、截停本请求")
	}
	if harness.state(ultra) != overloadNormal || len(logsContaining(harness.takeLogs(), "模型过载，暂停新请求")) != 0 {
		t.Fatal("安静后的第一次过载不应再次成立")
	}
	// 之后 5 分钟、上游已减轻（一半过载）：不成立
	for index := range 50 {
		end := resume.Add(time.Duration(index+1) * 6 * time.Second)
		harness.observeAt(ultra, end.Add(-5*time.Second), end, index%2 == 0, index%23, 1000+index/2)
	}
	if harness.state(ultra) != overloadNormal || len(logsContaining(harness.takeLogs(), "模型过载，暂停新请求")) != 0 {
		t.Fatal("上游减轻后的流量不应成立")
	}

	// 只收紧：闲置退出后安静 13 分钟，一次过载不再进入过载中
	hot := newOverloadHarness(t, params, 1, 0)
	hot.matureBatch(ultra, at, 40, 0, 0)
	if hot.state(ultra) != overloadHot {
		t.Fatal("只收紧时 40 次成熟的过载应进入过载中")
	}
	hot.clock.Set(at.Add(10 * time.Minute))
	hot.guard.sweep()
	if hot.guard.hotKeys.Load() != 0 {
		t.Fatal("闲置 10 分钟应退出过载中")
	}
	resume = at.Add(13 * time.Minute)
	hot.clock.Set(resume)
	run = hot.guard.admit(ultra, overloadTestModel, "req-hot-resume", false)
	run.overloaded(ultra, "ov-hot@example.com", resume.Add(-9*time.Second), overloadRPC())
	if run.afterOverload(overloadAttempt{partition: ultra, label: "ov-hot@example.com", err: overloadRPC()}) || run.tightened ||
		hot.state(ultra) != overloadNormal {
		t.Fatalf("闲置退出、安静 13 分钟后的一次过载不应再进入过载中：tightened=%v 状态=%d", run.tightened, hot.state(ultra))
	}
}

// TestOverloadPauseOffDuringTrip 保存 OVERLOAD_PAUSE=0 与一次成立同时发生（复查第 2 轮第 2 条）：闸门在锁内读参数，Trip 读完参数后被挡在锁外
// 的交错不存在；Trip 先建立的暂停由随后的 ClearAll 解除，设置保存返回之后不留刹车（状态接口没有键、新请求遇过载不按刹车截停）
func TestOverloadPauseOffDuringTrip(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	guard := harness.guard
	ultra := aistudio.PoolScopeUltra
	key := overloadTestKey(ultra)
	real := guard.gate.params
	var armed atomic.Bool
	armed.Store(true)
	read, proceed := make(chan struct{}), make(chan struct{})
	guard.gate.params = func() gateParams {
		params := real()
		if armed.CompareAndSwap(true, false) {
			// Trip 读到参数（OVERLOAD_PAUSE 还是 15s）之后停在这里，等设置把 OVERLOAD_PAUSE 改成 0
			close(read)
			<-proceed
		}
		return params
	}
	tripped := make(chan bool, 1)
	go func() {
		_, ok := guard.gate.Trip(key, 0)
		tripped <- ok
	}()
	<-read
	saved := make(chan int, 1)
	go func() {
		_, released := guard.setSettings(1, 0)
		saved <- released
	}()
	if !waitUntil(5*time.Second, func() bool { return guard.pauseValue() == 0 }) {
		t.Fatal("设置应已把 OVERLOAD_PAUSE 改成 0")
	}
	close(proceed)
	<-tripped
	<-saved
	if guard.gate.engaged.Load() || guard.gate.State(key) != gateNormal {
		t.Fatal("保存 OVERLOAD_PAUSE=0 之后不应留下刹车")
	}
	if status, ok := guard.snapshot(); !ok || len(status.keys) != 0 {
		t.Fatalf("状态接口不应列出暂停：%+v", status.keys)
	}
	run := guard.admit(ultra, overloadTestModel, "req-after-off", false)
	run.overloaded(ultra, "ov-off@example.com", harness.clock.Now().Add(-time.Second), overloadRPC())
	if run.afterOverload(overloadAttempt{partition: ultra, label: "ov-off@example.com", err: overloadRPC()}) {
		t.Fatalf("关闭刹车后遇过载不应按刹车截停：%s", run.stopText)
	}
}

// TestOverloadSettings 设置热更新：OVERLOAD_PAUSE 改为 0 立即解除全部暂停（级别清零、写设置关闭的解除行）；改回非 0 时过载中的键退出；
// 两项都为 0 时关闭并清空窗口（之后不观测、admit 为 nil、不提供状态）；OVERLOAD_RETRY 改动下一次决定即按新值；设置日志的写法
func TestOverloadSettings(t *testing.T) {
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	harness := newOverloadHarness(t, params, 1, 15*time.Second)
	guard := harness.guard
	if changed, _ := guard.setSettings(1, 15*time.Second); changed {
		t.Fatal("相同的设置不算变化")
	}
	guard.gate.Trip(overloadTestKey(aistudio.PoolScopePro), 2)
	guard.gate.Trip(overloadTestKey(aistudio.PoolScopeUltra), 0)
	harness.takeLogs()
	harness.clock.Advance(time.Second)
	changed, released := guard.setSettings(1, 0)
	if !changed || released != 2 || guard.gate.engaged.Load() || harness.state(aistudio.PoolScopePro) != overloadNormal {
		t.Fatalf("PAUSE 改为 0 应立即解除全部暂停：changed=%v released=%d", changed, released)
	}
	if _, _, ok := guard.gate.LastRelease(overloadTestKey(aistudio.PoolScopePro)); ok {
		t.Fatal("PAUSE 改为 0 应清掉级别")
	}
	lines := logsContaining(harness.takeLogs(), "原因=设置关闭")
	if len(lines) != 2 || strings.Contains(lines[0], "沿用") || strings.Contains(lines[1], "沿用") {
		t.Fatalf("应写两行设置关闭的解除：%q", lines)
	}
	if line := guard.settingsLine(1, 0, true, 2); line != "模型过载快速失败设置已更新并立即生效 | OVERLOAD_RETRY=1 | OVERLOAD_PAUSE=0s | 解除 2 个暂停" {
		t.Fatalf("设置日志=%q", line)
	}
	if line := guard.settingsLine(1, 15*time.Second, false, 0); line != "模型过载快速失败设置已更新并立即生效 | OVERLOAD_RETRY=1 | OVERLOAD_PAUSE=15s（最长 2m0s）" {
		t.Fatalf("设置日志=%q", line)
	}
	if line := guard.settingsLine(0, 0, true, 0); !strings.HasSuffix(line, " | 解除 0 个暂停 | 已关闭（与旧版相同）") {
		t.Fatalf("设置日志=%q", line)
	}
	// 只收紧模式下进入过载中，再改回刹车：过载中的键退出
	harness.matureBatch(aistudio.PoolScopeUltra, gateTestStart.Add(10*time.Minute), 40, 0, 0)
	if harness.state(aistudio.PoolScopeUltra) != overloadHot || guard.hotKeys.Load() != 1 {
		t.Fatal("只收紧模式下条件成立应进入过载中")
	}
	harness.takeLogs()
	harness.clock.Advance(time.Second)
	guard.setSettings(2, 15*time.Second)
	if harness.state(aistudio.PoolScopeUltra) != overloadNormal || guard.hotKeys.Load() != 0 {
		t.Fatal("改为刹车后过载中的键应退出")
	}
	if lines := logsContaining(harness.takeLogs(), "模型过载收紧解除"); len(lines) != 1 || !strings.Contains(lines[0], "原因=改为刹车（OVERLOAD_PAUSE>0）") {
		t.Fatalf("应写一行收紧解除：%q", lines)
	}
	if guard.retryValue() != 2 {
		t.Fatal("OVERLOAD_RETRY 应立即生效")
	}
	// 两项都为 0：关闭并清空窗口
	harness.matureBatch(aistudio.PoolScopeNormal, gateTestStart.Add(20*time.Minute), 39, 0, 0)
	guard.setSettings(0, 0)
	guard.mu.Lock()
	keys := len(guard.keys)
	guard.mu.Unlock()
	if keys != 0 || guard.enabled.Load() {
		t.Fatalf("两项都为 0 时应关闭并清空窗口，剩 %d 个键", keys)
	}
	harness.matureBatch(aistudio.PoolScopeNormal, gateTestStart.Add(30*time.Minute), 40, 0, 100)
	guard.mu.Lock()
	keys = len(guard.keys)
	guard.mu.Unlock()
	if keys != 0 || guard.admit(aistudio.PoolScopeNormal, overloadTestModel, "req-off", false) != nil {
		t.Fatal("关闭后不观测、不判断")
	}
	if _, ok := guard.snapshot(); ok {
		t.Fatal("关闭后不提供状态")
	}
	if guard.keyState(aistudio.PoolScopeNormal, overloadTestModel) != overloadNormal {
		t.Fatal("关闭后一律正常")
	}
}

// TestOverloadAdmit 入口：关闭时为 nil；正常放行；全部在刹车中时拒绝（刹车拒绝错误：号池、模型、分区、恢复时刻、级别与本段拒绝数，
// 建议重试为暂停到期）；到期后领试探票；排查请求不拒绝、不领票；多个分区时去掉该模型没有账号能生成的分区再判断
func TestOverloadAdmit(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 0, 0)
	guard := harness.guard
	if guard.admit(aistudio.PoolScopePro, overloadTestModel, "req-0", false) != nil {
		t.Fatal("关闭时应为 nil")
	}
	var nilRun *overloadRun
	if nilRun.isProbe() || nilRun.rejection() != nil || nilRun.effective(aistudio.PoolScopePro) != overloadNormal {
		t.Fatal("nil 的运行状态应安全")
	}
	nilRun.overloaded(aistudio.PoolScopePro, "ov@example.com", time.Now(), nil)
	nilRun.succeeded(aistudio.PoolScopePro, "ov@example.com", time.Now())
	nilRun.settle("请求结束")
	guard.setSettings(1, 15*time.Second)
	run := guard.admit(aistudio.PoolScopePro, "models/"+strings.ToUpper(overloadTestModel), "req-1", false)
	if run == nil || run.rejection() != nil || run.isProbe() || run.model != overloadTestModel || len(run.partitions) != 1 {
		t.Fatalf("正常时应放行（模型按目录 ID 小写）：%+v", run)
	}
	event, _ := guard.gate.Trip(overloadTestKey(aistudio.PoolScopePro), 1)
	harness.clock.Advance(3 * time.Second)
	run = guard.admit(aistudio.PoolScopePro, overloadTestModel, "req-2", false)
	err := run.rejection()
	var overloaded *aistudio.ModelOverloadedError
	if !errors.As(err, &overloaded) || overloaded.Kind != aistudio.ModelOverloadKindPaused || !overloaded.Until.Equal(event.until) ||
		overloaded.Partition != aistudio.PoolScopePro || overloaded.Pool != aistudio.PoolScopePro || overloaded.Cause != nil {
		t.Fatalf("刹车中应拒绝：%#v", err)
	}
	want := "模型过载刹车中，未发往上游 | 号池=/pro | 模型=" + overloadTestModel + " | 分区=Pro（恢复 " + overloadClockText(event.until) +
		"，级别 1）| 本段已拒绝=1"
	if err.Error() != want || !aistudio.ModelOverloadPaused(err) {
		t.Fatalf("拒绝文案=%q\n期望 %q", err.Error(), want)
	}
	if trace := guard.admit(aistudio.PoolScopePro, overloadTestModel, "req-trace", true); trace == nil || trace.rejection() != nil ||
		trace.isProbe() || !trace.bypass {
		t.Fatal("排查请求不受刹车拦截")
	}
	harness.clock.Set(event.until)
	probe := guard.admit(aistudio.PoolScopePro, overloadTestModel, "req-3", false)
	if partition, ok := probe.probePartition(); !probe.isProbe() || !ok || partition != aistudio.PoolScopePro || probe.rejection() != nil {
		t.Fatal("到期后的第一个请求应领到试探票")
	}
	for index := 1; index < guard.params.probeConcurrency; index++ {
		if more := guard.admit(aistudio.PoolScopePro, overloadTestModel, fmt.Sprintf("req-3-%d", index), false); !more.isProbe() {
			t.Fatalf("到期后同时在途最多 %d 个试探：第 %d 个没有领到", guard.params.probeConcurrency, index+1)
		}
	}
	rejected := guard.admit(aistudio.PoolScopePro, overloadTestModel, "req-4", false).rejection()
	if !strings.Contains(rejected.Error(), "分区=Pro（试探中，级别 1）| 本段已拒绝=2") {
		t.Fatalf("试探中的拒绝文案=%q", rejected.Error())
	}
	// 最近一小时的刹车拒绝在请求最终以它结束时计（与账本 overload_paused 同口径；改用其他模型时目标模型在入口被挡下的不算），入口本身不计
	if status, _ := guard.snapshot(); status.hour.rejected != 0 {
		t.Fatalf("入口拒绝本身不计入最近一小时：%d", status.hour.rejected)
	}
	guard.noteEnd(aistudio.ModelOverloadKindPaused)
	guard.noteEnd(aistudio.ModelOverloadKindPaused)
	if status, _ := guard.snapshot(); status.hour.rejected != 2 {
		t.Fatalf("最近一小时的刹车拒绝 = %d，期望 2", status.hour.rejected)
	}

	// 多个分区：普通路径（普通号池与 Ultra 号池）的 Ultra 独有模型只看 Ultra 分区
	ultraOnly, shared := "gemini-test-ultra-only", "gemini-test-shared"
	pool := overloadTestPool(t, map[string][]string{
		"ov-free@example.com":  {shared},
		"ov-ultra@example.com": {shared, ultraOnly},
	})
	if !pool.ModelGenerationServableIn(aistudio.PoolScopeUltra, ultraOnly) || pool.ModelGenerationServableIn(aistudio.PoolScopeNormal, ultraOnly) {
		t.Fatal("测试号池：Ultra 独有模型只在 Ultra 分区可生成")
	}
	guard = harness.guard
	guard.pool = pool
	guard.gate.Trip(gateKey{partition: aistudio.PoolScopeUltra, model: ultraOnly}, 0)
	guard.gate.Trip(gateKey{partition: aistudio.PoolScopeUltra, model: shared}, 0)
	if run := guard.admit(aistudio.PoolScopeNormalUltra, ultraOnly, "req-5", false); run.rejection() == nil ||
		len(run.partitions) != 1 || run.partitions[0] != aistudio.PoolScopeUltra {
		t.Fatalf("Ultra 独有模型在 Ultra 分区刹车时应拒绝：%+v", run)
	}
	if run := guard.admit(aistudio.PoolScopeNormalUltra, shared, "req-6", false); run.rejection() != nil || len(run.partitions) != 2 {
		t.Fatalf("普通分区还能接的模型应放行：%+v", run)
	}
	run = guard.admit(aistudio.PoolScopeNormalUltra, "gemini-test-nowhere", "req-7", false)
	if run.rejection() != nil || len(run.partitions) != 2 {
		t.Fatalf("哪个分区都不能生成的模型保留原分区集合：%+v", run)
	}
	// 租约账号的家分区：每次尝试按账户池取
	for accountID, want := range map[string]aistudio.PoolScope{"ov-free@example.com": aistudio.PoolScopeNormal, "ov-ultra@example.com": aistudio.PoolScopeUltra} {
		lease, err := pool.AcquireAccount(context.Background(), accountID)
		if err != nil {
			t.Fatal(err)
		}
		got := run.partitionOf(lease)
		_ = lease.Release()
		if got != want {
			t.Fatalf("%s 的家分区 = %v，期望 %v", accountID, got, want)
		}
	}
	if run.partitionOf(nil) != aistudio.PoolScopeNormal || nilRun.partitionOf(nil) != aistudio.PoolScopeNormal {
		t.Fatal("没有租约时按普通分区")
	}
}

// overloadTestPool 造只在内存里的就绪账户：账号 ID 含 ultra 的为 Ultra 权益，其余为 Free；目录为给出的模型
func overloadTestPool(t *testing.T, catalogs map[string][]string) *aistudio.AccountPool {
	t.Helper()
	accounts := make([]*aistudio.Account, 0, len(catalogs))
	for id := range catalogs {
		accounts = append(accounts, &aistudio.Account{ID: id, Config: aistudio.DefaultAccountConfig(id), State: aistudio.AccountReady})
	}
	pool := aistudio.NewAccountPool(accounts, 2)
	for id, models := range catalogs {
		tier := aistudio.BenefitTierFree
		if strings.Contains(id, "ultra") {
			tier = aistudio.BenefitTierUltra
		}
		catalog := make([]aistudio.Model, 0, len(models))
		for _, model := range models {
			catalog = append(catalog, aistudio.Model{ID: model, Methods: []string{"generateContent", "countTokens"},
				Capabilities: map[string]bool{"chat_model": true}})
		}
		if err := pool.SetCatalog(id, tier, catalog); err != nil {
			t.Fatal(err)
		}
	}
	return pool
}

// TestOverloadProbeFlow 试探流程：票所属分区的第一个过载即翻倍（之后的过载不再算），成功按“试探成功”解除，结束时没有证据按“试探没有过载证据”
// 解除不翻倍（幂等）；试探的第一个过载已翻倍、按收紧规则再换的账号成功时按“试探请求换号后成功”解除（级别保留，不写成进行中的请求成功）；
// 排查请求的成功按“排查请求成功”解除；本请求的过载次数与账号数
func TestOverloadProbeFlow(t *testing.T) {
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	harness := newOverloadHarness(t, params, 1, 15*time.Second)
	guard := harness.guard
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	guard.gate.Trip(key, 0)
	harness.clock.Advance(15 * time.Second)
	probe := guard.admit(pro, overloadTestModel, "req-probe", false)
	now := harness.clock.Now()
	probe.overloaded(pro, "ov-a@example.com", now.Add(-9*time.Second), overloadRPC())
	probe.overloaded(pro, "ov-b@example.com", now.Add(-9*time.Second), overloadRPC())
	if until := guard.gate.RetryAt(key); !until.Equal(now.Add(30 * time.Second)) {
		t.Fatalf("试探失败一次应暂停 30s（第二次过载不再翻倍）：%v", until)
	}
	if probe.overloads != 2 || len(probe.accounts) != 2 {
		t.Fatalf("本请求过载 %d 次、%d 个账号", probe.overloads, len(probe.accounts))
	}
	probe.settle("请求结束")
	if harness.state(pro) != overloadBraking {
		t.Fatal("已出结论的票结束时不应再解除")
	}
	harness.clock.Advance(30 * time.Second)
	second := guard.admit(pro, overloadTestModel, "req-probe-2", false)
	harness.takeLogs()
	second.succeeded(pro, "ov-c@example.com", harness.clock.Now().Add(-4*time.Second))
	if harness.state(pro) != overloadNormal || len(logsContaining(harness.takeLogs(), "原因=试探成功")) != 1 {
		t.Fatal("试探成功应解除")
	}
	// 10 分钟内再次成立沿用级别 1（与 observeOverload 按 LastRelease 给出的相同）
	harness.clock.Advance(time.Second)
	guard.gate.Trip(key, 1)
	harness.clock.Advance(30 * time.Second)
	third := guard.admit(pro, overloadTestModel, "req-probe-3", false)
	third.settle("额度不足")
	third.settle("再一次")
	if harness.state(pro) != overloadNormal {
		t.Fatal("没有证据应解除")
	}
	if lines := logsContaining(harness.takeLogs(), "原因=试探没有过载证据（额度不足）"); len(lines) != 1 {
		t.Fatalf("应写一行没有证据的解除：%q", lines)
	}
	if level, _, _ := guard.gate.LastRelease(key); level != 1 {
		t.Fatalf("没有证据不翻倍：级别=%d，期望沿用 1", level)
	}
	// 试探的第一个过载翻倍，同一请求再换的账号成功：解除，原因写试探请求换号后成功，级别 1 保留（下一段沿用）
	harness.clock.Advance(time.Second)
	guard.gate.Trip(key, 0)
	harness.clock.Advance(15 * time.Second)
	retried := guard.admit(pro, overloadTestModel, "req-probe-4", false)
	retried.overloaded(pro, "ov-d@example.com", harness.clock.Now().Add(-9*time.Second), overloadRPC())
	harness.clock.Advance(3 * time.Second)
	retried.succeeded(pro, "ov-e@example.com", harness.clock.Now().Add(-2*time.Second))
	logs := harness.takeLogs()
	if harness.state(pro) != overloadNormal || len(logsContaining(logs, "模型过载试探失败，暂停延长")) != 1 ||
		len(logsContaining(logs, "原因=试探请求换号后成功 | 共暂停=18s | 试探=1 次 | 拒绝=0 个请求 | 级别=1（10 分钟内再次成立沿用）")) != 1 {
		t.Fatalf("试探翻倍后换号成功应按“试探请求换号后成功”解除并保留级别：%q", logs)
	}
	if level, _, _ := guard.gate.LastRelease(key); level != 1 {
		t.Fatalf("换号后成功解除保留翻倍后的级别：%d", level)
	}
	harness.clock.Advance(time.Second)
	guard.gate.Trip(key, 0)
	harness.clock.Advance(time.Second)
	trace := guard.admit(pro, overloadTestModel, "req-trace", true)
	trace.succeeded(pro, "ov-t@example.com", harness.clock.Now())
	if lines := logsContaining(harness.takeLogs(), "原因=排查请求成功"); len(lines) != 1 || harness.state(pro) != overloadNormal {
		t.Fatalf("排查请求成功应解除：%q", lines)
	}
}

// TestOverloadHotMode 只收紧模式（OVERLOAD_PAUSE=0、OVERLOAD_RETRY>0）：条件成立时键进入过载中（不拒绝），各分区都在过载中时入口标记收紧；
// 之后任一观测后按 0.75 复查，不成立即退出（写收紧解除），10 分钟内再次进入按 0.75
func TestOverloadHotMode(t *testing.T) {
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	harness := newOverloadHarness(t, params, 1, 0)
	guard := harness.guard
	ultra := aistudio.PoolScopeUltra
	at := gateTestStart.Add(10 * time.Minute)
	harness.matureBatch(ultra, at, 40, 0, 0)
	if harness.state(ultra) != overloadHot || guard.gate.engaged.Load() {
		t.Fatal("只收紧模式下条件成立应进入过载中、不刹车")
	}
	lines := logsContaining(harness.takeLogs(), "模型过载比例高，收紧换号")
	if len(lines) != 1 || !strings.HasSuffix(lines[0], "| 过载后最多再换 1 个账号") || !strings.Contains(lines[0], "样本=40（过载 40、成功 0，下界 0.86）") {
		t.Fatalf("收紧日志=%q", lines)
	}
	run := guard.admit(ultra, overloadTestModel, "req-1", false)
	if run.rejection() != nil || run.isProbe() || !run.tightened {
		t.Fatalf("各分区都在过载中时应放行并标记收紧：%+v", run)
	}
	if run := guard.admit(aistudio.PoolScopeNormalUltra, overloadTestModel, "req-2", false); run.tightened {
		t.Fatal("普通分区不在过载中时不收紧")
	}
	status, ok := guard.snapshot()
	if !ok || len(status.keys) != 1 || status.keys[0].state != "hot" || status.keys[0].partition != ultra || status.maxPause != 0 || status.hour.trips != 1 {
		t.Fatalf("状态=%+v", status)
	}
	// 一次成功：最近 60 秒的过载比例降到 0.5，退出过载中
	harness.clock.Set(at.Add(5 * time.Second))
	guard.observeSuccess(ultra, overloadTestModel, "ov-ok@example.com", "req-ok", at.Add(time.Second), overloadOriginInflight)
	if harness.state(ultra) != overloadNormal || guard.hotKeys.Load() != 0 {
		t.Fatal("复查不成立应退出过载中")
	}
	if lines := logsContaining(harness.takeLogs(), "模型过载收紧解除"); len(lines) != 1 || !strings.HasSuffix(lines[0], "| 共收紧=5s") {
		t.Fatalf("收紧解除日志=%q", lines)
	}
	// 10 分钟内再次进入按 0.75：38/40 即进入
	harness.matureBatch(ultra, at.Add(3*time.Minute), 38, 2, 100)
	if harness.state(ultra) != overloadHot {
		t.Fatal("10 分钟内 38/40 应按 0.75 再次进入过载中")
	}
}

// TestOverloadHotIdle 只收紧模式的过载中键闲置即退出（与刹车“到期后 10 分钟没有请求即解除”对称）：进入时为闲置退出排定 sweep；有观测时
// 不退出、按最后一次观测顺延；10 分钟没有任何观测后 sweep 让它退出（写收紧解除，原因为闲置，共收紧算到闲置满 10 分钟的那一刻），之后的第一个
// 请求不再按收紧处理；定时器没有准时时管理页状态不列出它，请求路径读状态（入口、keyState）先让它退出
func TestOverloadHotIdle(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 0)
	guard := harness.guard
	pro := aistudio.PoolScopePro
	at := gateTestStart.Add(10 * time.Minute)
	harness.matureBatch(pro, at, 40, 0, 1)
	if harness.state(pro) != overloadHot {
		t.Fatal("条件成立应进入过载中")
	}
	harness.takeLogs()
	harness.mu.Lock()
	timers := append([]time.Duration(nil), harness.timers...)
	harness.mu.Unlock()
	if !containsDuration(timers, 10*time.Minute) {
		t.Fatalf("进入过载中应为闲置退出排定 10 分钟后的 sweep：%v", timers)
	}
	// 4 分钟时又一次过载（与之前的尝试相隔不到 5 分钟，之前的样本照常参与、条件照旧成立）：不退出，闲置从它起算
	harness.observeAt(pro, at.Add(4*time.Minute-5*time.Second), at.Add(4*time.Minute), true, 70, 70)
	harness.clock.Set(at.Add(10 * time.Minute))
	guard.sweep()
	if guard.hotKeys.Load() != 1 || harness.state(pro) != overloadHot || len(harness.takeLogs()) != 0 {
		t.Fatal("有观测时不应按闲置退出")
	}
	harness.clock.Set(at.Add(14*time.Minute + 30*time.Second))
	guard.sweep()
	want := "INFO 模型过载收紧解除 | 分区=Pro | 模型=" + overloadTestModel + " | 共收紧=14m0s | 原因=10 分钟没有过载或成功的尝试"
	if logs := harness.takeLogs(); guard.hotKeys.Load() != 0 || len(logs) != 1 || logs[0] != want {
		t.Fatalf("闲置 10 分钟应退出：hotKeys=%d 日志=%q\n期望 %q", guard.hotKeys.Load(), logs, want)
	}
	if status, _ := guard.snapshot(); len(status.keys) != 0 {
		t.Fatalf("退出后状态不应再列出：%+v", status.keys)
	}
	if run := guard.admit(pro, overloadTestModel, "req-after-idle", false); run.tightened {
		t.Fatal("闲置退出后的第一个请求不应按收紧处理")
	}
	// 定时器没有准时（这里不调 sweep）：状态快照只读、不列出已闲置的键；入口读状态时先让它退出
	at = at.Add(time.Hour)
	harness.matureBatch(pro, at, 40, 0, 200)
	if harness.state(pro) != overloadHot {
		t.Fatal("应再次进入过载中")
	}
	harness.takeLogs()
	harness.clock.Set(at.Add(2 * time.Hour))
	if status, _ := guard.snapshot(); len(status.keys) != 0 || guard.hotKeys.Load() != 1 {
		t.Fatalf("快照不应列出已闲置的键（只读，不在这里退出）：%+v hotKeys=%d", status.keys, guard.hotKeys.Load())
	}
	if run := guard.admit(pro, overloadTestModel, "req-late", false); run.tightened || guard.hotKeys.Load() != 0 {
		t.Fatalf("入口应先让闲置的键退出、不按收紧处理：tightened=%v hotKeys=%d", run.tightened, guard.hotKeys.Load())
	}
	if lines := logsContaining(harness.takeLogs(), "共收紧=10m0s | 原因=10 分钟没有过载或成功的尝试"); len(lines) != 1 {
		t.Fatalf("应写一行闲置退出（共收紧算到闲置满 10 分钟）：%q", lines)
	}
	// keyState（进行中的请求按它决定）同样先让闲置的键退出
	at = at.Add(3 * time.Hour)
	harness.matureBatch(pro, at, 40, 0, 300)
	harness.clock.Set(at.Add(11 * time.Minute))
	if harness.state(pro) != overloadNormal || guard.hotKeys.Load() != 0 {
		t.Fatal("keyState 应先让闲置的键退出")
	}
}

// TestOverloadHotGap 过载中（只收紧）的键连续 5 分钟以上没有尝试开始之后的第一次观测（还没到 10 分钟的闲置退出）：空档以前的样本不再参与，
// 样本不够即退出收紧（写收紧解除，不带闲置的原因），之后的请求不按收紧处理；不到 5 分钟时照常按之前的样本复查（见 TestOverloadHotIdle）
func TestOverloadHotGap(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 0)
	guard := harness.guard
	pro := aistudio.PoolScopePro
	at := gateTestStart.Add(10 * time.Minute)
	harness.matureBatch(pro, at, 40, 0, 1)
	if harness.state(pro) != overloadHot {
		t.Fatal("条件成立应进入过载中")
	}
	harness.takeLogs()
	// 7 分钟时的一次过载：与之前最后一次尝试开始（at−10s）之间连续 5 分钟以上没有尝试开始
	harness.observeAt(pro, at.Add(7*time.Minute-5*time.Second), at.Add(7*time.Minute), true, 70, 70)
	want := "INFO 模型过载收紧解除 | 分区=Pro | 模型=" + overloadTestModel + " | 共收紧=7m0s"
	if logs := harness.takeLogs(); guard.hotKeys.Load() != 0 || harness.state(pro) != overloadNormal || len(logs) != 1 || logs[0] != want {
		t.Fatalf("空档之后的观测应按样本不够退出收紧：hotKeys=%d 日志=%q\n期望 %q", guard.hotKeys.Load(), logs, want)
	}
	if run := guard.admit(pro, overloadTestModel, "req-after-gap", false); run.tightened {
		t.Fatal("退出收紧后的请求不应按收紧处理")
	}
}

// TestOverloadSnapshot 状态快照：设置、最长暂停、刹车中的键（暂停与试探中，按开始时刻排序，最多 statusKeysMax 个）与最近一小时计数
func TestOverloadSnapshot(t *testing.T) {
	params := defaultOverloadParams()
	params.statusKeysMax = 2
	harness := newOverloadHarness(t, params, 1, 15*time.Second)
	guard := harness.guard
	guard.gate.Trip(overloadTestKey(aistudio.PoolScopePro), 1)
	harness.clock.Advance(time.Second)
	guard.gate.Trip(overloadTestKey(aistudio.PoolScopeUltra), 0)
	harness.clock.Advance(time.Second)
	guard.gate.Trip(overloadTestKey(aistudio.PoolScopeNormal), 0)
	harness.clock.Set(gateTestStart.Add(16 * time.Second))
	for index := range guard.params.probeConcurrency {
		guard.admit(aistudio.PoolScopeUltra, overloadTestModel, fmt.Sprintf("req-probe-%d", index), false)
	}
	guard.admit(aistudio.PoolScopeUltra, overloadTestModel, "req-rejected", false)
	guard.noteEnd(aistudio.ModelOverloadKindPaused)
	guard.noteEnd(aistudio.ModelOverloadKindFastFail)
	guard.noteEnd(aistudio.ModelOverloadKindExhausted)
	guard.noteEnd(aistudio.ModelOverloadKindExhausted)
	status, ok := guard.snapshot()
	if !ok || status.retry != 1 || status.pause != 15*time.Second || status.maxPause != 2*time.Minute {
		t.Fatalf("设置=%+v", status)
	}
	if len(status.keys) != 2 || status.keys[0].partition != aistudio.PoolScopePro || status.keys[0].state != "paused" || status.keys[0].level != 1 ||
		status.keys[1].partition != aistudio.PoolScopeUltra || status.keys[1].state != "probing" || status.keys[1].probes != guard.params.probeConcurrency || status.keys[1].rejected != 1 {
		t.Fatalf("键=%+v", status.keys)
	}
	if status.hour != (overloadHourCounts{trips: 3, rejected: 1, fastFailed: 1, exhausted: 2}) {
		t.Fatalf("最近一小时=%+v", status.hour)
	}
	harness.clock.Advance(61 * time.Minute)
	if status, _ := guard.snapshot(); status.hour != (overloadHourCounts{}) {
		t.Fatalf("一小时以前的计数不应计入：%+v", status.hour)
	}
}

// TestOverloadSweepTimer 定时器：进入暂停后排到空闲解除的时刻，领到试探票后提前到兜底上限；回调执行 sweep 做到时的解除；
// 生成服务实例已结束时回调什么也不做
func TestOverloadSweepTimer(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	guard := harness.guard
	lifecycle, cancel := context.WithCancel(context.Background())
	guard.lifecycle = lifecycle
	key := overloadTestKey(aistudio.PoolScopePro)
	guard.gate.Trip(key, 0)
	harness.mu.Lock()
	timers := append([]time.Duration(nil), harness.timers...)
	harness.mu.Unlock()
	if len(timers) != 1 || timers[0] != 15*time.Second+10*time.Minute {
		t.Fatalf("进入暂停后应排到空闲解除：%v", timers)
	}
	harness.clock.Advance(15 * time.Second)
	guard.admit(aistudio.PoolScopePro, overloadTestModel, "req-probe", false)
	harness.mu.Lock()
	timers = append([]time.Duration(nil), harness.timers...)
	callback := harness.callbacks[len(harness.callbacks)-1]
	harness.mu.Unlock()
	if len(timers) != 2 || timers[1] != 30*time.Second {
		t.Fatalf("领到试探票后应提前到兜底上限：%v", timers)
	}
	harness.clock.Advance(30 * time.Second)
	cancel()
	callback()
	// 直接看条目（State 读取时自己也会做到时的解除）
	guard.gate.mu.Lock()
	stillBraking := guard.gate.entries[key].braking
	guard.gate.mu.Unlock()
	if !stillBraking {
		t.Fatal("生成服务实例已结束时回调不应执行 sweep")
	}
	guard.lifecycle = context.Background()
	callback()
	guard.gate.mu.Lock()
	stillBraking = guard.gate.entries[key].braking
	guard.gate.mu.Unlock()
	if stillBraking {
		t.Fatal("回调应执行 sweep，按兜底上限解除")
	}
	if lines := logsContaining(harness.takeLogs(), "原因=试探超时放开（认领后 30s 没有结论）"); len(lines) != 1 {
		t.Fatalf("应写一行兜底解除：%q", lines)
	}
}

// TestOverloadTrackedService 生成服务的过载判定：newTrackedService 建立、测试直接构造的实例延迟建立；零值设置为关闭；setOverloadSettings 转给它
func TestOverloadTrackedService(t *testing.T) {
	service := &trackedService{}
	guard := service.overloadGuard()
	if guard == nil || guard != service.overloadGuard() || guard.enabled.Load() {
		t.Fatal("延迟建立的过载判定应唯一且默认关闭")
	}
	if changed, released := service.setOverloadSettings(1, 15*time.Second); !changed || released != 0 || !guard.enabled.Load() {
		t.Fatal("setOverloadSettings 应应用设置")
	}
	if guard.admit(aistudio.PoolScopeAll, overloadTestModel, "req", false) == nil {
		t.Fatal("开启后入口应建立运行状态")
	}
	if got := fmt.Sprint(overloadPartitions(aistudio.PoolScopeAll)); got != fmt.Sprint([]aistudio.PoolScope{aistudio.PoolScopeNormal, aistudio.PoolScopeUltra, aistudio.PoolScopePro}) {
		t.Fatalf("不限号池应包含三个分区：%s", got)
	}
	if len(overloadPartitions(aistudio.PoolScopeExtra)) != 0 {
		t.Fatal("补充池不是请求号池，不含分区")
	}
}

// TestOverloadConcurrent 并发：观测、入口、状态、快照、sweep 与设置切换同时进行（小常量让刹车反复成立与解除），-race 下没有数据竞争、
// 没有死锁（闸门的通知在释放闸门的锁之后再取判定的锁，判定调用闸门时不持有自己的锁）
func TestOverloadConcurrent(t *testing.T) {
	params := defaultOverloadParams()
	params.window, params.bucket, params.maturity = time.Second, 100*time.Millisecond, 0
	params.minSamples, params.sampleMaxAge, params.logInterval = 5, time.Minute, time.Millisecond
	params.probeHardCap, params.idleRelease, params.levelHold = 300*time.Millisecond, time.Second, 2*time.Second
	harness := newOverloadHarness(t, params, 1, 50*time.Millisecond)
	guard := harness.guard
	partitions := []aistudio.PoolScope{aistudio.PoolScopeNormal, aistudio.PoolScopeUltra, aistudio.PoolScopePro}
	done := make(chan struct{})
	var trips atomic.Int64
	// iterations 为工作协程已做完的迭代数，设置切换按它定步调（见下文 phaseIterations）
	var iterations atomic.Int64
	var workers, background sync.WaitGroup
	for worker := range 8 {
		workers.Go(func() {
			for index := range 400 {
				partition := partitions[(worker+index)%len(partitions)]
				request := fmt.Sprintf("req-%d-%d", worker, index/3)
				account := fmt.Sprintf("ov-%d@example.com", index%7)
				now := harness.clock.Advance(3 * time.Millisecond)
				run := guard.admit(aistudio.PoolScopeAll, overloadTestModel, request, index%17 == 0)
				if index%20 == 19 {
					run.succeeded(partition, account, now.Add(-time.Millisecond))
				} else {
					run.overloaded(partition, account, now.Add(-2*time.Millisecond), overloadRPC())
				}
				_ = guard.effectiveState(partitions, partition, overloadTestModel)
				_, _ = guard.retryAt(aistudio.ModelOverloadKindFastFail, partitions, partition, overloadTestModel, nil, false)
				_ = guard.estimate(partition, overloadTestModel)
				run.settle("请求结束")
				iterations.Add(1)
			}
		})
	}
	background.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
			}
			guard.sweep()
			guard.snapshot()
			guard.gate.Snapshot()
			for _, line := range harness.takeLogs() {
				if strings.Contains(line, "暂停新请求") || strings.Contains(line, "收紧换号") {
					trips.Add(1)
				}
			}
		}
	})
	// 设置切换的步调：每一档至少 1ms，且工作协程在这一档里至少做完 phaseIterations 次迭代才换下一档。原先只按 1ms 切换：空闲的机器上
	// 每一档只有十几到几十次迭代（每个分区几个到十几个样本），每 4 档又有一次两项都为 0、清空窗口，样本凑不够 Wilson 下界（过载约 95% 时
	// 要 60 个左右），刹车与收紧常常一次都没成立，下面的断言约四到六成失败。150 次时清空之后的前两档每个分区就有约 100 个样本
	const phaseIterations = 150
	background.Go(func() {
		settings := []struct {
			retry int
			pause time.Duration
		}{{1, 0}, {2, 50 * time.Millisecond}, {0, 0}, {1, 50 * time.Millisecond}}
		last := int64(0)
		for index := 0; ; {
			select {
			case <-done:
				return
			case <-time.After(time.Millisecond):
			}
			if current := iterations.Load(); current-last >= phaseIterations {
				last = current
				guard.setSettings(settings[index%len(settings)].retry, settings[index%len(settings)].pause)
				index++
			}
		}
	})
	finished := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
		background.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(2 * time.Minute):
		t.Fatal("并发用例没有结束（疑似死锁）")
	}
	if guard.hotKeys.Load() < 0 {
		t.Fatalf("过载中的键数不应为负：%d", guard.hotKeys.Load())
	}
	// 后台最后一次取日志之后才写出的成立行
	for _, line := range harness.takeLogs() {
		if strings.Contains(line, "暂停新请求") || strings.Contains(line, "收紧换号") {
			trips.Add(1)
		}
	}
	if trips.Load() == 0 {
		t.Fatal("并发用例里刹车或收紧应成立过")
	}
}
