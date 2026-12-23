package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 主控的节点管理（cluster_fleet.go）：随模式启停（集群模式关闭时一个协程也不起、不碰 runtime/cluster）、启动时修正权限、把停下的装机
// 标为中断、state.json 的写入逐次进行、主控重启之后只凭主控密钥重新连上节点。节点为 127.0.0.1 上的进程内 SSH 服务器（sshtest：
// aistudio 用户只认主控密钥，转发只放行假的节点内部接口）与一个假的节点内部接口（只回答状态查询）

// fleetTestNodeID 为节点管理测试的节点 ID
const fleetTestNodeID = "n-1a2b3c4d"

// fleetTestNode 为节点管理测试的一台节点
type fleetTestNode struct {
	server *sshtest.Server
	// statuses 为假的节点内部接口回答过的状态查询数（令牌对的）
	statuses atomic.Int64
	// status 为假的节点内部接口回答之前改状态的函数（nil 为不改）
	status atomic.Pointer[func(*cluster.NodeStatus)]
	// nice 为 node-settings 记下的 nice 加 1（0 为还没收到）；config 为 /api/config 记下的设置（configMu 保护）
	nice     atomic.Int64
	configMu sync.Mutex
	config   []byte
}

// writeFleetTestState 把 state 写进 dir/state.json（dir 不存在时建成 0700）
func writeFleetTestState(t *testing.T, dir string, state cluster.ControllerState) {
	t.Helper()
	if _, err := cluster.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	if err := cluster.WriteControllerState(filepath.Join(dir, cluster.ControllerStateFile), state); err != nil {
		t.Fatal(err)
	}
}

