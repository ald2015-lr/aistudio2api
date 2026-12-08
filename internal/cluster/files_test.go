package cluster

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// assertPerm 断言路径的权限位（Windows 上权限位没有意义，跳过）
func assertPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s 的权限为 %04o，期望 %04o", path, got, want)
	}
}

// listNames 返回目录下的名字（排序）
func listNames(t *testing.T, directory string) []string {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// writeTestFile 写一个测试文件（上级目录不存在时建好）
func writeTestFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// TestEnsureDir 建出的目录为 0700；已有目录权限过宽时改为 0700 并报告修正；不是目录时报错
func TestEnsureDir(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "a", "b")
	repaired, err := EnsureDir(nested)
	if err != nil || repaired {
		t.Fatalf("新建目录：repaired=%v err=%v", repaired, err)
	}
	assertPerm(t, nested, 0o700)
	if repaired, err := EnsureDir(nested); err != nil || repaired {
		t.Fatalf("已是 0700：repaired=%v err=%v", repaired, err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		if repaired, err := EnsureDir(nested); err != nil || !repaired {
			t.Fatalf("0755 应修正：repaired=%v err=%v", repaired, err)
		}
		assertPerm(t, nested, 0o700)
	}
	file := filepath.Join(root, "file")
	writeTestFile(t, file, "x", 0o600)
	if _, err := EnsureDir(file); err == nil {
		t.Fatal("同名的是文件时应报错")
	}
	if _, err := EnsureDir(filepath.Join(file, "child")); err == nil || strings.Contains(err.Error(), root) {
		t.Fatalf("上级是文件时应报错、文案不带绝对路径：%v", err)
	}
}

// TestEnsureDirSyncsParents 每新建一级目录就同步它的上级目录（新目录的目录项落盘）；已经存在的不同步
func TestEnsureDirSyncsParents(t *testing.T) {
	root := t.TempDir()
	synced := recordSyncs(t, nil)
	if _, err := EnsureDir(filepath.Join(root, "runtime", "cluster", "detached")); err != nil {
		t.Fatal(err)
	}
	want := []string{root, filepath.Join(root, "runtime"), filepath.Join(root, "runtime", "cluster")}
	if !slices.Equal(*synced, want) {
		t.Fatalf("同步的上级目录：%v，期望 %v", *synced, want)
	}
	*synced = nil
	if _, err := EnsureDir(filepath.Join(root, "runtime", "cluster", "detached")); err != nil || len(*synced) != 0 {
		t.Fatalf("已经存在时不同步：%v %v", *synced, err)
	}
	failing := errors.New("模拟的同步失败")
	recordSyncs(t, func(string) error { return failing })
	if _, err := EnsureDir(filepath.Join(root, "other")); !errors.Is(err, failing) {
		t.Fatalf("同步失败应报错：%v", err)
	}
}

// recordSyncs 替换同步目录：记下同步的路径，fail 不为 nil 时按它的返回值失败
func recordSyncs(t *testing.T, fail func(path string) error) *[]string {
	t.Helper()
	var synced []string
	previous := syncDirFunc
	t.Cleanup(func() { syncDirFunc = previous })
	syncDirFunc = func(path string) error {
		synced = append(synced, path)
		if fail != nil {
			if err := fail(path); err != nil {
				return err
			}
		}
		return previous(path)
	}
	return &synced
}

// TestCheckFileMode 权限过宽的文件改为 0600 并报告修正；目录、符号链接与不存在的报错
func TestCheckFileMode(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "table.json")
	writeTestFile(t, file, "{}", 0o600)
	if repaired, err := CheckFileMode(file); err != nil || repaired {
		t.Fatalf("0600：repaired=%v err=%v", repaired, err)
	}
	if runtime.GOOS != "windows" {
		for _, mode := range []os.FileMode{0o644, 0o640, 0o700, 0o604} {
			if err := os.Chmod(file, mode); err != nil {
				t.Fatal(err)
			}
			if repaired, err := CheckFileMode(file); err != nil || !repaired {
				t.Fatalf("%04o 应修正：repaired=%v err=%v", mode, repaired, err)
			}
			assertPerm(t, file, 0o600)
		}
		link := filepath.Join(root, "link.json")
		if err := os.Symlink(file, link); err != nil {
			t.Fatal(err)
		}
		if _, err := CheckFileMode(link); err == nil {
			t.Fatal("符号链接应报错")
		}
	}
	if _, err := CheckFileMode(root); err == nil {
		t.Fatal("目录应报错")
	}
	if _, err := CheckFileMode(filepath.Join(root, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("不存在的文件应返回 ErrNotExist：%v", err)
	}
}

// TestWriteFileAtomic 原子写：内容与 0600、替换已有文件（原来的权限过宽也改为 0600）、不留临时文件；改名失败时目标原样、临时文件删除
func TestWriteFileAtomic(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "accounts.json")
	if err := WriteFileAtomic(path, []byte("first")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, "old", 0o644)
	if err := WriteFileAtomic(path, []byte("second")); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "second" {
		t.Fatalf("内容 = %q, %v", data, err)
	}
	assertPerm(t, path, 0o600)
	if names := listNames(t, root); !slices.Equal(names, []string{"accounts.json"}) {
		t.Fatalf("不应留下临时文件：%v", names)
	}

	// 目标是非空目录：改名失败，目录原样，临时文件删除
	blocked := filepath.Join(root, "blocked")
	writeTestFile(t, filepath.Join(blocked, "inside"), "keep", 0o600)
	if err := WriteFileAtomic(blocked, []byte("x")); err == nil {
		t.Fatal("目标是目录时应失败")
	}
	if data, err := os.ReadFile(filepath.Join(blocked, "inside")); err != nil || string(data) != "keep" {
		t.Fatalf("目标目录应原样：%q %v", data, err)
	}
	if names := listNames(t, root); !slices.Equal(names, []string{"accounts.json", "blocked"}) {
		t.Fatalf("失败后不应留下临时文件：%v", names)
	}
	if err := WriteFileAtomic(filepath.Join(root, "missing", "x.json"), []byte("x")); err == nil {
		t.Fatal("所在目录不存在时应报错（不建目录）")
	}
}

