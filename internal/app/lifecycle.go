package app

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/mediastore"
	"github.com/Mag1cFall/AIStudio2API/internal/proxyrelay"
	"github.com/Mag1cFall/AIStudio2API/internal/requestdb"
)

// managedService 表示可整体替换的生成服务
type managedService interface {
	aistudio.Service
	State() string
}

// runtimeGeneration 保存同一份配置装配的完整运行时
type runtimeGeneration struct {
	service         managedService
	admin           api.AdminService
	config          config.Config
	lifecycleCancel context.CancelFunc
	closeRuntime    func() error
}

// runtimeFactory 创建一个完整生成服务实例
type runtimeFactory func(context.Context, context.Context, config.Config, *requestRegistry) (*runtimeGeneration, error)

// cancelLifecycle 取消当前生成服务实例的全部后台操作
func (generation *runtimeGeneration) cancelLifecycle() {
	generation.lifecycleCancel()
}

// Close 取消当前生成服务实例并释放运行时
func (generation *runtimeGeneration) Close() error {
	generation.cancelLifecycle()
	return generation.closeRuntime()
}

// dataConfigOverrides 保存当前进程的命令行生成服务配置覆盖
type dataConfigOverrides struct {
	authStates *string
	proxy      *string
}

// Apply 将命令行覆盖应用到新实例配置
func (overrides dataConfigOverrides) Apply(cfg *config.Config) {
	if overrides.authStates != nil {
		cfg.AuthStates = *overrides.authStates
	}
	if overrides.proxy != nil {
		cfg.Proxy = *overrides.proxy
	}
}

// effectiveOverrides 返回命令行覆盖加上节点惰性实例的账户目录覆盖（clusterAuth：原子读取；manager.overrides 构造后不再改写，无锁读取安全）。
// 集群模式关闭时 clusterAuth 一直为 nil，与命令行覆盖相同
func (manager *runtimeManager) effectiveOverrides() dataConfigOverrides {
	overrides := manager.overrides
	if auth := manager.clusterAuth.Load(); auth != nil {
		value := *auth
		overrides.authStates = &value
	}
	return overrides
}

// runtimeManager 在固定管理监听器内切换完整生成服务
type runtimeManager struct {
	lifecycle        context.Context
	configPath       string
	activeManagement config.Config
	overrides        dataConfigOverrides
	requests         *requestRegistry
	factory          runtimeFactory
	startMu          sync.Mutex
	mu               sync.RWMutex
	current          *runtimeGeneration
	startCancel      context.CancelFunc
	apiKey           *apiKeyHolder
	intent           *serviceIntent
	// ultraExclusive 为生效的 ULTRA_EXCLUSIVE：公开 API 按它决定普通路径的请求能否使用 Ultra 号池的账户，保存配置后立即生效，
	// 启动生成服务时按新读取的配置同步
	ultraExclusive atomic.Bool
	// proPool 为 /pro 前缀是否启用（PRO_POOL，见 pro_pool.go）：只从当前生成服务的账户池读取并在 manager.mu 内写（热更新、构造与换上新实例时），
	// 不在进程级设置里按读取到的配置写——需要重建生成服务的变化挂起期间，开关仍与正在服务的账户池的成员一致
	proPool atomic.Bool
	// streamDataHeartbeat 为生效的 STREAM_DATA_HEARTBEAT（数据型心跳）：与 ultraExclusive 一样是进程级设置，公开 API 在每个流式请求开始时读取，
	// 保存配置后立即生效，启动生成服务时按新读取的配置同步
	streamDataHeartbeat atomic.Bool
	// omniIgnoreSystemPrompt 为生效的 OMNI_IGNORE_SYSTEM_PROMPT（视频模型忽略系统提示）：与 streamDataHeartbeat 一样是进程级设置，
	// 公开 API 在每个生成请求整理时读取，保存配置后立即生效，启动生成服务时按新读取的配置同步
	omniIgnoreSystemPrompt atomic.Bool
	// liveConfigMu 让配置热更新逐次进行：applyLiveConfig 在锁外读取 .env，两次保存并发时，先读到旧文件的一次可能最后应用，
	// 账户池里的 ULTRA_INCLUDE_PRO、current.config 与 .env 就会不一致。逐次进行后，最后一次应用读到的一定是最后写入的文件
	liveConfigMu sync.Mutex
	// shuttingDown 在进程退出时置为 true（由 mu 保护），之后不再启动生成服务
	shuttingDown bool
	// switchCancel 为节点认领正在装配真实实例时的取消句柄（由 mu 保护，见 switchGeneration）：只由 beginShutdown（进程退出）取消，
	// StopService 不取消它（认领是主控的操作，停止按钮只让认领之后不按 AUTO_START 启动，D22）；集群模式关闭与主控时一直为 nil
	switchCancel context.CancelFunc
	// ledger 为用量账本，在开始接收请求之前设置、之后不再改变；打开失败时为 nil（方法对 nil 安全）
	ledger *requestdb.Store
	// proxyTestMu 让“测试代理”逐次进行（见 proxy_probe.go）
	proxyTestMu sync.Mutex
	// probeProxy 经指定代理访问一次出口 IP 服务，nil 时为 probeProxyExit；测试替换
	probeProxy func(context.Context, string) api.ProxyTestProbe
	// proxyRelays 为“测试代理”申请本机中转的注册表，nil 时用包级默认注册表；测试注入
	proxyRelays *proxyrelay.Registry
	// proxyPool 为进程级 IP 池（见 proxy_pool.go）：端口占用对应进程里活着的浏览器，与生成服务实例无关，重建生成服务时交给新实例；
	// 测试直接构造的管理器为 nil（方法对 nil 安全）
	proxyPool *proxyPool
	// media 为生效的媒体设置（MEDIA_*，见 media.go）：与 ultraExclusive 一样是进程级设置，保存配置后立即生效，
	// 启动生成服务时按新读取的配置同步；为 nil 时按默认设置
	media atomic.Pointer[config.MediaSettings]
	// mediaCleaner 定期清理媒体目录，由 runCommand 启动；测试直接构造的管理器为 nil（Kick 对 nil 安全）
	mediaCleaner *mediastore.Cleaner
	// studioKeys 为管理页手动触发的获取 AI Studio API Key 队列（见 studio_key.go）
	studioKeys studioKeyJob
	// vault 为账号资料与家庭组（见 vault.go）：进程级，第一次调用管理接口时才打开（启动与装配零 I/O、零日志），
	// 跨生成服务重建保留；测试直接构造的管理器为零值，configPath 为空时只在内存
	vault vaultHolder
	// installed 为 installGeneration 换上的当前实例（与 current 同时写），管理页集中推送按它构建、不取 mu（见 feedBuilder）；
	// 测试直接构造、没有经过 installGeneration 的管理器为 nil
	installed atomic.Pointer[runtimeGeneration]
	// boot 为 newRuntimeManagerWith 装配并换上的初始实例与装配它的配置（只在 AUTO_START=true 时记下；由 mu 保护，见 boot_start.go）：
	// AUTO_START 的那一次自动启动（autoStartService）在可证明等价时直接启动它，不再停止、重新装配、换实例。任何一次启动尝试
	// （含放弃与失败）、StopService、installGeneration 以及单机与主控之间的热切换（cluster_switch.go：模式变了，入口守卫要按新模式重新
	// 装配）都清除它；测试直接构造的管理器为 nil，启动照旧重建。集群模式关闭与主控时记下；节点不记
	boot *bootGeneration
	// cluster 为多服务器的运行状态（见 cluster_mode.go）：newRuntimeManagerWith 总会设置；测试直接构造的管理器为 nil（各钩子对 nil 安全）
	cluster *clusterRuntime
	// clusterAuth 为节点惰性实例的账户目录覆盖（runtime/cluster/empty-auth）：原子读取，effectiveOverrides 叠加在命令行覆盖之上；
	// 集群模式关闭时一直为 nil
	clusterAuth atomic.Pointer[string]
	// envSaveMu 让写 .env 逐次进行：管理页保存设置与多服务器设置接口（两处都经 withEnvSave）。原先两次保存并发时，先读到旧文件的一次
	// 可能最后写入，把另一次的改动（如关闭主控模式写的 CLUSTER_MODE=off）按读到的旧值写回去。锁序 clusterSwitchMu → envSaveMu（管理页
	// 保存设置在 clusterSwitchMu 内写 .env，见 saveRuntimeConfig）；持有 envSaveMu 时不再取 clusterSwitchMu 与 startMu（只短暂读 mu）
	envSaveMu sync.Mutex
	// envSaveHook 只给测试：withEnvSave 持锁之后、写文件之前调用（生产为 nil）
	envSaveHook func()
	// clusterSwitchMu 让多服务器模式的热切换逐次进行（applyClusterConfig 全程持有，见 cluster_switch.go）：两次保存并发时只会开启一个主控。
	// 管理页保存设置的主控检查（clusterCheckRuntimeConfig）与写 .env 也在它内做完（saveRuntimeConfig）：检查之后、写入之前不会热开启主控模式。
	// 锁序 clusterSwitchMu → mu，clusterSwitchMu → envSaveMu
	clusterSwitchMu sync.Mutex
}

