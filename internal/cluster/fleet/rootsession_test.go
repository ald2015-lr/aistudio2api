package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
	"golang.org/x/crypto/ssh"
)

// root 会话（规格测试 5.11a–5.11f）：密码登录与键盘交互的退路、严格的主机密钥、以登录用户读出主控的地址、三种取得 root 的方式与
// D56 的 sudo 包装、从不请求 PTY；另有 VerifyKey 与保活往返。服务器为 127.0.0.1 上的 sshtest（假 sudo 模拟 env_reset，bash 在
// euid 为 0 时降权执行），不在 synctest 气泡里（会话里跑真的 bash 进程）

// rootNode 为一台登记好主机密钥的测试服务器
type rootNode struct {
	server     *sshtest.Server
	known      *KnownHosts
	callback   ssh.HostKeyCallback
	algorithms []string
}

// newRootNode 起一台 sshtest 服务器并登记它的主机密钥（与之后连接用的算法）
func newRootNode(t *testing.T, opts sshtest.Options) *rootNode {
	t.Helper()
	sshtest.RequireBash(t, true)
	server := sshtest.Start(t, opts)
	known := OpenKnownHosts(filepath.Join(t.TempDir(), "known_hosts"))
	hostKey := server.HostKeys()[0]
	if err := known.Pin(server.Addr, hostKey); err != nil {
		t.Fatal(err)
	}
	callback, err := known.Callback()
	if err != nil {
		t.Fatal(err)
	}
	return &rootNode{server: server, known: known, callback: callback, algorithms: HostKeyAlgorithmsFor(hostKey.Type())}
}

// dial 以 user 与 password 登录（30 秒期限只防挂死，不断言时长）
func (n *rootNode) dial(t *testing.T, user, password string) (*RootSession, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session, err := DialRoot(ctx, &net.Dialer{}, n.server.Addr, user, testSecret(t, password), n.callback, n.algorithms)
	if err == nil {
		t.Cleanup(func() { session.Close() })
	}
	return session, err
}

// testPassword 返回运行时生成的密码（带空格、引号、分号与 $(…)：要是进了命令行或被 bash 执行，会出现在记录或输出里）
func testPassword(t *testing.T, prefix string) string {
	return prefix + ` pw;$(x)'"` + testControllerID(t)
}

// runRoot 在会话里执行脚本，返回标准输出、标准错误与退出码
func runRoot(t *testing.T, session *RootSession, script string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	exit, err := session.Run(ctx, []byte(script), &stdout, &stderr)
	if err != nil {
		t.Fatalf("Run：%v", err)
	}
	return stdout.String(), stderr.String(), exit
}

// expectNoSecret 核对服务器收到的命令与请求、错误里都没有密码
func expectNoSecret(t *testing.T, server *sshtest.Server, password string, errs ...error) {
	t.Helper()
	for _, text := range append(server.Commands(), server.Requests()...) {
		if strings.Contains(text, password) {
			t.Fatalf("命令或请求里有密码：%q", text)
		}
	}
	for _, err := range errs {
		if err != nil && strings.Contains(err.Error(), password) {
			t.Fatalf("错误里有密码：%v", err)
		}
	}
}

// TestDialRootPassword 服务器只提供密码登录：root 登录成功（不用 sudo），脚本经 bash -s 执行、退出码照传；只发了密码认证
func TestDialRootPassword(t *testing.T) {
	password := testPassword(t, "root")
	node := newRootNode(t, sshtest.Options{AuthMethods: []string{"password"},
		Users: map[string]sshtest.User{"root": {Password: password}}})
	session, err := node.dial(t, "root", password)
	if err != nil {
		t.Fatal(err)
	}
	if session.Mode() != SudoNone || session.ClientIP() != "127.0.0.1" {
		t.Fatalf("方式 %v，地址 %q", session.Mode(), session.ClientIP())
	}
	stdout, _, exit := runRoot(t, session, "echo marker\nexit 3\n")
	if stdout != "marker\n" || exit != 3 {
		t.Fatalf("输出 %q，退出码 %d", stdout, exit)
	}
	counters := &node.server.Counters
	if counters.Password.Load() != 1 || counters.Keyboard.Load() != 0 || counters.PublicKey.Load() != 0 {
		t.Fatalf("认证：密码 %d，键盘交互 %d，公钥 %d", counters.Password.Load(), counters.Keyboard.Load(), counters.PublicKey.Load())
	}
	if commands := node.server.Commands(); !slices.Equal(commands, []string{"bash -s", "bash -s"}) {
		t.Fatalf("命令为 %q", commands)
	}
	expectNoSecret(t, node.server, password)
}

