package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// bootTestCounts 为假实例的计数：StopService、StartService（与最近一次收到的 ctx）、取消生命周期与关闭的次数
type bootTestCounts struct {
	stops, starts, canceled, closed atomic.Int32
	mu                              sync.Mutex
	startCtx                        context.Context
}

// lastStartCtx 返回 StartService 最近一次收到的 ctx
func (counts *bootTestCounts) lastStartCtx() context.Context {
	counts.mu.Lock()
	defer counts.mu.Unlock()
	return counts.startCtx
}

// bootTestAdmin 为带计数的假管理端（写法同 restartTestAdmin）：entered 不为 nil 时 StartService 发信号后阻塞到 ctx 结束，
// 模拟启动进行中、与真实实现一样按取消返回 STOPPED、不报错
type bootTestAdmin struct {
	api.AdminService
	state   *atomic.Value
	counts  *bootTestCounts
	entered chan struct{}
}

func (admin *bootTestAdmin) Status(context.Context) (api.AdminStatus, error) {
	return api.AdminStatus{State: admin.state.Load().(string)}, nil
}

func (admin *bootTestAdmin) StopService(context.Context) (api.AdminStatus, error) {
	admin.counts.stops.Add(1)
	admin.state.Store("STOPPED")
	return api.AdminStatus{State: "STOPPED"}, nil
}

func (admin *bootTestAdmin) StartService(ctx context.Context) (api.AdminStatus, error) {
	admin.counts.starts.Add(1)
	admin.counts.mu.Lock()
	admin.counts.startCtx = ctx
	admin.counts.mu.Unlock()
	if admin.entered != nil {
		close(admin.entered)
		<-ctx.Done()
		return api.AdminStatus{State: "STOPPED"}, nil
	}
	admin.state.Store("RUNNING")
	return api.AdminStatus{State: "RUNNING"}, nil
}

// bootTestGeneration 返回带计数的假实例（写法同 restartTestGeneration 与 TestStartServiceInstallsGeneration 的 track）
func bootTestGeneration(state string, cfg config.Config) (*runtimeGeneration, *bootTestAdmin) {
	value := &atomic.Value{}
	value.Store(state)
	counts := &bootTestCounts{}
	admin := &bootTestAdmin{state: value, counts: counts}
	return &runtimeGeneration{
		service: restartTestService{state: value}, admin: admin, config: cfg,
		lifecycleCancel: func() { counts.canceled.Add(1) },
		closeRuntime: func() error {
			counts.closed.Add(1)
			return nil
		},
	}, admin
}

// clearBootConfigEnv 清掉全部配置键的进程环境变量（进程环境变量优先于 .env）：测试改 .env 的结果与运行环境无关
func clearBootConfigEnv(t *testing.T) {
	t.Helper()
	clearAppConfigEnv(t)
	for _, key := range clusterOffConfigKeys {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
}

// bootTestEnv 为手工构造的管理器：当前实例就是记下的初始实例（STOPPED），配置为临时 .env 读回的配置；factory 每次返回一个新的
// STOPPED 假实例
type bootTestEnv struct {
	t       *testing.T
	ctx     context.Context
	path    string
	loaded  config.Config
	manager *runtimeManager
	boot    *runtimeGeneration
	admin   *bootTestAdmin
	mu      sync.Mutex
	built   []*bootTestAdmin
}

// newBootTestEnv 写出 .env（edit 可改写配置）并读回，构造管理器并记下初始实例
func newBootTestEnv(t *testing.T, edit func(*config.Config)) *bootTestEnv {
	t.Helper()
	clearBootConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	path := filepath.Join(t.TempDir(), ".env")
	cfg := config.Default()
	if edit != nil {
		edit(&cfg)
	}
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	env := &bootTestEnv{t: t, ctx: ctx, path: path, loaded: loaded}
	env.boot, env.admin = bootTestGeneration("STOPPED", loaded)
	env.manager = &runtimeManager{
		lifecycle: ctx, requests: newRequestRegistry(ctx), intent: &serviceIntent{}, configPath: path,
		activeManagement: loaded, apiKey: newAPIKeyHolder(loaded.ProxyAPIKey), current: env.boot,
		factory: func(_ context.Context, _ context.Context, next config.Config, _ *requestRegistry) (*runtimeGeneration, error) {
			generation, admin := bootTestGeneration("STOPPED", next)
			env.mu.Lock()
			env.built = append(env.built, admin)
			env.mu.Unlock()
			return generation, nil
		},
	}
	env.manager.ultraExclusive.Store(loaded.UltraExclusive)
	env.manager.streamDataHeartbeat.Store(loaded.StreamDataHeartbeat)
	env.manager.omniIgnoreSystemPrompt.Store(loaded.OmniIgnoreSystemPrompt)
	media := loaded.Media.Normalized()
	env.manager.media.Store(&media)
	env.manager.boot = &bootGeneration{generation: env.boot, config: loaded}
	return env
}

// saveEnv 改写 .env：edit 在读回的配置上修改后整体保存
func (env *bootTestEnv) saveEnv(edit func(*config.Config)) {
	env.t.Helper()
	cfg := env.loaded
	edit(&cfg)
	if err := cfg.Save(env.path); err != nil {
		env.t.Fatal(err)
	}
}

// setEnvLine 把 .env 里 key 的那一行改为 key=value（没有时追加），用于写入 Save 不会写出的无效值
func (env *bootTestEnv) setEnvLine(key, value string) {
	env.t.Helper()
	content, err := os.ReadFile(env.path)
	if err != nil {
		env.t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(content), "\n"), "\n")
	replaced := false
	for index, line := range lines {
		if strings.HasPrefix(line, key+"=") {
			lines[index] = key + "=" + value
			replaced = true
		}
	}
	if !replaced {
		lines = append(lines, key+"="+value)
	}
	if err := os.WriteFile(env.path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		env.t.Fatal(err)
	}
}