// withEnvSave 在 envSaveMu 内写 .env（fn 读、改、写整个文件）：管理页保存设置与多服务器设置接口逐次进行
func (manager *runtimeManager) withEnvSave(fn func() error) error {
	manager.envSaveMu.Lock()
	defer manager.envSaveMu.Unlock()
	if hook := manager.envSaveHook; hook != nil {
		hook()
	}
	return fn()
}

// newRuntimeManager 创建进程级管理器与初始生成服务，集群模式关闭（测试与没有经过 prepareClusterStartup 的调用方）。
// launchCtx 只用于装配初始生成服务（首次运行会下载 Camoufox），收到退出信号时可以中断；ctx 为运行时生命周期
func newRuntimeManager(
	launchCtx context.Context,
	ctx context.Context,
	configPath string,
	cfg config.Config,
	overrides dataConfigOverrides,
) (*runtimeManager, error) {
	return newRuntimeManagerWith(launchCtx, ctx, configPath, cfg, overrides, clusterStartup{mode: clusterOff, dir: clusterDirFor(configPath)})
}

// newRuntimeManagerWith 为 newRuntimeManager 的实现，按启动时判定的集群模式（setup，见 prepareClusterStartup）创建管理器：
// 每次装配生成服务实例都按当时的模式选入口守卫（集群模式关闭时恒为 nil，与加入多服务器之前相同）
func newRuntimeManagerWith(
	launchCtx context.Context,
	ctx context.Context,
	configPath string,
	cfg config.Config,
	overrides dataConfigOverrides,
	setup clusterStartup,
) (*runtimeManager, error) {
	requests := newRequestRegistry(ctx)
	// 本机代理中转（只服务 Camoufox）的日志写进管理页与控制台；注册表是进程级的，多次构造 manager 时原子替换
	proxyrelay.SetLogger(func(level, message string) { requests.log("service", level, message) })
	manager := &runtimeManager{
		lifecycle: ctx, configPath: configPath, activeManagement: cfg,
		overrides: overrides, requests: requests, proxyPool: newProcessProxyPool(configPath, requests),
		apiKey: newAPIKeyHolder(cfg.ProxyAPIKey),
		intent: &serviceIntent{}, cluster: setup.runtime(),
	}
	// 主控：归属表的登记读这个管理器的账户池与 IP 池（集群模式关闭时什么也不做）
	manager.cluster.attachManager(manager)
	// 每个生成服务实例都用同一个进程级 IP 池；runtimeFactory 的签名不变（测试替换 factory 时不涉及 IP 池）
	manager.factory = func(
		launchCtx context.Context, parentLifecycle context.Context, cfg config.Config, requests *requestRegistry,
	) (*runtimeGeneration, error) {
		gate, err := manager.cluster.gateFor(cfg) // 每次装配按模式与这次的账户目录选入口守卫（off 恒为 nil）
		if err != nil {
			return nil, err
		}
		return buildRuntimeGeneration(launchCtx, parentLifecycle, cfg, requests, manager.proxyPool, gate)
	}
	manager.ultraExclusive.Store(cfg.UltraExclusive)
	manager.streamDataHeartbeat.Store(cfg.StreamDataHeartbeat)
	manager.omniIgnoreSystemPrompt.Store(cfg.OmniIgnoreSystemPrompt)
	media := cfg.Media.Normalized()
	manager.media.Store(&media)
	manager.mediaCleaner = newMediaCleaner(manager)
	if setup.mode == clusterNode {
		// 惰性实例：本机拥有的端口先设为空（集群约束开着、一个端口都没有，D8），账户目录覆盖为 empty-auth
		manager.proxyPool.setClusterPorts([]int{})
		empty := setup.node.emptyAuth
		manager.clusterAuth.Store(&empty)
	}
	initial := cfg
	if setup.mode == clusterNode {
		initial.AuthStates = setup.node.emptyAuth // 惰性实例只装配空账户目录
	}
	generation, err := manager.factory(launchCtx, ctx, initial, requests)
	if err != nil {
		return nil, err
	}
	manager.installGeneration(generation)
	if setup.mode == clusterNode {
		// 惰性实例关闭时不写认证文件状态记录（D7）：它的编号不再是最新的，关闭时只删除已有的记录（auth-files.json 已暂存为 .cluster-hold）
		authFileStampsOwner.Add(1)
	} else if cfg.AutoStart {
		// 节点的初始实例是惰性的，不能由 AUTO_START 直接启动（认领之后另装配真实实例）；集群模式关闭与主控照常记下
		manager.mu.Lock()
		manager.boot = &bootGeneration{generation: generation, config: cfg}
		manager.mu.Unlock()
	}
	go manager.superviseService()
	return manager, nil
}

// newProcessProxyPool 创建进程级 IP 池：记录文件为配置文件所在目录下的 runtime/proxy-pool.json（生产上为工作目录下的 runtime/，
// 与 requests.db 同目录），跨进程端口锁与账户 WAA runtime 租约同目录；锁目录不可用时 WARN 并只在本进程内互斥
func newProcessProxyPool(configPath string, requests *requestRegistry) *proxyPool {
	lockDir, err := aistudio.ProxyPortLockDirectory()
	if err != nil {
		requests.log("service", "WARN", "IP 池跨进程端口锁不可用，多个进程使用同一端口段时会重复分配 | 错误="+err.Error())
		lockDir = ""
	}
	return newProxyPool(proxyPoolOptions{
		path:     filepath.Join(filepath.Dir(configPath), "runtime", proxyPoolFileName),
		lockDir:  lockDir,
		requests: requests,
	})
}

// buildRuntimeGeneration 从配置快照创建账户池、Worker 与协议运行时；proxyPool 为进程级 IP 池（可以为 nil）。gate 为多服务器的入口守卫
// （见 cluster_entry_guard.go）：为 nil（集群模式关闭）时什么也不多做；不为 nil 时装配之前先把不归本机的账户目录移进暂存
// （prepareAuthRoot，newRuntime 不必改动），装配之后交给新实例的目录扫描
func buildRuntimeGeneration(
	launchCtx context.Context,
	parentLifecycle context.Context,
	cfg config.Config,
	requests *requestRegistry,
	proxyPool *proxyPool,
	gate clusterEntryGate,
) (*runtimeGeneration, error) {
	if err := prepareAuthRoot(cfg.AuthStates, gate, func(level, message string) { requests.log("auth", level, message) }); err != nil {
		return nil, err
	}
	lifecycle, lifecycleCancel := context.WithCancel(parentLifecycle)
	service, admin, closeRuntime, err := newRuntime(launchCtx, lifecycle, cfg, requests, proxyPool)
	if err != nil {
		lifecycleCancel()
		return nil, err
	}
	admin.setClusterGate(gate)
	return &runtimeGeneration{
		service: service, admin: admin, config: cfg,
		lifecycleCancel: lifecycleCancel, closeRuntime: closeRuntime,
	}, nil
}

