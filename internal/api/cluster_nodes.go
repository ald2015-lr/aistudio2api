package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// 主控服务器页的节点接口（C3）：探测主机密钥、添加服务器、重试装机、节点列表与详情、重启节点进程、删除节点、显示直连管理地址、容量
// 覆盖值与把设置同步到全部节点（POST /api/cluster/settings/sync）。只在多服务器管理接口另外实现 ClusterFleet 时注册（见 clusterControl），集群模式关闭时与没有这些路由逐字节相同。
// 带 root 或 sudo 密码的请求（添加、重试）由 readClusterSecretBody 读：正文读进一个一次分配好的缓冲，json.Unmarshal 之后立即清零，
// 密码只进 cluster.SecretBytes（§0.9 第 1 项）；处理函数返回之前清掉请求里没有被拿走的密码。显示直连管理地址的回答带完整的节点管理
// 令牌（D22，唯一的例外）：不缓存（Cache-Control: no-store 与 Pragma: no-cache），由应用写审计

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

// ClusterOpResult 为重启与删除的回答（202：操作在后台进行，进度见节点行的 op 与 cluster 事件）
type ClusterOpResult struct {
	NodeID string `json:"node_id"`
	Op     string `json:"op"`
}

// ClusterDeleteOptions 为 DELETE /api/cluster/nodes/{id} 的查询参数：Wipe 为在节点上删掉账户、运行数据与 .env（?wipe=1，默认），
// Force 为连不上节点、清理失败时只删本机的记录（?force=1，节点上可能还留着主控公钥与数据）
type ClusterDeleteOptions struct {
	Wipe  bool
	Force bool
}

// ClusterRevealResult 为显示直连管理地址的回答（D22）：LocalURL 为 http://<节点 ID>.localhost:<本机端口>/?admin_token=<完整的节点管理
// 令牌>，SSHHint 为把本机端口转到节点管理监听的 ssh -L 命令，LocalPort 为 20000 + 节点端口 % 10000
type ClusterRevealResult struct {
	LocalURL  string `json:"local_url"`
	SSHHint   string `json:"ssh_hint"`
	LocalPort int    `json:"local_port"`
}

// ClusterCapacityInput 为 PUT /api/cluster/nodes/{id}/capacity 的请求：Override 为容量覆盖值（0 到 512，0 为按公式；必填）
type ClusterCapacityInput struct {
	Override *int `json:"override"`
}

// ClusterAlert 为一条告警：Code 为告警代码（页面的中文按它），Node 为节点 ID（主控自己的提示为空），Message 为说明
type ClusterAlert struct {
	Code    string `json:"code"`
	Node    string `json:"node"`
	Message string `json:"message"`
}

// ClusterNodeOp 为节点上最近一次长操作（D27）：Name 为 provision、restart 或 delete，State 为 running、done 或 failed，Error 为失败的
// 原因（打过码、不带绝对路径）
type ClusterNodeOp struct {
	Name    string    `json:"name"`
	State   string    `json:"state"`
	Error   string    `json:"error"`
	Started time.Time `json:"started"`
}

// ClusterNodeVersion 为节点运行的程序（D17）：SHA256、Revision、Modified 为节点报的，ShippedSHA256 为装机时下发的；Match 为两者相同，
// ControllerNewer 为主控自己的程序已经与下发的不同（主控更新过，节点还是装机时的版本：只是提示）
type ClusterNodeVersion struct {
	SHA256          string `json:"sha256"`
	Revision        string `json:"revision"`
	Modified        bool   `json:"modified"`
	ShippedSHA256   string `json:"shipped_sha256"`
	Match           bool   `json:"match"`
	ControllerNewer bool   `json:"controller_newer"`
}

// ClusterProvisionSummary 为节点行里的装机概况：State 为 pending、running、failed 或 done，Step 为正在跑的步骤，FailedStep 为第一个失败
// 的步骤；NeedRoot 为重试要输入 root 或 sudo 密码（失败的步骤要用 root，或主机密钥变了、主控密钥被拒绝要重新授权）
type ClusterProvisionSummary struct {
	State      string `json:"state"`
	Step       string `json:"step"`
	FailedStep string `json:"failed_step"`
	NeedRoot   bool   `json:"need_root"`
}

