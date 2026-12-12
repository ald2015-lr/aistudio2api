package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 节点的 C3 部分（cluster_node_settings.go）：状态里的机器指标、号池计数、端口变化的确认收到、nice 与监听地址；节点内部接口 node-settings；
// 节点模式的登录提示（L54）与登录 Cookie 的名字（D60）。手工构造的节点（newClaimTestEnv）用于状态字段，真实的管理器（newNodeTestEnv，
// 经 serverHandler）用于接口与 Cookie。等待一律有期限，不用 sleep 当断言

// nodeStatusJSON 把状态编码成 JSON 再解成 map（看哪些键在）
func nodeStatusJSON(t *testing.T, status cluster.NodeStatus) map[string]any {
	t.Helper()
	data, err := json.Marshal(status)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

// procStatCPUTotal 读 /proc/stat 第一行的 CPU 时间合计（与 cluster.parseProcStat 相同的八项）
func procStatCPUTotal(t *testing.T) uint64 {
	t.Helper()
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		t.Fatal(err)
	}
	line, _, _ := strings.Cut(string(data), "\n")
	fields := strings.Fields(line)
	var total uint64
	for _, field := range fields[1:min(len(fields), 9)] {
		value, err := strconv.ParseUint(field, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		total += value
	}
	return total
}

// TestNodeStatusHostFields 状态里的机器指标（Linux，真实的 /proc）：第一次有 host、各项合理、没有 cpu_busy；按节点的时钟不到 1 秒的
// 第二次仍没有；/proc/stat 的 CPU 时间走过之后、距第一次 1 秒的第三次有 cpu_busy（0 到 1）；读不出指标时没有 host
func TestNodeStatusHostFields(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("机器指标只在 Linux 上读 /proc")
	}
	env := newClaimTestEnv(t, claimTestOptions{})
	now := claimTestTime
	env.node.now = func() time.Time { return now }
	status := func() cluster.NodeStatus {
		t.Helper()
		status, err := env.manager.nodeStatus(context.Background(), cluster.StatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return status
	}

	first := status()
	host := first.Host
	if host == nil || host.CPUs != runtime.NumCPU() || host.MemTotalMB <= 0 || host.MemAvailMB <= 0 || host.MemAvailMB > host.MemTotalMB ||
		host.DiskFreeMB <= 0 || host.CamoufoxProcs != 0 || host.Load1 < 0 || host.CPUBusy != nil {
		t.Fatalf("第一次的机器指标 %+v", host)
	}
	if _, ok := nodeStatusJSON(t, first)["host"].(map[string]any)["cpu_busy"]; ok {
		t.Fatal("第一次不应有 cpu_busy")
	}
	// /proc/stat 的 CPU 时间走过第一次采样之后（跨进程的就绪轮询，有期限，不作为断言）
	floor := procStatCPUTotal(t)
	for deadline := time.Now().Add(10 * time.Second); procStatCPUTotal(t) <= floor; {
		if time.Now().After(deadline) {
			t.Fatal("10 秒内 /proc/stat 的 CPU 时间没有变化")
		}
		time.Sleep(5 * time.Millisecond)
	}
	now = claimTestTime.Add(500 * time.Millisecond)
	if second := status(); second.Host == nil || second.Host.CPUBusy != nil {
		t.Fatalf("距第一次不到 1 秒不应有 cpu_busy：%+v", second.Host)
	}
	now = claimTestTime.Add(time.Second)
	third := status()
	if third.Host == nil || third.Host.CPUBusy == nil || *third.Host.CPUBusy < 0 || *third.Host.CPUBusy > 1 {
		t.Fatalf("距第一次 1 秒应有 cpu_busy（0 到 1）：%+v", third.Host)
	}

	env.node.cpu.read = func(string, []string, *cluster.CPUSample) (cluster.HostStats, cluster.CPUSample, error) {
		return cluster.HostStats{}, cluster.CPUSample{}, errors.New("读取 /proc/stat: permission denied")
	}
	if failed := status(); failed.Host != nil || nodeStatusJSON(t, failed)["host"] != nil {
		t.Fatalf("读不出指标时不应有 host：%+v", failed.Host)
	}
}

// TestClusterCPUSampler 采样的规则（假的读取，记下每次传进来的上一次采样）：第一次不传；不到 1 秒不传、留着的不换；到 1 秒传第一次的并换成
// 这一次的；读不出来时返回 nil、留着的不变
func TestClusterCPUSampler(t *testing.T) {
	var passed []*cluster.CPUSample
	next := uint64(0)
	fail := false
	sampler := &clusterCPUSampler{read: func(dir string, dirs []string, previous *cluster.CPUSample) (cluster.HostStats, cluster.CPUSample, error) {
		if dir != "/srv/app" || !slices.Equal(dirs, []string{"/srv/app/runtime/camoufox"}) {
			t.Fatalf("读取的参数 %q %q", dir, dirs)
		}
		passed = append(passed, previous)
		if fail {
			return cluster.HostStats{}, cluster.CPUSample{}, errors.New("读不出来")
		}
		next += 100
		current := cluster.CPUSample{Total: next, Idle: next / 2}
		return cluster.HostStats{CPUs: 4, CPUBusy: cluster.CPUBusy(previous, current)}, current, nil
	}}
	at := func(offset time.Duration) *cluster.HostStats {
		return sampler.sample(claimTestTime.Add(offset), "/srv/app", []string{"/srv/app/runtime/camoufox"})
	}
	totals := func() []uint64 {
		var values []uint64
		for _, previous := range passed {
			if previous == nil {
				values = append(values, 0)
			} else {
				values = append(values, previous.Total)
			}
		}
		return values
	}
	if stats := at(0); stats == nil || stats.CPUBusy != nil {
		t.Fatalf("第一次 %+v", stats)
	}
	if stats := at(999 * time.Millisecond); stats == nil || stats.CPUBusy != nil {
		t.Fatalf("不到 1 秒 %+v", stats)
	}
	if stats := at(time.Second); stats == nil || stats.CPUBusy == nil {
		t.Fatalf("到 1 秒 %+v", stats)
	}
	if stats := at(1500 * time.Millisecond); stats == nil || stats.CPUBusy != nil {
		t.Fatalf("距上一次换的 0.5 秒 %+v", stats)
	}
	fail = true
	if stats := at(3 * time.Second); stats != nil {
		t.Fatalf("读不出来时应为 nil：%+v", stats)
	}
	fail = false
	if stats := at(3 * time.Second); stats == nil || stats.CPUBusy == nil {
		t.Fatalf("读不出来之后 %+v", stats)
	}
	// 第一次不传；0.999 秒不传；1 秒传第一次的（100）；1.5 秒不传；3 秒（失败）传 1 秒的（300）；3 秒再传 1 秒的（失败没有换）
	if got := totals(); !slices.Equal(got, []uint64{0, 0, 100, 0, 300, 300}) {
		t.Fatalf("传进来的上一次采样 %v", got)
	}
}

// statusTestAdmin 为状态测试的管理端：Status 返回给定的状态（err 不为 nil 时返回它）
type statusTestAdmin struct {
	*bootTestAdmin
	status api.AdminStatus
	err    error
}

func (admin *statusTestAdmin) Status(context.Context) (api.AdminStatus, error) {
	return admin.status, admin.err
}

// TestNodeStatusAccountsWorkers 状态里的号池计数（D13）：假的管理端（全部 3 个、可用 2 个，Pro 池 1、Ultra 池 1，各分区与补充池的
// 常驻与占用，进行中 4）→ accounts、workers（warm、busy 为各分区之和，limit 为配置的峰值之和）与 inflight；PRO_POOL=false 时 limit
// 不含 Pro 分区，EXTRA_POOL=true 时含补充池；管理端读不出状态时三项都没有；真实的惰性实例为 0（limit 仍为配置的峰值之和）
func TestNodeStatusAccountsWorkers(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{})
	fake := &statusTestAdmin{bootTestAdmin: env.inertAdmin, status: api.AdminStatus{
		ActiveRequests: 4,
		Accounts:       api.AdminAccountCounts{Total: 3, Ready: 2, Busy: 1},
		ProAccounts:    api.AdminAccountCounts{Total: 1, Ready: 1}, UltraAccounts: api.AdminAccountCounts{Total: 1},
		Workers:      api.AdminWorkerCounts{Warm: 2, Occupied: 1, Max: 10},
		UltraWorkers: api.AdminWorkerPartition{Warm: 1, Occupied: 1}, ProWorkers: api.AdminWorkerPartition{Warm: 1},
		ExtraPool: &api.AdminExtraPool{Workers: api.AdminWorkerPartition{Warm: 3, Occupied: 2}},
	}}
	env.inert.admin = fake
	status := func() cluster.NodeStatus {
		t.Helper()
		status, err := env.manager.nodeStatus(context.Background(), cluster.StatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		return status
	}
	cfg := &env.inert.config
	cfg.MaxActiveWorkers, cfg.UltraMaxActiveWorkers, cfg.ProMaxActiveWorkers, cfg.ExtraMaxActiveWorkers = 10, 5, 4, 50
	for _, row := range []struct {
		pro, extra bool
		limit      int
	}{{true, false, 19}, {false, false, 15}, {true, true, 69}, {false, true, 65}} {
		cfg.ProPool, cfg.ExtraPool = row.pro, row.extra
		got := status()
		if got.Accounts == nil || *got.Accounts != (cluster.AccountCounts{Total: 3, Ready: 2, Pro: 1, Ultra: 1}) ||
			got.Workers == nil || *got.Workers != (cluster.WorkerCounts{Warm: 7, Busy: 4, Limit: row.limit}) || got.Inflight == nil || *got.Inflight != 4 {
			t.Fatalf("PRO_POOL=%t EXTRA_POOL=%t：accounts=%+v workers=%+v inflight=%v", row.pro, row.extra, got.Accounts, got.Workers, got.Inflight)
		}
	}
	fake.status.ExtraPool = nil
	if got := status(); got.Workers.Warm != 4 || got.Workers.Busy != 2 {
		t.Fatalf("没有补充池时 workers=%+v", got.Workers)
	}
	fake.err = errors.New("读不出状态")
	got := status()
	decoded := nodeStatusJSON(t, got)
	if got.Accounts != nil || got.Workers != nil || got.Inflight != nil || decoded["accounts"] != nil || decoded["workers"] != nil ||
		decoded["inflight"] != nil {
		t.Fatalf("管理端读不出状态时三项都不应有：%v", decoded)
	}

	real := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true})
	inert := statusHTTP(t, real.handler)
	if inert.Accounts == nil || *inert.Accounts != (cluster.AccountCounts{}) || inert.Inflight == nil || *inert.Inflight != 0 ||
		inert.Workers == nil || *inert.Workers != (cluster.WorkerCounts{Limit: clusterWorkerPeak(real.loaded)}) || inert.Workers.Limit == 0 {
		t.Fatalf("惰性实例：accounts=%+v workers=%+v inflight=%v", inert.Accounts, inert.Workers, inert.Inflight)
	}
}

