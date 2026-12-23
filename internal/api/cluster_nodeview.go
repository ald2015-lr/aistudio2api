package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 查看节点（C3 提交 8，D29、D30）：主控的管理接口带请求头 X-Cluster-Node: <节点 ID>（事件流与下载链接带不了请求头，用查询参数
// ?cluster_node=<节点 ID>）时，按白名单（nodeViewRoutes，规格附录 D）把请求经到节点的隧道转发到节点自己的管理接口：
//   - 请求只带白名单里的头（Content-Type、Accept、Last-Event-ID），X-Admin-Token 换成节点的管理令牌，查询参数去掉 cluster_node 与
//     admin_token：主控的登录（Cookie、令牌、Basic 密码）不会到节点；
//   - 回答只当数据：响应头只留 Content-Type（只认四种，其余按 application/octet-stream）、Retry-After 与 CSV 下载的 Content-Disposition
//     （一律 attachment），另带 Content-Security-Policy: sandbox，节点给不了主控页面能运行的内容；节点的 1xx 回答与 trailer 不转发；
//     正文里的 admin_token=<令牌> 打码，事件流照样逐条送到；GET /api/config 的密钥只留后 4 位、代理去掉账号密码（redactNodeConfig）；
//   - 节点回 401、403（管理令牌不符）时不原样返回（页面会以为自己的登录过期）：回 502 cluster_node_auth，应用重新读一次管理令牌；
//   - 改设置（由主控同步）、节点上添加与删除账户（之后的版本）直接拒绝、不转发，没有列出的接口一律 404；/api/cluster/* 与 /api/vault*
//     不看节点，总是主控自己的；
//   - GET（与 HEAD）之外的请求，转发的与拒绝的都由应用写审计 nodeview.<方法>；
//   - 节点失联（应用判定）时进行中的转发随之中断，不一直等下去。
//
// 只在主控模式、多服务器管理接口另外实现 ClusterFleet 时生效（clusterControl）；集群模式关闭与节点上这个头与参数不起作用

const (
	// ClusterNodeHeader 为选择要查看的节点的请求头（空或 local 为本机）
	ClusterNodeHeader = "X-Cluster-Node"
	// clusterNodeQuery 为选择节点的查询参数（请求头优先）
	clusterNodeQuery = "cluster_node"
	// clusterNodeLocal 为本机的写法
	clusterNodeLocal = "local"
	// clusterVaultPrefix 为账户资料库的路径前缀：只在主控上，不看节点
	clusterVaultPrefix = "/api/vault"
	// nodeViewConfigLimit 为节点的 GET /api/config 回答的上限（D53；其余回答边读边转发，不缓存）
	nodeViewConfigLimit = 4 << 20
	// nodeViewReasonLimit 为转发失败的原因的字符上限
	nodeViewReasonLimit = 300
	// nodeViewCSP 为查看节点的回答的 Content-Security-Policy（换掉管理页的）：浏览器直接打开也只当数据，不运行脚本
	nodeViewCSP = "sandbox; default-src 'none'"

	// nodeViewCSVRoute 为用量明细的 CSV 下载，nodeViewEventsRoute 为管理事件流
	nodeViewCSVRoute    = "GET /api/usage/records.csv"
	nodeViewEventsRoute = "GET /api/events"
)

// ClusterNodeTarget 为查看节点时转发的目标（主控经这台节点的 API 连接池访问它的 127.0.0.1:<节点端口>）
type ClusterNodeTarget struct {
	Name string
	// BaseURL 为 http://127.0.0.1:<节点端口>
	BaseURL *url.URL
	// Transport 为到节点的连接（SSH 隧道）
	Transport http.RoundTripper
	// AdminToken 为节点的管理令牌
	AdminToken string
	// Lost 在这台节点失联时关闭（nil 为不看）：网络断了、节点进程卡住时转发的请求等不到回答，也没有自己的期限，靠它中断
	Lost <-chan struct{}
	// OnAuthFailure 在节点回 401、403 时调用一次：应用在后台重新读一次管理令牌（不阻塞）
	OnAuthFailure func()
}