// TestDialRootKeyboardInteractive 服务器只提供键盘交互：答一轮不回显的“密码”提示（英文或中文，前面可以有只带说明的一轮）；
// 第二轮、问的不是密码、回显的提示都不答，错误为“服务器不接受密码登录”；服务器不提问就拒绝、只提供公钥时也是（密码没有发出过）
func TestDialRootKeyboardInteractive(t *testing.T) {
	password := testPassword(t, "kbd")
	users := map[string]sshtest.User{"root": {Password: password}}
	keyboard := []string{"keyboard-interactive"}
	accepted := map[string][]sshtest.KeyboardRound{
		"默认":      nil,
		"中文提示":    {{Prompts: []string{"密码："}}},
		"先有一轮说明":  {{}, {Prompts: []string{"(root@node1) Password: "}}},
		"一轮两个密码框": {{Prompts: []string{"Password: ", "Retype password: "}}},
	}
	for name, rounds := range accepted {
		t.Run(name, func(t *testing.T) {
			node := newRootNode(t, sshtest.Options{AuthMethods: keyboard, KeyboardRounds: rounds, Users: users})
			session, err := node.dial(t, "root", password)
			if err != nil {
				t.Fatal(err)
			}
			if stdout, _, exit := runRoot(t, session, "echo ok\n"); stdout != "ok\n" || exit != 0 {
				t.Fatalf("输出 %q，退出码 %d", stdout, exit)
			}
			if counters := &node.server.Counters; counters.Password.Load() != 0 || counters.Keyboard.Load() != 1 {
				t.Fatalf("认证：密码 %d，键盘交互 %d", counters.Password.Load(), counters.Keyboard.Load())
			}
			expectNoSecret(t, node.server, password)
		})
	}
	refused := map[string]sshtest.Options{
		"第二轮": {AuthMethods: keyboard, KeyboardRounds: []sshtest.KeyboardRound{
			{Prompts: []string{"Password: "}}, {Prompts: []string{"Password: "}}}},
		"问的不是密码": {AuthMethods: keyboard, KeyboardRounds: []sshtest.KeyboardRound{{Prompts: []string{"Verification code: "}}}},
		"回显的提示":  {AuthMethods: keyboard, KeyboardRounds: []sshtest.KeyboardRound{{Prompts: []string{"Password: "}, Echos: []bool{true}}}},
		"密码之外还问别的": {AuthMethods: keyboard, KeyboardRounds: []sshtest.KeyboardRound{
			{Prompts: []string{"Password: ", "Token: "}}}},
		"不提问就拒绝": {AuthMethods: keyboard, KeyboardNotAsked: true},
		"只提供公钥":  {AuthMethods: []string{"publickey"}},
	}
	for name, opts := range refused {
		t.Run(name, func(t *testing.T) {
			opts.Users = users
			node := newRootNode(t, opts)
			session, err := node.dial(t, "root", password)
			if !errors.Is(err, ErrPasswordLoginRefused) || err.Error() != "服务器不接受密码登录" {
				if session != nil {
					session.Close()
				}
				t.Fatalf("错误为 %v", err)
			}
			if node.server.Counters.Password.Load() != 0 || ErrorCategory(err) != CategoryAuthFailed {
				t.Fatalf("发了密码认证（%d）或类别为 %q", node.server.Counters.Password.Load(), ErrorCategory(err))
			}
			expectNoSecret(t, node.server, password, err)
		})
	}
}

