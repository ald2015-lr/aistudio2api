package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// 节点接口的处理函数（cluster_nodes.go）：带密码的请求正文的读法（一个一次分配好的缓冲、用完清零、格式不对时不回显）与请求信息

// fakeNodeCalls 为替身的节点接口记下的调用
type fakeNodeCalls struct {
	mu sync.Mutex
	// passwords 为 ClusterAddNode、ClusterRetryProvision 收到时请求里的密码（测试核对收到的值）；adds、retries 为收到的请求
	passwords []string
	adds      []*ClusterAddNodeInput
	retries   []*ClusterRetryInput
	// take 为真时替身像应用一样拿走密码（请求里的置零）
	take bool
}

var fakeNodes = map[*fakeClusterFleet]*fakeNodeCalls{}
var fakeNodesMu sync.Mutex

// nodeCalls 返回替身的节点调用记录（没有时建一个）
func (fleet *fakeClusterFleet) nodeCalls() *fakeNodeCalls {
	fakeNodesMu.Lock()
	defer fakeNodesMu.Unlock()
	calls := fakeNodes[fleet]
	if calls == nil {
		calls = &fakeNodeCalls{}
		fakeNodes[fleet] = calls
	}
	return calls
}

// secretText 返回 SecretBytes 的原文（测试核对用）
func secretText(secret *cluster.SecretBytes) string {
	var text string
	_ = cluster.SecretString(secret, func(value string) error { text = value; return nil })
	return text
}

func (fleet *fakeClusterFleet) ClusterProbe(context.Context, ClusterProbeInput) (ClusterProbeResult, error) {
	fleet.record("probe")
	return ClusterProbeResult{ProbeID: "p-0123456789abcdef"}, fleet.err
}

func (fleet *fakeClusterFleet) ClusterAddNode(_ context.Context, input *ClusterAddNodeInput, _ ClusterRequestMeta) (ClusterAddNodeResult, error) {
	fleet.record("add")
	calls := fleet.nodeCalls()
	calls.mu.Lock()
	defer calls.mu.Unlock()
	calls.passwords = append(calls.passwords, secretText(&input.Password))
	calls.adds = append(calls.adds, input)
	if calls.take {
		input.Password = cluster.SecretBytes{}
	}
	return ClusterAddNodeResult{NodeID: "n-0a1b2c3d", State: cluster.NodeRecordProvisioning}, fleet.err
}

func (fleet *fakeClusterFleet) ClusterRetryProvision(_ context.Context, _ string, input *ClusterRetryInput, _ ClusterRequestMeta) error {
	fleet.record("retry")
	calls := fleet.nodeCalls()
	calls.mu.Lock()
	defer calls.mu.Unlock()
	calls.passwords = append(calls.passwords, secretText(&input.Password))
	calls.retries = append(calls.retries, input)
	return fleet.err
}

func (fleet *fakeClusterFleet) ClusterNodes(context.Context) (ClusterNodesDTO, error) {
	fleet.record("nodes")
	return ClusterNodesDTO{Nodes: []ClusterNodeRow{{ID: "n-0a1b2c3d"}}}, fleet.err
}

func (fleet *fakeClusterFleet) ClusterNode(_ context.Context, id string) (ClusterNodeDetail, error) {
	fleet.record("node " + id)
	return ClusterNodeDetail{ClusterNodeRow: ClusterNodeRow{ID: id}, Provision: ClusterProvisionDetail{
		Steps: []ClusterProvisionStep{{Name: "probe", State: "done"}},
	}}, fleet.err
}

func (fleet *fakeClusterFleet) ClusterRestartNode(_ context.Context, id string, _ ClusterRequestMeta) error {
	fleet.record("restart " + id)
	return fleet.err
}

func (fleet *fakeClusterFleet) ClusterDeleteNode(_ context.Context, id string, options ClusterDeleteOptions, _ ClusterRequestMeta) error {
	fleet.record(fmt.Sprintf("delete %s wipe=%t force=%t", id, options.Wipe, options.Force))
	return fleet.err
}

func (fleet *fakeClusterFleet) ClusterRevealAdmin(_ context.Context, id string, _ ClusterRequestMeta) (ClusterRevealResult, error) {
	fleet.record("reveal " + id)
	return ClusterRevealResult{LocalURL: "http://" + id + ".localhost:22048/?admin_token=00", LocalPort: 22048}, fleet.err
}

