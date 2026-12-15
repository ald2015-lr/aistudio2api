package app

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 多服务器的主控（CLUSTER_MODE=controller，见 docs/cluster.md §5.3；以主控启动，或单机运行时保存设置热开启，见 cluster_switch.go）。
// C2 还没有节点：主控做的是
//   - 收编：第一次开启（没有 state.json）或关闭之后重新开启时，本机全部账户登记为 owner=local、epoch 1、active，固定分配的端口段照抄进
//     ports.json（owner=local、已分配，停用时刻取自固定表）；之后每次启动按账户池补登记缺的记录（自愈）；
//   - 入口守卫：装配与目录扫描只载入归属表里没有记录或属于本机的账户目录，属于节点的移进暂存（C2 不会产生这种记录，C4 依赖这条规则）；
//     扫描到的新目录登记进归属表；单个与批量删除账户时删掉它的记录（目录被手动删掉、由目录扫描移出账户池的不删，D16）；
//   - 登记协程：归属表的写入只在这里，一次 flush 把攒下的新增、删除与端口段的变化合成一次提交（debounce 1 秒、每分钟兜底一次、停止时
//     最后一次），几千个账户也不会逐个改写、fsync 两个文件（D17）；
//   - IP 池仍按单机工作（proxyPool.cluster 保持 nil，D2）：ports.json 只是照抄本机的端口段，留给 C4 分配。
//
// 主控不运行 clusterKernel、epoch 表、迁入恢复与迁移日志（D4）：归属表写到一半（Torn）时下一次提交按本机账户重新写成同一版本

const (
	// clusterRegistrarDebounce 为登记协程收到第一个新增或删除之后等多久再提交（窗口内再来的不延长）
	clusterRegistrarDebounce = time.Second
	// clusterRegistrarTick 为登记协程的兜底周期：没有变化时什么也不写
	clusterRegistrarTick = time.Minute
)

