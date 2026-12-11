package api

import (
	"context"
	"net/http"
	"strings"
)

// ClusterAdmin 为多服务器（主控 + 节点）的管理接口：服务器页的摘要与多服务器设置（/api/cluster/*）。集群模式关闭时路由的包装器
// 纯透传（见 clusterControl），这些方法都不会被调用
type ClusterAdmin interface {
	// ClusterMode 返回当前模式："off"、"controller" 或 "node"（每个请求读一次）
	ClusterMode() string
	// ClusterSummary 返回服务器页的摘要：主控为 ClusterControllerSummary，节点为 ClusterNodeSummary
	ClusterSummary(ctx context.Context) (any, error)
	// ClusterSettings 返回多服务器设置（只有主控）
	ClusterSettings(ctx context.Context) (ClusterSettingsDTO, error)
	// UpdateClusterSettings 修改多服务器设置并返回生效后的设置（只有主控）
	UpdateClusterSettings(ctx context.Context, value ClusterSettingsDTO) (ClusterSettingsDTO, error)
}

// ClusterSettingsDTO 为多服务器设置
type ClusterSettingsDTO struct {
	// Mode 为 CLUSTER_MODE：off、controller 或 node
	Mode string `json:"mode"`
}

// ClusterControllerSummary 为主控的服务器页摘要
type ClusterControllerSummary struct {
	Mode         string `json:"mode"`
	ControllerID string `json:"controller_id"`
	// Nodes 为节点数，LocalAccounts 为归属表里属于本机的账户数
	Nodes         int `json:"nodes"`
	LocalAccounts int `json:"local_accounts"`
	// Warnings 为需要处理的提示（没有时为 []，不为 null）
	Warnings []string `json:"warnings"`
}

// ClusterNodeSummary 为节点的服务器页摘要
type ClusterNodeSummary struct {
	Mode         string `json:"mode"`
	NodeID       string `json:"node_id"`
	ControllerID string `json:"controller_id"`
	Claimed      bool   `json:"claimed"`
	// InertReason 为保持惰性的原因（unclaimed 等）；认领之后为空
	InertReason string `json:"inert_reason"`
}

// clusterPathPrefix 为多服务器管理接口的路径前缀
const clusterPathPrefix = "/api/cluster/"

// clusterControl 在管理接口的路由（control）外加多服务器的接口：集群模式关闭时一律原样交给 control（与没有这一层逐字节相同，
// 未注册的 /api/cluster/* 照旧 404）；主控有摘要与设置，节点只有摘要。方法不对与没有的路径同样交给 control
func clusterControl(admin ClusterAdmin, control http.Handler) http.Handler {
	routes := http.NewServeMux()
	routes.HandleFunc("GET /api/cluster/summary", func(w http.ResponseWriter, r *http.Request) { handleClusterSummary(admin, w, r) })
	routes.HandleFunc("GET /api/cluster/settings", func(w http.ResponseWriter, r *http.Request) { handleClusterSettings(admin, w, r) })
	routes.HandleFunc("PUT /api/cluster/settings", func(w http.ResponseWriter, r *http.Request) { handleUpdateClusterSettings(admin, w, r) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode := admin.ClusterMode()
		if mode == "off" || !strings.HasPrefix(r.URL.Path, clusterPathPrefix) ||
			(mode == "node" && r.URL.Path != "/api/cluster/summary") {
			control.ServeHTTP(w, r)
			return
		}
		if handler, pattern := routes.Handler(r); pattern != "" {
			handler.ServeHTTP(w, r)
			return
		}
		// 方法不对与未注册的路径照旧交给原路由（404 page not found）
		control.ServeHTTP(w, r)
	})
}

// handleClusterSummary 返回服务器页的摘要；主控的提示列表没有时写 []
func handleClusterSummary(admin ClusterAdmin, w http.ResponseWriter, r *http.Request) {
	summary, err := admin.ClusterSummary(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	switch value := summary.(type) {
	case ClusterControllerSummary:
		if value.Warnings == nil {
			value.Warnings = []string{}
		}
		summary = value
	case *ClusterControllerSummary:
		if value != nil && value.Warnings == nil {
			normalized := *value
			normalized.Warnings = []string{}
			summary = normalized
		}
	}
	writeJSON(w, http.StatusOK, summary)
}

// handleClusterSettings 返回多服务器设置
func handleClusterSettings(admin ClusterAdmin, w http.ResponseWriter, r *http.Request) {
	settings, err := admin.ClusterSettings(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

// handleUpdateClusterSettings 修改多服务器设置
func handleUpdateClusterSettings(admin ClusterAdmin, w http.ResponseWriter, r *http.Request) {
	var input ClusterSettingsDTO
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	settings, err := admin.UpdateClusterSettings(r.Context(), input)
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}
