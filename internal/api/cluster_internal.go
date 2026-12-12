package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
)

// ClusterNodeService 为节点内部接口（/internal/cluster/v1/，主控经本机隧道调用）的实现：节点状态与认领（C2）。迁出、取包与迁入在 C4
type ClusterNodeService interface {
	// ClusterStatus 返回节点状态；probe 为 POST 带的可选正文（写了的主控 ID 与协议版本由节点校验）
	ClusterStatus(ctx context.Context, probe cluster.StatusRequest) (cluster.NodeStatus, error)
	// ClusterClaim 处理认领
	ClusterClaim(ctx context.Context, claim cluster.Claim) (cluster.ClaimResult, error)
}

// ClusterNodeSettingsService 为节点内部接口 node-settings（C3）：ClusterNodeService 的实现另外实现它时才有这个路由
type ClusterNodeSettingsService interface {
	// ClusterNodeSettings 记下主控下发的节点设置（浏览器 nice），返回此刻生效的值；校验不过时返回 400 invalid_request 的错误
	ClusterNodeSettings(ctx context.Context, settings cluster.NodeSettings) (cluster.NodeSettingsResult, error)
}

const (
	// clusterInternalPrefix 为节点内部接口的路径前缀
	clusterInternalPrefix = "/internal/cluster/v1/"
	// ClusterTokenHeader 为节点内部接口带节点令牌的请求头
	ClusterTokenHeader = "X-Cluster-Token"
	// clusterStatusBodyLimit、clusterClaimBodyLimit 与 clusterNodeSettingsBodyLimit 为 status、claim、node-settings 请求正文的上限
	clusterStatusBodyLimit       = 64 << 10
	clusterClaimBodyLimit        = 16 << 20
	clusterNodeSettingsBodyLimit = 64 << 10
)

// ClusterInternalHandler 返回节点内部接口的处理器：每个请求先看来源必须是回环地址（RemoteAddr：节点只经本机隧道被主控访问，纵深防御；
// 不是时 403 cluster_loopback_only，不看令牌），再按常数时间比较 X-Cluster-Token 与 token()（没有、不符或节点没有令牌时 401
// cluster_token_invalid，并以来源 IP 调用 rejected：节点限频写日志），然后路由：GET 与 POST status（POST 正文可选，64 KiB 以内）、
// POST claim（16 MiB 以内）、POST node-settings（C3，64 KiB 以内，正文必填；service 实现 ClusterNodeSettingsService 时才有，否则与
// 其余路径一样）；其余路径与方法 404 not_found，正文过大 413 request_too_large，不是 JSON 400 invalid_request。错误一律为
// {"error":{"code","message"}}（管理接口的约定，中文文案），状态码与代码取错误的 HTTPStatus、ErrorCode（没有时 500 internal），
// 文案为错误本身（节点的错误不带绝对路径与令牌），令牌从不回显。每个响应都带 Cache-Control: no-store。不写访问日志
func ClusterInternalHandler(service ClusterNodeService, token func() string, rejected func(remote string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			writeAdminError(w, http.StatusForbidden, "cluster_loopback_only", "集群：节点内部接口只接受本机回环地址的连接")
			return
		}
		if !(cluster.NodeIdentity{NodeToken: token()}).TokenMatches(r.Header.Get(ClusterTokenHeader)) {
			if rejected != nil {
				rejected(host)
			}
			writeAdminError(w, http.StatusUnauthorized, "cluster_token_invalid", "集群：节点令牌不符")
			return
		}
		switch {
		case r.URL.Path == clusterInternalPrefix+"status" && r.Method == http.MethodGet:
			status, err := service.ClusterStatus(r.Context(), cluster.StatusRequest{})
			writeClusterInternalResult(w, status, err)
		case r.URL.Path == clusterInternalPrefix+"status" && r.Method == http.MethodPost:
			var probe cluster.StatusRequest
			if !readClusterInternalBody(w, r, clusterStatusBodyLimit, "64 KiB", true, &probe) {
				return
			}
			status, err := service.ClusterStatus(r.Context(), probe)
			writeClusterInternalResult(w, status, err)
		case r.URL.Path == clusterInternalPrefix+"claim" && r.Method == http.MethodPost:
			var claim cluster.Claim
			if !readClusterInternalBody(w, r, clusterClaimBodyLimit, "16 MiB", false, &claim) {
				return
			}
			result, err := service.ClusterClaim(r.Context(), claim)
			writeClusterInternalResult(w, result, err)
		case r.URL.Path == clusterInternalPrefix+"node-settings" && r.Method == http.MethodPost:
			serveClusterNodeSettings(w, r, service)
		default:
			writeAdminError(w, http.StatusNotFound, "not_found", "集群：没有这个节点内部接口")
		}
	})
}

// serveClusterNodeSettings 处理 POST node-settings（令牌已校验）：service 没有实现 ClusterNodeSettingsService 时 404 not_found（与没有
// 这个路由相同）；正文必填，64 KiB 以内
func serveClusterNodeSettings(w http.ResponseWriter, r *http.Request, service ClusterNodeService) {
	settingsService, ok := service.(ClusterNodeSettingsService)
	if !ok {
		writeAdminError(w, http.StatusNotFound, "not_found", "集群：没有这个节点内部接口")
		return
	}
	var settings cluster.NodeSettings
	if !readClusterInternalBody(w, r, clusterNodeSettingsBodyLimit, "64 KiB", false, &settings) {
		return
	}
	result, err := settingsService.ClusterNodeSettings(r.Context(), settings)
	writeClusterInternalResult(w, result, err)
}

// readClusterInternalBody 读请求正文（不超过 limit 字节，shown 为错误里写的上限）并解析进 target（不认识的字段忽略）：超过上限 413
// request_too_large，读不出来或不是一个 JSON 值 400 invalid_request（已写好响应，返回假）。optional 为真时空正文按零值
func readClusterInternalBody(w http.ResponseWriter, r *http.Request, limit int64, shown string, optional bool, target any) bool {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &tooLarge):
		writeAdminError(w, http.StatusRequestEntityTooLarge, "request_too_large", "集群：请求正文超过 "+shown)
		return false
	case err != nil:
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "集群：读取请求正文失败")
		return false
	}
	if optional && len(bytes.TrimSpace(data)) == 0 {
		return true
	}
	if err := json.Unmarshal(data, target); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "集群：请求正文不是有效的 JSON："+err.Error())
		return false
	}
	return true
}

// writeClusterInternalResult 写节点内部接口的结果：成功为 200 与结果本身，出错时见 writeClusterInternalError
func writeClusterInternalResult[T any](w http.ResponseWriter, value T, err error) {
	if err != nil {
		writeClusterInternalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

// writeClusterInternalError 写节点内部接口的错误：状态码取错误的 HTTPStatus（没有时 500），代码取 ErrorCode（没有时 internal），文案为
// 错误本身
func writeClusterInternalError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	var statusErr httpStatusError
	if errors.As(err, &statusErr) && statusErr.HTTPStatus() > 0 {
		status = statusErr.HTTPStatus()
	}
	writeAdminError(w, status, codeFromError(err, "internal"), err.Error())
}
