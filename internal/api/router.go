package api

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/mediastore"
)

// Config 定义公开 API 服务配置
type Config struct {
	APIKey string
	// APIKeyFunc 非空时每次请求读取最新密钥，优先于 APIKey
	APIKeyFunc    func() string
	Admin         AdminService
	AdminPassword string
	// AdminToken 为管理令牌：控制面请求必须携带（或通过 ADMIN_PASSWORD 认证）
	AdminToken string
	// AdminCookieName 为管理页登录 Cookie 的名字：空为 AdminTokenCookie（集群模式关闭与主控，与加入多服务器之前相同）；多服务器的节点为
	// aistudio2api_admin_<节点 ID>，与主控的登录 Cookie 分开（见 AdminPageMiddlewareNamed）
	AdminCookieName string
	// Stopping 在服务开始优雅退出时关闭；管理页实时事件流据此主动结束，不拖住退出等待
	Stopping <-chan struct{}
	// TraceDir 为 /trace/ 排查路由写记录的目录，空值为 logs/trace
	TraceDir string
	// Ledger 为用量账本；为 nil 时不注册用量接口、不记录正文。必须是 nil 接口值，不能是包着 nil 指针的接口
	Ledger RequestLedger
	// UltraExclusive 每次请求读取当前的 ULTRA_EXCLUSIVE：为真时普通路径只用普通号池，为假时不限号池（ProPool 为真时为普通号池与 Ultra 号池）；
	// 为 nil 时按独占
	UltraExclusive func() bool
	// ProPool 每次请求读取当前的 PRO_POOL：为真时 /pro 只用 Pro 号池、普通路径不用 Pro 账户，为假时 /pro 返回 404（见 proPoolGate）；
	// 为 nil 时按默认开启
	ProPool func() bool
	// StreamDataHeartbeat 每个流式请求开始时读取是否使用数据型心跳（STREAM_DATA_HEARTBEAT，见 streamDataHeartbeat）；为 nil 时按默认开启
	StreamDataHeartbeat func() bool
	// OmniIgnoreSystemPrompt 每个生成请求整理时读取是否对能输出视频的 Omni 模型去掉系统提示（OMNI_IGNORE_SYSTEM_PROMPT，见 omni_system.go）；
	// 为 nil 时按默认开启
	OmniIgnoreSystemPrompt func() bool
	// MediaDir 为生成媒体的保存目录（MEDIA_OUTPUT=url 时保存、/media/ 路由读取、回传的本服务媒体链接从这里恢复）；为空时不启用这些功能
	MediaDir string
	// ResponseStates 为 Responses 与 Interactions 续接状态的状态库（见 response_state_persist.go），创建处理器时读回、之后的变化写进它；
	// 为 nil 时只在内存里保存（重启后不能续接）。必须是 nil 接口值，不能是包着 nil 指针的接口
	ResponseStates ResponseStatePersister
	// MediaLinks 每次请求读取媒体输出设置：是否以本服务链接输出生成的媒体，与链接使用的服务地址（MEDIA_BASE_URL，为空时按请求地址）；
	// 为 nil 时按 inline
	MediaLinks func() (enabled bool, base string)
	// Cluster 为多服务器管理接口（/api/cluster/*，见 cluster_admin.go）：为 nil 时不装包装器；模式为 off 时包装器纯透传，未注册路由照旧 404。
	// 主控模式下带着要查看的节点（X-Cluster-Node）的管理请求另按白名单转发到节点（见 cluster_nodeview.go）
	Cluster ClusterAdmin
	// ClusterUnavailable 只在节点模式非 nil：返回非空（X-Cluster-Retryable 的取值 unclaimed 或 inert）时公开 API 一律回 503
	// （惰性节点，见 cluster_public.go）
	ClusterUnavailable func() string
}

type server struct {
	service           aistudio.Service
	config            Config
	responseStates    *responseStateStore
	thoughtSignatures *thoughtSignatureStore
	// imageSignatures 为 NB3 范围图片模型输出图片的思考签名（见 image_signature.go）
	imageSignatures *imageSignatureStore
	// aliasCaches 按号池缓存模型后缀解析用的模型目录（下标为 aistudio.PoolScope），避免每个请求都在账户池锁内重算；
	// /ultra 只看 Ultra 号池账户的目录，/pro 只看 Pro 号池，普通路径按 ULTRA_EXCLUSIVE 与 PRO_POOL 看普通号池、普通号池与 Ultra 号池或全部账户。
	// 按号池取值个数定长，每个号池都有自己的缓存，不会落到不限号池的缓存（见 aliasCache）
	aliasCaches [aistudio.PoolScopeCount]aliasCatalogCache
	// traces 保存 /trace/ 排查路由的请求记录
	traces *traceStore
	// mediaStore 为生成媒体的保存目录（见 media_output.go），没有配置 MediaDir 时为 nil
	mediaStore *mediastore.Store
}

var idSequence atomic.Uint64

