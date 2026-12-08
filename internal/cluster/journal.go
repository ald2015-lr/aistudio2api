package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 主控的迁移日志 runtime/cluster/journal.jsonl（C2 起接入）：每一步先写日志再执行，一行一条 JSON，写完 fsync。崩溃后按日志恢复
// （Pending 归并出没有完成的迁移，先问源端账户还在不在、epoch 是多少，再决定重做迁出还是用落盘的包继续迁入）。
// 一次写入是“一行 JSON + 换行”，崩溃时最多留下最后半行：打开时截掉（那一步没有确认、没有执行），读取时忽略；中间的行损坏是
// 文件被改坏了，报 ErrJournalCorrupt，不猜
const (
	StepDetachStart   = "detach-start"
	StepDetached      = "detached"
	StepMirrored      = "mirrored"
	StepAttachStart   = "attach-start"
	StepAttached      = "attached"
	StepAttachUnknown = "attach-unknown"
	StepParked        = "parked"
	StepDone          = "done"
)

// ErrJournalCorrupt 表示迁移日志中间有损坏的行（不是崩溃留下的最后半行）
var ErrJournalCorrupt = errors.New("迁移日志损坏")

// JournalEntry 为迁移日志的一条：Move 为迁移编号，Group 为端口组（以单个账户为单位时为空），From、To 为源与目标（local 或节点 ID）
type JournalEntry struct {
	At    time.Time `json:"at"`
	Move  string    `json:"move"`
	Group string    `json:"group,omitempty"`
	From  string    `json:"from"`
	To    string    `json:"to"`
	Epoch uint64    `json:"epoch"`
	Step  string    `json:"step"`
	IDs   []string  `json:"ids"`
	Error string    `json:"error,omitempty"`
}

// knownStep 判断是已知的步骤
func knownStep(step string) bool {
	switch step {
	case StepDetachStart, StepDetached, StepMirrored, StepAttachStart, StepAttached, StepAttachUnknown, StepParked, StepDone:
		return true
	}
	return false
}

// validate 校验一条记录：迁移编号非空、步骤已知、账户 ID 合规
func (entry JournalEntry) validate() error {
	if entry.Move == "" {
		return errors.New("迁移编号为空")
	}
	if !knownStep(entry.Step) {
		return fmt.Errorf("未知的步骤 %q", entry.Step)
	}
	for _, id := range entry.IDs {
		if err := ValidAccountID(id); err != nil {
			return err
		}
	}
	return nil
}

// journalFile 为迁移日志用到的文件操作（生产为 *os.File；测试换成在指定步骤失败的文件，模拟写了一半失败、截回也失败）
type journalFile interface {
	Write([]byte) (int, error)
	Sync() error
	Truncate(int64) error
	Stat() (os.FileInfo, error)
	Close() error
}

// openJournalFile 以追加方式打开日志文件；只给测试替换
var openJournalFile = func(path string) (journalFile, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, fileMode)
}

// Journal 为打开着、只追加的迁移日志
type Journal struct {
	mu   sync.Mutex
	path string
	file journalFile
	// size 为已确认写入的字节数：一次追加失败时截回这里，不让下一条接在半行后面
	size int64
	// broken 为追加失败后截不回时停用日志的原因：之后的追加与压缩一律返回它，要重新打开（打开时 repairJournal 截掉结尾的半行）
	broken error
}

// OpenJournal 打开迁移日志（所在目录不存在时建好，0700；文件 0600）：先修复（结尾没有换行时截到最后一个换行，truncated 为真），
// 再以追加方式打开
func OpenJournal(path string) (_ *Journal, _ bool, err error) {
	defer func() { err = Pathless(err) }()
	directory := filepath.Dir(path)
	if _, err := EnsureDir(directory); err != nil {
		return nil, false, err
	}
	truncated, err := repairJournal(path)
	if err != nil {
		return nil, false, err
	}
	journal := &Journal{path: path}
	if err := journal.open(); err != nil {
		return nil, false, err
	}
	return journal, truncated, nil
}

