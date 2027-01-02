package app

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 试探提前判定成功（overloadRun.acceptGrace）与多张试探票的请求路径（假时钟，heldTransport：先回 HTTP 200，再按脚本写响应体）

// acceptEnv 建立环境并让普通分区的键刹车、暂停到期（OVERLOAD_PAUSE=5s，兜底上限 30s，提前判定 5s）
func acceptEnv(t *testing.T, transport *heldTransport) (*overloadEnv, gateKey) {
	t.Helper()
	env := heldEnv(t, transport, 1, 5*time.Second, switchTestIDs(6)...)
	env.guard.params.probeHardCap = defaultOverloadParams().probeHardCap
	key := overloadKeyOf(aistudio.PoolScopeNormal)
	env.guard.gate.Trip(key, 0)
	time.Sleep(6 * time.Second)
	synctest.Wait()
	return env, key
}

// 上游接下（200）后 20s 才出正文：5s 时按试探成功解除（流式与非流式相同），其他请求照常放行；之后的首个事件照常记成功、不再写解除
func TestOverloadProbeAcceptedEarly(t *testing.T) {
	for _, stream := range []bool{true, false} {
		t.Run(map[bool]string{true: "流式", false: "非流式"}[stream], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &heldTransport{script: func(int) []heldStep {
					return []heldStep{{20 * time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
				}}
				env, key := acceptEnv(t, transport)
				done := make(chan overloadResponse, 1)
				go func() { done <- env.chat(t, stream) }()
				time.Sleep(4 * time.Second)
				synctest.Wait()
				before := env.guard.gate.State(key)
				time.Sleep(2 * time.Second)
				synctest.Wait()
				after := env.guard.gate.State(key)
				released := overloadLogged(env.service, "模型过载暂停解除", "原因=试探提前判定成功（上游已接下，5s 内没有报过载）")
				response := <-done
				if before != gateProbing || after != gateNormal || released != 1 || response.status != http.StatusOK {
					t.Fatalf("4s 状态 %d、6s 状态 %d、解除 %d 行，status=%d", before, after, released, response.status)
				}
				if lines := overloadLogged(env.service, "模型过载暂停解除"); lines != 1 {
					t.Fatalf("首个事件不应再写解除：%d 行", lines)
				}
				if lines := overloadLogged(env.service, "提前判定有误"); lines != 0 {
					t.Fatalf("没有过载不应写误判：%d", lines)
				}
				// 这次发送只记一个成功样本（提前判定时记，首个事件不再记）
				env.guard.mu.Lock()
				successes := 0
				if k := env.guard.keys[key]; k != nil {
					for _, slot := range k.ends {
						successes += slot.successes
					}
				}
				env.guard.mu.Unlock()
				if successes != 1 {
					t.Fatalf("一次发送只应记一个成功样本：%d", successes)
				}
			})
		})
	}
}

// 上游接下后 3s 流尾码 14（没有正文）：在提前判定之前，按试探失败翻倍，不提前判定；换号成功按“试探请求换号后成功”解除
func TestOverloadProbeTrailerBeforeGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index == 1 {
				return []heldStep{{3 * time.Second, "[[]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		env, _ := acceptEnv(t, transport)
		response := env.chat(t, true)
		if response.status != http.StatusOK || overloadLogged(env.service, "模型过载试探失败，暂停延长") != 1 ||
			overloadLogged(env.service, "原因=试探请求换号后成功") != 1 || overloadLogged(env.service, "试探提前判定成功") != 0 {
			t.Fatalf("status=%d 失败 %d 换号成功 %d 提前判定 %d", response.status, overloadLogged(env.service, "模型过载试探失败，暂停延长"),
				overloadLogged(env.service, "原因=试探请求换号后成功"), overloadLogged(env.service, "试探提前判定成功"))
		}
	})
}

