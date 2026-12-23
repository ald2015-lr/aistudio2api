package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
)

// 主控对每台节点的连接与状态查询（C3，D16、D17、D46、D53、D61）：
//   - 连接：fleet.Dial（aistudio 用户、主控密钥、严格的 known_hosts 与登记的主机密钥算法），失败时按 1、2、4 … 30 秒退避重试，每次失败
//     算一次状态查询失败；主机密钥变了时进入“主机密钥变了”（L39）、主控密钥被拒绝时进入“主控密钥被拒绝”（L55），都不再重试，等重新确认
//     指纹或重新授权（signalReauthorized）。连上之后断开的连接由 NodeConn 自己重连，它的事件（保活疑似失联、控制连接断开与恢复、主机密钥
//     变了、主控密钥被拒绝）记进派生状态的输入；
//   - 状态查询：每 5 秒经连接池 POST /internal/cluster/v1/status（主控 ID、协议版本、ack_seq 为已经记下的端口变化的最大序号），5 秒超时，
//     回答至多 1 MiB（D53：超过时算失败、什么也不解析）。回答先经 cluster.ValidateNodeStatusStrings 校验（不合规的字段清掉，告警
//     node_bad_status），之后才读。协议主版本不同的节点对带 cluster_proto 的查询回 409 proto_mismatch（clusterCheckPeer）：算联系上了、
//     协议不兼容（不计失败，节点的版本取自说明并按 D53 校验）；节点身份里登记的主控 ID 与本机不同时回 409 controller_mismatch：算一次
//     失败，最近的错误写明。两种拒绝都不给状态，原因记进 refusal（设置同步不能核对节点 ID 时写明）。状态里的 node_id 与登记的不同
//     （节点端口上回答的不是这台节点）时这次状态不用：算一次失败、告警 node_bad_status，之后才同步设置、下发 nice（cluster_sync.go）——
//     只是弱的身份核对，节点 ID 不是秘密；
//   - 派生状态：cluster.DeriveNodeState（重启操作在跑时为重启中，期间不计失败，D61），进入疑似失联、失联、恢复、主机密钥变了、协议不兼容、
//     惰性、主控密钥被拒绝时写 L36～L40、L52、L55；告警（版本 D17、时钟偏差 D46、协议、永久惰性、管理监听不在回环、程序太旧、状态不合规、
//     容量太小等）随每次状态更新；派生状态或告警变了时发 cluster 事件（D40）；
//   - 节点进程重启按启动时刻（status.time − boot_ms）判断（cluster.Restarted，D61）：重启操作在等的就此结束，已经记下的端口变化序号作废。
//
// 每台节点一个协程（clusterFleet.poll），连接事件由连接的 goroutine 记下、叫醒它按顺序处理：派生状态只在这个协程里算

const (
	// clusterStatusPath 为节点内部接口的状态查询
	clusterStatusPath = "/internal/cluster/v1/status"
	// clusterStatusTimeout 为一次状态查询的期限
	clusterStatusTimeout = 5 * time.Second
	// clusterStatusBodyLimit 为状态查询回答的上限（D53）
	clusterStatusBodyLimit = 1 << 20
	// clusterDialTimeout 为一次连接节点（含握手与连接池的前两条）的期限
	clusterDialTimeout = 30 * time.Second
	// clusterDialBackoffMax 为连接失败之后重试的最长间隔（1、2、4 … 30 秒）
	clusterDialBackoffMax = 30 * time.Second
	// clusterSkewWarn 与 clusterSkewNoAssign 为时钟偏差的两档（D46）：超过前者告警并写 L41，超过后者另标“不分配”。clusterSkewHysteresis
	// 为两档的迟滞：越过一档之后，偏差（绝对值）降到这一档减 0.5 秒及以内才算回来——测量本身有几十毫秒的抖动（往返不对称，节点读时间之后
	// 还要扫进程、算号池计数），偏差在档位上下抖动时 L41、告警与 cluster 事件不来回翻
	clusterSkewWarn       = 2 * time.Second
	clusterSkewNoAssign   = 30 * time.Second
	clusterSkewHysteresis = 500 * time.Millisecond
	// clusterPortReportKeep 为每台节点在内存里留着的端口变化条数（停用与换端口各自；C4 起由主控处理，C3 只显示条数）
	clusterPortReportKeep = 1024
	// clusterShortSHA 为日志里 sha256 显示的位数
	clusterShortSHA = 12
)

// 节点的告警（clusterNodeAlert.Code；页面的中文在 i18n-cluster.ts，Message 为日志与接口里的说明）
const (
	clusterAlertHostKeyChanged      = "host_key_changed"
	clusterAlertKeyRefused          = "key_refused"
	clusterAlertClockSkew           = "clock_skew"
	clusterAlertClockSkewNoAssign   = "clock_skew_no_assign"
	clusterAlertVersionMismatch     = "version_mismatch"
	clusterAlertControllerNewer     = "controller_newer"
	clusterAlertProtoMismatch       = "proto_mismatch"
	clusterAlertNodeInert           = "node_inert"
	clusterAlertListenNotLoopback   = "listen_not_loopback"
	clusterAlertCapacityTooSmall    = "capacity_too_small"
	clusterAlertNodeTooOld          = "node_too_old"
	clusterAlertProvisionIncomplete = "provision_incomplete"
	clusterAlertNodeBadStatus       = "node_bad_status"
	clusterAlertFingerprintUnverify = "fingerprint_unverified"
)

// clusterUnknownValue 为节点报的取值不合规、写不进日志时用的写法
const clusterUnknownValue = "未知"

// errClusterKeyMissing 为还没有主控密钥（或读不出来）时连接节点的错误
var errClusterKeyMissing = errors.New("主控密钥不存在或读不出来")

// clusterNodeConn 为状态查询用到的到节点的连接：生产为 *fleet.NodeConn（clusterFleetConn），状态查询的测试换成假的
type clusterNodeConn interface {
	// RoundTrip 经连接池发一个 HTTP 请求到节点的 127.0.0.1:<节点端口>
	RoundTrip(*http.Request) (*http.Response, error)
	// Health 返回连接的现状
	Health() fleet.ConnHealth
	// Close 关闭连接（可以重复调用）
	Close() error
}

