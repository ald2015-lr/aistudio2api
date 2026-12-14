package fleet

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet/sshtest"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// authCounters 返回服务器四种认证回调的次数之和（none、密码、键盘交互、公钥）
func authCounters(server *sshtest.Server) int64 {
	return server.Counters.None.Load() + server.Counters.Password.Load() + server.Counters.Keyboard.Load() +
		server.Counters.PublicKey.Load()
}

func TestProbeSendsNoCredentials(t *testing.T) {
	password := "pw-" + testControllerID(t)
	userKey := sshtest.NewSigner(t, ssh.KeyAlgoED25519)
	rsaFirst := []ssh.Signer{sshtest.NewSigner(t, ssh.KeyAlgoRSA), sshtest.NewSigner(t, ssh.KeyAlgoED25519)}
	server := sshtest.Start(t, sshtest.Options{
		HostKeys: rsaFirst,
		Users:    map[string]sshtest.User{"root": {Password: password}, testNodeUser: {AuthorizedKey: userKey.PublicKey()}},
	})
	probe, err := ProbeHostKey(context.Background(), &net.Dialer{}, server.Addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// 服务器另有 rsa（排在前面）时也取 ed25519（D19 的顺序）
	ed25519Key := server.HostKeys()[1]
	if probe.KeyType != ssh.KeyAlgoED25519 || probe.Fingerprint != ssh.FingerprintSHA256(ed25519Key) || probe.Addr != server.Addr {
		t.Fatalf("探测结果 %s %s", probe.KeyType, probe.Fingerprint)
	}
	if string(probe.Key.Marshal()) != string(ed25519Key.Marshal()) {
		t.Fatal("探测到的密钥与服务器的不同")
	}
	counters := &server.Counters
	if counters.None.Load() != 0 || counters.Password.Load() != 0 || counters.Keyboard.Load() != 0 || counters.PublicKey.Load() != 0 {
		t.Fatalf("探测发了凭据：none=%d password=%d keyboard=%d publickey=%d", counters.None.Load(),
			counters.Password.Load(), counters.Keyboard.Load(), counters.PublicKey.Load())
	}

	// 只有 rsa 的服务器：类型为 ssh-rsa，之后的连接只提供 rsa-sha2-512/256
	rsaOnly := sshtest.Start(t, sshtest.Options{HostKeys: rsaFirst[:1]})
	probe, err = ProbeHostKey(context.Background(), &net.Dialer{}, rsaOnly.Addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if probe.KeyType != ssh.KeyAlgoRSA || probe.Fingerprint != ssh.FingerprintSHA256(rsaFirst[0].PublicKey()) {
		t.Fatalf("rsa 探测结果 %s %s", probe.KeyType, probe.Fingerprint)
	}
	if got := strings.Join(HostKeyAlgorithmsFor(probe.KeyType), ","); got != "rsa-sha2-512,rsa-sha2-256" {
		t.Fatalf("rsa 的算法 %s", got)
	}
	if authCounters(rsaOnly) != 0 {
		t.Fatal("探测发了凭据")
	}
	for keyType, want := range map[string]string{
		ssh.KeyAlgoED25519: "ssh-ed25519", ssh.KeyAlgoECDSA256: "ecdsa-sha2-nistp256", "ssh-dss": "",
	} {
		if got := strings.Join(HostKeyAlgorithmsFor(keyType), ","); got != want {
			t.Fatalf("%s 的算法 %q", keyType, got)
		}
	}
}

func TestProbeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var peers []net.Conn
		silent := dialerFunc(func(context.Context, string, string) (net.Conn, error) {
			client, server := sshtest.Pipe(2222)
			peers = append(peers, client, server) // 对端从不说话
			return client, nil
		})
		start := time.Now()
		_, err := ProbeHostKey(context.Background(), silent, "127.0.0.1:2222", 7*time.Second)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("对端不说话时应超时：%v", err)
		}
		if waited := time.Since(start); waited != 7*time.Second {
			t.Fatalf("超时在 %v，想要 7s", waited)
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(time.Second)
			cancel()
		}()
		start = time.Now()
		if _, err := ProbeHostKey(ctx, silent, "127.0.0.1:2222", time.Minute); !errors.Is(err, context.Canceled) {
			t.Fatalf("取消时：%v", err)
		}
		if waited := time.Since(start); waited != time.Second {
			t.Fatalf("取消在 %v 之后才返回", waited)
		}
		for _, peer := range peers {
			peer.Close()
		}
	})
}