// TestDialRootWrongPassword 密码不对：错误全文为“认证失败”（类别 auth_failed），不带密码。服务器同时提供两种方法时两种都试过；
// 认证失败次数到了上限（MaxAuthTries）、服务器发来断开消息时也是“认证失败”；密码不对之后键盘交互问的不是密码（验证码），或者不提问就
// 拒绝（sshd 开着键盘交互、没有 PAM）时，密码已经被拒过，仍是“认证失败”
func TestDialRootWrongPassword(t *testing.T) {
	password, wrong := testPassword(t, "right"), testPassword(t, "wrong")
	verification := []sshtest.KeyboardRound{{Prompts: []string{"Verification code: "}}}
	for _, c := range []struct {
		name               string
		methods            []string
		maxTries           int
		rounds             []sshtest.KeyboardRound
		notAsked           bool
		password, keyboard int64
	}{
		{name: "两种都提供", password: 1, keyboard: 1},
		{name: "只有密码", methods: []string{"password"}, password: 1},
		{name: "只有键盘交互", methods: []string{"keyboard-interactive"}, keyboard: 1},
		{name: "失败一次就断开", maxTries: 1, password: 1},
		{name: "两种各失败一次后断开", maxTries: 2, password: 1, keyboard: 1},
		{name: "只有密码、失败一次就断开", methods: []string{"password"}, maxTries: 1, password: 1},
		{name: "只有键盘交互、失败一次就断开", methods: []string{"keyboard-interactive"}, maxTries: 1, keyboard: 1},
		{name: "密码不对之后键盘交互问验证码", rounds: verification, password: 1, keyboard: 1},
		{name: "密码不对之后键盘交互不提问就拒绝", notAsked: true, password: 1, keyboard: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			node := newRootNode(t, sshtest.Options{AuthMethods: c.methods, MaxAuthTries: c.maxTries, KeyboardRounds: c.rounds,
				KeyboardNotAsked: c.notAsked, Users: map[string]sshtest.User{"root": {Password: password}}})
			session, err := node.dial(t, "root", wrong)
			if err == nil {
				session.Close()
				t.Fatal("密码不对却登录成功")
			}
			if !errors.Is(err, ErrAuthFailed) || err.Error() != "认证失败" || ErrorCategory(err) != CategoryAuthFailed {
				t.Fatalf("错误为 %v", err)
			}
			expectNoSecret(t, node.server, wrong, err)
			counters := &node.server.Counters
			if counters.Handshakes.Load() != 0 {
				t.Fatal("密码不对却有认证成功的连接")
			}
			if counters.Password.Load() != c.password || counters.Keyboard.Load() != c.keyboard {
				t.Fatalf("认证：密码 %d，键盘交互 %d；要 %d、%d", counters.Password.Load(), counters.Keyboard.Load(), c.password,
					c.keyboard)
			}
		})
	}
	// 没有密码时什么也不发
	node := newRootNode(t, sshtest.Options{Users: map[string]sshtest.User{"root": {Password: password}}})
	if _, err := DialRoot(context.Background(), &net.Dialer{}, node.server.Addr, "root", nil, node.callback,
		node.algorithms); err == nil || authCounters(node.server) != 0 {
		t.Fatalf("没有密码时：%v，认证 %d 次", err, authCounters(node.server))
	}
	if _, err := DialRoot(context.Background(), &net.Dialer{}, node.server.Addr, "Root;x", testSecret(t, password), node.callback,
		node.algorithms); err == nil || strings.Contains(err.Error(), "Root;x") || authCounters(node.server) != 0 {
		t.Fatalf("用户名不对时：%v", err)
	}
}

