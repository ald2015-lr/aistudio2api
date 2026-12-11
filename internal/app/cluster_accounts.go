package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// 多服务器（集群）的节点侧归属内核（见 docs/cluster.md §6、§7，docs/cluster-plan.md §5）。C1 只有内核与测试，没有调用方（集群模式关闭，
// 不加配置、不接网络）；C2 起接到节点内部接口与认领闸门。目录布局（目录 0700、文件 0600，runtime/cluster 在 .gitignore 的 /runtime/ 之列，N18）：
//   - runtime/cluster/epochs.json：本机各账户的最后一个 epoch 与状态（active 在本机运行，detached 已迁出、包在哪里）；
//   - runtime/cluster/detached/<id>.<epoch>/bundle.tar.gz 与 …/dir/：迁出的账户包（先落盘）与移走的原目录（备份），保留 7 天；
//   - runtime/cluster/stale/<id>.<本地epoch>/：认领时不归本机的账户目录（不联系上游、直接移走），保留 7 天；
//   - auth/.incoming/<id>.<epoch>/：迁入解包到这里，epoch 表记为 active 之后改名为 auth/<id>/；auth/.staging/：入口守卫的暂存；
//     auth/.moved-*：跨设备移动时原目录复制到位之后先改成的隐藏名，删除中途被强杀才会留下（pruneClusterDirs 删掉）。
//     点开头的子目录目录扫描本来就跳过（N8）。集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录（clusterAuthRoot）。
//
// 迁出（detachAccounts，按 (账户, epoch) 幂等）：端口转为迁出中 → 推迟写盘的模型资格时间全池写出一次（K13）→ 为整批登记独占等待
// （AccountReservation，N3：不用 SetDraining）→ 账户空闲后在同一次加锁内转为独占，回调里依次关 Worker（起因“迁出”）→ 暂存的 Cookie 写盘 →
// 导出登记表（K2：账户已独占）→ 账户包 fsync 落盘 → 目录移进迁出目录（先改名；跨设备时复制、fsync，原目录先改成隐藏名再删除）→ 与删除
// 账户相同的清理（removeAccountWith）→ 其余随包走的登记删掉（forgetAccountRegistries，不逐个写盘：整批结束后各表写一次）→ epoch 表记
// detached。同一 epoch 重放直接返回已落盘的包；包已落盘、目录已移走、还没记进 epoch 表时崩溃的，重放时按落盘的包补记并补做清理；号池里
// 没有、本机却仍拥有（epoch 表 active、目录还在）的按号池外迁出。
//
// 迁入（attachAccounts，同样幂等）：校验 epoch（更旧的拒绝，同一 epoch 已在账户池的算成功）→ 同名路径预检 → 解包校验（坏包不留副作用）→
// 端口加进 owned（本次新加的记下，一个都没成功时撤回，K14）→ 按批（attachBatch，每批至多 clusterAttachBatch 个）：逐个把解开的目录改名为
// .incoming/<id>.<epoch>、取得账户文件锁并复查（持有到改名到位）、删掉认证文件状态记录里的同 ID 条目（K9 防御）、导入各登记表（包为准，
// 只改内存）→ 整批提交：必须落盘的登记各表写一次、同步迁入目录与登记表所在的目录、epoch 表一次记下整批的 active → 逐个改名为 auth/<id>/
// （MoveIn：与同名账户并发新建同一套规则，不覆盖）→ 立即载入：不走目录扫描的通用导入（K3：不按重新导入清除 403 与组织停用、不排队验证、
// 不联网同步目录），载入后施加只在启动时施加的状态（K4，applyImportedAccount），写“账户已迁入”；模型目录同步按启动的规则排进后台。载入失败
// 的留给目录扫描补完（入口守卫 entryAttach）。
//
// 错误文案与日志不带服务器上的绝对路径（kernel.errorText）；移动类操作返回 *cluster.MovedError 时移动已经完成，只记 WARN、不回滚。
//
// 认领对账（reconcileAssignment，认领之前、真实实例装配之前）与上次没做完的迁入（recoverIncoming）只动文件与 IP 池的固定表，不联系上游。
// 内核的操作（迁出、迁入、认领、清理）逐次进行（clusterKernel.mu）；目录扫描补完时不等，正忙时留到下一轮

const (
	// runtime/cluster 下的文件与目录
	clusterEpochsFile  = "epochs.json"
	clusterDetachedDir = "detached"
	clusterStaleDir    = "stale"
	clusterBundleFile  = "bundle.tar.gz"
	clusterMovedDir    = "dir"
	// 账户目录下的迁入与暂存目录（点开头，目录扫描跳过）
	clusterIncomingDir = ".incoming"
	clusterStagingDir  = ".staging"
	// clusterDetachConcurrency 为迁出时同时处理（关 Worker、打包、移目录）的账户数
	clusterDetachConcurrency = 4
	// clusterAttachBatch 为迁入时整批写登记表、整批提交 epoch 表的账户数上限（一批的账户在改名到位之前都持有账户文件锁，见 attachBatch）
	clusterAttachBatch = 64
	// clusterDrainTimeout 为迁出等进行中的请求结束的默认上限
	clusterDrainTimeout = 10 * time.Minute
	// clusterKeepDuration 为迁出与认领移走的目录的默认保留期
	clusterKeepDuration = 7 * 24 * time.Hour
	// clusterUnknownSource 为迁入来源不明（目录扫描补完、epoch 表里 active 却不在账户池）时日志里的来源
	clusterUnknownSource = "未知"
)

// 迁出失败的原因代码（clusterFailure.Reason）
const (
	detachFailInvalid  = "invalid"        // 账户 ID 不合规
	detachFailEpoch    = "epoch_conflict" // 本机记录的 epoch 不小于要迁出的
	detachFailBundle   = "bundle"         // 打包失败（含重放时落盘的包不在或校验不过）
	detachFailMove     = "move"           // 移目录失败（账户留在本机）
	detachFailEpochs   = "epochs"         // 已迁出，写 epoch 表失败（重放同一 epoch 时按落盘的包补记）
	detachFailInternal = "internal"       // 本机出错（如补记时读不了落盘的包），不是包的问题
)

// 迁入拒绝的原因代码（attachRejection.Reason，附录 A 的 rejected[].reason）
const (
	attachEpochOlder    = "epoch_older"    // 本机的 epoch 更新
	attachEpochConflict = "epoch_conflict" // 本机迁出过同一个 epoch
	attachBadBundle     = "bad_bundle"     // 账户包或其中的登记表无效
	attachDiskFull      = "disk_full"
	attachExists        = "exists"   // 账户目录或账户池里已有同 ID 的账户
	attachLeftover      = "leftover" // 同名路径是残留（不完整的账户目录、文件等）
	attachBusy          = "busy"     // 同名账户正在新建（账户文件锁被占用）
	attachEgress        = "egress"   // 出口状态与本机 IP 池不符（端口不归本机等）
	attachInternal      = "internal"
)

// 迁入中的阶段（clusterKernel.attaching）：目录扫描据此跳过（importing、loading）或补完（pending）
const (
	attachImporting = "importing" // 已解包，正在写登记表与 epoch 表
	attachLoading   = "loading"   // 已改名到位，正在载入
	attachPending   = "pending"   // 载入失败，等目录扫描补完
)

// clusterTestHook 只给测试注入某一步的失败（生产为空，只多一次判空）：迁出与迁入在关键步骤之前以步骤名调用它，返回错误时这一步按失败处理
var clusterTestHook atomic.Pointer[func(step string) error]

// clusterStep 在迁出、迁入的关键步骤之前调用测试钩子（见 clusterTestHook）
func clusterStep(step string) error {
	if hook := clusterTestHook.Load(); hook != nil {
		return (*hook)(step)
	}
	return nil
}

// clusterResultTestHook 只给测试用（生产为空，只多一次判空）：迁出、迁入移动账户目录之后以步骤名与结果调用它，返回值替换结果（模拟改名已经
// 完成、之后同步目录失败等）
var clusterResultTestHook atomic.Pointer[func(step string, err error) error]

// clusterResult 在移动账户目录之后调用结果钩子（见 clusterResultTestHook）
func clusterResult(step string, err error) error {
	if hook := clusterResultTestHook.Load(); hook != nil {
		return (*hook)(step, err)
	}
	return err
}

// clusterKernel 为节点侧的归属内核：本机的 epoch 表与目录，迁出、迁入、认领与清理逐次进行（mu）
type clusterKernel struct {
	// dir 为 runtime/cluster，authRoot 为单个账户目录，node 为本机名（日志与账户包的 source_node）；都是绝对路径（node 除外）
	dir, authRoot, node string
	epochs              *cluster.EpochStore
	// mu 让迁出、迁入、认领与清理逐次进行
	mu sync.Mutex
	// attaching 为正在迁入的账户（账户 ID → *clusterAttaching，每个阶段换一个新值、不原地修改）：目录扫描据此跳过或补完
	attaching sync.Map
	now       func() time.Time
}

// clusterAttaching 为一个正在迁入的账户：阶段、epoch、来源与 rename 之前导入的登记表（补完载入时施加）
type clusterAttaching struct {
	stage    string
	epoch    uint64
	source   string
	imported registryImport
}

// newClusterKernel 打开节点侧内核：dir 为 runtime/cluster（建好，0700），authStates 为账户目录（clusterAuthRoot 校验：必须是单个目录），
// node 为本机名（为空时记为 local）。notes 为修正了集群目录或 epoch 表权限的提示，调用方写成 WARN
func newClusterKernel(dir, authStates, node string) (*clusterKernel, []string, error) {
	authRoot, err := clusterAuthRoot(authStates)
	if err != nil {
		return nil, nil, err
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("解析集群目录: %w", err)
	}
	epochs, notes, err := cluster.OpenEpochs(filepath.Join(absolute, clusterEpochsFile))
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(node) == "" {
		node = cluster.OwnerLocal
	}
	return &clusterKernel{dir: absolute, authRoot: authRoot, node: node, epochs: epochs, now: time.Now}, notes, nil
}

// clusterSlotName 返回 <账户 ID>.<epoch>（迁出、认领移走与迁入目录的名字）
func clusterSlotName(accountID string, epoch uint64) string {
	return accountID + "." + strconv.FormatUint(epoch, 10)
}

// parseClusterSlot 解析 <账户 ID>.<epoch>：epoch 为大于 0 的十进制数、账户 ID 合规
func parseClusterSlot(name string) (string, uint64, bool) {
	index := strings.LastIndexByte(name, '.')
	if index <= 0 || index == len(name)-1 {
		return "", 0, false
	}
	epoch, err := strconv.ParseUint(name[index+1:], 10, 64)
	if err != nil || epoch == 0 {
		return "", 0, false
	}
	accountID := name[:index]
	if cluster.ValidAccountID(accountID) != nil {
		return "", 0, false
	}
	return accountID, epoch, true
}

