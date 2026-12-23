package fleet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
	"golang.org/x/crypto/ssh"
)

// testNodeUser 为节点上的日常登录用户
const testNodeUser = "aistudio"

// testNode 为一台假节点：sshtest 服务器、主控密钥、登记了主机密钥的 known_hosts 与拨号方式
type testNode struct {
	server *sshtest.Server
	key    *ControllerKey
	known  *KnownHosts
	addr   string
	dialer Dialer
	// pipes 只在气泡里用（经 sshtest.Pipe 拨号）
	pipes *pipeDialer
}

// newTestKey 在临时目录里生成主控密钥
func newTestKey(t testing.TB) *ControllerKey {
	t.Helper()
	key, _, _, err := LoadControllerKey(filepath.Join(t.TempDir(), "secrets"), testControllerID(t), true)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// withKeyUser 返回加上了主控密钥用户的服务器设置
func withKeyUser(opts sshtest.Options, key *ControllerKey) sshtest.Options {
	users := map[string]sshtest.User{testNodeUser: {AuthorizedKey: key.Signer.PublicKey()}}
	for name, user := range opts.Users {
		users[name] = user
	}
	opts.Users = users
	return opts
}

// pin 把服务器的第一把主机密钥登记到 known_hosts
func (n *testNode) pin(t testing.TB) {
	t.Helper()
	if err := n.known.Pin(n.addr, n.server.HostKeys()[0]); err != nil {
		t.Fatal(err)
	}
}

// startTestNode 起一个监听 127.0.0.1 的假节点（不在气泡里用）
func startTestNode(t testing.TB, opts sshtest.Options) *testNode {
	t.Helper()
	key := newTestKey(t)
	server := sshtest.Start(t, withKeyUser(opts, key))
	node := &testNode{server: server, key: key, known: OpenKnownHosts(filepath.Join(t.TempDir(), "known_hosts")),
		addr: server.Addr, dialer: &net.Dialer{}}
	node.pin(t)
	return node
}

// newBubbleNode 建一个经 sshtest.Pipe 拨号的假节点（synctest 气泡里用；地址为 127.0.0.1:<port>）
func newBubbleNode(t testing.TB, port int, opts sshtest.Options) *testNode {
	t.Helper()
	key := newTestKey(t)
	server := sshtest.New(t, withKeyUser(opts, key))
	pipes := &pipeDialer{server: server, port: port}
	node := &testNode{server: server, key: key, known: OpenKnownHosts(filepath.Join(t.TempDir(), "known_hosts")),
		addr: "127.0.0.1:" + strconv.Itoa(port), dialer: pipes, pipes: pipes}
	node.pin(t)
	return node
}

// options 返回连到这台假节点的参数（严格的主机密钥回调、登记的 ed25519 算法）
func (n *testNode) options(t testing.TB, nodePort int) ConnOptions {
	t.Helper()
	callback, err := n.known.Callback()
	if err != nil {
		t.Fatal(err)
	}
	return ConnOptions{
		Addr:              n.addr,
		User:              testNodeUser,
		Signer:            n.key.Signer,
		HostKeys:          callback,
		HostKeyAlgorithms: HostKeyAlgorithmsFor(ssh.KeyAlgoED25519),
		NodePort:          nodePort,
		Dialer:            n.dialer,
	}
}

// pipeDialer 经 sshtest.Pipe 拨号，并在气泡里的 goroutine 里服务对端
type pipeDialer struct {
	server *sshtest.Server
	port   int

	mu    sync.Mutex
	conns []net.Conn
	// times 为每次拨号的时刻；failNext 为接下来要失败的拨号次数
	times    []time.Time
	failNext int
}

func (d *pipeDialer) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	d.mu.Lock()
	d.times = append(d.times, time.Now())
	if d.failNext > 0 {
		d.failNext--
		d.mu.Unlock()
		return nil, errors.New("模拟的连接失败")
	}
	client, server := sshtest.Pipe(d.port)
	d.conns = append(d.conns, client, server)
	d.mu.Unlock()
	go d.server.ServeConn(server)
	return client, nil
}

// closeAll 关闭拨出的全部连接（两端）
func (d *pipeDialer) closeAll() {
	d.mu.Lock()
	conns := append([]net.Conn(nil), d.conns...)
	d.mu.Unlock()
	for _, conn := range conns {
		conn.Close()
	}
}

// dialTimes 返回各次拨号的时刻
func (d *pipeDialer) dialTimes() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]time.Time(nil), d.times...)
}

// eventLog 记下连接事件
type eventLog struct {
	mu    sync.Mutex
	kinds []ConnEventKind
}

func (l *eventLog) record(event ConnEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kinds = append(l.kinds, event.Kind)
}

func (l *eventLog) list() []ConnEventKind {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]ConnEventKind(nil), l.kinds...)
}

func (l *eventLog) count(kind ConnEventKind) int {
	n := 0
	for _, got := range l.list() {
		if got == kind {
			n++
		}
	}
	return n
}

// keepaliveWatch 为保活 goroutine 数的测试钩子：记下每条连接上同时活着的最大数；每次超过 1 时都关闭全部连接（变异把单飞去掉
// 时让测试在下一个检查点按这一行失败，而不是在 x/crypto 的全局请求锁上挂住：等锁不是 synctest 的持久阻塞，气泡的时钟会停）
type keepaliveWatch struct {
	peak      atomic.Int32
	violation atomic.Bool
	onViolate func()
}

// check 在每个检查点最先调用：单飞被破坏时按这一行失败
func (w *keepaliveWatch) check(t *testing.T, at string) {
	t.Helper()
	if w.violation.Load() {
		t.Fatalf("%s：同一条连接上同时有 %d 个保活 goroutine（单飞被破坏）", at, w.peak.Load())
	}
}

func (w *keepaliveWatch) hooks() *connHooks {
	return &connHooks{keepaliveSpawned: func(live int32) {
		for {
			peak := w.peak.Load()
			if live <= peak || w.peak.CompareAndSwap(peak, live) {
				break
			}
		}
		if live > 1 {
			w.violation.Store(true)
			if w.onViolate != nil {
				w.onViolate()
			}
		}
	}}
}

// poolLoads 返回各条池连接上开着的通道数（白盒）
func poolLoads(c *NodeConn) []int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	loads := make([]int64, 0, len(c.pool))
	for _, link := range c.pool {
		loads = append(loads, link.inflight.Load())
	}
	return loads
}

// controlLink 返回当前的控制连接（白盒）
func (c *NodeConn) controlLink() *sshLink {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.control
}

// echoListener 在 127.0.0.1 上起一个回显服务器
func echoListener(t *testing.T) (addr string, port int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				io.Copy(conn, conn)
			}()
		}
	}()
	return listener.Addr().String(), listener.Addr().(*net.TCPAddr).Port
}

