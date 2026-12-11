package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// 主控与节点之间的内部接口（/internal/cluster/v1/，C2 起）的请求与回答，两边共用：status（节点状态）与 claim（认领与重新认领）。
// 编码时每个列表都写成 []、不写 null（见各类型的 MarshalJSON）；次版本只增加对端可以忽略的字段（见 ProtoMajor、ProtoMinor）

// 认领请求的上限
const (
	// maxClaimAccounts 为一次认领最多的账户数
	maxClaimAccounts = 100000
	// minBrowserNice 与 maxBrowserNice 为浏览器进程 nice 值的范围（C3 起应用）
	minBrowserNice = -20
	maxBrowserNice = 19
)

// 节点状态（NodeStatus.State 与 ClaimResult.State）
const (
	NodeStateInert   = "inert"
	NodeStateClaimed = "claimed"
)

// StatusRequest 为 status 请求的可选正文：GET 没有正文；POST 可以带正文，写了的字段由节点校验
type StatusRequest struct {
	ControllerID string `json:"controller_id,omitempty"`
	ClusterProto string `json:"cluster_proto,omitempty"`
}

// ClaimAccount 为认领里分配给节点的一个账户与它的 epoch
type ClaimAccount struct {
	ID    string `json:"id"`
	Epoch uint64 `json:"epoch"`
}

// Claim 为认领请求：主控把账户（带 epoch）与固定分配的端口（已分配与备用）分配给节点；AssignVersion 为主控归属表的分配版本
type Claim struct {
	ControllerID  string         `json:"controller_id"`
	ClusterProto  string         `json:"cluster_proto"`
	AssignVersion uint64         `json:"assign_version"`
	Accounts      []ClaimAccount `json:"accounts"`
	OwnedPorts    []int          `json:"owned_ports"`
	SparePorts    []int          `json:"spare_ports"`
	// BrowserNice 为浏览器进程的 nice 值（C3 起应用；C2 只校验 -20 到 19、不使用）
	BrowserNice *int `json:"browser_nice,omitempty"`
	// SettingsDigest 为主控下发设置的摘要（C3 起使用；C2 忽略）
	SettingsDigest string `json:"settings_digest,omitempty"`
}

// Validate 校验认领：assign_version 至少为 1；账户不超过 100000 个，ID 合规、epoch 至少为 1、不重复；已分配与备用端口都在 1 到 65535、
// 各自不重复；browser_nice 在 -20 到 19。错误文案只回显账户 ID 与端口，不回显其他取值（主控 ID、协议版本与摘要由调用方另行比对）
func (claim Claim) Validate() error {
	if claim.AssignVersion < 1 {
		return errors.New("认领的 assign_version 必须大于 0")
	}
	if len(claim.Accounts) > maxClaimAccounts {
		return fmt.Errorf("认领的账户超过 %d 个", maxClaimAccounts)
	}
	seen := make(map[string]struct{}, len(claim.Accounts))
	for index, account := range claim.Accounts {
		if err := ValidAccountID(account.ID); err != nil {
			return fmt.Errorf("认领的第 %d 个账户：%w", index+1, err)
		}
		if account.Epoch < 1 {
			return fmt.Errorf("认领的账户 %s 的 epoch 必须大于 0", account.ID)
		}
		if _, duplicate := seen[account.ID]; duplicate {
			return fmt.Errorf("认领的账户 %s 重复", account.ID)
		}
		seen[account.ID] = struct{}{}
	}
	if err := validClaimPorts("owned_ports", claim.OwnedPorts); err != nil {
		return err
	}
	if err := validClaimPorts("spare_ports", claim.SparePorts); err != nil {
		return err
	}
	if claim.BrowserNice != nil && (*claim.BrowserNice < minBrowserNice || *claim.BrowserNice > maxBrowserNice) {
		return fmt.Errorf("认领的 browser_nice 必须在 %d 到 %d", minBrowserNice, maxBrowserNice)
	}
	return nil
}

// validClaimPorts 校验一组端口：都在 1 到 65535、不重复
func validClaimPorts(field string, ports []int) error {
	seen := make(map[int]struct{}, len(ports))
	for _, port := range ports {
		if port < 1 || port > maxPort {
			return fmt.Errorf("认领的 %s 有不在 1 到 %d 的端口 %d", field, maxPort, port)
		}
		if _, duplicate := seen[port]; duplicate {
			return fmt.Errorf("认领的 %s 端口 %d 重复", field, port)
		}
		seen[port] = struct{}{}
	}
	return nil
}

// Assigned 返回分配的账户 → epoch（先 Validate：重复的账户以后面的为准）
func (claim Claim) Assigned() map[string]uint64 {
	assigned := make(map[string]uint64, len(claim.Accounts))
	for _, account := range claim.Accounts {
		assigned[account.ID] = account.Epoch
	}
	return assigned
}

// Ports 返回已分配与备用端口的并集（升序、不重复，没有端口时为空切片而不是 nil）
func (claim Claim) Ports() []int {
	ports := make([]int, 0, len(claim.OwnedPorts)+len(claim.SparePorts))
	ports = append(ports, claim.OwnedPorts...)
	ports = append(ports, claim.SparePorts...)
	slices.Sort(ports)
	return slices.Compact(ports)
}

// normalize 把没有内容的列表改成空切片：编码为 []
func (claim *Claim) normalize() {
	claim.Accounts = emptyIfNil(claim.Accounts)
	claim.OwnedPorts = emptyIfNil(claim.OwnedPorts)
	claim.SparePorts = emptyIfNil(claim.SparePorts)
}

