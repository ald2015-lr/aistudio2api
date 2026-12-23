package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"
)

// 查看节点（cluster_nodeview.go，规格测试 8.1–8.8）：目标为 127.0.0.1 上测试自己起的 HTTP 服务，记下收到的请求；要看流式与 1xx 的
// 测试另在 127.0.0.1 上起主控一侧的服务，用真的 HTTP 客户端读

// fakeNodeView 为多服务器管理接口替身里查看节点的部分：按节点 ID 给目标（没有时 err），记下要过的节点与审计
type fakeNodeView struct {
	mu      sync.Mutex
	targets map[string]ClusterNodeTarget
	err     error
	// auditErr 不为 nil 时要不到写审计的函数（主控模式刚关闭）
	auditErr error
	asked    []string
	audits   []ClusterNodeViewEntry
	metas    []ClusterRequestMeta
}

func (fleet *fakeClusterFleet) ClusterNodeViewTarget(id string) (ClusterNodeTarget, error) {
	view := &fleet.view
	view.mu.Lock()
	defer view.mu.Unlock()
	view.asked = append(view.asked, id)
	if target, ok := view.targets[id]; ok {
		return target, nil
	}
	if view.err != nil {
		return ClusterNodeTarget{}, view.err
	}
	return ClusterNodeTarget{}, nodeViewTestError{http.StatusNotFound, "cluster_node_unknown", "集群：没有这个节点"}
}

func (fleet *fakeClusterFleet) ClusterNodeViewAuditor() (func(ClusterNodeViewEntry, ClusterRequestMeta), error) {
	view := &fleet.view
	view.mu.Lock()
	defer view.mu.Unlock()
	if view.auditErr != nil {
		return nil, view.auditErr
	}
	return func(entry ClusterNodeViewEntry, meta ClusterRequestMeta) {
		view.mu.Lock()
		defer view.mu.Unlock()
		view.audits = append(view.audits, entry)
		view.metas = append(view.metas, meta)
	}, nil
}

// takeAudits 取走记下的审计
func (view *fakeNodeView) takeAudits() []ClusterNodeViewEntry {
	view.mu.Lock()
	defer view.mu.Unlock()
	audits := view.audits
	view.audits, view.metas = nil, nil
	return audits
}

// nodeViewTestError 为带状态码与错误码的错误
type nodeViewTestError struct {
	status        int
	code, message string
}

func (e nodeViewTestError) Error() string     { return e.message }
func (e nodeViewTestError) HTTPStatus() int   { return e.status }
func (e nodeViewTestError) ErrorCode() string { return e.code }

// nodeViewUpstreamRequest 为节点收到的一次请求
type nodeViewUpstreamRequest struct {
	method, host, path, query, body string
	header, trailer                 http.Header
}

const nodeViewTestID = "n-0a1b"

// nodeViewEnv 为查看节点的测试环境：节点（upstream，answer 为它的回答，nil 时 200 {"ok":true}）、替身与节点的管理令牌
type nodeViewEnv struct {
	t        *testing.T
	fleet    *fakeClusterFleet
	token    string
	upstream *httptest.Server

	mu       sync.Mutex
	answer   http.HandlerFunc
	requests []nodeViewUpstreamRequest
	// authFailures 为 OnAuthFailure 的调用次数
	authFailures int
}

func newNodeViewEnv(t *testing.T) *nodeViewEnv {
	t.Helper()
	env := &nodeViewEnv{t: t, token: strings.Repeat("ab12", 16)}
	env.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		env.mu.Lock()
		env.requests = append(env.requests, nodeViewUpstreamRequest{method: r.Method, host: r.Host, path: r.URL.EscapedPath(),
			query: r.URL.RawQuery, body: string(body), header: r.Header.Clone(), trailer: r.Trailer.Clone()})
		answer := env.answer
		env.mu.Unlock()
		if answer == nil {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		answer(w, r)
	}))
	t.Cleanup(env.upstream.Close)
	base, err := url.Parse(env.upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	env.fleet = &fakeClusterFleet{fakeClusterAdmin: &fakeClusterAdmin{mode: "controller"}}
	env.fleet.view.targets = map[string]ClusterNodeTarget{nodeViewTestID: {
		Name: "n1", BaseURL: base, Transport: env.upstream.Client().Transport, AdminToken: env.token,
		OnAuthFailure: func() {
			env.mu.Lock()
			env.authFailures++
			env.mu.Unlock()
		},
	}}
	return env
}

// respond 换掉节点的回答
func (env *nodeViewEnv) respond(answer http.HandlerFunc) {
	env.mu.Lock()
	defer env.mu.Unlock()
	env.answer = answer
}

// taken 取走节点收到的请求
func (env *nodeViewEnv) taken() []nodeViewUpstreamRequest {
	env.mu.Lock()
	defer env.mu.Unlock()
	requests := env.requests
	env.requests = nil
	return requests
}

// setTarget 改转发的目标
func (env *nodeViewEnv) setTarget(change func(target *ClusterNodeTarget)) {
	target := env.fleet.view.targets[nodeViewTestID]
	change(&target)
	env.fleet.view.targets[nodeViewTestID] = target
}

// setTransport 换掉到节点的连接
func (env *nodeViewEnv) setTransport(transport http.RoundTripper) {
	env.setTarget(func(target *ClusterNodeTarget) { target.Transport = transport })
}

// localControl 为主控自己的管理接口替身：任何请求都回 {"local":"<方法> <路径>"}
func localControl() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"local": r.Method + " " + r.URL.Path})
	})
}

// viewHeader 为选择测试节点的请求头
func viewHeader() map[string]string {
	return map[string]string{ClusterNodeHeader: nodeViewTestID, "Content-Type": "application/json"}
}

// responseCode 返回错误回答里的错误码与说明
func responseCode(t *testing.T, response clusterTestResponse) (code, message string) {
	t.Helper()
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal(response.body, &body); err != nil {
		t.Fatalf("正文不是 JSON：%q", response.body)
	}
	return body.Error.Code, body.Error.Message
}

// nodeViewMatrixRow 为规格附录 D 的一行：pattern 为注册的模式，path 为空时按 pattern 填上取值
type nodeViewMatrixRow struct {
	pattern string
	rule    nodeViewRule
	path    string
}

// nodeViewMatrix 为规格附录 D（与产品代码里的 nodeViewRoutes 分开写，两边对不上就失败）
func nodeViewMatrix() []nodeViewMatrixRow {
	var rows []nodeViewMatrixRow
	add := func(rule nodeViewRule, patterns ...string) {
		for _, pattern := range patterns {
			rows = append(rows, nodeViewMatrixRow{pattern: pattern, rule: rule})
		}
	}
	// 只读
	add(nodeViewForward, "GET /api/status", "GET /api/models", "GET /api/accounts", "GET /api/accounts/permission-denied",
		"GET /api/accounts/auth-records", "GET /api/studio-keys", "GET /api/onboarding", "GET /api/cooldowns", "GET /api/requests",
		"GET /api/requests/{id}/body", "GET /api/usage", "GET /api/usage/records", "GET /api/usage/records.csv", "GET /api/quota/overview",
		"GET /api/events", "GET /api/debug/perf", "GET /api/debug/duplicates", "GET /api/debug/traces", "GET /api/debug/traces/{name}",
		"GET /api/debug/goroutines")
	add(nodeViewForwardConfig, "GET /api/config")
	// 账户操作（plan-limits/clear 为 main ea290bf 加的）
	add(nodeViewForward, "PUT /api/accounts/{id}", "POST /api/accounts/{id}/login", "POST /api/accounts/{id}/verify",
		"POST /api/accounts/bulk-enable", "POST /api/accounts/permission-denied/clear", "POST /api/accounts/org-disabled/clear",
		"POST /api/accounts/plan-limits/clear", "POST /api/accounts/auth-records/clear", "POST /api/accounts/proxy/follow-default",
		"PUT /api/onboarding", "POST /api/onboarding/queue-disabled", "POST /api/requests/{id}/cancel", "DELETE /api/logs",
		"POST /api/egress/{id}/withdraw", "POST /api/egress/{id}/resume", "POST /api/proxy/test", "POST /api/proxy/pool/check")
	// IP 池
	add(nodeViewForward, "POST /api/proxy/pool/fixed/rebalance", "POST /api/proxy/pool/fixed/ports/{port}/reassign",
		"POST /api/proxy/pool/fixed/ports/{port}/restore", "POST /api/proxy/pool/fixed/auto/resume",
		"POST /api/proxy/pool/fixed/accounts/{id}/rotate")
	// Studio Key、服务启停、排查记录
	add(nodeViewForward, "POST /api/studio-keys/fetch", "POST /api/studio-keys/stop", "POST /api/studio-keys/clear",
		"POST /api/studio-keys/{id}/reveal", "POST /api/studio-keys/export", "POST /api/control/start", "POST /api/control/stop",
		"POST /api/control/restart", "DELETE /api/debug/traces")
	add(nodeViewReadonly, "PUT /api/config")
	add(nodeViewPending, "POST /api/accounts", "GET /api/accounts/import/chrome", "POST /api/accounts/import/chrome",
		"DELETE /api/accounts/{id}", "POST /api/accounts/bulk-delete")
	add(nodeViewLocal, "GET /api/vault", "POST /api/vault/profiles/reveal", "PUT /api/vault/families/{id}", "GET /api/cluster/summary",
		"GET /api/cluster/nodes", "POST /api/cluster/settings/sync")
	// 没有列出的：路径、方法不对、比白名单里多一段
	add(nodeViewUnsupported, "GET /api/nothing", "PATCH /api/accounts/{id}", "POST /api/status", "GET /api/accounts/{id}/export",
		"GET /api/cluster", "GET /api/")
	return rows
}

