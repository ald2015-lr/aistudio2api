package app

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
)

// readAdminTokenVerbs 返回分发器收到的 read-admin-token 次数
func (env *provisionEnv) readAdminTokenVerbs() int {
	count := 0
	for _, verb := range env.verbList() {
		if verb == string(fleet.VerbReadAdminToken) {
			count++
		}
	}
	return count
}

// TestSyncNodeAuthRefresh 节点的管理令牌被拒时重新读一次（规格测试 7.11，D53）：装好的节点换了管理令牌（假节点只认新的），手动同步时
// /api/config 回 401 → 经分发器 read-admin-token 一次（校验通过）→ 存进节点秘密 → 再试一次成功；之后再同步不再重新读。重新读到的令牌
// 格式不对时不存、同步失败，存着的令牌不变：31、33 位是奇数长度，偶数长度的检查就拦下了（不管正则）；30 位（太短）、130 位（太长）、
// 32 位的 g（不是十六进制）与 2 位都是偶数长度，只有正则（32 到 128 位十六进制）拦得下。重新读到的还是旧令牌时只读一次，结果写明仍被拒绝
func TestSyncNodeAuthRefresh(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	id := env.add(nil)
	env.waitReady(id)
	node := lookupNode(t, env.f, id)
	if !waitUntil(10*time.Second, func() bool {
		last := node.syncNodeDTO()
		return last != nil && last.Reason == clusterSyncReasonReconnect
	}) {
		t.Fatalf("轮询协程连上之后应同步过一次：%+v", node.syncNodeDTO())
	}
	sync := func() api.ClusterSyncNode {
		t.Helper()
		result, err := env.f.syncManual(context.Background(), api.ClusterRequestMeta{From: "127.0.0.1"})
		if err != nil || len(result.Nodes) != 1 {
			t.Fatalf("手动同步：%+v %v", result, err)
		}
		return result.Nodes[0]
	}

	rotated := randomHexForTest(t, 32)
	env.acceptedAdmin.Store(&rotated)
	env.adminTokenOutput.Store(&rotated)
	before := env.readAdminTokenVerbs()
	if result := sync(); !result.OK {
		t.Fatalf("重新读管理令牌之后应同步成功：%+v", result)
	}
	if got := env.readAdminTokenVerbs(); got != before+1 {
		t.Fatalf("应只重新读一次管理令牌：%d → %d", before, got)
	}
	var secrets cluster.NodeSecrets
	if exists, err := cluster.ReadJSON(env.f.secretsPath(id), &secrets); err != nil || !exists || secrets.AdminToken() != rotated {
		t.Fatalf("新的管理令牌应存进节点秘密（%v）", err)
	}
	if result := sync(); !result.OK || env.readAdminTokenVerbs() != before+1 {
		t.Fatalf("令牌对了之后再同步不应再读：%+v，%d 次", result, env.readAdminTokenVerbs())
	}

	for _, malformed := range []string{
		strings.Repeat("a", 31), strings.Repeat("a", 33), // 奇数长度
		strings.Repeat("a", 30), strings.Repeat("a", 130), strings.Repeat("g", 32), "aa", // 偶数长度，只有正则拦得下
	} {
		env.acceptedAdmin.Store(&malformed)
		env.adminTokenOutput.Store(&malformed)
		if result := sync(); result.OK || result.Error != "节点的管理令牌不符，重新读取失败：节点的管理令牌格式不对" {
			t.Fatalf("重新读到的令牌格式不对（D53，%d 位的 %c）：%+v", len(malformed), malformed[0], result)
		}
		if exists, err := cluster.ReadJSON(env.f.secretsPath(id), &secrets); err != nil || !exists || secrets.AdminToken() != rotated ||
			node.secrets.Load().AdminToken() != rotated {
			t.Fatalf("格式不对的管理令牌（%d 位的 %c）不应存进节点秘密（%v）", len(malformed), malformed[0], err)
		}
	}

	again := randomHexForTest(t, 32)
	env.acceptedAdmin.Store(&again)
	env.adminTokenOutput.Store(&rotated)
	before = env.readAdminTokenVerbs()
	result := sync()
	if result.OK || result.Error != "节点的管理令牌不符（已重新读取，仍被拒绝）" || env.readAdminTokenVerbs() != before+1 {
		t.Fatalf("重新读到的令牌仍被拒绝：%+v，读了 %d 次", result, env.readAdminTokenVerbs()-before)
	}
	for _, token := range []string{rotated, again} {
		if strings.Contains(result.Error, token) || strings.Contains(strings.Join(env.logs("集群"), "\n"), token) {
			t.Fatal("管理令牌不应进结果与日志")
		}
	}
}

