package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 模型过载快速失败的配置、热更新、启动应用与管理页状态（规格第 7 节）：OVERLOAD_RETRY、OVERLOAD_PAUSE 经管理页保存写入 .env（旧版页面不带
// 字段时沿用现值，超出范围返回 400），保存后立即生效（PAUSE 改 0 立即解除、写解除结论行），启动时按配置应用；状态接口的 model_overload
// 只放状态变化时才改变的字段，经集中推送下发并按内容去重

// clearOverloadConfigEnv 清掉会覆盖 .env 的两项进程环境变量
func clearOverloadConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"OVERLOAD_RETRY", "OVERLOAD_PAUSE"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
}

// TestUpdateRuntimeConfigOverload 管理页面保存两项设置：写入 .env；旧版页面不带这些字段时沿用现值；0 与 0s 为关闭；超出范围或写法无效
// 返回 400 invalid_config 且不改 .env；读取与保存结果总是返回这两个字段；可热更新，生效配置比较包含它们
func TestUpdateRuntimeConfigOverload(t *testing.T) {
	clearAppConfigEnv(t)
	clearPrimaryConfigEnv(t)
	clearOtherQueueConfigEnv(t)
	clearOverloadConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("OVERLOAD_RETRY=2\nOVERLOAD_PAUSE=30s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	admin := &runtimeAdmin{configPath: path, requests: newRequestRegistry(ctx)}
	load := func() (int, time.Duration) {
		t.Helper()
		saved, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return saved.OverloadRetry, saved.OverloadPause
	}

	// 旧版页面：JSON 里没有这两个字段
	legacyData, err := json.Marshal(validRuntimeConfig())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(legacyData, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["overload_retry"] != float64(1) || fields["overload_pause"] != "15s" {
		t.Fatalf("读取配置应返回 overload_retry、overload_pause（默认 1、15s），实际 %v、%v", fields["overload_retry"], fields["overload_pause"])
	}
	delete(fields, "overload_retry")
	delete(fields, "overload_pause")
	legacyData, _ = json.Marshal(fields)
	var legacy api.RuntimeConfig
	if err := json.Unmarshal(legacyData, &legacy); err != nil || legacy.OverloadRetry != nil || legacy.OverloadPause != "" {
		t.Fatalf("旧版页面的配置应没有这两个字段: %v", err)
	}
	if _, err := admin.UpdateRuntimeConfig(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if retry, pause := load(); retry != 2 || pause != 30*time.Second {
		t.Fatalf("旧版页面不带这两个字段时应沿用现值 2、30s，实际 %d、%s", retry, pause)
	}

	value := validRuntimeConfig()
	for _, test := range []struct {
		retry int
		input string
		pause time.Duration
		text  string
	}{
		{retry: 0, input: "0s", pause: 0, text: "0s"},
		{retry: 0, input: "0", pause: 0, text: "0s"},
		{retry: 4, input: " 5m ", pause: 5 * time.Minute, text: "5m0s"},
		{retry: 1, input: "5s", pause: 5 * time.Second, text: "5s"},
		{retry: 3, input: "1m30s", pause: 90 * time.Second, text: "1m30s"},
	} {
		retry := test.retry
		value.OverloadRetry, value.OverloadPause = &retry, test.input
		saved, err := admin.UpdateRuntimeConfig(ctx, value)
		if err != nil || saved.OverloadRetry == nil || *saved.OverloadRetry != test.retry || saved.OverloadPause != test.text {
			t.Fatalf("保存 %d、%q 返回 %v、%q err=%v，期望 %d、%q", test.retry, test.input, saved.OverloadRetry, saved.OverloadPause, err, test.retry, test.text)
		}
		if gotRetry, gotPause := load(); gotRetry != test.retry || gotPause != test.pause {
			t.Fatalf("保存后 .env = %d、%s，期望 %d、%s", gotRetry, gotPause, test.retry, test.pause)
		}
	}
	read, err := admin.RuntimeConfig(ctx)
	if err != nil || read.OverloadRetry == nil || *read.OverloadRetry != 3 || read.OverloadPause != "1m30s" {
		t.Fatalf("读取配置应返回 3、1m30s: %v、%q err=%v", read.OverloadRetry, read.OverloadPause, err)
	}

	var operation *adminOperationError
	for _, test := range []struct {
		retry int
		pause string
		key   string
	}{
		{retry: -1, pause: "15s", key: "OVERLOAD_RETRY"},
		{retry: 5, pause: "15s", key: "OVERLOAD_RETRY"},
		{retry: 1, pause: "abc", key: "OVERLOAD_PAUSE"},
		{retry: 1, pause: "15", key: "OVERLOAD_PAUSE"},
		{retry: 1, pause: "-1s", key: "OVERLOAD_PAUSE"},
		{retry: 1, pause: "1s", key: "OVERLOAD_PAUSE"},
		{retry: 1, pause: "6m", key: "OVERLOAD_PAUSE"},
	} {
		retry := test.retry
		value.OverloadRetry, value.OverloadPause = &retry, test.pause
		_, err := admin.UpdateRuntimeConfig(ctx, value)
		if !errors.As(err, &operation) || operation.status != http.StatusBadRequest || operation.code != "invalid_config" ||
			!strings.Contains(operation.message, test.key) {
			t.Fatalf("%d、%q 应返回 400 invalid_config 并写明 %s，实际 err=%v", test.retry, test.pause, test.key, err)
		}
	}
	if retry, pause := load(); retry != 3 || pause != 90*time.Second {
		t.Fatalf("无效的保存不应改动 .env，实际 %d、%s", retry, pause)
	}

	active := config.Default()
	for _, mutate := range []func(*config.Config){
		func(cfg *config.Config) { cfg.OverloadRetry = 0 },
		func(cfg *config.Config) { cfg.OverloadPause = 0 },
	} {
		changed := active
		mutate(&changed)
		if liveFieldsEqual(changed, active) || requiresRebuild(changed, active) {
			t.Fatal("模型过载设置变化应按热更新处理")
		}
		dto := runtimeConfigDTO(changed)
		if sameDataConfig(dto, active, dataConfigOverrides{}) || !sameDataConfig(dto, changed, dataConfigOverrides{}) {
			t.Fatal("生效配置比较应包含模型过载设置")
		}
		dto.OverloadRetry, dto.OverloadPause = nil, ""
		if !sameDataConfig(dto, active, dataConfigOverrides{}) {
			t.Fatal("旧版页面不带这两个字段时按生效值比较")
		}
	}
}

// overloadHotManager 建立热更新测试的管理器：生成服务为过载集成测试的环境（真实的请求路径与假上游），.env 写入 cfg
func overloadHotManager(t *testing.T, ctx context.Context, env *overloadEnv, cfg config.Config) *runtimeManager {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".env")
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	service := env.service
	admin := &runtimeAdmin{lifecycle: ctx, pool: env.pool, service: service, requests: service.requests, workers: service.workers, configPath: path, config: cfg}
	return &runtimeManager{
		lifecycle: ctx, configPath: path, activeManagement: cfg, requests: service.requests, apiKey: newAPIKeyHolder(cfg.ProxyAPIKey),
		intent: &serviceIntent{}, current: &runtimeGeneration{service: service, admin: admin, config: cfg},
	}
}

// TestOverloadSettingsHotReload 保存后立即生效（不重启生成服务）：
//  1. 改 OVERLOAD_RETRY 与 OVERLOAD_PAUSE（非 0 改为另一个非 0）：写一行设置日志；进行中的暂停不变，下一次按新值（试探失败按新的 PAUSE 翻倍）
//  2. 到期后的试探按新的 OVERLOAD_RETRY：过载后再换 2 个账号仍过载才停（旧值 1 时只再换 1 个）
//  3. OVERLOAD_PAUSE 改为 0：立即解除全部暂停，各写一行解除结论（原因=设置关闭），设置日志带解除数，之后不再拒绝
//  4. 两项都改为 0：关闭，写“已关闭（与旧版相同）”，请求按旧版换 5 个账号、对外没有 Retry-After 与原因头，状态接口省略
//  5. 只保存其他设置不写设置日志，但照样应用保存的值（生成服务里的值与生效配置不一致时随之恢复）
func TestOverloadSettingsHotReload(t *testing.T) {
	clearAppConfigEnv(t)
	clearPrimaryConfigEnv(t)
	clearOtherQueueConfigEnv(t)
	clearOverloadConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	transport := &overloadTransport{}
	env := newOverloadEnv(t, transport, overloadIntegrationParams(), 1, 15*time.Second, switchTestIDs(6)...)
	clock := newFakeClock(time.Now())
	env.guard.now = clock.Now
	cfg := config.Default()
	manager := overloadHotManager(t, ctx, env, cfg)
	requests := env.service.requests
	key := overloadKeyOf(aistudio.PoolScopeNormal)
	value := runtimeConfigDTO(cfg)
	save := func(retry int, pause string) {
		t.Helper()
		value.OverloadRetry, value.OverloadPause = &retry, pause
		updated, err := manager.UpdateRuntimeConfig(ctx, value)
		if err != nil {
			t.Fatal(err)
		}
		if updated.ServiceRestartRequired {
			t.Fatal("模型过载设置热更新后不应要求重启生成服务")
		}
	}

	if _, tripped := env.guard.gate.Trip(key, 0); !tripped {
		t.Fatal("测试前提：刹车应成立")
	}
	until := env.guard.gate.RetryAt(key)
	if paused := env.chat(t, false); paused.status != http.StatusServiceUnavailable || paused.reason() != api.LimitReasonOverloadPause || transport.count() != 0 {
		t.Fatalf("暂停中应立即拒绝：status=%d reason=%q 上游 %d 次", paused.status, paused.reason(), transport.count())
	}

	clock.Advance(time.Second)
	save(2, "30s")
	if env.guard.retryValue() != 2 || env.guard.pauseValue() != 30*time.Second {
		t.Fatalf("保存后应立即生效：%d、%s", env.guard.retryValue(), env.guard.pauseValue())
	}
	if manager.current.config.OverloadRetry != 2 || manager.current.config.OverloadPause != 30*time.Second {
		t.Fatalf("热更新后生效配置 = %d、%s", manager.current.config.OverloadRetry, manager.current.config.OverloadPause)
	}
	if !hasLogContaining(requests, "模型过载快速失败设置已更新并立即生效 | OVERLOAD_RETRY=2 | OVERLOAD_PAUSE=30s（最长 4m0s）") {
		t.Fatalf("应写一行设置日志：%v", serviceLogMessages(requests))
	}
	if state, retryAt := env.guard.gate.State(key), env.guard.gate.RetryAt(key); state != gatePaused || !retryAt.Equal(until) {
		t.Fatalf("改为另一个非 0 值时进行中的暂停不变：状态 %d 恢复 %s（原 %s）", state, retryAt, until)
	}

	clock.Set(until.Add(time.Second))
	waitGateState(t, env.guard, key, gateExpired)
	probe := env.chat(t, false)
	// 建议重试按闸门的恢复时刻（假时钟比真实时间快约 16 秒，Retry-After 按真实时间换算，只看范围）
	expectOverloadResponse(t, probe, api.LimitReasonModelOverloaded, 1, 90)
	if sends := transport.count(); sends != 3 {
		t.Fatalf("试探按新的 OVERLOAD_RETRY=2：过载后再换 2 个账号，上游应收到 3 次，实际 %d 次", sends)
	}
	if entry := env.last(t, 2); !strings.Contains(entry.Error, "原因=已再换 2 个账号 | 本请求过载 3 次、试过 3 个账号") {
		t.Fatalf("试探的快速失败文案 %q", entry.Error)
	}
	statuses := env.guard.gate.Snapshot()
	if len(statuses) != 1 || statuses[0].level != 1 || !statuses[0].until.Equal(clock.Now().Add(time.Minute)) {
		t.Fatalf("试探失败应按新的 OVERLOAD_PAUSE=30s 翻倍为 60s：%+v（现在 %s）", statuses, clock.Now())
	}

	clock.Advance(time.Second)
	save(2, "0s")
	if state := env.guard.gate.State(key); state != gateNormal {
		t.Fatalf("OVERLOAD_PAUSE 改为 0 应立即解除：状态 %d", state)
	}
	if !hasLogContaining(requests, "模型过载快速失败设置已更新并立即生效 | OVERLOAD_RETRY=2 | OVERLOAD_PAUSE=0s | 解除 1 个暂停") ||
		!hasLogContaining(requests, "模型过载暂停解除 | 分区=普通 | 模型="+testRuntimeModel+" | 原因=设置关闭") {
		t.Fatalf("应写设置日志（带解除数）与解除结论行：%v", serviceLogMessages(requests))
	}
	// 解除结论行在应用设置时先写，设置行在它们之后（docs/logging.md 写明的顺序）
	released, settingsAt := -1, -1
	for index, message := range serviceLogMessages(requests) {
		switch {
		case strings.Contains(message, "原因=设置关闭"):
			released = index
		case strings.Contains(message, "OVERLOAD_PAUSE=0s | 解除 1 个暂停"):
			settingsAt = index
		}
	}
	if released < 0 || settingsAt < released {
		t.Fatalf("解除结论行（第 %d 行）应在设置行（第 %d 行）之前", released, settingsAt)
	}
	if level, _, ok := env.guard.gate.LastRelease(key); ok {
		t.Fatalf("设置关闭解除时级别清零，实际保留 %d", level)
	}

	clock.Advance(time.Second)
	save(0, "0s")
	if env.guard.enabled.Load() || !hasLogContaining(requests, "模型过载快速失败设置已更新并立即生效 | OVERLOAD_RETRY=0 | OVERLOAD_PAUSE=0s | 已关闭（与旧版相同）") {
		t.Fatalf("两项都为 0 应关闭并写明：%v", serviceLogMessages(requests))
	}
	legacy := env.chat(t, false)
	if legacy.status != http.StatusServiceUnavailable || legacy.reason() != "" || legacy.header.Get("Retry-After") != "" || transport.count() != 8 {
		t.Fatalf("关闭后按旧版换 5 个账号、没有原因头与 Retry-After：status=%d reason=%q Retry-After=%q 上游共 %d 次",
			legacy.status, legacy.reason(), legacy.header.Get("Retry-After"), transport.count())
	}

	save(1, "15s")
	before := countLogsContaining(requests, "模型过载快速失败设置已更新")
	value.MinOutputTokens++
	if _, err := manager.UpdateRuntimeConfig(ctx, value); err != nil {
		t.Fatal(err)
	}
	if after := countLogsContaining(requests, "模型过载快速失败设置已更新"); after != before {
		t.Fatalf("两项没变时不应写设置日志：%d → %d", before, after)
	}
	env.service.setOverloadSettings(0, 0)
	value.MinOutputTokens++
	if _, err := manager.UpdateRuntimeConfig(ctx, value); err != nil {
		t.Fatal(err)
	}
	if env.guard.retryValue() != 1 || env.guard.pauseValue() != 15*time.Second || !env.guard.enabled.Load() {
		t.Fatalf("保存其他设置后应按生效配置恢复为 1、15s，实际 %d、%s", env.guard.retryValue(), env.guard.pauseValue())
	}
}

// TestOverloadSettingsAppliedAtStartup 生成服务装配（newRuntime）时按配置应用两项设置：默认 1、15s，配置的非默认值与关闭同样生效。
// 热更新只在保存时应用，启动后没有保存过设置时生效的就是这里设置的值：删掉这一行时服务启动后功能实际关闭，管理页却显示开启
func TestOverloadSettingsAppliedAtStartup(t *testing.T) {
	for _, test := range []struct {
		name  string
		retry int
		pause time.Duration
	}{
		{name: "默认", retry: config.Default().OverloadRetry, pause: config.Default().OverloadPause},
		{name: "非默认值", retry: 3, pause: time.Minute},
		{name: "只收紧", retry: 2, pause: 0},
		{name: "关闭", retry: 0, pause: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			root := filepath.Join(t.TempDir(), "auth")
			writeEnableTestAccount(t, root, "startup@example.com", true)
			requests := newRequestRegistry(ctx)
			cfg := config.Default()
			cfg.AuthStates = root
			cfg.WAABackend = config.WAABackendGo
			cfg.OverloadRetry, cfg.OverloadPause = test.retry, test.pause
			lifecycle, stop := context.WithCancel(ctx)
			useTempCatalogCacheDir(t)
			service, admin, closeRuntime, err := newRuntime(ctx, lifecycle, cfg, requests, nil)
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
			guard := service.overloadGuard()
			if guard.retryValue() != test.retry || guard.pauseValue() != test.pause || guard.enabled.Load() != (test.retry > 0 || test.pause > 0) {
				t.Fatalf("启动后 = %d、%s（开启=%t），期望配置的 %d、%s", guard.retryValue(), guard.pauseValue(), guard.enabled.Load(), test.retry, test.pause)
			}
		})
	}
}

// overloadStatusAdmin 返回读状态用的管理端（服务在运行）
func overloadStatusAdmin(env *overloadEnv) *runtimeAdmin {
	service := env.service
	service.catalogSync = newCatalogSyncer(service)
	service.authRecheck = newAuthRecheck(service)
	return &runtimeAdmin{pool: env.pool, service: service, requests: service.requests, workers: service.workers}
}

// overloadStatusJSON 返回状态接口里 model_overload 的 JSON（省略时为空）
func overloadStatusJSON(t *testing.T, admin *runtimeAdmin) string {
	t.Helper()
	status, err := admin.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	return string(fields["model_overload"])
}

// TestOverloadAdminStatus 状态接口的 model_overload：开启时总有（设置、最近一小时计数），刹车中列出“分区 × 模型”（开始、恢复、级别、本段拒绝数、
// 试探数），试探中为 probing，只收紧时为 hot（没有恢复时刻）；两项都为 0 或服务没有运行时省略；不带倒计时类的字段
func TestOverloadAdminStatus(t *testing.T) {
	transport := &overloadTransport{}
	env := newOverloadEnv(t, transport, overloadIntegrationParams(), 1, 15*time.Second, switchTestIDs(3)...)
	clock := newFakeClock(time.Date(2026, 12, 7, 15, 0, 0, 0, time.UTC))
	env.guard.now = clock.Now
	admin := overloadStatusAdmin(env)
	key := overloadKeyOf(aistudio.PoolScopeNormal)

	if got := overloadStatusJSON(t, admin); got != `{"retry":1,"pause":"15s","max_pause":"2m0s","hour":{"trips":0,"rejected":0,"fast_failed":0,"exhausted":0}}` {
		t.Fatalf("开启、没有刹车时 model_overload = %s", got)
	}
	env.guard.gate.Trip(key, 0)
	if rejected := env.chat(t, false); rejected.status != http.StatusServiceUnavailable {
		t.Fatalf("暂停中应拒绝：%d", rejected.status)
	}
	want := `{"retry":1,"pause":"15s","max_pause":"2m0s","keys":[{"partition":"normal","model":"` + testRuntimeModel +
		`","state":"paused","since":"2026-12-07T15:00:00Z","until":"2026-12-07T15:00:15Z","level":0,"rejected":1,"probes":0}],` +
		`"hour":{"trips":1,"rejected":1,"fast_failed":0,"exhausted":0}}`
	if got := overloadStatusJSON(t, admin); got != want {
		t.Fatalf("刹车中 model_overload = %s\n期望 %s", got, want)
	}
	// 时间流逝本身不改变状态（剩余时间由页面换算）：到期之前读到的内容逐字节相同
	clock.Advance(10 * time.Second)
	if got := overloadStatusJSON(t, admin); got != want {
		t.Fatalf("没有状态变化时内容应不变：%s", got)
	}
	// 到期后领到试探票：probing
	clock.Advance(10 * time.Second)
	if decision := env.guard.gate.AdmitAny([]gateKey{key}); decision.ticket == nil {
		t.Fatal("到期后应领到试探票")
	}
	if got := overloadStatusJSON(t, admin); !strings.Contains(got, `"state":"probing"`) || !strings.Contains(got, `"probes":1`) {
		t.Fatalf("试探中 model_overload = %s", got)
	}
	env.guard.gate.ClearAll("测试")

	// 只收紧（OVERLOAD_PAUSE=0）：过载中的键为 hot，没有恢复时刻，max_pause 省略
	env.service.setOverloadSettings(2, 0)
	now := clock.Now()
	for index := range 5 {
		account, request := switchTestIDs(5)[index], "req-hot-"+string(rune('a'+index))
		env.guard.observeOverload(aistudio.PoolScopeNormal, testRuntimeModel, account, request, now.Add(-time.Second), overloadRPC())
	}
	got := overloadStatusJSON(t, admin)
	if !strings.HasPrefix(got, `{"retry":2,"pause":"0s","keys":[{"partition":"normal","model":"`+testRuntimeModel+`","state":"hot","since":"2026-12-07T15:00:20Z","level":0,"rejected":0,"probes":0}]`) ||
		strings.Contains(got, "until") || strings.Contains(got, "max_pause") {
		t.Fatalf("只收紧时 model_overload = %s", got)
	}

	env.service.setOverloadSettings(0, 0)
	if got := overloadStatusJSON(t, admin); got != "" {
		t.Fatalf("两项都为 0 时应省略 model_overload：%s", got)
	}
	env.service.setOverloadSettings(1, 15*time.Second)
	env.service.state.Store(serviceStopped)
	if got := overloadStatusJSON(t, admin); got != "" {
		t.Fatalf("服务没有运行时应省略 model_overload：%s", got)
	}
}

// overloadFeedSource 为集中推送测试的来源：状态取自真实的管理端（含 model_overload），列表取自测试来源
type overloadFeedSource struct {
	*feedTestSource
	admin *runtimeAdmin
}

func (source *overloadFeedSource) Status(ctx context.Context) (api.AdminStatus, error) {
	return source.admin.Status(ctx)
}

// TestOverloadAdminFeed 状态经批 3 的集中推送下发：刹车成立、解除各推送一次（守卫标记状态，不另开每个连接的推送）；没有状态变化时
// 即使有构建（请求事件、手动标记）也不重发（按去掉生成时刻后的内容去重，不带倒计时）
func TestOverloadAdminFeed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	transport := &overloadTransport{}
	env := newOverloadEnv(t, transport, overloadIntegrationParams(), 1, 15*time.Second, switchTestIDs(3)...)
	admin := overloadStatusAdmin(env)
	requests := env.service.requests
	source := &overloadFeedSource{feedTestSource: newFeedTestSource(1), admin: admin}
	events := openFeedTestEvents(t, ctx, requests, source)
	feed := requests.adminFeed()
	requests.noteAdminFeed(feedStatus)
	if !waitUntil(3*time.Second, func() bool { return feed.current[adminFeedStatus].Load() != nil }) {
		t.Fatal("应构建一份状态")
	}
	collectFeedEvents(events, 300*time.Millisecond)
	version := feed.current[adminFeedStatus].Load()
	for range 3 {
		requests.noteAdminFeed(feedStatus)
		time.Sleep(150 * time.Millisecond)
	}
	if received := collectFeedEvents(events, 500*time.Millisecond)["status"]; len(received) != 0 || feed.current[adminFeedStatus].Load() != version {
		t.Fatalf("没有状态变化时不应重发状态：收到 %d 份", len(received))
	}

	key := overloadKeyOf(aistudio.PoolScopeNormal)
	env.guard.gate.Trip(key, 0)
	event := nextFeedEvent(t, events, "status", 3*time.Second)
	overload := event.Data.(api.AdminStatus).ModelOverload
	if overload == nil || len(overload.Keys) != 1 || overload.Keys[0].State != "paused" || overload.Keys[0].Partition != "normal" ||
		overload.Keys[0].Until.IsZero() || overload.Hour.Trips != 1 {
		t.Fatalf("刹车成立后应推送带键的状态：%+v", overload)
	}
	if received := collectFeedEvents(events, 1500*time.Millisecond)["status"]; len(received) != 0 {
		t.Fatalf("暂停期间没有状态变化，不应每秒推送倒计时：收到 %d 份", len(received))
	}
	env.guard.observeSuccess(aistudio.PoolScopeNormal, testRuntimeModel, switchTestIDs(1)[0], "req-feed-ok", time.Now(), overloadOriginInflight)
	event = nextFeedEvent(t, events, "status", 3*time.Second)
	if overload := event.Data.(api.AdminStatus).ModelOverload; overload == nil || len(overload.Keys) != 0 {
		t.Fatalf("解除后应推送没有键的状态：%+v", overload)
	}
}

