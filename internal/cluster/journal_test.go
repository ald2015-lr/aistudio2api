package cluster

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var journalTestNow = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

// moveSteps 为一次完整的计划内迁移依次写下的步骤
var moveSteps = []string{StepDetachStart, StepDetached, StepMirrored, StepAttachStart, StepAttached, StepDone}

// moveEntry 返回迁移 move 的一步
func moveEntry(move string, step string, at time.Time) JournalEntry {
	return JournalEntry{At: at, Move: move, Group: "p10023", From: OwnerLocal, To: "n1", Epoch: 8, Step: step, IDs: []string{"a@example.com", "b@example.com"}}
}

// openTestJournal 打开测试日志
func openTestJournal(t *testing.T, path string) *Journal {
	t.Helper()
	journal, _, err := OpenJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { journal.Close() })
	return journal
}

// TestJournalAppendRead 追加的每一条是一行 JSON 加换行（文件 0600、目录 0700）；不合规的条目不写；关闭后不能追加
func TestJournalAppendRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runtime", "cluster", "journal.jsonl")
	journal := openTestJournal(t, path)
	assertPerm(t, filepath.Dir(path), 0o700)
	assertPerm(t, path, 0o600)
	for index, step := range moveSteps[:3] {
		if err := journal.Append(moveEntry("m-1", step, journalTestNow.Add(time.Duration(index)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	for name, entry := range map[string]JournalEntry{
		"迁移编号为空":    {Step: StepDone},
		"步骤未知":      {Move: "m-1", Step: "teleport"},
		"账户 ID 不合规": {Move: "m-1", Step: StepDone, IDs: []string{"../x"}},
	} {
		if err := journal.Append(entry); err == nil {
			t.Fatalf("%s：应报错", name)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if lines := bytes.Split(bytes.TrimSuffix(data, []byte("\n")), []byte("\n")); len(lines) != 3 || data[len(data)-1] != '\n' {
		t.Fatalf("应为 3 行、以换行结尾：%q", data)
	}
	entries, tail, err := ReadJournal(path)
	if err != nil || tail || len(entries) != 3 || entries[2].Step != StepMirrored || !entries[0].At.Equal(journalTestNow) ||
		!slices.Equal(entries[1].IDs, []string{"a@example.com", "b@example.com"}) {
		t.Fatalf("读出：%+v tail=%v err=%v", entries, tail, err)
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	if err := journal.Append(moveEntry("m-1", StepDone, journalTestNow)); err == nil {
		t.Fatal("关闭后追加应报错")
	}
	if entries, _, err := ReadJournal(filepath.Join(t.TempDir(), "missing.jsonl")); err != nil || entries != nil {
		t.Fatalf("不存在的日志：%v %v", entries, err)
	}
}

// TestJournalTruncatedTail 崩溃留下最后半行：读取时忽略并报告；打开时截掉，之后追加的条目接在完整的行后面
func TestJournalTruncatedTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	journal := openTestJournal(t, path)
	for _, step := range moveSteps[:2] {
		if err := journal.Append(moveEntry("m-1", step, journalTestNow)); err != nil {
			t.Fatal(err)
		}
	}
	journal.Close()
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(slices.Clone(whole), []byte(`{"at":"2026-12-07T10:00:00Z","move":"m-1","st`)...), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, tail, err := ReadJournal(path)
	if err != nil || !tail || len(entries) != 2 {
		t.Fatalf("读取：%d 条 tail=%v err=%v", len(entries), tail, err)
	}
	reopened, truncated, err := OpenJournal(path)
	if err != nil || !truncated {
		t.Fatalf("打开应截掉半行：truncated=%v err=%v", truncated, err)
	}
	defer reopened.Close()
	if data, _ := os.ReadFile(path); !bytes.Equal(data, whole) {
		t.Fatalf("截掉后应只剩完整的行：%q", data)
	}
	if err := reopened.Append(moveEntry("m-1", StepMirrored, journalTestNow)); err != nil {
		t.Fatal(err)
	}
	entries, tail, err = ReadJournal(path)
	if err != nil || tail || len(entries) != 3 || entries[2].Step != StepMirrored {
		t.Fatalf("追加后：%d 条 tail=%v err=%v", len(entries), tail, err)
	}
	// 只有半行（第一条就没写完）：截成空文件
	only := filepath.Join(t.TempDir(), "journal.jsonl")
	if err := os.WriteFile(only, []byte(`{"move":`), 0o600); err != nil {
		t.Fatal(err)
	}
	journal, truncated, err = OpenJournal(only)
	if err != nil || !truncated {
		t.Fatalf("只有半行：%v %v", truncated, err)
	}
	journal.Close()
	if data, _ := os.ReadFile(only); len(data) != 0 {
		t.Fatalf("应截成空文件：%q", data)
	}
}

// TestJournalCorruptMiddle 中间的行损坏或不合规时读取报 ErrJournalCorrupt；压缩同样报错、不改文件
func TestJournalCorruptMiddle(t *testing.T) {
	for name, middle := range map[string]string{
		"不是 JSON": "garbage",
		"步骤未知":    `{"move":"m-1","step":"teleport","ids":[]}`,
		"迁移编号为空":  `{"step":"done","ids":[]}`,
	} {
		path := filepath.Join(t.TempDir(), "journal.jsonl")
		journal := openTestJournal(t, path)
		if err := journal.Append(moveEntry("m-1", StepDetachStart, journalTestNow)); err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteString(middle + "\n"); err != nil {
			t.Fatal(err)
		}
		file.Close()
		if err := journal.Append(moveEntry("m-1", StepDetached, journalTestNow)); err != nil {
			t.Fatal(err)
		}
		before, _ := os.ReadFile(path)
		if _, _, err := ReadJournal(path); !errors.Is(err, ErrJournalCorrupt) {
			t.Fatalf("%s：读取应报 ErrJournalCorrupt：%v", name, err)
		}
		if err := journal.Compact(journalTestNow); !errors.Is(err, ErrJournalCorrupt) {
			t.Fatalf("%s：压缩应报 ErrJournalCorrupt：%v", name, err)
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(after, before) {
			t.Fatalf("%s：压缩失败时不应改文件", name)
		}
	}
}

// TestJournalPending 按迁移编号归并：最后一步不是 done、parked 的按首次出现的顺序列为没有完成；parked 的另列；字段取最近带了它的一条
func TestJournalPending(t *testing.T) {
	at := func(seconds int) time.Time { return journalTestNow.Add(time.Duration(seconds) * time.Second) }
	entries := []JournalEntry{
		moveEntry("m-done", StepDetachStart, at(0)),
		moveEntry("m-detach", StepDetachStart, at(1)),
		moveEntry("m-done", StepDetached, at(2)),
		moveEntry("m-unknown", StepDetachStart, at(3)),
		moveEntry("m-parked", StepDetachStart, at(4)),
		moveEntry("m-detach", StepDetached, at(5)),
		moveEntry("m-done", StepMirrored, at(6)),
		moveEntry("m-unknown", StepDetached, at(7)),
		moveEntry("m-done", StepAttachStart, at(8)),
		moveEntry("m-parked", StepParked, at(9)),
		moveEntry("m-done", StepAttached, at(10)),
		moveEntry("m-done", StepDone, at(11)),
		{At: at(12), Move: "m-unknown", Step: StepAttachUnknown, Error: "超时", IDs: []string{"a@example.com"}},
	}
	pending := Pending(entries)
	if len(pending) != 2 || pending[0].Move != "m-detach" || pending[1].Move != "m-unknown" {
		t.Fatalf("没有完成的迁移：%+v", pending)
	}
	if move := pending[0]; move.Last != StepDetached || !move.LastAt.Equal(at(5)) || move.Group != "p10023" || move.From != OwnerLocal ||
		move.To != "n1" || move.Epoch != 8 || len(move.IDs) != 2 {
		t.Fatalf("m-detach：%+v", move)
	}
	// 最后一条没带 Group、From、To 与 Epoch：沿用之前的；IDs 取最近带了它的一条
	if move := pending[1]; move.Last != StepAttachUnknown || move.Error != "超时" || move.Group != "p10023" || move.To != "n1" ||
		move.Epoch != 8 || !slices.Equal(move.IDs, []string{"a@example.com"}) {
		t.Fatalf("m-unknown：%+v", move)
	}
	parked := Parked(entries)
	if len(parked) != 1 || parked[0].Move != "m-parked" || parked[0].Last != StepParked {
		t.Fatalf("停放的迁移：%+v", parked)
	}
	if len(Pending(nil)) != 0 || len(Parked(nil)) != 0 {
		t.Fatal("空日志没有迁移")
	}
}

// TestJournalCrashRecovery 在每一步之后崩溃（下一步只写了半行）：重新打开截掉半行，Pending 还原出停在那一步的迁移；写完 done 之后没有
// 没完成的迁移
func TestJournalCrashRecovery(t *testing.T) {
	for done := 1; done <= len(moveSteps); done++ {
		t.Run(fmt.Sprintf("写完%d步", done), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "journal.jsonl")
			journal := openTestJournal(t, path)
			for index, step := range moveSteps[:done] {
				if err := journal.Append(moveEntry("m-1", step, journalTestNow.Add(time.Duration(index)*time.Second))); err != nil {
					t.Fatal(err)
				}
			}
			journal.Close()
			if done < len(moveSteps) {
				file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := file.WriteString(`{"at":"2026-12-07T10:00:09Z","move":"m-1","step":"` + moveSteps[done][:3]); err != nil {
					t.Fatal(err)
				}
				file.Close()
			}
			reopened, truncated, err := OpenJournal(path)
			if err != nil || truncated != (done < len(moveSteps)) {
				t.Fatalf("重新打开：truncated=%v err=%v", truncated, err)
			}
			reopened.Close()
			entries, tail, err := ReadJournal(path)
			if err != nil || tail || len(entries) != done {
				t.Fatalf("读取：%d 条 tail=%v err=%v", len(entries), tail, err)
			}
			pending := Pending(entries)
			if done == len(moveSteps) {
				if len(pending) != 0 {
					t.Fatalf("写完 done 之后不应有没完成的迁移：%+v", pending)
				}
				return
			}
			if len(pending) != 1 || pending[0].Last != moveSteps[done-1] || pending[0].Epoch != 8 || len(pending[0].IDs) != 2 {
				t.Fatalf("应停在 %s：%+v", moveSteps[done-1], pending)
			}
		})
	}
}

// TestJournalCompact 压缩只保留没有完成与停放的迁移的全部条目（顺序不变），已完成的（不论多久之前）整个去掉，之后照常追加；文件仍是 0600
func TestJournalCompact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	journal := openTestJournal(t, path)
	old, recent := journalTestNow.Add(-48*time.Hour), journalTestNow.Add(-time.Hour)
	write := func(move string, steps []string, at time.Time) {
		for _, step := range steps {
			if err := journal.Append(moveEntry(move, step, at)); err != nil {
				t.Fatal(err)
			}
		}
	}
	write("m-old", moveSteps, old)
	write("m-pending", moveSteps[:2], old)
	write("m-recent", moveSteps, recent)
	write("m-parked", []string{StepDetachStart, StepParked}, old)
	if err := journal.Compact(journalTestNow); err != nil {
		t.Fatal(err)
	}
	assertPerm(t, path, 0o600)
	entries, _, err := ReadJournal(path)
	if err != nil {
		t.Fatal(err)
	}
	var moves []string
	for _, entry := range entries {
		if len(moves) == 0 || moves[len(moves)-1] != entry.Move {
			moves = append(moves, entry.Move)
		}
	}
	if !slices.Equal(moves, []string{"m-pending", "m-parked"}) || len(entries) != 2+2 {
		t.Fatalf("压缩后：%v（%d 条）", moves, len(entries))
	}
	if err := journal.Append(moveEntry("m-pending", StepMirrored, journalTestNow)); err != nil {
		t.Fatal(err)
	}
	entries, _, err = ReadJournal(path)
	if err != nil || entries[len(entries)-1].Step != StepMirrored || Pending(entries)[0].Last != StepMirrored {
		t.Fatalf("压缩后追加：%v", err)
	}
}

// TestJournalConcurrentAppend 并发追加：每一条都是完整的一行
func TestJournalConcurrentAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	journal := openTestJournal(t, path)
	var group sync.WaitGroup
	for worker := range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range 20 {
				if err := journal.Append(moveEntry(fmt.Sprintf("m-%d-%d", worker, index), StepDetachStart, journalTestNow)); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	group.Wait()
	entries, tail, err := ReadJournal(path)
	if err != nil || tail || len(entries) != 160 || len(Pending(entries)) != 160 {
		t.Fatalf("并发追加：%d 条 tail=%v err=%v", len(entries), tail, err)
	}
}

// halfWriteFile 为模拟写入故障的日志文件：halfWrite 为真时下一次写入只写一半就报错，failTruncate 为真时截回报错（之后的写入照常成功）
type halfWriteFile struct {
	*os.File
	halfWrite, failTruncate bool
}

func (file *halfWriteFile) Write(data []byte) (int, error) {
	if file.halfWrite {
		file.halfWrite = false
		written, _ := file.File.Write(data[:len(data)/2])
		return written, errors.New("模拟的写入失败")
	}
	return file.File.Write(data)
}

func (file *halfWriteFile) Truncate(size int64) error {
	if file.failTruncate {
		return errors.New("模拟的截回失败")
	}
	return file.File.Truncate(size)
}

// TestJournalRollbackFailure 追加写了一半失败：截得回时文件回到追加之前、日志照常可用；截不回时日志停用（之后的追加与压缩都报错，不会接在
// 半行后面成为中间损坏的一行），重新打开截掉结尾的半行，已确认的记录都在、可以继续追加
func TestJournalRollbackFailure(t *testing.T) {
	var current *halfWriteFile
	original := openJournalFile
	openJournalFile = func(path string) (journalFile, error) {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, fileMode)
		if err != nil {
			return nil, err
		}
		current = &halfWriteFile{File: file}
		return current, nil
	}
	t.Cleanup(func() { openJournalFile = original })
	path := filepath.Join(t.TempDir(), "journal.jsonl")
	journal := openTestJournal(t, path)
	if err := journal.Append(moveEntry("m-1", StepDetachStart, journalTestNow)); err != nil {
		t.Fatal(err)
	}
	confirmed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// 截得回：文件不变，下一条照常追加
	current.halfWrite = true
	if err := journal.Append(moveEntry("m-1", StepDetached, journalTestNow)); err == nil {
		t.Fatal("写入失败应报错")
	}
	if data, _ := os.ReadFile(path); !bytes.Equal(data, confirmed) {
		t.Fatalf("截回之后文件应回到追加之前：%q", data)
	}
	if err := journal.Append(moveEntry("m-1", StepDetached, journalTestNow)); err != nil {
		t.Fatal(err)
	}
	if confirmed, err = os.ReadFile(path); err != nil {
		t.Fatal(err)
	}

	// 截不回：日志停用
	current.halfWrite, current.failTruncate = true, true
	err = journal.Append(moveEntry("m-1", StepMirrored, journalTestNow))
	if err == nil || !strings.Contains(err.Error(), "已停用") {
		t.Fatalf("截不回时应报错并停用：%v", err)
	}
	if err := journal.Append(moveEntry("m-1", StepAttachStart, journalTestNow)); err == nil || !strings.Contains(err.Error(), "需要重新打开") {
		t.Fatalf("停用之后的追加应报错：%v", err)
	}
	if err := journal.Compact(journalTestNow); err == nil {
		t.Fatal("停用之后不能压缩")
	}
	if err := journal.Close(); err != nil {
		t.Fatal(err)
	}
	if _, tail, err := ReadJournal(path); err != nil || !tail {
		t.Fatalf("文件结尾只是半行（没有接上别的行）：tail=%v err=%v", tail, err)
	}
	reopened, truncated, err := OpenJournal(path)
	if err != nil || !truncated {
		t.Fatalf("重新打开应截掉半行：%v %v", truncated, err)
	}
	defer reopened.Close()
	if data, _ := os.ReadFile(path); !bytes.Equal(data, confirmed) {
		t.Fatalf("重新打开后应只剩已确认的行：%q", data)
	}
	if err := reopened.Append(moveEntry("m-1", StepMirrored, journalTestNow)); err != nil {
		t.Fatal(err)
	}
	entries, tail, err := ReadJournal(path)
	if err != nil || tail || len(entries) != 3 || entries[2].Step != StepMirrored {
		t.Fatalf("重新打开后追加：%d 条 tail=%v err=%v", len(entries), tail, err)
	}
}
