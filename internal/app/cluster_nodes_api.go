package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/cluster/fleet"
)

// 主控服务器页的节点接口（api.ClusterFleet 的节点部分，C3 提交 6）：探测主机密钥、添加服务器与重试装机（含主机密钥变了、主控密钥被
// 拒绝时的重新授权，D63）。列表、详情、重启、删除、显示直连管理地址与容量在之后的提交加上。
//
// 指纹两步确认（§0.9 第 4 项）：探测只做密钥交换（不发任何凭据），结果在内存里留 600 秒、只用一次、至多 32 条；添加时要带与探测
// 结果相同的 fingerprint_confirmed，填了 expected_fingerprint 的还要与它相同（不填时要勾“无法核对指纹，接受风险”，写审计），之后先把
// 主机密钥钉进 known_hosts，再用密码登录（登录同样严格比对）。回环地址、未指定地址、链路本地地址与主控自己网卡上的地址一律拒绝（D62；
// 读不出网卡的地址时同样拒绝），探测到的主机密钥与主控本机 sshd 的相同时（公网 IP 经 NAT 连回主控自己）也拒绝

const (
	// clusterProbeTTL 为探测结果的有效期
	clusterProbeTTL = 600 * time.Second
	// clusterProbeMax 为内存里至多留的探测结果数（多了丢最早的）
	clusterProbeMax = 32
	// clusterProbeTimeout 为一次探测（连接加密钥交换）的期限
	clusterProbeTimeout = 15 * time.Second
	// clusterDefaultInstallDir 为没有填写时的安装目录
	clusterDefaultInstallDir = "/opt/aistudio2api"
	// clusterDefaultLoginUser 为没有填写时的登录用户
	clusterDefaultLoginUser = "root"
	// clusterAPIKeyBytes 为节点 API Key 的随机字节数（64 位十六进制）
	clusterAPIKeyBytes = 32
)

// 节点接口的错误（{"error":{"code","message"}}，§0.8 的表）
var (
	errClusterTargetLocal = &adminOperationError{status: http.StatusBadRequest, code: "cluster_target_local",
		message: "不能把主控自己添加为节点"}
	errClusterPlaintextAck = &adminOperationError{status: http.StatusBadRequest, code: "cluster_plaintext_ack_required",
		message: "管理页不是经 HTTPS 或本机打开的：密码会明文经过网络，请勾选确认后再提交"}
	errClusterProbeExpired = &adminOperationError{status: http.StatusConflict, code: "cluster_probe_expired",
		message: "指纹已过期或不存在，请重新获取指纹"}
	errClusterFingerprintMismatch = &adminOperationError{status: http.StatusConflict, code: "cluster_fingerprint_mismatch",
		message: "确认的指纹与获取到的不一致，请重新获取"}
	errClusterExpectedMismatch = &adminOperationError{status: http.StatusConflict, code: "cluster_expected_fingerprint_mismatch",
		message: "获取到的指纹与填写的预期指纹不一致，可能连到了别的机器"}
	errClusterFingerprintUnverified = &adminOperationError{status: http.StatusBadRequest, code: "cluster_fingerprint_unverified",
		message: "没有填写预期指纹：请从服务商控制台核对后填写，或勾选“无法核对指纹，接受风险”"}
	errClusterExpectedRequired = &adminOperationError{status: http.StatusConflict, code: "cluster_expected_fingerprint_required",
		message: "主机密钥变了：要粘贴从服务商控制台看到的指纹才能重新确认"}
	errClusterProbeWrongHost = &adminOperationError{status: http.StatusConflict, code: "cluster_probe_wrong_host",
		message: "获取的指纹不是这台节点的地址，请对这台节点重新获取"}
	errClusterPasswordRequired = &adminOperationError{status: http.StatusConflict, code: "cluster_password_required",
		message: "这一步要用 root 密码，请重新输入"}
	errClusterRetryNotFailed = &adminOperationError{status: http.StatusConflict, code: "cluster_retry_not_failed",
		message: "这台节点没有失败的装机步骤"}
	errClusterHostKeyChanged = &adminOperationError{status: http.StatusConflict, code: "cluster_host_key_changed",
		message: "节点的主机密钥变了：请重新获取并核对指纹"}
	// errClusterTargetLocalKey 为探测到的主机密钥与主控本机 sshd 的相同（D62 之外的一层：公网 IP 经 NAT 连回主控自己时按地址查不出来）
	errClusterTargetLocalKey = &adminOperationError{status: http.StatusBadRequest, code: "cluster_target_local",
		message: "不能把主控自己添加为节点：这台的主机密钥与主控本机的相同（地址可能经 NAT 连回了主控；如果节点是从主控的镜像克隆的，" +
			"请先在节点上重新生成主机密钥）"}
	// errClusterLocalAddrs 为读不出主控网卡的地址（D62 无从判断，一律拒绝）
	errClusterLocalAddrs = &adminOperationError{status: http.StatusInternalServerError, code: "cluster_internal",
		message: "集群：读不出主控网卡的地址，不能判断是不是主控自己"}
	// errClusterFleetUnavailable 为节点管理还没有启动完或正在停止（热开启、热关闭主控模式的一瞬间）：添加与重试预约不到（begin）
	errClusterFleetUnavailable = &adminOperationError{status: http.StatusServiceUnavailable, code: "cluster_fleet_unavailable",
		message: "集群：节点管理正在启动或停止，稍后再试"}
)

