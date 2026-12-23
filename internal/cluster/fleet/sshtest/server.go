// Package sshtest 为测试用的进程内 SSH 服务器（只给测试导入，生产代码不导入）：按用户认密码、键盘交互与公钥（可以只提供其中几种，
// 键盘交互可以设成问几轮、问什么，密码对了之后可以再要一种认证，可以设认证失败几次就断开），统计各种认证回调与 pty 请求的次数，
// 公钥会话一律交给 Forced（模拟 authorized_keys 的强制命令；与 OpenSSH 一样拒绝向它发信号），密码会话交给 Shell（默认是模拟
// root 与 sudo 的外壳：root 直接跑 bash，非 root 经假的 sudo），direct-tcpip 只放行 ForwardTarget 一个地址（模拟 permitopen），
// 可以换主机密钥、断开全部连接、不回应保活。只依赖 golang.org/x/crypto/ssh 与标准库，fleet 自己的测试可以导入它而不成环。
//
// 在 synctest 气泡里用 New 建服务器、Pipe 建连接、ServeConn 服务（气泡里不能用回环套接字）；不在气泡里时用 Start 监听 127.0.0.1。
// 不回应保活的开关 IgnoreKeepalive 在 Server 上（Options 按值传递，不能带原子量），ResumeKeepalive 回应攒着的保活请求。
//
// 假的 sudo 模拟真实 sudo 的这些行为：-n 在要密码时失败；-S 从 stdin 逐行读密码（最多 3 次）；nopasswd 时不读密码行（密码行
// 留在 stdin 里交给命令）；env_reset（只留 PATH、HOME、USER、LOGNAME、SHELL、TERM 与 SUDO_*，SSH_CONNECTION 不在了，与 Ubuntu
// 相同）。不模拟：第一次使用的提示、secure_path 之外的路径规则、requiretty、passwd_tries 不是 3、PAM、sudo -l 的输出。这些只在
// 真实机器上核对
package sshtest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
)

// 假 sudo 的模式（User.Sudo）
const (
	// SudoNone 为不能用 sudo
	SudoNone = ""
	// SudoNoPasswd 为任何命令都不要密码
	SudoNoPasswd = "nopasswd"
	// SudoPassword 为任何命令都要密码
	SudoPassword = "password"
	// SudoNoPasswdBashOnly 为 bash 不要密码、其他命令要密码（sudoers 只放行 bash 的情形，D56）
	SudoNoPasswdBashOnly = "nopasswd-bash-only"
)

// User 为一个登录用户
type User struct {
	// Password 为密码登录与键盘交互认的密码；空为不允许密码登录
	Password string
	// AuthorizedKey 为认的公钥：公钥登录的会话一律交给 Options.Forced
	AuthorizedKey ssh.PublicKey
	// Sudo 为假 sudo 的模式（SudoNone、SudoNoPasswd、SudoPassword、SudoNoPasswdBashOnly）
	Sudo string
	// SudoPassword 为假 sudo 认的密码；空为与 Password 相同（不同时模拟“登录密码对、sudo 密码不对”）
	SudoPassword string
}

// sudoPassword 返回假 sudo 认的密码
func (user User) sudoPassword() string {
	if user.SudoPassword != "" {
		return user.SudoPassword
	}
	return user.Password
}