// clusterControllerRuntime 为主控的运行状态：归属表（accounts.json、ports.json）、主控身份（state.json）与登记协程
// （不叫 clusterController：那是模式常量）
type clusterControllerRuntime struct {
	dir    string
	tables *cluster.Tables
	now    func() time.Time
	// commit 为归属表的提交（tables.Commit）；测试注入失败（L18）
	commit func(cluster.TablesChange, time.Time) (uint64, error)
	// debounce 与 tick 为登记协程的合并窗口与兜底周期（clusterRegistrarDebounce、clusterRegistrarTick）；测试可以改
	debounce time.Duration
	tick     time.Duration
	// accountIDs 返回当前账户池的账户 ID（known 为假时拿不到：管理器还没接上或测试直接构造的管理端），segment 返回 IP 池的端口段
	// （fixedSegmentSnapshot）；默认读 manager，测试替换
	accountIDs func() (ids []string, known bool)
	segment    func() (start, end int, fixedStatic bool, excluded map[int]time.Time)
	// log 写一行多服务器的运行日志（service 来源）；默认为 manager 的运行日志
	log func(level, message string)

	// publish 发一条管理事件（/api/events 的 cluster 事件，D40）；默认为 manager 的事件流，没有接上时不发
	publish func(api.AdminEvent)

	manager *runtimeManager

	// fleet 为节点管理（登记的节点、到节点的连接与状态查询，见 cluster_fleet.go）：startup 在登记协程之后启动，stop 在登记协程之前
	// 停止（关闭主控模式时 markDisabled 之后不再有节点记录写进 state.json）
	fleet *clusterFleet

	// onStateWrite 只给测试：每次写好 state.json 之后调用（写入的快照；看关闭主控模式之后还有没有写入）
	onStateWrite func(cluster.ControllerState)

	// stateWriteMu 让 state.json 的写入逐次进行：markDisabled 与节点记录的增删改各自“在 mu 内改内存、取快照 → 写文件”，两个写入方
	// 交错时后写的会用旧快照盖掉先写的改动。锁的顺序：stateWriteMu → mu（收编时的那一次写在运行状态建好之前，不经这把锁）
	stateWriteMu sync.Mutex

	// mu 保护 state、adopt 与 warnings
	mu    sync.Mutex
	state cluster.ControllerState
	// adopt 为下一次成功的 flush 是收编（写 L15）
	adopt bool
	// warnings 为服务器页摘要的提示：启动时的权限修正提示、L19、L22
	warnings []string

	// pendingMu 保护攒下的新增与删除（目录扫描、添加与导入、删除账户时记下，flush 取走）
	pendingMu sync.Mutex
	added     map[string]struct{}
	removed   map[string]struct{}
	// kick 唤醒登记协程（容量 1，非阻塞发送）
	kick chan struct{}

	// flushMu 让 flush 逐次进行；lastErr（L18 去重）只在 flushMu 内读写
	flushMu sync.Mutex
	lastErr string
	// badIDWarned 为已经写过 L31（每个进程一次）：管理器里的主控共用 clusterRuntime 的这一个（关闭之后再热开启的新主控不再写），
	// 测试直接构造的为自己的。在 flush 之前设置
	badIDWarned *atomic.Bool

	// runMu 保护登记协程的取消句柄与结束信号
	runMu  sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// newClusterControllerRuntime 返回主控的运行状态（登记协程还没有启动，见 start）。adopt 为下一次成功的 flush 是收编；warnings 为摘要的提示
func newClusterControllerRuntime(
	dir string, tables *cluster.Tables, state cluster.ControllerState, adopt bool, warnings []string, now func() time.Time,
) *clusterControllerRuntime {
	controller := &clusterControllerRuntime{
		dir: dir, tables: tables, now: now, commit: tables.Commit,
		debounce: clusterRegistrarDebounce, tick: clusterRegistrarTick,
		state: state, adopt: adopt, warnings: slices.Clone(warnings),
		added: make(map[string]struct{}), removed: make(map[string]struct{}), kick: make(chan struct{}, 1),
		badIDWarned: new(atomic.Bool),
	}
	controller.accountIDs = controller.poolAccountIDs
	controller.segment = controller.poolSegment
	controller.fleet = newClusterFleet(controller)
	return controller
}

// openClusterController 打开主控的文件（prepareClusterStartup 在装配初始生成服务之前调用，热开启主控模式时 enableController 调用）：
//   - state.json 权限宽于 0600 时先改为 0600（提示进 notes），再读；读不出来或无效时拒绝启动（D11：换一个主控 ID 会让节点失联，
//     按单机运行会悄悄丢掉归属）；
//   - 没有 state.json 时新建主控身份，关闭过（disabled_at 有值）的重新开启：两者都是收编；
//   - 打开归属表（runtime/cluster 不存在时建好，0700；目录与两个文件的权限先在这里修正，见 repairTableModes），读不出来时拒绝启动；
//   - 归属表打开之后才写 state.json（收编时），写不进去时拒绝启动：拒绝时不留下写了一半的文件。
//
// notes 为权限修正的提示，出错时同样返回已经做了的修正（文件读不出来之前权限可能已经改掉了，调用方照样写出）。错误不带服务器上的绝对路径
func openClusterController(dir, authRoot string, now func() time.Time) (*clusterControllerRuntime, []string, error) {
	path := filepath.Join(dir, cluster.ControllerStateFile)
	var notes []string
	repaired, err := cluster.CheckFileMode(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, notes, clusterStateUnreadableError(err, dir, authRoot)
	}
	if repaired {
		notes = append(notes, clusterLogFileModeRepaired(cluster.ControllerStateFile))
	}
	state, exists, err := cluster.ReadControllerState(path)
	if err != nil {
		return nil, notes, clusterStateUnreadableError(err, dir, authRoot)
	}
	at := now()
	adopt := false
	switch {
	case !exists:
		if state, err = cluster.NewControllerState(at); err != nil {
			return nil, notes, clusterStateUnwritableError(err, dir, authRoot)
		}
		adopt = true
	case state.DisabledAt != nil:
		state.DisabledAt, state.AdoptedAt = nil, at
		adopt = true
	}
	tableNotes, err := repairTableModes(dir)
	notes = append(notes, tableNotes...)
	if err != nil {
		return nil, notes, clusterTablesUnreadableError(err, dir, authRoot)
	}
	tables, tableNotes, err := cluster.OpenTables(dir)
	// 权限已经在上面修正过，这里一般没有提示
	notes = append(notes, tableNotes...)
	if err != nil {
		return nil, notes, clusterTablesUnreadableError(err, dir, authRoot)
	}
	if adopt {
		if err := cluster.WriteControllerState(path, state); err != nil {
			return nil, notes, clusterStateUnwritableError(err, dir, authRoot)
		}
	}
	return newClusterControllerRuntime(dir, tables, state, adopt, notes, now), notes, nil
}

// clusterTableFiles 为归属表的两个文件，顺序与 cluster.OpenTables 检查权限的顺序相同（TestRepairTableModesMatchesOpenTables 核对）
var clusterTableFiles = []string{"ports.json", "accounts.json"}

// repairTableModes 在打开归属表之前做 cluster.OpenTables 同样会做的权限检查：runtime/cluster 不存在时建好（0700），目录宽于 0700、两个
// 归属表文件宽于 0600 时改掉，返回修正提示（文案与 OpenTables 的相同）。OpenTables 打不开时不返回它的提示，先在这里修正，文件读不出来、
// 拒绝启动或不能热开启时照样能写出权限改过了。出错时返回已经做了的修正
func repairTableModes(dir string) ([]string, error) {
	var notes []string
	repaired, err := cluster.EnsureDir(dir)
	if err != nil {
		return nil, err
	}
	if repaired {
		notes = append(notes, clusterLogDirModeRepaired(filepath.Base(dir)))
	}
	for _, name := range clusterTableFiles {
		repaired, err := cluster.CheckFileMode(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return notes, err
		}
		if repaired {
			notes = append(notes, clusterLogFileModeRepaired(name))
		}
	}
	return notes, nil
}

// clusterTablesUnreadableError 为归属表读不出来（或 runtime/cluster 建不好、权限改不了）时拒绝启动的错误
func clusterTablesUnreadableError(err error, roots ...string) error {
	return &clusterFileError{what: "归属表读不出来（runtime/cluster）", hint: clusterFileRepairHint, cause: clusterErrorText(err, roots...)}
}

// clusterFileError 为主控的文件读不出来或写不进去：Error() 为拒绝启动的错误（“集群：<what><hint> | 错误=<cause>”），reason() 为保存设置
// 时热开启主控模式失败的 L24 原因（不带“|”：日志的取值不跨“|”）。cause 已经去掉了绝对路径
type clusterFileError struct {
	what  string
	hint  string
	cause string
}

// clusterFileRepairHint 为文件读不出来时拒绝启动的提示
const clusterFileRepairHint = "，请修复或移走后重启"

func (err *clusterFileError) Error() string {
	return "集群：" + err.what + err.hint + " | 错误=" + err.cause
}

// reason 返回热开启主控模式失败时 L24 的原因
func (err *clusterFileError) reason() string {
	return err.what + "：" + err.cause
}

// clusterStateUnreadableError 为 state.json 读不出来或无效时拒绝启动的错误
func clusterStateUnreadableError(err error, roots ...string) error {
	return &clusterFileError{
		what: "主控身份文件读不出来（runtime/cluster/state.json）", hint: clusterFileRepairHint, cause: clusterErrorText(err, roots...),
	}
}

// clusterStateUnwritableError 为 state.json 写不进去时拒绝启动的错误
func clusterStateUnwritableError(err error, roots ...string) error {
	return &clusterFileError{what: "主控身份文件写不进去（runtime/cluster/state.json）", cause: clusterErrorText(err, roots...)}
}

// clusterErrorText 返回写进多服务器日志与错误的错误文案：不带服务器上的绝对路径（roots 下的写成目录名开头，见 cluster.Pathless）
func clusterErrorText(err error, roots ...string) string {
	return strings.TrimSpace(cluster.Pathless(err, roots...).Error())
}

// attach 接上管理器：flush 读它的账户池与 IP 池，日志写进它的运行日志（newRuntimeManagerWith 在装配初始生成服务之前调用，热开启时
// enableController 在换上快照之前调用）
func (controller *clusterControllerRuntime) attach(manager *runtimeManager) {
	controller.manager = manager
	if controller.log == nil {
		controller.log = func(level, message string) { manager.requests.logDurable("service", level, message) }
	}
	if controller.publish == nil {
		controller.publish = manager.requests.publish
	}
}

// poolAccountIDs 返回当前生成服务账户池的账户 ID；管理器还没接上或管理端不是 runtimeAdmin（测试直接构造）时拿不到
func (controller *clusterControllerRuntime) poolAccountIDs() ([]string, bool) {
	manager := controller.manager
	if manager == nil {
		return nil, false
	}
	generation := manager.generation()
	if generation == nil {
		return nil, false
	}
	admin, ok := generation.admin.(*runtimeAdmin)
	if !ok || admin.pool == nil {
		return nil, false
	}
	return admin.pool.AccountIDs(), true
}

// poolSegment 返回进程级 IP 池的端口段（见 fixedSegmentSnapshot）；管理器还没接上时为零值（不写端口）
func (controller *clusterControllerRuntime) poolSegment() (int, int, bool, map[int]time.Time) {
	if controller.manager == nil {
		return 0, 0, false, nil
	}
	return controller.manager.proxyPool.fixedSegmentSnapshot()
}

// logLine 写一行运行日志；没有接上日志时不写
func (controller *clusterControllerRuntime) logLine(level, message string) {
	if controller.log != nil {
		controller.log(level, message)
	}
}

// noteAdded 记下一个新出现的账户目录（目录扫描放行的新目录），唤醒登记协程
func (controller *clusterControllerRuntime) noteAdded(accountID string) {
	controller.pendingMu.Lock()
	controller.added[accountID] = struct{}{}
	controller.pendingMu.Unlock()
	controller.kickRegistrar()
}

// noteRemoved 记下一个被删除的账户（单个与批量删除），唤醒登记协程；flush 时账户还在账户池里（同名目录又放回来了）的不删记录
func (controller *clusterControllerRuntime) noteRemoved(accountID string) {
	controller.pendingMu.Lock()
	controller.removed[accountID] = struct{}{}
	controller.pendingMu.Unlock()
	controller.kickRegistrar()
}

// kickRegistrar 唤醒登记协程（非阻塞：已经有一个没处理的唤醒时什么也不做）
func (controller *clusterControllerRuntime) kickRegistrar() {
	select {
	case controller.kick <- struct{}{}:
	default:
	}
}

// takePending 取走攒下的新增与删除
func (controller *clusterControllerRuntime) takePending() (added, removed map[string]struct{}) {
	controller.pendingMu.Lock()
	defer controller.pendingMu.Unlock()
	added, removed = controller.added, controller.removed
	controller.added, controller.removed = make(map[string]struct{}), make(map[string]struct{})
	return added, removed
}

// restorePending 把没有提交成功的新增与删除放回去（与这期间新记下的合并），留到下一次 flush
func (controller *clusterControllerRuntime) restorePending(added, removed map[string]struct{}) {
	controller.pendingMu.Lock()
	defer controller.pendingMu.Unlock()
	for id := range added {
		controller.added[id] = struct{}{}
	}
	for id := range removed {
		controller.removed[id] = struct{}{}
	}
}

// flush 把账户池与攒下的改动对照归属表，合成一次提交（归属表唯一的写入方）：
//  1. 账户：攒下的新增与账户池里的账户没有记录的登记为 owner=local、epoch 1、active（目录名不能当账户 ID 的跳过，L31 每个进程一次）；
//     攒下的删除里记录属于本机、已经不在账户池里的删掉记录；
//  2. 端口（只在没有属于节点的端口记录时）：静态固定分配时端口段照抄 IP 池的，段内每个端口为本机、已分配、停用时刻取自固定表，段外的
//     本机记录删掉；不是静态固定分配时端口段为零、不留端口记录。只把不同的写进改动；
//  3. 改动为空且归属表没有写到一半时不提交；否则提交一次：失败时攒下的改动放回去、L18（同一个错误在成功之前只写一次）；成功时
//     写到一半的写 L19 并进摘要的提示，收编时写 L15。
//
// 返回这次登记与删掉的账户数（提交失败时为 0 与错误）
func (controller *clusterControllerRuntime) flush() (added, removed int, err error) {
	controller.flushMu.Lock()
	defer controller.flushMu.Unlock()
	pendingAdded, pendingRemoved := controller.takePending()
	ids, known := controller.accountIDs()
	present := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		present[id] = struct{}{}
	}
	records := controller.tables.Accounts()
	accounts := make(map[string]*cluster.AccountRecord)
	invalidReason := ""
	register := func(id string) {
		if _, exists := records[id]; exists {
			return
		}
		if _, listed := accounts[id]; listed {
			return
		}
		if err := cluster.ValidAccountID(id); err != nil {
			if invalidReason == "" {
				invalidReason = err.Error()
			}
			return
		}
		accounts[id] = &cluster.AccountRecord{Owner: cluster.OwnerLocal, Epoch: 1, State: cluster.AccountActive}
	}
	for id := range pendingAdded {
		register(id)
	}
	for _, id := range ids {
		register(id)
	}
	var keptRemoved map[string]struct{}
	if !known {
		// 拿不到账户池时不能确认账户已经不在了：删除留到下一次
		keptRemoved = pendingRemoved
	} else {
		for id := range pendingRemoved {
			if _, inPool := present[id]; inPool {
				continue
			}
			// 登记之后、提交之前又被删掉：不登记
			if record, listed := accounts[id]; listed && record != nil {
				delete(accounts, id)
			}
			if record, exists := records[id]; exists && record.Owner == cluster.OwnerLocal {
				accounts[id] = nil
			}
		}
	}
	for _, record := range accounts {
		if record == nil {
			removed++
		} else {
			added++
		}
	}
	if invalidReason != "" && controller.badIDWarned.CompareAndSwap(false, true) {
		controller.logLine("WARN", clusterLogInvalidAccountID(invalidReason))
	}
	change := cluster.TablesChange{Accounts: accounts}
	controller.portChange(&change)

	torn := controller.tables.Torn()
	if len(change.Accounts) == 0 && len(change.Ports) == 0 && change.Segment == nil && !torn {
		controller.restorePending(nil, keptRemoved)
		controller.finishAdoption()
		return 0, 0, nil
	}
	if _, err := controller.commit(change, controller.now()); err != nil {
		controller.restorePending(pendingAdded, pendingRemoved)
		if text := clusterErrorText(err, controller.dir); text != controller.lastErr {
			controller.lastErr = text
			controller.logLine("WARN", clusterLogTablesCommitFailed(text))
		}
		return 0, 0, err
	}
	controller.restorePending(nil, keptRemoved)
	controller.lastErr = ""
	if torn {
		controller.logLine("WARN", clusterLogTablesTornHealed())
		controller.addWarning(clusterLogTablesTornHealed())
	}
	controller.finishAdoption()
	return added, removed, nil
}