// clusterFleetConn 把 *fleet.NodeConn 包成 clusterNodeConn
type clusterFleetConn struct {
	conn *fleet.NodeConn
}

func (c clusterFleetConn) RoundTrip(request *http.Request) (*http.Response, error) {
	return c.conn.Transport().RoundTrip(request)
}
func (c clusterFleetConn) Health() fleet.ConnHealth { return c.conn.Health() }
func (c clusterFleetConn) Close() error             { return c.conn.Close() }

// clusterConnEvent 为一个连接事件（gen 为发出它的连接是第几次连接：已经换掉的连接的事件丢掉）
type clusterConnEvent struct {
	gen  uint64
	kind fleet.ConnEventKind
}

// clusterNodeAlert 为节点的一条告警
type clusterNodeAlert struct {
	Code    string
	Message string
}

// clusterNodeLive 为一台节点的状态查询结果与派生状态（自己的锁；只由这台节点的轮询协程改，服务器页读快照）
type clusterNodeLive struct {
	mu sync.Mutex
	// state 为派生状态（DeriveNodeState；还没算过时为空）
	state string
	// status 为最近一次成功、校验过的状态（开始连接或重新授权以来还没有成功过时为 nil），statusAt 为收到它的时刻
	status   *cluster.NodeStatus
	statusAt time.Time
	// lastSuccess 为最近一次成功的状态查询的时刻；还没有成功过时为开始连接的时刻（失联按它算）
	lastSuccess time.Time
	// statusFailures 与 successes 为状态查询的连续失败与连续成功次数（连接失败算状态查询失败）
	statusFailures int
	successes      int
	// connected 为控制连接连着；keepaliveSuspect 为控制连接的保活连续失败 3 次、还没有恢复
	connected        bool
	keepaliveSuspect bool
	// hostKeyChanged、keyRefused 为最近一次连接被 known_hosts 拒绝（主机密钥变了）、公钥认证被拒绝；重新授权之后清掉
	hostKeyChanged bool
	keyRefused     bool
	// repinned 为主机密钥变了之后重试接口重新钉住的指纹（D63）。这时 hostKeyChanged 仍为真：轮询协程照旧等到这一次重新授权连上
	// （connect）才重新连接，下一次重试也照旧按重新授权跑；重新授权在 connect 之前失败（多半是密码输错）时，主机密钥已经确认过，重试只要
	// 密码。轮询协程重新连接或再被 known_hosts 拒绝时清掉
	repinned string
	// restarting 为上一次算状态时重启操作在跑（结束时失联的计时从结束的时刻重新起算）
	restarting bool
	// boot 为节点进程的启动时刻（最近一次状态的 time − boot_ms）
	boot time.Time
	// ackSeq 为已经记下的端口变化的最大序号（下一次状态查询的 ack_seq）；excludedNew、autoMoves 为记下的端口变化（C4 处理）
	ackSeq      uint64
	excludedNew []cluster.PortExcluded
	autoMoves   []cluster.PortAutoMove
	// rtt 为最近一次状态查询的往返时长，skew 为节点时钟减去主控时钟（按往返的一半校正，D46），hasSkew 为已经测过
	rtt     time.Duration
	skew    time.Duration
	hasSkew bool
	// badFields 为最近一次状态里不合规的字段（D53）
	badFields []string
	// lastError 为最近一次连接或状态查询失败的原因（不带地址与绝对路径）
	lastError string
	// idMismatch 为最近一次状态查询的回答报的 node_id 与登记的不同（节点端口上回答的不是这台节点：那次状态不用，算失败）；之后 node_id
	// 相符的状态清掉。为真时不同步设置、不下发 nice（cluster_sync.go）
	idMismatch bool
	// protoRefused 为最近一次状态查询节点回了 409 proto_mismatch（协议主版本不同，不给状态）；refusedProto 为从说明里取出、校验过的
	// 节点的协议版本（取不到或不合规时为空）。之后成功的状态查询、轮询协程开始连接与重新授权时清掉
	protoRefused bool
	refusedProto string
	// refusal 为节点最近一次拒绝状态查询的原因（409 proto_mismatch 为 clusterProtoRefusedText，409 controller_mismatch 为
	// clusterControllerRefusedText），空为没有拒绝过。没有状态时设置同步按它写不能同步的原因（nodeIdentityProblem：节点 ID 同样没有
	// 核对）。与 protoRefused 一起清掉：之后成功的状态查询、轮询协程开始连接与重新授权时
	refusal string
	// alerts 为告警（按代码排序）
	alerts []clusterNodeAlert
	// viewLost 在节点失联时关闭（查看节点进行中的转发随之中断，见 nodeViewTarget）：第一次查看节点时建，关闭之后清掉，恢复之后再查看时
	// 建新的
	viewLost chan struct{}
	// 日志的“每次进入写一次”：时钟偏差已越过 2 秒（带迟滞，见 clusterSkewHysteresis；skewNoAssign 为已越过 30 秒）、版本已不同、已写过惰性
	// （原因）与协议不兼容（节点的版本）的 L52、L40
	skewHigh           bool
	skewNoAssign       bool
	versionMismatch    bool
	inertLogged        string
	incompatibleLogged string
	// niceSent 为最近一次状态之后已经下发过 nice（每次状态至多一次，D10）；syncDue 为节点进程重启或重新连上之后要同步一次（起因，空为
	// 不要），lastAutoSync 为上一次这样的同步（每台每 30 秒至多一次，D48）；restartRequired 为最近一次同步说要重启进程才生效、之后
	// 还没有看到节点进程重启（见 cluster_sync.go）
	niceSent        bool
	syncDue         string
	lastAutoSync    time.Time
	restartRequired bool
}

// unansweredLocked 返回节点多久没有成功回答过状态查询，lost 为已经到了失联的 90 秒（cluster.LostAfter，与 DeriveNodeState 同一个
// 判断；重启操作在跑时派生状态为重启中，这里照样算）。调用方持有 mu
func (live *clusterNodeLive) unansweredLocked(now time.Time) (silence time.Duration, lost bool) {
	if live.lastSuccess.IsZero() {
		return 0, false
	}
	silence = now.Sub(live.lastSuccess)
	return silence, silence >= cluster.LostAfter
}

