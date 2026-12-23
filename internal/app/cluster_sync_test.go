package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 主控把设置同步到节点、下发浏览器 nice（cluster_sync.go，规格测试 7.1–7.11b）：
//   - 纯函数：JSON 层的合并（overlaySettings）与按容量缩放写进节点 .env 的上限；
//   - 真的节点（节点测试环境：节点模式的 runtimeManager，.env 为 nodeConfigFor 渲染的），主控直接构造，经假的连接把请求交给节点的处理器：
//     装完之后的第一次同步不用改、改了的设置写进节点的 .env、节点自己的三项不动、过载与试用档的设置同步过去；
//   - 假的节点（气泡里，synctest 的时钟）：防抖、各种触发、日志只写键名、nice 按回显补发；
//   - 主控测试环境（真的管理器）：手动同步接口、.env 里的模式写错时照样同步、热开启时按 .env 的 nice 下发。
//
// 不联网：节点都在进程里（假的连接或节点的处理器），地址只有 127.0.0.1 与 example.com

// syncTestControllerConfig 返回设置同步测试的主控配置：默认配置，WAA 后端为 go（节点不下载 Camoufox），账户目录与 API Key 为主控自己的
func syncTestControllerConfig() config.Config {
	cfg := config.Default()
	cfg.AuthStates = "auth"
	cfg.ProxyAPIKey = clusterOffAPIKey
	cfg.WAABackend = config.WAABackendGo
	return cfg
}

// syncTestRecord 返回一台装好了的节点记录（127.0.0.1:<sshPort>，节点端口 2048，8 核 32 GB）
func syncTestRecord(name string, sshPort int, added time.Time) cluster.NodeRecord {
	return cluster.NodeRecord{
		Name: name, Host: "127.0.0.1", SSHPort: sshPort, LoginUser: "root", InstallDir: "/opt/aistudio2api", NodePort: 2048,
		KeyType: "ssh-ed25519", Fingerprint: "SHA256:" + strings.Repeat("A", 43), FingerprintVerified: true,
		State: cluster.NodeRecordReady, AddedAt: added, CPUs: 8, MemTotalMB: 32 << 10, RootSetupDone: true, KeyInstalled: true,
	}
}

// configObjectForTest 返回配置在 /api/config 里的对象（与节点的 GET 回答同一种表示）
func configObjectForTest(t *testing.T, cfg config.Config) map[string]any {
	t.Helper()
	object, err := syncObjectOf(runtimeConfigDTO(cfg))
	if err != nil {
		t.Fatal(err)
	}
	return object
}

// TestOverlaySettings JSON 层的合并（规格测试 7.1，N20）：主控的全局设置覆盖节点的；节点自己的三项（监听地址、API 密钥、账户目录）留着；
// 只读字段两边都去掉、不算改了；容量字段换成算好的；节点没有的键（节点的程序比主控旧）不带、不算改了，节点有而主控没有的键留着；
// changed 只有键名、按名字排序；数字按 json.Number 的原文比较（7 与 7.0 不同）。试用档两项（main ea290bf）：/api/config 在 learn、7 时
// 不返回，比较之前两边补上默认值——两边都没有时不算改了，主控改回默认值时节点的 off、0 改回 learn、7（不补的话永远改不回来），主控为 off
// 时节点没有的两项改成 off
func TestOverlaySettings(t *testing.T) {
	number := func(text string) json.Number { return json.Number(text) }
	base := func() map[string]any {
		return map[string]any{"request_timeout": "5m0s", "warm_worker_limit": number("4"), "max_active_workers": number("10")}
	}
	capacity := map[string]int{"warm_worker_limit": 2, "max_active_workers": 6}
	rows := []struct {
		name             string
		controller, node func() map[string]any
		capacity         map[string]int
		want             map[string]any
		changed          []string
	}{
		{"全局设置覆盖", func() map[string]any { c := base(); c["request_timeout"] = "7m0s"; return c }, base, nil,
			map[string]any{"request_timeout": "7m0s", "warm_worker_limit": number("4"), "max_active_workers": number("10")},
			[]string{"request_timeout"}},
		{"节点自己的三项留着", func() map[string]any {
			c := base()
			c["listen_addr"], c["proxy_api_key"], c["auth_states"] = "127.0.0.1:9999", "controller-key", "controller-auth"
			return c
		}, func() map[string]any {
			n := base()
			n["listen_addr"], n["proxy_api_key"], n["auth_states"] = "127.0.0.1:2048", "node-key", "auth"
			return n
		}, nil, map[string]any{"request_timeout": "5m0s", "warm_worker_limit": number("4"), "max_active_workers": number("10"),
			"listen_addr": "127.0.0.1:2048", "proxy_api_key": "node-key", "auth_states": "auth"}, nil},
		{"只读字段去掉", func() map[string]any {
			c := base()
			c["service_restart_required"], c["tier_rule_hints"], c["invalid_config"] = true, []any{"x"}, []any{"y"}
			return c
		}, func() map[string]any {
			n := base()
			n["active_listen_addr"], n["management_restart_required"], n["active_proxy_api_key"] = "127.0.0.1:2048", true, "node-key"
			return n
		}, nil, base(), nil},
		{"容量字段换成算好的", func() map[string]any {
			c := base()
			c["warm_worker_limit"], c["max_active_workers"] = number("40"), number("100")
			return c
		}, base, capacity, map[string]any{"request_timeout": "5m0s", "warm_worker_limit": number("2"), "max_active_workers": number("6")},
			[]string{"max_active_workers", "warm_worker_limit"}},
		{"节点没有的键不带也不算改了、节点多的键留着", func() map[string]any {
			c := base()
			c["future_key"], c["request_timeout"] = true, "7m0s"
			return c
		}, func() map[string]any { n := base(); n["node_extra"] = "kept"; return n }, nil,
			map[string]any{"request_timeout": "7m0s", "warm_worker_limit": number("4"), "max_active_workers": number("10"),
				"node_extra": "kept"}, []string{"request_timeout"}},
		{"只差节点没有的键时不算改了", func() map[string]any { c := base(); c["future_key"] = true; return c }, base, nil, base(), nil},
		{"节点没有的容量字段同样不带", base, func() map[string]any { n := base(); delete(n, "max_active_workers"); return n }, capacity,
			map[string]any{"request_timeout": "5m0s", "warm_worker_limit": number("2")}, []string{"warm_worker_limit"}},
		{"数字按原文比较", func() map[string]any { c := base(); c["min_output_tokens"] = number("7.0"); return c },
			func() map[string]any { n := base(); n["min_output_tokens"] = number("7"); return n }, nil,
			map[string]any{"request_timeout": "5m0s", "warm_worker_limit": number("4"), "max_active_workers": number("10"),
				"min_output_tokens": number("7.0")}, []string{"min_output_tokens"}},
		{"试用档两边都是默认值", base, base, nil, base(), nil},
		{"试用档改回默认值", base, func() map[string]any {
			n := base()
			n["trial_plan_mode"], n["trial_plan_recheck_days"] = config.TrialPlanModeOff, number("0")
			return n
		}, nil, base(), []string{"trial_plan_mode", "trial_plan_recheck_days"}},
		{"试用档改成 off", func() map[string]any {
			c := base()
			c["trial_plan_mode"], c["trial_plan_recheck_days"] = config.TrialPlanModeOff, number("0")
			return c
		}, base, nil, map[string]any{"request_timeout": "5m0s", "warm_worker_limit": number("4"), "max_active_workers": number("10"),
			"trial_plan_mode": config.TrialPlanModeOff, "trial_plan_recheck_days": number("0")},
			[]string{"trial_plan_mode", "trial_plan_recheck_days"}},
		{"试用档只改天数", func() map[string]any { c := base(); c["trial_plan_recheck_days"] = number("30"); return c }, base, nil,
			map[string]any{"request_timeout": "5m0s", "warm_worker_limit": number("4"), "max_active_workers": number("10"),
				"trial_plan_recheck_days": number("30")}, []string{"trial_plan_recheck_days"}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			controller, node := row.controller(), row.node()
			nodeBefore := maps2JSON(t, node)
			body, changed := overlaySettings(controller, node, row.capacity)
			want := row.want
			if _, ok := want["trial_plan_mode"]; !ok {
				want["trial_plan_mode"] = config.TrialPlanModeLearn
			}
			if _, ok := want["trial_plan_recheck_days"]; !ok {
				want["trial_plan_recheck_days"] = number(strconv.Itoa(config.DefaultTrialPlanRecheckDays))
			}
			if !reflect.DeepEqual(body, want) {
				t.Fatalf("要 PUT 的对象：\n%v\n期望\n%v", body, want)
			}
			if !slices.Equal(changed, row.changed) {
				t.Fatalf("改了的键：%q，期望 %q", changed, row.changed)
			}
			if maps2JSON(t, node) != nodeBefore {
				t.Fatal("合并不应改动传进来的节点对象")
			}
		})
	}
	// changed 只有键名：取值（含凭据）不在里面
	controller, node := base(), base()
	controller["proxy"], node["proxy"] = "http://user-x:pw-x@proxy.example.com:8080", ""
	if _, changed := overlaySettings(controller, node, nil); !slices.Equal(changed, []string{"proxy"}) {
		t.Fatalf("改了的键只应有 proxy：%q", changed)
	}
}

