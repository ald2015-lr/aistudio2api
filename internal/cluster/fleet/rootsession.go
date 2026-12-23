package fleet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"golang.org/x/crypto/ssh"
)

// 装机时的 root 会话（装机第 2–4 步，§0.9 第 1、5 项）：用户给的 root 或 sudo 密码只在这里出现，经 x/crypto/ssh 的密码回调与
// 键盘交互的回答、或 sudo -S 的 stdin 交出去，从不进命令行、日志与错误；会话从不请求 PTY（PTY 会回显密码行）。主机密钥一律
// 严格比对（与登记的算法），没有放宽的开关。密码（*cluster.SecretBytes）由调用方持有并负责 Wipe

// DefaultNodeUser 为节点上运行程序、装主控密钥的用户（日常连接与 VerifyKey 都以它登录）
const DefaultNodeUser = "aistudio"

// SudoMode 为 root 会话取得 root 的方式
type SudoMode int

const (
	// SudoNone 为以 root 登录（脚本直接交给 bash -s）
	SudoNone SudoMode = iota
	// SudoNoPassword 为免密 sudo（sudo -n bash -s，从不发密码行）
	SudoNoPassword
	// SudoPassword 为要密码的 sudo（D56 的包装：密码行由 sudo 读走，sudo 没问时由包装读掉丢弃，从不交给 bash）
	SudoPassword
)

// String 返回 SudoMode 的名字（日志与测试用）
func (mode SudoMode) String() string {
	switch mode {
	case SudoNone:
		return "root"
	case SudoNoPassword:
		return "sudo-nopasswd"
	case SudoPassword:
		return "sudo-password"
	}
	return fmt.Sprintf("SudoMode(%d)", int(mode))
}

var (
	// ErrAuthFailed 为密码不对（服务器收到了密码，没有通过；包括认证失败次数到了上限、服务器断开）；错误的全文只有这几个字
	ErrAuthFailed = errors.New("认证失败")
	// ErrPasswordLoginRefused 为服务器不接受密码登录：既不提供密码也不提供键盘交互，或者键盘交互问的不是密码、问了不止一轮，
	// 或者收下了密码还要别的认证（验证码、公钥）
	ErrPasswordLoginRefused = errors.New("服务器不接受密码登录")
	// ErrSudoRefused 为非 root 用户取不到 root：sudo 要密码而密码不对，或者这个用户不能用 sudo
	ErrSudoRefused = errors.New("sudo 密码不对或这个用户不能用 sudo")
	// ErrClientIP 为读不出主控在节点上看到的地址（SSH_CONNECTION 的第一段不是 IP，D58）
	ErrClientIP = errors.New("读不出主控在节点看到的地址")
	// errKeyboardRefused 为键盘交互问了不答的问题（不是密码、回显、或第二轮）：中止认证
	errKeyboardRefused = errors.New("键盘交互问的不是密码")
)

const (
	// clientIPScript 以登录用户执行（sudo 的 env_reset 会去掉 SSH_CONNECTION，D58）：输出 SSH_CONNECTION 的第一段
	clientIPScript = `printf '%s\n' "${SSH_CONNECTION%% *}"` + "\n"
	// sudoProbeCommand 为探测免密 sudo 的命令：与之后执行脚本时的形状相同（sudo 执行 bash，D56），不要密码就成功
	sudoProbeCommand = "sudo -n -- bash -c 'exit 0'"
	// sudoWrapperScript 为要密码的 sudo 交给 bash -c 的包装（$0 为每次随机的串）：读一行，不是随机串时再读一行，必须是随机串，
	// 然后 exec bash -s 读脚本。sudo 读走了密码行时第一行就是随机串；sudo 没问密码（sudoers 放行了这条命令）时密码行在这里被读进
	// 变量后丢弃，从不当作命令执行（D56）。读不到或对不上时以 97 退出，什么也不执行
	sudoWrapperScript = `IFS= read -r l || exit 97; if [ "$l" != "$0" ]; then IFS= read -r l || exit 97; [ "$l" = "$0" ] || exit 97; fi; unset l; exec bash -s`
	// sudoWrapperExit 为包装对不上随机串时的退出码
	sudoWrapperExit = 97
	// nonceBytes 为随机串的字节数（16 位小写十六进制；不是秘密）
	nonceBytes = 8
)