// portChange 把端口段与端口记录的变化写进 change（见 flush 第 2 步）：有属于节点的端口记录时什么也不改（C4 起由分配决定）
func (controller *clusterControllerRuntime) portChange(change *cluster.TablesChange) {
	segment, records := controller.tables.Ports()
	for _, record := range records {
		if record.Owner != cluster.OwnerLocal {
			return
		}
	}
	start, end, fixedStatic, excluded := controller.segment()
	desired := cluster.PortSegment{}
	if fixedStatic {
		desired = cluster.PortSegment{Start: start, End: end}
	}
	if desired != segment {
		change.Segment = &desired
	}
	ports := make(map[int]*cluster.PortRecord)
	for port := range records {
		if !fixedStatic || port < start || port > end {
			ports[port] = nil
		}
	}
	if fixedStatic {
		for port := start; port <= end; port++ {
			want := cluster.PortRecord{Owner: cluster.OwnerLocal, Role: cluster.PortAssigned, Excluded: excluded[port]}
			if have, exists := records[port]; exists && have.Owner == want.Owner && have.Role == want.Role &&
				have.Excluded.Equal(want.Excluded) {
				continue
			}
			ports[port] = &want
		}
	}
	if len(ports) != 0 {
		change.Ports = ports
	}
}

// finishAdoption 收编之后的第一次成功的 flush：写 L15（归属表里属于本机的账户数与端口数）
func (controller *clusterControllerRuntime) finishAdoption() {
	controller.mu.Lock()
	adopt := controller.adopt
	controller.adopt = false
	id := controller.state.ControllerID
	controller.mu.Unlock()
	if !adopt {
		return
	}
	accounts, ports := controller.localCounts()
	controller.logLine("INFO", clusterLogControllerAdopted(id, accounts, ports))
}