// TestReadJSON 不存在时 exists 为假；损坏时 exists 为真并报错
func TestReadJSON(t *testing.T) {
	root := t.TempDir()
	var value map[string]int
	if exists, err := ReadJSON(filepath.Join(root, "missing.json"), &value); exists || err != nil {
		t.Fatalf("不存在：exists=%v err=%v", exists, err)
	}
	path := filepath.Join(root, "ok.json")
	writeTestFile(t, path, `{"a":1}`, 0o600)
	if exists, err := ReadJSON(path, &value); !exists || err != nil || value["a"] != 1 {
		t.Fatalf("正常：exists=%v err=%v value=%v", exists, err, value)
	}
	writeTestFile(t, path, `{"a":`, 0o600)
	if exists, err := ReadJSON(path, &value); !exists || err == nil {
		t.Fatalf("损坏：exists=%v err=%v", exists, err)
	}
}

// makeMoveSource 建一个要移动的账户目录：普通文件、子目录里的文件、要跳过的文件
func makeMoveSource(t *testing.T, root string) string {
	t.Helper()
	source := filepath.Join(root, "auth", "a@example.com")
	writeTestFile(t, filepath.Join(source, "account.json"), `{"label":"a@example.com"}`, 0o644)
	writeTestFile(t, filepath.Join(source, "storage-state.json"), `{"cookies":[]}`, 0o600)
	writeTestFile(t, filepath.Join(source, "camoufox-cache", "cache2", "entry"), "cache", 0o600)
	writeTestFile(t, filepath.Join(source, "camoufox-cache", ".lock"), "", 0o600)
	writeTestFile(t, filepath.Join(source, "skip-me", "inside"), "skip", 0o600)
	old := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(source, "account.json"), old, old); err != nil {
		t.Fatal(err)
	}
	return source
}