// Options 为服务器的设置
type Options struct {
	// HostKeys 为主机密钥；空时生成一把 ed25519
	HostKeys []ssh.Signer
	// Users 为可以登录的用户
	Users map[string]User
	// Forced 处理公钥会话的 exec（original 为客户端要执行的命令，Session.Env 里另有 SSH_ORIGINAL_COMMAND）；返回退出码。
	// 与 OpenSSH 相同，客户端发来的信号不交给强制命令（只记进 Requests，Session.Signal 为空、Done 不因此关闭）
	Forced func(s *Session, original string) int
	// Shell 处理密码会话的 exec；为 nil 时用默认外壳（root 直接跑 bash，非 root 经假的 sudo，见包说明）
	Shell func(s *Session, command string) int
	// ForwardTarget 为 direct-tcpip 唯一放行的 host:port，其余一律 Prohibited（模拟 permitopen）
	ForwardTarget string
	// EchoStdinToStderr 为真时会话读到的 stdin 原样写进 stderr（哨兵测试：密码行如果进了会话，会出现在输出里）
	EchoStdinToStderr bool
	// OriginalAddr 为会话里 SSH_CONNECTION 的第一段（客户端地址）；空为 127.0.0.1
	OriginalAddr string
	// KeepaliveOK 为真时 keepalive@openssh.com 回 SUCCESS；默认像 OpenSSH 一样回 REQUEST_FAILURE
	KeepaliveOK bool
	// ShellDir 为默认外壳跑 bash 的工作目录；空时用测试的临时目录。euid 为 0 时整个目录交给 65534（见 Bash）
	ShellDir string
	// AuthMethods 为服务器提供的认证方法（"password"、"keyboard-interactive"、"publickey" 的子集）；空为三种都提供
	AuthMethods []string
	// KeyboardRounds 为键盘交互依次问的各轮；空为一轮、一个不回显的 "Password: "。每个问题的回答都等于用户的密码才通过
	KeyboardRounds []KeyboardRound
	// KeyboardNotAsked 为真时提供键盘交互、但一个问题都不问就拒绝（模拟 KbdInteractiveAuthentication yes 加 UsePAM no 的 sshd）
	KeyboardNotAsked bool
	// AfterPassword 为密码对了之后还要的认证（模拟 AuthenticationMethods password,<方法>：密码认证只算部分成功）：
	// "keyboard-interactive" 按 KeyboardRounds 问，"publickey" 只认用户的公钥；空为密码对了就通过
	AfterPassword string
	// MaxAuthTries 为认证失败多少次后断开（与 OpenSSH 的 MaxAuthTries 相同，断开时发 disconnect 消息）；0 为 x/crypto 的默认 6
	MaxAuthTries int
}

// KeyboardRound 为键盘交互的一轮问题
type KeyboardRound struct {
	// Prompts 为问题，Echos 为对应的问题是否回显（缺的按不回显）
	Prompts []string
	Echos   []bool
}

// Counters 为服务器收到的认证尝试与请求的次数
type Counters struct {
	// None、Password、Keyboard、PublicKey 为各认证方法的尝试次数（公钥含只询问不签名的）
	None, Password, Keyboard, PublicKey atomic.Int64
	// PtyReq 为 pty-req 请求的次数（一律拒绝）
	PtyReq atomic.Int64
	// PasswordLineExecuted 为“密码行被 bash 当命令执行”的次数：bash -s 读到的第一行等于该用户的密码
	PasswordLineExecuted atomic.Int64
	// Handshakes 为认证成功的连接数
	Handshakes atomic.Int64
}

// Server 为进程内 SSH 服务器
type Server struct {
	// Addr 为 Start 监听的地址（127.0.0.1:<端口>）；New 建的服务器为空
	Addr string
	// Counters 为认证与请求的次数
	Counters Counters
	// IgnoreKeepalive 为真时 keepalive@openssh.com 不回应（攒着，ResumeKeepalive 时一起回应）
	IgnoreKeepalive atomic.Bool

	t        testing.TB
	opts     Options
	listener net.Listener
	wg       sync.WaitGroup

	mu       sync.Mutex
	users    map[string]User
	hostKeys []ssh.Signer
	conns    map[net.Conn]struct{}
	held     []*ssh.Request
	commands []string
	requests []string
	closed   bool
	shellDir string
}

