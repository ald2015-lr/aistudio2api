package fleet

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// 连接的默认参数（ConnOptions 里为零的字段取这些值）
const (
	// DefaultPoolMin、DefaultPoolMax 为 API 连接池的最少与最多连接数
	DefaultPoolMin = 2
	DefaultPoolMax = 8
	// DefaultPerConnChannels 为一条池连接上的通道数达到多少才另开一条
	DefaultPerConnChannels = 400
	// DefaultKeepaliveInterval 为保活的间隔（等回应的上限同为这么久）
	DefaultKeepaliveInterval = 10 * time.Second
	// DefaultSuspectAfter 为控制连接的保活连续失败多少次算疑似失联
	DefaultSuspectAfter = 3
	// DefaultIdleClose 为保活失败之后，连接多久没有字节流动才关闭重连（控制连接两个方向都算，池连接只算节点发来的）
	DefaultIdleClose = 60 * time.Second
	// DefaultCaptureLimit 为 ExecCapture 收下的标准输出上限（要解析的输出，D53）
	DefaultCaptureLimit = 64 << 10
)

const (
	// keepaliveRequest 为保活用的全局请求（OpenSSH 回 REQUEST_FAILURE，同样算活着）
	keepaliveRequest = "keepalive@openssh.com"
	// dialTimeout 为每一次连接与握手（重连、连接池另开一条）、每一次等别人另开与每一次开转发通道的期限（各算各的）：
	// http.Transport 交给拨号的 ctx 不随请求取消、也没有期限（net/http 让拨号脱离请求），节点接了 TCP 却不说话或网络断了时靠它结束
	dialTimeout = 15 * time.Second
	// redialBackoffMax 为重连退避的上限（1、2、4 … 30 秒）
	redialBackoffMax = 30 * time.Second
)

// ErrKeyRefused 为节点拒绝了主控密钥（公钥认证不通过：主控的 IP 不在 from= 里、密钥行被删等；恢复要重新授权，D52、D63）
var ErrKeyRefused = errors.New("节点拒绝了主控密钥")

// ErrOutputTooLong 为节点返回的、要解析的内容超过上限（D53；装机错误类别 dispatcher）
var ErrOutputTooLong = errors.New("节点返回的内容过长")

// ErrConnClosed 为到节点的连接已经关闭（Close 之后）
var ErrConnClosed = errors.New("到节点的连接已关闭")

// errNotConnected 为控制连接或连接池现在没有可用的连接（正在重连）
var errNotConnected = errors.New("到节点的连接还没有建好")

// ErrorCategory 返回 SSH 这一层的错误对应的装机错误类别（§0.8）：主机密钥变了为 host_key_changed、没有登记为 host_key_unknown、
// 主控密钥被拒绝为 key_refused、节点返回的内容过长与分发器的输出不合格式（ErrDispatcherOutput）为 dispatcher、root 会话的密码
// 不对、服务器不接受密码登录与 sudo 不通过（ErrAuthFailed、ErrPasswordLoginRefused、ErrSudoRefused）为 auth_failed、预检脚本的
// 输出不合格式（ErrPreflightOutput）为 preflight；其余返回空串（由调用方按所在的步骤归类）
func ErrorCategory(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrHostKeyChanged):
		return "host_key_changed"
	case errors.Is(err, ErrHostKeyUnknown):
		return "host_key_unknown"
	case errors.Is(err, ErrKeyRefused):
		return "key_refused"
	case errors.Is(err, ErrOutputTooLong), errors.Is(err, ErrDispatcherOutput):
		return "dispatcher"
	case errors.Is(err, ErrAuthFailed), errors.Is(err, ErrPasswordLoginRefused), errors.Is(err, ErrSudoRefused):
		return "auth_failed"
	case errors.Is(err, ErrPreflightOutput):
		return "preflight"
	}
	return ""
}

// ConnEventKind 为连接事件的种类
type ConnEventKind string

// 连接事件（ConnOptions.Events）
const (
	// ConnSuspect 为控制连接的保活连续失败 SuspectAfter 次（每次进入疑似失联报一次）
	ConnSuspect ConnEventKind = "suspect"
	// ConnRecovered 为疑似失联之后控制连接的保活又有了回应
	ConnRecovered ConnEventKind = "recovered"
	// ConnControlClosed 为控制连接断开（之后自动重连）
	ConnControlClosed ConnEventKind = "control_closed"
	// ConnReconnected 为控制连接重连成功
	ConnReconnected ConnEventKind = "reconnected"
	// ConnHostKeyChanged 为重连或连接池另开连接时节点的主机密钥与登记的不同：不再重连、不再另开（只报一次），恢复要重新确认
	// 指纹（D20、D63）
	ConnHostKeyChanged ConnEventKind = "host_key_changed"
	// ConnKeyRefused 为重连或连接池另开连接时节点拒绝了主控密钥：不再重连、不再另开（只报一次），恢复要重新授权（D52、D63）
	ConnKeyRefused ConnEventKind = "key_refused"
)

// ConnEvent 为一个连接事件（不带地址与错误原文：日志只按名称与 ID 称呼节点）
type ConnEvent struct {
	Kind ConnEventKind
}