func (fleet *fakeClusterFleet) ClusterSetCapacity(_ context.Context, id string, override int, _ ClusterRequestMeta) (ClusterNodeRow, error) {
	fleet.record(fmt.Sprintf("capacity %s %d", id, override))
	return ClusterNodeRow{ID: id, CapacityOverride: override}, fleet.err
}

func (fleet *fakeClusterFleet) ClusterSyncSettings(context.Context, ClusterRequestMeta) (ClusterSyncResult, error) {
	fleet.record("sync")
	return ClusterSyncResult{Nodes: []ClusterSyncNode{{ID: "n-0a1b2c3d", Name: "n1", OK: true}}}, fleet.err
}

// randomPassword 返回运行时生成的测试密码（带空格、引号、反斜杠与非 ASCII）
func randomPassword(t *testing.T) string {
	t.Helper()
	buffer := make([]byte, 8)
	if _, err := rand.Read(buffer); err != nil {
		t.Fatal(err)
	}
	return `pw "x" \é-` + hex.EncodeToString(buffer)
}

// captureBodyBuffers 换掉读正文的缓冲，返回每次分配的缓冲（测试结束时换回）
func captureBodyBuffers(t *testing.T) func() [][]byte {
	t.Helper()
	var mu sync.Mutex
	var buffers [][]byte
	previous := newClusterBodyBuffer
	newClusterBodyBuffer = func(capacity int) []byte {
		buffer := make([]byte, 0, capacity)
		mu.Lock()
		buffers = append(buffers, buffer)
		mu.Unlock()
		return buffer
	}
	t.Cleanup(func() { newClusterBodyBuffer = previous })
	return func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return buffers
	}
}

// expectZeroBuffers 断言读正文的缓冲在处理函数返回之后全是 0（整个容量）
func expectZeroBuffers(t *testing.T, name string, buffers [][]byte) {
	t.Helper()
	if len(buffers) == 0 {
		t.Fatalf("%s：没有经 newClusterBodyBuffer 读正文", name)
	}
	for _, buffer := range buffers {
		for index, b := range buffer[:cap(buffer)] {
			if b != 0 {
				t.Fatalf("%s：读正文的缓冲第 %d 个字节没有清零", name, index)
			}
		}
	}
}

