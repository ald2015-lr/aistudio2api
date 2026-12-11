package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 多服务器模式判定（resolveClusterMode、prepareClusterStartup）与集群模式关闭时的接线（字面的 nil 钩子、effectiveOverrides、
// 与加入多服务器之前相同的装配）

// clusterModeTestControllerID 为测试写进身份文件的主控 ID
const clusterModeTestControllerID = "c-0123456789abcdef"

// clusterModeTestTime 为测试写进身份文件的时刻
var clusterModeTestTime = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

// useClusterGOOS 在测试期间把 clusterGOOS 改为 goos
func useClusterGOOS(t *testing.T, goos string) {
	t.Helper()
	previous := clusterGOOS
	clusterGOOS = goos
	t.Cleanup(func() { clusterGOOS = previous })
}

// clusterModeTestIdentity 返回一份有效的节点身份（令牌在运行时生成，不写成字面量）
func clusterModeTestIdentity() cluster.NodeIdentity {
	return cluster.NodeIdentity{
		Version: 1, NodeID: "n-0a1b", ControllerID: clusterModeTestControllerID, NodeToken: strings.Repeat("ab", 32),
		CreatedAt: clusterModeTestTime,
	}
}

// writeClusterModeNodeFile 在 dir 下按 kind 写 node.json：absent 不写，valid 为有效身份，json 为写了一半的 JSON，token 为令牌只有 62 位，
// notdir 在 dir 的位置写一个普通文件（runtime/cluster 不是目录，node.json 的 Lstat 为 ENOTDIR，并没有 node.json）
func writeClusterModeNodeFile(t *testing.T, dir, kind string) {
	t.Helper()
	path := filepath.Join(dir, cluster.NodeIdentityFile)
	switch kind {
	case "absent":
	case "notdir":
		writeClusterModeRaw(t, dir, []byte("not a directory"))
	case "valid":
		if err := cluster.WriteNodeIdentity(path, clusterModeTestIdentity()); err != nil {
			t.Fatal(err)
		}
	case "json":
		writeClusterModeRaw(t, path, []byte(`{"version":1,"node_id":`))
	case "token":
		identity := clusterModeTestIdentity()
		identity.NodeToken = strings.Repeat("ab", 31)
		data, err := json.Marshal(identity)
		if err != nil {
			t.Fatal(err)
		}
		writeClusterModeRaw(t, path, data)
	default:
		t.Fatalf("未知的 node.json 写法 %q", kind)
	}
}

// writeClusterModeStateFile 在 dir 下按 kind 写 state.json：absent 不写，null 为主控模式开着，set 为已关闭，corrupt 为不是 JSON
func writeClusterModeStateFile(t *testing.T, dir, kind string) {
	t.Helper()
	path := filepath.Join(dir, cluster.ControllerStateFile)
	state := cluster.ControllerState{
		Version: 1, ControllerID: clusterModeTestControllerID, CreatedAt: clusterModeTestTime, AdoptedAt: clusterModeTestTime,
	}
	switch kind {
	case "absent":
	case "null":
		if err := cluster.WriteControllerState(path, state); err != nil {
			t.Fatal(err)
		}
	case "set":
		disabled := clusterModeTestTime.Add(time.Hour)
		state.DisabledAt = &disabled
		if err := cluster.WriteControllerState(path, state); err != nil {
			t.Fatal(err)
		}
	case "corrupt":
		writeClusterModeRaw(t, path, []byte("not json"))
	default:
		t.Fatalf("未知的 state.json 写法 %q", kind)
	}
}

// writeClusterModeRaw 建好上级目录（0700）后写 data（0600）
func writeClusterModeRaw(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// clusterModeTestConfig 返回 CLUSTER_MODE 为 mode 的配置：unset 为没有设置，bogus 为取值无效（与 Load 一样记进 Invalid、取默认值）
func clusterModeTestConfig(t *testing.T, mode, authStates string) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.AuthStates = authStates
	switch mode {
	case "unset":
	case "off", "controller", "node":
		cfg.Cluster.Mode = mode
	case "bogus":
		cfg.Invalid = []config.InvalidValue{{Key: "CLUSTER_MODE", Value: "bogus", Reason: "CLUSTER_MODE 必须是 off、controller 或 node"}}
	default:
		t.Fatalf("未知的 CLUSTER_MODE %q", mode)
	}
	return cfg
}