func TestSSHConnPoolGrowth(t *testing.T) {
	target, port := echoListener(t)
	node := startTestNode(t, sshtest.Options{ForwardTarget: target})
	opts := node.options(t, port)
	opts.PerConnChannels = 2
	opts.PoolMax = 3
	conn, err := Dial(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if health := conn.Health(); !health.Connected || health.PoolSize != 2 || health.InFlight != 0 {
		t.Fatalf("建好时：%+v", health)
	}
	var held []net.Conn
	var sizes []int
	for index := range 7 {
		forwarded, err := conn.Transport().DialContext(context.Background(), "tcp", "ignored:1")
		if err != nil {
			t.Fatalf("第 %d 条转发: %v", index+1, err)
		}
		held = append(held, forwarded)
		message := []byte("ping-" + strconv.Itoa(index))
		if _, err := forwarded.Write(message); err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, len(message))
		if _, err := io.ReadFull(forwarded, reply); err != nil || !bytes.Equal(reply, message) {
			t.Fatalf("回显 %q %v", reply, err)
		}
		sizes = append(sizes, conn.Health().PoolSize)
		// 每次都选通道最少的那条：各条池连接的通道数最多差 1
		loads := poolLoads(conn)
		if slices.Max(loads)-slices.Min(loads) > 1 {
			t.Fatalf("第 %d 条转发之后各条池连接的通道数 %v（没有选最空的那条）", index+1, loads)
		}
		switch index + 1 {
		case 4, 6:
			if want := slices.Repeat([]int64{2}, len(loads)); !slices.Equal(loads, want) {
				t.Fatalf("第 %d 条转发之后各条池连接的通道数 %v，想要 %v", index+1, loads, want)
			}
		}
	}
	// 两条池连接都满 2 个通道（第 5 条转发）才另开第 3 条；池满 3 条之后不再另开
	if want := []int{2, 2, 2, 2, 3, 3, 3}; !slices.Equal(sizes, want) {
		t.Fatalf("每条转发之后的池连接数 %v，想要 %v", sizes, want)
	}
	health := conn.Health()
	if health.PoolSize != 3 || health.InFlight != 7 {
		t.Fatalf("7 条转发之后：%+v", health)
	}
	// 控制连接 1 条 + 池连接 3 条，从没有开第 4 条
	if got := node.server.Counters.Handshakes.Load(); got != 4 {
		t.Fatalf("握手 %d 次，想要 4", got)
	}
	for _, forwarded := range held {
		forwarded.Close()
		forwarded.Close() // 重复关闭只减一次
	}
	if health := conn.Health(); health.InFlight != 0 || health.PoolSize != 3 {
		t.Fatalf("全部关闭之后：%+v", health)
	}
}

func TestSSHConnReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{KeepaliveOK: true})
		events := &eventLog{}
		opts := node.options(t, 2048)
		opts.Events = events.record
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		first := conn.controlLink()
		// 服务端在发出认证成功之后才记握手：先等它记完
		synctest.Wait()
		if got := node.server.Counters.Handshakes.Load(); got != 3 {
			t.Fatalf("建连握手 %d 次，想要 3", got)
		}

		// 断开全部连接：控制连接与池连接都立即重连（严格比对主机密钥）
		node.server.DropConnections()
		synctest.Wait()
		if got := events.list(); !slices.Equal(got, []ConnEventKind{ConnControlClosed, ConnReconnected}) {
			t.Fatalf("事件 %v", got)
		}
		if health := conn.Health(); !health.Connected || health.PoolSize != 2 || conn.controlLink() == first {
			t.Fatalf("重连之后：%+v", health)
		}
		if got := node.server.Counters.Handshakes.Load(); got != 6 {
			t.Fatalf("重连后握手 %d 次，想要 6", got)
		}

		// 连接失败时按 1、2、4 … 30 秒退避：第 6、7 次失败之后都按上限 30 秒等
		node.pipes.mu.Lock()
		node.pipes.failNext = 7
		dialsBefore := len(node.pipes.times)
		node.pipes.mu.Unlock()
		dropped := time.Now()
		node.server.DropConnections()
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		times := node.pipes.dialTimes()[dialsBefore:]
		if len(times) < 8 {
			t.Fatalf("断开后只拨了 %d 次", len(times))
		}
		var offsets []time.Duration
		for _, at := range times[:8] {
			offsets = append(offsets, at.Sub(dropped))
		}
		want := []time.Duration{0, 1, 3, 7, 15, 31, 61, 91}
		for index := range want {
			want[index] *= time.Second
		}
		if !slices.Equal(offsets, want) {
			t.Fatalf("重连时刻 %v，想要 %v", offsets, want)
		}
		if health := conn.Health(); !health.Connected || health.PoolSize != 2 {
			t.Fatalf("退避后重连：%+v", health)
		}

		// 主机密钥变了：重连被严格的回调拒绝（不发任何凭据），不再重连
		node.server.RotateHostKey()
		authBefore := node.server.Counters.None.Load() + node.server.Counters.PublicKey.Load()
		dialsBefore = len(node.pipes.dialTimes())
		node.server.DropConnections()
		synctest.Wait()
		if got := events.count(ConnHostKeyChanged); got != 1 {
			t.Fatalf("host_key_changed 事件 %d 次：%v", got, events.list())
		}
		if got := node.server.Counters.None.Load() + node.server.Counters.PublicKey.Load(); got != authBefore {
			t.Fatalf("主机密钥不对时发了凭据：%d → %d", authBefore, got)
		}
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if got := len(node.pipes.dialTimes()) - dialsBefore; got != 1 {
			t.Fatalf("主机密钥变了之后又拨了 %d 次，想要只有 1 次", got)
		}
		if health := conn.Health(); health.Connected || health.PoolSize != 0 {
			t.Fatalf("停止重连之后：%+v", health)
		}
		if _, err := conn.Exec(context.Background(), VerbStatus, nil, nil, nil, nil); !errors.Is(err, ErrHostKeyChanged) {
			t.Fatalf("Exec: %v", err)
		}
		if _, err := conn.Transport().DialContext(context.Background(), "tcp", "x:1"); !errors.Is(err, ErrHostKeyChanged) {
			t.Fatalf("转发: %v", err)
		}
		if _, err := conn.KeepaliveRTT(context.Background(), 1); !errors.Is(err, ErrHostKeyChanged) {
			t.Fatalf("KeepaliveRTT: %v", err)
		}
	})
}

// gatedDialer 包一层拨号：arm 之后的下一次拨号停在闸门前，直到 release 关闭（用来卡住维护 goroutine 的重连）
type gatedDialer struct {
	inner Dialer

	mu      sync.Mutex
	armed   bool
	entered chan struct{}
	release chan struct{}
}

// arm 让下一次拨号停在闸门前：停下时关闭 entered，release 关闭后继续
func (d *gatedDialer) arm() (entered, release chan struct{}) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.armed, d.entered, d.release = true, make(chan struct{}), make(chan struct{})
	return d.entered, d.release
}

func (d *gatedDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d.mu.Lock()
	armed, entered, release := d.armed, d.entered, d.release
	d.armed = false
	d.mu.Unlock()
	if armed {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return d.inner.DialContext(ctx, network, addr)
}

// silentDialer 在 silent 为真时返回对端从不说话的 Pipe（节点的内核接了 TCP，sshd 却不出横幅）
type silentDialer struct {
	inner  Dialer
	silent atomic.Bool

	mu    sync.Mutex
	peers []net.Conn
}

func (d *silentDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if !d.silent.Load() {
		return d.inner.DialContext(ctx, network, addr)
	}
	client, server := sshtest.Pipe(2222)
	d.mu.Lock()
	d.peers = append(d.peers, client, server)
	d.mu.Unlock()
	return client, nil
}

// closeAll 关闭拨出的全部不说话的连接（两端）
func (d *silentDialer) closeAll() {
	d.mu.Lock()
	peers := append([]net.Conn(nil), d.peers...)
	d.mu.Unlock()
	for _, peer := range peers {
		peer.Close()
	}
}

// freezer 包一层拨号：frozen 为真之后，已经拨出的与之后拨出的连接都丢弃写入、读一直阻塞到关闭（模拟网络断开：节点收不到，
// 也不回）
type freezer struct {
	inner  Dialer
	frozen atomic.Bool
}

func (f *freezer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := f.inner.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return &frozenConn{Conn: conn, frozen: &f.frozen, closed: make(chan struct{})}, nil
}

type frozenConn struct {
	net.Conn
	frozen *atomic.Bool
	once   sync.Once
	closed chan struct{}
}

func (c *frozenConn) Write(p []byte) (int, error) {
	if c.frozen.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *frozenConn) Read(p []byte) (int, error) {
	if !c.frozen.Load() {
		n, err := c.Conn.Read(p)
		if !c.frozen.Load() {
			return n, err
		}
	}
	<-c.closed
	return 0, net.ErrClosed
}

func (c *frozenConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// receiveWithin 在气泡里等 done 最多 within（气泡的时钟）：修法被改坏时用例按期限失败，而不是一直等下去
func receiveWithin(t *testing.T, done <-chan error, within time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(within):
		t.Fatalf("等了 %v 还没有返回", within)
		return nil
	}
}

// openingNow 报告此刻是否有 goroutine 正在为连接池另开连接（白盒）
func (c *NodeConn) openingNow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.opening != nil
}