// StartService 从最新配置创建并启动新生成服务（管理页与接口的启动；AUTO_START 的自动启动经 autoStartService）
func (manager *runtimeManager) StartService(ctx context.Context) (api.AdminStatus, error) {
	return manager.startService(ctx, true)
}

// startService 启动生成服务。user 为 false 时是监督器的自动重启：不改变用户期望的运行状态，
// 用户已经停止服务时直接放弃。开始启动之后用户按了停止（stops 变化）时同样放弃
func (manager *runtimeManager) startService(ctx context.Context, user bool) (api.AdminStatus, error) {
	return manager.startServiceWith(ctx, user, false)
}

// startServiceWith 为 startService 的实现；adoptBoot 只由 autoStartService 传真（见 boot_start.go）。节点认领之前先由启动闸门拒绝
// （409，在设置“期望运行”之前：监督器只看 intent.running，不会每隔几秒重试一次注定失败的启动）
func (manager *runtimeManager) startServiceWith(ctx context.Context, user, adoptBoot bool) (api.AdminStatus, error) {
	if err := manager.cluster.startGate(); err != nil {
		return api.AdminStatus{}, err
	}
	if user {
		manager.intent.running.Store(true)
	}
	stops := manager.intent.stops.Load()
	manager.startMu.Lock()
	defer manager.startMu.Unlock()
	// 自动启动、初始实例还在时先按启动规则读一次配置（与下面重建时一样在 startMu 内、mu 之外读文件）；
	// 读取或校验失败时不复用，由下面原有的路径照旧停止、重新读取并返回同一个错误
	reloaded, reloadedOK := manager.reloadForBoot(adoptBoot)

	manager.mu.Lock()
	// 初始实例只有第一次启动尝试可能直接启动：这次不论复用、重建、放弃还是失败，之后的启动（含监督器的重试）都照旧重建
	boot := manager.boot
	manager.boot = nil
	// 与 StopService 在同一把锁内检查：要么停止看到 startCancel 并取消启动，要么启动看到停止并放弃
	if manager.shuttingDown || manager.intent.stops.Load() != stops || !manager.intent.running.Load() {
		manager.mu.Unlock()
		return manager.Status(ctx)
	}
	current := manager.current
	if current.service.State() != "STOPPED" {
		status, err := current.admin.StartService(ctx)
		manager.mu.Unlock()
		return status, err
	}
	// 初始实例还没启动或停止过、配置与装配时相同：直接启动它（见 boot_start.go）
	if reloadedOK && boot.adoptable(current, reloaded) {
		launchCtx, launchCancel := context.WithCancel(manager.lifecycle)
		manager.startCancel = launchCancel
		manager.mu.Unlock()
		return manager.startBootGeneration(ctx, current, launchCtx, launchCancel)
	}
	if _, err := current.admin.StopService(ctx); err != nil {
		manager.mu.Unlock()
		return api.AdminStatus{}, err
	}
	launchCtx, launchCancel := context.WithCancel(manager.lifecycle)
	manager.startCancel = launchCancel
	manager.mu.Unlock()

	cfg, err := manager.loadServiceConfig()
	if err != nil {
		manager.finishStart(launchCancel)
		return api.AdminStatus{}, err
	}

	next, err := manager.factory(launchCtx, manager.lifecycle, cfg, manager.requests)
	if err != nil {
		manager.finishStart(launchCancel)
		return api.AdminStatus{}, err
	}
	if launchCtx.Err() != nil {
		manager.finishStart(launchCancel)
		_ = next.Close()
		return manager.Status(ctx)
	}

	// /pro 的开关随新实例的账户池（唯一来源），与它的成员规则一致
	current = manager.installGeneration(next)
	// 独占设置、数据型心跳、视频模型忽略系统提示与媒体设置与新生成服务读到的配置一致：手动改过 .env 后停止再启动时同样生效
	manager.applyUltraExclusive(cfg.UltraExclusive)
	manager.applyStreamDataHeartbeat(cfg.StreamDataHeartbeat)
	manager.applyOmniIgnoreSystemPrompt(cfg.OmniIgnoreSystemPrompt)
	manager.applyMediaSettings(cfg.Media)

	current.cancelLifecycle()
	status, startErr := next.admin.StartService(launchCtx)
	manager.finishStart(launchCancel)
	if err := current.Close(); err != nil {
		manager.requests.log("service", "WARN", "旧生成服务关闭失败 | 错误="+err.Error())
	}
	return status, startErr
}

// loadServiceConfig 按启动规则读取生成服务配置：.env 与进程环境 → 命令行 --auth/--proxy 覆盖与节点惰性实例的账户目录覆盖
// （effectiveOverrides；读覆盖的另两处是 hot_config.go 的 applyLiveFields 与 decorateRuntimeConfig，三处一起改）→ 校验
func (manager *runtimeManager) loadServiceConfig() (config.Config, error) {
	cfg, err := config.Load(manager.configPath)
	if err != nil {
		return config.Config{}, err
	}
	manager.effectiveOverrides().Apply(&cfg)
	if err := cfg.Validate(); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}

// beginShutdown 在进程开始退出时调用：取消正在进行的生成服务启动与节点认领的装配，之后不再启动（监督器的自动重启也不会），
// 不改变用户期望的运行状态
func (manager *runtimeManager) beginShutdown() {
	manager.mu.Lock()
	manager.shuttingDown = true
	cancel := manager.startCancel
	switchCancel := manager.switchCancel
	manager.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if switchCancel != nil {
		switchCancel()
	}
}

// finishStart 清理本轮生成服务启动取消句柄
func (manager *runtimeManager) finishStart(cancel context.CancelFunc) {
	manager.mu.Lock()
	manager.startCancel = nil
	manager.mu.Unlock()
	cancel()
}

// StopService 停止当前生成服务并保持管理监听器运行
func (manager *runtimeManager) StopService(ctx context.Context) (api.AdminStatus, error) {
	manager.mu.Lock()
	manager.intent.running.Store(false)
	manager.intent.stops.Add(1)
	// 停止之后的启动一律重新装配
	manager.boot = nil
	cancel := manager.startCancel
	current := manager.current
	manager.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return current.admin.StopService(ctx)
}

// stopCurrent 停止当前生成服务但不改变用户期望的运行状态（应用配置时的重启）
func (manager *runtimeManager) stopCurrent(ctx context.Context) (api.AdminStatus, error) {
	manager.mu.RLock()
	cancel := manager.startCancel
	current := manager.current
	manager.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
	return current.admin.StopService(ctx)
}

// Close 释放当前生成服务；在锁外关闭，关闭期间仍在收尾的请求可以照常记录访问日志。最后写出 IP 池记录。
// 主控先停止登记协程、等最后一次登记写完（还要读当前生成服务的账户池），再关闭生成服务
func (manager *runtimeManager) Close() error {
	manager.cluster.stopController()
	err := manager.generation().Close()
	manager.proxyPool.flush()
	return err
}

// generation 返回当前生成服务实例的快照。
//
// 只在读取指针时持有 mu，调用方在锁外使用快照：原先各方法在整个调用期间持有读锁，
// 调用链里再次读锁（例如生成请求写访问日志时回调 RecordAccessStart）会与排队的写锁
// （保存配置、启停服务）互相等待，整个服务永久卡死；登录、验证等长操作持锁时，
// 保存配置也会让所有新请求排在写锁后面。替换实例只交换指针，旧实例由 StartService 关闭，
// 仍在使用旧快照的调用会收到服务已停止的错误
func (manager *runtimeManager) generation() *runtimeGeneration {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.current
}

