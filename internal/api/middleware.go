package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

type accessLogContextKey struct{}

type accessLogMetadata struct {
	mu sync.Mutex
	// parent 只在一个请求里再发的生成自己的那一份上有（见 childAccessLog），为请求的那一份；建立后不再改
	parent       *accessLogMetadata
	admin        AdminService
	method       string
	path         string
	pool         string
	started      bool
	generation   bool
	model        string
	account      string
	channel      string
	finishReason string
	replyHash    string
	servedModel  string
	downgrade    *aistudio.DowngradeDecision
	err          string
	// trailingError 为上游在已交给客户端的函数调用之后结束生成的原因（请求仍按正常完成记录，见 SetAccessLogTrailingError）
	trailingError   string
	canceled        bool
	failureStatus   int
	firstEvent      time.Duration
	firstOutput     time.Duration // 交出这次回复的那次生成首个上游分块到达的时刻（从请求进入服务算起），0 为没有或测不出速度
	upstreamBytes   int64
	usage           *aistudio.Usage
	toolCalls       int
	inputMessages   int
	inputTextChars  int
	inputMedia      int
	inputMediaBytes int64
	inputFiles      int
	temperature     string
	topP            string
	topK            string
	thinking        string
	maxOutputTokens string
	// maxOutputClient 为客户端给出的最大输出（没给时为 0），maxOutputAdjusted 为最近一次尝试发送时采用的、与它不同的值（被下限提高，或按官网分段时被
	// 封顶；没有时为 0，见 SetAccessLogMaxOutputAdjusted）
	maxOutputClient, maxOutputAdjusted int64
	seed                               string
	requestID                          string
	// fallbackFrom 为额度用完改用其他模型（MODEL_FALLBACKS）前的模型，model 为改用后实际使用的模型；没有改用时为空
	fallbackFrom string
	// stopTrailer 为完成帧之后的流尾错误（请求仍按结束事件记录，见 SetAccessLogCompletedTrailer），stopTrailerFinish 为那个完成帧的结束原因
	stopTrailer, stopTrailerFinish string
	// extra 为最后一次尝试的租约借自补充池（EXTRA_POOL，见 SetAccessLogExtra）
	extra bool
	// overloadPaused 为请求被模型过载刹车拒绝、没有发往上游（见 MarkAccessLogOverloadPaused）
	overloadPaused bool
	// startedModel 为写 request.started 时的模型名（客户端请求的名字：协议层已解析名称后缀与 long- 前缀，号池目录里的别名还没换成
	// 正式 ID）；request.finished 在它与最终模型不同时另记 requested_model，403 无权限账户登记记作最近一次请求的请求名
	startedModel string
	// startedAt 为请求进入服务的时间；queueWait 为进入服务到取得最终执行账户的时间
	startedAt time.Time
	queueWait time.Duration
	// proof 为等待并生成 WAA proof 的累计时间
	proof time.Duration
	// attempts 为最终结果之前未成功的上游尝试
	attempts []RequestAttempt
	// authorized 表示请求已通过公开 API key 校验，只有这类请求写入用量账本
	authorized bool
	// warmup 表示 Anthropic max_tokens 为 0 的预热请求（见 MarkAccessLogWarmup）：不调用上游，请求日志照写，不写入用量账本
	warmup bool
	// lastUpstreamEvent 为上游最近一次事件的时刻（UnixNano，0 为还没有事件），由生成服务逐个事件写入（MarkAccessLogUpstreamEvent），
	// 客户端断开时读取，不加锁
	lastUpstreamEvent atomic.Int64
	// disconnect 为客户端断开那一刻的现场（见 requestLoggingMiddleware），没有断开时为 nil
	disconnect *accessDisconnect
	// truncation 为抗截断观测（见 docs/anti-truncation.md 3.17），只在生成请求上由生成服务写入
	truncation accessTruncation
}

// accessTruncation 为一次生成请求的抗截断观测：observed 为生成服务观测过这次请求（SetAccessLogStream 置真，只有生成服务的 startGenerate
// 调它；音频转写等也写生成参数、却不经过它的请求为假）；stream 为客户端要求流式；delivered 为已向客户端交出过正文、思考或调用，outBytes 为
// 已交给客户端的可见正文字节数（失败的请求也有值）；rounds 为合并进回复的上游生成轮数（0 与 1 都表示没有续写），recovery 为续写与救援的
// 结果与触发码；tail 为最终可见正文的结尾形态（v1 口径），tailKind 为新口径的结尾形态；flags 为请求形态标志；interrupts 为中断记录
// （一次中断都没有时为空）。都不含正文
type accessTruncation struct {
	observed   bool
	stream     bool
	delivered  bool
	outBytes   int64
	rounds     int
	recovery   string
	tail       string
	tailKind   string
	flags      string
	interrupts string
}

// accessDisconnect 为请求被取消那一刻的现场，请求结束时转成 RequestDisconnect 写进请求日志
type accessDisconnect struct {
	at time.Time
	// client 为客户端断开了连接（请求的 context 被取消）；为假时是服务端取消（管理端取消请求，或服务停止、重启时关闭的 Live 会话；
	// 其余进行中的请求在停止、重启时按 503 service_stopped 记为失败，不是取消）
	client      bool
	headersSent bool
	bytes       int64
	chunks      int64
	// lastWrite 为最后一次写给客户端的时刻（含心跳与响应头），没写过时为零值
	lastWrite time.Time
	// headerAt 为提交响应头的时刻，没提交时为零值；lastData 为最后一次写出中转会转发的数据（见 dataWrite）的时刻，没写过时为零值
	headerAt time.Time
	lastData time.Time
	// firstEvent 为断开前已收到上游首个事件；upstreamAt 为上游最近一次事件的时刻，没有事件时为零值
	firstEvent bool
	upstreamAt time.Time
	started    time.Time
}

type accessLogSnapshot struct {
	generation      bool
	model           string
	startedModel    string
	account         string
	channel         string
	finishReason    string
	replyHash       string
	servedModel     string
	fallbackFrom    string
	extra           bool
	overloadPaused  bool
	downgrade       *aistudio.DowngradeDecision
	requestErr      string
	trailingError   string
	stopTrailer     string
	trailerFinish   string
	canceled        bool
	failureStatus   int
	firstEvent      time.Duration
	firstOutput     time.Duration // 交出这次回复的那次生成首个上游分块到达的时刻（从请求进入服务算起），0 为没有或测不出速度
	upstreamBytes   int64
	usage           *aistudio.Usage
	toolCalls       int
	inputMessages   int
	inputTextChars  int
	inputMedia      int
	inputMediaBytes int64
	inputFiles      int
	temperature     string
	topP            string
	topK            string
	thinking        string
	maxOutputTokens string
	seed            string
	requestID       string
	queueWait       time.Duration
	proof           time.Duration
	attempts        []RequestAttempt
	authorized      bool
	warmup          bool
	disconnect      *accessDisconnect
	truncation      accessTruncation
}

