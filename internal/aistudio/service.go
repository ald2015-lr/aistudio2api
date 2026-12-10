package aistudio

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/proxyrelay"
)

// PooledService 在账户租约内调用协议客户端
type PooledService struct {
	pool   *AccountPool
	client *Client
	// drive 为按账号记住的 Drive 授权状态（GenerateAccessToken 401 / Code 16 为不可用，换到 token 为可用，见 drive_memory.go）
	drive driveMemory
	// driveObserver 为 Drive 状态写盘的回调（见 SetDriveObserver），没有时为 nil
	driveObserver atomic.Pointer[func(DriveRecord)]
	// driveCache 为 DriveCandidates 的短时缓存
	driveCache driveCandidatesCache
}

// PoolRequestContextProvider 从租约账户读取协议上下文
type PoolRequestContextProvider struct {
	pool *AccountPool
}

// ProtectedPreparer 为一次请求写入 fresh WAA proof 并通过账户固定指纹浏览器发送
type ProtectedPreparer interface {
	Prepare(context.Context, ProtectedRequest) (PreparedProtectedRequest, error)
	BrowserStorageState(context.Context) (StorageState, error)
	SendProtected(context.Context, ProtectedRequest) (*RPCResponse, error)
}

// ProtectedPreparerProvider 按账户返回 lazy WAA preparer
type ProtectedPreparerProvider interface {
	Worker(context.Context, string, string) (ProtectedPreparer, error)
}

// ProtectedPreparerProviderFunc 将函数适配为 ProtectedPreparerProvider
type ProtectedPreparerProviderFunc func(context.Context, string, string) (ProtectedPreparer, error)

// Worker 返回账户的 lazy WAA preparer
func (f ProtectedPreparerProviderFunc) Worker(ctx context.Context, accountID string, modelID string) (ProtectedPreparer, error) {
	return f(ctx, accountID, modelID)
}

// WorkerProtectedTransportOptions 定义受保护请求的 proof 与 HTTP 依赖
type WorkerProtectedTransportOptions struct {
	Transport    *MakerSuiteHTTPTransport
	Workers      ProtectedPreparerProvider
	SetupTimeout time.Duration
}

// WorkerProtectedTransport 将 fresh proof 交给同租约 HTTP 传输
type WorkerProtectedTransport struct {
	transport    *MakerSuiteHTTPTransport
	workers      ProtectedPreparerProvider
	setupTimeout time.Duration
}

var _ Service = (*PooledService)(nil)
var _ RequestContextProvider = (*PoolRequestContextProvider)(nil)
var _ ProtectedTransport = (*WorkerProtectedTransport)(nil)
var _ VideoProtectedTransport = (*WorkerProtectedTransport)(nil)

// NewPooledService 创建多账户协议服务
func NewPooledService(pool *AccountPool, client *Client) (*PooledService, error) {
	if pool == nil {
		return nil, fmt.Errorf("AI Studio account pool 不能为空")
	}
	if client == nil {
		return nil, fmt.Errorf("AI Studio client 不能为空")
	}
	return &PooledService{pool: pool, client: client}, nil
}

// NewPoolRequestContextProvider 创建账户协议上下文提供者
func NewPoolRequestContextProvider(pool *AccountPool) (*PoolRequestContextProvider, error) {
	if pool == nil {
		return nil, fmt.Errorf("AI Studio account pool 不能为空")
	}
	return &PoolRequestContextProvider{pool: pool}, nil
}

// NewWorkerProtectedTransport 创建基于 lazy WAA preparer 的受保护传输
func NewWorkerProtectedTransport(options WorkerProtectedTransportOptions) (*WorkerProtectedTransport, error) {
	if options.Transport == nil {
		return nil, fmt.Errorf("MakerSuite HTTP transport 不能为空")
	}
	if options.Workers == nil {
		return nil, fmt.Errorf("WAA preparer provider 不能为空")
	}
	if options.SetupTimeout <= 0 {
		return nil, fmt.Errorf("Bidi setup timeout 必须是正数时长")
	}
	return &WorkerProtectedTransport{
		transport: options.Transport, workers: options.Workers, setupTimeout: options.SetupTimeout,
	}, nil
}

// DoProtected 写入 fresh proof 后通过 Camoufox 发送 GenerateContent 或 Build 代理请求
func (t *WorkerProtectedTransport) DoProtected(ctx context.Context, request GenerateRequest, rpc RPCRequest) (*RPCResponse, error) {
	// Build 代理请求的 binding 只从代理请求体算出（buildBindingPrompt），其余按 bindingPrompt。原先先对所有请求算一次 bindingPrompt，
	// Build 请求再用请求体的结果（连同错误）整个覆盖：那一次是白算，改成二选一后两种请求得到的原文、proof 字段与错误都与原先相同
	var prompt string
	var err error
	proofField := 5
	if rpc.Method == buildProxyStreamedMethod || rpc.Method == buildProxyUnaryMethod {
		prompt, err = buildBindingPrompt(rpc.Body)
		proofField = buildProofField
	} else {
		prompt, err = bindingPrompt(request)
	}
	if err != nil {
		return nil, err
	}
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	return t.doBrowserPrepared(ctx, prompt, proofField, AccountSelection{
		ModelID: modelID, Method: "generateContent", AccountID: strings.TrimSpace(request.AccountID),
	}, rpc)
}

