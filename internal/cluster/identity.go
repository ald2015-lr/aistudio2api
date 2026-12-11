package cluster

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// 身份文件（runtime/cluster/ 下，0600，目录 0700）：节点的 node.json 与主控的 state.json。启动时集群模式由它们与 CLUSTER_MODE 一起决定
// （docs/cluster.md 2.2 节）：有 node.json 的一律按节点（读不出来时保持惰性），主控的 state.json 记着主控 ID 与是否已关闭主控模式
//   - node.json：{"version":1,"node_id":"n-…","controller_id":"c-…","node_token":"<令牌>","created_at":"…"}
//   - state.json：{"version":1,"controller_id":"c-…","created_at":"…","adopted_at":"…","disabled_at":null,"nodes":{}}

// identityVersion 为两个身份文件的格式版本
const identityVersion = 1

// 身份文件名（都在 runtime/cluster/ 下）
const (
	NodeIdentityFile    = "node.json"
	ControllerStateFile = "state.json"
)

// 节点 ID 为 n- 加 4 到 32 位小写十六进制，主控 ID 为 c- 加 16 位小写十六进制，节点令牌为 64 位小写十六进制（32 个随机字节）
const (
	minNodeIDHex     = 4
	maxNodeIDHex     = 32
	controllerIDHex  = 16
	nodeTokenHex     = 64
	controllerIDByte = controllerIDHex / 2
	nodeTokenBytes   = nodeTokenHex / 2
)

// NodeIdentity 为节点身份（runtime/cluster/node.json，0600；C3 起由主控经分发器从 stdin 写入，格式不再改动）。
// NodeToken 是主控调用节点内部接口的凭据：不写进日志、错误与界面，校验错误也只说哪个字段不对、不回显取值
type NodeIdentity struct {
	// Version 为格式版本（1）
	Version int `json:"version"`
	// NodeID 为节点 ID（n- 加 4 到 32 位小写十六进制）
	NodeID string `json:"node_id"`
	// ControllerID 为这个节点所属的主控 ID（c- 加 16 位小写十六进制；认领时核对）
	ControllerID string `json:"controller_id"`
	// NodeToken 为节点令牌（64 位小写十六进制）
	NodeToken string `json:"node_token"`
	// CreatedAt 为写入时刻（非零）
	CreatedAt time.Time `json:"created_at"`
}

// Validate 校验节点身份的各个字段；错误文案写出字段名，不回显取值（令牌与 ID 都不进日志）
func (identity NodeIdentity) Validate() error {
	if identity.Version != identityVersion {
		return fmt.Errorf("节点身份的 version 不对（应为 %d）", identityVersion)
	}
	if err := ValidNodeID(identity.NodeID); err != nil {
		return fmt.Errorf("节点身份的 node_id 不对：%w", err)
	}
	if err := ValidControllerID(identity.ControllerID); err != nil {
		return fmt.Errorf("节点身份的 controller_id 不对：%w", err)
	}
	if !lowerHex(identity.NodeToken, nodeTokenHex, nodeTokenHex) {
		return fmt.Errorf("节点身份的 node_token 不对：应为 %d 位小写十六进制", nodeTokenHex)
	}
	if identity.CreatedAt.IsZero() {
		return errors.New("节点身份缺少 created_at")
	}
	return nil
}

// TokenMatches 判断 token 是否与节点令牌相同：等长时按常数时间比较；任何一边为空时为假（没有令牌的身份不认任何请求）
func (identity NodeIdentity) TokenMatches(token string) bool {
	if identity.NodeToken == "" || token == "" || len(token) != len(identity.NodeToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(identity.NodeToken)) == 1
}