// localCounts 返回归属表里属于本机的账户数与端口数
func (controller *clusterControllerRuntime) localCounts() (accounts, ports int) {
	for _, record := range controller.tables.Accounts() {
		if record.Owner == cluster.OwnerLocal {
			accounts++
		}
	}
	_, records := controller.tables.Ports()
	for _, record := range records {
		if record.Owner == cluster.OwnerLocal {
			ports++
		}
	}
	return accounts, ports
}

// addWarning 把一条提示加进服务器页摘要（相同的只加一次）
func (controller *clusterControllerRuntime) addWarning(warning string) {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if !slices.Contains(controller.warnings, warning) {
		controller.warnings = append(controller.warnings, warning)
	}
}

// startup 为主控启动（startCluster 在装配初始生成服务之后、开始监听之前调用；热开启主控模式时 enableController 在换上快照之后调用）：
// 同步 flush 一次（收编写 L15；不是收编时补登记了账户写 L17，再写 L16），IP 池为静态、没有开启固定分配时写 L22 并进摘要的提示，
// 再启动登记协程，最后启动节点管理（clusterFleet.start；cfg 只在读不出 .env 时代替它）。两者都随 ctx 结束
func (controller *clusterControllerRuntime) startup(ctx context.Context, cfg config.Config) {
	controller.mu.Lock()
	adopting := controller.adopt
	controller.mu.Unlock()
	added, _, err := controller.flush()
	if !adopting {
		if err == nil && added > 0 {
			controller.logLine("INFO", clusterLogControllerSelfHeal(added))
		}
		accounts, _ := controller.localCounts()
		controller.mu.Lock()
		id, nodes := controller.state.ControllerID, len(controller.state.Nodes)
		controller.mu.Unlock()
		controller.logLine("INFO", clusterLogControllerMode(id, accounts, nodes))
	}
	controller.checkEgress(cfg)
	controller.start(ctx)
	controller.fleet.start(ctx, cfg)
}

