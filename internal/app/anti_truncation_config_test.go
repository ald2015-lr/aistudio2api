package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/replytail"
)

// 抗截断的 7 个配置在生成服务这一侧（docs/anti-truncation.md 3.2.3、3.2.4，第 5 节第 8 步；ANTI_TRUNCATION_BLOCK_RETRIES、ANTI_TRUNCATION_BLOCK_SWITCH
// 见 3.14.6、3.12，ANTI_TRUNCATION_TAIL_CHECK 见 3.5.5）：保存后对新请求
// 立即生效（热更新，进行中的请求按开始时的值）、旧版页面不带字段时沿用现值、管理页提交超出范围时拒绝保存、启动时无效值按默认值并在管理页提示；
// ANTI_TRUNCATION_ENABLED=false 时 full- 按普通请求处理、long- 按第 2 步之前的规则（对照测试见 legacy_long_test.go）；LONG_OUTPUT_ENABLED=false 只关
// long-；ANTI_TRUNCATION_NONSTREAM_FAILURE=error、FULL_OUTPUT_WRAP=false、ANTI_TRUNCATION_MAX_ROUNDS=0、ANTI_TRUNCATION_BLOCK_RETRIES、
// ANTI_TRUNCATION_BLOCK_SWITCH、ANTI_TRUNCATION_TAIL_CHECK 经公开协议入口的效果

// antiTruncationConfigKeys 为 7 个配置键与 LONG_OUTPUT_ENABLED（测试前从进程环境变量清掉：环境变量优先于 .env）
var antiTruncationConfigKeys = []string{
	"ANTI_TRUNCATION_ENABLED", "ANTI_TRUNCATION_MAX_ROUNDS", "ANTI_TRUNCATION_NONSTREAM_FAILURE", "ANTI_TRUNCATION_BLOCK_RETRIES",
	"ANTI_TRUNCATION_BLOCK_SWITCH", "ANTI_TRUNCATION_TAIL_CHECK", "FULL_OUTPUT_WRAP", "LONG_OUTPUT_ENABLED", "LONG_OUTPUT_MAX_TOKENS",
}