// TestNodeStatusConcurrentConfigSave 状态里的 workers.limit（当前实例配置的峰值之和）与管理页保存（applyLiveConfig 在 manager.mu 内整体
// 替换 generation.config）并发：只在 -race 下有意义，峰值之和在 manager.mu 之外读时报 DATA RACE。最后一次保存之后 limit 为保存的配置的
// 峰值之和
func TestNodeStatusConcurrentConfigSave(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true})
	var wg sync.WaitGroup
	var saved atomic.Bool
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer saved.Store(true)
		for index := range 100 {
			cfg, err := config.Load(".env")
			if err != nil {
				t.Error(err)
				return
			}
			cfg.MaxActiveWorkers = 5 + index%3
			if err := cfg.Save(".env"); err != nil {
				t.Error(err)
				return
			}
			env.manager.applyLiveConfig()
		}
	}()
	go func() {
		defer wg.Done()
		for !saved.Load() {
			env.manager.nodeServiceCounts(context.Background())
		}
	}()
	wg.Wait()
	if t.Failed() {
		return
	}
	cfg, err := config.Load(".env")
	if err != nil {
		t.Fatal(err)
	}
	if _, workers, _ := env.manager.nodeServiceCounts(context.Background()); workers == nil || workers.Limit != clusterWorkerPeak(cfg) ||
		cfg.MaxActiveWorkers != 5+99%3 {
		t.Fatalf("最后一次保存之后：workers=%+v，MAX_ACTIVE_WORKERS=%d，峰值之和应为 %d", workers, cfg.MaxActiveWorkers, clusterWorkerPeak(cfg))
	}
}

