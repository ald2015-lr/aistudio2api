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

// ProbeHostKey 只做密钥交换：ClientConfig 没有任何认证方法，主机密钥回调记下密钥后返回哨兵错误，所以从不发送用户名之外的任何
// 东西（服务器的认证回调一次也不会被调用）。timeout 限制整个探测（连接与握手）；ctx 取消时立即结束
func ProbeHostKey(ctx context.Context, dialer Dialer, addr string, timeout time.Duration) (HostKeyProbe, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return HostKeyProbe{}, fmt.Errorf("连接 %s: %w", addr, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	var probed ssh.PublicKey
	config := &ssh.ClientConfig{
		User:              "probe",
		HostKeyAlgorithms: probeHostKeyAlgorithms,
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			probed = key
			return errProbeDone
		},
	}
	_, _, _, err = ssh.NewClientConn(conn, addr, config)
	if probed == nil {
		if err == nil {
			err = errors.New("没有收到主机密钥")
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return HostKeyProbe{}, fmt.Errorf("获取 %s 的主机密钥: %w", addr, ctxErr)
		}
		return HostKeyProbe{}, fmt.Errorf("获取 %s 的主机密钥: %w", addr, err)
	}
	return HostKeyProbe{Addr: addr, KeyType: probed.Type(), Fingerprint: ssh.FingerprintSHA256(probed), Key: probed}, nil
}

// HostKeyAlgorithmsFor 返回登记的主机密钥类型对应的算法（之后的每一条连接只提供这些，D19）：ssh-rsa 为 rsa-sha2-512 与
// rsa-sha2-256，其余为类型本身；不认识的类型返回 nil
func HostKeyAlgorithmsFor(keyType string) []string {
	switch keyType {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
		return []string{keyType}
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256}
	}
	return nil
}

// KnownHosts 为主控的 known_hosts（runtime/cluster/known_hosts，OpenSSH 格式，0600）。所在目录由调用方建好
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

// Lookup 查 addr 的登记：known 为登记了同一把密钥，changed 为登记了这台但没有这把密钥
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
// 这台、密钥不同）时报 ErrHostKeyChanged，没有时报 ErrHostKeyUnknown；文件不存在时一律 ErrHostKeyUnknown。文件存在但读不出或
// 格式不对时现在就报错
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
		return err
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

// linesExcept 返回去掉 addr 的行之后的其余各行（保持原样与顺序；空行与注释留着）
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
			if fields := strings.Fields(trimmed); len(fields) > 0 && containsHost(strings.Split(fields[0], ","), host) {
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
		return fmt.Errorf("写入 known_hosts: %w", err)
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