// request 返回这一行的方法与路径
func (row nodeViewMatrixRow) request() (method, path string) {
	method, path, _ = strings.Cut(row.pattern, " ")
	if row.path != "" {
		return method, row.path
	}
	return method, strings.NewReplacer("{id}", "acc-1", "{port}", "10001", "{name}", "20261223-010203-ab12.json").Replace(path)
}

// TestNodeViewMatrix 附录 D 的每一行（规格测试 8.1）：转发的，节点收到同样的方法、路径与正文，带节点的管理令牌，回答原样送到；拒绝的
// 回对应的状态码与错误码，节点一个请求也收不到、也不问应用要目标；/api/cluster/* 与 /api/vault* 由主控自己处理。路径里转义的 /
// 原样转发（节点看到的仍是一段）。白名单与这张表一一对应
func TestNodeViewMatrix(t *testing.T) {
	env := newNodeViewEnv(t)
	handler := clusterControl(env.fleet, localControl(), nil)
	refusals := map[nodeViewRule]struct {
		status int
		code   string
	}{
		nodeViewReadonly:    {http.StatusConflict, "cluster_node_view_readonly"},
		nodeViewPending:     {http.StatusConflict, "cluster_feature_pending"},
		nodeViewUnsupported: {http.StatusNotFound, "cluster_node_view_unsupported"},
	}
	listed := 0
	rows := append(nodeViewMatrix(), nodeViewMatrixRow{pattern: "PUT /api/accounts/{id}", rule: nodeViewForward, path: "/api/accounts/a%2Fb%20c"})
	for _, row := range rows {
		method, path := row.request()
		body := ""
		if method != http.MethodGet {
			body = `{"row":"` + row.pattern + `"}`
		}
		env.fleet.view.asked = nil
		got := clusterServe(handler, method, path, body, viewHeader())
		requests := env.taken()
		if row.rule != nodeViewLocal && row.rule != nodeViewUnsupported && row.path == "" {
			listed++
			if nodeViewRoutes[row.pattern] != row.rule {
				t.Errorf("%s 在白名单里为 %d，附录 D 为 %d", row.pattern, nodeViewRoutes[row.pattern], row.rule)
			}
		}
		switch row.rule {
		case nodeViewForward, nodeViewForwardConfig:
			if got.status != http.StatusOK || strings.TrimSpace(string(got.body)) != `{"ok":true}` || len(requests) != 1 {
				t.Errorf("%s 应转发：%d %q，节点收到 %d 个请求", row.pattern, got.status, got.body, len(requests))
				continue
			}
			request := requests[0]
			if request.method != method || request.path != path || request.body != body || request.header.Get("X-Admin-Token") != env.token {
				t.Errorf("%s 节点收到的请求不对：%s %s %q", row.pattern, request.method, request.path, request.body)
			}
		case nodeViewLocal:
			if len(requests) != 0 || len(env.fleet.view.asked) != 0 || strings.Contains(string(got.body), "cluster_node_view") {
				t.Errorf("%s 应由主控自己处理：%d %q", row.pattern, got.status, got.body)
			}
			if strings.HasPrefix(path, "/api/vault") && !strings.Contains(string(got.body), `{"local":"`+method+" "+path+`"}`) {
				t.Errorf("%s 应交给原路由：%q", row.pattern, got.body)
			}
		default:
			want := refusals[row.rule]
			if code, _ := responseCode(t, got); got.status != want.status || code != want.code || len(requests) != 0 || len(env.fleet.view.asked) != 0 {
				t.Errorf("%s 应回 %d %s、不转发：%d %q，节点收到 %d 个请求", row.pattern, want.status, want.code, got.status, got.body, len(requests))
			}
		}
	}
	if listed != len(nodeViewRoutes) {
		t.Errorf("白名单有 %d 个接口，附录 D 的表有 %d 个", len(nodeViewRoutes), listed)
	}
}

// scanAdminRoutes 用 go/parser 在一个源文件里找 ServeMux 的注册（.Handle 与 .HandleFunc 的第一个参数），返回其中的管理接口（/api/ 下、写明
// 方法的）。参数按字符串常量求值（字面量、拼接、consts 里的常量，不看写在一行还是几行）。看不出取值的、/api/ 下不写方法的注册记进
// problems：这样的接口没法在白名单里逐个写明。整个 /api/ 前缀（交给管理链的那一条）除外
func scanAdminRoutes(file *ast.File, consts map[string]string) (routes, problems []string) {
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		function, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || function.Sel.Name != "Handle" && function.Sel.Name != "HandleFunc" {
			return true
		}
		pattern, ok := stringConstant(call.Args[0], consts)
		method, path, found := strings.Cut(pattern, " ")
		if !found {
			method, path = "", pattern
		}
		switch {
		case !ok:
			problems = append(problems, "看不出注册的路由："+types.ExprString(call.Args[0]))
		case !strings.HasPrefix(strings.TrimLeft(path, " \t"), "/api/") || pattern == "/api/":
		case method == "":
			problems = append(problems, "没有写方法："+pattern)
		default:
			routes = append(routes, pattern)
		}
		return true
	})
	return routes, problems
}

// stringConstant 按 consts 求字符串常量表达式的值（字面量、常量名、拼接与括号；别的认不出）
func stringConstant(expression ast.Expr, consts map[string]string) (string, bool) {
	switch value := expression.(type) {
	case *ast.BasicLit:
		text, err := strconv.Unquote(value.Value)
		return text, err == nil && value.Kind == token.STRING
	case *ast.Ident:
		text, ok := consts[value.Name]
		return text, ok
	case *ast.ParenExpr:
		return stringConstant(value.X, consts)
	case *ast.BinaryExpr:
		left, leftOK := stringConstant(value.X, consts)
		right, rightOK := stringConstant(value.Y, consts)
		return left + right, leftOK && rightOK && value.Op == token.ADD
	}
	return "", false
}

// fileConstants 把源文件里包一级的字符串常量加进 consts
func fileConstants(file *ast.File, consts map[string]string) {
	for _, declaration := range file.Decls {
		group, ok := declaration.(*ast.GenDecl)
		if !ok || group.Tok != token.CONST {
			continue
		}
		for _, spec := range group.Specs {
			values := spec.(*ast.ValueSpec)
			for index, value := range values.Values {
				if text, ok := stringConstant(value, consts); ok {
					consts[values.Names[index].Name] = text
				}
			}
		}
	}
}

// registeredAdminRoutes 返回目录里（测试文件除外）注册的管理接口；有看不出来或没有写方法的注册时测试失败（白名单自己的 ServeMux
// 除外：它按 nodeViewRoutes 逐个注册，只用来匹配）
func registeredAdminRoutes(t *testing.T, dir string) []string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	set := token.NewFileSet()
	files := make(map[string]*ast.File)
	consts := make(map[string]string)
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(set, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = file
		fileConstants(file, consts)
	}
	var routes []string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		found, problems := scanAdminRoutes(files[name], consts)
		routes = append(routes, found...)
		if filepath.Base(name) == "cluster_nodeview.go" {
			problems = slices.DeleteFunc(problems, func(problem string) bool { return problem == "看不出注册的路由：pattern" })
		}
		for _, problem := range problems {
			t.Errorf("%s：%s", filepath.Base(name), problem)
		}
	}
	return routes
}