// Models 返回当前生成服务模型
func (manager *runtimeManager) Models(ctx context.Context) ([]aistudio.Model, error) {
	return manager.generation().service.Models(ctx)
}

// AliasModels 返回当前生成服务的别名解析目录（见 trackedService.AliasModels，模型列表之外补上只因试用档记录不在列的模型）；服务不提供时
// 与 Models 相同
func (manager *runtimeManager) AliasModels(ctx context.Context) ([]aistudio.Model, error) {
	service := manager.generation().service
	if aliased, ok := service.(interface {
		AliasModels(context.Context) ([]aistudio.Model, error)
	}); ok {
		return aliased.AliasModels(ctx)
	}
	return service.Models(ctx)
}

// PlanLimitedModelError 返回模型在这个入口只因试用档记录不在模型列表里时普通生成请求会得到的 404（见 trackedService.PlanLimitedModelError）；
// 服务不提供时为 nil
func (manager *runtimeManager) PlanLimitedModelError(ctx context.Context, request aistudio.GenerateRequest) error {
	if limited, ok := manager.generation().service.(interface {
		PlanLimitedModelError(context.Context, aistudio.GenerateRequest) error
	}); ok {
		return limited.PlanLimitedModelError(ctx, request)
	}
	return nil
}

// PoolRuleVersion 返回当前生成服务账户池的号池规则版本（ULTRA_INCLUDE_PRO、权益规则每次实际变化时加一）：公开 API 的别名目录快照
// 据此判断建立之后号池规则是否变过（见 api 的 aliasCatalogFor）；服务没有账户池时为 0
func (manager *runtimeManager) PoolRuleVersion() uint64 {
	if versioned, ok := manager.generation().service.(interface{ PoolRuleVersion() uint64 }); ok {
		return versioned.PoolRuleVersion()
	}
	return 0
}

// CountTokens 由当前生成服务计数
func (manager *runtimeManager) CountTokens(ctx context.Context, request aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	return manager.generation().service.CountTokens(ctx, request)
}

// Generate 由当前生成服务生成事件流
func (manager *runtimeManager) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	var current any = manager.generation().service
	starter, ok := current.(interface {
		startGenerate(context.Context, aistudio.GenerateRequest) (<-chan aistudio.Event, func() error, error)
	})
	if !ok {
		return current.(managedService).Generate(ctx, request)
	}
	events, wait, err := starter.startGenerate(ctx, request)
	if err != nil || wait == nil {
		return events, err
	}
	// 降级判定（流式严格模式）要等到判定出结果才返回
	if err := wait(); err != nil {
		return nil, err
	}
	return events, nil
}

// StreamStartWait 由当前生成服务给出流式请求写出响应头前等待首个事件的下限（请求号池对应列表里的主用模型为排队上限加余量，
// 见 primary_models.go）；生成服务不支持时为 0。断言用 api.StreamStartWaitProvider，签名与 API 层的接口始终一致
func (manager *runtimeManager) StreamStartWait(ctx context.Context, model string) time.Duration {
	provider, ok := manager.generation().service.(api.StreamStartWaitProvider)
	if !ok {
		return 0
	}
	return provider.StreamStartWait(ctx, model)
}

// 流式首事件等待按接口类型断言取得，签名不一致不会编译报错、只会静默返回 0：两个实现方各加一条编译期断言
var (
	_ api.StreamStartWaitProvider = (*trackedService)(nil)
	_ api.StreamStartWaitProvider = (*runtimeManager)(nil)
)

// GenerateVideo 由当前生成服务创建视频任务
func (manager *runtimeManager) GenerateVideo(ctx context.Context, request aistudio.VideoRequest) (aistudio.VideoOperation, error) {
	service, ok := manager.generation().service.(aistudio.VideoService)
	if !ok {
		return aistudio.VideoOperation{}, fmt.Errorf("video service 不可用")
	}
	return service.GenerateVideo(ctx, request)
}

// GetGenerateVideoOperation 由当前生成服务读取视频任务
func (manager *runtimeManager) GetGenerateVideoOperation(ctx context.Context, id string) (aistudio.VideoOperation, error) {
	service, ok := manager.generation().service.(aistudio.VideoService)
	if !ok {
		return aistudio.VideoOperation{}, fmt.Errorf("video service 不可用")
	}
	return service.GetGenerateVideoOperation(ctx, id)
}

// DownloadFile 由当前生成服务下载文件
func (manager *runtimeManager) DownloadFile(ctx context.Context, id string) (aistudio.MediaStream, error) {
	service, ok := manager.generation().service.(aistudio.VideoService)
	if !ok {
		return aistudio.MediaStream{}, fmt.Errorf("video service 不可用")
	}
	return service.DownloadFile(ctx, id)
}

// UploadFile 由当前生成服务上传文件
func (manager *runtimeManager) UploadFile(ctx context.Context, request aistudio.UploadRequest) (aistudio.FileRef, error) {
	service, ok := manager.generation().service.(aistudio.FileService)
	if !ok {
		return aistudio.FileRef{}, fmt.Errorf("file service 不可用")
	}
	return service.UploadFile(ctx, request)
}

// FileMetadata 由当前生成服务读取文件元数据
func (manager *runtimeManager) FileMetadata(ctx context.Context, id string) (aistudio.FileMetadata, error) {
	service, ok := manager.generation().service.(aistudio.FileService)
	if !ok {
		return aistudio.FileMetadata{}, fmt.Errorf("file service 不可用")
	}
	return service.FileMetadata(ctx, id)
}

// DeleteFile 由当前生成服务删除文件
func (manager *runtimeManager) DeleteFile(ctx context.Context, id string) error {
	service, ok := manager.generation().service.(aistudio.FileService)
	if !ok {
		return fmt.Errorf("file service 不可用")
	}
	return service.DeleteFile(ctx, id)
}

// OpenBidi 由当前生成服务创建实时会话
func (manager *runtimeManager) OpenBidi(ctx context.Context, request aistudio.BidiRequest) (*aistudio.BidiSession, error) {
	service, ok := manager.generation().service.(aistudio.BidiService)
	if !ok {
		return nil, fmt.Errorf("bidi service 不可用")
	}
	return service.OpenBidi(ctx, request)
}

// Transcribe 由当前生成服务执行音频转录
func (manager *runtimeManager) Transcribe(ctx context.Context, request aistudio.TranscriptionRequest) (aistudio.TranscriptionResult, error) {
	service, ok := manager.generation().service.(aistudio.TranscriptionService)
	if !ok {
		return aistudio.TranscriptionResult{}, fmt.Errorf("transcription service 不可用")
	}
	return service.Transcribe(ctx, request)
}

// Status 返回当前生成服务状态
func (manager *runtimeManager) Status(ctx context.Context) (api.AdminStatus, error) {
	return manager.generation().admin.Status(ctx)
}

// Accounts 返回当前生成服务账户
func (manager *runtimeManager) Accounts(ctx context.Context) ([]api.AdminAccount, error) {
	return manager.generation().admin.Accounts(ctx)
}

// AccountsVersioned 返回账户列表与管理页集中推送的版本号（GET /api/accounts，见 api.AdminListVersions）：有管理页连接时为集中推送
// 为这次读取构建的当前版本（按 installGeneration 记下的实例构建，不取 manager.mu），否则照常现建、版本号为 0
func (manager *runtimeManager) AccountsVersioned(ctx context.Context) ([]api.AdminAccount, uint64, error) {
	return adminAccountsVersioned(ctx, manager.requests, manager.Accounts)
}

// CooldownsVersioned 返回冷却列表与管理页集中推送的版本号（GET /api/cooldowns），同 AccountsVersioned
func (manager *runtimeManager) CooldownsVersioned(ctx context.Context) ([]api.AdminCooldown, uint64, error) {
	return adminCooldownsVersioned(ctx, manager.requests, manager.Cooldowns)
}

