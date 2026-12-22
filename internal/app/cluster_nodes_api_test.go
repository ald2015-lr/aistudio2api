package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
)

// 节点接口里不经装机的部分（cluster_nodes_api.go）：删除的账户检查、连不上时的强制删除、没有装上密钥的节点只删本机、显示直连管理地址、
// 容量覆盖值、cluster 事件只在主控发、读设置不改任何文件。节点为 state.json 里预先登记的记录（主机名 node1.example.com 从不拨号），或
// 127.0.0.1 上测试自己起的 sshtest（seedFleetNode）。经分发器的删除、重启与列表的整条链路见 cluster_nodes_api_linux_test.go

// expectError 断言回答为 status 与错误码 code
func expectError(t *testing.T, name string, recorder *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	_ = json.Unmarshal(recorder.Body.Bytes(), &body)
	if recorder.Code != status || body.Error.Code != code {
		t.Fatalf("%s：%d %s，期望 %d %s", name, recorder.Code, recorder.Body.String(), status, code)
	}
}

// refusingDialer 为只记次数、一律失败的假拨号器（D62 的测试：拒绝的地址一个也不连；不该连节点的操作也用它）
type refusingDialer struct {
	count *atomic.Int32
}

func (d refusingDialer) DialContext(context.Context, string, string) (net.Conn, error) {
	d.count.Add(1)
	return nil, errors.New("测试：不应拨号")
}

// nodesAPIRequest 经管理监听的处理器发一次带管理令牌的请求（来自 127.0.0.1、没有 Origin：按本机打开）
func nodesAPIRequest(t *testing.T, handler http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	request.RemoteAddr = "127.0.0.1:40000"
	request.Header.Set("X-Admin-Token", clusterOffToken)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// nodeEventRecorder 记下 cluster 事件（代替管理器的事件流）
type nodeEventRecorder struct {
	mu     sync.Mutex
	events []clusterEventData
}

func (recorder *nodeEventRecorder) record(event api.AdminEvent) {
	data, ok := event.Data.(clusterEventData)
	if event.Type != "cluster" || !ok {
		return
	}
	recorder.mu.Lock()
	recorder.events = append(recorder.events, data)
	recorder.mu.Unlock()
}

// has 判断记下了节点 id 的 kind 事件
func (recorder *nodeEventRecorder) has(id, kind string) bool {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return slices.Contains(recorder.events, clusterEventData{NodeID: id, Kind: kind})
}

// waitOpDone 等节点上名为 name 的操作结束（有期限的就绪轮询：操作在后台、跨真实的 SSH 连接），返回结束的操作
func waitOpDone(t *testing.T, node *fleetNode, name string) *clusterNodeOp {
	t.Helper()
	var op *clusterNodeOp
	if !waitUntil(time.Minute, func() bool {
		op = node.opState.Load()
		return op != nil && op.name == name && op.state != clusterOpRunning
	}) {
		t.Fatalf("节点 %s 的 %s 操作一直没有结束（%+v）", node.id, name, op)
	}
	return op
}

// lookupNode 返回节点管理里的节点（没有时失败）
func lookupNode(t *testing.T, f *clusterFleet, id string) *fleetNode {
	t.Helper()
	node, ok := f.lookup(id)
	if !ok {
		t.Fatalf("节点管理里没有节点 %s", id)
	}
	return node
}

// seededNode 为预先登记进 state.json 的一台节点（不经装机）
type seededNode struct {
	id      string
	record  cluster.NodeRecord
	secrets cluster.NodeSecrets
	key     ssh.PublicKey
}

// seedNodeRecord 在 dir（runtime/cluster）里预先登记一台节点：主控身份、节点记录（node1.example.com:22，节点端口 2048，root 装机脚本
// 没有跑完：不起轮询协程、不拨号；change 可以改记录）、节点秘密（令牌与 API Key 运行时生成，adminToken 为空时还没有读到管理令牌）、
// known_hosts 里钉一把运行时生成的主机密钥、只有第一步的装机进度
func seedNodeRecord(t *testing.T, dir, id, adminToken string, change func(*cluster.NodeRecord)) seededNode {
	t.Helper()
	state := fleetTestState(t, dir)
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	record := cluster.NodeRecord{
		Name: "n1", Host: "node1.example.com", SSHPort: 22, LoginUser: "root", InstallDir: "/opt/aistudio2api", NodePort: 2048,
		KeyType: key.Type(), Fingerprint: ssh.FingerprintSHA256(key), FingerprintVerified: true, State: cluster.NodeRecordProvisionFailed,
		AddedAt: time.Now(),
	}
	if change != nil {
		change(&record)
	}
	if err := state.SetNodeRecord(id, record); err != nil {
		t.Fatal(err)
	}
	writeFleetTestState(t, dir, state)
	secretsDir := filepath.Join(dir, clusterSecretsDir, clusterNodeSecretsDir)
	if _, err := cluster.EnsureDir(filepath.Dir(secretsDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := cluster.EnsureDir(secretsDir); err != nil {
		t.Fatal(err)
	}
	secrets := cluster.NewNodeSecrets(randomHexForTest(t, 32), randomHexForTest(t, 32), adminToken)
	data, err := secrets.EncodeFile()
	if err != nil {
		t.Fatal(err)
	}
	if err := cluster.WriteFileAtomic(filepath.Join(secretsDir, id+".json"), data); err != nil {
		t.Fatal(err)
	}
	if err := fleet.OpenKnownHosts(filepath.Join(dir, clusterKnownHostsFile)).Pin(net.JoinHostPort(record.Host, "22"), key); err != nil {
		t.Fatal(err)
	}
	progress := fleet.NewProgress()
	progress.Steps[0].State = fleet.StepDone
	writeTestProgress(t, filepath.Join(dir, clusterNodesDir, id, clusterProvisionFile), progress)
	return seededNode{id: id, record: record, secrets: secrets, key: key}
}

// TestDeleteRefusedWithAccounts 节点上还有账户时不能删除（规格测试 24，D26）：节点状态里账户数大于 0、暂存里有账户、归属表里有属于它的
// 记录，三种各自 409 cluster_node_has_accounts，不开始操作、不连节点执行任何命令、记录不变；都没有之后才接受（202）
func TestDeleteRefusedWithAccounts(t *testing.T) {
	var node *fleetTestNode
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) { node = seedFleetNode(t, dir) },
		fleet:  fastFleet,
	})
	f := env.controller.fleet
	waitFleetState(t, f, fleetTestNodeID, cluster.NodeStateReady)
	target := "/api/cluster/nodes/" + fleetTestNodeID
	refused := func(name string) {
		t.Helper()
		commands := len(node.server.Commands())
		expectError(t, name, nodesAPIRequest(t, env.handler, http.MethodDelete, target, ""), http.StatusConflict, "cluster_node_has_accounts")
		record, ok := env.controller.nodeRecord(fleetTestNodeID)
		if !ok || record.State != cluster.NodeRecordReady || lookupNode(t, f, fleetTestNodeID).opState.Load() != nil ||
			len(node.server.Commands()) != commands {
			t.Fatalf("%s：拒绝时不应改记录、开始操作或执行命令（%+v）", name, record)
		}
	}
	// 等状态查询把改过的状态带回来（有期限的就绪轮询，跨真实的 SSH 连接）
	useStatus := func(mutate func(*cluster.NodeStatus), ready func(*cluster.NodeStatus) bool) {
		t.Helper()
		node.status.Store(&mutate)
		if !waitUntil(20*time.Second, func() bool {
			status := lookupNode(t, f, fleetTestNodeID).live.snapshot().Status
			return status != nil && ready(status)
		}) {
			t.Fatal("状态查询没有带回改过的状态")
		}
	}

	useStatus(func(status *cluster.NodeStatus) { status.Accounts = &cluster.AccountCounts{Total: 1, Ready: 1} },
		func(status *cluster.NodeStatus) bool { return status.Accounts != nil && status.Accounts.Total == 1 })
	refused("状态里有账户")
	useStatus(func(status *cluster.NodeStatus) {
		status.Accounts = &cluster.AccountCounts{}
		status.Staged = []cluster.StagedRef{{ID: "staged@example.com", At: time.Now()}}
	}, func(status *cluster.NodeStatus) bool { return len(status.Staged) == 1 })
	refused("暂存里有账户")
	useStatus(func(status *cluster.NodeStatus) { status.Accounts = &cluster.AccountCounts{} },
		func(status *cluster.NodeStatus) bool { return status.Accounts != nil && len(status.Staged) == 0 })
	held := map[string]*cluster.AccountRecord{"held@example.com": {Owner: fleetTestNodeID, Epoch: 1, State: cluster.AccountActive}}
	if _, err := env.controller.tables.Commit(cluster.TablesChange{Accounts: held}, time.Now()); err != nil {
		t.Fatal(err)
	}
	refused("归属表里有属于节点的记录")

	if _, err := env.controller.tables.Commit(cluster.TablesChange{Accounts: map[string]*cluster.AccountRecord{"held@example.com": nil}},
		time.Now()); err != nil {
		t.Fatal(err)
	}
	if recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, target+"?force=1", ""); recorder.Code != http.StatusAccepted {
		t.Fatalf("没有账户之后应接受删除：%d %s", recorder.Code, recorder.Body.String())
	}
	waitOpDone(t, lookupNode(t, f, fleetTestNodeID), clusterOpDelete)
}

