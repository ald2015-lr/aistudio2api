package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 主控（CLUSTER_MODE=controller）：启动时收编本机账户与端口段、自愈与写到一半的归属表、入口守卫、目录扫描与删除的登记、登记协程的合并、
// 服务器页摘要与拒绝启动的情形。真实的管理器按金样的接线装配（prepareClusterStartup → newRuntimeManagerWith → startCluster，处理器为
// serverHandler；Go 后端、账户全部手动停用，不发上游请求）；这些测试不等登记协程 1 秒的合并窗口，直接调用 flush

// controllerTestOptions 为主控测试环境的设置
type controllerTestOptions struct {
	// accounts 为启动时已有的账户（默认为金样的 4 个）；later 为之后才放进账户目录的账户（同样预先记为手动停用）
	accounts []string
	later    []string
	// autoStart 为 AUTO_START；pool 为 IP 池设置（默认为金样的静态固定分配 20001-20003）
	autoStart bool
	pool      *config.ProxyPool
	// before 在写好 .env 与账户之后、启动判定之前调用（dir 为 runtime/cluster，相对工作目录）：预先写归属表、state.json 与固定分配表
	before func(t *testing.T, dir string)
	// fleet 在启动判定之后、startCluster 之前调用：设节点管理只给测试的字段（连接、周期等）
	fleet func(f *clusterFleet)
}

// controllerTestEnv 为主控测试的运行环境
type controllerTestEnv struct {
	*clusterOffEnv
	controller *clusterControllerRuntime
	// dir 为 runtime/cluster（相对工作目录）
	dir string
}

