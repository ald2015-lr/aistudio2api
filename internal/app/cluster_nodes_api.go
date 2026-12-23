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
	"net/url"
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
// 拒绝时的重新授权，D63），节点列表与详情、重启节点进程（D27、D61）、删除节点（D26）、显示直连管理地址（D22）、容量覆盖值（D33）、
// 手动同步设置（提交 7，见 cluster_sync.go）与查看节点时转发的目标和审计（提交 8，转发本身见 api/cluster_nodeview.go）。
//
// 重启与删除是后台操作（接口回 202）：与装机、重试共用节点的操作锁（D27，同时只有一个；锁着时 409 cluster_node_busy），进度在节点行的
// op 与 cluster 事件里。分发器命令经轮询协程连着的那条连接执行（没有时另建一条，用完关闭）。显示直连管理地址的回答带完整的节点管理
// 令牌（D22，唯一的例外）：只在这个回答里出现，写审计 node.reveal-admin，不写日志、不发事件。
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
	// errClusterFleetUnavailable 为节点管理还没有启动完或正在停止（热开启、热关闭主控模式的一瞬间）：添加、重试、重启、删除与改容量
	// 预约不到（begin）
	errClusterFleetUnavailable = &adminOperationError{status: http.StatusServiceUnavailable, code: "cluster_fleet_unavailable",
		message: "集群：节点管理正在启动或停止，稍后再试"}
	// errClusterNodeNotReady 为显示直连管理地址时还没有读到节点的管理令牌（装机的 read-admin-token 还没做完）
	errClusterNodeNotReady = &adminOperationError{status: http.StatusConflict, code: "cluster_node_not_ready",
		message: "节点还没有装好（读不到管理令牌）"}
	// errClusterRestartNotReady 为重启时节点上还没有分发器（root 装机脚本没有跑完）：与上一个同码，说明不同
	errClusterRestartNotReady = &adminOperationError{status: http.StatusConflict, code: "cluster_node_not_ready",
		message: "节点还没有装好（root 装机脚本没有跑完），不能重启"}
	// errClusterRestartIncompatible 为重启时节点拒绝了状态查询（协议主版本不同）：看不出节点进程重启了没有
	errClusterRestartIncompatible = &adminOperationError{status: http.StatusConflict, code: "cluster_node_not_ready",
		message: "节点的协议主版本与主控不同（拒绝了状态查询），看不出重启的结果，不能重启"}
	// errClusterRestartNoSecrets 为重启时节点的秘密文件读不出来：没有节点令牌就查询不了状态，看不出节点进程重启了没有
	errClusterRestartNoSecrets = &adminOperationError{status: http.StatusConflict, code: "cluster_node_not_ready",
		message: "节点的秘密文件读不出来，查询不了节点的状态，不能重启"}
	// errClusterNodeHasAccounts 为删除时节点上还有账户（归属表里属于它的记录、状态里的账户数或暂存里的账户，D26）
	errClusterNodeHasAccounts = &adminOperationError{status: http.StatusConflict, code: "cluster_node_has_accounts",
		message: "节点上还有账户，C3 只能删除没有账户的节点"}
	// errClusterNodeAccountsUnknown 为删除默认要清掉节点上的数据（wipe 删 auth/），而还没有查到节点上的账户数（没有状态，或节点读不出
	// 号池）：不当作 0（D26）。这一个为轮询协程在查询、等得到状态的节点
	errClusterNodeAccountsUnknown = &adminOperationError{status: http.StatusConflict, code: "cluster_node_accounts_unknown",
		message: "还没有查到节点上的账户数，删除会清掉节点上的数据：等节点回答了状态再删，或带 ?wipe=0 保留节点上的数据"}
	// errClusterAccountsUnknownDeleting 等四个与上一个同码，为主控查询不了节点的状态、等不来账户数（说明写出原因，只给 ?wipe=0 与
	// ?force=1）：记录停在删除中（不起轮询协程）、root 装机脚本没有跑完（节点进程不会回答）、节点因协议主版本不同拒绝状态查询、秘密文件
	// 读不出来
	errClusterAccountsUnknownDeleting     = clusterAccountsUnknownError("上次没有删完，记录停在删除中")
	errClusterAccountsUnknownNoSetup      = clusterAccountsUnknownError("root 装机脚本没有跑完")
	errClusterAccountsUnknownIncompatible = clusterAccountsUnknownError("节点的协议主版本与主控不同")
	errClusterAccountsUnknownNoSecrets    = clusterAccountsUnknownError("节点的秘密文件读不出来")
	// errClusterCapacityRange 为容量覆盖值不在 0 到 512
	errClusterCapacityRange = clusterNodeInputError(fmt.Errorf("容量覆盖值必须是 0 到 %d 的整数（0 为按公式）", cluster.MaxCapacityOverride))
)

// clusterNodeInputError 返回 400 cluster_node_input（err 只写字段与规则，不回显取值）
func clusterNodeInputError(err error) error {
	return &adminOperationError{status: http.StatusBadRequest, code: "cluster_node_input", message: err.Error()}
}

// clusterAccountsUnknownError 返回 409 cluster_node_accounts_unknown：主控查询不了节点的状态（reason 为原因），查不到账户数
func clusterAccountsUnknownError(reason string) *adminOperationError {
	return &adminOperationError{status: http.StatusConflict, code: "cluster_node_accounts_unknown",
		message: "主控查询不了这台节点的状态（" + reason + "），查不到账户数，删除会清掉节点上的数据：带 ?wipe=0 保留节点上的数据，" +
			"或带 ?force=1 只删本机"}
}

// clusterNodeExistsError 返回 409 cluster_node_exists（这台服务器已经添加过）
func clusterNodeExistsError(name string) error {
	return &adminOperationError{status: http.StatusConflict, code: "cluster_node_exists", message: "这台服务器已经添加过（" + name + "）"}
}

// clusterNodeBusyError 返回 409 cluster_node_busy（节点上有别的长操作在跑，D27）：op 为占着操作锁的操作（fleetNode.busyOp；不知道时为
// nil，说明写“进行别的操作”）
func clusterNodeBusyError(name string, op *clusterNodeOp) error {
	doing := "进行别的操作"
	if op != nil {
		switch op.name {
		case clusterOpProvision:
			doing = "装机"
		case clusterOpRestart:
			doing = "重启"
		case clusterOpDelete:
			doing = "删除"
		case clusterOpSync:
			doing = "同步设置"
		case clusterOpAdminToken:
			doing = "重新读取管理令牌"
		}
	}
	return &adminOperationError{status: http.StatusConflict, code: "cluster_node_busy",
		message: "集群：节点 " + name + " 正在" + doing + "，稍后再试"}
}