// TestScanAdminRoutes 管理接口的扫描认得各种写法：同一行、换行、原样字符串、常量、拼接；/api/ 下没有写方法的与看不出取值的都报出来，
// 别的前缀不管
func TestScanAdminRoutes(t *testing.T) {
	const source = `package x

const prefix = "/api/"
const whole = "PUT " + (prefix + "constant")

func register(mux *http.ServeMux, name string) {
	mux.HandleFunc("GET /api/plain", nil)
	mux.HandleFunc(
		"POST /api/next-line", nil)
	mux.Handle(` + "`DELETE /api/raw/{id}`" + `, nil)
	mux.Handle(whole, nil)
	mux.Handle("GET "+prefix+"joined", nil)
	mux.HandleFunc("/api/no-method", nil)
	mux.HandleFunc("GET /api/"+name, nil)
	mux.Handle("/api/", nil)
	mux.Handle("GET /v1/models", nil)
	mux.Handle("/media/", nil)
	mux.Lookup("GET /api/other", nil)
}
`
	file, err := parser.ParseFile(token.NewFileSet(), "x.go", source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	consts := make(map[string]string)
	fileConstants(file, consts)
	routes, problems := scanAdminRoutes(file, consts)
	if want := []string{"GET /api/plain", "POST /api/next-line", "DELETE /api/raw/{id}", "PUT /api/constant",
		"GET /api/joined"}; !slices.Equal(routes, want) {
		t.Errorf("找到的接口 %q，期望 %q", routes, want)
	}
	if want := []string{"没有写方法：/api/no-method", `看不出注册的路由："GET /api/" + name`}; !slices.Equal(problems, want) {
		t.Errorf("报出的问题 %q，期望 %q", problems, want)
	}
}

// TestNodeViewMatrixCoversAllRoutes 每个注册的管理接口都在查看节点的白名单里（按模式逐字比较，不按能不能匹配：新的接口落进 {id} 这类
// 通配里也要另外写明）或属于主控自己的前缀，新加的接口要想清楚能不能对节点用（规格测试 8.2）；白名单里也没有已经不存在的接口
func TestNodeViewMatrixCoversAllRoutes(t *testing.T) {
	routes := registeredAdminRoutes(t, ".")
	if len(routes) < 70 {
		t.Fatalf("只找到 %d 个管理接口，扫描的写法对不上了", len(routes))
	}
	for _, route := range routes {
		_, path, _ := strings.Cut(route, " ")
		if strings.HasPrefix(path, clusterPathPrefix) || strings.HasPrefix(path, clusterVaultPrefix) {
			continue
		}
		if nodeViewRoutes[route] == nodeViewUnsupported {
			t.Errorf("%s 没有写进 nodeViewRoutes：想清楚查看节点时转发、拒绝还是只在主控上", route)
		}
	}
	for route := range nodeViewRoutes {
		if !slices.Contains(routes, route) {
			t.Errorf("白名单里的 %s 没有注册", route)
		}
	}
}

// headerNames 返回响应头的名字（排序）
func headerNames(header http.Header) []string {
	names := make([]string, 0, len(header))
	for name := range header {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// TestNodeViewHeaderHygiene 请求头与响应头都只过白名单（规格测试 8.3，经 NewHandler 的完整管理链）：主控的登录（Cookie、令牌、Basic
// 密码、admin_token 参数）、来源与转发头、选择节点的头与参数、trailer 的名字都不到节点，Host 为节点自己的地址，其余查询参数照带；节点的
// Set-Cookie、X-Cluster-Retryable、Content-Length、CSP 等不到浏览器；Content-Type 只认四种，CSV 一律按附件下载，禁止缓存、CSP 沙箱与 nosniff 总在
func TestNodeViewHeaderHygiene(t *testing.T) {
	const adminToken = "controller-admin-token"
	env := newNodeViewEnv(t)
	handler := NewHandler(&poolRecordingService{}, Config{APIKey: "sk-test", AdminToken: adminToken, Cluster: env.fleet})
	request := map[string]string{
		"Cookie": AdminTokenCookie + "=" + adminToken, "Origin": "http://example.com", "Referer": "http://example.com/",
		"Authorization": "Basic dXNlcjpwdw==", "X-Admin-Token": adminToken, "Sec-Fetch-Site": "same-origin", "X-Forwarded-For": "192.0.2.9",
		"X-Forwarded-Host": "example.com", "Forwarded": "for=192.0.2.9", "X-Real-Ip": "192.0.2.9", "X-Cluster-Token": "tt",
		ClusterNodeHeader: nodeViewTestID, "Content-Type": "application/json", "Accept": "text/event-stream", "Last-Event-Id": "7",
		"User-Agent": "test-browser", "Te": "trailers", "Connection": "Upgrade", "Upgrade": "websocket", "Accept-Language": "zh-CN",
	}
	target := "/api/proxy/test?admin_token=" + adminToken + "&cluster_node=" + nodeViewTestID + "&x=1"
	if got := clusterServe(handler, http.MethodPost, target, `{"a":1}`, request); got.status != http.StatusOK {
		t.Fatalf("转发：%d %q", got.status, got.body)
	}
	seen := env.taken()[0]
	// Accept-Encoding 与 Content-Length 是到节点的 HTTP 传输自己加的
	if want := []string{"Accept", "Accept-Encoding", "Content-Length", "Content-Type", "Last-Event-Id", "X-Admin-Token"}; !slices.Equal(
		headerNames(seen.header), want) {
		t.Fatalf("节点收到的请求头：%v，期望 %v", headerNames(seen.header), want)
	}
	if target := env.fleet.view.targets[nodeViewTestID].BaseURL.Host; seen.host != target {
		t.Fatalf("节点收到的 Host 应为它自己的地址 %s，不是主控的：%q", target, seen.host)
	}
	if seen.header.Get("X-Admin-Token") != env.token || seen.header.Get("Accept") != "text/event-stream" ||
		seen.header.Get("Last-Event-Id") != "7" || seen.header.Get("Accept-Encoding") != "gzip" || seen.query != "x=1" || seen.body != `{"a":1}` {
		t.Fatalf("节点收到的请求：%+v", seen)
	}

	// 只用查询参数选择节点（事件流与下载链接）
	noHeader := map[string]string{"X-Admin-Token": adminToken}
	if got := clusterServe(handler, http.MethodGet, "/api/usage?range=7d&cluster_node="+nodeViewTestID, "", noHeader); got.status != http.StatusOK {
		t.Fatalf("用查询参数选择：%d %q", got.status, got.body)
	}
	if seen := env.taken(); len(seen) != 1 || seen[0].query != "range=7d" {
		t.Fatalf("用查询参数选择时节点收到的请求：%+v", seen)
	}

	always := []string{"Cache-Control", "Content-Security-Policy", "Content-Type", "X-Content-Type-Options"}
	for _, row := range []struct {
		name, path  string
		status      int
		contentType string
		disposition string
		retryAfter  string
		wantType    string
		wantFile    string
	}{
		{"声明为网页的正文", "/api/requests/r1/body", 200, "text/html; charset=utf-8", "inline", "", "application/octet-stream", ""},
		{"JSON", "/api/status", 200, "application/json", `attachment; filename="x.json"`, "", "application/json", ""},
		{"带字符集的 JSON", "/api/debug/traces/a.json", 200, "application/json; charset=utf-8", "", "", "application/json; charset=utf-8", ""},
		{"纯文本", "/api/debug/goroutines", 200, "text/plain; charset=utf-8", "", "", "text/plain; charset=utf-8", ""},
		{"字符集写法不对", "/api/status", 200, `text/plain; charset="x y"; boundary=z`, "", "", "text/plain", ""},
		{"没有写类型", "/api/status", 200, "", "", "", "application/octet-stream", ""},
		{"图片", "/api/status", 200, "image/svg+xml", "", "", "application/octet-stream", ""},
		{"节点的错误", "/api/status", 429, "application/json", "", "7", "application/json", ""},
		{"CSV", "/api/usage/records.csv", 200, "text/csv; charset=utf-8", `attachment; filename="usage-20261201-20261223.csv"`, "",
			"text/csv; charset=utf-8", `attachment; filename="usage-20261201-20261223.csv"`},
		{"CSV 写成内嵌的网页", "/api/usage/records.csv", 200, "text/html", `inline; filename="a.html"`, "", "application/octet-stream",
			`attachment; filename="a.html"`},
		{"CSV 的文件名不合规", "/api/usage/records.csv", 200, "text/csv", `attachment; filename="../a b.csv"`, "", "text/csv", "attachment"},
		{"CSV 没有写文件名", "/api/usage/records.csv", 200, "text/csv", "", "", "text/csv", "attachment"},
	} {
		env.respond(func(w http.ResponseWriter, _ *http.Request) {
			header := w.Header()
			header["Content-Type"] = nil
			if row.contentType != "" {
				header.Set("Content-Type", row.contentType)
			}
			for name, value := range map[string]string{
				"Set-Cookie": AdminTokenCookie + "=x", "X-Cluster-Retryable": "inert", "Content-Length": "4", "Cache-Control": "public, max-age=99",
				"Content-Security-Policy": "default-src *", "X-Content-Type-Options": "x", "Access-Control-Allow-Origin": "*",
				"Location": "http://example.com/", "Refresh": "0", "Clear-Site-Data": `"*"`, "Content-Disposition": row.disposition,
				"Retry-After": row.retryAfter,
			} {
				if value != "" {
					header.Set(name, value)
				}
			}
			w.WriteHeader(row.status)
			_, _ = io.WriteString(w, "<b>x")
		})
		got := clusterServe(handler, http.MethodGet, row.path, "", map[string]string{"X-Admin-Token": adminToken, ClusterNodeHeader: nodeViewTestID})
		want := slices.Clone(always)
		if row.wantFile != "" {
			want = append(want, "Content-Disposition")
		}
		if row.retryAfter != "" {
			want = append(want, "Retry-After")
		}
		slices.Sort(want)
		if got.status != row.status || string(got.body) != "<b>x" || !slices.Equal(headerNames(got.header), want) {
			t.Fatalf("%s：%d %q，响应头 %v，期望 %v", row.name, got.status, got.body, headerNames(got.header), want)
		}
		for name, value := range map[string]string{
			"Content-Type": row.wantType, "Content-Disposition": row.wantFile, "Retry-After": row.retryAfter, "Cache-Control": "no-store",
			"Content-Security-Policy": "sandbox; default-src 'none'", "X-Content-Type-Options": "nosniff",
		} {
			if values := got.header.Values(name); got.header.Get(name) != value || len(values) > 1 {
				t.Fatalf("%s：%s = %q，期望 %q", row.name, name, values, value)
			}
		}
	}

	env.respond(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	got := clusterServe(handler, http.MethodDelete, "/api/logs", "", map[string]string{"X-Admin-Token": adminToken, ClusterNodeHeader: nodeViewTestID})
	if got.status != http.StatusNoContent || got.header.Get("Content-Type") != "" || len(got.body) != 0 {
		t.Fatalf("204 没有正文，不带 Content-Type：%d %v", got.status, got.header)
	}
	// 主控自己的拒绝同样带 CSP 与 nosniff
	refused := clusterServe(handler, http.MethodPut, "/api/config", "{}", map[string]string{"X-Admin-Token": adminToken, ClusterNodeHeader: nodeViewTestID})
	if refused.header.Get("Content-Security-Policy") != "sandbox; default-src 'none'" || refused.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("拒绝的回答：%v", refused.header)
	}
	// 没有主控的令牌时在管理链上就被拒，节点收不到请求
	env.taken()
	if got := clusterServe(handler, http.MethodGet, "/api/status", "", map[string]string{ClusterNodeHeader: nodeViewTestID}); got.status !=
		http.StatusUnauthorized || len(env.taken()) != 0 {
		t.Fatalf("没有令牌：%d", got.status)
	}

	// 浏览器声明的 trailer 名字同样不到节点（正文照常；服务器把 Trailer 头挪进 r.Trailer，看请求头看不出来，要真的连接才有）
	post, err := http.NewRequest(http.MethodPost, env.front(nil)+"/api/proxy/test", io.NopCloser(strings.NewReader(`{"a":1}`)))
	if err != nil {
		t.Fatal(err)
	}
	post.Header = http.Header{"X-Admin-Token": {nodeViewFrontToken}, ClusterNodeHeader: {nodeViewTestID}, "Content-Type": {"application/json"}}
	post.Trailer = http.Header{"X-Leak": {"1"}, "Cookie": {"a=b"}}
	response, err := http.DefaultTransport.RoundTrip(post)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if seen := env.taken(); len(seen) != 1 || seen[0].body != `{"a":1}` || len(seen[0].trailer) != 0 {
		t.Fatalf("浏览器的 trailer 不应到节点：%d %+v", response.StatusCode, seen)
	}
}

// nodeViewFront 在 127.0.0.1 上起主控一侧的服务（完整管理链），返回地址；请求要带 frontToken
func (env *nodeViewEnv) front(stopping <-chan struct{}) string {
	env.t.Helper()
	server := httptest.NewServer(NewHandler(&poolRecordingService{}, Config{APIKey: "sk-test", AdminToken: nodeViewFrontToken,
		Cluster: env.fleet, Stopping: stopping}))
	env.t.Cleanup(server.Close)
	return server.URL
}

const nodeViewFrontToken = "controller-admin-token"

// nodeViewDeadline 为跨真实连接等待的期限（只在出错时等满）
const nodeViewDeadline = 20 * time.Second

// frontGet 发一次带主控令牌的 GET
func frontGet(t *testing.T, ctx context.Context, target string) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Admin-Token", nodeViewFrontToken)
	response, err := http.DefaultTransport.RoundTrip(request)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

// TestNodeViewDropsInformationalAndTrailers 节点的 1xx 回答与 trailer 不转给浏览器（两样都绕过响应头的白名单，1xx 还会清空主控已经设好
// 的响应头）：节点先回 103（带 Set-Cookie 与 Link）再回 200，最后带声明过的与没有声明的 trailer；浏览器只看到 200，没有 1xx、Set-Cookie
// 与 trailer，禁止缓存与 CSP 照常在。节点直接回 101 时为 502
func TestNodeViewDropsInformationalAndTrailers(t *testing.T) {
	env := newNodeViewEnv(t)
	env.respond(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Set-Cookie", AdminTokenCookie+"=x")
		w.Header().Set("Link", "</x.js>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Set("Trailer", "X-Declared")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
		w.Header().Set("X-Declared", "1")
		w.Header().Set(http.TrailerPrefix+"Set-Cookie", AdminTokenCookie+"=y")
	})
	var informational []int
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got1xxResponse: func(code int, _ textproto.MIMEHeader) error {
		informational = append(informational, code)
		return nil
	}})
	response := frontGet(t, ctx, env.front(nil)+"/api/status?cluster_node="+nodeViewTestID)
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK || string(body) != `{"ok":true}` {
		t.Fatalf("回答：%d %q %v", response.StatusCode, body, err)
	}
	if len(informational) != 0 || len(response.Trailer) != 0 || response.Header.Get("Set-Cookie") != "" || response.Header.Get("Link") != "" {
		t.Fatalf("节点的 1xx 与 trailer 不应转发：1xx %v，trailer %v，响应头 %v", informational, response.Trailer, response.Header)
	}
	if response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("Content-Security-Policy") != nodeViewCSP {
		t.Fatalf("主控设的响应头应在：%v", response.Header)
	}

	handler := clusterControl(env.fleet, localControl(), nil)
	env.setTransport(nodeViewRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusSwitchingProtocols, Header: http.Header{"Set-Cookie": {"a=b"}}, Request: r,
			Body: io.NopCloser(strings.NewReader(""))}, nil
	}))
	got := clusterServe(handler, http.MethodGet, "/api/status", "", viewHeader())
	if code, message := responseCode(t, got); got.status != http.StatusBadGateway || code != "cluster_node_bad_gateway" ||
		message != "集群：节点没有回应：节点要切换协议（HTTP 101）" || got.header.Get("Set-Cookie") != "" {
		t.Fatalf("节点回 101：%d %v %q", got.status, got.header, got.body)
	}
}