// TestMoveDirRename 同一文件系统内直接改名；目标已经存在时什么也不动、返回 ErrTargetExists
func TestMoveDirRename(t *testing.T) {
	root := t.TempDir()
	source := makeMoveSource(t, root)
	detached := filepath.Join(root, "runtime", "cluster", "detached")
	if err := os.MkdirAll(detached, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(detached, "dir")
	occupied := filepath.Join(detached, "occupied")
	if err := os.Mkdir(occupied, 0o700); err != nil {
		t.Fatal(err)
	}
	if copied, err := MoveDir(source, occupied, nil); !errors.Is(err, ErrTargetExists) || copied {
		t.Fatalf("目标已存在（空目录也一样）：copied=%v err=%v", copied, err)
	}
	if _, err := os.Stat(filepath.Join(source, "account.json")); err != nil {
		t.Fatalf("目标已存在时源目录应原样：%v", err)
	}
	copied, err := MoveDir(source, target, nil)
	if err != nil || copied {
		t.Fatalf("改名：copied=%v err=%v", copied, err)
	}
	if _, err := os.Stat(source); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("源目录应已移走：%v", err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "camoufox-cache", "cache2", "entry")); err != nil || string(data) != "cache" {
		t.Fatalf("目标内容：%q %v", data, err)
	}
	if _, err := MoveDir(filepath.Join(root, "missing"), filepath.Join(detached, "other"), nil); err == nil {
		t.Fatal("源目录不存在时应报错")
	}
}

// exdevOnce 让第一次改名（源 → 目标）按跨设备失败，之后照常改名；calls 记下每次改名的目标
func exdevOnce(t *testing.T, then func(oldpath, newpath string) error) *[]string {
	t.Helper()
	var calls []string
	previous := renameFunc
	t.Cleanup(func() { renameFunc = previous })
	renameFunc = func(oldpath, newpath string) error {
		calls = append(calls, filepath.Base(newpath))
		if len(calls) == 1 {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EXDEV}
		}
		if then != nil {
			return then(oldpath, newpath)
		}
		return os.Rename(oldpath, newpath)
	}
	return &calls
}

// TestMoveDirCrossDevice 跨设备（EXDEV）时复制：普通文件 0600、目录 0700、保留修改时间，跳过 skip 为真的路径，复制完改名到位、删除源目录，
// 不留临时目录
func TestMoveDirCrossDevice(t *testing.T) {
	root := t.TempDir()
	source := makeMoveSource(t, root)
	parent := filepath.Join(root, "stale")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "a@example.com.3")
	calls := exdevOnce(t, nil)
	copied, err := MoveDir(source, target, func(rel string) bool {
		return rel == "skip-me" || strings.HasSuffix(rel, "/.lock")
	})
	if err != nil || !copied {
		t.Fatalf("跨设备：copied=%v err=%v", copied, err)
	}
	// 三次改名：源 → 目标（跨设备失败）、临时目录 → 目标、源 → 同一上级目录里的隐藏名（之后才删除）
	if len(*calls) != 3 || (*calls)[0] != "a@example.com.3" || (*calls)[1] != "a@example.com.3" ||
		!strings.HasPrefix((*calls)[2], MovedAsidePrefix+"a@example.com-") {
		t.Fatalf("改名次数与目标：%v", *calls)
	}
	if _, err := os.Stat(source); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("复制后源目录应删除：%v", err)
	}
	if names := listNames(t, filepath.Dir(source)); len(names) != 0 {
		t.Fatalf("隐藏的源目录应删除：%v", names)
	}
	for name, content := range map[string]string{
		"account.json": `{"label":"a@example.com"}`, "storage-state.json": `{"cookies":[]}`, "camoufox-cache/cache2/entry": "cache",
	} {
		path := filepath.Join(target, filepath.FromSlash(name))
		if data, err := os.ReadFile(path); err != nil || string(data) != content {
			t.Fatalf("%s：%q %v", name, data, err)
		}
		assertPerm(t, path, 0o600)
	}
	for _, name := range []string{"", "camoufox-cache", "camoufox-cache/cache2"} {
		assertPerm(t, filepath.Join(target, filepath.FromSlash(name)), 0o700)
	}
	for _, name := range []string{"skip-me", "camoufox-cache/.lock"} {
		if _, err := os.Lstat(filepath.Join(target, filepath.FromSlash(name))); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s 应跳过：%v", name, err)
		}
	}
	info, err := os.Stat(filepath.Join(target, "account.json"))
	if err != nil || !info.ModTime().Equal(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) {
		t.Fatalf("应保留修改时间：%v %v", info.ModTime(), err)
	}
	if names := listNames(t, parent); !slices.Equal(names, []string{"a@example.com.3"}) {
		t.Fatalf("不应留下临时目录：%v", names)
	}
}