// ClusterNodeRow 为服务器页的一行节点（没有任何秘密：节点令牌、API Key、管理令牌都不在里面）。State 为派生状态（§0.8）；Version、
// HostStats、Accounts、Workers、RTTMS 在还没有成功的状态查询时为 null；Capacity 为节点的容量（覆盖值优先）；Alerts 没有时为 []
type ClusterNodeRow struct {
	ID               string                  `json:"id"`
	Name             string                  `json:"name"`
	Host             string                  `json:"host"`
	SSHPort          int                     `json:"ssh_port"`
	State            string                  `json:"state"`
	InstallDir       string                  `json:"install_dir"`
	NodePort         int                     `json:"node_port"`
	KeyType          string                  `json:"key_type"`
	Fingerprint      string                  `json:"fingerprint"`
	Version          *ClusterNodeVersion     `json:"version"`
	HostStats        *cluster.HostStats      `json:"host_stats"`
	Accounts         *cluster.AccountCounts  `json:"accounts"`
	Workers          *cluster.WorkerCounts   `json:"workers"`
	Capacity         int                     `json:"capacity"`
	CapacityOverride int                     `json:"capacity_override"`
	RTTMS            *int                    `json:"rtt_ms"`
	ClockSkewMS      *int                    `json:"clock_skew_ms"`
	BrowserNice      *int                    `json:"browser_nice"`
	LastError        string                  `json:"last_error"`
	Provision        ClusterProvisionSummary `json:"provision"`
	Op               *ClusterNodeOp          `json:"op"`
	Alerts           []ClusterAlert          `json:"alerts"`
	AutoAssign       bool                    `json:"auto_assign"`
	PortReports      int                     `json:"port_reports"`
	// RestartRequired 为最近一次设置同步说节点要重启进程才生效、之后节点进程还没有重启过（页面据此提示逐台重启）
	RestartRequired bool `json:"restart_required"`
}

// ClusterControllerRow 为服务器页“本机”一行（D42，只作参考：C3 不改主控自己的上限）：主控的机器指标与本机号池的账户、Worker 计数，
// Capacity 为按公式算的本机容量
type ClusterControllerRow struct {
	ControllerID string                 `json:"controller_id"`
	Version      cluster.NodeVersion    `json:"version"`
	HostStats    *cluster.HostStats     `json:"host_stats"`
	Accounts     *cluster.AccountCounts `json:"accounts"`
	Workers      *cluster.WorkerCounts  `json:"workers"`
	Capacity     int                    `json:"capacity"`
}

// ClusterNodesDTO 为 GET /api/cluster/nodes 的回答：Alerts 为主控的提示（controller_warning）加上各节点的告警；PublicKey 与
// Fingerprint 为主控公钥行与指纹（还没有添加过节点时为空）。列表没有内容时为 []
type ClusterNodesDTO struct {
	Controller  ClusterControllerRow `json:"controller"`
	Nodes       []ClusterNodeRow     `json:"nodes"`
	Alerts      []ClusterAlert       `json:"alerts"`
	PublicKey   string               `json:"public_key"`
	Fingerprint string               `json:"fingerprint"`
}

// ClusterProvisionStep 为装机的一步（provision.json；文字都已打码、不带主控上的绝对路径）
type ClusterProvisionStep struct {
	Name     string    `json:"name"`
	State    string    `json:"state"`
	Category string    `json:"category"`
	Error    string    `json:"error"`
	Started  time.Time `json:"started,omitzero"`
	Finished time.Time `json:"finished,omitzero"`
	Output   []string  `json:"output"`
	Warnings []string  `json:"warnings"`
	Note     string    `json:"note"`
	NeedRoot bool      `json:"need_root"`
}

// ClusterProvisionDetail 为节点详情里的装机进度：概况加 16 步（还没有 provision.json 时 Steps 为 []）
type ClusterProvisionDetail struct {
	ClusterProvisionSummary
	Steps   []ClusterProvisionStep `json:"steps"`
	Updated time.Time              `json:"updated,omitzero"`
}

// ClusterPreflightSummary 为预检读到的节点信息（还没有预检过时整个为 null）。往返时间、时间同步与带宽写在对应步骤的输出与说明里
type ClusterPreflightSummary struct {
	Arch           string `json:"arch"`
	OS             string `json:"os"`
	GLIBC          string `json:"glibc"`
	CPUs           int    `json:"cpus"`
	MemTotalMB     int64  `json:"mem_total_mb"`
	AuthorizedKeys string `json:"authorized_keys"`
	ControllerIP   string `json:"controller_ip"`
}

