//go:build unix

package cluster

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestIdentityReadFIFO node.json 与 state.json 是命名管道时，两个读取都立即返回 exists 为真与“不是普通文件”，不去打开管道
// （打开命名管道会一直等到有人写入；集群模式关闭时启动也读 state.json，不能卡住启动），也不改动管道的权限
func TestIdentityReadFIFO(t *testing.T) {
	directory := t.TempDir()
	readers := map[string]func(path string) (bool, error){
		NodeIdentityFile: func(path string) (bool, error) {
			_, exists, _, err := ReadNodeIdentity(path)
			return exists, err
		},
		ControllerStateFile: func(path string) (bool, error) {
			_, exists, err := ReadControllerState(path)
			return exists, err
		},
	}
	type result struct {
		exists bool
		err    error
	}
	for name, read := range readers {
		path := filepath.Join(directory, name)
		if err := syscall.Mkfifo(path, 0o644); err != nil {
			t.Fatal(err)
		}
		before, err := os.Lstat(path)
		if err != nil || before.Mode().Type() != fs.ModeNamedPipe {
			t.Fatalf("测试前提：%s 应是命名管道：%v err=%v", name, before, err)
		}
		done := make(chan result, 1)
		go func() {
			exists, err := read(path)
			done <- result{exists: exists, err: err}
		}()
		select {
		case got := <-done:
			if got.err == nil || !got.exists || !strings.Contains(got.err.Error(), name+" 不是普通文件") {
				t.Fatalf("%s 是命名管道：exists=%t err=%v，期望 exists 为真、报不是普通文件", name, got.exists, got.err)
			}
			assertNoSecretOrPath(t, got.err, path)
		case <-time.After(10 * time.Second):
			// 读取卡在打开管道上：以读写方式打开一次让它返回（不阻塞），再报失败
			if pipe, err := os.OpenFile(path, os.O_RDWR, 0); err == nil {
				pipe.Close()
			}
			t.Fatalf("%s 是命名管道时读取卡住了", name)
		}
		if after, err := os.Lstat(path); err != nil || after.Mode() != before.Mode() {
			t.Fatalf("%s：读取不应改动管道的权限：%v → %v err=%v", name, before.Mode(), after.Mode(), err)
		}
	}
}