// TestConnectSyncRegistersRefreshedToken 装机的 connect 一步里的同步重新读到的管理令牌先登记进这次装机的打码器（§0.9 第 6 条）：connect
// 之前节点换了管理令牌（40 位十六进制：不是单独的 64 位，兜底规则认不出），同步 401 → 重新读一次、存进节点秘密、再试成功；之后的
// proxy-check、env-parity 两步里这次装机的打码器打得掉新令牌
func TestConnectSyncRegistersRefreshedToken(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	rotated := randomHexForTest(t, 20)
	var mu sync.Mutex
	redacted := map[string]string{}
	env.setHook(func(_ context.Context, run *provisionRun, step string) {
		mu.Lock()
		defer mu.Unlock()
		switch step {
		case fleet.StepConnect:
			env.acceptedAdmin.Store(&rotated)
			env.adminTokenOutput.Store(&rotated)
		case fleet.StepProxyCheck, fleet.StepEnvParity:
			redacted[step] = run.redactor.RedactString("x " + rotated + " y")
		}
	})
	before := env.readAdminTokenVerbs()
	id := env.add(nil)
	env.waitReady(id)
	node := lookupNode(t, env.f, id)
	if got := env.readAdminTokenVerbs() - before; got != 2 || node.secrets.Load().AdminToken() != rotated {
		t.Fatalf("connect 的同步应重新读一次管理令牌并存下：read-admin-token %d 次", got)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, step := range []string{fleet.StepProxyCheck, fleet.StepEnvParity} {
		if text, ok := redacted[step]; !ok || strings.Contains(text, rotated) {
			t.Fatalf("%s 一步的打码器应认得重新读到的管理令牌：%q", step, text)
		}
	}
}

// TestBusyWhileSyncRefreshesToken 设置同步重新读管理令牌时拿着节点的操作锁：这期间重启与删除回 409 cluster_node_busy，说明写“正在同步
// 设置”（不是上一次已经结束的装机）；节点行的操作不变，重新读完之后同步成功
func TestBusyWhileSyncRefreshesToken(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{})
	id := env.add(nil)
	env.waitReady(id)
	node := lookupNode(t, env.f, id)
	if !waitUntil(10*time.Second, func() bool {
		last := node.syncNodeDTO()
		return last != nil && last.Reason == clusterSyncReasonReconnect
	}) {
		t.Fatalf("轮询协程连上之后应同步过一次：%+v", node.syncNodeDTO())
	}
	record, _ := env.f.controller.nodeRecord(id)
	rotated := randomHexForTest(t, 32)
	env.acceptedAdmin.Store(&rotated)
	env.adminTokenOutput.Store(&rotated)
	release := env.blockVerb(fleet.VerbReadAdminToken)
	before := env.readAdminTokenVerbs()
	done := make(chan api.ClusterSyncResult, 1)
	go func() {
		result, _ := env.f.syncManual(context.Background(), api.ClusterRequestMeta{From: "127.0.0.1"})
		done <- result
	}()
	if !waitUntil(10*time.Second, func() bool { return env.readAdminTokenVerbs() > before }) {
		t.Fatal("同步应开始重新读管理令牌")
	}
	want := "集群：节点 " + record.Name + " 正在同步设置，稍后再试"
	for _, request := range []struct{ name, method, target string }{
		{"重启", http.MethodPost, "/api/cluster/nodes/" + id + "/restart"},
		{"删除", http.MethodDelete, "/api/cluster/nodes/" + id},
	} {
		recorder := env.request(request.method, request.target, nil, nil)
		assertClusterAdminError(t, recorder, http.StatusConflict, "cluster_node_busy", want)
	}
	if op := node.opState.Load(); op == nil || op.name != clusterOpProvision || op.state != clusterOpDone {
		t.Fatalf("节点行的操作应仍是上一次的装机：%+v", op)
	}
	release()
	result := <-done
	if len(result.Nodes) != 1 || !result.Nodes[0].OK || node.tokenRefresh.Load() != nil {
		t.Fatalf("重新读完之后同步成功、不再占着：%+v", result.Nodes)
	}
}
