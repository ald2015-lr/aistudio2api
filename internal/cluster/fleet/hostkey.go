package fleet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Dialer 为建 TCP 连接的接口：生产用 net.Dialer；synctest 气泡里的测试注入 sshtest.Pipe（不能用 net.Pipe，见 §0.4）
type Dialer interface {
	DialContext(ctx context.Context, network, addr string) (net.Conn, error)
}

// HostKeyProbe 为一次主机密钥探测的结果
type HostKeyProbe struct {
	// Addr 为探测的地址（host:port）
	Addr string
	// KeyType 为主机密钥的类型（ssh-ed25519、ecdsa-sha2-nistp256、ssh-rsa 等，即 ssh.PublicKey.Type()）
	KeyType string
	// Fingerprint 为 SHA256 指纹（SHA256:…）
	Fingerprint string
	// Key 为主机公钥
	Key ssh.PublicKey
}

// ErrHostKeyChanged 为节点出示的主机密钥与 known_hosts 里登记的不同（含登记的类型之外的密钥，见 HostKeyAlgorithmsFor）
var ErrHostKeyChanged = errors.New("主机密钥与登记的不同")

// ErrHostKeyUnknown 为节点的主机密钥没有登记
var ErrHostKeyUnknown = errors.New("主机密钥没有登记")

// errProbeDone 为探测的哨兵错误：主机密钥回调记下密钥后返回它，握手到此为止，不发送任何凭据
var errProbeDone = errors.New("探测到主机密钥")

// probeHostKeyAlgorithms 为探测时提供的主机密钥算法（顺序即优先级，D19）：服务器有 ed25519 时页面显示 ED25519 的指纹
var probeHostKeyAlgorithms = []string{
	ssh.KeyAlgoED25519,
	ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521,
	ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256,
}

// ProbeHostKey 只做密钥交换：ClientConfig 没有任何认证方法，主机密钥回调记下密钥后返回哨兵错误，握手停在密钥交换，用户名与任何
// 凭据都不发送（服务器的认证回调一次也不会被调用）。timeout 限制整个探测（连接与握手）；ctx 取消时立即结束。错误不带节点的地址
func ProbeHostKey(ctx context.Context, dialer Dialer, addr string, timeout time.Duration) (HostKeyProbe, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return HostKeyProbe{}, withoutAddr(fmt.Errorf("连接节点: %w", err), addr)
	}
	defer conn.Close()
	// 期限与取消都经 ctx：到时关闭连接（不另设连接的读写期限，免得两个计时器同时到期时报出的不是 ctx 的错误）
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	var probed ssh.PublicKey
	config := &ssh.ClientConfig{
		HostKeyAlgorithms: probeHostKeyAlgorithms,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			probed = key
			return errProbeDone
		},
	}
	_, _, _, err = ssh.NewClientConn(conn, addr, config)
	if probed == nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return HostKeyProbe{}, fmt.Errorf("获取主机密钥: %w", ctxErr)
		}
		if err == nil {
			err = errors.New("没有收到主机密钥")
		}
		return HostKeyProbe{}, withoutAddr(fmt.Errorf("获取主机密钥: %w", err), addr)
	}
	return HostKeyProbe{Addr: addr, KeyType: probed.Type(), Fingerprint: ssh.FingerprintSHA256(probed), Key: probed}, nil
}

// HostKeyAlgorithmsFor 返回登记的主机密钥类型对应的算法（之后的每一条连接只提供这些，D19）：ssh-rsa 为 rsa-sha2-512 与
// rsa-sha2-256，ed25519 与 ecdsa 为类型本身；不认识的类型返回 nil
func HostKeyAlgorithmsFor(keyType string) []string {
	switch keyType {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
		return []string{keyType}
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}
	return nil
}

// KnownHosts 为主控的 known_hosts（runtime/cluster/known_hosts，OpenSSH 格式，0600）。所在目录由调用方建好（0700）
type KnownHosts struct {
	path string
	mu   sync.RWMutex
}

// OpenKnownHosts 返回 path 上的 known_hosts（不读文件；文件不存在时等于空表）
func OpenKnownHosts(path string) *KnownHosts { return &KnownHosts{path: path} }

// Pin 登记 addr 的主机密钥：去掉这台的旧行，追加 knownhosts.Line（端口不是 22 时写成 [host]:port），原子写入（0600）
func (k *KnownHosts) Pin(addr string, key ssh.PublicKey) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	lines, err := k.linesExcept(addr)
	if err != nil {
		return err
	}
	lines = append(lines, knownhosts.Line([]string{knownhosts.Normalize(addr)}, key))
	return k.write(lines)
}

// Remove 去掉 addr 的全部行（文件不存在时什么也不做）
func (k *KnownHosts) Remove(addr string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, err := os.Lstat(k.path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	lines, err := k.linesExcept(addr)
	if err != nil {
		return err
	}
	return k.write(lines)
}

// Lookup 查 addr 的登记：known 为登记了这把密钥，changed 为登记了这台但没有这把密钥（含只登记了别的类型的密钥）
func (k *KnownHosts) Lookup(addr string, key ssh.PublicKey) (known, changed bool, err error) {
	k.mu.RLock()
	defer k.mu.RUnlock()
	data, err := k.read()
	if err != nil {
		return false, false, err
	}
	host := knownhosts.Normalize(addr)
	listed := false
	for rest := data; ; {
		marker, hosts, lineKey, _, next, err := ssh.ParseKnownHosts(rest)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, false, errors.New("known_hosts 格式不对")
		}
		rest = next
		if marker != "" || !containsHost(hosts, host) {
			continue
		}
		listed = true
		if bytes.Equal(lineKey.Marshal(), key.Marshal()) {
			return true, false, nil
		}
	}
	return false, listed, nil
}

