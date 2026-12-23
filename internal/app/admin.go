package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/chromeauth"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// runtimeAdmin 投影运行时权威状态
type runtimeAdmin struct {
	lifecycle  context.Context
	pool       *aistudio.AccountPool
	store      *aistudio.AccountStore
	service    *trackedService
	requests   *requestRegistry
	login      aistudio.IsolatedLoginDriver
	workers    *accountWorkerManager
	headers    *accountHeaderProvider
	configPath string
	config     config.Config
	// onboard 为新账户自动处理队列
	onboard *accountOnboarder
	// loginBacklog 为账户目录扫描检测到认证文件更新、还没载入完的账户数（等后台载入的与正在载入的，见 accountWatcher.publishBacklogLocked），
	// 新账户自动处理面板显示为“等待载入”：批量重新上传时每轮只载入 40 个，原先这些账户在面板上看不出来
	loginBacklog atomic.Int64
	// catalogSlots 为启用后在后台同步模型目录的共用并发名额（见 bulk_enable.go），首次使用时创建
	catalogSlotsOnce sync.Once
	catalogSlots     chan struct{}
	// operationWait 大于 0 时为管理端账户操作等待独占租约的上限（见 accountOperationWait），只给包内测试调低
	operationWait time.Duration
	// transitions 为管理页启停账户的后台收尾与按账户串行的操作锁（见 account_transition.go）；modelSyncPending 为已经排上、
	// 还没做的合并刷新模型目录（见 syncModelCacheSoon）
	transitions      accountTransitions
	modelSyncPending atomic.Bool
	// statusMu 串行化步骤变化时状态快照的生成与推送（publishStatus）：后生成的快照后到达管理页
	statusMu sync.Mutex
	// entryGate 为多服务器的入口守卫（见 cluster_entry_guard.go）：集群模式关闭时为空，目录扫描与原来逐字节一致；生成服务装配之后由
	// buildRuntimeGeneration 设置，目录扫描在后台协程读取
	entryGate atomic.Pointer[clusterGateSlot]
}

// requestRegistry 保存活动请求与事件订阅
type requestRegistry struct {
	mu          sync.Mutex
	active      map[string]trackedRequest
	logs        []api.AdminLog
	subscribers map[*eventSubscriber]struct{}
	console     chan api.AdminLog
	// consoleDurable 为 logDurable 的独立队列：写入协程优先写出，不和普通日志抢 console 的名额
	consoleDurable chan api.AdminLog
	// consoleDropped 为队列满时丢弃的日志条数，由 writeConsole 定期汇总记一行（见 consoleDropReportInterval）
	consoleDropped atomic.Int64
	// consoleStopped 在生命周期 ctx 结束、写入协程开始收尾时置位（持有 mu），之后的日志在调用方协程直接写运行日志
	consoleStopped atomic.Bool
	// consoleDone 在写入协程收尾完成（写完两个队列与丢弃汇总）后关闭，见 waitConsole
	consoleDone chan struct{}
	// consoleHandler 为写运行日志的处理器，nil 时用 slog 默认处理器（只给包内测试注入）
	consoleHandler slog.Handler
	// dropReportInterval 大于 0 时替代 consoleDropReportInterval（只给包内测试调低）
	dropReportInterval time.Duration
	// feed 为管理页的集中推送（见 admin_feed.go），第一个管理页连接建立时创建
	feed atomic.Pointer[adminFeed]
}

type eventSubscriber struct {
	ctx             context.Context
	mu              sync.Mutex
	events          chan api.AdminEvent
	wake            chan struct{}
	pending         []api.AdminEvent
	pendingLogs     int
	pendingRequests int
}

const (
	adminLogRetain             = 1500
	adminLogCompactAt          = 1700
	adminLogInitialEvents      = 200
	adminRequestRetain         = 512
	adminRequestCompactAt      = 640
	adminRequestRefreshLatency = 50 * time.Millisecond
	// consoleQueueSize 为写运行日志的控制台队列长度：号池繁忙时冷却、换号与排队日志成批出现，队列满时新日志直接丢弃
	// （管理页面只保留最近 adminLogRetain 条）
	consoleQueueSize = 4096
	// consoleDurableQueueSize 为 logDurable 独立队列的长度：走这个队列的日志很少出现或已限频，写入协程优先写出
	consoleDurableQueueSize = 256
	// consoleFlushWait 为进程退出前等写入协程收尾的上限
	consoleFlushWait = 5 * time.Second
	// consoleDropReportInterval 为检查并汇总“控制台队列已满”的周期
	consoleDropReportInterval = 10 * time.Second
)

type trackedRequest struct {
	request api.AdminRequest
	cancel  context.CancelFunc
}

type adminOperationError struct {
	status  int
	code    string
	message string
	// cause 为转换前的错误（只用于 errors.Is / errors.As，例如固定分配的端口暂停），不进入对外文案；多数为 nil
	cause error
}

func (err *adminOperationError) Error() string {
	return err.message
}

// Unwrap 返回转换前的错误（没有时为 nil）
func (err *adminOperationError) Unwrap() error {
	return err.cause
}

func (err *adminOperationError) HTTPStatus() int {
	return err.status
}

func (err *adminOperationError) ErrorCode() string {
	return err.code
}

// newRuntimeAdmin 创建管理端服务
func newRuntimeAdmin(
	lifecycle context.Context,
	pool *aistudio.AccountPool,
	store *aistudio.AccountStore,
	service *trackedService,
	registry *requestRegistry,
	login aistudio.IsolatedLoginDriver,
	workers *accountWorkerManager,
	headers *accountHeaderProvider,
	cfg config.Config,
) *runtimeAdmin {
	return &runtimeAdmin{
		lifecycle: lifecycle, pool: pool, store: store, service: service, requests: registry, login: login,
		workers: workers, headers: headers,
		configPath: ".env", config: cfg,
	}
}

// newRequestRegistry 创建活动请求注册表
func newRequestRegistry(ctx context.Context) *requestRegistry {
	registry := &requestRegistry{
		active:      make(map[string]trackedRequest),
		logs:        make([]api.AdminLog, 0, 128),
		subscribers: make(map[*eventSubscriber]struct{}),
		console:     make(chan api.AdminLog, consoleQueueSize),
		// 独立队列：普通日志占满 console 时，logDurable 的日志仍能排进来
		consoleDurable: make(chan api.AdminLog, consoleDurableQueueSize),
		consoleDone:    make(chan struct{}),
	}
	go registry.writeConsole(ctx)
	return registry
}

func (admin *runtimeAdmin) Status(context.Context) (api.AdminStatus, error) {
	// 只统计数量，不构建上千个账户的完整状态，避免长时间占用账户池锁；同一次加锁同时统计 Ultra 与 Pro 号池
	stateCounts, partitionStates := admin.pool.PoolStateCounts()
	counts := adminAccountCounts(stateCounts)
	state := admin.service.State()
	running := state == "RUNNING"
	warm := admin.workers.WarmAccountIDs()
	sort.Strings(warm)
	starting := admin.workers.OpeningAccountIDs()
	// Worker 计数按分区：workers 的数量与上限只含普通分区，ultra_workers、pro_workers 为 Ultra 与 Pro 分区；Worker 列表包含全部分区
	// 叠加视图（见 slotMembers）：补充池 Worker 不计入三个分区
	members := admin.workers.slotMembers()
	occupied := admin.workers.occupiedSlotsApprox(members)
	// 死槽位：驻留 Worker 的账号长时间冷却（见 worker_retire.go），占着名额却服务不了请求，等待淘汰
	dead := admin.workers.deadWarmCounts(warm, members)
	// 排空中（见 worker_drain.go）与待淘汰登记的数量
	draining := admin.workers.drainCounts()
	retiring := admin.workers.retirementCounts(members)
	// 不可调度：驻留 Worker 的账号需要登录、已停用、没有模型目录（见 worker_unschedulable.go），等待释放；口径与死槽位分开
	unschedulable := admin.workers.unschedulableWarmCounts(warm, members)
	paidWorkers := func(partition aistudio.PoolScope) api.AdminWorkerPartition {
		workers := admin.workers.partitionWorkerCounts(partition, members, warm, starting, occupied[partition], dead[partition])
		workers.Draining, workers.Retiring = draining[partition], retiring[partition]
		workers.Unschedulable = unschedulable[partition]
		return workers
	}
	// 主用模型供给读 keepWarm 的缓存（见 primary_supply.go），不在状态请求里对账户分类；服务没有运行时不显示
	var primarySupply []api.AdminPrimarySupply
	var catalogSync *api.AdminCatalogSync
	// 出口限流判定与限速（见 egress_guard.go adminStatus）：出口不多于 16 个时全部列出，更多时（IP 池开启后多达几百个）只列出
	// 判定成立或已撤销的出口、正常的只计入汇总；服务没有运行时不显示
	var egress []api.AdminEgress
	var egressSummary *api.AdminEgressSummary
	// 登录复核（见 auth_recheck.go）：疑似登录失效与需要登录账户的复核，服务没有运行时不显示
	var authRecheck *api.AdminAuthRecheck
	// Build 通道生成的暂停状态（见 build_pause.go）：启用了 Build 通道时才显示
	var buildChannel *api.AdminBuildChannel
	if running {
		primarySupply = admin.workers.primarySupplyStatus()
		catalogSync = admin.service.catalogSync.status()
		egress, egressSummary = admin.service.egress.adminStatus()
		authRecheck = admin.service.authRecheck.status()
		if admin.pool.BuildEnabled() {
			buildChannel = admin.service.buildPauses().status()
		}
	}
	// 启用账户的 Drive 授权状态（见 aistudio.PooledService.DriveSummary）：gemini-omni 的视频输入（及不能内联的图片）要交给有 Drive 授权的账户
	var drive *api.AdminDriveCounts
	if source, ok := admin.service.service.(driveSummarySource); ok {
		summary := source.DriveSummary()
		drive = &api.AdminDriveCounts{
			Available: summary.Available, Unavailable: summary.Unavailable, StorageFull: summary.StorageFull, Unknown: summary.Unknown,
		}
	}
	// 最近 10 分钟新被标为需要登录的账户数，放在全部账户的计数里（持续增长说明运行期 401 在累积）
	counts.AuthRequired10m = admin.service.authMarks.count(time.Now(), authRecentWindow)
	normal := aistudio.PoolScopeNormal
	prewarm := admin.workers.prewarmState()
	prewarm.FirstWarmPending = admin.workers.firstWarmPendingNames()
	status := api.AdminStatus{
		State:          state,
		Running:        running,
		Ready:          running && counts.Ready+counts.Busy > 0,
		Version:        buildVersion(),
		ActiveRequests: admin.requests.count(),
		Accounts:       counts,
		UltraAccounts:  adminAccountCounts(partitionStates[aistudio.PoolScopeUltra]),
		Workers: api.AdminWorkerCounts{
			Warm: len(inPartition(warm, members, normal)), Starting: len(inPartition(starting, members, normal)),
			Target: admin.workers.prewarmTargetFor(normal), Max: admin.workers.maxActiveFor(normal),
			Occupied: occupied[normal], Dead: dead[normal], Draining: draining[normal], Retiring: retiring[normal],
			Prewarm: prewarm,
			WarmIDs: warm, StartingIDs: starting,
			Unschedulable: unschedulable[normal],
			// 计入补充池的 Worker（带补充池标记，见 extra_pool.go）；没有时省略
			ExtraIDs: admin.workers.extraOwnedIDs(),
		},
		UltraWorkers:  paidWorkers(aistudio.PoolScopeUltra),
		ProAccounts:   adminAccountCounts(partitionStates[aistudio.PoolScopePro]),
		ProWorkers:    paidWorkers(aistudio.PoolScopePro),
		ProPoolNotice: admin.service.proPoolNotice(partitionStates[aistudio.PoolScopePro].Total),
		PrimarySupply: primarySupply,
		CatalogSync:   catalogSync,
		Egress:        egress,
		EgressSummary: egressSummary,
		AuthRecheck:   authRecheck,
		AuthRecords:   admin.service.authRecordsStatus(),
		BadAccounts:   admin.workers.badAccountMemory().count(),
		ProxyPool:     admin.ipPool().status(),
		BuildChannel:  buildChannel,
		Drive:         drive,
		// 平均调用概况（见 balanced.go）：开启且服务运行时才有，只读 keepWarm 每 30 秒算好的缓存
		Balanced: admin.workers.balancedStatus(running),
		// 补充池概况（见 extra_pool.go）：关闭且没有补充池 Worker 时为空，只读对账算好的成员缓存
		ExtraPool: admin.workers.extraStatus(members, warm, starting, occupied, unschedulable),
		// 模型过载快速失败与刹车（见 overload_admin.go）：功能关闭或服务未运行时为空
		ModelOverload: admin.service.overloadAdminStatus(running),
		// 额度试探在学习期或暂停中的键（见 quota_probe_admin.go）：功能关闭、服务未运行或没有这样的键时为空
		QuotaProbe: admin.service.quotaProbeAdminStatus(running),
		// 试用档计数（与账户列表的 plan_class 同一口径，见 aistudio/plan_status.go）：没有账户有试用档记录时为空
		TrialPlan: adminTrialPlan(admin.pool.PlanClassCounts()),
		// 服务端时刻与启动、停止步骤（见 service_step.go）：管理页按服务端时钟换算步骤的已用时间
		Time: time.Now(),
	}
	if step, since := admin.service.Step(); step != "" {
		status.Transition, status.TransitionSince = step, &since
	}
	return status, nil
}

// publishStatus 生成并推送一次生成服务状态快照（启动、停止步骤变化时，见 service_step.go）：只推送 status，不带账户与模型列表
func (admin *runtimeAdmin) publishStatus(ctx context.Context) {
	admin.statusMu.Lock()
	defer admin.statusMu.Unlock()
	status, err := admin.Status(ctx)
	if err != nil {
		return
	}
	admin.requests.publish(api.AdminEvent{Type: "status", Data: status})
}

// adminAccountCounts 投影账户状态计数
func adminAccountCounts(counts aistudio.AccountStateCounts) api.AdminAccountCounts {
	return api.AdminAccountCounts{
		Total: counts.Total, Ready: counts.Ready, Busy: counts.Busy,
		Cooldown: counts.Cooldown, AuthRequired: counts.AuthRequired, OrgDisabled: counts.OrgDisabled,
	}
}

func (admin *runtimeAdmin) Accounts(context.Context) ([]api.AdminAccount, error) {
	return admin.accountsFrom(admin.pool.Status()), nil
}

// accountsFrom 由账户池状态列表生成管理接口的账户列表（GET /api/accounts 与集中推送共用）：标上 IP 池的固定端口、默认出口与补充池关系
func (admin *runtimeAdmin) accountsFrom(statuses []aistudio.AccountStatus) []api.AdminAccount {
	accounts := make([]api.AdminAccount, 0, len(statuses))
	for _, status := range statuses {
		accounts = append(accounts, adminAccountDTO(status))
	}
	admin.ipPool().markAccounts(accounts)
	admin.workers.markExtraAccounts(accounts)
	// 需要登录记录（重启前已判定的需要重新登录、停放的疑似，见 auth_required_admin.go）
	admin.service.markAuthRecords(accounts)
	return accounts
}

// feedLists 为集中推送（见 admin_feed.go）构建账户列表与冷却列表：两份共用一次账户池状态（Status() 在账户池锁内整理全部账户）
func (admin *runtimeAdmin) feedLists(wantAccounts bool, wantCooldowns bool) ([]api.AdminAccount, []api.AdminCooldown) {
	statuses := admin.pool.Status()
	var accounts []api.AdminAccount
	var cooldowns []api.AdminCooldown
	if wantAccounts {
		accounts = admin.accountsFrom(statuses)
	}
	if wantCooldowns {
		cooldowns = adminCooldownsFrom(statuses, time.Now())
	}
	return accounts, cooldowns
}

// normalizeAccountProxy 规范化管理接口提交的账户代理（见 config.NormalizeProxy），出错按 400 invalid_account 返回。
// 错误加“账户 proxy 无效: ”前缀，与 AccountConfig.Validate 一致，避免在账户对话框里误以为是全局 PROXY；前缀与文案都是固定文本
func normalizeAccountProxy(value string) (string, error) {
	proxy, err := config.NormalizeProxy(value)
	if err != nil {
		return "", invalidAccount(fmt.Errorf("账户 proxy 无效: %w", err))
	}
	return proxy, nil
}