// accessLogOf 返回 context 上的请求日志数据，没有时为 nil
func accessLogOf(ctx context.Context) *accessLogMetadata {
	metadata, _ := ctx.Value(accessLogContextKey{}).(*accessLogMetadata)
	return metadata
}

// childAccessLog 给同一个请求里再发的一次生成（OpenAI Images 的 n 大于 1）单独一份请求日志数据，读完它的结果后由 absorb 并入请求的那一份。生成服务
// 按“一个请求一次生成”写用量、错误与账户，后一次会盖掉前一次；以错误结束的那次还会在协议层读到错误之后再写一次错误，共用一份时已经成功的请求会
// 被记成失败。请求 ID 相同，不再写 request.started。没有请求日志时返回原来的 context 与 nil
func childAccessLog(ctx context.Context) (context.Context, *accessLogMetadata) {
	parent := accessLogOf(ctx)
	if parent == nil {
		return ctx, nil
	}
	parent.mu.Lock()
	child := &accessLogMetadata{
		parent: parent, started: true, startedAt: time.Now(), startedModel: parent.startedModel, requestID: parent.requestID,
		method: parent.method, path: parent.path, pool: parent.pool, authorized: parent.authorized,
	}
	parent.mu.Unlock()
	return context.WithValue(ctx, accessLogContextKey{}, child), child
}

// absorb 把再发的一次生成的记录并入请求的那一份：用量、上游字节、排队与 proof 时间相加，未成功的上游尝试接在后面；这次生成成功时账户、通道、模型与
// 结束原因改记这一次的，还没有错误时补上它的（图片没有转换格式等，请求照常成功）。生成了几次的请求测不出生成速度，不写
func (metadata *accessLogMetadata) absorb(child *accessLogMetadata, succeeded bool) {
	round := child.snapshot()
	metadata.mu.Lock()
	defer metadata.mu.Unlock()
	metadata.firstOutput = 0
	metadata.upstreamBytes += round.upstreamBytes
	metadata.queueWait += round.queueWait
	metadata.proof += round.proof
	metadata.truncation.outBytes += round.truncation.outBytes
	metadata.attempts = append(metadata.attempts, round.attempts...)
	if round.usage != nil {
		var total aistudio.Usage
		if metadata.usage != nil {
			total = *metadata.usage
		}
		total.InputTokens += round.usage.InputTokens
		total.OutputTokens += round.usage.OutputTokens
		total.ReasoningTokens += round.usage.ReasoningTokens
		total.ToolTokens += round.usage.ToolTokens
		total.TotalTokens += round.usage.TotalTokens
		metadata.usage = &total
	}
	if !succeeded {
		return
	}
	metadata.model, metadata.fallbackFrom = round.model, round.fallbackFrom
	metadata.account, metadata.channel, metadata.extra = round.account, round.channel, round.extra
	metadata.finishReason = round.finishReason
	if round.servedModel != "" {
		metadata.servedModel = round.servedModel
	}
	if metadata.err == "" {
		metadata.err = round.requestErr
	}
}

type accessLogResponseWriter struct {
	http.ResponseWriter
	status   int
	metadata *accessLogMetadata
	// stats 为写给客户端的统计：处理请求的 goroutine 写入，客户端断开时由 context.AfterFunc 的 goroutine 读取，所以用原子值
	stats accessWriteStats
}

// accessWriteStats 统计写给客户端的字节、块数与时刻（UnixNano）
type accessWriteStats struct {
	headerAt  atomic.Int64
	bytes     atomic.Int64
	chunks    atomic.Int64
	pending   atomic.Int64
	lastWrite atomic.Int64
	// lastData 为最后一次写出数据的时刻：只有空白（换行心跳）或只有 SSE 注释（": ping"）的写出不算，中转会丢掉它们
	lastData atomic.Int64
}

func (writer *accessLogResponseWriter) WriteHeader(status int) {
	if writer.status != 0 {
		return
	}
	writer.status = status
	now := time.Now().UnixNano()
	writer.stats.headerAt.Store(now)
	writer.stats.lastWrite.Store(now)
	writer.ResponseWriter.WriteHeader(status)
}

func (writer *accessLogResponseWriter) Write(data []byte) (int, error) {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	written, err := writer.ResponseWriter.Write(data)
	if written > 0 {
		now := time.Now().UnixNano()
		writer.stats.bytes.Add(int64(written))
		writer.stats.pending.Add(int64(written))
		writer.stats.lastWrite.Store(now)
		if dataWrite(data[:written]) {
			writer.stats.lastData.Store(now)
		}
	}
	return written, err
}

// dataWrite 判断一次写出里有没有中转会转发的数据：new-api 等中转逐行读取上游 SSE，只转发 data 行，空行（Gemini 的换行心跳）与
// SSE 注释（OpenAI、Responses、Interactions 的 ": ping"）都被丢弃，传不到中转后面的客户端。有一行不是空白也不以 ":" 开头就算数据
// （SSE 的 data、event 行，非 SSE 响应体的内容）
func dataWrite(data []byte) bool {
	for len(data) > 0 {
		line := data
		if index := bytes.IndexByte(data, '\n'); index >= 0 {
			line, data = data[:index], data[index+1:]
		} else {
			data = nil
		}
		line = bytes.TrimSpace(line)
		if len(line) > 0 && line[0] != ':' {
			return true
		}
	}
	return false
}

// FlushError 记录状态并向响应控制器返回底层刷新错误；上次刷新后写过数据的每次刷新计为一块（SSE 每个事件、Gemini JSON 数组每个元素）
func (writer *accessLogResponseWriter) FlushError() error {
	if writer.status == 0 {
		writer.WriteHeader(http.StatusOK)
	}
	if writer.stats.pending.Swap(0) > 0 {
		writer.stats.chunks.Add(1)
	}
	return http.NewResponseController(writer.ResponseWriter).Flush()
}

// committed 判断响应头是否已经提交
func (writer *accessLogResponseWriter) committed() bool {
	return writer.status != 0
}

// disconnectSnapshot 读取此刻写给客户端的统计与上游最近一次事件，client 为是否客户端断开。可在任意 goroutine 调用
func (writer *accessLogResponseWriter) disconnectSnapshot(client bool) accessDisconnect {
	stats := &writer.stats
	chunks := stats.chunks.Load()
	if stats.pending.Load() > 0 {
		// 写了还没刷新的数据（非流式响应体）按一块计
		chunks++
	}
	snapshot := accessDisconnect{
		at: time.Now(), client: client, headersSent: stats.headerAt.Load() != 0,
		bytes: stats.bytes.Load(), chunks: chunks,
		lastWrite: unixNanoTime(stats.lastWrite.Load()), upstreamAt: unixNanoTime(writer.metadata.lastUpstreamEvent.Load()),
		headerAt: unixNanoTime(stats.headerAt.Load()), lastData: unixNanoTime(stats.lastData.Load()),
	}
	writer.metadata.mu.Lock()
	snapshot.firstEvent = writer.metadata.firstEvent > 0
	snapshot.started = writer.metadata.startedAt
	writer.metadata.mu.Unlock()
	return snapshot
}

