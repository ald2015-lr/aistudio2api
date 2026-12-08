package cluster

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 主控的权威表（runtime/cluster/，C2 起接入）：accounts.json 为账户 → 归属（本机或节点）、epoch 与状态；ports.json 为固定分配的
// 端口段与端口 → 归属、角色（已分配或备用）与停用时间。两个文件各带同一个分配版本 assign_version：每次提交加一，先写 ports.json
// 再写 accounts.json（各自原子写），中途崩溃时两边版本不同（Torn），由 C2 按迁移日志恢复。
//   - accounts.json：{"version":1,"assign_version":42,"accounts":{"a@example.com":{AccountRecord}}}
//   - ports.json：{"version":1,"assign_version":42,"segment":{"start":10000,"end":10499},"ports":{"10023":{PortRecord}}}
const (
	// OwnerLocal 为归属主控本机
	OwnerLocal = "local"
	// 账户状态：active 在归属机器上运行；moving 迁移中；attach-unknown 迁入结果未知（只有目标明确回答没有之后才能改投）；
	// parked 停放在镜像里、任何机器都不跑；staged 在暂存里等分配
	AccountActive        = "active"
	AccountMoving        = "moving"
	AccountAttachUnknown = "attach-unknown"
	AccountParked        = "parked"
	AccountStaged        = "staged"
	// 端口角色：assigned 已分配；spare 为备用（留给坏 IP 自动换与新号登录）
	PortAssigned = "assigned"
	PortSpare    = "spare"
)

const (
	tablesVersion      = 1
	accountsTableName  = "accounts.json"
	portsTableName     = "ports.json"
	maxPort            = 65535
	maxOwnerNameLength = 128
)

// AccountRecord 为一个账户的归属：Group 为端口组（"p10023"）或空（以单个账户为单位），Direct 为没有代理、直连出口（默认不迁）
type AccountRecord struct {
	Owner   string    `json:"owner"`
	Epoch   uint64    `json:"epoch"`
	State   string    `json:"state"`
	Group   string    `json:"group,omitempty"`
	Direct  bool      `json:"direct,omitempty"`
	Updated time.Time `json:"updated"`
}

// PortRecord 为一个端口的归属：Excluded 不为零时已停用（以后不再分配给任何机器）
type PortRecord struct {
	Owner    string    `json:"owner"`
	Role     string    `json:"role"`
	Excluded time.Time `json:"excluded,omitzero"`
}

// PortSegment 为固定分配的端口段（含两端）；零值为没有端口段
type PortSegment struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// TablesChange 为一次提交的改动：Accounts、Ports 里值为 nil 的删除、其余整条替换；Segment 为 nil 时端口段不变
type TablesChange struct {
	Accounts map[string]*AccountRecord
	Ports    map[int]*PortRecord
	Segment  *PortSegment
}

// accountsTable 与 portsTable 为两个文件的内容
type accountsTable struct {
	Version       int                      `json:"version"`
	AssignVersion uint64                   `json:"assign_version"`
	Accounts      map[string]AccountRecord `json:"accounts"`
}

type portsTable struct {
	Version       int                `json:"version"`
	AssignVersion uint64             `json:"assign_version"`
	Segment       *PortSegment       `json:"segment,omitempty"`
	Ports         map[int]PortRecord `json:"ports"`
}

// Tables 为主控的权威表：内存一份，提交时先写文件、两个文件都写成功才替换内存
type Tables struct {
	mu       sync.RWMutex
	dir      string
	assign   uint64
	accounts map[string]AccountRecord
	segment  PortSegment
	ports    map[int]PortRecord
	// torn 为两个文件的分配版本不同（提交写到一半崩溃，或上一次提交只写成了 ports.json）
	torn bool
}