func (t *WorkerProtectedTransport) doBrowserPrepared(
	ctx context.Context,
	prompt string,
	proofField int,
	selection AccountSelection,
	rpc RPCRequest,
) (*RPCResponse, error) {
	lease, worker, rpc, err := t.prepareProtectedRequest(ctx, prompt, proofField, selection, rpc)
	if err != nil {
		return nil, err
	}
	browserState, err := worker.BrowserStorageState(ctx)
	if err != nil {
		return nil, fmt.Errorf("读取浏览器 Cookie: %w", err)
	}
	authorization, err := t.transport.signer.Authorization(browserState)
	if err != nil {
		return nil, err
	}
	headers := rpc.Header.Clone()
	headers.Set("Authorization", authorization)
	// 发出前一次加锁：租约账户已进入冷却时不发送（返回带恢复时间的 AccountCoolingDownError），否则记一次发送计入每分钟上限。
	// 401 续签后的重放会再进入这里，再检查一次冷却、再记一次发送
	if err := lease.beginGenerationSend(selection.ModelID); err != nil {
		return nil, err
	}
	reportRequestPhase(ctx, RequestPhaseSendingUpstream)
	response, err := worker.SendProtected(ctx, ProtectedRequest{
		URL: rpc.URL, Headers: headers, Body: rpc.Body,
	})
	if err != nil {
		return nil, err
	}
	browserState, err = worker.BrowserStorageState(ctx)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("导出浏览器 Cookie: %w", err), response.Body.Close())
	}
	if err := lease.ReplaceCookies(browserState.Cookies); err != nil {
		return nil, errors.Join(fmt.Errorf("保存浏览器 Cookie: %w", err), response.Body.Close())
	}
	reportRequestPhase(ctx, RequestPhaseStreaming)
	return response, nil
}

func (t *WorkerProtectedTransport) prepareProtectedRequest(
	ctx context.Context,
	prompt string,
	proofField int,
	selection AccountSelection,
	rpc RPCRequest,
) (*AccountLease, ProtectedPreparer, RPCRequest, error) {
	lease, ok := AccountLeaseFromContext(ctx)
	if !ok {
		return nil, nil, RPCRequest{}, fmt.Errorf("受保护请求缺少账户租约")
	}
	if err := validateLeaseSelection(lease, selection); err != nil {
		return nil, nil, RPCRequest{}, err
	}
	worker, err := t.workers.Worker(ctx, lease.Account().ID, selection.ModelID)
	if err != nil {
		return nil, nil, RPCRequest{}, fmt.Errorf("获取账户 WAA preparer: %w", err)
	}
	reportRequestPhase(ctx, RequestPhasePreparingWAA)
	prepared, err := worker.Prepare(ctx, ProtectedRequest{
		URL: rpc.URL, Headers: rpc.Header.Clone(), Body: append([]byte(nil), rpc.Body...),
		Prompt: prompt, ProofField: proofField,
	})
	if err != nil {
		return nil, nil, RPCRequest{}, fmt.Errorf("准备 fresh WAA proof: %w", err)
	}
	if prepared.Headers == nil || len(prepared.Body) == 0 {
		return nil, nil, RPCRequest{}, fmt.Errorf("WAA preparer 返回空请求")
	}
	requestHeaders := rpc.Header
	rpc.AccountID = lease.Account().ID
	rpc.Body = append([]byte(nil), prepared.Body...)
	rpc.Header = prepared.Headers.Clone()
	for name, values := range requestHeaders {
		rpc.Header.Del(name)
		for _, value := range values {
			rpc.Header.Add(name, value)
		}
	}
	rpc.Header.Set("Content-Type", JSONProtobufContentType)
	return lease, worker, rpc, nil
}

// DoProtectedVideo 写入 Veo fresh proof 后发送请求
func (t *WorkerProtectedTransport) DoProtectedVideo(ctx context.Context, request VideoRequest, rpc RPCRequest) (*RPCResponse, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	return t.doPrepared(ctx, request.Prompt, 8, AccountSelection{
		ModelID: modelID, Method: "predictLongRunning", AccountID: strings.TrimSpace(request.AccountID),
	}, rpc)
}

func (t *WorkerProtectedTransport) doPrepared(
	ctx context.Context,
	prompt string,
	proofField int,
	selection AccountSelection,
	rpc RPCRequest,
) (*RPCResponse, error) {
	_, _, rpc, err := t.prepareProtectedRequest(ctx, prompt, proofField, selection, rpc)
	if err != nil {
		return nil, err
	}
	reportRequestPhase(ctx, RequestPhaseSendingUpstream)
	response, err := t.transport.Do(ctx, rpc)
	if err != nil {
		return nil, err
	}
	reportRequestPhase(ctx, RequestPhaseStreaming)
	return response, nil
}