// CreateAccount 在当前生成服务创建账户；主控随后唤醒登记协程（不论成败：登记按账户池对照，载入了的就登记）。节点上回 409
// （账户由主控分配，见 clusterRuntime.nodeManaged），导入与删除同样
func (manager *runtimeManager) CreateAccount(ctx context.Context, input api.AccountCreateInput) (api.AdminAccount, error) {
	if err := manager.cluster.nodeManaged(); err != nil {
		return api.AdminAccount{}, err
	}
	account, err := manager.generation().admin.CreateAccount(ctx, input)
	manager.cluster.kickController()
	return account, err
}

// ChromeImportProfiles 返回当前生成服务可导入的 Chrome 账号
func (manager *runtimeManager) ChromeImportProfiles(ctx context.Context) ([]api.ChromeImportProfile, error) {
	return manager.generation().admin.ChromeImportProfiles(ctx)
}

// ImportChromeAccounts 在当前生成服务批量导入 Chrome 账号；主控随后唤醒登记协程（同 CreateAccount）
func (manager *runtimeManager) ImportChromeAccounts(ctx context.Context, input api.ChromeImportInput) (api.ChromeImportResult, error) {
	if err := manager.cluster.nodeManaged(); err != nil {
		return api.ChromeImportResult{}, err
	}
	result, err := manager.generation().admin.ImportChromeAccounts(ctx, input)
	manager.cluster.kickController()
	return result, err
}

// UpdateAccount 在当前生成服务更新账户
func (manager *runtimeManager) UpdateAccount(ctx context.Context, id string, input api.AccountInput) (api.AdminAccount, error) {
	return manager.generation().admin.UpdateAccount(ctx, id, input)
}

// EnableAccounts 在当前生成服务批量启用账户
func (manager *runtimeManager) EnableAccounts(ctx context.Context, input api.BulkEnableInput) (api.BulkEnableResult, error) {
	admin, ok := manager.generation().admin.(bulkAccountEnabler)
	if !ok {
		return api.BulkEnableResult{}, fmt.Errorf("批量启用尚未就绪")
	}
	return admin.EnableAccounts(ctx, input)
}

// DeleteAccounts 在当前生成服务批量删除账户；生成服务停止时管理端照常删除（与单个删除、批量启用一致）
func (manager *runtimeManager) DeleteAccounts(ctx context.Context, input api.BulkDeleteInput) (api.BulkDeleteResult, error) {
	if err := manager.cluster.nodeManaged(); err != nil {
		return api.BulkDeleteResult{}, err
	}
	admin, ok := manager.generation().admin.(bulkAccountDeleter)
	if !ok {
		return api.BulkDeleteResult{}, fmt.Errorf("批量删除尚未就绪")
	}
	return admin.DeleteAccounts(ctx, input)
}

// DeleteAccount 在当前生成服务删除账户（节点上回 409）
func (manager *runtimeManager) DeleteAccount(ctx context.Context, id string) error {
	if err := manager.cluster.nodeManaged(); err != nil {
		return err
	}
	return manager.generation().admin.DeleteAccount(ctx, id)
}

// LoginAccount 在当前生成服务登录账户
func (manager *runtimeManager) LoginAccount(ctx context.Context, id string) (api.AdminAccount, error) {
	return manager.generation().admin.LoginAccount(ctx, id)
}

// VerifyAccount 在当前生成服务验证账户
func (manager *runtimeManager) VerifyAccount(ctx context.Context, id string) (api.AdminAccount, error) {
	return manager.generation().admin.VerifyAccount(ctx, id)
}

// ClearLogs 清空进程级管理日志
func (manager *runtimeManager) ClearLogs(context.Context) error {
	manager.requests.clearLogs()
	return nil
}

// RuntimeConfig 返回已保存配置与进程级生效状态
func (manager *runtimeManager) RuntimeConfig(ctx context.Context) (api.RuntimeConfig, error) {
	value, err := manager.generation().admin.RuntimeConfig(ctx)
	if err != nil {
		return value, err
	}
	return manager.decorateCurrent(value), nil
}

// UpdateRuntimeConfig 保存下一次启动生成服务时使用的配置（主控先检查账户目录是单个目录，见 clusterCheckRuntimeConfig）。写 .env 与多服务器
// 设置接口逐次进行（withEnvSave）；热更新之后按 .env 里的 CLUSTER_MODE 热切换多服务器模式（applyClusterConfig，集群模式关闭、没有改它时
// 只多读一次 .env）。检查与写 .env 在 clusterSwitchMu 内一起做完（saveRuntimeConfig）、放开之后再热切换：另一次保存的热开启不会落在两者
// 之间（单机时检查放行了多个账户目录，主控随后开启，这里再把多个账户目录写进 .env：下一次装配与重启都会因账户目录失败）
func (manager *runtimeManager) UpdateRuntimeConfig(ctx context.Context, value api.RuntimeConfig) (api.RuntimeConfig, error) {
	updated, err := manager.saveRuntimeConfig(ctx, value)
	if err != nil {
		return updated, err
	}
	// API 密钥与 Ultra 独占设置保存后立即生效（独占设置在 applyLiveConfig 中按读取到的配置应用）；
	// Worker 数、并发、策略、超时等直接热更新；监听地址仍需重启管理进程
	manager.applyAPIKey(updated.APIKey)
	manager.applyLiveConfig()
	manager.applyClusterConfig()
	// 规则提示按热更新后生效的规则对照（保存前算的是旧规则）
	if admin, ok := manager.generation().admin.(*runtimeAdmin); ok {
		updated.TierRuleHints = tierRuleHintsDTO(admin.pool.TierRuleReport())
	}
	return manager.decorateCurrent(updated), nil
}

// saveRuntimeConfig 在 clusterSwitchMu 内做管理页保存设置的检查与写 .env：主控先检查账户目录（400 invalid_config，.env 不改），再在
// envSaveMu 内写。clusterSwitchMu 用 defer 放开：其中 panic 时（管理接口没有 api 层的恢复，由 net/http 恢复、进程照常运行）锁不会一直
// 被持有，之后的保存设置与热切换（applyClusterConfig）照常，与 withEnvSave 放开 envSaveMu 相同
func (manager *runtimeManager) saveRuntimeConfig(ctx context.Context, value api.RuntimeConfig) (api.RuntimeConfig, error) {
	manager.clusterSwitchMu.Lock()
	defer manager.clusterSwitchMu.Unlock()
	if err := manager.clusterCheckRuntimeConfig(value); err != nil {
		return api.RuntimeConfig{}, err
	}
	var updated api.RuntimeConfig
	err := manager.withEnvSave(func() (err error) {
		updated, err = manager.generation().admin.UpdateRuntimeConfig(ctx, value)
		return err
	})
	return updated, err
}

// decorateCurrent 在锁内读取进程级配置与当前实例配置后标记生效时机；不回调任何实例方法
func (manager *runtimeManager) decorateCurrent(value api.RuntimeConfig) api.RuntimeConfig {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	return manager.decorateRuntimeConfig(value, manager.current.config)
}

// Cooldowns 返回当前生成服务冷却状态
func (manager *runtimeManager) Cooldowns(ctx context.Context) ([]api.AdminCooldown, error) {
	return manager.generation().admin.Cooldowns(ctx)
}

// PermissionDenied 返回当前生成服务的 403 无权限账户列表
func (manager *runtimeManager) PermissionDenied(ctx context.Context) ([]api.AdminPermissionDenied, error) {
	return manager.generation().admin.PermissionDenied(ctx)
}

// ClearPermissionDenied 清除当前生成服务的 403 无权限账户记录
func (manager *runtimeManager) ClearPermissionDenied(
	ctx context.Context, input api.PermissionDeniedClearInput,
) (api.PermissionDeniedClearResult, error) {
	return manager.generation().admin.ClearPermissionDenied(ctx, input)
}

