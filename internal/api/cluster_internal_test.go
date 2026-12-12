package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// clusterInternalTestToken 为测试的节点令牌（运行时生成，不写成字面量）
var clusterInternalTestToken = strings.Repeat("ab", 32)

// clusterInternalTestService 为记录调用的节点内部接口实现：err 不为 nil 时两个方法都返回它
type clusterInternalTestService struct {
	statusCalls, claimCalls int
	probe                   cluster.StatusRequest
	claim                   cluster.Claim
	err                     error
}

func (service *clusterInternalTestService) ClusterStatus(_ context.Context, probe cluster.StatusRequest) (cluster.NodeStatus, error) {
	service.statusCalls++
	service.probe = probe
	if service.err != nil {
		return cluster.NodeStatus{}, service.err
	}
	return cluster.NodeStatus{NodeID: "n-0a1b", ClusterProto: cluster.ProtoVersion(), State: cluster.NodeStateInert, InertReason: "unclaimed"}, nil
}

func (service *clusterInternalTestService) ClusterClaim(_ context.Context, claim cluster.Claim) (cluster.ClaimResult, error) {
	service.claimCalls++
	service.claim = claim
	if service.err != nil {
		return cluster.ClaimResult{}, service.err
	}
	return cluster.ClaimResult{NodeID: "n-0a1b", State: cluster.NodeStateClaimed, AssignVersion: claim.AssignVersion}, nil
}

// clusterInternalTestError 为带状态码与代码的错误（同 app 的 adminOperationError）
type clusterInternalTestError struct {
	status  int
	code    string
	message string
}

func (err *clusterInternalTestError) Error() string     { return err.message }
func (err *clusterInternalTestError) HTTPStatus() int   { return err.status }
func (err *clusterInternalTestError) ErrorCode() string { return err.code }

