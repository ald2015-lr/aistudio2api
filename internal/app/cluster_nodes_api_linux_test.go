package app

import (
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
)

// 节点接口经分发器的整条链路（规格测试 17a、22、23、27a、28）：先按 cluster_provision_linux_test.go 的装机环境把节点装好（sshtest、真的
// 分发器副本、start.sh 桩、假节点 HTTP 服务），再列表、删除、重启。只连 127.0.0.1，计时只用有期限的就绪轮询

// jsonKeys 返回 JSON 对象的键（排序）
func jsonKeys(t *testing.T, value any) []string {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("不是 JSON 对象：%v", value)
	}
	return slices.Sorted(maps.Keys(object))
}

// expectKeys 断言 JSON 对象的键恰为 want
func expectKeys(t *testing.T, name string, value any, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := jsonKeys(t, value); !slices.Equal(got, want) {
		t.Fatalf("%s 的键 = %q，期望 %q", name, got, want)
	}
}

// nodeRowKeys 为节点行的键
var nodeRowKeys = []string{"id", "name", "host", "ssh_port", "state", "install_dir", "node_port", "key_type", "fingerprint", "version",
	"host_stats", "accounts", "workers", "capacity", "capacity_override", "rtt_ms", "clock_skew_ms", "browser_nice", "last_error",
	"provision", "op", "alerts", "auto_assign", "port_reports", "restart_required"}