// antiTruncationHotManager 返回接上 service 的管理器（保存设置经 UpdateRuntimeConfig 热更新到 service）与 .env 路径
func antiTruncationHotManager(t *testing.T, service *trackedService) (*runtimeManager, string) {
	t.Helper()
	for _, key := range antiTruncationConfigKeys {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	manager, path := newMediaHotManager(t)
	generation := manager.current
	admin := generation.admin.(*runtimeAdmin)
	admin.service, admin.pool, generation.service = service, service.pool, service
	return manager, path
}

// saveAntiTruncation 经管理页的保存路径改 6 个配置（nil 为不带这个字段，沿用现值；ANTI_TRUNCATION_TAIL_CHECK 一律不带，见 saveTailCheck），
// 返回保存的结果
func saveAntiTruncation(
	t *testing.T, manager *runtimeManager, enabled *bool, rounds *int, failure *string, retries *int, blockSwitch *bool, wrap *bool,
) api.RuntimeConfig {
	t.Helper()
	value, err := manager.RuntimeConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	value.AntiTruncationEnabled, value.AntiTruncationMaxRounds, value.AntiTruncationNonstreamFailure, value.FullOutputWrap = enabled, rounds, failure, wrap
	value.AntiTruncationBlockRetries, value.AntiTruncationBlockSwitch, value.AntiTruncationTailCheck = retries, blockSwitch, nil
	return updateAntiTruncation(t, manager, value)
}

// saveTailCheck 经管理页的保存路径只改 ANTI_TRUNCATION_TAIL_CHECK（其余 6 个抗截断字段不带，沿用现值），返回保存的结果
func saveTailCheck(t *testing.T, manager *runtimeManager, tailCheck string) api.RuntimeConfig {
	t.Helper()
	value, err := manager.RuntimeConfig(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	value.AntiTruncationEnabled, value.AntiTruncationMaxRounds, value.AntiTruncationNonstreamFailure, value.FullOutputWrap = nil, nil, nil, nil
	value.AntiTruncationBlockRetries, value.AntiTruncationBlockSwitch, value.AntiTruncationTailCheck = nil, nil, &tailCheck
	return updateAntiTruncation(t, manager, value)
}

// updateAntiTruncation 保存 value，要求热更新、不提示重启
func updateAntiTruncation(t *testing.T, manager *runtimeManager, value api.RuntimeConfig) api.RuntimeConfig {
	t.Helper()
	updated, err := manager.UpdateRuntimeConfig(context.Background(), value)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ServiceRestartRequired || updated.ManagementRestartRequired {
		t.Fatalf("抗截断设置应热更新、不提示重启：%+v", updated)
	}
	return updated
}

func boolRef(value bool) *bool       { return &value }
func intRef(value int) *int          { return &value }
func stringRef(value string) *string { return &value }

// preparedOptions 按当前设置给一个新请求填抗截断参数（选号前的处理），返回处理后的请求
func preparedOptions(service *trackedService, id string, long, full bool) aistudio.GenerateRequest {
	request := deadlineRequest(id)
	request.LongOutput, request.FullOutput = long, full
	service.prepareAntiTruncation(&request)
	return request
}

// requestProgressLogs 返回一个请求的进度日志
func requestProgressLogs(service *trackedService, id string) []string {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	var messages []string
	for _, entry := range service.requests.logs {
		if entry.Event == "request.progress" && entry.Request != nil && entry.Request.ID == id {
			messages = append(messages, entry.Message)
		}
	}
	return messages
}

// TestAntiTruncationHotConfig 7 个配置保存后立即生效、不提示重启：写进 .env，读取时总是返回，生效日志一行；下一个请求立即按新值（每个配置各一例），
// 已经开始的请求按开始时取的那一份（改用其他模型重新判断时同样沿用）；旧版页面不带字段时沿用现值；是热更新字段（liveFieldsEqual 为假、
// requiresRebuild 为假），生效配置比较包含它们，旧版页面不带时按生效值比较
func TestAntiTruncationHotConfig(t *testing.T) {
	service, _ := runningGenerateService(t, &pacedService{}, context.Background(), time.Minute, "alice@example.com")
	service.setLongOutput(true, 300)
	manager, path := antiTruncationHotManager(t, service)
	if value := runtimeConfigDTO(config.Default()); value.AntiTruncationEnabled == nil || !*value.AntiTruncationEnabled ||
		value.AntiTruncationMaxRounds == nil || *value.AntiTruncationMaxRounds != 5 || value.AntiTruncationNonstreamFailure == nil ||
		*value.AntiTruncationNonstreamFailure != "partial" || value.AntiTruncationBlockRetries == nil || *value.AntiTruncationBlockRetries != 3 ||
		value.AntiTruncationBlockSwitch == nil || *value.AntiTruncationBlockSwitch || value.AntiTruncationTailCheck == nil ||
		*value.AntiTruncationTailCheck != "fence,tag" || value.FullOutputWrap == nil || !*value.FullOutputWrap {
		t.Fatalf("读取的默认值 = %v %v %v %v %v %v %v", value.AntiTruncationEnabled, value.AntiTruncationMaxRounds, value.AntiTruncationNonstreamFailure,
			value.AntiTruncationBlockRetries, value.AntiTruncationBlockSwitch, value.AntiTruncationTailCheck, value.FullOutputWrap)
	}
	// 没有写这一项的配置（Config{} 字面量的空串）读取时同样返回默认的规范写法
	literal := config.Default()
	literal.AntiTruncationTailCheck = ""
	if value := runtimeConfigDTO(literal); value.AntiTruncationTailCheck == nil || *value.AntiTruncationTailCheck != "fence,tag" {
		t.Fatalf("空的结尾核对读取时应为默认 fence,tag：%v", value.AntiTruncationTailCheck)
	}
	// inflight 为保存之前就开始的请求：它的参数在开始时取好
	inflight := preparedOptions(service, "req-inflight", true, false)
	if options := inflight.AntiTruncation; options == nil || options.MaxRounds != 5 || options.FailureError || options.WrapDisabled || options.Disabled ||
		options.BlockLegacy || options.BlockRetries != 3 || options.BlockSwitch || options.TailCheckOff || options.TailChecks != replytail.DefaultClasses {
		t.Fatalf("默认参数 = %+v", options)
	}
	// 名称带 long-、full- 而源模型不适用（协议层只记 Alias、不设标记）的请求同样在开始时取一份：额度用完改用能续写的目标模型时 Retarget 才设标记，
	// 那时仍按开始时的值；按普通请求发送（标记不设），不写任何说明。不带前缀的普通请求不取
	aliasLong, aliasFull := deadlineRequest("req-alias-long"), deadlineRequest("req-alias-full")
	aliasLong.Alias, aliasFull.Alias = &aistudio.RequestAlias{Long: true}, &aistudio.RequestAlias{Full: true}
	for _, request := range []*aistudio.GenerateRequest{&aliasLong, &aliasFull} {
		service.prepareAntiTruncation(request)
		if options := request.AntiTruncation; options == nil ||
			*options != (aistudio.AntiTruncationOptions{MaxRounds: 5, BlockRetries: 3, TailChecks: replytail.DefaultClasses}) ||
			request.LongOutput || request.FullOutput {
			t.Fatalf("名称带前缀、标记未设的请求开始时应取一份默认参数且不设标记：%+v long=%v full=%v", options, request.LongOutput, request.FullOutput)
		}
		if logs := requestProgressLogs(service, request.ID); len(logs) != 0 {
			t.Fatalf("标记未设的请求不应写说明: %v", logs)
		}
	}
	if plain := preparedOptions(service, "req-plain", false, false); plain.AntiTruncation != nil {
		t.Fatalf("普通请求不应取抗截断参数: %+v", plain.AntiTruncation)
	}

	saveAntiTruncation(t, manager, nil, intRef(0), nil, nil, nil, nil)
	if options := preparedOptions(service, "req-rounds", true, false).AntiTruncation; options.MaxRounds != 0 || options.FailureError || options.Disabled {
		t.Fatalf("ANTI_TRUNCATION_MAX_ROUNDS=0 后下一个请求 = %+v", options)
	}
	saveAntiTruncation(t, manager, nil, nil, stringRef("ERROR"), nil, nil, nil)
	if options := preparedOptions(service, "req-failure", true, false).AntiTruncation; !options.FailureError || options.MaxRounds != 0 {
		t.Fatalf("ANTI_TRUNCATION_NONSTREAM_FAILURE=error 后下一个请求 = %+v", options)
	}
	saveAntiTruncation(t, manager, nil, nil, nil, intRef(1), nil, nil)
	if options := preparedOptions(service, "req-retries", true, false).AntiTruncation; options.BlockLegacy || options.BlockRetries != 1 ||
		!options.FailureError {
		t.Fatalf("ANTI_TRUNCATION_BLOCK_RETRIES=1 后下一个请求 = %+v", options)
	}
	saveAntiTruncation(t, manager, nil, nil, nil, intRef(0), nil, nil)
	if options := preparedOptions(service, "req-legacy", true, false).AntiTruncation; !options.BlockLegacy || options.BlockRetries != 0 ||
		!options.FailureError {
		t.Fatalf("ANTI_TRUNCATION_BLOCK_RETRIES=0 后下一个请求应按原规则（BlockLegacy）= %+v", options)
	}
	saveAntiTruncation(t, manager, nil, nil, nil, nil, boolRef(true), nil)
	if options := preparedOptions(service, "req-switch", false, true).AntiTruncation; !options.BlockSwitch || !options.BlockLegacy || !options.FailureError {
		t.Fatalf("ANTI_TRUNCATION_BLOCK_SWITCH=true 后下一个请求 = %+v", options)
	}
	// 结尾核对：不分大小写、去空白、去重、顺序不限，按规范写法保存；off 为 TailCheckOff（类别为 0）
	saveTailCheck(t, manager, " TAG ,tag")
	if options := preparedOptions(service, "req-tail-tag", true, false).AntiTruncation; options.TailCheckOff ||
		options.TailChecks != replytail.ClassTag || !options.BlockSwitch || !options.FailureError {
		t.Fatalf("ANTI_TRUNCATION_TAIL_CHECK=tag 后下一个请求 = %+v", options)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), "ANTI_TRUNCATION_TAIL_CHECK=tag\n") {
		t.Fatalf(".env 应按规范写法保存结尾核对：\n%s", data)
	}
	saveTailCheck(t, manager, "OFF")
	if options := preparedOptions(service, "req-tail-off", true, false).AntiTruncation; !options.TailCheckOff || options.TailChecks != 0 ||
		!options.BlockSwitch {
		t.Fatalf("ANTI_TRUNCATION_TAIL_CHECK=off 后下一个请求 = %+v", options)
	}
	saveAntiTruncation(t, manager, nil, nil, nil, nil, nil, boolRef(false))
	if options := preparedOptions(service, "req-wrap", false, true).AntiTruncation; !options.WrapDisabled || !options.FailureError || !options.BlockLegacy ||
		!options.BlockSwitch || !options.TailCheckOff {
		t.Fatalf("FULL_OUTPUT_WRAP=false 后下一个 full- 请求 = %+v", options)
	}
	saveAntiTruncation(t, manager, boolRef(false), nil, nil, nil, nil, nil)
	full := preparedOptions(service, "req-disabled-full", false, true)
	if full.FullOutput || full.LongOutput || !progressLogged(service, fullOutputDisabledNote) {
		t.Fatalf("ANTI_TRUNCATION_ENABLED=false 后 full- 应按普通请求处理：%+v", full)
	}
	if long := preparedOptions(service, "req-disabled-long", true, false); !long.LongOutput || !long.AntiTruncation.Disabled {
		t.Fatalf("ANTI_TRUNCATION_ENABLED=false 后 long- 应按抗截断之前的规则：%+v", long.AntiTruncation)
	}
	// 进行中的请求：参数不随保存改变；改用其他模型重新判断时沿用开始时的那一份（不按保存后的新值去掉标记）
	if options := inflight.AntiTruncation; options.MaxRounds != 5 || options.FailureError || options.WrapDisabled || options.Disabled ||
		options.BlockLegacy || options.BlockRetries != 3 || options.BlockSwitch || options.TailCheckOff || options.TailChecks != replytail.DefaultClasses {
		t.Fatalf("进行中的请求应按开始时的值：%+v", options)
	}
	retarget := inflight
	retarget.FullOutput = true
	service.prepareAntiTruncation(&retarget)
	if !retarget.FullOutput || retarget.AntiTruncation.Disabled {
		t.Fatalf("改用其他模型重新判断时应沿用开始时的设置：%+v", retarget.AntiTruncation)
	}
	// 开始时标记未设（源模型不适用）、改用能续写的目标模型后 Retarget 按 Alias 设标记：同样按开始时的设置（long- 不落到抗截断之前的规则，
	// full- 不被去掉）
	aliasLong.LongOutput, aliasFull.FullOutput = true, true
	service.prepareAntiTruncation(&aliasLong)
	service.prepareAntiTruncation(&aliasFull)
	if !aliasLong.LongOutput || aliasLong.AntiTruncation.Disabled || legacyLongOutput(aliasLong) || aliasLong.AntiTruncation.MaxRounds != 5 ||
		aliasLong.AntiTruncation.BlockLegacy {
		t.Fatalf("开始时标记未设的 long- 改用其他模型后应按开始时的设置：%+v", aliasLong.AntiTruncation)
	}
	if !aliasFull.FullOutput || aliasFull.AntiTruncation.Disabled || aliasFull.AntiTruncation.WrapDisabled || aliasFull.AntiTruncation.FailureError {
		t.Fatalf("开始时标记未设的 full- 改用其他模型后应按开始时的设置：%+v", aliasFull.AntiTruncation)
	}

	data, _ := os.ReadFile(path)
	for _, line := range []string{
		"ANTI_TRUNCATION_ENABLED=false\n", "ANTI_TRUNCATION_MAX_ROUNDS=0\n", "ANTI_TRUNCATION_NONSTREAM_FAILURE=error\n", "ANTI_TRUNCATION_BLOCK_RETRIES=0\n",
		"ANTI_TRUNCATION_BLOCK_SWITCH=true\n", "ANTI_TRUNCATION_TAIL_CHECK=off\n", "FULL_OUTPUT_WRAP=false\n",
	} {
		if !strings.Contains(string(data), line) {
			t.Fatalf(".env 缺少 %q:\n%s", line, data)
		}
	}
	// 生效日志整行比对：只有 7 个键与取值，不带任何其他配置（凭据、代理等）；后加的 ANTI_TRUNCATION_BLOCK_RETRIES、ANTI_TRUNCATION_BLOCK_SWITCH、
	// ANTI_TRUNCATION_TAIL_CHECK 接在末尾
	const applied = "抗截断设置已更新并立即生效 | ANTI_TRUNCATION_ENABLED=false | ANTI_TRUNCATION_MAX_ROUNDS=0 | " +
		"ANTI_TRUNCATION_NONSTREAM_FAILURE=error | FULL_OUTPUT_WRAP=false | ANTI_TRUNCATION_BLOCK_RETRIES=0 | ANTI_TRUNCATION_BLOCK_SWITCH=true | " +
		"ANTI_TRUNCATION_TAIL_CHECK=off"
	if !slices.Contains(serviceLogMessages(manager.requests), applied) {
		t.Fatalf("缺少生效日志 %q: %v", applied, serviceLogMessages(manager.requests))
	}
	if !slices.ContainsFunc(serviceLogMessages(manager.requests), func(message string) bool {
		return strings.HasSuffix(message, " | ANTI_TRUNCATION_BLOCK_SWITCH=true | ANTI_TRUNCATION_TAIL_CHECK=tag")
	}) {
		t.Fatalf("保存 tag 时的生效日志应写规范写法：%v", serviceLogMessages(manager.requests))
	}
	read, err := manager.RuntimeConfig(context.Background())
	if err != nil || *read.AntiTruncationEnabled || *read.AntiTruncationMaxRounds != 0 || *read.AntiTruncationNonstreamFailure != "error" ||
		*read.AntiTruncationBlockRetries != 0 || !*read.AntiTruncationBlockSwitch || *read.AntiTruncationTailCheck != "off" || *read.FullOutputWrap ||
		read.ServiceRestartRequired {
		t.Fatalf("读取配置: %+v err=%v", read, err)
	}
	// 旧版页面不带这些字段：沿用现值，日志不再写（没有变化）
	before := len(serviceLogMessages(manager.requests))
	saveAntiTruncation(t, manager, nil, nil, nil, nil, nil, nil)
	if settings := service.antiTruncationSettings(); settings.enabled || settings.maxRounds != 0 || !settings.failureError || settings.blockRetries != 0 ||
		!settings.blockSwitch || !settings.tailCheckOff || settings.tailChecks != 0 || settings.wrap {
		t.Fatalf("旧版页面保存后应沿用现值：%+v", settings)
	}
	for _, message := range serviceLogMessages(manager.requests)[before:] {
		if strings.Contains(message, "抗截断设置已更新") {
			t.Fatalf("没有变化时不应再写生效日志: %s", message)
		}
	}
	saveAntiTruncation(t, manager, boolRef(true), intRef(8), stringRef("partial"), intRef(3), boolRef(false), boolRef(true))
	saveTailCheck(t, manager, "tag,fence")
	if settings := service.antiTruncationSettings(); settings != (antiTruncationSettings{
		enabled: true, maxRounds: 8, blockRetries: 3, tailChecks: replytail.DefaultClasses, wrap: true,
	}) {
		t.Fatalf("改回后 = %+v", settings)
	}

	active := config.Default()
	for name, change := range map[string]func(*config.Config){
		"ANTI_TRUNCATION_ENABLED":           func(cfg *config.Config) { cfg.AntiTruncationEnabled = false },
		"ANTI_TRUNCATION_MAX_ROUNDS":        func(cfg *config.Config) { cfg.AntiTruncationMaxRounds = 0 },
		"ANTI_TRUNCATION_NONSTREAM_FAILURE": func(cfg *config.Config) { cfg.AntiTruncationNonstreamFailure = "error" },
		"ANTI_TRUNCATION_BLOCK_RETRIES":     func(cfg *config.Config) { cfg.AntiTruncationBlockRetries = 0 },
		"ANTI_TRUNCATION_BLOCK_SWITCH":      func(cfg *config.Config) { cfg.AntiTruncationBlockSwitch = true },
		"ANTI_TRUNCATION_TAIL_CHECK":        func(cfg *config.Config) { cfg.AntiTruncationTailCheck = "tag" },
		"FULL_OUTPUT_WRAP":                  func(cfg *config.Config) { cfg.FullOutputWrap = false },
	} {
		changed := active
		change(&changed)
		if liveFieldsEqual(changed, active) || requiresRebuild(changed, active) {
			t.Fatalf("%s 变化应按热更新处理", name)
		}
		dto := runtimeConfigDTO(changed)
		if sameDataConfig(dto, active, dataConfigOverrides{}) || !sameDataConfig(dto, changed, dataConfigOverrides{}) {
			t.Fatalf("生效配置比较应包含 %s", name)
		}
		dto.AntiTruncationEnabled, dto.AntiTruncationMaxRounds, dto.AntiTruncationNonstreamFailure, dto.FullOutputWrap = nil, nil, nil, nil
		dto.AntiTruncationBlockRetries, dto.AntiTruncationBlockSwitch, dto.AntiTruncationTailCheck = nil, nil, nil
		if !sameDataConfig(dto, active, dataConfigOverrides{}) {
			t.Fatalf("%s：旧版页面不带这些字段时按生效值比较", name)
		}
	}
	// 结尾核对按规范写法比较：页面提交的大小写、先后与生效值不同而含义相同时算没有变化；空值按默认 fence,tag
	dto := runtimeConfigDTO(active)
	upper := "Tag, FENCE"
	dto.AntiTruncationTailCheck = &upper
	if !sameDataConfig(dto, active, dataConfigOverrides{}) || !antiTruncationFieldsEqual(literal, active) {
		t.Fatal("结尾核对应按规范写法比较")
	}
}

// TestAntiTruncationTailCheckParseAgreement ANTI_TRUNCATION_TAIL_CHECK 的两份解析一致：config 包只存规范写法、用自己的小名单校验（不依赖 replytail），
// 生成服务按 replytail.ParseClasses 转成位集。同一份写法在两边要么都有效、规范写法与位集的写法相同（off 对应 TailCheckOff），要么都无效
func TestAntiTruncationTailCheckParseAgreement(t *testing.T) {
	for _, value := range []string{
		"", " ", "fence", "tag", "fence,tag", "tag,fence", "TAG , fence", "fence,fence", "fence,", ",tag,,", "off", "OFF", "off,off",
		",", " , ", "off,fence", "tag,off", "colon", "fence,colon", "fences", "true", "fence tag", "fence;tag",
	} {
		mode := config.NormalizeAntiTruncationTailCheck(value)
		valid := config.Default()
		valid.AntiTruncationTailCheck = mode
		configOK := valid.Validate() == nil
		classes, off, ok := replytail.ParseClasses(value)
		if configOK != ok {
			t.Errorf("%q：config 有效=%t，replytail 有效=%t", value, configOK, ok)
			continue
		}
		if !ok {
			continue
		}
		settings := antiTruncationSettingsOf(valid)
		canonical := config.AntiTruncationTailCheckOrDefault(mode)
		if settings.tailCheckOff != off || settings.tailChecks != classes || settings.tailCheck() != canonical ||
			(off && canonical != "off") || (!off && classes.String() != canonical) {
			t.Errorf("%q：规范写法 %q，设置 %+v，replytail %v off=%t", value, canonical, settings, classes, off)
		}
		if options := settings.options(); options.TailCheckOff != off || options.TailChecks != classes {
			t.Errorf("%q：请求参数 %+v", value, options)
		}
	}
	// 类别为 0 而没有关闭（结构体零值）按默认 fence,tag，与 aistudio 的零值约定相同
	if (antiTruncationSettings{}).tailCheck() != "fence,tag" || defaultAntiTruncationSettings.tailCheck() != "fence,tag" {
		t.Fatal("类别为 0 而没有关闭时应写默认 fence,tag")
	}
}

// TestAntiTruncationConfigRejected 管理页提交超出范围的值时拒绝保存（400 invalid_config，写明键名），.env 不变、生效值不变；启动时 .env 里的无效值按默认值
// 生效，读取配置时列在无效项里（管理页顶部提示，原值与原因），7 个字段返回默认值
func TestAntiTruncationConfigRejected(t *testing.T) {
	service, _ := runningGenerateService(t, &pacedService{}, context.Background(), time.Minute, "alice@example.com")
	manager, path := antiTruncationHotManager(t, service)
	before, _ := os.ReadFile(path)
	for _, test := range []struct {
		name      string
		rounds    *int
		failure   *string
		retries   *int
		tailCheck *string
		key       string
	}{
		{name: "轮数 9", rounds: intRef(9), key: "ANTI_TRUNCATION_MAX_ROUNDS 必须是 0 到 8 的整数"},
		{name: "轮数 -1", rounds: intRef(-1), key: "ANTI_TRUNCATION_MAX_ROUNDS 必须是 0 到 8 的整数"},
		{name: "写出方式 retry", failure: stringRef("retry"), key: "ANTI_TRUNCATION_NONSTREAM_FAILURE 必须是 partial 或 error"},
		{name: "写出方式为空", failure: stringRef(" "), key: "ANTI_TRUNCATION_NONSTREAM_FAILURE 必须是 partial 或 error"},
		{name: "换写法 4", retries: intRef(4), key: "ANTI_TRUNCATION_BLOCK_RETRIES 必须是 0 到 3 的整数"},
		{name: "换写法 -1", retries: intRef(-1), key: "ANTI_TRUNCATION_BLOCK_RETRIES 必须是 0 到 3 的整数"},
		{name: "结尾核对 off 与类别同时", tailCheck: stringRef("off,fence"), key: config.AntiTruncationTailCheckInvalidMessage},
		{name: "结尾核对 open 的细分", tailCheck: stringRef("colon"), key: config.AntiTruncationTailCheckInvalidMessage},
		{name: "结尾核对只有逗号", tailCheck: stringRef(","), key: config.AntiTruncationTailCheckInvalidMessage},
		{name: "结尾核对为空", tailCheck: stringRef(" "), key: config.AntiTruncationTailCheckInvalidMessage},
	} {
		value, err := manager.RuntimeConfig(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		value.AntiTruncationMaxRounds, value.AntiTruncationNonstreamFailure = test.rounds, test.failure
		value.AntiTruncationBlockRetries, value.AntiTruncationTailCheck = test.retries, test.tailCheck
		_, err = manager.UpdateRuntimeConfig(context.Background(), value)
		var opErr *adminOperationError
		if !errors.As(err, &opErr) || opErr.status != http.StatusBadRequest || opErr.code != "invalid_config" || !strings.Contains(opErr.message, test.key) {
			t.Fatalf("%s：应拒绝保存（400 invalid_config，%q），得到 %v", test.name, test.key, err)
		}
		if after, _ := os.ReadFile(path); string(after) != string(before) {
			t.Fatalf("%s：拒绝保存时 .env 不应改变", test.name)
		}
		if settings := service.antiTruncationSettings(); settings != defaultAntiTruncationSettings {
			t.Fatalf("%s：拒绝保存时生效值不应改变：%+v", test.name, settings)
		}
	}
	invalid := "ANTI_TRUNCATION_ENABLED=maybe\nANTI_TRUNCATION_MAX_ROUNDS=9\nANTI_TRUNCATION_NONSTREAM_FAILURE=retry\nANTI_TRUNCATION_BLOCK_RETRIES=7\n" +
		"ANTI_TRUNCATION_BLOCK_SWITCH=on\nANTI_TRUNCATION_TAIL_CHECK=fence,off\nFULL_OUTPUT_WRAP=nope\n"
	if err := os.WriteFile(path, append(before, invalid...), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := manager.RuntimeConfig(context.Background())
	if err != nil || !*read.AntiTruncationEnabled || *read.AntiTruncationMaxRounds != 5 || *read.AntiTruncationNonstreamFailure != "partial" ||
		*read.AntiTruncationBlockRetries != 3 || *read.AntiTruncationBlockSwitch || *read.AntiTruncationTailCheck != "fence,tag" || !*read.FullOutputWrap {
		t.Fatalf("无效值应按默认值：%+v err=%v", read, err)
	}
	reasons := map[string]string{}
	for _, item := range read.InvalidConfig {
		reasons[item.Key] = item.Value + " | " + item.Reason
	}
	for key, want := range map[string]string{
		"ANTI_TRUNCATION_ENABLED":           "maybe | ANTI_TRUNCATION_ENABLED 必须是 true 或 false",
		"ANTI_TRUNCATION_MAX_ROUNDS":        "9 | ANTI_TRUNCATION_MAX_ROUNDS 必须是 0 到 8 的整数（0 表示不发救援轮）",
		"ANTI_TRUNCATION_NONSTREAM_FAILURE": "retry | ANTI_TRUNCATION_NONSTREAM_FAILURE 必须是 partial 或 error",
		"ANTI_TRUNCATION_BLOCK_RETRIES":     "7 | ANTI_TRUNCATION_BLOCK_RETRIES 必须是 0 到 3 的整数（0 表示按原规则：同一拦截原因连续 2 次就停）",
		"ANTI_TRUNCATION_BLOCK_SWITCH":      "on | ANTI_TRUNCATION_BLOCK_SWITCH 必须是 true 或 false",
		"ANTI_TRUNCATION_TAIL_CHECK":        "fence,off | " + config.AntiTruncationTailCheckInvalidMessage,
		"FULL_OUTPUT_WRAP":                  "nope | FULL_OUTPUT_WRAP 必须是 true 或 false",
	} {
		if reasons[key] != want {
			t.Fatalf("无效项 %s = %q，期望 %q（全部：%+v）", key, reasons[key], want, read.InvalidConfig)
		}
	}
	// 启动时应用：无效值按默认值，抗截断设置为默认
	cfg, err := config.Load(path)
	if err != nil || antiTruncationSettingsOf(cfg) != defaultAntiTruncationSettings {
		t.Fatalf("启动时按默认值应用：%+v err=%v", antiTruncationSettingsOf(cfg), err)
	}
}

// accountPinnedService 把请求固定到一个账号（不允许救援换号），其余照生成服务
type accountPinnedService struct {
	*trackedService
	account string
}

func (service accountPinnedService) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	request.AccountID = service.account
	return service.trackedService.Generate(ctx, request)
}

// TestAntiTruncationConfigNextRequest 经公开协议入口：保存设置之后的下一个请求立即按新值（每个配置各一例，都经管理页的保存路径）：
//   - ANTI_TRUNCATION_MAX_ROUNDS=0：long- 第一轮断流不发救援轮（上游 1 次），200 + length，provider_finish_reason=interrupted，已写内容保留；
//   - ANTI_TRUNCATION_BLOCK_RETRIES：已输出后连续两轮被上游以 prohibited_content 拦截，默认（3）第 3 次发送换成第 2 级的写法要求、写完救回
//     （recovery 带 block_rewrite，写一行换写法的说明）；保存 0 之后的下一个请求按原规则同因重复就停（上游 2 次，200 + length）；
//   - ANTI_TRUNCATION_BLOCK_SWITCH：默认（关闭）时同一断点连续被拦 5 次都在一个账号上发、阶梯用完停；保存 true 之后的下一个请求第 4 级换到另一个账号
//     接着写完（recovery 带 switch 与 block_switch，账本目标账号为新账号）；
//   - ANTI_TRUNCATION_NONSTREAM_FAILURE=error：long- 非流式救不回回 502（固定英文文案，不含已写内容），long- 流式不受影响（200 + length）；
//   - FULL_OUTPUT_WRAP=false：能包裹的 full- 一律改用结束标记（请求体没有 final 声明、带标记规则），写“不包裹：FULL_OUTPUT_WRAP 已关闭”；
//   - ANTI_TRUNCATION_ENABLED=false：full- 按普通请求处理（不扣住、不加标记，写一行说明）
func TestAntiTruncationConfigNextRequest(t *testing.T) {
	broken := `[[` + longTextOnlyFrame("第一轮写到一半，") + `]]`
	// rejected 为写出正文后流尾 4xx（不可续写）：救不回
	rejected := `[[` + longTextOnlyFrame("第一轮写到一半，") + `],[3,"Request contains an invalid argument."]]`
	chat := func(model string, stream bool) string {
		body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]}`
		if stream {
			body = `{"model":"` + model + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		}
		return body
	}
	post := func(t *testing.T, service *trackedService, body string) (int, string, []api.AccessLog) {
		t.Helper()
		admin := &accessLogCapture{}
		recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, "/v1/chat/completions", body)
		return recorder.Code, recorder.Body.String(), entries
	}
	t.Run("ANTI_TRUNCATION_MAX_ROUNDS", func(t *testing.T) {
		upstream := &longRuntimeUpstream{streams: []string{broken, longFrames("不应发出。", 1, [3]int64{40, 20, 60})}}
		service := antiTruncationProtocolService(t, upstream)
		manager, _ := antiTruncationHotManager(t, service)
		saveAntiTruncation(t, manager, nil, intRef(0), nil, nil, nil, nil)
		code, body, _ := post(t, service, chat("long-test-model", false))
		if code != http.StatusOK || len(upstream.accounts()) != 1 || !strings.Contains(body, "第一轮写到一半，") ||
			!strings.Contains(body, `"finish_reason":"length"`) || !strings.Contains(body, `"provider_finish_reason":"interrupted"`) {
			t.Fatalf("状态 %d 上游 %d 次: %s", code, len(upstream.accounts()), body)
		}
		if !progressLogged(service, "救援轮数已用完（0）") {
			t.Fatalf("应写救援轮数用完: %v", serviceLogMessages(service.requests))
		}
	})
	t.Run("ANTI_TRUNCATION_BLOCK_RETRIES", func(t *testing.T) {
		blocked := func(text string) string { return longFrames(text, 8, [3]int64{40, 20, 60}) }
		upstream := &longRuntimeUpstream{streams: []string{
			blocked("第一轮写到一半，"), blocked("接着写一句，"), longFrames("换了写法写完。", 1, [3]int64{40, 20, 60}),
			blocked("第一轮写到一半，"), blocked("接着写一句，"), longFrames("不应发出。", 1, [3]int64{40, 20, 60}),
		}}
		service := antiTruncationProtocolService(t, upstream)
		manager, _ := antiTruncationHotManager(t, service)
		code, body, entries := post(t, service, chat("long-test-model", false))
		sent := upstream.sentBodies()
		// 级 1 那一轮 “接着写一句，” 没有句子边界又被拦截：整段是还没交出的残句，回退丢掉（docs/anti-truncation.md 3.9.1），客户端与级 2 的模型轮都没有它
		if code != http.StatusOK || len(sent) != 3 || !strings.Contains(body, "第一轮写到一半，换了写法写完。") || strings.Contains(body, "接着写一句") ||
			strings.Contains(sent[2], "接着写一句") || !strings.Contains(body, `"finish_reason":"stop"`) {
			t.Fatalf("默认应按阶梯救回：状态 %d 上游 %d 次: %s", code, len(sent), body)
		}
		// 提示原文没有引号与反斜杠，在请求体里逐字出现
		if !strings.Contains(sent[1], aistudio.ContinuationPrompt) || strings.Contains(sent[1], aistudio.BlockedContinuationPrompts[0]) ||
			!strings.Contains(sent[2], aistudio.BlockedContinuationPrompts[0]) || strings.Contains(sent[2], aistudio.ContinuationPrompt) {
			t.Fatal("第 2 次发送应原样续写、第 3 次换成第 2 级的写法要求")
		}
		if len(entries) != 1 || entries[0].Recovery != "recovered:prohibited_content,prohibited_content;rollback,block_rewrite" ||
			!progressLogged(service, "抗截断 | 上游拦截后换写法续写 | 第 3 轮 | 写法=概括写法 | 原因=prohibited_content | 同一断点第 2 次") ||
			!progressLogged(service, "抗截断 | 第 2 轮被上游拦截，退回到上一个完整句子 | 丢掉未交出的 18 字节") {
			t.Fatalf("应记 rollback、block_rewrite 并写回退与换写法的说明：%+v %v", entries, serviceLogMessages(service.requests))
		}
		saveAntiTruncation(t, manager, nil, nil, nil, intRef(0), nil, nil)
		code, body, entries = post(t, service, chat("long-test-model", false))
		sent = upstream.sentBodies()
		if code != http.StatusOK || len(sent) != 5 || !strings.Contains(body, `"finish_reason":"length"`) ||
			!strings.Contains(body, `"provider_finish_reason":"interrupted"`) || !strings.Contains(sent[4], aistudio.ContinuationPrompt) {
			t.Fatalf("ANTI_TRUNCATION_BLOCK_RETRIES=0 应按原规则同因重复就停：状态 %d 上游 %d 次: %s", code, len(sent), body)
		}
		if len(entries) != 1 || entries[0].Recovery != "partial:prohibited_content,prohibited_content;same_cause" ||
			!progressLogged(service, "同因重复：prohibited_content 连续 2 次") {
			t.Fatalf("应按原规则停：%+v %v", entries, serviceLogMessages(service.requests))
		}
	})
	t.Run("ANTI_TRUNCATION_BLOCK_SWITCH", func(t *testing.T) {
		blocked := func(text string) string { return longFrames(text, 8, [3]int64{40, 20, 60}) }
		ladder := []string{blocked("第一句。"), blocked("第二句。"), blocked("第三句。"), blocked("第四句。")}
		streams := append(slices.Clone(ladder), blocked("第五句。"))
		streams = append(append(streams, ladder...), longFrames("换了账号写完。", 1, [3]int64{40, 20, 60}))
		upstream := &longRuntimeUpstream{streams: streams}
		service := antiTruncationProtocolService(t, upstream)
		manager, _ := antiTruncationHotManager(t, service)
		code, body, entries := post(t, service, chat("long-test-model", false))
		calls := upstream.accounts()
		if code != http.StatusOK || len(calls) != 5 || slices.ContainsFunc(calls, func(account string) bool { return account != calls[0] }) ||
			!strings.Contains(body, `"finish_reason":"length"`) || len(entries) != 1 ||
			entries[0].Recovery != "partial:"+strings.Repeat("prohibited_content,", 4)+"prohibited_content;block_rewrite,block_skip,same_cause" {
			t.Fatalf("默认关闭时第 4 级应在原账号上发：状态 %d 上游 %v 访问日志 %+v: %s", code, calls, entries, body)
		}
		saveAntiTruncation(t, manager, nil, nil, nil, nil, boolRef(true), nil)
		code, body, entries = post(t, service, chat("long-test-model", false))
		calls = upstream.accounts()
		if code != http.StatusOK || len(calls) != 10 || !strings.Contains(body, "第一句。第二句。第三句。第四句。换了账号写完。") ||
			!strings.Contains(body, `"finish_reason":"stop"`) {
			t.Fatalf("打开之后第 4 级应换号写完：状态 %d 上游 %v: %s", code, calls, body)
		}
		if slices.ContainsFunc(calls[5:9], func(account string) bool { return account != calls[5] }) || calls[9] == calls[5] {
			t.Fatalf("第 4 级应在另一个账号上发：%v", calls[5:])
		}
		if len(entries) != 1 || entries[0].Account != calls[9] ||
			entries[0].Recovery != "recovered:prohibited_content,prohibited_content,prohibited_content,switch;block_rewrite,block_switch,block_skip" ||
			!progressLogged(service, "原因=上游拦截（prohibited_content） | 已输出=") {
			t.Fatalf("应记 switch 与 block_switch：%+v %v", entries, serviceLogMessages(service.requests))
		}
	})
	t.Run("ANTI_TRUNCATION_TAIL_CHECK", func(t *testing.T) {
		// 第一轮把 [[END]] 写在没闭合的代码块里、以 stop 结束：默认（fence,tag）发一轮结尾核对补上闭合；保存 off 之后的下一个请求不核对（标记照样按结尾删掉）
		unclosed := func() string { return longFrames("示例：\n```go\nfunc main() {}\n[[END]]", 1, [3]int64{40, 20, 60}) }
		upstream := &longRuntimeUpstream{streams: []string{
			unclosed(), longFrames("```\n[[END]]", 1, [3]int64{40, 20, 60}), unclosed(), longFrames("不应发出。", 1, [3]int64{40, 20, 60}),
		}, literal: true}
		service := antiTruncationProtocolService(t, upstream)
		manager, _ := antiTruncationHotManager(t, service)
		code, body, entries := post(t, service, chat("long-test-model", false))
		sent := upstream.sentBodies()
		if code != http.StatusOK || len(sent) != 2 || !strings.Contains(body, "func main() {}\\n```\"") || strings.Contains(body, "END]]") ||
			!strings.Contains(body, `"finish_reason":"stop"`) || !strings.Contains(sent[1], fmt.Sprintf(aistudio.TailCheckFencePrompt, "```")) {
			t.Fatalf("默认应发一轮结尾核对补上闭合：状态 %d 上游 %d 次: %s", code, len(sent), body)
		}
		if len(entries) != 1 || entries[0].Recovery != "recovered:tail_fence;tail_closed" {
			t.Fatalf("应记 tail_fence 与 tail_closed：%+v", entries)
		}
		saveTailCheck(t, manager, "off")
		code, body, entries = post(t, service, chat("long-test-model", false))
		sent = upstream.sentBodies()
		if code != http.StatusOK || len(sent) != 3 || !strings.Contains(body, "func main() {}\"") || strings.Contains(body, "END]]") ||
			!strings.Contains(body, `"finish_reason":"stop"`) || len(entries) != 1 || entries[0].Recovery != "" {
			t.Fatalf("ANTI_TRUNCATION_TAIL_CHECK=off 之后不应核对：状态 %d 上游 %d 次 %+v: %s", code, len(sent), entries, body)
		}
	})
	t.Run("ANTI_TRUNCATION_NONSTREAM_FAILURE", func(t *testing.T) {
		upstream := &longRuntimeUpstream{streams: []string{rejected, rejected}}
		service := antiTruncationProtocolService(t, upstream)
		manager, _ := antiTruncationHotManager(t, service)
		saveAntiTruncation(t, manager, nil, nil, stringRef("error"), nil, nil, nil)
		code, body, _ := post(t, service, chat("long-test-model", false))
		if code != http.StatusBadGateway || !strings.Contains(body, "The response was interrupted upstream and could not be completed. Please retry.") ||
			strings.Contains(body, "第一轮写到一半") || len(upstream.accounts()) != 1 {
			t.Fatalf("long- 非流式应回 502：状态 %d 上游 %d 次: %s", code, len(upstream.accounts()), body)
		}
		code, body, _ = post(t, service, chat("long-test-model", true))
		if code != http.StatusOK || !strings.Contains(body, "第一轮写到一半，") || !strings.Contains(body, `"finish_reason":"length"`) {
			t.Fatalf("long- 流式不受影响：状态 %d: %s", code, body)
		}
	})
	t.Run("FULL_OUTPUT_WRAP", func(t *testing.T) {
		upstream := &longRuntimeUpstream{streams: []string{longFrames("一次写完。", 1, [3]int64{40, 20, 60})}}
		service := wrapProtocolService(t, upstream)
		manager, _ := antiTruncationHotManager(t, service)
		saveAntiTruncation(t, manager, nil, nil, nil, nil, nil, boolRef(false))
		code, body, entries := post(t, service, chat("full-test-model", false))
		sent := upstream.sentBodies()
		if code != http.StatusOK || !strings.Contains(body, "一次写完。") || len(sent) != 1 || !strings.Contains(sent[0], endMarkerRule) ||
			strings.Contains(sent[0], `"final"`) {
			t.Fatalf("状态 %d 上游 %d 次: %s", code, len(sent), body)
		}
		if !progressLogged(service, "工具包裹 | 不包裹：FULL_OUTPUT_WRAP 已关闭") || len(entries) != 1 || strings.Contains(","+entries[0].RequestFlags+",", ",wrap,") {
			t.Fatalf("应写不包裹的原因、不记 wrap: %v", serviceLogMessages(service.requests))
		}
	})
	t.Run("ANTI_TRUNCATION_ENABLED", func(t *testing.T) {
		upstream := &longRuntimeUpstream{streams: []string{longFrames("一次写完。", 1, [3]int64{40, 20, 60})}}
		service := wrapProtocolService(t, upstream)
		manager, _ := antiTruncationHotManager(t, service)
		saveAntiTruncation(t, manager, boolRef(false), nil, nil, nil, nil, nil)
		code, body, entries := post(t, service, chat("full-test-model", false))
		sent := upstream.sentBodies()
		if code != http.StatusOK || !strings.Contains(body, "一次写完。") || len(sent) != 1 || strings.Contains(sent[0], endMarkerRule) ||
			strings.Contains(sent[0], `"final"`) {
			t.Fatalf("状态 %d 上游 %d 次: %s", code, len(sent), body)
		}
		if !progressLogged(service, fullOutputDisabledNote) || progressLogged(service, "full- 前缀已识别") || progressLogged(service, "工具包裹") {
			t.Fatalf("应写一行说明、按普通请求处理: %v", serviceLogMessages(service.requests))
		}
		if len(entries) != 1 || !strings.Contains(","+entries[0].RequestFlags+",", ",full,") {
			t.Fatalf("请求标志仍记名称带的 full：%+v", entries)
		}
	})
}

