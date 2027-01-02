package config

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultAuthStates         = "auth"
	defaultListenAddr         = "127.0.0.1:2048"
	defaultInitTimeout        = 2 * time.Minute
	defaultRequestTimeout     = 5 * time.Minute
	defaultPrimaryQueueWait   = 10 * time.Second
	defaultWarmWorkerLimit    = 5
	defaultMaxActiveWorkers   = 10
	defaultWarmConcurrency    = 2
	defaultAccountConcurrency = 2
	// defaultOtherQueueWait 为不在主用列表里的模型的排队上限默认值（OTHER_QUEUE_WAIT）：与出口排队上限、常见的 Ultra/Pro 排队上限一致，
	// 加 5 秒余量后不超过流式请求扣住响应头的 50 秒
	defaultOtherQueueWait = 30 * time.Second
	// defaultOverloadRetry、defaultOverloadPause 为模型过载快速失败的默认设置（OVERLOAD_RETRY、OVERLOAD_PAUSE，见 app/overload_guard.go）：
	// 过载比例高或刹车试探时过载后最多再换 1 个账号，刹车起始暂停 15 秒（试探失败翻倍，最长 8 倍）；
	// maxOverloadRetry 为 OVERLOAD_RETRY 的上限，minOverloadPause、maxOverloadPause 为 OVERLOAD_PAUSE 不为 0 时的取值范围
	defaultOverloadRetry = 1
	maxOverloadRetry     = 4
	defaultOverloadPause = 15 * time.Second
	minOverloadPause     = 5 * time.Second
	maxOverloadPause     = 5 * time.Minute
	// defaultQuotaProbeLimit 为额度试探（冷启动学习期，QUOTA_PROBE_LIMIT，见 app/quota_probe.go）每个号池每个模型同时最多几个冷启动试探的默认值，
	// maxQuotaProbeLimit 为它的上限（与 OVERLOAD_RETRY 相同）；0 表示关闭
	defaultQuotaProbeLimit = 1
	maxQuotaProbeLimit     = 4
	// defaultAntiTruncationMaxRounds 为 long-、full- 抗截断每个请求最多的救援轮数（ANTI_TRUNCATION_MAX_ROUNDS，docs/anti-truncation.md 3.2.3）
	// 的默认值，maxAntiTruncationMaxRounds 为它的上限；0 表示不发救援轮（交出前的重新生成、救不回时保留内容并标“没写完”照做）
	defaultAntiTruncationMaxRounds = 5
	maxAntiTruncationMaxRounds     = 8
	// defaultAntiTruncationBlockRetries 为已输出后被上游内容拦截时同一断点在原样续写之后最多再换几种写法（ANTI_TRUNCATION_BLOCK_RETRIES，
	// docs/anti-truncation.md 3.14.6）的默认值，maxAntiTruncationBlockRetries 为它的上限（换写法的提示只有 3 种）；0 表示按原规则：同一拦截原因
	// 连续 2 次就停，不换写法，交出前被内容拦截也不降低思考重新生成
	defaultAntiTruncationBlockRetries = 3
	maxAntiTruncationBlockRetries     = 3
	// defaultUltraWarmWorkerLimit 与 defaultUltraMaxActiveWorkers 为 Ultra 分区的常驻与峰值 Worker 数
	defaultUltraWarmWorkerLimit  = 2
	defaultUltraMaxActiveWorkers = 5
	// defaultProWarmWorkerLimit 与 defaultProMaxActiveWorkers 为 Pro 分区（PRO_POOL=true）的常驻与峰值 Worker 数
	defaultProWarmWorkerLimit  = 2
	defaultProMaxActiveWorkers = 5
	// defaultExtraWarmWorkerLimit 与 defaultExtraMaxActiveWorkers 为补充池（EXTRA_POOL=true）的常驻与峰值 Worker 数，
	// defaultExtraPoolMode 为补充池的使用方式（与主号池一起分担）
	defaultExtraWarmWorkerLimit  = 40
	defaultExtraMaxActiveWorkers = 50
	defaultExtraPoolMode         = ExtraPoolModeShare
	// defaultAccountRPMLimit 为单账号每分钟生成请求上限的默认值：上游每账号每分钟 12 次（所有模型、两个通道共用），留出余量；
	// maxAccountRPMLimit 为允许配置的最大值
	defaultAccountRPMLimit = 10
	// defaultStudioKeyDelaySeconds 与 maxStudioKeyDelaySeconds 为批量获取 AI Studio API Key 时相邻两个账户之间间隔的默认值与上限（秒）
	defaultStudioKeyDelaySeconds = 30
	maxStudioKeyDelaySeconds     = 3600
	maxAccountRPMLimit           = 1000
)

const (
	// DefaultProxyPoolFixedAutoReplace 为固定分配下 30 分钟内最多自动换几个坏 IP（坏会话）的默认值（PROXY_POOL_FIXED_AUTO_REPLACE）；
	// MaxProxyPoolFixedAutoReplace 为允许配置的最大值（与端口段最多的端口数相同）
	DefaultProxyPoolFixedAutoReplace = 10
	MaxProxyPoolFixedAutoReplace     = MaxProxyPoolPorts
)

// defaultUltraPrimaryModels 为 Ultra 主用模型的默认列表：Build 独有、需要订阅的模型只有 Ultra 号池能服务，
// 默认让它在 /ultra 上没有额度时立即返回 429，不在号池里挨个换号、现场冷启动
var defaultUltraPrimaryModels = []string{"gemini-4-argon"}

// defaultUltraOnlyModels 与 defaultPaidOnlyModels 为权益规则的默认列表（ULTRA_ONLY_MODELS、PAID_ONLY_MODELS，见 Config.UltraOnlyModels）：
// gemini-4-carbon 只有 Ultra 订阅能用，gemini-3.1-pro-preview 只有付费订阅（Pro 与 Ultra）能用。账户目录不一定标注这些限制，
// 不标注时 ULTRA_INCLUDE_PRO 并入的 Pro 会被选去服务 carbon 并失败
var (
	defaultUltraOnlyModels = []string{"gemini-4-carbon"}
	defaultPaidOnlyModels  = []string{"gemini-3.1-pro-preview"}
)

var configKeys = [...]string{
	"AISTUDIO_AUTH_STATES",
	"LISTEN_ADDR",
	"PROXY_API_KEY",
	"PROXY",
	"PROXY_POOL_MODE",
	"PROXY_POOL_URL",
	"PROXY_POOL_PORT_START",
	"PROXY_POOL_PORT_END",
	"PROXY_POOL_FIXED",
	"PROXY_POOL_FIXED_AUTO_REPLACE",
	"INIT_TIMEOUT",
	"REQUEST_TIMEOUT",
	"FIRST_EVENT_TIMEOUT",
	"STREAM_DATA_HEARTBEAT",
	"WARM_WORKER_LIMIT",
	"MAX_ACTIVE_WORKERS",
	"ULTRA_EXCLUSIVE",
	"ULTRA_INCLUDE_PRO",
	"PRO_POOL",
	"ULTRA_ONLY_MODELS",
	"PAID_ONLY_MODELS",
	"ULTRA_WARM_WORKER_LIMIT",
	"ULTRA_MAX_ACTIVE_WORKERS",
	"PRO_WARM_WORKER_LIMIT",
	"PRO_MAX_ACTIVE_WORKERS",
	"EXTRA_POOL",
	"EXTRA_POOL_MODE",
	"EXTRA_POOL_DEFAULT_PAID",
	"EXTRA_POOL_INCLUDE_ULTRA",
	"EXTRA_WARM_WORKER_LIMIT",
	"EXTRA_MAX_ACTIVE_WORKERS",
	"WARM_STARTUP_CONCURRENCY",
	"PER_ACCOUNT_CONCURRENCY",
	"ACCOUNT_RPM_LIMIT",
	"STUDIO_KEY_DELAY",
	"ROUTING_STRATEGY",
	"UPSTREAM_CHANNELS",
	"STREAM_PLAYGROUND_MODELS",
	"PRIMARY_MODELS",
	"PRIMARY_QUEUE_WAIT",
	"ULTRA_PRIMARY_MODELS",
	"ULTRA_PRIMARY_QUEUE_WAIT",
	"OTHER_QUEUE_WAIT",
	"OVERLOAD_RETRY",
	"OVERLOAD_PAUSE",
	"QUOTA_PROBE_LIMIT",
	"MODEL_FALLBACKS",
	"MODEL_FALLBACK_SCOPE",
	"TEMPORARY_CHAT",
	"IGNORE_CLIENT_SEED",
	"REPEAT_PROMPT_NONCE",
	"ABNORMAL_FINISH_ERROR",
	"MIN_OUTPUT_TOKENS",
	"LONG_OUTPUT_ENABLED",
	"LONG_OUTPUT_MAX_TOKENS",
	"ANTI_TRUNCATION_ENABLED",
	"ANTI_TRUNCATION_MAX_ROUNDS",
	"ANTI_TRUNCATION_NONSTREAM_FAILURE",
	"ANTI_TRUNCATION_BLOCK_RETRIES",
	"ANTI_TRUNCATION_BLOCK_SWITCH",
	"ANTI_TRUNCATION_TAIL_CHECK",
	"FULL_OUTPUT_WRAP",
	"AUTO_BUILTIN_TOOLS",
	"DOWNGRADE_GUARD",
	"DOWNGRADE_GUARD_MODELS",
	"DOWNGRADE_SPEED_THRESHOLD",
	"DOWNGRADE_MIN_TOKENS",
	"DOWNGRADE_MIN_WINDOW_MS",
	"DOWNGRADE_FUZZY_LOW",
	"DOWNGRADE_FUZZY_HIGH",
	"DOWNGRADE_COUNT_TIMEOUT_MS",
	"DOWNGRADE_FAST_MODE",
	"DOWNGRADE_MAX_HOLD_MS",
	"DOWNGRADE_MEMORY_MINUTES",
	"DOWNGRADE_REJECT_STATUS",
	"WAA_BACKEND",
	"MEDIA_OUTPUT",
	"MEDIA_BASE_URL",
	"MEDIA_RETENTION",
	"MEDIA_MAX_SIZE",
	"OMNI_IGNORE_SYSTEM_PROMPT",
	"OMNI_IMAGE_BINDING",
	"AUTO_START",
	"REQUEST_BODY_LOG",
	"ADMIN_PASSWORD",
	"CLUSTER_MODE",
	"CLUSTER_BROWSERS_PER_CORE",
	"CLUSTER_BROWSER_MEM_GB",
	"CLUSTER_MEM_RESERVE_GB",
	"CLUSTER_BROWSER_NICE",
}

// 补充池的使用方式（EXTRA_POOL_MODE）：share 为与主号池一起分担，overflow 为只在主号池不够时补充
const (
	ExtraPoolModeShare    = "share"
	ExtraPoolModeOverflow = "overflow"
)

// 抗截断救不回时的写出方式（ANTI_TRUNCATION_NONSTREAM_FAILURE，docs/anti-truncation.md 3.2.3、3.7.4）：partial 为交出已写内容、标“没写完”，
// error 为丢掉已写内容、返回错误
const (
	AntiTruncationFailurePartial = "partial"
	AntiTruncationFailureError   = "error"
)

// NormalizeAntiTruncationFailure 规范救不回时写出方式的写法：去掉首尾空白、改为小写（不认识的值原样返回，由校验报错）
func NormalizeAntiTruncationFailure(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// AntiTruncationFailureOrDefault 返回救不回时写出方式的规范写法，空值按默认 partial（没有写这一项的 Config{} 字面量与默认值相同）
func AntiTruncationFailureOrDefault(value string) string {
	if mode := NormalizeAntiTruncationFailure(value); mode != "" {
		return mode
	}
	return AntiTruncationFailurePartial
}

// 结尾核对开着的类别（ANTI_TRUNCATION_TAIL_CHECK，docs/anti-truncation.md 3.2.3、3.5.5）：off 为关闭，否则为 fence（代码块没闭合）、tag（自定义
// 标签没闭合或停在标签头里）中的一个或两个，规范写法按 fence,tag 的顺序、逗号分隔。本包只存规范写法、用这份小名单校验（不依赖 internal/replytail），
// 生成服务按 replytail.ParseClasses 转成位集
const (
	AntiTruncationTailCheckOff   = "off"
	AntiTruncationTailCheckFence = "fence"
	AntiTruncationTailCheckTag   = "tag"
	// AntiTruncationTailCheckDefault 为默认值：两类都核对
	AntiTruncationTailCheckDefault = AntiTruncationTailCheckFence + "," + AntiTruncationTailCheckTag
)

// AntiTruncationTailCheckInvalidMessage 为结尾核对类别写法无效时的报错（.env 校验、启动时的无效项与管理页保存共用）
const AntiTruncationTailCheckInvalidMessage = "ANTI_TRUNCATION_TAIL_CHECK 必须是 off，或 fence、tag 中的一个或两个（逗号分隔）"

// NormalizeAntiTruncationTailCheck 规范结尾核对类别的写法：不分大小写，各项去空白、去重、顺序不限，空项跳过，返回 off、fence、tag 或 fence,tag；
// 去空白后为空时返回空（按默认）。不认识的名称、off 与类别同时出现、只有空项时原样返回去空白的小写写法，由校验报错
func NormalizeAntiTruncationTailCheck(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return ""
	}
	items := 0
	var off, fence, tag bool
	for item := range strings.SplitSeq(value, ",") {
		switch strings.TrimSpace(item) {
		case "":
			continue
		case AntiTruncationTailCheckOff:
			off = true
		case AntiTruncationTailCheckFence:
			fence = true
		case AntiTruncationTailCheckTag:
			tag = true
		default:
			return value
		}
		items++
	}
	switch {
	case items == 0 || off && (fence || tag):
		return value
	case off:
		return AntiTruncationTailCheckOff
	case fence && tag:
		return AntiTruncationTailCheckDefault
	case fence:
		return AntiTruncationTailCheckFence
	}
	return AntiTruncationTailCheckTag
}

// AntiTruncationTailCheckOrDefault 返回结尾核对类别的规范写法，空值按默认 fence,tag（没有写这一项的 Config{} 字面量与默认值相同）
func AntiTruncationTailCheckOrDefault(value string) string {
	if mode := NormalizeAntiTruncationTailCheck(value); mode != "" {
		return mode
	}
	return AntiTruncationTailCheckDefault
}

// 自动打开内置工具的方式（AUTO_BUILTIN_TOOLS，docs/auto-tools.md 2.1）：off 为关闭（请求、响应、日志与原先逐字节相同），fallback 为只在模型去调
// 没开的内置工具而失败时打开它重新生成，early 为提前开 + 失败兜底（最后一条用户消息明确要求联网搜索、打开链接或运行代码时第一次就打开）
const (
	AutoBuiltinToolsOff      = "off"
	AutoBuiltinToolsFallback = "fallback"
	AutoBuiltinToolsEarly    = "early"
)

// autoBuiltinToolsAliases 为自动打开内置工具方式的开关式写法（同一组配置里的开关都写 true/false，升级时想保持原样很容易写成 false）：
// false、0、no、off、disable、disabled、none 一律按 off（关闭开关写错不能反而打开），true、1、yes、on、enable、enabled 按 early（默认）
var autoBuiltinToolsAliases = map[string]string{
	"false": AutoBuiltinToolsOff, "0": AutoBuiltinToolsOff, "no": AutoBuiltinToolsOff, "off": AutoBuiltinToolsOff,
	"disable": AutoBuiltinToolsOff, "disabled": AutoBuiltinToolsOff, "none": AutoBuiltinToolsOff,
	"true": AutoBuiltinToolsEarly, "1": AutoBuiltinToolsEarly, "yes": AutoBuiltinToolsEarly, "on": AutoBuiltinToolsEarly,
	"enable": AutoBuiltinToolsEarly, "enabled": AutoBuiltinToolsEarly,
}

// AutoBuiltinToolsInvalidMessage 为自动打开内置工具方式写法无效时的报错（.env 校验、启动时的无效项与管理页保存共用）
const AutoBuiltinToolsInvalidMessage = "AUTO_BUILTIN_TOOLS 必须是 off、fallback 或 early（false、0、no、none、disable、disabled 按 off，true、1、yes、on、enable、enabled 按 early）"

// NormalizeAutoBuiltinTools 规范自动打开内置工具方式的写法：去掉首尾空白、改为小写，开关式写法换成 off 或 early（见 autoBuiltinToolsAliases）；
// 不认识的值原样返回，由校验报错（启动时按默认 early 并在管理页提示）
func NormalizeAutoBuiltinTools(value string) string {
	mode := strings.ToLower(strings.TrimSpace(value))
	if alias, ok := autoBuiltinToolsAliases[mode]; ok {
		return alias
	}
	return mode
}

// AutoBuiltinToolsOrDefault 返回自动打开内置工具方式的规范写法，空值按默认 early（没有写这一项的 Config{} 字面量与默认值相同）
func AutoBuiltinToolsOrDefault(value string) string {
	if mode := NormalizeAutoBuiltinTools(value); mode != "" {
		return mode
	}
	return AutoBuiltinToolsEarly
}