// checkEgress 检查 IP 池的出口形态：静态、没有开启固定分配（errClusterStaticUnfixed）时写 L22 并进摘要的提示
func (controller *clusterControllerRuntime) checkEgress(cfg config.Config) {
	if _, err := clusterEgressFormOf(cfg.ProxyPool); errors.Is(err, errClusterStaticUnfixed) {
		controller.logLine("WARN", clusterLogStaticUnfixed())
		controller.addWarning(clusterLogStaticUnfixed())
	}
}

// start 启动登记协程（只启动一次）：收到唤醒后等 debounce（窗口内再来的唤醒不延长）再 flush，每 tick 兜底 flush 一次（没有变化时
// 什么也不写），ctx 结束时最后 flush 一次再退出
func (controller *clusterControllerRuntime) start(ctx context.Context) {
	controller.runMu.Lock()
	defer controller.runMu.Unlock()
	if controller.done != nil {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	controller.cancel, controller.done = cancel, make(chan struct{})
	clusterRegistrarStarts.Add(1)
	go controller.run(ctx, controller.done)
}

// clusterRegistrarStarts 为进程里启动过的登记协程数（只给测试读：保存设置并发热开启时只能有一个主控、一个登记协程）
var clusterRegistrarStarts atomic.Int64

// run 为登记协程
func (controller *clusterControllerRuntime) run(ctx context.Context, done chan struct{}) {
	defer close(done)
	ticker := time.NewTicker(controller.tick)
	defer ticker.Stop()
	var timer *time.Timer
	var fire <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			_, _, _ = controller.flush()
			return
		case <-controller.kick:
			if fire == nil {
				timer = time.NewTimer(controller.debounce)
				fire = timer.C
			}
		case <-fire:
			fire = nil
			_, _, _ = controller.flush()
		case <-ticker.C:
			_, _, _ = controller.flush()
		}
	}
}