// ClusterNodeDetail 为 GET /api/cluster/nodes/{id} 的回答：节点行加装机进度（provision 换成带 16 步的详情）、预检信息、环境比对的
// 警告（Parity，没有时为 []）与添加时的选项
type ClusterNodeDetail struct {
	ClusterNodeRow
	Provision           ClusterProvisionDetail   `json:"provision"`
	Preflight           *ClusterPreflightSummary `json:"preflight"`
	Parity              []string                 `json:"parity"`
	LoginUser           string                   `json:"login_user"`
	AddedAt             time.Time                `json:"added_at"`
	RestrictFrom        bool                     `json:"restrict_from"`
	FingerprintVerified bool                     `json:"fingerprint_verified"`
	// LastSync 为这台节点最近一次设置同步的结果（主控这次运行以来还没有同步过时为 null）
	LastSync *ClusterSyncNode `json:"last_sync"`
}

// ClusterSyncNode 为一台节点的设置同步结果（D48）：OK 为同步成功（含不用改的）；RestartRequired 为节点回答要重启进程才生效（节点的
// service_restart_required 或 management_restart_required）；Changed 为改了的设置的键名（只有键名，没有取值；没有改时为 []）；Error 与
// Code 为失败的说明与错误码（cluster_node_unreachable 等；成功时为空）；Reason 为这次同步的起因（save、manual、capacity、connect、
// boot、reconnect）；Time 为同步结束的时刻
type ClusterSyncNode struct {
	ID              string    `json:"id"`
	Name            string    `json:"name"`
	OK              bool      `json:"ok"`
	RestartRequired bool      `json:"restart_required"`
	Changed         []string  `json:"changed"`
	Error           string    `json:"error"`
	Code            string    `json:"code"`
	Reason          string    `json:"reason"`
	Time            time.Time `json:"time"`
}

// ClusterSyncResult 为 POST /api/cluster/settings/sync 的回答：每台节点一项（装机中与删除中的节点不同步、不列出；没有节点时为 []）
type ClusterSyncResult struct {
	Nodes []ClusterSyncNode `json:"nodes"`
}

// clusterNodeRoutes 为节点接口（主控、多服务器管理接口实现了 ClusterFleet 时注册）
func clusterNodeRoutes(routes *http.ServeMux, fleet ClusterFleet) {
	routes.HandleFunc("POST /api/cluster/nodes/probe", func(w http.ResponseWriter, r *http.Request) { handleClusterProbe(fleet, w, r) })
	routes.HandleFunc("POST /api/cluster/nodes", func(w http.ResponseWriter, r *http.Request) { handleClusterAddNode(fleet, w, r) })
	routes.HandleFunc("POST /api/cluster/nodes/{id}/provision/retry", func(w http.ResponseWriter, r *http.Request) {
		handleClusterRetryProvision(fleet, w, r)
	})
	routes.HandleFunc("GET /api/cluster/nodes", func(w http.ResponseWriter, r *http.Request) { handleClusterNodes(fleet, w, r) })
	routes.HandleFunc("GET /api/cluster/nodes/{id}", func(w http.ResponseWriter, r *http.Request) { handleClusterNode(fleet, w, r) })
	routes.HandleFunc("POST /api/cluster/nodes/{id}/restart", func(w http.ResponseWriter, r *http.Request) {
		handleClusterRestartNode(fleet, w, r)
	})
	routes.HandleFunc("DELETE /api/cluster/nodes/{id}", func(w http.ResponseWriter, r *http.Request) { handleClusterDeleteNode(fleet, w, r) })
	routes.HandleFunc("POST /api/cluster/nodes/{id}/reveal-admin", func(w http.ResponseWriter, r *http.Request) {
		handleClusterRevealAdmin(fleet, w, r)
	})
	routes.HandleFunc("PUT /api/cluster/nodes/{id}/capacity", func(w http.ResponseWriter, r *http.Request) {
		handleClusterSetCapacity(fleet, w, r)
	})
	routes.HandleFunc("POST /api/cluster/settings/sync", func(w http.ResponseWriter, r *http.Request) { handleClusterSyncSettings(fleet, w, r) })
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

// handleClusterNodes 返回服务器页的节点列表（列表没有内容时写 []）
func handleClusterNodes(fleet ClusterFleet, w http.ResponseWriter, r *http.Request) {
	nodes, err := fleet.ClusterNodes(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeClusterNodes(nodes))
}

// handleClusterNode 返回一台节点的详情
func handleClusterNode(fleet ClusterFleet, w http.ResponseWriter, r *http.Request) {
	detail, err := fleet.ClusterNode(r.Context(), r.PathValue("id"))
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeClusterNodeDetail(detail))
}