// dialerFunc 把函数当作 Dialer
type dialerFunc func(ctx context.Context, network, addr string) (net.Conn, error)

func (f dialerFunc) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

func TestKnownHostsStrict(t *testing.T) {
	key := newTestKey(t)
	server := sshtest.Start(t, sshtest.Options{Users: map[string]sshtest.User{testNodeUser: {AuthorizedKey: key.Signer.PublicKey()}}})
	path := filepath.Join(t.TempDir(), "known_hosts")
	known := OpenKnownHosts(path)
	callback, err := known.Callback()
	if err != nil {
		t.Fatal(err)
	}
	dial := func() error {
		t.Helper()
		conn, err := Dial(context.Background(), ConnOptions{Addr: server.Addr, User: testNodeUser, Signer: key.Signer,
			HostKeys: callback, HostKeyAlgorithms: HostKeyAlgorithmsFor(ssh.KeyAlgoED25519), NodePort: 2048, PoolMin: 1})
		if err == nil {
			conn.Close()
		}
		return err
	}

	// 没有 known_hosts：一律没有登记，不发任何凭据
	if err := dial(); !errors.Is(err, ErrHostKeyUnknown) || ErrorCategory(err) != "host_key_unknown" {
		t.Fatalf("没有登记时：%v", err)
	}
	if authCounters(server) != 0 {
		t.Fatal("没有登记时发了凭据")
	}

	// 登记：端口不是 22 时写成 [127.0.0.1]:<端口>，0600
	hostKey := server.HostKeys()[0]
	if err := known.Pin(server.Addr, hostKey); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(server.Addr)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wantLine := "[127.0.0.1]:" + port + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostKey)))
	if string(data) != wantLine+"\n" {
		t.Fatalf("known_hosts 内容 %q，想要 %q", data, wantLine)
	}
	if runtime.GOOS != "windows" && fileMode(t, path) != 0o600 {
		t.Fatalf("known_hosts 权限 %o", fileMode(t, path))
	}
	if err := dial(); err != nil {
		t.Fatalf("登记后连接: %v", err)
	}
	if known, changed, err := known.Lookup(server.Addr, hostKey); err != nil || !known || changed {
		t.Fatalf("Lookup: %v %v %v", known, changed, err)
	}

	// 换了主机密钥：在任何认证之前被拒绝，报 ErrHostKeyChanged
	server.RotateHostKey()
	before := authCounters(server)
	if err := dial(); !errors.Is(err, ErrHostKeyChanged) || ErrorCategory(err) != "host_key_changed" {
		t.Fatalf("换了密钥后：%v", err)
	}
	if got := authCounters(server); got != before {
		t.Fatalf("主机密钥不对时认证计数动了：%d → %d", before, got)
	}
	rotated := server.HostKeys()[0]
	if known, changed, err := known.Lookup(server.Addr, rotated); err != nil || known || !changed {
		t.Fatalf("Lookup 新密钥: %v %v %v", known, changed, err)
	}

	// 别的主机的行不影响这台；这台没有行时为没有登记
	if err := known.Pin("node1.example.com:22", rotated); err != nil {
		t.Fatal(err)
	}
	if err := known.Remove(server.Addr); err != nil {
		t.Fatal(err)
	}
	if err := dial(); !errors.Is(err, ErrHostKeyUnknown) {
		t.Fatalf("只有别的主机时：%v", err)
	}
	data, _ = os.ReadFile(path)
	if want := "node1.example.com " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(rotated))) + "\n"; string(data) != want {
		t.Fatalf("Remove 后 %q，想要 %q（22 端口不写端口）", data, want)
	}

	// Pin 替换这台的旧行
	if err := known.Pin(server.Addr, hostKey); err != nil {
		t.Fatal(err)
	}
	if err := known.Pin(server.Addr, rotated); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if strings.Count(string(data), "[127.0.0.1]:"+port+" ") != 1 || strings.Count(string(data), "\n") != 2 {
		t.Fatalf("Pin 应替换旧行：%q", data)
	}
	if err := dial(); err != nil {
		t.Fatalf("重新登记后连接: %v", err)
	}
	if known, changed, err := known.Lookup(server.Addr, hostKey); err != nil || known || !changed {
		t.Fatalf("旧密钥: %v %v %v", known, changed, err)
	}

	// 删掉这台：再连为没有登记；文件不存在时 Remove 什么也不做
	if err := known.Remove(server.Addr); err != nil {
		t.Fatal(err)
	}
	if err := dial(); !errors.Is(err, ErrHostKeyUnknown) {
		t.Fatalf("Remove 后：%v", err)
	}
	missing := OpenKnownHosts(filepath.Join(t.TempDir(), "absent"))
	if err := missing.Remove(server.Addr); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(missing.path), "absent")); !os.IsNotExist(err) {
		t.Fatal("Remove 不应建文件")
	}

	// 格式不对的文件：建回调时报错，错误不带绝对路径
	if err := os.WriteFile(path, []byte("@revoked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := known.Callback(); err == nil || strings.Contains(err.Error(), filepath.Dir(path)) {
		t.Fatalf("格式不对：%v", err)
	}
}