// stop 先停止节点管理（取消装机与状态查询、关闭到节点的连接并等协程退出），再停止登记协程并等它最后一次 flush 写完（可以重复调用；
// 没有启动时什么也不做）
func (controller *clusterControllerRuntime) stop() {
	controller.fleet.stop()
	controller.runMu.Lock()
	cancel, done := controller.cancel, controller.done
	controller.runMu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

// controllerID 返回主控 ID
func (controller *clusterControllerRuntime) controllerID() string {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	return controller.state.ControllerID
}

// nodesHoldAccounts 判断归属表里有没有属于节点的账户记录（有时不能关闭主控模式；C2 不会产生这种记录）
func (controller *clusterControllerRuntime) nodesHoldAccounts() bool {
	for _, record := range controller.tables.Accounts() {
		if record.Owner != cluster.OwnerLocal {
			return true
		}
	}
	return false
}

// markDisabled 在 state.json 里记下关闭主控模式的时刻（disabled_at；关闭主控模式时，登记协程停止之后调用）。之后以主控启动或热开启时
// 重新收编，集群模式关闭时启动不再写 L25。错误不带绝对路径
func (controller *clusterControllerRuntime) markDisabled() error {
	controller.stateWriteMu.Lock()
	defer controller.stateWriteMu.Unlock()
	controller.mu.Lock()
	at := controller.now()
	controller.state.DisabledAt = &at
	state := controller.stateSnapshotLocked()
	controller.mu.Unlock()
	return controller.writeState(state)
}

// stateSnapshotLocked 返回要写进 state.json 的快照（节点表另复制一份：写文件在 mu 之外）。调用方持有 mu
func (controller *clusterControllerRuntime) stateSnapshotLocked() cluster.ControllerState {
	state := controller.state
	state.Nodes = maps.Clone(controller.state.Nodes)
	return state
}

// writeState 把快照写进 state.json（调用方持有 stateWriteMu）。错误不带绝对路径
func (controller *clusterControllerRuntime) writeState(state cluster.ControllerState) error {
	if err := cluster.WriteControllerState(filepath.Join(controller.dir, cluster.ControllerStateFile), state); err != nil {
		return errors.New(clusterErrorText(err, controller.dir))
	}
	if hook := controller.onStateWrite; hook != nil {
		hook(state)
	}
	return nil
}

// errClusterNodeUnknown 为没有这个节点（节点记录不在 state.json 里）
var errClusterNodeUnknown = &adminOperationError{status: http.StatusNotFound, code: "cluster_node_unknown", message: "集群：没有这个节点"}

// nodeRecord 返回一个节点的记录；没有或读不出来时第二个值为假
func (controller *clusterControllerRuntime) nodeRecord(id string) (cluster.NodeRecord, bool) {
	controller.mu.Lock()
	raw, exists := controller.state.Nodes[id]
	controller.mu.Unlock()
	if !exists {
		return cluster.NodeRecord{}, false
	}
	var record cluster.NodeRecord
	if json.Unmarshal(raw, &record) != nil || record.Validate() != nil {
		return cluster.NodeRecord{}, false
	}
	return record, true
}

// nodeRecords 返回全部读得出来的节点记录（节点 ID → 记录；读不出来的不返回，见 cluster.ControllerState.NodeRecords）
func (controller *clusterControllerRuntime) nodeRecords() map[string]cluster.NodeRecord {
	controller.mu.Lock()
	state := controller.stateSnapshotLocked()
	controller.mu.Unlock()
	records, _ := state.NodeRecords()
	return records
}

// updateNodeRecord 改一个节点的记录并写进 state.json：fn 在 mu 内拿到记录的副本，返回假时不改、不写。改过的记录要通过校验（不通过时
// 不改）。没有这个节点时回 errClusterNodeUnknown。写不进去时写 L28（C2 的那一行）并返回错误，内存里的记录保留改动（下一次写入时一起
// 写进文件；主控重启之后按文件里的记录，装机中的按中断处理）
func (controller *clusterControllerRuntime) updateNodeRecord(id string, fn func(*cluster.NodeRecord) bool) error {
	controller.stateWriteMu.Lock()
	defer controller.stateWriteMu.Unlock()
	controller.mu.Lock()
	raw, exists := controller.state.Nodes[id]
	if !exists {
		controller.mu.Unlock()
		return errClusterNodeUnknown
	}
	var record cluster.NodeRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		controller.mu.Unlock()
		return errors.New("集群：节点记录读不出来")
	}
	if !fn(&record) {
		controller.mu.Unlock()
		return nil
	}
	if err := controller.state.SetNodeRecord(id, record); err != nil {
		controller.mu.Unlock()
		return err
	}
	state := controller.stateSnapshotLocked()
	controller.mu.Unlock()
	return controller.writeStateLogged(state)
}