// clusterNodeSnapshot 为一台节点的状态查询结果的快照（服务器页与测试读）
type clusterNodeSnapshot struct {
	State          string
	Status         *cluster.NodeStatus
	StatusAt       time.Time
	LastSuccess    time.Time
	StatusFailures int
	Successes      int
	Connected      bool
	RTT            time.Duration
	Skew           time.Duration
	HasSkew        bool
	AckSeq         uint64
	PortReports    int
	LastError      string
	Alerts         []clusterNodeAlert
	// RestartRequired 为最近一次设置同步说要重启节点进程、之后还没有重启过
	RestartRequired bool
}

// snapshot 返回节点状态查询结果的快照（状态与告警都是副本）
func (live *clusterNodeLive) snapshot() clusterNodeSnapshot {
	live.mu.Lock()
	defer live.mu.Unlock()
	snapshot := clusterNodeSnapshot{
		State: live.state, StatusAt: live.statusAt, LastSuccess: live.lastSuccess, StatusFailures: live.statusFailures,
		Successes: live.successes, Connected: live.connected, RTT: live.rtt, Skew: live.skew, HasSkew: live.hasSkew,
		AckSeq: live.ackSeq, PortReports: len(live.excludedNew) + len(live.autoMoves), LastError: live.lastError,
		Alerts: slices.Clone(live.alerts), RestartRequired: live.restartRequired,
	}
	if live.status != nil {
		status := *live.status
		snapshot.Status = &status
	}
	return snapshot
}

// clusterPoller 为一台节点的轮询协程的状态（只在那个协程里用）
type clusterPoller struct {
	fleet *clusterFleet
	node  *fleetNode
	conn  clusterNodeConn
	// gen 为当前连接的代号（fleetNode.connGen 分配，同一台节点的连接永不同号；连接事件按它过滤）
	gen     uint64
	backoff time.Duration
}

// poll 为一台节点的连接与状态查询协程（见本文件开头），ctx 结束时关闭连接退出
func (f *clusterFleet) poll(ctx context.Context, node *fleetNode) {
	p := &clusterPoller{fleet: f, node: node, backoff: time.Second}
	defer p.dropConn()
	node.live.mu.Lock()
	node.live.lastSuccess = f.now()
	node.live.status, node.live.statusFailures, node.live.successes = nil, 0, 0
	node.live.protoRefused, node.live.refusedProto, node.live.refusal = false, "", ""
	node.live.mu.Unlock()
	p.evaluate()

	var ticker *time.Ticker
	var tick <-chan time.Time
	var retry *time.Timer
	var retryC <-chan time.Time
	stopTicker := func() {
		if ticker != nil {
			ticker.Stop()
			ticker, tick = nil, nil
		}
	}
	stopRetry := func() {
		if retry != nil {
			retry.Stop()
			retry, retryC = nil, nil
		}
	}
	defer stopTicker()
	defer stopRetry()
	dialNow := true
	for {
		if dialNow && p.conn == nil && !p.blocked() && ctx.Err() == nil {
			dialNow = false
			if p.dial(ctx) {
				p.pollOnce(ctx)
				ticker = time.NewTicker(f.interval())
				tick = ticker.C
			} else if ctx.Err() == nil && !p.blocked() {
				retry = time.NewTimer(p.backoff)
				retryC = retry.C
				p.backoff = min(2*p.backoff, clusterDialBackoffMax)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
			p.pollOnce(ctx)
		case <-retryC:
			retry, retryC = nil, nil
			dialNow = true
		case <-node.kick:
			if p.handleEvents() {
				stopTicker()
			}
			p.evaluate()
			// 改了 CLUSTER_BROWSER_NICE 时（settingsChanged 叫醒）立即下发，不等下一次状态
			p.maybeDeliverNice(ctx)
		case <-node.reauth:
			stopRetry()
			stopTicker()
			p.dropConn()
			p.backoff = time.Second
			node.live.mu.Lock()
			node.live.hostKeyChanged, node.live.keyRefused, node.live.repinned = false, false, ""
			node.live.lastSuccess = f.now()
			node.live.status, node.live.statusFailures, node.live.successes = nil, 0, 0
			node.live.protoRefused, node.live.refusedProto, node.live.refusal = false, "", ""
			node.live.mu.Unlock()
			p.evaluate()
			dialNow = true
		}
	}
}

// blocked 判断在等重新确认指纹或重新授权（主机密钥变了、主控密钥被拒绝：不再连接）
func (p *clusterPoller) blocked() bool {
	p.node.live.mu.Lock()
	defer p.node.live.mu.Unlock()
	return p.node.live.hostKeyChanged || p.node.live.keyRefused
}

// dropConn 关闭当前连接（没有时什么也不做）
func (p *clusterPoller) dropConn() {
	if p.conn == nil {
		return
	}
	if fleetConn, ok := p.conn.(clusterFleetConn); ok {
		p.node.conn.CompareAndSwap(fleetConn.conn, nil)
	}
	p.node.transport.Store(nil)
	_ = p.conn.Close()
	p.conn = nil
	p.node.live.mu.Lock()
	p.node.live.connected, p.node.live.keepaliveSuspect = false, false
	p.node.live.mu.Unlock()
}

// dial 连接节点：成功时记下连接、算一次状态，返回真；主机密钥变了、主控密钥被拒绝时记下（等重新授权），其余失败算一次状态查询失败
func (p *clusterPoller) dial(ctx context.Context) bool {
	record, ok := p.fleet.controller.nodeRecord(p.node.id)
	if !ok {
		return false
	}
	gen := p.node.connGen.Add(1)
	events := func(event fleet.ConnEvent) { p.node.connEvent(gen, event.Kind) }
	conn, err := p.fleet.dialNode(ctx, record, events)
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		live := &p.node.live
		live.mu.Lock()
		switch {
		case errors.Is(err, fleet.ErrHostKeyChanged):
			live.hostKeyChanged, live.repinned = true, ""
		case errors.Is(err, fleet.ErrKeyRefused):
			live.keyRefused = true
		default:
			p.countFailureLocked()
		}
		live.lastError = clusterErrorText(err, p.fleet.dir)
		live.mu.Unlock()
		p.evaluate()
		return false
	}
	p.gen, p.conn, p.backoff = gen, conn, time.Second
	if fleetConn, ok := conn.(clusterFleetConn); ok {
		p.node.conn.Store(fleetConn.conn)
	}
	p.node.transport.Store(&clusterTransport{conn: conn})
	p.node.live.mu.Lock()
	p.node.live.connected, p.node.live.keepaliveSuspect = true, false
	// 连上（主控启动、重新开启主控模式、断开之后重连）之后同步一次设置：连不上期间保存的设置没有同步到这台（D48）
	p.node.live.markSyncDueLocked(clusterSyncReasonReconnect)
	p.node.live.mu.Unlock()
	p.evaluate()
	return true
}