// TestResolveClusterModeTable node.json（没有、有效、JSON 写了一半、令牌不对）× CLUSTER_MODE（没有设置、off、controller、node、无效）×
// state.json（没有、主控开着、已关闭、坏了）共 80 种：判定的模式、惰性原因与提示逐条与 docs/cluster.md 2.2 节（按 D21 修改）相同。
// 有 node.json 的一律按节点；取值无效时只有 state.json 读得出来且主控开着才按主控；state.json 只在没有 node.json 且 CLUSTER_MODE
// 没有设置、为 off 或无效时才读
func TestResolveClusterModeTable(t *testing.T) {
	useClusterGOOS(t, "linux")
	const (
		w3        = "集群节点：缺少节点身份，已保持惰性 | 请在主控重新装机或完成脱离集群"
		w4JSON    = "集群节点：节点身份文件无效，已保持惰性 | 原因=解析 node.json: unexpected end of JSON input"
		w4Token   = "集群节点：节点身份文件无效，已保持惰性 | 原因=node.json: 节点身份的 node_token 不对：应为 64 位小写十六进制"
		w25       = "集群：这台曾以主控模式运行，现按单机运行 | 主控=" + clusterModeTestControllerID
		w25Gone   = "集群：这台曾以主控模式运行，现按单机运行 | 主控=未知"
		w26       = "集群：CLUSTER_MODE 取值无效，按主控身份文件以主控模式启动 | 原值=bogus"
		mismatch  = clusterInertModeMismatch
		unclaimed = clusterInertUnclaimed
		missing   = clusterInertIdentityMissing
		invalid   = clusterInertIdentityInvalid
	)
	w2 := func(value string) []string {
		return []string{"集群节点：节点身份存在但模式不是 node，已保持惰性 | CLUSTER_MODE=" + value}
	}
	one := func(warning string) []string { return []string{warning} }
	rows := []struct {
		node, mode, state string
		want              clusterMode
		inert             string
		warnings          []string
	}{
		// 没有 node.json
		{"absent", "unset", "absent", clusterOff, "", nil},
		{"absent", "unset", "null", clusterOff, "", one(w25)},
		{"absent", "unset", "set", clusterOff, "", nil},
		{"absent", "unset", "corrupt", clusterOff, "", one(w25Gone)},
		{"absent", "off", "absent", clusterOff, "", nil},
		{"absent", "off", "null", clusterOff, "", one(w25)},
		{"absent", "off", "set", clusterOff, "", nil},
		{"absent", "off", "corrupt", clusterOff, "", one(w25Gone)},
		{"absent", "controller", "absent", clusterController, "", nil},
		{"absent", "controller", "null", clusterController, "", nil},
		{"absent", "controller", "set", clusterController, "", nil},
		{"absent", "controller", "corrupt", clusterController, "", nil},
		{"absent", "node", "absent", clusterNode, missing, one(w3)},
		{"absent", "node", "null", clusterNode, missing, one(w3)},
		{"absent", "node", "set", clusterNode, missing, one(w3)},
		{"absent", "node", "corrupt", clusterNode, missing, one(w3)},
		{"absent", "bogus", "absent", clusterOff, "", nil},
		{"absent", "bogus", "null", clusterController, "", one(w26)},
		{"absent", "bogus", "set", clusterOff, "", nil},
		{"absent", "bogus", "corrupt", clusterOff, "", one(w25Gone)},
		// 有效的 node.json
		{"valid", "unset", "absent", clusterNode, mismatch, w2("<空>")},
		{"valid", "unset", "null", clusterNode, mismatch, w2("<空>")},
		{"valid", "unset", "set", clusterNode, mismatch, w2("<空>")},
		{"valid", "unset", "corrupt", clusterNode, mismatch, w2("<空>")},
		{"valid", "off", "absent", clusterNode, mismatch, w2("off")},
		{"valid", "off", "null", clusterNode, mismatch, w2("off")},
		{"valid", "off", "set", clusterNode, mismatch, w2("off")},
		{"valid", "off", "corrupt", clusterNode, mismatch, w2("off")},
		{"valid", "controller", "absent", clusterNode, mismatch, w2("controller")},
		{"valid", "controller", "null", clusterNode, mismatch, w2("controller")},
		{"valid", "controller", "set", clusterNode, mismatch, w2("controller")},
		{"valid", "controller", "corrupt", clusterNode, mismatch, w2("controller")},
		{"valid", "node", "absent", clusterNode, unclaimed, nil},
		{"valid", "node", "null", clusterNode, unclaimed, nil},
		{"valid", "node", "set", clusterNode, unclaimed, nil},
		{"valid", "node", "corrupt", clusterNode, unclaimed, nil},
		{"valid", "bogus", "absent", clusterNode, mismatch, w2("bogus")},
		{"valid", "bogus", "null", clusterNode, mismatch, w2("bogus")},
		{"valid", "bogus", "set", clusterNode, mismatch, w2("bogus")},
		{"valid", "bogus", "corrupt", clusterNode, mismatch, w2("bogus")},
		// node.json 是写了一半的 JSON
		{"json", "unset", "absent", clusterNode, invalid, one(w4JSON)},
		{"json", "unset", "null", clusterNode, invalid, one(w4JSON)},
		{"json", "unset", "set", clusterNode, invalid, one(w4JSON)},
		{"json", "unset", "corrupt", clusterNode, invalid, one(w4JSON)},
		{"json", "off", "absent", clusterNode, invalid, one(w4JSON)},
		{"json", "off", "null", clusterNode, invalid, one(w4JSON)},
		{"json", "off", "set", clusterNode, invalid, one(w4JSON)},
		{"json", "off", "corrupt", clusterNode, invalid, one(w4JSON)},
		{"json", "controller", "absent", clusterNode, invalid, one(w4JSON)},
		{"json", "controller", "null", clusterNode, invalid, one(w4JSON)},
		{"json", "controller", "set", clusterNode, invalid, one(w4JSON)},
		{"json", "controller", "corrupt", clusterNode, invalid, one(w4JSON)},
		{"json", "node", "absent", clusterNode, invalid, one(w4JSON)},
		{"json", "node", "null", clusterNode, invalid, one(w4JSON)},
		{"json", "node", "set", clusterNode, invalid, one(w4JSON)},
		{"json", "node", "corrupt", clusterNode, invalid, one(w4JSON)},
		{"json", "bogus", "absent", clusterNode, invalid, one(w4JSON)},
		{"json", "bogus", "null", clusterNode, invalid, one(w4JSON)},
		{"json", "bogus", "set", clusterNode, invalid, one(w4JSON)},
		{"json", "bogus", "corrupt", clusterNode, invalid, one(w4JSON)},
		// node.json 的令牌不对
		{"token", "unset", "absent", clusterNode, invalid, one(w4Token)},
		{"token", "unset", "null", clusterNode, invalid, one(w4Token)},
		{"token", "unset", "set", clusterNode, invalid, one(w4Token)},
		{"token", "unset", "corrupt", clusterNode, invalid, one(w4Token)},
		{"token", "off", "absent", clusterNode, invalid, one(w4Token)},
		{"token", "off", "null", clusterNode, invalid, one(w4Token)},
		{"token", "off", "set", clusterNode, invalid, one(w4Token)},
		{"token", "off", "corrupt", clusterNode, invalid, one(w4Token)},
		{"token", "controller", "absent", clusterNode, invalid, one(w4Token)},
		{"token", "controller", "null", clusterNode, invalid, one(w4Token)},
		{"token", "controller", "set", clusterNode, invalid, one(w4Token)},
		{"token", "controller", "corrupt", clusterNode, invalid, one(w4Token)},
		{"token", "node", "absent", clusterNode, invalid, one(w4Token)},
		{"token", "node", "null", clusterNode, invalid, one(w4Token)},
		{"token", "node", "set", clusterNode, invalid, one(w4Token)},
		{"token", "node", "corrupt", clusterNode, invalid, one(w4Token)},
		{"token", "bogus", "absent", clusterNode, invalid, one(w4Token)},
		{"token", "bogus", "null", clusterNode, invalid, one(w4Token)},
		{"token", "bogus", "set", clusterNode, invalid, one(w4Token)},
		{"token", "bogus", "corrupt", clusterNode, invalid, one(w4Token)},
	}
	if len(rows) != 80 {
		t.Fatalf("表格应有 80 行，实际 %d 行", len(rows))
	}
	seen := make(map[string]bool, len(rows))
	authRoot := filepath.Join(t.TempDir(), "auth")
	if err := os.Mkdir(authRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		name := row.node + "/" + row.mode + "/" + row.state
		if seen[name] {
			t.Fatalf("表格里 %s 重复", name)
		}
		seen[name] = true
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "runtime", "cluster")
			writeClusterModeNodeFile(t, dir, row.node)
			writeClusterModeStateFile(t, dir, row.state)
			decision, err := resolveClusterMode(clusterModeTestConfig(t, row.mode, authRoot), dir)
			if err != nil {
				t.Fatalf("判定出错：%v", err)
			}
			if decision.mode != row.want || decision.inert != row.inert {
				t.Fatalf("模式 = %s/%q，期望 %s/%q", decision.mode, decision.inert, row.want, row.inert)
			}
			// 原值为 CLUSTER_MODE 写的值（无效值照写），没有设置时为 <空>，不是判定出的模式
			if wantRaw := strings.Replace(row.mode, "unset", clusterEmptyValue, 1); decision.raw != wantRaw {
				t.Fatalf("原值 = %q，期望 %q", decision.raw, wantRaw)
			}
			if !slices.Equal(decision.warnings, row.warnings) {
				t.Fatalf("提示 = %q\n期望 %q", decision.warnings, row.warnings)
			}
			for _, warning := range decision.warnings {
				assertClusterLogPathless(t, warning, dir)
			}
			// 节点身份只在 unclaimed 与 mode_mismatch 时带出来
			wantIdentity := cluster.NodeIdentity{}
			if row.inert == unclaimed || row.inert == mismatch {
				wantIdentity = clusterModeTestIdentity()
			}
			if !decision.identity.CreatedAt.Equal(wantIdentity.CreatedAt) || decision.identity.NodeID != wantIdentity.NodeID ||
				decision.identity.NodeToken != wantIdentity.NodeToken || decision.identity.ControllerID != wantIdentity.ControllerID {
				t.Fatalf("节点身份 = %+v", decision.identity)
			}
			// state.json 只在没有 node.json、CLUSTER_MODE 没有设置、为 off 或无效时才读
			readsState := row.node == "absent" && (row.mode == "unset" || row.mode == "off" || row.mode == "bogus")
			if decision.stateExists != (readsState && row.state != "absent") {
				t.Fatalf("stateExists = %t", decision.stateExists)
			}
			wantRoot := ""
			if row.want != clusterOff {
				wantRoot = authRoot
			}
			if decision.authRoot != wantRoot {
				t.Fatalf("账户目录 = %q，期望 %q", decision.authRoot, wantRoot)
			}
		})
	}
}