// TestNodesListShape 节点列表与详情的形状（规格测试 22）：装好一台节点之后 GET /api/cluster/nodes 的键（controller、nodes、alerts、
// public_key、fingerprint；本机一行、节点一行（提交 7 加 restart_required）、装机概况各自的键），列表没有内容时为 []；节点就绪、版本没有不同、容量与机器指标来自状态，
// 环境比对的警告成为 env_parity 告警（也在总的告警里，带节点 ID）；公钥行与 .pub 相同。详情另有 16 步的装机进度、预检信息、环境比对与
// 最近一次设置同步（last_sync，装机的 connect 一步同步过）。
// 回答、state.json、cluster 事件与运行日志里都没有节点令牌、API Key、管理令牌与 root 密码
func TestNodesListShape(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	id := env.add(nil)
	env.waitReady(id)
	waitFleetState(t, env.f, id, cluster.NodeStateReady)
	if !waitUntil(20*time.Second, func() bool { return lookupNode(t, env.f, id).live.snapshot().Status != nil }) {
		t.Fatal("轮询协程一直没有拿到状态")
	}

	list := env.request(http.MethodGet, "/api/cluster/nodes", nil, nil)
	if list.Code != http.StatusOK {
		t.Fatalf("节点列表：%d %s", list.Code, list.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(list.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	expectKeys(t, "节点列表", raw, "controller", "nodes", "alerts", "public_key", "fingerprint")
	expectKeys(t, "本机一行", raw["controller"], "controller_id", "version", "host_stats", "accounts", "workers", "capacity")
	nodes, ok := raw["nodes"].([]any)
	if !ok || len(nodes) != 1 {
		t.Fatalf("nodes 应为一行：%v", raw["nodes"])
	}
	expectKeys(t, "节点行", nodes[0], nodeRowKeys...)
	expectKeys(t, "装机概况", nodes[0].(map[string]any)["provision"], "state", "step", "failed_step", "need_root")
	if _, ok := raw["alerts"].([]any); !ok {
		t.Fatalf("alerts 应为列表：%v", raw["alerts"])
	}

	var dto api.ClusterNodesDTO
	if err := json.Unmarshal(list.Body.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	row := dto.Nodes[0]
	record, _ := env.controller.nodeRecord(id)
	if row.ID != id || row.Name != "n1" || row.State != cluster.NodeStateReady || row.NodePort != env.nodePort ||
		row.Fingerprint != env.fingerprint() || row.Version == nil || !row.Version.Match || row.Version.ShippedSHA256 != record.BinarySHA256 ||
		row.HostStats == nil || row.HostStats.CPUs != 8 || row.Capacity <= 0 || row.RTTMS == nil || row.ClockSkewMS == nil ||
		row.Provision != (api.ClusterProvisionSummary{State: "done"}) || row.Op == nil || row.Op.Name != clusterOpProvision ||
		row.Op.State != clusterOpDone || dto.Controller.ControllerID != env.controller.controllerID() {
		t.Fatalf("节点行：%+v", row)
	}
	parity := slices.IndexFunc(row.Alerts, func(alert api.ClusterAlert) bool { return alert.Code == clusterAlertEnvParity })
	if parity < 0 || row.Alerts[parity].Node != id || !slices.Contains(dto.Alerts, row.Alerts[parity]) {
		t.Fatalf("环境比对的警告应成为 env_parity 告警：%+v / %+v", row.Alerts, dto.Alerts)
	}
	public, err := os.ReadFile(filepath.Join(env.dir, clusterSecretsDir, fleet.ControllerKeyFile+".pub"))
	if err != nil || dto.PublicKey != strings.TrimSpace(string(public)) || !strings.HasPrefix(dto.Fingerprint, "SHA256:") {
		t.Fatalf("主控公钥：%q %q（%v）", dto.PublicKey, dto.Fingerprint, err)
	}

	detail := env.request(http.MethodGet, "/api/cluster/nodes/"+id, nil, nil)
	raw = nil
	if err := json.Unmarshal(detail.Body.Bytes(), &raw); err != nil || detail.Code != http.StatusOK {
		t.Fatalf("节点详情：%d %s", detail.Code, detail.Body.String())
	}
	expectKeys(t, "节点详情", raw, append(slices.Clone(nodeRowKeys), "preflight", "parity", "login_user", "added_at", "restrict_from",
		"fingerprint_verified", "last_sync")...)
	expectKeys(t, "最近一次同步", raw["last_sync"], "id", "name", "ok", "restart_required", "changed", "error", "code", "reason", "time")
	expectKeys(t, "详情的装机进度", raw["provision"], "state", "step", "failed_step", "need_root", "steps", "updated")
	expectKeys(t, "预检信息", raw["preflight"], "arch", "os", "glibc", "cpus", "mem_total_mb", "authorized_keys", "controller_ip")
	var parsed api.ClusterNodeDetail
	if err := json.Unmarshal(detail.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Provision.Steps) != len(fleet.Steps()) || parsed.Provision.Steps[0].Name != fleet.StepProbe || len(parsed.Parity) == 0 ||
		parsed.Preflight.ControllerIP != "127.0.0.1" || parsed.LoginUser != "root" || !parsed.RestrictFrom || !parsed.FingerprintVerified {
		t.Fatalf("节点详情：%+v", parsed)
	}
	expectError(t, "没有这个节点", env.request(http.MethodGet, "/api/cluster/nodes/n-99999999", nil, nil), http.StatusNotFound,
		"cluster_node_unknown")

	var secrets cluster.NodeSecrets
	if exists, err := cluster.ReadJSON(env.f.secretsPath(id), &secrets); err != nil || !exists {
		t.Fatal(err)
	}
	state, _ := os.ReadFile(filepath.Join(env.dir, cluster.ControllerStateFile))
	texts := []string{list.Body.String(), detail.Body.String(), string(state)}
	texts = append(texts, serviceLogMessages(env.manager.requests)...)
	env.mu.Lock()
	for _, event := range env.events {
		data, _ := json.Marshal(event)
		texts = append(texts, string(data))
	}
	env.mu.Unlock()
	for _, secret := range []string{secrets.NodeToken(), secrets.APIKey(), secrets.AdminToken(), env.password} {
		if secret == "" {
			t.Fatal("测试前提：秘密不应为空")
		}
		for _, text := range texts {
			if strings.Contains(text, secret) {
				t.Fatalf("节点列表、详情、state.json、事件与日志里不应有秘密：%q", cluster.CutChars(text, 200))
			}
		}
	}
}

// verbsAfter 返回分发器在第 from 条之后收到的命令（整条命令行）
func (env *provisionEnv) verbsAfter(from int) []string {
	env.mu.Lock()
	defer env.mu.Unlock()
	return slices.Clone(env.verbs[from:])
}

// verbCount 返回分发器到此刻收到的命令数
func (env *provisionEnv) verbCount() int {
	env.mu.Lock()
	defer env.mu.Unlock()
	return len(env.verbs)
}

// installAuthorizedKeys 把假根里 root 装机脚本写好的 authorized_keys 放到分发器 conf 的 AUTHORIZED_KEYS（安装目录的 .ssh），另加一行
// 其他用途的密钥，返回其他那一行（revoke-self 只删主控的那一行）
func (env *provisionEnv) installAuthorizedKeys() string {
	env.t.Helper()
	data, err := os.ReadFile(env.authorizedKeysPath())
	if err != nil || !strings.Contains(string(data), "aistudio2api-controller-") {
		env.t.Fatalf("假根里应有主控密钥行：%v", err)
	}
	other := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOtherKeyForTestOnlyxxxxxxxxxxxxxxxxxxxxxx ops@example.com"
	writeProvisionFile(env.t, filepath.Join(env.install, ".ssh", "authorized_keys"), string(data)+other+"\n", 0o600)
	return other
}

// TestDeleteNode 删除装好的节点（规格测试 23，D26）：分发器依次收到 stop、disable、wipe、revoke-self <主控 ID>；节点上的 .env、
// .admin-token 与 runtime 删掉，authorized_keys 只删主控的那一行；本机的记录、节点秘密、nodes/<id>/ 与 known_hosts 里这一行删掉；L45
// （已清理）、审计 node.delete（来源 127.0.0.1）、removed 事件、摘要的节点数为 0。?wipe=0 不执行 wipe、节点上的 .env 留着，L45 写
// 保留了数据。删除进行中再删、重启都是 409 cluster_node_busy
func TestDeleteNode(t *testing.T) {
	for _, wipe := range []bool{true, false} {
		name := "wipe"
		if !wipe {
			name = "keep"
		}
		t.Run(name, func(t *testing.T) {
			env := newProvisionEnv(t, provisionEnvOptions{})
			id := env.add(nil)
			env.waitReady(id)
			waitFleetState(t, env.f, id, cluster.NodeStateReady)
			other := env.installAuthorizedKeys()
			for _, path := range []string{".env", ".admin-token", filepath.Join("runtime", "cluster", "node.json")} {
				if _, err := os.Stat(filepath.Join(env.install, path)); err != nil {
					t.Fatalf("测试前提：节点上应有 %s：%v", path, err)
				}
			}
			before := env.verbCount()
			release := env.blockVerb(fleet.VerbRevokeSelf)
			target := "/api/cluster/nodes/" + id
			if !wipe {
				target += "?wipe=0"
			}
			recorder := env.request(http.MethodDelete, target, nil, nil)
			if recorder.Code != http.StatusAccepted || recorder.Body.String() != `{"node_id":"`+id+`","op":"delete"}`+"\n" {
				t.Fatalf("删除：%d %s", recorder.Code, recorder.Body.String())
			}
			node := lookupNode(t, env.f, id)
			if !waitUntil(time.Minute, func() bool { return slices.Contains(env.verbList(), string(fleet.VerbRevokeSelf)) }) {
				t.Fatalf("分发器一直没有收到 revoke-self：%q", env.verbsAfter(before))
			}
			var row api.ClusterNodeDetail
			if err := json.Unmarshal(env.request(http.MethodGet, "/api/cluster/nodes/"+id, nil, nil).Body.Bytes(), &row); err != nil ||
				row.State != cluster.NodeStateDeleting || row.Op == nil || row.Op.Name != clusterOpDelete || row.Op.State != clusterOpRunning {
				t.Fatalf("删除进行中：%+v", row.ClusterNodeRow)
			}
			expectError(t, "删除中再删", env.request(http.MethodDelete, "/api/cluster/nodes/"+id, nil, nil), http.StatusConflict, "cluster_node_busy")
			expectError(t, "删除中重启", env.request(http.MethodPost, "/api/cluster/nodes/"+id+"/restart", nil, nil), http.StatusConflict,
				"cluster_node_busy")
			release()
			if op := waitOpDone(t, node, clusterOpDelete); op.state != clusterOpDone {
				t.Fatalf("删除应完成：%+v", op)
			}

			want := []string{"stop", "disable", "wipe", "revoke-self " + env.controller.controllerID()}
			if !wipe {
				want = slices.Delete(want, 2, 3)
			}
			if got := slices.DeleteFunc(env.verbsAfter(before), func(verb string) bool { return verb == string(fleet.VerbStatus) }); !slices.Equal(got, want) {
				t.Fatalf("分发器收到的命令 = %q，期望 %q", got, want)
			}
			keys, err := os.ReadFile(filepath.Join(env.install, ".ssh", "authorized_keys"))
			if err != nil || strings.Contains(string(keys), "aistudio2api-controller-") || !strings.Contains(string(keys), other) {
				t.Fatalf("authorized_keys 应只删主控的那一行：%q（%v）", keys, err)
			}
			for _, path := range []string{".env", ".admin-token", "runtime"} {
				_, err := os.Lstat(filepath.Join(env.install, path))
				if wipe != os.IsNotExist(err) {
					t.Fatalf("节点上的 %s：wipe=%t 时 %v", path, wipe, err)
				}
			}
			if _, ok := env.controller.nodeRecord(id); ok {
				t.Fatal("记录应删掉")
			}
			for _, path := range []string{env.f.secretsPath(id), filepath.Dir(env.f.provisionPath(id))} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("%s 应删掉：%v", filepath.Base(path), err)
				}
			}
			if known, _, _ := env.f.knownHosts.Lookup(env.server.Addr, env.server.HostKeys()[0]); known {
				t.Fatal("known_hosts 里不应再有这一行")
			}
			cleanup := clusterDeleteCleaned
			if !wipe {
				cleanup = clusterDeleteKeptData
			}
			if lines := env.logs("集群：已删除节点"); !slices.Equal(lines, []string{clusterLogNodeDeleted("n1", id, cleanup)}) {
				t.Fatalf("L45：%q", lines)
			}
			if !slices.ContainsFunc(env.auditEntries(), func(entry fleet.Entry) bool {
				return entry.Action == "node.delete" && entry.Node == id && entry.Result == "ok" && entry.From == "127.0.0.1"
			}) {
				t.Fatalf("应审计 node.delete：%+v", env.auditEntries())
			}
			env.mu.Lock()
			removed := slices.ContainsFunc(env.events, func(event api.AdminEvent) bool {
				return event.Data == clusterEventData{NodeID: id, Kind: "removed"}
			})
			env.mu.Unlock()
			if !removed {
				t.Fatal("应发 removed 事件")
			}
			if summary := env.controller.summary(); summary.Nodes != 0 {
				t.Fatalf("摘要的节点数应为 0：%+v", summary)
			}
		})
	}
}

// TestDeleteAfterPartialRootSetup 主控密钥装进节点之后 root 装机脚本才失败（规格测试 17a，D26）：sshd -t 的桩失败（勾了“装完关闭 root
// 密码登录”）→ root-setup 失败、key_installed 为真、root_setup_done 为假，预检时安装目录不存在（记录的 install_dir_state 为 absent）。
// 节点从来没有回答过状态，但安装目录里不会有数据（没有下发程序、原来没有这个目录）：默认的删除照样到节点上清理，程序包还没装上（没有
// start.sh）不执行 stop 与 disable，只 wipe 与 revoke-self，主控的那一行从 authorized_keys 删掉，L45 写“已清理”；?wipe=0 只 revoke-self，
// L45 写“已撤销密钥，保留了数据”（没有停用什么）
func TestDeleteAfterPartialRootSetup(t *testing.T) {
	for _, wipe := range []bool{true, false} {
		name := "wipe"
		if !wipe {
			name = "keep"
		}
		t.Run(name, func(t *testing.T) {
			env := newProvisionEnv(t, provisionEnvOptions{})
			env.controlFile("sshd-t.exit", "1")
			id := env.add(func(body map[string]any) { body["disable_root_password_login"] = true })
			env.waitFailed(id, fleet.StepRootSetup, fleet.CategoryRootScript)
			record, _ := env.controller.nodeRecord(id)
			if !record.KeyInstalled || record.RootSetupDone || record.BinarySHA256 != "" ||
				record.InstallDirState != fleet.InstallDirAbsent {
				t.Fatalf("测试前提：key_installed 为真、root_setup_done 为假、没有下发程序、预检时安装目录不存在：%+v", record)
			}
			// 节点上的 sshd 已经认主控密钥（authorized_keys 里有那一行）：sshtest 照这一行认
			env.syncAuthorizedKey(id)
			env.installAuthorizedKeys()
			before := env.verbCount()
			target, want, cleanup := "/api/cluster/nodes/"+id, []string{"wipe"}, clusterDeleteCleaned
			if !wipe {
				target, want, cleanup = target+"?wipe=0", nil, clusterDeleteRevokedOnly
			}
			want = append(want, "revoke-self "+env.controller.controllerID())
			if recorder := env.request(http.MethodDelete, target, nil, nil); recorder.Code != http.StatusAccepted {
				t.Fatalf("删除：%d %s", recorder.Code, recorder.Body.String())
			}
			if op := waitOpDone(t, lookupNode(t, env.f, id), clusterOpDelete); op.state != clusterOpDone {
				t.Fatalf("删除应完成：%+v", op)
			}
			if got := env.verbsAfter(before); !slices.Equal(got, want) {
				t.Fatalf("分发器收到的命令 = %q，期望 %q", got, want)
			}
			keys, err := os.ReadFile(filepath.Join(env.install, ".ssh", "authorized_keys"))
			if err != nil || strings.Contains(string(keys), "aistudio2api-controller-") {
				t.Fatalf("主控的那一行应删掉：%q（%v）", keys, err)
			}
			if lines := env.logs("集群：已删除节点"); !slices.Equal(lines, []string{clusterLogNodeDeleted("n1", id, cleanup)}) {
				t.Fatalf("L45：%q", lines)
			}
		})
	}
}

// TestReadAdminTokenValidated read-admin-token 读到的管理令牌按 D53 校验（规格测试 27a）：分发器输出 31 位十六进制、一行带 | 的内容（33
// 个字符：这两种是奇数长度，偶数长度的检查就拦下了），或偶数长度而只有正则（32 到 128 位十六进制）拦得下的 30 位（太短）、130 位
// （太长）、32 位的 g（不是十六进制）与 2 位时，第 13 步失败（dispatcher，节点的管理令牌格式不对），节点秘密里没有管理令牌、显示直连
// 管理地址 409；输出改对之后不带密码重试从这一步续跑、装好，令牌存进节点秘密
func TestReadAdminTokenValidated(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	for index, output := range []string{
		strings.Repeat("a", 31), strings.Repeat("b", 16) + "|" + strings.Repeat("c", 16), // 奇数长度
		strings.Repeat("a", 30), strings.Repeat("a", 130), strings.Repeat("g", 32), "aa", // 偶数长度，只有正则拦得下
	} {
		env.adminTokenOutput.Store(&output)
		var id string
		if index == 0 {
			id = env.add(nil)
		} else {
			id = env.f.nodeList()[0].id
			env.resetOp(id)
			if recorder := env.retry(id, map[string]any{}); recorder.Code != http.StatusAccepted {
				t.Fatalf("重试：%d %s", recorder.Code, recorder.Body.String())
			}
		}
		failed := env.waitFailed(id, fleet.StepReadAdminToken, fleet.CategoryDispatcher)
		// 2 位的输出太短，别的输出里本来就可能有，不查它进没进输出
		if failed.Error != "节点的管理令牌格式不对" || len(output) > 2 && strings.Contains(strings.Join(failed.Output, "\n"), output) {
			t.Fatalf("第 13 步（%d 个字符）：%+v", len(output), failed)
		}
		var secrets cluster.NodeSecrets
		if exists, err := cluster.ReadJSON(env.f.secretsPath(id), &secrets); err != nil || !exists || secrets.AdminToken() != "" {
			t.Fatalf("格式不对的管理令牌（%d 个字符）不应存进节点秘密（%v）", len(output), err)
		}
		expectError(t, "还没有管理令牌", env.request(http.MethodPost, "/api/cluster/nodes/"+id+"/reveal-admin", nil, nil),
			http.StatusConflict, "cluster_node_not_ready")
	}
	env.adminTokenOutput.Store(nil)
	id := env.f.nodeList()[0].id
	env.resetOp(id)
	if recorder := env.retry(id, map[string]any{}); recorder.Code != http.StatusAccepted {
		t.Fatalf("重试：%d %s", recorder.Code, recorder.Body.String())
	}
	env.waitReady(id)
	var secrets cluster.NodeSecrets
	if exists, err := cluster.ReadJSON(env.f.secretsPath(id), &secrets); err != nil || !exists || secrets.AdminToken() != env.adminToken {
		t.Fatalf("重试之后管理令牌应存进节点秘密（%v）", err)
	}
}

// statusRequests 返回假节点服务到此刻回答过的状态查询数
func (env *provisionEnv) statusRequests() int {
	env.mu.Lock()
	defer env.mu.Unlock()
	count := 0
	for _, request := range env.nodeRequests {
		if request == http.MethodPost+" "+clusterStatusPath {
			count++
		}
	}
	return count
}

// finishedVerb 判断分发器已经跑完命令 verb（第一个词）
func (env *provisionEnv) finishedVerb(verb fleet.Verb) bool {
	env.mu.Lock()
	defer env.mu.Unlock()
	return slices.ContainsFunc(env.finished, func(command string) bool { return strings.HasPrefix(command, string(verb)) })
}

// TestRestartNode 重启节点进程（规格测试 28，D27、D61）：202 {"node_id","op":"restart"}；分发器执行 restart 期间派生状态为重启中、操作
// 在跑，再重启与删除 409 cluster_node_busy（正在重启）；restart 跑完而节点进程的启动时刻没有前移时操作仍在跑（之后又回答了 5 次状态
// 查询也一样），启动时刻前移之后操作才完成，写 L47 一次，审计 node.restart，发 op 事件，回到就绪；期间不写疑似失联与失联。start.sh 的桩
// 失败时操作失败并带原因（退出码与输出的最后一行），审计 node.restart error dispatcher，不写 L47
func TestRestartNode(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	id := env.add(nil)
	env.waitReady(id)
	waitFleetState(t, env.f, id, cluster.NodeStateReady)
	node := lookupNode(t, env.f, id)
	release := env.blockVerb(fleet.VerbRestart)
	env.holdBoot.Store(true)
	before := env.verbCount()
	recorder := env.request(http.MethodPost, "/api/cluster/nodes/"+id+"/restart", nil, nil)
	if recorder.Code != http.StatusAccepted || recorder.Body.String() != `{"node_id":"`+id+`","op":"restart"}`+"\n" {
		t.Fatalf("重启：%d %s", recorder.Code, recorder.Body.String())
	}
	if !waitUntil(time.Minute, func() bool { return slices.Contains(env.verbList()[before:], string(fleet.VerbRestart)) }) {
		t.Fatal("分发器一直没有收到 restart")
	}
	var row api.ClusterNodeRow
	if err := json.Unmarshal(env.request(http.MethodGet, "/api/cluster/nodes/"+id, nil, nil).Body.Bytes(), &row); err != nil ||
		row.State != cluster.NodeStateRestarting || row.Op == nil || row.Op.Name != clusterOpRestart || row.Op.State != clusterOpRunning {
		t.Fatalf("重启进行中：%+v", row)
	}
	busy := env.request(http.MethodPost, "/api/cluster/nodes/"+id+"/restart", nil, nil)
	expectError(t, "重启中再重启", busy, http.StatusConflict, "cluster_node_busy")
	if !strings.Contains(busy.Body.String(), "正在重启") {
		t.Fatalf("409 的说明：%s", busy.Body.String())
	}
	expectError(t, "重启中删除", env.request(http.MethodDelete, "/api/cluster/nodes/"+id, nil, nil), http.StatusConflict, "cluster_node_busy")
	release()
	if !waitUntil(time.Minute, func() bool { return env.finishedVerb(fleet.VerbRestart) }) {
		t.Fatal("分发器一直没有跑完 restart")
	}
	polled := env.statusRequests()
	if !waitUntil(time.Minute, func() bool { return env.statusRequests() >= polled+5 }) {
		t.Fatal("状态查询停了")
	}
	if op := node.opState.Load(); op == nil || op.state != clusterOpRunning || len(env.logs("集群：已重启节点进程")) != 0 {
		t.Fatalf("节点进程的启动时刻没有前移时重启操作不应完成：%+v", op)
	}
	booted := time.Now()
	env.boot.Store(&booted)
	env.holdBoot.Store(false)
	if op := waitOpDone(t, node, clusterOpRestart); op.state != clusterOpDone || op.err != "" {
		t.Fatalf("重启应完成：%+v", op)
	}
	// 状态查询看到重启时先把操作记为完成（派生状态随即离开重启中），重启操作的协程随后写 L47、审计、放锁
	if !waitUntil(time.Minute, func() bool { return len(env.logs("集群：已重启节点进程")) > 0 }) ||
		!slices.Equal(env.logs("集群：已重启节点进程"), []string{clusterLogNodeRestarted("n1")}) {
		t.Fatalf("L47：%q", env.logs("集群：已重启节点进程"))
	}
	if !waitUntil(time.Minute, func() bool {
		if !node.op.TryLock() {
			return false
		}
		node.op.Unlock()
		return true
	}) {
		t.Fatal("重启结束之后操作锁应放开")
	}
	if lines := append(env.logs("集群：节点 n1 疑似失联"), env.logs("集群：节点 n1 失联")...); len(lines) != 0 {
		t.Fatalf("重启期间不应写疑似失联或失联：%q", lines)
	}
	if !slices.ContainsFunc(env.auditEntries(), func(entry fleet.Entry) bool {
		return entry.Action == "node.restart" && entry.Node == id && entry.Result == "ok" && entry.From == "127.0.0.1"
	}) {
		t.Fatalf("应审计 node.restart：%+v", env.auditEntries())
	}
	env.mu.Lock()
	opEvent := slices.ContainsFunc(env.events, func(event api.AdminEvent) bool { return event.Data == clusterEventData{NodeID: id, Kind: "op"} })
	env.mu.Unlock()
	if !opEvent {
		t.Fatal("应发 op 事件")
	}
	waitFleetState(t, env.f, id, cluster.NodeStateReady)

	writeProvisionFile(t, filepath.Join(env.ctlControl, "start-fail-once"), "", 0o644)
	if recorder := env.request(http.MethodPost, "/api/cluster/nodes/"+id+"/restart", nil, nil); recorder.Code != http.StatusAccepted {
		t.Fatalf("第二次重启：%d %s", recorder.Code, recorder.Body.String())
	}
	op := waitOpDone(t, node, clusterOpRestart)
	if op.state != clusterOpFailed || !strings.HasPrefix(op.err, "分发器命令 restart 失败（退出码 1）") || !strings.Contains(op.err, "启动失败") {
		t.Fatalf("start.sh 失败时重启应失败并带原因：%+v", op)
	}
	if lines := env.logs("集群：已重启节点进程"); len(lines) != 1 {
		t.Fatalf("失败的重启不写 L47：%q", lines)
	}
	if !slices.ContainsFunc(env.auditEntries(), func(entry fleet.Entry) bool {
		return entry.Action == "node.restart" && entry.Node == id && entry.Result == "error" && entry.Code == fleet.CategoryDispatcher
	}) {
		t.Fatalf("失败的重启应审计：%+v", env.auditEntries())
	}
}

// TestNodeOpErrorRedacted 重启与删除的分发器命令失败时，输出的最后一行进操作的原因之前经过打码（§0.9 第 6 项）：分发器的 stderr 带着
// 节点令牌、API Key 与管理令牌（各接在下划线后面：单独的 64 位十六进制的规则认不出，只有登记的节点秘密逐字替换得掉）时，操作失败、
// 原因写出退出码与这一行，秘密都换成 [已打码]；节点详情与审计里也没有。删除失败之后记录改回就绪
func TestNodeOpErrorRedacted(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	id := env.add(nil)
	env.waitReady(id)
	waitFleetState(t, env.f, id, cluster.NodeStateReady)
	node := lookupNode(t, env.f, id)
	if !waitUntil(time.Minute, func() bool {
		status := node.live.snapshot().Status
		return status != nil && status.Accounts != nil
	}) {
		t.Fatal("轮询协程一直没有查到账户数")
	}
	var secrets cluster.NodeSecrets
	if exists, err := cluster.ReadJSON(env.f.secretsPath(id), &secrets); err != nil || !exists {
		t.Fatalf("节点秘密：%v", err)
	}
	values := []string{secrets.NodeToken(), secrets.APIKey(), secrets.AdminToken()}
	for _, value := range values {
		if value == "" {
			t.Fatal("测试前提：节点的三个秘密都不应为空")
		}
	}
	line := "cluster-ctl：测试 token_" + values[0] + " key_" + values[1] + " admin_" + values[2]
	for _, test := range []struct {
		verb   fleet.Verb
		method string
		target string
		op     string
	}{
		{fleet.VerbRestart, http.MethodPost, "/api/cluster/nodes/" + id + "/restart", clusterOpRestart},
		{fleet.VerbStop, http.MethodDelete, "/api/cluster/nodes/" + id, clusterOpDelete},
	} {
		env.failVerb(test.verb, line)
		if recorder := env.request(test.method, test.target, nil, nil); recorder.Code != http.StatusAccepted {
			t.Fatalf("%s：%d %s", test.verb, recorder.Code, recorder.Body.String())
		}
		op := waitOpDone(t, node, test.op)
		prefix := "分发器命令 " + string(test.verb) + " 失败（退出码 1）：cluster-ctl：测试 token_" + cluster.RedactedMark
		if op.state != clusterOpFailed || !strings.HasPrefix(op.err, prefix) || strings.Count(op.err, cluster.RedactedMark) != 3 {
			t.Fatalf("%s 失败时原因应带打过码的输出：%+v", test.verb, op)
		}
		detail := env.request(http.MethodGet, "/api/cluster/nodes/"+id, nil, nil).Body.String()
		audit, _ := json.Marshal(env.auditEntries())
		for _, value := range values {
			for _, text := range []string{op.err, detail, string(audit)} {
				if strings.Contains(text, value) {
					t.Fatalf("%s：操作的原因、节点详情与审计里不应有节点的秘密：%q", test.verb, cluster.CutChars(text, 300))
				}
			}
		}
	}
	if record, _ := env.controller.nodeRecord(id); record.State != cluster.NodeRecordReady {
		t.Fatalf("删除失败之后记录应改回就绪：%+v", record)
	}
}

// newNoPollerEnv 装一台停在 read-admin-token 的节点（分发器输出 31 位十六进制：令牌格式不对）：root 装机脚本跑完了、节点进程起来了，但
// 本次运行里装机没有走到 connect，还没有轮询协程、没有查询过状态
func newNoPollerEnv(t *testing.T) (*provisionEnv, string, *fleetNode) {
	t.Helper()
	env := newProvisionEnv(t, provisionEnvOptions{})
	output := strings.Repeat("a", 31)
	env.adminTokenOutput.Store(&output)
	id := env.add(nil)
	env.waitFailed(id, fleet.StepReadAdminToken, fleet.CategoryDispatcher)
	node := lookupNode(t, env.f, id)
	if env.polling(node) || env.statusRequests() != 0 {
		t.Fatalf("测试前提：还没有轮询协程、没有查询过状态（%d 次）", env.statusRequests())
	}
	return env, id, node
}

// polling 判断节点有在跑的轮询协程
func (env *provisionEnv) polling(node *fleetNode) bool {
	env.f.mu.Lock()
	defer env.f.mu.Unlock()
	return node.poller != nil
}

// TestNoPollerBeforeConnect 本次运行里装机停在 connect 之前的节点还没有轮询协程（主控重启之后才有）：重启时补上轮询协程，看到节点进程
// 的启动时刻前移之后完成（L47、审计 node.restart ok），不会空等 10 分钟、占着操作锁；删除（要 wipe）时还没有查到账户数，409
// cluster_node_accounts_unknown（说明为等节点回答了状态再删）并补上轮询协程，查到账户数（0）之后再删照常完成（stop、disable、wipe、
// revoke-self）
func TestNoPollerBeforeConnect(t *testing.T) {
	t.Run("restart", func(t *testing.T) {
		env, id, node := newNoPollerEnv(t)
		if recorder := env.request(http.MethodPost, "/api/cluster/nodes/"+id+"/restart", nil, nil); recorder.Code != http.StatusAccepted {
			t.Fatalf("重启：%d %s", recorder.Code, recorder.Body.String())
		}
		if op := waitOpDone(t, node, clusterOpRestart); op.state != clusterOpDone || op.err != "" {
			t.Fatalf("重启应完成：%+v", op)
		}
		if !waitUntil(time.Minute, func() bool { return len(env.logs("集群：已重启节点进程")) == 1 }) || !env.polling(node) ||
			env.statusRequests() == 0 {
			t.Fatalf("重启应补上轮询协程并写 L47：%q，状态查询 %d 次", env.logs("集群：已重启节点进程"), env.statusRequests())
		}
		if !waitUntil(time.Minute, func() bool {
			return slices.ContainsFunc(env.auditEntries(), func(entry fleet.Entry) bool {
				return entry.Action == "node.restart" && entry.Node == id && entry.Result == "ok"
			})
		}) {
			t.Fatalf("应审计 node.restart：%+v", env.auditEntries())
		}
	})
	t.Run("delete", func(t *testing.T) {
		env, id, node := newNoPollerEnv(t)
		before := env.verbCount()
		assertClusterAdminError(t, env.request(http.MethodDelete, "/api/cluster/nodes/"+id, nil, nil), http.StatusConflict,
			"cluster_node_accounts_unknown", errClusterNodeAccountsUnknown.message)
		if !env.polling(node) || len(env.verbsAfter(before)) != 0 {
			t.Fatalf("查不到账户数时应补上轮询协程、不在节点上执行命令：%q", env.verbsAfter(before))
		}
		if !waitUntil(time.Minute, func() bool {
			status := node.live.snapshot().Status
			return status != nil && status.Accounts != nil
		}) {
			t.Fatal("轮询协程一直没有查到账户数")
		}
		if recorder := env.request(http.MethodDelete, "/api/cluster/nodes/"+id, nil, nil); recorder.Code != http.StatusAccepted {
			t.Fatalf("查到账户数之后删除：%d %s", recorder.Code, recorder.Body.String())
		}
		if op := waitOpDone(t, node, clusterOpDelete); op.state != clusterOpDone {
			t.Fatalf("删除应完成：%+v", op)
		}
		want := []string{"stop", "disable", "wipe", "revoke-self " + env.controller.controllerID()}
		if got := slices.DeleteFunc(env.verbsAfter(before), func(verb string) bool { return verb == string(fleet.VerbStatus) }); !slices.Equal(got, want) {
			t.Fatalf("分发器收到的命令 = %q，期望 %q", got, want)
		}
	})
}

// TestRestartInterruptedByDisable 重启进行中关闭主控模式（D28）：分发器还在执行 restart 时、restart 跑完而还在等节点进程的启动时刻前移
// 时，重启操作都记为失败、原因为“重启被中断”，审计 node.restart error interrupted，不写 L47，节点管理的协程全部退出
func TestRestartInterruptedByDisable(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		name := "verb"
		if waiting {
			name = "waiting"
		}
		t.Run(name, func(t *testing.T) {
			env := newProvisionEnv(t, provisionEnvOptions{})
			id := env.add(nil)
			env.waitReady(id)
			waitFleetState(t, env.f, id, cluster.NodeStateReady)
			node := lookupNode(t, env.f, id)
			env.holdBoot.Store(true)
			release := func() {}
			if !waiting {
				release = env.blockVerb(fleet.VerbRestart)
			}
			before := env.verbCount()
			if recorder := env.request(http.MethodPost, "/api/cluster/nodes/"+id+"/restart", nil, nil); recorder.Code != http.StatusAccepted {
				t.Fatalf("重启：%d %s", recorder.Code, recorder.Body.String())
			}
			if !waitUntil(time.Minute, func() bool {
				if waiting {
					return env.finishedVerb(fleet.VerbRestart)
				}
				return slices.Contains(env.verbList()[before:], string(fleet.VerbRestart))
			}) {
				t.Fatal("分发器一直没有收到或跑完 restart")
			}
			if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
				t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
			}
			if running := env.f.running.Load(); running != 0 {
				t.Fatalf("关闭之后节点管理的协程应全部退出：%d", running)
			}
			if op := node.opState.Load(); op == nil || op.name != clusterOpRestart || op.state != clusterOpFailed ||
				op.err != clusterRestartInterruptedText {
				t.Fatalf("被中断的重启：%+v", op)
			}
			if !slices.ContainsFunc(env.auditEntries(), func(entry fleet.Entry) bool {
				return entry.Action == "node.restart" && entry.Result == "error" && entry.Code == fleet.CategoryInterrupted
			}) || len(env.logs("集群：已重启节点进程")) != 0 {
				t.Fatalf("应审计 node.restart error interrupted、不写 L47：%+v", env.auditEntries())
			}
			release()
			if !waitUntil(time.Minute, func() bool { return env.finishedVerb(fleet.VerbRestart) }) {
				t.Fatal("放行之后分发器一直没有跑完 restart")
			}
		})
	}
}

