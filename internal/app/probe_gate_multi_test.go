package app

import (
	"testing"
	"time"
)

// 多张试探票（maxProbes=3，过载刹车用；额度试探不设，为 1）

// TestProbeGateMultiClaim 到期后最多 3 张票同时在途，第 4 个请求被拒绝（建议 probeRetry 后）；兜底上限从第一张票的认领起算
func TestProbeGateMultiClaim(t *testing.T) {
	harness := newGateHarness(t)
	harness.setParams(func(params *gateParams) { params.maxProbes = 3 })
	gate := harness.gate
	gate.Trip(gateKeyNormal, 0)
	first := harness.claim(gateKeyNormal)
	harness.clock.Advance(10 * time.Second)
	second, third := gate.AdmitAny([]gateKey{gateKeyNormal}), gate.AdmitAny([]gateKey{gateKeyNormal})
	rejected := gate.AdmitAny([]gateKey{gateKeyNormal})
	if second.ticket == nil || third.ticket == nil || rejected.pass || rejected.state != gateProbing ||
		!rejected.until.Equal(harness.clock.Now().Add(5*time.Second)) {
		t.Fatalf("应领到 3 张票、第 4 个拒绝：%+v %+v %+v", second, third, rejected)
	}
	if first.epoch != second.ticket.epoch || first.id == second.ticket.id {
		t.Fatal("同一段的票 epoch 相同、票号不同")
	}
	// 一张没有证据的票只交还这一张，空出的位置可以再领
	if !gate.ProbeInconclusive(second.ticket, "请求已取消") || gate.State(gateKeyNormal) != gateProbing {
		t.Fatal("其余票仍在途时没有证据不应解除")
	}
	if gate.ProbeInconclusive(second.ticket, "再一次") {
		t.Fatal("已交还的票不应再认")
	}
	if again := gate.AdmitAny([]gateKey{gateKeyNormal}); again.ticket == nil {
		t.Fatal("交还后应能再领")
	}
	harness.takeEvents()
	harness.clock.Set(gateTestStart.Add(15*time.Second + 30*time.Second))
	if gate.State(gateKeyNormal) != gateNormal {
		t.Fatal("兜底上限从第一张票的认领起算")
	}
	if event := harness.lastEvent(); event.kind != gateReleased || event.failed != 0 || !event.levelKept {
		t.Fatalf("没有失败时兜底上限解除、保留级别：%+v", event)
	}
}

// TestProbeGateMultiDeferredFailure 其余票仍在途时失败只记下（不再发新票）：之后有票成功（Succeeded 或 ProbeAccepted）即解除、级别不变；
// 都失败时最后一张失败才翻倍；最后一张没有证据、或到兜底上限时已有失败也翻倍
func TestProbeGateMultiDeferredFailure(t *testing.T) {
	setup := func(t *testing.T) (*gateHarness, []*gateTicket) {
		harness := newGateHarness(t)
		harness.setParams(func(params *gateParams) { params.maxProbes = 3 })
		harness.gate.Trip(gateKeyNormal, 0)
		tickets := []*gateTicket{harness.claim(gateKeyNormal)}
		for range 2 {
			tickets = append(tickets, harness.gate.AdmitAny([]gateKey{gateKeyNormal}).ticket)
		}
		harness.takeEvents()
		return harness, tickets
	}
	t.Run("之后成功", func(t *testing.T) {
		harness, tickets := setup(t)
		gate := harness.gate
		if until, ok := gate.ProbeFailed(tickets[0]); !ok || !until.IsZero() || gate.State(gateKeyNormal) != gateProbing {
			t.Fatalf("其余票在途时失败应只记下：%v %v", until, ok)
		}
		if decision := gate.AdmitAny([]gateKey{gateKeyNormal}); decision.pass {
			t.Fatal("已有失败后不再发新票")
		}
		deadline := harness.clock.Now().Add(30 * time.Second)
		if level, at, ok := gate.ProbeAccepted(tickets[1], "试探提前判定成功", nil); !ok || level != 0 || !at.Equal(deadline) {
			t.Fatalf("提前成功应解除并交回级别与兜底时刻：%d %v %v", level, at, ok)
		}
		if event := harness.lastEvent(); event.kind != gateReleased || event.level != 0 || event.failed != 1 || event.probes != 3 {
			t.Fatalf("解除应保留级别 0、记下 1 次失败：%+v", event)
		}
		if _, _, ok := gate.ProbeAccepted(tickets[2], "旧票", nil); ok || gate.ProbeInconclusive(tickets[2], "旧票") {
			t.Fatal("解除之后的旧票不应再认")
		}
	})
	t.Run("都失败", func(t *testing.T) {
		harness, tickets := setup(t)
		gate := harness.gate
		gate.ProbeFailed(tickets[0])
		gate.ProbeFailed(tickets[1])
		now := harness.clock.Now()
		if until, ok := gate.ProbeFailed(tickets[2]); !ok || !until.Equal(now.Add(30*time.Second)) {
			t.Fatalf("最后一张失败应翻倍：%v %v", until, ok)
		}
		if event := harness.lastEvent(); event.kind != gateProbeFailed || event.level != 1 || event.failed != 3 {
			t.Fatalf("翻倍事件：%+v", event)
		}
	})
	t.Run("最后一张没有证据", func(t *testing.T) {
		harness, tickets := setup(t)
		gate := harness.gate
		gate.ProbeFailed(tickets[0])
		gate.ProbeInconclusive(tickets[1], "请求已取消")
		gate.ProbeInconclusive(tickets[2], "请求已取消")
		if event := harness.lastEvent(); event.kind != gateProbeFailed || event.level != 1 {
			t.Fatalf("已有失败、其余都没有证据应翻倍：%+v", event)
		}
	})
	t.Run("兜底上限", func(t *testing.T) {
		harness, tickets := setup(t)
		gate := harness.gate
		gate.ProbeFailed(tickets[0])
		harness.clock.Advance(30 * time.Second)
		if next := gate.Sweep(); gate.State(gateKeyNormal) != gatePaused || next.IsZero() {
			t.Fatalf("已有失败时到兜底上限应翻倍（暂停中），下一次处理 %v", next)
		}
		if event := harness.lastEvent(); event.kind != gateProbeFailed || event.level != 1 {
			t.Fatalf("兜底上限翻倍：%+v", event)
		}
		if _, ok := gate.ProbeFailed(tickets[1]); ok {
			t.Fatal("翻倍后其余票作废")
		}
	})
}