// dialNode 建到节点的连接（aistudio 用户、主控密钥、严格的 known_hosts 与登记的主机密钥算法，D19、D20）；events 收连接事件
func (f *clusterFleet) dialNode(ctx context.Context, record cluster.NodeRecord, events func(fleet.ConnEvent)) (clusterNodeConn, error) {
	hostKeys, err := f.knownHosts.Callback()
	if err != nil {
		return nil, err
	}
	opts := fleet.ConnOptions{
		Addr: net.JoinHostPort(record.Host, strconv.Itoa(record.SSHPort)), User: fleet.DefaultNodeUser, HostKeys: hostKeys,
		HostKeyAlgorithms: fleet.HostKeyAlgorithmsFor(record.KeyType), NodePort: record.NodePort, Dialer: f.dialer, Events: events,
	}
	if key := f.controllerKey(); key != nil {
		opts.Signer = key.Signer
	}
	if f.connect != nil {
		return f.connect(ctx, opts)
	}
	if opts.Signer == nil {
		return nil, errClusterKeyMissing
	}
	dialCtx, cancel := context.WithTimeout(ctx, clusterDialTimeout)
	defer cancel()
	conn, err := fleet.Dial(dialCtx, opts)
	if err != nil {
		return nil, err
	}
	return clusterFleetConn{conn: conn}, nil
}

// connEvent 记下一个连接事件并叫醒轮询协程（在连接自己的 goroutine 里调用：不阻塞）
func (node *fleetNode) connEvent(gen uint64, kind fleet.ConnEventKind) {
	node.eventMu.Lock()
	node.events = append(node.events, clusterConnEvent{gen: gen, kind: kind})
	node.eventMu.Unlock()
	node.wake()
}

// handleEvents 按顺序处理当前连接的事件：保活疑似失联与恢复、控制连接断开与重连记进派生状态的输入；主机密钥变了、主控密钥被拒绝时
// 关闭连接、等重新授权。返回连接是否已经关掉
func (p *clusterPoller) handleEvents() (dropped bool) {
	p.node.eventMu.Lock()
	events := p.node.events
	p.node.events = nil
	p.node.eventMu.Unlock()
	live := &p.node.live
	for _, event := range events {
		if event.gen != p.gen || p.conn == nil {
			continue
		}
		live.mu.Lock()
		switch event.kind {
		case fleet.ConnSuspect:
			live.keepaliveSuspect, live.successes = true, 0
		case fleet.ConnRecovered:
			live.keepaliveSuspect = false
		case fleet.ConnControlClosed:
			// NodeConn 在控制连接断开时清掉自己的保活疑似失联（linkDied），重连之后的新控制连接不会再报 recovered：这里同样清掉，之后
			// 按“控制连接断开”算（进入疑似失联时写过的 L36 原因不变）
			live.connected, live.keepaliveSuspect, live.successes = false, false, 0
		case fleet.ConnReconnected:
			live.connected, live.keepaliveSuspect = true, false
			live.markSyncDueLocked(clusterSyncReasonReconnect)
		case fleet.ConnHostKeyChanged:
			live.hostKeyChanged, live.repinned = true, ""
		case fleet.ConnKeyRefused:
			live.keyRefused = true
		}
		stop := live.hostKeyChanged || live.keyRefused
		live.mu.Unlock()
		if stop {
			p.dropConn()
			dropped = true
		}
	}
	return dropped
}

// countFailureLocked 记一次状态查询失败（调用方持有 live.mu）：重启操作在跑时不计（D61），连续成功清零
func (p *clusterPoller) countFailureLocked() {
	live := &p.node.live
	live.successes = 0
	if p.node.opState.Load().restartingAt(p.fleet.now()) {
		return
	}
	live.statusFailures++
}

// pollOnce 查询一次节点状态（见本文件开头），之后算派生状态
func (p *clusterPoller) pollOnce(ctx context.Context) {
	if p.conn == nil {
		return
	}
	status, sent, received, err := p.fetchStatus(ctx)
	if ctx.Err() != nil {
		return
	}
	live := &p.node.live
	var refused *clusterProtoRefusedError
	recorded := false
	switch {
	case errors.As(err, &refused):
		p.recordProtoRefused(refused.version, received)
	case err != nil:
		live.mu.Lock()
		p.countFailureLocked()
		live.lastError = err.Error()
		if errors.Is(err, errClusterControllerRefused) {
			live.refusal = clusterControllerRefusedText
		}
		live.mu.Unlock()
	case status.NodeID != p.node.id:
		// 节点端口上回答的不是这台节点（别的进程占了端口，或记录与节点对不上）：这次状态不用，算一次失败，不同步设置、不下发 nice
		// （不然管理令牌、代理凭据与 nice 会发给它）
		live.mu.Lock()
		p.countFailureLocked()
		live.idMismatch = true
		live.lastError = clusterNodeIDMismatchText
		live.mu.Unlock()
	default:
		p.recordStatus(status, sent, received)
		recorded = true
	}
	p.evaluate()
	if recorded {
		// 有了新的状态（node_id 相符）：回显的 nice 与期望不同时下发（D10），节点进程重启或重新连上之后同步设置（D48，cluster_sync.go）
		p.maybeDeliverNice(ctx)
		p.maybeRequestSync()
	}
}

// clusterNodeIDMismatchText 为状态里的 node_id 与登记的不同时的说明（最近的错误、装机 connect 一步的失败与设置同步失败的原因）
const clusterNodeIDMismatchText = "节点报的节点 ID 与登记的不同"