// TestDeleteInterruptedByDisable 删除在节点上清理时关闭主控模式（D28）：删除操作记为失败、原因为“删除被中断”，审计 node.delete error
// interrupted，记录改回就绪，不写 L45
func TestDeleteInterruptedByDisable(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	id := env.add(nil)
	env.waitReady(id)
	waitFleetState(t, env.f, id, cluster.NodeStateReady)
	node := lookupNode(t, env.f, id)
	if !waitUntil(time.Minute, func() bool {
		status := node.live.snapshot().Status
		return status != nil && status.Accounts != nil
	}) {
		t.Fatal("轮询协程一直没有查到账户数")
	}
	release := env.blockVerb(fleet.VerbRevokeSelf)
	if recorder := env.request(http.MethodDelete, "/api/cluster/nodes/"+id, nil, nil); recorder.Code != http.StatusAccepted {
		t.Fatalf("删除：%d %s", recorder.Code, recorder.Body.String())
	}
	if !waitUntil(time.Minute, func() bool { return slices.Contains(env.verbList(), string(fleet.VerbRevokeSelf)) }) {
		t.Fatal("分发器一直没有收到 revoke-self")
	}
	if recorder := putClusterSettings(t, env.handler, `{"mode":"off"}`); recorder.Code != http.StatusOK {
		t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
	}
	if op := node.opState.Load(); op == nil || op.name != clusterOpDelete || op.state != clusterOpFailed || op.err != clusterDeleteInterruptedText {
		t.Fatalf("被中断的删除：%+v", op)
	}
	if !slices.ContainsFunc(env.auditEntries(), func(entry fleet.Entry) bool {
		return entry.Action == "node.delete" && entry.Result == "error" && entry.Code == fleet.CategoryInterrupted
	}) || len(env.logs("集群：已删除节点")) != 0 {
		t.Fatalf("应审计 node.delete error interrupted、不写 L45：%+v", env.auditEntries())
	}
	records, err := fleetTestState(t, env.dir).NodeRecords()
	if err != nil || records[id].State != cluster.NodeRecordReady {
		t.Fatalf("记录应改回就绪：%v %+v", err, records[id])
	}
	release()
	if !waitUntil(time.Minute, func() bool { return env.finishedVerb(fleet.VerbRevokeSelf) }) {
		t.Fatal("放行之后分发器一直没有跑完 revoke-self")
	}
}
