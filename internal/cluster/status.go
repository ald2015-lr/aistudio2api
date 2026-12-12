package cluster

import (
	"regexp"
	"time"
)

// 节点的派生状态（C3，DeriveNodeState；页面的中文标签在 web 的 i18n-cluster.ts）。inert 沿用 NodeStateInert（同一个取值）
const (
	NodeStateDeleting        = "deleting"
	NodeStateProvisioning    = "provisioning"
	NodeStateProvisionFailed = "provision_failed"
	NodeStateHostKeyChanged  = "host_key_changed"
	NodeStateKeyRefused      = "key_refused"
	NodeStateRestarting      = "restarting"
	NodeStateConnecting      = "connecting"
	NodeStateLost            = "lost"
	NodeStateSuspect         = "suspect"
	NodeStateIncompatible    = "incompatible"
	NodeStateRunning         = "running"
	NodeStateWaitingClaim    = "waiting_claim"
	NodeStateReady           = "ready"
)

// 惰性的原因（NodeStatus.InertReason，C2 的五种）
const (
	InertUnclaimed       = "unclaimed"
	InertModeMismatch    = "mode_mismatch"
	InertIdentityMissing = "identity_missing"
	InertIdentityInvalid = "identity_invalid"
	InertEpochsInvalid   = "epochs_invalid"
	// InertReasonUnknown 为节点报了不认识的惰性原因时主控改用的取值（ValidateNodeStatusStrings）
	InertReasonUnknown = "未知"
)

// 派生状态的阈值（D16、D61）
const (
	// SuspectFailures 为进入疑似失联的连续失败次数（控制连接的保活或状态查询）
	SuspectFailures = 3
	// LostAfter 为没有成功的状态查询多久之后算失联
	LostAfter = 90 * time.Second
	// RecoverSuccesses 为从疑似失联或失联恢复需要的连续成功次数
	RecoverSuccesses = 2
	// RestartShift 为判定节点进程重启了的启动时刻前移量（超过它才算，见 Restarted）
	RestartShift = 2 * time.Second
)

// NodeStateInput 为算派生状态的输入：记录的状态与主控这边的运行时事实
type NodeStateInput struct {
	// Previous 为上一次的派生状态（第一次为空）
	Previous string
	// Record 为节点记录的状态（NodeRecord*）
	Record string
	// Connected 为控制连接是否连着
	Connected bool
	// HostKeyChanged 为最近一次（重新）连接被 known_hosts 拒绝（主机密钥变了）；KeyRefused 为最近一次连接在公钥认证时被拒绝
	HostKeyChanged bool
	KeyRefused     bool
	// Restarting 为正在执行重启操作（期间不算失败、不报失联）
	Restarting bool
	// KeepaliveFailures 与 StatusFailures 为控制连接保活与状态查询的连续失败次数；Successes 为状态查询的连续成功次数（任何失败——
	// 状态查询失败、保活失败、控制连接断开——都清零，恢复所需的 2 次从此重新数）
	KeepaliveFailures int
	StatusFailures    int
	Successes         int
	// LastSuccess 为最近一次成功的状态查询的时刻；还没有成功过时为开始连接的时刻（主控启动、装好或重新授权时由调用方设好）
	LastSuccess time.Time
	// Now 为此刻
	Now time.Time
	// Status 为最近一次成功查到的状态（主控启动或开始连接以来还没有成功过时为 nil）
	Status *NodeStatus
	// HoldsAccounts 为主控的归属表里有归这个节点的账户
	HoldsAccounts bool
}