// TestAddBodyReader 带密码的请求正文（规格测试 32）：格式不对（含密码的半截 JSON、密码不是字符串、多余的内容、超过 64 KiB）回 400
// invalid_request“请求格式不对”，回答不含密码；读正文的缓冲在处理函数返回之后全是 0；格式对时密码原样交给应用，应用没有拿走的（重试
// 不需要密码、添加校验不通过）由处理函数清零，拿走的不清零。节点接口只在实现了 ClusterFleet 时注册
func TestAddBodyReader(t *testing.T) {
	control := clusterTestControl()
	newHandler := func() (*fakeClusterFleet, http.Handler) {
		fleet := &fakeClusterFleet{fakeClusterAdmin: &fakeClusterAdmin{mode: "controller"}}
		return fleet, clusterControl(fleet, control, nil)
	}
	password := randomPassword(t)
	quoted := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(password)
	post := func(handler http.Handler, path, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	bad := map[string]string{
		"半截 JSON":    `{"probe_id":"p-1","password":"` + quoted + `","user":`,
		"密码不是字符串":    `{"password":` + strings.Repeat("7", 12) + `,"probe_id":"` + quoted + `"}`,
		"多余的内容":      `{"password":"` + quoted + `"} {"x":1}`,
		"超过 64 KiB":  `{"password":"` + quoted + `","name":"` + strings.Repeat("a", clusterSecretBodyLimit) + `"}`,
		"密码里有单独的代理项": `{"password":"` + quoted + `\ud800"}`,
	}
	for _, path := range []string{"/api/cluster/nodes", "/api/cluster/nodes/n-0a1b2c3d/provision/retry"} {
		for name, body := range bad {
			buffers := captureBodyBuffers(t)
			fleet, handler := newHandler()
			recorder := post(handler, path, body)
			if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), `"invalid_request"`) ||
				!strings.Contains(recorder.Body.String(), clusterBadRequestText) {
				t.Fatalf("%s %s：%d %s", path, name, recorder.Code, recorder.Body.String())
			}
			for _, form := range []string{password, quoted, hex.EncodeToString([]byte(password))} {
				if strings.Contains(recorder.Body.String(), form) {
					t.Fatalf("%s %s：回答带了密码", path, name)
				}
			}
			if calls := fleet.called(); len(calls) != 0 {
				t.Fatalf("%s %s：格式不对时不应调用应用：%v", path, name, calls)
			}
			expectZeroBuffers(t, path+" "+name, buffers())
		}
	}

	// 格式对：密码原样交给应用；应用没有拿走的由处理函数清零
	for _, take := range []bool{false, true} {
		buffers := captureBodyBuffers(t)
		fleet, handler := newHandler()
		fleet.nodeCalls().take = take
		recorder := post(handler, "/api/cluster/nodes", `{"probe_id":"p-1","password":"`+quoted+`","user":"root"}`)
		if recorder.Code != http.StatusAccepted || strings.Contains(recorder.Body.String(), password) {
			t.Fatalf("添加：%d %s", recorder.Code, recorder.Body.String())
		}
		calls := fleet.nodeCalls()
		if len(calls.passwords) != 1 || calls.passwords[0] != password {
			t.Fatal("应用收到的密码不对")
		}
		if !calls.adds[0].Password.Empty() {
			t.Fatalf("处理函数返回之后请求里的密码应已清零或被拿走（take=%t）", take)
		}
		expectZeroBuffers(t, "添加", buffers())
	}
	buffers := captureBodyBuffers(t)
	fleet, handler := newHandler()
	recorder := post(handler, "/api/cluster/nodes/n-0a1b2c3d/provision/retry", `{"password":"`+quoted+`"}`)
	if recorder.Code != http.StatusAccepted || recorder.Body.String() != `{"node_id":"n-0a1b2c3d","state":"provisioning"}`+"\n" {
		t.Fatalf("重试：%d %q", recorder.Code, recorder.Body.String())
	}
	if calls := fleet.nodeCalls(); len(calls.passwords) != 1 || calls.passwords[0] != password || !calls.retries[0].Password.Empty() {
		t.Fatal("重试：应用应收到密码，返回之后请求里的密码应已清零")
	}
	expectZeroBuffers(t, "重试", buffers())

	// 没有正文
	_, handler = newHandler()
	if recorder := post(handler, "/api/cluster/nodes", ""); recorder.Code != http.StatusBadRequest {
		t.Fatalf("没有正文：%d", recorder.Code)
	}
	// C2 的替身（没有实现 ClusterFleet）：节点接口没有注册，交给原路由
	c2 := &fakeClusterAdmin{mode: "controller"}
	if recorder := post(clusterControl(c2, control, nil), "/api/cluster/nodes", `{"password":"x"}`); recorder.Code != http.StatusNotFound ||
		len(c2.called()) != 0 {
		t.Fatalf("C2 的替身：%d %v", recorder.Code, c2.called())
	}
}

// TestClusterRequestMetaVia 来源为回环地址（前面有 nginx）时审计另记 X-Real-IP（没有时 X-Forwarded-For 的第一个）里的 IP，不是 IP 的
// 不要；来源不是回环地址时不看这两个头
func TestClusterRequestMetaVia(t *testing.T) {
	for _, test := range []struct {
		remote, realIP, forwarded, via string
	}{
		{"127.0.0.1:5", "192.0.2.3", "192.0.2.9", "192.0.2.3"},
		{"127.0.0.1:5", "", "192.0.2.9, 192.0.2.8", "192.0.2.9"},
		{"127.0.0.1:5", "not-an-ip", "also bad", ""},
		{"[::1]:5", "", "2001:db8::1", "2001:db8::1"},
		{"192.0.2.5:5", "192.0.2.3", "192.0.2.9", ""},
	} {
		request := httptest.NewRequest(http.MethodPost, "/api/cluster/nodes", nil)
		request.RemoteAddr = test.remote
		if test.realIP != "" {
			request.Header.Set("X-Real-IP", test.realIP)
		}
		if test.forwarded != "" {
			request.Header.Set("X-Forwarded-For", test.forwarded)
		}
		if meta := clusterRequestMeta(request); meta.Via != test.via {
			t.Fatalf("%+v：via=%q", test, meta.Via)
		}
	}
}

