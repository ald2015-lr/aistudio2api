package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 模型过载刹车与 MODEL_FALLBACKS、选号排队的配合（原则 3、规格 3.3 与 5.5）：试探以额度不足、全部冷却、号池繁忙等没有过载证据的结果结束时
// 解除刹车、不翻倍，该请求照常改用其他模型，之后的请求走原路径；过载本身不改用其他模型；目标模型刹车中时记“不可用”、恢复时刻参与 Retry-After

// overloadFallbackService 为改用测试的生成服务：Ultra 账号（Ultra 分区），argon↔carbon 双向改用（只对 /ultra），过载设置为 1 与 pause
func overloadFallbackService(t *testing.T, upstream *fallbackUpstream, pause time.Duration, accounts ...string) (*trackedService, *aistudio.AccountPool, *overloadGuard) {
	t.Helper()
	service, pool := fallbackService(t, upstream, aistudio.BenefitTierUltra, config.ModelFallbackScopeUltra, accounts...)
	guard := service.overloadGuard()
	guard.params = overloadIntegrationParams()
	service.setOverloadSettings(1, pause)
	return service, pool, guard
}

// overloadFailure 为上游过载错误（响应头 503、协议错误码 14）
func overloadFailure(string) error {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14, Message: overloadUpstreamMessage}
}

// TestOverloadFallbackQuotaReleases argon 刹车中、额度用尽（全部冷却）：到期后的试探选号即以全部冷却结束，没有过载证据，刹车解除、不翻倍；
// 该请求照常改用 carbon 成功，之后的 argon 请求不再被拒、同样改用
func TestOverloadFallbackQuotaReleases(t *testing.T) {
	accounts := []string{"fallback-a@example.com", "fallback-b@example.com"}
	upstream := &fallbackUpstream{}
	service, pool, guard := overloadFallbackService(t, upstream, 200*time.Millisecond, accounts...)
	key := gateKey{partition: aistudio.PoolScopeUltra, model: fallbackSource}
	guard.gate.Trip(key, 0)
	waitGateState(t, guard, key, gateExpired)
	coolAll(t, pool, fallbackSource, 3*time.Hour, accounts...)
	request := aistudio.GenerateRequest{ID: "req-overload-quota", Model: fallbackSource}
	if result := runFallbackRequest(t, service, aistudio.PoolScopeUltra, request); result.err != nil || result.text != "reply from "+fallbackTarget {
		t.Fatalf("试探请求应照常改用 carbon：text=%q err=%v", result.text, result.err)
	}
	if state := guard.gate.State(key); state != gateNormal {
		t.Fatalf("试探没有过载证据应解除：%d", state)
	}
	if level, _, ok := guard.gate.LastRelease(key); !ok || level != 0 {
		t.Fatalf("没有证据不翻倍：级别 %d", level)
	}
	request.ID = "req-overload-quota-2"
	if result := runFallbackRequest(t, service, aistudio.PoolScopeUltra, request); result.err != nil || result.text != "reply from "+fallbackTarget {
		t.Fatalf("之后的 argon 请求走原路径（同样改用）：text=%q err=%v", result.text, result.err)
	}
	if overloadLogged(service, "模型过载刹车中，未发往上游") != 0 {
		t.Fatal("解除后不应再拒绝")
	}
	if got := upstream.models(); len(got) != 2 || got[0] != fallbackTarget || got[1] != fallbackTarget {
		t.Fatalf("上游只应收到两次 carbon：%v", got)
	}
}

