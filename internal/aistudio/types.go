package aistudio

import (
	"context"
	"encoding/json"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/replytail"
)

// Role 表示规范消息角色
type Role string

const (
	// RoleUser 表示用户消息
	RoleUser Role = "user"
	// RoleAssistant 表示模型消息
	RoleAssistant Role = "assistant"
	// RoleTool 表示工具结果消息
	RoleTool Role = "tool"
)

// Blob 表示内联二进制内容
type Blob struct {
	MIME string `json:"mime"`
	Data []byte `json:"data"`
	// SourceGIF 为协议层把客户端内联的 GIF 首帧转成 PNG 时（Data 为转出的 PNG，见 api 层 normalizeImagePayload）留下的原 GIF，不序列化：
	// Interaction 模型把这张 PNG 与本服务层转换的 GIF 一同计入单次请求的转换额度，超出时换回原 GIF、按需要 Drive 处理
	// （见 PrepareInteractionImages）；其他模型只用 MIME 与 Data，与原先相同。只用于本次请求：存入 Responses 与 Interactions 的
	// 续接状态时去掉（见 api 层 dropSourceGIF），续接历史里的这张 PNG 按普通 PNG 处理
	SourceGIF []byte `json:"-"`
}

// ExternalMedia 表示可由 AI Studio 直接读取的外部媒体
type ExternalMedia struct {
	MIME string `json:"mime"`
	URL  string `json:"url"`
}

// FileRef 表示已上传文件引用
type FileRef struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	MIME string `json:"mime,omitempty"`
}

// FunctionCall 表示模型发起的函数调用
type FunctionCall struct {
	ID               string          `json:"id"`
	Name             string          `json:"name"`
	Arguments        json.RawMessage `json:"arguments"`
	ThoughtSignature string          `json:"thought_signature,omitempty"`
}

// FunctionResult 表示客户端返回的函数结果
type FunctionResult struct {
	ID      string          `json:"id"`
	Name    string          `json:"name,omitempty"`
	Content json.RawMessage `json:"content"`
}

// ExecutableCode 表示 AI Studio 内置代码执行器生成的代码
type ExecutableCode struct {
	Language string `json:"language"`
	Code     string `json:"code"`
}

// CodeExecutionResult 表示 AI Studio 内置代码执行器返回的结果
type CodeExecutionResult struct {
	Outcome string `json:"outcome"`
	Output  string `json:"output,omitempty"`
	Error   string `json:"error,omitempty"`
}

// SearchEntryPoint 表示 Google Search 返回的搜索入口
type SearchEntryPoint struct {
	RenderedContent string `json:"rendered_content,omitempty"`
	SDKBlob         string `json:"sdk_blob,omitempty"`
}

// GroundingChunk 表示 Google 工具检索到的一个来源
type GroundingChunk struct {
	// Source 为 web、image（图片来源，URI 为图片所在网页）、maps 或 retrieved_context（Build 通道）；读不出来源的 chunk 为 unknown 占位项，
	// 只保持 support 的 chunk 索引对齐
	Source  string `json:"source"`
	URI     string `json:"uri,omitempty"`
	Title   string `json:"title,omitempty"`
	Text    string `json:"text,omitempty"`
	PlaceID string `json:"place_id,omitempty"`
	// Domain 为图片来源所在网站的域名
	Domain string `json:"domain,omitempty"`
	// ImageURI 为图片来源里图片自己的地址（URI 是它所在的网页）：只在 Build 通道、NB3 范围有（见 decodeBuildGrounding）
	ImageURI string `json:"image_uri,omitempty"`
}

// GroundingSegment 表示正文中由来源支撑的片段
type GroundingSegment struct {
	PartIndex  int    `json:"part_index,omitempty"`
	StartIndex int    `json:"start_index,omitempty"`
	EndIndex   int    `json:"end_index,omitempty"`
	Text       string `json:"text,omitempty"`
}

// GroundingSupport 表示正文片段与来源下标的关联
type GroundingSupport struct {
	Segment          GroundingSegment `json:"segment"`
	ChunkIndices     []int            `json:"chunk_indices,omitempty"`
	ConfidenceScores []float64        `json:"confidence_scores,omitempty"`
}

// GroundingMetadata 表示 Google Search、URL Context 和 Maps 的来源信息
type GroundingMetadata struct {
	SearchEntryPoint       *SearchEntryPoint  `json:"search_entry_point,omitempty"`
	Chunks                 []GroundingChunk   `json:"chunks,omitempty"`
	Supports               []GroundingSupport `json:"supports,omitempty"`
	DynamicRetrievalScore  *float64           `json:"dynamic_retrieval_score,omitempty"`
	WebSearchQueries       []string           `json:"web_search_queries,omitempty"`
	MapsWidgetContextToken string             `json:"maps_widget_context_token,omitempty"`
	// ImageSearchQueries 为图片搜索词：只在 Build 通道、NB3 范围有（见 decodeBuildGrounding）；Playground 的槽位没有抓帧确认，不解码
	ImageSearchQueries []string `json:"image_search_queries,omitempty"`
}

