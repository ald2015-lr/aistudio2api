//go:build unix

package aistudio

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestAccountStoreMoveOutCrossDevice 账户路径与迁出目录不在同一个文件系统（/dev/shm 与临时目录不在同一个设备上时）：改名报 EXDEV，
// 改为复制、fsync、删除原目录，结果与改名相同
func TestAccountStoreMoveOutCrossDevice(t *testing.T) {
	shm, err := os.MkdirTemp("/dev/shm", "aistudio-move-test-")
	if err != nil {
		t.Skipf("/dev/shm 不可用：%v", err)
	}
	t.Cleanup(func() { os.RemoveAll(shm) })
	outside := t.TempDir()
	shmInfo, err := os.Stat(shm)
	if err != nil {
		t.Fatal(err)
	}
	outsideInfo, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if shmInfo.Sys().(*syscall.Stat_t).Dev == outsideInfo.Sys().(*syscall.Stat_t).Dev {
		t.Skip("/dev/shm 与临时目录在同一个设备上")
	}
	store := NewAccountStore(shm)
	account := newMoveTestAccount(t, store, "move-cross@example.com")
	target := filepath.Join(outside, "moved")
	if err := store.MoveOut(account, target); err != nil {
		t.Fatal(err)
	}
	assertNoPath(t, account.Directory, "跨设备迁出")
	loaded, err := NewAccountStore(outside).LoadDirectory(target)
	if err != nil {
		t.Fatal(err)
	}
	if value, ok := loaded.StorageState.CookieValue("SAPISID", aiStudioOrigin+"/", time.Now()); !ok || value != "OLD" {
		t.Fatalf("复制后的认证文件 %q %v", value, ok)
	}
	for _, name := range []string{accountConfigName, storageStateName} {
		if info, err := os.Stat(filepath.Join(target, name)); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s 复制后应为 0600：%v", name, err)
		}
	}
}