// maps2JSON 返回对象的 JSON（比较有没有被改动）
func maps2JSON(t *testing.T, object map[string]any) string {
	t.Helper()
	data, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestSyncCapacityKeysMatchConfig 容量字段的键与 /api/config 里各号池上限的键一一对应（syncCapacityKeys、syncCapacityFields 与
// runtimeConfigDTO 的字段名），节点专属与只读字段也都是 /api/config 里真有的键
func TestSyncCapacityKeysMatchConfig(t *testing.T) {
	object := configObjectForTest(t, syncTestControllerConfig())
	fields := syncCapacityFields(workerLimitsOf(syncTestControllerConfig()))
	if len(fields) != len(syncCapacityKeys) {
		t.Fatalf("容量字段 %d 个，键 %d 个", len(fields), len(syncCapacityKeys))
	}
	for _, key := range syncCapacityKeys {
		value, ok := fields[key]
		if !ok || object[key] != json.Number(strconv.Itoa(value)) {
			t.Fatalf("容量字段 %s：%v，/api/config 里为 %v", key, value, object[key])
		}
	}
	for _, key := range append(slices.Clone(syncNodeOnlyKeys), "active_listen_addr", "active_proxy_api_key",
		"management_restart_required", "service_restart_required") {
		if _, ok := object[key]; !ok {
			t.Fatalf("/api/config 里没有 %s", key)
		}
	}
}

// TestCapacityIntoNodeEnv 容量缩放进节点的 .env（规格测试 7.10，D34）：16 核 64 GB、主控为默认值时 C = min(16×3, ⌊(64×0.85−6)÷0.9⌋)
// = 48，在用分区的峰值合计为 C − 4 = 44；渲染出的 .env 读回之后照样通过校验，常驻不超过峰值。同步时按状态里的机器指标（16 核 64 GB）
// 算出的容量字段与装机时的相同
func TestCapacityIntoNodeEnv(t *testing.T) {
	controller := syncTestControllerConfig()
	record := syncTestRecord("n1", 22, time.Now())
	record.CPUs, record.MemTotalMB = 16, 64<<10
	secrets := cluster.NewNodeSecrets(randomHexForTest(t, 32), randomHexForTest(t, 32), "")
	nodeCfg, err := nodeConfigFor(controller, record, secrets)
	if err != nil {
		t.Fatal(err)
	}
	peak := 0
	for _, partition := range []cluster.PartitionLimits{workerLimitsOf(nodeCfg).Normal, workerLimitsOf(nodeCfg).Ultra,
		workerLimitsOf(nodeCfg).Pro, workerLimitsOf(nodeCfg).Extra} {
		if partition.Active {
			peak += partition.Max
			if partition.Warm > partition.Max {
				t.Fatalf("常驻 %d 超过峰值 %d", partition.Warm, partition.Max)
			}
		}
	}
	if peak != 44 {
		t.Fatalf("在用分区的峰值合计应为 44：%d（%+v）", peak, workerLimitsOf(nodeCfg))
	}
	data, err := nodeCfg.RenderEnv()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil || len(loaded.Invalid) != 0 {
		t.Fatalf("节点的 .env 读回：%v %+v", err, loaded.Invalid)
	}
	if err := loaded.Validate(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "\nMAX_ACTIVE_WORKERS="+strconv.Itoa(nodeCfg.MaxActiveWorkers)+"\n") {
		t.Fatalf(".env 里应有缩放之后的峰值：\n%s", data)
	}

	f := newClusterFleet(&clusterControllerRuntime{dir: t.TempDir(), now: time.Now})
	node := f.node("n-0a1b2c3d")
	node.live.status = &cluster.NodeStatus{Host: &cluster.HostStats{CPUs: 16, MemTotalMB: 64 << 10}}
	host := f.syncCapacity(node, record, capacityParamsOf(controller))
	if want := syncCapacityFields(workerLimitsOf(loaded)); !reflect.DeepEqual(host, want) {
		t.Fatalf("同步的容量字段 %v 与装机时的 %v 不同", host, want)
	}
	if unscaled := syncCapacityFields(workerLimitsOf(controller)); reflect.DeepEqual(host, unscaled) {
		t.Fatal("测试前提：主控自己的上限与缩放之后的不同")
	}
}

// syncFakeNode 为设置同步测试的假节点（不经 SSH）：回答状态查询（节点令牌；node_id 为 reportID，空时为 id；refuseStatus 不为空时回 409
// 与这个正文，不给状态；failStatus 为真时回 500，同样不给状态）、node-settings（记下 nice，
// 之后的状态回显它；holdNice 时不改回显）与 /api/config（管理令牌；GET 回答记下的设置，getCode 不为 0 时回答这个状态码；PUT 记下正文，
// putCode 不为 0 时回答这个状态码与 putError，否则回答正文与 restart 给的 service_restart_required）
type syncFakeNode struct {
	t       *testing.T
	id      string
	record  cluster.NodeRecord
	secrets cluster.NodeSecrets

	mu           sync.Mutex
	config       map[string]any
	gets, puts   int
	bodies       []map[string]any
	nice         *int
	niceSends    []int
	holdNice     bool
	boot         time.Time
	statuses     int
	getCode      int
	putCode      int
	putError     string
	restart      bool
	unreachable  bool
	reportID     string
	refuseStatus string
	failStatus   bool
	events       func(fleet.ConnEvent)
	// other 回答其余的管理接口（查看节点的测试；nil 时这样的请求算测试失败）
	other func(request *http.Request, body []byte) (int, string)
}

// newSyncFakeNode 返回一台装好了的假节点：设置为主控配置经 nodeConfigFor 换算的（与装机写的节点 .env 相同）
func newSyncFakeNode(t *testing.T, id string, record cluster.NodeRecord, controller config.Config) *syncFakeNode {
	t.Helper()
	node := &syncFakeNode{t: t, id: id, record: record, boot: time.Now().Add(-time.Hour),
		secrets: cluster.NewNodeSecrets(randomHexForTest(t, 32), randomHexForTest(t, 32), randomHexForTest(t, 32))}
	nodeCfg, err := nodeConfigFor(controller, record, node.secrets)
	if err != nil {
		t.Fatal(err)
	}
	node.config = configObjectForTest(t, nodeCfg)
	return node
}

// set 改假节点的状态
func (node *syncFakeNode) set(change func(node *syncFakeNode)) {
	node.mu.Lock()
	defer node.mu.Unlock()
	change(node)
}

// counts 返回 /api/config 的 GET 与 PUT 次数
func (node *syncFakeNode) counts() (gets, puts int) {
	node.mu.Lock()
	defer node.mu.Unlock()
	return node.gets, node.puts
}

// lastBody 返回最近一次 PUT 的正文（没有时为 nil）
func (node *syncFakeNode) lastBody() map[string]any {
	node.mu.Lock()
	defer node.mu.Unlock()
	if len(node.bodies) == 0 {
		return nil
	}
	return node.bodies[len(node.bodies)-1]
}

// sentNice 返回收到的 node-settings
func (node *syncFakeNode) sentNice() []int {
	node.mu.Lock()
	defer node.mu.Unlock()
	return slices.Clone(node.niceSends)
}

// syncFakeConn 为到假节点的连接
type syncFakeConn struct {
	node *syncFakeNode
}

func (conn syncFakeConn) Health() fleet.ConnHealth {
	return fleet.ConnHealth{Connected: true, PoolSize: 2}
}
func (conn syncFakeConn) Close() error { return nil }

func (conn syncFakeConn) RoundTrip(request *http.Request) (*http.Response, error) {
	node := conn.node
	var data []byte
	if request.Body != nil {
		var err error
		if data, err = io.ReadAll(request.Body); err != nil {
			return nil, err
		}
	}
	answer := func(code int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	}
	node.mu.Lock()
	defer node.mu.Unlock()
	switch request.URL.Path {
	case clusterStatusPath, clusterNodeSettingsPath:
		if request.Header.Get(api.ClusterTokenHeader) != node.secrets.NodeToken() {
			node.t.Errorf("%s 的节点令牌不对", request.URL.Path)
			return answer(http.StatusUnauthorized, `{}`)
		}
	case clusterConfigPath:
		if request.Header.Get("X-Admin-Token") != node.secrets.AdminToken() {
			return answer(http.StatusUnauthorized, `{"error":{"code":"unauthorized","message":"管理令牌不对"}}`)
		}
	default:
		if node.other != nil {
			return answer(node.other(request, data))
		}
		node.t.Errorf("假节点不认的请求：%s %s", request.Method, request.URL.Path)
		return answer(http.StatusNotFound, `{}`)
	}
	switch {
	case request.URL.Path == clusterStatusPath:
		node.statuses++
		if node.failStatus {
			return answer(http.StatusInternalServerError, `{}`)
		}
		if node.refuseStatus != "" {
			return answer(http.StatusConflict, node.refuseStatus)
		}
		loopback := true
		now := time.Now()
		reported := node.id
		if node.reportID != "" {
			reported = node.reportID
		}
		status := cluster.NodeStatus{
			NodeID: reported, ClusterProto: cluster.ProtoVersion(), State: cluster.NodeStateInert, InertReason: cluster.InertUnclaimed,
			Service: "stopped", Time: now, BootMS: now.Sub(node.boot).Milliseconds(), ListenLoopback: &loopback,
			Host: &cluster.HostStats{CPUs: node.record.CPUs, MemTotalMB: node.record.MemTotalMB}, Accounts: &cluster.AccountCounts{},
		}
		if node.nice != nil {
			nice := *node.nice
			status.BrowserNice = &nice
		}
		payload, err := json.Marshal(status)
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, string(payload))
	case request.URL.Path == clusterNodeSettingsPath:
		var settings cluster.NodeSettings
		if json.Unmarshal(data, &settings) != nil || settings.Validate() != nil {
			node.t.Errorf("node-settings 的正文不对：%q", data)
			return answer(http.StatusBadRequest, `{}`)
		}
		node.niceSends = append(node.niceSends, *settings.BrowserNice)
		if !node.holdNice {
			nice := *settings.BrowserNice
			node.nice = &nice
		}
		return answer(http.StatusOK, `{"applied":true}`)
	case request.Method == http.MethodGet:
		node.gets++
		if node.getCode != 0 {
			return answer(node.getCode, `{"error":{"code":"internal","message":"x"}}`)
		}
		payload, err := json.Marshal(node.config)
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, string(payload))
	case request.Method == http.MethodPut:
		node.puts++
		body, err := decodeSyncObject(data)
		if err != nil {
			node.t.Errorf("PUT 的正文不对：%v", err)
			return answer(http.StatusBadRequest, `{}`)
		}
		node.bodies = append(node.bodies, body)
		if node.putCode != 0 {
			return answer(node.putCode, node.putError)
		}
		node.config = body
		reply := maps2Clone(body)
		reply["service_restart_required"] = node.restart
		reply["management_restart_required"] = false
		payload, err := json.Marshal(reply)
		if err != nil {
			return nil, err
		}
		return answer(http.StatusOK, string(payload))
	}
	node.t.Errorf("假节点不认的请求：%s %s", request.Method, request.URL.Path)
	return answer(http.StatusNotFound, `{}`)
}

// maps2Clone 返回对象的浅拷贝
func maps2Clone(object map[string]any) map[string]any {
	clone := make(map[string]any, len(object))
	for key, value := range object {
		clone[key] = value
	}
	return clone
}

// syncFakeFleet 为一组假节点（按 SSH 地址找）：作为节点管理的 connect，连不上的（unreachable）返回错误
type syncFakeFleet struct {
	mu    sync.Mutex
	nodes map[string]*syncFakeNode
	dials map[string]int
}

// add 登记一台假节点（地址为记录的 host:ssh_port）
func (fakes *syncFakeFleet) add(node *syncFakeNode) {
	fakes.mu.Lock()
	defer fakes.mu.Unlock()
	if fakes.nodes == nil {
		fakes.nodes, fakes.dials = make(map[string]*syncFakeNode), make(map[string]int)
	}
	fakes.nodes[node.record.Host+":"+strconv.Itoa(node.record.SSHPort)] = node
}

// connect 为节点管理的 connect（代替 fleet.Dial）
func (fakes *syncFakeFleet) connect(_ context.Context, opts fleet.ConnOptions) (clusterNodeConn, error) {
	fakes.mu.Lock()
	node := fakes.nodes[opts.Addr]
	fakes.dials[opts.Addr]++
	fakes.mu.Unlock()
	if node == nil {
		return nil, errors.New("测试：没有这台假节点")
	}
	node.mu.Lock()
	defer node.mu.Unlock()
	if node.unreachable {
		return nil, errors.New("测试：连不上")
	}
	node.events = opts.Events
	return syncFakeConn{node: node}, nil
}