// fleetTestState 返回 dir 里已有的 state.json（没有时新建一份主控身份，还没写）
func fleetTestState(t *testing.T, dir string) cluster.ControllerState {
	t.Helper()
	state, exists, err := cluster.ReadControllerState(filepath.Join(dir, cluster.ControllerStateFile))
	if err != nil {
		t.Fatal(err)
	}
	if !exists {
		if state, err = cluster.NewControllerState(time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	return state
}

// seedFleetNode 在 dir（runtime/cluster）里登记一台装好了的节点：主控身份（state.json）、主控密钥、节点秘密（令牌运行时生成）、
// known_hosts 钉住 sshtest 的主机密钥、节点记录（root 装机脚本已跑完）；sshtest 的 aistudio 用户只认主控密钥，转发只放行假的节点内部
// 接口（回答“惰性、等认领”、号池为空的状态；测试可以设 status 在每次回答之前改状态）与设置同步要用的 /api/config、node-settings
func seedFleetNode(t *testing.T, dir string) *fleetTestNode {
	t.Helper()
	state := fleetTestState(t, dir)
	if _, err := cluster.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	key, _, _, err := fleet.LoadControllerKey(filepath.Join(dir, clusterSecretsDir), state.ControllerID, true)
	if err != nil {
		t.Fatal(err)
	}
	token := randomHexForTest(t, 32)
	node := &fleetTestNode{}
	started := time.Now()
	statusServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 设置同步（提交 7）：/api/config 认任何非空的管理令牌，GET 回答记下的对象（开始为 {}），PUT 记下正文；node-settings 记下 nice，
		// 之后的状态回显它
		switch {
		case r.URL.Path == clusterConfigPath && r.Header.Get("X-Admin-Token") != "":
			node.configMu.Lock()
			defer node.configMu.Unlock()
			if r.Method == http.MethodPut {
				if data, err := io.ReadAll(r.Body); err == nil {
					node.config = data
				}
			}
			if node.config == nil {
				node.config = []byte("{}")
			}
			_, _ = w.Write(node.config)
			return
		case r.Method == http.MethodPost && r.URL.Path == clusterNodeSettingsPath && r.Header.Get(api.ClusterTokenHeader) == token:
			var settings cluster.NodeSettings
			if json.NewDecoder(r.Body).Decode(&settings) != nil || settings.Validate() != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			nice := int64(*settings.BrowserNice) + 1
			node.nice.Store(nice)
			_, _ = w.Write([]byte(`{"applied":true}`))
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != clusterStatusPath || r.Header.Get(api.ClusterTokenHeader) != token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		node.statuses.Add(1)
		loopback := true
		status := cluster.NodeStatus{
			NodeID: fleetTestNodeID, ClusterProto: cluster.ProtoVersion(), State: cluster.NodeStateInert,
			InertReason: cluster.InertUnclaimed, Service: "stopped", Time: time.Now(), BootMS: time.Since(started).Milliseconds(),
			Host: &cluster.HostStats{CPUs: 8, MemTotalMB: 32 << 10}, ListenLoopback: &loopback, Accounts: &cluster.AccountCounts{},
		}
		if stored := node.nice.Load(); stored > 0 {
			nice := int(stored - 1)
			status.BrowserNice = &nice
		}
		if mutate := node.status.Load(); mutate != nil {
			(*mutate)(&status)
		}
		_ = json.NewEncoder(w).Encode(status)
	}))
	t.Cleanup(statusServer.Close)
	_, nodePortText, err := net.SplitHostPort(statusServer.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	nodePort, _ := strconv.Atoi(nodePortText)
	node.server = sshtest.Start(t, sshtest.Options{
		Users:         map[string]sshtest.User{fleet.DefaultNodeUser: {AuthorizedKey: key.Signer.PublicKey()}},
		ForwardTarget: statusServer.Listener.Addr().String(),
	})
	hostKey := node.server.HostKeys()[0]
	if err := fleet.OpenKnownHosts(filepath.Join(dir, clusterKnownHostsFile)).Pin(node.server.Addr, hostKey); err != nil {
		t.Fatal(err)
	}
	writeFleetTestSecrets(t, dir, fleetTestNodeID, token)
	_, sshPortText, err := net.SplitHostPort(node.server.Addr)
	if err != nil {
		t.Fatal(err)
	}
	sshPort, _ := strconv.Atoi(sshPortText)
	record := cluster.NodeRecord{
		Name: "n1", Host: "127.0.0.1", SSHPort: sshPort, LoginUser: "root", InstallDir: "/opt/aistudio2api", NodePort: nodePort,
		KeyType: hostKey.Type(), Fingerprint: ssh.FingerprintSHA256(hostKey), FingerprintVerified: true,
		State: cluster.NodeRecordReady, AddedAt: time.Now(), CPUs: 8, MemTotalMB: 32 << 10, RootSetupDone: true, KeyInstalled: true,
	}
	if err := state.SetNodeRecord(fleetTestNodeID, record); err != nil {
		t.Fatal(err)
	}
	writeFleetTestState(t, dir, state)
	return node
}

// fastFleet 让节点管理的周期变短（不在气泡里：真实的 SSH 连接与真实的时钟）
func fastFleet(f *clusterFleet) {
	f.pollInterval = 50 * time.Millisecond
}

// waitFleetState 等节点的派生状态变成 want（有期限的就绪轮询，跨真实的 SSH 连接）
func waitFleetState(t *testing.T, f *clusterFleet, id, want string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	state := ""
	for time.Now().Before(deadline) {
		if node, ok := f.lookup(id); ok {
			if state = node.live.snapshot().State; state == want {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("节点 %s 的派生状态一直不是 %s（最后为 %q）", id, want, state)
}

// TestFleetLifecycleFollowsMode 节点管理随主控模式启停（D28）：集群模式关闭时一个也不启动（计数不变）、没有 runtime/cluster；热开启主控
// 模式启动一次，按登记的节点连上（只用主控密钥）；关闭主控模式时协程全部退出、连接关掉，节点记录留在 state.json；再开启时重新连上
// （sshtest 的连接数增加）
func TestFleetLifecycleFollowsMode(t *testing.T) {
	starts := clusterFleetStarts.Load()
	env := newSwitchOffEnv(t, false)
	if got := clusterFleetStarts.Load(); got != starts {
		t.Fatalf("集群模式关闭时不应启动节点管理：%d → %d", starts, got)
	}
	dir := filepath.Join("runtime", "cluster")
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("集群模式关闭时不应有 runtime/cluster：%v", err)
	}

	node := seedFleetNode(t, dir)
	t.Cleanup(env.close)
	quietEnable(env.manager, func(controller *clusterControllerRuntime) { fastFleet(controller.fleet) })
	writeEnvClusterMode(t, "controller")
	saveConfig(t, env.handler, nil)
	first := env.manager.cluster.snapshot().controller
	if first == nil || clusterFleetStarts.Load() != starts+1 {
		t.Fatalf("热开启主控模式应启动一次节点管理：%v %d", first, clusterFleetStarts.Load()-starts)
	}
	waitFleetState(t, first.fleet, fleetTestNodeID, cluster.NodeStateReady)
	handshakes := node.server.Counters.Handshakes.Load()
	if handshakes == 0 || node.statuses.Load() == 0 || node.server.Counters.Password.Load() != 0 {
		t.Fatalf("应只用主控密钥连上并查询过状态：连接 %d、查询 %d、密码 %d", handshakes, node.statuses.Load(),
			node.server.Counters.Password.Load())
	}

	if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
		t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
	}
	firstNode, _ := first.fleet.lookup(fleetTestNodeID)
	if running := first.fleet.running.Load(); running != 0 || firstNode.conn.Load() != nil {
		t.Fatalf("关闭主控模式之后节点管理的协程应全部退出、连接关掉：%d 个", running)
	}
	state, _, err := cluster.ReadControllerState(filepath.Join(dir, cluster.ControllerStateFile))
	if err != nil {
		t.Fatal(err)
	}
	if records, err := state.NodeRecords(); err != nil || records[fleetTestNodeID].State != cluster.NodeRecordReady || state.DisabledAt == nil {
		t.Fatalf("关闭之后节点记录应留在 state.json：%+v %v", records, err)
	}

	writeEnvClusterMode(t, "controller")
	saveConfig(t, env.handler, nil)
	second := env.manager.cluster.snapshot().controller
	if second == nil || second == first || clusterFleetStarts.Load() != starts+2 {
		t.Fatalf("再开启应启动新的节点管理：%d", clusterFleetStarts.Load()-starts)
	}
	waitFleetState(t, second.fleet, fleetTestNodeID, cluster.NodeStateReady)
	if got := node.server.Counters.Handshakes.Load(); got <= handshakes {
		t.Fatalf("再开启应重新连上节点：连接数 %d → %d", handshakes, got)
	}
	env.close()
	if running := second.fleet.running.Load(); running != 0 {
		t.Fatalf("关闭进程之后节点管理的协程应全部退出：%d 个", running)
	}
}

// TestFleetStartRepairsModes 节点管理启动时修正已有目录与文件的权限（D45）：secrets/、secrets/nodes/、主控密钥与公钥、节点秘密、
// known_hosts、nodes/ 与各节点的目录和 provision.json、bundles/ 与缓存的程序包、audit.jsonl 与 audit.jsonl.1 宽了改回 0700/0600，C1 的
// 提示（runtime/cluster 下的相对路径）写进日志与摘要的提示；没有添加过节点的主控不建这些
func TestFleetStartRepairsModes(t *testing.T) {
	t.Run("没有节点", func(t *testing.T) {
		env := newControllerTestEnv(t, controllerTestOptions{})
		for _, name := range []string{clusterSecretsDir, clusterKnownHostsFile, clusterNodesDir, clusterBundlesDir, fleet.AuditFile} {
			if _, err := os.Lstat(filepath.Join(env.dir, name)); !os.IsNotExist(err) {
				t.Fatalf("没有添加过节点时不应有 %s：%v", name, err)
			}
		}
	})
	t.Run("修正权限", func(t *testing.T) {
		bundle := sha256ForTest("bundle") + ".tar.gz"
		wideDirs := []string{"secrets", "secrets/nodes", "nodes", "nodes/" + fleetTestNodeID, "bundles"}
		wideFiles := []string{
			"secrets/" + fleet.ControllerKeyFile, "secrets/" + fleet.ControllerKeyFile + ".pub", "secrets/nodes/" + fleetTestNodeID + ".json",
			"known_hosts", "nodes/" + fleetTestNodeID + "/provision.json", "bundles/" + bundle, "audit.jsonl", "audit.jsonl.1",
		}
		var dir string
		env := newControllerTestEnv(t, controllerTestOptions{before: func(t *testing.T, before string) {
			dir = before
			state := fleetTestState(t, dir)
			record := pollTestRecord(t)
			record.State, record.RootSetupDone = cluster.NodeRecordProvisionFailed, false
			if err := state.SetNodeRecord(fleetTestNodeID, record); err != nil {
				t.Fatal(err)
			}
			writeFleetTestState(t, dir, state)
			if _, _, _, err := fleet.LoadControllerKey(filepath.Join(dir, clusterSecretsDir), state.ControllerID, true); err != nil {
				t.Fatal(err)
			}
			progress := fleet.NewProgress()
			progress.Steps[0].State = fleet.StepDone
			progress.Steps[1].State, progress.Steps[1].Category, progress.Steps[1].Error = fleet.StepFailed, fleet.CategoryAuthFailed, "认证失败"
			for _, rel := range wideDirs {
				if _, err := cluster.EnsureDir(filepath.Join(dir, rel)); err != nil {
					t.Fatal(err)
				}
			}
			if err := fleet.WriteProgress(filepath.Join(dir, "nodes", fleetTestNodeID, "provision.json"), progress); err != nil {
				t.Fatal(err)
			}
			for _, rel := range wideFiles {
				path := filepath.Join(dir, rel)
				if _, err := os.Stat(path); os.IsNotExist(err) {
					if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				chmodClusterTest(t, path, 0o644)
			}
			for _, rel := range wideDirs {
				chmodClusterTest(t, filepath.Join(dir, rel), 0o755)
			}
		}})
		var notes []string
		for _, rel := range wideDirs {
			assertPermForTest(t, filepath.Join(dir, rel), 0o700)
			notes = append(notes, clusterLogDirModeRepaired(rel))
		}
		for _, rel := range wideFiles {
			assertPermForTest(t, filepath.Join(dir, rel), 0o600)
			notes = append(notes, clusterLogFileModeRepaired(rel))
		}
		recorder := env.do(http.MethodGet, "/api/cluster/summary", "")
		var summary api.ClusterControllerSummary
		if err := json.Unmarshal(recorder.Body.Bytes(), &summary); err != nil {
			t.Fatal(err)
		}
		for _, note := range notes {
			if got := countLog(env.manager.requests, note); got != 1 {
				t.Fatalf("应写一次 %q：%d 次，%q", note, got, serviceLogMessages(env.manager.requests))
			}
			if !slices.Contains(summary.Warnings, note) {
				t.Fatalf("摘要的提示里应有 %q：%q", note, summary.Warnings)
			}
		}
	})
}

// assertPermForTest 断言 path 的权限
func assertPermForTest(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s 的权限为 %o，应为 %o", path, got, want)
	}
}

// TestFleetMarksInterruptedAtStart 主控启动时停在装机中的节点（D18）：provision.json 停在 running 的步骤标为失败、类别 interrupted，
// 记录改成装机失败（内存与 state.json），写 L34；没有 provision.json 的按全新的进度标第一步；步骤都做完了、记录还没改成就绪的标最后一步；
// 装好了的节点不动。只给 root 装机脚本跑完了、不是删除中、秘密读得出来的节点起轮询协程：秘密都在时，root 装机脚本没跑完的、删除中的
// 也不连；没有秘密文件的不连并加一条摘要的提示（连接换成计数的假连接，不拨号）。处理这些记录（写 state.json）期间添加与重试预约不到
// （begin），不会有装机在跑时被标成中断
func TestFleetMarksInterruptedAtStart(t *testing.T) {
	const running, missing, ready, allDone, deleting, noSecrets = "n-0000000a", "n-0000000b", "n-0000000c", "n-0000000d", "n-0000000e",
		"n-0000000f"
	ids := []string{running, missing, ready, allDone, deleting, noSecrets}
	var readyProgress []byte
	var connectMu sync.Mutex
	connected := map[string]int{}
	var startWrites, reservedDuringStart atomic.Int32
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			state := fleetTestState(t, dir)
			for index, id := range ids {
				record := pollTestRecord(t)
				// 各用一个 SSH 端口：假连接按地址认出是哪台节点
				record.Name, record.SSHPort = "n"+strconv.Itoa(index+1), 10001+index
				switch id {
				case running, missing:
					record.State, record.RootSetupDone = cluster.NodeRecordProvisioning, false
				case allDone:
					record.State = cluster.NodeRecordProvisioning
				case deleting:
					record.State = cluster.NodeRecordDeleting
				}
				if err := state.SetNodeRecord(id, record); err != nil {
					t.Fatal(err)
				}
				if id != noSecrets {
					writeFleetTestSecrets(t, dir, id, randomHexForTest(t, 32))
				}
			}
			writeFleetTestState(t, dir, state)
			progress := fleet.NewProgress()
			for index := range 3 {
				progress.Steps[index].State = fleet.StepDone
			}
			progress.Steps[3].State, progress.Steps[3].Started = fleet.StepRunning, time.Now()
			writeTestProgress(t, filepath.Join(dir, clusterNodesDir, running, clusterProvisionFile), progress)
			done := fleet.NewProgress()
			for index := range done.Steps {
				done.Steps[index].State = fleet.StepDone
			}
			done.Steps[len(done.Steps)-1].State = fleet.StepSkipped
			writeTestProgress(t, filepath.Join(dir, clusterNodesDir, allDone, clusterProvisionFile), done)
			path := filepath.Join(dir, clusterNodesDir, ready, clusterProvisionFile)
			writeTestProgress(t, path, done)
			var err error
			if readyProgress, err = os.ReadFile(path); err != nil {
				t.Fatal(err)
			}
		},
		fleet: func(f *clusterFleet) {
			f.connect = func(_ context.Context, opts fleet.ConnOptions) (clusterNodeConn, error) {
				connectMu.Lock()
				connected[opts.Addr]++
				connectMu.Unlock()
				return nil, errors.New("测试：不拨号")
			}
			f.controller.onStateWrite = func(cluster.ControllerState) {
				startWrites.Add(1)
				if _, done, ok := f.begin(context.Background()); ok {
					done()
					reservedDuringStart.Add(1)
				}
			}
		},
	})
	if startWrites.Load() == 0 || reservedDuringStart.Load() != 0 {
		t.Fatalf("启动时处理节点记录期间不应预约到：写 state.json %d 次，预约到 %d 次", startWrites.Load(), reservedDuringStart.Load())
	}

	cases := []struct {
		id, name, step string
	}{{running, "n1", fleet.StepRootSetup}, {missing, "n2", fleet.StepProbe}, {allDone, "n4", fleet.StepEnvParity}}
	file, _, err := cluster.ReadControllerState(filepath.Join(env.dir, cluster.ControllerStateFile))
	if err != nil {
		t.Fatal(err)
	}
	stored, err := file.NodeRecords()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range cases {
		path := filepath.Join(env.dir, clusterNodesDir, test.id, clusterProvisionFile)
		progress, exists, err := fleet.ReadProgress(path)
		if err != nil || !exists {
			t.Fatalf("%s 的 provision.json：%v %v", test.id, exists, err)
		}
		index, step, failed := progress.FirstFailed()
		if !failed || step.Name != test.step || step.Category != fleet.CategoryInterrupted || step.Error != fleet.InterruptedText {
			t.Fatalf("%s 应在 %s 标为中断：%d %+v", test.id, test.step, index, step)
		}
		if resume := progress.ResumeFrom(); resume >= len(progress.Steps) {
			t.Fatalf("%s 标为中断之后应有可以重试的步骤：%d", test.id, resume)
		}
		assertPermForTest(t, path, 0o600)
		if record, ok := env.controller.nodeRecord(test.id); !ok || record.State != cluster.NodeRecordProvisionFailed {
			t.Fatalf("%s 的记录应改成装机失败：%+v", test.id, record)
		}
		if stored[test.id].State != cluster.NodeRecordProvisionFailed {
			t.Fatalf("%s 在 state.json 里应为装机失败：%+v", test.id, stored[test.id])
		}
		line := clusterLogProvisionFailed(test.name, test.step, clusterInterruptedReason)
		if got := countLog(env.manager.requests, line); got != 1 {
			t.Fatalf("应写一次 %q：%d 次，%q", line, got, serviceLogMessages(env.manager.requests))
		}
	}
	if data, err := os.ReadFile(filepath.Join(env.dir, clusterNodesDir, ready, clusterProvisionFile)); err != nil ||
		string(data) != string(readyProgress) {
		t.Fatalf("装好了的节点的 provision.json 不应改：%v", err)
	}
	if record, ok := env.controller.nodeRecord(ready); !ok || record.State != cluster.NodeRecordReady ||
		len(logsWithPrefix(env.manager.requests, "集群主控：装机失败 | 节点=n3")) != 0 {
		t.Fatalf("装好了的节点不应改：%+v", record)
	}

	// 轮询协程：只有装好了的与步骤都做完了的（root 装机脚本跑完了、秘密在）起来并去连接
	f := env.controller.fleet
	polled := []string{ready, allDone}
	deadline := time.Now().Add(10 * time.Second)
	for {
		connectMu.Lock()
		count := len(connected)
		connectMu.Unlock()
		if count >= len(polled) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for index, id := range ids {
		node, ok := f.lookup(id)
		if !ok {
			t.Fatalf("%s 应有运行状态", id)
		}
		f.mu.Lock()
		hasPoller := node.poller != nil
		f.mu.Unlock()
		connectMu.Lock()
		dials := connected["127.0.0.1:"+strconv.Itoa(10001+index)]
		connectMu.Unlock()
		if want := slices.Contains(polled, id); hasPoller != want || (dials > 0) != want {
			t.Fatalf("%s 的轮询协程应为 %v：协程 %v、连接 %d 次", id, want, hasPoller, dials)
		}
	}
	if running := f.running.Load(); running != int64(len(polled))+2 {
		t.Fatalf("应只有本机采样、设置同步与 %d 个轮询协程：%d 个", len(polled), running)
	}
	warning := "集群：节点 n6 的秘密文件读不出来，不查询它的状态"
	if summary := env.controller.summary(); !slices.Contains(summary.Warnings, warning) {
		t.Fatalf("没有秘密文件的节点应进摘要的提示：%q", summary.Warnings)
	}
}