// bindingPrompt 返回交给 WAA 算 proof 的原文（组成规则不能改，差一个字节带图请求就会被官网拒绝）：各轮先经 attachYouTubeMedia
// （与请求编码同一个函数），所有 Part 按顺序以单个空格连接，文本为原文，inline data 为原字节的 base64.StdEncoding，file 为 file ID，
// 其余为空串；没有任何轮时按 ErrInvalidArgument 报错。
//
// 两遍写法：第一遍每轮只调一次 attachYouTubeMedia、存下结果并累计总长度，第二遍一次 Grow 到准确长度后按顺序写入，内联数据经
// base64.NewEncoder 直接写进同一个 Builder。原先每张内联图片先 EncodeToString 成独立字符串（编码缓冲与转成字符串各一份），
// 再由 strings.Join 整体复制一遍，4 MB 的图片约多分配 11 MB。结果与原先的写法逐字节相同（见 binding_prompt_test.go 的差分测试）
func bindingPrompt(request GenerateRequest) (string, error) {
	if len(request.Contents) == 0 {
		return "", fmt.Errorf("%w: GenerateContent contents 不能为空", ErrInvalidArgument)
	}
	turns := make([][]Part, len(request.Contents))
	size, count := 0, 0
	for index, content := range request.Contents {
		parts := attachYouTubeMedia(content).Parts
		turns[index] = parts
		count += len(parts)
		for partIndex := range parts {
			part := &parts[partIndex]
			switch {
			case part.Text != "":
				size += len(part.Text)
			case part.InlineData != nil:
				size += base64.StdEncoding.EncodedLen(len(part.InlineData.Data))
			case part.File != nil:
				size += len(part.File.ID)
			}
		}
	}
	if count == 0 {
		return "", nil
	}
	var binding strings.Builder
	// 各 Part 的长度加上 count-1 个分隔空格
	binding.Grow(size + count - 1)
	first := true
	for _, parts := range turns {
		for partIndex := range parts {
			part := &parts[partIndex]
			if !first {
				binding.WriteByte(' ')
			}
			first = false
			switch {
			case part.Text != "":
				binding.WriteString(part.Text)
			case part.InlineData != nil:
				// 写进 strings.Builder 不会出错；Close 写出末尾不足 3 字节的一组与补齐的 =
				encoder := base64.NewEncoder(base64.StdEncoding, &binding)
				_, _ = encoder.Write(part.InlineData.Data)
				_ = encoder.Close()
			case part.File != nil:
				binding.WriteString(part.File.ID)
			}
		}
	}
	return binding.String(), nil
}

// RequestContext 返回账户时区
func (p *PoolRequestContextProvider) RequestContext(_ context.Context, accountID string) (RequestContext, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return RequestContext{}, fmt.Errorf("AI Studio 请求上下文缺少账户 ID")
	}
	p.pool.mu.Lock()
	account := p.pool.byID[accountID]
	timezone := ""
	if account != nil {
		timezone = account.Config.Timezone
	}
	p.pool.mu.Unlock()
	if account == nil {
		return RequestContext{}, fmt.Errorf("账户不存在: %s", accountID)
	}
	return RequestContext{Timezone: timezone}, nil
}

// Models 刷新可用账户并返回实时模型并集
func (s *PooledService) Models(ctx context.Context) ([]Model, error) {
	if lease, ok := AccountLeaseFromContext(ctx); ok {
		return s.modelsForLease(ctx, lease, true)
	}
	statuses := s.pool.Status()
	targets := make([]AccountStatus, 0, len(statuses))
	for _, status := range statuses {
		if status.Enabled && (status.State == AccountReady || status.State == AccountBusy) {
			targets = append(targets, status)
		}
	}
	sets := make([][]Model, 0, len(targets))
	available := 0
	failures := make([]error, 0)
	for _, result := range s.refreshModelCatalogs(ctx, targets) {
		sets = append(sets, result.models)
		if result.available {
			available++
		}
		if result.err != nil {
			failures = append(failures, result.err)
		}
	}
	models := mergeModelSets(sets)
	if ctx.Err() != nil {
		failures = append(failures, ctx.Err())
	}
	if available == 0 {
		if len(failures) > 0 {
			return nil, errors.Join(failures...)
		}
		// 没有可刷新目录的账户（都需要重新登录、已停用或号池为空）属于号池一侧的原因
		if len(targets) == 0 {
			return nil, s.pool.NoEligibleError(AccountSelection{})
		}
		return nil, PoolNotReady("账户模型目录尚未加载", nil)
	}
	return models, nil
}

// RefreshAccountModels 刷新指定账户的权益与模型目录
func (s *PooledService) RefreshAccountModels(ctx context.Context, accountID string) ([]Model, error) {
	accountID = strings.TrimSpace(accountID)
	lease, err := s.pool.AcquireAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	models, requestErr := s.modelsForLease(ContextWithAccountLease(ctx, lease), lease, true)
	releaseErr := lease.Release()
	if requestErr != nil {
		failure := fmt.Errorf("刷新账户 %s 的模型目录: %w", accountID, errors.Join(requestErr, releaseErr))
		return nil, failure
	}
	if releaseErr != nil {
		return models, fmt.Errorf("释放账户 %s 的模型目录租约: %w", accountID, releaseErr)
	}
	return models, nil
}

// TryRefreshAccountModels 与 RefreshAccountModels 相同，但只在账户空闲时进行（模型目录后台刷新用）：账户有进行中的请求、
// 独占或续签时 busy 为真、不发请求，也不登记独占等待（见 TryAcquireIdleAccount）。管理操作仍用 RefreshAccountModels。
// 后台刷新成功不清账号的全局冷却：目录能列出不代表生成额度已恢复，全局每日限额（到太平洋时间次日零点）、403 自动暂停、
// 出口限流期间降级写下的账号冷却都应到期自然恢复。原先目录到期（24 小时）就把冷却中的账号放回候选，下一次生成又被 429，
// 死槽位登记撤掉又补上、Worker 来回启停；重启后缓存条目普遍过期，几小时内会把全部长冷却洗一遍
// （原先的启动全量同步只取就绪与忙碌的账户，冷却中的本来就不同步）
func (s *PooledService) TryRefreshAccountModels(ctx context.Context, accountID string) ([]Model, bool, error) {
	accountID = strings.TrimSpace(accountID)
	lease, acquired, err := s.pool.TryAcquireIdleAccount(ctx, accountID)
	if err != nil {
		return nil, false, err
	}
	if !acquired {
		return nil, true, nil
	}
	models, requestErr := s.modelsForLease(ContextWithAccountLease(ctx, lease), lease, false)
	releaseErr := lease.Release()
	if requestErr != nil {
		return nil, false, fmt.Errorf("刷新账户 %s 的模型目录: %w", accountID, errors.Join(requestErr, releaseErr))
	}
	if releaseErr != nil {
		return models, false, fmt.Errorf("释放账户 %s 的模型目录租约: %w", accountID, releaseErr)
	}
	return models, false, nil
}