// passwordPromptPattern 为键盘交互里像“密码”的提示（只答这种、且不回显的）
var passwordPromptPattern = regexp.MustCompile(`(?i)password|密码`)

// RootSession 为以 root（或经 sudo）在节点上执行脚本的 SSH 会话：DialRoot 建立，Run 执行脚本，Close 关闭
type RootSession struct {
	client   *ssh.Client
	user     string
	mode     SudoMode
	secret   *cluster.SecretBytes
	clientIP string
	keeper   *keeper
	// wg 为保活往返测量的 goroutine
	wg sync.WaitGroup

	mu     sync.Mutex
	closed bool
}

// DialRoot 用密码（键盘交互作为退路：只答一轮、只答不回显且像“密码”的提示）登录，主机密钥严格比对（KnownHosts.Callback 与登记的
// 算法）；[rev] 登录后先以登录用户跑 bash -s 读出 SSH_CONNECTION 的第一段（ClientIP，须是 IP，D58）；非 root 再试
// sudo -n -- bash -c 'exit 0'，不行再用 D56 的包装（空脚本）验证密码。认证失败的错误只写“认证失败”或“服务器不接受密码登录”
// （ErrAuthFailed、ErrPasswordLoginRefused）；主机密钥变了、没有登记为 ErrHostKeyChanged、ErrHostKeyUnknown；sudo 不通过为
// ErrSudoRefused；读不出地址为 ErrClientIP。ctx 限制登录与探测（之后的 Run 各有各的 ctx）。错误不带节点的地址与密码
func DialRoot(ctx context.Context, dialer Dialer, addr, user string, secret *cluster.SecretBytes, hostKeys ssh.HostKeyCallback,
	algorithms []string) (*RootSession, error) {
	switch {
	case dialer == nil:
		return nil, errors.New("登录参数缺少拨号器")
	case secret.Empty():
		return nil, errors.New("登录参数缺少密码")
	case hostKeys == nil:
		return nil, errors.New("登录参数缺少主机密钥校验")
	case len(algorithms) == 0:
		return nil, errors.New("登录参数缺少登记的主机密钥算法")
	}
	if err := cluster.ValidateLoginUser(user); err != nil {
		return nil, err
	}
	raw, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, withoutAddr(fmt.Errorf("连接节点: %w", err), addr)
	}
	// 登录与探测的期限与取消都经 ctx：到时关闭连接（之后的会话随之失败）
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	auth := &rootAuth{secret: secret}
	var hostKeyAccepted atomic.Bool
	config := &ssh.ClientConfig{
		User:         user,
		Auth:         []ssh.AuthMethod{ssh.PasswordCallback(auth.password), ssh.KeyboardInteractive(auth.keyboard)},
		AuthCallback: auth.progress,
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if err := hostKeys(hostname, remote, key); err != nil {
				return err
			}
			hostKeyAccepted.Store(true)
			return nil
		},
		HostKeyAlgorithms: algorithms,
	}
	conn, channels, requests, err := ssh.NewClientConn(raw, addr, config)
	if err != nil {
		stop()
		raw.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("登录节点: %w", ctxErr)
		}
		return nil, auth.classify(err, hostKeyAccepted.Load(), addr)
	}
	client := ssh.NewClient(conn, channels, requests)
	session := &RootSession{client: client, user: user, secret: secret}
	session.keeper = newKeeper(client, &session.wg, nil)
	err = session.login(ctx)
	if !stop() && err == nil {
		// ctx 在探测之后、返回之前结束：连接已被关闭
		err = ctx.Err()
	}
	if err != nil {
		session.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("登录节点: %w", ctxErr)
		}
		return nil, err
	}
	return session, nil
}