// clusterNodeUnreachableText 为连不上节点的说明（手动同步的结果与查看节点的 503）
func clusterNodeUnreachableText(name string) string {
	return "集群：节点 " + name + " 现在连不上"
}

// clusterNodeUnreachableError 返回 503 cluster_node_unreachable（reason 不为空时写在说明后面）
func clusterNodeUnreachableError(name, reason string) error {
	message := clusterNodeUnreachableText(name)
	if reason != "" {
		message += "：" + reason
	}
	return &adminOperationError{status: http.StatusServiceUnavailable, code: clusterNodeUnreachableCode, message: message}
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
		return api.ClusterAddNodeResult{}, clusterNodeBusyError(plan.name, node.busyOp())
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
		return clusterNodeBusyError(record.Name, node.busyOp())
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

// ClusterNodes 返回服务器页的节点列表（api.ClusterFleet）
func (service clusterAdminService) ClusterNodes(context.Context) (api.ClusterNodesDTO, error) {
	f, err := service.fleet()
	if err != nil {
		return api.ClusterNodesDTO{}, err
	}
	return f.nodesDTO(), nil
}

// ClusterNode 返回一台节点的详情（api.ClusterFleet）
func (service clusterAdminService) ClusterNode(_ context.Context, id string) (api.ClusterNodeDetail, error) {
	f, err := service.fleet()
	if err != nil {
		return api.ClusterNodeDetail{}, err
	}
	return f.nodeDetail(id)
}

// ClusterRestartNode 重启节点进程（api.ClusterFleet；后台操作）
func (service clusterAdminService) ClusterRestartNode(ctx context.Context, id string, meta api.ClusterRequestMeta) error {
	f, err := service.fleet()
	if err != nil {
		return err
	}
	return f.restartNode(ctx, id, meta)
}

// ClusterDeleteNode 删除节点（api.ClusterFleet；后台操作）
func (service clusterAdminService) ClusterDeleteNode(ctx context.Context, id string, options api.ClusterDeleteOptions,
	meta api.ClusterRequestMeta) error {
	f, err := service.fleet()
	if err != nil {
		return err
	}
	return f.deleteNode(ctx, id, options, meta)
}

// ClusterRevealAdmin 返回节点的直连管理地址（api.ClusterFleet）
func (service clusterAdminService) ClusterRevealAdmin(_ context.Context, id string, meta api.ClusterRequestMeta) (api.ClusterRevealResult, error) {
	f, err := service.fleet()
	if err != nil {
		return api.ClusterRevealResult{}, err
	}
	return f.revealAdmin(id, meta)
}

// ClusterSetCapacity 改节点的容量覆盖值（api.ClusterFleet）
func (service clusterAdminService) ClusterSetCapacity(ctx context.Context, id string, override int,
	meta api.ClusterRequestMeta) (api.ClusterNodeRow, error) {
	f, err := service.fleet()
	if err != nil {
		return api.ClusterNodeRow{}, err
	}
	return f.setCapacity(ctx, id, override, meta)
}

// ClusterSyncSettings 把主控的设置同步到全部节点（api.ClusterFleet；同步进行，见 cluster_sync.go 的 syncManual）
func (service clusterAdminService) ClusterSyncSettings(ctx context.Context, meta api.ClusterRequestMeta) (api.ClusterSyncResult, error) {
	f, err := service.fleet()
	if err != nil {
		return api.ClusterSyncResult{}, err
	}
	return f.syncManual(ctx, meta)
}

// ClusterNodeViewTarget 返回查看节点时转发的目标（api.ClusterFleet，见 nodeViewTarget）
func (service clusterAdminService) ClusterNodeViewTarget(id string) (api.ClusterNodeTarget, error) {
	f, err := service.fleet()
	if err != nil {
		return api.ClusterNodeTarget{}, err
	}
	return f.nodeViewTarget(id)
}

// ClusterNodeViewAuditor 返回写查看节点审计的函数（api.ClusterFleet，见 auditNodeView）：记的是此刻的节点管理，请求处理期间关闭了主控
// 模式时照样写（审计日志只按路径追加，节点管理停下之后也能写）
func (service clusterAdminService) ClusterNodeViewAuditor() (func(api.ClusterNodeViewEntry, api.ClusterRequestMeta), error) {
	f, err := service.fleet()
	if err != nil {
		return nil, err
	}
	return f.auditNodeView, nil
}

// 节点列表里由装机进度推出的告警（其余告警由轮询协程算，见 cluster_poll.go）
const (
	clusterAlertControllerWarning      = "controller_warning"
	clusterAlertEnvParity              = "env_parity"
	clusterAlertOtherControllerRemoved = "other_controller_removed"
)

// clusterOtherControllerNote 为 root 装机脚本删掉其他主控的密钥时那一条说明的开头（D51，见 root-setup.sh.tmpl）
const clusterOtherControllerNote = "已删除其他主控的密钥"

// 装机概况的状态（api.ClusterProvisionSummary.State）
const (
	clusterProvisionPending = "pending"
	clusterProvisionRunning = "running"
	clusterProvisionFailed  = "failed"
	clusterProvisionDone    = "done"
)

// nodesDTO 返回服务器页的节点列表：“本机”一行（主控的机器指标、本机号池的计数与按公式算的本机容量，只作参考）、各节点一行（按添加的
// 时刻，再按节点 ID）、告警（主控的提示加各节点的告警）与主控公钥。只读：不建目录、不改任何文件
func (f *clusterFleet) nodesDTO() api.ClusterNodesDTO {
	now := f.now()
	settings := f.currentSettings()
	local := f.localSnapshot()
	capacity, _ := nodeCapacity(cluster.NodeRecord{}, local.Host, settings.capacity)
	dto := api.ClusterNodesDTO{
		Controller: api.ClusterControllerRow{
			ControllerID: f.controller.controllerID(), Version: nodeVersion(), HostStats: local.Host, Accounts: local.Accounts,
			Workers: local.Workers, Capacity: capacity,
		},
		Nodes: []api.ClusterNodeRow{}, Alerts: []api.ClusterAlert{},
	}
	for _, warning := range f.controller.summary().Warnings {
		dto.Alerts = append(dto.Alerts, api.ClusterAlert{Code: clusterAlertControllerWarning, Message: warning})
	}
	records := f.controller.nodeRecords()
	ids := sortedRecordIDs(records)
	slices.SortStableFunc(ids, func(a, b string) int { return records[a].AddedAt.Compare(records[b].AddedAt) })
	for _, id := range ids {
		progress := f.readProgress(id)
		row := f.nodeRow(id, records[id], progress, settings, now)
		dto.Nodes = append(dto.Nodes, row)
		dto.Alerts = append(dto.Alerts, row.Alerts...)
	}
	dto.PublicKey, dto.Fingerprint = f.publicKey()
	return dto
}

// nodeDetail 返回一台节点的详情（没有这个节点时 404 cluster_node_unknown）
func (f *clusterFleet) nodeDetail(id string) (api.ClusterNodeDetail, error) {
	record, ok := f.controller.nodeRecord(id)
	if !ok {
		return api.ClusterNodeDetail{}, errClusterNodeUnknown
	}
	progress := f.readProgress(id)
	row := f.nodeRow(id, record, progress, f.currentSettings(), f.now())
	detail := api.ClusterNodeDetail{
		ClusterNodeRow: row, Provision: api.ClusterProvisionDetail{ClusterProvisionSummary: row.Provision, Steps: []api.ClusterProvisionStep{}},
		Parity: []string{}, LoginUser: record.LoginUser, AddedAt: record.AddedAt, RestrictFrom: record.RestrictFrom,
		FingerprintVerified: record.FingerprintVerified,
	}
	if node, ok := f.lookup(id); ok {
		detail.LastSync = node.syncNodeDTO()
	}
	if progress != nil {
		detail.Provision.Updated = progress.Updated
		for _, step := range progress.Steps {
			detail.Provision.Steps = append(detail.Provision.Steps, api.ClusterProvisionStep{
				Name: step.Name, State: step.State, Category: step.Category, Error: step.Error, Started: step.Started,
				Finished: step.Finished, Output: slices.Clone(step.Output), Warnings: slices.Clone(step.Warnings), Note: step.Note,
				NeedRoot: step.NeedRoot,
			})
			if step.Name == fleet.StepEnvParity {
				detail.Parity = append(detail.Parity, step.Warnings...)
			}
		}
	}
	if record.Arch != "" {
		detail.Preflight = &api.ClusterPreflightSummary{
			Arch: record.Arch, OS: record.OS, GLIBC: record.GLIBC, CPUs: record.CPUs, MemTotalMB: record.MemTotalMB,
			AuthorizedKeys: record.AuthorizedKeys, ControllerIP: record.ControllerIP,
		}
	}
	return detail, nil
}

// readProgress 读节点的装机进度（没有或读不出来时为 nil）
func (f *clusterFleet) readProgress(id string) *fleet.Progress {
	progress, exists, err := fleet.ReadProgress(f.provisionPath(id))
	if err != nil || !exists {
		return nil
	}
	return &progress
}

// nodeRow 返回节点的一行：记录里的地址与选项、轮询协程最近的状态（机器指标、账户与 Worker 计数、往返时间、时钟偏差、回显的 nice、
// 端口变化条数）、派生状态、版本、容量、最近的操作、装机概况与告警（轮询协程算的，加上装机进度推出的环境比对与删掉其他主控密钥的
// 提示，与没有核对指纹的提示：还没有轮询协程的节点也有）。不含任何秘密
func (f *clusterFleet) nodeRow(id string, record cluster.NodeRecord, progress *fleet.Progress, settings clusterFleetSettings,
	now time.Time) api.ClusterNodeRow {
	var snapshot clusterNodeSnapshot
	var op *clusterNodeOp
	if node, ok := f.lookup(id); ok {
		snapshot = node.live.snapshot()
		op = node.opState.Load()
	}
	row := api.ClusterNodeRow{
		ID: id, Name: record.Name, Host: record.Host, SSHPort: record.SSHPort, InstallDir: record.InstallDir, NodePort: record.NodePort,
		KeyType: record.KeyType, Fingerprint: record.Fingerprint, CapacityOverride: record.CapacityOverride, AutoAssign: record.AutoAssign,
		PortReports: snapshot.PortReports, LastError: snapshot.LastError, Alerts: []api.ClusterAlert{},
		RestartRequired: snapshot.RestartRequired,
	}
	row.State = clusterRowState(record, snapshot.State, now)
	if status := snapshot.Status; status != nil {
		row.HostStats, row.Accounts, row.Workers, row.BrowserNice = status.Host, status.Accounts, status.Workers, status.BrowserNice
		// 节点没有报 sha256、或还没有下发过程序时无从比较，不算不同（与 L42 和告警 version_mismatch 的规则相同）
		version := &api.ClusterNodeVersion{
			SHA256: status.Version.SHA256, Revision: status.Version.Revision, Modified: status.Version.Modified,
			ShippedSHA256: record.BinarySHA256,
			Match:         status.Version.SHA256 == "" || record.BinarySHA256 == "" || status.Version.SHA256 == record.BinarySHA256,
		}
		if record.BinarySHA256 != "" {
			own := f.ownSHA256()
			version.ControllerNewer = own != "" && own != record.BinarySHA256
		}
		row.Version = version
		rtt := int(snapshot.RTT / time.Millisecond)
		row.RTTMS = &rtt
	}
	if snapshot.HasSkew {
		skew := int(snapshot.Skew / time.Millisecond)
		row.ClockSkewMS = &skew
	}
	row.Capacity, _ = nodeCapacity(record, row.HostStats, settings.capacity)
	if op != nil {
		row.Op = &api.ClusterNodeOp{Name: op.name, State: op.state, Error: op.err, Started: op.started}
	}
	row.Provision = clusterProvisionSummary(progress, op, row.State)

	alerts := slices.Clone(snapshot.Alerts)
	add := func(code, message string) {
		if !slices.ContainsFunc(alerts, func(alert clusterNodeAlert) bool { return alert.Code == code }) {
			alerts = append(alerts, clusterNodeAlert{Code: code, Message: message})
		}
	}
	if !record.FingerprintVerified {
		add(clusterAlertFingerprintUnverify, "添加时没有核对主机密钥的指纹")
	}
	if progress != nil {
		for _, step := range progress.Steps {
			switch step.Name {
			case fleet.StepEnvParity:
				if len(step.Warnings) > 0 {
					add(clusterAlertEnvParity, fmt.Sprintf("装机时节点与主控的环境有 %d 处不同（见节点详情）", len(step.Warnings)))
				}
			case fleet.StepRootSetup:
				for _, warning := range step.Warnings {
					if strings.HasPrefix(warning, clusterOtherControllerNote) {
						add(clusterAlertOtherControllerRemoved, warning)
					}
				}
			}
		}
	}
	slices.SortStableFunc(alerts, func(a, b clusterNodeAlert) int { return strings.Compare(a.Code, b.Code) })
	for _, alert := range alerts {
		row.Alerts = append(row.Alerts, api.ClusterAlert{Code: alert.Code, Node: id, Message: alert.Message})
	}
	return row
}

// clusterRowState 返回节点行的派生状态：记录为删除中、装机中时按记录（与 DeriveNodeState 的第一条相同，轮询协程还没有重新算时也
// 不落后）；其余按轮询协程算的（重启中也由它算：开始重启时叫醒了它），还没有算过时按记录推（没有状态：装机失败或连接中）
func clusterRowState(record cluster.NodeRecord, polled string, now time.Time) string {
	switch {
	case record.State == cluster.NodeRecordDeleting:
		return cluster.NodeStateDeleting
	case record.State == cluster.NodeRecordProvisioning:
		return cluster.NodeStateProvisioning
	case polled != "":
		return polled
	}
	return cluster.DeriveNodeState(cluster.NodeStateInput{Record: record.State, Now: now})
}

// clusterProvisionSummary 返回装机概况：装机操作在跑时为 running（Step 为在跑的那一步），有失败的步骤时为 failed，16 步都完成或跳过
// 时为 done，其余（还没有 provision.json、或停在中间）为 pending。NeedRoot 为重试要输入密码：失败的步骤要用 root，或派生状态为主机
// 密钥变了、主控密钥被拒绝（重新授权，D63）
func clusterProvisionSummary(progress *fleet.Progress, op *clusterNodeOp, state string) api.ClusterProvisionSummary {
	summary := api.ClusterProvisionSummary{State: clusterProvisionPending}
	running := op != nil && op.name == clusterOpProvision && op.state == clusterOpRunning
	if progress != nil {
		for _, step := range progress.Steps {
			if step.State == fleet.StepRunning {
				summary.Step = step.Name
			}
		}
		if _, failed, ok := progress.FirstFailed(); ok {
			summary.FailedStep, summary.NeedRoot = failed.Name, failed.NeedRoot
		}
		if !slices.ContainsFunc(progress.Steps, func(step fleet.Step) bool {
			return step.State != fleet.StepDone && step.State != fleet.StepSkipped
		}) {
			summary.State = clusterProvisionDone
		}
	}
	switch {
	case running:
		summary.State = clusterProvisionRunning
	case summary.FailedStep != "":
		summary.State = clusterProvisionFailed
	}
	if state == cluster.NodeStateHostKeyChanged || state == cluster.NodeStateKeyRefused {
		summary.NeedRoot = true
	}
	return summary
}

// publicKey 返回主控公钥行与指纹（只读 secrets/controller_ed25519.pub：不建目录、不改权限；还没有或读不出来时为空）
func (f *clusterFleet) publicKey() (line, fingerprint string) {
	line, fingerprint, ok, err := fleet.ReadControllerPublic(filepath.Join(f.dir, clusterSecretsDir))
	if err != nil || !ok {
		return "", ""
	}
	return line, fingerprint
}

// nodeAccounts 判断节点上还有没有账户（D26）：归属表里有属于它的记录、最近的状态里账户数大于 0，或暂存里有账户时 holds 为真；known 为
// 查到了节点上的账户数（holds 为真，或最近的状态里有账户数）。没有状态（轮询协程刚开始：主控刚启动、刚补上，或重新确认指纹、重新授权
// 之后；节点进程没有回答过、协议不兼容、没有轮询协程）或状态里没有账户数（节点读不出号池）时 known 为假：不当作 0
func (f *clusterFleet) nodeAccounts(id string) (holds, known bool) {
	if f.controller.nodeHoldsAccounts(id) {
		return true, true
	}
	node, ok := f.lookup(id)
	if !ok {
		return false, false
	}
	status := node.live.snapshot().Status
	if status == nil {
		return false, false
	}
	if status.Accounts != nil && status.Accounts.Total > 0 || len(status.Staged) > 0 {
		return true, true
	}
	return false, status.Accounts != nil
}

// lockNodeOp 拿节点的操作锁（D27，重启与删除用）：没有这个节点时 404 cluster_node_unknown，锁着时 409 cluster_node_busy。拿到锁之后
// 重新读记录（读记录与拿锁之间装机可能刚写完 key_installed、状态等并放了锁：之后的判断与后台操作都按锁里读到的），这时记录不在了也
// 404。成功时由调用方放锁
func (f *clusterFleet) lockNodeOp(id string) (*fleetNode, cluster.NodeRecord, error) {
	record, ok := f.controller.nodeRecord(id)
	if !ok {
		return nil, cluster.NodeRecord{}, errClusterNodeUnknown
	}
	node := f.node(id)
	if !node.op.TryLock() {
		return nil, cluster.NodeRecord{}, clusterNodeBusyError(record.Name, node.busyOp())
	}
	if hook := f.opLockHook; hook != nil {
		hook(id)
	}
	if record, ok = f.controller.nodeRecord(id); !ok {
		node.op.Unlock()
		return nil, cluster.NodeRecord{}, errClusterNodeUnknown
	}
	return node, record, nil
}

// ensurePolling 让 root 装机脚本跑完了的节点有轮询协程（重启要靠它看到节点进程重启了，删除要靠它查到节点上的账户数）：主控启动时每台
// 这样的节点都有，本次运行里装机停在 connect 之前的还没有，这里补上（与主控重启之后相同；已经在跑时什么也不做）。秘密还没读时先读：
// 读不出来时返回 errClusterRestartNoSecrets，节点管理正在停止时返回 errClusterFleetUnavailable
func (f *clusterFleet) ensurePolling(node *fleetNode) error {
	if node.secrets.Load() == nil && !f.loadSecrets(node) {
		return errClusterRestartNoSecrets
	}
	if !f.startPolling(node) {
		return errClusterFleetUnavailable
	}
	return nil
}

// opConn 返回重启与删除用的到节点的连接：轮询协程连着时用它的连接（不归调用方关闭），否则另建一条（aistudio、主控密钥、严格的
// known_hosts 与登记的主机密钥算法，连接池只要一条），release 关闭另建的这条
func (f *clusterFleet) opConn(ctx context.Context, node *fleetNode, record cluster.NodeRecord) (conn *fleet.NodeConn, release func(), err error) {
	if shared := node.conn.Load(); shared != nil {
		return shared, func() {}, nil
	}
	key := f.controllerKey()
	if key == nil {
		return nil, nil, errClusterKeyMissing
	}
	callback, err := f.knownHosts.Callback()
	if err != nil {
		return nil, nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, clusterDialTimeout)
	defer cancel()
	conn, err = fleet.Dial(dialCtx, fleet.ConnOptions{
		Addr: clusterRecordAddr(record), User: fleet.DefaultNodeUser, Signer: key.Signer, HostKeys: callback,
		HostKeyAlgorithms: fleet.HostKeyAlgorithmsFor(record.KeyType), NodePort: record.NodePort, Dialer: f.dialer, PoolMin: 1,
	})
	if err != nil {
		return nil, nil, err
	}
	return conn, func() { _ = conn.Close() }, nil
}

// execVerb 在 conn 上执行一个分发器命令，输出（打过码）进 output：退出码不为 0 时返回中文的原因（带输出的最后一行），连接出错时同样
// 返回原因；成功时为空。category 为失败的类别（network 或 dispatcher，审计用）
func (f *clusterFleet) execVerb(ctx context.Context, conn *fleet.NodeConn, verb fleet.Verb, args []string,
	output *fleet.OutputBuffer) (reason, category string) {
	exit, err := conn.Exec(ctx, verb, args, nil, output, output.NewStream())
	_ = output.Close()
	if err != nil {
		return fmt.Sprintf("分发器命令 %s 失败：%s", verb, clusterErrorText(err, f.roots()...)), fleet.CategoryNetwork
	}
	if exit != 0 {
		reason := fmt.Sprintf("分发器命令 %s 失败（退出码 %d）", verb, exit)
		if lines := output.Lines(); len(lines) > 0 {
			reason += "：" + cluster.CutChars(strings.TrimSpace(lines[len(lines)-1]), 300)
		}
		return reason, fleet.CategoryDispatcher
	}
	return "", ""
}

// restartNode 重启节点进程（D27、D61）：预约节点管理（503 cluster_fleet_unavailable）→ 节点（404）→ 操作锁（409 cluster_node_busy；
// 之后按锁里重新读的记录判断）→ 记录为删除中（上次删到一半时主控退出）时 409 cluster_node_busy → 节点上要有分发器（root 装机脚本跑完了、
// 选定了节点端口）、状态查询看得出重启（节点没有因协议不兼容拒绝状态查询、秘密读得出来），否则 409 cluster_node_not_ready → 还没有轮询
// 协程时补上（ensurePolling：重启完成只能由状态查询看到）→ 记下重启操作（派生状态为重启中，期间不计失败、不写 L36、L37）→ cluster
// 事件 → 后台执行（runRestart）→ 回答 202。拒绝时放开操作锁
func (f *clusterFleet) restartNode(parent context.Context, id string, meta api.ClusterRequestMeta) error {
	_, done, ok := f.begin(parent)
	if !ok {
		return errClusterFleetUnavailable
	}
	defer done()
	node, record, err := f.lockNodeOp(id)
	if err != nil {
		return err
	}
	switch {
	case record.State == cluster.NodeRecordDeleting:
		err = clusterNodeBusyError(record.Name, &clusterNodeOp{name: clusterOpDelete})
	case !record.RootSetupDone || record.NodePort == 0:
		err = errClusterRestartNotReady
	case node.live.refused():
		err = errClusterRestartIncompatible
	default:
		err = f.ensurePolling(node)
	}
	if err != nil {
		node.op.Unlock()
		return err
	}
	op := node.beginRestart(f.now())
	f.publishNodeEvent(id, "op")
	if !f.goReserved(func(ctx context.Context) { f.runRestart(ctx, node, op, record, meta) }) {
		node.op.Unlock()
		node.settleOp(op, clusterOpFailed, clusterRestartInterruptedText)
		return errClusterFleetUnavailable
	}
	return nil
}

// refused 判断节点对最近一次状态查询回了 409 proto_mismatch（协议主版本不同，不给状态：看不出节点进程的启动时刻）
func (live *clusterNodeLive) refused() bool {
	live.mu.Lock()
	defer live.mu.Unlock()
	return live.protoRefused
}

// clusterRestartInterruptedText 为重启操作被中断（关闭了主控模式或主控退出）时的原因
const clusterRestartInterruptedText = "重启被中断（关闭了主控模式或主控退出）"

// runRestart 为重启操作（后台）：经分发器执行 restart（start.sh 在节点上自己的会话里跑完，D25），之后等状态查询看到节点进程的启动时刻
// 前移（cluster.Restarted，D61；从操作开始算至多 10 分钟）。成功时写 L47、审计 node.restart ok；失败（命令失败、超时、被中断）时审计
// node.restart error <类别>，原因记进操作。收尾顺序与装机相同：日志与审计 → 放开操作锁 → 操作记为结束 → cluster 事件
func (f *clusterFleet) runRestart(ctx context.Context, node *fleetNode, op *clusterNodeOp, record cluster.NodeRecord,
	meta api.ClusterRequestMeta) {
	reason, category := "", ""
	conn, release, err := f.opConn(ctx, node, record)
	if err != nil {
		reason, category = "连不上节点："+clusterErrorText(err, f.roots()...), fleet.CategoryNetwork
	} else {
		output := fleet.NewOutputBuffer(f.newRedactor(nil, node.secrets.Load()))
		reason, category = f.execVerb(ctx, conn, fleet.VerbRestart, nil, output)
		release()
	}
	switch {
	case reason != "" && ctx.Err() != nil:
		reason, category = clusterRestartInterruptedText, fleet.CategoryInterrupted
	case reason == "":
		timer := time.NewTimer(max(op.started.Add(clusterRestartLimit).Sub(f.now()), 0))
		select {
		case <-op.restarted:
		case <-timer.C:
			reason, category = "10 分钟内没有看到节点进程重启", fleet.CategoryStartTimeout
		case <-ctx.Done():
			reason, category = clusterRestartInterruptedText, fleet.CategoryInterrupted
		}
		timer.Stop()
	}
	if reason == "" {
		f.controller.logLine("INFO", clusterLogNodeRestarted(record.Name))
		f.auditRequest(meta, "node.restart", node.id, "", fleet.Entry{})
		node.op.Unlock()
		node.settleOp(op, clusterOpDone, "")
	} else {
		f.auditRequest(meta, "node.restart", node.id, category, fleet.Entry{})
		node.op.Unlock()
		node.settleOp(op, clusterOpFailed, reason)
	}
	f.publishNodeEvent(node.id, "op")
}

// settleOp 把 op 记为结束（state 为 done 或 failed）：op 还在、或换成了状态查询记下的它的副本（finishRestart：节点进程重启了）时换掉，
// 已经换成别的操作时什么也不做
func (node *fleetNode) settleOp(op *clusterNodeOp, state, errText string) {
	for {
		current := node.opState.Load()
		if current == nil || current != op && (op.restarted == nil || current.restarted != op.restarted) {
			return
		}
		done := *op
		done.state, done.err = state, errText
		if node.opState.CompareAndSwap(current, &done) {
			node.wake()
			return
		}
	}
}

// deleteNode 删除节点（D26）：预约节点管理（503）→ 节点（404）→ 操作锁（409 cluster_node_busy；之后按锁里重新读的记录）→ 节点上还有账户
// 时 409 cluster_node_has_accounts → 要在节点上 wipe（装进了主控密钥、不是 ?wipe=0 与 ?force=1）、安装目录里可能有数据
// （clusterNodeMayHoldData）而还没有查到节点上的账户数时 409 cluster_node_accounts_unknown（查不到不当作 0；说明按等不等得来状态，见
// accountsUnknownError）→ 记下删除操作 → cluster 事件 → 后台执行（runDelete）→ 回答 202。记录已经是删除中（上次没有删完）的可以再删。
// 拒绝时放开操作锁
func (f *clusterFleet) deleteNode(parent context.Context, id string, options api.ClusterDeleteOptions, meta api.ClusterRequestMeta) error {
	_, done, ok := f.begin(parent)
	if !ok {
		return errClusterFleetUnavailable
	}
	defer done()
	node, record, err := f.lockNodeOp(id)
	if err != nil {
		return err
	}
	holds, known := f.nodeAccounts(id)
	switch {
	case holds:
		node.op.Unlock()
		return errClusterNodeHasAccounts
	case !known && record.KeyInstalled && options.Wipe && !options.Force && clusterNodeMayHoldData(record):
		err := f.accountsUnknownError(node, record)
		node.op.Unlock()
		return err
	}
	op := &clusterNodeOp{name: clusterOpDelete, state: clusterOpRunning, started: f.now()}
	node.opState.Store(op)
	f.publishNodeEvent(id, "op")
	if !f.goReserved(func(ctx context.Context) { f.runDelete(ctx, node, op, record, options, meta) }) {
		node.op.Unlock()
		node.finishOp(op, clusterOpFailed, clusterDeleteInterruptedText)
		return errClusterFleetUnavailable
	}
	return nil
}

// clusterNodeMayHoldData 判断节点的安装目录里可能有 wipe 要删的数据（auth/ 等）：本主控下发过程序（节点进程可能跑过、加过账户），或者
// 最近一次预检时安装目录不是不存在或空的（ours：重新添加的旧安装在本主控下发程序之前就可能有 auth/，与上次装机建好目录、写了密钥之后
// 失败的分不出来，一样算；还没有记下时也算）。预检时安装目录不存在或是空的、之后也没有下发程序的节点（root 装机做到一半）上没有数据，
// 查不到账户数也照常删除（规格测试 17a）
func clusterNodeMayHoldData(record cluster.NodeRecord) bool {
	state := record.InstallDirState
	return record.BinarySHA256 != "" || (state != fleet.InstallDirAbsent && state != fleet.InstallDirEmpty)
}

// accountsUnknownError 返回查不到账户数时删除（要 wipe）的 409 cluster_node_accounts_unknown：轮询协程在查询、等得到状态时为
// errClusterNodeAccountsUnknown（等节点回答了状态再删；root 装机脚本跑完了而还没有轮询协程的这时补上）；主控查询不了这台节点的状态时
// 等不来账户数，说明写出原因、只给 ?wipe=0 与 ?force=1：记录停在删除中（不起轮询协程）、root 装机脚本没有跑完（节点进程不会回答）、节点
// 因协议主版本不同拒绝状态查询、秘密文件读不出来。节点管理正在停止时 503
func (f *clusterFleet) accountsUnknownError(node *fleetNode, record cluster.NodeRecord) error {
	switch {
	case record.State == cluster.NodeRecordDeleting:
		return errClusterAccountsUnknownDeleting
	case !record.RootSetupDone:
		return errClusterAccountsUnknownNoSetup
	case node.live.refused():
		return errClusterAccountsUnknownIncompatible
	}
	switch err := f.ensurePolling(node); {
	case errors.Is(err, errClusterRestartNoSecrets):
		return errClusterAccountsUnknownNoSecrets
	case err != nil:
		return err
	}
	return errClusterNodeAccountsUnknown
}

// runDelete 为删除操作（后台）：记录改为删除中 → 主控密钥装进了节点（key_installed，D26）且不是强制删除时在节点上清理：stop、disable、
// wipe（?wipe=0 时不做）、revoke-self <主控 ID>，任何一步失败时记录改回原来的状态（拿到操作锁时读的）、原因记进操作（页面再提供强制
// 删除）→ 本机删除，顺序按 D26：停下这台节点的轮询协程、关闭连接，删掉节点秘密、known_hosts 里这一行与 nodes/<id>/（后两个删不掉的写进
// 摘要的提示），最后从 state.json 删掉记录（记录在时文件一定有人管：主控在这中间退出时留下删除中的记录，?force=1 再删一次就删干净；添加
// 同一个地址在记录删掉之前 409，钉进 known_hosts 的新主机密钥不会被这里删掉）→ L45（强制删除装过密钥的节点为 L46）、审计 node.delete、
// cluster 事件 removed。节点秘密删不掉（里面有节点令牌、API Key 与管理令牌，不能没有记录管着）或记录写不进 state.json 时，记录留在删除中、
// 操作记为失败（要 ?force=1 再删）
func (f *clusterFleet) runDelete(ctx context.Context, node *fleetNode, op *clusterNodeOp, record cluster.NodeRecord,
	options api.ClusterDeleteOptions, meta api.ClusterRequestMeta) {
	id := node.id
	previous := record.State
	_ = f.controller.updateNodeRecord(id, func(current *cluster.NodeRecord) bool {
		if current.State == cluster.NodeRecordDeleting {
			return false
		}
		current.State = cluster.NodeRecordDeleting
		return true
	})
	node.wake()
	fail := func(reason, category string) {
		f.auditRequest(meta, "node.delete", id, category, fleet.Entry{})
		node.op.Unlock()
		node.finishOp(op, clusterOpFailed, reason)
		f.publishNodeEvent(id, "op")
	}
	remote := record.KeyInstalled && !options.Force
	if remote {
		if reason, category := f.remoteCleanup(ctx, node, record, options.Wipe); reason != "" {
			_ = f.controller.updateNodeRecord(id, func(current *cluster.NodeRecord) bool {
				if current.State == previous {
					return false
				}
				current.State = previous
				return true
			})
			fail(reason, category)
			return
		}
	}

	f.stopPolling(node)
	if conn := node.conn.Swap(nil); conn != nil {
		_ = conn.Close()
	}
	if err := removeIfExists(f.secretsPath(id)); err != nil {
		fail("节点秘密删不掉："+clusterErrorText(err, f.dir)+"（记录留在删除中：处理好之后请带 ?force=1 再删一次）", fleet.CategoryInternal)
		return
	}
	var leftovers []string
	if err := f.knownHosts.Remove(clusterRecordAddr(record)); err != nil {
		leftovers = append(leftovers, clusterErrorText(err, f.dir))
	}
	if err := os.RemoveAll(filepath.Dir(f.provisionPath(id))); err != nil {
		leftovers = append(leftovers, clusterErrorText(err, f.dir))
	}
	if len(leftovers) > 0 {
		f.controller.addWarning("集群：删除节点 " + record.Name + " 时本机的文件没有删干净 | 错误=" + strings.Join(leftovers, "；"))
	}
	if err := f.controller.removeNodeRecord(id); err != nil {
		fail("节点记录写不进去："+clusterErrorText(err, f.dir)+"（本机的节点文件已经删了，记录留在删除中：请带 ?force=1 再删一次）",
			fleet.CategoryInternal)
		return
	}
	f.mu.Lock()
	delete(f.nodes, id)
	f.mu.Unlock()
	switch {
	case !record.KeyInstalled:
		f.controller.logLine("INFO", clusterLogNodeDeleted(record.Name, id, clusterDeleteNoKey))
	case options.Force:
		f.controller.logLine("WARN", clusterLogNodeForceDeleted(record.Name, id))
	case options.Wipe:
		f.controller.logLine("INFO", clusterLogNodeDeleted(record.Name, id, clusterDeleteCleaned))
	case record.BinarySHA256 == "":
		f.controller.logLine("INFO", clusterLogNodeDeleted(record.Name, id, clusterDeleteRevokedOnly))
	default:
		f.controller.logLine("INFO", clusterLogNodeDeleted(record.Name, id, clusterDeleteKeptData))
	}
	f.auditRequest(meta, "node.delete", id, "", fleet.Entry{})
	node.op.Unlock()
	node.finishOp(op, clusterOpDone, "")
	f.publishNodeEvent(id, "removed")
}

// clusterDeleteInterruptedText 为删除操作被中断（关闭了主控模式或主控退出）时的原因
const clusterDeleteInterruptedText = "删除被中断（关闭了主控模式或主控退出）"

// remoteCleanup 在节点上清理（删除节点时）：stop、disable、wipe（wipe 为假时不做）、revoke-self <主控 ID>，逐个执行、任何一个失败就停；
// 返回失败的原因与类别（成功时都为空；连接或命令失败时 ctx 已经结束的按被中断）。程序包还没有装上（装机停在 bundle 之前，记录里没有
// 下发的程序：节点上没有本主控的 start.sh，也不会有本主控起的进程与 crontab 里的那一行）时不执行 stop 与 disable，照样撤销主控密钥
func (f *clusterFleet) remoteCleanup(ctx context.Context, node *fleetNode, record cluster.NodeRecord, wipe bool) (reason, category string) {
	conn, release, err := f.opConn(ctx, node, record)
	if err != nil {
		if ctx.Err() != nil {
			return clusterDeleteInterruptedText, fleet.CategoryInterrupted
		}
		return "连不上节点：" + clusterErrorText(err, f.roots()...), fleet.CategoryNetwork
	}
	defer release()
	type command struct {
		verb fleet.Verb
		args []string
	}
	var commands []command
	if record.BinarySHA256 != "" {
		commands = append(commands, command{verb: fleet.VerbStop}, command{verb: fleet.VerbDisable})
	}
	if wipe {
		commands = append(commands, command{verb: fleet.VerbWipe})
	}
	commands = append(commands, command{verb: fleet.VerbRevokeSelf, args: []string{f.controller.controllerID()}})
	redactor := f.newRedactor(nil, node.secrets.Load())
	for _, step := range commands {
		if reason, category := f.execVerb(ctx, conn, step.verb, step.args, fleet.NewOutputBuffer(redactor)); reason != "" {
			if ctx.Err() != nil {
				return clusterDeleteInterruptedText, fleet.CategoryInterrupted
			}
			return reason, category
		}
	}
	return "", ""
}

// clusterRevealLocalPortBase 为直连管理地址的本机端口：20000 + 节点端口 % 10000（D22；节点端口 2048 → 22048）
const clusterRevealLocalPortBase = 20000

// revealAdmin 返回节点的直连管理地址（D22，Q8）：完整的节点管理令牌只在这个回答里出现。地址用节点自己的主机名 <节点 ID>.localhost，
// 浏览器不会把主控的登录 cookie 带给节点；ssh_hint 为以装机的登录用户把本机端口转到节点管理监听的命令。没有这个节点时 404；还没有读到
// 管理令牌（或节点端口）时 409 cluster_node_not_ready；删除中时 409 cluster_node_busy。写审计 node.reveal-admin，不写日志、不发事件
func (f *clusterFleet) revealAdmin(id string, meta api.ClusterRequestMeta) (api.ClusterRevealResult, error) {
	record, ok := f.controller.nodeRecord(id)
	if !ok {
		return api.ClusterRevealResult{}, errClusterNodeUnknown
	}
	if record.State == cluster.NodeRecordDeleting {
		return api.ClusterRevealResult{}, clusterNodeBusyError(record.Name, &clusterNodeOp{name: clusterOpDelete})
	}
	node := f.node(id)
	if node.secrets.Load() == nil {
		f.loadSecrets(node)
	}
	secrets := node.secrets.Load()
	if secrets == nil || secrets.AdminToken() == "" || record.NodePort == 0 {
		return api.ClusterRevealResult{}, errClusterNodeNotReady
	}
	localPort := clusterRevealLocalPortBase + record.NodePort%10000
	result := api.ClusterRevealResult{
		LocalURL: "http://" + id + ".localhost:" + strconv.Itoa(localPort) + "/?admin_token=" + secrets.AdminToken(),
		SSHHint: fmt.Sprintf("ssh -N -L %d:127.0.0.1:%d -p %d %s@%s", localPort, record.NodePort, record.SSHPort, record.LoginUser,
			record.Host),
		LocalPort: localPort,
	}
	f.auditRequest(meta, "node.reveal-admin", id, "", fleet.Entry{})
	return result, nil
}

// setCapacity 改节点的容量覆盖值（D33）：0 到 512（400 cluster_node_input），记进节点记录，审计 node.capacity，叫醒轮询协程重新算告警
// （容量太小），立即同步这台节点的设置（各号池的 Worker 上限按新的容量缩放，requestSync），发 cluster 事件，回答改过的节点行
func (f *clusterFleet) setCapacity(parent context.Context, id string, override int, meta api.ClusterRequestMeta) (api.ClusterNodeRow, error) {
	if override < 0 || override > cluster.MaxCapacityOverride {
		return api.ClusterNodeRow{}, errClusterCapacityRange
	}
	_, done, ok := f.begin(parent)
	if !ok {
		return api.ClusterNodeRow{}, errClusterFleetUnavailable
	}
	defer done()
	record, ok := f.controller.nodeRecord(id)
	if !ok {
		return api.ClusterNodeRow{}, errClusterNodeUnknown
	}
	if record.State == cluster.NodeRecordDeleting {
		return api.ClusterNodeRow{}, clusterNodeBusyError(record.Name, &clusterNodeOp{name: clusterOpDelete})
	}
	err := f.controller.updateNodeRecord(id, func(current *cluster.NodeRecord) bool {
		if current.CapacityOverride == override {
			return false
		}
		current.CapacityOverride = override
		return true
	})
	switch {
	case errors.Is(err, errClusterNodeUnknown):
		return api.ClusterNodeRow{}, err
	case err != nil:
		return api.ClusterNodeRow{}, clusterInternalError("节点记录写不进去：" + clusterErrorText(err, f.dir))
	}
	f.auditRequest(meta, "node.capacity", id, "", fleet.Entry{})
	if node, ok := f.lookup(id); ok {
		node.wake()
	}
	// 新的容量立即同步到这台节点（各号池的 Worker 上限按它缩放，D33、D48）：装机中、没有连着的节点在 connect 或重新连上时同步
	f.requestSync(id, clusterSyncReasonCapacity)
	f.publishNodeEvent(id, "state")
	record, _ = f.controller.nodeRecord(id)
	return f.nodeRow(id, record, f.readProgress(id), f.currentSettings(), f.now()), nil
}

// clusterViewRefreshInterval 为查看节点要求重新读管理令牌的最小间隔（每台）
const clusterViewRefreshInterval = time.Minute

// nodeViewTarget 返回查看节点 id 时转发的目标（D29）：没有这个节点 404 cluster_node_unknown。其余不能转发的都是 503
// cluster_node_unreachable，说明写出原因：记录不是就绪、也不是做完了 connect 一步的装机失败（装机中、删除中、还没有连上过）；轮询协程
// 没有连着，或连接都断了（只有控制连接在重连、连接池还在时照常）；最近的状态核对不了节点 ID（nodeIdentityProblem，与设置同步相同：节点
// 端口上回答的不一定是这台节点，管理令牌不能发过去）；失联（90 秒没有成功回答过状态查询：网络断了时连接池的连接要过一阵才发现）；还没有
// 读到节点的管理令牌。目标的 Lost 在这台节点之后失联时关闭（轮询协程的 evaluate），进行中的转发随之中断
func (f *clusterFleet) nodeViewTarget(id string) (api.ClusterNodeTarget, error) {
	record, ok := f.controller.nodeRecord(id)
	if !ok {
		return api.ClusterNodeTarget{}, errClusterNodeUnknown
	}
	fail := func(reason string) (api.ClusterNodeTarget, error) {
		return api.ClusterNodeTarget{}, clusterNodeUnreachableError(record.Name, reason)
	}
	switch record.State {
	case cluster.NodeRecordReady:
	case cluster.NodeRecordProvisionFailed:
		if progress := f.readProgress(id); progress == nil ||
			progress.Steps[provisionStepIndex(fleet.StepConnect)].State != fleet.StepDone {
			return fail("装机没有完成，还没有连上过节点")
		}
	case cluster.NodeRecordDeleting:
		return fail("正在删除")
	default:
		return fail("正在装机")
	}
	node, ok := f.lookup(id)
	if !ok {
		return fail("")
	}
	transport := node.transport.Load()
	if transport == nil {
		return fail("")
	}
	if health := transport.conn.Health(); !health.Connected && health.PoolSize == 0 {
		return fail("")
	}
	if problem := nodeIdentityProblem(node); problem != "" {
		return fail(problem)
	}
	if !nodeHasAdminToken(node) {
		return fail(clusterSyncNoAdminTokenText)
	}
	// 判断失联与取 Lost 在同一次加锁里：之后失联时关闭的一定是这一个
	live := &node.live
	live.mu.Lock()
	silence, lost := live.unansweredLocked(f.now())
	if !lost && live.viewLost == nil {
		live.viewLost = make(chan struct{})
	}
	viewLost := live.viewLost
	live.mu.Unlock()
	if lost {
		return fail(fmt.Sprintf("已 %d 秒没有回应", int(silence/time.Second)))
	}
	token := node.secrets.Load().AdminToken()
	return api.ClusterNodeTarget{
		Name:       record.Name,
		BaseURL:    &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(record.NodePort))},
		Transport:  transport.conn,
		AdminToken: token,
		Lost:       viewLost,
		OnAuthFailure: func() {
			f.scheduleTokenRefresh(node, record, token)
		},
	}, nil
}