// Part 表示规范消息中的一个内容块
type Part struct {
	Text                string               `json:"text,omitempty"`
	InlineData          *Blob                `json:"inline_data,omitempty"`
	ExternalMedia       *ExternalMedia       `json:"external_media,omitempty"`
	File                *FileRef             `json:"file,omitempty"`
	FunctionCall        *FunctionCall        `json:"function_call,omitempty"`
	FunctionResult      *FunctionResult      `json:"function_result,omitempty"`
	ExecutableCode      *ExecutableCode      `json:"executable_code,omitempty"`
	CodeExecutionResult *CodeExecutionResult `json:"code_execution_result,omitempty"`
	Thought             bool                 `json:"thought,omitempty"`
	ThoughtSignature    string               `json:"thought_signature,omitempty"`
	SpeechMetadata      *SpeechMetadata      `json:"speech_metadata,omitempty"`
	// FromToolResult 标记从工具结果中取出的媒体，整理对话时会移到工具结果之后的用户消息里
	FromToolResult bool `json:"-"`
	// RestoredLink 标记从回传历史里本服务的媒体链接（含指向它的 fileData 与外部地址）恢复出来的媒体（见 api 层 restoreMediaLinks；
	// 最后一条用户消息里的不算，与客户端直接带的附件相同），RestoredText 为恢复前的链接文本（同一条消息里已有这处媒体的文本链接时为空）。
	// Interaction 模型（gemini-omni）的视频与不能内联的图片要上传到账号的 Drive（PNG、JPEG、WebP 等能内联的图片直接内联），需要 Drive 只是因为这类
	// 恢复媒体、号池又没有可用的 Drive 授权账号时，换回链接文本发送（与恢复之前相同），不让请求失败
	RestoredLink bool   `json:"-"`
	RestoredText string `json:"-"`
	// ImageReferenceType 为 Gemini 原生请求里图片的参考图角色（imageMetadata.referenceType，见 api 层 applyImageReferences；Interactions 为
	// annotations 的 image_metadata）：base_image、mask，不是字符串或不认识的值为 invalid，没写与 REFERENCE_TYPE_UNSPECIFIED 为空；
	// ImageReferencePath 为这张图片在客户端请求里的位置 contents[I].parts[J]（Interactions 为 input[I].content[J]；报错用，只在 ImageReferenceType
	// 非空时写）。只在协议层使用，交给生成服务之前清空；不参与编码与序列化
	ImageReferenceType string `json:"-"`
	ImageReferencePath string `json:"-"`
}

// SpeechMetadata 表示语音文本分段的说话人与风格
type SpeechMetadata struct {
	Speaker string `json:"speaker,omitempty"`
	Style   string `json:"style,omitempty"`
}

// Content 表示一条规范消息
type Content struct {
	Role  Role   `json:"role"`
	Parts []Part `json:"parts"`
	// FromSystem 标记由客户端 system 角色消息转成的一轮（Anthropic Messages 入口把 messages 里的 system 消息、Gemini 原生入口把 contents 里
	// 对话中途 role 为 system、developer 的消息包成 <system-reminder> 的用户消息）：
	// 它和请求的系统提示一样来自客户端的系统提示，开启视频模型忽略系统提示（api 层 OMNI_IGNORE_SYSTEM_PROMPT）时随系统提示一起去掉；不参与编码
	FromSystem bool `json:"-"`
}

// FunctionDeclaration 表示客户端声明的函数
type FunctionDeclaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	// Strict 要求上游返回的参数严格符合 Parameters
	Strict bool `json:"strict,omitempty"`
}

// ToolConfig 表示工具启用策略
type ToolConfig struct {
	// Mode 为 auto、none、required（必须调用工具）或 validated（Gemini VALIDATED：参数按 Schema 校验）
	Mode string `json:"mode,omitempty"`
	// AllowedFunctionNames 限定可调用的函数；required 时为指定函数
	AllowedFunctionNames []string `json:"allowed_function_names,omitempty"`
	// ParallelCalls 为 false 时一次回复最多调用一个函数；nil 表示不限制
	ParallelCalls *bool `json:"parallel_calls,omitempty"`
}

// GoogleSearchTimeRange 表示 Google Search 的检索时间范围
type GoogleSearchTimeRange struct {
	StartTime time.Time `json:"start_time,omitzero"`
	EndTime   time.Time `json:"end_time,omitzero"`
}

// GoogleSearchOptions 表示 Google Search 的检索类型与时间范围
type GoogleSearchOptions struct {
	WebSearch   bool                   `json:"web_search,omitempty"`
	ImageSearch bool                   `json:"image_search,omitempty"`
	TimeRange   *GoogleSearchTimeRange `json:"time_range,omitempty"`
	// ContextSize、UserLocation、AllowedDomains、BlockedDomains 为客户端的搜索偏好，上游没有对应字段，以系统指令提示的方式传入
	ContextSize    string          `json:"context_size,omitempty"`
	UserLocation   json.RawMessage `json:"user_location,omitempty"`
	AllowedDomains []string        `json:"allowed_domains,omitempty"`
	BlockedDomains []string        `json:"blocked_domains,omitempty"`
}

// Tools 表示一次请求启用的工具
type Tools struct {
	Functions    []FunctionDeclaration `json:"functions,omitempty"`
	Google       []string              `json:"google,omitempty"`
	GoogleSearch *GoogleSearchOptions  `json:"google_search,omitempty"`
	ToolConfig   ToolConfig            `json:"tool_config,omitempty"`
	// Dropped 为客户端用某种写法声明了工具、协议层映射时却悄悄丢掉（Anthropic 的工具搜索、MCP toolset 与 mcp_servers，Gemini 里本服务不支持的工具
	// （snake_case 的函数声明与内置工具照常映射，不算），OpenAI 旧版 functions/function_call，见 docs/auto-tools.md 3.1）：只多记一个不输出的字段，
	// 不改原有映射。自动打开内置工具据此把请求当作“客户端声明过工具”、不动手。生成服务按所选账户的目录行给图片模型去掉接不了的工具、NB3 图片任务
	// 真的发送而整组工具不发时同样置真（见 image_tools.go）
	Dropped bool `json:"-"`
}

// ResponseModality 表示模型输出模态
type ResponseModality string

const (
	// ResponseModalityText 表示文本输出
	ResponseModalityText ResponseModality = "TEXT"
	// ResponseModalityImage 表示图片输出
	ResponseModalityImage ResponseModality = "IMAGE"
	// ResponseModalityAudio 表示音频输出
	ResponseModalityAudio ResponseModality = "AUDIO"
)