// TestNodeStatusListenLoopback 状态里的 listen_loopback：127.0.0.1:2048 为真，0.0.0.0:2048 为假；还没收到 node-settings 时没有 browser_nice
func TestNodeStatusListenLoopback(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{})
	for address, want := range map[string]bool{"127.0.0.1:2048": true, "0.0.0.0:2048": false, "localhost:2048": true, "[::]:2048": false} {
		env.manager.activeManagement.ListenAddr = address
		status, err := env.manager.nodeStatus(context.Background(), cluster.StatusRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if status.ListenLoopback == nil || *status.ListenLoopback != want || nodeStatusJSON(t, status)["listen_loopback"] != want {
			t.Fatalf("%s：listen_loopback=%v，应为 %t", address, status.ListenLoopback, want)
		}
		if status.BrowserNice != nil {
			t.Fatalf("还没收到 node-settings 时不应有 browser_nice：%d", *status.BrowserNice)
		}
	}
}

// statusAckHTTP 经节点内部接口 POST status 带 ack_seq（0 为不带），返回状态与原始 JSON
func statusAckHTTP(t *testing.T, handler http.Handler, ackSeq uint64) (cluster.NodeStatus, map[string]any) {
	t.Helper()
	recorder := nodeInternalRequest(t, handler, http.MethodPost, "/internal/cluster/v1/status", cluster.StatusRequest{AckSeq: ackSeq})
	if recorder.Code != http.StatusOK {
		t.Fatalf("状态：%d %s", recorder.Code, recorder.Body.String())
	}
	var status cluster.NodeStatus
	var decoded map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &decoded); err != nil {
		t.Fatal(err)
	}
	return status, decoded
}

// reportSeqs 返回状态里新停用的端口与自动换的搬动的序号
func reportSeqs(ports cluster.NodePorts) (excluded, moves []uint64) {
	for _, entry := range ports.ExcludedNew {
		excluded = append(excluded, entry.Seq)
	}
	for _, entry := range ports.AutoMoves {
		moves = append(moves, entry.Seq)
	}
	return excluded, moves
}

