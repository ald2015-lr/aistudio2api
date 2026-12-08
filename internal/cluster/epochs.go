package cluster

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// 节点的 epoch 表 runtime/cluster/epochs.json：每个账户在本机的最后一个 epoch 与状态（active：在本机运行；detached：已迁出，包在
// Bundle 指向的位置）。迁入按它拒绝更旧的 epoch、同一 epoch 重放直接算成功；迁出同一 epoch 重放时直接返回已落盘的包。
// 文件格式：{"version":1,"accounts":{"a@example.com":{"epoch":8,"state":"active","at":"…"}}}
const (
	EpochActive   = "active"
	EpochDetached = "detached"
)

// epochsVersion 为 epochs.json 的格式版本
const epochsVersion = 1

// EpochEntry 为一个账户在本机的 epoch 记录；Target、Bundle、SHA256 与 Size 只在 detached 时有（Bundle 为相对 runtime/cluster 的路径）
type EpochEntry struct {
	Epoch  uint64    `json:"epoch"`
	State  string    `json:"state"`
	At     time.Time `json:"at"`
	Target string    `json:"target,omitempty"`
	Bundle string    `json:"bundle,omitempty"`
	SHA256 string    `json:"sha256,omitempty"`
	Size   int64     `json:"size,omitempty"`
}

// epochsFile 为 epochs.json 的内容
type epochsFile struct {
	Version  int                   `json:"version"`
	Accounts map[string]EpochEntry `json:"accounts"`
}

// EpochStore 为节点的 epoch 表：内存一份、改动先原子写文件成功再替换内存
type EpochStore struct {
	mu       sync.Mutex
	path     string
	accounts map[string]EpochEntry
}

// OpenEpochs 打开 epoch 表（所在目录不存在时建好，0700）：文件不存在时为空表（第一次改动才写文件）；文件损坏、格式版本不对或有不合规的
// 记录时报错，不当成空表（空表会让迁走的账户被当成从没来过）。notes 为修正了目录或文件权限的提示，调用方写成 WARN
func OpenEpochs(path string) (*EpochStore, []string, error) {
	var notes []string
	directory := filepath.Dir(path)
	if repaired, err := EnsureDir(directory); err != nil {
		return nil, nil, err
	} else if repaired {
		notes = append(notes, "集群目录权限过宽，已改为 0700 | 目录="+filepath.Base(directory))
	}
	store := &EpochStore{path: path, accounts: make(map[string]EpochEntry)}
	if repaired, err := CheckFileMode(path); err == nil && repaired {
		notes = append(notes, "集群文件权限过宽，已改为 0600 | 文件="+filepath.Base(path))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	var file epochsFile
	exists, err := ReadJSON(path, &file)
	if err != nil {
		return nil, nil, err
	}
	if !exists {
		return store, notes, nil
	}
	if file.Version != epochsVersion {
		return nil, nil, fmt.Errorf("%s 的格式版本 %d 不是 %d", filepath.Base(path), file.Version, epochsVersion)
	}
	for id, entry := range file.Accounts {
		if err := validEpochEntry(id, entry); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
		}
	}
	if file.Accounts != nil {
		store.accounts = file.Accounts
	}
	return store, notes, nil
}

// validEpochEntry 校验一条记录：账户 ID 合规、epoch 大于 0、状态已知
func validEpochEntry(id string, entry EpochEntry) error {
	if err := ValidAccountID(id); err != nil {
		return err
	}
	if entry.Epoch == 0 {
		return errors.New("epoch 必须大于 0")
	}
	if entry.State != EpochActive && entry.State != EpochDetached {
		return fmt.Errorf("未知的状态 %q", entry.State)
	}
	return nil
}

// Get 返回账户的记录
func (s *EpochStore) Get(id string) (EpochEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.accounts[id]
	return entry, ok
}

// Snapshot 返回全部记录的副本
func (s *EpochStore) Snapshot() map[string]EpochEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.accounts)
}

// Apply 一次改动多个账户：值为 nil 的删除，其余整条替换（At 为零时记为 now）。先算出新表并原子写文件，写成功才替换内存；
// 任何一条不合规或写文件失败时什么都不改；没有改动时什么也不写
func (s *EpochStore) Apply(changes map[string]*EpochEntry, now time.Time) error {
	if len(changes) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := maps.Clone(s.accounts)
	for id, change := range changes {
		if change == nil {
			if err := ValidAccountID(id); err != nil {
				return err
			}
			delete(next, id)
			continue
		}
		entry := *change
		if entry.At.IsZero() {
			entry.At = now
		}
		entry.At = entry.At.UTC()
		if err := validEpochEntry(id, entry); err != nil {
			return err
		}
		next[id] = entry
	}
	if err := s.writeLocked(next); err != nil {
		return err
	}
	s.accounts = next
	return nil
}

// PruneDetached 删除 at 早于 before 的 detached 记录（迁出的包保留期过后，C2 接到启动与每日清理），返回删掉的账户（排序）
func (s *EpochStore) PruneDetached(before time.Time) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed []string
	next := maps.Clone(s.accounts)
	for id, entry := range s.accounts {
		if entry.State == EpochDetached && entry.At.Before(before) {
			delete(next, id)
			removed = append(removed, id)
		}
	}
	if len(removed) == 0 {
		return nil, nil
	}
	if err := s.writeLocked(next); err != nil {
		return nil, err
	}
	s.accounts = next
	sort.Strings(removed)
	return removed, nil
}

// writeLocked 原子写出 accounts；调用方持有 s.mu
func (s *EpochStore) writeLocked(accounts map[string]EpochEntry) error {
	data, err := encodeIndented(epochsFile{Version: epochsVersion, Accounts: accounts})
	if err != nil {
		return err
	}
	return WriteFileAtomic(s.path, data)
}
