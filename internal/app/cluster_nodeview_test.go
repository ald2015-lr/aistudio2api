package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
)

// 查看节点里主控应用的部分（cluster_nodes_api.go 的 nodeViewTarget、scheduleTokenRefresh、auditNodeView，规格测试 8.9、8.10）：哪些
// 节点能转发、经管理监听的处理器转发到假节点与审计日志。转发与改写本身见 api/cluster_nodeview_test.go；经真的 SSH 连接、管理令牌被拒时
// 重新读一次的见 cluster_nodeview_linux_test.go

// viewDeadConn 为断开了的连接（控制连接与连接池都没有了，正在重连）
type viewDeadConn struct{ syncFakeConn }

func (viewDeadConn) Health() fleet.ConnHealth { return fleet.ConnHealth{} }

// viewPoolConn 为控制连接断开了（正在重连）、连接池还在的连接
type viewPoolConn struct{ syncFakeConn }

func (viewPoolConn) Health() fleet.ConnHealth { return fleet.ConnHealth{PoolSize: 2} }

// expectViewRefused 断言查看节点 id 被拒绝为 status、code 与 message
func expectViewRefused(t *testing.T, name string, f *clusterFleet, id string, status int, code, message string) {
	t.Helper()
	target, err := f.nodeViewTarget(id)
	var refused *adminOperationError
	if !errors.As(err, &refused) || refused.status != status || refused.code != code || refused.message != message {
		t.Fatalf("%s：%v，期望 %d %s %s", name, err, status, code, message)
	}
	if target.AdminToken != "" || target.Transport != nil {
		t.Fatalf("%s：拒绝时不应带目标", name)
	}
}