// repairJournal 把结尾没有换行的半行截掉
func repairJournal(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读取迁移日志: %w", err)
	}
	if len(data) == 0 || data[len(data)-1] == '\n' {
		return false, nil
	}
	keep := int64(bytes.LastIndexByte(data, '\n') + 1)
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return false, fmt.Errorf("修复迁移日志: %w", err)
	}
	defer file.Close()
	if err := file.Truncate(keep); err != nil {
		return false, fmt.Errorf("修复迁移日志: %w", err)
	}
	if err := file.Sync(); err != nil {
		return false, fmt.Errorf("修复迁移日志: %w", err)
	}
	return true, nil
}

// open 以追加方式打开（不存在时创建并同步目录），校验权限，记下当前大小
func (j *Journal) open() error {
	_, statErr := os.Lstat(j.path)
	file, err := openJournalFile(j.path)
	if err != nil {
		return fmt.Errorf("打开迁移日志: %w", err)
	}
	if _, err := CheckFileMode(j.path); err != nil {
		file.Close()
		return err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return fmt.Errorf("读取迁移日志: %w", err)
	}
	if errors.Is(statErr, fs.ErrNotExist) {
		if err := SyncDir(filepath.Dir(j.path)); err != nil {
			file.Close()
			return err
		}
	}
	j.file, j.size = file, info.Size()
	return nil
}

// Append 追加一条（At 为零时记为现在）：一行 JSON 加换行，写完 fsync 才返回，调用方之后才执行这一步（先写后做）。写入或同步失败时截回
// 追加之前的长度并返回错误，调用方不能执行这一步；截不回时日志停用（见 rollbackLocked），之后的追加都报错，要重新打开
func (j *Journal) Append(entry JournalEntry) (err error) {
	defer func() { err = Pathless(err) }()
	if err := entry.validate(); err != nil {
		return err
	}
	if entry.At.IsZero() {
		entry.At = time.Now()
	}
	entry.At = entry.At.UTC()
	if entry.IDs == nil {
		entry.IDs = []string{}
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.usableLocked(); err != nil {
		return err
	}
	if _, err := j.file.Write(line); err != nil {
		return j.rollbackLocked(fmt.Errorf("写入迁移日志: %w", err))
	}
	if err := j.file.Sync(); err != nil {
		return j.rollbackLocked(fmt.Errorf("同步迁移日志: %w", err))
	}
	j.size += int64(len(line))
	return nil
}

// usableLocked 返回日志不能追加的原因：已关闭，或追加失败后截不回而停用。调用方持有 j.mu
func (j *Journal) usableLocked() error {
	if j.broken != nil {
		return j.broken
	}
	if j.file == nil {
		return errors.New("迁移日志已关闭")
	}
	return nil
}

// rollbackLocked 处理一次失败的追加（cause 为写入或同步的错误），返回给调用方的错误：把文件截回上一次确认写入的长度并同步。截不回（或截回后
// 同步失败）时文件结尾可能留着半行：关闭文件、停用日志，之后的追加一律报错——否则下一条接在半行后面成为中间损坏的一行（ErrJournalCorrupt，
// 打开时修不了），记下的长度也与文件对不上。重新打开时 repairJournal 截掉结尾的半行。调用方持有 j.mu
func (j *Journal) rollbackLocked(cause error) error {
	err := j.file.Truncate(j.size)
	if err == nil {
		err = j.file.Sync()
	}
	if err == nil {
		return cause
	}
	_ = j.file.Close()
	j.file = nil
	j.broken = fmt.Errorf("迁移日志追加失败后截不回，已停用，需要重新打开: %w", err)
	return errors.Join(cause, j.broken)
}

// Close 关闭日志；之后 Append 报错
func (j *Journal) Close() (err error) {
	defer func() { err = Pathless(err) }()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.file == nil {
		return nil
	}
	err = j.file.Close()
	j.file = nil
	return err
}

// ReadJournal 读出全部条目：文件不存在时为空；结尾没有换行的半行忽略（tailIgnored 为真）；中间的行解析失败或不合规时返回 ErrJournalCorrupt
func ReadJournal(path string) (entries []JournalEntry, tailIgnored bool, err error) {
	defer func() { err = Pathless(err) }()
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("读取迁移日志: %w", err)
	}
	return parseJournal(data)
}