// clusterNodeRouteRequests 为提交 6 的节点接口（方法、路径与正文）
func clusterNodeRouteRequests() [][3]string {
	return [][3]string{
		{http.MethodPost, "/api/cluster/nodes/probe", `{"host":"node1.example.com","ssh_port":22}`},
		{http.MethodPost, "/api/cluster/nodes", `{"probe_id":"p-0123456789abcdef"}`},
		{http.MethodGet, "/api/cluster/nodes", ""},
		{http.MethodGet, "/api/cluster/nodes/n-0a1b", ""},
		{http.MethodPost, "/api/cluster/nodes/n-0a1b/provision/retry", `{}`},
		{http.MethodPost, "/api/cluster/nodes/n-0a1b/restart", ""},
		{http.MethodDelete, "/api/cluster/nodes/n-0a1b?wipe=1", ""},
		{http.MethodPost, "/api/cluster/nodes/n-0a1b/reveal-admin", ""},
		{http.MethodPut, "/api/cluster/nodes/n-0a1b/capacity", `{"override":12}`},
		{http.MethodPost, "/api/cluster/settings/sync", ""},
	}
}

// TestClusterNodesRoutesNeedFleet 多服务器管理接口没有另外实现 ClusterFleet 时（C2 的替身）不注册节点接口（规格测试 33）：主控模式下
// 每个节点接口（含提交 7 的 POST /api/cluster/settings/sync）与原路由的回答逐字节相同（404 page not found），不调用任何方法；实现了时
// 按方法与路径交给对应的方法，路径里的 {id}、wipe 与 force 照传，不认的 wipe、force 取值 400、不调用
func TestClusterNodesRoutesNeedFleet(t *testing.T) {
	control := clusterTestControl()
	c2 := &fakeClusterAdmin{mode: "controller"}
	handler := clusterControl(c2, control, nil)
	for _, request := range clusterNodeRouteRequests() {
		got := clusterServe(handler, request[0], request[1], request[2], nil)
		want := clusterServe(control, request[0], request[1], request[2], nil)
		if got.status != http.StatusNotFound || !got.equal(want) {
			t.Fatalf("C2 的替身 %s %s 应与原路由一样 404：%d %q", request[0], request[1], got.status, got.body)
		}
	}
	if calls := c2.called(); len(calls) != 0 {
		t.Fatalf("C2 的替身不应被调用：%v", calls)
	}

	fleet := &fakeClusterFleet{fakeClusterAdmin: &fakeClusterAdmin{mode: "controller"}}
	fleet.nodeCalls().take = true
	handler = clusterControl(fleet, control, nil)
	statuses := []int{http.StatusOK, http.StatusAccepted, http.StatusOK, http.StatusOK, http.StatusAccepted, http.StatusAccepted,
		http.StatusAccepted, http.StatusOK, http.StatusOK, http.StatusOK}
	for index, request := range clusterNodeRouteRequests() {
		if got := clusterServe(handler, request[0], request[1], request[2], nil); got.status != statuses[index] {
			t.Fatalf("%s %s：%d %q", request[0], request[1], got.status, got.body)
		}
	}
	want := []string{"probe", "add", "nodes", "node n-0a1b", "retry", "restart n-0a1b", "delete n-0a1b wipe=true force=false",
		"reveal n-0a1b", "capacity n-0a1b 12", "sync"}
	if calls := fleet.called(); !slices.Equal(calls, want) {
		t.Fatalf("调用 = %q，期望 %q", calls, want)
	}
	for _, test := range []struct {
		query string
		call  string
	}{
		{"", "delete n-0a1b wipe=true force=false"},
		{"?wipe=0", "delete n-0a1b wipe=false force=false"},
		{"?wipe=false&force=1", "delete n-0a1b wipe=false force=true"},
		{"?force=true", "delete n-0a1b wipe=true force=true"},
	} {
		before := len(fleet.called())
		if got := clusterServe(handler, http.MethodDelete, "/api/cluster/nodes/n-0a1b"+test.query, "", nil); got.status != http.StatusAccepted ||
			string(got.body) != `{"node_id":"n-0a1b","op":"delete"}`+"\n" {
			t.Fatalf("DELETE %s：%d %q", test.query, got.status, got.body)
		}
		if calls := fleet.called(); len(calls) != before+1 || calls[before] != test.call {
			t.Fatalf("DELETE %s：调用 %q", test.query, calls[before:])
		}
	}
	before := len(fleet.called())
	for _, request := range [][4]string{
		{http.MethodDelete, "/api/cluster/nodes/n-0a1b?wipe=yes", "", "wipe 只能是 0、1、true 或 false"},
		{http.MethodDelete, "/api/cluster/nodes/n-0a1b?force=2", "", "force 只能是 0、1、true 或 false"},
		{http.MethodPut, "/api/cluster/nodes/n-0a1b/capacity", `{}`, ""},
		{http.MethodPut, "/api/cluster/nodes/n-0a1b/capacity", `{"override":"12"}`, ""},
	} {
		got := clusterServe(handler, request[0], request[1], request[2], nil)
		if got.status != http.StatusBadRequest || request[3] != "" && !strings.Contains(string(got.body), `"message":"`+request[3]+`"`) {
			t.Fatalf("%s %s %s 应 400（%s）：%d %q", request[0], request[1], request[2], request[3], got.status, got.body)
		}
	}
	if calls := fleet.called(); len(calls) != before {
		t.Fatalf("取值不对的请求不应调用：%q", calls[before:])
	}
	if got := clusterServe(handler, http.MethodPost, "/api/cluster/nodes/n-0a1b/restart", "", nil); string(got.body) !=
		`{"node_id":"n-0a1b","op":"restart"}`+"\n" {
		t.Fatalf("重启的回答：%q", got.body)
	}
	if got := clusterServe(handler, http.MethodGet, "/api/cluster/nodes", "", nil); !strings.Contains(string(got.body), `"alerts":[]`) ||
		strings.Contains(string(got.body), `"alerts":null`) {
		t.Fatalf("节点列表的列表应写 []：%q", got.body)
	}
	if got := clusterServe(handler, http.MethodGet, "/api/cluster/nodes/n-0a1b", "", nil); !strings.Contains(string(got.body),
		`"output":[],"warnings":[]`) || !strings.Contains(string(got.body), `"parity":[]`) ||
		!strings.Contains(string(got.body), `"last_sync":null`) || !strings.Contains(string(got.body), `"restart_required":false`) {
		t.Fatalf("节点详情的列表应写 []、没有同步过时 last_sync 为 null：%q", got.body)
	}
	if got := clusterServe(handler, http.MethodPost, "/api/cluster/settings/sync", "", nil); string(got.body) !=
		`{"nodes":[{"id":"n-0a1b2c3d","name":"n1","ok":true,"restart_required":false,"changed":[],"error":"","code":"","reason":"",`+
			`"time":"0001-01-01T00:00:00Z"}]}`+"\n" {
		t.Fatalf("同步的回答（changed 没有时写 []）：%q", got.body)
	}
	fleet.err = clusterTestError{}
	if got := clusterServe(handler, http.MethodPost, "/api/cluster/nodes/n-0a1b/reveal-admin", "", nil); got.status != http.StatusConflict ||
		strings.Contains(string(got.body), "admin_token") {
		t.Fatalf("方法出错时按错误回答，不带地址：%d %q", got.status, got.body)
	}
}