// TestNodeViewTargetStates 哪些节点能查看（规格测试 8.9，D29）：就绪的节点给出目标（127.0.0.1:<节点端口>、轮询协程连着的连接、管理令牌）；
// 装机失败的只有做完了 connect 一步的能看；装机中、删除中、连不上、连接都断了、还没有管理令牌的 503 cluster_node_unreachable 并写明
// 原因；没有这个节点 404。最近的状态核对不了节点 ID 时（节点端口上回答的不是这台节点、节点拒绝了状态查询、还没有收到状态）同样 503：
// 管理令牌不能发过去。只有控制连接断开、连接池还在时照常能看；90 秒没有回答过状态查询时 503（网络断了时连接池还显示有连接），重启操作
// 在跑时同样，之后回答了一次就能看
func TestNodeViewTargetStates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newClusterSyncEnv(t, syncTestControllerConfig(), 2, func(nodes []*syncFakeNode) { nodes[1].unreachable = true })
		f, fake, node := env.fleet, env.nodes[0], env.fleetNode(0)
		unreachable := func(name, id, message string) {
			t.Helper()
			expectViewRefused(t, name, f, id, http.StatusServiceUnavailable, "cluster_node_unreachable", message)
		}
		reachable := func(name string) {
			t.Helper()
			target, err := f.nodeViewTarget(fake.id)
			if err != nil || target.Name != "n1" || target.BaseURL.String() != "http://127.0.0.1:2048" ||
				target.AdminToken != fake.secrets.AdminToken() || target.Transport != http.RoundTripper(syncFakeConn{node: fake}) ||
				target.OnAuthFailure == nil {
				t.Fatalf("%s：%v，%s %v", name, err, target.Name, target.BaseURL)
			}
		}
		setState := func(state string) {
			t.Helper()
			if err := env.controller.updateNodeRecord(fake.id, func(record *cluster.NodeRecord) bool {
				record.State = state
				return true
			}); err != nil {
				t.Fatal(err)
			}
		}
		reachable("就绪")
		expectViewRefused(t, "没有这个节点", f, "n-ffffffff", http.StatusNotFound, "cluster_node_unknown", "集群：没有这个节点")
		unreachable("连不上", env.nodes[1].id, "集群：节点 n2 现在连不上")

		setState(cluster.NodeRecordProvisioning)
		unreachable("装机中", fake.id, "集群：节点 n1 现在连不上：正在装机")
		setState(cluster.NodeRecordDeleting)
		unreachable("删除中", fake.id, "集群：节点 n1 现在连不上：正在删除")
		setState(cluster.NodeRecordProvisionFailed)
		unreachable("装机失败、没有进度", fake.id, "集群：节点 n1 现在连不上：装机没有完成，还没有连上过节点")
		progress := fleet.NewProgress()
		for index := range progress.Steps {
			progress.Steps[index].State = fleet.StepDone
		}
		connect := provisionStepIndex(fleet.StepConnect)
		progress.Steps[connect].State = fleet.StepFailed
		writeTestProgress(t, f.provisionPath(fake.id), progress)
		unreachable("装机停在 connect", fake.id, "集群：节点 n1 现在连不上：装机没有完成，还没有连上过节点")
		progress.Steps[connect].State, progress.Steps[connect+1].State = fleet.StepDone, fleet.StepFailed
		writeTestProgress(t, f.provisionPath(fake.id), progress)
		reachable("connect 之后的一步失败")
		setState(cluster.NodeRecordReady)

		secrets := node.secrets.Load()
		noAdmin := cluster.NewNodeSecrets(secrets.NodeToken(), secrets.APIKey(), "")
		node.secrets.Store(&noAdmin)
		unreachable("没有管理令牌", fake.id, "集群：节点 n1 现在连不上：还没有读到节点的管理令牌（装机没有完成）")
		node.secrets.Store(secrets)
		live := node.transport.Load()
		node.transport.Store(&clusterTransport{conn: viewDeadConn{syncFakeConn{node: fake}}})
		unreachable("连接都断了", fake.id, "集群：节点 n1 现在连不上")
		pooled := viewPoolConn{syncFakeConn{node: fake}}
		node.transport.Store(&clusterTransport{conn: pooled})
		if target, err := f.nodeViewTarget(fake.id); err != nil || target.Transport != http.RoundTripper(pooled) {
			t.Fatalf("只有控制连接断开、连接池还在时应能看：%v", err)
		}

		for _, restarting := range []bool{false, true} {
			name := map[bool]string{false: "失联", true: "重启中一直没有回应"}[restarting]
			node.transport.Store(live)
			fake.set(func(node *syncFakeNode) { node.failStatus = false })
			step(clusterPollInterval)
			reachable(name + "之前")
			fake.set(func(node *syncFakeNode) { node.failStatus = true })
			node.transport.Store(&clusterTransport{conn: pooled})
			var op *clusterNodeOp
			if restarting {
				op = node.beginRestart(time.Now())
			}
			step(cluster.LostAfter - time.Second)
			if _, err := f.nodeViewTarget(fake.id); err != nil {
				t.Fatalf("%s：不到 90 秒时应能看：%v", name, err)
			}
			step(time.Second)
			unreachable(name, fake.id, "集群：节点 n1 现在连不上：已 90 秒没有回应")
			step(35 * time.Second)
			unreachable(name, fake.id, "集群：节点 n1 现在连不上：已 125 秒没有回应")
			node.finishOp(op, clusterOpFailed, "测试")
			synctest.Wait()
		}
		node.transport.Store(live)
		fake.set(func(node *syncFakeNode) { node.failStatus = false })
		step(clusterPollInterval)
		reachable("恢复")

		fake.set(func(node *syncFakeNode) { node.reportID = "n-impostor" })
		step(clusterPollInterval)
		unreachable("节点 ID 不同", fake.id, "集群：节点 n1 现在连不上：节点报的节点 ID 与登记的不同")
		fake.set(func(node *syncFakeNode) { node.reportID = "" })
		step(clusterPollInterval)
		reachable("节点 ID 相符的状态回来之后")
		fake.set(func(node *syncFakeNode) {
			node.refuseStatus = `{"error":{"code":"proto_mismatch","message":"集群：协议主版本不同（本机 2.0）"}}`
		})
		step(clusterPollInterval)
		unreachable("拒绝了状态查询", fake.id, "集群：节点 n1 现在连不上："+clusterProtoRefusedText+"（节点 ID 没有核对）")
		fake.set(func(node *syncFakeNode) { node.refuseStatus, node.failStatus = "", true })
		node.signalReauthorized()
		synctest.Wait()
		unreachable("还没有状态", fake.id, "集群：节点 n1 现在连不上：还没有收到节点的状态（节点 ID 没有核对）")
		fake.set(func(node *syncFakeNode) { node.failStatus = false })
		step(clusterPollInterval)
		reachable("状态回来之后")
		if !env.fleet.stopPolling(node) {
			t.Fatal("轮询协程应在跑")
		}
		unreachable("没有轮询协程", fake.id, "集群：节点 n1 现在连不上")
	})
}