// TestResolveClusterModeUnreadable runtime/cluster 是一个普通文件（读 node.json 得到 ENOTDIR，root 下也成立）：不能当作没有节点身份，
// 不论 CLUSTER_MODE 是什么都按节点、identity_invalid，提示 L4 的原因不带绝对路径
func TestResolveClusterModeUnreadable(t *testing.T) {
	useClusterGOOS(t, "linux")
	root := t.TempDir()
	authRoot := filepath.Join(root, "auth")
	if err := os.Mkdir(authRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "runtime", "cluster")
	writeClusterModeNodeFile(t, dir, "notdir")
	for _, mode := range []string{"unset", "off", "controller", "node", "bogus"} {
		decision, err := resolveClusterMode(clusterModeTestConfig(t, mode, authRoot), dir)
		if err != nil {
			t.Fatalf("%s：判定出错：%v", mode, err)
		}
		if decision.mode != clusterNode || decision.inert != clusterInertIdentityInvalid {
			t.Fatalf("%s：模式 = %s/%q，期望 node/identity_invalid", mode, decision.mode, decision.inert)
		}
		if len(decision.warnings) != 1 || !strings.HasPrefix(decision.warnings[0], "集群节点：节点身份文件无效，已保持惰性 | 原因=") {
			t.Fatalf("%s：提示 = %q", mode, decision.warnings)
		}
		assertClusterLogPathless(t, decision.warnings[0], root)
	}
}