// 上游接下后 8s 流尾码 14（没有正文）：5s 时已提前判定成功（解除），8s 的过载撤回：按解除时的级别 +1 重新暂停（与试探失败翻倍相同），
// 写一行误判（接下后 8s、处理）；过载照常计入窗口；之后再换的账号成功按“试探请求换号后成功”解除，级别保留
func TestOverloadProbeMisjudged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index == 1 {
				return []heldStep{{8 * time.Second, "[[]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		env, key := acceptEnv(t, transport)
		response := env.chat(t, true)
		misjudged := overloadLogged(env.service, "模型过载试探提前判定有误 | 分区=普通 | 模型="+testRuntimeModel+" | 接下后=8s | 处理=重新暂停（级别 1）")
		tripped := overloadLogged(env.service, "模型过载，暂停新请求", "试探提前判定有误（上游接下后 8s 报过载）", "级别=1")
		retried := overloadLogged(env.service, "原因=试探请求换号后成功", "级别=1")
		if response.status != http.StatusOK || overloadLogged(env.service, "原因=试探提前判定成功") != 1 || misjudged != 1 || tripped != 1 ||
			retried != 1 || overloadLogged(env.service, "模型过载试探失败") != 0 || env.guard.gate.State(key) != gateNormal {
			t.Fatalf("status=%d 提前判定 %d 误判 %d 重新暂停 %d 换号成功 %d 失败 %d", response.status,
				overloadLogged(env.service, "原因=试探提前判定成功"), misjudged, tripped, retried, overloadLogged(env.service, "模型过载试探失败"))
		}
		if level, _, ok := env.guard.gate.LastRelease(key); !ok || level != 1 {
			t.Fatalf("撤回后的级别应为 1：%d %v", level, ok)
		}
		env.guard.mu.Lock()
		overloads := 0
		if k := env.guard.keys[key]; k != nil {
			for _, slot := range k.ends {
				overloads += slot.overloads
			}
		}
		env.guard.mu.Unlock()
		if overloads != 1 {
			t.Fatalf("误判的过载应照常计入窗口：%d", overloads)
		}
		// 账本：接下之后才失败的尝试记 header_ms，接下到失败约 8s
		if attempts := env.last(t, 1).Attempts; len(attempts) != 1 || attempts[0].HeaderMS <= 0 || attempts[0].DurationMS-attempts[0].HeaderMS < 7900 {
			t.Fatalf("尝试记录=%+v", attempts)
		}
	})
}

// 响应头就是 503 的尝试不记 header_ms（没有接下）
func TestOverloadAttemptHeaderMSHeader503(t *testing.T) {
	transport := &overloadTransport{}
	env := newOverloadEnv(t, transport, defaultOverloadParams(), 1, 0, switchTestIDs(3)...)
	if response := env.chat(t, true); response.status != http.StatusServiceUnavailable {
		t.Fatalf("status=%d", response.status)
	}
	attempts := env.last(t, 1).Attempts
	if len(attempts) == 0 {
		t.Fatal("应有失败的尝试")
	}
	for _, attempt := range attempts {
		if attempt.HeaderMS != 0 {
			t.Fatalf("响应头 503 不应记 header_ms：%+v", attempts)
		}
	}
}

// 票已作废（别的请求成功已解除）时到时不记任何东西：不解除、不记样本、不算出结论（max-gain 原型先记样本再认票的反例）
func TestOverloadAcceptStaleTicket(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	guard := harness.guard
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	guard.gate.Trip(key, 0)
	harness.clock.Advance(15 * time.Second)
	probe := guard.admit(pro, overloadTestModel, "req-probe", false)
	grace := probe.acceptGrace(pro, "ov-001@example.com", harness.clock.Now(), true)
	guard.observeSuccess(pro, overloadTestModel, "ov-002@example.com", "req-other", harness.clock.Now(), overloadOriginInflight)
	harness.clock.Advance(grace.wait)
	grace.fire()
	guard.mu.Lock()
	successes := 0
	for _, slot := range guard.keys[key].ends {
		successes += slot.successes
	}
	accepted := guard.keys[key].accepted
	guard.mu.Unlock()
	if successes != 1 || accepted != 0 || probe.acceptOpen || probe.ticketResolved {
		t.Fatalf("旧票到时不应记样本（%d）、撤回记录（%d）或出结论（%v %v）", successes, accepted, probe.acceptOpen, probe.ticketResolved)
	}
}

