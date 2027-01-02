package app

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 试探提前判定成功之后那次尝试怎样结束（按上游已响应的错误确认、以别的错误结束留给之后的尝试、之后换号过载时撤回）、提前判定样本的开始桶
// 与账本 header_ms 的请求路径：真实的 generateForModel、生成服务与公开 API，上游为 heldTransport（假时钟，先回 HTTP 200 再按脚本写响应体）。
// 客户端取消与流尾码 14 同时到时不撤回（计入过载的条件含请求仍在进行）这里没有测：同一时刻两者的先后不定，过载先走到计入处时照规则就该撤回，
// 结果区分不了

// runtimeQuotaTrailer 为流尾的额度 429（不是过载：这个账号冷却，换号再试）
const runtimeQuotaTrailer = `[8,"Resource has been exhausted (e.g. check quota)."]`

// runtimeToolRequired 为 tool_choice 要求必须调用 lookup 的流式 Chat Completions 请求
const runtimeToolRequired = `{"model":"` + testRuntimeModel + `","stream":true,"messages":[{"role":"user","content":"hi"}],` +
	`"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}],"tool_choice":"required"}`

// slowHeaderTransport 为先等 header(发送序号) 才回 HTTP 200 的 heldTransport（排队、WAA 让响应头来得晚）；响应体照 held 的脚本写
type slowHeaderTransport struct {
	held   *heldTransport
	header func(index int) time.Duration
}

func (transport *slowHeaderTransport) DoProtected(ctx context.Context, request aistudio.GenerateRequest, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
	transport.held.mu.Lock()
	index := len(transport.held.sends) + 1
	transport.held.mu.Unlock()
	if delay := transport.header(index); delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return transport.held.DoProtected(ctx, request, rpc)
}

// runtimeService 同 heldEnvWith，上游为任意受保护传输（6 个 Free 账号，OVERLOAD_RETRY=1、OVERLOAD_PAUSE=5s，兜底上限 30s，提前判定 5s）
func runtimeService(t *testing.T, protected aistudio.ProtectedTransport, row []any) *overloadEnv {
	t.Helper()
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: protected})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, row)))
	if err != nil {
		t.Fatal(err)
	}
	accounts := switchTestIDs(6)
	for _, accountID := range accounts {
		client.PrimeAccountCatalog(accountID, aistudio.BenefitTierFree, catalog)
	}
	service, pool := runningGenerateService(t, nil, context.Background(), 15*time.Minute, accounts...)
	pooled, err := aistudio.NewPooledService(pool, client)
	if err != nil {
		t.Fatal(err)
	}
	service.service = pooled
	service.egress = newEgressGuard(pool, service.requests)
	guard := service.overloadGuard()
	guard.params = overloadIntegrationParams()
	guard.params.probeHardCap = defaultOverloadParams().probeHardCap
	service.setOverloadSettings(1, 5*time.Second)
	env := &overloadEnv{service: service, pool: pool, guard: guard}
	env.serve(t, true)
	return env
}

// runtimeBrake 让普通分区的键在 level 级刹车（暂停 5s·2^level）并等到暂停到期，返回键
func runtimeBrake(t *testing.T, env *overloadEnv, level int) gateKey {
	t.Helper()
	key := overloadKeyOf(aistudio.PoolScopeNormal)
	env.guard.gate.Trip(key, level)
	time.Sleep(5*time.Second<<level + time.Second)
	synctest.Wait()
	if state := env.guard.gate.State(key); state != gateExpired {
		t.Fatalf("暂停应已到期：%d", state)
	}
	return key
}

// runtimeSamples 返回键最近的样本里成功与过载的个数（样本环为 minSamples=5 个，本文件的场景都不超过）
func runtimeSamples(env *overloadEnv, key gateKey) (successes int, overloads int) {
	env.guard.mu.Lock()
	defer env.guard.mu.Unlock()
	k := env.guard.keys[key]
	if k == nil {
		return 0, 0
	}
	for index := range k.recentCount {
		if k.recent[index].overload {
			overloads++
		} else {
			successes++
		}
	}
	return successes, overloads
}

