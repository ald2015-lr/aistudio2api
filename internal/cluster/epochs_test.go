package cluster

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

var epochsTestNow = time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)

// readEpochsFile 读出 epochs.json 的原文结构
func readEpochsFile(t *testing.T, path string) epochsFile {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file epochsFile
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	return file
}

// TestEpochsApply 第一次改动才写文件（目录 0700、文件 0600、带格式版本）；At 为零时记为 now；值为 nil 的删除；重新打开读回同样的表
func TestEpochsApply(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime", "cluster", "epochs.json")
	store, notes, err := OpenEpochs(path)
	if err != nil || len(notes) != 0 {
		t.Fatalf("打开：%v %v", notes, err)
	}
	assertPerm(t, filepath.Dir(path), 0o700)
	if len(store.Snapshot()) != 0 {
		t.Fatal("新表应为空")
	}
	if _, err := os.Lstat(path); err == nil {
		t.Fatal("没有改动时不应写文件")
	}
	err = store.Apply(map[string]*EpochEntry{
		"a@example.com": {Epoch: 8, State: EpochActive},
		"b@example.com": {Epoch: 3, State: EpochDetached, At: epochsTestNow.Add(-time.Hour), Target: "n1",
			Bundle: "detached/b@example.com.3/bundle.tar.gz", SHA256: strings.Repeat("a", 64), Size: 123},
	}, epochsTestNow)
	if err != nil {
		t.Fatal(err)
	}
	assertPerm(t, path, 0o600)
	file := readEpochsFile(t, path)
	if file.Version != 1 || len(file.Accounts) != 2 || !file.Accounts["a@example.com"].At.Equal(epochsTestNow) {
		t.Fatalf("文件内容：%+v", file)
	}
	if entry, ok := store.Get("b@example.com"); !ok || entry.Epoch != 3 || entry.Target != "n1" || entry.Size != 123 {
		t.Fatalf("Get：%+v %v", entry, ok)
	}
	if err := store.Apply(map[string]*EpochEntry{"a@example.com": nil, "c@example.com": {Epoch: 1, State: EpochActive}}, epochsTestNow); err != nil {
		t.Fatal(err)
	}
	reopened, _, err := OpenEpochs(path)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := reopened.Snapshot()
	if _, ok := snapshot["a@example.com"]; ok || len(snapshot) != 2 || snapshot["c@example.com"].Epoch != 1 {
		t.Fatalf("重新打开：%+v", snapshot)
	}
	// Snapshot 是副本
	snapshot["c@example.com"] = EpochEntry{Epoch: 99, State: EpochActive}
	if entry, _ := reopened.Get("c@example.com"); entry.Epoch != 1 {
		t.Fatal("改副本不应影响表")
	}
}

// TestEpochsApplyRejects 一次改动里有任何一条不合规、或写文件失败时，内存与文件都不变
func TestEpochsApplyRejects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "epochs.json")
	store, _, err := OpenEpochs(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Apply(map[string]*EpochEntry{"a@example.com": {Epoch: 2, State: EpochActive}}, epochsTestNow); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, changes := range map[string]map[string]*EpochEntry{
		"epoch 为 0": {"b@example.com": {Epoch: 0, State: EpochActive}},
		"未知状态":      {"b@example.com": {Epoch: 1, State: "moving"}},
		"账户 ID 不合规": {"../b": {Epoch: 1, State: EpochActive}},
		"删除不合规的 ID": {".staging": nil},
		"一条好一条坏":    {"a@example.com": nil, "b@example.com": {Epoch: 1, State: "?"}},
	} {
		if err := store.Apply(changes, epochsTestNow); err == nil {
			t.Fatalf("%s：应报错", name)
		}
		if entry, ok := store.Get("a@example.com"); !ok || entry.Epoch != 2 || len(store.Snapshot()) != 1 {
			t.Fatalf("%s：内存不应变：%+v", name, store.Snapshot())
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("文件不应变：%v", err)
	}
	// 写文件失败（目标位置被换成了非空目录）：内存不变
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(path, "inside"), "x", 0o600)
	if err := store.Apply(map[string]*EpochEntry{"b@example.com": {Epoch: 1, State: EpochActive}}, epochsTestNow); err == nil {
		t.Fatal("写文件失败时应报错")
	}
	if _, ok := store.Get("b@example.com"); ok {
		t.Fatal("写文件失败时内存不应变")
	}
}

