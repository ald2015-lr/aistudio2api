package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// AdminService 定义管理端需要的权威状态能力
type AdminService interface {
	Status(context.Context) (AdminStatus, error)
	Models(context.Context) ([]aistudio.Model, error)
	Accounts(context.Context) ([]AdminAccount, error)
	CreateAccount(context.Context, AccountCreateInput) (AdminAccount, error)
	ChromeImportProfiles(context.Context) ([]ChromeImportProfile, error)
	ImportChromeAccounts(context.Context, ChromeImportInput) (ChromeImportResult, error)
	UpdateAccount(context.Context, string, AccountInput) (AdminAccount, error)
	DeleteAccount(context.Context, string) error
	LoginAccount(context.Context, string) (AdminAccount, error)
	VerifyAccount(context.Context, string) (AdminAccount, error)
	StartService(context.Context) (AdminStatus, error)
	StopService(context.Context) (AdminStatus, error)
	ClearLogs(context.Context) error
	RuntimeConfig(context.Context) (RuntimeConfig, error)
	UpdateRuntimeConfig(context.Context, RuntimeConfig) (RuntimeConfig, error)
	Cooldowns(context.Context) ([]AdminCooldown, error)
	PermissionDenied(context.Context) ([]AdminPermissionDenied, error)
	ClearPermissionDenied(context.Context, PermissionDeniedClearInput) (PermissionDeniedClearResult, error)
	Requests(context.Context) ([]AdminRequest, error)
	CancelRequest(context.Context, string) error
	Events(context.Context) (<-chan AdminEvent, error)
	RecordAccessStart(AccessLog)
	RecordAccessLog(AccessLog)
}

// AdminStatus 表示管理端运行状态
type AdminStatus struct {
	State          string             `json:"state"`
	Running        bool               `json:"running"`
	Ready          bool               `json:"ready"`
	Version        string             `json:"version"`
	ActiveRequests int                `json:"active_requests"`
	Accounts       AdminAccountCounts `json:"accounts"`
	Workers        AdminWorkerCounts  `json:"workers"`
	// UltraAccounts 为 Ultra 号池成员（权益为 Ultra 的账户，PRO_POOL=false、ULTRA_INCLUDE_PRO=true 时也含权益为 Pro 的账户）的状态计数，
	// Accounts 包含全部账户
	UltraAccounts AdminAccountCounts `json:"ultra_accounts"`
	// UltraWorkers 为 Ultra 分区的 Worker 计数；Workers 的计数与上限只含普通分区（WarmIDs、StartingIDs 包含全部分区）
	UltraWorkers AdminWorkerPartition `json:"ultra_workers"`
	// ProAccounts 为 Pro 号池成员（PRO_POOL=true 时权益为 Pro 的账户）的状态计数，PRO_POOL=false 时各项为 0
	ProAccounts AdminAccountCounts `json:"pro_accounts"`
	// ProWorkers 为 Pro 分区的 Worker 计数，PRO_POOL=false 时分区为空
	ProWorkers AdminWorkerPartition `json:"pro_workers"`
	// ProPoolNotice 为 PRO_POOL 默认开启的升级提示（见 AdminProPoolNotice）：.env 与进程环境变量都没有写 PRO_POOL、开关为默认开启
	// 且有 Pro 号池账户时才有
	ProPoolNotice *AdminProPoolNotice `json:"pro_pool_notice,omitempty"`
	// PrimarySupply 为每个主用模型的可用供给：普通主用模型（PRIMARY_MODELS）统计普通分区，Ultra 主用模型（ULTRA_PRIMARY_MODELS）
	// 统计 Ultra 分区（Pool 为 ultra），keepWarm 约每 30 秒统计一次并缓存；没有主用模型或服务还没统计过时为空
	PrimarySupply []AdminPrimarySupply `json:"primary_supply,omitempty"`
	// Egress 为出口（账号代理、IP 池端口或会话规范化后的值，空为直连）的限流判定与限速：出口不超过 16 个时全部列出（含正常的，
	// 诊断要看门槛附近的计数），否则只列出判定成立（limited）或已撤销（rejected）的，正常的只计入 EgressSummary
	// （IP 池开启后出口多达几百个：静态每个端口、动态每个会话一个）。服务未运行、没有出口或出口多且全部正常时为空
	Egress []AdminEgress `json:"egress,omitempty"`
	// EgressSummary 为全部出口的汇总计数；服务运行时总有（没有出口时各项为 0），服务未运行时为空
	EgressSummary *AdminEgressSummary `json:"egress_summary,omitempty"`
	// CatalogSync 为模型目录缓存与后台同步的状态；服务未运行时为空
	CatalogSync *AdminCatalogSync `json:"catalog_sync,omitempty"`
	// AuthRecheck 为登录复核（疑似登录失效的复核与需要登录账户的定期复核）的状态；服务未运行时为空
	AuthRecheck *AdminAuthRecheck `json:"auth_recheck,omitempty"`
	// AuthRecords 为需要登录记录（重启后仍需要重新登录、停放的疑似）与后台浏览器复核的状态（见 AdminAuthRecords）；没有记录、
	// 最近一小时也没有复核结论时省略
	AuthRecords *AdminAuthRecords `json:"auth_records,omitempty"`
	// BadAccounts 为现在标为坏号（连续裸限流、期间没有成功）、移出预热、扩容与替补候选的账号数
	BadAccounts int `json:"bad_accounts,omitempty"`
	// ProxyPool 为 IP 池的实时状态（见 AdminProxyPool）：关闭且没有浏览器在用旧出口时省略
	ProxyPool *AdminProxyPool `json:"proxy_pool,omitempty"`
	// BuildChannel 为 Build 通道生成的暂停状态（官网停用经 Build 代理的生成时，见 AdminBuildChannel）：服务运行且启用了 Build 通道时才有
	BuildChannel *AdminBuildChannel `json:"build_channel,omitempty"`
	// Drive 为启用账户的 Google Drive 授权状态计数（见 AdminDriveCounts）：生成服务不报告时省略
	Drive *AdminDriveCounts `json:"drive,omitempty"`
	// Balanced 为平均调用（ROUTING_STRATEGY=balanced）的概况（见 AdminBalanced）：开启且服务运行时才有
	Balanced *AdminBalanced `json:"balanced,omitempty"`
	// ExtraPool 为补充池（EXTRA_POOL，见 AdminExtraPool）；EXTRA_POOL=false 且没有补充池 Worker 时为空（不输出）
	ExtraPool *AdminExtraPool `json:"extra_pool,omitempty"`
	// ModelOverload 为模型过载快速失败与刹车的状态（见 AdminModelOverload）：OVERLOAD_RETRY 与 OVERLOAD_PAUSE 都为 0（功能关闭）或服务未运行时省略
	ModelOverload *AdminModelOverload `json:"model_overload,omitempty"`
	// QuotaProbe 为额度试探（QUOTA_PROBE_LIMIT）在学习期或暂停中的“请求号池 × 模型”（见 AdminQuotaProbe）：功能关闭、服务未运行或
	// 没有这样的键时省略
	QuotaProbe *AdminQuotaProbe `json:"quota_probe,omitempty"`
	// TrialPlan 为试用档（订阅不含此模型）的计数（见 AdminTrialPlan）：没有账户有试用档记录时省略（与加入它之前的返回相同）
	TrialPlan *AdminTrialPlan `json:"trial_plan,omitempty"`
	// Transition 为生成服务正在进行的启动或停止步骤，没有时省略。
	// 启动：prepare_catalog 准备模型目录，wait_catalog 等待首个账户读取模型目录（没有目录缓存时），start_prewarm 开始后台预热 WAA Worker
	// （首轮预热不等结果，服务随即进入运行，预热进度见 Workers.Prewarm）；
	// 停止：cancel_requests 停止在途请求，wait_catalog_stop 等待模型目录同步停止，close_workers 关闭 WAA Worker，
	// flush_writes 写出暂存的认证 Cookie、推迟的模型资格时间与坏号记忆等记录（启动失败的清理同样经过后三步）
	Transition string `json:"transition,omitempty"`
	// TransitionSince 为进入当前步骤的时刻，没有步骤时省略
	TransitionSince *time.Time `json:"transition_since,omitempty"`
	// Time 为生成这份状态的服务端时刻，管理页以它换算各步骤的已用时间（不受浏览器时钟偏差影响）；推送去重时不比较它
	Time time.Time `json:"time"`
}

// AdminBalanced 表示平均调用的概况：QuotaDay 为当前太平洋时间额度日（每日限额在太平洋时间零点恢复，北京时间 15 点或 16 点），
// Gap 为轮换门槛（驻留号比接替它的备用号多发这么多次才换下），Normal、Ultra 为两个分区的今日发送数分布，
// Rotations1h、RotationsToday 为最近 1 小时与本额度日完成（旧号已关闭）的轮换次数，还在进行、取消或失败的不计。
// keepWarm 每 30 秒统计一次，状态接口只读缓存。
// 发送数为本进程真正发往上游的生成请求数（每次发送都计，含换号重试、续写的每一轮与重新生成），与用量页按服务器本地日、
// 每个请求一行的账本口径不同
type AdminBalanced struct {
	QuotaDay string                 `json:"quota_day"`
	Gap      int                    `json:"gap"`
	Normal   AdminBalancedPartition `json:"normal"`
	Ultra    AdminBalancedPartition `json:"ultra"`
	// Pro 为 Pro 分区的今日发送数分布：只在 Pro 号池有可调度账号时有（PRO_POOL=false 时省略）
	Pro            *AdminBalancedPartition `json:"pro,omitempty"`
	Rotations1h    int                     `json:"rotations_1h"`
	RotationsToday int                     `json:"rotations_today"`
}

// AdminExtraPool 为补充池（额外浏览器号池）的概况。Mode 为 share（与主号池一起分担）或 overflow（主号池不够时才补）；
// Members 为最近一次对账（约每 5 秒）按进入口径的成员数（含已有 Worker 的），Free（含 Plus 与权益尚未识别的）、Pro、Ultra 为其中各权益的个数，
// ColdMembers 为其中没有 Worker、也不在启动中的；Lendable 为补充池 Worker 中仍是成员、可以借出的个数，Returning 为已不是成员、
// 等待归还或释放的个数；Borrows 为本进程借出次数。Workers 为补充池 Worker 的计数（Target 为常驻数与成员数取小），
// Dead、Draining、Retiring 恒为 0（补充池 Worker 不登记淘汰、不排空）
type AdminExtraPool struct {
	Enabled      bool                 `json:"enabled"`
	Mode         string               `json:"mode"`
	DefaultPaid  bool                 `json:"default_paid"`
	IncludeUltra bool                 `json:"include_ultra"`
	Members      int                  `json:"members"`
	Free         int                  `json:"free"`
	Pro          int                  `json:"pro"`
	Ultra        int                  `json:"ultra"`
	ColdMembers  int                  `json:"cold_members"`
	Lendable     int                  `json:"lendable"`
	Returning    int                  `json:"returning"`
	Borrows      int64                `json:"borrows"`
	Workers      AdminWorkerPartition `json:"workers"`
}

// AdminProPoolNotice 为 PRO_POOL 默认开启的升级提示：升级前 Pro 账户留在默认地址（或经 ULTRA_INCLUDE_PRO 并入 /ultra），
// 默认开启后它们只服务 /pro，Pro 分区只有 PRO_WARM_WORKER_LIMIT、PRO_MAX_ACTIVE_WORKERS 的默认值。ProAccounts 为 Pro 号池账户数，
// ProAvailable、NormalAvailable、UltraAvailable 为 Pro、普通与 Ultra 号池里可预热（启用、就绪或忙碌、有初始化模型）的账户数。
// Source 为升级前 Pro 账户所在、建议从中分出 Pro 容量的分区：ULTRA_INCLUDE_PRO 写为 true 时为 "ultra"（那时 Pro 账户在 Ultra 分区，
// 用 ULTRA_* 的容量，普通分区只服务 Free 与 Plus），否则为 "normal"。建议值按 Pro 可用账户占它与来源分区可用账户之和的比例分
// 来源分区的常驻与峰值数：Pro 的建议值为分到的份额，不少于默认值；来源分区的建议值为原值减去分到的份额（不是减去 Pro 的建议值：
// 份额小于默认值时 Pro 按默认值，浏览器总数多出差额），不少于该分区的默认值（当前值更小时为当前值），普通分区常驻另不少于
// WARM_STARTUP_CONCURRENCY（照建议保存能通过校验），峰值不少于常驻数；另一个分区的建议值与当前值相同。
// 写了 PRO_POOL（true 或 false）后不再提示
type AdminProPoolNotice struct {
	ProAccounts                    int    `json:"pro_accounts"`
	Source                         string `json:"source"`
	ProAvailable                   int    `json:"pro_available"`
	NormalAvailable                int    `json:"normal_available"`
	UltraAvailable                 int    `json:"ultra_available"`
	WarmWorkerLimit                int    `json:"warm_worker_limit"`
	MaxActiveWorkers               int    `json:"max_active_workers"`
	UltraWarmWorkerLimit           int    `json:"ultra_warm_worker_limit"`
	UltraMaxActiveWorkers          int    `json:"ultra_max_active_workers"`
	ProWarmWorkerLimit             int    `json:"pro_warm_worker_limit"`
	ProMaxActiveWorkers            int    `json:"pro_max_active_workers"`
	SuggestedProWarmWorkerLimit    int    `json:"suggested_pro_warm_worker_limit"`
	SuggestedProMaxActiveWorkers   int    `json:"suggested_pro_max_active_workers"`
	SuggestedWarmWorkerLimit       int    `json:"suggested_warm_worker_limit"`
	SuggestedMaxActiveWorkers      int    `json:"suggested_max_active_workers"`
	SuggestedUltraWarmWorkerLimit  int    `json:"suggested_ultra_warm_worker_limit"`
	SuggestedUltraMaxActiveWorkers int    `json:"suggested_ultra_max_active_workers"`
}

