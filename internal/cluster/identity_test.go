package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// identityTestNow 为测试写进身份文件的固定时刻
var identityTestNow = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// testNodeIdentity 返回一份有效的节点身份（令牌在运行时拼出，测试源码里不出现 64 位十六进制）
func testNodeIdentity() NodeIdentity {
	return NodeIdentity{
		Version: 1, NodeID: "n-0a1b2c3d", ControllerID: "c-0123456789abcdef", NodeToken: strings.Repeat("ab", 32),
		CreatedAt: identityTestNow,
	}
}

// TestNodeIdentityRoundTrip 写入的节点身份读回相同；目录 0700、文件 0600；JSON 字段名与格式版本
func TestNodeIdentityRoundTrip(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "runtime", "cluster")
	path := filepath.Join(directory, NodeIdentityFile)
	identity := testNodeIdentity()
	if err := WriteNodeIdentity(path, identity); err != nil {
		t.Fatal(err)
	}
	assertPerm(t, directory, 0o700)
	assertPerm(t, path, 0o600)
	read, exists, notes, err := ReadNodeIdentity(path)
	if err != nil || !exists || len(notes) != 0 {
		t.Fatalf("读回：exists=%t notes=%v err=%v", exists, notes, err)
	}
	if read.Version != 1 || read.NodeID != identity.NodeID || read.ControllerID != identity.ControllerID ||
		read.NodeToken != identity.NodeToken || !read.CreatedAt.Equal(identity.CreatedAt) {
		t.Fatalf("读回的节点身份不同：%+v", read)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"version", "node_id", "controller_id", "node_token", "created_at"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("node.json 缺少 %s：%s", key, data)
		}
	}
	if len(fields) != 5 {
		t.Fatalf("node.json 只应有 5 个字段：%s", data)
	}

	invalid := identity
	invalid.NodeToken = ""
	if err := WriteNodeIdentity(path, invalid); err == nil {
		t.Fatal("无效的节点身份不应写入")
	}
	if again, _, _, err := ReadNodeIdentity(path); err != nil || again.NodeToken != identity.NodeToken {
		t.Fatalf("写入失败时原文件应保持原样：%v", err)
	}
}

// TestNodeIdentityValidation 各字段的格式：错误文案写出字段名、不回显取值
func TestNodeIdentityValidation(t *testing.T) {
	if err := testNodeIdentity().Validate(); err != nil {
		t.Fatalf("有效的节点身份校验失败：%v", err)
	}
	for _, id := range []string{"n-0a1b", "n-" + strings.Repeat("f", 32)} {
		identity := testNodeIdentity()
		identity.NodeID = id
		if err := identity.Validate(); err != nil {
			t.Fatalf("节点 ID 长度在 4 到 32 位之内应有效：%v", err)
		}
	}
	for _, test := range []struct {
		name   string
		field  string
		value  string
		mutate func(*NodeIdentity, string)
	}{
		{name: "version 0", field: "version", value: "0", mutate: func(identity *NodeIdentity, value string) { identity.Version, _ = strconv.Atoi(value) }},
		{name: "version 2", field: "version", value: "2", mutate: func(identity *NodeIdentity, value string) { identity.Version, _ = strconv.Atoi(value) }},
		{name: "节点 ID 大写", field: "node_id", value: "n-XYZ", mutate: setNodeID},
		{name: "节点 ID 前缀", field: "node_id", value: "node-1", mutate: setNodeID},
		{name: "节点 ID 太短", field: "node_id", value: "n-0ab", mutate: setNodeID},
		{name: "节点 ID 太长", field: "node_id", value: "n-" + strings.Repeat("e", 33), mutate: setNodeID},
		{name: "节点 ID 为空", field: "node_id", value: "", mutate: setNodeID},
		{name: "主控 ID 15 位", field: "controller_id", value: "c-0123456789abcde", mutate: setControllerID},
		{name: "主控 ID 17 位", field: "controller_id", value: "c-0123456789abcdef0", mutate: setControllerID},
		{name: "主控 ID 大写", field: "controller_id", value: "c-0123456789ABCDEF", mutate: setControllerID},
		{name: "主控 ID 前缀", field: "controller_id", value: "n-0123456789abcdef", mutate: setControllerID},
		{name: "令牌 63 位", field: "node_token", value: strings.Repeat("c", 63), mutate: setNodeToken},
		{name: "令牌 65 位", field: "node_token", value: strings.Repeat("c", 65), mutate: setNodeToken},
		{name: "令牌不是十六进制", field: "node_token", value: strings.Repeat("g", 64), mutate: setNodeToken},
		{name: "令牌大写", field: "node_token", value: strings.Repeat("AB", 32), mutate: setNodeToken},
		{name: "令牌为空", field: "node_token", value: "", mutate: setNodeToken},
		{name: "创建时间为零", field: "created_at", value: time.Time{}.Format(time.RFC3339), mutate: func(identity *NodeIdentity, _ string) {
			identity.CreatedAt = time.Time{}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			identity := testNodeIdentity()
			test.mutate(&identity, test.value)
			err := identity.Validate()
			if err == nil {
				t.Fatal("应校验失败")
			}
			if !strings.Contains(err.Error(), test.field) {
				t.Fatalf("错误文案应写出字段 %s：%v", test.field, err)
			}
			if test.value != "" && strings.Contains(err.Error(), test.value) {
				t.Fatalf("错误文案不应回显取值 %q：%v", test.value, err)
			}
			if strings.Contains(err.Error(), testNodeIdentity().NodeToken) {
				t.Fatalf("错误文案不应含令牌：%v", err)
			}
		})
	}
}