// nodeViewRoundTrip 为用函数写的到节点的连接
type nodeViewRoundTrip func(*http.Request) (*http.Response, error)

func (f nodeViewRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestNodeViewMasksAdminToken 转发的正文里 admin_token=<令牌> 打码（规格测试 8.3a，D29）：日志一类的 JSON、纯文本与 CSV，不分大小写，令牌
// 在正文末尾、跨任意两次读都认得出；admin_token= 后面不是十六进制的与别的内容逐字节不变。事件流里的见 TestNodeViewSSE
func TestNodeViewMasksAdminToken(t *testing.T) {
	env := newNodeViewEnv(t)
	secret := env.token
	handler := clusterControl(env.fleet, localControl(), nil)
	for contentType, path := range map[string]string{
		"application/json": "/api/requests", "text/plain; charset=utf-8": "/api/debug/goroutines", "text/csv": "/api/usage/records.csv",
	} {
		env.respond(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			_, _ = io.WriteString(w, `{"message":"登录地址 http://127.0.0.1:2048/?admin_token=`+secret+`","other":"admin_tok admin_token=zz"}`)
		})
		got := clusterServe(handler, http.MethodGet, path, "", viewHeader())
		if want := `{"message":"登录地址 http://127.0.0.1:2048/?admin_token=[已打码]","other":"admin_tok admin_token=zz"}`; string(got.body) != want {
			t.Fatalf("%s：%q，期望 %q", contentType, got.body, want)
		}
	}

	for _, row := range [][2]string{
		{"admin_token=" + secret, "admin_token=[已打码]"},
		{"x ADMIN_Token=" + strings.ToUpper(secret) + "&y=1", "x ADMIN_Token=[已打码]&y=1"},
		{"admin_token=ab admin_token=cd\n", "admin_token=[已打码] admin_token=[已打码]\n"},
		{"admin_token=", "admin_token="},
		{"aadmin_token=1g", "aadmin_token=[已打码]g"},
		{"admin_admin_token=ff", "admin_admin_token=[已打码]"},
		{"admin_token=aadmin_token=b", "admin_token=[已打码]min_token=b"},
		{"admin_tokens=ab", "admin_tokens=ab"},
		{"", ""},
	} {
		for name, source := range map[string]io.Reader{
			"整段": strings.NewReader(row[0]), "逐字节": iotest.OneByteReader(strings.NewReader(row[0])),
			"末尾带错误": iotest.DataErrReader(strings.NewReader(row[0])),
		} {
			data, err := io.ReadAll(&adminTokenMasker{source: io.NopCloser(source)})
			if err != nil || string(data) != row[1] {
				t.Fatalf("%q（%s）：%q %v，期望 %q", row[0], name, data, err, row[1])
			}
		}
	}
	failure := errors.New("测试：读到一半出错")
	data, err := io.ReadAll(&adminTokenMasker{source: io.NopCloser(io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(failure)))})
	if !errors.Is(err, failure) || string(data) != "abc" {
		t.Fatalf("读出错时照样返回已经读到的与错误：%q %v", data, err)
	}
}

// TestNodeViewSSE 管理事件流经节点转发（规格测试 8.5、8.3a，真的 HTTP 连接）：节点每写一条就等浏览器收到再写下一条，浏览器每条都在下一条写出
// 之前收到，带令牌的那一条已经打码；Last-Event-ID 与 delta 参数照带，X-Accel-Buffering: no 由主控补上（前面的 nginx 不缓冲）。浏览器断开
// 之后节点一侧的请求被取消
func TestNodeViewSSE(t *testing.T) {
	env := newNodeViewEnv(t)
	received := make(chan struct{})
	canceled := make(chan struct{})
	// release 让节点的处理函数在测试结束时返回（最先执行的 Cleanup）：请求没有被取消时按下面的断言失败，不挂在关闭服务器上
	release := make(chan struct{})
	events := []string{`{"n":1}`, `{"message":"/?admin_token=` + env.token + `"}`, `{"n":3}`}
	env.respond(func(w http.ResponseWriter, r *http.Request) {
		if streamHeaders(w) != nil {
			return
		}
		for _, event := range events {
			if _, err := io.WriteString(w, "data: "+event+"\n\n"); err != nil {
				return
			}
			_ = http.NewResponseController(w).Flush()
			select {
			case <-received:
			case <-r.Context().Done():
				return
			case <-release:
				return
			}
		}
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-release:
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), nodeViewDeadline)
	defer cancel()
	front := env.front(make(chan struct{}))
	t.Cleanup(func() { close(release) })
	response := frontGet(t, ctx, front+"/api/events?delta=1&cluster_node="+nodeViewTestID)
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != "text/event-stream" ||
		response.Header.Get("X-Accel-Buffering") != "no" || response.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("事件流的响应头：%d %v", response.StatusCode, response.Header)
	}
	reader := bufio.NewReader(response.Body)
	for index, want := range []string{`{"n":1}`, `{"message":"/?admin_token=[已打码]"}`, `{"n":3}`} {
		line, err := reader.ReadString('\n')
		if err != nil || line != "data: "+want+"\n" {
			t.Fatalf("第 %d 条：%q %v", index+1, line, err)
		}
		if blank, err := reader.ReadString('\n'); err != nil || blank != "\n" {
			t.Fatalf("第 %d 条之后：%q %v", index+1, blank, err)
		}
		select {
		case received <- struct{}{}:
		case <-ctx.Done():
			t.Fatal("节点没有等到下一条")
		}
	}
	if seen := env.taken(); len(seen) != 1 || seen[0].query != "delta=1" {
		t.Fatalf("节点收到的请求：%+v", seen)
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(nodeViewDeadline):
		t.Fatal("浏览器断开之后节点一侧的请求应被取消")
	}
}