// TestOverloadNoFallbackOnOverload 源模型以过载结束（换号用尽仍过载）不改用其他模型：返回过载 503，上游没有收到目标模型的请求
func TestOverloadNoFallbackOnOverload(t *testing.T) {
	accounts := []string{"fallback-a@example.com", "fallback-b@example.com"}
	upstream := &fallbackUpstream{fail: map[string]func(string) error{fallbackSource: overloadFailure}}
	service, _, _ := overloadFallbackService(t, upstream, 15*time.Second, accounts...)
	result := runFallbackRequest(t, service, aistudio.PoolScopeUltra, aistudio.GenerateRequest{ID: "req-overload-no-fallback", Model: fallbackSource})
	requireOverloadError(t, result.err, aistudio.ModelOverloadKindExhausted)
	for _, model := range upstream.models() {
		if model != fallbackSource {
			t.Fatalf("过载不应改用其他模型：上游收到 %v", upstream.models())
		}
	}
}

// TestOverloadFallbackTargetBraking 源模型额度用完、目标模型刹车中：目标运行在入口被拒（记“不可用”），按源模型的错误返回，建议重试时刻取最早的
// （目标模型的暂停到期，而不是源模型的 3 小时）。请求时间线写“目标模型过载刹车中，未发往上游，记为不可用”（不写“返回 503”：实际按源模型的
// 错误返回）；最近一小时的刹车拒绝不计它（与账本 overload_paused 同口径），那一段暂停的本段拒绝数照样计入
func TestOverloadFallbackTargetBraking(t *testing.T) {
	accounts := []string{"fallback-a@example.com", "fallback-b@example.com"}
	upstream := &fallbackUpstream{}
	service, pool, guard := overloadFallbackService(t, upstream, time.Minute, accounts...)
	guard.gate.Trip(gateKey{partition: aistudio.PoolScopeUltra, model: fallbackTarget}, 0)
	coolAll(t, pool, fallbackSource, 3*time.Hour, accounts...)
	result := runFallbackRequest(t, service, aistudio.PoolScopeUltra, aistudio.GenerateRequest{ID: "req-overload-target", Model: fallbackSource})
	var provider interface{ RetryAt() time.Time }
	if result.err == nil || aistudio.ModelOverloadPaused(result.err) || !errors.As(result.err, &provider) {
		t.Fatalf("应按源模型的错误返回：%v", result.err)
	}
	if wait := time.Until(provider.RetryAt()); wait <= 0 || wait > 2*time.Minute {
		t.Fatalf("建议重试 %s 之后，期望取目标模型暂停的到期（约 1 分钟）", wait)
	}
	if progressCountAll(service, fallbackTarget+" 不可用（模型过载刹车中，未发往上游") != 1 {
		t.Fatal("目标模型刹车中应记“不可用”")
	}
	if progressCountAll(service, "目标模型过载刹车中，未发往上游，记为不可用 | 分区=Ultra") != 1 ||
		progressCountAll(service, "模型过载刹车中，未发往上游，返回 503") != 0 {
		t.Fatal("目标模型被挡下时时间线应写记为不可用，不写返回 503")
	}
	status, _ := guard.snapshot()
	if status.hour.rejected != 0 || len(status.keys) != 1 || status.keys[0].rejected != 1 {
		t.Fatalf("最近一小时不计目标模型被挡下（请求按源模型的错误结束），本段拒绝数照样计：hour=%+v keys=%+v", status.hour, status.keys)
	}
	if len(upstream.models()) != 0 {
		t.Fatalf("上游不应收到请求：%v", upstream.models())
	}
}