// TestDialRootSecondFactor 密码对了服务器还要别的认证（AuthenticationMethods password,keyboard-interactive 或
// password,publickey：密码认证只算部分成功）：键盘交互问验证码时不答、要公钥时没有，错误都是“服务器不接受密码登录”（不是
// “认证失败”，免得用户以为密码错了反复重试），密码只发了一次；第二步问的是一轮不回显的密码时照答，登录成功
func TestDialRootSecondFactor(t *testing.T) {
	password := testPassword(t, "second")
	users := map[string]sshtest.User{"root": {Password: password}}
	passwordOnly := []string{"password"}
	for name, opts := range map[string]sshtest.Options{
		"再问验证码": {AuthMethods: passwordOnly, AfterPassword: "keyboard-interactive",
			KeyboardRounds: []sshtest.KeyboardRound{{Prompts: []string{"Verification code: "}}}},
		"再问两轮": {AuthMethods: passwordOnly, AfterPassword: "keyboard-interactive",
			KeyboardRounds: []sshtest.KeyboardRound{{Prompts: []string{"Password: "}}, {Prompts: []string{"Password: "}}}},
		"再要键盘交互、不提问就拒绝": {AuthMethods: passwordOnly, AfterPassword: "keyboard-interactive", KeyboardNotAsked: true},
		"再要公钥": {AuthMethods: passwordOnly, AfterPassword: "publickey"},
	} {
		t.Run(name, func(t *testing.T) {
			opts.Users = users
			node := newRootNode(t, opts)
			session, err := node.dial(t, "root", password)
			if !errors.Is(err, ErrPasswordLoginRefused) || err.Error() != "服务器不接受密码登录" || ErrorCategory(err) != CategoryAuthFailed {
				if session != nil {
					session.Close()
				}
				t.Fatalf("错误为 %v", err)
			}
			if counters := &node.server.Counters; counters.Password.Load() != 1 || counters.Handshakes.Load() != 0 {
				t.Fatalf("认证：密码 %d 次，成功 %d 次", counters.Password.Load(), counters.Handshakes.Load())
			}
			expectNoSecret(t, node.server, password, err)
		})
	}
	node := newRootNode(t, sshtest.Options{AuthMethods: passwordOnly, AfterPassword: "keyboard-interactive", Users: users})
	session, err := node.dial(t, "root", password)
	if err != nil {
		t.Fatalf("第二步问密码：%v", err)
	}
	if counters := &node.server.Counters; counters.Password.Load() != 1 || counters.Keyboard.Load() != 1 {
		t.Fatalf("认证：密码 %d，键盘交互 %d", counters.Password.Load(), counters.Keyboard.Load())
	}
	session.Close()
	expectNoSecret(t, node.server, password)
}

// TestDialRootNetworkError 网络问题不归为认证问题：连上就被关掉（主机密钥之前），以及主机密钥通过、密码发出之后连接被关掉（不是
// 服务器的断开消息）时，错误既不是“认证失败”也不是“服务器不接受密码登录”，类别为空（由调用方归为网络问题），不带地址与密码
func TestDialRootNetworkError(t *testing.T) {
	password := testPassword(t, "net")
	signer := sshtest.NewSigner(t, ssh.KeyAlgoED25519)
	for name, serve := range map[string]func(conn net.Conn){
		"连上就关": func(conn net.Conn) { conn.Close() },
		"密码发出之后关": func(conn net.Conn) {
			config := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) {
				conn.Close()
				return nil, errors.New("连接已关")
			}}
			config.AddHostKey(signer)
			_, _, _, _ = ssh.NewServerConn(conn, config)
			conn.Close()
		},
	} {
		t.Run(name, func(t *testing.T) {
			addr := serveRaw(t, serve)
			known := OpenKnownHosts(filepath.Join(t.TempDir(), "known_hosts"))
			if err := known.Pin(addr, signer.PublicKey()); err != nil {
				t.Fatal(err)
			}
			callback, err := known.Callback()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			session, err := DialRoot(ctx, &net.Dialer{}, addr, "root", testSecret(t, password), callback,
				HostKeyAlgorithmsFor(signer.PublicKey().Type()))
			if err == nil {
				session.Close()
				t.Fatal("连接被关却登录成功")
			}
			if errors.Is(err, ErrAuthFailed) || errors.Is(err, ErrPasswordLoginRefused) || ErrorCategory(err) != "" {
				t.Fatalf("网络问题被归为 %q：%v", ErrorCategory(err), err)
			}
			host, _, _ := net.SplitHostPort(addr)
			if strings.Contains(err.Error(), host) || strings.Contains(err.Error(), password) {
				t.Fatalf("错误带了地址或密码：%v", err)
			}
		})
	}
}

// serveRaw 在 127.0.0.1 的随机端口上监听，每个连接交给 serve（在自己的 goroutine 里）；返回地址。t.Cleanup 时停止监听并等
// 全部 goroutine 结束
func serveRaw(t *testing.T, serve func(conn net.Conn)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		listener.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				serve(conn)
			}()
		}
	}()
	return listener.Addr().String()
}