// TestNodeViewEventsEndOnStopping 主控开始优雅退出时转发的管理事件流正常结束（与主控自己的事件流一样，不拖住退出等待）：浏览器读到流的结尾
// （不是断开），节点一侧的请求被取消；其余转发的请求照常做完
func TestNodeViewEventsEndOnStopping(t *testing.T) {
	env := newNodeViewEnv(t)
	canceled := make(chan struct{})
	release := make(chan struct{}) // 见 TestNodeViewSSE
	env.respond(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/events" {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		if streamHeaders(w) != nil {
			return
		}
		_, _ = io.WriteString(w, "data: 1\n\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-release:
		}
	})
	stopping := make(chan struct{})
	front := env.front(stopping)
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(t.Context(), nodeViewDeadline)
	defer cancel()
	response := frontGet(t, ctx, front+"/api/events?cluster_node="+nodeViewTestID)
	first := make([]byte, len("data: 1\n\n"))
	if _, err := io.ReadFull(response.Body, first); err != nil || string(first) != "data: 1\n\n" {
		t.Fatalf("第一条：%q %v", first, err)
	}
	close(stopping)
	if rest, err := io.ReadAll(response.Body); err != nil || len(rest) != 0 {
		t.Fatalf("主控退出时事件流应正常结束：%q %v", rest, err)
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("节点一侧的请求应被取消")
	}
	if response := frontGet(t, ctx, front+"/api/status?cluster_node="+nodeViewTestID); response.StatusCode != http.StatusOK {
		t.Fatalf("其余请求照常转发：%d", response.StatusCode)
	}
}

// TestNodeViewHeadNotReused HEAD 的回答没有正文，读到响应头就算完，而节点的事件流还在写：这条连接不能回到共用的连接池（状态查询与设置
// 同步也用它），节点一侧的请求随之结束。之后的请求照常有回答
func TestNodeViewHeadNotReused(t *testing.T) {
	env := newNodeViewEnv(t)
	canceled := make(chan struct{})
	release := make(chan struct{})
	env.respond(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/events" {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		if streamHeaders(w) != nil {
			return
		}
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-release:
		}
	})
	// 节点的服务关闭之前（最先执行的 Cleanup）让处理函数返回，见 TestNodeViewSSE
	t.Cleanup(func() { close(release) })
	handler := clusterControl(env.fleet, localControl(), nil)
	if got := clusterServe(handler, http.MethodHead, "/api/events", "", viewHeader()); got.status != http.StatusOK ||
		got.header.Get("Content-Type") != "text/event-stream" || len(got.body) != 0 {
		t.Fatalf("HEAD /api/events：%d %v %q", got.status, got.header, got.body)
	}
	ctx, cancel := context.WithTimeout(t.Context(), nodeViewDeadline)
	defer cancel()
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/status", nil)
	request.Header.Set(ClusterNodeHeader, nodeViewTestID)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK || strings.TrimSpace(recorder.Body.String()) != `{"ok":true}` {
		t.Fatalf("HEAD 之后的请求应照常有回答：%d %q %v", recorder.Code, recorder.Body.String(), ctx.Err())
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("HEAD 回答之后节点一侧的事件流应结束")
	}
}

// TestNodeViewNodeLost 节点失联（ClusterNodeTarget.Lost 关闭）时进行中的转发中断，不一直等：还没有回答的回 502 并照样写审计，已经开始的事件流
// 断开（不是正常结束），节点一侧的请求都被取消；Lost 没有关闭时照常
func TestNodeViewNodeLost(t *testing.T) {
	env := newNodeViewEnv(t)
	arrived, canceled := make(chan string, 2), make(chan string, 2)
	release := make(chan struct{}) // 见 TestNodeViewSSE
	env.respond(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/status" {
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
			return
		}
		if r.URL.Path == "/api/events" {
			if streamHeaders(w) != nil {
				return
			}
			_, _ = io.WriteString(w, "data: 1\n\n")
			_ = http.NewResponseController(w).Flush()
		}
		arrived <- r.URL.Path
		select {
		case <-r.Context().Done():
			canceled <- r.URL.Path
		case <-release:
		}
	})
	lost := make(chan struct{})
	env.setTarget(func(target *ClusterNodeTarget) { target.Lost = lost })
	front := env.front(make(chan struct{}))
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(t.Context(), nodeViewDeadline)
	defer cancel()
	if response := frontGet(t, ctx, front+"/api/status?cluster_node="+nodeViewTestID); response.StatusCode != http.StatusOK {
		t.Fatalf("没有失联时照常转发：%d", response.StatusCode)
	}
	stream := frontGet(t, ctx, front+"/api/events?cluster_node="+nodeViewTestID)
	first := make([]byte, len("data: 1\n\n"))
	if _, err := io.ReadFull(stream.Body, first); err != nil {
		t.Fatal(err)
	}
	handler := clusterControl(env.fleet, localControl(), nil)
	answer := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/studio-keys/export", strings.NewReader("{}"))
		request.Header.Set(ClusterNodeHeader, nodeViewTestID)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		answer <- recorder
	}()
	waitPaths := func(name string, paths <-chan string) {
		t.Helper()
		var got []string
		for range 2 {
			select {
			case path := <-paths:
				got = append(got, path)
			case <-ctx.Done():
				t.Fatalf("%s：只有 %q", name, got)
			}
		}
	}
	waitPaths("两个请求都应到节点", arrived)
	close(lost)
	var recorder *httptest.ResponseRecorder
	select {
	case recorder = <-answer:
	case <-ctx.Done():
		t.Fatal("还没有回答的请求应中断")
	}
	code, message := responseCode(t, clusterTestResponse{body: recorder.Body.Bytes()})
	if recorder.Code != http.StatusBadGateway || code != "cluster_node_bad_gateway" || message != "集群：节点没有回应：节点失联，转发已中断" {
		t.Fatalf("还没有回答的请求：%d %q", recorder.Code, recorder.Body.String())
	}
	if rest, err := io.ReadAll(stream.Body); err == nil || ctx.Err() != nil {
		t.Fatalf("事件流应断开：%q %v", rest, err)
	}
	waitPaths("节点一侧的请求都应被取消", canceled)
	if got, want := env.fleet.view.takeAudits(), []ClusterNodeViewEntry{{Node: nodeViewTestID, Method: http.MethodPost,
		Route: "POST /api/studio-keys/export", Status: 502, Code: "cluster_node_bad_gateway"}}; !slices.Equal(got, want) {
		t.Fatalf("审计：%+v，期望 %+v", got, want)
	}
}

