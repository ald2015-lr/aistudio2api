package api

import (
	"context"
	"net"
	"net/http"
	"net/url"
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

// ClusterSettingsUpdate 为 PUT /api/cluster/settings 的请求（C3 起逐项修改）：没写的字段不改
type ClusterSettingsUpdate struct {
	Mode            *string  `json:"mode,omitempty"`
	BrowsersPerCore *int     `json:"browsers_per_core,omitempty"`
	BrowserMemGB    *float64 `json:"browser_mem_gb,omitempty"`
	MemReserveGB    *float64 `json:"mem_reserve_gb,omitempty"`
	BrowserNice     *int     `json:"browser_nice,omitempty"`
}

// ClusterSettingsFull 为主控的多服务器设置（GET 与 PUT 的回答）：生效值（.env 与进程环境变量，写错的按默认值）
type ClusterSettingsFull struct {
	Mode            string   `json:"mode"`
	BrowsersPerCore int      `json:"browsers_per_core"`
	BrowserMemGB    float64  `json:"browser_mem_gb"`
	MemReserveGB    float64  `json:"mem_reserve_gb"`
	BrowserNice     int      `json:"browser_nice"`
	FromEnvironment []string `json:"from_environment"` // 由进程环境变量设置、不能在线修改的键（没有时 []）
	PublicKey       string   `json:"public_key"`       // 主控公钥行（还没生成时为空，提交 6 起填写）
	Fingerprint     string   `json:"fingerprint"`      // SHA256:…（同上）
	// ModeInvalidInFile 为 .env 里的 CLUSTER_MODE 写错了（主控因 state.json 照常运行）：页面保存时连同 mode 一起提交
	ModeInvalidInFile bool `json:"mode_invalid_in_file"`
}

// ClusterFleet 为主控服务器页的接口（C3）：ClusterAdmin 的实现另外实现它时，GET/PUT /api/cluster/settings 用下面两个方法，
// 并注册 /api/cluster/nodes* 等路由（之后的提交追加方法）。测试里只实现 ClusterAdmin 的替身照旧是 C2 的行为
type ClusterFleet interface {
	ClusterSettingsFull(ctx context.Context) (ClusterSettingsFull, error)
	// UpdateClusterSettingsPartial 返回 ClusterSettingsFull，关闭主控模式之后返回 ClusterSettingsDTO{Mode:"off"}（与 C2 相同）
	UpdateClusterSettingsPartial(ctx context.Context, update ClusterSettingsUpdate, meta ClusterRequestMeta) (any, error)
	// 节点接口（cluster_nodes.go）
	clusterFleetMethods
}

// ClusterRequestMeta 为写审计与判断明文用的请求信息
type ClusterRequestMeta struct {
	From   string // RemoteAddr 的 IP
	Secure bool   // 按 Origin（没有时按 TLS 与回环来源）判断页面是 HTTPS 或本机打开
	// Via 为 From 是回环地址（前面有宝塔的 nginx）时 X-Real-IP 里的 IP，没有时为 X-Forwarded-For 的第一个 IP（不是 IP 的不要）：客户端
	// 自己带的头，不可信，只写进审计供参考（D39）
	Via string
}

// clusterRequestMeta 返回请求的 ClusterRequestMeta。页面是否经 HTTPS 或本机打开按浏览器带的 Origin 判断：协议为 https，或主机为
// 127.0.0.1、::1、localhost（宝塔的 nginx 在前面时 Go 收到的请求都来自 127.0.0.1、没有 TLS，只能看浏览器地址栏的来源）；没有 Origin
// （不是浏览器）时按这一跳：有 TLS 或来自回环地址
func clusterRequestMeta(r *http.Request) ClusterRequestMeta {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	meta := ClusterRequestMeta{From: host}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		meta.Via = clusterForwardedIP(r)
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		parsed, err := url.Parse(origin)
		if err != nil {
			return meta
		}
		hostname := parsed.Hostname()
		meta.Secure = parsed.Scheme == "https" || hostname == "127.0.0.1" || hostname == "::1" || strings.EqualFold(hostname, "localhost")
		return meta
	}
	ip := net.ParseIP(host)
	meta.Secure = r.TLS != nil || ip != nil && ip.IsLoopback()
	return meta
}