// TestResolveClusterModeNonLinux 集群模式只支持 Linux：不是 Linux 时判定为主控或节点（含有 node.json、取值无效而主控开着）拒绝启动，
// 判定为关闭的照常启动
func TestResolveClusterModeNonLinux(t *testing.T) {
	useClusterGOOS(t, "windows")
	authRoot := filepath.Join(t.TempDir(), "auth")
	for _, test := range []struct {
		name, node, mode, state string
		want                    string // 空为不出错、按关闭
	}{
		{name: "关闭", node: "absent", mode: "unset", state: "absent"},
		{name: "off", node: "absent", mode: "off", state: "absent"},
		{name: "无效、主控已关闭", node: "absent", mode: "bogus", state: "set"},
		{name: "controller", node: "absent", mode: "controller", state: "absent",
			want: "集群模式只支持 Linux（CLUSTER_MODE=controller，或存在 runtime/cluster/node.json）"},
		{name: "node", node: "absent", mode: "node", state: "absent",
			want: "集群模式只支持 Linux（CLUSTER_MODE=node，或存在 runtime/cluster/node.json）"},
		{name: "有 node.json", node: "valid", mode: "unset", state: "absent",
			want: "集群模式只支持 Linux（CLUSTER_MODE=<空>，或存在 runtime/cluster/node.json）"},
		{name: "无效、主控开着", node: "absent", mode: "bogus", state: "null",
			want: "集群模式只支持 Linux（CLUSTER_MODE=bogus，或存在 runtime/cluster/node.json）"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "runtime", "cluster")
			writeClusterModeNodeFile(t, dir, test.node)
			writeClusterModeStateFile(t, dir, test.state)
			decision, err := resolveClusterMode(clusterModeTestConfig(t, test.mode, authRoot), dir)
			if test.want == "" {
				if err != nil || decision.mode != clusterOff {
					t.Fatalf("应按关闭启动：mode=%s err=%v", decision.mode, err)
				}
				return
			}
			if err == nil || err.Error() != test.want {
				t.Fatalf("错误 = %v，期望 %q", err, test.want)
			}
		})
	}
}