// scheduleTokenRefresh 在后台经分发器重新读一次节点的管理令牌（查看节点时节点回了 401、403；refreshAdminToken：校验之后存进节点秘密，
// 至多 30 秒）。不阻塞，每台同时只有一次、每分钟至多读一次（从真的开始读算起：操作锁被重启等操作占着、没有读成的不算，下一次查看再试）；
// 被拒的 used 已经不是现在存着的令牌时不用再读（同步或另一个请求刚换过）。读不出来时不写日志：下一次查看照样 502，手动同步的结果写明原因
func (f *clusterFleet) scheduleTokenRefresh(node *fleetNode, record cluster.NodeRecord, used string) {
	node.viewRefreshMu.Lock()
	due := !node.viewRefreshing && (node.viewRefreshAt.IsZero() || f.now().Sub(node.viewRefreshAt) >= clusterViewRefreshInterval)
	if due {
		node.viewRefreshing = true
	}
	node.viewRefreshMu.Unlock()
	if !due {
		return
	}
	finish := func() {
		node.viewRefreshMu.Lock()
		node.viewRefreshing = false
		node.viewRefreshMu.Unlock()
	}
	if !f.goFleet(nil, func(ctx context.Context) {
		defer finish()
		refreshCtx, cancel := context.WithTimeout(ctx, clusterSyncNodeTimeout)
		defer cancel()
		_ = f.refreshAdminToken(refreshCtx, node, record, nil, clusterOpAdminToken, used)
	}) {
		finish()
	}
}