// newControllerTestEnv 切换到临时目录，写 .env（CLUSTER_MODE=controller）、账户与手动停用记录，经与 runCommand 相同的接线装配。
// 登记协程闲着（合并窗口与兜底周期都改为 1 小时）：测试直接调用 controller.flush()，只有关闭时的最后一次 flush 由登记协程做
func newControllerTestEnv(t *testing.T, options controllerTestOptions) *controllerTestEnv {
	t.Helper()
	for _, key := range clusterOffConfigKeys {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	t.Chdir(t.TempDir())
	useClusterGOOS(t, "linux")
	previousCacheDir := catalogCacheDir
	catalogCacheDir = filepath.Join("runtime", "model-catalogs")
	t.Cleanup(func() { catalogCacheDir = previousCacheDir })
	previousNotes := accountDisableNotes
	accountDisableNotes = &disableNotes{notes: make(map[string]disableNote)}
	t.Cleanup(func() { accountDisableNotes = previousNotes })

	accounts := options.accounts
	if accounts == nil {
		accounts = clusterOffAccounts
	}
	if err := os.MkdirAll("auth", 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range accounts {
		writeClusterOffAccount(t, id)
	}
	notes := make(map[string]disableNote)
	for _, id := range append(slices.Clone(accounts), options.later...) {
		notes[id] = disableNote{Reason: "测试：手动停用", At: clusterOffFileTime}
	}
	data, err := json.MarshalIndent(notes, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("auth", disableNotesFileName), data, 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.AuthStates = "auth"
	cfg.ProxyAPIKey = clusterOffAPIKey
	cfg.WAABackend = config.WAABackendGo
	cfg.AutoStart = options.autoStart
	cfg.Cluster.Mode = config.ClusterModeController
	cfg.ProxyPool = config.ProxyPool{Mode: config.ProxyPoolStatic, URL: "http://127.0.0.1:20001", PortStart: 20001, PortEnd: 20003, Fixed: true}
	if options.pool != nil {
		cfg.ProxyPool = *options.pool
	}
	if err := cfg.Save(".env"); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(".env")
	if err != nil {
		t.Fatal(err)
	}
	if options.before != nil {
		options.before(t, filepath.Join("runtime", "cluster"))
	}
	return startControllerTestEnv(t, loaded, options)
}

// startControllerTestEnv 在当前工作目录（newControllerTestEnv 写好的 .env 与账户）按 runCommand 的接线装配一个主控的管理器：重启进程
// 的测试在关掉前一个之后用它再装配一次
func startControllerTestEnv(t *testing.T, loaded config.Config, options controllerTestOptions) *controllerTestEnv {
	t.Helper()
	dir := filepath.Join("runtime", "cluster")
	startup, err := prepareClusterStartup(".env", loaded, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if startup.mode != clusterController || startup.controller == nil {
		t.Fatalf("应判定为主控：%+v", startup)
	}
	startup.controller.debounce, startup.controller.tick = time.Hour, time.Hour
	if options.fleet != nil {
		options.fleet(startup.controller.fleet)
	}
	ctx, cancel := context.WithCancel(context.Background())
	lifecycle, stop := context.WithCancel(ctx)
	manager, err := newRuntimeManagerWith(ctx, lifecycle, ".env", loaded, dataConfigOverrides{}, startup)
	if err != nil {
		stop()
		cancel()
		t.Fatal(err)
	}
	env := &controllerTestEnv{
		clusterOffEnv: &clusterOffEnv{t: t, manager: manager, stopping: make(chan struct{}), stop: stop},
		controller:    startup.controller, dir: dir,
	}
	manager.startCluster(lifecycle)
	env.handler = serverHandler(manager, loaded, clusterOffToken, env.stopping)
	t.Cleanup(func() {
		env.close()
		cancel()
	})
	return env
}

// do 经处理器发一次带管理令牌的请求，返回原样的响应
func (env *controllerTestEnv) do(method, target, body string) *httptest.ResponseRecorder {
	env.t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	request.Header.Set("X-Admin-Token", clusterOffToken)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	return recorder
}

// flush 调一次 controller.flush()，出错时测试失败
func (env *controllerTestEnv) flush() (added, removed int) {
	env.t.Helper()
	added, removed, err := env.controller.flush()
	if err != nil {
		env.t.Fatal(err)
	}
	return added, removed
}

// logsWithPrefix 返回以 prefix 开头的运行日志
func logsWithPrefix(requests *requestRegistry, prefix string) []string {
	var lines []string
	for _, message := range serviceLogMessages(requests) {
		if strings.HasPrefix(message, prefix) {
			lines = append(lines, message)
		}
	}
	return lines
}

// openControllerTables 从磁盘重新打开 dir 下的归属表（核对写进文件的内容）
func openControllerTables(t *testing.T, dir string) *cluster.Tables {
	t.Helper()
	tables, notes, err := cluster.OpenTables(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 {
		t.Fatalf("归属表的权限应已是 0700/0600：%q", notes)
	}
	return tables
}

// controllerPending 返回攒下、还没有提交的新增与删除（排序后）
func controllerPending(controller *clusterControllerRuntime) (added, removed []string) {
	controller.pendingMu.Lock()
	defer controller.pendingMu.Unlock()
	for id := range controller.added {
		added = append(added, id)
	}
	for id := range controller.removed {
		removed = append(removed, id)
	}
	slices.Sort(added)
	slices.Sort(removed)
	return added, removed
}

// commitControllerTables 在 dir 下按 change 提交一次归属表（测试预先写好的表）
func commitControllerTables(t *testing.T, dir string, change cluster.TablesChange) {
	t.Helper()
	tables, _, err := cluster.OpenTables(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tables.Commit(change, clusterModeTestTime); err != nil {
		t.Fatal(err)
	}
}

// localAccountRecords 返回 ids 各一条本机、epoch 1、active 的记录
func localAccountRecords(ids ...string) map[string]*cluster.AccountRecord {
	records := make(map[string]*cluster.AccountRecord, len(ids))
	for _, id := range ids {
		records[id] = &cluster.AccountRecord{Owner: cluster.OwnerLocal, Epoch: 1, State: cluster.AccountActive}
	}
	return records
}

// goldenPortChange 为金样端口段 20001-20003 照抄进归属表的端口记录（没有停用的端口）
func goldenPortChange(change *cluster.TablesChange) {
	change.Segment = &cluster.PortSegment{Start: 20001, End: 20003}
	change.Ports = make(map[int]*cluster.PortRecord)
	for port := 20001; port <= 20003; port++ {
		change.Ports[port] = &cluster.PortRecord{Owner: cluster.OwnerLocal, Role: cluster.PortAssigned}
	}
}

// assertPoolClusterNil 断言进程级 IP 池没有启用集群约束（主控在 C2 保持 proxyPool.cluster 为 nil，D2）
func assertPoolClusterNil(t *testing.T, manager *runtimeManager) {
	t.Helper()
	manager.proxyPool.mu.Lock()
	enabled := manager.proxyPool.cluster != nil
	manager.proxyPool.mu.Unlock()
	if enabled {
		t.Fatal("主控不应启用 IP 池的集群约束（proxyPool.cluster 应为 nil）")
	}
}

var controllerIDPattern = regexp.MustCompile(`^c-[0-9a-f]{16}$`)

// TestControllerAdoption 第一次以主控启动：4 个账户登记为本机、epoch 1、active，静态固定分配的端口段 20001-20003 照抄进 ports.json
// （3 个本机、已分配的端口，固定表里停用的 20002 带停用时刻），state.json 有新的主控 ID、主控模式开着、没有节点；文件 0600、目录 0700；
// L15 一行（账户=4 | 端口=3），只提交一次（分配版本为 1），IP 池不启用集群约束
func TestControllerAdoption(t *testing.T) {
	excludedAt := time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)
	env := newControllerTestEnv(t, controllerTestOptions{before: func(t *testing.T, dir string) {
		record := proxyPoolFixedRecord{
			Version: proxyPoolFixedVersion, SavedAt: excludedAt, Since: excludedAt, PortStart: 20001, PortEnd: 20003,
			Accounts: map[string]proxyPoolFixedEntryRecord{}, Excluded: map[string]time.Time{"20002": excludedAt},
		}
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		writeClusterModeRaw(t, filepath.Join("runtime", proxyPoolFixedFileName), data)
	}})

	tables := openControllerTables(t, env.dir)
	if version := tables.AssignVersion(); version != 1 || tables.Torn() {
		t.Fatalf("收编应只提交一次：分配版本 %d，写到一半=%t", version, tables.Torn())
	}
	accounts := tables.Accounts()
	if len(accounts) != len(clusterOffAccounts) {
		t.Fatalf("账户记录 = %v", accounts)
	}
	for _, id := range clusterOffAccounts {
		record := accounts[id]
		if record.Owner != cluster.OwnerLocal || record.Epoch != 1 || record.State != cluster.AccountActive {
			t.Fatalf("%s 的记录 = %+v", id, record)
		}
	}
	segment, ports := tables.Ports()
	if segment != (cluster.PortSegment{Start: 20001, End: 20003}) || len(ports) != 3 {
		t.Fatalf("端口段 = %+v，端口 = %v", segment, ports)
	}
	for port := 20001; port <= 20003; port++ {
		record := ports[port]
		if record.Owner != cluster.OwnerLocal || record.Role != cluster.PortAssigned {
			t.Fatalf("端口 %d 的记录 = %+v", port, record)
		}
		if excluded := port == 20002; excluded != !record.Excluded.IsZero() || (excluded && !record.Excluded.Equal(excludedAt)) {
			t.Fatalf("端口 %d 的停用时刻 = %v", port, record.Excluded)
		}
	}

	var state map[string]json.RawMessage
	data, err := os.ReadFile(filepath.Join(env.dir, cluster.ControllerStateFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	var controllerID string
	if err := json.Unmarshal(state["controller_id"], &controllerID); err != nil || !controllerIDPattern.MatchString(controllerID) {
		t.Fatalf("主控 ID = %q（%v）", controllerID, err)
	}
	if string(state["disabled_at"]) != "null" || string(state["nodes"]) != "{}" {
		t.Fatalf("state.json 应为主控模式开着、没有节点：disabled_at=%s nodes=%s", state["disabled_at"], state["nodes"])
	}
	for _, name := range []string{cluster.ControllerStateFile, "accounts.json", "ports.json"} {
		if info, err := os.Stat(filepath.Join(env.dir, name)); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s 的权限应为 0600：%v %v", name, info, err)
		}
	}
	if info, err := os.Stat(env.dir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("runtime/cluster 的权限应为 0700：%v %v", info, err)
	}

	want := []string{clusterLogControllerAdopted(controllerID, 4, 3)}
	if got := logsWithPrefix(env.manager.requests, "集群主控："); !slices.Equal(got, want) {
		t.Fatalf("主控日志 = %q，期望 %q", got, want)
	}
	if !strings.HasSuffix(want[0], "| 账户=4 | 端口=3") {
		t.Fatalf("L15 = %q", want[0])
	}
	assertPoolClusterNil(t, env.manager)
	if gate, ok := env.admin().clusterGate().(controllerEntryGate); !ok || gate.controller != env.controller {
		t.Fatalf("初始实例的入口守卫应为这个主控的 controllerEntryGate：%#v", env.admin().clusterGate())
	}
	// 再 flush 没有变化：不提交
	if added, removed := env.flush(); added != 0 || removed != 0 || env.controller.tables.AssignVersion() != 1 {
		t.Fatalf("没有变化时不应提交：added=%d removed=%d 版本=%d", added, removed, env.controller.tables.AssignVersion())
	}
}

// writeControllerState 在 dir 下写一份主控模式开着的 state.json
func writeControllerState(t *testing.T, dir string) {
	t.Helper()
	writeClusterModeStateFile(t, dir, "null")
}

// TestControllerStartupSelfHeal 归属表里有 3 条记录、账户目录有 4 个：启动时补登记 1 个（L17 账户=1），不是收编（L16，没有 L15），
// 只提交一次
func TestControllerStartupSelfHeal(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{before: func(t *testing.T, dir string) {
		writeControllerState(t, dir)
		change := cluster.TablesChange{Accounts: localAccountRecords(clusterOffAccounts[:3]...)}
		goldenPortChange(&change)
		commitControllerTables(t, dir, change)
	}})
	if version := env.controller.tables.AssignVersion(); version != 2 {
		t.Fatalf("自愈应只提交一次：分配版本 %d，期望 2", version)
	}
	if record, ok := openControllerTables(t, env.dir).Account(clusterOffAccounts[3]); !ok || record.Owner != cluster.OwnerLocal {
		t.Fatalf("缺的记录应已补登记：%+v %t", record, ok)
	}
	want := []string{clusterLogControllerSelfHeal(1), clusterLogControllerMode(clusterModeTestControllerID, 4, 0)}
	if got := logsWithPrefix(env.manager.requests, "集群主控："); !slices.Equal(got, want) {
		t.Fatalf("主控日志 = %q，期望 %q", got, want)
	}
}

// TestControllerTornHealed ports.json 的分配版本为 2、accounts.json 为 1（上次提交写到一半）：启动时提交一次（版本 3）把两个文件写成
// 同一版本，L19，Torn 为假，摘要带这条提示
func TestControllerTornHealed(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{before: func(t *testing.T, dir string) {
		writeControllerState(t, dir)
		change := cluster.TablesChange{Accounts: localAccountRecords(clusterOffAccounts...)}
		goldenPortChange(&change)
		commitControllerTables(t, dir, change)
		accounts, err := os.ReadFile(filepath.Join(dir, "accounts.json"))
		if err != nil {
			t.Fatal(err)
		}
		commitControllerTables(t, dir, cluster.TablesChange{})
		writeClusterModeRaw(t, filepath.Join(dir, "accounts.json"), accounts)
		if tables, _, err := cluster.OpenTables(dir); err != nil || !tables.Torn() || tables.AssignVersion() != 2 {
			t.Fatalf("预先写的表应为写到一半、版本 2：%v", err)
		}
	}})
	tables := openControllerTables(t, env.dir)
	if tables.Torn() || tables.AssignVersion() != 3 {
		t.Fatalf("启动后应写成同一版本 3：写到一半=%t 版本=%d", tables.Torn(), tables.AssignVersion())
	}
	if env.controller.tables.Torn() {
		t.Fatal("内存里的表不应再是写到一半")
	}
	want := []string{clusterLogTablesTornHealed(), clusterLogControllerMode(clusterModeTestControllerID, 4, 0)}
	if got := logsWithPrefix(env.manager.requests, "集群主控："); !slices.Equal(got, want) {
		t.Fatalf("主控日志 = %q，期望 %q", got, want)
	}
	if summary := env.controller.summary(); !slices.Equal(summary.Warnings, []string{clusterLogTablesTornHealed()}) {
		t.Fatalf("摘要的提示 = %q", summary.Warnings)
	}
}

// TestControllerAdmitStartupStagesNodeOwned 归属表里一个账户属于节点（合成的记录，C2 不会产生）：装配前移进 auth/.staging/<ID>.<时间>
// 并写 C1 的暂存 WARN，其余账户照常载入；它的记录不动，收编只登记本机载入的 3 个。属于本机、状态不是 active 的记录（parked，C4 定义
// 这些状态）照常载入、不暂存，记录原样
func TestControllerAdmitStartupStagesNodeOwned(t *testing.T) {
	staged, parked := clusterOffAccounts[3], clusterOffAccounts[0]
	env := newControllerTestEnv(t, controllerTestOptions{before: func(t *testing.T, dir string) {
		commitControllerTables(t, dir, cluster.TablesChange{Accounts: map[string]*cluster.AccountRecord{
			staged: {Owner: "n-0a1b", Epoch: 1, State: cluster.AccountActive},
			parked: {Owner: cluster.OwnerLocal, Epoch: 3, State: cluster.AccountParked},
		}})
	}})
	ids := env.admin().pool.AccountIDs()
	slices.Sort(ids)
	if !slices.Equal(ids, clusterOffAccounts[:3]) {
		t.Fatalf("账户池 = %v，期望 %v", ids, clusterOffAccounts[:3])
	}
	if _, err := os.Stat(filepath.Join("auth", staged)); !os.IsNotExist(err) {
		t.Fatalf("属于节点的账户目录应已移走：%v", err)
	}
	entries, err := os.ReadDir(filepath.Join("auth", clusterStagingDir))
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), staged+".") {
		t.Fatalf("暂存目录 = %v（%v）", entries, err)
	}
	stagedLine := "集群：账户目录未分配给本机，已暂存 | 账户=" + staged + " | 目录=auth/" + clusterStagingDir + "/" + entries[0].Name()
	if !slices.Contains(serviceLogMessages(env.manager.requests), stagedLine) {
		t.Fatalf("缺少暂存的 WARN %q：%q", stagedLine, serviceLogMessages(env.manager.requests))
	}
	tables := openControllerTables(t, env.dir)
	if record, _ := tables.Account(staged); record.Owner != "n-0a1b" {
		t.Fatalf("属于节点的记录不应改动：%+v", record)
	}
	if lines := logsWithPrefix(env.manager.requests, "集群主控：已收编本机账户"); len(lines) != 1 || !strings.HasSuffix(lines[0], "| 账户=3 | 端口=3") {
		t.Fatalf("L15 = %q", lines)
	}
	if decision := (controllerEntryGate{controller: env.controller}).AdmitScan(staged); decision != entryStage {
		t.Fatalf("目录扫描对属于节点的账户也应暂存：%v", decision)
	}
	if record, _ := tables.Account(parked); record.Owner != cluster.OwnerLocal || record.State != cluster.AccountParked || record.Epoch != 3 {
		t.Fatalf("属于本机、parked 的记录应原样保留：%+v", record)
	}
	gate := controllerEntryGate{controller: env.controller}
	if startup, scan := gate.AdmitStartup(parked), gate.AdmitScan(parked); startup != entryAllow || scan != entryAllow {
		t.Fatalf("属于本机的账户不论状态都应载入：装配前 %v，目录扫描 %v", startup, scan)
	}
	if added, _ := controllerPending(env.controller); len(added) != 0 {
		t.Fatalf("已有记录的账户不应记下新增：%v", added)
	}
	if summary := env.controller.summary(); summary.LocalAccounts != 3 {
		t.Fatalf("摘要只计属于本机的账户：%d", summary.LocalAccounts)
	}
}

// TestControllerReadoptsAfterDisable 关闭过主控模式（state.json 的 disabled_at 有值）之后再以主控启动：重新收编（L15，不是 L16），
// disabled_at 改回 null、收编时刻更新、主控 ID 不变，原有的记录保留，只补登记缺的
func TestControllerReadoptsAfterDisable(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{before: func(t *testing.T, dir string) {
		change := cluster.TablesChange{Accounts: localAccountRecords(clusterOffAccounts[:2]...)}
		change.Accounts[clusterOffAccounts[0]].Epoch = 7
		goldenPortChange(&change)
		commitControllerTables(t, dir, change)
		writeClusterModeStateFile(t, dir, "set")
	}})
	state, exists, err := cluster.ReadControllerState(filepath.Join(env.dir, cluster.ControllerStateFile))
	if err != nil || !exists {
		t.Fatalf("读 state.json：%v %t", err, exists)
	}
	if state.ControllerID != clusterModeTestControllerID || state.DisabledAt != nil || !state.AdoptedAt.After(clusterModeTestTime) {
		t.Fatalf("重新收编之后 state.json = %+v", state)
	}
	tables := openControllerTables(t, env.dir)
	if record, _ := tables.Account(clusterOffAccounts[0]); record.Epoch != 7 {
		t.Fatalf("原有的记录应保留：%+v", record)
	}
	if len(tables.Accounts()) != len(clusterOffAccounts) || tables.AssignVersion() != 2 {
		t.Fatalf("应只补登记缺的 2 个、提交一次：%v 版本 %d", tables.Accounts(), tables.AssignVersion())
	}
	want := []string{clusterLogControllerAdopted(clusterModeTestControllerID, 4, 3)}
	if got := logsWithPrefix(env.manager.requests, "集群主控："); !slices.Equal(got, want) {
		t.Fatalf("主控日志 = %q，期望 %q", got, want)
	}
}

// TestControllerCloseFlushes 关闭管理器时先停止登记协程、等它最后一次 flush 写完：攒下、还没写的新账户在 Close 返回时已经在磁盘上的
// 归属表里（这里不先取消运行时生命周期，只有 Close 触发最后一次 flush）
func TestControllerCloseFlushes(t *testing.T) {
	const added = "close-e@example.com"
	env := newControllerTestEnv(t, controllerTestOptions{later: []string{added}})
	writeClusterOffAccount(t, added)
	newTestWatcher(env.admin()).scan(context.Background())
	if pending, _ := controllerPending(env.controller); !slices.Equal(pending, []string{added}) {
		t.Fatalf("目录扫描应记下新账户：%v", pending)
	}
	// 与 clusterOffEnv.close 相同的顺序，只是运行时生命周期在 Close 之后才取消
	env.closed = true
	env.manager.beginShutdown()
	close(env.stopping)
	admin := env.admin()
	if err := env.manager.Close(); err != nil {
		t.Fatal(err)
	}
	_, ok := openControllerTables(t, env.dir).Account(added)
	env.stop()
	admin.pool.WaitBackground()
	env.manager.requests.waitConsole(consoleFlushWait)
	if !ok {
		t.Fatal("Close 返回时最后一次 flush 应已写进归属表")
	}
}

// TestControllerScanRegistersNewAccount 目录扫描放行新出现的账户目录并记下（noteAdded），一次 flush 登记进归属表；一轮扫描放进 50 个
// 目录也只提交一次
func TestControllerScanRegistersNewAccount(t *testing.T) {
	const single = "scan-e@example.com"
	batch := make([]string, 50)
	for index := range batch {
		batch[index] = fmt.Sprintf("scan-batch-%02d@example.com", index)
	}
	env := newControllerTestEnv(t, controllerTestOptions{later: append([]string{single}, batch...)})
	watcher := newTestWatcher(env.admin())
	ctx := context.Background()

	writeClusterOffAccount(t, single)
	version := env.controller.tables.AssignVersion()
	watcher.scan(ctx)
	if _, ok := env.admin().pool.StatusOf(single); !ok {
		t.Fatal("新账户应已载入账户池")
	}
	if added, _ := controllerPending(env.controller); !slices.Equal(added, []string{single}) {
		t.Fatalf("目录扫描应记下新账户：%v", added)
	}
	if added, removed := env.flush(); added != 1 || removed != 0 {
		t.Fatalf("flush：added=%d removed=%d", added, removed)
	}
	if record, ok := env.controller.tables.Account(single); !ok || record.Owner != cluster.OwnerLocal || record.Epoch != 1 {
		t.Fatalf("新账户的记录 = %+v %t", record, ok)
	}
	if got := env.controller.tables.AssignVersion(); got != version+1 {
		t.Fatalf("分配版本 = %d，期望 %d", got, version+1)
	}

	for _, id := range batch {
		writeClusterOffAccount(t, id)
	}
	version = env.controller.tables.AssignVersion()
	watcher.scan(ctx)
	if added, _ := env.flush(); added != len(batch) {
		t.Fatalf("一轮扫描的 %d 个应一次登记：added=%d", len(batch), added)
	}
	if got := env.controller.tables.AssignVersion(); got != version+1 {
		t.Fatalf("50 个目录应只提交一次：分配版本 %d，期望 %d", got, version+1)
	}
	for _, id := range batch {
		if _, ok := openControllerTables(t, env.dir).Account(id); !ok {
			t.Fatalf("%s 没有登记进归属表", id)
		}
	}
}

// TestControllerDeleteRemovesRecord 单个删除与批量删除（3 个）之后一次 flush 删掉记录；账户正在使用、删除失败（没有移出账户池）时不记下、
// 记录保留；移出账户池之后清理失败（先删掉账户的固定出口，删除时 headers.Remove 报错、DeleteAccount 返回错误）时照样删掉记录；
// 删除之后、flush 之前同名目录又放回来（目录扫描重新载入）时记录保留（epoch 不变，D16）。每次移出账户池的删除都唤醒登记协程（约 1 秒后
// 写进归属表，不等每分钟的兜底），删除失败时不唤醒：登记协程先停掉，唤醒留在通道里核对
func TestControllerDeleteRemovesRecord(t *testing.T) {
	const (
		single  = "delete-a@example.com"
		busy    = "delete-busy@example.com"
		cleanup = "delete-cleanup@example.com"
		back    = "delete-back@example.com"
	)
	bulk := []string{"delete-b@example.com", "delete-c@example.com", "delete-d@example.com"}
	ids := append([]string{single, busy, cleanup, back}, bulk...)
	env := newControllerTestEnv(t, controllerTestOptions{accounts: ids})
	ctx := context.Background()
	for _, id := range ids {
		if _, ok := env.controller.tables.Account(id); !ok {
			t.Fatalf("%s 应已收编", id)
		}
	}
	env.controller.stop()
	assertNoControllerKick(t, env.controller, "收编")

	if err := env.manager.DeleteAccount(ctx, single); err != nil {
		t.Fatal(err)
	}
	takeControllerKick(t, env.controller, "单个删除")
	if _, removed := controllerPending(env.controller); !slices.Equal(removed, []string{single}) {
		t.Fatalf("删除应记下：%v", removed)
	}
	if _, removed := env.flush(); removed != 1 {
		t.Fatalf("flush 应删掉 1 条记录：%d", removed)
	}
	if _, ok := env.controller.tables.Account(single); ok {
		t.Fatal("单个删除之后记录应已删掉")
	}

	result, err := env.manager.DeleteAccounts(ctx, api.BulkDeleteInput{AccountIDs: bulk})
	if err != nil || len(result.Failed) != 0 {
		t.Fatalf("批量删除：%+v %v", result, err)
	}
	takeControllerKick(t, env.controller, "批量删除")
	if _, removed := env.flush(); removed != len(bulk) {
		t.Fatalf("flush 应删掉 %d 条记录：%d", len(bulk), removed)
	}
	for _, id := range bulk {
		if _, ok := openControllerTables(t, env.dir).Account(id); ok {
			t.Fatalf("批量删除之后 %s 的记录应已删掉", id)
		}
	}

	// 账户正在使用（有独占等待）：删除失败，账户还在账户池里，不记下删除
	reservation, err := env.admin().pool.ReserveAccount(busy)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.manager.DeleteAccount(ctx, busy); err == nil {
		t.Fatal("正在使用的账户删除应失败")
	}
	reservation.Cancel()
	if _, removed := controllerPending(env.controller); len(removed) != 0 {
		t.Fatalf("删除失败时不应记下：%q", removed)
	}
	assertNoControllerKick(t, env.controller, "删除失败")
	env.flush()
	if _, ok := env.controller.tables.Account(busy); !ok {
		t.Fatal("删除失败的账户记录应保留")
	}

	// 移出账户池之后清理失败：DeleteAccount 返回错误，账户已经不在账户池、目录已经删掉，记录照样删掉
	if err := env.admin().headers.Remove(cleanup); err != nil {
		t.Fatal(err)
	}
	if err := env.manager.DeleteAccount(ctx, cleanup); err == nil {
		t.Fatal("固定出口已不在时删除应返回清理失败的错误")
	}
	takeControllerKick(t, env.controller, "清理失败的删除")
	if _, ok := env.admin().pool.StatusOf(cleanup); ok {
		t.Fatal("清理失败之前账户应已移出账户池")
	}
	if _, removed := env.flush(); removed != 1 {
		t.Fatalf("清理失败的删除同样应删掉记录：%d", removed)
	}
	if _, ok := env.controller.tables.Account(cleanup); ok {
		t.Fatal("清理失败的删除之后记录应已删掉")
	}

	// 删除之后、flush 之前同名目录又放回来：账户又在账户池里，记录保留
	before, _ := env.controller.tables.Account(back)
	if err := env.manager.DeleteAccount(ctx, back); err != nil {
		t.Fatal(err)
	}
	takeControllerKick(t, env.controller, "删除")
	accountDisableNotes.set(back, "测试：手动停用", false)
	writeClusterOffAccount(t, back)
	newTestWatcher(env.admin()).scan(ctx)
	if _, ok := env.admin().pool.StatusOf(back); !ok {
		t.Fatal("放回来的账户应已重新载入")
	}
	if _, removed := controllerPending(env.controller); !slices.Equal(removed, []string{back}) {
		t.Fatalf("删除应记下：%v", removed)
	}
	if _, removed := env.flush(); removed != 0 {
		t.Fatalf("账户又在账户池里时不应删掉记录：%d", removed)
	}
	if after, ok := env.controller.tables.Account(back); !ok || after.Epoch != before.Epoch || !after.Updated.Equal(before.Updated) {
		t.Fatalf("放回来的账户记录应原样保留：%+v → %+v %t", before, after, ok)
	}
}

// TestControllerWatcherMissingKeepsRecord 手动删掉账户目录：目录扫描把账户移出账户池，但不是删除，记录保留（D16）
func TestControllerWatcherMissingKeepsRecord(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	gone := clusterOffAccounts[0]
	if err := os.RemoveAll(filepath.Join("auth", gone)); err != nil {
		t.Fatal(err)
	}
	watcher := newTestWatcher(env.admin())
	for range accountMissingScans {
		watcher.scan(context.Background())
	}
	if _, ok := env.admin().pool.StatusOf(gone); ok {
		t.Fatal("目录被删掉的账户应已移出账户池")
	}
	if _, removed := controllerPending(env.controller); len(removed) != 0 {
		t.Fatalf("目录扫描移出账户池不应记下删除：%q", removed)
	}
	version := env.controller.tables.AssignVersion()
	env.flush()
	if _, ok := openControllerTables(t, env.dir).Account(gone); !ok || env.controller.tables.AssignVersion() != version {
		t.Fatal("目录被手动删掉的账户记录应保留，也不应提交")
	}
}

// TestControllerRegistrarBatches 登记协程合并写入（synctest：主控、归属表、唤醒通道、ctx 与登记协程都在气泡里建）：一连 100 个 noteAdded，
// 600 毫秒后再来一个，合并窗口不因后来的唤醒延长：第一个唤醒之后 1 秒提交一次、登记全部 101 个；之后空闲 60 秒的兜底 flush 没有变化、不提交；
// 提交失败（L18）时改动留着，没有新的唤醒也由下一分钟的兜底 flush 重试成功；端口段变了（固定表里停用了一个端口，没有人唤醒）同样由兜底
// flush 照抄进 ports.json；ctx 结束时最后 flush 一次，提交攒下的
func TestControllerRegistrarBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "runtime", "cluster")
		tables, _, err := cluster.OpenTables(dir)
		if err != nil {
			t.Fatal(err)
		}
		state, err := cluster.NewControllerState(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		controller := newClusterControllerRuntime(dir, tables, state, false, nil, time.Now)
		var (
			mu       sync.Mutex
			attempts int
			commits  int
			fail     bool
			logs     []string
			excluded map[int]time.Time
			fixed    bool
		)
		controller.commit = func(change cluster.TablesChange, now time.Time) (uint64, error) {
			mu.Lock()
			defer mu.Unlock()
			attempts++
			if fail {
				fail = false
				return 0, errors.New("磁盘满了")
			}
			commits++
			return tables.Commit(change, now)
		}
		counts := func() (int, int) {
			mu.Lock()
			defer mu.Unlock()
			return attempts, commits
		}
		controller.log = func(level, message string) {
			mu.Lock()
			defer mu.Unlock()
			logs = append(logs, level+" "+message)
		}
		controller.accountIDs = func() ([]string, bool) { return nil, true }
		controller.segment = func() (int, int, bool, map[int]time.Time) {
			mu.Lock()
			defer mu.Unlock()
			return 20001, 20002, fixed, maps.Clone(excluded)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		controller.start(ctx)

		for index := range 100 {
			controller.noteAdded(fmt.Sprintf("burst-%03d@example.com", index))
		}
		synctest.Wait()
		if _, got := counts(); got != 0 {
			t.Fatalf("合并窗口之内不应提交：%d 次", got)
		}
		time.Sleep(600 * time.Millisecond)
		controller.noteAdded("burst-late@example.com")
		time.Sleep(clusterRegistrarDebounce - 600*time.Millisecond)
		synctest.Wait()
		if _, got := counts(); got != 1 || len(tables.Accounts()) != 101 {
			t.Fatalf("第一个唤醒之后 1 秒应提交一次（窗口不延长）、登记 101 个：%d 次、%d 个", got, len(tables.Accounts()))
		}

		time.Sleep(clusterRegistrarTick)
		synctest.Wait()
		if attempted, got := counts(); attempted != 1 || got != 1 {
			t.Fatalf("没有变化时兜底 flush 不应提交：试了 %d 次、提交 %d 次", attempted, got)
		}

		// 提交失败：L18，改动留着；restorePending 不唤醒，只有下一分钟的兜底 flush 重试
		mu.Lock()
		fail = true
		mu.Unlock()
		controller.noteAdded("retry@example.com")
		time.Sleep(clusterRegistrarDebounce)
		synctest.Wait()
		if attempted, got := counts(); attempted != 2 || got != 1 {
			t.Fatalf("合并窗口之后应试提交一次且失败：试了 %d 次、提交 %d 次", attempted, got)
		}
		if _, ok := tables.Account("retry@example.com"); ok {
			t.Fatal("提交失败时不应登记")
		}
		mu.Lock()
		failed := slices.Clone(logs)
		mu.Unlock()
		if !slices.Equal(failed, []string{"WARN " + clusterLogTablesCommitFailed("磁盘满了")}) {
			t.Fatalf("应写一行 L18：%q", failed)
		}
		time.Sleep(clusterRegistrarTick)
		synctest.Wait()
		if attempted, got := counts(); attempted != 3 || got != 2 {
			t.Fatalf("下一分钟的兜底 flush 应重试成功：试了 %d 次、提交 %d 次", attempted, got)
		}
		if _, ok := tables.Account("retry@example.com"); !ok {
			t.Fatal("兜底 flush 重试成功之后应已登记")
		}
		controller.flushMu.Lock()
		lastErr := controller.lastErr
		controller.flushMu.Unlock()
		if lastErr != "" {
			t.Fatalf("成功之后 L18 的去重应清掉：%q", lastErr)
		}

		// 端口段变了（开启固定分配、固定表里停用了 20002）：没有唤醒，兜底 flush 照抄进 ports.json
		excludedAt := time.Now().Add(-time.Hour)
		mu.Lock()
		fixed, excluded = true, map[int]time.Time{20002: excludedAt}
		mu.Unlock()
		time.Sleep(clusterRegistrarTick)
		synctest.Wait()
		if _, got := counts(); got != 3 {
			t.Fatalf("端口段变了时兜底 flush 应提交一次：%d 次", got)
		}
		segment, ports := tables.Ports()
		if segment != (cluster.PortSegment{Start: 20001, End: 20002}) || len(ports) != 2 || !ports[20002].Excluded.Equal(excludedAt) ||
			!ports[20001].Excluded.IsZero() {
			t.Fatalf("兜底 flush 之后端口段 %+v，端口 %v", segment, ports)
		}

		controller.noteAdded("tail@example.com")
		cancel()
		controller.stop()
		if _, got := counts(); got != 4 {
			t.Fatalf("停止时应最后提交一次：%d 次", got)
		}
		if _, ok := tables.Account("tail@example.com"); !ok {
			t.Fatal("停止时的最后一次 flush 应登记攒下的账户")
		}
	})
}