func TestPoolRepairNeverExceedsMax(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{KeepaliveOK: true})
		gate := &gatedDialer{inner: node.pipes}
		opts := node.options(t, 2048)
		opts.Dialer = gate
		opts.PoolMin, opts.PoolMax = 1, 1
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		// 池里唯一的连接断开：维护 goroutine 的重连停在闸门前
		entered, release := gate.arm()
		conn.livePool()[0].client.Close()
		<-entered
		synctest.Wait()
		if health := conn.Health(); health.PoolSize != 0 {
			t.Fatalf("池连接断开之后：%+v", health)
		}

		// 这期间 Transport 的拨号为空的连接池另开了一条，池已满（转发本身被假节点拒绝，连接留在池里）
		if _, err := conn.Transport().DialContext(context.Background(), "tcp", "x:1"); err == nil {
			t.Fatal("假节点没有放行的目标，转发应被拒绝")
		}
		opened := conn.livePool()
		if len(opened) != 1 {
			t.Fatalf("另开之后池里 %d 条", len(opened))
		}

		// 放开维护 goroutine：它重连成功的这条多出来了，不要（池从不超过 PoolMax）
		close(release)
		synctest.Wait()
		if pool := conn.livePool(); len(pool) != 1 || pool[0] != opened[0] {
			t.Fatalf("维护 goroutine 重连之后池里 %d 条（PoolMax 1），还是另开的那条：%v", len(pool), len(pool) > 0 && pool[0] == opened[0])
		}
		// 控制连接、最初的池连接、另开的一条、维护 goroutine 多建的一条
		if got := node.server.Counters.Handshakes.Load(); got != 4 {
			t.Fatalf("握手 %d 次，想要 4", got)
		}
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if health := conn.Health(); health.PoolSize != 1 || !health.Connected {
			t.Fatalf("10 分钟后：%+v", health)
		}
	})
}

func TestPoolGrowthDialDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{KeepaliveOK: true})
		dialer := &silentDialer{inner: node.pipes}
		defer dialer.closeAll()
		opts := node.options(t, 2048)
		opts.Dialer = dialer
		opts.PoolMin = 1
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		// 之后的连接对端都不说话；池里唯一的连接断开，Transport 的拨号要为空池另开一条
		dialer.silent.Store(true)
		conn.livePool()[0].client.Close()
		synctest.Wait()
		dial := func() (chan error, time.Time) {
			done := make(chan error, 1)
			go func() {
				// 与 http.Transport 一样交一个没有期限、不会取消的 ctx
				forwarded, err := conn.Transport().DialContext(context.WithoutCancel(context.Background()), "tcp", "x:1")
				if err == nil {
					forwarded.Close()
				}
				done <- err
			}()
			return done, time.Now()
		}

		// 握手没有回应：dialTimeout 一到就返回，不再占着“正在另开”
		done, start := dial()
		time.Sleep(dialTimeout - time.Second)
		synctest.Wait()
		if !conn.openingNow() {
			t.Fatal("期限之前应还在另开")
		}
		select {
		case err := <-done:
			t.Fatalf("期限之前就返回了：%v", err)
		default:
		}
		err = receiveWithin(t, done, time.Minute)
		if elapsed := time.Since(start); elapsed != dialTimeout || err == nil {
			t.Fatalf("另开连接的握手不回应：%v 后返回 %v，想要 %v 后报错", elapsed, err, dialTimeout)
		}
		synctest.Wait()
		if conn.openingNow() {
			t.Fatal("期限到了之后还占着“正在另开”")
		}

		// 另开时 Close：握手立即被取消
		done, start = dial()
		time.Sleep(time.Second)
		synctest.Wait()
		conn.Close()
		err = receiveWithin(t, done, time.Minute)
		if elapsed := time.Since(start); elapsed != time.Second || !errors.Is(err, ErrConnClosed) {
			t.Fatalf("另开时 Close：%v 后返回 %v", elapsed, err)
		}
	})
}

func TestForwardDialDeadlineWhenPartitioned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{KeepaliveOK: true})
		network := &freezer{inner: node.pipes}
		defer node.pipes.closeAll()
		opts := node.options(t, 2048)
		opts.Dialer = network
		opts.PoolMin = 1
		// 这个用例不测保活：网络冻结的 45 秒里保活不会有回应，单飞被变异去掉时（M19b）第二个保活 goroutine 卡在 x/crypto 的
		// 全局请求锁上（等锁不是持久阻塞，气泡的时钟停住），用例挂到 -timeout，而不是由测试 11 按 goroutine 数那一行判定
		opts.KeepaliveInterval = time.Hour
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		// 网络断开：开转发通道收不到回应，每一次拨号都在 dialTimeout 时返回，通道数减回 0
		network.frozen.Store(true)
		for round := range 3 {
			start := time.Now()
			done := make(chan error, 1)
			go func() {
				_, err := conn.Transport().DialContext(context.WithoutCancel(context.Background()), "tcp", "x:1")
				done <- err
			}()
			err := receiveWithin(t, done, 10*time.Minute)
			if elapsed := time.Since(start); elapsed != dialTimeout || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("第 %d 次：%v 后返回 %v，想要 %v 后超时", round+1, elapsed, err, dialTimeout)
			}
			if strings.Contains(err.Error(), "127.0.0.1") {
				t.Fatalf("错误带了地址：%v", err)
			}
			if health := conn.Health(); health.InFlight != 0 {
				t.Fatalf("第 %d 次之后：%+v", round+1, health)
			}
		}
	})
}

func TestPoolGrowthFallbackAfterOpenTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{KeepaliveOK: true})
		dialer := &silentDialer{inner: node.pipes}
		defer dialer.closeAll()
		opts := node.options(t, 2048)
		opts.Dialer = dialer
		opts.PoolMin, opts.PoolMax, opts.PerConnChannels = 1, 2, 1
		opts.KeepaliveInterval = time.Hour // 不测保活
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		// 唯一的池连接占着 1 个通道（池满），之后的连接对端都不说话：另开一条的握手在 dialTimeout 时超时
		pooled := conn.livePool()[0]
		pooled.inflight.Add(1)
		defer pooled.inflight.Add(-1)
		dialer.silent.Store(true)
		start := time.Now()
		done := make(chan error, 1)
		go func() {
			forwarded, err := conn.Transport().DialContext(context.WithoutCancel(context.Background()), "tcp", "x:1")
			if err == nil {
				forwarded.Close()
			}
			done <- err
		}()
		err = receiveWithin(t, done, 10*time.Minute)

		// 另开超时之后退回已有的那条，开转发通道仍有自己完整的期限：请求到了节点（假节点不放行 x:1，回 Prohibited），
		// 不是带着另开用完的期限立即报 DeadlineExceeded
		var openErr *ssh.OpenChannelError
		if elapsed := time.Since(start); elapsed != dialTimeout || !errors.As(err, &openErr) || openErr.Reason != ssh.Prohibited {
			t.Fatalf("另开超时之后：%v 后返回 %v，想要 %v 后经已有的连接到达节点（Prohibited）", elapsed, err, dialTimeout)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("退回的那条带着用完的期限：%v", err)
		}
		synctest.Wait()
		if conn.openingNow() {
			t.Fatal("另开超时之后还占着“正在另开”")
		}
		if loads := poolLoads(conn); !slices.Equal(loads, []int64{1}) {
			t.Fatalf("通道数 %v，想要 [1]（只剩占着的那个）", loads)
		}
	})
}