// TestRootSessionSudoModes 非 root 用户：免密 sudo 用 sudo -n bash -s、从不发密码行；要密码的 sudo 用 D56 的包装（密码行由
// sudo 读走，脚本照常执行）；sudoers 只放行 bash 时探测选到免密、从不发密码行；sudo 密码不对、不能用 sudo 时登录报错。
// 密码行从没有被 bash 当命令执行（计数为 0），命令行里从没有密码
func TestRootSessionSudoModes(t *testing.T) {
	password := testPassword(t, "sudo")
	users := map[string]sshtest.User{
		"ops":      {Password: password, Sudo: sshtest.SudoNoPasswd},
		"dev":      {Password: password, Sudo: sshtest.SudoPassword},
		"bashonly": {Password: password, Sudo: sshtest.SudoNoPasswdBashOnly},
		"wrongpw":  {Password: password, Sudo: sshtest.SudoPassword, SudoPassword: password + "-sudo"},
		"plain":    {Password: password},
	}
	node := newRootNode(t, sshtest.Options{Users: users})
	server := node.server
	const script = "printf '%s %s\\n' marker \"${SUDO_USER-}\"\n"
	for _, c := range []struct {
		user    string
		mode    SudoMode
		command func(string) bool
	}{
		{"ops", SudoNoPassword, func(command string) bool { return command == "sudo -n bash -s" }},
		{"bashonly", SudoNoPassword, func(command string) bool { return command == "sudo -n bash -s" }},
		{"dev", SudoPassword, func(command string) bool {
			prefix := "sudo -k -S -p '' -- bash -c " + shellQuote(sudoWrapperScript) + " '"
			nonce, ok := strings.CutPrefix(command, prefix)
			return ok && len(nonce) == 2*nonceBytes+1 && strings.HasSuffix(nonce, "'")
		}},
	} {
		before := len(server.Commands())
		session, err := node.dial(t, c.user, password)
		if err != nil {
			t.Fatalf("%s：%v", c.user, err)
		}
		if session.Mode() != c.mode {
			t.Fatalf("%s：方式为 %v，要 %v", c.user, session.Mode(), c.mode)
		}
		stdout, stderr, exit := runRoot(t, session, script)
		if stdout != "marker "+c.user+"\n" || exit != 0 {
			t.Fatalf("%s：输出 %q（%q），退出码 %d", c.user, stdout, stderr, exit)
		}
		commands := server.Commands()[before:]
		if commands[0] != "bash -s" || commands[1] != sudoProbeCommand || !c.command(commands[len(commands)-1]) {
			t.Fatalf("%s：命令为 %q", c.user, commands)
		}
		// 要密码的 sudo 在登录时多一次包装（空脚本）验证密码，每次的随机串都不同
		if c.mode == SudoPassword && (len(commands) != 4 || !c.command(commands[2]) || commands[2] == commands[3]) {
			t.Fatalf("%s：命令为 %q", c.user, commands)
		}
		if c.mode == SudoNoPassword && len(commands) != 3 {
			t.Fatalf("%s：命令为 %q", c.user, commands)
		}
		session.Close()
	}
	for _, user := range []string{"wrongpw", "plain"} {
		session, err := node.dial(t, user, password)
		if err == nil {
			session.Close()
			t.Fatalf("%s：sudo 不通过却登录成功", user)
		}
		if !errors.Is(err, ErrSudoRefused) || ErrorCategory(err) != CategoryAuthFailed {
			t.Fatalf("%s：错误为 %v", user, err)
		}
		expectNoSecret(t, server, password+"-sudo", err)
	}
	if executed := server.Counters.PasswordLineExecuted.Load(); executed != 0 {
		t.Fatalf("密码行被 bash 执行了 %d 次", executed)
	}
	expectNoSecret(t, server, password)
}