// rootAuth 为一次登录的认证回调（x/crypto 在握手的 goroutine 里依次调用）：记下密码有没有发出、有没有被服务器部分接受、键盘交互
// 答了没有、拒绝了没有，失败时据此给出“认证失败”或“服务器不接受密码登录”
type rootAuth struct {
	secret *cluster.SecretBytes

	mu            sync.Mutex
	passwordTried bool
	// passwordAccepted 为服务器收下了密码却只算部分成功（还要验证码、公钥等别的认证，如 AuthenticationMethods
	// password,keyboard-interactive）
	passwordAccepted bool
	keyboardAnswered bool
	keyboardRefused  bool
}

// progress 为每次认证尝试之后、选下一种方法之前的回调（ClientConfig.AuthCallback）：部分成功的方法里有 password 或
// keyboard-interactive 时记下密码已被收下（这两种方法交出去的都只有密码）；返回 nil, nil，照常从 Auth 里选下一种
func (a *rootAuth) progress(ctx *ssh.ClientAuthContext) (ssh.AuthMethod, error) {
	if slices.ContainsFunc(ctx.PartialSuccessMethods, func(method string) bool {
		return method == "password" || method == "keyboard-interactive"
	}) {
		a.mu.Lock()
		a.passwordAccepted = true
		a.mu.Unlock()
	}
	return nil, nil
}

// password 为密码认证的回调：把密码作为字符串交给 x/crypto（这个字符串无法清零，§0.9 第 1 项）
func (a *rootAuth) password() (string, error) {
	a.mu.Lock()
	a.passwordTried = true
	a.mu.Unlock()
	var password string
	err := cluster.SecretString(a.secret, func(text string) error {
		password = text
		return nil
	})
	return password, err
}

// keyboard 为键盘交互的回调：没有问题的一轮（只有说明）不答；只答一轮，而且这一轮的每个问题都必须像“密码”、不回显，否则中止
func (a *rootAuth) keyboard(_, _ string, questions []string, echos []bool) ([]string, error) {
	if len(questions) == 0 {
		return nil, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.keyboardAnswered {
		a.keyboardRefused = true
		return nil, errKeyboardRefused
	}
	for index, question := range questions {
		if index >= len(echos) || echos[index] || !passwordPromptPattern.MatchString(question) {
			a.keyboardRefused = true
			return nil, errKeyboardRefused
		}
	}
	answers := make([]string, len(questions))
	err := cluster.SecretString(a.secret, func(text string) error {
		for index := range answers {
			answers[index] = text
		}
		return nil
	})
	a.keyboardAnswered = true
	return answers, err
}

// keyboardNotAsked 为 x/crypto 在服务器一个问题都没问就拒绝键盘交互时的错误文本（等提问 60、收到认证失败 51；错误类型没有导出，只能看
// 文本）：sshd 开着 KbdInteractiveAuthentication、没有 PAM（UsePAM no）等能提问的后端时就是这样。键盘交互排在最后，握手报的就是它而
// 不是 unable to authenticate
const keyboardNotAsked = "ssh: unexpected message type 51 (expected 60)"

// classify 把握手的错误归类：主机密钥的哨兵错误照传；主机密钥通过之后认证没有通过（x/crypto 报 unable to authenticate、键盘
// 交互被拒答、服务器没有提问就拒绝键盘交互，或者密码发出之后服务器主动断开：认证失败次数到了 MaxAuthTries）时，密码被部分接受
// （服务器还要验证码、公钥等）为“服务器不接受密码登录”，否则密码发出过（密码认证试过，或键盘交互答过且没有拒绝过问题）为
// “认证失败”，再否则为“服务器不接受密码登录”；其余（主机密钥之前的错误、连接被重置或断开等网络问题）去掉地址照原样返回（类别为空）
func (a *rootAuth) classify(err error, hostKeyAccepted bool, addr string) error {
	switch {
	case errors.Is(err, ErrHostKeyChanged):
		return fmt.Errorf("登录节点: %w", ErrHostKeyChanged)
	case errors.Is(err, ErrHostKeyUnknown):
		return fmt.Errorf("登录节点: %w", ErrHostKeyUnknown)
	case !hostKeyAccepted:
		return withoutAddr(fmt.Errorf("登录节点: %w", err), addr)
	}
	text := err.Error()
	refused := errors.Is(err, errKeyboardRefused) || strings.Contains(text, "unable to authenticate") ||
		strings.Contains(text, keyboardNotAsked)
	// 服务器发来的断开消息（x/crypto 的 disconnectMsg 没有导出，只能看文本）；连接被重置、读到 EOF 不算
	disconnected := strings.Contains(text, "ssh: disconnect, reason ")
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case !refused && !(disconnected && (a.passwordTried || a.keyboardAnswered)):
		return withoutAddr(fmt.Errorf("登录节点: %w", err), addr)
	case a.passwordAccepted:
		return ErrPasswordLoginRefused
	case a.passwordTried:
		return ErrAuthFailed
	case a.keyboardRefused:
		return ErrPasswordLoginRefused
	case a.keyboardAnswered:
		return ErrAuthFailed
	}
	return ErrPasswordLoginRefused
}