// CatalogSnapshot 返回账户当前的目录（Client 侧的 Playground 目录与原文、账户池里的权益与 Build 目录、连续空结果），
// 供 app 层写模型目录缓存；账户不存在或 Client 侧没有目录时 ok 为假
func (s *PooledService) CatalogSnapshot(accountID string) (CatalogSnapshot, bool) {
	snapshot, ok := s.pool.catalogStateOf(accountID)
	if !ok {
		return CatalogSnapshot{}, false
	}
	playground, _, found := s.client.AccountCatalog(accountID)
	if !found {
		return CatalogSnapshot{}, false
	}
	snapshot.Playground = playground
	return snapshot, true
}

// CachedModels 返回启用账户最近同步目录的并集。
// 锁内只收集各账户目录的引用（账户目录更新时整体替换为按内容共用的只读切片、从不原地修改，引用在锁外只读是安全的），
// 合并在锁外进行：账户多时合并开销可观，放在全局账户池锁内会让所有请求在这段时间里拿不到锁
func (s *PooledService) CachedModels() []Model {
	s.pool.mu.Lock()
	sets := make([][]Model, 0, len(s.pool.accounts)+1)
	for _, account := range s.pool.accounts {
		if account != nil && account.Config.Enabled && len(account.Models) > 0 {
			sets = append(sets, account.Models)
		}
	}
	sets = append(sets, s.pool.buildOnlyModelsLocked())
	s.pool.mu.Unlock()
	return mergeModelSets(sets)
}

type accountModelsResult struct {
	models    []Model
	available bool
	err       error
}

func (s *PooledService) refreshModelCatalogs(ctx context.Context, statuses []AccountStatus) []accountModelsResult {
	results := make(chan accountModelsResult, len(statuses))
	var refreshes sync.WaitGroup
	for _, status := range statuses {
		refreshes.Add(1)
		go func(status AccountStatus) {
			defer refreshes.Done()
			results <- s.modelsForStatus(ctx, status)
		}(status)
	}
	go func() {
		refreshes.Wait()
		close(results)
	}()
	collected := make([]accountModelsResult, 0, len(statuses))
	for result := range results {
		collected = append(collected, result)
	}
	return collected
}

func (s *PooledService) modelsForStatus(ctx context.Context, status AccountStatus) accountModelsResult {
	cached := s.cachedModels(status.ID)
	if status.State == AccountBusy {
		if len(cached) > 0 {
			return accountModelsResult{models: cached, available: true}
		}
		return accountModelsResult{err: fmt.Errorf("账户 %s 正在使用且没有缓存模型目录", status.ID)}
	}
	lease, err := s.pool.AcquireFor(ctx, AccountSelection{AccountID: status.ID})
	if err != nil {
		return accountModelsResult{
			models: cached, available: len(cached) > 0,
			err: fmt.Errorf("获取账户 %s 的模型目录租约: %w", status.ID, err),
		}
	}
	accountModels, requestErr := s.modelsForLease(ContextWithAccountLease(ctx, lease), lease, true)
	releaseErr := lease.Release()
	if requestErr != nil {
		failure := fmt.Errorf("刷新账户 %s 的模型目录: %w", status.ID, errors.Join(requestErr, releaseErr))
		return accountModelsResult{models: cached, available: len(cached) > 0, err: failure}
	}
	if releaseErr != nil {
		return accountModelsResult{
			models: accountModels, available: true,
			err: fmt.Errorf("释放账户 %s 的模型目录租约: %w", status.ID, releaseErr),
		}
	}
	return accountModelsResult{models: accountModels, available: true}
}

func (s *PooledService) cachedModels(accountID string) []Model {
	s.pool.mu.Lock()
	defer s.pool.mu.Unlock()
	account := s.pool.byID[accountID]
	if account == nil {
		return nil
	}
	return cloneAccountModels(account.Models)
}

// ErrAuthenticationRequired 表示账户登录态已失效：载入 AI Studio 页面被跳转到 Google 登录页，
// 或者保存的签名 Cookie 缺失、已过期。与上游 HTTP 401 一样进入认证恢复流程
var ErrAuthenticationRequired = errors.New("登录态失效")

// ErrLoginPageRedirect 为 Camoufox Worker 启动时页面停在 Google 登录页（登录、确认身份等页，错误文案为“隔离登录态失效 url=…”）的哨兵，
// 与 camoufoxnative.ErrLoginPageRedirect 是同一个：与纯 Go 运行时的登录页跳转（ErrAuthenticationRequired）一样是登录失效的本地证据。
// 原先只有文案没有哨兵，启动落到登录页的账户一直显示就绪，被预热、后台扩容反复冷启动（线上约 212 个账号每小时各失败约 25 次）
var ErrLoginPageRedirect = camoufoxnative.ErrLoginPageRedirect