// ReadNodeIdentity 读取并校验节点身份。权限宽于 0600 时改为 0600 并在 notes 里返回一条提示（有 node.json 的机器一律按节点，修正
// 权限不会改变集群模式关闭时的行为）。exists 只在文件不存在（fs.ErrNotExist）时为假；其余错误（读不出、不是普通文件、上级不是目录、
// 解析或校验失败）exists 为真并返回错误，调用方按节点身份无效处理（保持惰性），不当成没有身份。错误文案不带绝对路径，也不含令牌
func ReadNodeIdentity(path string) (identity NodeIdentity, exists bool, notes []string, err error) {
	name := filepath.Base(path)
	repaired, err := CheckFileMode(path)
	if errors.Is(err, fs.ErrNotExist) {
		return NodeIdentity{}, false, nil, nil
	}
	if err != nil {
		return NodeIdentity{}, true, nil, Pathless(fmt.Errorf("检查 %s: %w", name, err))
	}
	if repaired {
		notes = append(notes, "集群文件权限过宽，已改为 0600 | 文件="+name)
	}
	var decoded NodeIdentity
	exists, err = ReadJSON(path, &decoded)
	if err != nil {
		return NodeIdentity{}, true, notes, Pathless(err)
	}
	if !exists {
		// 检查权限之后被删掉了
		return NodeIdentity{}, false, notes, nil
	}
	if err := decoded.Validate(); err != nil {
		return NodeIdentity{}, true, notes, fmt.Errorf("%s: %w", name, err)
	}
	return decoded, true, notes, nil
}

// WriteNodeIdentity 校验后原子写入节点身份（上级目录不存在时建好，0700；文件 0600）。C2 只有测试调用，C3 起由主控的分发器写入
func WriteNodeIdentity(path string, identity NodeIdentity) error {
	if err := identity.Validate(); err != nil {
		return err
	}
	return writeIdentityFile(path, identity)
}

// ControllerState 为主控身份（runtime/cluster/state.json，0600）。分配版本不在这里（在 accounts.json 与 ports.json，见 registry.go）
type ControllerState struct {
	// Version 为格式版本（1）
	Version int `json:"version"`
	// ControllerID 为主控 ID（c- 加 16 位小写十六进制；C3 的参数校验与分发器依赖这个格式）
	ControllerID string `json:"controller_id"`
	// CreatedAt 为第一次开启主控模式的时刻，AdoptedAt 为最近一次收编本机账户的时刻
	CreatedAt time.Time `json:"created_at"`
	AdoptedAt time.Time `json:"adopted_at"`
	// DisabledAt 为关闭主控模式的时刻；null 为主控模式开着
	DisabledAt *time.Time `json:"disabled_at"`
	// Nodes 为各节点的记录（C3 填写）；C2 原样保留，没有时写出 {}
	Nodes map[string]json.RawMessage `json:"nodes"`
}

// NewControllerState 返回新的主控身份：随机的主控 ID，创建与收编时刻为 now，主控模式开着，没有节点
func NewControllerState(now time.Time) (ControllerState, error) {
	id, err := randomHex(controllerIDByte)
	if err != nil {
		return ControllerState{}, fmt.Errorf("生成主控 ID: %w", err)
	}
	return ControllerState{
		Version: identityVersion, ControllerID: "c-" + id, CreatedAt: now, AdoptedAt: now,
		Nodes: map[string]json.RawMessage{},
	}, nil
}

// Validate 校验主控身份；错误文案写出字段名，不回显取值
func (state ControllerState) Validate() error {
	if state.Version != identityVersion {
		return fmt.Errorf("主控身份的 version 不对（应为 %d）", identityVersion)
	}
	if err := ValidControllerID(state.ControllerID); err != nil {
		return fmt.Errorf("主控身份的 controller_id 不对：%w", err)
	}
	switch {
	case state.CreatedAt.IsZero():
		return errors.New("主控身份缺少 created_at")
	case state.AdoptedAt.IsZero():
		return errors.New("主控身份缺少 adopted_at")
	case state.DisabledAt != nil && state.DisabledAt.IsZero():
		return errors.New("主控身份的 disabled_at 不对：应为 null 或关闭时刻")
	}
	return nil
}