// TestNodeViewAudit GET 与 HEAD 之外的请求每次一条审计（规格测试 8.3b，D39）：带匹配到的路由模式（不是具体的路径）、回答的状态码与主控的
// 错误码；转发的、节点回了错误的、拒绝的、没有列出的、连不上节点的、处理期间关闭了主控模式的、浏览器在回答之前断开的都写，请求信息照带
func TestNodeViewAudit(t *testing.T) {
	env := newNodeViewEnv(t)
	handler := clusterControl(env.fleet, localControl(), nil)
	env.respond(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "missing") {
			writeAdminError(w, http.StatusNotFound, "not_found", "没有")
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	entry := func(method, route string, status int, code string) ClusterNodeViewEntry {
		return ClusterNodeViewEntry{Node: nodeViewTestID, Method: method, Route: route, Status: status, Code: code}
	}
	for _, row := range []struct {
		method, path string
		want         []ClusterNodeViewEntry
	}{
		{http.MethodPost, "/api/studio-keys/export", []ClusterNodeViewEntry{entry("POST", "POST /api/studio-keys/export", 200, "")}},
		{http.MethodPost, "/api/studio-keys/acc-1/reveal", []ClusterNodeViewEntry{entry("POST", "POST /api/studio-keys/{id}/reveal", 200, "")}},
		{http.MethodPost, "/api/studio-keys/missing/reveal", []ClusterNodeViewEntry{entry("POST", "POST /api/studio-keys/{id}/reveal", 404, "")}},
		{http.MethodPost, "/api/control/restart", []ClusterNodeViewEntry{entry("POST", "POST /api/control/restart", 200, "")}},
		{http.MethodDelete, "/api/logs", []ClusterNodeViewEntry{entry("DELETE", "DELETE /api/logs", 200, "")}},
		{http.MethodPut, "/api/config", []ClusterNodeViewEntry{entry("PUT", "PUT /api/config", 409, "cluster_node_view_readonly")}},
		{http.MethodDelete, "/api/accounts/acc-1", []ClusterNodeViewEntry{entry("DELETE", "DELETE /api/accounts/{id}", 409, "cluster_feature_pending")}},
		{http.MethodPost, "/api/nothing", []ClusterNodeViewEntry{entry("POST", "", 404, "cluster_node_view_unsupported")}},
		{http.MethodGet, "/api/status", nil},
		{http.MethodHead, "/api/status", nil},
		{http.MethodGet, "/api/accounts/import/chrome", nil},
		{http.MethodGet, "/api/nothing", nil},
	} {
		clusterServe(handler, row.method, row.path, "", viewHeader())
		if got := env.fleet.view.takeAudits(); !slices.Equal(got, row.want) {
			t.Errorf("%s %s 的审计：%+v，期望 %+v", row.method, row.path, got, row.want)
		}
	}

	header := viewHeader()
	header[ClusterNodeHeader] = "n-ffff"
	clusterServe(handler, http.MethodPost, "/api/control/stop", "", header)
	if got := env.fleet.view.takeAudits(); len(got) != 1 || got[0].Node != "n-ffff" || got[0].Status != 404 || got[0].Code != "cluster_node_unknown" {
		t.Errorf("没有这个节点的审计：%+v", got)
	}

	// 写审计的函数在开头就要好：处理期间主控模式关闭（再也要不到）时照样写一行；开头就要不到时一律不转发、按原因回答
	disabled := nodeViewTestError{http.StatusNotFound, "cluster_off", "集群模式没有开启"}
	env.taken()
	env.respond(func(w http.ResponseWriter, _ *http.Request) {
		env.fleet.view.mu.Lock()
		env.fleet.view.auditErr = disabled
		env.fleet.view.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	if got := clusterServe(handler, http.MethodPost, "/api/studio-keys/export", "", viewHeader()); got.status != http.StatusOK || len(env.taken()) != 1 {
		t.Errorf("处理期间关闭主控模式：%d %q", got.status, got.body)
	}
	if got := env.fleet.view.takeAudits(); !slices.Equal(got, []ClusterNodeViewEntry{entry("POST", "POST /api/studio-keys/export", 200, "")}) {
		t.Errorf("处理期间关闭主控模式的审计：%+v", got)
	}
	got := clusterServe(handler, http.MethodPost, "/api/studio-keys/export", "", viewHeader())
	if code, _ := responseCode(t, got); got.status != http.StatusNotFound || code != "cluster_off" || len(env.taken()) != 0 {
		t.Errorf("写不了审计的请求不应转发：%d %q", got.status, got.body)
	}
	env.fleet.view.auditErr = nil
	env.respond(nil)

	// 浏览器在节点回答之前断开：不写回答，审计没有状态码
	ctx, cancel := context.WithCancel(t.Context())
	env.setTransport(nodeViewRoundTrip(func(r *http.Request) (*http.Response, error) {
		cancel()
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-time.After(nodeViewDeadline):
			return nil, errors.New("测试：浏览器断开之后转发的请求没有取消")
		}
	}))
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/control/stop", nil)
	request.RemoteAddr = "127.0.0.1:5"
	request.Header.Set(ClusterNodeHeader, nodeViewTestID)
	request.Header.Set("X-Real-IP", "192.0.2.3")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if recorder.Body.Len() != 0 {
		t.Errorf("浏览器已经断开时不应写回答：%q", recorder.Body.String())
	}
	if meta := env.fleet.view.metas; len(meta) != 1 || meta[0].From != "127.0.0.1" || meta[0].Via != "192.0.2.3" {
		t.Errorf("审计的请求信息：%+v", meta)
	}
	if got := env.fleet.view.takeAudits(); !slices.Equal(got, []ClusterNodeViewEntry{entry("POST", "POST /api/control/stop", 0, "request_canceled")}) {
		t.Errorf("断开的请求的审计：%+v", got)
	}

	// 转发到一半节点断开：已经写出的状态码照记（标准库以 ErrAbortHandler 中断回答），错误的原文不进标准日志
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	env.setTransport(nodeViewRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
			Body: io.NopCloser(io.MultiReader(strings.NewReader(`{"a":`), iotest.ErrReader(errors.New("节点的原文"))))}, nil
	}))
	func() {
		defer func() {
			if recovered := recover(); recovered != http.ErrAbortHandler {
				t.Errorf("回答写到一半出错应中断：%v", recovered)
			}
		}()
		request := httptest.NewRequest(http.MethodPost, "/api/studio-keys/export", nil)
		request = request.WithContext(context.WithValue(request.Context(), http.ServerContextKey, &http.Server{}))
		request.Header.Set(ClusterNodeHeader, nodeViewTestID)
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}()
	if got := env.fleet.view.takeAudits(); !slices.Equal(got, []ClusterNodeViewEntry{entry("POST", "POST /api/studio-keys/export", 200, "")}) {
		t.Errorf("转发到一半断开的审计：%+v", got)
	}
	if logged.Len() != 0 {
		t.Errorf("转发出错不应写标准日志：%q", logged.String())
	}
}

// TestNodeViewConfigRedacted GET /api/config 打码（规格测试 8.4，D30）：密钥只留后 4 位（不到 8 个字符的一位也不留），代理的四种写法只留
// 协议://主机:端口，认不出的整个隐藏，服务地址去掉账号密码；没有凭据的代理、带路径的服务地址、别的带 :// 或 @ 的取值、试用档两项、数字的
// 写法与没见过的字段都逐字节不变，成员的顺序也不变。没有任何凭据留下，别的字段里的 admin_token= 同样打码；HEAD 没有正文，不算格式不对
func TestNodeViewConfigRedacted(t *testing.T) {
	env := newNodeViewEnv(t)
	handler := clusterControl(env.fleet, localControl(), nil)
	view := func(body string) clusterTestResponse {
		t.Helper()
		env.respond(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		})
		return clusterServe(handler, http.MethodGet, "/api/config", "", viewHeader())
	}
	key := "sk-" + strings.Repeat("q7", 12) + "wxyz"
	const user, password = "user-x", "p@ss-9"
	rest := `"model_fallbacks":"a=http://example.com/x?u=a@b","auth_states":"auth","future":{"url":"https://u:v@example.com/<&>"},` +
		`"min_output_tokens":7.0,"trial_plan_mode":"off","trial_plan_recheck_days":0,"ultra_only_models":["a","b"]`
	body := `{"proxy_api_key":"` + key + `","listen_addr":"127.0.0.1:2048","active_proxy_api_key":"` + key + `","proxy":"http://` + user +
		`:p%40ss-9@proxy.example.com:8080","proxy_pool":{"mode":"static","url":"isp.example.com:10000:` + user + `:` + password +
		`","port_start":10000,"port_end":10009},"media_base_url":"https://` + user + `:` + password + `@media.example.com/files/a@b",` + rest + "}\n"
	want := `{"proxy_api_key":"****wxyz","listen_addr":"127.0.0.1:2048","active_proxy_api_key":"****wxyz",` +
		`"proxy":"http://proxy.example.com:8080","proxy_pool":{"mode":"static","url":"http://isp.example.com:10000","port_start":10000,` +
		`"port_end":10009},"media_base_url":"https://media.example.com/files/a@b",` + rest + "}\n"
	got := view(body)
	if got.status != http.StatusOK || string(got.body) != want {
		t.Fatalf("打码之后：%d\n%s\n期望\n%s", got.status, got.body, want)
	}
	if length := got.header.Get("Content-Length"); length != fmt.Sprint(len(want)) {
		t.Fatalf("Content-Length 应按打码之后的重算：%s，正文 %d 字节", length, len(want))
	}
	for _, secret := range []string{key, key[3:20], user, password, "p%40ss-9"} {
		if strings.Contains(string(got.body), secret) {
			t.Fatalf("回答里不应有 %q", secret)
		}
	}

	// 没有当成凭据的字段里有登录地址时，admin_token= 照样打码（整个回答读完再改写，与边读边转发的正文是两条路）
	if got := view(`{"future":"/?admin_token=` + env.token + `&x=1"}`); string(got.body) != `{"future":"/?admin_token=[已打码]&x=1"}`+"\n" {
		t.Fatalf("设置里的 admin_token= 应打码：%d %q", got.status, got.body)
	}
	// HEAD 没有正文：不当成格式不对的设置
	if got := clusterServe(handler, http.MethodHead, "/api/config", "", viewHeader()); got.status != http.StatusOK || len(got.body) != 0 ||
		got.header.Get("Content-Type") != "application/json" {
		t.Fatalf("HEAD /api/config：%d %v %q", got.status, got.header, got.body)
	}

	member := func(name, value string) string { return `{"x":1,"` + name + `":` + value + `}` + "\n" }
	for _, row := range [][3]string{
		{"proxy", `"http://127.0.0.1:7890/"`, `"http://127.0.0.1:7890/"`},
		{"proxy", `""`, `""`},
		{"proxy", `"socks5h://` + user + `:pw@proxy.example.com:1080"`, `"socks5://proxy.example.com:1080"`},
		{"proxy", `"` + user + `:pw@proxy.example.com:8080"`, `"http://proxy.example.com:8080"`},
		{"proxy", `"ftp://` + user + `:pw@proxy.example.com"`, `"<已隐藏>"`},
		{"proxy", `["` + user + `"]`, `"<已隐藏>"`},
		{"proxy", `null`, `null`},
		{"proxy_api_key", `"abc4567"`, `"****"`},
		{"proxy_api_key", `"abcd5678"`, `"****5678"`},
		{"proxy_api_key", `""`, `""`},
		{"proxy_pool", `null`, `null`},
		{"proxy_pool", `{"mode":"dynamic","url":"proxy.example.com:9000:` + user + `-{session}:pw"}`,
			`{"mode":"dynamic","url":"http://proxy.example.com:9000"}`},
		{"media_base_url", `"https://media.example.com/a/b"`, `"https://media.example.com/a/b"`},
		{"media_base_url", `"` + user + `:pw@media.example.com"`, `"<已隐藏>"`},
	} {
		if got := view(member(row[0], row[1])); got.status != http.StatusOK || string(got.body) != member(row[0], row[2]) {
			t.Errorf("%s=%s：%d %q，期望 %q", row[0], row[1], got.status, got.body, member(row[0], row[2]))
		}
	}

	for name, body := range map[string]string{
		"不是 JSON": "<html>" + key, "是数组": `["` + key + `"]`, "两个对象": `{"proxy":""}{"proxy":"` + key + `"}`, "半截": `{"proxy":"` + key + `"`,
		"IP 池不是对象": `{"proxy_pool":"` + key + `"}`,
	} {
		got := view(body)
		if code, message := responseCode(t, got); got.status != http.StatusBadGateway || code != "cluster_node_bad_gateway" ||
			!strings.Contains(message, "节点设置的格式不对") || strings.Contains(string(got.body), key) {
			t.Errorf("%s：%d %q", name, got.status, got.body)
		}
	}
	got = view(`{"pad":"` + strings.Repeat("a", nodeViewConfigLimit) + `","proxy_api_key":"` + key + `"}`)
	if _, message := responseCode(t, got); got.status != http.StatusBadGateway || !strings.Contains(message, "节点的回答过长") {
		t.Errorf("超过 4 MiB：%d %q", got.status, got.body[:min(len(got.body), 200)])
	}
	env.respond(func(w http.ResponseWriter, _ *http.Request) {
		writeAdminError(w, http.StatusInternalServerError, "config_load_failed", "读不出 .env")
	})
	got = clusterServe(handler, http.MethodGet, "/api/config", "", viewHeader())
	if code, _ := responseCode(t, got); got.status != http.StatusInternalServerError || code != "config_load_failed" {
		t.Errorf("节点的错误照常转发：%d %q", got.status, got.body)
	}
}