// controllerCreateAdmin 为假的管理端：添加与导入账户成功（或按 fail 失败），把账户 ID 记进假的账户池
type controllerCreateAdmin struct {
	api.AdminService
	mu   sync.Mutex
	ids  []string
	fail bool
}

func (admin *controllerCreateAdmin) add(ids ...string) {
	admin.mu.Lock()
	defer admin.mu.Unlock()
	admin.ids = append(admin.ids, ids...)
}

func (admin *controllerCreateAdmin) accountIDs() ([]string, bool) {
	admin.mu.Lock()
	defer admin.mu.Unlock()
	return slices.Clone(admin.ids), true
}

func (admin *controllerCreateAdmin) CreateAccount(context.Context, api.AccountCreateInput) (api.AdminAccount, error) {
	if admin.fail {
		return api.AdminAccount{}, errors.New("登录没有完成")
	}
	admin.add("created@example.com")
	return api.AdminAccount{ID: "created@example.com"}, nil
}

func (admin *controllerCreateAdmin) ImportChromeAccounts(context.Context, api.ChromeImportInput) (api.ChromeImportResult, error) {
	admin.add("imported-a@example.com", "imported-b@example.com")
	return api.ChromeImportResult{}, nil
}

// takeControllerKick 断言 controller 收到过唤醒并取走它（登记协程没有运行时唤醒留在通道里）
func takeControllerKick(t *testing.T, controller *clusterControllerRuntime, name string) {
	t.Helper()
	select {
	case <-controller.kick:
	default:
		t.Fatalf("%s 之后应唤醒登记协程", name)
	}
}