// login 为登录后的探测：先以登录用户读出主控的地址（D58），非 root 再定 sudo 的方式（D56）
func (s *RootSession) login(ctx context.Context) error {
	var out cappedBuffer
	out.limit = DefaultCaptureLimit
	exit, err := s.exec(ctx, "bash -s", []byte(clientIPScript), &out, io.Discard)
	if err != nil {
		return err
	}
	ip := strings.TrimSuffix(string(out.bytes()), "\n")
	if exit != 0 || !ipLiteralPattern.MatchString(ip) || net.ParseIP(ip) == nil {
		return ErrClientIP
	}
	s.clientIP = ip
	if s.user == "root" {
		s.mode = SudoNone
		return nil
	}
	exit, err = s.exec(ctx, sudoProbeCommand, nil, io.Discard, io.Discard)
	if err != nil {
		return err
	}
	if exit == 0 {
		s.mode = SudoNoPassword
		return nil
	}
	s.mode = SudoPassword
	exit, err = s.Run(ctx, nil, io.Discard, io.Discard)
	if err != nil {
		return err
	}
	if exit != 0 {
		return ErrSudoRefused
	}
	return nil
}

// ClientIP 返回登录时以登录用户读出的、主控在节点上看到的地址（D58：渲染进预检、防火墙规则与主控密钥的 from=）
func (s *RootSession) ClientIP() string { return s.clientIP }

// Mode 返回取得 root 的方式
func (s *RootSession) Mode() SudoMode { return s.mode }

// sudoCommandLine 返回以 root 执行 stdin 上的脚本的命令行：root 为 bash -s，免密 sudo 为 sudo -n bash -s，要密码的 sudo 为
// D56 的包装 sudo -k -S -p <空提示> -- bash -c <包装> <随机串>（包装与随机串都写成单引号字符串；stdin 依次为密码行、随机串行、脚本）
func sudoCommandLine(mode SudoMode, nonce string) string {
	switch mode {
	case SudoNoPassword:
		return "sudo -n bash -s"
	case SudoPassword:
		return "sudo -k -S -p '' -- bash -c " + shellQuote(sudoWrapperScript) + " " + shellQuote(nonce)
	}
	return "bash -s"
}

// newNonce 返回 16 位小写十六进制的随机串（每次执行一个；不是秘密）
func newNonce() (string, error) {
	buffer := make([]byte, nonceBytes)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("生成随机串: %w", err)
	}
	return hex.EncodeToString(buffer), nil
}