func (admin *runtimeAdmin) CreateAccount(ctx context.Context, input api.AccountCreateInput) (api.AdminAccount, error) {
	accountProxy, err := normalizeAccountProxy(input.Proxy)
	if err != nil {
		return api.AdminAccount{}, err
	}
	timezone, err := accountTimezoneInput(input.Timezone)
	if err != nil {
		return api.AdminAccount{}, err
	}
	accountConfig := aistudio.DefaultAccountConfig("")
	accountConfig.Proxy = accountProxy
	if locale := strings.TrimSpace(input.Locale); locale != "" {
		accountConfig.Locale = locale
	}
	if timezone != "" {
		accountConfig.Timezone = timezone
	}
	directory, err := os.MkdirTemp("", "aistudio2api-account-login-*")
	if err != nil {
		return api.AdminAccount{}, fmt.Errorf("创建隔离登录目录: %w", err)
	}
	defer os.RemoveAll(directory)
	startedAt := time.Now()
	admin.requests.log("auth", "INFO", "账户添加 | 1/2 | 等待隔离登录")
	// 登录浏览器同样占一个 IP 池出口：新账户还没有 ID，用临时键；登录成功后记到账户名下（adopt），之后的 Worker 回到这个 IP
	loginProxy, poolLease, err := admin.browserProxy(newLoginLeaseKey(), "", proxyPoolKindLogin, "auth", accountConfig.Proxy)
	if err != nil {
		admin.requests.log("auth", "WARN", "账户添加失败 | 错误="+strings.TrimSpace(err.Error()))
		return api.AdminAccount{}, err
	}
	defer poolLease.release()
	result, err := admin.login.Login(ctx, aistudio.IsolatedLoginRequest{
		AccountID: "new", Directory: directory, Proxy: loginProxy,
		Locale: accountConfig.Locale, Timezone: accountConfig.Timezone,
		OnboardingCompleted: admin.onboardingLogger("auth", "账户添加"),
	})
	if err != nil {
		admin.requests.log("auth", "ERROR", fmt.Sprintf(
			"账户添加失败 | 耗时=%s | 错误=%s",
			time.Since(startedAt).Round(time.Millisecond), strings.TrimSpace(err.Error()),
		))
		return api.AdminAccount{}, err
	}
	// 浏览器里登录的是已有账户：邮箱要到登录完成后才知道，拿到后立即返回 409（不签名、不建临时目录），按账户状态提示怎么处理
	// （见 errAccountExists）。不就地更新：这次登录用的是新生成的指纹，覆盖已有账户等于换掉它的浏览器身份
	if email := strings.ToLower(strings.TrimSpace(result.Email)); email != "" {
		if _, exists := admin.pool.StatusOf(email); exists {
			admin.requests.log("auth", "WARN", "账户添加 | 账户已在号池中，没有重复添加 | 账户="+email)
			return api.AdminAccount{}, errAccountExists(email, true)
		}
	}
	if result.DriveError != "" {
		admin.requests.log("auth", "WARN", "账户添加 | Drive 授权失败 | 错误="+result.DriveError)
	}
	admin.requests.log("auth", "INFO", "账户添加 | 2/2 | 保存认证状态")
	if _, err := aistudio.NewSigner().Sign(result.StorageState); err != nil {
		return api.AdminAccount{}, fmt.Errorf("认证状态无法用于 AI Studio: %w", err)
	}
	accountConfig.Label = result.Email
	if err := accountConfig.Validate(); err != nil {
		return api.AdminAccount{}, invalidAccount(err)
	}
	// 登录出口只在账户新建成功后记到它名下（adopt 在 store.Create 之后、Worker 与账户池挂载之前）：邮箱已存在时
	// store.Create 失败，已有账户的端口与会话号不受影响；之后为它启动的 Worker 与登录共用这个出口
	created, err := admin.addAccount(ctx, accountConfig, result.StorageState, directory, poolLease.adopt)
	if err != nil {
		return api.AdminAccount{}, err
	}
	if result.DriveError == "" {
		admin.noteDriveAuthorized(created.ID)
	}
	admin.requests.log("auth", "INFO", fmt.Sprintf(
		"账户添加完成 | 账户=%s | 耗时=%s",
		created.Label, time.Since(startedAt).Round(time.Millisecond),
	))
	return created, nil
}

// ChromeImportProfiles 列出本机 Chrome 里可以导入的 Google 账号：邮箱已是号池里的账户时标 existing 与它的状态（导入时就地重新导入，
// 覆盖 Cookie 与续签材料，保留指纹、资源绑定与运行态，见 account_reimport.go），同一邮箱只列一次。管理页的全选只选新账号与
// 需要重新登录的已有账户：就地重新导入会关闭账户正在服务的 Worker，状态正常的已有账户要单独勾选
func (admin *runtimeAdmin) ChromeImportProfiles(context.Context) ([]api.ChromeImportProfile, error) {
	root, err := chromeImportRoot()
	if err != nil {
		return nil, err
	}
	accounts, err := chromeDiscover(root)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(accounts))
	profiles := make([]api.ChromeImportProfile, 0, len(accounts))
	for _, account := range accounts {
		email := strings.ToLower(strings.TrimSpace(account.Email))
		if !account.Importable || email == "" {
			continue
		}
		if _, duplicate := seen[email]; duplicate {
			continue
		}
		seen[email] = struct{}{}
		profile := api.ChromeImportProfile{
			ID: account.ID, Profile: account.Profile, DisplayName: account.DisplayName, Email: email, Locale: account.Locale,
		}
		if status, exists := admin.pool.StatusOf(email); exists {
			profile.Existing, profile.State = true, string(status.State)
		}
		profiles = append(profiles, profile)
	}
	return profiles, nil
}

// ImportChromeAccounts 从本机 Chrome 导入选中的账号：新邮箱新增账户；邮箱已是号池里账户的就地重新导入（见 reimportChromeAccount），
// 逐个处理，失败的记入结果的 Failed、接着处理下一个：一个账户正忙或签发失败不让整批只返回错误，已经新增与重新导入的账户照常列在结果里
// （原先任何一个失败都直接返回错误，管理页只看到错误，重试时刚新增的账户又被当成已有账户再导入一遍）。
// 新账号的导入（同一次 Chrome 导入里签发）失败仍按整批失败返回，与原先相同
func (admin *runtimeAdmin) ImportChromeAccounts(ctx context.Context, input api.ChromeImportInput) (api.ChromeImportResult, error) {
	if len(input.AccountIDs) == 0 {
		return api.ChromeImportResult{}, invalidAccount(fmt.Errorf("未选择 Chrome 账号"))
	}
	// 代理先规范化：原先要等 Chrome 导入（含 OAuth 网络请求）做完才校验，代理写错时白白等一轮导入
	accountProxy, err := normalizeAccountProxy(input.Proxy)
	if err != nil {
		return api.ChromeImportResult{}, err
	}
	timezone, err := accountTimezoneInput(input.Timezone)
	if err != nil {
		return api.ChromeImportResult{}, err
	}
	root, err := chromeImportRoot()
	if err != nil {
		return api.ChromeImportResult{}, err
	}
	// 邮箱已是号池里账户的 Chrome 账号就地重新导入（见 reimportChromeAccount）：只替换认证状态，代理、语言、时区与指纹都不变
	fresh, existing, err := admin.splitChromeImport(root, input.AccountIDs)
	if err != nil {
		return api.ChromeImportResult{}, err
	}
	// 逐个导入时每个账号导入完就归还出口、只记下端口号或会话号：新建成功的账户按记下的值登记到名下（见 addAccount 的 onCreated），
	// 已存在的账户不受影响
	var results []chromeauth.ImportResult
	var poolClaims []*proxyPoolClaim
	if len(fresh) > 0 {
		results, poolClaims, err = admin.importChrome(ctx, root, accountProxy, fresh)
		if err != nil {
			return api.ChromeImportResult{}, err
		}
		// 没有 adopt 的出口记录（后面任何一步失败、整批返回）撤销固定分配里的预留；adopt 过的为空操作
		defer func() {
			for _, claim := range poolClaims {
				claim.discard()
			}
		}()
	}
	configs := make([]aistudio.AccountConfig, len(results))
	seen := make(map[string]struct{}, len(results))
	for index, result := range results {
		email := strings.ToLower(strings.TrimSpace(result.Email))
		if _, exists := seen[email]; exists {
			return api.ChromeImportResult{}, invalidAccount(fmt.Errorf("Chrome 账号重复: %s", email))
		}
		seen[email] = struct{}{}
		accountConfig := aistudio.DefaultAccountConfig(email)
		accountConfig.Proxy = accountProxy
		if locale := strings.TrimSpace(input.Locale); locale != "" {
			accountConfig.Locale = locale
		} else if locale := strings.TrimSpace(result.Locale); locale != "" {
			accountConfig.Locale = locale
		}
		if timezone != "" {
			accountConfig.Timezone = timezone
		}
		if err := accountConfig.Validate(); err != nil {
			return api.ChromeImportResult{}, invalidAccount(err)
		}
		if _, err := aistudio.NewSigner().Sign(result.State); err != nil {
			return api.ChromeImportResult{}, fmt.Errorf("认证状态无法用于 AI Studio: %w", err)
		}
		configs[index] = accountConfig
	}
	imported := api.ChromeImportResult{
		Accounts: make([]api.AdminAccount, 0, len(results)+len(existing)), Failed: []api.ChromeImportFailure{},
	}
	for index, result := range results {
		account, err := admin.addAccount(ctx, configs[index], result.State, "", poolClaims[index].adopt)
		if err != nil {
			return api.ChromeImportResult{}, err
		}
		imported.Accounts = append(imported.Accounts, account)
		admin.requests.log("auth", "INFO", "Chrome 账户已导入 | 账户="+account.Label)
	}
	for _, target := range existing {
		if ctx.Err() != nil {
			return imported, ctx.Err()
		}
		account, err := admin.reimportChromeAccount(ctx, root, target)
		if err != nil {
			imported.Failed = append(imported.Failed, chromeImportFailure(target, err))
			admin.requests.log(target.accountID, "WARN", "Chrome 就地重新导入失败 | 错误="+strings.TrimSpace(err.Error()))
			continue
		}
		imported.Accounts = append(imported.Accounts, account)
	}
	return imported, nil
}

// chromeImportFailure 把一个已有账户就地重新导入的错误转换为导入结果中的失败项
func chromeImportFailure(target chromeReimport, err error) api.ChromeImportFailure {
	failure := api.ChromeImportFailure{ID: target.chromeID, Email: target.accountID, Message: strings.TrimSpace(err.Error())}
	var operation *adminOperationError
	if errors.As(err, &operation) {
		failure.Code = operation.code
	}
	return failure
}

// addAccount 保存并挂载新账户；onCreated 在账户新建成功（store.Create）之后、Worker 与账户池挂载之前以账户 ID 调用，
// 可以为 nil（IP 池在这里把登录或导入用的出口记到新账户名下：邮箱已存在时不会调用）
func (admin *runtimeAdmin) addAccount(
	ctx context.Context,
	accountConfig aistudio.AccountConfig,
	state aistudio.StorageState,
	fingerprintDirectory string,
	onCreated func(accountID string),
) (created api.AdminAccount, resultErr error) {
	account, publishLease, err := admin.store.Create(accountConfig, state)
	if errors.Is(err, aistudio.ErrAccountExists) {
		// 多半是账户目录已在 auth 目录下、还没被目录扫描载入；刚好在这之前载入了的按已在号池中提示
		_, loaded := admin.pool.StatusOf(accountConfig.Label)
		return api.AdminAccount{}, errAccountExists(accountConfig.Label, loaded)
	}
	if err != nil {
		return api.AdminAccount{}, err
	}
	if onCreated != nil {
		onCreated(account.ID)
	}
	defer func() {
		if publishLease != nil {
			resultErr = errors.Join(resultErr, publishLease.Release())
		}
	}()
	// 新建之后的步骤失败、账户目录删除时，onCreated 记到它名下的固定位置一起释放（账户已进账户池之后的失败不释放）
	rollback := func() error {
		admin.ipPool().releaseFixed(account.ID, "新增失败")
		return admin.store.Delete(account)
	}
	if fingerprintDirectory != "" {
		if err := camoufoxnative.PersistAccountFingerprint(fingerprintDirectory, account.Directory); err != nil {
			return api.AdminAccount{}, errors.Join(err, rollback())
		}
	}
	if err := admin.headers.Add(account); err != nil {
		return api.AdminAccount{}, errors.Join(err, rollback())
	}
	if err := admin.workers.Add(account); err != nil {
		return api.AdminAccount{}, errors.Join(err, admin.headers.Remove(account.ID), rollback())
	}
	if err := admin.service.changeModels(func() error {
		return admin.pool.Add(account)
	}); err != nil {
		return api.AdminAccount{}, errors.Join(
			err, admin.workers.Remove(account.ID), admin.headers.Remove(account.ID), rollback(),
		)
	}
	// 账户已进入账户池：IP 池记下它的固定代理（外部占用、固定了默认代理）并推送默认出口
	admin.ipPool().refresh(admin.pool, account.ID)
	if err := publishLease.Release(); err != nil {
		return api.AdminAccount{}, err
	}
	publishLease = nil
	// 删除后用同一邮箱重新添加的账户不沿用之前的 403 无权限记录
	admin.service.forgetPermissionDenied(account.ID, "新增账户")
	admin.onboard.markManual(account.ID)
	admin.syncAccountModelCatalog(ctx, account)
	return admin.account(account.ID)
}

func (admin *runtimeAdmin) UpdateAccount(ctx context.Context, accountID string, input api.AccountInput) (api.AdminAccount, error) {
	return admin.updateAccount(ctx, accountID, input, nil)
}

// errAccountManuallyDisabled 表示账户是手动停用的，自动启用（新账户自动处理、认证文件更新）不启用它
var errAccountManuallyDisabled = errors.New("账户是手动停用的，保持停用")

// automaticEnable 为新账户自动处理启用账户时交给 updateAccount 的约束
type automaticEnable struct {
	// explicitAt 非零表示管理员在这一时间用“处理现有停用账户”把账户加入队列（见 disableNotes.blocksAutoEnable）
	explicitAt time.Time
}