// TestClusterNodesNoStore 节点接口经 NewHandler 的完整管理链（规格测试 34）：每个回答都带 Cache-Control: no-store（管理接口一律如此），
// 显示直连管理地址另带 Pragma: no-cache；没有令牌时与 /api/status 一样被拒绝、不调用
func TestClusterNodesNoStore(t *testing.T) {
	const adminToken = "admin-token"
	fleet := &fakeClusterFleet{fakeClusterAdmin: &fakeClusterAdmin{mode: "controller"}}
	fleet.nodeCalls().take = true
	handler := NewHandler(&poolRecordingService{}, Config{APIKey: "sk-test", AdminToken: adminToken, Cluster: fleet})
	token := map[string]string{"X-Admin-Token": adminToken, "Content-Type": "application/json"}
	for _, request := range clusterNodeRouteRequests() {
		got := clusterServe(handler, request[0], request[1], request[2], token)
		if got.status >= 300 || got.header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s：%d %v %q", request[0], request[1], got.status, got.header, got.body)
		}
		if strings.HasSuffix(request[1], "/reveal-admin") != (got.header.Get("Pragma") == "no-cache") {
			t.Fatalf("%s %s 的 Pragma：%v", request[0], request[1], got.header)
		}
	}
	before := len(fleet.called())
	for _, request := range clusterNodeRouteRequests() {
		got := clusterServe(handler, request[0], request[1], request[2], nil)
		want := clusterServe(handler, http.MethodGet, "/api/status", "", nil)
		if got.status != http.StatusUnauthorized || !got.equal(want) {
			t.Fatalf("没有令牌时 %s %s 应与 /api/status 一样 401：%d %q", request[0], request[1], got.status, got.body)
		}
	}
	if calls := fleet.called(); len(calls) != before {
		t.Fatalf("没有令牌时不应调用：%q", calls[before:])
	}
}