func TestPoolGrowthStopEventOffDialGoroutine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{KeepaliveOK: true})
		events := &eventLog{}
		// 回调卡住，直到 allow 关闭（像提交 6 的回调在等调用方经 Transport 发请求时持着的注册表锁）
		allow := make(chan struct{})
		opts := node.options(t, 2048)
		opts.PoolMin, opts.PoolMax, opts.PerConnChannels = 1, 2, 1
		opts.KeepaliveInterval = time.Hour // 不测保活
		opts.Events = func(event ConnEvent) {
			<-allow
			events.record(event)
		}
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		// 池满后节点换了主机密钥：Transport 的拨号另开时发现，退回已有的连接（假节点不放行 x:1，回 Prohibited）
		pooled := conn.livePool()[0]
		pooled.inflight.Add(1)
		defer pooled.inflight.Add(-1)
		node.server.RotateHostKey()
		done := make(chan error, 1)
		go func() {
			_, err := conn.Transport().DialContext(context.Background(), "tcp", "x:1")
			done <- err
		}()
		synctest.Wait()
		select {
		case err := <-done:
			var openErr *ssh.OpenChannelError
			if !errors.As(err, &openErr) || openErr.Reason != ssh.Prohibited {
				close(allow)
				t.Fatalf("另开被拒绝之后应退回已有的连接：%v", err)
			}
		default:
			close(allow)
			<-done
			t.Fatal("Events 在调用 Transport 拨号的 goroutine 里同步调用：回调卡住时拨号也跟着卡住（回调要拿调用方持着的锁时互相等待）")
		}
		// 停止在发现时已经生效：回调还卡着，第二次拨号也不再另开
		dialsBefore := len(node.pipes.dialTimes())
		if _, err := conn.Transport().DialContext(context.Background(), "tcp", "x:1"); err == nil {
			t.Fatal("假节点没有放行的目标，转发应被拒绝")
		}
		if got := len(node.pipes.dialTimes()) - dialsBefore; got != 0 {
			t.Fatalf("回调还没返回时第二次拨号另开了 %d 次", got)
		}
		close(allow)
		synctest.Wait()
		if got := events.list(); !slices.Equal(got, []ConnEventKind{ConnHostKeyChanged}) {
			t.Fatalf("事件 %v", got)
		}
	})
}

func TestPoolGrowthHostKeyChanged(t *testing.T) {
	target, port := echoListener(t)
	node := startTestNode(t, sshtest.Options{ForwardTarget: target, KeepaliveOK: true})
	var dials atomic.Int32
	opts := node.options(t, port)
	opts.Dialer = dialerFunc(func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	})
	opts.PoolMin, opts.PoolMax, opts.PerConnChannels = 1, 3, 1
	events := &eventLog{}
	opts.Events = events.record
	conn, err := Dial(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// 池里唯一的连接占满（每条 1 个通道）
	first, err := conn.Transport().DialContext(context.Background(), "tcp", "x:1")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()

	// 节点换了主机密钥：第一次另开被严格的回调拒绝（不发凭据），报一次 host_key_changed，之后不再另开；转发照常用已有的连接
	node.server.RotateHostKey()
	dialsBefore := dials.Load()
	authBefore := node.server.Counters.None.Load() + node.server.Counters.PublicKey.Load()
	var held []net.Conn
	for index := range 5 {
		forwarded, err := conn.Transport().DialContext(context.Background(), "tcp", "x:1")
		if err != nil {
			t.Fatalf("第 %d 条转发：%v", index+1, err)
		}
		held = append(held, forwarded)
	}
	for _, forwarded := range held {
		forwarded.Close()
	}
	if got := dials.Load() - dialsBefore; got != 1 {
		t.Fatalf("主机密钥变了之后 5 条转发拨了 %d 次，想要只在第一次另开时拨 1 次", got)
	}
	if got := node.server.Counters.None.Load() + node.server.Counters.PublicKey.Load(); got != authBefore {
		t.Fatalf("主机密钥不对时发了凭据：%d → %d", authBefore, got)
	}
	if health := conn.Health(); health.PoolSize != 1 || !health.Connected {
		t.Fatalf("停止另开之后：%+v", health)
	}
	// 事件由连接自己的 goroutine 随后报出，Close 等它报完
	conn.Close()
	if got := events.list(); !slices.Equal(got, []ConnEventKind{ConnHostKeyChanged}) {
		t.Fatalf("事件 %v", got)
	}
}

func TestHostKeyChangedReportedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{KeepaliveOK: true})
		gate := &gatedDialer{inner: node.pipes}
		events := &eventLog{}
		opts := node.options(t, 2048)
		opts.Dialer = gate
		opts.PoolMin = 1
		opts.Events = events.record
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		// 池连接断开，维护 goroutine 的重连停在闸门前；这期间节点换了主机密钥
		entered, release := gate.arm()
		conn.livePool()[0].client.Close()
		<-entered
		synctest.Wait()
		node.server.RotateHostKey()
		dialsBefore := len(node.pipes.dialTimes())

		// Transport 的拨号为空池另开连接时先发现：报一次事件，第二次拨号不再另开
		for attempt := range 2 {
			if _, err := conn.Transport().DialContext(context.Background(), "tcp", "x:1"); !errors.Is(err, ErrHostKeyChanged) {
				t.Fatalf("第 %d 次拨号：%v", attempt+1, err)
			}
		}
		synctest.Wait() // 事件由连接自己的 goroutine 随后报出
		if got := events.list(); !slices.Equal(got, []ConnEventKind{ConnHostKeyChanged}) {
			t.Fatalf("另开时发现主机密钥变了，事件 %v", got)
		}
		if got := len(node.pipes.dialTimes()) - dialsBefore; got != 1 {
			t.Fatalf("另开拨了 %d 次，想要 1 次", got)
		}

		// 放开维护 goroutine：它的重连同样被拒绝，但不再报事件，之后也不再重连；建好的控制连接照常
		close(release)
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if got := events.list(); !slices.Equal(got, []ConnEventKind{ConnHostKeyChanged}) {
			t.Fatalf("维护 goroutine 也发现之后，事件 %v", got)
		}
		if got := len(node.pipes.dialTimes()) - dialsBefore; got != 2 {
			t.Fatalf("一共拨了 %d 次，想要 2 次（另开 1 次、卡在闸门前的重连 1 次）", got)
		}
		if health := conn.Health(); !health.Connected || health.PoolSize != 0 {
			t.Fatalf("停止之后：%+v", health)
		}
	})
}

func TestSSHKeyRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{KeepaliveOK: true})
		other := sshtest.NewSigner(t, ssh.KeyAlgoED25519)

		// 节点上的密钥行被换掉：建连返回 ErrKeyRefused
		node.server.SetUser(testNodeUser, sshtest.User{AuthorizedKey: other.PublicKey()})
		_, err := Dial(context.Background(), node.options(t, 2048))
		if !errors.Is(err, ErrKeyRefused) || ErrorCategory(err) != "key_refused" {
			t.Fatalf("Dial: %v", err)
		}

		// 连着时被换掉：重连被拒绝后报 key_refused、不再重连
		node.server.SetUser(testNodeUser, sshtest.User{AuthorizedKey: node.key.Signer.PublicKey()})
		events := &eventLog{}
		opts := node.options(t, 2048)
		opts.Events = events.record
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		node.server.SetUser(testNodeUser, sshtest.User{AuthorizedKey: other.PublicKey()})
		dialsBefore := len(node.pipes.dialTimes())
		node.server.DropConnections()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		// 先被拒绝的可能是控制连接，也可能是池连接（谁先发现断开谁先重连）：只看次数
		if got := events.list(); len(got) != 2 || events.count(ConnControlClosed) != 1 || events.count(ConnKeyRefused) != 1 {
			t.Fatalf("事件 %v", got)
		}
		if got := len(node.pipes.dialTimes()) - dialsBefore; got != 1 {
			t.Fatalf("密钥被拒绝之后拨了 %d 次，想要 1 次", got)
		}
		if _, err := conn.Exec(context.Background(), VerbStatus, nil, nil, nil, nil); !errors.Is(err, ErrKeyRefused) {
			t.Fatalf("Exec: %v", err)
		}
	})
}