// Run 以 root 执行脚本（stdin）：root 为 bash -s；免密 sudo 为 sudo -n bash -s；[rev] 要密码的为 D56 的包装
// sudo -k -S -p <空提示> -- bash -c <读掉一行或两行直到等于 $0，再 exec bash -s> <随机串>，stdin 依次为密码行、随机串行、脚本。从不
// 请求 PTY。stdout、stderr 流式写给调用方；返回脚本的退出码（要密码的 sudo 不通过时为 sudo 的退出码，对不上随机串时为 97）。
// stdin 的内容在返回之前就复制好了（密码行从 SecretBytes 取出一次，写完即清零），返回之后不再用 script 与密码；ctx 结束时关闭
// 会话（不发信号）并立即返回 ctx 的错误，此时节点上的脚本可能还在运行；返回之后不再写 stdout、stderr
func (s *RootSession) Run(ctx context.Context, script []byte, stdout, stderr io.Writer) (exit int, err error) {
	nonce := ""
	var secretLine lineCapture
	if s.mode == SudoPassword {
		if nonce, err = newNonce(); err != nil {
			return -1, err
		}
		if err := cluster.WriteSecretLine(s.secret, &secretLine); err != nil {
			cluster.ZeroBytes(secretLine.line)
			return -1, err
		}
	}
	size := len(secretLine.line) + len(script)
	if nonce != "" {
		size += len(nonce) + 1
	}
	// 一次分配够：追加时不会换底层数组，留下没清零的密码副本
	input := make([]byte, 0, size)
	input = append(input, secretLine.line...)
	cluster.ZeroBytes(secretLine.line)
	if nonce != "" {
		input = append(append(input, nonce...), '\n')
	}
	input = append(input, script...)
	return s.exec(ctx, sudoCommandLine(s.mode, nonce), input, stdout, stderr)
}

// lineCapture 收下 WriteSecretLine 写出的一行（一次 Write）
type lineCapture struct{ line []byte }

func (c *lineCapture) Write(p []byte) (int, error) {
	c.line = append(c.line, p...)
	return len(p), nil
}

// exec 在一个新会话里执行 command（从不请求 PTY）：input 在另一个 goroutine 里写进 stdin，写完（或节点不再读、会话关闭）就把
// input 清零并关闭 stdin；返回退出码。ctx 结束时关闭会话并立即返回 ctx 的错误
func (s *RootSession) exec(ctx context.Context, command string, input []byte, stdout, stderr io.Writer) (int, error) {
	defer func() {
		if input != nil {
			cluster.ZeroBytes(input)
		}
	}()
	session, err := s.openSession(ctx)
	if err != nil {
		return -1, err
	}
	defer session.Close()
	gate := newSessionGate()
	defer gate.shut()
	stdin, err := session.StdinPipe()
	if err != nil {
		return -1, fmt.Errorf("在节点上打开会话: %w", err)
	}
	session.Stdout = gate.writer(stdout)
	session.Stderr = gate.writer(stderr)
	if err := session.Start(command); err != nil {
		return -1, fmt.Errorf("在节点上执行命令: %w", err)
	}
	// 写 stdin 的 goroutine 接管 input（之后由它清零）：不等它，它在写完、节点不再读或会话关闭（返回时 defer 关闭）时结束
	feed := input
	input = nil
	go func() {
		// 节点提前结束、不再读 stdin 时写入报错：剩下的不必再写
		_, _ = stdin.Write(feed)
		cluster.ZeroBytes(feed)
		stdin.Close()
	}()
	done := make(chan error, 1)
	go func() { done <- session.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		session.Close()
		return -1, fmt.Errorf("在节点上执行命令: %w", ctx.Err())
	}
	if err == nil {
		return 0, nil
	}
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitStatus(), nil
	}
	var missing *ssh.ExitMissingError
	if errors.As(err, &missing) {
		return -1, errors.New("节点上的命令没有返回退出码（会话断开）")
	}
	return -1, fmt.Errorf("在节点上执行命令: %w", err)
}

// openSession 开一个新会话。等节点确认时也看 ctx（x/crypto 的 NewSession 不收 ctx）：ctx 先结束时返回 ctx 的错误，迟到的会话
// 由开会话的 goroutine 关掉
func (s *RootSession) openSession(ctx context.Context) (*ssh.Session, error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, ErrConnClosed
	}
	type opened struct {
		session *ssh.Session
		err     error
	}
	result := make(chan opened)
	go func() {
		session, err := s.client.NewSession()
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
			return nil, fmt.Errorf("在节点上打开会话: %w", got.err)
		}
		return got.session, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("在节点上打开会话: %w", ctx.Err())
	}
}

// KeepaliveRTT 在这条连接上做 n 次保活往返，返回往返时间的中位数（预检的 RTT：10 次，中位数超过 50 ms 时警告）
func (s *RootSession) KeepaliveRTT(ctx context.Context, n int) (time.Duration, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return 0, ErrConnClosed
	}
	// 在 s.mu 之内登记：Close 的 Wait 等这次测量结束（keeper.send 的 wg.Add 总在计数大于 0 时发生）
	s.wg.Add(1)
	s.mu.Unlock()
	defer s.wg.Done()
	return s.keeper.rtt(ctx, n)
}