// NormalizeExtraPoolMode 规范补充池使用方式的写法：去掉首尾空白、改为小写（不认识的值原样返回，由校验报错）
func NormalizeExtraPoolMode(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

// upstreamChannels 表示生成请求可启用的上游通道
var upstreamChannels = []string{"playground", "build"}

// WAABackendCamoufox 表示由 Camoufox 页面承担 WAA 生命周期
const WAABackendCamoufox = "camoufox"

// WAABackendGo 表示由纯 Go VM 承担 WAA 生命周期
const WAABackendGo = "go"

// Config 保存服务的全局配置
type Config struct {
	AuthStates             string        `json:"auth_states"`
	ListenAddr             string        `json:"listen_addr"`
	ProxyAPIKey            string        `json:"proxy_api_key"`
	Proxy                  string        `json:"proxy"`
	ProxyPool              ProxyPool     `json:"proxy_pool"` // IP 池（PROXY_POOL_*，见 ProxyPool）：开启时没有自己代理的账户不再用 Proxy；保存后立即生效
	InitTimeout            time.Duration `json:"-"`
	RequestTimeout         time.Duration `json:"-"`
	WarmWorkerLimit        int           `json:"warm_worker_limit"`
	MaxActiveWorkers       int           `json:"max_active_workers"`
	WarmStartupConcurrency int           `json:"warm_startup_concurrency"`
	PerAccountConcurrency  int           `json:"per_account_concurrency"`
	// AccountRPMLimit 为单账号最近 60 秒最多发出的生成请求数（ACCOUNT_RPM_LIMIT，默认 10，0 到 1000）：满了就算忙碌，
	// 请求换到其他账号，热 Worker 都满时启动新的 Worker；只统计本进程，429 冷却仍兜底；0 表示关闭；保存后立即生效
	AccountRPMLimit int `json:"account_rpm_limit"`
	// StudioKeyDelaySeconds 为批量获取 AI Studio API Key 时相邻两个账户之间的间隔（STUDIO_KEY_DELAY，秒，默认 30，0 到 3600）；
	// 获取任务每次等待前重新读取，保存后立即生效
	StudioKeyDelaySeconds int `json:"studio_key_delay"`
	// RoutingStrategy 为账户选择策略（ROUTING_STRATEGY）：round-robin（默认）、fill-first 或 balanced（平均调用：账户池内与 round-robin 相同，
	// 另在 app 层让流量摊到更多账号上，见 app/balanced.go）；保存后立即生效
	RoutingStrategy  string   `json:"routing_strategy"`
	UpstreamChannels []string `json:"upstream_channels"`
	// StreamPlaygroundModels 为流式请求优先走 Playground 的模型 ID（STREAM_PLAYGROUND_MODELS，逗号分隔，默认为空）：
	// 列表中的模型流式请求先不等待地取 Playground 账号，没有立即可用的就改用其他通道；为空时 Playground 与 Build 照常轮询
	StreamPlaygroundModels []string `json:"stream_playground_models"`
	// PrimaryModels 为主用模型 ID（PRIMARY_MODELS，逗号分隔，默认为空），只作用于普通号池（以及 ULTRA_EXCLUSIVE=false 时的普通路径）：
	// 列表中的模型的生成请求等空闲账号或 Worker 最多 PrimaryQueueWait，超过即按 429 返回并带 Retry-After，由客户端稍后重试，
	// 不再排队到请求超时；为空时所有模型照常排队。Ultra 号池用 UltraPrimaryModels
	PrimaryModels []string `json:"primary_models"`
	// PrimaryQueueWait 为主用模型的排队上限（PRIMARY_QUEUE_WAIT，默认 10s，未配置时不超过 REQUEST_TIMEOUT）：只计等待时间
	// （含等待冷启动名额），不计浏览器启动本身与锁等待；
	// 0 表示不排队，没有立即可用的账号或 Worker 就返回 429；不能超过 RequestTimeout
	PrimaryQueueWait time.Duration `json:"-"`
	// UltraPrimaryModels 为 Ultra 主用模型 ID（ULTRA_PRIMARY_MODELS，逗号分隔，默认 gemini-4-argon）：只作用于 Ultra 号池
	// （/ultra 请求，以及 ULTRA_EXCLUSIVE=false 时普通路径上不在 PrimaryModels 里的这些模型），排队上限为 UltraPrimaryQueueWait；
	// 这些模型没有额度时立即返回 429（候选全部冷却立即返回；额度 429 后只用已启动的 Worker，每日额度用完最多再换 2 次账号，
	// 分钟限额与限流最多再换 5 次），不在号池里挨个重试。
	// 写空值表示关闭；进程环境变量的空值不生效（与其他配置项相同），关闭只能在 .env 里写空值或在管理页清空
	UltraPrimaryModels []string `json:"ultra_primary_models"`
	// UltraPrimaryQueueWait 为 Ultra 主用模型的排队上限（ULTRA_PRIMARY_QUEUE_WAIT，规则与 PrimaryQueueWait 相同：默认 10s，
	// 未配置时不超过 REQUEST_TIMEOUT，保存时写具体值）；0 表示不排队；不能超过 RequestTimeout
	UltraPrimaryQueueWait time.Duration `json:"-"`
	// OtherQueueWait 为不在请求号池对应主用列表里的模型（其他模型）的排队上限（OTHER_QUEUE_WAIT，默认 30s，未配置时不超过 REQUEST_TIMEOUT，
	// 保存后立即生效）：这些模型的生成请求因容量原因（账号全部忙碌、没有空闲的 Worker 槽位、Worker 启动或扩容中、补充池忙碌或扩容、
	// 等首个 Worker 预热、等额度试探结果）累计排队超过它即按 429 返回并带 Retry-After，规则与 PrimaryQueueWait 相同（冷却等待不计、
	// 现场冷启动抵扣），出口限速排队另有自己的上限。0 表示关闭（与原先相同，一直排到 REQUEST_TIMEOUT；例外是额度试探进行中、需要冷启动的
	// 请求，0 时不排队、立即返回 429，见 app/quota_probe.go），与 PrimaryQueueWait 的 0（不排队）含义不同；不能超过 RequestTimeout
	OtherQueueWait time.Duration `json:"-"`
	// OverloadRetry 为模型过载（上游 503、协议错误码 14）后最多再换的账号数（OVERLOAD_RETRY，默认 1，0 到 4，保存后立即生效）：
	// 某个模型在一个分区里过载比例高（只收紧时）或刹车试探的请求遇到过载后，最多再换这么多个账号，之后以 503 结束；刹车中进行中的请求
	// （响应头还没写出）遇到过载即停。0 表示不收紧，照旧换号（刹车仍按 OverloadPause 拒绝新请求）
	OverloadRetry int `json:"overload_retry"`
	// OverloadPause 为模型过载刹车的起始暂停（OVERLOAD_PAUSE，默认 15s，0 或 5s 到 5m，保存后立即生效）：某个模型在一个分区里持续过载时
	// 暂停这么久不往上游发新请求（直接返回 503 与 Retry-After），到期后最多同时放 3 个请求试探（上游接下、5 秒内没有报过载即算成功），试探都过载暂停翻倍（最长 8 倍），任何成功立即解除。
	// 0 表示不刹车（只按 OverloadRetry 收紧）；两项都为 0 时与没有这项功能时完全相同（见 app/overload_guard.go）
	OverloadPause time.Duration `json:"-"`
	// QuotaProbeLimit 为额度试探（冷启动学习期）每个号池每个模型同时最多几个冷启动试探（QUOTA_PROBE_LIMIT，默认 1，0 到 4，0 关闭，
	// 保存后立即生效，见 app/quota_probe.go）
	QuotaProbeLimit int `json:"quota_probe_limit"`
	// ModelFallbacks 为额度用完时改用的模型（MODEL_FALLBACKS，规范写法 源模型=目标1|目标2，逗号分隔，默认 gemini-4-argon=gemini-4-carbon,gemini-4-carbon=gemini-4-argon，
	// 保存后立即生效，见 model_fallback.go 与 app/model_fallback.go）：请求的模型在号池里没有可用额度、还没有交出任何事件时按顺序改用目标模型。
	// 写空值表示没有规则；进程环境变量的空值不生效（与其他配置项相同），清空只能在 .env 里写空值或在管理页清空
	ModelFallbacks string `json:"model_fallbacks"`
	// ModelFallbackScope 为改用其他模型的生效范围（MODEL_FALLBACK_SCOPE）：ultra（默认，只对 /ultra 路径的请求）、all（普通路径与 /ultra）、
	// off（关闭，所有请求与没有这项设置时相同）
	ModelFallbackScope string `json:"model_fallback_scope"`
	TemporaryChat      bool   `json:"temporary_chat"`
	// IgnoreClientSeed 为真时忽略客户端传入的 seed，每次请求都使用随机种子
	IgnoreClientSeed bool `json:"ignore_client_seed"`
	// RepeatPromptNonce 为真时，在最后一条用户消息末尾加入不可见随机后缀（客户端指定 seed 或温度为 0 时除外）。
	// 键名沿用早期"只对重复提示词加"时的叫法
	RepeatPromptNonce bool `json:"repeat_prompt_nonce"`
	// AbnormalFinishError 为重新生成用完仍异常结束且没有输出时按错误结束（ABNORMAL_FINISH_ERROR，默认关闭，保存后立即生效）：
	// 上游以 MALFORMED_FUNCTION_CALL、UNEXPECTED_TOOL_CALL 或 MALFORMED_RESPONSE 结束、客户端没收到任何内容时返回 502，
	// 不再交出空回复；Gemini 原生接口照旧以该结束原因结束（见 app/abnormal_finish.go）
	AbnormalFinishError bool `json:"abnormal_finish_error"`
	// MinOutputTokens 为最大输出 token 的下限（MIN_OUTPUT_TOKENS，默认 0，保存后立即生效）：客户端设置的更小值会提高到它（不超过模型上限）；
	// 0 表示不调整，客户端给出的值原样生效（与官网相同）
	MinOutputTokens int `json:"min_output_tokens"`
	// LongOutputEnabled 为模型名带 long- 前缀时自动续写（LONG_OUTPUT_ENABLED，默认开启，保存后立即生效）：关闭时 long- 前缀照常解析，
	// 按普通请求处理（不续写、不抗截断）；full- 不看这一项（由 AntiTruncationEnabled 决定）
	LongOutputEnabled bool `json:"long_output_enabled"`
	// LongOutputMaxTokens 为 long-、full- 请求的输出总上限（正文与思考合计，LONG_OUTPUT_MAX_TOKENS，默认 65536，即官网单次请求最多的输出，保存后
	// 立即生效）：对所有模型都固定按它（含能力码 91 的官网续写），客户端给出的最大输出不论大小都不改变它；轮数约为它除以模型单轮上限（一个请求最多
	// 64 轮），0 表示不延长（写到模型单轮上限就结束，被掐断时照样救援）
	LongOutputMaxTokens int `json:"long_output_max_tokens"`
	// AntiTruncationEnabled 为 long-、full- 抗截断的总开关（ANTI_TRUNCATION_ENABLED，默认开启，保存后对新请求立即生效，docs/anti-truncation.md 3.2.3）：
	// 关闭时 long- 回到只在写到单轮上限时续写（抗截断之前的规则），full- 去掉前缀按普通请求处理；普通请求不受影响。
	// LONG_OUTPUT_ENABLED 只决定认不认 long-（关闭时 long- 按普通请求处理），full- 只由这一项决定
	AntiTruncationEnabled bool `json:"anti_truncation_enabled"`
	// AntiTruncationMaxRounds 为每个请求最多的救援轮数（ANTI_TRUNCATION_MAX_ROUNDS，默认 5，0 到 8，保存后对新请求立即生效）：延长轮不算；
	// 0 表示不发救援轮，交出前的“空回复”“只有思考”重新生成、救不回时保留内容并标“没写完”、完成帧后流尾报错按完成照做（核对轮发不出，
	// 不加结束标记、full- 包裹轮不核对）
	AntiTruncationMaxRounds int `json:"anti_truncation_max_rounds"`
	// AntiTruncationNonstreamFailure 为救不回时的写出方式（ANTI_TRUNCATION_NONSTREAM_FAILURE，partial 默认或 error，保存后对新请求立即生效）：
	// 管全部 full- 请求与 long- 的非流式请求，long- 的流式请求固定 partial；策略提示帧嫌疑、MALFORMED_RESPONSE 第二次出现不受它影响，
	// 始终交出已写内容，上游拦截续写救不回时照它结束（docs/anti-truncation.md 3.7.4、3.16）
	AntiTruncationNonstreamFailure string `json:"anti_truncation_nonstream_failure"`
	// AntiTruncationBlockRetries 为已输出后被上游以内容类原因（safety、recitation、blocklist、prohibited_content、spii）拦截时，同一断点在原样续写之后
	// 最多再换几种写法（ANTI_TRUNCATION_BLOCK_RETRIES，默认 3，0 到 3，保存后对新请求立即生效，docs/anti-truncation.md 3.14.6）：1 用自己的话、
	// 一般读者可读，2 再加“只写概要”，3 再加“略过这一段”；每一轮仍占救援轮数。不为 0 时还没输出就被内容拦截的请求在思考能降低时降低思考重新生成 1 次
	// （3.14.6 的第 0 轮）。0 表示按原规则：同一拦截原因连续 2 次就停，不换写法、交出前不重新生成（与加入这一项之前逐字节相同）。Config{} 字面量为 0
	AntiTruncationBlockRetries int `json:"anti_truncation_block_retries"`
	// AntiTruncationBlockSwitch 为上述阶梯的第 4 级（略过这一段，ANTI_TRUNCATION_BLOCK_RETRIES=3 时才有）是否改在新账号上发（ANTI_TRUNCATION_BLOCK_SWITCH，
	// 默认 false，保存后对新请求立即生效，docs/anti-truncation.md 3.12、3.14.6）：每请求最多 1 次，计入每请求 2 次救援换号；被换下的账号不冷却。
	// 上游对同样的输入给出同样的回复，换号不提高救回率，只是把这一轮放到另一个账号上；账号级原因一律不换号。Config{} 字面量为 false（即默认）
	AntiTruncationBlockSwitch bool `json:"anti_truncation_block_switch"`
	// AntiTruncationTailCheck 为结尾核对开着的类别（ANTI_TRUNCATION_TAIL_CHECK：off，或 fence、tag 中的一个或两个，默认 fence,tag，保存后对新请求
	// 立即生效，docs/anti-truncation.md 3.5.5）：long-、full- 的回复以“写完了”结束（结尾有 [[END]]，或工具包裹 more=false），代码块或有闭合写法的
	// 自定义标签却没闭合时，发一轮结尾核对请模型补上闭合或接着写（每请求最多 1 次，占 ANTI_TRUNCATION_MAX_ROUNDS；缺 [[END]] 时与标记核对合成一轮；
	// 发不出或核对失败时按原来的 stop 交出）。off 时结束标记的例外 3、栅栏换行与账本 tail_kind 照常。按规范写法保存，空值按默认 fence,tag
	AntiTruncationTailCheck string `json:"anti_truncation_tail_check"`
	// FullOutputWrap 为 full- 请求是否用工具包裹（FULL_OUTPUT_WRAP，默认开启，保存后对新请求立即生效）：关闭时 full- 一律改用结束标记
	// [[END]] 加核对（docs/anti-truncation.md 3.6.2 第 1 条；ANTI_TRUNCATION_MAX_ROUNDS=0 时不加标记，见 docs/protocol.md 的结束标记一节）
	FullOutputWrap bool `json:"full_output_wrap"`
	// AutoBuiltinTools 为自动打开内置工具的方式（AUTO_BUILTIN_TOOLS：off、fallback 或 early，默认 early，保存后对新请求立即生效，docs/auto-tools.md）：
	// 客户端没声明任何函数与内置工具时，由本服务替请求打开 google_search、url_context、code_execution（模型目录支持时）。按小写保存，空值按 early
	AutoBuiltinTools string `json:"auto_builtin_tools"`
	// FirstEventTimeout 为每次尝试等待首个上游事件的上限：超时只取消这一次尝试并按超时换号重试；0 表示关闭（默认），
	// 思考很长的模型可能很久才有第一个事件
	FirstEventTimeout time.Duration `json:"-"`
	// StreamDataHeartbeat 为数据型心跳（STREAM_DATA_HEARTBEAT，默认开启，保存后立即生效）：每次心跳都写一块中转会按 data 转发、不带内容的
	// 空数据（Gemini SSE 为空候选块，OpenAI Chat 为空 delta 块），首个事件还没到就提交响应头时提交时也写一块，代替只写换行或 SSE 注释；
	// 官方 Gemini SDK 直连时 Gemini SSE 仍只写换行（见 api.officialGeminiSDK）。
	// new-api 等中转丢弃非 data 行，原先心跳传不到中转后面的客户端，首个可转发数据来得慢时客户端那一段连接长时间零字节；关闭时与原先完全一致
	StreamDataHeartbeat bool `json:"stream_data_heartbeat"`
	// OmniIgnoreSystemPrompt 为视频模型忽略系统提示（OMNI_IGNORE_SYSTEM_PROMPT，默认开启，保存后立即生效）：发给能输出视频的 Omni 模型的请求
	// 去掉系统提示（各协议的 system、systemInstruction、instructions、system_instruction 与 system 角色消息），不发给上游，并在该请求的管理日志记一行。
	// 聊天客户端（如 Chatbox）每次都自动加 “You are a helpful assistant.” 一类的系统提示，Omni 带上它时只回一段文字、说自己无法生成视频；
	// 关闭时与原先完全一致，其他模型不受影响
	OmniIgnoreSystemPrompt bool `json:"omni_ignore_system_prompt"`
	// OmniImageBinding 为视频模型带图校验值（OMNI_IMAGE_BINDING，默认开启，保存后立即生效）：发给 Interaction 模型（gemini-omni）、
	// 请求体里有内联图片的请求，把这些图片按 GenerateContent 的写法（base64 原数据，按它在 step 里的位置）计入 WAA binding；
	// 关闭时 binding 只含文本（与原先逐字节相同）。纯文字请求、Drive 文件引用与其他模型不受影响（见 aistudio/interaction_binding.go）
	OmniImageBinding bool `json:"omni_image_binding"`
	// UltraExclusive 为真（默认）时 Ultra 号池的账户只服务 /ultra 前缀的请求，普通路径只用其余账户；为假时普通路径也可以用 Ultra 号池的账户
	UltraExclusive bool `json:"ultra_exclusive"`
	// UltraIncludePro 为真时权益为 Pro 的账户并入 Ultra 号池（付费号池）与 Ultra Worker 分区，按全部 ULTRA_* 设置调度；
	// 账户权益本身不变（权益请求头、输入上限、模型资格、更高权益重试仍按 Pro）。默认 false，保存后立即生效。
	// ProPool 为真时不生效（只保存原值，关闭 PRO_POOL 后按它划分）
	UltraIncludePro bool `json:"ultra_include_pro"`
	// ProPool 为 Pro 独立号池（PRO_POOL，默认开启，保存后立即生效、不重启浏览器）：为真时权益为 Pro 的账户单独组成 Pro 号池与 Pro Worker 分区，
	// 只服务 /pro 前缀的请求，不再服务普通路径与 /ultra；/pro 只用 Pro 账户，不借用 Ultra 或其他账户（没有就绪的 Pro 账户为 503，
	// 候选全部冷却、主用模型额度不足或繁忙为 429）。Pro 不能用的模型靠 ULTRA_ONLY_MODELS 挡住（默认 gemini-4-carbon）。
	// 为真时 UltraIncludePro 不生效。为假时与没有这项设置之前相同，/pro 前缀返回 404
	ProPool bool `json:"pro_pool"`
	// UltraOnlyModels 为只有 Ultra 权益的账户能用的模型（ULTRA_ONLY_MODELS，逗号分隔，默认 gemini-4-carbon），PaidOnlyModels 为只有付费权益
	// （Pro 与 Ultra，不含 Plus）的账户能用的模型（PAID_ONLY_MODELS，默认 gemini-3.1-pro-preview）。只收窄、不放宽：账户还要目录按权益允许；
	// 按账户真实权益判断（ULTRA_INCLUDE_PRO 并入的 Pro 仍是 Pro），权益尚未读取的账户按 Free 处理；名称与目录模型的 ID 或别名比较，不区分大小写，
	// 带后缀的名称（-high、-nothinking 等）要写成基础模型 ID，不能写 long-、full- 开头的名称。
	// 写空值表示没有规则；进程环境变量的空值不生效（与其他配置项相同），清空只能在 .env 里写空值或在管理页清空。保存后立即生效
	UltraOnlyModels []string `json:"ultra_only_models"`
	PaidOnlyModels  []string `json:"paid_only_models"`
	// TrialPlanMode 为试用档（订阅不含此模型）的处理方式（TRIAL_PLAN_MODE，见 trial_plan.go）：learn（默认，按被拒记录挡）或 off
	// （不按记录挡，这句 403 照旧走阶梯冷却；记录照记）；.env 里写 auto 时按 learn 处理并记入无效项。保存后立即生效
	TrialPlanMode string `json:"trial_plan_mode"`
	// TrialPlanRecheckDays 为试用档长记录多少天后放行一次复查（TRIAL_PLAN_RECHECK_DAYS，默认 7，0 到 90，0 表示不复查），保存后立即生效
	TrialPlanRecheckDays int `json:"trial_plan_recheck_days"`
	// UltraWarmWorkerLimit 与 UltraMaxActiveWorkers 为 Ultra 分区（Ultra 号池的账户）的常驻与峰值 Worker 数，
	// 与普通分区分开计算（WarmWorkerLimit、MaxActiveWorkers 只约束普通分区），浏览器总数最多为两个分区峰值之和；
	// 常驻数可以为 0（只按需启动）
	UltraWarmWorkerLimit  int `json:"ultra_warm_worker_limit"`
	UltraMaxActiveWorkers int `json:"ultra_max_active_workers"`
	// ProWarmWorkerLimit 与 ProMaxActiveWorkers 为 Pro 分区（PRO_POOL=true 时 Pro 号池的账户）的常驻与峰值 Worker 数，
	// 与普通分区、Ultra 分区分开计算，浏览器总数最多为三个分区峰值之和（PRO_POOL=false 时 Pro 分区为空）；常驻数可以为 0（只按需启动）
	ProWarmWorkerLimit  int `json:"pro_warm_worker_limit"`
	ProMaxActiveWorkers int `json:"pro_max_active_workers"`
	// ExtraPool 为补充池（额外浏览器号池，EXTRA_POOL，默认关闭，保存后立即生效）：有模型在冷却、还有别的模型能用的账户另开 Worker，
	// 补给默认地址、/pro 与 /ultra；账户所属的号池不变。关闭时与没有这项设置时完全相同
	ExtraPool bool `json:"extra_pool"`
	// ExtraPoolMode 为补充池的使用方式（EXTRA_POOL_MODE）：share（默认，与主号池一起分担）或 overflow（只在主号池不够时补充）；
	// 读取时不区分大小写，写回小写
	ExtraPoolMode string `json:"extra_pool_mode"`
	// ExtraPoolDefaultPaid 为默认地址能否借补充池里的 Pro（ExtraPoolIncludeUltra 时还有 Ultra）账户服务本路由列表之外的模型
	// （EXTRA_POOL_DEFAULT_PAID，默认开启）；/pro、/ultra 不受影响，始终只补充自己的模型。权益规则照常按账户真实权益
	ExtraPoolDefaultPaid bool `json:"extra_pool_default_paid"`
	// ExtraPoolIncludeUltra 为权益为 Ultra 的账户能否进入补充池（EXTRA_POOL_INCLUDE_ULTRA，默认关闭）
	ExtraPoolIncludeUltra bool `json:"extra_pool_include_ultra"`
	// ExtraWarmWorkerLimit 与 ExtraMaxActiveWorkers 为补充池的常驻与峰值 Worker 数（EXTRA_WARM_WORKER_LIMIT 默认 40、可以为 0；
	// EXTRA_MAX_ACTIVE_WORKERS 默认 50），与三个分区分开计算；开启补充池时浏览器总数最多再加补充池峰值
	ExtraWarmWorkerLimit  int `json:"extra_warm_worker_limit"`
	ExtraMaxActiveWorkers int `json:"extra_max_active_workers"`
	// DowngradeGuard 为降级判定（拒绝被上游降级的回复）的设置，见 DowngradeGuard
	DowngradeGuard DowngradeGuard `json:"downgrade_guard"`
	WAABackend     string         `json:"waa_backend"`
	// Media 为生成媒体的输出与保存设置（MEDIA_*，见 MediaSettings），保存后立即生效
	Media     MediaSettings `json:"media"`
	AutoStart bool          `json:"auto_start"`
	// ProxyPoolFixedAutoReplace 为固定分配下坏 IP 自动换的上限（PROXY_POOL_FIXED_AUTO_REPLACE，默认 10，0 到 5000）：静态固定下 30 分钟内
	// 最多自动换几个坏 IP（端口冷却时把账户挪到其他端口、停用坏端口），动态固定会话下 30 分钟内最多自动换几个坏会话；超过时停止自动换、
	// 之后坏掉的暂停等手动处理。0 为不自动换（坏了就暂停）。只在 PROXY_POOL_FIXED=true 且模式不是 off 时有意义；保存后立即生效。
	// 不放进 ProxyPool：只改这个数不应让 IP 池版本 +1、全量重推
	ProxyPoolFixedAutoReplace int `json:"proxy_pool_fixed_auto_replace"`
	// RequestBodyLog 为真时用量账本同时保存公开 API POST 请求与响应的截断正文（明文保存在本机，默认关闭）
	RequestBodyLog bool   `json:"request_body_log"`
	AdminPassword  string `json:"-"`
	// Cluster 为多服务器设置（CLUSTER_*，见 ClusterSettings）：管理页不编辑，保存设置时沿用 .env 里的原行
	Cluster ClusterSettings `json:"cluster"`
	// Invalid 为加载时取值无效、已改用默认值的配置项（见 invalid.go），只由 Load 填写；启动日志与管理页逐项提示
	Invalid []InvalidValue `json:"-"`
}

// DefaultProxyAPIKey 为没有设置 PROXY_API_KEY 时使用的公开 API 密钥。公开 API 始终要求密钥，
// 留空不再表示免密钥访问
const DefaultProxyAPIKey = "sk-onechat-fun-fun"

// EffectiveProxyAPIKey 返回实际生效的公开 API 密钥：空值使用默认密钥
func EffectiveProxyAPIKey(value string) string {
	if key := strings.TrimSpace(value); key != "" {
		return key
	}
	return DefaultProxyAPIKey
}

// Default 返回可直接启动的默认配置
func Default() Config {
	return Config{
		AuthStates:             defaultAuthStates,
		ListenAddr:             defaultListenAddr,
		ProxyAPIKey:            DefaultProxyAPIKey,
		ProxyPool:              DefaultProxyPool(),
		InitTimeout:            defaultInitTimeout,
		RequestTimeout:         defaultRequestTimeout,
		WarmWorkerLimit:        defaultWarmWorkerLimit,
		MaxActiveWorkers:       defaultMaxActiveWorkers,
		UltraExclusive:         true,
		UltraIncludePro:        false,
		ProPool:                true,
		StreamDataHeartbeat:    true,
		OmniIgnoreSystemPrompt: true,
		OmniImageBinding:       true,
		UltraWarmWorkerLimit:   defaultUltraWarmWorkerLimit,
		UltraMaxActiveWorkers:  defaultUltraMaxActiveWorkers,
		ProWarmWorkerLimit:     defaultProWarmWorkerLimit,
		ProMaxActiveWorkers:    defaultProMaxActiveWorkers,
		ExtraPool:              false,
		ExtraPoolMode:          defaultExtraPoolMode,
		ExtraPoolDefaultPaid:   true,
		ExtraPoolIncludeUltra:  false,
		ExtraWarmWorkerLimit:   defaultExtraWarmWorkerLimit,
		ExtraMaxActiveWorkers:  defaultExtraMaxActiveWorkers,
		WarmStartupConcurrency: defaultWarmConcurrency,
		PerAccountConcurrency:  defaultAccountConcurrency,
		AccountRPMLimit:        defaultAccountRPMLimit,
		StudioKeyDelaySeconds:  defaultStudioKeyDelaySeconds,
		RoutingStrategy:        "round-robin",
		UpstreamChannels:       append([]string(nil), upstreamChannels...),
		PrimaryQueueWait:       defaultPrimaryQueueWait,
		UltraPrimaryModels:     slices.Clone(defaultUltraPrimaryModels),
		UltraPrimaryQueueWait:  defaultPrimaryQueueWait,
		OtherQueueWait:         defaultOtherQueueWait,
		OverloadRetry:          defaultOverloadRetry,
		OverloadPause:          defaultOverloadPause,
		QuotaProbeLimit:        defaultQuotaProbeLimit,
		UltraOnlyModels:        slices.Clone(defaultUltraOnlyModels),
		PaidOnlyModels:         slices.Clone(defaultPaidOnlyModels),
		TrialPlanMode:          TrialPlanModeLearn,
		TrialPlanRecheckDays:   DefaultTrialPlanRecheckDays,
		ModelFallbacks:         DefaultModelFallbacks,
		ModelFallbackScope:     ModelFallbackScopeUltra,
		WAABackend:             WAABackendCamoufox,
		RepeatPromptNonce:      true,
		MinOutputTokens:        defaultMinOutputTokens,
		LongOutputEnabled:      true,
		LongOutputMaxTokens:    defaultLongOutputMaxTokens,
		DowngradeGuard:         DefaultDowngradeGuard(),
		Media:                  DefaultMediaSettings(),
		AutoStart:              true,
		// 坏 IP 自动换的上限（config.Config{} 字面量为 0，即不自动换）
		ProxyPoolFixedAutoReplace: DefaultProxyPoolFixedAutoReplace,
		// 抗截断（docs/anti-truncation.md 3.2.3）：总开关开启、每请求最多救援 5 轮、救不回时交出已写内容、内容拦截后最多再换 3 种写法、
		// 阶梯第 4 级不换号（AntiTruncationBlockSwitch 零值）、结尾核对代码块与自定义标签、full- 用工具包裹
		AntiTruncationEnabled:          true,
		AntiTruncationMaxRounds:        defaultAntiTruncationMaxRounds,
		AntiTruncationNonstreamFailure: AntiTruncationFailurePartial,
		AntiTruncationBlockRetries:     defaultAntiTruncationBlockRetries,
		AntiTruncationTailCheck:        AntiTruncationTailCheckDefault,
		FullOutputWrap:                 true,
		// 自动打开内置工具（docs/auto-tools.md 2.1）：提前开 + 失败兜底
		AutoBuiltinTools: AutoBuiltinToolsEarly,
	}
}

// Load 从指定 env 文件和进程环境加载配置。取值无效的项改用默认值并记入 Config.Invalid（见 invalid.go），
// 决定网络出口、WAA 发送路径、上游通道、Worker 打开的官网页面与是否自动启动生成服务的键（PROXY、PROXY_POOL_*、WAA_BACKEND、
// UPSTREAM_CHANNELS、TEMPORARY_CHAT、AUTO_START）无效时返回错误
func Load(path string) (Config, error) {
	values, err := readEnvFile(path)
	if err != nil {
		return Config{}, err
	}
	// 进程环境变量优先于 .env；空值视为未设置，避免 docker compose 的 ${VAR} 在宿主机没有设置时把 .env 里的值清空
	environment := make(map[string]bool)
	for _, key := range envKeys() {
		if value, ok := os.LookupEnv(key); ok && strings.TrimSpace(value) != "" {
			values[key] = value
			environment[key] = true
		}
	}

	cfg := Default()
	loader := &envLoader{values: values, environment: environment}
	text := func(key string, target *string) {
		_ = loader.field(key, false, func(value string) error {
			*target = strings.TrimSpace(value)
			return nil
		})
	}
	parseBool := func(key string, target *bool) func(string) error {
		return func(value string) error {
			parsed, err := strconv.ParseBool(strings.TrimSpace(value))
			if err != nil {
				return fmt.Errorf("%s 必须是 true 或 false", key)
			}
			*target = parsed
			return nil
		}
	}
	boolean := func(key string, skipEmpty bool, target *bool) {
		_ = loader.field(key, skipEmpty, parseBool(key, target))
	}
	integer := func(key string, skipEmpty bool, parse func(string, string) (int, error), target *int) {
		_ = loader.field(key, skipEmpty, func(value string) error {
			parsed, err := parse(key, value)
			if err != nil {
				return err
			}
			*target = parsed
			return nil
		})
	}
	duration := func(key string, skipEmpty bool, parse func(string, string) (time.Duration, error), target *time.Duration) {
		_ = loader.field(key, skipEmpty, func(value string) error {
			parsed, err := parse(key, value)
			if err != nil {
				return err
			}
			*target = parsed
			return nil
		})
	}
	models := func(key string, target *[]string) {
		_ = loader.field(key, false, func(value string) error {
			*target = ParseModelList(value)
			return nil
		})
	}

	text("AISTUDIO_AUTH_STATES", &cfg.AuthStates)
	text("LISTEN_ADDR", &cfg.ListenAddr)
	_ = loader.field("PROXY_API_KEY", false, func(value string) error {
		cfg.ProxyAPIKey = EffectiveProxyAPIKey(value)
		return nil
	})
	_ = loader.field("PROXY", false, func(value string) error {
		// 手写的 host:port:用户名:密码 等写法在这里改写成规范 URL，保存侧与生效侧都从这里来；无法规范化的值由校验报错（启动即报错）
		cfg.Proxy = CanonicalProxy(value)
		return nil
	})
	if err := loadProxyPool(values, &cfg.ProxyPool); err != nil {
		return Config{}, err
	}
	// 坏 IP 自动换的上限写错时启动即报错（与 PROXY_POOL_FIXED 相同）：按默认 10 启动会让本想设 0 的部署悄悄开始换 IP；空值按默认
	if err := loader.field("PROXY_POOL_FIXED_AUTO_REPLACE", true, func(value string) error {
		parsed, err := parseProxyPoolFixedAutoReplace(value)
		if err != nil {
			return err
		}
		cfg.ProxyPoolFixedAutoReplace = parsed
		return nil
	}); err != nil {
		return Config{}, err
	}
	duration("INIT_TIMEOUT", false, parsePositiveDuration, &cfg.InitTimeout)
	duration("REQUEST_TIMEOUT", false, parsePositiveDuration, &cfg.RequestTimeout)
	duration("FIRST_EVENT_TIMEOUT", true, parseFirstEventTimeoutSetting, &cfg.FirstEventTimeout)
	integer("WARM_WORKER_LIMIT", false, parsePositiveInt, &cfg.WarmWorkerLimit)
	integer("MAX_ACTIVE_WORKERS", false, parsePositiveInt, &cfg.MaxActiveWorkers)
	boolean("ULTRA_EXCLUSIVE", true, &cfg.UltraExclusive)
	boolean("ULTRA_INCLUDE_PRO", true, &cfg.UltraIncludePro)
	// PRO_POOL：空值与写法无效时保持默认开启（无效值记入无效项、不阻止启动，与 ULTRA_EXCLUSIVE 相同）
	boolean("PRO_POOL", true, &cfg.ProPool)
	// 权益规则：键存在时按写的值（空值表示没有规则），键不存在时保持默认列表；进程环境变量的空值在上面已被忽略。
	// 写法无效（long-、full- 开头等，见 validateTierRuleModels）时由联动校验改回默认列表并记入无效项
	models("ULTRA_ONLY_MODELS", &cfg.UltraOnlyModels)
	models("PAID_ONLY_MODELS", &cfg.PaidOnlyModels)
	// 试用档：空值沿用默认（learn、7）；auto 按 learn 处理并记入无效项，其他写法无效时按默认值并记入无效项（天数范围由联动校验检查）
	_ = loader.field("TRIAL_PLAN_MODE", true, func(value string) error {
		return parseTrialPlanMode(value, &cfg.TrialPlanMode)
	})
	integer("TRIAL_PLAN_RECHECK_DAYS", true, parseNonNegativeInt, &cfg.TrialPlanRecheckDays)
	integer("ULTRA_WARM_WORKER_LIMIT", true, parseNonNegativeInt, &cfg.UltraWarmWorkerLimit)
	integer("ULTRA_MAX_ACTIVE_WORKERS", true, parsePositiveInt, &cfg.UltraMaxActiveWorkers)
	integer("PRO_WARM_WORKER_LIMIT", true, parseNonNegativeInt, &cfg.ProWarmWorkerLimit)
	integer("PRO_MAX_ACTIVE_WORKERS", true, parsePositiveInt, &cfg.ProMaxActiveWorkers)
	// 补充池：空值保持默认；开关写法无效时记入无效项、按默认值（不阻止启动）。使用方式不区分大小写，不认识的值由联动校验改回 share
	boolean("EXTRA_POOL", true, &cfg.ExtraPool)
	_ = loader.field("EXTRA_POOL_MODE", true, func(value string) error {
		cfg.ExtraPoolMode = NormalizeExtraPoolMode(value)
		return nil
	})
	boolean("EXTRA_POOL_DEFAULT_PAID", true, &cfg.ExtraPoolDefaultPaid)
	boolean("EXTRA_POOL_INCLUDE_ULTRA", true, &cfg.ExtraPoolIncludeUltra)
	integer("EXTRA_WARM_WORKER_LIMIT", true, parseNonNegativeInt, &cfg.ExtraWarmWorkerLimit)
	integer("EXTRA_MAX_ACTIVE_WORKERS", true, parsePositiveInt, &cfg.ExtraMaxActiveWorkers)
	integer("WARM_STARTUP_CONCURRENCY", false, parsePositiveInt, &cfg.WarmStartupConcurrency)
	integer("PER_ACCOUNT_CONCURRENCY", false, parsePositiveInt, &cfg.PerAccountConcurrency)
	// 空值沿用默认值，关闭必须写 0
	integer("ACCOUNT_RPM_LIMIT", true, parseNonNegativeInt, &cfg.AccountRPMLimit)
	integer("STUDIO_KEY_DELAY", true, parseNonNegativeInt, &cfg.StudioKeyDelaySeconds)
	text("ROUTING_STRATEGY", &cfg.RoutingStrategy)
	_ = loader.field("UPSTREAM_CHANNELS", false, func(value string) error {
		cfg.UpstreamChannels = ParseUpstreamChannels(value)
		return nil
	})
	models("STREAM_PLAYGROUND_MODELS", &cfg.StreamPlaygroundModels)
	models("PRIMARY_MODELS", &cfg.PrimaryModels)
	// 排队上限没有写（或写法无效）时按默认值，但不超过请求超时
	cfg.PrimaryQueueWait = defaultPrimaryQueueWaitFor(cfg.RequestTimeout)
	duration("PRIMARY_QUEUE_WAIT", true, parseOptionalDuration, &cfg.PrimaryQueueWait)
	// Ultra 主用模型：键存在时按写的值（空值表示关闭），键不存在时保持默认列表。进程环境变量的空值在上面已被忽略，
	// 只能经 .env 的空值或管理页清空来关闭
	models("ULTRA_PRIMARY_MODELS", &cfg.UltraPrimaryModels)
	cfg.UltraPrimaryQueueWait = defaultPrimaryQueueWaitFor(cfg.RequestTimeout)
	duration("ULTRA_PRIMARY_QUEUE_WAIT", true, parseOptionalDuration, &cfg.UltraPrimaryQueueWait)
	// 其他模型的排队上限：没有写（或写法无效）时按默认 30s，但不超过请求超时；0 为关闭
	cfg.OtherQueueWait = defaultOtherQueueWaitFor(cfg.RequestTimeout)
	duration("OTHER_QUEUE_WAIT", true, parseOptionalDuration, &cfg.OtherQueueWait)
	// 模型过载快速失败：空值沿用默认（1、15s），0 表示关闭对应的一项；写法无效或超出范围时按默认值并记入无效项（范围由联动校验检查）
	integer("OVERLOAD_RETRY", true, parseNonNegativeInt, &cfg.OverloadRetry)
	duration("OVERLOAD_PAUSE", true, parseOptionalDuration, &cfg.OverloadPause)
	// 额度试探：空值沿用默认 1，0 表示关闭；写法无效或超出 0 到 4 时按默认值并记入无效项（范围由联动校验检查）
	integer("QUOTA_PROBE_LIMIT", true, parseNonNegativeInt, &cfg.QuotaProbeLimit)
	// 额度用完改用其他模型：MODEL_FALLBACKS 键存在时按写的值（空值表示没有规则），写法无效时按默认值并记入无效项；
	// MODEL_FALLBACK_SCOPE 空值沿用默认 ultra
	_ = loader.field("MODEL_FALLBACKS", false, func(value string) error {
		normalized, err := NormalizeModelFallbacks(value)
		if err != nil {
			return err
		}
		cfg.ModelFallbacks = normalized
		return nil
	})
	_ = loader.field("MODEL_FALLBACK_SCOPE", true, func(value string) error {
		scope := NormalizeModelFallbackScope(value)
		if err := validateModelFallbackScope(scope); err != nil {
			return err
		}
		cfg.ModelFallbackScope = scope
		return nil
	})
	boolean("STREAM_DATA_HEARTBEAT", true, &cfg.StreamDataHeartbeat)
	boolean("OMNI_IGNORE_SYSTEM_PROMPT", true, &cfg.OmniIgnoreSystemPrompt)
	boolean("OMNI_IMAGE_BINDING", true, &cfg.OmniImageBinding)
	// TEMPORARY_CHAT 决定 Worker 打开的官网页面（预热页带不带 &temporary=true、预热提示词会不会自动保存进账号历史）：
	// 写错时启动即报错，不悄悄按 false 打开普通对话页
	if err := loader.field("TEMPORARY_CHAT", false, parseBool("TEMPORARY_CHAT", &cfg.TemporaryChat)); err != nil {
		return Config{}, err
	}
	boolean("IGNORE_CLIENT_SEED", true, &cfg.IgnoreClientSeed)
	boolean("REPEAT_PROMPT_NONCE", true, &cfg.RepeatPromptNonce)
	boolean("ABNORMAL_FINISH_ERROR", true, &cfg.AbnormalFinishError)
	_ = loader.field("MIN_OUTPUT_TOKENS", true, func(value string) error {
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || parsed < 0 {
			return fmt.Errorf("MIN_OUTPUT_TOKENS 必须是 0 或正整数")
		}
		cfg.MinOutputTokens = parsed
		return nil
	})
	boolean("LONG_OUTPUT_ENABLED", true, &cfg.LongOutputEnabled)
	_ = loader.field("LONG_OUTPUT_MAX_TOKENS", true, func(value string) error {
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || parsed < 0 || parsed > maxLongOutputMaxTokens {
			return fmt.Errorf("LONG_OUTPUT_MAX_TOKENS 必须是 0 到 %d 的整数", maxLongOutputMaxTokens)
		}
		cfg.LongOutputMaxTokens = parsed
		return nil
	})
	// 抗截断：空值沿用默认（开启、5 轮、partial、换写法 3 种、拦截不换号、结尾核对 fence,tag、包裹）；写法无效时按默认值启动并记入无效项
	// （管理页顶部列出），轮数超出 0 到 8、换写法超出 0 到 3 由联动校验改回默认值并记入无效项
	boolean("ANTI_TRUNCATION_ENABLED", true, &cfg.AntiTruncationEnabled)
	integer("ANTI_TRUNCATION_MAX_ROUNDS", true, parseNonNegativeInt, &cfg.AntiTruncationMaxRounds)
	_ = loader.field("ANTI_TRUNCATION_NONSTREAM_FAILURE", true, func(value string) error {
		mode := NormalizeAntiTruncationFailure(value)
		if err := validateAntiTruncationFailure(mode); err != nil {
			return err
		}
		cfg.AntiTruncationNonstreamFailure = mode
		return nil
	})
	integer("ANTI_TRUNCATION_BLOCK_RETRIES", true, parseAntiTruncationBlockRetries, &cfg.AntiTruncationBlockRetries)
	boolean("ANTI_TRUNCATION_BLOCK_SWITCH", true, &cfg.AntiTruncationBlockSwitch)
	_ = loader.field("ANTI_TRUNCATION_TAIL_CHECK", true, func(value string) error {
		mode := NormalizeAntiTruncationTailCheck(value)
		if err := validateAntiTruncationTailCheck(mode); err != nil {
			return err
		}
		cfg.AntiTruncationTailCheck = mode
		return nil
	})
	boolean("FULL_OUTPUT_WRAP", true, &cfg.FullOutputWrap)
	// 自动打开内置工具：不分大小写、去首尾空白，空值沿用默认 early；false、0、no、none、disable、disabled 按 off，true、1、yes、on、enable、enabled
	// 按 early；其他写法无效时按默认值启动并记入无效项（管理页顶部列出）
	_ = loader.field("AUTO_BUILTIN_TOOLS", true, func(value string) error {
		mode := NormalizeAutoBuiltinTools(value)
		if err := validateAutoBuiltinTools(mode); err != nil {
			return err
		}
		cfg.AutoBuiltinTools = mode
		return nil
	})
	loadDowngradeGuard(loader, &cfg.DowngradeGuard)
	_ = loader.field("WAA_BACKEND", false, func(value string) error {
		cfg.WAABackend = strings.ToLower(strings.TrimSpace(value))
		return nil
	})
	loadMediaSettings(loader, &cfg.Media)
	// AUTO_START 决定管理进程起来后是否自动启动生成服务、为账号预热 Worker 连官网：写错（如 off、no）时启动即报错，
	// 不悄悄按默认 true 自动启动（与 TEMPORARY_CHAT 同理）
	if err := loader.field("AUTO_START", true, parseBool("AUTO_START", &cfg.AutoStart)); err != nil {
		return Config{}, err
	}
	boolean("REQUEST_BODY_LOG", true, &cfg.RequestBodyLog)
	text("ADMIN_PASSWORD", &cfg.AdminPassword)
	loadClusterSettings(loader, &cfg.Cluster)
	// 联动校验：不成立时把涉及的键改回默认值（代理、WAA_BACKEND、UPSTREAM_CHANNELS 的校验不成立时报错）
	if err := loader.settle(&cfg); err != nil {
		return Config{}, err
	}
	cfg.Invalid = loader.invalid
	return cfg, nil
}

// Save 将配置原子写入指定 env 文件
func (c Config) Save(path string) error {
	return c.save(path, nil, nil)
}

// SaveKeeping 与 Save 相同，只是 keep 里的键在现有文件里有这一行时沿用文件里的原值，不写 c 的值（文件里没有时照常写 c 的值）。
// 管理页不编辑的键（REQUEST_BODY_LOG 等）在 .env 里取值无效、按默认值生效时，保存其他设置不把默认值写回、抹掉原值：
// 下次加载照旧记为无效项，要在 .env 里改正
func (c Config) SaveKeeping(path string, keep []string) error {
	return c.SaveKeepingUnset(path, keep, nil)
}

// SaveKeepingUnset 与 SaveKeeping 相同，另外 unset 里的键在现有文件里没有这一行（或值为空）时不写这一行：仍按默认值生效、保持“没有设置”，
// 供默认值改变了行为的升级提示判断用户是否自己选过（见 KeyConfigured，如 PRO_POOL 默认开启）；文件里有这一行时照常写 c 的值
func (c Config) SaveKeepingUnset(path string, keep []string, unset []string) error {
	if len(keep) == 0 && len(unset) == 0 {
		return c.save(path, nil, nil)
	}
	existing, err := readEnvFile(path)
	if err != nil {
		return err
	}
	kept := make(map[string]string, len(keep))
	for _, key := range keep {
		if value, ok := existing[key]; ok {
			kept[key] = value
		}
	}
	omitted := make(map[string]struct{}, len(unset))
	for _, key := range unset {
		if strings.TrimSpace(existing[key]) == "" {
			omitted[key] = struct{}{}
		}
	}
	return c.save(path, kept, omitted)
}

// save 校验后按 envKeys 的顺序整体重写 env 文件；kept 里的键写它的值，omitted 里的键不写。
// 多服务器的键（ClusterConfigKeys）为空值时不写这一行，除非沿用文件里的原行（kept）：集群模式关闭（没有设置）时 .env 与加入多服务器之前
// 逐字节相同。试用档的两项（trialPlanConfigKeys）取默认值时同样不写
func (c Config) save(path string, kept map[string]string, omitted map[string]struct{}) error {
	if err := c.Validate(); err != nil {
		return err
	}
	values := c.saveValues(kept)
	return atomicWrite(path, renderEnv(envKeys(), values, quietOmitted(values, kept, omitted)), 0o600)
}

// quietOmitted 在 omitted 之外加上保存时不写的行：多服务器的键（ClusterConfigKeys）为空值、试用档的两项（trialPlanConfigKeys）取默认值，
// kept 里沿用文件原行的除外。save 与 RenderEnv 共用，节点的 .env 与页面保存不写同样的行
func quietOmitted(values map[string]string, kept map[string]string, omitted map[string]struct{}) map[string]struct{} {
	for _, key := range ClusterConfigKeys {
		if _, isKept := kept[key]; !isKept && values[key] == "" {
			if omitted == nil {
				omitted = make(map[string]struct{})
			}
			omitted[key] = struct{}{}
		}
	}
	for key, value := range trialPlanDefaults() {
		if _, isKept := kept[key]; !isKept && values[key] == value {
			if omitted == nil {
				omitted = make(map[string]struct{})
			}
			omitted[key] = struct{}{}
		}
	}
	return omitted
}

// saveValues 返回保存时每个配置键要写的值（kept 里的键为它的值）
func (c Config) saveValues(kept map[string]string) map[string]string {
	values := map[string]string{
		"AISTUDIO_AUTH_STATES":     c.AuthStates,
		"LISTEN_ADDR":              c.ListenAddr,
		"PROXY_API_KEY":            c.ProxyAPIKey,
		"PROXY":                    c.Proxy,
		"INIT_TIMEOUT":             c.InitTimeout.String(),
		"REQUEST_TIMEOUT":          c.RequestTimeout.String(),
		"FIRST_EVENT_TIMEOUT":      c.FirstEventTimeout.String(),
		"STREAM_DATA_HEARTBEAT":    strconv.FormatBool(c.StreamDataHeartbeat),
		"WARM_WORKER_LIMIT":        strconv.Itoa(c.WarmWorkerLimit),
		"MAX_ACTIVE_WORKERS":       strconv.Itoa(c.MaxActiveWorkers),
		"ULTRA_EXCLUSIVE":          strconv.FormatBool(c.UltraExclusive),
		"ULTRA_INCLUDE_PRO":        strconv.FormatBool(c.UltraIncludePro),
		"PRO_POOL":                 strconv.FormatBool(c.ProPool),
		"ULTRA_ONLY_MODELS":        strings.Join(c.UltraOnlyModels, ","),
		"PAID_ONLY_MODELS":         strings.Join(c.PaidOnlyModels, ","),
		"TRIAL_PLAN_MODE":          NormalizeTrialPlanMode(c.TrialPlanMode),
		"TRIAL_PLAN_RECHECK_DAYS":  strconv.Itoa(c.TrialPlanRecheckDays),
		"ULTRA_WARM_WORKER_LIMIT":  strconv.Itoa(c.UltraWarmWorkerLimit),
		"ULTRA_MAX_ACTIVE_WORKERS": strconv.Itoa(c.UltraMaxActiveWorkers),
		"PRO_WARM_WORKER_LIMIT":    strconv.Itoa(c.ProWarmWorkerLimit),
		"PRO_MAX_ACTIVE_WORKERS":   strconv.Itoa(c.ProMaxActiveWorkers),
		"EXTRA_POOL":               strconv.FormatBool(c.ExtraPool),
		"EXTRA_POOL_MODE":          NormalizeExtraPoolMode(c.ExtraPoolMode),
		"EXTRA_POOL_DEFAULT_PAID":  strconv.FormatBool(c.ExtraPoolDefaultPaid),
		"EXTRA_POOL_INCLUDE_ULTRA": strconv.FormatBool(c.ExtraPoolIncludeUltra),
		"EXTRA_WARM_WORKER_LIMIT":  strconv.Itoa(c.ExtraWarmWorkerLimit),
		"EXTRA_MAX_ACTIVE_WORKERS": strconv.Itoa(c.ExtraMaxActiveWorkers),
		"WARM_STARTUP_CONCURRENCY": strconv.Itoa(c.WarmStartupConcurrency),
		"PER_ACCOUNT_CONCURRENCY":  strconv.Itoa(c.PerAccountConcurrency),
		"ACCOUNT_RPM_LIMIT":        strconv.Itoa(c.AccountRPMLimit),
		"STUDIO_KEY_DELAY":         strconv.Itoa(c.StudioKeyDelaySeconds),
		"ROUTING_STRATEGY":         c.RoutingStrategy,
		"UPSTREAM_CHANNELS":        strings.Join(c.UpstreamChannels, ","),
		"STREAM_PLAYGROUND_MODELS": strings.Join(c.StreamPlaygroundModels, ","),
		"PRIMARY_MODELS":           strings.Join(c.PrimaryModels, ","),
		"PRIMARY_QUEUE_WAIT":       c.PrimaryQueueWait.String(),
		"ULTRA_PRIMARY_MODELS":     strings.Join(c.UltraPrimaryModels, ","),
		"ULTRA_PRIMARY_QUEUE_WAIT": c.UltraPrimaryQueueWait.String(),
		"OTHER_QUEUE_WAIT":         c.OtherQueueWait.String(),
		"OVERLOAD_RETRY":           strconv.Itoa(c.OverloadRetry),
		"OVERLOAD_PAUSE":           c.OverloadPause.String(),
		"QUOTA_PROBE_LIMIT":        strconv.Itoa(c.QuotaProbeLimit),
		"MODEL_FALLBACKS":          c.ModelFallbacks,
		"MODEL_FALLBACK_SCOPE":     c.ModelFallbackScope,
		"TEMPORARY_CHAT":           strconv.FormatBool(c.TemporaryChat),
		"IGNORE_CLIENT_SEED":       strconv.FormatBool(c.IgnoreClientSeed),
		"REPEAT_PROMPT_NONCE":      strconv.FormatBool(c.RepeatPromptNonce),
		"ABNORMAL_FINISH_ERROR":    strconv.FormatBool(c.AbnormalFinishError),
		"MIN_OUTPUT_TOKENS":        strconv.Itoa(c.MinOutputTokens),
		"LONG_OUTPUT_ENABLED":      strconv.FormatBool(c.LongOutputEnabled),
		"LONG_OUTPUT_MAX_TOKENS":   strconv.Itoa(c.LongOutputMaxTokens),
		"WAA_BACKEND":              c.WAABackend,
		"AUTO_START":               strconv.FormatBool(c.AutoStart),
		"REQUEST_BODY_LOG":         strconv.FormatBool(c.RequestBodyLog),
		"ADMIN_PASSWORD":           c.AdminPassword,
	}
	for key, value := range c.DowngradeGuard.envValues() {
		values[key] = value
	}
	for key, value := range c.ProxyPool.envValues() {
		values[key] = value
	}
	for key, value := range c.Media.envValues() {
		values[key] = value
	}
	for key, value := range c.Cluster.envValues() {
		values[key] = value
	}
	values["PROXY_POOL_FIXED_AUTO_REPLACE"] = strconv.Itoa(c.ProxyPoolFixedAutoReplace)
	values["OMNI_IGNORE_SYSTEM_PROMPT"] = strconv.FormatBool(c.OmniIgnoreSystemPrompt)
	values["OMNI_IMAGE_BINDING"] = strconv.FormatBool(c.OmniImageBinding)
	// 抗截断（写出方式与结尾核对类别按规范写法，小写；空值写默认）
	values["ANTI_TRUNCATION_ENABLED"] = strconv.FormatBool(c.AntiTruncationEnabled)
	values["ANTI_TRUNCATION_MAX_ROUNDS"] = strconv.Itoa(c.AntiTruncationMaxRounds)
	values["ANTI_TRUNCATION_NONSTREAM_FAILURE"] = AntiTruncationFailureOrDefault(c.AntiTruncationNonstreamFailure)
	values["ANTI_TRUNCATION_BLOCK_RETRIES"] = strconv.Itoa(c.AntiTruncationBlockRetries)
	values["ANTI_TRUNCATION_BLOCK_SWITCH"] = strconv.FormatBool(c.AntiTruncationBlockSwitch)
	values["ANTI_TRUNCATION_TAIL_CHECK"] = AntiTruncationTailCheckOrDefault(c.AntiTruncationTailCheck)
	values["FULL_OUTPUT_WRAP"] = strconv.FormatBool(c.FullOutputWrap)
	// 自动打开内置工具（按规范写法，小写；空值写默认 early）
	values["AUTO_BUILTIN_TOOLS"] = AutoBuiltinToolsOrDefault(c.AutoBuiltinTools)
	for key, value := range kept {
		values[key] = value
	}
	return values
}

// renderEnv 按 keys 的顺序生成 env 文件的内容：每个键一行 KEY=值（值按 formatEnvValue 写），omitted 里的键不写
func renderEnv(keys []string, values map[string]string, omitted map[string]struct{}) []byte {
	var output strings.Builder
	for _, key := range keys {
		if _, skip := omitted[key]; skip {
			continue
		}
		output.WriteString(key)
		output.WriteByte('=')
		output.WriteString(formatEnvValue(values[key]))
		output.WriteByte('\n')
	}
	return []byte(output.String())
}

// RenderEnv 按 envKeys 的顺序生成整份 .env（与 Save 相同的取值与写法：多服务器的键为空、试用档的两项取默认值时不写，见 quietOmitted），
// 但任何值含 \r、\n 或 \x00 时报错而不是去掉（错误只写键名）。主控装机写节点的 .env 用它（经分发器的 write-env 从 stdin 写入）：
// 页面保存照旧去掉换行（formatEnvValue），节点的 .env 不能悄悄改掉取值
func (c Config) RenderEnv() ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	values := c.saveValues(nil)
	omitted := quietOmitted(values, nil, nil)
	keys := envKeys()
	for _, key := range keys {
		if _, skip := omitted[key]; skip {
			continue
		}
		if strings.ContainsAny(values[key], "\r\n\x00") {
			return nil, fmt.Errorf("配置项 %s 的值含换行或控制字符，不能写进节点的 .env", key)
		}
	}
	return renderEnv(keys, values, omitted), nil
}

