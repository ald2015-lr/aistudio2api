package fleet

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"golang.org/x/crypto/ssh"
)

// ControllerKeyFile 为主控私钥的文件名（与 .pub 一起在 runtime/cluster/secrets/，都是 0600，目录 0700）
const ControllerKeyFile = "controller_ed25519"

// DispatcherPath 为分发器 cluster-ctl 在节点上的路径（root 所有，0755）：主控密钥在节点 aistudio 的 authorized_keys 里的强制命令
const DispatcherPath = "/usr/local/lib/aistudio2api/cluster-ctl"

// ControllerKey 为主控密钥：每个主控一把，只装给节点上的 aistudio（从不装给 root）
type ControllerKey struct {
	// Signer 为私钥（只在内存里给 SSH 认证用；从不输出）
	Signer ssh.Signer
	// AuthorizedLine 为公钥行："ssh-ed25519 AAAA… aistudio2api-controller-<主控 ID>"
	AuthorizedLine string
	// Fingerprint 为公钥的 SHA256 指纹（SHA256:…）
	Fingerprint string
}

// KeyComment 返回主控公钥的注释：aistudio2api-controller-<主控 ID>（分发器 revoke-self 与“一台节点只留一个主控”按它认行）
func KeyComment(controllerID string) string { return "aistudio2api-controller-" + controllerID }

// LoadControllerKey 读主控密钥（secretsDir/controller_ed25519 与 .pub）。create 为真且没有私钥时生成：ed25519（crypto/rand），
// ssh.MarshalPrivateKey 带注释编码成 OpenSSH 格式的 PEM，私钥与 .pub 都是 0600，目录 0700（created 为真）。目录或文件的权限宽于
// 0700/0600 时改回并在 notes 里返回 C1 的提示（集群目录权限过宽…、集群文件权限过宽…）。.pub 缺了或与私钥不符时按私钥重写。
// create 为假且没有私钥时返回 nil：不建目录、不改任何东西。错误不带绝对路径，也不含密钥内容
func LoadControllerKey(secretsDir, controllerID string, create bool) (key *ControllerKey, created bool, notes []string, err error) {
	defer func() { err = cluster.Pathless(err, secretsDir) }()
	if err := cluster.ValidControllerID(controllerID); err != nil {
		return nil, false, nil, err
	}
	keyPath := filepath.Join(secretsDir, ControllerKeyFile)
	if !create {
		if _, err := os.Lstat(keyPath); errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil, nil
		}
	}
	repaired, err := cluster.EnsureDir(secretsDir)
	if err != nil {
		return nil, false, nil, fmt.Errorf("主控密钥目录: %w", err)
	}
	if repaired {
		notes = append(notes, "集群目录权限过宽，已改为 0700 | 目录="+filepath.Base(secretsDir))
	}
	var signer ssh.Signer
	repaired, err = cluster.CheckFileMode(keyPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if !create {
			return nil, false, notes, nil
		}
		signer, err = generateControllerKey(keyPath, controllerID)
		if err != nil {
			return nil, false, notes, err
		}
		created = true
	case err != nil:
		return nil, false, notes, fmt.Errorf("检查主控私钥: %w", err)
	default:
		if repaired {
			notes = append(notes, "集群文件权限过宽，已改为 0600 | 文件="+ControllerKeyFile)
		}
		data, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, false, notes, fmt.Errorf("读取主控私钥: %w", err)
		}
		signer, err = ssh.ParsePrivateKey(data)
		clear(data)
		if err != nil {
			// 不把解析错误原样带出（里面可能有文件内容的片段）
			return nil, false, notes, errors.New("主控私钥格式不对")
		}
		if signer.PublicKey().Type() != ssh.KeyAlgoED25519 {
			return nil, false, notes, errors.New("主控私钥不是 ed25519")
		}
	}
	key = &ControllerKey{
		Signer:         signer,
		AuthorizedLine: authorizedLine(signer.PublicKey(), controllerID),
		Fingerprint:    ssh.FingerprintSHA256(signer.PublicKey()),
	}
	pubNotes, err := ensurePublicFile(keyPath+".pub", key.AuthorizedLine)
	notes = append(notes, pubNotes...)
	if err != nil {
		return nil, created, notes, err
	}
	return key, created, notes, nil
}