// TestNodeViewLostSignal 目标的 Lost：节点失联（90 秒没有回答过状态查询）时关闭，进行中的转发随之中断；没有到 90 秒、恢复之后还没有连续
// 成功两次（派生状态仍是失联）时都不关。恢复之后的目标用新的 Lost，再失联时同样关闭
func TestNodeViewLostSignal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, nil)
		fake, node := env.nodes[0], env.fleetNode(0)
		target := func() <-chan struct{} {
			t.Helper()
			target, err := env.fleet.nodeViewTarget(node.id)
			if err != nil || target.Lost == nil {
				t.Fatalf("应能查看：%v", err)
			}
			return target.Lost
		}
		closed := func(lost <-chan struct{}) bool {
			select {
			case <-lost:
				return true
			default:
				return false
			}
		}
		var previous <-chan struct{}
		for round := range 2 {
			lost, another := target(), target()
			if closed(lost) || closed(another) || lost == previous {
				t.Fatalf("第 %d 次：能看的节点的 Lost 不应已经关闭", round+1)
			}
			fake.set(func(node *syncFakeNode) { node.failStatus = true })
			step(cluster.LostAfter - time.Second)
			if closed(lost) {
				t.Fatalf("第 %d 次：不到 90 秒不应关闭", round+1)
			}
			step(clusterPollInterval + time.Second)
			if state := node.live.snapshot().State; state != cluster.NodeStateLost || !closed(lost) || !closed(another) {
				t.Fatalf("第 %d 次：失联时应关闭：%s %v %v", round+1, state, closed(lost), closed(another))
			}
			fake.set(func(node *syncFakeNode) { node.failStatus = false })
			step(clusterPollInterval)
			after := target()
			node.wake()
			synctest.Wait()
			if state := node.live.snapshot().State; state != cluster.NodeStateLost || closed(after) {
				t.Fatalf("第 %d 次：只成功了一次（派生状态仍是失联）时能看、不应关闭：%s", round+1, state)
			}
			step(2 * clusterPollInterval)
			if state := node.live.snapshot().State; state != cluster.NodeStateReady || closed(after) {
				t.Fatalf("第 %d 次：恢复之后：%s", round+1, state)
			}
			previous = lost
		}
	})
}

// viewNode 经管理监听的处理器发一次查看节点 id 的请求（带主控的管理令牌，来自 127.0.0.1）
func viewNode(env *controllerTestEnv, id, method, target, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	request.RemoteAddr = "127.0.0.1:40000"
	request.Header.Set("X-Admin-Token", clusterOffToken)
	request.Header.Set(api.ClusterNodeHeader, id)
	recorder := httptest.NewRecorder()
	env.handler.ServeHTTP(recorder, request)
	return recorder
}