// ReadControllerState 读取并校验主控身份。只读：不修正权限、不返回提示（集群模式关闭时启动也会读它，那时不能改动任何文件；主控模式
// 自己先调用 CheckFileMode）。读之前先用 Lstat 确认是普通文件（与 CheckFileMode 相同，只是不改权限）：命名管道、设备文件与符号链接
// 一律按读不出来，不去打开（打开命名管道会一直等到有人写入，启动就卡住了）。exists 只在文件不存在（fs.ErrNotExist）时为假，其余错误
// （含不是普通文件）exists 为真；错误文案不带绝对路径
func ReadControllerState(path string) (state ControllerState, exists bool, err error) {
	name := filepath.Base(path)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ControllerState{}, false, nil
	}
	if err != nil {
		return ControllerState{}, true, Pathless(fmt.Errorf("检查 %s: %w", name, err))
	}
	if !info.Mode().IsRegular() {
		return ControllerState{}, true, fmt.Errorf("检查 %s: %s 不是普通文件", name, name)
	}
	var decoded ControllerState
	exists, err = ReadJSON(path, &decoded)
	if err != nil {
		return ControllerState{}, true, Pathless(err)
	}
	if !exists {
		// 检查之后被删掉了
		return ControllerState{}, false, nil
	}
	if err := decoded.Validate(); err != nil {
		return ControllerState{}, true, fmt.Errorf("%s: %w", name, err)
	}
	return decoded, true, nil
}

// WriteControllerState 校验后原子写入主控身份（上级目录不存在时建好，0700；文件 0600）；Nodes 为空时写出 {}。
// 各节点的记录保留 JSON 的取值，但不保留原来的字节：整份重新编码（缩进重排，<、>、& 转义成 \u003c 等）；ControllerState 没有的顶层字段
// 不会写回。需要比对节点记录时按解析后的取值比，不按原始字节或其摘要比
func WriteControllerState(path string, state ControllerState) error {
	if err := state.Validate(); err != nil {
		return err
	}
	if state.Nodes == nil {
		state.Nodes = map[string]json.RawMessage{}
	}
	return writeIdentityFile(path, state)
}

// writeIdentityFile 建好上级目录后把 value 按缩进格式原子写入 path
func writeIdentityFile(path string, value any) error {
	data, err := encodeIndented(value)
	if err != nil {
		return fmt.Errorf("编码 %s: %w", filepath.Base(path), err)
	}
	if _, err := EnsureDir(filepath.Dir(path)); err != nil {
		return err
	}
	return WriteFileAtomic(path, data)
}

// ValidControllerID 校验主控 ID：c- 加 16 位小写十六进制。错误文案不回显 ID
func ValidControllerID(id string) error {
	if len(id) < 2 || id[:2] != "c-" || !lowerHex(id[2:], controllerIDHex, controllerIDHex) {
		return fmt.Errorf("主控 ID 应为 c- 加 %d 位小写十六进制", controllerIDHex)
	}
	return nil
}

// ValidNodeID 校验节点 ID：n- 加 4 到 32 位小写十六进制。错误文案不回显 ID
func ValidNodeID(id string) error {
	if len(id) < 2 || id[:2] != "n-" || !lowerHex(id[2:], minNodeIDHex, maxNodeIDHex) {
		return fmt.Errorf("节点 ID 应为 n- 加 %d 到 %d 位小写十六进制", minNodeIDHex, maxNodeIDHex)
	}
	return nil
}

// NewNodeToken 返回新的节点令牌：32 个随机字节的小写十六进制（C2 只有测试调用，C3 起由主控装机时生成）
func NewNodeToken() (string, error) {
	token, err := randomHex(nodeTokenBytes)
	if err != nil {
		return "", fmt.Errorf("生成节点令牌: %w", err)
	}
	return token, nil
}

// randomHex 返回 n 个随机字节的小写十六进制
func randomHex(n int) (string, error) {
	buffer := make([]byte, n)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

// lowerHex 判断 text 为 minimum 到 maximum 位的小写十六进制（0-9、a-f）
func lowerHex(text string, minimum, maximum int) bool {
	if len(text) < minimum || len(text) > maximum {
		return false
	}
	for index := 0; index < len(text); index++ {
		character := text[index]
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}