// OpenTables 打开 dir 下的权威表（目录不存在时建好，0700）：两个文件都不存在时为空表；文件损坏、格式版本不对或有不合规的记录时报错，
// 不当成空表覆盖。分配版本取两个文件里较大的一个，两边不同时 Torn 为真。notes 为修正了目录或文件权限的提示
func OpenTables(dir string) (*Tables, []string, error) {
	var notes []string
	if repaired, err := EnsureDir(dir); err != nil {
		return nil, nil, err
	} else if repaired {
		notes = append(notes, "集群目录权限过宽，已改为 0700 | 目录="+filepath.Base(dir))
	}
	for _, name := range []string{portsTableName, accountsTableName} {
		repaired, err := CheckFileMode(filepath.Join(dir, name))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, nil, err
		}
		if repaired {
			notes = append(notes, "集群文件权限过宽，已改为 0600 | 文件="+name)
		}
	}
	var accounts accountsTable
	accountsExist, err := ReadJSON(filepath.Join(dir, accountsTableName), &accounts)
	if err != nil {
		return nil, nil, err
	}
	var ports portsTable
	portsExist, err := ReadJSON(filepath.Join(dir, portsTableName), &ports)
	if err != nil {
		return nil, nil, err
	}
	tables := &Tables{dir: dir, accounts: make(map[string]AccountRecord), ports: make(map[int]PortRecord)}
	if accountsExist {
		if accounts.Version != tablesVersion {
			return nil, nil, fmt.Errorf("%s 的格式版本 %d 不是 %d", accountsTableName, accounts.Version, tablesVersion)
		}
		for id, record := range accounts.Accounts {
			if err := validAccountRecord(id, record); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", accountsTableName, err)
			}
		}
		if accounts.Accounts != nil {
			tables.accounts = accounts.Accounts
		}
	}
	if portsExist {
		if ports.Version != tablesVersion {
			return nil, nil, fmt.Errorf("%s 的格式版本 %d 不是 %d", portsTableName, ports.Version, tablesVersion)
		}
		if ports.Segment != nil {
			if err := validSegment(*ports.Segment); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", portsTableName, err)
			}
			tables.segment = *ports.Segment
		}
		for port, record := range ports.Ports {
			if err := validPortRecord(port, record); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", portsTableName, err)
			}
		}
		if ports.Ports != nil {
			tables.ports = ports.Ports
		}
	}
	tables.assign = max(accounts.AssignVersion, ports.AssignVersion)
	tables.torn = (accountsExist || portsExist) && accounts.AssignVersion != ports.AssignVersion
	return tables, notes, nil
}

// validOwner 校验归属名：本机（local）或节点 ID，规则同账户 ID，另限 128 字节
func validOwner(owner string) error {
	if len(owner) > maxOwnerNameLength {
		return fmt.Errorf("归属名超过 %d 字节", maxOwnerNameLength)
	}
	if err := ValidAccountID(owner); err != nil {
		return fmt.Errorf("归属名不合规: %w", err)
	}
	return nil
}

// validAccountRecord 校验一个账户的归属
func validAccountRecord(id string, record AccountRecord) error {
	if err := ValidAccountID(id); err != nil {
		return err
	}
	if err := validOwner(record.Owner); err != nil {
		return err
	}
	if record.Epoch == 0 {
		return errors.New("epoch 必须大于 0")
	}
	switch record.State {
	case AccountActive, AccountMoving, AccountAttachUnknown, AccountParked, AccountStaged:
		return nil
	}
	return fmt.Errorf("未知的账户状态 %q", record.State)
}

// validPortRecord 校验一个端口的归属
func validPortRecord(port int, record PortRecord) error {
	if port < 1 || port > maxPort {
		return fmt.Errorf("端口 %d 不在 1-%d", port, maxPort)
	}
	if err := validOwner(record.Owner); err != nil {
		return err
	}
	if record.Role != PortAssigned && record.Role != PortSpare {
		return fmt.Errorf("未知的端口角色 %q", record.Role)
	}
	return nil
}

// validSegment 校验端口段：零值（没有端口段）或 1 ≤ start ≤ end ≤ 65535
func validSegment(segment PortSegment) error {
	if segment == (PortSegment{}) {
		return nil
	}
	if segment.Start < 1 || segment.End > maxPort || segment.Start > segment.End {
		return fmt.Errorf("端口段 %d-%d 不合规", segment.Start, segment.End)
	}
	return nil
}

// AssignVersion 返回分配版本（每次提交加一）
func (t *Tables) AssignVersion() uint64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.assign
}

// Torn 返回两个文件的分配版本是否不同（提交写到一半崩溃）：C2 据此按迁移日志恢复；下一次提交成功后为假
func (t *Tables) Torn() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.torn
}

// Account 返回一个账户的归属
func (t *Tables) Account(id string) (AccountRecord, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	record, ok := t.accounts[id]
	return record, ok
}

// Accounts 返回全部账户归属的副本
func (t *Tables) Accounts() map[string]AccountRecord {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return maps.Clone(t.accounts)
}