// nodeViewCountingBody 为节点给的 left 个字节的正文，记下读走了多少、有没有关
type nodeViewCountingBody struct {
	left, read int64
	closed     bool
}

func (body *nodeViewCountingBody) Read(p []byte) (int, error) {
	if body.left == 0 {
		return 0, io.EOF
	}
	n := int(min(int64(len(p)), body.left))
	for index := range p[:n] {
		p[index] = ' '
	}
	body.left -= int64(n)
	body.read += int64(n)
	return n, nil
}

func (body *nodeViewCountingBody) Close() error {
	body.closed = true
	return nil
}

// TestNodeViewConfigReadBounded 节点的设置要整个读进内存再打码（D30）：至多读 nodeViewConfigLimit+1 个字节（多的一个用来判断过长），节点给
// 多少都不会把主控的内存占满（D53）
func TestNodeViewConfigReadBounded(t *testing.T) {
	env := newNodeViewEnv(t)
	handler := clusterControl(env.fleet, localControl(), nil)
	body := &nodeViewCountingBody{left: 8 * nodeViewConfigLimit}
	env.setTransport(nodeViewRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Request: r, Body: body}, nil
	}))
	got := clusterServe(handler, http.MethodGet, "/api/config", "", viewHeader())
	if _, message := responseCode(t, got); got.status != http.StatusBadGateway || !strings.Contains(message, "节点的回答过长") {
		t.Fatalf("%d %q", got.status, got.body[:min(len(got.body), 200)])
	}
	if body.read != nodeViewConfigLimit+1 || !body.closed {
		t.Fatalf("应读 %d 个字节之后关掉正文：读了 %d，关了没有 %v", nodeViewConfigLimit+1, body.read, body.closed)
	}
}

// TestNodeViewConfigFieldsClassified 设置里名字像凭据或地址的字段都已经想过：在 redactNodeConfig 里打码，或列在这里说明不含凭据。以后
// 加了这样的字段而没有处理时失败
func TestNodeViewConfigFieldsClassified(t *testing.T) {
	handled := []string{"proxy_api_key", "active_proxy_api_key", "proxy", "proxy_pool", "media_base_url"}
	plain := []string{"min_output_tokens", "studio_key_delay", "proxy_pool_fixed", "proxy_pool_fixed_auto_replace", "long_output_max_tokens"}
	suspicious := regexp.MustCompile(`key|token|secret|password|proxy|url|cookie|credential`)
	fields := reflect.TypeOf(RuntimeConfig{})
	for index := range fields.NumField() {
		name, _, _ := strings.Cut(fields.Field(index).Tag.Get("json"), ",")
		if suspicious.MatchString(name) && !slices.Contains(handled, name) && !slices.Contains(plain, name) {
			t.Errorf("%s 可能带凭据：在 redactNodeConfig 里处理，或写进这里的 plain", name)
		}
	}
	pool := reflect.TypeOf(ProxyPoolConfig{})
	for index := range pool.NumField() {
		if name := pool.Field(index).Tag.Get("json"); !slices.Contains([]string{"mode", "url", "port_start", "port_end"}, name) {
			t.Errorf("proxy_pool.%s 没有想过", name)
		}
	}
}