// updateAccount 更新账户配置。automatic 非空表示由新账户自动处理启用账户：在账户租约内再看一次停用记录，
// 手动停用的不启用，返回 errAccountManuallyDisabled。原先只在租约外看账户状态，排队或验证期间被手动停用的账户
// 验证通过后又被启用，手动停用记录也随之清除，重启后同样不再保持停用；手动停用记录只在租约内写入，这里再看一次就没有空档
func (admin *runtimeAdmin) updateAccount(
	ctx context.Context,
	accountID string,
	input api.AccountInput,
	automatic *automaticEnable,
) (api.AdminAccount, error) {
	if !strings.EqualFold(strings.TrimSpace(input.Label), strings.TrimSpace(accountID)) {
		return api.AdminAccount{}, invalidAccount(fmt.Errorf("账户邮箱不可修改"))
	}
	// 代理规范化：onboarding 与管理页回传的已经是规范值，规范化后不变
	accountProxy, err := normalizeAccountProxy(input.Proxy)
	if err != nil {
		return api.AdminAccount{}, err
	}
	accountConfig := aistudio.DefaultAccountConfig(strings.ToLower(strings.TrimSpace(accountID)))
	accountConfig.Enabled = input.Enabled
	accountConfig.Proxy = accountProxy
	accountConfig.Locale = strings.TrimSpace(input.Locale)
	accountConfig.Timezone = strings.TrimSpace(input.Timezone)
	current, known := admin.pool.StatusOf(accountID)
	// 时区只在录入、修改时校验（见 accountTimezoneInput）：已有账户原样保存的时区不校验，启停、改代理不会因为早先存下的值被拒
	if !known || accountConfig.Timezone != current.Timezone {
		if _, err := accountTimezoneInput(accountConfig.Timezone); err != nil {
			return api.AdminAccount{}, err
		}
	}
	if err := accountConfig.Validate(); err != nil {
		return api.AdminAccount{}, invalidAccount(err)
	}
	// 管理员只切换启用状态：立即生效并返回，等请求结束、关闭 Worker、同步目录转入后台（见 account_transition.go）。
	// 新账户自动处理的启用仍在租约内复核停用记录，走下面的原路径
	if automatic == nil && known && enableOnlyChange(current, accountConfig) {
		return admin.setAccountEnabled(ctx, accountID, input.Enabled)
	}
	// 改代理、语言、时区等：先取消启停的后台收尾，再取独占租约。取不到租约或保存失败时按取消前的阶段重新开始收尾（停用的账户
	// 继续等请求结束、关闭 Worker，阶段照常显示）；保存成功时 Worker 与固定出口已在租约内换掉，只恢复启用收尾（没有目录时同步一次）
	stage := admin.cancelTransition(accountID)
	resume := stage
	defer func() { admin.resumeTransition(accountID, resume) }()
	lease, err := admin.acquireAccountForOperation(ctx, accountID)
	if err != nil {
		return api.AdminAccount{}, err
	}
	account := lease.Account()
	// 账户操作锁：与不取租约的启停（setAccountEnabled）串行，停用记录的复核与写入之间没有空档，也不会盖掉刚切换的启用状态
	unlockAccount := admin.transitions.lock(account.ID)
	defer unlockAccount()
	wasEnabled := account.Config.Enabled
	if automatic != nil && input.Enabled && !wasEnabled &&
		accountDisableNotes.blocksAutoEnable(account.ID, automatic.explicitAt) {
		return api.AdminAccount{}, errors.Join(errAccountManuallyDisabled, lease.Release())
	}
	headerUpdate, err := admin.headers.prepareUpdate(account, accountConfig)
	if err != nil {
		return api.AdminAccount{}, errors.Join(err, lease.Release())
	}
	workerUpdate, err := admin.workers.prepareUpdate(account, accountConfig)
	if err != nil {
		headerUpdate.Discard()
		return api.AdminAccount{}, errors.Join(err, lease.Release())
	}
	// 准备期间管理请求被取消（页面关闭、客户端断开）：放弃这次更新，不写 account.json，返回取消错误（参照上游 c77dd89；原先照样保存，
	// 调用方看到的是失败、配置却已改了）。旧 Worker 已在 prepareUpdate 里关闭，Discard 放开启动锁、配置不变，之后的请求与预热按原配置
	// 按需重建 Worker，与保存失败时相同；停用收尾等被取消的阶段由上面的 defer 按取消前的阶段恢复
	if err := ctx.Err(); err != nil {
		workerUpdate.Discard()
		headerUpdate.Discard()
		return api.AdminAccount{}, errors.Join(err, lease.Release())
	}
	if err := admin.service.changeModels(func() error {
		return lease.SaveConfig(accountConfig)
	}); err != nil {
		workerUpdate.Discard()
		headerUpdate.Discard()
		return api.AdminAccount{}, errors.Join(err, lease.Release())
	}
	workerUpdate.Commit()
	headerUpdate.Commit()
	if stage == aistudio.AccountDraining {
		resume = ""
	}
	// 账户代理可能变了：IP 池重算它的外部占用与默认出口（改代理时旧 Worker 已关闭，租约随之归还）
	admin.ipPool().refresh(admin.pool, account.ID)
	switch {
	case !input.Enabled:
		// 已经停用的账户再次停用（批量停用选中了它、改代理后仍保存为停用）同样记为手动停用：原先只在启用改为停用时记录，
		// 新账户自动处理留下的自动停用记录不变，重启或认证文件更新后账户又被按默认启用。已有手动停用记录的更新为这次的
		// 时间：管理员“处理现有停用账户”之后再次停用的仍保持停用（见 disableNotes.blocksAutoEnable）
		reason := "通过管理页或管理接口停用"
		if caller := api.AdminCaller(ctx); caller != "" {
			reason += "（来源 " + caller + "）"
		}
		accountDisableNotes.set(account.ID, reason, false)
		if wasEnabled {
			admin.requests.log(account.ID, "WARN", "账户已停用 | "+reason)
		} else {
			admin.requests.log(account.ID, "INFO", "停用账户记为手动停用，重启与认证文件更新后保持停用 | "+reason)
		}
	case input.Enabled:
		// 管理员启用时清除包括手动停用在内的记录；新账户自动处理走到这里时上面已确认没有挡住启用的手动停用记录
		accountDisableNotes.clear(account.ID)
	}
	unlockAccount()
	if err := lease.Release(); err != nil {
		return api.AdminAccount{}, err
	}
	admin.syncModelCache()
	if !wasEnabled && input.Enabled {
		// 停用账户不参与启动时的模型目录同步，启用后没有目录就不能预热、接不到请求：在后台补一次同步
		admin.startCatalogBackfill([]string{account.ID})
	}
	// 在返回的账户视图之前恢复被取消的启用收尾，账户行照常显示阶段
	admin.resumeTransition(account.ID, resume)
	resume = ""
	admin.requests.log("auth", "INFO", "账户配置已更新 | 账户="+accountConfig.Label)
	return admin.account(account.ID)
}

func (admin *runtimeAdmin) DeleteAccount(_ context.Context, accountID string) error {
	if _, err := admin.account(accountID); err != nil {
		return err
	}
	// 先取消启停的后台收尾（停用收尾登记着独占等待，账户池会按正在使用拒绝删除）；按账户串行，取消后不会再开始新的收尾。
	// 账户还有进行中的请求、删除失败时，按取消前的阶段重新开始收尾（停用的账户等请求结束、关闭 Worker），阶段照常显示。
	// 删除不等租约（账户池正在使用时直接拒绝），整个过程持有账户操作锁
	unlockAccount := admin.transitions.lock(accountID)
	defer unlockAccount()
	stage := admin.transitions.stage(accountID)
	admin.transitions.cancel(accountID)
	defer admin.syncModelCache()
	removed, err := admin.removeAccount(func(deleteDirectory func(*aistudio.Account) error) (*aistudio.Account, error) {
		var removed *aistudio.Account
		err := admin.service.changeModels(func() error {
			var removeErr error
			removed, removeErr = admin.pool.Remove(accountID, deleteDirectory)
			return removeErr
		})
		return removed, err
	})
	if removed == nil {
		admin.resumeTransitionLocked(accountID, stage)
		return accountOperationError(err)
	}
	if err != nil {
		return err
	}
	admin.onboard.forget(removed.ID)
	return nil
}

// accountRemover 把账户移出号池：调用 deleteDirectory 删除认证目录，成功后返回移出的账户
type accountRemover func(deleteDirectory func(*aistudio.Account) error) (*aistudio.Account, error)

// accountRemoval 为把账户移出号池的方式：删除账户（deleteRemoval）或多服务器迁出（见 cluster_accounts.go 的 migrateRemoval）。
// 两者的清理步骤相同（见 removeAccountWith），只有下面几项不同
type accountRemoval struct {
	// stopCause 为关闭账户 Worker 时停止日志的起因（workerStopDelete、workerStopMigrate）
	stopCause string
	// directory 在 Worker 关闭之后处理认证目录：删除为 store.Delete；迁出为把账户包落盘、再把目录移进迁出目录
	directory func(*aistudio.Account) error
	// releaseReason 为释放固定位置那一行日志的原因
	releaseReason string
	// finished 返回成功后写的那一行日志（label 为账户名）
	finished func(label string) string
}

// deleteRemoval 返回删除账户的移出方式（单个删除与批量删除）：停止起因“删除”、删除认证目录、写“账户已删除”
func (admin *runtimeAdmin) deleteRemoval() accountRemoval {
	return accountRemoval{
		stopCause: workerStopDelete, directory: admin.store.Delete, releaseReason: "账户已删除",
		finished: func(label string) string { return "账户已删除 | 账户=" + label },
	}
}

// removeAccount 删除账户，单个删除（DeleteAccount）与批量删除（DeleteAccounts）共用：按删除的方式调用 removeAccountWith，
// 关闭账户的 Worker 并删除认证目录，写“账户已删除”日志。账户移出了账户池（之后的清理失败时也算）就告诉需要知道的入口守卫
// （主控从归属表删掉记录，见 clusterDeleteObserver；集群模式关闭时守卫为 nil）
func (admin *runtimeAdmin) removeAccount(remove accountRemover) (*aistudio.Account, error) {
	removed, err := admin.removeAccountWith(remove, admin.deleteRemoval())
	if removed != nil {
		if observer, ok := admin.clusterGate().(clusterDeleteObserver); ok {
			observer.AccountDeleted(removed.ID)
		}
	}
	return removed, err
}

// removeAccountWith 把账户移出号池（how 为删除或迁出）：remove 移出号池时关闭账户的 Worker（停止起因按 how）并处理认证目录
// （how.directory），之后清除模型目录重试、403 无权限记录、组织停用、需要登录记录、Build 生成的按账号暂停记录、Worker 与固定出口、
// 停用原因，写成功的那一行日志。不刷新、不推送模型快照，也不移除新账户自动处理记录，由调用方处理（批量删除整批只做一次）。
// 移出号池失败时返回的账户为 nil、错误为 remove 的原始错误；移出后清理失败时返回账户与错误，不清除停用原因、不写日志（与原先一致）
func (admin *runtimeAdmin) removeAccountWith(remove accountRemover, how accountRemoval) (*aistudio.Account, error) {
	removed, err := remove(func(account *aistudio.Account) error {
		if workerErr := admin.workers.ResetFor(account.ID, how.stopCause); workerErr != nil {
			return workerErr
		}
		return how.directory(account)
	})
	if err != nil {
		return nil, err
	}
	accountID := removed.ID
	// 固定分配：释放这个账户的固定位置（只删这一条，不重排其他账户；休眠的表同样释放）
	admin.ipPool().releaseFixed(accountID, how.releaseReason)
	admin.service.removeAccountModelRetry(accountID)
	admin.service.permissionDenied.clearAccount(accountID)
	admin.service.orgDisabled.clearAccount(accountID)
	// 需要登录记录随账户删除（重新上传的同 ID 账户从头判定）
	admin.service.dropAuthRecord(accountID)
	// Build 生成的按账号暂停记录随账户删除：不再一直显示等待试探，重新上传的同 ID 账户从头判定
	admin.service.buildPauses().forget(accountID)
	if err := errors.Join(admin.workers.Remove(accountID), admin.headers.Remove(accountID)); err != nil {
		return removed, err
	}
	// 同一账户重新上传后不再沿用旧的停用原因（手动停用的记录会让它保持停用）
	accountDisableNotes.clear(accountID)
	label := strings.TrimSpace(removed.Config.Label)
	if label == "" {
		label = accountID
	}
	admin.requests.log("auth", "INFO", how.finished(label))
	return removed, nil
}

// noteDriveAuthorized 记下经本服务的登录流程登录、完成了官网 Drive 授权的账户 Drive 可用（新的认证文件保存之后调用）：
// gemini-omni 的视频输入（及不能内联的图片）随即优先交给它，不必等用户请求偶然试到；生成服务不支持时什么也不做
func (admin *runtimeAdmin) noteDriveAuthorized(accountID string) {
	if noter, ok := admin.service.service.(driveAuthorizedNoter); ok {
		noter.NoteDriveAuthorized(accountID)
	}
}

func (admin *runtimeAdmin) LoginAccount(ctx context.Context, accountID string) (api.AdminAccount, error) {
	lease, err := admin.acquireAccountForOperation(ctx, accountID)
	if err != nil {
		return api.AdminAccount{}, err
	}
	account := lease.Account()
	if err := admin.workers.ResetFor(account.ID, workerStopLogin); err != nil {
		return api.AdminAccount{}, errors.Join(err, lease.Release())
	}
	directory, err := os.MkdirTemp("", "aistudio2api-account-login-*")
	if err != nil {
		return api.AdminAccount{}, errors.Join(fmt.Errorf("创建隔离登录目录: %w", err), lease.Release())
	}
	defer os.RemoveAll(directory)
	if err := camoufoxnative.PersistAccountFingerprint(account.Directory, directory); err != nil {
		return api.AdminAccount{}, errors.Join(err, lease.Release())
	}
	startedAt := time.Now()
	admin.requests.log(account.Config.Label, "INFO", "账户登录 | 1/2 | 等待隔离登录")
	loginProxy, poolLease, err := admin.browserProxy(account.ID, account.ID, proxyPoolKindLogin, account.Config.Label, account.Config.Proxy)
	if err != nil {
		admin.requests.log(account.Config.Label, "WARN", "账户登录失败 | 错误="+strings.TrimSpace(err.Error()))
		return api.AdminAccount{}, errors.Join(err, lease.Release())
	}
	defer poolLease.release()
	request := admin.loginRequest(account, directory, loginProxy)
	request.OnboardingCompleted = admin.onboardingLogger(account.Config.Label, "账户登录")
	result, err := admin.login.Login(ctx, request)
	if err != nil {
		admin.requests.log(account.Config.Label, "ERROR", fmt.Sprintf(
			"账户登录失败 | 耗时=%s | 错误=%s",
			time.Since(startedAt).Round(time.Millisecond), strings.TrimSpace(err.Error()),
		))
		// 登录后页面被跳到组织停用页（或服务受限、年龄要求、Workspace 说明页）：可见浏览器里登录的不一定是这个账户（落到这一页时还读不到
		// 登录邮箱），先在租约内用账户已保存的认证文件复核接口，也返回拒绝账号的文案才进入组织停用状态（原因种类按页面，见 org_disabled.go）
		confirmed := aistudio.OrgDisabledFailure(err) && admin.loginOrgDisabledConfirmed(ctx, lease, aistudio.RestrictionOf(err))
		releaseErr := lease.Release()
		if confirmed {
			admin.service.enterOrgDisabled(account.ID, account.Config.Label, aistudio.OrgDisabledFromLogin, err)
		}
		return api.AdminAccount{}, errors.Join(err, releaseErr)
	}
	if !strings.EqualFold(strings.TrimSpace(result.Email), account.ID) {
		return api.AdminAccount{}, errors.Join(
			invalidAccount(fmt.Errorf("登录邮箱与账户不一致: %s", result.Email)), lease.Release(),
		)
	}
	if result.DriveError != "" {
		admin.requests.log(account.Config.Label, "WARN", "账户登录 | Drive 授权失败 | 错误="+result.DriveError)
	}
	admin.requests.log(account.Config.Label, "INFO", "账户登录 | 2/2 | 保存认证状态")
	if _, err := aistudio.NewSigner().Sign(result.StorageState); err != nil {
		return api.AdminAccount{}, errors.Join(fmt.Errorf("认证状态无法用于 AI Studio: %w", err), lease.Release())
	}
	// 写回账户原有指纹的副本与新登录状态；新状态没有 Chrome OAuth 续签材料时沿用原有的（见 replaceAccountState）：
	// Chrome 导入的账户重新登录后，之后遇到 401 仍能原地续签
	carried, err := replaceAccountState(lease, result.StorageState, directory)
	if err != nil {
		return api.AdminAccount{}, errors.Join(err, lease.Release())
	}
	if carried {
		admin.requests.log(account.Config.Label, "INFO", "账户登录 | 沿用原有的 Chrome OAuth 续签材料")
	}
	// 不清空模型目录：同一邮箱即同一账户，权益与目录的变化由随后的刷新纠正（SetCatalog 发现权益变化时清除模型资格）。
	// 原先先清空目录，随后的同步遇到 429 时目录一直为空，账号登录成功却不是任何模型的候选
	if err := admin.service.changeModels(func() error {
		return errors.Join(
			admin.pool.MarkReady(account.ID),
			admin.pool.ResetModelAccess(account.ID),
		)
	}); err != nil {
		return api.AdminAccount{}, errors.Join(err, lease.Release())
	}
	// 重新登录得到新的认证文件：清除 403 无权限记录与冷却，释放后立即重新参与调度
	admin.service.forgetPermissionDenied(account.ID, "浏览器登录")
	if err := lease.Release(); err != nil {
		return api.AdminAccount{}, err
	}
	// 清掉需要登录记录、登录复核记录与疑似登录失效冷却（与管理验证通过、认证文件更新同一处理）
	admin.service.noteLoginRestored(account.ID, "浏览器登录")
	// 重新上传后验证未通过（仍需登录等）的记录改记为已恢复，面板不再计入
	admin.onboard.noteManualRestored(account.ID, "管理页重新登录成功")
	if result.DriveError == "" {
		// 登录时完成了官网的 Drive 授权：按新的认证代际记为 Drive 可用（见 aistudio.PooledService.NoteDriveAuthorized）
		admin.noteDriveAuthorized(account.ID)
	}
	admin.syncAccountModelCatalog(ctx, account)
	admin.requests.log(account.Config.Label, "INFO", fmt.Sprintf(
		"账户登录完成 | 耗时=%s",
		time.Since(startedAt).Round(time.Millisecond),
	))
	return admin.account(account.ID)
}