// DefinitiveAuthenticationFailure 判断上游是否明确要求重新认证：登录页跳转、签名 Cookie 缺失或过期（ErrAuthenticationRequired），
// Camoufox Worker 启动停在 Google 登录页（ErrLoginPageRedirect；这次启动期间本机代理中转记到了连上游代理的失败时不算，
// 见 loginPageRedirect），或用 Cookie 认证的 MakerSuite RPC 返回 HTTP 401 / 协议错误码 16。以下 401 不算登录失效证据（第 5 项，需要登录从 334 涨到 2041 的排查）：
//   - Drive*（DriveUpload、DriveDownload、DriveDelete 等）：用的是 GenerateAccessToken 换来的 Bearer token，401 只说明 token 过期；
//   - GenerateAccessToken：401 / Code 16（含 unauthorized_client）表示账号没有 Drive 授权（见 driveUnavailableError），不改账户状态、
//     不写冷却：内联附件改为内联发送，其他需要 Drive 的路径只让这次尝试失败。原先一次 401 就把账号标成需要登录，线上带图请求每次尝试都先换 token，
//     “发送 AI Studio GenerateAccessToken … 返回 HTTP 401”占了需要登录的大头
func DefinitiveAuthenticationFailure(err error) bool {
	if errors.Is(err, ErrAuthenticationRequired) || loginPageRedirect(err) {
		return true
	}
	var rpcError *RPCError
	return errors.As(err, &rpcError) && cookieAuthenticatedMethod(rpcError.Method) &&
		(rpcError.StatusCode == http.StatusUnauthorized || rpcError.Code == 16)
}

// loginPageRedirect 判断错误是否为 Camoufox Worker 启动停在 Google 登录页（ErrLoginPageRedirect）、且这次启动期间本机代理中转
// 没有记到连上游代理的失败（错误不带 proxyrelay.ErrUpstream，即没有“；本机代理中转：…”后缀）。带这个后缀说明这次启动的出口有问题，
// 登录页可能只是出口异常的结果，按普通启动失败处理、不标需要登录（与 healBrowserCache、IP 池端口健康按 ErrUpstream 区分出口问题同一口径）
func loginPageRedirect(err error) bool {
	return errors.Is(err, ErrLoginPageRedirect) && !errors.Is(err, proxyrelay.ErrUpstream)
}

// AccessTokenAuthFailure 判断错误是否为 GenerateAccessToken 返回的认证失败（401 / Code 16，明确的 unauthorized_client 除外，
// 两者都按 Drive 不可用处理，见 driveUnavailableError）：不标需要登录、不写冷却、不登记淘汰。内联附件改为内联发送；
// 文件上传、下载、删除、跨账户复制与转写的上传只让这次尝试失败，按“Drive 不可用”记住这个账号。
// 原先对账号写 2 分钟模型无关的全局冷却，导入的账号大多没有 Drive 授权，一批带图请求就把大部分驻留 Worker 挡住，纯文字请求也用不上
func AccessTokenAuthFailure(err error) bool {
	if errors.Is(err, ErrAuthenticationRequired) || driveAuthorizationMissing(err) {
		return false
	}
	var rpcError *RPCError
	return errors.As(err, &rpcError) && strings.EqualFold(strings.TrimSpace(rpcError.Method), "GenerateAccessToken") &&
		(rpcError.StatusCode == http.StatusUnauthorized || rpcError.Code == 16)
}

// cookieAuthenticatedMethod 判断 RPC 是否用账号 Cookie 认证（它的 401 才是登录失效的证据）：Drive* 用 Bearer token，
// GenerateAccessToken 的 401 另按 AccessTokenAuthFailure 处理
func cookieAuthenticatedMethod(method string) bool {
	method = strings.TrimSpace(method)
	if strings.HasPrefix(strings.ToLower(method), "drive") {
		return false
	}
	return !strings.EqualFold(method, "GenerateAccessToken")
}

// DefinitiveWAARuntimeFailure 判断上游是否明确拒绝当前 WAA 运行态
func DefinitiveWAARuntimeFailure(err error) bool {
	var rpcError *RPCError
	return errors.As(err, &rpcError) && modelBoundRPCMethod(rpcError.Method) &&
		rpcError.StatusCode == http.StatusNotFound && rpcError.Code == 5 &&
		strings.Contains(rpcError.Message, "Ambiguous request for service ''")
}

func modelBoundRPCMethod(method string) bool {
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "generatecontent", "generatevideo", "bidigeneratecontent":
		return true
	default:
		return false
	}
}

func (s *PooledService) markRetryableFailure(lease *AccountLease, modelAccessScope string, err error) error {
	accountID := lease.Account().ID
	if DefinitiveAuthenticationFailure(err) {
		_, markErr := lease.MarkAuthenticationFailure(err)
		return markErr
	}
	if OrgDisabledFailure(err) {
		// 账号所属组织停用了 AI Studio：账户级，记组织停用（不写冷却，冷却到期后仍然 403），换号后不再调度它
		s.pool.ReportOrgDisabled(accountID, OrgDisabledFromRequest, err)
		return nil
	}
	if driveUnavailableError(err) {
		// Drive 不可用不写冷却：记忆在换 token 的地方已经记下（见 drive_memory.go）。生成与计数本身不换 Drive token，这里只是兜底
		return nil
	}
	now := time.Now()
	until := now.Add(30 * time.Second)
	reason := err.Error()
	if cooldown, ok := QuotaCooldownForError(err, now); ok {
		until = cooldown.Until
		reason = cooldown.Reason
		if cooldown.Global {
			modelAccessScope = ""
		}
	}
	return s.pool.MarkCooldownIfGeneration(
		accountID, modelAccessScope, lease.ModelAccessGeneration(), lease.CheckedAt(),
		until, reason,
	)
}