// ConnOptions 为到一台节点的连接参数（零值字段取 Default* 的值）
type ConnOptions struct {
	// Addr 为节点 sshd 的 host:port
	Addr string
	// User 为登录用户（日常连接固定为 aistudio）
	User string
	// Signer 为主控私钥
	Signer ssh.Signer
	// HostKeys 为严格的主机密钥回调（KnownHosts.Callback）
	HostKeys ssh.HostKeyCallback
	// HostKeyAlgorithms 为 HostKeyAlgorithmsFor(登记的类型)（D19）
	HostKeyAlgorithms []string
	// NodePort 为节点内部接口的端口（permitopen 的目标 127.0.0.1:<端口>）
	NodePort int
	// PoolMin、PoolMax 为 API 连接池的最少与最多连接数（2、8）
	PoolMin, PoolMax int
	// PerConnChannels 为一条池连接上的通道数上限（400），全部达到时另开一条
	PerConnChannels int
	// KeepaliveInterval 为保活间隔（10s；等回应的上限同为这么久）
	KeepaliveInterval time.Duration
	// SuspectAfter 为控制连接的保活连续失败多少次算疑似失联（3）
	SuspectAfter int
	// IdleClose 为保活失败之后多久没有字节流动才关闭重连（60s）。控制连接两个方向都算：长时间的上传从不因保活断开；池连接只算节点发来的
	// （主控每 5 秒的状态查询总在往里写，两个方向都算的话网络断了时关不掉，上面的转发请求一直等）
	IdleClose time.Duration
	// Dialer 建 TCP 连接；为 nil 时用 net.Dialer
	Dialer Dialer
	// Events 收连接事件（suspect、recovered、control_closed、reconnected、host_key_changed、key_refused），按发生的顺序逐个
	// 调用；只在连接自己的 goroutine 里调用，从不在调用 Exec、ExecCapture、KeepaliveRTT 或 Transport 拨号的 goroutine 里同步调用
	// （回调要拿调用方经 Transport 发请求时持着的锁也不会互相等待）。仍要很快返回（卡住时之后的事件与重连跟着等），可以调用
	// Health，不能调用 Close。连接池另开时发现的
	// host_key_changed、key_refused 由一个连接的 goroutine 随后报出（停止在发现时已经生效，事件可能排在之后的 control_closed
	// 等后面）；发现时还没有 Close 的，Close 等它报完
	Events func(ConnEvent)

	// hooks 只给测试
	hooks *connHooks
}

// connHooks 为测试用的钩子
type connHooks struct {
	// keepaliveSpawned 在一个保活 goroutine 启动后调用，live 为这条连接上此刻活着的保活 goroutine 数
	keepaliveSpawned func(live int32)
}

// withDefaults 校验参数并补上默认值
func (opts ConnOptions) withDefaults() (ConnOptions, error) {
	switch {
	case opts.Addr == "":
		return opts, errors.New("连接参数缺少节点地址")
	case opts.User == "":
		return opts, errors.New("连接参数缺少用户")
	case opts.Signer == nil:
		return opts, errors.New("连接参数缺少主控密钥")
	case opts.HostKeys == nil:
		return opts, errors.New("连接参数缺少主机密钥校验")
	case len(opts.HostKeyAlgorithms) == 0:
		return opts, errors.New("连接参数缺少登记的主机密钥算法")
	case opts.NodePort < 1 || opts.NodePort > 65535:
		return opts, errors.New("连接参数的节点端口不对")
	}
	if opts.PoolMin <= 0 {
		opts.PoolMin = DefaultPoolMin
	}
	if opts.PoolMax <= 0 {
		opts.PoolMax = DefaultPoolMax
	}
	if opts.PoolMax < opts.PoolMin {
		opts.PoolMax = opts.PoolMin
	}
	if opts.PerConnChannels <= 0 {
		opts.PerConnChannels = DefaultPerConnChannels
	}
	if opts.KeepaliveInterval <= 0 {
		opts.KeepaliveInterval = DefaultKeepaliveInterval
	}
	if opts.SuspectAfter <= 0 {
		opts.SuspectAfter = DefaultSuspectAfter
	}
	if opts.IdleClose <= 0 {
		opts.IdleClose = DefaultIdleClose
	}
	if opts.Dialer == nil {
		opts.Dialer = &net.Dialer{}
	}
	return opts, nil
}

// ConnHealth 为连接的现状
type ConnHealth struct {
	// Connected 为控制连接在
	Connected bool
	// Suspect 为控制连接的保活连续失败达到 SuspectAfter 次、还没有回应
	Suspect bool
	// KeepaliveFailures 为控制连接的保活连续失败次数
	KeepaliveFailures int
	// PoolSize 为连接池里活着的连接数
	PoolSize int
	// InFlight 为连接池上开着的通道数（经 Transport 建的转发连接，含空闲的长连接）
	InFlight int
}

// NodeConn 为到一台节点的 SSH 连接：一条控制连接（执行分发器命令、保活决定疑似失联）加一个 API 连接池（经 direct-tcpip 转发到
// 节点的 127.0.0.1:<NodePort>，Transport 用）。断开的连接由维护 goroutine 按退避重连，每一次都严格比对主机密钥
type NodeConn struct {
	opts      ConnOptions
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	transport *http.Transport
	// wake 容量 1：连接断开时叫醒维护 goroutine
	wake chan struct{}
	// eventMu 让状态变化与它的事件按同一顺序发出（先于 mu 获取；Events 回调在它之内、mu 之外调用）
	eventMu sync.Mutex

	mu      sync.Mutex
	control *sshLink
	pool    []*sshLink
	// opening 在有 goroutine 正在为连接池另开一条连接时不为 nil，开完时关闭
	opening chan struct{}
	suspect bool
	// stopped 为维护 goroutine 不再重连的原因（ErrHostKeyChanged、ErrKeyRefused）
	stopped error
	closed  bool
}

// sshLink 为一条 SSH 连接（控制连接或池连接）
type sshLink struct {
	client *ssh.Client
	bytes  *countingConn
	keeper *keeper
	// inflight 为这条连接上开着的转发通道数
	inflight atomic.Int64
	// dead 在连接断开（client.Wait 返回）时关闭
	dead chan struct{}
}

