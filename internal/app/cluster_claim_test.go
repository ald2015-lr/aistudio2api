package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 节点的认领、switchGeneration 与状态（cluster_claim.go）。两种环境：
//   - 手工构造的管理器（bootTestEnv 的写法，claimTestEnv）：真实的节点准备（prepareClusterNode：节点目录、暂存、内核与 epoch 表），装配为
//     记录顺序的假实例（入口守卫照常按模式选），用于装配次数、顺序、AUTO_START、停止与退出的交错；
//   - 真实的管理器（newNodeTestEnv：与 runCommand 相同的接线，Go 后端、账户全部手动停用），用于对账移动文件、IP 池与固定表、认证文件状态
//     记录与保存设置的热更新。认领经管理监听的处理器调节点内部接口（来源 127.0.0.1、带节点令牌）。
//
// 等待一律有期限（claimTestDeadline）：期限内没有结束按死锁失败，不用 sleep 当断言

// claimTestDeadline 为等一次认领、一个阻塞点的期限
const claimTestDeadline = 30 * time.Second

// claimTestTime 为手工构造的节点的时钟起点
var claimTestTime = time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)

// testClaim 返回主控 ID 与协议版本都对的认领：accounts 为账户 → epoch，owned、spare 为已分配与备用端口
func testClaim(version uint64, accounts map[string]uint64, owned, spare []int) cluster.Claim {
	claim := cluster.Claim{
		ControllerID: clusterModeTestControllerID, ClusterProto: cluster.ProtoVersion(), AssignVersion: version,
		OwnedPorts: owned, SparePorts: spare,
	}
	for _, id := range slices.Sorted(maps.Keys(accounts)) {
		claim.Accounts = append(claim.Accounts, cluster.ClaimAccount{ID: id, Epoch: accounts[id]})
	}
	return claim
}

// seedNodeEpochs 在 dir（runtime/cluster）下写 epoch 表：epochs 里的账户为 active 记录
func seedNodeEpochs(t *testing.T, dir string, epochs map[string]uint64) {
	t.Helper()
	store, _, err := cluster.OpenEpochs(filepath.Join(dir, clusterEpochsFile))
	if err != nil {
		t.Fatal(err)
	}
	changes := make(map[string]*cluster.EpochEntry, len(epochs))
	for id, epoch := range epochs {
		changes[id] = &cluster.EpochEntry{Epoch: epoch, State: cluster.EpochActive, At: claimTestTime}
	}
	if err := store.Apply(changes, claimTestTime); err != nil {
		t.Fatal(err)
	}
}

// replaceEnvLine 把当前工作目录 .env 里 key 的那一行改成 key=value（其余行不动），没有这一行时失败
func replaceEnvLine(t *testing.T, key, value string) {
	t.Helper()
	data, err := os.ReadFile(".env")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(data), "\n")
	replaced := false
	for index, line := range lines {
		if strings.HasPrefix(line, key+"=") {
			lines[index] = key + "=" + value
			replaced = true
		}
	}
	if !replaced {
		t.Fatalf(".env 里没有 %s", key)
	}
	if err := os.WriteFile(".env", []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
}

// assertAdminCode 断言错误为管理接口的错误：状态码与代码，返回文案
func assertAdminCode(t *testing.T, err error, status int, code string) string {
	t.Helper()
	var operationErr *adminOperationError
	if !errors.As(err, &operationErr) || operationErr.status != status || operationErr.code != code {
		t.Fatalf("错误应为 %d %s：%v", status, code, err)
	}
	return operationErr.message
}

// claimTestOptions 为手工构造的节点的设置
type claimTestOptions struct {
	// autoStart 为 .env 的 AUTO_START；inert 为节点的判定（空为可认领）；pool 为接一个进程级 IP 池（不配置，只用本机端口）
	autoStart bool
	inert     string
	pool      bool
	// accounts 为账户目录下的账户（手动停用），epochs 为 epoch 表里的 active 记录
	accounts []string
	epochs   map[string]uint64
}

// claimTestEnv 为手工构造的节点：当前实例为惰性的假实例，factory 记录装配（账户目录名、入口守卫）并返回新的假实例
type claimTestEnv struct {
	t               *testing.T
	root, auth, dir string
	manager         *runtimeManager
	node            *clusterNodeRuntime
	inert           *runtimeGeneration
	inertAdmin      *bootTestAdmin

	mu          sync.Mutex
	events      []string
	built       []*bootTestAdmin
	generations []*runtimeGeneration
	gates       []clusterEntryGate
	// hook 在装配时（入口守卫选好之后、返回实例之前）调用，launchCtx 为装配的 ctx；返回错误时装配失败
	hook func(launchCtx context.Context, cfg config.Config) error
	// startEntered 不为 nil 时第一个装配出的实例的 StartService 关闭它后阻塞到 ctx 结束
	startEntered chan struct{}
}

// newClaimTestEnv 写 .env（AISTUDIO_AUTH_STATES 为绝对路径、CLUSTER_MODE=node）、账户与 epoch 表，经 prepareClusterNode 准备节点，构造管理器
func newClaimTestEnv(t *testing.T, options claimTestOptions) *claimTestEnv {
	t.Helper()
	clearBootConfigEnv(t)
	// 开发者 shell 里的 CAMOUFOX_PATH 不进节点认 Camoufox 进程的目录（clusterCamoufoxDirs），只认临时目录下的 runtime/camoufox
	t.Setenv("CAMOUFOX_PATH", "")
	useTempCatalogCacheDir(t)
	root := t.TempDir()
	auth := filepath.Join(root, "auth")
	if err := os.MkdirAll(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range options.accounts {
		writeEnableTestAccount(t, auth, id, false)
	}
	envPath := filepath.Join(root, ".env")
	cfg := config.Default()
	cfg.AuthStates = auth
	cfg.WAABackend = config.WAABackendGo
	cfg.AutoStart = options.autoStart
	cfg.Cluster.Mode = config.ClusterModeNode
	if err := cfg.Save(envPath); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(envPath)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "runtime", "cluster")
	if len(options.epochs) > 0 {
		seedNodeEpochs(t, dir, options.epochs)
	}
	inert := options.inert
	if inert == "" {
		inert = clusterInertUnclaimed
	}
	decision := clusterDecision{mode: clusterNode, inert: inert, identity: clusterModeTestIdentity(), authRoot: auth}
	node, _ := prepareClusterNode(dir, decision, func() time.Time { return claimTestTime })
	ctx, cancel := context.WithCancel(context.Background())
	env := &claimTestEnv{t: t, root: root, auth: auth, dir: dir, node: node}
	env.manager = &runtimeManager{
		lifecycle: ctx, configPath: envPath, activeManagement: loaded, requests: newRequestRegistry(ctx), intent: &serviceIntent{},
		apiKey: newAPIKeyHolder(loaded.ProxyAPIKey), cluster: clusterStartup{mode: clusterNode, dir: dir, node: node}.runtime(),
	}
	if options.pool {
		env.manager.proxyPool = newProxyPool(proxyPoolOptions{
			path: filepath.Join(root, "runtime", proxyPoolFileName), requests: env.manager.requests,
		})
		env.manager.proxyPool.setClusterPorts([]int{})
	}
	env.manager.cluster.attachManager(env.manager)
	inertConfig := loaded
	inertConfig.AuthStates = node.emptyAuth
	env.inert, env.inertAdmin = bootTestGeneration("STOPPED", inertConfig)
	inertCounts := env.inertAdmin.counts
	env.inert.lifecycleCancel = func() {
		inertCounts.canceled.Add(1)
		env.record("cancel:inert")
	}
	env.inert.closeRuntime = func() error {
		inertCounts.closed.Add(1)
		env.record("close:inert")
		return nil
	}
	env.manager.current = env.inert
	empty := node.emptyAuth
	env.manager.clusterAuth.Store(&empty)
	env.manager.factory = env.factory
	t.Cleanup(func() {
		env.manager.beginShutdown()
		cancel()
	})
	return env
}

// record 记下一个事件（装配与关闭的顺序）
func (env *claimTestEnv) record(event string) {
	env.mu.Lock()
	defer env.mu.Unlock()
	env.events = append(env.events, event)
}

// recorded 返回事件与装配出的实例
func (env *claimTestEnv) recorded() ([]string, []*bootTestAdmin, []clusterEntryGate) {
	env.mu.Lock()
	defer env.mu.Unlock()
	return slices.Clone(env.events), slices.Clone(env.built), slices.Clone(env.gates)
}

// generation 返回第 index 个装配出的实例
func (env *claimTestEnv) generation(index int) *runtimeGeneration {
	env.mu.Lock()
	defer env.mu.Unlock()
	return env.generations[index]
}

// claimTestAdmin 为装配出的假实例的管理端：StartService 先记下“start:real<序号>”
type claimTestAdmin struct {
	*bootTestAdmin
	started func()
}

func (admin *claimTestAdmin) StartService(ctx context.Context) (api.AdminStatus, error) {
	admin.started()
	return admin.bootTestAdmin.StartService(ctx)
}

// factory 为假装配：按当时的模式选入口守卫（节点：惰性账户目录为 nil，真实账户目录为内核），记下“assemble:<账户目录名>”，调 hook，
// 返回 STOPPED 的假实例（启动时记下“start:real<序号>”，关闭时记下“close:real<序号>”；惰性实例取消生命周期时记下“cancel:inert”）
func (env *claimTestEnv) factory(launchCtx, _ context.Context, cfg config.Config, _ *requestRegistry) (*runtimeGeneration, error) {
	gate, err := env.manager.cluster.gateFor(cfg)
	env.record("assemble:" + filepath.Base(cfg.AuthStates))
	if err == nil && env.hook != nil {
		err = env.hook(launchCtx, cfg)
	}
	if err != nil {
		return nil, err
	}
	generation, admin := bootTestGeneration("STOPPED", cfg)
	env.mu.Lock()
	index := len(env.built)
	if index == 0 && env.startEntered != nil {
		admin.entered = env.startEntered
	}
	env.built = append(env.built, admin)
	env.generations = append(env.generations, generation)
	env.gates = append(env.gates, gate)
	env.mu.Unlock()
	generation.admin = &claimTestAdmin{bootTestAdmin: admin, started: func() { env.record(fmt.Sprintf("start:real%d", index)) }}
	counts := admin.counts
	generation.closeRuntime = func() error {
		counts.closed.Add(1)
		env.record(fmt.Sprintf("close:real%d", index))
		return nil
	}
	return generation, nil
}