// TestProbeGateAcceptedStale ProbeAccepted 只认仍在途的票：旧一段的票、解除后再次成立的新一段都不动
func TestProbeGateAcceptedStale(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	gate.Trip(gateKeyNormal, 0)
	ticket := harness.claim(gateKeyNormal)
	gate.Succeeded(gateKeyNormal, "进行中的请求成功")
	gate.Trip(gateKeyNormal, 0)
	if _, _, ok := gate.ProbeAccepted(ticket, "试探提前判定成功", nil); ok || gate.State(gateKeyNormal) != gatePaused {
		t.Fatal("上一段的票不应解除新的一段")
	}
	if _, _, ok := gate.ProbeAccepted(nil, "nil", nil); ok {
		t.Fatal("nil 票")
	}
}

// TestProbeGateEscalate 撤回提前成功：键正常时按给定级别进入新的一段；刹车中级别更低时升上去（在途的票作废）；已不低于时不变；闸门关闭时不变
func TestProbeGateEscalate(t *testing.T) {
	harness := newGateHarness(t)
	gate := harness.gate
	if result := gate.Escalate(gateKeyNormal, 1, "撤回", nil); result != gateEscalateTripped || gate.State(gateKeyNormal) != gatePaused {
		t.Fatalf("正常时应进入新的一段：%d", result)
	}
	if event := harness.lastEvent(); event.kind != gateTripped || event.level != 1 || event.why != "撤回" ||
		!event.until.Equal(harness.clock.Now().Add(30*time.Second)) {
		t.Fatalf("成立事件：%+v", event)
	}
	if result := gate.Escalate(gateKeyNormal, 1, "撤回", nil); result != gateEscalateAlready {
		t.Fatalf("已在级别 1：%d", result)
	}
	gate.Succeeded(gateKeyNormal, "进行中的请求成功")
	gate.Trip(gateKeyNormal, 0)
	harness.clock.Advance(15 * time.Second)
	ticket := harness.claim(gateKeyNormal)
	if result := gate.Escalate(gateKeyNormal, 2, "撤回", nil); result != gateEscalateRaised {
		t.Fatalf("级别更低时应升上去：%d", result)
	}
	if event := harness.lastEvent(); event.kind != gateProbeFailed || event.level != 2 || event.why != "撤回" ||
		!event.until.Equal(harness.clock.Now().Add(60*time.Second)) {
		t.Fatalf("升级事件：%+v", event)
	}
	if _, ok := gate.ProbeFailed(ticket); ok {
		t.Fatal("升级后在途的票应作废")
	}
	if result := gate.Escalate(gateKeyNormal, 9, "撤回", nil); result != gateEscalateRaised || harness.lastEvent().level != defaultGateTestParams().maxLevel {
		t.Fatalf("级别不超过 maxLevel：%d %+v", result, harness.lastEvent())
	}
	harness.setParams(func(params *gateParams) { params.base = 0 })
	gate.ClearAll("设置关闭")
	if result := gate.Escalate(gateKeyNormal, 1, "撤回", nil); result != gateEscalateOff || gate.State(gateKeyNormal) != gateNormal {
		t.Fatalf("闸门关闭时不变：%d", result)
	}
}