func unixNanoTime(value int64) time.Time {
	if value == 0 {
		return time.Time{}
	}
	return time.Unix(0, value)
}

func (writer *accessLogResponseWriter) Unwrap() http.ResponseWriter {
	return writer.ResponseWriter
}

func (writer *accessLogResponseWriter) setError(message string) {
	writer.metadata.setError(message)
}

func (metadata *accessLogMetadata) setTarget(model string, account string) {
	metadata.mu.Lock()
	if model = strings.TrimSpace(model); model != "" {
		metadata.model = strings.TrimPrefix(model, "models/")
	}
	if account = strings.TrimSpace(account); account != "" {
		metadata.account = account
	}
	metadata.mu.Unlock()
	metadata.start(false)
}

func (metadata *accessLogMetadata) start(force bool) {
	metadata.mu.Lock()
	if metadata.started || !force && metadata.account == "" {
		metadata.mu.Unlock()
		return
	}
	metadata.started = true
	metadata.startedModel = metadata.model
	admin := metadata.admin
	entry := AccessLog{
		Method: metadata.method, Path: metadata.path, Pool: metadata.pool, Model: metadata.model, Account: metadata.account, Channel: metadata.channel,
		Extra:       metadata.extra,
		Temperature: metadata.temperature, TopP: metadata.topP, TopK: metadata.topK, Thinking: metadata.thinking,
		MaxOutputTokens: metadata.maxOutputLocked(), Seed: metadata.seed, Generation: metadata.generation, RequestID: metadata.requestID,
		InputMessages: metadata.inputMessages, InputTextChars: metadata.inputTextChars,
		InputMedia: metadata.inputMedia, InputMediaBytes: metadata.inputMediaBytes, InputFiles: metadata.inputFiles,
	}
	metadata.mu.Unlock()
	if admin != nil {
		admin.RecordAccessStart(entry)
	}
}

func (metadata *accessLogMetadata) setError(message string) {
	message = strings.TrimSpace(message)
	if message == "" {
		return
	}
	metadata.mu.Lock()
	metadata.err = message
	metadata.mu.Unlock()
}

// setErrorIfEmpty 只在还没有记录错误时写入：运行时写入的完整错误链优先
func (metadata *accessLogMetadata) setErrorIfEmpty(message string) {
	message = strings.TrimSpace(message)
	if message == "" {
		return
	}
	metadata.mu.Lock()
	if metadata.err == "" {
		metadata.err = message
	}
	metadata.mu.Unlock()
}

func (metadata *accessLogMetadata) setRequestError(err error) {
	if err == nil {
		return
	}
	metadata.mu.Lock()
	metadata.err = strings.TrimSpace(err.Error())
	metadata.canceled = errors.Is(err, context.Canceled)
	if metadata.canceled {
		metadata.failureStatus = 499
	} else {
		// 与返回给客户端的状态码一致（号池内部的 401/403 等已按官方格式改为 503；指明模型时没有账户支持按 404）
		metadata.failureStatus = publicErrorFor(err, metadata.model).Status
	}
	metadata.mu.Unlock()
}

// setPanic 记下处理请求时恢复的 panic：请求按 500 失败记录
func (metadata *accessLogMetadata) setPanic(err error) {
	metadata.mu.Lock()
	metadata.err = panicSummary(err)
	metadata.canceled = false
	metadata.failureStatus = http.StatusInternalServerError
	metadata.mu.Unlock()
}

// markDisconnect 记下客户端断开那一刻的现场（只记第一次）
func (metadata *accessLogMetadata) markDisconnect(snapshot accessDisconnect) {
	metadata.mu.Lock()
	if metadata.disconnect == nil {
		metadata.disconnect = &snapshot
	}
	metadata.mu.Unlock()
}

func (metadata *accessLogMetadata) setFinishReason(reason string) {
	metadata.mu.Lock()
	metadata.finishReason = strings.TrimSpace(reason)
	metadata.mu.Unlock()
}

// SetAccessLogServedModel 写入上游标明的实际服务模型（只在与请求的模型系列不同时写）
func SetAccessLogServedModel(ctx context.Context, model string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.servedModel = strings.TrimSpace(model)
		metadata.mu.Unlock()
	}
}

// SetAccessLogModelFallback 记下额度用完改用其他模型（MODEL_FALLBACKS，见 app/model_fallback.go）：请求日志与用量账本的模型改记 target，
// 请求日志另记改用前的 from。target 为空时只把模型恢复为 from、清除改用标记（改用之后仍按源模型的错误结束时用 RestoreAccessLogSource，
// 模型、改用标记与账户、通道在同一把锁内一起恢复）
func SetAccessLogModelFallback(ctx context.Context, from string, target string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		if target == "" {
			metadata.model, metadata.fallbackFrom = strings.TrimPrefix(strings.TrimSpace(from), "models/"), ""
		} else {
			metadata.model, metadata.fallbackFrom = strings.TrimPrefix(strings.TrimSpace(target), "models/"), strings.TrimSpace(from)
		}
		metadata.mu.Unlock()
	}
}

// AccessLogTarget 返回请求日志当前记下的账户与通道（额度用完改用其他模型时记下源模型运行结束时的值，见 RestoreAccessLogSource）
func AccessLogTarget(ctx context.Context) (string, string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		defer metadata.mu.Unlock()
		return metadata.account, metadata.channel
	}
	return "", ""
}

// AccessLogSource 为额度用完改用其他模型之前、源模型运行结束时请求日志记下的值（见 RestoreAccessLogSource）：账户与通道可以为空（源模型候选全部冷却、
// 一次也没有发出），Config 为源模型的生成参数，MaxOutputAdjusted 为最大输出采用的、与客户端的值不同的值（没有不同、没有发出时为 0）
type AccessLogSource struct {
	Model, Account, Channel string
	Config                  aistudio.GenerationConfig
	MaxOutputAdjusted       int64
}

// RestoreAccessLogSource 把请求日志与用量账本的模型恢复为源模型、清除改用标记（fallback_from），账户、通道与生成参数恢复为 source 里的值：
// 额度用完改用其他模型、所有目标也都不可用而按源模型的错误结束时，恢复为源模型运行结束时的值，不记成目标模型最后用过的账户、通道与参数（seed 改用时
// 没有改，不用恢复）。各项在同一把锁内写入：访问日志随时可能取快照（例如客户端断开 499 时立即取），不会记下模型已是源模型、没有 fallback_from，
// 账户与通道却还是目标模型的一半状态
func RestoreAccessLogSource(ctx context.Context, source AccessLogSource) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.model, metadata.fallbackFrom = strings.TrimPrefix(strings.TrimSpace(source.Model), "models/"), ""
		metadata.account, metadata.channel = strings.TrimSpace(source.Account), strings.TrimSpace(source.Channel)
		metadata.setModelConfigLocked(source.Config, source.MaxOutputAdjusted)
		metadata.mu.Unlock()
	}
}