// nodeViewAuditMethods 为审计里照写的方法；请求可以带任意长、任意写法的方法名，别的都写成 OTHER（审计日志有大小上限，不能让请求带来的
// 内容把别的行挤掉）
var nodeViewAuditMethods = []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions,
	http.MethodTrace, http.MethodConnect}

// auditNodeView 写一条查看节点的审计（D39）：动作 nodeview.<方法>，带匹配到的路由模式与回答的状态码；状态码 400 以上、主控自己拒绝或
// 转发失败（带错误码）、请求在回答之前断开（没有状态码）时为 error。方法与节点 ID 是请求带来的：不是常见的方法写成 nodeview.OTHER，
// 节点 ID 写法不对的不写
func (f *clusterFleet) auditNodeView(view api.ClusterNodeViewEntry, meta api.ClusterRequestMeta) {
	method := view.Method
	if !slices.Contains(nodeViewAuditMethods, method) {
		method = "OTHER"
	}
	entry := fleet.Entry{From: meta.From, Via: meta.Via, Action: "nodeview." + method, Result: "ok", Code: view.Code,
		Route: view.Route, Status: view.Status}
	if cluster.ValidNodeID(view.Node) == nil {
		entry.Node = view.Node
	}
	if view.Status == 0 || view.Status >= http.StatusBadRequest || view.Code != "" {
		entry.Result = "error"
	}
	f.appendAudit(entry)
}