func TestHostKeyAlgorithmsPinned(t *testing.T) {
	key := newTestKey(t)
	ed25519Host := sshtest.NewSigner(t, ssh.KeyAlgoED25519)
	server := sshtest.Start(t, sshtest.Options{
		HostKeys: []ssh.Signer{ed25519Host, sshtest.NewSigner(t, ssh.KeyAlgoRSA)},
		Users:    map[string]sshtest.User{testNodeUser: {AuthorizedKey: key.Signer.PublicKey()}},
	})
	known := OpenKnownHosts(filepath.Join(t.TempDir(), "known_hosts"))
	if err := known.Pin(server.Addr, ed25519Host.PublicKey()); err != nil {
		t.Fatal(err)
	}
	callback, err := known.Callback()
	if err != nil {
		t.Fatal(err)
	}
	dial := func(algorithms []string) error {
		conn, err := Dial(context.Background(), ConnOptions{Addr: server.Addr, User: testNodeUser, Signer: key.Signer,
			HostKeys: callback, HostKeyAlgorithms: algorithms, NodePort: 2048, PoolMin: 1})
		if err == nil {
			conn.Close()
		}
		return err
	}
	// 只提供 rsa 算法时服务器出示 rsa 密钥，knownhosts 把它当成密钥变了（D19 要固定算法的原因）
	if err := dial(HostKeyAlgorithmsFor(ssh.KeyAlgoRSA)); !errors.Is(err, ErrHostKeyChanged) {
		t.Fatalf("只提供 rsa 时：%v", err)
	}
	// 只提供登记的类型：通过
	if err := dial(HostKeyAlgorithmsFor(ssh.KeyAlgoED25519)); err != nil {
		t.Fatalf("登记的算法: %v", err)
	}
}

func TestWithoutAddr(t *testing.T) {
	err := withoutAddr(errors.New("dial tcp [::1]:2200: connect: refused (::1)"), "[::1]:2200")
	if got := err.Error(); got != "dial tcp 节点: connect: refused (节点)" {
		t.Fatalf("IPv6：%q", got)
	}
	plain := errors.New("没有地址")
	if withoutAddr(plain, "node1.example.com:22") != plain {
		t.Fatal("没有要换的内容时应原样返回")
	}
	if withoutAddr(nil, "x") != nil {
		t.Fatal("nil 应原样返回")
	}
	dnsErr := &net.DNSError{Err: "no such host", Name: "node1.example.com"}
	err = withoutAddr(dnsErr, "node1.example.com:"+strconv.Itoa(22))
	if strings.Contains(err.Error(), "example.com") || !errors.As(err, &dnsErr) {
		t.Fatalf("DNS 错误：%v", err)
	}
	if got := knownhosts.Normalize("127.0.0.1:22"); got != "127.0.0.1" {
		t.Fatalf("Normalize 去掉 :22：%s", got)
	}
}