// ProbeLogin 用磁盘上的 Cookie 经 Go HTTP 发一次 GetAiStudioBenefitTier，确认账户的登录对接口仍然有效（疑似登录失效的复核、
// 需要登录账户的定期复核、管理验证通过后的接口复核）：不续签、不重放、不改账户状态（WithoutAuthRecovery），结果由调用方处理。
// 只发这一个请求，与目录同步的第一步相同，不改变面向 Google 的请求形态
func (s *PooledService) ProbeLogin(ctx context.Context, lease *AccountLease) error {
	if s == nil || s.client == nil {
		return fmt.Errorf("AI Studio 客户端未初始化")
	}
	if lease == nil || lease.Account() == nil {
		return fmt.Errorf("账户租约未初始化")
	}
	_, err := s.client.BenefitTierForAccount(WithoutAuthRecovery(ContextWithAccountLease(ctx, lease)), lease.Account().ID)
	return err
}

// catalogFailure 处理目录同步（权益或模型列表）的失败：登录失效标需要登录；上游返回 “AI Studio app is disabled” 时记组织停用
// （账户级，见 org_disabled.go，由 app 层的回调登记、写日志并改为长间隔复查），原错误照常返回
func (s *PooledService) catalogFailure(lease *AccountLease, err error) error {
	switch {
	case DefinitiveAuthenticationFailure(err):
		_, markErr := lease.MarkAuthenticationFailure(err)
		return errors.Join(err, markErr)
	case OrgDisabledFailure(err):
		s.pool.ReportOrgDisabled(lease.Account().ID, OrgDisabledFromCatalog, err)
	}
	return err
}

// modelsForLease 在租约内刷新账户的权益与目录；clearCooldown 为真时成功后清账号的全局冷却（管理操作、请求路径的现拉），
// 后台刷新传假（见 TryRefreshAccountModels）
func (s *PooledService) modelsForLease(ctx context.Context, lease *AccountLease, clearCooldown bool) ([]Model, error) {
	account := lease.Account()
	tier, err := s.client.BenefitTierForAccount(ContextWithAccountLease(ctx, lease), account.ID)
	if err != nil {
		return nil, s.catalogFailure(lease, err)
	}
	catalog, err := s.client.loadModels(ContextWithAccountLease(ctx, lease), account.ID)
	if err != nil {
		return nil, s.catalogFailure(lease, err)
	}
	models := cloneModels(catalog.models)
	err = lease.MarkAuthenticationValid()
	if clearCooldown {
		err = errors.Join(err, s.pool.ClearCooldownIfGeneration(
			account.ID, "", lease.ModelAccessGeneration(), lease.CheckedAt(),
		))
	}
	if err != nil {
		return nil, err
	}
	// 空模型列表：账户已有非空目录时不覆盖（loadModels 已在 Client 侧保留），连续 3 次且跨 1 小时才两侧都接受，
	// 真正失去权限的账户最终变成不可调度；偶发的空结果不再让账户整段时间没有目录。登录是好的，上面照常标记有效
	if empties, since, kept, keep := s.pool.noteCatalogListing(account.ID, len(models), time.Now()); keep {
		return nil, &EmptyModelCatalogError{AccountID: account.ID, Models: kept, Count: empties, Since: since}
	} else if len(models) == 0 {
		s.client.replaceAccountCatalog(account.ID, catalog)
	}
	if err := s.pool.SetCatalog(account.ID, tier, models); err != nil {
		return nil, err
	}
	if s.pool.BuildEnabled() {
		buildModels, err := s.client.BuildModelsForAccount(ContextWithAccountLease(ctx, lease), account.ID)
		if err != nil {
			return models, fmt.Errorf("读取 Build 模型目录: %w", err)
		}
		if err := s.pool.SetBuildCatalog(account.ID, buildModels); err != nil {
			return models, err
		}
	}
	return models, nil
}

// CountTokens 使用支持目标模型的独占账户计数
func (s *PooledService) CountTokens(ctx context.Context, request TokenCountRequest) (TokenCount, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if modelID == "" {
		return TokenCount{}, fmt.Errorf("%w: CountTokens model 不能为空", ErrInvalidArgument)
	}
	modelAccessScope := ModelAccessKey("count-tokens", modelID)
	selection := AccountSelection{ModelID: modelID, ModelAccessScope: modelAccessScope, Method: "countTokens"}
	var count TokenCount
	var requestErr error
	// 换号上限在循环前算一次：统计可调度账户要在账户池锁内扫描全部账户，原先每轮都重算
	limit := accountAttemptLimit(ctx, s.pool, false)
	for attempt := 0; attempt < limit; attempt++ {
		lease, owned, err := resolveAccountLease(ctx, s.pool, selection)
		if err != nil {
			if requestErr != nil && errors.Is(err, ErrNoEligibleAccount) {
				return count, requestErr
			}
			return TokenCount{}, err
		}
		accountID := lease.Account().ID
		count, requestErr = s.client.CountTokensForAccount(ContextWithAccountLease(ctx, lease), accountID, request)
		var stateErr error
		retryable := retryableAccountError(requestErr)
		if requestErr == nil {
			stateErr = errors.Join(
				lease.MarkAuthenticationValid(),
				s.pool.ClearCooldownIfGeneration(
					accountID, modelAccessScope, lease.ModelAccessGeneration(), lease.CheckedAt(),
				),
			)
		} else if DefinitiveAuthenticationFailure(requestErr) {
			_, stateErr = lease.MarkAuthenticationFailure(requestErr)
		} else if retryable {
			stateErr = s.markRetryableFailure(lease, modelAccessScope, requestErr)
		}
		var releaseErr error
		if owned {
			releaseErr = lease.Release()
		}
		if requestErr == nil || !retryable {
			return count, errors.Join(requestErr, stateErr, releaseErr)
		}
		requestErr = errors.Join(requestErr, stateErr, releaseErr)
		if stateErr != nil {
			return count, requestErr
		}
		if releaseErr != nil {
			return count, requestErr
		}
	}
	return count, requestErr
}