// writeSyncTestState 在 dir（runtime/cluster）里写主控身份、节点记录与各节点的秘密（主控密钥不写：连接换成假的）
func writeSyncTestState(t *testing.T, dir string, nodes ...*syncFakeNode) cluster.ControllerState {
	t.Helper()
	state := fleetTestState(t, dir)
	secretsDir := filepath.Join(dir, clusterSecretsDir, clusterNodeSecretsDir)
	if _, err := cluster.EnsureDir(filepath.Dir(secretsDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := cluster.EnsureDir(secretsDir); err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes {
		if err := state.SetNodeRecord(node.id, node.record); err != nil {
			t.Fatal(err)
		}
		data, err := node.secrets.EncodeFile()
		if err != nil {
			t.Fatal(err)
		}
		if err := cluster.WriteFileAtomic(filepath.Join(secretsDir, node.id+".json"), data); err != nil {
			t.Fatal(err)
		}
	}
	writeFleetTestState(t, dir, state)
	return state
}

// clusterSyncEnv 为气泡里的设置同步测试环境：主控的运行状态（测试直接构造，没有管理器，主控设置为 cfg）、启动了的节点管理与几台假节点
type clusterSyncEnv struct {
	t          *testing.T
	cfg        config.Config
	dir        string
	controller *clusterControllerRuntime
	fleet      *clusterFleet
	fakes      *syncFakeFleet
	nodes      []*syncFakeNode

	mu   sync.Mutex
	logs []string
}

// newClusterSyncEnv 在气泡里建好 count 台装好了的假节点（n1、n2…，按顺序添加）与主控，prepare 不为 nil 时在启动之前改假节点，启动节点管理
// （轮询协程连上、查询状态、下发 nice、重新连上的那次同步），等到都停下
func newClusterSyncEnv(t *testing.T, cfg config.Config, count int, prepare func(nodes []*syncFakeNode)) *clusterSyncEnv {
	t.Helper()
	env := &clusterSyncEnv{t: t, cfg: cfg, dir: filepath.Join(t.TempDir(), "runtime", "cluster"), fakes: &syncFakeFleet{}}
	added := time.Now()
	for index := range count {
		id := "n-0000000" + strconv.Itoa(index+1)
		node := newSyncFakeNode(t, id, syncTestRecord("n"+strconv.Itoa(index+1), 2201+index, added.Add(time.Duration(index)*time.Second)), cfg)
		env.nodes = append(env.nodes, node)
		env.fakes.add(node)
	}
	state := writeSyncTestState(t, env.dir, env.nodes...)
	tables, _, err := cluster.OpenTables(env.dir)
	if err != nil {
		t.Fatal(err)
	}
	env.controller = newClusterControllerRuntime(env.dir, tables, state, false, nil, time.Now)
	env.controller.log = func(_, message string) {
		env.mu.Lock()
		env.logs = append(env.logs, message)
		env.mu.Unlock()
	}
	env.fleet = env.controller.fleet
	env.fleet.connect = env.fakes.connect
	if prepare != nil {
		prepare(env.nodes)
	}
	env.fleet.start(context.Background(), cfg)
	t.Cleanup(env.fleet.stop)
	synctest.Wait()
	return env
}

// save 模拟主控保存了设置（change 改主控的配置，之后 settingsChanged），等到都停下
func (env *clusterSyncEnv) save(change func(cfg *config.Config)) {
	env.t.Helper()
	change(&env.cfg)
	env.controller.settingsChanged(env.cfg)
	synctest.Wait()
}

// logLines 返回以 prefix 开头的多服务器日志
func (env *clusterSyncEnv) logLines(prefix string) []string {
	env.mu.Lock()
	defer env.mu.Unlock()
	var lines []string
	for _, line := range env.logs {
		if strings.HasPrefix(line, prefix) {
			lines = append(lines, line)
		}
	}
	return lines
}

// fleetNode 返回第 index 台节点在节点管理里的运行状态
func (env *clusterSyncEnv) fleetNode(index int) *fleetNode {
	env.t.Helper()
	node, ok := env.fleet.lookup(env.nodes[index].id)
	if !ok {
		env.t.Fatalf("节点管理里没有 %s", env.nodes[index].id)
	}
	return node
}

// TestSettingsSyncTriggers 同步的触发（规格测试 7.6，D48，synctest 的时钟）：
//   - 连上之后同步一次（主控启动、重新开启时；装完之后没有要改的，只 GET）；
//   - 2 秒内保存 3 次：最后一次之后 2 秒同步一次，每台一次 GET、一次 PUT；
//   - 改容量参数（CLUSTER_BROWSERS_PER_CORE）：各号池的上限按新的容量缩放之后下发；
//   - 改容量覆盖值：只同步这一台，立即；
//   - 节点进程重启：同步一次，30 秒内再重启不再同步、到 30 秒时补一次；同步说要重启的，看到节点进程重启之后不再提示；
//   - 重新连上（控制连接断开又连上）：同步一次；
//   - 装机中的节点不同步；连不上的节点自动同步时跳过，手动同步的结果里为 cluster_node_unreachable
func TestSettingsSyncTriggers(t *testing.T) {
	t.Run("连上之后与防抖", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newClusterSyncEnv(t, syncTestControllerConfig(), 2, nil)
			for index, node := range env.nodes {
				gets, puts := node.counts()
				if gets != 1 || puts != 0 {
					t.Fatalf("节点 %d 连上之后应同步一次、没有要改的：GET %d、PUT %d", index, gets, puts)
				}
				if last := env.fleetNode(index).syncNodeDTO(); last == nil || !last.OK || last.Reason != clusterSyncReasonReconnect {
					t.Fatalf("节点 %d 最近一次同步：%+v", index, last)
				}
			}
			if lines := env.logLines("集群：设置已同步到节点"); len(lines) != 0 {
				t.Fatalf("没有要改的同步不写 L43：%q", lines)
			}
			for _, timeout := range []time.Duration{6 * time.Minute, 7 * time.Minute, 8 * time.Minute} {
				env.save(func(cfg *config.Config) { cfg.RequestTimeout = timeout })
				step(time.Second)
			}
			step(900 * time.Millisecond)
			for index, node := range env.nodes {
				if gets, puts := node.counts(); gets != 1 || puts != 0 {
					t.Fatalf("最后一次保存之后 2 秒之内不应同步：节点 %d GET %d、PUT %d", index, gets, puts)
				}
			}
			step(200 * time.Millisecond)
			for index, node := range env.nodes {
				gets, puts := node.counts()
				body := node.lastBody()
				if gets != 2 || puts != 1 || body["request_timeout"] != "8m0s" {
					t.Fatalf("最后一次保存之后 2 秒应同步一次：节点 %d GET %d、PUT %d、%v", index, gets, puts, body["request_timeout"])
				}
				if last := env.fleetNode(index).syncNodeDTO(); !last.OK || last.Reason != clusterSyncReasonSave ||
					!slices.Equal(last.Changed, []string{"request_timeout"}) {
					t.Fatalf("节点 %d 最近一次同步：%+v", index, last)
				}
			}
			if lines := env.logLines("集群：设置已同步到节点"); !slices.Equal(lines, []string{clusterLogSettingsSynced(2, 0, 0)}) {
				t.Fatalf("L43：%q", lines)
			}
		})
	})

	t.Run("容量参数与覆盖值", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newClusterSyncEnv(t, syncTestControllerConfig(), 2, nil)
			env.save(func(cfg *config.Config) { cfg.Cluster.BrowsersPerCore = "1" })
			step(clusterSyncDebounce)
			params := capacityParamsOf(env.cfg)
			capacity, _ := nodeCapacity(env.nodes[0].record, nil, params)
			scaled, _ := cluster.ScaleLimits(params.limits, capacity)
			want := syncCapacityFields(scaled)
			if capacity != 8 {
				t.Fatalf("测试前提：每核 1 个时 8 核的容量为 8：%d", capacity)
			}
			for index, node := range env.nodes {
				body := node.lastBody()
				for key, value := range want {
					if body[key] != json.Number(strconv.Itoa(value)) {
						t.Fatalf("节点 %d 的 %s 应按新的容量缩放为 %d：%v", index, key, value, body[key])
					}
				}
			}

			_, before := env.nodes[1].counts()
			if _, err := env.fleet.setCapacity(context.Background(), env.nodes[0].id, 12, api.ClusterRequestMeta{From: "127.0.0.1"}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			record, _ := env.controller.nodeRecord(env.nodes[0].id)
			scaled, _ = cluster.ScaleLimits(params.limits, 12)
			body := env.nodes[0].lastBody()
			if record.CapacityOverride != 12 || body["max_active_workers"] != json.Number(strconv.Itoa(scaled.Normal.Max)) {
				t.Fatalf("容量覆盖值应立即同步到这一台：%+v %v", record.CapacityOverride, body["max_active_workers"])
			}
			if last := env.fleetNode(0).syncNodeDTO(); last.Reason != clusterSyncReasonCapacity {
				t.Fatalf("最近一次同步的起因：%+v", last)
			}
			if _, after := env.nodes[1].counts(); after != before {
				t.Fatalf("容量覆盖值只同步这一台：另一台 PUT %d → %d", before, after)
			}
		})
	})

	t.Run("节点进程重启与重新连上", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, nil)
			node := env.nodes[0]
			node.set(func(node *syncFakeNode) { node.restart = true })
			env.save(func(cfg *config.Config) { cfg.WAABackend = config.WAABackendCamoufox })
			step(clusterSyncDebounce)
			if last := env.fleetNode(0).syncNodeDTO(); !last.OK || !last.RestartRequired ||
				!env.fleetNode(0).live.snapshot().RestartRequired {
				t.Fatalf("节点说要重启时应提示：%+v", last)
			}
			// 这一次同步读不出节点的设置（失败的同步不改“要重启”）：提示是因为看到节点进程重启才清掉的
			node.set(func(node *syncFakeNode) { node.restart, node.getCode = false, http.StatusInternalServerError })
			step(30 * time.Second)
			gets, _ := node.counts()
			node.set(func(node *syncFakeNode) { node.boot = time.Now() })
			step(clusterPollInterval)
			if after, _ := node.counts(); after != gets+1 {
				t.Fatalf("节点进程重启之后应同步一次：GET %d → %d", gets, after)
			}
			if last := env.fleetNode(0).syncNodeDTO(); last.Reason != clusterSyncReasonBoot || last.OK ||
				env.fleetNode(0).live.snapshot().RestartRequired {
				t.Fatalf("重启之后的同步：%+v，要重启的提示应清掉", last)
			}
			node.set(func(node *syncFakeNode) { node.getCode = 0 })
			step(10 * time.Second)
			node.set(func(node *syncFakeNode) { node.boot = time.Now() })
			step(clusterPollInterval)
			if after, _ := node.counts(); after != gets+1 {
				t.Fatalf("30 秒之内再重启不应再同步：GET %d → %d", gets+1, after)
			}
			step(15 * time.Second)
			if after, _ := node.counts(); after != gets+2 {
				t.Fatalf("到 30 秒时应补同步一次：GET %d", after)
			}

			step(30 * time.Second)
			before, _ := node.counts()
			node.mu.Lock()
			events := node.events
			node.mu.Unlock()
			events(fleet.ConnEvent{Kind: fleet.ConnControlClosed})
			events(fleet.ConnEvent{Kind: fleet.ConnReconnected})
			synctest.Wait()
			step(clusterPollInterval)
			if after, _ := node.counts(); after != before+1 {
				t.Fatalf("重新连上之后应同步一次：GET %d → %d", before, after)
			}
			if last := env.fleetNode(0).syncNodeDTO(); last.Reason != clusterSyncReasonReconnect {
				t.Fatalf("重新连上之后的同步：%+v", last)
			}
		})
	})

	t.Run("装机中与连不上", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newClusterSyncEnv(t, syncTestControllerConfig(), 3, func(nodes []*syncFakeNode) {
				nodes[2].unreachable = true
			})
			if err := env.controller.updateNodeRecord(env.nodes[1].id, func(record *cluster.NodeRecord) bool {
				record.State = cluster.NodeRecordProvisioning
				return true
			}); err != nil {
				t.Fatal(err)
			}
			if env.fleetNode(2).transport.Load() != nil {
				t.Fatal("测试前提：第 3 台没有连着")
			}
			before := make([]int, 3)
			for index, node := range env.nodes {
				before[index], _ = node.counts()
			}
			env.save(func(cfg *config.Config) { cfg.RequestTimeout = 9 * time.Minute })
			step(clusterSyncDebounce)
			for index, node := range env.nodes {
				gets, _ := node.counts()
				if want := before[index] + map[bool]int{true: 1}[index == 0]; gets != want {
					t.Fatalf("自动同步只应同步第 1 台：节点 %d GET %d → %d", index, before[index], gets)
				}
			}
			if lines := env.logLines("集群：节点 "); slices.ContainsFunc(lines, func(line string) bool {
				return strings.Contains(line, "设置同步失败")
			}) {
				t.Fatalf("自动同步跳过的节点不写 L44：%q", lines)
			}

			result, err := env.fleet.syncManual(context.Background(), api.ClusterRequestMeta{From: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Nodes) != 2 || !result.Nodes[0].OK || result.Nodes[0].ID != env.nodes[0].id ||
				result.Nodes[1].OK || result.Nodes[1].ID != env.nodes[2].id || result.Nodes[1].Code != clusterNodeUnreachableCode ||
				result.Nodes[1].Error != "集群：节点 n3 现在连不上" || result.Nodes[1].Reason != clusterSyncReasonManual {
				t.Fatalf("手动同步的结果（装机中的不列出，连不上的写明）：%+v", result.Nodes)
			}
			if lines := env.logLines("集群：节点 n3 设置同步失败"); !slices.Equal(lines, []string{clusterLogNodeSyncFailed("n3", "现在连不上")}) {
				t.Fatalf("L44：%q", lines)
			}
			if lines := env.logLines("集群：设置已同步到节点"); len(lines) == 0 || lines[len(lines)-1] != clusterLogSettingsSynced(1, 1, 0) {
				t.Fatalf("手动同步写 L43：%q", lines)
			}
			if last := env.fleetNode(2).syncNodeDTO(); last == nil || last.OK || last.Code != clusterNodeUnreachableCode {
				t.Fatalf("连不上的节点的最近一次同步：%+v", last)
			}
			entries := readAuditForTest(t, env.dir)
			if len(entries) == 0 || entries[len(entries)-1].Action != "settings.sync" || entries[len(entries)-1].Result != "error" ||
				entries[len(entries)-1].Code != clusterSyncFailedCode {
				t.Fatalf("手动同步的审计：%+v", entries)
			}
		})
	})
}

// TestSettingsSyncLogsKeyNamesOnly 日志与结果只写键名（规格测试 7.5，SYNC4）：主控的 PROXY 换成带账号密码的，一台节点照常同步（结果里
// 改了的只有 proxy），另一台改设置时回 400、说明里带着这串凭据：L43、L44、同步结果与节点详情里都只有键名与错误码，任何地方都没有
// 账号、密码与它们的编码写法
func TestSettingsSyncLogsKeyNamesOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newClusterSyncEnv(t, syncTestControllerConfig(), 2, nil)
		user, password := "user-"+randomHexForTest(t, 6), "pw-"+randomHexForTest(t, 6)
		proxy := "http://" + user + ":" + password + "@proxy.example.com:8080"
		env.nodes[1].set(func(node *syncFakeNode) {
			node.putCode = http.StatusBadRequest
			node.putError = `{"error":{"code":"invalid_config","message":"PROXY 无效: ` + proxy + `"}}`
		})
		env.save(func(cfg *config.Config) { cfg.Proxy = proxy })
		step(clusterSyncDebounce)
		if body := env.nodes[0].lastBody(); body["proxy"] != proxy {
			t.Fatalf("代理应经隧道下发到节点：%v", body["proxy"])
		}
		ok := env.fleetNode(0).syncNodeDTO()
		failed := env.fleetNode(1).syncNodeDTO()
		if !ok.OK || !slices.Equal(ok.Changed, []string{"proxy"}) {
			t.Fatalf("成功的一台：%+v", ok)
		}
		if failed.OK || failed.Error != "改节点的设置失败：节点回答 HTTP 400（invalid_config）" {
			t.Fatalf("失败的一台：%+v", failed)
		}
		synced := env.logLines("集群：设置已同步到节点")
		failures := env.logLines("集群：节点 n2 设置同步失败")
		if !slices.Equal(synced, []string{clusterLogSettingsSynced(1, 1, 0)}) ||
			!slices.Equal(failures, []string{clusterLogNodeSyncFailed("n2", failed.Error)}) {
			t.Fatalf("L43 %q、L44 %q", synced, failures)
		}
		result, err := env.fleet.syncManual(context.Background(), api.ClusterRequestMeta{})
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		detail, err := env.fleet.nodeDetail(env.nodes[1].id)
		if err != nil {
			t.Fatal(err)
		}
		detailData, err := json.Marshal(detail)
		if err != nil {
			t.Fatal(err)
		}
		env.mu.Lock()
		logs := strings.Join(env.logs, "\n")
		env.mu.Unlock()
		for _, form := range []string{user, password, url.QueryEscape(password), "proxy.example.com"} {
			for name, text := range map[string]string{"日志": logs, "同步结果": string(data), "节点详情": string(detailData)} {
				if strings.Contains(text, form) {
					t.Fatalf("%s里不应有代理的账号、密码或地址（%q）：%s", name, form, text)
				}
			}
		}
	})
}

// TestNiceDeliveredUntilEchoed nice 按回显补发（规格测试 7.7，D10）：期望 7——回显没有时发一次，之后回显 7、不再发；节点不改回显（一直
// 报 5）时每次状态发一次，其间叫醒轮询协程也不多发；改了期望（9）时立即发，不等下一次状态；记录为装机中时不发（connect 时发）
func TestNiceDeliveredUntilEchoed(t *testing.T) {
	desired := func(nice int) *clusterFleetSettings {
		cfg := config.Default()
		cfg.Cluster.BrowserNice = strconv.Itoa(nice)
		return clusterSettingsOf(cfg, &cfg)
	}
	t.Run("回显没有", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newPollTestEnv(t, pollTestRecord(t))
			env.fleet.settings.Store(desired(7))
			env.startNode()
			step(3 * clusterPollInterval)
			env.mu.Lock()
			sends := slices.Clone(env.niceSends)
			env.mu.Unlock()
			if !slices.Equal(sends, []int{7}) || env.requestCount() != 4 {
				t.Fatalf("回显没有时发一次、之后回显 7 不再发：%v（状态 %d 次）", sends, env.requestCount())
			}
			env.fleet.settingsChanged(*desired(9).saved)
			synctest.Wait()
			env.mu.Lock()
			sends = slices.Clone(env.niceSends)
			env.mu.Unlock()
			if !slices.Equal(sends, []int{7, 9}) {
				t.Fatalf("改了期望时应立即发：%v", sends)
			}
			step(2 * clusterPollInterval)
			env.mu.Lock()
			sends = slices.Clone(env.niceSends)
			env.mu.Unlock()
			if !slices.Equal(sends, []int{7, 9}) {
				t.Fatalf("回显 9 之后不再发：%v", sends)
			}
		})
	})
	t.Run("回显一直不同", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newPollTestEnv(t, pollTestRecord(t))
			env.fleet.settings.Store(desired(7))
			five := 5
			env.set(func(env *pollTestEnv) { env.nice, env.holdNice = &five, true })
			env.startNode()
			step(3 * clusterPollInterval)
			env.mu.Lock()
			sends := slices.Clone(env.niceSends)
			env.mu.Unlock()
			if !slices.Equal(sends, []int{7, 7, 7, 7}) || env.requestCount() != 4 {
				t.Fatalf("回显 5、期望 7：每次状态发一次（状态 %d 次）：%v", env.requestCount(), sends)
			}
			// 叫醒轮询协程（再保存一次同样的设置）：这次状态之后已经发过，不再多发
			env.fleet.settingsChanged(*desired(7).saved)
			synctest.Wait()
			env.mu.Lock()
			sends = slices.Clone(env.niceSends)
			env.mu.Unlock()
			if len(sends) != 4 {
				t.Fatalf("同一次状态之后至多发一次：%v", sends)
			}
		})
	})
	t.Run("装机中", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			record := pollTestRecord(t)
			record.State = cluster.NodeRecordProvisioning
			env := newPollTestEnv(t, record)
			env.fleet.settings.Store(desired(7))
			env.startNode()
			step(2 * clusterPollInterval)
			env.mu.Lock()
			sends := len(env.niceSends)
			env.mu.Unlock()
			if sends != 0 {
				t.Fatalf("装机中的节点不应由轮询协程下发 nice：%d 次", sends)
			}
		})
	})
}