// DeriveNodeState 按 §0.8 的表返回节点的派生状态（第一条成立的为准）：
//  1. 记录为删除中、装机中；装机失败且还没有成功查到过状态（Status 为 nil；连上之后才失败的步骤按下面由状态决定）；
//  2. 主机密钥变了、主控密钥被拒绝、重启中；
//  3. 连接中：还没有成功的状态查询（Status 为 nil）且连续失败少于 3 次；
//  4. 失联：LastSuccess 起已过 90 秒；
//  5. 疑似失联：保活或状态查询连续失败 3 次，或控制连接断开；
//  6. 上一次为疑似失联或失联、连续成功还不到 2 次时保持上一次的状态（迟滞）；
//  7. 按最近的状态：协议主版本不同（含写法不对、被 ValidateNodeStatusStrings 清空的）→ 协议不兼容；已认领 → 运行；惰性且等认领 → 等待认领（主控有归它的账户）或就绪；其余惰性 → 惰性
func DeriveNodeState(in NodeStateInput) string {
	switch in.Record {
	case NodeRecordDeleting:
		return NodeStateDeleting
	case NodeRecordProvisioning:
		return NodeStateProvisioning
	case NodeRecordProvisionFailed:
		if in.Status == nil {
			return NodeStateProvisionFailed
		}
	}
	switch {
	case in.HostKeyChanged:
		return NodeStateHostKeyChanged
	case in.KeyRefused:
		return NodeStateKeyRefused
	case in.Restarting:
		return NodeStateRestarting
	}
	failures := max(in.KeepaliveFailures, in.StatusFailures)
	if in.Status == nil && failures < SuspectFailures {
		return NodeStateConnecting
	}
	if !in.LastSuccess.IsZero() && in.Now.Sub(in.LastSuccess) >= LostAfter {
		return NodeStateLost
	}
	if failures >= SuspectFailures || !in.Connected || in.Status == nil {
		return NodeStateSuspect
	}
	if (in.Previous == NodeStateSuspect || in.Previous == NodeStateLost) && in.Successes < RecoverSuccesses {
		return in.Previous
	}
	status := in.Status
	switch {
	case !ProtoCompatible(status.ClusterProto):
		return NodeStateIncompatible
	case status.State == NodeStateClaimed:
		return NodeStateRunning
	case status.State == NodeStateInert && status.InertReason == InertUnclaimed:
		if in.HoldsAccounts {
			return NodeStateWaitingClaim
		}
		return NodeStateReady
	}
	return NodeStateInert
}

// BootInstant 返回节点进程的启动时刻（状态的 time 减 boot_ms）；status 为 nil 时为零值
func BootInstant(status *NodeStatus) time.Time {
	if status == nil {
		return time.Time{}
	}
	return status.Time.Add(-time.Duration(status.BootMS) * time.Millisecond)
}

// Restarted 判断节点进程重启了：启动时刻比上一次前移超过 2 秒（时钟与网络的抖动在这之内）；任何一个为零值时为假
func Restarted(previous, current time.Time) bool {
	if previous.IsZero() || current.IsZero() {
		return false
	}
	return current.Sub(previous) > RestartShift
}

// 节点状态里会进日志、告警或页面的字符串的写法（D53）
var (
	statusProtoPattern    = regexp.MustCompile(`^[0-9]{1,3}\.[0-9]{1,3}$`)
	statusRevisionPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	statusSHA256Pattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidateNodeStatusStrings 校验节点状态里会进日志、告警或页面的字符串（D53）并就地改掉不合规的：cluster_proto 不是“1 到 3 位数字.
// 1 到 3 位数字”时清空（之后按协议不兼容）；version.revision 不是 7 到 64 位小写十六进制时清空；version.sha256 不是 64 位小写十六进制时
// 清空（都允许本来就为空）；state 不是 inert 或 claimed 时清空（之后按惰性）；inert_reason 不是 C2 的五种之一时改为“未知”。
// 返回不合规的字段名（JSON 写法，按上面的顺序；都合规时为 nil），调用方据此报 node_bad_status
func ValidateNodeStatusStrings(status *NodeStatus) []string {
	if status == nil {
		return nil
	}
	var invalid []string
	if !statusProtoPattern.MatchString(status.ClusterProto) {
		status.ClusterProto = ""
		invalid = append(invalid, "cluster_proto")
	}
	if status.Version.Revision != "" && !statusRevisionPattern.MatchString(status.Version.Revision) {
		status.Version.Revision = ""
		invalid = append(invalid, "version.revision")
	}
	if status.Version.SHA256 != "" && !statusSHA256Pattern.MatchString(status.Version.SHA256) {
		status.Version.SHA256 = ""
		invalid = append(invalid, "version.sha256")
	}
	if status.State != NodeStateInert && status.State != NodeStateClaimed {
		status.State = ""
		invalid = append(invalid, "state")
	}
	switch status.InertReason {
	case "", InertUnclaimed, InertModeMismatch, InertIdentityMissing, InertIdentityInvalid, InertEpochsInvalid:
	default:
		status.InertReason = InertReasonUnknown
		invalid = append(invalid, "inert_reason")
	}
	return invalid
}