// claim 认领一次（期限内没有返回按死锁失败）
func (env *claimTestEnv) claim(claim cluster.Claim) (cluster.ClaimResult, error) {
	env.t.Helper()
	return claimWithin(env.t, env.manager, claim)
}

// claimWithin 在协程里认领、等结果，claimTestDeadline 内没有返回时失败
func claimWithin(t *testing.T, manager *runtimeManager, claim cluster.Claim) (cluster.ClaimResult, error) {
	t.Helper()
	type outcome struct {
		result cluster.ClaimResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := manager.handleClaim(context.Background(), claim)
		done <- outcome{result, err}
	}()
	select {
	case got := <-done:
		return got.result, got.err
	case <-time.After(claimTestDeadline):
		t.Fatalf("认领 %s 内没有返回（死锁？）", claimTestDeadline)
		return cluster.ClaimResult{}, nil
	}
}

// waitClosed 等 ch 关闭，期限内没有时失败
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(claimTestDeadline):
		t.Fatalf("%s 内没有%s", claimTestDeadline, what)
	}
}

// claimResultJSON 返回认领回答的 JSON（列表为 []，比较整份回答用）
func claimResultJSON(t *testing.T, result cluster.ClaimResult) string {
	t.Helper()
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestSwitchGenerationAssemblesOnce 第一次认领只装配一次真实实例（入口守卫为节点内核），换上之后去掉惰性实例的账户目录覆盖；惰性实例的
// 生命周期在启动真实实例之前取消，惰性实例在真实实例装配并启动之后才关闭；AUTO_START=true 时直接启动这个实例（不经 StartService 再装配
// 一次，也不死锁）；L6 一行
func TestSwitchGenerationAssemblesOnce(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{autoStart: true, accounts: []string{"a@example.com"}, epochs: map[string]uint64{"a@example.com": 1}})
	result, err := env.claim(testClaim(1, map[string]uint64{"a@example.com": 1}, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	events, built, gates := env.recorded()
	if !slices.Equal(events, []string{"assemble:auth", "cancel:inert", "start:real0", "cancel:inert", "close:inert"}) {
		t.Fatalf("应装配一次真实实例、取消惰性实例的生命周期、启动真实实例，之后关闭惰性实例：%v", events)
	}
	if len(built) != 1 || gates[0] != clusterEntryGate(env.node.kernel) {
		t.Fatalf("装配 %d 次，入口守卫 %#v，应为一次、节点内核", len(built), gates)
	}
	if env.manager.clusterAuth.Load() != nil || !env.node.claimed.Load() || env.manager.generation() != env.generation(0) {
		t.Fatal("认领之后应去掉账户目录覆盖、已认领、换上真实实例")
	}
	if env.inertAdmin.counts.canceled.Load() < 1 || env.inertAdmin.counts.closed.Load() != 1 || env.inertAdmin.counts.starts.Load() != 0 {
		t.Fatal("惰性实例应取消生命周期并关闭一次、从没启动")
	}
	if built[0].counts.starts.Load() != 1 || built[0].state.Load() != "RUNNING" || !env.manager.intent.running.Load() {
		t.Fatal("AUTO_START=true：应直接启动真实实例")
	}
	if !slices.Equal(result.Kept, []string{"a@example.com"}) || result.State != cluster.NodeStateClaimed || result.NodeID != "n-0a1b" {
		t.Fatalf("回答 %+v", result)
	}
	if countLog(env.manager.requests, clusterLogNodeClaimed(1, 0, 1)) != 1 {
		t.Fatalf("应写一行 L6：%q", serviceLogMessages(env.manager.requests))
	}
}

// TestSwitchGenerationAutoStart AUTO_START=true：认领之后设置“期望运行”、按 AUTO_START 启动真实实例（自动启动生成服务那一行）；
// AUTO_START=false：保持 STOPPED、不设置“期望运行”、没有自动启动那一行，之后管理页启动照常（重新装配一次，入口守卫为节点内核）
func TestSwitchGenerationAutoStart(t *testing.T) {
	const autoStartLine = "自动启动生成服务 | AUTO_START=true"
	t.Run("AUTO_START=true", func(t *testing.T) {
		env := newClaimTestEnv(t, claimTestOptions{autoStart: true})
		if _, err := env.claim(testClaim(1, nil, nil, nil)); err != nil {
			t.Fatal(err)
		}
		_, built, _ := env.recorded()
		if !env.manager.intent.running.Load() || built[0].state.Load() != "RUNNING" || countLog(env.manager.requests, autoStartLine) != 1 {
			t.Fatalf("应启动：期望运行=%t 状态=%v 日志=%q", env.manager.intent.running.Load(), built[0].state.Load(),
				serviceLogMessages(env.manager.requests))
		}
		env.manager.mu.RLock()
		startCancel := env.manager.startCancel
		env.manager.mu.RUnlock()
		if startCancel != nil || built[0].counts.lastStartCtx().Err() == nil {
			t.Fatal("启动结束后应清掉取消句柄、取消启动的 ctx")
		}
	})
	t.Run("AUTO_START=false", func(t *testing.T) {
		env := newClaimTestEnv(t, claimTestOptions{})
		if _, err := env.claim(testClaim(1, nil, nil, nil)); err != nil {
			t.Fatal(err)
		}
		_, built, _ := env.recorded()
		if env.manager.intent.running.Load() || built[0].counts.starts.Load() != 0 || built[0].state.Load() != "STOPPED" ||
			countLog(env.manager.requests, autoStartLine) != 0 {
			t.Fatal("AUTO_START=false：不应启动")
		}
		status, err := env.manager.StartService(context.Background())
		if err != nil || status.State != "RUNNING" {
			t.Fatalf("认领之后管理页启动应成功：%+v %v", status, err)
		}
		_, built, gates := env.recorded()
		if len(built) != 2 || gates[1] != clusterEntryGate(env.node.kernel) || built[1].counts.starts.Load() != 1 {
			t.Fatalf("启动应按真实账户目录重新装配（入口守卫为内核）：%d %#v", len(built), gates)
		}
	})
}

// TestSwitchGenerationFailureStaysInert 装配真实实例失败：500 claim_failed（不带绝对路径）、L9，退回惰性——账户目录覆盖改回 empty-auth、
// 认证文件状态记录改回暂存、没有认领、当前仍是惰性实例；之后的认领照常成功
func TestSwitchGenerationFailureStaysInert(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{})
	hold := authFileStampsHoldPath()
	writeClusterModeRaw(t, hold, []byte(`{"held":true}`))
	env.hook = func(context.Context, config.Config) error {
		if _, err := os.Stat(hold); !errors.Is(err, os.ErrNotExist) {
			t.Error("装配之前应把暂存的记录改回 auth-files.json")
		}
		return fmt.Errorf("装配失败：读取 %s: no space left on device", filepath.Join(env.auth, "x@example.com", "account.json"))
	}
	_, err := env.claim(testClaim(1, nil, nil, nil))
	message := assertAdminCode(t, err, http.StatusInternalServerError, "claim_failed")
	if !strings.HasPrefix(message, "集群节点：认领失败：") || strings.Contains(message, env.root) {
		t.Fatalf("认领失败的文案 %q", message)
	}
	failed := slices.IndexFunc(serviceLogMessages(env.manager.requests), func(line string) bool {
		return strings.HasPrefix(line, "集群节点：认领失败，保持惰性 | 错误=")
	})
	if failed < 0 {
		t.Fatalf("应写 L9：%q", serviceLogMessages(env.manager.requests))
	}
	assertClusterLogPathless(t, serviceLogMessages(env.manager.requests)[failed], env.root)
	if auth := env.manager.clusterAuth.Load(); auth == nil || *auth != env.node.emptyAuth {
		t.Fatal("失败后账户目录覆盖应改回 empty-auth")
	}
	if data, err := os.ReadFile(hold); err != nil || string(data) != `{"held":true}` {
		t.Fatalf("失败后认证文件状态记录应改回暂存：%q %v", data, err)
	}
	if _, err := os.Stat(authFileStampsPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("失败后不应留下 auth-files.json")
	}
	if env.node.claimed.Load() || env.node.assign.Load() != nil || env.manager.generation() != env.inert || env.inertAdmin.counts.closed.Load() != 0 {
		t.Fatal("失败后应保持惰性：没有认领、当前仍是惰性实例、惰性实例没有关闭")
	}

	env.hook = nil
	if _, err := env.claim(testClaim(1, nil, nil, nil)); err != nil || !env.node.claimed.Load() {
		t.Fatalf("再认领应成功：%v", err)
	}
	if _, err := os.Stat(hold); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("认领成功后不应再有暂存")
	}
}

// TestClaimSetsPortsBeforeAssembly 本机端口在装配真实实例之前设好：装配时 IP 池拥有的端口已是认领的已分配与备用端口的并集
func TestClaimSetsPortsBeforeAssembly(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{pool: true})
	var owned []int
	env.hook = func(context.Context, config.Config) error {
		env.manager.proxyPool.mu.Lock()
		defer env.manager.proxyPool.mu.Unlock()
		if cluster := env.manager.proxyPool.cluster; cluster != nil {
			owned = slices.Sorted(maps.Keys(cluster.owned))
		}
		return nil
	}
	if _, err := env.claim(testClaim(1, nil, []int{20002, 20001}, []int{20005})); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(owned, []int{20001, 20002, 20005}) {
		t.Fatalf("装配时本机端口 = %v，应为 [20001 20002 20005]", owned)
	}
}