// TestAntiTruncationFailureErrorAccountOnce ANTI_TRUNCATION_NONSTREAM_FAILURE=error 时 long- 非流式救不回（固定账号、不换号，已写出正文后流尾 429）：
// 回 502，账号状态只按流内错误处理一次（4xx 证据一行、不升档的冷却一次），失败行只写一行；同样的 long- 流式请求交出已写内容（200 + length），
// 账号状态同样只处理一次
func TestAntiTruncationFailureErrorAccountOnce(t *testing.T) {
	quota := `[[` + longTextOnlyFrame("第一轮写到一半，") + `],[8,"Resource has been exhausted (e.g. check quota)."]]`
	for _, test := range []struct {
		name   string
		body   string
		status int
	}{
		{name: "非流式", body: `{"model":"long-test-model","messages":[{"role":"user","content":"hi"}]}`, status: http.StatusBadGateway},
		{name: "流式", body: `{"model":"long-test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`, status: http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: []string{quota, "不应再发"}}
			service := antiTruncationProtocolService(t, upstream)
			service.setAntiTruncation(antiTruncationSettings{enabled: true, maxRounds: 5, failureError: true, wrap: true})
			admin := &accessLogCapture{}
			handler := api.NewHandler(accountPinnedService{service, "alice@example.com"}, api.Config{APIKey: "sk-test", Admin: admin})
			recorder, _ := postFallbackTo(t, handler, admin, "/v1/chat/completions", test.body)
			body := recorder.Body.String()
			if recorder.Code != test.status || len(upstream.accounts()) != 1 {
				t.Fatalf("状态 %d（期望 %d）上游 %d 次: %s", recorder.Code, test.status, len(upstream.accounts()), body)
			}
			if test.status == http.StatusOK && (!strings.Contains(body, "第一轮写到一半，") || !strings.Contains(body, `"finish_reason":"length"`)) {
				t.Fatalf("流式应交出已写内容: %s", body)
			}
			if test.status != http.StatusOK && (strings.Contains(body, "第一轮写到一半") ||
				!strings.Contains(body, "The response was interrupted upstream and could not be completed. Please retry.")) {
				t.Fatalf("非流式应回固定英文文案: %s", body)
			}
			service.pool.WaitBackground()
			if count := progressCount(service, "上游返回 4xx"); count != 1 {
				t.Fatalf("4xx 证据应只记一行，得到 %d: %v", count, serviceLogMessages(service.requests))
			}
			if count := runtimeLogCount(service, "账号冷却 | 类型=限流"); count != 1 {
				t.Fatalf("429 应只写一次冷却，得到 %d: %v", count, serviceLogMessages(service.requests))
			}
			if !service.pool.AccountCoolingDown("alice@example.com", testRuntimeModel) {
				t.Fatal("429 应写回该模型的冷却")
			}
		})
	}
}