// TestNodeStatusPortReportsAck 端口变化的确认收到（D14，经节点内部接口）：新停用的端口与自动换的搬动按记下的顺序得到序号 1、2，状态带
// 两条与 report_seq 2；不带 ack_seq 再查一次相同、池里仍在（不取走）；ack_seq 比记过的最大序号还大（主控确认的是节点重启之前的序号）时
// 一条都不删；ack_seq=1 之后只剩 2；ack_seq=2 之后一条都没有、不写那三个键；之后记下的从 3 起，换了端口归属（重新认领）也接着数；超过
// 1024 条时丢最早的；关闭集群约束之后重新认领时从 1 重新数，之前的大序号的确认不删；没有启用集群的 IP 池为空、确认什么也不做；nil 也安全
func TestNodeStatusPortReportsAck(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true})
	pool := env.manager.proxyPool
	at := claimTestTime
	note := func(apply func()) {
		pool.mu.Lock()
		apply()
		pool.mu.Unlock()
	}
	note(func() {
		pool.noteClusterExcludedLocked(20003, at, true)
		pool.noteClusterAutoMoveLocked("a@example.com", 20003, 20001, at.Add(time.Second))
	})
	want := cluster.NodePorts{
		Owned: []int{}, Releasing: []int{}, Counts: map[string]int{}, ReportSeq: 2,
		ExcludedNew: []cluster.PortExcluded{{Seq: 1, Port: 20003, At: at, Auto: true}},
		AutoMoves:   []cluster.PortAutoMove{{Seq: 2, Account: "a@example.com", From: 20003, To: 20001, At: at.Add(time.Second)}},
	}
	for range 2 {
		status, _ := statusAckHTTP(t, env.handler, 0)
		if !reflect.DeepEqual(status.Ports, want) {
			t.Fatalf("不带 ack_seq：%+v，应为 %+v", status.Ports, want)
		}
	}
	if report, seq := pool.clusterPortReportView(); len(report.ExcludedNew) != 1 || len(report.AutoMoves) != 1 || seq != 2 {
		t.Fatalf("状态查询不应取走端口变化：%+v %d", report, seq)
	}
	if status, _ := statusAckHTTP(t, env.handler, 3); !reflect.DeepEqual(status.Ports, want) {
		t.Fatalf("ack_seq 比记过的最大序号（2）还大时一条都不应删：%+v", status.Ports)
	}

	status, _ := statusAckHTTP(t, env.handler, 1)
	if excluded, moves := reportSeqs(status.Ports); len(excluded) != 0 || !slices.Equal(moves, []uint64{2}) || status.Ports.ReportSeq != 2 {
		t.Fatalf("ack_seq=1 之后应只剩 2：%+v", status.Ports)
	}
	status, decoded := statusAckHTTP(t, env.handler, 2)
	ports := decoded["ports"].(map[string]any)
	if status.Ports.ReportSeq != 0 || len(status.Ports.ExcludedNew) != 0 || len(status.Ports.AutoMoves) != 0 {
		t.Fatalf("ack_seq=2 之后应一条都没有：%+v", status.Ports)
	}
	for _, key := range []string{"report_seq", "excluded_new", "auto_moves"} {
		if _, ok := ports[key]; ok {
			t.Fatalf("没有端口变化时不应写 %s：%v", key, ports)
		}
	}

	note(func() { pool.noteClusterExcludedLocked(20002, at, false) })
	pool.setClusterPorts([]int{20001})
	note(func() { pool.noteClusterAutoMoveLocked("b@example.com", 20001, 20002, at) })
	status, _ = statusAckHTTP(t, env.handler, 1)
	if excluded, moves := reportSeqs(status.Ports); !slices.Equal(excluded, []uint64{3}) || !slices.Equal(moves, []uint64{4}) ||
		status.Ports.ReportSeq != 4 || status.Ports.ExcludedNew[0].Auto {
		t.Fatalf("之后记下的应为 3、4（换了端口归属也接着数；ack_seq=1 不再删什么）：%+v", status.Ports)
	}

	note(func() {
		for index := range clusterReportLimit + 6 {
			pool.noteClusterExcludedLocked(30000+index, at, true)
		}
	})
	status, _ = statusAckHTTP(t, env.handler, 0)
	excluded, _ := reportSeqs(status.Ports)
	last := uint64(4 + clusterReportLimit + 6)
	if len(excluded) != clusterReportLimit || excluded[0] != last-clusterReportLimit+1 || excluded[len(excluded)-1] != last ||
		status.Ports.ReportSeq != last {
		t.Fatalf("超过 %d 条时应丢最早的：%d 条，%d…%d，report_seq %d", clusterReportLimit, len(excluded), excluded[0],
			excluded[len(excluded)-1], status.Ports.ReportSeq)
	}

	// 关闭集群约束之后重新认领：序号从 1 重新数（与节点重启相同），主控之前记下的大序号的确认不删
	pool.setClusterPorts(nil)
	pool.setClusterPorts([]int{20001})
	note(func() { pool.noteClusterExcludedLocked(20001, at, true) })
	status, _ = statusAckHTTP(t, env.handler, last)
	if excluded, moves := reportSeqs(status.Ports); !slices.Equal(excluded, []uint64{1}) || len(moves) != 0 || status.Ports.ReportSeq != 1 {
		t.Fatalf("重新认领之后应从 1 重新数、旧的确认（%d）不删：%+v", last, status.Ports)
	}

	off := newProxyPool(proxyPoolOptions{path: filepath.Join(t.TempDir(), proxyPoolFileName), requests: env.manager.requests})
	off.mu.Lock()
	off.noteClusterExcludedLocked(20001, at, true)
	off.mu.Unlock()
	off.ackClusterPortReport(5)
	if report, seq := off.clusterPortReportView(); !reflect.DeepEqual(report, clusterPortReport{}) || seq != 0 || off.cluster != nil {
		t.Fatalf("没有启用集群的 IP 池应为空：%+v %d", report, seq)
	}
	var none *proxyPool
	none.ackClusterPortReport(1)
	if report, seq := none.clusterPortReportView(); !reflect.DeepEqual(report, clusterPortReport{}) || seq != 0 {
		t.Fatalf("nil 的 IP 池应为空：%+v %d", report, seq)
	}
}