// TestClaimValidation 认领校验：主控 ID 不对、协议主版本不同或写法不对、账户不合规、永久惰性的节点各回对应的错误，什么都不动（账户目录、
// epoch 表、IP 池的本机端口、装配与日志）
func TestClaimValidation(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{
		pool: true, accounts: []string{"a@example.com", "x@example.com"}, epochs: map[string]uint64{"a@example.com": 1},
	})
	before := nodeTree(t, env.root, nil)
	for _, test := range []struct {
		name         string
		edit         func(*cluster.Claim)
		status       int
		code, prefix string
	}{
		{"主控 ID 不对", func(claim *cluster.Claim) { claim.ControllerID = "c-ffffffffffffffff" }, http.StatusConflict, "controller_mismatch", "集群：认领来自另一个主控"},
		{"协议主版本 2", func(claim *cluster.Claim) { claim.ClusterProto = "2.0" }, http.StatusConflict, "proto_mismatch", "集群：协议主版本不同（本机 1.0）"},
		{"协议写法不对", func(claim *cluster.Claim) { claim.ClusterProto = "x.y" }, http.StatusConflict, "proto_mismatch", "集群：协议主版本不同（本机 1.0）"},
		{"协议没写", func(claim *cluster.Claim) { claim.ClusterProto = "" }, http.StatusConflict, "proto_mismatch", "集群：协议主版本不同"},
		{"epoch 为 0", func(claim *cluster.Claim) { claim.Accounts[0].Epoch = 0 }, http.StatusBadRequest, "invalid_request", "认领的账户 a@example.com 的 epoch"},
		{"账户 ID 不合规", func(claim *cluster.Claim) { claim.Accounts[0].ID = "../a" }, http.StatusBadRequest, "invalid_request", "认领的第 1 个账户"},
		{"分配版本为 0", func(claim *cluster.Claim) { claim.AssignVersion = 0 }, http.StatusBadRequest, "invalid_request", "认领的 assign_version"},
		{"端口不对", func(claim *cluster.Claim) { claim.OwnedPorts = []int{70000} }, http.StatusBadRequest, "invalid_request", "认领的 owned_ports"},
	} {
		claim := testClaim(1, map[string]uint64{"a@example.com": 1}, []int{20001}, nil)
		test.edit(&claim)
		_, err := env.claim(claim)
		if message := assertAdminCode(t, err, test.status, test.code); !strings.HasPrefix(message, test.prefix) {
			t.Fatalf("%s：文案 %q", test.name, message)
		}
	}
	if after := nodeTree(t, env.root, nil); !reflect.DeepEqual(before, after) {
		t.Fatal("校验不过的认领不应改动任何文件")
	}
	events, _, _ := env.recorded()
	if len(events) != 0 || env.node.claimed.Load() || len(env.manager.proxyPool.clusterPortCounts().Owned) != 0 {
		t.Fatalf("校验不过的认领不应装配、认领或设端口：%v", events)
	}
	if lines := logsWithPrefix(env.manager.requests, "集群"); len(lines) != 0 {
		t.Fatalf("校验不过的认领不写日志：%q", lines)
	}

	for _, reason := range []string{clusterInertModeMismatch, clusterInertEpochsInvalid} {
		inert := newClaimTestEnv(t, claimTestOptions{inert: reason, accounts: []string{"a@example.com"}})
		_, err := inert.claim(testClaim(1, map[string]uint64{"a@example.com": 1}, nil, nil))
		if message := assertAdminCode(t, err, http.StatusConflict, "node_inert"); message != "集群节点：节点保持惰性（"+clusterInertLabels[reason]+"），不接受认领" {
			t.Fatalf("%s：文案 %q", reason, message)
		}
		if events, _, _ := inert.recorded(); len(events) != 0 || inert.node.claimed.Load() {
			t.Fatalf("%s：不应装配", reason)
		}
	}
}

// TestReclaimIdempotent 同一个认领发两次：第二次（运行中）回答的列表、摘要与暂存与第一次相同，不再写 L6、不写 L7，只装配过一次。d 的 epoch
// 记录是 active、账户目录却不在（手动删掉的）：对账保留它的记录，两次都报告在 missing（不是 kept）；暂存里等分配的账户两次都在 staged 里
func TestReclaimIdempotent(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{
		pool: true, accounts: []string{"a@example.com", "b@example.com"},
		epochs: map[string]uint64{"a@example.com": 1, "b@example.com": 4, "d@example.com": 2},
	})
	if err := os.MkdirAll(filepath.Join(env.auth, clusterStagingDir, "e@example.com.20261201T080000Z"), 0o700); err != nil {
		t.Fatal(err)
	}
	claim := testClaim(3, map[string]uint64{"a@example.com": 1, "b@example.com": 2, "c@example.com": 1, "d@example.com": 2}, []int{20001}, []int{20002})
	first, err := env.claim(claim)
	if err != nil {
		t.Fatal(err)
	}
	second, err := env.claim(claim)
	if err != nil {
		t.Fatal(err)
	}
	if claimResultJSON(t, first) != claimResultJSON(t, second) {
		t.Fatalf("两次回答应相同：\n%s\n%s", claimResultJSON(t, first), claimResultJSON(t, second))
	}
	if !slices.Equal(first.Kept, []string{"a@example.com"}) || !slices.Equal(first.Missing, []string{"c@example.com", "d@example.com"}) ||
		!reflect.DeepEqual(first.Ahead, []cluster.EpochRef{{ID: "b@example.com", LocalEpoch: 4}}) || len(first.Unowned) != 0 {
		t.Fatalf("回答 %+v", first)
	}
	if want := []cluster.StagedRef{{ID: "e@example.com", At: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)}}; !reflect.DeepEqual(first.Staged, want) {
		t.Fatalf("认领回答的暂存 %+v，应为 %+v", first.Staged, want)
	}
	_, built, _ := env.recorded()
	if len(built) != 1 || countLog(env.manager.requests, clusterLogNodeClaimed(2, 2, 3)) != 1 ||
		len(logsWithPrefix(env.manager.requests, "集群节点：已重新认领")) != 0 {
		t.Fatalf("只装配一次、L6 一行、没有 L7：装配 %d 次，日志 %q", len(built), serviceLogMessages(env.manager.requests))
	}
}

// TestReclaimOlderVersion 已认领的节点收到分配版本更旧的认领：409 assign_version_older，记下的认领不变
func TestReclaimOlderVersion(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{})
	if _, err := env.claim(testClaim(2, nil, nil, nil)); err != nil {
		t.Fatal(err)
	}
	_, err := env.claim(testClaim(1, nil, nil, nil))
	if message := assertAdminCode(t, err, http.StatusConflict, "assign_version_older"); message != "集群：分配版本比本机已认领的旧" {
		t.Fatalf("文案 %q", message)
	}
	if env.node.assign.Load().AssignVersion != 2 {
		t.Fatal("记下的认领不应变")
	}
}

// TestClaimStopDuringAssembly 认领期间按停止（D22）：认领照常完成、换上真实实例，但不按 AUTO_START 启动（不设置“期望运行”、没有自动启动
// 那一行）——在装配期间按的，与认领一开始、对账之前按的（对账可能要移动、复制账户目录，停止计数在那之前读）都一样；开始启动之后才按停止的
// 取消这次启动（与 startServiceWith 相同），结束为 STOPPED、不期望运行
func TestClaimStopDuringAssembly(t *testing.T) {
	t.Run("对账之前", func(t *testing.T) {
		env := newClaimTestEnv(t, claimTestOptions{autoStart: true, accounts: []string{"x@example.com"}})
		stopped := false
		env.node.claimHook = func() {
			if _, err := env.manager.StopService(context.Background()); err != nil {
				t.Error(err)
			}
			stopped = true
		}
		result, err := env.claim(testClaim(1, nil, nil, nil))
		if err != nil || !stopped {
			t.Fatalf("认领一开始按停止，认领应照常完成：%v（按了停止：%v）", err, stopped)
		}
		if !reflect.DeepEqual(result.Staled, []cluster.EpochRef{{ID: "x@example.com"}}) {
			t.Fatalf("停止之后对账照常进行：%+v", result)
		}
		_, built, _ := env.recorded()
		if !env.node.claimed.Load() || env.manager.generation() != env.generation(0) {
			t.Fatal("应已认领、换上真实实例")
		}
		if built[0].counts.starts.Load() != 0 || env.manager.intent.running.Load() ||
			countLog(env.manager.requests, "自动启动生成服务 | AUTO_START=true") != 0 {
			t.Fatal("认领期间（对账之前）按了停止：不应按 AUTO_START 启动")
		}
	})
	t.Run("装配期间", func(t *testing.T) {
		env := newClaimTestEnv(t, claimTestOptions{autoStart: true})
		entered, release := make(chan struct{}), make(chan struct{})
		env.hook = func(context.Context, config.Config) error {
			close(entered)
			<-release
			return nil
		}
		done := make(chan error, 1)
		go func() {
			_, err := env.manager.handleClaim(context.Background(), testClaim(1, nil, nil, nil))
			done <- err
		}()
		waitClosed(t, entered, "开始装配")
		if _, err := env.manager.StopService(context.Background()); err != nil {
			t.Fatal(err)
		}
		close(release)
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("装配期间按停止，认领应照常完成：%v", err)
			}
		case <-time.After(claimTestDeadline):
			t.Fatal("认领没有结束")
		}
		_, built, _ := env.recorded()
		if !env.node.claimed.Load() || env.manager.generation() != env.generation(0) {
			t.Fatal("应已认领、换上真实实例")
		}
		if built[0].counts.starts.Load() != 0 || env.manager.intent.running.Load() ||
			countLog(env.manager.requests, "自动启动生成服务 | AUTO_START=true") != 0 {
			t.Fatal("装配期间按了停止：不应按 AUTO_START 启动")
		}
	})
	t.Run("开始启动之后", func(t *testing.T) {
		env := newClaimTestEnv(t, claimTestOptions{autoStart: true})
		env.startEntered = make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := env.manager.handleClaim(context.Background(), testClaim(1, nil, nil, nil))
			done <- err
		}()
		waitClosed(t, env.startEntered, "开始启动")
		if _, err := env.manager.StopService(context.Background()); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(claimTestDeadline):
			t.Fatal("停止之后启动应被取消、认领结束")
		}
		_, built, _ := env.recorded()
		if built[0].counts.lastStartCtx().Err() == nil || env.manager.intent.running.Load() || built[0].state.Load() != "STOPPED" {
			t.Fatal("开始启动之后按停止：启动应被取消、不期望运行、STOPPED")
		}
	})
}