// loginOrgDisabledConfirmed 在浏览器登录落到组织停用页（或服务受限等拒绝页，kind 为页面的原因种类）后，用账户已保存的认证文件经
// Go HTTP 复核一次 GetAiStudioBenefitTier（ProbeLogin，不续签、不改账户状态），返回是否确认是这个账户用不了 AI Studio：只有接口同样
// 返回拒绝账号的文案（app is disabled、Account not supported.、Early Access Apps disabled.）才确认。
// 管理员对账户 A 点“重新登录”却在可见浏览器里登录了被组织停用的 B 时，A 自己的认证文件复核通过（或 401、出错），不把 A 标为组织停用；
// 不确认时写一行警告，账户状态不变。服务不支持复核时同样不确认
func (admin *runtimeAdmin) loginOrgDisabledConfirmed(ctx context.Context, lease *aistudio.AccountLease, kind aistudio.Restriction) bool {
	label := lease.Account().Config.Label
	outcome := "跳过"
	if prober, ok := admin.service.service.(loginProber); ok {
		probeCtx, cancel := context.WithTimeout(ctx, authRecheckTimeout)
		probeErr := prober.ProbeLogin(probeCtx, lease)
		cancel()
		switch {
		case aistudio.OrgDisabledFailure(probeErr):
			return true
		case probeErr == nil:
			outcome = "通过"
		case aistudio.DefinitiveAuthenticationFailure(probeErr):
			outcome = "401"
		default:
			outcome = "出错"
		}
	}
	// 组织停用沿用原来的写法；服务受限等写明是哪种拒绝页
	page, expected := "组织停用页", " app is disabled"
	if kind = aistudio.ParseRestriction(string(kind)); kind != aistudio.RestrictionOrgDisabled {
		page, expected = "拒绝页（"+aistudio.RestrictionReason(kind)+"）", "拒绝账号的文案"
	}
	admin.requests.log(label, "WARN", "账户登录 | 登录后停在"+page+"，但已保存的认证文件接口复核没有返回"+expected+
		"（可能在浏览器里登录了别的账号），账户状态不变 | 接口复核="+outcome)
	return false
}

// VerifyAccount 验证账户登录并返回账户的管理视图，带上验证结论（authenticated）与原因：前端按它计“有效 / 登录失效 / 出错”，
// 不再把 HTTP 200 一律算成功（原先批量验证显示“成功 44 失败 0”，结果却是 44 个登录已失效）
func (admin *runtimeAdmin) VerifyAccount(ctx context.Context, accountID string) (api.AdminAccount, error) {
	verification, err := admin.verifyLogin(ctx, accountID)
	if err != nil {
		return api.AdminAccount{}, err
	}
	account, err := admin.account(accountID)
	if err != nil {
		return api.AdminAccount{}, err
	}
	// 与新账户自动处理同一口径（onboardVerifyFailure）：浏览器判定未登录，或验证后账户仍被标为需要登录，都算登录失效
	status, _ := admin.pool.StatusOf(accountID)
	failed, reason := onboardVerifyFailure(verification, status)
	authenticated := !failed
	if authenticated && !verification.OrgDisabled {
		// 手动验证通过（登录有效）：清除 403 无权限记录与冷却（与认证文件更新相同）。需要验证账号（verify-account）的账户在官网完成
		// 验证后点“验证”即从 403 列表移出、重新参与调度；仍然 403 时下一次请求会重新登记。清掉了冷却时立即推送冷却列表
		// （冷却列表平时只在请求结束后推送，管理页只重读账户与 403 登记：空闲时“403 单个模型需要验证”与整户汇总块会一直按旧列表
		// 显示这个账户“该模型仍暂停”）
		if admin.service.clearPermissionDeniedState(accountID, "账户验证") > 0 {
			admin.service.publishCooldownsNow()
		}
		if refreshed, refreshErr := admin.account(accountID); refreshErr == nil {
			account = refreshed
		}
		// 重新上传后验证未通过（仍需登录等）的记录改记为已恢复，面板不再计入
		admin.onboard.noteManualRestored(accountID, "管理页验证通过")
	}
	account.Authenticated = &authenticated
	account.VerifyReason = reason
	if verification.OrgDisabled {
		// 停用账户的状态始终是 disabled：前端按 org_disabled 提示组织停用、批量验证单独计数，不当成登录失效
		account.OrgDisabled = true
	}
	return account, nil
}

const (
	// verifyLoginExpiredReason 为浏览器判定登录已失效、没有给出原因时的原因
	verifyLoginExpiredReason = "AI Studio 登录已失效"
	// verifyAPIRejectedReason 为浏览器已登录、接口复核却返回 401 时的原因：浏览器带着自己的 Cookie，接口用的是磁盘上保存的 Cookie
	verifyAPIRejectedReason = "浏览器已登录，但接口认证失败：Cookie 可能已被 Google 作废，需要重新登录"
)

// verifyLogin 启动隔离浏览器验证登录并写回账户状态，返回验证结论。停用账户的对外状态始终是 disabled
// （登录失效也不会显示为需要登录），调用方判断验证是否通过必须看返回的 Authenticated，不能看账户状态。
//   - 浏览器判定已登录：先不动目录，用磁盘 Cookie 经 Go HTTP 复核一次 GetAiStudioBenefitTier（不续签，见 PooledService.ProbeLogin）；
//     通过（或复核出错、不能下结论）才标就绪并同步目录；返回 401 时保留目录、标需要登录，结论改为未认证，原因为 verifyAPIRejectedReason。
//     原先不复核就标就绪、同步目录，目录同步用磁盘上的旧 Cookie 又被 401 标回需要登录，模型列变成“—”；
//   - 浏览器判定未登录：原因带上跳转到的登录页 host+path（不含查询参数），区分普通登录页与安全验证、风控页。
//
// 验证不导出浏览器 Cookie（要改 camoufoxnative 的 Verify，不在本批），接口复核失败的账户需要重新登录
func (admin *runtimeAdmin) verifyLogin(ctx context.Context, accountID string) (aistudio.LoginVerification, error) {
	lease, err := admin.acquireAccountForOperation(ctx, accountID)
	if err != nil {
		return aistudio.LoginVerification{}, err
	}
	account := lease.Account()
	startedAt := time.Now()
	admin.requests.log(account.Config.Label, "INFO", "账户验证 | 访问 AI Studio")
	// 验证是完整的浏览器会话：同样占一个 IP 池出口（账户已有 Worker 时共用它的端口），返回时归还
	verifyProxy, poolLease, err := admin.browserProxy(account.ID, account.ID, proxyPoolKindVerify, account.Config.Label, account.Config.Proxy)
	if err != nil {
		admin.requests.log(account.Config.Label, "WARN", "账户验证失败 | 错误="+strings.TrimSpace(err.Error()))
		return aistudio.LoginVerification{}, errors.Join(err, lease.Release())
	}
	defer poolLease.release()
	// 验证浏览器会话的出口：浏览器证据的同一出口成批判定按它分组（见 auth_required.go）
	verifyEgress := aistudio.EgressKey(verifyProxy)
	if verifyEgress == "" {
		verifyEgress, _ = admin.pool.EgressKeyOf(account.ID)
	}
	request := admin.loginRequest(account, account.Directory, verifyProxy)
	request.OnboardingCompleted = admin.onboardingLogger(account.Config.Label, "账户验证")
	verification, err := admin.login.Verify(ctx, request, account.StorageState)
	if err != nil {
		admin.requests.log(account.Config.Label, "ERROR", fmt.Sprintf(
			"账户验证失败 | 耗时=%s | 错误=%s",
			time.Since(startedAt).Round(time.Millisecond), strings.TrimSpace(err.Error()),
		))
		return aistudio.LoginVerification{}, errors.Join(err, lease.Release())
	}
	// apiCheck 为接口复核的结论（写进“账户验证完成”）：通过、401、出错、跳过（浏览器未登录或服务不支持复核）
	apiCheck := "跳过"
	if verification.Authenticated {
		// 浏览器已到 AI Studio：计入同一出口成批判定的浏览器成功次数（接口复核的结论不影响这一条）
		admin.service.noteBrowserLoggedIn(verifyEgress)
		if prober, ok := admin.service.service.(loginProber); ok {
			probeCtx, cancel := context.WithTimeout(ctx, authRecheckTimeout)
			probeErr := prober.ProbeLogin(probeCtx, lease)
			cancel()
			switch {
			case probeErr == nil:
				apiCheck = "通过"
			case aistudio.DefinitiveAuthenticationFailure(probeErr):
				apiCheck = "401"
				verification.Authenticated = false
				verification.Reason = verifyAPIRejectedReason
			case aistudio.OrgDisabledFailure(probeErr):
				// 浏览器停在 AI Studio，接口却返回 “AI Studio app is disabled”（或 “Account not supported.”“Early Access Apps disabled.”）：
				// 同样是账号用不了 AI Studio，原因种类按接口文案
				apiCheck = "组织停用"
				verification.Authenticated = false
				verification.OrgDisabled = true
				verification.Restriction = aistudio.RestrictionOf(probeErr)
				verification.Reason = aistudio.RestrictionReason(verification.Restriction)
			default:
				// 上游 429、连接失败等不能说明登录失效：按浏览器的结论处理，随后的目录同步照常
				apiCheck = "出错"
				admin.requests.log(account.Config.Label, "WARN", "账户验证 | 接口复核出错，按浏览器结论处理 | 错误="+authRequiredCauseSummary(probeErr))
			}
		}
	}
	reason := strings.TrimSpace(verification.Reason)
	if reason == "" {
		reason = verifyLoginExpiredReason
	}
	if !verification.Authenticated && verification.PageURL != "" && apiCheck != "401" && !verification.OrgDisabled {
		reason += "（跳转到 " + verification.PageURL + "）"
	}
	if !verification.Authenticated {
		verification.Reason = reason
	}
	if verification.OrgDisabled {
		// 账号所属组织停用了 AI Studio（页面停在组织停用页，或接口返回 app is disabled；服务受限、年龄要求、Workspace 未开放同样）：
		// 不是登录失效，不标需要登录，释放账户后按原因种类进入组织停用状态（见 org_disabled.go）
		if err := lease.Release(); err != nil {
			return aistudio.LoginVerification{}, err
		}
		kind := aistudio.ParseRestriction(string(verification.Restriction))
		admin.service.enterRestricted(account.ID, account.Config.Label, aistudio.OrgDisabledFromVerify, kind, errors.New(reason))
		admin.requests.log(account.Config.Label, "INFO", fmt.Sprintf(
			"账户验证完成 | 已认证=false | 耗时=%s | 接口复核=%s | 页面=%s | 原因=%s",
			time.Since(startedAt).Round(time.Millisecond), apiCheck, orDash(verification.PageURL), aistudio.RestrictionReason(kind),
		))
		return verification, nil
	}
	err = admin.service.changeModels(func() error {
		if verification.Authenticated {
			// 保留原有目录与 Worker：随后的目录同步照旧刷新，同步失败（如上游 429）时旧目录仍在，账号立刻可调度。
			// 原先在这里清空目录且不关 Worker，同步失败后目录一直为空，Worker 成了不能服务任何模型的僵尸
			return errors.Join(
				admin.pool.MarkReady(account.ID),
				admin.pool.ResetModelAccess(account.ID),
			)
		}
		// 浏览器判定未登录或接口复核 401：直接标需要登录（管理验证是浏览器证据，不经疑似登录失效的复核），目录保留
		return admin.pool.MarkAuthRequired(account.ID, reason)
	})
	if err != nil {
		return aistudio.LoginVerification{}, errors.Join(err, lease.Release())
	}
	if verification.Authenticated && apiCheck == "通过" {
		// 浏览器停在 AI Studio 输入框，接口复核（GetAiStudioBenefitTier，组织停用时正是它返回 app is disabled）也通过：组织已重新开放
		// AI Studio，清除组织停用状态、立即恢复调度（没有这个状态时什么都不做）。原先只靠随后的目录同步成功才清除，同步遇到上游 429、
		// 网络错误时提示验证通过，账户却仍是组织停用、要等约一天后的复查。在租约内清除：改回常规的目录任务这时取不到空闲账户、
		// 按忙碌推后，由下面的同步刷新目录；接口复核出错（不能下结论）时保持原状
		admin.service.forgetOrgDisabled(account.ID, "验证通过")
	}
	if err := lease.Release(); err != nil {
		return aistudio.LoginVerification{}, err
	}
	if verification.Authenticated {
		// 验证通过即清掉需要登录记录（不论账户是否停用）、登录复核的记录与疑似登录失效冷却（不等随后的同步成功：
		// 同步可能因上游 429 失败），与浏览器登录、认证文件更新同一处理
		admin.service.noteLoginRestored(account.ID, "管理验证通过")
		admin.syncAccountModelCatalog(ctx, account)
	} else {
		admin.service.publishModelAccess()
		// 验证判定登录已失效：登记释放驻留 Worker（不等 keepWarm 补登记），写需要登录记录与“账号需要登录 | 来源=管理验证”。
		// 浏览器判定未登录是浏览器证据（停在登录页的重启后仍需要登录，确认身份等页只停放；定期登录复核不复核它）；
		// 浏览器已登录、接口 401 是接口证据（重启后只停放，照常复核）
		mark := browserMark(authFromVerify, verification.PageURL, verifyEgress, errors.New(reason))
		if apiCheck == "401" {
			mark = apiMark(authFromVerify, errors.New(reason))
		}
		admin.workers.releaseUnschedulable(account.ID, unschedulableAuthRequired)
		admin.service.noteAuthRequired(account.ID, account.Config.Label, mark)
	}
	page := verification.PageURL
	if page == "" {
		page = "-"
	}
	admin.requests.log(account.Config.Label, "INFO", fmt.Sprintf(
		"账户验证完成 | 已认证=%t | 耗时=%s | 接口复核=%s | 页面=%s",
		verification.Authenticated, time.Since(startedAt).Round(time.Millisecond), apiCheck, page,
	))
	return verification, nil
}

// StartService 使用管理器提供的启动生命周期启动生成服务
func (admin *runtimeAdmin) StartService(ctx context.Context) (api.AdminStatus, error) {
	startedAt := time.Now()
	models, started, err := admin.service.Start(ctx, func() {
		status, statusErr := admin.Status(ctx)
		if statusErr == nil {
			admin.publishRuntimeSnapshot(ctx, status)
		}
	})
	if errors.Is(err, errServiceTransitioning) {
		return admin.Status(ctx)
	}
	if err != nil {
		status, statusErr := admin.Status(ctx)
		if statusErr == nil {
			admin.publishRuntimeSnapshot(ctx, status)
		}
		if errors.Is(err, context.Canceled) && admin.service.State() == "STOPPED" {
			admin.requests.log("service", "INFO", fmt.Sprintf(
				"生成服务启动已取消 | 耗时=%s",
				time.Since(startedAt).Round(time.Millisecond),
			))
			return status, statusErr
		}
		admin.requests.log("service", "ERROR", fmt.Sprintf(
			"生成服务启动失败 | 耗时=%s | 错误=%s",
			time.Since(startedAt).Round(time.Millisecond), strings.TrimSpace(err.Error()),
		))
		if errors.Is(err, aistudio.ErrNoEligibleAccount) {
			return api.AdminStatus{}, &adminOperationError{
				status: http.StatusBadRequest, code: "account_required", message: "请先启用一个可用账户",
			}
		}
		return api.AdminStatus{}, err
	}
	if len(models) == 0 {
		admin.requests.log("service", "ERROR", fmt.Sprintf(
			"生成服务启动失败 | 耗时=%s | 错误=没有可用账户",
			time.Since(startedAt).Round(time.Millisecond),
		))
		return api.AdminStatus{}, &adminOperationError{
			status: http.StatusBadRequest, code: "account_required", message: "请先添加一个可用账户",
		}
	}
	if started {
		admin.requests.log("service", "INFO", fmt.Sprintf(
			"生成服务就绪 | 模型=%d | Worker=%d/%d | 耗时=%s",
			len(models), len(admin.workers.WarmAccountIDs()), admin.workers.PrewarmTarget(),
			time.Since(startedAt).Round(time.Millisecond),
		))
	} else {
		admin.requests.log("service", "INFO", fmt.Sprintf(
			"生成服务运行中 | 模型=%d | Worker=%d/%d",
			len(models), len(admin.workers.WarmAccountIDs()), admin.workers.PrewarmTarget(),
		))
	}
	status, err := admin.Status(ctx)
	if err == nil {
		admin.publishRuntimeSnapshot(ctx, status)
	}
	return status, err
}