// TestNodeViewThroughController 主控的完整处理链（真的管理器与处理器，假节点）：GET /api/config 是节点自己的设置（密钥只留后 4 位，回答
// 里没有节点的 API Key 与管理令牌），改设置 409、节点的设置不变；POST 转发到节点；GET 之外的每次一行审计 nodeview.<方法>（来源、节点、
// 路由模式、状态码、失败时的错误码），请求带来的节点 ID 写法不对时不写进审计、不认识的方法（可以任意长）写成 OTHER，GET 不写；管理页的安全响应头照旧，只有 CSP 换掉；资料库由
// 主控自己处理；热关闭主控模式之后这个请求头不再起作用，不带它时的回答相同
func TestNodeViewThroughController(t *testing.T) {
	var forwarded []string
	env, nodes := newSyncControllerEnv(t, []string{"n1"}, nil, func(nodes []*syncFakeNode) {
		nodes[0].other = func(request *http.Request, body []byte) (int, string) {
			forwarded = append(forwarded, request.Method+" "+request.URL.RequestURI()+" "+string(body))
			if request.URL.Path == "/api/control/start" {
				return http.StatusConflict, `{"error":{"code":"cluster_unclaimed","message":"集群：节点还没有被主控认领"}}`
			}
			return http.StatusOK, `{"ok":true}`
		}
	})
	node := nodes[0]
	if !waitUntil(10*time.Second, func() bool {
		_, err := env.controller.fleet.nodeViewTarget(node.id)
		return err == nil
	}) {
		t.Fatal("节点应能查看")
	}

	recorder := viewNode(env, node.id, http.MethodGet, "/api/config", "")
	var view api.RuntimeConfig
	if err := json.Unmarshal(recorder.Body.Bytes(), &view); err != nil || recorder.Code != http.StatusOK {
		t.Fatalf("查看节点的设置：%d %s", recorder.Code, recorder.Body.String())
	}
	key := node.secrets.APIKey()
	if view.APIKey != "****"+key[len(key)-4:] || view.ActiveAPIKey != view.APIKey || view.ListenAddr != "127.0.0.1:2048" {
		t.Fatalf("应为节点自己的设置并打码：%s %s %s", view.APIKey, view.ActiveAPIKey, view.ListenAddr)
	}
	for _, secret := range []string{key, node.secrets.AdminToken(), node.secrets.NodeToken(), clusterOffAPIKey} {
		if strings.Contains(recorder.Body.String(), secret) {
			t.Fatal("回答里不应有密钥与令牌")
		}
	}
	for name, want := range map[string]string{"X-Frame-Options": "DENY", "Referrer-Policy": "no-referrer", "Cache-Control": "no-store",
		"X-Content-Type-Options": "nosniff", "Content-Security-Policy": "sandbox; default-src 'none'"} {
		if values := recorder.Header().Values(name); len(values) != 1 || values[0] != want {
			t.Fatalf("%s = %q，期望 %q", name, values, want)
		}
	}
	if audits := nodeViewAudits(t, env.dir); len(audits) != 0 {
		t.Fatalf("GET 不写审计：%+v", audits)
	}

	_, puts := node.counts()
	expectError(t, "改设置", viewNode(env, node.id, http.MethodPut, "/api/config", `{"proxy":""}`), http.StatusConflict, "cluster_node_view_readonly")
	if _, after := node.counts(); after != puts {
		t.Fatal("改设置不应转发")
	}
	if recorder := viewNode(env, node.id, http.MethodPost, "/api/studio-keys/acc-1/reveal?x=1", `{"a":1}`); recorder.Code != http.StatusOK ||
		strings.TrimSpace(recorder.Body.String()) != `{"ok":true}` {
		t.Fatalf("转发：%d %s", recorder.Code, recorder.Body.String())
	}
	expectError(t, "没有认领的节点启动服务", viewNode(env, node.id, http.MethodPost, "/api/control/start", ""), http.StatusConflict, "cluster_unclaimed")
	expectError(t, "没有这个节点", viewNode(env, `n1" x`, http.MethodPost, "/api/control/stop", ""), http.StatusNotFound, "cluster_node_unknown")
	expectError(t, "不认识的方法", viewNode(env, node.id, strings.Repeat("X", 100000), "/api/control/stop", ""), http.StatusNotFound,
		"cluster_node_view_unsupported")
	if want := []string{`POST /api/studio-keys/acc-1/reveal?x=1 {"a":1}`, "POST /api/control/start "}; !slices.Equal(forwarded, want) {
		t.Fatalf("节点收到的请求：%q，期望 %q", forwarded, want)
	}
	want := []fleet.Entry{
		{From: "127.0.0.1", Action: "nodeview.PUT", Node: node.id, Result: "error", Code: "cluster_node_view_readonly", Route: "PUT /api/config", Status: 409},
		{From: "127.0.0.1", Action: "nodeview.POST", Node: node.id, Result: "ok", Route: "POST /api/studio-keys/{id}/reveal", Status: 200},
		{From: "127.0.0.1", Action: "nodeview.POST", Node: node.id, Result: "error", Route: "POST /api/control/start", Status: 409},
		{From: "127.0.0.1", Action: "nodeview.POST", Result: "error", Code: "cluster_node_unknown", Route: "POST /api/control/stop", Status: 404},
		{From: "127.0.0.1", Action: "nodeview.OTHER", Node: node.id, Result: "error", Code: "cluster_node_view_unsupported", Status: 404},
	}
	if audits := nodeViewAudits(t, env.dir); !slices.Equal(audits, want) {
		t.Fatalf("审计：\n%+v\n期望\n%+v", audits, want)
	}

	plain := env.do(http.MethodGet, "/api/vault", "")
	if recorder := viewNode(env, node.id, http.MethodGet, "/api/vault", ""); recorder.Code != plain.Code ||
		recorder.Body.String() != plain.Body.String() || plain.Code != http.StatusOK {
		t.Fatalf("资料库由主控自己处理：%d，不带节点 %d", recorder.Code, plain.Code)
	}
	if recorder := env.do(http.MethodPut, "/api/cluster/settings", `{"mode":"off"}`); recorder.Code != http.StatusOK {
		t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
	}
	plain = env.do(http.MethodGet, "/api/config", "")
	if recorder := viewNode(env, node.id, http.MethodGet, "/api/config", ""); recorder.Code != http.StatusOK ||
		recorder.Body.String() != plain.Body.String() || recorder.Header().Get("Content-Security-Policy") != plain.Header().Get("Content-Security-Policy") {
		t.Fatalf("关闭之后应为本机的设置：%d %s", recorder.Code, recorder.Body.String())
	}
}