// assertNoControllerKick 断言 controller 没有没处理的唤醒
func assertNoControllerKick(t *testing.T, controller *clusterControllerRuntime, name string) {
	t.Helper()
	select {
	case <-controller.kick:
		t.Fatalf("%s 之后不应唤醒登记协程", name)
	default:
	}
}

// TestControllerCreateImportRegisters 管理器的添加与 Chrome 导入（不经目录扫描）之后唤醒登记协程（成败都唤醒），flush 按账户池登记
func TestControllerCreateImportRegisters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime", "cluster")
	tables, _, err := cluster.OpenTables(dir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := cluster.NewControllerState(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	controller := newClusterControllerRuntime(dir, tables, state, false, nil, time.Now)
	admin := &controllerCreateAdmin{}
	controller.accountIDs = admin.accountIDs
	manager := &runtimeManager{
		cluster: clusterStartup{mode: clusterController, dir: dir, controller: controller}.runtime(),
		current: &runtimeGeneration{admin: admin},
	}
	ctx := context.Background()
	takeKick := func(name string) {
		t.Helper()
		takeControllerKick(t, controller, name)
	}

	if _, err := manager.CreateAccount(ctx, api.AccountCreateInput{}); err != nil {
		t.Fatal(err)
	}
	takeKick("添加账户")
	if added, _, err := controller.flush(); err != nil || added != 1 {
		t.Fatalf("flush：added=%d err=%v", added, err)
	}
	if _, ok := tables.Account("created@example.com"); !ok {
		t.Fatal("添加的账户应已登记")
	}

	if _, err := manager.ImportChromeAccounts(ctx, api.ChromeImportInput{}); err != nil {
		t.Fatal(err)
	}
	takeKick("Chrome 导入")
	if added, _, err := controller.flush(); err != nil || added != 2 {
		t.Fatalf("flush：added=%d err=%v", added, err)
	}

	admin.fail = true
	if _, err := manager.CreateAccount(ctx, api.AccountCreateInput{}); err == nil {
		t.Fatal("假的添加应失败")
	}
	takeKick("添加失败")
}

// setPortEnd 在管理页把 IP 池的端口段结尾（PROXY_POOL_PORT_END，热更新）改为 end 并保存（PUT /api/config），要求 200
func (env *controllerTestEnv) setPortEnd(end int) {
	env.t.Helper()
	recorder := env.do(http.MethodGet, "/api/config", "")
	if recorder.Code != http.StatusOK {
		env.t.Fatalf("读取设置：%d %s", recorder.Code, recorder.Body.String())
	}
	var value map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &value); err != nil {
		env.t.Fatal(err)
	}
	pool, ok := value["proxy_pool"].(map[string]any)
	if !ok {
		env.t.Fatalf("设置里没有 proxy_pool：%s", recorder.Body.String())
	}
	pool["port_end"] = end
	body, err := json.Marshal(value)
	if err != nil {
		env.t.Fatal(err)
	}
	if recorder := env.do(http.MethodPut, "/api/config", string(body)); recorder.Code != http.StatusOK {
		env.t.Fatalf("保存设置：%d %s", recorder.Code, recorder.Body.String())
	}
}

