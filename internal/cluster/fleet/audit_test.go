package fleet

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// readAuditLines 读审计日志的每一行（每行都要是 JSON），不存在时为空
func readAuditLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var lines []map[string]any
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var line map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			t.Fatalf("不是 JSON 的一行 %q：%v", scanner.Text(), err)
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return lines
}

func TestAuditAppendRotate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, AuditFile)
	at := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
	audit := &Audit{Path: path, MaxBytes: 1024, Now: func() time.Time { return at }}

	// 一行一个 JSON：字段名与 D39 一致；At 为零时取 Now；空的 from、node、code、via、route、status 与指纹都不写
	if err := audit.Append(Entry{From: "127.0.0.1", Action: "node.add", Node: "n-0a1b2c3d", Result: "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := audit.Append(Entry{At: at.Add(time.Minute), Action: "settings.update", Result: "error", Code: "invalid_config"}); err != nil {
		t.Fatal(err)
	}
	// D39 的另外几个字段：节点视图的写操作带 via、route、status；node.repin 带新旧指纹（指纹在运行时算）
	if err := audit.Append(Entry{At: at.Add(2 * time.Minute), From: "::1", Via: "127.0.0.1", Action: "nodeview.POST",
		Node: "n-0a1b2c3d", Result: "ok", Route: "POST /api/studio-keys/{id}/export", Status: 200}); err != nil {
		t.Fatal(err)
	}
	fingerprint := func(seed string) string {
		sum := sha256.Sum256([]byte(seed))
		return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
	}
	oldFingerprint, newFingerprint := fingerprint("old host key"), fingerprint("new host key")
	if err := audit.Append(Entry{At: at.Add(3 * time.Minute), From: "127.0.0.1", Action: "node.repin", Node: "n-0a1b2c3d",
		Result: "ok", OldFingerprint: oldFingerprint, NewFingerprint: newFingerprint}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"at":"2026-12-14T08:00:00Z","from":"127.0.0.1","action":"node.add","node":"n-0a1b2c3d","result":"ok"}` + "\n" +
		`{"at":"2026-12-14T08:01:00Z","action":"settings.update","result":"error","code":"invalid_config"}` + "\n" +
		`{"at":"2026-12-14T08:02:00Z","from":"::1","action":"nodeview.POST","node":"n-0a1b2c3d","result":"ok",` +
		`"via":"127.0.0.1","route":"POST /api/studio-keys/{id}/export","status":200}` + "\n" +
		`{"at":"2026-12-14T08:03:00Z","from":"127.0.0.1","action":"node.repin","node":"n-0a1b2c3d","result":"ok",` +
		`"old_fingerprint":"` + oldFingerprint + `","new_fingerprint":"` + newFingerprint + `"}` + "\n"
	if string(data) != want {
		t.Fatalf("审计日志：\n%s\n应为：\n%s", data, want)
	}
	if runtime.GOOS != "windows" {
		if mode := fileMode(t, path); mode != 0o600 {
			t.Fatalf("审计日志的权限 %o", mode)
		}
	}
	// 换行与引号经 JSON 转义，不能伪造一行
	if err := audit.Append(Entry{Action: "node.delete", Node: "n-1\n{\"action\":\"forged\"}", Result: "ok"}); err != nil {
		t.Fatal(err)
	}
	if lines := readAuditLines(t, path); len(lines) != 5 || lines[4]["node"] != "n-1\n{\"action\":\"forged\"}" {
		t.Fatalf("转义：%v", lines)
	}

	// 再写一行就超过上限时：现在的文件改名为 .1，新文件从这一行开始；再轮换一次替换掉更早的 .1（只留一个旧文件）
	rotated := path + ".1"
	for written := 0; ; written++ {
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		entry := Entry{At: at, Action: "node.capacity", Node: fmt.Sprintf("n-%08x", written), Result: "ok"}
		if err := audit.Append(entry); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(rotated); err == nil {
			after, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			line, _ := json.Marshal(entry)
			if before.Size()+int64(len(line))+1 <= audit.MaxBytes || after.Size() != int64(len(line))+1 {
				t.Fatalf("轮换的时机：之前 %d 字节，之后 %d 字节，这一行 %d 字节", before.Size(), after.Size(), len(line)+1)
			}
			break
		}
		if written > 100 {
			t.Fatal("一直没有轮换")
		}
	}
	firstOld := readAuditLines(t, rotated)
	if len(firstOld) < 3 || firstOld[0]["action"] != "node.add" {
		t.Fatalf("第一个旧文件：%v", firstOld)
	}
	if info, err := os.Stat(rotated); err != nil || info.Size() > audit.MaxBytes {
		t.Fatalf("旧文件的大小：%v %v", info, err)
	}
	for range 100 {
		if err := audit.Append(Entry{Action: "node.restart", Node: "n-0a1b2c3d", Result: "ok"}); err != nil {
			t.Fatal(err)
		}
	}
	secondOld := readAuditLines(t, rotated)
	if len(secondOld) == 0 || secondOld[0]["action"] == "node.add" {
		t.Fatalf("第二次轮换应替换掉更早的旧文件：%v", secondOld[:1])
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !slices.Equal(names, []string{AuditFile, AuditFile + ".1"}) {
		t.Fatalf("目录里 %q（只留一个旧文件）", names)
	}
	if runtime.GOOS != "windows" {
		if mode := fileMode(t, rotated); mode != 0o600 {
			t.Fatalf("旧文件的权限 %o", mode)
		}
	}

	// 并发追加（-race）：每一行都完整，一行不少
	concurrent := &Audit{Path: filepath.Join(t.TempDir(), AuditFile)}
	const writers, each = 8, 50
	var group sync.WaitGroup
	for writer := range writers {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range each {
				entry := Entry{Action: "nodeview.post", Node: fmt.Sprintf("n-%02x%06x", writer, index), Result: "ok"}
				if err := concurrent.Append(entry); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	group.Wait()
	lines := readAuditLines(t, concurrent.Path)
	if len(lines) != writers*each {
		t.Fatalf("并发追加：%d 行（应为 %d）", len(lines), writers*each)
	}
	seen := make(map[string]bool)
	for _, line := range lines {
		node, _ := line["node"].(string)
		if seen[node] || line["at"] == nil {
			t.Fatalf("重复或缺字段：%v", line)
		}
		seen[node] = true
	}
	// 并发写触发轮换时也不丢行、不留第二个旧文件
	small := &Audit{Path: filepath.Join(t.TempDir(), AuditFile), MaxBytes: 2048}
	group = sync.WaitGroup{}
	for writer := range writers {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range each {
				if err := small.Append(Entry{Action: "node.restart", Node: fmt.Sprintf("n-%02x%06x", writer, index), Result: "ok"}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	group.Wait()
	for _, name := range []string{small.Path, small.Path + ".1"} {
		info, err := os.Stat(name)
		if err != nil || info.Size() > small.MaxBytes {
			t.Fatalf("%s：%v %v", filepath.Base(name), info, err)
		}
		readAuditLines(t, name)
	}

	// 目录不存在：报错，不带绝对路径
	missing := &Audit{Path: filepath.Join(dir, "missing", AuditFile)}
	if err := missing.Append(Entry{Action: "node.add", Result: "ok"}); err == nil || strings.Contains(err.Error(), dir) {
		t.Fatalf("目录不存在：%v", err)
	}
}