// 3 个试探同时在途：第 4 个请求被拒绝；一个 1s 流尾码 14（只记下、不翻倍，换号再试），另两个 20s 才出正文：5s 时按提前判定解除，
// 解除行写明最后一轮 1 次过载，没有翻倍
func TestOverloadMultiProbeAccepted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index == 1 {
				return []heldStep{{time.Second, "[[]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{20 * time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		env, key := acceptEnv(t, transport)
		results := make(chan overloadResponse, 3)
		for range 3 {
			go func() { results <- env.chat(t, true) }()
		}
		time.Sleep(500 * time.Millisecond)
		synctest.Wait()
		rejected := env.chat(t, true)
		if rejected.status != http.StatusServiceUnavailable || rejected.reason() != api.LimitReasonOverloadPause {
			t.Fatalf("第 4 个请求应被拒绝：status=%d reason=%q", rejected.status, rejected.reason())
		}
		time.Sleep(6 * time.Second)
		synctest.Wait()
		state := env.guard.gate.State(key)
		for range 3 {
			if response := <-results; response.status != http.StatusOK {
				t.Fatalf("试探 status=%d", response.status)
			}
		}
		if state != gateNormal || overloadLogged(env.service, "原因=试探提前判定成功", "试探=3 次（最后一轮 1 次过载）") != 1 ||
			overloadLogged(env.service, "模型过载试探失败") != 0 || overloadLogged(env.service, "模型过载暂停解除") != 1 {
			t.Fatalf("状态 %d；解除 %d 行；失败 %d 行", state, overloadLogged(env.service, "模型过载暂停解除"), overloadLogged(env.service, "模型过载试探失败"))
		}
	})
}

// 非流式试探：5s 提前判定成功之后 7s 出正文（扣住，按收到首个上游事件记成功）、47s 输出中途码 14（丢弃）：中途过载不是误判（旧规则同样按成功）
func TestOverloadProbeAcceptedThenHeldDiscard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index == 1 {
				return []heldStep{{7 * time.Second, "[[" + heldFirstFrame}, {40 * time.Second, "]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		env, _ := acceptEnv(t, transport)
		response := env.chat(t, false)
		if response.status != http.StatusOK || overloadLogged(env.service, "原因=试探提前判定成功") != 1 ||
			overloadLogged(env.service, "提前判定有误") != 0 || overloadLogged(env.service, "模型过载试探失败") != 0 {
			t.Fatalf("status=%d 提前判定 %d 误判 %d", response.status, overloadLogged(env.service, "原因=试探提前判定成功"),
				overloadLogged(env.service, "提前判定有误"))
		}
	})
}

// acceptGrace 只在试探、票还没有结论、租约在票所属分区、这次尝试已同步发出时计时
func TestOverloadAcceptGraceScope(t *testing.T) {
	harness := newOverloadHarness(t, defaultOverloadParams(), 1, 15*time.Second)
	guard := harness.guard
	pro := aistudio.PoolScopePro
	started := harness.clock.Now()
	var nilRun *overloadRun
	if nilRun.acceptGrace(pro, "a", started, true).wait != 0 {
		t.Fatal("nil")
	}
	if run := guard.admit(pro, overloadTestModel, "req-normal", false); run.acceptGrace(pro, "a", started, true).wait != 0 {
		t.Fatal("不是试探不计时")
	}
	guard.gate.Trip(overloadTestKey(pro), 0)
	harness.clock.Advance(15 * time.Second)
	probe := guard.admit(pro, overloadTestModel, "req-probe", false)
	if probe.acceptGrace(pro, "a", started, false).wait != 0 || probe.acceptGrace(aistudio.PoolScopeUltra, "a", started, true).wait != 0 {
		t.Fatal("没有同步发出、或租约在别的分区不计时")
	}
	grace := probe.acceptGrace(pro, "a", started, true)
	if grace.wait != 5*time.Second || grace.fire == nil {
		t.Fatalf("试探应计时 5s：%+v", grace)
	}
	grace.fire()
	grace.fire()
	if harness.state(pro) != overloadNormal || len(logsContaining(harness.takeLogs(), "原因=试探提前判定成功（上游已接下，5s 内没有报过载）")) != 1 {
		t.Fatal("到时应解除一次")
	}
	if probe.acceptGrace(pro, "a", started, true).wait != 0 {
		t.Fatal("已出结论不再计时")
	}
}