// TestMoveDirCrossDeviceFailure 复制好之后改名失败（目标在复制期间出现、或改名出错）：删除临时目录，源目录原样
func TestMoveDirCrossDeviceFailure(t *testing.T) {
	for name, then := range map[string]func(oldpath, newpath string) error{
		"目标在复制期间出现": func(oldpath, newpath string) error {
			if err := os.Mkdir(newpath, 0o700); err != nil {
				return err
			}
			return os.Rename(oldpath, newpath)
		},
		"改名出错": func(oldpath, newpath string) error {
			return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: errors.New("模拟的改名错误")}
		},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "目标在复制期间出现" && runtime.GOOS == "windows" {
				t.Skip("Windows 上目录改名到已有目录的错误不同")
			}
			root := t.TempDir()
			source := makeMoveSource(t, root)
			parent := filepath.Join(root, "stale")
			if err := os.MkdirAll(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(parent, "a@example.com.3")
			exdevOnce(t, then)
			copied, err := MoveDir(source, target, nil)
			if err == nil || !copied {
				t.Fatalf("应失败：copied=%v err=%v", copied, err)
			}
			if name == "目标在复制期间出现" && !errors.Is(err, ErrTargetExists) {
				t.Fatalf("目标出现时应返回 ErrTargetExists：%v", err)
			}
			if data, err := os.ReadFile(filepath.Join(source, "account.json")); err != nil || !strings.Contains(string(data), "a@example.com") {
				t.Fatalf("源目录应原样：%q %v", data, err)
			}
			for _, entry := range listNames(t, parent) {
				if strings.HasPrefix(entry, ".tmp-") {
					t.Fatalf("应删除临时目录：%v", listNames(t, parent))
				}
			}
		})
	}
}

// TestMoveDirCrossDeviceHidesSourceFirst 跨设备复制到位之后，源目录先在同一上级目录里改名为点开头的隐藏名再删除：删除中途被打断
// （强杀）时原名下已经没有目录（目录扫描与启动载入都跳过隐藏目录），返回 *MovedError（ErrSourceRemains），按移动成功；留下的隐藏目录
// 由 RemoveMovedAside 删除
func TestMoveDirCrossDeviceHidesSourceFirst(t *testing.T) {
	root := t.TempDir()
	source := makeMoveSource(t, root)
	parent := filepath.Join(root, "detached")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "dir")
	exdevOnce(t, nil)
	interrupted := errors.New("模拟删除中途被打断")
	previous := removeAllFunc
	t.Cleanup(func() { removeAllFunc = previous })
	removeAllFunc = func(path string) error {
		if strings.HasPrefix(filepath.Base(path), MovedAsidePrefix) {
			// 删掉一部分（认证文件）就被打断
			if err := os.Remove(filepath.Join(path, "storage-state.json")); err != nil {
				return err
			}
			return interrupted
		}
		return previous(path)
	}
	copied, err := MoveDir(source, target, nil)
	if !copied || !errors.Is(err, ErrSourceRemains) || !errors.Is(err, interrupted) || !Moved(err) {
		t.Fatalf("删除被打断：copied=%v moved=%v err=%v", copied, Moved(err), err)
	}
	if _, err := os.Lstat(source); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("原名下不应再有目录：%v", err)
	}
	names := listNames(t, filepath.Dir(source))
	if len(names) != 1 || !strings.HasPrefix(names[0], MovedAsidePrefix+"a@example.com-") {
		t.Fatalf("应只剩隐藏目录：%v", names)
	}
	if data, err := os.ReadFile(filepath.Join(target, "storage-state.json")); err != nil || string(data) != `{"cookies":[]}` {
		t.Fatalf("目标应完整：%q %v", data, err)
	}
	removeAllFunc = previous
	if removed, err := RemoveMovedAside(filepath.Dir(source)); err != nil || removed != 1 {
		t.Fatalf("清理隐藏目录：%d %v", removed, err)
	}
	if names := listNames(t, filepath.Dir(source)); len(names) != 0 {
		t.Fatalf("隐藏目录应删除：%v", names)
	}
	if removed, err := RemoveMovedAside(filepath.Join(root, "missing")); err != nil || removed != 0 {
		t.Fatalf("目录不存在时什么也不做：%d %v", removed, err)
	}
}