// New 建一个不监听的服务器（synctest 气泡里经 Pipe 与 ServeConn 用）；t.Cleanup 时关闭
func New(t testing.TB, opts Options) *Server {
	t.Helper()
	server := &Server{t: t, opts: opts, conns: make(map[net.Conn]struct{}), users: make(map[string]User, len(opts.Users))}
	for name, user := range opts.Users {
		server.users[name] = user
	}
	server.hostKeys = append(server.hostKeys, opts.HostKeys...)
	if len(server.hostKeys) == 0 {
		server.hostKeys = []ssh.Signer{NewSigner(t, ssh.KeyAlgoED25519)}
	}
	server.shellDir = opts.ShellDir
	if server.shellDir == "" {
		server.shellDir = t.TempDir()
	}
	t.Cleanup(server.Close)
	return server
}

// Start 建一个服务器并监听 127.0.0.1 的随机端口（Addr）；t.Cleanup 时关闭
func Start(t testing.TB, opts Options) *Server {
	t.Helper()
	server := New(t, opts)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server.listener = listener
	server.Addr = listener.Addr().String()
	server.wg.Add(1)
	go func() {
		defer server.wg.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			server.wg.Add(1)
			go func() {
				defer server.wg.Done()
				server.ServeConn(conn)
			}()
		}
	}()
	return server
}

// NewSigner 生成一把指定类型的主机密钥或用户密钥（ssh-ed25519、ssh-rsa、ecdsa-sha2-nistp256）
func NewSigner(t testing.TB, keyType string) ssh.Signer {
	t.Helper()
	signer, err := newSigner(keyType)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func newSigner(keyType string) (ssh.Signer, error) {
	var key any
	var err error
	switch keyType {
	case ssh.KeyAlgoED25519:
		_, key, err = ed25519.GenerateKey(rand.Reader)
	case ssh.KeyAlgoRSA:
		key, err = rsa.GenerateKey(rand.Reader, 2048)
	case ssh.KeyAlgoECDSA256:
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	default:
		return nil, fmt.Errorf("sshtest: 不支持的密钥类型 %s", keyType)
	}
	if err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(key)
}

// HostKeys 返回当前的主机公钥
func (s *Server) HostKeys() []ssh.PublicKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]ssh.PublicKey, 0, len(s.hostKeys))
	for _, signer := range s.hostKeys {
		keys = append(keys, signer.PublicKey())
	}
	return keys
}

// RotateHostKey 把每一把主机密钥换成同类型的新密钥（之后的连接看到新密钥）
func (s *Server) RotateHostKey() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for index, signer := range s.hostKeys {
		fresh, err := newSigner(signer.PublicKey().Type())
		if err != nil {
			s.t.Errorf("sshtest: 换主机密钥: %v", err)
			return
		}
		s.hostKeys[index] = fresh
	}
}

// DropConnections 断开当前的全部连接（客户端看到连接断开）
func (s *Server) DropConnections() {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.conns))
	for conn := range s.conns {
		conns = append(conns, conn)
	}
	s.mu.Unlock()
	for _, conn := range conns {
		conn.Close()
	}
}

// SetUser 新增或替换一个登录用户（之后的认证按新的设置；如换掉公钥用户的密钥，模拟节点上的密钥行被删）
func (s *Server) SetUser(name string, user User) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.users[name] = user
}

// user 返回登录用户的设置
func (s *Server) user(name string) (User, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	user, ok := s.users[name]
	return user, ok
}

// ResumeKeepalive 恢复回应保活，并回应攒着的保活请求（按 KeepaliveOK）
func (s *Server) ResumeKeepalive() {
	s.mu.Lock()
	s.IgnoreKeepalive.Store(false)
	held := s.held
	s.held = nil
	s.mu.Unlock()
	for _, request := range held {
		request.Reply(s.opts.KeepaliveOK, nil)
	}
}

// Commands 返回收到的 exec 命令（按顺序）
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

// Requests 返回收到的会话请求与全局请求（"pty-req"、"signal KILL"、"env LANG"、"tcpip-forward"、"direct-tcpip <地址> 拒绝" 等）
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func (s *Server) record(request string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, request)
}