// ClusterNodeViewEntry 为查看节点的一条审计（D39）：Node 与 Method 是请求带来的原文（应用写之前校验），Route 为匹配到的白名单模式（没有
// 列出的接口为空），Status 为回答的状态码（请求在回答之前断开时为 0），Code 为主控自己拒绝或转发失败时的错误码（节点回答的错误只有
// 状态码）
type ClusterNodeViewEntry struct {
	Node   string
	Method string
	Route  string
	Status int
	Code   string
}

// nodeViewRule 为查看节点时一个接口怎么处理
type nodeViewRule int

const (
	// nodeViewUnsupported 为没有列出的接口：404 cluster_node_view_unsupported
	nodeViewUnsupported nodeViewRule = iota
	// nodeViewForward 转发，nodeViewForwardConfig 转发并给回答里的密钥与代理打码（D30）
	nodeViewForward
	nodeViewForwardConfig
	// nodeViewReadonly 为改设置：409 cluster_node_view_readonly
	nodeViewReadonly
	// nodeViewPending 为节点上添加与删除账户（之后的版本）：409 cluster_feature_pending
	nodeViewPending
	// nodeViewLocal 为主控自己的接口（/api/cluster/*、/api/vault*）：不看节点
	nodeViewLocal
)

// nodeViewRoutes 为查看节点的白名单（规格附录 D）：模式与管理接口注册的相同，每个 /api/ 路由都要在这里或属于主控自己的前缀
// （TestNodeViewMatrixCoversAllRoutes），新加的管理接口要想清楚能不能对节点用
var nodeViewRoutes = map[string]nodeViewRule{
	// 只读
	"GET /api/status":                     nodeViewForward,
	"GET /api/models":                     nodeViewForward,
	"GET /api/accounts":                   nodeViewForward,
	"GET /api/accounts/permission-denied": nodeViewForward,
	"GET /api/accounts/auth-records":      nodeViewForward,
	"GET /api/studio-keys":                nodeViewForward,
	"GET /api/onboarding":                 nodeViewForward,
	"GET /api/cooldowns":                  nodeViewForward,
	"GET /api/requests":                   nodeViewForward,
	"GET /api/requests/{id}/body":         nodeViewForward,
	"GET /api/usage":                      nodeViewForward,
	"GET /api/usage/records":              nodeViewForward,
	nodeViewCSVRoute:                      nodeViewForward,
	"GET /api/quota/overview":             nodeViewForward,
	nodeViewEventsRoute:                   nodeViewForward,
	"GET /api/debug/perf":                 nodeViewForward,
	"GET /api/debug/duplicates":           nodeViewForward,
	"GET /api/debug/traces":               nodeViewForward,
	"GET /api/debug/traces/{name}":        nodeViewForward,
	"GET /api/debug/goroutines":           nodeViewForward,
	"GET /api/config":                     nodeViewForwardConfig,
	// 账户操作
	"PUT /api/accounts/{id}":                           nodeViewForward,
	"POST /api/accounts/{id}/login":                    nodeViewForward,
	"POST /api/accounts/{id}/verify":                   nodeViewForward,
	"POST /api/accounts/bulk-enable":                   nodeViewForward,
	"POST /api/accounts/permission-denied/clear":       nodeViewForward,
	"POST /api/accounts/org-disabled/clear":            nodeViewForward,
	"POST /api/accounts/plan-limits/clear":             nodeViewForward,
	"POST /api/accounts/auth-records/clear":            nodeViewForward,
	"POST /api/accounts/proxy/follow-default":          nodeViewForward,
	"PUT /api/onboarding":                              nodeViewForward,
	"POST /api/onboarding/queue-disabled":              nodeViewForward,
	"POST /api/requests/{id}/cancel":                   nodeViewForward,
	"DELETE /api/logs":                                 nodeViewForward,
	"POST /api/egress/{id}/withdraw":                   nodeViewForward,
	"POST /api/egress/{id}/resume":                     nodeViewForward,
	"POST /api/proxy/test":                             nodeViewForward,
	"POST /api/proxy/pool/check":                       nodeViewForward,
	"POST /api/proxy/pool/fixed/rebalance":             nodeViewForward,
	"POST /api/proxy/pool/fixed/auto/resume":           nodeViewForward,
	"POST /api/studio-keys/fetch":                      nodeViewForward,
	"POST /api/studio-keys/stop":                       nodeViewForward,
	"POST /api/studio-keys/clear":                      nodeViewForward,
	"POST /api/studio-keys/{id}/reveal":                nodeViewForward,
	"POST /api/studio-keys/export":                     nodeViewForward,
	"POST /api/control/start":                          nodeViewForward,
	"POST /api/control/stop":                           nodeViewForward,
	"POST /api/control/restart":                        nodeViewForward,
	"DELETE /api/debug/traces":                         nodeViewForward,
	"POST /api/proxy/pool/fixed/ports/{port}/reassign": nodeViewForward,
	"POST /api/proxy/pool/fixed/ports/{port}/restore":  nodeViewForward,
	"POST /api/proxy/pool/fixed/accounts/{id}/rotate":  nodeViewForward,
	// 设置由主控同步到节点
	"PUT /api/config": nodeViewReadonly,
	// 节点上的账户由主控分配（之后的版本）
	"POST /api/accounts":               nodeViewPending,
	"GET /api/accounts/import/chrome":  nodeViewPending,
	"POST /api/accounts/import/chrome": nodeViewPending,
	"DELETE /api/accounts/{id}":        nodeViewPending,
	"POST /api/accounts/bulk-delete":   nodeViewPending,
}

