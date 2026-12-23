package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeClusterAdmin 为多服务器管理接口的替身：按 mode 回答模式，记下其余方法的调用
type fakeClusterAdmin struct {
	mode     string
	summary  any
	settings ClusterSettingsDTO
	err      error

	mu      sync.Mutex
	calls   []string
	updates []ClusterSettingsDTO
}

func (admin *fakeClusterAdmin) record(name string) {
	admin.mu.Lock()
	defer admin.mu.Unlock()
	admin.calls = append(admin.calls, name)
}

func (admin *fakeClusterAdmin) called() []string {
	admin.mu.Lock()
	defer admin.mu.Unlock()
	return append([]string(nil), admin.calls...)
}

func (admin *fakeClusterAdmin) ClusterMode() string { return admin.mode }

func (admin *fakeClusterAdmin) ClusterSummary(context.Context) (any, error) {
	admin.record("summary")
	return admin.summary, admin.err
}

func (admin *fakeClusterAdmin) ClusterSettings(context.Context) (ClusterSettingsDTO, error) {
	admin.record("settings")
	return admin.settings, admin.err
}

func (admin *fakeClusterAdmin) UpdateClusterSettings(_ context.Context, value ClusterSettingsDTO) (ClusterSettingsDTO, error) {
	admin.record("update")
	admin.mu.Lock()
	admin.updates = append(admin.updates, value)
	admin.mu.Unlock()
	return value, admin.err
}

// clusterTestControl 为管理接口原路由的替身：只有 GET /api/status
func clusterTestControl() http.Handler {
	control := http.NewServeMux()
	control.HandleFunc("GET /api/status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"state": "STOPPED"})
	})
	return control
}

// clusterTestResponse 为一次请求的完整响应（状态码、响应头与正文字节）
type clusterTestResponse struct {
	status int
	header http.Header
	body   []byte
}

