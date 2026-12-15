package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// 主控服务器页的节点接口（C3）：探测主机密钥、添加服务器与重试装机（这一段），列表、详情、重启、删除、显示直连管理地址与容量在之后
// 的提交加上。只在多服务器管理接口另外实现 ClusterFleet 时注册（见 clusterControl），集群模式关闭时与没有这些路由逐字节相同。
// 带 root 或 sudo 密码的请求（添加、重试）由 readClusterSecretBody 读：正文读进一个一次分配好的缓冲，json.Unmarshal 之后立即清零，
// 密码只进 cluster.SecretBytes（§0.9 第 1 项）；处理函数返回之前清掉请求里没有被拿走的密码

// clusterSecretBodyLimit 为带密码的请求正文的上限（64 KiB）
const clusterSecretBodyLimit = 64 << 10

// clusterBadRequestText 为带密码的请求正文读不出或格式不对时的说明（不回显正文：里面可能有密码）
const clusterBadRequestText = "请求格式不对"

// newClusterBodyBuffer 返回读带密码的请求正文用的缓冲（容量一次给够，读的时候不会换底层数组、留下没清零的副本）；只给测试替换，用来
// 拿到缓冲检查是否清零
var newClusterBodyBuffer = func(capacity int) []byte { return make([]byte, 0, capacity) }

// ClusterProbeInput 为 POST /api/cluster/nodes/probe 的请求：节点 SSH 的地址与端口
type ClusterProbeInput struct {
	Host    string `json:"host"`
	SSHPort int    `json:"ssh_port"`
}

// ClusterProbeResult 为探测结果（只做密钥交换，没有发送任何凭据）：ProbeID 在 ExpiresIn 秒内用一次（添加或重新确认指纹）；Known 为
// known_hosts 里已经登记了这把密钥，Changed 为登记了这台却不是这把密钥；KnownNode 为同一地址已登记的节点名称，SameKeyAs 为主机密钥
// 与之相同的另一台节点的名称（同一镜像克隆的机器，D62）
type ClusterProbeResult struct {
	ProbeID     string `json:"probe_id"`
	Addr        string `json:"addr"`
	KeyType     string `json:"key_type"`
	Fingerprint string `json:"fingerprint"`
	Known       bool   `json:"known"`
	Changed     bool   `json:"changed"`
	KnownNode   string `json:"known_node"`
	SameKeyAs   string `json:"same_key_as"`
	ExpiresIn   int    `json:"expires_in"`
}

// ClusterAddNodeInput 为 POST /api/cluster/nodes 的请求（§0.9 第 1、4 项）：ProbeID 与 FingerprintConfirmed 为探测的结果与页面上确认的
// 指纹，ExpectedFingerprint 为从服务商控制台看到的指纹（不填时要勾 FingerprintUnverifiedAck，D63）；Password 为 root 或 sudo 密码
// （只用一次，装机的 verify-key 之后、失败或取消时清零）；ControllerIPChanges 为“主控的公网 IP 会变”（主控密钥不带 from=，D52）。
// 以指针交给 ClusterFleet.ClusterAddNode：密码只有一份，由应用拿走
type ClusterAddNodeInput struct {
	ProbeID                  string              `json:"probe_id"`
	FingerprintConfirmed     string              `json:"fingerprint_confirmed"`
	ExpectedFingerprint      string              `json:"expected_fingerprint"`
	User                     string              `json:"user"`
	Password                 cluster.SecretBytes `json:"password"`
	Name                     string              `json:"name"`
	InstallDir               string              `json:"install_dir"`
	CapacityOverride         int                 `json:"capacity_override"`
	AutoAssign               bool                `json:"auto_assign"`
	DisableRootPasswordLogin bool                `json:"disable_root_password_login"`
	UFWControllerOnly        bool                `json:"ufw_controller_only"`
	PlaintextAck             bool                `json:"plaintext_ack"`
	FingerprintUnverifiedAck bool                `json:"fingerprint_unverified_ack"`
	ControllerIPChanges      bool                `json:"controller_ip_changes"`
}

// ClusterAddNodeResult 为添加与重试的回答（202：装机在后台进行，进度见节点的 cluster 事件）
type ClusterAddNodeResult struct {
	NodeID string `json:"node_id"`
	State  string `json:"state"`
}

// ClusterRetryInput 为 POST /api/cluster/nodes/{id}/provision/retry 的请求：失败的步骤要用 root 密码时带 Password；主机密钥变了的
// 节点重新确认指纹时另带对这台节点地址的 ProbeID、FingerprintConfirmed 与 ExpectedFingerprint（D63）
type ClusterRetryInput struct {
	Password             cluster.SecretBytes `json:"password"`
	ProbeID              string              `json:"probe_id"`
	FingerprintConfirmed string              `json:"fingerprint_confirmed"`
	ExpectedFingerprint  string              `json:"expected_fingerprint"`
	PlaintextAck         bool                `json:"plaintext_ack"`
}