// TestControllerPortsResync 管理页改端口段（PROXY_POOL_PORT_END，热更新）之后 flush：ports.json 跟着增减端口；固定表里停用、恢复一个
// 已有记录的端口（换 IP）之后 flush：停用时刻照抄进它的记录、恢复时清掉，各提交一次；IP 池自始至终没有启用集群约束（D2）
func TestControllerPortsResync(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	assertPoolClusterNil(t, env.manager)
	for _, end := range []int{20005, 20002} {
		env.setPortEnd(end)
		env.flush()
		assertPoolClusterNil(t, env.manager)
		segment, ports := openControllerTables(t, env.dir).Ports()
		if segment != (cluster.PortSegment{Start: 20001, End: end}) || len(ports) != end-20000 {
			t.Fatalf("端口段改为 20001-%d 之后：端口段 %+v，端口 %v", end, segment, ports)
		}
		for port := 20001; port <= end; port++ {
			if record, ok := ports[port]; !ok || record.Owner != cluster.OwnerLocal || record.Role != cluster.PortAssigned {
				t.Fatalf("端口 %d 的记录 = %+v %t", port, record, ok)
			}
		}
	}

	excludedAt := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	for _, step := range []struct {
		name string
		at   time.Time
	}{{"停用", excludedAt}, {"恢复", time.Time{}}} {
		pool := env.manager.proxyPool
		pool.mu.Lock()
		if pool.fixed.excluded == nil {
			pool.fixed.excluded = make(map[int]time.Time)
		}
		if step.at.IsZero() {
			delete(pool.fixed.excluded, 20002)
		} else {
			pool.fixed.excluded[20002] = step.at
		}
		pool.mu.Unlock()
		version := env.controller.tables.AssignVersion()
		env.flush()
		segment, ports := openControllerTables(t, env.dir).Ports()
		if segment != (cluster.PortSegment{Start: 20001, End: 20002}) || len(ports) != 2 || !ports[20002].Excluded.Equal(step.at) ||
			!ports[20001].Excluded.IsZero() || ports[20002].Owner != cluster.OwnerLocal || ports[20002].Role != cluster.PortAssigned {
			t.Fatalf("%s 20002 之后：端口段 %+v，端口 %v", step.name, segment, ports)
		}
		if got := env.controller.tables.AssignVersion(); got != version+1 {
			t.Fatalf("%s 20002 应提交一次：分配版本 %d，期望 %d", step.name, got, version+1)
		}
	}
	assertPoolClusterNil(t, env.manager)
}