// ImageConfig 表示图片生成参数。Background、Task 为 NB3 范围（见 ImageV3Model）的背景与任务，取值已规范化（auto、transparent、opaque；
// upscale、svg_layering）：协议层只在合并目录判为 NB3 范围时写入，编码层再按所选账户的目录决定是否发送（见 prepareImageConfigForAccount）；
// 任务真的发送时整组工具不发（见 image_tools.go 的 prepareImageTools），对话、系统指令与图片设置里这种任务不收的内容也去掉（见 image_task.go）。
// omitempty 让不带这两项的请求序列化（排查记录、请求日志参数）与原先相同
type ImageConfig struct {
	AspectRatio string `json:"aspect_ratio,omitempty"`
	ImageSize   string `json:"image_size,omitempty"`
	Background  string `json:"background,omitempty"`
	Task        string `json:"task,omitempty"`
	// FromChat 表示由 OpenAI Chat 的图片设置（image_config 或它的别名）写入：发送前按所选账户清掉不发送的项后都空了时整个去掉（与 Chat 没写 image_config 时
	// 相同）；Gemini 写的空 imageConfig 照旧保留非 nil。不进序列化，请求日志参数与排查记录与原先相同
	FromChat bool `json:"-"`
	// ChatSizeAuto 表示 Chat 的 image_config.image_size 为 auto，或 /v1/images/edits 没写尺寸、输入图片都在 1K 以内（协议层只对合并目录判为
	// NB3 范围的模型这样写）：所选账户的目录行不在 NB3 范围时不发送（按没写处理，见 prepareImageConfigForAccount）；Gemini 写的 imageSize auto
	// 照旧原样交给编码层。不进序列化
	ChatSizeAuto bool `json:"-"`
	// UpscaleSmallInput 为放大到 8K 时太小的输入图片的宽高（如 1024x1024，几张以“、”连接），没有时为空：由协议层量出（发送前图片可能已经上传成
	// 文件，那时读不到内容），任务真的发送时写一行说明，不改尺寸（见 prepareImageTask）。不进序列化
	UpscaleSmallInput string `json:"-"`
	// UnsignedHistory 为要求了分层 SVG、模型历史里又有还原不到签名的图片时先不写的说明，其他情形为空：这种任务真的发送时不发历史，说明不成立；
	// 任务没有发送（Build 通道、账户的目录行不在 NB3 范围）时历史照发，由 prepareImageConfigForAccount 写。不进序列化
	UnsignedHistory string `json:"-"`
}

// VideoConfig 表示 Omni 视频输出设置，对应官网 Run settings 的 Aspect ratio、Video duration、Resolution、Frame rate 与 Video task；
// 空值与 0 表示未设置，使用模型默认值（宽高比不带即官网 Auto，分辨率取模型目录的默认分辨率）
type VideoConfig struct {
	AspectRatio     string `json:"aspect_ratio,omitempty"`
	DurationSeconds int64  `json:"duration_seconds,omitempty"`
	Resolution      string `json:"resolution,omitempty"`
	// FrameRate 为客户端要求的帧率（每秒帧数），只用于校验：官网只有 24fps 且不可选，请求里不发送
	FrameRate float64 `json:"frame_rate,omitempty"`
	// Task 取 Interactions API video_config.task 的取值：text_to_video、image_to_video、reference_to_video、edit、extend
	Task string `json:"task,omitempty"`
}

// SafetySetting 表示一个安全类别的拦截阈值，取 Gemini API 枚举名
type SafetySetting struct {
	Category  string `json:"category"`
	Threshold string `json:"threshold"`
}

// SpeakerVoiceConfig 表示多说话人的声音选择
type SpeakerVoiceConfig struct {
	Speaker   string `json:"speaker"`
	VoiceName string `json:"voice_name"`
}

// SpeechConfig 表示语音生成参数
type SpeechConfig struct {
	VoiceName string               `json:"voice_name,omitempty"`
	Speakers  []SpeakerVoiceConfig `json:"speakers,omitempty"`
	// Mode 表示多说话人朗读模式 VERBATIM 或 CONVERSATIONAL
	Mode string `json:"mode,omitempty"`
}

// TranscriptionConfig 表示音频转录参数
type TranscriptionConfig struct {
	WordTimestamps     bool     `json:"word_timestamps,omitempty"`
	SpeakerLabels      bool     `json:"speaker_labels,omitempty"`
	CustomVocabulary   []string `json:"custom_vocabulary,omitempty"`
	LanguageCodes      []string `json:"language_codes,omitempty"`
	SmartTranscription bool     `json:"smart_transcription,omitempty"`
}

// GenerationConfig 表示已验证的生成参数
type GenerationConfig struct {
	Temperature         *float64             `json:"temperature,omitempty"`
	TopP                *float64             `json:"top_p,omitempty"`
	TopK                *int                 `json:"top_k,omitempty"`
	MaxOutputTokens     *int64               `json:"max_output_tokens,omitempty"`
	StopSequences       []string             `json:"stop_sequences,omitempty"`
	ResponseMIMEType    string               `json:"response_mime_type,omitempty"`
	ResponseSchema      json.RawMessage      `json:"response_schema,omitempty"`
	ResponseModalities  []ResponseModality   `json:"response_modalities,omitempty"`
	ImageConfig         *ImageConfig         `json:"image_config,omitempty"`
	VideoConfig         *VideoConfig         `json:"video_config,omitempty"`
	SpeechConfig        *SpeechConfig        `json:"speech_config,omitempty"`
	TranscriptionConfig *TranscriptionConfig `json:"transcription_config,omitempty"`
	ReasoningEffort     string               `json:"reasoning_effort,omitempty"`
	ThinkingBudget      *int64               `json:"thinking_budget,omitempty"`
	Seed                *int64               `json:"seed,omitempty"`
	// MediaResolution 为输入媒体分辨率，取 Gemini API 枚举名（MEDIA_RESOLUTION_LOW 等）
	MediaResolution string `json:"media_resolution,omitempty"`
	// HideThinking 不返回思考正文，只保留思考签名（Anthropic thinking.type=disabled）
	HideThinking bool `json:"hide_thinking,omitempty"`
}