// TestSudoWrapperDropsUnconsumedPassword 真的 bash、没有 sudo（一个 shell 函数代替 sudo：去掉选项、不读密码就执行命令，模拟
// sudoers 放行了这条命令）：stdin 为一行“touch …/pwned;”、随机串、脚本时脚本执行、pwned 不存在（密码行被包装读掉丢弃）；
// stdin 为随机串、脚本时脚本执行；两行都不是随机串时以 97 退出、脚本不执行
func TestSudoWrapperDropsUnconsumedPassword(t *testing.T) {
	sshtest.RequireBash(t, true)
	nonce, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}
	command := sudoCommandLine(SudoPassword, nonce)
	for _, c := range []struct {
		name   string
		stdin  func(dir string) string
		marker bool
		exit   int
	}{
		{"sudo 没读密码", func(dir string) string { return "touch " + dir + "/pwned;\n" + nonce + "\necho marker\n" }, true, 0},
		{"sudo 读走了密码", func(string) string { return nonce + "\necho marker\n" }, true, 0},
		{"两行都不是随机串", func(dir string) string { return "touch " + dir + "/pwned;\nx\necho marker\n" }, false, sudoWrapperExit},
		{"只有一行", func(string) string { return "x\n" }, false, sudoWrapperExit},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "aistudio2api-sudowrap-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			if dir, err = filepath.EvalSymlinks(dir); err != nil {
				t.Fatal(err)
			}
			writePlainFile(t, filepath.Join(dir, "input"), c.stdin(dir))
			script := "sudo() { while (($#)); do case \"$1\" in -n | -k | -S) shift ;; -p) shift 2 ;; --) shift; break ;; " +
				"*) break ;; esac; done; \"$@\"; }\n" + command + " <" + shellQuote(filepath.Join(dir, "input")) + "\n"
			stdout, stderr, exit := sshtest.Bash(t, []byte(script), []string{"PATH=/usr/bin:/bin"}, dir, true)
			if exit != c.exit || strings.Contains(string(stdout), "marker") != c.marker {
				t.Fatalf("输出 %q（%q），退出码 %d", stdout, stderr, exit)
			}
			if _, err := os.Lstat(filepath.Join(dir, "pwned")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("密码行被当成命令执行了（pwned：%v）", err)
			}
		})
	}
	if sudoCommandLine(SudoNoPassword, "") != "sudo -n bash -s" || sudoCommandLine(SudoNone, "") != "bash -s" {
		t.Fatal("免密 sudo 或 root 的命令行不对")
	}
}

// writePlainFile 写一个测试文件（0644）
func writePlainFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDialRootStrictHostKey 主机密钥换了：ErrHostKeyChanged，没有任何认证尝试；没有登记：ErrHostKeyUnknown；登记的类型之外的
// 密钥不提供（服务器另有 rsa 时也只认登记的 ed25519）
func TestDialRootStrictHostKey(t *testing.T) {
	password := testPassword(t, "hk")
	users := map[string]sshtest.User{"root": {Password: password}}
	node := newRootNode(t, sshtest.Options{Users: users,
		HostKeys: []ssh.Signer{sshtest.NewSigner(t, ssh.KeyAlgoED25519), sshtest.NewSigner(t, ssh.KeyAlgoRSA)}})
	if session, err := node.dial(t, "root", password); err != nil {
		t.Fatalf("登记的 ed25519：%v", err)
	} else {
		session.Close()
	}
	node.server.RotateHostKey()
	before := authCounters(node.server)
	session, err := node.dial(t, "root", password)
	if !errors.Is(err, ErrHostKeyChanged) || ErrorCategory(err) != CategoryHostKeyChanged {
		if session != nil {
			session.Close()
		}
		t.Fatalf("换了主机密钥：%v", err)
	}
	if after := authCounters(node.server); after != before {
		t.Fatalf("主机密钥不对时仍有 %d 次认证尝试", after-before)
	}
	empty := OpenKnownHosts(filepath.Join(t.TempDir(), "known_hosts"))
	if err := empty.Pin("node1.example.com:22", node.server.HostKeys()[0]); err != nil {
		t.Fatal(err)
	}
	callback, err := empty.Callback()
	if err != nil {
		t.Fatal(err)
	}
	_, err = DialRoot(context.Background(), &net.Dialer{}, node.server.Addr, "root", testSecret(t, password), callback,
		node.algorithms)
	if !errors.Is(err, ErrHostKeyUnknown) || authCounters(node.server) != before {
		t.Fatalf("没有登记：%v", err)
	}
	expectNoSecret(t, node.server, password, err)
}