// Dial 建到节点的连接：控制连接先建好（严格比对主机密钥与登记的算法），再逐条建 PoolMin 条池连接（sshd 的 MaxStartups 限制
// 同时握手的连接数）。ctx 只限制这一次建连；连接一直用到 Close。主机密钥变了返回 ErrHostKeyChanged、没有登记返回
// ErrHostKeyUnknown、公钥认证不通过返回 ErrKeyRefused（都可用 errors.Is 判断）；错误不带节点的地址
func Dial(ctx context.Context, opts ConnOptions) (*NodeConn, error) {
	opts, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	c := &NodeConn{opts: opts, wake: make(chan struct{}, 1)}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.transport = &http.Transport{
		Proxy:               nil,
		DialContext:         c.dialNode,
		ForceAttemptHTTP2:   false,
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
		MaxIdleConnsPerHost: 256,
		IdleConnTimeout:     90 * time.Second,
	}
	control, err := c.dialLink(ctx)
	if err != nil {
		c.cancel()
		return nil, err
	}
	c.mu.Lock()
	c.control = control
	c.startLinkLocked(control, true)
	c.mu.Unlock()
	for len(c.livePool()) < opts.PoolMin {
		link, err := c.dialLink(ctx)
		if err != nil {
			c.Close()
			return nil, err
		}
		c.mu.Lock()
		c.pool = append(c.pool, link)
		c.startLinkLocked(link, false)
		c.mu.Unlock()
	}
	c.wg.Add(1)
	go c.maintain()
	return c, nil
}

// livePool 返回连接池的当前连接
func (c *NodeConn) livePool() []*sshLink {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*sshLink(nil), c.pool...)
}

// dialLink 建一条 SSH 连接（公钥认证、严格的主机密钥回调与登记的算法）。握手受 ctx 限制
func (c *NodeConn) dialLink(ctx context.Context) (*sshLink, error) {
	raw, err := c.opts.Dialer.DialContext(ctx, "tcp", c.opts.Addr)
	if err != nil {
		return nil, withoutAddr(fmt.Errorf("连接节点: %w", err), c.opts.Addr)
	}
	counted := newCountingConn(raw)
	// 握手的期限与取消都经 ctx：到时关闭连接
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	var hostKeyAccepted atomic.Bool
	config := &ssh.ClientConfig{
		User: c.opts.User,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(c.opts.Signer)},
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if err := c.opts.HostKeys(hostname, remote, key); err != nil {
				return err
			}
			hostKeyAccepted.Store(true)
			return nil
		},
		HostKeyAlgorithms: c.opts.HostKeyAlgorithms,
	}
	conn, channels, requests, err := ssh.NewClientConn(counted, c.opts.Addr, config)
	if !stop() {
		// ctx 已经结束，连接已被关闭
		if err == nil {
			conn.Close()
		}
		return nil, fmt.Errorf("连接节点: %w", ctx.Err())
	}
	if err != nil {
		raw.Close()
		return nil, dialError(err, hostKeyAccepted.Load(), c.opts.Addr)
	}
	return &sshLink{client: ssh.NewClient(conn, channels, requests), bytes: counted, dead: make(chan struct{})}, nil
}

// dialError 把握手的错误归类：主机密钥变了、没有登记、主控密钥被拒绝（主机密钥已通过、认证没有通过）各用哨兵错误，其余去掉地址
func dialError(err error, hostKeyAccepted bool, addr string) error {
	switch {
	case errors.Is(err, ErrHostKeyChanged):
		return fmt.Errorf("连接节点: %w", ErrHostKeyChanged)
	case errors.Is(err, ErrHostKeyUnknown):
		return fmt.Errorf("连接节点: %w", ErrHostKeyUnknown)
	case hostKeyAccepted && strings.Contains(err.Error(), "unable to authenticate"):
		return fmt.Errorf("连接节点: %w", ErrKeyRefused)
	}
	return withoutAddr(fmt.Errorf("连接节点: %w", err), addr)
}

// startLinkLocked 为一条新连接启动它的 goroutine（断开时的处理与保活）。调用方持有 c.mu；已经 Close 时直接关掉这条连接
func (c *NodeConn) startLinkLocked(link *sshLink, control bool) {
	if c.closed {
		link.client.Close()
		return
	}
	var spawned func(int32)
	if c.opts.hooks != nil {
		spawned = c.opts.hooks.keepaliveSpawned
	}
	link.keeper = newKeeper(link.client, &c.wg, spawned)
	if control {
		link.keeper.onAnswer = c.controlAnswered
	}
	c.wg.Add(2)
	go func() {
		defer c.wg.Done()
		link.client.Wait()
		close(link.dead)
		c.linkDied(link)
	}()
	go func() {
		defer c.wg.Done()
		c.keepalive(link, control)
	}()
}

// linkDied 处理一条断开的连接：从控制连接或连接池里去掉（控制连接断开时先报事件），再叫醒维护 goroutine
func (c *NodeConn) linkDied(link *sshLink) {
	c.update(func() (events []ConnEventKind) {
		if c.control == link {
			c.control = nil
			c.suspect = false
			if !c.closed {
				events = append(events, ConnControlClosed)
			}
		}
		for index, pooled := range c.pool {
			if pooled == link {
				c.pool = append(c.pool[:index:index], c.pool[index+1:]...)
				break
			}
		}
		return events
	})
	c.signalWake()
}

// signalWake 叫醒维护 goroutine（已经有一个信号时不再放）
func (c *NodeConn) signalWake() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// update 在 eventMu 与 mu 之内改状态，再在 mu 之外、eventMu 之内发 change 返回的事件：一个状态变化的事件总在它之后的变化
// 之前发出（如 control_closed 先于 reconnected、suspect 先于 recovered）
func (c *NodeConn) update(change func() []ConnEventKind) {
	c.eventMu.Lock()
	defer c.eventMu.Unlock()
	c.mu.Lock()
	events := change()
	c.mu.Unlock()
	if c.opts.Events == nil {
		return
	}
	for _, kind := range events {
		c.opts.Events(ConnEvent{Kind: kind})
	}
}

// keepalive 为一条连接的保活：每个间隔一次；上一次的请求还没有回应时记一次失败、不再发（单飞，D59），否则在一个 goroutine 里
// 发 keepalive@openssh.com。失败达到 SuspectAfter 次且有 IdleClose 没有字节流动时关闭这条连接（维护 goroutine 重连；control 为控制
// 连接，见 keepaliveFailed）
func (c *NodeConn) keepalive(link *sshLink, control bool) {
	ticker := time.NewTicker(c.opts.KeepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-link.dead:
			return
		case <-c.ctx.Done():
			return
		}
		failures, sent := link.keeper.tick()
		if sent {
			continue
		}
		c.keepaliveFailed(link, control, failures)
	}
}