// GenerateRequest 表示供应商无关的生成请求
type GenerateRequest struct {
	// MinOutputTokens 为最大输出 token 的下限（服务配置），编码时生效，不超过模型上限；0 表示不调整
	MinOutputTokens int64            `json:"-"`
	ID              string           `json:"id"`
	Model           string           `json:"model"`
	System          string           `json:"system,omitempty"`
	Contents        []Content        `json:"contents"`
	Config          GenerationConfig `json:"config,omitempty"`
	Tools           Tools            `json:"tools,omitempty"`
	AccountID       string           `json:"account_id,omitempty"`
	// SafetySettings 覆盖对应类别的拦截阈值；非图片模型未列出的官网四类保持 OFF
	SafetySettings []SafetySetting `json:"safety_settings,omitempty"`
	// ImageRoute 内部标记：图像生成模型（由模型目录能力推导）
	ImageRoute bool `json:"-"`
	// Stream 为客户端是否要求流式响应：降级判定按此选择缓存方式（流式严格模式在判定前不发出任何内容）
	Stream bool `json:"-"`
	// Truncate 在输入超过模型上下文窗口时按权威计数删除最早的完整对话轮次（Responses truncation=auto）
	Truncate bool `json:"-"`
	// Notes 为协议层整理请求时留下的说明（例如 Omni 模型忽略的 stop sequences、按模型范围调整的视频时长），
	// 生成服务在选号前逐条写进该请求的管理日志
	Notes []string `json:"-"`
	// InfoNotes 与 Notes 相同，但按 INFO 写：协议层的常规整理（如删除 Claude Code 的计费行，这类客户端的每个请求都带），
	// 不是偏离客户端要求的调整，不按 WARN 淹没真正的告警
	InfoNotes []string `json:"-"`
	// IgnoreOmniSystemPrompt 为协议层开启了视频模型忽略系统提示（api 层 OMNI_IGNORE_SYSTEM_PROMPT）、请求带了客户端的系统提示，
	// 但按别名目录没有认出能输出视频的 Omni 模型（启动期间取不到、缓存还没刷新等）：生成服务按所选账户的目录判定为 Omni 时
	// 在发送前按同一规则去掉并记说明（见 omni_system.go）。协议层已去掉或开关关闭时为假，不参与编码
	IgnoreOmniSystemPrompt bool `json:"-"`
	// ToolFollowUpHint 为协议层整理之前已经认出的工具续调（最后一段是函数结果，见 ToolFollowUp，api 包 prepareGenerate 设置）：之后协议层把对不上调用的
	// 结果改写成文字说明（turns.go），生成服务给 Interaction 模型把工具历史改成文字（InteractionToolHistoryAsText），历史里就看不出来了。
	// 判断用 FollowUpRequest，不参与编码
	ToolFollowUpHint bool `json:"-"`
	// clientSystem 与 toolHints 为 prepareToolRequest 追加工具要求时记下的客户端系统提示与追加的要求（以换行连接）；
	// 没有追加时都为空，System 就是客户端的系统提示
	clientSystem, toolHints string
	// toolHint 为抗截断加在系统指令末尾的工具说明（docs/anti-truncation.md 3.14.1，见 tool_unavailable_hint.go）：只在抗截断范围内的
	// 重新生成与救援轮由 Generate、续写循环逐次设置，第一轮与普通请求恒为空；Playground 与 Build 编码时接在系统指令之后，不改 System 本身
	// （请求标志、联网判断与之后各轮的请求都按客户端的系统指令）
	toolHint string
	// endMarker 为这次发送加了抗截断的结束标记（docs/anti-truncation.md 3.5，见 end_marker.go）：Playground 与 Build 编码时在系统指令末尾追加
	// 标记规则（接在工具说明之前），续写提示后面接一句写完时单独一行写 [[END]]，续写循环按它给这一轮挂删标记的过滤器；历史补的标记已在 Contents 里。
	// 只在范围内经 Playground 或 Build 发送的请求由 Generate 设置，普通请求恒为假
	endMarker bool
	// wrap 为这次发送用了 full- 的工具包裹（docs/anti-truncation.md 3.6，见 wrap.go）：Tools.Functions 末尾多了内部函数 final，System 末尾接了
	// 交付规则，这里记着包裹之前客户端的系统提示与工具（降级时恢复）。只在范围内经 Playground 或 Build 发送的 full- 请求由 Generate 设置，其他请求
	// 恒为 nil。不序列化：Build 编码见到它时另写 toolConfig.functionCallingConfig = {mode: ANY, allowedFunctionNames: ["final"]}（3.6.9，见
	// build.go 的 buildFunctionCallingConfig），不借 Tools.ToolConfig.Mode（工具约束的核对、trailing 等都读那个字段）
	wrap *wrapInjection
	// toolContract 为 prepareToolRequest 得出、需要在事件流上核对的工具约束（不需要时为 nil），由 Client.Generate 核对（见 tool_guard.go）
	toolContract *toolContract
	// PrefillTail 为历史以模型文字消息结尾、按原生续写原样发送（模型在 NativePrefillModel 名单内，协议层没有补用户消息）：
	// 上游拒绝时 Generate 改回补用户消息重发一次（见 prefill.go）
	PrefillTail bool `json:"-"`
	// LongOutput 为模型名带 long- 前缀（见 api 包 model_alias.go）且生成服务没有关闭自动续写（LONG_OUTPUT_ENABLED）：
	// 经 Playground GenerateContent 与 Build 发送时按自动续写生成（见 continuation.go；第 4 步起 Build 也续写）；Interaction 通道按普通请求处理。
	// 抗截断关闭（AntiTruncation.Disabled，ANTI_TRUNCATION_ENABLED=false）时按抗截断之前的规则：只经 Playground、只在写到单轮上限时续写（见 legacy_long.go）
	LongOutput bool `json:"-"`
	// FullOutput 为模型名带 full- 前缀（非流抗截断，见 api 包 model_alias.go）且生成服务没有关闭抗截断（ANTI_TRUNCATION_ENABLED；关闭时生成服务去掉
	// 标记，按普通请求处理）：
	// 经 Playground 与 Build 发送时扣住整篇回复，写完或救不回时连同用量与结束事件一次交出（见 full_output.go），续写与救援照 long-（续写计划、
	// 结束标记与判定表相同）；总时长不随续写重新计算、租约不标记 long-（只带 full- 时）。与 LongOutput 可以同时为真（两个前缀叠加：
	// 交付按 full-，总时长与账号排空按 long-）。Interaction 通道按普通请求处理
	FullOutput bool `json:"-"`
	// LongOutputDefaultTokens 为 long-、full- 请求的输出总上限（LONG_OUTPUT_MAX_TOKENS，由生成服务填写）：对所有模型都固定按它，客户端给出的输出上限
	// 不改变它（见 longOutputTotal）；0 表示按模型单轮上限，不延长（截断时仍按抗截断救援，见 continuation.go）
	LongOutputDefaultTokens int64 `json:"-"`
	// AntiTruncation 为抗截断参数（long-、full- 请求由生成服务按 ANTI_TRUNCATION_*、FULL_OUTPUT_WRAP 在请求开始时填写，见 app/long_output.go 的
	// prepareAntiTruncation）；为 nil 时按默认值（每请求最多救援 AntiTruncationDefaultRounds 轮、救不回时交出已写内容、full- 用工具包裹），不参与编码
	AntiTruncation *AntiTruncationOptions `json:"-"`
	// Alias 为协议层按模型名整理之前的客户端设置与名称里的选项（只在文本对话模型，以及 Gemini 原生、OpenAI Chat 入口带后缀的 NB3 范围
	// 图片模型上设置，见 RequestAlias）：额度用完改用其他模型时按目标模型重新整理（MODEL_FALLBACKS，见 app/model_fallback.go），不参与编码
	Alias *RequestAlias `json:"-"`
	// KeepAbnormalFinish 为按官方形状输出的 Gemini 原生接口：异常结束且没有输出时仍以该结束原因结束，不按 ABNORMAL_FINISH_ERROR
	// 改成错误（见 abnormal_finish.go），不参与编码
	KeepAbnormalFinish bool `json:"-"`
	// Resume 为救援换号交出的续写状态（第 7 步，docs/anti-truncation.md 3.12，见 resume.go）：long-、full- 请求已得到可见正文后某一轮因 429（额度类）、
	// 401（登录失效）或发出前被由 429 写入的额度类冷却拦下而交出 *ResumableError 后，生成服务把它挂在下一次尝试上（full- 回到换号循环；long- 已交出，
	// 另开一次续写运行），Generate 按它接着写（第 0 轮直接发续写轮；full- 之前各轮的正文与来源先放进扣住缓冲，long- 之前的内容已交给客户端、不重发）。
	// 只在 Playground 上读（本期 Build 不读，生成服务对带它的尝试限定 Playground），不参与编码
	Resume *ResumeState `json:"-"`
	// AutoTools 为自动打开内置工具的参数（AUTO_BUILTIN_TOOLS 不是 off 时由生成服务在请求开始时填写，见 app/auto_tools.go；docs/auto-tools.md 2.2）：
	// 为 nil 时（off，含没有应用过设置）Generate 不做任何自动工具的判断，与原先逐字节相同。进行中的请求沿用开始时的这一份，不参与编码
	AutoTools *AutoToolsOptions `json:"-"`
	// autoTools 为这次 Generate 自动加进 Tools.Google 的内置工具（按加入顺序，见 auto_tools.go 的 applyInitial）：救援换号时随续写状态交出、原样恢复；
	// 交出来源事件时据此给事件置 AutoSearch。客户端声明的工具不在这里
	autoTools []string
	// autoSearchHandled 为这次 Generate 的搜索由自动打开内置工具负责（总条件成立、google_search 在可开集合里，见 autoToolPlan.searchHandled；
	// 不论这次是否已提前打开）：抗截断范围内据此把“要求联网但没开工具”留到这次 Generate 结束再决定（noteAskSearchAtExit），本请求真的自动打开了搜索
	// 或请求已带工具时才不写（docs/auto-tools.md 4.6）。救援换号时随续写状态交出、原样恢复（与第一次 Generate 的决定一致）
	autoSearchHandled bool
	// ResumeSwitch 为这个请求允许救援换号（docs/anti-truncation.md 3.12.4，由生成服务每次尝试设置）：指定账号、带已上传文件、Interaction 带图绑定、
	// 借自补充池的跨号池账号、只能经 Build 处理（Playground 已返回输入超过账号上限）的请求不允许（遇到 429/401 照旧体面结束），降级判定请求允许。
	// 对 long-、full- 请求生效，不参与编码
	ResumeSwitch bool `json:"-"`
	// continuation 为官网自动续写本轮的编码设置（轮次、续写 token 与输出总上限），只在 Client 的续写循环内设置
	continuation *officialContinuation
}