// TestLongOutputEnabledOnlyLong 第 8 步之后 LONG_OUTPUT_ENABLED=false 只关 long-：long- 按普通请求处理（写原有的说明），full- 照常抗截断（已识别、
// 加结束标记）
func TestLongOutputEnabledOnlyLong(t *testing.T) {
	upstream := &longRuntimeUpstream{streams: []string{
		longFrames("一次写完。", 1, [3]int64{40, 20, 60}), longFrames("一次写完。", 1, [3]int64{40, 20, 60}),
	}}
	service := antiTruncationProtocolService(t, upstream)
	service.setLongOutput(false, 300)
	admin := &accessLogCapture{}
	handler := api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin})
	for _, model := range []string{"long-test-model", "full-test-model"} {
		recorder, _ := postFallbackTo(t, handler, admin, "/v1/chat/completions", `{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`)
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "一次写完。") {
			t.Fatalf("%s：状态 %d: %s", model, recorder.Code, recorder.Body.String())
		}
	}
	sent := upstream.sentBodies()
	if len(sent) != 2 || strings.Contains(sent[0], endMarkerRule) || !strings.Contains(sent[1], endMarkerRule) {
		t.Fatalf("long- 不应加结束标记、full- 应加：%d 次", len(sent))
	}
	if !progressLogged(service, longOutputDisabledNote) || !progressLogged(service, "模型名带 full- 前缀已识别") ||
		progressLogged(service, "模型名带 full- 前缀，但自动续写已关闭") {
		t.Fatalf("日志: %v", serviceLogMessages(service.requests))
	}
}