// Validate 校验配置值是否能用于服务启动（逐项校验见 configChecks）
func (c Config) Validate() error {
	for _, item := range configChecks {
		if err := item.check(c); err != nil {
			return err
		}
	}
	return nil
}

// defaultPrimaryQueueWaitFor 返回没有配置 PRIMARY_QUEUE_WAIT 时的排队上限：默认 10s，但不超过请求超时。
// 排队上限不能超过 REQUEST_TIMEOUT，旧配置的请求超时短于 10s 时若固定取 10s，升级后 .env 与保存的 JSON 都无法载入，整个服务起不来
func defaultPrimaryQueueWaitFor(requestTimeout time.Duration) time.Duration {
	if requestTimeout > 0 && requestTimeout < defaultPrimaryQueueWait {
		return requestTimeout
	}
	return defaultPrimaryQueueWait
}

// defaultOtherQueueWaitFor 返回没有配置 OTHER_QUEUE_WAIT 时的其他模型排队上限：默认 30s，但不超过请求超时（理由同 defaultPrimaryQueueWaitFor）
func defaultOtherQueueWaitFor(requestTimeout time.Duration) time.Duration {
	if requestTimeout > 0 && requestTimeout < defaultOtherQueueWait {
		return requestTimeout
	}
	return defaultOtherQueueWait
}