// nodeViewAudits 返回审计日志里查看节点的各行（时刻置零，便于比较）
func nodeViewAudits(t *testing.T, dir string) []fleet.Entry {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(dir, fleet.AuditFile)); os.IsNotExist(err) {
		return nil
	}
	var entries []fleet.Entry
	for _, entry := range readAuditForTest(t, dir) {
		if strings.HasPrefix(entry.Action, "nodeview.") {
			entry.At = time.Time{}
			entries = append(entries, entry)
		}
	}
	return entries
}

// viewHoldConn 为拦住导出 Studio Key 的连接：到了时关闭 arrived，等 release 关闭之后回 200；别的请求（设置同步）照常
type viewHoldConn struct {
	syncFakeConn
	arrived, release chan struct{}
}

func (conn viewHoldConn) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Path != "/api/studio-keys/export" {
		return conn.syncFakeConn.RoundTrip(request)
	}
	close(conn.arrived)
	<-conn.release
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: request,
		Body: io.NopCloser(strings.NewReader(`{"keys":["k"]}`))}, nil
}

// TestNodeViewAuditAfterModeOff 转发的请求进行到一半时关闭主控模式：节点已经收到请求，审计照样有这一行（节点管理停下之后 fleet() 已经
// 要不到）
func TestNodeViewAuditAfterModeOff(t *testing.T) {
	env, nodes := newSyncControllerEnv(t, []string{"n1"}, nil, nil)
	node := nodes[0]
	f := env.controller.fleet
	if !waitUntil(10*time.Second, func() bool {
		_, err := f.nodeViewTarget(node.id)
		return err == nil
	}) {
		t.Fatal("节点应能查看")
	}
	conn := viewHoldConn{syncFakeConn: syncFakeConn{node: node}, arrived: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(conn.release) })
	defer release()
	lookupNode(t, f, node.id).transport.Store(&clusterTransport{conn: conn})
	answers := make(chan *httptest.ResponseRecorder, 1)
	go func() { answers <- viewNode(env, node.id, http.MethodPost, "/api/studio-keys/export", "{}") }()
	<-conn.arrived
	if recorder := env.do(http.MethodPut, "/api/cluster/settings", `{"mode":"off"}`); recorder.Code != http.StatusOK {
		t.Fatalf("关闭主控模式：%d %s", recorder.Code, recorder.Body.String())
	}
	if audits := nodeViewAudits(t, env.dir); len(audits) != 0 {
		t.Fatalf("请求还没有结束：%+v", audits)
	}
	release()
	if recorder := <-answers; recorder.Code != http.StatusOK {
		t.Fatalf("转发的请求：%d %s", recorder.Code, recorder.Body.String())
	}
	want := []fleet.Entry{{From: "127.0.0.1", Action: "nodeview.POST", Node: node.id, Result: "ok", Route: "POST /api/studio-keys/export",
		Status: 200}}
	if audits := nodeViewAudits(t, env.dir); !slices.Equal(audits, want) {
		t.Fatalf("审计：%+v，期望 %+v", audits, want)
	}
}