// AdminBalancedPartition 表示一个分区的平均调用概况：Accounts 为可调度账号数（号池内启用、且不是不可调度的：需要验证账号的整户暂停、
// 需要登录等不算），Used 为其中今天发送过的账号数，Min、Median、P90、Max 为它们今日发送数的最少、中位、p90 与最多；
// Rotating 为进行中的轮换数，PausedReason 为轮换暂停的原因（没有暂停时省略）
type AdminBalancedPartition struct {
	Accounts     int    `json:"accounts"`
	Used         int    `json:"used"`
	Min          int    `json:"min"`
	Median       int    `json:"median"`
	P90          int    `json:"p90"`
	Max          int    `json:"max"`
	Rotating     int    `json:"rotating"`
	PausedReason string `json:"paused_reason,omitempty"`
}

// AdminDriveCounts 表示启用账户的 Google Drive 授权状态：Available 为换到过 Drive token、或经本服务登录时完成了 Drive 授权的账户，
// Unavailable 为 GenerateAccessToken 返回 401 / Code 16（没有 Drive 授权，多半是只导入 Cookie 的账户）的账户，StorageFull 为有 Drive
// 授权、但 Drive 上传返回 403 storageQuotaExceeded（存储空间已满）的账户，Unknown 为还没试过、认证代际变了或记录过期的账户。
// gemini-omni 的视频输入（及不能内联的图片）只交给可用或未知的账户；空间已满的账户与不可用的一样附件直接内联。可用、不可用、空间已满
// 各记 24 小时，写在 runtime/model-catalogs/drive-accounts.json，服务重启后沿用（认证文件换成另一个登录时作废）。
// StorageFull 为 0 时省略（旧版前端不认这一项）
type AdminDriveCounts struct {
	Available   int `json:"available"`
	Unavailable int `json:"unavailable"`
	StorageFull int `json:"storage_full,omitempty"`
	Unknown     int `json:"unknown"`
}

// AdminBuildChannel 表示 Build 通道生成的暂停状态：Build 代理调用返回 PROXY_GENERATION_DISABLED（官网停用了经 Build 代理的生成）时
// 先按账号暂停，短时间内 3 个不同账号都遇到即全局暂停（所有账号都不再走 Build，生成改走 Playground），之后定期放行一个真实请求试探，
// 试探成功即解除。Paused 为全局暂停，Since 为开始时间，NextProbe 为下次试探时间（两者只在全局暂停时输出），Probing 为试探进行中，
// PausedAccounts 为按账号暂停中的账号数（到期等待试探的不算），AwaitingProbe 为按账号暂停已到期、等它在 Build 上的下一次结果
// （试探）的账号数（没有时省略）；全局暂停时所有账号都不走 Build、各账号也不单独试探，PausedAccounts 为遇到过的全部账号数
// （含各自暂停已到期的），AwaitingProbe 为 0。进程内状态，服务重启后从头判定
type AdminBuildChannel struct {
	Paused         bool      `json:"paused"`
	Since          time.Time `json:"since,omitzero"`
	NextProbe      time.Time `json:"next_probe,omitzero"`
	Probing        bool      `json:"probing,omitempty"`
	PausedAccounts int       `json:"paused_accounts"`
	AwaitingProbe  int       `json:"awaiting_probe,omitempty"`
}

// AdminModelOverload 表示模型过载（上游 503、协议错误码 14）快速失败与刹车的状态：Retry、Pause 为生效的 OVERLOAD_RETRY 与
// OVERLOAD_PAUSE（时长文本），MaxPause 为试探失败翻倍到最高级别时的暂停（OVERLOAD_PAUSE=0 时省略）；Keys 为刹车中（暂停或试探中）
// 与只收紧时过载中的“分区 × 模型”，按开始时刻排，最多 20 个；Hour 为最近一小时的计数。只放状态变化时才改变的字段（剩余时间由页面按
// Until 与服务端时钟换算），集中推送按内容去重，没有变化时不重发
type AdminModelOverload struct {
	Retry    int                     `json:"retry"`
	Pause    string                  `json:"pause"`
	MaxPause string                  `json:"max_pause,omitempty"`
	Keys     []AdminModelOverloadKey `json:"keys,omitempty"`
	Hour     AdminModelOverloadHour  `json:"hour"`
}

// AdminModelOverloadKey 表示一个“分区 × 模型”的刹车或收紧状态：Partition 为分区（normal、ultra、pro，即租约账号的家分区，补充池借来的
// 账号记在它自己的分区）；State 为 paused（暂停中，Until 为恢复时刻，含已到期等下一个请求试探）、probing（试探中，Until 为这一段暂停
// 的到期时刻）或 hot（OVERLOAD_PAUSE=0 时过载比例高、只收紧换号，没有 Until 与级别）；Since 为这一段开始的时刻；Level 为级别
// （暂停为 OVERLOAD_PAUSE×2^级别，最高 3 级）；Rejected 为这一段被刹车挡下、没有发往上游的这个模型的请求数（含按 MODEL_FALLBACKS
// 改用过来的目标模型请求），Probes 为试探次数。只收紧的键闲置 10 分钟（没有过载或成功的尝试）即退出、不再列出
type AdminModelOverloadKey struct {
	Partition string    `json:"partition"`
	Model     string    `json:"model"`
	State     string    `json:"state"`
	Since     time.Time `json:"since"`
	Until     time.Time `json:"until,omitzero"`
	Level     int       `json:"level"`
	Rejected  int       `json:"rejected"`
	Probes    int       `json:"probes"`
}

// AdminModelOverloadHour 为最近一小时的计数：Trips 为成立次数（进入暂停或收紧，试探失败延长不算），Rejected 为以刹车拒绝（没有发往上游）
// 结束的请求数（与账本 overload_paused 同口径），FastFailed 为以过载快速失败、Exhausted 为以换号用尽仍过载结束的请求数。三项都按请求最终的
// 结束计：改用其他模型时目标模型以过载结束（被刹车挡下、快速失败或换号用尽）的不算，那个请求按源模型的错误结束
type AdminModelOverloadHour struct {
	Trips      int `json:"trips"`
	Rejected   int `json:"rejected"`
	FastFailed int `json:"fast_failed"`
	Exhausted  int `json:"exhausted"`
}

// AdminQuotaProbe 为额度试探（QUOTA_PROBE_LIMIT）在学习期或暂停中的“请求号池 × 模型”：Limit 为生效的上限；Keys 按进入学习期的时刻、
// 请求范围、模型排，最多 20 个。功能关闭、服务未运行或没有这样的键时整个省略。只放状态变化时才改变的字段（剩余时间由页面按 Until 与
// 服务端时钟换算），集中推送按内容去重
type AdminQuotaProbe struct {
	Limit int                  `json:"limit"`
	Keys  []AdminQuotaProbeKey `json:"keys"`
}

// AdminQuotaProbeKey 为一个“请求号池 × 模型”：Pool 为 normal（默认地址）、pro 或 ultra，按请求入口，与用量账本的 pool 同口径；
// Scope 为请求范围：normal、normal_ultra、all（默认地址按 ULTRA_EXCLUSIVE、PRO_POOL）、pro、ultra。热更新这两项后旧范围的键在退出前
// （最长学习期 10 分钟，或暂停加 10 分钟空闲）与新范围的键可能同时列出，pool 相同、scope 不同。State 为 learning（学习期）、paused
// （暂停中，含已到期、等下一个请求试探）或 probing（试探中）；Since 为进入学习期的时刻，Until 为学习期结束或暂停到期；Level 为暂停级别，
// Streak 为冷启动的账号连续每日额度用完的次数，Inflight 为在途的试探；Blocked 为本段（进入学习期以来）被挡下冷启动的选号数，每次选号最多一次
type AdminQuotaProbeKey struct {
	Pool     string    `json:"pool"`
	Scope    string    `json:"scope"`
	Model    string    `json:"model"`
	State    string    `json:"state"`
	Since    time.Time `json:"since"`
	Until    time.Time `json:"until,omitzero"`
	Level    int       `json:"level"`
	Streak   int       `json:"streak"`
	Inflight int       `json:"inflight"`
	Blocked  int       `json:"blocked"`
}

// AdminAuthRecheck 表示登录复核：上游 401 先记疑似登录失效、写短冷却并用磁盘 Cookie 复核，仍是 401 才标需要登录；
// 需要登录的账户每 15 分钟一轮低速复核，复核通过即恢复
type AdminAuthRecheck struct {
	Suspects int `json:"suspects"` // 疑似登录失效、等待复核的账户
	Queued   int `json:"queued"`   // 本轮还没复核的需要登录账户
	Running  int `json:"running"`
	// 以下为最近一小时的计数：Cleared 为疑似失效复核通过（排除），Confirmed 为疑似失效复核仍是 401（标需要登录），
	// Recovered 为需要登录账户复核通过（恢复就绪），StillInvalid 为仍是 401，Skipped 为账户忙、出口限流或复核出错跳过
	Cleared1h      int       `json:"cleared_1h"`
	Confirmed1h    int       `json:"confirmed_1h"`
	Recovered1h    int       `json:"recovered_1h"`
	StillInvalid1h int       `json:"still_invalid_1h"`
	Skipped1h      int       `json:"skipped_1h"`
	NextRound      time.Time `json:"next_round,omitempty"`
	PauseReason    string    `json:"pause_reason,omitempty"` // 出口限流
}

// AdminPrimarySupply 表示一个主用模型在它所在分区的可用供给：Pool 为 ultra 时是 Ultra/Pro 主用模型、统计 Ultra 分区，为 pro 时是
// Ultra/Pro 主用模型在 Pro 分区的供给（只在 PRO_POOL=true 时有，跳过权益规则不让 Pro 用的模型），为空时是普通主用模型、统计普通分区。Warm 为能服务它的驻留 Worker（对它没有冷却、不在排空中），Standby 为能服务它的空闲备用账号（没有驻留 Worker、
// 不在启动中、对它没有冷却），最多统计 1000 个，达到上限时 StandbyCapped 为真。
// Standby 为 0 表示没有还能服务该模型的空闲账号（多半是当天额度已用完，太平洋时间零点重置）
type AdminPrimarySupply struct {
	Model   string `json:"model"`
	Pool    string `json:"pool,omitempty"`
	Warm    int    `json:"warm"`
	Standby int    `json:"standby"`
	// Cooling 为对它冷却中的驻留 Worker：不在排空中、是该模型的候选、但所有支持的启用通道都在冷却（含剩余不到 2 分钟的短冷却，
	// 与调度分类口径一致），既不计入 Warm 也不计入 Standby；驻留 Worker 大多在这里时，主用模型的请求只能等冷却到期或换上新号
	Cooling       int  `json:"cooling"`
	StandbyCapped bool `json:"standby_capped,omitempty"`
}

// AdminEgressSummary 为出口汇总：Total 为有账户、有活动或有判定记录的出口数，其余为按判定状态的分项（出口多于 16 个时 Normal 不在 Egress 里列出）
type AdminEgressSummary struct {
	Total    int `json:"total"`
	Normal   int `json:"normal"`
	Limited  int `json:"limited"`
	Rejected int `json:"rejected"`
}

// AdminEgress 表示一个出口的限流判定与限速
type AdminEgress struct {
	ID             string            `json:"id"` // 出口编号（管理动作用），不含代理原文
	Label          string            `json:"label"`
	Mode           string            `json:"mode"`    // normal | limited | rejected
	Limiter        string            `json:"limiter"` // off | active | suspended
	Since          time.Time         `json:"since,omitempty"`
	Accounts       int               `json:"accounts"`
	Lanes          []AdminEgressLane `json:"lanes"`
	Success1m      int               `json:"success_1m"`
	Bare1m         int               `json:"bare_429_1m"`
	Other1m        int               `json:"other_1m"`
	Ratio2m        float64           `json:"ratio_2m"`              // 裸 429 占 2 分钟内尝试结果的比例（0–1，不含已降级账号）
	RatioEntry     float64           `json:"ratio_entry,omitempty"` // 判定成立时的比例
	FreshRejects2m int               `json:"fresh_rejects_2m"`
	Queued         int               `json:"queued"`              // 正在按“出口限速”排队的请求
	LocalRejects1m int               `json:"local_429_1m"`        // 本地返回的 429：出口限速排队超限与出口限流换号上限
	Retried        int               `json:"retried,omitempty"`   // 本次判定期间裸 429 后再被尝试的账号数
	Recovered      int               `json:"recovered,omitempty"` // 其中后来成功的
	Demoted        int               `json:"demoted,omitempty"`   // 按账号证据降级的账号数
	Relaxed        int               `json:"relaxed,omitempty"`   // 判定成立时撤回的逐级冷却账号数
	RetryAt        time.Time         `json:"retry_at,omitempty"`
	RejectedUntil  time.Time         `json:"rejected_until,omitempty"`
	RejectedBy     string            `json:"rejected_by,omitempty"` // 安全阀 | 管理操作
}

