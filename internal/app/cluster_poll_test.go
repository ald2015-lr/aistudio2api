package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 主控对节点的状态查询（cluster_poll.go）：在 synctest 气泡里跑一台节点的轮询协程，连接换成假的（假的 RoundTrip 按测试设的节点状态
// 回答，连接事件由测试直接发），时钟为气泡的时钟（每 5 秒一次的查询、90 秒失联都按它走），不连任何网络

// pollTestNodeID 为测试节点的 ID
const pollTestNodeID = "n-0a1b2c3d"

// randomHexForTest 返回 n 个随机字节的十六进制（令牌与 Key 在运行时生成）
func randomHexForTest(t *testing.T, n int) string {
	t.Helper()
	buffer := make([]byte, n)
	if _, err := rand.Read(buffer); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buffer)
}

// sha256ForTest 返回 text 的 sha256（十六进制，运行时计算）
func sha256ForTest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// pollTestRecord 返回一条装好了的节点记录（8 核 32 GB：容量够，不报容量太小；指纹核对过）
func pollTestRecord(t *testing.T) cluster.NodeRecord {
	t.Helper()
	return cluster.NodeRecord{
		Name: "n1", Host: "127.0.0.1", SSHPort: 22, LoginUser: "root", InstallDir: "/opt/aistudio2api", NodePort: 2048,
		KeyType: ssh.KeyAlgoED25519, Fingerprint: ssh.FingerprintSHA256(sshtest.NewSigner(t, ssh.KeyAlgoED25519).PublicKey()),
		FingerprintVerified: true, State: cluster.NodeRecordReady, AddedAt: time.Now(), CPUs: 8, MemTotalMB: 32 << 10,
		RootSetupDone: true, KeyInstalled: true,
	}
}

// pollTestBool 返回指向 value 的指针
func pollTestBool(value bool) *bool { return &value }

// pollTestEnv 为状态查询测试的环境：主控的运行状态（测试直接构造，没有管理器）、一台节点与假的连接
type pollTestEnv struct {
	t          *testing.T
	controller *clusterControllerRuntime
	fleet      *clusterFleet
	node       *fleetNode
	token      string

	mu sync.Mutex
	// status 为节点要回答的状态（time 与 boot_ms 在回答时按 boot 与此刻填）；boot 为节点进程的启动时刻
	status cluster.NodeStatus
	boot   time.Time
	// failing 为真时状态查询返回连接错误；body 不为 nil 时原样作为回答的正文，code 不为 0 时为回答的状态码（默认 200）
	failing bool
	body    []byte
	code    int
	// skew 为节点时钟比主控快多少
	skew time.Duration
	// dialErr 不为 nil 时连接失败（之后照常）；dials 为连接次数
	dialErr error
	dials   int
	// requests 为收到的状态查询；events 为连接事件的回调（最近一次连接的），conns 为建过的假连接
	requests []cluster.StatusRequest
	events   func(fleet.ConnEvent)
	conns    []*pollTestConn
	logs     []string
	levels   []string
	admin    []api.AdminEvent
	// nice 为节点记下的浏览器 nice（node-settings 收到的，状态里回显；nil 为还没收到），niceSends 为收到的 node-settings；holdNice 为真时
	// 只记下收到的、不改回显（节点没有应用）
	nice      *int
	niceSends []int
	holdNice  bool
}

// newPollTestEnv 在气泡里建好主控的运行状态与一台节点（record），连接换成假的；节点管理已经“启动”（有 ctx，没有起本机采样），
// 轮询协程由 startNode 起
func newPollTestEnv(t *testing.T, record cluster.NodeRecord) *pollTestEnv {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "runtime", "cluster")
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
	env := &pollTestEnv{t: t, token: randomHexForTest(t, 32), boot: time.Now().Add(-time.Minute)}
	controller := newClusterControllerRuntime(dir, tables, state, false, nil, time.Now)
	controller.log = func(level, message string) {
		env.mu.Lock()
		env.logs = append(env.logs, message)
		env.levels = append(env.levels, level)
		env.mu.Unlock()
	}
	controller.publish = func(event api.AdminEvent) {
		env.mu.Lock()
		env.admin = append(env.admin, event)
		env.mu.Unlock()
	}
	env.controller, env.fleet = controller, controller.fleet
	env.fleet.settings.Store(&clusterFleetSettings{capacity: capacityParamsOf(config.Default())})
	env.fleet.connect = env.connect
	env.node = env.fleet.node(pollTestNodeID)
	secrets := cluster.NewNodeSecrets(env.token, randomHexForTest(t, 32), "")
	env.node.secrets.Store(&secrets)
	env.status = cluster.NodeStatus{
		NodeID: pollTestNodeID, ClusterProto: cluster.ProtoVersion(),
		Version: cluster.NodeVersion{SHA256: record.BinarySHA256, Revision: "abcdef1"},
		State:   cluster.NodeStateInert, InertReason: cluster.InertUnclaimed, Service: "stopped",
		Host:           &cluster.HostStats{CPUs: 8, MemTotalMB: 32 << 10, MemAvailMB: 30 << 10},
		ListenLoopback: pollTestBool(true),
	}
	env.fleet.runMu.Lock()
	env.fleet.ctx, env.fleet.cancel = context.WithCancel(context.Background())
	env.fleet.runMu.Unlock()
	t.Cleanup(env.fleet.stop)
	return env
}

// startNode 起节点的轮询协程并等它连上、查完第一次
func (env *pollTestEnv) startNode() {
	env.t.Helper()
	if !env.fleet.startPolling(env.node) {
		env.t.Fatal("轮询协程没有起来")
	}
	synctest.Wait()
}

// connect 为假的连接：dialErr 不为 nil 时返回它，否则返回按 env 回答的假连接，记下事件回调
func (env *pollTestEnv) connect(_ context.Context, opts fleet.ConnOptions) (clusterNodeConn, error) {
	env.mu.Lock()
	defer env.mu.Unlock()
	env.dials++
	if err := env.dialErr; err != nil {
		return nil, err
	}
	if opts.User != fleet.DefaultNodeUser || opts.NodePort != 2048 || len(opts.HostKeyAlgorithms) == 0 {
		env.t.Errorf("连接参数不对：%+v", opts)
	}
	env.events = opts.Events
	conn := &pollTestConn{env: env}
	env.conns = append(env.conns, conn)
	return conn, nil
}

// emit 以连接的 goroutine 的身份发一个连接事件，等轮询协程处理完
func (env *pollTestEnv) emit(kind fleet.ConnEventKind) {
	env.mu.Lock()
	events := env.events
	env.mu.Unlock()
	events(fleet.ConnEvent{Kind: kind})
	synctest.Wait()
}

