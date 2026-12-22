package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// 主控登记的节点（C3）：state.json 的 nodes 表里每个节点一条 NodeRecord（不含任何秘密；秘密在 secrets/nodes/<id>.json，见 NodeSecrets）。
// 节点 ID 为 n- 加 8 位小写十六进制（ValidNodeID 仍接受 C2 的 4 到 32 位）；名称在日志里出现，只用汉字、字母、数字与 ._-

// 节点记录的状态（NodeRecord.State）：装机中、装机失败、装好了、删除中。运行时的派生状态见 DeriveNodeState
const (
	NodeRecordProvisioning    = "provisioning"
	NodeRecordProvisionFailed = "provision_failed"
	NodeRecordReady           = "ready"
	NodeRecordDeleting        = "deleting"
)

// 节点输入的上限
const (
	// newNodeIDBytes 为新节点 ID 的随机字节数（8 位十六进制）
	newNodeIDBytes = 4
	// maxNodeNameRunes 为节点名称的字符上限
	maxNodeNameRunes = 32
	// maxHostBytes 与 maxHostLabelBytes 为主机名与每一段的字节上限
	maxHostBytes      = 253
	maxHostLabelBytes = 63
	// maxInstallDirBytes 为安装目录的字节上限
	maxInstallDirBytes = 200
	// MaxCapacityOverride 为单台节点容量覆盖值的上限（0 为按公式）
	MaxCapacityOverride = 512
)