// TagAccessLogAttempts 给已记下、还没有写模型的上游尝试记上 model：额度用完改用其他模型时，第一次真正改用时（追加改用备注之前）把改用前
// 源模型的尝试记源模型，之后目标模型的尝试在记下时就写目标模型（见 RequestAttempt.Model）；目标都被跳过、没有改用时不调用
func TagAccessLogAttempts(ctx context.Context, model string) {
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	if model == "" {
		return
	}
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		for index := range metadata.attempts {
			if metadata.attempts[index].Model == "" {
				metadata.attempts[index].Model = model
			}
		}
		metadata.mu.Unlock()
	}
}

// SetAccessLogDowngrade 写入降级判定的依据（只有被拦截的模型才有；同一请求多次写入时保留最后一次）
func SetAccessLogDowngrade(ctx context.Context, decision aistudio.DowngradeDecision) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.downgrade = &decision
		metadata.mu.Unlock()
	}
}

// SetAccessLogReplyHash 写入回复正文的指纹（只用于判断两次回复是否相同，不保存内容）
func SetAccessLogReplyHash(ctx context.Context, hash string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.replyHash = hash
		metadata.mu.Unlock()
	}
}

func (metadata *accessLogMetadata) setGenerationResult(
	usage *aistudio.Usage,
	toolCalls int,
) {
	metadata.mu.Lock()
	if usage != nil {
		value := *usage
		metadata.usage = &value
	}
	metadata.toolCalls = toolCalls
	metadata.mu.Unlock()
}

func (metadata *accessLogMetadata) setGenerationConfig(config aistudio.GenerationConfig) {
	metadata.mu.Lock()
	metadata.generation = true
	metadata.setModelConfigLocked(config, 0)
	metadata.seed = formatLogInt(config.Seed)
	metadata.mu.Unlock()
}

// setModelConfigLocked 写入 seed 以外的生成参数，adjusted 为最大输出采用的、与客户端的值不同的值（没有不同、还没发送时为 0）；调用方持有 metadata.mu
func (metadata *accessLogMetadata) setModelConfigLocked(config aistudio.GenerationConfig, adjusted int64) {
	metadata.temperature = formatLogFloat(config.Temperature)
	metadata.topP = formatLogFloat(config.TopP)
	metadata.topK = formatLogTopK(config.TopK)
	metadata.thinking = formatLogThinking(config)
	metadata.maxOutputTokens, metadata.maxOutputClient = formatLogInt(config.MaxOutputTokens), 0
	if config.MaxOutputTokens != nil {
		metadata.maxOutputClient = *config.MaxOutputTokens
	}
	metadata.maxOutputAdjusted = adjusted
}

// maxOutputLocked 返回最大输出一栏：客户端的值（没给时为“默认”），发送时被下限提高时追加“，已提高到 N”，按官网分段时被封顶追加“，已封顶到 N”，
// long-、full- 请求按总上限（LONG_OUTPUT_MAX_TOKENS）发送时照两者的大小写其中一种
// （tools/diag_truncation.sh 按这两种写法取实际值，tools/diag_regen.sh 去掉它们只留客户端的值）；调用方持有 metadata.mu
func (metadata *accessLogMetadata) maxOutputLocked() string {
	if metadata.maxOutputAdjusted <= 0 {
		return metadata.maxOutputTokens
	}
	verb := "，已提高到 "
	if metadata.maxOutputAdjusted < metadata.maxOutputClient {
		verb = "，已封顶到 "
	}
	return metadata.maxOutputTokens + verb + strconv.FormatInt(metadata.maxOutputAdjusted, 10)
}

// SetAccessLogMaxOutputAdjusted 记下这次尝试发送时采用的最大输出 adjusted：被下限（MIN_OUTPUT_TOKENS）提高到的值（不超过所选账户的模型上限），不带前缀的
// 请求按官网分段时封顶到的总上限，或 long-、full- 请求的总上限（与客户端的值不同时），都没有时为 0。每次尝试都写，请求日志以最后一次尝试
// 为准。还没有发送过时不写（request.started 只有客户端的值）
func SetAccessLogMaxOutputAdjusted(ctx context.Context, adjusted int64) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.maxOutputAdjusted = adjusted
		metadata.mu.Unlock()
	}
}

// AccessLogMaxOutputAdjusted 返回请求日志当前记下的 SetAccessLogMaxOutputAdjusted 的值（额度用完改用其他模型时记下源模型运行结束时的值，见 RestoreAccessLogSource）
func AccessLogMaxOutputAdjusted(ctx context.Context) int64 {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		defer metadata.mu.Unlock()
		return metadata.maxOutputAdjusted
	}
	return 0
}

// SetAccessLogFallbackConfig 额度用完改用其他模型时改记按目标模型整理过的生成参数（思考强度按目标模型重新映射）。seed 不随模型变，保留原来的值与
// 已追加的说明（“（已忽略）”“已加随机后缀”，见 MarkAccessLogSeedIgnored、MarkAccessLogSeedNote）；最大输出的“已提高到”“已封顶到”等目标模型发送时再写
func SetAccessLogFallbackConfig(ctx context.Context, config aistudio.GenerationConfig) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.setModelConfigLocked(config, 0)
		metadata.mu.Unlock()
	}
}

// MarkAccessLogSeedNote 在 seed 记录后追加说明（如"重复提示词已加随机后缀"）
func MarkAccessLogSeedNote(ctx context.Context, note string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		if metadata.seed == "" {
			metadata.seed = note
		} else {
			metadata.seed += "，" + note
		}
		metadata.mu.Unlock()
	}
}

// MarkAccessLogSeedRandom 标记本次使用了服务生成的随机 seed（客户端未传，或已按配置忽略）
func MarkAccessLogSeedRandom(ctx context.Context, seed int64) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		// 记下实际发送的 seed 值，排查重复回复时可以确认两次请求的 seed 是否真的不同
		value := "随机 " + strconv.FormatInt(seed, 10)
		metadata.mu.Lock()
		if metadata.seed == "" || metadata.seed == "默认" {
			metadata.seed = value
		} else {
			metadata.seed += "，改用" + value
		}
		metadata.mu.Unlock()
	}
}

// MarkAccessLogSeedIgnored 标记客户端传入的 seed 已按配置忽略
func MarkAccessLogSeedIgnored(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.seed += "（已忽略）"
		metadata.mu.Unlock()
	}
}