// generateControllerKey 生成主控私钥并原子写入 path（0600）
func generateControllerKey(path, controllerID string) (ssh.Signer, error) {
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("生成主控密钥: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(private, KeyComment(controllerID))
	if err != nil {
		return nil, fmt.Errorf("编码主控密钥: %w", err)
	}
	encoded := pem.EncodeToMemory(block)
	clear(block.Bytes)
	err = cluster.WriteFileAtomic(path, encoded)
	clear(encoded)
	if err != nil {
		return nil, fmt.Errorf("写入主控私钥: %w", err)
	}
	return ssh.NewSignerFromKey(private)
}

// ensurePublicFile 检查 .pub：权限宽于 0600 时改回（返回提示）；缺了或内容与 line 不同时原子重写
func ensurePublicFile(path, line string) (notes []string, err error) {
	want := line + "\n"
	repaired, err := cluster.CheckFileMode(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("检查主控公钥: %w", err)
	default:
		if repaired {
			notes = append(notes, "集群文件权限过宽，已改为 0600 | 文件="+ControllerKeyFile+".pub")
		}
		if data, err := os.ReadFile(path); err == nil && string(data) == want {
			return notes, nil
		}
	}
	if err := cluster.WriteFileAtomic(path, []byte(want)); err != nil {
		return notes, fmt.Errorf("写入主控公钥: %w", err)
	}
	return notes, nil
}

// authorizedLine 返回公钥行（类型 base64 注释）
func authorizedLine(public ssh.PublicKey, controllerID string) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(public))) + " " + KeyComment(controllerID)
}

// RestrictedKeyLine 返回装进节点 aistudio 的 authorized_keys 的一行（§0.9 第 2 项，一行，逗号之间没有空格）：
//
//	command="/usr/local/lib/aistudio2api/cluster-ctl",restrict,port-forwarding,permitopen="127.0.0.1:<端口>",permitlisten="127.0.0.1:1",from="<主控 IP>" ssh-ed25519 AAAA… aistudio2api-controller-<主控 ID>
//
// fromIP 为空时不写 from=（用户勾选“主控的公网 IP 会变”，D52）；permitlisten="127.0.0.1:1" 总是写（远程转发只能要 1 号端口，
// sshd 不给普通用户绑定）。key 为空、nodePort 不在 1–65535 或 fromIP 不是 IP 字面量时返回空串（调用方当作错误）
func RestrictedKeyLine(key *ControllerKey, nodePort int, fromIP string) string {
	if key == nil || key.AuthorizedLine == "" || nodePort < 1 || nodePort > 65535 {
		return ""
	}
	options := `command="` + DispatcherPath + `",restrict,port-forwarding,permitopen="127.0.0.1:` + strconv.Itoa(nodePort) +
		`",permitlisten="127.0.0.1:1"`
	if fromIP != "" {
		ip := net.ParseIP(fromIP)
		if ip == nil {
			return ""
		}
		options += `,from="` + ip.String() + `"`
	}
	return options + " " + key.AuthorizedLine
}

// ReadControllerPublic 只读主控公钥行与指纹（设置页显示用）：不建目录、不改权限、不读私钥。没有 .pub 时 ok 为假、不报错；
// line 为文件的第一行（去掉首尾空白）
func ReadControllerPublic(secretsDir string) (line, fingerprint string, ok bool, err error) {
	data, err := os.ReadFile(filepath.Join(secretsDir, ControllerKeyFile+".pub"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, cluster.Pathless(fmt.Errorf("读取主控公钥: %w", err), secretsDir)
	}
	first, _, _ := bytes.Cut(data, []byte("\n"))
	public, _, _, _, err := ssh.ParseAuthorizedKey(first)
	if err != nil {
		return "", "", false, errors.New("主控公钥格式不对")
	}
	return strings.TrimSpace(string(first)), ssh.FingerprintSHA256(public), true, nil
}
