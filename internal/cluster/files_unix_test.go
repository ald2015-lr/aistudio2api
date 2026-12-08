//go:build unix

package cluster

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestMoveDirCrossDeviceSkipsSpecial 跨设备复制只复制普通文件与目录：符号链接与命名管道不复制（也不跟随符号链接读到目录外的文件）
func TestMoveDirCrossDeviceSkipsSpecial(t *testing.T) {
	root := t.TempDir()
	source := makeMoveSource(t, root)
	outside := filepath.Join(root, "outside.txt")
	writeTestFile(t, outside, "secret", 0o600)
	if err := os.Symlink(outside, filepath.Join(source, "link.json")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(source, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(root, "stale")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(parent, "a@example.com.3")
	exdevOnce(t, nil)
	if copied, err := MoveDir(source, target, nil); err != nil || !copied {
		t.Fatalf("跨设备：copied=%v err=%v", copied, err)
	}
	for _, name := range []string{"link.json", "pipe"} {
		if _, err := os.Lstat(filepath.Join(target, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s 不应复制：%v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(target, "account.json")); err != nil {
		t.Fatal(err)
	}
}

// TestMoveDirRealCrossDevice 真的跨文件系统（/dev/shm 与临时目录不在同一个设备上时）：走复制，结果与改名相同
func TestMoveDirRealCrossDevice(t *testing.T) {
	shm, err := os.MkdirTemp("/dev/shm", "cluster-move-test-")
	if err != nil {
		t.Skipf("/dev/shm 不可用：%v", err)
	}
	t.Cleanup(func() { os.RemoveAll(shm) })
	root := t.TempDir()
	shmInfo, err := os.Stat(shm)
	if err != nil {
		t.Fatal(err)
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		t.Fatal(err)
	}
	if shmInfo.Sys().(*syscall.Stat_t).Dev == rootInfo.Sys().(*syscall.Stat_t).Dev {
		t.Skip("/dev/shm 与临时目录在同一个设备上")
	}
	source := makeMoveSource(t, shm)
	target := filepath.Join(root, "a@example.com.3")
	copied, err := MoveDir(source, target, func(rel string) bool { return rel == "skip-me" })
	if err != nil || !copied {
		t.Fatalf("跨设备：copied=%v err=%v", copied, err)
	}
	if _, err := os.Stat(source); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("源目录应删除：%v", err)
	}
	if data, err := os.ReadFile(filepath.Join(target, "storage-state.json")); err != nil || !strings.Contains(string(data), "cookies") {
		t.Fatalf("目标内容：%q %v", data, err)
	}
	assertPerm(t, filepath.Join(target, "account.json"), 0o600)
	if _, err := os.Lstat(filepath.Join(target, "skip-me")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("skip-me 应跳过：%v", err)
	}
}
