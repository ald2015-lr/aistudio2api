package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

func clearOtherQueueConfigEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{"OTHER_QUEUE_WAIT", "REQUEST_TIMEOUT"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
}

// TestUpdateRuntimeConfigOtherQueueWait 管理页面保存其他模型的排队上限：写入 .env；旧版页面不带这个字段时沿用现值（调小请求超时时按它封顶）；
// 0s 为关闭；无效、为负或超过请求超时返回 invalid_config；读取与保存结果总是返回这个字段；可热更新，生效配置比较包含它
func TestUpdateRuntimeConfigOtherQueueWait(t *testing.T) {
	clearAppConfigEnv(t)
	clearPrimaryConfigEnv(t)
	clearOtherQueueConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("OTHER_QUEUE_WAIT=20s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	admin := &runtimeAdmin{configPath: path, requests: newRequestRegistry(ctx)}
	load := func() time.Duration {
		t.Helper()
		saved, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		return saved.OtherQueueWait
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
	if fields["other_queue_wait"] != "30s" {
		t.Fatalf("读取配置应返回 other_queue_wait（默认 30s），实际 %v", fields["other_queue_wait"])
	}
	delete(fields, "other_queue_wait")
	legacyData, _ = json.Marshal(fields)
	var legacy api.RuntimeConfig
	if err := json.Unmarshal(legacyData, &legacy); err != nil || legacy.OtherQueueWait != "" {
		t.Fatalf("旧版页面的配置应没有这个字段: %v", err)
	}
	if _, err := admin.UpdateRuntimeConfig(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if wait := load(); wait != 20*time.Second {
		t.Fatalf("旧版页面不带这个字段时应沿用现值 20s，实际 %s", wait)
	}

	value := validRuntimeConfig()
	for _, test := range []struct {
		input string
		want  time.Duration
		text  string
	}{
		{input: "45s", want: 45 * time.Second, text: "45s"},
		{input: " 1m30s ", want: 90 * time.Second, text: "1m30s"},
		{input: "0s", want: 0, text: "0s"},
		{input: "0", want: 0, text: "0s"},
	} {
		value.OtherQueueWait = test.input
		saved, err := admin.UpdateRuntimeConfig(ctx, value)
		if err != nil || saved.OtherQueueWait != test.text {
			t.Fatalf("保存 %q 返回 %q err=%v，期望 %q", test.input, saved.OtherQueueWait, err, test.text)
		}
		if wait := load(); wait != test.want {
			t.Fatalf("保存 %q 后 .env = %s，期望 %s", test.input, wait, test.want)
		}
	}
	read, err := admin.RuntimeConfig(ctx)
	if err != nil || read.OtherQueueWait != "0s" {
		t.Fatalf("读取配置应返回 0s（关闭）: %q err=%v", read.OtherQueueWait, err)
	}

	var operation *adminOperationError
	for _, wait := range []string{"abc", "-1s", "10m", "30"} {
		value.OtherQueueWait = wait
		if _, err := admin.UpdateRuntimeConfig(ctx, value); !errors.As(err, &operation) || operation.status != http.StatusBadRequest || operation.code != "invalid_config" {
			t.Fatalf("排队上限 %q 应返回 invalid_config，实际 err=%v", wait, err)
		}
	}
	if wait := load(); wait != 0 {
		t.Fatalf("无效的保存不应改动 .env，实际 %s", wait)
	}

	// 旧版页面把请求超时调到排队上限以下：按请求超时封顶，不报页面上没有的字段无效
	if err := config.Default().Save(path); err != nil {
		t.Fatal(err)
	}
	value.OtherQueueWait = ""
	value.RequestTimeout, value.PrimaryQueueWait, value.UltraPrimaryQueueWait = "8s", "5s", "5s"
	if _, err := admin.UpdateRuntimeConfig(ctx, value); err != nil {
		t.Fatalf("旧版页面调小请求超时应能保存: %v", err)
	}
	if wait := load(); wait != 8*time.Second {
		t.Fatalf("其他模型排队上限应按请求超时封顶为 8s，实际 %s", wait)
	}

	active := config.Default()
	changed := active
	changed.OtherQueueWait = 45 * time.Second
	if liveFieldsEqual(changed, active) || requiresRebuild(changed, active) {
		t.Fatal("其他模型排队上限变化应按热更新处理")
	}
	dto := runtimeConfigDTO(changed)
	if sameDataConfig(dto, active, dataConfigOverrides{}) || !sameDataConfig(dto, changed, dataConfigOverrides{}) {
		t.Fatal("生效配置比较应包含其他模型排队上限")
	}
	dto.OtherQueueWait = ""
	if !sameDataConfig(dto, active, dataConfigOverrides{}) {
		t.Fatal("旧版页面不带这个字段时按生效值比较")
	}
}

// TestOtherQueueWaitHotReload ⑦：保存配置后其他模型排队上限立即生效（不重启生成服务）：新请求按新值，进行中的请求沿用开始时的上限；
// 改为 0 后关闭（流式首事件等待恢复默认）；变化时写一行更新日志。在 synctest 气泡里按假时钟走（保存配置写盘不推进假时钟）：
// 新请求 B 正好在 300ms、进行中的请求 A 正好在开始后 2s 以号池繁忙结束。原先按墙钟计、各留 400ms 误差，任一请求排队中或结束到
// 量用时之间停顿超过 400ms 时用时超过上限加误差，CI 上会偶发失败
func TestOtherQueueWaitHotReload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clearAppConfigEnv(t)
		clearPrimaryConfigEnv(t)
		clearOtherQueueConfigEnv(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		path := filepath.Join(t.TempDir(), ".env")
		cfg := config.Default()
		cfg.OtherQueueWait = 2 * time.Second
		// 单账号并发与 primaryBusyService 一致（为 1）：热更新会按保存的值重设并发，账号被占着时请求才会排队
		cfg.PerAccountConcurrency = 1
		if err := cfg.Save(path); err != nil {
			t.Fatal(err)
		}
		service, pool := primaryBusyService(t, nil, primaryTestA)
		release := holdLease(t, pool, primaryTestA)
		defer release()
		service.catalog = emptyCatalog{}
		service.setPrimaryModelSettings(cfg.PrimaryModels, cfg.PrimaryQueueWait, cfg.UltraPrimaryModels, cfg.UltraPrimaryQueueWait)
		service.setOtherQueueWait(cfg.OtherQueueWait)
		requests := service.requests
		admin := &runtimeAdmin{lifecycle: ctx, pool: pool, service: service, requests: requests, workers: service.workers, configPath: path, config: cfg}
		manager := &runtimeManager{
			lifecycle: ctx, configPath: path, activeManagement: cfg, requests: requests, apiKey: newAPIKeyHolder(cfg.ProxyAPIKey),
			intent: &serviceIntent{}, current: &runtimeGeneration{service: service, admin: admin, config: cfg},
		}
		if got := manager.StreamStartWait(normalPoolContext(), testRuntimeModel); got != 2*time.Second+primaryStreamStartGrace {
			t.Fatalf("流式首事件等待下限 = %s，期望 2s 加余量", got)
		}

		// 进行中的请求 A 按开始时的 2s
		type outcome struct {
			err     error
			elapsed time.Duration
		}
		first := make(chan outcome, 1)
		go func() {
			_, err, elapsed := runOtherRequest(t, service, "req-other-hot-a", 20*time.Second)
			first <- outcome{err: err, elapsed: elapsed}
		}()
		if !waitUntil(2*time.Second, func() bool { return dispatchWaiters(service) == 1 }) {
			t.Fatal("请求 A 应在排队")
		}

		value := runtimeConfigDTO(cfg)
		value.OtherQueueWait = "300ms"
		updated, err := manager.UpdateRuntimeConfig(ctx, value)
		if err != nil {
			t.Fatal(err)
		}
		if updated.ServiceRestartRequired {
			t.Fatal("其他模型排队上限热更新后不应要求重启生成服务")
		}
		if got := service.otherQueueWaitValue(); got != 300*time.Millisecond {
			t.Fatalf("保存后应立即生效，得到 %s", got)
		}
		if manager.current.config.OtherQueueWait != 300*time.Millisecond {
			t.Fatalf("热更新后生效配置 = %s", manager.current.config.OtherQueueWait)
		}
		if got := manager.StreamStartWait(normalPoolContext(), testRuntimeModel); got != 300*time.Millisecond+primaryStreamStartGrace {
			t.Fatalf("流式首事件等待下限 = %s，期望新上限加余量", got)
		}
		if !hasLogContaining(requests, "其他模型排队上限已更新并立即生效 | OTHER_QUEUE_WAIT=300ms") {
			t.Fatalf("应写一行其他模型排队上限的更新日志：%v", serviceLogMessages(requests))
		}

		// 新请求 B 按新值 300ms
		_, err, elapsed := runOtherRequest(t, service, "req-other-hot-b", 20*time.Second)
		var busy *aistudio.CapacityBusyError
		if !errors.As(err, &busy) || busy.Limit != 300*time.Millisecond || elapsed != 300*time.Millisecond {
			t.Fatalf("新请求 err=%v 用时 %s，期望按新上限 300ms 返回号池繁忙", err, elapsed)
		}
		select {
		case got := <-first:
			if !errors.As(got.err, &busy) || busy.Limit != 2*time.Second || got.elapsed != 2*time.Second {
				t.Fatalf("进行中的请求 err=%v 用时 %s，期望沿用开始时的 2s", got.err, got.elapsed)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("进行中的请求没有结束")
		}

		// 改为 0：关闭，新请求原样排到请求期限
		value.OtherQueueWait = "0s"
		if _, err := manager.UpdateRuntimeConfig(ctx, value); err != nil {
			t.Fatal(err)
		}
		if got := service.otherQueueWaitValue(); got != 0 {
			t.Fatalf("改为 0 后应关闭，得到 %s", got)
		}
		if got := manager.StreamStartWait(normalPoolContext(), testRuntimeModel); got != 0 {
			t.Fatalf("关闭后流式首事件等待下限 = %s，期望 0", got)
		}
		if !hasLogContaining(requests, "其他模型排队上限已更新并立即生效 | OTHER_QUEUE_WAIT=0（关闭，排队到 REQUEST_TIMEOUT）") {
			t.Fatalf("关闭时的更新日志应写明关闭：%v", serviceLogMessages(requests))
		}
		_, err, _ = runOtherRequest(t, service, "req-other-hot-c", 500*time.Millisecond)
		if errors.As(err, &busy) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("关闭后 err=%v，期望排到请求期限", err)
		}

		// 只保存其他设置（排队上限不变）不写这一行，但照样应用保存的值：生成服务里的值与生效配置不一致时（这里手动改成 0 模拟）随之恢复，
		// 与主用模型的设置一样每次保存都应用，不只在值变化时才设置
		value.OtherQueueWait = "2s"
		if _, err := manager.UpdateRuntimeConfig(ctx, value); err != nil {
			t.Fatal(err)
		}
		service.setOtherQueueWait(0)
		before := countLogsContaining(requests, "其他模型排队上限已更新")
		value.MinOutputTokens++
		if _, err := manager.UpdateRuntimeConfig(ctx, value); err != nil {
			t.Fatal(err)
		}
		if after := countLogsContaining(requests, "其他模型排队上限已更新"); after != before {
			t.Fatalf("排队上限没变时不应写更新日志：%d → %d", before, after)
		}
		if got := service.otherQueueWaitValue(); got != 2*time.Second {
			t.Fatalf("保存其他设置后其他模型排队上限 = %s，期望按生效配置恢复为 2s", got)
		}
	})
}

// TestOtherQueueWaitAppliedAtStartup 生成服务装配（newRuntime）时按配置应用 OTHER_QUEUE_WAIT：默认 30s，配置的非默认值同样生效，
// 流式请求写出响应头前的等待随之为上限加 5 秒。热更新只在保存时应用，启动后没有保存过设置时生效的就是这里设置的值；原先没有测试经过
// 这一行，删掉它全部测试照样通过，服务启动后实际为 0（关闭、排到 REQUEST_TIMEOUT），管理页却显示 30s
func TestOtherQueueWaitAppliedAtStartup(t *testing.T) {
	for _, test := range []struct {
		name string
		wait time.Duration
	}{
		{name: "默认", wait: config.Default().OtherQueueWait},
		{name: "非默认值", wait: 7 * time.Second},
		{name: "关闭", wait: 0},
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
			cfg.OtherQueueWait = test.wait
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
			if got := service.otherQueueWaitValue(); got != test.wait {
				t.Fatalf("启动后其他模型排队上限 = %s，期望配置的 %s", got, test.wait)
			}
			want := time.Duration(0)
			if test.wait > 0 {
				want = test.wait + primaryStreamStartGrace
			}
			if got := service.StreamStartWait(normalPoolContext(), testRuntimeModel); got != want {
				t.Fatalf("启动后其他模型的流式首事件等待下限 = %s，期望 %s", got, want)
			}
		})
	}
}

// countLogsContaining 返回运行日志里包含 fragment 的条数
func countLogsContaining(requests *requestRegistry, fragment string) int {
	count := 0
	for _, message := range serviceLogMessages(requests) {
		if strings.Contains(message, fragment) {
			count++
		}
	}
	return count
}