// TestClaimShutdownDuringAssembly 装配期间进程开始退出：装配的 ctx 被取消，认领 500 claim_failed（进程正在退出），没有认领，已装配的实例
// 关闭，认证文件状态记录改回暂存；之后的认领直接回同样的错误、不再装配
func TestClaimShutdownDuringAssembly(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{autoStart: true})
	hold := authFileStampsHoldPath()
	writeClusterModeRaw(t, hold, []byte(`{"held":true}`))
	entered := make(chan struct{})
	env.hook = func(launchCtx context.Context, _ config.Config) error {
		close(entered)
		<-launchCtx.Done()
		return nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := env.manager.handleClaim(context.Background(), testClaim(1, nil, nil, nil))
		done <- err
	}()
	waitClosed(t, entered, "开始装配")
	env.manager.beginShutdown()
	var err error
	select {
	case err = <-done:
	case <-time.After(claimTestDeadline):
		t.Fatal("进程退出时装配应被取消")
	}
	if message := assertAdminCode(t, err, http.StatusInternalServerError, "claim_failed"); !strings.Contains(message, "进程正在退出") {
		t.Fatalf("文案 %q", message)
	}
	events, built, _ := env.recorded()
	if env.node.claimed.Load() || env.manager.generation() != env.inert || built[0].counts.closed.Load() != 1 ||
		!slices.Equal(events, []string{"assemble:auth", "close:real0"}) {
		t.Fatalf("应保持惰性、关闭装配出的实例：%v", events)
	}
	if data, err := os.ReadFile(hold); err != nil || string(data) != `{"held":true}` {
		t.Fatalf("认证文件状态记录应改回暂存：%v", err)
	}
	_, err = env.claim(testClaim(1, nil, nil, nil))
	assertAdminCode(t, err, http.StatusInternalServerError, "claim_failed")
	if events, _, _ := env.recorded(); len(events) != 2 {
		t.Fatalf("进程退出之后不应再装配：%v", events)
	}
}

// TestClaimBusy 认领正在装配时再来一个认领：立即 409 node_busy（不排队）；状态查询照常回答（还是惰性）
func TestClaimBusy(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{})
	entered, release := make(chan struct{}), make(chan struct{})
	env.hook = func(context.Context, config.Config) error {
		close(entered)
		<-release
		return nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := env.manager.handleClaim(context.Background(), testClaim(1, nil, nil, nil))
		done <- err
	}()
	waitClosed(t, entered, "开始装配")
	busy := make(chan error, 1)
	go func() {
		_, err := env.manager.handleClaim(context.Background(), testClaim(1, nil, nil, nil))
		busy <- err
	}()
	select {
	case err := <-busy:
		if message := assertAdminCode(t, err, http.StatusConflict, "node_busy"); message != "集群节点：正在认领或迁移，稍后重试" {
			t.Fatalf("文案 %q", message)
		}
	case <-time.After(claimTestDeadline):
		close(release)
		t.Fatal("第二个认领应立即回 409，不应排队等第一个")
	}
	answered := make(chan cluster.NodeStatus, 1)
	go func() {
		status, err := env.manager.nodeStatus(context.Background(), cluster.StatusRequest{})
		if err != nil {
			t.Error(err)
		}
		answered <- status
	}()
	select {
	case status := <-answered:
		if status.State != cluster.NodeStateInert || status.InertReason != clusterInertUnclaimed {
			t.Fatalf("认领装配期间状态查询应照常回答（惰性）：%+v", status)
		}
	case <-time.After(claimTestDeadline):
		close(release)
		t.Fatal("认领装配期间状态查询应立即回答，不应等认领")
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(claimTestDeadline):
		t.Fatal("认领没有结束")
	}
}

// TestReclaimUnownedDeduped 运行中重新认领有不再分配给本机的账户时写 L8：同一分配版本、同一组账户只写一次（主控每次查询状态都会重发）；
// 分配版本或账户变了再写一次。分配版本变了写 L7
func TestReclaimUnownedDeduped(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{
		accounts: []string{"a@example.com", "b@example.com"}, epochs: map[string]uint64{"a@example.com": 1, "b@example.com": 1},
	})
	both := map[string]uint64{"a@example.com": 1, "b@example.com": 1}
	if _, err := env.claim(testClaim(1, both, nil, nil)); err != nil {
		t.Fatal(err)
	}
	unownedLines := func() int {
		return len(logsWithPrefix(env.manager.requests, "集群节点：运行中有不再分配给本机的账户"))
	}
	for range 3 {
		result, err := env.claim(testClaim(2, map[string]uint64{"a@example.com": 1}, nil, nil))
		if err != nil || !reflect.DeepEqual(result.Unowned, []cluster.EpochRef{{ID: "b@example.com", LocalEpoch: 1}}) {
			t.Fatalf("unowned 应为 b：%+v %v", result.Unowned, err)
		}
	}
	if unownedLines() != 1 || countLog(env.manager.requests, clusterLogNodeUnowned(1, 2)) != 1 ||
		countLog(env.manager.requests, clusterLogNodeReclaimed(1, 0, 2)) != 1 {
		t.Fatalf("同一认领发三次：L8、L7 各一行：%q", serviceLogMessages(env.manager.requests))
	}
	if _, err := env.claim(testClaim(3, map[string]uint64{"a@example.com": 1}, nil, nil)); err != nil || unownedLines() != 2 {
		t.Fatalf("分配版本变了应再写一次 L8：%v", err)
	}
	if _, err := env.claim(testClaim(3, nil, nil, nil)); err != nil || unownedLines() != 3 ||
		countLog(env.manager.requests, clusterLogNodeUnowned(2, 3)) != 1 {
		t.Fatalf("账户变了应再写一次 L8：%v %q", err, serviceLogMessages(env.manager.requests))
	}
	// 主控的 epoch 比本机新（本机 1、分配 2）：同样不归本机现在持有的这一份，报告在 unowned（带本机 epoch），不是 missing
	result, err := env.claim(testClaim(4, map[string]uint64{"a@example.com": 2, "b@example.com": 1}, nil, nil))
	if err != nil || !reflect.DeepEqual(result.Unowned, []cluster.EpochRef{{ID: "a@example.com", LocalEpoch: 1}}) ||
		len(result.Missing) != 0 || !slices.Equal(result.Kept, []string{"b@example.com"}) {
		t.Fatalf("主控的 epoch 更新时应报告在 unowned：%+v %v", result, err)
	}
}