// TestAdminModelOverloadJSONCoversFields 状态的每个字段（含嵌套的键与计数）都进 JSON：集中推送按去掉生成时刻后的 JSON 去重，没进 JSON 的
// 字段变化不会推送（与批 3 账户列表、冷却列表的逐字段比较覆盖测试同理）
func TestAdminModelOverloadJSONCoversFields(t *testing.T) {
	for _, structType := range []reflect.Type{
		reflect.TypeFor[api.AdminModelOverload](), reflect.TypeFor[api.AdminModelOverloadKey](), reflect.TypeFor[api.AdminModelOverloadHour](),
	} {
		for index := range structType.NumField() {
			field := structType.Field(index)
			zero, changed := reflect.New(structType).Elem(), reflect.New(structType).Elem()
			setNonZero(t, changed.Field(index), field.Name)
			zeroJSON, _ := json.Marshal(zero.Interface())
			changedJSON, _ := json.Marshal(changed.Interface())
			if string(zeroJSON) == string(changedJSON) {
				t.Fatalf("%s.%s 变化时 JSON 不变：集中推送会漏推", structType.Name(), field.Name)
			}
		}
	}
	field, ok := reflect.TypeFor[api.AdminStatus]().FieldByName("ModelOverload")
	if !ok || field.Tag.Get("json") != "model_overload,omitempty" {
		t.Fatalf("AdminStatus.ModelOverload 的 JSON 标签 = %q", field.Tag.Get("json"))
	}
}

// setNonZero 把字段设成非零值：嵌套结构体设它的第一个字段，切片放一个元素
func setNonZero(t *testing.T, target reflect.Value, name string) {
	t.Helper()
	switch target.Kind() {
	case reflect.String:
		target.SetString("x")
	case reflect.Bool:
		target.SetBool(true)
	case reflect.Int, reflect.Int64:
		target.SetInt(1)
	case reflect.Slice:
		target.Set(reflect.MakeSlice(target.Type(), 1, 1))
	case reflect.Pointer:
		target.Set(reflect.New(target.Type().Elem()))
	case reflect.Struct:
		if target.Type() == reflect.TypeFor[time.Time]() {
			target.Set(reflect.ValueOf(time.Unix(1, 0)))
			return
		}
		setNonZero(t, target.Field(0), name)
	default:
		t.Fatalf("字段 %s 的类型 %s 没有覆盖到", name, target.Type())
	}
}