// clusterNodeInputError 返回 400 cluster_node_input（err 只写字段与规则，不回显取值）
func clusterNodeInputError(err error) error {
	return &adminOperationError{status: http.StatusBadRequest, code: "cluster_node_input", message: err.Error()}
}

// clusterNodeExistsError 返回 409 cluster_node_exists（这台服务器已经添加过）
func clusterNodeExistsError(name string) error {
	return &adminOperationError{status: http.StatusConflict, code: "cluster_node_exists", message: "这台服务器已经添加过（" + name + "）"}
}

// clusterNodeBusyError 返回 409 cluster_node_busy（节点上有别的长操作在跑，D27）
func clusterNodeBusyError(name string, op *clusterNodeOp) error {
	doing := "装机"
	if op != nil {
		switch op.name {
		case clusterOpRestart:
			doing = "重启"
		case clusterOpDelete:
			doing = "删除"
		}
	}
	return &adminOperationError{status: http.StatusConflict, code: "cluster_node_busy",
		message: "集群：节点 " + name + " 正在" + doing + "，稍后再试"}
}

// clusterKeyFailedError 返回 500 cluster_key_failed（主控密钥生成或读取失败；原因不带绝对路径）
func clusterKeyFailedError(reason string) error {
	return &adminOperationError{status: http.StatusInternalServerError, code: "cluster_key_failed", message: "集群：生成主控密钥失败：" + reason}
}

// clusterProbeFailedError 返回 502 cluster_probe_failed（连不上节点的 sshd 或拿不到主机密钥；原因不带地址与绝对路径）
func clusterProbeFailedError(reason string) error {
	return &adminOperationError{status: http.StatusBadGateway, code: "cluster_probe_failed", message: "获取主机密钥失败：" + reason}
}

// clusterInternalError 返回 500 cluster_internal（登记节点时本机的文件写不进去等；原因不带绝对路径）
func clusterInternalError(reason string) error {
	return &adminOperationError{status: http.StatusInternalServerError, code: "cluster_internal", message: "集群：" + reason}
}

// clusterProbe 为一次探测的结果（内存里，600 秒、用一次）
type clusterProbe struct {
	id          string
	host        string
	port        int
	key         ssh.PublicKey
	keyType     string
	fingerprint string
	expires     time.Time
}

// addr 返回探测的 host:port
func (probe *clusterProbe) addr() string {
	return net.JoinHostPort(probe.host, strconv.Itoa(probe.port))
}

// clusterProbeStore 为探测结果（p-<16 位十六进制> → 结果）：600 秒、至多 32 条（多了丢最早的）、取用一次就删
type clusterProbeStore struct {
	mu     sync.Mutex
	probes map[string]*clusterProbe
	order  []string
}

// put 记下一次探测（过期的先清掉，满了丢最早的）
func (store *clusterProbeStore) put(probe *clusterProbe, now time.Time) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.probes == nil {
		store.probes = make(map[string]*clusterProbe)
	}
	store.pruneLocked(now)
	for len(store.order) >= clusterProbeMax {
		delete(store.probes, store.order[0])
		store.order = store.order[1:]
	}
	store.probes[probe.id] = probe
	store.order = append(store.order, probe.id)
}

// pruneLocked 清掉过期的结果（调用方持有 mu）
func (store *clusterProbeStore) pruneLocked(now time.Time) {
	store.order = slices.DeleteFunc(store.order, func(id string) bool {
		if probe := store.probes[id]; probe == nil || !now.Before(probe.expires) {
			delete(store.probes, id)
			return true
		}
		return false
	})
}

// peek 返回还没过期的结果（不取走）
func (store *clusterProbeStore) peek(id string, now time.Time) (*clusterProbe, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.pruneLocked(now)
	probe, ok := store.probes[id]
	return probe, ok
}

// take 取走还没过期的结果（之后再用同一个 ID 为过期）
func (store *clusterProbeStore) take(id string, now time.Time) (*clusterProbe, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.pruneLocked(now)
	probe, ok := store.probes[id]
	if ok {
		delete(store.probes, id)
		store.order = slices.DeleteFunc(store.order, func(other string) bool { return other == id })
	}
	return probe, ok
}

// newClusterProbeID 返回探测 ID：p- 加 16 位小写十六进制（随机）
func newClusterProbeID() (string, error) {
	buffer := make([]byte, 8)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return "p-" + hex.EncodeToString(buffer), nil
}

// fleet 返回主控的节点管理（集群模式关闭或不是主控时回 errClusterOff：路由在关闭时纯透传，走不到这里）
func (service clusterAdminService) fleet() (*clusterFleet, error) {
	controller := service.manager.cluster.snapshot().controller
	if controller == nil || controller.fleet == nil {
		return nil, errClusterOff
	}
	return controller.fleet, nil
}

// ClusterProbe 探测节点的主机密钥（api.ClusterFleet）
func (service clusterAdminService) ClusterProbe(ctx context.Context, input api.ClusterProbeInput) (api.ClusterProbeResult, error) {
	f, err := service.fleet()
	if err != nil {
		return api.ClusterProbeResult{}, err
	}
	return f.probe(ctx, input)
}