// Close 停止监听、断开全部连接并等服务器的 goroutine 结束
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	if s.listener != nil {
		s.listener.Close()
	}
	s.DropConnections()
	s.wg.Wait()
}

// serverConfig 用当前的主机密钥建一份服务端设置（每个连接一份：换密钥只影响之后的连接）
func (s *Server) serverConfig() *ssh.ServerConfig {
	config := &ssh.ServerConfig{
		PasswordCallback: func(meta ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			s.Counters.Password.Add(1)
			user, ok := s.user(meta.User())
			if !ok || user.Password == "" || string(password) != user.Password {
				return nil, errors.New("密码不对")
			}
			switch s.opts.AfterPassword {
			case "keyboard-interactive":
				return nil, &ssh.PartialSuccessError{Next: ssh.ServerAuthCallbacks{KeyboardInteractiveCallback: s.keyboard}}
			case "publickey":
				return nil, &ssh.PartialSuccessError{Next: ssh.ServerAuthCallbacks{PublicKeyCallback: s.publicKey}}
			}
			return &ssh.Permissions{Extensions: map[string]string{"auth": "password"}}, nil
		},
		KeyboardInteractiveCallback: s.keyboard,
		PublicKeyCallback:           s.publicKey,
		AuthLogCallback: func(_ ssh.ConnMetadata, method string, _ error) {
			if method == "none" {
				s.Counters.None.Add(1)
			}
		},
		MaxAuthTries: s.opts.MaxAuthTries,
	}
	if methods := s.opts.AuthMethods; len(methods) > 0 {
		if !slices.Contains(methods, "password") {
			config.PasswordCallback = nil
		}
		if !slices.Contains(methods, "keyboard-interactive") {
			config.KeyboardInteractiveCallback = nil
		}
		if !slices.Contains(methods, "publickey") {
			config.PublicKeyCallback = nil
		}
	}
	s.mu.Lock()
	for _, signer := range s.hostKeys {
		config.AddHostKey(signer)
	}
	s.mu.Unlock()
	return config
}

// keyboard 为键盘交互的认证：按 Options.KeyboardRounds 依次问，每个问题的回答都等于用户的密码才通过；Options.KeyboardNotAsked 时不问就拒绝
func (s *Server) keyboard(meta ssh.ConnMetadata, client ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
	s.Counters.Keyboard.Add(1)
	if s.opts.KeyboardNotAsked {
		return nil, errors.New("没有能提问的认证后端")
	}
	user, ok := s.user(meta.User())
	if !ok || user.Password == "" {
		return nil, errors.New("不允许键盘交互")
	}
	rounds := s.opts.KeyboardRounds
	if len(rounds) == 0 {
		rounds = []KeyboardRound{{Prompts: []string{"Password: "}}}
	}
	for _, round := range rounds {
		echos := make([]bool, len(round.Prompts))
		copy(echos, round.Echos)
		answers, err := client(meta.User(), "", round.Prompts, echos)
		if err != nil {
			return nil, err
		}
		if len(answers) != len(round.Prompts) {
			return nil, errors.New("回答的个数不对")
		}
		for _, answer := range answers {
			if answer != user.Password {
				return nil, errors.New("密码不对")
			}
		}
	}
	return &ssh.Permissions{Extensions: map[string]string{"auth": "password"}}, nil
}

// publicKey 为公钥认证：只认用户的 AuthorizedKey
func (s *Server) publicKey(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	s.Counters.PublicKey.Add(1)
	if user, ok := s.user(meta.User()); ok && user.AuthorizedKey != nil && bytes.Equal(user.AuthorizedKey.Marshal(), key.Marshal()) {
		return &ssh.Permissions{Extensions: map[string]string{"auth": "publickey"}}, nil
	}
	return nil, errors.New("公钥不认")
}