func (metadata *accessLogMetadata) setGenerationInput(request aistudio.GenerateRequest) {
	textChars := utf8.RuneCountInString(request.System)
	media := 0
	var mediaBytes int64
	files := 0
	for _, content := range request.Contents {
		for _, part := range content.Parts {
			textChars += utf8.RuneCountInString(part.Text)
			if part.InlineData != nil {
				media++
				mediaBytes += int64(len(part.InlineData.Data))
			}
			if part.ExternalMedia != nil {
				media++
			}
			if part.File != nil {
				files++
			}
		}
	}
	metadata.mu.Lock()
	// 生成请求没有 ID 时保留请求日志生成的 ID：账本按 ID 去重，空 ID 的记录会互相覆盖
	if id := strings.TrimSpace(request.ID); id != "" {
		metadata.requestID = id
	}
	metadata.inputMessages = len(request.Contents)
	metadata.inputTextChars = textChars
	metadata.inputMedia = media
	metadata.inputMediaBytes = mediaBytes
	metadata.inputFiles = files
	metadata.mu.Unlock()
}

func (metadata *accessLogMetadata) setUpstreamBytes(bytes int64) {
	metadata.mu.Lock()
	metadata.upstreamBytes = bytes
	metadata.mu.Unlock()
}

func (metadata *accessLogMetadata) setFirstEvent(firstEvent time.Duration) {
	metadata.mu.Lock()
	if metadata.firstEvent == 0 {
		metadata.firstEvent = firstEvent
	}
	metadata.mu.Unlock()
}

func (metadata *accessLogMetadata) snapshot() accessLogSnapshot {
	metadata.mu.Lock()
	snapshot := accessLogSnapshot{
		generation: metadata.generation,
		model:      metadata.model, startedModel: metadata.startedModel, account: metadata.account, channel: metadata.channel, finishReason: metadata.finishReason, replyHash: metadata.replyHash, servedModel: metadata.servedModel, downgrade: metadata.downgrade,
		requestErr: metadata.err, trailingError: metadata.trailingError, canceled: metadata.canceled, fallbackFrom: metadata.fallbackFrom,
		stopTrailer: metadata.stopTrailer, trailerFinish: metadata.stopTrailerFinish, extra: metadata.extra, overloadPaused: metadata.overloadPaused,
		failureStatus: metadata.failureStatus,
		firstEvent:    metadata.firstEvent, firstOutput: metadata.firstOutput,
		upstreamBytes: metadata.upstreamBytes, usage: metadata.usage, toolCalls: metadata.toolCalls,
		inputMessages: metadata.inputMessages, inputTextChars: metadata.inputTextChars,
		inputMedia: metadata.inputMedia, inputMediaBytes: metadata.inputMediaBytes, inputFiles: metadata.inputFiles,
		temperature: metadata.temperature, topP: metadata.topP, topK: metadata.topK,
		thinking: metadata.thinking, maxOutputTokens: metadata.maxOutputLocked(), seed: metadata.seed, requestID: metadata.requestID,
		queueWait: metadata.queueWait, proof: metadata.proof,
		attempts: slices.Clone(metadata.attempts), authorized: metadata.authorized, warmup: metadata.warmup, disconnect: metadata.disconnect,
		truncation: metadata.truncation,
	}
	metadata.mu.Unlock()
	return snapshot
}

// id 返回请求日志使用的请求 ID
func (metadata *accessLogMetadata) id() string {
	metadata.mu.Lock()
	defer metadata.mu.Unlock()
	return metadata.requestID
}

// isWarmup 判断请求是否已标记为预热请求（见 MarkAccessLogWarmup）
func (metadata *accessLogMetadata) isWarmup() bool {
	metadata.mu.Lock()
	defer metadata.mu.Unlock()
	return metadata.warmup
}

// MarkAccessLogScheduled 记录请求从进入服务到取得本次执行账户的排队时间（换号重试时以最后一次为准）
func MarkAccessLogScheduled(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		if !metadata.startedAt.IsZero() {
			metadata.queueWait = time.Since(metadata.startedAt)
		}
		metadata.mu.Unlock()
	}
}

// MarkAccessLogOverloadPaused 标记请求被模型过载刹车拒绝、没有发往上游（见 aistudio.ModelOverloadPaused）：请求日志与用量账本把这类 503
// 单独记为 overload_paused，不与到过上游的过载失败和其他本地 503 混在一起（见 app 的 requestOutcome）
func MarkAccessLogOverloadPaused(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.overloadPaused = true
		metadata.mu.Unlock()
	}
}

// markAccessLogAuthorized 标记请求已通过公开 API key 校验
func markAccessLogAuthorized(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.authorized = true
		metadata.mu.Unlock()
	}
}

// MarkAccessLogWarmup 标记请求为 Anthropic max_tokens 为 0 的预热请求，并写入请求的模型（没有账户）：预热不调用上游、不占额度，
// 请求日志照常写一行（带模型，便于辨认），用量账本不记（与 token 计数请求一样，见 app 的 ledgerEntry），
// 不然用量页的请求数与成功数虚增、耗时分位被约 1 ms 的记录拉低，请求记录里还会多出没有账户的“请求完成”
func MarkAccessLogWarmup(ctx context.Context, model string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.warmup = true
		metadata.mu.Unlock()
		metadata.setTarget(model, "")
	}
}

// AddAccessLogAttempt 追加一次未成功的上游尝试
func AddAccessLogAttempt(ctx context.Context, attempt RequestAttempt) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.attempts = append(metadata.attempts, attempt)
		metadata.mu.Unlock()
	}
}

// AddAccessLogProof 累计请求等待并生成 WAA proof 的时间
func AddAccessLogProof(ctx context.Context, duration time.Duration) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.proof += duration
		metadata.mu.Unlock()
	}
}

// MarkAccessLogUpstreamEvent 记下上游最近一次事件的时刻（生成服务每转发一个上游事件调用一次）：客户端断开时据此写出断开前上游静默了多久
func MarkAccessLogUpstreamEvent(ctx context.Context) {
	now := time.Now().UnixNano()
	for metadata := accessLogOf(ctx); metadata != nil; metadata = metadata.parent {
		metadata.lastUpstreamEvent.Store(now)
	}
}

// SetAccessLogFirstEvent 写入首个上游语义事件耗时
func SetAccessLogFirstEvent(ctx context.Context, firstEvent time.Duration) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.setFirstEvent(firstEvent)
	}
}

// SetAccessLogFirstOutput 写入交出这次回复的那次生成首个上游分块到达的时刻 at（请求日志的生成速度只计它之后，见
// RequestLogUsage.GenerationTokensPerSecond）；at 为零值时清除（只有一个分块，测不出速度）。重复写入时以最后一次为准
func SetAccessLogFirstOutput(ctx context.Context, at time.Time) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.firstOutput = 0
		if !at.IsZero() && !metadata.startedAt.IsZero() {
			metadata.firstOutput = max(at.Sub(metadata.startedAt), time.Nanosecond)
		}
		metadata.mu.Unlock()
	}
}