// nodeViewMux 为只用来匹配白名单模式的 ServeMux（第一次查看节点时建，处理函数从不执行）
var nodeViewMux = sync.OnceValue(func() *http.ServeMux {
	mux := http.NewServeMux()
	for pattern := range nodeViewRoutes {
		mux.Handle(pattern, http.NotFoundHandler())
	}
	return mux
})

// nodeViewSelector 返回请求要查看的节点 ID（请求头 X-Cluster-Node，没有写或为空时为查询参数 cluster_node）；没有写、或写的是 local 时为
// 本机，ok 为假。写了几个不同的、查询参数的写法不对时返回一个不会登记的 ID（之后按没有这个节点回 404，D29）：当成本机的话，给节点的操作
// 会落在主控自己身上
func nodeViewSelector(r *http.Request) (id string, ok bool) {
	id = singleSelector(r.Header.Values(ClusterNodeHeader))
	if id == "" {
		query, err := url.ParseQuery(r.URL.RawQuery)
		id = singleSelector(query[clusterNodeQuery])
		if err != nil && strings.Contains(decodeQueryEscapes(r.URL.RawQuery), clusterNodeQuery) {
			// url.ParseQuery 跳过写法不对的参数（带分号、转义不对）：跳过的可能就是这一个，它的名字也可以写成 cluster%5Fnode
			id = nodeViewMalformed
		}
	}
	return id, id != "" && id != clusterNodeLocal
}

// nodeViewMalformed 代替有歧义或写法不对的节点选择：节点 ID 没有这种写法
const nodeViewMalformed = "?"

// queryEscape 为查询参数里写对的一个转义
var queryEscape = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)

// decodeQueryEscapes 解开查询参数里写对的转义，写不对的照留（url.QueryUnescape 遇到一处不对就整个放弃）；只用来找参数名
func decodeQueryEscapes(raw string) string {
	return queryEscape.ReplaceAllStringFunc(raw, func(escape string) string {
		decoded, _ := url.QueryUnescape(escape)
		return decoded
	})
}

// singleSelector 返回几个取值共同的那一个（去掉首尾空白；一个也没有时为空），有不同的时为 nodeViewMalformed
func singleSelector(values []string) string {
	id := ""
	for index, value := range values {
		value = strings.TrimSpace(value)
		if index > 0 && value != id {
			return nodeViewMalformed
		}
		id = value
	}
	return id
}

// nodeViewRuleFor 返回请求按白名单怎么处理与匹配到的模式（没有列出的与主控自己的为空）
func nodeViewRuleFor(r *http.Request) (rule nodeViewRule, route string) {
	if strings.HasPrefix(r.URL.Path, clusterPathPrefix) || strings.HasPrefix(r.URL.Path, clusterVaultPrefix) {
		return nodeViewLocal, ""
	}
	_, pattern := nodeViewMux().Handler(r)
	return nodeViewRoutes[pattern], pattern
}