// TestNodeViewNodeAuthFailure 节点回 401、403（管理令牌不符，规格测试 8.6）：浏览器看到 502 cluster_node_auth（不是 401：页面会以为自己的
// 登录过期），应用被要求重新读一次令牌，回答与响应头不带节点的令牌与原文
func TestNodeViewNodeAuthFailure(t *testing.T) {
	env := newNodeViewEnv(t)
	handler := clusterControl(env.fleet, localControl(), nil)
	for index, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		env.respond(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Basic realm="node"`)
			writeAdminError(w, status, "admin_token_required", "需要管理令牌 "+env.token)
		})
		got := clusterServe(handler, http.MethodGet, "/api/status", "", viewHeader())
		if code, message := responseCode(t, got); got.status != http.StatusBadGateway || code != "cluster_node_auth" ||
			message != "集群：节点的管理令牌不符，已重新读取，请重试" {
			t.Fatalf("节点回 %d：%d %q", status, got.status, got.body)
		}
		if env.authFailures != index+1 {
			t.Fatalf("节点回 %d：应要求重新读一次令牌，共 %d 次", status, env.authFailures)
		}
		if strings.Contains(string(got.body), env.token) || got.header.Get("WWW-Authenticate") != "" {
			t.Fatalf("节点的令牌与响应头不应带出来：%v %q", got.header, got.body)
		}
	}
	env.respond(nil)
	if got := clusterServe(handler, http.MethodGet, "/api/status", "", viewHeader()); got.status != http.StatusOK || env.authFailures != 2 {
		t.Fatalf("令牌对时不应再读：%d，%d 次", got.status, env.authFailures)
	}
}

// TestNodeViewAuthFailureOnlyForRefusals 只有节点回 401、403 时才要求重新读管理令牌：连不上、节点自己的其他错误都不要求（每次重新读都要占着节点
// 的操作锁）
func TestNodeViewAuthFailureOnlyForRefusals(t *testing.T) {
	env := newNodeViewEnv(t)
	handler := clusterControl(env.fleet, localControl(), nil)
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError,
		http.StatusServiceUnavailable} {
		env.respond(func(w http.ResponseWriter, _ *http.Request) {
			writeAdminError(w, status, "some_code", "节点自己的错误")
		})
		if got := clusterServe(handler, http.MethodGet, "/api/status", "", viewHeader()); got.status != status || env.authFailures != 0 {
			t.Fatalf("节点回 %d：%d，要求重新读 %d 次", status, got.status, env.authFailures)
		}
	}
	env.setTransport(nodeViewRoundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("连接失败") }))
	got := clusterServe(handler, http.MethodGet, "/api/status", "", viewHeader())
	if code, _ := responseCode(t, got); got.status != http.StatusBadGateway || code != "cluster_node_bad_gateway" || env.authFailures != 0 {
		t.Fatalf("连不上节点：%d %q，要求重新读 %d 次", got.status, got.body, env.authFailures)
	}
}

// TestNodeViewRefusals 拒绝的说明、节点不对与连不上（规格测试 8.7）：改设置与节点上添加、删除账户 409、没有列出的 404，节点一个请求也收不到；
// 没有这个节点 404、连不上 503 照应用的说明；带着节点时资料库与服务器页接口由主控自己处理；X-Cluster-Node 为 local 或空时为本机，请求头
// 优先于查询参数，有歧义或写法不对的选择按没有这个节点回 404。到节点的连接出错时 502 写原因：不带绝对路径与节点的令牌。请求正文超过管理
// 接口的上限时 400
func TestNodeViewRefusals(t *testing.T) {
	env := newNodeViewEnv(t)
	handler := clusterControl(env.fleet, localControl(), nil)
	expect := func(name string, got clusterTestResponse, status int, code, message string) {
		t.Helper()
		if gotCode, gotMessage := responseCode(t, got); got.status != status || gotCode != code || gotMessage != message {
			t.Errorf("%s：%d %q，期望 %d %s %s", name, got.status, got.body, status, code, message)
		}
	}
	expect("改设置", clusterServe(handler, http.MethodPut, "/api/config", `{"proxy":""}`, viewHeader()), http.StatusConflict,
		"cluster_node_view_readonly", "集群：节点的设置由主控同步，请在本机修改；容量在服务器页修改")
	for _, request := range [][2]string{{http.MethodPost, "/api/accounts"}, {http.MethodPost, "/api/accounts/import/chrome"},
		{http.MethodDelete, "/api/accounts/acc-1"}, {http.MethodPost, "/api/accounts/bulk-delete"}} {
		expect(request[0]+" "+request[1], clusterServe(handler, request[0], request[1], `{}`, viewHeader()), http.StatusConflict,
			"cluster_feature_pending", "集群：这个操作在之后的版本开放（节点上的账户由主控分配）")
	}
	expect("没有列出的", clusterServe(handler, http.MethodGet, "/api/nothing", "", viewHeader()), http.StatusNotFound,
		"cluster_node_view_unsupported", "集群：查看节点时不支持这个接口")
	expect("没有这个节点", clusterServe(handler, http.MethodGet, "/api/status", "", map[string]string{ClusterNodeHeader: "n-ffff"}),
		http.StatusNotFound, "cluster_node_unknown", "集群：没有这个节点")
	env.fleet.view.err = nodeViewTestError{http.StatusServiceUnavailable, "cluster_node_unreachable", "集群：节点 n2 现在连不上"}
	expect("连不上", clusterServe(handler, http.MethodGet, "/api/status?cluster_node=n-ffff", "", nil), http.StatusServiceUnavailable,
		"cluster_node_unreachable", "集群：节点 n2 现在连不上")
	if requests := env.taken(); len(requests) != 0 {
		t.Fatalf("拒绝的请求不应到节点：%+v", requests)
	}

	local := `{"local":"GET /api/status"}`
	for name, row := range map[string]struct {
		target string
		header map[string]string
	}{
		"没有选择": {"/api/status", nil}, "请求头为 local": {"/api/status", map[string]string{ClusterNodeHeader: "local"}},
		"参数为 local": {"/api/status?cluster_node=local", nil}, "参数为空": {"/api/status?cluster_node=", nil},
		"请求头优先": {"/api/status?cluster_node=" + nodeViewTestID, map[string]string{ClusterNodeHeader: "local"}},
	} {
		if got := clusterServe(handler, http.MethodGet, row.target, "", row.header); strings.TrimSpace(string(got.body)) != local ||
			got.header.Get("Content-Security-Policy") != "" {
			t.Errorf("%s 应为本机：%d %v %q", name, got.status, got.header, got.body)
		}
	}
	// 有歧义、写法不对的选择不当成本机（给节点的操作不能落在主控自己身上）：都没有这个节点；请求头优先，请求头写好时不看参数
	env.fleet.view.err = nil
	id := nodeViewTestID
	for _, row := range []struct {
		name, query string
		header      []string
		want        string
	}{
		{"请求头两个不同的值", "", []string{"local", id}, "unknown"},
		{"请求头先空后有", "", []string{"", id}, "unknown"},
		{"请求头先有后空", "", []string{id, " "}, "unknown"},
		{"参数带分号", "cluster_node=" + id + ";x", nil, "unknown"},
		{"参数跟在分号后面", "x=1;cluster_node=" + id, nil, "unknown"},
		{"参数的转义不对", "cluster_node=" + id + "%zz", nil, "unknown"},
		// 参数名可以写成转义的样子：写对时照样选择节点，写不对时照样不当成本机
		{"参数名带转义", "cluster%5Fnode=" + id, nil, "node"},
		{"参数名带转义、带分号", "cluster%5Fnode=" + id + ";x", nil, "unknown"},
		{"参数名带转义、跟在分号后面", "x=1;cluster%5fnode=" + id, nil, "unknown"},
		{"参数名带转义、值的转义不对", "%63luster%5fnode=" + id + "%zz", nil, "unknown"},
		{"参数名带转义、名字里另有写不对的转义", "cluster%5Fnode%zz=" + id, nil, "unknown"},
		{"参数两个不同的值", "cluster_node=local&cluster_node=" + id, nil, "unknown"},
		{"请求头两个相同的值", "", []string{id, id}, "node"},
		{"参数两个相同的值", "cluster_node=" + id + "&cluster_node=" + id, nil, "node"},
		{"请求头优先于写法不对的参数", "cluster_node=x;y", []string{id}, "node"},
		{"请求头两个空值", "", []string{"", " "}, "local"},
		{"请求头两个 local", "", []string{"local", "local"}, "local"},
		{"写法不对的别的参数", "x=1;y=%zz", nil, "local"},
	} {
		request := httptest.NewRequest(http.MethodPost, "/api/control/stop", nil)
		request.URL.RawQuery = row.query
		request.Header[ClusterNodeHeader] = row.header
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		got := clusterTestResponse{status: recorder.Code, header: recorder.Header(), body: recorder.Body.Bytes()}
		forwarded := len(env.taken())
		switch row.want {
		case "unknown":
			expect(row.name, got, http.StatusNotFound, "cluster_node_unknown", "集群：没有这个节点")
			if forwarded != 0 {
				t.Errorf("%s：不应转发", row.name)
			}
		case "node":
			if got.status != http.StatusOK || forwarded != 1 {
				t.Errorf("%s 应转发给节点：%d %q", row.name, got.status, got.body)
			}
		case "local":
			if strings.TrimSpace(string(got.body)) != `{"local":"POST /api/control/stop"}` || forwarded != 0 {
				t.Errorf("%s 应为本机：%d %q", row.name, got.status, got.body)
			}
		}
	}
	if got := clusterServe(handler, http.MethodGet, "/api/vault", "", viewHeader()); strings.TrimSpace(string(got.body)) != `{"local":"GET /api/vault"}` {
		t.Errorf("资料库由主控自己处理：%q", got.body)
	}
	if got := clusterServe(handler, http.MethodGet, "/api/cluster/nodes", "", viewHeader()); got.status != http.StatusOK ||
		!strings.Contains(string(got.body), `"nodes":[`) {
		t.Errorf("节点列表由主控自己处理：%d %q", got.status, got.body)
	}

	for _, row := range []struct {
		err  error
		want string
	}{
		{io.EOF, "连接断开"}, {fmt.Errorf("读回答: %w", io.ErrUnexpectedEOF), "连接断开"}, {context.DeadlineExceeded, "超时"},
		{&fs.PathError{Op: "open", Path: "/srv/data/controller/runtime/x.sock", Err: fs.ErrNotExist}, "open runtime/x.sock: file does not exist"},
		// 令牌接在下划线后面：“单独的 64 位十六进制”这条兜底规则认不出，只有登记的令牌逐字替换得掉
		{errors.New("malformed HTTP response \"token_" + env.token + " admin_token=abcd\""),
			`malformed HTTP response "token_[已打码] admin_token=[已打码]"`},
		{errors.New(strings.Repeat("长", 400)), strings.Repeat("长", nodeViewReasonLimit)},
	} {
		env.setTransport(nodeViewRoundTrip(func(*http.Request) (*http.Response, error) { return nil, row.err }))
		expect("连接出错", clusterServe(handler, http.MethodGet, "/api/status", "", viewHeader()), http.StatusBadGateway,
			"cluster_node_bad_gateway", "集群：节点没有回应："+row.want)
	}

	env = newNodeViewEnv(t)
	full := NewHandler(&poolRecordingService{}, Config{APIKey: "sk-test", AdminToken: nodeViewFrontToken, Cluster: env.fleet})
	header := viewHeader()
	header["X-Admin-Token"] = nodeViewFrontToken
	expect("请求正文太大", clusterServe(full, http.MethodPost, "/api/proxy/test", strings.Repeat(" ", maxControlBodyBytes+1), header),
		http.StatusBadRequest, "invalid_request", "请求正文太大（至多 8 MiB）")
}

// TestNodeViewOffAndNode 集群模式关闭与节点上，选择节点的请求头与参数不起作用（规格测试 8.8）：每个请求与不带时、与没有包装时逐字节相同，
// 不向应用要目标、不写审计；主控的管理接口没有另外实现 ClusterFleet 时同样
func TestNodeViewOffAndNode(t *testing.T) {
	control := localControl()
	fleetAdmin := func(mode string) *fakeClusterFleet {
		return &fakeClusterFleet{fakeClusterAdmin: &fakeClusterAdmin{mode: mode}}
	}
	off, node := fleetAdmin("off"), fleetAdmin("node")
	for name, admin := range map[string]ClusterAdmin{"关闭": off, "节点": node, "只有 C2 接口的主控": &fakeClusterAdmin{mode: "controller"}} {
		handler := clusterControl(admin, control, nil)
		for _, row := range nodeViewMatrix() {
			method, path := row.request()
			if strings.HasPrefix(path, clusterPathPrefix) {
				continue
			}
			plain := clusterServe(control, method, path, `{}`, nil)
			withHeader := clusterServe(handler, method, path, `{}`, map[string]string{ClusterNodeHeader: nodeViewTestID})
			withQuery := clusterServe(handler, method, path+"?cluster_node="+nodeViewTestID, `{}`, nil)
			if !withHeader.equal(plain) || !withQuery.equal(plain) || !bytes.Contains(plain.body, []byte(`"local"`)) {
				t.Fatalf("%s：%s %s 带选择节点的写法时应与不带相同：%d %q", name, method, path, withHeader.status, withHeader.body)
			}
		}
	}
	for _, admin := range []*fakeClusterFleet{off, node} {
		if len(admin.view.asked) != 0 || len(admin.view.audits) != 0 {
			t.Fatalf("不应向应用要目标或写审计：%v %v", admin.view.asked, admin.view.audits)
		}
	}
}