// SetAccessLogGenerationConfig 写入生成请求采用的参数
func SetAccessLogGenerationConfig(ctx context.Context, config aistudio.GenerationConfig) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.setGenerationConfig(config)
	}
}

// SetAccessLogGenerationInput 写入生成请求输入摘要
func SetAccessLogGenerationInput(ctx context.Context, request aistudio.GenerateRequest) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.setGenerationInput(request)
	}
}

// SetAccessLogUpstreamBytes 写入上游响应体字节数
func SetAccessLogUpstreamBytes(ctx context.Context, bytes int64) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.setUpstreamBytes(bytes)
	}
}

// AccessLogRequestInfo 返回请求日志记下的接口路径（带 /ultra、/pro、/trace 前缀，与 request.finished 的 path 相同）与 request.started 写下的
// 模型名（见 accessLogMetadata.startedModel）。不经公开 API 进入的调用（没有请求日志）都为空；还没写 request.started 时模型名为空
func AccessLogRequestInfo(ctx context.Context) (string, string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		defer metadata.mu.Unlock()
		return metadata.path, metadata.startedModel
	}
	return "", ""
}

// StartAccessLog 立即写入已经完成解析的请求开始记录
func StartAccessLog(ctx context.Context) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.start(true)
	}
}

func formatLogFloat(value *float64) string {
	if value == nil {
		return "默认"
	}
	return strconv.FormatFloat(*value, 'f', -1, 64)
}

func formatLogInt(value *int64) string {
	if value == nil {
		return "默认"
	}
	return strconv.FormatInt(*value, 10)
}

func formatLogTopK(value *int) string {
	if value == nil {
		return "默认"
	}
	return strconv.Itoa(*value)
}

func formatLogThinking(config aistudio.GenerationConfig) string {
	if effort := strings.TrimSpace(config.ReasoningEffort); effort != "" {
		return effort
	}
	if config.ThinkingBudget != nil {
		return "预算" + strconv.FormatInt(*config.ThinkingBudget, 10)
	}
	return "默认"
}

// SetAccessLogTarget 写入请求实际使用的模型与账户
func SetAccessLogTarget(ctx context.Context, model string, account string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.setTarget(model, account)
	}
}

// SetAccessLogExtra 写入这次尝试的租约是否借自补充池（EXTRA_POOL）：每次尝试都写，请求日志与 /trace 的结果以最后一次尝试为准
// （中途借过、最后由主号池服务的请求为 false）。没有借用的请求写 false，与不调用相同（JSON 里 extra 为 omitempty）
func SetAccessLogExtra(ctx context.Context, extra bool) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.extra = extra
		metadata.mu.Unlock()
	}
}

// SetAccessLogChannel 写入请求实际使用的上游通道
func SetAccessLogChannel(ctx context.Context, channel string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.channel = strings.TrimSpace(channel)
		metadata.mu.Unlock()
	}
}

// SetAccessLogError 写入请求最终错误
func SetAccessLogError(ctx context.Context, err error) {
	if err == nil {
		return
	}
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.setRequestError(err)
	}
}

// SetAccessLogTrailingError 写入上游在已交给客户端的函数调用之后结束生成的原因（结束事件的 TrailingError，见 aistudio/trailing.go）：
// 请求仍按正常完成记录，原因只作为请求日志与用量账本的错误详情
func SetAccessLogTrailingError(ctx context.Context, err error) {
	if err == nil {
		return
	}
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.trailingError = strings.TrimSpace(err.Error())
		metadata.mu.Unlock()
	}
}

// SetAccessLogCompletedTrailer 写入完成帧之后的流尾错误（结束事件的 CompletedTrailer，见 aistudio/completed_trailer.go）与那个完成帧的
// 结束原因 finish（空为 stop：回答已完整，抗截断判定表第 15 行）：请求仍按交给客户端的结束事件记录，原因只作为请求日志与用量账本的错误详情
func SetAccessLogCompletedTrailer(ctx context.Context, err error, finish string) {
	if err == nil {
		return
	}
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		metadata.stopTrailer = strings.TrimSpace(err.Error())
		metadata.stopTrailerFinish = strings.TrimSpace(finish)
		metadata.mu.Unlock()
	}
}

// SetAccessLogFinishReason 写入生成请求的上游终止原因
func SetAccessLogFinishReason(ctx context.Context, reason string) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.setFinishReason(reason)
	}
}

// updateTruncation 在锁内改写抗截断观测；ctx 上没有访问日志时什么也不做
func updateTruncation(ctx context.Context, update func(*accessTruncation)) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.mu.Lock()
		update(&metadata.truncation)
		metadata.mu.Unlock()
	}
}

// SetAccessLogStream 写入客户端是否要求流式响应（账本 stream 列、request.finished 的 stream），同时记下生成服务观测过这次请求
// （账本的 stream、delivered 据此写 0 或 1，没有观测过的写 -1）
func SetAccessLogStream(ctx context.Context, stream bool) {
	updateTruncation(ctx, func(truncation *accessTruncation) { truncation.observed, truncation.stream = true, stream })
}

// SetAccessLogDelivery 写入是否已向客户端交出过正文、思考或调用，以及已交给客户端的可见正文字节数（失败的请求也写）
func SetAccessLogDelivery(ctx context.Context, delivered bool, outBytes int64) {
	updateTruncation(ctx, func(truncation *accessTruncation) { truncation.delivered, truncation.outBytes = delivered, outBytes })
}

// SetAccessLogRecovery 写入合并进回复的上游生成轮数与续写、救援的结果（格式见 docs/anti-truncation.md 3.17 的 recovery 列）
func SetAccessLogRecovery(ctx context.Context, rounds int, recovery string) {
	updateTruncation(ctx, func(truncation *accessTruncation) {
		truncation.rounds, truncation.recovery = rounds, strings.TrimSpace(recovery)
	})
}

// SetAccessLogTail 写入最终可见正文的两个结尾形态（不含内容）：tail 为 v1 口径（空串为没有正文，其余为 fence、tag、end、open），
// kind 为新口径（账本 tail_kind，取值见 internal/replytail 的包注释）
func SetAccessLogTail(ctx context.Context, tail string, kind string) {
	updateTruncation(ctx, func(truncation *accessTruncation) { truncation.tail, truncation.tailKind = tail, kind })
}

// SetAccessLogRequestFlags 写入请求形态标志（逗号分隔，只有标志，不含命中的文字）
func SetAccessLogRequestFlags(ctx context.Context, flags string) {
	updateTruncation(ctx, func(truncation *accessTruncation) { truncation.flags = flags })
}

// SetAccessLogInterrupts 写入本请求的中断记录（一次中断都没有时为空，见 aistudio.InterruptRecord）
func SetAccessLogInterrupts(ctx context.Context, interrupts string) {
	updateTruncation(ctx, func(truncation *accessTruncation) { truncation.interrupts = interrupts })
}