// clusterProtoRefusedError 为节点对状态查询回了 409 proto_mismatch（协议主版本不同，clusterCheckPeer）：version 为从说明里取出、
// 校验过的节点的协议版本（取不到或不合规时为空）
type clusterProtoRefusedError struct {
	version string
}

// clusterProtoRefusedText 为节点回了 409 proto_mismatch 时的说明（最近的错误）
const clusterProtoRefusedText = "节点的协议主版本不同，拒绝了状态查询"

func (e *clusterProtoRefusedError) Error() string { return clusterProtoRefusedText }

// clusterControllerRefusedText 为节点对状态查询回了 409 controller_mismatch 时的说明（最近的错误与设置同步的原因）：节点身份里登记的
// 主控 ID 与本机不同（clusterCheckPeer）
const clusterControllerRefusedText = "节点登记的主控 ID 与本机不同，拒绝了状态查询"

// errClusterControllerRefused 为节点对状态查询回了 409 controller_mismatch：与别的失败一样算一次失败（不给状态），只是说明写明原因
var errClusterControllerRefused = errors.New(clusterControllerRefusedText)

// clusterProtoRefusal 判断 409 的回答是不是节点的 proto_mismatch（{"error":{"code","message"}}，C2 节点的 clusterProtoMismatchError）：
// 是时返回节点的协议版本——说明“集群：协议主版本不同（本机 <版本>）”里的版本，按 D53 的写法校验，不合规、取不到或竟与主控兼容时为空
// （之后按“未知”写）。说明本身不进日志
func clusterProtoRefusal(data []byte) (string, bool) {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil || body.Error.Code != "proto_mismatch" {
		return "", false
	}
	_, after, found := strings.Cut(body.Error.Message, "本机 ")
	version, _, closed := strings.Cut(after, "）")
	if !found || !closed {
		return "", true
	}
	checked := cluster.NodeStatus{ClusterProto: version, State: cluster.NodeStateInert}
	cluster.ValidateNodeStatusStrings(&checked)
	if cluster.ProtoCompatible(checked.ClusterProto) {
		return "", true
	}
	return checked.ClusterProto, true
}

// recordProtoRefused 记下节点回了 409 proto_mismatch：联系上了（连续失败清零、算一次成功、失联的计时重新起算），协议不兼容；先前的
// 状态作废（节点已经换了协议主版本，不再按它的内容告警），往返与时钟偏差这次测不到
func (p *clusterPoller) recordProtoRefused(version string, received time.Time) {
	live := &p.node.live
	live.mu.Lock()
	defer live.mu.Unlock()
	live.protoRefused, live.refusedProto, live.refusal = true, version, clusterProtoRefusedText
	live.status, live.badFields, live.hasSkew = nil, nil, false
	live.lastSuccess = received
	live.statusFailures = 0
	live.successes++
	live.lastError = clusterProtoRefusedText
}

// fetchStatus 发一次状态查询：POST status（主控 ID、协议版本、ack_seq），带节点令牌，5 秒超时，回答至多 1 MiB。返回解析好的状态与
// 发出、收到的时刻；错误为中文一句（不带地址与令牌）
func (p *clusterPoller) fetchStatus(ctx context.Context) (*cluster.NodeStatus, time.Time, time.Time, error) {
	record, ok := p.fleet.controller.nodeRecord(p.node.id)
	if !ok {
		return nil, time.Time{}, time.Time{}, errors.New("节点记录不在了")
	}
	secrets := p.node.secrets.Load()
	if secrets == nil || secrets.NodeToken() == "" {
		return nil, time.Time{}, time.Time{}, errors.New("节点令牌缺失")
	}
	p.node.live.mu.Lock()
	ack := p.node.live.ackSeq
	p.node.live.mu.Unlock()
	body, err := json.Marshal(cluster.StatusRequest{
		ControllerID: p.fleet.controller.controllerID(), ClusterProto: cluster.ProtoVersion(), AckSeq: ack,
	})
	if err != nil {
		return nil, time.Time{}, time.Time{}, errors.New("编码状态查询失败")
	}
	requestCtx, cancel := context.WithTimeout(ctx, clusterStatusTimeout)
	defer cancel()
	target := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(record.NodePort)) + clusterStatusPath
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, time.Time{}, time.Time{}, errors.New("状态查询的请求不对")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set(api.ClusterTokenHeader, secrets.NodeToken())
	sent := p.fleet.now()
	response, err := p.conn.RoundTrip(request)
	if err != nil {
		if requestCtx.Err() != nil && ctx.Err() == nil {
			return nil, time.Time{}, time.Time{}, errors.New("状态查询超时")
		}
		return nil, time.Time{}, time.Time{}, errors.New("状态查询失败：连接节点出错")
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, clusterStatusBodyLimit+1))
	received := p.fleet.now()
	switch {
	case err != nil:
		return nil, time.Time{}, time.Time{}, errors.New("状态查询失败：读回答出错")
	case len(data) > clusterStatusBodyLimit:
		return nil, time.Time{}, time.Time{}, errors.New("节点状态的回答过长")
	case response.StatusCode == http.StatusConflict:
		if version, ok := clusterProtoRefusal(data); ok {
			return nil, sent, received, &clusterProtoRefusedError{version: version}
		}
		if nodeErrorCode(data) == "controller_mismatch" {
			return nil, time.Time{}, time.Time{}, errClusterControllerRefused
		}
		return nil, time.Time{}, time.Time{}, fmt.Errorf("状态查询失败：节点回答 HTTP %d", response.StatusCode)
	case response.StatusCode != http.StatusOK:
		return nil, time.Time{}, time.Time{}, fmt.Errorf("状态查询失败：节点回答 HTTP %d", response.StatusCode)
	}
	var status cluster.NodeStatus
	if err := json.Unmarshal(data, &status); err != nil {
		return nil, time.Time{}, time.Time{}, errors.New("节点状态的格式不对")
	}
	return &status, sent, received, nil
}