func setNodeID(identity *NodeIdentity, value string)       { identity.NodeID = value }
func setControllerID(identity *NodeIdentity, value string) { identity.ControllerID = value }
func setNodeToken(identity *NodeIdentity, value string)    { identity.NodeToken = value }

// TestNodeIdentityModeRepaired 权限宽于 0600 的 node.json 改为 0600，并返回一条提示
func TestNodeIdentityModeRepaired(t *testing.T) {
	if !permissionsEnforced {
		t.Skip("本系统不按权限位校验")
	}
	path := filepath.Join(t.TempDir(), "cluster", NodeIdentityFile)
	if err := WriteNodeIdentity(path, testNodeIdentity()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	identity, exists, notes, err := ReadNodeIdentity(path)
	if err != nil || !exists || identity.NodeID != testNodeIdentity().NodeID {
		t.Fatalf("读取：exists=%t err=%v", exists, err)
	}
	if len(notes) != 1 || notes[0] != "集群文件权限过宽，已改为 0600 | 文件=node.json" {
		t.Fatalf("提示 = %q", notes)
	}
	assertPerm(t, path, 0o600)
}

// TestNodeIdentityMissing 没有 node.json（含整个集群目录都没有）时 exists 为假、不报错，也不建任何目录
func TestNodeIdentityMissing(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "runtime", "cluster")
	identity, exists, notes, err := ReadNodeIdentity(filepath.Join(directory, NodeIdentityFile))
	if err != nil || exists || len(notes) != 0 || identity != (NodeIdentity{}) {
		t.Fatalf("没有文件：exists=%t notes=%v err=%v identity=%+v", exists, notes, err, identity)
	}
	if _, err := os.Lstat(filepath.Join(root, "runtime")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("读取不应建目录：%v", err)
	}
}

