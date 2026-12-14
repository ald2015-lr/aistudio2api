package fleet

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/pem"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// testControllerID 返回运行时生成的主控 ID（c- 加 16 位小写十六进制）
func testControllerID(t testing.TB) string {
	t.Helper()
	buffer := make([]byte, 8)
	if _, err := rand.Read(buffer); err != nil {
		t.Fatal(err)
	}
	return "c-" + hex.EncodeToString(buffer)
}

// fileMode 返回 path 的权限位
func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

var fingerprintPattern = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)

func TestControllerKeyCreate(t *testing.T) {
	secrets := filepath.Join(t.TempDir(), "runtime", "cluster", "secrets")
	id := testControllerID(t)
	key, created, notes, err := LoadControllerKey(secrets, id, true)
	if err != nil {
		t.Fatal(err)
	}
	if !created || len(notes) != 0 || key == nil {
		t.Fatalf("created=%v notes=%q key=%v", created, notes, key)
	}
	keyPath := filepath.Join(secrets, ControllerKeyFile)
	if runtime.GOOS != "windows" {
		if mode := fileMode(t, secrets); mode != 0o700 {
			t.Fatalf("目录权限 %o", mode)
		}
		for _, path := range []string{keyPath, keyPath + ".pub"} {
			if mode := fileMode(t, path); mode != 0o600 {
				t.Fatalf("%s 权限 %o", filepath.Base(path), mode)
			}
		}
	}
	data, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "OPENSSH PRIVATE KEY" {
		t.Fatalf("私钥不是 OpenSSH 格式的 PEM")
	}
	parsed, err := ssh.ParsePrivateKey(data)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(parsed.PublicKey().Marshal(), key.Signer.PublicKey().Marshal()) {
		t.Fatal("文件里的私钥与返回的不同")
	}
	if parsed.PublicKey().Type() != ssh.KeyAlgoED25519 {
		t.Fatalf("类型 %s", parsed.PublicKey().Type())
	}
	comment := "aistudio2api-controller-" + id
	if KeyComment(id) != comment || !strings.HasPrefix(key.AuthorizedLine, "ssh-ed25519 AAAA") ||
		!strings.HasSuffix(key.AuthorizedLine, " "+comment) {
		t.Fatalf("公钥行 %q", key.AuthorizedLine)
	}
	public, gotComment, _, _, err := ssh.ParseAuthorizedKey([]byte(key.AuthorizedLine))
	if err != nil || gotComment != comment || !bytes.Equal(public.Marshal(), parsed.PublicKey().Marshal()) {
		t.Fatalf("公钥行解析：%v %q", err, gotComment)
	}
	pub, err := os.ReadFile(keyPath + ".pub")
	if err != nil || string(pub) != key.AuthorizedLine+"\n" {
		t.Fatalf(".pub 内容 %q %v", pub, err)
	}
	if !fingerprintPattern.MatchString(key.Fingerprint) || key.Fingerprint != ssh.FingerprintSHA256(public) {
		t.Fatalf("指纹 %q", key.Fingerprint)
	}

	again, created, notes, err := LoadControllerKey(secrets, id, true)
	if err != nil || created || len(notes) != 0 || again.Fingerprint != key.Fingerprint || again.AuthorizedLine != key.AuthorizedLine {
		t.Fatalf("再读：created=%v notes=%q err=%v", created, notes, err)
	}

	// .pub 被删或改坏时按私钥重写
	if err := os.WriteFile(keyPath+".pub", []byte("broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := LoadControllerKey(secrets, id, false); err != nil {
		t.Fatal(err)
	}
	if pub, _ := os.ReadFile(keyPath + ".pub"); string(pub) != key.AuthorizedLine+"\n" {
		t.Fatalf(".pub 没有按私钥重写：%q", pub)
	}
}

func TestControllerKeyModesRepaired(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("本系统不按权限位校验")
	}
	secrets := filepath.Join(t.TempDir(), "secrets")
	id := testControllerID(t)
	key, _, _, err := LoadControllerKey(secrets, id, true)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(secrets, ControllerKeyFile)
	for path, mode := range map[string]os.FileMode{keyPath: 0o644, keyPath + ".pub": 0o644, secrets: 0o755} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	again, created, notes, err := LoadControllerKey(secrets, id, false)
	if err != nil || created || again == nil || again.Fingerprint != key.Fingerprint {
		t.Fatalf("created=%v err=%v", created, err)
	}
	want := []string{
		"集群目录权限过宽，已改为 0700 | 目录=secrets",
		"集群文件权限过宽，已改为 0600 | 文件=" + ControllerKeyFile,
		"集群文件权限过宽，已改为 0600 | 文件=" + ControllerKeyFile + ".pub",
	}
	if strings.Join(notes, "\n") != strings.Join(want, "\n") {
		t.Fatalf("notes = %q", notes)
	}
	if fileMode(t, secrets) != 0o700 || fileMode(t, keyPath) != 0o600 || fileMode(t, keyPath+".pub") != 0o600 {
		t.Fatal("权限没有改回")
	}
}