// ClusterAddNode 添加服务器（api.ClusterFleet）：拿走 input.Password
func (service clusterAdminService) ClusterAddNode(ctx context.Context, input *api.ClusterAddNodeInput,
	meta api.ClusterRequestMeta) (api.ClusterAddNodeResult, error) {
	f, err := service.fleet()
	if err != nil {
		return api.ClusterAddNodeResult{}, err
	}
	return f.addNode(ctx, input, meta)
}

// ClusterRetryProvision 重试装机或重新授权（api.ClusterFleet）：需要密码时拿走 input.Password，不需要时清零
func (service clusterAdminService) ClusterRetryProvision(ctx context.Context, id string, input *api.ClusterRetryInput,
	meta api.ClusterRequestMeta) error {
	f, err := service.fleet()
	if err != nil {
		input.Password.Wipe()
		return err
	}
	return f.retryProvision(ctx, id, input, meta)
}

// targetCheck 按 D62 判断 ip 能不能当节点：回环、未指定、链路本地（单播与组播）与主控自己网卡上的地址为 errClusterTargetLocal；读不出
// 网卡的地址时为 errClusterLocalAddrs（无从判断，一律拒绝，不放行）。只给测试的 allowLocalTargets 为真时一律能
func (f *clusterFleet) targetCheck(ip net.IP) error {
	if f.allowLocalTargets {
		return nil
	}
	if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() {
		return errClusterTargetLocal
	}
	read := net.InterfaceAddrs
	if f.interfaceAddrs != nil {
		read = f.interfaceAddrs
	}
	addrs, err := read()
	if err != nil {
		return errClusterLocalAddrs
	}
	for _, addr := range addrs {
		if network, ok := addr.(*net.IPNet); ok && network.IP.Equal(ip) {
			return errClusterTargetLocal
		}
	}
	return nil
}

// checkTarget 按 D62 检查节点地址：IP 地址直接判断，主机名解析之后每个地址都判断。解析不了时为 cluster_probe_failed
func (f *clusterFleet) checkTarget(ctx context.Context, host string) error {
	if f.allowLocalTargets {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil {
		return f.targetCheck(ip)
	}
	resolveCtx, cancel := context.WithTimeout(ctx, clusterProbeTimeout)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
	if err != nil || len(addrs) == 0 {
		return clusterProbeFailedError("解析不了主机名")
	}
	for _, addr := range addrs {
		if err := f.targetCheck(addr.IP); err != nil {
			return err
		}
	}
	return nil
}

// clusterHostKeyDir 为主控本机 sshd 主机公钥所在的目录
const clusterHostKeyDir = "/etc/ssh"

// clusterHostKeyFileLimit 为读主控本机一个主机公钥文件的上限
const clusterHostKeyFileLimit = 16 << 10

// localHostKey 判断 key 是主控本机 sshd 的主机密钥（<目录>/ssh_host_*_key.pub，公开内容）：节点的地址经 NAT 连回主控自己时（公网 IP
// 不在网卡上，D62 按地址查不出来），探测到的就是本机的主机密钥。这是按地址检查之外的一层：读不出来的文件跳过
func (f *clusterFleet) localHostKey(key ssh.PublicKey) bool {
	dir := f.hostKeyDir
	if dir == "" {
		dir = clusterHostKeyDir
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "ssh_host_*_key.pub"))
	want := key.Marshal()
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > clusterHostKeyFileLimit {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if local, _, _, _, err := ssh.ParseAuthorizedKey(data); err == nil && bytes.Equal(local.Marshal(), want) {
			return true
		}
	}
	return false
}

// 拨号器拒绝的连接（连上的地址是本机，或读不出网卡的地址无从判断）：探测把它们换成 errClusterTargetLocal、errClusterLocalAddrs
var (
	errClusterTargetDialRefused = errors.New("节点的地址是主控本机，拒绝连接")
	errClusterTargetDialUnknown = errors.New("读不出主控网卡的地址，不能判断是不是主控自己，拒绝连接")
)

// clusterTargetDialer 在建好 TCP 连接之后再按 D62 检查对端地址（主机名在检查之后改解析到本机时拒绝；读不出网卡的地址时同样拒绝）
type clusterTargetDialer struct {
	fleet *clusterFleet
	inner fleet.Dialer
}

func (d clusterTargetDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := d.inner.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	tcp, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return conn, nil
	}
	switch err := d.fleet.targetCheck(tcp.IP); {
	case err == nil:
		return conn, nil
	case errors.Is(err, errClusterLocalAddrs):
		conn.Close()
		return nil, errClusterTargetDialUnknown
	default:
		conn.Close()
		return nil, errClusterTargetDialRefused
	}
}

// targetDialer 返回装机与探测用的拨号器：只给测试的 dialer（没有时为 net.Dialer），外加对端地址的检查（D62）
func (f *clusterFleet) targetDialer() fleet.Dialer {
	var inner fleet.Dialer = &net.Dialer{}
	if f.dialer != nil {
		inner = f.dialer
	}
	return clusterTargetDialer{fleet: f, inner: inner}
}