// Generate 使用支持目标模型的独占账户生成事件流
func (s *PooledService) Generate(ctx context.Context, request GenerateRequest) (<-chan Event, error) {
	modelID := strings.TrimPrefix(strings.TrimSpace(request.Model), "models/")
	if modelID == "" {
		return nil, fmt.Errorf("%w: GenerateContent model 不能为空", ErrInvalidArgument)
	}
	// 工具约束随请求交给 Client.Generate 核对（见 tool_guard.go）
	request, _, err := prepareToolRequest(request)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	resourceID, err := s.pool.ResourceIDForContents(ctx, request.Contents)
	if err != nil {
		return nil, err
	}
	selection := AccountSelection{
		ModelID:    modelID,
		Method:     "generateContent",
		AccountID:  strings.TrimSpace(request.AccountID),
		ResourceID: resourceID,
	}
	pinned := selection.AccountID != "" || selection.ResourceID != ""
	if _, ok := AccountLeaseFromContext(ctx); ok {
		pinned = true
	}
	var requestErr error
	for attempt := 0; attempt < accountAttemptLimit(ctx, s.pool, pinned); attempt++ {
		lease, owned, err := resolveAccountLease(ctx, s.pool, selection)
		if err != nil {
			if requestErr != nil && errors.Is(err, ErrNoEligibleAccount) {
				return nil, requestErr
			}
			return nil, err
		}
		accountID := lease.Account().ID
		request.AccountID = accountID
		events, err := s.client.Generate(ContextWithAccountLease(ctx, lease), request)
		if err == nil {
			if !owned {
				return events, nil
			}
			forwarded := make(chan Event, 8)
			go forwardEventsWithLease(ctx, events, forwarded, lease, s.pool, modelID)
			return forwarded, nil
		}
		requestErr = err
		retryable := retryableAccountError(err)
		var stateErr error
		if owned && retryable {
			stateErr = s.markRetryableFailure(lease, lease.CooldownScope(modelID), err)
		}
		if owned {
			requestErr = errors.Join(requestErr, stateErr, lease.Release())
		}
		if !retryable {
			return nil, requestErr
		}
		if !owned {
			return nil, requestErr
		}
		if stateErr != nil {
			return nil, requestErr
		}
	}
	return nil, requestErr
}

// accountAttemptLimit 返回不固定账户请求的换号上限：请求号池内启用且就绪或忙碌的账户数，不超过 WithAttemptCeiling 设置的上限
func accountAttemptLimit(ctx context.Context, pool *AccountPool, pinned bool) int {
	if pinned {
		return 1
	}
	attemptLimitScans.Add(1)
	var eligible int
	if override, ok := selectionOverrideFrom(ctx); ok {
		// 补充池的选择覆盖（见 WithSelectionOverride）：只在可借出的账户里换号
		eligible = max(len(override.allowed), 1)
	} else {
		eligible = max(pool.attemptCandidatesIn(PoolScopeFromContext(ctx)), 1)
	}
	if ceiling := attemptCeilingFrom(ctx); ceiling > 0 && eligible > ceiling {
		return ceiling
	}
	return eligible
}

func retryableAccountError(err error) bool {
	// Drive 授权缺失换号也不会好转，按原错误返回
	if driveAuthorizationMissing(err) {
		return false
	}
	// 读上游错误响应体时连接中断（见 ResponseReadError）：不知道上游是什么错误，与 5xx 一样换号；读取因请求取消或超时失败时不换号
	var readError *ResponseReadError
	if errors.As(err, &readError) {
		return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
	}
	var rpcError *RPCError
	if !errors.As(err, &rpcError) {
		return false
	}
	// 输入 token 超过上限（提示词过长）与账号无关：即使上游按 429 返回也不换号
	if InputTokenLimitError(rpcError) {
		return false
	}
	return rpcError.StatusCode == http.StatusUnauthorized || rpcError.StatusCode == http.StatusForbidden ||
		rpcError.StatusCode == http.StatusTooManyRequests || rpcError.StatusCode >= http.StatusInternalServerError
}

