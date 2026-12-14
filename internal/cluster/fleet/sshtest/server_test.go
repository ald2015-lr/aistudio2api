package sshtest_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// randomPassword 返回运行时生成的密码
func randomPassword(t *testing.T) string {
	t.Helper()
	buffer := make([]byte, 8)
	if _, err := rand.Read(buffer); err != nil {
		t.Fatal(err)
	}
	return "pw-" + hex.EncodeToString(buffer)
}

// acceptAll 为只在这些辅助测试里用的主机密钥回调（sshtest 自己的测试不测主机密钥校验；fleet 的测试一律用严格的回调）
func acceptAll(string, net.Addr, ssh.PublicKey) error { return nil }

// dial 用给定的认证方法登录 server
func dial(t *testing.T, server *sshtest.Server, user string, auth ...ssh.AuthMethod) (*ssh.Client, error) {
	t.Helper()
	return ssh.Dial("tcp", server.Addr, &ssh.ClientConfig{User: user, Auth: auth, HostKeyCallback: acceptAll})
}

// run 在 client 上开会话执行 command（stdin、环境可选），返回输出与退出码
func run(t *testing.T, client *ssh.Client, command, stdin string, env map[string]string) (stdout, stderr string, exit int) {
	t.Helper()
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for name, value := range env {
		if err := session.Setenv(name, value); err != nil {
			t.Fatalf("Setenv %s: %v", name, err)
		}
	}
	var out, errOut bytes.Buffer
	session.Stdin = strings.NewReader(stdin)
	session.Stdout = &out
	session.Stderr = &errOut
	err = session.Run(command)
	var exitErr *ssh.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		exit = exitErr.ExitStatus()
	default:
		t.Fatalf("执行 %q: %v", command, err)
	}
	return out.String(), errOut.String(), exit
}