// TestControllerPortsKeepNodeOwned 端口表里有属于节点的端口记录（合成的，C2 不会产生；C4 起由分配决定）：主控启动与之后的 flush 都不改
// 端口段与端口记录（不把节点的端口改回本机、不删段外的记录、不补段内缺的），管理页改了端口段也一样；没有别的改动时不提交
func TestControllerPortsKeepNodeOwned(t *testing.T) {
	var before []byte
	env := newControllerTestEnv(t, controllerTestOptions{before: func(t *testing.T, dir string) {
		writeControllerState(t, dir)
		commitControllerTables(t, dir, cluster.TablesChange{
			Accounts: localAccountRecords(clusterOffAccounts...),
			Segment:  &cluster.PortSegment{Start: 20001, End: 20002},
			Ports: map[int]*cluster.PortRecord{
				20001: {Owner: "n-0a1b", Role: cluster.PortAssigned},
				20002: {Owner: cluster.OwnerLocal, Role: cluster.PortAssigned},
				20009: {Owner: cluster.OwnerLocal, Role: cluster.PortAssigned},
			},
		})
		data, err := os.ReadFile(filepath.Join(dir, "ports.json"))
		if err != nil {
			t.Fatal(err)
		}
		before = data
	}})
	assertPorts := func(when string) {
		t.Helper()
		if after, err := os.ReadFile(filepath.Join(env.dir, "ports.json")); err != nil || string(after) != string(before) {
			t.Fatalf("%s ports.json 不应改动：\n之前 %s\n之后 %s（%v）", when, before, after, err)
		}
		if version := env.controller.tables.AssignVersion(); version != 1 {
			t.Fatalf("%s 不应提交：分配版本 %d", when, version)
		}
	}
	assertPorts("启动之后")
	env.flush()
	assertPorts("flush 之后")
	env.setPortEnd(20005)
	env.flush()
	assertPorts("改端口段之后")
}

// TestControllerStaticUnfixedWarning 静态 IP 池没有开启固定分配：启动时 L22，摘要带这条提示，ports.json 没有端口段与端口；动态 IP 池没有
func TestControllerStaticUnfixedWarning(t *testing.T) {
	t.Run("静态不固定", func(t *testing.T) {
		env := newControllerTestEnv(t, controllerTestOptions{pool: &config.ProxyPool{
			Mode: config.ProxyPoolStatic, URL: "http://127.0.0.1:20001", PortStart: 20001, PortEnd: 20003,
		}})
		if got := logsWithPrefix(env.manager.requests, clusterLogStaticUnfixed()); len(got) != 1 {
			t.Fatalf("应有一行 L22：%q", serviceLogMessages(env.manager.requests))
		}
		if summary := env.controller.summary(); !slices.Equal(summary.Warnings, []string{clusterLogStaticUnfixed()}) {
			t.Fatalf("摘要的提示 = %q", summary.Warnings)
		}
		if segment, ports := openControllerTables(t, env.dir).Ports(); segment != (cluster.PortSegment{}) || len(ports) != 0 {
			t.Fatalf("不是静态固定分配时不应照抄端口：%+v %v", segment, ports)
		}
	})
	t.Run("动态", func(t *testing.T) {
		env := newControllerTestEnv(t, controllerTestOptions{pool: &config.ProxyPool{
			Mode: config.ProxyPoolDynamic, URL: "http://customer-a1-sessid-{session}:secret@127.0.0.1:58688",
		}})
		if got := logsWithPrefix(env.manager.requests, "集群主控：IP 池"); len(got) != 0 {
			t.Fatalf("动态 IP 池不应提示：%q", got)
		}
		if summary := env.controller.summary(); len(summary.Warnings) != 0 {
			t.Fatalf("摘要的提示 = %q", summary.Warnings)
		}
	})
}

// TestControllerRejectsMultiAuthStates 主控在管理页把账户目录改成逗号分隔的多个路径：400 invalid_config，.env 不改
func TestControllerRejectsMultiAuthStates(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	before, err := os.ReadFile(".env")
	if err != nil {
		t.Fatal(err)
	}
	recorder := env.do(http.MethodGet, "/api/config", "")
	var value map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	value["auth_states"] = "a,b"
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	recorder = env.do(http.MethodPut, "/api/config", string(body))
	var payload struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	want := "集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录，不能是逗号分隔的多个路径"
	if recorder.Code != http.StatusBadRequest || payload.Error.Code != "invalid_config" || payload.Error.Message != want {
		t.Fatalf("应为 400 invalid_config：%d %s", recorder.Code, recorder.Body.String())
	}
	if after, err := os.ReadFile(".env"); err != nil || string(after) != string(before) {
		t.Fatalf(".env 不应改动：%v", err)
	}
}