// detachedSlot 返回迁出目录 runtime/cluster/detached/<id>.<epoch>
func (kernel *clusterKernel) detachedSlot(accountID string, epoch uint64) string {
	return filepath.Join(kernel.dir, clusterDetachedDir, clusterSlotName(accountID, epoch))
}

// incomingRoot 返回迁入解包的目录 auth/.incoming
func (kernel *clusterKernel) incomingRoot() string {
	return filepath.Join(kernel.authRoot, clusterIncomingDir)
}

// incomingPath 返回迁入目录 auth/.incoming/<id>.<epoch>
func (kernel *clusterKernel) incomingPath(accountID string, epoch uint64) string {
	return filepath.Join(kernel.incomingRoot(), clusterSlotName(accountID, epoch))
}

// relative 返回相对 runtime/cluster 的路径（epoch 表里的 bundle，斜杠分隔）
func (kernel *clusterKernel) relative(path string) string {
	relative, err := filepath.Rel(kernel.dir, path)
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(relative)
}

// shown 返回日志里显示的路径：runtime/cluster 下的写成 runtime/cluster/…，不带服务器上的绝对路径
func (kernel *clusterKernel) shown(path string) string {
	prefix := filepath.Join(filepath.Base(filepath.Dir(kernel.dir)), filepath.Base(kernel.dir))
	return filepath.ToSlash(filepath.Join(prefix, filepath.FromSlash(kernel.relative(path))))
}

// pathless 返回不带服务器上绝对路径的错误（见 cluster.Pathless）：账户目录下的写成“账户目录名/…”，runtime/cluster 下的写成
// “runtime/cluster/…”，其余只留最后两级；errors.Is、errors.As 照常
func (kernel *clusterKernel) pathless(err error) error {
	return cluster.Pathless(err, kernel.authRoot, filepath.Dir(kernel.dir))
}

// errorText 返回写进迁出、迁入、认领的结果（C2 起回给主控、在页面显示）与日志的错误文案：不带服务器上的绝对路径（见 pathless），
// 去掉首尾空白
func (kernel *clusterKernel) errorText(err error) string {
	if err == nil {
		return ""
	}
	return strings.TrimSpace(kernel.pathless(err).Error())
}

// ---- 入口守卫（节点侧：按本机的 epoch 表） ----

// AdmitStartup 为装配前预处理的判定：epoch 表里是 active 的照常载入，其余（没有记录、已迁出）移进暂存
func (kernel *clusterKernel) AdmitStartup(accountID string) entryDecision {
	if entry, ok := kernel.epochs.Get(accountID); ok && entry.State == cluster.EpochActive {
		return entryAllow
	}
	return entryStage
}

// AdmitScan 为目录扫描的判定：正在迁入、还没载入完的本轮跳过；epoch 表里是 active 的按迁入补完（不按重新导入清除旧判定）；其余移进暂存。
// 迁入后载入失败、等目录扫描补完的（attaching 里是 pending）也按此刻的 epoch 表判定：仍是 active 时按迁入补完（补完时施加迁入时导入的
// 登记表内容），之后被迁出、认领移走的移进暂存（过时的记录在补完、迁出、认领对账与丢弃没提交的迁入时删掉，不会让目录一直停在账户目录里）
func (kernel *clusterKernel) AdmitScan(accountID string) entryDecision {
	entry, ok := kernel.epochs.Get(accountID)
	active := ok && entry.State == cluster.EpochActive
	if value, attaching := kernel.attaching.Load(accountID); attaching {
		if state := value.(*clusterAttaching); state.stage != attachPending {
			return entrySkip
		}
	}
	if active {
		return entryAttach
	}
	return entryStage
}

// AuthRoot 返回内核管辖的账户目录
func (kernel *clusterKernel) AuthRoot() string {
	return kernel.authRoot
}

// CompleteAttach 按迁入补完载入（见 runtimeAdmin.completeAttach）
func (kernel *clusterKernel) CompleteAttach(ctx context.Context, admin *runtimeAdmin, accountID, directory string) (bool, error) {
	return admin.completeAttach(ctx, kernel, accountID, directory)
}

// ---- 迁出 ----

// detachSpec 为一次迁出（主控下发，C2 起接到 accounts/detach，见 docs/cluster-plan.md 附录 A）
type detachSpec struct {
	MoveID string
	// Epoch 为新的 epoch（主控记的 e+1），必须大于本机记录的
	Epoch uint64
	IDs   []string
	// ReleasePorts 为端口组的端口：先转为迁出中（不再新分配，已有条目照常使用）；账户正忙、留在本机时也不转回（由主控重发归属）
	ReleasePorts []int
	// DrainTimeout 为整批等进行中的请求结束的上限，不大于 0 时按 clusterDrainTimeout
	DrainTimeout time.Duration
	// Target 为目标机器（日志与 epoch 表）
	Target string
	// WithCache 为账户包带浏览器缓存（C4 起才有配置）
	WithCache bool
}

// detachedAccount 为一个已迁出的账户：账户包已 fsync 落盘（Bundle 为绝对路径，epoch 表里记相对 runtime/cluster 的路径）
type detachedAccount struct {
	ID     string
	Epoch  uint64
	Bundle string
	SHA256 string
	Size   int64
}

// clusterFailure 为迁出里一个账户的失败：Reason 为原因代码，Error 为说明（不含 Cookie 与代理账号密码）
type clusterFailure struct {
	ID     string
	Reason string
	Error  string
}

// detachOutcome 为迁出的结果（各列表按账户 ID 排序）：Busy 为期限内没空闲的（登记已撤销，账户原样留在本机，下一轮再迁），Missing 为号池里
// 没有、本机磁盘上也没有的（账户目录与这个 epoch 的落盘包都没有；本机 epoch 表仍是 active、目录还在的按号池外迁出，见 noteDetachMissing）
type detachOutcome struct {
	Detached      []detachedAccount
	Busy, Missing []string
	Failed        []clusterFailure
}

// detachJob 为一个已登记独占等待、等待迁出的账户；bundle、reason、warning 由回调写入
type detachJob struct {
	accountID   string
	reservation *aistudio.AccountReservation
	bundle      cluster.BundleInfo
	reason      string
	warning     string
}

// detachAccounts 迁出（步骤见文件开头）：kernel 为节点侧内核，spec 为这次迁出。各账户互不影响，结果按账户分别报告；返回错误只在请求本身
// 无效（epoch 为 0、端口转为迁出中失败）时
func (admin *runtimeAdmin) detachAccounts(ctx context.Context, kernel *clusterKernel, spec detachSpec) (detachOutcome, error) {
	var outcome detachOutcome
	if kernel == nil {
		return outcome, errors.New("集群内核未初始化")
	}
	if spec.Epoch == 0 {
		return outcome, errors.New("迁出的 epoch 必须大于 0")
	}
	kernel.mu.Lock()
	defer kernel.mu.Unlock()
	now := kernel.now()
	if len(spec.ReleasePorts) > 0 {
		if _, err := admin.ipPool().releaseClusterPorts(spec.ReleasePorts); err != nil {
			return outcome, fmt.Errorf("端口转为迁出中: %w", err)
		}
	}
	// 推迟写盘的模型资格成功时间（见 aistudio/model_access_deferral.go）先全池写出一次：回调里不能写（经 updateRuntime 取 runtimeMu 会自锁，
	// K13）。登记之后排空期间推进的会丢失，与被强杀时最多丢 30 秒相同
	if err := admin.pool.FlushDeferredModelAccess(); err != nil {
		admin.requests.log("auth", "WARN", "迁出前写出推迟的模型资格成功时间失败 | 错误="+kernel.errorText(err))
	}
	drain := spec.DrainTimeout
	if drain <= 0 {
		drain = clusterDrainTimeout
	}
	waitCtx, cancel := context.WithTimeout(ctx, drain)
	defer cancel()
	// 被取消的启停收尾（账户 → 取消前的阶段）：没迁走的账户（正忙、失败）按原阶段重新开始收尾，已迁走的不存在，恢复是空操作
	canceled := make(map[string]aistudio.AccountTransition)
	defer func() {
		for accountID, stage := range canceled {
			admin.resumeTransition(accountID, stage)
		}
	}()
	jobs := make([]*detachJob, 0, len(spec.IDs))
	// 兜底撤销：Remove 返回时已经撤销，再撤销是空操作；没交给迁出的登记在这里撤销
	defer func() {
		for _, job := range jobs {
			job.reservation.Cancel()
		}
	}()
	seen := make(map[string]struct{}, len(spec.IDs))
	for _, value := range spec.IDs {
		accountID := strings.TrimSpace(value)
		if _, duplicate := seen[accountID]; duplicate {
			continue
		}
		seen[accountID] = struct{}{}
		if err := cluster.ValidAccountID(accountID); err != nil {
			outcome.Failed = append(outcome.Failed, clusterFailure{ID: accountID, Reason: detachFailInvalid, Error: err.Error()})
			continue
		}
		if local, ok := kernel.epochs.Get(accountID); ok && local.Epoch >= spec.Epoch {
			if local.State == cluster.EpochDetached && local.Epoch == spec.Epoch {
				detached, err := kernel.replayDetached(accountID, local)
				if err != nil {
					outcome.Failed = append(outcome.Failed, clusterFailure{ID: accountID, Reason: detachFailBundle, Error: kernel.errorText(err)})
				} else {
					outcome.Detached = append(outcome.Detached, detached)
				}
				continue
			}
			outcome.Failed = append(outcome.Failed, clusterFailure{ID: accountID, Reason: detachFailEpoch, Error: fmt.Sprintf(
				"本机记录的 epoch %d（%s）不小于要迁出的 %d", local.Epoch, local.State, spec.Epoch)})
			continue
		}
		// 先取消启停的后台收尾：停用收尾也登记着独占等待，迁出要等它。只在取消时持有账户操作锁，等独占时不持有
		if stage := admin.cancelTransition(accountID); stage != "" {
			canceled[accountID] = stage
		}
		reservation, err := admin.pool.ReserveAccount(accountID)
		switch {
		case errors.Is(err, aistudio.ErrAccountNotFound):
			admin.noteDetachMissing(kernel, spec, accountID, now, &outcome)
		case err != nil:
			outcome.Failed = append(outcome.Failed, clusterFailure{ID: accountID, Reason: detachFailInternal, Error: kernel.errorText(err)})
		default:
			jobs = append(jobs, &detachJob{accountID: accountID, reservation: reservation})
		}
	}

	// 测试观察点：整批已登记独占等待（钩子的返回值在这里不用）
	_ = clusterStep("detach-reserved")

	var resultMu sync.Mutex
	succeeded := make([]*detachJob, 0, len(jobs))
	missing := make([]string, 0)
	poolChanged := false
	queue := make(chan *detachJob)
	var workers sync.WaitGroup
	for range min(clusterDetachConcurrency, len(jobs)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for job := range queue {
				removed, err := admin.removeAccountWith(func(moveDirectory func(*aistudio.Account) error) (*aistudio.Account, error) {
					return job.reservation.Remove(waitCtx, moveDirectory)
				}, admin.migrateRemoval(kernel, spec, job, now))
				if removed != nil {
					// 随包走了、本机不再需要的登记（会话记录、模型目录、坏号、Drive、新账户处理记录等）删掉；403、组织停用、需要登录与停用原因
					// 已在上面按删除的同一组清除。都不逐个写盘：整批结束后各表写一次（源端没有立即落盘的必要：强杀后重启时不在账户池的账户的
					// 403、组织停用与需要登录记录由启动对账清掉，之后迁回来时按包整体替换）
					admin.forgetAccountRegistries(job.accountID)
				}
				resultMu.Lock()
				switch {
				case removed != nil:
					poolChanged = true
					if err != nil {
						// 已移出号池、包已落盘、目录已移走，之后清理 Worker 配置或公共头出错：账户已经迁出，只记一行
						job.warning = joinClusterWarning(job.warning, "清理失败："+kernel.errorText(err))
					}
					succeeded = append(succeeded, job)
				case errors.Is(err, aistudio.ErrAccountNotFound):
					// 登记后被删除或账户目录扫描移出了号池
					missing = append(missing, job.accountID)
				case job.reason == "" && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)):
					// 期限内没等到空闲（或调用方放弃了）：登记已随 Remove 撤销，账户原样留在本机
					outcome.Busy = append(outcome.Busy, job.accountID)
				default:
					reason := job.reason
					if reason == "" {
						reason = detachFailInternal
					}
					outcome.Failed = append(outcome.Failed, clusterFailure{ID: job.accountID, Reason: reason, Error: kernel.errorText(err)})
					admin.requests.log("auth", "WARN", fmt.Sprintf(
						"账户迁出失败，账户留在本机 | 账户=%s | 目标=%s | 错误=%s", job.accountID, spec.Target, kernel.errorText(err),
					))
				}
				resultMu.Unlock()
			}
		}()
	}
	for _, job := range jobs {
		queue <- job
	}
	close(queue)
	workers.Wait()
	for _, accountID := range missing {
		admin.noteDetachMissing(kernel, spec, accountID, now, &outcome)
	}

	// epoch 表一次记下这批迁出的账户；写失败时报告 epochs（账户已迁出，重放同一 epoch 时按落盘的包补记）
	sort.Slice(succeeded, func(left, right int) bool { return succeeded[left].accountID < succeeded[right].accountID })
	if len(succeeded) > 0 {
		changes := make(map[string]*cluster.EpochEntry, len(succeeded))
		for _, job := range succeeded {
			changes[job.accountID] = &cluster.EpochEntry{
				Epoch: spec.Epoch, State: cluster.EpochDetached, At: now, Target: spec.Target,
				Bundle: kernel.relative(job.bundle.Path), SHA256: job.bundle.SHA256, Size: job.bundle.Size,
			}
		}
		err := clusterStep("detach-epochs")
		if err == nil {
			err = kernel.epochs.Apply(changes, now)
		}
		for _, job := range succeeded {
			if job.warning != "" {
				admin.requests.log("auth", "WARN", fmt.Sprintf("账户迁出有警告 | 账户=%s | 说明=%s", job.accountID, job.warning))
			}
			if err != nil {
				outcome.Failed = append(outcome.Failed, clusterFailure{ID: job.accountID, Reason: detachFailEpochs, Error: kernel.errorText(err)})
				continue
			}
			outcome.Detached = append(outcome.Detached, detachedAccount{
				ID: job.accountID, Epoch: spec.Epoch, Bundle: job.bundle.Path, SHA256: job.bundle.SHA256, Size: job.bundle.Size,
			})
		}
		if err != nil {
			admin.requests.log("auth", "WARN", fmt.Sprintf(
				"账户已迁出，记录 epoch 失败，重放同一 epoch 时补记 | 账户=%d | 错误=%s", len(succeeded), kernel.errorText(err),
			))
		}
	}
	// 迁出清理删掉的登记各表写一次（原先每个账户各写一次，耗时随“账户数 × 登记表大小”增长）
	admin.flushAccountRegistries()
	if poolChanged {
		// 逐个迁出时没有登记模型变化（与批量删除相同），整批一次登记、合并刷新并推送快照
		admin.service.markModelsChanged()
		admin.syncModelCache()
	}
	sortDetachOutcome(&outcome)
	return outcome, nil
}