func (admin *runtimeAdmin) StopService(ctx context.Context) (api.AdminStatus, error) {
	startedAt := time.Now()
	admin.requests.log("service", "INFO", fmt.Sprintf(
		"生成服务停止 | Worker=%d",
		len(admin.workers.WarmAccountIDs()),
	))
	stopped, err := admin.service.Stop()
	if err != nil {
		admin.requests.log("service", "ERROR", fmt.Sprintf(
			"生成服务停止失败 | 耗时=%s | 错误=%s",
			time.Since(startedAt).Round(time.Millisecond), strings.TrimSpace(err.Error()),
		))
		return api.AdminStatus{}, err
	}
	if stopped {
		admin.requests.log("service", "INFO", fmt.Sprintf(
			"生成服务已停止 | 耗时=%s",
			time.Since(startedAt).Round(time.Millisecond),
		))
	} else {
		admin.requests.log("service", "INFO", "生成服务已处于停止状态")
	}
	status, err := admin.Status(ctx)
	if err == nil {
		admin.publishRuntimeSnapshot(ctx, status)
	}
	return status, err
}

func (admin *runtimeAdmin) ClearLogs(context.Context) error {
	admin.requests.clearLogs()
	return nil
}

// syncModelCache 在账户写入后刷新权威快照
func (admin *runtimeAdmin) syncModelCache() {
	ctx := admin.lifecycle
	_ = admin.service.SyncModels(ctx)
	status, err := admin.Status(ctx)
	if err == nil {
		admin.publishRuntimeSnapshot(ctx, status)
	}
}

func (admin *runtimeAdmin) syncAccountModelCatalog(ctx context.Context, account *aistudio.Account) {
	models, err := admin.service.syncAccountModels(ctx, account.ID)
	if err != nil {
		admin.service.publishModelAccess()
		return
	}
	if len(models) > 0 {
		admin.requests.log(account.Config.Label, "INFO", fmt.Sprintf("账户模型目录同步完成 | 模型=%d", len(models)))
	}
	admin.service.publishModelAccess()
}

// publishRuntimeSnapshot 推送管理页权威运行状态：状态与模型目录立即推送；账户列表与冷却列表只标记，由集中推送的协程构建
// （见 admin_feed.go）。会在 runtimeManager 持有 manager.mu 写锁时被调用（startService 调 StartService / StopService），
// 这里不能同步构建或等待构建。没有管理页连接时不推送，也不整理模型目录
func (admin *runtimeAdmin) publishRuntimeSnapshot(ctx context.Context, status api.AdminStatus) {
	admin.requests.noteAdminFeed(feedLists)
	if !admin.requests.hasSubscribers() {
		return
	}
	models, err := admin.Models(ctx)
	if err != nil {
		return
	}
	admin.requests.publish(api.AdminEvent{Type: "status", Data: status})
	admin.requests.publish(api.AdminEvent{Type: "models", Data: map[string]any{"models": models}})
}

// account 返回单个账户的管理视图：直接构建这一个账户的状态，不经过 Status() 的全量列表与缓存，管理操作刚写入的变化立即可见
func (admin *runtimeAdmin) account(accountID string) (api.AdminAccount, error) {
	if status, ok := admin.pool.StatusOf(accountID); ok {
		accounts := []api.AdminAccount{adminAccountDTO(status)}
		admin.ipPool().markAccounts(accounts)
		admin.workers.markExtraAccounts(accounts)
		admin.service.markAuthRecords(accounts)
		return accounts[0], nil
	}
	return api.AdminAccount{}, accountOperationError(fmt.Errorf("%w: %s", aistudio.ErrAccountNotFound, accountID))
}

func (admin *runtimeAdmin) effectiveProxy(accountProxy string) string {
	if proxy := strings.TrimSpace(accountProxy); proxy != "" {
		return proxy
	}
	return strings.TrimSpace(admin.config.Proxy)
}

// onboardingLogger 返回登录、验证时自动完成 AI Studio 首次使用页的日志回调：写“<operation> | 完成 AI Studio 首次使用页 | 勾选=N（…） | 按钮=… | 已做=… | 耗时=…”
// （格式同 Worker 启动时的那一行，见 onboardingCompletedMessage）
func (admin *runtimeAdmin) onboardingLogger(label string, operation string) func(camoufoxnative.OnboardingResult) {
	return func(result camoufoxnative.OnboardingResult) {
		admin.requests.log(label, "INFO", operation+" | "+onboardingCompletedMessage(result))
	}
}

// loginRequest 为已有账户的隔离登录或验证请求；proxy 为这次浏览器实际使用的出口（见 browserProxy）
func (admin *runtimeAdmin) loginRequest(account *aistudio.Account, directory string, proxy string) aistudio.IsolatedLoginRequest {
	return aistudio.IsolatedLoginRequest{
		AccountID: account.ID, Directory: directory, Proxy: proxy,
		Locale: account.Config.Locale, Timezone: account.Config.Timezone,
	}
}

// adminAccountDTO 投影一个账户的管理视图。Models 直接用账户池给的模型列表（账户池按目录缓存、只读，见 aistudio 的
// accountStatusModelsLocked），不再逐个账户复制：账户上千时每次整理全部账户要多分配几 MB；调用方不得修改它
func adminAccountDTO(status aistudio.AccountStatus) api.AdminAccount {
	models := status.Models
	message := status.Message
	if !status.Enabled {
		// 停用账户显示停用原因与时间；所属组织停用了 AI Studio（或服务受限等）时接上这个原因（新账户自动处理验证未通过的停用原因里
		// 已经带着时不重复）
		message = accountDisableNotes.message(status.ID)
		if reason := aistudio.RestrictionReason(status.Restriction); status.OrgDisabled && !strings.Contains(message, reason) {
			message += "；" + reason
		}
	}
	restriction := ""
	if status.OrgDisabled {
		restriction = string(aistudio.ParseRestriction(string(status.Restriction)))
	}
	return api.AdminAccount{
		ID: status.ID, Label: status.Label, Enabled: status.Enabled, State: string(status.State),
		Proxy: status.Proxy, Locale: status.Locale, Timezone: status.Timezone,
		Models: models, BenefitTier: status.BenefitTier, Message: message,
		BenefitTierKnown: status.BenefitTierKnown, Pool: status.Pool,
		ProxyPoolSlot: status.ProxySlot, ProxyPoolActive: status.ProxySlotActive,
		OrgDisabled: status.OrgDisabled, Restriction: restriction,
		Transition: string(status.Transition), ActiveRequests: status.ActiveRequests,
		DeviceBoundSession: deviceBoundExpiring(status.DeviceBoundSession, status.ChromeRenewal),
		// 试用档分类、依据与记录（见 aistudio/plan_status.go）
		PlanClass: adminPlanClass(status.PlanClass), PlanEvidence: adminPlanEvidence(status.PlanEvidence), PlanLimits: adminPlanLimits(status.PlanLimits),
	}
}

// adminPlanClass 投影试用档分类：未确认省略（管理页把没有分类的 Pro、Ultra 按未确认显示），没有这句 403 的服务账户列表与改动前逐字节相同
func adminPlanClass(class aistudio.PlanClass) string {
	if class == aistudio.PlanClassUnconfirmed {
		return ""
	}
	return string(class)
}

// adminPlanEvidence 投影试用档分类的依据，没有时为 nil
func adminPlanEvidence(evidence *aistudio.PlanEvidence) *api.AdminPlanEvidence {
	if evidence == nil {
		return nil
	}
	return &api.AdminPlanEvidence{
		Basis: evidence.Basis, Model: evidence.Model, Channel: string(evidence.Channel), At: evidence.At, Count: evidence.Count,
	}
}

// adminPlanLimits 投影账户的试用档记录，没有时为 nil（JSON 省略）
func adminPlanLimits(limits []aistudio.PlanLimitStatus) []api.AdminPlanLimit {
	if len(limits) == 0 {
		return nil
	}
	result := make([]api.AdminPlanLimit, 0, len(limits))
	for _, limit := range limits {
		result = append(result, api.AdminPlanLimit{
			Model: limit.Model, Channel: string(limit.Channel), FirstAt: limit.FirstAt, LastAt: limit.LastAt, Count: limit.Count,
			Short: limit.Short, Until: limit.Until, Recheck: limit.Recheck, Restricted: limit.Restricted, Source: limit.Source,
		})
	}
	return result
}

// adminTrialPlan 投影状态接口的试用档计数：没有账户有试用档记录时为 nil（省略，与加入它之前的返回相同）
func adminTrialPlan(counts aistudio.PlanClassCounts) *api.AdminTrialPlan {
	if counts.Limited == 0 {
		return nil
	}
	return &api.AdminTrialPlan{Pro: counts.ProTrial, Ultra: counts.UltraTrial, Limited: counts.Limited, Off: counts.Off}
}

func invalidAccount(err error) error {
	return &adminOperationError{
		status: http.StatusBadRequest, code: "invalid_account", message: err.Error(),
	}
}

// accountOperationWait 返回管理端账户操作（保存账户、重新登录、验证登录）等待独占租约的上限：REQUEST_TIMEOUT + 30 秒，即拆分期限之前
// 进行中的请求都受 REQUEST_TIMEOUT 限制时的隐含上限；生成服务没有设置时按默认请求超时
func (admin *runtimeAdmin) accountOperationWait() time.Duration {
	if admin.operationWait > 0 {
		return admin.operationWait
	}
	var timeout time.Duration
	if admin.service != nil {
		timeout = time.Duration(admin.service.timeout.Load())
	}
	if timeout <= 0 {
		timeout = config.Default().RequestTimeout
	}
	return timeout + drainTimeoutGrace
}

// errAccountLongBusy 返回管理端账户操作等满上限仍有请求在用账户的错误：多半是开始输出后的长流（最长到总时长上限，见 generate_context.go）
func errAccountLongBusy() error {
	return &adminOperationError{
		status: http.StatusConflict, code: "account_busy", message: "账户有长时间生成在进行，稍后重试",
	}
}

// acquireAccountForOperation 为管理端账户操作取得独占租约，最多等 accountOperationWait：不超过 REQUEST_TIMEOUT 的请求照常等它们结束后生效；
// 开始输出的长流可以持续到总时长上限，登记独占等待期间账户不发出新租约，不能让一次点击把账户挂到长流结束，等满后返回 account_busy。
// 不用秒级上限：持续有负载的账户几乎等不到短时间的空闲，保存代理或语言会一直失败。只限制取得租约，取得后的登录、验证照常用 ctx
func (admin *runtimeAdmin) acquireAccountForOperation(ctx context.Context, accountID string) (*aistudio.AccountLease, error) {
	acquireCtx, cancel := context.WithTimeout(ctx, admin.accountOperationWait())
	defer cancel()
	lease, err := admin.pool.AcquireAccount(acquireCtx, accountID)
	if err != nil {
		if acquireCtx.Err() != nil && ctx.Err() == nil {
			return nil, errAccountLongBusy()
		}
		return nil, accountOperationError(err)
	}
	return lease, nil
}

func accountOperationError(err error) error {
	switch {
	case errors.Is(err, aistudio.ErrAccountNotFound):
		return &adminOperationError{
			status: http.StatusNotFound, code: "account_not_found", message: err.Error(),
		}
	case errors.Is(err, aistudio.ErrAccountLeased):
		return &adminOperationError{
			status: http.StatusConflict, code: "account_busy", message: err.Error(),
		}
	default:
		return err
	}
}

func (admin *runtimeAdmin) RuntimeConfig(context.Context) (api.RuntimeConfig, error) {
	cfg, err := config.Load(admin.configPath)
	if err != nil {
		return api.RuntimeConfig{}, err
	}
	value := runtimeConfigDTO(cfg)
	value.TierRuleHints = tierRuleHintsDTO(admin.pool.TierRuleReport())
	return value, nil
}

// adminUneditedConfigKeys 为管理页面不编辑的配置键：保存时沿用 .env 中的现值
var adminUneditedConfigKeys = []string{"AUTO_START", "REQUEST_BODY_LOG", "ADMIN_PASSWORD"}

// uneditedInvalidConfigKeys 返回加载时取值无效、按默认值生效的项里管理页面不编辑的键：保存其他设置时沿用 .env 里的原行，
// 不把默认值写回抹掉原值（本页改不了它们，要在 .env 里改正）
func uneditedInvalidConfigKeys(invalid []config.InvalidValue) []string {
	var keys []string
	for _, item := range invalid {
		if slices.Contains(adminUneditedConfigKeys, item.Key) {
			keys = append(keys, item.Key)
		}
	}
	return keys
}

// invalidConfigError 表示管理页面提交的配置无效，返回 400 invalid_config（原先按上游错误返回 502）
func invalidConfigError(err error) error {
	return &adminOperationError{status: http.StatusBadRequest, code: "invalid_config", message: err.Error()}
}