// TestResolveClusterModeAuthRoot 主控与节点要求账户目录是单个目录：逗号分隔的多个路径、单个文件、账户目录本身各返回 clusterAuthRoot 的错误；
// 集群模式关闭时同样的取值照常启动
func TestResolveClusterModeAuthRoot(t *testing.T) {
	useClusterGOOS(t, "linux")
	root := t.TempDir()
	file := filepath.Join(root, "storage-state.json")
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	account := filepath.Join(root, "accounts", "a@example.com")
	if err := os.MkdirAll(account, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(account, "account.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		authStates, want string
	}{
		{filepath.Join(root, "auth1") + "," + filepath.Join(root, "auth2"), "集群模式要求账户目录（AISTUDIO_AUTH_STATES）是单个目录，不能是逗号分隔的多个路径"},
		{file, "集群模式要求账户目录（AISTUDIO_AUTH_STATES）是目录，不能是单个认证文件"},
		{account, "集群模式要求账户目录（AISTUDIO_AUTH_STATES）是放各账户目录的上级目录，它本身就是一个账户目录"},
	} {
		dir := filepath.Join(t.TempDir(), "runtime", "cluster")
		for _, mode := range []string{"controller", "node"} {
			if _, err := resolveClusterMode(clusterModeTestConfig(t, mode, test.authStates), dir); err == nil || err.Error() != test.want {
				t.Fatalf("%s（%s）：错误 = %v，期望 %q", mode, filepath.Base(test.authStates), err, test.want)
			}
		}
		for _, mode := range []string{"unset", "off"} {
			if decision, err := resolveClusterMode(clusterModeTestConfig(t, mode, test.authStates), dir); err != nil || decision.mode != clusterOff {
				t.Fatalf("%s（%s）：应按关闭启动：mode=%s err=%v", mode, filepath.Base(test.authStates), decision.mode, err)
			}
		}
	}
}

// clusterModeTreeEntry 为目录树里一项的路径、权限与修改时刻
type clusterModeTreeEntry struct {
	path string
	mode fs.FileMode
	mod  time.Time
}

// clusterModeTree 返回 root 下（含 root）每一项的路径、权限与修改时刻
func clusterModeTree(t *testing.T, root string) []clusterModeTreeEntry {
	t.Helper()
	var entries []clusterModeTreeEntry
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		entries = append(entries, clusterModeTreeEntry{path: path, mode: info.Mode(), mod: info.ModTime()})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// TestResolveClusterModeOffReadOnly 集群模式关闭时 state.json 只读：权限过宽（0644，目录 0755）也不修正、不写权限提示，不写也不新建任何文件，
// 只按主控开着提示 L25
func TestResolveClusterModeOffReadOnly(t *testing.T) {
	useClusterGOOS(t, "linux")
	for _, mode := range []string{"unset", "off"} {
		t.Run(mode, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "runtime", "cluster")
			writeClusterModeStateFile(t, dir, "null")
			state := filepath.Join(dir, cluster.ControllerStateFile)
			if err := os.Chmod(state, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			old := clusterModeTestTime.Add(-24 * time.Hour)
			for _, path := range []string{state, dir} {
				if err := os.Chtimes(path, old, old); err != nil {
					t.Fatal(err)
				}
			}
			before := clusterModeTree(t, dir)
			decision, err := resolveClusterMode(clusterModeTestConfig(t, mode, "auth"), dir)
			if err != nil || decision.mode != clusterOff {
				t.Fatalf("应按关闭：mode=%s err=%v", decision.mode, err)
			}
			want := []string{"集群：这台曾以主控模式运行，现按单机运行 | 主控=" + clusterModeTestControllerID}
			if !slices.Equal(decision.warnings, want) {
				t.Fatalf("提示 = %q，期望 %q（不应有权限修正提示）", decision.warnings, want)
			}
			if after := clusterModeTree(t, dir); !slices.Equal(before, after) {
				t.Fatalf("集群模式关闭时不应改动 runtime/cluster：\n之前 %v\n之后 %v", before, after)
			}
			if info, err := os.Stat(state); err != nil || info.Mode().Perm() != 0o644 {
				t.Fatalf("state.json 的权限应保持 0644：%v %v", info, err)
			}
		})
	}
}

// TestPrepareClusterStartupOffNoSideEffects 集群模式关闭、没有身份文件时启动判定不建任何目录（runtime/ 也不建）、没有提示
func TestPrepareClusterStartupOffNoSideEffects(t *testing.T) {
	useClusterGOOS(t, "linux")
	root := t.TempDir()
	for _, mode := range []string{"unset", "off"} {
		startup, err := prepareClusterStartup(filepath.Join(root, ".env"), clusterModeTestConfig(t, mode, "auth"), time.Now)
		if err != nil {
			t.Fatalf("%s：%v", mode, err)
		}
		if startup.mode != clusterOff || len(startup.warnings) != 0 || startup.dir != filepath.Join(root, "runtime", "cluster") {
			t.Fatalf("%s：startup = %+v", mode, startup)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("%s：启动判定不应建任何文件或目录，实际有 %v", mode, entries)
		}
	}
	// 主控与节点还没有接入：判定为两者之一时拒绝启动，同样不建任何目录（错误的文案见 TestPrepareClusterStartupRefusalNamesDecision）
	for mode, want := range map[string]string{
		"controller": "集群模式还没有接入，不能以主控启动（CLUSTER_MODE=controller）",
		"node": "集群模式还没有接入，不能以节点启动（CLUSTER_MODE=node）；判定提示：" +
			"集群节点：缺少节点身份，已保持惰性 | 请在主控重新装机或完成脱离集群",
	} {
		_, err := prepareClusterStartup(filepath.Join(root, ".env"), clusterModeTestConfig(t, mode, filepath.Join(root, "auth")), time.Now)
		if err == nil || err.Error() != want {
			t.Fatalf("%s：错误 = %v，期望 %q", mode, err, want)
		}
		if entries, _ := os.ReadDir(root); len(entries) != 0 {
			t.Fatalf("%s：拒绝启动时不应建任何文件或目录，实际有 %v", mode, entries)
		}
	}
}

// TestPrepareClusterStartupRefusalNamesDecision 判定为主控或节点时拒绝启动的错误写判定出的模式与 CLUSTER_MODE 的原值（没有设置时
// 为 <空>，不把判定出的模式当成 CLUSTER_MODE 的值），node.json 读过且有效时写“有”，identity_invalid（含 runtime/cluster 是普通文件、
// 并没有 node.json）时写“读不出来或无效”，判定留下的提示（L2、L3、L4、L26 与权限修正提示）接在后面，不带绝对路径与令牌。
// 有 node.json 时不论 CLUSTER_MODE 是什么都按节点：宽于 0600 的 node.json 已改为 0600（提示同样写进错误）
func TestPrepareClusterStartupRefusalNamesDecision(t *testing.T) {
	useClusterGOOS(t, "linux")
	const (
		prefixNode       = "集群模式还没有接入，不能以节点启动（"
		prefixController = "集群模式还没有接入，不能以主控启动（"
		withNode         = "，有 runtime/cluster/node.json）"
		withInvalid      = "，runtime/cluster/node.json 读不出来或无效）"
		invalidIdentity  = "集群节点：节点身份文件无效，已保持惰性 | 原因="
		mismatch         = "集群节点：节点身份存在但模式不是 node，已保持惰性 | CLUSTER_MODE="
		permission       = "集群文件权限过宽，已改为 0600 | 文件=node.json"
	)
	rows := []struct {
		name, node, mode, state string
		loose                   bool // node.json 写好后改为 0644
		want                    string
	}{
		{"有效身份/没有设置", "valid", "unset", "absent", false,
			prefixNode + "CLUSTER_MODE=<空>" + withNode + "；判定提示：" + mismatch + "<空>"},
		{"有效身份/off", "valid", "off", "absent", false,
			prefixNode + "CLUSTER_MODE=off" + withNode + "；判定提示：" + mismatch + "off"},
		{"有效身份/controller", "valid", "controller", "null", false,
			prefixNode + "CLUSTER_MODE=controller" + withNode + "；判定提示：" + mismatch + "controller"},
		{"有效身份/node", "valid", "node", "absent", false, prefixNode + "CLUSTER_MODE=node" + withNode},
		{"有效身份 0644/没有设置", "valid", "unset", "absent", true,
			prefixNode + "CLUSTER_MODE=<空>" + withNode + "；判定提示：" + permission + "；" + mismatch + "<空>"},
		{"写了一半/没有设置", "json", "unset", "absent", false,
			prefixNode + "CLUSTER_MODE=<空>" + withInvalid + "；判定提示：" + invalidIdentity +
				"解析 node.json: unexpected end of JSON input"},
		{"runtime/cluster 是普通文件/没有设置", "notdir", "unset", "absent", false,
			prefixNode + "CLUSTER_MODE=<空>" + withInvalid + "；判定提示：" + invalidIdentity +
				"检查 node.json: lstat cluster/node.json: not a directory"},
		{"没有身份/node", "absent", "node", "absent", false,
			prefixNode + "CLUSTER_MODE=node）；判定提示：集群节点：缺少节点身份，已保持惰性 | 请在主控重新装机或完成脱离集群"},
		{"没有身份/controller", "absent", "controller", "null", false, prefixController + "CLUSTER_MODE=controller）"},
		{"取值无效/主控开着", "absent", "bogus", "null", false,
			prefixController + "CLUSTER_MODE=bogus）；判定提示：集群：CLUSTER_MODE 取值无效，按主控身份文件以主控模式启动 | 原值=bogus"},
	}
	token := clusterModeTestIdentity().NodeToken
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "runtime", "cluster")
			authRoot := filepath.Join(root, "auth")
			if err := os.Mkdir(authRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			writeClusterModeNodeFile(t, dir, row.node)
			writeClusterModeStateFile(t, dir, row.state)
			nodePath := filepath.Join(dir, cluster.NodeIdentityFile)
			if row.loose {
				if err := os.Chmod(nodePath, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			startup, err := prepareClusterStartup(filepath.Join(root, ".env"), clusterModeTestConfig(t, row.mode, authRoot), time.Now)
			if err == nil || err.Error() != row.want {
				t.Fatalf("错误 = %v\n期望 %q", err, row.want)
			}
			if startup.mode != clusterOff || startup.dir != "" || startup.warnings != nil {
				t.Fatalf("拒绝启动时 startup 应为零值：%+v", startup)
			}
			assertClusterLogPathless(t, err.Error(), root)
			if strings.Contains(err.Error(), token) {
				t.Fatal("错误带了节点令牌")
			}
			if row.loose {
				if info, err := os.Stat(nodePath); err != nil || info.Mode().Perm() != 0o600 {
					t.Fatalf("node.json 的权限应已改为 0600：%v %v", info, err)
				}
			}
		})
	}
}