// probe 探测节点的主机密钥（§0.9 第 4 项）：校验地址与端口（400 cluster_node_input）→ D62（400 cluster_target_local）→ 只做密钥交换
// （ProbeHostKey：没有认证方法，用户名与凭据都不发送）→ 记下结果（600 秒、用一次）。回答带 known、changed（known_hosts 里这台的
// 登记）、known_node（同一地址已登记的节点）与 same_key_as（主机密钥相同的另一台节点）
func (f *clusterFleet) probe(ctx context.Context, input api.ClusterProbeInput) (api.ClusterProbeResult, error) {
	host := strings.TrimSpace(input.Host)
	if err := cluster.ValidateNodeHost(host); err != nil {
		return api.ClusterProbeResult{}, clusterNodeInputError(err)
	}
	if err := cluster.ValidateSSHPort(input.SSHPort); err != nil {
		return api.ClusterProbeResult{}, clusterNodeInputError(err)
	}
	if err := f.checkTarget(ctx, host); err != nil {
		return api.ClusterProbeResult{}, err
	}
	addr := net.JoinHostPort(host, strconv.Itoa(input.SSHPort))
	probed, err := fleet.ProbeHostKey(ctx, f.targetDialer(), addr, clusterProbeTimeout)
	switch {
	case errors.Is(err, errClusterTargetDialRefused):
		return api.ClusterProbeResult{}, errClusterTargetLocal
	case errors.Is(err, errClusterTargetDialUnknown):
		return api.ClusterProbeResult{}, errClusterLocalAddrs
	case err != nil:
		return api.ClusterProbeResult{}, clusterProbeFailedError(clusterErrorText(err, f.dir))
	case f.localHostKey(probed.Key):
		return api.ClusterProbeResult{}, errClusterTargetLocalKey
	}
	id, err := newClusterProbeID()
	if err != nil {
		return api.ClusterProbeResult{}, clusterProbeFailedError("生成探测 ID 失败")
	}
	now := f.now()
	probe := &clusterProbe{id: id, host: host, port: input.SSHPort, key: probed.Key, keyType: probed.KeyType,
		fingerprint: probed.Fingerprint, expires: now.Add(clusterProbeTTL)}
	result := api.ClusterProbeResult{ProbeID: id, Addr: addr, KeyType: probed.KeyType, Fingerprint: probed.Fingerprint,
		ExpiresIn: int(clusterProbeTTL / time.Second)}
	// known、changed 按 known_hosts 里这台的登记：同一地址已登记的节点按记录的写法查（钉住时用的写法；known_hosts 按写法逐字节匹配，
	// 探测换了写法，例如 IPv4 映射的 IPv6 或主机名的大小写，也查得到）
	lookupAddr := addr
	records := f.controller.nodeRecords()
	for _, nodeID := range sortedRecordIDs(records) {
		record := records[nodeID]
		sameAddr := sameNodeAddr(record, host, input.SSHPort)
		if sameAddr && result.KnownNode == "" {
			result.KnownNode = record.Name
			lookupAddr = clusterRecordAddr(record)
		}
		if !sameAddr && record.Fingerprint == probed.Fingerprint && result.SameKeyAs == "" {
			result.SameKeyAs = record.Name
		}
	}
	if known, changed, err := f.knownHosts.Lookup(lookupAddr, probed.Key); err == nil {
		result.Known, result.Changed = known, changed
	}
	f.probes.put(probe, now)
	return result, nil
}