// validateOverloadRetry 校验模型过载后最多再换的账号数（OVERLOAD_RETRY）：0 到 maxOverloadRetry 的整数
func validateOverloadRetry(retry int) error {
	if retry < 0 || retry > maxOverloadRetry {
		return fmt.Errorf("OVERLOAD_RETRY 必须是 0 到 %d 的整数（0 表示不收紧，照旧换号）", maxOverloadRetry)
	}
	return nil
}

// validateOverloadPause 校验模型过载刹车的起始暂停（OVERLOAD_PAUSE）：0（不刹车）或 minOverloadPause 到 maxOverloadPause 的时长。
// 下限挡住几百毫秒这类误写（暂停一到期就试探，等于没有刹车）；上限为 5 分钟，翻倍到最长 8 倍也只有 40 分钟
func validateOverloadPause(pause time.Duration) error {
	if pause != 0 && (pause < minOverloadPause || pause > maxOverloadPause) {
		return fmt.Errorf("OVERLOAD_PAUSE 必须是 0（不刹车）或 5s 到 5m 的时长")
	}
	return nil
}

// validateQuotaProbeLimit 校验额度试探每个号池每个模型同时最多几个冷启动试探（QUOTA_PROBE_LIMIT）：0 到 maxQuotaProbeLimit 的整数
func validateQuotaProbeLimit(limit int) error {
	if limit < 0 || limit > maxQuotaProbeLimit {
		return fmt.Errorf("QUOTA_PROBE_LIMIT 必须是 0 到 %d 的整数（0 表示关闭额度试探）", maxQuotaProbeLimit)
	}
	return nil
}