// TestRunCommandOffNoClusterSideEffects 集群模式关闭时 runCommand 的接线（prepareClusterStartup → newRuntimeManagerWith → startCluster）
// 与不经 prepareClusterStartup、startCluster 的旧入口 newRuntimeManager 装配同一份金样场景（AUTO_START=true），两边规范化后的运行日志、
// 固定分配表与关闭后的文件树逐项相同，都记下了初始实例，没有 runtime/cluster；autoStartAtBoot 照常为真。旧入口同样经 newRuntimeManagerWith
// 与 gateFor、处理器同样带多服务器的钩子，所以这里只隔离出启动判定与 startCluster 两步；与 6893ec9 的逐字节相同由金样的 testdata 保证
func TestRunCommandOffNoClusterSideEffects(t *testing.T) {
	type result struct {
		phases []clusterOffPhase
		files  []string
		boot   bool
		auto   bool
	}
	run := func(t *testing.T, legacy bool) result {
		loaded := clusterOffFixture(t, true)
		env := startClusterOffEnv(t, loaded, legacy)
		var got result
		got.phases = append(got.phases, env.phase("装配"))
		env.manager.mu.Lock()
		got.boot = env.manager.boot != nil
		env.manager.mu.Unlock()
		got.auto = autoStartAtBoot(loaded, env.manager)
		env.close()
		got.phases = append(got.phases, env.phase("关闭"))
		got.files = clusterOffFiles(t)
		if _, err := os.Lstat(filepath.Join("runtime", "cluster")); !os.IsNotExist(err) {
			t.Fatalf("集群模式关闭时不应有 runtime/cluster：%v", err)
		}
		return got
	}
	var production, legacy result
	t.Run("runCommand 的接线", func(t *testing.T) { production = run(t, false) })
	t.Run("旧入口 newRuntimeManager", func(t *testing.T) { legacy = run(t, true) })
	if t.Failed() {
		return
	}
	if !production.auto || !production.boot || !legacy.boot {
		t.Fatalf("AUTO_START=true：autoStartAtBoot=%t，初始实例记下：%t/%t", production.auto, production.boot, legacy.boot)
	}
	if len(production.phases) != len(legacy.phases) {
		t.Fatalf("阶段数不同：%d/%d", len(production.phases), len(legacy.phases))
	}
	for index := range production.phases {
		got, want := production.phases[index], legacy.phases[index]
		if !slices.Equal(got.Logs, want.Logs) || got.Fixed != want.Fixed {
			t.Fatalf("%s：两种接线的运行日志或固定分配表不同：\n%s\n----\n%s", got.Name, strings.Join(got.Logs, "\n"), strings.Join(want.Logs, "\n"))
		}
	}
	if !slices.Equal(production.files, legacy.files) {
		t.Fatalf("两种接线关闭后的文件树不同：\n%v\n%v", production.files, legacy.files)
	}
}