func TestServerCounters(t *testing.T) {
	password := randomPassword(t)
	userKey := sshtest.NewSigner(t, ssh.KeyAlgoED25519)
	server := sshtest.Start(t, sshtest.Options{
		Users: map[string]sshtest.User{
			"alice": {Password: password},
			"svc":   {AuthorizedKey: userKey.PublicKey()},
		},
		Forced: func(s *sshtest.Session, original string) int {
			fmt.Fprintf(s.Stdout, "forced %s\n", original)
			for _, entry := range s.Env {
				if strings.HasPrefix(entry, "SSH_ORIGINAL_COMMAND=") {
					fmt.Fprintln(s.Stdout, entry)
				}
			}
			return 7
		},
		Shell: func(s *sshtest.Session, command string) int {
			fmt.Fprintf(s.Stdout, "shell %s\n", command)
			return 0
		},
	})

	if _, err := dial(t, server, "alice", ssh.Password("wrong")); err == nil {
		t.Fatal("错误的密码登录成功了")
	}
	if got := server.Counters.Password.Load(); got != 1 {
		t.Fatalf("Password = %d，想要 1", got)
	}
	client, err := dial(t, server, "alice", ssh.Password(password))
	if err != nil {
		t.Fatal(err)
	}
	stdout, _, exit := run(t, client, "bash -s", "", nil)
	if stdout != "shell bash -s\n" || exit != 0 {
		t.Fatalf("密码会话交给 Shell：%q %d", stdout, exit)
	}
	client.Close()
	if got := server.Counters.Password.Load(); got != 2 {
		t.Fatalf("Password = %d，想要 2", got)
	}

	keyboard, err := dial(t, server, "alice", ssh.KeyboardInteractive(
		func(_, _ string, questions []string, echos []bool) ([]string, error) {
			if len(questions) != 1 || echos[0] {
				return nil, errors.New("提示不对")
			}
			return []string{password}, nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	keyboard.Close()
	if got := server.Counters.Keyboard.Load(); got != 1 {
		t.Fatalf("Keyboard = %d，想要 1", got)
	}

	keyClient, err := dial(t, server, "svc", ssh.PublicKeys(userKey))
	if err != nil {
		t.Fatal(err)
	}
	defer keyClient.Close()
	if got := server.Counters.PublicKey.Load(); got < 1 {
		t.Fatalf("PublicKey = %d，想要至少 1", got)
	}
	stdout, _, exit = run(t, keyClient, "status", "", nil)
	if stdout != "forced status\nSSH_ORIGINAL_COMMAND=status\n" || exit != 7 {
		t.Fatalf("公钥会话交给 Forced：%q %d", stdout, exit)
	}
	// 四次登录各有一次 none 尝试（客户端先发 none 取认证方法）
	if got := server.Counters.None.Load(); got != 4 {
		t.Fatalf("None = %d，想要 4", got)
	}

	session, err := keyClient.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err == nil {
		t.Fatal("pty-req 被接受了")
	}
	session.Close()
	if got := server.Counters.PtyReq.Load(); got != 1 {
		t.Fatalf("PtyReq = %d，想要 1", got)
	}
	if got := server.Commands(); len(got) != 2 || got[0] != "bash -s" || got[1] != "status" {
		t.Fatalf("Commands = %q", got)
	}
	if got := strings.Join(server.Requests(), ","); !strings.Contains(got, "pty-req") {
		t.Fatalf("Requests = %q，缺 pty-req", got)
	}
}

// echoServer 在 127.0.0.1 上起一个回显服务器，返回地址
func echoServer(t *testing.T) string {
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
	return listener.Addr().String()
}

func TestServerForwardAllowlist(t *testing.T) {
	userKey := sshtest.NewSigner(t, ssh.KeyAlgoED25519)
	target := echoServer(t)
	other := echoServer(t)
	server := sshtest.Start(t, sshtest.Options{
		Users:         map[string]sshtest.User{"svc": {AuthorizedKey: userKey.PublicKey()}},
		ForwardTarget: target,
	})
	client, err := dial(t, server, "svc", ssh.PublicKeys(userKey))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	conn, err := client.Dial("tcp", target)
	if err != nil {
		t.Fatalf("放行的目标: %v", err)
	}
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != "ping" {
		t.Fatalf("回显 %q %v", reply, err)
	}
	conn.Close()

	_, err = client.Dial("tcp", other)
	var openErr *ssh.OpenChannelError
	if !errors.As(err, &openErr) || openErr.Reason != ssh.Prohibited {
		t.Fatalf("别的目标应为 Prohibited，得到 %v", err)
	}
	if _, err := client.Listen("tcp", "127.0.0.1:0"); err == nil {
		t.Fatal("tcpip-forward 被接受了")
	}
	requests := strings.Join(server.Requests(), ",")
	if !strings.Contains(requests, "tcpip-forward") || !strings.Contains(requests, "direct-tcpip "+other+" 拒绝") {
		t.Fatalf("Requests = %q", requests)
	}
}

func TestServerFakeSudo(t *testing.T) {
	sshtest.RequireBash(t, true)
	password := randomPassword(t)
	server := sshtest.Start(t, sshtest.Options{
		Users: map[string]sshtest.User{
			"root":     {Password: password},
			"nop":      {Password: password, Sudo: sshtest.SudoNoPasswd},
			"pwd":      {Password: password, Sudo: sshtest.SudoPassword},
			"bashonly": {Password: password, Sudo: sshtest.SudoNoPasswdBashOnly},
			"plain":    {Password: password},
		},
		OriginalAddr: "::1",
	})
	login := func(user string) *ssh.Client {
		t.Helper()
		client, err := dial(t, server, user, ssh.Password(password))
		if err != nil {
			t.Fatalf("%s 登录: %v", user, err)
		}
		t.Cleanup(func() { client.Close() })
		return client
	}
	const marker = "echo marker-ok\n"
	const probe = "sudo -n -- bash -c 'exit 0'"
	const sudoS = "sudo -k -S -p '' bash -s"

	root := login("root")
	if stdout, stderr, exit := run(t, root, "bash -s", marker, nil); stdout != "marker-ok\n" || exit != 0 {
		t.Fatalf("root 的 bash -s：%q %q %d", stdout, stderr, exit)
	}

	nop := login("nop")
	if _, stderr, exit := run(t, nop, probe, "", nil); exit != 0 {
		t.Fatalf("nopasswd 的探测应成功：%q %d", stderr, exit)
	}
	before := server.Counters.PasswordLineExecuted.Load()
	if stdout, _, _ := run(t, nop, sudoS, password+"\n"+marker, nil); !strings.Contains(stdout, "marker-ok") {
		t.Fatalf("nopasswd 的 sudo -S：%q", stdout)
	}
	if got := server.Counters.PasswordLineExecuted.Load(); got != before+1 {
		t.Fatalf("nopasswd 时密码行交给了 bash，计数应加一：%d → %d", before, got)
	}

	pwd := login("pwd")
	if _, stderr, exit := run(t, pwd, probe, "", nil); exit != 1 || !strings.Contains(stderr, "a password is required") {
		t.Fatalf("password 模式的 -n 应失败：%q %d", stderr, exit)
	}
	before = server.Counters.PasswordLineExecuted.Load()
	if stdout, stderr, exit := run(t, pwd, sudoS, password+"\n"+marker, nil); stdout != "marker-ok\n" || exit != 0 {
		t.Fatalf("password 模式的 sudo -S：%q %q %d", stdout, stderr, exit)
	}
	if got := server.Counters.PasswordLineExecuted.Load(); got != before {
		t.Fatalf("sudo 读掉了密码行，计数不应变：%d → %d", before, got)
	}
	if _, stderr, exit := run(t, pwd, sudoS, "a\nb\nc\n"+marker, nil); exit != 1 ||
		strings.Count(stderr, "Sorry, try again.") != 3 || !strings.Contains(stderr, "3 incorrect password attempts") {
		t.Fatalf("三次错误的密码：%q %d", stderr, exit)
	}

	bashOnly := login("bashonly")
	if _, stderr, exit := run(t, bashOnly, probe, "", nil); exit != 0 {
		t.Fatalf("nopasswd-bash-only 的 bash 探测应成功：%q %d", stderr, exit)
	}
	if _, stderr, exit := run(t, bashOnly, "sudo -n -- true", "", nil); exit != 1 || !strings.Contains(stderr, "a password is required") {
		t.Fatalf("nopasswd-bash-only 的其他命令要密码：%q %d", stderr, exit)
	}

	// D56 的包装（bash -c 读掉一行或两行直到等于 $0，再 exec bash -s）：sudo 读掉密码行时第一行就是随机串；sudo 不要密码时
	// 密码行被包装读进变量丢掉。两种情形密码行都不会被 bash 执行
	const wrapper = `IFS= read -r l || exit 97; if [ "$l" != "$0" ]; then IFS= read -r l || exit 97; [ "$l" = "$0" ] || exit 97; fi; unset l; exec bash -s`
	nonce := randomPassword(t)
	wrapped := "sudo -k -S -p '' -- bash -c '" + wrapper + "' '" + nonce + "'"
	for _, client := range []*ssh.Client{pwd, bashOnly} {
		before = server.Counters.PasswordLineExecuted.Load()
		if stdout, stderr, exit := run(t, client, wrapped, password+"\n"+nonce+"\n"+marker, nil); stdout != "marker-ok\n" || exit != 0 {
			t.Fatalf("包装：%q %q %d", stdout, stderr, exit)
		}
		if got := server.Counters.PasswordLineExecuted.Load(); got != before {
			t.Fatalf("包装时密码行不应交给 bash：%d → %d", before, got)
		}
	}
	if _, _, exit := run(t, bashOnly, wrapped, "a\nb\n"+marker, nil); exit != 97 {
		t.Fatalf("两行都不是随机串时包装应以 97 退出：%d", exit)
	}

	plain := login("plain")
	if _, _, exit := run(t, plain, probe, "", nil); exit != 1 {
		t.Fatalf("不能 sudo 的用户探测应失败：%d", exit)
	}
	if _, stderr, exit := run(t, plain, "id", "", nil); exit != 127 || !strings.Contains(stderr, "command not found") {
		t.Fatalf("默认外壳只认 bash 与 sudo：%q %d", stderr, exit)
	}

	// env_reset：登录用户的 bash 看得到 SSH_CONNECTION（第一段为 OriginalAddr）与客户端的 LANG，sudo 之后都没有了
	envScript := `printf '%s|%s|%s|%s\n' "${SSH_CONNECTION%% *}" "${LANG-unset}" "$USER" "${SUDO_USER-unset}"` + "\n"
	if stdout, stderr, _ := run(t, nop, "bash -s", envScript, map[string]string{"LANG": "C.UTF-8"}); stdout != "::1|C.UTF-8|nop|unset\n" {
		t.Fatalf("登录用户的环境：%q %q", stdout, stderr)
	}
	if stdout, stderr, _ := run(t, nop, "sudo -n bash -s", envScript, map[string]string{"LANG": "C.UTF-8"}); stdout != "|unset|root|nop\n" {
		t.Fatalf("sudo 之后的环境（env_reset）：%q %q", stdout, stderr)
	}
}

func TestServerEchoStdinToStderr(t *testing.T) {
	userKey := sshtest.NewSigner(t, ssh.KeyAlgoED25519)
	server := sshtest.Start(t, sshtest.Options{
		Users:             map[string]sshtest.User{"svc": {AuthorizedKey: userKey.PublicKey()}},
		EchoStdinToStderr: true,
		Forced: func(s *sshtest.Session, _ string) int {
			io.Copy(io.Discard, s.Stdin)
			return 0
		},
	})
	client, err := dial(t, server, "svc", ssh.PublicKeys(userKey))
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, stderr, exit := run(t, client, "write-env", "line one\nline two\n", nil); stderr != "line one\nline two\n" || exit != 0 {
		t.Fatalf("stdin 应原样出现在 stderr：%q %d", stderr, exit)
	}
}

func TestServerRotateHostKey(t *testing.T) {
	server := sshtest.Start(t, sshtest.Options{
		HostKeys: []ssh.Signer{sshtest.NewSigner(t, ssh.KeyAlgoED25519), sshtest.NewSigner(t, ssh.KeyAlgoRSA)},
	})
	seen := func(algorithm string) ssh.PublicKey {
		t.Helper()
		var key ssh.PublicKey
		sentinel := errors.New("够了")
		_, err := ssh.Dial("tcp", server.Addr, &ssh.ClientConfig{
			HostKeyAlgorithms: []string{algorithm},
			HostKeyCallback: func(_ string, _ net.Addr, presented ssh.PublicKey) error {
				key = presented
				return sentinel
			},
		})
		if !errors.Is(err, sentinel) || key == nil {
			t.Fatalf("取主机密钥: %v", err)
		}
		return key
	}
	before := []ssh.PublicKey{seen(ssh.KeyAlgoED25519), seen(ssh.KeyAlgoRSASHA256)}
	if keys := server.HostKeys(); !bytes.Equal(keys[0].Marshal(), before[0].Marshal()) || !bytes.Equal(keys[1].Marshal(), before[1].Marshal()) {
		t.Fatal("HostKeys 与服务器出示的不同")
	}
	server.RotateHostKey()
	after := []ssh.PublicKey{seen(ssh.KeyAlgoED25519), seen(ssh.KeyAlgoRSASHA256)}
	for index := range before {
		if before[index].Type() != after[index].Type() {
			t.Fatalf("换密钥后类型变了：%s → %s", before[index].Type(), after[index].Type())
		}
		if bytes.Equal(before[index].Marshal(), after[index].Marshal()) {
			t.Fatalf("%s 的主机密钥没有换", before[index].Type())
		}
	}
	if got := server.Counters.None.Load() + server.Counters.Password.Load() + server.Counters.PublicKey.Load(); got != 0 {
		t.Fatalf("只做密钥交换时不应有认证尝试：%d", got)
	}
}

func TestPipeHandshakeInBubble(t *testing.T) {
	userKey := sshtest.NewSigner(t, ssh.KeyAlgoED25519)
	synctest.Test(t, func(t *testing.T) {
		server := sshtest.New(t, sshtest.Options{
			Users: map[string]sshtest.User{"aistudio": {AuthorizedKey: userKey.PublicKey()}},
			Forced: func(s *sshtest.Session, original string) int {
				fmt.Fprintf(s.Stdout, "ran %s\n", original)
				return 3
			},
		})
		const addr = "127.0.0.1:2222"
		path := filepath.Join(t.TempDir(), "known_hosts")
		line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, server.HostKeys()[0])
		if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		strict, err := knownhosts.New(path)
		if err != nil {
			t.Fatal(err)
		}
		clientSide, serverSide := sshtest.Pipe(2222)
		if got := clientSide.RemoteAddr().String(); got != addr {
			t.Fatalf("RemoteAddr = %s", got)
		}
		go server.ServeConn(serverSide)
		conn, channels, requests, err := ssh.NewClientConn(clientSide, addr, &ssh.ClientConfig{
			User:              "aistudio",
			Auth:              []ssh.AuthMethod{ssh.PublicKeys(userKey)},
			HostKeyCallback:   strict,
			HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
		})
		if err != nil {
			t.Fatalf("气泡里握手: %v", err)
		}
		client := ssh.NewClient(conn, channels, requests)
		session, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		out, err := session.Output("status")
		var exitErr *ssh.ExitError
		if string(out) != "ran status\n" || !errors.As(err, &exitErr) || exitErr.ExitStatus() != 3 {
			t.Fatalf("exec：%q %v", out, err)
		}
		synctest.Wait()

		// 期限用气泡的时钟：对端不说话时恰好 5 秒后超时
		idleClient, idleServer := sshtest.Pipe(2223)
		start := time.Now()
		if err := idleClient.SetReadDeadline(start.Add(5 * time.Second)); err != nil {
			t.Fatal(err)
		}
		_, err = idleClient.Read(make([]byte, 1))
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("读期限: %v", err)
		}
		if waited := time.Since(start); waited != 5*time.Second {
			t.Fatalf("气泡时钟走了 %v，想要 5s", waited)
		}
		idleClient.Close()
		idleServer.Close()
		client.Close()
	})
}

func TestServerSignalForcedRefused(t *testing.T) {
	password := randomPassword(t)
	userKey := sshtest.NewSigner(t, ssh.KeyAlgoED25519)
	synctest.Test(t, func(t *testing.T) {
		type ended struct {
			user   string
			signal string
		}
		results := make(chan ended, 2)
		wait := func(s *sshtest.Session, _ string) int {
			<-s.Done()
			results <- ended{s.User, s.Signal()}
			return 0
		}
		server := sshtest.New(t, sshtest.Options{
			Users: map[string]sshtest.User{
				"aistudio": {AuthorizedKey: userKey.PublicKey()},
				"root":     {Password: password},
			},
			Forced: wait,
			Shell:  wait,
		})
		connect := func(user string, auth ssh.AuthMethod) *ssh.Client {
			t.Helper()
			clientSide, serverSide := sshtest.Pipe(2222)
			go server.ServeConn(serverSide)
			conn, channels, requests, err := ssh.NewClientConn(clientSide, "127.0.0.1:2222",
				&ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{auth}, HostKeyCallback: acceptAll})
			if err != nil {
				t.Fatal(err)
			}
			return ssh.NewClient(conn, channels, requests)
		}
		startAndKill := func(client *ssh.Client) *ssh.Session {
			t.Helper()
			session, err := client.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			if err := session.Start("status"); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if err := session.Signal(ssh.SIGKILL); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			return session
		}

		// 公钥（强制命令）会话：KILL 只记下、不交给命令（OpenSSH 的 session_signal_req 拒绝），命令一直跑到会话关闭
		forced := connect("aistudio", ssh.PublicKeys(userKey))
		session := startAndKill(forced)
		select {
		case got := <-results:
			t.Fatalf("强制命令收到了信号：%+v", got)
		default:
		}
		if got := server.Requests(); len(got) != 1 || got[0] != "signal KILL" {
			t.Fatalf("Requests %q", got)
		}
		session.Close()
		synctest.Wait()
		if got := <-results; got.user != "aistudio" || got.signal != "" {
			t.Fatalf("会话关闭后：%+v", got)
		}

		// 密码会话（没有强制命令）：KILL 交给命令，Done 关闭
		root := connect("root", ssh.Password(password))
		session = startAndKill(root)
		select {
		case got := <-results:
			if got.user != "root" || got.signal != "KILL" {
				t.Fatalf("密码会话：%+v", got)
			}
		default:
			t.Fatal("密码会话没有收到 KILL")
		}
		session.Close()
		forced.Close()
		root.Close()
	})
}