// TestDeleteUnreachableNeedsForce 连不上的节点（规格测试 25）：删除在节点上清理时失败，操作记为失败并带原因（last_error），记录改回原来的
// 状态、本机的文件都还在；?force=1 只删本机（不连节点）：记录、节点秘密、known_hosts 里这一行与 nodes/<id>/ 都删掉，写 L46，审计
// node.delete，发 removed 事件，摘要的节点数为 0，这台节点的轮询协程退出
func TestDeleteUnreachableNeedsForce(t *testing.T) {
	var node *fleetTestNode
	events := &nodeEventRecorder{}
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			node = seedFleetNode(t, dir)
			progress := fleet.NewProgress()
			writeTestProgress(t, filepath.Join(dir, clusterNodesDir, fleetTestNodeID, clusterProvisionFile), progress)
		},
		fleet: func(f *clusterFleet) {
			fastFleet(f)
			f.controller.publish = events.record
		},
	})
	f := env.controller.fleet
	waitFleetState(t, f, fleetTestNodeID, cluster.NodeStateReady)
	running := f.running.Load()
	node.server.Close()
	target := "/api/cluster/nodes/" + fleetTestNodeID
	recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, target, "")
	if recorder.Code != http.StatusAccepted || recorder.Body.String() != `{"node_id":"`+fleetTestNodeID+`","op":"delete"}`+"\n" {
		t.Fatalf("删除：%d %s", recorder.Code, recorder.Body.String())
	}
	fleetNode := lookupNode(t, f, fleetTestNodeID)
	op := waitOpDone(t, fleetNode, clusterOpDelete)
	record, ok := env.controller.nodeRecord(fleetTestNodeID)
	if op.state != clusterOpFailed || op.err == "" || !ok || record.State != cluster.NodeRecordReady {
		t.Fatalf("连不上时删除应失败并带原因、记录改回就绪：%+v %+v", op, record)
	}
	var detail api.ClusterNodeDetail
	if err := json.Unmarshal(nodesAPIRequest(t, env.handler, http.MethodGet, target, "").Body.Bytes(), &detail); err != nil ||
		detail.Op == nil || detail.Op.State != clusterOpFailed || detail.Op.Error != op.err {
		t.Fatalf("节点详情里应有失败的删除操作：%+v", detail.Op)
	}
	for _, path := range []string{f.secretsPath(fleetTestNodeID), f.provisionPath(fleetTestNodeID)} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("删除失败时本机的文件应还在：%v", err)
		}
	}
	if !slices.ContainsFunc(readAuditForTest(t, env.dir), func(entry fleet.Entry) bool {
		return entry.Action == "node.delete" && entry.Result == "error" && entry.Code == fleet.CategoryNetwork
	}) {
		t.Fatalf("失败的删除应审计：%+v", readAuditForTest(t, env.dir))
	}

	recorder = nodesAPIRequest(t, env.handler, http.MethodDelete, target+"?force=1", "")
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("强制删除：%d %s", recorder.Code, recorder.Body.String())
	}
	if op := waitOpDone(t, fleetNode, clusterOpDelete); op.state != clusterOpDone {
		t.Fatalf("强制删除应完成：%+v", op)
	}
	if _, ok := env.controller.nodeRecord(fleetTestNodeID); ok {
		t.Fatal("强制删除之后记录应删掉")
	}
	for _, path := range []string{f.secretsPath(fleetTestNodeID), filepath.Dir(f.provisionPath(fleetTestNodeID))} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("强制删除之后 %s 应删掉：%v", filepath.Base(path), err)
		}
	}
	if known, _, _ := f.knownHosts.Lookup(node.server.Addr, node.server.HostKeys()[0]); known {
		t.Fatal("强制删除之后 known_hosts 里不应再有这一行")
	}
	if lines := logsWithPrefix(env.manager.requests, "集群：强制删除了连不上的节点"); !slices.Equal(lines,
		[]string{clusterLogNodeForceDeleted("n1", fleetTestNodeID)}) {
		t.Fatalf("L46：%q", lines)
	}
	if lines := logsWithPrefix(env.manager.requests, "集群：已删除节点"); len(lines) != 0 {
		t.Fatalf("强制删除不写 L45：%q", lines)
	}
	if !events.has(fleetTestNodeID, "removed") || !slices.ContainsFunc(readAuditForTest(t, env.dir), func(entry fleet.Entry) bool {
		return entry.Action == "node.delete" && entry.Result == "ok" && entry.From == "127.0.0.1"
	}) {
		t.Fatalf("强制删除应发 removed 事件并审计：%+v", readAuditForTest(t, env.dir))
	}
	if summary := env.controller.summary(); summary.Nodes != 0 {
		t.Fatalf("摘要的节点数应为 0：%+v", summary)
	}
	if !waitUntil(10*time.Second, func() bool { return f.running.Load() == running-1 }) {
		t.Fatalf("删掉的节点的轮询协程应退出：%d → %d", running, f.running.Load())
	}
	if _, ok := f.lookup(fleetTestNodeID); ok {
		t.Fatal("删掉的节点不应留在节点管理里")
	}
}

// readAuditForTest 返回 dir（runtime/cluster）里审计日志的各行
func readAuditForTest(t *testing.T, dir string) []fleet.Entry {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, fleet.AuditFile))
	if err != nil {
		return nil
	}
	var entries []fleet.Entry
	for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		var entry fleet.Entry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("审计日志的一行读不懂：%q", line)
		}
		entries = append(entries, entry)
	}
	return entries
}

// TestDeleteNeverKeyed 主控密钥没有装进节点的节点（规格测试 26，D26）：删除不要 force、不连节点（拨号器一次也不用），只删本机的记录、
// 秘密、known_hosts 里这一行与 nodes/<id>/，写 L45（节点上清理=装机没有装上密钥，未清理），审计 node.delete，发 removed 事件；再删
// 同一个 ID 为 404
func TestDeleteNeverKeyed(t *testing.T) {
	const id = "n-0a1b2c3d"
	var seeded seededNode
	var dials atomic.Int32
	events := &nodeEventRecorder{}
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) { seeded = seedNodeRecord(t, dir, id, "", nil) },
		fleet: func(f *clusterFleet) {
			f.dialer = refusingDialer{count: &dials}
			f.controller.publish = events.record
		},
	})
	f := env.controller.fleet
	recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, "/api/cluster/nodes/"+id+"?wipe=1", "")
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("删除：%d %s", recorder.Code, recorder.Body.String())
	}
	if op := waitOpDone(t, lookupNode(t, f, id), clusterOpDelete); op.state != clusterOpDone {
		t.Fatalf("删除应完成：%+v", op)
	}
	if dials.Load() != 0 {
		t.Fatalf("没有装上密钥的节点不应连：拨号 %d 次", dials.Load())
	}
	if _, ok := env.controller.nodeRecord(id); ok {
		t.Fatal("记录应删掉")
	}
	state := fleetTestState(t, env.dir)
	if _, exists := state.Nodes[id]; exists {
		t.Fatal("state.json 里不应再有这条记录")
	}
	for _, path := range []string{f.secretsPath(id), filepath.Dir(f.provisionPath(id))} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%s 应删掉：%v", filepath.Base(path), err)
		}
	}
	if known, _, _ := f.knownHosts.Lookup(clusterRecordAddr(seeded.record), seeded.key); known {
		t.Fatal("known_hosts 里不应再有这一行")
	}
	if lines := logsWithPrefix(env.manager.requests, "集群：已删除节点"); !slices.Equal(lines,
		[]string{clusterLogNodeDeleted("n1", id, clusterDeleteNoKey)}) {
		t.Fatalf("L45：%q", lines)
	}
	if !events.has(id, "removed") || !slices.ContainsFunc(readAuditForTest(t, env.dir), func(entry fleet.Entry) bool {
		return entry.Action == "node.delete" && entry.Node == id && entry.Result == "ok"
	}) {
		t.Fatal("应发 removed 事件并审计 node.delete")
	}
	expectError(t, "再删", nodesAPIRequest(t, env.handler, http.MethodDelete, "/api/cluster/nodes/"+id, ""), http.StatusNotFound,
		"cluster_node_unknown")
}