// NewHandler 创建公开 API 路由
func NewHandler(service aistudio.Service, config Config) http.Handler {
	s := &server{service: service, config: config, responseStates: newResponseStateStore(), thoughtSignatures: newThoughtSignatureStore(),
		imageSignatures: newImageSignatureStore(), traces: newTraceStore(config.TraceDir)}
	if config.MediaDir != "" {
		s.mediaStore = mediastore.New(config.MediaDir)
	}
	if config.ResponseStates != nil {
		s.responseStates.restore(config.ResponseStates)
	}
	public := http.NewServeMux()
	public.HandleFunc("GET /v1/models", s.handleOpenAIModels)
	public.HandleFunc("GET /v1/models/{model...}", s.handleOpenAIModel)
	public.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	public.HandleFunc("POST /v1/responses", s.handleResponses)
	public.HandleFunc("POST /v1/interactions", s.handleInteraction)
	public.HandleFunc("POST /v1beta/interactions", s.handleInteraction)
	public.HandleFunc("POST /v1/files", s.handleOpenAIFileUpload)
	public.HandleFunc("GET /v1/files/{file}", s.handleOpenAIFileGet)
	public.HandleFunc("GET /v1/files/{file}/content", s.handleOpenAIFileContent)
	public.HandleFunc("DELETE /v1/files/{file}", s.handleOpenAIFileDelete)
	public.HandleFunc("POST /v1/images/generations", s.handleOpenAIImages)
	public.HandleFunc("POST /v1/images/edits", s.handleOpenAIImageEdits)
	public.HandleFunc("POST /v1/audio/speech", s.handleOpenAISpeech)
	public.HandleFunc("POST /v1/audio/transcriptions", s.handleOpenAITranscription)
	public.HandleFunc("GET /v1/live", s.handleGeminiLive)
	public.HandleFunc("GET /v1/robotics/stream", s.handleRoboticsStream)
	public.HandleFunc("POST /v1/videos", s.handleOpenAIVideoCreate)
	public.HandleFunc("GET /v1/videos/{video}", s.handleOpenAIVideoGet)
	public.HandleFunc("GET /v1/videos/{video}/content", s.handleOpenAIVideoContent)
	public.HandleFunc("POST /v1/messages", s.handleAnthropicMessages)
	public.HandleFunc("POST /v1/messages/count_tokens", s.handleAnthropicCountTokens)
	public.HandleFunc("GET /v1beta/models", s.handleGeminiModels)
	public.HandleFunc("GET /v1beta/models/{model}", s.handleGeminiModel)
	public.HandleFunc("POST /v1beta/models/{action}", s.handleGeminiAction)
	public.HandleFunc("GET /v1beta/operations/{operation}", s.handleGeminiVideoOperation)
	// 未知路由（含方法不对）按所属协议返回错误体，/trace、/ultra 与 /pro 前缀共用这条处理链
	public.HandleFunc("/", writeRouteNotFound)

	control := http.NewServeMux()
	control.HandleFunc("GET /api/status", s.handleStatus)
	control.HandleFunc("GET /api/models", s.handleAdminModels)
	control.HandleFunc("GET /api/debug/traces", s.handleTraceList)
	control.HandleFunc("GET /api/debug/traces/{name}", s.handleTraceFile)
	control.HandleFunc("DELETE /api/debug/traces", s.handleTraceClear)
	control.HandleFunc("GET /api/debug/duplicates", s.handleDuplicateReplies)
	control.HandleFunc("GET /api/debug/perf", s.handlePerformance)
	if config.Admin != nil {
		s.registerAdmin(control)
	}
	if config.Ledger != nil {
		s.registerLedger(control)
	}

	root := http.NewServeMux()
	root.Handle("GET /health", corsMiddleware(http.HandlerFunc(s.handleHealth)))
	// 生成媒体的链接不校验 API Key（见 handleMedia），不经过公开 API 的处理链
	if s.mediaStore != nil {
		root.HandleFunc("/media/", s.handleMedia)
	}
	// 正文记录放在密钥校验与排查记录之后：未通过校验的请求不保存正文。PRO_POOL=false 时 /pro 的 404 紧跟在密钥校验之后：
	// 没有密钥照常 401，CORS 头与请求日志照常写，不读请求体、不写排查记录
	publicHandler := bodyLimitMiddleware(browserOriginMiddleware(config.currentAPIKey,
		authMiddleware(config.currentAPIKey, clusterNodeGate(config.ClusterUnavailable, proPoolGate(config.proPool,
			traceCaptureMiddleware(requestBodyMiddleware(config.Ledger, s.withThoughtSignatureRestore(public))))))))
	// 号池标记在最外层：/ultra、/pro 入口已标记号池时保留，其余请求按 ULTRA_EXCLUSIVE 与 PRO_POOL 标记为普通号池、
	// 普通号池与 Ultra 号池或不限号池
	publicChain := poolScopeMiddleware(config.ultraExclusive, config.proPool, requestLoggingMiddleware(config.Admin, corsMiddleware(publicHandler)))
	root.Handle("/v1/", publicChain)
	root.Handle("/v1beta/", publicChain)
	// 排查路由：与主路由完全相同的处理链，额外为每个 POST 请求写完整排查记录（见 trace.go）
	root.Handle("/trace/", s.traceEntry(publicChain))
	// Ultra 路由与 Pro 路由：与主路由完全相同的处理链，请求只使用 Ultra 号池或 Pro 号池的账户（见 ultra.go）
	root.Handle(ultraPrefix+"/", ultraEntry(publicChain))
	root.Handle(proPrefix+"/", proEntry(publicChain))
	// 多服务器的管理接口包在原路由外面（集群模式关闭时纯透传）；没有接入时（Cluster 为 nil）不装
	controlHandler := http.Handler(control)
	if config.Cluster != nil {
		controlHandler = clusterControl(config.Cluster, control, config.Stopping)
	}
	// 先拒绝跨站请求，再校验令牌或密码：浏览器对跨站请求也会自动附带缓存的 Basic 凭据，不能让它们计入密码失败次数
	root.Handle("/api/", sameOriginMiddleware(adminAccessMiddleware(config.AdminPassword, config.AdminToken, config.AdminCookieName, controlPlaneMiddleware(controlHandler))))
	return root
}

func newID(prefix string) string {
	return fmt.Sprintf("%s_%d_%d", prefix, time.Now().UnixNano(), idSequence.Add(1))
}