// TestClaimDigestMatchesTables 主控按归属表算的 Tables.Digest(节点 ID)（节点的 active 账户与没有停用的已分配、备用端口）与节点按认领
// 算的摘要相同：认领回答与状态查询都等于它（C3 据此判断要不要重发认领）；节点上有缺的账户、epoch 更新的账户时两者不同
func TestClaimDigestMatchesTables(t *testing.T) {
	tables, _, err := cluster.OpenTables(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	node := clusterModeTestIdentity().NodeID
	excluded := claimTestTime
	if _, err := tables.Commit(cluster.TablesChange{
		Accounts: map[string]*cluster.AccountRecord{
			"a@example.com": {Owner: node, Epoch: 2, State: cluster.AccountActive},
			"b@example.com": {Owner: node, Epoch: 3, State: cluster.AccountActive},
			"c@example.com": {Owner: node, Epoch: 1, State: cluster.AccountActive},
			"d@example.com": {Owner: node, Epoch: 4, State: cluster.AccountParked},
			"z@example.com": {Owner: "n-ffff", Epoch: 1, State: cluster.AccountActive},
		},
		Ports: map[int]*cluster.PortRecord{
			20001: {Owner: node, Role: cluster.PortAssigned}, 20002: {Owner: node, Role: cluster.PortAssigned},
			20003: {Owner: node, Role: cluster.PortSpare}, 20004: {Owner: node, Role: cluster.PortAssigned, Excluded: excluded},
			20005: {Owner: "n-ffff", Role: cluster.PortAssigned},
		},
		Segment: &cluster.PortSegment{Start: 20001, End: 20010},
	}, claimTestTime); err != nil {
		t.Fatal(err)
	}
	// 主控按归属表给这个节点的认领：它名下 active 的账户与 epoch，没有停用的已分配与备用端口
	assigned := make(map[string]uint64)
	for id, record := range tables.Accounts() {
		if record.Owner == node && record.State == cluster.AccountActive {
			assigned[id] = record.Epoch
		}
	}
	var owned, spare []int
	_, ports := tables.Ports()
	for port, record := range ports {
		if record.Owner != node || !record.Excluded.IsZero() {
			continue
		}
		if record.Role == cluster.PortSpare {
			spare = append(spare, port)
		} else {
			owned = append(owned, port)
		}
	}
	claim := testClaim(tables.AssignVersion(), assigned, owned, spare)
	want := tables.Digest(node)

	t.Run("按分配持有", func(t *testing.T) {
		env := newClaimTestEnv(t, claimTestOptions{
			pool: true, accounts: []string{"a@example.com", "b@example.com", "c@example.com"}, epochs: assigned,
		})
		result, err := env.claim(claim)
		if err != nil {
			t.Fatal(err)
		}
		status, err := env.manager.nodeStatus(context.Background(), cluster.StatusRequest{})
		if err != nil || result.AssignDigest != want || status.AssignDigest != want {
			t.Fatalf("摘要应与主控的相同：回答 %s 状态 %s 主控 %s（%v）", result.AssignDigest, status.AssignDigest, want, err)
		}
	})
	t.Run("缺账户与 epoch 更新", func(t *testing.T) {
		env := newClaimTestEnv(t, claimTestOptions{
			pool: true, accounts: []string{"a@example.com", "b@example.com"},
			epochs: map[string]uint64{"a@example.com": 2, "b@example.com": 5},
		})
		result, err := env.claim(claim)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(result.Missing, []string{"c@example.com"}) ||
			!reflect.DeepEqual(result.Ahead, []cluster.EpochRef{{ID: "b@example.com", LocalEpoch: 5}}) {
			t.Fatalf("测试前提：c 缺、b 的 epoch 更新：%+v", result)
		}
		status, err := env.manager.nodeStatus(context.Background(), cluster.StatusRequest{})
		if err != nil || result.AssignDigest == want || status.AssignDigest != result.AssignDigest {
			t.Fatalf("有缺的与 epoch 更新的账户时摘要应与主控的不同（主控据此重发认领）：%s %s %s", result.AssignDigest, status.AssignDigest, want)
		}
	})
	// 只有一个缺的账户、没有 epoch 更新的：c 的 epoch 记录是 active（对账保留分配给本机却不在的账户的记录），账户目录却不在。c 不算持有：
	// 两次认领都报告在 missing，摘要只算 a、b，与主控的不同
	held := cluster.AssignmentDigest(map[string]uint64{"a@example.com": 2, "b@example.com": 3}, []int{20001, 20002, 20003})
	t.Run("epoch 记录在、账户目录不在", func(t *testing.T) {
		env := newClaimTestEnv(t, claimTestOptions{pool: true, accounts: []string{"a@example.com", "b@example.com"}, epochs: assigned})
		for round := range 2 {
			result, err := env.claim(claim)
			if err != nil {
				t.Fatal(err)
			}
			status, err := env.manager.nodeStatus(context.Background(), cluster.StatusRequest{})
			if err != nil || !slices.Equal(result.Missing, []string{"c@example.com"}) ||
				!slices.Equal(result.Kept, []string{"a@example.com", "b@example.com"}) || len(result.Ahead) != 0 || len(result.Unowned) != 0 {
				t.Fatalf("第 %d 次认领：c 应报告在 missing：%+v %v", round+1, result, err)
			}
			if result.AssignDigest != held || status.AssignDigest != held || held == want {
				t.Fatalf("第 %d 次认领：摘要应只算持有的 a、b（与主控的不同）：回答 %s 状态 %s 主控 %s", round+1, result.AssignDigest, status.AssignDigest, want)
			}
		}
	})
	// 认领之后（运行中）c 的账户目录被手动删掉：epoch 记录不变，状态查询的摘要随即与主控的不同；重发同一认领报告 c 缺；之后不再分配 c 的认领
	// 也不把它当作还在运行的账户（不报告 unowned、不写 L8）
	t.Run("运行中账户目录被删", func(t *testing.T) {
		env := newClaimTestEnv(t, claimTestOptions{
			pool: true, accounts: []string{"a@example.com", "b@example.com", "c@example.com"}, epochs: assigned,
		})
		if result, err := env.claim(claim); err != nil || result.AssignDigest != want {
			t.Fatalf("测试前提：按分配持有时摘要与主控的相同：%+v %v", result, err)
		}
		if err := os.RemoveAll(filepath.Join(env.auth, "c@example.com")); err != nil {
			t.Fatal(err)
		}
		if entry, ok := env.node.kernel.epochs.Get("c@example.com"); !ok || entry.State != cluster.EpochActive {
			t.Fatal("测试前提：c 的 epoch 记录仍是 active")
		}
		status, err := env.manager.nodeStatus(context.Background(), cluster.StatusRequest{})
		if err != nil || status.AssignDigest != held {
			t.Fatalf("c 的目录删掉之后摘要应只算 a、b：%s（%v）", status.AssignDigest, err)
		}
		result, err := env.claim(claim)
		if err != nil || !slices.Equal(result.Missing, []string{"c@example.com"}) ||
			!slices.Equal(result.Kept, []string{"a@example.com", "b@example.com"}) || result.AssignDigest != held {
			t.Fatalf("重发同一认领应报告 c 缺：%+v %v", result, err)
		}
		dropped := testClaim(claim.AssignVersion+1, map[string]uint64{"a@example.com": 2, "b@example.com": 3}, owned, spare)
		result, err = env.claim(dropped)
		if err != nil || len(result.Unowned) != 0 || len(result.Missing) != 0 ||
			len(logsWithPrefix(env.manager.requests, "集群节点：运行中有不再分配给本机的账户")) != 0 {
			t.Fatalf("不再分配、目录也不在的 c 不应报告 unowned、不写 L8：%+v %v", result, err)
		}
	})
	// 账户目录扫描失败（这里为指向自己的符号链接）：状态查询的摘要为空（与主控的一定不同），重发的认领回 500 claim_failed（不带绝对路径），
	// 什么都不改（端口、记下的认领，仍为已认领），也不写第一次认领失败的 L9
	t.Run("账户目录扫描失败", func(t *testing.T) {
		env := newClaimTestEnv(t, claimTestOptions{
			pool: true, accounts: []string{"a@example.com", "b@example.com", "c@example.com"}, epochs: assigned,
		})
		if _, err := env.claim(claim); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(env.auth, env.auth+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Base(env.auth), env.auth); err != nil {
			t.Skipf("建不出符号链接：%v", err)
		}
		status, err := env.manager.nodeStatus(context.Background(), cluster.StatusRequest{})
		if err != nil || status.State != cluster.NodeStateClaimed || status.AssignDigest != "" {
			t.Fatalf("扫描失败时摘要应为空：%+v %v", status, err)
		}
		_, err = env.claim(testClaim(claim.AssignVersion+1, nil, nil, nil))
		message := assertAdminCode(t, err, http.StatusInternalServerError, "claim_failed")
		if !strings.HasPrefix(message, "集群节点：认领失败：") || strings.Contains(message, env.root) {
			t.Fatalf("文案 %q", message)
		}
		if ports := env.manager.proxyPool.clusterPortCounts().Owned; !slices.Equal(ports, []int{20001, 20002, 20003}) ||
			env.node.assign.Load().AssignVersion != claim.AssignVersion {
			t.Fatalf("扫描失败的认领不应改端口与记下的认领：%v", ports)
		}
		if lines := logsWithPrefix(env.manager.requests, "集群节点：认领失败"); len(lines) != 0 || !env.node.claimed.Load() {
			t.Fatalf("扫描失败的认领不写 L9、节点仍为已认领：%q %v", lines, env.node.claimed.Load())
		}
	})
}

// ---- 真实的管理器 ----

// nodeInternalRequest 经管理监听的处理器调节点内部接口（来源 127.0.0.1、带节点令牌）；body 不为 nil 时编码为 JSON
func nodeInternalRequest(t *testing.T, handler http.Handler, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return nodeInternalRequestWith(t, handler, method, path, clusterModeTestIdentity().NodeToken, body)
}

// nodeInternalRequestWith 同 nodeInternalRequest，令牌为 token（空为不带这个请求头）
func nodeInternalRequestWith(t *testing.T, handler http.Handler, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader = http.NoBody
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	request := httptest.NewRequest(method, path, reader)
	request.RemoteAddr = "127.0.0.1:40000"
	if token != "" {
		request.Header.Set(api.ClusterTokenHeader, token)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// claimHTTP 经节点内部接口认领一次（要求 200），返回回答
func claimHTTP(t *testing.T, handler http.Handler, claim cluster.Claim) cluster.ClaimResult {
	t.Helper()
	recorder := nodeInternalRequest(t, handler, http.MethodPost, "/internal/cluster/v1/claim", claim)
	if recorder.Code != http.StatusOK {
		t.Fatalf("认领：%d %s", recorder.Code, recorder.Body.String())
	}
	var result cluster.ClaimResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

// statusHTTP 经节点内部接口查询状态（GET，要求 200）
func statusHTTP(t *testing.T, handler http.Handler) cluster.NodeStatus {
	t.Helper()
	recorder := nodeInternalRequest(t, handler, http.MethodGet, "/internal/cluster/v1/status", nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("状态：%d %s", recorder.Code, recorder.Body.String())
	}
	var status cluster.NodeStatus
	if err := json.Unmarshal(recorder.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	return status
}

// TestClusterInternalByInertReason 节点内部接口按节点的判定注册（真实的接线，经 serverHandler）：
//   - 节点身份有效的（可认领、模式不是 node、epoch 表读不出来）有这个接口：令牌对了状态查询 200、带惰性原因；令牌不对或没有时 401
//     cluster_token_invalid，并写 L14（来源 IP，不带令牌；同一分钟里两次只写一行）；永久惰性的认领 409 node_inert，可认领的按主控 ID 校验；
//   - 身份缺失、无效的节点（没有令牌）与主控没有这个接口：处理器为 nil，这几个路径与不存在的路径回答相同（落到管理页），不写 L14
func TestClusterInternalByInertReason(t *testing.T) {
	token := clusterModeTestIdentity().NodeToken
	wrongToken := strings.Repeat("0", len(token))
	invalidEpochs := func(t *testing.T, dir, _ string) {
		writeClusterModeRaw(t, filepath.Join(dir, clusterEpochsFile), []byte("{"))
	}
	invalidIdentity := func(t *testing.T, dir, _ string) {
		writeClusterModeRaw(t, filepath.Join(dir, cluster.NodeIdentityFile), []byte(`{"version":1,"node_id":`))
	}
	for _, row := range []struct {
		name       string
		options    nodeTestOptions
		inert      string
		controller bool
		mounted    bool
	}{
		{"可认领", nodeTestOptions{mode: config.ClusterModeNode, identity: true}, clusterInertUnclaimed, false, true},
		{"模式不是 node", nodeTestOptions{mode: config.ClusterModeOff, identity: true}, clusterInertModeMismatch, false, true},
		{"epoch 表读不出来", nodeTestOptions{mode: config.ClusterModeNode, identity: true, before: invalidEpochs}, clusterInertEpochsInvalid, false, true},
		{"缺少身份", nodeTestOptions{mode: config.ClusterModeNode}, clusterInertIdentityMissing, false, false},
		{"身份文件无效", nodeTestOptions{mode: config.ClusterModeNode, identity: true, before: invalidIdentity}, clusterInertIdentityInvalid, false, false},
		{"主控", nodeTestOptions{}, "", true, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			var manager *runtimeManager
			var handler http.Handler
			if row.controller {
				env := newControllerTestEnv(t, controllerTestOptions{})
				manager, handler = env.manager, env.handler
			} else {
				env := newNodeTestEnv(t, row.options)
				if env.node.inert != row.inert {
					t.Fatalf("测试前提：节点判定为 %s，实际 %s", row.inert, env.node.inert)
				}
				env.node.now = func() time.Time { return claimTestTime }
				manager, handler = env.manager, env.handler
			}
			if (manager.clusterInternalHandler() != nil) != row.mounted {
				t.Fatalf("内部接口的处理器非 nil 应为 %v", row.mounted)
			}
			rejected := func() int { return countLogContaining(manager.requests, "集群节点：内部接口令牌不符") }
			if !row.mounted {
				for _, request := range []struct {
					method, path, token string
					body                any
				}{
					{http.MethodGet, "/internal/cluster/v1/status", token, nil},
					{http.MethodGet, "/internal/cluster/v1/status", wrongToken, nil},
					{http.MethodGet, "/internal/cluster/v1/status", "", nil},
					{http.MethodPost, "/internal/cluster/v1/claim", token, testClaim(1, nil, nil, nil)},
				} {
					got := nodeInternalRequestWith(t, handler, request.method, request.path, request.token, request.body)
					unknown := nodeInternalRequestWith(t, handler, request.method, "/internal-cluster-unregistered", request.token, request.body)
					if got.Code != unknown.Code || got.Body.String() != unknown.Body.String() ||
						got.Header().Get("Content-Type") != unknown.Header().Get("Content-Type") || strings.Contains(got.Body.String(), "cluster_") {
						t.Fatalf("%s %s 应与不存在的路径相同：%d %s / %d %s", request.method, request.path, got.Code, got.Body.String(),
							unknown.Code, unknown.Body.String())
					}
				}
				if rejected() != 0 {
					t.Fatalf("没有内部接口时不应写 L14：%q", serviceLogMessages(manager.requests))
				}
				return
			}
			for _, wrong := range []string{wrongToken, ""} {
				recorder := nodeInternalRequestWith(t, handler, http.MethodGet, "/internal/cluster/v1/status", wrong, nil)
				if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), `"code":"cluster_token_invalid"`) {
					t.Fatalf("令牌不对应 401 cluster_token_invalid：%d %s", recorder.Code, recorder.Body.String())
				}
			}
			if rejected() != 1 || countLog(manager.requests, clusterLogNodeTokenRejected("127.0.0.1")) != 1 ||
				countLogContaining(manager.requests, token) != 0 {
				t.Fatalf("两次令牌不对应写一行 L14（来源 127.0.0.1，不带令牌）：%q", serviceLogMessages(manager.requests))
			}
			if status := statusHTTP(t, handler); status.State != cluster.NodeStateInert || status.InertReason != row.inert {
				t.Fatalf("状态 %+v，惰性原因应为 %s", status, row.inert)
			}
			claim := testClaim(1, nil, nil, nil)
			code, message := "node_inert", "集群节点：节点保持惰性（"+clusterInertLabels[row.inert]+"），不接受认领"
			if row.inert == clusterInertUnclaimed {
				claim.ControllerID = "c-ffffffffffffffff"
				code, message = "controller_mismatch", "集群：认领来自另一个主控"
			}
			recorder := nodeInternalRequest(t, handler, http.MethodPost, "/internal/cluster/v1/claim", claim)
			if recorder.Code != http.StatusConflict ||
				strings.TrimSpace(recorder.Body.String()) != `{"error":{"code":"`+code+`","message":"`+message+`"}}` {
				t.Fatalf("认领应 409 %s：%d %s", code, recorder.Code, recorder.Body.String())
			}
		})
	}
}

// countingRPCTransport 为数调用次数、一律拨号失败的普通 RPC 传输（同 offlineRPCTransport）
type countingRPCTransport struct {
	calls *atomic.Int32
}

func (transport countingRPCTransport) Do(ctx context.Context, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
	transport.calls.Add(1)
	return offlineRPCTransport{}.Do(ctx, rpc)
}

// countUpstreamCalls 在测试期间把 newRuntime 装配的普通 RPC 换成计数的传输，返回计数
func countUpstreamCalls(t *testing.T) *atomic.Int32 {
	t.Helper()
	calls := &atomic.Int32{}
	var transport aistudio.RPCTransport = countingRPCTransport{calls: calls}
	previous := newRuntimeHooks.rpcTransport.Swap(&transport)
	t.Cleanup(func() { newRuntimeHooks.rpcTransport.Store(previous) })
	return calls
}

// claimFixedPool 为静态固定分配的 IP 池（20001-end）
func claimFixedPool(end int) *config.ProxyPool {
	return &config.ProxyPool{Mode: config.ProxyPoolStatic, URL: "http://127.0.0.1:20001", PortStart: 20001, PortEnd: end, Fixed: true}
}

// claimFixedTable 返回 20001-end 的固定分配表：entries 为账户 → 端口
func claimFixedTable(end int, entries map[string]int) proxyPoolFixedRecord {
	at := clusterOffFileTime
	record := proxyPoolFixedRecord{
		Version: proxyPoolFixedVersion, SavedAt: at, Since: at, PortStart: 20001, PortEnd: end,
		Accounts: make(map[string]proxyPoolFixedEntryRecord, len(entries)),
	}
	for id, port := range entries {
		record.Accounts[id] = proxyPoolFixedEntryRecord{Port: port, At: at, Source: fixedSourceBalance}
	}
	return record
}

// fixedEntries 返回 IP 池固定表里的账户 → 端口
func fixedEntries(pool *proxyPool) map[string]int {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	entries := make(map[string]int, len(pool.fixed.entries))
	for id, entry := range pool.fixed.entries {
		entries[id] = entry.port
	}
	return entries
}

// TestSwitchGenerationKeepsAuthFileRecord 认领用上停服时的认证文件状态记录（D7）：记录由真实实例正常关闭时写下、节点启动时暂存；停服期间
// a 的认证文件原样重写（修改时刻变了）。认领之后暂存与 auth-files.json 都不在，真实实例写了“启动时对照认证文件 … 状态正常内容相同 1 个”
// ——它读到了记录（惰性实例先关闭的话会把改回的记录删掉，这一行就没有）
func TestSwitchGenerationKeepsAuthFileRecord(t *testing.T) {
	accounts := []string{"a@example.com", "b@example.com"}
	env := newNodeTestEnv(t, nodeTestOptions{
		mode: config.ClusterModeNode, identity: true, accounts: accounts,
		before: func(t *testing.T, dir, _ string) {
			seedNodeEpochs(t, dir, map[string]uint64{"a@example.com": 1, "b@example.com": 1})
			// 一个真实实例（单机）装配之后正常关闭：写下两个账户的认证文件状态记录
			loaded, err := config.Load(".env")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			generation, err := buildRuntimeGeneration(ctx, ctx, loaded, newRequestRegistry(ctx), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := generation.Close(); err != nil {
				t.Fatal(err)
			}
			var record authFileStampsFile
			data, err := os.ReadFile(authFileStampsPath())
			if err != nil || json.Unmarshal(data, &record) != nil || len(record.Accounts) != 2 {
				t.Fatalf("测试前提：记录写了两个账户：%s %v", data, err)
			}
		},
	})
	if _, err := os.Stat(authFileStampsHoldPath()); err != nil {
		t.Fatalf("测试前提：节点启动时暂存了记录：%v", err)
	}
	if _, err := os.Stat(authFileStampsPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("测试前提：惰性期间没有 auth-files.json")
	}
	// 停服期间 a 的认证文件原样重写（内容相同、修改时刻变了）
	state := aistudio.StorageStatePath(filepath.Join("auth", "a@example.com"))
	data, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(state, clusterOffFileTime.Add(time.Hour), clusterOffFileTime.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	claimHTTP(t, env.handler, testClaim(1, map[string]uint64{"a@example.com": 1, "b@example.com": 1}, nil, nil))
	for _, path := range []string{authFileStampsPath(), authFileStampsHoldPath()} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("认领之后 %s 应不在：%v", filepath.Base(path), err)
		}
	}
	if !hasLogContaining(env.manager.requests, "启动时对照认证文件 |", "状态正常内容相同 1 个") {
		t.Fatalf("真实实例应按记录对照认证文件：%q", serviceLogMessages(env.manager.requests))
	}
}

// TestClaimStalesUnassigned 第一次认领对账（真实的账户目录与静态固定分配的 IP 池）：a（本机 3、分配 3）保留；b（本机 2、分配 3）与
// x（没有记录）移进 stale/<id>.<本地 epoch>、报告 staled，b 同时报告 missing；y（本机 5、分配 4）保留并报告 ahead。移走的 b、x 的固定条目
// 随之释放，真实实例只载入 a 与 y；整个过程不联系上游
func TestClaimStalesUnassigned(t *testing.T) {
	calls := countUpstreamCalls(t)
	accounts := []string{"a@example.com", "b@example.com", "x@example.com", "y@example.com"}
	env := newNodeTestEnv(t, nodeTestOptions{
		mode: config.ClusterModeNode, identity: true, accounts: accounts, pool: claimFixedPool(20004),
		before: func(t *testing.T, dir, _ string) {
			seedNodeEpochs(t, dir, map[string]uint64{"a@example.com": 3, "b@example.com": 2, "y@example.com": 5})
			writeNodeFixedTable(t, claimFixedTable(20004, map[string]int{
				"a@example.com": 20001, "b@example.com": 20002, "x@example.com": 20003, "y@example.com": 20004,
			}))
		},
	})
	result := claimHTTP(t, env.handler, testClaim(1, map[string]uint64{"a@example.com": 3, "b@example.com": 3, "y@example.com": 4},
		[]int{20001, 20002, 20003, 20004}, nil))
	if !slices.Equal(result.Kept, []string{"a@example.com"}) || !slices.Equal(result.Missing, []string{"b@example.com"}) ||
		!reflect.DeepEqual(result.Staled, []cluster.EpochRef{{ID: "b@example.com", LocalEpoch: 2}, {ID: "x@example.com", LocalEpoch: 0}}) ||
		!reflect.DeepEqual(result.Ahead, []cluster.EpochRef{{ID: "y@example.com", LocalEpoch: 5}}) {
		t.Fatalf("回答 %+v", result)
	}
	for _, slot := range []string{"b@example.com.2", "x@example.com.0"} {
		if _, err := os.Stat(filepath.Join(env.dir, clusterStaleDir, slot)); err != nil {
			t.Fatalf("应移进 stale/%s：%v", slot, err)
		}
	}
	for _, id := range []string{"b@example.com", "x@example.com"} {
		if _, err := os.Stat(filepath.Join("auth", id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s 应已移走", id)
		}
	}
	entries := fixedEntries(env.manager.proxyPool)
	if _, ok := entries["b@example.com"]; ok || entries["a@example.com"] != 20001 || entries["y@example.com"] != 20004 {
		t.Fatalf("移走的账户的固定条目应释放：%v", entries)
	}
	if _, ok := entries["x@example.com"]; ok {
		t.Fatalf("x 的固定条目应释放：%v", entries)
	}
	ids := env.admin().pool.AccountIDs()
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"a@example.com", "y@example.com"}) {
		t.Fatalf("真实实例应只载入 a 与 y：%v", ids)
	}
	if calls.Load() != 0 {
		t.Fatalf("认领不应联系上游：%d 次", calls.Load())
	}
	if lines := logsWithPrefix(env.manager.requests, "集群：认领时移走不属于本机的账户"); len(lines) != 2 {
		t.Fatalf("移走的两个账户各一行：%q", lines)
	}
}

// TestReclaimReportsUnowned 运行中重新认领（分配版本 2）不再分配 b：回答 unowned 里有 b（本机 epoch），写 L7 与 L8；b 不移动、不对账——
// 仍在账户池与账户目录里（D5）
func TestReclaimReportsUnowned(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{
		mode: config.ClusterModeNode, identity: true, accounts: []string{"a@example.com", "b@example.com"},
		before: func(t *testing.T, dir, _ string) {
			seedNodeEpochs(t, dir, map[string]uint64{"a@example.com": 1, "b@example.com": 1})
		},
	})
	claimHTTP(t, env.handler, testClaim(1, map[string]uint64{"a@example.com": 1, "b@example.com": 1}, nil, nil))
	result := claimHTTP(t, env.handler, testClaim(2, map[string]uint64{"a@example.com": 1}, nil, nil))
	if !reflect.DeepEqual(result.Unowned, []cluster.EpochRef{{ID: "b@example.com", LocalEpoch: 1}}) ||
		!slices.Equal(result.Kept, []string{"a@example.com"}) || len(result.Staled) != 0 {
		t.Fatalf("回答 %+v", result)
	}
	if countLog(env.manager.requests, clusterLogNodeReclaimed(1, 0, 2)) != 1 || countLog(env.manager.requests, clusterLogNodeUnowned(1, 2)) != 1 {
		t.Fatalf("应写 L7、L8 各一行：%q", serviceLogMessages(env.manager.requests))
	}
	if !slices.Contains(env.admin().pool.AccountIDs(), "b@example.com") {
		t.Fatal("b 应仍在账户池")
	}
	if _, err := os.Stat(filepath.Join("auth", "b@example.com")); err != nil {
		t.Fatalf("b 应仍在账户目录：%v", err)
	}
	if entry, ok := env.node.kernel.epochs.Get("b@example.com"); !ok || entry.State != cluster.EpochActive {
		t.Fatal("b 的 epoch 记录不应变")
	}
}