// TestNodeIdentityCorrupt 写了一半的 node.json：exists 为真并报错，错误里没有令牌与绝对路径，不返回读到一半的身份
func TestNodeIdentityCorrupt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cluster", NodeIdentityFile)
	if err := WriteNodeIdentity(path, testNodeIdentity()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// 截在令牌之后、created_at 之前：令牌完整地在文件里，JSON 没有写完
	half := data[:bytes.Index(data, []byte(`"created_at"`))]
	if !strings.Contains(string(half), testNodeIdentity().NodeToken) {
		t.Fatal("测试前提：截断的内容里应有令牌")
	}
	writeTestFile(t, path, string(half), 0o600)
	identity, exists, _, err := ReadNodeIdentity(path)
	if err == nil || !exists || identity != (NodeIdentity{}) {
		t.Fatalf("写了一半：exists=%t err=%v identity=%+v", exists, err, identity)
	}
	assertNoSecretOrPath(t, err, path)

	// 格式对、取值不对：同样 exists 为真并报错
	invalid := testNodeIdentity()
	invalid.ControllerID = "c-xyz"
	content, _ := json.Marshal(invalid)
	writeTestFile(t, path, string(content), 0o600)
	identity, exists, _, err = ReadNodeIdentity(path)
	if err == nil || !exists || identity != (NodeIdentity{}) || !strings.Contains(err.Error(), "controller_id") {
		t.Fatalf("取值无效：exists=%t err=%v", exists, err)
	}
	assertNoSecretOrPath(t, err, path)
}

// TestNodeIdentityUnreadable 读不出来（runtime/cluster 是普通文件，ENOTDIR；以 root 运行也成立）时 exists 为真并报错：
// 调用方按节点身份无效处理，不当成没有身份
func TestNodeIdentityUnreadable(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "runtime", "cluster")
	writeTestFile(t, directory, "not a directory", 0o600)
	path := filepath.Join(directory, NodeIdentityFile)
	identity, exists, notes, err := ReadNodeIdentity(path)
	if err == nil || !exists || len(notes) != 0 || identity != (NodeIdentity{}) {
		t.Fatalf("上级不是目录：exists=%t notes=%v err=%v", exists, notes, err)
	}
	assertNoSecretOrPath(t, err, path)
	state, exists, err := ReadControllerState(filepath.Join(directory, ControllerStateFile))
	if err == nil || !exists || state.ControllerID != "" {
		t.Fatalf("主控身份同样：exists=%t err=%v", exists, err)
	}
	assertNoSecretOrPath(t, err, path)

	// node.json 是目录（不是普通文件）
	path = filepath.Join(t.TempDir(), NodeIdentityFile)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, exists, _, err := ReadNodeIdentity(path); err == nil || !exists {
		t.Fatalf("node.json 是目录：exists=%t err=%v", exists, err)
	}
}

// assertNoSecretOrPath 断言错误文案里没有测试令牌与绝对路径（临时目录）
func assertNoSecretOrPath(t *testing.T, err error, path string) {
	t.Helper()
	text := err.Error()
	if strings.Contains(text, testNodeIdentity().NodeToken) {
		t.Fatalf("错误文案含令牌：%v", err)
	}
	if strings.Contains(text, filepath.Dir(filepath.Dir(path))) || strings.Contains(text, os.TempDir()) {
		t.Fatalf("错误文案含绝对路径：%v", err)
	}
}