// runtimeLogIndex 返回管理日志里第一行同时包含全部片段的位置（没有时为 -1）
func runtimeLogIndex(service *trackedService, fragments ...string) int {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	for index, entry := range service.requests.logs {
		matched := true
		for _, fragment := range fragments {
			matched = matched && strings.Contains(entry.Message, fragment)
		}
		if matched {
			return index
		}
	}
	return -1
}

// runtimeLevel 返回键最近一次解除时的级别（没有时为 -1）
func runtimeLevel(env *overloadEnv, key gateKey) int {
	level, _, ok := env.guard.gate.LastRelease(key)
	if !ok {
		return -1
	}
	return level
}

// full- 失败方式 error 的试探（级别 1）：上游接下后 5s 提前判定成功；6s 时窗口再次成立（级别 1）；8s 时已有可见正文、流尾码 14，生成服务
// 救不回，首个事件就是包着码 14 的 *AntiTruncationFailedError（按上游已响应处理）：确认提前判定，解除原因为“试探成功”（不是“进行中的请求
// 成功”），不撤回、不记第二个样本、不按“试探请求换号后成功”再解除，级别仍为 1（旧规则同样按试探成功）；账本里这次尝试不带 header_ms（已有上游
// 输出，不是首个事件之前的失败）
func TestOverloadProbeAcceptedFullFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(int) []heldStep {
			return []heldStep{{8 * time.Second, "[[" + longTextOnlyFrame("第一轮写到一半，") + "]," + heldTrailer14 + "]"}}
		}}
		env := runtimeService(t, transport, catalogTestRow(testRuntimeModel, 0.7))
		env.service.replaceModelSnapshot([]aistudio.Model{{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"},
			Capabilities: map[string]bool{"chat_model": true}}})
		settings := defaultAntiTruncationSettings
		settings.failureError = true
		env.service.setAntiTruncation(settings)
		key := runtimeBrake(t, env, 1)
		done := make(chan overloadResponse, 1)
		go func() {
			done <- env.post(t, "/v1/chat/completions", `{"model":"full-`+testRuntimeModel+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
		}()
		time.Sleep(6 * time.Second)
		synctest.Wait()
		if state := env.guard.gate.State(key); state != gateNormal || overloadLogged(env.service, "原因=试探提前判定成功") != 1 {
			t.Fatalf("5s 时应已提前判定成功：状态 %d、提前判定 %d 行", state, overloadLogged(env.service, "原因=试探提前判定成功"))
		}
		env.guard.gate.Trip(key, 1)
		response := <-done
		if response.status != http.StatusBadGateway || len(transport.snapshot()) != 1 ||
			overloadLogged(env.service, "第 1 轮输出中断，按配置返回错误", "协议错误码 14") != 1 {
			t.Fatalf("应为救不回的 502（首个事件包着码 14）：status=%d 上游 %d 次 body=%s", response.status, len(transport.snapshot()), response.body)
		}
		if overloadLogged(env.service, "原因=试探提前判定成功") != 1 || overloadLogged(env.service, "模型过载暂停解除", "原因=试探成功 |") != 1 ||
			overloadLogged(env.service, "模型过载暂停解除") != 2 || overloadLogged(env.service, "原因=进行中的请求成功") != 0 ||
			overloadLogged(env.service, "提前判定有误") != 0 || overloadLogged(env.service, "提前判定成功的试探") != 0 ||
			overloadLogged(env.service, "原因=试探请求换号后成功") != 0 {
			t.Fatalf("提前判定 %d 行、试探成功 %d 行、解除 %d 行、进行中的请求成功 %d 行、误判 %d 行、换号成功 %d 行",
				overloadLogged(env.service, "原因=试探提前判定成功"), overloadLogged(env.service, "模型过载暂停解除", "原因=试探成功 |"),
				overloadLogged(env.service, "模型过载暂停解除"), overloadLogged(env.service, "原因=进行中的请求成功"),
				overloadLogged(env.service, "提前判定有误"), overloadLogged(env.service, "原因=试探请求换号后成功"))
		}
		successes, overloads := runtimeSamples(env, key)
		if state := env.guard.gate.State(key); state != gateNormal || runtimeLevel(env, key) != 1 || successes != 1 || overloads != 0 {
			t.Fatalf("状态 %d、级别 %d、样本 成功 %d 过载 %d：应为正常、级别 1、只有提前判定的一个成功", state, runtimeLevel(env, key), successes, overloads)
		}
		if attempts := env.last(t, 1).Attempts; len(attempts) != 1 || !strings.Contains(attempts[0].Error, "抗截断未能补全回复") ||
			!strings.Contains(attempts[0].Error, "协议错误码 14") || attempts[0].HeaderMS != 0 {
			t.Fatalf("救不回的尝试应记一次、不带 header_ms：%+v", attempts)
		}
	})
}

