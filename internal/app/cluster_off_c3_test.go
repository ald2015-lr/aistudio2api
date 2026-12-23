package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// clusterOffC3Request 为一个 C3 加的接口请求
type clusterOffC3Request struct {
	method, target, body string
}

// clusterOffC3Requests 为提交 6 起主控才有的管理接口（§0.10 第 4 项）：节点接口与设置同步、读设置
func clusterOffC3Requests() []clusterOffC3Request {
	return []clusterOffC3Request{
		{http.MethodPost, "/api/cluster/nodes/probe", `{"host":"node1.example.com","ssh_port":22}`},
		{http.MethodPost, "/api/cluster/nodes", `{"probe_id":"p-0123456789abcdef","password":"x"}`},
		{http.MethodGet, "/api/cluster/nodes", ""},
		{http.MethodGet, "/api/cluster/nodes/n-0a1b", ""},
		{http.MethodPost, "/api/cluster/nodes/n-0a1b/provision/retry", `{"password":"x"}`},
		{http.MethodPost, "/api/cluster/nodes/n-0a1b/restart", ""},
		{http.MethodDelete, "/api/cluster/nodes/n-0a1b?wipe=1", ""},
		{http.MethodPost, "/api/cluster/nodes/n-0a1b/reveal-admin", ""},
		{http.MethodPut, "/api/cluster/nodes/n-0a1b/capacity", `{"override":12}`},
		{http.MethodPost, "/api/cluster/settings/sync", ""},
		{http.MethodGet, "/api/cluster/settings", ""},
	}
}

// TestClusterOffC3Surfaces 集群模式关闭时 C3 加的接口与选择节点的写法都看不见（规格测试 31，§0.10 第 4 项）：提交 6 的节点接口、设置同步
// 与读设置（带管理令牌）的状态码、响应头与正文都与 GET /api/cluster/does-not-exist 相同；节点内部接口 node-settings（带不带令牌）与
// /internal/cluster/v1/does-not-exist 相同；GET /api/config、PUT /api/config（取 GET 的回答原样写回）、POST /api/proxy/test（金样场景
// 开着 IP 池，正文 {} 会测池里的出口，改用写法不对的代理：400，不连任何地址）带 X-Cluster-Node: n-0a1b 与不带相同，
// GET /api/usage/records.csv?cluster_node=n-0a1b 与不带这个参数相同，主控查看节点时会拒绝或不看节点的几类接口两种写法都与不带相同
// （规格测试 8.11）；之后没有 runtime/cluster
func TestClusterOffC3Surfaces(t *testing.T) {
	env := newClusterOffEnv(t)
	missing := env.request(http.MethodGet, "/api/cluster/does-not-exist", true, false, nil, "")
	if missing.Status != http.StatusNotFound {
		t.Fatalf("前提：没有的路径应 404：%+v", missing)
	}
	for _, request := range clusterOffC3Requests() {
		got := env.request(request.method, request.target, true, false, nil, request.body)
		if got.Status != missing.Status || !slices.Equal(got.Header, missing.Header) || got.Body != missing.Body {
			t.Fatalf("%s %s 应与没有的路径相同：%+v，没有的路径 %+v", request.method, request.target, got, missing)
		}
	}

	internalMissing := env.request(http.MethodPost, "/internal/cluster/v1/does-not-exist", false, false, nil, "{}")
	for _, header := range []map[string]string{nil, {"X-Cluster-Token": randomHexForTest(t, 32)}} {
		got := env.request(http.MethodPost, "/internal/cluster/v1/node-settings", false, false, header, `{"browser_nice":5}`)
		if got.Status != internalMissing.Status || !slices.Equal(got.Header, internalMissing.Header) || got.Body != internalMissing.Body {
			t.Fatalf("node-settings（%v）应与没有的内部路径相同：%+v，没有的路径 %+v", header, got, internalMissing)
		}
	}

	selector := map[string]string{"X-Cluster-Node": "n-0a1b"}
	raw := env.request(http.MethodGet, "/api/config", true, false, nil, "")
	same := func(name string, without, with clusterOffExchange) {
		t.Helper()
		if without.Status != with.Status || !slices.Equal(without.Header, with.Header) || without.Body != with.Body {
			t.Fatalf("%s 带选择节点的写法时应与不带相同：\n不带 %+v\n带 %+v", name, without, with)
		}
	}
	same("GET /api/config", raw, env.request(http.MethodGet, "/api/config", true, false, selector, ""))
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	request.Header.Set("X-Admin-Token", clusterOffToken)
	env.handler.ServeHTTP(recorder, request)
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || !json.Valid([]byte(body)) {
		t.Fatalf("读配置：%d %s", recorder.Code, body)
	}
	putWithout := env.request(http.MethodPut, "/api/config", true, false, nil, body)
	if putWithout.Status != http.StatusOK {
		t.Fatalf("原样写回配置：%+v", putWithout)
	}
	same("PUT /api/config", putWithout, env.request(http.MethodPut, "/api/config", true, false, selector, body))
	// 金样场景开着 IP 池，正文 {} 会测 IP 池的出口：改为一个写法不对的代理（400，不连任何地址）
	const badProxy = `{"proxy":"not a proxy"}`
	proxy := env.request(http.MethodPost, "/api/proxy/test", true, false, nil, badProxy)
	if proxy.Status != http.StatusBadRequest {
		t.Fatalf("前提：POST /api/proxy/test 写法不对的代理应 400：%+v", proxy)
	}
	same("POST /api/proxy/test", proxy, env.request(http.MethodPost, "/api/proxy/test", true, false, selector, badProxy))
	same("GET /api/usage/records.csv", env.request(http.MethodGet, "/api/usage/records.csv", true, false, nil, ""),
		env.request(http.MethodGet, "/api/usage/records.csv?cluster_node=n-0a1b", true, false, nil, ""))

	// 查看节点（提交 8）时会在主控上拒绝或不看节点的几类：节点上添加、删除账户，没有列出的路径，资料库
	for _, request := range []clusterOffC3Request{
		{http.MethodPost, "/api/accounts/bulk-delete", "{"}, {http.MethodPost, "/api/accounts/import/chrome", "{"},
		{http.MethodGet, "/api/nothing", ""}, {http.MethodGet, "/api/vault", ""}, {http.MethodGet, "/api/onboarding", ""},
	} {
		without := env.request(request.method, request.target, true, false, nil, request.body)
		same(request.method+" "+request.target, without, env.request(request.method, request.target, true, false, selector, request.body))
		same(request.method+" "+request.target+"（查询参数）", without,
			env.request(request.method, request.target+"?cluster_node=n-0a1b", true, false, nil, request.body))
	}

	if _, err := os.Lstat(filepath.Join("runtime", "cluster")); !os.IsNotExist(err) {
		t.Fatalf("集群模式关闭时不应有 runtime/cluster：%v", err)
	}
}