// TestControllerStateReadNoRepair 读主控身份是只读的：权限宽于 0600 时照常读出，不修正权限（集群模式关闭时启动也会读它）
func TestControllerStateReadNoRepair(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cluster", ControllerStateFile)
	state, err := NewControllerState(identityTestNow)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteControllerState(path, state); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	read, exists, err := ReadControllerState(path)
	if err != nil || !exists || read.ControllerID != state.ControllerID {
		t.Fatalf("读取：exists=%t err=%v", exists, err)
	}
	if runtime.GOOS != "windows" {
		assertPerm(t, path, 0o644)
	}
	if _, exists, err := ReadControllerState(filepath.Join(t.TempDir(), "runtime", "cluster", ControllerStateFile)); err != nil || exists {
		t.Fatalf("没有 state.json：exists=%t err=%v", exists, err)
	}

	// 不是普通文件（目录；不是 Windows 时还有指向有效 state.json 的符号链接）：exists 为真并报错，不跟随、不读，也不改动任何权限。
	// 命名管道见 identity_unix_test.go
	directory := filepath.Join(t.TempDir(), ControllerStateFile)
	if err := os.Mkdir(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	specials := []string{directory}
	if runtime.GOOS != "windows" {
		link := filepath.Join(t.TempDir(), ControllerStateFile)
		if err := os.Symlink(path, link); err != nil {
			t.Fatal(err)
		}
		specials = append(specials, link)
	}
	for _, special := range specials {
		before, err := os.Lstat(special)
		if err != nil {
			t.Fatal(err)
		}
		read, exists, err := ReadControllerState(special)
		if err == nil || !exists || read.ControllerID != "" || !strings.Contains(err.Error(), "state.json 不是普通文件") {
			t.Fatalf("%s：exists=%t err=%v，期望 exists 为真、报不是普通文件", before.Mode().Type(), exists, err)
		}
		assertNoSecretOrPath(t, err, special)
		if after, err := os.Lstat(special); err != nil || after.Mode() != before.Mode() {
			t.Fatalf("%s：读取不应改动权限：%v → %v err=%v", before.Mode().Type(), before.Mode(), after.Mode(), err)
		}
	}
	if runtime.GOOS != "windows" {
		assertPerm(t, path, 0o644)
	}
}

// TestTokenMatches 令牌相同才为真；不同、为空（任何一边）、长度不同都为假
func TestTokenMatches(t *testing.T) {
	identity := testNodeIdentity()
	token := identity.NodeToken
	for _, test := range []struct {
		name     string
		stored   string
		received string
		want     bool
	}{
		{name: "相同", stored: token, received: token, want: true},
		{name: "不同", stored: token, received: strings.Repeat("ba", 32), want: false},
		{name: "最后一位不同", stored: token, received: token[:63] + "c", want: false},
		{name: "收到的为空", stored: token, received: "", want: false},
		{name: "两边都为空", stored: "", received: "", want: false},
		{name: "长度不同", stored: token, received: token[:32], want: false},
		{name: "更长", stored: token, received: token + "ab", want: false},
	} {
		identity.NodeToken = test.stored
		if got := identity.TokenMatches(test.received); got != test.want {
			t.Fatalf("%s：TokenMatches = %t，期望 %t", test.name, got, test.want)
		}
	}
}

// TestControllerStateRoundTrip 新的主控身份写入后读回相同：没有节点时写出 {}，disabled_at 为 null；关闭时刻写入后读回
func TestControllerStateRoundTrip(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "runtime", "cluster")
	path := filepath.Join(directory, ControllerStateFile)
	state, err := NewControllerState(identityTestNow)
	if err != nil {
		t.Fatal(err)
	}
	if state.Version != 1 || !state.CreatedAt.Equal(identityTestNow) || !state.AdoptedAt.Equal(identityTestNow) ||
		state.DisabledAt != nil || state.Nodes == nil || len(state.Nodes) != 0 {
		t.Fatalf("新的主控身份 = %+v", state)
	}
	state.Nodes = nil
	if err := WriteControllerState(path, state); err != nil {
		t.Fatal(err)
	}
	assertPerm(t, directory, 0o700)
	assertPerm(t, path, 0o600)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"disabled_at": null`) || !strings.Contains(string(data), `"nodes": {}`) {
		t.Fatalf("state.json 应写出 disabled_at null 与 nodes {}：%s", data)
	}
	if strings.Contains(string(data), "assign_version") {
		t.Fatalf("state.json 不写分配版本：%s", data)
	}
	read, exists, err := ReadControllerState(path)
	if err != nil || !exists || read.ControllerID != state.ControllerID || !read.CreatedAt.Equal(identityTestNow) ||
		!read.AdoptedAt.Equal(identityTestNow) || read.DisabledAt != nil || len(read.Nodes) != 0 {
		t.Fatalf("读回：%+v exists=%t err=%v", read, exists, err)
	}

	disabled := identityTestNow.Add(time.Hour)
	read.DisabledAt = &disabled
	if err := WriteControllerState(path, read); err != nil {
		t.Fatal(err)
	}
	again, _, err := ReadControllerState(path)
	if err != nil || again.DisabledAt == nil || !again.DisabledAt.Equal(disabled) {
		t.Fatalf("关闭时刻读回：%v err=%v", again.DisabledAt, err)
	}

	for name, mutate := range map[string]func(*ControllerState){
		"version":       func(state *ControllerState) { state.Version = 2 },
		"controller_id": func(state *ControllerState) { state.ControllerID = "c-short" },
		"created_at":    func(state *ControllerState) { state.CreatedAt = time.Time{} },
		"adopted_at":    func(state *ControllerState) { state.AdoptedAt = time.Time{} },
		"disabled_at":   func(state *ControllerState) { state.DisabledAt = &time.Time{} },
	} {
		invalid := read
		mutate(&invalid)
		if err := WriteControllerState(path, invalid); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s 无效时不应写入：%v", name, err)
		}
		content, _ := json.Marshal(invalid)
		writeTestFile(t, path, string(content), 0o600)
		if _, exists, err := ReadControllerState(path); err == nil || !exists || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s 无效时读取应报错：exists=%t err=%v", name, exists, err)
		}
	}
}

// TestControllerStatePreservesNodes 各节点的记录（C3 填写的内容）读出再写回保留 JSON 的取值，但不保留原来的字节（整份重新编码：
// 缩进重排，<、>、& 转义）；ControllerState 没有的顶层字段（这里的 future_field）不写回
func TestControllerStatePreservesNodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cluster", ControllerStateFile)
	payload := `{"name":"n1","address":"127.0.0.1","note":"a<b & c>d","extra":{"list":[1,2,3],"flag":true}}`
	content := `{"version":1,"controller_id":"c-0123456789abcdef","created_at":"2026-03-04T05:06:07Z",` +
		`"adopted_at":"2026-03-04T05:06:07Z","disabled_at":null,"future_field":1,"nodes":{"n-0a1b":` + payload + `}}`
	writeTestFile(t, path, content, 0o600)
	state, exists, err := ReadControllerState(path)
	if err != nil || !exists || string(state.Nodes["n-0a1b"]) != payload {
		t.Fatalf("读取：%s exists=%t err=%v", state.Nodes["n-0a1b"], exists, err)
	}
	if err := WriteControllerState(path, state); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "future_field") {
		t.Fatalf("ControllerState 没有的顶层字段不应写回：%s", data)
	}
	read, _, err := ReadControllerState(path)
	if err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal([]byte(payload), &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(read.Nodes["n-0a1b"], &got); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("节点记录写回后的取值 = %v err=%v，期望 %v", got, err, want)
	}
	// 字节不保留：重新编码后缩进重排、< 等转义（调用方不能按原始字节或其摘要比对节点记录）
	var compact bytes.Buffer
	if err := json.Compact(&compact, read.Nodes["n-0a1b"]); err != nil {
		t.Fatal(err)
	}
	if compact.String() == payload || !strings.Contains(compact.String(), `"note":"a\u003cb \u0026 c\u003ed"`) {
		t.Fatalf("节点记录写回后 = %s：应重新编码（<、&、> 转义）", compact.String())
	}
}

// TestNewControllerID 主控 ID 为 c- 加 16 位小写十六进制，100 个各不相同；节点令牌为 64 位小写十六进制
func TestNewControllerID(t *testing.T) {
	pattern := regexp.MustCompile(`^c-[0-9a-f]{16}$`)
	seen := make(map[string]bool)
	for range 100 {
		state, err := NewControllerState(identityTestNow)
		if err != nil {
			t.Fatal(err)
		}
		if !pattern.MatchString(state.ControllerID) || ValidControllerID(state.ControllerID) != nil {
			t.Fatalf("主控 ID 格式不对：%q", state.ControllerID)
		}
		if seen[state.ControllerID] {
			t.Fatalf("主控 ID 重复：%q", state.ControllerID)
		}
		seen[state.ControllerID] = true
	}
	token, err := NewNodeToken()
	if err != nil {
		t.Fatal(err)
	}
	identity := testNodeIdentity()
	identity.NodeToken = token
	if err := identity.Validate(); err != nil || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(token) {
		t.Fatalf("节点令牌格式不对：%v", err)
	}
	if other, _ := NewNodeToken(); other == token {
		t.Fatal("两次生成的节点令牌相同")
	}
}