// TestEpochsOpenCorrupt 文件损坏、格式版本不对、记录不合规或是符号链接时打开报错（不当成空表）
func TestEpochsOpenCorrupt(t *testing.T) {
	for name, content := range map[string]string{
		"半个 JSON":   `{"version":1,"accounts":{`,
		"格式版本不对":    `{"version":2,"accounts":{}}`,
		"状态未知":      `{"version":1,"accounts":{"a@example.com":{"epoch":1,"state":"x","at":"2026-12-07T00:00:00Z"}}}`,
		"epoch 为 0": `{"version":1,"accounts":{"a@example.com":{"epoch":0,"state":"active","at":"2026-12-07T00:00:00Z"}}}`,
		"账户 ID 不合规": `{"version":1,"accounts":{"a/b":{"epoch":1,"state":"active","at":"2026-12-07T00:00:00Z"}}}`,
	} {
		path := filepath.Join(t.TempDir(), "epochs.json")
		writeTestFile(t, path, content, 0o600)
		if _, _, err := OpenEpochs(path); err == nil {
			t.Fatalf("%s：应报错", name)
		}
		if data, _ := os.ReadFile(path); string(data) != content {
			t.Fatalf("%s：打开失败时不应改写文件", name)
		}
	}
	if runtime.GOOS != "windows" {
		root := t.TempDir()
		real := filepath.Join(root, "real.json")
		writeTestFile(t, real, `{"version":1,"accounts":{}}`, 0o600)
		if err := os.Symlink(real, filepath.Join(root, "epochs.json")); err != nil {
			t.Fatal(err)
		}
		if _, _, err := OpenEpochs(filepath.Join(root, "epochs.json")); err == nil {
			t.Fatal("符号链接应报错")
		}
	}
}

// TestEpochsPermissionRepair 目录与文件权限过宽时打开会修正，并各返回一条提示
func TestEpochsPermissionRepair(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上权限位没有意义")
	}
	directory := filepath.Join(t.TempDir(), "cluster")
	path := filepath.Join(directory, "epochs.json")
	writeTestFile(t, path, `{"version":1,"accounts":{}}`, 0o644)
	if err := os.Chmod(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	_, notes, err := OpenEpochs(path)
	if err != nil || len(notes) != 2 {
		t.Fatalf("应有两条修正提示：%v %v", notes, err)
	}
	assertPerm(t, directory, 0o700)
	assertPerm(t, path, 0o600)
}

// TestEpochsPruneDetached 只删早于期限的 detached 记录，返回删掉的账户（排序）
func TestEpochsPruneDetached(t *testing.T) {
	store, _, err := OpenEpochs(filepath.Join(t.TempDir(), "epochs.json"))
	if err != nil {
		t.Fatal(err)
	}
	old := epochsTestNow.Add(-8 * 24 * time.Hour)
	if err := store.Apply(map[string]*EpochEntry{
		"c@example.com": {Epoch: 2, State: EpochDetached, At: old},
		"a@example.com": {Epoch: 2, State: EpochDetached, At: old},
		"b@example.com": {Epoch: 2, State: EpochDetached, At: epochsTestNow},
		"d@example.com": {Epoch: 2, State: EpochActive, At: old},
	}, epochsTestNow); err != nil {
		t.Fatal(err)
	}
	removed, err := store.PruneDetached(epochsTestNow.Add(-7 * 24 * time.Hour))
	if err != nil || !slices.Equal(removed, []string{"a@example.com", "c@example.com"}) {
		t.Fatalf("删掉：%v %v", removed, err)
	}
	if snapshot := store.Snapshot(); len(snapshot) != 2 || snapshot["b@example.com"].Epoch != 2 || snapshot["d@example.com"].State != EpochActive {
		t.Fatalf("剩下：%+v", snapshot)
	}
	if removed, err := store.PruneDetached(epochsTestNow.Add(-7 * 24 * time.Hour)); err != nil || len(removed) != 0 {
		t.Fatalf("再删一次：%v %v", removed, err)
	}
}