// 必须调用工具的试探（级别 1）：上游每次 8s 才出正文（工具约束扣住），5s 时提前判定成功；10s 时窗口再次成立（级别 1）；同账号重新生成一次后
// 首个事件就是工具约束违约（按上游已响应处理）：确认提前判定，解除原因为“试探成功”，不撤回、不记第二个样本；账本里以违约结束的那次尝试
// （同账号的两次生成在生成服务里，只记一次）不带 header_ms
func TestOverloadProbeAcceptedToolContract(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(int) []heldStep {
			return []heldStep{{8 * time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		row := catalogTestRow(testRuntimeModel, 0.7)
		row[64] = []int{1, 10, 25}
		env := runtimeService(t, transport, row)
		key := runtimeBrake(t, env, 1)
		done := make(chan overloadResponse, 1)
		go func() { done <- env.post(t, "/v1/chat/completions", runtimeToolRequired) }()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if state := env.guard.gate.State(key); state != gateNormal {
			t.Fatalf("5s 时应已提前判定成功：%d", state)
		}
		env.guard.gate.Trip(key, 1)
		response := <-done
		sends := transport.snapshot()
		if response.status != http.StatusBadGateway || !strings.Contains(response.body, "did not call the required function lookup") ||
			len(sends) != 2 || sends[0].account != sends[1].account {
			t.Fatalf("应同账号重新生成一次后以工具约束违约结束：status=%d body=%s 上游=%+v", response.status, response.body, sends)
		}
		if overloadLogged(env.service, "原因=试探提前判定成功") != 1 || overloadLogged(env.service, "模型过载暂停解除", "原因=试探成功 |") != 1 ||
			overloadLogged(env.service, "原因=进行中的请求成功") != 0 || overloadLogged(env.service, "提前判定有误") != 0 ||
			overloadLogged(env.service, "提前判定成功的试探") != 0 {
			t.Fatalf("提前判定 %d 行、试探成功 %d 行、进行中的请求成功 %d 行、误判 %d 行", overloadLogged(env.service, "原因=试探提前判定成功"),
				overloadLogged(env.service, "原因=试探成功 |"), overloadLogged(env.service, "原因=进行中的请求成功"), overloadLogged(env.service, "提前判定有误"))
		}
		successes, overloads := runtimeSamples(env, key)
		if state := env.guard.gate.State(key); state != gateNormal || runtimeLevel(env, key) != 1 || successes != 1 || overloads != 0 {
			t.Fatalf("状态 %d、级别 %d、样本 成功 %d 过载 %d：应为正常、级别 1、只有提前判定的一个成功", state, runtimeLevel(env, key), successes, overloads)
		}
		if attempts := env.last(t, 1).Attempts; len(attempts) != 1 || !strings.Contains(attempts[0].Error, "上游回复不满足工具约束") ||
			attempts[0].HeaderMS != 0 {
			t.Fatalf("以工具约束违约结束的尝试应记一次、不带 header_ms：%+v", attempts)
		}
	})
}

// 提前判定成功的那次尝试以别的错误结束：第 1 个账号的响应头 3s 才到（排队、WAA），接下后 5s（8s）提前判定成功，接下后 7s（10s）流尾额度 429、
// 没有首个事件：这时不撤回（闸门正常、不写误判）；换到的第 2 个账号 2s 流尾码 14（本请求在票所属分区的第一个过载）：按撤回处理，级别 0+1
// 重新暂停，时间线写“没有收到首个事件就结束，本请求随后又过载”（接下后从第 1 个账号的 HTTP 200 算起，9s；不从尝试开始算，那是 12s）；
// 第 3 个账号成功按“试探请求换号后成功”解除，级别 1 保留。账本里两次失败的尝试都在接下之后、首个事件之前失败，都带 header_ms（第 1 次 3000ms）
func TestOverloadProbeAcceptedCarriedRetract(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		held := &heldTransport{script: func(index int) []heldStep {
			switch index {
			case 1:
				return []heldStep{{7 * time.Second, "[[]," + runtimeQuotaTrailer + "]"}}
			case 2:
				return []heldStep{{2 * time.Second, "[[]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		transport := &slowHeaderTransport{held: held, header: func(index int) time.Duration {
			if index == 1 {
				return 3 * time.Second
			}
			return 0
		}}
		env := runtimeService(t, transport, catalogTestRow(testRuntimeModel, 0.7))
		key := runtimeBrake(t, env, 0)
		done := make(chan overloadResponse, 1)
		go func() { done <- env.chat(t, true) }()
		time.Sleep(7 * time.Second)
		synctest.Wait()
		if state := env.guard.gate.State(key); state != gateProbing || overloadLogged(env.service, "原因=试探提前判定成功") != 0 {
			t.Fatalf("接下后 4s（7s）还不应提前判定：状态 %d、提前判定 %d 行", state, overloadLogged(env.service, "原因=试探提前判定成功"))
		}
		time.Sleep(3*time.Second + 500*time.Millisecond)
		synctest.Wait()
		if state := env.guard.gate.State(key); state != gateNormal || overloadLogged(env.service, "原因=试探提前判定成功") != 1 ||
			overloadLogged(env.service, "提前判定有误") != 0 || overloadLogged(env.service, "模型过载，暂停新请求") != 1 || len(held.snapshot()) != 2 {
			t.Fatalf("以额度 429 结束时不应撤回：状态 %d、提前判定 %d 行、误判 %d 行、上游 %d 次", state,
				overloadLogged(env.service, "原因=试探提前判定成功"), overloadLogged(env.service, "提前判定有误"), len(held.snapshot()))
		}
		response := <-done
		sends := held.snapshot()
		if response.status != http.StatusOK || len(sends) != 3 || sends[0].account == sends[1].account || sends[1].account == sends[2].account ||
			sends[0].account == sends[2].account {
			t.Fatalf("应换到 3 个不同的账号：status=%d 上游=%+v", response.status, sends)
		}
		carried := overloadLogged(env.service, "提前判定成功的试探没有收到首个事件就结束，本请求随后又过载（上游接下后 9s）| 处理=重新暂停（级别 1）")
		misjudged := overloadLogged(env.service, "模型过载试探提前判定有误 | 分区=普通 | 模型="+testRuntimeModel+" | 接下后=9s | 处理=重新暂停（级别 1）")
		tripped := overloadLogged(env.service, "模型过载，暂停新请求", "试探提前判定有误（上游接下后 9s 报过载）", "级别=1")
		retried := overloadLogged(env.service, "模型过载暂停解除", "原因=试探请求换号后成功", "级别=1")
		if carried != 1 || misjudged != 1 || tripped != 1 || retried != 1 || overloadLogged(env.service, "提前判定成功的试探随后过载") != 0 ||
			overloadLogged(env.service, "模型过载试探失败") != 0 {
			t.Fatalf("时间线 %d 行、误判 %d 行、重新暂停 %d 行、换号成功 %d 行", carried, misjudged, tripped, retried)
		}
		successes, overloads := runtimeSamples(env, key)
		if state := env.guard.gate.State(key); state != gateNormal || runtimeLevel(env, key) != 1 || successes != 2 || overloads != 1 {
			t.Fatalf("状态 %d、级别 %d、样本 成功 %d 过载 %d", state, runtimeLevel(env, key), successes, overloads)
		}
		attempts := env.last(t, 1).Attempts
		if len(attempts) != 2 || attempts[0].Account != sends[0].account || !strings.Contains(attempts[0].Error, "exhausted") ||
			attempts[0].HeaderMS != 3000 || attempts[0].DurationMS != 10000 || !strings.Contains(attempts[1].Error, "协议错误码 14") ||
			attempts[1].HeaderMS <= 0 {
			t.Fatalf("两次失败的尝试都应带 header_ms（第 1 次 3000ms，共 10000ms）：%+v", attempts)
		}
	})
}

// 提前判定成功的那次尝试以别的错误结束（7s 流尾额度 429）之后再没有过载：不撤回；7.5s 时窗口再次成立（级别 1），换到的第 2 个账号 8s 成功：
// 这是这张票第一个真实的成功证据，按“试探成功”解除（与这张票没有提前判定时相同），记样本
func TestOverloadProbeAcceptedThenOtherError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index == 1 {
				return []heldStep{{7 * time.Second, "[[]," + runtimeQuotaTrailer + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		env := runtimeService(t, transport, catalogTestRow(testRuntimeModel, 0.7))
		key := runtimeBrake(t, env, 0)
		done := make(chan overloadResponse, 1)
		go func() { done <- env.chat(t, true) }()
		time.Sleep(7*time.Second + 500*time.Millisecond)
		synctest.Wait()
		if state := env.guard.gate.State(key); state != gateNormal || overloadLogged(env.service, "提前判定有误") != 0 {
			t.Fatalf("以额度 429 结束时不应撤回：状态 %d、误判 %d 行", state, overloadLogged(env.service, "提前判定有误"))
		}
		env.guard.gate.Trip(key, 1)
		response := <-done
		if sends := transport.snapshot(); response.status != http.StatusOK || len(sends) != 2 || sends[0].account == sends[1].account {
			t.Fatalf("status=%d 上游=%+v", response.status, sends)
		}
		if overloadLogged(env.service, "模型过载暂停解除", "原因=试探成功 |", "级别=1") != 1 || overloadLogged(env.service, "模型过载暂停解除") != 2 ||
			overloadLogged(env.service, "提前判定有误") != 0 || overloadLogged(env.service, "提前判定成功的试探") != 0 {
			t.Fatalf("试探成功 %d 行、解除 %d 行、误判 %d 行", overloadLogged(env.service, "原因=试探成功 |"),
				overloadLogged(env.service, "模型过载暂停解除"), overloadLogged(env.service, "提前判定有误"))
		}
		successes, overloads := runtimeSamples(env, key)
		if state := env.guard.gate.State(key); state != gateNormal || runtimeLevel(env, key) != 1 || successes != 2 || overloads != 0 {
			t.Fatalf("状态 %d、级别 %d、样本 成功 %d 过载 %d", state, runtimeLevel(env, key), successes, overloads)
		}
	})
}

// 响应头 12s 才到（排队、WAA）：5s 后提前判定成功，这次发送的成功样本按尝试开始的时刻分桶（与收到首个事件时记的样本相同），不按响应头的时刻
func TestOverloadProbeAcceptedSampleStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &slowHeaderTransport{held: &heldTransport{script: func(int) []heldStep {
			return []heldStep{{20 * time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}, header: func(index int) time.Duration {
			if index == 1 {
				return 12 * time.Second
			}
			return 0
		}}
		env := runtimeService(t, transport, catalogTestRow(testRuntimeModel, 0.7))
		key := runtimeBrake(t, env, 0)
		started := time.Now()
		response := env.chat(t, true)
		if response.status != http.StatusOK || overloadLogged(env.service, "原因=试探提前判定成功") != 1 {
			t.Fatalf("status=%d 提前判定 %d 行", response.status, overloadLogged(env.service, "原因=试探提前判定成功"))
		}
		// 开始桶环里有样本的桶（开始后第几个桶 → 成功、过载数）：只应有尝试开始的那一桶、一个成功
		want := overloadBucketIndex(started, env.guard.params.bucket)
		filled := make(map[int64][2]int)
		env.guard.mu.Lock()
		for _, slot := range env.guard.keys[key].starts {
			if slot.successes+slot.overloads > 0 {
				filled[slot.index-want] = [2]int{slot.successes, slot.overloads}
			}
		}
		env.guard.mu.Unlock()
		if len(filled) != 1 || filled[0] != [2]int{1, 0} {
			t.Fatalf("样本应只在尝试开始的桶、一个成功：%v（开始后第几个桶 → 成功、过载）", filled)
		}
	})
}

// 账本 header_ms：只记上游接下之后、首个事件之前失败的尝试。流式请求响应头 1.5s 到、之后每次 2s 流尾码 14（同账号重发两次后换号）记接下的
// 用时；非流式交出前扣住的发送已有首个事件（扣住），之后输出中途码 14（同账号重发两次后换号）是输出中途的失败，不记
func TestOverloadAttemptHeaderMSAfterAccept(t *testing.T) {
	t.Run("流式：首个事件之前过载", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			transport := &slowHeaderTransport{held: &heldTransport{script: func(index int) []heldStep {
				if index <= 3 {
					return []heldStep{{2 * time.Second, "[[]," + heldTrailer14 + "]"}}
				}
				return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
			}}, header: func(index int) time.Duration {
				if index == 1 {
					return 1500 * time.Millisecond
				}
				return 0
			}}
			env := runtimeService(t, transport, catalogTestRow(testRuntimeModel, 0.7))
			response := env.chat(t, true)
			attempts := env.last(t, 1).Attempts
			if response.status != http.StatusOK || len(attempts) != 1 || !strings.Contains(attempts[0].Error, "协议错误码 14") ||
				attempts[0].HeaderMS != 1500 || attempts[0].DurationMS != 7500 {
				t.Fatalf("status=%d 尝试记录=%+v：应记接下用时 1500ms（共 7500ms）", response.status, attempts)
			}
		})
	})
	t.Run("非流式扣住：输出中途过载", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			transport := &heldTransport{script: func(index int) []heldStep {
				if index <= 3 {
					return []heldStep{{2 * time.Second, "[[" + heldFirstFrame}, {3 * time.Second, "]," + heldTrailer14 + "]"}}
				}
				return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
			}}
			env := runtimeService(t, transport, catalogTestRow(testRuntimeModel, 0.7))
			response := env.chat(t, false)
			sends := transport.snapshot()
			attempts := env.last(t, 1).Attempts
			if response.status != http.StatusOK || strings.Contains(response.body, "first") || len(sends) != 4 || sends[2].account != sends[0].account ||
				sends[3].account == sends[0].account {
				t.Fatalf("应同账号重发两次后换号成功：status=%d 上游=%+v body=%s", response.status, sends, response.body)
			}
			if len(attempts) != 1 || !strings.Contains(attempts[0].Error, "协议错误码 14") || attempts[0].HeaderMS != 0 || attempts[0].DurationMS != 15000 {
				t.Fatalf("扣住过的发送输出中途失败不应记 header_ms：%+v", attempts)
			}
		})
	})
}

