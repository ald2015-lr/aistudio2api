package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// closeRuntimeHooks 为关闭运行时（newRuntime 返回的 closeRuntime）的测试钩子，只给包内测试用，生产为空：beforeWorkersClose 在关闭 Worker
// 之前调用，测试据此断言登记表与模型目录缓存在关闭 Worker 之前已经落盘（被强杀时不丢）
var closeRuntimeHooks struct {
	beforeWorkersClose atomic.Pointer[func()]
}

// newRuntimeHooks 为装配运行时（newRuntime）的测试钩子，只给包内测试用，生产为空：rpcTransport 非空时代替协议客户端普通 RPC 的
// MakerSuite HTTP 传输（公共头发现与 HTTP 发送；外面照常包着认证续签重放），测试据此把管理验证的接口复核、目录同步等接到本地假上游，
// 不连外网。只在装配时读一次；受保护的生成请求（WorkerProtectedTransport）仍用 MakerSuite HTTP 传输，启动 Worker 之后才会用到
var newRuntimeHooks struct {
	rpcTransport atomic.Pointer[aistudio.RPCTransport]
}

// newRuntime 装配单个生成服务实例
func newRuntime(
	launchCtx context.Context,
	lifecycle context.Context,
	cfg config.Config,
	requests *requestRegistry,
	proxyPool *proxyPool,
) (*trackedService, *runtimeAdmin, func() error, error) {
	if err := launchCtx.Err(); err != nil {
		return nil, nil, nil, err
	}
	startedAt := time.Now()
	requests.log("service", "INFO", "运行时装配 | 1/3 | 载入账户")
	store := aistudio.NewAccountStore(strings.Split(cfg.AuthStates, ",")...)
	loadStartedAt := time.Now()
	accounts, loadFailures := store.LoadTolerant()
	loadElapsed := time.Since(loadStartedAt).Round(time.Millisecond)
	for _, failure := range loadFailures {
		requests.log("service", "WARN", "跳过无法载入的账户目录 | 错误="+strings.TrimSpace(failure.Error()))
	}
	// 载入账户（读全部账户目录）的耗时单独一行，启动时并行载入值不值得做按它判断（见 docs/upstream-port.md 第二节第 9 项）。
	// 不以“运行时装配”开头：tools/diag_build.sh 把“运行时装配 | 1/3”记为一次服务启动
	requests.log("service", "INFO", fmt.Sprintf(
		"账户载入完成 | 账户=%d | 跳过=%d | 耗时=%s", len(accounts), len(loadFailures), loadElapsed,
	))
	logDeviceBoundSessions(requests, accounts, "启动时")
	if err := launchCtx.Err(); err != nil {
		return nil, nil, nil, err
	}
	camoufoxPath, login, err := prepareWAABackend(launchCtx, cfg, requests, len(accounts))
	if err != nil {
		return nil, nil, nil, err
	}
	// 账户默认启用：先载入停用原因（载入前写出上一代实例未保存的变化），再在建立账户池、固定出口与 Worker 之前
	// 把没有手动停用记录的停用账户改为启用，后续的状态推导与模型目录同步把它们当作普通的启用账户
	accountDisableNotes.load(store.PrimaryDirectory(), requests)
	enableUnmarkedAccounts(accounts, requests, "启动时")

	requests.log("service", "INFO", "运行时装配 | 3/3 | 创建协议客户端")
	// IP 池（进程级）先按本次配置生效，再给还没进入账户池的账户对象写默认出口：账户池、公共头与 Go 侧请求第一次就按带绑定的
	// EffectiveProxy 取出口（见 proxy_pool.go）。坏 IP 自动换的上限先于 configure 设置：第一次生效时要读到它（读回的熔断提示）
	proxyPool.setFixedAutoReplace(cfg.ProxyPoolFixedAutoReplace)
	proxyPool.configure(cfg.ProxyPool, cfg.Proxy, proxyPoolCapacity(cfg, hasProAccounts(accounts)))
	// 固定分配：账户进账户池、第一次 prime 之前按载入的账户一次对齐完（之后 prime 不再惰性分配）
	proxyPool.prepareFixed(accounts)
	for _, account := range accounts {
		proxyPool.prime(account)
	}
	pool := aistudio.NewAccountPool(accounts, cfg.PerAccountConcurrency)
	configurePool(pool, cfg)
	headers, err := newAccountHeaderProvider(accounts, cfg.Proxy)
	if err != nil {
		return nil, nil, nil, err
	}
	transport, err := aistudio.NewMakerSuiteHTTPTransport(aistudio.HTTPTransportOptions{
		Pool: pool, Signer: aistudio.NewSigner(), Headers: headers, GlobalProxy: cfg.Proxy,
	})
	if err != nil {
		headers.Close()
		return nil, nil, nil, err
	}
	workers := newAccountWorkerManager(
		pool, accounts, requests, camoufoxPath, cfg.Proxy, cfg.InitTimeout,
		cfg.WarmWorkerLimit, cfg.MaxActiveWorkers, cfg.WarmStartupConcurrency, cfg.TemporaryChat,
	)
	workers.setUltraCapacity(cfg.UltraWarmWorkerLimit, cfg.UltraMaxActiveWorkers)
	workers.setProCapacity(cfg.ProWarmWorkerLimit, cfg.ProMaxActiveWorkers)
	// 补充池（见 extra_pool.go）：启动流程不经过 applyLiveSettings，这里写一次设置（账户池里的规则由 configurePool 写入）
	workers.setExtraSettings(extraSettingsOf(cfg))
	// 平均调用（ROUTING_STRATEGY=balanced，见 balanced.go）：启动流程不经过 applyLiveSettings，这里写一次开关
	workers.setBalanced(cfg.RoutingStrategy == aistudio.RoutingBalanced)
	// 按需替换与扩容的启动宽限、每分区每分钟的替换上限（N6，见 replace_rate.go）
	workers.replaceGrace.Store(int64(rotationWarmupGrace))
	workers.replacements.limit.Store(replacementsPerMinute)
	workers.proxyPool = proxyPool
	protected, err := aistudio.NewWorkerProtectedTransport(aistudio.WorkerProtectedTransportOptions{
		Transport: transport, Workers: workers, SetupTimeout: cfg.InitTimeout,
	})
	if err != nil {
		transport.CloseIdleConnections()
		headers.Close()
		return nil, nil, nil, errors.Join(err, workers.Close())
	}
	requestContext, err := aistudio.NewPoolRequestContextProvider(pool)
	if err != nil {
		transport.CloseIdleConnections()
		headers.Close()
		return nil, nil, nil, errors.Join(err, workers.Close())
	}
	refresher := newAuthRuntimeRefresher(workers, headers, requests, cfg.Proxy)
	workers.refresher = refresher
	// 普通 RPC 的发送：生产为 MakerSuite HTTP 传输；包内测试经 newRuntimeHooks 换成本地假上游
	var rpcTransport aistudio.RPCTransport = transport
	if hooked := newRuntimeHooks.rpcTransport.Load(); hooked != nil {
		rpcTransport = *hooked
	}
	client, err := aistudio.NewClient(aistudio.ClientOptions{
		Transport:       &authRetryTransport{transport: rpcTransport, refresher: refresher},
		Protected:       &authRetryProtectedTransport{transport: protected, refresher: refresher},
		ContextProvider: requestContext,
	})
	if err != nil {
		transport.CloseIdleConnections()
		headers.Close()
		return nil, nil, nil, errors.Join(err, workers.Close())
	}
	pooled, err := aistudio.NewPooledService(pool, client)
	if err != nil {
		transport.CloseIdleConnections()
		headers.Close()
		return nil, nil, nil, errors.Join(err, workers.Close())
	}
	service := newTrackedService(lifecycle, pooled, pool, requests, workers, cfg.RequestTimeout)
	// 出口限流判定（见 egress_guard.go）与冷启动闸门：闸门按账户取出口键与分区通道，补位并发按 WARM_STARTUP_CONCURRENCY 计算（热更新即生效）
	service.egress = newEgressGuard(pool, requests)
	coldStartGate := service.egressColdStartGate()
	workers.coldStartGate.Store(&coldStartGate)
	// 坏号记忆（见 bad_accounts.go）：连续裸限流的账号移出冷启动候选，出口判定的“冷号首发被拒”不计它们；记录跨重启保留
	badAccounts := openBadAccountMemory(badAccountPath(), requests)
	workers.badAccounts.Store(badAccounts)
	service.egress.badAccount = badAccounts.bad
	// 今日发送数（平均调用用，见 quota_usage_store.go）：文件是今天（太平洋时间）的才并回账户池；只在平均调用开启时写盘
	quotaUsage := openQuotaUsageStore(quotaUsagePath(), pool, requests)
	workers.balancedState.store.Store(quotaUsage)
	// 登录复核（见 auth_recheck.go）：租约路径上的上游 401 先记疑似登录失效、写短冷却，用磁盘 Cookie 复核仍是 401 才标需要登录
	service.authRecheck = newAuthRecheck(service)
	if service.authRecheck != nil {
		pool.SetAuthFailureGate(service.authRecheck.gate)
	}
	service.firstEventTimeout.Store(int64(cfg.FirstEventTimeout))
	// 账户因登录失效退出调度后用合并推送更新管理页，不为单个账户立即推送全部账户状态
	refresher.publish = service.publishModelAccess
	service.quota = newQuotaSharing(store.PrimaryDirectory(), requests)
	service.permissionDenied = openPermissionDeniedRegistry(store.PrimaryDirectory(), requests)
	// 组织停用 AI Studio 的账户（见 org_disabled.go）：登记表跨重启保留，载入账户池后恢复标记，重启后仍不参与调度
	service.orgDisabled = openOrgDisabledRegistry(store.PrimaryDirectory(), requests)
	// 重启或更新后仍是需要登录的账户（见 auth_required.go）：登记表跨重启保留，模型目录缓存恢复之后按记录恢复
	service.authRequired = openAuthRequiredRegistry(store.PrimaryDirectory(), requests)
	// 需要登录记录到了复核时间时低速启动浏览器只判定登录（见 auth_review.go），服务进入运行后与 keepWarm 一起开始
	service.authReview = newAuthReview(service)
	// 续签换掉登录签名 Cookie 时在提交处更新各登记表记下的登录签名，不当作重新上传，并按续签成功清除需要登录记录（见 authRuntimeRefresher.renewed）
	refresher.renewed = service.noteRenewed
	// 服务停止期间替换了认证文件或删除了账户目录：账户池与登记表都载入后对照一次（账户目录扫描第一次看到的文件只记作基准）；
	// 按登录签名清除了登记的账户在新账户自动处理队列建好后加入验证（见 reconcileAuthFiles）
	reconciled := append(service.reconcilePermissionDenied(), service.reconcileOrgDisabled()...)
	// 单模型 403 冷却的递增档位随登记保存（见 permissionDeniedLevel）：对账之后种回，重启后冷却到期再 403 时接着升档、不从第 1 档重新计
	service.seedForbiddenLevels(time.Now())
	// 按登记整理需要验证账号的暂停（见 reconcileVerifyRequiredPauses）：只在一个模型上要求验证的账户把整户暂停改为只暂停这个模型，
	// 两个及以上模型、还没有暂停的补写整户暂停。要在对照之后（认证文件已更新的账户先清除登记）、首次预热之前，免得预热为它们冷启动 Worker
	// 只为再吃一次 403，也免得只在一个模型上要求验证的账户的 Worker 被当成整户暂停释放
	service.reconcileVerifyRequiredPauses(time.Now())
	// 试用档记录（订阅不含此模型，见 plan_limits.go）：从 403 登记补种，并删掉对应通道的阶梯冷却；只补最近一次清除之后的、还没有记录的格，
	// 每次启动都跑、结果一样。要在首次预热之前
	service.seedPlanLimits(time.Now())
	service.ignoreSeed.Store(cfg.IgnoreClientSeed)
	service.repeatNonce.Store(cfg.RepeatPromptNonce)
	service.minOutputTokens.Store(int64(cfg.MinOutputTokens))
	service.setLongOutput(cfg.LongOutputEnabled, cfg.LongOutputMaxTokens)
	// 抗截断（ANTI_TRUNCATION_*、FULL_OUTPUT_WRAP）：启动时静默应用，保存设置时另写一行（见 hot_config.go）；.env 里取值无效的项已按默认值
	// 记入无效项（启动日志与管理页提示）
	service.setAntiTruncation(antiTruncationSettingsOf(cfg))
	// 自动打开内置工具（AUTO_BUILTIN_TOOLS，docs/auto-tools.md 2.2）：启动时静默应用（默认 early），保存设置时另写一行（见 hot_config.go）
	service.setAutoBuiltinTools(config.AutoBuiltinToolsOrDefault(cfg.AutoBuiltinTools))
	service.setOmniImageBinding(cfg.OmniImageBinding)
	service.setAbnormalFinishError(cfg.AbnormalFinishError)
	service.setDowngradeGuard(cfg.DowngradeGuard)
	service.setStreamPlaygroundModels(cfg.StreamPlaygroundModels)
	service.setPrimaryModelSettings(cfg.PrimaryModels, cfg.PrimaryQueueWait, cfg.UltraPrimaryModels, cfg.UltraPrimaryQueueWait)
	service.setOtherQueueWait(cfg.OtherQueueWait)
	// 模型过载快速失败（OVERLOAD_RETRY、OVERLOAD_PAUSE，见 overload_guard.go）：热更新只在保存设置时应用，启动后生效的就是这里设置的值
	service.setOverloadSettings(cfg.OverloadRetry, cfg.OverloadPause)
	// 额度试探（QUOTA_PROBE_LIMIT，见 quota_probe.go）：启动时静默应用，保存设置时另写一行
	service.setQuotaProbeLimit(cfg.QuotaProbeLimit)
	service.setModelFallbacks(cfg.ModelFallbacks, cfg.ModelFallbackScope)
	// 模型目录写盘缓存：一次加锁恢复账户池与 Client 的目录与权益（含 Pro/Ultra 的权益头），启动时不发目录请求即可预热，
	// 后台只低速刷新缺失与过期的账户（见 catalog_cache.go、catalog_sync.go）。要在账户目录扫描与新账户处理开始之前
	catalogCache := openCatalogCache(catalogCacheDir, requests)
	service.catalogSync.attach(catalogCache, catalogCache.restore(pool, client, pool.BuildEnabled()))
	// 按需要登录记录恢复（见 restoreAuthRequired）：重启前浏览器停在登录页的账户挂上保持、仍不可调度；接口证据等疑似停放，冷启动与选号排在最后。
	// 装上这个修复的那一次重启就生效：旧版本目录缓存里的需要登录记录（ar）迁入为停放的疑似；模型目录缓存最后是旧版本写的（回退旧版本
	// 一段时间后再升级）时，需要重新登录的记录降为停放的疑似、交给后台复核。要在首次预热之前
	restoreSummary := service.restoreAuthRequired(catalogCache.legacyAuthMarks(), catalogCache.writtenByOlderVersion())
	// Drive 授权状态跨重启保留（见 drive_state.go）：账户池载入认证文件后、开始调度之前恢复，gemini-omni 的视频输入（及不能内联的图片）不必重新试号
	driveStates := openDriveStateMemory(driveStatePath(), requests)
	driveStates.attach(pooled)
	service.driveStates = driveStates
	admin := newRuntimeAdmin(lifecycle, pool, store, service, requests, login, workers, headers, cfg)
	// 启动、停止步骤变化时推送状态（见 service_step.go）
	service.setStatusPublisher(func() { admin.publishStatus(lifecycle) })
	// 新账户自动处理：先载入处理记录，再开始扫描目录，保证扫描导入的账户能进入队列
	admin.onboard = newAccountOnboarder(admin, store.PrimaryDirectory())
	service.reauthOnboard.Store(admin.onboard)
	// 服务停止期间重新上传的认证文件（见 auth_file_stamps.go）：对照上次正常关闭时写下的记录，失效账户按重新上传处理、加入验证；
	// 要在开始处理队列与扫描目录之前。stampsToken 为本实例的编号，关闭时只有最新装配的实例写出新的记录
	stampsToken := authFileStampsOwner.Add(1)
	admin.reconcileAuthFiles(loadAuthFileStamps(authFileStampsPath(), requests), reconciled)
	// 停服期间重新上传的已在上面按重新上传清除记录：之后写一行恢复的汇总（持久）
	service.logAuthRestoreSummary(restoreSummary)
	go admin.onboard.run(lifecycle)
	// 生成服务实例存活期间自动识别新增、删除与重新登录的账户目录
	go admin.watchAccountDirectories(lifecycle)
	// 装配成功后 IP 池的推送目标切换为新账户池（装配失败时旧生成服务的账户池仍是推送目标）；之后旧生成服务的 refresh 被忽略，
	// 旧实例浏览器的归还按账户 ID 推给新账户池。端口冷却的回调同时换成新生成服务的（撤回误伤的逐级冷却、换端口重启 Worker，
	// 见 proxy_pool_egress.go）
	proxyPool.setPortCooledHook(service.proxyPortCooled)
	// 挑空闲端口时把出口判定为限流的端口排在最后（见 proxyPool.pickFreeLocked）：新 Worker 不分到受限出口上，启动出口的预测与之一致
	proxyPool.setLimitedEgress(service.egress.limitedKeys)
	// 固定分配的端口暂停与恢复、开启与关闭改了账户页的状态与固定端口：合并推送账户列表（请求少时不必等下一次请求结束）
	proxyPool.setAccountsChangedHook(service.publishModelAccess)
	proxyPool.attach(pool)
	requests.log("service", "INFO", fmt.Sprintf(
		"协议运行时就绪 | 账户=%d | 耗时=%s",
		len(accounts), time.Since(startedAt).Round(time.Millisecond),
	))
	logPoolRuleNotes(requests, cfg)
	logExtraPoolEnabled(requests, cfg)
	closeRuntime := func() error {
		// 管理页启停账户的后台收尾（见 account_transition.go）：先取消并等它们退出，之后不会再为账户关闭 Worker
		admin.transitions.close()
		// 停用原因与新账户处理记录都是合并几秒后才写文件，关闭时立即写出，退出前的变化不会丢失
		admin.onboard.flush()
		accountDisableNotes.flush()
		// 需要登录记录、403 无权限与组织停用的登记（平时几秒内合并写入）与模型目录缓存（平时最多每 30 秒）在关闭 Worker 之前先写出：
		// 关闭 Worker 是关停里最长、最可能被强杀的一段（./start.sh restart 等 STOP_TIMEOUT 90 秒后直接 SIGKILL），原先它们排在关闭 Worker
		// 之后，被强杀时最后几秒的 403 登记与组织停用（重启后整个丢失）、最近 30 秒的目录缓存都会丢。关闭期间的变化在最后再写一次
		service.authRequired.flush()
		service.permissionDenied.flush()
		service.orgDisabled.flush()
		if flushErr := catalogCache.flush(); flushErr != nil {
			requests.log("service", "WARN", "模型目录缓存写入失败 | 错误="+flushErr.Error())
		}
		// 只有轮换 Cookie 变化、还没写盘的认证状态（最多 30 秒，见 aistudio/cookie_write.go）：先在关闭 Worker 之前写出并改为直接写盘
		// （Worker 多、关闭超过 STOP_TIMEOUT 被强杀时也已落盘），Worker 都关了之后再写一次，收尾仍在进行的请求的写回
		if flushErr := pool.SetStorageDeferral(false); flushErr != nil {
			requests.log("service", "WARN", "暂存的认证 Cookie 写盘失败 | 错误="+flushErr.Error())
		}
		if hook := closeRuntimeHooks.beforeWorkersClose.Load(); hook != nil {
			(*hook)()
		}
		err := workers.Close()
		if flushErr := pool.FlushAllDeferredStorage(); flushErr != nil {
			requests.log("service", "WARN", "暂存的认证 Cookie 写盘失败 | 错误="+flushErr.Error())
		}
		// Worker 都已关闭、暂存的 Cookie 已写盘：冻结认证文件写入（之后还在收尾的请求的写回一律丢弃，见 aistudio.FreezeStorageWrites），
		// 再写下各账户认证文件的状态，下次启动对照服务停止期间重新上传的认证文件（见 auth_file_stamps.go）。原先这份记录写出之后在途请求
		// 写回的 Cookie 会改掉认证文件，下次启动被当成服务停止期间的重新上传，清掉 403 无权限与组织停用的登记并排队验证
		pool.FreezeStorageWrites()
		saveAuthFileStamps(authFileStampsPath(), pool, stampsToken, requests)
		// 推迟写盘的模型资格成功时间（最多 30 秒，见 aistudio/model_access_deferral.go）：Worker 都关了、收尾的请求都已记下成功之后写出，
		// 之后改为立即写
		if flushErr := pool.SetModelAccessDeferral(false); flushErr != nil {
			requests.log("service", "WARN", "推迟的模型资格成功时间写盘失败 | 错误="+flushErr.Error())
		}
		// Worker 关闭时归还的端口改变了亲和与归属：立即写出 IP 池记录
		proxyPool.flush()
		transport.CloseIdleConnections()
		headers.Close()
		// 403 无权限账户、组织停用账户与需要登录记录的登记已在关闭 Worker 之前写出：这里再写出关闭期间的变化（没有变化时是空操作）
		service.permissionDenied.flush()
		service.orgDisabled.flush()
		service.authRequired.flush()
		// 模型目录缓存同样已在关闭 Worker 之前写出（停止服务时调度器退出前也写过）；这里写出关闭期间的变化（没有变化时是空操作）
		if flushErr := catalogCache.close(); flushErr != nil {
			requests.log("service", "WARN", "模型目录缓存写入失败 | 错误="+flushErr.Error())
		}
		// 坏号记忆平时最多每 30 秒（badAccountSaveInterval）写一次，停止服务时已写过；关闭时再兜底写出
		if flushErr := badAccounts.close(); flushErr != nil {
			requests.log("service", "WARN", "坏号记忆写入失败 | 错误="+flushErr.Error())
		}
		// 今日发送数平时由 keepWarm 每 30 秒写一次（只在平均调用开启时），停止服务时已写过（finishStop）；关闭时再兜底写出（没有变化时是空操作）
		if flushErr := quotaUsage.close(pool, workers.balancedOn()); flushErr != nil {
			requests.log("service", "WARN", "今日发送数写入失败 | 错误="+flushErr.Error())
		}
		// Drive 授权状态记录平时最多每 30 秒写一次，关闭时立即写出；之后的变化不再写盘（新一代生成服务另开一份）
		pooled.SetDriveObserver(nil)
		if flushErr := driveStates.close(); flushErr != nil {
			requests.log("service", "WARN", "Drive 授权状态记录写入失败 | 错误="+flushErr.Error())
		}
		return err
	}
	return service, admin, closeRuntime, nil
}

// configurePool 把配置里属于账户池的设置写入新建的账户池：路由策略、上游通道、号池划分规则（PRO_POOL、ULTRA_INCLUDE_PRO）、
// 权益规则与单账户每分钟上限（ACCOUNT_RPM_LIMIT）。
// 必须在创建 Worker 管理器、同步目录与预热之前调用，第一次 Worker 分区与预热目标就按正确的号池成员计算
func configurePool(pool *aistudio.AccountPool, cfg config.Config) {
	// 出口键按账户固定代理或全局代理计算（见 aistudio.EgressKey）：先设全局代理，账户按出口分组；PROXY 变化本来就要重建运行时
	pool.SetGlobalProxy(cfg.Proxy)
	pool.SetRoutingStrategy(cfg.RoutingStrategy)
	pool.SetUpstreamChannels(upstreamChannels(cfg.UpstreamChannels))
	pool.SetPoolRules(cfg.UltraIncludePro, cfg.ProPool)
	// 补充池规则（EXTRA_POOL、EXTRA_POOL_INCLUDE_ULTRA、EXTRA_POOL_DEFAULT_PAID，见 extra_pool.go）：关闭时规范化为零值，与初值相同，
	// 什么也不做（不递增任何版本）；运行中由 applyLiveFields 热更新
	pool.SetExtraPoolRules(extraRulesOf(cfg))
	// 权益规则（ULTRA_ONLY_MODELS、PAID_ONLY_MODELS）：第一次建立候选集之前写入；运行中由 applyLiveFields 热更新
	pool.SetModelTierRules(cfg.UltraOnlyModels, cfg.PaidOnlyModels)
	// 试用档（TRIAL_PLAN_MODE、TRIAL_PLAN_RECHECK_DAYS，见 plan_limits.go）：启动播种之前写入；运行中由 applyLiveFields 热更新
	pool.SetPlanLimitMode(config.TrialPlanOff(cfg.TrialPlanMode))
	pool.SetPlanRecheckDays(cfg.TrialPlanRecheckDays)
	// 账户池构造时不限速（0），这里按配置打开；运行中由 applyLiveFields 热更新
	pool.SetAccountRateLimit(cfg.AccountRPMLimit)
}

// accountWorkerManager 管理每账户的长驻 WAA worker
type accountWorkerManager struct {
	// extraState 为补充池的设置、标记与叠加视图缓存（见 extra_pool.go）
	extraState
	// replacements 为各分区最近一分钟的按需替换（每分钟上限，见 replace_rate.go）；replaceGrace 为按需替换与扩容不换刚就绪的 Worker 的宽限
	// （见 pickReplaceVictim）。两者都只在 newRuntime 打开，测试直接构造的管理器不限
	replacements replacementRate
	replaceGrace atomic.Int64
	// badAccounts 为坏号记忆（连续裸限流的账号移出冷启动候选，见 bad_accounts.go）；只在 newRuntime 挂上，测试构造的管理器为空（不调整候选）
	badAccounts atomic.Pointer[badAccountMemory]
	// balanced 为平均调用开关（ROUTING_STRATEGY=balanced，启动时与热更新时由 setBalanced 写入），balancedState 为它的今日发送数缓存、
	// 状态页概况与写盘记录（见 balanced.go）；测试构造的管理器默认关闭
	balanced      atomic.Bool
	balancedState balancedState
	// bootstrapCache 为预热概况的短时缓存（见 bootstrapSummary）；bootstrapVersion 为计算前读到的号池规则版本
	bootstrapMu      sync.Mutex
	bootstrapCache   aistudio.BootstrapSummary
	bootstrapAt      time.Time
	bootstrapVersion uint64
	mu               sync.RWMutex
	fillMu           sync.Mutex
	rebalanceMu      sync.Mutex
	pool             *aistudio.AccountPool
	accounts         map[string]*accountWorker
	openings         map[string]chan struct{}
	// reaping 为各分区正在锁外关闭的空闲回收数（见 reapIdleWorkerIn），由 rebalanceMu 保护：大于 0 时同分区的按需启动不选替换对象，
	// 等回收关完、按空槽扩容
	reaping map[aistudio.PoolScope]int
	// openingSet 是 openings 的无锁镜像，供状态接口读取正在启动的账户
	openingSet sync.Map
	// warmFailures 记录预热失败的账户与时间，冷却期内不再反复尝试
	warmFailMu   sync.Mutex
	warmFailures map[string]time.Time
	// 启动失败后清理浏览器缓存的状态（见 healBrowserCache），由 cacheHealMu 保护，map 第一次写入时创建：
	// cacheHealedAt 为最近清理（或正在清理）的账户与时间，同一账户 10 分钟内最多清理一次；cacheHealPending 为清理过缓存、
	// 还没有下一次启动结果的账户与清理时间；cacheHealMisses 为连续无效的清理数；cacheHealPausedUntil 为连续无效后暂停清理的截止时间
	cacheHealMu          sync.Mutex
	cacheHealedAt        map[string]time.Time
	cacheHealPending     map[string]time.Time
	cacheHealMisses      int
	cacheHealPausedUntil time.Time
	// warmIdleReason 与 warmIdleAt 用于预热等待原因的日志去重
	warmIdleReason string
	warmIdleAt     time.Time
	// firstWarm 为各分区的首轮预热是否还没出结果（见 first_warm.go）
	firstWarm firstWarmState
	// fill* 为预热循环的实时状态，供管理页显示
	fillActive    atomic.Bool
	fillInflight  atomic.Int32
	fillLaunched  atomic.Int32
	fillStartedAt atomic.Int64
	fillLoopAt    atomic.Int64
	// hotModels 为预热池中被大量账户长时间冷却的模型，预热选号时优先避开在这些模型上冷却的账户
	hotModels       atomic.Pointer[[]string]
	requests        *requestRegistry
	camoufox        string
	globalProxy     string
	initTimeout     atomic.Int64
	warmTarget      atomic.Int64
	maxActive       atomic.Int64
	ultraWarmTarget atomic.Int64
	ultraMaxActive  atomic.Int64
	proWarmTarget   atomic.Int64
	proMaxActive    atomic.Int64
	warmConcurrency atomic.Int64
	temporaryChat   atomic.Bool
	lifecycle       context.Context
	cancel          context.CancelFunc
	closed          bool
	signalMu        sync.Mutex
	signal          chan struct{}
	dispatch        *dispatchQueue
	victimMu        sync.Mutex
	victims         map[string]struct{}
	// poolChangesForwarded 只给包内测试：forwardPoolChanges 每转发完一次账户池变化（唤醒各队首与淘汰循环之后、等下一次变化之前）调用，
	// 生产为空
	poolChangesForwarded atomic.Pointer[func()]
	// retirements 为账号进入长时间冷却、等待空闲后淘汰的驻留 Worker（见 worker_retire.go），retirePending 为其数量的无锁镜像；
	// retireWake 唤醒淘汰循环（容量 1，重复唤醒合并）；afterRetire 在淘汰成功后补齐预热，由生成服务按运行状态设置
	retireMu      sync.Mutex
	retirements   map[string]*retirement
	retirePending atomic.Int32
	retireWake    chan struct{}
	afterRetire   atomic.Pointer[func()]
	// drains 为排空中的账号（见 worker_drain.go），由 drainMu 保护；账户池的排空标记只在 drainMu 内设置与清除，两边始终一致
	drainMu sync.Mutex
	drains  map[string]*drainState
	// resets 为进行中的后台关闭失败 Worker（见 worker_reset.go），按账户与 Worker 版本登记，由 resetMu 保护（只在登记与移除时短暂持有）；
	// resetHolds 为 ResetAll 暂停登记的层数，resetClosed 在 Close 后为真，这两种情况下不再登记；resetWG 跟踪后台 goroutine，
	// ResetAll 与 Close 取消后等它们退出；resetLimit 为后台等待独占租约的上限（纳秒，0 为排空超时），测试调低
	resetMu     sync.Mutex
	resets      map[workerResetKey]*workerReset
	resetHolds  int
	resetClosed bool
	resetWG     sync.WaitGroup
	resetLimit  atomic.Int64
	// primaryModels 为两份主用模型（PRIMARY_MODELS 与 ULTRA_PRIMARY_MODELS，由生成服务设置），按分区与热门模型一起判断死槽位、
	// 挑替补与放置请求（见 worker_drain.go）；
	// requestTimeout 为请求超时（REQUEST_TIMEOUT），排空超时按它与总时长上限计算；serviceActive 返回生成服务是否在运行，替补只在运行时启动
	primaryModels  atomic.Pointer[workerPrimaryModels]
	requestTimeout atomic.Int64
	serviceActive  atomic.Pointer[func() bool]

	// quotaOverview 为 keepWarm 与主用模型供给同一周期统计的号池额度一览（见 quota_overview.go），接口只读缓存；
	// quotaOverviewRetry 为上一次统计时候选索引不可用、下一个周期再试；quotaOverviewCompute 只给包内测试（数统计次数），生产为空，用账户池
	quotaOverview        atomic.Pointer[quotaOverviewSnapshot]
	quotaOverviewRetry   atomic.Bool
	quotaOverviewCompute func(time.Time) (aistudio.QuotaOverview, error)

	// primarySupply 为 keepWarm 定期统计的主用模型供给（见 primary_supply.go），状态接口只读缓存
	primarySupply  atomic.Pointer[primarySupplySnapshot]
	backgroundMu   sync.Mutex
	background     context.Context
	stopBackground context.CancelFunc
	// startupSlots 限制同时冷启动的浏览器 Worker 数，容量随 warmConcurrency 热更新（见 startupSlots）
	startupSlots startupSlots
	// reviewSlots 为占用中的后台复核名额（见 tryAcquireReviewSlot）：后台浏览器复核的启动只用它，不占 startupSlots
	reviewSlots atomic.Int32
	// refresher 在 Worker 启动阶段确认登录失效时恢复认证；为空时只把账户标为需要登录
	refresher *authRuntimeRefresher
	// launch 启动单个账户的 WAA Worker，为空时使用 newWAAWorker（测试替换为不启动浏览器的实现）
	launch func(context.Context, string, camoufoxnative.Options) (*aistudio.NativeWorker, error)
	// ensureHook 只给测试：每次 ensureWorker 开始时（第一步之前）以账户 ID 调用，测试据此数冷启动的尝试或在那一刻改变状态；生产为 nil
	ensureHook func(accountID string)
	// coldStartGate 为冷启动闸门（出口限流期间按路径放行，见 egress_guard.go）；nil 时不限
	coldStartGate atomic.Pointer[coldStartGateFunc]
	// parked 为停放的疑似账户与各自的原判定（需要登录记录里种类为停放的疑似的，见 auth_required.go）：冷启动与选号路径排在最后
	// （见 deferParked、splitParked），由生成服务的 publishParked 写入；nil 时为空
	parked atomic.Pointer[map[string]parkedAccount]
	// authRequired 为账户确认需要登录后写需要登录记录与“账号需要登录”日志的生成服务回调（见 worker_unschedulable.go）；newTrackedService 挂上，
	// nil 时只登记释放 Worker、不写日志
	authRequired atomic.Pointer[authRequiredHook]
	// browserReady 为新启动的浏览器已登录（startAuthenticatedWorker 成功）时的生成服务回调，参数为账户与这次启动的出口键：计入同一出口成批判定、
	// 清除需要登录记录（见 noteWorkerBrowserReady）；newTrackedService 挂上，nil 时不调用
	browserReady atomic.Pointer[func(accountID string, egress string)]
	// proxyPool 为进程级 IP 池（见 proxy_pool.go）：没有自己代理的账户每次启动 Worker 时申请出口租约，浏览器确认关闭后归还。
	// 测试构造的管理器为 nil（方法对 nil 安全），行为与没有 IP 池时完全一样
	proxyPool *proxyPool
}

type accountWorker struct {
	mu             sync.Mutex
	startupMu      sync.Mutex
	id             string
	label          string
	config         camoufoxnative.Options
	worker         *aistudio.NativeWorker
	bootstrapModel string
	runtimeLease   *aistudio.AccountRuntimeLease
	cleanupWorker  *aistudio.NativeWorker
	cleanupLease   *aistudio.AccountRuntimeLease
	warm           atomic.Bool
	readyAt        atomic.Int64
	generation     atomic.Uint64
	// busyUntil（UnixNano，0 为没有）与 busyErr 为被其他进程占用时的退避期限与原因：每次调度都要对上万个备用账户读一遍，
	// 用原子值读取，不取账户锁（取账户锁会让 occupiedWorkersIn 把正被读取的备用账户误算成占用的浏览器槽位）；
	// 写入与 busyDelay 一样在账户锁内进行
	busyUntil atomic.Int64
	busyDelay time.Duration
	busyErr   atomic.Pointer[error]
	// cleanupRetryAt 与 cleanupBackoff 为清理失败后下一次后台重试的时间与间隔（由 account.mu 保护）
	cleanupRetryAt time.Time
	cleanupBackoff time.Duration
	// ownProxy 表示账户固定了自己的代理（account.json 的 proxy 非空）：启动 Worker 时不向 IP 池申请出口；由 mu 保护
	ownProxy bool
}

type accountWorkerPreparer struct {
	account        *accountWorker
	worker         *aistudio.NativeWorker
	bootstrapModel string
	manager        *accountWorkerManager
	runtimeLease   *aistudio.AccountRuntimeLease
	ownsLease      bool
	startedAt      time.Time
	pending        bool
	// source 为冷启动的来源（预热、替补、扩容、按需、补覆盖、重开，见 worker_start_source.go），写进“WAA Worker 就绪”
	source string
	// cause 为新 Worker 的槽位从哪来（空槽位、替换、原槽位，见 worker_stop_cause.go），发布前由 ensureWorker 设置，写进“WAA Worker 就绪”的“起因=”
	cause string
	// egress 为这次启动浏览器实际用的出口键（IP 池租约、账户代理或全局代理，aistudio.EgressKey 规范化；空为直连），只在新启动的 Worker 上有
	egress string
}

type accountWorkerUpdate struct {
	account  *accountWorker
	config   camoufoxnative.Options
	ownProxy bool
	label    string
	pending  bool
}

var errAccountWorkerReplaced = errors.New("WAA worker 已更新")
var errAccountWorkerOpening = errors.New("WAA worker 正在启动")

// errAccountWorkerCapacity 表示当前没有可立即使用的 Worker 槽位
var errAccountWorkerCapacity = errors.New("WAA worker 槽位已满")
var errAccountWorkerCleanupPending = errors.New("WAA worker 清理未完成")

// errAccountRuntimeBusy 表示账户 WAA runtime 租约由其他进程持有
var errAccountRuntimeBusy = errors.New("WAA runtime 由其他进程占用")

const (
	// runtimeBusyInitialDelay 为账户被其他进程占用后首次重新探测的间隔
	runtimeBusyInitialDelay = 5 * time.Second
	// runtimeBusyMaxDelay 为占用账户重新探测间隔的上限
	runtimeBusyMaxDelay = time.Minute
)

const (
	workerEvictionTimeout = 100 * time.Millisecond
)

// Prepare 在账户 Worker 有效期间生成 proof。proof 每次要 1～5 秒，在账户锁外执行：原先整段持有 account.mu，
// 同账户的状态读取（WorkerFailed、runtimeAvailable、预热巡检等）和取 Worker 都要排在 proof 之后。
// 执行前后各在锁内核对一次，执行期间 Worker 被关闭或替换时丢弃结果、按 Worker 已更新返回，由上层重建后重放；
// 同账户的 proof 仍由 Worker 自身的 operationMu 串行生成，关闭也要等进行中的 proof 结束
func (preparer *accountWorkerPreparer) Prepare(ctx context.Context, request aistudio.ProtectedRequest) (aistudio.PreparedProtectedRequest, error) {
	if !preparer.current() {
		return aistudio.PreparedProtectedRequest{}, errAccountWorkerReplaced
	}
	// 只对 Worker 的准备计时并计入请求日志的 proof_ms（含排在同账户进行中的 proof 之后的等待），
	// 同样在账户锁外完成，不含前后两次核对；失败或 Worker 被替换的尝试也计入，累计值反映请求在 proof 上花的全部时间
	startedAt := time.Now()
	prepared, err := preparer.worker.Prepare(ctx, request)
	api.AddAccessLogProof(ctx, time.Since(startedAt))
	if !preparer.current() {
		return aistudio.PreparedProtectedRequest{}, errAccountWorkerReplaced
	}
	return prepared, err
}

// SendProtected 校验当前账户 Worker 后发送浏览器请求
func (preparer *accountWorkerPreparer) SendProtected(ctx context.Context, request aistudio.ProtectedRequest) (*aistudio.RPCResponse, error) {
	if !preparer.current() {
		return nil, errAccountWorkerReplaced
	}
	return preparer.worker.SendProtected(ctx, request)
}

// BrowserStorageState 返回同一有效账户 Worker 的浏览器 Cookie 状态。导出同样在账户锁外执行，
// 执行后再核对一次：Worker 在导出期间被替换（如续签后重建）时，旧浏览器的 Cookie 不能再写回账户状态
func (preparer *accountWorkerPreparer) BrowserStorageState(ctx context.Context) (aistudio.StorageState, error) {
	if !preparer.current() {
		return aistudio.StorageState{}, errAccountWorkerReplaced
	}
	state, err := preparer.worker.BrowserStorageState(ctx)
	if !preparer.current() {
		return aistudio.StorageState{}, errAccountWorkerReplaced
	}
	return state, err
}

// current 在账户锁内核对 preparer 的 Worker 仍是账户当前发布的 Worker：没有被替换或关闭（指针不变），
// 页面模型不变，也没有开始关闭（关闭失败时 Worker 仍挂在账户上，状态停在 WorkerClosing）
func (preparer *accountWorkerPreparer) current() bool {
	preparer.account.mu.Lock()
	defer preparer.account.mu.Unlock()
	if preparer.account.worker != preparer.worker || preparer.account.bootstrapModel != preparer.bootstrapModel {
		return false
	}
	phase := preparer.worker.State().Phase
	return phase != aistudio.WorkerClosing && phase != aistudio.WorkerClosed
}

// accountWorkerInitError 表示单个账户的 WAA worker 初始化失败
type accountWorkerInitError struct {
	err error
	// authHandled 表示启动阶段已经处理过登录失效（已恢复一次或已标为需要登录），上层不再恢复第二次
	authHandled bool
	// egress 为这次启动浏览器实际用的出口键（见 accountWorkerPreparer.egress）：停在登录页时同一出口成批判定按它分组（见 authMarkFromCause）
	egress string
}

func (err *accountWorkerInitError) Error() string {
	return err.err.Error()
}

func (err *accountWorkerInitError) Unwrap() error {
	return err.err
}

// startupAuthHandled 判断错误来自 Worker 启动、且启动阶段已经处理过其中的登录失效（authHandled）
func startupAuthHandled(err error) bool {
	var startup *accountWorkerInitError
	return errors.As(err, &startup) && startup.authHandled
}

// newAccountWorkerManager 创建账户 worker 配置
func newAccountWorkerManager(
	pool *aistudio.AccountPool,
	accounts []*aistudio.Account,
	requests *requestRegistry,
	camoufoxPath string,
	globalProxy string,
	initTimeout time.Duration,
	warmTarget int,
	maxActive int,
	warmConcurrency int,
	temporaryChat bool,
) *accountWorkerManager {
	lifecycle, cancel := context.WithCancel(context.Background())
	manager := &accountWorkerManager{
		pool: pool, accounts: make(map[string]*accountWorker, len(accounts)), requests: requests, camoufox: camoufoxPath,
		globalProxy: globalProxy,
		openings:    make(map[string]chan struct{}),
		lifecycle:   lifecycle, cancel: cancel, signal: make(chan struct{}), dispatch: newDispatchQueue(),
		victims: make(map[string]struct{}), retirements: make(map[string]*retirement), retireWake: make(chan struct{}, 1),
		drains: make(map[string]*drainState), resets: make(map[workerResetKey]*workerReset),
	}
	manager.initTimeout.Store(int64(initTimeout))
	manager.warmTarget.Store(int64(warmTarget))
	manager.maxActive.Store(int64(maxActive))
	manager.setUltraCapacity(defaultUltraCapacity())
	manager.setProCapacity(defaultProCapacity())
	manager.warmConcurrency.Store(int64(warmConcurrency))
	manager.temporaryChat.Store(temporaryChat)
	manager.background, manager.stopBackground = context.WithCancel(lifecycle)
	for _, account := range accounts {
		if account == nil {
			continue
		}
		manager.accounts[account.ID] = manager.newAccountWorker(account)
	}
	go manager.forwardPoolChanges()
	go manager.reapIdleWorkers()
	go manager.retireLoop()
	return manager
}

// expandInBackground 在后台为账户启动 Worker，就绪后由调度信号唤醒排队请求。
// 它由正在排队的请求发起，冷启动名额按按需启动计（不加 withBackgroundStartup）
// 返回的通道在这次扩容结束（就绪、失败或被取消）时关闭，发起扩容的选号据此只等自己这一个，不再连着扩容别的账户
func (manager *accountWorkerManager) expandInBackground(accountID string, modelID string) <-chan struct{} {
	return manager.expandInBackgroundThen(accountID, modelID, nil)
}

// expandInBackgroundThen 与 expandInBackground 相同，另在这次扩容结束、关闭返回的通道之前调用 then(err)（就绪为 nil；其余为 ensureWorker 的错误，
// 包括不写日志的那几种）；then 为 nil 时与 expandInBackground 完全相同。额度试探（见 quota_probe.go）据此给后台扩容占着的名额记下 Worker
// 就绪的时刻，或在扩容没有启动 Worker 时放开名额
func (manager *accountWorkerManager) expandInBackgroundThen(accountID string, modelID string, then func(error)) <-chan struct{} {
	ctx := withWorkerStartSource(manager.backgroundContext(), workerStartExpand)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := manager.ensureWorker(ctx, accountID, modelID, false)
		if then != nil {
			then(err)
		}
		// 固定分配下固定端口暂停使用是预期中的拒绝（不换端口、等恢复），与预热、替补同样按跳过处理：暂停已写在端口那一行，
		// 名额到手后才被拒的另写过“WAA Worker 不启动”
		if err == nil || ctx.Err() != nil || errors.Is(err, errAccountWorkerOpening) ||
			errors.Is(err, errAccountWorkerCapacity) || errors.Is(err, errAccountRuntimeBusy) || errors.Is(err, errProxyPoolPortPaused) {
			return
		}
		manager.requests.log(accountID, "WARN", fmt.Sprintf("WAA Worker 后台扩容失败 | 错误=%v", err))
	}()
	return done
}

// backgroundContext 返回后台扩容使用的 context，ResetAll 时取消
func (manager *accountWorkerManager) backgroundContext() context.Context {
	manager.backgroundMu.Lock()
	defer manager.backgroundMu.Unlock()
	return manager.background
}

// cancelBackgroundStartups 取消进行中的后台扩容并为后续扩容建立新 context
func (manager *accountWorkerManager) cancelBackgroundStartups() {
	manager.backgroundMu.Lock()
	manager.stopBackground()
	manager.background, manager.stopBackground = context.WithCancel(manager.lifecycle)
	manager.backgroundMu.Unlock()
}

// markRuntimeBusy 让被其他进程占用的账户按指数退避暂时退出候选，每段占用只记录一次
func (manager *accountWorkerManager) markRuntimeBusy(account *accountWorker, cause error) error {
	account.mu.Lock()
	first := account.busyDelay == 0
	if first {
		account.busyDelay = runtimeBusyInitialDelay
	} else {
		account.busyDelay = min(account.busyDelay*2, runtimeBusyMaxDelay)
	}
	delay := account.busyDelay
	busyErr := fmt.Errorf("%w: %w", errAccountRuntimeBusy, cause)
	// 先写原因再写期限：读到期限未到的一方总能拿到原因
	account.busyErr.Store(&busyErr)
	account.busyUntil.Store(time.Now().Add(delay).UnixNano())
	label := account.label
	account.mu.Unlock()
	if first {
		manager.requests.log(label, "WARN", fmt.Sprintf(
			"WAA Worker 账户由其他进程占用 | 暂停调度=%s | 错误=%s", delay, strings.TrimSpace(cause.Error()),
		))
	}
	time.AfterFunc(delay, manager.notifyScheduling)
	return busyErr
}

// clearRuntimeBusy 在重新取得 runtime 租约后恢复账户调度
func (manager *accountWorkerManager) clearRuntimeBusy(account *accountWorker) {
	account.mu.Lock()
	wasBusy := account.busyDelay != 0
	account.busyDelay = 0
	account.busyUntil.Store(0)
	account.busyErr.Store(nil)
	label := account.label
	account.mu.Unlock()
	if wasBusy {
		manager.requests.log(label, "INFO", "WAA Worker 账户占用解除")
	}
}

// runtimeAvailable 过滤仍在占用退避期内的账户，并返回其中一个占用原因。只读原子值、不取账户锁：
// 每次调度都要对上万个备用账户调用，原先逐个取账户锁，同时让 occupiedWorkersIn 把正被读取的账户按“锁被占用”误算成浏览器槽位
func (manager *accountWorkerManager) runtimeAvailable(accountIDs []string) ([]string, error) {
	nowNanos := time.Now().UnixNano()
	available := make([]string, 0, len(accountIDs))
	var busyErr error
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	for _, accountID := range accountIDs {
		account := manager.accounts[accountID]
		if account == nil {
			available = append(available, accountID)
			continue
		}
		if until := account.busyUntil.Load(); until == 0 || nowNanos >= until {
			available = append(available, accountID)
			continue
		}
		if busyErr == nil {
			if stored := account.busyErr.Load(); stored != nil {
				busyErr = *stored
			}
		}
	}
	return available, busyErr
}

// workerIdleTimeout 为超出热池目标的 Worker 空闲多久后关闭
const workerIdleTimeout = 5 * time.Minute

// reapIdleWorkers 定期关闭超出热池目标且空闲超时的 Worker
func (manager *accountWorkerManager) reapIdleWorkers() {
	ticker := time.NewTicker(workerIdleTimeout / 10)
	defer ticker.Stop()
	for {
		select {
		case <-manager.lifecycle.Done():
			return
		case <-ticker.C:
			for manager.reapIdleWorker(time.Now().Add(-workerIdleTimeout)) {
			}
		}
	}
}

// reapIdleWorker 关闭一个最近使用早于 before 的多余空闲 Worker，并返回是否关闭；各分区按自己的常驻数回收。
// 补充池（见 extra_pool.go）开启或还有补充池 Worker 时在三个分区之后按补充池的常驻数回收：关闭后常驻数为 0，空闲的补充池 Worker
// 同样被回收，与对账的释放互为兜底；关闭且没有补充池 Worker 时整段跳过
func (manager *accountWorkerManager) reapIdleWorker(before time.Time) bool {
	for _, partition := range workerPartitions {
		if manager.reapIdleWorkerIn(partition, before) {
			return true
		}
	}
	return manager.extraSlotsActive() && manager.reapIdleWorkerIn(aistudio.PoolScopeExtra, before)
}

// reapIdleWorkerIn 在分区的 Worker 超出该分区常驻数时关闭其中一个空闲超时的 Worker：在热门或主用模型上长时间冷却的死槽位优先，
// 留下还能服务主用模型的 Worker。只在 rebalanceMu 内选中并预留淘汰对象（reserveReapVictim），关闭浏览器在锁外进行
// （关一个浏览器要几秒，原先这期间所有账户的冷启动、扩容、替换与移除都在 rebalanceMu 上排队）。锁外关闭期间：
// 预留让其他淘汰路径（替换、冷却轮换、死槽位回收）不再选它；它的 Worker 关完之前仍按占用计入分区容量（occupiedWorkersIn：
// Worker 还在、或账户锁被关闭流程占用都计 1 个槽位），不会多放出槽位；分区记一次进行中的回收（reaping），同分区的按需启动
// 不选替换对象（原先回收持有 rebalanceMu，按需启动等回收关完后按空槽扩容，不会再淘汰另一个空闲 Worker），关完后撤销并唤醒排队的请求。
// 回收本身只在分区没有 Worker 正在启动时开始（reserveReapVictim），两者在 rebalanceMu 内互斥
func (manager *accountWorkerManager) reapIdleWorkerIn(partition aistudio.PoolScope, before time.Time) bool {
	victim := manager.reserveReapVictim(partition, before)
	if victim == "" {
		return false
	}
	evicted, err := manager.evictReservedVictim(manager.lifecycle, victim, workerStopIdleReclaim)
	manager.releaseVictim(victim)
	manager.rebalanceMu.Lock()
	if manager.reaping[partition]--; manager.reaping[partition] <= 0 {
		delete(manager.reaping, partition)
	}
	manager.rebalanceMu.Unlock()
	manager.notifyScheduling()
	if err != nil {
		manager.requests.log(victim, "WARN", fmt.Sprintf("WAA Worker 空闲回收失败 | 错误=%v", err))
		return false
	}
	if evicted {
		manager.requests.log("service", "INFO", fmt.Sprintf(
			"%s 空闲回收 | Worker=%d/%d%s", workerLogName(partition), len(manager.warmAccountIDsIn(partition)), manager.maxActiveFor(partition),
			manager.handOffSuffix(victim),
		))
	}
	return evicted
}

// reserveReapVictim 在 rebalanceMu 内判断分区是否超出常驻数（没有 Worker 在启动时），选出一个空闲超时的 Worker 并预留
// （tryReserveVictim），同时为分区记一次进行中的回收（reaping），返回它的账户；没有可回收的或已被其他路径预留时返回空。
// 调用方关闭后 releaseVictim 并撤销 reaping
func (manager *accountWorkerManager) reserveReapVictim(partition aistudio.PoolScope, before time.Time) string {
	manager.rebalanceMu.Lock()
	defer manager.rebalanceMu.Unlock()
	members := manager.slotMembers()
	if manager.openingIn(partition, members) || len(inPartition(manager.WarmAccountIDs(), members, partition)) <= manager.warmTargetFor(partition) {
		return ""
	}
	victim := manager.pickIdleVictimFor("", "", manager.deadSlotModelsFor(partition), victimAny, partition, before)
	if victim == "" {
		return ""
	}
	manager.mu.RLock()
	account := manager.accounts[victim]
	manager.mu.RUnlock()
	_, lastUsed := manager.pool.Activity(victim)
	if lastUsed.After(before) || account != nil && time.Unix(0, account.readyAt.Load()).After(before) {
		return ""
	}
	if !manager.tryReserveVictim(victim) {
		return ""
	}
	if manager.reaping == nil {
		manager.reaping = make(map[aistudio.PoolScope]int)
	}
	manager.reaping[partition]++
	return victim
}

// forwardPoolChanges 在账户池租约或状态变化后唤醒排队请求，并让待淘汰的冷却 Worker 在租约释放后被关闭。
// 先取下一次变化的通道再唤醒：原先唤醒之后才取，唤醒到取通道之间发生的变化（紧接着另一个请求释放租约等）关掉的是还没取的那个通道，
// 取到的已是新通道，这次变化就丢了；队首已按上一次变化复查过、回去等待，空出的账号要等兜底复查（1s）才被看到
func (manager *accountWorkerManager) forwardPoolChanges() {
	changed := manager.pool.Changed()
	for {
		select {
		case <-manager.lifecycle.Done():
			return
		case <-changed:
		}
		changed = manager.pool.Changed()
		manager.dispatch.wakeHeads()
		manager.wakeRetire()
		if hook := manager.poolChangesForwarded.Load(); hook != nil {
			(*hook)()
		}
	}
}

// schedulingChanged 返回下一次 Worker 容量或热池状态变化时关闭的通道
func (manager *accountWorkerManager) schedulingChanged() <-chan struct{} {
	manager.signalMu.Lock()
	defer manager.signalMu.Unlock()
	return manager.signal
}

// notifyScheduling 在 Worker 容量或热池变化后唤醒等待请求
func (manager *accountWorkerManager) notifyScheduling() {
	manager.signalMu.Lock()
	close(manager.signal)
	manager.signal = make(chan struct{})
	manager.signalMu.Unlock()
	manager.dispatch.wakeHeads()
}

// notifySchedulingIfAny 与 notifyScheduling 相同，manager 为 nil 时不做任何事（登录复核恢复账户后唤醒排队的请求）
func (manager *accountWorkerManager) notifySchedulingIfAny() {
	if manager == nil || manager.dispatch == nil {
		return
	}
	manager.notifyScheduling()
}

// finishOpening 结束账户 Worker 启动占位并唤醒等待容量的请求
func (manager *accountWorkerManager) finishOpening(accountID string, opening chan struct{}) {
	delete(manager.openings, accountID)
	manager.openingSet.Delete(accountID)
	close(opening)
	manager.notifyScheduling()
}

// waitOpening 等账户正在进行的 Worker 启动结束（启动占位 openings 撤销），没有在启动时立即返回；ctx 结束时返回它的错误。
// 预热这类不持有账户租约的启动在启动期间一直持有该账户的 startupMu（最长约 INIT_TIMEOUT），ResetFor 在 startupMu 上等它、不能取消；
// 停用收尾（finishDisable）先在这里可取消地等，再次启停、删除时立即放弃
func (manager *accountWorkerManager) waitOpening(ctx context.Context, accountID string) error {
	for {
		manager.rebalanceMu.Lock()
		opening := manager.openings[accountID]
		manager.rebalanceMu.Unlock()
		if opening == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-opening:
		}
	}
}

// Add 注册新账户的 WAA worker 配置
func (manager *accountWorkerManager) Add(account *aistudio.Account) error {
	if account == nil {
		return fmt.Errorf("账户未初始化")
	}
	// 账户对象还没进入账户池（AccountPool.Add 在这之后）：先写 IP 池的默认出口，账户池挂载时按带绑定的出口计算。
	// 在 manager.mu 外调用（IP 池会取账户池的锁）；注册失败时这次写入无害
	manager.proxyPool.prime(account)
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if manager.closed {
		return fmt.Errorf("WAA worker manager 已关闭")
	}
	if _, exists := manager.accounts[account.ID]; exists {
		return fmt.Errorf("WAA worker 账户已存在: %s", account.ID)
	}
	manager.accounts[account.ID] = manager.newAccountWorker(account)
	return nil
}

// Reset 关闭账户当前 WAA worker 并保留重建配置，停止日志不写起因（测试用；运行代码用 ResetFor 写明起因）
func (manager *accountWorkerManager) Reset(accountID string) error {
	return manager.ResetFor(accountID, "")
}

// ResetFor 关闭账户当前 WAA worker 并保留重建配置；cause 为停止日志的“起因=”（见 worker_stop_cause.go），为空时不写
func (manager *accountWorkerManager) ResetFor(accountID string, cause string) error {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return fmt.Errorf("%w: %s", errWorkerAccountMissing, accountID)
	}
	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	if account.worker == nil && account.cleanupWorker == nil && account.runtimeLease == nil && account.cleanupLease == nil {
		return nil
	}
	startedAt := time.Now()
	pid := 0
	if account.worker != nil {
		pid = account.worker.State().PID
	} else if account.cleanupWorker != nil {
		pid = account.cleanupWorker.State().PID
	}
	manager.requests.log(account.label, "INFO", fmt.Sprintf("WAA Worker 停止 | PID=%d%s", pid, workerCauseField(cause)))
	err := manager.closeAccountWorker(account)
	if err != nil {
		manager.requests.log(account.label, "ERROR", fmt.Sprintf(
			"WAA Worker 停止失败 | PID=%d | 耗时=%s%s | 错误=%s",
			pid, time.Since(startedAt).Round(time.Millisecond), workerCauseField(cause), strings.TrimSpace(err.Error()),
		))
		return err
	}
	manager.requests.log(account.label, "INFO", fmt.Sprintf(
		"WAA Worker 已停止 | PID=%d | 耗时=%s%s",
		pid, time.Since(startedAt).Round(time.Millisecond), workerCauseField(cause),
	))
	return err
}

// WorkerGeneration 返回账户当前 Worker 版本号
func (manager *accountWorkerManager) WorkerGeneration(accountID string) uint64 {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return 0
	}
	return account.generation.Load()
}

// ResetIfGeneration 在已登记的独占等待上等账户的活动请求结束、取得独占租约后，仅关闭产生当前失败的 Worker 版本
// （由 scheduleWorkerReset 在后台调用，见 worker_reset.go）
func (manager *accountWorkerManager) ResetIfGeneration(
	ctx context.Context, reservation *aistudio.AccountReservation, accountID string, generation uint64,
) (reset bool, err error) {
	lease, err := reservation.Wait(ctx)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, lease.Release()) }()
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return false, fmt.Errorf("WAA worker 账户不存在: %s", accountID)
	}
	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	if account.generation.Load() != generation {
		return false, nil
	}
	if account.worker == nil && account.cleanupWorker == nil && account.runtimeLease == nil && account.cleanupLease == nil {
		return false, nil
	}
	startedAt := time.Now()
	pid := 0
	if account.worker != nil {
		pid = account.worker.State().PID
	} else if account.cleanupWorker != nil {
		pid = account.cleanupWorker.State().PID
	}
	cause := workerCauseField(workerStopRecovery)
	manager.requests.log(account.label, "INFO", fmt.Sprintf("WAA Worker 停止 | PID=%d%s", pid, cause))
	if err := manager.closeAccountWorker(account); err != nil {
		manager.requests.log(account.label, "ERROR", fmt.Sprintf(
			"WAA Worker 停止失败 | PID=%d | 耗时=%s%s | 错误=%s",
			pid, time.Since(startedAt).Round(time.Millisecond), cause, strings.TrimSpace(err.Error()),
		))
		return false, err
	}
	manager.requests.log(account.label, "INFO", fmt.Sprintf(
		"WAA Worker 已停止 | PID=%d | 耗时=%s%s",
		pid, time.Since(startedAt).Round(time.Millisecond), cause,
	))
	return true, nil
}

// prepareUpdate 关闭旧 Worker 并保持新配置待发布
func (manager *accountWorkerManager) prepareUpdate(
	account *aistudio.Account,
	config aistudio.AccountConfig,
) (*accountWorkerUpdate, error) {
	if account == nil {
		return nil, fmt.Errorf("账户未初始化")
	}
	manager.mu.RLock()
	worker := manager.accounts[account.ID]
	manager.mu.RUnlock()
	if worker == nil {
		return nil, fmt.Errorf("WAA worker 账户不存在: %s", account.ID)
	}
	update := &accountWorkerUpdate{
		account: worker, config: manager.workerConfigFor(account, config), label: config.Label, pending: true,
		ownProxy: strings.TrimSpace(config.Proxy) != "",
	}
	worker.startupMu.Lock()
	worker.mu.Lock()
	if worker.worker != nil || worker.cleanupWorker != nil || worker.runtimeLease != nil || worker.cleanupLease != nil {
		if err := manager.closeAccountWorker(worker); err != nil {
			worker.mu.Unlock()
			worker.startupMu.Unlock()
			return nil, err
		}
	}
	worker.mu.Unlock()
	return update, nil
}

// Commit 发布已准备的 Worker 配置
func (update *accountWorkerUpdate) Commit() {
	if update == nil || !update.pending {
		return
	}
	update.account.mu.Lock()
	update.account.config = update.config
	update.account.ownProxy = update.ownProxy
	update.account.label = update.label
	update.account.mu.Unlock()
	update.pending = false
	update.account.startupMu.Unlock()
}

// Discard 放弃已准备的 Worker 配置
func (update *accountWorkerUpdate) Discard() {
	if update == nil || !update.pending {
		return
	}
	update.pending = false
	update.account.startupMu.Unlock()
}

// ResetAll 关闭全部账户当前 worker 并保留后续按需重建能力
func (manager *accountWorkerManager) ResetAll() error {
	// 先暂停登记后台关闭失败 Worker 再取消后台 context：进行中的后台关闭随之放弃，等它们退出后再逐个关闭（这里直接关闭全部 Worker）
	resumeResets := manager.pauseWorkerResets()
	defer resumeResets()
	manager.cancelBackgroundStartups()
	manager.resetWG.Wait()
	manager.mu.RLock()
	accountIDs := make([]string, 0, len(manager.accounts))
	for accountID := range manager.accounts {
		accountIDs = append(accountIDs, accountID)
	}
	manager.mu.RUnlock()
	resetResults := make(chan error, len(accountIDs))
	var resets sync.WaitGroup
	for _, accountID := range accountIDs {
		resets.Add(1)
		go func(accountID string) {
			defer resets.Done()
			resetResults <- manager.ResetFor(accountID, workerStopService)
		}(accountID)
	}
	resets.Wait()
	close(resetResults)
	// 关闭失败的 Worker 不再排空：生成服务停止后不会有淘汰来清除它们的标记；主用模型供给按 Worker 统计，一并清空
	manager.clearAllDrains()
	manager.clearPrimarySupply()
	// 号池额度一览的缓存同样清空：接口在服务停止时只返回 running=false
	manager.clearQuotaOverview()
	// 补充池的成员缓存同样清空（停服期间不对账，见 clearExtraView）；没有补充池时什么也不做
	manager.clearExtraView()
	var resetErrors []error
	for resetErr := range resetResults {
		resetErrors = append(resetErrors, resetErr)
	}
	return errors.Join(resetErrors...)
}

// Remove 删除账户的 WAA worker 配置
func (manager *accountWorkerManager) Remove(accountID string) error {
	manager.rebalanceMu.Lock()
	manager.mu.Lock()
	account := manager.accounts[accountID]
	if account == nil {
		manager.mu.Unlock()
		manager.rebalanceMu.Unlock()
		return fmt.Errorf("WAA worker 账户不存在: %s", accountID)
	}
	delete(manager.accounts, accountID)
	manager.mu.Unlock()
	manager.rebalanceMu.Unlock()

	account.startupMu.Lock()
	defer account.startupMu.Unlock()
	account.mu.Lock()
	defer account.mu.Unlock()
	return manager.closeAccountWorker(account)
}

func (manager *accountWorkerManager) newAccountWorker(account *aistudio.Account) *accountWorker {
	return &accountWorker{
		id: account.ID, label: account.Config.Label, config: manager.workerConfig(account),
		ownProxy: strings.TrimSpace(account.Config.Proxy) != "",
	}
}

func (manager *accountWorkerManager) workerConfig(account *aistudio.Account) camoufoxnative.Options {
	return manager.workerConfigFor(account, account.Config)
}

func (manager *accountWorkerManager) workerConfigFor(
	account *aistudio.Account,
	config aistudio.AccountConfig,
) camoufoxnative.Options {
	proxy := strings.TrimSpace(config.Proxy)
	if proxy == "" {
		proxy = strings.TrimSpace(manager.globalProxy)
	}
	return camoufoxnative.Options{
		ExecutablePath:   manager.camoufox,
		StorageStatePath: account.StoragePath,
		Locale:           config.Locale,
		Timezone:         config.Timezone,
		Proxy:            proxy,
		Headless:         true,
		TemporaryChat:    manager.temporaryChat.Load(),
	}
}

// WarmAccountIDs 返回当前驻留的健康 WAA worker
func (manager *accountWorkerManager) WarmAccountIDs() []string {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	warm := make([]string, 0, len(accounts))
	for _, account := range accounts {
		if account.warm.Load() {
			warm = append(warm, account.id)
		}
	}
	return warm
}

type workerOccupancy struct {
	accountIDs []string
	slots      int
	// lockBusy 为账户锁被占用、按占用 1 个槽位估计的账户（锁内可能正在启动、发布或关闭 Worker）
	lockBusy map[string]struct{}
	// drainCredit 为其中排空中、视为已让出的槽位数（见 drainCredit，只按单个分区统计时计算）：容量按 slots - drainCredit 与峰值比较
	drainCredit int
}

// effectiveSlots 返回容量判断用的占用数：排空中的 Worker 按已让出计（先启后停，见 worker_drain.go）
func (occupancy workerOccupancy) effectiveSlots() int {
	return occupancy.slots - occupancy.drainCredit
}

// occupiedWorkers 返回仍持有进程或运行锁的账户与容量槽位
func (manager *accountWorkerManager) occupiedWorkers() workerOccupancy {
	return manager.occupiedWorkersIn(aistudio.PoolScopeAll, nil)
}

// occupiedWorkersIn 返回分区内仍持有进程或运行锁的账户与容量槽位；partition 为不限号池时统计全部分区（不计排空让出的槽位）
func (manager *accountWorkerManager) occupiedWorkersIn(partition aistudio.PoolScope, members aistudio.PartitionSet) workerOccupancy {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		if partition == aistudio.PoolScopeAll || partitionOf(account.id, members) == partition {
			accounts = append(accounts, account)
		}
	}
	manager.mu.RUnlock()
	occupied := workerOccupancy{accountIDs: make([]string, 0, len(accounts))}
	for _, account := range accounts {
		// 账户锁被占用时账户正在关闭、发布或核对 Worker（WAA proof 在锁外生成），按占用 1 个槽位计，不排队等锁
		if !account.mu.TryLock() {
			occupied.accountIDs = append(occupied.accountIDs, account.id)
			occupied.slots++
			if occupied.lockBusy == nil {
				occupied.lockBusy = make(map[string]struct{})
			}
			occupied.lockBusy[account.id] = struct{}{}
			continue
		}
		if account.worker != nil || account.cleanupWorker != nil || account.runtimeLease != nil || account.cleanupLease != nil {
			occupied.accountIDs = append(occupied.accountIDs, account.id)
		}
		if account.worker != nil {
			occupied.slots++
		}
		if account.cleanupWorker != nil {
			occupied.slots++
		}
		if account.worker == nil && account.cleanupWorker == nil && account.runtimeLease != nil {
			occupied.slots++
		}
		if account.cleanupWorker == nil && account.cleanupLease != nil {
			occupied.slots++
		}
		account.mu.Unlock()
	}
	if partition != aistudio.PoolScopeAll {
		held := make(map[string]struct{}, len(occupied.accountIDs))
		for _, accountID := range occupied.accountIDs {
			held[accountID] = struct{}{}
		}
		occupied.drainCredit = manager.drainCredit(partition, held)
	}
	return occupied
}

// ReadyWarmAccountIDs 返回可生成 proof 的预热账户
func (manager *accountWorkerManager) ReadyWarmAccountIDs() []string {
	manager.mu.RLock()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.RUnlock()
	warm := make([]string, 0, len(accounts))
	for _, account := range accounts {
		if account.readyWarm() {
			warm = append(warm, account.id)
		}
	}
	return warm
}

// readyWarm 判断账户的 Worker 已就绪或忙碌（ReadyWarmAccountIDs 的口径）。账户锁只在核对、发布或关闭 Worker 时持有（WAA proof 在锁外生成），
// 拿不到锁时按 warm 标志计入。这里不排队等锁：每个请求分配账号时都会调用，关闭浏览器可能要几秒，逐个等待会让调度随并发线性变慢
func (account *accountWorker) readyWarm() bool {
	if !account.warm.Load() {
		return false
	}
	if !account.mu.TryLock() {
		return true
	}
	defer account.mu.Unlock()
	worker := account.worker
	if worker == nil {
		return false
	}
	phase := worker.State().Phase
	return phase == aistudio.WorkerReady || phase == aistudio.WorkerBusy
}

// readyWarmAccount 判断一个账户现在的 Worker 已就绪或忙碌（readyWarm，不排队等账户锁）；没有这个账户时为否
func (manager *accountWorkerManager) readyWarmAccount(accountID string) bool {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	return account != nil && account.readyWarm()
}

func (manager *accountWorkerManager) coldAccounts(accountIDs []string) []string {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	cold := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		account := manager.accounts[accountID]
		if account != nil && !account.warm.Load() {
			cold = append(cold, accountID)
		}
	}
	return cold
}

// PrewarmTarget 返回当前配置需要预热的账户数：各分区的常驻数与分区内可预热的账户数取小后相加
func (manager *accountWorkerManager) PrewarmTarget() int {
	summary := manager.bootstrapSummary()
	target := 0
	for _, partition := range workerPartitions {
		target += manager.prewarmTargetFrom(partition, summary)
	}
	return target
}

// classifyBootstrapCandidates 分类分区内可预热的候选账户
func (manager *accountWorkerManager) classifyBootstrapCandidates(
	ctx context.Context,
	warm []string,
	partition aistudio.PoolScope,
) (aistudio.AccountCandidateGroups, error) {
	combined := aistudio.AccountCandidateGroups{}
	seenWarmReady := make(map[string]struct{})
	seenWarmAvailable := make(map[string]struct{})
	seenWarmBusy := make(map[string]struct{})
	seenStandbyReady := make(map[string]struct{})
	seenStandbyBusy := make(map[string]struct{})
	appendUnique := func(target *[]string, seen map[string]struct{}, values []string) {
		for _, value := range values {
			if _, exists := seen[value]; exists {
				continue
			}
			seen[value] = struct{}{}
			*target = append(*target, value)
		}
	}
	modelIDs := manager.bootstrapSummary().ModelIDs
	var matched bool
	for _, modelID := range modelIDs {
		groups, err := manager.pool.ClassifyCandidatesCached(aistudio.AccountSelection{
			ModelID: modelID, Method: "generateContent", Pool: partition,
		}, warm)
		if errors.Is(err, aistudio.ErrModelNotFound) {
			continue
		}
		if err != nil {
			return aistudio.AccountCandidateGroups{}, err
		}
		matched = true
		combined.Eligible = combined.Eligible || groups.Eligible
		if combined.EarliestCooldown.IsZero() || !groups.EarliestCooldown.IsZero() && groups.EarliestCooldown.Before(combined.EarliestCooldown) {
			combined.EarliestCooldown = groups.EarliestCooldown
		}
		appendUnique(&combined.WarmReady, seenWarmReady, groups.WarmReady)
		appendUnique(&combined.WarmAvailable, seenWarmAvailable, groups.WarmAvailable)
		appendUnique(&combined.WarmBusy, seenWarmBusy, groups.WarmBusy)
		appendUnique(&combined.StandbyReady, seenStandbyReady, groups.StandbyReady)
		appendUnique(&combined.StandbyBusy, seenStandbyBusy, groups.StandbyBusy)
	}
	if !matched {
		return aistudio.AccountCandidateGroups{}, aistudio.ErrNoEligibleAccount
	}
	combined.StandbyReady = manager.pool.PreferWarmPool(combined.StandbyReady)
	combined.StandbyBusy = manager.pool.PreferWarmPool(combined.StandbyBusy)
	return combined, nil
}

// WorkerFailed 返回账户驻留 worker 是否已经失败
func (manager *accountWorkerManager) WorkerFailed(accountID string) bool {
	manager.mu.RLock()
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return false
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	return account.worker != nil && account.worker.State().Phase == aistudio.WorkerFailed
}

// Worker 在活动上限内返回账户的通用 WAA preparer。冷启动来源由调用方标记：生成请求的每次尝试标为重开（generateWithRetry：
// 租约来自 acquireLease，取得租约前已确认或启动了 Worker，发送时 Worker 不在了才要重新启动），冷启动闸门不拦它。
// 没有标记的是转写、Live、Veo 这些数据路径：它们经账户池直接取租约，候选里有没有 Worker 的备用账号，这里按“按需”经冷启动闸门，
// 原先一律记为重开，出口限流期间在受限出口上绕过了补位、补覆盖的配额。闸门暂停时按号池繁忙返回（429，带 Retry-After），不冷启动
func (manager *accountWorkerManager) Worker(ctx context.Context, accountID string, modelID string) (aistudio.ProtectedPreparer, error) {
	if workerStartSourceFrom(ctx) == "" {
		ctx = withWorkerStartSource(ctx, workerStartOnDemand)
	}
	preparer, err := manager.ensureWorker(ctx, accountID, modelID, true)
	if err != nil && errors.Is(err, errEgressColdStartPaused) {
		return nil, newEgressColdStartBusy(modelID, partitionOf(accountID, manager.pool.PartitionMembers()), err)
	}
	return preparer, err
}

func (manager *accountWorkerManager) readyWorker(accountID string, bootstrapModel string) (aistudio.ProtectedPreparer, bool, error) {
	preparer, ready, _, err := manager.checkReadyWorker(accountID, bootstrapModel, true)
	return preparer, ready, err
}

// checkReadyWorker 检查账户是否已有可用 Worker。wait 为 false 时不等待账户锁：
// 锁正被占用（如该账户的 Worker 正在关闭或替换）时立即返回 busy
func (manager *accountWorkerManager) checkReadyWorker(
	accountID string,
	bootstrapModel string,
	wait bool,
) (aistudio.ProtectedPreparer, bool, bool, error) {
	manager.mu.RLock()
	if manager.closed {
		manager.mu.RUnlock()
		return nil, false, false, fmt.Errorf("WAA worker manager 已关闭")
	}
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil, false, false, fmt.Errorf("账户不存在: %s", accountID)
	}
	if wait {
		account.mu.Lock()
	} else if !account.mu.TryLock() {
		return nil, false, true, nil
	}
	defer account.mu.Unlock()
	manager.mu.RLock()
	active := !manager.closed && manager.accounts[accountID] == account
	manager.mu.RUnlock()
	if !active {
		return nil, false, false, fmt.Errorf("账户不存在: %s", accountID)
	}
	if accountWorkerCleanupPending(account) {
		return nil, false, false, fmt.Errorf("%w: %s", errAccountWorkerCleanupPending, accountID)
	}
	if account.worker != nil {
		phase := account.worker.State().Phase
		if (phase == aistudio.WorkerReady || phase == aistudio.WorkerBusy) && account.bootstrapModel == bootstrapModel {
			return &accountWorkerPreparer{
				account: account, worker: account.worker, bootstrapModel: account.bootstrapModel,
			}, true, false, nil
		}
	}
	return nil, false, false, nil
}

func (manager *accountWorkerManager) startReservedWorker(
	ctx context.Context,
	accountID string,
	bootstrapModel string,
) (*accountWorkerPreparer, error) {
	manager.mu.RLock()
	if manager.closed {
		manager.mu.RUnlock()
		return nil, fmt.Errorf("WAA worker manager 已关闭")
	}
	account := manager.accounts[accountID]
	manager.mu.RUnlock()
	if account == nil {
		return nil, fmt.Errorf("账户不存在: %s", accountID)
	}
	account.startupMu.Lock()
	account.mu.Lock()
	manager.mu.RLock()
	active := !manager.closed && manager.accounts[accountID] == account
	manager.mu.RUnlock()
	if !active {
		account.mu.Unlock()
		account.startupMu.Unlock()
		return nil, fmt.Errorf("账户不存在: %s", accountID)
	}
	if accountWorkerCleanupPending(account) {
		account.mu.Unlock()
		account.startupMu.Unlock()
		return nil, fmt.Errorf("%w: %s", errAccountWorkerCleanupPending, accountID)
	}
	if account.worker != nil {
		phase := account.worker.State().Phase
		if (phase == aistudio.WorkerReady || phase == aistudio.WorkerBusy) && account.bootstrapModel == bootstrapModel {
			preparer := &accountWorkerPreparer{
				account: account, worker: account.worker, bootstrapModel: account.bootstrapModel,
			}
			account.mu.Unlock()
			account.startupMu.Unlock()
			return preparer, nil
		}
	}
	startedAt := time.Now()
	label := account.label
	options := account.config
	ownProxy := account.ownProxy
	runtimeLease := account.runtimeLease
	ownsLease := false
	account.mu.Unlock()
	if runtimeLease == nil {
		var err error
		runtimeLease, err = aistudio.AcquireAccountRuntimeLease(account.id)
		if errors.Is(err, aistudio.ErrAccountLeased) {
			account.startupMu.Unlock()
			return nil, manager.markRuntimeBusy(account, err)
		}
		if err != nil {
			account.startupMu.Unlock()
			manager.requests.log(label, "ERROR", fmt.Sprintf(
				"WAA Worker 启动失败 | 耗时=%s | 错误=%s",
				time.Since(startedAt).Round(time.Millisecond), strings.TrimSpace(err.Error()),
			))
			return nil, &accountWorkerInitError{err: err}
		}
		ownsLease = true
		manager.clearRuntimeBusy(account)
	}
	releaseSlot, err := manager.acquireStartupSlot(ctx, label, options.ExecutablePath)
	if err != nil {
		if ownsLease {
			_ = runtimeLease.Release()
		}
		account.startupMu.Unlock()
		return nil, err
	}
	if manager.pool.OrgDisabled(account.id) {
		// 排队等名额期间（线上最长十几分钟）账户被确认所属组织停用了 AI Studio（模型目录、请求等其他路径）：名额立即让出，
		// 不申请出口、不启动浏览器
		releaseSlot()
		if ownsLease {
			_ = runtimeLease.Release()
		}
		account.startupMu.Unlock()
		return nil, &accountWorkerInitError{err: errWorkerOrgDisabled}
	}
	// 名额到手后才申请 IP 池出口：排队等名额的启动不占端口。只改这次启动的局部参数，accountWorker.config 不变
	poolLease, leaseErr := manager.workerProxyLease(account.id, label, ownProxy, &options)
	if leaseErr != nil {
		// 固定分配下固定端口在排队期间暂停使用了（预检之后的竞态）：名额立即让出，不启动浏览器、不换端口；不算容量已满
		releaseSlot()
		if ownsLease {
			_ = runtimeLease.Release()
		}
		account.startupMu.Unlock()
		manager.requests.log(label, "INFO", fixedWorkerRefusedText(leaseErr))
		return nil, &accountWorkerInitError{err: leaseErr}
	}
	// 这次启动的出口：申请过 IP 池出口后 options.Proxy 已是租约地址（或账户、全局代理），停在登录页时同一出口成批判定按它分组
	egress := aistudio.EgressKey(options.Proxy)
	// 后台浏览器复核的启动（见 auth_review.go）在启动与启动失败两行带“来源=登录复核”：诊断脚本据此与预热、扩容等冷启动分开统计
	reviewSource := ""
	if authReviewStartup(ctx) {
		reviewSource = " | 来源=" + workerStartReview
	}
	manager.requests.log(label, "INFO", "WAA Worker 启动 | 1/7 | 初始化页面 | 页面模型="+bootstrapModel+reviewSource)
	initTimeout := time.Duration(manager.initTimeout.Load())
	initCtx, cancel := context.WithTimeout(ctx, initTimeout)
	options.Model = bootstrapModel
	options.StartupProgress = func(stage camoufoxnative.StartupStage) {
		step, message := workerStartupProgress(stage)
		manager.requests.log(label, "INFO", fmt.Sprintf("WAA Worker 启动 | %d/7 | %s", step, message))
	}
	options.CacheExpired = func(size int64, err error) {
		manager.logBrowserCacheCleared(label, browserCacheExpiredReason(), size, err)
	}
	// 这次启动是否用上了账户 HTTP 缓存：同账户另一个 runtime 占着缓存锁时用的是临时 profile 内的缓存（纯 Go VM 不用浏览器缓存），
	// 失败与账户缓存无关，不清理（否则那个 runtime 在 launch 返回前释放锁时，会清掉它一直正常使用的缓存）
	var cacheAttached atomic.Bool
	options.CacheAttached = func() { cacheAttached.Store(true) }
	// 启动时自动完成了 AI Studio 首次使用页（只勾必选项、点继续，不涉及同意的步骤点跳过）：写一行，之后的启动步骤照常；仍失败时沿用启动失败日志。
	// 同时把完成之后页面的 localStorage 写回认证文件（首次使用状态可能记在 localStorage 里：完成之后这次启动仍失败时浏览器随即关闭，
	// 启动成功后的写回轮不到它）。generation 为启动前读取的认证代际，期间保存过新登录或续签时不写（同 persistStartupLocalStorage）
	onboardingGeneration := manager.pool.AuthGeneration(account.id)
	options.OnboardingCompleted = func(result camoufoxnative.OnboardingResult) {
		manager.requests.log(label, "INFO", onboardingCompletedMessage(result))
		manager.persistOnboardingLocalStorage(account.id, label, onboardingGeneration, result.LocalStorage)
	}
	launch := manager.launch
	if launch == nil {
		launch = newWAAWorker
	}
	// 带排队预算的请求（主用模型，以及 OTHER_QUEUE_WAIT 开启时的其他模型）自己的现场冷启动：浏览器启动本身按实测时长延后排队截止时间
	// （请求在等自己的 Worker，不是在排队，合计不超过 INIT_TIMEOUT，见 primary_models.go），Ultra 主用模型的流式请求在启动期间推迟写出
	// 响应头（同样以还能抵扣的时长为限）；预热与后台扩容没有预算
	var budget *leaseWaitBudget
	if !backgroundStartup(ctx) {
		budget = leaseWaitBudgetFromContext(ctx)
	}
	// 浏览器与纯 Go runtime 从认证文件读 Cookie：先把只有轮换 Cookie 变化、暂存未写盘的认证状态写出（见 aistudio/cookie_write.go），
	// 新 Worker 带的 Cookie 与每次都写盘时相同
	if err := manager.pool.FlushDeferredStorage(account.id); err != nil {
		manager.requests.log(label, "WARN", "暂存的认证 Cookie 写盘失败，Worker 照常启动 | 错误="+err.Error())
	}
	launchStartedAt := time.Now()
	budget.beginColdStart(initTimeout)
	worker, initErr := launch(initCtx, account.id, options)
	cancel()
	// 名额只覆盖浏览器启动本身，发布、替换与淘汰旧 Worker 不再占用
	releaseSlot()
	budget.creditColdStart(time.Since(launchStartedAt), initTimeout)
	if initErr != nil {
		// 这次启动用的出口（端口号或会话号）要在归还之前取：之后账户的出口是默认出口，不是失败的那一个
		slot := proxyPoolLogSuffix(poolLease.logField())
		// 归还出口租约：取消的启动与代理无关的失败不计入端口健康与换会话
		poolLease.launchFailed(initErr, ctx.Err() != nil)
		if ownsLease {
			_ = runtimeLease.Release()
		}
		account.startupMu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		manager.requests.log(label, "ERROR", fmt.Sprintf(
			"WAA Worker 启动失败 | 页面模型=%s%s | 耗时=%s | 错误=%s%s",
			bootstrapModel, reviewSource, time.Since(startedAt).Round(time.Millisecond), strings.TrimSpace(initErr.Error()), slot,
		))
		// launch 已返回：浏览器确认退出时账户缓存锁已释放；没能确认退出的浏览器仍持锁（camoufoxnative 保留到进程退出），清理会取不到锁而跳过
		if cacheAttached.Load() {
			manager.healBrowserCache(account.id, label, options.StorageStatePath, initErr)
		}
		return nil, &accountWorkerInitError{err: initErr, egress: egress}
	}
	manager.noteBrowserCacheHealed(account.id)
	// 出口租约随浏览器确认关闭（NativeWorker.Close 成功，与本机中转释放同一时机）归还：发布、替换、丢弃都经 Close
	poolLease.attach(worker)
	return &accountWorkerPreparer{
		account: account, worker: worker, bootstrapModel: bootstrapModel, manager: manager,
		runtimeLease: runtimeLease, ownsLease: ownsLease, startedAt: startedAt, pending: true,
		source: workerStartSourceFrom(ctx), egress: egress,
	}, nil
}

// activateAccountWorker 将已启动 Worker 发布到热池
func activateAccountWorker(preparer *accountWorkerPreparer) error {
	if !preparer.pending {
		return nil
	}
	preparer.account.mu.Lock()
	preparer.manager.mu.RLock()
	active := !preparer.manager.closed && preparer.manager.accounts[preparer.account.id] == preparer.account
	preparer.manager.mu.RUnlock()
	if !active {
		preparer.account.mu.Unlock()
		return errors.Join(fmt.Errorf("账户不存在: %s", preparer.account.id), discardAccountWorker(preparer))
	}
	oldWorker := preparer.account.worker
	if oldWorker != nil {
		if closeErr := oldWorker.Close(); closeErr != nil {
			label := preparer.account.label
			preparer.account.mu.Unlock()
			cleanupErr := discardAccountWorker(preparer)
			preparer.manager.requests.log(label, "ERROR", fmt.Sprintf(
				"WAA Worker 旧实例停止失败 | 错误=%s", strings.TrimSpace(closeErr.Error()),
			))
			return errors.Join(closeErr, cleanupErr)
		}
	}
	preparer.account.worker = preparer.worker
	preparer.account.bootstrapModel = preparer.bootstrapModel
	if preparer.ownsLease {
		preparer.account.runtimeLease = preparer.runtimeLease
	}
	if oldWorker != nil {
		preparer.account.generation.Add(1)
	}
	preparer.account.warm.Store(true)
	preparer.account.readyAt.Store(time.Now().UnixNano())
	label := preparer.account.label
	preparer.account.mu.Unlock()
	preparer.manager.notifyScheduling()
	// 末尾写启动来源，诊断按来源统计冷启动（预热、替补、扩容、按需、补覆盖、重开）；之后写槽位的起因（空槽位、替换、原槽位）
	source := ""
	if preparer.source != "" {
		source = " | 来源=" + preparer.source
	}
	preparer.manager.requests.log(label, "INFO", fmt.Sprintf(
		"WAA Worker 就绪 | 页面模型=%s | PID=%d | 耗时=%s%s%s%s",
		preparer.bootstrapModel, preparer.worker.State().PID, time.Since(preparer.startedAt).Round(time.Millisecond), source,
		workerCauseField(preparer.cause), preparer.manager.extraReadySuffix(preparer.account.id),
	))
	preparer.pending = false
	preparer.account.startupMu.Unlock()
	return nil
}

// discardAccountWorker 关闭尚未发布的 Worker
func discardAccountWorker(preparer *accountWorkerPreparer) error {
	if !preparer.pending {
		return nil
	}
	workerErr := preparer.worker.Close()
	var leaseErr error
	if workerErr == nil && preparer.ownsLease {
		leaseErr = preparer.runtimeLease.Release()
	}
	cleanupErr := errors.Join(workerErr, leaseErr)
	if cleanupErr != nil {
		preparer.account.mu.Lock()
		if workerErr != nil {
			preparer.account.cleanupWorker = preparer.worker
		}
		if preparer.ownsLease {
			preparer.account.cleanupLease = preparer.runtimeLease
		}
		preparer.account.mu.Unlock()
	}
	preparer.pending = false
	preparer.account.startupMu.Unlock()
	return cleanupErr
}

func accountWorkerCleanupPending(account *accountWorker) bool {
	if account.cleanupWorker != nil || account.cleanupLease != nil || account.worker == nil && account.runtimeLease != nil {
		return true
	}
	return account.worker != nil && account.worker.State().Phase == aistudio.WorkerClosing
}

func workerStartupProgress(stage camoufoxnative.StartupStage) (int, string) {
	switch stage {
	case camoufoxnative.StartupPreparingBrowser:
		return 2, "准备浏览器配置"
	case camoufoxnative.StartupLaunchingBrowser:
		return 3, "启动 Camoufox"
	case camoufoxnative.StartupConnectingBiDi:
		return 4, "连接 WebDriver BiDi"
	case camoufoxnative.StartupLoadingAIStudio:
		return 5, "载入 AI Studio"
	case camoufoxnative.StartupLocatingWAA:
		return 6, "定位 WAA 服务"
	case camoufoxnative.StartupBootstrappingWAA:
		return 7, "执行 WAA Bootstrap"
	}
	panic(fmt.Sprintf("未知 WAA Worker 启动阶段: %s", stage))
}

// onboardingCompletedMessage 为启动时自动完成 AI Studio 首次使用页的日志：勾选数与各次勾选的标签（已打码、截短，按放宽规则补勾的带“[补]”，
// 写在括号里、以“；”分隔）、最后点击的继续按钮文字（已打码、截短，没有点击时写 -）、按顺序做过的每一步（已做，如
// “勾选:…；点击:続行；跳过:跳过；点击:开始使用”，见 OnboardingResult.Progress；没有记录时不写）与耗时
func onboardingCompletedMessage(result camoufoxnative.OnboardingResult) string {
	button := strings.TrimSpace(result.Button)
	if button == "" {
		button = "-"
	}
	checked := strconv.Itoa(result.Checked)
	if len(result.Labels) > 0 {
		checked += "（" + strings.Join(result.Labels, "；") + "）"
	}
	progress := ""
	if len(result.Steps) > 0 {
		progress = camoufoxnative.OnboardingProgressMarker + result.Progress()
	}
	return fmt.Sprintf("完成 AI Studio 首次使用页 | 勾选=%s | 按钮=%s%s | 耗时=%s",
		checked, button, progress, result.Elapsed.Round(time.Millisecond))
}

// tryReserveVictim 在旧 Worker 尚未被其他替换选中时标记它，返回是否标记成功。
// ensureWorker 的替换与不经过 rebalanceMu 的冷却轮换都用它原子检查并标记，避免同一个 Worker 被两边同时淘汰
func (manager *accountWorkerManager) tryReserveVictim(accountID string) bool {
	manager.victimMu.Lock()
	defer manager.victimMu.Unlock()
	if _, reserved := manager.victims[accountID]; reserved {
		return false
	}
	manager.victims[accountID] = struct{}{}
	return true
}

// releaseVictim 解除旧 Worker 的替换标记
func (manager *accountWorkerManager) releaseVictim(accountID string) {
	manager.victimMu.Lock()
	delete(manager.victims, accountID)
	manager.victimMu.Unlock()
}

func (manager *accountWorkerManager) victimReserved(accountID string) bool {
	manager.victimMu.Lock()
	defer manager.victimMu.Unlock()
	_, reserved := manager.victims[accountID]
	return reserved
}

// idleWarmVictimFor 在分区内选择空闲热 Worker：账号已不可调度（需要登录、已停用、没有模型目录）的优先，其次账号长时间冷却的死槽位、
// 冷却中的账户，再次最久未用；coolingOnly 时只返回冷却中或不可调度的账户（分区有 Worker 正在启动时按需替换也能换掉僵尸 Worker）。
// 冷却中只算剩余不少于 aistudio.ShortCooldownMax 的冷却：分钟限额、限流这类短冷却一分钟内就恢复，
// 与健康的空闲 Worker 同档按最久未用排序，不为它优先关掉。只从同一分区选：Ultra 账户的启动不会淘汰普通 Worker，反之亦然。
// 候选的活动与冷却状态由账户池一次加锁给出（见 pickIdleVictim）
func (manager *accountWorkerManager) idleWarmVictimFor(excludeID string, modelID string, coolingOnly bool, partition aistudio.PoolScope) string {
	mode := victimAny
	if coolingOnly {
		mode = victimCooling
	}
	return manager.pickIdleVictim(excludeID, modelID, mode, partition)
}

// errWorkerAccountMissing 为 Worker 管理器里已经没有这个账户（已删除，见 ResetFor）
var errWorkerAccountMissing = errors.New("WAA worker 账户不存在")

// evictReservedVictim 在 rebalanceMu 外淘汰已预留的 victim（空闲回收与按需替换）。victim 在淘汰期间被删除时按已淘汰处理、不算错误：
// 删除（单个、批量删除与账户目录移走）先在账户池里取得独占、在回调里关闭它的 Worker（workers.ResetFor，起因为删除）、移出账户池，最后才从管理器移除，
// 于是这里取账户租约得到 aistudio.ErrAccountNotFound、账户池里也已没有它（Worker 已由删除流程关闭），或者取得租约后 ResetFor 得到
// errWorkerAccountMissing（管理器已移除）。关闭期间账户锁被占着，仍按 1 个槽位计入占用。原先淘汰持有 rebalanceMu，删除要等淘汰结束，
// 遇不到这种情况；现在按错误返回会让按需替换关掉已经启动好的新浏览器、请求失败，空闲回收写一条失败日志。
// 取租约得到 ErrAccountNotFound 而账户还在账户池里时不算已淘汰（errVictimFilesMissing）：账户的 account.json 或认证文件被外部移走、
// 目录扫描还没把它移出（单个缺失约 20 秒，批量缺失约 1 分钟），它的 Worker 还活着。原先一律按已淘汰处理，空闲回收原地空转、
// 每轮写一条“空闲回收”，按需替换不关旧浏览器就发布新的，驻留数超过峰值
func (manager *accountWorkerManager) evictReservedVictim(ctx context.Context, victim string, cause string) (bool, error) {
	evicted, err := manager.evictIdleWorkerFor(ctx, victim, cause)
	switch {
	case evicted && errors.Is(err, errWorkerAccountMissing):
		return true, nil
	case !evicted && errors.Is(err, aistudio.ErrAccountNotFound):
		if _, poolErr := manager.pool.Account(victim); errors.Is(poolErr, aistudio.ErrAccountNotFound) {
			return true, nil
		}
		return false, fmt.Errorf("%w: %w", errVictimFilesMissing, err)
	}
	return evicted, err
}

// errVictimFilesMissing 为淘汰对象还在账户池里、但账户文件已不在（见 evictReservedVictim），它的 Worker 还没有关闭
var errVictimFilesMissing = errors.New("淘汰对象的账户文件已不在，等目录扫描移出账户")

// staleVictimWait 为按需替换跳过账户文件已不在的淘汰对象之后，最多等多久还没有空出槽位、也没有别的淘汰对象就放弃（关掉没发布的新浏览器）：
// 目录被移走的账户由目录扫描在两轮（约 20 秒）内移出，批量缺失时约 1 分钟，上限比批量缺失再多一轮扫描。只删了 account.json、
// 目录还在的账户不会被移出，原先按需替换一直等到请求超时，不带期限的后台扩容一直挂住、占着启动占位
var staleVictimWait = (massMissingScans + 1) * accountScanInterval

// recheckStaleVictims 复查按需替换跳过的淘汰对象（账户文件已不在，见 ensureWorker）：已移出账户池的（移出流程已关闭它的 Worker，
// 空出的槽位由调用方按容量发布），或账户文件已放回的（取租约会成功，可以照常淘汰），解除预留、不再跳过，返回仍要跳过的。
// 原先跳过的对象保持预留到替换结束：文件放回后选号仍跳过它，替换一直等到请求超时
func (manager *accountWorkerManager) recheckStaleVictims(stale []string) []string {
	kept := stale[:0]
	for _, accountID := range stale {
		if account, err := manager.pool.Account(accountID); err == nil && !accountFilesPresent(account) {
			kept = append(kept, accountID)
			continue
		}
		manager.releaseVictim(accountID)
	}
	return kept
}

// accountFilesPresent 判断账户的 account.json 与认证文件都在（与账户池取租约时的检查相同）；没有持久文件的账户（测试构造）按都在处理
func accountFilesPresent(account *aistudio.Account) bool {
	if account == nil || account.ConfigPath == "" {
		return true
	}
	for _, path := range []string{account.ConfigPath, account.StoragePath} {
		if strings.TrimSpace(path) == "" {
			return false
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// replacementFitsLocked 判断按需替换已不必再淘汰：按 ensureWorker 扩容的同一口径统计分区占用（排空中的 Worker 按已让出计，
// 同分区每个启动占位计 1 个槽位，含这次替换自己的），合计不超过峰值时新 Worker 可以直接发布。等淘汰对象期间分区可能已空出槽位：
// 跳过的淘汰对象被目录扫描移出、其他 Worker 被删除或回收。调用方持有 rebalanceMu
func (manager *accountWorkerManager) replacementFitsLocked(partition aistudio.PoolScope) bool {
	members := manager.slotMembers()
	occupancy := manager.occupiedWorkersIn(partition, members)
	slots := occupancy.effectiveSlots()
	for openingAccountID := range manager.openings {
		if partitionOf(openingAccountID, members) != partition {
			continue
		}
		// 与扩容判断相同：账户锁被占用的已按 1 个槽位估计，不再重复计入
		if _, estimated := occupancy.lockBusy[openingAccountID]; !estimated {
			slots++
		}
	}
	return slots <= manager.maxActiveFor(partition)
}

// evictIdleWorkerFor 取得账户租约后关闭账户的空闲 Worker；cause 为停止日志的“起因=”（见 worker_stop_cause.go）
func (manager *accountWorkerManager) evictIdleWorkerFor(ctx context.Context, accountID string, cause string) (bool, error) {
	evictionCtx, cancel := context.WithTimeout(ctx, workerEvictionTimeout)
	defer cancel()
	lease, err := manager.pool.AcquireAccount(evictionCtx, accountID)
	if err != nil {
		if ctx.Err() == nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return false, nil
		}
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, errors.Join(err, lease.Release())
	}
	// 原地接手（见 extra_pool.go 的 extraAdopt）：起因在白名单里、账户是补充池成员且补充池低于常驻数时，给 Worker 打上补充池标记、
	// 不关浏览器，按“已空出槽位”返回，调用方照常做后续处理（撤销预留与登记、替补、补预热、发布）。补充池关闭时第一步就返回
	if manager.extraAdopt(accountID, cause) {
		return true, lease.Release()
	}
	resetErr := manager.ResetFor(accountID, cause)
	releaseErr := lease.Release()
	return true, errors.Join(resetErr, releaseErr)
}

func (manager *accountWorkerManager) ensureWorker(
	ctx context.Context,
	accountID string,
	modelID string,
	waitForOpening bool,
) (aistudio.ProtectedPreparer, error) {
	if manager.ensureHook != nil {
		manager.ensureHook(accountID)
	}
	bootstrapModel, err := manager.pool.BootstrapModel(accountID)
	if err != nil {
		return nil, err
	}
	workerCtx, cancel := context.WithCancel(ctx)
	stopLifecycle := context.AfterFunc(manager.lifecycle, cancel)
	defer func() {
		stopLifecycle()
		cancel()
	}()
	ctx = workerCtx
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 快路径：不持有全局 rebalanceMu，直接检查账户现成的 Worker。检查要等该账户的锁，
		// 该账户的 Worker 正在关闭或替换时可能等几秒（WAA proof 已在锁外生成）；原先持有 rebalanceMu 等待，
		// 全系统所有请求获取 Worker 都会跟着排队
		preparer, ready, err := manager.readyWorker(accountID, bootstrapModel)
		if err != nil {
			return nil, err
		}
		if ready {
			return preparer, nil
		}
		manager.rebalanceMu.Lock()
		if opening := manager.openings[accountID]; opening != nil {
			manager.rebalanceMu.Unlock()
			if !waitForOpening {
				return nil, errAccountWorkerOpening
			}
			// 等待期间这个请求不用 WAA runtime：标记后，启动里的认证续签不再等它（见 beginOpeningWait）
			endWait := beginOpeningWait(ctx, accountID)
			select {
			case <-ctx.Done():
				endWait()
				return nil, ctx.Err()
			case <-opening:
				endWait()
				continue
			}
		}
		// 持有 rebalanceMu 时不等待账户锁：锁被占用就放开全局锁，回到快路径里等待
		preparer, ready, busy, err := manager.checkReadyWorker(accountID, bootstrapModel, false)
		if busy {
			manager.rebalanceMu.Unlock()
			continue
		}
		if err != nil {
			manager.rebalanceMu.Unlock()
			return nil, err
		}
		if ready {
			manager.rebalanceMu.Unlock()
			return preparer, nil
		}
		// 容量只计账户所在分区：Worker 按账户当前所在号池（权益与 PRO_POOL、ULTRA_INCLUDE_PRO 共同决定）计入普通、Ultra 或 Pro 分区；
		// 带补充池标记的计入补充池（叠加视图，见 extra_pool.go）
		members := manager.slotMembers()
		partition := partitionOf(accountID, members)
		occupancy, occupied := manager.partitionOccupancyLocked(partition, members)
		_, replacing := occupied[accountID]
		// 本进程有过补充池 Worker 时，账户自己的锁被占用不按原槽位绕过容量判断：回到快路径等这把锁，再按叠加视图重新判断（见 extraSelfLockBusy）
		if manager.extraSelfLockBusy(accountID, occupancy) {
			manager.rebalanceMu.Unlock()
			continue
		}
		// 补充池的启动（ctx 带 withExtraStart：补充池预热、请求触发的扩容）：账户此刻仍是补充池成员（现查）时改按补充池的容量判断，
		// 启动占位与补充池标记在同一段 rebalanceMu 内写入；已不是成员时按 fallbackHome 走家分区或返回 errExtraMemberGone。
		// 账户已占着家分区的槽位（有 Worker、正在关闭或账户锁被占用）时补充池不启动它（预热与扩容只启动冷成员），按正在启动跳过；
		// 重开与重放（stay）照常在原槽位重开。没有这个 ctx 选项时 tagExtra 恒为假，与没有补充池时完全相同
		tagExtra := false
		if extraOptions, ok := extraStartFrom(ctx); ok && partition != aistudio.PoolScopeExtra {
			switch {
			case replacing && !extraOptions.stay:
				manager.rebalanceMu.Unlock()
				return nil, errAccountWorkerOpening
			case !replacing:
				switch manager.extraStartAs(accountID, extraOptions) {
				case extraAsExtra:
					partition, tagExtra = aistudio.PoolScopeExtra, true
					occupancy, _ = manager.partitionOccupancyLocked(partition, members)
				case extraAsGone:
					manager.rebalanceMu.Unlock()
					return nil, errExtraMemberGone
				}
			}
		}
		// 排空中的 Worker 按已让出槽位计（最多 drainLimit 个）：替补可以在旧 Worker 排空前启动，分区浏览器总数不超过 峰值 + drainLimit
		if replacing || occupancy.effectiveSlots() < manager.maxActiveFor(partition) {
			// 冷启动闸门（出口限流期间按路径放行，见 egress_guard.go）：低于常驻数的补位只受并发约束，补覆盖另受每分钟配额，
			// 已不低于常驻数的扩容暂停；账户自己重开不经闸门。补充池的冷启动一律按超出常驻（出口限流期间暂停，不占补位并发）
			path := coldStartExpand
			switch {
			case partition == aistudio.PoolScopeExtra:
			case workerStartSourceFrom(ctx) == workerStartCoverage:
				path = coldStartCoverage
			case occupancy.effectiveSlots() < manager.warmTargetFor(partition):
				path = coldStartRefill
			}
			releaseGate, gateErr := manager.admitColdStart(ctx, accountID, modelID, path, replacing)
			if gateErr != nil {
				manager.rebalanceMu.Unlock()
				return nil, gateErr
			}
			// 按补充池计、标记不是这次打上的（原槽位重开、残留标记）：在 extraMu 内核对标记还在再写启动占位（见 storeExtraOpening），
			// 之后关闭旧 Worker 的路径保留标记，新 Worker 发布时仍计入补充池；标记已被关闭流程去掉时重新判断（没有补充池时不进这里）
			if partition == aistudio.PoolScopeExtra && !tagExtra && !manager.storeExtraOpening(accountID) {
				releaseGate(false)
				manager.rebalanceMu.Unlock()
				continue
			}
			opening := make(chan struct{})
			manager.openings[accountID] = opening
			manager.openingSet.Store(accountID, struct{}{})
			if tagExtra {
				manager.setExtraOwnedLocked(accountID, true)
			}
			manager.rebalanceMu.Unlock()
			preparer, err := manager.startAuthenticatedWorker(ctx, accountID, bootstrapModel)
			releaseGate(err == nil)
			manager.rebalanceMu.Lock()
			if err == nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					err = errors.Join(ctxErr, discardAccountWorker(preparer))
				} else {
					preparer.cause = workerReadyFreeSlot
					if replacing {
						preparer.cause = workerReadyOwnSlot
					}
					err = activateAccountWorker(preparer)
				}
			}
			manager.finishOpening(accountID, opening)
			if partition == aistudio.PoolScopeExtra {
				// 补充池的启动结束占位之后（同一段 rebalanceMu）：账户已不占任何槽位时去掉标记（启动失败、取消；原槽位重开期间旧 Worker
				// 被关掉、新的又没发布）。放在结束占位之后：占位还在时关闭流程保留标记（见 clearExtraTagOnClose）
				manager.dropExtraTagLocked(accountID)
			}
			warmCount := len(manager.warmAccountIDsIn(partition))
			manager.rebalanceMu.Unlock()
			// 替补由 startReplacement 自己记录，预热由预热循环记录，不算按需扩容；其余无条件写，标明是否超出常驻
			// （原先只在超出常驻时写，诊断数不出低于常驻数的现场启动）
			if err == nil && !replacementStartup(ctx) && workerStartSourceFrom(ctx) != workerStartPrewarm {
				manager.requests.log("service", "INFO", fmt.Sprintf(
					"%s 按需扩容 | Worker=%d/%d | 超出常驻=%s",
					workerLogName(partition), warmCount, manager.maxActiveFor(partition), aboveResidentText(warmCount > manager.warmTargetFor(partition)),
				))
			}
			return preparer, err
		}
		// 不等待的选号（acquireWarmLeaseNow）只在分区有空槽时现场启动：替换空闲 Worker 要等旧 Worker 让出，按容量已满返回；
		// 替补（startReplacement）与补充池预热（extraLaunch）同样只用空槽，不替换其他账号的空闲 Worker
		if immediateStartup(ctx) || replacementStartup(ctx) || extraPrewarmStartup(ctx) {
			manager.rebalanceMu.Unlock()
			return nil, errAccountWorkerCapacity
		}
		// 淘汰选号与现场提升判断“能否替换”同一口径（replaceVictimFor，N3）：同分区有 Worker 正在启动时只换冷却中、死槽位、不可调度的，
		// 以及对该模型不可服务或空闲超过 victimIdleReplaceAfter 的健康空闲 Worker；刚就绪不到 rotationWarmupGrace 的不换（N6）。
		// 每个分区每分钟的按需替换不超过 replacementsPerMinute（N6），超过时排队等待（不等待的选号按容量已满返回）
		// 同分区正在锁外关闭空闲回收的 Worker 时不选替换对象：回收关完就空出槽位，按空槽扩容，不必再淘汰另一个空闲 Worker
		// （原先回收全程持有 rebalanceMu，这里等它结束后走扩容）；等待的请求由回收结束时的调度信号唤醒，不等待的选号按容量已满返回
		victim := ""
		if manager.reaping[partition] == 0 && manager.replacementAllowed(ctx, partition) {
			victim = manager.replaceVictimFor(accountID, modelID, partition)
		}
		// 与冷却轮换共用淘汰标记：选中后原子标记，已被轮换标记的视为不可用，下一轮重新选择
		if victim != "" && !manager.tryReserveVictim(victim) {
			victim = ""
		}
		if victim == "" {
			manager.rebalanceMu.Unlock()
			if !waitForOpening {
				return nil, errAccountWorkerCapacity
			}
			if err := waitWarmCandidate(ctx, 100*time.Millisecond); err != nil {
				return nil, err
			}
			continue
		}
		// 冷启动闸门：出口限流期间替换空闲 Worker 一律暂停，只有补覆盖（驻留里没有能服务该模型的热 Worker）按配额放行；
		// 选中淘汰对象之后才判断，等待淘汰对象的复查不会重复计数
		path := coldStartReplace
		if workerStartSourceFrom(ctx) == workerStartCoverage {
			path = coldStartCoverage
		}
		releaseGate, gateErr := manager.admitColdStart(ctx, accountID, modelID, path, false)
		if gateErr != nil {
			manager.releaseVictim(victim)
			manager.rebalanceMu.Unlock()
			return nil, gateErr
		}
		// 补充池残留标记的账户（标记不是这次打上的）同样先核对标记还在（见上面空槽路径与 storeExtraOpening）
		if partition == aistudio.PoolScopeExtra && !tagExtra && !manager.storeExtraOpening(accountID) {
			manager.releaseVictim(victim)
			releaseGate(false)
			manager.rebalanceMu.Unlock()
			continue
		}
		// 闸门放行后才记一次按需替换（N6）：被闸门拒掉的尝试没有启动浏览器，不占每分钟的替换名额。原先选中淘汰对象就记，
		// 出口限流期间每个排队请求每次复查都用掉一次，名额很快用完，闸门本来会放行的补覆盖也拿不到可替换的 Worker
		manager.noteReplacement(ctx, partition)
		// staleVictims 为账户文件已不在、跳过的淘汰对象（见下面的循环），替换结束时一并解除预留；staleSince 为第一次跳过的时间
		var staleVictims []string
		var staleSince time.Time
		defer func() {
			manager.releaseVictim(victim)
			for _, stale := range staleVictims {
				manager.releaseVictim(stale)
			}
		}()
		opening := make(chan struct{})
		manager.openings[accountID] = opening
		manager.openingSet.Store(accountID, struct{}{})
		if tagExtra {
			manager.setExtraOwnedLocked(accountID, true)
		}
		manager.rebalanceMu.Unlock()
		// endExtraOpening 结束补充池启动的占位之后（调用方持有 rebalanceMu）去掉已不占槽位的账户的标记（见空槽路径）；没有补充池时什么也不做
		endExtraOpening := func() {
			if partition == aistudio.PoolScopeExtra {
				manager.dropExtraTagLocked(accountID)
			}
		}
		pending, startErr := manager.startAuthenticatedWorker(ctx, accountID, bootstrapModel)
		releaseGate(startErr == nil)
		if startErr != nil {
			manager.rebalanceMu.Lock()
			manager.finishOpening(accountID, opening)
			endExtraOpening()
			manager.rebalanceMu.Unlock()
			return nil, startErr
		}
		// abandon 关闭还没发布的新 Worker 后再结束启动占位：关闭浏览器不持有 rebalanceMu，启动占位一直保留到浏览器关完（期间照常计入占用）
		abandon := func(cause error) (aistudio.ProtectedPreparer, error) {
			discardErr := discardAccountWorker(pending)
			manager.rebalanceMu.Lock()
			manager.finishOpening(accountID, opening)
			endExtraOpening()
			manager.rebalanceMu.Unlock()
			return nil, errors.Join(cause, discardErr)
		}
		// publish 在 rebalanceMu 内发布新 Worker 并结束启动占位（调用方已加锁，返回前解锁），kind 为日志里的“按需替换”或“按需扩容”
		publish := func(kind string) (aistudio.ProtectedPreparer, error) {
			pending.cause = workerReadyFreeSlot
			if kind == "按需替换" {
				pending.cause = workerReadyReplace
			}
			activationErr := activateAccountWorker(pending)
			manager.finishOpening(accountID, opening)
			endExtraOpening()
			warmCount := len(manager.warmAccountIDsIn(partition))
			manager.rebalanceMu.Unlock()
			if activationErr != nil {
				return nil, activationErr
			}
			if workerStartSourceFrom(ctx) != workerStartPrewarm {
				// 按需替换的对象被补充池原地接手（见 extraAdopt）时末尾写去向
				handOff := ""
				if kind == "按需替换" {
					handOff = manager.handOffSuffix(victim)
				}
				manager.requests.log("service", "INFO", fmt.Sprintf(
					"%s %s | Worker=%d/%d | 超出常驻=%s%s",
					workerLogName(partition), kind, warmCount, manager.maxActiveFor(partition), aboveResidentText(warmCount > manager.warmTargetFor(partition)),
					handOff,
				))
			}
			return pending, nil
		}
		for {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return abandon(ctxErr)
			}
			if victim == "" {
				// 选下一个淘汰对象之前：先复查跳过的对象（已移出的不再算、文件放回的重新参与选号），再看分区是否已空出槽位。
				// 原先只等下一个淘汰对象：跳过的对象被目录扫描移出、槽位已空出后，峰值为 1 的分区一直等到请求超时、关掉已启动好的新浏览器，
				// 不带期限的后台扩容一直挂住、占着启动占位；峰值更大时又淘汰一个健康的空闲 Worker，分区比峰值少一个
				staleVictims = manager.recheckStaleVictims(staleVictims)
				manager.rebalanceMu.Lock()
				if manager.replacementFitsLocked(partition) {
					return publish("按需扩容")
				}
				victim = manager.pickReplaceVictim(accountID, modelID, victimAny, partition)
				if victim != "" && !manager.tryReserveVictim(victim) {
					victim = ""
				}
				manager.rebalanceMu.Unlock()
			}
			if victim == "" {
				// 只剩跳过的对象可换时等待有上限（staleVictimWait）：只删了 account.json、目录还在的账户不会被目录扫描移出
				if len(staleVictims) > 0 && time.Since(staleSince) >= staleVictimWait {
					return abandon(fmt.Errorf("%w：等了 %s 仍没有空出槽位或其他可淘汰的 Worker", errVictimFilesMissing, staleVictimWait))
				}
				if err := waitWarmCandidate(ctx, 100*time.Millisecond); err != nil {
					return abandon(err)
				}
				continue
			}
			// 锁外淘汰（关一个浏览器要几秒，原先持有 rebalanceMu，期间所有账户的冷启动、扩容、替换与移除都要排队）：
			// victim 已预留，其他淘汰路径不会再选它；本账户的启动占位一直保留，victim 的 Worker 关完之前也照常计入占用
			// （occupiedWorkersIn），期间分区不会多放出槽位。发布新 Worker 与结束占位仍在 rebalanceMu 内一起完成
			evicted, evictionErr := manager.evictReservedVictim(ctx, victim, workerStopReplace)
			if errors.Is(evictionErr, errVictimFilesMissing) && ctx.Err() == nil {
				// 淘汰对象的账户文件被外部移走、还在账户池里（Worker 还活着）：不算淘汰，换下一个对象，新浏览器照常等。它保持预留到这次
				// 替换结束：它已不可调度、排在选号最前，解除预留的话下一轮又选回它，在它身上原地空转。目录扫描移出它时由移出流程关闭它的 Worker
				manager.requests.log(victim, "WARN", fmt.Sprintf("WAA Worker 按需替换跳过淘汰对象 | 错误=%v", evictionErr))
				if len(staleVictims) == 0 {
					staleSince = time.Now()
				}
				staleVictims = append(staleVictims, victim)
				victim = ""
				continue
			}
			if evictionErr == nil && evicted {
				manager.rebalanceMu.Lock()
				return publish("按需替换")
			}
			if evictionErr != nil || ctx.Err() != nil {
				return abandon(errors.Join(evictionErr, ctx.Err()))
			}
			manager.releaseVictim(victim)
			victim = ""
		}
	}
}

// beginOpeningWait 把 ctx 里同一账户的租约标记为正在等待该账户的 Worker 启动结束（aistudio.AccountLease.BeginOpeningWait）：
// 冷启动时持有租约的请求 A 启动 Worker、启动里遇到登录失效要续签，续签先等同账户其他请求结束（WaitForAuthRefresh），
// 而同账户的请求 B 正在这里等 A 的启动结束，两边互相等到 authRefreshWaitLimit（12 秒）才放行。标记后续签不等 B，
// 12 秒上限保留作兜底。ctx 没有租约或租约属于其他账户时为空操作；返回的函数撤销标记
func beginOpeningWait(ctx context.Context, accountID string) func() {
	lease, ok := aistudio.AccountLeaseFromContext(ctx)
	if !ok || lease.Account().ID != accountID {
		return func() {}
	}
	return lease.BeginOpeningWait()
}

// admitColdStart 经冷启动闸门（见 egress_guard.go）判断这次冷启动：没有闸门、账户自己重开（replacing，或来源为重开：请求已取得租约、
// 发送时 Worker 不在了）时直接放行；暂停时返回 errEgressColdStartPaused（调用方按容量处理）。放行时返回的函数在
// startAuthenticatedWorker 返回后调用一次，退还并发名额
func (manager *accountWorkerManager) admitColdStart(
	ctx context.Context, accountID string, modelID string, path coldStartPath, replacing bool,
) (func(started bool), error) {
	noop := func(bool) {}
	gate := manager.coldStartGate.Load()
	if gate == nil || *gate == nil || replacing || workerStartSourceFrom(ctx) == workerStartReopen {
		return noop, nil
	}
	release, ok := (*gate)(accountID, modelID, path)
	if !ok {
		return noop, errEgressColdStartPaused
	}
	if release == nil {
		release = noop
	}
	return release, nil
}

// aboveResidentText 为“按需扩容”“按需替换”日志里的“超出常驻=是|否”
func aboveResidentText(above bool) string {
	if above {
		return "是"
	}
	return "否"
}

// startAuthenticatedWorker 启动账户 Worker。启动阶段确认登录失效（登录页跳转、签名 Cookie 失效、Camoufox 页面停在 Google 登录或确认身份页，
// 见 aistudio.DefinitiveAuthenticationFailure）时，
// 在请求租约内恢复一次认证并重新启动；仍失败时账户标为需要登录，错误带 authHandled，上层不再恢复第二次。
// 预热与后台扩容没有租约，也不为此另取普通租约（会更新 LastUsed、把账户显示为忙碌，干扰 idleWarmVictimFor
// 与预热轮换选号）：账户保存了续签材料时留给带租约的按需启动恢复，没有续签材料时按启动前的认证代际标为需要登录
func (manager *accountWorkerManager) startAuthenticatedWorker(ctx context.Context, accountID string, model string) (*accountWorkerPreparer, error) {
	if manager.pool.OrgDisabled(accountID) {
		// 所属组织停用了 AI Studio 的账户不再启动浏览器（调度本来就不会挑它，这里兜底：不占启动名额、不等页面）
		return nil, &accountWorkerInitError{err: errWorkerOrgDisabled}
	}
	if err := manager.ipPool().fixedPausedError(accountID); err != nil {
		// 固定分配下账户的固定端口暂停使用（冷却中或被其他进程占用）：不占启动名额、不换端口，等端口恢复（名额到手后申请时再判一次）
		return nil, &accountWorkerInitError{err: err}
	}
	manager.logParkedStart(ctx, accountID)
	generation := manager.pool.AuthGeneration(accountID)
	worker, err := manager.startOrgCheckedWorker(ctx, accountID, model)
	if err == nil {
		manager.persistStartupCookies(accountID, generation, worker)
		manager.persistStartupLocalStorage(accountID, generation, worker)
		manager.noteBrowserReady(accountID, worker)
	}
	if err != nil && aistudio.OrgDisabledFailure(err) {
		// 组织停用（页面停在组织停用页、已立即失败，或启动期间被其他路径确认）：不是登录失效，不续签、不标需要登录
		return nil, err
	}
	if err == nil || ctx.Err() != nil || !aistudio.DefinitiveAuthenticationFailure(err) {
		return worker, err
	}
	lease, leased := aistudio.AccountLeaseFromContext(ctx)
	if !leased || lease.Account().ID != accountID {
		marked, markErr := manager.markStartupAuthRequired(accountID, generation, time.Now(), err)
		if !marked && markErr == nil {
			return nil, err
		}
		return nil, &accountWorkerInitError{err: errors.Join(err, markErr), authHandled: true}
	}
	if manager.refresher == nil {
		marked, markErr := lease.MarkAuthenticationFailure(err)
		if marked && markErr == nil {
			manager.confirmAuthRequired(accountID, lease.Account().Config.Label, authMarkFromCause(authFromStartup, err))
		}
		return nil, &accountWorkerInitError{err: errors.Join(err, markErr), authHandled: true}
	}
	// 续签器确认的登录失效按“启动”来源写“账号需要登录”（没有标记时记成续签重放）
	recoverCtx := withAuthRequiredSource(ctx, authFromStartup)
	if recoverErr := manager.refresher.Recover(recoverCtx, err); recoverErr != nil {
		return nil, &accountWorkerInitError{err: recoverErr, authHandled: true}
	}
	renewed := manager.pool.AuthGeneration(accountID)
	// 续签后的第二次启动同样识别组织停用（续签后才落到组织停用页的账户这次就进入状态，不等下次启动）
	worker, err = manager.startOrgCheckedWorker(ctx, accountID, model)
	if err == nil {
		manager.persistStartupCookies(accountID, renewed, worker)
		manager.persistStartupLocalStorage(accountID, renewed, worker)
		manager.noteBrowserReady(accountID, worker)
		return worker, nil
	}
	if aistudio.DefinitiveAuthenticationFailure(err) {
		err = manager.refresher.markAuthenticationRequired(recoverCtx, err)
	}
	return nil, &accountWorkerInitError{err: err, authHandled: true}
}

// errWorkerOrgDisabled 与 errWorkerOrgDisabledDuringStart 为账户已处于组织停用状态时不启动、不发布 Worker 的错误
// （满足 aistudio.OrgDisabledFailure）：账户已在这个状态，不再登记、不累计次数（不带原因种类，enterOrgDisabled 遇到它们什么都不做，
// 见 alreadyRestrictedSentinel）
var (
	errWorkerOrgDisabled            = fmt.Errorf("%w，不启动 Worker", aistudio.ErrOrgDisabled)
	errWorkerOrgDisabledDuringStart = fmt.Errorf("%w，刚启动的 Worker 不发布（启动期间确认）", aistudio.ErrOrgDisabled)
)

// startOrgCheckedWorker 启动 Worker 并处理组织停用：启动期间账户被其他路径确认所属组织停用了 AI Studio 时，刚启动的 Worker
// 不发布、立即关闭让出槽位；页面停在组织停用页（已立即失败，不再等满 INIT_TIMEOUT）时进入组织停用状态，不再被预热、替补、
// 扩容挑中（账户已在这个状态时返回的是 errWorkerOrgDisabled，不再登记）
func (manager *accountWorkerManager) startOrgCheckedWorker(ctx context.Context, accountID string, model string) (*accountWorkerPreparer, error) {
	worker, err := manager.startReservedWorker(ctx, accountID, model)
	if err == nil && manager.pool.OrgDisabled(accountID) {
		return nil, errors.Join(&accountWorkerInitError{err: errWorkerOrgDisabledDuringStart}, discardAccountWorker(worker))
	}
	if err != nil && ctx.Err() == nil && aistudio.OrgDisabledFailure(err) && !errors.Is(err, errWorkerOrgDisabled) {
		manager.confirmOrgDisabled(accountID, err)
	}
	return worker, err
}

// startupCookieTimeout 为 Worker 启动完成后导出浏览器 Cookie 的上限
const startupCookieTimeout = 5 * time.Second

// persistStartupCookies 在 Worker 启动完成后立即把浏览器 Cookie 合并写回账户的认证文件（N1）：浏览器登录 AI Studio 时会轮换
// __Secure-1PSIDTS、SIDCC 等 Cookie，原先只在一次生成之后才写回，Worker 启动后还没生成过时，Go 通道（GenerateAccessToken、
// GetAiStudioBenefitTier、目录同步、登录复核）一直用启动前的旧 Cookie，401 多半来自这里。generation 为启动前读取的认证代际，
// 期间保存过新登录或续签时不写；同步执行（有上限），不在测试的临时目录清理之后还写文件。失败只写一条警告，不影响启动
func (manager *accountWorkerManager) persistStartupCookies(accountID string, generation uint64, preparer *accountWorkerPreparer) {
	if manager == nil || manager.pool == nil || preparer == nil || preparer.worker == nil {
		return
	}
	base := manager.lifecycle
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithTimeout(base, startupCookieTimeout)
	defer cancel()
	state, err := preparer.worker.BrowserStorageState(ctx)
	if err != nil || len(state.Cookies) == 0 {
		return
	}
	if _, err := manager.pool.MergeBrowserCookies(accountID, generation, state.Cookies); err != nil && manager.requests != nil {
		manager.requests.log(accountID, "WARN", "WAA Worker 启动后写回 Cookie 失败 | 错误="+err.Error())
	}
}

// confirmOrgDisabled 在 Worker 启动确认账号所属组织停用了 AI Studio 后调用：经账户池的组织停用回调（newTrackedService 挂上的
// 生成服务回调，与 aistudio 内部识别共用一处接线）进入组织停用状态（登记、持久化、写日志、目录改为长间隔复查，见 enterOrgDisabled）；
// 没有挂上回调时只写账户池的标记
func (manager *accountWorkerManager) confirmOrgDisabled(accountID string, cause error) {
	if manager == nil || manager.pool == nil {
		return
	}
	manager.pool.ReportOrgDisabled(accountID, aistudio.OrgDisabledFromStartup, cause)
}

// markStartupAuthRequired 处理没有请求租约的启动路径上的登录失效，返回是否把账户标为需要登录。
// failedAt 为启动失败的时刻（不是启动开始时刻）：启动要 9–30 秒，期间同账号由 Go 通道完成的请求（CountTokens 等）会把认证检查时间
// 推到启动开始之后；按开始时刻写，这次标记会被当作陈旧跳过，或者标记之后，一个在启动期间取得、稍后才成功的租约把账户改回就绪，
// 又被预热选中再冷启动一次。按失败时刻写，标记之前取得的租约都更早，改不回它；认证代际照旧检查（期间保存过新登录时不写）
func (manager *accountWorkerManager) markStartupAuthRequired(
	accountID string,
	generation uint64,
	failedAt time.Time,
	cause error,
) (bool, error) {
	account, err := manager.pool.Account(accountID)
	if err != nil {
		return false, err
	}
	// 有续签材料、且本平台能续签时留给带租约的按需启动恢复；非 Windows 上续签必然失败，按没有材料处理
	if state, loadErr := aistudio.LoadStorageState(account.StoragePath); loadErr == nil && authRefreshMaterial(state) &&
		manager.refresher.renewPlatform() {
		return false, nil
	}
	// 启动阶段的登录失效多为登录页跳转或签名 Cookie 失效（本地证据），直接标记；上游 401 的复核只在请求路径（见 auth_recheck.go）
	marked, err := manager.pool.MarkAuthenticationRequiredIfGeneration(accountID, generation, failedAt, cause.Error())
	if marked && manager.refresher != nil && manager.refresher.publish != nil {
		manager.refresher.publish()
	}
	if marked {
		// 启动失败的账户没有驻留 Worker，释放登记不做任何事；只写需要登录记录与“账号需要登录 | 来源=启动”（停在登录页为浏览器证据）
		manager.confirmAuthRequired(accountID, account.Config.Label, authMarkFromCause(authFromStartup, cause))
	}
	return marked, err
}

// noteBrowserReady 在新启动的 Worker 已登录（浏览器停在 AI Studio 输入框，或纯 Go 运行时载入了页面）后调用生成服务的回调
// （见 browserReady）：计入同一出口成批判定，清除账户的需要登录记录。复用已驻留的 Worker（没有新启动浏览器）时不调用
func (manager *accountWorkerManager) noteBrowserReady(accountID string, preparer *accountWorkerPreparer) {
	if manager == nil || preparer == nil || !preparer.pending {
		return
	}
	if ready := manager.browserReady.Load(); ready != nil && *ready != nil {
		(*ready)(accountID, preparer.egress)
	}
}

// logParkedStart 在启动停放的疑似账户（重启前判定需要登录、冷启动与选号排在最后，见 auth_required.go）的 Worker 之前写一行，按冷启动来源
// 写为什么挑到它（见 parkedStartReason）；冷启动成功即清除记录，停在登录页时按浏览器证据重新记下
func (manager *accountWorkerManager) logParkedStart(ctx context.Context, accountID string) {
	note, parked := manager.parkedOf(accountID)
	if !parked || manager.requests == nil {
		return
	}
	source := workerStartSourceFrom(ctx)
	manager.requests.log(manager.workerLabel(accountID), "INFO", fmt.Sprintf(
		"启动停放的疑似账户（%s） | 启动来源=%s | 原判定=%s（来源=%s，于 %s）",
		parkedStartReason(source), orDash(source), authBasisText(note.basis), orDash(note.source), note.at.UTC().Format(time.RFC3339),
	))
}

// parkedStartReason 返回启动停放的疑似账户的原因（按冷启动来源）：预热、替补、扩容、补覆盖（含补充池）都按候选顺序把停放的账户排在最后，
// 挑到它说明没有其他可用账户；按需为请求现场：没有其他可用账户（请求现场冷启动排在最后，转写、Live、Veo 有别的可用候选时不选它），
// 或请求固定了这个账户（指定账户、文件或会话绑定）；重开为生成请求发送时原 Worker 已不在、重新启动
func parkedStartReason(source string) string {
	switch source {
	case workerStartOnDemand:
		return "没有其他可用账户，或请求固定了这个账户"
	case workerStartReopen:
		return "原 Worker 已不在，重新启动"
	default:
		return "没有其他可用账户"
	}
}

// promote 为请求现场提升备用账户（来源默认为按需；补覆盖由调用方标记）
func (manager *accountWorkerManager) promote(ctx context.Context, accountID string, modelID string) (aistudio.ProtectedPreparer, error) {
	if workerStartSourceFrom(ctx) == "" {
		ctx = withWorkerStartSource(ctx, workerStartOnDemand)
	}
	return manager.ensureWorker(ctx, accountID, modelID, false)
}

func (manager *accountWorkerManager) withoutOpening(accountIDs []string) ([]string, bool) {
	manager.rebalanceMu.Lock()
	defer manager.rebalanceMu.Unlock()
	result := make([]string, 0, len(accountIDs))
	pending := false
	for _, accountID := range accountIDs {
		if manager.openings[accountID] != nil {
			pending = true
			continue
		}
		result = append(result, accountID)
	}
	return result, pending
}

// StartPrewarm 启动有界预热，返回的通道在第一个 Worker 就绪或这一轮结束时给出结果（keepWarm、热更新与淘汰后的补齐）
func (manager *accountWorkerManager) StartPrewarm(ctx context.Context) <-chan error {
	return manager.startPrewarm(ctx, false)
}

// startFirstPrewarm 开始生成服务启动时的首轮预热：先把全部分区标为首轮预热还没出结果，由 fillWarm 按分区清除（见 first_warm.go）；
// 这一轮没能开始（管理器已关闭、已有一轮在进行）时立即全部清除
func (manager *accountWorkerManager) startFirstPrewarm(ctx context.Context) <-chan error {
	manager.beginFirstWarm()
	return manager.startPrewarm(ctx, true)
}

func (manager *accountWorkerManager) startPrewarm(ctx context.Context, initial bool) <-chan error {
	first := make(chan error, 1)
	manager.mu.RLock()
	closed := manager.closed
	manager.mu.RUnlock()
	if closed {
		if initial {
			manager.settleAllFirstWarm()
		}
		first <- fmt.Errorf("WAA worker manager 已关闭")
		close(first)
		return first
	}
	if !manager.fillMu.TryLock() {
		if initial {
			manager.settleAllFirstWarm()
		}
		if len(manager.WarmAccountIDs()) > 0 {
			first <- nil
		} else {
			first <- fmt.Errorf("WAA 预热已在进行")
		}
		close(first)
		return first
	}
	fillContext, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(manager.lifecycle, cancel)
	go manager.fillWarm(fillContext, first, initial, func() {
		stop()
		cancel()
	})
	return first
}

// fillWarm 以滑动窗口并发预热 Worker：任意一个完成后立刻补上下一个，不再等整批结束，
// 单个启动慢的账户不会拖住其他并发槽位；常驻数与并发数运行中调整后下一轮即按新值执行。
// initial 为生成服务启动时的首轮：各分区的首轮预热状态按 first_warm.go 的约束清除
func (manager *accountWorkerManager) fillWarm(ctx context.Context, first chan<- error, initial bool, cleanup func()) {
	startedAt := time.Now()
	defer cleanup()
	defer manager.fillMu.Unlock()
	defer close(first)
	// settle 记分区的首轮预热已出结果；首轮结束（含取消）时全部清除
	settle := func(partition aistudio.PoolScope) {
		if initial {
			manager.settleFirstWarm(partition)
		}
	}
	if initial {
		defer manager.settleAllFirstWarm()
	}
	notified := false
	notify := func(err error) {
		if notified {
			return
		}
		notified = true
		first <- err
	}
	var failures []error
	var classifyErr error
	failedAccounts := make(map[string]struct{})
	// inflight 为本轮正在启动的账户与其所在的 Worker 分区
	inflight := make(map[string]aistudio.PoolScope)
	results := make(chan warmResult, warmResultBuffer)
	launched := 0
	// capacityFull 为 Worker 槽位已满的分区：该分区本轮不再启动新的
	capacityFull := make(map[aistudio.PoolScope]bool, len(workerPartitions))
	// egressPaused 为冷启动被出口闸门暂停（补位并发已满）的分区：同样不再启动新的，直到该分区有一个启动结束（名额退还）
	egressPaused := make(map[aistudio.PoolScope]bool, len(workerPartitions))
	// openingElsewhere 记录已由其他路径（如请求按需扩容）在启动的账户，本轮不再重复尝试，避免空转
	openingElsewhere := make(map[string]struct{})
	var busySince time.Time
	manager.fillActive.Store(true)
	manager.fillStartedAt.Store(startedAt.UnixNano())
	manager.fillLaunched.Store(0)
	defer func() {
		manager.fillActive.Store(false)
		manager.fillInflight.Store(0)
	}()
	handle := func(result warmResult) {
		partition := inflight[result.accountID]
		delete(inflight, result.accountID)
		manager.fillInflight.Store(int32(len(inflight)))
		// 一个启动结束（成功或失败）就退还了补位名额：被出口闸门暂停的分区可以再试
		pausedHere := errors.Is(result.err, errEgressColdStartPaused)
		if !pausedHere {
			delete(egressPaused, partition)
		}
		if result.err == nil {
			manager.clearWarmFailure(result.accountID)
			settle(partition)
			notify(nil)
			return
		}
		if ctx.Err() != nil {
			return
		}
		// 出口限流中、补位名额已满：不算失败，不进预热失败黑名单，原因写明是出口限流而不是槽位已满（先于容量判断：它也满足 errAccountWorkerCapacity）
		if pausedHere {
			egressPaused[partition] = true
			return
		}
		// 槽位已满或该账户已在启动：不算失败，该分区本轮不再启动新的，交给 keepWarm 稍后重试
		if errors.Is(result.err, errAccountWorkerCapacity) {
			capacityFull[partition] = true
			return
		}
		if errors.Is(result.err, errAccountWorkerOpening) {
			openingElsewhere[result.accountID] = struct{}{}
			return
		}
		// 固定分配下固定端口暂停使用：不算失败（端口恢复后不被预热失败的退避耽误）
		if errors.Is(result.err, errProxyPoolPortPaused) {
			return
		}
		failures = append(failures, fmt.Errorf("预热账户 %s: %w", result.accountID, result.err))
		failedAccounts[result.accountID] = struct{}{}
		manager.noteWarmFailure(result.accountID)
	}
	for {
		if err := ctx.Err(); err != nil {
			for len(inflight) > 0 {
				handle(<-results)
			}
			if !notified {
				notify(errors.Join(append(failures, err)...))
			}
			return
		}
		manager.fillLoopAt.Store(time.Now().UnixNano())
		manager.fillInflight.Store(int32(len(inflight)))
		warm := manager.WarmAccountIDs()
		// 每个分区从自己的账户补齐到自己的常驻数（见 worker_partition.go）
		members := manager.slotMembers()
		summary := manager.bootstrapSummary()
		targets := make(map[aistudio.PoolScope]int, len(workerPartitions))
		warmCounts := make(map[aistudio.PoolScope]int, len(workerPartitions))
		inflightCounts := make(map[aistudio.PoolScope]int, len(workerPartitions))
		for _, partition := range inflight {
			inflightCounts[partition]++
		}
		filled := true
		for _, partition := range workerPartitions {
			targets[partition] = manager.fillTargetFor(partition, summary)
			warmCounts[partition] = len(inPartition(warm, members, partition))
			filled = filled && warmCounts[partition] >= targets[partition]
		}
		if filled && len(inflight) == 0 {
			if launched > 0 {
				// Worker 数只计三个分区（补充池 Worker 由补充池自己预热，见 extra_pool.go）；没有补充池 Worker 时就是 len(warm)
				manager.requests.log("service", "INFO", fmt.Sprintf(
					"WAA Worker 预热完成 | Worker=%d/%d | 耗时=%s",
					manager.mainWarmCount(warm), manager.PrewarmTarget(), time.Since(startedAt).Round(time.Millisecond),
				))
			}
			notify(nil)
			return
		}
		remaining := manager.warmConcurrencyValue() - len(inflight)
		pendingBusy := false
		readyCount := 0
		classified := false
		var roundClassifyErr error
		var runtimeBusyErr error
		for _, partition := range workerPartitions {
			slots := min(remaining, targets[partition]-warmCounts[partition]-inflightCounts[partition])
			if capacityFull[partition] || egressPaused[partition] || slots <= 0 {
				// 首轮：该分区没有进行中的启动、这一轮也不再为它启动（已达常驻数、槽位已满、被出口闸门暂停，
				// 或冷启动名额被排在前面的分区占满），首轮预热对它已有结果
				if inflightCounts[partition] == 0 {
					settle(partition)
				}
				continue
			}
			classified = true
			groups, err := manager.classifyBootstrapCandidates(ctx, warm, partition)
			if err != nil {
				if roundClassifyErr == nil {
					roundClassifyErr = err
				}
				if inflightCounts[partition] == 0 {
					settle(partition)
				}
				continue
			}
			skipped := make(map[string]struct{}, len(failedAccounts)+len(inflight))
			for accountID := range failedAccounts {
				skipped[accountID] = struct{}{}
			}
			for accountID := range inflight {
				skipped[accountID] = struct{}{}
			}
			for accountID := range manager.recentWarmFailures(time.Now()) {
				skipped[accountID] = struct{}{}
			}
			for accountID := range openingElsewhere {
				skipped[accountID] = struct{}{}
			}
			for _, accountID := range manager.OpeningAccountIDs() {
				skipped[accountID] = struct{}{}
			}
			ready := excludeAccountIDs(groups.StandbyReady, skipped)
			busy := excludeAccountIDs(groups.StandbyBusy, skipped)
			var readyBusyErr, standbyBusyErr error
			ready, readyBusyErr = manager.runtimeAvailable(ready)
			busy, standbyBusyErr = manager.runtimeAvailable(busy)
			runtimeBusyErr = errors.Join(runtimeBusyErr, readyBusyErr, standbyBusyErr)
			pendingBusy = pendingBusy || len(busy) > 0
			// 坏号（连续裸限流）移出，能服务主用模型多的排前、其次看热门模型，同分时近期成功过的排前（见 rankColdCandidates）；
			// 停放的疑似账户（重启前判定需要登录，见 auth_required.go）排在最后，预热先用别的账户
			ready = manager.deferParked(manager.rankColdCandidates(partition, ready))
			readyCount += len(ready)
			started := ready[:min(slots, len(ready))]
			for _, accountID := range started {
				inflight[accountID] = partition
				launched++
				go func(accountID string) {
					// 不等待 Worker 槽位：槽位满时立即返回；冷启动名额按后台启动排队，让给按需启动（见 startupSlots）。
					// 单个任务限时，避免个别账户拖住整轮预热
					taskCtx, taskCancel := context.WithTimeout(
						withWorkerStartSource(withBackgroundStartup(ctx), workerStartPrewarm), time.Duration(manager.initTimeout.Load())+warmTaskGrace,
					)
					_, err := manager.ensureWorker(taskCtx, accountID, "", false)
					taskCancel()
					results <- warmResult{accountID: accountID, err: err}
				}(accountID)
			}
			remaining -= len(started)
			manager.fillLaunched.Store(int32(launched))
			manager.fillInflight.Store(int32(len(inflight)))
			if len(started) > 0 {
				busySince = time.Time{}
			}
			// 首轮：该分区没有可启动的账户（候选用完、都在启动失败冷却中或都在忙），也没有进行中的启动：不让请求再等它
			if inflightCounts[partition]+len(started) == 0 {
				settle(partition)
			}
		}
		if classified {
			classifyErr = roundClassifyErr
		}
		if len(inflight) == 0 {
			if pendingBusy {
				if busySince.IsZero() {
					busySince = time.Now()
				}
				if time.Since(busySince) < warmBusyWaitLimit {
					if err := waitWarmCandidate(ctx, 100*time.Millisecond); err != nil && !notified {
						notify(errors.Join(append(failures, err)...))
					}
					continue
				}
			}
			warm = manager.WarmAccountIDs()
			if len(warm) > 0 {
				// 本轮暂时无法继续：记录原因后结束，由 keepWarm 定期再补
				reason := fmt.Sprintf("暂无可启动的账户（预热失败冷却中 %d 个）", len(manager.recentWarmFailures(time.Now())))
				level := "INFO"
				full, anyFull := fullPartition(capacityFull)
				_, anyPaused := fullPartition(egressPaused)
				switch {
				case anyPaused && !anyFull:
					reason = egressColdStartPausedReason
				case anyFull:
					occupancy := manager.occupiedWorkersIn(full, manager.slotMembers())
					reason = fmt.Sprintf("%s 槽位已满（占用 %d / 峰值上限 %d）", workerSlotName(full), occupancy.effectiveSlots(), manager.maxActiveFor(full))
					level = "WARN"
				case classifyErr != nil:
					reason = "候选账户分类失败: " + strings.TrimSpace(classifyErr.Error())
					level = "WARN"
				case pendingBusy:
					reason = "候选账户均在忙碌"
				case readyCount > 0:
					reason = "等待本轮启动结果"
				}
				// 按分区判断是否预热不足，日志写出该分区的计数（没有 Ultra 账户时与总数相同）
				if short, needed := manager.shortPartition(); needed {
					manager.noteWarmIdle(level, reason, fmt.Sprintf(
						"%s 预热等待 | Worker=%d/%d | 原因=%s",
						workerLogName(short), len(manager.warmAccountIDsIn(short)), manager.prewarmTargetFor(short), reason,
					))
				}
				if launched > 0 {
					manager.requests.log("service", "INFO", fmt.Sprintf(
						"WAA Worker 预热暂停 | Worker=%d/%d | 失败=%d | 耗时=%s | 稍后自动继续",
						manager.mainWarmCount(warm), manager.PrewarmTarget(), len(failures), time.Since(startedAt).Round(time.Millisecond),
					))
				}
				notify(nil)
				return
			}
			if classifyErr != nil {
				failures = append(failures, classifyErr)
			}
			if runtimeBusyErr != nil {
				failures = append(failures, runtimeBusyErr)
			}
			if len(failures) == 0 {
				failures = append(failures, aistudio.ErrNoEligibleAccount)
			}
			notify(fmt.Errorf("没有可预热的账户: %w", errors.Join(failures...)))
			return
		}
		// 等任意一个完成，或定时重新检查（并发数、常驻数可能在运行中被调整）
		timer := time.NewTimer(warmRecheckInterval)
		select {
		case <-ctx.Done():
		case result := <-results:
			handle(result)
		case <-timer.C:
		}
		timer.Stop()
	}
}

const (
	// warmRecheckInterval 为滑动窗口预热在等待结果时重新检查空闲槽位的间隔
	warmRecheckInterval = time.Second
	// warmResultBuffer 为预热结果通道容量
	warmResultBuffer = 64
	// warmBusyWaitLimit 为候选账户都在忙时本轮预热最多等待的时间
	warmBusyWaitLimit = 10 * time.Second
	// warmTaskGrace 为单个预热任务在初始化超时之外额外允许的时间
	warmTaskGrace = time.Minute
	// catalogApplyInterval 为启动阶段目录同步结果合并应用的最短间隔
	catalogApplyInterval = time.Second
)

type warmResult struct {
	accountID string
	err       error
}

func excludeAccountIDs(accountIDs []string, excluded map[string]struct{}) []string {
	result := make([]string, 0, len(accountIDs))
	for _, accountID := range accountIDs {
		if _, exists := excluded[accountID]; !exists {
			result = append(result, accountID)
		}
	}
	return result
}

func (manager *accountWorkerManager) waitPrewarm() {
	manager.fillMu.Lock()
	manager.fillMu.Unlock()
}

// Close 关闭全部账户 worker
func (manager *accountWorkerManager) Close() error {
	manager.mu.Lock()
	if manager.closed {
		manager.mu.Unlock()
		return nil
	}
	manager.closed = true
	manager.cancel()
	accounts := make([]*accountWorker, 0, len(manager.accounts))
	for _, account := range manager.accounts {
		accounts = append(accounts, account)
	}
	manager.mu.Unlock()
	// 后台关闭失败 Worker 的 context 随 lifecycle 取消：不再登记新的，等进行中的退出后再关闭全部 Worker，
	// Close 返回后不再有 goroutine 访问账户目录
	manager.closeWorkerResets()
	manager.waitPrewarm()
	// 补充池预热的启动随 lifecycle 取消，等它们退出（见 extra_pool.go 的 extraStart；没有补充池时立即返回）
	manager.extraLaunches.Wait()
	closeResults := make(chan error, len(accounts))
	var closes sync.WaitGroup
	for _, account := range accounts {
		closes.Add(1)
		go func(account *accountWorker) {
			defer closes.Done()
			account.startupMu.Lock()
			defer account.startupMu.Unlock()
			account.mu.Lock()
			defer account.mu.Unlock()
			if account.worker != nil || account.cleanupWorker != nil || account.runtimeLease != nil || account.cleanupLease != nil {
				closeResults <- manager.closeAccountWorker(account)
			}
		}(account)
	}
	closes.Wait()
	close(closeResults)
	manager.clearAllDrains()
	var closeErrors []error
	for closeErr := range closeResults {
		closeErrors = append(closeErrors, closeErr)
	}
	return errors.Join(closeErrors...)
}

func (manager *accountWorkerManager) closeAccountWorker(account *accountWorker) error {
	var closeErrors []error
	if account.worker != nil {
		if closeErr := account.worker.Close(); closeErr != nil {
			closeErrors = append(closeErrors, closeErr)
		} else {
			account.worker = nil
			account.generation.Add(1)
		}
	}
	return errors.Join(append(closeErrors, manager.closeCleanupLeftovers(account))...)
}

// closeCleanupLeftovers 只关闭之前清理失败留下的替换 Worker 与租约，不动当前主 Worker（调用方持有 account.mu）
func (manager *accountWorkerManager) closeCleanupLeftovers(account *accountWorker) error {
	var closeErrors []error
	if account.cleanupWorker != nil {
		if closeErr := account.cleanupWorker.Close(); closeErr != nil {
			closeErrors = append(closeErrors, closeErr)
		} else {
			account.cleanupWorker = nil
		}
	}
	if account.cleanupWorker == nil && account.cleanupLease != nil {
		if releaseErr := account.cleanupLease.Release(); releaseErr != nil {
			closeErrors = append(closeErrors, releaseErr)
		} else {
			account.cleanupLease = nil
		}
	}
	if account.worker == nil && account.cleanupWorker == nil && account.cleanupLease == nil && account.runtimeLease != nil {
		if releaseErr := account.runtimeLease.Release(); releaseErr != nil {
			closeErrors = append(closeErrors, releaseErr)
		} else {
			account.runtimeLease = nil
		}
	}
	if account.worker == nil && account.cleanupWorker == nil && account.runtimeLease == nil && account.cleanupLease == nil {
		account.warm.Store(false)
		// Worker 已关闭：排空随之结束（淘汰、清扫、回收、ResetAll、Close 等任何关闭路径），账号以后再启动 Worker 时照常接受请求
		manager.clearDrain(account.id)
		// 补充池标记随之去掉（释放、空闲回收、不可调度释放、失败恢复、删除等任何关闭路径）：此时账户已不占任何槽位，计数不变；
		// 账户正在启动、启动占位记在补充池时保留（见 clearExtraTagOnClose）。锁序 startupMu → 账户锁 → extraMu（叶子锁）。没有标记时什么也不做
		manager.clearExtraTagOnClose(account.id)
		manager.notifyScheduling()
	}
	return errors.Join(closeErrors...)
}

type accountHeaderProvider struct {
	mu          sync.RWMutex
	accounts    map[string]*accountHeaderState
	globalProxy string
	// closed 在 Close 后为 true：之后的 Add 与 Commit 不再登记（关闭期间目录监视仍可能加入新账户）
	closed bool
}

type accountHeaderState struct {
	mu      sync.Mutex
	headers http.Header
	// account 为账户对象，proxy 为建 client 时的出口：IP 池的绑定会随浏览器启停变化，需要发现公共头时按账户当前的
	// EffectiveProxy 取出口，与 proxy 不同就换新 client（见 clientFor）。account 为 nil 时一直用 client。
	// client、proxy、closed 由 clientMu 保护（mu 在发现公共头的网络请求期间一直持有，关闭出口不等它）
	account  *aistudio.Account
	clientMu sync.Mutex
	client   *http.Client
	proxy    string
	closed   bool
}

type accountHeaderUpdate struct {
	provider  *accountHeaderProvider
	accountID string
	state     *accountHeaderState
	pending   bool
}

// newAccountHeaderProvider 创建每账户固定出口的公开头提供器
func newAccountHeaderProvider(accounts []*aistudio.Account, globalProxy string) (*accountHeaderProvider, error) {
	provider := &accountHeaderProvider{
		accounts: make(map[string]*accountHeaderState, len(accounts)), globalProxy: globalProxy,
	}
	for _, account := range accounts {
		if account == nil {
			continue
		}
		if err := provider.Add(account); err != nil {
			provider.Close()
			return nil, err
		}
	}
	return provider, nil
}

// Add 注册新账户的固定出口
func (provider *accountHeaderProvider) Add(account *aistudio.Account) error {
	if account == nil {
		return fmt.Errorf("账户未初始化")
	}
	proxy := account.EffectiveProxy(provider.globalProxy)
	client, err := aistudio.NewProxyHTTPClient(proxy)
	if err != nil {
		return fmt.Errorf("创建账户 %s 的固定出口: %w", account.ID, err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.closed {
		client.CloseIdleConnections()
		return fmt.Errorf("账户固定出口已关闭")
	}
	if _, exists := provider.accounts[account.ID]; exists {
		client.CloseIdleConnections()
		return fmt.Errorf("账户固定出口已存在: %s", account.ID)
	}
	provider.accounts[account.ID] = &accountHeaderState{client: client, account: account, proxy: proxy}
	return nil
}

// prepareUpdate 创建待发布的账户固定出口
func (provider *accountHeaderProvider) prepareUpdate(
	account *aistudio.Account,
	config aistudio.AccountConfig,
) (*accountHeaderUpdate, error) {
	if account == nil {
		return nil, fmt.Errorf("账户未初始化")
	}
	provider.mu.RLock()
	current := provider.accounts[account.ID]
	provider.mu.RUnlock()
	if current == nil {
		return nil, fmt.Errorf("账户固定出口不存在: %s", account.ID)
	}
	proxy := strings.TrimSpace(config.Proxy)
	if proxy == "" {
		proxy = strings.TrimSpace(provider.globalProxy)
	}
	client, err := aistudio.NewProxyHTTPClient(proxy)
	if err != nil {
		return nil, fmt.Errorf("创建账户 %s 的固定出口: %w", account.ID, err)
	}
	return &accountHeaderUpdate{
		provider: provider, accountID: account.ID, pending: true,
		state: &accountHeaderState{client: client, account: account, proxy: proxy},
	}, nil
}

// Commit 发布已准备的账户固定出口
func (update *accountHeaderUpdate) Commit() {
	if update == nil || !update.pending {
		return
	}
	update.provider.mu.Lock()
	current := update.provider.accounts[update.accountID]
	// 准备之后账户已被删除或出口已关闭：不再发布，关闭新建的出口
	stale := update.provider.closed || current == nil
	if !stale {
		update.provider.accounts[update.accountID] = update.state
	}
	update.provider.mu.Unlock()
	update.pending = false
	if stale {
		update.state.closeIdle()
		return
	}
	current.closeIdle()
}

// Discard 关闭未发布的账户固定出口
func (update *accountHeaderUpdate) Discard() {
	if update == nil || !update.pending {
		return
	}
	update.pending = false
	update.state.closeIdle()
}

// Remove 删除账户的固定出口
func (provider *accountHeaderProvider) Remove(accountID string) error {
	provider.mu.Lock()
	account := provider.accounts[accountID]
	if account != nil {
		delete(provider.accounts, accountID)
	}
	provider.mu.Unlock()
	if account == nil {
		return fmt.Errorf("账户固定出口不存在: %s", accountID)
	}
	account.closeIdle()
	return nil
}

// Close 关闭全部账户固定出口
func (provider *accountHeaderProvider) Close() {
	provider.mu.Lock()
	accounts := provider.accounts
	provider.accounts = map[string]*accountHeaderState{}
	provider.closed = true
	provider.mu.Unlock()
	for _, account := range accounts {
		account.closeIdle()
	}
}

// Invalidate 清除账户公共头并让下一次请求重新发现
func (provider *accountHeaderProvider) Invalidate(accountID string) error {
	provider.mu.RLock()
	account := provider.accounts[accountID]
	provider.mu.RUnlock()
	if account == nil {
		return fmt.Errorf("账户固定出口不存在: %s", accountID)
	}
	account.mu.Lock()
	account.headers = nil
	account.mu.Unlock()
	return nil
}

// ProtocolHeaders 返回账户当前使用的公开协议头
func (provider *accountHeaderProvider) ProtocolHeaders(ctx context.Context, accountID string) (http.Header, error) {
	provider.mu.RLock()
	account := provider.accounts[accountID]
	provider.mu.RUnlock()
	if account == nil {
		return nil, fmt.Errorf("账户不存在: %s", accountID)
	}
	account.mu.Lock()
	defer account.mu.Unlock()
	if len(account.headers) == 0 {
		client, err := account.clientFor(provider.globalProxy)
		if err != nil {
			return nil, err
		}
		headers, err := aistudio.DiscoverPublicHeaders(ctx, client)
		if err != nil {
			return nil, err
		}
		account.headers = headers.Clone()
	}
	return account.headers.Clone(), nil
}

// clientFor 返回发现公共头用的 client：按账户当前的出口（账户代理 > IP 池绑定 > 默认代理），与建 client 时不同才新建，
// 并关闭旧 client 的空闲连接（进行中的请求不受影响）；出口已关闭时沿用原 client
func (state *accountHeaderState) clientFor(globalProxy string) (*http.Client, error) {
	state.clientMu.Lock()
	defer state.clientMu.Unlock()
	if state.account == nil || state.closed {
		return state.client, nil
	}
	proxy := state.account.EffectiveProxy(globalProxy)
	if proxy == state.proxy {
		return state.client, nil
	}
	client, err := aistudio.NewProxyHTTPClient(proxy)
	if err != nil {
		return nil, fmt.Errorf("创建账户 %s 的固定出口: %w", state.account.ID, err)
	}
	state.client.CloseIdleConnections()
	state.client, state.proxy = client, proxy
	return client, nil
}

// closeIdle 关闭出口的空闲连接，之后不再换 client
func (state *accountHeaderState) closeIdle() {
	state.clientMu.Lock()
	state.closed = true
	client := state.client
	state.clientMu.Unlock()
	client.CloseIdleConnections()
}

// trackedService 跟踪生成请求及其唯一账户租约
type trackedService struct {
	lifecycle context.Context
	service   aistudio.Service
	catalog   modelCatalogService
	pool      *aistudio.AccountPool
	requests  *requestRegistry
	workers   *accountWorkerManager
	forbidden *forbiddenTracker
	// rateLimits 判断号池级限流（号池内多个账号对同一模型连续裸限流、又没有成功时不升级冷却，见 rate_limit_guard.go）；为空时不判断
	rateLimits *rateLimitGuard
	// rateLimitLadder 为连续裸限流各档的冷却时长，为空时取默认四档（见 rateLimitSteps）；只给包内测试改小
	rateLimitLadder []time.Duration
	// permissionDenied 为 403 无权限账户的登记表（见 permission_denied.go），保存在账户目录，跨重启保留；为空时不登记
	permissionDenied *permissionDeniedRegistry
	// orgDisabled 为组织停用 AI Studio 的账户的登记表（见 org_disabled.go），保存在账户目录，跨重启保留；为空时只写账户池的标记
	orgDisabled *orgDisabledRegistry
	// authRequired 为需要登录记录的登记表（见 auth_required.go），保存在账户目录，跨重启保留；为空时（测试直接构造的服务）不记录、不挂保持
	authRequired *authRequiredRegistry
	// authRecordMu 串行化需要登录记录与账户池保持的成对修改（记录、清除、启动恢复），保持“启用账户有需要重新登录记录 ⇔ 挂着保持”
	authRecordMu sync.Mutex
	// authRestoreAt 为本代生成服务启动时按记录恢复的时刻（早于它的记录为重启前已判定），newRuntime 装配时写入、之后只读
	authRestoreAt time.Time
	// authReview 为后台浏览器复核器（见 auth_review.go）：需要登录记录到了复核时间时低速启动浏览器只判定登录；为空时（测试直接构造的服务）不复核
	authReview *authReview
	// reauthOnboard 为新账户自动处理队列：重新上传认证文件后验证通过的账户又返回 403 时改记那次的结果（见 accountOnboarder.noteForbidden）；
	// 为空时不记
	reauthOnboard atomic.Pointer[accountOnboarder]
	// buildPause 为 Build 通道生成的暂停状态（官网停用经 Build 代理的生成，见 build_pause.go），进程内、不持久化；
	// 经 buildPauses 读取（测试直接构造的实例在第一次使用时建立）
	buildPause     *buildPauseTracker
	buildPauseOnce sync.Once
	// overload 为模型过载（上游 503、协议错误码 14）的判定与刹车（见 overload_guard.go），进程内、不持久化；经 overloadGuard 读取
	// （测试直接构造的实例在第一次使用时建立）。零值设置即关闭（OVERLOAD_RETRY 与 OVERLOAD_PAUSE 都为 0），与旧版相同
	overload     *overloadGuard
	overloadOnce sync.Once
	// quotaProbe 为额度试探（冷启动学习期，QUOTA_PROBE_LIMIT，见 quota_probe.go），进程内、不持久化；经 quotaProbeGuard 读取
	// （测试直接构造的实例在第一次使用时建立）。上限为 0 即关闭，与旧版相同
	quotaProbe     *quotaProbeGuard
	quotaProbeOnce sync.Once
	// quotaWatch 为额度试探 P3 的运行日志、拦下计数与管理页推送（见 quota_probe_watch.go），接在 quotaProbe.onChange 上；
	// 测试直接构造的实例没有（经 quotaProbeGuard 建立的守卫不接观察方）
	quotaWatch *quotaProbeWatch
	// quota 学习各模型 Build 与 Playground 是否共用每日额度，结论跨重启保存
	quota *quotaSharing
	// tierRuleNotes 记下已写进运行日志的权益规则提示（见 tier_rules.go），同样的内容不重复写
	tierRuleNotes tierRuleMonitor
	// proPoolConfigured 为 PRO_POOL 写在 .env 或进程环境变量里（为假时开关只是默认开启，见 pro_pool.go 的升级提示）；
	// proPoolNotes 记下已写进运行日志的升级提示
	proPoolConfigured atomic.Bool
	proPoolNotes      proPoolNoticeMonitor
	// ignoreSeed 为真时丢弃客户端传入的 seed：客户端固定 seed 会让相同提示词得到几乎相同的回复
	ignoreSeed atomic.Bool
	// repeatNonce 为真时对重复提示词加入不可见随机后缀（见 duplicates.go）
	repeatNonce atomic.Bool
	// modelAccessPublishPending 为真时已有一次合并推送在等待；cooldownsPublishPending 为真时这次合并推送另带冷却列表（见 publishCooldowns）
	modelAccessPublishPending atomic.Bool
	cooldownsPublishPending   atomic.Bool
	// minOutputTokens 为最大输出 token 的下限（MIN_OUTPUT_TOKENS，可热更新）
	minOutputTokens atomic.Int64
	// longOutputEnabled 为模型名带 long- 前缀时是否自动续写（LONG_OUTPUT_ENABLED，可热更新）；longOutputMaxTokens 为 long-、full-
	// 请求的输出总上限（LONG_OUTPUT_MAX_TOKENS，可热更新；对所有模型固定按它，不随客户端给出的最大输出变），见 long_output.go
	longOutputEnabled   atomic.Bool
	longOutputMaxTokens atomic.Int64
	// antiTruncation 为抗截断的 7 项设置（ANTI_TRUNCATION_ENABLED、ANTI_TRUNCATION_MAX_ROUNDS、ANTI_TRUNCATION_NONSTREAM_FAILURE、
	// ANTI_TRUNCATION_BLOCK_RETRIES、ANTI_TRUNCATION_BLOCK_SWITCH、ANTI_TRUNCATION_TAIL_CHECK、FULL_OUTPUT_WRAP，可热更新），每个请求开始时取一份
	// （见 long_output.go 的 prepareAntiTruncation）；没有应用过配置时为 nil，按默认值
	antiTruncation atomic.Pointer[antiTruncationSettings]
	// autoBuiltinTools 为自动打开内置工具的方式（AUTO_BUILTIN_TOOLS：off、fallback、early，可热更新），每个请求开始时取一份（见 auto_tools.go 的
	// prepareAutoTools）；没有应用过配置时为 nil，按 off（与 antiTruncation 不同，docs/auto-tools.md 2.2）
	autoBuiltinTools atomic.Pointer[string]
	// omniImageBindingOff 为真时 OMNI_IMAGE_BINDING 关闭（可热更新）：Interaction 带图请求的 binding 只含文本，与 a574e64 相同；
	// 按“关闭”存，零值即默认开启，见 omni_image_binding.go
	omniImageBindingOff atomic.Bool
	// abnormalFinishError 为 ABNORMAL_FINISH_ERROR（默认关闭，可热更新）：重新生成用完仍异常结束且没有输出时按错误结束，见 abnormal_finish.go
	abnormalFinishError atomic.Bool
	// firstEventTimeout 为每次尝试等待首个上游事件的上限（FIRST_EVENT_TIMEOUT，0 为关闭，可热更新）
	firstEventTimeout atomic.Int64
	// downgradeGuard 为降级判定的生效设置（服务配置页修改后立即替换，见 downgrade_guard.go）
	downgradeGuard     atomic.Pointer[downgradeSettings]
	timeout            atomic.Int64
	state              atomic.Int32
	lifecycleMu        sync.Mutex
	transitionDone     chan struct{}
	transitionErr      error
	transitionTimedOut bool
	dataContext        context.Context
	dataCancel         context.CancelFunc
	modelsMu           sync.RWMutex
	models             []aistudio.Model
	modelSyncMu        sync.Mutex
	modelRefreshDone   <-chan struct{}
	modelChangeMu      sync.Mutex
	modelRevision      uint64
	modelApplied       uint64

	// streamPlaygroundModels 为流式请求优先走 Playground 的模型（STREAM_PLAYGROUND_MODELS，可热更新，见 stream_channel.go）
	streamPlaygroundModels atomic.Pointer[map[string]struct{}]
	// primaryModels 为两份主用模型列表与排队上限（普通号池 PRIMARY_MODELS / PRIMARY_QUEUE_WAIT 与 Ultra 号池
	// ULTRA_PRIMARY_MODELS / ULTRA_PRIMARY_QUEUE_WAIT，可热更新，见 primary_models.go）
	primaryModels atomic.Pointer[primaryModelSettings]
	// otherQueueWait 为不在主用列表里的模型的排队上限（OTHER_QUEUE_WAIT，纳秒，0 为关闭，可热更新，见 other_queue.go）；
	// 测试直接构造的服务为 0（关闭，与原先相同）
	otherQueueWait atomic.Int64
	// modelFallbacks 为额度用完改用其他模型的规则与范围（MODEL_FALLBACKS、MODEL_FALLBACK_SCOPE，可热更新，见 model_fallback.go）；
	// 为 nil 时不改用（测试直接构造的服务）
	modelFallbacks atomic.Pointer[modelFallbackSettings]
	// fallbackSignatures 为改用期间目标模型签发的思考签名（只存摘要，见 model_fallback.go）
	fallbackSignatures fallbackSignatureRegistry
	// queueProgress 为重复的排队进度日志全进程共用的限流（见 queue_progress.go）
	queueProgress queueProgressLimiter
	// unparsedQuotaDetails 为“额度 429 详情未识别”日志的去重状态（见 quota_detail_log.go）
	unparsedQuotaDetails unparsedQuotaDetailLog
	// resetWait 为不固定账号的请求等待同账号关闭失败 Worker 的上限，nil 时为 defaultWorkerResetWait（见 worker_reset.go，测试调整）
	resetWait atomic.Pointer[time.Duration]
	// maxDuration 为生成请求的总时长上限（见 generate_context.go），0 为默认（generateMaxDurationFor），只给包内测试调低
	maxDuration atomic.Int64
	// egress 为按出口的限流判定与限速（见 egress_guard.go）；只在 newRuntime 创建，测试构造的服务为 nil（判定关闭）
	egress *egressGuard
	// catalogSync 为模型目录的后台调度器（见 catalog_sync.go）；newTrackedService 创建（不带磁盘缓存），newRuntime 挂上缓存；
	// 测试直接构造的服务为 nil，syncAccountModels 退回直接同步
	catalogSync *catalogSyncer
	// quotaJitter 为普通号池第 2 次限流类换号前的等待，nil 时为默认 300–800ms 随机（见 quota_switch.go，只给包内测试改）
	quotaJitter func() time.Duration
	// egressQueueWait 为非主用模型按“出口限速”累计排队的上限，0 为默认 egressQueueWaitMax（只给包内测试改小）
	egressQueueWait time.Duration
	// waitPlaces 为工具续调与响应头已写出、还没有内容的请求过了截止时间继续排队的占位数（见 pool_wait.go），零值可用；waitJitter 为再来一轮之前的随机延后，
	// 参数为它的上限，nil 时在上限之内随机（只给包内测试改）
	waitPlaces poolWaitPlaces
	waitJitter func(spread time.Duration) time.Duration
	// authNotes 为“账号需要登录”日志的去重状态（同账号 1 分钟最多一条，见 worker_unschedulable.go），零值可用
	authNotes authRequiredNotes
	// driveInlineNotes 为“Drive 未授权，附件改为内联”日志的去重状态（同账号 10 分钟最多一条，见 drive_inline.go），零值可用
	driveInlineNotes driveInlineNotes
	// driveStates 为写盘的 Drive 授权状态记录（见 drive_state.go），只在 newRuntime 创建；测试构造的服务为 nil（方法都 nil 安全）
	driveStates *driveStateMemory
	// authMarks 为“账号需要登录”的最近计数（状态接口的 auth_required_10m），零值可用
	authMarks recentEvents
	// authRecheck 为登录复核器（疑似登录失效的复核与需要登录账户的定期复核，见 auth_recheck.go）；只在 newRuntime 创建并挂上账户池的 gate，
	// 测试构造的服务为 nil（401 照常直接标记）
	authRecheck *authRecheck
	// step 为生成服务正在进行的启动或停止步骤（见 service_step.go），没有时为 nil
	step atomic.Pointer[serviceStep]
	// statusPublisher 在步骤变化时推送状态快照，newRuntime 挂上；为 nil 时不推送（测试直接构造的服务）
	statusPublisher atomic.Pointer[func()]
}

type modelCatalogService interface {
	RefreshAccountModels(context.Context, string) ([]aistudio.Model, error)
	CachedModels() []aistudio.Model
}

// newTrackedService 创建带超时和生命周期的协议服务
func newTrackedService(
	lifecycle context.Context,
	service aistudio.Service,
	pool *aistudio.AccountPool,
	requests *requestRegistry,
	workers *accountWorkerManager,
	timeout time.Duration,
) *trackedService {
	catalog := service.(modelCatalogService)
	tracked := &trackedService{
		lifecycle: lifecycle, service: service, catalog: catalog, pool: pool, requests: requests, workers: workers,
		forbidden: newForbiddenTracker(), rateLimits: newRateLimitGuard(),
	}
	tracked.catalogSync = newCatalogSyncer(tracked)
	tracked.buildPause = newBuildPauseTracker(pool, requests)
	tracked.overload = newOverloadGuard(lifecycle, pool, requests)
	tracked.quotaProbe = newQuotaProbeGuard(workers.notifySchedulingIfAny)
	tracked.quotaWatch = newQuotaProbeWatch(requests, tracked.quotaProbe.clock, tracked.quotaProbe.params.learnWindow)
	tracked.quotaProbe.onChange = tracked.quotaWatch.observe
	// 冷却淘汰成功后立即补齐预热，不等 keepWarm 的下一个周期；是否在运行由 prewarmIfRunning 判断。
	// 替补只在生成服务运行时启动，排空超时按请求超时与总时长上限计算（见 worker_drain.go）
	if workers != nil {
		refill := tracked.prewarmIfRunning
		workers.afterRetire.Store(&refill)
		running := tracked.Running
		workers.serviceActive.Store(&running)
		// 认证续签器与 Worker 启动阶段确认需要登录时同样写需要登录记录与“账号需要登录”（见 worker_unschedulable.go）
		note := authRequiredHook(tracked.noteAuthRequired)
		workers.authRequired.Store(&note)
		// 新启动的浏览器已登录：计入同一出口成批判定，清除需要登录记录（见 auth_required.go）
		ready := tracked.noteWorkerBrowserReady
		workers.browserReady.Store(&ready)
	}
	// 目录同步的“疑似失效=”与状态接口的 auth_suspects 沿用原字段名，值为停放的疑似账户数
	tracked.catalogSync.parkedCount = tracked.parkedTotal
	// aistudio 内部识别出组织停用（目录同步、CountTokens、上传、视频等）与 Worker 启动时页面停在组织停用页（confirmOrgDisabled）
	// 都经这个回调进入组织停用状态（见 org_disabled.go）
	pool.SetOrgDisabledReporter(tracked.reportOrgDisabled)
	tracked.setRequestTimeout(timeout)
	return tracked
}

// setRequestTimeout 更新请求超时（REQUEST_TIMEOUT），同步给 Worker 管理器计算排空超时（总时长上限 + 30 秒）。
// 进行中的生成请求的三段期限在建立时已取值，只影响新请求
func (service *trackedService) setRequestTimeout(timeout time.Duration) {
	service.timeout.Store(int64(timeout))
	if service.workers != nil {
		service.workers.requestTimeout.Store(int64(timeout))
	}
}

type serviceStoppedError struct{}

var errServiceTransitioning = errors.New("生成服务正在切换状态")

const (
	serviceStopped int32 = iota
	serviceLaunching
	serviceRunning
	modelCatalogShutdownTimeout      = 2 * time.Second
	serviceTransitionShutdownTimeout = 12 * time.Second
)

func (*serviceStoppedError) Error() string {
	return "AIStudio2API 服务已停止"
}

func (*serviceStoppedError) HTTPStatus() int {
	return http.StatusServiceUnavailable
}

func (*serviceStoppedError) ErrorCode() string {
	return "service_stopped"
}

// Running 返回公开生成服务是否接受请求
func (service *trackedService) Running() bool {
	return service.state.Load() == serviceRunning
}

// State 返回生成服务生命周期状态
func (service *trackedService) State() string {
	switch service.state.Load() {
	case serviceLaunching:
		return "LAUNCHING"
	case serviceRunning:
		return "RUNNING"
	default:
		return "STOPPED"
	}
}

// Start 刷新模型并创建本次公开生成服务。只做必需的步骤（准备模型目录，没有目录缓存时等首个账户读取目录）就进入运行，
// 首轮预热在后台进行（见 warmAfterLaunch 与 first_warm.go）：预热失败只写 WARN、服务保持运行，不按启动失败处理
// （原先首个 Worker 就绪前一直停在 LAUNCHING、请求都按服务已停止返回，首批都失败时启动失败、ResetAll 后被监督器按 5–60 秒退避反复重启）。
// 目录准备失败、没有可用账户等真正的启动失败照旧按启动失败返回
func (service *trackedService) Start(ctx context.Context, launching func()) ([]aistudio.Model, bool, error) {
	service.lifecycleMu.Lock()
	if service.state.Load() == serviceRunning {
		service.lifecycleMu.Unlock()
		return service.modelSnapshot(), false, nil
	}
	if service.state.Load() == serviceLaunching || service.transitionDone != nil {
		service.lifecycleMu.Unlock()
		return service.modelSnapshot(), false, errServiceTransitioning
	}
	dataContext, dataCancel := context.WithCancel(service.lifecycle)
	transitionDone := make(chan struct{})
	service.dataContext = dataContext
	service.dataCancel = dataCancel
	service.transitionDone = transitionDone
	service.transitionErr = nil
	service.transitionTimedOut = false
	service.state.Store(serviceLaunching)
	service.storeStep(stepPrepareCatalog)
	service.lifecycleMu.Unlock()
	service.startDeferredWrites()
	stopCaller := context.AfterFunc(ctx, dataCancel)
	service.replaceModelSnapshot(service.catalog.CachedModels())
	if launching != nil {
		launching()
	}
	models := service.modelSnapshot()
	// 目录已在 newRuntime 从写盘缓存恢复：启动时只排缺失、不一致与过期的账户，由后台低速刷新，不再全量同步
	service.requests.log("service", "INFO", service.catalogSync.plan().startLine(len(models)))
	catalogReady, _, catalogDone := service.catalogSync.start(dataContext)
	// 登录复核与目录调度器同时开始：启动期间目录同步遇到的上游 401 同样先记疑似登录失效、复核后才标记（见 auth_recheck.go）
	go service.authRecheck.run(dataContext)
	// 过了保留期的本地资源绑定（Live 续接凭证、视频任务与结果文件）定期清理，见 resource_retention.go
	go service.reclaimResourceBindings(dataContext)
	service.lifecycleMu.Lock()
	if service.dataContext == dataContext {
		service.modelRefreshDone = catalogDone
	}
	service.lifecycleMu.Unlock()
	if len(models) == 0 {
		service.enterLaunchStep(stepWaitCatalog)
		select {
		case <-dataContext.Done():
			stopCaller()
			return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, dataContext.Err())
		case err := <-catalogReady:
			if err != nil {
				stopCaller()
				return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, err)
			}
		}
		models = service.modelSnapshot()
		if len(models) == 0 {
			stopCaller()
			return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, aistudio.ErrNoEligibleAccount)
		}
	}
	service.enterLaunchStep(stepStartPrewarm)
	service.requests.log("service", "INFO", fmt.Sprintf(
		"生成服务启动 | 2/2 | 后台预热 WAA Worker | 模型=%d | 目标=%d",
		len(models), service.workers.PrewarmTarget(),
	))
	if !stopCaller() {
		return nil, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, ctx.Err())
	}
	// 首轮预热在进入运行之前开始：各分区的首轮状态先置位，进入运行后到达的请求按分区等它的第一个 Worker（见 first_warm.go）
	warmStartedAt := time.Now()
	firstWarm := service.workers.startFirstPrewarm(dataContext)
	models, err := service.finishModelLaunch(dataContext, transitionDone)
	if err != nil {
		return models, false, service.finishLaunch(transitionDone, dataCancel, catalogDone, err)
	}
	service.publishStatus()
	// 进入运行后再开始补齐与出口判定：keepWarm 每个周期补齐常驻 Worker（首轮预热失败后的重试也由它进行，已在预热时直接返回）；
	// 出口判定器用自己的计时器，不放进 keepWarmPass：清扫死槽位会同步等浏览器关闭，会拖慢限速调整与安全阀计时
	go service.keepWarm(dataContext)
	// 后台浏览器复核（见 auth_review.go）：自己等满 10 分钟、各分区首轮预热都出了结果才开始第一轮；Start 不等它返回（同登录复核）
	go service.authReview.run(dataContext)
	go service.egress.run(dataContext)
	go service.warmAfterLaunch(dataContext, firstWarm, warmStartedAt)
	return models, true, nil
}

// warmAfterLaunch 在生成服务进入运行后等首轮预热 firstWarm 的结果：没有任何 Worker 就绪时写一行 WARN，服务保持运行，
// 之后由 keepWarm 每个周期补齐（失败的账户在 warmFailureBackoff 内不再自动预热）。上游在首轮目录同步完成前预热失败时
// 等同步完成再预热一次；这里 keepWarm 每 5 秒按最新目录补齐，不另起一轮。服务停止时直接结束
func (service *trackedService) warmAfterLaunch(dataContext context.Context, firstWarm <-chan error, startedAt time.Time) {
	warmErr := waitFirstWarm(dataContext, firstWarm)
	if warmErr == nil || dataContext.Err() != nil {
		return
	}
	// 错误按账户逐行合并（errors.Join），写成一行并限制长度：首批账户多时整段原因可能很长
	service.requests.log("service", "WARN", fmt.Sprintf(
		"WAA Worker 首轮预热失败 | 耗时=%s | 错误=%s | 稍后自动重试",
		time.Since(startedAt).Round(time.Millisecond), guardShorten(strings.Join(strings.Fields(warmErr.Error()), " "), firstWarmErrorLimit),
	))
}

// firstWarmErrorLimit 为“WAA Worker 首轮预热失败”一行里错误原因的字数上限
const firstWarmErrorLimit = 600

// waitFirstWarm 等一轮预热 firstWarm 给出第一个结果（有 Worker 就绪时为 nil）；ctx 结束时返回它的错误，
// 通道没有给出结果就关闭时按没有就绪账户处理
func waitFirstWarm(ctx context.Context, firstWarm <-chan error) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err, ok := <-firstWarm:
		if !ok {
			return fmt.Errorf("WAA 预热未返回就绪账户")
		}
		return err
	}
}

// finishModelLaunch 刷新启动期变化并原子启用生成服务
func (service *trackedService) finishModelLaunch(
	dataContext context.Context,
	transitionDone chan struct{},
) ([]aistudio.Model, error) {
	service.modelSyncMu.Lock()
	defer service.modelSyncMu.Unlock()
	for {
		modelRevision := service.currentModelRevision()
		models := service.catalog.CachedModels()
		service.replaceModelSnapshot(models)
		if len(models) == 0 {
			return models, aistudio.ErrNoEligibleAccount
		}
		service.modelChangeMu.Lock()
		if service.modelRevision != modelRevision {
			service.modelChangeMu.Unlock()
			continue
		}
		service.lifecycleMu.Lock()
		if service.transitionDone != transitionDone || service.state.Load() != serviceLaunching || dataContext.Err() != nil {
			launchErr := dataContext.Err()
			if launchErr == nil {
				launchErr = context.Canceled
			}
			service.lifecycleMu.Unlock()
			service.modelChangeMu.Unlock()
			return service.modelSnapshot(), launchErr
		}
		service.modelApplied = modelRevision
		service.state.Store(serviceRunning)
		service.storeStep("")
		service.transitionDone = nil
		close(transitionDone)
		service.lifecycleMu.Unlock()
		service.modelChangeMu.Unlock()
		return service.modelSnapshot(), nil
	}
}

func (service *trackedService) finishLaunch(
	transitionDone chan struct{},
	dataCancel context.CancelFunc,
	modelRefreshDone <-chan struct{},
	launchErr error,
) error {
	dataCancel()
	refreshErr := service.waitCatalogStop(modelRefreshDone)
	service.enterStopStep(stepCloseWorkers)
	service.workers.waitPrewarm()
	resetErr := service.workers.ResetAll()
	service.enterStopStep(stepFlushWrites)
	service.stopDeferredCookieWrites()
	service.lifecycleMu.Lock()
	if service.transitionDone == transitionDone {
		service.state.Store(serviceStopped)
	}
	service.lifecycleMu.Unlock()
	service.finishTransitionStep(transitionDone)
	service.lifecycleMu.Lock()
	if service.transitionDone == transitionDone {
		service.dataContext = nil
		service.dataCancel = nil
		service.modelRefreshDone = nil
		service.transitionErr = errors.Join(refreshErr, resetErr)
		service.transitionDone = nil
		close(transitionDone)
	}
	service.lifecycleMu.Unlock()
	return errors.Join(launchErr, refreshErr, resetErr)
}

// finishTransitionStep 在清理结束、transitionDone 关闭之前清除步骤并推送最后一份状态：之后才结束切换，
// 停止或重建后新一代生成服务的状态总在它之后推送，管理页不会被晚到的旧状态盖住
func (service *trackedService) finishTransitionStep(transitionDone chan struct{}) {
	service.lifecycleMu.Lock()
	current := service.transitionDone == transitionDone
	if current {
		service.storeStep("")
	}
	service.lifecycleMu.Unlock()
	if current {
		service.publishStatus()
	}
}

// waitCatalogStop 等模型目录同步停止（停止与启动失败的清理共用，最多 modelCatalogShutdownTimeout）：还没停时先进入停止步骤 wait_catalog_stop
func (service *trackedService) waitCatalogStop(modelRefreshDone <-chan struct{}) error {
	if unfinished(modelRefreshDone) {
		service.enterStopStep(stepWaitCatalogStop)
	}
	return waitServiceTransition(modelRefreshDone, modelCatalogShutdownTimeout, "模型目录刷新停止")
}

// unfinished 判断 done 是否属于一个还没结束的后台任务
func unfinished(done <-chan struct{}) bool {
	if done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

func waitServiceTransition(done <-chan struct{}, timeout time.Duration, operation string) error {
	if done == nil {
		return nil
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return fmt.Errorf("%s超时", operation)
	}
}

func (service *trackedService) markModelAccessVerifiedAsync(
	accountID string,
	accountLabel string,
	modelID string,
	accessGeneration uint64,
	checkedAt time.Time,
) {
	// 写入由账户池登记为后台写入，停止或测试清理账户目录前可用 pool.WaitBackground 等待结束；
	// 同时清零该通道的连续限流档位（见 rate_limit_guard.go），此前到第二档以上时写一行，排查时能看到档位从哪里回到第一档
	service.pool.MarkGenerationVerifiedAsync(accountID, modelID, accessGeneration, checkedAt, func(changed bool, clearedLevel int, err error) {
		if err != nil {
			service.requests.log(accountLabel, "ERROR", fmt.Sprintf(
				"模型资格保存失败 | 模型=%s | 错误=%s", modelID, strings.TrimSpace(err.Error()),
			))
			return
		}
		if clearedLevel >= 2 {
			service.requests.log(accountLabel, "INFO", fmt.Sprintf(
				"限流档位清零 | 范围=%s | 此前连续=第 %d 档", modelID, clearedLevel,
			))
		}
		if changed {
			service.publishModelAccess()
		}
	})
}

// Stop 停止公开生成服务并释放活动 worker
func (service *trackedService) Stop() (bool, error) {
	service.lifecycleMu.Lock()
	state := service.state.Load()
	if state == serviceStopped {
		done := service.transitionDone
		if done == nil && service.transitionTimedOut {
			cleanupErr := service.transitionErr
			service.transitionErr = nil
			service.transitionTimedOut = false
			service.lifecycleMu.Unlock()
			return false, cleanupErr
		}
		service.lifecycleMu.Unlock()
		transitionErr := waitServiceTransition(done, serviceTransitionShutdownTimeout, "生成服务切换停止")
		if done != nil {
			service.lifecycleMu.Lock()
			cleanupErr := service.transitionErr
			if transitionErr == nil {
				service.transitionErr = nil
				service.transitionTimedOut = false
			} else {
				service.transitionTimedOut = true
			}
			service.lifecycleMu.Unlock()
			return false, errors.Join(transitionErr, cleanupErr)
		}
		resetErr := service.workers.ResetAll()
		service.lifecycleMu.Lock()
		service.transitionErr = resetErr
		service.transitionTimedOut = false
		service.lifecycleMu.Unlock()
		return false, resetErr
	}
	dataCancel := service.dataCancel
	if state == serviceLaunching {
		done := service.transitionDone
		service.state.Store(serviceStopped)
		service.storeStep(stepCancelRequests)
		service.lifecycleMu.Unlock()
		service.publishStatus()
		dataCancel()
		transitionErr := waitServiceTransition(done, serviceTransitionShutdownTimeout, "生成服务启动停止")
		service.requests.cancelAll()
		service.lifecycleMu.Lock()
		cleanupErr := service.transitionErr
		if transitionErr == nil {
			service.transitionErr = nil
			service.transitionTimedOut = false
		} else {
			service.transitionTimedOut = true
		}
		service.lifecycleMu.Unlock()
		return true, errors.Join(transitionErr, cleanupErr)
	}
	transitionDone := make(chan struct{})
	service.transitionDone = transitionDone
	service.state.Store(serviceStopped)
	service.storeStep(stepCancelRequests)
	modelRefreshDone := service.modelRefreshDone
	service.lifecycleMu.Unlock()
	service.publishStatus()
	dataCancel()
	go service.finishStop(transitionDone, modelRefreshDone)
	transitionErr := waitServiceTransition(transitionDone, serviceTransitionShutdownTimeout, "生成服务停止")
	service.lifecycleMu.Lock()
	cleanupErr := service.transitionErr
	if transitionErr == nil {
		service.transitionErr = nil
		service.transitionTimedOut = false
	} else {
		service.transitionTimedOut = true
	}
	service.lifecycleMu.Unlock()
	return true, errors.Join(transitionErr, cleanupErr)
}

// startDeferredWrites 在生成服务启动时恢复推迟写盘：停止时改为直接写盘的轮换 Cookie 恢复暂存（见 aistudio/cookie_write.go），
// 只推进 CheckedAt 的模型资格成功恢复推迟写盘（见 aistudio/model_access_deferral.go）
func (service *trackedService) startDeferredWrites() {
	_ = service.pool.SetStorageDeferral(true)
	_ = service.pool.SetModelAccessDeferral(true)
}

// stopDeferredCookieWrites 在生成服务停止后（Worker 都已重置）把只有轮换 Cookie 变化、暂存未写盘的认证状态立即写出，之后直接写盘
// （见 aistudio/cookie_write.go）：停止再启动时新一代生成服务先建好、旧一代最后才关闭，新一代从磁盘载入认证文件，读到的是最新的 Cookie
func (service *trackedService) stopDeferredCookieWrites() {
	if err := service.pool.SetStorageDeferral(false); err != nil && service.requests != nil {
		service.requests.log("service", "WARN", "暂存的认证 Cookie 写盘失败 | 错误="+err.Error())
	}
	// 推迟写盘的模型资格成功时间同理（见 aistudio/model_access_deferral.go）：全部写出，之后每次成功立即写
	if err := service.pool.SetModelAccessDeferral(false); err != nil && service.requests != nil {
		service.requests.log("service", "WARN", "推迟的模型资格成功时间写盘失败 | 错误="+err.Error())
	}
}

// finishStop 完成运行态服务的后台清理
func (service *trackedService) finishStop(transitionDone chan struct{}, modelRefreshDone <-chan struct{}) {
	service.requests.cancelAll()
	refreshErr := service.waitCatalogStop(modelRefreshDone)
	service.lifecycleMu.Lock()
	if service.transitionDone == transitionDone {
		service.transitionErr = refreshErr
	}
	service.lifecycleMu.Unlock()
	service.enterStopStep(stepCloseWorkers)
	service.workers.waitPrewarm()
	resetErr := service.workers.ResetAll()
	service.enterStopStep(stepFlushWrites)
	service.stopDeferredCookieWrites()
	// 需要登录记录（平时 2 秒内合并写入）、403 无权限与组织停用的登记（平时 3 秒）：停止服务时立即写出。进程内重建时新一代在进程内共用
	// 同一份登记表；停止之后进程被强杀（停止服务后再退出、关闭超时）也不丢最后几秒的变化
	service.authRequired.flush()
	service.permissionDenied.flush()
	service.orgDisabled.flush()
	// 额度试探限频期间积压的状态行立即写出（停止期间没有 keepWarm 补写；与模型过载相同，见 quota_probe_watch.go）
	service.quotaWatch.flushAll()
	// 坏号记忆平时最多每 30 秒写一次：停止服务时立即写出。重建运行时（进程内重启、重建服务的配置保存）先停旧服务、再建新一代
	// （新一代此时读文件）、最后才关闭旧一代，原先旧一代在关闭时才写，新一代读到的是旧数据，随后又被新一代的第一次写盘整份覆盖
	if err := service.workers.badAccountMemory().save(); err != nil && service.requests != nil {
		service.requests.log("service", "WARN", "坏号记忆写入失败 | 错误="+err.Error())
	}
	// Drive 授权状态记录同理（平时有变化最多每 30 秒写一次）：停止服务时立即写出，新一代读到的是最新的记录
	if err := service.driveStates.save(); err != nil && service.requests != nil {
		service.requests.log("service", "WARN", "Drive 授权状态记录写入失败 | 错误="+err.Error())
	}
	// 今日发送数同理（平均调用开启时平时每 30 秒写一次，见 quota_usage_store.go）：停止服务时立即写出，新一代并回的是旧一代最后的计数
	if err := service.workers.saveQuotaUsage(); err != nil && service.requests != nil {
		service.requests.log("service", "WARN", "今日发送数写入失败 | 错误="+err.Error())
	}
	service.finishTransitionStep(transitionDone)
	service.lifecycleMu.Lock()
	if service.transitionDone == transitionDone {
		service.dataContext = nil
		service.dataCancel = nil
		service.modelRefreshDone = nil
		service.transitionErr = errors.Join(refreshErr, resetErr)
		service.transitionDone = nil
		close(transitionDone)
	}
	service.lifecycleMu.Unlock()
}

// PoolRuleVersion 返回账户池的号池规则版本（见 aistudio.AccountPool.PoolRuleVersion），没有账户池时为 0
func (service *trackedService) PoolRuleVersion() uint64 {
	if service == nil || service.pool == nil {
		return 0
	}
	return service.pool.PoolRuleVersion()
}

// Models 返回请求号池内启用账户具有模型资格的公开目录：/ultra 只列 Ultra 号池账户可用的模型。补充池开启且 EXTRA_POOL_DEFAULT_PAID 时，
// 默认地址另合并补充池的号池能服务的模型（按目录顺序，同 ID 合并可用通道，见 extra_select.go）；/pro、/ultra 与关闭时不变。
// 列表按权益静态计算，不看冷却与成员资格
func (service *trackedService) Models(ctx context.Context) ([]aistudio.Model, error) {
	snapshot := service.modelSnapshot()
	models := service.pool.EligibleModelsIn(aistudio.PoolScopeFromContext(ctx), snapshot)
	if service.extraDefaultPaidFor(ctx) {
		models = mergeEligibleModels(snapshot, models, service.pool.EligibleModelsIn(aistudio.PoolScopeExtra, snapshot))
	}
	return models, nil
}

// catalogModels 返回管理页使用的完整目录与各模型可用通道；BuildUnary 标出在 Build 通道只能一次性返回整段回复的模型
// （需要订阅权益），服务配置页据此提示哪些模型适合加入 STREAM_PLAYGROUND_MODELS
func (service *trackedService) catalogModels() []aistudio.Model {
	models := service.pool.CatalogModels(service.modelSnapshot())
	for index := range models {
		models[index].BuildUnary = aistudio.BuildUsesUnary(models[index])
	}
	return models
}

func (service *trackedService) modelSnapshot() []aistudio.Model {
	service.modelsMu.RLock()
	models := append([]aistudio.Model{}, service.models...)
	service.modelsMu.RUnlock()
	return models
}

// publishModelAccess 合并短时间内的多次账户与模型目录推送。每次推送都要在账户池锁内统计全部账户的状态并重算
// 模型目录（账户多时每次几百毫秒），重启后每个账号首次生成成功、新账户载入都会触发一次；诊断中这部分占了
// 约三成的账户池锁时间。现在 modelAccessPublishDelay 内的多次触发只推送一次，管理页最多晚几秒看到变化
func (service *trackedService) publishModelAccess() {
	if !service.modelAccessPublishPending.CompareAndSwap(false, true) {
		return
	}
	time.AfterFunc(modelAccessPublishDelay, func() {
		service.modelAccessPublishPending.Store(false)
		service.publishModelAccessNow()
	})
}

// publishCooldowns 在请求之外改了冷却（认证文件更新、验证通过清除 403 冷却等）后调用：冷却列表随账户列表的下一次合并推送一起推送
// （冷却列表平时只在请求结束后推送，管理页不重读它）
func (service *trackedService) publishCooldowns() {
	service.cooldownsPublishPending.Store(true)
	service.publishModelAccess()
}

// publishCooldownsNow 推送冷却列表（管理页上的手动操作使用：清除 403 记录、验证通过）：标记集中推送的冷却列表（见 admin_feed.go），
// 不等合并推送的 3 秒，由推送协程按节拍构建、有变化才推送；没有管理页连接时不构建
func (service *trackedService) publishCooldownsNow() {
	if service == nil || service.pool == nil || service.requests == nil || service.lifecycle != nil && service.lifecycle.Err() != nil {
		return
	}
	service.cooldownsPublishPending.Store(false)
	service.requests.noteAdminFeed(feedCooldowns)
}

// publishModelAccessNow 推送账户列表与模型目录（管理页上的手动操作与合并推送使用）；有待推送的冷却列表时一并推送。账户列表、
// 冷却列表与状态只标记集中推送（见 admin_feed.go），由推送协程构建，不在调用方的协程里整理全部账户；模型目录立即推送，
// 没有管理页连接时不整理
func (service *trackedService) publishModelAccessNow() {
	if service.lifecycle.Err() != nil {
		return
	}
	kinds := feedAccounts | feedStatus
	if service.cooldownsPublishPending.Swap(false) {
		kinds |= feedCooldowns
	}
	service.requests.noteAdminFeed(kinds)
	if service.requests.hasSubscribers() {
		service.requests.publish(api.AdminEvent{Type: "models", Data: map[string]any{"models": service.catalogModels()}})
	}
}

// refreshAccountModelCatalog 立即同步单个账户的目录（管理操作、导入与批量启用：不受后台同步的暂停与速率限制）
func (service *trackedService) refreshAccountModelCatalog(ctx context.Context, accountID string) ([]aistudio.Model, error) {
	models, _, err := service.refreshAccountModelCatalogWith(ctx, accountID, false)
	return models, err
}

// refreshAccountModelCatalogWith 为后台调度器与管理操作共用的单账户同步：background 为真时只在账户空闲时进行
// （TryRefreshAccountModels，账户忙时 busy 为真、不发请求），否则照旧取独占租约（RefreshAccountModels）。
// 结果交给调度器写缓存、排下次刷新或退避；没有调度器（测试直接构造的服务）时只写失败日志
func (service *trackedService) refreshAccountModelCatalogWith(
	ctx context.Context,
	accountID string,
	background bool,
) ([]aistudio.Model, bool, error) {
	requestCtx, cancel := service.lifecycleRequestContext(ctx)
	defer cancel()
	var models []aistudio.Model
	var busy bool
	var err error
	if refresher, ok := service.catalog.(catalogTryRefresher); background && ok {
		models, busy, err = refresher.TryRefreshAccountModels(requestCtx, accountID)
	} else {
		models, err = service.catalog.RefreshAccountModels(requestCtx, accountID)
	}
	if service.catalogSync == nil {
		if err != nil && ctx.Err() == nil {
			service.requests.log(accountID, "WARN", "模型目录同步失败 | 错误="+err.Error())
		}
		return models, busy, err
	}
	service.catalogSync.afterRefresh(ctx, accountID, models, busy, err, background)
	return models, busy, err
}

func (service *trackedService) applyCachedModelCatalog() {
	service.replaceModelSnapshot(service.catalog.CachedModels())
	service.lifecycleMu.Lock()
	state := service.state.Load()
	dataContext := service.dataContext
	running := state == serviceRunning && dataContext != nil && dataContext.Err() == nil
	service.lifecycleMu.Unlock()
	if running {
		service.workers.StartPrewarm(dataContext)
	}
}

// syncAccountModels 为管理操作立即同步单个账户的目录并合并应用（经调度器的 syncNow，结果写缓存、排下次刷新）；
// 没有调度器（测试直接构造的服务）时直接同步
func (service *trackedService) syncAccountModels(ctx context.Context, accountID string) ([]aistudio.Model, error) {
	var models []aistudio.Model
	var err error
	if service.catalogSync != nil {
		models, err = service.catalogSync.syncNow(ctx, accountID)
	} else {
		models, err = service.refreshAccountModelCatalog(ctx, accountID)
	}
	service.modelSyncMu.Lock()
	service.applyCachedModelCatalog()
	service.modelSyncMu.Unlock()
	return models, err
}

// removeAccountModelRetry 移除已删除或移出号池的账户的后台目录同步任务、登录复核的记录（疑似登录失效与定期复核）与坏号记录
// （需要登录记录由调用方另调 dropAuthRecord 删除）
func (service *trackedService) removeAccountModelRetry(accountID string) {
	service.catalogSync.forget(accountID)
	service.authRecheck.forget(accountID)
	service.workers.badAccountMemory().forget(accountID)
}

func (service *trackedService) replaceModelSnapshot(models []aistudio.Model) {
	service.modelsMu.Lock()
	service.models = append([]aistudio.Model(nil), models...)
	service.modelsMu.Unlock()
}

// changeModels 原子登记影响模型目录的账户变化
func (service *trackedService) changeModels(update func() error) error {
	service.modelChangeMu.Lock()
	defer service.modelChangeMu.Unlock()
	err := update()
	service.modelRevision++
	return err
}

// markModelsChanged 登记一次已经写入账户池的模型目录变化：批量启用逐个写入账户配置时不占用变化锁（写配置要同步到磁盘），
// 全部写完后统一登记一次，之后的 SyncModels 会重新合并
func (service *trackedService) markModelsChanged() {
	service.modelChangeMu.Lock()
	service.modelRevision++
	service.modelChangeMu.Unlock()
}

// SyncModels 合并刷新已登记的模型目录变化
func (service *trackedService) SyncModels(ctx context.Context) error {
	service.modelSyncMu.Lock()
	defer service.modelSyncMu.Unlock()
	return service.syncPendingModels(ctx)
}

// syncPendingModels 刷新当前生命周期内尚未提交的模型变化
func (service *trackedService) syncPendingModels(ctx context.Context) error {
	service.lifecycleMu.Lock()
	state := service.state.Load()
	if state == serviceLaunching {
		service.lifecycleMu.Unlock()
		return nil
	}
	if state != serviceRunning {
		service.lifecycleMu.Unlock()
		service.replaceModelSnapshot(service.catalog.CachedModels())
		service.applyModelRevision(service.currentModelRevision())
		return nil
	}
	dataContext := service.dataContext
	service.lifecycleMu.Unlock()
	for {
		modelRevision, modelApplied := service.modelRevisions()
		if modelApplied >= modelRevision {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := dataContext.Err(); err != nil {
			return err
		}
		service.replaceModelSnapshot(service.catalog.CachedModels())
		service.applyModelRevision(modelRevision)
	}
	service.lifecycleMu.Lock()
	running := service.state.Load() == serviceRunning && service.dataContext == dataContext
	service.lifecycleMu.Unlock()
	if running {
		service.workers.StartPrewarm(dataContext)
	}
	return nil
}

// currentModelRevision 返回最新模型变化代际
func (service *trackedService) currentModelRevision() uint64 {
	service.modelChangeMu.Lock()
	defer service.modelChangeMu.Unlock()
	return service.modelRevision
}

// modelRevisions 返回模型变化与已提交代际
func (service *trackedService) modelRevisions() (uint64, uint64) {
	service.modelChangeMu.Lock()
	defer service.modelChangeMu.Unlock()
	return service.modelRevision, service.modelApplied
}

// applyModelRevision 提交成功刷新的模型代际
func (service *trackedService) applyModelRevision(revision uint64) {
	service.modelChangeMu.Lock()
	if service.modelApplied < revision {
		service.modelApplied = revision
	}
	service.modelChangeMu.Unlock()
}

func (service *trackedService) observedDataRequestContext(
	ctx context.Context,
	model string,
) (context.Context, context.CancelFunc, error) {
	api.SetAccessLogTarget(ctx, model, "")
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	if err != nil {
		api.SetAccessLogError(ctx, err)
		return nil, nil, err
	}
	// 不固定账户的数据请求（CountTokens 等）最多换 dataAttemptCeiling-1 个账号（见 quota_switch.go），固定账户的照旧只用这一个
	requestCtx = aistudio.WithAttemptCeiling(requestCtx, dataAttemptCeiling)
	observed := aistudio.ContextWithAccountSelectionObserver(requestCtx, func(account *aistudio.Account) {
		api.SetAccessLogTarget(requestCtx, model, account.Config.Label)
	})
	return observed, cancel, nil
}

// CountTokens 返回上游权威输入 token 数。默认地址上只能由补充池服务的付费模型（见 extraOnlyModel）借用补充池：只在可借出的补充池 Worker（L）
// 里选号，不为它冷启动，L 为空时按 503 返回；主号池自己能服务的模型不借用（count_tokens 有独立的冷却键，几乎不受主号池繁忙影响）
func (service *trackedService) CountTokens(ctx context.Context, request aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	request.Model = service.canonicalModelFor(ctx, request.Model)
	requestCtx, cancel, err := service.observedDataRequestContext(ctx, request.Model)
	if err != nil {
		return aistudio.TokenCount{}, err
	}
	defer cancel()
	borrowing := service.extraOnlyModel(ctx, request.Model)
	// leased 为这次借用取得了租约（选号观察回调，在 L 里选中账户时调用）：没有取得租约就失败时（L 里没有能服务的账户、等不到等）
	// 访问日志不标补充池，与 L 为空时相同；原先选号之前就标上，没有任何补充池 Worker 服务过的 503 也显示为由补充池服务
	var leased atomic.Bool
	if borrowing {
		lendable := service.workers.extraLendableIDs()
		if len(lendable) == 0 {
			err := aistudio.NewExtraUnavailableError(request.Model, time.Now())
			api.SetAccessLogError(requestCtx, err)
			return aistudio.TokenCount{}, err
		}
		logCtx := requestCtx
		requestCtx = aistudio.ContextWithAccountSelectionObserver(requestCtx, func(account *aistudio.Account) {
			leased.Store(true)
			api.SetAccessLogTarget(logCtx, request.Model, account.Config.Label)
		})
		requestCtx = withExtraStart(aistudio.WithSelectionOverride(requestCtx, aistudio.PoolScopeExtra, lendable), extraStartOptions{stay: true})
		api.SetAccessLogExtra(requestCtx, true)
	}
	count, requestErr := service.service.CountTokens(requestCtx, request)
	if borrowing && requestErr != nil && !leased.Load() {
		api.SetAccessLogExtra(requestCtx, false)
	}
	if borrowing && aistudio.NoCandidateFailure(requestErr) {
		// 可借出的补充池 Worker 里没有能服务这个模型的账户（例如只有 Free 成员，跑不了付费模型）：模型在默认地址的列表里，
		// 与 L 为空时一样按 503 返回，不按没有候选的 404
		requestErr = aistudio.NewExtraUnavailableError(request.Model, time.Now())
	}
	requestErr = endedRequestError(requestCtx, requestErr)
	api.SetAccessLogError(requestCtx, requestErr)
	return count, requestErr
}

// GenerateVideo 创建一个 Veo 长任务
func (service *trackedService) GenerateVideo(ctx context.Context, request aistudio.VideoRequest) (aistudio.VideoOperation, error) {
	api.SetAccessLogTarget(ctx, request.Model, "")
	request.Model = service.pool.CanonicalModelIDIn(aistudio.PoolScopeFromContext(ctx), request.Model)
	requestCtx, cancel, err := service.dataRequestContext(ctx)
	if err != nil {
		api.SetAccessLogError(ctx, err)
		return aistudio.VideoOperation{}, err
	}
	defer cancel()
	// 不固定账户的 Veo 请求最多换 dataAttemptCeiling-1 个账号（见 quota_switch.go）
	requestCtx = aistudio.WithAttemptCeiling(requestCtx, dataAttemptCeiling)
	workerGenerations := make(map[string]uint64)
	recoveredWorkers := make(map[string]struct{})
	selectedAccountID := ""
	selectedAccountLabel := ""
	selectedAccessGeneration := uint64(0)
	requestCtx = aistudio.ContextWithAccountSelectionObserver(requestCtx, func(account *aistudio.Account) {
		workerGenerations[account.ID] = service.workers.WorkerGeneration(account.ID)
		selectedAccountID = account.ID
		selectedAccountLabel = account.Config.Label
		selectedAccessGeneration = service.pool.ModelAccessGeneration(account.ID)
		api.SetAccessLogTarget(requestCtx, request.Model, account.Config.Label)
	})
	request.RecoverWAARuntime = func(recoveryCtx context.Context, accountID string, cause error) (bool, error) {
		workerFailed := service.workers.WorkerFailed(accountID)
		workerReplaced := errors.Is(cause, errAccountWorkerReplaced)
		recoverCurrentGeneration := needsWAARuntimeRecovery(cause, false, workerFailed, workerReplaced)
		if recoveryCtx.Err() != nil || !recoverCurrentGeneration {
			return false, nil
		}
		waaRuntimeFailed := aistudio.DefinitiveWAARuntimeFailure(cause)
		expectedGeneration := workerGenerations[accountID]
		// 一直等关闭完成后在原账号重放（受 REQUEST_TIMEOUT 限制），不按 dataResetSwitchWait 只等一小会儿：aistudio 层的视频循环
		// 只对 401/403/429/5xx 换号，协议 Code 5（404）与 Worker 浏览器失败都不换号，等不到返回未恢复时请求直接失败（Code 5 对外 502）
		recovered, _, _, recoveryErr := service.recoverWorkerOnce(
			recoveryCtx, nil, accountID, expectedGeneration, recoveredWorkers,
			recoverCurrentGeneration, workerFailed || waaRuntimeFailed, workerResetWaitUnbounded,
		)
		return recovered, recoveryErr
	}
	video, ok := service.service.(aistudio.VideoService)
	if !ok {
		return aistudio.VideoOperation{}, fmt.Errorf("video service 不可用")
	}
	// 不固定账户（没有指定账户、首帧不是已上传文件）的 Veo：出口限流期间只在热 Worker 与未受限出口的备用账户里选号，有别的可用候选时
	// 不选停放的疑似账户（见 videoCandidates）
	if strings.TrimSpace(request.AccountID) == "" && (request.StartImage == nil || request.StartImage.File == nil) {
		request.AllowedAccountIDs = service.videoCandidates(requestCtx, request.Model)
	}
	operation, requestErr := video.GenerateVideo(requestCtx, request)
	requestErr = endedRequestError(requestCtx, requestErr)
	if requestErr == nil && selectedAccountID != "" {
		service.markModelAccessVerifiedAsync(
			selectedAccountID, selectedAccountLabel,
			strings.TrimPrefix(strings.TrimSpace(request.Model), "models/"),
			selectedAccessGeneration, operation.ModelAccessCheckedAt(),
		)
	}
	api.SetAccessLogError(requestCtx, requestErr)
	return operation, requestErr
}

func needsWAARuntimeRecovery(cause error, generationChanged bool, workerFailed bool, workerReplaced bool) bool {
	return generationChanged || workerFailed || workerReplaced ||
		aistudio.DefinitiveWAARuntimeFailure(cause)
}

// recoverWorkerOnce 对指定账户的失败 Worker 版本执行至多一次恢复。
// lease 为调用方仍持有的失败租约（已释放时为 nil），返回前一定已经释放：要关闭这个 Worker 版本时原子地转成独占等待交给后台关闭
// （见 scheduleWorkerReset），其余情况照常释放，释放的错误作为 err 返回。关闭在后台进行，同一版本只关闭一次，请求取消后照常继续；
// wait 为本次最多等多久（0 为不等待，workerResetWaitUnbounded 为一直等），有上限表示调用方可以换号。
// 等不到、后台放弃，或关闭出错而调用方可以换号时返回 deferred：本次不在原账号重放（账号同样记为已恢复），
// 调用方换号找不到可用账号时可以等它结束后回到原账号重放
func (service *trackedService) recoverWorkerOnce(
	ctx context.Context,
	lease *aistudio.AccountLease,
	accountID string,
	expectedGeneration uint64,
	recoveredWorkers map[string]struct{},
	currentGenerationEligible bool,
	resetCurrentGeneration bool,
	wait time.Duration,
) (recovered bool, currentGeneration bool, deferred *workerReset, err error) {
	if _, recovered := recoveredWorkers[accountID]; recovered {
		return false, false, nil, lease.Release()
	}
	if service.workers.WorkerGeneration(accountID) != expectedGeneration {
		recoveredWorkers[accountID] = struct{}{}
		return true, false, nil, lease.Release()
	}
	if !currentGenerationEligible {
		return false, false, nil, lease.Release()
	}
	if resetCurrentGeneration {
		pending, releaseErr := service.workers.scheduleWorkerReset(accountID, expectedGeneration, lease, workerResetRequest)
		if releaseErr != nil {
			return false, false, nil, releaseErr
		}
		finished, waitErr := pending.wait(ctx, wait)
		if waitErr != nil {
			return false, false, nil, waitErr
		}
		switch {
		case !finished || pending.expired:
			recoveredWorkers[accountID] = struct{}{}
			return false, false, pending, nil
		case pending.err != nil && wait >= 0:
			// 调用方还能换号：关闭出错（多半是浏览器关不掉）时同样换号，不按这个错误结束请求；错误已由后台写入日志
			recoveredWorkers[accountID] = struct{}{}
			return false, false, pending, nil
		case pending.err != nil:
			return false, false, nil, pending.err
		}
	}
	recoveredWorkers[accountID] = struct{}{}
	return true, true, nil, nil
}

// GetGenerateVideoOperation 读取 Veo 长任务状态
func (service *trackedService) GetGenerateVideoOperation(ctx context.Context, operationID string) (aistudio.VideoOperation, error) {
	requestCtx, cancel, err := service.observedDataRequestContext(ctx, "")
	if err != nil {
		return aistudio.VideoOperation{}, err
	}
	defer cancel()
	video, ok := service.service.(aistudio.VideoService)
	if !ok {
		return aistudio.VideoOperation{}, fmt.Errorf("video service 不可用")
	}
	operation, requestErr := video.GetGenerateVideoOperation(requestCtx, operationID)
	requestErr = endedRequestError(requestCtx, requestErr)
	api.SetAccessLogError(requestCtx, requestErr)
	return operation, requestErr
}

// DownloadFile 下载生成任务绑定的 Drive 文件
func (service *trackedService) DownloadFile(ctx context.Context, fileID string) (aistudio.MediaStream, error) {
	requestCtx, cancel, err := service.observedDataRequestContext(ctx, "")
	if err != nil {
		return aistudio.MediaStream{}, err
	}
	video, ok := service.service.(aistudio.VideoService)
	if !ok {
		cancel()
		return aistudio.MediaStream{}, fmt.Errorf("video service 不可用")
	}
	media, requestErr := video.DownloadFile(requestCtx, fileID)
	requestErr = endedRequestError(requestCtx, requestErr)
	api.SetAccessLogError(requestCtx, requestErr)
	if requestErr != nil {
		cancel()
		return aistudio.MediaStream{}, requestErr
	}
	media.Body = &trackedMediaReadCloser{body: media.Body, ctx: requestCtx, cancel: cancel}
	return media, requestErr
}

type trackedMediaReadCloser struct {
	body io.ReadCloser
	// ctx 为下载请求的上下文：读取中途生成服务停止或重启时，读错误按 serviceStoppedError 返回（见 service_stopped.go）
	ctx    context.Context
	cancel context.CancelFunc
	once   sync.Once
	err    error
}

func (closer *trackedMediaReadCloser) Read(target []byte) (int, error) {
	read, err := closer.body.Read(target)
	if err != nil && err != io.EOF {
		err = endedRequestError(closer.ctx, err)
	}
	return read, err
}

func (closer *trackedMediaReadCloser) Close() error {
	closer.once.Do(func() {
		closer.err = closer.body.Close()
		closer.cancel()
	})
	return closer.err
}

// acquireWarmLease 按选择条件取得账号租约：没有立即可用的账号时排进调度等待队列，等账号空闲、Worker 启动或冷却结束
func (service *trackedService) acquireWarmLease(ctx context.Context, selection aistudio.AccountSelection) (*aistudio.AccountLease, error) {
	return service.acquireLease(ctx, selection, false, nil)
}

// acquireWarmLeaseNow 与 acquireWarmLease 相同，但不等待：只接受现在就能取得的租约，包括空闲的热 Worker 账号，以及所在分区有空槽、
// 冷启动名额空闲时现场冷启动的备用账号；不排进调度等待队列，不等账号空闲、Worker 启动或替换、冷却结束。
// 没有立即可用的账号时返回 *noImmediateLeaseError；没有账号支持、全部冷却超过排队上限、启动失败等错误与 acquireWarmLease 相同。
// failures 不为 nil 时记下现场启动失败的账号，调用方随后改用其他条件选号时交给 acquireLease，不再启动这些账号
func (service *trackedService) acquireWarmLeaseNow(
	ctx context.Context, selection aistudio.AccountSelection, failures *workerStartupFailures,
) (*aistudio.AccountLease, error) {
	return service.acquireLease(ctx, selection, true, failures)
}

// workerStartupFailures 记录选号中现场启动 Worker 失败的账号与最后一次失败原因：这些账号不再作为候选，候选用尽时按启动失败原因返回。
// 默认每次选号各用一份；流式优先 Playground 的不等待选号与随后不限通道的选号共用一份，同一次尝试里不会把启动失败的账号再启动一次
type workerStartupFailures struct {
	accounts map[string]struct{}
	last     error
}

func newWorkerStartupFailures() *workerStartupFailures {
	return &workerStartupFailures{accounts: make(map[string]struct{})}
}

// noImmediateLeaseError 表示不等待的选号（acquireWarmLeaseNow）没有立即可用的账号；reason 说明原因（账号忙碌、Worker 容量已满等）
type noImmediateLeaseError struct {
	reason string
}

func (err *noImmediateLeaseError) Error() string {
	return "没有立即可用的账号：" + err.reason
}

// acquireLease 为 acquireWarmLease 与 acquireWarmLeaseNow 的实现；immediate 为真时每个需要等待的地方都改为返回 *noImmediateLeaseError，
// 从不加入调度等待队列，取得的租约在启动 Worker 失败时照常释放。failures 为 nil 时只记在本次选号内
func (service *trackedService) acquireLease(
	ctx context.Context, selection aistudio.AccountSelection, immediate bool, failures *workerStartupFailures,
) (granted *aistudio.AccountLease, _ error) {
	// 号池写进选择条件：分类、选号、等待队列与没有账户时的错误都只看请求的号池
	selection = aistudio.ScopedSelection(ctx, selection)
	fixedAccount := strings.TrimSpace(selection.AccountID) != "" || strings.TrimSpace(selection.ResourceID) != ""
	if failures == nil {
		failures = newWorkerStartupFailures()
	}
	failedWorkers := failures.accounts
	// pressureKey 为新问题让路时比较的键（见 dispatchPressureKey）
	pressureKey := dispatchPressureKey(selection)
	// 生成请求的选号带排队预算（主用模型见 primary_models.go，其他模型的 OTHER_QUEUE_WAIT 见 other_queue.go）：容量原因的等待
	// 累计超过上限时 wait 返回 CapacityBusyError，没有预算时不限时
	budget := leaseWaitBudgetFromContext(ctx)
	// pw 为首个事件之前的等待状态（优先、分界线与占位，见 pool_wait.go），不套用的选号为 nil
	pw := budget.poolWait()
	// 候选全部冷却时的排队累计（生成请求整个请求共用一份，见 cooling_wait.go）；没有时只按这次选号累计
	cooled := coolingWaitFromContext(ctx)
	if cooled == nil {
		cooled = &coolingWait{}
	}
	// 主用模型的生成选号在出口令牌桶受限时优先取得令牌（只影响出口准入，见 aistudio/egress_rate.go）；其他模型带的排队预算不算
	selection.EgressPriority = budget.primaryModel()
	// 出口限流（见 egress_guard.go）：egressKey 为本轮复查时受限的出口（等待原因是出口限速或驻留额度用完时归属它），egressBucketWait 为
	// 候选里有因出口令牌桶已满按忙碌分组的；egressLeave 为进入“出口限速”排队的离开函数（原因变化或选号结束时调用）。
	// 非主用模型按出口排队的时间整个请求累计（egressWaitBudgetFrom，没有时只按本次选号累计），超过上限按 429 返回
	// 只有 /ultra 的选号用出口的 Ultra 通道（Pro 分区与普通分区同用普通通道，见 aistudio.LaneOf）
	ultraLane := aistudio.LaneOf(selection.Pool) == aistudio.EgressLaneUltra
	egressKey, egressBucketWait := "", false
	var egressLeave func()
	leaveEgressWait := func() {
		if egressLeave != nil {
			egressLeave()
			egressLeave = nil
		}
	}
	defer func() { leaveEgressWait() }()
	egressBudget := egressWaitBudgetFrom(ctx)
	var egressWaitedHere time.Duration
	// coveragePausedAt 为本次选号的补覆盖被冷启动闸门暂停的时刻：之后几秒内不再尝试，等待原因写驻留账号该模型额度已用完
	var coveragePausedAt time.Time
	// warmOnly：Ultra 主用模型每次额度失败后紧接着的那次选号只用已启动的 Worker（见 withoutColdStartAfterQuota）：不回收、不替换、不现场冷启动，
	// 也不排队等后台扩容；热 Worker 都忙时照常排队（受排队预算限制，其中有每分钟请求已满的另发起一次后台扩容、不等它），
	// 没有热候选、只剩备用账号时发起一次后台扩容后立即返回（本次选号已发起、还没结束的扩容时不再发起）
	warmOnly, warmUntilPlace := coldStartBlocked(ctx)
	// 生成请求的选号带排队进度（见 queue_progress.go）：排队满宽限后写明原因，请求在排队中结束时错误带上最后的原因；没有时不写
	progress := leaseWaitProgressFromContext(ctx)
	// probe 为这次生成运行的额度试探状态（见下面的 gated），wait 里登记被拒的一轮的等待
	probe := quotaProbeRunFrom(ctx)
	// waiter 为这次选号在等待队列里的等待者，yielded 为现场冷启动之前让出队列、还没有重新排队的那个（见 yieldQueue）
	var waiter, yielded *dispatchWaiter
	// 选号结束时把这次排队的时间计入已等待：之后上游处理与退避的时间不算排队（见 queue_progress.go）。取得租约的返回点有好几个（死槽位、空闲优先、
	// 现场冷启动、补充池），给了哪一类请求都在这里统一计数（见 dispatchGroup.run）
	defer func() {
		progress.acquireEnded(time.Now())
		service.workers.dispatch.leaveWith(cmp.Or(waiter, yielded), granted != nil)
	}()
	// snapshot 为本轮复查的候选计数，detail 只在真正写排队进度时调用（含同条件队列位置，队列内逐个查找）
	var snapshot queueSnapshot
	detail := func(now time.Time) string {
		text := " | 模型=" + selection.ModelID
		if position, total := service.workers.dispatch.position(waiter); position > 0 {
			text += fmt.Sprintf(" | 同条件队列=%d/%d", position, total)
		}
		if snapshot.egressLimited > 0 {
			// 出口限速与下一个令牌只在真正写进度时取（要读账户池的出口计数）
			snapshot.egressLimit, snapshot.egressNext = service.egressQueueState(egressKey, ultraLane)
		}
		return text + snapshot.text(now)
	}
	wait := func(delay time.Duration, reason string) error {
		if immediate {
			return &noImmediateLeaseError{reason: reason}
		}
		dispatch := service.workers.dispatch
		joined := waiter == nil
		if joined {
			waiter = dispatch.joinClass(dispatchKey(selection), pw.group(), dispatchOrderFromContext(ctx), pw.protected(), len(selection.ExcludedAccountIDs) > 0)
			yielded = nil
		} else {
			dispatch.refresh(waiter, pw.protected())
		}
		// 持有占位的受保护请求在等时，组里同条件的新问题让路（见 dispatch.go 的 pressured）；这次选号里有账号现场启动失败、不再用它的同样算
		// （多半是中途出过错的续调），之后按带排除账号处理：它用不上的账号空出时的唤醒接着交给同键的新问题（见 dispatch.go 的 place）
		dispatch.place(waiter, pw.holding(), pressureKey, len(failedWorkers) > 0)
		switch {
		case joined:
		case dispatch.mixed(waiter):
			// 工具续调（或响应头已写出的请求）与新问题都在等：一次变化只唤醒了组里的一个，用不上时不论带不带排除账号都交给下一个（见 dispatch.go）。
			// 只交调度系统的唤醒：额度试探唤醒登记的等待者与每秒复查不沿队列传（与下面 probe.forwards 的规则相同）
			dispatch.passOnDispatched(waiter)
		case len(selection.ExcludedAccountIDs) > 0 && probe.forwards(waiter):
			// 排除列表不进队列键，换号重试的请求与同模型的请求同队：复查后仍要等待时把唤醒交给下一个请求，
			// 不让排除了刚空出槽位的账户的队首挡住后面能用它的请求。
			// 额度试探：本轮键在学习期或刹车中时只交调度系统的唤醒（账号、Worker 或排队的变化，见 quotaProbeRun.forwards），不论本轮是否被拒：
			// 空出的账号照常传到第一个用得上的请求；额度试探唤醒登记的等待者（空出名额的接力、状态变化时唤醒登记的）与每秒复查不沿队列传，
			// 否则每次空出名额都会唤醒一串同一个键、多半同样被拒的请求，其中刚放开名额的选号再领、再放开
			dispatch.passOn(waiter)
		}
		// 额度试探：交来、本轮没有用上的空出名额交给下一个登记的；本轮被拒（试探进行中、暂停中，或后台扩容的名额被占着）时登记这次等待，
		// 这个键空出名额时按到达先后唤醒、状态变化时唤醒（见 quotaProbeRun.park）
		probe.park(waiter)
		// 只有因出口令牌桶已满的排队算“出口限速”排队（判定器据此判断限速是否起作用、状态里的排队数）
		if reason == waitReasonEgress && egressBucketWait {
			if egressLeave == nil {
				egressLeave = service.egress.enterEgressWait(egressKey)
			}
		} else {
			leaveEgressWait()
		}
		if reason != waitReasonEgress && reason != waitReasonResidentExhausted {
			return service.waitQueued(ctx, progress, budget, waiter.wake, delay, reason, detail)
		}
		if budget.primaryModel() {
			// 主用模型：出口限速的等待照常计入排队预算（PRIMARY_QUEUE_WAIT），超限时建议重试时间按出口的排队长度估计
			err := service.waitQueued(ctx, progress, budget, waiter.wake, delay, reason, detail)
			var busy *aistudio.CapacityBusyError
			if errors.As(err, &busy) {
				now := time.Now()
				if verdict := service.egress.verdict(egressKey, ultraLane, now); reason == waitReasonEgress && !verdict.RetryAt.IsZero() {
					busy.Until = verdict.RetryAt
				}
				service.noteLocalReject(poolWaitFrom(ctx), egressKey, now)
			}
			return err
		}
		// 非主用模型：原先没有排队预算、一直排到首事件前期限（线上“超时 504（排队中）”）；按出口排队整个请求累计不超过 egressQueueWaitFor。
		// 带其他模型的排队预算（OTHER_QUEUE_WAIT）时出口排队不计入它（两个上限各管各的，见 creditEgress）；工具续调不按这个上限结束，与主用模型
		// 一样排到分界线，那时取到占位才接着排（见 poolWait.egressLeft）
		limit := service.egressQueueWaitFor()
		waited := egressBudget.total() + egressWaitedHere
		if left := pw.egressLeft(limit-waited, reason); left > 0 {
			startedAt := time.Now()
			err := service.waitQueued(ctx, progress, nil, waiter.wake, min(delay, left), reason, detail)
			elapsed := time.Since(startedAt)
			budget.creditEgress(elapsed)
			if egressBudget != nil {
				waited = egressBudget.add(elapsed)
			} else {
				egressWaitedHere += elapsed
				waited = egressWaitedHere
			}
			if err != nil || waited < limit || pw.outlasts() {
				return err
			}
		}
		if pw.rebound() {
			// 工具续调多半不是按这个上限结束的：上限写实际排的时长
			limit = waited.Round(time.Second)
		}
		return service.egressQueueExceeded(ctx, selection, reason, egressKey, ultraLane, waited, limit, pw.busyDetail())
	}
	// 带排除列表的请求现场冷启动（及随后等容量）期间不看调度信号：开始前离开等待队列并把这次唤醒交给下一个请求，
	// 否则号池变化只唤醒仍在队首的它，后面能用被它排除的账户的请求只能等兜底复查；之后还要等待时按到达序号重新排队。
	// 不带排除列表的留在队列里，在组里标记为不听唤醒：两类请求都在等时一次变化只唤醒组里的一个，不能落在它身上（见 dispatchQueue.stepAside）
	yieldQueue := func() {
		if waiter == nil {
			return
		}
		if len(selection.ExcludedAccountIDs) == 0 {
			service.workers.dispatch.stepAside(waiter)
			return
		}
		service.workers.dispatch.passOn(waiter)
		service.workers.dispatch.leave(waiter)
		waiter, yielded = nil, waiter
	}
	// expanding 在这次选号发起的后台扩容结束时关闭：扩容还没结束时不再为同一次选号扩容别的账户，只等它。
	// 原先每次复查（兜底计时与每次号池变化）都会再扩容一个，一个排队的请求能连着冷启动好几个浏览器，
	// 偏好靠前的账户都在启动中时还会启动排在后面的、对主用模型已冷却的账户
	var expanding <-chan struct{}
	// 补充池（EXTRA_POOL，见 extra_select.go）：这次选号的借用状态；不借用的选号（不等待、固定账户或资源、限定集合、Build 试探等）
	// 与补充池关闭时为 nil 或这一轮不生效，下面的插入点（I1–I6）都是空操作
	ext := service.extraRunFor(ctx, selection, immediate, fixedAccount, failedWorkers)
	// 额度试探（QUOTA_PROBE_LIMIT，见 quota_probe.go）：probe 为这次生成运行的额度试探状态（功能关闭、数据路径与不经 generateForModel 的选号为 nil，
	// 下面的调用都不做任何事）；gated 为这次选号受限（排查、指定账号、固定账号的重放、补充池的重放与输入超限的重试不受限）。
	// 键在学习期或暂停中时，为该模型冷启动（现场冷启动、选号发起的后台扩容）之前先过闸门；这次选号领到、还没用上的名额在选号结束时放开。
	// 被拒的一轮的等待登记在额度试探上（wait 里的 probe.park），名额空出时只唤醒这些登记的选号，每轮开始时撤掉；
	// 键在学习期或刹车中的一轮，wait 只把调度系统的唤醒转交给同队的下一个（probe.forwards），以拒绝结束时同样交下去（拒绝块 D 的 refuse）
	gated := probe.gates(ctx, selection, fixedAccount)
	probe.beginSelection()
	defer probe.endSelection("选号结束")
	for {
		if err := ctx.Err(); err != nil {
			return nil, progress.queueEnded(err)
		}
		probe.beginRound()
		if warmUntilPlace && pw.holding() {
			// 过了分界线、取到占位的请求可能再等好几分钟：额度失败之后的选号不再只等已启动的 Worker，照常用备用账号（后台扩容或现场冷启动）。
			// 从不冷启动的选号（Build 试探等）不变：取不到时请求另按普通条件选号，不能让它等一次冷启动
			warmOnly = false
		}
		// 首轮预热状态在已就绪 Worker 的快照之前读（见 firstWarmSnapshotNow），下面判断要不要等首轮预热时用它
		firstWarmPending := service.workers.firstWarmSnapshotNow()
		warm := service.workers.ReadyWarmAccountIDs()
		active := service.workers.WarmAccountIDs()
		ext.begin(warm)
		// borrowRun 为出口限流期间看借用一侧时用的借用状态（越不越过分界线、避开受限出口，见下）：就是 ext；不等待的选号不借用，ext 为 nil。
		// 取不到时改为等待选号的那一次（流式优先 Playground，见 withImmediateFallback）另按等待的选号建一个只用来看的（不借用）：不然避开时
		// 看不到补充池里不在受限出口上的 Worker，照常取受限出口上空着的热 Worker，而之后等待的选号本来会借到它。取不到就结束的不等待选号
		// （输入超限、PROXY 生成关闭之后的 Build 再试等）不建：只因补充池里有就避开，主号池的热 Worker 被筛掉、又借不到，请求按 400 结束
		borrowRun := ext
		if borrowRun == nil && immediate && immediateFallsBack(ctx) && pw != nil && !fixedAccount {
			if borrowRun = service.extraRunFor(ctx, selection, false, false, failedWorkers); borrowRun != nil {
				borrowRun.begin(warm)
			}
		}
		groups, err := service.pool.ClassifyCandidates(ctx, selection, warm)
		if err != nil {
			if !ext.onlyFor(err) {
				if ext != nil && errors.Is(err, aistudio.ErrModelNotFound) && service.extraPlanLimited(ctx, selection.ModelID) {
					// 默认地址借用补充池：本路由账户的目录里没有这个模型，补充池里能接的号都只因试用档记录接不了（见 plan_limits.go）：
					// 按没有候选返回，生成循环核对后按 404 结束（试用档的说明），不读目录、不提示改用入口
					return nil, aistudio.ErrNoEligibleAccount
				}
				// 请求的模型不在号池任何账户的目录里：限频地挑高权益的空闲账户在后台立即读一次目录，本次照旧返回（见 catalog_probe.go）；
				// 普通路径上只有 Pro 或 Ultra 号池能服务的模型带上改用哪个入口的提示，不读目录（见 missingModelError）
				return nil, service.missingModelError(selection, err)
			}
			// I1：只能由补充池服务的请求（默认地址的付费模型），主号池按空处理，往下只走借用通道
			groups = aistudio.AccountCandidateGroups{}
		}
		groups.WarmReady = excludeAccountIDs(groups.WarmReady, failedWorkers)
		groups.WarmAvailable = excludeAccountIDs(groups.WarmAvailable, failedWorkers)
		groups.WarmBusy = excludeAccountIDs(groups.WarmBusy, failedWorkers)
		groups.StandbyReady = excludeAccountIDs(groups.StandbyReady, failedWorkers)
		groups.StandbyBusy = excludeAccountIDs(groups.StandbyBusy, failedWorkers)
		var readyBusyErr, standbyBusyErr error
		groups.StandbyReady, readyBusyErr = service.workers.runtimeAvailable(groups.StandbyReady)
		groups.StandbyBusy, standbyBusyErr = service.workers.runtimeAvailable(groups.StandbyBusy)
		runtimeBusyErr := errors.Join(readyBusyErr, standbyBusyErr)
		candidates := len(groups.WarmReady) + len(groups.WarmAvailable) + len(groups.WarmBusy) +
			len(groups.StandbyReady) + len(groups.StandbyBusy)
		// I2：可借出的补充池 Worker 只经借用通道取，从主分组的热 Worker 里剔除；candidates 保持剔除前的值，只剩它们时主路径的结尾是等待
		ext.strip(&groups)
		standbyReady, opening := service.workers.withoutOpening(groups.StandbyReady)
		groups.StandbyReady = standbyReady
		// 坏号（连续裸限流，见 bad_accounts.go）不做现场提升、扩容与回收后的启动：还有其他备用账号时去掉；固定账户与文件绑定的选号不去
		if !fixedAccount {
			groups.StandbyReady = service.workers.withoutBadAccounts(groups.StandbyReady)
		}
		// 出口限流期间不在受限出口上现场提升、扩容或回收（冷启动出来的账号同样经被限的出口，首个请求多半被拒）：剔除这些出口上的备用账户。
		// 单出口时等于清空备用账户；多出口时扩容自然落到未受限出口的备用账户。由 IP 池分配出口的账户留下（启动时池另分出口，
		// 与冷启动闸门一致，见 filterLimitedStandby）。固定账户与文件绑定的选号不剔除，交给冷启动闸门
		// （文件所属账号要冷启动被暂停时调用方改为复制文件）
		var removedReady []string
		removedStandby := false
		limitedEgress := service.egress.limitedKeys()
		egressKey, egressBucketWait = "", groups.EgressLimited > 0
		if len(limitedEgress) > 0 {
			egressKey = service.egressWaitKey(limitedEgress, ultraLane)
			if !fixedAccount {
				var removedBusy []string
				groups.StandbyReady, removedReady = service.filterLimitedStandby(groups.StandbyReady, limitedEgress)
				groups.StandbyBusy, removedBusy = service.filterLimitedStandby(groups.StandbyBusy, limitedEgress)
				removedStandby = len(removedReady) > 0 || len(removedBusy) > 0
			}
		}
		warmAvailable := append(append([]string(nil), groups.WarmReady...), groups.WarmAvailable...)
		snapshot = queueSnapshot{
			warmIdle: len(warmAvailable), warmBusy: len(groups.WarmBusy),
			standby: len(groups.StandbyReady), standbyBusy: len(groups.StandbyBusy),
			opening: opening, earliestCooldown: groups.EarliestCooldown, rateLimited: groups.RateLimited,
			egressLimited: groups.EgressLimited,
		}
		if pw != nil {
			// 占位数与每日额度重置时恢复的槽位数按本轮的候选算，要占位或等重置时才计算（见 pool_wait.go），换号时排除的账号也算。固定账户与绑定文件的选号只能用
			// 那一个账号，别的账号恢复了也用不上，不等重置；限定账号集合的只数集合里的
			idle, busy := len(warmAvailable), len(groups.WarmBusy)
			pw.slots = func() int {
				started := ext.startedCount(ctx, idle, busy)
				if len(selection.ExcludedAccountIDs) > 0 {
					started = service.startedWithExcluded(ctx, ext, selection, warm, failedWorkers)
				}
				return started * service.pool.PerAccountConcurrency()
			}
			pw.recovering = func(reset time.Time) int {
				if fixedAccount {
					return 0
				}
				started := warm
				if selection.AllowedAccountIDs != nil {
					started = intersectAccountIDs(warm, selection.AllowedAccountIDs)
				}
				return service.pool.CoolingCandidatesEndingAt(selection, started, reset) * service.pool.PerAccountConcurrency()
			}
			// 出口限流期间越不越过分界线按下一轮选号的候选判断（见 poolWait.egressBlocked）：下一轮从头选号，换号时排除的账号不算，流式优先
			// Playground 不等待的那一次与降级判定的 Playground 优先（候选集只含 Playground，取不到时调用方改为不限通道）的标志不带过去；借用
			// 一侧按借用通道现在能用的账户（extraRun.borrowable，调用时再读：尝试期间借出的 Worker 可能已归还）。固定账户的选号（Worker 重建后
			// 的重放、回到原账号，借来的账户重放时号池是补充池）不更新，留着这次请求上一次不固定账户的选号设的；文件绑定的选号下一轮照样只能用
			// 那个账号，不越过。Build 试探的选号同样不更新
			// Drive 选号以排除列表表达的 Drive 条件（排除记着 Drive 不可用与状态未知的账号，见 driveIneligibleFrom）与换号时的排除在同一个列表里：
			// 清空排除列表时这部分照样不算（账户池的 EgressCandidates 不看排除列表，由 keep 筛掉）
			bound := strings.TrimSpace(selection.ResourceID) != ""
			if !selection.BuildProbe && (!fixedAccount || bound) {
				next := selection
				next.PlaygroundFirst, next.PreferPlayground, next.ExcludedAccountIDs = false, false, nil
				borrow, borrowIDs, borrowing := borrowRun.borrowable()
				borrow.PlaygroundFirst, borrow.PreferPlayground, borrow.ExcludedAccountIDs = false, false, nil
				var keep func(string) bool
				if ineligible := driveIneligibleFrom(ctx); len(ineligible) > 0 {
					keep = func(accountID string) bool { return !hasKey(ineligible, accountID) }
				}
				pw.fileBound = bound
				pw.outside = func(blocked map[string]struct{}, by time.Time) []string {
					if bound {
						return nil
					}
					usable := service.egressUsable(next, next.AllowedAccountIDs, blocked, by, keep)
					if borrowing {
						usable = append(usable, service.egressUsable(borrow, borrowIDs(), blocked, by, keep)...)
					}
					return usable
				}
			}
		}
		// 以出口限流结束的一轮之后再来的（见 poolWait.avoids）：这次选号的条件下未受限的出口上还有接得上的账号（现在可用或在越过的等待之内
		// 恢复、不是这次现场启动失败的、不是这次尝试换号时排除的）时只用它们：主号池的热 Worker 只留不在受限出口上的（按现在挂着的出口，
		// 备用账号上面已剔除），补充池只借不在受限出口上的（可借的热 Worker 与扩容的冷成员，extraRun.keepOnly）；它们都在冷却时按最早恢复等，
		// 不再发往受限出口（也不补覆盖）。Playground 优先的选号在 Playground 上一个都没有、不限通道时有：按没有已启动的 Worker 返回，
		// 调用方改为不限通道选号（不然只剩受限出口上的 Playground 账号，又被剔除，一直排到最晚一轮）。都用不上时照常选号（例如那边唯一的账号
		// 刚在这次尝试里失败）
		avoiding := false
		if pw.avoids() && len(limitedEgress) > 0 && !fixedAccount && !selection.BuildProbe && pw.outside != nil {
			by := time.Now().Add(poolWaitCrossWait)
			excluded := make(map[string]struct{}, len(selection.ExcludedAccountIDs))
			for _, accountID := range selection.ExcludedAccountIDs {
				excluded[accountID] = struct{}{}
			}
			keep := func(accountID string) bool {
				_, failed := failedWorkers[accountID]
				return !failed && !hasKey(excluded, accountID)
			}
			usable := func(accountIDs []string) []string {
				return slices.DeleteFunc(accountIDs, func(accountID string) bool { return !keep(accountID) })
			}
			here := service.egressUsable(selection, selection.AllowedAccountIDs, limitedEgress, by, keep)
			var lent map[string]struct{}
			if borrow, borrowIDs, ok := borrowRun.borrowable(); ok {
				ids := service.egressUsable(borrow, borrowIDs(), limitedEgress, by, keep)
				lent = make(map[string]struct{}, len(ids))
				for _, accountID := range ids {
					lent[accountID] = struct{}{}
				}
			}
			switch {
			case len(here) > 0 || len(lent) > 0:
				avoiding = true
				groups.WarmReady, _ = service.pool.FilterAccountsByEgress(groups.WarmReady, limitedEgress)
				groups.WarmAvailable, _ = service.pool.FilterAccountsByEgress(groups.WarmAvailable, limitedEgress)
				groups.WarmBusy, _ = service.pool.FilterAccountsByEgress(groups.WarmBusy, limitedEgress)
				ext.keepOnly(lent)
				warmAvailable = append(append([]string(nil), groups.WarmReady...), groups.WarmAvailable...)
				snapshot.warmIdle, snapshot.warmBusy = len(warmAvailable), len(groups.WarmBusy)
			case selection.PlaygroundFirst && len(usable(pw.outside(limitedEgress, by))) > 0:
				return nil, &noImmediateLeaseError{reason: primaryQuotaReasonNoWarm}
			}
		}
		// 新问题让路（见 poolWait.yields）：同条件里有占着位等待的受保护请求、这一轮有空闲的热 Worker 时，新问题在到达时的第一次选号与每秒复查里
		// 不直接取，先等它被唤醒取走（账号空出时调度先唤醒它，冷却到期这种没有调度信号的空出它的每秒复查也会取）。调度把唤醒交到新问题手上
		// （1/9 的份额轮到它，waiter.dispatched）时照常取；有账号一直空着满 poolWaitYieldMax 还没人取（受保护的请求排除了它、它现场启动失败过等，
		// 用不上）时只取这样的账号（aged），不让账号空着，也不取刚空出、受保护的请求马上就会取的。只在有空闲热 Worker 时让：没有时照常往下走
		// （后台扩容、等额度试探、交给 MODEL_FALLBACKS 的结束原因都与原来相同）。不等待的选号不让（调用方另有处理，流式优先 Playground 的那一次见
		// acquireStreamPlaygroundLease）
		var aged []string
		if len(warmAvailable) > 0 && !immediate && !(waiter != nil && waiter.dispatched.Load()) && pw.yields(pressureKey) {
			if aged = pw.yieldAged(warmAvailable); len(aged) == 0 {
				if err := wait(schedulingRecheck, waitReasonYield); err != nil {
					return nil, err
				}
				continue
			}
		}
		// I3：一起分担时按两边空闲数成比例轮取，轮到补充池时先借
		if lease := ext.shareFirst(ctx, groups); lease != nil {
			return lease, nil
		}
		if len(warmAvailable) > 0 {
			// 让路到期时只在一直空着满 poolWaitYieldMax 的账号里取（见上）
			pick, ready, available := warmAvailable, groups.WarmReady, groups.WarmAvailable
			if aged != nil {
				pick, ready, available = aged, intersectAccountIDs(ready, aged), intersectAccountIDs(available, aged)
			}
			// 平均调用（见 balanced.go）：不固定账户的选号先在没有进行中请求的热 Worker（WarmReady）里选，取不到再用全部热 Worker，
			// 每一层内部仍按轮询；轮询只按账号 ID 轮转、不看进行中的请求数，会把新请求叠到已经有请求的号上。热 Worker 都空闲或都有请求时
			// 两层相同，不多试一次
			idleFirst := !fixedAccount && len(ready) > 0 && len(available) > 0 && service.workers.balancedOn()
			// 不在主用与热门模型里的请求先用对这些模型是死槽位的热 Worker（它们本来就服务不了主用模型），
			// 取不到再用其余热 Worker：还能服务主用模型的 Worker 的租约位留给主用模型
			if dead := service.deadSlotWorkers(selection, fixedAccount, pick); len(dead) > 0 {
				candidate := selection
				if idleFirst {
					if idle := intersectAccountIDs(dead, ready); len(idle) > 0 && len(idle) < len(dead) {
						candidate.AllowedAccountIDs = idle
						if lease, _, _ := service.pool.TryAcquireFor(ctx, candidate); lease != nil {
							return lease, nil
						}
					}
				}
				candidate.AllowedAccountIDs = dead
				if lease, _, _ := service.pool.TryAcquireFor(ctx, candidate); lease != nil {
					return lease, nil
				}
			}
			if idleFirst {
				candidate := selection
				candidate.AllowedAccountIDs = ready
				if lease, _, _ := service.pool.TryAcquireFor(ctx, candidate); lease != nil {
					return lease, nil
				}
			}
			candidate := selection
			candidate.AllowedAccountIDs = pick
			lease, _, acquireErr := service.pool.TryAcquireFor(ctx, candidate)
			if errors.Is(acquireErr, aistudio.ErrAccountNotFound) && !fixedAccount {
				continue
			}
			if lease != nil || acquireErr != nil {
				return lease, acquireErr
			}
		}
		// I4：主号池热 Worker 段没取到租约：一起分担本轮没试过就借，只在不够时补充满足触发条件才借
		if lease := ext.afterMainWarm(ctx, len(warmAvailable)); lease != nil {
			return lease, nil
		}
		ext.annotate(&snapshot)
		warmCandidates := len(warmAvailable) + len(groups.WarmBusy)
		// 额度试探：coldGuarded 为这次选号受限且键在学习期或刹车中（之后的冷启动先过闸门）；coldDeny 为本轮不让现场冷启动的判断
		// （试探进行中或暂停中，零值为不拒绝），在下面主号池用尽之后（借用补充池之后）按它等结果或返回 429
		coldGuarded := gated && probe.engaged()
		var coldDeny quotaProbeDecision
		// 补覆盖：驻留里没有能服务该模型的热 Worker（诊断里 pro 的热空闲为 0，或驻留账号对该模型额度都已用完），不是判定期间 10 秒短冷却
		// 造成的，又没有未受限出口的备用账户时，把剔除的备用账户里按偏好排第一的放回去，按补覆盖启动（冷启动闸门另有每分钟配额，
		// 同模型同时只启动一个）。只用已启动 Worker 与不等待的选号不放回；能服务该模型的账户正在启动时先等它
		coverageID := ""
		if len(removedReady) > 0 && warmCandidates == 0 && len(groups.StandbyReady) == 0 && !opening && !warmOnly && !immediate && !avoiding &&
			(coveragePausedAt.IsZero() || time.Since(coveragePausedAt) >= egressCoverageRetry) &&
			(groups.EarliestCooldown.IsZero() || time.Until(groups.EarliestCooldown) > service.egress.limitedCooldown()) {
			// 停放的疑似账户（重启前判定需要登录，见 auth_required.go）排在最后
			coverageID = service.workers.deferParked(removedReady)[0]
			groups.StandbyReady = []string{coverageID}
			snapshot.standby = 1
		}
		// 首轮预热（见 first_warm.go）：请求号池里还没有已就绪的 Worker、要冷启动的备用账号有落在首轮预热还没出结果的分区时，
		// 不固定账户的选号等它的第一个 Worker，不另起冷启动（现场提升、补覆盖、后台扩容）；备用账号都在已出结果的分区时不等
		// （号池跨分区时，只能由已出结果分区的账户服务的请求不被别的分区的首轮挡住）。该分区有 Worker 就绪或首轮已没有进行中的启动时
		// 清除并唤醒，之后照常选号；等待受请求期限与排队预算约束（主用模型与等后台扩容一样按现场冷启动抵扣，见 leaseWaitBudget.wait）。
		// 只用已启动 Worker 的选号不等，也不另发起后台扩容，按额度 429 后没有已启动的 Worker 立即返回
		if !fixedAccount && len(groups.StandbyReady) > 0 && service.workers.firstWarmBlocks(selection.Pool, firstWarmPending, warm, groups.StandbyReady) {
			if warmOnly {
				return nil, &noImmediateLeaseError{reason: primaryQuotaReasonNoWarm}
			}
			if err := wait(schedulingRecheck, waitReasonFirstWarm); err != nil {
				return nil, err
			}
			continue
		}
		// 备用账户能否启动 Worker 按它所在的 Worker 分区判断：分区未满，或同分区有可淘汰的空闲 Worker
		capacity := service.workers.standbyCapacity(active, selection.ModelID)
		if fixedAccount {
			// 借来的账户在 Worker 重建后重放（见 extra_select.go）：它的启动计入补充池时容量按补充池判断，与 ensureWorker 同一口径
			capacity.extraAccount = service.workers.extraReplayAccount(ctx, selection)
		}
		// 出口限流时备用账户已被剔除：同样不扩容，直接按额度 429 后没有已启动的 Worker 返回（Retry-After 5s）
		if warmOnly && warmCandidates == 0 && (len(groups.StandbyReady) > 0 || len(groups.StandbyBusy) > 0 || opening || removedStandby) {
			// 额度 429 之后没有已启动的 Worker，只剩要冷启动的备用账号（或正在启动的）：不现场冷启动（10–30s 以上，冷启动出来的账号
			// 也不一定有额度），为其中一个发起后台扩容（所在分区能扩容时），不等它，立即返回；调用方按额度不足返回 429，
			// 客户端稍后重试时扩容出来的 Worker 多半已经就绪。候选全部冷却仍走下面的全部冷却。
			// 本次选号已由下面的满窗扩容发起过、还没结束的扩容时不再扩容别的账户（例如扩容后热 Worker 被写入冷却、复查落到这里），
			// 一次选号最多冷启动一个；扩容已结束（成功或失败）时照常再扩容一个。其他请求发起的启动不在此列，各请求仍各扩容一个
			if expanding != nil {
				select {
				case <-expanding:
					expanding = nil
				default:
				}
			}
			// 额度试探暂停中：不为该模型后台扩容，按暂停返回 429（Retry-After 为剩余暂停时间，不是 5s）；有 Worker 正在启动时照常返回
			// 没有已启动的 Worker（客户端稍后重试时它多半已就绪）。本轮读热 Worker 快照之后备用账号的 Worker 刚好启动完成（不再在启动中，
			// 也还不在快照里）时重新选号，它按热 Worker 服务（同下面不让冷启动时的暂停）
			if coldGuarded && len(groups.StandbyReady) > 0 && !opening {
				if decision := probe.peek(); decision.verdict == quotaProbePaused {
					if len(intersectAccountIDs(groups.StandbyReady, service.workers.ReadyWarmAccountIDs())) > 0 {
						continue
					}
					probe.noteDenied(decision)
					return nil, probe.pausedError(selection, groups.EarliestCooldown)
				}
			}
			if len(groups.StandbyReady) > 0 && !fixedAccount && expanding == nil {
				if accountID := capacity.expandable(groups.StandbyReady); accountID != "" {
					// 学习期内后台扩容同样是冷启动：领到名额才扩容（扩容出来的账号第一次被这个键用上时就是试探）
					if ok, done := probe.expansion(coldGuarded, accountID); ok {
						service.workers.expandInBackgroundThen(accountID, selection.ModelID, done)
					}
				}
			}
			return nil, &noImmediateLeaseError{reason: primaryQuotaReasonNoWarm}
		}
		// 只用已启动 Worker 的选号有启动中的 Worker 时，走到这里一定还有热候选（没有热候选的已在上面返回）：不按 Worker 正在启动等待，
		// 它不排队等后台扩容（包括下面满窗时自己发起的那次），照常按下面的账号全部忙碌在排队预算内等待
		if len(groups.StandbyReady) == 0 && opening && !(warmOnly && warmCandidates > 0) {
			// 出口限流剔除了备用账户、没有热候选时，正在启动的多半是补覆盖：按驻留账号该模型额度已用完排队（非主用模型受出口排队上限约束）
			reason := "Worker 正在启动"
			if removedStandby && warmCandidates == 0 && !fixedAccount {
				reason = waitReasonResidentExhausted
			}
			if err := wait(schedulingRecheck, reason); err != nil {
				return nil, err
			}
			continue
		}
		// 额度试探：没有热候选、只能现场冷启动备用账号，键又在试探进行中或暂停中：本轮不冷启动（下面不回收、不提升），
		// 借用补充池之后按 coldDeny 等结果或返回 429
		if coldGuarded && !immediate && !warmOnly && warmCandidates == 0 && len(groups.StandbyReady) > 0 {
			if decision := probe.peek(); decision.denied() {
				coldDeny = decision
			}
		}
		// 没有热 Worker 能服务该模型、备用账户所在的分区又已满，而分区里有对该模型是死槽位的空闲 Worker
		// （账号长时间冷却，见 worker_retire.go）时，先现场回收一个再重新选号：不等冷却轮换，也不先冷启动替代 Worker
		// 再等旧 Worker 让位；每轮最多回收一个。还有热 Worker 在忙时不在请求路径上关闭浏览器，交给后台扩容与冷却登记处理。
		// 额度试探不让这次冷启动时不回收
		if len(groups.StandbyReady) > 0 && warmCandidates == 0 && !fixedAccount && !immediate && !warmOnly && !coldDeny.denied() {
			if victim, partition := capacity.reclaimDead(ctx, groups.StandbyReady); victim != "" {
				// 请求 ID 先取排队进度里的（主路由也有），否则取 /trace/ 排查记录的
				if requestID := leaseRequestID(ctx); requestID != "" {
					service.requests.logRequestProgress(requestID, "service", "INFO", fmt.Sprintf(
						"回收冷却占位的 %s，让备用账号启动 | 账号=%s", workerSlotName(partition), victim,
					))
				}
				continue
			}
		}
		// 不等待的选号不做后台扩容再排队，直接按下面的现场启动处理：分区有空槽时现场冷启动，否则返回没有立即可用的账号。
		// 只用已启动 Worker 的选号同样不排队等扩容，只等忙碌的热 Worker（下面的账号全部忙碌）
		if len(groups.StandbyReady) > 0 && warmCandidates > 0 && !fixedAccount && !immediate && !warmOnly {
			if expanding != nil {
				select {
				case <-expanding:
					expanding = nil
				default:
					if err := wait(schedulingRecheck, waitReasonExpanding); err != nil {
						return nil, err
					}
					continue
				}
			}
			if accountID := capacity.expandable(groups.StandbyReady); accountID != "" {
				// 额度试探：学习期内领到名额才扩容；名额被占着或暂停中不扩容，照常等忙碌的热 Worker 空出（下面的账号全部忙碌）
				if ok, done := probe.expansion(coldGuarded, accountID); ok {
					expanding = service.workers.expandInBackgroundThen(accountID, selection.ModelID, done)
					if err := wait(schedulingRecheck, waitReasonExpanding); err != nil {
						return nil, err
					}
					continue
				}
			}
		}
		// 只用已启动 Worker 的选号：热 Worker 都忙、其中有每分钟请求已满的（最长要等一分钟才释放，不像并发忙碌很快空出），
		// 又有没冷却的备用账号且所在分区能扩容时，为其中一个发起一次后台扩容，不等它，照常按下面的账号全部忙碌在排队预算内等待，
		// 客户端重试时扩容出来的 Worker 多半已经就绪；只是并发忙碌时仍不扩容。每次选号最多发起一次：扩容的账户进入启动中后，
		// 复查不按 Worker 正在启动等待（见上），热 Worker 随后被写入冷却、落到上面没有热候选的分支时也不在扩容结束前再扩容别的账户
		if warmOnly && !fixedAccount && !immediate && expanding == nil && len(warmAvailable) == 0 && len(groups.WarmBusy) > 0 &&
			groups.WarmRateLimited > 0 && len(groups.StandbyReady) > 0 {
			if accountID := capacity.expandable(groups.StandbyReady); accountID != "" {
				if ok, done := probe.expansion(coldGuarded, accountID); ok {
					expanding = service.workers.expandInBackgroundThen(accountID, selection.ModelID, done)
				}
			}
		}
		// 替换空闲 Worker 要等旧 Worker 让出，不等待的选号只在分区有空槽时现场启动；只用已启动 Worker 的选号从不现场启动
		promoteID := ""
		if !warmOnly {
			promoteID = capacity.promotable(groups.StandbyReady, warmCandidates == 0 && !immediate)
		}
		// 额度试探：本轮已判定不冷启动时不提升；键在学习期或暂停到期时现场冷启动先领名额或试探票（领到的记为这次选号的 pending，
		// 冷启动成功后绑定到账号）。热 Worker 都在忙的选号不现场冷启动（它的后台扩容已按名额处理），照常等热 Worker；
		// 不等待的选号被拒时立即返回，其余的在上面判定之后名额恰好被抢走时同样按 coldDeny 处理
		if coldDeny.denied() {
			promoteID = ""
		} else if coldGuarded && promoteID != "" {
			if !immediate && warmCandidates > 0 {
				promoteID = ""
			} else if decision := probe.claim(); decision.denied() {
				promoteID = ""
				if immediate {
					probe.noteDenied(decision)
					return nil, &noImmediateLeaseError{reason: decision.reasonText()}
				}
				coldDeny = decision
			}
		}
		if accountID := promoteID; accountID != "" {
			candidate := selection
			candidate.AccountID = accountID
			lease, _, acquireErr := service.pool.TryAcquireFor(ctx, candidate)
			if acquireErr != nil {
				if errors.Is(acquireErr, aistudio.ErrAccountNotFound) && !fixedAccount {
					probe.dropPending("账号已移除")
					continue
				}
				return nil, acquireErr
			}
			if lease == nil {
				// 放开名额不广播，只按到达先后唤醒一个被额度试探挡下、登记了等待的选号；这次选号本轮领到了名额、没有登记，不会被自己唤醒，
				// 照常等调度唤醒或每秒复查
				probe.dropPending("账号忙碌")
				if err := wait(schedulingRecheck, "账号忙碌"); err != nil {
					return nil, err
				}
				continue
			}
			yieldQueue()
			workersChanged := service.workers.schedulingChanged()
			// 带上刚取得的租约：启动阶段确认登录失效时在这个租约内恢复认证，不另取租约
			promoteCtx := aistudio.ContextWithAccountLease(ctx, lease)
			if immediate {
				promoteCtx = withImmediateStartup(promoteCtx)
			}
			if accountID == coverageID {
				promoteCtx = withWorkerStartSource(promoteCtx, workerStartCoverage)
			}
			_, promoteErr := service.workers.promote(promoteCtx, accountID, selection.ModelID)
			if promoteErr == nil {
				// 租约在 Worker 启动之前取得，出口是账户当时的默认出口；IP 池静态 IP 下 Worker 另分端口，绑定随之重挂：
				// 租约跟到实际出口（预占一起搬过去），这次尝试的结果、预占与发送都记在请求实际发出的端口上
				lease.RebindEgress()
				// 额度试探：记下冷启动的账号（不论有没有领名额，它的第一次尝试都计入连续失败），领到的名额绑定到它
				probe.promoted(accountID)
				return lease, nil
			}
			// 冷启动没有成功（不论什么错误、有没有启动浏览器）：这次领到的名额没有额度证据，先放开（下面各分支可能等待、重试或返回）。
			// 放开不广播（不关闭调度信号），只按到达先后唤醒一个被额度试探挡下、登记了等待的选号：下面等 workersChanged 或调度唤醒的
			// 这次选号只在 Worker 状态真的变了（ensureWorker 登记过启动、结束时 finishOpening 发的信号，与 P2 之前相同）或每秒复查时醒来
			if probe.holdsSlot() {
				// 原因只在真有名额要放开时拼（功能关闭或没有领名额时不做字符串运算）
				probe.dropPending("冷启动失败：" + quotaProbeReasonText(promoteErr))
			}
			if releaseErr := lease.Release(); releaseErr != nil {
				return nil, errors.Join(promoteErr, releaseErr)
			}
			if errors.Is(promoteErr, errAccountWorkerOpening) {
				continue
			}
			if errors.Is(promoteErr, errEgressColdStartPaused) {
				switch {
				case immediate:
					return nil, &noImmediateLeaseError{reason: egressColdStartPausedReason}
				case fixedAccount:
					// 固定账户的选号要冷启动、被出口闸门暂停：直接交给调用方，不按“Worker 容量已满”每秒重试（非主用模型没有上限，
					// 会一直排到请求期限）。文件所属账号由 generateWithRetry 改为把文件复制到已启动的账号（ownerUnavailable），
					// Worker 重建后回到原账号的重放据此排除原账号换号（replayUnavailable）
					return nil, promoteErr
				case accountID == coverageID:
					// 补覆盖配额已满或同模型正在补覆盖：按驻留账号该模型额度已用完排队（非主用模型同样受出口排队上限约束）
					coveragePausedAt = time.Now()
					if err := wait(schedulingRecheck, waitReasonResidentExhausted); err != nil {
						return nil, err
					}
					continue
				}
			}
			if errors.Is(promoteErr, errAccountWorkerCapacity) {
				if immediate {
					return nil, &noImmediateLeaseError{reason: "Worker 容量已满"}
				}
				// 等 Worker 状态变化（workersChanged），不等调度队列的唤醒：此前可能已让出队列（yieldQueue）
				if err := service.waitQueued(ctx, progress, budget, workersChanged, schedulingRecheck, "Worker 容量已满", detail); err != nil {
					return nil, err
				}
				continue
			}
			if fixedAccount {
				return nil, promoteErr
			}
			failedWorkers[accountID] = struct{}{}
			failures.last = promoteErr
			continue
		}
		// I5：主号池既没有空闲热 Worker、也不能现场冷启动：本轮还没借过就借补充池，借不到时最多发起一次补充池后台扩容；
		// extPending 为补充池有忙碌的可借 Worker 或这次的扩容还没结束（主用模型快速失败时为假）
		extLease, extPending, extReason := ext.atMainExhausted(ctx, len(warmAvailable), budget.failFastOnQuota())
		if extLease != nil {
			return extLease, nil
		}
		ext.annotate(&snapshot)
		// 额度试探不让这次冷启动（补充池已在上面照常借用与扩容）：
		//   - Playground 优先的选号（降级判定、long-）立即返回，调用方去掉 Playground 优先、不限通道再选（Build 上空闲的热 Worker 照常服务）
		//   - 补充池有忙碌的可借 Worker 或这次的扩容还没结束：照常等补充池
		//   - 暂停中：有 Worker 正在启动时等它；期间已解除（成功、设置关闭）时重新选号；否则立即以暂停返回 429
		//     （Retry-After 为剩余暂停时间，号池里有更早结束冷却的候选时取那个时刻）
		//   - 试探进行中：等结果（计入排队上限，超限时按号池繁忙返回）；没有排队上限（其他模型 OTHER_QUEUE_WAIT=0）时立即返回 429
		// 三个返回都经 refuse：P2 之前这一轮是现场冷启动，带排除列表的请求冷启动之前让出队列、把这次唤醒交给下一个（yieldQueue）。
		// 以拒绝结束时同样把还没转交的调度系统唤醒交下去（只交调度系统的，与 wait 里的 forwards 相同）：不交时它不在队首就离开队列
		// （leave 只在队首离开时唤醒下一个），这次唤醒就丢了，后面能用刚空出的账号的请求要等各自每秒一次的复查
		if coldDeny.denied() {
			probe.noteDenied(coldDeny)
			refuse := func(err error) (*aistudio.AccountLease, error) {
				if len(selection.ExcludedAccountIDs) > 0 {
					service.workers.dispatch.passOnDispatched(waiter)
				}
				return nil, err
			}
			if selection.PlaygroundFirst {
				return refuse(&noImmediateLeaseError{reason: coldDeny.reasonText()})
			}
			if extPending {
				if err := wait(schedulingRecheck, extReason); err != nil {
					return nil, err
				}
				continue
			}
			if coldDeny.verdict == quotaProbePaused {
				if opening {
					if err := wait(schedulingRecheck, "Worker 正在启动"); err != nil {
						return nil, err
					}
					continue
				}
				// 本轮读热 Worker 快照之后备用账号的 Worker 刚好启动完成（不再在启动中，也还不在快照里）：重新选号，它按热 Worker 服务
				if len(intersectAccountIDs(groups.StandbyReady, service.workers.ReadyWarmAccountIDs())) > 0 {
					continue
				}
				if decision := probe.peek(); !decision.denied() {
					continue
				}
				return refuse(probe.pausedError(selection, groups.EarliestCooldown))
			}
			if budget == nil {
				return refuse(probe.waitBusyError(selection))
			}
			if err := wait(schedulingRecheck, waitReasonQuotaProbe); err != nil {
				return nil, err
			}
			continue
		}
		// 热候选取租约时被其他请求抢先（分类时还有空位，TryAcquireFor 返回空）同样按账号全部忙碌等待，不落到下面的冷却判断。
		// 没有空闲的热候选、其中有因出口令牌桶已满按忙碌分组的：按“出口限速”排队
		busyReason := "账号全部忙碌"
		if len(warmAvailable) == 0 && groups.EgressLimited > 0 {
			busyReason = waitReasonEgress
		}
		if len(warmAvailable) > 0 || len(groups.WarmBusy) > 0 || len(groups.StandbyBusy) > 0 || opening || extPending {
			// 主号池这边没有可等的、只在等补充池时，按补充池的原因排队
			if extPending && len(warmAvailable)+len(groups.WarmBusy)+len(groups.StandbyBusy) == 0 && !opening {
				busyReason = extReason
			}
			if err := wait(schedulingRecheck, busyReason); err != nil {
				return nil, err
			}
			continue
		}
		// 还有没冷却的备用账户，只是所在分区没有空槽、也没有可回收或可替换的空闲 Worker：这是容量原因，按没有空闲的 Worker 槽位排队
		// （主用模型受排队预算限制，其他模型受 OTHER_QUEUE_WAIT 限制、为 0 时等到请求超时），不按全部冷却返回 429，也不按冷却等待绕过
		// 排队预算。EarliestCooldown 是候选集里最早恢复的账户（常常是冷却中的热 Worker 或其他备用账户），不代表槽位何时空出，
		// 原先据此返回的 Retry-After 可能长达几小时。
		// 降级判定的 Playground 优先选号除外：它全部冷却时调用方立即改为不限通道选号
		// 补覆盖放回的账户拿不到槽位（分区已满、没有可替换的空闲 Worker）不在这里等：它是出口限流期间剔除的备用账户，
		// 按下面出口限流的分支排队（非主用模型受出口排队上限约束），原先按没有空闲的 Worker 槽位一直排到请求期限
		if len(groups.StandbyReady) > 0 && !selection.PlaygroundFirst && coverageID == "" {
			if err := wait(schedulingRecheck, waitReasonNoSlot); err != nil {
				return nil, err
			}
			continue
		}
		// 出口限流剔除了备用账户、又没有热候选：号池里还有健康的备用账户，只是暂不在受限出口上冷启动，按容量原因排队，
		// 不落到下面的全部冷却（EarliestCooldown 常常是长冷却的热 Worker，Retry-After 可能长达几小时）。补覆盖被暂停或拿不到槽位时
		// 写驻留账号该模型额度已用完
		if removedStandby && warmCandidates == 0 && !fixedAccount && !selection.PlaygroundFirst {
			reason := waitReasonEgress
			if !coveragePausedAt.IsZero() || coverageID != "" {
				reason = waitReasonResidentExhausted
			}
			if err := wait(schedulingRecheck, reason); err != nil {
				return nil, err
			}
			continue
		}
		// I6：只能由补充池服务的请求（默认地址的付费模型）借不到：补充池的候选全部冷却时与主号池的全部冷却同样等待或按 429 返回
		// （补充池不是 Ultra 或 Pro 号池，按通用的官方措辞）；有没冷却的候选、只是此刻借不到时按 503 返回（模型在默认地址的列表里，
		// 不按 404 返回，也不带改用入口的提示）
		if ext.onlyExtra() {
			if until := ext.earliest(ctx); !until.IsZero() {
				if cooled.exceeded(ctx, until, time.Now()) || budget.failFastOnQuota() || pw.coolingBlocked(until) {
					return nil, service.pool.AllCoolingErrorFor(ext.borrowSelection(), until)
				}
				waitStartedAt := time.Now()
				err := wait(coolingRecheckDelay(time.Until(until)), waitReasonCooling)
				cooled.add(time.Since(waitStartedAt))
				if err != nil {
					return nil, err
				}
				continue
			}
			// 补充池里能接的号都只因试用档记录接不了（这个请求借到的号或别的请求刚学到，见 plan_limits.go）：模型已不在默认地址的列表里，
			// 按没有候选返回，生成循环照没有候选核对、按 404 结束；不按“模型在列、此刻借不到”的 503
			if service.pool.ModelPlanLimitedIn(aistudio.PoolScopeExtra, selection.ModelID) {
				return nil, aistudio.ErrNoEligibleAccount
			}
			return nil, aistudio.NewExtraUnavailableError(selection.ModelID, time.Now())
		}
		if !groups.EarliestCooldown.IsZero() {
			now := time.Now()
			remaining := groups.EarliestCooldown.Sub(now)
			// Ultra 主用模型（额度快速失败）候选全部冷却时立即返回，不原地等一分钟内的恢复，也不因此延后排队截止时间：
			// 等到的多半是分钟限额刚恢复、随即又被打满的账号，客户端按 Retry-After（最早恢复）重试更快。
			// 其他请求只在整个请求累计的冷却排队加上这次不超过 cooldownQueueLimit、且最早恢复不晚于请求期限时原地等（见 cooling_wait.go）
			// 冷却中的候选全部只被需要验证账号的冷却挡住时为 Parked（503、不带重试秒数，见 aistudio.AllCoolingErrorFor）；
			// 有会自行恢复的候选时 Retry-After 取其中最早的，不取 30 天的验证暂停
			// 响应头还没写出的工具续调等到恢复会越过分界线、越过又多半白等时（出口限流期间只剩受限出口上的账号、号池级裸限流，见 poolWait.coolingBlocked）
			// 同样在响应头之前返回
			if cooled.exceeded(ctx, groups.EarliestCooldown, now) || budget.failFastOnQuota() || pw.coolingBlocked(groups.EarliestCooldown) {
				return nil, service.pool.AllCoolingErrorFor(aistudio.ScopedSelection(ctx, selection), groups.EarliestCooldown)
			}
			waitStartedAt := time.Now()
			err := wait(coolingRecheckDelay(remaining), waitReasonCooling)
			cooled.add(time.Since(waitStartedAt))
			if err != nil {
				return nil, err
			}
			continue
		}
		if candidates > 0 {
			reason := waitReasonNoSlot
			if groups.EgressLimited > 0 {
				reason = waitReasonEgress
			}
			if err := wait(schedulingRecheck, reason); err != nil {
				return nil, err
			}
			continue
		}
		if promoteFailure := failures.last; promoteFailure != nil {
			// 候选因启动时登录失效退出调度：按账户需要重新登录返回（503，列出账户与原因），并保留启动失败原因
			var notReady *aistudio.AccountsNotReadyError
			if noEligible := service.pool.NoEligibleError(selection); aistudio.DefinitiveAuthenticationFailure(promoteFailure) &&
				errors.As(noEligible, &notReady) {
				return nil, errors.Join(noEligible, promoteFailure)
			}
			return nil, promoteFailure
		}
		if runtimeBusyErr != nil {
			// 候选账户的 runtime 都被其他进程占用：号池一侧的暂时性原因，按 503 返回
			return nil, aistudio.PoolNotReadyIn(selection.Pool, "候选账户被其他进程占用", runtimeBusyErr)
		}
		return nil, service.pool.NoEligibleError(selection)
	}
}

// deadSlotWorkers 返回 warmAvailable 中对热门或主用模型是死槽位（长时间冷却）的账户，一次 LongCoolingSet：
// 只用于不固定账户、模型不在主用与热门模型里的请求；没有死槽位或全部都是死槽位（与直接选号相同）时返回 nil。
// 主用模型按选号的号池取（deadSlotModelsForScope）：模型在该号池的主用列表里时它本身就是要保护的模型，返回 nil
func (service *trackedService) deadSlotWorkers(selection aistudio.AccountSelection, fixedAccount bool, warmAvailable []string) []string {
	if fixedAccount || service.workers == nil || len(warmAvailable) < 2 {
		return nil
	}
	models := service.workers.deadSlotModelsForScope(selection.Pool)
	modelID := normalizeGuardModel(selection.ModelID)
	if len(models) == 0 || modelID == "" {
		return nil
	}
	for _, deadModel := range models {
		if normalizeGuardModel(deadModel) == modelID {
			return nil
		}
	}
	dead := service.pool.LongCoolingSet(warmAvailable, models, rotationMinRemaining, false)
	if len(dead) == 0 || len(dead) == len(warmAvailable) {
		return nil
	}
	result := make([]string, 0, len(dead))
	for _, accountID := range warmAvailable {
		if _, ok := dead[accountID]; ok {
			result = append(result, accountID)
		}
	}
	return result
}

// schedulingRecheck 为等待调度信号时的兜底复查间隔
const schedulingRecheck = time.Second

// cooldownWakeJitter 为候选全部冷却、最早恢复不到一次兜底复查间隔时的随机延后上限：冷却到期不发调度信号，排队请求各按自己的计时器复查，
// 加抖动免得同一时刻一起在账户池锁上分类候选
const cooldownWakeJitter = 500 * time.Millisecond

// coolingRecheckDelay 返回候选全部冷却时下一次复查的等待：最早恢复不少于一次兜底复查间隔时按兜底间隔；不到时等到恢复，
// 再随机延后不到 cooldownWakeJitter（只在最后一次不足 1 秒的等待上加）
func coolingRecheckDelay(remaining time.Duration) time.Duration {
	if remaining >= schedulingRecheck {
		return schedulingRecheck
	}
	return max(remaining, 0) + rand.N(cooldownWakeJitter)
}

// waitScheduling 等待账户或 Worker 可调度状态变化、兜底复查或请求取消
func waitScheduling(ctx context.Context, changed <-chan struct{}, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
		return nil
	case <-timer.C:
		return nil
	}
}

func waitWarmCandidate(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

const streamStallThreshold = 15 * time.Second

// activityEpoch 为 upstreamActivity 记录时间的起点：lastMono 存相对它的单调时钟纳秒，墙钟跳变不影响首事件后空闲判断
var activityEpoch = time.Now()

type upstreamActivity struct {
	bytes atomic.Int64
	// lastMono 为最近一次收到上游字节相对 activityEpoch 的纳秒数加 1（0 表示还没有字节）
	lastMono atomic.Int64
	// paused 为 long- 自动续写在两轮之间（一轮结束到下一轮开始发送）：这段时间不算上游空闲，见 pause、resume
	paused atomic.Bool
}

type requestPreparationTiming struct {
	mu             sync.Mutex
	phase          aistudio.RequestPhase
	phaseStarted   time.Time
	waa            time.Duration
	responseHeader time.Duration
}

func newRequestPreparationTiming(startedAt time.Time) *requestPreparationTiming {
	return &requestPreparationTiming{phase: aistudio.RequestPhasePreparingWAA, phaseStarted: startedAt}
}

func (timing *requestPreparationTiming) observe(phase aistudio.RequestPhase) {
	timing.observeChanged(phase)
}

// observeChanged 记录阶段切换，返回阶段是否真的发生了变化
func (timing *requestPreparationTiming) observeChanged(phase aistudio.RequestPhase) bool {
	timing.mu.Lock()
	defer timing.mu.Unlock()
	if phase == timing.phase {
		return false
	}
	now := time.Now()
	timing.finishPhaseLocked(now)
	timing.phase = phase
	timing.phaseStarted = now
	return true
}

func (timing *requestPreparationTiming) snapshot(now time.Time) (string, time.Duration, time.Duration) {
	timing.mu.Lock()
	defer timing.mu.Unlock()
	waa := timing.waa
	responseHeader := timing.responseHeader
	elapsed := now.Sub(timing.phaseStarted)
	switch timing.phase {
	case aistudio.RequestPhasePreparingWAA:
		waa += elapsed
	case aistudio.RequestPhaseSendingUpstream:
		responseHeader += elapsed
	}
	current := "流已建立"
	switch timing.phase {
	case aistudio.RequestPhasePreparingWAA:
		current = "WAA proof"
	case aistudio.RequestPhaseSendingUpstream:
		current = "等待上游响应头"
	}
	return current, waa, responseHeader
}

func (timing *requestPreparationTiming) finishPhaseLocked(now time.Time) {
	elapsed := now.Sub(timing.phaseStarted)
	switch timing.phase {
	case aistudio.RequestPhasePreparingWAA:
		timing.waa += elapsed
	case aistudio.RequestPhaseSendingUpstream:
		timing.responseHeader += elapsed
	}
}

func (activity *upstreamActivity) observe(count int) {
	if count <= 0 {
		return
	}
	activity.lastMono.Store(int64(time.Since(activityEpoch)) + 1)
	activity.bytes.Add(int64(count))
}

// touch 记一次没有字节的上游进展（long- 自动续写的下一轮准备 WAA proof、等响应头）：首事件后空闲期限从此刻重新计
func (activity *upstreamActivity) touch() {
	if activity == nil {
		return
	}
	activity.lastMono.Store(int64(time.Since(activityEpoch)) + 1)
}

// pause 在 long- 自动续写的一轮结束、决定接着发下一轮时暂停空闲计时：等账号每分钟窗口释放（最长一个窗口）不算上游空闲
func (activity *upstreamActivity) pause() {
	if activity != nil {
		activity.paused.Store(true)
	}
}

// resume 在下一轮开始发送时恢复空闲计时并从此刻重新计：准备 WAA proof、等响应头与首个字节合计仍受首事件后空闲期限约束
func (activity *upstreamActivity) resume() {
	if activity == nil {
		return
	}
	activity.touch()
	activity.paused.Store(false)
}

// sinceLastByte 返回最近一次上游字节距 now 的时间（now 应来自 time.Now()，带单调时钟读数）；还没有字节时 ok 为假
func (activity *upstreamActivity) sinceLastByte(now time.Time) (time.Duration, bool) {
	if activity == nil {
		return 0, false
	}
	last := activity.lastMono.Load()
	if last == 0 {
		return 0, false
	}
	return now.Sub(activityEpoch) - time.Duration(last-1), true
}

// quietFor 返回上游连续没有活动的时间：从 progress（最近一次收到事件或向下游交付完成）与最近一次上游字节中较晚的一个算起；
// long- 自动续写在两轮之间暂停计时（见 pause）时为 0
func (activity *upstreamActivity) quietFor(now, progress time.Time) time.Duration {
	if activity != nil && activity.paused.Load() {
		return 0
	}
	quiet := now.Sub(progress)
	if since, ok := activity.sinceLastByte(now); ok && since < quiet {
		quiet = since
	}
	return quiet
}

func (activity *upstreamActivity) logFields(now time.Time) string {
	since, ok := activity.sinceLastByte(now)
	if !ok {
		return "网络字节=0"
	}
	return fmt.Sprintf(
		"网络字节=%d | 最近网络=%s",
		activity.bytes.Load(), since.Round(time.Millisecond),
	)
}

// inlineMediaInput 统计规范消息中的内联附件数量和原始大小
func inlineMediaInput(contents []aistudio.Content) (int, int64) {
	count := 0
	var bytes int64
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.InlineData == nil {
				continue
			}
			count++
			bytes += int64(len(part.InlineData.Data))
		}
	}
	return count, bytes
}

// Generate 获取唯一账户并转发规范事件流
func (service *trackedService) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	events, wait, err := service.startGenerate(ctx, request)
	if err != nil || wait == nil {
		return events, err
	}
	if err := wait(); err != nil {
		return nil, err
	}
	return events, nil
}

// startGenerate 开始一次生成并立即返回事件流。被拦截的模型在流式严格模式下还返回 wait：调用方在不持有任何锁时调用它，
// 等到降级判定出结果（判定为降级时返回拒绝错误，见 downgrade_guard.go）
func (service *trackedService) startGenerate(
	ctx context.Context, request aistudio.GenerateRequest,
) (stream <-chan aistudio.Event, waitFn func() error, startErr error) {
	generationStartedAt := time.Now()
	// trace 只在 /trace/ 排查路由的请求上存在，主路由为 nil（所有记录方法都是空操作）
	trace := aistudio.TraceFromContext(ctx)
	// 只有系统提示、没有任何对话消息的请求：OpenAI 等协议允许这样调用，模型会按系统提示直接作答；
	// AI Studio 要求至少一条对话消息，原先这类请求直接失败。这里把系统提示作为唯一的用户消息发送
	if len(request.Contents) == 0 && strings.TrimSpace(request.System) != "" {
		request.Contents = []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: request.System}}}}
		request.System = ""
		trace.Note("请求只有系统提示、没有对话消息：已把系统提示作为用户消息发送")
	}
	trace.AddParameters("客户端请求（协议转换后）", request)
	api.SetAccessLogTarget(ctx, request.Model, "")
	api.SetAccessLogGenerationConfig(ctx, request.Config)
	seedNote := "未发送"
	if request.Config.Seed != nil {
		seedNote = fmt.Sprintf("客户端 %d", *request.Config.Seed)
	}
	if request.Config.Seed != nil && service.ignoreSeed.Load() {
		api.MarkAccessLogSeedIgnored(ctx)
		request.Config.Seed = nil
		seedNote = "未发送"
	}
	// 客户端指定了 seed（且没有按配置忽略）时视为需要可复现，不加随机后缀
	honoredClientSeed := request.Config.Seed != nil
	// 生成参数完全按客户端：客户端没传 seed 时不再自动加随机 seed（网页版也不发 seed），
	// 避免相同请求得到相同回复靠的是随机后缀（见 maybeAddPromptNonce）
	diag := newGenerationDiagnostics(request, seedNote)
	// 模型目录别名换成正式 ID（只查内存索引；发送前同样用它，见下）：客户端用 Nano Banana 3 不含 nano-banana-3 的目录别名请求时，
	// 最大输出下限与随机后缀同样按正式 ID 排除
	canonical := service.canonicalModelFor(ctx, request.Model)
	// 最大输出下限：客户端设得太小时提高（编码时生效，不超过模型上限）；图片、语音等模型不调整。有没有提高、提高到多少要到选中账户后才知道
	// （按它的模型目录；Omni 不套下限），由生成服务发送前报告，访问日志按报告的值写“已提高到”（见 generateWithRetry）
	if floor := service.minOutputTokens.Load(); floor > 0 && randomSeedApplicable(request.Model, request.Config) && !nanoBananaV3Name(canonical) {
		request.MinOutputTokens = floor
	}
	// 输入统计按客户端原始提示词记录，随机后缀不计入
	api.SetAccessLogGenerationInput(ctx, request)
	// 降级判定的对话指纹与输入字数按客户端原始内容计算（随机后缀加在最后一条用户消息的副本上，不改原切片）
	guardContents := request.Contents
	if !nanoBananaV3Name(canonical) && service.maybeAddPromptNonce(&request, diag, honoredClientSeed) {
		api.MarkAccessLogSeedNote(ctx, "已加随机后缀")
		trace.Note("已在最后一条用户消息末尾加入不可见的零宽字符随机后缀，避免上游对相同或相近的请求返回相同回复")
	}
	trace.SetRequestID(request.ID)
	if trace.Active() {
		// 该请求的进度日志同步写进排查记录的时间线，记录结束时自动移除
		requestID := request.ID
		activeTraces.Store(requestID, trace)
		trace.OnFinish(func() { activeTraces.Delete(requestID) })
	}
	// 安全设置中无法识别的类别或阈值跳过并记 WARN（同时写进排查时间线），不返回 400，其余设置照常发送
	if len(request.SafetySettings) > 0 {
		var skipped []string
		request.SafetySettings, skipped = aistudio.NormalizeSafetySettings(request.SafetySettings)
		if len(skipped) > 0 {
			service.requests.logRequestProgress(request.ID, "service", "WARN", "安全设置已跳过无法识别的条目 | "+strings.Join(skipped, "；"))
		}
	}
	// 协议层整理请求时留下的说明（Omni 模型忽略的 stop sequences、按模型选项调整的视频时长等）逐条写进该请求的管理日志；
	// 常规整理（删除 Claude Code 的计费行）按 INFO 写，在偏离客户端要求的调整之前
	for _, note := range request.InfoNotes {
		service.requests.logRequestProgress(request.ID, "service", "INFO", note)
	}
	for _, note := range request.Notes {
		service.requests.logRequestProgress(request.ID, "service", "WARN", note)
	}
	trace.AddParameters("发往上游（seed 与随机后缀处理后）", request)
	trace.SetPrompt(diag.promptHash, request)
	api.StartAccessLog(ctx)
	// 与上面取的是同一个值（这之间不改 request.Model），不再查一次
	request.Model = canonical
	// Interaction 模型（gemini-omni）的 CreateInteractionStream 不带工具：中转与客户端附带的函数（new-api 的 save_memory、delete_memory 等）
	// 与 Google 工具在这里去掉并记一行说明，与停止序列一样不发送。原先函数声明发送前按模型目录校验（Omni 没有 function_declarations），
	// 中文原因被换成通用措辞，经 new-api 的多轮请求对外成了 400 “Request contains an invalid argument.”
	interactionModel := service.pool.InteractionModel(request.Model)
	if note := aistudio.InteractionToolsNote(request.Tools); interactionModel && note != "" {
		request.Tools = aistudio.Tools{}
		trace.Note(note)
		service.requests.logRequestProgress(request.ID, "service", "WARN", note)
	}
	// 工具留在对话历史里的痕迹同样发不出去：CreateInteractionStream 的 step 只接受文本、图片与视频。同一段对话先用其他模型调用过函数
	// （new-api、Chatbox 的 save_memory 等）、再切到 Omni 时，历史里的函数调用、函数结果与代码执行改为文本（tool 消息改为用户消息，见
	// aistudio.InteractionToolHistoryAsText），保留上下文并记一行说明；原先选到账号后编码报 “this part type is not supported”，按 400 结束
	if interactionModel {
		contents, converted := aistudio.InteractionToolHistoryAsText(request.Contents)
		request.Contents = contents
		if converted > 0 {
			note := aistudio.InteractionToolHistoryNote(converted)
			trace.Note(note)
			service.requests.logRequestProgress(request.ID, "service", "WARN", note)
		}
	}
	// 抗截断观测（见 docs/anti-truncation.md 3.17）：客户端是否要求流式与请求形态标志（只有标志，不含命中的文字）写进访问日志；
	// 请求标志同时写进中断记录的日志行（见 generateWithRetry）。在按开关清除 long- 标记之前取，long 标志记的是请求带的前缀
	api.SetAccessLogStream(ctx, request.Stream)
	diag.requestFlags = strings.Join(aistudio.RequestFlags(request, aistudio.RequestFlagOptions{
		Full: request.FullOutput || request.Alias != nil && request.Alias.Full,
	}), ",")
	api.SetAccessLogRequestFlags(ctx, diag.requestFlags)
	// 模型名带 long-、full- 前缀（协议层已解析并去掉前缀）：按开关与模型决定是否自动续写与一次性交付，不续写时写一行说明（见 long_output.go）
	service.prepareAntiTruncation(&request)
	// 自动打开内置工具（docs/auto-tools.md 2.2）：设置每个请求取一份，off（含没有应用过设置）时 request.AutoTools 保持 nil
	service.prepareAutoTools(&request)
	// 选号前就能判断的参数错误直接返回 400，不占用账号：既没有系统提示也没有对话内容（例如消息全被过滤掉），
	// 工具选择本身不成立（指定了未声明的函数、要求调用却没有工具），停止序列超限，或媒体分辨率不是可用的枚举名
	var invalid error
	if len(request.Contents) == 0 {
		invalid = fmt.Errorf("%w: 请求没有系统提示或对话内容", aistudio.ErrInvalidArgument)
	} else if err := aistudio.ValidateToolChoice(request.Tools); err != nil {
		invalid = fmt.Errorf("%w: %v", aistudio.ErrInvalidArgument, err)
	} else if err := aistudio.ValidateStopSequences(request.Config.StopSequences); err != nil {
		invalid = fmt.Errorf("%w: %v", aistudio.ErrInvalidArgument, err)
	} else if err := aistudio.ValidateMediaResolution(request.Config.MediaResolution); err != nil {
		invalid = fmt.Errorf("%w: %v", aistudio.ErrInvalidArgument, err)
	} else if interactionModel {
		// Interaction 模型（gemini-omni）只接受内联图片与上传到账号 Drive 的附件：外部地址的图片与视频（http(s) 链接、YouTube 链接）不替客户端下载，
		// 按 400 返回英文说明（原先选号、发送后才由编码报错，换成通用措辞）
		invalid = aistudio.InteractionExternalMediaError(request.Contents)
	}
	if invalid != nil {
		api.SetAccessLogError(ctx, invalid)
		service.requests.start(ctx, request, func() {})
		service.requests.finish(request.ID, "failed", invalid)
		return nil, nil, invalid
	}
	// 降级判定：被拦截的模型准备判定；同一段对话近期被判定为降级、且当时的消息原样都在时，发送前直接拒绝（不换号重试）
	gate, remembered := service.prepareDowngradeGate(ctx, request, guardContents)
	if remembered != nil {
		api.SetAccessLogError(ctx, remembered)
		service.requests.start(ctx, request, func() {})
		service.recordDowngradeDecision(ctx, request.ID, "", request.Model, remembered.Decision, true)
		service.requests.finish(request.ID, "failed", remembered)
		return nil, nil, remembered
	}
	requestCtx, cancel, err := service.generateRequestContext(ctx)
	if err != nil {
		api.SetAccessLogError(ctx, err)
		service.requests.start(ctx, request, func() {})
		service.requests.finish(request.ID, "failed", err)
		return nil, nil, err
	}
	service.requests.start(ctx, request, cancel)
	// 登记之后的步骤（文件资源刷新、开始降级判定）panic 时：取消请求并转成错误返回（协议层按 500 返回），没交给 generateWithRetry 时
	// 按失败结束登记，不留下一条一直“进行中”的请求登记、不泄漏请求上下文；已交给它时它在请求取消后自己结束登记
	handedOff := false
	defer func() {
		value := recover()
		if value == nil {
			return
		}
		startErr = service.recoveredPanic(request.ID, "service", "开始生成", value)
		stream, waitFn = nil, nil
		cancel()
		if !handedOff {
			api.SetAccessLogError(requestCtx, startErr)
			service.requests.finish(request.ID, "failed", startErr)
		}
	}()
	if hook := startGeneratePanicHook.Load(); hook != nil {
		(*hook)(request.ID)
	}
	resourceID, err := service.pool.ResourceIDForContents(requestCtx, request.Contents)
	if err != nil {
		// 文件资源刷新属于首事件前：期限到期时同样标明是本服务的首事件前期限
		if cut, ok := generateContextFrom(requestCtx).startDeadlineError(err, "文件资源刷新"); ok {
			err = cut
		}
		err = endedRequestError(requestCtx, err)
		api.SetAccessLogError(requestCtx, err)
		cancel()
		service.requests.finish(request.ID, finalRequestState(err), err)
		return nil, nil, err
	}
	events := make(chan aistudio.Event, 8)
	diag.downgrade = gate
	go service.generateWithRetry(ctx, requestCtx, cancel, generationStartedAt, request, resourceID, events, diag)
	handedOff = true
	if gate == nil {
		return events, nil, nil
	}
	guarded, wait := gate.start(ctx, cancel, events)
	return guarded, wait, nil
}

// selectionFailureHook 非空时 generateWithRetry 每次选号前以这次的选择条件调用它，返回非空错误时按这次选号以该错误失败处理（不取租约）。
// 只供包内测试模拟“选号没有候选、逐个账户核对还有候选”（见 omni_selection_test.go），不改动账户池与候选索引
var selectionFailureHook atomic.Pointer[func(aistudio.AccountSelection) error]

// omniSelectionNote 为 Omni（Interaction 模型）的请求取得租约时写进请求进度的临时诊断：这次选号的条件与所用候选集在候选索引里的概况
// （aistudio.CandidateIndexSummary，只读）。线上只带图片的 Omni 请求同一秒以“没有符合条件的账户”结束、纯文字请求正常，选号条件与内容无关，
// 根因未查明：成功的请求也写这一行，与失败请求的“选号没有候选”核对摘要对照（同一秒内先后各发一次文字与图片请求）
func omniSelectionNote(selection aistudio.AccountSelection, index aistudio.CandidateIndexSummary) string {
	return fmt.Sprintf("Omni 选号诊断（临时） | 条件=%s | 限定=%d | 排除=%d | 候选索引=%s",
		aistudio.SelectionFlagsText(selection), len(selection.AllowedAccountIDs), len(selection.ExcludedAccountIDs), index.Text())
}

func (service *trackedService) generateWithRetry(
	clientCtx context.Context,
	requestCtx context.Context,
	cancel context.CancelFunc,
	generationStartedAt time.Time,
	request aistudio.GenerateRequest,
	resourceID string,
	destination chan<- aistudio.Event,
	diag *generationDiagnostics,
) {
	// 候选全部冷却时的排队整个请求累计不超过 cooldownQueueLimit（换号重试与 MODEL_FALLBACKS 改用的目标模型共用），最早恢复晚于请求期限时
	// 不等（见 cooling_wait.go）
	requestCtx = withRequestCoolingWait(requestCtx)
	// 中断记录（见 aistudio/interrupt_record.go）每个请求一份，换号的各次尝试与 MODEL_FALLBACKS 改用的目标模型共用：每记一段就写进访问日志
	// （账本 interrupts 列与 request.finished），在交出终态之前已经写好
	flags := ""
	if diag != nil {
		flags = diag.requestFlags
	}
	accessCtx := requestCtx
	record := aistudio.NewInterruptRecord(flags, func(text string) {
		api.SetAccessLogInterrupts(accessCtx, text)
	})
	// 生成服务决定用 full- 的工具包裹时请求形态标志补上 wrap（选号之后才知道），同样写进访问日志（账本 req_flags 列与 request.finished）
	record.OnFlags(func(flags string) {
		api.SetAccessLogRequestFlags(accessCtx, flags)
	})
	requestCtx = aistudio.ContextWithInterruptRecord(requestCtx, record)
	// 抗截断的同因护栏（同样的原因反复出现就停、是否加过工具说明，见 aistudio/same_cause.go）每个请求一份，在这里建：generateForModel
	// 每次运行（MODEL_FALLBACKS 改用的目标模型等）都会再进一次，放在那里会各自从头计。护栏只对抗截断范围内的请求起作用；普通请求只用它给
	// 每请求一行的日志去重（最大输出截到单轮上限，见 aistudio/output_limit.go）
	requestCtx = aistudio.ContextWithSameCauseGuard(requestCtx, aistudio.NewSameCauseGuard())
	// 每次尝试发送前报告最大输出采用的实际值（被下限提高，按官网分段时被封顶，或 long-、full- 请求的总上限；都没有时为 0），访问日志按最后一次尝试写“已提高到”“已封顶到”
	requestCtx = aistudio.ContextWithAdjustedOutputObserver(requestCtx, func(adjusted int64) {
		api.SetAccessLogMaxOutputAdjusted(accessCtx, adjusted)
	})
	// 自动打开内置工具的每请求状态（兜底打开过的工具、每请求一行的日志、停用，见 aistudio/auto_tools.go）同样每个请求一份，换号与改用其他模型共用；
	// 只有 request.AutoTools 不为 nil（AUTO_BUILTIN_TOOLS 不是 off）的请求读写它
	requestCtx = aistudio.ContextWithAutoToolState(requestCtx, aistudio.NewAutoToolState())
	// ABNORMAL_FINISH_ERROR 每个请求开始时读一次（保存后下一个请求立即按新值），Gemini 原生接口保留结束原因（见 abnormal_finish.go）
	if diag != nil {
		diag.abnormalFinish = service.abnormalFinishError.Load() && !request.KeepAbnormalFinish
	}
	// 首个事件之前的等待状态（响应头扣住、占位与再来一轮，见 pool_wait.go）每个请求一份；请求结束时归还占位
	requestCtx, release := service.withPoolWait(requestCtx, clientCtx, request)
	defer release()
	for service.generateForModel(clientCtx, requestCtx, cancel, generationStartedAt, request, resourceID, destination, diag, nil, nil) {
		// 工具续调，或响应头已写出、还没有交出任何事件：等过之后用同一个模型再来一轮。在这里循环而不是在里面调用自己：轮数只受占位与期限限制时调用栈不加深
	}
}

// generateForModel 按请求的模型选号、排队与换号重试，成功时交给 forwardEvents 转发事件流，失败时以错误结束请求。以额度类错误结束、
// 还没有交出任何事件时可能改用其他模型（MODEL_FALLBACKS，见 model_fallback.go）：按目标模型的请求再调用一次自己，fallback 为改用进度
// （源模型的运行为 nil）。long- 已交出后某一轮因 429/401 交出续写状态时同样再调用一次自己（续写运行，relay 为交给它的续写状态与计数，
// 见 resume_switch.go；普通运行为 nil）。返回真为还没有交出任何事件，这一轮以号池侧的原因结束，请求的响应头已写出或是工具续调，等过之后按源模型的
// 请求再来一轮（见 pool_wait.go）：请求还没有结束，由 generateWithRetry 再调用一次；改用其他模型与续写运行的返回值原样传出
func (service *trackedService) generateForModel(
	clientCtx context.Context,
	requestCtx context.Context,
	cancel context.CancelFunc,
	generationStartedAt time.Time,
	request aistudio.GenerateRequest,
	resourceID string,
	destination chan<- aistudio.Event,
	diag *generationDiagnostics,
	fallback *modelFallbackRun,
	relay *longRelay,
) (rerun bool) {
	// entry 为这次运行入口时的请求：改用其他模型时按它整理目标模型的请求（下面的循环会改写 request 的内容与账户）
	entry := request
	trace := aistudio.TraceFromContext(requestCtx)
	if fallback == nil && relay == nil {
		// 历史里有之前额度用完改用其他模型时由别的模型签发的思考签名（源模型恢复后的下一轮等）：发给这个模型前换成占位值或去掉，
		// 不把目标模型的签名发给源模型（见 model_fallback.go）；entry 保留原样，这次再改用时目标模型自己的签名照常保留
		if contents, replaced, issuers := service.fallbackSignatures.foreign(request.Contents, request.Model); replaced > 0 {
			request.Contents = contents
			note := fmt.Sprintf("历史里的 %d 个思考签名是额度用完改用其他模型时由 %s 签发的，发给 %s 前换成跳过校验的占位值或去掉",
				replaced, strings.Join(issuers, "、"), strings.TrimPrefix(request.Model, "models/"))
			trace.Note(note)
			service.requests.logRequestProgress(request.ID, "service", "WARN", note)
		}
	}
	// regenerations 为本请求剩余的同账号重新生成次数（客户端还没收到内容时，见 aistudio/regenerate.go），各次尝试共用：换号后不再各来一轮。
	// regenerationsBefore 为当前这次尝试开始前已经用掉的次数（ABNORMAL_FINISH_ERROR 的共生成次数只计交出结果的那次尝试）
	regenerations := aistudio.NewRegenerationBudget()
	regenerationsBefore := 0
	// 解码上游响应时的容错（跳过空帧、取缺省枚举、丢掉读不出的引用等）同一种每个请求只写一行运行日志与排查记录，各次尝试共用
	requestCtx = aistudio.ContextWithDecodeTolerance(requestCtx, request.ID)
	var lease *aistudio.AccountLease
	var source <-chan aistudio.Event
	// finishAttempt 为成功尝试的上下文取消函数，事件流转发结束后调用
	var finishAttempt context.CancelCauseFunc
	var temporaryCopies *aistudio.TemporaryFileCopies
	// forwarding 为已交给 forwardEvents：它一进入就注册了自己的恢复与清理，负责释放租约并关闭事件流
	forwarding := false
	// overload 为这次运行的模型过载状态（见 overload_run.go，入口判断时建立）；功能关闭时为 nil，下面的调用都不做任何事
	var overload *overloadRun
	// probe 为这次运行的额度试探状态（见 quota_probe_run.go，选号之前建立）；功能关闭时为 nil，下面的调用都不做任何事
	var probe *quotaProbeRun
	defer func() {
		value := recover()
		if value == nil {
			return
		}
		if forwarding {
			// 只有 forwardEvents 自己的清理里再 panic 才会到这里：记下后返回，不让进程退出
			_ = service.recoveredPanic(request.ID, "service", "转发结束后清理", value)
			return
		}
		// 换号重试中 panic：把错误交给协议层，取消请求并限时读完这次尝试的事件流后释放持有的租约（与正常路径先读完再释放的顺序相同），
		// 清理临时文件副本，按失败结束本请求，不让进程退出
		err := service.recoveredPanic(request.ID, "service", "生成重试", value)
		overload.settle("生成重试 panic")
		// 额度试探：这次运行占着的名额立即放开（没有额度证据），不等兜底上限
		probe.settle("生成重试 panic")
		api.SetAccessLogError(requestCtx, err)
		select {
		case destination <- aistudio.Event{Kind: aistudio.EventError, Err: err}:
		case <-clientCtx.Done():
		}
		cancel()
		if finishAttempt != nil {
			finishAttempt(err)
		}
		if !drainAttemptEvents(source, attemptDrainTimeout) {
			service.requests.logRequestProgress(request.ID, "service", "WARN", "生成重试 panic 后上游事件流未及时结束")
		}
		if lease != nil {
			_ = lease.Release()
		}
		if temporaryCopies != nil {
			_ = temporaryCopies.Cleanup()
		}
		service.requests.finish(request.ID, "failed", err)
		close(destination)
	}()
	// scope 为请求可以使用的号池：换号、文件复制与通道回退都只在这个号池内进行
	scope := aistudio.PoolScopeFromContext(requestCtx)
	// phase 为生成请求的上下文（见 generate_context.go）；测试直接传普通 context 时为 nil，各方法按原来的整段期限处理
	phase := generateContextFrom(requestCtx)
	// full- 请求（生成服务扣住整篇回复）：扣住期间到期时第一轮登记的结束函数同样调用（按目标模型重新判断后的标记，见 generateContext.setFullOutput）
	phase.setFullOutput(request.FullOutput)
	// 自动打开内置工具的观察器扣住思考时（docs/auto-tools.md 5.3）扣住期间到期的错误文本换掉“等待工具调用”的说法（off 时不变）
	phase.setAutoToolsHold(autoToolsHolding(request))
	// startCutWhere 为首事件前期限在某次尝试中到期时那次尝试停在哪一步（写进最终错误，见 startDeadlineError）；
	// startCutBetween 为期限在两次尝试之间的等待（换号退避、限流换号前等待）中到期，startCutWhere 为那段等待，
	// 这时 err 是上一次尝试的错误（见 betweenAttemptsDeadlineError）
	startCutWhere, startCutBetween := "", false
	maxAttempts := 1
	requestedAccountID := strings.TrimSpace(request.AccountID)
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	unbound := requestedAccountID == "" && resourceID == ""
	fileBound := requestedAccountID == "" && resourceID != ""
	// 模型过载刹车（OVERLOAD_RETRY、OVERLOAD_PAUSE 不全为 0，见 overload_guard.go）：请求号池能用到的分区对该模型都在刹车中时，在选号之前
	// 拒绝（503，没有发往上游，下面不选号、不排队、不准备附件，按原有的结束分支返回）或领试探票；排查请求与指定账号的请求不拦截、只计入观测
	overload = service.overloadGuard().admit(scope, modelID, request.ID, trace != nil || requestedAccountID != "")
	// schedulable 为号池内可调度的账户数（补充池的换号上限用，见下文 borrowPlan）
	schedulable := 0
	if unbound || fileBound {
		_, eligible := service.pool.EnabledAccountsIn(scope)
		if eligible > 1 {
			maxAttempts = eligible
		}
		schedulable = eligible
	}
	var first aistudio.Event
	var activity *upstreamActivity
	// firstHeldAt 为交出回复的那次发送扣住第一个上游事件的时刻（工具约束要求必须调用，见 firstEventDeadline.heldAt），没有扣住时为零值；
	// firstReplyHeld 为交出回复的那次尝试由生成服务的非流式交出前扣住（见 replyHeld）
	var firstHeldAt time.Time
	firstReplyHeld := false
	var err error
	if overload != nil {
		if rejection := overload.rejection(); rejection != nil {
			err, maxAttempts = rejection, 0
		}
		// 入口判断写进请求时间线（拒绝、领到试探票；改用其他模型的目标被挡下时写记为不可用）；试探与入口时就在收紧中的请求从放行起扣住
		// 流式响应头
		overloadRequestID := request.ID
		// long- 的续写运行：响应头早已写出，不扣住（被刹车拒绝时交出已写内容，不返回 503）。原请求是 MODEL_FALLBACKS 改用过来的目标模型时续写运行
		// 照样带着改用进度（fallback，尝试记录据此记模型），但它被挡下不是“目标不可用”（不再试下一个目标，交出已写内容），不按目标模型的口径写
		overload.fallbackTarget = fallback != nil && relay == nil
		overload.resumeRun = relay != nil
		streamHold := aistudio.StreamStartHoldFromContext(clientCtx)
		if relay != nil {
			streamHold = nil
		}
		overload.attach(streamHold, func(source string, level string, message string) {
			trace.Note(message)
			service.requests.logRequestProgress(overloadRequestID, source, level, message)
		})
	}
	originalContents := request.Contents
	// interactionModel：Interaction 模型（gemini-omni，见 aistudio.InteractionModel）的请求带内联附件（没有内联附件时不查模型，与原先相同）。
	// 能内联的图片（PNG、JPEG、WebP、HEIC、HEIF、BMP、TIFF，按文件头识别）照官网原字节内联发送（Content field 2，不经 Drive）：选号前把 GIF
	// 首帧转成 PNG（用户附件、会移到用户 step 的模型历史图片、从本服务链接恢复的图片都算，见 aistudio.PrepareInteractionImages），结果写进
	// 请求进度；不能内联的图片与视频、音频、文档等文件一样要先上传 Drive。转换只在等转换名额时请求结束才失败，按请求的 ctx 错误结束
	inlineCount, _ := inlineMediaInput(originalContents)
	interactionModel := inlineCount > 0 && service.pool.InteractionModel(modelID)
	imageHint := ""
	if interactionModel && err == nil {
		prepared, report, prepareErr := aistudio.PrepareInteractionImages(requestCtx, originalContents)
		if prepareErr != nil {
			err = prepareErr
			maxAttempts = 0
		} else {
			originalContents, imageHint = prepared, report.Hint
			for _, note := range interactionImageNotes(report) {
				trace.Note(note.text)
				service.requests.logRequestProgress(request.ID, "service", note.level, note.text)
			}
		}
	}
	// driveRequired：Interaction 模型的请求带需要 Drive 的内联附件（视频、音频、文档等文件与不能内联的图片，含会移到用户 step 的模型历史媒体，
	// 见 aistudio.InteractionDriveMedia）：这些附件要先上传到账号的 Drive 再以文件引用发送（官网发送视频同样先传 Drive），没有 Drive 授权的
	// 账号发不出去。不固定账号的选号按 Drive 状态安排（见 drive_select.go 与下文 Drive 选号）；取得租约后附件仍是 inline data 时不调用
	// Generate、换号（见下文 driveMissing）。只有能内联的图片（含转成 PNG 的 GIF）的 Omni 请求与纯文本请求一样选号，其他模型不受影响。
	// driveMissed 为本请求因账号没有 Drive 授权换掉的账号数
	driveCount, _ := interactionDriveMediaInput(originalContents)
	driveRequired := interactionModel && driveCount > 0
	// borrowPlan 为补充池（EXTRA_POOL）的借用计划（见 extra_select.go）：不固定账户、不引用文件或视频、不需要 Drive、不在降级判定中的请求可以借用，
	// 选号上下文带上它，acquireLease 据此借用。请求开始时补充池开启时换号上限计入可借出的补充池 Worker（不超过每请求换号硬上限）；
	// 补充池关闭时只有这一次分配，各处判断都为假
	// 模型过载的试探只在请求号池自己的分区里试（试探票按分区），不借补充池
	borrowPlan := service.newExtraPlan(requestCtx, scope, modelID, unbound && !driveRequired && diag.guard() == nil && !overload.isProbe())
	if maxAttempts > 0 {
		maxAttempts = borrowPlan.attemptCeiling(maxAttempts, schedulable)
	}
	drive := newDriveSelection(service.service, originalContents, request.Config.VideoConfig)
	drive.imageHint = imageHint
	driveMissed := 0
	// fallBackToLinks：需要 Drive 只是因为从本服务媒体链接恢复出来的历史媒体（drive.restoredOnly），号池里却没有可用的 Drive 授权账号
	// （候选里没有本请求还能试的可用或未知账号、换满每请求换号硬上限、指定账号没有授权；只恢复出图片时另有限时取不到）时，把这些需要 Drive 的
	// 恢复媒体换回链接文本（与恢复之前相同；能内联的图片不动），之后按普通请求选号与发送，不让原先能成功的多轮对话返回 400 或 503；
	// 客户端自己带的附件与指定了视频任务的请求照常按需要 Drive 授权处理。why 为原因，写进请求进度
	fallBackToLinks := func(why string) {
		contents, replaced := restoredMediaAsLinks(originalContents)
		originalContents = contents
		driveRequired = false
		note := restoredFallbackNote(replaced, why)
		trace.Note(note)
		service.requests.logRequestProgress(request.ID, "service", "WARN", note)
	}
	attempted := make(map[string]struct{}, maxAttempts)
	// tried 为本请求取得过租约的不同账号（每请求换号硬上限 generateSwitchCeiling，见 quota_switch.go）：单独维护，
	// 不受 attempted 的删除（同账号换通道、Worker 重建后重放、回到原账号）与 maxAttempts 的补偿影响
	tried := make(map[string]struct{}, generateSwitchCeiling)
	recoveredWorker := make(map[string]struct{})
	recoveryAccountID := ""
	copyFiles := false
	// buildOnly：Playground 返回输入 token 超过上限后，后续尝试只走 Build 通道
	buildOnly := false
	// inputLimitErr 为最近一次"输入 token 超过上限"的上游错误：为它安排的再试（改走 Build、改用更高权益账号）没有立即可用的账号时
	// 按这个错误结束，不排队等待，也不换成限流返回；immediateRetry 让下一次选号不等待；tierRetryAccountIDs 限定下一次选号的账号；
	// tierRetried 保证更高权益账号只试一次
	var inputLimitErr error
	var tierRetryAccountIDs []string
	immediateRetry, tierRetried := false, false
	// buildDisabledErr 为本请求在 Build 上遇到的 PROXY_GENERATION_DISABLED（官网停用了 Build 通道的生成，见 build_pause.go）：
	// 之后只能经 Build 处理（输入超过 Playground 上限、只能经 Build 调用的模型）却没有可用的 Build 账号时，按 Build 不可用的清楚错误结束，
	// 不把这个 400 原文交给客户端
	var buildDisabledErr error
	// playgroundCapErr 为改走 Build 时（buildOnly 置为真）Playground 返回的账号输入上限错误：之后的尝试在 Build 上以其他原因失败时
	// inputLimitErr 会被清空，而 Build 暂停后按“输入超过 Playground 上限”结束（400）时仍要写出上限数值，判断与取上限都用它，不清空
	var playgroundCapErr error
	// preferPlaygroundAfterBuild：本请求已在 Build 上遇到 PROXY_GENERATION_DISABLED，之后的尝试每个账号先 Playground（只调整顺序，
	// Playground 接不了的模型仍可用其他账号的 Build），不在其他账号的 Build 上再白试一次
	preferPlaygroundAfterBuild := false
	// playgroundQuota 为本请求在各账号的 Playground 上遇到的额度 429（同一账号取最后一次，见 recentPlaygroundQuota）：之后同账号改走 Build
	// 又遇到 PROXY_GENERATION_DISABLED 时，冷却很快结束的账号不放回候选，与只启用 Playground 时一样不在同账号上等它恢复再试
	var playgroundQuota map[string]recentPlaygroundQuota
	// noCandidate 为最近一次选号失败时、不固定账户的选号没有候选（aistudio.NoCandidateFailure）的核对结果（见 aistudio.NoCandidateReport）：
	// 请求以这个错误结束时按它写原因摘要并决定对外状态（循环后的 NoServingAccountError）；指定账户、绑定文件的选号不核对，照原来的错误返回。
	// 只在这次没有候选会成为请求的最终错误时核对（之前没有失败的尝试，err 为空）：换号用尽、输入超限后的再试等情况下请求按之前的错误结束，
	// 核对结果用不上，不在账户池锁内遍历全部账户；之后取得租约时清空，不拿旧的核对结果包装后面尝试的错误。
	// noCandidateRechecked 保证“逐个账户核对还有候选”时的重试选号只做一次
	var noCandidate *aistudio.NoCandidateReport
	noCandidateRechecked := false
	// planLearnedErr 为上一次尝试的错误、它在“订阅不含此模型”上写下了试用档记录（见 plan_limits.go 的 applyPlanLimited）：之后的选号没有候选时
	// 同样核对，入口里已没有可派的号（模型不在列）时按 404 结束，不把这次 403 当结果（见下文 planEnd）。取得租约时清空
	var planLearnedErr error
	// omniDiagnostic：Interaction 模型（gemini-omni）的请求，取得租约时写一行临时诊断（见 omniSelectionNote），文字与带图请求都写
	omniDiagnostic := interactionModel || inlineCount == 0 && service.pool.InteractionModel(modelID)
	// longBuildNoted：long-、full- 请求的某次尝试经 Build 通道发送的说明已写过，换号后再经 Build 时不重复写；
	// longNotes 为 long- 请求在各次尝试之间共用的日志去重（不续写的原因一个请求最多写一次，见 long_output.go）
	longBuildNoted := false
	longNotes := &longOutputNotes{}
	// resume 为救援换号交出的续写状态（第 7 步，docs/anti-truncation.md 3.12.2 full- 部分，见 aistudio/resume.go）：full- 请求扣住期间已得到可见正文后
	// 某一轮因 429（额度类）、401 或发出前被由 429 写入的额度类冷却拦下，生成服务交出 *aistudio.ResumableError，之后的尝试都带着它（挂在
	// request.Resume 上，每次尝试开头恢复 request.Contents 不影响它）、一律限定 Playground；循环以错误结束而带着它时按失败方式交出已写内容（见
	// finishResumeState）。每次尝试按 resumeSwitchAllowed 设置请求允许救援换号（3.12.4）；resumeSwitch 为交出续写状态、还没写“救援换号”那一行的
	// 换号（新账号要等选到后才知道），resumeFrom 为它的原账号；resumeLabel 为最后一个出过字的账号（换不成时账本与访问日志的目标账号），resumeChannel 为
	// 它的通道（回复指纹按它记）。long- 的续写运行（relay 不为 nil）从一开始就带着交给它的续写状态（见循环前的设置）
	var resume *aistudio.ResumeState
	var resumeSwitch *aistudio.ResumableError
	resumeFrom, resumeLabel, resumeChannel := "", "", ""
	// resumeHeldAt 为第一次交出续写状态的那次尝试扣住第一个上游事件的时刻（换号接着写完时请求日志的生成速度从它起算，见 firstHeldAt）
	var resumeHeldAt time.Time
	pauses := service.buildPauses()
	// authFailures：本请求遇到的登录失效（上游 401 / Code 16、登录页跳转）次数，超过 authFailureSwitchLimit 次换号后不再换号
	authFailures := 0
	// imageDenials：带内联图片的 Interaction 请求被上游以 403 拒绝的次数（见 omni_image_binding.go），到 imageDeniedLimit 不再换号；
	// imageDeniedErr 为最近一次这样的上游错误，imageDeniedImages、imageDeniedBinding 为那次尝试的图片数与 OMNI_IMAGE_BINDING：
	// 请求以它结束时按 aistudio.InteractionImageRejectedError 对外返回。imageDeniedEnded 为最近一次写的带图 403 日志已写明不再换号：
	// 写的是“换一个账户再试”却没有换到其他账户就以这个 403 结束时，循环后补写一行（imageDeniedEndNote）
	imageDenials, imageDeniedLimit := 0, imageDeniedLimitFor(unbound || fileBound)
	var imageDeniedErr error
	imageDeniedImages, imageDeniedBinding, imageDeniedEnded := 0, false, false
	// imageDeniedSwitching：带图 403 的日志写了“换一个账户再试”，之后还没有尝试真正到达上游（见 attemptReachedUpstream）。请求级标志，
	// 不看 err：中间取得了新租约、却没有向上游发出（账号没有 Drive 授权、发出前已冷却、准备 WAA proof 等发出前的本地步骤失败、
	// 文件复制或附件上传失败等）时 err 已是那次的错误，仍算没有换到其他账户（准备 proof 失败、Worker 重建后在那个账号重放时同样如此）。
	// 之后某次尝试真正到达上游并以别的结果结束（成功、5xx、额度 429 等）时清除，之后照原规则
	imageDeniedSwitching := false
	// imageDeniedPending：带图 403 写了“换一个账户再试”、还没有换到真正发出请求的账户，请求本身也没有超时或取消。这时换号的选号失败
	// （Drive 选号用尽、主用模型排队超限、其余候选全部冷却、没有候选、额度失败后没有其他可换的账户等）、换号次数用完或到每请求换号硬上限
	// 不按选号错误（号池繁忙 429、需要 Drive 授权 400、额度不足 429 等）或中间那次尝试的错误结束：保留这个 403（keepImageDeniedEnd），
	// 循环后按带图被拒（400）返回并补写一行，原因写进 imageDeniedEndReason。被拒的账户不冷却，按 429 结束时中转重发多半又落到它上面再 403，
	// 客户端一直看不到“去掉图片重试”的说明。能回到没等到关闭的原账号重放、文件所属账号不可用时复制文件再试、Worker 重建后的重放选号失败时换号，
	// 这几种仍照常再试；中间那次尝试本身不可重试的错误（附件过大等）与连续失败上限照原来的错误结束
	imageDeniedPending := func() bool {
		return imageDeniedSwitching && imageDeniedErr != nil && requestCtx.Err() == nil
	}
	imageDeniedEndReason := ""
	// keepImageDeniedEnd 让请求以那次带图 403 结束（循环后的 errors.Is 包装成立），reason 为没有换到其他账户的原因。err 仍是那次 403
	// （可能并入了清理错误）时不动，与原先相同
	keepImageDeniedEnd := func(reason string) {
		imageDeniedEndReason = reason
		if !errors.Is(err, imageDeniedErr) {
			err = imageDeniedErr
		}
	}
	// prefillRetries：本请求因原生续写被拒、本账号又不能马上重发（*aistudio.PrefillRetryError）而再试的次数，见 prefillRetryLimit
	prefillRetries := 0
	// autoToolRetries：本请求因上游拒绝了带自动工具的请求、本账号又不能马上去掉工具重发（*aistudio.AutoToolRetryError）而再试的次数，见 autoToolRetryLimit
	autoToolRetries := 0
	// hardFailures：既没有让账号进入冷却、也不是 Worker 重建或改走 Build 的失败次数（5xx、404、超时、带文件的 403 等；
	// 单模型 403 写入冷却后同样计入，但不退避；没等到同账号关闭失败的 Worker 就换号时同样计入，已经等过，不再退避）。
	// 这类失败往往与请求本身有关，换号次数不再随账号数增长，并在两次之间退避。租约账号在发出前已进入冷却（ErrAccountCoolingDown，
	// 请求没有发到上游）不计入
	hardFailures := 0
	// deferredReset、deferredAccountID 为最近一次没等到关闭失败 Worker 就换号的账号与它的后台关闭（见 worker_reset.go）：
	// 换号找不到可用账号、换号次数用完或到连续失败上限时回到这个账号，等关闭结束后在原账号重放；换号的选号排队时关闭结束、
	// 可以重放就不再排除这个账号，按原来的排队位置重新选号（不固定到它，见下文 errWorkerResetReady 的处理）
	var deferredReset *workerReset
	deferredAccountID := ""
	// 主用模型（按请求的号池取普通列表 PRIMARY_MODELS 或 Ultra 列表 ULTRA_PRIMARY_MODELS，见 primaryPolicyFor）的请求带一份排队预算，
	// 整个请求共用：换号重试不重新计时，失败的尝试与退避都计入截止时间，
	// 截止时间过后只接受立即可用的账号，否则按 429 结束（见 primary_models.go）；其他模型按 OTHER_QUEUE_WAIT 带一份预算
	// （见 other_queue.go），同样整个请求共用，但只计选号里的排队：取得租约之后的尝试、失败处理与换号退避不计入（见 leaveQueue），
	// 关闭（0）时为 nil，原样排队
	// 首个事件之前的等待状态 pw 整个请求一份（见 pool_wait.go）：源模型再来一轮时沿用第一轮的预算与到达序号；带排队上限的运行从开始就扣住流式
	// 响应头，不是指定账号的再挂到预算上（优先、占位与再来一轮）。新问题改用的目标模型与 long- 的续写运行照各自的预算与到达序号，不套用（受保护的请求改用时见 poolWait.forTarget）
	pw := poolWaitFrom(requestCtx)
	createBudget := func() *leaseWaitBudget { return service.requestBudget(modelID, scope) }
	sourceRun := fallback == nil && relay == nil
	var budget *leaseWaitBudget
	if sourceRun {
		budget = pw.requestBudget(createBudget)
		if budget != nil && budget.limit > 0 {
			pw.pin()
			if requestedAccountID == "" {
				pw.attach(budget)
			}
		}
	} else {
		budget = createBudget()
	}
	// targetWait 为改用的目标模型这次运行的等待状态（见 poolWait.forTarget）：工具续调与响应头已写出的请求在目标模型上同样受保护；其余为 nil
	var targetWait *poolWait
	if fallback != nil && relay == nil && requestedAccountID == "" {
		targetWait = pw.forTarget(modelID, budget)
		defer targetWait.release()
	}
	// runWait 为这次运行选号时用的等待状态（目标模型的运行另有一份时用它）
	runWait := cmp.Or(targetWait, pw)
	// returnToDeferred 在请求不能再换号时（why 为原因，reason 为写进进度的错误）回到 deferredReset 的原账号：一直等后台关闭结束，
	// 能重放时安排下一次尝试在原账号重放（replay）；请求在等待中超时或被取消时把 err 换成带等待原因的 ctx 错误（ended，504/499 映射不变，
	// 原先丢掉 ctx 错误、按上次的 Code 5 失败对外 502）；没有要等的原账号、请求已结束、后台放弃或关闭出错时两者都为 false，按原来的错误结束
	returnToDeferred := func(why string, reason error) (replay bool, ended bool) {
		if deferredReset == nil || !deferredReset.awaitable() || requestCtx.Err() != nil {
			return false, false
		}
		pending, accountID := deferredReset, deferredAccountID
		deferredReset, deferredAccountID = nil, ""
		trace.Note(why + "，回到原账号等待 Worker 恢复: " + reason.Error())
		service.requests.logRequestProgress(request.ID, "service", "WARN",
			why+"，回到原账号等待 Worker 恢复后重放 | 原因="+progressReason(reason))
		waitStartedAt := time.Now()
		// 等原账号关闭失败的 Worker 不是因容量原因排队：其他模型的排队预算不计这段时间。尝试失败后回到这里时这一段在取得租约时
		// 已经开始（到下一次选号才结束）；在选号里回到这里时（换号没有可用账号、Drive 选号用尽）由这里开始与结束
		left := budget.leaveQueue()
		finished, waitErr := pending.wait(requestCtx, workerResetWaitUnbounded)
		if left {
			budget.rejoinQueue()
		}
		if waitErr != nil {
			err = workerResetWaitEnded(err, waitErr, time.Since(waitStartedAt))
			return false, true
		}
		if !finished || !pending.replayable() {
			return false, false
		}
		recoveryAccountID = accountID
		delete(attempted, accountID)
		maxAttempts++
		return true, false
	}
	// 额度失败计入换号上限（见 quota_switch.go 与 primary_models.go）：不固定账号与文件绑定的请求额度失败分两类计数（每日类、限流类，
	// 见 quotaSwitchPolicy.classOf），两类都不计入连续失败上限、不退避；某类额度失败超过它的换号上限，或额度失败后换号没有已启动的 Worker、
	// 其余候选全部冷却、没有其他可换的账号时按 PrimaryQuotaError 结束。Ultra 主用模型（ULTRA_PRIMARY_MODELS）沿用原规则：
	// 租约账号在发出前只是短暂冷却时不算额度失败（见 coolingDownLong），候选全部冷却时立即返回（failFast）。指定账号的请求不计数
	policy := service.quotaPolicyFor(budget, unbound || fileBound || budget.failFastOnQuota())
	failFast := policy.ultra
	// 额度试探（QUOTA_PROBE_LIMIT，见 quota_probe.go）：按（请求号池，模型）记每日类额度失败与成功；学习期内为该模型冷启动的选号先过闸门
	// （见 acquireLease）。排查请求与指定账号的请求不受限、观测照常；时间线写进请求进度与排查记录。功能关闭或模型为空时为 nil
	// 功能关闭时不建运行，也不建写时间线的闭包（闭包会逃逸到堆上）
	if guard := service.quotaProbeGuard(); guard.limitValue() > 0 {
		probeRequestID := request.ID
		probe = guard.begin(scope, modelID, request.ID, trace != nil || requestedAccountID != "",
			func(level string, message string) {
				trace.Note(message)
				service.requests.logRequestProgress(probeRequestID, "service", level, message)
			})
	}
	// meta 为构造额度不足错误的请求信息；accounts 在结束时按 tried 填
	meta := quotaFailureMeta{modelID: modelID, pool: scope, startedAt: generationStartedAt}
	// 流式请求：自己现场冷启动时推迟写出响应头，启动结束后才遇到的额度不足仍以 429 返回（见 holdStreamStart）。long- 的续写运行不再结算：
	// 响应头早已写出（API 层只在等首个事件时看这份记录，之后的延长与扣住都不起作用），续写运行也不现场冷启动
	if relay == nil {
		budget.holdStreamStart(aistudio.StreamStartHoldFromContext(clientCtx))
	}
	// 以额度用完结束后还会交给 MODEL_FALLBACKS 时（源模型可能改用、目标模型之后还有目标或按源模型的错误返回），选号日志不写“立即返回 429”。
	// 续写运行不改用其他模型（回答中途不换模型）
	// 续写运行带着续写状态：以额度不足等结束时按失败方式交出已写内容，选号日志不写“立即返回 429”
	// 每个客户端请求最多按 MODEL_FALLBACKS 走一次：走过之后源模型再来的一轮不再改用（见 poolWait.fellBack）
	fallbackSpent := sourceRun && pw != nil && pw.fellBack
	quota := primaryQuotaTracker{policy: policy, resume: relay != nil, pw: runWait}
	if relay == nil {
		quota.fallback = fallback != nil || !fallbackSpent && service.modelFallbackPending(requestCtx, entry, resourceID, diag)
	}
	// warmOnlyNext：上一次尝试是额度失败，下一次选号只用已启动的 Worker（withoutColdStartAfterQuota），取得租约后清除；
	// 标记只加在那次选号的 context 上，不进整个请求共用的 acquireCtx
	warmOnlyNext := false
	// sameAccountQuotaNext：上一次尝试是额度失败、在同账号另一通道再试（quotaSameAccount：不算换号，没有做限流类换号前的等待），
	// 取得租约后清除；这次尝试在 Build 上被官网停用、又要换走时据此按那次额度失败换号（见下文 buildDisabled 的 quotaCarried）
	sameAccountQuotaNext := false
	// 排队进度同样整个请求共用一份，带上请求 ID：主路由（没有排查记录）的排队原因与回收记录也能写进请求时间线（见 queue_progress.go）
	progress := newLeaseWaitProgress(request.ID)
	baseCtx := withLeaseWaitBudget(requestCtx, budget)
	if !budget.primaryModel() {
		// 非主用模型按“出口限速”的排队整个请求累计不超过 egressQueueWaitMax，换号重试不重新计时（见 egress_wait.go）；
		// 带其他模型的排队预算时同样如此，出口排队不计入那份预算
		baseCtx = withEgressWaitBudget(baseCtx)
	}
	acquireCtx := withQuotaProbeRun(withExtraPlan(withLeaseWaitProgress(runWait.withQueueOrder(baseCtx, sourceRun || targetWait != nil), progress), borrowPlan), probe)
	// relayNext 为续写运行里新账号还没交出首个事件就又因账号失败交出的续写状态（这个账号已按首事件错误处理过一次），relayNextFrom、relayNextFromID
	// 为它的账号：循环后再开一次续写运行；forwarded* 为交给 forwardEvents 的那次尝试（long- 需要续写时补一条失败的尝试记录、换号时排除它）
	var relayNext *aistudio.ResumableError
	relayNextFrom, relayNextFromID := "", ""
	var forwardedAttempt api.RequestAttempt
	var forwardedStartedAt time.Time
	forwardedAccountID := ""
	if relay != nil {
		// long- 已交出后的救援换号的续写运行（docs/anti-truncation.md 3.12.2 long- 部分、3.12.3，见 resume_switch.go）：续写状态挂到这次运行的尝试上
		// （一律限定 Playground，选到新账号后写“救援换号”那一行），之前各次运行取得过租约的账号显式放进排除名单（被换下的账号在 401 复核之前未必已标记），
		// 登录失效与额度失败的计数接着之前各次运行算；只试一个新账号，只用已启动的 Worker（见下文 selectCtx），不改用其他模型
		resume, resumeSwitch, resumeFrom = relay.switched.State, relay.switched, relay.from
		resumeLabel, resumeChannel = relay.label, relay.channel
		for accountID := range relay.tried {
			attempted[accountID], tried[accountID] = struct{}{}, struct{}{}
		}
		authFailures = relay.authFailures
		quota.adopt(relay.quota)
		relayAuth, relayQuota := false, false
		if !relay.counted {
			// 转发收到的流内 429/401：换号循环没有经手，在这里计入登录失效与额度换号的计数（与换号循环处理首事件错误时相同）
			if relayAuth, relayQuota = countRelayedSwitch(relay.switched.Cause, relay.fromID, policy, &quota); relayAuth {
				authFailures++
			}
		}
		if maxAttempts > 0 {
			maxAttempts = 1
			if stopErr := relaySwitchStop(len(tried), authFailures, relayAuth, relayQuota, &quota, relay.switched.Cause); stopErr != nil {
				err, maxAttempts = stopErr, 0
			}
		}
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		budget.beginAttempt()
		progress.beginAttempt()
		probe.beginAttempt()
		request.Contents = originalContents
		request.Resume = resume
		selectionAccountID := requestedAccountID
		recoveringAccount := recoveryAccountID != ""
		if recoveryAccountID != "" {
			selectionAccountID = recoveryAccountID
			recoveryAccountID = ""
		}
		// replay：借来的账户在 Worker 重建后（或回到没等到关闭的原账号）重放。跨号池的选号用 Pool=PoolScopeExtra 固定到原账号，
		// 启动按留存口径计入补充池；账号已不是补充池成员（补充池已关闭、权益已不在范围、冷却已结束等）时不重放，原账号留在已尝试里、换号。本路由的照旧按原号池固定到原账号，
		// 启动按留存口径计入补充池，已不是成员时按家分区（见 extraPlan.replayAs）
		replay := extraReplayHome
		if recoveringAccount {
			switch replay = borrowPlan.replayAs(selectionAccountID); replay {
			case extraReplaySwitch:
				attempted[selectionAccountID] = struct{}{}
				trace.Note(extraReplaySwitchMessage)
				service.requests.logRequestProgress(request.ID, "service", "WARN", extraReplaySwitchMessage)
				selectionAccountID, recoveringAccount, replay = requestedAccountID, false, extraReplayHome
			}
		}
		selectionResourceID := resourceID
		if copyFiles {
			selectionResourceID = ""
		}
		selection := aistudio.AccountSelection{
			ModelID: modelID, Method: "generateContent",
			AccountID: selectionAccountID, ResourceID: selectionResourceID, Pool: scope,
		}
		if replay == extraReplayExtra {
			selection.Pool = aistudio.PoolScopeExtra
		}
		if resourceID != "" || request.Config.SpeechConfig != nil && request.Config.SpeechConfig.Mode != "" {
			selection.PlaygroundOnly = true
		}
		if resume != nil {
			// 带续写状态的尝试一律限定 Playground（docs/anti-truncation.md 3.12.2 full- 第 2 条）：本期 Build 不读续写状态，落到 Build 等于从头重新生成；
			// PlaygroundFirst 选不到 Playground 时不去掉条件、不落到 Build（选不到就按失败方式交出已写内容）
			selection.PlaygroundOnly = true
		}
		if buildOnly && !selection.PlaygroundOnly {
			selection.BuildOnly = true
		}
		// 降级判定：被拦截的模型优先走 Playground（该通道每块都带累计正文数，判定最准，不需要估算）
		if diag.guard() != nil && !selection.BuildOnly && !selection.PlaygroundOnly {
			selection.PlaygroundFirst = true
		}
		if preferPlaygroundAfterBuild && !selection.BuildOnly && !selection.PlaygroundOnly {
			selection.PreferPlayground = true
		}
		// long-、full- 自动续写与一次性交付先在所有账号的 Playground 里选号（PlaygroundFirst），某个账号的 Playground 冷却时取其他账号的 Playground，
		// 不落到这个账号的 Build；没有可用的 Playground 账号时下面去掉 PlaygroundFirst 再选（第 4 步起 Build 上同样续写与抗截断，各轮按 Gemini API
		// 格式发送），那时每个账号仍先 Playground（PreferPlayground，只调整顺序）
		if (request.LongOutput || request.FullOutput) && !selection.BuildOnly && !selection.PlaygroundOnly {
			selection.PlaygroundFirst, selection.PreferPlayground = true, true
		}
		// 换号重试排除已尝试过的账户（通常只有几个）：选号留在候选索引的快路径上，与同模型的请求同队排队；
		// 原先把"全部启用账户减去已尝试的"作为限定列表，3 万多个账户时每次复查候选都在账户池锁内建表排序几十毫秒
		if (unbound || fileBound) && len(attempted) > 0 {
			selection.ExcludedAccountIDs = make([]string, 0, len(attempted))
			for accountID := range attempted {
				selection.ExcludedAccountIDs = append(selection.ExcludedAccountIDs, accountID)
			}
		}
		// 更高权益账号的再试限定在一小组账号上（见下文输入超限的处理），仍用限定列表
		if tierRetryAccountIDs != nil {
			selection.AllowedAccountIDs = tierRetryAccountIDs
			tierRetryAccountIDs = nil
		}
		// Drive 选号（Interaction 模型带需要 Drive 的内联附件，规则见 drive_select.go）：有记着 Drive 可用、本请求没试过的账号时只在这些账号里选
		// （照常排队，预热 Worker、Ultra 分区、主用模型排队预算、排空与按通道计档照旧，忙或冷却时按现有排队与 429 语义），下面先不等待地取，
		// 取不到时最多试一个 Worker 已就绪的状态未知账号；没有时只在状态未知的账号里选。候选里没有本请求还能试的可用或未知账号时不选号：
		// 只剩记着 Drive 不可用的账号时按 400 FAILED_PRECONDITION 结束，有可用或未知账号但本请求都试过时按号池繁忙 429 结束；在此之前
		// 先回到没等到关闭的原账号（returnToDeferred：它可能是唯一有 Drive 的账号，等 Worker 恢复后重放），与换号没有可用账号时相同。
		// 只因恢复出来的历史媒体需要 Drive 时不让请求失败，取不到就换回链接文本（fallBackToLinks）。只用于不固定账号、不限定资源的选号
		var plan drivePlan
		var driveIneligible map[string]struct{}
		if driveRequired && drive.source != nil && selection.AccountID == "" && selection.ResourceID == "" {
			plan = drive.plan(acquireCtx, selection, attempted, service.workers.ReadyWarmAccountIDs)
			if plan.exhausted {
				why := "可能有 Drive 授权的账号本请求都试过"
				if drive.noDriveAccount() {
					why = "号池里没有可用的 Drive 授权账号"
				}
				if replay, ended := returnToDeferred(why, drive.exhaustedError(modelID, scope)); replay {
					continue
				} else if ended {
					break
				}
			}
			if plan.exhausted && drive.restoredOnly || plan.fallback {
				why := "号池里没有可用的 Drive 授权账号"
				switch {
				case plan.exhausted && !drive.noDriveAccount():
					why = "可能有 Drive 授权的账号本请求都试过或现在用不了"
				case plan.fallback && drive.probes >= driveUnknownProbeLimit:
					why = "没有记着 Drive 可用的账号，试过的状态未知账号也没有 Drive 授权"
				case plan.fallback:
					why = "没有记着 Drive 可用的账号，也没有 Worker 已就绪的状态未知账号可试"
				}
				fallBackToLinks(why)
				request.Contents = originalContents
				plan = drivePlan{}
			} else if plan.exhausted {
				exhaustedErr := drive.exhaustedError(modelID, scope)
				var busy *aistudio.CapacityBusyError
				if imageDeniedPending() {
					// 带图 403 之后换号，Drive 选号没有本请求还能试的账号（中间换到的账号没有 Drive 授权时同样如此）：保留这个 403 结束
					// （循环后按带图被拒返回 400 并补写一行），不按号池繁忙（429）或需要 Drive 授权（400）结束，见 imageDeniedPending
					reason := "号池里没有其他已知或可能有 Drive 授权的账号"
					if errors.As(exhaustedErr, &busy) {
						reason = "可能有 Drive 授权的账号本请求都试过或现在用不了"
					}
					keepImageDeniedEnd(reason)
					break
				}
				err = exhaustedErr
				if errors.As(err, &busy) {
					trace.Note("可能有 Drive 授权的账号本请求都试过或现在用不了，按号池繁忙返回")
					service.requests.logRequestProgress(request.ID, "service", "WARN", fmt.Sprintf(
						"可能有 Drive 授权的账号本请求都试过或现在用不了，%s无法发送，按 429 返回 | 可用=%d 个 | 未知=%d 个",
						driveMediaLabel, len(drive.last.Available), len(drive.last.Unknown)))
				} else {
					trace.Note("号池里没有已知或可能有 Drive 授权的账号，" + driveMediaLabel + "无法发送")
					service.requests.logRequestProgress(request.ID, "service", "WARN", fmt.Sprintf(
						"号池里没有已知或可能有 Drive 授权的账号，%s无法发送，按 400 返回 | 候选=%d 个都记着 Drive 不可用",
						driveMediaLabel, len(drive.last.Unavailable)))
				}
				break
			} else {
				selection, driveIneligible = plan.selection, plan.ineligible
			}
		}
		useImmediate := immediateRetry
		immediateRetry = false
		// 没等到关闭就换走的原账号在这次选号里仍被排除：选号排队时它的关闭结束、可以重放就提前结束（errWorkerResetReady），
		// 随后不再排除它、重新选号，不只等其他账号空出槽位（一直排除时原账号关闭完成后也用不上，可能一直等到请求超时）
		selectCtx := withWorkerResetWake(acquireCtx, deferredReset)
		if driveIneligible != nil {
			selectCtx = withDriveIneligible(selectCtx, driveIneligible)
		}
		if relay != nil {
			// 续写运行只用已启动的 Worker（不现场冷启动、不替换空闲 Worker，回答中途等不起冷启动）
			selectCtx = withoutColdStart(selectCtx)
		} else if warmOnlyNext {
			selectCtx = withoutColdStartAfterQuota(selectCtx)
		}
		if options, ok := replay.replayStart(); ok {
			selectCtx = withExtraStart(selectCtx, options)
		}
		if inputLimitErr != nil {
			// 输入超限后的再试（改走 Build、改用更高权益的账号）不受额度试探限制：一次性、只取立即可用的账号，目标账号的额度与这个键无关，
			// 被拒时会按输入超限的 400 结束
			selectCtx = withQuotaProbeBypass(selectCtx)
		}
		var nextLease *aistudio.AccountLease
		var acquireErr error
		// retrySelection 为不带试探的选择条件：同账号换通道等判断按它进行（试探只是这一次选号临时改走 Build）
		retrySelection := selection
		// Build 生成全局暂停中、到了试探时间（见 build_pause.go）：这次选号先取一个已启动 Worker、现在就能用的 Build 账号作为试探
		// （只走 Build、忽略暂停；不等待，也不在请求路径上冷启动 Worker，没有热的 Build Worker 时最多发起一次后台扩容）；
		// 取不到就按原条件选号。连续 buildProbeQueueAfter 次都取不到时（号池持续饱和，空出的槽位马上被排队的请求取走），之后的试探
		// 改为排队等已启动 Worker 的 Build 租约，最多 probeQueueWait（带排队预算的请求不超过排队预算剩余的一半；输入超限后只接受立即可用
		// 账号的再试不排队），等不到同样按原条件选号（按请求到达的先后排回原来的位置）。不固定账号、不限定 Playground（文件、语音），
		// 不是 Worker 重建后的重放或更高权益账号的再试，且号池里有账号的 Build 能生成该模型才能试探；其中优先不限定通道的请求：降级判定的 Playground 优先（Build 上按估算加
		// CountTokens 判定）与流式优先 Playground 的模型（Build 上只能一次性返回）只在试探到期超过 buildProbeRelax 仍没有别的请求
		// 可试时才拿来试探，否则以这类流量为主的服务在官网恢复 Build 后也一直不会解除暂停
		probeAttempt := false
		probeAllowed := unbound && !recoveringAccount && selection.AllowedAccountIDs == nil && !selection.PlaygroundOnly &&
			!request.LongOutput && !request.FullOutput && pauses.probeDue() && service.pool.BuildServesModel(modelID, scope)
		probePreferred := probeAllowed && !selection.PlaygroundFirst && !service.streamPrefersPlayground(request, selection)
		if claimed, queued := pauses.claimProbe(probePreferred, probeAllowed); claimed {
			probe := selection
			probe.BuildOnly, probe.BuildProbe = true, true
			probe.PlaygroundFirst, probe.PreferPlayground = false, false
			if wait := probeQueueWait(budget); queued && !useImmediate && wait > 0 {
				probeCtx, cancelProbe := context.WithTimeout(withoutColdStart(selectCtx), wait)
				nextLease, acquireErr = service.acquireWarmLease(probeCtx, probe)
				cancelProbe()
			} else {
				nextLease, acquireErr = service.acquireWarmLeaseNow(withoutColdStart(selectCtx), probe, nil)
			}
			if acquireErr == nil {
				probeAttempt, selection = true, probe
				trace.Note("Build 生成暂停中，这次请求作为试探改走 Build")
				service.requests.logRequestProgress(request.ID, "service", "INFO", "Build 生成暂停中，这次请求作为试探改走 Build")
			} else {
				pauses.probeUnresolved(true)
				if requestCtx.Err() == nil {
					trace.Note("Build 试探没有取得 Build 账号（" + acquireErr.Error() + "），按原条件选号")
					nextLease, acquireErr = nil, nil
				}
			}
		}
		// Drive 选号（选择条件已限定到记着 Drive 可用的账号）：还能试状态未知的账号时先不等待地在可用账号里取（热 Worker 空闲，或所在分区
		// 有空槽、冷启动名额空闲时现场冷启动；只因恢复出来的历史图片需要 Drive 时只用已启动的 Worker），取不到（都在忙、冷却或没有 Worker
		// 槽位）再不等待地试一个 Worker 已就绪的状态未知账号（withoutColdStart：不冷启动、不替换 Worker）；都取不到时按限定到可用账号的条件
		// 照常选号与排队（可以替换空闲 Worker、冷启动可用的备用账号；只因恢复出来的历史图片需要 Drive 时见 acquireRestoredDriveLease）。
		// 没有记着可用的账号、只因恢复出来的历史图片需要 Drive 时只试那个已就绪的状态未知账号，取不到就换回链接文本。
		// driveStartFailures 记下这里现场启动失败的账号，随后的选号不再启动它们，也据此判断可用账号是否都启动不了
		var driveStartFailures *workerStartupFailures
		if plan.available {
			driveStartFailures = newWorkerStartupFailures()
		}
		if nextLease == nil && acquireErr == nil && len(plan.probe) > 0 && !useImmediate {
			availableNote := "没有记着 Drive 可用的账号"
			if plan.available {
				preferCtx := selectCtx
				if drive.lenient {
					preferCtx = withoutColdStart(selectCtx)
				}
				driveLease, preferErr := service.acquireWarmLeaseNow(preferCtx, selection, driveStartFailures)
				if preferErr == nil {
					nextLease = driveLease
					trace.Note(driveMediaLabel + "：取得记着 Drive 可用的账号")
				} else {
					availableNote = "记着 Drive 可用的账号现在都取不到（" + preferErr.Error() + "）"
				}
			}
			if nextLease == nil && requestCtx.Err() == nil {
				if probeLease, probeErr := service.acquireWarmLeaseNow(withoutColdStart(selectCtx), plan.probeSelection, driveStartFailures); probeErr == nil {
					nextLease = probeLease
					drive.probes++
					trace.Note(driveMediaLabel + "：" + availableNote + "，试一个 Worker 已就绪的状态未知账号")
				} else if requestCtx.Err() == nil && plan.available {
					trace.Note(driveMediaLabel + "：" + availableNote + "，已就绪的状态未知账号也取不到，排队等记着 Drive 可用的账号")
				}
			}
		}
		if nextLease == nil && acquireErr == nil && drive.lenient && len(plan.probe) > 0 && !plan.available && requestCtx.Err() == nil {
			fallBackToLinks("没有记着 Drive 可用的账号，Worker 已就绪的状态未知账号现在也取不到")
			maxAttempts++
			continue
		}
		// 流式优先 Playground（STREAM_PLAYGROUND_MODELS）：先不等待地取 Playground 账号，Playground 繁忙或没有可用账号时
		// 立即按默认条件在全部启用通道中选号，不排队等 Playground。降级判定的 Playground 优先（会等待）不受影响
		// 输入超限后的再试只接受现在就能取得的账号，不排队
		if hook := selectionFailureHook.Load(); hook != nil && nextLease == nil && acquireErr == nil {
			acquireErr = (*hook)(selection)
		}
		switch {
		case nextLease != nil || acquireErr != nil:
		case plan.available && drive.lenient:
			nextLease, acquireErr = service.acquireRestoredDriveLease(selectCtx, selection, budget, useImmediate, driveStartFailures)
		case useImmediate:
			nextLease, acquireErr = service.acquireWarmLeaseNow(selectCtx, selection, driveStartFailures)
		case service.streamPrefersPlayground(request, selection):
			nextLease, acquireErr = service.acquireStreamPlaygroundLease(selectCtx, request.ID, selection)
		default:
			// 没有 Drive 选号的先取时 driveStartFailures 为 nil，与 acquireWarmLease 相同
			nextLease, acquireErr = service.acquireLease(selectCtx, selection, false, driveStartFailures)
		}
		if acquireErr != nil && plan.available && drive.lenient && requestCtx.Err() == nil && !errors.Is(acquireErr, errWorkerResetReady) {
			// 只因恢复出来的历史图片需要 Drive，记着 Drive 可用的账号限时内取不到（忙碌、冷却、没有热 Worker、排队超限或用不了）：
			// 换回链接文本按普通请求重新选号，不让请求失败，也不占换号次数
			fallBackToLinks("有 Drive 授权的账号现在都取不到（" + progressReason(acquireErr) + "）")
			maxAttempts++
			continue
		}
		var driveCooling *aistudio.AllCoolingError
		if acquireErr != nil && plan.available && drive.restoredOnly && !drive.lenient && requestCtx.Err() == nil && errors.As(acquireErr, &driveCooling) {
			// 只因恢复出来的历史视频需要 Drive，记着 Drive 可用的账号都在长时间冷却（额度用完等，排队等不到）：换回链接文本按普通请求
			// 重新选号，不占换号次数。只是在忙时照常排队，排队超过主用模型的排队预算时与客户端附件一样按 429 返回
			fallBackToLinks("记着 Drive 可用的账号都在冷却（" + progressReason(acquireErr) + "）")
			maxAttempts++
			continue
		}
		if acquireErr != nil && selection.PlaygroundFirst && requestCtx.Err() == nil &&
			(playgroundUnavailable(acquireErr) || noWarmWorker(acquireErr) || (probe != nil && quotaProbeDenied(acquireErr))) {
			// 没有可用的 Playground 账号（不支持该模型或全部冷却）：退回其他通道（降级判定在 Build 通道按估算 + CountTokens 判定，
			// long-、full- 请求在 Build 上同样续写与抗截断）。只用已启动 Worker 的选号在 Playground 上没有热 Worker 时同样退回：
			// 已启动的账号可能还能走 Build。额度试探不让 Playground 上的冷启动（试探进行中或暂停中）时同样退回：Build 上空闲的热 Worker
			// 照常服务，不受影响
			trace.Note("Playground 优先（降级判定或 long- 自动续写）：Playground 通道没有可用账号（" + acquireErr.Error() + "），改为不限通道选号")
			selection.PlaygroundFirst = false
			nextLease, acquireErr = service.acquireWarmLease(selectCtx, selection)
		}
		if acquireErr != nil && plan.available && requestCtx.Err() == nil && availableUnusable(acquireErr, driveStartFailures) {
			// 只在记着 Drive 可用的账号里选号失败是因为这些账号现在用不了（刚被停用、需要登录、启动失败）：改在状态未知的账号里选，
			// 不占换号次数
			drive.skipAvailable = true
			trace.Note("记着 Drive 可用的账号现在用不了（" + acquireErr.Error() + "），改在状态未知的账号里选")
			maxAttempts++
			continue
		}
		if errors.Is(acquireErr, errWorkerResetReady) {
			if requestCtx.Err() == nil {
				// 换号的选号在排队，原账号的失败 Worker 已关闭：把原账号移出排除列表，按同样的条件重新选号（不占换号次数），
				// 不固定到原账号。关闭后原账号没有 Worker，要冷启动并占一个 Worker 槽位：分区满时（号池大时常态，换号排队又正是
				// 号池忙的时候）固定到它只能等槽位，这次排队刚为备用账号发起的扩容占着空出的槽位，扩容出来的 Worker 的空闲并发却
				// 交给后面排队的请求，请求一直等到超时。重新选号沿用请求的到达序号，排回原来的位置，原账号与其他账号哪个先能用就用哪个。
				// 关闭还没结束时换号没有可用账号、换号次数用完或到连续失败上限仍回到原账号等关闭结束后重放（returnToDeferred）：那时没有别的账号可用
				accountID := deferredAccountID
				deferredReset, deferredAccountID = nil, ""
				trace.Note("换号排队中原账号的失败 Worker 已关闭，原账号重新参与选号")
				service.requests.logRequestProgress(request.ID, "service", "WARN", "换号排队中原账号的 WAA Worker 已关闭完成，原账号重新参与选号")
				delete(attempted, accountID)
				maxAttempts++
				continue
			}
			// 请求恰好同时结束：按请求结束的错误处理
			acquireErr = progress.queueEnded(requestCtx.Err())
		}
		if acquireErr != nil {
			trace.Note("获取账号失败: " + acquireErr.Error())
			noCandidate = nil
			// planEnd：上一次尝试在“订阅不含此模型”上学到了试用档记录（见 plan_limits.go），这次选号没有候选：同样核对，模型已不在这个入口的
			// 模型列表里（没有可派的号）时下面清空 err，按没有候选的 404 结束；仍在列时照下面原有的规则结束（本请求有过额度失败按额度不足 429，
			// 付费号此刻在冷却按全部冷却 429，否则按那次 403）
			planEnd := planLearnedErr != nil && errors.Is(err, planLearnedErr)
			// 只在这次没有候选会成为请求的最终错误时核对（err 为空：之前没有失败的尝试，下面 err 取这次的错误；或 planEnd）。换号用尽时 err 是
			// 上一次尝试的错误，请求按它结束，核对结果用不上：不核对，不在账户池锁内为每个换号用尽的请求遍历全部账户
			if (err == nil || planEnd) && aistudio.NoCandidateFailure(acquireErr) && selection.AccountID == "" && selection.ResourceID == "" {
				report := service.pool.NoCandidateReport(selection)
				noCandidate = &report
				// 重试只用于普通条件的选号：输入超限后的再试（只取立即可用的账号、限定更高权益的账号）在本次尝试开头已消费掉这些一次性条件，
				// 重试会按普通条件排队、落到同样会输入超限的账号上，不重试，交给下面按输入超限结束
				if report.Recheckable() && !noCandidateRechecked && requestCtx.Err() == nil &&
					inputLimitErr == nil && !useImmediate && selection.AllowedAccountIDs == nil {
					// 候选索引说没有候选，逐个账户核对却还有（假设的候选索引与账户状态不一致，或核对前账户状态刚变化；候选索引没有时已作废）：
					// 按同样的条件重试一次选号，不占换号次数。这是兜底，不是线上“文字成功、图片失败”的根因修复（见 aistudio.NoCandidateReport）
					noCandidateRechecked = true
					message := "选号没有候选，逐个账户核对却还有候选（候选索引与账户状态不一致，或核对前账户状态刚变化），重试一次选号 | " + report.Text()
					trace.Note(message)
					service.requests.logRequestProgress(request.ID, "service", "ERROR", message)
					maxAttempts++
					continue
				}
				if planEnd {
					// 在不在列与模型列表同口径：默认地址借用补充池时补充池里还有付费号能接也算在列（见 plan_limits.go 的 planEntryListed）
					if service.planEntryListed(requestCtx, report, modelID, borrowPlan) {
						noCandidate = nil
					} else {
						// 原因按入口本身核对：本请求排除的号（刚学到的试用档号）不按“不在选号范围”计
						unscoped := selection
						unscoped.ExcludedAccountIDs = nil
						planReport := service.pool.NoCandidateReport(unscoped)
						noCandidate, err = &planReport, nil
					}
				}
			}
			// buildOffEnd：改走 Build 的尝试（输入超过 Playground 上限）没有可用账号是因为官网停用了 Build 通道的生成：选号因 Build 暂停
			// 没有候选（中间在 Build 上以其他原因失败、inputLimitErr 已清空时同样如此），或输入超限后的不等待再试没有账号而本请求已在
			// Build 上遇到 PROXY_GENERATION_DISABLED。按输入超限结束，写明上限（取自 playgroundCapErr）与原因
			var buildUnavailable *aistudio.BuildGenerationUnavailableError
			buildOffEnd := selection.BuildOnly && playgroundCapErr != nil &&
				(errors.As(acquireErr, &buildUnavailable) || inputLimitErr != nil && buildDisabledErr != nil)
			if inputLimitErr != nil || buildOffEnd {
				// 输入超限后的再试（改走 Build、改用更高权益账号）没有立即可用的账号：按输入超限的原错误结束（对外 400），
				// 不排队等冷却或 Worker，也不把它换成全部冷却、号池繁忙等限流错误
				service.requests.logRequestProgress(request.ID, "service", "WARN", "输入超限后的再试没有立即可用的账号，按 400 返回 | 原因="+progressReason(acquireErr))
				err = inputLimitErr
				if buildOffEnd {
					// 改走 Build 的再试没有可用账号是因为官网停用了 Build 通道的生成：说明输入超过 Playground 上限、Build 已停用
					err = buildInputLimitUnavailable(modelID, playgroundCapErr, joinBuildCause(buildDisabledErr, acquireErr))
				}
				break
			}
			// keepImageDenied：带图 403 之后换号的这次选号失败，请求以那个 403 结束（按带图被拒返回 400），不换成下面的选号错误，
			// 见 imageDeniedPending；回到原账号重放、复制文件再试与 Worker 重建后的重放选号失败照常处理
			keepImageDenied := imageDeniedPending()
			var capacityBusy *aistudio.CapacityBusyError
			if errors.As(acquireErr, &capacityBusy) {
				if keepImageDenied {
					keepImageDeniedEnd(progressReason(acquireErr))
					break
				}
				// 排队超过上限（主用模型的排队上限、其他模型的 OTHER_QUEUE_WAIT 或出口排队上限）：立即按 429 结束，不换号、不复制文件、
				// 不冷却、不退避，也不交给 MODEL_FALLBACKS。等额度试探结果超限（或没有排队上限时立即返回）除外：之后照常交给 MODEL_FALLBACKS
				// （见 modelQuotaEnd），日志结尾随之不写“立即返回 429”
				var message string
				if capacityBusy.Reason == waitReasonQuotaProbe {
					if budget == nil && capacityBusy.Elapsed <= 0 {
						// 没有排队上限时立即返回的错误不经排队预算，总耗时在这里补上
						capacityBusy.Elapsed = time.Since(generationStartedAt)
					}
					message = quotaProbeQueueMessage(capacityBusy, budget, quota.ending())
				} else if quota.resume {
					// 带着续写状态：不按 429 返回，按失败方式交出已写内容（见循环后的 finishResumeState）
					message = queueExceededMessageWith(capacityBusy, budget.primaryModel(), resumeSwitchEnding)
				} else if poolWaitRequeues(capacityBusy.Reason) && quota.endingFor(false) == quotaEndRerun {
					// 出口排队超限，响应头已写出：可能再来一轮（见 pool_wait.go）
					message = queueExceededMessageWith(capacityBusy, budget.primaryModel(), poolWaitEnding)
				} else {
					message = queueExceededMessage(capacityBusy, budget.primaryModel())
				}
				service.requests.logRequestProgress(request.ID, "service", "WARN", message)
				err = acquireErr
				break
			}
			// 额度试探暂停中、需要冷启动（不为该模型冷启动，立即返回 429，Retry-After 为剩余暂停时间）：没等到关闭失败 Worker 就换走的原账号
			// 先回去等它恢复后重放（固定账号的重放不受额度试探限制）；否则补上本请求的额度失败次数、尝试账号与总耗时结束，之后照常交给 MODEL_FALLBACKS
			// 只有额度试探的运行存在时才可能是这个错误（功能关闭时不做这次 errors.As）
			var probePaused *aistudio.PrimaryQuotaError
			if probe != nil && errors.As(acquireErr, &probePaused) && probePaused.Kind == aistudio.QuotaFailProbePause {
				if keepImageDenied {
					keepImageDeniedEnd(progressReason(acquireErr))
					break
				}
				if replay, ended := returnToDeferred("换号需要冷启动，额度试探暂停中", acquireErr); replay {
					continue
				} else if ended {
					break
				}
				probePaused.QuotaHits, probePaused.RateHits, probePaused.Accounts = quota.daily, quota.rate, len(tried)
				probePaused.Elapsed, probePaused.Cause = time.Since(generationStartedAt), quota.lastErr
				service.requests.logRequestProgress(request.ID, "service", "WARN",
					quotaProbePausedMessage(probePaused, probe.lastDecision, quota.ending()))
				err = acquireErr
				break
			}
			// ownerUnavailable：文件所属账号不可用（没有符合条件的账号、全部冷却，或出口限流期间它的冷启动被闸门暂停），
			// 下面改为复制文件到其他账号再试（见 fileOwnerUnavailable）
			ownerUnavailable := fileBound && !copyFiles && requestCtx.Err() == nil && fileOwnerUnavailable(acquireErr)
			// replayUnavailable：不固定账号的请求在 Worker 重建后固定到原账号的重放选号失败，下面只排除这个账号、照常换号
			replayUnavailable := recoveringAccount && unbound
			if policy.counted && quota.hits() > 0 && !ownerUnavailable && !replayUnavailable && requestCtx.Err() == nil && !keepImageDenied {
				// 额度失败后的换号没有可用的已启动 Worker、其余候选全部冷却或没有其他可换的账号：按额度不足立即返回 429，
				// 不回到没等到关闭的原账号等待（returnToDeferred），也不回落到原地等待或冷启动。文件所属账号不可用时先照常复制文件到其他账号再试；
				// Worker 重建后的重放选号只看了原账号一个（例如它在重建期间被其他请求的额度 429 冷却），不代表其余候选，
				// 同样先排除它换号，下一次选号再按全部候选判断。带图 403 之后还没有换到真正发出请求的账户时按带图被拒结束（keepImageDenied）
				if reason, cooling, ok := primaryQuotaSelectionReason(acquireErr); ok {
					meta.accounts = len(tried)
					err = service.finishQuotaFailure(request.ID, "service", &quota, meta, reason, cooling, nil)
					break
				}
			}
			if switchUnavailable(acquireErr) {
				// 没等到同账号关闭失败的 Worker 就换号，换号却没有可用账号（例如只有原账号支持该模型、其余账号都在冷却）：
				// 回到原账号，一直等后台关闭结束后在原账号重放，与固定账号的请求相同；后台放弃或关闭出错时按原来的错误结束；
				// 请求在等待中超时或被取消时按请求结束的错误结束，不再落到下面按选号错误处理
				replay, ended := returnToDeferred("换号没有可用账号", acquireErr)
				if replay {
					continue
				}
				if ended {
					break
				}
			}
			if ownerUnavailable {
				// 文件所属账号不可用：改为把文件复制到其他账号再试一次。这次重试不占用换号次数，
				// 否则只有一个可调度账号时循环直接结束，既没有错误也没有租约。带图 403 之后的这次选号（带着资源、排除了所属账号，
				// 必然没有候选）同样复制文件再试，但保留那次 403：复制文件后的选号再失败时仍按带图被拒结束
				copyFiles = true
				if keepImageDenied {
					keepImageDeniedEnd(progressReason(acquireErr))
				} else {
					err = acquireErr
				}
				maxAttempts++
				continue
			}
			if !replayUnavailable && errors.Is(acquireErr, errEgressColdStartPaused) {
				// 固定账户（指定账户的请求、账号测试）要冷启动、被出口闸门暂停：与数据路径相同按号池繁忙返回（429，Retry-After 5s），
				// 不以裸错误按 502 结束。只在这里包装：acquireLease 返回原错误，文件绑定的请求据此改为复制文件（上面的 ownerUnavailable），
				// 包装成 CapacityBusyError 会被上面的号池繁忙分支直接结束
				acquireErr = newEgressColdStartBusy(selection.ModelID, scope, acquireErr)
			}
			if keepImageDenied {
				// 原因先于下面 Worker 重建后重放的换号写入：换号后循环正常结束时补写的结束行同样带原因
				keepImageDeniedEnd(progressReason(acquireErr))
			} else if selectionErrorReplaces(err, acquireErr, replayUnavailable) {
				err = acquireErr
			}
			if replayUnavailable && requestCtx.Err() == nil {
				attempted[selectionAccountID] = struct{}{}
				continue
			}
			if policy.counted && quota.lastErr != nil && requestCtx.Err() == nil &&
				(errors.Is(err, quota.lastErr) || !buildOnly && aistudio.BuildGenerationDisabledFailure(err)) {
				// 额度失败后的换号只剩号池一侧暂时不可调度的账号（需要重新登录、已停用、runtime 被其他进程占用等，
				// AccountsNotReadyError），上面也回不到没等到关闭的原账号：按没有其他可换的账号返回额度不足（429，带 Retry-After），
				// 不以上一次不带 Retry-After 的上游额度错误结束。上一次失败不是额度失败时 err 不是它，照原来的错误结束。
				// 本请求有过计入换号上限的额度失败、最后一次是在 Build 上被官网停用、err 仍是这次拒绝（PROXY_GENERATION_DISABLED，见上文
				// buildDisabled 的 default 分支：紧接在同账号换通道的额度失败之后的拒绝已换回那次的额度错误，走前一种；这里是被拒账号的
				// Playground 接不了该模型，或中间隔着其他尝试）时同样按额度不足结束：Build 被拒只是换通道，不是能交给客户端的失败，
				// 不把本请求遇到的额度 429 盖成“Playground 接不了”的 503。
				// 这与选号没有候选时（上面的 primaryQuotaSelectionReason，只看本请求有没有过额度失败）的规则一致，不追溯被拒前最后一次
				// 真正的失败：中间换到的账号返回过 5xx 等非额度失败时，只启用 Playground 的同一请求在这里按那次错误结束，这里仍按额度不足。
				// 只能经 Build 处理的请求（buildOnly，输入超过 Playground 上限）不在此列，照原来的错误结束（输入超限或 Build 不可用）
				meta.accounts = len(tried)
				err = service.finishQuotaFailure(request.ID, "service", &quota, meta, primaryQuotaReasonNoOther, nil, nil)
				break
			}
			var cooling *aistudio.AllCoolingError
			if failFast && errors.As(err, &cooling) {
				// Ultra 主用模型候选全部冷却：不原地等恢复，立即按 429 返回（Retry-After 为最早恢复，见 acquireLease）
				service.requests.logRequestProgress(request.ID, "service", "WARN", primaryAllCoolingMessage(cooling, quota.endingCooled()))
			}
			break
		}
		lease = nextLease
		// 归还占位，记下这一轮发往过上游（见 pool_wait.go）；改用的目标模型的运行另归还它在目标模型上的占位
		pw.leased()
		targetWait.leased()
		// 其他模型的请求取得租约即离开排队：这次尝试本身（复制文件、上传附件、准备 WAA proof、等上游直到失败）与随后的失败处理、
		// 换号退避都不计入排队上限，到下一次选号开始时（beginAttempt）回到排队（见 leaveQueue）；主用模型不变（按墙钟计）
		budget.leaveQueue()
		borrowPlan.adoptReplay(lease, replay)
		// warmOnlyAttempt：这次选号因上一次额度失败只用已启动的 Worker；sameAccountQuotaAttempt：上一次尝试是同账号换通道的额度失败。
		// 两个标记都在这里清除，这次尝试在 Build 上被官网停用、只是换通道时据此恢复（见下文 buildDisabled）
		warmOnlyAttempt, sameAccountQuotaAttempt := warmOnlyNext, sameAccountQuotaNext
		warmOnlyNext, sameAccountQuotaNext = false, false
		err = nil
		source = nil
		// 之前选号没有候选的核对结果只属于那次选号：这次尝试以满足 NoCandidateFailure 的错误结束时（例如发送前的租约校验）照原来的错误返回，
		// 不按旧摘要包装成“模型在列、暂时没有账户能接”
		noCandidate = nil
		planLearnedErr = nil
		if omniDiagnostic && selection.AccountID == "" && selection.ResourceID == "" {
			service.requests.logRequestProgress(request.ID, "service", "INFO", omniSelectionNote(selection, service.pool.CandidateIndexSummary(selection)))
		}
		request.AccountID = lease.Account().ID
		// leasePartition 为租约账号的家分区（补充池借来的账号同样是它自己的分区）：模型过载按（分区，模型）判定，功能关闭时不查
		leasePartition := overload.partitionOf(lease)
		workerGeneration := service.workers.WorkerGeneration(request.AccountID)
		// triedBefore：本请求之前已在这个账号上尝试过（已记进 tried）。这次只在它的 Build 上被官网停用时据此决定是否把它移出 tried
		// （不占每请求换号硬上限，见下文 buildDisabled 的 default 分支）
		_, triedBefore := tried[request.AccountID]
		attempted[request.AccountID] = struct{}{}
		tried[request.AccountID] = struct{}{}
		// 租约所在的出口与分区通道（现场提升时已跟到新 Worker 的出口，见 acquireLease）：这次尝试的结果按它交给出口判定器（见 egress_guard.go）
		egressKey, egressUltra := lease.EgressKey(), lease.EgressLane() == aistudio.EgressLaneUltra
		accountLabel := lease.Account().Config.Label
		if resumeSwitch != nil {
			// 救援换号的那一行（docs/anti-truncation.md 3.12.5）：新账号选到后才知道，在这里补写（账号按管理页的显示名）
			message := resumeSwitchMessage(resumeSwitch, resumeFrom, accountLabel)
			trace.Note(message)
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", message)
			resumeSwitch = nil
		}
		if lease.ClaimRateWindowNote() {
			// 这个租约刚好占满账号的每分钟窗口（同一账号 10 分钟最多一条，名额在这里写日志时才占用，转写等不写日志的路径不占用）
			service.requests.log(accountLabel, "INFO", fmt.Sprintf(
				"账号每分钟请求已满 | 上限=%d 次/60 秒 | 窗口释放前新请求换到其他账号，热 Worker 都满且分区有空槽时扩容",
				service.pool.AccountRateLimit()))
		}
		// legacyLong 为抗截断关闭的 long- 请求（ANTI_TRUNCATION_ENABLED=false，见 long_output.go 的 legacyLongOutput）：照抗截断之前的做法，经 Build
		// 按普通请求处理（写那时的说明），只在 Playground 上标记 long- 租约
		legacyLong := legacyLongOutput(request)
		if (request.LongOutput || request.FullOutput) && lease.Channel() == aistudio.ChannelBuild && !longBuildNoted {
			longBuildNoted = true
			note := fmt.Sprintf(longOutputBuildNote, antiTruncationPrefix(request))
			if legacyLong {
				note = legacyLongBuildNote
			}
			service.requests.logRequestProgress(request.ID, accountLabel, "INFO", note)
		}
		if request.LongOutput && !(legacyLong && lease.Channel() == aistudio.ChannelBuild) {
			// 可能自动续写的租约（第 4 步起 Build 上同样续写）：续写每轮重新计算总时长上限，可以远超普通请求的 1 小时，租约释放前该账号的排空超时与
			// 后台关闭失败 Worker 的等待上限按续写的绝对总时长上限计算（见 drainTimeoutFor）。只带 full- 的请求不标记（总时长不重新计算，
			// 排空超时保持普通请求的上限）；叠加 long- 时按 long-
			lease.MarkLongOutput()
		}
		trace.StartAttempt(accountLabel, string(lease.Channel()))
		attemptStartedAt := time.Now()
		// 模型过载试探：上一次尝试提前判定成功之后没有得到结论就结束的，留给之后的尝试（见 overloadRun.beginAttempt）
		overload.beginAttempt()
		api.SetAccessLogChannel(requestCtx, string(lease.Channel()))
		api.SetAccessLogTarget(requestCtx, modelID, accountLabel)
		if relay == nil {
			// 续写运行不改排队时长（请求早已开始输出，排队时长只记第一次分配）
			api.MarkAccessLogScheduled(requestCtx)
		}
		service.requests.markRunning(request.ID, request.AccountID, accountLabel)
		service.requests.markChannel(request.ID, string(lease.Channel()))
		service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "等待上游响应")
		// 每次尝试有自己的上下文：首事件超时只取消这一次尝试，请求本身继续换号重试。先从 requestCtx 派生再附加租约：
		// 直接子上下文登记在请求上下文上（不起 goroutine），收到首事件后随请求上下文延长到总时长上限
		attemptBase, cancelAttempt := context.WithCancelCause(requestCtx)
		attemptCtx := aistudio.ContextWithAccountLease(attemptBase, lease)
		// 租约来自 acquireLease，取得租约前已确认或启动了 Worker：发送时 Worker 不在了（失败后被关闭、被淘汰）才要重新启动，
		// 来源记为重开，冷启动闸门不拦它（见 accountWorkerManager.Worker）
		attemptCtx = withWorkerStartSource(attemptCtx, workerStartReopen)
		// 补充池（见 extra_select.go）：borrowed 为这次尝试的租约借自补充池，cross 为跨号池借用（账户的家分区不在路由号池内）。
		// 请求日志与活动请求以最后一次尝试为准；attemptScope 为这次尝试的号池级判定键（号池级 403、裸限流与成功记账）：跨号池借来的账户记在
		// PoolScopeExtra 下，不污染路由号池。发送时 Worker 不在了要重开：按留存口径计入补充池，已不是成员时本路由的账户按家分区重开，
		// 跨号池的返回 errExtraMemberGone（可重试，换号）
		borrowed := borrowPlan.borrowed(lease)
		// 额度试探：这次尝试是不是冷启动（这次选号现场冷启动的账号，或后台扩容为这个键占着名额的账号第一次被用上），占着名额时就是试探；
		// 借自补充池的租约不算，观测也不记
		probe.bind(lease, borrowed)
		cross := borrowPlan.noteAttempt(request.AccountID, borrowed)
		api.SetAccessLogExtra(requestCtx, borrowed)
		service.requests.markExtra(request.ID, borrowed)
		attemptScope := scope
		if borrowed {
			attemptCtx = withExtraStart(attemptCtx, extraStartOptions{stay: true, fallbackHome: !cross})
			if cross {
				attemptScope = aistudio.PoolScopeExtra
			}
		}
		firstEvent := newFirstEventDeadline(time.Duration(service.firstEventTimeout.Load()), cancelAttempt)
		var attemptCopies *aistudio.TemporaryFileCopies
		copiedFileCount := 0
		// driveMissing：Interaction 模型需要 Drive 的附件（视频、其他文件、不能内联的图片）上传后仍是 inline data（账号没有 Drive 授权），
		// 这次尝试没有调用 Generate
		driveMissing := false
		if resourceID != "" {
			fileCopies, ok := service.service.(interface {
				CopyFileReferencesToLease(context.Context, *aistudio.AccountLease, []aistudio.Content) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error)
			})
			if !ok {
				err = fmt.Errorf("文件引用跨账户服务不可用")
			} else {
				request.Contents, attemptCopies, err = fileCopies.CopyFileReferencesToLease(
					requestCtx, lease, originalContents,
				)
				if err == nil {
					copiedFileCount = attemptCopies.Count()
				}
			}
		}
		// mediaInput 为这次要交给 Drive 上传的内联附件：Interaction 模型能内联的图片按官网内联发送，不上传（只算视频、音频、文档等文件与
		// 不能内联的图片，上传前把能内联的图片从内容里拿掉、之后放回，见 holdInlineImages），只有这些图片时不调用上传、不换 Drive token；
		// 其他模型为全部内联附件
		mediaInput := inlineMediaInput
		if interactionModel {
			mediaInput = interactionDriveMediaInput
		}
		mediaCount, mediaBytes := mediaInput(request.Contents)
		if err == nil && mediaCount > 0 {
			uploader, ok := service.service.(inlineMediaUploader)
			if !ok {
				err = fmt.Errorf("内联附件上传服务不可用")
			} else {
				uploadStartedAt := time.Now()
				// mediaTiming 带回换 token、上传与绑定的分项耗时，只在附件真的上传成功时写入（见 aistudio.InlineMediaTiming）
				var mediaTiming aistudio.InlineMediaTiming
				uploadContents, heldImages := request.Contents, []heldInlineImage(nil)
				if interactionModel {
					uploadContents, heldImages = holdInlineImages(request.Contents)
				}
				request.Contents, attemptCopies, err = uploader.UploadInlineMediaToLease(
					aistudio.ContextWithInlineMediaTiming(requestCtx, &mediaTiming), lease, uploadContents, attemptCopies,
				)
				if err == nil {
					request.Contents, err = restoreInlineImages(request.Contents, heldImages)
				}
				uploadElapsed := time.Since(uploadStartedAt).Round(time.Millisecond)
				retained, _ := mediaInput(request.Contents)
				if err == nil && retained > 0 && lease.Channel() != aistudio.ChannelBuild && driveRequired && drive.restoredOnly &&
					(!(unbound || fileBound) || len(tried) >= generateSwitchCeiling) {
					// 只因恢复出来的历史媒体需要 Drive：指定账号不能换号、或已到每请求换号硬上限时不换号，换回链接文本在这个账号上发送
					why := "指定账号没有 Drive 授权"
					if unbound || fileBound {
						why = fmt.Sprintf("已试 %d 个账号都没有 Drive 授权", len(tried))
					}
					fallBackToLinks(why)
					request.Contents, _ = restoredMediaAsLinks(request.Contents)
				} else if err == nil && retained > 0 && lease.Channel() != aistudio.ChannelBuild && driveRequired {
					// Interaction 模型（gemini-omni）的视频、其他文件与不能内联的图片不能内联：账号没有 Drive 授权时这些附件发不出去，
					// 不调用 Generate（原先照常发送，编码返回需要 Drive 授权的参数错误，不换号，对外成了通用的 400）。不固定账号的请求排除这个
					// 账号换号（它已记着 Drive 不可用，之后的选号也排除它），不冷却、不计入连续失败上限、不退避、不计入出口判定，受每请求换号
					// 硬上限约束；指定账号的请求按需要 Drive 授权结束（400）
					driveMissing = true
					driveMissed++
					// Drive 存储空间已满（上传返回 403 storageQuotaExceeded）的账号同样传不上，按同样的规则换号，日志写明原因
					missing := "账号没有 Drive 授权，"
					if attemptCopies.DriveStorageFull() {
						missing = "账号 Drive 空间已满，"
					}
					message := missing + driveMediaLabel + "无法发送，换有 Drive 授权的账号"
					err = &aistudio.DriveRequiredError{Reason: aistudio.DriveRequiredExhausted, Model: modelID, Tried: driveMissed, ImageHint: drive.imageHint}
					if unbound || fileBound {
						// 不占换号次数（只受每请求换号硬上限约束）：候选用完时下一次选号按号池里没有 Drive 授权的账号（400）或
						// 有 Drive 授权的账号都试过（429）结束，不按换号次数用完结束
						maxAttempts++
					} else {
						message = missing + driveMediaLabel + "无法发送（指定账号，不能换号）"
						err = &aistudio.DriveRequiredError{Reason: aistudio.DriveRequiredAccount, Model: modelID, ImageHint: drive.imageHint}
					}
					trace.Note(message)
					service.requests.logRequestProgress(request.ID, accountLabel, "WARN", fmt.Sprintf(
						"%s | 附件=%d | 原始=%dB", message, mediaCount, mediaBytes))
				} else if err == nil && retained > 0 && lease.Channel() != aistudio.ChannelBuild {
					// Playground 通道上附件仍是 inline data：账号没有 Drive 授权（GenerateAccessToken 401 / Code 16，或记着它刚返回过），
					// 或 Drive 存储空间已满（上传返回 403 storageQuotaExceeded，或记着它刚返回过；附件副本集合的 DriveStorageFull 为真），
					// 附件随生成请求内联发送，不冷却、不换号（见 aistudio.UploadInlineMediaToLease）。只写这一行、不写“内联附件处理完成”，
					// 诊断按开头分开计数；同账号 10 分钟最多一行。去重名额先占后写，所以走 logDurable：普通日志在控制台队列满时会丢，
					// 丢了这个账号 10 分钟内都不会再有这一行（带图请求高峰正是队列容易满的时候）
					why := "Drive 未授权"
					if attemptCopies.DriveStorageFull() {
						why = "Drive 空间已满"
					}
					trace.Note(why + "，附件改为内联发送")
					if service.driveInlineNotes.allow(request.AccountID, time.Now()) {
						service.requests.logDurable(accountLabel, "INFO", fmt.Sprintf(
							"%s，附件改为内联 | 附件=%d | 原始=%dB | 耗时=%s", why, mediaCount, mediaBytes, uploadElapsed,
						))
					}
				} else if err == nil {
					service.requests.log(accountLabel, "INFO", fmt.Sprintf(
						"内联附件处理完成 | 附件=%d | 原始=%dB | 耗时=%s%s", mediaCount, mediaBytes, uploadElapsed,
						inlineMediaTimingFields(mediaTiming),
					))
				}
			}
		}
		prepareStartedAt := time.Now()
		prepareTiming := newRequestPreparationTiming(prepareStartedAt)
		prepareWarningDone := make(chan struct{})
		prepareWarning := time.AfterFunc(streamStallThreshold, func() {
			current, _, _ := prepareTiming.snapshot(time.Now())
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", fmt.Sprintf(
				"请求准备等待 | 已等待=%s | 当前=%s | 模型=%s",
				streamStallThreshold, current, modelID,
			))
			close(prepareWarningDone)
		})
		activity = &upstreamActivity{}
		attemptCtx = aistudio.ContextWithStreamActivityObserver(attemptCtx, activity.observe)
		// relayIdle 为续写运行在新账号交出首个事件之前的空闲看守（见 generateContext.watchRelayIdle）：换号等待（等号池准入）暂停计时，新账号这一轮开始
		// 发送时恢复，之后按上游静默阈值（本请求早已有正文）只结束这一轮
		var relayIdle *relayIdleWatch
		if relay != nil {
			activity.pause()
			relayIdle = phase.watchRelayIdle(activity.quietFor, cancelAttempt)
		}
		// 生成服务扣住上游事件（工具约束要求必须调用，见 aistudio/tool_guard.go）时请求上下文退出首事件前的固定期限，改按本次尝试的
		// 上游活动判空闲；同一尝试内重发时空闲计时重新起算（见 generateContext.holdUpstream）
		attemptActivity := activity
		// ABNORMAL_FINISH_ERROR 打开时，首个事件之前的每次重发（同账号重新生成、续写回退的重发）让 API 层写出流式响应头前的等待从重发
		// 时刻起重新计（与额度用完改用其他模型相同，合计不超过 API 层的上限 50 秒，见 aistudio.StreamStartHold.RestartWait）：重新生成用完
		// 仍异常结束时尽量在提交响应头之前判定，按 HTTP 502 返回，而不是 200 之后的流内错误。开关关闭时不变
		onRestart := phase.touchHold
		if hold := aistudio.StreamStartHoldFromContext(requestCtx); hold != nil && diag != nil && diag.abnormalFinish && relay == nil {
			restartWait := service.StreamStartWait(requestCtx, modelID)
			onRestart = func() {
				phase.touchHold()
				hold.RestartWait(restartWait)
			}
		}
		// 不带前缀、客户端最大输出超过 32768 的请求可能按官网分段（aistudio 在 Playground 发送时按模型目录决定，见 aistudio.PlainOfficialCandidate），
		// 生成服务这一侧照抗截断关闭的 long- 的做法（legacyRounds）。同一尝试内重发时之前那次发送写过的几轮作废：清掉登记的结束函数与访问日志里的轮数
		legacyRounds := legacyLongOutput(request) || aistudio.PlainOfficialCandidate(request)
		if restart := onRestart; legacyRounds {
			onRestart = func() {
				restart()
				phase.endLongRound()
				longOutputRecovery(requestCtx, 0)
			}
		}
		firstEvent.observeHold(func() { phase.holdUpstream(attemptActivity.quietFor) }, onRestart)
		// full- 扣住缓冲里有了第一个可见正文：扣住期间另按正文开始后上游静默阈值判断（第 5 步，见 generateContext.markHeldContent）
		firstEvent.observeHeldContent(phase.markHeldContent)
		// streamed 为本次尝试已收到首个上游事件或 long- 自动续写已决定发第二轮：之后的阶段切换只来自续写的后续轮次（见 long_output.go），
		// 不写阶段日志、不启动首事件计时（首事件计时只管第一轮，续写各轮不重新起算）
		streamed := &atomic.Bool{}
		// sentUpstream 为本次尝试已报告向上游发送（RequestPhaseSendingUpstream：WAA proof、Cookie 与签名都已就绪，发出前的冷却检查已通过）：
		// 带图 403 之后的尝试是否真正到达上游按这个证据判断（见 attemptReachedUpstream），准备 proof 失败、读取 Cookie 或签名失败等
		// 发出前的本地错误不算
		sentUpstream := &atomic.Bool{}
		// 阶段切换写入请求进度日志，便于把"分到账号 → 首字"拆成生成 proof、等上游响应头、响应头到首字三段
		attemptCtx = aistudio.ContextWithRequestPhaseObserver(attemptCtx, func(phase aistudio.RequestPhase) {
			if phase == aistudio.RequestPhaseSendingUpstream {
				sentUpstream.Store(true)
			}
			if streamed.Load() {
				// 续写的后续轮次：准备 proof、等响应头都算上游有进展，不触发首事件后空闲期限；每轮的进度另写一行，这里不再逐阶段写
				activity.touch()
				return
			}
			if phase == aistudio.RequestPhaseSendingUpstream {
				// 首事件超时从向上游发送时开始计（WAA proof 排队与生成不计入）
				firstEvent.start()
			}
			if !prepareTiming.observeChanged(phase) {
				return
			}
			switch phase {
			case aistudio.RequestPhaseSendingUpstream:
				service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "WAA proof 完成")
			case aistudio.RequestPhaseStreaming:
				service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "上游已返回响应头")
			}
		})
		// 生成服务按本次账户的目录再整理请求时留下的说明（视频时长按该账户的范围调整、协议层没有处理到的 Interaction 模型忽略的
		// stop sequences 等）写进该请求的管理日志，来源为本次账户
		noteRequestID, noteSource := request.ID, accountLabel
		attemptCtx = aistudio.ContextWithRequestNoteObserver(attemptCtx, func(note string) {
			service.requests.logRequestProgress(noteRequestID, noteSource, "WARN", note)
		})
		// 生成服务发送前留下的排查信息（Interaction 请求的结构摘要等，不含提示词与图片数据）以 INFO 写进该请求的管理日志，来源为本次账户
		attemptCtx = aistudio.ContextWithRequestInfoObserver(attemptCtx, func(message string) {
			service.requests.logRequestProgress(noteRequestID, noteSource, "INFO", message)
		})
		attemptCtx = aistudio.ContextWithRegenerationBudget(attemptCtx, regenerations)
		// 流尾的模型过载在同账号重发前按过载策略决定（过载收紧中、刹车中与试探时不重发，见 overload_run.go）；功能关闭时不挂，与原先相同
		attemptPolicy := overload.policy(leasePartition, request.AccountID, attemptStartedAt)
		if attemptPolicy != nil {
			attemptCtx = aistudio.ContextWithOverloadPolicy(attemptCtx, attemptPolicy)
		}
		// replyHeld 为这次尝试的发送已由生成服务的非流式交出前扣住（aistudio/reply_hold.go：收到过 EventReplyHeld）：交给这里的首个事件在这次发送
		// 结束时才到，进度日志与扣住期间期限到期时的错误按它写。最后一次发送扣住过时（attemptPolicy.finalSendHeld）它的过载判定与额度试探的
		// 成功已在扣住时记过，收到首个事件时不再重复记
		replyHeld := false
		phase.setReplyHold(false)
		regenerationsBefore = regenerations.Used()
		// 重新生成与续写回退的重发各自重新起算首事件计时，剩余不够再来一次时不重新生成（见 aistudio/regenerate.go）
		attemptCtx = aistudio.ContextWithFirstEventClock(attemptCtx, firstEvent)
		// 因结束原因重新生成时换一个随机后缀（每次尝试从本请求原来的后缀起换，见 promptNonceVariant）；没加随机后缀的请求不挂，
		// 不因结束原因重新生成
		if diag != nil {
			attemptCtx = aistudio.ContextWithRegenerationVariant(attemptCtx, promptNonceVariant(diag.promptNonce))
		}
		// 降级判定的输入字数按本次尝试实际发送的内容（工具约束提示、附带的 Schema、截断之后）校准
		if gate := diag.guard(); gate != nil {
			attemptCtx = aistudio.ContextWithSentInputObserver(attemptCtx, gate.observeSentInput)
		}
		// signals 为这次尝试的续写失败交给下面的标记（换号接着写的新账号没有任何上游输出、续写失败是登录失效，见 continuationSignals）
		signals := &continuationSignals{}
		// 可能按官网分段的请求同样挂接收方：写每轮进度、重新计算总时长上限、处理第二轮起失败时的账号状态。没有分段时 aistudio 不报告任何进度
		if request.LongOutput || request.FullOutput || legacyRounds {
			attemptCtx = aistudio.ContextWithContinuationObserver(attemptCtx, service.continuationObserver(continuationAttempt{
				requestID: request.ID, accountLabel: accountLabel, modelID: modelID, pool: aistudio.PoolScopeFromContext(requestCtx),
				lease: lease, phase: phase, activity: activity, notes: longNotes, rounds: streamed, ctx: requestCtx,
				prefix: antiTruncationPrefix(request), full: request.FullOutput, fullOnly: request.FullOutput && !request.LongOutput,
				scope: attemptScope, signals: signals, legacy: legacyRounds,
				deniedRequest: func() *permissionDeniedRequest { return permissionDeniedRequestOf(requestCtx, entry, modelID) },
			}))
		}
		// OMNI_IMAGE_BINDING 每次尝试读取一次（管理页保存后下一次尝试立即按新值），binding 与下面带图 403 的日志用同一个值；
		// attemptImages 为这次请求体里内联发送的图片数（Interaction 模型，上传与放回之后），为 0 时 403 照原规则处理
		imageBinding := service.omniImageBinding()
		attemptCtx = aistudio.ContextWithInteractionImageBinding(attemptCtx, imageBinding)
		attemptImages := 0
		if interactionModel {
			attemptImages = aistudio.InteractionInlineImageCount(request.Contents)
		}
		// generated 表示本次尝试已经向上游发出生成请求：之后的错误来自生成本身，不是文件复制或附件上传
		generated := false
		sentSync, headerElapsed := false, time.Duration(0)
		if err == nil {
			generated = true
			if request.LongOutput || request.FullOutput {
				// 救援换号（long-、full-，docs/anti-truncation.md 3.12.4）：每次尝试按这次的租约重新判断。只能经 Build 处理的请求（buildOnly：Playground
				// 已返回输入超过账号上限）不换号：带续写状态的尝试只用 Playground（本期 Build 不读续写状态），换到的账号注定又是输入超限
				request.ResumeSwitch = resumeSwitchAllowed(unbound, interactionModel, borrowed, cross) && !buildOnly
			}
			source, err = service.service.Generate(attemptCtx, request)
			// sentSync：这次尝试的第一次发送在 Generate 的同步部分发出且上游接下（HTTP 200 与正确的内容类型）；long- 续写运行与救援换号的占位
			// （带续写状态、第 0 轮由续写循环发出）不在这里发送。headerElapsed 为从尝试开始到接下的时长（失败的尝试记进账本的 header_ms）
			sentSync = err == nil && relay == nil && request.Resume == nil
			if sentSync {
				headerElapsed = time.Since(attemptStartedAt)
			}
			// 发送时 Worker 不在了、在这个租约内重新启动时可能换了端口：租约在发送前已跟到实际出口（见 RebindEgress），重读一次
			egressKey, egressUltra = lease.EgressKey(), lease.EgressLane() == aistudio.EgressLaneUltra
		}
		if err == nil && copiedFileCount > 0 {
			sourceLabels := make([]string, 0, len(attemptCopies.SourceAccountIDs()))
			statuses := service.pool.Status()
			for _, sourceID := range attemptCopies.SourceAccountIDs() {
				sourceLabel := sourceID
				for _, status := range statuses {
					if status.ID == sourceID {
						sourceLabel = status.Label
						break
					}
				}
				sourceLabels = append(sourceLabels, sourceLabel)
			}
			service.requests.log(accountLabel, "INFO", fmt.Sprintf(
				"文件引用复制 | 来源=%s | 目标=%s | 文件=%d",
				strings.Join(sourceLabels, ","), accountLabel, copiedFileCount,
			))
		}
		prepareElapsed := time.Since(prepareStartedAt)
		if !prepareWarning.Stop() {
			<-prepareWarningDone
			_, waa, responseHeader := prepareTiming.snapshot(time.Now())
			service.requests.logRequestProgress(request.ID, accountLabel, "INFO", fmt.Sprintf(
				"请求准备结束 | 等待=%s | WAA=%s | 响应头=%s | 模型=%s",
				prepareElapsed.Round(time.Millisecond), waa.Round(time.Millisecond),
				responseHeader.Round(time.Millisecond), modelID,
			))
		}
		if err == nil {
			// 没有报告发送阶段的通道从拿到事件流时开始计。long- 续写运行除外：带续写状态的 Generate 在同步部分不发送（第 0 轮由续写循环像第二轮起那样
			// 预占、等号池准入、准备 WAA proof 后才发出），拿到事件流时还没有向上游发送；续写运行一律走 Playground，第 0 轮发出时照常报告
			// RequestPhaseSendingUpstream，由上面的阶段观察者启动计时（与普通尝试同一口径：号池准入与 WAA proof 不计入首事件超时）
			if relay == nil {
				firstEvent.start()
			}
			upstreamStartedAt := time.Now()
			firstEventDelayed := false
			first, err = firstGenerateEvent(attemptCtx, source, func() {
				firstEventDelayed = true
				if firstEvent.holding() {
					// 上游早已返回事件，只是生成服务扣住到工具调用出现（见 aistudio/tool_guard.go）、full- 写完（见 aistudio/full_output.go）、
					// 非流式请求本次生成结束（见 aistudio/reply_hold.go）或自动打开内置工具的观察器等正文开始（见 aistudio/auto_tools_watch.go），不是上游慢
					head := "生成服务扣住上游事件等待工具调用"
					switch {
					case request.FullOutput:
						head = fullOutputHoldNote
					case replyHeld:
						head = replyHoldNote
					case autoToolsHolding(request):
						head = autoToolsHoldNote
					}
					service.requests.logRequestProgress(request.ID, accountLabel, "INFO", fmt.Sprintf(
						"%s | 已等待=%s | 模型=%s | %s",
						head, streamStallThreshold, modelID, activity.logFields(time.Now()),
					))
					return
				}
				service.requests.logRequestProgress(request.ID, accountLabel, "WARN", fmt.Sprintf(
					"上游首事件等待 | 已等待=%s | 模型=%s | %s",
					streamStallThreshold, modelID, activity.logFields(time.Now()),
				))
			}, func() {
				// 收到首个上游事件（含错误事件）即停止计时：错误流关闭得慢时不能把上游返回的错误改成首事件超时
				_ = firstEvent.stop()
			}, func() {
				// 生成服务的非流式交出前扣住了这次发送的第一个事件（上游已经响应，首事件计时已暂停）：过载判定与额度试探在这一刻按收到首个上游
				// 事件记成功（刹车解除、试探出结论、判定样本的时刻与不扣住时相同；之后丢弃重发时那次过载另记），之后的说法按扣住写。扣住的每次发送
				// 各记一次：生成服务判断同账号重发或记重发前的过载时先到，判定的成功已由它先记下，这里不重复（见 overloadAttemptPolicy.heldPending）
				replyHeld = true
				phase.setReplyHold(true)
				attemptPolicy.heldSucceeded(attemptStartedAt, func(started time.Time) {
					overload.succeeded(leasePartition, request.AccountID, started)
				})
				probe.succeeded()
			}, overload.acceptGrace(leasePartition, request.AccountID, attemptStartedAt, sentSync))
			if firstEventDelayed && err == nil {
				arrived := "上游首事件到达"
				switch {
				case firstEvent.holding() && replyHeld:
					arrived = replyHoldReleasedNote
				case firstEvent.holding() && autoToolsHolding(request):
					arrived = autoToolsHoldReleasedNote
				case firstEvent.holding():
					arrived = "扣住的上游事件已交出"
				}
				service.requests.logRequestProgress(request.ID, accountLabel, "INFO", fmt.Sprintf(
					"%s | 等待=%s | 事件=%s | 模型=%s",
					arrived, time.Since(upstreamStartedAt).Round(time.Millisecond), first.Kind, modelID,
				))
			}
		}
		// full- 请求的第一轮在扣住期间被本服务的期限结束、还没得到可见正文（生成服务把结束原样交回）：按原规则以那次期限到期结束整个请求
		// （对外 504，不换号；见 generateContext.expireHeldRound）
		// 只认生成服务原样交回的结束：已得到可见正文、按失败方式 error 包成的 *AntiTruncationFailedError 不算（错误链里同样有这个结束，
		// 按 502 交出，见 aistudio/full_output.go；登记的期限原因随后由 endHold 清掉）
		var heldInterrupted *aistudio.ContinuationInterruptedError
		var heldFailed *aistudio.AntiTruncationFailedError
		if err != nil && !errors.As(err, &heldFailed) && errors.As(err, &heldInterrupted) && phase.expireHeldRound() {
			err = requestCtx.Err()
		}
		// 停止计时。计时已到时本次尝试的上下文已取消：即使恰好收到了首事件也按超时处理（还没有向客户端输出任何内容），
		// 读完事件流确认上游 goroutine 退出后再释放租约；上游先返回的真实错误保留原样
		if idleErr := relayIdle.stop(); idleErr != nil && requestCtx.Err() == nil && (err == nil || errors.Is(err, context.Canceled)) {
			// 续写运行的新账号一直没有交出首个事件（这一轮已结束过一次仍没有动静）：按本服务的期限结束这次尝试，读完事件流后释放租约
			err = idleErr
			if !drainAttemptEvents(source, attemptDrainTimeout) {
				service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "救援换号的新账号空闲到期后上游事件流未及时结束")
			}
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "救援换号的新账号没有交出首个事件 | 原因="+progressReason(idleErr))
		}
		if timeoutErr := firstEvent.stop(); timeoutErr != nil && requestCtx.Err() == nil && (err == nil || errors.Is(err, context.Canceled)) {
			err = timeoutErr
			if !drainAttemptEvents(source, attemptDrainTimeout) {
				service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "首事件超时后上游事件流未及时结束，继续换号")
			}
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", fmt.Sprintf(
				"上游首事件超时 | 超时=%s | 模型=%s | %s", firstEvent.timeout, modelID, activity.logFields(time.Now()),
			))
			// 自动打开内置工具（docs/auto-tools.md 11.R8）：这次发送带着自动工具（提前开的搜索可能让首事件变晚）时先停用本请求的自动工具，写 L10、补 auto_off，
			// 换号后的尝试按 off 发送；off、这次发送没带自动工具时什么都不做
			if request.AutoTools != nil {
				aistudio.DisableAutoToolsAfterFirstEventTimeout(attemptCtx)
			}
		}
		// 停止首事件超时计时之后、转发首事件之前切到首事件后（期限延长到总时长上限）。首事件与首事件前期限到期（或请求取消）
		// 同时发生时期限已经结束了请求：这个事件不转发（还没有向客户端输出任何内容），按请求结束的错误处理（到期对外 504，取消 499/503），
		// 读完事件流确认上游 goroutine 退出后再释放租约。顺序不能反：先切换再检查首事件超时，会交出一个已被首事件超时取消的尝试
		sameTime := false
		if err == nil && !phase.beginStreaming() {
			sameTime = true
			err = requestCtx.Err()
			cancelAttempt(err)
			if !drainAttemptEvents(source, attemptDrainTimeout) {
				service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "首事件到达时请求已结束，上游事件流未及时结束")
			}
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "上游首事件到达时请求已结束，不转发 | 原因="+progressReason(err))
		}
		// upstreamResponded 为上游这次正常响应时账号、出口与权限的成功侧记账：收到首个上游事件，或首个事件就是工具约束违约
		// （上游正常返回了回复，只是没照工具要求做，与账号、出口无关，见下文）
		upstreamResponded := func() {
			now := time.Now()
			service.workers.ipPool().succeeded(request.AccountID)
			service.quota.attemptSucceeded(request.AccountID, modelID, lease.Channel(), lease.CheckedAt())
			service.forbidden.reset(request.AccountID)
			service.forbidden.resetModel(request.AccountID, lease.CooldownScope(modelID))
			service.forbidden.modelSucceeded(attemptScope, modelID, now)
			service.rateLimits.succeeded(attemptScope, modelID, now)
			service.egress.observeOutcome(egressObservation{
				Key: egressKey, AccountID: request.AccountID, Ultra: egressUltra, Outcome: egressSuccess, At: now,
			})
			// 真正成功过的账户：清掉登录复核的退避（见 auth_recheck.go）、需要登录记录（停放的疑似，见 auth_required.go；没有记录时只取读锁）
			// 与坏号记录，记为近期成功（预热与替补优先，见 bad_accounts.go）。full- 扣住时救援轮的 401 已在续写失败时复核标记过（扣住的内容在那之后
			// 才放出）：不清登录复核的退避与需要登录记录
			if !signals.authFailed.Load() {
				service.authRecheck.noteSuccess(request.AccountID)
				service.forgetAuthRecord(request.AccountID, authClearRequestOK, false)
			}
			service.workers.badAccountMemory().observe(request.AccountID, accountLabel, egressSuccess)
			service.permissionDeniedSucceeded(request.AccountID, modelID, lease.Channel(), lease.CheckedAt())
			if lease.Channel() == aistudio.ChannelBuild {
				// Build 生成暂停中的试探成功，或暂停过的账号在 Build 上成功：解除暂停（见 build_pause.go）；没有暂停记录时不加锁
				pauses.succeeded(request.AccountID, accountLabel, probeAttempt)
			}
			// 模型过载：计入成功，该分区在刹车中即解除（试探成功、进行中的请求成功或排查请求成功）；额度试探：该键任何一次成功（借自补充池的除外）
			// 立即退出学习期、解除暂停，占着的名额以成功出结论。最后一次发送由非流式交出前扣住时已在扣住第一个事件的那一刻记过（见 firstGenerateEvent
			// 的 onHeld）；丢弃重发之后最后一次发送没有扣住任何事件（只回了结束帧）时照常在这里记
			if !attemptPolicy.finalSendHeld() {
				overload.succeeded(leasePartition, request.AccountID, attemptPolicy.lastSend(attemptStartedAt))
				probe.succeeded()
			}
		}
		// 首事件前期限在这次尝试中到期：记下停在哪一步，写进最终错误（见 startDeadlineError）
		if err != nil && startCutWhere == "" && phase.startExpired() &&
			(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			startCutWhere = startCutStage(generated, source != nil, sameTime, prepareTiming)
			if cause := phase.deadlineCause(); cause != nil && cause.held {
				// 扣住上游事件期间到期：错误文本已写明，进度日志的“停在”写扣住
				startCutWhere = "扣住上游事件"
			}
		}
		if err == nil {
			streamed.Store(true)
			if relay == nil {
				// 续写运行不覆盖首事件时间（客户端早已收到首个事件；访问日志本来也只记第一次）。非流式交出前扣住的事件带 ReceivedAt（生成服务本来交出它
				// 的时刻，见 aistudio/reply_hold.go）：按它记，与不扣住时相同；full- 照旧按放出的时刻（docs/logging.md 的首事件耗时说明）
				firstEventAt := time.Since(generationStartedAt)
				if replyHeld && !first.ReceivedAt.IsZero() {
					firstEventAt = max(first.ReceivedAt.Sub(generationStartedAt), 0)
				}
				api.SetAccessLogFirstEvent(requestCtx, firstEventAt)
			}
			forwardedAttempt = api.RequestAttempt{Account: accountLabel, Channel: string(lease.Channel()), Extra: borrowed}
			if fallback != nil {
				forwardedAttempt.Model = modelID
			}
			forwardedStartedAt, forwardedAccountID = attemptStartedAt, request.AccountID
			service.requests.logRequestProgress(request.ID, accountLabel, "INFO", "收到上游首个事件")
			api.SetAccessLogTarget(requestCtx, first.ProviderModel, accountLabel)
			temporaryCopies = attemptCopies
			firstHeldAt, firstReplyHeld = firstEvent.heldSince(), replyHeld
			if !resumeHeldAt.IsZero() && (firstHeldAt.IsZero() || resumeHeldAt.Before(firstHeldAt)) {
				// 救援换号接着写完（第 7 步）：交出的用量是各账号合并的，生成速度从第一个账号扣住第一个上游事件的时刻起算，不从新账号这次尝试起算
				firstHeldAt = resumeHeldAt
			}
			if !resumeNoOutput(request, signals) {
				upstreamResponded()
			}
			trace.FinishAttempt(nil)
			// 成功尝试的上下文在事件流转发结束后才取消
			finishAttempt = cancelAttempt
			break
		}
		cancelAttempt(nil)
		// 扣住过上游事件的尝试没有交出首事件就结束：退出扣住，之后的尝试照常受首事件前期限约束（扣住的时间不计入，见 endHold）；
		// 这次尝试的第一轮登记的结束函数随之作废（long- 续写，见 long_output.go）
		phase.endHold()
		phase.endLongRound()
		// attemptErr 为本次尝试本身的错误（文件复制、附件上传或生成），不含随后删除临时 Drive 副本的错误：是否换号、额度冷却与单模型 403
		// 只按它判断。清理错误照旧并入 err 写日志与返回；Drive 删除返回的 429、403、404 与模型额度、模型权限无关，一次非额度的生成失败
		// （连接重置、首事件超时、协议证据错误等）不能因为清理时的 DriveDelete 429 被当成生成本身的裸限流逐级冷却、同步冷却另一通道，
		// 也不能因为清理错误是可换号的 RPC 状态（404、429、5xx）把本不该换号的失败变成换号
		attemptErr := err
		if attemptCopies != nil {
			err = errors.Join(err, attemptCopies.Cleanup())
		}
		// antiTruncationFailed：full- 扣住期间已得到可见正文（判定表的 D=是）之后救不回、按失败方式 error 结束（*AntiTruncationFailedError，
		// 见 aistudio/full_output.go）。它作为这次尝试的首个事件到达，但上游这次正常返回过回复，账号状态也已由续写进度按流内错误的规则处理过
		// 一次（见 long_output.go 的 continuationFailureState）：与失败方式 partial 时相同，照收到首事件记成功侧，不再按首事件错误处理
		// （不写 4xx 证据、不冷却、不升档、不登记 403、不计入出口判定与过载），本服务内不换号、不换通道、不从头重来（错误文字里带着的
		// 输入超限不改走 Build 或更高权益的账号，Worker 失败不在重建后重放，原生续写被拒不换号，docs/anti-truncation.md 3.7.4、3.16）
		var antiFailed *aistudio.AntiTruncationFailedError
		antiTruncationFailed := errors.As(attemptErr, &antiFailed)
		// 工具约束违约（必须调用时扣住事件，违约多半作为这次尝试的首个事件到达，见 aistudio/tool_guard.go）：上游账号与出口这次都正常
		// 返回了回复，照收到首事件记成功侧（与违约在首事件之后到达时相同），不计入出口的其他失败（见 egressCountsOther）
		var contractErr *aistudio.ToolContractError
		// resumable：full- 扣住期间某一轮因账号失败交出续写状态（救援换号，第 7 步，见 aistudio/resume.go）。账号状态只在这里处理一次
		// （docs/anti-truncation.md 3.12.2 共同部分第 3 条：生成服务的“准备换号”进度只写日志）：4xx 证据一行、401 照常复核标记、额度 429 写一次冷却；
		// 这个账号已有上游输出（resumable.Output）时与流内错误一样不升档（applyQuotaCooldown 的 escalate 为假），上游这次正常输出过内容，照收到首事件
		// 记成功侧（与 long- 收到首事件后才出错相同的先后）
		var resumable *aistudio.ResumableError
		resumed := errors.As(attemptErr, &resumable) && resumable.State != nil
		resumeOutput := resumed && resumable.Output
		// blockedSwitch：交出续写状态的原因是拦截救援阶梯第 4 级的拦截换号（aistudio.BlockedSwitchError，ANTI_TRUNCATION_BLOCK_SWITCH，
		// docs/anti-truncation.md 3.12.2、3.14.6），不是账号失败：照常换号（retryableGenerateAccountError 认它），旧账号不冷却、不复核、不记 4xx 证据
		// （错误链上没有上游错误，下面的处理本来就不动它），不计连续失败、不退避，只用已启动的 Worker，运行日志不写“账号切换”
		blockedSwitch := resumed && aistudio.BlockedSwitch(attemptErr)
		// heldOutput：这次的错误按上游已响应处理（抗截断救不回、带已写输出的续写状态、工具约束违约）：上游这次有过输出
		toolContract := errors.As(attemptErr, &contractErr)
		heldOutput := antiTruncationFailed || resumeOutput || toolContract
		if generated && requestCtx.Err() == nil && heldOutput && !resumeNoOutput(request, signals) {
			upstreamResponded()
		}
		// 上游返回的 4xx（不只 429）在请求日志记一行证据：方法、状态、文案、details 类型与原文（见 upstream_error_log.go）；
		// 抗截断救不回的错误已在续写进度里记过（末尾写“自动续写第 N 轮”），不重复
		switch {
		case resumed:
			service.logUpstreamClientError(request.ID, accountLabel, attemptErr, fmt.Sprintf("自动续写第 %d 轮", resumable.Round))
		case !antiTruncationFailed:
			service.logUpstreamClientError(request.ID, accountLabel, attemptErr, "")
		}
		if resumed {
			resume, resumeSwitch, resumeFrom = resumable.State, resumable, accountLabel
			if resumeOutput {
				resumeLabel, resumeChannel = accountLabel, string(lease.Channel())
			}
			if resumeHeldAt.IsZero() {
				// 第一个账号扣住第一个上游事件的时刻（换号接着写完时的生成速度从它起算）
				resumeHeldAt = firstEvent.heldSince()
			}
			// 换号等待不算之前的等待：从此刻起重新给一个完整的首事件前期限（见 generateContext.resumeSwitchWait）
			phase.resumeSwitchWait()
			// 带续写状态时循环以额度不足结束也不改用其他模型（见循环后的 finishResumeState），选号与额度失败的日志不写“交给 MODEL_FALLBACKS”，
			// 也不写“立即返回 429”（按失败方式交出已写内容）
			quota.fallback, quota.resume = false, true
			// 之后的选号照原来的排队上限，不套用工具续调的优先、分界线与占位（见 pool_wait.go）：等不到账号就交出已写内容
			budget.dropPoolWait()
		}
		trace.FinishAttempt(err)
		failedAttempt := api.RequestAttempt{
			Account: accountLabel, Channel: string(lease.Channel()), Error: err.Error(),
			DurationMS: time.Since(attemptStartedAt).Milliseconds(), Extra: borrowed,
		}
		if sentSync && !replyHeld && !heldOutput {
			// 上游接下之后、首个事件之前失败（非流式交出前扣住过的发送、按上游已响应处理的错误都已有上游输出，它们的失败不在首个事件之前，不记）
			failedAttempt.HeaderMS = max(headerElapsed.Milliseconds(), 1)
		}
		if fallback != nil {
			// 额度用完改用了其他模型：目标模型的尝试记上模型（改用前源模型的尝试在改用时补记，见 model_fallback.go）
			failedAttempt.Model = modelID
		}
		api.AddAccessLogAttempt(requestCtx, failedAttempt)
		workerFailed := service.workers.WorkerFailed(request.AccountID)
		waaRuntimeFailed := aistudio.DefinitiveWAARuntimeFailure(err)
		workerReplaced := errors.Is(err, errAccountWorkerReplaced)
		if antiTruncationFailed {
			// 抗截断救不回（见上文 antiTruncationFailed）：不可重试，跳过下面按首事件错误的全部处理。额度试探的名额已随成功侧出结论
			// （借来的租约没有结论时在这里放开）；租约照常释放，Worker 失败或 WAA 运行态失效时只登记后台关闭、不等待（不在它上面重放）
			probe.endAttempt(attemptErr)
			inputLimitErr = nil
			_, _, _, recoveryErr := service.recoverWorkerOnce(
				requestCtx, lease, request.AccountID, workerGeneration, recoveredWorker,
				needsWAARuntimeRecovery(err, false, workerFailed, workerReplaced),
				workerFailed || waaRuntimeFailed, 0,
			)
			lease = nil
			if recoveryErr != nil {
				err = errors.Join(err, recoveryErr)
			}
			break
		}
		localWorkerFailure := (workerFailed || workerReplaced) && requestCtx.Err() == nil
		retryable := retryableGenerateAccountError(requestCtx, attemptErr) || localWorkerFailure ||
			driveMissing && (unbound || fileBound) && requestCtx.Err() == nil
		// buildDisabled：Build 代理返回 PROXY_GENERATION_DISABLED（官网停用了经 Build 代理的生成，见 build_pause.go）。与请求本身、
		// 账号额度都无关：不冷却、不计连续失败上限、不退避；记进 Build 暂停（该账号不再走 Build，短时间内 3 个账号即全局暂停），
		// 本请求立即改走 Playground：同账号的 Playground 可用时在同账号重试，否则按原规则选号（账号仍留在候选里，见下文 default 分支）。
		// 错误在首事件之前，流式请求同样无缝重试。
		// 只能经 Build 处理的请求（输入超过 Playground 上限）换其他账号的 Build 再试，全局暂停后按 Build 不可用的清楚错误结束
		buildDisabled := generated && lease.Channel() == aistudio.ChannelBuild && requestCtx.Err() == nil &&
			aistudio.BuildGenerationDisabledFailure(attemptErr)
		// quotaCarried：这次 Build 被拒后要换走，上一次尝试是同账号换通道的额度失败（见下文 default 分支）：按那次额度失败换号，
		// 错误回到那次的额度错误，换号前补上那次没有做的限流类换号前等待
		quotaCarried := false
		if buildDisabled {
			buildDisabledErr = attemptErr
			globalPaused := pauses.disabled(request.AccountID, accountLabel, probeAttempt)
			retryable = true
			switch {
			case buildOnly && globalPaused:
				// 输入超过 Playground 上限、官网已停用 Build 通道的生成：换成写明上限与原因的 400（Build 不可用），交给下面的输入超限处理：
				// 号池里有更高权益的账号时改用它们再试一次（它们的 Playground 上限可能更高），否则按这个 400 结束
				retryable = false
				err = buildInputLimitUnavailable(modelID, playgroundCapErr, err)
			case buildOnly:
				// 输入超过 Playground 上限、只能走 Build：换其他账号的 Build 再试，只接受现在就能取得的账号
				immediateRetry = true
				trace.Note("Build 通道的生成被官网停用（PROXY_GENERATION_DISABLED），换账号的 Build 再试")
				service.requests.logRequestProgress(request.ID, accountLabel, "WARN",
					"Build 通道的生成被官网停用（PROXY_GENERATION_DISABLED），输入超过 Playground 上限，换账号的 Build 再试")
			default:
				preferPlaygroundAfterBuild = true
				// 该账号的 Build 已同步暂停（pauses.disabled 同步写入账户池的暂停标记，暂停期间选号不再取它的 Build；全局暂停中的试探
				// 每个间隔只放行一次），换通道的判断只剩 Playground：
				//   - 它的 Playground 现在可用：放回候选、不占换号次数，下一次在同账号的 Playground 重试；
				//   - 本请求刚在它的 Playground 上遇到额度 429、冷却很快结束（recentPlaygroundQuota.short，多半是同账号换通道到这里）：
				//     与只启用 Playground 时一样不在同账号上等它恢复再试（限流类失败后同账号马上再试多半还是失败，见 quota_switch.go）。
				//     不固定账号的请求把它留在排除名单里换其他账号，同样不占换号次数；没有其他账号时选号按额度不足立即返回 429（没有候选时
				//     经 primaryQuotaSelectionReason，只剩需要重新登录、已停用等暂时不可调度的账号时经选号失败处的兜底；Retry-After 取 5 秒
				//     与本请求遇到的额度冷却中较早者，见 primaryQuotaRetryAt；交给 MODEL_FALLBACKS）；
				//     指定账户的请求只能用这个账户，按那次额度 429 结束；
				//   - 其余（冷却中、接不了该模型）：放回候选、不占换号次数。冷却中（额度用完、本请求遇到的每日限额等长冷却）时由选号
				//     按它的冷却给出全部冷却（429 带最早恢复时间，或额度失败后的额度不足，交给 MODEL_FALLBACKS），冷却短于排队上限时
				//     等它恢复（Ultra 主用模型不等）；接不了该模型时选号不会再取它。
				// Build 被拒只是换通道，不改变上一次额度失败之后的处理，与只启用 Playground 时那次额度失败之后相同：
				//   - 这次选号因额度失败只用已启动的 Worker（warmOnlyAttempt，取得租约时已清除）：恢复这个约束，下一次选号同样不在请求路径上
				//     现场冷启动备用账号（没有热候选时按额度不足返回 429 并发起后台扩容）；
				//   - 上一次尝试是同账号换通道的额度失败（sameAccountQuotaAttempt，那次不算换号），这次又要换走（排除它换其他账号，或放回候选
				//     按原规则选号）：按那次额度失败换号（quotaCarried）。本次尝试的错误回到那次的额度错误（quota.lastErr），请求在换号前结束时
				//     （释放租约出错、换号前等待中首事件前期限到期等）按它结束，不换成“Playground 接不了”的 503；补上那次没有做的
				//     第 2 次起的限流类换号前等待
				// 原先只在可用时放回：冷却中的账号留在排除名单里，不计入全部冷却，换号次数又被占掉一次，号池里支持该模型的账号少时
				// （换号次数按全部可调度账号计）以“Playground 接不了”的 503 结束，盖住了额度 429。
				// 本请求第一次用到的账号只在它的 Build 上被拒时（!triedBefore）同样不占每请求换号硬上限（generateSwitchCeiling）：移出 tried，
				// 之后选号再取它（同账号的 Playground 重试、冷却恢复后）时照常记入。只启用 Playground 时它要么不是候选（Playground 接不了
				// 该模型），要么在它的 Playground 上才算一次；原先记进 tried，几次不终止请求的额度失败加上两三个账号的 Build 被拒就能凑满
				// 硬上限，号池里还有能经 Playground 接的账号时也不再换号，以“Playground 接不了”的 503 结束。之前已在本请求里试过的账号
				// （同账号换通道到这里、Worker 重建后的重放等）留在 tried 里，在这里到硬上限时按额度不足结束（见下文硬上限的处理）。
				// 不会循环：被拒的账号随即暂停 Build（暂停 30 分钟起），选号不再取它的 Build，短时间内 3 个账号被拒即全局暂停，
				// 试探被拒后下次试探同样在 30 分钟以后，一个请求里 Build 被拒的次数不超过支持该模型的账号数（加至多一次试探）
				recent, quotaHere := playgroundQuota[request.AccountID]
				now := time.Now()
				if warmOnlyAttempt {
					warmOnlyNext = true
				}
				if !triedBefore {
					delete(tried, request.AccountID)
				}
				switch {
				case service.pool.AccountChannelAvailable(request.AccountID, channelFallback(retrySelection)):
					delete(attempted, request.AccountID)
					maxAttempts++
					trace.Note("Build 通道的生成被官网停用（PROXY_GENERATION_DISABLED），改走 Playground 重试")
					service.requests.logRequestProgress(request.ID, accountLabel, "INFO",
						"Build 通道的生成被官网停用（PROXY_GENERATION_DISABLED），改走 Playground 重试 | 同账号=是")
				case quotaHere && recent.short(now) && (unbound || fileBound):
					maxAttempts++
					quotaCarried = sameAccountQuotaAttempt
					note := fmt.Sprintf("Build 通道的生成被官网停用（PROXY_GENERATION_DISABLED），改走 Playground 重试 | 同账号=否 | "+
						"本请求刚在该账号的 Playground 上遇到额度 429，冷却剩余 %s，与只启用 Playground 时一样不在同账号上等它恢复，"+
						"换其他账号（不占换号次数，没有时按额度不足返回 429）", recent.until.Sub(now).Round(time.Millisecond))
					trace.Note(note)
					service.requests.logRequestProgress(request.ID, accountLabel, "INFO", note)
				case quotaHere && recent.short(now):
					// 指定账户：与只启用 Playground 时相同，以那次额度 429 结束（额度失败计入换号上限的 Ultra 主用模型按额度不足结束）
					retryable = false
					err = recent.err
					note := fmt.Sprintf("Build 通道的生成被官网停用（PROXY_GENERATION_DISABLED），指定账户的 Playground 本请求刚遇到额度 429，"+
						"冷却剩余 %s，与只启用 Playground 时一样不等它恢复，按那次额度 429 结束", recent.until.Sub(now).Round(time.Millisecond))
					trace.Note(note)
					service.requests.logRequestProgress(request.ID, accountLabel, "WARN", note)
					if policy.counted {
						meta.accounts = len(tried)
						err = service.finishQuotaFailure(request.ID, accountLabel, &quota, meta, primaryQuotaReasonNoOther, nil, recent.err)
					}
				default:
					delete(attempted, request.AccountID)
					maxAttempts++
					quotaCarried = sameAccountQuotaAttempt
					trace.Note("Build 通道的生成被官网停用（PROXY_GENERATION_DISABLED），改走 Playground 重试")
					service.requests.logRequestProgress(request.ID, accountLabel, "INFO",
						"Build 通道的生成被官网停用（PROXY_GENERATION_DISABLED），改走 Playground 重试 | 同账号=否 | "+
							"该账号的 Playground 现在不可用（冷却中或接不了该模型），账号仍留在候选里、不占换号次数")
				}
				if quotaCarried {
					// 尝试记录、日志与 buildDisabledErr 已按 Build 的拒绝写过；之后的换号与结束按那次额度失败处理
					err = quota.lastErr
				}
			}
		} else if probeAttempt {
			// 试探请求以其他原因失败（额度、超时等）：说明不了 Build 是否恢复，稍后再放行下一次试探；这次请求照常换号
			pauses.probeUnresolved(false)
		}
		// prefillRetry：原生续写被上游以 400 拒绝，本账号又不能马上改回补用户消息重发（已冷却、每分钟名额已满或出口限速，见
		// aistudio/prefill.go）。与账号、出口都无关：不冷却、不计连续失败上限、不退避、不计入出口判定、不占换号次数（只受每请求换号硬上限
		// 约束）；该模型在该通道的拒绝已记住，下一次尝试补用户消息。不固定账号的请求换号，指定账号的请求在原账号再试。
		// 每个请求最多 prefillRetryLimit 次（每个通道各记一次拒绝，记住后同通道不会再出现）
		var prefillRetryErr *aistudio.PrefillRetryError
		prefillRetry := generated && requestCtx.Err() == nil && errors.As(attemptErr, &prefillRetryErr)
		if prefillRetry {
			prefillRetries++
			if prefillRetries > prefillRetryLimit {
				prefillRetry, retryable = false, false
			} else {
				retryable = true
				maxAttempts++
				where := "换号"
				if !(unbound || fileBound) {
					delete(attempted, request.AccountID)
					where = "原账号（指定账号）"
				}
				trace.Note("上游不接受以模型轮结尾的请求，本账号不能马上重发，" + where + "再试，下一次补用户消息")
				service.requests.logRequestProgress(request.ID, accountLabel, "INFO", fmt.Sprintf(
					"上游不接受以模型轮结尾的请求，本账号不能马上重发（%s），%s再试，下一次补用户消息 | 第 %d/%d 次",
					prefillRetryErr.Denied, where, prefillRetries, prefillRetryLimit))
			}
		}
		// autoToolRetry：带自动工具的发送被上游以 400 或能认出是搜索额度的 429 拒绝（docs/auto-tools.md 5.8 情形一、二），本请求已停用自动工具，本账号却
		// 不能马上去掉工具重发（已冷却、每分钟名额已满或出口限速，见 aistudio.AutoToolRetryError）。错误由本服务加的工具引起，与账号、出口都无关：照
		// prefillRetry 不冷却（下面的额度冷却跳过，搜索额度 429 不让健康账号冷却、不计入额度失败）、不计连续失败上限、不退避、不计入出口判定、不占换号次数
		// （只受每请求换号硬上限约束）。原账号一律留在候选里（与 prefillRetry 不同，不固定账号的请求也不排除它；docs/auto-tools.md 第 13 节合并后复查第二轮第 1 条）：
		// 选号本来就跳过冷却中的账号、把每分钟名额已满的账号按忙碌处理，号池里有其他可用账号时换号；单账号号池或其余账号都不可用时照选号的原规则在原账号
		// 排队等名额，再不带工具发送，不把自动工具引起的 400/429 交给客户端。指定账号的请求在原账号再试；之后的尝试不带自动工具（与 off 相同）。每个请求最多
		// autoToolRetryLimit 次（停用之后不会再出现）
		var autoToolRetryErr *aistudio.AutoToolRetryError
		autoToolRetry := generated && requestCtx.Err() == nil && errors.As(attemptErr, &autoToolRetryErr)
		if autoToolRetry {
			autoToolRetries++
			if autoToolRetries > autoToolRetryLimit {
				autoToolRetry, retryable = false, false
			} else {
				retryable = true
				maxAttempts++
				delete(attempted, request.AccountID)
				where := "换号（没有其他可用账号时在原账号排队）"
				if !(unbound || fileBound) {
					where = "原账号（指定账号）"
				}
				trace.Note("自动打开内置工具：上游拒绝了带自动工具的请求，本账号不能马上去掉工具重发，" + where + "再试，之后的尝试不带自动工具")
				service.requests.logRequestProgress(request.ID, accountLabel, "INFO", fmt.Sprintf(
					"自动打开内置工具：上游拒绝了带自动工具的请求，本账号不能马上去掉工具重发（%s），%s再试，之后的尝试不带自动工具 | 第 %d/%d 次",
					autoToolRetryErr.Denied, where, autoToolRetries, autoToolRetryLimit))
			}
		}
		if !inputTokenLimitError(err) && !(buildDisabled && buildOnly) {
			inputLimitErr = nil
		}
		recoverWorker := false
		// authMarked：本次生成的 401 已把账号标成需要登录。它的驻留 Worker 已不是任何模型的候选，租约释放后登记释放（见 worker_unschedulable.go）。
		// 只按本次尝试本身的错误（attemptErr）判断：随后删除临时 Drive 副本的 401（Bearer token 过期）不是登录失效的证据。
		// 上游 401 先经账户池的 gate：运行时只记“疑似登录失效”、写短冷却并异步复核（见 auth_recheck.go），复核仍是 401 才标记
		// Worker 在这次尝试里（重）启动（发送时 Worker 已不在、WAA 运行态失效后在原账号重启），启动阶段已处理过这次登录失效
		// （startupAuthHandled：已按“来源=启动”标需要登录并登记释放，或已续签恢复过一次）时不再按生成标记、不写“来源=生成”：
		// 否则登录复核记下的浏览器证据被改成接口证据，定期复核用磁盘 Cookie 探测通过就把账号改回就绪，再被冷启动、再落到登录页
		authMarked := false
		authFailure := aistudio.DefinitiveAuthenticationFailure(attemptErr)
		if authFailure {
			if startupAuthHandled(attemptErr) {
				// 只计入下面的登录失效换号上限
			} else if marked, stateErr := lease.MarkAuthenticationFailure(attemptErr); stateErr != nil {
				err = errors.Join(err, stateErr)
				retryable = false
			} else {
				authMarked = marked
			}
			// 单个请求因登录失效最多换号 authFailureSwitchLimit 次（与额度换号分开计数）：一批账号同时 401（出口被拒、Cookie 批量作废）时
			// 不把号池逐个试一遍
			authFailures++
			if authFailures > authFailureSwitchLimit && retryable {
				retryable = false
				service.requests.logRequestProgress(request.ID, accountLabel, "WARN", fmt.Sprintf(
					"登录失效换号已达上限，不再换号 | 登录失效=%d/%d | 原因=%s",
					authFailures, authFailureSwitchLimit+1, progressReason(attemptErr),
				))
			}
		}
		// imageDenied：带内联图片的 Interaction 请求（gemini-omni）被上游以 HTTP 403 / 协议错误码 7 拒绝（见 omni_image_binding.go，
		// 错误体解析不出协议错误码的 403 不算，照原规则）。与账户无关：下面的单模型 403 冷却、多模型 403 暂停、403 无权限账户登记、号池级 403、
		// 出口被拒判定与连续失败上限都不计入，不退避；到 imageDeniedLimit 个账户不再换号。只按本次生成本身的错误判断，与单模型 403 相同
		imageDenied := attemptImages > 0 && generated && requestCtx.Err() == nil && interactionImagePermissionDenied(attemptErr) &&
			!authFailure && !waaRuntimeFailed
		if imageDenied {
			imageDenials++
			imageDeniedErr, imageDeniedImages, imageDeniedBinding = attemptErr, attemptImages, imageBinding
			// 到上限不再换号；还没到上限、但这次之后循环本来也不会再换号（不可重试、换号次数已用完即号池里没有其他可试的账户、
			// 已到每请求换号硬上限）时同样到此结束，日志写“没有其他可换的账户”，与对外的 tried on N accounts 一致。两种都不再回到
			// 没等到关闭的原账号重放，也不在同账号重建后重放：日志写了不再换号，请求就在这里结束。写“换一个账户再试”时这个账号的
			// Worker 正好失败（同账号其他请求准备 proof 失败、浏览器断开等）或已被替换，同样不在它上面重建后重放，也不记为没等到关闭的
			// 原账号（见下文 recoverWorkerOnce 之后）：403 与 Worker 无关，在原账号重放多半又是 403，却会被算成第 2 个账户
			next := imageDeniedSwitch
			switch {
			case imageDenials >= imageDeniedLimit:
				next = imageDeniedLimitReached
			case !retryable || attempt+1 >= maxAttempts || len(tried) >= generateSwitchCeiling:
				next = imageDeniedNoOther
			}
			imageDeniedEnded = next != imageDeniedSwitch
			imageDeniedSwitching = !imageDeniedEnded
			if imageDeniedEnded {
				retryable = false
			}
			note := imageDeniedNoteFor(imageDenials, imageDeniedLimit, next, imageBinding, attemptImages, service.planLimitedActive(attemptErr))
			trace.Note(note)
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", note)
		} else if attemptReachedUpstream(generated, sentUpstream.Load() || source != nil, attemptErr) {
			// 带图 403 之后换到的账户真正把请求发到了上游、以别的结果失败（5xx、额度 429、首事件超时等）：不再保留那次 403，
			// 之后的选号失败与换号结束照原规则按各自的错误返回
			imageDeniedSwitching = false
		}
		cooled, switchedToBuild, inputLimitRetry := false, false, false
		// modelForbidden：本次尝试的单模型 403 已写入冷却。换号不退避，但仍计入连续失败上限：模型对整个号池都返回 403 时
		// （号池里没有付费账号、纯 Go proof 稳定 403 等）不会一个请求把账号逐个试完，逐个冷却、登记淘汰并现场冷启动
		modelForbidden := false
		// quotaFailure：本次尝试是计入换号上限的额度失败（只在 policy.counted 时计数，见上文 quota）；quotaKind 为写进进度的类型；
		// quotaSameAccount 为额度冷却后不换号、在同账号另一通道再试（进度写“同账号换通道重试”）；
		// bare 为生成本身返回的裸限流（已由 applyQuotaCooldown 交给出口判定器，见 rate_limit_guard.go）
		quotaFailure, quotaKind, quotaSameAccount, bare := false, "", false, false
		// 上游拒绝了带自动工具的请求、换号再试（autoToolRetry）：不按里面的 429 写额度冷却（与账号额度无关）
		cooldownErr := attemptErr
		if autoToolRetry {
			cooldownErr = nil
		}
		if cooldown, ok, stateErr := service.applyQuotaCooldown(lease, accountLabel, modelID, cooldownErr, "", attemptScope, !resumeOutput, generated); ok {
			cooled = true
			now := time.Now()
			bare = cooldown.Escalate && generated
			// 这里只读判定结果：限流类上限、文案与 Retry-After 按这次失败时账户所在出口的判定取
			var verdict egressVerdict
			if bare {
				verdict = service.egress.verdict(egressKey, egressUltra, now)
			}
			if policy.counted {
				class := policy.classOf(cooldown, now)
				quota.record(class, request.AccountID, err, cooldown.Until)
				if class == primaryQuotaDaily {
					// 额度试探：每日类额度失败（冷启动的尝试计入连续失败，可能进入或延长暂停；其余进入或刷新学习期）
					probe.daily()
				}
				if class == primaryQuotaRate {
					quota.egress, quota.egressKey = verdict, egressKey
				}
				quotaFailure, quotaKind = true, cooldown.Kind
			}
			if stateErr == nil && lease.Channel() == aistudio.ChannelPlayground {
				// 记下本请求在这个账号的 Playground 上遇到的额度 429：同账号换到 Build 又被官网停用时据此决定是否放回候选（见上文 buildDisabled）
				if playgroundQuota == nil {
					playgroundQuota = make(map[string]recentPlaygroundQuota, 1)
				}
				playgroundQuota[request.AccountID] = recentPlaygroundQuota{until: cooldown.Until, err: err}
			}
			if stateErr != nil {
				err = errors.Join(err, stateErr)
				retryable = false
			} else if !cooldown.Global && !verdict.Limited && !resumed &&
				service.pool.AccountChannelAvailable(request.AccountID, channelFallback(retrySelection)) {
				// 救援换号的账号不在同账号另一通道再试（带续写状态的尝试只用 Playground，被换下的账号显式留在排除名单里）
				// 出口限流时同账号换通道同样经被限的出口，不再探测
				delete(attempted, request.AccountID)
				maxAttempts++
				quotaSameAccount = true
			}
		}
		// 租约账号在请求发出前进入冷却（多半是同账号别的请求刚遇到额度 429，请求没有发到上游）：任何模型都按已冷却处理，
		// 不计入连续失败上限、不退避，照常换号（计入每请求硬上限）。Ultra 主用模型只在拦下它的冷却剩余不少于 rotationMinRemaining
		// （多半是每日限额）时记一次每日类额度失败，短冷却的连带拦截不计数；普通号池不计入额度上限：请求没有发到上游，不消耗出口额度
		coolingDown := errors.Is(err, aistudio.ErrAccountCoolingDown)
		if coolingDown {
			cooled = true
			if failFast {
				if until, long := coolingDownLong(service.pool, err, request.AccountID, modelID, time.Now()); long {
					quota.record(primaryQuotaDaily, request.AccountID, err, until)
					quotaFailure, quotaKind = true, "发出前已冷却"
				}
			}
		}
		// 已发往上游、与出口有关的其他失败（5xx、首事件超时、带指标的限额、403 等）计入出口被拒比例的分母（见 egressOtherOutcome）；
		// 带图 Interaction 请求的 403 与出口无关，不计
		// 救援换号的账号已有上游输出时照收到首事件记过成功侧（上面的 upstreamResponded），之后的失败与 long- 已输出后的流内错误一样不计入出口判定
		if !imageDenied && !resumeOutput && egressOtherOutcome(requestCtx, generated, coolingDown, bare, attemptErr) {
			service.egress.observeOutcome(egressObservation{
				Key: egressKey, AccountID: request.AccountID, Ultra: egressUltra, Outcome: egressOther, At: time.Now(),
			})
		}
		// 额度失败后下一次选号只用已启动的 Worker（普通号池只在限流类之后，见 quotaSwitchPolicy）；Ultra 主用模型短冷却的连带拦截不计数，
		// 此前已有额度失败时同样保持（否则选号失败时按额度不足结束的判断会漏掉）
		if quotaFailure && policy.warmAfter(quota.last) || policy.ultra && coolingDown && quota.hits() > 0 {
			warmOnlyNext = true
		}
		if blockedSwitch {
			// 拦截换号：回答中途等不起冷启动，与 long- 的续写运行相同，下一次选号只用已启动的 Worker
			warmOnlyNext = true
		}
		sameAccountQuotaNext = quotaFailure && quotaSameAccount
		// 额度试探：这次尝试结束，没有出结论的名额放开（限流类 429、码 14、5xx、超时、发出前已冷却等都没有每日额度证据）；
		// 模型过载的观测照常在下面记
		probe.endAttempt(attemptErr)
		// 同一账号在短时间内对多个模型连续返回 403 无权限：自动暂停一段时间，不再参与调度。与单模型 403 一样只按本次尝试本身的错误判断：
		// 删除临时 Drive 副本时 DriveDelete 返回的 403 与模型权限无关，不计入（原先按并入清理错误后的 err，几次清理 403 就可能暂停正常账号）；
		// 带图 Interaction 请求的 403 与账户无关，不计入
		// 需要验证账号的 403 不计入：单个模型的按模型长冷却、两个及以上模型的整户暂停都比这 30 分钟的自动暂停强；计入时同一次尝试里
		// 先写的 30 分钟全局冷却会让随后的整户暂停按检查时间被当作陈旧跳过（日志却照写“账号暂停调度”）
		// 订阅不含此模型（试用档，见 plan_limits.go）同样不计入：它只是这个模型不在账号的订阅里
		if isPermissionDenied(attemptErr) && !imageDenied && !accountLevelPermissionDenied(attemptErr.Error()) && !service.planLimitedActive(attemptErr) {
			service.recordForbiddenPause(lease, request.AccountID, accountLabel, modelID)
		}
		// 单个模型返回 403 无权限（常见于免费账号调用付费模型）：对该账号该通道的这个模型写入冷却，时长按 24 小时内该通道的次数递增
		// （30 分钟、6 小时、到太平洋时间次日零点），该通道上该模型成功一次即从头计（见 forbidden_guard.go）。原先不冷却，账号一直留在
		// 候选里，空出的槽位又最多，几乎每个新请求的第一次尝试都落在它上面白耗一次。冷却后换号不退避，但仍计入连续失败上限，
		// 同一账号另一通道可用时在那里再试一次，驻留 Worker 因此成了死槽位时登记淘汰。只处理没有文件绑定、错误来自
		// 生成本身的尝试：文件复制与附件上传的 403 与模型权限无关；登录失效与 WAA 运行态失败另有处理；号池级 403 见下文；
		// 带图 Interaction 请求的 403 见上文 imageDenied，不冷却、不登记
		modelDenied := isPermissionDenied(attemptErr) && resourceID == "" && generated && requestCtx.Err() == nil &&
			!authFailure && !waaRuntimeFailed && !imageDenied
		// orgDisabled：上游返回 “AI Studio app is disabled”（账号所属组织停用了 AI Studio，见 org_disabled.go）。账户级，与单模型 403 分开：
		// 租约释放后进入组织停用状态（不再参与任何调度，驻留 Worker 登记释放）；本请求按已冷却换号（不计连续失败上限、不退避），
		// 只受每请求换号硬上限约束
		orgDisabled := aistudio.OrgDisabledFailure(attemptErr) && requestCtx.Err() == nil && !authFailure
		if orgDisabled {
			cooled = true
		}
		// 上游返回 “Region not supported.”（AI Studio 不支持当前出口地区）：出口的问题，不是账号的，不进组织停用状态、不算 403 无权限
		// （不冷却、不登记、不自动暂停，见 isPermissionDenied），按一般失败换号；写一行进度说明该查出口
		if aistudio.RegionNotSupported(attemptErr) && requestCtx.Err() == nil {
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN",
				"AI Studio 不支持当前出口地区（Region not supported），检查该账户或全局代理的出口，不标记账号")
		}
		// 号池级 403、需要验证账号与单模型 403 的阶梯冷却见 applyModelDenied（续写失败时换号接着写的新账号没有任何上游输出时同样按它处理一次，
		// 见 long_output.go 的 continuationFailureState）
		if modelDenied {
			denied := service.applyModelDenied(
				requestCtx, lease, request.ID, request.AccountID, accountLabel, modelID, attemptScope, err, attemptErr,
				func() *permissionDeniedRequest { return permissionDeniedRequestOf(requestCtx, entry, modelID) },
				func() bool {
					return service.pool.AccountChannelAvailable(request.AccountID, channelFallback(retrySelection))
				},
			)
			for _, stateErr := range denied.stateErrs {
				err = errors.Join(err, stateErr)
				retryable = false
			}
			cooled = cooled || denied.cooled
			modelForbidden = modelForbidden || denied.modelForbidden
			if denied.otherChannel {
				delete(attempted, request.AccountID)
				maxAttempts++
			}
			if denied.exclude {
				attempted[request.AccountID] = struct{}{}
			}
			if denied.planLearned && len(denied.stateErrs) == 0 {
				planLearnedErr = err
			}
		}
		// 输入 token 超过上限（提示词过长）与账号无关：不冷却、不按一般失败换号，对外按 400 返回（上游有时按 429 返回这个错误，
		// 见 aistudio.InputTokenLimitError）。部分账号另有权益带来的输入上限（如 131072 token，见 InputTokenCapError）：
		// Playground 超限改走 Build 再试一次（同一账号也可以用），仍超限且号池里有更高权益的账号时再用它们试一次；两次再试都只接受
		// 现在就能取得的账号，不排队。带具体计数的模型本身上限任何账号都放不下，直接结束
		if inputTokenLimitError(err) {
			inputLimitErr = err
			capError := inputTokenCapError(err)
			var higherTier []string
			if capError && !tierRetried {
				for _, accountID := range service.pool.EnabledAccountsAboveTierOf(scope, request.AccountID) {
					if _, done := attempted[accountID]; !done {
						higherTier = append(higherTier, accountID)
					}
				}
			}
			// buildRemedy：Playground 的账号输入上限可以改走 Build 再试；buildBlocked：官网停用了 Build 通道的生成、Build 生成全局暂停中
			// 且没到试探时间（见 build_pause.go），改走 Build 也只会遇到 PROXY_GENERATION_DISABLED
			buildRemedy := capError && !buildOnly && !selection.PlaygroundOnly && lease.Channel() == aistudio.ChannelPlayground &&
				service.pool.BuildEnabled()
			buildBlocked := buildRemedy && service.pool.BuildGenerationPaused() && !pauses.probeDue()
			var buildUnavailable *aistudio.BuildGenerationUnavailableError
			switch {
			case buildRemedy && !buildBlocked:
				buildOnly, switchedToBuild, retryable, immediateRetry = true, true, true, true
				playgroundCapErr = err
				delete(attempted, request.AccountID)
				maxAttempts++
				trace.Note("Playground 返回输入 token 超过账号上限，改用 Build 通道再试一次")
				service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "Playground 输入超过上限，改用 Build 通道重试 | 原因="+progressReason(err))
			case len(higherTier) > 0:
				tierRetried, inputLimitRetry, retryable, immediateRetry = true, true, true, true
				buildOnly = false
				tierRetryAccountIDs = higherTier
				maxAttempts++
				trace.Note(fmt.Sprintf("输入 token 超过账号上限，改用更高权益的账号再试一次 | 候选=%d", len(higherTier)))
				service.requests.logRequestProgress(request.ID, accountLabel, "WARN", fmt.Sprintf(
					"输入超过本账号上限，改用更高权益的账号再试一次 | 候选=%d | 原因=%s", len(higherTier), progressReason(err)))
			case buildBlocked || errors.As(err, &buildUnavailable):
				// 输入超过 Playground 上限，官网已停用 Build 通道的生成（Build 全局暂停中，或改走 Build 时刚遇到）：没有能处理更长输入的通道，
				// 按 400 返回并说明上限与原因，不把 PROXY_GENERATION_DISABLED 原文交给客户端
				retryable = false
				if buildBlocked {
					err = buildInputLimitUnavailable(modelID, err, nil)
				}
				trace.Note("输入超过 Playground 上限，官网已停用 Build 通道的生成，无法改走 Build，按 400 返回")
				service.requests.logRequestProgress(request.ID, accountLabel, "WARN",
					"输入超过 Playground 上限，官网已停用 Build 通道的生成（PROXY_GENERATION_DISABLED），无法改走 Build，按 400 返回")
			default:
				retryable = false
				trace.Note("输入 token 超过模型上限（提示词过长），不换号、不冷却，按 400 返回")
				service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "输入超过模型上限（提示词过长），不换号、不冷却，按 400 返回 | 原因="+progressReason(err))
			}
		}
		// 模型过载（上游 503、协议错误码 14，见 overload_run.go）：先计入按（分区，模型）的判定（可能就此成立刹车），试探在票所属分区的第一个
		// 过载处出结论；再按收紧与刹车的规则决定是否不再换号：不再换号时不回原账号、不退避，循环后包装为过载快速失败。功能关闭时不做任何事；
		// 出口判定照旧按上面的其他失败计入（不改口径）
		overload.absorb(attemptPolicy)
		// countedOverload：这次失败计入过载判定。模型过载试探提前判定成功之后这次发送以它结束（还没有收到首个事件）时先撤回，以别的错误结束时
		// 留给之后的尝试（见 overloadRun.acceptEnd；按上游已响应处理的错误已在上面由成功侧确认）
		countedOverload := overload != nil && generated && requestCtx.Err() == nil && aistudio.ModelOverloadFailure(attemptErr)
		overload.acceptEnd(countedOverload)
		if countedOverload {
			// 生成服务丢弃了扣住的非流式输出（输出中途的过载）：只计入比例，不计入过载耗时的估计
			overload.overloadedFrom(leasePartition, request.AccountID, attemptPolicy.lastSend(attemptStartedAt), attemptErr,
				attemptPolicy.takeDiscarded())
			if retryable && overload.afterOverload(overloadAttempt{
				partition: leasePartition, label: accountLabel, err: attemptErr, backoff: generateRetryBackoff(hardFailures + 1),
			}) {
				retryable = false
			}
		}
		// countsHard：这次失败换号时计入连续失败上限（hardFailures，见下文）。没等到关闭就换号时 recoverWorker 一定为 false，
		// 是否计入只看这几项
		countsHard := (!cooled || modelForbidden) && !switchedToBuild && !inputLimitRetry && !quotaFailure && !buildDisabled && !driveMissing &&
			!prefillRetry && !autoToolRetry && !imageDenied && !blockedSwitch
		// 最近一次额度失败所在类别超过它的换号上限：不再换号（租约照常由下面的 recoverWorkerOnce 释放），随后按额度不足结束
		exhaustReason, exhausted := quota.exhaustedReason()
		quotaExhausted := quotaFailure && exhausted
		if quotaExhausted {
			retryable = false
		}
		// 租约由 recoverWorkerOnce 释放：本次失败要关闭这个 Worker 版本时原子地转成独占等待交给后台关闭（见 worker_reset.go），
		// 排队的请求不会在释放与登记之间落到坏掉的 Worker 上；其余情况照常释放，释放出错时结束。
		// 等待关闭的上限：请求已取消或不再重试时只登记后台关闭、不等待；不固定账号、还能换号的请求只等一小会儿（见 workerResetWaitFor），
		// 等不到就换号；固定账号与文件绑定的请求只能用这个账号，等关闭结束后在原账号重放。
		// 还能换号要看换号次数与连续失败上限：这次失败计入上限后就到上限的请求不会再换号，同样一直等关闭结束后在原账号重放。
		// 原先只看换号次数（不固定账号时为启用账号数，生产上几万），连续 5 个账号 Code 5 且都有其他请求在输出时每个只等 2 秒，
		// 第 5 次换号到上限按 Code 5 失败，既没换号也没等原账号恢复。
		// 带图 403（imageDenied）的账号不在它上面重放（见下文），同样只登记后台关闭、不等待
		resetWait := workerResetWaitUnbounded
		if requestCtx.Err() != nil || !retryable || imageDenied {
			resetWait = 0
		} else if unbound && attempt+1 < maxAttempts && (!countsHard || hardFailures+1 < generateFailureLimit) &&
			len(tried) < generateSwitchCeiling {
			resetWait = service.workerResetWaitFor(budget)
		}
		recovered, _, resetDeferred, recoveryErr := service.recoverWorkerOnce(
			requestCtx, lease, request.AccountID, workerGeneration, recoveredWorker,
			needsWAARuntimeRecovery(err, false, workerFailed, workerReplaced),
			workerFailed || waaRuntimeFailed, resetWait,
		)
		lease = nil
		if orgDisabled {
			service.enterOrgDisabled(request.AccountID, accountLabel, aistudio.OrgDisabledFromRequest, attemptErr)
		}
		if authMarked {
			// 账号已需要登录：统一写“账号需要登录”，它的驻留 Worker 登记释放（空闲即关，忙碌等请求结束），槽位由预热补上
			service.noteAuthRequired(request.AccountID, accountLabel, authMarkFromCause(authFromGeneration, err))
			service.workers.releaseUnschedulable(request.AccountID, unschedulableAuthRequired)
		}
		if recoveryErr != nil {
			err = errors.Join(err, recoveryErr)
			retryable = false
		}
		if !retryable {
			if quotaExhausted {
				meta.accounts = len(tried)
				err = service.finishQuotaFailure(request.ID, accountLabel, &quota, meta, exhaustReason, nil, err)
			}
			break
		}
		// 请求已取消时只登记了后台关闭，不重放也不换号（与原先不恢复相同）
		if requestCtx.Err() == nil {
			recoverWorker = recovered
		} else {
			resetDeferred = nil
		}
		if imageDenied {
			// 带图 403 写了“换一个账户再试”（到上限或没有其他可换的账户时上面已经结束）：这个账号的 Worker 正好失败或已被替换时，
			// 后台关闭照常登记（recoverWorkerOnce 已经做了），但不在它上面重建后重放，也不记为没等到关闭的原账号（之后不回到它等关闭后重放，
			// 换号排队中它关闭完成时也不让它重新参与选号）：403 与 Worker 无关，在原账号重放多半又是 403，日志却会写成“第 2/2 个账户”、
			// 对外 tried on 2 accounts。它留在已尝试里，下一次尝试照常换号
			recoverWorker, resetDeferred = false, nil
		}
		if resumed {
			// 救援换号（第 7 步）：被换下的账号显式留在排除名单里，不在它上面重建后重放、也不记为没等到关闭的原账号（它已冷却或登录失效，
			// docs/anti-truncation.md 3.12.3）
			recoverWorker, resetDeferred = false, nil
			attempted[request.AccountID] = struct{}{}
		}
		if resumed && relay != nil {
			// long- 的续写运行只试一个新账号（docs/anti-truncation.md 3.12.3：429 可能是出口限流，换到同出口还会 429）：这个账号还没交出首个事件就又因
			// 账号失败交出续写状态（上面已按首事件错误处理过一次，换号次数已计进续写状态），循环后再开一次续写运行
			relayNext, relayNextFrom, relayNextFromID = resumable, accountLabel, request.AccountID
			break
		}
		if recoverWorker {
			recoveryAccountID = request.AccountID
			delete(attempted, request.AccountID)
			maxAttempts++
		}
		if resetDeferred != nil {
			// 没等到同账号关闭失败的 Worker：后台继续关闭，期间账号不接新请求，本请求换号。原账号重新记为已尝试：同一次失败的额度冷却、
			// 单模型 403 与改走 Build 可能刚把它移出；换号找不到可用账号时再回到这里等关闭结束（见上文选号失败的处理）
			attempted[request.AccountID] = struct{}{}
			deferredReset, deferredAccountID = resetDeferred, request.AccountID
			note := resetDeferred.deferralNote(resetWait)
			trace.Note(note + "，换号重试")
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", note+"，换号重试 | 原因="+progressReason(err))
		}
		// 不再换号（换号次数用完或到连续失败上限）时还有没等到关闭就换走的原账号：回到那里一直等关闭结束后重放，
		// 与换号没有可用账号时相同，不按这次的失败结束（原先只在换号没有可用账号时回去）
		if attempt+1 == maxAttempts {
			// 带图 403 写了“换一个账户再试”之后换到的账户没有向上游发出（发出前已冷却等），换号次数随之用完：先照常回到没等到关闭的原账号，
			// 回不去时以那次 403 结束（按带图被拒返回 400 并补写一行），不按这次尝试的错误或额度不足结束，见 imageDeniedPending
			if quotaFailure && requestCtx.Err() == nil && !imageDeniedPending() {
				// 最后一次尝试是额度失败、换号次数已用完：按额度不足返回 429（带 Retry-After），不回到原账号等待
				meta.accounts = len(tried)
				err = service.finishQuotaFailure(request.ID, accountLabel, &quota, meta, primaryQuotaReasonNoOther, nil, err)
				break
			}
			if replay, _ := returnToDeferred("换号次数已用完", err); replay {
				continue
			}
			if imageDeniedPending() {
				keepImageDeniedEnd("换号次数已用完（号池里没有其他可试的账户）：" + progressReason(err))
			}
			if planLearnedErr != nil && errors.Is(err, planLearnedErr) && unbound && requestCtx.Err() == nil {
				// 学到试用档记录之后换号次数用完（号池里的号都试过，见 plan_limits.go）：与学到之后选号没有候选相同（见上文 planEnd），
				// 模型已不在这个入口的模型列表里时按没有候选的 404 结束。仍在列时（默认地址借用补充池时补充池里还有付费号能接也算，
				// 见 planEntryListed）本请求有过计入换号上限的额度失败就按额度不足结束（429，带付费号的恢复时间，原因取那次额度失败），
				// 与学到之后选号没有候选时（上文 primaryQuotaSelectionReason）一致，不被试用档号的 403 盖成 503；否则照旧按这次 403 结束
				report := service.pool.NoCandidateReport(aistudio.AccountSelection{ModelID: modelID, Method: "generateContent", Pool: scope})
				if !service.planEntryListed(requestCtx, report, modelID, borrowPlan) {
					noCandidate, err = &report, aistudio.ErrNoEligibleAccount
				} else if policy.counted && quota.hits() > 0 {
					meta.accounts = len(tried)
					err = service.finishQuotaFailure(request.ID, accountLabel, &quota, meta, primaryQuotaReasonNoOther, nil, nil)
				}
			}
			break
		}
		// 每请求换号硬上限：已在 generateSwitchCeiling 个不同账号上尝试过，不再换号（同账号重建后重放不算换号，只在 Build 上被官网停用的
		// 新账号不计入，见上文 buildDisabled）。还有没等到关闭就换走的原账号时先回到那里等关闭结束后重放；否则这次是额度失败（或额度失败后
		// 在 Build 上被官网停用）时按额度不足结束（429，带 Retry-After），其余按这次的错误结束
		if !recoverWorker && (unbound || fileBound) && len(tried) >= generateSwitchCeiling {
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", fmt.Sprintf(
				"已尝试 %d 个账号，不再换号 | 原因=%s", len(tried), progressReason(err)))
			replay, ended := returnToDeferred(fmt.Sprintf("已尝试 %d 个账号", len(tried)), err)
			if replay {
				continue
			}
			if !ended && imageDeniedPending() {
				// 带图 403 写了“换一个账户再试”之后换到的账户都没有向上游发出（没有 Drive 授权、发出前已冷却等），到了换号上限：
				// 以那次 403 结束（按带图被拒返回 400 并补写一行），不按额度不足或有 Drive 授权的账号都试过的号池繁忙（429）结束
				keepImageDeniedEnd(fmt.Sprintf("已尝试 %d 个账号，到每请求换号上限：%s", len(tried), progressReason(err)))
				break
			}
			// 这次在 Build 上被官网停用（只是换通道，见上文 buildDisabled）、本请求此前有过计入换号上限的额度失败：同样按额度不足结束，
			// 原因取那次额度失败（quota.lastErr），与选号失败处的兜底一致；不以 Build 的拒绝结束（循环后换成“Playground 接不了”的 503），
			// quotaCarried 时也不以裸的上游额度错误结束（不带 Retry-After，限流类不交给 MODEL_FALLBACKS）。只在 Build 上被拒的新账号
			// 不占硬上限，到这里的是本请求之前已试过的账号（Worker 重建后的重放、回到没等到关闭的原账号等）。只走 Build 的 buildOnly 除外
			buildQuotaEnd := buildDisabled && !buildOnly && policy.counted && quota.lastErr != nil
			if !ended && (quotaFailure || buildQuotaEnd) && requestCtx.Err() == nil {
				meta.accounts = len(tried)
				cause := err
				if !quotaFailure {
					cause = nil
				}
				err = service.finishQuotaFailure(request.ID, accountLabel, &quota, meta, primaryQuotaReasonCeiling, nil, cause)
			}
			if !ended && driveMissing && len(drive.last.Available) > 0 {
				// 换满上限的都是没有 Drive 授权的账号，号池里却有记着 Drive 可用的账号（本请求试过或现在用不了）：按号池繁忙返回 429，
				// 不按“换过的账号都没有 Drive 授权”的 503 结束
				err = drive.busyError(modelID, scope)
			}
			break
		}
		if !recoverWorker && countsHard {
			hardFailures++
			if hardFailures >= generateFailureLimit {
				service.requests.logRequestProgress(request.ID, accountLabel, "WARN", fmt.Sprintf(
					"已连续 %d 次失败，不再换号 | 原因=%s", hardFailures, progressReason(err)))
				if replay, _ := returnToDeferred(fmt.Sprintf("已连续 %d 次失败", hardFailures), err); replay {
					continue
				}
				break
			}
			// 单模型 403 已冷却该账号，换号不退避；没等到 Worker 关闭就换号时已经等过，同样不退避；
			// 主用模型的排队截止时间已过时同样不退避：下一次尝试只接受立即可用的账号，退避只会推迟 429
			if !modelForbidden && resetDeferred == nil && !budget.expired() {
				if waitErr := waitRetryBackoff(requestCtx, hardFailures); waitErr != nil {
					// 首事件前期限在换号退避中到期：最终错误的文本标明是本服务的期限、停在换号退避，对外仍按上一次的错误返回（不是首事件前
					// 期限到期，如客户端断开时不标注，见 betweenAttemptsDeadlineError）
					startCutWhere, startCutBetween = "换号退避", true
					break
				}
			}
		}
		// 出口正常时第 2 次起的限流类换号前短暂等待（错开并发请求的重试，见 quota_switch.go）：出口限速生效时令牌桶已错开，
		// 排队预算已过时不等待；走到这里已确定要换号（换号上限、换号次数、硬上限都已检查过）。同账号换通道不算换号、不等待；
		// 换到的 Build 被官网停用又要换走时（quotaCarried）补上，与只启用 Playground 时那次额度失败后换号相同
		if !recoverWorker && (quotaFailure && !quotaSameAccount || quotaCarried) && quota.last == primaryQuotaRate && quota.rate >= 2 &&
			policy.jitter && !quota.egress.Throttled && !budget.expired() {
			if waitErr := waitQuotaJitter(requestCtx, service.quotaJitterDelay(), budget); waitErr != nil {
				// 首事件前期限在这段等待中到期：与换号退避相同，文本标明停在限流换号前等待，对外仍按上一次的 429 返回
				startCutWhere, startCutBetween = "限流换号前等待", true
				break
			}
		}
		if recoverWorker {
			service.requests.log(accountLabel, "WARN", fmt.Sprintf(
				"WAA Worker 重建 | 模型=%s | 重放当前请求\n原因: %s", modelID, strings.TrimSpace(err.Error()),
			))
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "WAA Worker 重建，重放当前请求 | 原因="+progressReason(err))
			continue
		}
		if buildDisabled {
			// 改走 Playground（或换账号的 Build）的进度上面已写；运行日志只在进入暂停时写一行（见 build_pause.go），不逐个请求写换号
			continue
		}
		if driveMissing {
			// 换有 Drive 授权的账号的进度上面已写；运行日志不逐个请求写账号切换（没有 Drive 授权的账号多，带图的 Omni 请求会刷屏）
			continue
		}
		if prefillRetry {
			// 续写被拒后再试的进度上面已写；与账号无关，运行日志不写账号切换
			continue
		}
		if autoToolRetry {
			// 上游拒绝了带自动工具的请求、换号再试的进度上面已写；与账号无关，运行日志不写账号切换
			continue
		}
		if imageDenied {
			// 带图请求被 403 拒绝的进度上面已写；与账号无关，运行日志不写账号切换
			continue
		}
		if blockedSwitch {
			// 拦截换号：不是账号失败，运行日志不写“账号切换”、请求日志不写“换号重试”；“救援换号 | … | 原因=上游拦截（<原因>） | … | 新账号=…”
			// 在新账号选到后照常写（见上文 resumeSwitchMessage）
			continue
		}
		switchMessage := fmt.Sprintf(
			"账号切换 | 模型=%s\n原因: %s",
			modelID, strings.TrimSpace(err.Error()),
		)
		service.requests.log(accountLabel, "WARN", switchMessage)
		// 换号原因同时写进请求时间线：请求详情里能直接看到每一次失败的原因
		if quotaFailure {
			service.requests.logRequestProgress(request.ID, accountLabel, "INFO", primaryQuotaSwitchMessage(&quota, quotaKind, quotaSameAccount, err))
		} else {
			service.requests.logRequestProgress(request.ID, accountLabel, "WARN", "换号重试 | 原因="+progressReason(err))
		}
	}
	if relayNext != nil && clientCtx.Err() == nil && requestCtx.Err() == nil {
		// long- 续写运行的新账号还没交出首个事件就又因账号失败交出续写状态（换号次数没用完，生成服务才会交出）：这次运行到此为止（过载与额度试探照常
		// 出结论），再开一次续写运行，计数接着算
		overload.settle(overloadSettleWhy(err))
		if probe.holdsSlot() {
			probe.settle(quotaProbeSettleWhy(err))
		}
		carry := relay.carry
		if activity != nil {
			carry.upstreamBytes += activity.bytes.Load()
		}
		return service.generateForModel(clientCtx, requestCtx, cancel, generationStartedAt, relayRequest(request, entry, originalContents), resourceID, destination, diag, fallback, &longRelay{
			switched: relayNext, from: relayNextFrom, fromID: relayNextFromID, counted: true, label: resumeLabel, channel: resumeChannel,
			tried: tried, authFailures: authFailures, quota: quota, carry: carry,
		})
	}
	// 带内联图片的 Interaction 请求以上游 403 结束（到 imageDeniedLimit 个账户、指定账号或没有其他可换的账户）：按
	// aistudio.InteractionImageRejectedError 对外返回 400 的英文说明（Omni 拒绝了带图请求、可以去掉图片重试），不按上游 403 映射成 503。
	// 请求超时或取消（回到原账号等待中结束）照原来的错误返回
	// 最近一次带图 403 的日志写的是“换一个账户再试”、却没有换到其他真正发出请求的账户（换号的选号失败：没有候选、Drive 选号用尽、主用模型
	// 排队超限、其余候选全部冷却等；换到的账户没有向上游发出后换号次数用完或到换号上限，见 imageDeniedPending；释放租约出错等）时补写一行，
	// 与对外的 tried on N accounts 一致，没有换到的原因附在行尾
	if imageDeniedErr != nil && errors.Is(err, imageDeniedErr) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		if !imageDeniedEnded {
			note := imageDeniedEndNoteFor(imageDenials, imageDeniedBinding, imageDeniedImages, imageDeniedEndReason, service.planLimitedActive(imageDeniedErr))
			trace.Note(note)
			service.requests.logRequestProgress(request.ID, "service", "WARN", note)
		}
		// 订阅不含此模型（试用档，见 plan_limits.go）：照带图规则换号、不写记录、不冷却，结局按上游 403 的现有口径（503 通用说明），
		// 不说成图片被拒（400）；TRIAL_PLAN_MODE=off 时照旧
		if !service.planLimitedActive(imageDeniedErr) {
			err = interactionImageRejected(modelID, imageDenials, imageDeniedImages, imageDeniedBinding, err)
		}
	}
	// 不固定账户的选号没有候选、请求以此结束：写一行核对摘要（目录列出的账户数与按原因的分布、可用通道、选择条件、模型列表、候选索引，
	// 见 aistudio.NoCandidateReport），对外按 aistudio.NoServingAccountError 返回：模型不在这个号池的模型列表里（权益、方法或启用的上游通道
	// 接不了，GET /v1/models 也不列出）为 404 与写明原因类别的英文说明，模型在列为 503 与 Retry-After。原先同一秒内以
	// “没有符合条件的 AI Studio 账户”结束，请求日志里没有任何原因，对外一律按模型不存在的 404 model_not_found
	if noCandidate != nil && aistudio.NoCandidateFailure(err) {
		noServing := aistudio.NewNoServingAccountError(*noCandidate, time.Now())
		// 默认地址借用补充池：补充池里能接这个模型的账户都只因试用档记录接不了时同样按试用档说明（见 plan_limits.go 的 extraPlanLimited）
		if !noServing.Listed && !noServing.PlanLimited && borrowPlan != nil && borrowPlan.eligible && service.extraPlanLimited(requestCtx, modelID) {
			noServing.MarkPlanLimited("补充池=只因试用档接不了")
		}
		decision := "模型不在这个号池的模型列表里，按 404 返回"
		if noServing.Listed {
			decision = "模型在这个号池的模型列表里，暂时没有账户能接，按 503 返回"
		}
		trace.Note("选号没有候选（" + decision + "）: " + noServing.Summary)
		service.requests.logRequestProgress(request.ID, "service", "WARN", "选号没有候选："+decision+" | "+noServing.Summary)
		err = noServing
		// 普通路径上只有 Pro 或 Ultra 号池能服务这个模型：对外说明里加一句改用哪个入口（见 missingModelError）
		if hinted := service.otherPoolHint(aistudio.AccountSelection{ModelID: modelID, Method: "generateContent", Pool: scope}, noServing); hinted != nil {
			err = hinted
		}
	}
	if err == nil && (lease == nil || source == nil) {
		// 兜底：循环结束却没有拿到可用的上游流时按号池暂时没有可用账号结束（503），不能把空租约交给 forwardEvents
		err = aistudio.PoolNotReadyIn(scope, fmt.Sprintf("模型 %s 换号结束时没有可用账号", modelID), nil)
	}
	if aistudio.BuildGenerationDisabledFailure(err) {
		// 换号结束时最后的错误仍是 Build 的 PROXY_GENERATION_DISABLED（换号次数用完、只剩 Build 能接等）：按 Build 不可用的清楚错误返回，
		// 不把这个 400 原文交给客户端
		err = service.buildUnavailableAtEnd(modelID, buildOnly, playgroundCapErr, err)
		service.requests.logRequestProgress(request.ID, "service", "WARN", "官网停用了 Build 通道的生成，没有其他通道能接这个请求 | 原因="+progressReason(err))
	}
	// 首事件前期限到期：错误标明是本服务自己的期限（与上游的“协议错误码 4”、上游断流区分开），仍满足 context.DeadlineExceeded（对外 504）。
	// 在两次尝试之间的等待中到期时 err 是上一次尝试的错误（上游 RPC 错误、429、网络错误等），同样标注；错误链接着它，对外照旧按它返回
	markStartCut := phase.startDeadlineError
	if startCutBetween {
		markStartCut = phase.betweenAttemptsDeadlineError
	}
	cutApplied := false
	if cut, ok := markStartCut(err, startCutWhere); ok {
		cutApplied = true
		reason := progressReason(err)
		err = cut
		where := cut.where
		if where == "" {
			where = "-"
		}
		service.requests.logRequestProgress(request.ID, "service", "WARN", fmt.Sprintf(
			"本服务期限截断 | 阶段=%s | 期限=%s | 已用时=%s | 停在=%s | 原因=%s",
			cut.label(), cut.limit, cut.elapsed.Round(time.Millisecond), where, reason))
		trace.Note("本服务首事件前期限到期: " + cut.Error())
	}
	// 租约账号在发出前被需要验证账号的冷却拦下、请求以此结束（固定账户，或换号次数用完）：补上请求的号池，/pro、/ultra 的对外说明与
	// 选号就判成 Parked 的全部冷却相同（发出前的检查在账户池里，不知道请求的号池；原先一律按不限号池的通用说法）
	var verifyBlocked *aistudio.AccountCoolingDownError
	if errors.As(err, &verifyBlocked) && verifyBlocked.VerifyParked() && verifyBlocked.Pool == aistudio.PoolScopeAll {
		verifyBlocked.Pool = scope
	}
	// 以模型过载结束：包装为过载快速失败或换号用尽仍过载（对外 503、Retry-After 与原因头，见 overloadRun.wrapEnd）；首事件前期限截断、
	// 请求已结束与额度不足等照原来的错误返回
	err = overload.wrapEnd(requestCtx, err, cutApplied, len(tried))
	if err != nil {
		// runErr 为这次运行（这个模型）自己的结束错误：改用其他模型之后最终错误换成按源模型的包装，试探的解除原因仍按这次运行写
		runErr := err
		var next *aistudio.GenerateRequest
		var run *modelFallbackRun
		finalErr := err
		if resume != nil && clientCtx.Err() == nil && !antiTruncationEnded(err) {
			// 救援换号换不成（没有可换的账号、换号上限用完、过载刹车或额度不足等，docs/anti-truncation.md 3.12.2 full- 第 3 条与 long- 续写运行）：不走写
			// 错误事件的出口（扣住的已写内容会随错误丢掉），失败方式 partial 时交出状态里的已写内容、合并用量与 max_tokens 结束；error 时按
			// *AntiTruncationFailedError 结束。带续写状态时不改用其他模型（MODEL_FALLBACKS 会在回答中途换成另一个模型接着写）。long- 的续写运行接着
			// 之前各次转发的累计收尾（relay.carry）
			var carry *relayCarry
			if relay != nil {
				carry = relay.carry
			}
			delivered, rejected, failed := service.finishResumeState(
				clientCtx, requestCtx, request.ID, modelID, resume, resumeLabel, resumeChannel, err, destination, generationStartedAt, diag, carry,
			)
			if delivered {
				overload.settle(overloadSettleWhy(runErr))
				if probe.holdsSlot() {
					probe.settle(quotaProbeSettleWhy(runErr))
				}
				if activity != nil || relay != nil {
					api.SetAccessLogUpstreamBytes(requestCtx, relayUpstreamBytes(relay, activity))
				}
				state := "completed"
				if rejected != nil {
					// 降级判定拒绝了交出的内容（与 forwardEvents 相同）：记为失败并写明原因
					state = "failed"
				}
				api.SetAccessLogError(requestCtx, rejected)
				service.requests.finish(request.ID, state, rejected)
				cancel()
				close(destination)
				return false
			}
			finalErr = failed
		} else if !fallbackSpent {
			// 额度用完、还没有交出任何事件：按 MODEL_FALLBACKS 改用其他模型（见 model_fallback.go），按目标模型重新走一遍；
			// 不改用时 err 不变，改用过而所有目标都不可用时换成按源模型原来的错误、Retry-After 取最早恢复的包装
			next, run, finalErr = service.continueWithModelFallback(requestCtx, entry, resourceID, diag, generationStartedAt, fallback, err)
			if pw != nil && run != nil {
				pw.fellBack = true
			}
		}
		if next != nil {
			// 源模型的排队预算到此为止：结束最后一次尝试开始的不在排队的一段（其他模型，见 leaveQueue），流式请求写出响应头前的等待恢复
			// 按到期判断（改用时已从改用时刻起按目标模型重新计，见 aistudio.StreamStartHold.RestartWait），目标模型另带自己的预算。
			// 不改用、以错误结束时不结束这一段：错误事件交给 API 层之前不会因为恢复按到期判断而先写出响应头
			budget.rejoinQueue()
			// 试探请求改用其他模型：源模型这边没有过载证据就结束（额度不足等），解除刹车、不翻倍；撤销本运行对响应头的扣住，目标模型按自己的等待
			overload.settle(overloadSettleWhy(err) + "，改用其他模型")
			overload.unpin()
			// 源模型的占位同样归还（目标模型的运行另按目标模型占位，见 poolWait.forTarget）；扣住撤销，目标模型按自己的等待写出响应头。工具续调与
			// 响应头已写出的请求照样扣住：改用之后响应头不比不改用时更早写出
			if !pw.protected() {
				pw.unpin()
			}
			pw.release()
			targetWait.release()
			// 额度试探：源模型这次运行没有出结论的名额放开（目标模型另有自己的键）；原因只在真有名额要放开时求
			if probe.holdsSlot() {
				probe.settle(quotaProbeSettleWhy(err) + "，改用其他模型")
			}
			return service.generateForModel(clientCtx, requestCtx, cancel, generationStartedAt, *next, resourceID, destination, diag, run, nil)
		}
		// 改用的目标模型都没有成功：目标模型上的占位现在就归还，不带着它等源模型恢复（再来一轮按源模型占位，见 again）
		targetWait.release()
		if resume == nil && relay == nil && clientCtx.Err() == nil && requestCtx.Err() == nil {
			// 响应头已写出或是工具续调、还没有交出任何事件，这一轮以号池侧的原因结束：等一会儿用源模型再来一轮（见 pool_wait.go）。过载与额度试探先照常出结论，
			// 不在等待期间占着试探票与名额；等待中请求取消时按请求结束的错误结束
			if at, again := pw.again(finalErr); again {
				overload.settle(overloadSettleWhy(runErr))
				if probe.holdsSlot() {
					probe.settle(quotaProbeSettleWhy(runErr))
				}
				ended := pw.pause(requestCtx, at, finalErr)
				if ended == nil {
					if diag != nil {
						// 改用过其他模型、都没有成功：再来的是源模型，它交出的思考签名不记成目标模型签发的
						diag.fallbackModel = ""
					}
					return true
				}
				finalErr = ended
			}
		}
		// 最终出口：生成服务停止或重启结束的请求按 serviceStoppedError 返回（换号循环与改用其他模型都已按原来的取消处理完）
		err = endedRequestError(requestCtx, finalErr)
		pw.countLocalReject()
		var overloaded *aistudio.ModelOverloadedError
		if errors.As(err, &overloaded) {
			if overloaded.Kind == aistudio.ModelOverloadKindPaused {
				// 模型过载刹车拒绝（没有发往上游）：请求日志与用量账本单独记为 overload_paused
				api.MarkAccessLogOverloadPaused(requestCtx)
			}
			// 最近一小时的刹车拒绝、快速失败与换号用尽仍过载都在请求最终以它结束时计（刹车拒绝与账本 overload_paused 同口径）：改用其他模型时
			// 目标模型以过载结束的记为目标“不可用”、按源模型的错误结束，不到这里
			service.overloadGuard().noteEnd(overloaded.Kind)
		}
		// 试探请求以没有过载证据的错误结束（额度不足、全部冷却、号池繁忙、取消等）：解除刹车、不翻倍；以错误结束时不撤销扣住。原因按这次运行
		// 自己的结束错误（改用其他模型的目标领了试探票时，不写成源模型的错误）
		overload.settle(overloadSettleWhy(runErr))
		if probe.holdsSlot() {
			probe.settle(quotaProbeSettleWhy(runErr))
		}
		if activity != nil || relay != nil {
			api.SetAccessLogUpstreamBytes(requestCtx, relayUpstreamBytes(relay, activity))
		}
		api.SetAccessLogError(requestCtx, err)
		service.requests.finish(request.ID, finalRequestState(err), err)
		select {
		case destination <- aistudio.Event{Kind: aistudio.EventError, Err: err}:
		case <-clientCtx.Done():
		}
		cancel()
		close(destination)
		return false
	}
	// 试探票在票所属分区以外成功（多分区号池）时同样没有过载证据：解除，不翻倍
	overload.settle(overloadSettleWhy(nil))
	probe.settle("请求成功")
	if sourceRun || targetWait != nil {
		// 记一次放行：占位数按实测放行速度算（见 pool_wait.go）。改用的目标模型的运行记在目标模型上，没有目标那一份时不记（不记在源模型上）
		runWait.served()
	}
	forwarding = true
	var carry *relayCarry
	if relay != nil {
		// 续写运行：接着之前各次转发的累计（续写模式）；异常结束闸门不再生效、生成速度从第一个分块起算，不改这两项
		carry = relay.carry
	} else if diag != nil {
		diag.regenerations, diag.regenerationsBefore = regenerations, regenerationsBefore
		diag.firstHeldAt, diag.replyHeld = firstHeldAt, firstReplyHeld
	}
	next := service.forwardEvents(
		clientCtx, requestCtx, cancel, request.ID,
		first, source, destination, lease, temporaryCopies, activity, modelID, diag, carry,
	)
	if finishAttempt != nil {
		finishAttempt(nil)
	}
	if next == nil {
		return false
	}
	// long- 已交出后某一轮因账号失败交出续写状态（docs/anti-truncation.md 3.12.2 long- 部分）：转发已处理旧账号一次、读完旧事件流并释放旧租约（先释放
	// 再选新的，3.12.3），补一条失败的尝试记录（之前的账号在 attempts 里，账本与访问日志的目标账号是最后一个账号），按同一个 destination 与 requestCtx
	// 再开一次续写运行
	forwardedAttempt.Error = next.switched.Error()
	forwardedAttempt.DurationMS = time.Since(forwardedStartedAt).Milliseconds()
	api.AddAccessLogAttempt(requestCtx, forwardedAttempt)
	return service.generateForModel(clientCtx, requestCtx, cancel, generationStartedAt, relayRequest(request, entry, originalContents), resourceID, destination, diag, fallback, &longRelay{
		switched: next.switched, from: forwardedAttempt.Account, fromID: forwardedAccountID, label: forwardedAttempt.Account, channel: forwardedAttempt.Channel,
		tried: tried, authFailures: authFailures, quota: quota, carry: next,
	})
}

// recordForbiddenPause 记下一次 403 无权限（需要验证账号的 403 与带图 Interaction 请求的 403 不计入，由调用方判断）：同一账号在短时间内对多个模型
// 连续返回 403 无权限时自动暂停一段时间，不再参与调度（见 forbiddenTracker.record）
func (service *trackedService) recordForbiddenPause(lease *aistudio.AccountLease, accountID string, accountLabel string, modelID string) {
	now := time.Now()
	if pause, count, models := service.forbidden.record(accountID, modelID, now); pause {
		until := now.Add(forbiddenPause)
		reason := fmt.Sprintf("%d 分钟内 %d 个模型连续 %d "+forbiddenPauseReasonSuffix,
			int(forbiddenWindow/time.Minute), models, count)
		stateErr := service.pool.MarkCooldownIfGeneration(
			accountID, "", lease.ModelAccessGeneration(), lease.CheckedAt(), until, reason,
		)
		if stateErr == nil {
			service.requests.log(accountLabel, "WARN", fmt.Sprintf(
				"账号自动暂停 | 原因=%s | 暂停=%s | 恢复=%s",
				reason, forbiddenPause, until.Format(time.RFC3339),
			))
		}
	}
}

// modelDeniedOutcome 为单模型 403 的处理结果（见 applyModelDenied），由换号循环据此调整本次尝试的状态
type modelDeniedOutcome struct {
	// cooled 为已写入冷却或暂停（换号不退避）；modelForbidden 为写入了 403 冷却或整户暂停（仍计入连续失败上限）
	cooled, modelForbidden bool
	// otherChannel 为写入阶梯冷却后同账号另一通道可用（调用方放回候选、在那里再试一次）；exclude 为同账号的其他通道同样被暂停（只暂停这个模型的
	// 需要验证账号，或整户暂停），调用方把账号留在排除名单里（在 otherChannel 之后处理）
	otherChannel, exclude bool
	// stateErrs 为写入账号状态失败的错误（按发生顺序；调用方并入错误、不再重试）
	stateErrs []error
	// planLearned 为这次 403 是“订阅不含此模型”、写下了试用档记录（见 applyPlanLimited）
	planLearned bool
}

// applyModelDenied 处理生成本身返回的单模型 403 无权限（调用方已判断：没有文件绑定、不是登录失效、WAA 运行态失败或带图 Interaction 请求的 403）：
//   - 号池级 403：号池内多个账号对该模型连续 403、这段时间又没有任何成功，多半是 proof、请求形态等号池一侧的问题，不是账号没有权限：不写冷却、
//     不升档、不登记淘汰，按一般失败计入连续失败并退避（见 forbiddenSystemicAccounts）。需要验证账号（Your account must be verified …
//     verify-account）是账户级的问题，与模型和号池一侧都无关：不参与号池级 403 判定（大批账号同时要求验证时不能当成号池一侧的问题而不冷却）；
//   - 其余登记为 403 无权限账户（管理页单独列出）；需要验证账号、登记里只有这一个模型要求验证（见 verifyAccountWideModels）时只暂停这个模型
//     （两个通道，最长 verifyRequiredPause），不写阶梯冷却、不暂停整个账户、不释放也不淘汰 Worker；否则写单模型 403 的阶梯冷却，需要验证账号的
//     另外整户暂停调度。
//
// message 为写进登记与冷却原因的错误（含随后删除临时 Drive 副本的错误），err 为本次尝试本身的错误；deniedRequest 返回登记的请求概况，
// otherChannel 判断同账号另一通道现在是否可用（为 nil 时不判断）
func (service *trackedService) applyModelDenied(
	requestCtx context.Context, lease *aistudio.AccountLease, requestID string, accountID string, accountLabel string, modelID string,
	scope aistudio.PoolScope, message error, err error, deniedRequest func() *permissionDeniedRequest, otherChannel func() bool,
) modelDeniedOutcome {
	// 订阅不含此模型（试用档）：不进号池级 403 判定、不走阶梯冷却，按“号 × 模型 × 通道”记住（见 plan_limits.go）
	if service.planLimitedActive(err) {
		return service.applyPlanLimited(lease, accountID, accountLabel, modelID, message, deniedRequest, otherChannel)
	}
	var outcome modelDeniedOutcome
	verifyRequired := accountLevelPermissionDenied(err.Error())
	if !verifyRequired && service.forbidden.observeModelDenied(scope, accountID, modelID, time.Now()) {
		// 判定成立之前号池里的 403 已经登记为无权限账户：撤销号池里该模型自最近一次成功以来登记的全部条目（不只是判定记着的
		// 几个账号），免得修复后列表里留下一批正常账户
		service.dropSystemicPermissionDenied(scope, modelID, time.Now())
		service.requests.logRequestProgress(requestID, accountLabel, "WARN", fmt.Sprintf(
			"号池内 %d 分钟内至少 %d 个账号对模型 %s 返回 403 且没有成功，按号池级 403 处理，不冷却账号",
			int(forbiddenWindow/time.Minute), forbiddenSystemicAccounts, modelID,
		))
		return outcome
	}
	// 登记为 403 无权限账户，管理页单独列出（多半是没有同意 Google 的政策，重新获取认证文件上传后清除，见 permission_denied.go）
	recordedAt := time.Now()
	service.recordPermissionDenied(accountID, modelID, lease.Channel(), message.Error(), recordedAt, deniedRequest())
	if planLimitedDenied(err.Error()) {
		// TRIAL_PLAN_MODE=off：试用档记录照记、不挡，这句 403 照旧走下面的阶梯冷却（见 plan_limits.go 的 learnPlanLimitOff）
		service.learnPlanLimitOff(lease, accountID, accountLabel, modelID, recordedAt)
	}
	// verifyModelOnly：本请求按已冷却换号（与组织停用一样不计连续失败上限、不退避，只受每请求换号硬上限约束），不在同账号另一通道再试（两个通道都已暂停）
	if verifyRequired && len(service.permissionDenied.verifyModels(accountID)) < verifyAccountWideModels {
		if stateErr := service.markModelVerifyRequired(lease, accountLabel, modelID); stateErr != nil {
			outcome.stateErrs = append(outcome.stateErrs, stateErr)
		} else {
			outcome.cooled = true
		}
		outcome.exclude = true
		return outcome
	}
	cooldownScope := lease.CooldownScope(modelID)
	deniedAt := time.Now()
	until, level := service.forbidden.recordModel(accountID, cooldownScope, deniedAt)
	// 档位随上面的 403 登记写盘（见 permissionDeniedLevel）：重启后冷却到期再 403 时接着升档，不从第 1 档重新计
	service.permissionDenied.setLevel(accountID, modelID, lease.Channel(), level, deniedAt, until)
	reason := forbiddenModelReasonPrefix + message.Error()
	if stateErr := service.pool.MarkCooldownIfGeneration(
		accountID, cooldownScope, lease.ModelAccessGeneration(), lease.CheckedAt(), until, reason,
	); stateErr != nil {
		outcome.stateErrs = append(outcome.stateErrs, stateErr)
	} else {
		outcome.cooled, outcome.modelForbidden = true, true
		service.requests.log(accountLabel, "WARN", fmt.Sprintf(
			"账号冷却 | 类型=无权限 | 范围=%s | 恢复=%s | 档位=%d",
			cooldownScope, until.Format(time.RFC3339), level,
		))
		if otherChannel != nil && otherChannel() {
			outcome.otherChannel = true
		}
		service.retireCooledWorker(accountID, modelID, aistudio.QuotaCooldown{Until: until, Kind: "无权限", Reason: reason})
	}
	if verifyRequired {
		// 需要验证账号、登记里两个及以上模型要求验证：整个账户暂停调度（全部模型与通道），直到在管理页验证通过、认证文件更新（这两处按
		// forbiddenCooldown 与其他 403 冷却一起清除）或管理页清除 403 记录（只解除需要验证账号的暂停，按 verifyCooldown，见
		// liftVerifyRequiredPauses）；verifyRequiredPause 只是兜底的上限，到期后再 403 会重新暂停。检查时间取现在（不取租约时间）：
		// 403 之前就取得、之后才成功的请求清不掉它（原先它们按租约时间清掉暂停，账户又被调度、再 403、再释放 Worker）
		now := time.Now()
		pauseUntil := now.Add(verifyRequiredPause)
		pauseReason := verifyRequiredPauseReason
		write, stateErr := service.pool.TryMarkCooldownIfGeneration(
			accountID, "", lease.ModelAccessGeneration(), now, pauseUntil, pauseReason,
		)
		switch {
		case stateErr != nil:
			outcome.stateErrs = append(outcome.stateErrs, stateErr)
		case write == aistudio.CooldownWritten || write == aistudio.CooldownKeptLater:
			outcome.cooled, outcome.modelForbidden = true, true
			// 同账号的其他通道同样被暂停：不在同账号上再试
			outcome.exclude = true
			service.requests.log(accountLabel, "WARN", fmt.Sprintf(
				"账号暂停调度 | 原因=%s | 恢复=验证通过、认证文件更新或清除 403 记录（最迟 %s） | 需要验证的模型=%s",
				pauseReason, pauseUntil.Format(time.RFC3339), strings.Join(service.permissionDenied.verifyModels(accountID), "、"),
			))
			// 暂停期间账号不是任何模型的候选：立即登记释放它的驻留 Worker（本请求还持有租约，请求结束后关闭），
			// 不按冷却淘汰等分区内有可接替账户、不排空、不启替补，关闭后只补齐预热（见 worker_unschedulable.go）
			service.workers.releaseUnschedulable(accountID, unschedulableVerifyRequired)
		default:
			service.requests.log(accountLabel, "INFO", fmt.Sprintf("账号暂停未写入 | 类型=需要验证账号 | 原因=%s", write))
		}
	}
	return outcome
}

// channelFallback 返回判断“同一账号能否换通道重试”用的选号条件：去掉 PlaygroundFirst（降级判定的通道偏好，
// Playground 没有可用账号时本来就会退回其他通道），保留 BuildOnly、PlaygroundOnly 等硬性限制。
// 原先带着 PlaygroundFirst 判断，Playground 冷却后同一账号的 Build 通道永远不会被尝试
func channelFallback(selection aistudio.AccountSelection) aistudio.AccountSelection {
	selection.PlaygroundFirst = false
	return selection
}

// applyQuotaCooldown 在上游返回额度 429 时冷却该账号的模型（或整个账号），并记录日志；
// 每日限额且该模型已判定两个通道共用额度时，同时冷却另一个通道，避免请求再去另一个通道失败一次。
// 没有额度周期信息、上游也没给恢复时间的非全局限流（裸 “Quota exceeded”，cooldown.Escalate）按连续次数逐级加长冷却
// （见 rate_limit_guard.go）：pool 为请求的号池（号池级限流判定的范围），escalate 为这次失败能否升档（已向客户端输出后为假），
// fromGeneration 为错误来自生成本身（不是文件复制、附件上传等发出生成请求之前的步骤）。
// ok 表示 err 是额度错误；stateErr 为写入冷却状态失败的原因。冷却没有写入（模型目录已更新，或同账号取得租约更晚的请求已写回结果）时
// 如实记一行 INFO，不登记淘汰、不做通道共用额度的学习，ok 仍为真：调用方照常按已冷却换号。
// 额度错误带着 GeminiApiErrorDetails、却没有解析出额度指标时，在冷却日志之后另记一行“额度 429 详情未识别”（见 quota_detail_log.go）
func (service *trackedService) applyQuotaCooldown(
	lease *aistudio.AccountLease, accountLabel string, modelID string, err error, note string,
	pool aistudio.PoolScope, escalate bool, fromGeneration bool,
) (cooldown aistudio.QuotaCooldown, ok bool, stateErr error) {
	cooldown, ok = aistudio.QuotaCooldownForError(err, time.Now())
	if !ok {
		return cooldown, false, nil
	}
	// 最先登记、最后执行：排在冷却日志（含另一通道的同步冷却与淘汰登记）之后，各个返回路径都会写
	defer service.logUnparsedQuotaDetail(accountLabel, err)
	// 只有生成本身返回的裸限流逐级冷却：文件复制、附件上传（Drive）返回的 429 与模型额度无关（同 403 只处理生成本身的错误），
	// 照原路径只冷却本通道 30 秒，不建档位、不同步另一通道、不计入号池级限流，之后照常在同账号另一通道再试
	if cooldown.Escalate && fromGeneration {
		// IP 池按端口统计生成本身的裸限流 429（不同账号在同一端口上都被限流时冷却端口，见 proxy_pool.go）。在写完这次的逐级冷却之后再记：
		// 端口因此冷却时，回调撤回的逐级冷却包括这次刚写的（见 proxy_pool_egress.go）。规则 A 要的是这次之前的坏号状态：
		// applyRateLimitCooldown 先记坏号记忆，第 2 次裸限流当场标上坏号
		accountID := lease.Account().ID
		wasBad := service.workers.badAccountMemory().bad(accountID)
		cooldown, ok, stateErr = service.applyRateLimitCooldown(lease, accountLabel, modelID, cooldown, note, pool, escalate)
		service.workers.ipPool().rateLimited(accountID, wasBad)
		return cooldown, ok, stateErr
	}
	accountID := lease.Account().ID
	modelAccessScope := lease.CooldownScope(modelID)
	scopeLabel := modelAccessScope
	if cooldown.Global {
		modelAccessScope = ""
		scopeLabel = "全局"
	}
	// 不缩短已有的冷却：同账号并发请求刚写入的更长冷却（例如连续限流第 3 档的 30 分钟，或分钟限额、每日限额）仍生效且更晚时保留它，
	// 只推进检查时间（CooldownKeptLater）。原先无条件覆盖，租约稍晚的附件上传 429（只冷却本通道 30 秒）会把第 3 档缩短成 30 秒，
	// 驻留 Worker 的淘汰登记随之失去理由被丢掉，30 秒后账号又被选中白白失败一次
	write, effectiveUntil, stateErr := service.pool.TryExtendCooldownIfGeneration(
		accountID, modelAccessScope, lease.ModelAccessGeneration(), lease.CheckedAt(),
		cooldown.Until, cooldown.Reason,
	)
	if stateErr != nil {
		return cooldown, true, stateErr
	}
	suffix := ""
	if note != "" {
		suffix = " | " + note
	}
	if write != aistudio.CooldownWritten {
		// 保留了更晚的冷却时写它的恢复时间（实际生效的），不登记淘汰：原冷却写入时已经判断过
		recoverAt := cooldown.Until
		if write == aistudio.CooldownKeptLater {
			recoverAt = effectiveUntil
		}
		service.requests.log(accountLabel, "INFO", fmt.Sprintf(
			"账号冷却未写入 | 类型=%s | 范围=%s | 恢复=%s%s | 原因=%s%s",
			cooldown.Kind, scopeLabel, recoverAt.Format(time.RFC3339), quotaCooldownFields(cooldown), write.String(), suffix,
		))
		return cooldown, true, nil
	}
	// 账号进入长时间冷却后它的驻留 Worker 成了死槽位：空闲时立即淘汰，忙碌时等请求释放租约后淘汰（见 worker_retire.go）；
	// 放在函数结束时判断，按模型的冷却要等另一通道同步冷却后才知道是否所有启用通道都已冷却
	defer service.retireCooledWorker(accountID, modelID, cooldown)
	service.requests.log(accountLabel, "WARN", fmt.Sprintf(
		"账号冷却 | 类型=%s | 范围=%s | 恢复=%s%s%s",
		cooldown.Kind, scopeLabel, cooldown.Until.Format(time.RFC3339), quotaCooldownFields(cooldown), suffix,
	))
	if cooldown.Global || cooldown.Kind != dailyQuotaKind {
		return cooldown, true, nil
	}
	// 通道共用额度的判定按账户真实权益分开学习（Ultra 权益单独一组），不随 ULTRA_INCLUDE_PRO 变化：
	// 并入 Ultra 号池的 Pro 账户额度与 Ultra 不同，证据混进 Ultra 的判定后关掉开关也不会消失
	other, coolOther := service.quota.dailyLimitHit(accountID, modelID, service.pool.TierPoolOf(accountID), lease.Channel(), lease.CheckedAt(), time.Now())
	if !coolOther {
		return cooldown, true, nil
	}
	otherScope := aistudio.ChannelCooldownScope(other, modelID)
	if otherWrite, otherErr := service.pool.TryMarkCooldownIfGeneration(
		accountID, otherScope, lease.ModelAccessGeneration(), lease.CheckedAt(),
		cooldown.Until, "每日限额（与另一通道共用额度，同步冷却）: "+strings.TrimPrefix(cooldown.Reason, dailyQuotaKind+": "),
	); otherErr == nil && otherWrite == aistudio.CooldownWritten {
		service.requests.log(accountLabel, "WARN", fmt.Sprintf(
			"账号冷却 | 类型=%s | 范围=%s | 恢复=%s | 与另一通道共用额度，同步冷却",
			cooldown.Kind, otherScope, cooldown.Until.Format(time.RFC3339),
		))
	}
	return cooldown, true, nil
}

// quotaCooldownFields 为冷却日志补记上游给出的限额值、指标与额度计数的模型（核实各档位、各模型的真实上限）；没有时为空。
// 没有指标时写出状态 details 的类型（只用于排查裸 429 带了哪些没有解析的详情），没有 details 时不写
func quotaCooldownFields(cooldown aistudio.QuotaCooldown) string {
	fields := ""
	if cooldown.LimitValue != "" {
		fields += " | 上限=" + cooldown.LimitValue
	}
	if cooldown.Metric != "" {
		fields += " | 指标=" + cooldown.Metric
	}
	if cooldown.Model != "" {
		fields += " | 模型=" + cooldown.Model
	}
	if cooldown.Metric == "" && cooldown.DetailTypes != "" {
		fields += " | 详情类型=" + cooldown.DetailTypes
	}
	return fields
}

// coolingDownLong 判断租约账号在发出前被拦下的冷却是否为长时间冷却（剩余不少于 rotationMinRemaining），并返回它的恢复时间：
// AccountCoolingDownError 按其恢复时间；不带恢复时间的裸哨兵（测试替身）按 AccountLongCooling 判断，恢复时间为零值。
// 拦下它的是需要验证账号的冷却（整户或单个模型）时不算：那不是额度，不计每日类额度失败
func coolingDownLong(pool *aistudio.AccountPool, err error, accountID string, modelID string, now time.Time) (time.Time, bool) {
	var blocked *aistudio.AccountCoolingDownError
	if errors.As(err, &blocked) && blocked.VerifyParked() {
		return time.Time{}, false
	}
	if errors.As(err, &blocked) && !blocked.Until.IsZero() {
		return blocked.Until, blocked.Until.Sub(now) >= rotationMinRemaining
	}
	return time.Time{}, pool.AccountLongCooling(accountID, modelID, rotationMinRemaining)
}

// generateFailureLimit 为单个请求非额度类失败的换号上限
const generateFailureLimit = 5

// generateRetryBackoff 返回第 failures 次非额度类失败后换号前的等待时间：200ms 起翻倍，最长 2 秒
func generateRetryBackoff(failures int) time.Duration {
	delay := 200 * time.Millisecond
	for index := 1; index < failures && delay < 2*time.Second; index++ {
		delay *= 2
	}
	return min(delay, 2*time.Second)
}

// waitRetryBackoff 在换号前退避；请求被取消时返回错误
func waitRetryBackoff(ctx context.Context, failures int) error {
	timer := time.NewTimer(generateRetryBackoff(failures))
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// prefillRetryLimit 为每个请求因原生续写被拒、本账号不能马上重发而再试的上限（Playground 与 Build 两个通道各一次）
const prefillRetryLimit = 2

// autoToolRetryLimit 为每个请求因上游拒绝了带自动工具的请求、本账号不能马上去掉工具重发而再试的上限（本请求随即停用自动工具，之后不会再出现）
const autoToolRetryLimit = 1

// attemptDrainTimeout 为首事件超时取消尝试后等待上游事件流结束的上限
const attemptDrainTimeout = 5 * time.Second

// firstEventTimeoutError 表示本次尝试在首事件超时内没有收到任何上游事件。按上游超时处理：
// 满足 context.DeadlineExceeded（换号重试；不能再换号时对外 504），不额外冷却或标记账号
type firstEventTimeoutError struct {
	timeout time.Duration
}

func (e *firstEventTimeoutError) Error() string {
	return fmt.Sprintf("上游首事件超时：%s 内没有收到上游事件", e.timeout)
}

func (e *firstEventTimeoutError) Unwrap() error {
	return context.DeadlineExceeded
}

// firstEventDeadline 为一次尝试的首事件超时计时（FIRST_EVENT_TIMEOUT，0 为关闭）：开始向上游发送时启动，
// 收到首事件或尝试结束时停止，生成服务扣住上游已经返回的事件时暂停（见 PauseFirstEvent）；到时只取消本次尝试的上下文
type firstEventDeadline struct {
	timeout time.Duration
	cancel  context.CancelCauseFunc
	mu      sync.Mutex
	timer   *time.Timer
	stopped bool
	// paused 为生成服务扣住了上游已经返回的事件（见 PauseFirstEvent）：start 不再启动，RestartFirstEvent 照常重新起算
	paused bool
	// held 为本次尝试扣住过上游事件（不论是否开启首事件超时），写日志时据此区分“上游没有首事件”与“生成服务扣住中”
	held bool
	// heldAt 为这次发送扣住第一个上游事件的时刻（同一尝试内重发时清零，重发那次扣住时重新记）：扣住的事件要到调用出现才一起交出，
	// 请求日志的生成速度按它起算，不按放出的时刻（见 forwardEvents 的 firstChunkAt）
	heldAt time.Time
	fired  *firstEventTimeoutError
	// onHold、onRestart 为扣住上游事件、同一尝试内重发时的回调（见 observeHold）：通知请求上下文退出首事件前的固定期限、
	// 重新起算扣住期间的空闲计时。在 mu 内调用（锁顺序为 mu → 请求上下文的锁）
	onHold, onRestart func()
	// onContent 为 full- 扣住缓冲里有了第一个可见正文时的回调（见 MarkHeldContent、observeHeldContent）：通知请求上下文在扣住期间另按上游静默阈值
	// 判断（第 5 步）。在 mu 内调用（锁顺序同上）
	onContent func()
}

func newFirstEventDeadline(timeout time.Duration, cancel context.CancelCauseFunc) *firstEventDeadline {
	return &firstEventDeadline{timeout: timeout, cancel: cancel}
}

// start 开始计时；未启用、已开始或已停止时不做任何事
func (deadline *firstEventDeadline) start() {
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	if deadline.timeout <= 0 || deadline.timer != nil || deadline.stopped || deadline.paused {
		return
	}
	deadline.timer = time.AfterFunc(deadline.timeout, deadline.expire)
}

func (deadline *firstEventDeadline) expire() {
	deadline.mu.Lock()
	if deadline.stopped {
		deadline.mu.Unlock()
		return
	}
	deadline.stopped = true
	deadline.fired = &firstEventTimeoutError{timeout: deadline.timeout}
	err := deadline.fired
	deadline.mu.Unlock()
	deadline.cancel(err)
}

// FirstEventWindow 返回首事件超时（0 为关闭），供生成服务判断重新生成够不够时间（见 aistudio.FirstEventClock）
func (deadline *firstEventDeadline) FirstEventWindow() time.Duration {
	return deadline.timeout
}

// RestartFirstEvent 为同一尝试内的重发（续写回退、重新生成，都在任何事件交出之前）重新起算首事件计时：每次发送各有一个完整的
// FIRST_EVENT_TIMEOUT，几次生成加起来不会被计时打断。未启用时返回真；已触发（尝试正被取消）或已停止时返回假
func (deadline *firstEventDeadline) RestartFirstEvent() bool {
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	if deadline.timeout <= 0 {
		if !deadline.stopped {
			deadline.heldAt = time.Time{}
			if deadline.onRestart != nil {
				deadline.onRestart()
			}
		}
		return true
	}
	if deadline.stopped {
		return false
	}
	if deadline.timer != nil && !deadline.timer.Stop() {
		// 计时恰好到期，expire 正在等锁：照旧按首事件超时处理
		return false
	}
	deadline.paused = false
	deadline.heldAt = time.Time{}
	deadline.timer = time.AfterFunc(deadline.timeout, deadline.expire)
	if deadline.onRestart != nil {
		deadline.onRestart()
	}
	return true
}

// PauseFirstEvent 暂停首事件计时（见 aistudio.FirstEventClock）：工具约束要求必须调用时生成服务扣住上游已经返回的事件、等调用出现
// （见 aistudio/tool_guard.go），上游已经有了响应，不再按首事件超时放弃这次尝试；同一尝试内的重发照常经 RestartFirstEvent 重新起算。
// 不论是否开启首事件超时，都经 onHold 通知请求上下文退出首事件前的固定期限（见 generateContext.holdUpstream）。
// 已触发或已停止时不做任何事
func (deadline *firstEventDeadline) PauseFirstEvent() {
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	if deadline.stopped {
		return
	}
	if deadline.timeout > 0 {
		if deadline.timer != nil && !deadline.timer.Stop() {
			// 计时恰好到期，expire 正在等锁：照旧按首事件超时处理
			return
		}
		deadline.timer = nil
		deadline.paused = true
	}
	deadline.held = true
	if deadline.heldAt.IsZero() {
		deadline.heldAt = time.Now()
	}
	if deadline.onHold != nil {
		deadline.onHold()
	}
}

// MarkHeldContent 通知 full- 扣住缓冲里有了第一个可见正文（见 aistudio.FirstEventClock；包裹时为第一个有效 final 还原出的正文，带客户端函数时也包括
// 函数调用，思考不算）：经 onContent 让请求上下文在扣住期间另按上游静默阈值判断，到期只结束这一轮、断点续写（见 generateContext.markHeldContent）。
// 首事件计时本身不变（扣住时已暂停）。已触发、已停止或扣住没有生效（PauseFirstEvent 恰逢首事件计时到期、没有通知请求上下文）时不做任何事
func (deadline *firstEventDeadline) MarkHeldContent() {
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	if deadline.stopped || !deadline.held || deadline.onContent == nil {
		return
	}
	deadline.onContent()
}

// observeHold 登记扣住上游事件与同一尝试内重发时的回调（发送之前调用）
func (deadline *firstEventDeadline) observeHold(onHold, onRestart func()) {
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	deadline.onHold, deadline.onRestart = onHold, onRestart
}

// observeHeldContent 登记 full- 扣住缓冲里有了第一个可见正文时的回调（发送之前调用，见 MarkHeldContent）
func (deadline *firstEventDeadline) observeHeldContent(onContent func()) {
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	deadline.onContent = onContent
}

// holding 判断本次尝试扣住过上游事件（见 PauseFirstEvent）
func (deadline *firstEventDeadline) holding() bool {
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	return deadline.held
}

// heldSince 返回交出回复的那次发送扣住第一个上游事件的时刻，没有扣住过时为零值
func (deadline *firstEventDeadline) heldSince() time.Time {
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	return deadline.heldAt
}

// stop 停止计时，返回已经触发的超时错误（没有触发时为 nil）。停止与触发互斥：stop 返回 nil 后本次尝试不会再被取消
func (deadline *firstEventDeadline) stop() error {
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	deadline.stopped = true
	if deadline.timer != nil {
		deadline.timer.Stop()
	}
	if deadline.fired == nil {
		return nil
	}
	return deadline.fired
}

// drainAttemptEvents 读完已取消尝试的事件流，确认上游 goroutine 已经退出；超过 limit 仍未结束时返回 false
func drainAttemptEvents(source <-chan aistudio.Event, limit time.Duration) bool {
	if source == nil {
		return true
	}
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-source:
			if !ok {
				return true
			}
		case <-timer.C:
			return false
		}
	}
}

// startCutStage 返回首事件前期限到期时本次尝试停在哪一步（写进最终错误与进度日志）：streamOpened 为 Generate 已返回事件流，
// sameTime 为首事件与期限同时到达（首事件已丢弃）
func startCutStage(generated, streamOpened, sameTime bool, timing *requestPreparationTiming) string {
	switch {
	case sameTime:
		return "首事件与期限同时到达（已丢弃，未向客户端输出）"
	case !generated:
		return "文件复制或附件上传"
	case streamOpened:
		return "等待上游首事件"
	}
	current, _, _ := timing.snapshot(time.Now())
	if current == "流已建立" {
		return "等待上游首事件"
	}
	return current
}

var errStreamClosedBeforeFirstEvent = errors.New("AI Studio stream closed before first event")
var errStreamClosedBeforeFinish = errors.New("AI Studio stream closed before finish")

// firstGenerateEvent 等待首事件并在请求期限内完成错误流清理；onEvent 在收到第一个上游事件（含错误事件）时调用，
// 用于停止首事件超时，之后等待错误流结束的时间不再计入。EventReplyHeld（生成服务的非流式交出前扣住了一次发送的第一个事件，见
// aistudio/reply_hold.go）不是首事件：交给 onHeld（可为 nil）后接着等，不调用 onEvent
// firstEventGrace 为等首个事件期间到时在本请求的协程里调用一次的回调：wait 不大于 0 或 fire 为 nil 时不计时（模型过载试探的提前判定，
// 见 overloadRun.acceptGrace）；收到首个事件（含错误事件）之前到时才调用
type firstEventGrace struct {
	wait time.Duration
	fire func()
}

func firstGenerateEvent(ctx context.Context, source <-chan aistudio.Event, onWait func(), onEvent func(), onHeld func(), grace firstEventGrace) (aistudio.Event, error) {
	timer := time.NewTimer(streamStallThreshold)
	defer timer.Stop()
	wait := timer.C
	var graceC <-chan time.Time
	if grace.wait > 0 && grace.fire != nil {
		graceTimer := time.NewTimer(grace.wait)
		defer graceTimer.Stop()
		graceC = graceTimer.C
	}
	// take 处理读到的一个事件（ok 为假是事件流已关闭）：done 为真时返回 event、err
	take := func(event aistudio.Event, ok bool) (aistudio.Event, bool, error) {
		if !ok {
			// 本次尝试的上下文已结束时上游不再发错误事件、直接关闭事件流（aistudio/generate.go），与 ctx.Done 同时就绪时
			// select 可能先读到关闭：按 ctx 的错误返回（首事件超时、本服务期限、请求取消照常识别），不当成上游在首事件前断流
			if err := ctx.Err(); err != nil {
				return aistudio.Event{}, true, err
			}
			return aistudio.Event{}, true, errStreamClosedBeforeFirstEvent
		}
		if event.Kind == aistudio.EventReplyHeld {
			if onHeld != nil {
				onHeld()
			}
			return aistudio.Event{}, false, nil
		}
		if onEvent != nil {
			onEvent()
		}
		if event.Kind != aistudio.EventError {
			return event, true, nil
		}
		if event.Err == nil {
			event.Err = errors.New("AI Studio stream returned an empty error event")
		}
		for {
			select {
			case _, ok := <-source:
				if !ok {
					return aistudio.Event{}, true, event.Err
				}
			case <-ctx.Done():
				return aistudio.Event{}, true, ctx.Err()
			}
		}
	}
	for {
		select {
		case event, ok := <-source:
			if result, done, err := take(event, ok); done {
				return result, err
			}
		case <-wait:
			if onWait != nil {
				onWait()
			}
			wait = nil
		case <-graceC:
			graceC = nil
			// 同一时刻已经到了的上游事件（含流尾的过载）优先：先不阻塞地读一次，读到的按上面处理，之后才按到时调用
			select {
			case event, ok := <-source:
				if result, done, err := take(event, ok); done {
					return result, err
				}
			default:
			}
			grace.fire()
		case <-ctx.Done():
			return aistudio.Event{}, ctx.Err()
		}
	}
}

// inputTokenLimitError 判断上游返回的"输入 token 超过上限"（提示词过长）错误，400 与 429 两种写法都识别
func inputTokenLimitError(err error) bool {
	return aistudio.InputTokenLimitError(err)
}

// inputTokenCapError 判断是否为部分账号的输入上限错误（换通道或换更高权益账号可能放得下），见 aistudio.InputTokenCapError
func inputTokenCapError(err error) bool {
	return aistudio.InputTokenCapError(err)
}

// selectionErrorReplaces 判断选号失败的 acquireErr 要不要替换请求当前记下的错误 err：没有可用账号一类（ErrNoEligibleAccount）不盖掉
// 上一次尝试的错误；Worker 重建后在原账号重放时（replayUnavailable）借来的账号已不是补充池成员（errExtraMemberGone，replayAs 判断之后才恢复）
// 同样只是换号的理由，不盖掉 Worker 失败的原错误：否则之后的选号以没有可用账号一类结束时，请求以这个内部错误结束（对外 502）。
// 没有补充池时不会出现 errExtraMemberGone，与原来的判断相同
func selectionErrorReplaces(err error, acquireErr error, replayUnavailable bool) bool {
	if err != nil && errors.Is(acquireErr, aistudio.ErrNoEligibleAccount) {
		return false
	}
	return !(replayUnavailable && err != nil && errors.Is(acquireErr, errExtraMemberGone))
}

func retryableGenerateAccountError(ctx context.Context, err error) bool {
	// 抗截断救不回、按失败方式 error 返回的错误（full- 扣住期间已写出内容后救不回，见 aistudio/full_output.go）：本服务内不换号、不从头重来
	// （否则会在新账号上从第一轮整段重来、再救最多 ANTI_TRUNCATION_MAX_ROUNDS 轮），是否换渠道交给中转（docs/anti-truncation.md 3.7.4）
	var failed *aistudio.AntiTruncationFailedError
	if errors.As(err, &failed) {
		return false
	}
	// 拦截救援阶梯第 4 级的拦截换号（aistudio.BlockedSwitchError，docs/anti-truncation.md 3.12.2）：错误链上没有上游错误，照常换号接着写（不认它时
	// 下面按非 RPCError 不换号，full- 换号循环就此结束）
	if aistudio.BlockedSwitch(err) {
		return ctx.Err() == nil
	}
	if errors.Is(err, errStreamClosedBeforeFirstEvent) || errors.Is(err, aistudio.ErrAccountCoolingDown) {
		return true
	}
	// 借来的补充池账号发送时 Worker 不在了、要重开时已不是成员（见 extra_pool.go 的 errExtraMemberGone）：换号再试
	if errors.Is(err, errExtraMemberGone) {
		return ctx.Err() == nil
	}
	// 原生续写被拒、本账号不能马上重发：换号（指定账号在原账号）再试，下一次补用户消息（不冷却等见 generateWithRetry 的 prefillRetry）
	var prefillRetry *aistudio.PrefillRetryError
	if errors.As(err, &prefillRetry) {
		return ctx.Err() == nil
	}
	// 上游拒绝了带自动工具的请求、本账号不能马上去掉工具重发：换号（没有其他可用账号时在原账号排队，指定账号在原账号）再试，之后的尝试不带自动工具（见 generateWithRetry 的 autoToolRetry）
	var autoToolRetry *aistudio.AutoToolRetryError
	if errors.As(err, &autoToolRetry) {
		return ctx.Err() == nil
	}
	// 输入 token 超过上限与账号无关：即使上游按 429 返回也不换号（Playground 超限改走 Build 的那一次重试另行处理）
	if inputTokenLimitError(err) {
		return false
	}
	var workerInitError *accountWorkerInitError
	if errors.As(err, &workerInitError) {
		return ctx.Err() == nil
	}
	// 读上游错误响应体时连接中断（收到了非 200 响应头，错误体没读到，见 aistudio.ResponseReadError）：请求未结束、原因不是取消或超时时
	// 按一般失败换号（计入连续失败上限并退避）。它不是 RPCError，不按状态码冷却、不算额度失败、不触发 MODEL_FALLBACKS；
	// 首事件超时取消本次尝试读出的取消错误已在发送处换成 firstEventTimeoutError，原因是超时的照下面的期限规则处理
	var readError *aistudio.ResponseReadError
	if errors.As(err, &readError) && ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var rpcError *aistudio.RPCError
	if !errors.As(err, &rpcError) {
		return false
	}
	return rpcError.StatusCode == http.StatusUnauthorized || rpcError.StatusCode == http.StatusForbidden || rpcError.StatusCode == http.StatusNotFound ||
		rpcError.StatusCode == http.StatusTooManyRequests || rpcError.StatusCode >= http.StatusInternalServerError
}

func (service *trackedService) lifecycleRequestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	requestCtx, cancel := context.WithTimeout(ctx, time.Duration(service.timeout.Load()))
	stopLifecycle := context.AfterFunc(service.lifecycle, cancel)
	return requestCtx, func() {
		stopLifecycle()
		cancel()
	}
}

// generateRequestContext 为生成请求建立上下文（见 generate_context.go）：首事件前期限与首事件后空闲期限按此刻的 REQUEST_TIMEOUT，
// 总时长上限按 generateMaxDurationFor（maxDuration 大于 0 时用它，测试调低）；生成服务停止时随之取消。
// 其他数据请求（CountTokens、视频、转写）仍用 dataRequestContext，整段受 REQUEST_TIMEOUT 限制
func (service *trackedService) generateRequestContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	service.lifecycleMu.Lock()
	if service.state.Load() != serviceRunning || service.dataContext == nil {
		service.lifecycleMu.Unlock()
		return nil, nil, &serviceStoppedError{}
	}
	timeout := time.Duration(service.timeout.Load())
	maxDuration := generateMaxDurationFor(timeout)
	if limit := time.Duration(service.maxDuration.Load()); limit > 0 {
		maxDuration = max(limit, timeout)
	}
	requestCtx := newGenerateContext(ctx, time.Now(), timeout, maxDuration)
	// 生成服务停止或重启时结束请求并记下原因：最终出口按 serviceStoppedError 返回（见 service_stopped.go）
	detach := watchServiceStop(service.dataContext, requestCtx.stopService)
	service.lifecycleMu.Unlock()
	return requestCtx, func() {
		// 生成服务正在停止或重启、登记的回调已经触发时按服务停止结束（见 watchServiceStop）
		if detach() {
			requestCtx.stopService()
		}
		requestCtx.cancel()
	}, nil
}

func (service *trackedService) dataRequestContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	service.lifecycleMu.Lock()
	if service.state.Load() != serviceRunning || service.dataContext == nil {
		service.lifecycleMu.Unlock()
		return nil, nil, &serviceStoppedError{}
	}
	timeoutCtx, cancelTimeout := context.WithTimeout(ctx, time.Duration(service.timeout.Load()))
	// 生成服务停止或重启时以 errServiceStoppedCause 取消（Err() 仍是 context.Canceled），最终出口按 serviceStoppedError 返回（见 service_stopped.go）
	requestCtx, cancelCause := context.WithCancelCause(timeoutCtx)
	detach := watchServiceStop(service.dataContext, func() { cancelCause(errServiceStoppedCause) })
	service.lifecycleMu.Unlock()
	return requestCtx, func() {
		// 与 generateRequestContext 相同：生成服务正在停止或重启、登记的回调已经触发时按服务停止结束（见 watchServiceStop）
		if detach() {
			cancelCause(errServiceStoppedCause)
		}
		cancelCause(context.Canceled)
		cancelTimeout()
	}, nil
}

// forwardEvents 把这次尝试的事件流转发给下游，结束时释放租约、记录结果并关闭事件流。
// long- 已交出后的救援换号（第 7 步，docs/anti-truncation.md 3.12.2 long- 部分，见 resume_switch.go）：生成服务交出 *aistudio.ResumableError（流内错误）时
// 不转发，按 settleStreamError 处理旧账号一次（不升档）、读完旧事件流、释放旧租约，返回“需要续写”（relayCarry，带续写状态与这次的累计）；请求级的取消、
// 访问日志的结果字段、请求登记的结束与关闭事件流都不做（续写运行接着用同一个 requestCtx 与 destination）。carry 不为 nil 时以“续写模式”进入：工具调用数、
// 回复指纹、可见正文字节数与事件数、首个分块时间、交出观测与上游网络字节接着 carry 累计，用量不累计（新一次交出的用量已包含续写状态里的合并用量），
// ABNORMAL_FINISH_ERROR 的闸门不再生效，本请求已有正文、上游静默从进入时起按阈值查
func (service *trackedService) forwardEvents(
	clientCtx context.Context,
	requestCtx context.Context,
	cancel context.CancelFunc,
	requestID string,
	first aistudio.Event,
	source <-chan aistudio.Event,
	destination chan<- aistudio.Event,
	lease *aistudio.AccountLease,
	temporaryCopies *aistudio.TemporaryFileCopies,
	activity *upstreamActivity,
	requestedModelID string,
	diag *generationDiagnostics,
	carry *relayCarry,
) (relayed *relayCarry) {
	state := "completed"
	var requestErr error
	accountLabel := ""
	var guard *downgradeGate
	var usage *aistudio.Usage
	toolCalls := 0
	// upstreamBase 为续写模式之前各次转发的上游网络字节（访问日志的网络字节按整个请求累计）
	var upstreamBase int64
	if carry != nil {
		toolCalls, upstreamBase = carry.toolCalls, carry.upstreamBytes
	}
	upstreamBytes := func() int64 {
		if activity == nil {
			return upstreamBase
		}
		return upstreamBase + activity.bytes.Load()
	}
	// firstChunkAt 为这次生成首个上游分块到达的时刻，laterOutput 为之后还有交出内容的分块：请求日志的生成速度只计这之后
	// （见 api.SetAccessLogFirstOutput）。同账号重新生成、换号与改用其他模型都在任何事件交到这里之前，首个分块取自交出回复的那次生成；
	// 生成服务扣住过上游事件（工具约束要求必须调用，扣住的思考与正文到调用出现才一起放出，见 aistudio/tool_guard.go）时按扣住第一个
	// 事件的时刻（diag.firstHeldAt），不按放出的时刻。只有一个分块时测不出速度，不写；思考正文不返回（HideThinking）而用量带思考 token
	// 时同样不写：没有返回的思考事件不经这里，首个分块晚于思考开始，扣掉的时长里仍有思考 token
	var firstChunkAt time.Time
	laterOutput := false
	if carry != nil {
		firstChunkAt, laterOutput = carry.firstChunkAt, carry.laterOutput
	}
	publishFirstOutput := func() {
		if laterOutput && !diag.hiddenThinkingTokens(usage) {
			api.SetAccessLogFirstOutput(requestCtx, firstChunkAt)
		} else {
			api.SetAccessLogFirstOutput(requestCtx, time.Time{})
		}
	}
	// outcome 为交给下游的回复的抗截断观测（见 reply_tail.go）：是否交出过正文、思考或调用，可见正文字节数与结尾形态（tail 与接上客户端
	// 预填充的 tail_kind），失败的请求也写。
	// 开了降级判定时下游是判定闸门：判定为降级时按闸门实际放给协议层的内容改写（见 downgradeGate.publishDelivery）
	outcome := newReplyOutcome(diag.replyPrefill())
	if carry != nil {
		outcome = carry.outcome
	}
	publishOutcome := func() {
		guard.publishDelivery(requestCtx, outcome.delivered, outcome.bytes, outcome.tail(), outcome.kind())
	}
	// 清理与 panic 恢复最先注册：之后任何一步（含下面取账号、接上降级判定、核对服务模型等前置步骤）panic 都转成错误事件结束本请求，
	// 照常释放租约、记录结果并关闭事件流，不让进程退出。原先注册在约百行前置步骤之后，前置步骤 panic 时 generateWithRetry 的恢复
	// 看到已交给本函数就直接返回：租约永久占用、事件流不关闭，协议层一直等（开着数据型心跳时还会一直写心跳）
	// 需要续写（relayed 不为 nil）时不取消请求：cancel 是 generateWithRetry 传入的请求级取消函数，续写运行在同一个 requestCtx 上接着选号与发送
	defer func() {
		if relayed == nil {
			cancel()
		}
	}()
	defer func() {
		if value := recover(); value != nil {
			// panic：不再续写，照常按失败结束本请求
			relayed = nil
			if accountLabel == "" {
				accountLabel = leaseAccountLabel(lease)
			}
			requestErr = service.recoveredPanic(requestID, accountLabel, "转发上游事件", value)
			state = "failed"
			if activity != nil || carry != nil {
				api.SetAccessLogUpstreamBytes(requestCtx, upstreamBytes())
			}
			api.SetAccessLogGenerationResult(requestCtx, usage, toolCalls)
			publishFirstOutput()
			publishOutcome()
			if clientCtx.Err() == nil {
				select {
				case destination <- aistudio.Event{Kind: aistudio.EventError, Err: requestErr}:
				case <-clientCtx.Done():
				}
			}
			// 与正常截断相同：先取消上游并限时读完它的事件流，确认上游 goroutine 退出后再释放租约
			cancel()
			if !drainAttemptEvents(source, attemptDrainTimeout) {
				service.requests.logRequestProgress(requestID, accountLabel, "WARN", "转发 panic 后上游事件流未及时结束")
			}
		}
		if relayed != nil {
			// 需要续写：旧事件流已读完，只清理临时文件副本、释放旧租约（续写运行在它释放之后才选号，不会两个租约同时占着）；访问日志的结果字段、
			// 交出观测、请求登记的结束与关闭事件流都留给续写运行
			if temporaryCopies != nil {
				if err := temporaryCopies.Cleanup(); err != nil {
					service.requests.log(accountLabel, "WARN", "临时文件清理失败 | 错误="+err.Error())
				}
			}
			if err := lease.Release(); err != nil {
				service.requests.logRequestProgress(requestID, accountLabel, "WARN", "救援换号前释放原账号租约失败 | 原因="+progressReason(err))
			}
			return
		}
		if activity != nil || carry != nil {
			api.SetAccessLogUpstreamBytes(requestCtx, upstreamBytes())
		}
		api.SetAccessLogGenerationResult(requestCtx, usage, toolCalls)
		publishFirstOutput()
		publishOutcome()
		if temporaryCopies != nil {
			if err := temporaryCopies.Cleanup(); err != nil {
				service.requests.log(accountLabel, "WARN", "临时文件清理失败 | 错误="+err.Error())
			}
		}
		if err := lease.Release(); err != nil {
			state = "failed"
			requestErr = errors.Join(requestErr, err)
			if clientCtx.Err() == nil {
				select {
				case destination <- aistudio.Event{Kind: aistudio.EventError, Err: err}:
				case <-clientCtx.Done():
				}
			}
		}
		if rejection := guard.rejection(); rejection != nil {
			// 降级判定拒绝了这次回复并取消了上游：记为失败并写明原因，而不是"客户端取消"
			state, requestErr = "failed", rejection
		}
		api.SetAccessLogError(requestCtx, requestErr)
		service.requests.finish(requestID, state, requestErr)
		close(destination)
	}()
	if hook := forwardEventsPrologueHook.Load(); hook != nil {
		(*hook)(requestID)
	}
	trace := aistudio.TraceFromContext(requestCtx)
	// phase 为生成请求的上下文（见 generate_context.go）；测试直接传普通 context 时为 nil，不检查空闲
	phase := generateContextFrom(requestCtx)
	fallbackModel := ""
	if diag != nil {
		fallbackModel = diag.fallbackModel
	}
	replyBytes := 0
	// terminal 为这次请求的结果已经定下（结束事件、错误事件或换成错误的异常结束），terminalDelivered 为终态事件已经交给下游：
	// 终态定下之后的事件不再转发，只等上游事件流关闭；终态在交给下游时请求上下文先结束的，terminal 为真而 terminalDelivered 为假
	terminal, terminalDelivered := false, false
	accountLabel = lease.Account().Config.Label
	// 降级判定要知道本次的账号与通道（Build 通道的 CountTokens 在同一账号上计数）
	guard = diag.guard()
	guard.attach(lease, requestCtx)
	// 上游标明的模型：Build 通道前面的内容块沿用请求的模型名，最后一块（含最终用量）报告实际服务的模型，
	// 所以每次变化都核对；管理日志里的"模型"仍是请求的模型，实际模型另记
	servedModel, servedMismatch := "", false
	noteServedModel := func(model string) {
		if model == "" || model == servedModel {
			return
		}
		servedModel = model
		if !servedMismatch {
			servedMismatch = service.servedModelDiffers(requestCtx, requestID, accountLabel, requestedModelID, model, string(lease.Channel()))
		}
	}
	noteServedModel(first.ProviderModel)
	accessGeneration := lease.ModelAccessGeneration()
	modelID := strings.TrimPrefix(strings.TrimSpace(first.ProviderModel), "models/")
	var lastEventAt time.Time
	lastEventKind := "-"
	reasoningEvents := 0
	contentEvents := 0
	// replyDigest 对回复正文计算指纹，用于在诊断中找出内容完全相同的回复（不保存内容本身）
	replyDigest := sha256.New()
	if carry != nil {
		// 续写模式：接着之前各次转发累计（客户端只看到一条回复，指纹、字节数与事件数按整条回复）
		replyDigest, replyBytes, reasoningEvents, contentEvents = carry.replyDigest, carry.replyBytes, carry.reasoningEvents, carry.contentEvents
	}
	stalled := false
	stallTimer := time.NewTimer(streamStallThreshold)
	if !stallTimer.Stop() {
		<-stallTimer.C
	}
	defer stallTimer.Stop()
	var stall <-chan time.Time
	resetStallTimer := func() {
		if !stallTimer.Stop() {
			select {
			case <-stallTimer.C:
			default:
			}
		}
		stallTimer.Reset(streamStallThreshold)
		stall = stallTimer.C
	}
	// 首事件后空闲期限（见 generate_context.go）：上游连续 idleLimit 没有事件、也没有网络字节时以本服务期限错误结束；
	// 向下游交付被阻塞的时间不算上游空闲（只在接收处检查，交付完成后重新计时；下游一直不读由总时长上限兜底）。
	// 计时器到时才复查实际空闲时间，不在每个事件上重设
	idleLimit := phase.idleTimeout()
	lastProgress := time.Now()
	var idleTimer *time.Timer
	var idle <-chan time.Time
	if idleLimit > 0 {
		idleTimer = time.NewTimer(idleLimit)
		defer idleTimer.Stop()
		idle = idleTimer.C
	}
	// 正文开始后的上游静默（第 5 步，docs/anti-truncation.md 3.13）：long-、full- 请求（登记过续写各轮的结束函数，见 generateContext.quietTimeout）
	// 从第一个正文事件（正文或客户端函数调用，思考不算）起，上游连续 quietLimit 没有活动（事件或网络字节，与空闲期限同一来源：有字节而没有正文
	// 事件时不算静默）就只结束这一轮（RoundDeadlineError{Stage: quiet}），生成服务断点续写；本请求一旦有了正文，之后各轮都这样查。没有登记这一轮、
	// 这一轮已结束过一次时不做任何事（首事件后空闲期限照旧）；不结束整个请求。普通请求与 Build 单次调用（生成期间没有任何上游字节）不计时（见 quietTimeout）。
	// 与空闲期限一样只在到时复查实际静默时间
	var quietLimit time.Duration
	var quietTimer *time.Timer
	var quiet <-chan time.Time
	quietChecked := false
	defer func() {
		if quietTimer != nil {
			quietTimer.Stop()
		}
	}()
	// publishResult 把网络字节、用量与工具调用数写进访问日志，每次把错误事件交给下游之前调用：API 层收到错误事件就结束请求并记录
	// 访问日志（requests.db、request.finished），不等事件流关闭；截断后还要读完事件流（最长 attemptDrainTimeout）时只在 defer 里写会丢失。
	// defer 里的同样写入保留，作为正常结束与终态路径的兜底（重复写为覆盖）
	publishResult := func() {
		api.SetAccessLogUpstreamBytes(requestCtx, upstreamBytes())
		api.SetAccessLogGenerationResult(requestCtx, usage, toolCalls)
		publishFirstOutput()
		publishOutcome()
	}
	finishFromContext := func() {
		if terminalDelivered {
			// 终态已经交给下游、只在等上游事件流关闭时请求上下文结束（生成服务停止或重启、客户端断开、管理端取消、总时长上限到期）：
			// 只结束上游与租约，结果仍按终态记录，不把已完整交出的回复记成失败或取消（与下面空闲期限到期时的终态分支一致）。
			// 原先这里一律按上下文的错误改写：停服时已完整的回复被记成 503 service_stopped（再早是取消）
			return
		}
		if clientCtx.Err() != nil && !terminal {
			// 下游（客户端或协议层）先结束了：记下断开前上游的状态，配合 request.finished 的断开现场判断是不是长时间零字节后被掐断
			now := time.Now()
			upstreamQuiet, elapsed := "无", "-"
			if !lastEventAt.IsZero() {
				upstreamQuiet = now.Sub(lastEventAt).Round(time.Millisecond).String()
			}
			if phase != nil {
				elapsed = now.Sub(phase.startedAt).Round(time.Millisecond).String()
			}
			service.requests.logRequestProgress(requestID, accountLabel, "WARN", fmt.Sprintf(
				"下游已断开，结束转发 | 阶段=流中 | 已用时=%s | 距上游最近事件=%s | 最近事件=%s | 推理=%d | 正文=%d | %s",
				elapsed, upstreamQuiet, lastEventKind, reasoningEvents, contentEvents, activity.logFields(now)))
		}
		requestErr = endedRequestError(requestCtx, requestCtx.Err())
		if cause := phase.deadlineCause(); cause != nil {
			// 本服务的空闲期限或总时长上限：错误写明是哪一段与已输出的事件数，仍满足 context.DeadlineExceeded（对外 504）
			cut := cause.withOutput(reasoningEvents, contentEvents)
			requestErr = cut
			if !terminal {
				now := time.Now()
				service.requests.logRequestProgress(requestID, accountLabel, "WARN", fmt.Sprintf(
					"本服务期限截断 | 阶段=%s | 期限=%s | 已用时=%s | 最近事件=%s | 推理=%d | 正文=%d | %s",
					cut.stage.label(), cut.limit, now.Sub(phase.startedAt).Round(time.Millisecond),
					lastEventKind, reasoningEvents, contentEvents, activity.logFields(now)))
				trace.Note("本服务期限截断: " + cut.Error())
			}
		}
		state = finalRequestState(requestErr)
		if requestErr == nil || terminal || clientCtx.Err() != nil {
			return
		}
		publishResult()
		select {
		case destination <- aistudio.Event{Kind: aistudio.EventError, Err: requestErr}:
		case <-clientCtx.Done():
		}
	}
	pendingFirst := true
	verified := false
	// ABNORMAL_FINISH_ERROR：请求开始时打开时，没有交出内容就以异常原因结束的回复换成错误（见 abnormal_finish.go）；续写模式下回复早已交出内容，不再生效
	abnormal := diag.abnormalFinishGateFor()
	if carry != nil {
		abnormal = &abnormalFinishGate{}
		// 本请求早已有正文：上游静默从进入续写模式起按阈值查（第 5 步；Build 单次调用与普通请求照 quietTimeout 不查）
		quietChecked = true
		if quietLimit = phase.quietTimeout(); quietLimit > 0 {
			quietTimer = time.NewTimer(quietLimit)
			quiet = quietTimer.C
		}
	}
	for {
		var event aistudio.Event
		var ok bool
		if pendingFirst {
			event = first
			ok = true
			pendingFirst = false
		} else {
			select {
			case event, ok = <-source:
			case <-stall:
				stalled = true
				stall = nil
				service.requests.logRequestProgress(requestID, accountLabel, "WARN", fmt.Sprintf(
					"事件流停顿 | 模型=%s | 已等待=%s | 最近事件=%s | 推理=%d | 正文=%d | %s",
					modelID, streamStallThreshold, lastEventKind, reasoningEvents, contentEvents,
					activity.logFields(time.Now()),
				))
				continue
			case <-quiet:
				now := time.Now()
				if remaining := quietLimit - activity.quietFor(now, lastProgress); remaining > 0 {
					quietTimer.Reset(remaining)
					continue
				}
				if !terminal {
					// 只结束登记的这一轮（续写进度接收方写一行“正文开始后上游静默”，见 long_output.go 的 quietLoggedInterrupt）；没有登记或已结束过一次时
					// 返回假，照旧等空闲期限
					phase.interruptLongRound(&aistudio.RoundDeadlineError{Stage: aistudio.RoundDeadlineQuiet, Reason: upstreamQuietReason(quietLimit)})
				}
				// 从此刻再过一个阈值复查（下一轮登记之后照样按它判断）
				quietTimer.Reset(quietLimit)
				continue
			case <-idle:
				now := time.Now()
				if remaining := idleLimit - activity.quietFor(now, lastProgress); remaining > 0 {
					idleTimer.Reset(remaining)
					continue
				}
				if !terminal && phase.interruptLongRound(&aistudio.RoundDeadlineError{
					Stage: aistudio.RoundDeadlineIdle, Reason: fmt.Sprintf("本服务首事件后空闲期限 %s 到期", idleLimit),
				}) {
					// long- 自动续写（第一轮起）：只结束当前这一轮，生成服务按断点续写接着写（救不回时已输出的内容完整返回、按 max_tokens
					// 结束，见 long_output.go）；从此刻再过一个空闲期限仍没有结束时按原规则结束整个请求
					activity.touch()
					idleTimer.Reset(idleLimit)
					continue
				}
				idle = nil
				expired := phase.expire(&serviceDeadlineError{
					stage: serviceDeadlineIdle, limit: idleLimit, elapsed: now.Sub(phase.startedAt),
				})
				if expired && terminal {
					// 终态已经交给下游：只结束上游与租约，结果仍按终态记录（不把已完整的回复记成失败）
					service.requests.logRequestProgress(requestID, accountLabel, "WARN", fmt.Sprintf(
						"终态后上游事件流 %s 内没有结束，结束转发 | 模型=%s | %s", idleLimit, modelID, activity.logFields(now)))
				} else {
					// 本服务空闲期限到期（已被其他原因结束时按那个原因）：往流里写错误后结束
					finishFromContext()
				}
				// 读完事件流确认上游 goroutine 退出后再返回，defer 随后释放租约（与首事件前取消尝试后的做法相同）
				if !drainAttemptEvents(source, attemptDrainTimeout) {
					service.requests.logRequestProgress(requestID, accountLabel, "WARN", "本服务期限截断后上游事件流未及时结束")
				}
				return
			case <-requestCtx.Done():
				finishFromContext()
				return
			}
		}
		if !ok {
			if err := requestCtx.Err(); err != nil {
				finishFromContext()
			} else if !terminal {
				requestErr = errStreamClosedBeforeFinish
				state = "failed"
				publishResult()
				select {
				case destination <- aistudio.Event{Kind: aistudio.EventError, Err: requestErr}:
				case <-clientCtx.Done():
				}
			}
			return
		}
		now := time.Now()
		if stalled {
			service.requests.logRequestProgress(requestID, accountLabel, "INFO", fmt.Sprintf(
				"事件流恢复 | 模型=%s | 停顿=%s | 当前事件=%s",
				modelID, now.Sub(lastEventAt).Round(time.Millisecond), event.Kind,
			))
			stalled = false
		}
		lastEventAt = now
		lastProgress = now
		lastEventKind = string(event.Kind)
		if !quietChecked && !terminal && startsReplyBody(event) {
			// 第一个正文事件：本请求登记过续写各轮的结束函数（long-、full-）时开始计上游静默
			quietChecked = true
			if quietLimit = phase.quietTimeout(); quietLimit > 0 {
				quietTimer = time.NewTimer(quietLimit)
				quiet = quietTimer.C
			}
		}
		if firstChunkAt.IsZero() {
			firstChunkAt = now
			if diag != nil && !diag.firstHeldAt.IsZero() && diag.firstHeldAt.Before(now) {
				firstChunkAt = diag.firstHeldAt
			}
		} else if !laterOutput && deliversContent(event) {
			laterOutput = true
		}
		api.MarkAccessLogUpstreamEvent(requestCtx)
		if diag != nil && diag.replyHeld && !event.ReceivedAt.IsZero() {
			// 非流式交出前扣住的事件：排查记录按上游到达的时刻记（首字慢、中途停顿按上游的实际情况判断），不按这次发送结束时放出的时刻
			trace.RecordEventAt(event, event.ReceivedAt)
		} else {
			trace.RecordEvent(event)
		}
		switch event.Kind {
		case aistudio.EventReasoning:
			reasoningEvents++
		case aistudio.EventText:
			contentEvents++
			replyDigest.Write([]byte(event.Text))
			replyBytes += len(event.Text)
			outcome.write(event.Text)
		case aistudio.EventUsage:
			if event.Usage != nil {
				usage = event.Usage
			}
		case aistudio.EventToolCall:
			if event.ToolCall != nil {
				toolCalls++
				outcome.noteCall()
			}
		}
		noteServedModel(event.ProviderModel)
		if terminal {
			continue
		}
		// 还没交出内容时不算内容的事件（用量、思考签名、来源、引用）先扣住到第一个内容事件或结束事件，结束事件是异常原因时换成错误
		// （ABNORMAL_FINISH_ERROR，见 abnormal_finish.go）
		var abnormalErr *aistudio.AbnormalFinishError
		if event.Kind != aistudio.EventError {
			var hold bool
			if hold, abnormalErr = abnormal.admit(event); hold {
				resetStallTimer()
				continue
			}
		}
		var resumable *aistudio.ResumableError
		if event.Kind == aistudio.EventError && errors.As(event.Err, &resumable) && resumable.State != nil && guard.rejection() == nil &&
			clientCtx.Err() == nil && requestCtx.Err() == nil {
			// long- 救援换号（第 7 步）：这一轮因账号失败交出续写状态，不转发。旧账号的状态只在这里处理一次（4xx 证据一行、401 经复核标记、额度 429 写一次
			// 不升档的冷却，端口限流计数与坏号记忆各记一次，docs/anti-truncation.md 3.12.2 共同部分第 3 条：生成服务的“准备换号”进度只写日志）；
			// 异常结束闸门扣住的事件照原顺序先放出；读完旧事件流（确认上游 goroutine 退出），defer 随后释放旧租约
			// 拦截换号（aistudio.BlockedSwitchError，docs/anti-truncation.md 3.12.2）不是账号失败：旧账号不经 settleStreamError（它对这个错误本来什么都
			// 不做，这里只是兜底）
			if !aistudio.BlockedSwitch(event.Err) {
				if stateErr := service.settleStreamError(
					requestCtx, requestID, accountLabel, lease, requestedModelID, event.Err, fmt.Sprintf("自动续写第 %d 轮", resumable.Round),
				); stateErr != nil {
					service.requests.logRequestProgress(requestID, accountLabel, "WARN", "救援换号前写回账号状态失败 | 原因="+progressReason(stateErr))
				}
			}
			for _, held := range abnormal.release() {
				if fallbackModel != "" {
					service.fallbackSignatures.rememberEvent(fallbackModel, held)
				}
				select {
				case destination <- held:
					outcome.delivered = outcome.delivered || deliversContent(held)
				case <-requestCtx.Done():
				}
			}
			if !drainAttemptEvents(source, attemptDrainTimeout) {
				service.requests.logRequestProgress(requestID, accountLabel, "WARN", "救援换号前原账号的上游事件流未及时结束")
			}
			relayed = &relayCarry{
				switched: resumable, toolCalls: toolCalls, replyDigest: replyDigest, replyBytes: replyBytes, reasoningEvents: reasoningEvents,
				contentEvents: contentEvents, firstChunkAt: firstChunkAt, laterOutput: laterOutput, outcome: outcome, upstreamBytes: upstreamBytes(),
			}
			return relayed
		}
		if event.Kind == aistudio.EventError {
			requestErr = event.Err
			if stateErr := service.settleStreamError(requestCtx, requestID, accountLabel, lease, requestedModelID, event.Err, "已输出内容后"); stateErr != nil {
				requestErr = errors.Join(requestErr, stateErr)
				event.Err = requestErr
			}
			// 账号按原错误处理完之后：生成服务停止或重启结束的请求交给客户端的是 serviceStoppedError（见 service_stopped.go）
			event.Err = endedRequestError(requestCtx, event.Err)
			requestErr = event.Err
			state = finalRequestState(event.Err)
			terminal = true
		}
		if event.Kind == aistudio.EventFinish {
			// 函数调用之后上游结束生成（见 aistudio/trailing.go）：拦截类原因作为这次请求的终止原因，原错误写 WARN 与错误详情
			api.SetAccessLogFinishReason(requestCtx, cmp.Or(aistudio.TrailingFinishReason(event.TrailingError), event.FinishReason))
			if event.TrailingError != nil {
				service.settleTrailingError(requestCtx, requestID, accountLabel, lease, requestedModelID, event)
			}
			if event.CompletedTrailer != nil {
				service.settleCompletedTrailer(requestCtx, requestID, accountLabel, lease, requestedModelID, event)
			}
			if event.FinishMessage != "" {
				// 上游对结束原因的说明（如 MALFORMED_FUNCTION_CALL 出错的调用）写进这次请求的管理日志，排查时不用再抓原始响应
				level, message := upstreamFinishLog(event.FinishReason, event.FinishMessage)
				service.requests.logRequestProgress(requestID, accountLabel, level, message)
			}
			if advice := finishReasonAdvice(event.FinishReason); advice != "" {
				// 缺少思考签名、工具调用过多：写清原因与建议，客户端经中转只看到 content_filter 或空回复
				service.requests.logRequestProgress(requestID, accountLabel, "WARN", advice)
			}
			if contentEvents > 0 {
				replyHash := hex.EncodeToString(replyDigest.Sum(nil))[:12]
				api.SetAccessLogReplyHash(requestCtx, replyHash)
				service.recordReplyFingerprint(
					requestID, accountLabel, string(lease.Channel()), modelID, replyHash, replyBytes, usage, diag, trace != nil,
				)
			}
			state = "completed"
			terminal = true
		}
		// finished 为正常交出的结束（换成错误的异常结束同样算：上游正常生成了回复，模型资格验证照旧）；long- 自动续写失败后的体面结束、
		// 函数调用之后或回答已完整之后上游以错误结束（按正常完成交给客户端）不算：验证会清掉刚为这次失败写回的冷却（见 long_output.go、
		// settleTrailingError 与 settleCompletedTrailer）
		finished := event.Kind == aistudio.EventFinish && event.ContinuationErr == nil && !aistudio.TrailingAccountError(event.TrailingError) &&
			event.CompletedTrailer == nil
		if abnormalErr != nil {
			// 不算账户的问题：已在首事件之后，不冷却、不换号；用量已记下，结束原因照旧写进访问日志
			requestErr, state = abnormalErr, "failed"
			service.requests.logRequestProgress(requestID, accountLabel, "WARN", abnormalFinishNote(abnormalErr))
			trace.Note(abnormalFinishNote(abnormalErr))
			event = aistudio.Event{Kind: aistudio.EventError, Err: abnormalErr, ProviderModel: event.ProviderModel}
			if !verified && finished {
				// 换成错误时模型资格在交给下游之前登记：协议层收到错误事件就返回（不等事件流关闭，见 api.consumeEventsWithHeartbeat 与 api.awaitStreamStartSince），交出之后才登记时，
				// 请求返回之后、登记之前 pool.WaitBackground 可能已经返回，这次写入与删除账户目录交错（测试清理时报 directory not empty）
				verified = true
				service.markModelAccessVerifiedAsync(
					lease.Account().ID, accountLabel, lease.CooldownScope(requestedModelID), accessGeneration, lease.CheckedAt(),
				)
			}
		}
		if terminal {
			stall, quiet = nil, nil
		} else {
			resetStallTimer()
		}
		if event.Kind == aistudio.EventError {
			// 上游错误之后事件流可能迟迟不关闭：先写访问日志的结果字段，再交给下游
			publishResult()
		}
		if fallbackModel != "" {
			// 额度用完改用了其他模型：记下目标模型交出的思考签名，之后发给别的模型时不原样带上（见 model_fallback.go）
			service.fallbackSignatures.rememberEvent(fallbackModel, event)
		}
		// 扣住的事件照原顺序先放出（异常结束换成错误时已丢弃）；扣住的思考签名同样记进改用期间签发的签名
		for _, held := range abnormal.release() {
			if fallbackModel != "" {
				service.fallbackSignatures.rememberEvent(fallbackModel, held)
			}
			select {
			case destination <- held:
				outcome.delivered = outcome.delivered || deliversContent(held)
			case <-requestCtx.Done():
				finishFromContext()
				return
			}
		}
		select {
		case destination <- event:
			lastProgress = time.Now()
			terminalDelivered = terminal
			outcome.delivered = outcome.delivered || deliversContent(event)
		case <-requestCtx.Done():
			finishFromContext()
			return
		}
		if !verified && finished {
			// 见上面 finished 的说明：续写失败、函数调用之后上游以错误结束不算验证成功。交出的是结束事件时，没有被降级判定闸门拒绝的请求
			// 在协议层读到事件流关闭才返回，在这里登记不晚于请求返回（换成错误的异常结束已在交出之前登记）。例外是闸门判为降级：闸门把错误
			// 交给协议层就返回、不等这里，这次登记可能晚于请求返回；只影响测试清理（生产代码不调用 pool.WaitBackground），相关测试先
			// synctest.Wait 再清理（见 TestTruncationDowngradeRejectedDelivery）
			verified = true
			service.markModelAccessVerifiedAsync(
				lease.Account().ID, accountLabel, lease.CooldownScope(requestedModelID), accessGeneration, lease.CheckedAt(),
			)
		}
	}
}

// startsReplyBody 判断事件是不是本请求的可见正文（正文或客户端函数调用，思考不算）：正文开始后的上游静默从第一个这样的事件起计（第 5 步）
func startsReplyBody(event aistudio.Event) bool {
	switch event.Kind {
	case aistudio.EventText:
		return event.Text != ""
	case aistudio.EventToolCall:
		return event.ToolCall != nil
	}
	return false
}

// settleStreamError 照流内错误的规则处理账号状态（note 写在证据与冷却日志末尾，说明错误出现在哪个阶段）：上游 4xx 记一行证据；上游 401 先经
// 账户池的 gate（疑似登录失效、复核后才标记，见 auth_recheck.go），确认需要登录时释放驻留 Worker、写“账号需要登录”；额度 429 写回冷却
// （已输出内容后的失败，不升档）。返回写回账号状态时的错误
func (service *trackedService) settleStreamError(
	requestCtx context.Context, requestID string, accountLabel string, lease *aistudio.AccountLease, modelID string, err error, note string,
) error {
	service.logUpstreamClientError(requestID, accountLabel, err, note)
	if aistudio.DefinitiveAuthenticationFailure(err) {
		// 没有标记时不释放 Worker、不写“账号需要登录”
		marked, stateErr := lease.MarkAuthenticationFailure(err)
		if stateErr != nil {
			return stateErr
		}
		if marked {
			// 流内确认需要登录：驻留 Worker 不再是任何模型的候选，登记释放（这次请求释放租约后关闭），写“账号需要登录”
			service.workers.releaseUnschedulable(lease.Account().ID, unschedulableAuthRequired)
			service.noteAuthRequired(lease.Account().ID, accountLabel, authMarkFromCause(authFromStream, err))
		}
		return nil
	}
	// 已经开始输出后才出现的 429 无法换号重试，但仍写回冷却，后续请求不再选中这个账号或模型；
	// 这次尝试已经拿到上游输出，裸限流不作为“冷却到期后仍失败”的证据，不升档
	if _, ok, stateErr := service.applyQuotaCooldown(
		lease, accountLabel, modelID, err, note, aistudio.PoolScopeFromContext(requestCtx), false, true,
	); ok && stateErr != nil {
		return stateErr
	}
	return nil
}

// trailingCallNote 为函数调用之后上游以错误结束时写在证据与冷却日志末尾的阶段说明
const trailingCallNote = "函数调用之后"

// settleTrailingError 处理上游在已交给客户端的函数调用之后结束生成（结束事件的 TrailingError，见 aistudio/trailing.go）：客户端照常收到
// 正常结束，这里写一行 WARN，原因写进访问日志与用量账本的错误详情。上游错误（流尾错误、流中断、拦截请求）照流内错误的规则处理账号状态
// （settleStreamError）：它们原先作为流内错误交出、照常计入，改成正常结束只改变客户端看到的结果，账号的冷却、登录复核与 4xx 证据不变；
// 内容策略类结束原因原先就是正常的结束，不涉及账号状态。long- 续写后续轮次的失败已在续写进度里处理过（见 long_output.go），不重复处理
func (service *trackedService) settleTrailingError(
	requestCtx context.Context, requestID string, accountLabel string, lease *aistudio.AccountLease, modelID string, event aistudio.Event,
) {
	trailing := event.TrailingError
	api.SetAccessLogTrailingError(requestCtx, trailing)
	service.requests.logRequestProgress(requestID, accountLabel, "WARN",
		"函数调用之后上游结束生成，客户端已收到完整的函数调用，按正常完成结束 | 原因="+progressReason(trailing))
	if !aistudio.TrailingAccountError(trailing) || event.ContinuationErr != nil {
		return
	}
	if stateErr := service.settleStreamError(requestCtx, requestID, accountLabel, lease, modelID, trailing, trailingCallNote); stateErr != nil {
		service.requests.logRequestProgress(requestID, accountLabel, "WARN", "函数调用之后上游结束生成，写回账号状态失败 | 原因="+progressReason(stateErr))
	}
}

// completedTrailerNote 为回答已完整之后上游流尾报错时写在证据与冷却日志末尾的阶段说明
const completedTrailerNote = "回答已完整之后"

// settleCompletedTrailer 处理完成帧之后上游流尾又报错（结束事件的 CompletedTrailer，抗截断判定表第 15 行等，见
// aistudio/completed_trailer.go）：客户端照常收到这个结束事件，这里写一行 WARN（回答已完整的 stop 写“按正常完成”；完成帧是其他结束原因、
// 或策略提示帧嫌疑改按 max_tokens 结束时写明完成帧与交给客户端的结束原因），原因写进访问日志与用量账本的错误详情（独立的前缀，不用
// “函数调用之后”的写法），上游错误照流内错误的规则处理账号状态（settleStreamError：冷却、登录复核与 4xx 证据）
func (service *trackedService) settleCompletedTrailer(
	requestCtx context.Context, requestID string, accountLabel string, lease *aistudio.AccountLease, modelID string, event aistudio.Event,
) {
	cause := event.CompletedTrailer
	finish := "stop"
	var completed *aistudio.CompletedTrailerError
	if errors.As(cause, &completed) {
		if completed.Err != nil {
			cause = completed.Err
		}
		finish = cmp.Or(completed.Finish, finish)
	}
	head := "回答已完整（完成帧 stop），之后流尾报错"
	if finish != "stop" {
		head = "上游已结束生成（完成帧 " + finish + "），之后流尾报错"
	}
	ending := "按正常完成"
	if event.FinishReason != "stop" {
		ending = "按 " + event.FinishReason + " 结束"
	}
	api.SetAccessLogCompletedTrailer(requestCtx, cause, finish)
	service.requests.logRequestProgress(requestID, accountLabel, "WARN", head+"，"+ending+" | 错误="+progressReason(cause))
	if stateErr := service.settleStreamError(requestCtx, requestID, accountLabel, lease, modelID, cause, completedTrailerNote); stateErr != nil {
		service.requests.logRequestProgress(requestID, accountLabel, "WARN", "回答已完整之后上游流尾报错，写回账号状态失败 | 原因="+progressReason(stateErr))
	}
}

// randomSeedApplicable 判断是否为普通文字生成：图片、语音合成、语音转写等请求不加随机 seed
func randomSeedApplicable(model string, config aistudio.GenerationConfig) bool {
	if config.ImageConfig != nil || config.SpeechConfig != nil || config.TranscriptionConfig != nil {
		return false
	}
	for _, modality := range config.ResponseModalities {
		if modality != aistudio.ResponseModalityText {
			return false
		}
	}
	name := strings.ToLower(model)
	for _, marker := range []string{"image", "imagen", "tts", "audio", "veo", "lyria", "embedding"} {
		if strings.Contains(name, marker) {
			return false
		}
	}
	return !nanoBananaV3Name(name)
}

// nanoBananaV3Name 判断模型名是 Nano Banana 3（gemini-nano-banana-3 及带后缀的写法）：小写名字里出现 nano-banana-3，且其后是结尾、- 或 .。
// 只认这一代，nano-banana-2.1 等不受影响。按名字判断（不查目录）：调用处在查目录之前，目录还没载入时也要稳定
func nanoBananaV3Name(model string) bool {
	const marker = "nano-banana-3"
	name := strings.ToLower(model)
	for offset := 0; offset < len(name); {
		index := strings.Index(name[offset:], marker)
		if index < 0 {
			return false
		}
		end := offset + index + len(marker)
		if end == len(name) || name[end] == '-' || name[end] == '.' {
			return true
		}
		offset += index + 1
	}
	return false
}

func finalRequestState(err error) string {
	if errors.Is(err, context.Canceled) {
		return "cancelled"
	}
	if err != nil {
		return "failed"
	}
	return "completed"
}

var _ aistudio.Service = (*trackedService)(nil)

const (
	// modelAccessPublishDelay 为账户与模型目录推送的合并窗口
	modelAccessPublishDelay = 3 * time.Second
	// 可用账户超过 bootstrapCacheMinAccounts 时，预热概况缓存 bootstrapSummaryTTL
	bootstrapCacheMinAccounts = 200
	// 账户上万时一次统计要几百毫秒（最长 3 秒），5 秒刷新一次仍占约 7% 的锁时间；预热目标按分钟变化，60 秒足够
	bootstrapSummaryTTL = 60 * time.Second
)

// bootstrapSummary 返回预热概况；账户多时缓存几秒。统计要在账户池锁内扫描全部账户的模型（账户多时几百毫秒），
// 预热循环与状态接口频繁调用，诊断中占了约两成的账户池锁时间；预热目标本身按分钟变化，不需要实时。
// 缓存同时记下计算前读到的号池规则版本，ULTRA_INCLUDE_PRO 切换后版本不同即重算：UltraAvailable 按号池成员计数，
// 沿用旧值会让 Ultra 分区的预热目标在缓存期内仍按旧成员计算。先读版本再计算，切换前开始、切换后才写回的旧结果
// 带的是旧版本，下一次调用照样重算，不会再被用满一个缓存期
func (manager *accountWorkerManager) bootstrapSummary() aistudio.BootstrapSummary {
	version := manager.pool.PoolRuleVersion()
	manager.bootstrapMu.Lock()
	cached, at, cachedVersion := manager.bootstrapCache, manager.bootstrapAt, manager.bootstrapVersion
	manager.bootstrapMu.Unlock()
	if !at.IsZero() && cached.Available > bootstrapCacheMinAccounts && time.Since(at) < bootstrapSummaryTTL && cachedVersion == version {
		return cached
	}
	summary := manager.pool.BootstrapSummary()
	manager.bootstrapMu.Lock()
	manager.bootstrapCache, manager.bootstrapAt, manager.bootstrapVersion = summary, time.Now(), version
	manager.bootstrapMu.Unlock()
	return summary
}

// replyHoldNote、replyHoldReleasedNote 为非流式请求由生成服务扣住到本次生成结束（中途模型过载时整段丢弃、同账号重发或换号，见 aistudio/reply_hold.go）
// 超过首事件等待的提示时间时写的说明与交出时的说明（代替“等待工具调用”与“扣住的上游事件已交出”）
const (
	replyHoldNote         = "非流式请求：输出扣住到本次生成结束（中途模型过载时丢弃重来）"
	replyHoldReleasedNote = "非流式请求：扣住的输出已交出"
)