func TestSSHKeepaliveSuspect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{})
		node.server.IgnoreKeepalive.Store(true)
		events := &eventLog{}
		watch := &keepaliveWatch{onViolate: node.pipes.closeAll}
		opts := node.options(t, 2048)
		opts.Events = events.record
		opts.IdleClose = time.Hour // 这个用例只看疑似失联与恢复；空闲关闭见 TestSSHKeepaliveDuringUpload
		opts.hooks = watch.hooks()
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		control := conn.controlLink()

		// 10s 发出第一个保活；20s、30s、40s 各记一次超时：第 3 次超时恰好在 40s
		time.Sleep(39 * time.Second)
		synctest.Wait()
		watch.check(t, "39s")
		if health := conn.Health(); health.Suspect || health.KeepaliveFailures != 2 || len(events.list()) != 0 {
			t.Fatalf("39s：%+v %v", health, events.list())
		}
		time.Sleep(time.Second)
		synctest.Wait()
		watch.check(t, "40s")
		if health := conn.Health(); !health.Suspect || health.KeepaliveFailures != 3 {
			t.Fatalf("40s：%+v", health)
		}
		if got := events.list(); !slices.Equal(got, []ConnEventKind{ConnSuspect}) {
			t.Fatalf("40s 的事件 %v", got)
		}

		// 之后 60 秒保活一直不回应：每条连接同时最多一个保活 goroutine，疑似失联只报一次
		for step := range 6 {
			time.Sleep(10 * time.Second)
			synctest.Wait()
			watch.check(t, strconv.Itoa(50+10*step)+"s")
		}
		if got := watch.peak.Load(); got != 1 {
			t.Fatalf("保活 goroutine 最多 %d 个，想要 1", got)
		}
		if got := control.keeper.senders.Load(); got != 1 {
			t.Fatalf("控制连接上活着的保活 goroutine %d 个，想要 1", got)
		}
		if health := conn.Health(); !health.Suspect || health.KeepaliveFailures != 9 || events.count(ConnSuspect) != 1 {
			t.Fatalf("100s：%+v %v", health, events.list())
		}
		if conn.controlLink() != control {
			t.Fatal("IdleClose 为 1 小时时不应关闭控制连接")
		}

		// 恢复回应：回的是 REQUEST_FAILURE（OpenSSH 的做法），同样算活着
		node.server.ResumeKeepalive()
		synctest.Wait()
		watch.check(t, "恢复")
		if health := conn.Health(); health.Suspect || health.KeepaliveFailures != 0 {
			t.Fatalf("恢复之后：%+v", health)
		}
		if got := events.list(); !slices.Equal(got, []ConnEventKind{ConnSuspect, ConnRecovered}) {
			t.Fatalf("恢复之后的事件 %v", got)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if health := conn.Health(); health.Suspect || health.KeepaliveFailures != 0 || len(events.list()) != 2 {
			t.Fatalf("恢复一分钟后：%+v %v", health, events.list())
		}
	})
}

// writerFunc 把函数当作 io.Writer
type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// slowUpload 每秒交出一个字节，交完 n 个之后阻塞到 release 关闭
type slowUpload struct {
	n       int
	release chan struct{}
}

func (u *slowUpload) Read(p []byte) (int, error) {
	if u.n == 0 {
		<-u.release
		return 0, io.EOF
	}
	time.Sleep(time.Second)
	u.n--
	p[0] = 'x'
	return 1, nil
}

func TestSSHKeepaliveDuringUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		received := atomic.Int64{}
		node := newBubbleNode(t, 2222, sshtest.Options{
			Forced: func(s *sshtest.Session, _ string) int {
				io.Copy(writerFunc(func(p []byte) (int, error) {
					received.Add(int64(len(p)))
					return len(p), nil
				}), s.Stdin)
				return 0
			},
		})
		node.server.IgnoreKeepalive.Store(true)
		events := &eventLog{}
		watch := &keepaliveWatch{onViolate: node.pipes.closeAll}
		opts := node.options(t, 2048)
		opts.Events = events.record
		opts.hooks = watch.hooks()
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		control := conn.controlLink()
		start := time.Now()

		upload := &slowUpload{n: 120, release: make(chan struct{})}
		defer close(upload.release)
		sum := sha256.Sum256([]byte("bundle"))
		done := make(chan error, 1)
		go func() {
			_, err := conn.Exec(context.Background(), VerbInstallBundle, []string{hex.EncodeToString(sum[:])}, upload, nil, nil)
			done <- err
		}()

		// 120 秒里每秒都有字节：疑似失联，但不关闭；控制连接上只有一个保活 goroutine
		time.Sleep(start.Add(120*time.Second + 500*time.Millisecond).Sub(time.Now()))
		synctest.Wait()
		watch.check(t, "120.5s")
		if health := conn.Health(); !health.Suspect || conn.controlLink() != control {
			t.Fatalf("上传中：%+v，控制连接换了：%v", health, conn.controlLink() != control)
		}
		if got := received.Load(); got != 120 {
			t.Fatalf("节点收到 %d 字节，想要 120", got)
		}
		if got := control.keeper.senders.Load(); got != 1 || watch.peak.Load() != 1 {
			t.Fatalf("保活 goroutine：活着 %d 个，最多 %d 个", got, watch.peak.Load())
		}
		if events.count(ConnControlClosed) != 0 {
			t.Fatalf("上传中不应断开：%v", events.list())
		}

		// 字节在 120s 停下：60 秒后（180s 那次保活）关闭并重连
		time.Sleep(start.Add(179 * time.Second).Sub(time.Now()))
		synctest.Wait()
		watch.check(t, "179s")
		if conn.controlLink() != control || events.count(ConnControlClosed) != 0 {
			t.Fatalf("179s 时不应关闭：%v", events.list())
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if events.count(ConnControlClosed) != 1 || events.count(ConnReconnected) != 1 {
			t.Fatalf("181s 的事件 %v", events.list())
		}
		if current := conn.controlLink(); current == nil || current == control {
			t.Fatal("控制连接没有重连")
		}
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("连接被关闭时上传应报错")
			}
		default:
			t.Fatal("连接关闭后 Exec 还没有返回")
		}
	})
}

// TestSSHPoolClosedWhenSilent 网络断开之后主控照样每 5 秒开一条通道（状态查询，5 秒超时）：池连接只看节点发来的字节，保活失败、60 秒没有
// 收到字节时关闭，上面等着的读随之结束；控制连接同样断开。主控自己写进去的字节不算节点还在（算的话池连接一直关不掉，转发的请求等到内核
// 放弃为止）。网络恢复之后按退避重新连上
func TestSSHPoolClosedWhenSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{KeepaliveOK: true})
		network := &freezer{inner: node.pipes}
		defer node.pipes.closeAll()
		opts := node.options(t, 2048)
		opts.Dialer = network
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		pool := conn.livePool()

		// 连着的时候节点照常回保活：几分钟都不关
		time.Sleep(3*time.Minute + time.Second)
		synctest.Wait()
		if current := conn.livePool(); !slices.Equal(current, pool) {
			t.Fatal("活着的节点上的池连接不应关闭")
		}

		network.frozen.Store(true)
		start := time.Now()
		waiting := make(chan struct{})
		go func() {
			// 与等着回答的转发请求一样，等到池连接断开才返回
			pool[0].client.Wait()
			close(waiting)
		}()
		poll := func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if forwarded, err := conn.Transport().DialContext(ctx, "tcp", "x:1"); err == nil {
				forwarded.Close()
				t.Error("网络断开之后开不出通道")
			}
			time.Sleep(time.Until(start.Add(time.Since(start).Truncate(5*time.Second) + 5*time.Second)))
			synctest.Wait()
		}
		for time.Since(start) < 50*time.Second {
			poll()
		}
		if health := conn.Health(); health.PoolSize != len(pool) || !health.Connected {
			t.Fatalf("不到 60 秒不应关闭：%+v", health)
		}
		for time.Since(start) < 75*time.Second {
			poll()
		}
		if health := conn.Health(); health.PoolSize != 0 || health.Connected || health.InFlight != 0 {
			t.Fatalf("75 秒没有收到字节之后应都关闭：%+v", health)
		}
		select {
		case <-waiting:
		default:
			t.Fatal("池连接关闭之后等着的应返回")
		}

		network.frozen.Store(false)
		time.Sleep(redialBackoffMax + dialTimeout + time.Second)
		synctest.Wait()
		if health := conn.Health(); health.PoolSize != len(pool) || !health.Connected {
			t.Fatalf("网络恢复之后应重新连上：%+v", health)
		}
	})
}