// AntiTruncationOptions 为一个请求的抗截断参数（docs/anti-truncation.md 3.2.3；生成服务在请求开始时按配置填写，进行中的请求不随保存改变）
type AntiTruncationOptions struct {
	// MaxRounds 为每请求最多的救援轮数（ANTI_TRUNCATION_MAX_ROUNDS，0–8；延长轮不算）。0 为不发救援轮，交出前的重新生成、救不回时保留内容并标
	// “没写完”、完成帧后流尾报错按完成照做；核对轮发不出，不加结束标记、包裹轮不核对（以完成帧 stop 结束即照上游结束，见 endMarkerSkipReason、
	// wrapCheckVerdict）
	MaxRounds int
	// FailureError 为救不回时丢掉已写内容、返回 *AntiTruncationFailedError（ANTI_TRUNCATION_NONSTREAM_FAILURE=error，默认 partial）；对全部 full-
	// 请求（客户端要求流式也管：full- 是一次性交付）与客户端要求非流式的 long- 请求生效（long- 的流式请求固定交出已写内容）。策略提示帧嫌疑与
	// MALFORMED_RESPONSE 第二次出现不受它影响（上游拦截续写救不回时照它结束）
	FailureError bool
	// WrapDisabled 为 full- 请求不用工具包裹、一律改用结束标记加核对（FULL_OUTPUT_WRAP=false，默认开，docs/anti-truncation.md 3.6.2 第 1 条；
	// MaxRounds 为 0 时不加标记，见 endMarkerSkipReason）
	WrapDisabled bool
	// Disabled 为抗截断关闭（ANTI_TRUNCATION_ENABLED=false）：只带 long- 的请求按抗截断之前的规则生成（只经 Playground、只在写到单轮上限时续写，
	// 第二轮起失败按 max_tokens 交出已写内容，见 legacy_long.go），与抗截断之前逐字节相同；full- 请求由生成服务去掉标记、按普通请求处理，
	// 带 full- 时不看它
	Disabled bool
	// BlockLegacy 为 ANTI_TRUNCATION_BLOCK_RETRIES=0：上游内容拦截按原规则（同一拦截原因连续 2 次就停），不进拦截救援阶梯（docs/anti-truncation.md
	// 3.14.6），交出前被内容拦截也不降低思考重新生成（第 0 轮），与之前逐字节相同
	BlockLegacy bool
	// BlockRetries 为同一断点在原样续写之后最多再换几种写法（1–3）；0 按默认 3（零值即默认，结构体仍可用 == 比较）
	BlockRetries int
	// BlockSwitch 为拦截救援阶梯第 4 级（略过这一段）改在新账号上发（ANTI_TRUNCATION_BLOCK_SWITCH，默认 false；每请求最多 1 次，计入每请求 2 次
	// 救援换号，见 resume.go 的 BlockedSwitchError 与 docs/anti-truncation.md 3.12、3.14.6）
	BlockSwitch bool
	// TailCheckOff 为不发结尾核对（ANTI_TRUNCATION_TAIL_CHECK=off，docs/anti-truncation.md 3.5.5）；TailChecks 为结尾核对开着的类别（fence、tag 的组合），
	// 零值按默认 fence,tag（结构体仍可用 == 比较）。结束标记的例外 3、栅栏换行与账本 tail_kind 与它无关
	TailCheckOff bool
	TailChecks   replytail.Classes
}