// acceptProbe 让 Pro 分区的键在 level 级刹车、暂停到期，admit 一个试探并按提前判定成功解除（5s）
func acceptProbe(t *testing.T, harness *overloadTestHarness, level int) *overloadRun {
	t.Helper()
	guard := harness.guard
	pro := aistudio.PoolScopePro
	guard.gate.Trip(overloadTestKey(pro), level)
	harness.clock.Advance(guard.gateParams().base << level)
	probe := guard.admit(pro, overloadTestModel, "req-probe", false)
	grace := probe.acceptGrace(pro, "ov-001@example.com", harness.clock.Now(), true)
	harness.clock.Advance(grace.wait)
	grace.fire()
	if !probe.acceptOpen || harness.state(pro) != overloadNormal {
		t.Fatal("应提前判定成功")
	}
	harness.takeLogs()
	return probe
}

// 撤回：提前判定成功之后那次发送在首个事件之前过载——按解除时的级别 +1；窗口已按沿用的级别再次成立时升上去；之后已有真实的成功、
// 已过兜底时刻、请求已结束或不是过载时不处理；收到首个事件（确认）之后不再撤回，也不再记样本
func TestOverloadAcceptRetract(t *testing.T) {
	pro := aistudio.PoolScopePro
	key := overloadTestKey(pro)
	params := defaultOverloadParams()
	params.logInterval = time.Millisecond
	t.Run("重新暂停", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		probe := acceptProbe(t, harness, 1)
		harness.clock.Advance(3 * time.Second)
		probe.acceptEnd(true)
		if state := harness.guard.gate.State(key); state != gatePaused || !probe.probeFailed || probe.acceptOpen {
			t.Fatalf("应重新暂停：%d %v", state, probe.probeFailed)
		}
		logs := harness.takeLogs()
		if len(logsContaining(logs, "模型过载试探提前判定有误 | 分区=Pro | 模型="+overloadTestModel+" | 接下后=8s | 处理=重新暂停（级别 2）")) != 1 ||
			len(logsContaining(logs, "试探提前判定有误（上游接下后 8s 报过载） | 级别=2（暂停 1m0s")) != 1 {
			t.Fatalf("日志=%q", logs)
		}
	})
	t.Run("窗口已再次成立", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		probe := acceptProbe(t, harness, 0)
		harness.clock.Advance(time.Second)
		harness.guard.gate.Trip(key, 0)
		harness.clock.Advance(time.Second)
		probe.acceptEnd(true)
		logs := harness.takeLogs()
		if len(logsContaining(logs, "处理=暂停升到级别 1")) != 1 || len(logsContaining(logs, "模型过载试探失败，暂停延长")) != 1 ||
			len(logsContaining(logs, "原因=试探提前判定有误")) != 1 {
			t.Fatalf("应升到级别 1：%q", logs)
		}
	})
	t.Run("之后已有成功", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		probe := acceptProbe(t, harness, 0)
		harness.guard.observeSuccess(pro, overloadTestModel, "ov-002@example.com", "req-other", harness.clock.Now(), overloadOriginInflight)
		probe.acceptEnd(true)
		if harness.guard.gate.State(key) != gateNormal || probe.probeFailed ||
			len(logsContaining(harness.takeLogs(), "处理=不处理（之后已有请求成功）")) != 1 {
			t.Fatal("之后已有真实的成功时不撤回")
		}
	})
	t.Run("已过兜底时刻", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		probe := acceptProbe(t, harness, 0)
		harness.clock.Advance(harness.guard.params.probeHardCap)
		probe.acceptEnd(true)
		if harness.guard.gate.State(key) != gateNormal || len(logsContaining(harness.takeLogs(), "处理=不处理（已过兜底时刻）")) != 1 {
			t.Fatal("过了兜底时刻不撤回")
		}
	})
	t.Run("以别的错误结束", func(t *testing.T) {
		// 那次发送以不计入判定的错误结束（不是过载、或请求已结束）：这时不撤回，留给本请求之后在票所属分区的第一个过载
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		probe := acceptProbe(t, harness, 0)
		probe.acceptEnd(false)
		probe.acceptEnd(true)
		if harness.guard.gate.State(key) != gateNormal || !probe.acceptCarry || len(logsContaining(harness.takeLogs(), "提前判定有误")) != 0 {
			t.Fatal("以别的错误结束时不撤回")
		}
		probe.overloaded(aistudio.PoolScopeUltra, "ov-009@example.com", harness.clock.Now(), overloadRPC())
		if !probe.acceptCarry || harness.guard.gate.State(key) != gateNormal {
			t.Fatal("别的分区的过载不撤回")
		}
		probe.overloaded(pro, "ov-002@example.com", harness.clock.Now(), overloadRPC())
		if harness.guard.gate.State(key) != gatePaused || probe.acceptCarry || !probe.probeFailed ||
			len(logsContaining(harness.takeLogs(), "处理=重新暂停（级别 1）")) != 1 {
			t.Fatal("之后在票所属分区的第一个过载应撤回")
		}
	})
	t.Run("确认", func(t *testing.T) {
		harness := newOverloadHarness(t, params, 1, 15*time.Second)
		probe := acceptProbe(t, harness, 0)
		harness.guard.gate.Trip(key, 0)
		probe.succeeded(pro, "ov-001@example.com", harness.clock.Now())
		if harness.guard.gate.State(key) != gateNormal || probe.acceptOpen {
			t.Fatal("确认应解除期间再次成立的暂停")
		}
		if logs := harness.takeLogs(); len(logsContaining(logs, "原因=试探成功")) != 1 {
			t.Fatalf("确认的解除原因：%q", logs)
		}
		harness.guard.mu.Lock()
		successes := 0
		for _, slot := range harness.guard.keys[key].ends {
			successes += slot.successes
		}
		accepted := harness.guard.keys[key].accepted
		harness.guard.mu.Unlock()
		if successes != 1 || accepted != 0 {
			t.Fatalf("确认不再记样本（%d）、清掉撤回记录（%d）", successes, accepted)
		}
	})
}