// syncNodeEnv 为真的节点的设置同步测试环境：节点测试环境（节点模式的 runtimeManager，.env 为主控配置经 nodeConfigFor 渲染的，管理令牌
// 为 clusterOffToken）加直接构造的主控（没有管理器，主控设置为 controllerCfg），节点的 API 连接把请求交给节点的处理器
type syncNodeEnv struct {
	*nodeTestEnv
	controller *clusterControllerRuntime
	fleet      *clusterFleet
	node       *fleetNode
	record     cluster.NodeRecord
	conn       *syncHandlerConn
}

// syncHandlerConn 为经节点处理器的连接：记下每个请求的方法与路径
type syncHandlerConn struct {
	handler http.Handler

	mu       sync.Mutex
	requests []string
}

func (conn *syncHandlerConn) Health() fleet.ConnHealth {
	return fleet.ConnHealth{Connected: true, PoolSize: 2}
}
func (conn *syncHandlerConn) Close() error { return nil }

func (conn *syncHandlerConn) RoundTrip(request *http.Request) (*http.Response, error) {
	conn.mu.Lock()
	conn.requests = append(conn.requests, request.Method+" "+request.URL.Path)
	conn.mu.Unlock()
	recorder := httptest.NewRecorder()
	conn.handler.ServeHTTP(recorder, request)
	return recorder.Result(), nil
}

// count 返回方法为 method 的 /api/config 请求数
func (conn *syncHandlerConn) count(method string) int {
	conn.mu.Lock()
	defer conn.mu.Unlock()
	count := 0
	for _, request := range conn.requests {
		if request == method+" "+clusterConfigPath {
			count++
		}
	}
	return count
}

// newSyncNodeEnv 按 controllerCfg 装一台真的节点（节点的 .env = nodeConfigFor(controllerCfg).RenderEnv()），主控的设置换成 current
// （装完之后主控又改过时与 controllerCfg 不同）
func newSyncNodeEnv(t *testing.T, installed, current config.Config) *syncNodeEnv {
	t.Helper()
	record := syncTestRecord("n1", 22, time.Now())
	secrets := cluster.NewNodeSecrets(randomHexForTest(t, 32), randomHexForTest(t, 32), clusterOffToken)
	nodeCfg, err := nodeConfigFor(installed, record, secrets)
	if err != nil {
		t.Fatal(err)
	}
	envFile, err := nodeCfg.RenderEnv()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "runtime", "cluster")
	nodeEnv := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true, envFile: envFile})
	if _, err := cluster.EnsureDir(dir); err != nil {
		t.Fatal(err)
	}
	tables, _, err := cluster.OpenTables(dir)
	if err != nil {
		t.Fatal(err)
	}
	state, err := cluster.NewControllerState(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SetNodeRecord(pollTestNodeID, record); err != nil {
		t.Fatal(err)
	}
	env := &syncNodeEnv{nodeTestEnv: nodeEnv, record: record, conn: &syncHandlerConn{handler: nodeEnv.handler}}
	env.controller = newClusterControllerRuntime(dir, tables, state, false, nil, time.Now)
	env.controller.log = func(string, string) {}
	env.fleet = env.controller.fleet
	env.fleet.settings.Store(clusterSettingsOf(current, &current))
	env.node = env.fleet.node(pollTestNodeID)
	env.node.secrets.Store(&secrets)
	env.node.transport.Store(&clusterTransport{conn: env.conn})
	// 轮询协程收到过这台节点的状态（节点 ID 相符：同步之前要核对，nodeIdentityProblem）；没有机器指标，容量按记录里预检读到的算
	env.node.live.status = &cluster.NodeStatus{NodeID: pollTestNodeID, ClusterProto: cluster.ProtoVersion(), State: cluster.NodeStateInert,
		InertReason: cluster.InertUnclaimed, Time: time.Now()}
	return env
}

// sync 同步一次（起因 manual），返回结果
func (env *syncNodeEnv) sync() api.ClusterSyncNode {
	env.t.Helper()
	return env.fleet.syncOne(context.Background(), env.node, env.record, env.conn, clusterSyncReasonManual, nil)
}

// TestSettingsSyncAfterInstallIsNoop 装完之后的第一次同步没有要改的（规格测试 7.2，D9）：节点的 .env 为主控配置经 nodeConfigFor 渲染的，
// 同步只 GET 一次、不 PUT。主控的试用档改成 off、0 装的节点（.env 里有这两行，/api/config 返回它们）与默认的 learn、7（两边都不返回）
// 同样不用改
func TestSettingsSyncAfterInstallIsNoop(t *testing.T) {
	for name, change := range map[string]func(*config.Config){
		"默认":      func(*config.Config) {},
		"试用档 off": func(cfg *config.Config) { cfg.TrialPlanMode, cfg.TrialPlanRecheckDays = config.TrialPlanModeOff, 0 },
		"过载与额度试探": func(cfg *config.Config) {
			cfg.OverloadRetry, cfg.OverloadPause, cfg.QuotaProbeLimit = 3, 45*time.Second, 2
		},
		"最大输出与抗截断": func(cfg *config.Config) {
			cfg.MinOutputTokens, cfg.LongOutputMaxTokens = 60000, 262144
			cfg.AntiTruncationBlockRetries, cfg.AntiTruncationBlockSwitch = 0, true
			cfg.AntiTruncationTailCheck = config.AntiTruncationTailCheckOff
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := syncTestControllerConfig()
			change(&cfg)
			env := newSyncNodeEnv(t, cfg, cfg)
			result := env.sync()
			if !result.OK || len(result.Changed) != 0 || result.RestartRequired {
				t.Fatalf("装完之后的同步：%+v", result)
			}
			if gets, puts := env.conn.count(http.MethodGet), env.conn.count(http.MethodPut); gets != 1 || puts != 0 {
				t.Fatalf("应只 GET 一次、不 PUT：GET %d、PUT %d", gets, puts)
			}
		})
	}
}

// TestSettingsSyncPropagates 改了的设置写进节点的 .env（规格测试 7.3）：主控保存了 REQUEST_TIMEOUT，2 秒防抖（这里改短）之后节点的 .env
// 有新的值、不用重启（热更新）；改 WAA_BACKEND 之后节点说要重启生成服务，节点行提示要重启
func TestSettingsSyncPropagates(t *testing.T) {
	cfg := syncTestControllerConfig()
	env := newSyncNodeEnv(t, cfg, cfg)
	env.fleet.syncDebounce = 10 * time.Millisecond
	env.fleet.runMu.Lock()
	env.fleet.ctx, env.fleet.cancel = context.WithCancel(context.Background())
	env.fleet.runMu.Unlock()
	t.Cleanup(env.fleet.stop)
	env.fleet.startSyncLoop()
	waitSync := func(after time.Time) api.ClusterSyncNode {
		t.Helper()
		var last *api.ClusterSyncNode
		if !waitUntil(10*time.Second, func() bool {
			last = env.node.syncNodeDTO()
			return last != nil && last.Time.After(after)
		}) {
			t.Fatal("保存之后没有同步")
		}
		return *last
	}

	saved := cfg
	saved.RequestTimeout = 7 * time.Minute
	before := time.Now()
	env.controller.settingsChanged(saved)
	result := waitSync(before)
	if !result.OK || result.Reason != clusterSyncReasonSave || !slices.Equal(result.Changed, []string{"request_timeout"}) ||
		result.RestartRequired {
		t.Fatalf("改 REQUEST_TIMEOUT 的同步：%+v", result)
	}
	if text := readEnvText(t); !strings.Contains(text, "\nREQUEST_TIMEOUT=7m0s\n") {
		t.Fatalf("节点的 .env 应有新的 REQUEST_TIMEOUT：\n%s", text)
	}

	saved.WAABackend = config.WAABackendCamoufox
	before = time.Now()
	env.controller.settingsChanged(saved)
	result = waitSync(before)
	if !result.OK || !slices.Equal(result.Changed, []string{"waa_backend"}) || !result.RestartRequired {
		t.Fatalf("改 WAA_BACKEND 的同步：%+v", result)
	}
	if text := readEnvText(t); !strings.Contains(text, "\nWAA_BACKEND=camoufox\n") {
		t.Fatalf("节点的 .env 应有新的 WAA_BACKEND：\n%s", text)
	}
	row := env.fleet.nodeRow(pollTestNodeID, env.record, nil, env.fleet.currentSettings(), time.Now())
	if !row.RestartRequired {
		t.Fatal("节点行应提示要重启节点进程")
	}
	detail, err := env.fleet.nodeDetail(pollTestNodeID)
	if err != nil || detail.LastSync == nil || !slices.Equal(detail.LastSync.Changed, []string{"waa_backend"}) {
		t.Fatalf("节点详情的 last_sync：%+v %v", detail.LastSync, err)
	}
}

// TestSettingsSyncKeepsNodeKeys 节点自己的三项不动（规格测试 7.4）：主控的监听地址、API 密钥与账户目录都与节点的不同，同步改了别的设置，
// 节点不回 409、.env 里的这三项不变
func TestSettingsSyncKeepsNodeKeys(t *testing.T) {
	installed := syncTestControllerConfig()
	current := installed
	current.ListenAddr, current.ProxyAPIKey, current.AuthStates = "127.0.0.1:9999", "controller-only-key", "controller-auth"
	current.PerAccountConcurrency = installed.PerAccountConcurrency + 1
	env := newSyncNodeEnv(t, installed, current)
	before := readEnvText(t)
	result := env.sync()
	if !result.OK || !slices.Equal(result.Changed, []string{"per_account_concurrency"}) {
		t.Fatalf("同步：%+v", result)
	}
	after := readEnvText(t)
	for _, key := range []string{"LISTEN_ADDR", "PROXY_API_KEY", "AISTUDIO_AUTH_STATES"} {
		if envLine(before, key) == "" || envLine(after, key) != envLine(before, key) {
			t.Fatalf("节点的 %s 不应改：%q → %q", key, envLine(before, key), envLine(after, key))
		}
	}
	if !strings.Contains(after, "\nPER_ACCOUNT_CONCURRENCY="+strconv.Itoa(current.PerAccountConcurrency)+"\n") {
		t.Fatalf("别的设置应照常写进节点的 .env：\n%s", after)
	}
}

// envLine 返回 .env 文本里 key 的那一行（没有时为空）
func envLine(text, key string) string {
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, key+"=") {
			return line
		}
	}
	return ""
}

// TestSyncIncludesOverloadKeys 过载与额度试探的设置同步到节点（规格测试 7.9，B27）：主控改了 OVERLOAD_RETRY、OVERLOAD_PAUSE、
// QUOTA_PROBE_LIMIT，节点的 .env 跟着改，热生效、不用重启
func TestSyncIncludesOverloadKeys(t *testing.T) {
	installed := syncTestControllerConfig()
	current := installed
	current.OverloadRetry, current.OverloadPause, current.QuotaProbeLimit = 3, 45*time.Second, 2
	env := newSyncNodeEnv(t, installed, current)
	result := env.sync()
	if !result.OK || result.RestartRequired || !slices.Equal(result.Changed, []string{"overload_pause", "overload_retry", "quota_probe_limit"}) {
		t.Fatalf("同步：%+v", result)
	}
	text := readEnvText(t)
	for _, line := range []string{"OVERLOAD_RETRY=3", "OVERLOAD_PAUSE=45s", "QUOTA_PROBE_LIMIT=2"} {
		if !strings.Contains(text, "\n"+line+"\n") {
			t.Fatalf("节点的 .env 应有 %s：\n%s", line, text)
		}
	}
}

// TestSyncIncludesTrialPlanKeys 试用档的两项设置同步到节点（main ea290bf 的 TRIAL_PLAN_MODE、TRIAL_PLAN_RECHECK_DAYS）：主控改成 off、0，
// 节点的 .env 跟着写上这两行；主控改回默认的 learn、7（/api/config 不再返回这两项）时节点同样改回（.env 里这两行去掉、节点的 /api/config
// 也不再返回），都热生效、不用重启。按 learn、7 装的节点主控没改时不用同步
func TestSyncIncludesTrialPlanKeys(t *testing.T) {
	installed := syncTestControllerConfig()
	current := installed
	current.TrialPlanMode, current.TrialPlanRecheckDays = config.TrialPlanModeOff, 0
	env := newSyncNodeEnv(t, installed, current)
	result := env.sync()
	if !result.OK || result.RestartRequired || !slices.Equal(result.Changed, []string{"trial_plan_mode", "trial_plan_recheck_days"}) {
		t.Fatalf("改成 off、0 的同步：%+v", result)
	}
	if text := readEnvText(t); !strings.Contains(text, "\nTRIAL_PLAN_MODE=off\n") || !strings.Contains(text, "\nTRIAL_PLAN_RECHECK_DAYS=0\n") {
		t.Fatalf("节点的 .env 应有试用档的两行：\n%s", text)
	}

	env.fleet.settings.Store(clusterSettingsOf(installed, &installed))
	result = env.sync()
	if !result.OK || result.RestartRequired || !slices.Equal(result.Changed, []string{"trial_plan_mode", "trial_plan_recheck_days"}) {
		t.Fatalf("改回默认值的同步：%+v", result)
	}
	if text := readEnvText(t); strings.Contains(text, "TRIAL_PLAN_") {
		t.Fatalf("改回默认值之后节点的 .env 不应再有试用档的行：\n%s", text)
	}
	recorder := switchDo(t, env.handler, http.MethodGet, "/api/config", "")
	if strings.Contains(recorder.Body.String(), "trial_plan_") {
		t.Fatalf("节点的 /api/config 在默认值时不返回试用档两项：%s", recorder.Body.String())
	}
	if result = env.sync(); !result.OK || len(result.Changed) != 0 {
		t.Fatalf("改回之后再同步不用改：%+v", result)
	}
}

