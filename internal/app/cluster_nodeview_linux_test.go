package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
)

// TestNodeViewAdminTokenRefresh 装好的节点经真的 SSH 连接查看，节点的管理令牌换掉之后（规格测试 8.10，D29、D53）：第一次 502
// cluster_node_auth，主控在后台经分发器 read-admin-token 读到新的、存进节点秘密，再看就成功；一分钟之内再换掉时照样 502 而不再读，
// 满一分钟之后才再读一次。重新读期间拿着节点的操作锁：重启回 409，说明为“正在重新读取管理令牌”。令牌不进回答与日志
func TestNodeViewAdminTokenRefresh(t *testing.T) {
	var offset atomic.Int64
	env := newProvisionEnv(t, provisionEnvOptions{fleet: func(f *clusterFleet) {
		f.now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	}})
	id := env.readyNode()
	node := lookupNode(t, env.f, id)
	if !waitUntil(10*time.Second, func() bool {
		last := node.syncNodeDTO()
		return last != nil && last.Reason == clusterSyncReasonReconnect
	}) {
		t.Fatalf("轮询协程连上之后应同步过一次：%+v", node.syncNodeDTO())
	}
	view := func() *httptest.ResponseRecorder {
		return env.request(http.MethodGet, "/api/config", nil, func(request *http.Request) { request.Header.Set(api.ClusterNodeHeader, id) })
	}
	const refused = "集群：节点的管理令牌不符，已重新读取，请重试"
	if recorder := view(); recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"listen_addr":"127.0.0.1:`) {
		t.Fatalf("查看节点的设置：%d %s", recorder.Code, recorder.Body.String())
	}
	before := env.readAdminTokenVerbs()

	first := randomHexForTest(t, 32)
	env.acceptedAdmin.Store(&first)
	env.adminTokenOutput.Store(&first)
	release := env.blockVerb(fleet.VerbReadAdminToken)
	assertClusterAdminError(t, view(), http.StatusBadGateway, "cluster_node_auth", refused)
	if !waitUntil(10*time.Second, func() bool { return env.readAdminTokenVerbs() == before+1 }) {
		t.Fatal("应在后台重新读管理令牌")
	}
	assertClusterAdminError(t, env.request(http.MethodPost, "/api/cluster/nodes/"+id+"/restart", nil, nil), http.StatusConflict,
		"cluster_node_busy", "集群：节点 n1 正在重新读取管理令牌，稍后再试")
	release()
	stored := func(token string) func() bool {
		return func() bool { return node.secrets.Load().AdminToken() == token && node.tokenRefresh.Load() == nil }
	}
	if !waitUntil(10*time.Second, stored(first)) {
		t.Fatal("新的管理令牌应存进节点秘密")
	}
	var secrets cluster.NodeSecrets
	if exists, err := cluster.ReadJSON(env.f.secretsPath(id), &secrets); err != nil || !exists || secrets.AdminToken() != first {
		t.Fatalf("新的管理令牌应写进节点秘密的文件（%v）", err)
	}
	if recorder := view(); recorder.Code != http.StatusOK {
		t.Fatalf("重新读到之后应成功：%d %s", recorder.Code, recorder.Body.String())
	}

	second := randomHexForTest(t, 32)
	env.acceptedAdmin.Store(&second)
	env.adminTokenOutput.Store(&second)
	for range 3 {
		assertClusterAdminError(t, view(), http.StatusBadGateway, "cluster_node_auth", refused)
	}
	offset.Store(int64(clusterViewRefreshInterval))
	assertClusterAdminError(t, view(), http.StatusBadGateway, "cluster_node_auth", refused)
	if !waitUntil(10*time.Second, stored(second)) {
		t.Fatal("满一分钟之后应再读一次")
	}
	if got := env.readAdminTokenVerbs(); got != before+2 {
		t.Fatalf("应只读过两次：%d → %d", before, got)
	}
	if recorder := view(); recorder.Code != http.StatusOK {
		t.Fatalf("再读到之后应成功：%d %s", recorder.Code, recorder.Body.String())
	}
	env.mu.Lock()
	bodies := strings.Join(env.bodies, "\n")
	env.mu.Unlock()
	for _, token := range []string{env.adminToken, first, second} {
		if strings.Contains(bodies, token) || strings.Contains(strings.Join(env.logs("集群"), "\n"), token) {
			t.Fatal("管理令牌不应进回答与日志")
		}
	}
}