// validateAntiTruncationMaxRounds 校验每个请求最多的救援轮数（ANTI_TRUNCATION_MAX_ROUNDS）：0 到 maxAntiTruncationMaxRounds 的整数
func validateAntiTruncationMaxRounds(rounds int) error {
	if rounds < 0 || rounds > maxAntiTruncationMaxRounds {
		return fmt.Errorf("ANTI_TRUNCATION_MAX_ROUNDS 必须是 0 到 %d 的整数（0 表示不发救援轮）", maxAntiTruncationMaxRounds)
	}
	return nil
}

// validateAntiTruncationBlockRetries 校验内容拦截后同一断点最多再换几种写法（ANTI_TRUNCATION_BLOCK_RETRIES）：0 到 maxAntiTruncationBlockRetries 的整数
func validateAntiTruncationBlockRetries(retries int) error {
	if retries < 0 || retries > maxAntiTruncationBlockRetries {
		return fmt.Errorf("ANTI_TRUNCATION_BLOCK_RETRIES 必须是 0 到 %d 的整数（0 表示按原规则：同一拦截原因连续 2 次就停）", maxAntiTruncationBlockRetries)
	}
	return nil
}

// validateAntiTruncationFailure 校验救不回时的写出方式（ANTI_TRUNCATION_NONSTREAM_FAILURE，已规范写法；空值按默认 partial 的由调用方先换掉）：
// partial 或 error
func validateAntiTruncationFailure(mode string) error {
	if mode != AntiTruncationFailurePartial && mode != AntiTruncationFailureError {
		return fmt.Errorf("ANTI_TRUNCATION_NONSTREAM_FAILURE 必须是 partial 或 error")
	}
	return nil
}

// validateAntiTruncationTailCheck 校验结尾核对开着的类别（ANTI_TRUNCATION_TAIL_CHECK，已规范写法；空值按默认 fence,tag 的由调用方先换掉）：
// off、fence、tag 或 fence,tag
func validateAntiTruncationTailCheck(mode string) error {
	switch mode {
	case AntiTruncationTailCheckOff, AntiTruncationTailCheckFence, AntiTruncationTailCheckTag, AntiTruncationTailCheckDefault:
		return nil
	}
	return errors.New(AntiTruncationTailCheckInvalidMessage)
}

// validateAutoBuiltinTools 校验自动打开内置工具的方式（AUTO_BUILTIN_TOOLS，已规范写法、开关式写法已换掉；空值按默认 early 的由调用方先换掉）：
// off、fallback 或 early
func validateAutoBuiltinTools(mode string) error {
	if mode != AutoBuiltinToolsOff && mode != AutoBuiltinToolsFallback && mode != AutoBuiltinToolsEarly {
		return errors.New(AutoBuiltinToolsInvalidMessage)
	}
	return nil
}

// ParseUpstreamChannels 把逗号分隔的通道列表拆成去空白的小写名称
func ParseUpstreamChannels(value string) []string {
	var channels []string
	for _, item := range strings.Split(value, ",") {
		if item = strings.ToLower(strings.TrimSpace(item)); item != "" {
			channels = append(channels, item)
		}
	}
	return channels
}

// validateUpstreamChannels 要求至少一个已知且不重复的上游通道
func validateUpstreamChannels(channels []string) error {
	if len(channels) == 0 {
		return fmt.Errorf("UPSTREAM_CHANNELS 至少包含 playground 或 build")
	}
	seen := make(map[string]struct{}, len(channels))
	for _, channel := range channels {
		known := false
		for _, candidate := range upstreamChannels {
			known = known || channel == candidate
		}
		if !known {
			return fmt.Errorf("UPSTREAM_CHANNELS 只能包含 playground 与 build")
		}
		if _, exists := seen[channel]; exists {
			return fmt.Errorf("UPSTREAM_CHANNELS 通道 %s 重复", channel)
		}
		seen[channel] = struct{}{}
	}
	return nil
}

// MarshalJSON 将时长输出为 env 使用的文本格式
func (c Config) MarshalJSON() ([]byte, error) {
	// Ultra 主用模型为空时写空数组而不是 null：解析时 null 与缺字段一样取默认列表，清空后必须能原样往返
	ultraPrimaryModels := c.UltraPrimaryModels
	if ultraPrimaryModels == nil {
		ultraPrimaryModels = []string{}
	}
	// 权益规则同理：清空后写空数组
	ultraOnlyModels, paidOnlyModels := c.UltraOnlyModels, c.PaidOnlyModels
	if ultraOnlyModels == nil {
		ultraOnlyModels = []string{}
	}
	if paidOnlyModels == nil {
		paidOnlyModels = []string{}
	}
	type payload struct {
		AuthStates             string            `json:"auth_states"`
		ListenAddr             string            `json:"listen_addr"`
		ProxyAPIKey            string            `json:"proxy_api_key"`
		Proxy                  string            `json:"proxy"`
		ProxyPool              ProxyPool         `json:"proxy_pool"`
		InitTimeout            string            `json:"init_timeout"`
		RequestTimeout         string            `json:"request_timeout"`
		FirstEventTimeout      string            `json:"first_event_timeout"`
		StreamDataHeartbeat    bool              `json:"stream_data_heartbeat"`
		WarmWorkerLimit        int               `json:"warm_worker_limit"`
		MaxActiveWorkers       int               `json:"max_active_workers"`
		UltraExclusive         bool              `json:"ultra_exclusive"`
		UltraIncludePro        bool              `json:"ultra_include_pro"`
		ProPool                bool              `json:"pro_pool"`
		UltraOnlyModels        []string          `json:"ultra_only_models"`
		PaidOnlyModels         []string          `json:"paid_only_models"`
		TrialPlanMode          string            `json:"trial_plan_mode"`
		TrialPlanRecheckDays   int               `json:"trial_plan_recheck_days"`
		UltraWarmWorkerLimit   int               `json:"ultra_warm_worker_limit"`
		UltraMaxActiveWorkers  int               `json:"ultra_max_active_workers"`
		ProWarmWorkerLimit     int               `json:"pro_warm_worker_limit"`
		ProMaxActiveWorkers    int               `json:"pro_max_active_workers"`
		ExtraPool              bool              `json:"extra_pool"`
		ExtraPoolMode          string            `json:"extra_pool_mode"`
		ExtraPoolDefaultPaid   bool              `json:"extra_pool_default_paid"`
		ExtraPoolIncludeUltra  bool              `json:"extra_pool_include_ultra"`
		ExtraWarmWorkerLimit   int               `json:"extra_warm_worker_limit"`
		ExtraMaxActiveWorkers  int               `json:"extra_max_active_workers"`
		WarmStartupConcurrency int               `json:"warm_startup_concurrency"`
		PerAccountConcurrency  int               `json:"per_account_concurrency"`
		AccountRPMLimit        int               `json:"account_rpm_limit"`
		StudioKeyDelaySeconds  int               `json:"studio_key_delay"`
		RoutingStrategy        string            `json:"routing_strategy"`
		UpstreamChannels       []string          `json:"upstream_channels"`
		StreamPlaygroundModels []string          `json:"stream_playground_models"`
		PrimaryModels          []string          `json:"primary_models"`
		PrimaryQueueWait       string            `json:"primary_queue_wait"`
		UltraPrimaryModels     []string          `json:"ultra_primary_models"`
		UltraPrimaryQueueWait  string            `json:"ultra_primary_queue_wait"`
		OtherQueueWait         string            `json:"other_queue_wait"`
		OverloadRetry          int               `json:"overload_retry"`
		OverloadPause          string            `json:"overload_pause"`
		QuotaProbeLimit        int               `json:"quota_probe_limit"`
		ModelFallbacks         string            `json:"model_fallbacks"`
		ModelFallbackScope     string            `json:"model_fallback_scope"`
		TemporaryChat          bool              `json:"temporary_chat"`
		IgnoreClientSeed       bool              `json:"ignore_client_seed"`
		RepeatPromptNonce      bool              `json:"repeat_prompt_nonce"`
		AbnormalFinishError    bool              `json:"abnormal_finish_error"`
		MinOutputTokens        int               `json:"min_output_tokens"`
		OmniIgnoreSystemPrompt bool              `json:"omni_ignore_system_prompt"`
		OmniImageBinding       bool              `json:"omni_image_binding"`
		LongOutputEnabled      bool              `json:"long_output_enabled"`
		LongOutputMaxTokens    int               `json:"long_output_max_tokens"`
		DowngradeGuard         DowngradeGuard    `json:"downgrade_guard"`
		WAABackend             string            `json:"waa_backend"`
		Media                  mediaSettingsJSON `json:"media"`
		// 固定分配下坏 IP 自动换的上限
		ProxyPoolFixedAutoReplace int `json:"proxy_pool_fixed_auto_replace"`
		// 抗截断（docs/anti-truncation.md 3.2.3）
		AntiTruncationEnabled          bool   `json:"anti_truncation_enabled"`
		AntiTruncationMaxRounds        int    `json:"anti_truncation_max_rounds"`
		AntiTruncationNonstreamFailure string `json:"anti_truncation_nonstream_failure"`
		AntiTruncationBlockRetries     int    `json:"anti_truncation_block_retries"`
		AntiTruncationBlockSwitch      bool   `json:"anti_truncation_block_switch"`
		AntiTruncationTailCheck        string `json:"anti_truncation_tail_check"`
		FullOutputWrap                 bool   `json:"full_output_wrap"`
		// 自动打开内置工具（docs/auto-tools.md 2.1）
		AutoBuiltinTools string `json:"auto_builtin_tools"`
		// 多服务器模式：没有设置时不写这一项
		ClusterMode string `json:"cluster_mode,omitempty"`
		// 多服务器的容量参数与浏览器优先级（原文）：没有设置时不写
		ClusterBrowsersPerCore string `json:"cluster_browsers_per_core,omitempty"`
		ClusterBrowserMemGB    string `json:"cluster_browser_mem_gb,omitempty"`
		ClusterMemReserveGB    string `json:"cluster_mem_reserve_gb,omitempty"`
		ClusterBrowserNice     string `json:"cluster_browser_nice,omitempty"`
	}
	return json.Marshal(payload{
		AuthStates:             c.AuthStates,
		ListenAddr:             c.ListenAddr,
		ProxyAPIKey:            c.ProxyAPIKey,
		Proxy:                  c.Proxy,
		ProxyPool:              c.ProxyPool.withDefaults(),
		InitTimeout:            c.InitTimeout.String(),
		RequestTimeout:         c.RequestTimeout.String(),
		FirstEventTimeout:      c.FirstEventTimeout.String(),
		StreamDataHeartbeat:    c.StreamDataHeartbeat,
		WarmWorkerLimit:        c.WarmWorkerLimit,
		MaxActiveWorkers:       c.MaxActiveWorkers,
		UltraExclusive:         c.UltraExclusive,
		UltraIncludePro:        c.UltraIncludePro,
		ProPool:                c.ProPool,
		UltraOnlyModels:        ultraOnlyModels,
		PaidOnlyModels:         paidOnlyModels,
		TrialPlanMode:          NormalizeTrialPlanMode(c.TrialPlanMode),
		TrialPlanRecheckDays:   c.TrialPlanRecheckDays,
		UltraWarmWorkerLimit:   c.UltraWarmWorkerLimit,
		UltraMaxActiveWorkers:  c.UltraMaxActiveWorkers,
		ProWarmWorkerLimit:     c.ProWarmWorkerLimit,
		ProMaxActiveWorkers:    c.ProMaxActiveWorkers,
		ExtraPool:              c.ExtraPool,
		ExtraPoolMode:          NormalizeExtraPoolMode(c.ExtraPoolMode),
		ExtraPoolDefaultPaid:   c.ExtraPoolDefaultPaid,
		ExtraPoolIncludeUltra:  c.ExtraPoolIncludeUltra,
		ExtraWarmWorkerLimit:   c.ExtraWarmWorkerLimit,
		ExtraMaxActiveWorkers:  c.ExtraMaxActiveWorkers,
		WarmStartupConcurrency: c.WarmStartupConcurrency,
		PerAccountConcurrency:  c.PerAccountConcurrency,
		AccountRPMLimit:        c.AccountRPMLimit,
		StudioKeyDelaySeconds:  c.StudioKeyDelaySeconds,
		RoutingStrategy:        c.RoutingStrategy,
		UpstreamChannels:       c.UpstreamChannels,
		StreamPlaygroundModels: c.StreamPlaygroundModels,
		PrimaryModels:          c.PrimaryModels,
		PrimaryQueueWait:       c.PrimaryQueueWait.String(),
		UltraPrimaryModels:     ultraPrimaryModels,
		UltraPrimaryQueueWait:  c.UltraPrimaryQueueWait.String(),
		OtherQueueWait:         c.OtherQueueWait.String(),
		OverloadRetry:          c.OverloadRetry,
		OverloadPause:          c.OverloadPause.String(),
		QuotaProbeLimit:        c.QuotaProbeLimit,
		ModelFallbacks:         c.ModelFallbacks,
		ModelFallbackScope:     c.ModelFallbackScope,
		TemporaryChat:          c.TemporaryChat,
		IgnoreClientSeed:       c.IgnoreClientSeed,
		RepeatPromptNonce:      c.RepeatPromptNonce,
		AbnormalFinishError:    c.AbnormalFinishError,
		MinOutputTokens:        c.MinOutputTokens,
		OmniIgnoreSystemPrompt: c.OmniIgnoreSystemPrompt,
		OmniImageBinding:       c.OmniImageBinding,
		LongOutputEnabled:      c.LongOutputEnabled,
		LongOutputMaxTokens:    c.LongOutputMaxTokens,
		DowngradeGuard:         c.DowngradeGuard,
		WAABackend:             c.WAABackend,
		Media:                  c.Media.toJSON(),
		// 固定分配下坏 IP 自动换的上限
		ProxyPoolFixedAutoReplace: c.ProxyPoolFixedAutoReplace,
		// 抗截断
		AntiTruncationEnabled:          c.AntiTruncationEnabled,
		AntiTruncationMaxRounds:        c.AntiTruncationMaxRounds,
		AntiTruncationNonstreamFailure: AntiTruncationFailureOrDefault(c.AntiTruncationNonstreamFailure),
		AntiTruncationBlockRetries:     c.AntiTruncationBlockRetries,
		AntiTruncationBlockSwitch:      c.AntiTruncationBlockSwitch,
		AntiTruncationTailCheck:        AntiTruncationTailCheckOrDefault(c.AntiTruncationTailCheck),
		FullOutputWrap:                 c.FullOutputWrap,
		// 自动打开内置工具
		AutoBuiltinTools: AutoBuiltinToolsOrDefault(c.AutoBuiltinTools),
		// 多服务器模式
		ClusterMode:            c.Cluster.Mode,
		ClusterBrowsersPerCore: c.Cluster.BrowsersPerCore,
		ClusterBrowserMemGB:    c.Cluster.BrowserMemGB,
		ClusterMemReserveGB:    c.Cluster.MemReserveGB,
		ClusterBrowserNice:     c.Cluster.BrowserNice,
	})
}