// MarshalJSON 编码认领：列表写成 [] 而不是 null
func (claim Claim) MarshalJSON() ([]byte, error) {
	claim.normalize()
	type plain Claim
	return json.Marshal(plain(claim))
}

// EpochRef 为一个账户与它在节点 epoch 表里的 epoch
type EpochRef struct {
	ID         string `json:"id"`
	LocalEpoch uint64 `json:"local_epoch"`
}

// StagedRef 为一个在暂存里等分配的账户与它进入暂存的时刻
type StagedRef struct {
	ID string    `json:"id"`
	At time.Time `json:"at"`
}

// ClaimResult 为认领的回答：节点按认领对照本机账户的结果（见 app 的认领与 reconcileAssignment）
type ClaimResult struct {
	NodeID string `json:"node_id"`
	// State 为认领之后的状态（claimed）
	State         string `json:"state"`
	AssignVersion uint64 `json:"assign_version"`
	// AssignDigest 为节点按认领算出的分配摘要（见 AssignmentDigest）
	AssignDigest string `json:"assign_digest"`
	// Kept 为分配给本机、epoch 也对上、保留的账户
	Kept []string `json:"kept"`
	// Staled 为不归本机或本机的 epoch 更小、已移进 stale 的账户（带本机的 epoch）
	Staled []EpochRef `json:"staled"`
	// Ahead 为本机的 epoch 比认领的大、保留的账户（带本机的 epoch）
	Ahead []EpochRef `json:"ahead"`
	// Missing 为分配给本机、账户目录里没有（含刚移进 stale）的账户：主控用镜像补推
	Missing []string `json:"missing"`
	// Recovered 与 Discarded 为上次没做完的迁入：已提交、改名到位的与没提交、丢弃的
	Recovered []string `json:"recovered"`
	Discarded []string `json:"discarded"`
	// Unowned 为运行中重新认领时不再分配给本机、仍在运行、留待主控迁出的账户（只有运行中重新认领才有）
	Unowned []EpochRef `json:"unowned"`
	// Staged 为暂存里等分配的账户
	Staged []StagedRef `json:"staged"`
}

// normalize 把没有内容的列表改成空切片：编码为 []
func (result *ClaimResult) normalize() {
	result.Kept = emptyIfNil(result.Kept)
	result.Staled = emptyIfNil(result.Staled)
	result.Ahead = emptyIfNil(result.Ahead)
	result.Missing = emptyIfNil(result.Missing)
	result.Recovered = emptyIfNil(result.Recovered)
	result.Discarded = emptyIfNil(result.Discarded)
	result.Unowned = emptyIfNil(result.Unowned)
	result.Staged = emptyIfNil(result.Staged)
}

// MarshalJSON 编码认领的回答：列表写成 [] 而不是 null
func (result ClaimResult) MarshalJSON() ([]byte, error) {
	result.normalize()
	type plain ClaimResult
	return json.Marshal(plain(result))
}

// NodeVersion 为节点程序的版本：可执行文件的 sha256、构建时的提交与是否有未提交的改动
type NodeVersion struct {
	SHA256   string `json:"sha256"`
	Revision string `json:"revision"`
	Modified bool   `json:"modified"`
}

// NodePorts 为节点的固定分配端口：Owned 为归本机的、Releasing 为正在交出的；Counts 为各端口上的账户数（键为十进制端口号）
type NodePorts struct {
	Owned     []int          `json:"owned"`
	Releasing []int          `json:"releasing"`
	Counts    map[string]int `json:"counts"`
}

// NodeStatus 为 status 的回答
type NodeStatus struct {
	NodeID       string      `json:"node_id"`
	ClusterProto string      `json:"cluster_proto"`
	Version      NodeVersion `json:"version"`
	// State 为 inert（惰性，还没有认领或保持惰性）或 claimed（已认领）
	State string `json:"state"`
	// InertReason 为惰性的原因（unclaimed、mode_mismatch、identity_missing、identity_invalid、epochs_invalid）；已认领时不写
	InertReason string `json:"inert_reason,omitempty"`
	// Service 为生成服务的状态（与管理接口的状态相同）
	Service       string      `json:"service"`
	AssignVersion uint64      `json:"assign_version"`
	AssignDigest  string      `json:"assign_digest"`
	Ports         NodePorts   `json:"ports"`
	Staged        []StagedRef `json:"staged"`
	Time          time.Time   `json:"time"`
	// BootMS 为进程启动以来的毫秒数
	BootMS int64 `json:"boot_ms"`
	// host（C3）、accounts/workers/models（C4）、excluded_new/auto_moves（C3，需要确认收到的机制）以后追加
}

// normalize 把没有内容的列表与端口计数改成空值：编码为 [] 与 {}
func (status *NodeStatus) normalize() {
	status.Ports.Owned = emptyIfNil(status.Ports.Owned)
	status.Ports.Releasing = emptyIfNil(status.Ports.Releasing)
	if status.Ports.Counts == nil {
		status.Ports.Counts = map[string]int{}
	}
	status.Staged = emptyIfNil(status.Staged)
}

// MarshalJSON 编码节点状态：列表写成 []、端口计数写成 {}，不写 null
func (status NodeStatus) MarshalJSON() ([]byte, error) {
	status.normalize()
	type plain NodeStatus
	return json.Marshal(plain(status))
}

// emptyIfNil 把 nil 切片换成空切片（JSON 编码为 [] 而不是 null）
func emptyIfNil[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}