// TestNodeStatusC2Fields 状态里 C2 的端口字段（owned、releasing、counts）与按 clusterPortCounts 算的逐字节相同（认领 20001-20003、
// 20003 迁出中，固定表 a、b 在 20001/20002），没有端口变化时 ports 只有这三个键
func TestNodeStatusC2Fields(t *testing.T) {
	env := newClaimFixedEnv(t)
	claimHTTP(t, env.handler, testClaim(1, claimFixedAccounts, []int{20001, 20002, 20003}, nil))
	if moved, err := env.manager.proxyPool.releaseClusterPorts([]int{20003}); err != nil || !slices.Equal(moved, []int{20003}) {
		t.Fatalf("迁出 20003：%v %v", moved, err)
	}
	report := env.manager.proxyPool.clusterPortCounts()
	c2 := cluster.NodePorts{Owned: report.Owned, Releasing: report.Releasing, Counts: make(map[string]int, len(report.Counts))}
	for port, count := range report.Counts {
		c2.Counts[strconv.Itoa(port)] = count
	}
	want, err := json.Marshal(c2)
	if err != nil {
		t.Fatal(err)
	}
	status, decoded := statusAckHTTP(t, env.handler, 0)
	got, err := json.Marshal(status.Ports)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) || len(decoded["ports"].(map[string]any)) != 3 || !slices.Equal(status.Ports.Releasing, []int{20003}) {
		t.Fatalf("C2 的端口字段 %s，应为 %s", got, want)
	}
}

// nodeInternalRaw 经管理监听的处理器调节点内部接口，正文为原样的 body（来源 127.0.0.1，token 为空时不带令牌）
func nodeInternalRaw(handler http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.RemoteAddr = "127.0.0.1:40000"
	if token != "" {
		request.Header.Set(api.ClusterTokenHeader, token)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// TestNodeSettingsRoute 节点内部接口 node-settings（D10）：令牌不对时 401（先于解析正文）；browser_nice 20、-1、缺失与不是 JSON 时 400
// invalid_request（文案不回显取值），不改、不写 L50；7 时 200 {"applied":true,"browser_nice":7}、写一行 L50、状态回显 7；同一个值再发
// 200、不再写 L50；0 也是一个值（写 L50、回显 0）；GET 404。集群模式关闭与主控没有这个路由（与不存在的路径回答相同）
func TestNodeSettingsRoute(t *testing.T) {
	token := clusterModeTestIdentity().NodeToken
	const path = "/internal/cluster/v1/node-settings"
	env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true})
	niceLines := func() []string {
		return logsWithPrefix(env.manager.requests, "集群节点：浏览器优先级已更新")
	}

	for _, body := range []string{`{`, `{"browser_nice":7}`} {
		recorder := nodeInternalRaw(env.handler, http.MethodPost, path, strings.Repeat("0", len(token)), body)
		if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), `"code":"cluster_token_invalid"`) {
			t.Fatalf("令牌不对应 401（先于解析正文）：%d %s", recorder.Code, recorder.Body.String())
		}
	}
	for _, test := range []struct{ body, message string }{
		{`{"browser_nice":20}`, "browser_nice 必须是 0 到 19 的整数"},
		{`{"browser_nice":-1}`, "browser_nice 必须是 0 到 19 的整数"},
		{`{}`, "node-settings 没有要改的设置（至少要写 browser_nice）"},
		{`{"browser_nice":7.5}`, ""},
		{`{`, ""},
		{``, ""},
	} {
		recorder := nodeInternalRaw(env.handler, http.MethodPost, path, token, test.body)
		var answer struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		if recorder.Code != http.StatusBadRequest || json.Unmarshal(recorder.Body.Bytes(), &answer) != nil || answer.Error.Code != "invalid_request" ||
			(test.message != "" && answer.Error.Message != test.message) {
			t.Fatalf("%s 应 400 invalid_request：%d %s", test.body, recorder.Code, recorder.Body.String())
		}
	}
	if status := statusHTTP(t, env.handler); status.BrowserNice != nil || len(niceLines()) != 0 {
		t.Fatalf("校验不过时不应记下、不写 L50：%v %q", status.BrowserNice, niceLines())
	}

	for range 2 {
		recorder := nodeInternalRaw(env.handler, http.MethodPost, path, token, `{"browser_nice":7}`)
		if recorder.Code != http.StatusOK || strings.TrimSpace(recorder.Body.String()) != `{"applied":true,"browser_nice":7}` {
			t.Fatalf("browser_nice 7：%d %s", recorder.Code, recorder.Body.String())
		}
	}
	if lines := niceLines(); !slices.Equal(lines, []string{clusterLogNodeNiceUpdated(7)}) {
		t.Fatalf("同一个值发两次只写一行 L50：%q", lines)
	}
	if status := statusHTTP(t, env.handler); status.BrowserNice == nil || *status.BrowserNice != 7 {
		t.Fatalf("状态应回显 7：%v", status.BrowserNice)
	}
	if recorder := nodeInternalRaw(env.handler, http.MethodPost, path, token, `{"browser_nice":0}`); recorder.Code != http.StatusOK ||
		strings.TrimSpace(recorder.Body.String()) != `{"applied":true,"browser_nice":0}` {
		t.Fatalf("browser_nice 0：%d %s", recorder.Code, recorder.Body.String())
	}
	if status, decoded := statusAckHTTP(t, env.handler, 0); status.BrowserNice == nil || *status.BrowserNice != 0 || decoded["browser_nice"] != 0.0 ||
		!slices.Equal(niceLines(), []string{clusterLogNodeNiceUpdated(7), clusterLogNodeNiceUpdated(0)}) {
		t.Fatalf("改成 0：状态 %v，日志 %q", status.BrowserNice, niceLines())
	}
	if recorder := nodeInternalRaw(env.handler, http.MethodGet, path, token, ""); recorder.Code != http.StatusNotFound ||
		!strings.Contains(recorder.Body.String(), `"code":"not_found"`) {
		t.Fatalf("GET node-settings 应 404：%d %s", recorder.Code, recorder.Body.String())
	}

	for name, start := range map[string]func(t *testing.T) *clusterOffEnv{
		"关闭": func(t *testing.T) *clusterOffEnv { return startClusterOffEnv(t, clusterOffFixture(t, false), false) },
		"主控": func(t *testing.T) *clusterOffEnv {
			return newControllerTestEnv(t, controllerTestOptions{}).clusterOffEnv
		},
	} {
		t.Run(name, func(t *testing.T) {
			off := start(t)
			if off.manager.clusterInternalHandler() != nil {
				t.Fatal("集群模式关闭与主控没有节点内部接口")
			}
			for _, method := range []string{http.MethodPost, http.MethodGet} {
				got := nodeInternalRaw(off.handler, method, path, token, `{"browser_nice":7}`)
				unknown := nodeInternalRaw(off.handler, method, "/internal/cluster/v1/does-not-exist", token, `{"browser_nice":7}`)
				if got.Code != unknown.Code || got.Body.String() != unknown.Body.String() ||
					!reflect.DeepEqual(got.Header(), unknown.Header()) || strings.Contains(got.Body.String(), "applied") {
					t.Fatalf("%s node-settings 应与不存在的路径相同：%d %s / %d %s", method, got.Code, got.Body.String(), unknown.Code,
						unknown.Body.String())
				}
			}
			if countLogContaining(off.manager.requests, "浏览器优先级") != 0 {
				t.Fatal("不应写 L50")
			}
		})
	}
}