// keepaliveFailed 记下一次保活失败：控制连接达到 SuspectAfter 次时进入疑似失联（只报一次）；失败达到次数且空闲够久时关闭连接。控制连接
// 的空闲两个方向都算；池连接只看节点发来的字节：主控自己写进去的（每次状态查询开一条通道）说明不了节点还在，而活着的节点总有字节发来
// （保活的回应，收着大的请求正文时还有窗口调整），大的上传同样不会被断开
func (c *NodeConn) keepaliveFailed(link *sshLink, control bool, failures int) {
	c.update(func() []ConnEventKind {
		if c.control == link && failures >= c.opts.SuspectAfter && !c.suspect && !c.closed {
			c.suspect = true
			return []ConnEventKind{ConnSuspect}
		}
		return nil
	})
	now := time.Now()
	idle := link.bytes.idle(now)
	if !control {
		idle = link.bytes.silent(now)
	}
	if failures >= c.opts.SuspectAfter && idle >= c.opts.IdleClose {
		link.client.Close()
	}
}

// controlAnswered 在控制连接的保活有了回应（含 REQUEST_FAILURE）时调用：疑似失联时报恢复
func (c *NodeConn) controlAnswered(k *keeper) {
	c.update(func() []ConnEventKind {
		if c.control != nil && c.control.keeper == k && c.suspect && !c.closed {
			c.suspect = false
			return []ConnEventKind{ConnRecovered}
		}
		return nil
	})
}

// maintain 为维护 goroutine：保持控制连接与至少 PoolMin 条池连接。断开后立即重连，失败时按 1、2、4 … 30 秒退避；主机密钥变了
// 或主控密钥被拒绝时不再重连并报事件
func (c *NodeConn) maintain() {
	defer c.wg.Done()
	var delay time.Duration
	for {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-c.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		} else {
			select {
			case <-c.ctx.Done():
				return
			case <-c.wake:
			}
		}
		err := c.repair()
		switch {
		case err == nil:
			delay = 0
		case stopsRedial(err):
			c.stop(err)
			return
		case c.ctx.Err() != nil:
			return
		default:
			delay = min(max(2*delay, time.Second), redialBackoffMax)
		}
	}
}

// stopsRedial 报告 err 是否让连接不再重连、不再另开：主机密钥变了（D20）或主控密钥被拒绝（D52），恢复都要人来重新确认或授权
func stopsRedial(err error) bool {
	return errors.Is(err, ErrHostKeyChanged) || errors.Is(err, ErrKeyRefused)
}

// stopEvent 返回停止原因对应的事件
func stopEvent(err error) ConnEventKind {
	if errors.Is(err, ErrKeyRefused) {
		return ConnKeyRefused
	}
	return ConnHostKeyChanged
}

// markStoppedLocked 记下不再重连与另开的原因：维护 goroutine 与连接池另开连接都可能先看到，只记第一次；已经 Close 时不记。
// 返回这次是否记下了（记下的那一方报事件，只报一次）。调用方持有 c.mu
func (c *NodeConn) markStoppedLocked(err error) bool {
	if c.closed || c.stopped != nil {
		return false
	}
	c.stopped = err
	return true
}

// stop 由维护 goroutine 调用：记下停止的原因并报对应的事件（只报一次、已经 Close 时不报）。调用方不能持有 c.mu
func (c *NodeConn) stop(err error) {
	c.update(func() []ConnEventKind {
		if !c.markStoppedLocked(err) {
			return nil
		}
		return []ConnEventKind{stopEvent(err)}
	})
}

// stopFromDialLocked 由 Transport 的拨号（连接池另开连接时）调用：立即记下停止的原因（之后的拨号不再另开、维护 goroutine 不再
// 重连），事件交给一个计入 c.wg 的 goroutine 去报，不在拨号的 goroutine 里调用 Events（调用方可能持着回调要拿的锁）。
// 调用方持有 c.mu
func (c *NodeConn) stopFromDialLocked(err error) {
	if !c.markStoppedLocked(err) {
		return
	}
	// 在 c.mu 之内、Close 设 closed 之前登记（markStoppedLocked 已核对没有 Close）：Close 的 Wait 等它报完
	c.wg.Add(1)
	kind := stopEvent(err)
	go func() {
		defer c.wg.Done()
		c.update(func() []ConnEventKind { return []ConnEventKind{kind} })
	}()
}

// repair 补上缺的控制连接与池连接（每条都严格比对主机密钥）。已经停止重连时直接返回停止的原因
func (c *NodeConn) repair() error {
	c.mu.Lock()
	needControl, stopped := c.control == nil, c.stopped
	c.mu.Unlock()
	if stopped != nil {
		return stopped
	}
	if needControl {
		link, err := c.redial()
		if err != nil {
			return err
		}
		closed := false
		c.update(func() []ConnEventKind {
			closed = c.closed
			if !closed {
				c.control = link
				c.suspect = false
			}
			c.startLinkLocked(link, true)
			if closed {
				return nil
			}
			return []ConnEventKind{ConnReconnected}
		})
		if closed {
			return ErrConnClosed
		}
	}
	for {
		c.mu.Lock()
		enough := len(c.pool) >= c.opts.PoolMin
		c.mu.Unlock()
		if enough {
			return nil
		}
		link, err := c.redial()
		if err != nil {
			return err
		}
		c.mu.Lock()
		closed, enough := c.closed, len(c.pool) >= c.opts.PoolMin
		switch {
		case closed:
			c.startLinkLocked(link, false)
		case enough:
			// 重连期间 Transport 的拨号已经为连接池另开了连接：池已够数，这条不要（池从不超过 PoolMax）
			link.client.Close()
		default:
			c.pool = append(c.pool, link)
			c.startLinkLocked(link, false)
		}
		c.mu.Unlock()
		switch {
		case closed:
			return ErrConnClosed
		case enough:
			return nil
		}
	}
}

// redial 以 dialTimeout 为期限建一条连接（Close 时取消）
func (c *NodeConn) redial() (*sshLink, error) {
	ctx, cancel := context.WithTimeout(c.ctx, dialTimeout)
	defer cancel()
	return c.dialLink(ctx)
}