func (admin *runtimeAdmin) UpdateRuntimeConfig(_ context.Context, value api.RuntimeConfig) (api.RuntimeConfig, error) {
	initTimeout, err := time.ParseDuration(value.InitTimeout)
	if err != nil {
		return api.RuntimeConfig{}, invalidConfigError(fmt.Errorf("INIT_TIMEOUT 无效: %w", err))
	}
	requestTimeout, err := time.ParseDuration(value.RequestTimeout)
	if err != nil {
		return api.RuntimeConfig{}, invalidConfigError(fmt.Errorf("REQUEST_TIMEOUT 无效: %w", err))
	}
	// 管理页面不编辑 AUTO_START、REQUEST_BODY_LOG 与 ADMIN_PASSWORD（adminUneditedConfigKeys），保存时沿用 .env 中的现值，避免被整体重写抹掉；
	// 其中取值无效、按默认值生效的（AUTO_START 写错时读不出 .env，到不了这里）沿用 .env 里的原行，不把默认值写回（见 Config.SaveKeeping）。
	// 现有 .env 读不出来时不保存：原先按默认值继续，会用空的 ADMIN_PASSWORD 与默认降级判定设置覆盖写盘。
	// 多服务器的键（CLUSTER_*，config.ClusterConfigKeys）管理页也不编辑：沿用 .env 里的原行（取值无效也照旧），文件里没有就不写
	// （不写进程环境变量里的值，所以不从 saved 复制）
	saved, loadErr := config.Load(admin.configPath)
	if loadErr != nil {
		return api.RuntimeConfig{}, &adminOperationError{
			status: http.StatusConflict, code: "config_unreadable",
			message: "现有配置文件读取失败，未保存（请先修正 .env）: " + loadErr.Error(),
		}
	}
	autoStart := saved.AutoStart
	requestBodyLog := saved.RequestBodyLog
	adminPassword := saved.AdminPassword
	// 首事件超时：旧版页面保存时不带该字段，沿用现值。与启动加载同一解析（0、off、整数秒或 Go 时长，见 config.ParseFirstEventTimeout）
	firstEventTimeout := saved.FirstEventTimeout
	if strings.TrimSpace(value.FirstEventTimeout) != "" {
		if firstEventTimeout, err = config.ParseFirstEventTimeout(value.FirstEventTimeout); err != nil {
			return api.RuntimeConfig{}, invalidConfigError(err)
		}
	}
	downgradeGuard := saved.DowngradeGuard
	// 降级判定设置：旧版页面保存时不带该字段，沿用现值
	if value.DowngradeGuard != nil {
		downgradeGuard = downgradeGuardFromAPI(*value.DowngradeGuard)
	}
	// Ultra 号池设置：旧版页面保存时不带这些字段，沿用现值（Ultra 常驻数可以为 0，不能用零值判断是否缺省）
	ultraExclusive, ultraWarm, ultraMax := saved.UltraExclusive, saved.UltraWarmWorkerLimit, saved.UltraMaxActiveWorkers
	ultraIncludePro := saved.UltraIncludePro
	if value.UltraExclusive != nil {
		ultraExclusive = *value.UltraExclusive
	}
	if value.UltraIncludePro != nil {
		ultraIncludePro = *value.UltraIncludePro
	}
	// Pro 号池设置：旧版页面保存时不带这些字段，沿用现值（漏掉时每次保存都会把 PRO_POOL 写成 false、峰值写成 0）
	proPool, proWarm, proMax := saved.ProPool, saved.ProWarmWorkerLimit, saved.ProMaxActiveWorkers
	if value.ProPool != nil {
		proPool = *value.ProPool
	}
	if value.ProWarmWorkerLimit != nil {
		proWarm = *value.ProWarmWorkerLimit
	}
	if value.ProMaxActiveWorkers != nil {
		proMax = *value.ProMaxActiveWorkers
	}
	if value.UltraWarmWorkerLimit != nil {
		ultraWarm = *value.UltraWarmWorkerLimit
	}
	if value.UltraMaxActiveWorkers != nil {
		ultraMax = *value.UltraMaxActiveWorkers
	}
	// 补充池设置：旧版页面保存时不带这些字段，沿用现值（漏掉时峰值为 0，过不了校验，以后每次保存都失败）
	extra := extraSettingsFromInput(value, saved)
	// 权益规则：旧版页面保存时不带这些字段，沿用现值；空数组表示没有规则，写法无效（long- 开头等）时由下面的 Validate 拒绝
	ultraOnlyModels, paidOnlyModels := saved.UltraOnlyModels, saved.PaidOnlyModels
	if value.UltraOnlyModels != nil {
		ultraOnlyModels = config.NormalizeModelList(*value.UltraOnlyModels)
	}
	if value.PaidOnlyModels != nil {
		paidOnlyModels = config.NormalizeModelList(*value.PaidOnlyModels)
	}
	// 数据型心跳：旧版页面保存时不带该字段，沿用现值
	streamDataHeartbeat := saved.StreamDataHeartbeat
	if value.StreamDataHeartbeat != nil {
		streamDataHeartbeat = *value.StreamDataHeartbeat
	}
	// 视频模型忽略系统提示：旧版页面保存时不带该字段，沿用现值
	omniIgnoreSystemPrompt := saved.OmniIgnoreSystemPrompt
	if value.OmniIgnoreSystemPrompt != nil {
		omniIgnoreSystemPrompt = *value.OmniIgnoreSystemPrompt
	}
	// 视频模型带图校验值（OMNI_IMAGE_BINDING）：旧版页面保存时不带该字段，沿用现值
	omniImageBinding := saved.OmniImageBinding
	if value.OmniImageBinding != nil {
		omniImageBinding = *value.OmniImageBinding
	}
	// 异常结束按错误返回（ABNORMAL_FINISH_ERROR）：旧版页面保存时不带该字段，沿用现值
	abnormalFinishError := saved.AbnormalFinishError
	if value.AbnormalFinishError != nil {
		abnormalFinishError = *value.AbnormalFinishError
	}
	// 自动续写：旧版页面保存时不带这些字段，沿用现值（默认总上限可以为 0，不能用零值判断是否缺省）
	longOutputEnabled, longOutputMaxTokens := saved.LongOutputEnabled, saved.LongOutputMaxTokens
	if value.LongOutputEnabled != nil {
		longOutputEnabled = *value.LongOutputEnabled
	}
	if value.LongOutputMaxTokens != nil {
		longOutputMaxTokens = *value.LongOutputMaxTokens
	}
	// 抗截断（ANTI_TRUNCATION_*、FULL_OUTPUT_WRAP）：旧版页面保存时不带这些字段，沿用现值（关闭与 0 轮、0 种换写法、拦截不换号都是有效值，不能用
	// 零值判断是否缺省）；轮数超出 0 到 8、写出方式不是 partial 或 error、换写法超出 0 到 3、结尾核对类别不是 off 或 fence、tag 的组合时由下面的
	// Validate 拒绝保存（结尾核对类别按 config.NormalizeAntiTruncationTailCheck 规范写法，空值拒绝）
	antiTruncationEnabled, antiTruncationMaxRounds := saved.AntiTruncationEnabled, saved.AntiTruncationMaxRounds
	antiTruncationFailure, fullOutputWrap := saved.AntiTruncationNonstreamFailure, saved.FullOutputWrap
	antiTruncationBlockRetries, antiTruncationBlockSwitch := saved.AntiTruncationBlockRetries, saved.AntiTruncationBlockSwitch
	antiTruncationTailCheck := saved.AntiTruncationTailCheck
	if value.AntiTruncationEnabled != nil {
		antiTruncationEnabled = *value.AntiTruncationEnabled
	}
	if value.AntiTruncationMaxRounds != nil {
		antiTruncationMaxRounds = *value.AntiTruncationMaxRounds
	}
	if value.AntiTruncationNonstreamFailure != nil {
		antiTruncationFailure = config.NormalizeAntiTruncationFailure(*value.AntiTruncationNonstreamFailure)
		if antiTruncationFailure == "" {
			return api.RuntimeConfig{}, invalidConfigError(errors.New("ANTI_TRUNCATION_NONSTREAM_FAILURE 必须是 partial 或 error"))
		}
	}
	if value.AntiTruncationBlockRetries != nil {
		antiTruncationBlockRetries = *value.AntiTruncationBlockRetries
	}
	if value.AntiTruncationBlockSwitch != nil {
		antiTruncationBlockSwitch = *value.AntiTruncationBlockSwitch
	}
	if value.AntiTruncationTailCheck != nil {
		antiTruncationTailCheck = config.NormalizeAntiTruncationTailCheck(*value.AntiTruncationTailCheck)
		if antiTruncationTailCheck == "" {
			return api.RuntimeConfig{}, invalidConfigError(errors.New(config.AntiTruncationTailCheckInvalidMessage))
		}
	}
	if value.FullOutputWrap != nil {
		fullOutputWrap = *value.FullOutputWrap
	}
	// 自动打开内置工具（AUTO_BUILTIN_TOOLS）：旧版页面保存时不带该字段，沿用现值；开关式写法换成 off 或 early（config.NormalizeAutoBuiltinTools），
	// 其余不是 off、fallback 或 early 时由下面的 Validate 拒绝保存
	autoBuiltinTools := saved.AutoBuiltinTools
	if value.AutoBuiltinTools != nil {
		autoBuiltinTools = config.NormalizeAutoBuiltinTools(*value.AutoBuiltinTools)
		if autoBuiltinTools == "" {
			return api.RuntimeConfig{}, invalidConfigError(errors.New(config.AutoBuiltinToolsInvalidMessage))
		}
	}
	// 试用档（TRIAL_PLAN_MODE、TRIAL_PLAN_RECHECK_DAYS）：旧版页面保存时不带这些字段，沿用现值；写法无效、超出 0 到 90 由下面的 Validate 拒绝
	trialPlanMode, trialPlanRecheckDays := config.NormalizeTrialPlanMode(saved.TrialPlanMode), saved.TrialPlanRecheckDays
	if value.TrialPlanMode != nil {
		trialPlanMode = config.NormalizeTrialPlanMode(*value.TrialPlanMode)
	}
	if value.TrialPlanRecheckDays != nil {
		trialPlanRecheckDays = *value.TrialPlanRecheckDays
	}
	// 单账户每分钟上限：旧版页面保存时不带该字段，沿用现值（0 表示关闭，不能用零值判断是否缺省）
	accountRPMLimit := saved.AccountRPMLimit
	if value.AccountRPMLimit != nil {
		accountRPMLimit = *value.AccountRPMLimit
	}
	// 获取 AI Studio API Key 的间隔：旧版页面保存时不带该字段，沿用现值（0 表示不等待）
	studioKeyDelay := saved.StudioKeyDelaySeconds
	if value.StudioKeyDelay != nil {
		studioKeyDelay = *value.StudioKeyDelay
	}
	// 流式优先 Playground 的模型：旧版页面保存时不带该字段，沿用现值；空数组表示清空
	streamPlaygroundModels := saved.StreamPlaygroundModels
	if value.StreamPlaygroundModels != nil {
		streamPlaygroundModels = config.NormalizeModelList(*value.StreamPlaygroundModels)
	}
	// 主用模型与排队上限：旧版页面保存时不带这些字段，沿用现值；空数组表示清空，排队上限 0 表示不排队
	primaryModels := saved.PrimaryModels
	if value.PrimaryModels != nil {
		primaryModels = config.NormalizeModelList(*value.PrimaryModels)
	}
	primaryQueueWait := saved.PrimaryQueueWait
	if strings.TrimSpace(value.PrimaryQueueWait) != "" {
		if primaryQueueWait, err = time.ParseDuration(strings.TrimSpace(value.PrimaryQueueWait)); err != nil {
			return api.RuntimeConfig{}, invalidConfigError(fmt.Errorf("PRIMARY_QUEUE_WAIT 无效: %w", err))
		}
	} else if primaryQueueWait > requestTimeout {
		// 旧版页面看不到排队上限：它把请求超时调到现值以下时按请求超时封顶，而不是报一个页面上没有的字段无效
		primaryQueueWait = requestTimeout
	}
	// Ultra 主用模型与排队上限：规则与普通主用模型相同（旧版页面沿用现值，空数组表示关闭，排队上限 0 表示不排队）
	ultraPrimaryModels := saved.UltraPrimaryModels
	if value.UltraPrimaryModels != nil {
		ultraPrimaryModels = config.NormalizeModelList(*value.UltraPrimaryModels)
	}
	ultraPrimaryQueueWait := saved.UltraPrimaryQueueWait
	if strings.TrimSpace(value.UltraPrimaryQueueWait) != "" {
		if ultraPrimaryQueueWait, err = time.ParseDuration(strings.TrimSpace(value.UltraPrimaryQueueWait)); err != nil {
			return api.RuntimeConfig{}, invalidConfigError(fmt.Errorf("ULTRA_PRIMARY_QUEUE_WAIT 无效: %w", err))
		}
	} else if ultraPrimaryQueueWait > requestTimeout {
		ultraPrimaryQueueWait = requestTimeout
	}
	// 其他模型的排队上限（OTHER_QUEUE_WAIT）：旧版页面保存时不带该字段，沿用现值（超过新的请求超时时按它封顶，理由同上）；0 表示关闭
	otherQueueWait := saved.OtherQueueWait
	if strings.TrimSpace(value.OtherQueueWait) != "" {
		if otherQueueWait, err = time.ParseDuration(strings.TrimSpace(value.OtherQueueWait)); err != nil {
			return api.RuntimeConfig{}, invalidConfigError(fmt.Errorf("OTHER_QUEUE_WAIT 无效: %w", err))
		}
	} else if otherQueueWait > requestTimeout {
		otherQueueWait = requestTimeout
	}
	// 模型过载快速失败（OVERLOAD_RETRY、OVERLOAD_PAUSE）：旧版页面保存时不带这些字段，沿用现值（0 是有效值：不收紧、不刹车）；
	// 超出范围（重试 0 到 4，暂停 0 或 5s 到 5m）由下面的 Validate 拒绝，返回 400
	overloadRetry, overloadPause := saved.OverloadRetry, saved.OverloadPause
	if value.OverloadRetry != nil {
		overloadRetry = *value.OverloadRetry
	}
	if strings.TrimSpace(value.OverloadPause) != "" {
		if overloadPause, err = time.ParseDuration(strings.TrimSpace(value.OverloadPause)); err != nil {
			return api.RuntimeConfig{}, invalidConfigError(fmt.Errorf("OVERLOAD_PAUSE 无效: %w", err))
		}
	}
	// 额度试探（QUOTA_PROBE_LIMIT）：旧版页面保存时不带该字段，沿用现值（0 是有效值：关闭）；超出 0 到 4 由下面的 Validate 拒绝，返回 400
	quotaProbeLimit := saved.QuotaProbeLimit
	if value.QuotaProbeLimit != nil {
		quotaProbeLimit = *value.QuotaProbeLimit
	}
	// 额度用完改用其他模型：旧版页面保存时不带这些字段，沿用现值；规则按规范写法保存，写法无效时由下面的 Validate 拒绝
	modelFallbacks, modelFallbackScope := saved.ModelFallbacks, saved.ModelFallbackScope
	if value.ModelFallbacks != nil {
		modelFallbacks, _ = config.NormalizeModelFallbacks(*value.ModelFallbacks)
	}
	if scope := config.NormalizeModelFallbackScope(value.ModelFallbackScope); scope != "" {
		modelFallbackScope = scope
	}
	// 媒体设置：旧版页面保存时不带这些字段，沿用现值；期限与大小按文本解析，写进 .env 与返回给页面的都是规范写法
	media, err := mediaSettingsFromInput(saved.Media, value)
	if err != nil {
		return api.RuntimeConfig{}, invalidConfigError(err)
	}
	// 默认代理先规范化：写进 .env 的与返回给页面的都是规范值，页面同步回表单后不再显示未保存，也不误报需要重启
	proxy, err := config.NormalizeProxy(value.Proxy)
	if err != nil {
		return api.RuntimeConfig{}, invalidConfigError(err)
	}
	// IP 池：旧版页面保存时不带该字段，沿用现值；地址写进 .env 与返回给页面的都是规范值
	poolSettings := saved.ProxyPool
	if value.ProxyPool != nil {
		if poolSettings, err = proxyPoolFromInput(*value.ProxyPool); err != nil {
			return api.RuntimeConfig{}, invalidConfigError(err)
		}
		// proxy_pool 不带固定分配的开关（见 api.RuntimeConfig.ProxyPoolFixed）：沿用现值
		poolSettings.Fixed = saved.ProxyPool.Fixed
	}
	// 固定分配：旧版页面保存时不带该字段，沿用现值
	if value.ProxyPoolFixed != nil {
		poolSettings.Fixed = *value.ProxyPoolFixed
	}
	// 坏 IP 自动换的上限：旧版页面保存时不带该字段，沿用现值（0 表示不自动换，不能用零值判断是否缺省）；范围由下面的 Validate 校验
	autoReplace := saved.ProxyPoolFixedAutoReplace
	if value.ProxyPoolFixedAutoReplace != nil {
		autoReplace = *value.ProxyPoolFixedAutoReplace
	}
	cfg := config.Config{
		AuthStates: value.AuthStates, ListenAddr: value.ListenAddr, ProxyAPIKey: config.EffectiveProxyAPIKey(value.APIKey),
		Proxy: proxy, ProxyPool: poolSettings, InitTimeout: initTimeout, RequestTimeout: requestTimeout, FirstEventTimeout: firstEventTimeout,
		WarmWorkerLimit: value.WarmWorkerLimit, MaxActiveWorkers: value.MaxActiveWorkers,
		UltraExclusive: ultraExclusive, UltraIncludePro: ultraIncludePro, UltraWarmWorkerLimit: ultraWarm, UltraMaxActiveWorkers: ultraMax,
		ProPool: proPool, ProWarmWorkerLimit: proWarm, ProMaxActiveWorkers: proMax,
		ExtraPool: extra.ExtraPool, ExtraPoolMode: extra.ExtraPoolMode, ExtraPoolDefaultPaid: extra.ExtraPoolDefaultPaid,
		ExtraPoolIncludeUltra: extra.ExtraPoolIncludeUltra, ExtraWarmWorkerLimit: extra.ExtraWarmWorkerLimit,
		ExtraMaxActiveWorkers: extra.ExtraMaxActiveWorkers, UltraOnlyModels: ultraOnlyModels, PaidOnlyModels: paidOnlyModels,
		StreamDataHeartbeat:    streamDataHeartbeat,
		WarmStartupConcurrency: value.WarmStartupConcurrency,
		PerAccountConcurrency:  value.PerAccountConcurrency,
		AccountRPMLimit:        accountRPMLimit,
		StudioKeyDelaySeconds:  studioKeyDelay,
		RoutingStrategy:        value.RoutingStrategy,
		UpstreamChannels:       value.UpstreamChannels,
		StreamPlaygroundModels: streamPlaygroundModels,
		PrimaryModels:          primaryModels,
		PrimaryQueueWait:       primaryQueueWait,
		UltraPrimaryModels:     ultraPrimaryModels,
		UltraPrimaryQueueWait:  ultraPrimaryQueueWait,
		OtherQueueWait:         otherQueueWait,
		OverloadRetry:          overloadRetry,
		OverloadPause:          overloadPause,
		QuotaProbeLimit:        quotaProbeLimit,
		ModelFallbacks:         modelFallbacks,
		ModelFallbackScope:     modelFallbackScope,
		TemporaryChat:          value.TemporaryChat,
		IgnoreClientSeed:       value.IgnoreClientSeed,
		RepeatPromptNonce:      value.RepeatPromptNonce,
		AbnormalFinishError:    abnormalFinishError,
		MinOutputTokens:        value.MinOutputTokens,
		OmniIgnoreSystemPrompt: omniIgnoreSystemPrompt,
		OmniImageBinding:       omniImageBinding,
		LongOutputEnabled:      longOutputEnabled,
		LongOutputMaxTokens:    longOutputMaxTokens,
		WAABackend:             value.WAABackend,
		AutoStart:              autoStart,
		RequestBodyLog:         requestBodyLog,
		AdminPassword:          adminPassword,
		DowngradeGuard:         downgradeGuard,
		Media:                  media,
		// 漏写会被存成 0（静默关闭自动换）
		ProxyPoolFixedAutoReplace: autoReplace,
		// 抗截断
		AntiTruncationEnabled:          antiTruncationEnabled,
		AntiTruncationMaxRounds:        antiTruncationMaxRounds,
		AntiTruncationNonstreamFailure: antiTruncationFailure,
		AntiTruncationBlockRetries:     antiTruncationBlockRetries,
		AntiTruncationBlockSwitch:      antiTruncationBlockSwitch,
		AntiTruncationTailCheck:        antiTruncationTailCheck,
		FullOutputWrap:                 fullOutputWrap,
		// 自动打开内置工具
		AutoBuiltinTools: autoBuiltinTools,
		// 试用档
		TrialPlanMode:        trialPlanMode,
		TrialPlanRecheckDays: trialPlanRecheckDays,
	}
	if err := cfg.Validate(); err != nil {
		return api.RuntimeConfig{}, invalidConfigError(err)
	}
	// PRO_POOL 默认开启的升级提示（见 pro_pool.go）：.env 与进程环境变量都没有写 PRO_POOL 时，只有这次保存改了 Pro 号池的设置
	// （开关或两个 Worker 数）才写出 PRO_POOL，算运维做过选择、不再提示；只保存其他设置时不写这一行，开关仍按默认开启、照旧提示
	var unset []string
	if !config.KeyConfigured(admin.configPath, "PRO_POOL") &&
		proPool == saved.ProPool && proWarm == saved.ProWarmWorkerLimit && proMax == saved.ProMaxActiveWorkers {
		unset = []string{"PRO_POOL"}
	}
	// 固定分配从没开过（.env 与进程环境变量都没有写 PROXY_POOL_FIXED）时保存 false 不写这一行：.env 与加入固定分配之前逐字节相同；
	// 文件里有这一行后照常写真实值
	if !poolSettings.Fixed && !config.KeyConfigured(admin.configPath, "PROXY_POOL_FIXED") {
		unset = append(unset, "PROXY_POOL_FIXED")
	}
	// 坏 IP 自动换的上限同理：从没写过这一项、保存的是默认值时不写，.env 与加入这一项之前逐字节相同
	if autoReplace == config.DefaultProxyPoolFixedAutoReplace && !config.KeyConfigured(admin.configPath, "PROXY_POOL_FIXED_AUTO_REPLACE") {
		unset = append(unset, "PROXY_POOL_FIXED_AUTO_REPLACE")
	}
	keep := append(uneditedInvalidConfigKeys(saved.Invalid), config.ClusterConfigKeys...)
	if err := cfg.SaveKeepingUnset(admin.configPath, keep, unset); err != nil {
		return api.RuntimeConfig{}, err
	}
	admin.requests.log("service", "INFO", "服务配置已保存")
	// 保存后 .env 里本页编辑的值都有效了；仍然无效的只剩进程环境变量里的项与本页不编辑、沿用原行的项（重新读取一次，管理页照常提示）
	if reloaded, err := config.Load(admin.configPath); err == nil {
		cfg.Invalid = reloaded.Invalid
	}
	return runtimeConfigDTO(cfg), nil
}