// TestSyncIncludesOutputKeys 最大输出与抗截断的设置同步到节点（main d48ac36）：节点按旧的默认值装（.env 里明写着 MIN_OUTPUT_TOKENS=60000、
// LONG_OUTPUT_MAX_TOKENS=262144），主控的 .env 里没有这两行、按新的默认值 0、65536 运行时，节点跟着改成 0、65536（节点按 .env 里明写的值
// 运行，不同步的话一直是旧的上限）；主控改了内容拦截与结尾核对的三项时节点跟着改（0、true、off 是有效值，不当成没写），改回默认值时同样
// 改回，都热生效、不用重启
func TestSyncIncludesOutputKeys(t *testing.T) {
	installed := syncTestControllerConfig()
	installed.MinOutputTokens, installed.LongOutputMaxTokens = 60000, 262144
	current := syncTestControllerConfig()
	env := newSyncNodeEnv(t, installed, current)
	syncWith := func(controller config.Config, changed, lines []string) {
		t.Helper()
		env.fleet.settings.Store(clusterSettingsOf(controller, &controller))
		result := env.sync()
		if !result.OK || result.RestartRequired || !slices.Equal(result.Changed, changed) {
			t.Fatalf("同步：%+v，期望改了 %q", result, changed)
		}
		text := readEnvText(t)
		for _, line := range lines {
			if !strings.Contains(text, "\n"+line+"\n") {
				t.Fatalf("节点的 .env 应有 %s：\n%s", line, text)
			}
		}
	}
	if text := readEnvText(t); envLine(text, "MIN_OUTPUT_TOKENS") != "MIN_OUTPUT_TOKENS=60000" {
		t.Fatalf("前提：节点的 .env 明写着旧的默认值：\n%s", text)
	}
	syncWith(current, []string{"long_output_max_tokens", "min_output_tokens"},
		[]string{"MIN_OUTPUT_TOKENS=0", "LONG_OUTPUT_MAX_TOKENS=65536"})
	blocked := []string{"anti_truncation_block_retries", "anti_truncation_block_switch", "anti_truncation_tail_check"}
	changed := current
	changed.AntiTruncationBlockRetries, changed.AntiTruncationBlockSwitch = 0, true
	changed.AntiTruncationTailCheck = config.AntiTruncationTailCheckOff
	syncWith(changed, blocked,
		[]string{"ANTI_TRUNCATION_BLOCK_RETRIES=0", "ANTI_TRUNCATION_BLOCK_SWITCH=true", "ANTI_TRUNCATION_TAIL_CHECK=off"})
	syncWith(current, blocked,
		[]string{"ANTI_TRUNCATION_BLOCK_RETRIES=3", "ANTI_TRUNCATION_BLOCK_SWITCH=false", "ANTI_TRUNCATION_TAIL_CHECK=fence,tag"})
	syncWith(current, nil, nil)
}

// syncOldProgram 让真的节点像还没有 keys 这几项设置的旧程序：PUT 的正文里有它们时忽略，回答里也没有它们；sent 记下收到过的这几个键
func syncOldProgram(t *testing.T, handler http.Handler, keys []string, sent *[]string) http.Handler {
	strip := func(data []byte) ([]byte, []string) {
		object, err := decodeSyncObject(data)
		if err != nil {
			t.Errorf("设置的正文不对：%v", err)
			return data, nil
		}
		var found []string
		for _, key := range keys {
			if _, ok := object[key]; ok {
				found = append(found, key)
				delete(object, key)
			}
		}
		return []byte(maps2JSON(t, object)), found
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("读正文：%v", err)
			}
			data, found := strip(data)
			*sent = append(*sent, found...)
			r = r.Clone(r.Context())
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(data)), int64(len(data))
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, r)
		data, _ := strip(recorder.Body.Bytes())
		w.Header().Set("Content-Type", recorder.Header().Get("Content-Type"))
		w.WriteHeader(recorder.Code)
		_, _ = w.Write(data)
	})
}

// TestSyncOlderNodeSkipsUnknownKeys 节点的程序比主控旧（主控更新之后，节点还是装机时的程序，D17）、没有主控新加的设置时：这几项不发给
// 节点、不算改了，没有别的要改就不 PUT、不重写节点的 .env（规格 §7），手动同步几次都一样；认识的设置照常同步，改了的键里没有它们；
// 节点换成新的程序之后，下一次同步补上
func TestSyncOlderNodeSkipsUnknownKeys(t *testing.T) {
	installed := syncTestControllerConfig()
	current := installed
	current.AntiTruncationBlockRetries = 0
	env := newSyncNodeEnv(t, installed, current)
	var sent []string
	env.conn.handler = syncOldProgram(t, env.handler,
		[]string{"anti_truncation_block_retries", "anti_truncation_block_switch", "anti_truncation_tail_check"}, &sent)
	before, err := os.Stat(".env")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if result := env.sync(); !result.OK || len(result.Changed) != 0 {
			t.Fatalf("只差节点没有的设置时不应有改了的键：%+v", result)
		}
	}
	after, err := os.Stat(".env")
	if err != nil {
		t.Fatal(err)
	}
	if puts := env.conn.count(http.MethodPut); puts != 0 || !os.SameFile(before, after) || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("没有要改的不应 PUT、不应重写节点的 .env：PUT %d", puts)
	}

	current.RequestTimeout = 7 * time.Minute
	env.fleet.settings.Store(clusterSettingsOf(current, &current))
	if result := env.sync(); !result.OK || !slices.Equal(result.Changed, []string{"request_timeout"}) {
		t.Fatalf("节点认识的设置照常同步、只报它：%+v", result)
	}
	if text := readEnvText(t); envLine(text, "REQUEST_TIMEOUT") != "REQUEST_TIMEOUT=7m0s" {
		t.Fatalf("节点的 .env 应有新的 REQUEST_TIMEOUT：\n%s", text)
	}
	if len(sent) != 0 {
		t.Fatalf("节点没有的设置不应发给它：%q", sent)
	}

	env.conn.handler = env.handler
	if result := env.sync(); !result.OK || !slices.Equal(result.Changed, []string{"anti_truncation_block_retries"}) {
		t.Fatalf("节点换成新的程序之后应补上：%+v", result)
	}
	if text := readEnvText(t); envLine(text, "ANTI_TRUNCATION_BLOCK_RETRIES") != "ANTI_TRUNCATION_BLOCK_RETRIES=0" {
		t.Fatalf("节点的 .env 应有主控的取值：\n%s", text)
	}
}

// TestSyncedKeysAlwaysAnswered 同步把节点的回答里没有的键当成节点不认识、不发给它（overlaySettings），所以同一个程序的 GET /api/config
// 必须总是返回每一项要同步的设置：取默认值与任何一项清零时都在（取默认值时不返回的试用档两项由 normalizeTrialPlan 补上；新加的设置
// 也这样省略时同样要在那里补）。MODEL_FALLBACK_SCOPE 是例外：它为空时不返回，而 config.Load 从不留空
func TestSyncedKeysAlwaysAnswered(t *testing.T) {
	var keys []string
	for dto, i := reflect.TypeFor[api.RuntimeConfig](), 0; i < dto.NumField(); i++ {
		key, _, _ := strings.Cut(dto.Field(i).Tag.Get("json"), ",")
		if key != "" && key != "-" && !slices.Contains(syncReadOnlyKeys, key) {
			keys = append(keys, key)
		}
	}
	if len(keys) < 60 {
		t.Fatalf("只找到 %d 个键", len(keys))
	}
	check := func(what string, cfg config.Config, except string) {
		t.Helper()
		object := configObjectForTest(t, cfg)
		normalizeTrialPlan(object)
		for _, key := range keys {
			if _, ok := object[key]; !ok && key != except {
				t.Errorf("%s：/api/config 没有 %s", what, key)
			}
		}
	}
	check("默认值", config.Default(), "")
	for fields, i := reflect.TypeFor[config.Config](), 0; i < fields.NumField(); i++ {
		cfg := config.Default()
		reflect.ValueOf(&cfg).Elem().Field(i).SetZero()
		name, except := fields.Field(i).Name, ""
		if name == "ModelFallbackScope" {
			except = "model_fallback_scope"
		}
		check(name+" 清零", cfg, except)
	}
}

// newSyncControllerEnv 返回主控测试环境（真的管理器）与几台假节点：节点记录、秘密与 known_hosts 在启动之前写好（seedNodeRecord：root 装机
// 脚本已跑完、就绪；change 另改记录，prepare 在启动之前改假节点），连接换成假的；设置同步的防抖与轮询周期改短
func newSyncControllerEnv(t *testing.T, names []string, change func(id string, record *cluster.NodeRecord),
	prepare func(nodes []*syncFakeNode)) (*controllerTestEnv, []*syncFakeNode) {
	t.Helper()
	fakes := &syncFakeFleet{}
	var nodes []*syncFakeNode
	env := newControllerTestEnv(t, controllerTestOptions{
		before: func(t *testing.T, dir string) {
			cfg, err := config.Load(".env")
			if err != nil {
				t.Fatal(err)
			}
			for index, name := range names {
				id := "n-0000000" + strconv.Itoa(index+1)
				seeded := seedNodeRecord(t, dir, id, randomHexForTest(t, 32), func(record *cluster.NodeRecord) {
					record.Name, record.Host = name, name+".example.com"
					record.State, record.RootSetupDone, record.KeyInstalled = cluster.NodeRecordReady, true, true
					record.CPUs, record.MemTotalMB = 8, 32<<10
					record.AddedAt = time.Now().Add(time.Duration(index) * time.Second)
					if change != nil {
						change(id, record)
					}
				})
				node := &syncFakeNode{t: t, id: id, record: seeded.record, secrets: seeded.secrets, boot: time.Now().Add(-time.Hour)}
				nodeCfg, err := nodeConfigFor(cfg, seeded.record, seeded.secrets)
				if err != nil {
					t.Fatal(err)
				}
				node.config = configObjectForTest(t, nodeCfg)
				nodes = append(nodes, node)
				fakes.add(node)
			}
			if prepare != nil {
				prepare(nodes)
			}
		},
		fleet: func(f *clusterFleet) {
			f.connect = fakes.connect
			f.pollInterval = 50 * time.Millisecond
			f.syncDebounce = 10 * time.Millisecond
		},
	})
	return env, nodes
}

// TestSyncEndpoint 手动同步接口（规格测试 7.8）：POST /api/cluster/settings/sync 同步进行（回答时节点已经被读过设置）、每台一项
// {id,name,ok,restart_required,changed,error,…}（changed 没有时为 []），装机中的节点不列出，连不上的写明 cluster_node_unreachable；
// 审计 settings.sync（有失败时 error cluster_sync_failed）；节点详情带 last_sync
func TestSyncEndpoint(t *testing.T) {
	env, nodes := newSyncControllerEnv(t, []string{"n1", "n2", "n3"}, func(id string, record *cluster.NodeRecord) {
		if id == "n-00000003" {
			record.RootSetupDone = false
		}
	}, func(nodes []*syncFakeNode) { nodes[1].unreachable = true })
	f := env.controller.fleet
	if !waitUntil(10*time.Second, func() bool {
		node, ok := f.lookup(nodes[0].id)
		return ok && node.transport.Load() != nil && node.syncNodeDTO() != nil
	}) {
		t.Fatal("第 1 台应连上并同步过一次")
	}
	if err := env.controller.updateNodeRecord(nodes[2].id, func(record *cluster.NodeRecord) bool {
		record.State = cluster.NodeRecordProvisioning
		return true
	}); err != nil {
		t.Fatal(err)
	}
	before, _ := nodes[0].counts()
	recorder := env.do(http.MethodPost, "/api/cluster/settings/sync", "")
	after, _ := nodes[0].counts()
	if recorder.Code != http.StatusOK || after <= before {
		t.Fatalf("同步接口：%d %s，第 1 台 GET %d → %d", recorder.Code, recorder.Body.String(), before, after)
	}
	var result api.ClusterSyncResult
	if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Nodes) != 2 || result.Nodes[0].ID != nodes[0].id || result.Nodes[0].Name != "n1" || !result.Nodes[0].OK ||
		len(result.Nodes[0].Changed) != 0 || result.Nodes[0].Error != "" || result.Nodes[1].ID != nodes[1].id || result.Nodes[1].OK ||
		result.Nodes[1].Code != clusterNodeUnreachableCode || result.Nodes[1].Error != "集群：节点 n2 现在连不上" {
		t.Fatalf("同步结果：%+v", result.Nodes)
	}
	if !strings.Contains(recorder.Body.String(), `"changed":[]`) || recorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("回答：%v %s", recorder.Header(), recorder.Body.String())
	}
	entries := readAuditForTest(t, env.dir)
	if !slices.ContainsFunc(entries, func(entry fleet.Entry) bool {
		return entry.Action == "settings.sync" && entry.Result == "error" && entry.Code == clusterSyncFailedCode && entry.From != ""
	}) {
		t.Fatalf("审计：%+v", entries)
	}
	if lines := logsWithPrefix(env.manager.requests, "集群：节点 n2 设置同步失败"); len(lines) == 0 {
		t.Fatal("连不上的节点写 L44")
	}
	var detail api.ClusterNodeDetail
	if err := json.Unmarshal(env.do(http.MethodGet, "/api/cluster/nodes/"+nodes[0].id, "").Body.Bytes(), &detail); err != nil ||
		detail.LastSync == nil || detail.LastSync.Reason != clusterSyncReasonManual || !detail.LastSync.OK || detail.RestartRequired {
		t.Fatalf("节点详情：%+v %v", detail.LastSync, err)
	}
}