// pacedUpload 每秒交出 128 KiB，交完 n 次之后阻塞到 release 关闭
type pacedUpload struct {
	n       int
	rest    int
	release chan struct{}
}

func (u *pacedUpload) Read(p []byte) (int, error) {
	if u.rest == 0 {
		if u.n == 0 {
			<-u.release
			return 0, io.EOF
		}
		time.Sleep(time.Second)
		u.n, u.rest = u.n-1, 128<<10
	}
	n := min(len(p), u.rest)
	u.rest -= n
	return n, nil
}

// TestSSHPoolKeptDuringUpload 池连接上的大上传同样不因保活断开：节点收着上传就会不断发回窗口调整，主控收得到字节（节点一直不回保活，
// 上传 120 秒）；上传停下 60 秒之后才关闭
func TestSSHPoolKeptDuringUpload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{Forced: func(s *sshtest.Session, _ string) int {
			io.Copy(io.Discard, s.Stdin)
			return 0
		}})
		node.server.IgnoreKeepalive.Store(true)
		conn, err := Dial(context.Background(), node.options(t, 2048))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		start := time.Now()
		pooled := conn.livePool()[0]
		session, err := pooled.client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		upload := &pacedUpload{n: 120, release: make(chan struct{})}
		defer close(upload.release)
		session.Stdin = upload
		done := make(chan error, 1)
		go func() { done <- session.Run("upload") }()

		time.Sleep(time.Until(start.Add(175 * time.Second)))
		synctest.Wait()
		if failures := pooled.keeper.failureCount(); failures < DefaultSuspectAfter || !slices.Contains(conn.livePool(), pooled) {
			t.Fatalf("上传中（保活连续 %d 次没有回应）与停下不到 60 秒时不应关闭池连接", failures)
		}
		time.Sleep(time.Until(start.Add(195 * time.Second)))
		synctest.Wait()
		if slices.Contains(conn.livePool(), pooled) {
			t.Fatal("上传停下 60 秒之后应关闭")
		}
		if err := receiveWithin(t, done, time.Second); err == nil {
			t.Fatal("连接被关闭时上传应报错")
		}
	})
}

func TestSSHForwardRestricted(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "ok %s", r.URL.Path)
	}))
	defer backend.Close()
	backendPort := backend.Listener.Addr().(*net.TCPAddr).Port
	node := startTestNode(t, sshtest.Options{ForwardTarget: backend.Listener.Addr().String()})
	conn, err := Dial(context.Background(), node.options(t, backendPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	client := &http.Client{Transport: conn.Transport()}
	response, err := client.Get("http://127.0.0.1:" + strconv.Itoa(backendPort) + "/internal/cluster/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != "ok /internal/cluster/v1/status" {
		t.Fatalf("经转发访问：%d %q", response.StatusCode, body)
	}

	// 别的目标（如节点的 sshd 自己）：permitopen 不放行，开通道被拒绝为 Prohibited
	sshPort := node.server.Addr[strings.LastIndex(node.server.Addr, ":")+1:]
	port, _ := strconv.Atoi(sshPort)
	other, err := Dial(context.Background(), node.options(t, port))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	_, err = other.Transport().DialContext(context.Background(), "tcp", "x:1")
	var openErr *ssh.OpenChannelError
	if !errors.As(err, &openErr) || openErr.Reason != ssh.Prohibited {
		t.Fatalf("别的目标应为 Prohibited，得到 %v", err)
	}
	if strings.Contains(err.Error(), node.server.Addr) {
		t.Fatalf("错误带了节点的地址：%v", err)
	}
	if health := other.Health(); health.InFlight != 0 {
		t.Fatalf("拨号失败后通道数应减回：%+v", health)
	}
}

func TestSSHTransportHTTP1(t *testing.T) {
	var proto atomic.Value
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto.Store(r.Proto)
		io.WriteString(w, "ok")
	}))
	defer backend.Close()
	backendPort := backend.Listener.Addr().(*net.TCPAddr).Port
	node := startTestNode(t, sshtest.Options{ForwardTarget: backend.Listener.Addr().String()})
	conn, err := Dial(context.Background(), node.options(t, backendPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	transport := conn.Transport()
	if transport.ForceAttemptHTTP2 || transport.TLSNextProto == nil || len(transport.TLSNextProto) != 0 {
		t.Fatal("Transport 应只用 HTTP/1.1")
	}
	if transport.Proxy != nil || transport.MaxIdleConnsPerHost != 256 || transport.IdleConnTimeout != 90*time.Second {
		t.Fatalf("Transport 参数：proxy=%v idle=%d timeout=%v", transport.Proxy != nil, transport.MaxIdleConnsPerHost, transport.IdleConnTimeout)
	}
	response, err := (&http.Client{Transport: transport}).Get("http://127.0.0.1:" + strconv.Itoa(backendPort) + "/health")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if response.ProtoMajor != 1 || proto.Load() != "HTTP/1.1" {
		t.Fatalf("协议 %s，节点看到 %v", response.Proto, proto.Load())
	}
	// 空闲的长连接也占一个通道；关掉空闲连接后归零
	if health := conn.Health(); health.InFlight != 1 || health.PoolSize != 2 {
		t.Fatalf("空闲长连接：%+v", health)
	}
	// 连接放回空闲池是 Transport 自己的 goroutine 做的：在期限内反复关空闲连接，直到通道数归零
	for attempt := 0; conn.Health().InFlight != 0; attempt++ {
		if attempt == 500 {
			t.Fatalf("关掉空闲连接后：%+v", conn.Health())
		}
		transport.CloseIdleConnections()
		time.Sleep(10 * time.Millisecond)
	}
}

func TestExecCaptureLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{
			KeepaliveOK: true,
			Forced: func(s *sshtest.Session, original string) int {
				switch original {
				case "status":
					// 写完 65 KiB 还不退出：主控读够上限后要结束它
					s.Stdout.Write(bytes.Repeat([]byte("x"), 65<<10))
					<-s.Done()
					return 0
				case "check-deps":
					io.WriteString(s.Stdout, `{"ctl_version":1}`+"\n")
					return 0
				case "read-admin-token":
					io.WriteString(s.Stderr, "cluster-ctl: 没有管理令牌\n")
					return 66
				}
				return 64
			},
		})
		conn, err := Dial(context.Background(), node.options(t, 2048))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()

		result, err := conn.ExecCapture(context.Background(), VerbStatus, nil, nil, 64<<10)
		if !errors.Is(err, ErrOutputTooLong) || ErrorCategory(err) != "dispatcher" {
			t.Fatalf("65 KiB 的输出应报过长：%v", err)
		}
		if result.Stdout != nil || result.Stderr != nil || result.Exit != 0 {
			t.Fatalf("过长时什么也不返回：%+v", result)
		}
		synctest.Wait()
		if !slices.Contains(node.server.Requests(), "signal KILL") {
			t.Fatalf("过长时应结束命令：%q", node.server.Requests())
		}

		result, err = conn.ExecCapture(context.Background(), VerbCheckDeps, nil, nil, 0)
		if err != nil || result.Exit != 0 || string(result.Stdout) != `{"ctl_version":1}`+"\n" {
			t.Fatalf("正常输出：%+v %v", result, err)
		}
		result, err = conn.ExecCapture(context.Background(), VerbReadAdminToken, nil, nil, 16)
		if err != nil || result.Exit != 66 || len(result.Stdout) != 0 || string(result.Stderr) != "cluster-ctl: 没" {
			t.Fatalf("退出码与截断的 stderr：%+v %q %v", result, result.Stderr, err)
		}
		if _, err := conn.ExecCapture(context.Background(), Verb("pull-account"), nil, nil, 0); err == nil {
			t.Fatal("不认识的命令应在发出前报错")
		}
	})
}