func (admin *runtimeAdmin) Cooldowns(context.Context) ([]api.AdminCooldown, error) {
	return adminCooldownList(admin.pool), nil
}

// adminCooldownList 为管理接口的冷却列表（GET /api/cooldowns；集中推送与账户列表共用一次账户池状态，见 feedLists）：
// 全局 * 冷却按账户目录里的每个模型展开，每个键取较晚的一条（见 adminCooldownsFrom）
func adminCooldownList(pool *aistudio.AccountPool) []api.AdminCooldown {
	return adminCooldownsFrom(pool.Status(), time.Now())
}

func (admin *runtimeAdmin) Requests(context.Context) ([]api.AdminRequest, error) {
	return admin.requests.list(), nil
}

func (admin *runtimeAdmin) CancelRequest(_ context.Context, id string) error {
	return admin.requests.cancel(id)
}

// adminEventSource 提供管理事件流的当前快照
type adminEventSource interface {
	Models(context.Context) ([]aistudio.Model, error)
	Status(context.Context) (api.AdminStatus, error)
	Accounts(context.Context) ([]api.AdminAccount, error)
	Cooldowns(context.Context) ([]api.AdminCooldown, error)
}

// Models 返回当前运行时完整目录与各模型可用通道
func (admin *runtimeAdmin) Models(ctx context.Context) ([]aistudio.Model, error) {
	return admin.service.catalogModels(), nil
}

func (admin *runtimeAdmin) Events(ctx context.Context) (<-chan api.AdminEvent, error) {
	return openAdminEvents(ctx, admin.lifecycle, admin.requests, admin)
}

// openAdminEvents 创建绑定进程生命周期的管理事件流。状态、账户列表与冷却列表的更新由集中推送构建（见 admin_feed.go）：全部连接
// 共用同一份快照与编码，有变化才推送；初始事件里的账户列表与冷却列表同样取集中推送的当前版本（必要时先同步构建一次）。
// ctx 带 api.WithAdminEventsDelta 的连接（GET /api/events?delta=1）在第一份整份列表之后改收增量事件
func openAdminEvents(
	ctx context.Context,
	lifecycle context.Context,
	requests *requestRegistry,
	source adminEventSource,
) (<-chan api.AdminEvent, error) {
	eventCtx, cancel := context.WithCancel(ctx)
	stopLifecycle := context.AfterFunc(lifecycle, cancel)
	fail := func(err error) (<-chan api.AdminEvent, error) {
		stopLifecycle()
		cancel()
		return nil, err
	}
	subscriber := requests.subscribe(eventCtx)
	models, err := source.Models(eventCtx)
	if err != nil {
		return fail(err)
	}
	status, err := source.Status(eventCtx)
	if err != nil {
		return fail(err)
	}
	conn, accounts, cooldowns, err := requests.adminFeed().attach(source, api.AdminEventsDelta(ctx))
	if err != nil {
		return fail(err)
	}
	live := requests.activateSubscriber(
		subscriber,
		[]api.AdminEvent{
			{Type: "status", Data: status},
			{Type: "models", Data: map[string]any{"models": models}},
			accounts.notice(),
		},
		[]api.AdminEvent{cooldowns.notice()},
	)
	// 不带缓冲：集中推送的快照在写出协程接收之前一直改取最新版本（见 adminFeedSend），慢链路上在途的快照最多两份（正在写的一份与
	// 交出时的最新版本），不会排着几份旧的全量快照
	events := make(chan api.AdminEvent)
	go func() {
		defer stopLifecycle()
		defer cancel()
		defer close(events)
		defer conn.close()
		for {
			var event api.AdminEvent
			select {
			case received, ok := <-live:
				if !ok {
					return
				}
				event = received
			case <-eventCtx.Done():
				return
			}
			send, pending := conn.prepare(event)
			for pending {
				// 这一类已经有新版本时先改取（写出协程同时在等时 select 随机选，可能交出旧版本）
				select {
				case <-send.changed:
					send, pending = conn.latest(send.kind)
					continue
				default:
				}
				select {
				case events <- send.event:
					conn.commit(send)
					pending = false
				case <-send.changed:
					// 等写出协程接收期间这一类有了新版本：改取最新版本（按这个连接已发出的版本重算增量；状态与已发出的相同时不再发）
					send, pending = conn.latest(send.kind)
				case <-eventCtx.Done():
					return
				}
			}
		}
	}()
	return events, nil
}

// start 登记活动请求；经 /ultra 进入的请求标记为 Ultra 号池
func (registry *requestRegistry) start(ctx context.Context, request aistudio.GenerateRequest, cancel context.CancelFunc) {
	tracked := trackedRequest{
		request: api.AdminRequest{
			ID: request.ID, Model: request.Model, AccountID: request.AccountID,
			State: "queued", StartedAt: time.Now().UTC(), Pool: requestPoolLabel(ctx),
		},
		cancel: cancel,
	}
	registry.mu.Lock()
	registry.active[request.ID] = tracked
	registry.publishLocked(api.AdminEvent{Type: "request", Data: tracked.request})
	registry.mu.Unlock()
}

func (registry *requestRegistry) markRunning(id string, accountID string, accountLabel string) {
	registry.mu.Lock()
	tracked, exists := registry.active[id]
	if exists {
		tracked.request.AccountID = accountID
		tracked.request.AccountLabel = accountLabel
		tracked.request.State = "running"
		registry.active[id] = tracked
		registry.publishLocked(api.AdminEvent{Type: "request", Data: tracked.request})
	}
	registry.mu.Unlock()
}

// markExtra 记录请求本次尝试的租约是否借自补充池（EXTRA_POOL）：只在变化时更新并推送，没有借用过的请求什么也不做（与没有补充池时相同）
func (registry *requestRegistry) markExtra(id string, extra bool) {
	registry.mu.Lock()
	if tracked, exists := registry.active[id]; exists && tracked.request.Extra != extra {
		tracked.request.Extra = extra
		registry.active[id] = tracked
		registry.publishLocked(api.AdminEvent{Type: "request", Data: tracked.request})
	}
	registry.mu.Unlock()
}

// markChannel 记录请求本次尝试使用的上游通道
func (registry *requestRegistry) markChannel(id string, channel string) {
	registry.mu.Lock()
	if tracked, exists := registry.active[id]; exists {
		tracked.request.Channel = channel
		registry.active[id] = tracked
		registry.publishLocked(api.AdminEvent{Type: "request", Data: tracked.request})
	}
	registry.mu.Unlock()
}

func (registry *requestRegistry) finish(id string, state string, requestErr error) {
	registry.mu.Lock()
	tracked, exists := registry.active[id]
	if exists {
		delete(registry.active, id)
		tracked.request.State = state
		registry.publishLocked(api.AdminEvent{Type: "request", Data: tracked.request})
	}
	registry.mu.Unlock()
}

func (registry *requestRegistry) list() []api.AdminRequest {
	registry.mu.Lock()
	requests := make([]api.AdminRequest, 0, len(registry.active))
	for _, tracked := range registry.active {
		requests = append(requests, tracked.request)
	}
	registry.mu.Unlock()
	sort.Slice(requests, func(left int, right int) bool {
		return requests[left].StartedAt.Before(requests[right].StartedAt)
	})
	return requests
}

func (registry *requestRegistry) count() int {
	registry.mu.Lock()
	count := len(registry.active)
	registry.mu.Unlock()
	return count
}

func (registry *requestRegistry) cancel(id string) error {
	registry.mu.Lock()
	tracked, exists := registry.active[id]
	registry.mu.Unlock()
	if !exists {
		return &adminOperationError{
			status: http.StatusNotFound, code: "request_not_found",
			message: fmt.Sprintf("活动请求不存在: %s", id),
		}
	}
	tracked.cancel()
	return nil
}

func (registry *requestRegistry) cancelAll() {
	registry.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(registry.active))
	for _, tracked := range registry.active {
		cancels = append(cancels, tracked.cancel)
	}
	registry.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (registry *requestRegistry) log(source string, level string, message string) {
	registry.recordLog(api.AdminLog{Source: source, Level: level, Message: message, Event: "runtime.message"})
}

// logDurable 与 log 相同，但进入独立的小队列、由写入协程优先写出：普通日志占满控制台队列时也不丢，调用方协程也不阻塞
// （独立队列满时同样丢弃并计数）。只用于很少出现或已限频、又必须留在运行日志里的行
// （如“额度 429 详情未识别”，同一种 10 分钟只写一条，丢了要再等 10 分钟）
func (registry *requestRegistry) logDurable(source string, level string, message string) {
	registry.recordLogWith(api.AdminLog{Source: source, Level: level, Message: message, Event: "runtime.message"}, true)
}

// recordLog 将同一结构化事件发布到管理页面与控制台；控制台队列满时丢弃并计数（见 writeConsole）
func (registry *requestRegistry) recordLog(entry api.AdminLog) {
	registry.recordLogWith(entry, false)
}

// recordLogWith 为 recordLog 的实现：durable 为真时进入 consoleDurable 队列。从不阻塞：队列满时丢弃并计数；
// 写入协程开始收尾（生命周期结束后的关闭阶段）后在当前协程直接写运行日志。
// 判断与入队都在 mu 内（发送不阻塞），与写入协程置位 consoleStopped 互斥：不会在队列写空后才入队、无人再读
func (registry *requestRegistry) recordLogWith(entry api.AdminLog, durable bool) {
	entry.Time = time.Now().UTC()
	registry.mu.Lock()
	registry.logs = append(registry.logs, entry)
	if len(registry.logs) >= adminLogCompactAt {
		copy(registry.logs, registry.logs[len(registry.logs)-adminLogRetain:])
		registry.logs = registry.logs[:adminLogRetain]
	}
	registry.publishLocked(api.AdminEvent{Type: "log", Data: entry})
	stopped := registry.consoleStopped.Load()
	if !stopped {
		queue := registry.console
		if durable {
			queue = registry.consoleDurable
		}
		select {
		case queue <- entry:
		default:
			registry.consoleDropped.Add(1)
		}
	}
	registry.mu.Unlock()
	if stopped {
		registry.writeConsoleEntry(context.Background(), entry)
	}
}

// writeConsole 把控制台队列里的日志写进运行日志，consoleDurable 优先；每 consoleDropReportInterval 检查一次丢弃计数，
// 有丢弃时汇总记一行 WARN “控制台队列已满，丢弃 N 条日志”（汇总行本身不经过队列，也不进管理页面）。
// ctx 结束时先在 mu 内置位 consoleStopped（之后的日志由调用方直接写），再写完两个队列里剩下的日志、汇总丢弃数，
// 最后关闭 consoleDone 后退出
func (registry *requestRegistry) writeConsole(ctx context.Context) {
	if registry.consoleDone != nil {
		defer close(registry.consoleDone)
	}
	interval := consoleDropReportInterval
	if registry.dropReportInterval > 0 {
		interval = registry.dropReportInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case entry := <-registry.consoleDurable:
			registry.writeConsoleEntry(ctx, entry)
			continue
		default:
		}
		select {
		case entry := <-registry.consoleDurable:
			registry.writeConsoleEntry(ctx, entry)
		case entry := <-registry.console:
			registry.writeConsoleEntry(ctx, entry)
		case <-ticker.C:
			registry.reportConsoleDrops(ctx)
		case <-ctx.Done():
			registry.mu.Lock()
			registry.consoleStopped.Store(true)
			registry.mu.Unlock()
			// 关闭阶段处理器仍可用：用不会取消的上下文写完剩下的日志
			flushCtx := context.WithoutCancel(ctx)
			for drained := false; !drained; {
				select {
				case entry := <-registry.consoleDurable:
					registry.writeConsoleEntry(flushCtx, entry)
				case entry := <-registry.console:
					registry.writeConsoleEntry(flushCtx, entry)
				default:
					drained = true
				}
			}
			registry.reportConsoleDrops(flushCtx)
			return
		}
	}
}

// reportConsoleDrops 在有丢弃时汇总记一行 WARN 并清零计数
func (registry *requestRegistry) reportConsoleDrops(ctx context.Context) {
	dropped := registry.consoleDropped.Swap(0)
	if dropped <= 0 {
		return
	}
	registry.writeConsoleEntry(ctx, api.AdminLog{
		Time: time.Now().UTC(), Source: "service", Level: "WARN", Event: "runtime.message",
		Message: fmt.Sprintf("控制台队列已满，丢弃 %d 条日志 | 丢弃=%d | 管理页面只保留最近 %d 条，计数以用量账本为准", dropped, dropped, adminLogRetain),
	})
}

// waitConsole 等写入协程收尾完成，最多等 timeout：进程退出前调用，保证队列里剩下的日志与丢弃汇总写出
func (registry *requestRegistry) waitConsole(timeout time.Duration) {
	if registry == nil || registry.consoleDone == nil {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-registry.consoleDone:
	case <-timer.C:
	}
}