// recordStatus 记下一次成功的状态：先校验字符串（D53），再按启动时刻判断节点进程重启了没有（重启操作在等的就此结束，记下的端口变化
// 序号作废），记下端口变化并更新 ack_seq，算往返与时钟偏差
func (p *clusterPoller) recordStatus(status *cluster.NodeStatus, sent, received time.Time) {
	bad := cluster.ValidateNodeStatusStrings(status)
	boot := cluster.BootInstant(status)
	rtt := received.Sub(sent)
	skew := status.Time.Sub(sent.Add(rtt / 2))
	live := &p.node.live
	live.mu.Lock()
	defer live.mu.Unlock()
	if op := p.node.opState.Load(); op != nil && op.name == clusterOpRestart && op.state == clusterOpRunning &&
		restartObserved(op, boot, skew) {
		p.node.finishRestart(op)
	}
	if cluster.Restarted(live.boot, boot) {
		// 节点进程重启了：记下的端口变化序号作废；之前同步说的“要重启”已经做到；再同步一次设置（D48）
		live.ackSeq = 0
		live.restartRequired = false
		live.markSyncDueLocked(clusterSyncReasonBoot)
	}
	live.niceSent = false
	live.boot = boot
	if p.recordPortReportsLocked(status.Ports) {
		bad = append(bad, "ports.auto_moves.account")
	}
	live.rtt, live.skew, live.hasSkew = rtt, skew, true
	live.badFields = bad
	live.status, live.statusAt, live.lastSuccess = status, received, received
	live.protoRefused, live.refusedProto, live.refusal = false, "", ""
	live.idMismatch = false
	live.statusFailures = 0
	live.successes++
	live.lastError = ""
}

// restartObserved 判断这次状态说明节点进程在重启操作开始之后重启过（D61）：开始时有节点的启动时刻的，按启动时刻前移超过 2 秒
// （cluster.Restarted）；开始时还没有（主控启动或重新连接以来节点没有成功回答过状态）的，这次的启动时刻按这次测到的时钟偏差换成
// 主控的时钟，晚于操作开始前 2 秒就算重启过（之前就在跑的节点进程的启动时刻早于这个）
func restartObserved(op *clusterNodeOp, boot time.Time, skew time.Duration) bool {
	if !op.bootBefore.IsZero() {
		return cluster.Restarted(op.bootBefore, boot)
	}
	return !boot.IsZero() && boot.Add(-skew).After(op.started.Add(-cluster.RestartShift))
}

// recordPortReportsLocked 记下状态里的端口变化（D14，C4 处理，C3 只显示条数；调用方持有 live.mu）：只收序号大于 ack_seq、不大于
// report_seq、在各自的列表里严格升序的条目（同一个序号只记一次，没有 report_seq 时一条也不收）；换端口的账户 ID 不合规
// （cluster.ValidAccountID：超过 200 字节、控制字符等）的条目丢掉，状态里有这种条目时返回真（告警 node_bad_status）。两个列表各
// 至多留 1024 条、每条大小有界：节点不能借端口变化绕过每次 1 MiB 的上限、在主控内存里越攒越多。ack_seq 只增不减（节点进程重启时
// 由调用方清零）
func (p *clusterPoller) recordPortReportsLocked(ports cluster.NodePorts) (badAccount bool) {
	live := &p.node.live
	accept := func(seq uint64, last *uint64) bool {
		if seq <= *last || seq > ports.ReportSeq {
			return false
		}
		*last = seq
		return true
	}
	last := live.ackSeq
	for _, entry := range ports.ExcludedNew {
		if accept(entry.Seq, &last) {
			live.excludedNew = append(live.excludedNew, entry)
		}
	}
	last = live.ackSeq
	for _, entry := range ports.AutoMoves {
		if cluster.ValidAccountID(entry.Account) != nil {
			badAccount = true
			continue
		}
		if accept(entry.Seq, &last) {
			live.autoMoves = append(live.autoMoves, entry)
		}
	}
	if over := len(live.excludedNew) - clusterPortReportKeep; over > 0 {
		live.excludedNew = slices.Delete(live.excludedNew, 0, over)
	}
	if over := len(live.autoMoves) - clusterPortReportKeep; over > 0 {
		live.autoMoves = slices.Delete(live.autoMoves, 0, over)
	}
	live.ackSeq = max(live.ackSeq, ports.ReportSeq)
	return badAccount
}

// finishRestart 状态查询看到节点进程重启了：把在跑的重启操作记为节点已重启（操作本身由 runRestart 收尾：L47、审计与事件），关闭它的
// restarted
func (node *fleetNode) finishRestart(op *clusterNodeOp) {
	done := *op
	done.state = clusterOpDone
	if node.opState.CompareAndSwap(op, &done) {
		close(op.restarted)
	}
}

// evaluate 按记录与状态查询的结果算派生状态与告警：进入疑似失联（L36，重启中不写）、失联（L37）、从这两种恢复（L38）、主机密钥变了
// （L39）、协议不兼容（L40）、惰性（L52）、主控密钥被拒绝（L55）时写日志，时钟偏差越过 2 秒（L41）与版本变得不同（L42）时写日志；
// 派生状态或告警变了时发 cluster 事件
func (p *clusterPoller) evaluate() {
	f, node := p.fleet, p.node
	record, ok := f.controller.nodeRecord(node.id)
	if !ok {
		return
	}
	now := f.now()
	restarting := node.opState.Load().restartingAt(now)
	// 归属表里有没有归这台节点的账户只在它报“惰性、等认领”时有用（就绪与等待认领的区别），别的时候不读
	node.live.mu.Lock()
	unclaimed := node.live.status != nil && node.live.status.State == cluster.NodeStateInert &&
		node.live.status.InertReason == cluster.InertUnclaimed
	node.live.mu.Unlock()
	holds := unclaimed && f.controller.nodeHoldsAccounts(node.id)
	settings := f.currentSettings()
	ownSHA := ""
	if record.BinarySHA256 != "" {
		ownSHA = f.ownSHA256()
	}

	live := &node.live
	live.mu.Lock()
	defer live.mu.Unlock()
	if live.restarting && !restarting && live.lastSuccess.Before(now) {
		// 重启操作结束（或超过 10 分钟）：失联的计时从此刻重新起算
		live.lastSuccess = now
	}
	live.restarting = restarting
	if _, lost := live.unansweredLocked(now); lost && live.viewLost != nil {
		// 失联：查看节点进行中的转发等不到回答了（见 nodeViewTarget）
		close(live.viewLost)
		live.viewLost = nil
	}
	keepalive := 0
	if live.keepaliveSuspect {
		keepalive = cluster.SuspectFailures
	}
	previous := live.state
	status := live.status
	if live.protoRefused {
		// 节点回了 409 proto_mismatch、没有给状态：按它报的协议版本（取不到时为空，同样不兼容）算协议不兼容
		status = &cluster.NodeStatus{ClusterProto: live.refusedProto}
	}
	state := cluster.DeriveNodeState(cluster.NodeStateInput{
		Previous: previous, Record: record.State, Connected: live.connected, HostKeyChanged: live.hostKeyChanged,
		KeyRefused: live.keyRefused, Restarting: restarting, KeepaliveFailures: keepalive, StatusFailures: live.statusFailures,
		Successes: live.successes, LastSuccess: live.lastSuccess, Now: now, Status: status, HoldsAccounts: holds,
	})
	live.state = state
	name := record.Name
	var lines []string
	if state != previous {
		lines = append(lines, p.transitionLines(previous, state, name, now)...)
	}
	lines = append(lines, p.statusLines(record, name)...)
	alerts := p.alerts(record, settings, ownSHA)
	changed := state != previous || !slices.Equal(alertCodes(alerts), alertCodes(live.alerts))
	live.alerts = alerts
	for _, line := range lines {
		// 只有恢复连接（L38）为 INFO，其余都是 WARN
		level := "WARN"
		if line == clusterLogNodeRecovered(name) {
			level = "INFO"
		}
		f.controller.logLine(level, line)
	}
	if changed {
		f.publishNodeEvent(node.id, "state")
	}
}