// AdminEgressLane 表示出口内一个分区通道的令牌桶与冷启动配额
type AdminEgressLane struct {
	Lane             string `json:"lane"` // normal | ultra
	Accounts         int    `json:"accounts"`
	LimitRPM         int    `json:"limit_rpm"` // 0 为不限
	Burst            int    `json:"burst,omitempty"`
	Sent1m           int    `json:"sent_1m"`
	PrimarySent1m    int    `json:"primary_sent_1m"`
	OtherSent1m      int    `json:"other_sent_1m"`
	Pending          int    `json:"pending"`
	ColdStarting     int    `json:"cold_starting"`      // 闸门放行、正在启动的冷启动
	ColdStarted1m    int    `json:"cold_started_1m"`    // 最近一分钟闸门放行的冷启动
	RefillDeferred1m int    `json:"refill_deferred_1m"` // 最近一分钟因补位并发已满被推迟的补位
}

// AdminCatalogSync 表示模型目录缓存与后台同步
type AdminCatalogSync struct {
	Cached        int       `json:"cached"`        // 有目录的账户（含来自磁盘的）
	FromDisk      int       `json:"from_disk"`     // 本代运行时启动时从磁盘恢复的账户
	Missing       int       `json:"missing"`       // 启用、就绪却没有目录的账户
	Expired       int       `json:"expired"`       // 目录超过有效期、等待刷新的账户
	AuthSuspects  int       `json:"auth_suspects"` // 停放的疑似账户数（沿用原字段名：重启前判定需要登录、冷启动与选号排最后）
	Queued        int       `json:"queued"`
	Running       int       `json:"running"`
	PausedUntil   time.Time `json:"paused_until,omitempty"`
	PauseReason   string    `json:"pause_reason,omitempty"` // 上游 429 | 出口连不通（全局暂停，原因为设下这次暂停的那次失败）| 出口限流
	Synced1h      int       `json:"synced_1h"`
	Failed1h      int       `json:"failed_1h"`
	RateLimited1h int       `json:"rate_limited_1h"` // 上游 429（含协议错误码 8）触发全局暂停的次数
	Unreachable1h int       `json:"unreachable_1h"`  // 连不上出口（拨号或代理握手失败）触发全局暂停的次数；旧版本计在 rate_limited_1h
	SkippedBusy1h int       `json:"skipped_busy_1h"` // 账户有进行中的请求、推后刷新的次数
}

// AdminWorkerPartition 表示一个 Worker 分区（Ultra 分区）的实时数量与上限
type AdminWorkerPartition struct {
	// Warm 为已就绪的 Worker，Starting 为正在启动的，Occupied 为占用的槽位（含正在关闭的，排空中的按已让出计），
	// Dead 为 Warm 中账号长时间冷却、等待淘汰的死槽位（单个模型需要验证账号的冷却不算：账号其他模型照常调度）；Draining 为其中排空中的 Worker（不再接不固定账户的新请求，
	// 进行中的请求结束后关闭，替补已先启动），Retiring 为待淘汰登记数
	Warm     int `json:"warm"`
	Starting int `json:"starting"`
	Occupied int `json:"occupied"`
	Dead     int `json:"dead"`
	Draining int `json:"draining"`
	Retiring int `json:"retiring"`
	// Unschedulable 为驻留 Worker 中账号已不能服务任何模型的（需要登录、已停用、不可用、组织停用、需要验证账号的整户暂停中、没有可初始化模型），等待释放；
	// 单个模型需要验证账号的暂停不算（账号其他模型照常调度，Worker 不释放）
	Unschedulable int `json:"unschedulable"`
	// Target 为预热目标（常驻数与分区内可预热账户数取小），WarmLimit 与 Max 为分区的常驻数与峰值数设置
	Target    int `json:"target"`
	WarmLimit int `json:"warm_limit"`
	Max       int `json:"max"`
}

// AdminPrewarmState 表示预热循环的实时状态
type AdminPrewarmState struct {
	Active         bool   `json:"active"`
	Inflight       int    `json:"inflight"`
	Launched       int    `json:"launched"`
	RoundSeconds   int64  `json:"round_seconds"`
	LoopAgeSeconds int64  `json:"loop_age_seconds"`
	Reason         string `json:"reason,omitempty"`
	// FirstWarmPending 为首轮预热还没出结果的 Worker 分区（normal、ultra、pro）：这些分区没有已就绪的 Worker 时，
	// 不固定账户的请求等首轮预热的第一个 Worker、不另起冷启动；都已出结果时省略
	FirstWarmPending []string `json:"first_warm_pending,omitempty"`
}

// AdminWorkerCounts 表示 WAA Worker 的实时数量与对应账户：数量与上限只含普通分区（Ultra 分区见 AdminWorkerPartition），
// WarmIDs、StartingIDs 包含两个分区；预热循环两个分区共用
type AdminWorkerCounts struct {
	Warm     int `json:"warm"`
	Starting int `json:"starting"`
	Target   int `json:"target"`
	Max      int `json:"max"`
	Occupied int `json:"occupied"`
	// Dead 为 Warm 中账号长时间冷却（如每日限额）、占着名额却服务不了请求、等待淘汰的死槽位（单个模型需要验证账号的冷却不算）；
	// Draining 为其中排空中的 Worker（不再接不固定账户的新请求，进行中的请求结束后关闭，替补已先启动），Retiring 为待淘汰登记数
	Dead        int               `json:"dead"`
	Draining    int               `json:"draining"`
	Retiring    int               `json:"retiring"`
	Prewarm     AdminPrewarmState `json:"prewarm"`
	WarmIDs     []string          `json:"warm_ids,omitempty"`
	StartingIDs []string          `json:"starting_ids,omitempty"`
	// Unschedulable 为驻留 Worker 中账号已不能服务任何模型的（需要登录、已停用、不可用、组织停用、需要验证账号的整户暂停中、没有可初始化模型），等待释放；
	// 单个模型需要验证账号的暂停不算（账号其他模型照常调度，Worker 不释放）
	Unschedulable int `json:"unschedulable"`
	// ExtraIDs 为 WarmIDs、StartingIDs 中计入补充池的账户（带补充池标记，见 AdminExtraPool）；没有时省略
	ExtraIDs []string `json:"extra_ids,omitempty"`
}

// AdminLog 表示管理页面展示的一条运行日志
type AdminLog struct {
	Time    time.Time   `json:"time"`
	Level   string      `json:"level"`
	Source  string      `json:"source"`
	Message string      `json:"message"`
	Event   string      `json:"event"`
	Request *RequestLog `json:"request,omitempty"`
}

// RequestLog 保存可关联的请求状态、用量与诊断字段
type RequestLog struct {
	ID           string           `json:"id"`
	State        string           `json:"state"`
	Model        string           `json:"model,omitempty"`
	Method       string           `json:"method,omitempty"`
	Path         string           `json:"path,omitempty"`
	Pool         string           `json:"pool,omitempty"`
	Status       int              `json:"status,omitempty"`
	DurationMS   float64          `json:"duration_ms,omitempty"`
	Usage        *RequestLogUsage `json:"usage,omitempty"`
	ToolCalls    int              `json:"tool_calls,omitempty"`
	FinishReason string           `json:"finish_reason,omitempty"`
	ReplyHash    string           `json:"reply_hash,omitempty"`
	// ServedModel 为上游标明的实际服务模型，只在与请求的模型系列不同时出现
	ServedModel string `json:"served_model,omitempty"`
	// FallbackFrom 为额度用完改用其他模型（MODEL_FALLBACKS）前的模型，Model 为改用后实际使用的模型；没有改用时不出现
	FallbackFrom string `json:"fallback_from,omitempty"`
	// Extra 为请求由补充池服务（EXTRA_POOL：最后一次尝试的租约借自补充池）；其余请求不出现
	Extra bool `json:"extra,omitempty"`
	// RequestedModel 只在 request.finished 里、客户端请求的模型名与最终的 Model 不同时出现（请求了目录别名、经 MODEL_FALLBACKS 改用等），
	// 与同一请求 request.started 的 model 含义相同
	RequestedModel string `json:"requested_model,omitempty"`
	// Downgrade 为降级判定的依据（只有被拦截的模型才有）
	Downgrade       *aistudio.DowngradeDecision `json:"downgrade,omitempty"`
	Error           string                      `json:"error,omitempty"`
	InputMessages   int                         `json:"input_messages,omitempty"`
	InputTextChars  int                         `json:"input_text_chars,omitempty"`
	InputMedia      int                         `json:"input_media,omitempty"`
	InputMediaBytes int64                       `json:"input_media_bytes,omitempty"`
	InputFiles      int                         `json:"input_files,omitempty"`
	Parameters      map[string]string           `json:"parameters,omitempty"`
	FirstEventMS    float64                     `json:"first_event_ms,omitempty"`
	// QueueMS 为进入服务到取得最终执行账户的时间，ProofMS 为等待并生成 WAA proof 的累计时间
	QueueMS       float64 `json:"queue_ms,omitempty"`
	ProofMS       float64 `json:"proof_ms,omitempty"`
	UpstreamBytes int64   `json:"upstream_bytes,omitempty"`
	Channel       string  `json:"channel,omitempty"`
	// Disconnect 为请求取消（499、cancelled）时的现场，其余请求没有
	Disconnect *RequestDisconnect `json:"disconnect,omitempty"`
	// 以下为抗截断观测（见 docs/anti-truncation.md 3.17），只在生成请求的 request.finished 里出现，零值一律不写：Rounds 为合并进回复的
	// 上游生成轮数（只在大于 1 时写）；Recovery 为续写与救援的结果与触发码；Tail 为最终可见正文的结尾形态（v1 口径：fence、tag、end、open），
	// TailKind 为新口径的结尾形态（接上客户端预填充，open 细分 19 类，取值见 internal/replytail）；Stream 为客户端要求流式；Delivered 为已向
	// 客户端交出过正文、思考或调用；RequestFlags 为请求形态标志；Interrupts 为中断记录。都不含正文
	Rounds       int    `json:"rounds,omitempty"`
	Recovery     string `json:"recovery,omitempty"`
	Tail         string `json:"tail,omitempty"`
	TailKind     string `json:"tail_kind,omitempty"`
	Stream       bool   `json:"stream,omitempty"`
	Delivered    bool   `json:"delivered,omitempty"`
	RequestFlags string `json:"req_flags,omitempty"`
	Interrupts   string `json:"interrupts,omitempty"`
}

// RequestDisconnect 为请求取消时的现场：谁取消的、断开在哪个阶段、断开前已经写给客户端多少、多久没有写出、上游多久没有事件。
// 用来分辨是客户端那一段在等待中被掐断（长时间零字节）、还是数据一直在流时客户端自己走了
type RequestDisconnect struct {
	// Initiator 为 client（客户端断开了连接）或 service（客户端没有断开：管理端取消了请求，或服务停止、重启时关闭了已建立的 Live 会话；
	// 其余进行中的请求在停止、重启时按 503 service_stopped 记为失败，不是取消）
	Initiator string `json:"initiator"`
	// Phase 为 before_first_event（上游首个事件之前断开）或 mid_stream（已收到上游首个事件之后断开）
	Phase string `json:"phase"`
	// HeadersSent 为断开前是否已提交响应头（流式请求首个事件前的等待到时也会先提交）
	HeadersSent bool `json:"headers_sent"`
	// WrittenBytes、WrittenChunks 为断开前写给客户端的响应体字节数与块数（含心跳，SSE 每个事件算一块）
	WrittenBytes  int64 `json:"written_bytes"`
	WrittenChunks int64 `json:"written_chunks"`
	// SinceLastWriteMS 为最后一次写给客户端（含心跳与响应头）到断开的时长；什么都没写过时从请求进入服务算起。只反映本服务到下一跳
	// （中转或客户端）这一段：换行与 ": ping" 心跳也算写出，中转会丢掉它们
	SinceLastWriteMS float64 `json:"since_last_write_ms"`
	// SinceLastDataWriteMS 为最后一次写出中转会转发的数据（SSE 的 data 行、非 SSE 的响应体内容，含数据型心跳；不含换行与 ": ping"
	// 注释心跳）到断开的时长，反映中转后面的客户端那一段多久没收到字节；一块数据都没写过时省略
	SinceLastDataWriteMS *float64 `json:"since_last_data_write_ms,omitempty"`
	// SinceHeadersSentMS 为提交响应头到断开的时长；没提交时省略。经 new-api 时手机在本服务写响应头之前断开，本服务要到写出响应头
	// 之后才发现（new-api 发上游请求不绑定手机连接），表现为写响应头后立即断开（这个值接近 0）
	SinceHeadersSentMS *float64 `json:"since_headers_sent_ms,omitempty"`
	// RightAfterHeaders 为客户端在提交响应头后 1 秒内断开（与断开阶段无关）。经 new-api 等中转时多为下游在本服务写响应头之前就已断开：
	// 中转发上游请求不绑定它的客户端连接，收到响应头开始读流时才发现客户端已走，随即关闭到本服务的连接。上游首个事件在等待内就到时，
	// 响应头随首个事件提交，阶段显示为“流中”，已写出的也可能是首个事件的块而不是心跳
	RightAfterHeaders bool `json:"right_after_headers,omitempty"`
	// SinceUpstreamEventMS 为上游最近一次事件到断开的时长；还没有任何上游事件时省略
	SinceUpstreamEventMS *float64 `json:"since_upstream_event_ms,omitempty"`
	// ElapsedMS 为请求进入服务到断开的时长
	ElapsedMS float64 `json:"elapsed_ms"`
}