// noteDetachMissing 处理号池里没有的账户（调用方持有 kernel.mu）：
//   - 本机的 epoch 表里还是 active（比要迁出的 epoch 小）、账户目录还在（迁入后载入失败、等目录扫描补完的，或启动时载入失败的）：账户仍归
//     本机、只是没载入，不能报不存在（主控会把镜像里的包投到别处，本机之后又会载入这份目录，两台机器同时运行同一个账户）。完整的账户目录按
//     号池外迁出（detachUnloaded）；不完整的（缺 account.json 或认证文件，载入不了）移进 stale、删掉 active 与迁入中的记录后报告不存在；
//   - 崩溃前已经迁出（包与移走的目录都在迁出目录、还没记进 epoch 表）的按落盘的包补记为已迁出，并补做迁出的清理（cleanupDetached：
//     强杀可能落在移走目录之后、清理之前）；落盘的包校验不过时报告 bundle，读不了包时报告 internal，写 epoch 表失败时报告 epochs（见
//     recoverDetached，校验不写盘）；
//   - 都没有时报告不存在（号池里没有、本机磁盘上也没有）：epoch 表里还是 active 的记录与迁入中的记录删掉（写不进去时报告 epochs、不报
//     不存在），之后同名目录再出现时由入口守卫暂存，不会再载入
func (admin *runtimeAdmin) noteDetachMissing(kernel *clusterKernel, spec detachSpec, accountID string, now time.Time, outcome *detachOutcome) {
	local, hasLocal := kernel.epochs.Get(accountID)
	active := hasLocal && local.State == cluster.EpochActive && local.Epoch < spec.Epoch
	directory := filepath.Join(kernel.authRoot, accountID)
	if info, err := os.Lstat(directory); active && err == nil && info.IsDir() {
		if clusterAccountComplete(directory) {
			detached, reason, err := admin.detachUnloaded(kernel, spec, accountID, now)
			if err != nil {
				outcome.Failed = append(outcome.Failed, clusterFailure{ID: accountID, Reason: reason, Error: kernel.errorText(err)})
				admin.requests.log("auth", "WARN", fmt.Sprintf(
					"没有载入的账户迁出失败，账户目录留在本机 | 账户=%s | 目标=%s | 错误=%s", accountID, spec.Target, kernel.errorText(err),
				))
				return
			}
			outcome.Detached = append(outcome.Detached, detached)
			return
		}
		target, err := kernel.moveToStale(directory, accountID, local.Epoch, now)
		if !cluster.Moved(err) {
			outcome.Failed = append(outcome.Failed, clusterFailure{ID: accountID, Reason: detachFailMove, Error: kernel.errorText(err)})
			return
		}
		admin.requests.log("auth", "WARN", fmt.Sprintf(
			"迁出时账户没有载入、目录不完整，移进 stale 后报告不存在 | 账户=%s | 本地 epoch=%d | 移到=%s", accountID, local.Epoch, kernel.shown(target),
		))
		if err != nil {
			admin.requests.log("auth", "WARN", fmt.Sprintf("移进 stale 的收尾没有完成 | 账户=%s | 错误=%s", accountID, kernel.errorText(err)))
		}
	}
	detached, found, reason, err := kernel.recoverDetached(accountID, spec.Epoch, spec.Target, now)
	switch {
	case err != nil:
		outcome.Failed = append(outcome.Failed, clusterFailure{ID: accountID, Reason: reason, Error: kernel.errorText(err)})
	case found:
		admin.cleanupDetached(kernel, accountID)
		admin.requests.log("auth", "INFO", fmt.Sprintf(
			"账户已迁出（按迁出目录里落盘的包补记，补做清理） | 账户=%s | 目标=%s | epoch=%d", accountID, spec.Target, spec.Epoch,
		))
		outcome.Detached = append(outcome.Detached, detached)
	default:
		kernel.attaching.Delete(accountID)
		if active {
			if err := kernel.epochs.Apply(map[string]*cluster.EpochEntry{accountID: nil}, now); err != nil {
				outcome.Failed = append(outcome.Failed, clusterFailure{ID: accountID, Reason: detachFailEpochs, Error: kernel.errorText(err)})
				return
			}
		}
		outcome.Missing = append(outcome.Missing, accountID)
	}
}

// detachUnloaded 为号池外的账户迁出（调用方持有 kernel.mu；账户目录完整、不在号池，本机的 epoch 表里还是 active）：账户没有载入，没有
// Worker 与进行中的请求，不用独占登记与排空。导出登记表（都在本机：迁入时导入的，或启动之前留下的）→ 账户包落盘 → 清掉迁出目录里同一
// epoch 上次中断留下的 → 目录移进 detached/<id>.<epoch>/dir（持有账户文件锁，见 MoveOutDirectory）→ 迁入中的记录删掉、与迁出相同的清理
// （cleanupDetached）→ epoch 表记 detached。目录移走之前任何一步失败都原样留在本机（报告失败，主控按迁出失败处理）；移走之后写 epoch 表
// 失败时报告 epochs，重放同一 epoch 时按落盘的包补记
func (admin *runtimeAdmin) detachUnloaded(kernel *clusterKernel, spec detachSpec, accountID string, now time.Time) (detachedAccount, string, error) {
	if admin.store.PrimaryDirectory() != kernel.authRoot {
		return detachedAccount{}, detachFailInternal, errors.New("集群：生成服务的账户目录与集群内核不一致")
	}
	directory := filepath.Join(kernel.authRoot, accountID)
	if err := clusterStep("detach-export"); err != nil {
		return detachedAccount{}, detachFailBundle, err
	}
	entries, err := admin.exportAccountRegistries(accountID, now)
	if err != nil {
		return detachedAccount{}, detachFailBundle, err
	}
	registries, err := encodeAccountRegistries(entries)
	if err != nil {
		return detachedAccount{}, detachFailBundle, fmt.Errorf("编码登记表: %w", err)
	}
	slot := kernel.detachedSlot(accountID, spec.Epoch)
	if _, err := cluster.EnsureDir(slot); err != nil {
		return detachedAccount{}, detachFailBundle, err
	}
	if err := clusterStep("detach-bundle"); err != nil {
		_ = os.Remove(slot)
		return detachedAccount{}, detachFailBundle, err
	}
	info, err := cluster.WriteBundle(filepath.Join(slot, clusterBundleFile), cluster.ExportSpec{
		AccountID: accountID, SourceNode: kernel.node, Epoch: spec.Epoch, AccountDir: directory,
		Registries: registries, WithCache: spec.WithCache, Now: now,
	})
	if err != nil {
		_ = os.Remove(slot)
		return detachedAccount{}, detachFailBundle, fmt.Errorf("写账户包: %w", err)
	}
	if err := clusterStep("detach-move"); err != nil {
		return detachedAccount{}, detachFailMove, err
	}
	warning := ""
	if cleared, err := kernel.clearSlotLeftovers(slot); err != nil {
		return detachedAccount{}, detachFailMove, err
	} else if cleared {
		warning = "迁出目录里有同一 epoch 上次中断留下的目录，已删掉，按本机的账户目录重新迁出"
	}
	moveErr := clusterResult("detach-move", admin.store.MoveOutDirectory(accountID, filepath.Join(slot, clusterMovedDir)))
	if !cluster.Moved(moveErr) {
		return detachedAccount{}, detachFailMove, moveErr
	}
	if moveErr != nil {
		warning = joinClusterWarning(warning, "账户目录已移进迁出目录，收尾没有完成："+kernel.errorText(moveErr))
	}
	admin.cleanupDetached(kernel, accountID)
	admin.requests.log("auth", "INFO", "账户已迁出 | 账户="+accountID+" | 目标="+spec.Target+" | 账户没有载入（号池外迁出）")
	if warning != "" {
		admin.requests.log("auth", "WARN", fmt.Sprintf("账户迁出有警告 | 账户=%s | 说明=%s", accountID, warning))
	}
	entry := cluster.EpochEntry{
		Epoch: spec.Epoch, State: cluster.EpochDetached, At: now, Target: spec.Target,
		Bundle: kernel.relative(info.Path), SHA256: info.SHA256, Size: info.Size,
	}
	err = clusterStep("detach-epochs")
	if err == nil {
		err = kernel.epochs.Apply(map[string]*cluster.EpochEntry{accountID: &entry}, now)
	}
	if err != nil {
		return detachedAccount{}, detachFailEpochs, err
	}
	return detachedAccount{ID: accountID, Epoch: spec.Epoch, Bundle: info.Path, SHA256: info.SHA256, Size: info.Size}, "", nil
}