// SetAccessLogGenerationResult 写入生成流的完成摘要
func SetAccessLogGenerationResult(
	ctx context.Context,
	usage *aistudio.Usage,
	toolCalls int,
) {
	if metadata, ok := ctx.Value(accessLogContextKey{}).(*accessLogMetadata); ok {
		metadata.setGenerationResult(usage, toolCalls)
	}
}

func requestLoggingMiddleware(admin AdminService, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		// Ultra 路由与 Pro 路由的请求在管理日志里显示带 /ultra、/pro 前缀的路径，并标记号池（ultra、pro）；普通路径号池为空
		path := routePoolPrefix(r) + r.URL.Path
		pool := routePoolLabel(r)
		if aistudio.TraceFromContext(r.Context()) != nil {
			// 排查路由的请求在管理日志里显示带 /trace 前缀的路径（/trace/ultra/...、/trace/pro/... 保持原顺序）
			path = tracePrefix + path
		}
		metadata := &accessLogMetadata{admin: admin, method: r.Method, path: path, pool: pool, requestID: newID("req"), startedAt: started}
		writer := &accessLogResponseWriter{ResponseWriter: w, metadata: metadata}
		// 每个请求另挂一份改用模型的记录：生成服务额度用完改用其他模型时写入，协议层据此在响应里报告实际使用的模型（见 servedModel）
		ctx := aistudio.ContextWithModelSwitch(context.WithValue(r.Context(), accessLogContextKey{}, metadata), aistudio.NewModelSwitch())
		request := r.WithContext(ctx)
		// 客户端断开（请求的 context 被取消）那一刻记下现场：是否已提交响应头、已写出多少、多久没写出、上游多久没有事件。
		// 处理函数返回后 net/http 也会取消 context，所以返回前先停止观察；观察已经开始时等它记完
		watched := make(chan struct{})
		stopWatch := context.AfterFunc(r.Context(), func() {
			defer close(watched)
			metadata.markDisconnect(writer.disconnectSnapshot(true))
		})
		aborted := serveRecovering(next, writer, request)
		// 停止观察之后只读一次 r.Context() 的结果，下面的补记与 499 判定都按它：处理函数正常返回之后才断开的不算取消
		watchStopped := stopWatch()
		requestErr := r.Context().Err()
		if !watchStopped {
			<-watched
		} else if requestErr != nil {
			// 观察还没被通知到就被停下：r.Context() 取消时先设好 Err、关闭 Done，再按 map 顺序逐个通知子 context，
			// 处理函数可能先看到取消并返回，赶在这个观察被通知之前。r.Context() 已经取消（本服务不设 BaseContext，处理函数
			// 返回之前只有客户端断开会取消它），同样按客户端断开记下现场，不当成服务端取消
			metadata.markDisconnect(writer.disconnectSnapshot(true))
		}
		status := writer.status
		if status == 0 {
			status = http.StatusOK
		}
		snapshot := metadata.snapshot()
		var disconnect *RequestDisconnect
		if snapshot.canceled || errors.Is(requestErr, context.Canceled) {
			status = 499
			// 客户端没有断开却以取消结束：管理端取消了请求，或服务停止、重启时关闭了已建立的 Live 会话
			moment := snapshot.disconnect
			if moment == nil {
				service := writer.disconnectSnapshot(false)
				moment = &service
			}
			disconnect = moment.report()
		} else if status < http.StatusBadRequest && snapshot.failureStatus >= http.StatusBadRequest {
			status = snapshot.failureStatus
		}
		if trace := aistudio.TraceFromContext(r.Context()); trace != nil {
			// 排查记录里保留管理日志的请求结果与内部详细错误（客户端只收到官方措辞）
			trace.SetOutcome(aistudio.TraceOutcome{
				Status: status, LatencyMS: float64(time.Since(started)) / float64(time.Millisecond),
				Model: snapshot.model, Account: snapshot.account, Channel: snapshot.channel,
				FinishReason: snapshot.finishReason, Seed: snapshot.seed, Error: snapshot.requestErr, Canceled: snapshot.canceled,
				ServedModel: snapshot.servedModel, Downgrade: snapshot.downgrade,
			})
		}
		if admin != nil {
			admin.RecordAccessLog(AccessLog{
				Status: status, Latency: time.Since(started), FirstEvent: snapshot.firstEvent, FirstOutput: snapshot.firstOutput,
				QueueWait: snapshot.queueWait, Proof: snapshot.proof,
				UpstreamBytes: snapshot.upstreamBytes, Usage: snapshot.usage, ToolCalls: snapshot.toolCalls,
				InputMessages: snapshot.inputMessages, InputTextChars: snapshot.inputTextChars,
				InputMedia: snapshot.inputMedia, InputMediaBytes: snapshot.inputMediaBytes, InputFiles: snapshot.inputFiles,
				Temperature: snapshot.temperature, TopP: snapshot.topP, TopK: snapshot.topK,
				Thinking: snapshot.thinking, MaxOutputTokens: snapshot.maxOutputTokens, Seed: snapshot.seed,
				RequestID: snapshot.requestID, Pool: pool,
				Method: r.Method, Path: path, Model: snapshot.model, RequestedModel: snapshot.startedModel, Account: snapshot.account, Channel: snapshot.channel,
				FinishReason: snapshot.finishReason, ReplyHash: snapshot.replyHash, Error: snapshot.requestErr, TrailingError: snapshot.trailingError,
				ServedModel: snapshot.servedModel, Downgrade: snapshot.downgrade, FallbackFrom: snapshot.fallbackFrom, Extra: snapshot.extra,
				Canceled: snapshot.canceled, Generation: snapshot.generation, Attempts: snapshot.attempts, OverloadPaused: snapshot.overloadPaused,
				CompletedTrailer: snapshot.stopTrailer, CompletedTrailerFinish: snapshot.trailerFinish, Authorized: snapshot.authorized, Warmup: snapshot.warmup, Disconnect: disconnect,
				TruncationObserved: snapshot.truncation.observed, Stream: snapshot.truncation.stream,
				Delivered: snapshot.truncation.delivered, OutBytes: snapshot.truncation.outBytes,
				Rounds: snapshot.truncation.rounds, Recovery: snapshot.truncation.recovery, Tail: snapshot.truncation.tail,
				TailKind: snapshot.truncation.tailKind, RequestFlags: snapshot.truncation.flags, Interrupts: snapshot.truncation.interrupts,
			})
		}
		if aborted {
			// 处理函数主动中止连接（http.ErrAbortHandler），或响应头提交后 panic：请求日志写完后交给 net/http 中止连接（不再打印栈）
			panic(http.ErrAbortHandler)
		}
	})
}

// rightAfterHeadersWindow 为“写响应头后立即断开”的时限（见 RequestDisconnect.RightAfterHeaders）：中转发现它的客户端已走、关闭到本服务的连接
// 只要一个往返，1 秒足够
const rightAfterHeadersWindow = time.Second