func TestControllerKeyNoCreate(t *testing.T) {
	root := t.TempDir()
	secrets := filepath.Join(root, "runtime", "cluster", "secrets")
	key, created, notes, err := LoadControllerKey(secrets, testControllerID(t), false)
	if err != nil || key != nil || created || len(notes) != 0 {
		t.Fatalf("key=%v created=%v notes=%q err=%v", key, created, notes, err)
	}
	if _, err := os.Lstat(filepath.Join(root, "runtime")); !os.IsNotExist(err) {
		t.Fatalf("create 为假时不应建目录：%v", err)
	}
	if _, _, _, err := LoadControllerKey(secrets, "c-XYZ", true); err == nil {
		t.Fatal("不合法的主控 ID 应报错")
	}
	if _, err := os.Lstat(filepath.Join(root, "runtime")); !os.IsNotExist(err) {
		t.Fatalf("主控 ID 不对时不应建目录：%v", err)
	}
	// 私钥损坏：报错且不带文件内容
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(secrets, ControllerKeyFile), []byte("not-a-key-content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, _, err = LoadControllerKey(secrets, testControllerID(t), false)
	if err == nil || strings.Contains(err.Error(), "not-a-key-content") || strings.Contains(err.Error(), root) {
		t.Fatalf("损坏的私钥：%v", err)
	}
}

func TestRestrictedKeyLine(t *testing.T) {
	key, _, _, err := LoadControllerKey(filepath.Join(t.TempDir(), "secrets"), testControllerID(t), true)
	if err != nil {
		t.Fatal(err)
	}
	const options = `command="/usr/local/lib/aistudio2api/cluster-ctl",restrict,port-forwarding,permitopen="127.0.0.1:2048",permitlisten="127.0.0.1:1"`
	if got, want := RestrictedKeyLine(key, 2048, "127.0.0.1"), options+`,from="127.0.0.1" `+key.AuthorizedLine; got != want {
		t.Fatalf("带 from=：\n%s\n想要\n%s", got, want)
	}
	if got, want := RestrictedKeyLine(key, 2048, ""), options+" "+key.AuthorizedLine; got != want {
		t.Fatalf("不带 from=：\n%s\n想要\n%s", got, want)
	}
	if got := RestrictedKeyLine(key, 2048, "0:0:0:0:0:0:0:1"); !strings.Contains(got, `,from="::1" `) {
		t.Fatalf("IPv6 写成规范形式：%s", got)
	}
	for _, line := range []string{RestrictedKeyLine(key, 2048, "127.0.0.1"), RestrictedKeyLine(key, 2048, "")} {
		if !strings.Contains(line, `permitlisten="127.0.0.1:1"`) || strings.Count(line, "\n") != 0 {
			t.Fatalf("permitlisten 总是要写、只有一行：%s", line)
		}
		// 选项之间没有空格：authorized_keys 的选项段到第一个空格为止
		if fields := strings.Fields(line); len(fields) != 4 || fields[1] != "ssh-ed25519" {
			t.Fatalf("字段 %q", fields)
		}
	}
	for name, got := range map[string]string{
		"nil key":    RestrictedKeyLine(nil, 2048, ""),
		"port 0":     RestrictedKeyLine(key, 0, ""),
		"port 65536": RestrictedKeyLine(key, 65536, ""),
		"bad ip":     RestrictedKeyLine(key, 2048, `127.0.0.1",command="x`),
		"host name":  RestrictedKeyLine(key, 2048, "node1.example.com"),
	} {
		if got != "" {
			t.Fatalf("%s 应返回空串：%s", name, got)
		}
	}
}

func TestReadControllerPublicReadOnly(t *testing.T) {
	root := t.TempDir()
	secrets := filepath.Join(root, "secrets")
	line, fingerprint, ok, err := ReadControllerPublic(secrets)
	if err != nil || ok || line != "" || fingerprint != "" {
		t.Fatalf("没有密钥时：%q %q %v %v", line, fingerprint, ok, err)
	}
	if _, err := os.Lstat(secrets); !os.IsNotExist(err) {
		t.Fatalf("不应建目录：%v", err)
	}
	key, _, _, err := LoadControllerKey(secrets, testControllerID(t), true)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(secrets, ControllerKeyFile)
	if runtime.GOOS != "windows" {
		if err := os.Chmod(keyPath, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(secrets, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	line, fingerprint, ok, err = ReadControllerPublic(secrets)
	if err != nil || !ok || line != key.AuthorizedLine || fingerprint != key.Fingerprint {
		t.Fatalf("读公钥：%q %q %v %v", line, fingerprint, ok, err)
	}
	if runtime.GOOS != "windows" && (fileMode(t, keyPath) != 0o644 || fileMode(t, secrets) != 0o755) {
		t.Fatal("只读的 ReadControllerPublic 改了权限")
	}
	if err := os.WriteFile(keyPath+".pub", []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := ReadControllerPublic(secrets); err == nil || ok {
		t.Fatalf("损坏的 .pub 应报错：%v", err)
	}
}
