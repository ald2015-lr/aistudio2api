package app

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 自动打开内置工具的设置在生成服务这一侧（docs/auto-tools.md 2.2、10.A2、A2b）：保存后对新请求立即生效、进行中的请求沿用开始时的一份（换号后也沿用）、
// 旧版页面不带字段时沿用现值、只改这一项不需重启；经启动应用的服务默认 early，直接构造、没有应用过设置的服务为 off

// autoToolsGatedUpstream 为热更新测试的上游：第一次发送先阻塞到 release 关闭、再以模型额度 429 失败（换号）；之后照常回答。记下每次发送的账号、
// 请求体与请求开始时取的自动工具参数
type autoToolsGatedUpstream struct {
	mu      sync.Mutex
	entered chan struct{}
	release chan struct{}
	calls   []autoToolsGatedCall
}

type autoToolsGatedCall struct {
	account string
	body    string
	options *aistudio.AutoToolsOptions
}

func (upstream *autoToolsGatedUpstream) protected() aistudio.ProtectedTransport {
	return aistudio.ProtectedTransportFunc(func(ctx context.Context, request aistudio.GenerateRequest, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
		account := request.AccountID
		if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
			lease.RecordGenerationSent()
			account = lease.Account().ID
		}
		upstream.mu.Lock()
		index := len(upstream.calls)
		upstream.calls = append(upstream.calls, autoToolsGatedCall{account: account, body: string(rpc.Body), options: request.AutoTools})
		upstream.mu.Unlock()
		if index == 0 {
			close(upstream.entered)
			select {
			case <-upstream.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return nil, &aistudio.RPCError{
				Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8,
				Message: "Quota exceeded for quota metric 'Generate requests' and limit 'Generate requests per minute per user'.",
				Metadata: map[string]string{
					"quota_limit_value": "12", "quota_unit": "1/min/{project}/{user}", "window_start_time": strconv.FormatInt(time.Now().Unix(), 10),
					"quota_metric": "alkalimakersuite-pa.googleapis.com/generate_requests_global", "quota_limit": "GeneratePerMinutePerProjectPerUser",
				},
			}
		}
		return &aistudio.RPCResponse{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {aistudio.JSONProtobufContentType}},
			Body: io.NopCloser(strings.NewReader(autoGoldenStream(autoGoldenText, autoGoldenStop))),
		}, nil
	})
}

func (upstream *autoToolsGatedUpstream) snapshot() []autoToolsGatedCall {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	return slices.Clone(upstream.calls)
}

// saveAutoBuiltinTools 经管理页的保存路径改 AUTO_BUILTIN_TOOLS（nil 为不带这个字段，沿用现值），返回保存的结果
func saveAutoBuiltinTools(t *testing.T, manager *runtimeManager, mode *string) {
	t.Helper()
	value, err := manager.RuntimeConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	value.AutoBuiltinTools = mode
	updated, err := manager.UpdateRuntimeConfig(context.Background(), value)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ServiceRestartRequired || updated.ManagementRestartRequired {
		t.Fatalf("自动打开内置工具设置应热更新、不提示重启：%+v", updated)
	}
}

// preparedAutoTools 按当前设置给一个新请求取一份自动工具参数（选号前的处理）
func preparedAutoTools(service *trackedService) *aistudio.AutoToolsOptions {
	request := aistudio.GenerateRequest{ID: "req-next", Model: testRuntimeModel}
	service.prepareAutoTools(&request)
	return request.AutoTools
}