// report 转成请求日志里的断开现场
func (moment *accessDisconnect) report() *RequestDisconnect {
	report := &RequestDisconnect{
		Initiator: "service", Phase: "before_first_event", HeadersSent: moment.headersSent,
		WrittenBytes: moment.bytes, WrittenChunks: moment.chunks,
		ElapsedMS: durationMS(moment.at.Sub(moment.started)),
	}
	if moment.client {
		report.Initiator = "client"
	}
	if moment.firstEvent {
		report.Phase = "mid_stream"
	}
	lastWrite := moment.lastWrite
	if lastWrite.IsZero() {
		lastWrite = moment.started
	}
	report.SinceLastWriteMS = durationMS(moment.at.Sub(lastWrite))
	if !moment.lastData.IsZero() {
		since := durationMS(moment.at.Sub(moment.lastData))
		report.SinceLastDataWriteMS = &since
	}
	if !moment.headerAt.IsZero() {
		since := moment.at.Sub(moment.headerAt)
		sinceMS := durationMS(since)
		report.SinceHeadersSentMS = &sinceMS
		report.RightAfterHeaders = moment.client && since < rightAfterHeadersWindow
	}
	if !moment.upstreamAt.IsZero() {
		since := durationMS(moment.at.Sub(moment.upstreamAt))
		report.SinceUpstreamEventMS = &since
	}
	return report
}

// durationMS 把时长换成毫秒（保留一位小数，负值按 0）
func durationMS(duration time.Duration) float64 {
	if duration < 0 {
		return 0
	}
	return float64(duration.Round(100*time.Microsecond)) / float64(time.Millisecond)
}

func setAccessLogResponseError(w http.ResponseWriter, message string) {
	if writer, ok := w.(interface{ setError(string) }); ok {
		writer.setError(message)
	}
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-Key, X-Goog-API-Key, Api-Key, Anthropic-Version, Anthropic-Beta")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// loopbackHost 判断 Host 或 Origin 主机名是否为 localhost 或回环地址
func loopbackHost(host string) bool {
	name := host
	if hostname, _, err := net.SplitHostPort(host); err == nil {
		name = hostname
	}
	name = strings.Trim(name, "[]")
	if strings.EqualFold(name, "localhost") {
		return true
	}
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}

// browserOriginMiddleware 在没有配置自定义 API key 时拒绝外部网页与 null 来源的浏览器请求。
// 默认密钥随源码公开，等同于没有密钥：任何网页都能在用户浏览器里带着它调用本机接口，因此仍按来源拦截
func browserOriginMiddleware(requiredKey func() string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if key := requiredKey(); key != "" && key != config.DefaultProxyAPIKey {
			next.ServeHTTP(w, r)
			return
		}
		originValue := strings.TrimSpace(r.Header.Get("Origin"))
		if originValue == "" {
			next.ServeHTTP(w, r)
			return
		}
		origin, err := url.Parse(originValue)
		webOrigin := err != nil || originValue == "null" || origin.Scheme == "http" || origin.Scheme == "https"
		if webOrigin && (err != nil || !loopbackHost(origin.Host)) {
			writeAuthError(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// maxPublicBodyBytes 为公开接口请求体上限，可容纳 Base64 编码后的最大文件
const maxPublicBodyBytes = openAIFileMaxBytes/3*4 + openAIFileRequestOverhead

// bodyLimitMiddleware 限制公开接口请求体大小
func bodyLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxPublicBodyBytes)
		next.ServeHTTP(w, r)
	})
}

// sameOriginMiddleware 拒绝来自其他网站的浏览器请求：浏览器标明跨站（Sec-Fetch-Site: cross-site）、
// Origin 与请求主机不同、Origin 不是 http/https 或带用户信息时返回 403。非浏览器客户端（不带这些头）照常放行
func sameOriginMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
			writeAdminError(w, http.StatusForbidden, "control_plane_origin_forbidden", "Control plane requires a same-origin browser request")
			return
		}
		originValue := strings.TrimSpace(r.Header.Get("Origin"))
		if originValue == "" {
			next.ServeHTTP(w, r)
			return
		}
		origin, err := url.Parse(originValue)
		if err != nil || origin.Host == "" || origin.User != nil ||
			(origin.Scheme != "http" && origin.Scheme != "https") || !strings.EqualFold(origin.Host, r.Host) {
			writeAdminError(w, http.StatusForbidden, "control_plane_origin_forbidden", "Control plane requires a same-origin browser request")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// maxControlBodyBytes 为管理接口请求体上限：导入账户的 storage-state 通常几十 KB，留足余量
const maxControlBodyBytes = 8 << 20

// controlPlaneMiddleware 为管理接口限制请求体大小，并禁止缓存响应（响应可能含账户与配置信息）
func controlPlaneMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Body != nil {
			r.Body = http.MaxBytesReader(w, r.Body, maxControlBodyBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func authMiddleware(requiredKey func() string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := requiredKey()
		if key == "" {
			next.ServeHTTP(w, r)
			return
		}
		if !requestAPIKeyMatches(r, key) {
			writeAuthError(w, r)
			return
		}
		// 只有真正校验过密钥的请求才标记：没有配置密钥（只在测试中出现）时不算通过校验，不写入用量账本
		markAccessLogAuthorized(r.Context())
		next.ServeHTTP(w, r)
	})
}

// apiKeyHeaders 为直接携带本服务 API key 的请求头（Authorization 另按 Bearer 读取）。排查记录按同一份列表隐藏请求头，
// 新增密钥来源时两处不会漏改：api-key 成为有效凭据后曾因排查记录未隐藏它而把密钥明文写进 logs/trace/
var apiKeyHeaders = []string{"X-Goog-API-Key", "X-API-Key", "Api-Key"}

// requestAPIKeyMatches 判断 ?key=、X-Goog-API-Key、X-API-Key、api-key 与 Authorization Bearer 中是否有任一与配置的密钥相同。
// 原先只看优先级最高的一个来源：SillyTavern 经 new-api 转发时 ?key= 里是下游的旧令牌、请求头里才是正确密钥，结果返回 401，
// 整个渠道被自动停用。每个来源都按常量时间比较
func requestAPIKeyMatches(r *http.Request, key string) bool {
	expected := []byte(key)
	matched := false
	candidates := make([]string, 0, len(apiKeyHeaders)+2)
	candidates = append(candidates, r.URL.Query().Get("key"))
	for _, name := range apiKeyHeaders {
		candidates = append(candidates, r.Header.Get(name))
	}
	candidates = append(candidates, bearerToken(r.Header.Get("Authorization")))
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && subtle.ConstantTimeCompare([]byte(candidate), expected) == 1 {
			matched = true
		}
	}
	return matched
}

// bearerToken 返回 Authorization: Bearer 的凭据，其他认证方式返回空
func bearerToken(authorization string) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(authorization), " ")
	if ok && strings.EqualFold(scheme, "Bearer") {
		return strings.TrimSpace(token)
	}
	return ""
}