// AntiTruncationFailedError 为抗截断救不回、按配置返回错误（ANTI_TRUNCATION_NONSTREAM_FAILURE=error，见 docs/anti-truncation.md 3.7.4）：
// 已写内容丢掉，Reason 为最后的原因（与 Event.ProviderReason 的取值相同），Cause 为最后一轮的错误（没有时为 nil）。
// 本服务内不换号、不从头重来，是否换渠道交给中转
type AntiTruncationFailedError struct {
	Reason string
	Cause  error
}

func (e *AntiTruncationFailedError) Error() string {
	text := "抗截断未能补全回复，按配置返回错误（原因=" + e.Reason + "）"
	if e.Cause != nil {
		text += ": " + e.Cause.Error()
	}
	return text
}

func (e *AntiTruncationFailedError) Unwrap() error {
	return e.Cause
}

// TokenCountRequest 表示计数请求
type TokenCountRequest struct {
	Model    string    `json:"model"`
	System   string    `json:"system,omitempty"`
	Contents []Content `json:"contents"`
	Tools    Tools     `json:"tools,omitempty"`
}

// TokenCount 表示上游返回的权威计数
type TokenCount struct {
	InputTokens int64 `json:"input_tokens"`
}

// Model 表示实时模型目录中的模型
type Model struct {
	ID                string              `json:"id"`
	Name              string              `json:"name"`
	Description       string              `json:"description,omitempty"`
	Methods           []string            `json:"methods"`
	InputTokenLimit   int64               `json:"input_token_limit,omitempty"`
	OutputTokenLimit  int64               `json:"output_token_limit,omitempty"`
	Capabilities      map[string]bool     `json:"capabilities,omitempty"`
	CapabilityOptions map[string][]string `json:"capability_options,omitempty"`
	AccessModes       []int64             `json:"access_modes,omitempty"`
	Paid              bool                `json:"paid,omitempty"`
	Channels          []string            `json:"channels,omitempty"`
	// BuildUnary 只在管理页目录中设置：模型需要订阅权益，在 Build 通道只能一次性返回整段回复（见 BuildUsesUnary）
	BuildUnary bool `json:"build_unary,omitempty"`
	// Unavailable 只在管理页目录中设置：本服务调用不了模型的原因，取值为 paid_api_key（只对付费 API key 开放）或 no_methods
	// （上游没有提供任何方法），见 modelUnavailableReason 与 CatalogModels。账户目录、写盘缓存与公开目录里总为空，按 omitempty 不写进 JSON，
	// 账户目录指纹（accountCatalogFingerprint）与升级前相同
	Unavailable string `json:"unavailable,omitempty"`
	// ExtraHighThinking 表示 Playground 目录的思考设置（field 72）列出了 Extra High（等级列表含 5，或默认等级就是 5，见
	// extraHighThinkingSupported）：模型列表只给这类模型列出 -xhigh 别名，这类模型收到 xhigh 时按 Extra High 发送。
	// 不写进 JSON：账户目录指纹（accountCatalogFingerprint）按目录的 JSON 计算，写进去会让升级后全部账户的指纹变化、目录按过期重新同步；
	// 写盘缓存保存 ListModels 原文、恢复时重新解析，这一项照样得到。多个账户的目录合并时取或（见 mergeModelInto）
	ExtraHighThinking bool `json:"-"`
	// ImageEightK 表示 Playground 目录的分辨率列表（field 77）含码 5（8K），且这一行属于 NB3 范围（见 ImageV3Model；不在范围的行总为假）：
	// 不对外列出，OpenAI Images 按它决定 size、quality 能不能选到 8K（见 api 的 openAIImageV3Config）。ImageDefaultSize 为目录 field 91
	// 换算后的默认分辨率（1K、2K、4K、512、8K），只在这一行属于 NB3 范围时有值。
	// 两项都不写进 JSON，理由与 ExtraHighThinking 相同：账户目录指纹按目录的 JSON 计算，写进去会让升级后全部账户的指纹变化、目录按过期
	// 重新同步；写盘缓存保存 ListModels 原文、恢复时重新解析，这两项照样得到。多个账户的目录合并时 8K 取或、默认分辨率取较大的一档
	// （见 mergeModelInto）
	ImageEightK      bool   `json:"-"`
	ImageDefaultSize string `json:"-"`
	// PlanLimitedAccounts、PlanServingAccounts、PlanBlockedAccounts 只在管理页目录中设置（见 CatalogModels 与 plan_status.go），只有有试用档记录
	// （订阅不含此模型）的 Pro、Ultra 账户的模型才有：在这个模型上有挡着的记录的启用 Pro、Ultra 账户数（试用档实测不可用）、能接它普通生成请求的
	// 启用账户数（可接）与只因试用档记录接不了的启用 Pro、Ultra 账户数（试用档不派）。账户目录、写盘缓存与公开目录里总为 0，按 omitempty 不写进
	// JSON，账户目录指纹与改动前相同
	PlanLimitedAccounts int `json:"plan_limited_accounts,omitempty"`
	PlanServingAccounts int `json:"plan_serving_accounts,omitempty"`
	PlanBlockedAccounts int `json:"plan_blocked_accounts,omitempty"`
}