// firstGenerateEvent 的等待：到时调用一次；首个事件（含错误事件）先到时不调用
func TestFirstGenerateEventGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fired := 0
		source := make(chan aistudio.Event, 1)
		go func() {
			time.Sleep(7 * time.Second)
			source <- aistudio.Event{Kind: aistudio.EventText, Text: "hi"}
		}()
		if _, err := firstGenerateEvent(t.Context(), source, nil, nil, nil, firstEventGrace{wait: 5 * time.Second, fire: func() { fired++ }}); err != nil || fired != 1 {
			t.Fatalf("err=%v fired=%d", err, fired)
		}
		errored := make(chan aistudio.Event, 1)
		errored <- aistudio.Event{Kind: aistudio.EventError, Err: overloadRPC()}
		close(errored)
		fired = 0
		if _, err := firstGenerateEvent(t.Context(), errored, nil, nil, nil, firstEventGrace{wait: 5 * time.Second, fire: func() { fired++ }}); err == nil || fired != 0 {
			t.Fatalf("错误事件先到：err=%v fired=%d", err, fired)
		}
	})
}

// 到时与上游事件同时就绪：事件优先（流尾的过载不被当成提前判定成功）。真实时钟：1ns 的计时在进入 select 时已到，不修时各有一半概率先取到计时
func TestFirstGenerateEventReadyEventBeatsGrace(t *testing.T) {
	for index := range 64 {
		fired := 0
		source := make(chan aistudio.Event, 1)
		source <- aistudio.Event{Kind: aistudio.EventError, Err: overloadRPC()}
		close(source)
		_, err := firstGenerateEvent(t.Context(), source, nil, nil, nil, firstEventGrace{wait: time.Nanosecond, fire: func() { fired++ }})
		if !aistudio.ModelOverloadFailure(err) || fired != 0 {
			t.Fatalf("第 %d 次：err=%v fired=%d", index, err, fired)
		}
	}
}