// parseJournal 解析日志内容（见 ReadJournal）
func parseJournal(data []byte) ([]JournalEntry, bool, error) {
	var entries []JournalEntry
	tailIgnored := false
	for number := 1; len(data) > 0; number++ {
		end := bytes.IndexByte(data, '\n')
		if end < 0 {
			tailIgnored = true
			break
		}
		line := data[:end]
		data = data[end+1:]
		var entry JournalEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			return nil, false, fmt.Errorf("%w: 第 %d 行: %v", ErrJournalCorrupt, number, err)
		}
		if err := entry.validate(); err != nil {
			return nil, false, fmt.Errorf("%w: 第 %d 行: %v", ErrJournalCorrupt, number, err)
		}
		entries = append(entries, entry)
	}
	return entries, tailIgnored, nil
}

// PendingMove 为按迁移编号归并的一次迁移：Group、From、To、Epoch、IDs 取最近一条带了这些字段的记录，Last、LastAt、Error 为最后一步
type PendingMove struct {
	Move, Group, From, To string
	Epoch                 uint64
	IDs                   []string
	Last                  string
	LastAt                time.Time
	Error                 string
}

// mergeMoves 按迁移编号归并，按首次出现的顺序
func mergeMoves(entries []JournalEntry) []PendingMove {
	index := make(map[string]int)
	var moves []PendingMove
	for _, entry := range entries {
		position, seen := index[entry.Move]
		if !seen {
			position = len(moves)
			index[entry.Move] = position
			moves = append(moves, PendingMove{Move: entry.Move})
		}
		move := &moves[position]
		if entry.Group != "" {
			move.Group = entry.Group
		}
		if entry.From != "" {
			move.From = entry.From
		}
		if entry.To != "" {
			move.To = entry.To
		}
		if entry.Epoch != 0 {
			move.Epoch = entry.Epoch
		}
		if len(entry.IDs) > 0 {
			move.IDs = append([]string(nil), entry.IDs...)
		}
		move.Last, move.LastAt, move.Error = entry.Step, entry.At, entry.Error
	}
	return moves
}

// Pending 返回没有完成的迁移（最后一步不是 done、parked），按首次出现的顺序
func Pending(entries []JournalEntry) []PendingMove {
	var pending []PendingMove
	for _, move := range mergeMoves(entries) {
		if move.Last != StepDone && move.Last != StepParked {
			pending = append(pending, move)
		}
	}
	return pending
}

// Parked 返回停放在镜像里的迁移（最后一步是 parked），按首次出现的顺序
func Parked(entries []JournalEntry) []PendingMove {
	var parked []PendingMove
	for _, move := range mergeMoves(entries) {
		if move.Last == StepParked {
			parked = append(parked, move)
		}
	}
	return parked
}

// Compact 压缩日志：只保留没有完成与停放的迁移的全部条目（顺序不变），已完成的迁移整个去掉。临时文件写好、fsync、改名、fsync 目录之后
// 重新以追加方式打开；日志中间有损坏的行时报 ErrJournalCorrupt、什么都不改；文件结尾的半行一并去掉。参数为压缩时刻，目前不参与判断
// （留给以后给已完成的迁移设保留期）。日志已关闭或已停用（见 rollbackLocked）时报错
func (j *Journal) Compact(time.Time) (err error) {
	defer func() { err = Pathless(err) }()
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := j.usableLocked(); err != nil {
		return err
	}
	data, err := os.ReadFile(j.path)
	if err != nil {
		return fmt.Errorf("读取迁移日志: %w", err)
	}
	entries, _, err := parseJournal(data)
	if err != nil {
		return err
	}
	keep := make(map[string]bool)
	for _, move := range mergeMoves(entries) {
		keep[move.Move] = move.Last != StepDone
	}
	var buffer bytes.Buffer
	for _, entry := range entries {
		if !keep[entry.Move] {
			continue
		}
		line, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		buffer.Write(line)
		buffer.WriteByte('\n')
	}
	if err := WriteFileAtomic(j.path, buffer.Bytes()); err != nil {
		return err
	}
	if err := j.file.Close(); err != nil {
		return fmt.Errorf("关闭迁移日志: %w", err)
	}
	j.file = nil
	return j.open()
}
