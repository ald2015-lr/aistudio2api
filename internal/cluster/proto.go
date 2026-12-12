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
	// minBrowserNice 与 maxBrowserNice 为认领里 browser_nice 的校验范围（C2 起只校验、不使用；C3 的 node-settings 与
	// CLUSTER_BROWSER_NICE 只收 0 到 19，见 NodeSettings）
	minBrowserNice = -20
	maxBrowserNice = 19
	// MinNodeBrowserNice 与 MaxNodeBrowserNice 为 node-settings 的 browser_nice 的范围（C3）：只把浏览器的优先级调低，不调高
	MinNodeBrowserNice = 0
	MaxNodeBrowserNice = 19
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
	// AckSeq 为主控已经记下的端口变化的最大序号（NodePorts.ReportSeq）：节点删掉序号不大于它的条目（C3）；0 为不确认（不写）。序号只在
	// 节点的内存里、重启后从 1 重新数：比节点记过的最大序号还大的确认节点不删，主控检测到节点重启（启动时刻前移）后丢掉记下的序号
	AckSeq uint64 `json:"ack_seq,omitempty"`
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

// NodePorts 为节点的固定分配端口：Owned 为归本机的、Releasing 为正在交出的；Counts 为各端口上的账户数（键为十进制端口号）。
// C3 追加还没有确认收到的端口变化：ExcludedNew 为新停用的端口、AutoMoves 为自动换端口的搬动（各自带序号），ReportSeq 为其中最大的
// 序号；主控记下之后在下一次 status 请求里用 ack_seq 确认，节点再删掉。三项没有内容时都不写（与 C2 的编码相同）
type NodePorts struct {
	Owned       []int          `json:"owned"`
	Releasing   []int          `json:"releasing"`
	Counts      map[string]int `json:"counts"`
	ReportSeq   uint64         `json:"report_seq,omitempty"`
	ExcludedNew []PortExcluded `json:"excluded_new,omitempty"`
	AutoMoves   []PortAutoMove `json:"auto_moves,omitempty"`
}

// PortExcluded 为节点上新停用的一个端口（C3）：Auto 为由自动换端口停用
type PortExcluded struct {
	Seq  uint64    `json:"seq"`
	Port int       `json:"port"`
	At   time.Time `json:"at"`
	Auto bool      `json:"auto,omitempty"`
}

// PortAutoMove 为节点上自动换端口时一个账户的搬动（C3）：From 为原端口，To 为新端口
type PortAutoMove struct {
	Seq     uint64    `json:"seq"`
	Account string    `json:"account"`
	From    int       `json:"from"`
	To      int       `json:"to"`
	At      time.Time `json:"at"`
}

// HostStats 为节点所在机器的指标（C3，读 /proc，见 ReadHostStats）
type HostStats struct {
	// CPUs 为可用的 CPU 数（runtime.NumCPU）
	CPUs int `json:"cpus"`
	// Load1 为 1 分钟平均负载
	Load1 float64 `json:"load1"`
	// CPUBusy 为两次采样之间 CPU 忙的比例（0–1）；第一次采样、或两次采样之间 CPU 时间没有变化时没有
	CPUBusy *float64 `json:"cpu_busy,omitempty"`
	// MemTotalMB 与 MemAvailMB 为内存总量与可用量（MiB，/proc/meminfo 的 MemTotal 与 MemAvailable）
	MemTotalMB int64 `json:"mem_total_mb"`
	MemAvailMB int64 `json:"mem_avail_mb"`
	// DiskFreeMB 为程序目录所在文件系统的可用空间（MiB，非 root 用户可用的部分）
	DiskFreeMB int64 `json:"disk_free_mb"`
	// CamoufoxProcs 为 argv[0] 在 <程序目录>/runtime/camoufox/ 下的进程数
	CamoufoxProcs int `json:"camoufox_procs"`
}

// AccountCounts 为节点号池里的账户数（C3，号池成员数，不是权益档位）：Total 与 Ready 为全部与可用的，Pro 与 Ultra 为 Pro 池与 Ultra 池
type AccountCounts struct {
	Total int `json:"total"`
	Ready int `json:"ready"`
	Pro   int `json:"pro"`
	Ultra int `json:"ultra"`
}

// WorkerCounts 为节点的 Worker 数（C3）：Warm 为常驻的、Busy 为占用中的，Limit 为各分区峰值之和（按节点的配置）
type WorkerCounts struct {
	Warm  int `json:"warm"`
	Busy  int `json:"busy"`
	Limit int `json:"limit"`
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
	// Host 为机器指标（C3）；读不出来时没有。主控收到没有 host 的状态时按节点程序太旧处理
	Host *HostStats `json:"host,omitempty"`
	// Accounts、Workers 与 Inflight 为号池的账户数、Worker 数与进行中的请求数（C3）；读不出来时没有
	Accounts *AccountCounts `json:"accounts,omitempty"`
	Workers  *WorkerCounts  `json:"workers,omitempty"`
	Inflight *int           `json:"inflight,omitempty"`
	// BrowserNice 为已应用的浏览器 nice（C3；还没收到 node-settings 时没有）
	BrowserNice *int `json:"browser_nice,omitempty"`
	// ListenLoopback 为管理监听是否在回环地址（C3）
	ListenLoopback *bool `json:"listen_loopback,omitempty"`
	// models（C4）以后追加；C3 的字段都在没有值时省略，与 C2 的编码相同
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

// NodeSettings 为节点内部接口 node-settings 的请求（C3）：主控下发、节点只记在内存里并在状态里回显（BrowserNice）。没写的项不改
type NodeSettings struct {
	// BrowserNice 为节点上 Camoufox 的 nice（0 到 19；只调高，见 CLUSTER_BROWSER_NICE）
	BrowserNice *int `json:"browser_nice,omitempty"`
}

// Validate 校验 node-settings：至少写一项；browser_nice 为 0 到 19 的整数。错误文案不回显取值
func (settings NodeSettings) Validate() error {
	if settings.BrowserNice == nil {
		return errors.New("node-settings 没有要改的设置（至少要写 browser_nice）")
	}
	if *settings.BrowserNice < MinNodeBrowserNice || *settings.BrowserNice > MaxNodeBrowserNice {
		return fmt.Errorf("browser_nice 必须是 %d 到 %d 的整数", MinNodeBrowserNice, MaxNodeBrowserNice)
	}
	return nil
}

// NodeSettingsResult 为 node-settings 的回答（C3）：Applied 为已记下，BrowserNice 为此刻生效的值
type NodeSettingsResult struct {
	Applied     bool `json:"applied"`
	BrowserNice *int `json:"browser_nice,omitempty"`
}

// emptyIfNil 把 nil 切片换成空切片（JSON 编码为 [] 而不是 null）
func emptyIfNil[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}