// TestAutoBuiltinToolsHotReload 见 docs/auto-tools.md 10.A2：改 fallback → 下一个请求 AutoTools.Early=false；进行中的请求（假上游阻塞住）沿用 early，换号后
// 第二个账号的发送仍带搜索；L9 原文；改 off → 下一个请求 AutoTools == nil；旧版页面不带字段时沿用现值、不再写 L9；只改这一项不需重启（sameDataConfig）
func TestAutoBuiltinToolsHotReload(t *testing.T) {
	t.Setenv("AUTO_BUILTIN_TOOLS", "")
	os.Unsetenv("AUTO_BUILTIN_TOOLS")
	upstream := &autoToolsGatedUpstream{entered: make(chan struct{}), release: make(chan struct{})}
	service := autoToolsGoldenService(t, &autoToolsGoldenUpstream{})
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	row := catalogTestRow(testRuntimeModel, 0.7)
	row[6] = 8192
	row[64] = []int{1, 9, 10, 12, 13}
	data, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, row)))
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{"alice@example.com", "bob@example.com"} {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	}
	service.service = client
	manager, path := antiTruncationHotManager(t, service)
	// 与启动时的应用相同（runtime.go 的 newRuntime）：默认 early
	if service.setAutoBuiltinTools(config.AutoBuiltinToolsOrDefault(config.Default().AutoBuiltinTools)) != true {
		t.Fatal("从没有应用过设置改为 early 应算变化")
	}
	if options := preparedAutoTools(service); options == nil || !options.Early {
		t.Fatalf("默认 early 时下一个请求 = %+v", options)
	}

	// 进行中的请求：开始时取 early，第一次发送阻塞住
	request := aistudio.GenerateRequest{
		ID: "req-inflight", Model: testRuntimeModel,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "网络搜索最新新闻"}}}},
	}
	service.prepareAutoTools(&request)
	requestCtx, requestCancel := context.WithTimeout(service.lifecycle, 20*time.Second)
	defer requestCancel()
	events := make(chan aistudio.Event, 16)
	go service.generateWithRetry(service.lifecycle, requestCtx, requestCancel, time.Now(), request, "", events, newGenerationDiagnostics(request, "未发送"))
	select {
	case <-upstream.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("进行中的请求没有发到上游")
	}

	mode := "fallback"
	saveAutoBuiltinTools(t, manager, &mode)
	if options := preparedAutoTools(service); options == nil || options.Early {
		t.Fatalf("改 fallback 后下一个请求 = %+v", options)
	}
	if !slices.Contains(serviceLogMessages(manager.requests), "自动打开内置工具设置已更新并立即生效 | AUTO_BUILTIN_TOOLS=fallback（失败后才开）") {
		t.Fatalf("缺少 L9：%q", serviceLogMessages(manager.requests))
	}
	// 放开第一次发送：模型额度 429 换号，第二个账号的发送仍按开始时的 early（带搜索）
	close(upstream.release)
	for range events {
	}
	calls := upstream.snapshot()
	if len(calls) != 2 || calls[0].account == calls[1].account {
		t.Fatalf("应换号发两次：%+v", calls)
	}
	for index, call := range calls {
		if call.options == nil || !call.options.Early || !strings.Contains(call.body, `[[null,null,null,[null,[[]]]]]`) {
			t.Fatalf("第 %d 次发送应沿用开始时的 early（带搜索）：%+v %s", index+1, call.options, call.body)
		}
	}

	mode = "OFF"
	saveAutoBuiltinTools(t, manager, &mode)
	if options := preparedAutoTools(service); options != nil {
		t.Fatalf("改 off 后下一个请求不应带自动工具参数：%+v", options)
	}
	if !slices.Contains(serviceLogMessages(manager.requests), "自动打开内置工具设置已更新并立即生效 | AUTO_BUILTIN_TOOLS=off（关闭）") {
		t.Fatalf("缺少 off 的 L9：%q", serviceLogMessages(manager.requests))
	}
	data2, _ := os.ReadFile(path)
	if !strings.Contains(string(data2), "\nAUTO_BUILTIN_TOOLS=off\n") {
		t.Fatalf(".env 应写规范写法 off：\n%s", data2)
	}
	read, err := manager.RuntimeConfig(context.Background())
	if err != nil || read.AutoBuiltinTools == nil || *read.AutoBuiltinTools != "off" || read.ServiceRestartRequired {
		t.Fatalf("读取配置：%v err=%v", read.AutoBuiltinTools, err)
	}
	// 旧版页面不带这个字段：沿用现值，不再写 L9
	before := len(serviceLogMessages(manager.requests))
	saveAutoBuiltinTools(t, manager, nil)
	if service.autoBuiltinToolsMode() != "off" {
		t.Fatalf("旧版页面保存后应沿用现值：%s", service.autoBuiltinToolsMode())
	}
	for _, message := range serviceLogMessages(manager.requests)[before:] {
		if strings.Contains(message, "自动打开内置工具设置已更新") {
			t.Fatalf("没有变化时不应再写 L9：%s", message)
		}
	}
	mode = "early"
	saveAutoBuiltinTools(t, manager, &mode)
	if !slices.Contains(serviceLogMessages(manager.requests), "自动打开内置工具设置已更新并立即生效 | AUTO_BUILTIN_TOOLS=early（提前开 + 失败兜底）") {
		t.Fatalf("缺少 early 的 L9：%q", serviceLogMessages(manager.requests))
	}
	// 开关式写法（第 13 节合并后整体复查第 10 条）：false 按 off、yes 按 early，.env 按规范写法写出
	for _, alias := range []struct{ value, want string }{{"false", "off"}, {"Yes", "early"}} {
		mode = alias.value
		saveAutoBuiltinTools(t, manager, &mode)
		if service.autoBuiltinToolsMode() != alias.want {
			t.Fatalf("提交 %q 应按 %s 生效：%s", alias.value, alias.want, service.autoBuiltinToolsMode())
		}
		if saved, _ := os.ReadFile(path); !strings.Contains(string(saved), "\nAUTO_BUILTIN_TOOLS="+alias.want+"\n") {
			t.Fatalf("提交 %q 后 .env 应写 %s：\n%s", alias.value, alias.want, saved)
		}
	}
	// 管理页提交无效值：拒绝保存，生效值不变
	value, _ := manager.RuntimeConfig(context.Background())
	for _, bad := range []string{"", "sometimes"} {
		value.AutoBuiltinTools = &bad
		if _, err := manager.UpdateRuntimeConfig(context.Background(), value); err == nil || !strings.Contains(err.Error(), config.AutoBuiltinToolsInvalidMessage) {
			t.Fatalf("提交 %q 应拒绝保存：%v", bad, err)
		}
	}
	if service.autoBuiltinToolsMode() != "early" {
		t.Fatalf("拒绝保存后生效值不变：%s", service.autoBuiltinToolsMode())
	}

	// 是热更新字段：只改这一项不需重启，生效配置比较包含它，旧版页面不带时按生效值比较
	active := config.Default()
	changed := active
	changed.AutoBuiltinTools = "fallback"
	if liveFieldsEqual(changed, active) || requiresRebuild(changed, active) {
		t.Fatal("AUTO_BUILTIN_TOOLS 变化应按热更新处理")
	}
	dto := runtimeConfigDTO(changed)
	if sameDataConfig(dto, active, dataConfigOverrides{}) || !sameDataConfig(dto, changed, dataConfigOverrides{}) {
		t.Fatal("生效配置比较应包含 AUTO_BUILTIN_TOOLS")
	}
	dto.AutoBuiltinTools = nil
	if !sameDataConfig(dto, active, dataConfigOverrides{}) {
		t.Fatal("旧版页面不带这个字段时按生效值比较")
	}
	literal := active
	literal.AutoBuiltinTools = ""
	if !liveFieldsEqual(literal, active) {
		t.Fatal("空值按默认 early 比较")
	}
	if value := runtimeConfigDTO(config.Config{}); value.AutoBuiltinTools == nil || *value.AutoBuiltinTools != "early" {
		t.Fatalf("读取配置时空值按默认 early 返回：%v", value.AutoBuiltinTools)
	}
}