// TestNodeViewAuditMethods 审计里的方法只写常见的几种（查看节点放行的都在里面），别的写成 OTHER：方法名可以任意长，照写的话十几个请求就能
// 把审计日志里别的行挤掉
func TestNodeViewAuditMethods(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime", "cluster")
	if _, err := cluster.EnsureDir(filepath.Dir(dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := cluster.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	f := newClusterFleet(&clusterControllerRuntime{dir: dir, now: time.Now})
	var want []string
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE", "OPTIONS", "TRACE", "CONNECT"} {
		f.auditNodeView(api.ClusterNodeViewEntry{Method: method, Status: 200}, api.ClusterRequestMeta{})
		want = append(want, "nodeview."+method)
	}
	for _, method := range []string{"post", "PROPFIND", strings.Repeat("A", 900000)} {
		f.auditNodeView(api.ClusterNodeViewEntry{Method: method, Status: 404}, api.ClusterRequestMeta{})
		want = append(want, "nodeview.OTHER")
	}
	var got []string
	for _, entry := range nodeViewAudits(t, dir) {
		got = append(got, entry.Action)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("审计的动作：%d 行，期望 %q", len(got), want)
	}
}

// TestNodeViewAuditCanceled 请求在回答之前断开的审计：没有状态码、结果为 error；via 照 D39 带上（来源是回环地址时）
func TestNodeViewAuditCanceled(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "runtime", "cluster")
	if _, err := cluster.EnsureDir(filepath.Dir(dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := cluster.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	f := newClusterFleet(&clusterControllerRuntime{dir: dir, now: time.Now})
	f.auditNodeView(api.ClusterNodeViewEntry{Node: "n-0a1b2c3d", Method: http.MethodPost, Route: "POST /api/logs", Code: "request_canceled"},
		api.ClusterRequestMeta{From: "127.0.0.1", Via: "192.0.2.3"})
	want := []fleet.Entry{{From: "127.0.0.1", Via: "192.0.2.3", Action: "nodeview.POST", Node: "n-0a1b2c3d", Result: "error",
		Code: "request_canceled", Route: "POST /api/logs"}}
	if audits := nodeViewAudits(t, dir); !slices.Equal(audits, want) {
		t.Fatalf("审计：%+v，期望 %+v", audits, want)
	}
}

// TestNodeViewRefreshLimited 节点回 401、403 时要求重新读管理令牌：每台每分钟至多一次（规格测试 8.10，气泡的时钟），从真的开始读算起；操作
// 锁被重启等操作占着、没有去读的不占这一分钟的一次，放开之后立即能读；被拒的令牌已经不是现在存着的时不用再读，同样不占。设置同步正在读时
// 只有一个协程等着，读完之后（令牌没有换掉）自己读。节点管理停下之后不起协程，也不留下“正在读”。读不出来（这里连不上节点）时不写日志
func TestNodeViewRefreshLimited(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newClusterSyncEnv(t, syncTestControllerConfig(), 2, nil)
		node, other := env.fleetNode(0), env.fleetNode(1)
		refreshAt := func(node *fleetNode) time.Time {
			node.viewRefreshMu.Lock()
			defer node.viewRefreshMu.Unlock()
			return node.viewRefreshAt
		}
		target, err := env.fleet.nodeViewTarget(node.id)
		if err != nil {
			t.Fatal(err)
		}
		refreshing := func() bool {
			node.viewRefreshMu.Lock()
			defer node.viewRefreshMu.Unlock()
			return node.viewRefreshing
		}
		node.op.Lock()
		target.OnAuthFailure()
		synctest.Wait()
		node.op.Unlock()
		if !refreshAt(node).IsZero() || refreshing() {
			t.Fatal("操作锁被占着、没有去读的不占这一分钟的一次")
		}
		start := time.Now()
		target.OnAuthFailure()
		synctest.Wait()
		if !refreshAt(node).Equal(start) || refreshing() {
			t.Fatal("第一次被拒应立即重新读")
		}
		step(clusterViewRefreshInterval - time.Second)
		target.OnAuthFailure()
		synctest.Wait()
		if !refreshAt(node).Equal(start) {
			t.Fatal("不到一分钟不应再读")
		}
		if otherTarget, err := env.fleet.nodeViewTarget(other.id); err != nil {
			t.Fatal(err)
		} else {
			otherTarget.OnAuthFailure()
		}
		synctest.Wait()
		if refreshAt(other).IsZero() {
			t.Fatal("各台分开计")
		}
		step(time.Second)
		target.OnAuthFailure()
		synctest.Wait()
		if !refreshAt(node).Equal(start.Add(clusterViewRefreshInterval)) {
			t.Fatal("满一分钟可以再读")
		}

		step(clusterViewRefreshInterval)
		release, err := node.beginTokenRefresh(context.Background(), clusterOpSync, target.AdminToken)
		if err != nil || release == nil {
			t.Fatalf("操作锁空着时应拿得到：%v", err)
		}
		running := env.fleet.running.Load()
		for range 3 {
			target.OnAuthFailure()
			synctest.Wait()
		}
		if got := env.fleet.running.Load(); got != running+1 || !refreshing() || !refreshAt(node).Equal(start.Add(clusterViewRefreshInterval)) {
			t.Fatalf("设置同步正在读时应只有一个协程等着、不算读过：多了 %d 个", got-running)
		}
		step(time.Second)
		release()
		synctest.Wait()
		if !refreshAt(node).Equal(start.Add(2*clusterViewRefreshInterval+time.Second)) || refreshing() || env.fleet.running.Load() != running {
			t.Fatalf("设置同步读完、令牌没有换掉时应自己读：%v", refreshAt(node).Sub(start))
		}

		step(2 * clusterViewRefreshInterval)
		before := refreshAt(node)
		secrets := node.secrets.Load()
		rotated := cluster.NewNodeSecrets(secrets.NodeToken(), secrets.APIKey(), randomHexForTest(t, 32))
		node.secrets.Store(&rotated)
		target.OnAuthFailure()
		synctest.Wait()
		if !refreshAt(node).Equal(before) {
			t.Fatal("被拒的令牌已经换掉时不用再读")
		}
		assertOpLockFree(t, "重新读完之后", node)
		if lines := env.logLines("集群：节点 n1"); len(lines) != 0 {
			t.Fatalf("重新读管理令牌不写日志：%q", lines)
		}
		node.secrets.Store(secrets)
		env.fleet.stop()
		target.OnAuthFailure()
		if refreshing() || !refreshAt(node).Equal(before) {
			t.Fatal("节点管理停下之后不应留下“正在读”")
		}
	})
}