// clusterForwardedIP 返回 X-Real-IP 里的 IP，没有或不是 IP 时为 X-Forwarded-For 的第一个 IP（不是 IP 时为空）
func clusterForwardedIP(r *http.Request) string {
	if ip := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); ip != nil {
		return ip.String()
	}
	first, _, _ := strings.Cut(r.Header.Get("X-Forwarded-For"), ",")
	if ip := net.ParseIP(strings.TrimSpace(first)); ip != nil {
		return ip.String()
	}
	return ""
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
// 未注册的 /api/cluster/* 照旧 404）；主控有摘要与设置（实现了 ClusterFleet 时另有节点接口，见 cluster_nodes.go；其余接口带着要查看的
// 节点时按白名单转发到节点，见 cluster_nodeview.go），节点只有摘要。方法不对与没有的路径同样交给 control。stopping 在服务开始退出时关闭
// （Config.Stopping）
func clusterControl(admin ClusterAdmin, control http.Handler, stopping <-chan struct{}) http.Handler {
	routes := http.NewServeMux()
	routes.HandleFunc("GET /api/cluster/summary", func(w http.ResponseWriter, r *http.Request) { handleClusterSummary(admin, w, r) })
	routes.HandleFunc("GET /api/cluster/settings", func(w http.ResponseWriter, r *http.Request) { handleClusterSettings(admin, w, r) })
	routes.HandleFunc("PUT /api/cluster/settings", func(w http.ResponseWriter, r *http.Request) { handleUpdateClusterSettings(admin, w, r) })
	fleet, hasFleet := admin.(ClusterFleet)
	if hasFleet {
		clusterNodeRoutes(routes, fleet)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode := admin.ClusterMode()
		if mode == "controller" && hasFleet && serveSelectedNode(fleet, stopping, w, r) {
			return
		}
		if mode == "off" || !strings.HasPrefix(r.URL.Path, clusterPathPrefix) ||
			(mode == "node" && r.URL.Path != "/api/cluster/summary") {
			control.ServeHTTP(w, r)
			return
		}
		if _, pattern := routes.Handler(r); pattern != "" {
			// 经 ServeHTTP 交给匹配的处理函数：路径里的 {id} 等只有这样才会填进 r.PathValue
			routes.ServeHTTP(w, r)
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

// handleClusterSettings 返回多服务器设置：实现了 ClusterFleet 时为全部设置（ClusterSettingsFull），否则为 C2 的 {"mode"}
func handleClusterSettings(admin ClusterAdmin, w http.ResponseWriter, r *http.Request) {
	if fleet, ok := admin.(ClusterFleet); ok {
		full, err := fleet.ClusterSettingsFull(r.Context())
		if err != nil {
			writeAdminUpstreamError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, normalizeClusterSettings(full))
		return
	}
	settings, err := admin.ClusterSettings(r.Context())
	if err != nil {
		writeAdminUpstreamError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

// handleUpdateClusterSettings 修改多服务器设置：实现了 ClusterFleet 时逐项修改（ClusterSettingsUpdate，没写的字段不改），否则为 C2 的
// 只改模式
func handleUpdateClusterSettings(admin ClusterAdmin, w http.ResponseWriter, r *http.Request) {
	if fleet, ok := admin.(ClusterFleet); ok {
		var update ClusterSettingsUpdate
		if err := decodeJSON(r, &update); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		result, err := fleet.UpdateClusterSettingsPartial(r.Context(), update, clusterRequestMeta(r))
		if err != nil {
			writeAdminUpstreamError(w, err)
			return
		}
		switch value := result.(type) {
		case ClusterSettingsFull:
			result = normalizeClusterSettings(value)
		case *ClusterSettingsFull:
			if value != nil {
				result = normalizeClusterSettings(*value)
			}
		}
		writeJSON(w, http.StatusOK, result)
		return
	}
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

// normalizeClusterSettings 让没有由进程环境变量设置的键时写 []（不为 null）
func normalizeClusterSettings(settings ClusterSettingsFull) ClusterSettingsFull {
	if settings.FromEnvironment == nil {
		settings.FromEnvironment = []string{}
	}
	return settings
}