// clusterInternalRequest 向节点内部接口发一次请求：remote 为来源地址，token 不为空时带 X-Cluster-Token
func clusterInternalRequest(handler http.Handler, method, path, remote, token, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if remote != "" {
		request.RemoteAddr = remote
	}
	if token != "" {
		request.Header.Set(ClusterTokenHeader, token)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// assertClusterInternalError 断言错误响应：状态码、{"error":{"code","message"}} 与 Cache-Control: no-store
func assertClusterInternalError(t *testing.T, recorder *httptest.ResponseRecorder, status int, code string) string {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("状态码 %d，应为 %d：%s", recorder.Code, status, recorder.Body.String())
	}
	if recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("应带 Cache-Control: no-store：%v", recorder.Header())
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || body.Error.Code != code || body.Error.Message == "" {
		t.Fatalf("错误正文应为 code=%s：%s（%v）", code, recorder.Body.String(), err)
	}
	return body.Error.Message
}

// TestClusterInternalAuth 节点内部接口先看来源（不是回环地址时 403，不看令牌、不算令牌不符），再按常数时间比较令牌（没有、不符、长度
// 不同、节点没有令牌时 401，每次以来源 IP 调用 rejected 一次），对上才路由；令牌从不出现在任何响应里，每个响应都带 no-store
func TestClusterInternalAuth(t *testing.T) {
	service := &clusterInternalTestService{}
	var rejected []string
	token := clusterInternalTestToken
	handler := ClusterInternalHandler(service, func() string { return token }, func(remote string) { rejected = append(rejected, remote) })
	var responses []*httptest.ResponseRecorder
	check := func(recorder *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		responses = append(responses, recorder)
		return recorder
	}

	// 不是回环地址：即使令牌对也 403，不调用 rejected
	for _, remote := range []string{"192.0.2.1:1234", "[2001:db8::1]:1234", "not-an-address"} {
		recorder := check(clusterInternalRequest(handler, http.MethodGet, "/internal/cluster/v1/status", remote, token, ""))
		assertClusterInternalError(t, recorder, http.StatusForbidden, "cluster_loopback_only")
	}
	recorder := check(clusterInternalRequest(handler, http.MethodGet, "/internal/cluster/v1/status", "192.0.2.1:1234", "", ""))
	assertClusterInternalError(t, recorder, http.StatusForbidden, "cluster_loopback_only")
	if len(rejected) != 0 || service.statusCalls != 0 {
		t.Fatalf("来源不是回环地址时不看令牌：rejected=%v 调用=%d", rejected, service.statusCalls)
	}

	// 回环地址：没有、不符、长度不同的令牌 401，各调用 rejected 一次（来源 IP，不带端口）
	for _, test := range []struct{ remote, token, host string }{
		{"127.0.0.1:5000", "", "127.0.0.1"},
		{"127.0.0.1:5000", strings.Repeat("cd", 32), "127.0.0.1"},
		{"[::1]:5000", token[:62], "::1"},
		{"127.0.0.1:5000", token + "00", "127.0.0.1"},
	} {
		before := len(rejected)
		recorder := check(clusterInternalRequest(handler, http.MethodPost, "/internal/cluster/v1/claim", test.remote, test.token, "{}"))
		assertClusterInternalError(t, recorder, http.StatusUnauthorized, "cluster_token_invalid")
		if len(rejected) != before+1 || rejected[before] != test.host {
			t.Fatalf("令牌不符时 rejected 应以 %s 调用一次：%v", test.host, rejected)
		}
	}
	if service.claimCalls != 0 {
		t.Fatalf("令牌不符时不应调用认领：%d", service.claimCalls)
	}

	// 令牌对上：200
	recorder = check(clusterInternalRequest(handler, http.MethodGet, "/internal/cluster/v1/status", "127.0.0.1:5000", token, ""))
	if recorder.Code != http.StatusOK || service.statusCalls != 1 || recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("令牌对上应 200：%d %v %s", recorder.Code, recorder.Header(), recorder.Body.String())
	}
	recorder = check(clusterInternalRequest(handler, http.MethodGet, "/internal/cluster/v1/status", "[::1]:5000", token, ""))
	if recorder.Code != http.StatusOK {
		t.Fatalf("IPv6 回环地址应 200：%d", recorder.Code)
	}

	// 节点没有令牌（空串）：一律 401，空的请求头也不认
	empty := ClusterInternalHandler(service, func() string { return "" }, nil)
	for _, header := range []string{"", token} {
		recorder := check(clusterInternalRequest(empty, http.MethodGet, "/internal/cluster/v1/status", "127.0.0.1:5000", header, ""))
		assertClusterInternalError(t, recorder, http.StatusUnauthorized, "cluster_token_invalid")
	}

	for _, recorder := range responses {
		if strings.Contains(recorder.Body.String(), token) || strings.Contains(recorder.Body.String(), token[:16]) {
			t.Fatalf("响应正文带了令牌：%s", recorder.Body.String())
		}
		for name, values := range recorder.Header() {
			for _, value := range values {
				if strings.Contains(value, token[:16]) {
					t.Fatalf("响应头 %s 带了令牌", name)
				}
			}
		}
	}
}