// RequestLogUsage 区分输入、思考、回复与端到端输出速率
type RequestLogUsage struct {
	InputTokens            int64   `json:"input_tokens"`
	ReasoningTokens        int64   `json:"reasoning_tokens"`
	ReplyTokens            int64   `json:"reply_tokens"`
	OutputTokens           int64   `json:"output_tokens"`
	TotalTokens            int64   `json:"total_tokens"`
	AverageTokensPerSecond float64 `json:"average_tokens_per_second"`
	// GenerationTokensPerSecond 为输出 token 除以首个上游分块到达之后到请求结束的时长（按上游 Mag1cFall/AIStudio2API a68acad 移植）：
	// 只计生成本身，不含排队、WAA、等待首个分块与被放弃的重新生成；只有一个分块（测不出）或没有用量时省略，管理页请求卡片的“平均速度”显示它。
	// AverageTokensPerSecond 沿用原口径（输出 token 除以请求总耗时，tools/diag_slow.sh 读它）
	GenerationTokensPerSecond float64 `json:"generation_tokens_per_second,omitempty"`
}

// AccessLog 表示一次公开 API 请求的最终访问记录
type AccessLog struct {
	Status          int
	Latency         time.Duration
	FirstEvent      time.Duration
	FirstOutput     time.Duration // 交出这次回复的那次生成首个上游分块到达的时刻（从请求进入服务算起），0 为没有或测不出速度
	QueueWait       time.Duration
	Proof           time.Duration
	UpstreamBytes   int64
	Usage           *aistudio.Usage
	ToolCalls       int
	InputMessages   int
	InputTextChars  int
	InputMedia      int
	InputMediaBytes int64
	InputFiles      int
	Temperature     string
	TopP            string
	TopK            string
	Thinking        string
	MaxOutputTokens string
	Seed            string
	RequestID       string
	Method          string
	Path            string
	Model           string
	Account         string
	Channel         string
	FinishReason    string
	ReplyHash       string
	ServedModel     string
	Downgrade       *aistudio.DowngradeDecision
	// FallbackFrom 为额度用完改用其他模型（MODEL_FALLBACKS）前的模型，Model 为改用后实际使用的模型；没有改用时为空
	FallbackFrom string
	// Extra 为请求由补充池服务（最后一次尝试的租约借自补充池，见 SetAccessLogExtra）
	Extra bool
	// OverloadPaused 为请求被模型过载刹车拒绝、没有发往上游（见 MarkAccessLogOverloadPaused）：状态为 503 时请求日志与用量账本记为 overload_paused
	OverloadPaused bool
	Error          string
	// TrailingError 为上游在已交给客户端的函数调用之后结束生成的原因（流尾错误、流中断、拦截请求、内容策略类结束原因）：请求按正常完成
	// 记录（Error 为空、状态不变），原因写进请求日志与用量账本的错误详情
	TrailingError string
	Canceled      bool
	Generation    bool
	// CompletedTrailer 为完成帧之后上游流尾又报错的原因（抗截断范围内照结束事件交给客户端）：请求按交给客户端的结束事件记录，原因写进
	// 请求日志与用量账本的错误详情（前缀与 TrailingError 不同）；CompletedTrailerFinish 为那个完成帧的结束原因（空为 stop：回答已完整）
	CompletedTrailer       string
	CompletedTrailerFinish string
	// RequestedModel 为写 request.started 时的模型名（客户端请求的名字，号池目录里的别名还没换成正式 ID）；只在请求结果日志里填写
	RequestedModel string
	// Attempts 为最终结果之前未成功的上游尝试
	Attempts []RequestAttempt
	// Authorized 表示请求通过了公开 API key 校验
	Authorized bool
	// Warmup 表示 Anthropic max_tokens 为 0 的预热请求：不调用上游，不写入用量账本（见 MarkAccessLogWarmup）
	Warmup bool
	// Pool 为请求的号池：经 /ultra 进入的请求为 ultra，经 /pro 进入的为 pro，其余为空
	Pool string
	// Disconnect 为请求取消（状态 499）时的现场，其余请求为 nil
	Disconnect *RequestDisconnect
	// 以下为抗截断观测（见 SetAccessLogStream 等），只在生成请求上由生成服务写入：TruncationObserved 为生成服务观测过这次请求
	// （SetAccessLogStream 写入时置真；音频转写等不经过生成服务的请求为假，账本的 stream、delivered 写 -1）；Stream 为客户端要求流式；
	// Delivered 为已向客户端交出过正文、思考或调用，OutBytes 为已交给客户端的可见正文字节数；Rounds 为合并进回复的上游生成轮数（0 与 1
	// 都表示没有续写），Recovery 为续写与救援的结果与触发码；Tail 为最终可见正文的结尾形态（v1 口径），TailKind 为新口径的结尾形态；
	// RequestFlags 为请求形态标志；Interrupts 为中断记录
	TruncationObserved bool
	Stream             bool
	Delivered          bool
	OutBytes           int64
	Rounds             int
	Recovery           string
	Tail               string
	TailKind           string
	RequestFlags       string
	Interrupts         string
}

// AdminAccountCounts 表示账户状态计数
type AdminAccountCounts struct {
	Total        int `json:"total"`
	Ready        int `json:"ready"`
	Busy         int `json:"busy"`
	Cooldown     int `json:"cooldown"`
	AuthRequired int `json:"auth_required"`
	// AuthRequired10m 为最近 10 分钟新被标为需要登录的账户数（“账号需要登录”日志的条数，同账号 1 分钟最多一条）；
	// 只在全部账户的计数里填写，持续增长说明运行期 401 在累积
	AuthRequired10m int `json:"auth_required_10m,omitempty"`
	// OrgDisabled 为所属组织停用了 AI Studio 的启用账户数（状态 org_disabled，不参与任何调度，见 AdminOrgDisabled）
	OrgDisabled int `json:"org_disabled"`
}

// AdminAccount 表示管理端账户摘要
type AdminAccount struct {
	ID          string   `json:"id"`
	Label       string   `json:"label"`
	Enabled     bool     `json:"enabled"`
	State       string   `json:"state"`
	Proxy       string   `json:"proxy"`
	Locale      string   `json:"locale"`
	Timezone    string   `json:"timezone"`
	Models      []string `json:"models"`
	BenefitTier string   `json:"benefit_tier"`
	Message     string   `json:"message"`
	// BenefitTierKnown 表示权益已经从官网读取过；为 false 时 benefit_tier 按 Free 显示，账户属于普通号池
	BenefitTierKnown bool `json:"benefit_tier_known"`
	// Pool 为账户当前所属的号池（成员关系）：ultra（权益为 Ultra，PRO_POOL=false、ULTRA_INCLUDE_PRO=true 时也含 Pro）、
	// pro（PRO_POOL=true 时权益为 Pro）或 normal；benefit_tier 始终是账户的真实权益，并入 Ultra 号池的 Pro 账户仍显示 Pro
	Pool string `json:"pool"`
	// Extra 为账户与补充池（EXTRA_POOL）的关系：worker 为 Worker 计入补充池（含启动中），member 为补充池成员（有模型冷却、
	// 其他模型可用；Worker 驻留在主分区或没有 Worker）；其余账户不出现。按最近一次对账的成员缓存，账户列表不随成员变化推送
	Extra string `json:"extra,omitempty"`
	// Authenticated 与 VerifyReason 只在验证接口的返回里填写：验证结论（浏览器已登录且接口复核通过才为 true）与它的原因。
	// 停用账户的状态始终是 disabled，前端按 Authenticated 计“有效 / 登录失效”，不能看状态或 HTTP 200
	Authenticated *bool  `json:"authenticated,omitempty"`
	VerifyReason  string `json:"verify_reason,omitempty"`
	// ProxyPoolSlot 为账户没有自己的代理时 IP 池给它的端口号或会话号，ProxyPoolActive 表示有浏览器正在用它；
	// 账户列表不随 Worker 启停推送，只作兜底，实时端口看状态接口的 proxy_pool.assignments
	ProxyPoolSlot   string `json:"proxy_pool_slot,omitempty"`
	ProxyPoolActive bool   `json:"proxy_pool_active,omitempty"`
	// ProxyPoolPinned 表示 IP 池开启、账户代理与当前生效的默认代理（PROXY）规范值相同，因此不使用 IP 池；与状态接口的
	// proxy_pool.pinned_default、“改为跟随默认代理”同一份判断
	ProxyPoolPinned bool `json:"proxy_pool_pinned,omitempty"`
	// ProxyPoolFixedPort 为 IP 池固定分配（静态 IP、PROXY_POOL_FIXED=true）下账户的固定端口（只有端口号）；没有自己代理、分到端口的账户才有。
	// 端口暂停使用时账户的 state 为 proxy_paused、message 为原因
	ProxyPoolFixedPort int `json:"proxy_pool_fixed_port,omitempty"`
	// OrgDisabled 表示账户所属组织停用了 AI Studio（不区分是否启用）：启用账户的 state 为 org_disabled，停用账户的 state 仍为 disabled、
	// message 接上这个原因；验证接口的返回在验证遇到组织停用时同样为 true，前端据此提示组织停用而不是登录失效
	OrgDisabled bool `json:"org_disabled,omitempty"`
	// Restriction 为 OrgDisabled 时的原因种类：org_disabled（组织停用）、service_restricted（Google 限制了该账号使用 AI Studio）、
	// age_requirement（年龄或使用资格）、workspace_disabled（所属 Workspace 没有开放 AI Studio）；前端按它显示状态，旧服务没有这个字段
	// 时按组织停用显示
	Restriction string `json:"restriction,omitempty"`
	// Transition 为管理页启停账户之后的后台收尾阶段：draining（已停用，等进行中的请求与账户上的其他操作结束）、closing
	// （已停用，正在关闭 Worker）或 syncing（已启用，合并模型目录、没有目录时同步一次），没有收尾时省略；
	// ActiveRequests 为收尾期间账户上进行中的请求数（登录、验证等独占操作不计入）
	Transition     string `json:"transition,omitempty"`
	ActiveRequests int    `json:"active_requests,omitempty"`
	// DeviceBoundSession 表示账户的认证文件是设备绑定会话（带 __Secure-1PSIDRTS），复制出来约 2 小时后失效：本平台不能用 Chrome 续签材料
	// 原地续签（没有材料，或只有 Windows 能续签），与启动、导入时那行“设备绑定会话”WARN 同一口径；前端在账户行显示徽标，提示改用浏览器登录
	// （Windows 上也可以 Chrome 导入）。按账户池缓存的判断给出，列表轮询不解析认证扩展
	DeviceBoundSession bool `json:"device_bound_session,omitempty"`
	// AuthRecord 为账户的需要登录记录（见 AdminAuthRecord）：重启后仍需要重新登录、或停放的疑似（就绪，冷启动与选号排最后）；没有记录时省略
	AuthRecord *AdminAuthRecord `json:"auth_record,omitempty"`
	// PlanClass 为 Pro、Ultra 账户的试用档分类：paid（付费（已实测）：在同权益的某个渠道受限模型上起点以后成功过、现在没有记录）、
	// trial（试用档：在同权益的某个渠道受限模型上有长记录）；未确认（其余的 Pro、Ultra）、Free、Plus 与旧版服务省略，管理页把没有分类的
	// Pro、Ultra 按未确认显示（没有这句 403 的服务账户列表与加入它之前相同）。管理页的权益筛选、页头计数与权益标签都按它计，与状态接口的
	// trial_plan 同一口径。TRIAL_PLAN_MODE=off 时照样给出（不挡，管理页标“未生效”）
	PlanClass string `json:"plan_class,omitempty"`
	// PlanEvidence 为分类的依据（认出方式，见 AdminPlanEvidence）；未确认与 Free、Plus 省略
	PlanEvidence *AdminPlanEvidence `json:"plan_evidence,omitempty"`
	// PlanLimits 为账户的试用档记录（订阅不含此模型，见 AdminPlanLimit），各权益都有，按模型、通道排序；没有记录时省略
	PlanLimits []AdminPlanLimit `json:"plan_limits,omitempty"`
}

// AdminPlanEvidence 为试用档分类的依据：Basis 为 denied 时是认出试用档的那一格（渠道受限模型上的长记录里最近一次被拒的：模型、通道、
// 最近一次被拒的时间 At 与次数 Count）；为 succeeded 时是起点以后成功过的渠道受限模型、成功所在通道与最近一次成功的时间（Count 省略）
type AdminPlanEvidence struct {
	Basis   string    `json:"basis"`
	Model   string    `json:"model"`
	Channel string    `json:"channel,omitempty"`
	At      time.Time `json:"at"`
	Count   int       `json:"count,omitempty"`
}

