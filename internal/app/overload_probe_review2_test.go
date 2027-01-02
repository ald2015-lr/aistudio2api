package app

import (
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 试探提前判定的第二轮复查补的测试：较早的提前判定收到首个事件（确认）是真实的成功、撤回升级时记为试探失败、升级交回多票的名额、
// 普通的延长行照旧限频

// TestOverloadProbeReviewConfirmVoidsNewer 较早的试探 A 提前判定成功之后窗口再次成立、新的试探 B 也提前判定成功；A 的那次发送随后收到首个事件
// （真实的上游成功，确认 A），B 的那次发送再在首个事件之前过载：与 B 没有提前判定时一样，键保持正常（确认与 observeSuccess 一样清掉同一键
// 更新的撤回记录、递增真实成功次数）
func TestOverloadProbeReviewConfirmVoidsNewer(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	for _, early := range []bool{false, true} {
		t.Run(map[bool]string{false: "B 没有提前判定", true: "B 提前判定成功"}[early], func(t *testing.T) {
			harness := newOverloadHarness(t, params, 1, 15*time.Second)
			guard := harness.guard
			a, _, _ := probeReviewAccept(t, harness, 0, 0)
			harness.clock.Advance(time.Second)
			// 窗口按沿用的级别 0 再次成立
			guard.gate.Trip(key, 0)
			harness.clock.Advance(15 * time.Second)
			b := guard.admit(pro, overloadTestModel, "req-b", false)
			if !b.isProbe() {
				t.Fatal("B 应领到票")
			}
			grace := b.acceptGrace(pro, "ov-002@example.com", harness.clock.Now(), true)
			harness.clock.Advance(grace.wait)
			if early {
				grace.fire()
				if !b.acceptOpen || harness.state(pro) != overloadNormal {
					t.Fatal("B 应提前判定成功")
				}
			}
			guard.mu.Lock()
			before := guard.keys[key].successes
			guard.mu.Unlock()
			harness.takeLogs()
			// A 的那次发送收到首个事件：真实的上游成功（确认，不再记样本）
			a.succeeded(pro, "ov-001@example.com", harness.clock.Now())
			guard.mu.Lock()
			after, marker := guard.keys[key].successes, guard.keys[key].accepted
			guard.mu.Unlock()
			if after != before+1 || marker != 0 {
				t.Fatalf("确认应递增真实成功次数、清掉撤回记录：successes %d→%d accepted=%d", before, after, marker)
			}
			harness.clock.Advance(2 * time.Second)
			// B 的那次发送在首个事件之前过载（与 runtime.go 相同：先 acceptEnd 再 overloadedFrom）
			b.acceptEnd(true)
			b.overloaded(pro, "ov-002@example.com", harness.clock.Now().Add(-7*time.Second), overloadRPC())
			logs := harness.takeLogs()
			if state := guard.gate.State(key); state != gateNormal || b.probeFailed {
				t.Fatalf("A 的首个事件在 B 的提前判定之后到达，B 随后过载不应再暂停：状态 %d 级别 %d probeFailed=%v %q",
					state, probeReviewLevel(guard, key), b.probeFailed, logs)
			}
			if early && len(logsContaining(logs, "处理=不处理（之后已有请求成功） | 请求=req-b")) != 1 {
				t.Fatalf("B 的撤回应按之后已有请求成功不处理：%q", logs)
			}
		})
	}
}

// TestOverloadProbeReviewConfirmReleasesRetrip 提前判定成功之后撤回记录已被别的成功清掉、窗口又再次成立，那次发送随后收到首个事件：按试探成功
// 解除再次成立的暂停
func TestOverloadProbeReviewConfirmReleasesRetrip(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	harness := newOverloadHarness(t, params, 1, 15*time.Second)
	probe, _, _ := probeReviewAccept(t, harness, 0, 0)
	harness.guard.observeSuccess(pro, overloadTestModel, "ov-002@example.com", "req-other", harness.clock.Now(), overloadOriginInflight)
	harness.clock.Advance(time.Second)
	harness.guard.gate.Trip(key, 0)
	harness.clock.Advance(time.Second)
	harness.takeLogs()
	probe.succeeded(pro, "ov-001@example.com", harness.clock.Now())
	logs := harness.takeLogs()
	if harness.guard.gate.State(key) != gateNormal || len(logsContaining(logs, "原因=试探成功")) != 1 {
		t.Fatalf("首个事件应按试探成功解除再次成立的暂停：状态 %d %q", harness.guard.gate.State(key), logs)
	}
}

// TestOverloadProbeReviewRaisedProbeFailed 撤回时窗口已再次成立、升到级别 1（暂停升级）：本请求记为试探失败，之后换号在票所属分区成功按
// “试探请求换号后成功”解除
func TestOverloadProbeReviewRaisedProbeFailed(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	harness := newOverloadHarness(t, params, 1, 15*time.Second)
	probe, _, _ := probeReviewAccept(t, harness, 0, 0)
	harness.clock.Advance(time.Second)
	harness.guard.gate.Trip(key, 0)
	harness.clock.Advance(time.Second)
	harness.takeLogs()
	probe.acceptEnd(true)
	if logs := harness.takeLogs(); !probe.probeFailed || len(logsContaining(logs, "处理=暂停升到级别 1")) != 1 {
		t.Fatalf("升到级别 1 之后本请求应记为试探失败：probeFailed=%v %q", probe.probeFailed, logs)
	}
	probe.succeeded(pro, "ov-002@example.com", harness.clock.Now())
	if logs := harness.takeLogs(); len(logsContaining(logs, "原因=试探请求换号后成功")) != 1 {
		t.Fatalf("换号成功的解除原因：%q", logs)
	}
}

// TestProbeGateEscalateRaisedFreesSlots 多张票的一轮在途时 Escalate 升级：在途的票作废、名额全部交回，新一段到期后仍能领满 maxProbes 张
func TestProbeGateEscalateRaisedFreesSlots(t *testing.T) {
	harness := newGateHarness(t)
	harness.setParams(func(params *gateParams) { params.maxProbes = 3 })
	gate := harness.gate
	gate.Trip(gateKeyNormal, 0)
	harness.claim(gateKeyNormal)
	for range 2 {
		if decision := gate.AdmitAny([]gateKey{gateKeyNormal}); decision.ticket == nil {
			t.Fatalf("同一轮应还能领票：%+v", decision)
		}
	}
	if result := gate.Escalate(gateKeyNormal, 1, "撤回", nil); result != gateEscalateRaised {
		t.Fatalf("应升上去：%d", result)
	}
	harness.clock.Advance(30 * time.Second)
	for i := range 3 {
		if decision := gate.AdmitAny([]gateKey{gateKeyNormal}); decision.ticket == nil {
			t.Fatalf("升级后到期的第 %d 个请求应领到票：%+v", i+1, decision)
		}
	}
	if decision := gate.AdmitAny([]gateKey{gateKeyNormal}); decision.ticket != nil {
		t.Fatalf("名额用满之后不应再发票：%+v", decision)
	}
}

// TestOverloadProbeReviewPlainExtendLimited 普通的试探失败（不是撤回）的延长行照旧受同键限频（只有撤回进入或升级的暂停行不受）
func TestOverloadProbeReviewPlainExtendLimited(t *testing.T) {
	pro := aistudio.PoolScopePro
	params := defaultOverloadParams()
	params.logInterval = time.Minute
	harness := newOverloadHarness(t, params, 1, 15*time.Second)
	guard := harness.guard
	guard.gate.Trip(overloadTestKey(pro), 0)
	harness.clock.Advance(15 * time.Second)
	if logs := harness.takeLogs(); len(logsContaining(logs, "模型过载，暂停新请求")) != 1 {
		t.Fatalf("成立行：%q", logs)
	}
	probe := guard.admit(pro, overloadTestModel, "req-probe", false)
	if !probe.isProbe() {
		t.Fatal("应领到票")
	}
	probe.overloaded(pro, "ov-001@example.com", harness.clock.Now().Add(-2*time.Second), overloadRPC())
	if !probe.probeFailed || guard.gate.State(overloadTestKey(pro)) != gatePaused {
		t.Fatalf("试探失败应翻倍：probeFailed=%v", probe.probeFailed)
	}
	for _, line := range harness.takeLogs() {
		if strings.Contains(line, "暂停延长") {
			t.Fatalf("普通的延长行应受限频：%q", line)
		}
	}
}