// TestSyncAfterControllerSaves 主控保存之后同步与四个键的热生效（D48，规格 §7 的触发）：管理页保存了 REQUEST_TIMEOUT，防抖之后到了节点；
// 多服务器设置接口改 CLUSTER_BROWSERS_PER_CORE=1，节点的各号池上限按新的容量（8 核 × 1 = 8）缩放之后下发；改 CLUSTER_BROWSER_NICE=9，
// 节点立即收到 nice 9（不等防抖）
func TestSyncAfterControllerSaves(t *testing.T) {
	env, nodes := newSyncControllerEnv(t, []string{"n1"}, nil, nil)
	f := env.controller.fleet
	if !waitUntil(10*time.Second, func() bool {
		node, ok := f.lookup(nodes[0].id)
		return ok && node.syncNodeDTO() != nil && len(nodes[0].sentNice()) > 0
	}) {
		t.Fatal("节点应连上、收到 nice 并同步过一次")
	}
	saveConfig(t, env.handler, func(value map[string]any) { value["request_timeout"] = "6m" })
	if !waitUntil(10*time.Second, func() bool {
		body := nodes[0].lastBody()
		return body != nil && body["request_timeout"] == "6m0s"
	}) {
		t.Fatalf("管理页保存的设置应同步到节点：%v", nodes[0].lastBody())
	}

	if recorder := putClusterSettings(t, env.handler, `{"browsers_per_core":1}`); recorder.Code != http.StatusOK {
		t.Fatalf("改容量参数：%d %s", recorder.Code, recorder.Body.String())
	}
	cfg, err := config.Load(".env")
	if err != nil {
		t.Fatal(err)
	}
	params := capacityParamsOf(cfg)
	scaled, _ := cluster.ScaleLimits(params.limits, 8)
	want := json.Number(strconv.Itoa(scaled.Normal.Max))
	if !waitUntil(10*time.Second, func() bool {
		body := nodes[0].lastBody()
		return body != nil && body["max_active_workers"] == want
	}) {
		t.Fatalf("改了容量参数之后节点的上限应按 8 缩放为 %s：%v", want, nodes[0].lastBody()["max_active_workers"])
	}
	if settings := f.currentSettings(); settings.capacity.formula.PerCore != 1 {
		t.Fatalf("节点管理应换上新的容量参数：%+v", settings.capacity.formula)
	}

	if recorder := putClusterSettings(t, env.handler, `{"browser_nice":9}`); recorder.Code != http.StatusOK {
		t.Fatalf("改 nice：%d %s", recorder.Code, recorder.Body.String())
	}
	if !waitUntil(10*time.Second, func() bool { return slices.Contains(nodes[0].sentNice(), 9) }) {
		t.Fatalf("改了 nice 之后节点应收到 9：%v", nodes[0].sentNice())
	}
}

// TestSyncWithInvalidModeLine .env 里的 CLUSTER_MODE 不能照着切换、主控照常运行时管理页保存的设置照样同步到节点（规格测试 7.11a，
// 可行性复查 #11）：模式写错（主控因 state.json 照常运行）、改成 node（节点只能由主控装机写入，不切换）、改成 off 而节点持有账户（不能
// 关闭）三种，改了 REQUEST_TIMEOUT 的那一次保存都在防抖之后到了节点，主控模式不变
func TestSyncWithInvalidModeLine(t *testing.T) {
	for _, row := range []struct {
		name, mode string
		holds      bool
	}{
		{"模式写错", "bogus", false},
		{"改成 node", "node", false},
		{"节点持有账户时改成 off", "off", true},
	} {
		t.Run(row.name, func(t *testing.T) {
			env, nodes := newSyncControllerEnv(t, []string{"n1"}, nil, nil)
			f := env.controller.fleet
			if !waitUntil(10*time.Second, func() bool {
				node, ok := f.lookup(nodes[0].id)
				return ok && node.syncNodeDTO() != nil
			}) {
				t.Fatal("节点应连上并同步过一次")
			}
			if row.holds {
				if _, err := env.controller.tables.Commit(cluster.TablesChange{Accounts: map[string]*cluster.AccountRecord{
					"node-owned@example.com": {Owner: nodes[0].id, Epoch: 3, State: cluster.AccountActive},
				}}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			writeEnvClusterMode(t, row.mode)
			saveConfig(t, env.handler, func(value map[string]any) { value["request_timeout"] = "7m" })
			if !waitUntil(10*time.Second, func() bool {
				body := nodes[0].lastBody()
				return body != nil && body["request_timeout"] == "7m0s"
			}) {
				t.Fatalf("主控照常运行时保存的设置也应同步到节点：%v", nodes[0].lastBody())
			}
			if env.manager.cluster.currentMode() != clusterController {
				t.Fatal("主控模式不应改变")
			}
		})
	}
}

// TestFleetSeedsFromSavedConfig 热开启时节点管理按 .env 的设置（规格测试 7.11b，可行性复查 #16）：单机运行、当前实例装配好之后 .env 另写上
// CLUSTER_BROWSER_NICE=9 再开启主控模式，第一次下发给节点的 nice 是 9（不是装配时配置里的默认 5）
func TestFleetSeedsFromSavedConfig(t *testing.T) {
	env := newSwitchOffEnv(t, false)
	t.Cleanup(env.close)
	fakes := &syncFakeFleet{}
	dir := filepath.Join("runtime", "cluster")
	seeded := seedNodeRecord(t, dir, "n-00000001", randomHexForTest(t, 32), func(record *cluster.NodeRecord) {
		record.State, record.RootSetupDone, record.KeyInstalled = cluster.NodeRecordReady, true, true
		record.CPUs, record.MemTotalMB = 8, 32<<10
	})
	cfg, err := config.Load(".env")
	if err != nil {
		t.Fatal(err)
	}
	node := &syncFakeNode{t: t, id: "n-00000001", record: seeded.record, secrets: seeded.secrets, boot: time.Now().Add(-time.Hour)}
	nodeCfg, err := nodeConfigFor(cfg, seeded.record, seeded.secrets)
	if err != nil {
		t.Fatal(err)
	}
	node.config = configObjectForTest(t, nodeCfg)
	fakes.add(node)
	quietEnable(env.manager, func(controller *clusterControllerRuntime) {
		controller.fleet.connect = fakes.connect
		controller.fleet.pollInterval = 50 * time.Millisecond
	})
	data, err := os.ReadFile(".env")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".env", append(bytes.TrimRight(data, "\n"), []byte("\nCLUSTER_BROWSER_NICE=9\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	writeEnvClusterMode(t, "controller")
	env.manager.mu.RLock()
	assembled := env.manager.current.config.Cluster.BrowserNiceValue()
	env.manager.mu.RUnlock()
	if assembled != 5 {
		t.Fatalf("测试前提：当前实例的配置里 nice 为默认的 5：%d", assembled)
	}
	saveConfig(t, env.handler, nil)
	if env.manager.cluster.snapshot().controller == nil {
		t.Fatal("热开启主控模式失败")
	}
	if !waitUntil(10*time.Second, func() bool { return len(node.sentNice()) > 0 }) {
		t.Fatal("节点应收到 nice")
	}
	if sent := node.sentNice(); sent[0] != 9 {
		t.Fatalf("第一次下发的 nice 应为 .env 里的 9：%v", sent)
	}
}

// hasAlert 判断节点的告警里有没有 code、说明为 message 的一条
func hasAlert(snapshot clusterNodeSnapshot, code, message string) bool {
	return slices.ContainsFunc(snapshot.Alerts, func(alert clusterNodeAlert) bool { return alert.Code == code && alert.Message == message })
}

// TestSyncRefusesNodeWithWrongID 节点端口上回答的不是这台节点时不同步、不下发 nice（状态里的 node_id 与登记的不同：节点进程停着时别的
// 进程占了节点端口，或记录与节点对不上）：
//   - 轮询协程不用这次状态：算一次失败，最近的错误与告警 node_bad_status 写明；连上之后的那次同步、主控保存（这次带代理凭据）之后的
//     同步与 nice 都不发（GET、PUT、node-settings 都是 0：管理令牌与代理凭据不发给它），自动同步跳过、不写 L44；
//   - 原来回答正常的节点之后换成别的进程回答时同样不同步、改了 nice 也不发（最近一次状态的节点 ID 是对的，之后的回答不对）；手动同步把
//     两台记为失败、写明原因，同步本身（syncOne）也先核对，一个请求都不发；
//   - 节点 ID 相符的状态回来之后清掉告警与错误，按重新连上同步一次、下发 nice；
//   - 轮询协程连上了、还没有收到状态时同样不同步（节点 ID 没有核对）；
//   - 节点拒绝了状态查询（409 proto_mismatch：协议主版本不同；409 controller_mismatch：节点登记的主控 ID 与本机不同）、没有状态时
//     同样不同步：自动同步跳过、不写 L44，手动同步与同步本身的原因写明是哪一种拒绝（不是“还没有收到节点的状态”），带“节点 ID 没有
//     核对”；节点不再拒绝、状态回来之后按重新连上同步一次；
//   - 拒绝之后重新授权（signalReauthorized）或轮询协程重新启动、节点又一直不给状态：先前的拒绝不再作数，原因回到“还没有收到节点的状态”，
//     派生状态与告警不再是协议不兼容
func TestSyncRefusesNodeWithWrongID(t *testing.T) {
	alertText := clusterNodeIDMismatchText + "：这次的状态没有用，不同步设置、不下发浏览器优先级"
	t.Run("节点 ID 不同", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newClusterSyncEnv(t, syncTestControllerConfig(), 2, func(nodes []*syncFakeNode) {
				nodes[0].reportID = "n-impostor"
			})
			impostor := env.nodes[0]
			silent := func(when string) {
				t.Helper()
				if gets, puts := impostor.counts(); gets != 0 || puts != 0 || len(impostor.sentNice()) != 0 {
					t.Fatalf("%s：节点 ID 不同的回答者不应收到设置与 nice：GET %d、PUT %d、nice %v", when, gets, puts, impostor.sentNice())
				}
			}
			silent("连上之后")
			snapshot := env.fleetNode(0).live.snapshot()
			if snapshot.LastError != clusterNodeIDMismatchText || snapshot.StatusFailures == 0 || snapshot.Status != nil ||
				!hasAlert(snapshot, clusterAlertNodeBadStatus, alertText) {
				t.Fatalf("节点 ID 不同的状态应算失败、写明原因并告警：%+v", snapshot)
			}
			if last := env.fleetNode(0).syncNodeDTO(); last != nil {
				t.Fatalf("不应同步：%+v", last)
			}

			env.save(func(cfg *config.Config) { cfg.Proxy = "http://user-x:pw-x@proxy.example.com:8080" })
			step(clusterSyncDebounce)
			silent("保存之后")
			if body := env.nodes[1].lastBody(); body["proxy"] == nil {
				t.Fatalf("节点 ID 相符的那一台照常同步：%v", body)
			}
			if lines := env.logLines("集群：节点 n1 设置同步失败"); len(lines) != 0 {
				t.Fatalf("自动同步跳过节点 ID 不同的节点，不写 L44：%q", lines)
			}

			// 第 2 台先回答一次节点 ID 相符的状态（回显 nice 5、与期望相同：这次状态之后还没有发过），之后换成别的进程回答
			step(clusterPollInterval)
			env.nodes[1].set(func(node *syncFakeNode) { node.reportID = "n-impostor" })
			step(clusterPollInterval)
			replaced, replacedPuts := env.nodes[1].counts()
			replacedNice := env.nodes[1].sentNice()
			if snapshot := env.fleetNode(1).live.snapshot(); snapshot.Status == nil || snapshot.LastError != clusterNodeIDMismatchText {
				t.Fatalf("测试前提：第 2 台有过节点 ID 相符的状态，之后的回答节点 ID 不同：%+v", snapshot)
			}
			env.save(func(cfg *config.Config) { cfg.Cluster.BrowserNice = "9" })
			step(clusterSyncDebounce)
			if gets, puts := env.nodes[1].counts(); gets != replaced || puts != replacedPuts ||
				!slices.Equal(env.nodes[1].sentNice(), replacedNice) {
				t.Fatalf("换了回答者之后改 nice 不应下发、不应同步：GET %d → %d、PUT %d → %d、nice %v → %v", replaced, gets,
					replacedPuts, puts, replacedNice, env.nodes[1].sentNice())
			}
			silent("改 nice 之后")
			result, err := env.fleet.syncManual(context.Background(), api.ClusterRequestMeta{From: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			if len(result.Nodes) != 2 || slices.ContainsFunc(result.Nodes, func(node api.ClusterSyncNode) bool {
				return node.OK || node.Error != clusterNodeIDMismatchText
			}) {
				t.Fatalf("手动同步的结果应写明节点 ID 不同：%+v", result.Nodes)
			}
			if gets, puts := env.nodes[1].counts(); gets != replaced || puts != replacedPuts {
				t.Fatalf("换了回答者之后不应再同步：GET %d → %d、PUT %d → %d", replaced, gets, replacedPuts, puts)
			}
			if lines := env.logLines("集群：节点 n1 设置同步失败"); !slices.Equal(lines,
				[]string{clusterLogNodeSyncFailed("n1", clusterNodeIDMismatchText)}) {
				t.Fatalf("手动同步写 L44：%q", lines)
			}
			record, _ := env.controller.nodeRecord(impostor.id)
			direct := env.fleet.syncOne(context.Background(), env.fleetNode(0), record, syncFakeConn{node: impostor},
				clusterSyncReasonManual, nil)
			if direct.OK || direct.Error != clusterNodeIDMismatchText {
				t.Fatalf("同步本身也应先核对节点 ID：%+v", direct)
			}
			silent("手动同步与直接同步之后")

			impostor.set(func(node *syncFakeNode) { node.reportID = "" })
			step(clusterPollInterval)
			if gets, puts := impostor.counts(); gets != 1 || puts != 1 || len(impostor.sentNice()) != 1 {
				t.Fatalf("节点 ID 相符的状态回来之后应同步一次、下发 nice：GET %d、PUT %d、nice %v", gets, puts, impostor.sentNice())
			}
			snapshot = env.fleetNode(0).live.snapshot()
			if last := env.fleetNode(0).syncNodeDTO(); !last.OK || last.Reason != clusterSyncReasonReconnect ||
				snapshot.LastError != "" || hasAlert(snapshot, clusterAlertNodeBadStatus, alertText) {
				t.Fatalf("恢复之后：%+v，%+v", last, snapshot)
			}
		})
	})
	refusals := []struct {
		name, body, reason string
	}{
		{"协议主版本不同", `{"error":{"code":"proto_mismatch","message":"集群：协议主版本不同（本机 2.0）"}}`, clusterProtoRefusedText},
		{"主控 ID 不同", `{"error":{"code":"controller_mismatch","message":"集群：认领来自另一个主控"}}`, clusterControllerRefusedText},
	}
	for _, refusal := range refusals {
		t.Run("拒绝状态查询："+refusal.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, func(nodes []*syncFakeNode) {
					nodes[0].refuseStatus = refusal.body
				})
				refusing := env.nodes[0]
				want := refusal.reason + "（节点 ID 没有核对）"
				silent := func(when string) {
					t.Helper()
					if gets, puts := refusing.counts(); gets != 0 || puts != 0 || len(refusing.sentNice()) != 0 {
						t.Fatalf("%s：拒绝状态查询的节点不应收到设置与 nice：GET %d、PUT %d、nice %v", when, gets, puts,
							refusing.sentNice())
					}
				}
				snapshot := env.fleetNode(0).live.snapshot()
				if snapshot.Status != nil || snapshot.LastError != refusal.reason {
					t.Fatalf("测试前提：节点拒绝了状态查询、没有状态，最近的错误写明：%+v", snapshot)
				}
				env.save(func(cfg *config.Config) { cfg.RequestTimeout = 9 * time.Minute; cfg.Cluster.BrowserNice = "9" })
				step(clusterSyncDebounce)
				silent("保存之后")
				if last := env.fleetNode(0).syncNodeDTO(); last != nil || len(env.logLines("集群：节点 n1 设置同步失败")) != 0 {
					t.Fatalf("自动同步跳过拒绝状态查询的节点、不写 L44：%+v，%q", last, env.logLines("集群：节点 n1 设置同步失败"))
				}
				result, err := env.fleet.syncManual(context.Background(), api.ClusterRequestMeta{From: "127.0.0.1"})
				if err != nil || len(result.Nodes) != 1 || result.Nodes[0].OK || result.Nodes[0].Error != want {
					t.Fatalf("手动同步的原因应写明节点拒绝了状态查询：%+v %v", result.Nodes, err)
				}
				lines := env.logLines("集群：节点 n1 设置同步失败")
				if !slices.Equal(lines, []string{clusterLogNodeSyncFailed("n1", want)}) {
					t.Fatalf("手动同步写 L44：%q", lines)
				}
				record, _ := env.controller.nodeRecord(refusing.id)
				direct := env.fleet.syncOne(context.Background(), env.fleetNode(0), record, syncFakeConn{node: refusing},
					clusterSyncReasonManual, nil)
				if direct.OK || direct.Error != want {
					t.Fatalf("同步本身也应写明节点拒绝了状态查询：%+v", direct)
				}
				silent("手动同步与直接同步之后")

				refusing.set(func(node *syncFakeNode) { node.refuseStatus = "" })
				step(clusterPollInterval)
				if last := env.fleetNode(0).syncNodeDTO(); last == nil || !last.OK || last.Reason != clusterSyncReasonReconnect {
					t.Fatalf("节点不再拒绝、状态回来之后应按重新连上同步一次：%+v", last)
				}
				if gets, puts := refusing.counts(); gets != 1 || puts != 1 || !slices.Equal(refusing.sentNice(), []int{9}) {
					t.Fatalf("状态回来之后应同步、下发 nice：GET %d、PUT %d、nice %v", gets, puts, refusing.sentNice())
				}
			})
		})
	}
	for _, reset := range []struct {
		name string
		do   func(env *clusterSyncEnv, node *fleetNode)
	}{
		{"重新授权", func(_ *clusterSyncEnv, node *fleetNode) { node.signalReauthorized() }},
		{"轮询协程重新启动", func(env *clusterSyncEnv, node *fleetNode) {
			if !env.fleet.stopPolling(node) || !env.fleet.startPolling(node) {
				env.t.Fatal("轮询协程应停下再启动")
			}
		}},
	} {
		for _, refusal := range refusals {
			t.Run(reset.name+"之后还没有状态："+refusal.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, func(nodes []*syncFakeNode) {
						nodes[0].refuseStatus = refusal.body
					})
					fake, node := env.nodes[0], env.fleetNode(0)
					record, _ := env.controller.nodeRecord(fake.id)
					reasons := func(want string) {
						t.Helper()
						result, err := env.fleet.syncManual(context.Background(), api.ClusterRequestMeta{From: "127.0.0.1"})
						if err != nil || len(result.Nodes) != 1 || result.Nodes[0].OK || result.Nodes[0].Error != want {
							t.Fatalf("手动同步的原因应为 %q：%+v %v", want, result.Nodes, err)
						}
						direct := env.fleet.syncOne(context.Background(), node, record, syncFakeConn{node: fake}, clusterSyncReasonManual, nil)
						if direct.OK || direct.Error != want {
							t.Fatalf("同步本身的原因应为 %q：%+v", want, direct)
						}
					}
					fake.set(func(node *syncFakeNode) { node.failStatus = true })
					reasons(refusal.reason + "（节点 ID 没有核对）")
					if refused := refusal.reason == clusterProtoRefusedText; node.live.refused() != refused ||
						(node.live.snapshot().State == cluster.NodeStateIncompatible) != refused {
						t.Fatalf("测试前提：派生状态 %s", node.live.snapshot().State)
					}

					reset.do(env, node)
					synctest.Wait()
					if snapshot := node.live.snapshot(); !snapshot.Connected || snapshot.Status != nil ||
						snapshot.LastError != "状态查询失败：节点回答 HTTP 500" {
						t.Fatalf("测试前提：重新连上了、没有状态：%+v", snapshot)
					}
					reasons("还没有收到节点的状态（节点 ID 没有核对）")
					if state := node.live.snapshot().State; node.live.refused() || state != cluster.NodeStateConnecting ||
						slices.Contains(alertCodes(node.live.snapshot().Alerts), clusterAlertProtoMismatch) {
						t.Fatalf("先前的协议不兼容应清掉：派生状态 %s，告警 %v", state, node.live.snapshot().Alerts)
					}
					if gets, puts := fake.counts(); gets != 0 || puts != 0 || len(fake.sentNice()) != 0 {
						t.Fatalf("没有状态时不应同步、下发：GET %d、PUT %d、nice %v", gets, puts, fake.sentNice())
					}
				})
			})
		}
	}
	t.Run("还没有状态", func(t *testing.T) {
		env := newSyncNodeEnv(t, syncTestControllerConfig(), syncTestControllerConfig())
		env.node.live.status = nil
		if result := env.sync(); result.OK || result.Error != clusterSyncNoStatusText || env.conn.count(http.MethodGet) != 0 {
			t.Fatalf("还没有收到状态时不应同步：%+v，GET %d", result, env.conn.count(http.MethodGet))
		}
	})
}