// AdminPlanLimit 为账户的一格试用档记录（号 × 模型 × 通道）：FirstAt、LastAt、Count 为首次与最近一次被拒的时间与次数；Short 为没把握的
// 1 小时暂挡（Until 为挡到的时刻，到期后不再挡，等下一次成功或被拒更新）；长记录的 Until 为复查日（最近一次被拒加当前的复查天数，不复查时
// 省略），Recheck 为已到期、下一个请求放行一次复查；Restricted 为模型在同权益的渠道受限模型集合里（长记录即据此认作试用档）；Source 为
// 来源（403 为生成请求被拒，seed 为启动或迁入时从 403 登记补种）
type AdminPlanLimit struct {
	Model      string    `json:"model"`
	Channel    string    `json:"channel"`
	FirstAt    time.Time `json:"first_at"`
	LastAt     time.Time `json:"last_at"`
	Count      int       `json:"count"`
	Short      bool      `json:"short,omitempty"`
	Until      time.Time `json:"until,omitzero"`
	Recheck    bool      `json:"recheck,omitempty"`
	Restricted bool      `json:"restricted,omitempty"`
	Source     string    `json:"source,omitempty"`
}

// AdminTrialPlan 为状态接口里的试用档计数（与账户列表的 plan_class 同一口径）：Pro、Ultra 为认作试用档（已实测）的账户数，Limited 为有试用档
// 记录的账户数（各权益）；Off 为 TRIAL_PLAN_MODE=off（分类照算，记录不挡，管理页标“未生效”）
type AdminTrialPlan struct {
	Pro     int  `json:"pro"`
	Ultra   int  `json:"ultra"`
	Limited int  `json:"limited"`
	Off     bool `json:"off,omitempty"`
}

// AdminAuthRecord 为一个账户的需要登录记录（跨重启保留，写在账户目录的 .auth-required.json）。Kind 为 login（需要重新登录：Worker 启动或
// 管理验证时浏览器停在 Google 登录页，重启后仍不可调度）或 suspect（停放的疑似：接口 401、确认身份或挑战页、同一出口成批的登录页、
// 旧版本记录，重启后仍就绪，只在没有其他账户可用时才启动）；Basis 为依据（login_page、challenge_page、batch、api、legacy），
// Evidence 为证据（browser、api、legacy），Source 为最近一次标记的来源（启动、管理验证、生成、后台复核等），Page 为浏览器证据的页面
// （host+path，不含查询参数）；At、FirstAt 为最近一次与第一次的时间，Count 为次数；Restored 为记录早于本代生成服务按记录恢复的时刻
// （重启前已判定）；ReviewAt 为下一次后台复核的时间，Reviews 为复核过的次数；Message 为最近一次的原文（已打码、截短）
type AdminAuthRecord struct {
	Kind     string    `json:"kind"`
	Basis    string    `json:"basis"`
	Evidence string    `json:"evidence"`
	Source   string    `json:"source"`
	Page     string    `json:"page,omitempty"`
	At       time.Time `json:"at"`
	FirstAt  time.Time `json:"first_at"`
	Count    int       `json:"count"`
	Restored bool      `json:"restored,omitempty"`
	ReviewAt time.Time `json:"review_at,omitzero"`
	Reviews  int       `json:"reviews,omitempty"`
	Message  string    `json:"message,omitempty"`
}

// AdminAuthRecordEntry 为需要登录记录列表（GET /api/accounts/auth-records）的一项：账户 ID、显示名与它的记录
type AdminAuthRecordEntry struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	AdminAuthRecord
}

// AdminAuthRecords 为状态接口里的需要登录记录与后台浏览器复核：Login、Parked 为需要重新登录与停放的疑似（种类为 suspect）的记录数，
// ParkedAuthRequired 为 Parked 里本次运行内仍是需要登录的（接口证据、确认身份页、同一出口成批在本次运行内照旧不可调度，重启后才停放），
// ParkedDisabled 为 Parked 里停用的账户（不参与调度，启用后才停放），其余为停放（启用、不是需要登录，冷启动与选号排最后）；
// RestoredLogin、RestoredParked 为其中重启前已判定的；ReviewDue 为复核时间已到的记录数（含停用、组织停用的账户：它们不复核），
// ReviewDueBlocked 为其中账户此刻不可调度（需要登录）的（复核排在前面），ReviewRunning 为进行中的后台复核；NextRound 为下一轮复核的时间
// （生成服务进入运行不满 10 分钟时为第一轮最早开始的时间；满了还在等首轮预热时省略），PauseReason 为暂停原因（满 10 分钟后仍在等首轮预热、
// 出口限流）；以下为最近一小时的复核结论：Recovered 为浏览器能登录（清除记录），LoginPage 为仍停在 Google 登录页，Challenge 为确认身份页，
// StillAPI 为浏览器已登录、写回 Cookie 后接口仍 401，OrgDisabled 为组织停用，Failed 为出错（网络、代理、超时等），Skipped 为推后
// （出口限流、正在启动、端口暂停等）
type AdminAuthRecords struct {
	Login              int       `json:"login"`
	Parked             int       `json:"parked"`
	ParkedAuthRequired int       `json:"parked_auth_required"`
	ParkedDisabled     int       `json:"parked_disabled"`
	RestoredLogin      int       `json:"restored_login"`
	RestoredParked     int       `json:"restored_parked"`
	ReviewDue          int       `json:"review_due"`
	ReviewDueBlocked   int       `json:"review_due_blocked"`
	ReviewRunning      int       `json:"review_running"`
	NextRound          time.Time `json:"next_round,omitzero"`
	PauseReason        string    `json:"pause_reason,omitempty"`
	Recovered1h        int       `json:"recovered_1h"`
	LoginPage1h        int       `json:"login_page_1h"`
	Challenge1h        int       `json:"challenge_1h"`
	StillAPI1h         int       `json:"still_api_1h"`
	OrgDisabled1h      int       `json:"org_disabled_1h,omitempty"`
	Failed1h           int       `json:"failed_1h"`
	Skipped1h          int       `json:"skipped_1h"`
}

// AuthRecordsService 为管理服务可选实现的需要登录记录能力：实现时 GET /api/accounts/auth-records 返回记录列表，
// POST /api/accounts/auth-records/clear 解除记录；没有实现时两个接口都返回 404（旧的管理服务与测试替身不受影响）
type AuthRecordsService interface {
	AuthRecords(context.Context) ([]AdminAuthRecordEntry, error)
	ClearAuthRecords(context.Context, AuthRecordsClearInput) (AuthRecordsClearResult, error)
}

// AuthRecordsClearInput 为解除需要登录记录的条件：AccountIDs 为指定的账户（不区分大小写），All 为全部；Kind 为 login、suspect 或空（两种）；
// Since、Until 按记录的最近一次时间过滤（含两端）；RestoredOnly 只解除重启前已判定的；AccountIDs、All、Since、Until、RestoredOnly
// 都没有时按无效请求返回 400。DryRun 只返回将解除的个数，不解除（管理页的确认框用）
type AuthRecordsClearInput struct {
	AccountIDs   []string  `json:"account_ids"`
	All          bool      `json:"all"`
	Kind         string    `json:"kind,omitempty"`
	Since        time.Time `json:"since,omitzero"`
	Until        time.Time `json:"until,omitzero"`
	RestoredOnly bool      `json:"restored_only,omitempty"`
	DryRun       bool      `json:"dry_run,omitempty"`
}

// Selective 返回是否给了选择条件（账户、全部、时间范围或只解除重启前已判定的）
func (input AuthRecordsClearInput) Selective() bool {
	return input.All || len(input.AccountIDs) > 0 || !input.Since.IsZero() || !input.Until.IsZero() || input.RestoredOnly
}

// AuthRecordsClearResult 为解除需要登录记录的结果：Cleared 为解除（DryRun 时为将解除）的记录数，Restored 为其中重启前已判定的
// （其余为本次运行内判定的），Released 为其中由需要登录恢复就绪的账户数（DryRun 时为此刻需要登录、将恢复的启用账户数）
type AuthRecordsClearResult struct {
	Cleared  int `json:"cleared"`
	Restored int `json:"restored"`
	Released int `json:"released"`
}

// AccountInput 表示已有账户配置
type AccountInput struct {
	Label    string `json:"label"`
	Enabled  bool   `json:"enabled"`
	Proxy    string `json:"proxy"`
	Locale   string `json:"locale"`
	Timezone string `json:"timezone"`
}

// AccountCreateInput 表示浏览器登录的账户环境
type AccountCreateInput struct {
	Proxy    string `json:"proxy"`
	Locale   string `json:"locale"`
	Timezone string `json:"timezone"`
}

// ChromeImportProfile 表示可从本机 Chrome 导入的账号。Existing 表示邮箱已是号池里的账户：导入时就地重新导入，
// 只覆盖 Cookie 与续签材料，保留账户配置、指纹、资源绑定与运行态；State 为该账户当前的状态（如 auth_required）
type ChromeImportProfile struct {
	ID          string `json:"id"`
	Profile     string `json:"profile"`
	DisplayName string `json:"display_name"`
	Email       string `json:"email"`
	Locale      string `json:"locale"`
	Existing    bool   `json:"existing,omitempty"`
	State       string `json:"state,omitempty"`
}

// ChromeImportInput 表示批量导入的 Chrome 账号与账户环境
type ChromeImportInput struct {
	AccountIDs []string `json:"account_ids"`
	Proxy      string   `json:"proxy"`
	Locale     string   `json:"locale"`
	Timezone   string   `json:"timezone"`
}

// ChromeImportResult 为 Chrome 导入的结果：Accounts 为新增与就地重新导入成功的账户；Failed 为就地重新导入失败的已有账户
// （逐个处理，一个失败不打断后面的，也不让已经新增或重新导入的账户从结果里消失），没有时为空数组
type ChromeImportResult struct {
	Accounts []AdminAccount        `json:"accounts"`
	Failed   []ChromeImportFailure `json:"failed"`
}