// nodeViewOutcome 为一次查看节点的结果（审计用）：回答的状态码与主控自己的错误码
type nodeViewOutcome struct {
	status int
	code   string
}

// refuse 由主控回答一个错误并记下结果
func (outcome *nodeViewOutcome) refuse(w http.ResponseWriter, status int, code, message string) {
	outcome.status, outcome.code = status, code
	writeAdminError(w, status, code, message)
}

// serveSelectedNode 在请求带着要查看的节点、又不是主控自己的接口时处理它（handleNodeView）；返回假时照常由主控处理
func serveSelectedNode(fleet ClusterFleet, stopping <-chan struct{}, w http.ResponseWriter, r *http.Request) bool {
	id, ok := nodeViewSelector(r)
	if !ok {
		return false
	}
	rule, route := nodeViewRuleFor(r)
	if rule == nodeViewLocal {
		return false
	}
	handleNodeView(fleet, stopping, id, rule, route, w, r)
	return true
}

// handleNodeView 处理一次查看节点 id 的请求：没有列出的 404，改设置与节点上添加、删除账户 409（都不转发），其余向应用要转发的目标
// （没有这个节点 404 cluster_node_unknown，连不上 503 cluster_node_unreachable）之后转发。GET 与 HEAD 之外的请求在结束时由应用写审计
// （转发到一半连接断开、请求中断时同样写）：写审计的函数在开头就要好，处理期间关闭主控模式时这一行照样写得进去；要不到时（主控模式刚
// 关闭）不转发
func handleNodeView(fleet ClusterFleet, stopping <-chan struct{}, id string, rule nodeViewRule, route string, w http.ResponseWriter,
	r *http.Request) {
	var outcome nodeViewOutcome
	w.Header().Set("Content-Security-Policy", nodeViewCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		audit, err := fleet.ClusterNodeViewAuditor()
		if err != nil {
			outcome.refuse(w, statusFromError(err), codeFromError(err, "upstream_error"), err.Error())
			return
		}
		meta := clusterRequestMeta(r)
		defer func() {
			if outcome.status == 0 {
				outcome.code = "request_canceled"
			}
			audit(ClusterNodeViewEntry{Node: id, Method: r.Method, Route: route, Status: outcome.status, Code: outcome.code}, meta)
		}()
	}
	switch rule {
	case nodeViewForward, nodeViewForwardConfig:
	case nodeViewReadonly:
		outcome.refuse(w, http.StatusConflict, "cluster_node_view_readonly", "集群：节点的设置由主控同步，请在本机修改；容量在服务器页修改")
		return
	case nodeViewPending:
		outcome.refuse(w, http.StatusConflict, "cluster_feature_pending", "集群：这个操作在之后的版本开放（节点上的账户由主控分配）")
		return
	default:
		outcome.refuse(w, http.StatusNotFound, "cluster_node_view_unsupported", "集群：查看节点时不支持这个接口")
		return
	}
	target, err := fleet.ClusterNodeViewTarget(id)
	if err != nil {
		outcome.refuse(w, statusFromError(err), codeFromError(err, "upstream_error"), err.Error())
		return
	}
	serveNodeView(target, rule, route, stopping, &outcome, w, r)
}

// errNodeViewAuth 为节点回了 401 或 403（主控存着的节点管理令牌不符）
var errNodeViewAuth = errors.New("节点的管理令牌不符")

// nodeViewAnswerError 为节点的回答不能转发（太长、格式不对、要切换协议）
type nodeViewAnswerError string

func (e nodeViewAnswerError) Error() string { return string(e) }

// errNodeViewLost 为转发期间节点失联（ClusterNodeTarget.Lost）
var errNodeViewLost = errors.New("节点失联，转发已中断")

