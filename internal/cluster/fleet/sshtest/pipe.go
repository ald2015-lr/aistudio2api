package sshtest

import (
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// pipeBufferSize 为每个方向的缓冲：x/crypto/ssh 的两端都先写版本行再读（transport.go 的 exchangeVersions），不带缓冲的 net.Pipe
// 会互相等死；64 KiB 够一次握手与一个通道窗口里的数据
const pipeBufferSize = 64 << 10

// pipePorts 为 Pipe 客户端一侧的本地端口（只用于显示，按调用次数递增）
var pipePorts atomic.Int32

func init() { pipePorts.Store(40000) }

// Pipe 返回一对带缓冲的内存连接（每个方向 64 KiB）。阻塞只发生在 Pipe 自己建的通道上，在 synctest 气泡里建好的 Pipe 阻塞时是
// 持久阻塞（气泡的时钟可以前进）；读写期限用气泡的计时器（time.AfterFunc）。LocalAddr、RemoteAddr 为 *net.TCPAddr：服务端一侧
// 是 127.0.0.1:<port>，客户端一侧是 127.0.0.1 加一个递增的端口（严格的 knownhosts 回调要用 net.SplitHostPort 拆出端口）。
// 不能用 net.Pipe（不带缓冲，SSH 版本交换会卡死），也不能在气泡里用回环套接字（网络读写不是持久阻塞，气泡的时钟不会走）
func Pipe(port int) (client, server net.Conn) {
	serverAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
	clientAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(pipePorts.Add(1))}
	toServer := newPipeBuffer()
	toClient := newPipeBuffer()
	clientConn := &pipeConn{in: toClient, out: toServer, local: clientAddr, remote: serverAddr, closed: make(chan struct{})}
	serverConn := &pipeConn{in: toServer, out: toClient, local: serverAddr, remote: clientAddr, closed: make(chan struct{})}
	clientConn.readDeadline.done = make(chan struct{})
	clientConn.writeDeadline.done = make(chan struct{})
	serverConn.readDeadline.done = make(chan struct{})
	serverConn.writeDeadline.done = make(chan struct{})
	return clientConn, serverConn
}

// pipeBuffer 为一个方向的缓冲：写端追加、读端取走
type pipeBuffer struct {
	mu   sync.Mutex
	data []byte
	// eof 为写端已关闭（读完剩下的数据后读到 io.EOF），broken 为读端已关闭（写入报错）
	eof, broken bool
	// readable、writable 容量 1：有新数据（或写端关闭）、有空位（或读端关闭）时各放一个信号
	readable, writable chan struct{}
}

func newPipeBuffer() *pipeBuffer {
	return &pipeBuffer{readable: make(chan struct{}, 1), writable: make(chan struct{}, 1)}
}

// signal 放一个信号（已经有一个时不再放）
func signal(channel chan struct{}) {
	select {
	case channel <- struct{}{}:
	default:
	}
}

// pipeDeadline 为一个方向的期限：done 关闭表示期限已过
type pipeDeadline struct {
	mu    sync.Mutex
	timer *time.Timer
	gen   uint64
	done  chan struct{}
}

// set 设定期限：零值为不限；已过的时刻立即生效。旧的计时器作废（gen 防止作废的回调关掉新的通道）
func (deadline *pipeDeadline) set(at time.Time) {
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	deadline.gen++
	if deadline.timer != nil {
		deadline.timer.Stop()
		deadline.timer = nil
	}
	select {
	case <-deadline.done:
		deadline.done = make(chan struct{})
	default:
	}
	if at.IsZero() {
		return
	}
	wait := time.Until(at)
	if wait <= 0 {
		close(deadline.done)
		return
	}
	gen, done := deadline.gen, deadline.done
	deadline.timer = time.AfterFunc(wait, func() {
		deadline.mu.Lock()
		defer deadline.mu.Unlock()
		if deadline.gen == gen {
			close(done)
		}
	})
}

// wait 返回当前期限的通道
func (deadline *pipeDeadline) wait() <-chan struct{} {
	deadline.mu.Lock()
	defer deadline.mu.Unlock()
	return deadline.done
}

// pipeConn 为 Pipe 的一端
type pipeConn struct {
	in, out       *pipeBuffer
	local, remote net.Addr
	readDeadline  pipeDeadline
	writeDeadline pipeDeadline
	closeOnce     sync.Once
	closed        chan struct{}
}

func (conn *pipeConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		select {
		case <-conn.closed:
			return 0, net.ErrClosed
		default:
		}
		buffer := conn.in
		buffer.mu.Lock()
		if len(buffer.data) > 0 {
			n := copy(p, buffer.data)
			buffer.data = buffer.data[n:]
			if len(buffer.data) == 0 {
				buffer.data = nil
			}
			buffer.mu.Unlock()
			signal(buffer.writable)
			return n, nil
		}
		eof := buffer.eof
		buffer.mu.Unlock()
		if eof {
			return 0, io.EOF
		}
		select {
		case <-buffer.readable:
		case <-conn.closed:
			return 0, net.ErrClosed
		case <-conn.readDeadline.wait():
			return 0, os.ErrDeadlineExceeded
		}
	}
}

func (conn *pipeConn) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		select {
		case <-conn.closed:
			return written, net.ErrClosed
		default:
		}
		buffer := conn.out
		buffer.mu.Lock()
		if buffer.broken {
			buffer.mu.Unlock()
			return written, io.ErrClosedPipe
		}
		if space := pipeBufferSize - len(buffer.data); space > 0 {
			n := min(space, len(p)-written)
			buffer.data = append(buffer.data, p[written:written+n]...)
			written += n
			buffer.mu.Unlock()
			signal(buffer.readable)
			continue
		}
		buffer.mu.Unlock()
		select {
		case <-buffer.writable:
		case <-conn.closed:
			return written, net.ErrClosed
		case <-conn.writeDeadline.wait():
			return written, os.ErrDeadlineExceeded
		}
	}
	return written, nil
}

// Close 关闭这一端：对端读完剩下的数据后读到 io.EOF，对端再写报错；本端阻塞中的读写立即返回
func (conn *pipeConn) Close() error {
	conn.closeOnce.Do(func() {
		close(conn.closed)
		conn.out.mu.Lock()
		conn.out.eof = true
		conn.out.mu.Unlock()
		signal(conn.out.readable)
		conn.in.mu.Lock()
		conn.in.broken = true
		conn.in.mu.Unlock()
		signal(conn.in.writable)
	})
	return nil
}

func (conn *pipeConn) LocalAddr() net.Addr  { return conn.local }
func (conn *pipeConn) RemoteAddr() net.Addr { return conn.remote }

func (conn *pipeConn) SetDeadline(at time.Time) error {
	conn.readDeadline.set(at)
	conn.writeDeadline.set(at)
	return nil
}

func (conn *pipeConn) SetReadDeadline(at time.Time) error {
	conn.readDeadline.set(at)
	return nil
}

func (conn *pipeConn) SetWriteDeadline(at time.Time) error {
	conn.writeDeadline.set(at)
	return nil
}