// 默认的运行日志限频（同键 10s）下撤回的两行照先后写出：提前判定的解除行之后 3s 撤回，新一段的成立行不等限频、不带合并说明，写在误判行之前
func TestOverloadProbeMisjudgedLogOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index == 1 {
				return []heldStep{{8 * time.Second, "[[]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		env := runtimeService(t, transport, catalogTestRow(testRuntimeModel, 0.7))
		env.guard.params.logInterval = defaultOverloadParams().logInterval
		runtimeBrake(t, env, 0)
		if response := env.chat(t, true); response.status != http.StatusOK {
			t.Fatalf("status=%d", response.status)
		}
		released := runtimeLogIndex(env.service, "模型过载暂停解除", "原因=试探提前判定成功")
		tripped := runtimeLogIndex(env.service, "模型过载，暂停新请求", "试探提前判定有误（上游接下后 8s 报过载）", "级别=1")
		misjudged := runtimeLogIndex(env.service, "模型过载试探提前判定有误 | 分区=普通", "处理=重新暂停（级别 1）")
		if released < 0 || tripped <= released || misjudged <= tripped || overloadLogged(env.service, "秒内合并") != 0 {
			t.Fatalf("解除行 %d、成立行 %d、误判行 %d、合并说明 %d 行：应依次写出、不合并", released, tripped, misjudged, overloadLogged(env.service, "秒内合并"))
		}
	})
}