var (
	// nodeNamePattern 为节点名称：汉字、字母、数字与 ._-，1 到 32 个字符
	nodeNamePattern = regexp.MustCompile(`^[\p{Han}A-Za-z0-9._-]+$`)
	// hostLabelPattern 为主机名的一段：字母、数字与 -，不以 - 开头或结尾
	hostLabelPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$`)
	// loginUserPattern 为装机登录用的用户名（Linux 的常见写法）
	loginUserPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	// installDirPattern 为允许的安装目录（D50）：/opt、/srv、/data 或 /www/wwwroot 下面，每一段只用字母、数字与 ._-
	installDirPattern = regexp.MustCompile(`^/(?:opt|srv|data|www/wwwroot)(?:/[A-Za-z0-9._-]+)+$`)
	// fingerprintPattern 为主机密钥指纹（ssh-keygen -l 的写法，不带 = 填充）
	fingerprintPattern = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)
)

// NodeRecord 为主控登记的一个节点（state.json 的 nodes 表里的一条；不含任何秘密）
type NodeRecord struct {
	// Name 为节点名称（ValidateNodeName；不重复，默认 n1、n2…）
	Name string `json:"name"`
	// Host 与 SSHPort 为节点的 SSH 地址
	Host    string `json:"host"`
	SSHPort int    `json:"ssh_port"`
	// LoginUser 为装机时用密码登录的用户（root 或能用 sudo 的用户）
	LoginUser string `json:"login_user"`
	// InstallDir 为节点上的安装目录（ValidateInstallDir）
	InstallDir string `json:"install_dir"`
	// NodePort 为节点管理监听的本机端口（预检之后选定；0 为还没有选）
	NodePort int `json:"node_port"`
	// KeyType 与 Fingerprint 为钉住的主机密钥的类型与 SHA256 指纹；之后的连接只用这种类型的算法
	KeyType     string `json:"key_type"`
	Fingerprint string `json:"fingerprint"`
	// FingerprintVerified 为添加或重新确认时填写的预期指纹与获取到的一致（没有核对时为假）
	FingerprintVerified bool `json:"fingerprint_verified"`
	// State 为记录的状态（NodeRecord* 常量）
	State string `json:"state"`
	// AddedAt 为添加的时刻
	AddedAt time.Time `json:"added_at"`
	// CapacityOverride 为容量覆盖值（0 为按公式，至多 MaxCapacityOverride）
	CapacityOverride int `json:"capacity_override"`
	// AutoAssign 为“装完自动分配”（C3 只记下，不起作用）
	AutoAssign bool `json:"auto_assign"`
	// DisableRootPasswordLogin 与 UFWControllerOnly 为装机的两个可选项（重试 root 步骤时照样执行）
	DisableRootPasswordLogin bool `json:"disable_root_password_login"`
	UFWControllerOnly        bool `json:"ufw_controller_only"`
	// RestrictFrom 为主控密钥带 from="<ControllerIP>"（默认；勾了“主控的公网 IP 会变”时为假）
	RestrictFrom bool `json:"restrict_from"`
	// ControllerIP 为装机登录时节点看到的主控地址（不是秘密，也不写进日志）
	ControllerIP string `json:"controller_ip,omitempty"`
	// Arch、OS、GLIBC、CPUs、MemTotalMB 为预检读到的节点信息
	Arch       string `json:"arch,omitempty"`
	OS         string `json:"os,omitempty"`
	GLIBC      string `json:"glibc,omitempty"`
	CPUs       int    `json:"cpus,omitempty"`
	MemTotalMB int64  `json:"mem_total_mb,omitempty"`
	// AuthorizedKeys 为节点用户的 authorized_keys 相对安装目录的路径（预检读到）
	AuthorizedKeys string `json:"authorized_keys,omitempty"`
	// InstallDirState 为最近一次预检读到的安装目录状态（absent、empty、ours；还没有预检时为空）：删除时据此判断安装目录里可能有没有
	// 不是本主控下发的程序带来的数据（ours 可能是重新添加的旧安装）
	InstallDirState string `json:"install_dir_state,omitempty"`
	// RootSetupDone 为 root 装机脚本已经整个跑完；KeyInstalled 为主控密钥已经装进节点（脚本里装密钥那一步之后即为真，删除时据此回收）
	RootSetupDone bool `json:"root_setup_done"`
	KeyInstalled  bool `json:"key_installed"`
	// BinarySHA256 为装机时下发的程序的 sha256（与节点状态里的版本比对）
	BinarySHA256 string `json:"binary_sha256,omitempty"`
}

// Validate 校验节点记录：名称、地址、登录用户、安装目录、端口、指纹、状态与容量覆盖值。错误写出字段名，不回显取值
func (record NodeRecord) Validate() error {
	if err := ValidateNodeName(record.Name); err != nil {
		return err
	}
	if err := ValidateNodeHost(record.Host); err != nil {
		return err
	}
	if err := ValidateSSHPort(record.SSHPort); err != nil {
		return err
	}
	if err := ValidateLoginUser(record.LoginUser); err != nil {
		return err
	}
	if err := ValidateInstallDir(record.InstallDir); err != nil {
		return err
	}
	if record.NodePort < 0 || record.NodePort > maxPort {
		return fmt.Errorf("节点管理端口必须是 1 到 %d（还没有选定时为 0）", maxPort)
	}
	if normalized, err := NormalizeFingerprint(record.Fingerprint); err != nil || normalized != record.Fingerprint {
		return errors.New("节点记录的主机密钥指纹不对：应为 SHA256: 加 43 个 base64 字符")
	}
	switch record.State {
	case NodeRecordProvisioning, NodeRecordProvisionFailed, NodeRecordReady, NodeRecordDeleting:
	default:
		return errors.New("节点记录的状态不对")
	}
	if record.CapacityOverride < 0 || record.CapacityOverride > MaxCapacityOverride {
		return fmt.Errorf("容量覆盖值必须是 0 到 %d 的整数", MaxCapacityOverride)
	}
	return nil
}

// NodeRecords 返回 state.json 里的节点记录（节点 ID → 记录）。读不出来（节点 ID 不对、JSON 解析失败或校验失败）的记录不返回，
// 错误里列出这些节点 ID（升序）；其余照常返回。没有节点时为空表
func (state ControllerState) NodeRecords() (map[string]NodeRecord, error) {
	records := make(map[string]NodeRecord, len(state.Nodes))
	var bad []string
	for id, raw := range state.Nodes {
		var record NodeRecord
		if ValidNodeID(id) != nil || json.Unmarshal(raw, &record) != nil || record.Validate() != nil {
			bad = append(bad, id)
			continue
		}
		records[id] = record
	}
	if len(bad) > 0 {
		slices.Sort(bad)
		for index, id := range bad {
			if ValidNodeID(id) != nil {
				bad[index] = "（节点 ID 不对）"
			}
		}
		return records, fmt.Errorf("state.json 里有读不出来的节点记录：%s", strings.Join(bad, "、"))
	}
	return records, nil
}

// SetNodeRecord 校验之后把节点记录写进 Nodes（只改内存，写文件用 WriteControllerState）
func (state *ControllerState) SetNodeRecord(id string, record NodeRecord) error {
	if err := ValidNodeID(id); err != nil {
		return err
	}
	if err := record.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("编码节点记录: %w", err)
	}
	if state.Nodes == nil {
		state.Nodes = map[string]json.RawMessage{}
	}
	state.Nodes[id] = data
	return nil
}

// DeleteNodeRecord 从 Nodes 删掉节点记录（只改内存）；没有这个节点时什么也不做
func (state *ControllerState) DeleteNodeRecord(id string) {
	delete(state.Nodes, id)
}

// NewNodeID 返回新的节点 ID：n- 加 8 位小写十六进制（随机）
func NewNodeID() (string, error) {
	id, err := randomHex(newNodeIDBytes)
	if err != nil {
		return "", fmt.Errorf("生成节点 ID: %w", err)
	}
	return "n-" + id, nil
}

// ValidateNodeHost 校验节点地址：IP 地址（不带方括号与区域），或由字母、数字与 - 组成的主机名（每段 1 到 63 个字符、不以 - 开头或结尾，
// 共不超过 253 字节）。错误不回显取值
func ValidateNodeHost(host string) error {
	const message = "主机地址只能是 IP 地址或域名（字母、数字与 -，每段 1 到 63 个字符，共不超过 253 字节）"
	if host == "" {
		return errors.New("没有填写主机地址")
	}
	if net.ParseIP(host) != nil {
		return nil
	}
	if len(host) > maxHostBytes {
		return errors.New(message)
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) > maxHostLabelBytes || !hostLabelPattern.MatchString(label) {
			return errors.New(message)
		}
	}
	return nil
}

// ValidateSSHPort 校验 SSH 端口：1 到 65535
func ValidateSSHPort(port int) error {
	if port < 1 || port > maxPort {
		return fmt.Errorf("SSH 端口必须是 1 到 %d", maxPort)
	}
	return nil
}

// ValidateLoginUser 校验装机登录用的用户名：小写字母或 _ 开头，之后为小写字母、数字、_ 与 -，至多 32 个字符。错误不回显取值
func ValidateLoginUser(user string) error {
	if !loginUserPattern.MatchString(user) {
		return errors.New("登录用户名只能用小写字母、数字、_ 与 -（小写字母或 _ 开头，至多 32 个字符）")
	}
	return nil
}

// ValidateInstallDir 校验节点上的安装目录（D50 的允许列表）：/opt、/srv、/data 或 /www/wwwroot 下面的目录（不能是这几个目录本身），
// 每一段只用字母、数字与 ._-，不能是 . 或 ..、不能为空段，共不超过 200 字节。错误不回显取值
func ValidateInstallDir(dir string) error {
	const message = "安装目录只能是 /opt、/srv、/data 或 /www/wwwroot 下面的目录，只能用字母、数字与 ._/-，不能含 . 或 .. 段，" +
		"不超过 200 字节"
	if len(dir) > maxInstallDirBytes || !installDirPattern.MatchString(dir) {
		return errors.New(message)
	}
	for component := range strings.SplitSeq(dir, "/") {
		if component == "." || component == ".." {
			return errors.New(message)
		}
	}
	return nil
}

// ValidateNodeName 校验节点名称：汉字、字母、数字与 ._-，1 到 32 个字符（名称写进日志行，不能有 |、引号与空白）。错误不回显取值
func ValidateNodeName(name string) error {
	if name == "" || utf8.RuneCountInString(name) > maxNodeNameRunes || !nodeNamePattern.MatchString(name) {
		return fmt.Errorf("节点名称只能用汉字、字母、数字与 ._-，1 到 %d 个字符", maxNodeNameRunes)
	}
	return nil
}

// NormalizeFingerprint 把主机密钥指纹写成规范的 SHA256:<43 个 base64 字符>：去掉首尾空白，可以不写 SHA256: 前缀，去掉末尾的 = 填充。
// 写法不对时报错，不回显取值
func NormalizeFingerprint(text string) (string, error) {
	fingerprint := strings.TrimSpace(text)
	if !strings.HasPrefix(fingerprint, "SHA256:") {
		fingerprint = "SHA256:" + fingerprint
	}
	fingerprint = strings.TrimRight(fingerprint, "=")
	if !fingerprintPattern.MatchString(fingerprint) {
		return "", errors.New("指纹应为 SHA256: 加 43 个 base64 字符（ssh-keygen -lf 显示的写法）")
	}
	return fingerprint, nil
}

// NodeSecrets 为一个节点的秘密（secrets/nodes/<id>.json，0600，目录 0700）：调用节点内部接口的节点令牌、节点的 API Key 与管理令牌。
// 用 NewNodeSecrets 生成，用 NodeToken、APIKey 与 AdminToken 取值；文件内容只经 EncodeFile 写出，读入用 json.Unmarshal（或
// ReadJSON）到 *NodeSecrets。fmt（任何动词）、JSON 编码与 slog 一律显示 [redacted]；取值与 SecretBytes 一样放在两层指针后面，
// 放进结构体的未导出字段（含切片、map 的元素）时 fmt 与 slog 的文本格式调用不到方法，也只印出地址（见 SecretBytes.cell）。
// 取值不可变，按值复制的共用同一份；零值的三项都为空
type NodeSecrets struct {
	cell **nodeSecretValues
}

// nodeSecretValues 为 NodeSecrets 的取值
type nodeSecretValues struct {
	nodeToken, apiKey, adminToken string
}

// nodeSecretsVersion 为 secrets/nodes/<id>.json 的格式版本
const nodeSecretsVersion = 1

// nodeSecretsFile 为 secrets/nodes/<id>.json 的格式（只在 EncodeFile 与 UnmarshalJSON 里临时使用）
type nodeSecretsFile struct {
	Version    int    `json:"version"`
	NodeToken  string `json:"node_token"`
	APIKey     string `json:"api_key"`
	AdminToken string `json:"admin_token"`
}

// NewNodeSecrets 返回装着这三项的 NodeSecrets（管理令牌在装机后面的步骤才读到时先传空串，读到后再生成一个）
func NewNodeSecrets(nodeToken, apiKey, adminToken string) NodeSecrets {
	values := &nodeSecretValues{nodeToken: nodeToken, apiKey: apiKey, adminToken: adminToken}
	return NodeSecrets{cell: &values}
}

// values 返回取值（零值时三项为空）
func (s NodeSecrets) values() nodeSecretValues {
	if s.cell == nil || *s.cell == nil {
		return nodeSecretValues{}
	}
	return **s.cell
}

// NodeToken 返回节点令牌（主控调用节点内部接口的凭据）
func (s NodeSecrets) NodeToken() string { return s.values().nodeToken }

// APIKey 返回节点的 API Key
func (s NodeSecrets) APIKey() string { return s.values().apiKey }

// AdminToken 返回节点的管理令牌
func (s NodeSecrets) AdminToken() string { return s.values().adminToken }

// EncodeFile 返回 secrets/nodes/<id>.json 的内容：{"version":1,"node_token","api_key","admin_token"}，缩进两格、末尾换行（与集群
// 目录里的其他文件相同）。这是秘密写成 JSON 的唯一出口：json.Marshal 只得到 "[redacted]"
func (s NodeSecrets) EncodeFile() ([]byte, error) {
	values := s.values()
	return encodeIndented(nodeSecretsFile{Version: nodeSecretsVersion, NodeToken: values.nodeToken, APIKey: values.apiKey,
		AdminToken: values.adminToken})
}

// UnmarshalJSON 读 EncodeFile 写出的内容：只接受 version 为 1 的对象。错误只说哪里不对，不回显取值
func (s *NodeSecrets) UnmarshalJSON(data []byte) error {
	var file nodeSecretsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return errors.New("节点秘密的格式不对")
	}
	if file.Version != nodeSecretsVersion {
		return fmt.Errorf("节点秘密的 version 不对（应为 %d）", nodeSecretsVersion)
	}
	*s = NewNodeSecrets(file.NodeToken, file.APIKey, file.AdminToken)
	return nil
}

// String、GoString、Format、LogValue 与 MarshalJSON 一律输出 [redacted]：误打日志、误编码进回答也带不出秘密
func (NodeSecrets) String() string                 { return redactedText }
func (NodeSecrets) GoString() string               { return redactedText }
func (NodeSecrets) Format(state fmt.State, _ rune) { writeRedacted(state) }
func (NodeSecrets) LogValue() slog.Value           { return slog.StringValue(redactedText) }
func (NodeSecrets) MarshalJSON() ([]byte, error)   { return []byte(`"` + redactedText + `"`), nil }