// addNodeRecord 登记一个新节点并写进 state.json（记录要通过校验）。写不进去时写 L28、内存里去掉这条记录，返回错误
func (controller *clusterControllerRuntime) addNodeRecord(id string, record cluster.NodeRecord) error {
	controller.stateWriteMu.Lock()
	defer controller.stateWriteMu.Unlock()
	controller.mu.Lock()
	if _, exists := controller.state.Nodes[id]; exists {
		controller.mu.Unlock()
		return errors.New("集群：节点 ID 重复")
	}
	if err := controller.state.SetNodeRecord(id, record); err != nil {
		controller.mu.Unlock()
		return err
	}
	state := controller.stateSnapshotLocked()
	controller.mu.Unlock()
	if err := controller.writeStateLogged(state); err != nil {
		controller.mu.Lock()
		controller.state.DeleteNodeRecord(id)
		controller.mu.Unlock()
		return err
	}
	return nil
}

// removeNodeRecord 从 state.json 删掉一个节点的记录（没有时什么也不做）。写不进去时写 L28、内存里放回这条记录，返回错误
func (controller *clusterControllerRuntime) removeNodeRecord(id string) error {
	controller.stateWriteMu.Lock()
	defer controller.stateWriteMu.Unlock()
	controller.mu.Lock()
	raw, exists := controller.state.Nodes[id]
	if !exists {
		controller.mu.Unlock()
		return nil
	}
	controller.state.DeleteNodeRecord(id)
	state := controller.stateSnapshotLocked()
	controller.mu.Unlock()
	if err := controller.writeStateLogged(state); err != nil {
		controller.mu.Lock()
		if controller.state.Nodes == nil {
			controller.state.Nodes = map[string]json.RawMessage{}
		}
		controller.state.Nodes[id] = raw
		controller.mu.Unlock()
		return err
	}
	return nil
}