// TestClaimSaveDuringAssembly 认领装配真实实例期间管理页保存了热更新的设置（D19）：保存立即返回 200；换上的真实实例按保存前读的配置装配，
// 认领随后补上这次保存的值；账户目录覆盖已去掉、当前实例的账户目录为 .env 里的真实目录
func TestClaimSaveDuringAssembly(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{
		mode: config.ClusterModeNode, identity: true, accounts: []string{"a@example.com"},
		before: func(t *testing.T, dir, _ string) { seedNodeEpochs(t, dir, map[string]uint64{"a@example.com": 1}) },
	})
	saved := env.loaded.WarmWorkerLimit + 3
	entered, release := blockFactory(env.manager)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- nodeInternalRequest(t, env.handler, http.MethodPost, "/internal/cluster/v1/claim",
			testClaim(1, map[string]uint64{"a@example.com": 1}, nil, nil))
	}()
	waitClosed(t, entered, "开始装配")
	saveConfig(t, env.handler, func(value map[string]any) { value["warm_worker_limit"] = saved })
	close(release)
	select {
	case recorder := <-done:
		if recorder.Code != http.StatusOK {
			t.Fatalf("认领：%d %s", recorder.Code, recorder.Body.String())
		}
	case <-time.After(claimTestDeadline):
		t.Fatal("认领没有结束")
	}
	current := env.manager.generation()
	if current.config.WarmWorkerLimit != saved {
		t.Fatalf("换上的实例应补上装配期间保存的值：%d，应为 %d", current.config.WarmWorkerLimit, saved)
	}
	if env.manager.clusterAuth.Load() != nil || current.config.AuthStates != "auth" {
		t.Fatalf("账户目录覆盖应去掉、当前实例为真实账户目录：%q", current.config.AuthStates)
	}
}