// Usage 表示一次生成的 token 用量
type Usage struct {
	InputTokens         int64 `json:"input_tokens"`
	OutputTokens        int64 `json:"output_tokens"`
	ReasoningTokens     int64 `json:"reasoning_tokens,omitempty"`
	ToolTokens          int64 `json:"tool_tokens,omitempty"`
	TotalTokens         int64 `json:"total_tokens"`
	OutputTokensMissing bool  `json:"-"`
	// Details 为上游给的按模态明细（只在 Build 通道、NB3 范围有，见 decodeBuildUsageDetails），没有时为 nil。只供 Gemini 原生响应的
	// usageMetadata 输出，不写进请求日志与用量账本
	Details *UsageDetails `json:"-"`
}

// UsageDetails 为输入、输出与工具三项用量各自的按模态明细，上游没给的一项为空
type UsageDetails struct {
	Input, Output, Tool []ModalityTokens
}

// ModalityTokens 为一种模态的 token 数，Modality 为上游的枚举名（TEXT、IMAGE 等）原样
type ModalityTokens struct {
	Modality string
	Tokens   int64
}

// Citation 表示模型返回的来源
type Citation struct {
	URL       string `json:"url"`
	Title     string `json:"title,omitempty"`
	Start     int    `json:"start,omitempty"`
	End       int    `json:"end,omitempty"`
	Publisher string `json:"publisher,omitempty"`
}