// Close 关闭连接并等进行中的往返测量结束（可以重复调用）。不清零密码：密码由调用方持有并 Wipe
func (s *RootSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	err := s.client.Close()
	s.wg.Wait()
	return err
}

// VerifyKey 另开一条连接、以 aistudio 与主控密钥登录（严格比对主机密钥），执行分发器的 status 并解析（装机第 5 步）：输出最多读
// DefaultCaptureLimit 个字节（超过时为 ErrOutputTooLong），格式版本必须是 CtlVersion。节点拒绝主控密钥时为 ErrKeyRefused；
// 错误不带节点的地址
func VerifyKey(ctx context.Context, dialer Dialer, addr string, key *ControllerKey, hostKeys ssh.HostKeyCallback,
	algorithms []string) (CtlStatus, error) {
	switch {
	case dialer == nil:
		return CtlStatus{}, errors.New("参数缺少拨号器")
	case key == nil || key.Signer == nil:
		return CtlStatus{}, errors.New("参数缺少主控密钥")
	case hostKeys == nil:
		return CtlStatus{}, errors.New("参数缺少主机密钥校验")
	case len(algorithms) == 0:
		return CtlStatus{}, errors.New("参数缺少登记的主机密钥算法")
	}
	raw, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return CtlStatus{}, withoutAddr(fmt.Errorf("连接节点: %w", err), addr)
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	defer raw.Close()
	status, err := verifyKey(raw, addr, key.Signer, hostKeys, algorithms)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return CtlStatus{}, fmt.Errorf("连接节点: %w", ctxErr)
		}
		return CtlStatus{}, err
	}
	return status, nil
}

// verifyKey 在 raw 上握手（公钥认证）并执行 status
func verifyKey(raw net.Conn, addr string, signer ssh.Signer, hostKeys ssh.HostKeyCallback, algorithms []string) (CtlStatus, error) {
	var hostKeyAccepted atomic.Bool
	config := &ssh.ClientConfig{
		User: DefaultNodeUser,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if err := hostKeys(hostname, remote, key); err != nil {
				return err
			}
			hostKeyAccepted.Store(true)
			return nil
		},
		HostKeyAlgorithms: algorithms,
	}
	conn, channels, requests, err := ssh.NewClientConn(raw, addr, config)
	if err != nil {
		return CtlStatus{}, dialError(err, hostKeyAccepted.Load(), addr)
	}
	client := ssh.NewClient(conn, channels, requests)
	defer client.Close()
	session, err := client.NewSession()
	if err != nil {
		return CtlStatus{}, withoutAddr(fmt.Errorf("在节点上打开会话: %w", err), addr)
	}
	defer session.Close()
	stdout, err := session.StdoutPipe()
	if err != nil {
		return CtlStatus{}, fmt.Errorf("分发器命令 %s: %w", VerbStatus, err)
	}
	line, err := CommandLine(VerbStatus, nil)
	if err != nil {
		return CtlStatus{}, err
	}
	if err := session.Start(line); err != nil {
		return CtlStatus{}, withoutAddr(fmt.Errorf("分发器命令 %s: %w", VerbStatus, err), addr)
	}
	out, err := readLimited(stdout, DefaultCaptureLimit)
	if err != nil {
		return CtlStatus{}, withoutAddr(fmt.Errorf("分发器命令 %s: %w", VerbStatus, err), addr)
	}
	if err := session.Wait(); err != nil {
		var exitErr *ssh.ExitError
		if errors.As(err, &exitErr) {
			return CtlStatus{}, fmt.Errorf("分发器命令 %s 失败（退出码 %d）", VerbStatus, exitErr.ExitStatus())
		}
		return CtlStatus{}, withoutAddr(fmt.Errorf("分发器命令 %s: %w", VerbStatus, err), addr)
	}
	return ParseCtlStatus(out)
}