// builtCount 返回 factory 被调用的次数
func (env *bootTestEnv) builtCount() int {
	env.mu.Lock()
	defer env.mu.Unlock()
	return len(env.built)
}

// bootTestOutcome 为一次启动调用之后可比较的结果（autoStartService 与 StartService 在同样条件下比较）
type bootTestOutcome struct {
	built                           int
	stops, starts, canceled, closed int32
	replaced                        bool
	nextStarts                      int32
	state                           string
	err                             string
	bootCleared, cancelCleared      bool
	running                         bool
}

// outcome 汇总一次启动调用的结果
func (env *bootTestEnv) outcome(status api.AdminStatus, err error) bootTestOutcome {
	env.t.Helper()
	result := bootTestOutcome{
		built: env.builtCount(), state: status.State, running: env.manager.intent.running.Load(),
		stops: env.admin.counts.stops.Load(), starts: env.admin.counts.starts.Load(),
		canceled: env.admin.counts.canceled.Load(), closed: env.admin.counts.closed.Load(),
	}
	if err != nil {
		result.err = err.Error()
	}
	env.manager.mu.RLock()
	current := env.manager.current
	result.bootCleared = env.manager.boot == nil
	result.cancelCleared = env.manager.startCancel == nil
	env.manager.mu.RUnlock()
	result.replaced = current != env.boot
	if admin, ok := current.admin.(*bootTestAdmin); ok && result.replaced {
		result.nextStarts = admin.counts.starts.Load()
	}
	return result
}

// expectReused 断言初始实例被直接启动：没有装配、没有停止、没有取消与关闭，当前实例不变，启动用的是新的 launchCtx 且已随启动结束取消
func (env *bootTestEnv) expectReused(result bootTestOutcome) {
	env.t.Helper()
	want := bootTestOutcome{starts: 1, state: "RUNNING", bootCleared: true, cancelCleared: true, running: true}
	if result != want {
		env.t.Fatalf("应直接启动初始实例：%+v，期望 %+v", result, want)
	}
	received := env.admin.counts.lastStartCtx()
	if received == nil || received == env.ctx || received.Err() == nil {
		env.t.Fatalf("初始实例的 StartService 应收到由 manager.lifecycle 派生、启动结束后已取消的 launchCtx：%v", received)
	}
}

// expectRebuilt 断言照旧重建：装配 1 次，初始实例先停止 1 次，再取消生命周期、关闭（Close 里再取消一次，共 2 次）各 1 次，
// 当前实例换成新实例并启动
func (env *bootTestEnv) expectRebuilt(result bootTestOutcome) {
	env.t.Helper()
	want := bootTestOutcome{
		built: 1, stops: 1, canceled: 2, closed: 1, replaced: true, nextStarts: 1, state: "RUNNING",
		bootCleared: true, cancelCleared: true, running: true,
	}
	if result != want {
		env.t.Fatalf("应照旧停止并重新装配：%+v，期望 %+v", result, want)
	}
}