// ServeConn 在 conn 上服务一个 SSH 连接，连接结束才返回（synctest 气泡里经 Pipe 时在气泡里的 goroutine 调用）
func (s *Server) ServeConn(conn net.Conn) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		conn.Close()
		return
	}
	s.conns[conn] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		conn.Close()
	}()
	serverConn, channels, requests, err := ssh.NewServerConn(conn, s.serverConfig())
	if err != nil {
		return
	}
	defer serverConn.Close()
	s.Counters.Handshakes.Add(1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.globalRequests(requests)
	}()
	for newChannel := range channels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.handleChannel(serverConn, conn, newChannel)
		}()
	}
	serverConn.Close()
	wg.Wait()
}

// globalRequests 处理全局请求：保活按 IgnoreKeepalive 与 KeepaliveOK 回应，其余（tcpip-forward 等）一律拒绝
func (s *Server) globalRequests(requests <-chan *ssh.Request) {
	for request := range requests {
		if request.Type == "keepalive@openssh.com" {
			s.mu.Lock()
			if s.IgnoreKeepalive.Load() {
				s.held = append(s.held, request)
				s.mu.Unlock()
				continue
			}
			s.mu.Unlock()
			request.Reply(s.opts.KeepaliveOK, nil)
			continue
		}
		s.record(request.Type)
		if request.WantReply {
			request.Reply(false, nil)
		}
	}
}

func (s *Server) handleChannel(serverConn *ssh.ServerConn, conn net.Conn, newChannel ssh.NewChannel) {
	switch newChannel.ChannelType() {
	case "session":
		s.handleSession(serverConn, conn, newChannel)
	case "direct-tcpip":
		s.handleForward(newChannel)
	default:
		newChannel.Reject(ssh.UnknownChannelType, "unknown channel type")
	}
}

// handleForward 处理 direct-tcpip：只放行 ForwardTarget（真实 TCP 连接），其余 Prohibited
func (s *Server) handleForward(newChannel ssh.NewChannel) {
	var payload struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(newChannel.ExtraData(), &payload); err != nil {
		newChannel.Reject(ssh.ConnectionFailed, "bad payload")
		return
	}
	target := net.JoinHostPort(payload.Host, strconv.FormatUint(uint64(payload.Port), 10))
	if s.opts.ForwardTarget == "" || target != s.opts.ForwardTarget {
		s.record("direct-tcpip " + target + " 拒绝")
		newChannel.Reject(ssh.Prohibited, "administratively prohibited")
		return
	}
	upstream, err := net.Dial("tcp", target)
	if err != nil {
		newChannel.Reject(ssh.ConnectionFailed, "connect failed")
		return
	}
	channel, requests, err := newChannel.Accept()
	if err != nil {
		upstream.Close()
		return
	}
	go ssh.DiscardRequests(requests)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		io.Copy(channel, upstream)
		channel.CloseWrite()
	}()
	go func() {
		defer wg.Done()
		io.Copy(upstream, channel)
		if tcp, ok := upstream.(*net.TCPConn); ok {
			tcp.CloseWrite()
		}
	}()
	wg.Wait()
	channel.Close()
	upstream.Close()
}

// Session 为一个会话：处理函数从 Stdin 读、往 Stdout 与 Stderr 写
type Session struct {
	// User 为登录用户
	User string
	// Stdin、Stdout、Stderr 为会话的三个流
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Env 为会话的环境（KEY=VALUE）：客户端的 env 请求与 SSH_CONNECTION，公钥会话另有 SSH_ORIGINAL_COMMAND
	Env []string
	// Server 为所在的服务器
	Server *Server

	done     chan struct{}
	doneOnce sync.Once
	mu       sync.Mutex
	signal   string
}

// Done 在客户端关闭会话、或向密码会话发来信号时关闭（强制命令会话的信号被拒绝，见 Options.Forced）
func (session *Session) Done() <-chan struct{} { return session.done }

// Signal 返回交给这个会话的最后一个信号名（没有时为空；强制命令会话的信号被拒绝，一直为空）
func (session *Session) Signal() string {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.signal
}