// Ports 返回端口段与全部端口归属的副本
func (t *Tables) Ports() (PortSegment, map[int]PortRecord) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.segment, maps.Clone(t.ports)
}

// Commit 提交一次改动：分配版本加一，先写 ports.json 再写 accounts.json（各自原子写，带同一个版本），两个都写成功才替换内存并返回
// 新版本。改动不合规或 ports.json 写失败时文件与内存都不变；ports.json 写成而 accounts.json 写失败时内存不变、Torn 为真（下一次提交
// 两个文件重新写成同一版本）。账户记录的 Updated 为零时记为 now
func (t *Tables) Commit(change TablesChange, now time.Time) (uint64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	accounts := maps.Clone(t.accounts)
	for id, record := range change.Accounts {
		if record == nil {
			if err := ValidAccountID(id); err != nil {
				return 0, err
			}
			delete(accounts, id)
			continue
		}
		value := *record
		if value.Updated.IsZero() {
			value.Updated = now
		}
		value.Updated = value.Updated.UTC()
		if err := validAccountRecord(id, value); err != nil {
			return 0, err
		}
		accounts[id] = value
	}
	ports := maps.Clone(t.ports)
	for port, record := range change.Ports {
		if record == nil {
			delete(ports, port)
			continue
		}
		value := *record
		if !value.Excluded.IsZero() {
			value.Excluded = value.Excluded.UTC()
		}
		if err := validPortRecord(port, value); err != nil {
			return 0, err
		}
		ports[port] = value
	}
	segment := t.segment
	if change.Segment != nil {
		if err := validSegment(*change.Segment); err != nil {
			return 0, err
		}
		segment = *change.Segment
	}
	version := t.assign + 1
	portsData := portsTable{Version: tablesVersion, AssignVersion: version, Ports: ports}
	if segment != (PortSegment{}) {
		portsData.Segment = &segment
	}
	data, err := encodeIndented(portsData)
	if err != nil {
		return 0, err
	}
	if err := WriteFileAtomic(filepath.Join(t.dir, portsTableName), data); err != nil {
		return 0, err
	}
	data, err = encodeIndented(accountsTable{Version: tablesVersion, AssignVersion: version, Accounts: accounts})
	if err == nil {
		err = WriteFileAtomic(filepath.Join(t.dir, accountsTableName), data)
	}
	if err != nil {
		t.torn = true
		return 0, err
	}
	t.accounts, t.ports, t.segment, t.assign, t.torn = accounts, ports, segment, version, false
	return version, nil
}

// Digest 返回 owner 的分配摘要：只计 owner 名下 state=active 的账户与没有停用的端口（已分配与备用都算），见 AssignmentDigest。
// 节点按本机的账户与 owned 端口算同一个摘要，状态查询时对比，不一致时主控重发认领
func (t *Tables) Digest(owner string) string {
	t.mu.RLock()
	accounts := make(map[string]uint64)
	for id, record := range t.accounts {
		if record.Owner == owner && record.State == AccountActive {
			accounts[id] = record.Epoch
		}
	}
	var ports []int
	for port, record := range t.ports {
		if record.Owner == owner && record.Excluded.IsZero() {
			ports = append(ports, port)
		}
	}
	t.mu.RUnlock()
	return AssignmentDigest(accounts, ports)
}

// AssignmentDigest 为分配摘要："sha256:" 加 sha256(按 ID 排序的 "a <id> <epoch>\n"，再接按端口排序的 "p <port>\n") 的十六进制。
// 主控（Tables.Digest）与节点用同一个函数，结果只取决于账户、epoch 与端口的集合
func AssignmentDigest(accounts map[string]uint64, ports []int) string {
	ids := make([]string, 0, len(accounts))
	for id := range accounts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	sorted := append([]int(nil), ports...)
	sort.Ints(sorted)
	var builder strings.Builder
	for _, id := range ids {
		builder.WriteString("a " + id + " " + strconv.FormatUint(accounts[id], 10) + "\n")
	}
	for index, port := range sorted {
		if index > 0 && port == sorted[index-1] {
			continue
		}
		builder.WriteString("p " + strconv.Itoa(port) + "\n")
	}
	sum := sha256.Sum256([]byte(builder.String()))
	return "sha256:" + hex.EncodeToString(sum[:])
}