// cleanupDetached 为已经迁出（账户目录已移进迁出目录）、却没有经过号池移出路径的账户补做本机的清理（号池外迁出与重放时补记的迁出；号池里的
// 迁出由 removeAccountWith 与 forgetAccountRegistries 完成，这里是同一组、都是幂等的）：迁入中的记录删掉，释放固定位置（原因“账户已迁出”），
// 删掉各登记表里的条目（forgetAccountRegistries：固定条目与会话、403 与档位、组织停用、需要登录、停用原因、处理记录、模型目录、坏号、Drive
// 等；整批迁出结束后各表写一次），再删 Worker 配置与公共头（号池外的账户通常没有，不在时的错误不管）
func (admin *runtimeAdmin) cleanupDetached(kernel *clusterKernel, accountID string) {
	kernel.attaching.Delete(accountID)
	admin.ipPool().releaseFixed(accountID, "账户已迁出")
	admin.forgetAccountRegistries(accountID)
	_ = admin.workers.Remove(accountID)
	_ = admin.headers.Remove(accountID)
}

// clearSlotLeftovers 删掉迁出目录 slot 里同一 epoch 上次中断留下的移走目录（dir）与跨设备复制的临时目录（.tmp-dir-*），返回是否删了；
// 迁出目录不存在或没有这些时什么也不做。只在本机的账户目录是权威副本时调用（账户已独占且仍在号池，或号池外迁出、目录还在账户目录里）
func (kernel *clusterKernel) clearSlotLeftovers(slot string) (bool, error) {
	entries, err := os.ReadDir(slot)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读取迁出目录: %w", err)
	}
	cleared := false
	for _, entry := range entries {
		name := entry.Name()
		if name != clusterMovedDir && !strings.HasPrefix(name, ".tmp-"+clusterMovedDir+"-") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(slot, name)); err != nil {
			return cleared, fmt.Errorf("删除迁出目录里上次留下的 %s: %w", name, err)
		}
		cleared = true
	}
	if cleared {
		return true, cluster.SyncDir(slot)
	}
	return false, nil
}

// joinClusterWarning 拼接警告说明
func joinClusterWarning(previous, next string) string {
	if previous == "" {
		return next
	}
	return previous + "；" + next
}

// sortDetachOutcome 按账户 ID 排序迁出结果的各列表
func sortDetachOutcome(outcome *detachOutcome) {
	sort.Slice(outcome.Detached, func(left, right int) bool { return outcome.Detached[left].ID < outcome.Detached[right].ID })
	sort.Strings(outcome.Busy)
	sort.Strings(outcome.Missing)
	sort.Slice(outcome.Failed, func(left, right int) bool { return outcome.Failed[left].ID < outcome.Failed[right].ID })
}

// migrateRemoval 返回迁出的移出方式（removeAccountWith）：停止起因“迁出”；目录的处理为打包落盘再移进迁出目录（packAccount）；
// 释放固定位置的原因“账户已迁出”；成功写“账户已迁出 | 账户=… | 目标=…”
func (admin *runtimeAdmin) migrateRemoval(kernel *clusterKernel, spec detachSpec, job *detachJob, now time.Time) accountRemoval {
	target := spec.Target
	return accountRemoval{
		stopCause: workerStopMigrate,
		directory: func(account *aistudio.Account) error {
			return admin.packAccount(kernel, spec, job, account, now)
		},
		releaseReason: "账户已迁出",
		finished:      func(label string) string { return "账户已迁出 | 账户=" + label + " | 目标=" + target },
	}
}

// packAccount 为迁出回调里的目录处理（Worker 已关；账户独占、运行状态已锁定、账户仍在号池）：关 Worker 时写回的 Cookie 写盘 → 导出登记表
// （K2）→ 账户包写到 detached/<id>.<epoch>/bundle.tar.gz 并 fsync → 清掉同一位置上次同一 epoch 中断留下的移走目录 → 目录移到同一位置的
// dir/。打包或移目录失败时返回错误，账户留在号池（removeExclusive 撤销独占）；目录已经移走、只是之后的收尾没有完成（同步目录失败、跨设备
// 时隐藏起来的原目录没删干净，见 cluster.Moved）时按成功处理，记一条警告
func (admin *runtimeAdmin) packAccount(kernel *clusterKernel, spec detachSpec, job *detachJob, account *aistudio.Account, now time.Time) error {
	job.reason = detachFailBundle
	// removeExclusive 在回调之前已写出一次暂存的 Cookie；关闭 Worker 时又写回的这里再写出，包里是最新的认证文件
	if err := admin.pool.FlushDeferredStorage(account.ID); err != nil {
		return fmt.Errorf("写出暂存的认证 Cookie: %w", err)
	}
	if err := clusterStep("detach-export"); err != nil {
		return err
	}
	entries, err := admin.exportAccountRegistries(account.ID, now)
	if err != nil {
		return err
	}
	registries, err := encodeAccountRegistries(entries)
	if err != nil {
		return fmt.Errorf("编码登记表: %w", err)
	}
	slot := kernel.detachedSlot(account.ID, spec.Epoch)
	if _, err := cluster.EnsureDir(slot); err != nil {
		return err
	}
	if err := clusterStep("detach-bundle"); err != nil {
		_ = os.Remove(slot)
		return err
	}
	info, err := cluster.WriteBundle(filepath.Join(slot, clusterBundleFile), cluster.ExportSpec{
		AccountID: account.ID, SourceNode: kernel.node, Epoch: spec.Epoch, AccountDir: account.Directory,
		Registries: registries, WithCache: spec.WithCache, Now: now,
	})
	if err != nil {
		// 空的迁出目录删掉（同一 epoch 之前写过的包还在时删不掉，留着由重放覆盖）
		_ = os.Remove(slot)
		return fmt.Errorf("写账户包: %w", err)
	}
	job.reason = detachFailMove
	if err := clusterStep("detach-move"); err != nil {
		return err
	}
	// 同一 epoch 上次中断留下的移走目录（跨设备复制到位、原目录还没移开时被强杀，重启后账户照常载入）：此刻账户已独占、仍在号池，本机的
	// 账户目录才是权威副本，先删掉留下的再移（否则同一 epoch 的重放每次都因目标已存在失败）
	if cleared, err := kernel.clearSlotLeftovers(slot); err != nil {
		return err
	} else if cleared {
		job.warning = joinClusterWarning(job.warning, "迁出目录里有同一 epoch 上次中断留下的目录，已删掉，按本机的账户目录重新迁出")
	}
	moveErr := clusterResult("detach-move", admin.store.MoveOut(account, filepath.Join(slot, clusterMovedDir)))
	if !cluster.Moved(moveErr) {
		return moveErr
	}
	if moveErr != nil {
		job.warning = joinClusterWarning(job.warning, "账户目录已移进迁出目录，收尾没有完成："+kernel.errorText(moveErr))
	}
	job.reason = ""
	job.bundle = info
	return nil
}

// replayDetached 为同一 epoch 重放的迁出：返回 epoch 表记下的账户包（核对文件仍在、校验和与记录相同）
func (kernel *clusterKernel) replayDetached(accountID string, local cluster.EpochEntry) (detachedAccount, error) {
	path := filepath.Join(kernel.dir, filepath.FromSlash(local.Bundle))
	if relative, err := filepath.Rel(kernel.dir, path); err != nil || relative == "." || strings.HasPrefix(relative, "..") {
		return detachedAccount{}, errors.New("epoch 表里账户包的路径不在集群目录下")
	}
	sum, size, err := cluster.FileSHA256(path)
	if err != nil {
		return detachedAccount{}, fmt.Errorf("迁出的账户包已不在: %w", err)
	}
	if sum != local.SHA256 {
		return detachedAccount{}, errors.New("迁出的账户包与 epoch 表记录的校验和不符")
	}
	return detachedAccount{ID: accountID, Epoch: local.Epoch, Bundle: path, SHA256: sum, Size: size}, nil
}

// recoverDetached 为号池里没有的账户找崩溃前已经迁出、还没记进 epoch 表的包：detached/<id>.<epoch>/ 下包与移走的目录都在（只有包、
// 没有目录的是移目录失败、账户当时留在号池的，不算）且包校验得过时记进 epoch 表并返回 found；都没有时 found 为假。校验只读不写
// （cluster.VerifyBundle）：走到这里多半是上次写 epoch 表失败，最常见的原因正是磁盘满，解开到磁盘上校验会在同一处失败、把完好的包报成
// 校验不过。失败时 reason 为原因代码：包本身校验不过为 bundle，读包出错为 internal，写 epoch 表失败为 epochs（与迁出时相同，可以重放）
func (kernel *clusterKernel) recoverDetached(
	accountID string, epoch uint64, target string, now time.Time,
) (detached detachedAccount, found bool, reason string, err error) {
	slot := kernel.detachedSlot(accountID, epoch)
	bundlePath := filepath.Join(slot, clusterBundleFile)
	if info, err := os.Lstat(filepath.Join(slot, clusterMovedDir)); err != nil || !info.IsDir() {
		return detachedAccount{}, false, "", nil
	}
	if info, err := os.Lstat(bundlePath); err != nil || !info.Mode().IsRegular() {
		return detachedAccount{}, false, "", nil
	}
	info, err := cluster.VerifyBundle(bundlePath, cluster.Expect{AccountID: accountID, Epoch: epoch}, cluster.DefaultLimits(true))
	if errors.Is(err, cluster.ErrBundleInvalid) {
		return detachedAccount{}, false, detachFailBundle, fmt.Errorf("迁出目录里的账户包校验不过: %w", err)
	}
	if err != nil {
		return detachedAccount{}, false, detachFailInternal, fmt.Errorf("读取迁出目录里的账户包: %w", err)
	}
	entry := cluster.EpochEntry{
		Epoch: epoch, State: cluster.EpochDetached, At: now, Target: target,
		Bundle: kernel.relative(bundlePath), SHA256: info.SHA256, Size: info.Size,
	}
	if err := kernel.epochs.Apply(map[string]*cluster.EpochEntry{accountID: &entry}, now); err != nil {
		return detachedAccount{}, false, detachFailEpochs, err
	}
	return detachedAccount{ID: accountID, Epoch: epoch, Bundle: bundlePath, SHA256: info.SHA256, Size: info.Size}, true, "", nil
}