// TestSyncSkipsNodeWithoutAdminToken 自动同步跳过还没有管理令牌的节点（装机停在 read-admin-token 之前、轮询协程连着）：保存之后防抖到了，
// 这一台不同步、不写 L44、不记 last_sync（装机重试到 connect 一步时同步）；另一台照常同步
func TestSyncSkipsNodeWithoutAdminToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newClusterSyncEnv(t, syncTestControllerConfig(), 2, nil)
		node := env.fleetNode(1)
		old := node.secrets.Load()
		noAdmin := cluster.NewNodeSecrets(old.NodeToken(), old.APIKey(), "")
		node.secrets.Store(&noAdmin)
		node.lastSync.Store(nil)
		env.save(func(cfg *config.Config) { cfg.RequestTimeout = 9 * time.Minute })
		step(clusterSyncDebounce)
		if lines := env.logLines("集群：节点 n2 设置同步失败"); len(lines) != 0 {
			t.Fatalf("自动同步跳过还没有管理令牌的节点，不写 L44：%q", lines)
		}
		if last := node.syncNodeDTO(); last != nil {
			t.Fatalf("自动同步不记它的结果：%+v", last)
		}
		if body := env.nodes[0].lastBody(); body["request_timeout"] != "9m0s" {
			t.Fatalf("另一台照常同步：%v", body["request_timeout"])
		}
	})
}

// TestManualSyncRereadsEnv 手动同步先按 .env 重新读主控的设置：手改 .env 写上 CLUSTER_BROWSER_NICE=9（没有经过保存），手动同步之后节点管理
// 换上 nice 9
func TestManualSyncRereadsEnv(t *testing.T) {
	env, _ := newSyncControllerEnv(t, []string{"n1"}, nil, nil)
	f := env.controller.fleet
	data, err := os.ReadFile(".env")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(".env", append(bytes.TrimRight(data, "\n"), []byte("\nCLUSTER_BROWSER_NICE=9\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if f.currentSettings().nice == 9 {
		t.Fatal("测试前提：节点管理还是原来的 nice")
	}
	if _, err := f.syncManual(context.Background(), api.ClusterRequestMeta{From: "127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if got := f.currentSettings().nice; got != 9 {
		t.Fatalf("手动同步应按 .env 重新读主控设置：nice %d", got)
	}
}

// TestManualSyncReloadSerializedWithSaves 手动同步重新读主控设置与保存设置逐次进行（clusterSwitchMu）：在手动同步读了 .env、还没换上时
// （syncReloadHook）来一次多服务器设置接口的保存（nice 9、每核 1 个）。钉住修正的是钩子里的探测：读与换之间 clusterSwitchMu 必须被持有
// （TryLock 失败）。最终状态钉不住：不拿锁时钩子一返回，手动同步就换上读到的旧设置，那次保存随后写好 .env、换上新的，结果同样是 nice 9；
// 要让保存的换上落在读与换之间，钩子就得等保存返回，而拿着锁时保存正在等这把锁，会死锁。最终状态核对的是拿锁之后的顺序：这次保存写好
// .env 之后等锁，换上的是它的新设置，不被手动同步读到的旧 .env 盖掉；节点管理的设置与 .env 相同，节点收到 nice 9
func TestManualSyncReloadSerializedWithSaves(t *testing.T) {
	env, nodes := newSyncControllerEnv(t, []string{"n1"}, nil, nil)
	f := env.controller.fleet
	if !waitUntil(10*time.Second, func() bool {
		node, ok := f.lookup(nodes[0].id)
		return ok && node.syncNodeDTO() != nil && len(nodes[0].sentNice()) > 0
	}) {
		t.Fatal("节点应连上、收到 nice 并同步过一次")
	}
	saved := make(chan *httptest.ResponseRecorder, 1)
	fired := false
	f.syncReloadHook = func() {
		if fired {
			return
		}
		fired = true
		if env.manager.clusterSwitchMu.TryLock() {
			env.manager.clusterSwitchMu.Unlock()
			// 这一句钉住修正（见上）：不拿锁时最终状态照样是 nice 9
			t.Error("手动同步重新读主控设置时应持有 clusterSwitchMu")
		}
		go func() {
			body := strings.NewReader(`{"browser_nice":9,"browsers_per_core":1}`)
			request := httptest.NewRequest(http.MethodPut, "/api/cluster/settings", body)
			request.Header.Set("X-Admin-Token", clusterOffToken)
			request.Header.Set("Content-Type", "application/json")
			recorder := httptest.NewRecorder()
			env.handler.ServeHTTP(recorder, request)
			saved <- recorder
		}()
	}
	if recorder := env.do(http.MethodPost, "/api/cluster/settings/sync", ""); recorder.Code != http.StatusOK {
		t.Fatalf("手动同步：%d %s", recorder.Code, recorder.Body.String())
	}
	select {
	case recorder := <-saved:
		if recorder.Code != http.StatusOK {
			t.Fatalf("保存：%d %s", recorder.Code, recorder.Body.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("保存没有返回")
	}
	cfg, err := config.Load(".env")
	if err != nil {
		t.Fatal(err)
	}
	settings := f.currentSettings()
	if cfg.Cluster.BrowserNiceValue() != 9 || settings.nice != 9 || settings.capacity.formula.PerCore != 1 {
		t.Fatalf("节点管理的设置应为保存的新值：.env nice %d，节点管理 nice %d、每核 %d", cfg.Cluster.BrowserNiceValue(), settings.nice,
			settings.capacity.formula.PerCore)
	}
	if !waitUntil(10*time.Second, func() bool {
		sent := nodes[0].sentNice()
		return len(sent) > 0 && sent[len(sent)-1] == 9
	}) {
		t.Fatalf("节点应收到 nice 9：%v", nodes[0].sentNice())
	}
}

// TestSyncNodeAnswerChecked 节点回答的两道 D53 校验：GET /api/config 的回答超过 4 MiB 时同步失败、不解析也不 PUT；PUT 的错误回答里的错误码
// 不是 snake_case（带换行与 |，想伪造日志行）时不写进原因，L44 只有主控写的一句
func TestSyncNodeAnswerChecked(t *testing.T) {
	t.Run("回答过长", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, nil)
			env.nodes[0].set(func(node *syncFakeNode) { node.config["padding"] = strings.Repeat("a", clusterNodeBodyLimit) })
			env.save(func(cfg *config.Config) { cfg.RequestTimeout = 9 * time.Minute })
			step(clusterSyncDebounce)
			if last := env.fleetNode(0).syncNodeDTO(); last == nil || last.OK || last.Error != "读节点的设置失败：节点的回答过长" {
				t.Fatalf("超过 4 MiB 的节点设置应同步失败：%+v", last)
			}
			if _, puts := env.nodes[0].counts(); puts != 0 {
				t.Fatalf("不应 PUT：%d", puts)
			}
		})
	})
	t.Run("错误码不合规", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, nil)
			env.nodes[0].set(func(node *syncFakeNode) {
				node.putCode = http.StatusBadRequest
				node.putError = `{"error":{"code":"bad\ncode | 原因=x","message":"m"}}`
			})
			env.save(func(cfg *config.Config) { cfg.RequestTimeout = 9 * time.Minute })
			step(clusterSyncDebounce)
			want := "改节点的设置失败：节点回答 HTTP 400"
			if last := env.fleetNode(0).syncNodeDTO(); last == nil || last.Error != want {
				t.Fatalf("不合规的错误码不应写进原因：%+v", last)
			}
			if lines := env.logLines("集群：节点 n1 设置同步失败"); !slices.Equal(lines, []string{clusterLogNodeSyncFailed("n1", want)}) ||
				strings.Contains(lines[0], "\n") || strings.Contains(lines[0], "原因=x") {
				t.Fatalf("L44 只应有主控写的原因：%q", lines)
			}
		})
	})
}