// Transport 返回经连接池访问节点内部接口的 HTTP 传输：只用 HTTP/1.1（TLSNextProto 为空表、不尝试 HTTP/2），不走代理，每个
// 主机最多 256 条空闲连接、空闲 90 秒关闭。每次拨号都转发到节点的 127.0.0.1:<NodePort>（请求里的地址不起作用）
func (c *NodeConn) Transport() *http.Transport { return c.transport }

// dialNode 为 Transport 的拨号：选通道最少的池连接；全部达到 PerConnChannels 且池里不到 PoolMax 条时另开一条（同一时间只有一个
// goroutine 在开，其余的先用最空的那条）。通道数在选中时加一（拨号失败减回），返回的连接关闭时减一。另开连接的握手、等别人
// 另开、开转发通道各以 dialTimeout 为期限（各算各的：另开超时之后退回已有的连接，开转发通道仍有完整的期限），Close 时都取消
// （http.Transport 交给拨号的 ctx 不随请求取消，也没有期限）。另开连接时主机密钥变了或主控密钥被拒绝，与维护 goroutine 一样
// 不再重连、不再另开，并报一次事件（由连接自己的 goroutine 报，见 ConnOptions.Events）
func (c *NodeConn) dialNode(parent context.Context, _, _ string) (net.Conn, error) {
	target := net.JoinHostPort("127.0.0.1", strconv.Itoa(c.opts.NodePort))
	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, ErrConnClosed
		}
		best := c.leastLoadedLocked()
		full := best == nil || best.inflight.Load() >= int64(c.opts.PerConnChannels)
		if full && len(c.pool) < c.opts.PoolMax && c.opening == nil && c.stopped == nil {
			done := make(chan struct{})
			c.opening = done
			c.mu.Unlock()
			openCtx, cancelOpen := c.stepContext(parent)
			link, err := c.dialLink(openCtx)
			cancelOpen()
			c.mu.Lock()
			c.opening = nil
			close(done)
			switch {
			case err == nil && c.closed:
				c.startLinkLocked(link, false)
				c.mu.Unlock()
				return nil, ErrConnClosed
			case err == nil && len(c.pool) >= c.opts.PoolMax:
				// 维护 goroutine 同时补上了一条：多出的这条不要
				link.client.Close()
				best = c.leastLoadedLocked()
			case err == nil:
				c.pool = append(c.pool, link)
				c.startLinkLocked(link, false)
				best = link
			default:
				if stopsRedial(err) {
					// 与维护 goroutine 相同：不再重连、不再另开，只报一次事件
					c.stopFromDialLocked(err)
				}
				if c.closed {
					c.mu.Unlock()
					return nil, ErrConnClosed
				}
				// 开不出来时先用最空的那条；一条都没有时返回错误
				best = c.leastLoadedLocked()
				if best == nil {
					c.mu.Unlock()
					return nil, err
				}
			}
		}
		if best == nil {
			wait, stopped := c.opening, c.stopped
			c.mu.Unlock()
			if stopped != nil {
				return nil, fmt.Errorf("连接节点: %w", stopped)
			}
			if wait == nil {
				return nil, errNotConnected
			}
			waitCtx, cancelWait := c.stepContext(parent)
			select {
			case <-wait:
				cancelWait()
				continue
			case <-waitCtx.Done():
				cancelWait()
				return nil, waitCtx.Err()
			}
		}
		best.inflight.Add(1)
		c.mu.Unlock()
		forwardCtx, cancelForward := c.stepContext(parent)
		conn, err := best.client.DialContext(forwardCtx, "tcp", target)
		cancelForward()
		if err != nil {
			best.inflight.Add(-1)
			return nil, withoutAddr(fmt.Errorf("经 SSH 转发到节点的内部接口: %w", err), c.opts.Addr)
		}
		return &channelConn{Conn: conn, link: best}, nil
	}
}

// stepContext 返回拨号中一步（另开连接的握手、等别人另开、开转发通道）的 ctx：以 dialTimeout 为期限，Close 时取消
func (c *NodeConn) stepContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(parent, dialTimeout)
	stopOnClose := context.AfterFunc(c.ctx, cancel)
	return ctx, func() {
		stopOnClose()
		cancel()
	}
}

// leastLoadedLocked 返回连接池里通道最少的连接（相同时取靠前的）；池是空的时返回 nil。调用方持有 c.mu
func (c *NodeConn) leastLoadedLocked() *sshLink {
	var best *sshLink
	for _, link := range c.pool {
		if best == nil || link.inflight.Load() < best.inflight.Load() {
			best = link
		}
	}
	return best
}

// channelConn 为经池连接转发的一条连接：关闭时把这条池连接的通道数减一（只减一次）
type channelConn struct {
	net.Conn
	link *sshLink
	once sync.Once
}

func (conn *channelConn) Close() error {
	conn.once.Do(func() { conn.link.inflight.Add(-1) })
	return conn.Conn.Close()
}

// controlClient 返回控制连接
func (c *NodeConn) controlClient() (*ssh.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.closed:
		return nil, ErrConnClosed
	case c.control != nil:
		return c.control.client, nil
	case c.stopped != nil:
		return nil, fmt.Errorf("连接节点: %w", c.stopped)
	}
	return nil, errNotConnected
}