// TestClusterHooksLiteralNil 交给 API 路由的多服务器钩子在不需要时是字面的 nil（与 nil 用 == 比较为真），不是包着 nil 的接口或函数：
// 测试直接构造的管理器（cluster 为 nil）四个都为 nil；集群模式关闭时只有管理接口不为 nil（包装器纯透传，ClusterMode 为 off）
func TestClusterHooksLiteralNil(t *testing.T) {
	cfg := config.Default()
	handBuilt := &runtimeManager{}
	if handBuilt.clusterAdmin() != nil {
		t.Fatal("测试直接构造的管理器：clusterAdmin 应为字面的 nil")
	}
	off := &runtimeManager{cluster: clusterStartup{mode: clusterOff, dir: clusterDirFor(".env")}.runtime()}
	admin := off.clusterAdmin()
	if admin == nil || admin.ClusterMode() != "off" {
		t.Fatalf("集群模式关闭：clusterAdmin = %v", admin)
	}
	for name, manager := range map[string]*runtimeManager{"测试直接构造": handBuilt, "关闭": off} {
		if manager.clusterPublicUnavailable() != nil {
			t.Fatalf("%s：clusterPublicUnavailable 应为 nil", name)
		}
		if manager.clusterInternalHandler() != nil {
			t.Fatalf("%s：clusterInternalHandler 应为字面的 nil", name)
		}
		gate, err := manager.cluster.gateFor(cfg)
		if gate != nil || err != nil {
			t.Fatalf("%s：gateFor = %v, %v，应为字面的 nil", name, gate, err)
		}
		if manager.cluster.currentMode() != clusterOff || !manager.cluster.autoStartAtBoot() {
			t.Fatalf("%s：应按关闭", name)
		}
		public := publicAPIConfig(manager, cfg, "token", nil)
		if public.ClusterUnavailable != nil || (public.Cluster == nil) != (manager.cluster == nil) {
			t.Fatalf("%s：publicAPIConfig 的多服务器钩子不对：Cluster=%v ClusterUnavailable 非 nil=%t", name, public.Cluster,
				public.ClusterUnavailable != nil)
		}
	}
}

// TestGateForOffIsNilInterface 集群模式关闭时装配用的入口守卫是字面的 nil 接口值：包着 nil 指针的接口不等于 nil，prepareAuthRoot 会扫描
// 并暂存账户目录
func TestGateForOffIsNilInterface(t *testing.T) {
	state := clusterStartup{mode: clusterOff}.runtime()
	gate, err := state.gateFor(config.Default())
	if err != nil {
		t.Fatal(err)
	}
	if gate != nil {
		t.Fatalf("入口守卫 = %#v，应为字面的 nil", gate)
	}
}