// writeFleetTestSecrets 在 dir（runtime/cluster）里写一台节点的秘密（secrets/nodes/<id>.json，0600，目录 0700；令牌由调用方在运行时
// 生成，API Key 与管理令牌在这里生成）
func writeFleetTestSecrets(t *testing.T, dir, id, token string) {
	t.Helper()
	secretsDir := filepath.Join(dir, clusterSecretsDir, clusterNodeSecretsDir)
	if _, err := cluster.EnsureDir(secretsDir); err != nil {
		t.Fatal(err)
	}
	data, err := cluster.NewNodeSecrets(token, randomHexForTest(t, 32), randomHexForTest(t, 32)).EncodeFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := cluster.WriteFileAtomic(filepath.Join(secretsDir, id+".json"), data); err != nil {
		t.Fatal(err)
	}
}

// writeTestProgress 把装机进度写进 path（所在目录建成 0700）
func writeTestProgress(t *testing.T, path string, progress fleet.Progress) {
	t.Helper()
	if _, err := cluster.EnsureDir(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	if err := fleet.WriteProgress(path, progress); err != nil {
		t.Fatal(err)
	}
}

// TestStateWritersSerialized state.json 的两个写入方（节点记录的修改与关闭主控模式的 markDisabled）同时写：stateWriteMu 让它们逐次进行，
// 文件里两者的改动都在（没有它时后写的会用旧快照盖掉先写的）
func TestStateWritersSerialized(t *testing.T) {
	for round := range 150 {
		dir := filepath.Join(t.TempDir(), "cluster")
		if _, err := cluster.EnsureDir(dir); err != nil {
			t.Fatal(err)
		}
		tables, _, err := cluster.OpenTables(dir)
		if err != nil {
			t.Fatal(err)
		}
		state, err := cluster.NewControllerState(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := state.SetNodeRecord(fleetTestNodeID, pollTestRecord(t)); err != nil {
			t.Fatal(err)
		}
		writeFleetTestState(t, dir, state)
		controller := newClusterControllerRuntime(dir, tables, state, false, nil, time.Now)
		const updates = 6
		var wg sync.WaitGroup
		begin := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-begin
			for value := 1; value <= updates; value++ {
				if err := controller.updateNodeRecord(fleetTestNodeID, func(record *cluster.NodeRecord) bool {
					record.CapacityOverride = value
					return true
				}); err != nil {
					t.Error(err)
				}
			}
		}()
		go func() {
			defer wg.Done()
			<-begin
			time.Sleep(time.Duration(round%4) * time.Millisecond)
			if err := controller.markDisabled(); err != nil {
				t.Error(err)
			}
		}()
		close(begin)
		wg.Wait()
		file, _, err := cluster.ReadControllerState(filepath.Join(dir, cluster.ControllerStateFile))
		if err != nil {
			t.Fatal(err)
		}
		records, err := file.NodeRecords()
		if err != nil || file.DisabledAt == nil || records[fleetTestNodeID].CapacityOverride != updates {
			t.Fatalf("第 %d 轮：state.json 应同时有关闭的时刻与最后一次的记录修改：disabled_at=%v 容量=%d %v", round, file.DisabledAt,
				records[fleetTestNodeID].CapacityOverride, err)
		}
	}
}

// TestNodeRecordWriteFailure 节点记录写不进 state.json（这里把 state.json 换成同名目录，root 也写不进去）：改、增、删各返回错误并各写一行
// L28（不带绝对路径）；改的保留内存里的改动（下一次写入时一起写进文件），增的从内存里去掉，删的放回内存。没有这个节点时改回
// errClusterNodeUnknown、不写 L28
func TestNodeRecordWriteFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cluster")
	if _, err := cluster.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	tables, _, err := cluster.OpenTables(dir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := cluster.NewControllerState(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SetNodeRecord(fleetTestNodeID, pollTestRecord(t)); err != nil {
		t.Fatal(err)
	}
	writeFleetTestState(t, dir, state)
	controller := newClusterControllerRuntime(dir, tables, state, false, nil, time.Now)
	var mu sync.Mutex
	var logs []string
	controller.log = func(level, message string) {
		mu.Lock()
		logs = append(logs, level+" "+message)
		mu.Unlock()
	}
	logCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(logs)
	}

	if err := controller.updateNodeRecord("n-ffffffff", func(*cluster.NodeRecord) bool { return true }); !errors.Is(err, errClusterNodeUnknown) {
		t.Fatalf("没有这个节点时应回 errClusterNodeUnknown：%v", err)
	}
	if logCount() != 0 {
		t.Fatalf("没有这个节点时不应写 L28：%q", logs)
	}

	path := filepath.Join(dir, cluster.ControllerStateFile)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	var errs []error
	errs = append(errs, controller.updateNodeRecord(fleetTestNodeID, func(record *cluster.NodeRecord) bool {
		record.CapacityOverride = 9
		return true
	}))
	if record, ok := controller.nodeRecord(fleetTestNodeID); !ok || record.CapacityOverride != 9 {
		t.Fatalf("改的写不进去时应保留内存里的改动：%+v", record)
	}
	const added = "n-0000000f"
	second := pollTestRecord(t)
	second.Name = "n2"
	errs = append(errs, controller.addNodeRecord(added, second))
	if _, ok := controller.nodeRecord(added); ok {
		t.Fatal("增的写不进去时应从内存里去掉")
	}
	errs = append(errs, controller.removeNodeRecord(fleetTestNodeID))
	if record, ok := controller.nodeRecord(fleetTestNodeID); !ok || record.CapacityOverride != 9 {
		t.Fatalf("删的写不进去时应放回内存：%+v %v", record, ok)
	}
	for index, err := range errs {
		if err == nil || strings.Contains(err.Error(), dir) {
			t.Fatalf("第 %d 次写入应返回不带路径的错误：%v", index+1, err)
		}
	}
	mu.Lock()
	lines := slices.Clone(logs)
	mu.Unlock()
	if len(lines) != len(errs) {
		t.Fatalf("改、增、删写不进去时应各写一行 L28：%q", lines)
	}
	for index, line := range lines {
		if want := "WARN " + clusterLogStateWriteFailed(errs[index].Error()); line != want {
			t.Fatalf("第 %d 行应为 %q：%q", index+1, want, line)
		}
		assertClusterLogPathless(t, strings.TrimPrefix(line, "WARN "), dir)
	}
}

// TestControllerRestartReconnects 主控重启之后（同一个目录上的新管理器）只凭主控密钥重新连上已经装好的节点，派生状态为就绪；
// 整个过程没有任何密码认证
func TestControllerRestartReconnects(t *testing.T) {
	var node *fleetTestNode
	options := controllerTestOptions{
		before: func(t *testing.T, dir string) { node = seedFleetNode(t, dir) },
		fleet:  fastFleet,
	}
	env := newControllerTestEnv(t, options)
	waitFleetState(t, env.controller.fleet, fleetTestNodeID, cluster.NodeStateReady)
	handshakes := node.server.Counters.Handshakes.Load()
	env.close()
	if running := env.controller.fleet.running.Load(); running != 0 {
		t.Fatalf("关闭之后节点管理的协程应全部退出：%d 个", running)
	}

	loaded, err := config.Load(".env")
	if err != nil {
		t.Fatal(err)
	}
	restarted := startControllerTestEnv(t, loaded, controllerTestOptions{fleet: fastFleet})
	waitFleetState(t, restarted.controller.fleet, fleetTestNodeID, cluster.NodeStateReady)
	counters := &node.server.Counters
	if counters.Handshakes.Load() <= handshakes || counters.Password.Load() != 0 || counters.Keyboard.Load() != 0 {
		t.Fatalf("重启之后应只用主控密钥重新连上：连接 %d → %d、密码 %d、键盘交互 %d", handshakes, counters.Handshakes.Load(),
			counters.Password.Load(), counters.Keyboard.Load())
	}
	restarted.close()
}

// TestFleetSettingsFromEnv 节点管理的容量与 nice 参数按 .env 读（config.Load，与保存设置时同一个来源），不按 startup 收到
// 的生成服务配置：单机运行时 .env 里另写上 CLUSTER_BROWSER_MEM_GB=8、CLUSTER_BROWSER_NICE=12（当前实例的配置里没有，管理页保存设置时
// 保留原行）再热开启主控模式，节点管理用的是 .env 的值，不是默认的 0.9 GB 与 5
func TestFleetSettingsFromEnv(t *testing.T) {
	env := newSwitchOffEnv(t, false)
	t.Cleanup(env.close)
	data, err := os.ReadFile(".env")
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if err := os.WriteFile(".env", []byte(text+"CLUSTER_BROWSER_MEM_GB=8\nCLUSTER_BROWSER_NICE=12\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeEnvClusterMode(t, "controller")
	saveConfig(t, env.handler, nil)
	controller := env.manager.cluster.snapshot().controller
	if controller == nil {
		t.Fatal("热开启主控模式失败")
	}
	env.manager.mu.RLock()
	active := env.manager.current.config.Cluster
	env.manager.mu.RUnlock()
	if active.BrowserMemGBValue() == 8 || active.BrowserNiceValue() == 12 {
		t.Fatalf("测试前提：当前实例的配置里不应有 .env 另写的两项：%+v", active)
	}
	settings := controller.fleet.currentSettings()
	if settings.capacity.formula.PerBrowserGB != 8 || settings.nice != 12 {
		t.Fatalf("节点管理的参数应按 .env：每个浏览器 %v GB、nice %d", settings.capacity.formula.PerBrowserGB, settings.nice)
	}
	if defaults := config.Default().Cluster; settings.capacity.formula.PerCore != defaults.BrowsersPerCoreValue() ||
		settings.capacity.formula.ReserveGB != defaults.MemReserveGBValue() {
		t.Fatalf(".env 没写的两项应为默认值：%+v", settings.capacity.formula)
	}
}

// TestFleetReservation 添加与重试接口的生命周期预约（begin、goReserved）：处理完启动时的节点记录之前预约不到；持有预约时 stop 取消它的
// ctx、等它放开（关闭主控模式的 markDisabled 在 stop 之后，不会与处理函数交错）；停止开始之后预约不到，但已经持有的预约里照样起得来
// 协程（ctx 已经取消），stop 等它退出；没有预约时 goReserved 不起
func TestFleetReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &clusterFleet{nodes: make(map[string]*fleetNode)}
		f.ctx, f.cancel = context.WithCancel(context.Background())
		if _, _, ok := f.begin(context.Background()); ok {
			t.Fatal("处理完启动时的节点记录之前不应预约到")
		}
		f.serving = true
		ctx, done, ok := f.begin(context.Background())
		if !ok {
			t.Fatal("启动完之后应预约到")
		}
		var returned atomic.Bool
		go func() {
			f.stop()
			returned.Store(true)
		}()
		<-ctx.Done()
		synctest.Wait()
		if returned.Load() {
			t.Fatal("预约还在时 stop 不应返回")
		}
		if _, _, ok := f.begin(context.Background()); ok {
			t.Fatal("停止开始之后不应再预约到")
		}
		release := make(chan struct{})
		var interrupted atomic.Bool
		if !f.goReserved(func(ctx context.Context) {
			<-release
			interrupted.Store(ctx.Err() != nil)
		}) {
			t.Fatal("持有预约时应起得来协程")
		}
		done()
		synctest.Wait()
		if returned.Load() {
			t.Fatal("预约里起的协程还在时 stop 不应返回")
		}
		close(release)
		synctest.Wait()
		if !returned.Load() || !interrupted.Load() || f.running.Load() != 0 {
			t.Fatalf("stop 应等协程退出：返回 %v，协程看到取消 %v，在跑 %d", returned.Load(), interrupted.Load(), f.running.Load())
		}
		if f.goReserved(func(context.Context) {}) {
			t.Fatal("没有预约时不应起协程")
		}
	})
}