// TestNodeSettingsKick node-settings 让调整优先级的协程立即扫一遍（D10、D11）：手工构造的节点（newClaimTestEnv）不启动协程，唤醒通道
// （容量 1）没有人取。经节点内部接口发 7 之后通道里恰有一次唤醒；同一个值再发也唤醒（主控按回显补发时同样立即调整）；校验不过（20、
// 没有 browser_nice）时不唤醒
func TestNodeSettingsKick(t *testing.T) {
	env := newClaimTestEnv(t, claimTestOptions{})
	handler := env.manager.clusterInternalHandler()
	if handler == nil || cap(env.node.niceKick) != 1 {
		t.Fatalf("测试前提：节点内部接口 %v，唤醒通道容量 %d", handler, cap(env.node.niceKick))
	}
	token := clusterModeTestIdentity().NodeToken
	for _, step := range []struct {
		body string
		code int
		kick bool
	}{
		{`{"browser_nice":20}`, http.StatusBadRequest, false},
		{`{"browser_nice":7}`, http.StatusOK, true},
		{`{"browser_nice":7}`, http.StatusOK, true},
		{`{}`, http.StatusBadRequest, false},
		{`{"browser_nice":3}`, http.StatusOK, true},
	} {
		// 先取空：每一步只看这一次请求有没有唤醒
		select {
		case <-env.node.niceKick:
		default:
		}
		recorder := nodeInternalRaw(handler, http.MethodPost, "/internal/cluster/v1/node-settings", token, step.body)
		if recorder.Code != step.code {
			t.Fatalf("%s：%d %s", step.body, recorder.Code, recorder.Body.String())
		}
		if kicked := len(env.node.niceKick) == 1; kicked != step.kick {
			t.Fatalf("%s：唤醒 %t，应为 %t", step.body, kicked, step.kick)
		}
	}
}

// TestNodeLoginLineWithoutToken 节点模式经 runServer 在 127.0.0.1 上监听（D60）：管理监听就绪时写 L54，不写带令牌的登录地址；运行日志、
// 管理页的实时事件流与 logs/ 下的文件（控制台输出写进 logs/console.log）里都没有 admin_token= 与 .admin-token 里的令牌
func TestNodeLoginLineWithoutToken(t *testing.T) {
	env := newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true})
	// 端口 0 由系统挑一个空闲端口（.env 不收端口 0，只交给 runServer 的监听）
	listen := env.loaded
	listen.ListenAddr = "127.0.0.1:0"
	if err := os.MkdirAll("logs", 0o700); err != nil {
		t.Fatal(err)
	}
	console, err := os.OpenFile(filepath.Join("logs", "console.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { console.Close() })
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(console, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- runServer(ctx, listen, commandOptions{}, env.manager) }()
	hint := clusterLogNodeLoginHint(adminTokenPath(".env"))
	// 等登录地址那一行（不论哪种写法）写出来：有期限的就绪轮询，不作为断言
	for deadline := time.Now().Add(claimTestDeadline); countLogContaining(env.manager.requests, "管理页面登录地址") == 0; {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("%s 内没有写登录地址那一行：%q", claimTestDeadline, serviceLogMessages(env.manager.requests))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if countLog(env.manager.requests, hint) != 1 {
		cancel()
		t.Fatalf("节点模式应写 L54、不写带令牌的登录地址：%q", logsWithPrefix(env.manager.requests, "管理页面登录地址"))
	}
	data, err := os.ReadFile(adminTokenFileName)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(data))
	if len(token) < 32 {
		cancel()
		t.Fatalf("管理令牌太短：%d", len(token))
	}

	// 管理页的实时事件流：开头的快照里有 L54，没有令牌
	eventsCtx, stopEvents := context.WithCancel(ctx)
	events, err := env.manager.Events(eventsCtx)
	if err != nil {
		stopEvents()
		cancel()
		t.Fatal(err)
	}
	var published []string
	sawHint := false
	for deadline := time.After(claimTestDeadline); !sawHint; {
		select {
		case event, ok := <-events:
			if !ok {
				stopEvents()
				cancel()
				t.Fatalf("事件流提前结束：%q", published)
			}
			data, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			published = append(published, string(data))
			if entry, ok := event.Data.(api.AdminLog); ok && event.Type == "log" && entry.Message == hint {
				sawHint = true
			}
		case <-deadline:
			stopEvents()
			cancel()
			t.Fatalf("事件流里没有 L54：%q", published)
		}
	}
	stopEvents()
	for range events {
	}
	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(claimTestDeadline):
		t.Fatal("runServer 没有退出")
	}
	env.close()

	messages := serviceLogMessages(env.manager.requests)
	if countLog(env.manager.requests, hint) != 1 || countLogContaining(env.manager.requests, "管理页面登录地址") != 1 {
		t.Fatalf("应只写一行 L54：%q", messages)
	}
	for _, text := range append(messages, published...) {
		if strings.Contains(text, "admin_token=") || strings.Contains(text, token) {
			t.Fatalf("运行日志或事件流带了令牌：%q", text)
		}
	}
	files := 0
	err = filepath.WalkDir("logs", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files++
		if bytes.Contains(content, []byte(token)) || bytes.Contains(content, []byte("admin_token=")) {
			t.Fatalf("%s 带了令牌", path)
		}
		if path == filepath.Join("logs", "console.log") && !bytes.Contains(content, []byte("令牌保存在 .admin-token")) {
			t.Fatalf("控制台输出应有 L54：%s", content)
		}
		return nil
	})
	if err != nil || files == 0 {
		t.Fatalf("logs/：%d 个文件，%v", files, err)
	}
}

