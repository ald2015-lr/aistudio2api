//go:build linux

package fleet

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
	"golang.org/x/crypto/ssh"
)

// realSSHD 为测试自己起的 sshd（只监听 127.0.0.1）
const realSSHD = "/usr/sbin/sshd"

// lockedBuffer 为并发写入安全的缓冲（收 sshd 的日志）
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// startedReader 第一次被读时关闭 started（会话的 exec 已被 sshd 接受、命令已经起来），然后阻塞到 release 关闭再报读完
type startedReader struct {
	once    sync.Once
	started chan struct{}
	release chan struct{}
}

func (r *startedReader) Read(p []byte) (int, error) {
	r.once.Do(func() { close(r.started) })
	<-r.release
	return 0, io.EOF
}

// freePort 返回 127.0.0.1 上一个空闲的端口
func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

func TestRealSSHDIntegration(t *testing.T) {
	if _, err := os.Stat(realSSHD); err != nil {
		t.Skip("没有 /usr/sbin/sshd（apt-get install openssh-server 后运行），跳过")
	}
	if os.Geteuid() == 0 {
		if _, err := os.Stat("/run/sshd"); err != nil {
			t.Skip("以 root 运行且没有 /run/sshd（sshd 的特权分离目录），跳过")
		}
	}
	sshtest.RequireBash(t, false)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()

	// 主机密钥（运行时生成）、主控密钥、节点内部接口（httptest）与强制命令
	_, hostPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(hostPrivate, "")
	if err != nil {
		t.Fatal(err)
	}
	hostKeyPath := filepath.Join(dir, "host_ed25519")
	if err := os.WriteFile(hostKeyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	key := newTestKey(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "node %s", r.URL.Path)
	}))
	defer backend.Close()
	nodePort := backend.Listener.Addr().(*net.TCPAddr).Port
	// 强制命令为真实分发器的副本（附录 A），同目录的 cluster-ctl.conf 以当前用户为节点用户、临时的安装目录
	if !regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`).MatchString(me.Username) {
		t.Skip("当前用户名不合分发器 NODE_USER 的规则，跳过")
	}
	install := filepath.Join(dir, "install")
	if err := os.Mkdir(install, 0o755); err != nil {
		t.Fatal(err)
	}
	dispatcher := filepath.Join(dir, "lib", "cluster-ctl")
	if err := os.Mkdir(filepath.Dir(dispatcher), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dispatcher, DispatcherScript, 0o755); err != nil {
		t.Fatal(err)
	}
	conf := strings.Join([]string{"CTL_VERSION=1", "INSTALL_DIR=" + install, "NODE_PORT=" + strconv.Itoa(nodePort),
		"CONTROLLER_ID=" + testControllerID(t), "NODE_USER=" + me.Username,
		"AUTHORIZED_KEYS=" + filepath.Join(install, ".ssh", "authorized_keys")}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(dispatcher), "cluster-ctl.conf"), []byte(conf), 0o644); err != nil {
		t.Fatal(err)
	}
	authorized := filepath.Join(dir, "ak")
	writeKeyLine := func(line string) {
		t.Helper()
		if line == "" {
			t.Fatal("RestrictedKeyLine 返回空串")
		}
		line = strings.Replace(line, `command="`+DispatcherPath+`"`, `command="`+dispatcher+`"`, 1)
		if err := os.WriteFile(authorized, []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeKeyLine(RestrictedKeyLine(key, nodePort, "127.0.0.1"))

	sshdPort := freePort(t)
	config := filepath.Join(dir, "sshd_config")
	configText := strings.Join([]string{
		"HostKey " + hostKeyPath,
		"AuthorizedKeysFile " + authorized,
		"PubkeyAuthentication yes",
		"PasswordAuthentication no",
		"KbdInteractiveAuthentication no",
		"PermitRootLogin prohibit-password",
		"AllowTcpForwarding yes",
		"Subsystem sftp internal-sftp",
		"UseDNS no",
		"LogLevel VERBOSE",
	}, "\n") + "\n"
	if err := os.WriteFile(config, []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuffer{}
	daemon := exec.Command(realSSHD, "-D", "-e", "-f", config, "-o", "UsePAM=no", "-o", "StrictModes=no",
		"-o", "PidFile="+filepath.Join(dir, "pid"), "-p", strconv.Itoa(sshdPort), "-o", "ListenAddress=127.0.0.1")
	daemon.Stdout = logs
	daemon.Stderr = logs
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		daemon.Process.Kill()
		daemon.Wait()
		if t.Failed() {
			t.Logf("sshd 的日志：\n%s", logs.String())
		}
	})
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(sshdPort))

	// 等 sshd 起来（有期限的就绪轮询），用探测取主机密钥并登记
	var probe HostKeyProbe
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		probe, err = ProbeHostKey(ctx, &net.Dialer{}, addr, 5*time.Second)
		cancel()
		if err == nil {
			break
		}
		if attempt == 200 {
			t.Fatalf("sshd 没有起来：%v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	hostPublic, err := ssh.NewPublicKey(hostPrivate.Public())
	if err != nil {
		t.Fatal(err)
	}
	if probe.KeyType != ssh.KeyAlgoED25519 || probe.Fingerprint != ssh.FingerprintSHA256(hostPublic) {
		t.Fatalf("探测结果 %s %s", probe.KeyType, probe.Fingerprint)
	}
	known := OpenKnownHosts(filepath.Join(dir, "known_hosts"))
	if err := known.Pin(addr, probe.Key); err != nil {
		t.Fatal(err)
	}
	callback, err := known.Callback()
	if err != nil {
		t.Fatal(err)
	}
	opts := ConnOptions{Addr: addr, User: me.Username, Signer: key.Signer, HostKeys: callback,
		HostKeyAlgorithms: HostKeyAlgorithmsFor(probe.KeyType), NodePort: nodePort, Dialer: &net.Dialer{}}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := Dial(ctx, opts)
	if err != nil {
		t.Fatalf("以受限的主控密钥登录：%v", err)
	}
	defer conn.Close()

	// status 经 Exec 走强制命令（真实分发器：程序没在跑，/health 由 httptest 回应）
	result, err := conn.ExecCapture(ctx, VerbStatus, nil, nil, 0)
	if err != nil || result.Exit != 0 {
		t.Fatalf("status：%+v %v", result, err)
	}
	status, err := ParseCtlStatus(result.Stdout)
	if err != nil || status.Alive || status.PID != nil || !status.Health || status.Starting || status.NodeJSON {
		t.Fatalf("status：%+v %v（%q）", status, err, result.Stdout)
	}

	// 客户端要执行别的命令也只会跑强制命令：bash -c id → 64
	client, err := conn.controlClient()
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	session.Stderr = &stderr
	err = session.Run("bash -c id")
	var exitErr *ssh.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitStatus() != 64 || strings.Count(stderr.String(), "\n") != 1 {
		t.Fatalf("bash -c id：%v %q", err, stderr.String())
	}

	// sftp 子系统：强制命令照样是分发器，SSH_ORIGINAL_COMMAND 为 internal-sftp → 64（x/crypto 的 Session 在子系统请求后不能
	// Wait，这里直接用会话通道收 exit-status；sshd 不转发子系统的 stderr，只核对退出码）
	channel, channelRequests, err := client.OpenChannel("session", nil)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := channel.SendRequest("subsystem", true, ssh.Marshal(struct{ Name string }{"sftp"}))
	if err != nil || !ok {
		t.Fatalf("sftp 子系统请求：%v %v", ok, err)
	}
	channel.CloseWrite()
	go io.Copy(io.Discard, channel)
	go io.Copy(io.Discard, channel.Stderr())
	exitStatus := -1
	for request := range channelRequests {
		if request.Type == "exit-status" && len(request.Payload) == 4 {
			exitStatus = int(binary.BigEndian.Uint32(request.Payload))
		}
		if request.WantReply {
			request.Reply(false, nil)
		}
	}
	channel.Close()
	if exitStatus != 64 {
		t.Fatalf("sftp 子系统：退出码 %d（应为 64）", exitStatus)
	}

	// -L 到节点端口：经 Transport 访问 httptest
	response, err := (&http.Client{Transport: conn.Transport()}).Get("http://127.0.0.1:" + strconv.Itoa(nodePort) + "/health")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || string(body) != "node /health" {
		t.Fatalf("经 -L 访问节点端口：%d %q", response.StatusCode, body)
	}

	// -L 到 sshd 自己的端口：permitopen 不放行
	_, err = client.Dial("tcp", addr)
	var openErr *ssh.OpenChannelError
	if !errors.As(err, &openErr) || openErr.Reason != ssh.Prohibited {
		t.Fatalf("-L 到 sshd 端口应为 Prohibited：%v", err)
	}

	// tcpip-forward（-R）：permitlisten 只允许 1 号端口，任何别的端口都被拒绝
	for _, port := range []int{0, freePort(t)} {
		if listener, err := client.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))); err == nil {
			listener.Close()
			t.Fatalf("tcpip-forward 127.0.0.1:%d 被接受了", port)
		}
	}

	// pty-req：restrict 不给 PTY
	session, err = client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.RequestPty("xterm", 24, 80, ssh.TerminalModes{}); err == nil {
		t.Fatal("pty-req 被接受了")
	}
	session.Close()

	// 取消一条还在跑的非 start 族命令（install-bundle 在读 stdin）：主控先发 KILL 再关会话，Exec 立即返回；OpenSSH 拒绝向强制
	// 命令会话发信号，KILL 只是尽力而为（命令在会话关闭、stdin 读到结束后才退出，见 stopSession）
	upload := &startedReader{started: make(chan struct{}), release: make(chan struct{})}
	defer close(upload.release)
	sum := sha256.Sum256([]byte("bundle"))
	execCtx, execCancel := context.WithCancel(context.Background())
	defer execCancel()
	execDone := make(chan error, 1)
	go func() {
		_, err := conn.Exec(execCtx, VerbInstallBundle, []string{hex.EncodeToString(sum[:])}, upload, io.Discard, io.Discard)
		execDone <- err
	}()
	select {
	case <-upload.started:
	case err := <-execDone:
		t.Fatalf("install-bundle 没有开始读 stdin 就返回了：%v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("install-bundle 没有开始读 stdin")
	}
	execCancel()
	select {
	case err := <-execDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消 install-bundle：%v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("取消之后 Exec 没有返回")
	}
	const refusal = "refusing to send signal KILL to forced-command session"
	for attempt := 0; !strings.Contains(logs.String(), refusal); attempt++ {
		if attempt == 200 {
			t.Fatalf("sshd 的日志里没有 %q（OpenSSH 对强制命令会话的 KILL 应拒绝）", refusal)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 同一把密钥加上 from="example.com"：sshd 不查 DNS（UseDNS no），客户端从 127.0.0.1 连，模式不匹配 → 认证被拒绝
	writeKeyLine(strings.Replace(RestrictedKeyLine(key, nodePort, ""), `permitlisten="127.0.0.1:1"`,
		`permitlisten="127.0.0.1:1",from="example.com"`, 1))
	refusedCtx, refusedCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer refusedCancel()
	if refused, err := Dial(refusedCtx, opts); !errors.Is(err, ErrKeyRefused) {
		if err == nil {
			refused.Close()
		}
		t.Fatalf("from 不匹配时应为 ErrKeyRefused：%v", err)
	}

	// sshd -T 对这个用户与来源的有效设置：按预检脚本的写法取那十项，由 ParsePreflight 解析，预检的 sshd 检查都通过
	effective, err := exec.Command(realSSHD, "-T", "-C", "user="+me.Username+",host=127.0.0.1,addr=127.0.0.1", "-f", config).Output()
	if err != nil {
		t.Fatalf("sshd -T：%v\n%s", err, effective)
	}
	values := testPreflightValues()
	for _, line := range sshdPreflightLines(string(effective)) {
		key, value, _ := strings.Cut(line, "=")
		values[key] = value
	}
	parsed, err := ParsePreflight([]byte(renderPreflightOutput(values, testAncestors...)))
	if err != nil || len(parsed.Unknown) != 0 {
		t.Fatalf("解析 sshd -T：%v，读不出 %q\n%s", err, parsed.Unknown, effective)
	}
	sshd := parsed.SSHD
	if sshd.PubkeyAuthentication != "yes" || sshd.AllowTCPForwarding != "yes" || sshd.DisableForwarding != "no" ||
		!permitOpenAllows(sshd.PermitOpen, nodePort) || !sshdAllowsUser(sshd, me.Username, nil, "127.0.0.1") ||
		sshd.AuthorizedKeysFile != authorized {
		t.Fatalf("sshd -T 解析出的设置不对：%+v", sshd)
	}
}