func TestPipeSemantics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, server := sshtest.Pipe(2048)
		// 两端都先写再读（SSH 版本交换的形状）不会卡住
		if _, err := client.Write([]byte("SSH-2.0-a\r\n")); err != nil {
			t.Fatal(err)
		}
		if _, err := server.Write([]byte("SSH-2.0-b\r\n")); err != nil {
			t.Fatal(err)
		}
		buffer := make([]byte, 64)
		if n, err := server.Read(buffer); err != nil || string(buffer[:n]) != "SSH-2.0-a\r\n" {
			t.Fatalf("server 读到 %q %v", buffer[:n], err)
		}
		if n, err := client.Read(buffer); err != nil || string(buffer[:n]) != "SSH-2.0-b\r\n" {
			t.Fatalf("client 读到 %q %v", buffer[:n], err)
		}
		// 超过缓冲的写在对端读走之后才写完
		big := bytes.Repeat([]byte("x"), 200<<10)
		done := make(chan error, 1)
		go func() {
			_, err := client.Write(big)
			done <- err
		}()
		received, err := io.ReadAll(io.LimitReader(server, int64(len(big))))
		if err != nil || len(received) != len(big) {
			t.Fatalf("读到 %d 字节 %v", len(received), err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		// 关闭一端：对端读完剩下的数据后读到 EOF，再写报错
		client.Write([]byte("tail"))
		client.Close()
		if n, err := server.Read(buffer); err != nil || string(buffer[:n]) != "tail" {
			t.Fatalf("关闭后读剩下的：%q %v", buffer[:n], err)
		}
		if _, err := server.Read(buffer); !errors.Is(err, io.EOF) {
			t.Fatalf("应读到 EOF：%v", err)
		}
		if _, err := server.Write([]byte("x")); err == nil {
			t.Fatal("对端关闭后写入应报错")
		}
		if _, err := client.Read(buffer); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("关闭的一端再读：%v", err)
		}
		local, ok := server.LocalAddr().(*net.TCPAddr)
		if !ok || local.String() != "127.0.0.1:"+strconv.Itoa(2048) {
			t.Fatalf("LocalAddr = %v", server.LocalAddr())
		}
		server.Close()
	})
}

func TestBashDeprivileged(t *testing.T) {
	dir := t.TempDir()
	stdout, stderr, exit := sshtest.Bash(t, []byte("id -u\ntouch made\nexit 4\n"), []string{"PATH=/usr/bin:/bin"}, dir, true)
	if exit != 4 {
		t.Fatalf("退出码 %d：%s", exit, stderr)
	}
	want := strconv.Itoa(os.Geteuid())
	if os.Geteuid() == 0 {
		want = "65534"
	}
	if got := strings.TrimSpace(string(stdout)); got != want {
		t.Fatalf("脚本以 uid %s 运行，想要 %s", got, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "made")); err != nil {
		t.Fatalf("脚本没能在目录里写文件: %v", err)
	}
}