// countingReader 记下被读走的字节数
type countingReader struct {
	r    io.Reader
	read int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += n
	return n, err
}

func TestReadLimitedHoldsAtMostLimitPlusOne(t *testing.T) {
	const limit = 64 << 10
	source := &countingReader{r: bytes.NewReader(bytes.Repeat([]byte("y"), 1<<20))}
	data, err := readLimited(source, limit)
	if !errors.Is(err, ErrOutputTooLong) || data != nil {
		t.Fatalf("过长：%d %v", len(data), err)
	}
	if source.read != limit+1 {
		t.Fatalf("读了 %d 字节，想要恰好 %d", source.read, limit+1)
	}
	for _, size := range []int{0, 1, limit} {
		data, err := readLimited(bytes.NewReader(bytes.Repeat([]byte("z"), size)), limit)
		if err != nil || len(data) != size || cap(data) > limit+1 {
			t.Fatalf("%d 字节：len=%d cap=%d %v", size, len(data), cap(data), err)
		}
	}
}

func TestExecNoPty(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{
			KeepaliveOK: true,
			Forced:      func(*sshtest.Session, string) int { return 0 },
		})
		conn, err := Dial(context.Background(), node.options(t, 2048))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		sum := sha256.Sum256([]byte("bundle"))
		bundle := hex.EncodeToString(sum[:])
		controller := testControllerID(t)
		var want []string
		for verb := range verbArgPatterns {
			var args []string
			switch verb {
			case VerbInstallBundle:
				args = []string{bundle}
			case VerbRevokeSelf:
				args = []string{controller}
			}
			exit, err := conn.Exec(context.Background(), verb, args, strings.NewReader("stdin"), io.Discard, io.Discard)
			if err != nil || exit != 0 {
				t.Fatalf("%s: %d %v", verb, exit, err)
			}
			want = append(want, strings.TrimSpace(string(verb)+" "+strings.Join(args, " ")))
		}
		// 参数不对的在发出前就拒绝：服务器什么也没收到
		for _, bad := range [][]string{{"$(id)"}, {bundle[:63]}, {strings.ToUpper(bundle)}} {
			if _, err := conn.Exec(context.Background(), VerbInstallBundle, bad, nil, nil, nil); err == nil {
				t.Fatalf("参数 %q 应被拒绝", bad)
			}
		}
		if got := node.server.Commands(); !slices.Equal(got, want) {
			t.Fatalf("服务器收到的命令 %q，想要 %q", got, want)
		}
		if got := node.server.Counters.PtyReq.Load(); got != 0 || slices.Contains(node.server.Requests(), "pty-req") {
			t.Fatalf("PtyReq = %d，Requests = %q", got, node.server.Requests())
		}
	})
}

func TestExecCancelStartFamily(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ended atomic.Int64
		node := newBubbleNode(t, 2222, sshtest.Options{
			KeepaliveOK: true,
			Forced: func(s *sshtest.Session, _ string) int {
				<-s.Done()
				ended.Add(1)
				return 0
			},
		})
		conn, err := Dial(context.Background(), node.options(t, 2048))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		cancelDuring := func(verb Verb) {
			t.Helper()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				_, err := conn.Exec(ctx, verb, nil, nil, io.Discard, io.Discard)
				done <- err
			}()
			synctest.Wait()
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("%s 取消后：%v", verb, err)
			}
			synctest.Wait()
		}

		cancelDuring(VerbRestart)
		if got := ended.Load(); got != 1 {
			t.Fatalf("restart 取消后会话应关闭：%d", got)
		}
		if slices.Contains(node.server.Requests(), "signal KILL") {
			t.Fatalf("restart 取消时不应发 KILL：%q", node.server.Requests())
		}

		cancelDuring(VerbStatus)
		if got := ended.Load(); got != 2 {
			t.Fatalf("status 取消后会话应关闭：%d", got)
		}
		if !slices.Contains(node.server.Requests(), "signal KILL") {
			t.Fatalf("status 取消时应发 KILL：%q", node.server.Requests())
		}
	})
}

func TestExecExitStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{
			KeepaliveOK: true,
			Forced: func(s *sshtest.Session, original string) int {
				data, _ := io.ReadAll(s.Stdin)
				fmt.Fprintf(s.Stdout, "%s:%s", original, data)
				io.WriteString(s.Stderr, "warn\n")
				return 65
			},
		})
		conn, err := Dial(context.Background(), node.options(t, 2048))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var stdout, stderr bytes.Buffer
		exit, err := conn.Exec(context.Background(), VerbWriteEnv, nil, strings.NewReader("CLUSTER_MODE=node\n"), &stdout, &stderr)
		if err != nil || exit != 65 || stdout.String() != "write-env:CLUSTER_MODE=node\n" || stderr.String() != "warn\n" {
			t.Fatalf("exit=%d err=%v stdout=%q stderr=%q", exit, err, stdout.String(), stderr.String())
		}
		rtt, err := conn.KeepaliveRTT(context.Background(), 5)
		if err != nil || rtt < 0 {
			t.Fatalf("KeepaliveRTT: %v %v", rtt, err)
		}
		if _, err := conn.KeepaliveRTT(context.Background(), 0); err == nil {
			t.Fatal("往返 0 次应报错")
		}
		conn.Close()
		conn.Close()
		if _, err := conn.Exec(context.Background(), VerbStatus, nil, nil, nil, nil); !errors.Is(err, ErrConnClosed) {
			t.Fatalf("关闭后 Exec：%v", err)
		}
		if health := conn.Health(); health.Connected {
			t.Fatalf("关闭后：%+v", health)
		}
	})
}

func TestKeepaliveRTTSharesSingleFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{})
		watch := &keepaliveWatch{onViolate: node.pipes.closeAll}
		opts := node.options(t, 2048)
		opts.IdleClose = time.Hour
		opts.hooks = watch.hooks()
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		node.server.IgnoreKeepalive.Store(true)
		ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		// 往返测量的请求不回应：期限到时返回错误；同时保活的间隔照常走，不另起 goroutine
		if _, err := conn.KeepaliveRTT(ctx, 3); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("不回应时：%v", err)
		}
		synctest.Wait()
		watch.check(t, "25s")
		if watch.peak.Load() != 1 {
			t.Fatalf("保活 goroutine 最多 %d 个", watch.peak.Load())
		}
		if health := conn.Health(); health.KeepaliveFailures != 2 {
			t.Fatalf("测量的请求在路上时，10s、20s 两次间隔各记一次失败：%+v", health)
		}
		node.server.ResumeKeepalive()
		synctest.Wait()
		if _, err := conn.KeepaliveRTT(context.Background(), 4); err != nil {
			t.Fatal(err)
		}
		if health := conn.Health(); health.KeepaliveFailures != 0 {
			t.Fatalf("有回应后：%+v", health)
		}
	})
}

func TestExecReturnsOnCancelWhenPartitioned(t *testing.T) {
	for _, tc := range []struct {
		name        string
		verb        Verb
		capture     bool
		freezeFirst bool
	}{
		{name: "status 运行中", verb: VerbStatus},
		{name: "restart 运行中", verb: VerbRestart},
		{name: "ExecCapture 运行中", verb: VerbStatus, capture: true},
		{name: "Exec 开会话时", verb: VerbWriteEnv, freezeFirst: true},
		{name: "ExecCapture 开会话时", verb: VerbCheckDeps, capture: true, freezeFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				node := newBubbleNode(t, 2222, sshtest.Options{
					KeepaliveOK: true,
					Forced: func(s *sshtest.Session, _ string) int {
						<-s.Done()
						return 0
					},
				})
				network := &freezer{inner: node.pipes}
				defer node.pipes.closeAll()
				opts := node.options(t, 2048)
				opts.Dialer = network
				opts.KeepaliveInterval = time.Hour // 不测保活（同 TestForwardDialDeadlineWhenPartitioned）
				conn, err := Dial(context.Background(), opts)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				if tc.freezeFirst {
					network.frozen.Store(true)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				start := time.Now()
				done := make(chan error, 1)
				go func() {
					var err error
					if tc.capture {
						_, err = conn.ExecCapture(ctx, tc.verb, nil, nil, 0)
					} else {
						_, err = conn.Exec(ctx, tc.verb, nil, nil, io.Discard, io.Discard)
					}
					done <- err
				}()
				if !tc.freezeFirst {
					// 节点已经在跑命令，之后网络断开：节点收不到 KILL 与关会话，也不会回应
					synctest.Wait()
					network.frozen.Store(true)
				}
				err = receiveWithin(t, done, 10*time.Minute)
				if elapsed := time.Since(start); elapsed != 5*time.Second || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("网络断开后 %v 返回 %v，想要 ctx 的期限（5s）一到就返回", elapsed, err)
				}
			})
		})
	}
}