// transitionLines 返回派生状态从 previous 变成 state 时要写的日志（调用方持有 live.mu）
func (p *clusterPoller) transitionLines(previous, state, name string, now time.Time) []string {
	live := &p.node.live
	var lines []string
	switch state {
	case cluster.NodeStateSuspect:
		if previous != cluster.NodeStateLost {
			reason := clusterSuspectClosed
			switch {
			case live.keepaliveSuspect:
				reason = clusterSuspectKeepalive
			case live.statusFailures >= cluster.SuspectFailures:
				reason = clusterSuspectStatus
			}
			lines = append(lines, clusterLogNodeSuspect(name, reason))
		}
	case cluster.NodeStateLost:
		lines = append(lines, clusterLogNodeLost(name, int(now.Sub(live.lastSuccess)/time.Second)))
	case cluster.NodeStateHostKeyChanged:
		lines = append(lines, clusterLogNodeHostKeyChanged(name))
	case cluster.NodeStateKeyRefused:
		lines = append(lines, clusterLogNodeKeyRefused(name))
	}
	if previous == cluster.NodeStateSuspect || previous == cluster.NodeStateLost {
		switch state {
		case cluster.NodeStateReady, cluster.NodeStateWaitingClaim, cluster.NodeStateRunning, cluster.NodeStateInert:
			lines = append(lines, clusterLogNodeRecovered(name))
		}
	}
	return lines
}

// statusLines 返回按最近的状态“每次进入写一次”的日志（调用方持有 live.mu）：协议不兼容（L40，按节点的版本）、惰性（L52，按原因；经过
// 疑似失联、失联恢复为同一个原因时不再写）、时钟偏差越过 2 秒（L41；带迟滞，同时算好告警用的两档）、运行的程序与下发的不同（L42）
func (p *clusterPoller) statusLines(record cluster.NodeRecord, name string) []string {
	live := &p.node.live
	var lines []string
	switch live.state {
	case cluster.NodeStateIncompatible:
		version := p.peerProtoLocked()
		if live.incompatibleLogged != version {
			live.incompatibleLogged = version
			lines = append(lines, clusterLogNodeIncompatible(name, version, cluster.ProtoVersion()))
		}
		live.inertLogged = ""
	case cluster.NodeStateInert:
		reason := clusterInertReasonText(live.status)
		if live.inertLogged != reason {
			live.inertLogged = reason
			lines = append(lines, clusterLogNodeInert(name, reason))
		}
		live.incompatibleLogged = ""
	case cluster.NodeStateReady, cluster.NodeStateWaitingClaim, cluster.NodeStateRunning:
		live.inertLogged, live.incompatibleLogged = "", ""
	}
	if live.hasSkew {
		skew := absDuration(live.skew)
		high := skewOver(live.skewHigh, skew, clusterSkewWarn)
		if high && !live.skewHigh {
			lines = append(lines, clusterLogNodeClockSkew(name, skewSeconds(live.skew)))
		}
		live.skewHigh = high
		live.skewNoAssign = skewOver(live.skewNoAssign, skew, clusterSkewNoAssign)
	}
	mismatch := live.status != nil && record.BinarySHA256 != "" && live.status.Version.SHA256 != "" &&
		live.status.Version.SHA256 != record.BinarySHA256
	if mismatch && !live.versionMismatch {
		lines = append(lines, clusterLogNodeVersionMismatch(name, shortSHA(live.status.Version.SHA256), shortSHA(record.BinarySHA256)))
	}
	live.versionMismatch = mismatch
	return lines
}

// peerProtoLocked 返回节点的协议版本（日志与告警用；调用方持有 live.mu）：最近的状态里的，或 409 proto_mismatch 的说明里的；没有或
// 不合规时为“未知”
func (p *clusterPoller) peerProtoLocked() string {
	live := &p.node.live
	version := ""
	switch {
	case live.protoRefused:
		version = live.refusedProto
	case live.status != nil:
		version = live.status.ClusterProto
	}
	if version == "" {
		return clusterUnknownValue
	}
	return version
}