// serveNodeView 把请求转发到 target 并按本文件开头的规则改写请求与回答，结果记进 outcome。浏览器断开时请求的 ctx 结束，到节点的转发
// 随之关闭；节点失联（target.Lost）时转发中断：还没有回答的回 502，已经在写正文的断开连接（事件流由页面重新连接）。管理事件流另在主控
// 开始退出（stopping）时正常结束，不拖住退出等待
func serveNodeView(target ClusterNodeTarget, rule nodeViewRule, route string, stopping <-chan struct{}, outcome *nodeViewOutcome,
	w http.ResponseWriter, r *http.Request) {
	if route != nodeViewEventsRoute {
		stopping = nil
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	if stopping != nil || target.Lost != nil {
		go func() {
			select {
			case <-stopping:
				cancel(nil)
			case <-target.Lost:
				cancel(errNodeViewLost)
			case <-ctx.Done():
			}
		}()
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(target.BaseURL)
			request.Out.Header = nodeViewRequestHeader(request.In.Header, target.AdminToken)
			// 浏览器声明的 trailer 名字同样不带（不清掉时到节点的传输按它写 Trailer 头）
			request.Out.Trailer = nil
			// HEAD 的回答没有正文，读到响应头连接就回到共用的连接池，而节点的处理函数可能还在写（事件流从不返回）：下一个用到它的请求（状态
			// 查询、设置同步）会一直等。所以不复用，回答之后关闭，节点的处理函数随之结束
			request.Out.Close = request.In.Method == http.MethodHead
			query := request.Out.URL.Query()
			query.Del(clusterNodeQuery)
			query.Del(adminTokenQuery)
			request.Out.URL.RawQuery = query.Encode()
		},
		Transport: nodeViewTransport{next: target.Transport},
		ModifyResponse: func(response *http.Response) error {
			if err := rewriteNodeAnswer(response, rule, route, stopping); err != nil {
				return err
			}
			outcome.status = response.StatusCode
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			var tooLarge *http.MaxBytesError
			switch {
			case errors.Is(err, errNodeViewAuth):
				if target.OnAuthFailure != nil {
					target.OnAuthFailure()
				}
				outcome.refuse(w, http.StatusBadGateway, "cluster_node_auth", "集群：节点的管理令牌不符，已重新读取，请重试")
			case r.Context().Err() != nil:
				// 浏览器已经断开：不写回答
			case errors.Is(context.Cause(ctx), errNodeViewLost):
				outcome.refuse(w, http.StatusBadGateway, "cluster_node_bad_gateway", "集群：节点没有回应："+errNodeViewLost.Error())
			case errors.As(err, &tooLarge):
				outcome.refuse(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("请求正文太大（至多 %d MiB）", tooLarge.Limit>>20))
			default:
				outcome.refuse(w, http.StatusBadGateway, "cluster_node_bad_gateway", "集群：节点没有回应："+nodeViewReason(err, target.AdminToken))
			}
		},
		// 转发到一半出错时标准库另写一行标准日志，里面可能有节点的原文：不写
		ErrorLog: log.New(io.Discard, "", 0),
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

// nodeViewForwardedHeaders 为转发给节点的请求头（白名单）
var nodeViewForwardedHeaders = []string{"Content-Type", "Accept", "Last-Event-ID"}

// nodeViewRequestHeader 返回转发给节点的请求头：白名单里的照带，另加节点的管理令牌；其余（主控的 Cookie、X-Admin-Token、
// Authorization、Origin、Sec-Fetch-*、X-Forwarded-*、X-Cluster-* 等）都不带
func nodeViewRequestHeader(in http.Header, token string) http.Header {
	out := make(http.Header, len(nodeViewForwardedHeaders)+1)
	for _, name := range nodeViewForwardedHeaders {
		if values := in.Values(name); len(values) > 0 {
			out[http.CanonicalHeaderKey(name)] = slices.Clone(values)
		}
	}
	out.Set("X-Admin-Token", token)
	return out
}

// nodeViewTransport 包住到节点的连接，去掉 httputil.ReverseProxy 会原样转给浏览器的两样东西：节点的 1xx 回答（它带着节点的全部响应头
// 直接写给浏览器，还会清空主控已经设好的响应头）与 trailer。这两样都绕过响应头的白名单
type nodeViewTransport struct {
	next http.RoundTripper
}

func (transport nodeViewTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := transport.next.RoundTrip(request.WithContext(nodeViewContext{request.Context()}))
	if err != nil {
		return nil, err
	}
	// trailer 在正文读完时写进原来的 response：换成副本，转发时看不到
	answer := *response
	answer.Trailer = nil
	return &answer, nil
}

// nodeViewContext 去掉 ctx 里的值（ReverseProxy 用来转发 1xx 的 httptrace 挂在里面），取消与期限不变
type nodeViewContext struct {
	context.Context
}

func (nodeViewContext) Value(any) any { return nil }

// rewriteNodeAnswer 按本文件开头的规则改写节点的回答（ModifyResponse）：401、403 为 errNodeViewAuth，要切换协议的不转发；GET /api/config
// 读完整个回答再打码（D30），其余边读边打码（adminTokenMasker）；最后换上白名单里的响应头。
//
// 401、403 不看节点的错误码（D29）：节点上有账户之后，管理操作自己的 403（例如启动服务时每个账户都没有权限）也会显示成管理令牌不符；
// 到时按错误码 admin_token_required 区分（C4）
func rewriteNodeAnswer(response *http.Response, rule nodeViewRule, route string, stopping <-chan struct{}) error {
	switch {
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return errNodeViewAuth
	case response.StatusCode < http.StatusOK:
		return nodeViewAnswerError("节点要切换协议（HTTP " + strconv.Itoa(response.StatusCode) + "）")
	}
	header := nodeViewResponseHeader(response.Header, response.StatusCode, route)
	switch {
	case rule == nodeViewForwardConfig && response.Request.Method != http.MethodHead:
		data, err := io.ReadAll(io.LimitReader(response.Body, nodeViewConfigLimit+1))
		if err != nil {
			return err
		}
		if len(data) > nodeViewConfigLimit {
			return nodeViewAnswerError("节点的回答过长")
		}
		if data, err = redactNodeConfig(data); err != nil {
			return nodeViewAnswerError("节点设置的格式不对（HTTP " + strconv.Itoa(response.StatusCode) + "）")
		}
		data = new(adminTokenMasker).mask(nil, data)
		response.Body.Close()
		response.Body, response.ContentLength = io.NopCloser(bytes.NewReader(data)), int64(len(data))
		header.Set("Content-Length", strconv.Itoa(len(data)))
	default:
		body := &adminTokenMasker{source: response.Body}
		if route == nodeViewEventsRoute {
			body.stopping = stopping
		}
		// 打码会改变长度：不带节点的 Content-Length，每次读到就写出（事件流逐条送到）
		response.Body, response.ContentLength = body, -1
	}
	response.Header = header
	return nil
}

// nodeViewFilename 为 CSV 下载可以照用的文件名
var nodeViewFilename = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// nodeViewResponseHeader 返回给浏览器的响应头（白名单）：Content-Type 换成四种之一（没有写的同样按 application/octet-stream，不让浏览器
// 或标准库去猜；204、304 没有正文，不带）、Retry-After；用量明细的 CSV 一律按附件下载，文件名合规时照用，其余接口的
// Content-Disposition 不要。事件流另带 X-Accel-Buffering: no（节点的头不转发，前面的 nginx 照样不能缓冲事件）
func nodeViewResponseHeader(node http.Header, status int, route string) http.Header {
	header := make(http.Header)
	if status != http.StatusNoContent && status != http.StatusNotModified {
		contentType, stream := nodeViewContentType(node.Get("Content-Type"))
		header.Set("Content-Type", contentType)
		if stream {
			header.Set("X-Accel-Buffering", "no")
		}
	}
	if value := node.Get("Retry-After"); value != "" {
		header.Set("Retry-After", value)
	}
	if route == nodeViewCSVRoute {
		disposition := "attachment"
		if _, params, err := mime.ParseMediaType(node.Get("Content-Disposition")); err == nil && nodeViewFilename.MatchString(params["filename"]) {
			disposition += `; filename="` + params["filename"] + `"`
		}
		header.Set("Content-Disposition", disposition)
	}
	return header
}

// nodeViewCharset 为可以照用的字符集写法
var nodeViewCharset = regexp.MustCompile(`^[A-Za-z0-9._-]{1,40}$`)

// nodeViewContentType 把节点的 Content-Type 换成四种之一（application/json、text/event-stream、text/csv、text/plain，字符集照留），
// 其余（text/html、没有写、写法不对等）为 application/octet-stream；stream 为事件流
func nodeViewContentType(value string) (contentType string, stream bool) {
	mediaType, params, err := mime.ParseMediaType(value)
	if err != nil {
		return "application/octet-stream", false
	}
	switch mediaType {
	case "application/json", "text/event-stream", "text/csv", "text/plain":
		if charset := params["charset"]; nodeViewCharset.MatchString(charset) {
			return mediaType + "; charset=" + charset, mediaType == "text/event-stream"
		}
		return mediaType, mediaType == "text/event-stream"
	}
	return "application/octet-stream", false
}

// nodeViewReason 返回转发失败的原因：连接断开与超时写中文，其余为错误的文案（不带绝对路径，节点的管理令牌与凭据的写法打码，至多
// 300 个字符）
func nodeViewReason(err error, token string) string {
	switch {
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return "连接断开"
	case errors.Is(err, context.DeadlineExceeded):
		return "超时"
	case errors.Is(err, context.Canceled):
		return "转发被中断"
	}
	redactor := &cluster.Redactor{}
	redactor.AddText(token)
	return cluster.CutChars(redactor.RedactString(strings.TrimSpace(cluster.Pathless(err).Error())), nodeViewReasonLimit)
}

// adminTokenPrefix 为日志与链接里管理令牌的写法 admin_token=<十六进制>
const adminTokenPrefix = adminTokenQuery + "="

// adminTokenMasker 边读边把 source 里的 admin_token=<十六进制> 换成 admin_token=[已打码]（不分大小写）。逐字节的状态机：不缓存整行、不扣住
// 已经读到的内容，令牌跨两次读也认得出，所以事件流照样逐条送到。stopping 关闭之后 source 的错误按正常结束算（主控退出时的事件流）
type adminTokenMasker struct {
	source   io.ReadCloser
	stopping <-chan struct{}

	buffer []byte
	store  []byte
	out    []byte
	err    error
	// matched 为已经匹配的 admin_token= 的长度（等于全长时在令牌里），masked 为这个令牌的打码标记已经写出
	matched int
	masked  bool
}

func (m *adminTokenMasker) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(m.out) == 0 {
		if m.err != nil {
			return 0, m.err
		}
		if m.buffer == nil {
			m.buffer = make([]byte, 32<<10)
		}
		n, err := m.source.Read(m.buffer)
		if err != nil && err != io.EOF && m.stopped() {
			err = io.EOF
		}
		m.err = err
		m.store = m.mask(m.store[:0], m.buffer[:n])
		m.out = m.store
	}
	n := copy(p, m.out)
	m.out = m.out[n:]
	return n, nil
}

func (m *adminTokenMasker) Close() error { return m.source.Close() }

// stopped 判断主控开始退出了
func (m *adminTokenMasker) stopped() bool {
	select {
	case <-m.stopping:
		return true
	default:
		return false
	}
}

// mask 把 data 打码之后追加到 dst（data 可以是流里的任意一段）
func (m *adminTokenMasker) mask(dst, data []byte) []byte {
	for _, b := range data {
		if m.matched == len(adminTokenPrefix) {
			if b >= '0' && b <= '9' || b|0x20 >= 'a' && b|0x20 <= 'f' {
				if !m.masked {
					dst, m.masked = append(dst, cluster.RedactedMark...), true
				}
				continue
			}
			m.matched, m.masked = 0, false
		}
		dst = append(dst, b)
		lower := b
		if b >= 'A' && b <= 'Z' {
			lower += 'a' - 'A'
		}
		switch lower {
		case adminTokenPrefix[m.matched]:
			m.matched++
		case adminTokenPrefix[0]:
			// admin_token= 里只有开头一个 a：匹配失败时只可能从这个字节重新开始
			m.matched = 1
		default:
			m.matched = 0
		}
	}
	return dst
}

// nodeViewHidden 为认不出、整个隐藏的取值
const nodeViewHidden = "<已隐藏>"

// redactNodeConfig 给节点的 GET /api/config 回答打码（D30）：公开 API 密钥（proxy_api_key、active_proxy_api_key）只留后 4 位，代理
// （proxy、proxy_pool.url）有账号密码时只留 协议://主机:端口、认不出的整个隐藏，媒体链接的服务地址去掉账号密码。其余成员按原来的顺序与
// 字节照抄（不重新解码：带 :// 的别的取值不受影响）。不是恰好一个 JSON 对象时返回错误
func redactNodeConfig(body []byte) ([]byte, error) {
	data, err := rewriteJSONObject(body, func(key string, value json.RawMessage) (json.RawMessage, error) {
		switch key {
		case "proxy_api_key", "active_proxy_api_key":
			return rewriteJSONString(value, maskNodeKey)
		case "proxy":
			return rewriteJSONString(value, redactNodeProxy)
		case "media_base_url":
			return rewriteJSONString(value, redactNodeBaseURL)
		case "proxy_pool":
			if string(value) == "null" {
				return value, nil
			}
			return rewriteJSONObject(value, func(key string, value json.RawMessage) (json.RawMessage, error) {
				if key == "url" {
					return rewriteJSONString(value, redactNodeProxy)
				}
				return value, nil
			})
		}
		return value, nil
	})
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// errNodeConfigShape 为节点的设置不是恰好一个 JSON 对象
var errNodeConfigShape = errors.New("不是一个 JSON 对象")

// rewriteJSONObject 逐个改写 JSON 对象的成员：顺序不变，rewrite 原样返回的取值逐字节不变
func rewriteJSONObject(body []byte, rewrite func(key string, value json.RawMessage) (json.RawMessage, error)) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, errNodeConfigShape
	}
	out := make([]byte, 0, len(body))
	out = append(out, '{')
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, errNodeConfigShape
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, errNodeConfigShape
		}
		if value, err = rewrite(key, value); err != nil {
			return nil, err
		}
		if len(out) > 1 {
			out = append(out, ',')
		}
		out = append(append(append(out, encodeJSONString(key)...), ':'), value...)
	}
	if _, err := decoder.Token(); err != nil {
		return nil, errNodeConfigShape
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, errNodeConfigShape
	}
	return append(out, '}'), nil
}