// TestDialRootClientIP 主控的地址以登录用户读出（假 sudo 的 env_reset 去掉了 SSH_CONNECTION，在 sudo 里读不到）：root、免密
// sudo、要密码的 sudo 都得到 OriginalAddr；SSH_CONNECTION 的第一段不是 IP 时登录失败
func TestDialRootClientIP(t *testing.T) {
	password := testPassword(t, "ip")
	users := map[string]sshtest.User{
		"root": {Password: password},
		"ops":  {Password: password, Sudo: sshtest.SudoNoPasswd},
		"dev":  {Password: password, Sudo: sshtest.SudoPassword},
	}
	for _, addr := range []string{"127.0.0.2", "::1"} {
		node := newRootNode(t, sshtest.Options{Users: users, OriginalAddr: addr})
		for user := range users {
			session, err := node.dial(t, user, password)
			if err != nil {
				t.Fatalf("%s：%v", user, err)
			}
			if session.ClientIP() != addr {
				t.Fatalf("%s：地址为 %q，要 %q", user, session.ClientIP(), addr)
			}
			// 在 sudo 里确实读不到（不然这个测试什么也没测）
			if user != "root" {
				if stdout, _, _ := runRoot(t, session, "printf '[%s]\\n' \"${SSH_CONNECTION-}\"\n"); stdout != "[]\n" {
					t.Fatalf("%s：sudo 里的 SSH_CONNECTION 为 %q", user, stdout)
				}
			}
			session.Close()
		}
	}
	node := newRootNode(t, sshtest.Options{Users: users, OriginalAddr: "node1.example.com"})
	for user := range users {
		session, err := node.dial(t, user, password)
		if !errors.Is(err, ErrClientIP) || err.Error() != "读不出主控在节点看到的地址" {
			if session != nil {
				session.Close()
			}
			t.Fatalf("%s：地址不是 IP 时为 %v", user, err)
		}
	}
}

// TestRootSessionNoPty 三种取得 root 的方式（登录、探测、执行脚本）都从不请求 PTY
func TestRootSessionNoPty(t *testing.T) {
	password := testPassword(t, "pty")
	node := newRootNode(t, sshtest.Options{Users: map[string]sshtest.User{
		"root": {Password: password},
		"ops":  {Password: password, Sudo: sshtest.SudoNoPasswd},
		"dev":  {Password: password, Sudo: sshtest.SudoPassword},
	}})
	for _, user := range []string{"root", "ops", "dev"} {
		session, err := node.dial(t, user, password)
		if err != nil {
			t.Fatalf("%s：%v", user, err)
		}
		if _, _, exit := runRoot(t, session, "tty >/dev/null && exit 9 || exit 0\n"); exit != 0 {
			t.Fatalf("%s：脚本有终端", user)
		}
		session.Close()
	}
	if count := node.server.Counters.PtyReq.Load(); count != 0 || slices.Contains(node.server.Requests(), "pty-req") {
		t.Fatalf("请求了 %d 次 PTY", count)
	}
}