// ---- 迁入 ----

// attachBundle 为迁入的一个账户包：调用方（C2 的 accounts/attach）已收下、写到本地的文件与它的 sha256（为空时不校验整个文件）
type attachBundle struct{ Path, SHA256 string }

// attachSpec 为一次迁入（主控下发）：Bundles 为账户 ID → 账户包；包文件由调用方在返回后删除
type attachSpec struct {
	MoveID       string
	Epoch        uint64
	AcquirePorts []int
	Source       string
	Bundles      map[string]attachBundle
}

// attachRejection 为迁入拒绝的一个账户：Reason 为原因代码（epoch_older、epoch_conflict、bad_bundle、disk_full、exists、leftover、busy、
// egress、internal），Error 为说明
type attachRejection struct {
	ID, Reason, Error string
}

// attachOutcome 为迁入的结果（各列表按账户 ID 排序）：Already 为同一 epoch 重放、已在账户池的；Pending 为已放进账户目录、载入失败，
// 等目录扫描补完的（归属已转到本机）
type attachOutcome struct {
	Attached, Already, Pending []string
	Rejected                   []attachRejection
}

// attachJob 为一个已解包校验、等待迁入的账户
type attachJob struct {
	accountID string
	extracted cluster.Extracted
	entries   accountRegistries
}

// attachAccounts 迁入（步骤见文件开头）：各账户互不影响，结果按账户分别报告；返回错误只在请求本身无效（epoch 为 0、账户目录与内核不一致）时
func (admin *runtimeAdmin) attachAccounts(ctx context.Context, kernel *clusterKernel, spec attachSpec) (attachOutcome, error) {
	var outcome attachOutcome
	if kernel == nil {
		return outcome, errors.New("集群内核未初始化")
	}
	if spec.Epoch == 0 {
		return outcome, errors.New("迁入的 epoch 必须大于 0")
	}
	kernel.mu.Lock()
	defer kernel.mu.Unlock()
	if admin.store.PrimaryDirectory() != kernel.authRoot {
		return outcome, errors.New("集群：生成服务的账户目录与集群内核不一致")
	}
	now := kernel.now()
	source := strings.TrimSpace(spec.Source)
	if source == "" {
		source = clusterUnknownSource
	}
	reject := func(accountID, reason string, err error) {
		outcome.Rejected = append(outcome.Rejected, attachRejection{ID: accountID, Reason: reason, Error: kernel.errorText(err)})
		admin.requests.log("auth", "WARN", fmt.Sprintf(
			"账户迁入被拒绝 | 账户=%s | 来源=%s | epoch=%d | 原因=%s | 错误=%s", accountID, source, spec.Epoch, reason, kernel.errorText(err),
		))
	}
	ids := make([]string, 0, len(spec.Bundles))
	for accountID := range spec.Bundles {
		ids = append(ids, accountID)
	}
	sort.Strings(ids)
	// loaded 为载入了的账户：之后按启动的同一规则排模型目录同步（见 queueAttachedCatalogs）
	var loaded []string
	jobs := make([]*attachJob, 0, len(ids))
	for _, accountID := range ids {
		if err := cluster.ValidAccountID(accountID); err != nil {
			reject(accountID, attachBadBundle, err)
			continue
		}
		local, hasLocal := kernel.epochs.Get(accountID)
		_, inPool := admin.pool.StatusOf(accountID)
		switch {
		case hasLocal && local.Epoch > spec.Epoch:
			reject(accountID, attachEpochOlder, fmt.Errorf("本机记录的 epoch %d 比 %d 新", local.Epoch, spec.Epoch))
			continue
		case hasLocal && local.Epoch == spec.Epoch && local.State == cluster.EpochDetached:
			reject(accountID, attachEpochConflict, fmt.Errorf("本机已迁出过 epoch %d", spec.Epoch))
			continue
		case hasLocal && local.Epoch == spec.Epoch && inPool:
			outcome.Already = append(outcome.Already, accountID)
			continue
		case hasLocal && local.Epoch == spec.Epoch:
			// 同一 epoch 重放、还不在账户池：已改名到位或已提交在 .incoming 的补完；两处都没有时按包重新迁入
			if handled, err := admin.resumeAttach(ctx, kernel, accountID, local.Epoch, source, now); handled {
				if err != nil {
					outcome.Pending = append(outcome.Pending, accountID)
				} else {
					outcome.Attached = append(outcome.Attached, accountID)
					loaded = append(loaded, accountID)
				}
				continue
			}
		case inPool:
			reject(accountID, attachExists, errors.New("本机账户池里已有这个账户（epoch 记录更旧或没有）"))
			continue
		}
		if err := admin.store.CheckMoveIn(accountID); err != nil {
			reject(accountID, moveInReason(err), err)
			continue
		}
		job, reason, err := kernel.extractAttach(accountID, spec)
		if err != nil {
			reject(accountID, reason, err)
			continue
		}
		jobs = append(jobs, job)
	}
	if len(jobs) > 0 {
		// 端口加进 owned（迁入的固定条目要求端口归本机）；本次新加的在一个账户都没迁入成功时撤回（K14）
		var added []int
		var err error
		if len(spec.AcquirePorts) > 0 {
			added, err = admin.ipPool().acquireClusterPorts(spec.AcquirePorts)
		}
		if err != nil {
			for _, job := range jobs {
				_ = os.RemoveAll(job.extracted.Dir)
				reject(job.accountID, attachEgress, fmt.Errorf("端口加进本机: %w", err))
			}
			jobs = nil
		}
		for start := 0; start < len(jobs); start += clusterAttachBatch {
			for _, result := range admin.attachBatch(ctx, kernel, spec, source, jobs[start:min(start+clusterAttachBatch, len(jobs))], now) {
				switch result.code {
				case attachResultAttached:
					outcome.Attached = append(outcome.Attached, result.accountID)
					loaded = append(loaded, result.accountID)
				case attachResultPending:
					outcome.Pending = append(outcome.Pending, result.accountID)
				default:
					reject(result.accountID, result.code, result.err)
				}
			}
		}
		if len(outcome.Attached)+len(outcome.Already)+len(outcome.Pending) == 0 {
			// 端口上已有本机账户的固定条目（例如迁入期间新建、被分配到这个刚归本机的端口的）时不撤回，见 dropClusterPorts
			admin.ipPool().dropClusterPorts(added)
		}
	}
	if len(loaded) > 0 {
		admin.syncModelCache()
		admin.queueAttachedCatalogs(loaded)
	}
	sort.Strings(outcome.Attached)
	sort.Strings(outcome.Already)
	sort.Strings(outcome.Pending)
	sort.Slice(outcome.Rejected, func(left, right int) bool { return outcome.Rejected[left].ID < outcome.Rejected[right].ID })
	return outcome, nil
}

// 迁入一个账户的结果（attachResult.code）：成功、等扫描补完，其余为拒绝的原因代码
const (
	attachResultAttached = "attached"
	attachResultPending  = "pending"
)

// attachResult 为 attachBatch 里一个账户的结果：code 为 attachResultAttached、attachResultPending 或拒绝的原因代码（err 为说明）
type attachResult struct {
	accountID, code string
	err             error
}

// queueAttachedCatalogs 迁入的账户进账户池之后，模型目录同步按启动的同一规则排进后台（迁入等于一次原地重启，见 catalogSyncer.queueAccounts）：
// 可以同步的（启用且就绪、忙碌或冷却）补缺失或过期的任务，受后台同步的速率与暂停约束、不清账户的全局冷却；需要登录、停用等的不排，组织停用
// 的只排长间隔复查。不立即联网同步（原先包里没有目录的启用账户走管理操作的同步：不看调度状态、成功时清掉全局冷却，浏览器判定的需要重新登录
// 被这次同步的 401 改写成接口证据的停放疑似、撤下保持，组织停用的提前复查）
func (admin *runtimeAdmin) queueAttachedCatalogs(accountIDs []string) {
	if admin.service == nil || len(accountIDs) == 0 {
		return
	}
	admin.service.catalogSync.queueAccounts(accountIDs)
}

// extractAttach 解包校验一个账户包到 auth/.incoming 下的临时目录并解码其中的登记表；失败时返回拒绝的原因代码，不留任何东西
func (kernel *clusterKernel) extractAttach(accountID string, spec attachSpec) (*attachJob, string, error) {
	bundle := spec.Bundles[accountID]
	// 账户根目录不存在时与新建账户一样建成 0755，迁入目录 0700
	if err := os.MkdirAll(kernel.authRoot, 0o755); err != nil {
		return nil, diskReason(err), fmt.Errorf("创建账户目录: %w", err)
	}
	if _, err := cluster.EnsureDir(kernel.incomingRoot()); err != nil {
		return nil, diskReason(err), err
	}
	extracted, err := cluster.ExtractBundle(bundle.Path, cluster.Expect{AccountID: accountID, Epoch: spec.Epoch, SHA256: bundle.SHA256},
		kernel.incomingRoot(), cluster.DefaultLimits(true))
	if err != nil {
		if errors.Is(err, cluster.ErrBundleInvalid) {
			return nil, attachBadBundle, err
		}
		return nil, diskReason(err), err
	}
	entries, err := decodeAccountRegistries(extracted.Registries)
	if err != nil {
		_ = os.RemoveAll(extracted.Dir)
		return nil, attachBadBundle, err
	}
	return &attachJob{accountID: accountID, extracted: extracted, entries: entries}, "", nil
}

// diskReason 为本机写入失败的原因代码：磁盘满为 disk_full，其余为 internal
func diskReason(err error) string {
	if errors.Is(err, syscall.ENOSPC) {
		return attachDiskFull
	}
	return attachInternal
}