// UnmarshalJSON 从管理接口使用的文本时长解析配置
func (c *Config) UnmarshalJSON(data []byte) error {
	type payload struct {
		AuthStates             string             `json:"auth_states"`
		ListenAddr             string             `json:"listen_addr"`
		ProxyAPIKey            string             `json:"proxy_api_key"`
		Proxy                  string             `json:"proxy"`
		ProxyPool              *ProxyPool         `json:"proxy_pool"`
		InitTimeout            string             `json:"init_timeout"`
		RequestTimeout         string             `json:"request_timeout"`
		FirstEventTimeout      string             `json:"first_event_timeout"`
		StreamDataHeartbeat    *bool              `json:"stream_data_heartbeat"`
		WarmWorkerLimit        int                `json:"warm_worker_limit"`
		MaxActiveWorkers       int                `json:"max_active_workers"`
		UltraExclusive         *bool              `json:"ultra_exclusive"`
		UltraIncludePro        *bool              `json:"ultra_include_pro"`
		ProPool                *bool              `json:"pro_pool"`
		UltraOnlyModels        *[]string          `json:"ultra_only_models"`
		PaidOnlyModels         *[]string          `json:"paid_only_models"`
		TrialPlanMode          string             `json:"trial_plan_mode"`
		TrialPlanRecheckDays   *int               `json:"trial_plan_recheck_days"`
		UltraWarmWorkerLimit   *int               `json:"ultra_warm_worker_limit"`
		UltraMaxActiveWorkers  *int               `json:"ultra_max_active_workers"`
		ProWarmWorkerLimit     *int               `json:"pro_warm_worker_limit"`
		ProMaxActiveWorkers    *int               `json:"pro_max_active_workers"`
		ExtraPool              *bool              `json:"extra_pool"`
		ExtraPoolMode          string             `json:"extra_pool_mode"`
		ExtraPoolDefaultPaid   *bool              `json:"extra_pool_default_paid"`
		ExtraPoolIncludeUltra  *bool              `json:"extra_pool_include_ultra"`
		ExtraWarmWorkerLimit   *int               `json:"extra_warm_worker_limit"`
		ExtraMaxActiveWorkers  *int               `json:"extra_max_active_workers"`
		WarmStartupConcurrency int                `json:"warm_startup_concurrency"`
		PerAccountConcurrency  int                `json:"per_account_concurrency"`
		AccountRPMLimit        *int               `json:"account_rpm_limit"`
		StudioKeyDelaySeconds  *int               `json:"studio_key_delay"`
		RoutingStrategy        string             `json:"routing_strategy"`
		UpstreamChannels       []string           `json:"upstream_channels"`
		StreamPlaygroundModels []string           `json:"stream_playground_models"`
		PrimaryModels          []string           `json:"primary_models"`
		PrimaryQueueWait       string             `json:"primary_queue_wait"`
		UltraPrimaryModels     *[]string          `json:"ultra_primary_models"`
		UltraPrimaryQueueWait  string             `json:"ultra_primary_queue_wait"`
		OtherQueueWait         string             `json:"other_queue_wait"`
		OverloadRetry          *int               `json:"overload_retry"`
		OverloadPause          string             `json:"overload_pause"`
		QuotaProbeLimit        *int               `json:"quota_probe_limit"`
		ModelFallbacks         *string            `json:"model_fallbacks"`
		ModelFallbackScope     string             `json:"model_fallback_scope"`
		TemporaryChat          bool               `json:"temporary_chat"`
		IgnoreClientSeed       bool               `json:"ignore_client_seed"`
		RepeatPromptNonce      *bool              `json:"repeat_prompt_nonce"`
		AbnormalFinishError    *bool              `json:"abnormal_finish_error"`
		MinOutputTokens        *int               `json:"min_output_tokens"`
		OmniIgnoreSystemPrompt *bool              `json:"omni_ignore_system_prompt"`
		OmniImageBinding       *bool              `json:"omni_image_binding"`
		LongOutputEnabled      *bool              `json:"long_output_enabled"`
		LongOutputMaxTokens    *int               `json:"long_output_max_tokens"`
		DowngradeGuard         *DowngradeGuard    `json:"downgrade_guard"`
		WAABackend             string             `json:"waa_backend"`
		Media                  *mediaSettingsJSON `json:"media"`
		// 固定分配下坏 IP 自动换的上限：旧数据没有这一项时为默认 10
		ProxyPoolFixedAutoReplace *int `json:"proxy_pool_fixed_auto_replace"`
		// 抗截断：旧数据没有这些字段时为默认值（开启、5 轮、partial、换写法 3 种、拦截不换号、结尾核对 fence,tag、包裹）
		AntiTruncationEnabled          *bool  `json:"anti_truncation_enabled"`
		AntiTruncationMaxRounds        *int   `json:"anti_truncation_max_rounds"`
		AntiTruncationNonstreamFailure string `json:"anti_truncation_nonstream_failure"`
		AntiTruncationBlockRetries     *int   `json:"anti_truncation_block_retries"`
		AntiTruncationBlockSwitch      bool   `json:"anti_truncation_block_switch"`
		AntiTruncationTailCheck        string `json:"anti_truncation_tail_check"`
		FullOutputWrap                 *bool  `json:"full_output_wrap"`
		// 自动打开内置工具：旧数据没有这一项时为默认 early
		AutoBuiltinTools string `json:"auto_builtin_tools"`
		// 多服务器模式：旧数据没有这一项时为没有设置（按 off）
		ClusterMode string `json:"cluster_mode"`
		// 多服务器的容量参数与浏览器优先级（原文）：没有这一项时为没有设置（按默认值）
		ClusterBrowsersPerCore string `json:"cluster_browsers_per_core"`
		ClusterBrowserMemGB    string `json:"cluster_browser_mem_gb"`
		ClusterMemReserveGB    string `json:"cluster_mem_reserve_gb"`
		ClusterBrowserNice     string `json:"cluster_browser_nice"`
	}
	var value payload
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	initTimeout, err := parsePositiveDuration("INIT_TIMEOUT", value.InitTimeout)
	if err != nil {
		return err
	}
	requestTimeout, err := parsePositiveDuration("REQUEST_TIMEOUT", value.RequestTimeout)
	if err != nil {
		return err
	}
	// 旧版数据没有该字段时按关闭处理；没有 Ultra 字段时按默认值处理（ULTRA_INCLUDE_PRO 默认关闭）；没有 Pro 字段时按默认值处理（PRO_POOL 默认开启）；没有主用模型排队上限时按默认 10s 处理；
	// 没有单账号每分钟上限时按默认 10 处理（显式 0 表示关闭）；没有数据型心跳字段、视频模型忽略系统提示字段、视频模型带图校验值字段时
	// 按默认开启处理
	var firstEventTimeout time.Duration
	if strings.TrimSpace(value.FirstEventTimeout) != "" {
		if firstEventTimeout, err = ParseFirstEventTimeout(value.FirstEventTimeout); err != nil {
			return err
		}
	}
	primaryQueueWait := defaultPrimaryQueueWaitFor(requestTimeout)
	if strings.TrimSpace(value.PrimaryQueueWait) != "" {
		if primaryQueueWait, err = parseOptionalDuration("PRIMARY_QUEUE_WAIT", value.PrimaryQueueWait); err != nil {
			return err
		}
	}
	// Ultra 主用模型：旧版数据没有该字段（或为 null）时取默认列表，显式的空数组表示关闭；排队上限缺省与普通主用模型同规则
	ultraPrimaryModels := slices.Clone(defaultUltraPrimaryModels)
	if value.UltraPrimaryModels != nil {
		ultraPrimaryModels = NormalizeModelList(*value.UltraPrimaryModels)
	}
	// 权益规则：旧版数据没有这些字段（或为 null）时取默认列表，显式的空数组表示没有规则
	ultraOnlyModels, paidOnlyModels := slices.Clone(defaultUltraOnlyModels), slices.Clone(defaultPaidOnlyModels)
	if value.UltraOnlyModels != nil {
		ultraOnlyModels = NormalizeModelList(*value.UltraOnlyModels)
	}
	if value.PaidOnlyModels != nil {
		paidOnlyModels = NormalizeModelList(*value.PaidOnlyModels)
	}
	ultraPrimaryQueueWait := defaultPrimaryQueueWaitFor(requestTimeout)
	if strings.TrimSpace(value.UltraPrimaryQueueWait) != "" {
		if ultraPrimaryQueueWait, err = parseOptionalDuration("ULTRA_PRIMARY_QUEUE_WAIT", value.UltraPrimaryQueueWait); err != nil {
			return err
		}
	}
	// 其他模型的排队上限：旧版数据没有该字段时按默认 30s（不超过请求超时），显式的 0s 为关闭
	otherQueueWait := defaultOtherQueueWaitFor(requestTimeout)
	if strings.TrimSpace(value.OtherQueueWait) != "" {
		if otherQueueWait, err = parseOptionalDuration("OTHER_QUEUE_WAIT", value.OtherQueueWait); err != nil {
			return err
		}
	}
	// 模型过载快速失败：旧版数据没有这些字段时按默认值（1、15s），显式的 0 与 0s 为关闭对应的一项
	overloadPause := defaultOverloadPause
	if strings.TrimSpace(value.OverloadPause) != "" {
		if overloadPause, err = parseOptionalDuration("OVERLOAD_PAUSE", value.OverloadPause); err != nil {
			return err
		}
	}
	// 额度用完改用其他模型：旧版数据没有这些字段（或为 null）时按默认值处理，显式的空字符串表示没有规则；规则按规范写法整理
	modelFallbacks := DefaultModelFallbacks
	if value.ModelFallbacks != nil {
		modelFallbacks, _ = NormalizeModelFallbacks(*value.ModelFallbacks)
	}
	modelFallbackScope := NormalizeModelFallbackScope(value.ModelFallbackScope)
	if modelFallbackScope == "" {
		modelFallbackScope = ModelFallbackScopeUltra
	}
	// 补充池：旧版数据没有这些字段时按默认值处理（关闭、share、默认地址可借付费模型、不含 Ultra、40、50）
	extraPoolMode := NormalizeExtraPoolMode(value.ExtraPoolMode)
	if extraPoolMode == "" {
		extraPoolMode = defaultExtraPoolMode
	}
	// 抗截断救不回时的写出方式：旧版数据没有该字段时按默认 partial
	antiTruncationFailure := AntiTruncationFailureOrDefault(value.AntiTruncationNonstreamFailure)
	// 媒体设置：旧版数据没有该字段时按默认值处理
	media, err := mediaSettingsOrDefault(value.Media)
	if err != nil {
		return err
	}
	parsed := Config{
		AuthStates:             strings.TrimSpace(value.AuthStates),
		ListenAddr:             strings.TrimSpace(value.ListenAddr),
		ProxyAPIKey:            EffectiveProxyAPIKey(value.ProxyAPIKey),
		Proxy:                  CanonicalProxy(value.Proxy),
		ProxyPool:              proxyPoolOrDefault(value.ProxyPool),
		InitTimeout:            initTimeout,
		RequestTimeout:         requestTimeout,
		FirstEventTimeout:      firstEventTimeout,
		StreamDataHeartbeat:    value.StreamDataHeartbeat == nil || *value.StreamDataHeartbeat,
		WarmWorkerLimit:        value.WarmWorkerLimit,
		MaxActiveWorkers:       value.MaxActiveWorkers,
		UltraExclusive:         value.UltraExclusive == nil || *value.UltraExclusive,
		UltraIncludePro:        value.UltraIncludePro != nil && *value.UltraIncludePro,
		ProPool:                value.ProPool == nil || *value.ProPool,
		UltraOnlyModels:        ultraOnlyModels,
		PaidOnlyModels:         paidOnlyModels,
		TrialPlanMode:          NormalizeTrialPlanMode(value.TrialPlanMode),
		TrialPlanRecheckDays:   intOrDefault(value.TrialPlanRecheckDays, DefaultTrialPlanRecheckDays),
		UltraWarmWorkerLimit:   intOrDefault(value.UltraWarmWorkerLimit, defaultUltraWarmWorkerLimit),
		UltraMaxActiveWorkers:  intOrDefault(value.UltraMaxActiveWorkers, defaultUltraMaxActiveWorkers),
		ProWarmWorkerLimit:     intOrDefault(value.ProWarmWorkerLimit, defaultProWarmWorkerLimit),
		ProMaxActiveWorkers:    intOrDefault(value.ProMaxActiveWorkers, defaultProMaxActiveWorkers),
		ExtraPool:              value.ExtraPool != nil && *value.ExtraPool,
		ExtraPoolMode:          extraPoolMode,
		ExtraPoolDefaultPaid:   value.ExtraPoolDefaultPaid == nil || *value.ExtraPoolDefaultPaid,
		ExtraPoolIncludeUltra:  value.ExtraPoolIncludeUltra != nil && *value.ExtraPoolIncludeUltra,
		ExtraWarmWorkerLimit:   intOrDefault(value.ExtraWarmWorkerLimit, defaultExtraWarmWorkerLimit),
		ExtraMaxActiveWorkers:  intOrDefault(value.ExtraMaxActiveWorkers, defaultExtraMaxActiveWorkers),
		WarmStartupConcurrency: value.WarmStartupConcurrency,
		PerAccountConcurrency:  value.PerAccountConcurrency,
		AccountRPMLimit:        intOrDefault(value.AccountRPMLimit, defaultAccountRPMLimit),
		StudioKeyDelaySeconds:  intOrDefault(value.StudioKeyDelaySeconds, defaultStudioKeyDelaySeconds),
		RoutingStrategy:        value.RoutingStrategy,
		UpstreamChannels:       value.UpstreamChannels,
		StreamPlaygroundModels: NormalizeModelList(value.StreamPlaygroundModels),
		PrimaryModels:          NormalizeModelList(value.PrimaryModels),
		PrimaryQueueWait:       primaryQueueWait,
		UltraPrimaryModels:     ultraPrimaryModels,
		UltraPrimaryQueueWait:  ultraPrimaryQueueWait,
		OtherQueueWait:         otherQueueWait,
		OverloadRetry:          intOrDefault(value.OverloadRetry, defaultOverloadRetry),
		OverloadPause:          overloadPause,
		QuotaProbeLimit:        intOrDefault(value.QuotaProbeLimit, defaultQuotaProbeLimit),
		ModelFallbacks:         modelFallbacks,
		ModelFallbackScope:     modelFallbackScope,
		TemporaryChat:          value.TemporaryChat,
		IgnoreClientSeed:       value.IgnoreClientSeed,
		RepeatPromptNonce:      value.RepeatPromptNonce == nil || *value.RepeatPromptNonce,
		AbnormalFinishError:    value.AbnormalFinishError != nil && *value.AbnormalFinishError,
		MinOutputTokens:        intOrDefault(value.MinOutputTokens, defaultMinOutputTokens),
		OmniIgnoreSystemPrompt: value.OmniIgnoreSystemPrompt == nil || *value.OmniIgnoreSystemPrompt,
		OmniImageBinding:       value.OmniImageBinding == nil || *value.OmniImageBinding,
		LongOutputEnabled:      value.LongOutputEnabled == nil || *value.LongOutputEnabled,
		LongOutputMaxTokens:    intOrDefault(value.LongOutputMaxTokens, defaultLongOutputMaxTokens),
		DowngradeGuard:         downgradeGuardOrDefault(value.DowngradeGuard),
		WAABackend:             strings.ToLower(strings.TrimSpace(value.WAABackend)),
		Media:                  media,
		// 旧数据没有这一项时为默认 10
		ProxyPoolFixedAutoReplace: intOrDefault(value.ProxyPoolFixedAutoReplace, DefaultProxyPoolFixedAutoReplace),
		Cluster: ClusterSettings{
			Mode:            strings.ToLower(strings.TrimSpace(value.ClusterMode)),
			BrowsersPerCore: strings.TrimSpace(value.ClusterBrowsersPerCore),
			BrowserMemGB:    strings.TrimSpace(value.ClusterBrowserMemGB),
			MemReserveGB:    strings.TrimSpace(value.ClusterMemReserveGB),
			BrowserNice:     strings.TrimSpace(value.ClusterBrowserNice),
		},
		// 抗截断：旧数据没有这些字段时为默认值
		AntiTruncationEnabled:          value.AntiTruncationEnabled == nil || *value.AntiTruncationEnabled,
		AntiTruncationMaxRounds:        intOrDefault(value.AntiTruncationMaxRounds, defaultAntiTruncationMaxRounds),
		AntiTruncationNonstreamFailure: antiTruncationFailure,
		AntiTruncationBlockRetries:     intOrDefault(value.AntiTruncationBlockRetries, defaultAntiTruncationBlockRetries),
		AntiTruncationBlockSwitch:      value.AntiTruncationBlockSwitch,
		AntiTruncationTailCheck:        AntiTruncationTailCheckOrDefault(value.AntiTruncationTailCheck),
		FullOutputWrap:                 value.FullOutputWrap == nil || *value.FullOutputWrap,
		// 自动打开内置工具：旧数据没有这一项时为默认 early
		AutoBuiltinTools: AutoBuiltinToolsOrDefault(value.AutoBuiltinTools),
	}
	if err := parsed.Validate(); err != nil {
		return err
	}
	*c = parsed
	return nil
}

// 代理规范化的错误文案：全部是固定文本，不含任何输入内容（输入里可能有账号密码）
var (
	errProxyFormat           = errors.New("PROXY 格式无效：支持 http://host:port、http://用户名:密码@host:port、socks5://用户名:密码@host:port、host:port:用户名:密码、用户名:密码@host:port（不写协议按 http）")
	errProxyScheme           = errors.New("PROXY 协议必须是 http、https 或 socks5（socks5h 按 socks5 处理）")
	errProxyPath             = errors.New("PROXY 不能包含路径、查询参数或片段")
	errProxyPort             = errors.New("PROXY 端口必须是 1 到 65535 的数字")
	errProxySOCKS5Port       = errors.New("SOCKS5 代理必须写端口")
	errProxyNoPort           = errors.New("PROXY 不写协议时必须写端口，例如 1.2.3.4:8080")
	errProxyUser             = errors.New("PROXY 的用户名不能为空")
	errProxyControl          = errors.New("PROXY 不能包含换行、制表符等控制字符")
	errProxySOCKS5Length     = errors.New("SOCKS5 代理的用户名和密码都不能超过 255 字节")
	errProxyCredentialLength = errors.New("PROXY 的用户名和密码合计不能超过 1024 字节")
	errProxyUserColon        = errors.New("HTTP 代理的用户名不能包含冒号（:），Basic 认证会在第一个冒号处拆开用户名和密码")
	errProxyAmbiguous        = errors.New("PROXY 无法判断账号密码与 host:port 的先后（host:port:用户名:密码、host:port@用户名:密码 还是 用户名:密码:host:port），请改用 http://用户名:密码@host:port 写法；代理主机名不含点时请写成 IP")
	errProxyIPv6             = errors.New("PROXY 的 IPv6 地址必须加方括号，例如 http://[2001:db8::1]:8080")
	errProxyPathCredential   = errors.New("PROXY 不能包含路径、查询参数或片段；密码里有 / ? # 时请写成 %2F、%3F、%23，或改用 host:port:用户名:密码 写法")
)

// unrecognizedProxy 为 RedactProxy 无法识别代理时的占位文本
const unrecognizedProxy = "<无法识别的代理>"