// writeConsoleEntry 把一条日志写进运行日志（consoleHandler，未注入时为 slog 默认处理器；处理器可并发调用）
func (registry *requestRegistry) writeConsoleEntry(ctx context.Context, entry api.AdminLog) {
	level := slog.LevelInfo
	switch strings.ToUpper(entry.Level) {
	case "ERROR":
		level = slog.LevelError
	case "WARN":
		level = slog.LevelWarn
	}
	record := slog.NewRecord(entry.Time, level, entry.Message, 0)
	record.AddAttrs(slog.String("event", entry.Event), slog.String("source", entry.Source))
	if entry.Request != nil {
		record.AddAttrs(slog.Any("request", entry.Request))
	}
	handler := registry.consoleHandler
	if handler == nil {
		handler = slog.Default().Handler()
	}
	_ = handler.Handle(ctx, record)
}

func (registry *requestRegistry) clearLogs() {
	registry.mu.Lock()
	registry.logs = registry.logs[:0]
	registry.mu.Unlock()
}

// newEventSubscriber 创建管理页有界事件队列
func newEventSubscriber(ctx context.Context) *eventSubscriber {
	return &eventSubscriber{
		ctx: ctx, events: make(chan api.AdminEvent, 16), wake: make(chan struct{}, 1),
		pending: make([]api.AdminEvent, 0, 256),
	}
}

func (subscriber *eventSubscriber) enqueue(event api.AdminEvent) {
	subscriber.mu.Lock()
	subscriber.enqueueLocked(event)
	subscriber.mu.Unlock()
	subscriber.notify()
}

func (subscriber *eventSubscriber) enqueueLocked(event api.AdminEvent) {
	switch event.Type {
	case "status", "models", "accounts", "cooldowns":
		for index := len(subscriber.pending) - 1; index >= 0; index-- {
			if subscriber.pending[index].Type == event.Type {
				// 状态快照保留生成时刻较新的一份：集中推送构建的状态与步骤变化时即时推送的状态交错到达时，晚到的旧快照不覆盖新的
				if event.Type == "status" && olderStatus(event, subscriber.pending[index]) {
					return
				}
				subscriber.pending[index] = event
				return
			}
		}
	case "request":
		request := event.Data.(api.AdminRequest)
		for index := len(subscriber.pending) - 1; index >= 0; index-- {
			pending := subscriber.pending[index]
			if pending.Type == "request" && pending.Data.(api.AdminRequest).ID == request.ID {
				subscriber.pending[index] = event
				return
			}
		}
		subscriber.pendingRequests++
	case "log":
		subscriber.pendingLogs++
	}
	subscriber.pending = append(subscriber.pending, event)
	if subscriber.pendingLogs >= adminLogCompactAt {
		subscriber.trimPendingLocked("log", adminLogRetain)
	}
	if subscriber.pendingRequests >= adminRequestCompactAt {
		subscriber.trimPendingLocked("request", adminRequestRetain)
	}
}

// olderStatus 判断状态事件 event 的生成时刻早于 than 的（任一方没有生成时刻时不算）
func olderStatus(event api.AdminEvent, than api.AdminEvent) bool {
	status, ok := event.Data.(api.AdminStatus)
	pending, pendingOK := than.Data.(api.AdminStatus)
	return ok && pendingOK && !status.Time.IsZero() && status.Time.Before(pending.Time)
}

func (subscriber *eventSubscriber) trimPendingLocked(eventType string, retain int) {
	count := subscriber.pendingLogs
	if eventType == "request" {
		count = subscriber.pendingRequests
	}
	drop := count - retain
	compacted := subscriber.pending[:0]
	for _, event := range subscriber.pending {
		if event.Type == eventType && drop > 0 {
			drop--
			continue
		}
		compacted = append(compacted, event)
	}
	subscriber.pending = compacted
	if eventType == "request" {
		subscriber.pendingRequests = retain
	} else {
		subscriber.pendingLogs = retain
	}
}

func (subscriber *eventSubscriber) activate(initial []api.AdminEvent) {
	subscriber.mu.Lock()
	buffered := append([]api.AdminEvent(nil), subscriber.pending...)
	subscriber.pending = subscriber.pending[:0]
	subscriber.pendingLogs = 0
	subscriber.pendingRequests = 0
	for _, event := range initial {
		subscriber.enqueueLocked(event)
	}
	for _, event := range buffered {
		if event.Type != "log" {
			subscriber.enqueueLocked(event)
		}
	}
	subscriber.mu.Unlock()
	subscriber.notify()
}

func (subscriber *eventSubscriber) notify() {
	select {
	case subscriber.wake <- struct{}{}:
	default:
	}
}

func (subscriber *eventSubscriber) next() (api.AdminEvent, bool) {
	subscriber.mu.Lock()
	defer subscriber.mu.Unlock()
	if len(subscriber.pending) == 0 {
		return api.AdminEvent{}, false
	}
	event := subscriber.pending[0]
	subscriber.pending[0] = api.AdminEvent{}
	subscriber.pending = subscriber.pending[1:]
	if event.Type == "log" {
		subscriber.pendingLogs--
	}
	if event.Type == "request" {
		subscriber.pendingRequests--
	}
	if len(subscriber.pending) == 0 {
		subscriber.pending = nil
	}
	return event, true
}

func (subscriber *eventSubscriber) run() {
	defer close(subscriber.events)
	for {
		if event, ok := subscriber.next(); ok {
			select {
			case subscriber.events <- event:
				continue
			case <-subscriber.ctx.Done():
				return
			}
		}
		select {
		case <-subscriber.wake:
		case <-subscriber.ctx.Done():
			return
		}
	}
}

func (registry *requestRegistry) subscribe(ctx context.Context) *eventSubscriber {
	subscriber := newEventSubscriber(ctx)
	registry.mu.Lock()
	registry.subscribers[subscriber] = struct{}{}
	registry.mu.Unlock()
	go func() {
		<-ctx.Done()
		registry.mu.Lock()
		delete(registry.subscribers, subscriber)
		registry.mu.Unlock()
	}()
	return subscriber
}

// activateSubscriber 原子衔接日志请求快照与实时事件
func (registry *requestRegistry) activateSubscriber(
	subscriber *eventSubscriber,
	prefix []api.AdminEvent,
	suffix []api.AdminEvent,
) <-chan api.AdminEvent {
	registry.mu.Lock()
	initialLogs := registry.logs
	if len(initialLogs) > adminLogInitialEvents {
		initialLogs = initialLogs[len(initialLogs)-adminLogInitialEvents:]
	}
	initial := make([]api.AdminEvent, 0, len(prefix)+len(initialLogs)+len(suffix)+len(registry.active))
	initial = append(initial, prefix...)
	for _, entry := range initialLogs {
		initial = append(initial, api.AdminEvent{Type: "log", Data: entry})
	}
	initial = append(initial, suffix...)
	requests := make([]api.AdminRequest, 0, len(registry.active))
	for _, tracked := range registry.active {
		requests = append(requests, tracked.request)
	}
	sort.Slice(requests, func(left int, right int) bool {
		return requests[left].StartedAt.Before(requests[right].StartedAt)
	})
	for _, request := range requests {
		initial = append(initial, api.AdminEvent{Type: "request", Data: request})
	}
	subscriber.activate(initial)
	registry.mu.Unlock()
	go subscriber.run()
	return subscriber.events
}

func (registry *requestRegistry) publishLocked(event api.AdminEvent) {
	registry.noteAdminFeedLocked(event)
	for subscriber := range registry.subscribers {
		subscriber.enqueue(event)
	}
}

// hasSubscribers 判断有没有管理页连接（订阅者）：没有时即时推送的快照不必整理
func (registry *requestRegistry) hasSubscribers() bool {
	if registry == nil {
		return false
	}
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return len(registry.subscribers) > 0
}

// publish 向管理页订阅者发布增量事件
func (registry *requestRegistry) publish(event api.AdminEvent) {
	registry.mu.Lock()
	registry.publishLocked(event)
	registry.mu.Unlock()
}

func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "(devel)"
	}
	return info.Main.Version
}

func runtimeConfigDTO(cfg config.Config) api.RuntimeConfig {
	media := cfg.Media.Normalized()
	proxyPoolFixed := cfg.ProxyPool.Fixed
	proxyPoolFixedAutoReplace := cfg.ProxyPoolFixedAutoReplace
	overloadRetry := cfg.OverloadRetry
	quotaProbeLimit := cfg.QuotaProbeLimit
	antiTruncationMaxRounds := cfg.AntiTruncationMaxRounds
	antiTruncationFailure := config.AntiTruncationFailureOrDefault(cfg.AntiTruncationNonstreamFailure)
	antiTruncationBlockRetries := cfg.AntiTruncationBlockRetries
	antiTruncationTailCheck := config.AntiTruncationTailCheckOrDefault(cfg.AntiTruncationTailCheck)
	autoBuiltinTools := config.AutoBuiltinToolsOrDefault(cfg.AutoBuiltinTools)
	// 试用档的两项与默认值（learn、7）不同时才返回：都是默认值时与加入这两项之前的返回逐字节相同，管理页没收到时按默认值显示
	var trialPlanMode *string
	var trialPlanRecheckDays *int
	if mode := config.NormalizeTrialPlanMode(cfg.TrialPlanMode); mode != config.TrialPlanModeLearn {
		trialPlanMode = &mode
	}
	if days := cfg.TrialPlanRecheckDays; days != config.DefaultTrialPlanRecheckDays {
		trialPlanRecheckDays = &days
	}
	streamPlaygroundModels := append([]string{}, cfg.StreamPlaygroundModels...)
	primaryModels := append([]string{}, cfg.PrimaryModels...)
	ultraPrimaryModels := append([]string{}, cfg.UltraPrimaryModels...)
	ultraOnlyModels := append([]string{}, cfg.UltraOnlyModels...)
	paidOnlyModels := append([]string{}, cfg.PaidOnlyModels...)
	modelFallbacks := cfg.ModelFallbacks
	extraPoolMode := config.NormalizeExtraPoolMode(cfg.ExtraPoolMode)
	return api.RuntimeConfig{
		AuthStates: cfg.AuthStates, ListenAddr: cfg.ListenAddr, APIKey: cfg.ProxyAPIKey,
		ActiveListenAddr: cfg.ListenAddr, ActiveAPIKey: cfg.ProxyAPIKey,
		Proxy: cfg.Proxy, InitTimeout: cfg.InitTimeout.String(), RequestTimeout: cfg.RequestTimeout.String(),
		FirstEventTimeout: cfg.FirstEventTimeout.String(), WarmWorkerLimit: cfg.WarmWorkerLimit, MaxActiveWorkers: cfg.MaxActiveWorkers,
		WarmStartupConcurrency: cfg.WarmStartupConcurrency,
		PerAccountConcurrency:  cfg.PerAccountConcurrency,
		AccountRPMLimit:        &cfg.AccountRPMLimit,
		StudioKeyDelay:         &cfg.StudioKeyDelaySeconds,
		RoutingStrategy:        cfg.RoutingStrategy,
		UpstreamChannels:       cfg.UpstreamChannels,
		TemporaryChat:          cfg.TemporaryChat,
		IgnoreClientSeed:       cfg.IgnoreClientSeed,
		RepeatPromptNonce:      cfg.RepeatPromptNonce,
		MinOutputTokens:        cfg.MinOutputTokens,
		WAABackend:             cfg.WAABackend,
		DowngradeGuard:         downgradeGuardToAPI(cfg.DowngradeGuard),
		UltraExclusive:         &cfg.UltraExclusive,
		UltraIncludePro:        &cfg.UltraIncludePro,
		ProPool:                &cfg.ProPool,
		ProWarmWorkerLimit:     &cfg.ProWarmWorkerLimit,
		ProMaxActiveWorkers:    &cfg.ProMaxActiveWorkers,
		ExtraPool:              &cfg.ExtraPool,
		ExtraPoolMode:          &extraPoolMode,
		ExtraPoolDefaultPaid:   &cfg.ExtraPoolDefaultPaid,
		ExtraPoolIncludeUltra:  &cfg.ExtraPoolIncludeUltra,
		ExtraWarmWorkerLimit:   &cfg.ExtraWarmWorkerLimit,
		ExtraMaxActiveWorkers:  &cfg.ExtraMaxActiveWorkers,
		UltraOnlyModels:        &ultraOnlyModels,
		PaidOnlyModels:         &paidOnlyModels,
		StreamDataHeartbeat:    &cfg.StreamDataHeartbeat,
		OmniIgnoreSystemPrompt: &cfg.OmniIgnoreSystemPrompt,
		OmniImageBinding:       &cfg.OmniImageBinding,
		AbnormalFinishError:    &cfg.AbnormalFinishError,
		LongOutputEnabled:      &cfg.LongOutputEnabled,
		LongOutputMaxTokens:    &cfg.LongOutputMaxTokens,
		UltraWarmWorkerLimit:   &cfg.UltraWarmWorkerLimit,
		UltraMaxActiveWorkers:  &cfg.UltraMaxActiveWorkers,
		StreamPlaygroundModels: &streamPlaygroundModels,
		PrimaryModels:          &primaryModels,
		PrimaryQueueWait:       cfg.PrimaryQueueWait.String(),
		UltraPrimaryModels:     &ultraPrimaryModels,
		UltraPrimaryQueueWait:  cfg.UltraPrimaryQueueWait.String(),
		OtherQueueWait:         cfg.OtherQueueWait.String(),
		OverloadRetry:          &overloadRetry,
		OverloadPause:          cfg.OverloadPause.String(),
		QuotaProbeLimit:        &quotaProbeLimit,
		ModelFallbacks:         &modelFallbacks,
		ModelFallbackScope:     cfg.ModelFallbackScope,
		ProxyPool:              proxyPoolToAPI(cfg.ProxyPool),
		ProxyPoolFixed:         &proxyPoolFixed,
		MediaOutput:            media.Output,
		MediaBaseURL:           &media.BaseURL,
		MediaRetention:         config.FormatMediaRetention(media.Retention),
		MediaMaxSize:           config.FormatMediaSize(media.MaxBytes),
		InvalidConfig:          invalidConfigDTO(cfg.Invalid),
		// 坏 IP 自动换的上限（读取时总是返回）
		ProxyPoolFixedAutoReplace: &proxyPoolFixedAutoReplace,
		// 抗截断（读取时总是返回）
		AntiTruncationEnabled:          &cfg.AntiTruncationEnabled,
		AntiTruncationMaxRounds:        &antiTruncationMaxRounds,
		AntiTruncationNonstreamFailure: &antiTruncationFailure,
		AntiTruncationBlockRetries:     &antiTruncationBlockRetries,
		AntiTruncationBlockSwitch:      &cfg.AntiTruncationBlockSwitch,
		AntiTruncationTailCheck:        &antiTruncationTailCheck,
		FullOutputWrap:                 &cfg.FullOutputWrap,
		// 自动打开内置工具（读取时总是返回）
		AutoBuiltinTools: &autoBuiltinTools,
		// 试用档（与默认值不同时才返回）
		TrialPlanMode:        trialPlanMode,
		TrialPlanRecheckDays: trialPlanRecheckDays,
	}
}

// invalidConfigDTO 返回取值无效、已按默认值生效的配置项（凭据键在加载时就没有记录原值）
func invalidConfigDTO(items []config.InvalidValue) []api.InvalidConfigValue {
	if len(items) == 0 {
		return nil
	}
	result := make([]api.InvalidConfigValue, 0, len(items))
	for _, item := range items {
		result = append(result, api.InvalidConfigValue{
			Key: item.Key, Value: item.Value, Reason: item.Reason, Environment: item.Environment,
		})
	}
	return result
}

// mediaSettingsFromInput 合并页面提交的媒体设置：没有提交的字段沿用 current；输出方式不区分大小写，服务地址去掉首尾空白与末尾的 /
func mediaSettingsFromInput(current config.MediaSettings, value api.RuntimeConfig) (config.MediaSettings, error) {
	media := current
	if output := strings.TrimSpace(value.MediaOutput); output != "" {
		media.Output = strings.ToLower(output)
	}
	if value.MediaBaseURL != nil {
		media.BaseURL = *value.MediaBaseURL
	}
	if retention := strings.TrimSpace(value.MediaRetention); retention != "" {
		parsed, err := config.ParseMediaRetention(retention)
		if err != nil {
			return config.MediaSettings{}, err
		}
		media.Retention = parsed
	}
	if size := strings.TrimSpace(value.MediaMaxSize); size != "" {
		parsed, err := config.ParseMediaSize(size)
		if err != nil {
			return config.MediaSettings{}, err
		}
		media.MaxBytes = parsed
	}
	media = media.Normalized()
	return media, media.Validate()
}

var _ api.AdminService = (*runtimeAdmin)(nil)