// TestClaimRaceSaveStop 认领、管理页保存（热更新的设置）与停止以任意顺序并发（-race 下 30 次，冒烟）：都不死锁；认领成功、账户目录覆盖
// 去掉；认领开始之后才按的停止让认领之后不期望运行；当前实例有最后保存的值
func TestClaimRaceSaveStop(t *testing.T) {
	for iteration := range 30 {
		t.Run(fmt.Sprint(iteration), func(t *testing.T) {
			env := newNodeTestEnv(t, nodeTestOptions{
				mode: config.ClusterModeNode, identity: true, autoStart: true, accounts: []string{"a@example.com"},
				before: func(t *testing.T, dir, _ string) { seedNodeEpochs(t, dir, map[string]uint64{"a@example.com": 1}) },
			})
			// 认领读了停止计数之后置位
			var claimStarted atomic.Bool
			env.node.claimHook = func() { claimStarted.Store(true) }
			saved := env.loaded.WarmWorkerLimit + 1 + iteration%5
			body := currentConfigBody(t, env.handler, func(value map[string]any) { value["warm_worker_limit"] = saved })
			start := make(chan struct{})
			var wait sync.WaitGroup
			var claimCode, saveCode atomic.Int32
			var stopAfterClaim atomic.Bool
			wait.Add(3)
			go func() {
				defer wait.Done()
				<-start
				claimCode.Store(int32(nodeInternalRequest(t, env.handler, http.MethodPost, "/internal/cluster/v1/claim",
					testClaim(1, map[string]uint64{"a@example.com": 1}, nil, nil)).Code))
			}()
			go func() {
				defer wait.Done()
				<-start
				saveCode.Store(int32(switchDo(t, env.handler, http.MethodPut, "/api/config", body).Code))
			}()
			go func() {
				defer wait.Done()
				<-start
				if iteration%3 != 0 {
					// 认领开始的标记在取锁之前读：读到为真时这次停止一定在认领读 stops 之后
					stopAfterClaim.Store(claimStarted.Load())
				}
				_, _ = env.manager.StopService(context.Background())
			}()
			finished := make(chan struct{})
			go func() {
				wait.Wait()
				close(finished)
			}()
			close(start)
			select {
			case <-finished:
			case <-time.After(claimTestDeadline):
				t.Fatal("认领、保存与停止并发时死锁")
			}
			if claimCode.Load() != http.StatusOK || saveCode.Load() != http.StatusOK {
				t.Fatalf("认领 %d、保存 %d，应都为 200", claimCode.Load(), saveCode.Load())
			}
			if !env.node.claimed.Load() || env.manager.clusterAuth.Load() != nil {
				t.Fatal("应已认领、去掉账户目录覆盖")
			}
			if stopAfterClaim.Load() && env.manager.intent.running.Load() {
				t.Fatal("认领开始之后按了停止：认领之后不应期望运行")
			}
			if got := env.manager.generation().config.WarmWorkerLimit; got != saved {
				t.Fatalf("当前实例应有最后保存的值 %d，实际 %d", saved, got)
			}
		})
	}
}