// TestAntiTruncationDisabledLongOnBuild 抗截断关闭的 long- 请求落到 Build（所有账号的 Playground 冷却）：照第 2 步之前按普通请求处理，写那时的说明
// （不写“自动续写与抗截断照常进行”），写到单轮上限也不续写（上游只收到 1 次），不附 provider_finish_reason，Build 租约不标记 long-
func TestAntiTruncationDisabledLongOnBuild(t *testing.T) {
	upstream := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"写到单轮上限"}, "MAX_TOKENS", "", false), "不应再发"}}
	service := buildProtocolService(t, upstream, false)
	upstream.pool = service.pool
	service.setAntiTruncation(antiTruncationSettings{enabled: false, maxRounds: 5, wrap: true})
	admin := &accessLogCapture{}
	recorder, _ := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, "/v1/chat/completions",
		`{"model":"long-test-model","messages":[{"role":"user","content":"hi"}]}`)
	body := recorder.Body.String()
	if recorder.Code != http.StatusOK || len(upstream.accounts()) != 1 || !strings.Contains(body, "写到单轮上限") ||
		!strings.Contains(body, `"finish_reason":"length"`) || strings.Contains(body, "provider_finish_reason") {
		t.Fatalf("状态 %d 上游 %d 次: %s", recorder.Code, len(upstream.accounts()), body)
	}
	if !progressLogged(service, legacyLongBuildNote) || progressLogged(service, "自动续写与抗截断照常进行") {
		t.Fatalf("应写第 2 步之前的经 Build 说明: %v", serviceLogMessages(service.requests))
	}
	if active := upstream.longOutputActive(); len(active) != 1 || active[0] {
		t.Fatalf("Build 租约不应标记 long-：%v", active)
	}
}