// TestRevealAdmin 显示直连管理地址（规格测试 27，D22，Q8 (a)）：回答 200，Cache-Control: no-store 与 Pragma: no-cache；local_url 为
// http://<节点 ID>.localhost:22048/?admin_token=<完整的管理令牌>（节点端口 2048），ssh_hint 以装机的登录用户把 22048 转到节点的 2048，
// local_port 为 22048；审计 node.reveal-admin（来源 127.0.0.1）；管理令牌只在这个回答里：日志、事件、审计、节点列表与详情、state.json
// 里都没有。还没有读到管理令牌时 409 cluster_node_not_ready，没有这个节点时 404。重启没有装好的节点同样 409 cluster_node_not_ready
func TestRevealAdmin(t *testing.T) {
	const id, pending = "n-0a1b2c3d", "n-5e6f7a8b"
	adminToken := randomHexForTest(t, 32)
	events := &nodeEventRecorder{}
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			seedNodeRecord(t, dir, id, adminToken, nil)
			seedNodeRecord(t, dir, pending, "", func(record *cluster.NodeRecord) {
				record.Name, record.Host = "n2", "node2.example.com"
			})
		},
		fleet: func(f *clusterFleet) { f.controller.publish = events.record },
	})
	recorder := nodesAPIRequest(t, env.handler, http.MethodPost, "/api/cluster/nodes/"+id+"/reveal-admin", "")
	if recorder.Code != http.StatusOK || recorder.Header().Get("Cache-Control") != "no-store" || recorder.Header().Get("Pragma") != "no-cache" {
		t.Fatalf("显示直连管理地址：%d %v %s", recorder.Code, recorder.Header(), recorder.Body.String())
	}
	var result api.ClusterRevealResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	want := api.ClusterRevealResult{
		LocalURL: "http://" + id + ".localhost:22048/?admin_token=" + adminToken,
		SSHHint:  "ssh -N -L 22048:127.0.0.1:2048 -p 22 root@node1.example.com", LocalPort: 22048,
	}
	if result != want {
		t.Fatalf("回答 = %+v，期望 %+v", result, want)
	}
	if !slices.ContainsFunc(readAuditForTest(t, env.dir), func(entry fleet.Entry) bool {
		return entry.Action == "node.reveal-admin" && entry.Node == id && entry.Result == "ok" && entry.From == "127.0.0.1"
	}) {
		t.Fatalf("应审计 node.reveal-admin：%+v", readAuditForTest(t, env.dir))
	}
	expectError(t, "还没有管理令牌", nodesAPIRequest(t, env.handler, http.MethodPost, "/api/cluster/nodes/"+pending+"/reveal-admin", ""),
		http.StatusConflict, "cluster_node_not_ready")
	expectError(t, "没有这个节点", nodesAPIRequest(t, env.handler, http.MethodPost, "/api/cluster/nodes/n-99999999/reveal-admin", ""),
		http.StatusNotFound, "cluster_node_unknown")
	expectError(t, "重启没有装好的节点", nodesAPIRequest(t, env.handler, http.MethodPost, "/api/cluster/nodes/"+id+"/restart", ""),
		http.StatusConflict, "cluster_node_not_ready")

	var texts []string
	texts = append(texts, serviceLogMessages(env.manager.requests)...)
	for _, target := range []string{"/api/cluster/nodes", "/api/cluster/nodes/" + id, "/api/cluster/summary"} {
		texts = append(texts, nodesAPIRequest(t, env.handler, http.MethodGet, target, "").Body.String())
	}
	audit, _ := os.ReadFile(filepath.Join(env.dir, fleet.AuditFile))
	state, _ := os.ReadFile(filepath.Join(env.dir, cluster.ControllerStateFile))
	texts = append(texts, string(audit), string(state))
	events.mu.Lock()
	for _, event := range events.events {
		data, _ := json.Marshal(event)
		texts = append(texts, string(data))
	}
	events.mu.Unlock()
	for _, text := range texts {
		if strings.Contains(text, adminToken) {
			t.Fatalf("管理令牌只应出现在显示直连管理地址的回答里：%q", text)
		}
	}
}

// TestCapacityOverrideStored 容量覆盖值（规格测试 29，D33）：PUT …/capacity {"override":12} 回答改过的节点行（capacity_override 与
// capacity 都为 12），记进 state.json 的节点记录，审计 node.capacity，发 state 事件；0 改回按公式；513、-1、没写 override 400
// cluster_node_input，不改记录；没有这个节点 404
func TestCapacityOverrideStored(t *testing.T) {
	const id = "n-0a1b2c3d"
	events := &nodeEventRecorder{}
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			seedNodeRecord(t, dir, id, "", func(record *cluster.NodeRecord) { record.CPUs, record.MemTotalMB = 8, 32<<10 })
		},
		fleet: func(f *clusterFleet) { f.controller.publish = events.record },
	})
	target := "/api/cluster/nodes/" + id + "/capacity"
	recorder := nodesAPIRequest(t, env.handler, http.MethodPut, target, `{"override":12}`)
	var row api.ClusterNodeRow
	if err := json.Unmarshal(recorder.Body.Bytes(), &row); err != nil || recorder.Code != http.StatusOK || row.ID != id ||
		row.CapacityOverride != 12 || row.Capacity != 12 {
		t.Fatalf("改容量：%d %s", recorder.Code, recorder.Body.String())
	}
	stored := func() int {
		t.Helper()
		records, err := fleetTestState(t, env.dir).NodeRecords()
		if err != nil {
			t.Fatal(err)
		}
		return records[id].CapacityOverride
	}
	if stored() != 12 {
		t.Fatalf("state.json 里的容量覆盖值 = %d", stored())
	}
	if !events.has(id, "state") || !slices.ContainsFunc(readAuditForTest(t, env.dir), func(entry fleet.Entry) bool {
		return entry.Action == "node.capacity" && entry.Node == id && entry.Result == "ok"
	}) {
		t.Fatal("应发 state 事件并审计 node.capacity")
	}
	for _, body := range []string{`{"override":513}`, `{"override":-1}`, `{}`} {
		expectError(t, body, nodesAPIRequest(t, env.handler, http.MethodPut, target, body), http.StatusBadRequest, "cluster_node_input")
	}
	if stored() != 12 {
		t.Fatalf("取值不对时不应改记录：%d", stored())
	}
	expectError(t, "没有这个节点", nodesAPIRequest(t, env.handler, http.MethodPut, "/api/cluster/nodes/n-99999999/capacity",
		`{"override":3}`), http.StatusNotFound, "cluster_node_unknown")
	recorder = nodesAPIRequest(t, env.handler, http.MethodPut, target, `{"override":0}`)
	if err := json.Unmarshal(recorder.Body.Bytes(), &row); err != nil || row.CapacityOverride != 0 || row.Capacity == 12 || stored() != 0 {
		t.Fatalf("改回按公式：%d %s", recorder.Code, recorder.Body.String())
	}
}

// TestClusterEventsControllerOnly cluster 事件只在主控发（规格测试 30，D40）：主控改容量时管理事件流收到
// {"type":"cluster","data":{"node_id":…,"kind":"state"}}；集群模式关闭时同样的请求（都 404）之后，事件流里没有任何 cluster 事件（之后
// 发的标记事件按顺序先到，没有遗漏）
func TestClusterEventsControllerOnly(t *testing.T) {
	const id = "n-0a1b2c3d"
	collect := func(t *testing.T, requests *requestRegistry, act func()) []api.AdminEvent {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		events := requests.activateSubscriber(requests.subscribe(ctx), nil, nil)
		act()
		requests.publish(api.AdminEvent{Type: "test-marker"})
		var got []api.AdminEvent
		timeout := time.After(10 * time.Second)
		for {
			select {
			case event := <-events:
				if event.Type == "test-marker" {
					return got
				}
				if event.Type == "cluster" {
					got = append(got, event)
				}
			case <-timeout:
				t.Fatal("等不到标记事件")
			}
		}
	}

	t.Run("controller", func(t *testing.T) {
		env := newControllerTestEnv(t, controllerTestOptions{
			before: func(t *testing.T, dir string) { seedNodeRecord(t, dir, id, "", nil) },
		})
		got := collect(t, env.manager.requests, func() {
			if recorder := nodesAPIRequest(t, env.handler, http.MethodPut, "/api/cluster/nodes/"+id+"/capacity", `{"override":7}`); recorder.Code != http.StatusOK {
				t.Fatalf("改容量：%d %s", recorder.Code, recorder.Body.String())
			}
		})
		if len(got) == 0 {
			t.Fatal("主控改容量应发 cluster 事件")
		}
		data, err := json.Marshal(got[len(got)-1])
		if err != nil || string(data) != `{"type":"cluster","data":{"node_id":"`+id+`","kind":"state"}}` {
			t.Fatalf("cluster 事件 = %s", data)
		}
	})
	t.Run("off", func(t *testing.T) {
		env := newClusterOffEnv(t)
		got := collect(t, env.manager.requests, func() {
			for _, request := range clusterOffC3Requests() {
				if exchange := env.request(request.method, request.target, true, false, nil, request.body); exchange.Status != http.StatusNotFound {
					t.Fatalf("集群模式关闭时 %s %s 应 404：%d", request.method, request.target, exchange.Status)
				}
			}
		})
		if len(got) != 0 {
			t.Fatalf("集群模式关闭时不应有 cluster 事件：%+v", got)
		}
	})
}

