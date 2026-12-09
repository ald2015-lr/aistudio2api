package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 额度试探（QUOTA_PROBE_LIMIT）的配置、热更新与启动应用（规格第 8 节）：经管理页保存写入 .env（旧版页面不带字段时沿用现值，超出 0 到 4
// 返回 400），保存后立即生效（改为 0 立即解除全部学习期与暂停、唤醒排队的请求），只在生效配置变化时写一行设置日志；启动时按配置应用

// clearQuotaProbeConfigEnv 清掉会覆盖 .env 的进程环境变量
func clearQuotaProbeConfigEnv(t *testing.T) {
	t.Helper()
	t.Setenv("QUOTA_PROBE_LIMIT", "")
	os.Unsetenv("QUOTA_PROBE_LIMIT")
}

// TestUpdateRuntimeConfigQuotaProbe 管理页面保存额度试探并发数：写入 .env；旧版页面不带这个字段时沿用现值；0 为关闭；超出范围返回 400
// invalid_config 且不改 .env；读取与保存结果总是返回这个字段；可热更新，生效配置比较包含它
func TestUpdateRuntimeConfigQuotaProbe(t *testing.T) {
	clearAppConfigEnv(t)
	clearPrimaryConfigEnv(t)
	clearOtherQueueConfigEnv(t)
	clearOverloadConfigEnv(t)
	clearQuotaProbeConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("QUOTA_PROBE_LIMIT=2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	admin := &runtimeAdmin{configPath: path, requests: newRequestRegistry(ctx)}
	load := func() int {
		t.Helper()
		saved, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return saved.QuotaProbeLimit
	}

	// 旧版页面：JSON 里没有这个字段
	legacyData, err := json.Marshal(validRuntimeConfig())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(legacyData, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["quota_probe_limit"] != float64(1) {
		t.Fatalf("读取配置应返回 quota_probe_limit（默认 1），实际 %v", fields["quota_probe_limit"])
	}
	delete(fields, "quota_probe_limit")
	legacyData, _ = json.Marshal(fields)
	var legacy api.RuntimeConfig
	if err := json.Unmarshal(legacyData, &legacy); err != nil || legacy.QuotaProbeLimit != nil {
		t.Fatalf("旧版页面的配置应没有这个字段: %v", err)
	}
	if _, err := admin.UpdateRuntimeConfig(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if limit := load(); limit != 2 {
		t.Fatalf("旧版页面不带这个字段时应沿用现值 2，实际 %d", limit)
	}

	value := validRuntimeConfig()
	for _, want := range []int{0, 4, 1, 3} {
		limit := want
		value.QuotaProbeLimit = &limit
		saved, err := admin.UpdateRuntimeConfig(ctx, value)
		if err != nil || saved.QuotaProbeLimit == nil || *saved.QuotaProbeLimit != want {
			t.Fatalf("保存 %d 返回 %v err=%v", want, saved.QuotaProbeLimit, err)
		}
		if got := load(); got != want {
			t.Fatalf("保存后 .env = %d，期望 %d", got, want)
		}
	}
	read, err := admin.RuntimeConfig(ctx)
	if err != nil || read.QuotaProbeLimit == nil || *read.QuotaProbeLimit != 3 {
		t.Fatalf("读取配置应返回 3: %v err=%v", read.QuotaProbeLimit, err)
	}

	var operation *adminOperationError
	for _, invalid := range []int{-1, 5, 100} {
		limit := invalid
		value.QuotaProbeLimit = &limit
		_, err := admin.UpdateRuntimeConfig(ctx, value)
		if !errors.As(err, &operation) || operation.status != http.StatusBadRequest || operation.code != "invalid_config" ||
			!strings.Contains(operation.message, "QUOTA_PROBE_LIMIT 必须是 0 到 4 的整数") {
			t.Fatalf("%d 应返回 400 invalid_config 并写明 QUOTA_PROBE_LIMIT，实际 err=%v", invalid, err)
		}
	}
	if limit := load(); limit != 3 {
		t.Fatalf("无效的保存不应改动 .env，实际 %d", limit)
	}

	active := config.Default()
	changed := active
	changed.QuotaProbeLimit = 0
	if liveFieldsEqual(changed, active) || requiresRebuild(changed, active) {
		t.Fatal("额度试探设置变化应按热更新处理")
	}
	dto := runtimeConfigDTO(changed)
	if dto.QuotaProbeLimit == nil || *dto.QuotaProbeLimit != 0 {
		t.Fatalf("读取配置总是返回这个字段（含 0）：%v", dto.QuotaProbeLimit)
	}
	if sameDataConfig(dto, active, dataConfigOverrides{}) || !sameDataConfig(dto, changed, dataConfigOverrides{}) {
		t.Fatal("生效配置比较应包含额度试探设置")
	}
	dto.QuotaProbeLimit = nil
	if !sameDataConfig(dto, active, dataConfigOverrides{}) {
		t.Fatal("旧版页面不带这个字段时按生效值比较")
	}
}

// TestQuotaProbeSettingsHotReload 保存后立即生效（不重启生成服务）：
//  1. 改为 0：立即解除全部学习期与暂停（返回解除数）、唤醒排队的请求，写一行“已关闭（与旧版相同） | 解除 N 个学习期或暂停”
//  2. 0 改为 1：写一行设置日志
//  3. 只保存其他设置不写设置日志，但照样应用保存的值（生成服务里的值与生效配置不一致时随之恢复）
func TestQuotaProbeSettingsHotReload(t *testing.T) {
	clearAppConfigEnv(t)
	clearPrimaryConfigEnv(t)
	clearOtherQueueConfigEnv(t)
	clearOverloadConfigEnv(t)
	clearQuotaProbeConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env := overloadEnvService(t, &overloadTransport{}, overloadIntegrationParams(), 0, 0, switchTestIDs(2)...)
	cfg := config.Default()
	cfg.OverloadRetry, cfg.OverloadPause = 0, 0
	manager := overloadHotManager(t, ctx, env, cfg)
	requests := env.service.requests
	guard := env.service.quotaProbeGuard()
	clock := newFakeClock(time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC))
	guard.now = clock.Now
	var wakes atomic.Int64
	workerWake := guard.wake
	guard.wake = func() {
		wakes.Add(1)
		workerWake()
	}
	// 启动时的值（newRuntime 应用）
	env.service.setQuotaProbeLimit(cfg.QuotaProbeLimit)
	paused := gateKey{partition: aistudio.PoolScopeNormal, model: testRuntimeModel}
	learning := gateKey{partition: aistudio.PoolScopeUltra, model: testRuntimeModel}
	for range 3 {
		guard.coldFailure(nil, paused)
	}
	guard.observeDaily(learning)
	if guard.gate.State(paused) != gatePaused || len(guard.snapshot()) != 2 {
		t.Fatalf("测试前提：一个暂停、一个学习期：%+v", guard.snapshot())
	}

	value := runtimeConfigDTO(cfg)
	save := func(limit int) {
		t.Helper()
		value.QuotaProbeLimit = &limit
		updated, err := manager.UpdateRuntimeConfig(ctx, value)
		if err != nil {
			t.Fatal(err)
		}
		if updated.ServiceRestartRequired {
			t.Fatal("额度试探设置热更新后不应要求重启生成服务")
		}
	}
	scheduling := env.service.workers.schedulingChanged()
	wakesBefore := wakes.Load()
	save(0)
	if guard.limitValue() != 0 || guard.gate.engaged.Load() || len(guard.snapshot()) != 0 || manager.current.config.QuotaProbeLimit != 0 {
		t.Fatalf("改为 0 应立即解除全部学习期与暂停：上限 %d，快照 %+v", guard.limitValue(), guard.snapshot())
	}
	if wakes.Load() <= wakesBefore {
		t.Fatal("改为 0 应唤醒排队的请求")
	}
	select {
	case <-scheduling:
	default:
		t.Fatal("唤醒应经 Worker 管理器的调度信号")
	}
	if !hasLogContaining(requests, "额度试探设置已更新并立即生效 | QUOTA_PROBE_LIMIT=0 | 已关闭（与旧版相同） | 解除 2 个学习期或暂停") {
		t.Fatalf("应写一行设置日志（带解除数）：%v", serviceLogMessages(requests))
	}

	save(1)
	if guard.limitValue() != 1 || !hasLogContaining(requests, "额度试探设置已更新并立即生效 | QUOTA_PROBE_LIMIT=1（学习期每个号池每个模型同时最多 1 个冷启动试探）") {
		t.Fatalf("0 改为 1 应立即生效并写一行：上限 %d，%v", guard.limitValue(), serviceLogMessages(requests))
	}

	before := countLogsContaining(requests, "额度试探设置已更新")
	env.service.setQuotaProbeLimit(3)
	value.MinOutputTokens++
	if _, err := manager.UpdateRuntimeConfig(ctx, value); err != nil {
		t.Fatal(err)
	}
	if after := countLogsContaining(requests, "额度试探设置已更新"); after != before {
		t.Fatalf("额度试探设置没变时不应写设置日志：%d → %d", before, after)
	}
	if guard.limitValue() != 1 {
		t.Fatalf("保存其他设置后应按生效配置恢复为 1，实际 %d", guard.limitValue())
	}
}

// TestQuotaProbeAppliedAtStartup 生成服务装配（newRuntime）时按配置应用 QUOTA_PROBE_LIMIT：默认 1，配置的其他值与关闭同样生效；
// 生成服务装配的额度试探唤醒已接到 Worker 管理器
func TestQuotaProbeAppliedAtStartup(t *testing.T) {
	for _, test := range []struct {
		name  string
		limit int
	}{
		{name: "默认", limit: config.Default().QuotaProbeLimit},
		{name: "非默认值", limit: 3},
		{name: "关闭", limit: 0},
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
			cfg.QuotaProbeLimit = test.limit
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
			guard := service.quotaProbeGuard()
			if guard != service.quotaProbe || guard.limitValue() != test.limit || guard.wake == nil {
				t.Fatalf("启动后上限 = %d，期望配置的 %d（唤醒已接上=%t）", guard.limitValue(), test.limit, guard.wake != nil)
			}
			if test.limit == 1 && countLogsContaining(requests, "额度试探设置已更新") != 0 {
				t.Fatal("启动时静默应用，不写设置日志")
			}
		})
	}
	if config.Default().QuotaProbeLimit != 1 {
		t.Fatal("默认值应为 1")
	}
}