// TestSyncDuringViewTokenRefresh 查看节点引起的重新读管理令牌正在进行时主控保存了设置：这次同步带的也是旧令牌、被节点拒绝，它等正在进行的
// 那一次读完、用新令牌再试，设置送到节点；管理令牌只读了一次（不等的话这次同步失败而不再重试，设置一直没有送到）
func TestSyncDuringViewTokenRefresh(t *testing.T) {
	env := newProvisionEnv(t, provisionEnvOptions{fleet: func(f *clusterFleet) { f.syncDebounce = 10 * time.Millisecond }})
	id := env.readyNode()
	node := lookupNode(t, env.f, id)
	if !waitUntil(10*time.Second, func() bool {
		last := node.syncNodeDTO()
		return last != nil && last.Reason == clusterSyncReasonReconnect
	}) {
		t.Fatalf("轮询协程连上之后应同步过一次：%+v", node.syncNodeDTO())
	}
	token := randomHexForTest(t, 32)
	env.acceptedAdmin.Store(&token)
	env.adminTokenOutput.Store(&token)
	release := env.blockVerb(fleet.VerbReadAdminToken)
	before := env.readAdminTokenVerbs()
	view := env.request(http.MethodGet, "/api/config", nil, func(request *http.Request) { request.Header.Set(api.ClusterNodeHeader, id) })
	assertClusterAdminError(t, view, http.StatusBadGateway, "cluster_node_auth", "集群：节点的管理令牌不符，已重新读取，请重试")
	if !waitUntil(10*time.Second, func() bool { return env.readAdminTokenVerbs() == before+1 }) {
		t.Fatal("应在后台重新读管理令牌")
	}
	configRequests := func() int {
		env.mu.Lock()
		defer env.mu.Unlock()
		count := 0
		for _, request := range env.nodeRequests {
			if request == http.MethodGet+" "+clusterConfigPath {
				count++
			}
		}
		return count
	}
	requests := configRequests()
	var settings map[string]any
	if err := json.Unmarshal(env.request(http.MethodGet, "/api/config", nil, nil).Body.Bytes(), &settings); err != nil {
		t.Fatal(err)
	}
	settings["request_timeout"] = "7m0s"
	if recorder := env.request(http.MethodPut, "/api/config", settings, nil); recorder.Code != http.StatusOK {
		t.Fatalf("保存设置：%d %s", recorder.Code, recorder.Body.String())
	}
	if !waitUntil(10*time.Second, func() bool { return configRequests() > requests }) {
		t.Fatal("保存之后应同步到节点")
	}
	release()
	if !waitUntil(10*time.Second, func() bool { return node.syncNodeDTO().Reason == clusterSyncReasonSave }) {
		t.Fatal("保存之后的同步没有结束")
	}
	last := node.syncNodeDTO()
	env.mu.Lock()
	delivered := string(env.nodeConfig)
	env.mu.Unlock()
	if !last.OK || !slices.Equal(last.Changed, []string{"request_timeout"}) || !strings.Contains(delivered, `"request_timeout":"7m0s"`) {
		t.Fatalf("同步应等到新的管理令牌、把设置送到节点：%+v", last)
	}
	if got := env.readAdminTokenVerbs(); got != before+1 || node.secrets.Load().AdminToken() != token {
		t.Fatalf("管理令牌应只读一次：%d → %d", before, got)
	}
}

// TestNodeViewEndsWhenNodeLost 节点进程卡住（SSH 照常，状态查询失败、管理接口不回答）时，进行中的查看在节点失联（90 秒，注入的时钟）之后回
// 502，不一直等；之后的查看 503 写明多久没有回应，不再发到节点；恢复之后照常
func TestNodeViewEndsWhenNodeLost(t *testing.T) {
	var offset atomic.Int64
	env := newProvisionEnv(t, provisionEnvOptions{fleet: func(f *clusterFleet) {
		f.now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	}})
	id := env.readyNode()
	node := lookupNode(t, env.f, id)
	arrived, canceled, stop := make(chan struct{}, 2), make(chan struct{}, 2), make(chan struct{})
	t.Cleanup(func() { close(stop) })
	stuck := func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case clusterStatusPath:
			http.Error(w, "stuck", http.StatusInternalServerError)
		case "/api/status":
			arrived <- struct{}{}
			select {
			case <-r.Context().Done():
				canceled <- struct{}{}
			case <-stop:
			}
		default:
			return false
		}
		return true
	}
	// 期限只在出错时等满（请求没有中断、失联之后仍发到节点）
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	view := func(path string) *httptest.ResponseRecorder {
		return env.request(http.MethodGet, path, nil, func(request *http.Request) {
			*request = *request.WithContext(ctx)
			request.Header.Set(api.ClusterNodeHeader, id)
		})
	}
	env.intercept.Store(&stuck)
	answers := make(chan *httptest.ResponseRecorder, 1)
	go func() { answers <- view("/api/status") }()
	<-arrived
	// 状态查询开始失败之后才拨快：先前成功的那次记下的时刻不会是拨快之后的
	if !waitUntil(10*time.Second, func() bool { return node.live.snapshot().StatusFailures > 0 }) {
		t.Fatal("状态查询应失败")
	}
	offset.Store(int64(cluster.LostAfter))
	recorder := <-answers
	if ctx.Err() != nil {
		t.Fatal("节点失联之后进行中的查看应中断")
	}
	assertClusterAdminError(t, recorder, http.StatusBadGateway, "cluster_node_bad_gateway", "集群：节点没有回应：节点失联，转发已中断")
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("节点一侧的请求应被取消")
	}
	recorder = view("/api/status")
	expectError(t, "失联之后的查看", recorder, http.StatusServiceUnavailable, "cluster_node_unreachable")
	if !regexp.MustCompile(`"集群：节点 n1 现在连不上：已 (9[0-9]|1[0-9]{2}) 秒没有回应"`).MatchString(recorder.Body.String()) || len(arrived) != 0 {
		t.Fatalf("失联之后的查看应写明多久没有回应、不发到节点：%s", recorder.Body.String())
	}
	env.intercept.Store(nil)
	if !waitUntil(10*time.Second, func() bool { return view("/api/config").Code == http.StatusOK }) {
		t.Fatal("恢复之后应能查看")
	}
}