// rewriteJSONString 改写一个 JSON 字符串：结果相同时原样返回，null 不变，不是字符串时整个隐藏（这几个字段只会是字符串）
func rewriteJSONString(value json.RawMessage, rewrite func(string) string) (json.RawMessage, error) {
	if string(value) == "null" {
		return value, nil
	}
	var text string
	if json.Unmarshal(value, &text) != nil {
		return encodeJSONString(nodeViewHidden), nil
	}
	rewritten := rewrite(text)
	if rewritten == text {
		return value, nil
	}
	return encodeJSONString(rewritten), nil
}

// encodeJSONString 返回 text 的 JSON 字符串（< > & 不转义）
func encodeJSONString(text string) json.RawMessage {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(text)
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
}

// maskNodeKey 返回密钥的打码写法：**** 加后 4 位；不到 8 个字符的只写 ****（留 4 位就露出一半以上），没有设置时为空
func maskNodeKey(key string) string {
	if key == "" {
		return ""
	}
	runes := []rune(key)
	if len(runes) < 8 {
		return "****"
	}
	return "****" + string(runes[len(runes)-4:])
}

// redactNodeProxy 返回代理去掉账号密码的写法（协议://主机:端口）；没有账号密码的原样，认不出的整个隐藏
func redactNodeProxy(value string) string {
	normalized, err := config.NormalizeProxy(value)
	if err != nil {
		return nodeViewHidden
	}
	if !config.ProxyHasCredentials(normalized) {
		return value
	}
	return config.RedactProxy(normalized)
}

// redactNodeBaseURL 去掉媒体链接服务地址里的账号密码（用户名:密码@），其余部分逐字节不变；有 @ 而认不出是不是账号密码的整个隐藏
func redactNodeBaseURL(value string) string {
	if !strings.Contains(value, "@") {
		return value
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" {
		return nodeViewHidden
	}
	if parsed.User == nil {
		return value
	}
	start := strings.Index(value, "//") + len("//")
	rest := value[start:]
	end := len(rest)
	if index := strings.IndexAny(rest, "/?#"); index >= 0 {
		end = index
	}
	return value[:start] + rest[strings.LastIndex(rest[:end], "@")+1:]
}