func (session *Session) finish() { session.doneOnce.Do(func() { close(session.done) }) }

// handleSession 处理会话：env 记下、pty-req 计数并拒绝、exec 交给 Forced 或 Shell、signal 记下（密码会话结束 Done；公钥会话
// 与 OpenSSH 的 session_signal_req 一样拒绝：强制命令照常跑，直到会话关闭）
func (s *Server) handleSession(serverConn *ssh.ServerConn, conn net.Conn, newChannel ssh.NewChannel) {
	channel, requests, err := newChannel.Accept()
	if err != nil {
		return
	}
	defer channel.Close()
	session := &Session{User: serverConn.User(), Stdin: channel, Stdout: channel, Stderr: channel.Stderr(), Server: s,
		done: make(chan struct{})}
	if s.opts.EchoStdinToStderr {
		session.Stdin = io.TeeReader(channel, channel.Stderr())
	}
	session.Env = append(session.Env, "SSH_CONNECTION="+s.sshConnection(conn))
	publicKey := serverConn.Permissions != nil && serverConn.Permissions.Extensions["auth"] == "publickey"
	var handlers sync.WaitGroup
	started := false
	for request := range requests {
		switch request.Type {
		case "env":
			var env struct{ Name, Value string }
			if ssh.Unmarshal(request.Payload, &env) == nil && !started {
				s.record("env " + env.Name)
				session.Env = append(session.Env, env.Name+"="+env.Value)
				request.Reply(true, nil)
				continue
			}
			request.Reply(false, nil)
		case "pty-req":
			s.Counters.PtyReq.Add(1)
			s.record("pty-req")
			request.Reply(false, nil)
		case "exec":
			var exec struct{ Command string }
			if started || ssh.Unmarshal(request.Payload, &exec) != nil {
				request.Reply(false, nil)
				continue
			}
			started = true
			s.mu.Lock()
			s.commands = append(s.commands, exec.Command)
			s.mu.Unlock()
			request.Reply(true, nil)
			handler := s.shellHandler()
			if publicKey {
				handler = s.opts.Forced
				session.Env = append(session.Env, "SSH_ORIGINAL_COMMAND="+exec.Command)
			}
			handlers.Add(1)
			go func() {
				defer handlers.Done()
				code := 1
				if handler != nil {
					code = handler(session, exec.Command)
				} else {
					fmt.Fprintln(session.Stderr, "sshtest: 没有处理这个会话的函数")
				}
				channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
				channel.Close()
			}()
		case "signal":
			var signal struct{ Name string }
			if ssh.Unmarshal(request.Payload, &signal) == nil {
				s.record("signal " + signal.Name)
				// OpenSSH 拒绝向强制命令会话发信号（只在日志里记一行），只有密码会话收得到
				if !publicKey {
					session.mu.Lock()
					session.signal = signal.Name
					session.mu.Unlock()
					session.finish()
				}
			}
			if request.WantReply {
				request.Reply(false, nil)
			}
		default:
			s.record(request.Type)
			if request.WantReply {
				request.Reply(false, nil)
			}
		}
	}
	session.finish()
	handlers.Wait()
}

// sshConnection 返回会话的 SSH_CONNECTION：客户端地址 客户端端口 服务端地址 服务端端口
func (s *Server) sshConnection(conn net.Conn) string {
	clientHost, clientPort, _ := net.SplitHostPort(conn.RemoteAddr().String())
	_, serverPort, _ := net.SplitHostPort(conn.LocalAddr().String())
	if s.opts.OriginalAddr != "" {
		clientHost = s.opts.OriginalAddr
	}
	if clientHost == "" {
		clientHost = "127.0.0.1"
	}
	return strings.Join([]string{clientHost, clientPort, "127.0.0.1", serverPort}, " ")
}

func (s *Server) shellHandler() func(*Session, string) int {
	if s.opts.Shell != nil {
		return s.opts.Shell
	}
	return s.defaultShell
}
