package cluster

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// testFingerprint 返回运行时算出的一个规范指纹（SHA256: 加 43 个 base64 字符）
func testFingerprint(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// testNodeRecord 返回一条有效的节点记录
func testNodeRecord() NodeRecord {
	return NodeRecord{
		Name: "n1", Host: "node1.example.com", SSHPort: 22, LoginUser: "root", InstallDir: "/opt/aistudio2api", NodePort: 2048,
		KeyType: "ssh-ed25519", Fingerprint: testFingerprint("node1"), FingerprintVerified: true, State: NodeRecordReady,
		AddedAt: time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC), CapacityOverride: 12, RestrictFrom: true, ControllerIP: "127.0.0.1",
		Arch: "x86_64", OS: "ubuntu 22.04", GLIBC: "2.35", CPUs: 16, MemTotalMB: 64000, AuthorizedKeys: ".ssh/authorized_keys",
		InstallDirState: "absent", RootSetupDone: true, KeyInstalled: true, BinarySHA256: strings.Repeat("ab", 32),
	}
}

// TestNodeRecordRoundTrip 节点记录经 SetNodeRecord → WriteControllerState → ReadControllerState → NodeRecords 读回相同；JSON 字段名；
// 无效的 ID 或记录不写入；读不出来的记录不返回、错误里列出节点 ID；DeleteNodeRecord
func TestNodeRecordRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cluster", ControllerStateFile)
	state, err := NewControllerState(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if records, err := state.NodeRecords(); err != nil || records == nil || len(records) != 0 {
		t.Fatalf("没有节点时 = %v err=%v", records, err)
	}
	record := testNodeRecord()
	second := testNodeRecord()
	second.Name, second.Host, second.State, second.Fingerprint = "节点-2", "127.0.0.1", NodeRecordProvisioning, testFingerprint("node2")
	second.NodePort, second.RootSetupDone, second.KeyInstalled, second.ControllerIP, second.BinarySHA256 = 0, false, false, "", ""
	if err := state.SetNodeRecord("n-0a1b2c3d", record); err != nil {
		t.Fatal(err)
	}
	if err := state.SetNodeRecord("n-0a1b2c3e", second); err != nil {
		t.Fatal(err)
	}
	if err := WriteControllerState(path, state); err != nil {
		t.Fatal(err)
	}
	read, exists, err := ReadControllerState(path)
	if err != nil || !exists {
		t.Fatalf("读取：exists=%t err=%v", exists, err)
	}
	records, err := read.NodeRecords()
	if err != nil || len(records) != 2 || records["n-0a1b2c3d"] != record || records["n-0a1b2c3e"] != second {
		t.Fatalf("读回 = %+v err=%v", records, err)
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(read.Nodes["n-0a1b2c3d"], &fields); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	want := []string{"added_at", "arch", "authorized_keys", "auto_assign", "binary_sha256", "capacity_override", "controller_ip", "cpus",
		"disable_root_password_login", "fingerprint", "fingerprint_verified", "glibc", "host", "install_dir", "install_dir_state",
		"key_installed", "key_type", "login_user", "mem_total_mb", "name", "node_port", "os", "restrict_from", "root_setup_done", "ssh_port",
		"state", "ufw_controller_only"}
	// 字段表是固定的：加字段（尤其是秘密）要同时改这里
	if !slices.Equal(keys, want) {
		t.Fatalf("节点记录的字段 = %v\n期望 %v", keys, want)
	}

	// 无效的 ID 或记录：报错、不写入
	for _, test := range []struct {
		id     string
		record func(*NodeRecord)
	}{
		{id: "node-1", record: func(*NodeRecord) {}},
		{id: "n-0a1b2c3f", record: func(record *NodeRecord) { record.Name = "a|b" }},
		{id: "n-0a1b2c3f", record: func(record *NodeRecord) { record.State = "running" }},
		{id: "n-0a1b2c3f", record: func(record *NodeRecord) { record.InstallDir = "/tmp/x" }},
		{id: "n-0a1b2c3f", record: func(record *NodeRecord) { record.Fingerprint = strings.TrimPrefix(record.Fingerprint, "SHA256:") }},
		{id: "n-0a1b2c3f", record: func(record *NodeRecord) { record.CapacityOverride = MaxCapacityOverride + 1 }},
		{id: "n-0a1b2c3f", record: func(record *NodeRecord) { record.NodePort = 65536 }},
		{id: "n-0a1b2c3f", record: func(record *NodeRecord) { record.SSHPort = 0 }},
		{id: "n-0a1b2c3f", record: func(record *NodeRecord) { record.LoginUser = "Root" }},
		{id: "n-0a1b2c3f", record: func(record *NodeRecord) { record.Host = "-x" }},
	} {
		bad := testNodeRecord()
		test.record(&bad)
		if err := read.SetNodeRecord(test.id, bad); err == nil {
			t.Fatalf("应拒绝 %s %+v", test.id, bad)
		}
	}
	if len(read.Nodes) != 2 {
		t.Fatalf("拒绝的记录不应写入：%d 条", len(read.Nodes))
	}

	// 读不出来的记录：不返回，错误里列出节点 ID（ID 本身不对的不回显）
	read.Nodes["n-ffff0000"] = json.RawMessage(`{"name":"bad|name"}`)
	read.Nodes["n-ffff0001"] = json.RawMessage(`[1,2]`)
	read.Nodes["../x-secret"] = json.RawMessage(`{}`)
	records, err = read.NodeRecords()
	if len(records) != 2 || err == nil || !strings.Contains(err.Error(), "n-ffff0000、n-ffff0001") || strings.Contains(err.Error(), "x-secret") {
		t.Fatalf("读不出来的记录：%d 条 err=%v", len(records), err)
	}
	read.DeleteNodeRecord("n-ffff0000")
	read.DeleteNodeRecord("n-ffff0001")
	read.DeleteNodeRecord("../x-secret")
	read.DeleteNodeRecord("n-00000000")
	read.DeleteNodeRecord("n-0a1b2c3e")
	if records, err := read.NodeRecords(); err != nil || len(records) != 1 || records["n-0a1b2c3d"] != record {
		t.Fatalf("删除之后 = %+v err=%v", records, err)
	}
	var empty ControllerState
	empty.DeleteNodeRecord("n-0a1b2c3d")
	if err := empty.SetNodeRecord("n-0a1b2c3d", record); err != nil || len(empty.Nodes) != 1 {
		t.Fatalf("Nodes 为 nil 时也能写入：%v", err)
	}
}

// TestNodeInputValidation 节点输入的校验（SEC5 的注入表与 D50 的安装目录允许列表）：每一行的错误都不回显输入
func TestNodeInputValidation(t *testing.T) {
	rootHome := "/" + "root"
	userHome := "/home/" + "ubuntu" + "/x"
	long := "/opt/" + strings.Repeat("a", 195)
	for _, test := range []struct {
		field string
		check func(string) error
		value string
		ok    bool
	}{
		{"install_dir", ValidateInstallDir, "/opt/aistudio2api", true},
		{"install_dir", ValidateInstallDir, "/srv/a/b", true},
		{"install_dir", ValidateInstallDir, "/data/aistudio2api", true},
		{"install_dir", ValidateInstallDir, "/www/wwwroot/x", true},
		{"install_dir", ValidateInstallDir, "/opt/a.b_c-d/...x", true},
		{"install_dir", ValidateInstallDir, long, true},
		{"install_dir", ValidateInstallDir, long + "a", false},
		{"install_dir", ValidateInstallDir, "/opt/x;rm -rf", false},
		{"install_dir", ValidateInstallDir, "/opt/$(id)", false},
		{"install_dir", ValidateInstallDir, "/opt/`id`", false},
		{"install_dir", ValidateInstallDir, "/opt/../etc", false},
		{"install_dir", ValidateInstallDir, "/opt/x/..", false},
		{"install_dir", ValidateInstallDir, "/opt/./x", false},
		{"install_dir", ValidateInstallDir, "/opt/x\ny", false},
		{"install_dir", ValidateInstallDir, "/opt/a b", false},
		{"install_dir", ValidateInstallDir, "/opt//x", false},
		{"install_dir", ValidateInstallDir, "/opt/x/", false},
		{"install_dir", ValidateInstallDir, "/", false},
		{"install_dir", ValidateInstallDir, "", false},
		{"install_dir", ValidateInstallDir, "opt/x", false},
		{"install_dir", ValidateInstallDir, "/opt", false},
		{"install_dir", ValidateInstallDir, "/www/wwwroot", false},
		{"install_dir", ValidateInstallDir, "/www/other", false},
		{"install_dir", ValidateInstallDir, "/etc/x", false},
		{"install_dir", ValidateInstallDir, rootHome, false},
		{"install_dir", ValidateInstallDir, rootHome + "/x", false},
		{"install_dir", ValidateInstallDir, userHome, false},
		{"install_dir", ValidateInstallDir, "/usr/local/sbin", false},
		{"install_dir", ValidateInstallDir, "/usr/local/bin", false},
		{"install_dir", ValidateInstallDir, "/usr/local/lib/aistudio2api", false},
		{"install_dir", ValidateInstallDir, "/tmp/x", false},
		{"install_dir", ValidateInstallDir, "/var/tmp/x", false},
		{"install_dir", ValidateInstallDir, "/dev/shm/x", false},
		{"install_dir", ValidateInstallDir, "/var/spool/x", false},
		{"install_dir", ValidateInstallDir, "/opt/节点", false},

		{"name", ValidateNodeName, "n1", true},
		{"name", ValidateNodeName, "节点-1.a_b", true},
		{"name", ValidateNodeName, strings.Repeat("节", 32), true},
		{"name", ValidateNodeName, strings.Repeat("节", 33), false},
		{"name", ValidateNodeName, "", false},
		{"name", ValidateNodeName, `a"b`, false},
		{"name", ValidateNodeName, "a'b", false},
		{"name", ValidateNodeName, "a|b", false},
		{"name", ValidateNodeName, "a b", false},
		{"name", ValidateNodeName, "a\nb", false},
		{"name", ValidateNodeName, "a；b", false},

		{"user", ValidateLoginUser, "root", true},
		{"user", ValidateLoginUser, "ubuntu", true},
		{"user", ValidateLoginUser, "_svc-1", true},
		{"user", ValidateLoginUser, "Root", false},
		{"user", ValidateLoginUser, "a b", false},
		{"user", ValidateLoginUser, "1abc", false},
		{"user", ValidateLoginUser, "a;id", false},
		{"user", ValidateLoginUser, "a" + strings.Repeat("b", 32), false},
		{"user", ValidateLoginUser, "", false},

		{"host", ValidateNodeHost, "node1.example.com", true},
		{"host", ValidateNodeHost, "127.0.0.1", true},
		{"host", ValidateNodeHost, "example", true},
		{"host", ValidateNodeHost, strings.Repeat("a", 63) + ".example.com", true},
		{"host", ValidateNodeHost, strings.Repeat("a", 64) + ".example.com", false},
		{"host", ValidateNodeHost, strings.Repeat(strings.Repeat("a", 62)+".", 4) + "a", true},
		{"host", ValidateNodeHost, strings.Repeat(strings.Repeat("a", 62)+".", 4) + "ab", false},
		{"host", ValidateNodeHost, "a..b", false},
		{"host", ValidateNodeHost, "-x", false},
		{"host", ValidateNodeHost, "x-.example.com", false},
		{"host", ValidateNodeHost, "node1.example.com.", false},
		{"host", ValidateNodeHost, "node1.example.com:22", false},
		{"host", ValidateNodeHost, "[127.0.0.1]", false},
		{"host", ValidateNodeHost, "node1.example.com;id", false},
		{"host", ValidateNodeHost, "node1.example.com\n", false},
		{"host", ValidateNodeHost, "user@node1.example.com", false},
		{"host", ValidateNodeHost, "", false},

		{"fingerprint", func(value string) error { _, err := NormalizeFingerprint(value); return err }, testFingerprint("a"), true},
		{"fingerprint", func(value string) error { _, err := NormalizeFingerprint(value); return err },
			testFingerprint("a")[:20] + "\n" + testFingerprint("a")[20:], false},
		{"fingerprint", func(value string) error { _, err := NormalizeFingerprint(value); return err }, testFingerprint("a")[:49], false},
		{"fingerprint", func(value string) error { _, err := NormalizeFingerprint(value); return err }, testFingerprint("a") + "A", false},
		{"fingerprint", func(value string) error { _, err := NormalizeFingerprint(value); return err }, "MD5:" + testFingerprint("a")[7:], false},
		{"fingerprint", func(value string) error { _, err := NormalizeFingerprint(value); return err }, testFingerprint("a")[:49] + "!", false},
	} {
		err := test.check(test.value)
		if test.ok != (err == nil) {
			t.Errorf("%s %q：err=%v，期望通过=%t", test.field, test.value, err, test.ok)
			continue
		}
		if err != nil && len(test.value) > 4 && test.value != "/www/wwwroot" && strings.Contains(err.Error(), test.value) {
			t.Errorf("%s 的错误不应回显输入：%v", test.field, err)
		}
	}
	for _, port := range []int{1, 22, 65535} {
		if err := ValidateSSHPort(port); err != nil {
			t.Errorf("端口 %d 应有效：%v", port, err)
		}
	}
	for _, port := range []int{0, -1, 65536} {
		if err := ValidateSSHPort(port); err == nil {
			t.Errorf("端口 %d 应拒绝", port)
		}
	}

	// 指纹的规范化：去首尾空白、补 SHA256: 前缀、去 = 填充
	fingerprint := testFingerprint("a")
	for _, input := range []string{fingerprint, " " + fingerprint + "\n", strings.TrimPrefix(fingerprint, "SHA256:"), fingerprint + "=",
		strings.TrimPrefix(fingerprint, "SHA256:") + "="} {
		if got, err := NormalizeFingerprint(input); err != nil || got != fingerprint {
			t.Errorf("NormalizeFingerprint(%q) = %q err=%v，期望 %q", input, got, err, fingerprint)
		}
	}
}

// TestNewNodeID 新节点 ID 为 n- 加 8 位小写十六进制，ValidNodeID 接受；100 个不重复
func TestNewNodeID(t *testing.T) {
	pattern := regexp.MustCompile(`^n-[0-9a-f]{8}$`)
	seen := make(map[string]bool)
	for range 100 {
		id, err := NewNodeID()
		if err != nil || !pattern.MatchString(id) || ValidNodeID(id) != nil {
			t.Fatalf("NewNodeID() = %q err=%v", id, err)
		}
		if seen[id] {
			t.Fatalf("节点 ID 重复：%s", id)
		}
		seen[id] = true
	}
}

// unexportedNodeSecretsHolder 把节点秘密放在未导出字段里（值、指针、切片与 map 的元素、未导出字段里的导出字段）
type unexportedNodeSecretsHolder struct {
	name    string
	secrets NodeSecrets
	pointer *NodeSecrets
	list    []NodeSecrets
	byID    map[string]NodeSecrets
	nested  struct{ Secrets NodeSecrets }
}

// TestNodeSecretsNeverFormatted 节点秘密在 fmt 的各种动词（含不合用的动词的回显）、放在结构体的导出与未导出字段里、Sprint、
// Sprintln、Errorf、slog（文本与 JSON）与 json.Marshal 里一律是 [redacted] 或地址，不出现原文、十六进制或逐字节的十进制；
// 只有 EncodeFile 写出原文，json.Unmarshal 读回同样的三项；错误的版本与格式报错、不回显取值
func TestNodeSecretsNeverFormatted(t *testing.T) {
	token, err := NewNodeToken()
	if err != nil {
		t.Fatal(err)
	}
	secrets := NewNodeSecrets(token, "key-"+token[:16], token[16:48])
	plains := []string{secrets.NodeToken(), secrets.APIKey(), secrets.AdminToken()}
	if plains[0] != token || plains[1] != "key-"+token[:16] || plains[2] != token[16:48] {
		t.Fatalf("取值 = %q", plains)
	}
	exported := struct {
		Name    string
		Secrets NodeSecrets
		Pointer *NodeSecrets
	}{Name: "n1", Secrets: secrets, Pointer: &secrets}
	hidden := unexportedNodeSecretsHolder{name: "n1", secrets: secrets, pointer: &secrets, list: []NodeSecrets{secrets},
		byID: map[string]NodeSecrets{"n-1": secrets}}
	hidden.nested.Secrets = secrets
	var texts []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%p", "%t"} {
		texts = append(texts, fmt.Sprintf(verb, secrets), fmt.Sprintf(verb, &secrets), fmt.Sprintf(verb, exported),
			fmt.Sprintf(verb, hidden), fmt.Sprintf(verb, &hidden))
	}
	texts = append(texts, fmt.Sprint(secrets), fmt.Sprint(&secrets), fmt.Sprintln(exported), fmt.Sprint(hidden), fmt.Sprintln(&hidden),
		fmt.Errorf("包装：%v", hidden).Error(), secrets.String(), secrets.GoString())
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("节点秘密", "secrets", secrets, "pointer", &secrets, "holder", hidden, "ref", &hidden)
	slog.New(slog.NewJSONHandler(&logs, nil)).Info("节点秘密", "secrets", secrets, "pointer", &secrets, "holder", hidden, "ref", &hidden)
	texts = append(texts, logs.String())
	for _, value := range []any{secrets, &secrets, exported, hidden} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, string(data))
	}
	var leaks []string
	for _, plain := range plains {
		var decimal []string
		for _, value := range []byte(plain[:6]) {
			decimal = append(decimal, fmt.Sprint(value))
		}
		leaks = append(leaks, plain[:10], fmt.Sprintf("%x", plain[:6]), fmt.Sprintf("%X", plain[:6]), strings.Join(decimal, " "),
			strings.Join(decimal, ","))
	}
	for _, text := range texts {
		for _, leak := range leaks {
			if strings.Contains(text, leak) {
				t.Fatalf("输出里有秘密（%q）：%s", leak, text)
			}
		}
	}
	if data, _ := json.Marshal(secrets); string(data) != `"[redacted]"` {
		t.Fatalf("json.Marshal = %s", data)
	}

	// 写文件只经 EncodeFile；ReadJSON（json.Unmarshal）读回同样的三项
	data, err := secrets.EncodeFile()
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"version\": 1,\n  \"node_token\": \"" + plains[0] + "\",\n  \"api_key\": \"" + plains[1] +
		"\",\n  \"admin_token\": \"" + plains[2] + "\"\n}\n"
	if string(data) != want {
		t.Fatalf("EncodeFile = %s", data)
	}
	path := filepath.Join(t.TempDir(), "n-1.json")
	if err := WriteFileAtomic(path, data); err != nil {
		t.Fatal(err)
	}
	var loaded NodeSecrets
	if exists, err := ReadJSON(path, &loaded); err != nil || !exists {
		t.Fatalf("ReadJSON exists=%t err=%v", exists, err)
	}
	if loaded.NodeToken() != plains[0] || loaded.APIKey() != plains[1] || loaded.AdminToken() != plains[2] {
		t.Fatal("读回的取值不同")
	}
	var zero NodeSecrets
	if zero.NodeToken() != "" || zero.APIKey() != "" || zero.AdminToken() != "" {
		t.Fatal("零值的三项应为空")
	}
	for _, bad := range []string{
		`{"version":2,"node_token":"` + plains[0] + `","api_key":"","admin_token":""}`,
		`{"node_token":"` + plains[0] + `"}`,
		`{"version":1,"node_token":["` + plains[0] + `"]}`,
		`"[redacted]"`, `null`, `1`,
	} {
		var decoded NodeSecrets
		err := json.Unmarshal([]byte(bad), &decoded)
		if err == nil || strings.Contains(err.Error(), plains[0][:10]) || decoded.NodeToken() != "" {
			t.Fatalf("%s 应报错、不回显：%v", bad, err)
		}
	}
}