// TestOverloadProbeBusyReleases 试探在选号排队里以号池繁忙（本地排队超限 429）结束：没有过载证据，解除刹车、不翻倍，请求照旧按 429 返回。
// 在 synctest 气泡里按假时钟走：试探认领后 1s 内没有结论即解除（overloadIntegrationParams 的 probeHardCap），假时钟只在气泡里的协程都阻塞时
// 前进，200ms 的主用模型排队上限一定先到、以号池繁忙结束。原先按墙钟计，认领之后到排队超限之间只有 1s - 200ms 的余量，一次 850ms 以上的
// 调度、GC 或写盘停顿就让刹车先按“试探超时放开”解除，不再写“试探没有过载证据（号池繁忙）”的结论行
func TestOverloadProbeBusyReleases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		accounts := []string{"fallback-a@example.com"}
		upstream := &fallbackUpstream{}
		service, pool, guard := overloadFallbackService(t, upstream, 200*time.Millisecond, accounts...)
		setUltraPrimaryModels(service, []string{fallbackSource}, 200*time.Millisecond)
		pool.SetPerAccountConcurrency(1)
		release := holdLease(t, pool, accounts[0])
		defer release()
		key := gateKey{partition: aistudio.PoolScopeUltra, model: fallbackSource}
		guard.gate.Trip(key, 0)
		waitGateState(t, guard, key, gateExpired)
		ctx, cancel := context.WithTimeout(aistudio.ContextWithPoolScope(service.lifecycle, aistudio.PoolScopeUltra), 20*time.Second)
		defer cancel()
		events, err := service.Generate(ctx, aistudio.GenerateRequest{ID: "req-overload-busy", Model: fallbackSource,
			Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}}})
		if err != nil {
			t.Fatal(err)
		}
		var final error
		for event := range events {
			if event.Kind == aistudio.EventError {
				final = event.Err
			}
		}
		var busy *aistudio.CapacityBusyError
		if !errors.As(final, &busy) {
			t.Fatalf("应以号池繁忙结束：%v", final)
		}
		if state := guard.gate.State(key); state != gateNormal {
			t.Fatalf("号池繁忙没有过载证据，应解除：%d", state)
		}
		if level, _, ok := guard.gate.LastRelease(key); !ok || level != 0 {
			t.Fatalf("不翻倍：级别 %d", level)
		}
		if overloadLogged(service, "原因=试探没有过载证据（号池繁忙）") != 1 {
			t.Fatal("应写解除结论行")
		}
		if strings.Contains(final.Error(), "模型过载") {
			t.Fatalf("号池繁忙不应包装成过载：%v", final)
		}
	})
}

// TestOverloadProbeNoBorrow 试探只在请求号池自己的分区里试，不借补充池（试探票按分区）：普通地址的账号忙时，普通请求借补充池里的 Pro 账号；
// 普通分区刹车到期后的试探不借，等普通账号空出来再发，成功即解除
func TestOverloadProbeNoBorrow(t *testing.T) {
	normal, lent := "probe-normal@example.com", "probe-pro@example.com"
	env := newBorrowEnv(t, []string{normal}, nil, []string{lent}, 1, 1)
	env.cool(t, lent)
	env.promote(t, normal)
	env.lend(t, lent)
	guard := env.service.overloadGuard()
	guard.params = overloadIntegrationParams()
	env.service.setOverloadSettings(1, 200*time.Millisecond)
	release := occupy(t, env.pool, normal)
	if account, err := env.generate(t, aistudio.PoolScopeNormal, testRuntimeModel, 10*time.Second); err != nil || account != lent {
		t.Fatalf("普通账号忙时普通请求应借补充池：账号 %q 错误 %v", account, err)
	}
	key := overloadKeyOf(aistudio.PoolScopeNormal)
	guard.gate.Trip(key, 0)
	waitGateState(t, guard, key, gateExpired)
	timer := time.AfterFunc(500*time.Millisecond, release)
	defer timer.Stop()
	account, err := env.generate(t, aistudio.PoolScopeNormal, testRuntimeModel, 10*time.Second)
	if err != nil || account != normal {
		t.Fatalf("试探不应借补充池，应等普通账号：账号 %q 错误 %v", account, err)
	}
	if state := guard.gate.State(key); state != gateNormal {
		t.Fatalf("试探成功应解除：%d", state)
	}
}

// 改用其他模型的目标模型以过载结束（复查第 2 轮第 3～6 条）：用虚构的源模型与目标模型，真实的 PooledService、Client 与 API 层，源模型在
// 全部账号上冷却 3 小时（候选全部冷却的 429，按 MODEL_FALLBACKS 改用目标模型）
const (
	overloadFallbackSrc = "test-overload-source"
	overloadFallbackDst = "test-overload-target"
)