// sortedRecordIDs 返回节点 ID（升序）
func sortedRecordIDs(records map[string]cluster.NodeRecord) []string {
	ids := make([]string, 0, len(records))
	for id := range records {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// sameNodeAddr 判断节点记录是不是这个地址（主机名不分大小写，IP 按值比较）与端口
func sameNodeAddr(record cluster.NodeRecord, host string, port int) bool {
	if record.SSHPort != port {
		return false
	}
	if a, b := net.ParseIP(record.Host), net.ParseIP(host); a != nil && b != nil {
		return a.Equal(b)
	}
	return strings.EqualFold(record.Host, host)
}

// clusterAddPlan 为校验通过的添加请求
type clusterAddPlan struct {
	user, name, installDir     string
	confirmed, expected        string
	capacityOverride           int
	autoAssign, disableRootPwd bool
	ufw, unverifiedAck         bool
	ipChanges                  bool
}

// validateAdd 校验添加请求的字段（400 cluster_node_input，只写字段与规则）：登录用户（空为 root）、密码、名称（空为 n<k>，不能与
// 已有的重复）、安装目录（空为 /opt/aistudio2api，D50 白名单）、容量覆盖值、确认的指纹与预期指纹的写法
func (f *clusterFleet) validateAdd(input *api.ClusterAddNodeInput) (clusterAddPlan, error) {
	plan := clusterAddPlan{
		user: strings.TrimSpace(input.User), name: strings.TrimSpace(input.Name), installDir: strings.TrimSpace(input.InstallDir),
		capacityOverride: input.CapacityOverride, autoAssign: input.AutoAssign, disableRootPwd: input.DisableRootPasswordLogin,
		ufw: input.UFWControllerOnly, unverifiedAck: input.FingerprintUnverifiedAck, ipChanges: input.ControllerIPChanges,
	}
	if plan.user == "" {
		plan.user = clusterDefaultLoginUser
	}
	if err := cluster.ValidateLoginUser(plan.user); err != nil {
		return plan, clusterNodeInputError(err)
	}
	if input.Password.Empty() {
		return plan, clusterNodeInputError(errors.New("没有填写 root 或 sudo 密码"))
	}
	if plan.name != "" {
		if err := cluster.ValidateNodeName(plan.name); err != nil {
			return plan, clusterNodeInputError(err)
		}
	}
	if plan.installDir == "" {
		plan.installDir = clusterDefaultInstallDir
	}
	if err := cluster.ValidateInstallDir(plan.installDir); err != nil {
		return plan, clusterNodeInputError(err)
	}
	if plan.capacityOverride < 0 || plan.capacityOverride > cluster.MaxCapacityOverride {
		return plan, clusterNodeInputError(fmt.Errorf("容量覆盖值必须是 0 到 %d 的整数（0 为按公式）", cluster.MaxCapacityOverride))
	}
	confirmed, err := cluster.NormalizeFingerprint(input.FingerprintConfirmed)
	if err != nil {
		return plan, clusterNodeInputError(fmt.Errorf("确认的指纹不对：%w", err))
	}
	plan.confirmed = confirmed
	if strings.TrimSpace(input.ExpectedFingerprint) != "" {
		expected, err := cluster.NormalizeFingerprint(input.ExpectedFingerprint)
		if err != nil {
			return plan, clusterNodeInputError(fmt.Errorf("预期指纹不对：%w", err))
		}
		plan.expected = expected
	}
	return plan, nil
}

// addNode 添加服务器（§0.9 第 1、4 项，§6 的顺序）：预约节点管理的生命周期（begin：没有启动完或正在停止时 503
// cluster_fleet_unavailable）→ 校验（400 cluster_node_input）→ D62（400 cluster_target_local，主机密钥与主控本机的相同时同样）→ D21（400
// cluster_plaintext_ack_required）→ 取走探测结果（409 过期、指纹不一致、与预期指纹不一致）→ D63（没有预期指纹也没有勾选 → 400
// cluster_fingerprint_unverified）→ 同一 host:port 已添加（409 cluster_node_exists）→ 主控密钥（没有时生成，写 L32；失败 500
// cluster_key_failed）→ 节点 ID、名称与秘密（节点令牌、API Key）→ 钉住主机密钥 → 记录（装机中）→ provision.json（probe 已完成）→ 操作锁
// → 审计 node.add（与 node.fingerprint-unverified、node.from-unrestricted）→ L33 → cluster 事件 → 装机协程（拿走密码）→ 202
func (f *clusterFleet) addNode(parent context.Context, input *api.ClusterAddNodeInput, meta api.ClusterRequestMeta) (api.ClusterAddNodeResult, error) {
	ctx, done, ok := f.begin(parent)
	if !ok {
		return api.ClusterAddNodeResult{}, errClusterFleetUnavailable
	}
	defer done()
	plan, err := f.validateAdd(input)
	if err != nil {
		return api.ClusterAddNodeResult{}, err
	}
	now := f.now()
	if probe, ok := f.probes.peek(strings.TrimSpace(input.ProbeID), now); ok {
		if err := f.checkTarget(ctx, probe.host); err != nil {
			if ctx.Err() != nil && parent.Err() == nil {
				return api.ClusterAddNodeResult{}, errClusterFleetUnavailable
			}
			return api.ClusterAddNodeResult{}, err
		}
		if f.localHostKey(probe.key) {
			return api.ClusterAddNodeResult{}, errClusterTargetLocalKey
		}
	}
	if !meta.Secure && !input.PlaintextAck {
		return api.ClusterAddNodeResult{}, errClusterPlaintextAck
	}
	probe, ok := f.probes.take(strings.TrimSpace(input.ProbeID), now)
	switch {
	case !ok:
		return api.ClusterAddNodeResult{}, errClusterProbeExpired
	case plan.confirmed != probe.fingerprint:
		return api.ClusterAddNodeResult{}, errClusterFingerprintMismatch
	case plan.expected != "" && plan.expected != probe.fingerprint:
		return api.ClusterAddNodeResult{}, errClusterExpectedMismatch
	case plan.expected == "" && !plan.unverifiedAck:
		return api.ClusterAddNodeResult{}, errClusterFingerprintUnverified
	}

	f.addMu.Lock()
	defer f.addMu.Unlock()
	records := f.controller.nodeRecords()
	used := make(map[string]bool, len(records))
	for _, id := range sortedRecordIDs(records) {
		record := records[id]
		if sameNodeAddr(record, probe.host, probe.port) {
			return api.ClusterAddNodeResult{}, clusterNodeExistsError(record.Name)
		}
		used[record.Name] = true
	}
	if plan.name != "" && used[plan.name] {
		return api.ClusterAddNodeResult{}, clusterNodeInputError(errors.New("节点名称与已有的节点重复"))
	}
	if plan.name == "" {
		for k := 1; ; k++ {
			if name := "n" + strconv.Itoa(k); !used[name] {
				plan.name = name
				break
			}
		}
	}
	key, err := f.ensureKey()
	if err != nil {
		return api.ClusterAddNodeResult{}, err
	}
	id, err := cluster.NewNodeID()
	if err != nil {
		return api.ClusterAddNodeResult{}, clusterInternalError("生成节点 ID 失败")
	}
	nodeToken, err := cluster.NewNodeToken()
	if err != nil {
		return api.ClusterAddNodeResult{}, clusterInternalError("生成节点令牌失败")
	}
	apiKey := make([]byte, clusterAPIKeyBytes)
	if _, err := rand.Read(apiKey); err != nil {
		return api.ClusterAddNodeResult{}, clusterInternalError("生成节点 API Key 失败")
	}
	secrets := cluster.NewNodeSecrets(nodeToken, hex.EncodeToString(apiKey), "")
	cluster.ZeroBytes(apiKey)
	if err := f.writeSecrets(id, secrets); err != nil {
		return api.ClusterAddNodeResult{}, clusterInternalError("节点秘密写不进去：" + clusterErrorText(err, f.dir))
	}
	undo := func() {
		_ = f.controller.removeNodeRecord(id)
		_ = removeIfExists(f.secretsPath(id))
		_ = f.knownHosts.Remove(probe.addr())
	}
	if err := f.knownHosts.Pin(probe.addr(), probe.key); err != nil {
		undo()
		return api.ClusterAddNodeResult{}, clusterInternalError("known_hosts 写不进去：" + clusterErrorText(err, f.dir))
	}
	record := cluster.NodeRecord{
		Name: plan.name, Host: probe.host, SSHPort: probe.port, LoginUser: plan.user, InstallDir: plan.installDir,
		KeyType: probe.keyType, Fingerprint: probe.fingerprint, FingerprintVerified: plan.expected != "",
		State: cluster.NodeRecordProvisioning, AddedAt: now, CapacityOverride: plan.capacityOverride, AutoAssign: plan.autoAssign,
		DisableRootPasswordLogin: plan.disableRootPwd, UFWControllerOnly: plan.ufw, RestrictFrom: !plan.ipChanges,
	}
	if err := f.controller.addNodeRecord(id, record); err != nil {
		undo()
		return api.ClusterAddNodeResult{}, clusterInternalError("节点记录写不进去：" + clusterErrorText(err, f.dir))
	}
	progress := fleet.NewProgress()
	progress.Steps[0].State, progress.Steps[0].Started, progress.Steps[0].Finished = fleet.StepDone, now, now
	progress.Steps[0].Note = "主机密钥已确认并钉进 known_hosts（" + probe.fingerprint + "）"
	progress.Updated = now
	if err := f.writeProgress(id, progress); err != nil {
		undo()
		return api.ClusterAddNodeResult{}, clusterInternalError("装机进度写不进去：" + clusterErrorText(err, f.dir))
	}
	node := f.node(id)
	node.secrets.Store(&secrets)
	if !node.op.TryLock() {
		undo()
		return api.ClusterAddNodeResult{}, clusterNodeBusyError(plan.name, node.opState.Load())
	}
	secret := takeSecret(&input.Password)
	f.auditRequest(meta, "node.add", id, "", fleet.Entry{})
	if plan.expected == "" {
		f.auditRequest(meta, "node.fingerprint-unverified", id, "", fleet.Entry{})
	}
	if plan.ipChanges {
		f.auditRequest(meta, "node.from-unrestricted", id, "", fleet.Entry{})
	}
	f.controller.logLine("INFO", clusterLogProvisionStarted(plan.name, id))
	f.publishNodeEvent(id, "provision")
	f.startProvision(node, secret, progress, provisionStepIndex(fleet.StepLogin), false, key)
	return api.ClusterAddNodeResult{NodeID: id, State: cluster.NodeRecordProvisioning}, nil
}

// takeSecret 拿走请求里的密码：返回新的 SecretBytes（与请求里的共用同一个缓冲），请求里的置为零值（处理函数 defer 的 Wipe 不再碰它）
func takeSecret(source *cluster.SecretBytes) *cluster.SecretBytes {
	secret := new(cluster.SecretBytes)
	*secret = *source
	*source = cluster.SecretBytes{}
	return secret
}

// ensureKey 返回主控密钥：没有时生成（D45：第一次添加节点时；写 L32），读不出或生成失败时为 500 cluster_key_failed。目录与文件
// 宽了的权限照常改回并写 C1 的提示
func (f *clusterFleet) ensureKey() (*fleet.ControllerKey, error) {
	f.keyMu.Lock()
	defer f.keyMu.Unlock()
	if f.key != nil {
		return f.key, nil
	}
	key, created, notes, err := fleet.LoadControllerKey(filepath.Join(f.dir, clusterSecretsDir), f.controller.controllerID(), true)
	for _, note := range notes {
		f.warn(note)
	}
	if err != nil {
		return nil, clusterKeyFailedError(clusterErrorText(err, f.dir))
	}
	if created {
		f.controller.logLine("INFO", clusterLogControllerKeyCreated(key.Fingerprint))
	}
	f.key = key
	return key, nil
}

// writeSecrets 写节点的秘密（secrets/nodes/<id>.json，0600，目录 0700；只经 EncodeFile 写出）
func (f *clusterFleet) writeSecrets(id string, secrets cluster.NodeSecrets) error {
	path := f.secretsPath(id)
	if _, err := cluster.EnsureDir(filepath.Dir(filepath.Dir(path))); err != nil {
		return err
	}
	if _, err := cluster.EnsureDir(filepath.Dir(path)); err != nil {
		return err
	}
	data, err := secrets.EncodeFile()
	if err != nil {
		return errors.New("编码节点秘密失败")
	}
	defer cluster.ZeroBytes(data)
	return cluster.WriteFileAtomic(path, data)
}

// writeProgress 写节点的装机进度（nodes/<id>/provision.json，目录 0700）
func (f *clusterFleet) writeProgress(id string, progress fleet.Progress) error {
	path := f.provisionPath(id)
	if _, err := cluster.EnsureDir(filepath.Dir(filepath.Dir(path))); err != nil {
		return err
	}
	if _, err := cluster.EnsureDir(filepath.Dir(path)); err != nil {
		return err
	}
	return fleet.WriteProgress(path, progress)
}

// retryProvision 重试装机或重新授权（D18、D63）：操作锁（409 cluster_node_busy）→ 主机密钥变了或主控密钥被拒绝（派生状态，或失败的
// 那一步的类别）时重新授权：一律要密码；主机密钥变了时还要对这台节点地址的新探测、确认的指纹与填写的预期指纹（D63，不接受“无法核对
// 指纹”；上一次重新确认已经钉住了记录的指纹、之后的装机不是因为主机密钥变了失败时只要密码）→ 重新钉住（指纹变了时审计 node.repin、
// L53）或审计 node.reauthorize → 从 login 起跑（connect 改回 pending）；否则要有失败的步骤（409
// cluster_retry_not_failed），要用 root 的那一步要密码（409 cluster_password_required）与 D21 → 审计 node.retry → 从 ResumeFrom() 起跑。
// 两种都写 L33、发 cluster 事件。这一次不要的密码在返回之前清零。整个处理期间持有节点管理的预约（begin：没有启动完或正在停止时 503
// cluster_fleet_unavailable）
func (f *clusterFleet) retryProvision(ctx context.Context, id string, input *api.ClusterRetryInput, meta api.ClusterRequestMeta) (err error) {
	defer func() {
		input.Password.Wipe()
		if hook := f.retryHook; hook != nil {
			hook(input)
		}
	}()
	_, done, ok := f.begin(ctx)
	if !ok {
		return errClusterFleetUnavailable
	}
	defer done()
	record, ok := f.controller.nodeRecord(id)
	if !ok {
		return errClusterNodeUnknown
	}
	if record.State == cluster.NodeRecordDeleting {
		return clusterNodeBusyError(record.Name, &clusterNodeOp{name: clusterOpDelete})
	}
	node := f.node(id)
	if !node.op.TryLock() {
		return clusterNodeBusyError(record.Name, node.opState.Load())
	}
	locked := true
	defer func() {
		if locked {
			node.op.Unlock()
		}
	}()
	progress, exists, readErr := fleet.ReadProgress(f.provisionPath(id))
	if readErr != nil || !exists {
		progress = fleet.NewProgress()
		progress.Steps[0].State = fleet.StepDone
	}
	_, failed, hasFailed := progress.FirstFailed()
	node.live.mu.Lock()
	hostKeyChanged, keyRefused, repinned := node.live.hostKeyChanged, node.live.keyRefused, node.live.repinned
	node.live.mu.Unlock()
	refusedNow := hasFailed && failed.Category == fleet.CategoryHostKeyChanged
	// 上一次重新确认指纹时已经钉住了记录的指纹、之后的装机不是因为主机密钥变了失败（多半是密码输错）：主机密钥已经确认过，这一次只要
	// 密码（带了新探测时照常按重新确认处理：主机密钥又变了时不必先白跑一次）
	alreadyPinned := hostKeyChanged && !refusedNow && repinned != "" && repinned == record.Fingerprint
	hostKeyChanged = hostKeyChanged || refusedNow
	if hasFailed {
		keyRefused = keyRefused || failed.Category == fleet.CategoryKeyRefused
	}
	reauth := hostKeyChanged || keyRefused
	probeID := strings.TrimSpace(input.ProbeID)
	from := 0
	var repin *clusterProbe
	switch {
	case hostKeyChanged && (!alreadyPinned || probeID != ""):
		if probeID == "" {
			return errClusterHostKeyChanged
		}
		now := f.now()
		probe, ok := f.probes.peek(probeID, now)
		if !ok {
			return errClusterProbeExpired
		}
		if !sameNodeAddr(record, probe.host, probe.port) {
			return errClusterProbeWrongHost
		}
		confirmed, cerr := cluster.NormalizeFingerprint(input.FingerprintConfirmed)
		if cerr != nil || confirmed != probe.fingerprint {
			return errClusterFingerprintMismatch
		}
		if strings.TrimSpace(input.ExpectedFingerprint) == "" {
			return errClusterExpectedRequired
		}
		expected, eerr := cluster.NormalizeFingerprint(input.ExpectedFingerprint)
		if eerr != nil || expected != probe.fingerprint {
			return errClusterExpectedMismatch
		}
		if input.Password.Empty() {
			return errClusterPasswordRequired
		}
		if !meta.Secure && !input.PlaintextAck {
			return errClusterPlaintextAck
		}
		if probe, ok = f.probes.take(probeID, now); !ok {
			return errClusterProbeExpired
		}
		repin = probe
		from = provisionStepIndex(fleet.StepLogin)
	case reauth:
		if input.Password.Empty() {
			return errClusterPasswordRequired
		}
		if !meta.Secure && !input.PlaintextAck {
			return errClusterPlaintextAck
		}
		from = provisionStepIndex(fleet.StepLogin)
	default:
		if !hasFailed {
			return errClusterRetryNotFailed
		}
		if failed.NeedRoot {
			if input.Password.Empty() {
				return errClusterPasswordRequired
			}
			if !meta.Secure && !input.PlaintextAck {
				return errClusterPlaintextAck
			}
		}
		from = progress.ResumeFrom()
	}
	needRoot := from <= provisionStepIndex(fleet.StepVerifyKey)
	key, err := f.ensureKey()
	if err != nil {
		return err
	}
	if reauth {
		// 就绪的节点只重跑 root 的 4 步与 connect（Runner 保留其余做完的步骤），没做完的照常跑
		if index := provisionStepIndex(fleet.StepConnect); progress.Steps[index].State == fleet.StepDone {
			progress.Steps[index] = fleet.Step{Name: fleet.StepConnect, State: fleet.StepPending}
		}
	}
	if repin != nil {
		// 钉在记录的写法上：之后的连接都拨记录的地址，known_hosts 按写法逐字节匹配（探测换了写法时，钉在探测的写法上没有用）
		if err := f.knownHosts.Pin(clusterRecordAddr(record), repin.key); err != nil {
			return clusterInternalError("known_hosts 写不进去：" + clusterErrorText(err, f.dir))
		}
		old := record.Fingerprint
		if err := f.controller.updateNodeRecord(id, func(current *cluster.NodeRecord) bool {
			current.Fingerprint, current.KeyType, current.FingerprintVerified = repin.fingerprint, repin.keyType, true
			return true
		}); err != nil {
			return clusterInternalError("节点记录写不进去：" + clusterErrorText(err, f.dir))
		}
		node.live.mu.Lock()
		if node.live.hostKeyChanged {
			node.live.repinned = repin.fingerprint
		}
		node.live.mu.Unlock()
		if old != repin.fingerprint {
			f.auditRequest(meta, "node.repin", id, "", fleet.Entry{OldFingerprint: old, NewFingerprint: repin.fingerprint})
			f.controller.logLine("WARN", clusterLogNodeRepinned(record.Name, old, repin.fingerprint))
		} else {
			// 再确认的还是记录的指纹（上一次重新确认之后没装成又带着探测来）：不是换钉，不写 L53 与 node.repin
			f.auditRequest(meta, "node.reauthorize", id, "", fleet.Entry{})
		}
	} else if reauth {
		f.auditRequest(meta, "node.reauthorize", id, "", fleet.Entry{})
	} else {
		f.auditRequest(meta, "node.retry", id, "", fleet.Entry{})
	}
	if err := f.controller.updateNodeRecord(id, func(current *cluster.NodeRecord) bool {
		if current.State == cluster.NodeRecordProvisioning {
			return false
		}
		current.State = cluster.NodeRecordProvisioning
		return true
	}); err != nil {
		return clusterInternalError("节点记录写不进去：" + clusterErrorText(err, f.dir))
	}
	var secret *cluster.SecretBytes
	if needRoot {
		secret = takeSecret(&input.Password)
	}
	if node.secrets.Load() == nil {
		f.loadSecrets(node)
	}
	f.controller.logLine("INFO", clusterLogProvisionStarted(record.Name, id))
	f.publishNodeEvent(id, "provision")
	locked = false
	f.startProvision(node, secret, progress, from, reauth, key)
	return nil
}

// auditRequest 写一行接口操作的审计（from 为请求来源，回环来源另带 via，D39）；写不进去时 L48（每种错误一次），操作照常进行
func (f *clusterFleet) auditRequest(meta api.ClusterRequestMeta, action, node, code string, extra fleet.Entry) {
	entry := extra
	entry.From, entry.Via, entry.Action, entry.Node = meta.From, meta.Via, action, node
	entry.Result, entry.Code = "ok", code
	if code != "" {
		entry.Result = "error"
	}
	f.appendAudit(entry)
}

// appendAudit 追加一行审计；写不进去时写 L48（同一个错误只写一次），调用方的操作照常进行
func (f *clusterFleet) appendAudit(entry fleet.Entry) {
	err := f.audit.Append(entry)
	if err == nil {
		return
	}
	text := clusterErrorText(err, f.dir)
	f.auditMu.Lock()
	seen := slices.Contains(f.auditErrors, text)
	if !seen {
		f.auditErrors = append(f.auditErrors, text)
	}
	f.auditMu.Unlock()
	if !seen {
		f.controller.logLine("WARN", clusterLogAuditFailed(text))
	}
}