// TestAutoBuiltinToolsDefaultLanding 见 docs/auto-tools.md 10.A2b：经启动应用路径（newRuntime，config.Default()）建出的服务，下一个请求 AutoTools.Early=true；
// 直接写 trackedService{…} 字面量、没有应用过设置的服务 AutoTools == nil；setAutoBuiltinTools("off") 从 nil 改 off 返回“没有变化”
func TestAutoBuiltinToolsDefaultLanding(t *testing.T) {
	t.Setenv("AUTO_BUILTIN_TOOLS", "")
	os.Unsetenv("AUTO_BUILTIN_TOOLS")
	isolateDisableNotes(t)
	root := filepath.Join(t.TempDir(), "auth")
	writeEnableTestAccount(t, root, "wiring-auto@example.com", true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := newRequestRegistry(ctx)
	cfg := config.Default()
	cfg.AuthStates = root
	cfg.WAABackend = config.WAABackendGo
	lifecycle, stop := context.WithCancel(ctx)
	useTempCatalogCacheDir(t)
	_, admin, closeRuntime, err := newRuntime(ctx, lifecycle, cfg, requests, nil)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	t.Cleanup(admin.pool.WaitBackground)
	defer func() {
		stop()
		if err := closeRuntime(); err != nil {
			t.Error(err)
		}
	}()
	if options := preparedAutoTools(admin.service); options == nil || !options.Early || admin.service.autoBuiltinToolsMode() != "early" {
		t.Fatalf("经启动应用的服务默认应为 early：%+v", options)
	}
	for _, message := range serviceLogMessages(requests) {
		if strings.Contains(message, "自动打开内置工具设置已更新") {
			t.Fatalf("启动时静默应用，不写 L9：%s", message)
		}
	}
	// 直接构造、没有应用过设置：off
	literal := &trackedService{}
	if options := preparedAutoTools(literal); options != nil || literal.autoBuiltinToolsMode() != "off" {
		t.Fatalf("没有应用过设置的服务应为 off：%+v", options)
	}
	if literal.setAutoBuiltinTools("off") {
		t.Fatal("从没有应用过设置改为 off 不应算变化")
	}
	if !(&trackedService{}).setAutoBuiltinTools("fallback") {
		t.Fatal("从没有应用过设置改为 fallback 应算变化")
	}
	// 已经带着参数的请求（改用其他模型重新整理时沿用开始时的一份）不重新取
	kept := &aistudio.AutoToolsOptions{Early: true}
	request := aistudio.GenerateRequest{AutoTools: kept}
	literal.prepareAutoTools(&request)
	if request.AutoTools != kept {
		t.Fatal("已经带着参数时应保留")
	}
}