// Callback 返回严格的主机密钥回调：每次调用都重新读 known_hosts（Pin、Remove 立即生效），knownhosts 的 KeyError 有 Want（登记了
// 这台、密钥不同或类型不同）时报 ErrHostKeyChanged，没有时报 ErrHostKeyUnknown；文件不存在时一律 ErrHostKeyUnknown。文件存在但
// 读不出或格式不对时现在就报错（之后的调用同样报错，连接一律不放行）
func (k *KnownHosts) Callback() (ssh.HostKeyCallback, error) {
	k.mu.RLock()
	_, err := k.callbackLocked()
	k.mu.RUnlock()
	if err != nil {
		return nil, err
	}
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		k.mu.RLock()
		callback, err := k.callbackLocked()
		k.mu.RUnlock()
		if err != nil {
			return err
		}
		if callback == nil {
			return ErrHostKeyUnknown
		}
		err = callback(hostname, remote, key)
		var keyErr *knownhosts.KeyError
		if errors.As(err, &keyErr) {
			if len(keyErr.Want) > 0 {
				return ErrHostKeyChanged
			}
			return ErrHostKeyUnknown
		}
		if err != nil {
			// 其余错误（如吊销的密钥、远端地址拆不开）一律不放行，文案不带地址
			return errors.New("主机密钥校验不通过")
		}
		return nil
	}, nil
}

// callbackLocked 读 known_hosts 建 knownhosts 的回调；文件不存在时返回 nil
func (k *KnownHosts) callbackLocked() (ssh.HostKeyCallback, error) {
	if _, err := os.Lstat(k.path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	callback, err := knownhosts.New(k.path)
	if err != nil {
		return nil, cluster.Pathless(fmt.Errorf("读取 known_hosts: %w", err), filepath.Dir(k.path))
	}
	return callback, nil
}

// read 读整个文件（不存在时为空）
func (k *KnownHosts) read() ([]byte, error) {
	data, err := os.ReadFile(k.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, cluster.Pathless(fmt.Errorf("读取 known_hosts: %w", err), filepath.Dir(k.path))
	}
	return data, nil
}

// linesExcept 返回去掉 addr 的行之后的其余各行（保持原样与顺序；空行去掉，注释与 @ 标记行留着）
func (k *KnownHosts) linesExcept(addr string) ([]string, error) {
	data, err := k.read()
	if err != nil {
		return nil, err
	}
	host := knownhosts.Normalize(addr)
	var kept []string
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "#") && !strings.HasPrefix(trimmed, "@") {
			if fields := strings.Fields(trimmed); containsHost(strings.Split(fields[0], ","), host) {
				continue
			}
		}
		kept = append(kept, line)
	}
	return kept, nil
}

// write 原子写入各行（0600）
func (k *KnownHosts) write(lines []string) error {
	var content strings.Builder
	for _, line := range lines {
		content.WriteString(line)
		content.WriteByte('\n')
	}
	if err := cluster.WriteFileAtomic(k.path, []byte(content.String())); err != nil {
		return cluster.Pathless(fmt.Errorf("写入 known_hosts: %w", err), filepath.Dir(k.path))
	}
	return nil
}

// containsHost 判断 hosts（known_hosts 一行的主机列表，已是 Normalize 的写法）里有没有 host
func containsHost(hosts []string, host string) bool {
	for _, entry := range hosts {
		if entry == host {
			return true
		}
	}
	return false
}

// addrlessError 为去掉了节点地址的错误：Unwrap 仍返回原来的错误（errors.Is 判断超时、取消与各哨兵错误照常成立）
type addrlessError struct {
	text string
	err  error
}

func (e *addrlessError) Error() string { return e.text }
func (e *addrlessError) Unwrap() error { return e.err }

// withoutAddr 返回文案里不带节点地址的错误（D44：节点的地址只在服务器页显示，日志与错误只按名称与 ID 称呼节点）：addr、它的主机
// 部分、错误链里 *net.OpError 的远端地址与 *net.DNSError 的名字都换成“节点”。没有要换的内容时原样返回
func withoutAddr(err error, addr string) error {
	if err == nil {
		return nil
	}
	var olds []string
	add := func(value string) {
		// 太短的值（单个字母的主机名）不换，免得把文案拆碎
		if len(value) >= 3 {
			olds = append(olds, value)
		}
	}
	add(addr)
	if host, port, splitErr := net.SplitHostPort(addr); splitErr == nil {
		add(net.JoinHostPort(host, port))
		add(host)
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Addr != nil {
		remote := opErr.Addr.String()
		add(remote)
		if host, _, splitErr := net.SplitHostPort(remote); splitErr == nil {
			add(host)
		}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		add(dnsErr.Name)
	}
	// 长的先换：主机部分是 host:port 的前缀
	sort.Slice(olds, func(left, right int) bool { return len(olds[left]) > len(olds[right]) })
	text := err.Error()
	rewritten := text
	for _, old := range olds {
		rewritten = strings.ReplaceAll(rewritten, old, "节点")
	}
	if rewritten == text {
		return err
	}
	return &addrlessError{text: rewritten, err: err}
}