// newOverloadFallbackEnv 建立改用测试的环境：accounts 个 Free 账号（普通分区）都能用两个虚构模型，MODEL_FALLBACKS 为源模型改用目标模型
// （所有号池），过载设置为 retry 与 pause，判定常量为 params；源模型在全部账号上冷却 3 小时。公开 API 经本机回环 TCP（见 overloadEnv.serve）
func newOverloadFallbackEnv(t *testing.T, transport *overloadTransport, params overloadParams, retry int, pause time.Duration, accounts ...string) *overloadEnv {
	t.Helper()
	env := overloadFallbackEnvService(t, transport, params, retry, pause, accounts...)
	env.serve(t, false)
	return env
}

// newOverloadFallbackBubbleEnv 同 newOverloadFallbackEnv，但公开 API 经内存管道，供 testing/synctest 气泡里的测试用（见 overloadEnv.serve）
func newOverloadFallbackBubbleEnv(t *testing.T, transport *overloadTransport, params overloadParams, retry int, pause time.Duration, accounts ...string) *overloadEnv {
	t.Helper()
	env := overloadFallbackEnvService(t, transport, params, retry, pause, accounts...)
	env.serve(t, true)
	return env
}

// overloadFallbackEnvService 建立改用测试的环境里公开 API 以外的部分（见 newOverloadFallbackEnv）
func overloadFallbackEnvService(t *testing.T, transport *overloadTransport, params overloadParams, retry int, pause time.Duration, accounts ...string) *overloadEnv {
	t.Helper()
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: transport})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, catalogTestRow(overloadFallbackSrc, 0.7), catalogTestRow(overloadFallbackDst, 0.7))))
	if err != nil {
		t.Fatal(err)
	}
	for _, accountID := range accounts {
		client.PrimeAccountCatalog(accountID, aistudio.BenefitTierFree, catalog)
	}
	service, pool := runningGenerateService(t, nil, context.Background(), 15*time.Minute, accounts...)
	models := make([]aistudio.Model, 0, 2)
	for _, id := range []string{overloadFallbackSrc, overloadFallbackDst} {
		models = append(models, aistudio.Model{ID: id, Name: id, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true}})
	}
	for _, accountID := range accounts {
		if err := pool.SetCatalog(accountID, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	pooled, err := aistudio.NewPooledService(pool, client)
	if err != nil {
		t.Fatal(err)
	}
	service.service = pooled
	service.egress = newEgressGuard(pool, service.requests)
	service.setModelFallbacks(overloadFallbackSrc+"="+overloadFallbackDst, config.ModelFallbackScopeAll)
	guard := service.overloadGuard()
	guard.params = params
	service.setOverloadSettings(retry, pause)
	coolAll(t, pool, overloadFallbackSrc, 3*time.Hour, accounts...)
	return &overloadEnv{service: service, pool: pool, guard: guard, transport: transport}
}

// replyForModel 返回按模型给出结果的上游：目标模型为 target，其余正常回复
func replyForModel(target overloadReply) func(overloadSend, int) overloadReply {
	return func(send overloadSend, _ int) overloadReply {
		if send.model == overloadFallbackDst {
			return target
		}
		return overloadReplySuccess
	}
}

// postFallbackChat 经公开 API 发一个请求源模型的非流式 Chat Completions 请求
func (env *overloadEnv) postFallbackChat(t *testing.T) overloadResponse {
	t.Helper()
	return env.post(t, "/v1/chat/completions", `{"model":"`+overloadFallbackSrc+`","stream":false,"messages":[{"role":"user","content":"hi"}]}`)
}

// TestOverloadFallbackTargetRetryAfter 源模型额度用完、目标模型在正常状态换号用尽仍过载：对外照旧是源模型的 429（local_cooling），Retry-After 与
// 消息末尾的秒数和关闭这项功能时相同（源模型的 3 小时），不取目标模型的 5s（对外 /v1 除本功能的 503 外不变）；上游发送次数相同。请求时间线写
// “目标模型换号用尽仍过载，记为不可用”，不写“返回 503”；最近一小时的换号用尽仍过载不计它（请求按源模型的 429 结束）
func TestOverloadFallbackTargetRetryAfter(t *testing.T) {
	type outcome struct {
		retryAfter int
		sends      int
	}
	outcomes := make(map[bool]outcome)
	for _, enabled := range []bool{false, true} {
		retry, pause := 0, time.Duration(0)
		if enabled {
			retry, pause = 1, 15*time.Second
		}
		transport := &overloadTransport{reply: replyForModel(overloadReplyHeader)}
		env := newOverloadFallbackEnv(t, transport, defaultOverloadParams(), retry, pause, switchTestIDs(2)...)
		response := env.postFallbackChat(t)
		seconds := response.retryAfter()
		if response.status != http.StatusTooManyRequests || response.reason() != api.LimitReasonLocalCooling || seconds < 3*3600-60 || seconds > 3*3600+60 ||
			!strings.Contains(response.body, fmt.Sprintf("Please try again in %ds.", seconds)) {
			t.Fatalf("功能开=%v：status=%d reason=%q Retry-After=%q body=%s，期望源模型的 429、Retry-After 约 3 小时", enabled, response.status,
				response.reason(), response.header.Get("Retry-After"), response.body)
		}
		for _, send := range transport.snapshot() {
			if send.model != overloadFallbackDst {
				t.Fatalf("上游只应收到目标模型：%+v", transport.snapshot())
			}
		}
		outcomes[enabled] = outcome{retryAfter: seconds, sends: transport.count()}
		if entry := env.last(t, 1); entry.Status != http.StatusTooManyRequests || strings.Contains(entry.Error, "模型过载") {
			t.Fatalf("功能开=%v：账本 status=%d error=%q，期望按源模型的错误", enabled, entry.Status, entry.Error)
		}
		if !enabled {
			continue
		}
		if progressCountAll(env.service, "目标模型换号用尽仍过载，记为不可用 | 本请求过载=2 | 试过=2 个账号") != 1 ||
			progressCountAll(env.service, "换号用尽仍过载，返回 503") != 0 {
			t.Fatal("目标模型换号用尽时时间线应写记为不可用，不写返回 503")
		}
		if status, _ := env.guard.snapshot(); status.hour != (overloadHourCounts{}) {
			t.Fatalf("请求按源模型的 429 结束，最近一小时不应计入：%+v", status.hour)
		}
	}
	if off, on := outcomes[false], outcomes[true]; on.sends != off.sends || on.retryAfter < off.retryAfter-60 || on.retryAfter > off.retryAfter+60 {
		t.Fatalf("功能开与关应相同：关=%+v 开=%+v", off, on)
	}
}

// TestOverloadFallbackTargetFastFail 目标模型刹车到期、改用过来的请求领到目标模型的试探票，过载后再换 1 个账号仍过载（过载快速失败）：
// 目标记为“不可用”，时间线写“目标模型过载快速失败，记为不可用”而不写“返回 503”；最近一小时的快速失败不计它；刹车给出的恢复时刻（试探失败后
// 翻倍的暂停到期）参与 Retry-After（规格 5.5），远早于源模型的 3 小时。
// 在 synctest 气泡里按假时钟走（公开 API 经内存管道，见 newOverloadFallbackBubbleEnv）：试探认领后 1s 内没有结论即解除
// （overloadIntegrationParams 的 probeHardCap），假时钟只在气泡里的协程都阻塞时前进，认领之后的 CPU、GC 或写盘停顿不会让这个上限到期；
// 试探在 0 时过载、200ms 退避后再换 1 个账号仍过载，翻倍后 400ms 的暂停到期离请求结束不到 1s，Retry-After 由 1～5 秒收紧为正好 1 秒。
// 原先按墙钟计，认领之后（第一次发往上游时）停顿 1s，试探已按“试探超时放开”解除，快速失败不再给出恢复时刻，Retry-After 取了源模型的 3 小时
func TestOverloadFallbackTargetFastFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &overloadTransport{reply: replyForModel(overloadReplyHeader)}
		env := newOverloadFallbackBubbleEnv(t, transport, overloadIntegrationParams(), 1, 200*time.Millisecond, switchTestIDs(3)...)
		key := gateKey{partition: aistudio.PoolScopeNormal, model: overloadFallbackDst}
		env.guard.gate.Trip(key, 0)
		waitGateState(t, env.guard, key, gateExpired)
		response := env.postFallbackChat(t)
		if response.status != http.StatusTooManyRequests || response.reason() != api.LimitReasonLocalCooling || response.retryAfter() != 1 {
			t.Fatalf("status=%d reason=%q Retry-After=%q，期望源模型的 429、Retry-After 取目标模型暂停到期的 1 秒", response.status, response.reason(),
				response.header.Get("Retry-After"))
		}
		if transport.count() != 2 {
			t.Fatalf("试探与再换的 1 个账号共 2 次：%d", transport.count())
		}
		if progressCountAll(env.service, "目标模型过载快速失败，记为不可用 | 原因=已再换 1 个账号") != 1 ||
			progressCountAll(env.service, "不再换号，返回 503") != 0 {
			t.Fatal("目标模型快速失败时时间线应写记为不可用，不写返回 503")
		}
		if status, _ := env.guard.snapshot(); status.hour.fastFailed != 0 || status.hour.exhausted != 0 || status.hour.rejected != 0 {
			t.Fatalf("请求按源模型的 429 结束，最近一小时不应计入快速失败：%+v", status.hour)
		}
	})
}