func clusterServe(handler http.Handler, method, target, body string, header map[string]string) clusterTestResponse {
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	for name, value := range header {
		request.Header.Set(name, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return clusterTestResponse{status: recorder.Code, header: recorder.Header(), body: recorder.Body.Bytes()}
}

func (response clusterTestResponse) equal(other clusterTestResponse) bool {
	return response.status == other.status && reflect.DeepEqual(response.header, other.header) && bytes.Equal(response.body, other.body)
}

// clusterTestRequests 为多服务器管理接口的各种请求：三种方法 × 摘要、设置、节点列表与不存在的路径，加上原有的状态接口
func clusterTestRequests() [][3]string {
	var requests [][3]string
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPost} {
		for _, path := range []string{"/api/cluster/summary", "/api/cluster/settings", "/api/cluster/nodes", "/api/cluster/x"} {
			requests = append(requests, [3]string{method, path, `{"mode":"controller"}`})
		}
	}
	return append(requests, [3]string{http.MethodGet, "/api/status", ""})
}

// TestClusterControlOffPassthrough 集群模式关闭时多服务器管理接口的包装器纯透传：每个请求的状态码、响应头与正文与原路由逐字节相同
// （未注册的 /api/cluster/* 照旧是原路由的 404），多服务器的方法一个也不调用；经 NewHandler 的完整管理链（令牌校验、禁止缓存）同样相同
func TestClusterControlOffPassthrough(t *testing.T) {
	admin := &fakeClusterAdmin{mode: "off", summary: ClusterControllerSummary{Mode: "controller"}, settings: ClusterSettingsDTO{Mode: "controller"}}
	control := clusterTestControl()
	wrapped := clusterControl(admin, control, nil)
	for _, request := range clusterTestRequests() {
		got := clusterServe(wrapped, request[0], request[1], request[2], nil)
		want := clusterServe(control, request[0], request[1], request[2], nil)
		if !got.equal(want) {
			t.Fatalf("%s %s：包装后 %d %v %q，原路由 %d %v %q", request[0], request[1], got.status, got.header, got.body,
				want.status, want.header, want.body)
		}
	}

	service := &poolRecordingService{}
	withCluster := NewHandler(service, Config{APIKey: "sk-test", AdminToken: "admin-token", Cluster: admin})
	without := NewHandler(service, Config{APIKey: "sk-test", AdminToken: "admin-token"})
	for _, request := range clusterTestRequests() {
		for _, header := range []map[string]string{nil, {"X-Admin-Token": "admin-token", "Content-Type": "application/json"}} {
			got := clusterServe(withCluster, request[0], request[1], request[2], header)
			want := clusterServe(without, request[0], request[1], request[2], header)
			if !got.equal(want) {
				t.Fatalf("%s %s（%v）：带包装 %d %q，不带 %d %q", request[0], request[1], header, got.status, got.body, want.status, want.body)
			}
		}
	}
	if calls := admin.called(); len(calls) != 0 {
		t.Fatalf("集群模式关闭时不应调用多服务器的方法：%v", calls)
	}
}

// TestClusterControlBehindAdminChain 主控与节点的 /api/cluster/* 经 NewHandler 走与原有管理接口相同的管理链（先拒绝跨站、再校验令牌、
// 再禁止缓存与限制请求体）：没有令牌、令牌不对、跨站与其他主机的请求与 /api/status 的回答逐字节相同（401 或 403），多服务器的方法一个也
// 不调用；带令牌时 200 且 Cache-Control: no-store；请求体超过管理接口的上限时修改设置被拒（400）、不调用 UpdateClusterSettings
func TestClusterControlBehindAdminChain(t *testing.T) {
	const adminToken = "admin-token"
	for _, mode := range []string{"controller", "node"} {
		t.Run(mode, func(t *testing.T) {
			admin := &fakeClusterAdmin{mode: mode, settings: ClusterSettingsDTO{Mode: mode}}
			requests := [][3]string{{http.MethodGet, "/api/cluster/summary", ""}}
			if mode == "controller" {
				admin.summary = ClusterControllerSummary{Mode: mode, ControllerID: "c-0123456789abcdef"}
				requests = append(requests, [3]string{http.MethodGet, "/api/cluster/settings", ""},
					[3]string{http.MethodPut, "/api/cluster/settings", `{"mode":"off"}`})
			} else {
				admin.summary = ClusterNodeSummary{Mode: mode, NodeID: "n-0a1b", InertReason: "unclaimed"}
			}
			handler := NewHandler(&poolRecordingService{}, Config{APIKey: "sk-test", AdminToken: adminToken, Cluster: admin})
			for _, request := range requests {
				for _, header := range []map[string]string{
					nil,
					{"X-Admin-Token": "wrong-token"},
					{"X-Admin-Token": adminToken, "Sec-Fetch-Site": "cross-site"},
					{"X-Admin-Token": adminToken, "Origin": "http://other.example.com"},
				} {
					got := clusterServe(handler, request[0], request[1], request[2], header)
					want := clusterServe(handler, http.MethodGet, "/api/status", "", header)
					if (want.status != http.StatusUnauthorized && want.status != http.StatusForbidden) || !got.equal(want) {
						t.Fatalf("%s %s（%v）应与 /api/status 一样被管理链拒绝：%d %v %q，/api/status %d %v %q", request[0], request[1],
							header, got.status, got.header, got.body, want.status, want.header, want.body)
					}
				}
			}
			if calls := admin.called(); len(calls) != 0 {
				t.Fatalf("被管理链拒绝的请求不应调用多服务器的方法：%v", calls)
			}
			token := map[string]string{"X-Admin-Token": adminToken, "Content-Type": "application/json"}
			for _, request := range requests {
				got := clusterServe(handler, request[0], request[1], request[2], token)
				if got.status != http.StatusOK || got.header.Get("Cache-Control") != "no-store" {
					t.Fatalf("%s %s 带令牌：%d %v %q", request[0], request[1], got.status, got.header, got.body)
				}
			}
			if mode != "controller" {
				return
			}
			before := len(admin.called())
			oversized := `{"mode":"off"}` + strings.Repeat(" ", maxControlBodyBytes)
			if got := clusterServe(handler, http.MethodPut, "/api/cluster/settings", oversized, token); got.status != http.StatusBadRequest {
				t.Fatalf("请求体超过上限：%d %q", got.status, got.body)
			}
			if calls := admin.called(); len(calls) != before {
				t.Fatalf("请求体超过上限时不应修改设置：%v", calls[before:])
			}
		})
	}
}

// clusterTestError 为带状态码与错误码的管理接口错误
type clusterTestError struct{}

func (clusterTestError) Error() string     { return "集群：测试错误" }
func (clusterTestError) HTTPStatus() int   { return http.StatusConflict }
func (clusterTestError) ErrorCode() string { return "cluster_test" }

// TestClusterControlRoutesByMode 主控有摘要与设置（读、改），节点只有摘要；方法不对与没有的路径照旧交给原路由（404 page not found）。
// 主控摘要的提示列表没有时写 []；方法出错时按管理接口的错误结构返回
func TestClusterControlRoutesByMode(t *testing.T) {
	control := clusterTestControl()
	decode := func(t *testing.T, response clusterTestResponse) map[string]any {
		t.Helper()
		var value map[string]any
		if err := json.Unmarshal(response.body, &value); err != nil {
			t.Fatalf("正文不是 JSON：%q", response.body)
		}
		return value
	}
	passthrough := func(t *testing.T, handler http.Handler, method, path, body string) {
		t.Helper()
		got := clusterServe(handler, method, path, body, nil)
		want := clusterServe(control, method, path, body, nil)
		if !got.equal(want) || got.status != http.StatusNotFound {
			t.Fatalf("%s %s 应交给原路由（404）：%d %q", method, path, got.status, got.body)
		}
	}

	t.Run("主控", func(t *testing.T) {
		admin := &fakeClusterAdmin{
			mode:     "controller",
			summary:  ClusterControllerSummary{Mode: "controller", ControllerID: "c-0123456789abcdef", Nodes: 2, LocalAccounts: 3},
			settings: ClusterSettingsDTO{Mode: "controller"},
		}
		handler := clusterControl(admin, control, nil)
		summary := clusterServe(handler, http.MethodGet, "/api/cluster/summary", "", nil)
		if summary.status != http.StatusOK || summary.header.Get("Content-Type") != "application/json" ||
			strings.TrimSpace(string(summary.body)) !=
				`{"mode":"controller","controller_id":"c-0123456789abcdef","nodes":2,"local_accounts":3,"warnings":[]}` {
			t.Fatalf("主控摘要：%d %q", summary.status, summary.body)
		}
		if settings := clusterServe(handler, http.MethodGet, "/api/cluster/settings", "", nil); settings.status != http.StatusOK ||
			strings.TrimSpace(string(settings.body)) != `{"mode":"controller"}` {
			t.Fatalf("读设置：%d %q", settings.status, settings.body)
		}
		updated := clusterServe(handler, http.MethodPut, "/api/cluster/settings", `{"mode":"off"}`, nil)
		if updated.status != http.StatusOK || decode(t, updated)["mode"] != "off" || len(admin.updates) != 1 || admin.updates[0].Mode != "off" {
			t.Fatalf("改设置：%d %q %v", updated.status, updated.body, admin.updates)
		}
		if bad := clusterServe(handler, http.MethodPut, "/api/cluster/settings", `{"mode":`, nil); bad.status != http.StatusBadRequest ||
			decode(t, bad)["error"].(map[string]any)["code"] != "invalid_request" {
			t.Fatalf("请求体不是 JSON：%d %q", bad.status, bad.body)
		}
		for _, request := range [][3]string{
			{http.MethodPost, "/api/cluster/summary", ""}, {http.MethodDelete, "/api/cluster/settings", ""},
			{http.MethodGet, "/api/cluster/nodes", ""}, {http.MethodGet, "/api/cluster/x", ""}, {http.MethodGet, "/api/cluster/", ""},
		} {
			passthrough(t, handler, request[0], request[1], request[2])
		}
		if status := clusterServe(handler, http.MethodGet, "/api/status", "", nil); status.status != http.StatusOK {
			t.Fatalf("原有接口：%d %q", status.status, status.body)
		}
		// 摘要是指针、提示列表为 nil 时同样写 []
		admin.summary = &ClusterControllerSummary{Mode: "controller", ControllerID: "c-0123456789abcdef"}
		if pointer := clusterServe(handler, http.MethodGet, "/api/cluster/summary", "", nil); !strings.Contains(string(pointer.body), `"warnings":[]`) {
			t.Fatalf("指针摘要：%q", pointer.body)
		}
		admin.err = clusterTestError{}
		failed := clusterServe(handler, http.MethodGet, "/api/cluster/summary", "", nil)
		if failed.status != http.StatusConflict || decode(t, failed)["error"].(map[string]any)["code"] != "cluster_test" {
			t.Fatalf("方法出错：%d %q", failed.status, failed.body)
		}
	})

	t.Run("节点", func(t *testing.T) {
		admin := &fakeClusterAdmin{
			mode:    "node",
			summary: ClusterNodeSummary{Mode: "node", NodeID: "n-0a1b", ControllerID: "c-0123456789abcdef", InertReason: "unclaimed"},
		}
		handler := clusterControl(admin, control, nil)
		summary := clusterServe(handler, http.MethodGet, "/api/cluster/summary", "", nil)
		if summary.status != http.StatusOK || strings.TrimSpace(string(summary.body)) !=
			`{"mode":"node","node_id":"n-0a1b","controller_id":"c-0123456789abcdef","claimed":false,"inert_reason":"unclaimed"}` {
			t.Fatalf("节点摘要：%d %q", summary.status, summary.body)
		}
		for _, request := range [][3]string{
			{http.MethodGet, "/api/cluster/settings", ""}, {http.MethodPut, "/api/cluster/settings", `{"mode":"off"}`},
			{http.MethodPost, "/api/cluster/summary", ""}, {http.MethodGet, "/api/cluster/nodes", ""},
		} {
			passthrough(t, handler, request[0], request[1], request[2])
		}
		if calls := admin.called(); len(calls) != 1 || calls[0] != "summary" {
			t.Fatalf("节点只应调用摘要：%v", calls)
		}
	})
}

// fakeClusterFleet 为另外实现了 ClusterFleet 的多服务器管理接口替身（C3 起主控的实现）：记下逐项修改的请求与请求信息
type fakeClusterFleet struct {
	*fakeClusterAdmin
	full    ClusterSettingsFull
	result  any
	partial []ClusterSettingsUpdate
	metas   []ClusterRequestMeta
	// view 为查看节点的替身（cluster_nodeview_test.go）
	view fakeNodeView
}

func (fleet *fakeClusterFleet) ClusterSettingsFull(context.Context) (ClusterSettingsFull, error) {
	fleet.record("full")
	return fleet.full, fleet.err
}

func (fleet *fakeClusterFleet) UpdateClusterSettingsPartial(_ context.Context, update ClusterSettingsUpdate, meta ClusterRequestMeta) (any, error) {
	fleet.record("partial")
	fleet.mu.Lock()
	fleet.partial = append(fleet.partial, update)
	fleet.metas = append(fleet.metas, meta)
	fleet.mu.Unlock()
	return fleet.result, fleet.err
}

// TestClusterRequestMetaSecure 页面是否经 HTTPS 或本机打开：有 Origin 时按它（https，或主机为 127.0.0.1、::1、localhost）；没有 Origin
// 时按这一跳（TLS 或回环来源）。From 为 RemoteAddr 的主机部分
func TestClusterRequestMetaSecure(t *testing.T) {
	for _, test := range []struct {
		origin, remote string
		secure         bool
	}{
		{origin: "https://example.com", remote: "127.0.0.1:5", secure: true},
		{origin: "https://example.com:8443", remote: "example.com:5", secure: true},
		{origin: "http://127.0.0.1:2048", remote: "127.0.0.1:5", secure: true},
		{origin: "http://[::1]:2048", remote: "127.0.0.1:5", secure: true},
		{origin: "http://localhost:2048", remote: "127.0.0.1:5", secure: true},
		{origin: "http://LOCALHOST", remote: "127.0.0.1:5", secure: true},
		{origin: "http://example.com", remote: "127.0.0.1:5", secure: false},
		{origin: "http://example.com:2048", remote: "127.0.0.1:5", secure: false},
		{origin: "null", remote: "127.0.0.1:5", secure: false},
		{origin: "http://127.0.0.1.example.com", remote: "127.0.0.1:5", secure: false},
		{remote: "127.0.0.1:5", secure: true},
		{remote: "[::1]:5", secure: true},
		{remote: "example.com:5", secure: false},
	} {
		request := httptest.NewRequest(http.MethodPut, "/api/cluster/settings", nil)
		request.RemoteAddr = test.remote
		if test.origin != "" {
			request.Header.Set("Origin", test.origin)
		}
		meta := clusterRequestMeta(request)
		wantFrom := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSuffix(test.remote, ":5"), "["), "]")
		if meta.Secure != test.secure || meta.From != wantFrom {
			t.Fatalf("Origin %q RemoteAddr %q：%+v，期望 secure=%t from=%s", test.origin, test.remote, meta, test.secure, wantFrom)
		}
	}
	request := httptest.NewRequest(http.MethodPut, "https://example.com/api/cluster/settings", nil)
	request.RemoteAddr = "example.com:5"
	if !request.TLS.HandshakeComplete || !clusterRequestMeta(request).Secure {
		t.Fatal("没有 Origin、这一跳是 TLS 时应判为安全")
	}
}