// TestNodeStatus 节点状态：惰性时 state=inert、原因、没有摘要；认领之后 state=claimed、分配版本、摘要等于按 epoch 表与本机端口算的
// cluster.AssignmentDigest、端口计数（键为端口号）、暂存里等分配的账户（解析不了的名字跳过）、版本（可执行文件的 sha256）、时刻与启动以来
// 的毫秒数；写了主控 ID 或协议版本时校验；查询两次都不取走 IP 池待上报的端口变化
func TestNodeStatus(t *testing.T) {
	staged := []string{
		"q@example.com.20261201T080000Z", "q@example.com.20261201T080000Z-2", "p@example.com.20261130T235959Z",
		"r@example.com", "s@example.com.20261301T000000Z", "t@example.com.20261201T080000Z-1", "u@example.com.20261201T080000Z-x",
	}
	env := newNodeTestEnv(t, nodeTestOptions{
		mode: config.ClusterModeNode, identity: true, accounts: []string{"a@example.com", "b@example.com"}, pool: claimFixedPool(20004),
		before: func(t *testing.T, dir, _ string) {
			seedNodeEpochs(t, dir, map[string]uint64{"a@example.com": 1, "b@example.com": 2})
			writeNodeFixedTable(t, claimFixedTable(20004, map[string]int{"a@example.com": 20001, "b@example.com": 20002}))
			for _, name := range staged {
				if err := os.MkdirAll(filepath.Join("auth", clusterStagingDir, name), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			writeClusterModeRaw(t, filepath.Join("auth", clusterStagingDir, "v@example.com.20261201T080000Z"), []byte("file"))
		},
	})
	started := env.node.started
	env.node.now = func() time.Time { return started.Add(1500 * time.Millisecond) }
	wantStaged := []cluster.StagedRef{
		{ID: "p@example.com", At: time.Date(2026, 11, 30, 23, 59, 59, 0, time.UTC)},
		{ID: "q@example.com", At: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)},
		{ID: "q@example.com", At: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)},
	}

	inert := statusHTTP(t, env.handler)
	if inert.State != cluster.NodeStateInert || inert.InertReason != clusterInertUnclaimed || inert.AssignDigest != "" ||
		inert.AssignVersion != 0 || inert.NodeID != "n-0a1b" || inert.ClusterProto != cluster.ProtoVersion() || inert.Service != "STOPPED" ||
		len(inert.Ports.Owned) != 0 || inert.BootMS != 1500 || !inert.Time.Equal(started.Add(1500*time.Millisecond)) {
		t.Fatalf("惰性时的状态 %+v", inert)
	}
	if !reflect.DeepEqual(inert.Staged, wantStaged) {
		t.Fatalf("暂存 %+v，应为 %+v", inert.Staged, wantStaged)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(binary); inert.Version.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatal("版本应为可执行文件的 sha256")
	}

	claimHTTP(t, env.handler, testClaim(4, map[string]uint64{"a@example.com": 1, "b@example.com": 2}, []int{20001, 20002}, []int{20003}))
	env.manager.proxyPool.mu.Lock()
	env.manager.proxyPool.noteClusterExcludedLocked(20003, claimTestTime, true)
	env.manager.proxyPool.mu.Unlock()
	claimed := statusHTTP(t, env.handler)
	again := statusHTTP(t, env.handler)
	want := cluster.AssignmentDigest(map[string]uint64{"a@example.com": 1, "b@example.com": 2}, []int{20001, 20002, 20003})
	if claimed.State != cluster.NodeStateClaimed || claimed.InertReason != "" || claimed.AssignVersion != 4 || claimed.AssignDigest != want {
		t.Fatalf("认领之后的状态 %+v，摘要应为 %s", claimed, want)
	}
	if !slices.Equal(claimed.Ports.Owned, []int{20001, 20002, 20003}) ||
		!reflect.DeepEqual(claimed.Ports.Counts, map[string]int{"20001": 1, "20002": 1, "20003": 0}) {
		t.Fatalf("端口 %+v", claimed.Ports)
	}
	if claimResultJSON(t, cluster.ClaimResult{AssignDigest: again.AssignDigest}) != claimResultJSON(t, cluster.ClaimResult{AssignDigest: claimed.AssignDigest}) {
		t.Fatal("两次查询的摘要应相同")
	}
	if report := env.manager.proxyPool.takeClusterPortReport(); len(report.ExcludedNew) != 1 || report.ExcludedNew[0].Port != 20003 {
		t.Fatalf("状态查询不应取走待上报的端口变化：%+v", report)
	}

	for _, test := range []struct {
		body any
		code string
	}{
		{cluster.StatusRequest{ControllerID: "c-ffffffffffffffff"}, "controller_mismatch"},
		{cluster.StatusRequest{ClusterProto: "2.0"}, "proto_mismatch"},
	} {
		recorder := nodeInternalRequest(t, env.handler, http.MethodPost, "/internal/cluster/v1/status", test.body)
		if recorder.Code != http.StatusConflict || !strings.Contains(recorder.Body.String(), `"code":"`+test.code+`"`) {
			t.Fatalf("状态查询的 %s：%d %s", test.code, recorder.Code, recorder.Body.String())
		}
	}
	ok := cluster.StatusRequest{ControllerID: clusterModeTestControllerID, ClusterProto: "1.7"}
	if recorder := nodeInternalRequest(t, env.handler, http.MethodPost, "/internal/cluster/v1/status", ok); recorder.Code != http.StatusOK {
		t.Fatalf("主控 ID 对、主版本相同时应 200：%d", recorder.Code)
	}
}

// TestClaimWithFixedTable 静态固定分配 20001-20006，固定表 a、b 在 20001/20002、c 在 20005：认领 {a, b, c}、本机端口 [20001 20002 20003]。
// 惰性期间与认领设端口时都不写暂停、恢复与归属变化的日志（D8：本机没有端口时不逐个登记），真实实例只写一行 20005 不归本机的暂停
func TestClaimWithFixedTable(t *testing.T) {
	env := newClaimFixedEnv(t)
	drainPoolLogs(env.manager.proxyPool)
	if lines := matchingLogs(env.manager.requests, nodePauseLines); len(lines) != 0 {
		t.Fatalf("惰性期间不应有暂停、恢复与归属变化的日志：%q", lines)
	}
	var duringClaim []string
	original := env.manager.factory
	env.manager.factory = func(launchCtx, parent context.Context, cfg config.Config, requests *requestRegistry) (*runtimeGeneration, error) {
		drainPoolLogs(env.manager.proxyPool)
		duringClaim = matchingLogs(env.manager.requests, nodePauseLines)
		return original(launchCtx, parent, cfg, requests)
	}
	claimHTTP(t, env.handler, testClaim(1, claimFixedAccounts, []int{20001, 20002, 20003}, nil))
	if len(duringClaim) != 0 {
		t.Fatalf("认领设端口时不应写暂停、恢复与归属变化的日志：%q", duringClaim)
	}
	drainPoolLogs(env.manager.proxyPool)
	lines := matchingLogs(env.manager.requests, nodePauseLines)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "IP 池固定端口暂停使用 | 端口=20005 | 原因=端口不归本机（集群） | 账户=1 | ") {
		t.Fatalf("真实实例应只写一行 20005 的暂停：%q", lines)
	}
}

// claimFixedAccounts 为固定表测试认领的账户
var claimFixedAccounts = map[string]uint64{"a@example.com": 1, "b@example.com": 1, "c@example.com": 1}

// newClaimFixedEnv 为固定表测试的节点：静态固定分配 20001-20006，固定表 a、b 在 20001/20002、c 在 20005，epoch 表 a、b、c 都是 1
func newClaimFixedEnv(t *testing.T) *nodeTestEnv {
	t.Helper()
	return newNodeTestEnv(t, nodeTestOptions{
		mode: config.ClusterModeNode, identity: true, pool: claimFixedPool(20006),
		before: func(t *testing.T, dir, _ string) {
			seedNodeEpochs(t, dir, claimFixedAccounts)
			writeNodeFixedTable(t, claimFixedTable(20006, map[string]int{"a@example.com": 20001, "b@example.com": 20002, "c@example.com": 20005}))
		},
	})
}

// matchingLogs 返回运行日志里匹配 pattern 的行
func matchingLogs(requests *requestRegistry, pattern interface{ MatchString(string) bool }) []string {
	var lines []string
	for _, message := range serviceLogMessages(requests) {
		if pattern.MatchString(message) {
			lines = append(lines, message)
		}
	}
	return lines
}

// TestReclaimDropsPort 本机端口 [20001 20002 20003 20005] 认领（没有暂停）之后，运行中重新认领（分配版本 2）去掉 20005：按 C1 的规则写一行
// 集群端口归属变化与一行 20005 不归本机的暂停；c 仍分配给本机、仍在账户池（unowned 为空），L7 一行（Q2）
func TestReclaimDropsPort(t *testing.T) {
	env := newClaimFixedEnv(t)
	claimHTTP(t, env.handler, testClaim(1, claimFixedAccounts, []int{20001, 20002, 20003, 20005}, nil))
	drainPoolLogs(env.manager.proxyPool)
	if lines := matchingLogs(env.manager.requests, nodePauseLines); len(lines) != 0 {
		t.Fatalf("本机拥有 20005 时不应暂停：%q", lines)
	}
	result := claimHTTP(t, env.handler, testClaim(2, claimFixedAccounts, []int{20001, 20002, 20003}, nil))
	drainPoolLogs(env.manager.proxyPool)
	lines := matchingLogs(env.manager.requests, nodePauseLines)
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "集群端口归属变化：") ||
		!strings.HasPrefix(lines[1], "IP 池固定端口暂停使用 | 端口=20005 | 原因=端口不归本机（集群） | 账户=1 | ") {
		t.Fatalf("去掉 20005 应写归属变化与 20005 的暂停：%q", lines)
	}
	if len(result.Unowned) != 0 || !slices.Contains(result.Kept, "c@example.com") || !slices.Contains(env.admin().pool.AccountIDs(), "c@example.com") {
		t.Fatalf("c 仍分配给本机、仍在账户池：%+v", result)
	}
	if countLog(env.manager.requests, clusterLogNodeReclaimed(3, 3, 2)) != 1 {
		t.Fatalf("L7 一行：%q", serviceLogMessages(env.manager.requests))
	}
}