// TestClusterSettingsGetReadOnly 读多服务器设置与节点列表只读主控公钥（规格测试 30a，F17）：还没有主控密钥时 public_key 为空、不建
// secrets/；之后放进一份权限过宽的主控密钥（.pub 为 0644、secrets/ 为 0755），读设置与节点列表回答公钥行与指纹，权限照旧、不建任何
// 目录（修正权限只在节点管理启动时做，D45）
func TestClusterSettingsGetReadOnly(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	secretsDir := filepath.Join(env.dir, clusterSecretsDir)
	read := func() (api.ClusterSettingsFull, api.ClusterNodesDTO) {
		t.Helper()
		var settings api.ClusterSettingsFull
		var nodes api.ClusterNodesDTO
		if recorder := nodesAPIRequest(t, env.handler, http.MethodGet, "/api/cluster/settings", ""); recorder.Code != http.StatusOK ||
			json.Unmarshal(recorder.Body.Bytes(), &settings) != nil {
			t.Fatalf("读设置：%d %s", recorder.Code, recorder.Body.String())
		}
		if recorder := nodesAPIRequest(t, env.handler, http.MethodGet, "/api/cluster/nodes", ""); recorder.Code != http.StatusOK ||
			json.Unmarshal(recorder.Body.Bytes(), &nodes) != nil {
			t.Fatalf("读节点列表：%d %s", recorder.Code, recorder.Body.String())
		}
		return settings, nodes
	}
	settings, nodes := read()
	if settings.PublicKey != "" || settings.Fingerprint != "" || nodes.PublicKey != "" || len(nodes.Nodes) != 0 {
		t.Fatalf("还没有主控密钥：%+v %+v", settings, nodes)
	}
	if _, err := os.Lstat(secretsDir); !os.IsNotExist(err) {
		t.Fatalf("读设置不应建 secrets/：%v", err)
	}

	key, _, _, err := fleet.LoadControllerKey(secretsDir, env.controller.controllerID(), true)
	if err != nil {
		t.Fatal(err)
	}
	publicPath := filepath.Join(secretsDir, fleet.ControllerKeyFile+".pub")
	if err := os.Chmod(publicPath, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(secretsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadDir(env.dir)
	if err != nil {
		t.Fatal(err)
	}
	settings, nodes = read()
	line := strings.TrimSpace(key.AuthorizedLine)
	if settings.PublicKey != line || settings.Fingerprint != key.Fingerprint || nodes.PublicKey != line || nodes.Fingerprint != key.Fingerprint {
		t.Fatalf("公钥：设置 %q %q，节点列表 %q %q，期望 %q %q", settings.PublicKey, settings.Fingerprint, nodes.PublicKey, nodes.Fingerprint,
			line, key.Fingerprint)
	}
	assertPermForTest(t, publicPath, 0o644)
	assertPermForTest(t, secretsDir, 0o755)
	after, err := os.ReadDir(env.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("读设置不应在 runtime/cluster 里建东西：%d → %d", len(before), len(after))
	}
}

// TestNodeRowAlertsFromProgress 装机进度推出的告警与装机概况（节点行）：root 装机脚本删掉了其他主控的密钥（D51）→ other_controller_removed，
// 环境比对有警告 → env_parity，添加时没有核对指纹 → fingerprint_unverified（还没有轮询协程的节点也有），都带节点 ID、也在总的告警里；
// 主控摘要的提示（state.json 权限过宽改回）→ 总的告警里的 controller_warning（不带节点 ID）。失败在要用 root 的一步时概况为 failed、
// failed_step 为那一步、need_root 为真；详情的 parity 为环境比对的警告
func TestNodeRowAlertsFromProgress(t *testing.T) {
	const id = "n-0a1b2c3d"
	removed := clusterOtherControllerNote + " c-0123456789abcdef"
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			seedNodeRecord(t, dir, id, "", func(record *cluster.NodeRecord) { record.FingerprintVerified = false })
			progress := fleet.NewProgress()
			for index := range progress.Steps {
				step := &progress.Steps[index]
				switch step.Name {
				case fleet.StepProbe, fleet.StepLogin, fleet.StepPreflight:
					step.State = fleet.StepDone
				case fleet.StepRootSetup:
					step.State, step.Category, step.Error = fleet.StepFailed, fleet.CategoryRootScript, "root 装机脚本在“sysstat”失败（退出码 1）"
					step.Warnings = []string{removed}
				case fleet.StepEnvParity:
					step.Warnings = []string{"字体包：主控有、节点没有 fonts-noto-cjk"}
				}
			}
			writeTestProgress(t, filepath.Join(dir, clusterNodesDir, id, clusterProvisionFile), progress)
			if err := os.Chmod(filepath.Join(dir, cluster.ControllerStateFile), 0o644); err != nil {
				t.Fatal(err)
			}
		},
	})
	var dto api.ClusterNodesDTO
	if err := json.Unmarshal(nodesAPIRequest(t, env.handler, http.MethodGet, "/api/cluster/nodes", "").Body.Bytes(), &dto); err != nil ||
		len(dto.Nodes) != 1 {
		t.Fatalf("节点列表：%v %+v", err, dto)
	}
	row := dto.Nodes[0]
	codes := make([]string, len(row.Alerts))
	for index, alert := range row.Alerts {
		codes[index] = alert.Code
		if alert.Node != id || !slices.Contains(dto.Alerts, alert) {
			t.Fatalf("节点的告警应带节点 ID、也在总的告警里：%+v", alert)
		}
	}
	want := []string{clusterAlertEnvParity, clusterAlertFingerprintUnverify, clusterAlertOtherControllerRemoved}
	if !slices.Equal(codes, want) || row.Alerts[2].Message != removed {
		t.Fatalf("节点的告警 = %+v，期望 %q", row.Alerts, want)
	}
	if !slices.ContainsFunc(dto.Alerts, func(alert api.ClusterAlert) bool {
		return alert.Code == clusterAlertControllerWarning && alert.Node == "" && strings.Contains(alert.Message, cluster.ControllerStateFile)
	}) {
		t.Fatalf("总的告警里应有主控的提示：%+v", dto.Alerts)
	}
	if row.State != cluster.NodeStateProvisionFailed || row.Provision != (api.ClusterProvisionSummary{
		State: "failed", FailedStep: fleet.StepRootSetup, NeedRoot: true,
	}) {
		t.Fatalf("装机概况：%s %+v", row.State, row.Provision)
	}
	var detail api.ClusterNodeDetail
	if err := json.Unmarshal(nodesAPIRequest(t, env.handler, http.MethodGet, "/api/cluster/nodes/"+id, "").Body.Bytes(), &detail); err != nil ||
		!slices.Equal(detail.Parity, []string{"字体包：主控有、节点没有 fonts-noto-cjk"}) || len(detail.Provision.Steps) != len(fleet.Steps()) ||
		detail.Preflight != nil {
		t.Fatalf("节点详情：%v %+v", err, detail)
	}
}

// TestClusterSettingsAudited 多服务器设置接口写了 .env 时审计 settings.update（来源 127.0.0.1，D39）；取值与文件相同、没有写文件时不审计
func TestClusterSettingsAudited(t *testing.T) {
	env := newControllerTestEnv(t, controllerTestOptions{})
	count := func() int {
		return len(slices.DeleteFunc(readAuditForTest(t, env.dir), func(entry fleet.Entry) bool { return entry.Action != "settings.update" }))
	}
	if recorder := nodesAPIRequest(t, env.handler, http.MethodPut, "/api/cluster/settings", `{"browser_nice":7}`); recorder.Code != http.StatusOK {
		t.Fatalf("改设置：%d %s", recorder.Code, recorder.Body.String())
	}
	entries := readAuditForTest(t, env.dir)
	if count() != 1 || entries[len(entries)-1].From != "127.0.0.1" || entries[len(entries)-1].Result != "ok" {
		t.Fatalf("应审计 settings.update：%+v", entries)
	}
	if recorder := nodesAPIRequest(t, env.handler, http.MethodPut, "/api/cluster/settings", `{"browser_nice":7}`); recorder.Code != http.StatusOK {
		t.Fatalf("再改为同一个值：%d %s", recorder.Code, recorder.Body.String())
	}
	if count() != 1 {
		t.Fatalf("没有写文件时不应审计：%+v", readAuditForTest(t, env.dir))
	}
}

// assertOpLockFree 断言节点的操作锁是放开的（拒绝的接口不应留着锁：之后的重试、删除与重启都会 409 cluster_node_busy）
func assertOpLockFree(t *testing.T, name string, node *fleetNode) {
	t.Helper()
	if !node.op.TryLock() {
		t.Fatalf("%s：拒绝之后应放开操作锁", name)
	}
	node.op.Unlock()
}

// writeControllerKeyForTest 在 dir（runtime/cluster）里生成主控密钥（重启与删除另建连接时要用）
func writeControllerKeyForTest(t *testing.T, dir string) {
	t.Helper()
	controllerID := fleetTestState(t, dir).ControllerID
	if _, _, _, err := fleet.LoadControllerKey(filepath.Join(dir, clusterSecretsDir), controllerID, true); err != nil {
		t.Fatal(err)
	}
}