// OrgDisabled 返回当前生成服务的组织停用账户列表（见 org_disabled.go）；生成服务的管理实现不支持时为空
func (manager *runtimeManager) OrgDisabled(ctx context.Context) ([]api.AdminOrgDisabled, error) {
	if admin, ok := manager.generation().admin.(api.OrgDisabledService); ok {
		return admin.OrgDisabled(ctx)
	}
	return nil, nil
}

// ClearPlanLimits 清除当前生成服务的试用档记录（订阅不含此模型，见 plan_limits.go）；生成服务的管理实现不支持时什么都不清
func (manager *runtimeManager) ClearPlanLimits(ctx context.Context, input api.PermissionDeniedClearInput) (api.PlanLimitsClearResult, error) {
	if admin, ok := manager.generation().admin.(api.PlanLimitsService); ok {
		return admin.ClearPlanLimits(ctx, input)
	}
	return api.PlanLimitsClearResult{}, nil
}

// ClearOrgDisabled 清除当前生成服务的组织停用账户的状态，立即恢复调度
func (manager *runtimeManager) ClearOrgDisabled(ctx context.Context, input api.PermissionDeniedClearInput) (int, error) {
	if admin, ok := manager.generation().admin.(api.OrgDisabledService); ok {
		return admin.ClearOrgDisabled(ctx, input)
	}
	return 0, nil
}

// AuthRecords 返回当前生成服务的需要登录记录列表（见 auth_required_admin.go）；生成服务的管理实现不支持时为空
func (manager *runtimeManager) AuthRecords(ctx context.Context) ([]api.AdminAuthRecordEntry, error) {
	if admin, ok := manager.generation().admin.(api.AuthRecordsService); ok {
		return admin.AuthRecords(ctx)
	}
	return nil, nil
}

// ClearAuthRecords 解除当前生成服务的需要登录记录（需要重新登录的账户立即恢复就绪、停放的恢复正常排序）；不支持时什么都不做
func (manager *runtimeManager) ClearAuthRecords(
	ctx context.Context, input api.AuthRecordsClearInput,
) (api.AuthRecordsClearResult, error) {
	if admin, ok := manager.generation().admin.(api.AuthRecordsService); ok {
		return admin.ClearAuthRecords(ctx, input)
	}
	return api.AuthRecordsClearResult{}, nil
}

// 管理接口经进程级的 runtimeManager 转给当前生成服务：需要登录记录的列表与解除接口靠它实现 api.AuthRecordsService（否则 404）
var (
	_ api.AuthRecordsService = (*runtimeManager)(nil)
	_ api.AuthRecordsService = (*runtimeAdmin)(nil)
)

// Requests 返回进程级活动请求
func (manager *runtimeManager) Requests(ctx context.Context) ([]api.AdminRequest, error) {
	return manager.generation().admin.Requests(ctx)
}

// CancelRequest 取消进程级活动请求
func (manager *runtimeManager) CancelRequest(ctx context.Context, id string) error {
	return manager.generation().admin.CancelRequest(ctx, id)
}

// Events 创建生成服务实例切换期间持续可用的管理事件流
func (manager *runtimeManager) Events(ctx context.Context) (<-chan api.AdminEvent, error) {
	return openAdminEvents(ctx, manager.lifecycle, manager.requests, manager)
}

// feedBuilder 返回管理页集中推送（见 admin_feed.go）构建状态、账户列表与冷却列表用的当前实例管理端：读 installGeneration 记下的
// 指针，不取 manager.mu——startService 持有 mu 的写锁时会调 StartService / StopService，推送协程在这时构建也不会等这把锁。
// 测试直接构造、没有经过 installGeneration 的管理器返回 nil，按管理器自己的方法构建
func (manager *runtimeManager) feedBuilder() adminFeedBuilder {
	if generation := manager.installed.Load(); generation != nil && generation.admin != nil {
		return generation.admin
	}
	return nil
}

// RecordAccessStart 记录公开 API 请求开始；会在生成调用链内被回调，不能在持锁期间调用实例方法
func (manager *runtimeManager) RecordAccessStart(entry api.AccessLog) {
	manager.generation().admin.RecordAccessStart(entry)
}

// RecordAccessLog 记录公开 API 请求结果，通过 API key 校验的 POST 请求同时写入用量账本。
// 与 RecordAccessStart 一样只取实例快照、不持锁；账本只是排队，不等待落盘
func (manager *runtimeManager) RecordAccessLog(entry api.AccessLog) {
	manager.generation().admin.RecordAccessLog(entry)
	if ledgerEntry(entry) {
		manager.ledger.Record(requestRow(entry, time.Now().UTC()))
	}
}

// requestLedger 返回交给 API 路由的账本：账本没有打开时返回 nil 接口值。
// 直接把 nil 的 *requestdb.Store 赋给接口会得到非 nil 的接口，路由会注册用量接口并在请求时解引用空指针
func (manager *runtimeManager) requestLedger() api.RequestLedger {
	if manager.ledger == nil {
		return nil
	}
	return manager.ledger
}

// responseStatePersister 返回 Responses 与 Interactions 续接状态的状态库：与用量账本同一个 SQLite（runtime/requests.db 的
// response_states 表）；账本没有打开时返回 nil 接口值，续接状态只在内存里保存
func (manager *runtimeManager) responseStatePersister() api.ResponseStatePersister {
	if manager.ledger == nil {
		return nil
	}
	return manager.ledger
}

// decorateRuntimeConfig 标记配置所属的进程级与生成服务生效时机
func (manager *runtimeManager) decorateRuntimeConfig(value api.RuntimeConfig, active config.Config) api.RuntimeConfig {
	value.ActiveListenAddr = manager.activeManagement.ListenAddr
	value.ActiveAPIKey = manager.activeManagement.ProxyAPIKey
	value.ManagementRestartRequired = value.ListenAddr != value.ActiveListenAddr || value.APIKey != value.ActiveAPIKey
	value.ServiceRestartRequired = !sameDataConfig(value, active, manager.effectiveOverrides())
	return value
}