// TestLoginLineOffAndController 集群模式关闭与主控经 runServer 在 127.0.0.1 上监听（D60 只换节点模式的那一行）：管理监听就绪时恰写一行
// C2 的登录地址（令牌保存的位置与 .admin-token 里的令牌，与 505ba73 相同），没有 L54
func TestLoginLineOffAndController(t *testing.T) {
	for _, row := range []struct {
		name  string
		start func(t *testing.T) *clusterOffEnv
	}{
		{"集群模式关闭", func(t *testing.T) *clusterOffEnv { return startClusterOffEnv(t, clusterOffFixture(t, false), false) }},
		{"主控", func(t *testing.T) *clusterOffEnv {
			return newControllerTestEnv(t, controllerTestOptions{}).clusterOffEnv
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			env := row.start(t)
			env.manager.mu.RLock()
			listen := env.manager.activeManagement
			env.manager.mu.RUnlock()
			// 端口 0 由系统挑一个空闲端口
			listen.ListenAddr = "127.0.0.1:0"
			ctx, cancel := context.WithCancel(context.Background())
			served := make(chan error, 1)
			go func() { served <- runServer(ctx, listen, commandOptions{}, env.manager) }()
			// 等登录地址那一行（不论哪种写法）写出来：有期限的就绪轮询，不作为断言
			for deadline := time.Now().Add(claimTestDeadline); countLogContaining(env.manager.requests, "管理页面登录地址") == 0; {
				if time.Now().After(deadline) {
					cancel()
					t.Fatalf("%s 内没有写登录地址那一行：%q", claimTestDeadline, serviceLogMessages(env.manager.requests))
				}
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
			select {
			case err := <-served:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(claimTestDeadline):
				t.Fatal("runServer 没有退出")
			}
			tokenPath := adminTokenPath(env.manager.configPath)
			data, err := os.ReadFile(tokenPath)
			if err != nil {
				t.Fatal(err)
			}
			token := strings.TrimSpace(string(data))
			const readyPrefix = "管理服务就绪 | 地址="
			ready := logsWithPrefix(env.manager.requests, readyPrefix)
			if len(token) < 32 || len(ready) != 1 {
				t.Fatalf("令牌 %d 个字符，就绪行 %q", len(token), ready)
			}
			want := "管理页面登录地址（打开一次后浏览器记住登录；令牌保存在 " + tokenPath + "）| " + strings.TrimPrefix(ready[0], readyPrefix) +
				"/?admin_token=" + token
			if lines := logsWithPrefix(env.manager.requests, "管理页面登录地址"); !slices.Equal(lines, []string{want}) {
				t.Fatalf("应恰有一行带令牌的登录地址（与 C2 相同）：%q", lines)
			}
		})
	}
}

// adminCookieRequest 经管理监听的处理器发一次 GET（cookies 为 名字 → 值）
func adminCookieRequest(handler http.Handler, target string, cookies map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, target, nil)
	request.RemoteAddr = "127.0.0.1:40000"
	request.Host = "127.0.0.1:2048"
	for name, value := range cookies {
		request.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// TestNodeAdminCookieName 管理页登录 Cookie 的名字（D60，经 serverHandler）：身份有效的节点（可认领、模式不是 node）带令牌打开管理页时写
// aistudio2api_admin_<节点 ID>，/api/status 认这个名字、不认 C2 的名字（401）；身份缺失的节点、集群模式关闭与主控照旧写 aistudio2api_admin
// （与 C2 逐字节相同），/api/status 认它。登录地址那一行：三种节点都不写令牌（L54），集群模式关闭与主控照旧写带令牌的地址
func TestNodeAdminCookieName(t *testing.T) {
	c2 := api.AdminTokenCookie
	named := api.AdminTokenCookie + "_" + clusterModeTestIdentity().NodeID
	for _, row := range []struct {
		name  string
		start func(t *testing.T) *clusterOffEnv
		want  string
		node  bool
	}{
		{"可认领的节点", func(t *testing.T) *clusterOffEnv {
			return newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true}).clusterOffEnv
		}, named, true},
		{"模式不是 node 的节点", func(t *testing.T) *clusterOffEnv {
			return newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeOff, identity: true}).clusterOffEnv
		}, named, true},
		{"缺少身份的节点", func(t *testing.T) *clusterOffEnv {
			return newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode}).clusterOffEnv
		}, c2, true},
		{"集群模式关闭", func(t *testing.T) *clusterOffEnv { return startClusterOffEnv(t, clusterOffFixture(t, false), false) }, c2, false},
		{"主控", func(t *testing.T) *clusterOffEnv {
			return newControllerTestEnv(t, controllerTestOptions{}).clusterOffEnv
		}, c2, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			env := row.start(t)
			if got := env.manager.clusterAdminCookieName(); (got == "") != (row.want == c2) {
				t.Fatalf("clusterAdminCookieName = %q", got)
			}
			if got := env.manager.clusterHidesLoginToken(); got != row.node {
				t.Fatalf("clusterHidesLoginToken = %t，应为 %t", got, row.node)
			}
			login := adminCookieRequest(env.handler, "/?admin_token="+clusterOffToken+"&tab=logs", nil)
			wantCookie := row.want + "=" + clusterOffToken + "; Path=/; Max-Age=34560000; HttpOnly; SameSite=Strict"
			if login.Code != http.StatusSeeOther || login.Header().Get("Location") != "/?tab=logs" ||
				!slices.Equal(login.Header().Values("Set-Cookie"), []string{wantCookie}) {
				t.Fatalf("带令牌打开管理页：%d %v，Cookie 应为 %q", login.Code, login.Header(), wantCookie)
			}
			if status := adminCookieRequest(env.handler, "/api/status", map[string]string{row.want: clusterOffToken}); status.Code != http.StatusOK {
				t.Fatalf("带 %s 的 /api/status：%d %s", row.want, status.Code, status.Body.String())
			}
			if row.want == named {
				status := adminCookieRequest(env.handler, "/api/status", map[string]string{c2: clusterOffToken})
				if status.Code != http.StatusUnauthorized || !strings.Contains(status.Body.String(), `"code":"admin_token_required"`) {
					t.Fatalf("节点不认 C2 的 Cookie 名：%d %s", status.Code, status.Body.String())
				}
				if page := adminCookieRequest(env.handler, "/", map[string]string{c2: clusterOffToken}); page.Code != http.StatusUnauthorized {
					t.Fatalf("节点的管理页不认 C2 的 Cookie 名：%d", page.Code)
				}
			}
		})
	}
}