// ChromeImportFailure 为一个没有重新导入的已有账户：ID 为 Chrome 账号 ID，Email 为账户邮箱，Code 为 account_busy、
// invalid_account 等错误码（没有对应错误码时为空）
type ChromeImportFailure struct {
	ID      string `json:"id"`
	Email   string `json:"email"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
}

// RuntimeConfig 表示全局运行配置
type RuntimeConfig struct {
	AuthStates                string   `json:"auth_states"`
	ListenAddr                string   `json:"listen_addr"`
	APIKey                    string   `json:"proxy_api_key"`
	ActiveListenAddr          string   `json:"active_listen_addr"`
	ActiveAPIKey              string   `json:"active_proxy_api_key"`
	ManagementRestartRequired bool     `json:"management_restart_required"`
	ServiceRestartRequired    bool     `json:"service_restart_required"`
	Proxy                     string   `json:"proxy"`
	InitTimeout               string   `json:"init_timeout"`
	RequestTimeout            string   `json:"request_timeout"`
	FirstEventTimeout         string   `json:"first_event_timeout"`
	WarmWorkerLimit           int      `json:"warm_worker_limit"`
	MaxActiveWorkers          int      `json:"max_active_workers"`
	WarmStartupConcurrency    int      `json:"warm_startup_concurrency"`
	PerAccountConcurrency     int      `json:"per_account_concurrency"`
	RoutingStrategy           string   `json:"routing_strategy"`
	UpstreamChannels          []string `json:"upstream_channels"`
	TemporaryChat             bool     `json:"temporary_chat"`
	IgnoreClientSeed          bool     `json:"ignore_client_seed"`
	RepeatPromptNonce         bool     `json:"repeat_prompt_nonce"`
	MinOutputTokens           int      `json:"min_output_tokens"`
	WAABackend                string   `json:"waa_backend"`
	// AccountRPMLimit 为单账户每分钟生成请求上限（ACCOUNT_RPM_LIMIT，0 表示关闭），读取时总是返回；保存时没有该字段（旧版页面）
	// 则沿用现值。用指针是因为 0 表示关闭，不能用零值判断是否缺省
	AccountRPMLimit *int `json:"account_rpm_limit,omitempty"`
	// StudioKeyDelay 为批量获取 AI Studio API Key 时相邻两个账户之间的间隔（STUDIO_KEY_DELAY，秒）；保存时没有该字段（旧版页面）则沿用现值
	StudioKeyDelay *int `json:"studio_key_delay,omitempty"`
	// DowngradeGuard 为降级判定设置；保存时没有该字段（旧版页面）则沿用现值
	DowngradeGuard *DowngradeGuardConfig `json:"downgrade_guard,omitempty"`
	// UltraExclusive、UltraIncludePro、UltraWarmWorkerLimit、UltraMaxActiveWorkers 为 Ultra 号池设置（ULTRA_EXCLUSIVE、
	// ULTRA_INCLUDE_PRO、ULTRA_WARM_WORKER_LIMIT、ULTRA_MAX_ACTIVE_WORKERS），读取时总是返回；保存时没有这些字段（旧版页面）则沿用现值
	UltraExclusive        *bool `json:"ultra_exclusive,omitempty"`
	UltraIncludePro       *bool `json:"ultra_include_pro,omitempty"`
	UltraWarmWorkerLimit  *int  `json:"ultra_warm_worker_limit,omitempty"`
	UltraMaxActiveWorkers *int  `json:"ultra_max_active_workers,omitempty"`
	// ProPool、ProWarmWorkerLimit、ProMaxActiveWorkers 为 Pro 号池设置（PRO_POOL、PRO_WARM_WORKER_LIMIT、PRO_MAX_ACTIVE_WORKERS）；
	// 旧版页面不带这些字段时沿用现值（false 与 0 都是有效值，用指针区分缺省）
	ProPool             *bool `json:"pro_pool,omitempty"`
	ProWarmWorkerLimit  *int  `json:"pro_warm_worker_limit,omitempty"`
	ProMaxActiveWorkers *int  `json:"pro_max_active_workers,omitempty"`
	// ExtraPool、ExtraPoolMode、ExtraPoolDefaultPaid、ExtraPoolIncludeUltra、ExtraWarmWorkerLimit、ExtraMaxActiveWorkers 为补充池设置
	// （EXTRA_POOL、EXTRA_POOL_MODE、EXTRA_POOL_DEFAULT_PAID、EXTRA_POOL_INCLUDE_ULTRA、EXTRA_WARM_WORKER_LIMIT、EXTRA_MAX_ACTIVE_WORKERS），
	// 保存后立即生效；读取时总是返回，保存时没有这些字段（旧版页面）则沿用现值（false 与 0 都是有效值，用指针区分缺省）
	ExtraPool             *bool   `json:"extra_pool,omitempty"`
	ExtraPoolMode         *string `json:"extra_pool_mode,omitempty"`
	ExtraPoolDefaultPaid  *bool   `json:"extra_pool_default_paid,omitempty"`
	ExtraPoolIncludeUltra *bool   `json:"extra_pool_include_ultra,omitempty"`
	ExtraWarmWorkerLimit  *int    `json:"extra_warm_worker_limit,omitempty"`
	ExtraMaxActiveWorkers *int    `json:"extra_max_active_workers,omitempty"`
	// UltraOnlyModels、PaidOnlyModels 为权益规则（ULTRA_ONLY_MODELS：只有 Ultra 能用的模型；PAID_ONLY_MODELS：只有 Pro 与 Ultra 能用的模型），
	// 保存后立即生效；读取时总是返回（可以为空数组），保存时没有这些字段（旧版页面）则沿用现值
	UltraOnlyModels *[]string `json:"ultra_only_models,omitempty"`
	PaidOnlyModels  *[]string `json:"paid_only_models,omitempty"`
	// TierRuleHints 为比账户目录更严的权益规则（只读，保存时忽略）：某个权益的账户目录显示能用规则排除的模型。目录明确标注了可用
	// （Marked）的多半是 Google 已开放，确认后可从对应列表移除；只是没有标注权益限制的只作说明
	TierRuleHints []TierRuleHint `json:"tier_rule_hints,omitempty"`
	// StreamDataHeartbeat 为数据型心跳（STREAM_DATA_HEARTBEAT，保存后立即生效），读取时总是返回；保存时没有该字段（旧版页面）则沿用现值
	StreamDataHeartbeat *bool `json:"stream_data_heartbeat,omitempty"`
	// OmniIgnoreSystemPrompt 为视频模型忽略系统提示（OMNI_IGNORE_SYSTEM_PROMPT，保存后立即生效），读取时总是返回；保存时没有该字段（旧版页面）则沿用现值
	OmniIgnoreSystemPrompt *bool `json:"omni_ignore_system_prompt,omitempty"`
	// OmniImageBinding 为视频模型带图校验值（OMNI_IMAGE_BINDING，保存后立即生效）：开启时 Omni 带内联图片的请求按 GenerateContent 的写法把图片
	// 计入 WAA 校验值，关闭时只含文本；读取时总是返回，保存时没有该字段（旧版页面）则沿用现值
	OmniImageBinding *bool `json:"omni_image_binding,omitempty"`
	// AbnormalFinishError 为重新生成用完仍异常结束且没有输出时按 502 结束（ABNORMAL_FINISH_ERROR，默认关闭，保存后立即生效）；
	// 读取时总是返回，保存时没有该字段（旧版页面）则沿用现值
	AbnormalFinishError *bool `json:"abnormal_finish_error,omitempty"`
	// LongOutputEnabled 为模型名带 long- 前缀时自动续写（LONG_OUTPUT_ENABLED），LongOutputMaxTokens 为 long-、full- 请求的输出总上限
	// （LONG_OUTPUT_MAX_TOKENS，0 表示不延长）；都保存后立即生效，读取时总是返回，保存时没有这些字段（旧版页面）则沿用现值
	LongOutputEnabled   *bool `json:"long_output_enabled,omitempty"`
	LongOutputMaxTokens *int  `json:"long_output_max_tokens,omitempty"`
	// AntiTruncationEnabled 为 long-、full- 抗截断的总开关（ANTI_TRUNCATION_ENABLED），AntiTruncationMaxRounds 为每个请求最多的救援轮数
	// （ANTI_TRUNCATION_MAX_ROUNDS，0 到 8，0 表示不发救援轮），AntiTruncationNonstreamFailure 为救不回时的写出方式（ANTI_TRUNCATION_NONSTREAM_FAILURE：
	// partial 或 error），AntiTruncationBlockRetries 为已输出后被上游内容拦截时同一断点最多再换几种写法（ANTI_TRUNCATION_BLOCK_RETRIES，0 到 3，
	// 0 表示按原规则：同一拦截原因连续 2 次就停），AntiTruncationBlockSwitch 为拦截救援阶梯第 4 级改在新账号上发（ANTI_TRUNCATION_BLOCK_SWITCH，
	// 默认 false），AntiTruncationTailCheck 为结尾核对开着的类别（ANTI_TRUNCATION_TAIL_CHECK：off，或 fence、tag 中的一个或两个，默认 fence,tag），
	// FullOutputWrap 为 full- 用工具包裹（FULL_OUTPUT_WRAP）；都保存后对新请求立即生效，读取时总是返回，保存时没有这些字段（旧版页面）则沿用现值
	// （false 与 0 都是有效值，用指针区分缺省）
	AntiTruncationEnabled          *bool   `json:"anti_truncation_enabled,omitempty"`
	AntiTruncationMaxRounds        *int    `json:"anti_truncation_max_rounds,omitempty"`
	AntiTruncationNonstreamFailure *string `json:"anti_truncation_nonstream_failure,omitempty"`
	AntiTruncationBlockRetries     *int    `json:"anti_truncation_block_retries,omitempty"`
	AntiTruncationBlockSwitch      *bool   `json:"anti_truncation_block_switch,omitempty"`
	AntiTruncationTailCheck        *string `json:"anti_truncation_tail_check,omitempty"`
	FullOutputWrap                 *bool   `json:"full_output_wrap,omitempty"`
	// AutoBuiltinTools 为自动打开内置工具的方式（AUTO_BUILTIN_TOOLS：off、fallback 或 early，docs/auto-tools.md）；保存后对新请求立即生效，读取时总是返回，
	// 保存时没有该字段（旧版页面）则沿用现值
	AutoBuiltinTools *string `json:"auto_builtin_tools,omitempty"`
	// TrialPlanMode 为试用档（订阅不含此模型）的处理方式（TRIAL_PLAN_MODE：learn 或 off），TrialPlanRecheckDays 为长记录多少天后放行一次复查
	// （TRIAL_PLAN_RECHECK_DAYS，0 到 90，0 表示不复查）；都保存后立即生效。读取时与默认值（learn、7）不同才返回（都是默认值时与加入这两项之前
	// 的返回逐字节相同，管理页按默认值显示），保存时没有这些字段（旧版页面）则沿用现值
	TrialPlanMode        *string `json:"trial_plan_mode,omitempty"`
	TrialPlanRecheckDays *int    `json:"trial_plan_recheck_days,omitempty"`
	// StreamPlaygroundModels 为流式请求优先走 Playground 的模型（STREAM_PLAYGROUND_MODELS），读取时总是返回（可以为空数组）；
	// 保存时没有该字段（旧版页面）则沿用现值
	StreamPlaygroundModels *[]string `json:"stream_playground_models,omitempty"`
	// PrimaryModels 为主用模型（PRIMARY_MODELS），读取时总是返回（可以为空数组）；PrimaryQueueWait 为主用模型的排队上限
	// （PRIMARY_QUEUE_WAIT，时长文本，0s 表示不排队）；保存时没有这些字段（旧版页面）则沿用现值
	PrimaryModels    *[]string `json:"primary_models,omitempty"`
	PrimaryQueueWait string    `json:"primary_queue_wait,omitempty"`
	// UltraPrimaryModels 为 Ultra 主用模型（ULTRA_PRIMARY_MODELS，只作用于 Ultra 号池，没有额度时立即返回 429），读取时总是返回
	// （可以为空数组）；UltraPrimaryQueueWait 为它的排队上限（ULTRA_PRIMARY_QUEUE_WAIT，时长文本）；保存时没有这些字段（旧版页面）则沿用现值
	UltraPrimaryModels    *[]string `json:"ultra_primary_models,omitempty"`
	UltraPrimaryQueueWait string    `json:"ultra_primary_queue_wait,omitempty"`
	// OtherQueueWait 为不在主用列表里的模型（其他模型）的排队上限（OTHER_QUEUE_WAIT，时长文本，0s 表示关闭、一直排到请求超时，
	// 与 PrimaryQueueWait 的 0s 不同），保存后立即生效；读取时总是返回，保存时没有该字段（旧版页面）则沿用现值
	OtherQueueWait string `json:"other_queue_wait,omitempty"`
	// OverloadRetry 为模型过载（上游 503、协议错误码 14）后最多再换的账号数（OVERLOAD_RETRY，0 到 4，0 表示不收紧、照旧换号），
	// OverloadPause 为模型过载刹车的起始暂停（OVERLOAD_PAUSE，时长文本，0s 表示不刹车，否则 5s 到 5m）；都保存后立即生效，
	// 读取时总是返回，保存时没有这些字段（旧版页面）则沿用现值（0 是有效值，OverloadRetry 用指针区分缺省）
	OverloadRetry *int   `json:"overload_retry,omitempty"`
	OverloadPause string `json:"overload_pause,omitempty"`
	// QuotaProbeLimit 为额度试探（冷启动学习期）每个号池每个模型同时最多几个冷启动试探（QUOTA_PROBE_LIMIT，0 到 4，0 表示关闭），
	// 保存后立即生效；读取时总是返回，保存时没有该字段（旧版页面）则沿用现值（0 是有效值，用指针区分缺省）
	QuotaProbeLimit *int `json:"quota_probe_limit,omitempty"`
	// ModelFallbacks 为额度用完时改用的模型（MODEL_FALLBACKS，规则 源模型=目标1|目标2，逗号分隔，空字符串表示没有规则），ModelFallbackScope 为
	// 生效范围（MODEL_FALLBACK_SCOPE：ultra、all、off）；都保存后立即生效，读取时总是返回，保存时没有这些字段（旧版页面）则沿用现值
	ModelFallbacks     *string `json:"model_fallbacks,omitempty"`
	ModelFallbackScope string  `json:"model_fallback_scope,omitempty"`
	// ProxyPool 为 IP 池设置（PROXY_POOL_*，保存后立即生效），读取时总是返回；保存时没有该字段（旧版页面）则沿用现值
	ProxyPool *ProxyPoolConfig `json:"proxy_pool,omitempty"`
	// ProxyPoolFixed 为 IP 池固定分配（PROXY_POOL_FIXED，保存后立即生效），读取时总是返回；保存时没有该字段（旧版页面）则沿用现值。
	// 不放进 ProxyPoolConfig：旧版页面带着不含它的 proxy_pool 保存时不能把开关关掉
	ProxyPoolFixed *bool `json:"proxy_pool_fixed,omitempty"`
	// ProxyPoolFixedAutoReplace 为固定分配下 30 分钟内最多自动换几个坏 IP（坏会话）（PROXY_POOL_FIXED_AUTO_REPLACE，0 到 5000，0 为不自动换，
	// 保存后立即生效），读取时总是返回；保存时没有该字段（旧版页面）则沿用现值
	ProxyPoolFixedAutoReplace *int `json:"proxy_pool_fixed_auto_replace,omitempty"`
	// MediaOutput、MediaBaseURL、MediaRetention、MediaMaxSize 为生成媒体的输出与保存设置（MEDIA_OUTPUT、MEDIA_BASE_URL、
	// MEDIA_RETENTION、MEDIA_MAX_SIZE，保存后立即生效），读取时总是返回；保存时没有这些字段（旧版页面）则沿用现值。
	// 期限与大小为文本（7d、72h、20GB，0 表示不清理或不限）；服务地址可以清空，所以用指针区分缺省
	MediaOutput    string  `json:"media_output,omitempty"`
	MediaBaseURL   *string `json:"media_base_url,omitempty"`
	MediaRetention string  `json:"media_retention,omitempty"`
	MediaMaxSize   string  `json:"media_max_size,omitempty"`
	// InvalidConfig 为 .env 或进程环境变量里取值无效、已按默认值生效的配置项，只读（保存时忽略）；凭据键没有原值
	InvalidConfig []InvalidConfigValue `json:"invalid_config,omitempty"`
}

// TierRuleHint 为一条比账户目录更严的权益规则：配置键 Key（ULTRA_ONLY_MODELS 或 PAID_ONLY_MODELS）里的模型 Model 把权益 Tier
// （Free、Pro、Plus）排除在外，但 Accounts 个这一权益的启用账户的目录显示能用它；Marked 为这些账户的目录明确标注了这一权益可用，
// 为假时它们的目录只是没有标注权益限制。同一权益两种账户都有时分成两条，各自计数
type TierRuleHint struct {
	Key      string `json:"key"`
	Model    string `json:"model"`
	Tier     string `json:"tier"`
	Marked   bool   `json:"marked,omitempty"`
	Accounts int    `json:"accounts"`
}

// InvalidConfigValue 为一项取值无效、已按默认值生效的配置
type InvalidConfigValue struct {
	Key   string `json:"key"`
	Value string `json:"value,omitempty"`
	// Reason 为无效的原因（中文说明）
	Reason string `json:"reason"`
	// Environment 为取值来自进程环境变量：在管理页保存设置改不了它
	Environment bool `json:"environment,omitempty"`
}

// DowngradeGuardConfig 为"拒绝被上游降级的回复"的设置（管理页 → 服务配置，修改后立即生效）
type DowngradeGuardConfig struct {
	Enabled        bool     `json:"enabled"`
	Models         []string `json:"models"`
	SpeedThreshold float64  `json:"speed_threshold"`
	MinTokens      int      `json:"min_tokens"`
	MinWindowMS    int      `json:"min_window_ms"`
	FuzzyLow       float64  `json:"fuzzy_low"`
	FuzzyHigh      float64  `json:"fuzzy_high"`
	CountTimeoutMS int      `json:"count_timeout_ms"`
	FastMode       bool     `json:"fast_mode"`
	MemoryMinutes  int      `json:"memory_minutes"`
	MaxHoldMS      int      `json:"max_hold_ms"`
	RejectStatus   int      `json:"reject_status"`
}

// AdminCooldown 表示账户模型冷却
type AdminCooldown struct {
	AccountID    string    `json:"account_id"`
	AccountLabel string    `json:"account_label"`
	Channel      string    `json:"channel"`
	ModelID      string    `json:"model_id"`
	Until        time.Time `json:"until"`
	Reason       string    `json:"reason,omitempty"`
	// Verify 为需要验证账号的冷却种类：account（整户暂停，全局暂停按目录模型展开的每一条都是它）、model（单个模型需要验证，只暂停这个模型），
	// 其他冷却省略（见 aistudio.VerifyCooldownKind）。管理页据此分桶，不再按原因文字猜
	Verify string `json:"verify,omitempty"`
}

// AdminPermissionDenied 表示一个返回过 HTTP 403 无权限（PERMISSION_DENIED）的账户：多半没有同意 Google 的政策，
// 重新获取认证文件上传后清除。Models 按最近一次 403 从新到旧排列，Count 为各模型次数之和
type AdminPermissionDenied struct {
	ID      string                       `json:"id"`
	Label   string                       `json:"label"`
	Models  []AdminPermissionDeniedModel `json:"models"`
	Count   int                          `json:"count"`
	FirstAt time.Time                    `json:"first_at"`
	LastAt  time.Time                    `json:"last_at"`
}

// AdminPermissionDeniedModel 表示账户在一个模型上的 403 记录；Channels 为返回过 403、之后还没有成功过的通道
type AdminPermissionDeniedModel struct {
	Model    string    `json:"model"`
	Channels []string  `json:"channels"`
	Count    int       `json:"count"`
	FirstAt  time.Time `json:"first_at"`
	LastAt   time.Time `json:"last_at"`
	Message  string    `json:"message,omitempty"`
	// LastRequest 为最近一次 403 的请求来源；旧版本登记的条目没有
	LastRequest *AdminPermissionDeniedRequest `json:"last_request,omitempty"`
}

// AdminPermissionDeniedRequest 为一个模型最近一次 403 的请求来源，用来看出是谁、从哪个接口、以什么形态调用的（不含 API 密钥、IP、
// User-Agent 与提示词）：ID 为请求 ID（与请求日志、用量账本相同），Path 为接口路径；RequestedModel 为客户端请求的模型名，与登记的模型
// 相同时省略；Messages、Images、Files 为消息条数、内联图片数与文件引用（Drive、文件接口）数，为 0 时省略
type AdminPermissionDeniedRequest struct {
	ID             string `json:"id,omitempty"`
	Path           string `json:"path,omitempty"`
	RequestedModel string `json:"requested_model,omitempty"`
	Messages       int    `json:"messages,omitempty"`
	Images         int    `json:"images,omitempty"`
	Files          int    `json:"files,omitempty"`
}

// PermissionDeniedClearInput 表示要清除记录的账户；All 为真时清除全部（组织停用账户的清除接口共用）
type PermissionDeniedClearInput struct {
	AccountIDs []string `json:"account_ids"`
	All        bool     `json:"all"`
}

// PermissionDeniedClearResult 为清除 403 无权限账户记录的结果：Cleared 为清除了登记的账户数，Lifted 为一并解除需要验证账号暂停
// （整户暂停或单个模型需要验证）的账户数（可以多于 Cleared：登记已经清除、暂停还在的账户也会解除，见 app 的 liftVerifyRequiredPauses）
type PermissionDeniedClearResult struct {
	Cleared int `json:"cleared"`
	Lifted  int `json:"lifted"`
}

// PlanLimitsClearResult 为清除试用档记录（订阅不含此模型）的结果：Cleared 为清除了记录或对应 403 登记的账户数，Records 为清除的记录格数
type PlanLimitsClearResult struct {
	Cleared int `json:"cleared"`
	Records int `json:"records"`
}

// PlanLimitsService 为管理服务可选实现的清除试用档记录能力：实现时 /api/accounts/plan-limits/clear 按账户（account_ids）或全部（all）
// 清除记录并连同对应的 403 登记；没有实现时返回 404（旧的管理服务与测试替身不受影响）
type PlanLimitsService interface {
	ClearPlanLimits(context.Context, PermissionDeniedClearInput) (PlanLimitsClearResult, error)
}

// AdminOrgDisabled 表示一个所属组织停用了 AI Studio 的账户（Google Workspace 账号的组织或 Google 关闭了这项服务）：载入 AI Studio
// 被跳到 access.workspace.google.com 的 ServiceNotAllowed 页，或 RPC 返回 HTTP 403 “AI Studio app is disabled”。重新登录也没用，
// 账户不参与任何调度，认证文件更新、管理员清除或长间隔复查通过后恢复。Source 为第一次进入的来源（启动、模型目录、验证、登录、请求、
// 登录复核：疑似登录失效或需要登录账户的复核请求返回 app is disabled），LastSource 为最近一次；CheckAt 为下一次长间隔复查的时间；
// Message 为最近一次的原文（已打码、截短）。官网拒绝账号使用 AI Studio 的其他原因（Google 限制了该账号、年龄或使用资格、
// Workspace 没有开放 AI Studio）同样列在这里：Restriction 为原因种类（同 AdminAccount.Restriction），Reason 为它的说明
type AdminOrgDisabled struct {
	ID          string    `json:"id"`
	Label       string    `json:"label"`
	Source      string    `json:"source"`
	LastSource  string    `json:"last_source"`
	Count       int       `json:"count"`
	FirstAt     time.Time `json:"first_at"`
	LastAt      time.Time `json:"last_at"`
	CheckAt     time.Time `json:"check_at"`
	Message     string    `json:"message,omitempty"`
	Restriction string    `json:"restriction,omitempty"`
	Reason      string    `json:"reason,omitempty"`
}

// OrgDisabledService 为管理服务可选实现的组织停用账户能力：实现时 /api/accounts/permission-denied 的返回另带 org_disabled 列表，
// /api/accounts/org-disabled/clear 清除状态；没有实现时列表省略、清除接口返回 404（旧的管理服务与测试替身不受影响）
type OrgDisabledService interface {
	OrgDisabled(context.Context) ([]AdminOrgDisabled, error)
	ClearOrgDisabled(context.Context, PermissionDeniedClearInput) (int, error)
}

// AdminRequest 表示活动请求摘要
type AdminRequest struct {
	ID           string    `json:"id"`
	Model        string    `json:"model"`
	AccountID    string    `json:"account_id"`
	AccountLabel string    `json:"account_label"`
	Channel      string    `json:"channel,omitempty"`
	State        string    `json:"state"`
	StartedAt    time.Time `json:"started_at"`
	// Pool 为请求的号池：经 /ultra 进入的请求为 ultra，经 /pro 进入的为 pro，其余为空
	Pool string `json:"pool,omitempty"`
	// FallbackFrom 为额度用完改用其他模型（MODEL_FALLBACKS）前的模型，Model 为改用后的模型；没有改用时为空
	FallbackFrom string `json:"fallback_from,omitempty"`
	// Extra 为这次尝试的租约借自补充池（EXTRA_POOL）；其余请求不出现
	Extra bool `json:"extra,omitempty"`
}

// AdminEvent 表示管理端增量事件
type AdminEvent struct {
	Type string `json:"type"`
	// Seq 为集中推送（见 app 的 adminFeed）的 status、accounts、cooldowns 事件与增量事件 accounts_delta、cooldowns_delta 的版本号：
	// 每种列表各自递增，起点为进程里第一次推送时的 Unix 微秒数；其他事件与步骤变化时即时推送的 status 为 0、不输出
	Seq  uint64 `json:"seq,omitempty"`
	Data any    `json:"data"`
	// Encoded 为整条事件预先编码好的 JSON（集中推送的版本只编码一次，所有连接共用同一份字节）：非空时直接写出，不再编码
	Encoded []byte `json:"-"`
}

// AdminAccountsDelta 为增量事件 accounts_delta 的 data（只发给带 ?delta=1 的管理事件流连接）：把版本 Base 的账户列表，或 Base 与
// 事件 seq 之间任一版本的列表，变成事件 seq 的版本。页面先去掉 Removed 与 Accounts 里的账户，其余账户保持原来的相对顺序，再把
// Accounts 依次放到 Indexes 指定的位置（新列表里的下标，从小到大），结果共 Total 个账户；对不上时重新读取 GET /api/accounts
type AdminAccountsDelta struct {
	Base     uint64         `json:"base"`
	Total    int            `json:"total"`
	Accounts []AdminAccount `json:"accounts"`
	Indexes  []int          `json:"indexes"`
	Removed  []string       `json:"removed"`
}

// AdminCooldownsDelta 为增量事件 cooldowns_delta 的 data（只发给带 ?delta=1 的连接）：Accounts 列出的账户的冷却整组替换为 Cooldowns 里
// 这些账户现在的冷却（没有的即清空）。页面先去掉这些账户的全部冷却，其余冷却保持原来的相对顺序，再把 Cooldowns 依次放到 Indexes 指定的
// 位置（新列表里的下标，从小到大），结果共 Total 条；对不上时重新读取 GET /api/cooldowns。Base 的含义同 AdminAccountsDelta
type AdminCooldownsDelta struct {
	Base      uint64          `json:"base"`
	Total     int             `json:"total"`
	Accounts  []string        `json:"accounts"`
	Cooldowns []AdminCooldown `json:"cooldowns"`
	Indexes   []int           `json:"indexes"`
}

// AdminListVersions 为管理服务可选实现的带版本号的账户列表与冷却列表：有管理页连接时返回事件流集中推送的当前版本（先构建一次，
// 与事件流是同一份数据、同一个 seq，增量事件可以接着合并），没有管理页连接时照常现建、seq 为 0。实现时 GET /api/accounts、
// /api/cooldowns 的返回另带 seq（为 0 时不带），没有实现时（测试替身）与原先逐字节相同
type AdminListVersions interface {
	AccountsVersioned(context.Context) ([]AdminAccount, uint64, error)
	CooldownsVersioned(context.Context) ([]AdminCooldown, uint64, error)
}

type adminEventsDeltaKey struct{}

// WithAdminEventsDelta 标记管理事件流连接接收增量事件（GET /api/events?delta=1）
func WithAdminEventsDelta(ctx context.Context) context.Context {
	return context.WithValue(ctx, adminEventsDeltaKey{}, true)
}

// AdminEventsDelta 判断管理事件流连接是否接收增量事件（accounts_delta、cooldowns_delta）；不带 delta=1 的连接（旧页面）照常收整份列表
func AdminEventsDelta(ctx context.Context) bool {
	delta, _ := ctx.Value(adminEventsDeltaKey{}).(bool)
	return delta
}

func (s *server) registerAdmin(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/accounts", s.handleAccounts)
	mux.HandleFunc("POST /api/accounts", s.handleCreateAccount)
	mux.HandleFunc("GET /api/accounts/import/chrome", s.handleChromeImportProfiles)
	mux.HandleFunc("POST /api/accounts/import/chrome", s.handleImportChromeAccounts)
	mux.HandleFunc("POST /api/accounts/bulk-enable", s.handleBulkEnableAccounts)
	mux.HandleFunc("PUT /api/accounts/{id}", s.handleUpdateAccount)
	mux.HandleFunc("DELETE /api/accounts/{id}", s.handleDeleteAccount)
	mux.HandleFunc("POST /api/accounts/bulk-delete", s.handleBulkDeleteAccounts)
	mux.HandleFunc("POST /api/accounts/{id}/login", s.handleLoginAccount)
	mux.HandleFunc("POST /api/accounts/{id}/verify", s.handleVerifyAccount)
	mux.HandleFunc("GET /api/studio-keys", s.handleStudioKeys)
	mux.HandleFunc("POST /api/studio-keys/fetch", s.handleFetchStudioKeys)
	mux.HandleFunc("POST /api/studio-keys/{id}/reveal", s.handleRevealStudioKey)
	mux.HandleFunc("POST /api/studio-keys/stop", s.handleStopStudioKeys)
	mux.HandleFunc("POST /api/studio-keys/export", s.handleExportStudioKeys)
	mux.HandleFunc("POST /api/studio-keys/clear", s.handleClearStudioKeys)
	s.registerVault(mux)
	mux.HandleFunc("POST /api/control/start", s.handleStartService)
	mux.HandleFunc("POST /api/control/stop", s.handleStopService)
	mux.HandleFunc("POST /api/control/restart", s.handleRestartService)
	mux.HandleFunc("GET /api/debug/goroutines", handleDebugGoroutines)
	mux.HandleFunc("GET /api/onboarding", s.handleGetOnboarding)
	mux.HandleFunc("PUT /api/onboarding", s.handleUpdateOnboarding)
	mux.HandleFunc("POST /api/onboarding/queue-disabled", s.handleQueueDisabledOnboarding)
	mux.HandleFunc("DELETE /api/logs", s.handleClearLogs)
	mux.HandleFunc("GET /api/config", s.handleRuntimeConfig)
	mux.HandleFunc("PUT /api/config", s.handleUpdateRuntimeConfig)
	mux.HandleFunc("POST /api/proxy/test", s.handleTestProxy)
	mux.HandleFunc("POST /api/proxy/pool/check", s.handleCheckProxyPool)
	mux.HandleFunc("POST /api/accounts/proxy/follow-default", s.handleFollowDefaultProxy)
	mux.HandleFunc("POST /api/proxy/pool/fixed/rebalance", s.handleRebalanceProxyPool)
	mux.HandleFunc("POST /api/proxy/pool/fixed/ports/{port}/reassign", s.handleReassignProxyPoolPort)
	mux.HandleFunc("POST /api/proxy/pool/fixed/ports/{port}/restore", s.handleRestoreProxyPoolPort)
	mux.HandleFunc("POST /api/proxy/pool/fixed/auto/resume", s.handleResumeProxyPoolAuto)
	mux.HandleFunc("POST /api/proxy/pool/fixed/accounts/{id}/rotate", s.handleRotateProxyPoolSession)
	mux.HandleFunc("GET /api/cooldowns", s.handleCooldowns)
	mux.HandleFunc("GET /api/accounts/permission-denied", s.handlePermissionDenied)
	mux.HandleFunc("POST /api/accounts/permission-denied/clear", s.handleClearPermissionDenied)
	mux.HandleFunc("POST /api/accounts/org-disabled/clear", s.handleClearOrgDisabled)
	mux.HandleFunc("POST /api/accounts/plan-limits/clear", s.handleClearPlanLimits)
	mux.HandleFunc("GET /api/accounts/auth-records", s.handleAuthRecords)
	mux.HandleFunc("POST /api/accounts/auth-records/clear", s.handleClearAuthRecords)
	mux.HandleFunc("GET /api/requests", s.handleRequests)
	mux.HandleFunc("POST /api/requests/{id}/cancel", s.handleCancelRequest)
	mux.HandleFunc("GET /api/events", s.handleAdminEvents)
	s.registerEgress(mux)
	s.registerQuotaOverview(mux)
}

func (s *server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if s.config.Admin != nil {
		status, err := s.config.Admin.Status(r.Context())
		if err != nil {
			writeAdminUpstreamError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, status)
		return
	}
	if _, err := s.service.Models(r.Context()); err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ready": true})
}

func (s *server) handleAdminModels(w http.ResponseWriter, r *http.Request) {
	models, err := s.config.Admin.Models(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]aistudio.Model{"models": models})
}

// handleAccounts 返回账户列表；管理服务实现了 AdminListVersions 时另带集中推送的版本号 seq（为 0 时不带，与原先逐字节相同）
func (s *server) handleAccounts(w http.ResponseWriter, r *http.Request) {
	if versions, ok := s.config.Admin.(AdminListVersions); ok {
		accounts, seq, err := versions.AccountsVersioned(r.Context())
		if err != nil {
			writeAdminUpstreamError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Accounts []AdminAccount `json:"accounts"`
			Seq      uint64         `json:"seq,omitempty"`
		}{accounts, seq})
		return
	}
	accounts, err := s.config.Admin.Accounts(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]AdminAccount{"accounts": accounts})
}

func (s *server) handleCreateAccount(w http.ResponseWriter, r *http.Request) {
	var input AccountCreateInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	account, err := s.config.Admin.CreateAccount(r.Context(), input)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]AdminAccount{"account": account})
}

func (s *server) handleChromeImportProfiles(w http.ResponseWriter, r *http.Request) {
	profiles, err := s.config.Admin.ChromeImportProfiles(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]ChromeImportProfile{"profiles": profiles})
}

func (s *server) handleImportChromeAccounts(w http.ResponseWriter, r *http.Request) {
	var input ChromeImportInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := s.config.Admin.ImportChromeAccounts(r.Context(), input)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (s *server) handleUpdateAccount(w http.ResponseWriter, r *http.Request) {
	var input AccountInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	ctx := context.WithValue(r.Context(), adminCallerKey{}, adminCallerText(r))
	account, err := s.config.Admin.UpdateAccount(ctx, r.PathValue("id"), input)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]AdminAccount{"account": account})
}

func (s *server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	if err := s.config.Admin.DeleteAccount(r.Context(), r.PathValue("id")); err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleLoginAccount(w http.ResponseWriter, r *http.Request) {
	account, err := s.config.Admin.LoginAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]AdminAccount{"account": account})
}

func (s *server) handleVerifyAccount(w http.ResponseWriter, r *http.Request) {
	account, err := s.config.Admin.VerifyAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]AdminAccount{"account": account})
}

func (s *server) handleStartService(w http.ResponseWriter, r *http.Request) {
	status, err := s.config.Admin.StartService(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleStopService(w http.ResponseWriter, r *http.Request) {
	status, err := s.config.Admin.StopService(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleClearLogs(w http.ResponseWriter, r *http.Request) {
	if err := s.config.Admin.ClearLogs(r.Context()); err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) handleRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	config, err := s.config.Admin.RuntimeConfig(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, config)
}

func (s *server) handleUpdateRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	var config RuntimeConfig
	if err := decodeJSON(r, &config); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	updated, err := s.config.Admin.UpdateRuntimeConfig(r.Context(), config)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// handleCooldowns 返回冷却列表；管理服务实现了 AdminListVersions 时另带集中推送的版本号 seq（同 handleAccounts）
func (s *server) handleCooldowns(w http.ResponseWriter, r *http.Request) {
	if versions, ok := s.config.Admin.(AdminListVersions); ok {
		cooldowns, seq, err := versions.CooldownsVersioned(r.Context())
		if err != nil {
			writeAdminUpstreamError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, struct {
			Cooldowns []AdminCooldown `json:"cooldowns"`
			Seq       uint64          `json:"seq,omitempty"`
		}{cooldowns, seq})
		return
	}
	cooldowns, err := s.config.Admin.Cooldowns(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]AdminCooldown{"cooldowns": cooldowns})
}

// handlePermissionDenied 返回 403 无权限账户列表（accounts，格式不变）；管理服务实现了 OrgDisabledService 时另带
// 所属组织停用了 AI Studio 的账户（org_disabled，没有时为空数组），旧前端只读 accounts，不受影响
func (s *server) handlePermissionDenied(w http.ResponseWriter, r *http.Request) {
	accounts, err := s.config.Admin.PermissionDenied(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	body := map[string]any{"accounts": accounts}
	if orgDisabled, ok := s.config.Admin.(OrgDisabledService); ok {
		entries, err := orgDisabled.OrgDisabled(r.Context())
		if err != nil {
			writeAdminUpstreamError(w, err)
			return
		}
		if entries == nil {
			entries = []AdminOrgDisabled{}
		}
		body["org_disabled"] = entries
	}
	writeJSON(w, http.StatusOK, body)
}

// handleClearOrgDisabled 清除组织停用账户的状态（立即恢复调度），返回清除数；请求体同 403 无权限的清除接口
func (s *server) handleClearOrgDisabled(w http.ResponseWriter, r *http.Request) {
	orgDisabled, ok := s.config.Admin.(OrgDisabledService)
	if !ok {
		writeAdminError(w, http.StatusNotFound, "not_found", "不支持组织停用账户")
		return
	}
	var input PermissionDeniedClearInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	cleared, err := orgDisabled.ClearOrgDisabled(r.Context(), input)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"cleared": cleared})
}

// handleClearPlanLimits 清除试用档记录（订阅不含此模型），连同对应的 403 登记，返回 {"cleared":N,"records":M}；请求体同 403 无权限的清除接口
func (s *server) handleClearPlanLimits(w http.ResponseWriter, r *http.Request) {
	planLimits, ok := s.config.Admin.(PlanLimitsService)
	if !ok {
		writeAdminError(w, http.StatusNotFound, "not_found", "不支持清除试用档记录")
		return
	}
	var input PermissionDeniedClearInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := planLimits.ClearPlanLimits(r.Context(), input)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleAuthRecords 返回需要登录记录（需要重新登录与停放的疑似）列表 {"accounts":[...]}，按最近一次从新到旧；
// 管理服务没有实现 AuthRecordsService 时返回 404
func (s *server) handleAuthRecords(w http.ResponseWriter, r *http.Request) {
	records, ok := s.config.Admin.(AuthRecordsService)
	if !ok {
		writeAdminError(w, http.StatusNotFound, "not_found", "不支持需要登录记录")
		return
	}
	entries, err := records.AuthRecords(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	if entries == nil {
		entries = []AdminAuthRecordEntry{}
	}
	writeJSON(w, http.StatusOK, map[string][]AdminAuthRecordEntry{"accounts": entries})
}

// handleClearAuthRecords 解除需要登录记录：按指定账户、全部、时间范围、种类、只解除重启前已判定的筛选（选择条件都没有、种类不认识时 400），
// dry_run 只返回将解除的个数；返回 {"cleared":N,"released":M}
func (s *server) handleClearAuthRecords(w http.ResponseWriter, r *http.Request) {
	records, ok := s.config.Admin.(AuthRecordsService)
	if !ok {
		writeAdminError(w, http.StatusNotFound, "not_found", "不支持需要登录记录")
		return
	}
	var input AuthRecordsClearInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if !input.Selective() {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "需要 account_ids、all、since、until 或 restored_only")
		return
	}
	if input.Kind != "" && input.Kind != "login" && input.Kind != "suspect" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "kind 只能是 login、suspect 或省略")
		return
	}
	result, err := records.ClearAuthRecords(r.Context(), input)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *server) handleClearPermissionDenied(w http.ResponseWriter, r *http.Request) {
	var input PermissionDeniedClearInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := s.config.Admin.ClearPermissionDenied(r.Context(), input)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *server) handleRequests(w http.ResponseWriter, r *http.Request) {
	requests, err := s.config.Admin.Requests(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string][]AdminRequest{"requests": requests})
}

func (s *server) handleCancelRequest(w http.ResponseWriter, r *http.Request) {
	if err := s.config.Admin.CancelRequest(r.Context(), r.PathValue("id")); err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminEvents 为管理事件流（SSE）：带 ?delta=1 的连接（新页面）在第一份整份列表之后改收增量事件 accounts_delta、
// cooldowns_delta，不带的（旧页面）照常收整份列表
func (s *server) handleAdminEvents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if r.URL.Query().Get("delta") == "1" {
		ctx = WithAdminEventsDelta(ctx)
	}
	events, err := s.config.Admin.Events(ctx)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	if err := streamHeaders(w); err != nil {
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.config.Stopping:
			return
		case event, ok := <-events:
			if !ok {
				return
			}
			// 集中推送的事件带预先编码好的字节（所有连接共用），直接写出
			var err error
			if len(event.Encoded) > 0 {
				err = writeSSEData(w, event.Encoded)
			} else {
				err = writeSSE(w, "", event)
			}
			if err != nil {
				return
			}
		}
	}
}

func writeAdminUpstreamError(w http.ResponseWriter, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	writeAdminError(w, statusFromError(err), codeFromError(err, "upstream_error"), err.Error())
}

type adminCallerKey struct{}

// AdminCaller 返回管理接口调用方的地址与客户端，用于记录停用原因
func AdminCaller(ctx context.Context) string {
	value, _ := ctx.Value(adminCallerKey{}).(string)
	return value
}

func adminCallerText(r *http.Request) string {
	address := r.RemoteAddr
	if forwarded := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); forwarded != "" {
		address = forwarded
	}
	agent := strings.TrimSpace(r.UserAgent())
	if len(agent) > 60 {
		agent = agent[:60]
	}
	if agent == "" {
		return address
	}
	return address + "，" + agent
}