// TestClusterSettingsFleetOptional 多服务器管理接口没有另外实现 ClusterFleet（C2 的替身）时，GET/PUT /api/cluster/settings 与 C2 逐字节
// 相同；实现了时 GET 回答全部设置（from_environment 没有时写 []），PUT 按逐项修改解码、带上请求信息，回答方法返回的值；集群模式关闭时
// 两种实现都纯透传
func TestClusterSettingsFleetOptional(t *testing.T) {
	control := clusterTestControl()
	c2 := &fakeClusterAdmin{mode: "controller", settings: ClusterSettingsDTO{Mode: "controller"}}
	handler := clusterControl(c2, control, nil)
	if got := clusterServe(handler, http.MethodGet, "/api/cluster/settings", "", nil); got.status != http.StatusOK ||
		string(got.body) != `{"mode":"controller"}`+"\n" {
		t.Fatalf("C2 的读设置：%d %q", got.status, got.body)
	}
	if got := clusterServe(handler, http.MethodPut, "/api/cluster/settings", `{"mode":"off","browser_nice":7}`, nil); got.status != http.StatusOK ||
		string(got.body) != `{"mode":"off"}`+"\n" || len(c2.updates) != 1 || c2.updates[0] != (ClusterSettingsDTO{Mode: "off"}) {
		t.Fatalf("C2 的改设置：%d %q %v", got.status, got.body, c2.updates)
	}

	fleet := &fakeClusterFleet{
		fakeClusterAdmin: &fakeClusterAdmin{mode: "controller"},
		full:             ClusterSettingsFull{Mode: "controller", BrowsersPerCore: 3, BrowserMemGB: 0.9, MemReserveGB: 6, BrowserNice: 5},
	}
	handler = clusterControl(fleet, control, nil)
	want := `{"mode":"controller","browsers_per_core":3,"browser_mem_gb":0.9,"mem_reserve_gb":6,"browser_nice":5,"from_environment":[],` +
		`"public_key":"","fingerprint":"","mode_invalid_in_file":false}` + "\n"
	if got := clusterServe(handler, http.MethodGet, "/api/cluster/settings", "", nil); got.status != http.StatusOK || string(got.body) != want {
		t.Fatalf("读全部设置：%d %q", got.status, got.body)
	}
	fleet.result = fleet.full
	request := httptest.NewRequest(http.MethodPut, "/api/cluster/settings", strings.NewReader(`{"browser_nice":7,"browser_mem_gb":1.5}`))
	request.RemoteAddr = "example.com:5"
	request.Header.Set("Origin", "https://example.com")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || recorder.Body.String() != want || len(fleet.partial) != 1 {
		t.Fatalf("逐项修改：%d %q", recorder.Code, recorder.Body.String())
	}
	update := fleet.partial[0]
	if update.Mode != nil || update.BrowsersPerCore != nil || update.MemReserveGB != nil || update.BrowserNice == nil || *update.BrowserNice != 7 ||
		update.BrowserMemGB == nil || *update.BrowserMemGB != 1.5 || !fleet.metas[0].Secure || fleet.metas[0].From != "example.com" {
		t.Fatalf("逐项修改的请求 = %+v，请求信息 %+v", update, fleet.metas[0])
	}
	fleet.result = ClusterSettingsDTO{Mode: "off"}
	if got := clusterServe(handler, http.MethodPut, "/api/cluster/settings", `{"mode":"off"}`, nil); got.status != http.StatusOK ||
		string(got.body) != `{"mode":"off"}`+"\n" || *fleet.partial[1].Mode != "off" {
		t.Fatalf("关闭主控模式：%d %q", got.status, got.body)
	}
	if got := clusterServe(handler, http.MethodPut, "/api/cluster/settings", `{"browser_nice":"7"}`, nil); got.status != http.StatusBadRequest ||
		!strings.Contains(string(got.body), `"code":"invalid_request"`) || len(fleet.partial) != 2 {
		t.Fatalf("类型不对时 400 invalid_request、不调用方法：%d %q", got.status, got.body)
	}
	fleet.err = clusterTestError{}
	if got := clusterServe(handler, http.MethodGet, "/api/cluster/settings", "", nil); got.status != http.StatusConflict ||
		!strings.Contains(string(got.body), `"code":"cluster_test"`) {
		t.Fatalf("方法出错：%d %q", got.status, got.body)
	}
	if calls := fleet.called(); slices.Contains(calls, "settings") || slices.Contains(calls, "update") {
		t.Fatalf("实现了 ClusterFleet 时不应再调用 C2 的方法：%v", calls)
	}

	fleet.mode, fleet.err = "off", nil
	for _, request := range clusterTestRequests() {
		got := clusterServe(clusterControl(fleet, control, nil), request[0], request[1], request[2], nil)
		if want := clusterServe(control, request[0], request[1], request[2], nil); !got.equal(want) {
			t.Fatalf("集群模式关闭时 %s %s 应纯透传：%d %q", request[0], request[1], got.status, got.body)
		}
	}
	if calls := fleet.called(); len(calls) != 4 {
		t.Fatalf("集群模式关闭时不应再调用：%v", calls)
	}
}