// alerts 返回节点的告警（调用方持有 live.mu；按代码排序）
func (p *clusterPoller) alerts(record cluster.NodeRecord, settings clusterFleetSettings, ownSHA string) []clusterNodeAlert {
	live := &p.node.live
	var alerts []clusterNodeAlert
	add := func(code, message string) { alerts = append(alerts, clusterNodeAlert{Code: code, Message: message}) }
	if live.hostKeyChanged {
		add(clusterAlertHostKeyChanged, "节点的主机密钥与登记的不同，已拒绝连接：要在服务器页重新确认指纹")
	}
	if live.keyRefused {
		add(clusterAlertKeyRefused, "节点拒绝了主控密钥：主控的 IP 变了或密钥被删，请在服务器页重新授权")
	}
	if !record.FingerprintVerified {
		add(clusterAlertFingerprintUnverify, "添加时没有核对主机密钥的指纹")
	}
	if record.BinarySHA256 != "" && ownSHA != "" && ownSHA != record.BinarySHA256 {
		add(clusterAlertControllerNewer, "主控程序已更新，节点还是装机时的版本")
	}
	var host *cluster.HostStats
	if status := live.status; status != nil {
		host = status.Host
		if record.State == cluster.NodeRecordProvisionFailed {
			add(clusterAlertProvisionIncomplete, "装机未完成")
		}
		if len(live.badFields) > 0 && !live.idMismatch {
			add(clusterAlertNodeBadStatus, "节点状态里有不合规的字段，已忽略："+strings.Join(live.badFields, "、"))
		}
		if status.State != cluster.NodeStateClaimed && (status.State != cluster.NodeStateInert || status.InertReason != cluster.InertUnclaimed) {
			add(clusterAlertNodeInert, "节点处于惰性，不能接管账户："+clusterInertReasonText(status))
		}
		if status.ListenLoopback != nil && !*status.ListenLoopback {
			add(clusterAlertListenNotLoopback, "节点的管理监听不在回环地址，应只监听 127.0.0.1")
		}
		if status.Host == nil {
			add(clusterAlertNodeTooOld, "节点程序太旧：状态里没有机器指标")
		}
		if live.versionMismatch {
			add(clusterAlertVersionMismatch, "节点运行的程序与下发的不同（节点 "+shortSHA(status.Version.SHA256)+"，下发 "+
				shortSHA(record.BinarySHA256)+"）")
		}
	}
	if live.idMismatch {
		add(clusterAlertNodeBadStatus, clusterNodeIDMismatchText+"：这次的状态没有用，不同步设置、不下发浏览器优先级")
	}
	if live.protoRefused || (live.status != nil && !cluster.ProtoCompatible(live.status.ClusterProto)) {
		add(clusterAlertProtoMismatch, "节点的协议主版本不同，不再对接（节点 "+p.peerProtoLocked()+"，主控 "+cluster.ProtoVersion()+"）")
	}
	if live.hasSkew {
		// 两档按 statusLines 算好的（带迟滞）：越过 30 秒必定也越过了 2 秒
		seconds := strconv.Itoa(skewSeconds(live.skew))
		if live.skewHigh {
			add(clusterAlertClockSkew, "节点时钟偏差 "+seconds+" 秒")
		}
		if live.skewNoAssign {
			add(clusterAlertClockSkewNoAssign, "节点时钟偏差 "+seconds+" 秒，超过 30 秒：不分配账户")
		}
	}
	if record.CapacityOverride > 0 || record.CPUs > 0 || (host != nil && host.CPUs > 0) {
		if capacity, tooSmall := nodeCapacity(record, host, settings.capacity); tooSmall {
			add(clusterAlertCapacityTooSmall, "节点容量 "+strconv.Itoa(capacity)+" 太小：各号池的 Worker 上限只能各为 1")
		}
	}
	slices.SortStableFunc(alerts, func(a, b clusterNodeAlert) int { return strings.Compare(a.Code, b.Code) })
	return alerts
}

// clusterInertReasonText 返回状态里惰性原因的中文（节点报了不认识的原因或状态不合规时为“未知”）
func clusterInertReasonText(status *cluster.NodeStatus) string {
	if status == nil || status.State != cluster.NodeStateInert {
		return clusterUnknownValue
	}
	if label, ok := clusterInertLabels[status.InertReason]; ok {
		return label
	}
	return clusterUnknownValue
}

// alertCodes 返回告警的代码（比较告警有没有变）
func alertCodes(alerts []clusterNodeAlert) []string {
	codes := make([]string, len(alerts))
	for index, alert := range alerts {
		codes[index] = alert.Code
	}
	return codes
}

// skewOver 判断时钟偏差（绝对值）在不在 limit 这一档之上：之前不在（was 为假）时要超过 limit，之前在时降到 limit − clusterSkewHysteresis
// 及以内才算回来
func skewOver(was bool, skew, limit time.Duration) bool {
	if was {
		return skew > limit-clusterSkewHysteresis
	}
	return skew > limit
}

// skewSeconds 返回日志与告警里时钟偏差的整秒数：绝对值向上取整、保留符号（节点快为正），超过 2 秒的偏差不会写成“2 秒”
func skewSeconds(skew time.Duration) int {
	seconds := int((absDuration(skew) + time.Second - 1) / time.Second)
	if skew < 0 {
		return -seconds
	}
	return seconds
}

// absDuration 返回时长的绝对值
func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// shortSHA 返回 sha256 的前 12 位（日志与告警只写这么多）
func shortSHA(sum string) string {
	if len(sum) > clusterShortSHA {
		return sum[:clusterShortSHA]
	}
	return sum
}

// ownSHA256 返回主控自己的程序的 sha256（进程里只算一次；读不出来时为空）
func (f *clusterFleet) ownSHA256() string {
	return nodeVersion().SHA256
}

// clusterEventData 为 cluster 管理事件的 data（D40）：页面收到后重新读节点列表
type clusterEventData struct {
	NodeID string `json:"node_id"`
	Kind   string `json:"kind"`
}

// publishNodeEvent 发一条 cluster 事件（kind 为 state、provision、op 或 removed）；没有接上事件流时不发
func (f *clusterFleet) publishNodeEvent(id, kind string) {
	if publish := f.controller.publish; publish != nil {
		publish(api.AdminEvent{Type: "cluster", Data: clusterEventData{NodeID: id, Kind: kind}})
	}
}

// nodeHoldsAccounts 判断归属表里有没有属于这个节点的账户记录（等待认领与就绪的区别；C3 不会产生这种记录）
func (controller *clusterControllerRuntime) nodeHoldsAccounts(id string) bool {
	if controller.tables == nil {
		return false
	}
	for _, record := range controller.tables.Accounts() {
		if record.Owner == id {
			return true
		}
	}
	return false
}