// TestRootSessionKeepaliveRTT 保活往返（只核对能测出来，不断言时长）；关闭之后报 ErrConnClosed；Close 可以重复调用
func TestRootSessionKeepaliveRTT(t *testing.T) {
	password := testPassword(t, "rtt")
	node := newRootNode(t, sshtest.Options{KeepaliveOK: true, Users: map[string]sshtest.User{"root": {Password: password}}})
	session, err := node.dial(t, "root", password)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.KeepaliveRTT(context.Background(), 3); err != nil {
		t.Fatal(err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	session.Close()
	if _, err := session.KeepaliveRTT(context.Background(), 1); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("关闭之后：%v", err)
	}
	if _, err := session.Run(context.Background(), nil, io.Discard, io.Discard); !errors.Is(err, ErrConnClosed) {
		t.Fatalf("关闭之后执行：%v", err)
	}
}

// TestVerifyKey 以 aistudio 与主控密钥另开连接执行 status：解析结果；密钥不认为 ErrKeyRefused；输出过长为 ErrOutputTooLong；
// 退出码不为 0、格式不对时报错；主机密钥换了为 ErrHostKeyChanged
func TestVerifyKey(t *testing.T) {
	key, _, _, err := LoadControllerKey(t.TempDir(), testControllerID(t), true)
	if err != nil {
		t.Fatal(err)
	}
	status := `{"ctl_version":1,"pid":null,"alive":false,"starting":false,"health":false,"node_json":false,"binary_sha256":"","camoufox_procs":0}`
	// 强制命令的回答（服务器的 goroutine 读、测试改：经锁）
	var mu sync.Mutex
	answer, exitCode := status+"\n", 0
	reply := func(text string, code int) {
		mu.Lock()
		defer mu.Unlock()
		answer, exitCode = text, code
	}
	node := newRootNode(t, sshtest.Options{
		Users: map[string]sshtest.User{DefaultNodeUser: {AuthorizedKey: key.Signer.PublicKey()}},
		Forced: func(s *sshtest.Session, original string) int {
			if original != "status" {
				return ExitUsage
			}
			mu.Lock()
			text, code := answer, exitCode
			mu.Unlock()
			io.WriteString(s.Stdout, text)
			return code
		},
	})
	verify := func() (CtlStatus, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return VerifyKey(ctx, &net.Dialer{}, node.server.Addr, key, node.callback, node.algorithms)
	}
	got, err := verify()
	if err != nil || got.CtlVersion != CtlVersion || got.Alive || got.PID != nil {
		t.Fatalf("status：%+v %v", got, err)
	}
	for name, c := range map[string]struct {
		answer string
		exit   int
		want   error
	}{
		"输出过长":    {strings.Repeat("x", DefaultCaptureLimit+1), 0, ErrOutputTooLong},
		"格式版本不对":  {strings.Replace(status, `"ctl_version":1`, `"ctl_version":2`, 1), 0, ErrDispatcherOutput},
		"不是 JSON": {"usage\n", 0, ErrDispatcherOutput},
	} {
		reply(c.answer, c.exit)
		if _, err := verify(); !errors.Is(err, c.want) || ErrorCategory(err) != CategoryDispatcher {
			t.Errorf("%s：%v", name, err)
		}
	}
	reply(status+"\n", ExitInternal)
	if _, err := verify(); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("退出码 %d", ExitInternal)) {
		t.Fatalf("退出码不为 0：%v", err)
	}
	reply(status+"\n", 0)
	other, _, _, err := LoadControllerKey(t.TempDir(), testControllerID(t), true)
	if err != nil {
		t.Fatal(err)
	}
	node.server.SetUser(DefaultNodeUser, sshtest.User{AuthorizedKey: other.Signer.PublicKey()})
	if _, err := verify(); !errors.Is(err, ErrKeyRefused) || ErrorCategory(err) != CategoryKeyRefused {
		t.Fatalf("密钥不认：%v", err)
	}
	node.server.SetUser(DefaultNodeUser, sshtest.User{AuthorizedKey: key.Signer.PublicKey()})
	node.server.RotateHostKey()
	if _, err := verify(); !errors.Is(err, ErrHostKeyChanged) {
		t.Fatalf("换了主机密钥：%v", err)
	}
	if strings.Contains(fmt.Sprint(node.server.Requests()), "pty-req") {
		t.Fatal("VerifyKey 请求了 PTY")
	}
}

// TestRootSessionRunCancel ctx 结束时 Run 关闭会话并返回 ctx 的错误，不等节点上的脚本跑完；之后照样能执行别的脚本
func TestRootSessionRunCancel(t *testing.T) {
	password := testPassword(t, "cancel")
	node := newRootNode(t, sshtest.Options{Users: map[string]sshtest.User{"dev": {Password: password, Sudo: sshtest.SudoPassword}}})
	session, err := node.dial(t, "dev", password)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	var stdout bytes.Buffer
	if exit, err := session.Run(ctx, []byte("sleep 1; echo late\n"), &stdout, io.Discard); !errors.Is(err, context.DeadlineExceeded) ||
		exit != -1 {
		t.Fatalf("取消之后：退出码 %d，%v", exit, err)
	}
	if stdout, _, exit := runRoot(t, session, "echo again\n"); stdout != "again\n" || exit != 0 {
		t.Fatalf("取消之后再执行：%q %d", stdout, exit)
	}
	if strings.Contains(stdout.String(), "late") {
		t.Fatal("返回之后仍写了 stdout")
	}
}