// moveInReason 为改名到位（MoveIn、CheckMoveIn）失败的原因代码
func moveInReason(err error) string {
	var leftover *aistudio.AccountDirectoryLeftoverError
	switch {
	case errors.Is(err, aistudio.ErrAccountExists):
		return attachExists
	case errors.As(err, &leftover):
		return attachLeftover
	case errors.Is(err, aistudio.ErrAccountLeased):
		return attachBusy
	}
	return diskReason(err)
}

// attachState 为迁入中的一个账户（prepareAttach 之后）：迁入目录、持有的账户文件锁、迁入之前本机的 epoch 记录与导入的登记表
type attachState struct {
	accountID, incoming string
	lease               *aistudio.MoveInLease
	previous            cluster.EpochEntry
	hadPrevious         bool
	// importStarted 为已经开始导入登记表，wroteEpochs 为提交时写了这个账户的 epoch 记录（撤销时据此删登记、恢复 epoch 记录）
	importStarted, wroteEpochs bool
	imported                   registryImport
}

// attachBatch 迁入一批已解包校验的账户（不超过 clusterAttachBatch 个），三步：
//  1. 逐个 prepareAttach：解开的目录改名为 .incoming/<id>.<epoch>，取得账户文件锁并复查同名账户，导入登记表（只改内存）；
//  2. 整批 commitAttach：必须落盘的登记各表写一次、同步目录，epoch 表一次记下整批的 active——这是提交点，之前任何一步失败都整批撤销
//     （登记表删掉并立即写盘、删掉迁入目录、释放锁），按本机写入失败拒绝；
//  3. 逐个 finishAttach：改名到位、释放锁、载入。
//
// 原先逐个账户整表重写各登记表与 epoch 表，耗时随“账户数 × 登记表大小”增长（账户上千时以分钟计），全程持有内核的锁。返回各账户的结果
func (admin *runtimeAdmin) attachBatch(
	ctx context.Context, kernel *clusterKernel, spec attachSpec, source string, jobs []*attachJob, now time.Time,
) []attachResult {
	results := make([]attachResult, 0, len(jobs))
	states := make([]*attachState, 0, len(jobs))
	for _, job := range jobs {
		state, code, err := admin.prepareAttach(kernel, spec, source, job, now)
		if err != nil {
			results = append(results, attachResult{accountID: job.accountID, code: code, err: err})
			continue
		}
		states = append(states, state)
	}
	if len(states) == 0 {
		return results
	}
	if code, err := admin.commitAttach(kernel, spec, states, now); err != nil {
		for _, state := range states {
			admin.rollbackAttach(kernel, state, now)
			results = append(results, attachResult{accountID: state.accountID, code: code, err: err})
		}
		admin.flushAccountRegistries()
		return results
	}
	for _, state := range states {
		code, err := admin.finishAttach(ctx, kernel, spec, source, state, now)
		results = append(results, attachResult{accountID: state.accountID, code: code, err: err})
	}
	return results
}

// prepareAttach 为迁入一个账户的第一步（attachBatch）：改名为 .incoming/<id>.<epoch> → 取得账户文件锁（AcquireMoveIn，与新建账户同一把，
// 一直持有到改名到位：同一邮箱的并发新建在登记被改写之前就失败，撤销也就不会删掉新建账户的登记）并复查同名账户 → 删掉认证文件状态记录里的
// 同 ID 条目（K9 防御）→ 导入登记表（stageAccountRegistries：只改内存，整批提交时写盘）。失败时撤销这一步做过的（改过的登记表立即写盘），
// 返回拒绝的原因代码
func (admin *runtimeAdmin) prepareAttach(
	kernel *clusterKernel, spec attachSpec, source string, job *attachJob, now time.Time,
) (*attachState, string, error) {
	accountID := job.accountID
	state := &attachState{accountID: accountID, incoming: kernel.incomingPath(accountID, spec.Epoch)}
	// 上次没做完的同名迁入目录（崩溃、或撤销时没删掉）先删掉，再把解开的临时目录改名过去
	_ = os.RemoveAll(state.incoming)
	if err := os.Rename(job.extracted.Dir, state.incoming); err != nil {
		_ = os.RemoveAll(job.extracted.Dir)
		return nil, diskReason(err), fmt.Errorf("迁入目录改名: %w", err)
	}
	kernel.attaching.Store(accountID, &clusterAttaching{stage: attachImporting, epoch: spec.Epoch, source: source})
	state.previous, state.hadPrevious = kernel.epochs.Get(accountID)
	fail := func(code string, err error) (*attachState, string, error) {
		admin.rollbackAttach(kernel, state, now)
		if state.importStarted {
			admin.flushAccountRegistries()
		}
		return nil, code, err
	}
	err := clusterStep("attach-lease")
	if err == nil {
		state.lease, err = admin.store.AcquireMoveIn(accountID)
	}
	if err != nil {
		return fail(moveInReason(err), err)
	}
	// 取锁之前同一邮箱可能刚新建完成（已进账户池、已归还锁）或同名路径刚出现：这时什么登记都还没动，直接拒绝
	if _, inPool := admin.pool.StatusOf(accountID); inPool {
		return fail(attachExists, errors.New("本机账户池里已有这个账户"))
	}
	if err := state.lease.Check(); err != nil {
		return fail(moveInReason(err), err)
	}
	// 认证文件状态记录（auth-files.json）在运行中本来不存在；有同 ID 的旧条目时删掉，免得下次启动把迁入的认证文件当成服务停止期间重新上传
	if err := dropAuthFileStamp(authFileStampsPath(), accountID); err != nil {
		admin.requests.log("auth", "WARN", fmt.Sprintf("迁入时更新认证文件状态记录失败 | 账户=%s | 错误=%s", accountID, kernel.errorText(err)))
	}
	if err := clusterStep("attach-registries"); err != nil {
		return fail(attachInternal, err)
	}
	state.importStarted = true
	imported, err := admin.stageAccountRegistries(accountID, job.entries, now)
	if err != nil {
		var importErr *registryImportError
		if errors.As(err, &importErr) && importErr.Registry == "egress" {
			return fail(attachEgress, err)
		}
		return fail(attachBadBundle, err)
	}
	for _, warning := range imported.warnings {
		admin.requests.log("auth", "WARN", fmt.Sprintf("迁入时缓存项没有导入，之后按需重建 | 账户=%s | 说明=%s", accountID, warning))
	}
	state.imported = imported
	return state, "", nil
}

// commitAttach 为迁入一批账户的提交（attachBatch）：必须落盘的登记各表写一次（persistImportedRegistries）→ 同步迁入目录、账户目录与 IP 池
// 记录所在的目录（syncAttachDurable）→ epoch 表一次记下整批的 active（提交点）。任何一步失败返回原因代码（本机写入失败：磁盘满为
// disk_full，其余为 internal），由调用方整批撤销
func (admin *runtimeAdmin) commitAttach(kernel *clusterKernel, spec attachSpec, states []*attachState, now time.Time) (string, error) {
	warnings, err := admin.persistImportedRegistries()
	if err != nil {
		return diskReason(err), err
	}
	for _, warning := range warnings {
		admin.requests.log("auth", "WARN", "迁入时"+warning)
	}
	if err := admin.syncAttachDurable(kernel); err != nil {
		return diskReason(err), fmt.Errorf("同步迁入目录与登记表: %w", err)
	}
	changes := make(map[string]*cluster.EpochEntry, len(states))
	for _, state := range states {
		if !state.hadPrevious || state.previous.State != cluster.EpochActive || state.previous.Epoch != spec.Epoch {
			changes[state.accountID] = &cluster.EpochEntry{Epoch: spec.Epoch, State: cluster.EpochActive, At: now}
		}
	}
	err = clusterStep("attach-epochs")
	if err == nil {
		err = kernel.epochs.Apply(changes, now)
	}
	if err != nil {
		return diskReason(err), fmt.Errorf("记录 epoch: %w", err)
	}
	for _, state := range states {
		state.wroteEpochs = changes[state.accountID] != nil
	}
	return "", nil
}

// clusterSyncDir 为同步目录（cluster.SyncDir）；只给测试替换（记下提交之前同步了哪些目录、注入同步失败）
var clusterSyncDir = cluster.SyncDir