// TestSyncRestartRequiredFromGet 没有要改的同步按 GET 的回答记“要重启”：节点上次改的设置还要重启才生效（主控重启之后重新连上的那次同步
// 没有 PUT），节点行照样提示
func TestSyncRestartRequiredFromGet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, nil)
		env.nodes[0].set(func(node *syncFakeNode) { node.config["service_restart_required"] = true })
		result, err := env.fleet.syncManual(context.Background(), api.ClusterRequestMeta{From: "127.0.0.1"})
		if err != nil || len(result.Nodes) != 1 {
			t.Fatalf("手动同步：%+v %v", result, err)
		}
		if got := result.Nodes[0]; !got.OK || len(got.Changed) != 0 || !got.RestartRequired ||
			!env.fleetNode(0).live.snapshot().RestartRequired {
			t.Fatalf("没有要改时按 GET 的回答提示要重启：%+v", got)
		}
	})
}

// syncHangConn 为一直不回答的连接（等到请求的期限）
type syncHangConn struct{}

func (syncHangConn) RoundTrip(request *http.Request) (*http.Response, error) {
	<-request.Context().Done()
	return nil, request.Context().Err()
}
func (syncHangConn) Health() fleet.ConnHealth { return fleet.ConnHealth{Connected: true} }
func (syncHangConn) Close() error             { return nil }

// TestSyncTimeoutText 一台节点的同步超过 30 秒时的原因（docs/logging.md 的 L44 列出的那一句；synctest 的时钟）
func TestSyncTimeoutText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, nil)
		node := env.fleetNode(0)
		record, _ := env.controller.nodeRecord(node.id)
		if result := env.fleet.syncOne(context.Background(), node, record, syncHangConn{}, clusterSyncReasonManual, nil); result.OK ||
			result.Error != "同步超过 30 秒没有完成" {
			t.Fatalf("超时的原因：%+v", result)
		}
	})
}

// TestDeletingNodeNotSynced 删除中的节点不同步：保存之后的自动同步不读它的设置，手动同步不列出它
func TestDeletingNodeNotSynced(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newClusterSyncEnv(t, syncTestControllerConfig(), 2, nil)
		if err := env.controller.updateNodeRecord(env.nodes[1].id, func(record *cluster.NodeRecord) bool {
			record.State = cluster.NodeRecordDeleting
			return true
		}); err != nil {
			t.Fatal(err)
		}
		before, _ := env.nodes[1].counts()
		env.save(func(cfg *config.Config) { cfg.RequestTimeout = 9 * time.Minute })
		step(clusterSyncDebounce)
		result, err := env.fleet.syncManual(context.Background(), api.ClusterRequestMeta{From: "127.0.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		if after, _ := env.nodes[1].counts(); after != before || len(result.Nodes) != 1 || result.Nodes[0].ID != env.nodes[0].id {
			t.Fatalf("删除中的节点不应同步：GET %d → %d，手动同步 %+v", before, after, result.Nodes)
		}
	})
}

// TestRefreshAdminTokenInterlocks 重新读管理令牌与节点上的长操作互斥（删除会删掉节点秘密，重新读的不能再写回去）：别的操作拿着操作锁时
// 不读（管理令牌被拒的同步写明“节点上正在进行别的操作”）；没有操作锁、记录已改为删除中时同样不读（不连节点）。拿着操作锁的是另一方（查看
// 节点）的重新读时等它读完，存着的令牌已经不是被拒的那个时不读
func TestRefreshAdminTokenInterlocks(t *testing.T) {
	t.Run("操作锁被占着", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, nil)
			node := env.fleetNode(0)
			old := node.secrets.Load()
			wrong := cluster.NewNodeSecrets(old.NodeToken(), old.APIKey(), strings.Repeat("ab", 16))
			node.secrets.Store(&wrong)
			node.op.Lock()
			defer node.op.Unlock()
			result, err := env.fleet.syncManual(context.Background(), api.ClusterRequestMeta{From: "127.0.0.1"})
			if err != nil || len(result.Nodes) != 1 {
				t.Fatalf("手动同步：%+v %v", result, err)
			}
			if got := result.Nodes[0].Error; got != "节点的管理令牌不符，重新读取失败：节点上正在进行别的操作" {
				t.Fatalf("别的操作拿着操作锁时不应重新读管理令牌：%q", got)
			}
		})
	})
	t.Run("删除中", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, nil)
			node := env.fleetNode(0)
			if err := env.controller.updateNodeRecord(node.id, func(record *cluster.NodeRecord) bool {
				record.State = cluster.NodeRecordDeleting
				return true
			}); err != nil {
				t.Fatal(err)
			}
			record, _ := env.controller.nodeRecord(node.id)
			if err := env.fleet.refreshAdminToken(context.Background(), node, record, nil, clusterOpSync,
				node.secrets.Load().AdminToken()); err == nil || err.Error() != "节点记录不在了" {
				t.Fatalf("删除中的记录不应重新读管理令牌：%v", err)
			}
			assertOpLockFree(t, "删除中", node)
		})
	})

	// 查看节点引起的重新读正在进行时（拿着操作锁），管理令牌被拒的同步等它读完：读到新的就用新的再试，没有读到的自己再读，等到这一次同步的
	// 期限为止
	waiting := func(t *testing.T) (env *clusterSyncEnv, node *fleetNode, right *cluster.NodeSecrets, release func(), done chan api.ClusterSyncNode) {
		t.Helper()
		env = newClusterSyncEnv(t, syncTestControllerConfig(), 1, nil)
		node = env.fleetNode(0)
		right = node.secrets.Load()
		wrong := cluster.NewNodeSecrets(right.NodeToken(), right.APIKey(), strings.Repeat("ab", 16))
		node.secrets.Store(&wrong)
		release, err := node.beginTokenRefresh(context.Background(), clusterOpAdminToken, wrong.AdminToken())
		if err != nil || release == nil {
			t.Fatalf("操作锁空着时应拿得到：%v", err)
		}
		done = make(chan api.ClusterSyncNode, 1)
		go func() {
			result, err := env.fleet.syncManual(context.Background(), api.ClusterRequestMeta{From: "127.0.0.1"})
			if err != nil || len(result.Nodes) != 1 {
				t.Errorf("手动同步：%+v %v", result, err)
				close(done)
				return
			}
			done <- result.Nodes[0]
		}()
		step(10 * time.Second)
		select {
		case result := <-done:
			t.Fatalf("另一方还在读，同步应等着：%+v", result)
		default:
		}
		return env, node, right, release, done
	}
	t.Run("等另一方读到新的", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, node, right, release, done := waiting(t)
			node.secrets.Store(right)
			release()
			if result := <-done; !result.OK {
				t.Fatalf("读到新的令牌之后应同步成功：%+v", result)
			}
			if node.tokenRefresh.Load() != nil {
				t.Fatal("读完之后不应再占着")
			}
			assertOpLockFree(t, "读完之后", node)
		})
	})
	t.Run("另一方没有读到", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, node, _, release, done := waiting(t)
			release()
			// 自己再读一次（这里没有主控密钥，读不出来）：不是“正在进行别的操作”
			if result := <-done; result.OK || !strings.HasPrefix(result.Error, "节点的管理令牌不符，重新读取失败：连不上节点：") {
				t.Fatalf("另一方没有读到时应自己再读：%+v", result)
			}
			node.viewRefreshMu.Lock()
			defer node.viewRefreshMu.Unlock()
			if !node.viewRefreshAt.IsZero() {
				t.Fatal("设置同步去读的不占查看节点每分钟的那一次")
			}
			if node.tokenRefresh.Load() != nil {
				t.Fatal("读完之后不应再占着")
			}
			assertOpLockFree(t, "读完之后", node)
		})
	})
	t.Run("等到期限", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, _, _, release, done := waiting(t)
			defer release()
			step(clusterSyncNodeTimeout - 10*time.Second)
			select {
			case result := <-done:
				if result.OK || result.Error != "同步超过 30 秒没有完成" {
					t.Fatalf("等到期限：%+v", result)
				}
			default:
				t.Fatal("同步不应等过自己的期限")
			}
		})
	})
	t.Run("被拒的令牌已经换掉", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := newClusterSyncEnv(t, syncTestControllerConfig(), 1, nil)
			node := env.fleetNode(0)
			node.op.Lock()
			defer node.op.Unlock()
			record, _ := env.controller.nodeRecord(node.id)
			if err := env.fleet.refreshAdminToken(context.Background(), node, record, nil, clusterOpSync, strings.Repeat("cd", 16)); err != nil {
				t.Fatalf("存着的已经是新的令牌时不用读，也不用等操作锁：%v", err)
			}
		})
	})
}

// TestTokenRefreshLockIsOneStep 拿操作锁与公布 tokenRefresh（放开时同样）在 refreshMu 里是一步：别的协程看到操作锁被占着时一定也看得到是谁在读，
// 会等它读完；分成两步的话，夹在中间的一方看到锁被占着、却没有人在读，误报“节点上正在进行别的操作”，查看节点与设置同步都会因此少读
// 一次令牌
func TestTokenRefreshLockIsOneStep(t *testing.T) {
	node := &fleetNode{id: "n-0a1b2c3d"}
	secrets := cluster.NewNodeSecrets("node", "api", "used")
	node.secrets.Store(&secrets)
	// 期限只防卡死：两步分开时，读完的一方留下的 tokenRefresh 可能永远没有人关，别的协程会一直等
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var holders, torn, busy atomic.Int64
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 4000 {
				release, err := node.beginTokenRefresh(ctx, clusterOpSync, "used")
				if err != nil || release == nil {
					busy.Add(1)
					continue
				}
				if holders.Add(1) != 1 {
					t.Error("同时有两方拿着操作锁")
				}
				holders.Add(-1)
				release()
			}
		})
	}
	finished := make(chan struct{})
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		for {
			node.refreshMu.Lock()
			free := node.op.TryLock()
			if free != (node.tokenRefresh.Load() == nil) {
				torn.Add(1)
			}
			if free {
				node.op.Unlock()
			}
			node.refreshMu.Unlock()
			select {
			case <-finished:
				return
			default:
				runtime.Gosched()
			}
		}
	}()
	workers.Wait()
	close(finished)
	<-watched
	if busy.Load() != 0 || torn.Load() != 0 {
		t.Fatalf("没有拿到（误报正在进行别的操作，或一直等不到）%d 次，操作锁与 tokenRefresh 对不上 %d 次", busy.Load(), torn.Load())
	}
	assertOpLockFree(t, "都放开之后", node)
}

// TestNodeBusyText 409 cluster_node_busy 说明里的操作（D27）：在跑的装机、重启、删除按名字；重新读管理令牌时，设置同步的为“同步设置”、
// 查看节点的为“重新读取管理令牌”（都不改 opState：节点行仍显示上一次操作）；操作已经结束（还没放锁）或没有记录时为“进行别的操作”，不把结束了的装机说成正在装机
func TestNodeBusyText(t *testing.T) {
	text := func(node *fleetNode) string {
		var operation *adminOperationError
		if !errors.As(clusterNodeBusyError("n1", node.busyOp()), &operation) || operation.code != "cluster_node_busy" {
			t.Fatalf("应为 cluster_node_busy：%v", operation)
		}
		return operation.message
	}
	for _, row := range []struct {
		name       string
		op         *clusterNodeOp
		refreshing string
		want       string
	}{
		{"装机中", &clusterNodeOp{name: clusterOpProvision, state: clusterOpRunning}, "", "集群：节点 n1 正在装机，稍后再试"},
		{"重启中", &clusterNodeOp{name: clusterOpRestart, state: clusterOpRunning}, "", "集群：节点 n1 正在重启，稍后再试"},
		{"删除中", &clusterNodeOp{name: clusterOpDelete, state: clusterOpRunning}, "", "集群：节点 n1 正在删除，稍后再试"},
		{"装机已结束", &clusterNodeOp{name: clusterOpProvision, state: clusterOpDone}, "", "集群：节点 n1 正在进行别的操作，稍后再试"},
		{"没有记录", nil, "", "集群：节点 n1 正在进行别的操作，稍后再试"},
		{"同步设置", &clusterNodeOp{name: clusterOpProvision, state: clusterOpDone}, clusterOpSync, "集群：节点 n1 正在同步设置，稍后再试"},
		{"查看节点", nil, clusterOpAdminToken, "集群：节点 n1 正在重新读取管理令牌，稍后再试"},
	} {
		node := &fleetNode{id: "n-00000001"}
		node.opState.Store(row.op)
		if row.refreshing != "" {
			node.tokenRefresh.Store(&clusterTokenRefresh{op: &clusterNodeOp{name: row.refreshing, state: clusterOpRunning}})
		}
		if got := text(node); got != row.want {
			t.Errorf("%s：%q，应为 %q", row.name, got, row.want)
		}
	}
}