// proxySchemePattern 匹配 URL 的协议名（RFC 3986：字母开头，后面是字母、数字与 + - .）
var proxySchemePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*$`)

// colonProxyPattern 匹配 host:port:用户名:密码（代理商面板最常见的写法），密码里可以有 : 和 @；IPv6 必须写成 [v6]
var colonProxyPattern = regexp.MustCompile(`^(\[[0-9A-Fa-f:.]+\]|[^:@\[\]/]+):([0-9]{1,5}):(.*)$`)

// hostPortLikePattern 匹配像 host:port 的 用户名:密码 段：IPv4、带点的域名或 [v6]，加数字端口。host 段又不像主机时
// （不是 IP、不含点），整串更像把账号密码与 host:port 写反了，数字密码会被当成端口、真实密码会进日志，所以报错
var hostPortLikePattern = regexp.MustCompile(`^(?:\[[0-9A-Fa-f:.]+\]|(?:[A-Za-z0-9_-]|[^\x00-\x7F])+(?:\.(?:[A-Za-z0-9_-]|[^\x00-\x7F])+)+):[0-9]{1,5}/?$`)

// NormalizeProxy 把代理写法统一成上游 URL：不带认证的合法 URL 只去首尾空白、原样返回；带账号密码或简写的写法
// 改写成 scheme://用户名:密码@host:port（账号密码按百分号编码，只保留字母、数字与 - . _ ~）。
// 函数幂等；错误文案不含输入内容（url.Parse 的错误里有原文和密码，不能用 %w 包装）
func NormalizeProxy(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			return "", errProxyControl
		}
	}
	scheme, rest, explicit := "http", value, false
	// :// 前面是合法的协议名才算写了协议：不写协议的 host:port:用户名:密码 与 用户名:密码@host:port，密码里可以有 ://
	if index := strings.Index(value, "://"); index >= 0 && proxySchemePattern.MatchString(value[:index]) {
		scheme, rest, explicit = strings.ToLower(value[:index]), value[index+3:], true
		// 带协议的 host:port:用户名:密码 先按冒号写法处理，不走 url.Parse 的判定：密码是纯数字或为空时 url.Parse 会把它读成
		// 主机名带冒号的无认证 URL（http://h:1:u:123 的主机名是 h:1:u），密码含 / ? # 时又会读成带路径或查询的 URL。
		// 这类值主机名里有冒号，原来也连不上，不属于需要原样保留的旧值。
		// 例外是不加方括号的 IPv6（http://2001:db8::1:3128）与用户名为空的值（http://h:1::2，见 colonProxyCredentials）：
		// 原规则原样接受，这里照旧走直通分支
		if !colonProxyCredentials(rest) || bareIPv6URL(value) {
			// 不带认证、原规则就接受的 URL 原样返回：Firefox prefs、Go 传输与 chromeauth 拿到的字符串与改动前逐字节一致
			if handled, err := legacyProxyValid(value); handled {
				if err != nil {
					if pathHidesCredentials(rest) {
						return "", errProxyPathCredential
					}
					return "", err
				}
				return value, nil
			}
			if parsed, err := url.Parse(value); err == nil && (parsed.Path != "" && parsed.Path != "/" || parsed.RawQuery != "" || parsed.Fragment != "") {
				if pathHidesCredentials(rest) {
					return "", errProxyPathCredential
				}
				return "", errProxyPath
			}
		}
	}
	switch scheme {
	case "http", "https", "socks5":
	case "socks5h":
		scheme = "socks5"
	default:
		return "", errProxyScheme
	}
	var user, password, hostPort string
	hasUser, hasPassword, atForm := false, false, false
	if !strings.Contains(rest, "@") && bareIPv6(strings.TrimSuffix(rest, "/")) {
		// 2001:db8::1:8080 不能按冒号写法拆成 host 2001、端口 db8……
		return "", errProxyIPv6
	}
	if match := colonProxyPattern.FindStringSubmatch(rest); match != nil {
		// host:port:用户名:密码：第 3 个冒号之后全部算密码，两段都按字面处理；不去掉末尾的 /，它可能属于密码
		credentials := strings.SplitN(match[3], ":", 2)
		if len(credentials) != 2 {
			return "", errProxyFormat
		}
		if ambiguousProxyOrder(match[1], match[3]) {
			return "", errProxyAmbiguous
		}
		hostPort = match[1] + ":" + match[2]
		user, password, hasUser, hasPassword = credentials[0], credentials[1], true, true
	} else if rest = strings.TrimSuffix(rest, "/"); strings.Contains(rest, "@") {
		// 用户名:密码@host:port：按最后一个 @ 拆分，密码里可以有 @；URL 写法末尾的 / 去掉
		at := strings.LastIndex(rest, "@")
		userinfo := rest[:at]
		hostPort, hasUser, atForm = rest[at+1:], true, true
		if colon := strings.IndexByte(userinfo, ':'); colon >= 0 {
			user, password, hasPassword = unescapeUserinfo(userinfo[:colon]), unescapeUserinfo(userinfo[colon+1:]), true
		} else {
			user = unescapeUserinfo(userinfo)
		}
	} else {
		hostPort = rest
	}
	if strings.Contains(hostPort, "://") {
		// :// 前面不是合法的协议名，例如 ://h:1
		return "", errProxyScheme
	}
	if strings.ContainsAny(hostPort, "/?#") {
		return "", errProxyPath
	}
	if !explicit && !hasExplicitPort(hostPort) {
		return "", errProxyNoPort
	}
	host, port, err := splitProxyHostPort(hostPort, scheme)
	if err != nil {
		return "", err
	}
	if !hasUser {
		// 不写协议的 host:port，或 socks5h 无认证：补协议后作为无认证 URL 返回
		return scheme + "://" + net.JoinHostPort(host, port), nil
	}
	if atForm {
		// host:port@用户名:密码（http://1.2.3.4:8080@user:12345）：按最后一个 @ 拆会把真实主机当用户名、数字密码当端口，
		// 真实密码进日志与页面。与冒号写法同一判定；用解码后的值判断，规范输出再规范化一次结果不变
		credentials := user
		if hasPassword {
			credentials += ":" + password
		}
		if ambiguousProxyOrder(host, credentials) {
			return "", errProxyAmbiguous
		}
	}
	if user == "" {
		return "", errProxyUser
	}
	// RFC 7617：Basic 认证的用户名不能含冒号，否则上游在第一个冒号处拆分、必然 407；SOCKS5（RFC 1929）按长度传，不受影响
	if (scheme == "http" || scheme == "https") && strings.Contains(user, ":") {
		return "", errProxyUserColon
	}
	if scheme == "socks5" && (len(user) > 255 || len(password) > 255) {
		return "", errProxySOCKS5Length
	}
	if len(user)+len(password) > 1024 {
		return "", errProxyCredentialLength
	}
	userinfo := escapeUserinfo(user)
	if hasPassword {
		userinfo += ":" + escapeUserinfo(password)
	}
	return scheme + "://" + userinfo + "@" + net.JoinHostPort(host, port), nil
}

// CanonicalProxy 返回规范化后的代理；无法规范化时返回去掉首尾空白的原值，留给 Validate 报错
func CanonicalProxy(value string) string {
	if normalized, err := NormalizeProxy(value); err == nil {
		return normalized
	}
	return strings.TrimSpace(value)
}

// ValidateProxy 校验账户或全局代理，接受 NormalizeProxy 支持的全部写法
func ValidateProxy(value string) error {
	_, err := NormalizeProxy(value)
	return err
}

// RedactProxy 返回去掉账号密码的 scheme://host:port，供日志与提示使用；空值返回空串，无法识别时返回 "<无法识别的代理>"。
// 不用 url.URL.Redacted()：它保留用户名，而动态 IP 的用户名里常带 session 参数
func RedactProxy(value string) string {
	normalized, err := NormalizeProxy(value)
	if err != nil {
		return unrecognizedProxy
	}
	if normalized == "" {
		return ""
	}
	parsed, err := url.Parse(normalized)
	if err != nil {
		return unrecognizedProxy
	}
	return strings.ToLower(parsed.Scheme) + "://" + parsed.Host
}

// RedactArgument 用于把命令行位置参数写进错误：位置参数可能是忘了写 --proxy 的带账号密码代理。像代理写法（含 @、://，
// 或含 2 个及以上冒号，覆盖 host:port:用户名:密码 与 用户名:密码:host:port）时，带账号密码的只保留 scheme://host:port，
// 无法识别的整体隐藏；其余原样返回。位置参数在这里一律非法，多隐藏一些没有代价
func RedactArgument(value string) string {
	trimmed := strings.TrimSpace(value)
	if !strings.Contains(trimmed, "@") && !strings.Contains(trimmed, "://") && strings.Count(trimmed, ":") < 2 {
		return value
	}
	normalized, err := NormalizeProxy(trimmed)
	if err != nil {
		return "<已隐藏>"
	}
	if ProxyHasCredentials(normalized) {
		return RedactProxy(normalized)
	}
	return value
}

// ProxyHasCredentials 判断代理是否带账号密码（按规范化结果判断）；无法规范化时为 false
func ProxyHasCredentials(value string) bool {
	normalized, err := NormalizeProxy(value)
	if err != nil || normalized == "" {
		return false
	}
	parsed, err := url.Parse(normalized)
	return err == nil && parsed.User != nil
}

// legacyProxyValid 是原 ValidateProxy 去掉“不能包含认证信息”之后的判定：handled 为 true 表示按原规则处理
// （不带认证、能解析、有主机名、协议是 http/https/socks5），这时 err 为空就原样返回
func legacyProxyValid(value string) (handled bool, err error) {
	parsed, parseErr := url.Parse(value)
	if parseErr != nil || parsed.User != nil || parsed.Hostname() == "" {
		return false, nil
	}
	switch parsed.Scheme {
	case "http", "https", "socks5":
	default:
		return false, nil
	}
	if parsed.Path != "" && parsed.Path != "/" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return true, errProxyPath
	}
	return true, nil
}

// colonProxyCredentials 判断 rest（去掉协议之后的部分）是否为 host:port:用户名:密码 写法：前两段是 host 与数字端口，第 3 段里还有冒号，
// 而且用户名不为空。用户名为空（http://h:1::2）不可能是账号密码，照旧走直通分支，原规则接受的值原样返回
func colonProxyCredentials(rest string) bool {
	match := colonProxyPattern.FindStringSubmatch(rest)
	return match != nil && strings.Contains(match[3], ":") && !strings.HasPrefix(match[3], ":")
}

// ambiguousProxyOrder 判断账号密码与 host:port 是否可能写反了：host 段不是 IP、不含点、也不是 [v6]，而 用户名:密码 段本身像
// IPv4 或带点域名加端口。冒号写法（myuser:54321:1.2.3.4:8080 其实是 用户名:密码:host:port）与 @ 写法
// （1.2.3.4:8080@user:12345 其实是 host:port@用户名:密码）共用这一判定
func ambiguousProxyOrder(host, credentials string) bool {
	if strings.HasPrefix(host, "[") || strings.Contains(host, ".") || net.ParseIP(host) != nil {
		return false
	}
	return hostPortLikePattern.MatchString(credentials)
}

// bareIPv6 判断没加方括号的 IPv6 地址，可以带端口（2001:db8::1、2001:db8::1:8080）
func bareIPv6(hostPort string) bool {
	if strings.Count(hostPort, ":") < 2 || strings.ContainsAny(hostPort, "[]") {
		return false
	}
	if net.ParseIP(hostPort) != nil {
		return true
	}
	return net.ParseIP(hostPort[:strings.LastIndexByte(hostPort, ':')]) != nil
}

// bareIPv6URL 判断带协议的值是否为不带认证、主机是不加方括号的 IPv6 的 URL
func bareIPv6URL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.User == nil && bareIPv6(parsed.Host)
}

// pathHidesCredentials 判断带协议的值里最后一个 @ 是否在第一个 / ? # 之后：密码以数字开头又含 / ? # 时，url.Parse 把
// 用户名:数字 读成 host:port、其余读成路径（http://user:12/ab@h:8080），提示改写法而不是只说“不能包含路径”
func pathHidesCredentials(rest string) bool {
	separator := strings.IndexAny(rest, "/?#")
	return separator >= 0 && strings.LastIndex(rest, "@") > separator
}

// hasExplicitPort 判断 host[:port] 是否写了端口；冒号后面为空（1.2.3.4:）不算写了端口
func hasExplicitPort(hostPort string) bool {
	if strings.HasPrefix(hostPort, "[") {
		index := strings.Index(hostPort, "]:")
		return index >= 0 && index+2 < len(hostPort)
	}
	index := strings.LastIndexByte(hostPort, ':')
	return index >= 0 && index+1 < len(hostPort)
}

// splitProxyHostPort 严格拆分 host[:port]：IPv6 必须加方括号，host 只能是 IP 或主机名（见 validProxyHost），端口为 1-65535 的
// 十进制数（不允许前导零）；没写端口时 http 补 80、https 补 443，socks5 报错
func splitProxyHostPort(hostPort string, scheme string) (string, string, error) {
	host, port := hostPort, ""
	if strings.HasPrefix(hostPort, "[") || strings.Count(hostPort, ":") == 1 {
		var err error
		if !strings.HasPrefix(hostPort, "[") || strings.Contains(hostPort, "]:") {
			host, port, err = net.SplitHostPort(hostPort)
			if err != nil {
				return "", "", errProxyFormat
			}
		} else {
			// [v6] 不带端口时必须以 ] 结尾：缺右方括号的 [::1 不能当成 ::1
			if !strings.HasSuffix(hostPort, "]") {
				return "", "", errProxyFormat
			}
			host = strings.TrimSuffix(strings.TrimPrefix(hostPort, "["), "]")
		}
	} else if strings.Contains(hostPort, ":") {
		if bareIPv6(hostPort) {
			return "", "", errProxyIPv6
		}
		return "", "", errProxyFormat
	}
	if !validProxyHost(host) {
		return "", "", errProxyFormat
	}
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		default:
			return "", "", errProxySOCKS5Port
		}
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 || strconv.Itoa(number) != port {
		return "", "", errProxyPort
	}
	return host, port, nil
}

// validProxyHost 判断代理主机：IP 字面量，或只含字母、数字、. - _ 与非 ASCII 字符（国际化域名）的主机名。
// 引号、$、&、; 等字符不是合法主机名，拒绝后规范输出写进 .env 不需要引号，也不含 shell 元字符
func validProxyHost(host string) bool {
	if host == "" {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	for index := 0; index < len(host); index++ {
		character := host[index]
		if character >= 0x80 || 'a' <= character && character <= 'z' || 'A' <= character && character <= 'Z' ||
			'0' <= character && character <= '9' || character == '.' || character == '-' || character == '_' {
			continue
		}
		return false
	}
	return true
}

// unescapeUserinfo 按 URL 规则解码 @ 写法与 URL 写法里的百分号编码（不用 QueryUnescape，否则 + 会变成空格）；
// 不是合法编码时按字面保留
func unescapeUserinfo(value string) string {
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return value
	}
	return decoded
}

// escapeUserinfo 对用户名或密码做百分号编码：只保留 RFC 3986 的非保留字符（字母、数字与 - . _ ~），
// 其余字节一律编码，结果写进 .env 不需要引号，也不含 shell 元字符；url.Parse 解码后与原文一致
func escapeUserinfo(value string) string {
	const hex = "0123456789ABCDEF"
	var builder strings.Builder
	for index := 0; index < len(value); index++ {
		character := value[index]
		if 'a' <= character && character <= 'z' || 'A' <= character && character <= 'Z' || '0' <= character && character <= '9' ||
			character == '-' || character == '.' || character == '_' || character == '~' {
			builder.WriteByte(character)
			continue
		}
		builder.WriteByte('%')
		builder.WriteByte(hex[character>>4])
		builder.WriteByte(hex[character&15])
	}
	return builder.String()
}

// KeyConfigured 判断配置键是否显式写了非空值：进程环境变量或 env 文件里有这一项（与 Load 相同，空值视为没有设置）。
// 供“默认值改变了行为”的升级提示判断用户是否自己选过（如 PRO_POOL 默认开启）；env 文件读取失败时按没有设置
func KeyConfigured(path string, key string) bool {
	if value, ok := os.LookupEnv(key); ok && strings.TrimSpace(value) != "" {
		return true
	}
	values, err := readEnvFile(path)
	if err != nil {
		return false
	}
	return strings.TrimSpace(values[key]) != ""
}

func readEnvFile(path string) (map[string]string, error) {
	values := make(map[string]string)
	if strings.TrimSpace(path) == "" {
		return values, nil
	}
	file, err := os.Open(path)
	if os.IsNotExist(err) {
		return values, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取配置文件: %w", err)
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for lineNumber := 1; scanner.Scan(); lineNumber++ {
		text := scanner.Text()
		if lineNumber == 1 {
			// Windows 记事本保存的 UTF-8 文件开头带 BOM
			text = strings.TrimPrefix(text, "\ufeff")
		}
		line := strings.TrimSpace(text)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// 兼容 shell 写法 export KEY=value
		if rest, ok := strings.CutPrefix(line, "export"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			line = strings.TrimSpace(rest)
		}
		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("%s:%d 缺少等号", path, lineNumber)
		}
		key = strings.TrimSpace(key)
		if !isConfigKey(key) {
			continue
		}
		value, err := parseEnvValue(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, lineNumber, err)
		}
		values[key] = value
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("读取配置文件: %w", err)
	}
	return values, nil
}

func isConfigKey(value string) bool {
	return slices.Contains(envKeys(), value)
}

func parseEnvValue(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	switch value[0] {
	case '\'':
		closing := strings.IndexByte(value[1:], '\'')
		if closing < 0 {
			return "", fmt.Errorf("单引号未闭合")
		}
		if err := checkEnvValueTail(value[closing+2:]); err != nil {
			return "", err
		}
		return value[1 : closing+1], nil
	case '"':
		// 双引号内只把 \\ 与 \" 当作转义，其余反斜杠原样保留：Windows 路径 "D:\accounts" 不会被当成转义
		var builder strings.Builder
		for index := 1; index < len(value); index++ {
			character := value[index]
			switch {
			case character == '\\' && index+1 < len(value) && (value[index+1] == '\\' || value[index+1] == '"'):
				builder.WriteByte(value[index+1])
				index++
			case character == '"':
				if err := checkEnvValueTail(value[index+1:]); err != nil {
					return "", err
				}
				return builder.String(), nil
			default:
				builder.WriteByte(character)
			}
		}
		return "", fmt.Errorf("双引号未闭合")
	}
	if index := strings.Index(value, " #"); index >= 0 {
		value = strings.TrimSpace(value[:index])
	}
	return value, nil
}

// checkEnvValueTail 校验引号值之后的内容：只允许空白与行内注释
func checkEnvValueTail(tail string) error {
	tail = strings.TrimSpace(tail)
	if tail == "" || strings.HasPrefix(tail, "#") {
		return nil
	}
	return fmt.Errorf("引号值之后只能是注释")
}

// formatEnvValue 写回 .env 时按需加双引号，只转义反斜杠与双引号（与 parseEnvValue 对应）；
// 换行等控制字符不是合法的配置值，写回时去掉
func formatEnvValue(value string) string {
	value = strings.Map(func(character rune) rune {
		if character == '\n' || character == '\r' {
			return -1
		}
		return character
	}, value)
	if value == "" {
		return ""
	}
	if strings.ContainsAny(value, " \t#\"'\\") {
		escaped := strings.ReplaceAll(strings.ReplaceAll(value, "\\", "\\\\"), "\"", "\\\"")
		return "\"" + escaped + "\""
	}
	return value
}

func parsePositiveDuration(key string, value string) (time.Duration, error) {
	duration, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("%s 必须是正数时长，例如 30s 或 5m", key)
	}
	return duration, nil
}

// parseOptionalDuration 解析可以为 0 的时长（0 表示关闭或不排队），例如 PRIMARY_QUEUE_WAIT。只认 Go 时长写法：
// FIRST_EVENT_TIMEOUT 另外接受 off 与整数秒（见 ParseFirstEventTimeout），两个排队上限没有这样的旧写法要兼容，不放宽
func parseOptionalDuration(key string, value string) (time.Duration, error) {
	duration, err := time.ParseDuration(strings.TrimSpace(value))
	if err != nil || duration < 0 {
		return 0, fmt.Errorf("%s 必须是 0 或正数时长，例如 0、30s 或 2m", key)
	}
	return duration, nil
}

// ParseFirstEventTimeout 解析 FIRST_EVENT_TIMEOUT：0 或 off（不分大小写）表示关闭；整数按秒（60 即 60s，与上游 Mag1cFall/AIStudio2API 相同）；
// 其余按 Go 时长（60s、2m）。原先只认 Go 时长，照上游写成 off 或 60 时按无效值处理、悄悄退回关闭，管理页保存直接报错。
// 启动加载与管理页保存共用这一处
func ParseFirstEventTimeout(value string) (time.Duration, error) {
	text := strings.TrimSpace(value)
	if strings.EqualFold(text, "off") {
		return 0, nil
	}
	invalid := fmt.Errorf("FIRST_EVENT_TIMEOUT 必须是 0、off、整数秒或正数时长，例如 0、off、60 或 90s")
	if seconds, err := strconv.ParseInt(text, 10, 64); err == nil {
		if seconds < 0 || seconds > int64(math.MaxInt64/int64(time.Second)) {
			return 0, invalid
		}
		return time.Duration(seconds) * time.Second, nil
	}
	duration, err := time.ParseDuration(text)
	if err != nil || duration < 0 {
		return 0, invalid
	}
	return duration, nil
}

// parseFirstEventTimeoutSetting 为加载 .env 时 FIRST_EVENT_TIMEOUT 的解析函数（与其他时长项同一签名）
func parseFirstEventTimeoutSetting(_ string, value string) (time.Duration, error) {
	return ParseFirstEventTimeout(value)
}

func parsePositiveInt(key string, value string) (int, error) {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("%s 必须是正整数", key)
	}
	return parsed, nil
}

// parseAntiTruncationBlockRetries 解析 ANTI_TRUNCATION_BLOCK_RETRIES：写法无效、负数与超出 0 到 3 都返回 validateAntiTruncationBlockRetries 的
// 同一句范围说明（不用 parseNonNegativeInt 的“0 或正整数”，免得无效项暗示任意正整数都能保存，docs/anti-truncation.md 3.2.3）
func parseAntiTruncationBlockRetries(_ string, value string) (int, error) {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		parsed = -1
	}
	if err := validateAntiTruncationBlockRetries(parsed); err != nil {
		return 0, err
	}
	return parsed, nil
}

// parseNonNegativeInt 解析可以为 0 的整数，例如 ULTRA_WARM_WORKER_LIMIT（0 表示只按需启动）
func parseNonNegativeInt(key string, value string) (int, error) {
	parsed, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || parsed < 0 {
		return 0, fmt.Errorf("%s 必须是 0 或正整数", key)
	}
	return parsed, nil
}

func validateListenAddr(value string) error {
	host, port, err := net.SplitHostPort(strings.TrimSpace(value))
	if err != nil || port == "" {
		return fmt.Errorf("LISTEN_ADDR 必须是 host:port")
	}
	if host == "" {
		host = "0.0.0.0"
	}
	if parsed, err := strconv.ParseUint(port, 10, 16); err != nil || parsed == 0 {
		return fmt.Errorf("LISTEN_ADDR 端口必须是 1 到 65535")
	}
	return nil
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	target, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("解析配置路径: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("创建配置目录: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(target), ".env-*.tmp")
	if err != nil {
		return fmt.Errorf("创建临时配置: %w", err)
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)

	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return fmt.Errorf("设置配置权限: %w", err)
	}
	if _, err := bytes.NewReader(data).WriteTo(temporary); err != nil {
		temporary.Close()
		return fmt.Errorf("写入配置: %w", err)
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("同步配置: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("关闭配置: %w", err)
	}
	if err := os.Rename(temporaryPath, target); err != nil {
		return fmt.Errorf("替换配置: %w", err)
	}
	return nil
}

// defaultMinOutputTokens 为最大输出 token 下限的默认值：0 为不调整，客户端给出的最大输出原样生效，与官网相同（原先为 60000；.env 里明确写着的值照旧生效）
const defaultMinOutputTokens = 0

// defaultLongOutputMaxTokens 为 LONG_OUTPUT_MAX_TOKENS 的默认值：65536，即官网单次请求最多的输出（原先为 262144；.env 里明确写着的值照旧生效）；
// maxLongOutputMaxTokens 为允许配置的最大值，与官网自动续写的总量（1048576）相同
const (
	defaultLongOutputMaxTokens = 65536
	maxLongOutputMaxTokens     = 1048576
)

func intOrDefault(value *int, fallback int) int {
	if value == nil {
		return fallback
	}
	return *value
}

// DowngradeGuard 为"拒绝被上游降级的回复"的设置：请求列表中的模型时，在把正文交给客户端之前按出字速度与上游标明的模型
// 判断这次是否被换成了其他模型（例如 3.1 Pro 被换成 3.1 Flash-Lite），判定为降级就返回 400。可在服务配置页修改，立即生效
type DowngradeGuard struct {
	// Enabled 为是否开启（DOWNGRADE_GUARD）
	Enabled bool `json:"enabled"`
	// Models 为拦截的模型 ID（DOWNGRADE_GUARD_MODELS，逗号分隔）；-nothinking、-128 等别名先解析到这里的模型
	Models []string `json:"models"`
	// SpeedThreshold 为判定降级的正文出字速度（DOWNGRADE_SPEED_THRESHOLD，tok/s）
	SpeedThreshold float64 `json:"speed_threshold"`
	// MinTokens 为判定所需的正文 token：第一块正文之后新增的数量（DOWNGRADE_MIN_TOKENS）
	MinTokens int `json:"min_tokens"`
	// MinWindowMS 为判定所需的最短时间窗口（DOWNGRADE_MIN_WINDOW_MS，毫秒）
	MinWindowMS int `json:"min_window_ms"`
	// FuzzyLow、FuzzyHigh 为模糊区间（DOWNGRADE_FUZZY_LOW / HIGH，tok/s）：按字数估算的速度落在区间内时调用 CountTokens 精确计算
	FuzzyLow  float64 `json:"fuzzy_low"`
	FuzzyHigh float64 `json:"fuzzy_high"`
	// CountTimeoutMS 为 CountTokens 的超时（DOWNGRADE_COUNT_TIMEOUT_MS，毫秒），0 表示不调用
	CountTimeoutMS int `json:"count_timeout_ms"`
	// FastMode 为快速模式（DOWNGRADE_FAST_MODE）：思考实时转发、只缓存正文，判定为降级时在流中发送错误事件
	FastMode bool `json:"fast_mode"`
	// MaxHoldMS 为流式请求内容的最长延后（DOWNGRADE_MAX_HOLD_MS，毫秒）：严格模式到时限还没判定就先返回 200 并发出思考，
	// 正文继续缓存；正文缓存到时限仍未判定则放行。0 表示不限（判定前扣住整个思考过程）
	MaxHoldMS int `json:"max_hold_ms"`
	// MemoryMinutes 为记住被降级对话的分钟数（DOWNGRADE_MEMORY_MINUTES），0 表示不记录
	MemoryMinutes int `json:"memory_minutes"`
	// RejectStatus 为因降级拒绝时返回给客户端的 HTTP 状态码（DOWNGRADE_REJECT_STATUS）：
	// 400 按 Google 输入被内容策略拦截的格式返回（默认，客户端不会重试）；503 按服务暂时不可用返回，客户端与中转可以重试或切换渠道
	RejectStatus int `json:"reject_status"`
}

// 因降级拒绝时可选的 HTTP 状态码
const (
	DowngradeRejectBlocked     = 400
	DowngradeRejectUnavailable = 503
)

// DefaultDowngradeGuard 返回默认设置：开启、只拦截 gemini-3.1-pro-preview、严格模式（判定前扣住全部内容，被降级时返回 400），
// 判定窗口 2.5 秒（较长的窗口测速更稳）
func DefaultDowngradeGuard() DowngradeGuard {
	return DowngradeGuard{
		Enabled: true, Models: []string{"gemini-3.1-pro-preview"},
		SpeedThreshold: 190, MinTokens: 150, MinWindowMS: 2500,
		FuzzyLow: 160, FuzzyHigh: 220, CountTimeoutMS: 1500, MemoryMinutes: 30, MaxHoldMS: 0,
		RejectStatus: DowngradeRejectBlocked,
	}
}

// NormalizeDowngradeRejectStatus 把未设置（0，旧版配置或页面）归为默认的 400
func NormalizeDowngradeRejectStatus(status int) int {
	if status == 0 {
		return DowngradeRejectBlocked
	}
	return status
}

// Equal 判断两份设置是否一致
func (g DowngradeGuard) Equal(other DowngradeGuard) bool {
	return g.Enabled == other.Enabled && slices.Equal(g.Models, other.Models) &&
		g.SpeedThreshold == other.SpeedThreshold && g.MinTokens == other.MinTokens && g.MinWindowMS == other.MinWindowMS &&
		g.FuzzyLow == other.FuzzyLow && g.FuzzyHigh == other.FuzzyHigh && g.CountTimeoutMS == other.CountTimeoutMS &&
		g.FastMode == other.FastMode && g.MemoryMinutes == other.MemoryMinutes && g.MaxHoldMS == other.MaxHoldMS &&
		NormalizeDowngradeRejectStatus(g.RejectStatus) == NormalizeDowngradeRejectStatus(other.RejectStatus)
}

// Validate 校验设置；关闭时不检查数值（未设置该项的旧配置等同于关闭）
func (g DowngradeGuard) Validate() error {
	for _, check := range []func() error{
		g.validateRejectStatus, g.validateModels, g.validateSpeedThreshold, g.validateMinTokens, g.validateMinWindow,
		g.validateFuzzy, g.validateCountTimeout, g.validateMemory, g.validateMaxHold,
	} {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

// 以下逐项校验降级判定设置（Validate 与加载时的逐项改回默认值共用）；除拒绝返回码外，关闭降级判定时都不检查

func (g DowngradeGuard) validateRejectStatus() error {
	if status := NormalizeDowngradeRejectStatus(g.RejectStatus); status != DowngradeRejectBlocked && status != DowngradeRejectUnavailable {
		return fmt.Errorf("DOWNGRADE_REJECT_STATUS 必须是 400 或 503")
	}
	return nil
}

func (g DowngradeGuard) validateModels() error {
	if g.Enabled && len(g.Models) == 0 {
		return fmt.Errorf("开启降级判定时 DOWNGRADE_GUARD_MODELS 不能为空")
	}
	return nil
}

func (g DowngradeGuard) validateSpeedThreshold() error {
	if g.Enabled && g.SpeedThreshold <= 0 {
		return fmt.Errorf("DOWNGRADE_SPEED_THRESHOLD 必须是正数")
	}
	return nil
}

func (g DowngradeGuard) validateMinTokens() error {
	if g.Enabled && g.MinTokens <= 0 {
		return fmt.Errorf("DOWNGRADE_MIN_TOKENS 必须是正整数")
	}
	return nil
}

func (g DowngradeGuard) validateMinWindow() error {
	if g.Enabled && (g.MinWindowMS < 0 || g.MinWindowMS > 60000) {
		return fmt.Errorf("DOWNGRADE_MIN_WINDOW_MS 必须在 0 到 60000 之间")
	}
	return nil
}

func (g DowngradeGuard) validateFuzzy() error {
	if g.Enabled && (g.FuzzyLow <= 0 || g.FuzzyHigh < g.FuzzyLow) {
		return fmt.Errorf("DOWNGRADE_FUZZY_LOW 与 DOWNGRADE_FUZZY_HIGH 必须是正数，且下限不大于上限")
	}
	return nil
}

func (g DowngradeGuard) validateCountTimeout() error {
	if g.Enabled && (g.CountTimeoutMS < 0 || g.CountTimeoutMS > 30000) {
		return fmt.Errorf("DOWNGRADE_COUNT_TIMEOUT_MS 必须在 0 到 30000 之间")
	}
	return nil
}

func (g DowngradeGuard) validateMemory() error {
	if g.Enabled && g.MemoryMinutes < 0 {
		return fmt.Errorf("DOWNGRADE_MEMORY_MINUTES 必须是 0 或正整数")
	}
	return nil
}

func (g DowngradeGuard) validateMaxHold() error {
	if g.Enabled && (g.MaxHoldMS < 0 || g.MaxHoldMS > 600000) {
		return fmt.Errorf("DOWNGRADE_MAX_HOLD_MS 必须在 0 到 600000 之间")
	}
	return nil
}

// ParseModelList 把逗号或空白分隔的模型列表拆成去掉 models/ 前缀的名称，去重并保持顺序
func ParseModelList(value string) []string {
	var models []string
	separators := func(r rune) bool { return r == ',' || r == '，' || r == ' ' || r == '\n' || r == '\t' || r == '\r' }
	for _, item := range strings.FieldsFunc(value, separators) {
		name := strings.TrimPrefix(strings.TrimSpace(item), "models/")
		if name != "" && !slices.Contains(models, name) {
			models = append(models, name)
		}
	}
	return models
}

// NormalizeModelList 整理模型列表：去空白、去 models/ 前缀、去重
func NormalizeModelList(models []string) []string {
	return ParseModelList(strings.Join(models, ","))
}

// validateTierRuleModels 校验权益规则的模型列表（ULTRA_ONLY_MODELS、PAID_ONLY_MODELS）：与其他模型列表相同，另外不能写 long-、full- 开头的名称
// （long-、full- 是抗截断的前缀，协议层在到达账户池之前就去掉了，规则要写基础模型 ID）。带后缀的名称（-high 等）在这里认不出来，
// 运行时对照账户目录时提示（见 aistudio.TierRuleReport）
func validateTierRuleModels(key string, models []string) error {
	if err := validateModelList(key, models); err != nil {
		return err
	}
	for _, model := range models {
		lower := strings.ToLower(model)
		if strings.HasPrefix(lower, "long-") {
			return fmt.Errorf("%s 的模型 %s 无效：不能写 long- 开头的名称，请写基础模型 ID", key, model)
		}
		if strings.HasPrefix(lower, "full-") {
			return fmt.Errorf("%s 的模型 %s 无效：不能写 full- 开头的名称，请写基础模型 ID", key, model)
		}
	}
	return nil
}

// validateModelList 校验已整理的模型列表：每项非空、不含空白与分隔符、不重复（ParseModelList 与 NormalizeModelList 的结果总能通过）
func validateModelList(key string, models []string) error {
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model == "" || strings.ContainsAny(model, ", \t\r\n，") {
			return fmt.Errorf("%s 的模型 ID %q 无效：不能为空，也不能包含空白或逗号", key, model)
		}
		if _, exists := seen[model]; exists {
			return fmt.Errorf("%s 模型 %s 重复", key, model)
		}
		seen[model] = struct{}{}
	}
	return nil
}

func downgradeGuardOrDefault(value *DowngradeGuard) DowngradeGuard {
	if value == nil {
		return DefaultDowngradeGuard()
	}
	guard := *value
	guard.Models = NormalizeModelList(guard.Models)
	guard.RejectStatus = NormalizeDowngradeRejectStatus(guard.RejectStatus)
	return guard
}

func (g DowngradeGuard) envValues() map[string]string {
	return map[string]string{
		"DOWNGRADE_GUARD":            strconv.FormatBool(g.Enabled),
		"DOWNGRADE_GUARD_MODELS":     strings.Join(g.Models, ","),
		"DOWNGRADE_SPEED_THRESHOLD":  strconv.FormatFloat(g.SpeedThreshold, 'f', -1, 64),
		"DOWNGRADE_MIN_TOKENS":       strconv.Itoa(g.MinTokens),
		"DOWNGRADE_MIN_WINDOW_MS":    strconv.Itoa(g.MinWindowMS),
		"DOWNGRADE_FUZZY_LOW":        strconv.FormatFloat(g.FuzzyLow, 'f', -1, 64),
		"DOWNGRADE_FUZZY_HIGH":       strconv.FormatFloat(g.FuzzyHigh, 'f', -1, 64),
		"DOWNGRADE_COUNT_TIMEOUT_MS": strconv.Itoa(g.CountTimeoutMS),
		"DOWNGRADE_FAST_MODE":        strconv.FormatBool(g.FastMode),
		"DOWNGRADE_MEMORY_MINUTES":   strconv.Itoa(g.MemoryMinutes),
		"DOWNGRADE_MAX_HOLD_MS":      strconv.Itoa(g.MaxHoldMS),
		"DOWNGRADE_REJECT_STATUS":    strconv.Itoa(NormalizeDowngradeRejectStatus(g.RejectStatus)),
	}
}

// loadDowngradeGuard 从 env 读取降级判定设置；没有写的项沿用默认值，写法无效的项保持默认值并记入无效项
func loadDowngradeGuard(loader *envLoader, guard *DowngradeGuard) {
	envBool(loader, "DOWNGRADE_GUARD", &guard.Enabled)
	_ = loader.field("DOWNGRADE_GUARD_MODELS", false, func(value string) error {
		guard.Models = ParseModelList(value)
		return nil
	})
	envFloat(loader, "DOWNGRADE_SPEED_THRESHOLD", &guard.SpeedThreshold)
	envInt(loader, "DOWNGRADE_MIN_TOKENS", &guard.MinTokens)
	envInt(loader, "DOWNGRADE_MIN_WINDOW_MS", &guard.MinWindowMS)
	envFloat(loader, "DOWNGRADE_FUZZY_LOW", &guard.FuzzyLow)
	envFloat(loader, "DOWNGRADE_FUZZY_HIGH", &guard.FuzzyHigh)
	envInt(loader, "DOWNGRADE_COUNT_TIMEOUT_MS", &guard.CountTimeoutMS)
	envBool(loader, "DOWNGRADE_FAST_MODE", &guard.FastMode)
	envInt(loader, "DOWNGRADE_MEMORY_MINUTES", &guard.MemoryMinutes)
	envInt(loader, "DOWNGRADE_MAX_HOLD_MS", &guard.MaxHoldMS)
	envInt(loader, "DOWNGRADE_REJECT_STATUS", &guard.RejectStatus)
	guard.RejectStatus = NormalizeDowngradeRejectStatus(guard.RejectStatus)
}

// envBool、envInt、envFloat 读取键存在且非空的布尔值、整数与数字，写法无效时保持默认值并记入无效项（降级判定设置没有网络出口相关的键）

func envBool(loader *envLoader, key string, target *bool) {
	_ = loader.field(key, true, func(value string) error {
		parsed, err := strconv.ParseBool(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("%s 必须是 true 或 false", key)
		}
		*target = parsed
		return nil
	})
}

func envInt(loader *envLoader, key string, target *int) {
	_ = loader.field(key, true, func(value string) error {
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil {
			return fmt.Errorf("%s 必须是整数", key)
		}
		*target = parsed
		return nil
	})
}

func envFloat(loader *envLoader, key string, target *float64) {
	_ = loader.field(key, true, func(value string) error {
		parsed, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return fmt.Errorf("%s 必须是数字", key)
		}
		*target = parsed
		return nil
	})
}