// handleClusterRestartNode 重启节点进程（D27、D61）：回答 202，进度见节点行的 op
func handleClusterRestartNode(fleet ClusterFleet, w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := fleet.ClusterRestartNode(r.Context(), id, clusterRequestMeta(r)); err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ClusterOpResult{NodeID: id, Op: "restart"})
}

// handleClusterDeleteNode 删除节点（D26）：?wipe=0 不删节点上的数据（默认删），?force=1 连不上时只删本机的记录；取值只能是 0、1、false、
// true（其余 400 invalid_request）。回答 202，进度见节点行的 op
func handleClusterDeleteNode(fleet ClusterFleet, w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	wipe, ok := clusterQueryFlag(query.Get("wipe"), true)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "wipe 只能是 0、1、true 或 false")
		return
	}
	force, ok := clusterQueryFlag(query.Get("force"), false)
	if !ok {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "force 只能是 0、1、true 或 false")
		return
	}
	id := r.PathValue("id")
	if err := fleet.ClusterDeleteNode(r.Context(), id, ClusterDeleteOptions{Wipe: wipe, Force: force}, clusterRequestMeta(r)); err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ClusterOpResult{NodeID: id, Op: "delete"})
}

// clusterQueryFlag 读一个 0/1 查询参数：空为 fallback，1、true 为真，0、false 为假，其余不认
func clusterQueryFlag(value string, fallback bool) (bool, bool) {
	switch value {
	case "":
		return fallback, true
	case "1", "true":
		return true, true
	case "0", "false":
		return false, true
	}
	return false, false
}

// handleClusterRevealAdmin 显示节点的直连管理地址（D22）：回答带完整的节点管理令牌，不缓存
func handleClusterRevealAdmin(fleet ClusterFleet, w http.ResponseWriter, r *http.Request) {
	result, err := fleet.ClusterRevealAdmin(r.Context(), r.PathValue("id"), clusterRequestMeta(r))
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, http.StatusOK, result)
}

// handleClusterSetCapacity 改节点的容量覆盖值（D33）：override 必填（0 到 512，范围由应用校验），回答改过的节点行
func handleClusterSetCapacity(fleet ClusterFleet, w http.ResponseWriter, r *http.Request) {
	var input ClusterCapacityInput
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if input.Override == nil {
		writeAdminError(w, http.StatusBadRequest, "cluster_node_input", "容量覆盖值必须是 0 到 512 的整数（0 为按公式）")
		return
	}
	row, err := fleet.ClusterSetCapacity(r.Context(), r.PathValue("id"), *input.Override, clusterRequestMeta(r))
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeClusterNodeRow(row))
}

// handleClusterSyncSettings 把主控的设置同步到全部节点（同步：每台至多 30 秒、各台并行，D27），回答每台节点的结果
func handleClusterSyncSettings(fleet ClusterFleet, w http.ResponseWriter, r *http.Request) {
	result, err := fleet.ClusterSyncSettings(r.Context(), clusterRequestMeta(r))
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, normalizeClusterSyncResult(result))
}

// normalizeClusterSyncResult 让同步结果里没有内容的列表写 []
func normalizeClusterSyncResult(result ClusterSyncResult) ClusterSyncResult {
	if result.Nodes == nil {
		result.Nodes = []ClusterSyncNode{}
	}
	for index := range result.Nodes {
		result.Nodes[index] = normalizeClusterSyncNode(result.Nodes[index])
	}
	return result
}

// normalizeClusterSyncNode 让一台节点的同步结果里改了的键名没有时写 []
func normalizeClusterSyncNode(node ClusterSyncNode) ClusterSyncNode {
	if node.Changed == nil {
		node.Changed = []string{}
	}
	return node
}