// TestDeleteAccountsUnknown 还没有查到节点上的账户数时默认的删除不 wipe（D26：查不到不当作 0）：节点报 3 个账户时 409
// cluster_node_has_accounts；之后节点进程不再回答状态，轮询协程重新连接（与主控重启、重新授权相同：先前的状态作废），这时默认的删除
// （要 wipe）409 cluster_node_accounts_unknown，不开始操作、不在节点上执行任何命令、记录不变、放开操作锁；节点回答了状态但读不出号池
// （没有账户数）时同样 409；?wipe=0 照常删除，节点上只收到 revoke-self（没有 wipe）
func TestDeleteAccountsUnknown(t *testing.T) {
	var node *fleetTestNode
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) { node = seedFleetNode(t, dir) },
		fleet:  fastFleet,
	})
	f := env.controller.fleet
	waitFleetState(t, f, fleetTestNodeID, cluster.NodeStateReady)
	fleetNode := lookupNode(t, f, fleetTestNodeID)
	target := "/api/cluster/nodes/" + fleetTestNodeID
	// 等状态查询带回期望的状态（有期限的就绪轮询，跨真实的 SSH 连接）
	useStatus := func(name string, mutate func(*cluster.NodeStatus), ready func(*cluster.NodeStatus) bool) {
		t.Helper()
		node.status.Store(&mutate)
		if !waitUntil(20*time.Second, func() bool { return ready(fleetNode.live.snapshot().Status) }) {
			t.Fatalf("%s：状态查询一直没有带回期望的状态", name)
		}
	}
	refused := func(name, code string) {
		t.Helper()
		commands := len(node.server.Commands())
		expectError(t, name, nodesAPIRequest(t, env.handler, http.MethodDelete, target, ""), http.StatusConflict, code)
		record, ok := env.controller.nodeRecord(fleetTestNodeID)
		if !ok || record.State != cluster.NodeRecordReady || fleetNode.opState.Load() != nil || len(node.server.Commands()) != commands {
			t.Fatalf("%s：拒绝时不应改记录、开始操作或在节点上执行命令（%+v）", name, record)
		}
		assertOpLockFree(t, name, fleetNode)
	}

	useStatus("3 个账户", func(status *cluster.NodeStatus) { status.Accounts = &cluster.AccountCounts{Total: 3, Ready: 3} },
		func(status *cluster.NodeStatus) bool {
			return status != nil && status.Accounts != nil && status.Accounts.Total == 3
		})
	refused("节点报 3 个账户", "cluster_node_has_accounts")
	abort := func(*cluster.NodeStatus) { panic(http.ErrAbortHandler) }
	node.status.Store(&abort)
	fleetNode.signalReauthorized()
	if !waitUntil(20*time.Second, func() bool { return fleetNode.live.snapshot().Status == nil }) {
		t.Fatal("重新连接之后先前的状态应作废")
	}
	refused("状态作废之后", "cluster_node_accounts_unknown")
	useStatus("读不出号池", func(status *cluster.NodeStatus) { status.Accounts = nil },
		func(status *cluster.NodeStatus) bool { return status != nil && status.Accounts == nil })
	refused("没有账户数", "cluster_node_accounts_unknown")

	before := len(node.server.Commands())
	if recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, target+"?wipe=0", ""); recorder.Code != http.StatusAccepted {
		t.Fatalf("?wipe=0 删除：%d %s", recorder.Code, recorder.Body.String())
	}
	waitOpDone(t, fleetNode, clusterOpDelete)
	if sent := node.server.Commands()[before:]; !slices.Equal(sent, []string{"revoke-self " + env.controller.controllerID()}) {
		t.Fatalf("?wipe=0 在节点上只应撤销主控密钥：%q", sent)
	}
}

// TestNodeOpRereadsRecordUnderLock 重启与删除按拿到操作锁之后重新读的记录（读记录与拿锁之间装机可能刚改完记录并放锁）：删除时装机刚
// 装上主控密钥 → 要到节点上 wipe 而账户数没查到，409 cluster_node_accounts_unknown；装机刚写完就绪 → 节点上清理失败时改回就绪；记录
// 刚删掉 → 404 并放开操作锁。重启时 root 装机脚本刚跑完 → 接受（202）；刚开始删除 → 409 cluster_node_busy（正在删除）并放开操作锁
func TestNodeOpRereadsRecordUnderLock(t *testing.T) {
	const id = "n-0a1b2c3d"
	setup := func(t *testing.T) (*controllerTestEnv, func(func(*cluster.NodeRecord)), *atomic.Pointer[func()]) {
		var hook atomic.Pointer[func()]
		var dials atomic.Int32
		env := newControllerTestEnv(t, controllerTestOptions{
			before: func(t *testing.T, dir string) { seedNodeRecord(t, dir, id, "", nil) },
			fleet: func(f *clusterFleet) {
				f.dialer = refusingDialer{count: &dials}
				f.opLockHook = func(string) {
					if step := hook.Load(); step != nil {
						(*step)()
					}
				}
			},
		})
		change := func(fn func(*cluster.NodeRecord)) {
			step := func() {
				if err := env.controller.updateNodeRecord(id, func(record *cluster.NodeRecord) bool {
					fn(record)
					return true
				}); err != nil {
					t.Error(err)
				}
			}
			hook.Store(&step)
		}
		return env, change, &hook
	}
	target := "/api/cluster/nodes/" + id

	t.Run("delete", func(t *testing.T) {
		env, change, hook := setup(t)
		change(func(record *cluster.NodeRecord) { record.KeyInstalled = true })
		expectError(t, "刚装上主控密钥", nodesAPIRequest(t, env.handler, http.MethodDelete, target, ""), http.StatusConflict,
			"cluster_node_accounts_unknown")
		change(func(record *cluster.NodeRecord) { record.State = cluster.NodeRecordReady })
		if recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, target+"?wipe=0", ""); recorder.Code != http.StatusAccepted {
			t.Fatalf("?wipe=0 删除：%d %s", recorder.Code, recorder.Body.String())
		}
		node := lookupNode(t, env.controller.fleet, id)
		op := waitOpDone(t, node, clusterOpDelete)
		if record, ok := env.controller.nodeRecord(id); op.state != clusterOpFailed || !ok || record.State != cluster.NodeRecordReady {
			t.Fatalf("节点上清理失败时应改回锁里读到的状态（就绪）：%+v %+v", op, record)
		}
		remove := func() { _ = env.controller.removeNodeRecord(id) }
		hook.Store(&remove)
		expectError(t, "记录刚删掉", nodesAPIRequest(t, env.handler, http.MethodDelete, target, ""), http.StatusNotFound,
			"cluster_node_unknown")
		assertOpLockFree(t, "记录刚删掉", node)
	})
	t.Run("restart", func(t *testing.T) {
		env, change, _ := setup(t)
		change(func(record *cluster.NodeRecord) { record.RootSetupDone = true })
		if recorder := nodesAPIRequest(t, env.handler, http.MethodPost, target+"/restart", ""); recorder.Code != http.StatusAccepted {
			t.Fatalf("root 装机脚本刚跑完时重启：%d %s", recorder.Code, recorder.Body.String())
		}
		node := lookupNode(t, env.controller.fleet, id)
		waitOpDone(t, node, clusterOpRestart)
		change(func(record *cluster.NodeRecord) { record.State = cluster.NodeRecordDeleting })
		busy := nodesAPIRequest(t, env.handler, http.MethodPost, target+"/restart", "")
		expectError(t, "刚开始删除", busy, http.StatusConflict, "cluster_node_busy")
		if !strings.Contains(busy.Body.String(), "正在删除") {
			t.Fatalf("409 的说明：%s", busy.Body.String())
		}
		assertOpLockFree(t, "刚开始删除", node)
	})
}

// TestRestartNeedsStatusQueries 重启只能由状态查询看到完成（D61），看不到的拒绝（409 cluster_node_not_ready，放开操作锁）：节点的秘密文件
// 读不出来（主控启动时就没有起它的轮询协程）、节点对状态查询回了 409 proto_mismatch（协议不兼容，没有启动时刻）、root 装机脚本还没有
// 跑完（没有分发器），各自的说明不同
func TestRestartNeedsStatusQueries(t *testing.T) {
	const noSecrets, refused, pending = "n-0a1b2c3d", "n-5e6f7a8b", "n-9c0d1e2f"
	var dials atomic.Int32
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			ready := func(record *cluster.NodeRecord) { record.RootSetupDone, record.KeyInstalled = true, true }
			seedNodeRecord(t, dir, noSecrets, randomHexForTest(t, 32), ready)
			if err := os.Remove(filepath.Join(dir, clusterSecretsDir, clusterNodeSecretsDir, noSecrets+".json")); err != nil {
				t.Fatal(err)
			}
			seedNodeRecord(t, dir, refused, "", func(record *cluster.NodeRecord) {
				ready(record)
				record.Name, record.Host = "n2", "node2.example.com"
			})
			seedNodeRecord(t, dir, pending, "", func(record *cluster.NodeRecord) { record.Name, record.Host = "n3", "node3.example.com" })
		},
		fleet: func(f *clusterFleet) { f.dialer = refusingDialer{count: &dials} },
	})
	f := env.controller.fleet
	incompatible := lookupNode(t, f, refused)
	// 轮询协程开始时清掉协议不兼容：等它连过一次（没有主控密钥，连不上）再记下
	if !waitUntil(20*time.Second, func() bool { return incompatible.live.snapshot().LastError != "" }) {
		t.Fatal("n2 的轮询协程一直没有连接")
	}
	incompatible.live.mu.Lock()
	incompatible.live.protoRefused = true
	incompatible.live.mu.Unlock()
	for _, row := range []struct {
		id      string
		message string
	}{
		{noSecrets, errClusterRestartNoSecrets.message},
		{refused, errClusterRestartIncompatible.message},
		{pending, errClusterRestartNotReady.message},
	} {
		recorder := nodesAPIRequest(t, env.handler, http.MethodPost, "/api/cluster/nodes/"+row.id+"/restart", "")
		assertClusterAdminError(t, recorder, http.StatusConflict, "cluster_node_not_ready", row.message)
		node := lookupNode(t, f, row.id)
		assertOpLockFree(t, row.id, node)
		if node.opState.Load() != nil {
			t.Fatalf("%s：拒绝时不应开始操作", row.id)
		}
	}
}