// Exec 在控制连接上新开一个会话（从不请求 PTY）执行分发器命令：命令与参数先按分发器的规则校验（CommandLine），stdin 交给会话
// （读到结束为止），stdout、stderr 流式写给调用方。返回分发器的退出码（*ssh.ExitError）。ctx 结束时（含还在等节点确认开会话
// 时）按 stopSession 结束会话：start、stop、restart 等经 start.sh 的命令只关闭会话（start.sh 在节点上自己的会话里跑完，D25、
// D27），其余先发 KILL 再关闭；然后立即返回 ctx 的错误，不等节点回应：OpenSSH 要等命令退出才关会话（start.sh 一类可达几分钟），
// 网络断了时永远等不到。返回时节点上的命令可能还在运行：KILL 只是尽力而为（日常连接是强制命令会话，OpenSSH 一律拒绝向它发
// 信号，见 stopSession），调用方（单节点操作锁、重试）不能假定取消之后命令已经结束。返回之后不再写 stdout、stderr（正在进行的
// 一次写入先等它结束），也不再从 stdin 读（正在进行的一次读除外）
func (c *NodeConn) Exec(ctx context.Context, verb Verb, args []string, stdin io.Reader, stdout, stderr io.Writer) (exit int, err error) {
	line, err := CommandLine(verb, args)
	if err != nil {
		return -1, err
	}
	session, err := c.newSession(ctx, verb)
	if err != nil {
		return -1, err
	}
	defer session.Close()
	gate := newSessionGate()
	defer gate.shut()
	session.Stdin = gate.reader(stdin)
	session.Stdout = gate.writer(stdout)
	session.Stderr = gate.writer(stderr)
	done := make(chan error, 1)
	go func() { done <- session.Run(line) }()
	select {
	case err = <-done:
	case <-ctx.Done():
		c.stopSession(session, verb)
		return -1, fmt.Errorf("分发器命令 %s: %w", verb, ctx.Err())
	}
	return c.exitStatus(verb, err)
}

// CaptureResult 为 ExecCapture 的结果
type CaptureResult struct {
	// Exit 为分发器的退出码
	Exit int
	// Stdout 为标准输出（不超过上限）
	Stdout []byte
	// Stderr 为标准错误的前 limit 个字节（之后的丢弃）
	Stderr []byte
}

// ExecCapture 与 Exec 相同，但收下输出给调用方解析（status、check-deps、read-admin-token 等，D53）：标准输出最多读 limit+1 个
// 字节（limit 为 0 时为 DefaultCaptureLimit），超过 limit 时按 stopSession 结束会话并返回 ErrOutputTooLong（类别 dispatcher），
// 什么也不返回；标准错误只留前 limit 个字节。ctx 结束时与 Exec 一样立即返回，不等节点回应。与 Exec 相同，返回时节点上的命令
// 可能还在运行（KILL 只是尽力而为）
func (c *NodeConn) ExecCapture(ctx context.Context, verb Verb, args []string, stdin io.Reader, limit int) (CaptureResult, error) {
	if limit <= 0 {
		limit = DefaultCaptureLimit
	}
	line, err := CommandLine(verb, args)
	if err != nil {
		return CaptureResult{}, err
	}
	session, err := c.newSession(ctx, verb)
	if err != nil {
		return CaptureResult{}, err
	}
	defer session.Close()
	gate := newSessionGate()
	defer gate.shut()
	stdoutPipe, err := session.StdoutPipe()
	if err != nil {
		return CaptureResult{}, fmt.Errorf("分发器命令 %s: %w", verb, err)
	}
	stderr := &cappedBuffer{limit: limit}
	session.Stdin = gate.reader(stdin)
	session.Stderr = stderr
	if err := session.Start(line); err != nil {
		return CaptureResult{}, c.wrapSessionErr(verb, err)
	}
	type readResult struct {
		data []byte
		err  error
	}
	read := make(chan readResult, 1)
	go func() {
		data, err := readLimited(stdoutPipe, limit)
		read <- readResult{data, err}
	}()
	var result readResult
	select {
	case result = <-read:
	case <-ctx.Done():
		c.stopSession(session, verb)
		return CaptureResult{}, fmt.Errorf("分发器命令 %s: %w", verb, ctx.Err())
	}
	if result.err != nil {
		// 读出错或过长：结束会话（KILL 只是尽力而为，见 stopSession），不等节点回应（网络断了时等不到）
		c.stopSession(session, verb)
		if errors.Is(result.err, ErrOutputTooLong) {
			return CaptureResult{}, fmt.Errorf("分发器命令 %s: %w", verb, ErrOutputTooLong)
		}
		return CaptureResult{}, c.wrapSessionErr(verb, result.err)
	}
	waitErr := make(chan error, 1)
	go func() { waitErr <- session.Wait() }()
	select {
	case err = <-waitErr:
	case <-ctx.Done():
		c.stopSession(session, verb)
		return CaptureResult{}, fmt.Errorf("分发器命令 %s: %w", verb, ctx.Err())
	}
	exit, err := c.exitStatus(verb, err)
	if err != nil {
		return CaptureResult{}, err
	}
	return CaptureResult{Exit: exit, Stdout: result.data, Stderr: stderr.bytes()}, nil
}

// readLimited 读 r 到结束，最多 limit+1 个字节（缓冲一次分配 limit+1 个字节，从不多读）：超过 limit 时返回 ErrOutputTooLong
func readLimited(r io.Reader, limit int) ([]byte, error) {
	buffer := make([]byte, limit+1)
	n, err := io.ReadFull(r, buffer)
	switch {
	case n > limit:
		return nil, ErrOutputTooLong
	case err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return buffer[:n:n], nil
	}
	return nil, err
}

// cappedBuffer 只留前 limit 个字节，之后的丢弃（Write 总是报全部写入：命令不会因此阻塞）
type cappedBuffer struct {
	mu    sync.Mutex
	limit int
	data  []byte
}