// forwardEventsWithLease 转发事件并在结束或取消时释放账户租约
func forwardEventsWithLease(
	ctx context.Context,
	source <-chan Event,
	destination chan<- Event,
	lease *AccountLease,
	pool *AccountPool,
	modelID string,
) {
	defer close(destination)
	defer func() {
		if err := lease.Release(); err != nil {
			select {
			case destination <- Event{Kind: EventError, Err: err}:
			case <-ctx.Done():
			}
		}
	}()
	// terminal 在 Finish 或 Error 之后为真：之后的事件只排空不转发，也不再写回账户状态
	terminal := false
	accountID := lease.Account().ID
	accessGeneration := lease.ModelAccessGeneration()
	checkedAt := lease.CheckedAt()
	for {
		var event Event
		select {
		case next, ok := <-source:
			if !ok {
				return
			}
			event = next
		case <-ctx.Done():
			return
		}
		if terminal {
			continue
		}
		if event.Kind == EventError {
			terminal = true
			if DefinitiveAuthenticationFailure(event.Err) {
				if _, err := lease.MarkAuthenticationFailure(event.Err); err != nil {
					event.Err = errors.Join(event.Err, err)
				}
			} else if cooldown, ok := QuotaCooldownForError(event.Err, time.Now()); ok {
				// 已经输出内容后才出现的额度 429 同样写回冷却
				scope := lease.CooldownScope(modelID)
				if cooldown.Global {
					scope = ""
				}
				if err := pool.MarkCooldownIfGeneration(accountID, scope, accessGeneration, checkedAt, cooldown.Until, cooldown.Reason); err != nil {
					event.Err = errors.Join(event.Err, err)
				}
			}
		}
		select {
		case destination <- event:
		case <-ctx.Done():
			return
		}
		if event.Kind == EventFinish {
			// 只在正常结束时确认登录有效：正文已经输出后才返回的认证失败不能被首个正文事件的“有效”盖住
			terminal = true
			if err := lease.MarkAuthenticationValid(); err != nil {
				slog.Error("账户认证状态保存失败", "account", accountID, "error", err)
			}
			pool.MarkModelAccessVerifiedAsync(accountID, lease.CooldownScope(modelID), accessGeneration, checkedAt, func(_ bool, err error) {
				if err != nil {
					slog.Error("账户模型资格保存失败", "account", accountID, "model", modelID, "error", err)
				}
			})
		}
	}
}

func mergeModels(base []Model, additions []Model) []Model {
	merged := make(map[string]Model, len(base)+len(additions))
	for _, model := range append(cloneModels(base), cloneModels(additions)...) {
		current, exists := merged[model.ID]
		if !exists {
			merged[model.ID] = model
			continue
		}
		current.Methods = unionStrings(current.Methods, model.Methods)
		if current.Name == "" {
			current.Name = model.Name
		}
		if current.Description == "" {
			current.Description = model.Description
		}
		current.InputTokenLimit = minimumPositive(current.InputTokenLimit, model.InputTokenLimit)
		current.OutputTokenLimit = minimumPositive(current.OutputTokenLimit, model.OutputTokenLimit)
		if current.Capabilities == nil && len(model.Capabilities) > 0 {
			current.Capabilities = make(map[string]bool, len(model.Capabilities))
		}
		for name, enabled := range model.Capabilities {
			current.Capabilities[name] = current.Capabilities[name] || enabled
		}
		if current.CapabilityOptions == nil && len(model.CapabilityOptions) > 0 {
			current.CapabilityOptions = make(map[string][]string, len(model.CapabilityOptions))
		}
		for name, values := range model.CapabilityOptions {
			current.CapabilityOptions[name] = unionStrings(current.CapabilityOptions[name], values)
		}
		current.AccessModes = unionInt64(current.AccessModes, model.AccessModes)
		current.Paid = current.Paid || model.Paid
		merged[model.ID] = current
	}
	result := make([]Model, 0, len(merged))
	for _, model := range merged {
		model.Methods = unionStrings(nil, model.Methods)
		for name, values := range model.CapabilityOptions {
			model.CapabilityOptions[name] = unionStrings(nil, values)
		}
		result = append(result, model)
	}
	sort.Slice(result, func(left int, right int) bool {
		return result[left].ID < result[right].ID
	})
	return result
}

func unionInt64(left []int64, right []int64) []int64 {
	values := make(map[int64]struct{}, len(left)+len(right))
	for _, value := range left {
		values[value] = struct{}{}
	}
	for _, value := range right {
		values[value] = struct{}{}
	}
	result := make([]int64, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Slice(result, func(left int, right int) bool { return result[left] < result[right] })
	return result
}

func unionStrings(left []string, right []string) []string {
	values := make(map[string]struct{}, len(left)+len(right))
	for _, value := range left {
		values[value] = struct{}{}
	}
	for _, value := range right {
		values[value] = struct{}{}
	}
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func appendStatusError(failures []error, err error) []error {
	if err != nil {
		return append(failures, err)
	}
	return failures
}

func minimumPositive(left int64, right int64) int64 {
	if left <= 0 {
		return right
	}
	if right <= 0 || left < right {
		return left
	}
	return right
}

// CountTokensForLease 在已持有的账户租约上计数（降级判定用）：复用生成请求正在使用的账号，不另外选号、不占用并发名额，
// 失败也不改变账户状态（不冷却、不标记认证失败）。计数带 WithoutAuthRecovery 标记，遇到 401 不续签，
// 否则会重置同一账户正在流式输出的 WAA runtime
func (s *PooledService) CountTokensForLease(ctx context.Context, lease *AccountLease, request TokenCountRequest) (TokenCount, error) {
	if lease == nil {
		return TokenCount{}, fmt.Errorf("计数需要账户租约")
	}
	ctx = WithoutAuthRecovery(ContextWithAccountLease(ctx, lease))
	return s.client.CountTokensForAccount(ctx, lease.Account().ID, request)
}