// TestDeleteAccountsUnknownWithoutStatus 查不到账户数时默认的删除（要 wipe）按安装目录里可能有没有数据、主控等不等得来状态（D26）：
// root 装机做到一半（没有下发程序）、预检时安装目录不存在的节点上没有数据，照常删除（到节点上清理，这里连不上而失败、记录改回）；预检为
// ours（可能是重新添加的旧安装）或还没有记下的 409，说明为 root 装机脚本没有跑完（节点进程不会回答），只给 ?wipe=0 与 ?force=1；root
// 装机脚本跑完了的，秘密文件读不出来、协议主版本不同的各自 409 并写出原因，轮询协程在查询的说明为等节点回答了状态再删。拒绝时不开始
// 操作、记录不变、放开操作锁；预检为 ours 的带 ?wipe=0 照常接受
func TestDeleteAccountsUnknownWithoutStatus(t *testing.T) {
	const fresh, reused, unrecorded, noSecrets, refused, polling = "n-0a1b2c3d", "n-1a1b2c3d", "n-2a1b2c3d", "n-3a1b2c3d", "n-4a1b2c3d",
		"n-5a1b2c3d"
	var dials atomic.Int32
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			seed := func(id, name, dirState string, setupDone bool) {
				seedNodeRecord(t, dir, id, "", func(record *cluster.NodeRecord) {
					record.Name, record.Host, record.InstallDirState = name, name+".example.com", dirState
					record.KeyInstalled, record.RootSetupDone = true, setupDone
					if setupDone {
						record.BinarySHA256 = strings.Repeat("ab", 32)
					}
				})
			}
			seed(fresh, "n1", fleet.InstallDirAbsent, false)
			seed(reused, "n2", fleet.InstallDirOurs, false)
			seed(unrecorded, "n3", "", false)
			seed(noSecrets, "n4", fleet.InstallDirAbsent, true)
			if err := os.Remove(filepath.Join(dir, clusterSecretsDir, clusterNodeSecretsDir, noSecrets+".json")); err != nil {
				t.Fatal(err)
			}
			seed(refused, "n5", fleet.InstallDirAbsent, true)
			seed(polling, "n6", fleet.InstallDirAbsent, true)
			writeControllerKeyForTest(t, dir)
		},
		fleet: func(f *clusterFleet) { f.dialer = refusingDialer{count: &dials} },
	})
	f := env.controller.fleet
	incompatible := lookupNode(t, f, refused)
	// 轮询协程开始时清掉协议不兼容：等它连过一次（连不上）再记下
	if !waitUntil(20*time.Second, func() bool { return incompatible.live.snapshot().LastError != "" }) {
		t.Fatal("n5 的轮询协程一直没有连接")
	}
	incompatible.live.mu.Lock()
	incompatible.live.protoRefused = true
	incompatible.live.mu.Unlock()
	// reason 为说明里逐字写出的原因（按文字钉住，不只比对同一个变量：原因丢了、改了都对不上）；轮询协程在查询的为等状态的说明
	for _, row := range []struct {
		id      string
		message string
		reason  string
	}{
		{reused, errClusterAccountsUnknownNoSetup.message, "主控查询不了这台节点的状态（root 装机脚本没有跑完）"},
		{unrecorded, errClusterAccountsUnknownNoSetup.message, "主控查询不了这台节点的状态（root 装机脚本没有跑完）"},
		{noSecrets, errClusterAccountsUnknownNoSecrets.message, "主控查询不了这台节点的状态（节点的秘密文件读不出来）"},
		{refused, errClusterAccountsUnknownIncompatible.message, "主控查询不了这台节点的状态（节点的协议主版本与主控不同）"},
		{polling, errClusterNodeAccountsUnknown.message, "等节点回答了状态再删"},
	} {
		before, _ := env.controller.nodeRecord(row.id)
		recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, "/api/cluster/nodes/"+row.id, "")
		assertClusterAdminError(t, recorder, http.StatusConflict, "cluster_node_accounts_unknown", row.message)
		if !strings.Contains(row.message, row.reason) {
			t.Fatalf("%s：说明里应写出原因 %q：%q", row.id, row.reason, row.message)
		}
		node := lookupNode(t, f, row.id)
		assertOpLockFree(t, row.id, node)
		if after, _ := env.controller.nodeRecord(row.id); node.opState.Load() != nil || after != before {
			t.Fatalf("%s：拒绝时不应开始操作或改记录（%+v）", row.id, after)
		}
	}
	f.mu.Lock()
	pollers := map[string]bool{}
	for _, id := range []string{reused, unrecorded, noSecrets} {
		pollers[id] = f.nodes[id].poller != nil
	}
	f.mu.Unlock()
	if pollers[reused] || pollers[unrecorded] || pollers[noSecrets] {
		t.Fatalf("查询不了状态的节点不应补上轮询协程：%v", pollers)
	}

	recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, "/api/cluster/nodes/"+fresh, "")
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("预检时安装目录不存在的节点：%d %s", recorder.Code, recorder.Body.String())
	}
	op := waitOpDone(t, lookupNode(t, f, fresh), clusterOpDelete)
	if record, _ := env.controller.nodeRecord(fresh); op.state != clusterOpFailed || !strings.HasPrefix(op.err, "连不上节点") ||
		record.State != cluster.NodeRecordProvisionFailed {
		t.Fatalf("应到节点上清理（连不上而失败、记录改回）：%+v %+v", op, record)
	}
	recorder = nodesAPIRequest(t, env.handler, http.MethodDelete, "/api/cluster/nodes/"+reused+"?wipe=0", "")
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("预检为 ours 的节点带 ?wipe=0：%d %s", recorder.Code, recorder.Body.String())
	}
	waitOpDone(t, lookupNode(t, f, reused), clusterOpDelete)
}

// TestDeletingRecordLeftByCrash 上次删到一半时主控退出、留下删除中的记录（不起轮询协程）：改容量、显示直连管理地址与重启都 409
// cluster_node_busy（正在删除）；默认的删除（要 wipe）因为查不到账户数 409 cluster_node_accounts_unknown，说明写出主控不查询它（记录停在
// 删除中），只给 ?wipe=0 与 ?force=1；?wipe=0 可以再删，节点上清理失败时记录仍为删除中；?force=1 只删本机（不连节点），写 L46
func TestDeletingRecordLeftByCrash(t *testing.T) {
	const id = "n-0a1b2c3d"
	var dials atomic.Int32
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			seedNodeRecord(t, dir, id, randomHexForTest(t, 32), func(record *cluster.NodeRecord) {
				record.State, record.RootSetupDone, record.KeyInstalled = cluster.NodeRecordDeleting, true, true
			})
			writeControllerKeyForTest(t, dir)
		},
		fleet: func(f *clusterFleet) { f.dialer = refusingDialer{count: &dials} },
	})
	f := env.controller.fleet
	node := lookupNode(t, f, id)
	target := "/api/cluster/nodes/" + id
	for _, request := range []struct{ name, method, target, body string }{
		{"改容量", http.MethodPut, target + "/capacity", `{"override":3}`},
		{"显示直连管理地址", http.MethodPost, target + "/reveal-admin", ""},
		{"重启", http.MethodPost, target + "/restart", ""},
	} {
		recorder := nodesAPIRequest(t, env.handler, request.method, request.target, request.body)
		expectError(t, request.name, recorder, http.StatusConflict, "cluster_node_busy")
		if !strings.Contains(recorder.Body.String(), "正在删除") {
			t.Fatalf("%s：409 的说明：%s", request.name, recorder.Body.String())
		}
	}
	assertOpLockFree(t, "重启", node)
	assertClusterAdminError(t, nodesAPIRequest(t, env.handler, http.MethodDelete, target, ""), http.StatusConflict,
		"cluster_node_accounts_unknown", errClusterAccountsUnknownDeleting.message)
	const deletingReason = "主控查询不了这台节点的状态（上次没有删完，记录停在删除中）"
	if !strings.Contains(errClusterAccountsUnknownDeleting.message, deletingReason) {
		t.Fatalf("说明里应写出原因 %q：%q", deletingReason, errClusterAccountsUnknownDeleting.message)
	}
	f.mu.Lock()
	polling := node.poller != nil
	f.mu.Unlock()
	if polling || dials.Load() != 0 {
		t.Fatalf("删除中的记录不起轮询协程、不连节点：polling=%t dials=%d", polling, dials.Load())
	}

	if recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, target+"?wipe=0", ""); recorder.Code != http.StatusAccepted {
		t.Fatalf("?wipe=0 再删：%d %s", recorder.Code, recorder.Body.String())
	}
	op := waitOpDone(t, node, clusterOpDelete)
	if record, ok := env.controller.nodeRecord(id); op.state != clusterOpFailed || dials.Load() != 1 || !ok ||
		record.State != cluster.NodeRecordDeleting {
		t.Fatalf("连不上节点时删除应失败、记录仍为删除中：%+v dials=%d %+v", op, dials.Load(), record)
	}
	if recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, target+"?force=1", ""); recorder.Code != http.StatusAccepted {
		t.Fatalf("?force=1 再删：%d %s", recorder.Code, recorder.Body.String())
	}
	if op := waitOpDone(t, node, clusterOpDelete); op.state != clusterOpDone || dials.Load() != 1 {
		t.Fatalf("强制删除应完成、不连节点：%+v dials=%d", op, dials.Load())
	}
	if _, ok := env.controller.nodeRecord(id); ok {
		t.Fatal("记录应删掉")
	}
	if lines := logsWithPrefix(env.manager.requests, "集群：强制删除了连不上的节点"); !slices.Equal(lines,
		[]string{clusterLogNodeForceDeleted("n1", id)}) {
		t.Fatalf("L46：%q", lines)
	}
}