// sameDataConfig 比较已保存配置与当前生成服务配置
func sameDataConfig(value api.RuntimeConfig, active config.Config, overrides dataConfigOverrides) bool {
	initTimeout, initErr := time.ParseDuration(value.InitTimeout)
	requestTimeout, requestErr := time.ParseDuration(value.RequestTimeout)
	firstEventTimeout, firstEventErr := time.ParseDuration(value.FirstEventTimeout)
	if initErr != nil || requestErr != nil || firstEventErr != nil {
		return false
	}
	// 主用模型的排队上限：提交时省略按生效值比较
	primaryQueueWait := active.PrimaryQueueWait
	if strings.TrimSpace(value.PrimaryQueueWait) != "" {
		parsed, err := time.ParseDuration(strings.TrimSpace(value.PrimaryQueueWait))
		if err != nil {
			return false
		}
		primaryQueueWait = parsed
	}
	// Ultra 主用模型的排队上限：同样在提交时省略按生效值比较
	ultraPrimaryQueueWait := active.UltraPrimaryQueueWait
	if strings.TrimSpace(value.UltraPrimaryQueueWait) != "" {
		parsed, err := time.ParseDuration(strings.TrimSpace(value.UltraPrimaryQueueWait))
		if err != nil {
			return false
		}
		ultraPrimaryQueueWait = parsed
	}
	// 其他模型的排队上限（OTHER_QUEUE_WAIT）：同样在提交时省略按生效值比较
	otherQueueWait := active.OtherQueueWait
	if strings.TrimSpace(value.OtherQueueWait) != "" {
		parsed, err := time.ParseDuration(strings.TrimSpace(value.OtherQueueWait))
		if err != nil {
			return false
		}
		otherQueueWait = parsed
	}
	// 默认代理按规范值比较（幂等、无副作用）：写法不同但上游相同时不误报需要重启
	saved := config.Config{
		AuthStates: value.AuthStates, Proxy: config.CanonicalProxy(value.Proxy),
		InitTimeout: initTimeout, RequestTimeout: requestTimeout, FirstEventTimeout: firstEventTimeout,
		WarmWorkerLimit: value.WarmWorkerLimit, MaxActiveWorkers: value.MaxActiveWorkers,
		WarmStartupConcurrency: value.WarmStartupConcurrency,
		PerAccountConcurrency:  value.PerAccountConcurrency, AccountRPMLimit: active.AccountRPMLimit, TemporaryChat: value.TemporaryChat,
		IgnoreClientSeed: value.IgnoreClientSeed, RepeatPromptNonce: value.RepeatPromptNonce,
		MinOutputTokens: value.MinOutputTokens,
		RoutingStrategy: value.RoutingStrategy, UpstreamChannels: value.UpstreamChannels,
		WAABackend:     value.WAABackend,
		DowngradeGuard: active.DowngradeGuard,
		UltraExclusive: active.UltraExclusive, UltraIncludePro: active.UltraIncludePro, UltraWarmWorkerLimit: active.UltraWarmWorkerLimit,
		UltraMaxActiveWorkers: active.UltraMaxActiveWorkers, StreamPlaygroundModels: active.StreamPlaygroundModels,
		ProPool: active.ProPool, ProWarmWorkerLimit: active.ProWarmWorkerLimit, ProMaxActiveWorkers: active.ProMaxActiveWorkers,
		UltraOnlyModels: active.UltraOnlyModels, PaidOnlyModels: active.PaidOnlyModels,
		PrimaryModels: active.PrimaryModels, PrimaryQueueWait: primaryQueueWait, StreamDataHeartbeat: active.StreamDataHeartbeat,
		UltraPrimaryModels: active.UltraPrimaryModels, UltraPrimaryQueueWait: ultraPrimaryQueueWait, OtherQueueWait: otherQueueWait,
		OverloadRetry: active.OverloadRetry, OverloadPause: active.OverloadPause, QuotaProbeLimit: active.QuotaProbeLimit,
		ProxyPool: active.ProxyPool, OmniIgnoreSystemPrompt: active.OmniIgnoreSystemPrompt, OmniImageBinding: active.OmniImageBinding,
		ModelFallbacks: active.ModelFallbacks, ModelFallbackScope: active.ModelFallbackScope,
		StudioKeyDelaySeconds: active.StudioKeyDelaySeconds, AbnormalFinishError: active.AbnormalFinishError,
		ProxyPoolFixedAutoReplace: active.ProxyPoolFixedAutoReplace,
	}
	// 坏 IP 自动换的上限：提交时省略（旧版页面）按生效值比较
	if value.ProxyPoolFixedAutoReplace != nil {
		saved.ProxyPoolFixedAutoReplace = *value.ProxyPoolFixedAutoReplace
	}
	// 模型过载快速失败（OVERLOAD_RETRY、OVERLOAD_PAUSE）：提交时省略（旧版页面）按生效值比较
	if value.OverloadRetry != nil {
		saved.OverloadRetry = *value.OverloadRetry
	}
	if strings.TrimSpace(value.OverloadPause) != "" {
		parsed, err := time.ParseDuration(strings.TrimSpace(value.OverloadPause))
		if err != nil {
			return false
		}
		saved.OverloadPause = parsed
	}
	// 额度试探（QUOTA_PROBE_LIMIT）：提交时省略（旧版页面）按生效值比较
	if value.QuotaProbeLimit != nil {
		saved.QuotaProbeLimit = *value.QuotaProbeLimit
	}
	// 获取 API Key 的间隔：提交时省略（旧版页面）按生效值比较
	if value.StudioKeyDelay != nil {
		saved.StudioKeyDelaySeconds = *value.StudioKeyDelay
	}
	// 额度用完改用其他模型：提交时省略（旧版页面）按生效值比较，规则按规范写法比较
	if value.ModelFallbacks != nil {
		saved.ModelFallbacks, _ = config.NormalizeModelFallbacks(*value.ModelFallbacks)
	}
	if scope := config.NormalizeModelFallbackScope(value.ModelFallbackScope); scope != "" {
		saved.ModelFallbackScope = scope
	}
	if value.DowngradeGuard != nil {
		saved.DowngradeGuard = downgradeGuardFromAPI(*value.DowngradeGuard)
	}
	// 媒体设置：提交时省略（旧版页面）的字段按生效值比较，期限与大小按含义比较
	media, err := mediaSettingsFromInput(active.Media, value)
	if err != nil {
		return false
	}
	saved.Media = media
	// IP 池：提交时省略（旧版页面）按生效值比较；地址按规范值比较，写法不同但上游相同时不误报
	if value.ProxyPool != nil {
		poolSettings, err := config.NormalizeProxyPool(proxyPoolFromAPI(*value.ProxyPool))
		if err != nil {
			return false
		}
		// proxy_pool 不带固定分配的开关：按生效值比较
		poolSettings.Fixed = saved.ProxyPool.Fixed
		saved.ProxyPool = poolSettings
	}
	if value.ProxyPoolFixed != nil {
		saved.ProxyPool.Fixed = *value.ProxyPoolFixed
	}
	if value.UltraExclusive != nil {
		saved.UltraExclusive = *value.UltraExclusive
	}
	// 数据型心跳：提交时省略（旧版页面）按生效值比较
	if value.StreamDataHeartbeat != nil {
		saved.StreamDataHeartbeat = *value.StreamDataHeartbeat
	}
	// 视频模型忽略系统提示：提交时省略（旧版页面）按生效值比较
	if value.OmniIgnoreSystemPrompt != nil {
		saved.OmniIgnoreSystemPrompt = *value.OmniIgnoreSystemPrompt
	}
	// 视频模型带图校验值：提交时省略（旧版页面）按生效值比较
	if value.OmniImageBinding != nil {
		saved.OmniImageBinding = *value.OmniImageBinding
	}
	// 异常结束按错误返回：提交时省略（旧版页面）按生效值比较
	if value.AbnormalFinishError != nil {
		saved.AbnormalFinishError = *value.AbnormalFinishError
	}
	// 自动续写：提交时省略（旧版页面）按生效值比较
	saved.LongOutputEnabled, saved.LongOutputMaxTokens = active.LongOutputEnabled, active.LongOutputMaxTokens
	if value.LongOutputEnabled != nil {
		saved.LongOutputEnabled = *value.LongOutputEnabled
	}
	if value.LongOutputMaxTokens != nil {
		saved.LongOutputMaxTokens = *value.LongOutputMaxTokens
	}
	// 抗截断：提交时省略（旧版页面）按生效值比较，写出方式与结尾核对类别按规范写法比较
	saved.AntiTruncationEnabled, saved.AntiTruncationMaxRounds = active.AntiTruncationEnabled, active.AntiTruncationMaxRounds
	saved.AntiTruncationNonstreamFailure, saved.FullOutputWrap = active.AntiTruncationNonstreamFailure, active.FullOutputWrap
	saved.AntiTruncationBlockRetries, saved.AntiTruncationBlockSwitch = active.AntiTruncationBlockRetries, active.AntiTruncationBlockSwitch
	saved.AntiTruncationTailCheck = active.AntiTruncationTailCheck
	if value.AntiTruncationEnabled != nil {
		saved.AntiTruncationEnabled = *value.AntiTruncationEnabled
	}
	if value.AntiTruncationMaxRounds != nil {
		saved.AntiTruncationMaxRounds = *value.AntiTruncationMaxRounds
	}
	if value.AntiTruncationNonstreamFailure != nil {
		saved.AntiTruncationNonstreamFailure = *value.AntiTruncationNonstreamFailure
	}
	if value.AntiTruncationBlockRetries != nil {
		saved.AntiTruncationBlockRetries = *value.AntiTruncationBlockRetries
	}
	if value.AntiTruncationBlockSwitch != nil {
		saved.AntiTruncationBlockSwitch = *value.AntiTruncationBlockSwitch
	}
	if value.AntiTruncationTailCheck != nil {
		saved.AntiTruncationTailCheck = *value.AntiTruncationTailCheck
	}
	if value.FullOutputWrap != nil {
		saved.FullOutputWrap = *value.FullOutputWrap
	}
	// 自动打开内置工具：提交时省略（旧版页面）按生效值比较，按规范写法比较（空值按默认 early）
	saved.AutoBuiltinTools = active.AutoBuiltinTools
	if value.AutoBuiltinTools != nil {
		saved.AutoBuiltinTools = *value.AutoBuiltinTools
	}
	// 试用档：提交时省略（旧版页面）按生效值比较，模式按规范写法比较
	saved.TrialPlanMode, saved.TrialPlanRecheckDays = active.TrialPlanMode, active.TrialPlanRecheckDays
	if value.TrialPlanMode != nil {
		saved.TrialPlanMode = *value.TrialPlanMode
	}
	if value.TrialPlanRecheckDays != nil {
		saved.TrialPlanRecheckDays = *value.TrialPlanRecheckDays
	}
	if value.UltraIncludePro != nil {
		saved.UltraIncludePro = *value.UltraIncludePro
	}
	if value.UltraWarmWorkerLimit != nil {
		saved.UltraWarmWorkerLimit = *value.UltraWarmWorkerLimit
	}
	if value.UltraMaxActiveWorkers != nil {
		saved.UltraMaxActiveWorkers = *value.UltraMaxActiveWorkers
	}
	// Pro 号池设置：提交时省略（旧版页面）按生效值比较
	if value.ProPool != nil {
		saved.ProPool = *value.ProPool
	}
	if value.ProWarmWorkerLimit != nil {
		saved.ProWarmWorkerLimit = *value.ProWarmWorkerLimit
	}
	if value.ProMaxActiveWorkers != nil {
		saved.ProMaxActiveWorkers = *value.ProMaxActiveWorkers
	}
	// 补充池设置：提交时省略（旧版页面）按生效值比较
	extra := extraSettingsFromInput(value, active)
	saved.ExtraPool, saved.ExtraPoolMode, saved.ExtraPoolDefaultPaid = extra.ExtraPool, extra.ExtraPoolMode, extra.ExtraPoolDefaultPaid
	saved.ExtraPoolIncludeUltra, saved.ExtraWarmWorkerLimit, saved.ExtraMaxActiveWorkers =
		extra.ExtraPoolIncludeUltra, extra.ExtraWarmWorkerLimit, extra.ExtraMaxActiveWorkers
	if value.StreamPlaygroundModels != nil {
		saved.StreamPlaygroundModels = config.NormalizeModelList(*value.StreamPlaygroundModels)
	}
	if value.PrimaryModels != nil {
		saved.PrimaryModels = config.NormalizeModelList(*value.PrimaryModels)
	}
	if value.UltraPrimaryModels != nil {
		saved.UltraPrimaryModels = config.NormalizeModelList(*value.UltraPrimaryModels)
	}
	// 权益规则：提交时省略（旧版页面）按生效值比较
	if value.UltraOnlyModels != nil {
		saved.UltraOnlyModels = config.NormalizeModelList(*value.UltraOnlyModels)
	}
	if value.PaidOnlyModels != nil {
		saved.PaidOnlyModels = config.NormalizeModelList(*value.PaidOnlyModels)
	}
	// 单账户每分钟上限：提交时省略（旧版页面）按生效值比较
	if value.AccountRPMLimit != nil {
		saved.AccountRPMLimit = *value.AccountRPMLimit
	}
	overrides.Apply(&saved)
	return saved.AuthStates == active.AuthStates && saved.Proxy == active.Proxy &&
		saved.InitTimeout == active.InitTimeout && saved.RequestTimeout == active.RequestTimeout &&
		saved.FirstEventTimeout == active.FirstEventTimeout &&
		saved.WarmWorkerLimit == active.WarmWorkerLimit && saved.MaxActiveWorkers == active.MaxActiveWorkers &&
		saved.UltraExclusive == active.UltraExclusive && saved.UltraIncludePro == active.UltraIncludePro &&
		saved.UltraWarmWorkerLimit == active.UltraWarmWorkerLimit &&
		saved.UltraMaxActiveWorkers == active.UltraMaxActiveWorkers &&
		saved.ProPool == active.ProPool && saved.ProWarmWorkerLimit == active.ProWarmWorkerLimit &&
		saved.ProMaxActiveWorkers == active.ProMaxActiveWorkers && extraFieldsEqual(saved, active) &&
		saved.WarmStartupConcurrency == active.WarmStartupConcurrency &&
		saved.PerAccountConcurrency == active.PerAccountConcurrency && saved.AccountRPMLimit == active.AccountRPMLimit &&
		saved.TemporaryChat == active.TemporaryChat &&
		saved.IgnoreClientSeed == active.IgnoreClientSeed && saved.RepeatPromptNonce == active.RepeatPromptNonce &&
		saved.AbnormalFinishError == active.AbnormalFinishError &&
		saved.MinOutputTokens == active.MinOutputTokens && saved.StreamDataHeartbeat == active.StreamDataHeartbeat &&
		saved.OmniIgnoreSystemPrompt == active.OmniIgnoreSystemPrompt && saved.OmniImageBinding == active.OmniImageBinding &&
		saved.LongOutputEnabled == active.LongOutputEnabled && saved.LongOutputMaxTokens == active.LongOutputMaxTokens &&
		antiTruncationFieldsEqual(saved, active) && autoBuiltinToolsEqual(saved, active) && trialPlanFieldsEqual(saved, active) &&
		saved.RoutingStrategy == active.RoutingStrategy &&
		slices.Equal(saved.UpstreamChannels, active.UpstreamChannels) && saved.WAABackend == active.WAABackend &&
		saved.DowngradeGuard.Equal(active.DowngradeGuard) &&
		slices.Equal(saved.StreamPlaygroundModels, active.StreamPlaygroundModels) &&
		slices.Equal(saved.PrimaryModels, active.PrimaryModels) && saved.PrimaryQueueWait == active.PrimaryQueueWait &&
		slices.Equal(saved.UltraPrimaryModels, active.UltraPrimaryModels) && saved.UltraPrimaryQueueWait == active.UltraPrimaryQueueWait &&
		saved.OtherQueueWait == active.OtherQueueWait &&
		saved.OverloadRetry == active.OverloadRetry && saved.OverloadPause == active.OverloadPause &&
		saved.QuotaProbeLimit == active.QuotaProbeLimit &&
		slices.Equal(saved.UltraOnlyModels, active.UltraOnlyModels) && slices.Equal(saved.PaidOnlyModels, active.PaidOnlyModels) &&
		saved.ModelFallbacks == active.ModelFallbacks && saved.ModelFallbackScope == active.ModelFallbackScope &&
		saved.StudioKeyDelaySeconds == active.StudioKeyDelaySeconds &&
		saved.ProxyPool.Equal(active.ProxyPool) && saved.Media.Equal(active.Media) &&
		saved.ProxyPoolFixedAutoReplace == active.ProxyPoolFixedAutoReplace
}

var _ aistudio.Service = (*runtimeManager)(nil)
var _ aistudio.VideoService = (*runtimeManager)(nil)
var _ aistudio.FileService = (*runtimeManager)(nil)
var _ aistudio.BidiService = (*runtimeManager)(nil)
var _ aistudio.TranscriptionService = (*runtimeManager)(nil)
var _ api.AdminService = (*runtimeManager)(nil)