// TestNodeViewRefreshDeadline 查看节点引起的重新读管理令牌至多 30 秒（clusterSyncNodeTimeout）：设置同步一直占着时等到期限就放弃，不留下
// 一个一直等着的协程，“正在读”的记号也清掉，之后的查看可以再要求
func TestNodeViewRefreshDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, nil)
		node := env.fleetNode(0)
		target, err := env.fleet.nodeViewTarget(node.id)
		if err != nil {
			t.Fatal(err)
		}
		release, err := node.beginTokenRefresh(context.Background(), clusterOpSync, target.AdminToken)
		if err != nil || release == nil {
			t.Fatalf("操作锁空着时应拿得到：%v", err)
		}
		defer release()
		refreshing := func() bool {
			node.viewRefreshMu.Lock()
			defer node.viewRefreshMu.Unlock()
			return node.viewRefreshing
		}
		running := env.fleet.running.Load()
		target.OnAuthFailure()
		step(30*time.Second - time.Millisecond)
		if !refreshing() || env.fleet.running.Load() != running+1 {
			t.Fatal("不到 30 秒应还在等设置同步读完")
		}
		step(2 * time.Millisecond)
		if refreshing() || env.fleet.running.Load() != running {
			t.Fatal("等到 30 秒应放弃")
		}
	})
}