// TestControllerBootRecorded 主控与集群模式关闭一样记下初始实例（D3）：AUTO_START=true 时自动启动直接启动它，“运行时装配 | 1/3”只有一行
func TestControllerBootRecorded(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{autoStart: true})
	manager := env.manager
	initial := manager.generation()
	manager.mu.RLock()
	recorded := manager.boot != nil && manager.boot.generation == initial
	manager.mu.RUnlock()
	if !recorded {
		t.Fatal("主控在 AUTO_START=true 时应记下初始实例")
	}
	built := countFactory(manager)
	ctx := context.Background()
	runAutoStart(ctx, manager)
	if _, err := manager.StopService(ctx); err != nil {
		t.Fatal(err)
	}
	if built.Load() != 0 || manager.generation() != initial {
		t.Fatalf("自动启动应直接启动初始实例：装配 %d 次，当前实例已更换=%t", built.Load(), manager.generation() != initial)
	}
	if count := countBootLogs(manager.requests, "运行时装配 | 1/3"); count != 1 {
		t.Fatalf("“运行时装配 | 1/3”应只有 1 行，实际 %d 行：%q", count, serviceLogMessages(manager.requests))
	}
}

// TestControllerCorruptStateRefusesStart 主控的文件读不出来时拒绝启动（D11），错误按约定的文案、不带绝对路径，不改写任何文件：
// state.json 坏了；accounts.json 坏了（没有 state.json 时也不新建它）
func TestControllerCorruptStateRefusesStart(t *testing.T) {
	useClusterGOOS(t, "linux")
	for _, test := range []struct {
		name   string
		write  func(t *testing.T, dir string)
		prefix string
		files  []string // 拒绝之后 runtime/cluster 下应有的文件（内容不变）
	}{
		{
			name:   "state.json 坏了",
			write:  func(t *testing.T, dir string) { writeClusterModeStateFile(t, dir, "corrupt") },
			prefix: "集群：主控身份文件读不出来（runtime/cluster/state.json），请修复或移走后重启 | 错误=解析 state.json: ",
			files:  []string{cluster.ControllerStateFile},
		},
		{
			name: "state.json 无效",
			write: func(t *testing.T, dir string) {
				writeClusterModeRaw(t, filepath.Join(dir, cluster.ControllerStateFile), []byte(`{"version":2}`))
			},
			prefix: "集群：主控身份文件读不出来（runtime/cluster/state.json），请修复或移走后重启 | 错误=state.json: 主控身份的 version 不对",
			files:  []string{cluster.ControllerStateFile},
		},
		{
			name: "accounts.json 坏了",
			write: func(t *testing.T, dir string) {
				writeClusterModeRaw(t, filepath.Join(dir, "accounts.json"), []byte("not json"))
			},
			prefix: "集群：归属表读不出来（runtime/cluster），请修复或移走后重启 | 错误=解析 accounts.json: ",
			files:  []string{"accounts.json"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "runtime", "cluster")
			test.write(t, dir)
			before := clusterModeTree(t, dir)
			startup, err := prepareClusterStartup(filepath.Join(root, ".env"),
				clusterModeTestConfig(t, "controller", filepath.Join(root, "auth")), time.Now)
			if err == nil || !strings.HasPrefix(err.Error(), test.prefix) {
				t.Fatalf("错误 = %v\n期望以 %q 开头", err, test.prefix)
			}
			if startup.controller != nil || startup.mode != clusterOff {
				t.Fatalf("拒绝启动时 startup 应为零值：%+v", startup)
			}
			assertClusterLogPathless(t, err.Error(), root)
			if after := clusterModeTree(t, dir); !slices.Equal(before, after) {
				t.Fatalf("拒绝启动时不应改写任何文件：\n之前 %v\n之后 %v", before, after)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			if !slices.Equal(names, test.files) {
				t.Fatalf("runtime/cluster = %v，期望 %v", names, test.files)
			}
		})
	}
}

// TestControllerRefusalReportsModeRepairs 以主控启动被拒绝时，读不出来之前已经改掉的过宽权限照样写明（接在拒绝的错误后面，“；判定提示：”），
// 文件内容不改：state.json 坏了、权限 0644（目录 0755 没到修正那一步）；没有 state.json、accounts.json 坏了、权限 0644，目录 0755（目录与
// accounts.json 都改了，不新建 state.json）；CLUSTER_MODE 取值无效按 state.json 以主控启动、accounts.json 坏了（判定的 L26 同样接在后面）
func TestControllerRefusalReportsModeRepairs(t *testing.T) {
	useClusterGOOS(t, "linux")
	for _, test := range []struct {
		name    string
		mode    string
		write   func(t *testing.T, dir string)
		prefix  string
		hints   []string
		corrupt string            // 坏了的文件（内容原样留着）
		modes   map[string]uint32 // 拒绝之后的权限（"" 为 runtime/cluster）
		files   []string          // 拒绝之后 runtime/cluster 下的文件
	}{
		{
			name: "state.json 坏了",
			mode: "controller",
			write: func(t *testing.T, dir string) {
				writeClusterModeStateFile(t, dir, "corrupt")
				chmodClusterTest(t, filepath.Join(dir, cluster.ControllerStateFile), 0o644)
				chmodClusterTest(t, dir, 0o755)
			},
			prefix:  "集群：主控身份文件读不出来（runtime/cluster/state.json），请修复或移走后重启 | 错误=解析 state.json: ",
			hints:   []string{clusterLogFileModeRepaired(cluster.ControllerStateFile)},
			corrupt: cluster.ControllerStateFile,
			modes:   map[string]uint32{"": 0o755, cluster.ControllerStateFile: 0o600},
			files:   []string{cluster.ControllerStateFile},
		},
		{
			name: "accounts.json 坏了",
			mode: "controller",
			write: func(t *testing.T, dir string) {
				writeClusterModeRaw(t, filepath.Join(dir, "accounts.json"), []byte("not json"))
				chmodClusterTest(t, filepath.Join(dir, "accounts.json"), 0o644)
				chmodClusterTest(t, dir, 0o755)
			},
			prefix:  "集群：归属表读不出来（runtime/cluster），请修复或移走后重启 | 错误=解析 accounts.json: ",
			hints:   []string{clusterLogDirModeRepaired("cluster"), clusterLogFileModeRepaired("accounts.json")},
			corrupt: "accounts.json",
			modes:   map[string]uint32{"": 0o700, "accounts.json": 0o600},
			files:   []string{"accounts.json"},
		},
		{
			name: "取值无效按主控、accounts.json 坏了",
			mode: "bogus",
			write: func(t *testing.T, dir string) {
				writeClusterModeStateFile(t, dir, "null")
				writeClusterModeRaw(t, filepath.Join(dir, "accounts.json"), []byte("not json"))
			},
			prefix:  "集群：归属表读不出来（runtime/cluster），请修复或移走后重启 | 错误=解析 accounts.json: ",
			hints:   []string{clusterLogInvalidModeController("bogus")},
			corrupt: "accounts.json",
			modes:   map[string]uint32{"": 0o700, "accounts.json": 0o600, cluster.ControllerStateFile: 0o600},
			files:   []string{"accounts.json", cluster.ControllerStateFile},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "runtime", "cluster")
			test.write(t, dir)
			before, err := os.ReadFile(filepath.Join(dir, test.corrupt))
			if err != nil {
				t.Fatal(err)
			}
			_, err = prepareClusterStartup(filepath.Join(root, ".env"), clusterModeTestConfig(t, test.mode, filepath.Join(root, "auth")), time.Now)
			suffix := "；判定提示：" + strings.Join(test.hints, "；")
			if err == nil || !strings.HasPrefix(err.Error(), test.prefix) || !strings.HasSuffix(err.Error(), suffix) {
				t.Fatalf("错误 = %v\n期望以 %q 开头、以 %q 结尾", err, test.prefix, suffix)
			}
			assertClusterLogPathless(t, err.Error(), root)
			if after, err := os.ReadFile(filepath.Join(dir, test.corrupt)); err != nil || string(after) != string(before) {
				t.Fatalf("%s 的内容应原样留着：%q %v", test.corrupt, after, err)
			}
			for name, want := range test.modes {
				if info, err := os.Stat(filepath.Join(dir, name)); err != nil || uint32(info.Mode().Perm()) != want {
					t.Fatalf("%q 的权限应为 %o：%v %v", name, want, info, err)
				}
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, entry := range entries {
				names = append(names, entry.Name())
			}
			if !slices.Equal(names, test.files) {
				t.Fatalf("runtime/cluster = %v，期望 %v", names, test.files)
			}
		})
	}
}