// 提前判定成功之后窗口仍满足成立条件（暂停到期、试探之前已有 6 个账号与 6 个请求的 60 个过载，刹车中只记样本）：试探在接下后 8s 流尾码 14，
// 先撤回、再计入这次过载（见 overloadRun.acceptEnd）：撤回按级别 0+1 重新暂停，只写一行撤回的成立；窗口不会先按沿用的级别再次成立、撤回
// 再把它升上去（多一行成立与“试探失败，暂停延长”）。换号成功按“试探请求换号后成功”解除，级别 1 保留
func TestOverloadProbeRetractBeforeWindowTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &heldTransport{script: func(index int) []heldStep {
			if index == 1 {
				return []heldStep{{8 * time.Second, "[[]," + heldTrailer14 + "]"}}
			}
			return []heldStep{{time.Second, "[[" + heldTextFrame + "," + heldStopFrame + "]]"}}
		}}
		env := runtimeService(t, transport, catalogTestRow(testRuntimeModel, 0.7))
		key := runtimeBrake(t, env, 0)
		now := env.guard.clock()
		for index := range 60 {
			env.guard.observeOverloadFrom(aistudio.PoolScopeNormal, testRuntimeModel, fmt.Sprintf("window-%d@example.com", index%6),
				fmt.Sprintf("req-window-%d", index%6), now.Add(-time.Second), overloadRPC(), false)
		}
		if state := env.guard.gate.State(key); state != gateExpired || overloadLogged(env.service, "模型过载，暂停新请求") != 1 {
			t.Fatalf("刹车中的键只记样本、不再成立：状态 %d、成立 %d 行", state, overloadLogged(env.service, "模型过载，暂停新请求"))
		}
		response := env.chat(t, true)
		sends := transport.snapshot()
		if response.status != http.StatusOK || len(sends) != 2 || sends[0].account == sends[1].account {
			t.Fatalf("应换号后成功：status=%d 上游=%+v", response.status, sends)
		}
		// 前提：撤回之后窗口仍满足（解除后的）成立条件，键正常时这次过载本会让它成立
		env.guard.mu.Lock()
		holds := env.guard.keys[key].condition(&env.guard.params, env.guard.clock(), env.guard.params.lowerRetrip).holds
		env.guard.mu.Unlock()
		trips := overloadLogged(env.service, "模型过载，暂停新请求")
		retracted := overloadLogged(env.service, "模型过载，暂停新请求", "试探提前判定有误（上游接下后 8s 报过载）", "级别=1")
		misjudged := overloadLogged(env.service, "模型过载试探提前判定有误 | 分区=普通 | 模型="+testRuntimeModel+" | 接下后=8s | 处理=重新暂停（级别 1）")
		retried := overloadLogged(env.service, "模型过载暂停解除", "原因=试探请求换号后成功", "级别=1")
		if !holds || trips != 2 || retracted != 1 || misjudged != 1 || retried != 1 || overloadLogged(env.service, "模型过载试探失败，暂停延长") != 0 {
			t.Fatalf("窗口成立 %v；成立 %d 行（应为到期前的 1 行与撤回的 1 行）、撤回的成立 %d 行、误判 %d 行、换号成功 %d 行、暂停延长 %d 行", holds, trips,
				retracted, misjudged, retried, overloadLogged(env.service, "模型过载试探失败，暂停延长"))
		}
		if state := env.guard.gate.State(key); state != gateNormal || runtimeLevel(env, key) != 1 {
			t.Fatalf("状态 %d、级别 %d：应为正常、级别 1", state, runtimeLevel(env, key))
		}
	})
}