// clusterNodeRoutes 为节点接口（主控、多服务器管理接口实现了 ClusterFleet 时注册）
func clusterNodeRoutes(routes *http.ServeMux, fleet ClusterFleet) {
	routes.HandleFunc("POST /api/cluster/nodes/probe", func(w http.ResponseWriter, r *http.Request) { handleClusterProbe(fleet, w, r) })
	routes.HandleFunc("POST /api/cluster/nodes", func(w http.ResponseWriter, r *http.Request) { handleClusterAddNode(fleet, w, r) })
	routes.HandleFunc("POST /api/cluster/nodes/{id}/provision/retry", func(w http.ResponseWriter, r *http.Request) {
		handleClusterRetryProvision(fleet, w, r)
	})
}

// handleClusterProbe 探测节点的主机密钥（同步；只做密钥交换）
func handleClusterProbe(fleet ClusterFleet, w http.ResponseWriter, r *http.Request) {
	var input ClusterProbeInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := fleet.ClusterProbe(r.Context(), input)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// handleClusterAddNode 添加服务器：正文经 readClusterSecretBody 读，校验与登记之后装机在后台进行，回答 202。应用没有拿走的密码（校验
// 不通过时）在回答之前清零
func handleClusterAddNode(fleet ClusterFleet, w http.ResponseWriter, r *http.Request) {
	var input ClusterAddNodeInput
	defer input.Password.Wipe()
	if !readClusterSecretBody(w, r, &input) {
		return
	}
	result, err := fleet.ClusterAddNode(r.Context(), &input, clusterRequestMeta(r))
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, result)
}

// handleClusterRetryProvision 重试装机或重新授权（D18、D63）：回答 202。这一次不需要的密码（失败的步骤不要 root）在回答之前清零
func handleClusterRetryProvision(fleet ClusterFleet, w http.ResponseWriter, r *http.Request) {
	var input ClusterRetryInput
	defer input.Password.Wipe()
	if !readClusterSecretBody(w, r, &input) {
		return
	}
	id := r.PathValue("id")
	if err := fleet.ClusterRetryProvision(r.Context(), id, &input, clusterRequestMeta(r)); err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ClusterAddNodeResult{NodeID: id, State: cluster.NodeRecordProvisioning})
}

// readClusterSecretBody 读带密码的请求正文（§0.9 第 1 项）：经 http.MaxBytesReader 至多 64 KiB，读进一个一次分配好的缓冲，json.Unmarshal 进 target（密码字段为
// cluster.SecretBytes，自己解码进新的缓冲），之后立即把缓冲清零（不用 decodeJSON：它的读缓冲清不掉）。正文太长、读不出、不是一个
// JSON 值或字段类型不对时回 400 invalid_request（请求格式不对，不回显正文），返回假
func readClusterSecretBody(w http.ResponseWriter, r *http.Request, target any) bool {
	buffer := newClusterBodyBuffer(clusterSecretBodyLimit + 1)
	defer func() { cluster.ZeroBytes(buffer[:cap(buffer)]) }()
	var body io.Reader
	if r.Body != nil {
		body = http.MaxBytesReader(w, r.Body, clusterSecretBodyLimit)
	}
	data, err := readFull(body, buffer[:cap(buffer)])
	if err != nil || len(data) > clusterSecretBodyLimit {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", clusterBadRequestText)
		return false
	}
	if err := json.Unmarshal(data, target); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", clusterBadRequestText)
		return false
	}
	return true
}

// readFull 把 body 读进 buffer（不扩容），返回读到的部分：读满 buffer 时不再读（调用方按长度判断是否超过上限）
func readFull(body io.Reader, buffer []byte) ([]byte, error) {
	if body == nil {
		return buffer[:0], nil
	}
	n := 0
	for n < len(buffer) {
		read, err := body.Read(buffer[n:])
		n += read
		if errors.Is(err, io.EOF) {
			return buffer[:n], nil
		}
		if err != nil {
			return nil, err
		}
	}
	return buffer[:n], nil
}

// clusterFleetMethods 为 ClusterFleet 里节点接口的方法（这一段：探测、添加、重试；之后的提交追加列表、详情、重启、删除、显示直连管理
// 地址与容量）
type clusterFleetMethods interface {
	ClusterProbe(ctx context.Context, input ClusterProbeInput) (ClusterProbeResult, error)
	// ClusterAddNode 拿走 input.Password（应用持有唯一的一份，见 ClusterAddNodeInput）
	ClusterAddNode(ctx context.Context, input *ClusterAddNodeInput, meta ClusterRequestMeta) (ClusterAddNodeResult, error)
	// ClusterRetryProvision 需要密码时拿走 input.Password，不需要时清零
	ClusterRetryProvision(ctx context.Context, id string, input *ClusterRetryInput, meta ClusterRequestMeta) error
}