// Media 表示生成的媒体产物
type Media struct {
	URL      string `json:"url,omitempty"`
	Data     []byte `json:"data,omitempty"`
	MIME     string `json:"mime,omitempty"`
	Name     string `json:"name,omitempty"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Duration int64  `json:"duration_ms,omitempty"`
}

// TranscriptDuration 表示转录时间值
type TranscriptDuration struct {
	Seconds int64 `json:"seconds"`
	Nanos   int64 `json:"nanos,omitempty"`
}

// TranscriptTimestamp 表示转录文本的时间范围
type TranscriptTimestamp struct {
	Start TranscriptDuration `json:"start"`
	End   TranscriptDuration `json:"end"`
}

// TranscriptMetadata 表示转录正文附带的说话人和时间信息
type TranscriptMetadata struct {
	Text       string                `json:"text"`
	Speaker    string                `json:"speaker,omitempty"`
	Timestamps []TranscriptTimestamp `json:"timestamps,omitempty"`
}

// EventKind 表示规范流事件类型
type EventKind string

const (
	// EventText 表示正文增量
	EventText EventKind = "text"
	// EventReasoning 表示思考摘要增量
	EventReasoning EventKind = "reasoning"
	// EventToolCall 表示函数调用
	EventToolCall EventKind = "tool_call"
	// EventExecutableCode 表示内置代码执行器生成代码
	EventExecutableCode EventKind = "executable_code"
	// EventCodeExecutionResult 表示内置代码执行结果
	EventCodeExecutionResult EventKind = "code_execution_result"
	// EventGrounding 表示 Google 工具来源信息
	EventGrounding EventKind = "grounding"
	// EventCitation 表示来源信息
	EventCitation EventKind = "citation"
	// EventMedia 表示媒体产物
	EventMedia EventKind = "media"
	// EventThoughtSignature 表示独立思考签名
	EventThoughtSignature EventKind = "thought_signature"
	// EventUsage 表示权威用量
	EventUsage EventKind = "usage"
	// EventFinish 表示正常完成
	EventFinish EventKind = "finish"
	// EventError 表示上游错误
	EventError EventKind = "error"
	// EventReplyHeld 只出现在 app 层等首事件的时候（非流式交出前扣住，见 reply_hold.go）：这次发送的第一个事件刚放进扣住缓冲，上游已经响应。
	// app 层据此按“收到首个上游事件”记过载判定与额度试探的成功、写扣住的说法，不当作首事件、不转发；ReceivedAt 为放进缓冲的时刻
	EventReplyHeld EventKind = "reply_held"
)

// Event 表示协议核心输出的规范事件
type Event struct {
	Kind                EventKind            `json:"kind"`
	Text                string               `json:"text,omitempty"`
	ToolCall            *FunctionCall        `json:"tool_call,omitempty"`
	ExecutableCode      *ExecutableCode      `json:"executable_code,omitempty"`
	CodeExecutionResult *CodeExecutionResult `json:"code_execution_result,omitempty"`
	Grounding           *GroundingMetadata   `json:"grounding,omitempty"`
	Citation            *Citation            `json:"citation,omitempty"`
	Media               *Media               `json:"media,omitempty"`
	Transcript          *TranscriptMetadata  `json:"transcript,omitempty"`
	Usage               *Usage               `json:"usage,omitempty"`
	FinishReason        string               `json:"finish_reason,omitempty"`
	StopSequence        string               `json:"stop_sequence,omitempty"`
	ProviderModel       string               `json:"provider_model,omitempty"`
	ThoughtSignature    string               `json:"thought_signature,omitempty"`
	// FinishMessage 为上游对结束原因的说明（Gemini API finishMessage，如 MALFORMED_FUNCTION_CALL 的具体问题），没有时为空
	FinishMessage string `json:"finish_message,omitempty"`
	// UpstreamOutputTokens 为上游在这一块报告的累计正文 token（Playground 正文阶段每块都有；0 表示这一块没有），只供降级判定计算出字速度
	UpstreamOutputTokens int64 `json:"-"`
	// UpstreamPromptTokens 为上游在这一块报告的输入 token（0 表示这一块没有），只供降级判定校准"字数 → token"的比例
	UpstreamPromptTokens int64 `json:"-"`
	Err                  error `json:"-"`
	// ContinuationErr 只出现在自动续写（long- 请求，或不带前缀按官网分段的请求）失败后体面结束的结束事件上（见 continuation.go 的 finishGraceful、
	// legacy_long.go 的 legacyFinishFailedRound），为失败的原因：
	// 生成服务不把这次结束当作模型资格验证成功（否则会清掉刚为这次失败写回的冷却）；协议层照常按结束原因处理
	ContinuationErr error `json:"-"`
	// ProviderReason 只出现在抗截断救不回、按 max_tokens 体面结束的结束事件上（见 docs/anti-truncation.md 3.15）：真实原因
	// （interrupted、other、unspecified、malformed_function_call、unexpected_tool_call、malformed_response、too_many_tool_calls、
	// missing_thought_signature、policy_frame；上游拦截续写救不回时为 interrupted），协议层写进 provider_finish_reason；其他结束事件为空
	ProviderReason string `json:"-"`
	// Round 为搜索来源与引用事件所在的上游生成轮次（long- 续写从 0 计，其他事件与普通请求恒为 0）：来源的下标（ChunkIndices）只指向
	// 这个事件自己的 Chunks，协议层的非流式累积按轮次合并多轮来源（docs/anti-truncation.md 3.10.3）
	Round int `json:"-"`
	// ReceivedAt 只出现在扣住后放出的事件上（full- 见 full_output.go，非流式交出前扣住见 reply_hold.go）：事件从上游到达、放进扣住缓冲的时刻。
	// 降级判定按它计算出字速度（整篇一次放出时按放出的时刻算，速度会失真，docs/anti-truncation.md 3.20）；非流式交出前扣住的首个事件另按它记
	// 访问日志的首事件耗时（app 层，full- 照旧按放出的时刻）；其他事件为零值
	ReceivedAt time.Time `json:"-"`
	// FinishUnreadable 为上游的结束原因读不出、由解码器补成 unspecified（见 event.go 的 flushPendingFinish）：可能是本服务没读懂的拦截原因，
	// 抗截断照上游如实结束，不续写、不重新生成（docs/anti-truncation.md 3.4）
	FinishUnreadable bool `json:"-"`
	// CompletedTrailer 只出现在抗截断范围内的结束事件与经 Build 通道的结束事件上（Build 第 4 步起对所有请求，见 stream_break.go 的
	// settleBuildStreamBreak）：完成帧 stop 已经收到、回答已经完整，之后流尾又报错（按正常完成），或完成帧为读不出的结束原因等、按它如实结束之后
	// 流尾又报错（见 completed_trailer.go），为那个流尾错误（*CompletedTrailerError，Finish 为完成帧的结束原因）。协议层照常按结束原因处理；生成服务据此写 WARN 与错误详情，照流内错误处理账号状态，这次结束不算模型资格验证成功
	CompletedTrailer error `json:"-"`
	// TrailingError 只出现在结束事件上：上游在已交给客户端的函数调用之后结束生成（流尾错误、流中断、拦截请求、内容策略类结束原因、
	// long- 续写后续轮次失败），这一轮按 stop 正常结束，原错误或原因留在这里（见 trailing.go）。协议层照常按结束原因处理；生成服务据此
	// 写 WARN、写进访问日志与用量账本的错误详情，上游错误照流内错误的规则处理账号状态
	TrailingError error `json:"-"`
	// AutoSearch 只出现在来源事件（EventGrounding）上：这次发送的 google_search 是本服务自动加的（AUTO_BUILTIN_TOOLS，不是客户端声明、也不是 -online，
	// docs/auto-tools.md 7.1）。Anthropic 入口据此不输出搜索块、不报搜索次数，来源以 Sources: 列表追加在正文末尾；其他入口不看它
	AutoSearch bool `json:"-"`
	// ImageSources 只出现在来源事件（EventGrounding）上：所选账户的目录行属于 NB3 范围。官方把展示图片来源列为图片搜索的使用条件（必须给出图片
	// 所在网页的链接），协议层据此保证每个图片来源都交给客户端（见 api 的 addImageSources）；其他模型的来源照旧
	ImageSources bool `json:"-"`
}

// Service 定义公开协议适配器依赖的最小能力
type Service interface {
	Models(context.Context) ([]Model, error)
	CountTokens(context.Context, TokenCountRequest) (TokenCount, error)
	Generate(context.Context, GenerateRequest) (<-chan Event, error)
}