// normalizeClusterNodes 让节点列表里没有内容的列表写 []（不为 null）
func normalizeClusterNodes(nodes ClusterNodesDTO) ClusterNodesDTO {
	if nodes.Nodes == nil {
		nodes.Nodes = []ClusterNodeRow{}
	}
	if nodes.Alerts == nil {
		nodes.Alerts = []ClusterAlert{}
	}
	for index := range nodes.Nodes {
		nodes.Nodes[index] = normalizeClusterNodeRow(nodes.Nodes[index])
	}
	return nodes
}

// normalizeClusterNodeRow 让节点行的告警没有时写 []
func normalizeClusterNodeRow(row ClusterNodeRow) ClusterNodeRow {
	if row.Alerts == nil {
		row.Alerts = []ClusterAlert{}
	}
	return row
}

// normalizeClusterNodeDetail 让节点详情里没有内容的列表写 []
func normalizeClusterNodeDetail(detail ClusterNodeDetail) ClusterNodeDetail {
	detail.ClusterNodeRow = normalizeClusterNodeRow(detail.ClusterNodeRow)
	if detail.Parity == nil {
		detail.Parity = []string{}
	}
	if detail.LastSync != nil {
		last := normalizeClusterSyncNode(*detail.LastSync)
		detail.LastSync = &last
	}
	if detail.Provision.Steps == nil {
		detail.Provision.Steps = []ClusterProvisionStep{}
	}
	for index := range detail.Provision.Steps {
		step := &detail.Provision.Steps[index]
		if step.Output == nil {
			step.Output = []string{}
		}
		if step.Warnings == nil {
			step.Warnings = []string{}
		}
	}
	return detail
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

// clusterFleetMethods 为 ClusterFleet 里节点接口的方法
type clusterFleetMethods interface {
	ClusterProbe(ctx context.Context, input ClusterProbeInput) (ClusterProbeResult, error)
	// ClusterAddNode 拿走 input.Password（应用持有唯一的一份，见 ClusterAddNodeInput）
	ClusterAddNode(ctx context.Context, input *ClusterAddNodeInput, meta ClusterRequestMeta) (ClusterAddNodeResult, error)
	// ClusterRetryProvision 需要密码时拿走 input.Password，不需要时清零
	ClusterRetryProvision(ctx context.Context, id string, input *ClusterRetryInput, meta ClusterRequestMeta) error
	ClusterNodes(ctx context.Context) (ClusterNodesDTO, error)
	ClusterNode(ctx context.Context, id string) (ClusterNodeDetail, error)
	// ClusterRestartNode、ClusterDeleteNode 开始一个后台操作（接口回 202）
	ClusterRestartNode(ctx context.Context, id string, meta ClusterRequestMeta) error
	ClusterDeleteNode(ctx context.Context, id string, options ClusterDeleteOptions, meta ClusterRequestMeta) error
	// ClusterRevealAdmin 返回带完整节点管理令牌的直连地址（应用写审计）
	ClusterRevealAdmin(ctx context.Context, id string, meta ClusterRequestMeta) (ClusterRevealResult, error)
	ClusterSetCapacity(ctx context.Context, id string, override int, meta ClusterRequestMeta) (ClusterNodeRow, error)
	// ClusterSyncSettings 把主控的设置同步到全部节点（同步进行，应用写审计 settings.sync）
	ClusterSyncSettings(ctx context.Context, meta ClusterRequestMeta) (ClusterSyncResult, error)
	// ClusterNodeViewTarget 返回查看节点时转发的目标（cluster_nodeview.go）：没有这个节点时 404 cluster_node_unknown，现在连不上时 503
	// cluster_node_unreachable
	ClusterNodeViewTarget(id string) (ClusterNodeTarget, error)
	// ClusterNodeViewAuditor 返回写查看节点审计的函数（nodeview.<方法>；GET 与 HEAD 之外的请求，转发的与拒绝的都写一条）：请求开始时要、
	// 结束时调用，这期间关闭主控模式时照样写得进去。主控模式已经关闭时返回错误
	ClusterNodeViewAuditor() (func(entry ClusterNodeViewEntry, meta ClusterRequestMeta), error)
}