// writeStateLogged 写 state.json（调用方持有 stateWriteMu），写不进去时写 L28 并返回错误（不带绝对路径）
func (controller *clusterControllerRuntime) writeStateLogged(state cluster.ControllerState) error {
	err := controller.writeState(state)
	if err != nil {
		controller.logLine("WARN", clusterLogStateWriteFailed(err.Error()))
	}
	return err
}

// summary 返回服务器页的摘要：主控 ID、节点数、归属表里属于本机的账户数与提示
func (controller *clusterControllerRuntime) summary() api.ClusterControllerSummary {
	accounts, _ := controller.localCounts()
	controller.mu.Lock()
	defer controller.mu.Unlock()
	return api.ClusterControllerSummary{
		Mode: config.ClusterModeController, ControllerID: controller.state.ControllerID, Nodes: len(controller.state.Nodes),
		LocalAccounts: accounts, Warnings: slices.Clone(controller.warnings),
	}
}

// controllerEntryGate 为主控的入口守卫（每次装配按这次的账户目录建一个，root 为 clusterAuthRoot(cfg.AuthStates)）：归属表里没有记录或
// 属于本机（任何状态）的账户目录照常载入，属于节点的移进暂存（C2 不会产生这种记录，C4 依赖这条规则）
type controllerEntryGate struct {
	controller *clusterControllerRuntime
	root       string
}

// clusterDeleteObserver 由需要知道账户被删除的入口守卫实现（主控：从归属表删掉记录，D16）。删除账户（单个与批量）移出账户池之后调用，
// 之后的清理步骤失败时同样调用（账户已经不在账户池、目录已经删掉）
type clusterDeleteObserver interface {
	AccountDeleted(accountID string)
}

// admit 为两种判定的共同规则：没有记录或属于本机时载入，属于节点时暂存；recorded 为归属表里有这个账户的记录
func (gate controllerEntryGate) admit(accountID string) (decision entryDecision, recorded bool) {
	record, exists := gate.controller.tables.Account(accountID)
	if !exists || record.Owner == cluster.OwnerLocal {
		return entryAllow, exists
	}
	return entryStage, true
}

// AdmitStartup 为装配前预处理的判定（没有记录的由主控启动时的 flush 补登记）
func (gate controllerEntryGate) AdmitStartup(accountID string) entryDecision {
	decision, _ := gate.admit(accountID)
	return decision
}

// AdmitScan 为目录扫描对新出现的账户目录的判定：没有记录的照常载入并记下，由登记协程登记进归属表
func (gate controllerEntryGate) AdmitScan(accountID string) entryDecision {
	decision, recorded := gate.admit(accountID)
	if !recorded {
		gate.controller.noteAdded(accountID)
	}
	return decision
}

// AuthRoot 返回守卫管辖的账户目录
func (gate controllerEntryGate) AuthRoot() string {
	return gate.root
}

// CompleteAttach 主控不迁入账户（迁入补完只在节点上）
func (gate controllerEntryGate) CompleteAttach(context.Context, *runtimeAdmin, string, string) (bool, error) {
	return false, errors.New("集群主控：不支持迁入补完")
}

// AccountDeleted 记下被删除的账户，由登记协程从归属表删掉它的记录
func (gate controllerEntryGate) AccountDeleted(accountID string) {
	gate.controller.noteRemoved(accountID)
}