// set 改节点的回答
func (env *pollTestEnv) set(change func(env *pollTestEnv)) {
	env.mu.Lock()
	defer env.mu.Unlock()
	change(env)
}

// step 让气泡的时钟走 d，等轮询协程处理完
func step(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// dialCount 返回连接次数
func (env *pollTestEnv) dialCount() int {
	env.mu.Lock()
	defer env.mu.Unlock()
	return env.dials
}

// requestCount 返回收到的状态查询数
func (env *pollTestEnv) requestCount() int {
	env.mu.Lock()
	defer env.mu.Unlock()
	return len(env.requests)
}

// adminCount 返回发过的管理事件数
func (env *pollTestEnv) adminCount() int {
	env.mu.Lock()
	defer env.mu.Unlock()
	return len(env.admin)
}

// lastConn 返回最近一次建的假连接
func (env *pollTestEnv) lastConn() *pollTestConn {
	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.conns) == 0 {
		env.t.Fatal("还没有连接")
	}
	return env.conns[len(env.conns)-1]
}

// state 返回节点此刻的派生状态
func (env *pollTestEnv) state() string {
	return env.node.live.snapshot().State
}

// logLines 返回到此刻为止的多服务器日志
func (env *pollTestEnv) logLines() []string {
	env.mu.Lock()
	defer env.mu.Unlock()
	return slices.Clone(env.logs)
}

// count 返回日志里等于 line 的行数
func (env *pollTestEnv) count(line string) int {
	count := 0
	for _, logged := range env.logLines() {
		if logged == line {
			count++
		}
	}
	return count
}

// levelOf 返回日志里第一行等于 line 的级别（没有时为空）
func (env *pollTestEnv) levelOf(line string) string {
	env.mu.Lock()
	defer env.mu.Unlock()
	if index := slices.Index(env.logs, line); index >= 0 {
		return env.levels[index]
	}
	return ""
}

// alertCodes 返回此刻的告警代码
func (env *pollTestEnv) alertCodes() []string {
	return alertCodes(env.node.live.snapshot().Alerts)
}

// lastRequest 返回最近一次状态查询
func (env *pollTestEnv) lastRequest() cluster.StatusRequest {
	env.mu.Lock()
	defer env.mu.Unlock()
	if len(env.requests) == 0 {
		env.t.Fatal("还没有状态查询")
	}
	return env.requests[len(env.requests)-1]
}

// pollTestConn 为假的连接：RoundTrip 按 env 回答状态查询；closed 为轮询协程关掉了它
type pollTestConn struct {
	env    *pollTestEnv
	closed atomic.Bool
}

func (conn *pollTestConn) RoundTrip(request *http.Request) (*http.Response, error) {
	env := conn.env
	data, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	if request.URL.Path == clusterNodeSettingsPath {
		return env.nodeSettings(request, data), nil
	}
	var body cluster.StatusRequest
	if err := json.Unmarshal(data, &body); err != nil {
		env.t.Errorf("状态查询的正文不对：%q", data)
	}
	if request.Method != http.MethodPost || request.URL.Path != clusterStatusPath ||
		request.Header.Get(api.ClusterTokenHeader) != env.token || body.ClusterProto != cluster.ProtoVersion() ||
		body.ControllerID != env.controller.controllerID() {
		env.t.Errorf("状态查询不对：%s %s %+v", request.Method, request.URL.Path, body)
	}
	env.mu.Lock()
	defer env.mu.Unlock()
	env.requests = append(env.requests, body)
	if env.failing {
		return nil, errors.New("connection reset")
	}
	payload := env.body
	if payload == nil {
		status := env.status
		if env.nice != nil {
			nice := *env.nice
			status.BrowserNice = &nice
		}
		now := time.Now()
		status.Time = now.Add(env.skew)
		status.BootMS = now.Sub(env.boot).Milliseconds()
		if payload, err = json.Marshal(status); err != nil {
			env.t.Errorf("编码状态：%v", err)
			return nil, err
		}
	}
	code := http.StatusOK
	if env.code != 0 {
		code = env.code
	}
	return &http.Response{
		StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(bytes.NewReader(payload)), Request: request,
	}, nil
}