// TestAutoStartStartsBootGeneration AUTO_START 的自动启动在初始实例还没启动或停止过、配置没变时直接启动它：不装配、不停止、
// 不换实例，启动用新的 launchCtx（与重建时一样记为 startCancel，结束后清掉）；之后再启动走运行中的分支，仍不装配
func TestAutoStartStartsBootGeneration(t *testing.T) {
	env := newBootTestEnv(t, nil)
	status, err := env.manager.autoStartService(env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	env.expectReused(env.outcome(status, err))

	status, err = env.manager.autoStartService(env.ctx)
	if err != nil || status.State != "RUNNING" {
		t.Fatalf("再次启动：state=%q err=%v", status.State, err)
	}
	if built, starts := env.builtCount(), env.admin.counts.starts.Load(); built != 0 || starts != 2 ||
		env.admin.counts.lastStartCtx() != env.ctx {
		t.Fatalf("运行中再次启动应走运行中的分支（不装配、用调用方的 ctx）：装配 %d 次，启动 %d 次", built, starts)
	}
}

// TestAutoStartRebuildsWhenConfigChanged 自动启动在配置与装配时不同（热更新字段、需要重建的字段、实例配置已被热更新改写、
// 装配之后保存了热更新字段、.env 已改出致命错误）时照旧停止并重新装配，结果与同样条件下调 StartService 相同；只差 --listen，或进程级设置已被并发的保存改过时
// 照常直接启动，并且不写 current.config、不按读到的配置盖回进程级设置
func TestAutoStartRebuildsWhenConfigChanged(t *testing.T) {
	rebuilds := []struct {
		name    string
		prepare func(env *bootTestEnv)
		failed  bool
	}{
		{name: "热更新字段 WARM_WORKER_LIMIT", prepare: func(env *bootTestEnv) {
			env.saveEnv(func(cfg *config.Config) { cfg.WarmWorkerLimit++ })
		}},
		{name: "需要重建的字段 PROXY", prepare: func(env *bootTestEnv) {
			env.saveEnv(func(cfg *config.Config) { cfg.Proxy = "http://127.0.0.1:8080" })
		}},
		{name: "实例配置已被热更新改写", prepare: func(env *bootTestEnv) {
			env.boot.config.WarmWorkerLimit++
		}},
		{name: "装配之后保存了热更新字段", prepare: func(env *bootTestEnv) {
			// 自动启动之前在管理页保存：.env 与实例配置都已是新值（applyLiveFields 写 current.config），只有装配时的配置是旧值，
			// 只能靠与 boot.config 的比较退回重建
			env.saveEnv(func(cfg *config.Config) { cfg.WarmWorkerLimit++ })
			env.boot.config.WarmWorkerLimit++
			reloaded, err := env.manager.loadServiceConfig()
			if err != nil || !sameServiceConfig(reloaded, env.boot.config) ||
				sameServiceConfig(reloaded, env.manager.boot.config) {
				env.t.Fatalf("用例应只与装配时的配置不同：err=%v", err)
			}
		}},
		{name: "AUTO_START=maybe", failed: true, prepare: func(env *bootTestEnv) {
			env.setEnvLine("AUTO_START", "maybe")
		}},
	}
	for _, test := range rebuilds {
		t.Run(test.name, func(t *testing.T) {
			auto := newBootTestEnv(t, nil)
			test.prepare(auto)
			status, err := auto.manager.autoStartService(auto.ctx)
			got := auto.outcome(status, err)

			user := newBootTestEnv(t, nil)
			test.prepare(user)
			status, err = user.manager.StartService(user.ctx)
			want := user.outcome(status, err)
			if got != want {
				t.Fatalf("自动启动与 StartService 结果不同：%+v，StartService %+v", got, want)
			}
			if !test.failed {
				auto.expectRebuilt(got)
				return
			}
			// 读配置失败：与原先相同，先停止初始实例，再返回读配置的错误，不装配、不取消也不关闭初始实例
			if got.err == "" || !strings.Contains(got.err, "AUTO_START") || got.built != 0 || got.stops != 1 ||
				got.canceled != 0 || got.closed != 0 || got.replaced || !got.bootCleared || !got.cancelCleared {
				t.Fatalf("读配置失败时应停止初始实例并返回同一个错误：%+v", got)
			}
		})
	}

	t.Run("只差 --listen", func(t *testing.T) {
		env := newBootTestEnv(t, nil)
		const listen = "127.0.0.1:18080"
		env.manager.boot.config.ListenAddr = listen
		env.boot.config.ListenAddr = listen
		status, err := env.manager.autoStartService(env.ctx)
		if err != nil {
			t.Fatal(err)
		}
		env.expectReused(env.outcome(status, err))
		if env.boot.config.ListenAddr != listen {
			t.Fatalf("直接启动不应改写实例配置：ListenAddr=%q", env.boot.config.ListenAddr)
		}
	})
	t.Run("进程级设置已被并发的保存改过", func(t *testing.T) {
		env := newBootTestEnv(t, nil)
		changed := !env.loaded.UltraExclusive
		env.manager.ultraExclusive.Store(changed)
		status, err := env.manager.autoStartService(env.ctx)
		if err != nil {
			t.Fatal(err)
		}
		env.expectReused(env.outcome(status, err))
		if env.manager.activeUltraExclusive() != changed {
			t.Fatal("直接启动不应按较早读到的配置盖回进程级设置")
		}
	})
}

// TestBootClearedByStopStartInstall 初始实例只给第一次启动尝试：停止、用户启动、监督器重启、换实例之后都照旧重建；
// 没有记下初始实例时自动启动与 StartService 相同、只读一次 .env；进程开始退出后不启动也不装配
func TestBootClearedByStopStartInstall(t *testing.T) {
	t.Run("先停止", func(t *testing.T) {
		env := newBootTestEnv(t, nil)
		if _, err := env.manager.StopService(env.ctx); err != nil {
			t.Fatal(err)
		}
		if env.manager.boot != nil {
			t.Fatal("StopService 应清除初始实例")
		}
		status, err := env.manager.autoStartService(env.ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := env.outcome(status, err)
		// 手动停止本身调了一次初始实例的 StopService
		if got.stops != 2 || got.built != 1 || !got.replaced || got.canceled != 2 || got.closed != 1 || got.nextStarts != 1 {
			t.Fatalf("停止之后的自动启动应照旧重建：%+v", got)
		}
	})
	t.Run("用户先启动", func(t *testing.T) {
		env := newBootTestEnv(t, nil)
		status, err := env.manager.StartService(env.ctx)
		if err != nil {
			t.Fatal(err)
		}
		env.expectRebuilt(env.outcome(status, err))
		// 自动启动随后到达：新实例已在运行，走运行中的分支
		if _, err := env.manager.autoStartService(env.ctx); err != nil || env.builtCount() != 1 {
			t.Fatalf("用户启动之后的自动启动不应再装配：err=%v 装配 %d 次", err, env.builtCount())
		}
	})
	t.Run("监督器重启", func(t *testing.T) {
		env := newBootTestEnv(t, nil)
		env.manager.intent.running.Store(true)
		status, err := env.manager.startService(env.ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		env.expectRebuilt(env.outcome(status, err))
	})
	t.Run("换上另一个实例", func(t *testing.T) {
		env := newBootTestEnv(t, nil)
		other, otherAdmin := bootTestGeneration("STOPPED", env.loaded)
		env.manager.installGeneration(other)
		if env.manager.boot != nil {
			t.Fatal("installGeneration 应清除初始实例")
		}
		if _, err := env.manager.autoStartService(env.ctx); err != nil {
			t.Fatal(err)
		}
		if env.builtCount() != 1 || otherAdmin.counts.stops.Load() != 1 || otherAdmin.counts.closed.Load() != 1 ||
			env.manager.generation() == other {
			t.Fatalf("换过实例之后的自动启动应照旧重建：装配 %d 次，被换下的实例停止 %d 次、关闭 %d 次",
				env.builtCount(), otherAdmin.counts.stops.Load(), otherAdmin.counts.closed.Load())
		}
	})
	t.Run("没有记下初始实例", func(t *testing.T) {
		auto := newBootTestEnv(t, nil)
		auto.manager.boot = nil
		status, err := auto.manager.autoStartService(auto.ctx)
		got := auto.outcome(status, err)
		user := newBootTestEnv(t, nil)
		user.manager.boot = nil
		status, err = user.manager.StartService(user.ctx)
		if want := user.outcome(status, err); got != want {
			t.Fatalf("没有初始实例时自动启动应与 StartService 相同：%+v，StartService %+v", got, want)
		}
		auto.expectRebuilt(got)
		// 只读一次 .env：.env 有效、读到就会返回 true；没有初始实例或不是自动启动时 reloadForBoot 不读文件
		probe := newBootTestEnv(t, nil)
		probe.manager.boot = nil
		if _, ok := probe.manager.reloadForBoot(true); ok {
			t.Fatal("没有初始实例时 reloadForBoot 不应读配置")
		}
		probe.manager.boot = &bootGeneration{generation: probe.boot, config: probe.loaded}
		if _, ok := probe.manager.reloadForBoot(false); ok {
			t.Fatal("不是自动启动时 reloadForBoot 不应读配置")
		}
		if reloaded, ok := probe.manager.reloadForBoot(true); !ok || !sameServiceConfig(reloaded, probe.loaded) {
			t.Fatal("自动启动、初始实例还在时 reloadForBoot 应按启动规则读到同一份配置")
		}
	})
	t.Run("进程开始退出", func(t *testing.T) {
		env := newBootTestEnv(t, nil)
		env.manager.beginShutdown()
		status, err := env.manager.autoStartService(env.ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := env.outcome(status, err)
		if got.built != 0 || got.starts != 0 || got.stops != 0 || got.replaced || !got.bootCleared || got.state != "STOPPED" {
			t.Fatalf("退出期间的自动启动应放弃、不装配，初始实例被用掉：%+v", got)
		}
	})
}

// TestAutoStartBootStopDuringStart 直接启动初始实例进行中按了停止：StopService 取消这次启动的 launchCtx（与重建时相同），
// 期望状态改为停止、startCancel 清掉，不装配
func TestAutoStartBootStopDuringStart(t *testing.T) {
	env := newBootTestEnv(t, nil)
	entered := make(chan struct{})
	env.admin.entered = entered
	done := make(chan startCallResult, 1)
	go func() {
		status, err := env.manager.autoStartService(env.ctx)
		done <- startCallResult{status, err}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("初始实例没有开始启动")
	}
	launchCtx := env.admin.counts.lastStartCtx()
	if launchCtx.Err() != nil {
		t.Fatal("停止之前 launchCtx 不应已取消")
	}
	if _, err := env.manager.StopService(env.ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatal(result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("停止没有取消直接启动的初始实例")
	}
	if launchCtx.Err() == nil || env.manager.intent.running.Load() || env.builtCount() != 0 {
		t.Fatalf("停止应取消 launchCtx、期望状态为停止、不装配：launchCtx=%v running=%t 装配 %d 次",
			launchCtx.Err(), env.manager.intent.running.Load(), env.builtCount())
	}
	env.manager.mu.RLock()
	cancelCleared, current := env.manager.startCancel == nil, env.manager.current
	env.manager.mu.RUnlock()
	if !cancelCleared || current != env.boot {
		t.Fatalf("启动结束后应清掉 startCancel、当前实例不变：startCancel 已清=%t", cancelCleared)
	}
}

// bootConfigLeaf 为 config.Config 的一个可改的导出字段（嵌套结构体展开到子字段）
type bootConfigLeaf struct {
	name  string
	index []int
}

// bootConfigLeaves 列出 typ 的全部导出字段，嵌套结构体逐个子字段列出
func bootConfigLeaves(typ reflect.Type, prefix string, index []int) []bootConfigLeaf {
	var leaves []bootConfigLeaf
	for position := range typ.NumField() {
		field := typ.Field(position)
		if !field.IsExported() {
			continue
		}
		path := append(slices.Clone(index), position)
		if field.Type.Kind() == reflect.Struct {
			leaves = append(leaves, bootConfigLeaves(field.Type, prefix+field.Name+".", path)...)
			continue
		}
		leaves = append(leaves, bootConfigLeaf{name: prefix + field.Name, index: path})
	}
	return leaves
}

// mutateBootConfigLeaf 改一个字段：字符串加字符、布尔取反、整数与时长加一、浮点加 0.5、切片追加一项
func mutateBootConfigLeaf(t *testing.T, name string, value reflect.Value) {
	t.Helper()
	switch value.Kind() {
	case reflect.String:
		value.SetString(value.String() + "x")
	case reflect.Bool:
		value.SetBool(!value.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		value.SetInt(value.Int() + 1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		value.SetUint(value.Uint() + 1)
	case reflect.Float32, reflect.Float64:
		value.SetFloat(value.Float() + 0.5)
	case reflect.Slice:
		value.Set(reflect.Append(value, reflect.Zero(value.Type().Elem())))
	default:
		// map、指针、函数等字段要先确认 reflect.DeepEqual 对它有意义，再在这里补上改法
		t.Fatalf("配置字段 %s 的类型 %s 没有对应的改法", name, value.Type())
	}
}

// bootSampleEnv 为同一份 .env 连续读两次用的内容：模型列表、媒体设置、IP 池设置，以及一个非致命的无效值（峰值小于常驻数）
const bootSampleEnv = `AISTUDIO_AUTH_STATES=auth
PRIMARY_MODELS=gemini-a, gemini-b
ULTRA_ONLY_MODELS=gemini-u
PAID_ONLY_MODELS=gemini-p
DOWNGRADE_GUARD_MODELS=gemini-a
MEDIA_OUTPUT=url
MEDIA_BASE_URL=https://media.example.com
MEDIA_RETENTION=48h
PROXY_POOL_MODE=static
PROXY_POOL_URL=http://127.0.0.1:20001
PROXY_POOL_PORT_START=20001
PROXY_POOL_PORT_END=20003
PROXY_POOL_FIXED=true
WARM_WORKER_LIMIT=5
MAX_ACTIVE_WORKERS=2
WAA_BACKEND=go
`

// TestSameServiceConfigFields sameServiceConfig 逐字段比较、只不比 ListenAddr：改任一导出字段（含嵌套结构体的子字段）都判为不同，
// 只改 ListenAddr 判为相同；同一份 .env 读两次判为相同（配置读取里没有随时间或随机变化的字段）；命令行 --auth/--proxy/--listen
// 启动时的初始配置与自动启动按启动规则重新读取的配置判为相同（复用在实际运行中会发生）
func TestSameServiceConfigFields(t *testing.T) {
	clearBootConfigEnv(t)
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte(bootSampleEnv), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Invalid) == 0 || len(first.PrimaryModels) != 2 || first.ProxyPool.Mode != config.ProxyPoolStatic {
		t.Fatalf("测试前提：.env 应读出无效值、模型列表与 IP 池设置：%+v", first)
	}
	if !sameServiceConfig(first, second) {
		t.Fatal("同一份 .env 连续读两次应判为相同")
	}

	leaves := bootConfigLeaves(reflect.TypeFor[config.Config](), "", nil)
	names := make(map[string]bool, len(leaves))
	for _, leaf := range leaves {
		names[leaf.name] = true
		mutated := first
		mutateBootConfigLeaf(t, leaf.name, reflect.ValueOf(&mutated).Elem().FieldByIndex(leaf.index))
		same := sameServiceConfig(first, mutated) || sameServiceConfig(mutated, first)
		if leaf.name == "ListenAddr" {
			if !same {
				t.Fatal("只改 ListenAddr 应判为相同")
			}
			continue
		}
		if same {
			t.Fatalf("改了 %s 应判为不同", leaf.name)
		}
	}
	for _, name := range []string{"ListenAddr", "Invalid", "ProxyPool.Mode", "ProxyPool.Fixed", "DowngradeGuard.Models",
		"DowngradeGuard.SpeedThreshold", "Media.Retention", "Media.MaxBytes", "AutoStart"} {
		if !names[name] {
			t.Fatalf("字段 %s 没有逐个改到：%v", name, names)
		}
	}

	initial, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	options, err := parseFlags([]string{"--auth", "auth2", "--proxy", "http://127.0.0.1:8080", "--listen", "127.0.0.1:18080"}, &initial)
	if err != nil {
		t.Fatal(err)
	}
	manager := &runtimeManager{configPath: path, overrides: options.overrides}
	reloaded, err := manager.loadServiceConfig()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ListenAddr == initial.ListenAddr || reloaded.AuthStates != "auth2" || reloaded.Proxy != initial.Proxy {
		t.Fatalf("测试前提：--listen 不套用、--auth/--proxy 套用：listen %q/%q auth %q proxy %q/%q",
			reloaded.ListenAddr, initial.ListenAddr, reloaded.AuthStates, reloaded.Proxy, initial.Proxy)
	}
	if !sameServiceConfig(reloaded, initial) {
		t.Fatal("命令行启动的初始配置与自动启动重新读取的配置应判为相同")
	}
}

// bootWorkDir 切换到工作目录 dir（与 newClusterOffEnv 相同的隔离）：配置键的进程环境变量全部清掉，模型目录缓存按生产的相对路径
// runtime/model-catalogs 放进工作目录，停用原因换成新的
func bootWorkDir(t *testing.T, dir string) {
	t.Helper()
	clearBootConfigEnv(t)
	t.Chdir(dir)
	previousCacheDir := catalogCacheDir
	catalogCacheDir = filepath.Join("runtime", "model-catalogs")
	t.Cleanup(func() { catalogCacheDir = previousCacheDir })
	isolateDisableNotes(t)
}

// writeBootDisableNotes 把 ids 全部记为手动停用（auth/.disable-reasons.json）：启动时保持停用，不验证、不同步模型目录，不发上游请求
func writeBootDisableNotes(t *testing.T, ids []string) {
	t.Helper()
	notes := make(map[string]disableNote, len(ids))
	for _, id := range ids {
		notes[id] = disableNote{Reason: "测试：手动停用", At: clusterOffFileTime}
	}
	data, err := json.MarshalIndent(notes, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("auth", disableNotesFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// newBootManager 在当前工作目录按 cfg 写 .env、读回并经 newRuntimeManager 装配（与 runCommand 相同的配置路径）；
// 返回的关闭函数按进程退出的顺序关闭（只关一次，测试结束时兜底再调）
func newBootManager(t *testing.T, cfg config.Config) (*runtimeManager, func()) {
	t.Helper()
	if err := cfg.Save(".env"); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(".env")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	lifecycle, stop := context.WithCancel(ctx)
	manager, err := newRuntimeManager(ctx, lifecycle, ".env", loaded, dataConfigOverrides{})
	if err != nil {
		stop()
		cancel()
		t.Fatal(err)
	}
	initial := manager.generation().admin.(*runtimeAdmin)
	closed := false
	closeManager := func() {
		if closed {
			return
		}
		closed = true
		manager.beginShutdown()
		stop()
		current := manager.generation().admin.(*runtimeAdmin)
		if err := manager.Close(); err != nil {
			t.Error(err)
		}
		initial.pool.WaitBackground()
		current.pool.WaitBackground()
		manager.requests.waitConsole(consoleFlushWait)
		cancel()
	}
	t.Cleanup(closeManager)
	return manager, closeManager
}

// countFactory 给 manager.factory 包一层计数（此时期望状态不是运行，监督器不会读它）
func countFactory(manager *runtimeManager) *atomic.Int32 {
	var built atomic.Int32
	factory := manager.factory
	manager.factory = func(launchCtx, parent context.Context, cfg config.Config, requests *requestRegistry) (*runtimeGeneration, error) {
		built.Add(1)
		return factory(launchCtx, parent, cfg, requests)
	}
	return &built
}

// bootLogs 返回已记录的运行日志（含来源与时刻）
func bootLogs(requests *requestRegistry) []api.AdminLog {
	requests.mu.Lock()
	defer requests.mu.Unlock()
	return slices.Clone(requests.logs)
}

// countBootLogs 返回以 prefix 开头的运行日志行数
func countBootLogs(requests *requestRegistry, prefix string) int {
	count := 0
	for _, entry := range bootLogs(requests) {
		if strings.HasPrefix(entry.Message, prefix) {
			count++
		}
	}
	return count
}

// TestNewRuntimeManagerAutoStartAssemblesOnce 经 newRuntimeManager 构造（AUTO_START=true）后自动启动：只有一段“运行时装配”，
// “自动启动生成服务”之后的第一条生成服务生命周期日志就是“生成服务启动 | 1/2”，中间没有停止；停止后再启动照旧重新装配。
// AUTO_START=false 时不记下初始实例
func TestNewRuntimeManagerAutoStartAssemblesOnce(t *testing.T) {
	t.Run("AUTO_START=true", func(t *testing.T) {
		bootWorkDir(t, t.TempDir())
		ids := []string{"boot-a@example.com", "boot-b@example.com"}
		for _, id := range ids {
			writeClusterOffAccount(t, id)
		}
		writeBootDisableNotes(t, ids)
		cfg := config.Default()
		cfg.AuthStates = "auth"
		cfg.WAABackend = config.WAABackendGo
		cfg.AutoStart = true
		manager, _ := newBootManager(t, cfg)
		initial := manager.generation()
		manager.mu.RLock()
		recorded := manager.boot != nil && manager.boot.generation == initial
		manager.mu.RUnlock()
		if !recorded {
			t.Fatal("AUTO_START=true 时应记下初始实例")
		}
		built := countFactory(manager)
		ctx := context.Background()

		runAutoStart(ctx, manager)
		// 立即停止：监督器约 7 秒后才会重试，停止之后不再重试
		if _, err := manager.StopService(ctx); err != nil {
			t.Fatal(err)
		}
		if built.Load() != 0 || manager.generation() != initial {
			t.Fatalf("自动启动应直接启动初始实例：装配 %d 次，当前实例已更换=%t", built.Load(), manager.generation() != initial)
		}
		if count := countBootLogs(manager.requests, "运行时装配 | 1/3"); count != 1 {
			t.Fatalf("“运行时装配 | 1/3”应只有 1 行，实际 %d 行：%q", count, serviceLogMessages(manager.requests))
		}
		logs := bootLogs(manager.requests)
		auto := slices.IndexFunc(logs, func(entry api.AdminLog) bool { return entry.Message == "自动启动生成服务 | AUTO_START=true" })
		failed := slices.IndexFunc(logs, func(entry api.AdminLog) bool {
			return entry.Message == "自动启动未成功 | 没有可用账户 | 稍后自动重试"
		})
		if auto < 0 || failed < auto {
			t.Fatalf("缺少自动启动与“没有可用账户”的日志：%q", serviceLogMessages(manager.requests))
		}
		var lifecycleLines []string
		for _, entry := range logs[auto+1 : failed] {
			if entry.Source == "service" && (strings.HasPrefix(entry.Message, "生成服务") || strings.HasPrefix(entry.Message, "运行时装配")) {
				lifecycleLines = append(lifecycleLines, entry.Message)
			}
		}
		if len(lifecycleLines) == 0 || !strings.HasPrefix(lifecycleLines[0], "生成服务启动 | 1/2") {
			t.Fatalf("“自动启动生成服务”之后的第一条生成服务日志应为“生成服务启动 | 1/2”：%q", lifecycleLines)
		}
		for _, line := range lifecycleLines {
			if strings.HasPrefix(line, "生成服务停止 | Worker=") || strings.HasPrefix(line, "运行时装配") {
				t.Fatalf("直接启动不应停止或重新装配：%q", lifecycleLines)
			}
		}

		// 停止之后再启动照旧重新装配
		if _, err := manager.StartService(ctx); err == nil {
			t.Fatal("没有可用账户时启动应失败")
		}
		if _, err := manager.StopService(ctx); err != nil {
			t.Fatal(err)
		}
		if count := countBootLogs(manager.requests, "运行时装配 | 1/3"); built.Load() != 1 || count != 2 || manager.generation() == initial {
			t.Fatalf("停止之后再启动应重新装配：装配 %d 次，“运行时装配 | 1/3” %d 行", built.Load(), count)
		}
	})
	t.Run("AUTO_START=false", func(t *testing.T) {
		bootWorkDir(t, t.TempDir())
		ids := []string{"boot-a@example.com"}
		writeClusterOffAccount(t, ids[0])
		writeBootDisableNotes(t, ids)
		cfg := config.Default()
		cfg.AuthStates = "auth"
		cfg.WAABackend = config.WAABackendGo
		cfg.AutoStart = false
		manager, _ := newBootManager(t, cfg)
		manager.mu.RLock()
		recorded := manager.boot != nil
		manager.mu.RUnlock()
		if recorded {
			t.Fatal("AUTO_START=false 时不应记下初始实例")
		}
	})
}

// waitBootLog 等运行日志里出现以 prefix 开头的一行（最多 30 秒）
func waitBootLog(t *testing.T, requests *requestRegistry, prefix string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for countBootLogs(requests, prefix) == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("没有等到“%s”：%q", prefix, serviceLogMessages(requests))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestBootRecordsReuploadSurvivesAutoStart 服务停止期间重新上传的 403 账户（自动验证关闭）：初始实例装配时按重新上传处理，
// 处理记录只在它的内存里、经 2 秒合并保存才写进 .onboarding.json。自动启动直接启动初始实例，对外服务的实例保留这条记录。
// 同一测试里另跑一遍 StartService（改前自动启动走的路径：停止、重新装配、换实例），只记录新实例看到的结果、不断言
func TestBootRecordsReuploadSurvivesAutoStart(t *testing.T) {
	const id = "reupload@example.com"
	for _, variant := range []struct {
		name string
		auto bool
	}{
		{name: "自动启动", auto: true},
		{name: "StartService（改前的路径）", auto: false},
	} {
		t.Run(variant.name, func(t *testing.T) {
			bootWorkDir(t, t.TempDir())
			const root = "auth"
			createAccounts(t, root, id)
			stoppedRun(t, root, authFileStampsPath(), func(admin *runtimeAdmin) {
				if err := admin.pool.MarkCooldownIfGeneration(id, testRuntimeModel, admin.pool.ModelAccessGeneration(id), time.Now(),
					time.Now().Add(forbiddenModelRepeatCooldown), forbiddenModelReasonPrefix+"The caller does not have permission"); err != nil {
					t.Fatal(err)
				}
				admin.service.recordPermissionDenied(id, testRuntimeModel, aistudio.ChannelPlayground, "The caller does not have permission", time.Now(), nil)
			})
			if _, err := os.Stat(authFileStampsPath()); err != nil {
				t.Fatalf("测试前提：上一次运行关闭时应写出认证文件记录：%v", err)
			}
			// 同一会话重新导出（登录签名不变）：只有对照记录才认得出是重新上传
			rewriteStopped(t, root, id, func(state aistudio.StorageState) aistudio.StorageState {
				return withCookie(state, "NID", "user-browser")
			})
			// 自动验证关闭、账户已有基线记录：按重新上传处理时只写处理记录（2 秒合并保存），不起浏览器
			onboarding, err := json.MarshalIndent(onboardFile{
				Version: 1, Policy: api.OnboardingPolicy{AutoVerify: false, AutoEnable: true, BatchSize: 10, Concurrency: 3},
				Accounts: map[string]onboardRecord{id: {Result: onboardBaseline, At: clusterOffFileTime}},
			}, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, onboardingFileName), onboarding, 0o600); err != nil {
				t.Fatal(err)
			}

			cfg := config.Default()
			cfg.AuthStates = root
			cfg.WAABackend = config.WAABackendGo
			cfg.AutoStart = true
			manager, _ := newBootManager(t, cfg)
			initial := manager.generation()
			recordOf := func(generation *runtimeGeneration) (onboardRecord, bool) {
				onboarder := generation.admin.(*runtimeAdmin).onboard
				onboarder.mu.Lock()
				defer onboarder.mu.Unlock()
				record, ok := onboarder.records[id]
				return record, ok
			}
			expected := func(record onboardRecord) bool {
				return record.Source == onboardSourceReauth && record.Outcome == reauthVerifyOff && record.Detail == reauthVerifyOffDetail
			}
			if record, _ := recordOf(initial); !expected(record) {
				t.Fatalf("测试前提：初始实例装配时应按重新上传处理并记下“自动验证已关闭”：%+v", record)
			}

			// 账户是启用的，测试进程里同步不到模型目录：启动停在等模型目录（同步按退避重试）。等写出“生成服务启动 | 1/2”
			// （改前的路径此时已换上新实例）后停止，与用户在启动进行中按停止相同
			ctx := context.Background()
			done := make(chan error, 1)
			go func() {
				if variant.auto {
					runAutoStart(ctx, manager)
					done <- nil
					return
				}
				_, err := manager.StartService(ctx)
				done <- err
			}()
			waitBootLog(t, manager.requests, "生成服务启动 | 1/2")
			if _, err := manager.StopService(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("停止没有结束进行中的启动")
			}
			current := manager.generation()
			record, ok := recordOf(current)
			if variant.auto {
				if current != initial || !ok || !expected(record) {
					t.Fatalf("自动启动后对外服务的实例应保留重新上传的处理记录：实例已更换=%t 记录=%+v（有=%t）", current != initial, record, ok)
				}
				return
			}
			// 改前的路径只记录：新实例内存里的记录，以及此刻 .onboarding.json 里的记录（被换下的实例关闭时写出它内存里的记录）
			var file onboardFile
			if content, err := os.ReadFile(filepath.Join(root, onboardingFileName)); err == nil {
				_ = json.Unmarshal(content, &file)
			}
			t.Logf("改前路径：实例已更换=%t，新实例内存里的处理记录=%+v（有=%t，保留了重新上传的结果=%t，为 false 即 R1 复现）；"+
				"此刻 .onboarding.json 里的记录=%+v", current != initial, record, ok, ok && expected(record), file.Accounts[id])
		})
	}
}

// bootTimingEnvInt 读整数环境变量，没有或无效时为 fallback
func bootTimingEnvInt(t *testing.T, key string, fallback int) int {
	t.Helper()
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		t.Fatalf("%s=%q 不是正整数", key, value)
	}
	return parsed
}

// writeBootTimingAccounts 写 n 个手动停用的账户，认证文件用多余的 Cookie 填充到约 stateKB KB
func writeBootTimingAccounts(t *testing.T, n int, stateKB int) {
	t.Helper()
	ids := make([]string, 0, n)
	padding := strings.Repeat("p", 1000)
	for index := range n {
		id := fmt.Sprintf("bench-%05d@example.com", index)
		ids = append(ids, id)
		directory := writeEnableTestAccount(t, "auth", id, false)
		state := authTestState(t, "V", false)
		for cookie := 0; cookie < stateKB; cookie++ {
			state.Cookies = append(state.Cookies, aistudio.StateCookie{
				Name: fmt.Sprintf("PAD%03d", cookie), Value: padding, Domain: ".example.com", Path: "/", Expires: -1,
			})
		}
		if err := aistudio.WriteStorageState(aistudio.StorageStatePath(directory), state); err != nil {
			t.Fatal(err)
		}
	}
	writeBootDisableNotes(t, ids)
}

// bootTimingRound 为一轮计时的结果（handoff 为 -1 时没有写出“生成服务启动 | 1/2”）
type bootTimingRound struct {
	assemble, handoff time.Duration
	assemblies        int
	heapPeakMB        float64
}

// runBootTimingRound 装配一次、按变体启动（legacy 为改前的 StartService，否则为 autoStartService），量交接耗时、期间新增的装配次数
// 与堆峰值增量，最后按进程退出的顺序关闭
func runBootTimingRound(t *testing.T, cfg config.Config, legacy bool) bootTimingRound {
	t.Helper()
	runtime.GC()
	startedAt := time.Now()
	manager, closeManager := newBootManager(t, cfg)
	var round bootTimingRound
	round.assemble = time.Since(startedAt)
	before := countBootLogs(manager.requests, "运行时装配 | 1/3")

	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	baseline := stats.HeapInuse
	var peak atomic.Uint64
	peak.Store(baseline)
	sampling := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-sampling:
				return
			case <-ticker.C:
			}
			var sample runtime.MemStats
			runtime.ReadMemStats(&sample)
			if sample.HeapInuse > peak.Load() {
				peak.Store(sample.HeapInuse)
			}
		}
	}()

	ctx := context.Background()
	callAt := time.Now()
	if legacy {
		_, _ = manager.StartService(ctx)
	} else {
		_, _ = manager.autoStartService(ctx)
	}
	close(sampling)
	<-sampled
	round.handoff = -1
	for _, entry := range bootLogs(manager.requests) {
		if strings.HasPrefix(entry.Message, "生成服务启动 | 1/2") && !entry.Time.Before(callAt.Round(0)) {
			round.handoff = entry.Time.Sub(callAt.Round(0))
			break
		}
	}
	if round.handoff < 0 {
		t.Errorf("没有写出“生成服务启动 | 1/2”：%q", serviceLogMessages(manager.requests))
	}
	round.assemblies = countBootLogs(manager.requests, "运行时装配 | 1/3") - before
	round.heapPeakMB = float64(peak.Load()-baseline) / (1 << 20)
	if _, err := manager.StopService(ctx); err != nil {
		t.Error(err)
	}
	closeManager()
	return round
}

// bootTimingPercentile 返回已排序时长的第 p 百分位（最近秩）
func bootTimingPercentile(sorted []time.Duration, p float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	rank := int(float64(len(sorted))*p+0.999999) - 1
	return sorted[min(max(rank, 0), len(sorted)-1)]
}

// TestBootHandoffTiming 在同一个测试二进制里对比改前（StartService）与改后（autoStartService）从调用启动到“生成服务启动 | 1/2”的
// 交接耗时、期间新增的装配次数与堆峰值增量。默认跳过：设置 BOOT_TIMING_ACCOUNTS（账户数）才运行；BOOT_TIMING_DIR 指定工作目录的
// 上级目录（用真实磁盘，不要用 tmpfs），BOOT_TIMING_STATE_KB 为每个认证文件的大小（默认 12），BOOT_TIMING_ROUNDS 为每个变体的轮数
// （默认 5）。不断言时长，只输出每轮一行与两个变体的中位数、p90
func TestBootHandoffTiming(t *testing.T) {
	if strings.TrimSpace(os.Getenv("BOOT_TIMING_ACCOUNTS")) == "" {
		t.Skip("计时测试：设置 BOOT_TIMING_ACCOUNTS 才运行")
	}
	accounts := bootTimingEnvInt(t, "BOOT_TIMING_ACCOUNTS", 0)
	stateKB := bootTimingEnvInt(t, "BOOT_TIMING_STATE_KB", 12)
	rounds := bootTimingEnvInt(t, "BOOT_TIMING_ROUNDS", 5)
	parent := strings.TrimSpace(os.Getenv("BOOT_TIMING_DIR"))
	if parent == "" {
		parent = t.TempDir()
	} else if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(parent, "boot-timing-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	bootWorkDir(t, dir)
	writeBootTimingAccounts(t, accounts, stateKB)

	pools := []struct {
		name string
		pool config.ProxyPool
	}{
		{name: "关闭", pool: config.DefaultProxyPool()},
		{name: "静态固定 200 个端口", pool: config.ProxyPool{
			Mode: config.ProxyPoolStatic, URL: "http://127.0.0.1:20001", PortStart: 20001, PortEnd: 20200, Fixed: true,
		}},
	}
	variants := []struct {
		name   string
		legacy bool
	}{{name: "改前", legacy: true}, {name: "改后", legacy: false}}
	for _, pool := range pools {
		cfg := config.Default()
		cfg.AuthStates = "auth"
		cfg.WAABackend = config.WAABackendGo
		cfg.AutoStart = true
		cfg.ProxyPool = pool.pool
		// 第一轮写出新账户处理记录、模型目录缓存与 IP 池分配表，之后与生产上的重启相同：不计
		runBootTimingRound(t, cfg, false)
		handoffs := make(map[string][]time.Duration)
		for round := range rounds {
			for offset := range variants {
				// 两个变体交替先后
				variant := variants[(round+offset)%len(variants)]
				result := runBootTimingRound(t, cfg, variant.legacy)
				handoffs[variant.name] = append(handoffs[variant.name], result.handoff)
				t.Logf("装配计时 | 变体=%s | IP 池=%s | 账户=%d | 初始装配=%s | 交接=%s | 装配次数=%d | 堆峰值增量=%.1fMB",
					variant.name, pool.name, accounts, result.assemble.Round(time.Millisecond), result.handoff.Round(time.Microsecond),
					result.assemblies, result.heapPeakMB)
			}
		}
		for _, variant := range variants {
			sorted := slices.Clone(handoffs[variant.name])
			sort.Slice(sorted, func(left, right int) bool { return sorted[left] < sorted[right] })
			t.Logf("装配计时汇总 | 变体=%s | IP 池=%s | 账户=%d | 交接中位数=%s | 交接 p90=%s",
				variant.name, pool.name, accounts, bootTimingPercentile(sorted, 0.5).Round(time.Microsecond),
				bootTimingPercentile(sorted, 0.9).Round(time.Microsecond))
		}
	}
}