// TestMoveDirCrossDeviceRollback 跨设备复制好之后，改名隐藏源目录失败或目标改名到位之后同步失败：删掉复制好的目标、源目录原样，
// 按没有移动返回（不是 *MovedError）
func TestMoveDirCrossDeviceRollback(t *testing.T) {
	for _, name := range []string{"改名隐藏失败", "目标到位后同步失败"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			source := makeMoveSource(t, root)
			parent := filepath.Join(root, "stale")
			if err := os.MkdirAll(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(parent, "a@example.com.3")
			failure := errors.New("模拟的失败")
			calls := exdevOnce(t, func(oldpath, newpath string) error {
				if name == "改名隐藏失败" && strings.HasPrefix(filepath.Base(newpath), MovedAsidePrefix) {
					return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: failure}
				}
				return os.Rename(oldpath, newpath)
			})
			if name == "目标到位后同步失败" {
				recordSyncs(t, func(path string) error {
					if path == parent && len(*calls) >= 2 {
						return failure
					}
					return nil
				})
			}
			copied, err := MoveDir(source, target, nil)
			if !copied || err == nil || Moved(err) || !errors.Is(err, failure) {
				t.Fatalf("应按没有移动返回：copied=%v err=%v", copied, err)
			}
			if strings.Contains(err.Error(), root) {
				t.Fatalf("错误文案不应带绝对路径：%v", err)
			}
			if data, err := os.ReadFile(filepath.Join(source, "storage-state.json")); err != nil || string(data) != `{"cookies":[]}` {
				t.Fatalf("源目录应原样：%q %v", data, err)
			}
			if names := listNames(t, parent); len(names) != 0 {
				t.Fatalf("复制好的目标与临时目录应删掉：%v", names)
			}
		})
	}
}

// TestMoveDirNotDurable 改名已经完成、之后同步目录失败：返回 *MovedError（ErrNotDurable），按移动成功；跨设备时隐藏之后同步失败的
// 不删隐藏目录（改名可能还没落盘）
func TestMoveDirNotDurable(t *testing.T) {
	failure := errors.New("模拟的同步失败")
	t.Run("改名", func(t *testing.T) {
		root := t.TempDir()
		source := makeMoveSource(t, root)
		target := filepath.Join(root, "dir")
		recordSyncs(t, func(string) error { return failure })
		copied, err := MoveDir(source, target, nil)
		if copied || !Moved(err) || !errors.Is(err, ErrNotDurable) || !errors.Is(err, failure) {
			t.Fatalf("改名后同步失败：copied=%v err=%v", copied, err)
		}
		if _, err := os.Stat(filepath.Join(target, "account.json")); err != nil {
			t.Fatalf("目标应在：%v", err)
		}
	})
	t.Run("跨设备", func(t *testing.T) {
		root := t.TempDir()
		source := makeMoveSource(t, root)
		target := filepath.Join(root, "dir")
		calls := exdevOnce(t, nil)
		recordSyncs(t, func(path string) error {
			if path == filepath.Dir(source) && len(*calls) == 3 {
				return failure
			}
			return nil
		})
		copied, err := MoveDir(source, target, nil)
		if !copied || !Moved(err) || !errors.Is(err, ErrNotDurable) {
			t.Fatalf("隐藏后同步失败：copied=%v err=%v", copied, err)
		}
		names := listNames(t, filepath.Dir(source))
		if len(names) != 1 || !strings.HasPrefix(names[0], MovedAsidePrefix) {
			t.Fatalf("隐藏目录应留着：%v", names)
		}
		if _, err := os.Stat(filepath.Join(target, "account.json")); err != nil {
			t.Fatalf("目标应在：%v", err)
		}
	})
}

// TestMovedAndAfterMove Moved 只认 nil 与 *MovedError；AfterMove 把之后的收尾错误并进移动的结果，移动成功的仍按成功
func TestMovedAndAfterMove(t *testing.T) {
	later := errors.New("释放锁失败")
	failed := errors.New("没有移动")
	if !Moved(nil) || Moved(failed) || !Moved(&MovedError{Err: ErrNotDurable}) {
		t.Fatal("Moved 的判断不对")
	}
	if err := AfterMove(nil, nil); err != nil {
		t.Fatalf("都成功：%v", err)
	}
	if err := AfterMove(nil, later); !Moved(err) || !errors.Is(err, later) {
		t.Fatalf("移动成功、收尾失败：%v", err)
	}
	if err := AfterMove(&MovedError{Err: ErrNotDurable}, later); !Moved(err) || !errors.Is(err, later) || !errors.Is(err, ErrNotDurable) {
		t.Fatalf("移动已完成、收尾失败：%v", err)
	}
	if err := AfterMove(failed, later); Moved(err) || !errors.Is(err, failed) || !errors.Is(err, later) {
		t.Fatalf("没有移动：%v", err)
	}
	if err := AfterMove(failed, nil); err != failed {
		t.Fatalf("没有收尾错误时原样返回：%v", err)
	}
}