// chmodClusterTest 改 path 的权限（测试准备过宽的权限）
func chmodClusterTest(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// TestRepairTableModesMatchesOpenTables 主控自己做的归属表权限检查（repairTableModes）与 cluster.OpenTables 的一致：同样的目录（0755）与
// 两个文件（0644）修正出同样的提示、同样的顺序（文件名与文案不会与 C1 走散），修正之后 OpenTables 不再有提示
func TestRepairTableModesMatchesOpenTables(t *testing.T) {
	prepare := func() string {
		dir := filepath.Join(t.TempDir(), "runtime", "cluster")
		commitControllerTables(t, dir, cluster.TablesChange{Accounts: localAccountRecords("a@example.com")})
		for _, name := range clusterTableFiles {
			chmodClusterTest(t, filepath.Join(dir, name), 0o644)
		}
		chmodClusterTest(t, dir, 0o755)
		return dir
	}
	_, want, err := cluster.OpenTables(prepare())
	if err != nil {
		t.Fatal(err)
	}
	if len(want) != 3 {
		t.Fatalf("OpenTables 应修正目录与两个文件：%q", want)
	}
	dir := prepare()
	got, err := repairTableModes(dir)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("repairTableModes = %q（%v），期望与 OpenTables 相同的 %q", got, err, want)
	}
	if _, notes, err := cluster.OpenTables(dir); err != nil || len(notes) != 0 {
		t.Fatalf("修正之后 OpenTables 不应再有提示：%q %v", notes, err)
	}
}

// TestControllerInvalidModeResumes CLUSTER_MODE 取值无效、state.json 读得出来且主控开着：按主控启动（D21），启动提示带 L26，不收编
func TestControllerInvalidModeResumes(t *testing.T) {
	useClusterGOOS(t, "linux")
	root := t.TempDir()
	dir := filepath.Join(root, "runtime", "cluster")
	writeClusterModeStateFile(t, dir, "null")
	startup, err := prepareClusterStartup(filepath.Join(root, ".env"), clusterModeTestConfig(t, "bogus", filepath.Join(root, "auth")), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if startup.mode != clusterController || startup.controller == nil || startup.controller.adopt {
		t.Fatalf("应按主控启动、不是收编：%+v", startup)
	}
	want := []string{clusterLogInvalidModeController("bogus")}
	if !slices.Equal(startup.warnings, want) {
		t.Fatalf("启动提示 = %q，期望 %q", startup.warnings, want)
	}
}

// TestControllerSummary 主控的服务器页摘要逐字为 {"mode":"controller","controller_id":"c-…","nodes":0,"local_accounts":4,"warnings":[]}；
// 多服务器设置为 controller 与容量键的默认值（C3 起回答全部设置，见 cluster_settings_test.go；修改见 cluster_switch_test.go）
func TestControllerSummary(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	env.controller.mu.Lock()
	controllerID := env.controller.state.ControllerID
	env.controller.mu.Unlock()
	recorder := env.do(http.MethodGet, "/api/cluster/summary", "")
	want := `{"mode":"controller","controller_id":"` + controllerID + `","nodes":0,"local_accounts":4,"warnings":[]}` + "\n"
	if recorder.Code != http.StatusOK || recorder.Body.String() != want {
		t.Fatalf("摘要 = %d %q，期望 %q", recorder.Code, recorder.Body.String(), want)
	}
	if recorder := env.do(http.MethodGet, "/api/cluster/settings", ""); recorder.Code != http.StatusOK ||
		recorder.Body.String() != clusterSettingsFullBody(t, nil, nil, false) {
		t.Fatalf("设置 = %d %q", recorder.Code, recorder.Body.String())
	}
}

// TestControllerCommitErrorDedupe 归属表提交失败：同一个错误连续两次只写一行 L18（不带绝对路径），攒下的改动保留；成功一次之后提交了
// 攒下的；之后再失败又写一行 L18
func TestControllerCommitErrorDedupe(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "runtime", "cluster")
	tables, _, err := cluster.OpenTables(dir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := cluster.NewControllerState(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	controller := newClusterControllerRuntime(dir, tables, state, false, nil, time.Now)
	var logs []string
	controller.log = func(level, message string) { logs = append(logs, level+" "+message) }
	controller.accountIDs = func() ([]string, bool) { return nil, true }
	fail := true
	controller.commit = func(change cluster.TablesChange, now time.Time) (uint64, error) {
		if fail {
			return 0, fmt.Errorf("写入 %s: 磁盘满了", filepath.Join(dir, "accounts.json"))
		}
		return tables.Commit(change, now)
	}
	failure := "WARN " + clusterLogTablesCommitFailed("写入 cluster/accounts.json: 磁盘满了")

	controller.noteAdded("first@example.com")
	for range 2 {
		if _, _, err := controller.flush(); err == nil {
			t.Fatal("提交应失败")
		}
	}
	if !slices.Equal(logs, []string{failure}) {
		t.Fatalf("同一个错误应只写一行 L18：%q", logs)
	}
	assertClusterLogPathless(t, logs[0], root)
	if added, _ := controllerPending(controller); !slices.Equal(added, []string{"first@example.com"}) {
		t.Fatalf("提交失败时应保留攒下的改动：%v", added)
	}

	fail = false
	if added, _, err := controller.flush(); err != nil || added != 1 {
		t.Fatalf("成功的 flush：added=%d err=%v", added, err)
	}
	if _, ok := tables.Account("first@example.com"); !ok {
		t.Fatal("成功之后应提交攒下的账户")
	}
	if added, _ := controllerPending(controller); len(added) != 0 {
		t.Fatalf("成功之后不应再有攒下的改动：%v", added)
	}

	fail = true
	controller.noteAdded("second@example.com")
	if _, _, err := controller.flush(); err == nil {
		t.Fatal("提交应失败")
	}
	if !slices.Equal(logs, []string{failure, failure}) {
		t.Fatalf("成功之后再失败应再写一行 L18：%q", logs)
	}
}

// TestControllerInvalidIDSkipped 账户目录名不能当归属表的账户 ID（超过 200 字节）：不登记，L31 两次 flush 只写一次，日志不带目录名
func TestControllerInvalidIDSkipped(t *testing.T) {
	long := strings.Repeat("x", 190) + "@example.com"
	env := newControllerTestEnv(t, controllerTestOptions{accounts: append(slices.Clone(clusterOffAccounts), long)})
	if _, ok := env.admin().pool.StatusOf(long); !ok {
		t.Fatal("目录名过长的账户照样载入账户池（只是不登记）")
	}
	if _, ok := env.controller.tables.Account(long); ok {
		t.Fatal("目录名不能当账户 ID 时不应登记")
	}
	env.controller.noteAdded("later-valid@example.com")
	env.flush()
	lines := logsWithPrefix(env.manager.requests, "集群主控：账户目录名不能登记进归属表")
	want := clusterLogInvalidAccountID("账户 ID 超过 200 字节")
	if !slices.Equal(lines, []string{want}) {
		t.Fatalf("L31 应只有一行 %q：%q", want, lines)
	}
	if strings.Contains(lines[0], long) {
		t.Fatal("L31 不应带目录名")
	}
	if lines := logsWithPrefix(env.manager.requests, "集群主控：已收编本机账户"); len(lines) != 1 || !strings.Contains(lines[0], "| 账户=4 |") {
		t.Fatalf("L15 = %q", lines)
	}
}