// TestNodesSortedByAddedAt 节点列表按添加的时刻排（不按节点 ID）
func TestNodesSortedByAddedAt(t *testing.T) {
	const late, early = "n-0a1b2c3d", "n-5e6f7a8b"
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			seedNodeRecord(t, dir, late, "", nil)
			seedNodeRecord(t, dir, early, "", func(record *cluster.NodeRecord) {
				record.Name, record.Host, record.AddedAt = "n2", "node2.example.com", record.AddedAt.Add(-time.Hour)
			})
		},
	})
	var dto api.ClusterNodesDTO
	if err := json.Unmarshal(nodesAPIRequest(t, env.handler, http.MethodGet, "/api/cluster/nodes", "").Body.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range dto.Nodes {
		ids = append(ids, row.ID)
	}
	if !slices.Equal(ids, []string{early, late}) {
		t.Fatalf("节点行的顺序 = %q，期望按添加的时刻 %q", ids, []string{early, late})
	}
}

// TestDeleteLocalRemovalOrder 本机删除的顺序按 D26：节点秘密、known_hosts 里这一行与 nodes/<id>/ 都删掉之后才从 state.json 删记录（记录
// 不在时不会留下没人管的秘密文件）。节点秘密删不掉时不往下删：记录留在删除中，操作失败并提示带 ?force=1 再删（审计 node.delete error
// internal，不写 L45、不发 removed 事件），处理好之后 ?force=1 删干净；known_hosts 里这一行删不掉时写进摘要的提示，记录照样删掉
func TestDeleteLocalRemovalOrder(t *testing.T) {
	const id, stuck, noHosts = "n-0a1b2c3d", "n-5e6f7a8b", "n-9c0d1e2f"
	var seeded, seededStuck seededNode
	var mu sync.Mutex
	var leftover []string
	removed := false
	events := &nodeEventRecorder{}
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			seeded = seedNodeRecord(t, dir, id, "", nil)
			rename := func(name string) func(*cluster.NodeRecord) {
				return func(record *cluster.NodeRecord) { record.Name, record.Host = name, name+".example.com" }
			}
			seededStuck = seedNodeRecord(t, dir, stuck, "", rename("n2"))
			seedNodeRecord(t, dir, noHosts, "", rename("n3"))
		},
		fleet: func(f *clusterFleet) {
			f.controller.publish = events.record
			f.controller.onStateWrite = func(state cluster.ControllerState) {
				if _, exists := state.Nodes[id]; exists {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if removed {
					return
				}
				removed = true
				for _, path := range []string{f.secretsPath(id), filepath.Dir(f.provisionPath(id))} {
					if _, err := os.Lstat(path); err == nil {
						leftover = append(leftover, filepath.Base(path))
					}
				}
				if known, _, _ := f.knownHosts.Lookup(clusterRecordAddr(seeded.record), seeded.key); known {
					leftover = append(leftover, "known_hosts")
				}
			}
		},
	})
	f := env.controller.fleet
	remove := func(node, query, state string) *clusterNodeOp {
		t.Helper()
		recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, "/api/cluster/nodes/"+node+query, "")
		if recorder.Code != http.StatusAccepted {
			t.Fatalf("删除 %s：%d %s", node, recorder.Code, recorder.Body.String())
		}
		op := waitOpDone(t, lookupNode(t, f, node), clusterOpDelete)
		if op.state != state {
			t.Fatalf("删除 %s 应为 %s：%+v", node, state, op)
		}
		return op
	}
	remove(id, "", clusterOpDone)
	if _, ok := env.controller.nodeRecord(id); ok {
		t.Fatal("n1 的记录应删掉")
	}
	mu.Lock()
	if !removed || len(leftover) != 0 {
		t.Fatalf("从 state.json 删记录时本机的文件应已删掉：removed=%t 还在 %q", removed, leftover)
	}
	mu.Unlock()

	// n2 的节点秘密换成一个不是空的目录：删不掉
	secrets := f.secretsPath(stuck)
	if err := os.Remove(secrets); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(secrets, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	op := remove(stuck, "", clusterOpFailed)
	record, ok := env.controller.nodeRecord(stuck)
	if !strings.HasPrefix(op.err, "节点秘密删不掉：") || !strings.Contains(op.err, "?force=1") || !ok ||
		record.State != cluster.NodeRecordDeleting {
		t.Fatalf("节点秘密删不掉时操作应失败、记录留在删除中：%+v %+v", op, record)
	}
	if _, err := os.Lstat(filepath.Dir(f.provisionPath(stuck))); err != nil {
		t.Fatalf("节点秘密删不掉时不往下删：%v", err)
	}
	if known, _, _ := f.knownHosts.Lookup(clusterRecordAddr(seededStuck.record), seededStuck.key); !known {
		t.Fatal("节点秘密删不掉时 known_hosts 里这一行应还在")
	}
	if !slices.ContainsFunc(readAuditForTest(t, env.dir), func(entry fleet.Entry) bool {
		return entry.Action == "node.delete" && entry.Node == stuck && entry.Result == "error" && entry.Code == fleet.CategoryInternal
	}) || len(logsWithPrefix(env.manager.requests, "集群：已删除节点 | 节点=n2")) != 0 || events.has(stuck, "removed") {
		t.Fatalf("失败的删除应审计、不写 L45、不发 removed 事件：%+v", readAuditForTest(t, env.dir))
	}
	if err := os.RemoveAll(secrets); err != nil {
		t.Fatal(err)
	}
	remove(stuck, "?force=1", clusterOpDone)
	if _, ok := env.controller.nodeRecord(stuck); ok {
		t.Fatal("?force=1 再删之后 n2 的记录应删掉")
	}

	// known_hosts 换成一个目录：这一行删不掉，写进提示，记录照样删掉
	hosts := filepath.Join(env.dir, clusterKnownHostsFile)
	if err := os.Remove(hosts); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(hosts, 0o700); err != nil {
		t.Fatal(err)
	}
	remove(noHosts, "", clusterOpDone)
	if _, ok := env.controller.nodeRecord(noHosts); ok {
		t.Fatal("n3 的记录应删掉")
	}
	if !slices.ContainsFunc(env.controller.summary().Warnings, func(warning string) bool {
		return strings.HasPrefix(warning, "集群：删除节点 n3 时本机的文件没有删干净 | 错误=")
	}) {
		t.Fatalf("删不掉的文件应写进摘要的提示：%q", env.controller.summary().Warnings)
	}
}

// TestDeleteRecordWriteFailure 本机的文件删掉之后记录写不进 state.json：记录留在删除中（不改回原来的状态、不再查询），操作失败并提示带
// ?force=1 再删（审计 node.delete error internal，不写 L45、不发 removed 事件）；state.json 好了之后 ?force=1 删掉记录
func TestDeleteRecordWriteFailure(t *testing.T) {
	const id = "n-0a1b2c3d"
	var swapped atomic.Bool
	var dials atomic.Int32
	events := &nodeEventRecorder{}
	var seeded seededNode
	statePath := filepath.Join("runtime", "cluster", cluster.ControllerStateFile)
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) { seeded = seedNodeRecord(t, dir, id, "", nil) },
		fleet: func(f *clusterFleet) {
			f.dialer = refusingDialer{count: &dials}
			f.controller.publish = events.record
			f.controller.onStateWrite = func(state cluster.ControllerState) {
				records, _ := state.NodeRecords()
				if record, ok := records[id]; !ok || record.State != cluster.NodeRecordDeleting || swapped.Swap(true) {
					return
				}
				// 记下删除中之后 state.json 就写不进去了（换成一个目录）
				if err := os.Remove(statePath); err != nil {
					t.Error(err)
					return
				}
				if err := os.Mkdir(statePath, 0o700); err != nil {
					t.Error(err)
				}
			}
		},
	})
	f := env.controller.fleet
	node := lookupNode(t, f, id)
	target := "/api/cluster/nodes/" + id
	if recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, target, ""); recorder.Code != http.StatusAccepted {
		t.Fatalf("删除：%d %s", recorder.Code, recorder.Body.String())
	}
	op := waitOpDone(t, node, clusterOpDelete)
	record, ok := env.controller.nodeRecord(id)
	if op.state != clusterOpFailed || !strings.Contains(op.err, "?force=1") || !ok || record.State != cluster.NodeRecordDeleting {
		t.Fatalf("记录写不进去时操作应失败、记录留在删除中：%+v %+v", op, record)
	}
	for _, path := range []string{f.secretsPath(id), filepath.Dir(f.provisionPath(id))} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("%s 应已删掉：%v", filepath.Base(path), err)
		}
	}
	if known, _, _ := f.knownHosts.Lookup(clusterRecordAddr(seeded.record), seeded.key); known {
		t.Fatal("known_hosts 里这一行应已删掉")
	}
	if !slices.ContainsFunc(readAuditForTest(t, env.dir), func(entry fleet.Entry) bool {
		return entry.Action == "node.delete" && entry.Result == "error" && entry.Code == fleet.CategoryInternal
	}) || len(logsWithPrefix(env.manager.requests, "集群：已删除节点")) != 0 || events.has(id, "removed") {
		t.Fatalf("失败的删除应审计、不写 L45、不发 removed 事件：%+v", readAuditForTest(t, env.dir))
	}
	f.mu.Lock()
	polling := node.poller != nil
	f.mu.Unlock()
	if polling || dials.Load() != 0 {
		t.Fatalf("记录写不进去之后不应再查询节点：polling=%t dials=%d", polling, dials.Load())
	}

	if err := os.Remove(statePath); err != nil {
		t.Fatal(err)
	}
	if recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, target+"?force=1", ""); recorder.Code != http.StatusAccepted {
		t.Fatalf("?force=1 再删：%d %s", recorder.Code, recorder.Body.String())
	}
	if op := waitOpDone(t, node, clusterOpDelete); op.state != clusterOpDone {
		t.Fatalf("?force=1 再删应完成：%+v", op)
	}
	if _, exists := fleetTestState(t, env.dir).Nodes[id]; exists {
		t.Fatal("state.json 里不应再有这条记录")
	}
}