// nodeSettings 为假节点的 node-settings：令牌对、取值合规时记下并回显（之后的状态带它），回答 200
func (env *pollTestEnv) nodeSettings(request *http.Request, data []byte) *http.Response {
	var settings cluster.NodeSettings
	code := http.StatusOK
	if request.Method != http.MethodPost || request.Header.Get(api.ClusterTokenHeader) != env.token || json.Unmarshal(data, &settings) != nil ||
		settings.Validate() != nil {
		env.t.Errorf("node-settings 不对：%s %q", request.Method, data)
		code = http.StatusBadRequest
	}
	env.mu.Lock()
	if code == http.StatusOK {
		nice := *settings.BrowserNice
		if !env.holdNice {
			env.nice = &nice
		}
		env.niceSends = append(env.niceSends, nice)
	}
	env.mu.Unlock()
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"applied":true}`)), Request: request}
}

func (conn *pollTestConn) Health() fleet.ConnHealth {
	return fleet.ConnHealth{Connected: !conn.closed.Load(), PoolSize: 2}
}

func (conn *pollTestConn) Close() error {
	conn.closed.Store(true)
	return nil
}

// TestStatusPollerTransitions 派生状态的转换（D16、D61）：就绪 → 第 3 次失败才疑似失联（L36 一次，原因为状态查询）→ 90 秒没有成功的
// 查询为失联（L37）→ 连续成功 2 次才恢复就绪（L38）；重启操作在跑时为重启中，120 秒的失败不写 L36、L37、不计失败（操作结束之后
// 第 1 次失败仍为就绪，第 3 次才疑似失联）；节点进程重启按启动时刻判断：最后一次状态在刚启动时（boot_ms 小）、重启之后看到的
// boot_ms 更大，启动时刻却前移了，重启操作就此结束
func TestStatusPollerTransitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newPollTestEnv(t, pollTestRecord(t))
		env.startNode()
		if state := env.state(); state != cluster.NodeStateReady {
			t.Fatalf("第一次查询成功之后应为就绪：%s", state)
		}
		suspect := clusterLogNodeSuspect("n1", clusterSuspectStatus)

		env.set(func(env *pollTestEnv) { env.failing = true })
		for failure := 1; failure <= 2; failure++ {
			step(5 * time.Second)
			if state := env.state(); state != cluster.NodeStateReady {
				t.Fatalf("第 %d 次失败还应为就绪：%s", failure, state)
			}
		}
		step(5 * time.Second)
		if state := env.state(); state != cluster.NodeStateSuspect || env.count(suspect) != 1 {
			t.Fatalf("第 3 次失败应为疑似失联并写一行 L36：%s %q", state, env.logLines())
		}
		// 最后一次成功在 0 秒：85 秒时还是疑似失联，90 秒时失联
		for elapsed := 20; elapsed <= 85; elapsed += 5 {
			step(5 * time.Second)
		}
		if state := env.state(); state != cluster.NodeStateSuspect {
			t.Fatalf("85 秒时还应为疑似失联：%s", state)
		}
		step(5 * time.Second)
		lost := clusterLogNodeLost("n1", 90)
		if state := env.state(); state != cluster.NodeStateLost || env.count(lost) != 1 || env.count(suspect) != 1 {
			t.Fatalf("90 秒没有成功的查询应为失联（L37 一次，L36 仍一次）：%s %q", state, env.logLines())
		}
		env.set(func(env *pollTestEnv) { env.failing = false })
		step(5 * time.Second)
		if state := env.state(); state != cluster.NodeStateLost {
			t.Fatalf("连续成功 1 次还应为失联：%s", state)
		}
		step(5 * time.Second)
		recovered := clusterLogNodeRecovered("n1")
		if state := env.state(); state != cluster.NodeStateReady || env.count(recovered) != 1 {
			t.Fatalf("连续成功 2 次应恢复就绪并写 L38：%s %q", state, env.logLines())
		}
		if env.levelOf(suspect) != "WARN" || env.levelOf(lost) != "WARN" || env.levelOf(recovered) != "INFO" {
			t.Fatalf("L36、L37 为 WARN，L38 为 INFO：%s %s %s", env.levelOf(suspect), env.levelOf(lost), env.levelOf(recovered))
		}

		// 节点刚重启过（boot_ms 小）时开始重启操作：之后 120 秒都失败，为重启中，不写 L36、L37
		env.set(func(env *pollTestEnv) { env.boot = time.Now().Add(-3 * time.Second) })
		step(5 * time.Second)
		if snapshot := env.node.live.snapshot(); snapshot.Status == nil || snapshot.Status.BootMS != 8000 {
			t.Fatalf("重启之前最后一次状态的 boot_ms 应为 8 秒：%+v", snapshot.Status)
		}
		linesBefore := len(env.logLines())
		op := env.node.beginRestart(time.Now())
		synctest.Wait()
		env.set(func(env *pollTestEnv) { env.failing = true })
		for elapsed := 5; elapsed <= 120; elapsed += 5 {
			step(5 * time.Second)
			if state := env.state(); state != cluster.NodeStateRestarting {
				t.Fatalf("重启操作在跑的第 %d 秒应为重启中：%s", elapsed, state)
			}
		}
		if lines := env.logLines()[linesBefore:]; len(lines) != 0 {
			t.Fatalf("重启中不应写日志：%q", lines)
		}
		// 节点进程在 60 秒前重启：状态的 boot_ms（65 秒）比重启之前的（8 秒）大，启动时刻却前移了
		env.set(func(env *pollTestEnv) {
			env.failing = false
			env.boot = time.Now().Add(-60 * time.Second)
		})
		step(5 * time.Second)
		select {
		case <-op.restarted:
		default:
			t.Fatal("启动时刻前移了，重启操作应已结束")
		}
		if state := env.state(); state != cluster.NodeStateReady {
			t.Fatalf("重启操作结束之后应为就绪：%s", state)
		}
		if current := env.node.opState.Load(); current == op || current.state != clusterOpDone {
			t.Fatalf("重启操作应记为完成：%+v", current)
		}

		// 再一次重启操作：120 秒失败之后操作失败结束（节点没有回来），这期间的失败不算：之后第 1、2 次失败还是就绪，第 3 次才疑似失联
		op = env.node.beginRestart(time.Now())
		synctest.Wait()
		env.set(func(env *pollTestEnv) { env.failing = true })
		for elapsed := 5; elapsed <= 120; elapsed += 5 {
			step(5 * time.Second)
		}
		env.node.finishOp(op, clusterOpFailed, "重启超时")
		synctest.Wait()
		suspects := env.count(suspect)
		for failure := 1; failure <= 2; failure++ {
			step(5 * time.Second)
			if state := env.state(); state != cluster.NodeStateReady || env.count(suspect) != suspects {
				t.Fatalf("重启操作结束之后第 %d 次失败还应为就绪（重启中的失败不算）：%s %q", failure, state, env.logLines())
			}
		}
		step(5 * time.Second)
		if state := env.state(); state != cluster.NodeStateSuspect || env.count(suspect) != suspects+1 {
			t.Fatalf("重启操作结束之后第 3 次失败应为疑似失联：%s %q", state, env.logLines())
		}
		for _, line := range env.logLines() {
			if strings.Contains(line, env.token) {
				t.Fatalf("日志带了节点令牌：%q", line)
			}
		}
	})
}

// TestStatusAlerts 状态里的告警与日志：运行的程序与下发的不同（L42，前 12 位；回到相同再变不同时再写）；时钟偏差越过 2 秒（L41，每次
// 越过写一次），超过 30 秒另标不分配，两档都有 0.5 秒的迟滞（在档位上下抖动时不重复写、告警不来回翻）；协议主版本不同（L40，协议
// 不兼容）；永久惰性（L52，中文原因）；管理监听不在回环；没有机器指标（节点程序太旧）；机器太小（容量太小）；cluster_proto 为
// "1.0\n|x"、惰性原因不认识时告警 node_bad_status，没有一行日志带原文；真实节点协议主版本不同时对状态查询回 409 proto_mismatch
// （clusterCheckPeer）：同样为协议不兼容、写 L40（版本取自说明，不合规时为“未知”），不计失败、不写 L36，只报 proto_mismatch
func TestStatusAlerts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		record := pollTestRecord(t)
		// 下发的与主控自己的程序相同（不报“主控程序已更新”）
		shipped, other := nodeVersion().SHA256, sha256ForTest("other-"+randomHexForTest(t, 8))
		if shipped == "" {
			t.Skip("读不出测试程序的 sha256")
		}
		record.BinarySHA256 = shipped
		env := newPollTestEnv(t, record)
		env.startNode()
		if codes := env.alertCodes(); len(codes) != 0 {
			t.Fatalf("一切正常时不应有告警：%q", codes)
		}

		// 版本不同：L42 一次，之后的查询不再写；回到相同时告警消失，再变不同时再写
		mismatch := clusterLogNodeVersionMismatch("n1", other[:12], shipped[:12])
		env.set(func(env *pollTestEnv) { env.status.Version.SHA256 = other })
		step(5 * time.Second)
		step(5 * time.Second)
		if env.count(mismatch) != 1 || !slices.Contains(env.alertCodes(), clusterAlertVersionMismatch) {
			t.Fatalf("版本不同应写一次 L42 并告警：%q %q", env.logLines(), env.alertCodes())
		}
		env.set(func(env *pollTestEnv) { env.status.Version.SHA256 = shipped })
		step(5 * time.Second)
		if slices.Contains(env.alertCodes(), clusterAlertVersionMismatch) {
			t.Fatalf("版本相同时不应告警：%q", env.alertCodes())
		}
		env.set(func(env *pollTestEnv) { env.status.Version.SHA256 = other })
		step(5 * time.Second)
		if env.count(mismatch) != 2 {
			t.Fatalf("再变不同时应再写 L42：%q", env.logLines())
		}
		env.set(func(env *pollTestEnv) { env.status.Version.SHA256 = shipped })
		step(5 * time.Second)

		// 时钟偏差：越过 2 秒写一次 L41，超过 30 秒另标不分配；回到 2 秒以内再越过时再写
		skewLine := clusterLogNodeClockSkew("n1", 5)
		env.set(func(env *pollTestEnv) { env.skew = 5 * time.Second })
		step(5 * time.Second)
		step(5 * time.Second)
		if env.count(skewLine) != 1 || !slices.Contains(env.alertCodes(), clusterAlertClockSkew) ||
			slices.Contains(env.alertCodes(), clusterAlertClockSkewNoAssign) {
			t.Fatalf("偏差 5 秒应写一次 L41、告警 clock_skew：%q %q", env.logLines(), env.alertCodes())
		}
		env.set(func(env *pollTestEnv) { env.skew = -40 * time.Second })
		step(5 * time.Second)
		if codes := env.alertCodes(); !slices.Contains(codes, clusterAlertClockSkew) || !slices.Contains(codes, clusterAlertClockSkewNoAssign) {
			t.Fatalf("偏差超过 30 秒应另标不分配：%q", codes)
		}
		env.set(func(env *pollTestEnv) { env.skew = time.Second })
		step(5 * time.Second)
		if codes := env.alertCodes(); slices.Contains(codes, clusterAlertClockSkew) {
			t.Fatalf("偏差 1 秒不应告警：%q", codes)
		}
		env.set(func(env *pollTestEnv) { env.skew = 5 * time.Second })
		step(5 * time.Second)
		if env.count(skewLine) != 2 || env.count(clusterLogNodeClockSkew("n1", -40)) != 0 {
			t.Fatalf("再越过 2 秒时应再写 L41（-40 秒那次已在越过的一边，不写）：%q", env.logLines())
		}
		env.set(func(env *pollTestEnv) { env.skew = 0 })
		step(5 * time.Second)

		// 时钟偏差的迟滞：越过 2 秒之后降到 1.5 秒及以内才算回来。偏差在 2 秒上下抖动（2.05、1.95 秒交替）只写一次 L41（秒数向上取整：
		// 3 秒），告警一直在、只在出现时发一次 cluster 事件；1.6 秒仍算越过，1.5 秒算回来，之后 1.95 秒不算越过，再到 2.05 秒时再写
		jitter := clusterLogNodeClockSkew("n1", 3)
		hasCode := func(code string) bool { return slices.Contains(env.alertCodes(), code) }
		eventsBefore := env.adminCount()
		for index := range 10 {
			skew := 1950 * time.Millisecond
			if index%2 == 0 {
				skew = 2050 * time.Millisecond
			}
			env.set(func(env *pollTestEnv) { env.skew = skew })
			step(5 * time.Second)
			if !hasCode(clusterAlertClockSkew) {
				t.Fatalf("第 %d 次（偏差 %v）：越过 2 秒之后在 1.5 秒以上应一直告警 clock_skew：%q", index, skew, env.alertCodes())
			}
		}
		if env.count(jitter) != 1 || env.count(clusterLogNodeClockSkew("n1", 2)) != 0 || env.adminCount()-eventsBefore != 1 {
			t.Fatalf("偏差在 2 秒上下抖动应只写一次 L41（3 秒）、只发一次 cluster 事件：%q 事件 %d", env.logLines(),
				env.adminCount()-eventsBefore)
		}
		env.set(func(env *pollTestEnv) { env.skew = -1600 * time.Millisecond })
		step(5 * time.Second)
		if !hasCode(clusterAlertClockSkew) {
			t.Fatalf("偏差 -1.6 秒仍在迟滞以内，应告警 clock_skew：%q", env.alertCodes())
		}
		env.set(func(env *pollTestEnv) { env.skew = 1500 * time.Millisecond })
		step(5 * time.Second)
		if hasCode(clusterAlertClockSkew) {
			t.Fatalf("偏差降到 1.5 秒应算回来：%q", env.alertCodes())
		}
		env.set(func(env *pollTestEnv) { env.skew = 1950 * time.Millisecond })
		step(5 * time.Second)
		if hasCode(clusterAlertClockSkew) || env.count(jitter) != 1 {
			t.Fatalf("回来之后 1.95 秒不算越过：%q %q", env.alertCodes(), env.logLines())
		}
		env.set(func(env *pollTestEnv) { env.skew = 2050 * time.Millisecond })
		step(5 * time.Second)
		if !hasCode(clusterAlertClockSkew) || env.count(jitter) != 2 {
			t.Fatalf("回来之后再越过 2 秒应再写 L41：%q %q", env.alertCodes(), env.logLines())
		}
		// 不分配同样有迟滞：30.05、29.95 秒交替一直标不分配，降到 29.5 秒及以内取消（2 秒那一档仍在）
		for index := range 4 {
			skew := -29950 * time.Millisecond
			if index%2 == 0 {
				skew = -30050 * time.Millisecond
			}
			env.set(func(env *pollTestEnv) { env.skew = skew })
			step(5 * time.Second)
			if !hasCode(clusterAlertClockSkewNoAssign) {
				t.Fatalf("第 %d 次（偏差 %v）：越过 30 秒之后在 29.5 秒以上应一直标不分配：%q", index, skew, env.alertCodes())
			}
		}
		env.set(func(env *pollTestEnv) { env.skew = -29500 * time.Millisecond })
		step(5 * time.Second)
		if hasCode(clusterAlertClockSkewNoAssign) || !hasCode(clusterAlertClockSkew) {
			t.Fatalf("偏差降到 29.5 秒应取消不分配、仍告警 clock_skew：%q", env.alertCodes())
		}
		env.set(func(env *pollTestEnv) { env.skew = 0 })
		step(5 * time.Second)

		// 管理监听不在回环、没有机器指标
		env.set(func(env *pollTestEnv) {
			env.status.ListenLoopback = pollTestBool(false)
			env.status.Host = nil
		})
		step(5 * time.Second)
		if codes := env.alertCodes(); !slices.Contains(codes, clusterAlertListenNotLoopback) || !slices.Contains(codes, clusterAlertNodeTooOld) {
			t.Fatalf("应告警 listen_not_loopback 与 node_too_old：%q", codes)
		}
		env.set(func(env *pollTestEnv) {
			env.status.ListenLoopback = pollTestBool(true)
			env.status.Host = &cluster.HostStats{CPUs: 8, MemTotalMB: 32 << 10}
		})
		step(5 * time.Second)

		// 容量太小（D34）：节点报的机器只有 2 核 4 GB（记录里预检读到的是 8 核 32 GB，按节点最近报的算）时告警 capacity_too_small，
		// 换回 8 核 32 GB 时消失
		if hasCode(clusterAlertCapacityTooSmall) {
			t.Fatalf("8 核 32 GB 不应告警容量太小：%q", env.alertCodes())
		}
		env.set(func(env *pollTestEnv) { env.status.Host = &cluster.HostStats{CPUs: 2, MemTotalMB: 4 << 10} })
		step(5 * time.Second)
		if !hasCode(clusterAlertCapacityTooSmall) {
			t.Fatalf("2 核 4 GB 应告警容量太小：%q", env.alertCodes())
		}
		env.set(func(env *pollTestEnv) { env.status.Host = &cluster.HostStats{CPUs: 8, MemTotalMB: 32 << 10} })
		step(5 * time.Second)
		if hasCode(clusterAlertCapacityTooSmall) {
			t.Fatalf("换回 8 核 32 GB 时容量太小的告警应消失：%q", env.alertCodes())
		}

		// 永久惰性：L52 一次（中文原因），惰性
		inert := clusterLogNodeInert("n1", clusterInertLabels[clusterInertModeMismatch])
		env.set(func(env *pollTestEnv) { env.status.InertReason = clusterInertModeMismatch })
		step(5 * time.Second)
		step(5 * time.Second)
		if env.state() != cluster.NodeStateInert || env.count(inert) != 1 || !slices.Contains(env.alertCodes(), clusterAlertNodeInert) {
			t.Fatalf("永久惰性应写一次 L52 并告警：%s %q %q", env.state(), env.logLines(), env.alertCodes())
		}
		env.set(func(env *pollTestEnv) { env.status.InertReason = cluster.InertUnclaimed })
		step(5 * time.Second)

		// 协议主版本不同：协议不兼容，L40 一次
		incompatible := clusterLogNodeIncompatible("n1", "2.0", cluster.ProtoVersion())
		env.set(func(env *pollTestEnv) { env.status.ClusterProto = "2.0" })
		step(5 * time.Second)
		step(5 * time.Second)
		if env.state() != cluster.NodeStateIncompatible || env.count(incompatible) != 1 ||
			!slices.Contains(env.alertCodes(), clusterAlertProtoMismatch) {
			t.Fatalf("协议主版本不同应写一次 L40 并告警：%s %q %q", env.state(), env.logLines(), env.alertCodes())
		}

		// 不合规的字符串：清掉不用，告警 node_bad_status，日志不带原文
		env.set(func(env *pollTestEnv) { env.status.ClusterProto = "1.0\n|x" })
		step(5 * time.Second)
		if env.state() != cluster.NodeStateIncompatible || !slices.Contains(env.alertCodes(), clusterAlertNodeBadStatus) ||
			env.count(clusterLogNodeIncompatible("n1", clusterUnknownValue, cluster.ProtoVersion())) != 1 {
			t.Fatalf("写法不对的协议版本应按不兼容、告警 node_bad_status、L40 写“未知”：%s %q %q", env.state(), env.alertCodes(), env.logLines())
		}
		env.set(func(env *pollTestEnv) {
			env.status.ClusterProto = cluster.ProtoVersion()
			env.status.InertReason = "weird|reason"
		})
		step(5 * time.Second)
		if env.state() != cluster.NodeStateInert || !slices.Contains(env.alertCodes(), clusterAlertNodeBadStatus) ||
			env.count(clusterLogNodeInert("n1", clusterUnknownValue)) != 1 {
			t.Fatalf("不认识的惰性原因应按惰性（原因未知）、告警 node_bad_status：%s %q %q", env.state(), env.alertCodes(), env.logLines())
		}

		// 真实节点的 409 proto_mismatch（说明按节点的 clusterProtoMismatchError，版本换成 2.0）
		conflict, ok := clusterProtoMismatchError().(*adminOperationError)
		if !ok {
			t.Fatal("clusterProtoMismatchError 应为 adminOperationError")
		}
		refusal := func(version string) []byte {
			data, err := json.Marshal(map[string]any{"error": map[string]string{
				"code": conflict.code, "message": strings.Replace(conflict.message, cluster.ProtoVersion(), version, 1),
			}})
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
		env.set(func(env *pollTestEnv) {
			env.status.InertReason = cluster.InertUnclaimed
			env.code, env.body = conflict.status, refusal("2.0")
		})
		step(5 * time.Second)
		linesBefore := len(env.logLines())
		for range 4 {
			step(5 * time.Second)
		}
		snapshot := env.node.live.snapshot()
		if env.state() != cluster.NodeStateIncompatible || env.count(incompatible) != 2 || len(env.logLines()) != linesBefore ||
			snapshot.StatusFailures != 0 || snapshot.Status != nil || !slices.Equal(env.alertCodes(), []string{clusterAlertProtoMismatch}) {
			t.Fatalf("409 proto_mismatch 应为协议不兼容、进入时写一次 L40（节点=2.0）、不计失败、只报 proto_mismatch：%s %+v %q %q",
				env.state(), snapshot, env.logLines(), env.alertCodes())
		}
		env.set(func(env *pollTestEnv) { env.body = refusal("1.0\n|x") })
		step(5 * time.Second)
		if env.state() != cluster.NodeStateIncompatible || env.count(clusterLogNodeIncompatible("n1", clusterUnknownValue, cluster.ProtoVersion())) != 2 {
			t.Fatalf("409 的说明里版本不合规时 L40 应写“未知”：%s %q", env.state(), env.logLines())
		}
		for _, line := range env.logLines() {
			if strings.Contains(line, "\n") || strings.Contains(line, "|x") || strings.Contains(line, "weird") {
				t.Fatalf("日志带了节点报的原文：%q", line)
			}
		}
		if lines := env.logLines(); slices.ContainsFunc(lines, func(line string) bool { return strings.Contains(line, "疑似失联") }) {
			t.Fatalf("409 proto_mismatch 不算失败，不应写 L36：%q", lines)
		}
		// 节点换回兼容的版本：照常解析状态
		env.set(func(env *pollTestEnv) { env.code, env.body = 0, nil })
		step(5 * time.Second)
		if env.state() != cluster.NodeStateReady {
			t.Fatalf("节点换回兼容的版本之后应为就绪：%s %q", env.state(), env.alertCodes())
		}
		env.mu.Lock()
		events := len(env.admin)
		event := env.admin[0]
		env.mu.Unlock()
		if data, ok := event.Data.(clusterEventData); events == 0 || event.Type != "cluster" || !ok || data.NodeID != pollTestNodeID ||
			data.Kind != "state" {
			t.Fatalf("状态或告警变了应发 cluster 事件：%d %+v", events, event)
		}
	})
}

// TestStatusAcksPortReports 端口变化的确认（D14）：下一次状态查询的 ack_seq 等于上一次回答的 report_seq；序号不大于它的条目不重复记；
// 节点进程重启（启动时刻前移）之后序号从 1 重新数，记下的序号作废。不按规矩报的节点（没有 report_seq、同一个序号重复、report_seq
// 往回走、换端口的账户 ID 超长）不能让主控内存里的条目越攒越多：这些条目不记，账户 ID 不合规的告警 node_bad_status
func TestStatusAcksPortReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newPollTestEnv(t, pollTestRecord(t))
		at := time.Now()
		env.set(func(env *pollTestEnv) {
			env.status.Ports = cluster.NodePorts{ReportSeq: 3,
				ExcludedNew: []cluster.PortExcluded{{Seq: 1, Port: 20001, At: at}, {Seq: 2, Port: 20002, At: at, Auto: true}},
				AutoMoves:   []cluster.PortAutoMove{{Seq: 3, Account: "a@example.com", From: 20002, To: 20003, At: at}},
			}
		})
		env.startNode()
		if request := env.lastRequest(); request.AckSeq != 0 {
			t.Fatalf("第一次查询不应确认：%+v", request)
		}
		step(5 * time.Second)
		if request, snapshot := env.lastRequest(), env.node.live.snapshot(); request.AckSeq != 3 || snapshot.PortReports != 3 {
			t.Fatalf("下一次查询应确认 3、记下 3 条：%+v %d", request, snapshot.PortReports)
		}
		// 节点删掉了确认过的，又来一条
		env.set(func(env *pollTestEnv) {
			env.status.Ports = cluster.NodePorts{ReportSeq: 4, ExcludedNew: []cluster.PortExcluded{{Seq: 4, Port: 20004, At: at}}}
		})
		step(5 * time.Second)
		step(5 * time.Second)
		if request, snapshot := env.lastRequest(), env.node.live.snapshot(); request.AckSeq != 4 || snapshot.PortReports != 4 {
			t.Fatalf("应确认 4、共记下 4 条：%+v %d", request, snapshot.PortReports)
		}
		// 节点进程重启：序号从 1 重新数
		env.set(func(env *pollTestEnv) {
			env.boot = time.Now()
			env.status.Ports = cluster.NodePorts{ReportSeq: 1, ExcludedNew: []cluster.PortExcluded{{Seq: 1, Port: 20005, At: at}}}
		})
		step(5 * time.Second)
		step(5 * time.Second)
		if request, snapshot := env.lastRequest(), env.node.live.snapshot(); request.AckSeq != 1 || snapshot.PortReports != 5 {
			t.Fatalf("节点重启之后应确认新的序号 1、另记下 1 条：%+v %d", request, snapshot.PortReports)
		}

		// 没有 report_seq：一条也不收（每次都报同一条也不累积）
		move := func(seq uint64, account string) cluster.PortAutoMove {
			return cluster.PortAutoMove{Seq: seq, Account: account, From: 20001, To: 20002, At: at}
		}
		env.set(func(env *pollTestEnv) {
			env.status.Ports = cluster.NodePorts{AutoMoves: []cluster.PortAutoMove{move(2, "b@example.com")}}
		})
		for range 3 {
			step(5 * time.Second)
		}
		if request, snapshot := env.lastRequest(), env.node.live.snapshot(); request.AckSeq != 1 || snapshot.PortReports != 5 {
			t.Fatalf("没有 report_seq 时不应记：%+v %d", request, snapshot.PortReports)
		}
		// 同一个序号重复、已确认过的序号、超过 report_seq 的序号都不记；账户 ID 超长（512 KiB）的丢掉并告警
		long := strings.Repeat("a", 512<<10)
		env.set(func(env *pollTestEnv) {
			env.status.Ports = cluster.NodePorts{ReportSeq: 4,
				ExcludedNew: []cluster.PortExcluded{{Seq: 1, Port: 20006, At: at}, {Seq: 5, Port: 20007, At: at}},
				AutoMoves:   []cluster.PortAutoMove{move(1, "c@example.com"), move(2, "b@example.com"), move(2, "b@example.com"), move(3, long)},
			}
		})
		step(5 * time.Second)
		step(5 * time.Second)
		if request, snapshot := env.lastRequest(), env.node.live.snapshot(); request.AckSeq != 4 || snapshot.PortReports != 6 ||
			!slices.Contains(env.alertCodes(), clusterAlertNodeBadStatus) {
			t.Fatalf("只应另记下序号 2 的一条、确认 4、告警 node_bad_status：%+v %d %q", request, snapshot.PortReports, env.alertCodes())
		}
		// report_seq 往回走（节点没有重启）：已确认的不再记，ack_seq 不往回退
		env.set(func(env *pollTestEnv) {
			env.status.Ports = cluster.NodePorts{ReportSeq: 2, AutoMoves: []cluster.PortAutoMove{move(2, "b@example.com")}}
		})
		for range 3 {
			step(5 * time.Second)
		}
		if request, snapshot := env.lastRequest(), env.node.live.snapshot(); request.AckSeq != 4 || snapshot.PortReports != 6 {
			t.Fatalf("report_seq 往回走时不应再记、ack_seq 不应往回退：%+v %d", request, snapshot.PortReports)
		}
		env.node.live.mu.Lock()
		kept := 0
		for _, entry := range env.node.live.autoMoves {
			kept += len(entry.Account)
		}
		env.node.live.mu.Unlock()
		if kept >= len(long) {
			t.Fatalf("超长的账户 ID 不应留在内存里：%d 字节", kept)
		}
	})
}

// TestRestartOpWithoutPriorStatus 重启操作开始时节点还没有成功回答过状态（主控启动以来节点进程一直连不上，D61）：之后节点回答的启动时刻
// （按测到的时钟偏差换成主控的时钟）早于操作开始的，不算重启过，操作照旧在等；晚于的（节点进程在操作开始之后起来）操作就此结束。节点
// 时钟快 40 秒：不按偏差换算时，早于操作开始 30 秒的启动时刻会被误当成重启过
func TestRestartOpWithoutPriorStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newPollTestEnv(t, pollTestRecord(t))
		env.set(func(env *pollTestEnv) {
			env.failing = true
			env.skew = 40 * time.Second
		})
		env.startNode()
		op := env.node.beginRestart(time.Now())
		synctest.Wait()
		env.set(func(env *pollTestEnv) {
			env.failing = false
			env.boot = time.Now().Add(-30 * time.Second)
		})
		for range 4 {
			step(5 * time.Second)
		}
		select {
		case <-op.restarted:
			t.Fatal("节点进程在操作开始之前就在跑，不应算重启过")
		default:
		}
		if snapshot := env.node.live.snapshot(); env.state() != cluster.NodeStateRestarting || snapshot.Status == nil {
			t.Fatalf("操作还在等时应为重启中（状态照常记下）：%s %+v", env.state(), snapshot)
		}
		env.set(func(env *pollTestEnv) { env.boot = time.Now() })
		step(5 * time.Second)
		select {
		case <-op.restarted:
		default:
			t.Fatal("节点进程在操作开始之后起来，重启操作应已结束")
		}
		if state := env.state(); state != cluster.NodeStateReady {
			t.Fatalf("重启操作结束之后应为就绪：%s", state)
		}
	})
}

// TestKeepaliveSuspectFromConn 连接的事件（D16）：控制连接的保活连续失败 3 次（suspect）→ 疑似失联，L36 原因为保活；恢复之后连续成功
// 2 次才回到就绪（L38）；控制连接断开 → 疑似失联，L36 原因为连接断开；保活疑似失联之后控制连接被关掉再重连（NodeConn 的真实顺序
// suspect → control_closed → reconnected，没有 recovered）→ 连续成功 2 次回到就绪（L38）；重启操作在跑时两种事件都不写 L36
func TestKeepaliveSuspectFromConn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newPollTestEnv(t, pollTestRecord(t))
		env.startNode()
		keepalive := clusterLogNodeSuspect("n1", clusterSuspectKeepalive)
		env.emit(fleet.ConnSuspect)
		if state := env.state(); state != cluster.NodeStateSuspect || env.count(keepalive) != 1 {
			t.Fatalf("保活疑似失联应为疑似失联并写 L36（保活）：%s %q", state, env.logLines())
		}
		env.emit(fleet.ConnRecovered)
		step(5 * time.Second)
		if state := env.state(); state != cluster.NodeStateSuspect {
			t.Fatalf("恢复之后连续成功 1 次还应为疑似失联：%s", state)
		}
		step(5 * time.Second)
		if state := env.state(); state != cluster.NodeStateReady || env.count(clusterLogNodeRecovered("n1")) != 1 {
			t.Fatalf("连续成功 2 次应回到就绪并写 L38：%s %q", state, env.logLines())
		}
		closed := clusterLogNodeSuspect("n1", clusterSuspectClosed)
		env.emit(fleet.ConnControlClosed)
		if state := env.state(); state != cluster.NodeStateSuspect || env.count(closed) != 1 || env.count(keepalive) != 1 {
			t.Fatalf("控制连接断开应为疑似失联并写 L36（连接断开）：%s %q", state, env.logLines())
		}
		env.emit(fleet.ConnReconnected)
		step(5 * time.Second)
		step(5 * time.Second)
		if state := env.state(); state != cluster.NodeStateReady {
			t.Fatalf("重连之后连续成功 2 次应回到就绪：%s", state)
		}

		// 保活疑似失联、空闲之后 NodeConn 关掉控制连接再重连：新的控制连接不会再报 recovered
		recovered := clusterLogNodeRecovered("n1")
		env.emit(fleet.ConnSuspect)
		env.emit(fleet.ConnControlClosed)
		if state := env.state(); state != cluster.NodeStateSuspect || env.count(keepalive) != 2 || env.count(closed) != 1 {
			t.Fatalf("保活疑似失联之后控制连接断开：疑似失联，只写一次 L36（保活）：%s %q", state, env.logLines())
		}
		env.emit(fleet.ConnReconnected)
		step(5 * time.Second)
		if state := env.state(); state != cluster.NodeStateSuspect {
			t.Fatalf("重连之后连续成功 1 次还应为疑似失联：%s", state)
		}
		step(5 * time.Second)
		if state := env.state(); state != cluster.NodeStateReady || env.count(recovered) != 3 {
			t.Fatalf("保活疑似失联之后重连、连续成功 2 次应回到就绪并写 L38：%s %q", state, env.logLines())
		}

		op := env.node.beginRestart(time.Now())
		synctest.Wait()
		linesBefore := len(env.logLines())
		env.emit(fleet.ConnSuspect)
		env.emit(fleet.ConnControlClosed)
		if state := env.state(); state != cluster.NodeStateRestarting {
			t.Fatalf("重启操作在跑时应为重启中：%s", state)
		}
		if lines := env.logLines()[linesBefore:]; len(lines) != 0 {
			t.Fatalf("重启中保活失败与连接断开都不写 L36：%q", lines)
		}
		env.node.finishOp(op, clusterOpFailed, "")
		synctest.Wait()
		// 控制连接断开时保活的疑似失联随之清掉（与 NodeConn 相同）：重启操作结束时按连接断开写 L36
		if state := env.state(); state != cluster.NodeStateSuspect || env.count(closed) != 2 || env.count(keepalive) != 2 {
			t.Fatalf("重启操作结束时控制连接仍断开，应为疑似失联（L36 原因为连接断开）：%s %q", state, env.logLines())
		}
	})
}

// TestStatusBodyLimit 状态查询的回答超过 1 MiB（D53）：算一次失败，什么也不解析（最近的状态不变）
func TestStatusBodyLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newPollTestEnv(t, pollTestRecord(t))
		env.startNode()
		before := env.node.live.snapshot()
		big := env.status
		big.Service = "running"
		big.Time = time.Now()
		data, err := json.Marshal(big)
		if err != nil {
			t.Fatal(err)
		}
		padded := append([]byte(`{"pad":"`+strings.Repeat("x", 2<<20)+`",`), data[1:]...)
		env.set(func(env *pollTestEnv) { env.body = padded })
		step(5 * time.Second)
		after := env.node.live.snapshot()
		if after.StatusFailures != 1 || after.Successes != 0 || after.LastError != "节点状态的回答过长" {
			t.Fatalf("超过 1 MiB 应算一次失败：%+v", after)
		}
		if after.Status == nil || after.Status.Service != before.Status.Service || !after.StatusAt.Equal(before.StatusAt) {
			t.Fatalf("超过 1 MiB 的回答不应解析：%+v", after.Status)
		}
		// 1 MiB 以内的同样内容照常解析
		env.set(func(env *pollTestEnv) { env.body = data })
		step(5 * time.Second)
		if after := env.node.live.snapshot(); after.Status.Service != "running" || after.StatusFailures != 0 {
			t.Fatalf("1 MiB 以内的回答应照常解析：%+v", after)
		}
	})
}

// TestStopPollingWaitsForPoller stopPolling 停下轮询协程并等它退出（删除节点时在这之后才关连接、删节点秘密与 known_hosts，D26）：
// 轮询协程在连接时被停下，连接的回调还要再过 1 秒（气泡的时钟，只在其余协程都阻塞时才走）才返回；stopPolling 返回时回调已经返回、
// 协程已经清掉自己的句柄。之后再停返回假
func TestStopPollingWaitsForPoller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newPollTestEnv(t, pollTestRecord(t))
		var returned atomic.Bool
		env.fleet.connect = func(ctx context.Context, _ fleet.ConnOptions) (clusterNodeConn, error) {
			<-ctx.Done()
			time.Sleep(time.Second)
			returned.Store(true)
			return nil, ctx.Err()
		}
		if !env.fleet.startPolling(env.node) {
			t.Fatal("轮询协程没有起来")
		}
		synctest.Wait()
		if !env.fleet.stopPolling(env.node) {
			t.Fatal("应有在跑的轮询协程")
		}
		env.fleet.mu.Lock()
		handle := env.node.poller
		env.fleet.mu.Unlock()
		if !returned.Load() || handle != nil {
			t.Fatalf("stopPolling 返回时轮询协程应已退出：连接的回调返回了 %t，句柄 %v", returned.Load(), handle)
		}
		if env.fleet.stopPolling(env.node) {
			t.Fatal("轮询协程退出之后再停应返回假")
		}
	})
}

// TestPollerDialRefusals 连接时主机密钥变了（L39）或主控密钥被拒绝（L55）：各写一次，不再重试，等重新授权；重新授权之后重新连接。
// 其余连接失败按退避重试、算状态查询失败
func TestPollerDialRefusals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newPollTestEnv(t, pollTestRecord(t))
		env.set(func(env *pollTestEnv) { env.dialErr = fleet.ErrHostKeyChanged })
		env.startNode()
		step(time.Minute)
		hostKey := clusterLogNodeHostKeyChanged("n1")
		if state, dials := env.state(), env.dialCount(); state != cluster.NodeStateHostKeyChanged || env.count(hostKey) != 1 || dials != 1 {
			t.Fatalf("主机密钥变了应写一次 L39、不再重试：%s %d %q", state, dials, env.logLines())
		}
		if !slices.Contains(env.alertCodes(), clusterAlertHostKeyChanged) {
			t.Fatalf("应告警 host_key_changed：%q", env.alertCodes())
		}
		env.set(func(env *pollTestEnv) { env.dialErr = fleet.ErrKeyRefused })
		env.node.signalReauthorized()
		synctest.Wait()
		step(time.Minute)
		keyRefused := clusterLogNodeKeyRefused("n1")
		if state, dials := env.state(), env.dialCount(); state != cluster.NodeStateKeyRefused || env.count(keyRefused) != 1 || dials != 2 {
			t.Fatalf("主控密钥被拒绝应写一次 L55、不再重试：%s %d %q", state, dials, env.logLines())
		}
		env.set(func(env *pollTestEnv) { env.dialErr = errors.New("connection refused") })
		env.node.signalReauthorized()
		synctest.Wait()
		// 1、2、4 秒退避：第 3 次失败时疑似失联
		step(3 * time.Second)
		if state, dials := env.state(), env.dialCount(); state != cluster.NodeStateSuspect || dials != 5 {
			t.Fatalf("连接失败 3 次应为疑似失联：%s %d", state, dials)
		}
		env.set(func(env *pollTestEnv) { env.dialErr = nil })
		step(4 * time.Second)
		step(5 * time.Second)
		if state := env.state(); state != cluster.NodeStateReady {
			t.Fatalf("连上之后连续成功 2 次应为就绪：%s", state)
		}
	})
}

// TestConnRefusalEvents 已经就绪的节点由连接自己（重连或另开池连接时）发现主机密钥变了（ConnHostKeyChanged，D20）或主控密钥被拒绝
// （ConnKeyRefused，D52、D63）：进入对应状态，各写一次 L39/L55 并告警，关掉连接、停掉每 5 秒的查询，之后不再查询也不再连接（旧连接
// 再报的同一事件不重写），等重新授权；重新授权之后重新连接，回到就绪
func TestConnRefusalEvents(t *testing.T) {
	for _, test := range []struct {
		kind  fleet.ConnEventKind
		state string
		line  string
		alert string
	}{
		{fleet.ConnHostKeyChanged, cluster.NodeStateHostKeyChanged, clusterLogNodeHostKeyChanged("n1"), clusterAlertHostKeyChanged},
		{fleet.ConnKeyRefused, cluster.NodeStateKeyRefused, clusterLogNodeKeyRefused("n1"), clusterAlertKeyRefused},
	} {
		t.Run(string(test.kind), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newPollTestEnv(t, pollTestRecord(t))
				env.startNode()
				step(5 * time.Second)
				if state := env.state(); state != cluster.NodeStateReady {
					t.Fatalf("开始时应为就绪：%s", state)
				}
				conn := env.lastConn()
				env.emit(test.kind)
				requests := env.requestCount()
				snapshot := env.node.live.snapshot()
				if snapshot.State != test.state || env.count(test.line) != 1 || env.levelOf(test.line) != "WARN" ||
					!slices.Contains(env.alertCodes(), test.alert) {
					t.Fatalf("连接报 %s 应进入 %s、写一次日志并告警：%s %q %q", test.kind, test.state, snapshot.State, env.logLines(),
						env.alertCodes())
				}
				if !conn.closed.Load() || snapshot.Connected {
					t.Fatalf("连接报 %s 之后应关掉连接：closed=%v connected=%v", test.kind, conn.closed.Load(), snapshot.Connected)
				}
				step(time.Minute)
				env.emit(test.kind)
				if got := env.requestCount(); got != requests || env.dialCount() != 1 {
					t.Fatalf("等重新授权时不应再查询、再连接：查询 %d → %d，连接 %d 次", requests, got, env.dialCount())
				}
				if env.state() != test.state || env.count(test.line) != 1 {
					t.Fatalf("等重新授权时应保持 %s、不重写日志：%s %q", test.state, env.state(), env.logLines())
				}

				env.node.signalReauthorized()
				synctest.Wait()
				step(10 * time.Second)
				if state := env.state(); state != cluster.NodeStateReady || env.dialCount() != 2 || env.requestCount() <= requests ||
					slices.Contains(env.alertCodes(), test.alert) {
					t.Fatalf("重新授权之后应重新连接、回到就绪：%s 连接 %d 次 查询 %d → %d %q", state, env.dialCount(), requests,
						env.requestCount(), env.alertCodes())
				}
			})
		})
	}
}