// TestClusterInternalRoutes 路由：GET 与 POST status（POST 正文可选，写了的字段交给节点校验）、POST claim；没有的路径与方法 404（JSON）；
// 正文过大 413、不是 JSON 400；节点返回的错误按它的状态码与代码写出，没有状态码的为 500 internal；成功的列表写成 []
func TestClusterInternalRoutes(t *testing.T) {
	service := &clusterInternalTestService{}
	token := clusterInternalTestToken
	handler := ClusterInternalHandler(service, func() string { return token }, nil)
	do := func(method, path, body string) *httptest.ResponseRecorder {
		return clusterInternalRequest(handler, method, path, "127.0.0.1:5000", token, body)
	}

	recorder := do(http.MethodGet, "/internal/cluster/v1/status", "")
	var status map[string]any
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &status) != nil || status["node_id"] != "n-0a1b" ||
		status["staged"] == nil || recorder.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("GET status：%d %s", recorder.Code, recorder.Body.String())
	}
	for _, body := range []string{"", "  \n"} {
		service.probe = cluster.StatusRequest{ControllerID: "stale"}
		if recorder := do(http.MethodPost, "/internal/cluster/v1/status", body); recorder.Code != http.StatusOK ||
			service.probe != (cluster.StatusRequest{}) {
			t.Fatalf("POST status 没有正文：%d %+v", recorder.Code, service.probe)
		}
	}
	probe := `{"controller_id":"c-0123456789abcdef","cluster_proto":"1.0","future":1}`
	if recorder := do(http.MethodPost, "/internal/cluster/v1/status", probe); recorder.Code != http.StatusOK ||
		service.probe != (cluster.StatusRequest{ControllerID: "c-0123456789abcdef", ClusterProto: "1.0"}) {
		t.Fatalf("POST status 带正文：%d %+v", recorder.Code, service.probe)
	}

	// 节点的错误：主控 ID 不符 409 原样写出
	service.err = &clusterInternalTestError{status: http.StatusConflict, code: "controller_mismatch", message: "集群：认领来自另一个主控"}
	message := assertClusterInternalError(t, do(http.MethodPost, "/internal/cluster/v1/status", `{"controller_id":"c-ffffffffffffffff"}`),
		http.StatusConflict, "controller_mismatch")
	if message != "集群：认领来自另一个主控" {
		t.Fatalf("文案应为节点的错误本身：%q", message)
	}
	service.err = errors.New("别的错误")
	assertClusterInternalError(t, do(http.MethodPost, "/internal/cluster/v1/claim", `{}`), http.StatusInternalServerError, "internal")
	service.err = nil

	// 认领：正文交给节点，回答的列表写成 []
	claimBody := `{"controller_id":"c-0123456789abcdef","cluster_proto":"1.0","assign_version":3,` +
		`"accounts":[{"id":"a@example.com","epoch":2}],"owned_ports":[20001],"spare_ports":[],"settings_digest":"x"}`
	recorder = do(http.MethodPost, "/internal/cluster/v1/claim", claimBody)
	var result map[string]any
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &result) != nil || result["state"] != "claimed" {
		t.Fatalf("POST claim：%d %s", recorder.Code, recorder.Body.String())
	}
	for _, key := range []string{"kept", "staled", "ahead", "missing", "recovered", "discarded", "unowned", "staged"} {
		if list, ok := result[key].([]any); !ok || len(list) != 0 {
			t.Fatalf("%s 应为 []：%s", key, recorder.Body.String())
		}
	}
	if service.claim.AssignVersion != 3 || len(service.claim.Accounts) != 1 || service.claim.Accounts[0].Epoch != 2 ||
		service.claim.OwnedPorts[0] != 20001 {
		t.Fatalf("认领的正文没有原样交给节点：%+v", service.claim)
	}

	// 不是 JSON、正文过大
	calls := service.claimCalls
	assertClusterInternalError(t, do(http.MethodPost, "/internal/cluster/v1/claim", `{"assign_version":`), http.StatusBadRequest, "invalid_request")
	assertClusterInternalError(t, do(http.MethodPost, "/internal/cluster/v1/claim", ""), http.StatusBadRequest, "invalid_request")
	assertClusterInternalError(t, do(http.MethodPost, "/internal/cluster/v1/claim", `{} {}`), http.StatusBadRequest, "invalid_request")
	big := `{"settings_digest":"` + strings.Repeat("x", 16<<20) + `"}`
	assertClusterInternalError(t, do(http.MethodPost, "/internal/cluster/v1/claim", big), http.StatusRequestEntityTooLarge, "request_too_large")
	assertClusterInternalError(t, do(http.MethodPost, "/internal/cluster/v1/status", `{"controller_id":"`+strings.Repeat("x", 64<<10)+`"}`),
		http.StatusRequestEntityTooLarge, "request_too_large")
	if service.claimCalls != calls {
		t.Fatal("正文不对时不应调用认领")
	}
	// 刚好在上限以内的正文照常解析
	fits := `{"settings_digest":"` + strings.Repeat("x", 16<<20-len(`{"settings_digest":""}`)) + `"}`
	if recorder := do(http.MethodPost, "/internal/cluster/v1/claim", fits); recorder.Code != http.StatusOK {
		t.Fatalf("上限以内的正文应照常处理：%d", recorder.Code)
	}

	// 没有的路径与方法：404 JSON
	for _, request := range [][2]string{
		{http.MethodGet, "/internal/cluster/v1/claim"}, {http.MethodPut, "/internal/cluster/v1/status"},
		{http.MethodDelete, "/internal/cluster/v1/status"}, {http.MethodPost, "/internal/cluster/v1/accounts/detach"},
		{http.MethodGet, "/internal/cluster/v1/accounts/bundle?id=a@example.com&epoch=1"}, {http.MethodPost, "/internal/cluster/v1/owner"},
		{http.MethodGet, "/internal/cluster/v1/"}, {http.MethodGet, "/internal/cluster/v1/status/extra"},
	} {
		assertClusterInternalError(t, do(request[0], request[1], ""), http.StatusNotFound, "not_found")
	}
}