// blockingWriter 第一次写入时关闭 first 并阻塞到 release 关闭；之后的写入照收
type blockingWriter struct {
	first   chan struct{}
	release chan struct{}

	mu     sync.Mutex
	data   []byte
	writes int
}

func (w *blockingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	n := w.writes
	w.data = append(w.data, p...)
	w.mu.Unlock()
	if n == 1 {
		close(w.first)
		<-w.release
	}
	return len(p), nil
}

func (w *blockingWriter) snapshot() (string, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.data), w.writes
}

func TestExecCancelNoWriteAfterReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stdout := &blockingWriter{first: make(chan struct{}), release: make(chan struct{})}
		node := newBubbleNode(t, 2222, sshtest.Options{
			KeepaliveOK: true,
			Forced: func(s *sshtest.Session, _ string) int {
				io.WriteString(s.Stdout, "a")
				// 主控收到第一段之后再写第二段：第二段留在主控的缓冲里，等第一次写入结束才交给调用方
				<-stdout.first
				io.WriteString(s.Stdout, "b")
				<-s.Done()
				return 0
			},
		})
		conn, err := Dial(context.Background(), node.options(t, 2048))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		ctx, cancel := context.WithCancel(context.Background())
		returned := make(chan error, 1)
		go func() {
			_, err := conn.Exec(ctx, VerbStatus, nil, nil, stdout, io.Discard)
			returned <- err
		}()
		<-stdout.first
		synctest.Wait()

		// 取消时调用方的 writer 正在写：Exec 等这次写入结束才返回
		cancel()
		synctest.Wait()
		select {
		case err := <-returned:
			close(stdout.release)
			t.Fatalf("写入还没结束 Exec 就返回了：%v", err)
		default:
		}
		close(stdout.release)
		if err := <-returned; !errors.Is(err, context.Canceled) {
			t.Fatalf("取消后：%v", err)
		}
		// 返回之后不再写调用方的 writer
		data, writes := stdout.snapshot()
		synctest.Wait()
		if gotData, gotWrites := stdout.snapshot(); gotData != data || gotWrites != writes {
			t.Fatalf("Exec 返回之后又写了：%q（%d 次）→ %q（%d 次）", data, writes, gotData, gotWrites)
		}
		if !strings.HasPrefix(data, "a") {
			t.Fatalf("调用方收到 %q", data)
		}
	})
}

func TestKeepaliveRTTConcurrentClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newBubbleNode(t, 2222, sshtest.Options{KeepaliveOK: true})
		var armed atomic.Bool
		entered := make(chan struct{})
		release := make(chan struct{})
		opts := node.options(t, 2048)
		// 测量的第一个保活请求停在登记 goroutine 之前（keeper.send 的 wg.Add 之前）
		opts.hooks = &connHooks{keepaliveSpawned: func(int32) {
			if armed.CompareAndSwap(true, false) {
				close(entered)
				<-release
			}
		}}
		conn, err := Dial(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		armed.Store(true)
		measured := make(chan error, 1)
		go func() {
			_, err := conn.KeepaliveRTT(context.Background(), 3)
			measured <- err
		}()
		<-entered

		// 测量进行中 Close：Close 要等这次测量结束（否则 send 的 wg.Add 发生在 Close 的 Wait 之后，违反 WaitGroup 的约定）
		closed := make(chan struct{})
		go func() {
			conn.Close()
			close(closed)
		}()
		synctest.Wait()
		closedEarly := false
		select {
		case <-closed:
			closedEarly = true
		default:
		}
		close(release)
		<-closed
		if closedEarly {
			t.Fatal("Close 在进行中的 KeepaliveRTT 结束之前就返回了")
		}
		select {
		case err := <-measured:
			if err == nil {
				t.Fatal("连接关闭后测量应报错")
			}
		default:
			t.Fatal("Close 返回时 KeepaliveRTT 还没有返回")
		}
		if got := conn.controlLink(); got != nil && got.keeper.senders.Load() != 0 {
			t.Fatalf("Close 之后还有 %d 个保活 goroutine", got.keeper.senders.Load())
		}

		// 反复并发：几个 goroutine 测量的同时 Close（-race 下检查 WaitGroup 的用法）
		for range 50 {
			conn, err := Dial(context.Background(), node.options(t, 2048))
			if err != nil {
				t.Fatal(err)
			}
			var group sync.WaitGroup
			for range 4 {
				group.Go(func() { conn.KeepaliveRTT(context.Background(), 5) })
			}
			group.Go(func() { conn.Close() })
			group.Wait()
			conn.Close()
		}
	})
}

func TestConnOptionsValidation(t *testing.T) {
	key := newTestKey(t)
	callback := func(string, net.Addr, ssh.PublicKey) error { return ErrHostKeyUnknown }
	good := ConnOptions{Addr: "127.0.0.1:22", User: testNodeUser, Signer: key.Signer, HostKeys: callback,
		HostKeyAlgorithms: HostKeyAlgorithmsFor(ssh.KeyAlgoED25519), NodePort: 2048}
	opts, err := good.withDefaults()
	if err != nil {
		t.Fatal(err)
	}
	if opts.PoolMin != 2 || opts.PoolMax != 8 || opts.PerConnChannels != 400 || opts.KeepaliveInterval != 10*time.Second ||
		opts.SuspectAfter != 3 || opts.IdleClose != 60*time.Second || opts.Dialer == nil {
		t.Fatalf("默认值：%+v", opts)
	}
	for name, mutate := range map[string]func(*ConnOptions){
		"addr":       func(o *ConnOptions) { o.Addr = "" },
		"user":       func(o *ConnOptions) { o.User = "" },
		"signer":     func(o *ConnOptions) { o.Signer = nil },
		"host keys":  func(o *ConnOptions) { o.HostKeys = nil },
		"algorithms": func(o *ConnOptions) { o.HostKeyAlgorithms = nil },
		"port":       func(o *ConnOptions) { o.NodePort = 70000 },
	} {
		bad := good
		mutate(&bad)
		if _, err := Dial(context.Background(), bad); err == nil {
			t.Fatalf("%s 缺了应报错", name)
		}
	}
}

func TestDialErrorHasNoAddress(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	key := newTestKey(t)
	known := OpenKnownHosts(filepath.Join(t.TempDir(), "known_hosts"))
	callback, err := known.Callback()
	if err != nil {
		t.Fatal(err)
	}
	_, err = Dial(context.Background(), ConnOptions{Addr: addr, User: testNodeUser, Signer: key.Signer, HostKeys: callback,
		HostKeyAlgorithms: HostKeyAlgorithmsFor(ssh.KeyAlgoED25519), NodePort: 2048})
	if err == nil || strings.Contains(err.Error(), addr) || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("连接失败的错误不应带地址：%v", err)
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) {
		t.Fatalf("去掉地址后仍应能取到原来的错误：%v", err)
	}
	if _, err := ProbeHostKey(context.Background(), &net.Dialer{}, addr, 5*time.Second); err == nil || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("探测失败的错误不应带地址：%v", err)
	}
}