// TestAntiTruncationRuntimeWiring 经 newRuntime 装配（生产装配，启动与因配置变化重建生成服务都走这里）：启动时按配置应用 7 项抗截断设置，
// 不等管理页保存一次；生成服务按这份设置给 long-、full- 请求填抗截断参数
func TestAntiTruncationRuntimeWiring(t *testing.T) {
	isolateDisableNotes(t)
	root := filepath.Join(t.TempDir(), "auth")
	writeEnableTestAccount(t, root, "wiring-anti@example.com", true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := newRequestRegistry(ctx)
	cfg := config.Default()
	cfg.AuthStates = root
	cfg.WAABackend = config.WAABackendGo
	cfg.AntiTruncationEnabled = false
	cfg.AntiTruncationMaxRounds = 0
	cfg.AntiTruncationNonstreamFailure = config.AntiTruncationFailureError
	cfg.AntiTruncationBlockRetries = 0
	cfg.AntiTruncationBlockSwitch = true
	cfg.AntiTruncationTailCheck = "tag"
	cfg.FullOutputWrap = false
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
	want := antiTruncationSettings{enabled: false, maxRounds: 0, failureError: true, blockRetries: 0, blockSwitch: true, tailChecks: replytail.ClassTag, wrap: false}
	if settings := admin.service.antiTruncationSettings(); settings != want {
		t.Fatalf("启动时应按配置应用抗截断设置：%+v，期望 %+v", settings, want)
	}
	if options := admin.service.antiTruncationSettings().options(); options != (aistudio.AntiTruncationOptions{
		MaxRounds: 0, FailureError: true, WrapDisabled: true, Disabled: true, BlockLegacy: true, BlockSwitch: true, TailChecks: replytail.ClassTag,
	}) {
		t.Fatalf("请求抗截断参数 = %+v", options)
	}
}