// TestPathless 错误文案里的绝对路径：在根目录下的写成“根目录名/相对路径”，其余只留最后两级，文案里另外出现的根目录写成目录名；
// errors.Is、errors.As 照常；没有可改写的路径时原样返回
func TestPathless(t *testing.T) {
	root := filepath.Join(t.TempDir(), "srv", "app")
	auth := filepath.Join(root, "auth")
	runtimeDir := filepath.Join(root, "runtime")
	linkErr := &os.LinkError{Op: "rename", Old: filepath.Join(auth, "a@example.com"),
		New: filepath.Join(runtimeDir, "cluster", "detached", "a@example.com.2", "dir"), Err: syscall.EIO}
	pathErr := &fs.PathError{Op: "open", Path: filepath.Join(root, "elsewhere", "x", "y.json"), Err: syscall.ENOSPC}
	err := Pathless(errors.Join(
		fmt.Errorf("移动目录: %w", linkErr),
		fmt.Errorf("写入: %w", pathErr),
		fmt.Errorf("账户目录不完整: a@example.com（%s 里只有 account.json）", filepath.Join(auth, "a@example.com")),
	), auth, runtimeDir)
	text := err.Error()
	for _, want := range []string{
		"rename auth/a@example.com runtime/cluster/detached/a@example.com.2/dir: input/output error",
		"open x/y.json: no space left on device", "（auth/a@example.com 里只有 account.json）",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("文案缺少 %q：%s", want, text)
		}
	}
	if strings.Contains(text, root) {
		t.Fatalf("文案不应带绝对路径：%s", text)
	}
	var asLink *os.LinkError
	if !errors.Is(err, syscall.EIO) || !errors.Is(err, syscall.ENOSPC) || !errors.As(err, &asLink) || asLink != linkErr {
		t.Fatalf("errors.Is/As 应照常：%v", err)
	}
	plain := errors.New("没有路径")
	if Pathless(plain, auth) != plain || Pathless(nil) != nil || Pathless(ErrTargetExists) != ErrTargetExists {
		t.Fatal("没有可改写的路径时应原样返回")
	}
	if got := ShortPath(filepath.Join(root, "a", "b")); got != "a/b" {
		t.Fatalf("ShortPath：%q", got)
	}
	if got := ShortPath(string(filepath.Separator) + "top"); got != "top" {
		t.Fatalf("ShortPath（根目录下一级）：%q", got)
	}
}

// TestMoveDirErrorsPathless 移动失败的错误文案不带服务器上的绝对路径，errors.Is 照常认出原因
func TestMoveDirErrorsPathless(t *testing.T) {
	root := t.TempDir()
	source := makeMoveSource(t, root)
	previous := renameFunc
	t.Cleanup(func() { renameFunc = previous })
	renameFunc = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: syscall.EIO}
	}
	_, err := MoveDir(source, filepath.Join(root, "detached", "dir"), nil)
	if err == nil || strings.Contains(err.Error(), root) || !errors.Is(err, syscall.EIO) ||
		!strings.Contains(err.Error(), "rename auth/a@example.com detached/dir") {
		t.Fatalf("改名报 EIO：%v", err)
	}
	renameFunc = previous
	if _, err := MoveDir(filepath.Join(root, "missing"), filepath.Join(root, "x"), nil); err == nil || strings.Contains(err.Error(), root) ||
		!errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("源目录不存在：%v", err)
	}
}

// TestSyncDir 同步已有目录；目录不存在时报错（Windows 上为空操作）
func TestSyncDir(t *testing.T) {
	if err := SyncDir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := SyncDir(filepath.Join(t.TempDir(), "missing")); err == nil {
			t.Fatal("目录不存在时应报错")
		}
	}
}