func (buffer *cappedBuffer) Write(p []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	if room := buffer.limit - len(buffer.data); room > 0 {
		buffer.data = append(buffer.data, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (buffer *cappedBuffer) bytes() []byte {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return append([]byte(nil), buffer.data...)
}

// newSession 在控制连接上新开一个会话。等节点确认时也看 ctx（x/crypto 的 NewSession 不收 ctx，网络断了时要等到连接断开才
// 返回）：ctx 先结束时返回 ctx 的错误，迟到的会话由开会话的 goroutine 关掉
func (c *NodeConn) newSession(ctx context.Context, verb Verb) (*ssh.Session, error) {
	client, err := c.controlClient()
	if err != nil {
		return nil, err
	}
	type opened struct {
		session *ssh.Session
		err     error
	}
	// 不带缓冲：两边都 select ctx，结果要么交给调用方、要么由开会话的 goroutine 关掉
	result := make(chan opened)
	go func() {
		session, err := client.NewSession()
		select {
		case result <- opened{session, err}:
		case <-ctx.Done():
			if err == nil {
				session.Close()
			}
		}
	}()
	select {
	case got := <-result:
		if got.err != nil {
			return nil, withoutAddr(fmt.Errorf("在节点上打开会话: %w", got.err), c.opts.Addr)
		}
		return got.session, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("分发器命令 %s: %w", verb, ctx.Err())
	}
}

// sessionGate 隔开会话与调用方的 stdin、stdout、stderr：shut 之后从 stdin 读到的是 io.EOF、写给 stdout 与 stderr 的内容丢弃
// （报全部写入，节点不会因此卡住）。写入在锁里进行（stdout 与 stderr 是同一个 writer 时也不会并发写），shut 先等正在进行的写入
// 结束；读不在锁里（调用方的 stdin 可能一直阻塞）。Exec 因 ctx 提前返回时据此保证返回之后不再写调用方的 writer。
// 锁用容量 1 的通道：等调用方的写入时在 synctest 气泡里是持久阻塞（sync.Mutex 不是，气泡的时钟与 synctest.Wait 会停住）
type sessionGate struct {
	lock   chan struct{}
	closed atomic.Bool
}

func newSessionGate() *sessionGate { return &sessionGate{lock: make(chan struct{}, 1)} }

// shut 关上闸门（可以重复调用）
func (gate *sessionGate) shut() {
	gate.lock <- struct{}{}
	gate.closed.Store(true)
	<-gate.lock
}

// reader 返回经闸门的 stdin（r 为 nil 时返回 nil：会话的 stdin 为空）
func (gate *sessionGate) reader(r io.Reader) io.Reader {
	if r == nil {
		return nil
	}
	return gatedReader{gate: gate, r: r}
}

// writer 返回经闸门的输出（w 为 nil 时返回 nil：会话丢弃这一路输出）
func (gate *sessionGate) writer(w io.Writer) io.Writer {
	if w == nil {
		return nil
	}
	return gatedWriter{gate: gate, w: w}
}

type gatedReader struct {
	gate *sessionGate
	r    io.Reader
}

func (r gatedReader) Read(p []byte) (int, error) {
	if r.gate.closed.Load() {
		return 0, io.EOF
	}
	return r.r.Read(p)
}

type gatedWriter struct {
	gate *sessionGate
	w    io.Writer
}

func (w gatedWriter) Write(p []byte) (int, error) {
	w.gate.lock <- struct{}{}
	defer func() { <-w.gate.lock }()
	if w.gate.closed.Load() {
		return len(p), nil
	}
	return w.w.Write(p)
}

// stopSession 结束一个会话：经 start.sh 的命令只关闭会话（D25），其余先发 KILL 再关闭。KILL 只是尽力而为：日常连接是强制命令
// 会话，OpenSSH 一律拒绝向强制命令会话发信号（节点 sshd 的日志记一行 refusing to send signal KILL to forced-command session），
// 实际效果只是关闭会话：sshd 关掉命令的 stdin 与 stdout，命令跑到结束，或在往已关闭的管道写时被 SIGPIPE 结束、读 stdin 时读到
// 结束。返回时命令可能还在运行
func (c *NodeConn) stopSession(session *ssh.Session, verb Verb) {
	if !startFamily[verb] {
		session.Signal(ssh.SIGKILL)
	}
	session.Close()
}

// exitStatus 把 session.Run/Wait 的结果换成退出码
func (c *NodeConn) exitStatus(verb Verb, err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitStatus(), nil
	}
	if errors.Is(err, io.EOF) {
		// 退出码为 0 时 Wait 才会返回复制的错误：节点没读完 stdin 就退出了（往关闭的通道写报 io.EOF），按退出码 0
		return 0, nil
	}
	var missing *ssh.ExitMissingError
	if errors.As(err, &missing) {
		return -1, fmt.Errorf("分发器命令 %s 没有返回退出码（会话断开）", verb)
	}
	return -1, c.wrapSessionErr(verb, err)
}

// wrapSessionErr 包装会话的错误（不带节点的地址）
func (c *NodeConn) wrapSessionErr(verb Verb, err error) error {
	return withoutAddr(fmt.Errorf("分发器命令 %s: %w", verb, err), c.opts.Addr)
}

// KeepaliveRTT 在控制连接上做 n 次保活往返，返回往返时间的中位数（与保活共用单飞：上一个请求还没有回应时先等它）。可以与
// Close 并发调用：Close 等这次测量结束（连接关闭后保活请求立即报错，不会挂住）
func (c *NodeConn) KeepaliveRTT(ctx context.Context, n int) (time.Duration, error) {
	c.mu.Lock()
	control, closed, stopped := c.control, c.closed, c.stopped
	if !closed && control != nil {
		// 在 c.mu 之内、Close 设 closed 之前登记：测量里 keeper.send 的 wg.Add 总在计数大于 0 时发生（WaitGroup 的约定），
		// Close 的 Wait 也等它
		c.wg.Add(1)
		defer c.wg.Done()
	}
	c.mu.Unlock()
	switch {
	case closed:
		return 0, ErrConnClosed
	case control == nil && stopped != nil:
		return 0, fmt.Errorf("连接节点: %w", stopped)
	case control == nil:
		return 0, errNotConnected
	}
	return control.keeper.rtt(ctx, n)
}

// Health 返回连接的现状
func (c *NodeConn) Health() ConnHealth {
	c.mu.Lock()
	defer c.mu.Unlock()
	health := ConnHealth{Connected: c.control != nil && !c.closed, Suspect: c.suspect, PoolSize: len(c.pool)}
	if c.control != nil {
		health.KeepaliveFailures = c.control.keeper.failureCount()
	}
	for _, link := range c.pool {
		health.InFlight += int(link.inflight.Load())
	}
	return health
}

// Close 关闭全部连接并等连接自己的 goroutine 与进行中的 KeepaliveRTT 结束（可以重复调用）。Exec、ExecCapture、KeepaliveRTT、
// Health 与 Transport 的拨号都可以与 Close 并发调用：之后的调用返回 ErrConnClosed（或连接关闭的错误）
func (c *NodeConn) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	links := append([]*sshLink(nil), c.pool...)
	if c.control != nil {
		links = append(links, c.control)
	}
	c.mu.Unlock()
	c.cancel()
	c.transport.CloseIdleConnections()
	for _, link := range links {
		link.client.Close()
	}
	c.wg.Wait()
	return nil
}

// keeper 为一条 SSH 连接的保活与往返测量：同一时间最多一个保活请求在路上（单飞，D59）。x/crypto 的 SendRequest 在等回应时一直
// 持有全局请求的锁，每次都新起 goroutine 会在不回应的对端后面越堆越多（生产泄漏，synctest 里挂住）
type keeper struct {
	conn interface {
		SendRequest(name string, wantReply bool, payload []byte) (bool, []byte, error)
	}
	wg *sync.WaitGroup
	// spawned 只给测试：保活 goroutine 启动后调用
	spawned func(live int32)
	// onAnswer 在请求有了回应（含 REQUEST_FAILURE）之后调用
	onAnswer func(*keeper)

	mu sync.Mutex
	// pending 在有请求在路上时不为 nil，回应（或连接断开）时关闭
	pending  chan struct{}
	failures int
	// senders 为活着的保活 goroutine 数
	senders atomic.Int32
}

func newKeeper(conn interface {
	SendRequest(name string, wantReply bool, payload []byte) (bool, []byte, error)
}, wg *sync.WaitGroup, spawned func(int32)) *keeper {
	return &keeper{conn: conn, wg: wg, spawned: spawned}
}

// tick 为一次保活间隔：上一个请求还在路上时失败次数加一并返回（sent 为假），否则发一个新请求（sent 为真）
func (k *keeper) tick() (failures int, sent bool) {
	k.mu.Lock()
	if k.pending != nil {
		k.failures++
		failures = k.failures
		k.mu.Unlock()
		return failures, false
	}
	k.mu.Unlock()
	k.send(nil)
	return 0, true
}

// send 发一个保活请求（调用方确认没有请求在路上，或在 k.mu 外再核对一次）：在一个 goroutine 里调用 SendRequest，回应时清掉
// pending；有回应（err 为 nil，ok 为假也算）时失败次数清零并调用 onAnswer。rtt 不为 nil 时回应后把往返时间送进去。返回这次的
// pending 通道；已有请求在路上时不发、返回那个请求的通道与 false
func (k *keeper) send(rtt chan<- time.Duration) (<-chan struct{}, bool) {
	k.mu.Lock()
	if k.pending != nil {
		pending := k.pending
		k.mu.Unlock()
		return pending, false
	}
	pending := make(chan struct{})
	k.pending = pending
	k.mu.Unlock()
	live := k.senders.Add(1)
	if k.spawned != nil {
		k.spawned(live)
	}
	k.wg.Add(1)
	go func() {
		defer k.wg.Done()
		start := time.Now()
		_, _, err := k.conn.SendRequest(keepaliveRequest, true, nil)
		elapsed := time.Since(start)
		// 先减计数再清 pending：下一次间隔看到没有请求在路上时，这个 goroutine 已经不算在内
		k.senders.Add(-1)
		k.mu.Lock()
		k.pending = nil
		if err == nil {
			k.failures = 0
		}
		k.mu.Unlock()
		if err == nil && rtt != nil {
			rtt <- elapsed
		}
		close(pending)
		if err == nil && k.onAnswer != nil {
			k.onAnswer(k)
		}
	}()
	return pending, true
}

// failureCount 返回连续失败次数
func (k *keeper) failureCount() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.failures
}