// TestEffectiveOverrides 生效的覆盖为命令行覆盖加上节点惰性实例的账户目录覆盖：后者替换 --auth、不动 --proxy；返回的是副本，
// 不改管理器里的命令行覆盖
func TestEffectiveOverrides(t *testing.T) {
	text := func(value *string) string {
		if value == nil {
			return "<nil>"
		}
		return *value
	}
	pointer := func(value string) *string { return &value }
	for _, test := range []struct {
		auth, proxy, cluster *string
		wantAuth, wantProxy  string
	}{
		{wantAuth: "<nil>", wantProxy: "<nil>"},
		{auth: pointer("auth2"), wantAuth: "auth2", wantProxy: "<nil>"},
		{proxy: pointer("http://127.0.0.1:8080"), wantAuth: "<nil>", wantProxy: "http://127.0.0.1:8080"},
		{cluster: pointer("/srv/empty-auth"), wantAuth: "/srv/empty-auth", wantProxy: "<nil>"},
		{auth: pointer("auth2"), proxy: pointer("http://127.0.0.1:8080"), cluster: pointer("/srv/empty-auth"),
			wantAuth: "/srv/empty-auth", wantProxy: "http://127.0.0.1:8080"},
	} {
		manager := &runtimeManager{overrides: dataConfigOverrides{authStates: test.auth, proxy: test.proxy}}
		if test.cluster != nil {
			manager.clusterAuth.Store(test.cluster)
		}
		got := manager.effectiveOverrides()
		if text(got.authStates) != test.wantAuth || text(got.proxy) != test.wantProxy {
			t.Fatalf("覆盖 = auth %s proxy %s，期望 auth %s proxy %s", text(got.authStates), text(got.proxy), test.wantAuth, test.wantProxy)
		}
		if got.authStates != nil {
			*got.authStates = "changed"
		}
		if text(manager.overrides.authStates) != text(test.auth) || (test.cluster != nil && *manager.clusterAuth.Load() != *test.cluster) {
			t.Fatal("effectiveOverrides 应返回副本，不改管理器里的覆盖")
		}
	}
}

// TestEffectiveOverridesReadSites 读覆盖的三处都按生效的覆盖：启动时读配置（loadServiceConfig）、保存后热更新读配置（applyLiveFields）
// 与管理页的“需要重启生成服务”判断（decorateRuntimeConfig）都看到节点惰性实例的账户目录覆盖
func TestEffectiveOverridesReadSites(t *testing.T) {
	clearBootConfigEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, ".env")
	file := config.Default()
	file.AuthStates = "auth"
	if err := file.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager := &runtimeManager{configPath: path, activeManagement: loaded, requests: newRequestRegistry(ctx)}
	override := filepath.Join(dir, "runtime", "cluster", "empty-auth")
	manager.clusterAuth.Store(&override)

	cfg, err := manager.loadServiceConfig()
	if err != nil || cfg.AuthStates != override {
		t.Fatalf("loadServiceConfig：AuthStates = %q（%v），期望覆盖 %q", cfg.AuthStates, err, override)
	}
	if _, saved, _ := manager.applyLiveFields(); saved.AuthStates != override {
		t.Fatalf("applyLiveFields：AuthStates = %q，期望覆盖 %q", saved.AuthStates, override)
	}
	active := loaded
	active.AuthStates = override
	dto := runtimeConfigDTO(loaded)
	if manager.decorateRuntimeConfig(dto, active).ServiceRestartRequired {
		t.Fatal("decorateRuntimeConfig：生效的账户目录就是覆盖值，不应提示需要重启生成服务")
	}
	manager.clusterAuth.Store(nil)
	if !manager.decorateRuntimeConfig(dto, active).ServiceRestartRequired {
		t.Fatal("测试前提：没有覆盖时 .env 的账户目录与生效值不同，应提示需要重启生成服务")
	}
}

// TestStartClusterWritesStartupWarnings 启动判定留下的提示由 startCluster 逐行写成 service 来源的 WARN（集群模式关闭时只有 L25）；
// 测试直接构造的管理器（cluster 为 nil）什么也不写
func TestStartClusterWritesStartupWarnings(t *testing.T) {
	useClusterGOOS(t, "linux")
	root := t.TempDir()
	writeClusterModeStateFile(t, filepath.Join(root, "runtime", "cluster"), "null")
	startup, err := prepareClusterStartup(filepath.Join(root, ".env"), clusterModeTestConfig(t, "unset", "auth"), time.Now)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	manager := &runtimeManager{requests: newRequestRegistry(ctx), cluster: startup.runtime()}
	manager.startCluster(ctx)
	var lines []string
	manager.requests.mu.Lock()
	for _, entry := range manager.requests.logs {
		lines = append(lines, fmt.Sprintf("%s %s %s", entry.Level, entry.Source, entry.Message))
	}
	manager.requests.mu.Unlock()
	want := []string{"WARN service 集群：这台曾以主控模式运行，现按单机运行 | 主控=" + clusterModeTestControllerID}
	if !slices.Equal(lines, want) {
		t.Fatalf("日志 = %q，期望 %q", lines, want)
	}
	(&runtimeManager{}).startCluster(ctx)
}