// TestDeleteRacesAddKnownHosts 删除与添加同一个地址交错：记录改为删除中时（known_hosts 里旧的那一行还在）添加同一个地址 409
// cluster_node_exists，查重算上删除中的记录，不钉主机密钥；删除从 state.json 删记录时（添加的查重这时才放行）known_hosts 里旧的那一行
// 已经删掉，添加随后钉进的新主机密钥留着
func TestDeleteRacesAddKnownHosts(t *testing.T) {
	const id, addr = "n-0a1b2c3d", "127.0.0.1:22"
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	newKey, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := ssh.FingerprintSHA256(newKey)
	const earlyProbe, lateProbe = "p-0011223344556677", "p-00112233aabbccdd"
	var armed, tried, fired atomic.Bool
	var fleetRef atomic.Pointer[clusterFleet]
	added := make(chan struct{})
	var result api.ClusterAddNodeResult
	var addErr, earlyErr error
	var earlyPinned bool
	var dials atomic.Int32
	add := func(f *clusterFleet, probeID string) (api.ClusterAddNodeResult, error) {
		var input api.ClusterAddNodeInput
		body := `{"probe_id":"` + probeID + `","fingerprint_confirmed":"` + fingerprint + `","expected_fingerprint":"` + fingerprint +
			`","password":"pw-example"}`
		if err := json.Unmarshal([]byte(body), &input); err != nil {
			return api.ClusterAddNodeResult{}, err
		}
		return f.addNode(context.Background(), &input, api.ClusterRequestMeta{From: "127.0.0.1", Secure: true})
	}
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			seedNodeRecord(t, dir, id, "", func(record *cluster.NodeRecord) { record.Host = "127.0.0.1" })
		},
		fleet: func(f *clusterFleet) {
			f.dialer = refusingDialer{count: &dials}
			f.allowLocalTargets = true
			f.controller.onStateWrite = func(state cluster.ControllerState) {
				if !armed.Load() {
					return
				}
				f := fleetRef.Load()
				if records, _ := state.NodeRecords(); records[id].State == cluster.NodeRecordDeleting {
					if tried.Swap(true) {
						return
					}
					// 记录刚改为删除中（还没删 known_hosts 里旧的那一行）：添加同一个地址应 409。添加在另一个 goroutine 里跑：查重放行时
					// 它要写 state.json，而这里（删除的 goroutine）拿着 state.json 的写锁，会一直等到下面的期限
					done := make(chan error, 1)
					go func() {
						_, err := add(f, earlyProbe)
						done <- err
					}()
					select {
					case earlyErr = <-done:
					case <-time.After(10 * time.Second):
						earlyErr = errors.New("添加一直没有返回（查重没有算上删除中的记录，在等 state.json 的写锁）")
					}
					earlyPinned, _, _ = f.knownHosts.Lookup(addr, newKey)
					return
				}
				if _, exists := state.Nodes[id]; exists || fired.Swap(true) {
					return
				}
				// 记录刚从 state.json 删掉：这时添加同一个地址（查重放行），等它把新的主机密钥钉进 known_hosts 再让删除继续
				go func() {
					defer close(added)
					result, addErr = add(f, lateProbe)
				}()
				waitUntil(10*time.Second, func() bool {
					known, _, _ := f.knownHosts.Lookup(addr, newKey)
					return known
				})
			}
		},
	})
	f := env.controller.fleet
	fleetRef.Store(f)
	now := f.now()
	// 每次添加取走一个探测结果（查重之前）：删除中那一次与记录删掉之后那一次各用一个
	for _, probeID := range []string{earlyProbe, lateProbe} {
		f.probes.put(&clusterProbe{
			id: probeID, host: "127.0.0.1", port: 22, key: newKey, keyType: newKey.Type(), fingerprint: fingerprint,
			expires: now.Add(10 * time.Minute),
		}, now)
	}
	old := lookupNode(t, f, id)
	armed.Store(true)
	if recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, "/api/cluster/nodes/"+id, ""); recorder.Code != http.StatusAccepted {
		t.Fatalf("删除：%d %s", recorder.Code, recorder.Body.String())
	}
	if op := waitOpDone(t, old, clusterOpDelete); op.state != clusterOpDone {
		t.Fatalf("删除应完成：%+v", op)
	}
	var conflict *adminOperationError
	if !tried.Load() || !errors.As(earlyErr, &conflict) || conflict.status != http.StatusConflict ||
		conflict.code != "cluster_node_exists" || earlyPinned {
		t.Fatalf("记录为删除中时添加同一个地址应 409 cluster_node_exists、不钉主机密钥：tried=%t err=%v pinned=%t", tried.Load(), earlyErr,
			earlyPinned)
	}
	select {
	case <-added:
	case <-time.After(time.Minute):
		t.Fatal("添加一直没有返回")
	}
	if addErr != nil {
		t.Fatalf("添加：%v", addErr)
	}
	if _, ok := env.controller.nodeRecord(result.NodeID); !ok {
		t.Fatalf("新节点 %s 应已登记", result.NodeID)
	}
	if known, _, _ := f.knownHosts.Lookup(addr, newKey); !known {
		t.Fatal("新节点钉进 known_hosts 的主机密钥不应被删除删掉")
	}
}

// TestCapacityWakesPoller 改容量覆盖值时叫醒轮询协程重新算告警：状态查询的周期为 1 小时（之后不再查询），覆盖值改为 1 之后不等下一次
// 状态查询就有 capacity_too_small
func TestCapacityWakesPoller(t *testing.T) {
	var node *fleetTestNode
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) { node = seedFleetNode(t, dir) },
		fleet:  func(f *clusterFleet) { f.pollInterval = time.Hour },
	})
	f := env.controller.fleet
	fleetNode := lookupNode(t, f, fleetTestNodeID)
	if !waitUntil(20*time.Second, func() bool { return fleetNode.live.snapshot().Status != nil }) {
		t.Fatal("轮询协程一直没有拿到状态")
	}
	tooSmall := func() bool {
		return slices.ContainsFunc(fleetNode.live.snapshot().Alerts, func(alert clusterNodeAlert) bool {
			return alert.Code == clusterAlertCapacityTooSmall
		})
	}
	record, _ := env.controller.nodeRecord(fleetTestNodeID)
	record.CapacityOverride = 1
	if _, small := nodeCapacity(record, nil, f.currentSettings().capacity); !small || tooSmall() {
		t.Fatal("测试前提：8 核 32 GB 不算太小，容量 1 算太小")
	}
	statuses := node.statuses.Load()
	recorder := nodesAPIRequest(t, env.handler, http.MethodPut, "/api/cluster/nodes/"+fleetTestNodeID+"/capacity", `{"override":1}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("改容量：%d %s", recorder.Code, recorder.Body.String())
	}
	if !waitUntil(20*time.Second, tooSmall) || node.statuses.Load() != statuses {
		t.Fatalf("改容量之后应随即算出 capacity_too_small（不等状态查询：%d → %d）", statuses, node.statuses.Load())
	}
}

// blockingDialer 为一直连不上、直到 ctx 结束的假拨号器（开始拨号时通知 entered）
type blockingDialer struct {
	entered chan struct{}
}

func (d blockingDialer) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	select {
	case d.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestDeleteInterruptedWhileDialing 删除在连节点时关闭了主控模式：操作失败、原因为“删除被中断”，审计 node.delete error interrupted（不是
// 连不上节点），记录改回原来的状态
func TestDeleteInterruptedWhileDialing(t *testing.T) {
	const id = "n-0a1b2c3d"
	entered := make(chan struct{}, 1)
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			seedNodeRecord(t, dir, id, "", func(record *cluster.NodeRecord) { record.KeyInstalled = true })
			writeControllerKeyForTest(t, dir)
		},
		fleet: func(f *clusterFleet) { f.dialer = blockingDialer{entered: entered} },
	})
	node := lookupNode(t, env.controller.fleet, id)
	recorder := nodesAPIRequest(t, env.handler, http.MethodDelete, "/api/cluster/nodes/"+id+"?wipe=0", "")
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("删除：%d %s", recorder.Code, recorder.Body.String())
	}
	select {
	case <-entered:
	case <-time.After(time.Minute):
		t.Fatal("删除一直没有连节点")
	}
	if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
		t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
	}
	if op := node.opState.Load(); op == nil || op.state != clusterOpFailed || op.err != clusterDeleteInterruptedText {
		t.Fatalf("被中断的删除：%+v", op)
	}
	if !slices.ContainsFunc(readAuditForTest(t, env.dir), func(entry fleet.Entry) bool {
		return entry.Action == "node.delete" && entry.Result == "error" && entry.Code == fleet.CategoryInterrupted
	}) {
		t.Fatalf("应审计 node.delete error interrupted：%+v", readAuditForTest(t, env.dir))
	}
	records, err := fleetTestState(t, env.dir).NodeRecords()
	if err != nil || records[id].State != cluster.NodeRecordProvisionFailed {
		t.Fatalf("记录应改回原来的状态：%v %+v", err, records[id])
	}
}