// rtt 做 n 次往返，返回中位数（n 为偶数时取中间两个的平均）。有请求在路上时先等它回应
func (k *keeper) rtt(ctx context.Context, n int) (time.Duration, error) {
	if n <= 0 {
		return 0, errors.New("往返次数必须大于 0")
	}
	samples := make([]time.Duration, 0, n)
	for len(samples) < n {
		result := make(chan time.Duration, 1)
		pending, sent := k.send(result)
		if !sent {
			select {
			case <-pending:
				continue
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		select {
		case <-pending:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		select {
		case elapsed := <-result:
			samples = append(samples, elapsed)
		default:
			return 0, errors.New("测量往返时连接断开了")
		}
	}
	sort.Slice(samples, func(left, right int) bool { return samples[left] < samples[right] })
	if n%2 == 1 {
		return samples[n/2], nil
	}
	return (samples[n/2-1] + samples[n/2]) / 2, nil
}

// countingConn 记下最后一次读写到字节的时刻（last 两个方向都算，received 只算读到的），保活据此判断连接是否空闲
type countingConn struct {
	net.Conn
	// last 为最后一次有字节的时刻，received 为最后一次读到字节的时刻（UnixNano）
	last     atomic.Int64
	received atomic.Int64
}

func newCountingConn(conn net.Conn) *countingConn {
	counted := &countingConn{Conn: conn}
	now := time.Now().UnixNano()
	counted.last.Store(now)
	counted.received.Store(now)
	return counted
}

func (conn *countingConn) Read(p []byte) (int, error) {
	n, err := conn.Conn.Read(p)
	if n > 0 {
		now := time.Now().UnixNano()
		conn.last.Store(now)
		conn.received.Store(now)
	}
	return n, err
}

func (conn *countingConn) Write(p []byte) (int, error) {
	n, err := conn.Conn.Write(p)
	if n > 0 {
		conn.last.Store(time.Now().UnixNano())
	}
	return n, err
}

// idle 返回到 now 为止两个方向都没有字节的时长
func (conn *countingConn) idle(now time.Time) time.Duration {
	return now.Sub(time.Unix(0, conn.last.Load()))
}

// silent 返回到 now 为止对方没有发来字节的时长
func (conn *countingConn) silent(now time.Time) time.Duration {
	return now.Sub(time.Unix(0, conn.received.Load()))
}