// syncAttachDurable 同步迁入目录（auth/.incoming：解开的目录改名进来）、账户目录（403、组织停用、需要登录、停用原因与新账户处理记录都在
// 这里）与 IP 池记录、固定表所在的目录（还没建出来的跳过：里面没写过东西）：原子写只 fsync 了文件，改名的目录项要同步所在目录才落盘。账户
// 目录与 runtime/cluster 可以不在同一个文件系统上（N18），epoch 表所在卷的 fsync 约束不了账户目录卷：不先同步，掉电后可能 epoch 表已提交、
// 迁入目录与登记表却回到迁入之前（recoverIncoming 会把已提交的迁入当成解包一半删掉，随包带来的 403、需要登录与处理记录也丢了）
func (admin *runtimeAdmin) syncAttachDurable(kernel *clusterKernel) error {
	directories := []string{kernel.incomingRoot(), kernel.authRoot}
	for _, directory := range admin.ipPool().storageDirs() {
		if !slices.Contains(directories, directory) {
			directories = append(directories, directory)
		}
	}
	var errs []error
	for _, directory := range directories {
		if err := clusterSyncDir(directory); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// finishAttach 为迁入一个账户的最后一步（整批提交之后）：改名到位（MoveIn：与同名账户并发新建同一套规则，不覆盖）→ 释放账户文件锁 → 载入。
// 改名失败时撤销这个账户（登记表删掉并立即写盘、epoch 表恢复原样、删掉迁入目录），返回拒绝的原因代码；改名已经完成、只是之后同步目录或释放
// 锁失败的按改名到位继续，记一行 WARN；载入失败的返回 pending（归属已转到本机，等目录扫描补完）
func (admin *runtimeAdmin) finishAttach(
	ctx context.Context, kernel *clusterKernel, spec attachSpec, source string, state *attachState, now time.Time,
) (string, error) {
	accountID := state.accountID
	kernel.attaching.Store(accountID, &clusterAttaching{stage: attachLoading, epoch: spec.Epoch, source: source, imported: state.imported})
	err := clusterStep("attach-move")
	if err == nil {
		err = clusterResult("attach-move", state.lease.MoveIn(state.incoming))
	}
	if !cluster.Moved(err) {
		admin.rollbackAttach(kernel, state, now)
		admin.flushAccountRegistries()
		return moveInReason(err), err
	}
	// 已改名到位：释放账户文件锁（载入时停用原因不全的账户要写 account.json，会再取这把锁）；同名账户之后再新建按已存在报错
	if after := cluster.AfterMove(err, state.lease.Release()); after != nil {
		admin.requests.log("auth", "WARN", fmt.Sprintf("账户已迁入账户目录，收尾没有完成 | 账户=%s | 错误=%s", accountID, kernel.errorText(after)))
	}
	directory := filepath.Join(kernel.authRoot, accountID)
	err = clusterStep("attach-load")
	if err == nil {
		_, _, err = admin.loadAttachedAccount(ctx, accountID, directory, &state.imported, source, spec.Epoch, now)
	}
	if err != nil {
		kernel.attaching.Store(accountID, &clusterAttaching{stage: attachPending, epoch: spec.Epoch, source: source, imported: state.imported})
		admin.requests.log("auth", "WARN", fmt.Sprintf(
			"账户已迁入账户目录，载入失败，等目录扫描补完 | 账户=%s | 来源=%s | epoch=%d | 错误=%s", accountID, source, spec.Epoch, kernel.errorText(err),
		))
		return attachResultPending, nil
	}
	kernel.attaching.Delete(accountID)
	return attachResultAttached, nil
}

// rollbackAttach 撤销迁入中的一个账户（改名到位之前的失败）：删掉这次写进各登记表的（不立即写盘，调用方随后写一次；同 ID 的账户已在账户池时
// 不删），epoch 表恢复原样，删掉迁入目录，释放账户文件锁
func (admin *runtimeAdmin) rollbackAttach(kernel *clusterKernel, state *attachState, now time.Time) {
	accountID := state.accountID
	if state.importStarted {
		if _, inPool := admin.pool.StatusOf(accountID); inPool {
			// 防御（持有账户文件锁时不会发生）：同 ID 的账户已经在账户池，这些登记已经属于它，不删
			admin.requests.log("auth", "WARN", "迁入回滚时同 ID 的账户已在账户池，不删它的登记 | 账户="+accountID)
		} else {
			admin.forgetAccountRegistries(accountID)
		}
	}
	if state.wroteEpochs {
		restore := map[string]*cluster.EpochEntry{accountID: nil}
		if state.hadPrevious {
			restore[accountID] = &state.previous
		}
		if err := kernel.epochs.Apply(restore, now); err != nil {
			admin.requests.log("auth", "WARN", fmt.Sprintf("迁入回滚时恢复 epoch 记录失败 | 账户=%s | 错误=%s", accountID, kernel.errorText(err)))
		}
		state.wroteEpochs = false
	}
	_ = os.RemoveAll(state.incoming)
	kernel.attaching.Delete(accountID)
	if err := state.lease.Release(); err != nil {
		admin.requests.log("auth", "WARN", fmt.Sprintf("迁入回滚时释放账户文件锁失败 | 账户=%s | 错误=%s", accountID, kernel.errorText(err)))
	}
}

// resumeAttach 为同一 epoch 的迁入重放、账户还不在账户池时补完：账户目录里已有（改名到位、载入失败）的直接载入；.incoming 里有已提交的
// （epoch 表已是 active）先改名到位再载入。handled 为假时两处都没有，由调用方按包重新迁入；改名或载入失败时 err 不为 nil（等下次重放或
// 目录扫描补完）。载入了的由调用方排模型目录同步（queueAttachedCatalogs）
func (admin *runtimeAdmin) resumeAttach(
	ctx context.Context, kernel *clusterKernel, accountID string, epoch uint64, source string, now time.Time,
) (handled bool, err error) {
	directory := filepath.Join(kernel.authRoot, accountID)
	if !clusterAccountComplete(directory) {
		incoming := kernel.incomingPath(accountID, epoch)
		if !clusterAccountComplete(incoming) {
			return false, nil
		}
		if err := admin.store.MoveIn(accountID, incoming); !cluster.Moved(err) {
			admin.requests.log("auth", "WARN", fmt.Sprintf(
				"账户迁入补完时改名失败 | 账户=%s | epoch=%d | 错误=%s", accountID, epoch, kernel.errorText(err),
			))
			return true, err
		} else if err != nil {
			admin.requests.log("auth", "WARN", fmt.Sprintf("账户已迁入账户目录，收尾没有完成 | 账户=%s | 错误=%s", accountID, kernel.errorText(err)))
		}
	}
	imported, state := kernel.attachingImport(accountID)
	if state != nil && state.source != "" {
		source = state.source
	}
	if _, _, err := admin.loadAttachedAccount(ctx, accountID, directory, imported, source, epoch, now); err != nil {
		pending := &clusterAttaching{stage: attachPending, epoch: epoch, source: source}
		if imported != nil {
			pending.imported = *imported
		}
		kernel.attaching.Store(accountID, pending)
		admin.requests.log("auth", "WARN", fmt.Sprintf(
			"账户已迁入账户目录，载入失败，等目录扫描补完 | 账户=%s | 来源=%s | epoch=%d | 错误=%s", accountID, source, epoch, kernel.errorText(err),
		))
		return true, err
	}
	kernel.attaching.Delete(accountID)
	return true, nil
}

// attachingImport 返回迁入中的账户在 rename 之前导入的登记表内容（补完载入时施加）；没有时为 nil
func (kernel *clusterKernel) attachingImport(accountID string) (*registryImport, *clusterAttaching) {
	value, ok := kernel.attaching.Load(accountID)
	if !ok {
		return nil, nil
	}
	state := value.(*clusterAttaching)
	imported := state.imported
	return &imported, state
}

// clusterAccountComplete 判断目录是完整的账户目录（account.json 与认证文件都在）
func clusterAccountComplete(directory string) bool {
	for _, path := range []string{filepath.Join(directory, "account.json"), aistudio.StorageStatePath(directory)} {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// completeAttach 按迁入补完载入账户目录（入口守卫的 entryAttach：迁入时载入失败、等目录扫描补完的，或 epoch 表里 active 却不在账户池的）：
// 不按重新导入清除旧判定、不排队验证；迁入时导入的登记表内容还在内存时按它施加；模型目录同步按启动的规则排进后台（queueAttachedCatalogs）。
// 迁出、迁入或认领正在进行时不等（本轮跳过，下一轮再补），账户已在账户池时什么也不做。返回是否载入了
func (admin *runtimeAdmin) completeAttach(ctx context.Context, kernel *clusterKernel, accountID, directory string) (bool, error) {
	if !kernel.mu.TryLock() {
		return false, nil
	}
	defer kernel.mu.Unlock()
	if _, inPool := admin.pool.StatusOf(accountID); inPool {
		kernel.attaching.Delete(accountID)
		return false, nil
	}
	entry, ok := kernel.epochs.Get(accountID)
	if !ok || entry.State != cluster.EpochActive {
		// 判定之后被迁出或认领移走：迁入中的记录已经过时、删掉，下一轮扫描按此刻的 epoch 表重新判定（移进暂存）
		kernel.attaching.Delete(accountID)
		return false, nil
	}
	imported, state := kernel.attachingImport(accountID)
	source := clusterUnknownSource
	if state != nil && state.source != "" {
		source = state.source
	}
	if _, _, err := admin.loadAttachedAccount(ctx, accountID, directory, imported, source, entry.Epoch, kernel.now()); err != nil {
		return false, err
	}
	kernel.attaching.Delete(accountID)
	admin.queueAttachedCatalogs([]string{accountID})
	return true, nil
}

// loadAttachedAccount 载入迁入的账户目录并加入账户池：账户默认启用（停用原因已在 rename 之前导入，手动停用的保持停用，K7）、设备绑定会话
// 的提示与目录扫描相同；registerExistingAccount 之后按导入的登记表施加只在启动时施加的状态（imported 为 nil 时不施加），写“账户已迁入”。
// 不按重新导入清除 403 与组织停用、不排队验证、不联网同步模型目录（K3；调用方按启动的规则排后台同步，见 queueAttachedCatalogs）
func (admin *runtimeAdmin) loadAttachedAccount(
	ctx context.Context, accountID, directory string, imported *registryImport, source string, epoch uint64, now time.Time,
) (*aistudio.Account, importApplied, error) {
	account, err := admin.store.LoadDirectory(directory)
	if err != nil {
		return nil, importApplied{}, err
	}
	if account.ID != accountID {
		return nil, importApplied{}, fmt.Errorf("账户目录载入的账户 %s 不是 %s", account.ID, accountID)
	}
	enableUnmarkedAccounts([]*aistudio.Account{account}, admin.requests, "迁入时")
	logDeviceBoundSessions(admin.requests, []*aistudio.Account{account}, "迁入时")
	if err := admin.registerExistingAccount(ctx, account); err != nil {
		return nil, importApplied{}, err
	}
	var applied importApplied
	if imported != nil {
		applied = admin.applyImportedAccount(accountID, *imported, now)
	}
	label := strings.TrimSpace(account.Config.Label)
	if label == "" {
		label = accountID
	}
	message := fmt.Sprintf("账户已迁入 | 账户=%s | 来源=%s | epoch=%d", label, source, epoch)
	if applied.Levels > 0 {
		message += fmt.Sprintf(" | 403 档位=%d", applied.Levels)
	}
	if applied.Relogin {
		message += " | 登录签名与登记时不同，已按认证文件更新清除旧判定并加入验证"
	}
	if !account.Config.Enabled {
		message += " | 账户是手动停用的，保持停用"
	}
	admin.requests.log("auth", "INFO", message)
	return account, applied, nil
}

// ---- 认领对账与崩溃恢复 ----

// reconcileResult 为认领对账的结果（各列表按账户 ID 排序）：Kept 保留，Staled 移进 stale，Ahead 本机的 epoch 比主控的新（保留，由主控决定），
// Missing 分配给本机却没有（含刚移进 stale 的），Recovered 为补完的上次没做完的迁入，Discarded 为丢弃的上次没提交的迁入
type reconcileResult struct {
	Kept, Staled, Ahead, Missing, Recovered, Discarded []string
}

// reconcileAssignment 为认领对账的文件层面（C2 接到认领接口：节点还是惰性实例、真实账户目录的实例还没装配时调用；运行中的差异按迁出处理）：
// assigned 为主控期望本机拥有的 {账户 ID: epoch}，pool 为进程级 IP 池（认领时已经存在；可以为 nil：只动文件）。先处理上次没做完的迁入
// （recoverIncoming：已提交的改名到位，没提交的丢弃），再逐个比对账户目录里的账户与 epoch 表：
//   - 归属与 epoch 都对上：保留；本机的 epoch 比主控的大：保留并报告（Ahead）；
//   - 不归本机或本机的 epoch 更小（含没有记录、迁入之前就在的目录）：不联系上游，移进 runtime/cluster/stale/<id>.<本地epoch>/（目录的修改
//     时间改为移走的时刻，保留期从这时算），写一行 WARN，epoch 表里的 active 记录删掉；分配给本机的同时报告缺失（主控用镜像补推）；
//   - 分配给本机但账户目录里没有：报告缺失。
//
// epoch 表里 active、目录却不在、也不再分配给本机的记录删掉；detached 记录保留（迁出的包还能重放，按保留期清理）。pool 不为 nil 时，丢弃的
// 没提交的迁入（迁入在提交之前已把固定条目写进固定表并落盘）与认领时移走的账户的固定条目在这里释放（原因“迁入未完成”“认领时移走”，K17）：
// 调用方（handleClaim）在这之后才 setClusterPorts，端口收回时不会把这些不在本机的账户算进端口上的固定账户数，上报给主控的端口计数也不多算
func reconcileAssignment(
	kernel *clusterKernel, pool *proxyPool, assigned map[string]uint64, now time.Time, log func(level, message string),
) (reconcileResult, error) {
	var result reconcileResult
	if kernel == nil {
		return result, errors.New("集群内核未初始化")
	}
	kernel.mu.Lock()
	defer kernel.mu.Unlock()
	recovered, discarded, err := kernel.recoverIncomingLocked(pool, log)
	if err != nil {
		return result, kernel.pathless(err)
	}
	result.Recovered, result.Discarded = recovered, discarded
	directories, err := aistudio.NewAccountStore(kernel.authRoot).DiscoverDirectories()
	if err != nil {
		return result, kernel.pathless(fmt.Errorf("扫描账户目录: %w", err))
	}
	present := make(map[string]bool, len(directories))
	changes := make(map[string]*cluster.EpochEntry)
	for _, directory := range directories {
		accountID := filepath.Base(directory)
		if filepath.Dir(directory) != kernel.authRoot {
			continue
		}
		present[accountID] = true
		want, isAssigned := assigned[accountID]
		local, hasLocal := kernel.epochs.Get(accountID)
		active := hasLocal && local.State == cluster.EpochActive
		switch {
		case isAssigned && active && local.Epoch == want:
			result.Kept = append(result.Kept, accountID)
			continue
		case isAssigned && active && local.Epoch > want:
			result.Ahead = append(result.Ahead, accountID)
			continue
		}
		localEpoch := uint64(0)
		if active {
			localEpoch = local.Epoch
			changes[accountID] = nil
		}
		target, err := kernel.moveToStale(directory, accountID, localEpoch, now)
		if !cluster.Moved(err) {
			return result, kernel.pathless(fmt.Errorf("移走不属于本机的账户目录 %s: %w", accountID, err))
		}
		// 迁入后载入失败、还记着迁入中的：目录已经移走，记录随之删掉（否则同名目录再出现时扫描守卫一直按迁入补完）
		kernel.attaching.Delete(accountID)
		result.Staled = append(result.Staled, accountID)
		if isAssigned {
			result.Missing = append(result.Missing, accountID)
		}
		if log != nil {
			log("WARN", fmt.Sprintf("集群：认领时移走不属于本机的账户 | 账户=%s | 本地 epoch=%d | 移到=%s", accountID, localEpoch, kernel.shown(target)))
			if err != nil {
				log("WARN", fmt.Sprintf("集群：认领时移走的账户目录收尾没有完成 | 账户=%s | 错误=%s", accountID, kernel.errorText(err)))
			}
		}
	}
	for accountID := range assigned {
		if !present[accountID] {
			result.Missing = append(result.Missing, accountID)
		}
	}
	for accountID, entry := range kernel.epochs.Snapshot() {
		if _, isAssigned := assigned[accountID]; entry.State == cluster.EpochActive && !present[accountID] && !isAssigned {
			changes[accountID] = nil
			kernel.attaching.Delete(accountID)
		}
	}
	if err := kernel.epochs.Apply(changes, now); err != nil {
		return result, kernel.pathless(err)
	}
	if pool != nil {
		releaseStaledEgress(pool, result.Staled)
	}
	for _, list := range [][]string{result.Kept, result.Staled, result.Ahead, result.Missing, result.Discarded} {
		sort.Strings(list)
	}
	return result, nil
}

// moveToStale 把账户目录移进 runtime/cluster/stale/<id>.<本地epoch>/（重名时加 -2、-3……；先改名，跨设备时复制、fsync、把原目录改成
// 隐藏名后删除），目录的修改时间改为 now（保留期从移走时算）。返回 nil 或 *cluster.MovedError（已经移走，只是之后同步目录或删除隐藏的
// 原目录没有完成，见 cluster.Moved）时返回移到的路径；其余错误时没有移走、原目录原样
func (kernel *clusterKernel) moveToStale(directory, accountID string, epoch uint64, now time.Time) (string, error) {
	return moveIntoStale(filepath.Join(kernel.dir, clusterStaleDir), directory, clusterSlotName(accountID, epoch), now)
}

// moveIntoStale 为 moveToStale 的实现（节点启动时清扫惰性账户目录同样用它，那时不打开内核）：parent 为 runtime/cluster/stale，
// base 为 <id>.<epoch>，重名时加 -2、-3……；返回值同 moveToStale
func moveIntoStale(parent, directory, base string, now time.Time) (string, error) {
	if _, err := cluster.EnsureDir(parent); err != nil {
		return "", err
	}
	for attempt := 1; attempt <= 100; attempt++ {
		name := base
		if attempt > 1 {
			name += "-" + strconv.Itoa(attempt)
		}
		target := filepath.Join(parent, name)
		_, err := cluster.MoveDir(directory, target, nil)
		if errors.Is(err, cluster.ErrTargetExists) {
			continue
		}
		if !cluster.Moved(err) {
			return "", err
		}
		_ = os.Chtimes(target, now, now)
		return target, err
	}
	return "", errors.New("认领移走的目录重名过多")
}

// recoverIncoming 处理上次没做完的迁入（启动时、真实账户目录的实例装配之前调用，C2 接入；认领时由 reconcileAssignment 调用同一实现，不必另调）：
// auth/.incoming 下
//   - 解包到一半的临时目录（.tmp-*）删掉；
//   - <id>.<epoch> 在 epoch 表里已记为 active（已提交）的改名到位（MoveIn 的规则：同名路径是完整的账户或残留时不覆盖，留在 .incoming 并写
//     WARN），返回这些账户；
//   - 其余（还没提交：登记表与固定表可能已写、epoch 表没写）删掉、写 WARN；pool 不为 nil 时释放它在固定表里的条目（原因“迁入未完成”，账户
//     在本机还是 active 的除外；启动对齐与重新平均分配都不清理不在账户池的条目，不释放就一直留在固定表里）。各登记表里留下的条目在真实实例
//     装配时按“不在账户池”清除，或在之后迁入时按包整体替换；
//   - 不认识的条目原样保留。
func recoverIncoming(kernel *clusterKernel, pool *proxyPool, log func(level, message string)) ([]string, error) {
	if kernel == nil {
		return nil, errors.New("集群内核未初始化")
	}
	kernel.mu.Lock()
	defer kernel.mu.Unlock()
	recovered, _, err := kernel.recoverIncomingLocked(pool, log)
	return recovered, err
}

// recoverIncomingLocked 为 recoverIncoming 的实现，另外返回丢弃的没提交的迁入（账户 ID，排序）；调用方持有 kernel.mu
func (kernel *clusterKernel) recoverIncomingLocked(pool *proxyPool, log func(level, message string)) ([]string, []string, error) {
	root := kernel.incomingRoot()
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, kernel.pathless(fmt.Errorf("读取迁入目录: %w", err))
	}
	store := aistudio.NewAccountStore(kernel.authRoot)
	warn := func(message string) {
		if log != nil {
			log("WARN", message)
		}
	}
	var recovered, discarded []string
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(root, name)
		if strings.HasPrefix(name, ".tmp-") {
			_ = os.RemoveAll(path)
			continue
		}
		accountID, epoch, ok := parseClusterSlot(name)
		if !ok || !entry.IsDir() {
			warn("集群：迁入目录里有不认识的条目，原样保留 | 条目=" + name)
			continue
		}
		local, hasLocal := kernel.epochs.Get(accountID)
		active := hasLocal && local.State == cluster.EpochActive
		if active && local.Epoch == epoch {
			if err := store.MoveIn(accountID, path); !cluster.Moved(err) {
				warn(fmt.Sprintf("集群：补完上次没做完的迁入时改名失败，留在迁入目录 | 账户=%s | epoch=%d | 错误=%s",
					accountID, epoch, kernel.errorText(err)))
				continue
			} else if err != nil {
				warn(fmt.Sprintf("集群：补完上次没做完的迁入，收尾没有完成 | 账户=%s | epoch=%d | 错误=%s", accountID, epoch, kernel.errorText(err)))
			}
			recovered = append(recovered, accountID)
			if log != nil {
				log("INFO", fmt.Sprintf("集群：补完上次没做完的迁入 | 账户=%s | epoch=%d", accountID, epoch))
			}
			continue
		}
		if err := os.RemoveAll(path); err != nil {
			warn(fmt.Sprintf("集群：丢弃上次没提交的迁入失败 | 账户=%s | epoch=%d | 错误=%s", accountID, epoch, kernel.errorText(err)))
			continue
		}
		if !active {
			kernel.attaching.Delete(accountID)
		}
		if pool != nil && !active {
			pool.releaseFixed(accountID, "迁入未完成")
		}
		discarded = append(discarded, accountID)
		warn(fmt.Sprintf("集群：丢弃上次没提交的迁入 | 账户=%s | epoch=%d", accountID, epoch))
	}
	sort.Strings(recovered)
	sort.Strings(discarded)
	return recovered, slices.Compact(discarded), nil
}

// pruneClusterDirs 删除保留期（keep，不大于 0 时按 7 天）已过的迁出与认领移走的目录（runtime/cluster/detached、stale 下的条目，按修改时间）
// 与集群目录里以 .tmp- 开头的临时目录（补记迁出改为只校验不解开之后没有写入方，防御），并删掉 epoch 表里同样过期的 detached 记录（之后这个
// epoch 的迁出不能再重放）；账户目录里跨设备移动留下的隐藏目录（.moved-*：已经复制到迁出或认领目录、删除中途被打断的原目录）不论时间都删掉。
// C2 接到启动与每天一次
func pruneClusterDirs(kernel *clusterKernel, now time.Time, keep time.Duration) error {
	if kernel == nil {
		return errors.New("集群内核未初始化")
	}
	if keep <= 0 {
		keep = clusterKeepDuration
	}
	cutoff := now.Add(-keep)
	kernel.mu.Lock()
	defer kernel.mu.Unlock()
	var errs []error
	prune := func(parent string, match func(name string) bool) {
		entries, err := os.ReadDir(parent)
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		if err != nil {
			errs = append(errs, err)
			return
		}
		for _, entry := range entries {
			if !match(entry.Name()) {
				continue
			}
			info, err := entry.Info()
			if err != nil || !info.ModTime().Before(cutoff) {
				continue
			}
			if err := os.RemoveAll(filepath.Join(parent, entry.Name())); err != nil {
				errs = append(errs, err)
			}
		}
	}
	all := func(string) bool { return true }
	prune(filepath.Join(kernel.dir, clusterDetachedDir), all)
	prune(filepath.Join(kernel.dir, clusterStaleDir), all)
	prune(kernel.dir, func(name string) bool { return strings.HasPrefix(name, ".tmp-") })
	if _, err := cluster.RemoveMovedAside(kernel.authRoot); err != nil {
		errs = append(errs, err)
	}
	if _, err := kernel.epochs.PruneDetached(cutoff); err != nil {
		errs = append(errs, err)
	}
	return kernel.pathless(errors.Join(errs...))
}