// clusterSettingsTestService 为另外实现 ClusterNodeSettingsService 的节点内部接口：记下收到的设置，err 不为 nil 时返回它
type clusterSettingsTestService struct {
	clusterInternalTestService
	settingsCalls int
	settings      cluster.NodeSettings
	settingsErr   error
}

func (service *clusterSettingsTestService) ClusterNodeSettings(_ context.Context, settings cluster.NodeSettings) (cluster.NodeSettingsResult, error) {
	service.settingsCalls++
	service.settings = settings
	if service.settingsErr != nil {
		return cluster.NodeSettingsResult{}, service.settingsErr
	}
	return cluster.NodeSettingsResult{Applied: true, BrowserNice: settings.BrowserNice}, nil
}

// TestClusterInternalNodeSettings 节点内部接口 node-settings（C3）：实现了 ClusterNodeSettingsService 时 POST 正文交给它、回答原样写出；
// 令牌不对时 401（先于读正文，不调用）；正文必填（空的 400）、不是 JSON 400、超过 64 KiB 413；节点的错误按它的状态码写出；GET 404；
// 没有实现时 POST 也是 404 not_found（与没有这个路由相同）
func TestClusterInternalNodeSettings(t *testing.T) {
	const path = "/internal/cluster/v1/node-settings"
	token := clusterInternalTestToken
	service := &clusterSettingsTestService{}
	handler := ClusterInternalHandler(service, func() string { return token }, nil)
	do := func(method, header, body string) *httptest.ResponseRecorder {
		return clusterInternalRequest(handler, method, path, "127.0.0.1:5000", header, body)
	}

	assertClusterInternalError(t, do(http.MethodPost, strings.Repeat("cd", 32), `{`), http.StatusUnauthorized, "cluster_token_invalid")
	recorder := do(http.MethodPost, token, `{"browser_nice":7,"future":1}`)
	if recorder.Code != http.StatusOK || strings.TrimSpace(recorder.Body.String()) != `{"applied":true,"browser_nice":7}` ||
		service.settings.BrowserNice == nil || *service.settings.BrowserNice != 7 || recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("POST node-settings：%d %s", recorder.Code, recorder.Body.String())
	}
	calls := service.settingsCalls
	assertClusterInternalError(t, do(http.MethodPost, token, ""), http.StatusBadRequest, "invalid_request")
	assertClusterInternalError(t, do(http.MethodPost, token, `{"browser_nice":`), http.StatusBadRequest, "invalid_request")
	assertClusterInternalError(t, do(http.MethodPost, token, `{"browser_nice":"`+strings.Repeat("x", 64<<10)+`"}`),
		http.StatusRequestEntityTooLarge, "request_too_large")
	assertClusterInternalError(t, do(http.MethodGet, token, ""), http.StatusNotFound, "not_found")
	if service.settingsCalls != calls {
		t.Fatal("正文不对与 GET 时不应调用节点")
	}
	service.settingsErr = &clusterInternalTestError{status: http.StatusBadRequest, code: "invalid_request", message: "browser_nice 必须是 0 到 19 的整数"}
	if message := assertClusterInternalError(t, do(http.MethodPost, token, `{"browser_nice":20}`), http.StatusBadRequest, "invalid_request"); message != "browser_nice 必须是 0 到 19 的整数" {
		t.Fatalf("节点的错误应原样写出：%q", message)
	}

	plain := ClusterInternalHandler(&clusterInternalTestService{}, func() string { return token }, nil)
	got := clusterInternalRequest(plain, http.MethodPost, path, "127.0.0.1:5000", token, `{"browser_nice":7}`)
	unknown := clusterInternalRequest(plain, http.MethodPost, "/internal/cluster/v1/does-not-exist", "127.0.0.1:5000", token, `{"browser_nice":7}`)
	assertClusterInternalError(t, got, http.StatusNotFound, "not_found")
	if got.Body.String() != unknown.Body.String() {
		t.Fatalf("没有实现时应与不存在的路径相同：%s / %s", got.Body.String(), unknown.Body.String())
	}
}