// TestClusterCamoufoxDirs 认 Camoufox 进程的目录（D11）：<程序目录>/runtime/camoufox；程序目录经过符号链接时另加解析之后的写法（runtime/camoufox
// 还不在时也有）；设了 CAMOUFOX_PATH 时另加它所在的目录；没有设时只有前两种
func TestClusterCamoufoxDirs(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("建不了符号链接：%v", err)
	}
	t.Setenv("CAMOUFOX_PATH", "")
	want := []string{filepath.Join(link, "runtime", "camoufox"), filepath.Join(real, "runtime", "camoufox")}
	if got := clusterCamoufoxDirs(link); !slices.Equal(got, want) {
		t.Fatalf("经符号链接的程序目录：%q，应为 %q", got, want)
	}
	custom := filepath.Join(base, "browsers", "camoufox-bin")
	t.Setenv("CAMOUFOX_PATH", " "+custom+" ")
	if got := clusterCamoufoxDirs(real); !slices.Equal(got, []string{filepath.Join(real, "runtime", "camoufox"), filepath.Dir(custom)}) {
		t.Fatalf("设了 CAMOUFOX_PATH：%q", got)
	}
}

// TestNodeTestEnvsIgnoreCamoufoxPath 节点测试环境不受开发者 shell 里的 CAMOUFOX_PATH 影响：newClaimTestEnv 与 newNodeTestEnv 准备的节点只认
// 临时目录下的 runtime/camoufox（带上那个目录时，状态里的 Camoufox 进程数会数到整台机器上在那里跑的进程，调整优先级的协程也会去扫它）
func TestNodeTestEnvsIgnoreCamoufoxPath(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "browsers")
	for _, test := range []struct {
		name    string
		prepare func(*testing.T) []string
	}{
		{"newClaimTestEnv", func(t *testing.T) []string { return newClaimTestEnv(t, claimTestOptions{}).node.camoufoxDirs }},
		{"newNodeTestEnv", func(t *testing.T) []string {
			return newNodeTestEnv(t, nodeTestOptions{mode: config.ClusterModeNode, identity: true}).node.camoufoxDirs
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("CAMOUFOX_PATH", filepath.Join(outside, "camoufox-bin"))
			dirs := test.prepare(t)
			if len(dirs) == 0 {
				t.Fatal("节点没有认 Camoufox 进程的目录")
			}
			for _, dir := range dirs {
				if filepath.Base(dir) != "camoufox" || filepath.Base(filepath.Dir(dir)) != "runtime" {
					t.Fatalf("认 Camoufox 进程的目录应只有临时目录下的 runtime/camoufox：%q", dirs)
				}
			}
		})
	}
}
