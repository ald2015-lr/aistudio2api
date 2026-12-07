package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// TestWriteFileAtomicConcurrent 并发写入时目标文件始终是某一次完整写入的内容，不留下临时文件
func TestWriteFileAtomicConcurrent(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, ".onboarding.json")
	var wg sync.WaitGroup
	for index := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			content := fmt.Sprintf(`{"writer":%d,"padding":"%0512d"}`, index, index)
			if err := writeFileAtomic(path, []byte(content), 0o600); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != len(`{"writer":0,"padding":"`)+512+2 && len(data) != len(`{"writer":10,"padding":"`)+512+2 {
		t.Fatalf("文件内容不完整: %d 字节", len(data))
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("权限 = %v, %v", info.Mode().Perm(), err)
	}
	entries, _ := os.ReadDir(directory)
	if len(entries) != 1 {
		t.Fatalf("目录中应只剩目标文件，得到 %d 个", len(entries))
	}
}

// TestWriteExistingDirFileAtomic 写进已有目录与 writeFileAtomic 相同（内容完整、0600、不留临时文件）；目录已被删除时报错，不把目录
// 建回来：账户目录里的 Key 记录（studio-key.json）在账户被删除之后才写时不会留下只有它的残留目录
func TestWriteExistingDirFileAtomic(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, studioKeyFileName)
	if err := writeExistingDirFileAtomic(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "{}\n" {
		t.Fatalf("内容 %q（%v）", data, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("权限 = %v（%v）", info.Mode().Perm(), err)
	}
	if entries, _ := os.ReadDir(directory); len(entries) != 1 {
		t.Fatalf("目录中应只剩目标文件，得到 %d 个", len(entries))
	}
	gone := filepath.Join(directory, "deleted@example.com")
	if err := writeExistingDirFileAtomic(filepath.Join(gone, studioKeyFileName), []byte("{}\n"), 0o600); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("目录不存在时应报 no such file or directory，得到 %v", err)
	}
	if err := writeStudioKeyFile(gone, studioKeyFile{Status: studioKeyFailed, Reason: "超时"}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("账户目录已删除时写 Key 记录应报错，得到 %v", err)
	}
	if _, err := os.Lstat(gone); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("不应把已删除的账户目录建回来（%v）", err)
	}
	if err := writeStudioKeyFile(directory, studioKeyFile{Status: studioKeyFailed, Reason: "超时"}); err != nil {
		t.Fatalf("账户目录在时照常写 Key 记录：%v", err)
	}
}