// TestOverloadFallbackTargetProbeSettle 目标模型刹车到期、改用过来的请求领到试探票，目标模型以裸 429 结束（没有过载证据）：刹车解除，结论行的
// 结束原因按目标模型自己的结束错误（额度不足），不写成源模型的候选全部冷却。
// 在 testing/synctest 的气泡里按假时钟走（公开 API 经内存管道，见 newOverloadFallbackBubbleEnv）：试探认领后 1s 内没有结论即解除
// （overloadIntegrationParams 的 probeHardCap），假时钟只在气泡里的协程都阻塞时前进，认领之后的 CPU、GC 或写盘停顿不会让这个上限到期。
// 原先按墙钟计，认领之后（发往上游之前、或写入限流冷却之后）停顿 1s，刹车已按“试探超时放开”解除，结论行不再是“试探没有过载证据（额度不足）”
func TestOverloadFallbackTargetProbeSettle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &overloadTransport{reply: replyForModel(overloadReplyBare)}
		env := newOverloadFallbackBubbleEnv(t, transport, overloadIntegrationParams(), 1, 200*time.Millisecond, switchTestIDs(3)...)
		countJitter(env.service)
		key := gateKey{partition: aistudio.PoolScopeNormal, model: overloadFallbackDst}
		env.guard.gate.Trip(key, 0)
		waitGateState(t, env.guard, key, gateExpired)
		if response := env.postFallbackChat(t); response.status != http.StatusTooManyRequests {
			t.Fatalf("应按源模型的 429 结束：status=%d body=%s", response.status, response.body)
		}
		if env.guard.gate.State(key) != gateNormal {
			t.Fatal("试探没有过载证据应解除")
		}
		if overloadLogged(env.service, "模型过载暂停解除 | 分区=普通 | 模型="+overloadFallbackDst+" | 原因=试探没有过载证据（额度不足）") != 1 ||
			overloadLogged(env.service, "原因=试探没有过载证据（候选全部冷却）") != 0 {
			t.Fatal("解除原因应按目标模型自己的结束错误")
		}
	})
}
