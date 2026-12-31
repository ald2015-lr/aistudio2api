package aistudio

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/mail"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/cluster"
	appconfig "github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/gofrs/flock"
)

const (
	accountConfigName = "account.json"
	storageStateName  = "storage-state.json"
	runtimeStateName  = "runtime-state.json"
	globalCooldownKey = "*"
	externalLeasePoll = 100 * time.Millisecond
	runtimeLockPoll   = 25 * time.Millisecond
	runtimeLockLimit  = 2 * time.Second
)

// AccountState 表示账户当前是否可调度
type AccountState string

const (
	// AccountReady 表示账户可以接收请求
	AccountReady AccountState = "ready"
	// AccountBusy 表示账户存在活动请求
	AccountBusy AccountState = "busy"
	// AccountCooldown 表示账户或模型处于冷却期
	AccountCooldown AccountState = "cooldown"
	// AccountAuthRequired 表示账户需要重新登录
	AccountAuthRequired AccountState = "auth_required"
	// AccountUnavailable 表示账户初始化或运行失败
	AccountUnavailable AccountState = "unavailable"
	// AccountDisabled 表示账户已停用
	AccountDisabled AccountState = "disabled"
)

var (
	// ErrInvalidArgument 表示请求参数在发送前已确定无效
	ErrInvalidArgument = errors.New("AI Studio 请求参数无效")
	// ErrModelNotFound 表示实时目录中不存在请求模型
	ErrModelNotFound = errors.New("AI Studio 实时目录中没有请求模型")
	// ErrNoEligibleAccount 表示号池中没有任何账户能处理请求的模型、方法、能力、通道或绑定资源，属于请求本身的原因，
	// 对外按 4xx 返回。号池一侧的暂时性原因（账户需要重新登录、已停用、被占用，号池为空或模型目录尚未加载）
	// 返回 AccountsNotReadyError，全部冷却返回 AllCoolingError；前者同样满足 errors.Is(err, ErrNoEligibleAccount)
	ErrNoEligibleAccount = errors.New("没有符合条件的 AI Studio 账户")
	// ErrAccountNotFound 表示稳定账户 ID 不存在
	ErrAccountNotFound = errors.New("账户不存在")
	// ErrAccountLeased 表示账户当前存在进程内或跨进程租约
	ErrAccountLeased = errors.New("账户正在使用")
	// ErrAccountCoolingDown 表示租约账户在请求发出前进入冷却
	ErrAccountCoolingDown = errors.New("账户已进入冷却")
	// ErrEmptyModelCatalog 表示 ListModels 返回空模型列表、账户已有非空目录而暂不覆盖（见 EmptyModelCatalogError）
	ErrEmptyModelCatalog = errors.New("ListModels 返回空模型列表")
	// ErrResourceNotFound 表示资源没有创建账户映射
	ErrResourceNotFound = errors.New("资源账户映射不存在")
	errAccountLeaseBusy = ErrAccountLeased
)

// AccountCoolingDownError 表示租约账户在请求发出前进入冷却（多半是同账号别的请求刚遇到额度 429）：这次请求没有发到上游。
// errors.Is(err, ErrAccountCoolingDown) 成立；对外与全部冷却一样按 429 返回，Retry-After 为拦下它的冷却的恢复时间。
// 拦下它的是需要验证账号的冷却（整户或单个模型，见 VerifyCooldownKind）时按 503 返回、不带重试时间：只能靠人工验证恢复，
// 30 天只是兜底上限（见 VerifyParked）
type AccountCoolingDownError struct {
	AccountID string
	ModelID   string
	// Until 与 Reason 为拦下请求的冷却（全局 * 与该通道该模型中恢复较晚的一个，见 accountCooldown）
	Until  time.Time
	Reason string
	// Pool 为请求限定的号池：发出前的检查在账户池里、不知道请求的号池，由生成路径在请求以它结束时补上（app 的 generateForModel），
	// 拦下它的是需要验证账号的冷却时 /ultra、/pro 的对外说明写明号池（与 Parked 的 AllCoolingError 相同）；没有补上时不限号池
	Pool PoolScope
}

func (e *AccountCoolingDownError) Error() string {
	// 冷却原因形如“分钟限额: <上游原文>”，文案只写冷却类型
	kind, _, _ := strings.Cut(e.Reason, ":")
	if kind = strings.TrimSpace(kind); kind != "" {
		kind += "，"
	}
	return fmt.Sprintf("%s（%s恢复时间 %s，请求没有发到上游）", ErrAccountCoolingDown.Error(), kind, e.Until.Local().Format(time.RFC3339))
}

// Is 让 errors.Is(err, ErrAccountCoolingDown) 成立：调用方按哨兵判断“发出前已冷却”
func (e *AccountCoolingDownError) Is(target error) bool {
	return target == ErrAccountCoolingDown
}

// VerifyParked 判断拦下请求的是需要验证账号的冷却（整户暂停或单个模型需要验证）
func (e *AccountCoolingDownError) VerifyParked() bool {
	return e != nil && VerifyCooldownKind(e.Reason) != ""
}

// RetryAt 返回拦下请求的冷却的恢复时间，供对外错误写 Retry-After；需要验证账号的冷却不给重试时间（零值）
func (e *AccountCoolingDownError) RetryAt() time.Time {
	if e.VerifyParked() {
		return time.Time{}
	}
	return e.Until
}

// HTTPStatus 返回发出前已冷却对应的公开状态码：与全部冷却一样按限流 429 返回；需要验证账号的冷却按 503（与 Parked 的全部冷却相同）
func (e *AccountCoolingDownError) HTTPStatus() int {
	if e.VerifyParked() {
		return http.StatusServiceUnavailable
	}
	return http.StatusTooManyRequests
}

// ErrorCode 返回 OpenAI 兼容的限流错误代码；需要验证账号的冷却为 model_unavailable
func (e *AccountCoolingDownError) ErrorCode() string {
	if e.VerifyParked() {
		return "model_unavailable"
	}
	return "rate_limit_exceeded"
}

// CooldownQueueLimit 为候选账户全部冷却时一个请求排队等冷却恢复的累计上限（覆盖分钟限额窗口）：最早恢复超过剩余的上限、
// 或晚于请求期限时不再排队，按 AllCoolingError 返回（按上游 Mag1cFall/AIStudio2API cd3d4ab、6d8ad7d 移植）
const CooldownQueueLimit = time.Minute

// AllCoolingError 表示请求的全部候选账户都在冷却且不会很快恢复。Parked 为冷却中的候选全部只被需要验证账号的冷却挡住
// （整户暂停或单个模型需要验证，见 AllCoolingErrorFor）：它们只能靠人工验证恢复，30 天只是兜底上限，按 503 返回、不带重试时间
// （原先按 429 返回、Retry-After 与 “Please try again in 2592000s” 长达 30 天）；有会自行恢复的候选时 Until 为其中最早的。
// Pool 为请求限定的号池（Parked 时 /ultra、/pro 的对外说明写明号池）
type AllCoolingError struct {
	ModelID string
	Until   time.Time
	Parked  bool
	Pool    PoolScope
}

func (e *AllCoolingError) Error() string {
	if e.Parked {
		return verifyParkedText(e.ModelID)
	}
	return fmt.Sprintf("模型 %s 的可用账户均在冷却，最早恢复时间 %s", e.ModelID, e.Until.Local().Format(time.RFC3339))
}

// RetryAt 返回最早恢复时间，供对外错误写 Retry-After；Parked 时为零值（不写 Retry-After）
func (e *AllCoolingError) RetryAt() time.Time {
	if e.Parked {
		return time.Time{}
	}
	return e.Until
}

// HTTPStatus 返回额度耗尽对应的公开状态码；Parked 时为 503
func (e *AllCoolingError) HTTPStatus() int {
	if e.Parked {
		return http.StatusServiceUnavailable
	}
	return http.StatusTooManyRequests
}

// ErrorCode 返回 OpenAI 兼容的额度错误代码；Parked 时为 model_unavailable
func (e *AllCoolingError) ErrorCode() string {
	if e.Parked {
		return "model_unavailable"
	}
	return "rate_limit_exceeded"
}

// CapacityBusyError 表示主用模型（PRIMARY_MODELS 或 ULTRA_PRIMARY_MODELS）的请求在排队上限（PRIMARY_QUEUE_WAIT 或
// ULTRA_PRIMARY_QUEUE_WAIT）内、其他模型的请求在其他模型排队上限（OTHER_QUEUE_WAIT）内没有等到空闲的账号或 Worker 槽位：
// 号池容量（峰值 Worker 数 × 单账户并发）低于当前并发时，请求不再排队到请求超时，立即按 429 返回并带 Retry-After，
// 由客户端稍后重试。只在等待原因是账号忙碌、没有空闲槽位、Worker 启动或扩容中时产生；候选全部冷却仍按 AllCoolingError 处理
type CapacityBusyError struct {
	ModelID string
	// Pool 为请求限定的号池；Ultra 号池与 Pro 号池的错误写明号池
	Pool PoolScope
	// Reason 为最后一次等待的原因（账号全部忙碌、没有空闲的 Worker 槽位等）
	Reason string
	// Waited 为计入排队上限的时间（整个请求共用一份预算：总耗时减去请求自己现场冷启动与候选冷却的等待；其他模型（OTHER_QUEUE_WAIT）
	// 另不含出口排队与不在选号里的时长，即取得租约后的尝试、失败处理与换号退避），Limit 为排队上限
	Waited time.Duration
	Limit  time.Duration
	// Elapsed 为请求从第一次选号起的总耗时（含失败的尝试、换号退避与现场冷启动），ColdStart 为其中请求自己现场冷启动的时长，
	// Expansion 为其中等这次选号发起的后台扩容的时长（同样延后截止时间，与现场冷启动分开写），
	// Attempt 为返回时是第几次尝试；为 0 的项不写进错误文案
	Elapsed   time.Duration
	ColdStart time.Duration
	Expansion time.Duration
	Attempt   int
	// Until 为建议客户端重试的时间，供对外错误写 Retry-After
	Until time.Time
	// Detail 为排队超限时的候选快照（模型、同条件队列、热空闲、热忙碌、备用、每分钟已满、最早恢复、驻留冷却等，以“ | 键=值”拼接），
	// 只写进内部请求进度的排队超限一句，不进 Error()：Error() 会进内部日志与用量账本，对外 429 的文案与 Retry-After 另由 API 层给出
	Detail string
}

func (e *CapacityBusyError) Error() string {
	pool := ""
	if labeledPool(e.Pool) {
		pool = e.Pool.Label() + "，"
	}
	detail := ""
	if e.Elapsed > 0 {
		detail = fmt.Sprintf("，总耗时 %s", roundBusyDuration(e.Elapsed))
		// 诊断脚本按“含现场冷启动 <时长>”取冷启动时长（到“、”或“）”为止）；等后台扩容另写一项，不算进现场冷启动
		var parts []string
		if e.ColdStart > 0 {
			parts = append(parts, "现场冷启动 "+roundBusyDuration(e.ColdStart).String())
		}
		if e.Expansion > 0 {
			parts = append(parts, "等后台扩容 "+roundBusyDuration(e.Expansion).String())
		}
		if len(parts) > 0 {
			detail += "（含" + strings.Join(parts, "、") + "）"
		}
	}
	if e.Attempt > 0 {
		detail += fmt.Sprintf("，第 %d 次尝试", e.Attempt)
	}
	if e.Reason == EgressBusyReason {
		// 只因出口令牌桶已满而排队超限：用独立首段，用户与诊断脚本能把它和号池容量不足区分开（见 egress_rate.go）
		return fmt.Sprintf("出口限速：模型 %s 所在出口每分钟请求已满，请稍后重试（%s已排队 %s，上限 %s%s）",
			e.ModelID, pool, roundBusyDuration(e.Waited), e.Limit, detail)
	}
	return fmt.Sprintf("号池繁忙：模型 %s 暂时没有空闲的账号或 Worker，请稍后重试（%s已排队 %s，上限 %s%s，最后等待原因：%s）",
		e.ModelID, pool, roundBusyDuration(e.Waited), e.Limit, detail, e.Reason)
}

// roundBusyDuration 为号池繁忙文案里的时长取整：1 秒以上到 0.1 秒，以下到毫秒
func roundBusyDuration(value time.Duration) time.Duration {
	if value >= time.Second {
		return value.Round(100 * time.Millisecond)
	}
	return value.Round(time.Millisecond)
}

// RetryAt 返回建议重试时间，供对外错误写 Retry-After
func (e *CapacityBusyError) RetryAt() time.Time {
	return e.Until
}

// HTTPStatus 返回号池繁忙对应的公开状态码：与全部冷却一样按限流 429 返回
func (e *CapacityBusyError) HTTPStatus() int {
	return http.StatusTooManyRequests
}

// ErrorCode 返回 OpenAI 兼容的限流错误代码
func (e *CapacityBusyError) ErrorCode() string {
	return "rate_limit_exceeded"
}

// QuotaFailKind 为额度不足立即返回的场景；零值为 Ultra 主用模型（原有行为，文案不变）
type QuotaFailKind uint8

const (
	// QuotaFailUltraPrimary 为 Ultra 主用模型（ULTRA_PRIMARY_MODELS）没有额度
	QuotaFailUltraPrimary QuotaFailKind = iota
	// QuotaFailSwitchLimit 为普通号池（及 /ultra 上的非主用模型）的生成请求额度失败已达换号上限、额度失败后没有已启动的 Worker
	// 或没有其他可换的账号，以及每请求换号硬上限
	QuotaFailSwitchLimit
	// QuotaFailEgress 为上游出口限流：限流类换号已达出口限流时的上限
	QuotaFailEgress
	// QuotaFailProbePause 为额度试探暂停中（app/quota_probe.go）：该号池该模型冷启动的账号接连每日额度用完，暂停期间需要冷启动的请求
	// 不再冷启动、立即返回（没有发往上游）
	QuotaFailProbePause
)

// QuotaReasonEgress 为 PrimaryQuotaError.Reason 里“账户所在出口判定为限流时限流类换号已达上限”的原因。Ultra 主用模型同样可能以它结束
// （Kind 仍是 QuotaFailUltraPrimary，文案不变），对外区分 429 原因时按 Kind 或 Reason 认出口限流
const QuotaReasonEgress = "上游出口限流"

// QuotaReasonProbePaused 为 PrimaryQuotaError.Reason 里“额度试探暂停中”的原因（Kind 为 QuotaFailProbePause）：按上游每日额度证据在本地拒绝，
// 没有为该请求冷启动
const QuotaReasonProbePaused = "额度试探暂停中"

// PrimaryQuotaError 表示生成请求因额度不足立即结束（场景见 Kind）：额度 429 的换号次数已达上限
// （每日类与限流类各有上限，见 QuotaHits、RateHits）、其余候选全部冷却、额度 429 后号池里没有已启动的 Worker（只剩要现场冷启动的备用账号），
// 或没有其他可换的账号。对外与全部冷却一样按 429 返回并带 Retry-After，由客户端稍后重试，不在号池里挨个换号、现场冷启动直到超时。
// Cause 为最后一次上游额度错误，只写进内部日志：刻意不实现 Unwrap，否则会被当成上游 RPCError（对外原文、没有 Retry-After）
// 或输入超限等错误处理。类型名沿用原名：对外映射、协议形状与 Retry-After 的处理都不变
type PrimaryQuotaError struct {
	ModelID string
	// Pool 为请求限定的号池
	Pool PoolScope
	// Reason 为结束的原因（额度失败已达换号上限、其余候选全部冷却、额度 429 后没有已启动的 Worker 等）
	Reason string
	// QuotaHits 为本请求遇到每日类额度失败的账号数（同一账号只计一次），RateHits 为限流类额度失败（分钟限额、限流）的次数，
	// Elapsed 为请求从第一次选号起的总耗时
	QuotaHits int
	RateHits  int
	Elapsed   time.Duration
	// Until 为建议客户端重试的时间，供对外错误写 Retry-After
	Until time.Time
	// Cause 为最后一次上游额度错误（可为空）
	Cause error
	// Kind 为结束的场景，零值为 Ultra 主用模型
	Kind QuotaFailKind
	// Accounts 为本请求尝试过的不同账号数（普通号池写进文案）
	Accounts int
	// Egress 为出口的脱敏标签，EgressLimit 为当时的出口限速（次/分钟，0 为不限或已停止限速），只在 Kind 为 QuotaFailEgress 时有值
	Egress      string
	EgressLimit int
	// EgressLimited 为最近一次限流类失败时账户所在出口判定为限流（RateHits 为 0 时为假）：那时的裸 429 算在出口上，不进号池级限流的统计
	EgressLimited bool
}

func (e *PrimaryQuotaError) Error() string {
	switch e.Kind {
	case QuotaFailSwitchLimit:
		return e.switchLimitError()
	case QuotaFailEgress:
		return e.egressError()
	case QuotaFailProbePause:
		return e.probePauseError()
	}
	pool := e.Pool.Label()
	if pool == "" {
		pool = "不限号池"
	}
	message := fmt.Sprintf("额度不足：%s的 Ultra 主用模型 %s 没有可用额度，立即返回（原因：%s，额度失败 %d 次",
		pool, e.ModelID, e.Reason, e.QuotaHits)
	if e.RateHits > 0 {
		message += fmt.Sprintf("，限流失败 %d 次", e.RateHits)
	}
	if e.Elapsed > 0 {
		message += fmt.Sprintf("，总耗时 %s", roundBusyDuration(e.Elapsed))
	}
	if !e.Until.IsZero() {
		message += "，建议重试时间 " + e.Until.Local().Format(time.RFC3339)
	}
	message += "）"
	if e.Cause != nil {
		message += "：" + e.Cause.Error()
	}
	return message
}

// switchLimitError 为普通号池额度失败已达换号上限的文案。不含“主用模型”（诊断脚本按“额度不足：”加“主用模型”识别 Ultra 主用模型），
// 上游原文（可能含 “You exceeded your current quota”）只在冒号之后的 Cause 里，对外文案另由 API 层给出
func (e *PrimaryQuotaError) switchLimitError() string {
	message := fmt.Sprintf("额度不足：%s模型 %s 换号重试已达上限，立即返回（原因：%s，额度失败 %d 次，限流失败 %d 次",
		quotaPoolPrefix(e.Pool), e.ModelID, e.Reason, e.QuotaHits, e.RateHits)
	return message + e.quotaErrorTail()
}

// egressError 为上游出口限流、限流类换号已达出口限流时的上限的文案；限速为 0 时写“限速已停止”
func (e *PrimaryQuotaError) egressError() string {
	limit := "限速已停止"
	if e.EgressLimit > 0 {
		limit = fmt.Sprintf("限速 %d 次/分钟", e.EgressLimit)
	}
	message := fmt.Sprintf("上游限流：%s模型 %s 所在出口 %s 正在限流，立即返回（%s，限流失败 %d 次",
		quotaPoolPrefix(e.Pool), e.ModelID, e.Egress, limit, e.RateHits)
	return message + e.quotaErrorTail()
}

// probePauseError 为额度试探暂停中的文案：首段“额度不足：”与其他额度文案相同，不含“换号重试已达上限”与“主用模型”（诊断脚本按
// “额度试探暂停中”另归一类）；上游原文只在冒号之后的 Cause 里，对外文案另由 API 层给出
func (e *PrimaryQuotaError) probePauseError() string {
	message := fmt.Sprintf("额度不足：%s模型 %s 额度试探暂停中（冷启动的账号接连每日额度用完），不再冷启动、立即返回（额度失败 %d 次，限流失败 %d 次",
		quotaPoolPrefix(e.Pool), e.ModelID, e.QuotaHits, e.RateHits)
	return message + e.quotaErrorTail()
}

// quotaErrorTail 为几条新文案共用的结尾：尝试账号数、总耗时、建议重试时间（为 0 的项不写）与最后一次上游错误
func (e *PrimaryQuotaError) quotaErrorTail() string {
	message := ""
	if e.Accounts > 0 {
		message += fmt.Sprintf("，尝试账号 %d 个", e.Accounts)
	}
	if e.Elapsed > 0 {
		message += fmt.Sprintf("，总耗时 %s", roundBusyDuration(e.Elapsed))
	}
	if !e.Until.IsZero() {
		message += "，建议重试时间 " + e.Until.Local().Format(time.RFC3339)
	}
	message += "）"
	if e.Cause != nil {
		message += "：" + e.Cause.Error()
	}
	return message
}

// quotaPoolPrefix 为额度文案里模型前的号池：号池名加“的”，不限号池为空
func quotaPoolPrefix(pool PoolScope) string {
	if label := pool.Label(); label != "" {
		return label + "的"
	}
	return ""
}

// RetryAt 返回建议重试时间，供对外错误写 Retry-After
func (e *PrimaryQuotaError) RetryAt() time.Time {
	return e.Until
}

// HTTPStatus 返回额度不足对应的公开状态码：与全部冷却一样按限流 429 返回
func (e *PrimaryQuotaError) HTTPStatus() int {
	return http.StatusTooManyRequests
}

// ErrorCode 返回 OpenAI 兼容的限流错误代码
func (e *PrimaryQuotaError) ErrorCode() string {
	return "rate_limit_exceeded"
}

// AccountsNotReadyError 表示号池暂时无法调度请求：支持请求的账户都需要重新登录、不可用、已停用或被其他进程占用，
// 或者号池为空、模型目录尚未加载、候选账户在调度期间被移除。这些是号池一侧的原因，对外按 503 返回，
// 不能让客户端当成自己的请求错误
type AccountsNotReadyError struct {
	Reasons []string
	// Cause 为触发该错误的内部原因（如账户 runtime 被其他进程占用），可为空
	Cause error
	// Pool 为请求限定的号池；Ultra 号池与 Pro 号池的错误原因前写明号池（普通号池的措辞与不分号池时相同）
	Pool PoolScope
}

// labeledPool 判断号池错误文案是否写明号池：只写 Ultra 与 Pro 号池，普通路径（普通号池、不限号池、普通号池与 Ultra 号池）的措辞与不分号池时相同
func labeledPool(scope PoolScope) bool {
	return scope == PoolScopeUltra || scope == PoolScopePro
}

func (e *AccountsNotReadyError) Error() string {
	message := ErrNoEligibleAccount.Error() + "："
	if labeledPool(e.Pool) {
		message += e.Pool.Label() + "："
	}
	message += strings.Join(e.Reasons, "；")
	if e.Cause != nil {
		message += ": " + e.Cause.Error()
	}
	return message
}

// Unwrap 同时保留无账户哨兵与内部原因，调用方仍可用 errors.Is(err, ErrNoEligibleAccount) 判断“没有可用账户”
func (e *AccountsNotReadyError) Unwrap() []error {
	if e.Cause == nil {
		return []error{ErrNoEligibleAccount}
	}
	return []error{ErrNoEligibleAccount, e.Cause}
}

// HTTPStatus 返回号池暂时不可调度对应的公开状态码
func (e *AccountsNotReadyError) HTTPStatus() int {
	return http.StatusServiceUnavailable
}

// ErrorCode 返回 OpenAI 兼容的账户不可用错误代码
func (e *AccountsNotReadyError) ErrorCode() string {
	return "account_unavailable"
}

// PoolNotReady 返回号池一侧暂时无法调度的无账户错误
func PoolNotReady(reason string, cause error) *AccountsNotReadyError {
	return &AccountsNotReadyError{Reasons: []string{reason}, Cause: cause}
}

// PoolNotReadyIn 返回限定号池的请求暂时无法调度的无账户错误：请求路径上号池已知时使用，/ultra 与 /pro 请求的错误写明号池
func PoolNotReadyIn(scope PoolScope, reason string, cause error) *AccountsNotReadyError {
	notReady := PoolNotReady(reason, cause)
	notReady.Pool = scope
	return notReady
}

const (
	// poolMissingReason 为账户池未初始化时的原因
	poolMissingReason = "账户池未初始化"
	// leaseReplacedReason 为候选账户在调度期间被移除或替换时的原因
	leaseReplacedReason = "候选账户在调度期间被移除或替换"
	// emptyPoolReason 为账户池中没有任何账户时的原因
	emptyPoolReason = "账户池中没有账户"
	// emptyUltraPoolReason 为 Ultra 号池中没有任何账户时的原因
	emptyUltraPoolReason = "没有权益为 Ultra 的账户"
	// emptyNormalPoolReason 为账户都是 Ultra 账户、独占模式下普通路径没有可用账户时的原因
	emptyNormalPoolReason = "账户都是 Ultra 账户，ULTRA_EXCLUSIVE=true 时只服务 /ultra 前缀的请求"
	// emptyUltraPoolWithProReason 为 ULTRA_INCLUDE_PRO=true 时 Ultra 号池中没有任何账户的原因：开关关闭时仍用 emptyUltraPoolReason，
	// 现有客户端与测试可能按原文判断
	emptyUltraPoolWithProReason = "没有权益为 Ultra 或 Pro 的账户"
	// emptyNormalPoolWithProReason 为 ULTRA_INCLUDE_PRO=true 时账户都属于 Ultra 号池、独占模式下普通路径没有可用账户的原因
	emptyNormalPoolWithProReason = "账户都属于 Ultra 号池（权益为 Ultra，或 ULTRA_INCLUDE_PRO=true 时的 Pro），ULTRA_EXCLUSIVE=true 时只服务 /ultra 前缀的请求"
	// emptyProPoolReason 为 PRO_POOL=true 时 Pro 号池中没有任何账户的原因
	emptyProPoolReason = "没有权益为 Pro 的账户"
	// proPoolDisabledReason 为 PRO_POOL=false 时 Pro 号池的选择（开关关闭前进入、仍在进行的 /pro 请求）没有账户的原因；
	// 新的 /pro 请求由 api 层按 404 返回，不会走到选号
	proPoolDisabledReason = "PRO_POOL=false，Pro 号池未启用"
	// emptyNormalPoolProReason 为 PRO_POOL=true 时账户都属于 Pro 或 Ultra 号池、独占模式下普通路径没有可用账户的原因
	// （有 Pro 账户时才用；只有 Ultra 账户时仍用 emptyNormalPoolReason）
	emptyNormalPoolProReason = "账户都属于 Pro 或 Ultra 号池（PRO_POOL=true 时 Pro 只服务 /pro；ULTRA_EXCLUSIVE=true 时 Ultra 只服务 /ultra）"
	// emptyNormalUltraPoolReason 为 PRO_POOL=true、ULTRA_EXCLUSIVE=false 时账户都是 Pro 账户、普通路径没有可用账户的原因
	emptyNormalUltraPoolReason = "账户都是 Pro 账户，PRO_POOL=true 时只服务 /pro 前缀的请求"
)

// accountStateLabels 为不可调度账户状态的中文说明
var accountStateLabels = map[AccountState]string{
	AccountAuthRequired: "需要重新登录",
	AccountUnavailable:  "不可用",
	AccountDisabled:     "已停用",
	AccountOrgDisabled:  "所属组织已停用 AI Studio",
	AccountProxyPaused:  "IP 池端口暂停使用",
}

// AccountConfig 表示账户目录中的固定最小配置
type AccountConfig struct {
	Label    string `json:"label"`
	Enabled  bool   `json:"enabled"`
	Proxy    string `json:"proxy"`
	Locale   string `json:"locale"`
	Timezone string `json:"timezone"`
}

// ResourceBinding 记录上游资源的创建账户
type ResourceBinding struct {
	Kind      string                 `json:"kind,omitempty"`
	Name      string                 `json:"name,omitempty"`
	MIME      string                 `json:"mime,omitempty"`
	Size      int64                  `json:"size,omitempty"`
	Purpose   string                 `json:"purpose,omitempty"`
	CreatedAt time.Time              `json:"created_at"`
	Video     *VideoResourceMetadata `json:"video,omitempty"`
}

// VideoResourceMetadata 保存 OpenAI 视频对象的持久字段
type VideoResourceMetadata struct {
	Model   string `json:"model"`
	Seconds string `json:"seconds"`
	Size    string `json:"size"`
}

type accountRuntimeState struct {
	Cooldowns          map[string]CooldownState   `json:"cooldowns,omitempty"`
	Resources          map[string]ResourceBinding `json:"resources,omitempty"`
	ModelAccess        map[string]ModelAccess     `json:"model_access,omitempty"`
	BenefitTier        BenefitTier                `json:"benefit_tier,omitempty"`
	CatalogFingerprint string                     `json:"catalog_fingerprint,omitempty"`
	// PlanLimits 为试用档记录（订阅不含此模型，见 plan_limits.go），键与冷却键相同；PlanClearedAt 为最近一次清除试用档记录的时间
	// （之后迟到的 403 不写，启动播种不把清掉的种回）。旧版本读到会忽略，改写文件时丢掉
	PlanLimits    map[string]PlanLimit `json:"plan_limits,omitempty"`
	PlanClearedAt time.Time            `json:"plan_cleared_at,omitzero"`
}

// ModelAccessState 表示账户对单个模型的实测调用资格
type ModelAccessState string

const (
	// ModelAccessVerified 表示账户已成功调用模型
	ModelAccessVerified ModelAccessState = "verified"
)

// ModelAccess 保存账户模型资格的实测结果
type ModelAccess struct {
	State     ModelAccessState `json:"state"`
	CheckedAt time.Time        `json:"checked_at"`
	Reason    string           `json:"reason,omitempty"`
}

// Account 表示一个稳定目录对应的 AI Studio 账户
type Account struct {
	ID                string        `json:"id"`
	Directory         string        `json:"-"`
	ConfigPath        string        `json:"-"`
	StoragePath       string        `json:"-"`
	RuntimePath       string        `json:"-"`
	Config            AccountConfig `json:"config"`
	StorageState      StorageState  `json:"-"`
	Models            []Model       `json:"models,omitempty"` // Playground 目录：按内容共用的只读切片（见 catalog_intern.go），只整体替换，不得原地修改
	BenefitTier       BenefitTier   `json:"benefit_tier"`
	State             AccountState  `json:"state"`
	LastUsed          time.Time     `json:"last_used,omitempty"`
	runtime           accountRuntimeState
	active            int
	exclusive         bool
	exclusiveWaiters  int
	authRefreshers    int
	openingWaiters    int // 正在等待同账户 Worker 启动结束的普通租约数（见 AccountLease.BeginOpeningWait），受账户池 mu 保护
	leaseLock         *flock.Flock
	leasePath         string
	storageMu         sync.Mutex
	runtimeMu         sync.Mutex
	persistenceLocked bool
	// deferredStorage 为只有轮换 Cookie 变化、还没写盘的认证状态（见 cookie_write.go），受 storageMu 保护
	deferredStorage *deferredStorage
	// storageSynced 为本服务最近一次读入（载入账户）或写入认证文件之后文件的修改时间、大小与内容指纹（见 StorageFileSynced、
	// StorageFileOwned）：目录扫描据此区分本服务自己读入或写入的文件与外部重新上传的文件
	storageSynced atomic.Pointer[syncedStorage]
	// storageLoaded 为本服务最近一次从外部读入的认证文件（载入账户，或目录扫描载入的重新上传，见 SaveLoadedStorageState）原始内容的指纹，
	// 本服务之后自己写回认证文件也不变（见 StorageFileKnown）
	storageLoaded atomic.Pointer[StorageDigest]
	// storageFrozen 为认证文件不再写入（生成服务关闭、写出停服记录之前置位，见 cookie_write.go 的 FreezeStorageWrites）：在 p.mu 内置位，
	// 写入路径在 storageMu 内读取
	storageFrozen         atomic.Bool
	authGeneration        uint64
	authCheckedAt         time.Time
	modelAccessGeneration uint64
	stateMessage          string
	initializedAt         time.Time
	// buildModels 为 Build 目录，nil 表示还没有同步过：按内容共用的只读切片（见 catalog_intern.go），只整体替换，不得原地修改；
	// 受账户池 mu 保护
	buildModels []Model
	// buildPaused 为该账户的 Build 生成暂停（官网对它返回 PROXY_GENERATION_DISABLED，见 build_pause.go），受账户池 mu 保护
	buildPaused bool
	// deviceBound 缓存认证扩展里有没有 Chrome 续签材料的判断（见 deviceBoundLocked），受账户池 mu 保护
	deviceBound deviceBoundMemo
	// pendingAccess 为推迟写盘的模型资格成功时间（作用域 → 最晚的租约时间，含账号全局 *），pendingAccessGeneration 为记下时的
	// 目录代际（见 model_access_deferral.go）；受账户池 mu 保护
	pendingAccess           map[string]time.Time
	pendingAccessGeneration uint64
	// emptyCatalogs 与 emptyCatalogSince 为 ListModels 连续返回空列表的次数与第一次为空的时间（见 noteCatalogListing），
	// 由目录写盘缓存保存并在恢复时带回；受账户池 mu 保护
	emptyCatalogs     int
	emptyCatalogSince time.Time
	// lastReleased 为最近一次普通租约全部释放（active 归零）的时间，受账户池 mu 保护。LastUsed 只在取得租约时写，
	// 长流结束时它还停在流开始的时刻；空闲回收与淘汰选号按两者中较晚的一个判断空闲（见 lastActivityLocked），状态页的 last_used 不变
	lastReleased time.Time
	// modelIndex 按模型 ID 与别名索引 Models（取第一个匹配的位置）；buildGenerates 为 Build 目录中可生成的模型 ID。
	// 目录切片被整体替换时按切片身份判断并重建；均受账户池 mu 保护
	modelIndex          map[string]int
	modelIndexSource    []Model
	buildGenerates      map[string]struct{}
	buildGenerateSource []Model
	// position 为账户在账户池 accounts 中的下标，候选索引按它存放成员状态，账户增删后由索引重建时重新赋值。
	// 以下目录派生缓存（预热模型、可生成模型数、排序后的模型 ID、目录内容键）按目录切片身份与权益判断是否重算。
	// 均受账户池 mu 保护
	position           int
	bootstrapModels    []string
	bootstrapSource    []Model
	bootstrapTier      BenefitTier
	warmCoverage       int
	warmCoverageSource []Model
	warmCoverageTier   BenefitTier
	// warmCoverageRules 为计算 warmCoverage 时账户池权益规则的版本（tierRulesVersion）
	warmCoverageRules  uint64
	statusModels       []string
	statusModelsSource []Model
	catalogKey         uint64
	catalogKeySource   []Model
	// buildKey 为 Build 目录的内容键（见 accountBuildKeyLocked），buildKeySource 为计算它时的 Build 目录切片
	buildKey       uint64
	buildKeySource []Model
	// tierMasks 为 Playground 目录里受权益规则限制的模型（按模型 ID）允许的权益，没有受限的模型时为 nil；tierMasksSource 与
	// tierMasksRules 为计算它时的目录切片与规则版本（见 accountTierMasksLocked）
	tierMasks       map[string]tierMask
	tierMasksSource []Model
	tierMasksRules  uint64
	// draining 为排空中（见 SetDraining）：不固定账户的选号不再给它新租约，分类时按忙碌处理；
	// 指定账户与文件绑定的请求照常使用。只影响调度，不改变对外状态、Activity 与预热概况。受账户池 mu 保护
	draining bool
	// rate 为最近一个窗口的生成请求记录（每账号每分钟限速，见 rate_limit.go），第一次取得生成租约时创建；受账户池 mu 保护
	rate *accountRate
	// egress 为账户所在的出口通道（按出口键与 Ultra 成员关系，见 egress_rate.go）；不在号池中时为 nil。受账户池 mu 保护
	egress *egressRate
	// longOutputs 为服务 long- 自动续写请求、还没释放的租约数（见 MarkLongOutput）：排空超时与后台关闭失败 Worker 的等待上限
	// 按续写的绝对总时长上限计算。受账户池 mu 保护
	longOutputs int
	// rateStrikes 为连续裸限流 429 的冷却档位（见 rate_strike.go），只在内存中（重启后从第一档起，冷却本身照常落盘）；受账户池 mu 保护
	rateStrikes map[rateStrikeKey]rateStrike
	// proxyBinding 为 IP 池推送的出口（原子替换，见 proxy_binding.go）：装配前由 SetProxyBinding 直接写，进入账户池后只经
	// AccountPool.SetProxyBindings / UpdateProxyBindings 在 p.mu 内写；nil 表示没有绑定
	proxyBinding atomic.Pointer[ProxyBinding]
	// orgDisabled 为账号所属组织停用了 AI Studio（或服务受限、年龄要求、Workspace 未开放）的标记，orgDisabledKind 为原因种类，
	// orgDisabledReason 为它的说明（见 org_disabled.go）：对外状态与调度按 schedulingState 读取，底层状态 State 照常写入、
	// 不被覆盖；受账户池 mu 保护
	orgDisabled       bool
	orgDisabledKind   Restriction
	orgDisabledReason string
	// authHold 非空表示 app 层按持久记录认定账户需要重新登录（浏览器证据，见 app/auth_required.go），值为显示的原因：
	// 启用账户的状态推导（启用、目录恢复）一律得出需要登录，租约路径确认有效（markAuthenticationLocked 的 required=false）也不放开；
	// 只由 app 的显式事件（SetAuthHold、ReleaseAuthRequired）与管理员级的就绪操作（setAccountState 写就绪）撤下。受账户池 mu 保护
	authHold string
	// transition 为管理页启停账户之后的后台收尾阶段（见 SetTransition），受账户池 mu 保护
	transition AccountTransition
	// planProbes 为正在复查的试用档记录格与占着它的租约（复查单飞，见 plan_limits.go）；warmCoveragePlan 为计算 warmCoverage 时
	// 账户池试用档状态的版本。均受账户池 mu 保护
	planProbes       map[string]*AccountLease
	warmCoveragePlan uint64
}

// AccountStatus 表示管理界面使用的脱敏账户状态
type AccountStatus struct {
	ID          string       `json:"id"`
	Label       string       `json:"label"`
	State       AccountState `json:"state"`
	Enabled     bool         `json:"enabled"`
	Proxy       string       `json:"proxy"`
	Locale      string       `json:"locale"`
	Timezone    string       `json:"timezone"`
	Models      []string     `json:"models"`
	BenefitTier string       `json:"benefit_tier"`
	// BenefitTierKnown 表示账户权益已经从官网读取过（运行态里有目录指纹）；尚未读取的账户按 Free 显示，属于普通号池
	BenefitTierKnown bool `json:"benefit_tier_known"`
	// Pool 为账户当前所属的号池（成员关系，随 PRO_POOL 与 ULTRA_INCLUDE_PRO 变化）：ultra、pro 或 normal；BenefitTier 始终是真实权益
	Pool      string                   `json:"pool"`
	Cooldowns map[string]CooldownState `json:"-"`
	LastUsed  *time.Time               `json:"last_used,omitempty"`
	Message   string                   `json:"message,omitempty"`
	// ProxySlot 为账户没有自己的代理时 IP 池给它的端口号或会话号，ProxySlotActive 表示有浏览器正在用它；
	// 状态缓存与账户列表事件不随 Worker 启停刷新，只作兜底，实时端口看状态接口的 proxy_pool.assignments
	ProxySlot       string `json:"proxy_slot,omitempty"`
	ProxySlotActive bool   `json:"proxy_slot_active,omitempty"`
	// OrgDisabled 表示账户带着组织停用的标记（见 org_disabled.go），不区分是否启用：停用账户的 State 仍为 disabled，
	// 管理页靠它看出停用账户所属组织停用了 AI Studio
	OrgDisabled bool `json:"org_disabled,omitempty"`
	// Restriction 为 OrgDisabled 时的原因种类：org_disabled（组织停用）、service_restricted（Google 限制了该账号）、
	// age_requirement（年龄或使用资格）、workspace_disabled（Workspace 没有开放 AI Studio），没有标记时为空（见 org_disabled.go）
	Restriction Restriction `json:"restriction,omitempty"`
	// Transition 为管理页启停账户之后的后台收尾阶段（draining、closing、syncing，见 SetTransition），没有收尾时为空；
	// ActiveRequests 为账户上进行中的普通租约数，只在有收尾阶段时填写（停用后等它们结束）。独占操作（登录、验证、目录同步、
	// 收尾等着的 Worker 启动等）不计入：draining 而 ActiveRequests 为 0 表示还在等这些操作结束；没有要等的、正在关闭 Worker 时为 closing
	Transition     AccountTransition `json:"transition,omitempty"`
	ActiveRequests int               `json:"active_requests,omitempty"`
	// DeviceBoundSession 表示认证状态带设备绑定会话的 Cookie（DeviceBoundCookie），ChromeRenewal 表示认证扩展里保存了 Chrome OAuth
	// 续签材料（见 Account.deviceBoundLocked，按认证扩展缓存在账户上）。复制出来的认证文件是否约 2 小时失效还要看本平台能否原地续签，
	// 由调用方判断（见 app/device_bound.go）
	DeviceBoundSession bool `json:"-"`
	ChromeRenewal      bool `json:"-"`
	// PlanClass 为 Pro、Ultra 账户的试用档分类（paid、trial、unconfirmed，Free、Plus 为空），PlanEvidence 为分类的依据（认出方式），
	// PlanLimits 为账户的试用档记录（订阅不含此模型，各权益都有）。见 plan_status.go；TRIAL_PLAN_MODE=off 时照样填写
	PlanClass    PlanClass         `json:"plan_class,omitempty"`
	PlanEvidence *PlanEvidence     `json:"plan_evidence,omitempty"`
	PlanLimits   []PlanLimitStatus `json:"plan_limits,omitempty"`
}

// AccountSelection 描述账户调度所需的能力或粘性条件
type AccountSelection struct {
	ModelID           string
	ModelAccessScope  string
	Method            string
	Capability        string
	AccountID         string
	ResourceID        string
	AllowedAccountIDs []string
	// ExcludedAccountIDs 为不能使用的账户，换号重试时排除已尝试过的账户（通常只有几个）。与 AllowedAccountIDs 不同，
	// 只有排除列表时仍按候选索引分类与选号，只跳过这些账户的下标，不为整个号池建允许集合；
	// 排除列表不进候选集的键，也不进调度等待队列的键（见 app/dispatch.go），换号重试的请求与同模型的请求同队排队
	ExcludedAccountIDs []string
	PlaygroundOnly     bool
	// BuildOnly 只使用 Build 通道（Playground 对输入长度另有上限时改走 Build）
	BuildOnly bool
	// PlaygroundFirst 只用 Playground 通道选号（降级判定：该通道每块都带累计正文数，判定最准）；
	// 没有可用的 Playground 账号时由调用方去掉该标记重新选号，退回其他通道
	PlaygroundFirst bool
	// PreferPlayground 只调整候选顺序，不限定通道：每个账户先 Playground 后其他通道，轮询只在账户之间进行
	// （流式优先 Playground 的请求改为不限通道选号时使用：两个通道共用账户并发，账户空闲时它的 Playground 同样空闲）
	PreferPlayground bool
	// Pool 为可以使用的号池；不限号池时由 AcquireFor 等入口取 context 中请求的号池（见 PoolScope）
	Pool PoolScope
	// EgressPriority 为主用模型的生成选号：出口令牌桶受限时优先取得令牌（见 egress_rate.go）。
	// 只影响出口准入，不进候选集的键（selectionKeyOf），也不进调度等待队列的键（见 app/dispatch.go）
	EgressPriority bool
	// BuildProbe 为 Build 生成暂停期间仍按 Build 可用选号（见 build_pause.go）：暂停后定期放行的试探请求，
	// 以及只看目录、不看暂停的判断（模型列表）
	BuildProbe bool
}

const preferredBootstrapModelID = "gemini-flash-latest"

// DefaultBootstrapModel 为账户没有可初始化的模型目录时用的 WAA 初始化模型（即首选的初始化模型）：只给 app 的后台登录复核用
// （需要登录的账户不进目录同步，补不上目录；复核只判定登录，页面停在 Google 登录或确认身份页在核对初始化模型之前就已判定）
const DefaultBootstrapModel = preferredBootstrapModelID

// ModelAccessKey 返回关联真实目录模型的独立资格键
func ModelAccessKey(scope string, modelID string) string {
	scope = strings.TrimSpace(scope)
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if scope == "" || modelID == "" {
		return modelID
	}
	return scope + ":" + modelID
}

// AccountCandidateGroups 表示 warm 与 standby 账户的实时可调度状态
type AccountCandidateGroups struct {
	WarmReady        []string
	WarmAvailable    []string
	WarmBusy         []string
	StandbyReady     []string
	StandbyBusy      []string
	EarliestCooldown time.Time
	Eligible         bool
	// RateLimited 为因每分钟请求已满（ACCOUNT_RPM_LIMIT）而按忙碌分组的候选数，冷却中与被排除的不算；WarmRateLimited 为其中的热账户数
	RateLimited     int
	WarmRateLimited int
	// EgressLimited 为因所在出口通道的令牌桶已满而按忙碌分组的候选数，WarmEgressLimited 为其中的热账户数
	EgressLimited     int
	WarmEgressLimited int
}

// AccountCandidateState 表示账户候选的实时调度指标
type AccountCandidateState struct {
	ModelAccess   ModelAccessState
	Active        int
	AvailableSlot int
}

// AccountStore 从一个或多个账户文件或目录加载账户
type AccountStore struct {
	paths []string
}

// AccountPool 在账户之间执行能力与并发槽位调度
type AccountPool struct {
	mu                    timedMutex
	accounts              []*Account
	byID                  map[string]*Account
	resources             map[string]string
	perAccountConcurrency int
	routingStrategy       string
	lastPicked            map[string]string
	lastPickedChannel     map[string]Channel
	channels              []Channel
	// channelsNoBuild 为 channels 去掉 Build 后的顺序（Build 生成全局暂停时的生成通道），buildPaused 为 Build 生成全局暂停
	// （见 build_pause.go）；均受 mu 保护
	channelsNoBuild []Channel
	buildPaused     bool
	changed         chan struct{}
	// selectionRefreshAt 记录各模型最近一次从磁盘刷新运行态的时间，用于限频
	selectionRefreshMu sync.Mutex
	selectionRefreshAt map[string]time.Time
	// noCandidateReports 为生成选号没有候选时的核对结果缓存（见 no_serving.go），受 mu 保护
	noCandidateReports map[string]noCandidateCacheEntry
	// catalogVersion 在账户增删或 Playground 目录变化时递增；playgroundIndex 是按模型 ID 与别名
	// 建立的 Playground 目录索引（取账户顺序中第一个匹配的模型），版本变化时才重建。均受 mu 保护
	catalogVersion         uint64
	playgroundIndex        map[string]Model
	playgroundIndexVersion uint64
	playgroundIndexBuiltAt time.Time
	// accountsVersion 在账户增删时递增；sortedIndices 为按账户 ID 排序的 accounts 下标，版本变化时才重建
	accountsVersion      uint64
	sortedIndices        []int
	sortedIndicesVersion uint64
	// sched 为候选索引（见 scheduling_index.go），nil 表示下次调度时重建；eligibilityVersion 在影响"号池内哪些账户
	// 支持哪些模型"的变化时递增（账户增删、目录或权益变化、启用状态、Build 目录、上游通道、号池划分规则），按版本缓存的目录汇总、
	// 别名解析与模型通道（见 pool_catalog_cache.go）在版本变化后重建；partitionMembers 为当前属于普通分区以外（Ultra、Pro）的账户
	// 与所属分区（见 poolOfTier）。statusCache 为账户多时缓存的状态列表
	sched              *schedulingIndex
	eligibilityVersion uint64
	catalogSummaries   map[PoolScope]*catalogSummary
	canonicalIndexes   map[PoolScope]*canonicalIndex
	modelChannelsMemos map[PoolScope]*modelChannelsMemo
	// buildModelIDs 为全部账户 Build 目录中出现过的模型 ID（不分号池，见 buildModelIDsLocked），版本为 buildModelIDsVersion
	buildModelIDs        map[string]struct{}
	buildModelIDsVersion uint64
	partitionMembers     map[string]PoolScope
	// rules 为号池划分规则（ULTRA_INCLUDE_PRO、PRO_POOL 与预先算好的表，见 poolRules）；受 mu 保护
	rules poolRules
	// proPoolLive 为 rules.proPool 的无锁副本（见 ProPool），只在 setPoolRulesLocked 内与成员一同写
	proPoolLive atomic.Bool
	// extraRules 为补充池规则（见 extra_pool.go），受 mu 保护；extraLive 为它的无锁副本（见 ExtraPoolLive），与 extraRules 一同写
	extraRules ExtraPoolRules
	extraLive  atomic.Pointer[ExtraPoolRules]
	// membersSnapshot 为 PartitionMembers 返回的只读副本，nil 表示成员变化后尚未重建；受 mu 保护
	membersSnapshot PartitionSet
	// tierRules 为 ULTRA_ONLY_MODELS 与 PAID_ONLY_MODELS 的权益规则（见 tier_rules.go），tierReport 为按 eligibilityVersion 缓存的
	// 规则与目录对照；均受 mu 保护
	tierRules  modelTierRules
	tierReport *tierRuleReportCache
	// tierRulesVersion 在权益规则每次实际变化时加一（账户上按它缓存的派生值据此作废，见 accountWarmCoverageLocked）；受 mu 保护
	tierRulesVersion uint64
	// tierMasksByCatalog 按目录内容键共享各账户的 tierMasks（同一份目录只算一次，见 accountTierMasksLocked），
	// tierMasksByCatalogRules 为计算时的规则版本；均受 mu 保护
	tierMasksByCatalog      map[uint64]map[string]tierMask
	tierMasksByCatalogRules uint64
	// catalogInterns 为按内容共用的目录切片（见 catalog_intern.go），受它自己的 mu 保护
	catalogInterns catalogInterns
	// poolRuleVersion 在号池划分规则（PRO_POOL、ULTRA_INCLUDE_PRO、权益规则）每次实际切换时加一，无锁读取，供 app 层按版本作废派生缓存
	poolRuleVersion atomic.Uint64
	statusCache     []AccountStatus
	statusCacheAt   time.Time
	// background 记录后台运行态写入（见 pool_background.go），WaitBackground 等待它们结束
	background backgroundWrites
	// accountRateLimit 为单账户每分钟生成请求上限（ACCOUNT_RPM_LIMIT，0 关闭，构造时为 0，由 app 层 SetAccountRateLimit 设置）；
	// rateWindow 为滑动窗口，只给测试改小，为 0 时取 accountRateWindow。rateFull 为截止时刻为有限值的满窗账户，rateWake 为指向
	// 其中最早窗口释放时刻的计时器，rateWakeAt 为它的触发时刻（UnixNano，0 为没有设），见 rate_limit.go。均受 mu 保护
	accountRateLimit int
	rateWindow       time.Duration
	rateFull         map[*Account]struct{}
	rateWake         *time.Timer
	rateWakeAt       int64
	// continuationSeq 为 long- 自动续写重新预占名额的登记序号（见 ReserveContinuation），只增不减；受 mu 保护
	continuationSeq uint64
	// quotaUsage 为每账号今日（太平洋时间额度日）发送数，按账户 ID 存，Remove 再 Add 后不丢（见 quota_usage.go）；受 mu 保护
	quotaUsage quotaUsage
	// globalProxy 为全局代理（PROXY），只用于计算出口键；egresses 为出口键 → 出口记录，egressLanes 按编号排列（索引里存编号，
	// 编号 = 出口序号×2 + 通道；空闲出口的记录删除后两个位置为 nil，编号对的起点记进 egressFree，新出口优先复用），
	// egressFull 为令牌桶对某类选择不准入、登记了下一个令牌时刻的通道（与 rateFull 共用窗口释放计时器），
	// egressThrottled 为限速大于 0 的通道（为空时出口门控整体关闭；门控只为它们算准入，不按出口总数，见 egress_rate.go），
	// egressPopulated 为有账户的通道数（全部通道满桶短路用）；egressIdle 为两条通道都没有账户的出口记录（删除空闲记录只看它们，
	// 不扫全部出口，见 pruneEgressLocked）；egressWindow 只给测试改小统计窗口。
	// leaseAttempts 为 leaseCandidateLocked 的调用次数，只供测试核对满桶短路。均受 mu 保护
	globalProxy     string
	egresses        map[string]*egressRecord
	egressLanes     []*egressRate
	egressFree      []uint32
	egressIdle      map[*egressRecord]struct{}
	egressFull      map[*egressRate]int64
	egressThrottled []*egressRate
	egressPopulated int
	egressWindow    time.Duration
	leaseAttempts   int
	// authGate 为租约路径上上游 401 的处理决定（见 auth_gate.go）：为空时一次 401 直接标为需要登录（原行为，测试构造的账户池）
	authGate atomic.Pointer[AuthFailureGate]
	// orgDisabledReporter 为 aistudio 内部识别出账号所属组织停用了 AI Studio 时的回调（见 org_disabled.go）；为空时只写账户池的标记
	orgDisabledReporter atomic.Pointer[OrgDisabledReporter]
	// storageDirect 为不再暂存轮换 Cookie、每次都直接写盘（生成服务停止后，见 cookie_write.go 的 SetStorageDeferral）
	storageDirect atomic.Bool
	// storageFrozen 为认证文件写入已冻结（生成服务关闭时，见 cookie_write.go 的 FreezeStorageWrites）：之后加入账户池的账户同样冻结，
	// 在 mu 内置位与读取
	storageFrozen atomic.Bool
	// accessDeferral 为推迟写盘只推进 CheckedAt 的模型资格成功（生成服务运行期间，见 model_access_deferral.go）；
	// accessFlushScheduled 为已安排计时写盘，受 mu 保护；accessFlushInterval 只给测试改小，为 0 时取 deferredModelAccessFlushInterval
	accessDeferral       atomic.Bool
	accessFlushScheduled bool
	accessFlushInterval  time.Duration
	// plan 为试用档记录的模式、复查天数、复查单飞与暂挡到期计时（见 plan_limits.go）
	plan planState
}

// AccountLease 表示一个账户请求槽位
type AccountLease struct {
	pool                  *AccountPool
	account               *Account
	exclusive             bool
	authGeneration        uint64
	modelAccessGeneration uint64
	checkedAt             time.Time
	refreshRuntime        bool
	channel               Channel
	operation             sync.Mutex
	released              bool
	once                  sync.Once
	err                   error
	// ratePending 为本租约预占的每分钟名额还没被发送或释放抵掉，受账户池 mu 保护；rateFilled 为取得租约时账户的窗口被它占满
	// （是否写“已满”日志见 ClaimRateWindowNote），只在创建时写入
	ratePending bool
	rateFilled  bool
	// egress 为租约所在的出口通道：取得时账户所在的通道，冷启动的 Worker 另分端口后经 RebindEgress 改为账户当前的通道；
	// egressPending 为本租约在该通道的预占还没被发送或释放抵掉，egressPrimary 为预占时是主用模型的选号，egressCharged 为预占时
	// 消耗了令牌（释放或重挂时退还）。四者都受账户池 mu 保护（EgressKey、EgressLane 在锁内读）
	egress        *egressRate
	egressPending bool
	egressPrimary bool
	egressCharged bool
	// rateContinuation 为 long- 自动续写为下一轮重新预占的每分钟名额的登记序号（见 ReserveContinuation，0 为预占来自取得租约或没有预占）：
	// 同账号的续写预占按登记先后发出，后登记的不挡先登记的；egressAdmitAt 为续写预占的出口令牌可以使用的时刻（UnixNano，0 为立即）；
	// longOutput 为本租约服务 long- 自动续写请求（见 MarkLongOutput）。都受账户池 mu 保护
	rateContinuation uint64
	egressAdmitAt    int64
	longOutput       bool
	// openingWaits 为本租约计入账户 openingWaiters 的次数（见 BeginOpeningWait），受账户池 mu 保护；释放时一并撤销
	openingWaits int
	// planProbe 为本租约占着复查的试用档记录格（见 plan_limits.go），释放时收回；受账户池 mu 保护
	planProbe string
}

// AccountRuntimeLease 保证同一邮箱只有一个 WAA runtime
type AccountRuntimeLease struct {
	lock *flock.Flock
	once sync.Once
	err  error
}

// AccountPublishLease 保护新账户从稳定目录发布到运行时
type AccountPublishLease struct {
	account     *Account
	requestLock *flock.Flock
	runtimeLock *flock.Flock
	once        sync.Once
	err         error
}

// DefaultAccountConfig 返回新账户的最小配置
func DefaultAccountConfig(label string) AccountConfig {
	return AccountConfig{
		Label:    strings.TrimSpace(label),
		Enabled:  true,
		Locale:   DefaultAccountLocale(),
		Timezone: DefaultAccountTimezone(),
	}
}

// NewAccountStore 创建账户目录存储
func NewAccountStore(paths ...string) *AccountStore {
	if len(paths) == 0 {
		paths = []string{"auth"}
	}
	cleaned := make([]string, 0, len(paths))
	for _, value := range paths {
		value = strings.TrimSpace(value)
		if value != "" {
			cleaned = append(cleaned, value)
		}
	}
	return &AccountStore{paths: cleaned}
}

// Load 扫描账户目录并恢复冷却与资源粘性
func (s *AccountStore) Load() ([]*Account, error) {
	if s == nil || len(s.paths) == 0 {
		return nil, fmt.Errorf("账户路径为空")
	}
	directories := make([]string, 0)
	for _, source := range s.paths {
		absolute, err := filepath.Abs(source)
		if err != nil {
			return nil, fmt.Errorf("解析账户路径 %q: %w", source, err)
		}
		info, err := os.Stat(absolute)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("读取账户路径 %q: %w", source, err)
		}
		if !info.IsDir() {
			if filepath.Base(absolute) != storageStateName {
				return nil, fmt.Errorf("账户文件必须命名为 %s", storageStateName)
			}
			directories = append(directories, filepath.Dir(absolute))
			continue
		}
		if fileExists(filepath.Join(absolute, storageStateName)) || fileExists(filepath.Join(absolute, accountConfigName)) {
			directories = append(directories, absolute)
			continue
		}
		entries, err := os.ReadDir(absolute)
		if err != nil {
			return nil, fmt.Errorf("扫描账户目录 %q: %w", source, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if strings.HasPrefix(entry.Name(), ".account-") && strings.HasSuffix(entry.Name(), ".tmp") {
				continue
			}
			directory := filepath.Join(absolute, entry.Name())
			if fileExists(filepath.Join(directory, storageStateName)) || fileExists(filepath.Join(directory, accountConfigName)) {
				directories = append(directories, directory)
			}
		}
	}
	sort.Strings(directories)

	accounts := make([]*Account, 0, len(directories))
	ids := make(map[string]struct{}, len(directories))
	resources := make(map[string]string)
	for _, directory := range directories {
		account, err := loadAccount(directory)
		if err != nil {
			return nil, err
		}
		if _, exists := ids[account.ID]; exists {
			return nil, fmt.Errorf("账户 ID 重复: %s", account.ID)
		}
		ids[account.ID] = struct{}{}
		for resourceID := range account.runtime.Resources {
			if owner, exists := resources[resourceID]; exists {
				return nil, fmt.Errorf("资源 %s 同时绑定账户 %s 和 %s", resourceID, owner, account.ID)
			}
			resources[resourceID] = account.ID
		}
		accounts = append(accounts, account)
	}
	return accounts, nil
}

// Create 创建并锁定以认证邮箱命名的账户目录
func (s *AccountStore) Create(accountConfig AccountConfig, state StorageState) (*Account, *AccountPublishLease, error) {
	if s == nil || len(s.paths) != 1 {
		return nil, nil, fmt.Errorf("创建账户需要一个账户根目录")
	}
	if err := accountConfig.Validate(); err != nil {
		return nil, nil, err
	}
	if err := state.Validate(); err != nil {
		return nil, nil, err
	}
	root, err := filepath.Abs(s.paths[0])
	if err != nil {
		return nil, nil, fmt.Errorf("解析账户根目录: %w", err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, nil, fmt.Errorf("创建账户根目录: %w", err)
	}
	id, err := accountEmailID(accountConfig, state)
	if err != nil {
		return nil, nil, err
	}
	accountConfig.Label = id
	directory := filepath.Join(root, id)
	// 同一邮箱的账户已经存在（account.json 与认证文件都在）：在写临时目录之前报 ErrAccountExists（原先到改名时才失败，报的是“file exists”），
	// 管理端据此提示对该账户使用重新登录或等目录扫描载入
	if accountDirectoryComplete(directory) {
		return nil, nil, fmt.Errorf("%w: %s", ErrAccountExists, id)
	}
	// 同名目录还在、却不是完整的账户（删除账户后的残留、外部同步还没完成）：空目录删掉后照常新建，只有其中一个账户文件或有其他残留时
	// 报出残留项、不自动删除（见 clearAccountDirectory）
	if err := clearAccountDirectory(id, directory); err != nil {
		return nil, nil, err
	}
	temporary, err := os.MkdirTemp(root, ".account-*.tmp")
	if err != nil {
		return nil, nil, fmt.Errorf("创建临时账户目录: %w", err)
	}
	defer os.RemoveAll(temporary)
	if err := writeAccountConfig(filepath.Join(temporary, accountConfigName), accountConfig); err != nil {
		return nil, nil, err
	}
	if err := WriteStorageState(filepath.Join(temporary, storageStateName), state); err != nil {
		return nil, nil, err
	}
	account, err := loadAccount(temporary)
	if err != nil {
		return nil, nil, err
	}
	account.ID = id
	account.Directory = directory
	account.ConfigPath = filepath.Join(directory, accountConfigName)
	account.StoragePath = filepath.Join(directory, storageStateName)
	account.RuntimePath = filepath.Join(directory, runtimeStateName)
	publishLease, err := acquireAccountPublishLease(account, false)
	if err != nil {
		return nil, nil, err
	}
	// 检查之后同名路径又有了东西（并发新建的另一方改名完成、已归还发布租约，外部同步刚好完成等）时按开头同一套规则重新判断：完整的账户报
	// ErrAccountExists，残留报 AccountDirectoryLeftoverError（见 renameAccountDirectory）
	if err := renameAccountDirectory(id, temporary, directory); err != nil {
		return nil, nil, errors.Join(err, publishLease.Release())
	}
	if err := validatePersistentAccountFiles(account); err != nil {
		return nil, nil, errors.Join(err, os.RemoveAll(directory), publishLease.Release())
	}
	return account, publishLease, nil
}

// Delete 删除属于当前存储的稳定账户目录
func (s *AccountStore) Delete(account *Account) error {
	if account == nil || strings.TrimSpace(account.ID) == "" || strings.TrimSpace(account.Directory) == "" {
		return fmt.Errorf("账户未初始化")
	}
	directory, err := filepath.Abs(account.Directory)
	if err != nil {
		return fmt.Errorf("解析账户目录: %w", err)
	}
	if filepath.Base(directory) != account.ID {
		return fmt.Errorf("账户目录与稳定 ID 不匹配")
	}
	owned, err := s.ownsDirectory(directory)
	if err != nil {
		return err
	}
	if !owned {
		return fmt.Errorf("账户目录不属于当前 AccountStore: %s", directory)
	}
	info, err := os.Stat(directory)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取账户目录: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("账户路径不是目录: %s", directory)
	}
	account.storageMu.Lock()
	lockedByPool := account.persistenceLocked
	// 目录要删除了：丢弃还没写盘的 Cookie，计时到期时不再写回
	account.dropDeferredStorageLocked()
	account.storageMu.Unlock()
	if lockedByPool {
		if err := os.RemoveAll(directory); err != nil {
			return fmt.Errorf("删除账户目录: %w", err)
		}
		return nil
	}
	leaseLock, _, err := acquireAccountFileLease(account.StoragePath)
	if errors.Is(err, errAccountLeaseBusy) {
		return fmt.Errorf("%w: %s", ErrAccountLeased, account.ID)
	}
	if err != nil {
		return err
	}
	account.runtimeMu.Lock()
	runtimeLock, runtimeErr := lockRuntimeState(context.Background(), account)
	if runtimeErr != nil {
		account.runtimeMu.Unlock()
		if leaseLock != nil {
			_ = leaseLock.Unlock()
		}
		return runtimeErr
	}
	deleteErr := os.RemoveAll(directory)
	if runtimeLock != nil {
		deleteErr = errors.Join(deleteErr, runtimeLock.Unlock())
	}
	account.runtimeMu.Unlock()
	if leaseLock != nil {
		deleteErr = errors.Join(deleteErr, leaseLock.Unlock())
	}
	if deleteErr != nil {
		return fmt.Errorf("删除账户目录: %w", deleteErr)
	}
	return nil
}

// MoveOut 把属于当前存储的稳定账户目录移到 target（多服务器迁出，见 app 的 detachAccounts：账户包已经落盘，原目录作为备份移进
// runtime/cluster/detached/）。归属检查与 Delete 相同（目录名等于账户 ID、在本存储的账户路径下），另外不能是账户路径本身、目录必须存在、
// target 不能在账户目录里面；target 已经存在时返回 cluster.ErrTargetExists，什么也不动。先改名（同一文件系统内原子完成），账户路径在
// 别的挂载点、改名报跨设备（EXDEV）时改为复制到 target 同目录的临时目录、逐个 fsync、改名到位，再把原目录改成点开头的隐藏名后删除
// （见 cluster.MoveDir）。返回 nil 或 *cluster.MovedError（改名已经完成，之后同步目录、删除隐藏的原目录或释放锁失败）时目录已经移走
// （见 cluster.Moved），其余错误时没有移走。账户池的删除路径里调用时（AccountReservation.Remove 的回调，persistenceLocked 为真）账户已
// 独占、运行状态已锁定，不再取锁；否则与 Delete 一样先取账户文件锁与运行状态锁。还没写盘的暂存 Cookie 丢弃：迁出的内容以账户包为准
// （调用方打包之前已经写盘）。错误文案里只有账户 ID 与文件名，不带服务器上的绝对路径
func (s *AccountStore) MoveOut(account *Account, target string) (err error) {
	if account == nil || strings.TrimSpace(account.ID) == "" || strings.TrimSpace(account.Directory) == "" {
		return fmt.Errorf("账户未初始化")
	}
	directory, err := filepath.Abs(account.Directory)
	if err != nil {
		return fmt.Errorf("解析账户目录: %w", err)
	}
	defer func() { err = cluster.Pathless(err, filepath.Dir(directory)) }()
	if filepath.Base(directory) != account.ID {
		return fmt.Errorf("账户目录与稳定 ID 不匹配")
	}
	destination, err := s.checkMoveOut(directory, account.ID, target)
	if err != nil {
		return err
	}
	account.storageMu.Lock()
	lockedByPool := account.persistenceLocked
	// 目录要移走了：丢弃还没写盘的 Cookie，计时到期时不再写回
	account.dropDeferredStorageLocked()
	account.storageMu.Unlock()
	if lockedByPool {
		return moveAccountDirectory(directory, destination)
	}
	leaseLock, _, err := acquireAccountFileLease(account.StoragePath)
	if errors.Is(err, errAccountLeaseBusy) {
		return fmt.Errorf("%w: %s", ErrAccountLeased, account.ID)
	}
	if err != nil {
		return err
	}
	account.runtimeMu.Lock()
	runtimeLock, runtimeErr := lockRuntimeState(context.Background(), account)
	if runtimeErr != nil {
		account.runtimeMu.Unlock()
		if leaseLock != nil {
			_ = leaseLock.Unlock()
		}
		return runtimeErr
	}
	moveErr := moveAccountDirectory(directory, destination)
	var unlockErr error
	if runtimeLock != nil {
		unlockErr = runtimeLock.Unlock()
	}
	account.runtimeMu.Unlock()
	if leaseLock != nil {
		unlockErr = errors.Join(unlockErr, leaseLock.Unlock())
	}
	return cluster.AfterMove(moveErr, unlockErr)
}

// MoveOutDirectory 把账户根目录下以 id 命名、却不在账户池里的账户目录移到 target（多服务器迁出号池外的账户：迁入后载入失败、等目录扫描
// 补完的，或启动时载入失败的，见 app 的 detachUnloaded）。只支持单个账户根目录；目录必须存在，target 的规则与结果同 MoveOut。移动期间
// 持有账户文件锁（与新建账户、迁入同一把），拿不到时返回 ErrAccountLeased。错误文案不带服务器上的绝对路径
func (s *AccountStore) MoveOutDirectory(id string, target string) (err error) {
	root, err := s.moveInRoot(id)
	if err != nil {
		return err
	}
	defer func() { err = cluster.Pathless(err, root) }()
	directory := filepath.Join(root, id)
	destination, err := s.checkMoveOut(directory, id, target)
	if err != nil {
		return err
	}
	leaseLock, _, err := acquireAccountFileLease(filepath.Join(directory, storageStateName))
	if errors.Is(err, errAccountLeaseBusy) {
		return fmt.Errorf("%w: %s", ErrAccountLeased, id)
	}
	if err != nil {
		return err
	}
	moveErr := moveAccountDirectory(directory, destination)
	var unlockErr error
	if leaseLock != nil {
		unlockErr = leaseLock.Unlock()
	}
	return cluster.AfterMove(moveErr, unlockErr)
}

// checkMoveOut 为迁出的检查（MoveOut、MoveOutDirectory 共用）：账户目录属于当前存储、不是账户路径本身、存在且是目录，target 不在账户目录
// 里面；返回 target 的绝对路径
func (s *AccountStore) checkMoveOut(directory, id, target string) (string, error) {
	owned, err := s.ownsDirectory(directory)
	if err != nil {
		return "", err
	}
	if !owned {
		return "", fmt.Errorf("账户目录不属于当前 AccountStore: %s", id)
	}
	for _, source := range s.paths {
		if absolute, err := filepath.Abs(source); err == nil && absolute == directory {
			return "", fmt.Errorf("账户目录就是账户路径本身，不能迁出: %s", id)
		}
	}
	destination, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("解析迁出目录: %w", err)
	}
	if relative, err := filepath.Rel(directory, destination); err != nil ||
		relative == "." || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("迁出目录不能在账户目录里面: %s", id)
	}
	info, err := os.Lstat(directory)
	if os.IsNotExist(err) {
		return "", fmt.Errorf("账户目录不存在: %s", id)
	}
	if err != nil {
		return "", fmt.Errorf("读取账户目录: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("账户路径不是目录: %s", id)
	}
	return destination, nil
}

// moveAccountDirectory 为 MoveOut 的移动：cluster.MoveDir（先改名，跨设备时复制、fsync、隐藏后删除），错误保留 cluster.ErrTargetExists、
// *cluster.MovedError 供调用方区分
func moveAccountDirectory(directory, target string) error {
	if _, err := cluster.MoveDir(directory, target, nil); err != nil {
		return fmt.Errorf("迁出账户目录: %w", err)
	}
	return nil
}

func (s *AccountStore) ownsDirectory(directory string) (bool, error) {
	if s == nil || len(s.paths) == 0 {
		return false, fmt.Errorf("账户路径为空")
	}
	for _, source := range s.paths {
		absolute, err := filepath.Abs(source)
		if err != nil {
			return false, fmt.Errorf("解析账户路径 %q: %w", source, err)
		}
		info, err := os.Stat(absolute)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("读取账户路径 %q: %w", source, err)
		}
		root := absolute
		if !info.IsDir() {
			root = filepath.Dir(absolute)
		}
		relative, err := filepath.Rel(root, directory)
		if err != nil {
			return false, fmt.Errorf("比较账户路径 %q: %w", source, err)
		}
		if relative == "." || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return true, nil
		}
	}
	return false, nil
}

// Validate 校验账户固定配置
func (c AccountConfig) Validate() error {
	if _, err := normalizeAccountEmail(c.Label); err != nil {
		return err
	}
	if strings.TrimSpace(c.Locale) == "" {
		return fmt.Errorf("账户 locale 不能为空")
	}
	if strings.TrimSpace(c.Timezone) == "" {
		return fmt.Errorf("账户 timezone 不能为空")
	}
	if err := appconfig.ValidateProxy(c.Proxy); err != nil {
		return fmt.Errorf("账户 proxy 无效: %w", err)
	}
	return nil
}

// EffectiveProxy 返回账户实际使用的上游代理：账户固定代理 > IP 池出口（绑定 URL 为空时沿用全局代理）> 全局代理。
// Go 侧所有请求（RPC、WebChannel、上传、续签、验证、公共头）都只经这里取代理
func (a *Account) EffectiveProxy(globalProxy string) string {
	if a == nil {
		return strings.TrimSpace(globalProxy)
	}
	if proxy := strings.TrimSpace(a.Config.Proxy); proxy != "" {
		return proxy
	}
	if binding := a.proxyBinding.Load(); binding != nil && binding.URL != "" {
		return binding.URL
	}
	return strings.TrimSpace(globalProxy)
}

// AcceptLanguage 返回账户 locale 对应的请求语言头
func (a *Account) AcceptLanguage() string {
	if a == nil {
		return ""
	}
	locale := strings.TrimSpace(a.Config.Locale)
	language, _, _ := strings.Cut(locale, "-")
	if language == "" || strings.EqualFold(language, locale) {
		return locale
	}
	return locale + "," + strings.ToLower(language) + ";q=0.9"
}

// SupportsModel 判断账户实时目录是否包含模型
func (a *Account) SupportsModel(modelID string) bool {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return true
	}
	for _, model := range a.Models {
		if modelMatchesID(model, modelID) && modelAllowedByTier(model, a.BenefitTier) {
			return true
		}
	}
	return false
}

// SupportsMethod 判断账户模型是否声明目标方法
func (a *Account) SupportsMethod(modelID string, method string) bool {
	if strings.TrimSpace(method) == "" {
		return a.SupportsModel(modelID)
	}
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	for _, model := range a.Models {
		if !modelMatchesID(model, modelID) {
			continue
		}
		if !modelAllowedByTier(model, a.BenefitTier) {
			return false
		}
		for _, candidate := range model.Methods {
			if candidate == method {
				return true
			}
		}
	}
	return false
}

// accountSupportsSelectionLocked 判断账户的 Playground 目录支持选择：目录有这个模型、目录的访问模式与权益规则（ULTRA_ONLY_MODELS、
// PAID_ONLY_MODELS，见 tier_rules.go）都允许账户的真实权益，并声明了所需的方法与能力，试用档记录（见 plan_limits.go）也没有挡住
// 这次不带文件绑定的 generateContent 选号；调用方持有 p.mu
func (p *AccountPool) accountSupportsSelectionLocked(account *Account, selection AccountSelection) bool {
	modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	if modelID == "" {
		return true
	}
	model, exists := accountModelLocked(account, modelID)
	if !exists {
		return false
	}
	if !modelAllowedByTier(model, account.BenefitTier) || !p.tierRuleAllowsAccountModelLocked(account, model) {
		return false
	}
	if strings.TrimSpace(selection.Method) != "" && !hasMethod(model, selection.Method) {
		return false
	}
	if strings.TrimSpace(selection.Capability) != "" && !model.Capabilities[selection.Capability] {
		return false
	}
	if !p.planAllowsLocked(account, ChannelPlayground, selection) {
		return false
	}
	if model.ID != modelID {
		// 按别名选中的目录项：记录按正式模型 ID 记（生成请求先把别名换成正式 ID），两个都查
		selection.ModelID = model.ID
		return p.planAllowsLocked(account, ChannelPlayground, selection)
	}
	return true
}

// sameModelSlice 判断两个目录切片是否为同一份（长度相同且指向同一底层数组）
func sameModelSlice(left []Model, right []Model) bool {
	return len(left) == len(right) && (len(left) == 0 || &left[0] == &right[0])
}

// accountModelLocked 返回账户 Playground 目录中按 ID 或别名匹配的第一个模型，与逐个 modelMatchesID 的结果相同。
// 调度时每个账户都要检查一次，原先每次都线性扫描目录；调用方持有账户池 mu
func accountModelLocked(account *Account, modelID string) (Model, bool) {
	if account.modelIndex == nil || !sameModelSlice(account.modelIndexSource, account.Models) {
		index := make(map[string]int, len(account.Models))
		for position, model := range account.Models {
			if _, exists := index[model.ID]; !exists {
				index[model.ID] = position
			}
			for _, alias := range model.CapabilityOptions["aliases"] {
				if _, exists := index[alias]; !exists {
					index[alias] = position
				}
			}
		}
		account.modelIndex = index
		account.modelIndexSource = account.Models
	}
	position, exists := account.modelIndex[modelID]
	if !exists {
		return Model{}, false
	}
	return account.Models[position], true
}

// accountBuildGeneratesLocked 返回账户 Build 目录中声明 generateContent 的模型 ID 集合；调用方持有账户池 mu
func accountBuildGeneratesLocked(account *Account) map[string]struct{} {
	if account.buildGenerates == nil || !sameModelSlice(account.buildGenerateSource, account.buildModels) {
		generates := make(map[string]struct{}, len(account.buildModels))
		for _, model := range account.buildModels {
			if hasMethod(model, "generateContent") {
				generates[model.ID] = struct{}{}
			}
		}
		account.buildGenerates = generates
		account.buildGenerateSource = account.buildModels
	}
	return account.buildGenerates
}

// sortedAccountIndicesLocked 返回按账户 ID 排序的 accounts 下标，账户增删后才重建；调用方持有账户池 mu，不得修改返回值
func (p *AccountPool) sortedAccountIndicesLocked() []int {
	if p.sortedIndices == nil || p.sortedIndicesVersion != p.accountsVersion {
		indices := make([]int, 0, len(p.accounts))
		for index, account := range p.accounts {
			if account != nil {
				indices = append(indices, index)
			}
		}
		sort.Slice(indices, func(left, right int) bool {
			return p.accounts[indices[left]].ID < p.accounts[indices[right]].ID
		})
		p.sortedIndices = indices
		p.sortedIndicesVersion = p.accountsVersion
	}
	return p.sortedIndices
}

// CatalogModels 返回完整目录，每项带有启用账户可以调用的通道，口径与模型列表相同（见 callableChannelsInLocked）。没有账户能调用、又看得出
// 原因的模型（见 modelUnavailableReason）在 Unavailable 标明原因、没有通道，保持原顺序排在最后（参照原项目 Mag1cFall/AIStudio2API 5deae85
// 的 callableFirst）；有账户能调用的照常列出通道、不标注（合并条目的访问模式为 [1] 而有账户的目录不限访问模式、Playground 目录没有方法而
// Build 目录能生成时都是这样）。没有方法的模型 Methods 为空切片，JSON 为 []、不为 null（各账户目录合并时已是空切片，这里兜底）
func (p *AccountPool) CatalogModels(models []Model) []Model {
	p.mu.Lock()
	defer p.mu.Unlock()
	catalog := make([]Model, 0, len(models))
	var unavailable []Model
	// 试用档计数（见 plan_status.go）：只有有记录的模型才有，其余为 0
	planCounts := p.planCatalogCountsLocked(time.Now())
	for _, model := range models {
		if model.Methods == nil {
			model.Methods = []string{}
		}
		model.Channels = p.callableChannelsInLocked(model, PoolScopeAll)
		model.Unavailable = ""
		if len(model.Channels) == 0 {
			model.Unavailable = modelUnavailableReason(model)
		}
		count := planCounts[model.ID]
		model.PlanLimitedAccounts, model.PlanServingAccounts, model.PlanBlockedAccounts = count.limited, count.serving, count.blocked
		if model.Unavailable != "" {
			unavailable = append(unavailable, model)
			continue
		}
		catalog = append(catalog, model)
	}
	return append(catalog, unavailable...)
}

// EligibleModels 返回至少一个启用账户具有模型资格的目录项
func (p *AccountPool) EligibleModels(models []Model) []Model {
	return p.EligibleModelsIn(PoolScopeAll, models)
}

// CanonicalModelID 把实时目录中的模型别名换成上游接受的正式模型 ID
func (p *AccountPool) CanonicalModelID(modelID string) string {
	return p.CanonicalModelIDIn(PoolScopeAll, modelID)
}

func modelMatchesID(model Model, modelID string) bool {
	if model.ID == modelID {
		return true
	}
	for _, alias := range model.CapabilityOptions["aliases"] {
		if alias == modelID {
			return true
		}
	}
	return false
}

// NewAccountPool 创建账户独占调度池
func NewAccountPool(accounts []*Account, perAccountConcurrency int) *AccountPool {
	p := &AccountPool{
		accounts: append([]*Account(nil), accounts...), byID: make(map[string]*Account, len(accounts)),
		resources: make(map[string]string), perAccountConcurrency: perAccountConcurrency, changed: make(chan struct{}),
		routingStrategy: "round-robin", lastPicked: make(map[string]string), lastPickedChannel: make(map[string]Channel),
		catalogSummaries: make(map[PoolScope]*catalogSummary), canonicalIndexes: make(map[PoolScope]*canonicalIndex),
		modelChannelsMemos: make(map[PoolScope]*modelChannelsMemo), partitionMembers: make(map[string]PoolScope),
		// 构造时两个开关都为 false（只有普通与 Ultra 两个号池）；PRO_POOL、ULTRA_INCLUDE_PRO 由随后的 SetPoolRules 重算成员
		// （见 app 的 configurePool）
		rules: newPoolRules(false, false),
	}
	p.plan.recheckDays = DefaultPlanRecheckDays
	for position, account := range p.accounts {
		if account == nil {
			continue
		}
		account.position = position
		if partition := p.rules.partitionOf(account.BenefitTier); partition != PoolScopeNormal {
			p.partitionMembers[account.ID] = partition
		}
		if account.runtime.Cooldowns == nil {
			account.runtime.Cooldowns = make(map[string]CooldownState)
		}
		if account.runtime.Resources == nil {
			account.runtime.Resources = make(map[string]ResourceBinding)
		}
		if account.runtime.ModelAccess == nil {
			account.runtime.ModelAccess = make(map[string]ModelAccess)
		}
		p.byID[account.ID] = account
		for resourceID := range account.runtime.Resources {
			p.resources[resourceID] = account.ID
		}
		p.planNoteAccountLocked(account, time.Now())
	}
	// 构造时全局代理为空，configurePool 随后经 SetGlobalProxy 重挂
	p.reattachEgressAllLocked()
	return p
}

// Account 返回稳定 ID 对应的账户
func (p *AccountPool) Account(accountID string) (*Account, error) {
	if p == nil {
		return nil, ErrAccountNotFound
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	return account, nil
}

// Add 将新账户加入当前调度池
func (p *AccountPool) Add(account *Account) (resultErr error) {
	if p == nil || account == nil || strings.TrimSpace(account.ID) == "" {
		return fmt.Errorf("账户未初始化")
	}
	if account.ConfigPath != "" {
		account.storageMu.Lock()
		lockedExternally := account.persistenceLocked
		account.storageMu.Unlock()
		if !lockedExternally {
			leaseLock, _, err := acquireAccountFileLease(account.StoragePath)
			if errors.Is(err, errAccountLeaseBusy) {
				return fmt.Errorf("%w: %s", ErrAccountLeased, account.ID)
			}
			if err != nil {
				return err
			}
			defer func() {
				if leaseLock != nil {
					resultErr = errors.Join(resultErr, leaseLock.Unlock())
				}
			}()
			account.runtimeMu.Lock()
			defer account.runtimeMu.Unlock()
			runtimeLock, err := lockRuntimeState(context.Background(), account)
			if err != nil {
				return err
			}
			defer func() {
				if runtimeLock != nil {
					resultErr = errors.Join(resultErr, runtimeLock.Unlock())
				}
			}()
		}
		if err := validatePersistentAccountFiles(account); err != nil {
			return err
		}
		runtimeState, err := readRuntimeOrEmpty(account.RuntimePath)
		if err != nil {
			return err
		}
		account.runtime = runtimeState
		account.BenefitTier = runtimeState.BenefitTier
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.byID[account.ID]; exists {
		return fmt.Errorf("账户已存在: %s", account.ID)
	}
	if account.runtime.Cooldowns == nil {
		account.runtime.Cooldowns = make(map[string]CooldownState)
	}
	if account.runtime.Resources == nil {
		account.runtime.Resources = make(map[string]ResourceBinding)
	}
	if account.runtime.ModelAccess == nil {
		account.runtime.ModelAccess = make(map[string]ModelAccess)
	}
	for resourceID := range account.runtime.Resources {
		if owner, exists := p.resources[resourceID]; exists {
			return fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
	}
	p.accounts = append(p.accounts, account)
	p.byID[account.ID] = account
	if p.storageFrozen.Load() {
		// 关闭之后才加入的账户（目录扫描收尾时导入）同样不再写认证文件（见 FreezeStorageWrites）
		account.storageFrozen.Store(true)
	}
	p.catalogVersion++
	p.accountsVersion++
	p.eligibilityVersion++
	p.indexAccountAddedLocked(account)
	p.attachEgressLocked(account)
	p.invalidateStatusLocked()
	for resourceID := range account.runtime.Resources {
		p.resources[resourceID] = account.ID
	}
	p.planNoteAccountLocked(account, time.Now())
	p.notifyLocked()
	return nil
}

// Remove 在账户空闲时删除持久目录并移出调度池
func (p *AccountPool) Remove(accountID string, deleteDirectory func(*Account) error) (*Account, error) {
	if p == nil {
		return nil, ErrAccountNotFound
	}
	p.mu.Lock()
	accountID = strings.TrimSpace(accountID)
	account := p.byID[accountID]
	if account == nil {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	if account.exclusive || account.exclusiveWaiters > 0 || account.active > 0 {
		p.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrAccountLeased, accountID)
	}
	if deleteDirectory == nil {
		p.mu.Unlock()
		return nil, fmt.Errorf("账户目录删除函数为空")
	}
	account.exclusive = true
	p.busyChangedLocked(account)
	p.notifyLocked()
	p.mu.Unlock()
	leaseLock, _, err := acquireAccountFileLease(account.StoragePath)
	if err != nil {
		p.clearRemoveExclusive(account)
		if errors.Is(err, errAccountLeaseBusy) {
			return nil, fmt.Errorf("%w: %s", ErrAccountLeased, accountID)
		}
		return nil, err
	}
	return p.removeExclusive(account, leaseLock, deleteDirectory)
}

// clearRemoveExclusive 删除没有完成时撤销删除置上的独占，账户照常调度
func (p *AccountPool) clearRemoveExclusive(account *Account) {
	p.mu.Lock()
	account.exclusive = false
	p.busyChangedLocked(account)
	p.notifyLocked()
	p.mu.Unlock()
}

// removeExclusive 删除已经置为独占、持有账户文件锁（leaseLock，可为 nil）的账户：锁定运行状态后删除持久目录，
// 成功后移出调度池；失败时撤销独占，账户照常调度。返回前释放 leaseLock。Remove 与 AccountReservation.Remove 共用
func (p *AccountPool) removeExclusive(account *Account, leaseLock *flock.Flock, deleteDirectory func(*Account) error) (*Account, error) {
	accountID := account.ID
	account.runtimeMu.Lock()
	runtimeLock, err := lockRuntimeState(context.Background(), account)
	if err != nil {
		account.runtimeMu.Unlock()
		if leaseLock != nil {
			_ = leaseLock.Unlock()
		}
		p.clearRemoveExclusive(account)
		return nil, err
	}
	account.storageMu.Lock()
	// 暂存未写盘的轮换 Cookie 先写出（见 cookie_write.go）：删除失败、账户留在号池时磁盘与内存一致，删除时不会与计时写盘撞上
	_ = p.flushDeferredLocked(account)
	account.persistenceLocked = true
	account.storageMu.Unlock()
	deleteErr := deleteDirectory(account)
	account.storageMu.Lock()
	account.persistenceLocked = false
	account.storageMu.Unlock()
	var releaseErr error
	if runtimeLock != nil {
		releaseErr = runtimeLock.Unlock()
	}
	account.runtimeMu.Unlock()
	if leaseLock != nil {
		releaseErr = errors.Join(releaseErr, leaseLock.Unlock())
	}
	if deleteErr != nil {
		p.clearRemoveExclusive(account)
		return nil, errors.Join(deleteErr, releaseErr)
	}
	p.mu.Lock()
	for resourceID, owner := range p.resources {
		if owner == accountID {
			delete(p.resources, resourceID)
		}
	}
	delete(p.byID, accountID)
	if _, member := p.partitionMembers[accountID]; member {
		delete(p.partitionMembers, accountID)
		p.membersSnapshot = nil
	}
	// Remove 与批量删除（AccountReservation.Remove）都经这里：同一锁段摘下出口通道，出口账户数不漂移
	p.detachEgressLocked(account)
	// 移出号池的账户不再排空：调用方另建同 ID 账户时从未排空开始
	account.draining = false
	if _, short := p.plan.short[account]; short {
		delete(p.plan.short, account)
		p.planScheduleWakeLocked()
	}
	for index, candidate := range p.accounts {
		if candidate != nil && candidate.ID == accountID {
			p.accounts = append(p.accounts[:index], p.accounts[index+1:]...)
			p.catalogVersion++
			p.accountsVersion++
			break
		}
	}
	// 后续账户的下标都变了，候选索引整体重建
	p.eligibilityVersion++
	p.invalidateSchedulingLocked()
	p.invalidateStatusLocked()
	p.notifyLocked()
	p.mu.Unlock()
	return account, releaseErr
}

// Acquire 为模型轮询获取一个账户槽位
func (p *AccountPool) Acquire(ctx context.Context, model string) (*AccountLease, error) {
	return p.AcquireFor(ctx, AccountSelection{ModelID: model})
}

// AcquireAccount 为管理操作获取不受调度状态限制的指定账户租约
func (p *AccountPool) AcquireAccount(ctx context.Context, accountID string) (*AccountLease, error) {
	reservation, err := p.ReserveAccount(accountID)
	if err != nil {
		return nil, err
	}
	return reservation.Wait(ctx)
}

// AccountReservation 为已登记的独占等待（AcquireAccount 的前半段）：登记期间账户不再发出新租约，
// 进行中的租约照常使用；Wait 等它们都释放后取得独占租约，Cancel 撤销登记
type AccountReservation struct {
	pool    *AccountPool
	account *Account
	once    sync.Once
}

// ReserveAccount 立即为指定账户登记独占等待，不等待进行中的租约
func (p *AccountPool) ReserveAccount(accountID string) (*AccountReservation, error) {
	if p == nil {
		return nil, ErrAccountNotFound
	}
	accountID = strings.TrimSpace(accountID)
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	if account == nil {
		return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	return p.reserveLocked(account), nil
}

// reserveLocked 登记独占等待（调用方持有 p.mu）
func (p *AccountPool) reserveLocked(account *Account) *AccountReservation {
	account.exclusiveWaiters++
	p.busyChangedLocked(account)
	p.notifyLocked()
	return &AccountReservation{pool: p, account: account}
}

// Cancel 撤销独占等待登记；已撤销（含 Wait 返回后）时不做任何事
func (r *AccountReservation) Cancel() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		r.pool.mu.Lock()
		r.account.exclusiveWaiters--
		r.pool.busyChangedLocked(r.account)
		r.pool.notifyLocked()
		r.pool.mu.Unlock()
	})
}

// Wait 等账户上进行中的租约都释放后取得独占租约（与 AcquireAccount 相同），返回时撤销登记：
// 取得租约时账户已处于独占状态，撤销登记与取得租约之间没有空档
func (r *AccountReservation) Wait(ctx context.Context) (*AccountLease, error) {
	if r == nil {
		return nil, fmt.Errorf("账户独占等待未初始化")
	}
	defer r.Cancel()
	p := r.pool
	accountID := r.account.ID
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		account := p.byID[accountID]
		if account == nil {
			p.mu.Unlock()
			return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
		}
		if !account.exclusive && account.authRefreshers == 0 && account.active == 0 {
			checkedAt := time.Now().UTC()
			leaseLock, leasePath, err := acquireAccountFileLease(account.StoragePath)
			if err == nil {
				account.exclusive = true
				account.leaseLock = leaseLock
				account.leasePath = leasePath
				p.busyChangedLocked(account)
				// 代际与出口通道在锁内读取：目录同步与认证结果在锁内递增代际，改代理时在锁内重挂通道，解锁后再读会与之竞争
				authGeneration, modelAccessGeneration, egress := account.authGeneration, account.modelAccessGeneration, account.egress
				p.mu.Unlock()
				lease := &AccountLease{
					pool: p, account: account, exclusive: true, authGeneration: authGeneration,
					modelAccessGeneration: modelAccessGeneration, checkedAt: checkedAt, egress: egress,
				}
				if err := p.refreshAccountRuntime(ctx, account); err != nil {
					releaseErr := lease.Release()
					if errors.Is(err, ErrAccountNotFound) {
						p.markStaleAccountUnavailable(account)
					}
					return nil, errors.Join(err, releaseErr)
				}
				p.mu.Lock()
				lease.modelAccessGeneration = account.modelAccessGeneration
				p.mu.Unlock()
				return lease, nil
			}
			if !errors.Is(err, errAccountLeaseBusy) {
				p.mu.Unlock()
				return nil, err
			}
		}
		changed := p.changed
		p.mu.Unlock()

		timer := time.NewTimer(externalLeasePoll)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil, ctx.Err()
		case <-changed:
			if !timer.Stop() {
				<-timer.C
			}
		case <-timer.C:
		}
	}
}

// Remove 等账户上进行中的租约、独占操作与认证刷新都结束后删除持久目录并移出调度池（删除步骤与 AccountPool.Remove 相同），
// 返回时撤销登记。登记期间账户不再发出新租约，进行中的请求照常结束；空闲时在同一次加锁内转为独占删除，与 Wait 一样没有空档：
// AccountPool.Remove 遇到进行中的请求直接返回 ErrAccountLeased，先 Wait 取得租约、释放后再 Remove 时，释放唤醒的排队请求
// 又可能在两者之间取得账户。账户已经空闲时立即删除、不看 ctx；需要等待时 ctx 结束即返回它的错误，登记随之撤销，账户恢复原状。
// 登记的账户已被移出号池（或换成了同 ID 的新账户）时返回 ErrAccountNotFound，不删除新账户
func (r *AccountReservation) Remove(ctx context.Context, deleteDirectory func(*Account) error) (*Account, error) {
	if r == nil {
		return nil, fmt.Errorf("账户独占等待未初始化")
	}
	defer r.Cancel()
	if deleteDirectory == nil {
		return nil, fmt.Errorf("账户目录删除函数为空")
	}
	p := r.pool
	account := r.account
	for {
		p.mu.Lock()
		if p.byID[account.ID] != account {
			p.mu.Unlock()
			return nil, fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
		}
		if !account.exclusive && account.authRefreshers == 0 && account.active == 0 {
			leaseLock, _, err := acquireAccountFileLease(account.StoragePath)
			if err == nil {
				account.exclusive = true
				p.busyChangedLocked(account)
				p.notifyLocked()
				p.mu.Unlock()
				return p.removeExclusive(account, leaseLock, deleteDirectory)
			}
			if !errors.Is(err, errAccountLeaseBusy) {
				p.mu.Unlock()
				return nil, err
			}
		}
		changed := p.changed
		p.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		timer := time.NewTimer(externalLeasePoll)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil, ctx.Err()
		case <-changed:
			if !timer.Stop() {
				<-timer.C
			}
		case <-timer.C:
		}
	}
}

// AcquireFor 按模型方法账户或资源粘性获取账户槽位。ctx 带 WithEgressWaitLimit 时，只因出口令牌桶已满（见 egress_rate.go）
// 而等待的时间累计超过上限后返回 CapacityBusyError{Reason: "出口限速"}；其余原因的等待不计入。
// 候选全部冷却（没有候选只是忙碌、排空、每分钟请求已满、等出口令牌或文件租约）时只在最早恢复不超过 CooldownQueueLimit 减去这次已等冷却的时长、
// 且不晚于 ctx 的期限时排队等它，否则立即返回 AllCoolingError（对外 429 + Retry-After）：数据接口（countTokens、上传、视频、转写等）
// 原先一直等到最早恢复或请求期限，唯一账户冷却 3 小时时 countTokens 等满期限以 504 结束。不限资源的选择才这样判断
// （资源绑定的选择不看冷却）
func (p *AccountPool) AcquireFor(ctx context.Context, selection AccountSelection) (*AccountLease, error) {
	if p == nil {
		return nil, PoolNotReady(poolMissingReason, nil)
	}
	selection = ScopedSelection(ctx, selection)
	// 补充池的选择覆盖（见 WithSelectionOverride，只有 countTokens 借用补充池时设置）：不固定账户与资源的选择改在补充池的可借出账户里选
	if override, ok := selectionOverrideFrom(ctx); ok && selection.AccountID == "" && selection.ResourceID == "" {
		selection.Pool, selection.AllowedAccountIDs = override.pool, override.allowed
	}
	if selection.ResourceID != "" {
		if err := p.refreshResource(ctx, selection.ResourceID); err != nil {
			return nil, err
		}
	}
	refreshedCandidates := false
	egressLimit := egressWaitLimitFrom(ctx)
	var egressWaited time.Duration
	// cooled 为这次选号因候选全部冷却而排队的累计时长（计入 CooldownQueueLimit）
	var cooled time.Duration
	for {
		p.mu.Lock()
		if err := p.validateSelectionLocked(selection); err != nil {
			p.mu.Unlock()
			return nil, err
		}
		now := time.Now()
		egress := egressAttempt{gate: p.egressGateLocked(selection, now)}
		lease, earliest, waitable, err := p.tryAcquireAttemptLocked(selection, now, &egress)
		if err != nil {
			p.mu.Unlock()
			return nil, err
		}
		if lease != nil {
			p.mu.Unlock()
			eligible, refreshErr := p.refreshAndValidateLease(ctx, lease, selection)
			if refreshErr != nil {
				releaseErr := lease.Release()
				if errors.Is(refreshErr, ErrAccountNotFound) {
					p.markStaleAccountUnavailable(lease.account)
					if selection.AccountID == "" && selection.ResourceID == "" {
						if releaseErr != nil {
							return nil, releaseErr
						}
						continue
					}
				}
				return nil, errors.Join(refreshErr, releaseErr)
			}
			if eligible {
				return lease, nil
			}
			if err := lease.Release(); err != nil {
				return nil, err
			}
			continue
		}
		if !refreshedCandidates && (!waitable || !earliest.IsZero()) {
			p.mu.Unlock()
			if err := p.refreshSelectionRuntimesThrottled(ctx, selection); err != nil {
				return nil, err
			}
			refreshedCandidates = true
			continue
		}
		if !waitable {
			err := p.noEligibleErrorLocked(selection)
			p.mu.Unlock()
			return nil, err
		}
		// 出口排队上限：只累计本轮复查因出口令牌桶已满而跳过候选之后的等待
		egressWaiting := egressLimit > 0 && egress.blocked
		if egressWaiting && egressWaited >= egressLimit {
			p.mu.Unlock()
			return nil, egressBusyError(selection, egressWaited, egressLimit, egress.next, time.Now())
		}
		// 候选全部冷却：earliest 即最早恢复。超过剩余的排队上限或晚于请求期限时不再等
		coolingWait := selection.ResourceID == "" && !earliest.IsZero() && egress.coolingOnly()
		if coolingWait && coolingQueueExceeded(ctx, earliest, now, cooled) {
			cooling := p.allCoolingErrorLocked(selection, earliest, now)
			p.mu.Unlock()
			return nil, cooling
		}
		changed := p.changed
		p.mu.Unlock()

		delay := time.Duration(-1)
		if !earliest.IsZero() {
			if delay = time.Until(earliest); delay <= 0 {
				continue
			}
		}
		if egressWaiting && (delay < 0 || delay > egressLimit-egressWaited) {
			delay = egressLimit - egressWaited
		}
		waitStart := time.Now()
		if err := waitPoolChange(ctx, changed, delay); err != nil {
			return nil, err
		}
		if egressWaiting {
			egressWaited += time.Since(waitStart)
		}
		if coolingWait {
			cooled += time.Since(waitStart)
		}
	}
}

// coolingQueueExceeded 判断候选全部冷却、最早恢复为 until 时是否不再排队：距恢复超过 CooldownQueueLimit 减去已排队的 cooled，
// 或恢复晚于 ctx 的期限（等不到）
func coolingQueueExceeded(ctx context.Context, until time.Time, now time.Time, cooled time.Duration) bool {
	limit := CooldownQueueLimit
	if injected, ok := ctx.Value(cooldownQueueLimitKey{}).(time.Duration); ok && injected > 0 {
		limit = injected
	}
	if until.Sub(now) > limit-cooled {
		return true
	}
	deadline, bounded := ctx.Deadline()
	return bounded && until.After(deadline)
}

// cooldownQueueLimitKey 为包内测试经 context 注入的冷却排队上限（time.Duration），生产路径不设
type cooldownQueueLimitKey struct{}

// waitPoolChange 等账户池变化、delay 到期（为负时不定时）或 ctx 结束，ctx 结束时返回它的错误
func waitPoolChange(ctx context.Context, changed <-chan struct{}, delay time.Duration) error {
	if delay < 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-changed:
	case <-timer.C:
	}
	return nil
}

// TryAcquireFor 尝试获取账户槽位并立即返回当前结果
func (p *AccountPool) TryAcquireFor(ctx context.Context, selection AccountSelection) (*AccountLease, bool, error) {
	if p == nil {
		return nil, false, PoolNotReady(poolMissingReason, nil)
	}
	selection = ScopedSelection(ctx, selection)
	if selection.ResourceID != "" {
		if err := p.refreshResource(ctx, selection.ResourceID); err != nil {
			return nil, false, err
		}
	}
	refreshedCandidates := false
	for {
		p.mu.Lock()
		if err := p.validateSelectionLocked(selection); err != nil {
			p.mu.Unlock()
			return nil, false, err
		}
		lease, earliest, waitable, err := p.tryAcquireLocked(selection, time.Now())
		p.mu.Unlock()
		if err != nil {
			return nil, waitable, err
		}
		if lease == nil && !refreshedCandidates && (!waitable || !earliest.IsZero()) {
			if err := p.refreshSelectionRuntimesThrottled(ctx, selection); err != nil {
				return nil, false, err
			}
			refreshedCandidates = true
			continue
		}
		if lease == nil {
			return lease, waitable, err
		}
		eligible, refreshErr := p.refreshAndValidateLease(ctx, lease, selection)
		if refreshErr != nil {
			releaseErr := lease.Release()
			if errors.Is(refreshErr, ErrAccountNotFound) {
				p.markStaleAccountUnavailable(lease.account)
				if selection.AccountID == "" && selection.ResourceID == "" {
					if releaseErr != nil {
						return nil, false, releaseErr
					}
					continue
				}
			}
			return nil, false, errors.Join(refreshErr, releaseErr)
		}
		if eligible {
			return lease, waitable, nil
		}
		if err := lease.Release(); err != nil {
			return nil, false, err
		}
	}
}

func (p *AccountPool) refreshAndValidateLease(
	ctx context.Context,
	lease *AccountLease,
	selection AccountSelection,
) (bool, error) {
	if lease == nil || lease.account == nil {
		return false, PoolNotReadyIn(selection.Pool, leaseReplacedReason, nil)
	}
	if lease.refreshRuntime {
		if err := p.refreshAccountRuntime(ctx, lease.account); err != nil {
			return false, err
		}
		lease.refreshRuntime = false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := lease.account
	if p.byID[account.ID] != account {
		return false, PoolNotReadyIn(selection.Pool, leaseReplacedReason, nil)
	}
	lease.modelAccessGeneration = account.modelAccessGeneration
	if resourceID := strings.TrimSpace(selection.ResourceID); resourceID != "" {
		if owner, exists := p.resources[resourceID]; !exists || owner != account.ID {
			return false, ErrResourceNotFound
		}
		if err := p.resourcePoolErrorLocked(selection.Pool, resourceID, account.ID); err != nil {
			return false, err
		}
	} else if !p.inPoolLocked(selection.Pool, account) {
		// 刷新运行态期间账户权益或号池开关（PRO_POOL、ULTRA_INCLUDE_PRO）变化、已不属于请求的号池：放弃这个账户重新选号
		return false, nil
	}
	// 这个租约自己占着的试用档复查不挡它自己（见 plan_limits.go 的 planBlockingLocked）
	p.plan.validating = lease
	supported := selection.ModelID == "" || p.channelSupportsLocked(account, lease.Channel(), selection)
	p.plan.validating = nil
	if !supported {
		return false, nil
	}
	if selection.ResourceID == "" {
		if _, active := accountCooldown(account, lease.CooldownScope(selectionAccessScope(selection)), time.Now()); active {
			return false, nil
		}
	}
	return true, nil
}

// NoEligibleError 返回没有可调度账户时的错误：支持请求的账户都不可调度（或号池为空）时为列出原因的
// AccountsNotReadyError（503）；号池中没有任何账户支持请求时为 ErrNoEligibleAccount（请求本身的原因）
func (p *AccountPool) NoEligibleError(selection AccountSelection) error {
	if p == nil {
		return PoolNotReady(poolMissingReason, nil)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.noEligibleErrorLocked(selection)
}

func (p *AccountPool) noEligibleErrorLocked(selection AccountSelection) error {
	selection.ModelID = strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	var reasons []string
	for _, account := range p.accounts {
		if account == nil || account.Config.Enabled && account.schedulingState() == AccountReady || !p.inPoolLocked(selection.Pool, account) {
			continue
		}
		if selection.ModelID != "" && !p.accountSupportsAnyChannelLocked(account, selection) {
			continue
		}
		label, ok := accountStateLabels[account.schedulingState()]
		if !ok {
			label = string(account.schedulingState())
		}
		if !account.Config.Enabled {
			label = accountStateLabels[AccountDisabled]
		}
		reason := account.ID + " " + label
		if message := strings.TrimSpace(account.stateMessageLocked()); message != "" {
			reason += "（" + message + "）"
		}
		reasons = append(reasons, reason)
	}
	if len(reasons) > 0 {
		return &AccountsNotReadyError{Reasons: reasons, Pool: selection.Pool}
	}
	if !p.hasAccountLocked(selection.Pool) {
		return p.emptyPoolErrorLocked(selection.Pool)
	}
	// 没有候选只是因为 Build 生成暂停（官网停用了 Build 通道的生成，见 build_pause.go）：只能经 Build 处理的请求说明是 Build 暂停，
	// 不按“没有账户支持”（对外 404 模型不存在）返回；错误同时满足 ErrNoEligibleAccount，换号重试照原规则处理
	if p.buildPauseBlocksLocked(selection) {
		return p.buildUnavailableErrorLocked(selection)
	}
	return ErrNoEligibleAccount
}

// emptyPoolErrorLocked 返回号池中没有任何账户时的号池暂时不可调度错误：Ultra（Pro）号池为空说明没有属于该号池的账户；
// 普通号池为空而账户池不为空，说明账户都属于其他号池、独占模式下普通路径不能使用。ULTRA_INCLUDE_PRO=true（PRO_POOL=false）时
// 原因写明 Pro 也属于 Ultra 号池；PRO_POOL=true 且有 Pro 账户时写明 Pro 只服务 /pro；两个开关都关闭时保持原文。
// PRO_POOL=false 时 Pro 号池总是为空，原因写明开关关闭。调用方持有 p.mu
func (p *AccountPool) emptyPoolErrorLocked(scope PoolScope) *AccountsNotReadyError {
	reason := emptyPoolReason
	includePro := p.rules.includePro && !p.rules.proPool
	switch {
	case scope == PoolScopePro && !p.rules.proPool:
		reason = proPoolDisabledReason
	case scope == PoolScopePro:
		reason = emptyProPoolReason
	case scope == PoolScopeUltra && includePro:
		reason = emptyUltraPoolWithProReason
	case scope == PoolScopeUltra:
		reason = emptyUltraPoolReason
	case scope == PoolScopeNormal && p.hasAccountLocked(PoolScopeAll) && includePro:
		reason = emptyNormalPoolWithProReason
	case scope == PoolScopeNormal && p.rules.proPool && p.hasAccountLocked(PoolScopePro):
		reason = emptyNormalPoolProReason
	case scope == PoolScopeNormal && p.hasAccountLocked(PoolScopeAll):
		reason = emptyNormalPoolReason
	case scope == PoolScopeNormalUltra && p.hasAccountLocked(PoolScopeAll):
		reason = emptyNormalUltraPoolReason
	}
	return &AccountsNotReadyError{Reasons: []string{reason}, Pool: scope}
}

// NoCandidateError 返回候选分组为空时的错误：有账户在冷却时按全部冷却（429，带最早恢复时间；只被需要验证账号挡住时为 Parked，
// 见 AllCoolingErrorFor），否则同 NoEligibleError
func (p *AccountPool) NoCandidateError(selection AccountSelection, groups AccountCandidateGroups) error {
	if !groups.EarliestCooldown.IsZero() {
		return p.AllCoolingErrorFor(selection, groups.EarliestCooldown)
	}
	return p.NoEligibleError(selection)
}

func (p *AccountPool) hasAccountLocked(scope PoolScope) bool {
	for _, account := range p.accounts {
		if account != nil && p.inPoolLocked(scope, account) {
			return true
		}
	}
	return false
}

// catalogMissingErrorLocked 号池里还没有任何账户的模型目录：号池为空、启动阶段目录仍在同步，或账户都需要重新登录。
// 这时无法判断模型是否存在，属于号池一侧的暂时性原因，不能按模型不存在返回
func (p *AccountPool) catalogMissingErrorLocked(scope PoolScope) error {
	if !p.hasAccountLocked(scope) {
		return p.emptyPoolErrorLocked(scope)
	}
	reasons := []string{"账户模型目录尚未加载"}
	var notReady *AccountsNotReadyError
	if errors.As(p.noEligibleErrorLocked(AccountSelection{Pool: scope}), &notReady) {
		reasons = append(reasons, notReady.Reasons...)
	}
	return &AccountsNotReadyError{Reasons: reasons, Pool: scope}
}

func (p *AccountPool) markStaleAccountUnavailable(account *Account) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if account != nil && p.byID[account.ID] == account {
		account.State = AccountUnavailable
		account.stateMessage = ErrAccountNotFound.Error()
		for resourceID, owner := range p.resources {
			if owner == account.ID {
				delete(p.resources, resourceID)
			}
		}
		clear(account.runtime.Resources)
		p.accountChangedLocked(account)
		p.notifyLocked()
	}
}

func (p *AccountPool) validateSelectionLocked(selection AccountSelection) error {
	modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	if modelID == "" {
		return nil
	}
	if !p.hasModelCatalogLocked(selection.Pool) {
		return p.catalogMissingErrorLocked(selection.Pool)
	}
	if !p.hasModelLocked(modelID, selection.Pool) {
		return fmt.Errorf("%w: %s", ErrModelNotFound, modelID)
	}
	if selection.Method != "" && !p.hasModelMethodLocked(modelID, selection.Method, selection.Pool) {
		return fmt.Errorf("%w: 模型 %s 不支持 %s", ErrModelNotFound, modelID, selection.Method)
	}
	if selection.Capability != "" && !p.hasModelCapabilityLocked(modelID, selection.Capability, selection.Pool) {
		return fmt.Errorf("%w: 模型 %s 不支持 %s", ErrModelNotFound, modelID, selection.Capability)
	}
	return nil
}

// AcquireResource 获取创建资源的固定账户
func (p *AccountPool) AcquireResource(ctx context.Context, resourceID string) (*AccountLease, error) {
	return p.AcquireFor(ctx, AccountSelection{ResourceID: resourceID})
}

// Account 返回当前租约持有的账户
func (l *AccountLease) Account() *Account {
	if l == nil {
		return nil
	}
	return l.account
}

// ModelAccessGeneration 返回租约开始时的模型资格目录代际
func (l *AccountLease) ModelAccessGeneration() uint64 {
	if l == nil {
		return 0
	}
	return l.modelAccessGeneration
}

// CheckedAt 返回当前账户请求取得租约的时间
func (l *AccountLease) CheckedAt() time.Time {
	if l == nil {
		return time.Time{}
	}
	return l.checkedAt
}

// MarkAuthenticationValid 保存当前租约确认的认证成功状态
func (l *AccountLease) MarkAuthenticationValid() error {
	return l.markAuthenticationStateAt(false, "", l.CheckedAt())
}

// MarkAuthenticationRequired 保存当前租约确认的认证失败状态
func (l *AccountLease) MarkAuthenticationRequired(reason string) error {
	return l.markAuthenticationStateAt(true, reason, l.CheckedAt())
}

// markAuthenticationValidAt 保存长连接中指定轮次的认证成功状态
func (l *AccountLease) markAuthenticationValidAt(checkedAt time.Time) error {
	return l.markAuthenticationStateAt(false, "", checkedAt)
}

// markAuthenticationRequiredAt 保存长连接中指定轮次的认证失败状态
func (l *AccountLease) markAuthenticationRequiredAt(reason string, checkedAt time.Time) error {
	return l.markAuthenticationStateAt(true, reason, checkedAt)
}

// CoolingDown 返回租约账户当前是否处于全局或指定模型的冷却
func (l *AccountLease) CoolingDown(modelID string) bool {
	if l == nil || l.account == nil {
		return false
	}
	return l.pool.AccountCoolingDown(l.account.ID, l.CooldownScope(strings.TrimPrefix(strings.TrimSpace(modelID), "models/")))
}

// AccountCoolingDown 返回账户当前是否处于全局或指定模型的冷却
func (p *AccountPool) AccountCoolingDown(accountID string, modelID string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return false
	}
	_, active := accountCooldown(account, strings.TrimPrefix(strings.TrimSpace(modelID), "models/"), time.Now())
	return active
}

// markAuthenticationStateAt 写回指定顺序时间的账户认证状态
func (l *AccountLease) markAuthenticationStateAt(required bool, reason string, checkedAt time.Time) error {
	if l == nil || l.account == nil || l.pool == nil {
		return fmt.Errorf("账户租约未初始化")
	}
	l.operation.Lock()
	authGeneration := l.authGeneration
	l.operation.Unlock()
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	l.pool.markAuthenticationLocked(l.account, authGeneration, required, reason, checkedAt)
	return nil
}

// markAuthenticationLocked 按认证代际与顺序时间写回认证结果，返回是否写入；调用方持有 p.mu。
// 登录已被替换（代际变化）或已有更晚的结果时忽略。同一时间先确认有效、后确认失效时以失效为准：
// 同一请求先输出正文、随后才返回认证失败，账户不能继续显示为就绪
func (p *AccountPool) markAuthenticationLocked(
	account *Account,
	authGeneration uint64,
	required bool,
	reason string,
	checkedAt time.Time,
) bool {
	if p.byID[account.ID] != account || authGeneration != account.authGeneration ||
		checkedAt.Before(account.authCheckedAt) {
		return false
	}
	account.authCheckedAt = checkedAt
	previous := account.State
	if !account.Config.Enabled {
		account.State = AccountDisabled
	} else if required {
		account.State = AccountAuthRequired
	} else if account.State == AccountAuthRequired && account.authHold == "" {
		// 挂着需要登录保持的账户（重启前浏览器判定需要登录，见 Account.authHold）只由 app 的显式事件放开，租约路径确认有效不改回就绪
		account.State = AccountReady
	}
	if required {
		account.stateMessage = strings.TrimSpace(reason)
	} else if account.State == AccountReady {
		account.stateMessage = ""
	}
	if account.State != previous {
		p.accountChangedLocked(account)
	}
	p.notifyLocked()
	return true
}

// SetAuthHold 挂上（reason 非空）或撤下（reason 为空）账户的需要登录保持（见 Account.authHold），返回状态是否变了：
//   - 挂上：启用、就绪的账户改为需要登录，原因为 reason；已是需要登录、没有原因的（认证文件缺签名 Cookie），或原因就是上一次保持写入的
//     （如重启恢复时的“重启前已判定 · 来源=启动 · <旧时间>”，后台复核再次确认后要换成新的来源与时间）写入 reason，其他原因不改；
//     停用账户只记下保持，启用时推导为需要登录（见 SetEnabled、SaveConfig）；
//   - 撤下：只撤下保持，不改状态（要把需要登录放开为就绪用 ReleaseAuthRequired）。
//
// 账户不存在时返回 ErrAccountNotFound
func (p *AccountPool) SetAuthHold(accountID string, reason string) (bool, error) {
	if p == nil {
		return false, ErrAccountNotFound
	}
	reason = strings.TrimSpace(reason)
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return false, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	previous := account.authHold
	account.authHold = reason
	if reason == "" || !account.Config.Enabled {
		return false, nil
	}
	switch {
	case account.State == AccountReady:
		account.State = AccountAuthRequired
		account.stateMessage = reason
		// 之前开始、较晚返回的租约结果不能把它改回就绪（与管理操作写入的认证结果相同）
		account.authCheckedAt = time.Now().UTC()
		p.accountChangedLocked(account)
		p.notifyLocked()
		return true, nil
	case account.State == AccountAuthRequired && account.stateMessage != reason &&
		(strings.TrimSpace(account.stateMessage) == "" || previous != "" && account.stateMessage == previous):
		account.stateMessage = reason
		p.accountChangedLocked(account)
		p.notifyLocked()
	}
	return false, nil
}

// ReleaseAuthRequired 撤下账户的需要登录保持；启用、需要登录的账户按认证状态重新推导（签名 Cookie 齐全为就绪），原因清空，
// 返回是否由需要登录变为就绪。app 的显式恢复事件（管理验证通过、浏览器重新登录、重新上传、续签成功、管理员解除等，见 app/auth_required.go）
// 用它放开重启前判定、挂着保持的账户，以及运行中按接口证据标为需要登录的账户。账户不存在时返回 ErrAccountNotFound
func (p *AccountPool) ReleaseAuthRequired(accountID string) (bool, error) {
	if p == nil {
		return false, ErrAccountNotFound
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return false, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	account.authHold = ""
	if !account.Config.Enabled || account.State != AccountAuthRequired {
		return false, nil
	}
	account.State = initialAccountState(account.Config, account.StorageState)
	account.stateMessage = ""
	account.authCheckedAt = time.Now().UTC()
	p.accountChangedLocked(account)
	p.notifyLocked()
	return account.State == AccountReady, nil
}

// AuthHold 返回账户的需要登录保持的原因（见 Account.authHold），没有保持或账户不存在时为空
func (p *AccountPool) AuthHold(accountID string) string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return ""
	}
	return account.authHold
}

// AuthHeldAccountIDs 返回挂着需要登录保持的账户（见 Account.authHold，含停用账户），按账户 ID 排序：app 据此放开登记表里已没有对应记录的保持
// （进程内重建时两代生成服务共用记录、各有各的账户池，见 app/auth_required.go 的 releaseOrphanHolds）
func (p *AccountPool) AuthHeldAccountIDs() []string {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	held := make([]string, 0)
	for _, account := range p.accounts {
		if account != nil && account.authHold != "" {
			held = append(held, account.ID)
		}
	}
	slices.Sort(held)
	return held
}

// AuthGeneration 返回账户当前的认证代际；账户不存在时返回 0
func (p *AccountPool) AuthGeneration(accountID string) uint64 {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return 0
	}
	return account.authGeneration
}

// MarkAuthenticationRequiredIfGeneration 在没有请求租约的路径（预热启动 Worker）写回认证失败：
// 与租约写回使用同一顺序规则，generation 为开始前读取的认证代际，期间保存过新登录时不写入。返回是否写入
func (p *AccountPool) MarkAuthenticationRequiredIfGeneration(
	accountID string,
	generation uint64,
	checkedAt time.Time,
	reason string,
) (bool, error) {
	if p == nil {
		return false, ErrAccountNotFound
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return false, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	return p.markAuthenticationLocked(account, generation, true, reason, checkedAt.UTC()), nil
}

// ModelAccessGeneration 返回账户当前模型资格目录代际
func (p *AccountPool) ModelAccessGeneration(accountID string) uint64 {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return 0
	}
	return account.modelAccessGeneration
}

// SaveStorageState 在租约内原子写回认证状态
func (l *AccountLease) SaveStorageState(state StorageState) error {
	return l.saveStorageState(state, false)
}

// SaveLoadedStorageState 与 SaveStorageState 相同，state 是从外部认证文件（目录扫描发现的重新上传）读入的，digest 为那个文件原始内容的
// 指纹：保存后记下它，之后原样重新上传同一份文件时能认出来（见 StorageFileKnown）。磁盘上已经逐字节是要写的内容时不重写文件，
// 只推进认证代际（见 writeStorageUnlessSameLocked）：共用账户目录的进程各自载入同一次上传时不再互相触发
func (l *AccountLease) SaveLoadedStorageState(state StorageState, digest StorageDigest) error {
	if err := l.saveStorageState(state, true); err != nil {
		return err
	}
	l.account.storageLoaded.Store(&digest)
	return nil
}

// saveStorageState 为 SaveStorageState 与 SaveLoadedStorageState 的实现；unlessSame 为真时磁盘上已经是这份内容就不重写文件
func (l *AccountLease) saveStorageState(state StorageState, unlessSame bool) error {
	if l == nil || l.account == nil || l.pool == nil {
		return fmt.Errorf("账户租约未初始化")
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	if l.account.storageFrozen.Load() {
		// 生成服务已关闭（见 FreezeStorageWrites）：新登录不能只改内存、不落盘
		return ErrStorageWritesFrozen
	}
	write := l.account.writeStorageLocked
	if unlessSame {
		write = l.account.writeStorageUnlessSameLocked
	}
	if err := write(state); err != nil {
		return err
	}
	l.pool.mu.Lock()
	l.account.StorageState = state
	// 保存新的登录状态（管理端重新登录、目录监视载入新文件）与续签一样推进认证代际：
	// 在此之前开始的租约导出的旧 Cookie 不能再写回覆盖新登录（见 authRefreshedSinceLease）
	l.account.authGeneration++
	l.authGeneration = l.account.authGeneration
	l.account.authCheckedAt = time.Time{}
	l.pool.mu.Unlock()
	return nil
}

// WaitForAuthRefresh 在 BeginAuthRefresh 之后等待同账户的其他正常请求结束，或复用其他租约已经提交的新认证：
// 续签会重置账户的 WAA runtime，正在流式输出的请求不能被打断。正在等待同账户 Worker 启动结束的租约（BeginOpeningWait）
// 不用 runtime，不算要等的请求：冷启动时续签多半就在那次启动里，原先两边互相等到上限（app 层 12 秒）。
// 调用方仍必须给 ctx 设上限作兜底（标记之外的等待，例如租约在 Worker 启动前的其他环节）
func (l *AccountLease) WaitForAuthRefresh(ctx context.Context) error {
	if l == nil || l.account == nil || l.pool == nil {
		return fmt.Errorf("账户租约未初始化")
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		l.operation.Lock()
		generation := l.authGeneration
		l.operation.Unlock()
		l.pool.mu.Lock()
		ready := l.exclusive || generation != l.account.authGeneration ||
			l.account.active <= l.account.authRefreshers+l.account.openingWaiters
		changed := l.pool.changed
		l.pool.mu.Unlock()
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

// BeginOpeningWait 把租约标记为正在等待同账户的 Worker 启动结束（app 层 ensureWorker 等 openings 时），期间
// WaitForAuthRefresh 不等它：它还没拿到 Worker、不用 WAA runtime，续签重置 runtime 打断不了它。返回的函数撤销标记，
// 可重复调用；租约释放时标记一并撤销（不会留下多计的等待者，让续签误以为其他请求都已结束）。独占租约与已释放的租约不计
func (l *AccountLease) BeginOpeningWait() func() {
	if l == nil || l.account == nil || l.pool == nil {
		return func() {}
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	if l.released || l.exclusive {
		return func() {}
	}
	l.openingWaits++
	l.account.openingWaiters++
	l.pool.notifyLocked()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.pool.mu.Lock()
			defer l.pool.mu.Unlock()
			if l.openingWaits == 0 {
				return
			}
			l.openingWaits--
			if l.account.openingWaiters > 0 {
				l.account.openingWaiters--
			}
			l.pool.notifyLocked()
		})
	}
}

// RefreshStorageState 保证并发认证失效只提交一次
func (l *AccountLease) RefreshStorageState(
	update func(*StorageState) error,
	prepareCommit func() (func(bool), error),
) error {
	if l == nil || l.account == nil || l.pool == nil || update == nil || prepareCommit == nil {
		return fmt.Errorf("账户租约未初始化")
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	if l.account.storageFrozen.Load() {
		// 生成服务已关闭（见 FreezeStorageWrites）：续签的新 Cookie 不能只改内存、不落盘，否则提交回调会把登记表的登录签名改成磁盘上没有的那个
		return ErrStorageWritesFrozen
	}
	l.pool.mu.Lock()
	currentGeneration := l.account.authGeneration
	l.pool.mu.Unlock()
	if l.authGeneration != currentGeneration {
		l.authGeneration = currentGeneration
		return nil
	}
	state, err := l.pool.loadStorageLocked(l.account)
	if err != nil {
		return err
	}
	if err := update(&state); err != nil {
		return err
	}
	finishCommit, err := prepareCommit()
	if err != nil {
		return err
	}
	if err := l.account.writeStorageLocked(state); err != nil {
		finishCommit(false)
		return err
	}
	l.pool.mu.Lock()
	l.account.StorageState = state
	l.account.authGeneration++
	l.authGeneration = l.account.authGeneration
	l.account.authCheckedAt = time.Time{}
	l.pool.mu.Unlock()
	finishCommit(true)
	return nil
}

// BeginAuthRefresh 为当前账户取得认证刷新独占窗口
func (l *AccountLease) BeginAuthRefresh() (func(), bool) {
	if l == nil || l.account == nil || l.pool == nil {
		return nil, false
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	l.pool.mu.Lock()
	if l.released {
		l.pool.mu.Unlock()
		return nil, false
	}
	if l.exclusive {
		l.pool.mu.Unlock()
		return func() {}, true
	}
	if l.account.exclusive {
		l.pool.mu.Unlock()
		return nil, false
	}
	l.account.authRefreshers++
	l.pool.busyChangedLocked(l.account)
	l.pool.notifyLocked()
	l.pool.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.pool.mu.Lock()
			if l.account.authRefreshers > 0 {
				l.account.authRefreshers--
			}
			l.pool.busyChangedLocked(l.account)
			l.pool.notifyLocked()
			l.pool.mu.Unlock()
		})
	}, true
}

// SaveConfig 在租约内原子写回账户固定配置。写之前核对账户文件还在（与 SetEnabled、EnableLoadedAccount 相同）：账户目录在程序外
// 被删除（rsync 整体替换、手工删除）或 storage-state.json 已不在时返回 ErrAccountNotFound、不写文件，内存里的配置也不变。
// 原先不核对就写，把目录建了回来、里面只有 account.json，目录扫描载入不了，同一邮箱再添加时又被它挡住
func (l *AccountLease) SaveConfig(value AccountConfig) error {
	if l == nil || l.account == nil || l.pool == nil {
		return fmt.Errorf("账户租约未初始化")
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	if err := validatePersistentAccountFiles(l.account); err != nil {
		return err
	}
	if err := writeAccountConfig(l.account.ConfigPath, value); err != nil {
		return err
	}
	l.pool.mu.Lock()
	wasDisabled := l.account.State == AccountDisabled
	l.account.Config = value
	// 代理变化时换出口通道；在途租约的预占记在各自租约的通道上，释放时退还原通道
	l.pool.attachEgressLocked(l.account)
	if !value.Enabled {
		l.account.State = AccountDisabled
		l.account.stateMessage = ""
	} else if wasDisabled {
		l.account.reenableLocked()
	}
	// 启用状态影响模型可用通道的统计与候选资格
	l.pool.eligibilityVersion++
	l.pool.accountChangedLocked(l.account)
	l.pool.notifyLocked()
	l.pool.mu.Unlock()
	return nil
}

// ReloadStorageState 在租约内重新读取认证状态
func (l *AccountLease) ReloadStorageState() (StorageState, error) {
	if l == nil || l.account == nil || l.pool == nil {
		return StorageState{}, fmt.Errorf("账户租约未初始化")
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return StorageState{}, fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	// 有暂存的轮换 Cookie 时取暂存状态（见 cookie_write.go）：Go 通道发出的 Cookie 与每次都写盘时相同
	state, err := l.pool.loadStorageLocked(l.account)
	if err != nil {
		return StorageState{}, err
	}
	if l.pool.usableLoginReplaced(l.account, state) {
		// 磁盘上的认证文件已被外部换成另一个能用的登录（重新上传了新登录，扫描还没载入）：这次照样按磁盘返回（与原来相同），但不读进
		// 内存。原先把新文件直接读进内存，内存与磁盘的登录签名一致了，扫描再也看不出这次重新上传（不关旧浏览器、不推进代际、
		// 不清除 403 登记、不排队验证），旧浏览器随后写回的 Cookie 又把新登录盖掉
		return state, nil
	}
	l.pool.mu.Lock()
	l.account.StorageState = state
	l.pool.mu.Unlock()
	return state, nil
}

// ReplaceCookies 把固定指纹浏览器当前的 Cookie 合并进账户最新持久状态（见 mergeStateCookies：按 name、domain、path 新值覆盖旧值，
// 浏览器没有导出的旧 Cookie 保留）。原先整份替换：浏览器导出缺某些 Cookie 时，磁盘上 Go 通道（GenerateAccessToken、
// GetAiStudioBenefitTier、目录同步）要用的 Cookie 跟着丢了
func (l *AccountLease) ReplaceCookies(cookies []StateCookie) error {
	if l == nil || l.account == nil || l.pool == nil {
		return fmt.Errorf("账户租约未初始化")
	}
	if len(cookies) == 0 {
		return nil
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	if l.authRefreshedSinceLease() {
		// 本租约开始后账户已续签：这些 Cookie 来自续签前的浏览器会话，写回会覆盖刚续签的登录态，
		// 让账户卡在需要登录。旧浏览器会随续签被重建，直接丢弃
		return nil
	}
	previous, err := l.pool.loadStorageLocked(l.account)
	if err != nil {
		return err
	}
	if l.pool.usableLoginReplaced(l.account, previous) {
		// 磁盘上的认证文件已被外部换成另一个能用的登录（重新上传了新登录，扫描还没载入，同 MergeBrowserCookies）：浏览器里是旧登录的
		// Cookie，原先按浏览器的值覆盖磁盘并立即写盘，新登录的签名 Cookie 被旧登录的顶掉，之后扫描只看到本服务自己写的文件，
		// 这次重新上传整个丢失。不写回，由扫描载入新登录、关闭这个旧浏览器
		return nil
	}
	state := cloneStorageState(previous)
	state.Cookies = mergeStateCookies(previous.Cookies, cookies, time.Now())
	// 只有轮换 Cookie 变化且 30 秒内写过盘时暂存、到间隔再写（见 cookie_write.go）；其他变化立即写
	if err := l.pool.persistCookiesLocked(l.account, previous, state); err != nil {
		return err
	}
	l.pool.mu.Lock()
	l.account.StorageState = state
	l.pool.mu.Unlock()
	return nil
}

// MergeBrowserCookies 在没有请求租约的路径（Worker 启动完成）把浏览器 Cookie 合并进账户持久状态，返回是否写入：
// generation 为启动前读取的认证代际，期间保存过新登录或续签（代际变化）时不写，免得旧浏览器会话的 Cookie 盖住新登录。
// 磁盘上的认证文件已被外部换成另一个登录、扫描还没载入时同样不写（见 externalLoginReplaced）。
// 浏览器 Cookie 与磁盘相同时不写文件。合并规则同 ReplaceCookies
func (p *AccountPool) MergeBrowserCookies(accountID string, generation uint64, cookies []StateCookie) (bool, error) {
	if p == nil {
		return false, ErrAccountNotFound
	}
	if len(cookies) == 0 {
		return false, nil
	}
	p.mu.Lock()
	account := p.byID[strings.TrimSpace(accountID)]
	p.mu.Unlock()
	if account == nil {
		return false, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	p.mu.Lock()
	current := p.byID[account.ID] == account && account.authGeneration == generation
	p.mu.Unlock()
	if !current {
		return false, nil
	}
	state, err := p.loadStorageLocked(account)
	if err != nil {
		return false, err
	}
	if p.externalLoginReplaced(account, state) {
		return false, nil
	}
	merged := mergeStateCookies(state.Cookies, cookies, time.Now())
	if slices.EqualFunc(merged, state.Cookies, func(left, right StateCookie) bool { return left == right }) {
		return false, nil
	}
	state.Cookies = merged
	if err := account.writeStorageLocked(state); err != nil {
		return false, err
	}
	p.mu.Lock()
	account.StorageState = state
	p.mu.Unlock()
	return true, nil
}

// externalLoginReplaced 判断磁盘上的认证文件是否已被外部换成另一个登录（登录签名 Cookie 与内存不同），调用方持有 storageMu、
// state 为刚读入的磁盘内容。认证代际只在扫描载入或管理端保存时推进：外部直接替换认证文件（重新上传）之后，扫描要等文件稳定
// 再加一轮扫描间隔才载入，这期间完成的 Worker 启动代际检查仍然通过。原先照常写回并把内存改成磁盘内容：旧浏览器的 Cookie 盖住
// 新登录的签名 Cookie、旧浏览器的 localStorage 盖住新登录的，内存与磁盘的登录签名又一致，扫描再也发现不了这次重新上传
// （推进代际、清除 403 登记、恢复需要登录的账户等全部丢失）。是时记下账户（同 MergeSetCookieHeaders），由扫描载入
func (p *AccountPool) externalLoginReplaced(account *Account, state StorageState) bool {
	differs, _ := p.externalLogin(account, state)
	return differs
}

// usableLoginReplaced 与 externalLoginReplaced 相同，只是磁盘上的新文件还要能签名（有效的登录签名 Cookie 齐全）才算被换成了另一个登录。
// 每个请求都会经过的回写与读取（ReplaceCookies、MergeSetCookieHeaders、ReloadStorageState）用它：换上的文件不能用时照原来的方式合并，
// 浏览器里能用的登录随之写回，不会因为一份坏文件一直跳过回写、每轮扫描都重新载入失败一次
func (p *AccountPool) usableLoginReplaced(account *Account, state StorageState) bool {
	_, usable := p.externalLogin(account, state)
	return usable
}

// externalLogin 对照磁盘上的认证文件 state 与内存里的登录状态（调用方持有 storageMu）：differs 为登录签名 Cookie 不同（这时记下账户，
// 由扫描载入），usable 为不同并且 state 能签名
func (p *AccountPool) externalLogin(account *Account, state StorageState) (differs bool, usable bool) {
	p.mu.Lock()
	memory := account.StorageState
	p.mu.Unlock()
	if LoginIdentity(state) == LoginIdentity(memory) {
		return false, false
	}
	externalLoginChanges.Store(account.ID, struct{}{})
	_, err := NewSigner().Sign(state)
	return true, err == nil
}

// BrowserLocalStorageOrigin 为 Worker 启动后写回 localStorage 的唯一 origin（见 MergeBrowserLocalStorage）
const BrowserLocalStorageOrigin = aiStudioOrigin

// BrowserLocalStorageLimit 为 Worker 启动后写回的单个 origin localStorage 的总大小上限（键名与值的字节数之和）
const BrowserLocalStorageLimit = 512 << 10

// ErrBrowserLocalStorageTooLarge 表示浏览器导出的 localStorage 超过 BrowserLocalStorageLimit，没有写回
var ErrBrowserLocalStorageTooLarge = errors.New("浏览器 localStorage 超过写回上限")

// MergeBrowserLocalStorage 在没有请求租约的路径（Worker 启动完成）把浏览器里 BrowserLocalStorageOrigin 的 localStorage 写回账户持久状态，
// 返回是否写入：替换该 origin 的全部项（浏览器里的值以保存的值为起点、经网页自己写入与升级，是权威版本），其他 origin 原样保留；
// 其他 origin 返回错误、不写。原先 localStorage 从不写回，老账号每次启动都带着登录当天的旧设置。generation 规则同 MergeBrowserCookies
// （期间保存过新登录或续签时不写，磁盘上已被外部换成另一个登录时也不写）；浏览器没有导出任何项时不写（不凭一次空读删掉保存的值）；
// 与磁盘相同时不写文件；总大小超过 BrowserLocalStorageLimit 时不写，返回 ErrBrowserLocalStorageTooLarge（文案只含大小，不含值）
func (p *AccountPool) MergeBrowserLocalStorage(accountID string, generation uint64, origin StorageOrigin) (bool, error) {
	if p == nil {
		return false, ErrAccountNotFound
	}
	if len(origin.LocalStorage) == 0 {
		return false, nil
	}
	if origin.Origin != BrowserLocalStorageOrigin {
		return false, fmt.Errorf("只写回 %s 的 localStorage，收到 %s", BrowserLocalStorageOrigin, origin.Origin)
	}
	size := 0
	for _, item := range origin.LocalStorage {
		size += len(item.Name) + len(item.Value)
	}
	if size > BrowserLocalStorageLimit {
		return false, fmt.Errorf("%w（origin=%s，大小=%d 字节，上限=%d 字节）", ErrBrowserLocalStorageTooLarge, origin.Origin, size, BrowserLocalStorageLimit)
	}
	p.mu.Lock()
	account := p.byID[strings.TrimSpace(accountID)]
	p.mu.Unlock()
	if account == nil {
		return false, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	account.storageMu.Lock()
	defer account.storageMu.Unlock()
	p.mu.Lock()
	current := p.byID[account.ID] == account && account.authGeneration == generation
	p.mu.Unlock()
	if !current {
		return false, nil
	}
	state, err := p.loadStorageLocked(account)
	if err != nil {
		return false, err
	}
	if p.externalLoginReplaced(account, state) {
		return false, nil
	}
	fresh := StorageOrigin{Origin: origin.Origin, LocalStorage: slices.Clone(origin.LocalStorage)}
	merged := replaceStorageOrigin(state.Origins, fresh)
	if slices.EqualFunc(merged, state.Origins, func(left, right StorageOrigin) bool {
		return left.Origin == right.Origin && slices.Equal(left.LocalStorage, right.LocalStorage)
	}) {
		return false, nil
	}
	state.Origins = merged
	if err := account.writeStorageLocked(state); err != nil {
		return false, err
	}
	p.mu.Lock()
	account.StorageState = state
	p.mu.Unlock()
	return true, nil
}

// replaceStorageOrigin 用 fresh 替换同一 origin 的项：放在原来第一次出现的位置（重复的同 origin 项合并掉），没有时追加到末尾；
// 其他 origin 保持原样与原顺序
func replaceStorageOrigin(origins []StorageOrigin, fresh StorageOrigin) []StorageOrigin {
	merged := make([]StorageOrigin, 0, len(origins)+1)
	placed := false
	for _, origin := range origins {
		if origin.Origin != fresh.Origin {
			merged = append(merged, origin)
			continue
		}
		if !placed {
			merged = append(merged, fresh)
			placed = true
		}
	}
	if !placed {
		merged = append(merged, fresh)
	}
	return merged
}

// stateCookieKey 为 Cookie 的身份：同名 Cookie 在不同 domain、path 下是不同的 Cookie
type stateCookieKey struct{ name, domain, path string }

// mergeStateCookies 按 (name, domain, path) 合并：浏览器的新值覆盖旧值、新增的追加；浏览器没有导出的旧 Cookie 保留，
// 但已过期的（Expires>0 且早于 now）丢掉。结果先按旧顺序、再按新 Cookie 的顺序排列。
//
// 没有导出的旧 Cookie 另有一种丢掉：域不带前导点（如 google.com）、不带分区键，而导出里有同名同路径、域为点加这个域（.google.com）
// 的条目。这是 WAA_BACKEND=go 的情形：Go 运行时自己保留一份 Cookie，只有不带点条目的 Cookie 轮换时，Set-Cookie 合并的第二遍
// （matchSetCookie）把它原地改存为 .google.com，导出里只剩带点的新值。照原来的规则保留不带点的旧条目、把带点的追加在后，
// 认证文件里旧值排在前面，Go 通道的签名（CookieValue 同路径取下标最小的一条）从此取到旧值，Cookie 头里两个值都发、旧值在前。
// 浏览器后端：installCookies 把不带点的条目装成浏览器里的 host-only Cookie，导出时照样带着它，按上面的规则替换、不丢，
// 只有浏览器里已经没有它（如被服务器删掉）时才丢，与浏览器一致。只有这一个方向：带点的旧条目没有导出、导出了不带点的同名条目时
// 照旧保留。go 模式下 Go 通道先于运行时轮换、或运行时改存之前的导出晚于之后的导出写回，也是这个方向：两条都留、不带点的旧值追加在后，
// 签名取到新值，Cookie 头里旧值排在第二；之后运行时那一份带着带点的条目写回时按上面的规则丢掉，先重启（运行时载入两条）就一直留着。
// 带分区键的条目 Set-Cookie 合并从不匹配（Go 运行时不会改写它），照旧保留
func mergeStateCookies(previous []StateCookie, fresh []StateCookie, now time.Time) []StateCookie {
	latest := make(map[stateCookieKey]StateCookie, len(fresh))
	order := make([]stateCookieKey, 0, len(fresh))
	for _, cookie := range fresh {
		key := stateCookieKey{cookie.Name, strings.ToLower(cookie.Domain), cookie.Path}
		if _, seen := latest[key]; !seen {
			order = append(order, key)
		}
		latest[key] = cookie
	}
	expiry := float64(now.Unix())
	merged := make([]StateCookie, 0, len(previous)+len(fresh))
	used := make(map[stateCookieKey]struct{}, len(fresh))
	for _, cookie := range previous {
		key := stateCookieKey{cookie.Name, strings.ToLower(cookie.Domain), cookie.Path}
		if replacement, ok := latest[key]; ok {
			if _, done := used[key]; !done {
				merged = append(merged, replacement)
				used[key] = struct{}{}
			}
			continue
		}
		if cookie.Expires > 0 && cookie.Expires < expiry {
			continue
		}
		if cookie.PartitionKey == "" && !strings.HasPrefix(key.domain, ".") {
			if _, dotted := latest[stateCookieKey{key.name, "." + key.domain, key.path}]; dotted {
				continue
			}
		}
		merged = append(merged, cookie)
	}
	for _, key := range order {
		if _, done := used[key]; !done {
			merged = append(merged, latest[key])
		}
	}
	return merged
}

// BindResource 将资源固定到当前租约账户
func (l *AccountLease) BindResource(resourceID string, kind string) error {
	if l == nil || l.account == nil || l.pool == nil {
		return fmt.Errorf("账户租约未初始化")
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.pool.BindResourceKind(resourceID, l.account.ID, kind)
}

// BindVideoOperation 保存视频任务账户与公开对象元数据
func (l *AccountLease) BindVideoOperation(
	ctx context.Context,
	resourceID string,
	metadata VideoResourceMetadata,
) (ResourceBinding, error) {
	if l == nil || l.account == nil || l.pool == nil {
		return ResourceBinding{}, fmt.Errorf("账户租约未初始化")
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return ResourceBinding{}, fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.pool.bindVideoOperation(ctx, resourceID, l.account.ID, metadata)
}

// VideoOperationBinding 返回当前账户持有的视频任务元数据
func (l *AccountLease) VideoOperationBinding(resourceID string) (ResourceBinding, error) {
	if l == nil || l.account == nil || l.pool == nil {
		return ResourceBinding{}, fmt.Errorf("账户租约未初始化")
	}
	resourceID = strings.TrimSpace(resourceID)
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	if l.pool.byID[l.account.ID] != l.account || l.pool.resources[resourceID] != l.account.ID {
		return ResourceBinding{}, fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
	}
	binding, exists := l.account.runtime.Resources[resourceID]
	if !exists || binding.Kind != "video-operation" || binding.Video == nil {
		return ResourceBinding{}, fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
	}
	metadata := *binding.Video
	binding.Video = &metadata
	return binding, nil
}

// ReplaceResource 原子替换当前租约账户的单个资源绑定
func (l *AccountLease) ReplaceResource(previousResourceID string, resourceID string, kind string) error {
	if l == nil || l.account == nil || l.pool == nil {
		return fmt.Errorf("账户租约未初始化")
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	return l.pool.replaceResource(previousResourceID, resourceID, l.account.ID, kind)
}

// authRefreshedSinceLease 判断本租约开始（或最近一次采用续签结果）之后账户是否又完成了续签；调用方持有 storageMu
func (l *AccountLease) authRefreshedSinceLease() bool {
	l.pool.mu.Lock()
	defer l.pool.mu.Unlock()
	return l.authGeneration != l.account.authGeneration
}

// MergeSetCookieHeaders 将响应 Cookie 合并到账户最新持久状态
func (l *AccountLease) MergeSetCookieHeaders(headers []string, requestURL string, now time.Time) error {
	if l == nil || l.account == nil || l.pool == nil {
		return fmt.Errorf("账户租约未初始化")
	}
	l.operation.Lock()
	defer l.operation.Unlock()
	if l.released {
		return fmt.Errorf("账户租约已释放")
	}
	l.account.storageMu.Lock()
	defer l.account.storageMu.Unlock()
	if l.authRefreshedSinceLease() {
		// 响应属于续签前的会话，合并它的 Set-Cookie 会用旧会话的轮换值覆盖新登录态
		return nil
	}
	previous, err := l.pool.loadStorageLocked(l.account)
	if err != nil {
		return err
	}
	// 磁盘上的登录 Cookie 已被外部更新（与内存不同）：记下来，由账户目录扫描在账户空闲时重启它的浏览器，
	// 让浏览器与签名用同一份新 Cookie（见 externalLogin）。换上的是另一个能用的登录时不合并：这次响应属于内存里的旧登录会话，
	// 原先照样把旧会话的轮换 Cookie（__Secure-1PSIDTS 等）写进新登录的文件，扫描随后载入的新登录带着旧会话的 Cookie
	if _, usable := l.pool.externalLogin(l.account, previous); usable {
		return nil
	}
	state := cloneStorageState(previous)
	if err := state.MergeSetCookieHeaders(headers, requestURL, now); err != nil {
		return err
	}
	// 只有轮换 Cookie 变化且 30 秒内写过盘时暂存（见 cookie_write.go）
	if err := l.pool.persistCookiesLocked(l.account, previous, state); err != nil {
		return err
	}
	l.pool.mu.Lock()
	l.account.StorageState = state
	l.pool.mu.Unlock()
	return nil
}

// Release 释放账户文件和进程内租约
func (l *AccountLease) Release() error {
	if l == nil {
		return nil
	}
	l.once.Do(func() {
		l.operation.Lock()
		defer l.operation.Unlock()
		l.released = true
		l.pool.mu.Lock()
		l.releaseLocked()
		l.pool.mu.Unlock()
	})
	return l.err
}

// ReleaseToExclusiveReservation 释放租约，并在同一次加锁内为该账户登记独占等待（见 AccountReservation）。
// 用于关闭出错的 Worker：请求释放自己的租约后要等账户上其他请求结束才能关闭，原先先释放、再由 AcquireAccount 另行登记，
// 释放唤醒的排队请求可能在两者之间取得这个账户，落到坏掉的 Worker 上（Worker 已失败时还会原地替换浏览器、切断同账户进行中的流）；
// 现在排队请求被唤醒时看到的已经是登记后的账户。租约已释放时返回错误、不登记；释放账户文件锁失败时已经登记，与错误一起返回
func (l *AccountLease) ReleaseToExclusiveReservation() (*AccountReservation, error) {
	if l == nil || l.pool == nil || l.account == nil {
		return nil, fmt.Errorf("账户租约未初始化")
	}
	var reservation *AccountReservation
	l.once.Do(func() {
		l.operation.Lock()
		defer l.operation.Unlock()
		l.released = true
		l.pool.mu.Lock()
		reservation = l.pool.reserveLocked(l.account)
		l.releaseLocked()
		l.pool.mu.Unlock()
	})
	if reservation == nil {
		return nil, fmt.Errorf("账户租约已释放")
	}
	return reservation, l.err
}

// releaseLocked 归还租约占用的槽位或独占状态，账户空闲时释放账户文件锁（调用方持有 l.operation 与 p.mu）
func (l *AccountLease) releaseLocked() {
	if l.exclusive {
		l.account.exclusive = false
	} else if l.account.active > 0 {
		l.account.active--
	}
	l.pool.busyChangedLocked(l.account)
	if !l.exclusive && l.account.active == 0 {
		// 普通租约全部释放：记下最近活动时间（独占租约是管理与关闭操作，取得时也不更新 LastUsed）
		l.account.lastReleased = time.Now()
	}
	if l.account.active == 0 && !l.account.exclusive && l.account.authRefreshers == 0 && l.account.leaseLock != nil {
		if err := l.account.leaseLock.Unlock(); err != nil {
			l.err = err
		}
		l.account.leaseLock = nil
		l.account.leasePath = ""
	}
	// 没有发出的生成租约退还每分钟名额与出口通道的预占（独占租约没有预占）
	l.releaseRateLocked()
	l.releaseEgressLocked(time.Now().UnixNano())
	if l.longOutput {
		l.longOutput = false
		if l.account.longOutputs > 0 {
			l.account.longOutputs--
		}
	}
	if l.openingWaits > 0 {
		l.account.openingWaiters = max(l.account.openingWaiters-l.openingWaits, 0)
		l.openingWaits = 0
	}
	if l.planProbe != "" {
		l.pool.planEndProbeLocked(l)
	}
	l.pool.notifyLocked()
}

// SetCatalog 替换账户的权益等级与实时模型目录
func (p *AccountPool) SetCatalog(accountID string, tier BenefitTier, models []Model) error {
	fingerprint, err := accountCatalogFingerprint(tier, models)
	if err != nil {
		return err
	}
	// 目录按内容共用一份（见 catalog_intern.go）：锁外取得；内容与上次相同时就是账户现在的切片。下面是否变化仍拿原始入参比较
	shared := p.internCatalog(models)
	_, err = p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		previousGeneration := account.modelAccessGeneration
		firstCatalog := account.initializedAt.IsZero()
		tierChanged := account.BenefitTier != tier
		catalogChanged := !firstCatalog && catalogEntriesChanged(account.Models, models)
		runtimeChanged := runtimeState.CatalogFingerprint != fingerprint || runtimeState.BenefitTier != tier
		persistedCatalogChanged := firstCatalog && runtimeState.CatalogFingerprint != fingerprint
		if tierChanged || persistedCatalogChanged {
			runtimeChanged = runtimeChanged || len(runtimeState.ModelAccess) > 0
			clear(runtimeState.ModelAccess)
		} else if !firstCatalog {
			for modelID := range runtimeState.ModelAccess {
				catalogModelID := modelAccessCatalogModelID(account.Models, models, modelID)
				if modelCatalogEntryChanged(account.Models, models, catalogModelID) && catalogChanged {
					delete(runtimeState.ModelAccess, modelID)
					runtimeChanged = true
				}
			}
		}
		// 试用档记录：权益档变了清除全部，到期的长记录标为待复查（见 plan_limits.go）；在写入新权益之前比较
		if p.planCatalogLocked(runtimeState, tier, time.Now()) {
			runtimeChanged = true
		}
		runtimeState.BenefitTier = tier
		runtimeState.CatalogFingerprint = fingerprint
		return runtimeChanged, func(account *Account) {
			if (firstCatalog || tierChanged || catalogChanged) && account.modelAccessGeneration == previousGeneration {
				account.modelAccessGeneration++
			}
			account.BenefitTier = tier
			account.Models = shared
			setCatalogKeyLocked(account, fingerprint)
			p.catalogVersion++
			if firstCatalog || tierChanged || catalogChanged {
				// 目录内容或权益确实变了才让按版本缓存的目录派生结果重建；目录同步大多数时候返回相同内容
				p.eligibilityVersion++
			}
			account.initializedAt = time.Now()
			if account.State == AccountUnavailable {
				account.State = AccountReady
				account.stateMessage = ""
				if account.authHold != "" {
					// 挂着需要登录保持（重启前浏览器判定需要登录）：目录同步成功不说明浏览器能登录
					account.State = AccountAuthRequired
					account.stateMessage = account.authHold
				}
			}
			p.accountChangedLocked(account)
		}, nil
	})
	if err != nil {
		return err
	}
	return nil
}

// MarkModelAccessVerifiedIfGeneration 保存当前目录代际中的模型生成成功记录
func (p *AccountPool) MarkModelAccessVerifiedIfGeneration(
	accountID string,
	modelID string,
	generation uint64,
	checkedAt time.Time,
) (bool, error) {
	return p.markModelAccessVerified(accountID, modelID, generation, checkedAt)
}

// ForgetModelAccessVerifiedIfGeneration 删除当前目录代际中过期的模型成功记录
func (p *AccountPool) ForgetModelAccessVerifiedIfGeneration(
	accountID string,
	modelID string,
	generation uint64,
	checkedAt time.Time,
) (bool, error) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return false, fmt.Errorf("模型 ID 不能为空")
	}
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return false, fmt.Errorf("模型资格检查时间不能为空")
	}
	forgotten := false
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if generation != account.modelAccessGeneration {
			return false, nil, nil
		}
		canonicalModelID := canonicalAccountModelID(account, modelID)
		current := runtimeState.ModelAccess[canonicalModelID]
		if !current.CheckedAt.Before(checkedAt) {
			return false, nil, nil
		}
		forgotten = current.State == ModelAccessVerified
		runtimeState.ModelAccess[canonicalModelID] = ModelAccess{CheckedAt: checkedAt}
		return true, nil, nil
	})
	return forgotten, err
}

func (p *AccountPool) markModelAccessVerified(
	accountID string,
	modelID string,
	generation uint64,
	checkedAt time.Time,
) (bool, error) {
	changed, _, err := p.markModelAccessVerifiedClearing(accountID, modelID, generation, checkedAt)
	return changed, err
}

// markModelAccessVerifiedClearing 与 markModelAccessVerified 相同，另外清零这次成功所在通道的连续限流档位（见 rate_strike.go）：
// modelID 为成功记录的作用域（Build 为 build:<模型>），档位最近一次失败早于这次租约时才清，返回被清档位中的最高档（没有时为 0）。
// 目录代际不符时不清；档位在运行态写盘成功后才删除
func (p *AccountPool) markModelAccessVerifiedClearing(
	accountID string,
	modelID string,
	generation uint64,
	checkedAt time.Time,
) (bool, int, error) {
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	if modelID == "" {
		return false, 0, fmt.Errorf("模型 ID 不能为空")
	}
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return false, 0, fmt.Errorf("模型资格检查时间不能为空")
	}
	p.mu.Lock()
	account := p.byID[accountID]
	if account == nil {
		p.mu.Unlock()
		return false, 0, fmt.Errorf("账户不存在: %s", accountID)
	}
	canonicalModelID := canonicalAccountModelID(account, modelID)
	current := account.runtime.ModelAccess[canonicalModelID]
	_, cooling := account.runtime.Cooldowns[canonicalModelID]
	globalAccess := account.runtime.ModelAccess[globalCooldownKey]
	// 账号全局 * 上短的分钟限额或限流冷却不会被这次成功清除，不算要写回的变化（见 shortCooldownActive）
	now := time.Now()
	globalCooldown, globalCooling := account.runtime.Cooldowns[globalCooldownKey]
	globalBlocks := globalCooling && !shortCooldownActive(globalCooldown, now)
	// 有可清零的限流档位时必须走下面的慢路径：另一通道成功、该键没有冷却且 CheckedAt 不早于本次时，原先的快路径会漏清
	clearable := clearableRateStrikeLocked(account, modelID, checkedAt, now)
	settled := generation == account.modelAccessGeneration && current.State == ModelAccessVerified && !cooling && !globalBlocks && !clearable
	unchanged := settled && !current.CheckedAt.Before(checkedAt) && !globalAccess.CheckedAt.Before(checkedAt)
	// 只推进 CheckedAt 的成功：推迟写盘，并进下一次运行态写入或最多 deferredModelAccessFlushInterval 后写出
	deferred := !unchanged && settled && p.accessDeferral.Load() && account.RuntimePath != ""
	if deferred {
		p.deferModelAccessLocked(account, canonicalModelID, checkedAt)
	}
	p.mu.Unlock()
	if unchanged || deferred {
		return false, 0, nil
	}
	changed, cleared := false, 0
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if generation != account.modelAccessGeneration {
			return false, nil, nil
		}
		canonicalModelID := canonicalAccountModelID(account, modelID)
		current := runtimeState.ModelAccess[canonicalModelID]
		runtimeChanged := false
		if !current.CheckedAt.After(checkedAt) {
			if current.CheckedAt.Before(checkedAt) || current.State != ModelAccessVerified {
				runtimeChanged = true
			}
			if _, exists := runtimeState.Cooldowns[canonicalModelID]; exists {
				runtimeChanged = true
			}
			changed = modelAccessState(account, canonicalModelID) != ModelAccessVerified
			runtimeState.ModelAccess[canonicalModelID] = ModelAccess{
				State: ModelAccessVerified, CheckedAt: checkedAt.UTC(),
			}
			delete(runtimeState.Cooldowns, canonicalModelID)
		}
		globalAccess := runtimeState.ModelAccess[globalCooldownKey]
		if !globalAccess.CheckedAt.After(checkedAt) {
			if globalAccess.CheckedAt.Before(checkedAt) {
				runtimeChanged = true
			}
			// 全局短冷却只推进 CheckedAt、等它自行到期：取得租约更晚的请求先成功，证明不了这一分钟的额度已经恢复
			if cooldown, exists := runtimeState.Cooldowns[globalCooldownKey]; exists && !shortCooldownActive(cooldown, time.Now()) {
				runtimeChanged = true
				delete(runtimeState.Cooldowns, globalCooldownKey)
			}
			globalAccess.CheckedAt = checkedAt.UTC()
			runtimeState.ModelAccess[globalCooldownKey] = globalAccess
		}
		// 档位在写盘成功后清零（apply 同样在账户池锁内执行）；没有可清的档位时不返回 apply，免得没有变化也通知调度
		var apply func(*Account)
		if now := time.Now(); clearableRateStrikeLocked(account, modelID, checkedAt, now) {
			apply = func(account *Account) {
				cleared = clearRateStrikesLocked(account, modelID, checkedAt, now)
			}
		}
		return runtimeChanged, apply, nil
	})
	if err != nil {
		return false, 0, err
	}
	return changed, cleared, nil
}

// ResetModelAccess 清空账户的实测模型资格
func (p *AccountPool) ResetModelAccess(accountID string) error {
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if len(runtimeState.ModelAccess) == 0 {
			return false, func(account *Account) { account.modelAccessGeneration++ }, nil
		}
		clear(runtimeState.ModelAccess)
		return true, func(account *Account) { account.modelAccessGeneration++ }, nil
	})
	if err != nil {
		return err
	}
	return nil
}

// CandidateStates 返回候选账户的权益与实时负载
func (p *AccountPool) CandidateStates(accountIDs []string, modelID string) map[string]AccountCandidateState {
	return p.CandidateStatesForScope(accountIDs, modelID, "")
}

// CandidateStatesForScope 返回指定资格范围的候选账户状态
func (p *AccountPool) CandidateStatesForScope(
	accountIDs []string,
	modelID string,
	modelAccessScope string,
) map[string]AccountCandidateState {
	result := make(map[string]AccountCandidateState, len(accountIDs))
	modelID = strings.TrimPrefix(strings.TrimSpace(modelID), "models/")
	modelAccessScope = strings.TrimSpace(modelAccessScope)
	if modelAccessScope == "" {
		modelAccessScope = modelID
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, accountID := range accountIDs {
		account := p.byID[accountID]
		if account == nil {
			continue
		}
		result[accountID] = AccountCandidateState{
			ModelAccess:   modelAccessState(account, modelAccessScope),
			Active:        account.active,
			AvailableSlot: max(0, p.perAccountConcurrency-account.active),
		}
	}
	return result
}

// PreferWarmPool 按权益分层轮选初始热账户
func (p *AccountPool) PreferWarmPool(accountIDs []string) []string {
	type warmCandidate struct {
		id       string
		coverage int
	}
	p.mu.Lock()
	groups := make(map[int][]warmCandidate)
	for _, accountID := range accountIDs {
		account := p.byID[accountID]
		if account == nil {
			continue
		}
		coverage := p.accountWarmCoverageLocked(account)
		priority := benefitTierPriority(account.BenefitTier)
		groups[priority] = append(groups[priority], warmCandidate{id: accountID, coverage: coverage})
	}
	p.mu.Unlock()
	priorities := make([]int, 0, len(groups))
	for priority, candidates := range groups {
		priorities = append(priorities, priority)
		sort.SliceStable(candidates, func(left int, right int) bool {
			return candidates[left].coverage > candidates[right].coverage
		})
		groups[priority] = candidates
	}
	sort.Ints(priorities)
	result := make([]string, 0, len(accountIDs))
	for len(result) < len(accountIDs) {
		added := false
		for _, priority := range priorities {
			candidates := groups[priority]
			if len(candidates) == 0 {
				continue
			}
			result = append(result, candidates[0].id)
			groups[priority] = candidates[1:]
			added = true
		}
		if !added {
			break
		}
	}
	return result
}

// CooldownWrite 为写入冷却的结果（见 TryMarkCooldownIfGeneration）
type CooldownWrite uint8

const (
	// CooldownWritten 表示已写入
	CooldownWritten CooldownWrite = iota + 1
	// CooldownSkippedGeneration 表示模型目录代际已变化，旧租约的结果不再写回
	CooldownSkippedGeneration
	// CooldownSkippedStale 表示该作用域已有不早于本次租约的记录（同账号取得租约更晚的请求已写回）
	CooldownSkippedStale
	// CooldownKeptLater 表示该作用域已有仍生效且不早于本次的冷却（更晚，或恢复时间相同），保留它（原因也保留），只把检查时间推进到本次租约
	// （只由 TryExtendCooldownIfGeneration 返回）
	CooldownKeptLater
)

// String 返回写入结果的中文说明，供冷却日志的“原因”字段使用
func (w CooldownWrite) String() string {
	switch w {
	case CooldownWritten:
		return "已写入"
	case CooldownSkippedGeneration:
		return "模型目录已更新，旧租约的结果不再写回"
	case CooldownSkippedStale:
		return "同账号取得租约更晚的请求已写回结果"
	case CooldownKeptLater:
		return "已有相同或更晚的冷却，保留原冷却"
	default:
		return "未知"
	}
}

// MarkCooldownIfGeneration 保存当前目录代际中的作用域冷却
func (p *AccountPool) MarkCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
	until time.Time,
	reason string,
) error {
	_, err := p.TryMarkCooldownIfGeneration(accountID, modelAccessScope, generation, checkedAt, until, reason)
	return err
}

// TryMarkCooldownIfGeneration 与 MarkCooldownIfGeneration 相同，另外返回冷却是否真正写入：
// 目录代际已变化、或该作用域已有不早于 checkedAt 的记录时不写，调用方据此如实记录日志、不登记淘汰
func (p *AccountPool) TryMarkCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
	until time.Time,
	reason string,
) (CooldownWrite, error) {
	write, _, err := p.markCooldownIfGeneration(accountID, modelAccessScope, generation, checkedAt, until, reason, false)
	return write, err
}

// TryExtendCooldownIfGeneration 与 TryMarkCooldownIfGeneration 相同，但不缩短已有的冷却：该作用域已有仍生效且晚于 until 的冷却时
// 保留它（原因也保留），只把该作用域的检查时间推进到本次租约，返回 CooldownKeptLater。恢复时间与 until 相同时同样保留（参照上游
// Mag1cFall/AIStudio2API ea74f2f）：同账号并发请求都被每日限额拒绝时恢复时间都是太平洋时间次日零点（分钟限额同一窗口同理），
// 原先第二次照样重写冷却、调用方再写一行“账号冷却”WARN、再登记一次淘汰、再同步一次另一通道。另外返回该作用域实际生效的恢复时间
// （写入时为 until，保留时为原冷却的恢复时间，没有写入时为零值）。额度冷却用它：同账号并发请求刚写入的更长冷却
// （例如连续限流第 3 档的 30 分钟）不会被随后处理、租约稍晚的短冷却（附件上传返回的 30 秒限流等）覆盖成短冷却
func (p *AccountPool) TryExtendCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
	until time.Time,
	reason string,
) (CooldownWrite, time.Time, error) {
	return p.markCooldownIfGeneration(accountID, modelAccessScope, generation, checkedAt, until, reason, true)
}

// markCooldownIfGeneration 为 TryMarkCooldownIfGeneration 与 TryExtendCooldownIfGeneration 的实现：keepLater 为真时不缩短已有的冷却
func (p *AccountPool) markCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
	until time.Time,
	reason string,
	keepLater bool,
) (CooldownWrite, time.Time, error) {
	if !until.After(time.Now()) {
		return 0, time.Time{}, fmt.Errorf("冷却期限必须在未来")
	}
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return 0, time.Time{}, fmt.Errorf("冷却检查时间不能为空")
	}
	modelAccessScope = strings.TrimSpace(modelAccessScope)
	if modelAccessScope == "" {
		modelAccessScope = globalCooldownKey
	}
	var write CooldownWrite
	var effective time.Time
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		write, effective = 0, time.Time{}
		if generation != account.modelAccessGeneration {
			write = CooldownSkippedGeneration
			return false, nil, nil
		}
		modelAccessScope = canonicalAccountModelID(account, modelAccessScope)
		currentAccess := runtimeState.ModelAccess[modelAccessScope]
		if !currentAccess.CheckedAt.Before(checkedAt) {
			write = CooldownSkippedStale
			return false, nil, nil
		}
		currentAccess.CheckedAt = checkedAt
		runtimeState.ModelAccess[modelAccessScope] = currentAccess
		current, cooling := runtimeState.Cooldowns[modelAccessScope]
		active := cooling && current.Active(time.Now())
		laterActive := active && current.Until.After(until)
		// sameActive：已有仍生效、恢复时间与本次相同的冷却，keepLater 时按保留处理（见 TryExtendCooldownIfGeneration）
		sameActive := active && current.Until.Equal(until)
		// 需要验证账号的冷却（整户暂停或单个模型）只能靠人工验证或清除 403 记录解除：不被更短的其他冷却（阶梯 403、每日限额的另一通道同步、
		// 多模型连续 403 的 30 分钟自动暂停等）替换，否则暂停缩短后账户又被调度、再 403；其他冷却更长时照常写入
		keepVerify := laterActive && VerifyCooldownKind(current.Reason) != "" && VerifyCooldownKind(reason) == ""
		if keepLater && (laterActive || sameActive) || keepVerify {
			write, effective = CooldownKeptLater, current.Until
			return true, nil, nil
		}
		runtimeState.Cooldowns[modelAccessScope] = CooldownState{Until: until.UTC(), Reason: reason}
		write, effective = CooldownWritten, until.UTC()
		return true, nil, nil
	})
	if err != nil {
		return 0, time.Time{}, err
	}
	return write, effective, nil
}

// ClearCooldownIfGeneration 清除当前目录代际中的作用域冷却
func (p *AccountPool) ClearCooldownIfGeneration(
	accountID string,
	modelAccessScope string,
	generation uint64,
	checkedAt time.Time,
) error {
	checkedAt = checkedAt.UTC()
	if checkedAt.IsZero() {
		return fmt.Errorf("冷却检查时间不能为空")
	}
	modelAccessScope = strings.TrimSpace(modelAccessScope)
	if modelAccessScope == "" {
		modelAccessScope = globalCooldownKey
	}
	_, err := p.updateRuntime(accountID, func(account *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if generation != account.modelAccessGeneration {
			return false, nil, nil
		}
		modelAccessScope = canonicalAccountModelID(account, modelAccessScope)
		changed := false
		now := time.Now()
		// clearScope 推进作用域的 CheckedAt 并清除它的冷却；账号全局 * 上的短的分钟限额或限流冷却只推进 CheckedAt、等它自行到期（见 shortCooldownActive）
		clearScope := func(scope string) {
			access := runtimeState.ModelAccess[scope]
			if access.CheckedAt.After(checkedAt) {
				return
			}
			cooldown, cooling := runtimeState.Cooldowns[scope]
			keep := scope == globalCooldownKey && shortCooldownActive(cooldown, now)
			if !access.CheckedAt.Before(checkedAt) && (!cooling || keep) {
				return
			}
			changed = true
			access.CheckedAt = checkedAt
			runtimeState.ModelAccess[scope] = access
			if !keep {
				delete(runtimeState.Cooldowns, scope)
			}
		}
		clearScope(modelAccessScope)
		if modelAccessScope != globalCooldownKey {
			clearScope(globalCooldownKey)
		}
		return changed, nil, nil
	})
	return err
}

// ClearCooldownsMatching 清除账户上满足 match 的冷却（作用域与冷却状态，不论目录代际），返回清除的条数。
// 认证文件更新后用它按原因清除 403 无权限的冷却：新的登录状态可能已经解决了权限问题，冷却最长要到次日零点才到期，
// 不能让重新上传的账户一直等；额度等其他原因的冷却与登录无关，保持不变
func (p *AccountPool) ClearCooldownsMatching(accountID string, match func(string, CooldownState) bool) (int, error) {
	// 内存中没有符合的冷却时不读写运行态文件：重新导入一批账户时每个都会调用一次
	p.mu.Lock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		p.mu.Unlock()
		return 0, fmt.Errorf("%w: %s", ErrAccountNotFound, accountID)
	}
	found := false
	for scope, cooldown := range account.runtime.Cooldowns {
		if match(scope, cooldown) {
			found = true
			break
		}
	}
	p.mu.Unlock()
	if !found {
		return 0, nil
	}
	cleared := 0
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		cleared = 0
		for scope, cooldown := range runtimeState.Cooldowns {
			if match(scope, cooldown) {
				delete(runtimeState.Cooldowns, scope)
				cleared++
			}
		}
		return cleared > 0, nil, nil
	})
	if err != nil {
		return 0, err
	}
	return cleared, nil
}

// BindResource 将资源 ID 固定到创建账户
func (p *AccountPool) BindResource(resourceID string, accountID string) error {
	return p.BindResourceKind(resourceID, accountID, "")
}

// BindResourceKind 将带类型的资源 ID 固定到创建账户
func (p *AccountPool) BindResourceKind(resourceID string, accountID string, kind string) error {
	resourceID = strings.TrimSpace(resourceID)
	if resourceID == "" {
		return fmt.Errorf("资源 ID 不能为空")
	}
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if owner, exists := p.resources[resourceID]; exists && owner != accountID {
			return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
		if _, exists := runtimeState.Resources[resourceID]; exists {
			return false, nil, nil
		}
		runtimeState.Resources[resourceID] = ResourceBinding{Kind: strings.TrimSpace(kind), CreatedAt: time.Now().UTC()}
		return true, nil, nil
	})
	if err != nil {
		return err
	}
	return nil
}

func (p *AccountPool) bindVideoOperation(
	ctx context.Context,
	resourceID string,
	accountID string,
	metadata VideoResourceMetadata,
) (ResourceBinding, error) {
	resourceID = strings.TrimSpace(resourceID)
	metadata.Model = strings.TrimSpace(metadata.Model)
	metadata.Seconds = strings.TrimSpace(metadata.Seconds)
	metadata.Size = strings.TrimSpace(metadata.Size)
	if resourceID == "" || metadata.Model == "" || metadata.Seconds == "" || metadata.Size == "" {
		return ResourceBinding{}, fmt.Errorf("视频任务元数据不完整")
	}
	var bound ResourceBinding
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if owner, exists := p.resources[resourceID]; exists && owner != accountID {
			return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
		if existing, exists := runtimeState.Resources[resourceID]; exists {
			if existing.Kind != "video-operation" || existing.Video == nil {
				return false, nil, fmt.Errorf("资源 %s 不是视频任务", resourceID)
			}
			bound = existing
			return false, nil, nil
		}
		bound = ResourceBinding{
			Kind: "video-operation", CreatedAt: time.Now().UTC(), Video: &metadata,
		}
		runtimeState.Resources[resourceID] = bound
		return true, nil, nil
	})
	if err != nil {
		return ResourceBinding{}, err
	}
	return bound, nil
}

func (p *AccountPool) replaceResource(previousResourceID string, resourceID string, accountID string, kind string) error {
	previousResourceID = strings.TrimSpace(previousResourceID)
	resourceID = strings.TrimSpace(resourceID)
	kind = strings.TrimSpace(kind)
	if resourceID == "" {
		return fmt.Errorf("资源 ID 不能为空")
	}
	_, err := p.updateRuntime(accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		for _, candidate := range []string{previousResourceID, resourceID} {
			if candidate == "" {
				continue
			}
			if owner, exists := p.resources[candidate]; exists && owner != accountID {
				return false, nil, fmt.Errorf("资源 %s 已绑定账户 %s", candidate, owner)
			}
		}
		changed := false
		if previousResourceID != "" && previousResourceID != resourceID {
			if _, exists := runtimeState.Resources[previousResourceID]; exists {
				delete(runtimeState.Resources, previousResourceID)
				changed = true
			}
		}
		binding, exists := runtimeState.Resources[resourceID]
		if !exists {
			runtimeState.Resources[resourceID] = ResourceBinding{Kind: kind, CreatedAt: time.Now().UTC()}
			return true, nil, nil
		}
		if binding.Kind == "" && kind != "" {
			binding.Kind = kind
			runtimeState.Resources[resourceID] = binding
			changed = true
		}
		return changed, nil, nil
	})
	if err != nil {
		return err
	}
	return nil
}

// UnbindResource 删除终态资源的账户映射
func (p *AccountPool) UnbindResource(resourceID string) error {
	return p.unbindResourceContext(context.Background(), resourceID)
}

func (p *AccountPool) unbindResourceContext(ctx context.Context, resourceID string) error {
	p.mu.Lock()
	accountID, exists := p.resources[resourceID]
	p.mu.Unlock()
	if !exists {
		if err := p.refreshResource(ctx, resourceID); err != nil {
			return err
		}
		p.mu.Lock()
		accountID, exists = p.resources[resourceID]
		p.mu.Unlock()
	}
	if !exists {
		return ErrResourceNotFound
	}
	_, err := p.updateRuntimeContext(ctx, accountID, func(_ *Account, runtimeState *accountRuntimeState) (bool, func(*Account), error) {
		if _, exists := runtimeState.Resources[resourceID]; !exists {
			return false, nil, ErrResourceNotFound
		}
		delete(runtimeState.Resources, resourceID)
		return true, nil, nil
	})
	if err != nil {
		return err
	}
	return nil
}

// MarkAuthRequired 将账户标记为需要重新登录
func (p *AccountPool) MarkAuthRequired(accountID string, reason string) error {
	return p.setAccountState(accountID, AccountAuthRequired, reason)
}

// MarkUnavailable 将账户标记为初始化或运行失败
func (p *AccountPool) MarkUnavailable(accountID string, reason string) error {
	return p.setAccountState(accountID, AccountUnavailable, reason)
}

// MarkReady 将账户恢复为可调度状态
func (p *AccountPool) MarkReady(accountID string) error {
	return p.setAccountState(accountID, AccountReady, "")
}

// Status 返回账户池的脱敏状态
func (p *AccountPool) Status() []AccountStatus {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	now := time.Now()
	// 试用档分类的按权益汇总变了时缓存的列表作废（见 plan_status.go）
	p.planStatusCacheCheckLocked()
	if cached, ok := p.cachedStatusLocked(now); ok {
		p.mu.Unlock()
		return cloneStatuses(cached)
	}
	// 先让候选索引给账户编号：缓存的列表按账户下标就地更新单个账户（见 refreshStatusEntryLocked）
	p.schedulingLocked()
	statuses := make([]AccountStatus, 0, len(p.accounts))
	for _, account := range p.accounts {
		if account == nil {
			continue
		}
		statuses = append(statuses, p.accountStatusLocked(account, now))
	}
	p.storeStatusLocked(statuses, now)
	shared := p.statusCache != nil
	p.mu.Unlock()
	if shared {
		return cloneStatuses(statuses)
	}
	return statuses
}

// accountStateLocked 推导账户对外状态：停用、忙碌、冷却或原始状态；调用方持有 p.mu。
// 只有就绪账户会显示为忙碌：需要登录或不可用的账户即使还有未结束的租约也显示原状态，不被“忙碌”盖住。
// 冷却按调度上是否还能用来判断：全局 "*" 冷却仍有效，或至少有一个模型在账户可用的每个启用通道上都在冷却
// （见 accountCoolingLocked）。原先只看全局冷却：每日限额按模型与通道记录，账户在主用模型上两个通道都冷却到次日时
// 状态页仍显示就绪、冷却计数为 0，上万条冷却被摘要掩盖
func (p *AccountPool) accountStateLocked(account *Account, now time.Time) AccountState {
	state := account.schedulingState()
	if !account.Config.Enabled {
		state = AccountDisabled
	} else if state == AccountReady &&
		(account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active > 0) {
		state = AccountBusy
	} else if state == AccountReady && p.accountCoolingLocked(account, now) {
		state = AccountCooldown
	}
	return state
}

// accountCoolingLocked 判断账户是否处于冷却状态：全局 "*" 冷却仍有效，或任一有效冷却所在的模型在账户可用的每个启用通道上
// 都在冷却。只遍历账户自己的冷却表（通常几条），每条按目录索引判断通道支持，账户上万时状态统计仍很快；调用方持有 p.mu
func (p *AccountPool) accountCoolingLocked(account *Account, now time.Time) bool {
	if _, active := accountCooldown(account, "", now); active {
		return true
	}
	for key, cooldown := range account.runtime.Cooldowns {
		if key == globalCooldownKey || !cooldown.Active(now) {
			continue
		}
		if p.accountModelCoolingLocked(account, cooldownModelID(key), now) {
			return true
		}
	}
	return false
}

// accountModelCoolingLocked 判断账户在模型上的每个可用通道是否都在冷却：Playground 要求通道启用、目录含该模型且权益允许，
// 冷却键为模型 ID；Build 要求通道启用、没有 Build 生成暂停（全局或该账户，见 buildGenerationOpenLocked）且 Build 目录支持，
// 冷却键为 build:<模型>。没有可用通道时按不冷却处理（目录已不含该模型，冷却记录不再影响调度）；只有一个通道冷却、另一个通道
// 还能用时同样不算冷却。通道上是单个模型需要验证账号的冷却（ModelVerifyRequiredReason，不看是否到期，与 accountModelCoolingUntilLocked
// 同口径）时该通道按不可用处理：账户其他模型照常调度，账户行照常显示就绪或忙碌，状态的冷却计数不计它；调用方持有 p.mu
func (p *AccountPool) accountModelCoolingLocked(account *Account, modelID string, now time.Time) bool {
	usable := false
	if p.channelEnabledLocked(ChannelPlayground) && !p.modelVerifyChannelLocked(account, modelID) {
		if model, exists := accountModelLocked(account, modelID); exists && modelAllowedByTier(model, account.BenefitTier) {
			usable = true
			if _, active := accountCooldown(account, modelID, now); !active {
				return false
			}
		}
	}
	buildKey := ChannelCooldownScope(ChannelBuild, modelID)
	if p.buildGenerationOpenLocked(account) && p.buildSupportsModelLocked(account, modelID) && !p.modelVerifyChannelLocked(account, buildKey) {
		usable = true
		if _, active := accountCooldown(account, buildKey, now); !active {
			return false
		}
	}
	return usable
}

// modelVerifyChannelLocked 判断冷却键上是单个模型需要验证账号的冷却（不看是否到期）；调用方持有 p.mu
func (p *AccountPool) modelVerifyChannelLocked(account *Account, key string) bool {
	cooldown, exists := account.runtime.Cooldowns[key]
	return exists && modelVerifyCooldown(key, cooldown)
}

// accountCoolingUntilLocked 返回账户按状态口径冷却到的时刻（UnixNano，0 为没有），与 accountCoolingLocked 同口径：
// 全局 "*" 冷却的期限，与每个有冷却记录的模型在账户可用的每个启用通道上都冷却到的时刻，取其中最晚者；
// 时刻之前账户为冷却状态、之后不是。候选索引按下标保存这个时刻（见 schedulingIndex.coolUntil），状态统计与换号上限
// 只比较数组，不用逐个账户遍历冷却表；调用方持有 p.mu
func (p *AccountPool) accountCoolingUntilLocked(account *Account) int64 {
	until := cooldownNanos(account.runtime.Cooldowns[globalCooldownKey])
	for key := range account.runtime.Cooldowns {
		if key == globalCooldownKey {
			continue
		}
		until = max(until, p.accountModelCoolingUntilLocked(account, cooldownModelID(key)))
	}
	return until
}

// accountModelCoolingUntilLocked 返回模型在账户每个可用通道上都冷却到的时刻：各可用通道冷却期限中最早的；
// 没有可用通道或任一可用通道没有冷却为 0。通道是否可用与 accountModelCoolingLocked 相同；调用方持有 p.mu
func (p *AccountPool) accountModelCoolingUntilLocked(account *Account, modelID string) int64 {
	until := int64(-1)
	if p.channelEnabledLocked(ChannelPlayground) && !p.modelVerifyChannelLocked(account, modelID) {
		if model, exists := accountModelLocked(account, modelID); exists && modelAllowedByTier(model, account.BenefitTier) {
			until = cooldownNanos(account.runtime.Cooldowns[modelID])
			if until <= 0 {
				return 0
			}
		}
	}
	buildKey := ChannelCooldownScope(ChannelBuild, modelID)
	if p.buildGenerationOpenLocked(account) && p.buildSupportsModelLocked(account, modelID) && !p.modelVerifyChannelLocked(account, buildKey) {
		channelUntil := cooldownNanos(account.runtime.Cooldowns[buildKey])
		if channelUntil <= 0 {
			return 0
		}
		if until < 0 || channelUntil < until {
			until = channelUntil
		}
	}
	return max(until, 0)
}

// accountStatusLocked 构建单个账户的状态；调用方持有 p.mu
func (p *AccountPool) accountStatusLocked(account *Account, now time.Time) AccountStatus {
	models := accountStatusModelsLocked(account)
	status := AccountStatus{
		ID:          account.ID,
		Label:       account.Config.Label,
		State:       p.accountStateLocked(account, now),
		Enabled:     account.Config.Enabled,
		Proxy:       account.Config.Proxy,
		Locale:      account.Config.Locale,
		Timezone:    account.Config.Timezone,
		Models:      models,
		BenefitTier: account.BenefitTier.String(),
		// 权益来自目录同步：保存过目录指纹才算已经读取
		BenefitTierKnown: account.runtime.CatalogFingerprint != "",
		Pool:             p.poolOfTierLocked(account.BenefitTier).String(),
		Cooldowns:        cloneCooldowns(account.runtime.Cooldowns),
		Message:          account.stateMessageLocked(),
		OrgDisabled:      account.orgDisabled,
	}
	status.DeviceBoundSession, status.ChromeRenewal = account.deviceBoundLocked()
	// 试用档分类与记录（见 plan_status.go）：Free、Plus 没有记录时不必汇总
	if len(account.runtime.PlanLimits) > 0 || account.BenefitTier == BenefitTierPro || account.BenefitTier == BenefitTierUltra {
		view := p.planClassViewLocked()
		status.PlanClass, status.PlanEvidence = p.planClassLocked(account, view)
		status.PlanLimits = p.planLimitStatusesLocked(account, view)
	}
	if account.orgDisabled {
		status.Restriction = account.orgDisabledKind
	}
	if account.transition != "" {
		status.Transition, status.ActiveRequests = account.transition, account.active
		// 停用收尾还没取得独占租约、账户上也没有请求与独占操作（登录、验证、目录同步等）时，下一步就是关闭 Worker：按 closing 显示。
		// 停用一个空闲账户时返回的账户视图即是如此；有独占操作时（包括收尾自己取得租约后等不持有租约的 Worker 启动结束）仍为 draining
		if status.Transition == AccountDraining && account.active == 0 && !account.exclusive {
			status.Transition = AccountClosing
		}
	}
	if !account.LastUsed.IsZero() {
		status.LastUsed = timePointer(account.LastUsed)
	}
	if strings.TrimSpace(account.Config.Proxy) == "" {
		if binding := account.proxyBinding.Load(); binding != nil {
			status.ProxySlot, status.ProxySlotActive = binding.Slot, binding.Active && binding.Slot != ""
		}
	}
	return status
}

// ClassifyCandidates 按 warm 集合分类目标请求的候选账户
func (p *AccountPool) ClassifyCandidates(
	ctx context.Context,
	selection AccountSelection,
	warmAccountIDs []string,
) (AccountCandidateGroups, error) {
	if p == nil {
		return AccountCandidateGroups{}, PoolNotReady(poolMissingReason, nil)
	}
	selection = ScopedSelection(ctx, selection)
	selection.ModelID = strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	if selection.ResourceID != "" {
		if err := p.refreshResource(ctx, selection.ResourceID); err != nil {
			return AccountCandidateGroups{}, err
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		p.mu.Lock()
		groups, err := p.classifyCandidatesLocked(selection, warmAccountIDs)
		p.mu.Unlock()
		if err != nil {
			return AccountCandidateGroups{}, err
		}
		available := len(groups.WarmReady)+len(groups.WarmAvailable)+len(groups.WarmBusy)+
			len(groups.StandbyReady)+len(groups.StandbyBusy) > 0
		if attempt == 0 && (!groups.Eligible || !available && !groups.EarliestCooldown.IsZero()) {
			if err := p.refreshSelectionRuntimesThrottled(ctx, selection); err != nil {
				return AccountCandidateGroups{}, err
			}
			continue
		}
		return groups, nil
	}
	return AccountCandidateGroups{}, ErrNoEligibleAccount
}

// classifyCandidatesLocked 按候选索引分类候选账户（见 scheduling_index.go）；调用方持有 p.mu
func (p *AccountPool) classifyCandidatesLocked(
	selection AccountSelection,
	warmAccountIDs []string,
) (AccountCandidateGroups, error) {
	return p.classifyCandidatesAtLocked(selection, warmAccountIDs, time.Now())
}

// classifyCandidatesAtLocked 按 now 时刻分类候选账户：限定账户或资源的选择只涉及一个账户，直接按该账户判断；
// 其余选择用候选集，限定账户集合时只看集合内的账户，排除列表中的账户跳过。结果与 classifyCandidatesBruteLocked 相同
func (p *AccountPool) classifyCandidatesAtLocked(
	selection AccountSelection,
	warmAccountIDs []string,
	now time.Time,
) (AccountCandidateGroups, error) {
	if err := p.validateCandidateSelectionLocked(selection); err != nil {
		return AccountCandidateGroups{}, err
	}
	egress := p.egressGateLocked(selection, now)
	if strings.TrimSpace(selection.AccountID) != "" || selection.ResourceID != "" {
		indices, err := p.selectionIndicesLocked(selection)
		if err != nil {
			return AccountCandidateGroups{}, err
		}
		groups := AccountCandidateGroups{}
		warm := warmAccountSet(warmAccountIDs)
		channels := p.selectionChannelsLocked(selection)
		for _, index := range indices {
			p.classifyAccountBruteLocked(&groups, p.accounts[index], selection, channels, warm, now, egress)
		}
		return groups, nil
	}
	set := p.candidateSetLocked(selection, now)
	exclusion := p.exclusionLocked(selection)
	if selection.AllowedAccountIDs != nil {
		allowed := make(map[string]struct{}, len(selection.AllowedAccountIDs))
		for _, accountID := range selection.AllowedAccountIDs {
			if accountID = strings.TrimSpace(accountID); accountID != "" {
				allowed[accountID] = struct{}{}
			}
		}
		return p.classifyAllowedLocked(set, allowed, warmAccountIDs, now, exclusion, egress), nil
	}
	return p.classifyIndexedLocked(set, warmAccountIDs, now, exclusion, egress), nil
}

// validateCandidateSelectionLocked 检查号池内存在请求的模型与方法；调用方持有 p.mu，ModelID 已去掉前缀
func (p *AccountPool) validateCandidateSelectionLocked(selection AccountSelection) error {
	modelID := selection.ModelID
	if modelID == "" {
		return nil
	}
	if !p.hasModelCatalogLocked(selection.Pool) {
		return p.catalogMissingErrorLocked(selection.Pool)
	}
	if !p.hasModelLocked(modelID, selection.Pool) {
		return fmt.Errorf("%w: %s", ErrModelNotFound, modelID)
	}
	if selection.Method != "" && !p.hasModelMethodLocked(modelID, selection.Method, selection.Pool) {
		return fmt.Errorf("%w: 模型 %s 不支持 %s", ErrModelNotFound, modelID, selection.Method)
	}
	return nil
}

func warmAccountSet(warmAccountIDs []string) map[string]struct{} {
	warm := make(map[string]struct{}, len(warmAccountIDs))
	for _, accountID := range warmAccountIDs {
		if accountID = strings.TrimSpace(accountID); accountID != "" {
			warm[accountID] = struct{}{}
		}
	}
	return warm
}

// classifyCandidatesBruteLocked 为逐个账户判断的参考实现：遍历选择范围内的全部账户，每个账户判断启用、就绪、
// 各通道支持与冷却后按忙闲分组。只供测试核对候选索引的结果，请求路径不再使用
func (p *AccountPool) classifyCandidatesBruteLocked(
	selection AccountSelection,
	warmAccountIDs []string,
	now time.Time,
) (AccountCandidateGroups, error) {
	if err := p.validateCandidateSelectionLocked(selection); err != nil {
		return AccountCandidateGroups{}, err
	}
	indices, err := p.selectionIndicesBruteLocked(selection)
	if err != nil {
		return AccountCandidateGroups{}, err
	}
	warm := warmAccountSet(warmAccountIDs)
	groups := AccountCandidateGroups{}
	channels := p.selectionChannelsLocked(selection)
	egress := p.egressGateLocked(selection, now)
	for _, index := range indices {
		p.classifyAccountBruteLocked(&groups, p.accounts[index], selection, channels, warm, now, egress)
	}
	return groups, nil
}

// classifyAccountBruteLocked 逐项判断一个账户并分组：启用、就绪、至少一个通道支持，再看支持通道是否都在冷却
func (p *AccountPool) classifyAccountBruteLocked(
	groups *AccountCandidateGroups,
	account *Account,
	selection AccountSelection,
	channels []Channel,
	warm map[string]struct{},
	now time.Time,
	egress egressGate,
) {
	if account == nil || !account.Config.Enabled || account.schedulingState() != AccountReady {
		return
	}
	// 每个账户只判断一次各通道是否支持，结果同时用于资格与冷却判断
	var supportedBuffer [4]Channel
	supported := supportedBuffer[:0]
	for _, channel := range channels {
		if p.channelSupportsLocked(account, channel, selection) {
			supported = append(supported, channel)
		}
	}
	if selection.ModelID != "" && len(supported) == 0 {
		return
	}
	groups.Eligible = true
	if until, active := accountChannelsCooldown(account, supported, selection, now); active {
		if groups.EarliestCooldown.IsZero() || until.Before(groups.EarliestCooldown) {
			groups.EarliestCooldown = until
		}
		return
	}
	classifyCandidate(groups, account, warm, p.perAccountConcurrency, sharedSelection(selection), p.rateGateLocked(selection, now), egress)
}

// sharedSelection 判断选择不固定账户：既没有指定账户，也没有绑定文件资源。排空标记只对这类选择生效
func sharedSelection(selection AccountSelection) bool {
	return strings.TrimSpace(selection.AccountID) == "" && selection.ResourceID == ""
}

func (p *AccountPool) tryAcquireLocked(selection AccountSelection, now time.Time) (*AccountLease, time.Time, bool, error) {
	egress := egressAttempt{gate: p.egressGateLocked(selection, now)}
	return p.tryAcquireAttemptLocked(selection, now, &egress)
}

// tryAcquireAttemptLocked 为 tryAcquireLocked 的实现：egress 带本次选号的出口门控，返回时记下是否有候选只因出口令牌桶已满被跳过
func (p *AccountPool) tryAcquireAttemptLocked(
	selection AccountSelection, now time.Time, egress *egressAttempt,
) (*AccountLease, time.Time, bool, error) {
	if strings.TrimSpace(selection.AccountID) == "" && selection.ResourceID == "" && selection.AllowedAccountIDs == nil {
		return p.tryAcquireIndexedLocked(selection, now, egress)
	}
	indices, err := p.selectionIndicesLocked(selection)
	if err != nil {
		return nil, time.Time{}, false, err
	}
	waitable := false
	var earliest time.Time
	for _, candidate := range p.channelCandidatesLocked(indices, selection) {
		account := p.accounts[candidate.index]
		if account == nil || !account.Config.Enabled || account.schedulingState() != AccountReady {
			continue
		}
		if selection.ModelID != "" && !p.channelSupportsLocked(account, candidate.channel, selection) {
			continue
		}
		waitable = true
		lease, err := p.leaseCandidateLocked(account, candidate.channel, selection, now, &earliest, egress)
		if lease != nil || err != nil {
			return lease, time.Time{}, true, err
		}
	}
	return nil, earliest, waitable, nil
}

// leaseCandidateLocked 尝试在一个已确认支持选择的账户通道上取得租约：账户忙碌、通道冷却、每分钟请求已满、所在出口通道的令牌桶已满
// 或文件租约被其他进程占用时返回 nil 并把冷却恢复、窗口释放、下一个令牌或轮询时间并入 earliest；排空中的账户不给不固定账户的选择新租约
// （排空结束时唤醒等待方）。生成选择取得的租约预占一个每分钟名额（见 rate_limit.go）与所在出口通道的一个令牌（见 egress_rate.go）。
// 调用方持有 p.mu
func (p *AccountPool) leaseCandidateLocked(
	account *Account, channel Channel, selection AccountSelection, now time.Time, earliest *time.Time, egress *egressAttempt,
) (*AccountLease, error) {
	p.leaseAttempts++
	if account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active >= p.perAccountConcurrency {
		egress.uncooled = true
		return nil, nil
	}
	if account.draining && sharedSelection(selection) {
		egress.uncooled = true
		return nil, nil
	}
	if selection.ResourceID == "" {
		if cooldown, active := accountCooldown(account, ChannelCooldownScope(channel, selectionAccessScope(selection)), now); active {
			if earliest.IsZero() || cooldown.Until.Before(*earliest) {
				*earliest = cooldown.Until
			}
			return nil, nil
		}
	}
	// 每分钟请求已满：按忙碌处理，窗口释放时刻并入 earliest 由 AcquireFor 定时复查（窗口释放计时器另发调度信号）；
	// 只因预占而满时等租约发出或释放的唤醒（见 rateChangedLocked）
	gated := generationSelection(selection)
	if until := rateUntilOf(account); p.rateGateLocked(selection, now).full(until) {
		egress.uncooled = true
		if until != rateUntilPending {
			if at := time.Unix(0, until).UTC(); earliest.IsZero() || at.Before(*earliest) {
				*earliest = at
			}
		}
		return nil, nil
	}
	// 所在出口通道的令牌桶已满：按忙碌处理，下一个令牌的时刻并入 earliest（窗口释放计时器另发调度信号）
	if !egress.gate.admits(account.egress) {
		_, next := p.egressAdmitLocked(account.egress, egress.gate.primary, egress.gate.now)
		egress.refuse(next)
		if at := time.Unix(0, next).UTC(); earliest.IsZero() || at.Before(*earliest) {
			*earliest = at
		}
		return nil, nil
	}
	refreshRuntime := false
	if account.active == 0 {
		leaseLock, leasePath, err := acquireAccountFileLease(account.StoragePath)
		if errors.Is(err, errAccountLeaseBusy) {
			egress.uncooled = true
			pollAt := now.Add(externalLeasePoll)
			if earliest.IsZero() || pollAt.Before(*earliest) {
				*earliest = pollAt
			}
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		account.leaseLock = leaseLock
		account.leasePath = leasePath
		refreshRuntime = leaseLock != nil
	}
	account.active++
	p.busyChangedLocked(account)
	account.LastUsed = now
	p.lastPicked[selectionAccessScope(selection)] = account.ID
	p.lastPickedChannel[selectionAccessScope(selection)] = channel
	lease := &AccountLease{
		pool: p, account: account, authGeneration: account.authGeneration,
		modelAccessGeneration: account.modelAccessGeneration, refreshRuntime: refreshRuntime, checkedAt: now.UTC(),
		channel: channel, egress: account.egress,
	}
	// 上限为 0 或文件绑定时不拦但照常预占，重新打开限速时窗口仍然准确；出口通道同样不论是否限速都预占（指定账户的选号不拦也预占）
	if gated {
		p.reserveRateLocked(account, lease, now)
		p.reserveEgressLocked(lease, now, selection.EgressPriority)
	}
	// 待复查的试用档记录格只放这一个请求出去（复查单飞，见 plan_limits.go）：调用方拿到租约立即返回，之后才改候选集
	if key, probe := p.planProbeKeyLocked(account, channel, selection); probe {
		p.planStartProbeLocked(account, key, lease)
	}
	return lease, nil
}

// tryAcquireIndexedLocked 为不限账户的选择在候选集中取租约：只遍历未冷却的候选，账户与通道顺序和
// channelCandidatesLocked 相同（按账户 ID 轮询，上次选中账户在上次通道之后的通道排在最前）。
// 全部通道都在冷却的候选不再逐个检查，最早恢复时间取自冷却堆（含忙碌账户，等待方至多提前醒来复查一次）。
// 排除列表中的账户跳过，不计入可等待与最早恢复时间。出口门控打开且每个有账户的出口通道都不准入时不逐个尝试（见 egressAllBlockedLocked）
func (p *AccountPool) tryAcquireIndexedLocked(
	selection AccountSelection, now time.Time, egress *egressAttempt,
) (*AccountLease, time.Time, bool, error) {
	set := p.candidateSetLocked(selection, now)
	set.expireLocked(p, now.UnixNano())
	exclusion := p.exclusionLocked(selection)
	waitable := set.liveMembersLocked(exclusion)
	var earliest time.Time
	if until, cooling := set.earliestCoolingLocked(exclusion); cooling {
		earliest = time.Unix(0, until).UTC()
	}
	if next, blocked := p.egressAllBlockedLocked(egress.gate); blocked && len(set.available) > 0 {
		egress.refuse(next)
		if at := time.Unix(0, next).UTC(); earliest.IsZero() || at.Before(earliest) {
			earliest = at
		}
		return nil, earliest, waitable, nil
	}
	channels := p.selectionChannelsLocked(selection)
	preferPlayground := selection.PreferPlayground && len(channels) > 1 && slices.Contains(channels, ChannelPlayground)
	if preferPlayground && channels[0] != ChannelPlayground {
		ordered := make([]Channel, 0, len(channels))
		ordered = append(ordered, ChannelPlayground)
		for _, channel := range channels {
			if channel != ChannelPlayground {
				ordered = append(ordered, channel)
			}
		}
		channels = ordered
	}
	rank := func(channel Channel) int { return slices.Index(channels, channel) }
	available := set.available
	start := set.rotationStartLocked(p)
	lastPosition := -1
	var lastChannel Channel
	if p.routingStrategy == "round-robin" && !preferPlayground {
		key := selectionAccessScope(selection)
		if lastChannel = p.lastPickedChannel[key]; lastChannel != "" {
			if at := set.availableSearchLocked(p, p.lastPicked[key]); at < len(available) && p.accounts[available[at]].ID == p.lastPicked[key] {
				lastPosition = available[at]
			}
		}
	}
	try := func(position int, channel Channel) (*AccountLease, error) {
		account := p.accounts[position]
		if account == nil || !account.Config.Enabled || account.schedulingState() != AccountReady || exclusion.has(position) {
			return nil, nil
		}
		if selection.ModelID != "" && !p.channelSupportsLocked(account, channel, selection) {
			return nil, nil
		}
		return p.leaseCandidateLocked(account, channel, selection, now, &earliest, egress)
	}
	if lastPosition >= 0 {
		for _, channel := range channels {
			if rank(channel) > rank(lastChannel) {
				if lease, err := try(lastPosition, channel); lease != nil || err != nil {
					return lease, time.Time{}, true, err
				}
			}
		}
	}
	for offset := range available {
		position := available[(start+offset)%len(available)]
		if position == lastPosition {
			continue
		}
		for _, channel := range channels {
			if lease, err := try(position, channel); lease != nil || err != nil {
				return lease, time.Time{}, true, err
			}
		}
	}
	if lastPosition >= 0 {
		for _, channel := range channels {
			if rank(channel) <= rank(lastChannel) {
				if lease, err := try(lastPosition, channel); lease != nil || err != nil {
					return lease, time.Time{}, true, err
				}
			}
		}
	}
	return nil, earliest, waitable, nil
}

// hasModelLocked 等按号池目录汇总判断模型存在性（见 pool_catalog_cache.go），原先每次扫描全部账户的全部模型
func (p *AccountPool) hasModelLocked(modelID string, scope PoolScope) bool {
	if _, exists := p.catalogSummaryLocked(scope).models[modelID]; exists {
		return true
	}
	return p.hasBuildModelLocked(modelID, "", scope)
}

func (p *AccountPool) hasModelCatalogLocked(scope PoolScope) bool {
	return p.catalogSummaryLocked(scope).accounts > 0
}

func (p *AccountPool) hasModelMethodLocked(modelID string, method string, scope PoolScope) bool {
	if entry := p.catalogSummaryLocked(scope).models[modelID]; entry != nil {
		if _, exists := entry.methods[method]; exists {
			return true
		}
	}
	return p.hasBuildModelLocked(modelID, method, scope)
}

func (p *AccountPool) hasModelCapabilityLocked(modelID string, capability string, scope PoolScope) bool {
	entry := p.catalogSummaryLocked(scope).models[modelID]
	if entry == nil {
		return false
	}
	_, exists := entry.capabilities[capability]
	return exists
}

// BootstrapModels 返回账户实时目录中的 WAA 初始化模型
func (p *AccountPool) BootstrapModels(accountID string) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return nil, fmt.Errorf("账户不存在: %s", accountID)
	}
	models := accountBootstrapModelsLocked(account)
	if len(models) == 0 {
		return nil, fmt.Errorf("账户 %s 的实时目录没有可用 WAA 初始化模型", account.ID)
	}
	return slices.Clone(models), nil
}

// BootstrapModel 返回账户使用的通用 WAA 初始化模型
func (p *AccountPool) BootstrapModel(accountID string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil {
		return "", fmt.Errorf("账户不存在: %s", accountID)
	}
	models := accountBootstrapModelsLocked(account)
	if len(models) > 0 {
		return models[0], nil
	}
	return "", fmt.Errorf("账户 %s 的实时目录没有可用 WAA 初始化模型", account.ID)
}

// selectionIndicesLocked 返回选择范围内的账户下标（号池、指定账户或资源、限定账户集合、排除列表），按轮询起点旋转
func (p *AccountPool) selectionIndicesLocked(selection AccountSelection) ([]int, error) {
	var allowed map[string]struct{}
	if selection.AllowedAccountIDs != nil {
		allowed = make(map[string]struct{}, len(selection.AllowedAccountIDs))
		for _, accountID := range selection.AllowedAccountIDs {
			if accountID = strings.TrimSpace(accountID); accountID != "" {
				allowed[accountID] = struct{}{}
			}
		}
	}
	excluded := excludedAccountSet(selection)
	accountID := strings.TrimSpace(selection.AccountID)
	if selection.ResourceID != "" {
		owner, exists := p.resources[selection.ResourceID]
		if !exists {
			return nil, ErrResourceNotFound
		}
		if accountID != "" && accountID != owner {
			return nil, fmt.Errorf("资源 %s 绑定账户 %s", selection.ResourceID, owner)
		}
		// 资源绑定在号池之外的账户上：直接拒绝，不能改用池外账户
		if err := p.resourcePoolErrorLocked(selection.Pool, selection.ResourceID, owner); err != nil {
			return nil, err
		}
		accountID = owner
	}
	if accountID != "" {
		// 指定账户按账户表定位，下标由候选索引维护（账户增删后重建时重新编号）；原先逐个比对全部账户的 ID，
		// 账户上万时每次备用账户晋升为 Worker 的选号都要在锁内扫一遍
		account := p.byID[accountID]
		if account == nil {
			return nil, ErrNoEligibleAccount
		}
		if allowed != nil {
			if _, exists := allowed[accountID]; !exists {
				return nil, ErrNoEligibleAccount
			}
		}
		if _, exists := excluded[accountID]; exists {
			return nil, ErrNoEligibleAccount
		}
		if !p.inPoolLocked(selection.Pool, account) {
			return nil, ErrNoEligibleAccount
		}
		p.schedulingLocked()
		return []int{account.position}, nil
	}
	var indices []int
	if allowed != nil && len(allowed)*4 < len(p.accounts) {
		// 限定少量账户时只查这些账户的下标再排序；原先过滤全部有序账户，账户上万时每次选号都要扫一遍
		p.schedulingLocked()
		indices = make([]int, 0, len(allowed))
		for accountID := range allowed {
			account := p.byID[accountID]
			if account == nil || !p.inPoolLocked(selection.Pool, account) {
				continue
			}
			if _, exists := excluded[accountID]; exists {
				continue
			}
			indices = append(indices, account.position)
		}
		sort.Slice(indices, func(left, right int) bool { return p.accounts[indices[left]].ID < p.accounts[indices[right]].ID })
	} else {
		// 按缓存的有序下标过滤，结果与每次收集后按 ID 排序相同；原先每次调度都要对全部账户排序
		sorted := p.sortedAccountIndicesLocked()
		indices = make([]int, 0, len(sorted))
		for _, index := range sorted {
			account := p.accounts[index]
			if account == nil || !p.inPoolLocked(selection.Pool, account) {
				continue
			}
			if allowed != nil {
				if _, exists := allowed[account.ID]; !exists {
					continue
				}
			}
			if _, exists := excluded[account.ID]; exists {
				continue
			}
			indices = append(indices, index)
		}
	}
	return p.rotateIndicesLocked(indices, selection), nil
}

// rotateIndicesLocked 轮询策略下把有序下标旋转到上次选中账户之后开始
func (p *AccountPool) rotateIndicesLocked(indices []int, selection AccountSelection) []int {
	if p.routingStrategy == "round-robin" {
		last := p.lastPicked[selectionAccessScope(selection)]
		start := sort.Search(len(indices), func(index int) bool { return p.accounts[indices[index]].ID > last })
		indices = append(indices[start:], indices[:start]...)
	}
	return indices
}

// selectionIndicesBruteLocked 为 selectionIndicesLocked 的原实现：过滤全部有序账户，按 ID 逐个判断限定集合与排除列表。
// 只供测试核对候选索引的结果
func (p *AccountPool) selectionIndicesBruteLocked(selection AccountSelection) ([]int, error) {
	if strings.TrimSpace(selection.AccountID) != "" || selection.ResourceID != "" {
		return p.selectionIndicesLocked(selection)
	}
	var allowed map[string]struct{}
	if selection.AllowedAccountIDs != nil {
		allowed = make(map[string]struct{}, len(selection.AllowedAccountIDs))
		for _, accountID := range selection.AllowedAccountIDs {
			if accountID = strings.TrimSpace(accountID); accountID != "" {
				allowed[accountID] = struct{}{}
			}
		}
	}
	excluded := make(map[string]struct{}, len(selection.ExcludedAccountIDs))
	for _, accountID := range selection.ExcludedAccountIDs {
		excluded[strings.TrimSpace(accountID)] = struct{}{}
	}
	sorted := p.sortedAccountIndicesLocked()
	indices := make([]int, 0, len(sorted))
	for _, index := range sorted {
		account := p.accounts[index]
		if account == nil || !p.inPoolLocked(selection.Pool, account) {
			continue
		}
		if _, exists := allowed[account.ID]; allowed != nil && !exists {
			continue
		}
		if _, exists := excluded[account.ID]; exists {
			continue
		}
		indices = append(indices, index)
	}
	return p.rotateIndicesLocked(indices, selection), nil
}

// SetRoutingStrategy 设置账户轮询或优先填满策略；平均调用（RoutingBalanced）在账户池内与轮询相同，存成 round-robin
// （账户池里按 "round-robin" 比较的判断不认识 balanced，原样存下会被当成 fill-first，见 RoutingBalanced）
func (p *AccountPool) SetRoutingStrategy(strategy string) {
	if strategy == RoutingBalanced {
		strategy = "round-robin"
	}
	p.mu.Lock()
	p.routingStrategy = strategy
	p.mu.Unlock()
}

// OrderCandidates 按当前策略排列候选账户而不推进轮询位置
func (p *AccountPool) OrderCandidates(accountIDs []string, modelAccessScope string) []string {
	if len(accountIDs) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	indices, _ := p.selectionIndicesLocked(AccountSelection{AllowedAccountIDs: accountIDs, ModelAccessScope: modelAccessScope})
	ordered := make([]string, 0, len(indices))
	for _, index := range indices {
		ordered = append(ordered, p.accounts[index].ID)
	}
	return ordered
}

func (p *AccountPool) setAccountState(accountID string, state AccountState, reason string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	if account == nil {
		return fmt.Errorf("账户不存在: %s", accountID)
	}
	if !account.Config.Enabled {
		account.State = AccountDisabled
	} else {
		account.State = state
	}
	account.stateMessage = strings.TrimSpace(reason)
	if state == AccountReady || state == AccountAuthRequired {
		// 管理操作（重新登录、验证）写入的认证结果同样参与顺序判断：此前开始的请求较晚返回的结果不能覆盖它
		account.authCheckedAt = time.Now().UTC()
	}
	if state == AccountReady {
		// 管理员级的就绪操作（验证通过、浏览器登录、重新载入、重新导入；停用账户同样）撤下需要登录保持，app 随后清除持久记录
		account.authHold = ""
	}
	p.accountChangedLocked(account)
	p.notifyLocked()
	return nil
}

// EnabledAccounts 返回已启用账户 ID 与其中 ready 或 busy 的账户数量
func (p *AccountPool) EnabledAccounts() ([]string, int) {
	return p.EnabledAccountsIn(PoolScopeAll)
}

// SetDraining 设置账户是否排空，返回标记是否变化（账户不存在时为 false）。排空中的账户不再给不固定账户的选择
// （AccountID 与 ResourceID 都为空）新租约，分类时热账户分进 WarmBusy、备用账户分进 StandbyBusy，进行中的租约照常结束；
// 指定账户与文件绑定的请求照常使用。排空不改变对外状态、Activity 与预热概况，由调用方在 Worker 关闭或放弃淘汰时清除；
// 账户移出号池时自动清除。标记变化时唤醒等待槽位的请求
func (p *AccountPool) SetDraining(accountID string, on bool) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	if account == nil || account.draining == on {
		return false
	}
	account.draining = on
	p.busyChangedLocked(account)
	p.notifyLocked()
	return true
}

// Draining 返回账户是否在排空中
func (p *AccountPool) Draining(accountID string) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[strings.TrimSpace(accountID)]
	return account != nil && account.draining
}

// Activity 返回账户是否存在活动租约或独占操作及最近活动时间（见 lastActivityLocked）
func (p *AccountPool) Activity(accountID string) (bool, time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	account := p.byID[accountID]
	if account == nil {
		return false, time.Time{}
	}
	return account.exclusive || account.exclusiveWaiters > 0 || account.authRefreshers > 0 || account.active > 0, account.lastActivityLocked()
}

// lastActivityLocked 返回账户最近活动时间：最近一次取得普通租约（LastUsed）与最近一次普通租约全部释放中较晚的一个。
// 只按取得租约的时间判断时，刚结束一条长流的账户会被当成空闲了整条流的时长，比真正空闲的账户先被回收（调用方持有 p.mu）
func (account *Account) lastActivityLocked() time.Time {
	if account.lastReleased.After(account.LastUsed) {
		return account.lastReleased
	}
	return account.LastUsed
}

// Changed 返回账户池下一次租约或状态变化时关闭的通道
func (p *AccountPool) Changed() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.changed
}

func (p *AccountPool) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func loadAccount(directory string) (*Account, error) {
	directory, err := filepath.Abs(directory)
	if err != nil {
		return nil, fmt.Errorf("解析账户目录: %w", err)
	}
	id := filepath.Base(directory)
	if id == "." || id == string(filepath.Separator) || strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("账户目录缺少稳定 ID")
	}
	configPath := filepath.Join(directory, accountConfigName)
	storagePath := filepath.Join(directory, storageStateName)
	accountConfig, err := readAccountConfig(configPath)
	if err != nil {
		return nil, fmt.Errorf("账户 %s: %w", id, err)
	}
	before, statted := statStorage(storagePath)
	state, digest, err := LoadStorageStateDigest(storagePath)
	if err != nil {
		return nil, fmt.Errorf("账户 %s: %w", id, err)
	}
	runtimePath := filepath.Join(directory, runtimeStateName)
	runtimeState, err := readRuntimeOrEmpty(runtimePath)
	if err != nil {
		return nil, fmt.Errorf("账户 %s: %w", id, err)
	}
	account := &Account{
		ID:           id,
		Directory:    directory,
		ConfigPath:   configPath,
		StoragePath:  storagePath,
		RuntimePath:  runtimePath,
		Config:       accountConfig,
		StorageState: state,
		BenefitTier:  runtimeState.BenefitTier,
		State:        initialAccountState(accountConfig, state),
		runtime:      runtimeState,
	}
	// 读取前后文件状态相同才记下：读取期间被改写时不记，目录扫描照常读文件对照
	if after, ok := statStorage(storagePath); statted && ok && after.same(before) {
		account.storageSynced.Store(&syncedStorage{stamp: after, digest: digest})
	}
	account.storageLoaded.Store(&digest)
	return account, nil
}

func initialAccountState(accountConfig AccountConfig, state StorageState) AccountState {
	if !accountConfig.Enabled {
		return AccountDisabled
	}
	now := time.Now()
	for _, item := range signatureCookies {
		if _, ok := state.CookieValue(item.name, aiStudioOrigin+"/", now); !ok {
			return AccountAuthRequired
		}
	}
	return AccountReady
}

// reenableLocked 推导停用后重新启用的账户的状态（SetEnabled、SaveConfig 共用）：按登录 Cookie 推导，原因清空；挂着需要登录保持
// （重启前浏览器判定需要登录，见 Account.authHold）时推导为需要登录、原因为保持的原因。调用方持有账户池 mu
func (account *Account) reenableLocked() {
	account.State = initialAccountState(account.Config, account.StorageState)
	account.stateMessage = ""
	if account.State == AccountReady && account.authHold != "" {
		account.State = AccountAuthRequired
		account.stateMessage = account.authHold
	}
}

func readAccountConfig(filePath string) (AccountConfig, error) {
	file, err := os.Open(filePath)
	if err != nil {
		return AccountConfig{}, fmt.Errorf("读取 %s: %w", accountConfigName, err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	// 缺少 enabled 字段时按启用（与 DefaultAccountConfig 一致）：外部程序写入的 account.json 常常不带这一项，
	// 原先按零值读成停用，重启后这些账户全部显示停用；显式写了 false 的仍按停用读取
	value := AccountConfig{Enabled: true}
	if err := decoder.Decode(&value); err != nil {
		return AccountConfig{}, fmt.Errorf("解析 %s: %w", accountConfigName, err)
	}
	if err := ensureJSONEnd(decoder); err != nil {
		return AccountConfig{}, fmt.Errorf("解析 %s: %w", accountConfigName, err)
	}
	// 外部手写的 host:port:用户名:密码 等写法在内存里改写成规范 URL；读取时不回写磁盘，下次保存配置时写入规范值
	value.Proxy = appconfig.CanonicalProxy(value.Proxy)
	if err := value.Validate(); err != nil {
		return AccountConfig{}, err
	}
	return value, nil
}

// writeAccountConfig 原子写回 account.json（缩进编码、末尾换行、0600）。只写进已有的目录（账户目录、新建账户的临时目录）：
// 账户目录已被删除时报错，不把目录建回来
func writeAccountConfig(filePath string, value AccountConfig) error {
	if err := value.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 %s: %w", accountConfigName, err)
	}
	return atomicWriteExistingDirFile(filePath, append(data, '\n'), 0o600)
}

// readRuntime 读取账户运行态（冷却、资源绑定、模型资格等缓存）。
//
// 运行态只是缓存，不能因为它让账户不可用：未知字段（新版本写入或回退版本）直接忽略；
// 文件损坏时返回 errRuntimeCorrupt，由 readRuntimeOrEmpty / readRuntimeLocked 决定按空运行态继续还是备份并用内存运行态重写。
// 原先严格解析，一个账户的坏文件会让轮询到它的请求和全部候选的分类都失败，启动时还会直接丢掉该账户
func readRuntime(filePath string) (accountRuntimeState, error) {
	value := emptyRuntimeState()
	data, err := os.ReadFile(filePath)
	if os.IsNotExist(err) {
		return value, nil
	}
	if err != nil {
		return accountRuntimeState{}, fmt.Errorf("读取 %s: %w", runtimeStateName, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decodeErr := decoder.Decode(&value)
	if decodeErr == nil {
		decodeErr = ensureJSONEnd(decoder)
	}
	if decodeErr != nil {
		return accountRuntimeState{}, fmt.Errorf("解析 %s: %w: %w", runtimeStateName, errRuntimeCorrupt, decodeErr)
	}
	if value.Cooldowns == nil {
		value.Cooldowns = make(map[string]CooldownState)
	}
	if value.Resources == nil {
		value.Resources = make(map[string]ResourceBinding)
	}
	if value.ModelAccess == nil {
		value.ModelAccess = make(map[string]ModelAccess)
	}
	return value, nil
}

// errRuntimeCorrupt 表示运行态文件无法解析（手工编辑出错或其他版本写入了不兼容的字段）
var errRuntimeCorrupt = errors.New("运行态文件损坏")

// readRuntimeOrEmpty 用于加载账户（还没有内存运行态、也未持有运行态文件锁）：文件损坏时按空运行态继续，不让账户失败；
// 不改名备份，避免与其他进程持锁写入竞争，之后第一次持锁读写时再备份并重写
func readRuntimeOrEmpty(filePath string) (accountRuntimeState, error) {
	value, err := readRuntime(filePath)
	if errors.Is(err, errRuntimeCorrupt) {
		slog.Warn("账户运行态文件损坏，按空运行态继续", "file", filePath, "error", err)
		return emptyRuntimeState(), nil
	}
	return value, err
}

// readRuntimeLocked 在持有运行态文件锁时读取：文件损坏时备份为 .corrupt 并用内存中的运行态重写，
// 不用空运行态替换内存里仍然正确的资源绑定与冷却
func readRuntimeLocked(filePath string, memory accountRuntimeState) (accountRuntimeState, error) {
	value, err := readRuntime(filePath)
	if !errors.Is(err, errRuntimeCorrupt) {
		return value, err
	}
	backup := filePath + ".corrupt"
	if renameErr := os.Rename(filePath, backup); renameErr != nil {
		return accountRuntimeState{}, fmt.Errorf("%w（备份失败: %v）", err, renameErr)
	}
	if writeErr := writeRuntime(filePath, memory); writeErr != nil {
		return accountRuntimeState{}, writeErr
	}
	slog.Warn("账户运行态文件损坏，已备份并按内存中的运行态重写", "file", filePath, "backup", backup, "error", err)
	return memory, nil
}

func emptyRuntimeState() accountRuntimeState {
	return accountRuntimeState{
		Cooldowns:   make(map[string]CooldownState),
		Resources:   make(map[string]ResourceBinding),
		ModelAccess: make(map[string]ModelAccess),
	}
}

// writeRuntime 原子写回 runtime-state.json（缩进编码、末尾换行、0600）；账户目录已被删除时报错，不把目录建回来
func writeRuntime(filePath string, value accountRuntimeState) error {
	if filePath == "" {
		return nil
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 %s: %w", runtimeStateName, err)
	}
	return atomicWriteExistingDirFile(filePath, append(data, '\n'), 0o600)
}

type runtimeStateMutation func(*Account, *accountRuntimeState) (bool, func(*Account), error)

func (p *AccountPool) updateRuntime(accountID string, mutate runtimeStateMutation) (changed bool, resultErr error) {
	return p.updateRuntimeContext(context.Background(), accountID, mutate)
}

func (p *AccountPool) updateRuntimeContext(
	ctx context.Context,
	accountID string,
	mutate runtimeStateMutation,
) (changed bool, resultErr error) {
	p.mu.Lock()
	account := p.byID[strings.TrimSpace(accountID)]
	p.mu.Unlock()
	if account == nil {
		return false, fmt.Errorf("账户不存在: %s", accountID)
	}

	account.runtimeMu.Lock()
	defer account.runtimeMu.Unlock()
	p.mu.Lock()
	currentAccount := p.byID[account.ID]
	p.mu.Unlock()
	if currentAccount != account {
		return false, fmt.Errorf("账户不存在: %s", account.ID)
	}
	runtimeLock, err := lockRuntimeState(ctx, account)
	if err != nil {
		return false, err
	}
	defer func() {
		if runtimeLock != nil {
			resultErr = errors.Join(resultErr, runtimeLock.Unlock())
		}
	}()
	if err := validatePersistentAccountFiles(account); err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			p.markStaleAccountUnavailable(account)
		}
		return false, err
	}

	current := cloneRuntime(account.runtime)
	if account.RuntimePath == "" {
		current.BenefitTier = account.BenefitTier
	} else {
		current, err = readRuntimeLocked(account.RuntimePath, current)
		if err != nil {
			return false, err
		}
	}
	p.mu.Lock()
	if p.byID[account.ID] != account {
		p.mu.Unlock()
		return false, fmt.Errorf("账户不存在: %s", account.ID)
	}
	refreshed, err := p.syncAccountRuntimeLocked(account, current)
	if err != nil {
		p.mu.Unlock()
		return false, err
	}
	// 推迟写盘的模型资格成功时间并进去（见 model_access_deferral.go）：这次修改看到的与成功当时立即写盘相同，并顺带写出。
	// 在同步之后：别的进程改了目录（同步时目录代际加一）时丢弃旧代际的推迟时间
	merged, pendingChanged := mergePendingAccessLocked(account, &current, time.Now())
	working := cloneRuntime(current)
	changed, apply, err := mutate(account, &working)
	p.mu.Unlock()
	if err != nil {
		return false, err
	}
	if changed || pendingChanged {
		if err := writeRuntime(account.RuntimePath, working); err != nil {
			return false, err
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID[account.ID] != account {
		return false, fmt.Errorf("账户不存在: %s", account.ID)
	}
	forgetMergedAccessLocked(account, merged)
	synced, err := p.syncAccountRuntimeLocked(account, working)
	if err != nil {
		return false, err
	}
	if apply != nil {
		apply(account)
	}
	if changed || refreshed || synced || apply != nil {
		p.notifyLocked()
	}
	return changed, nil
}

func (p *AccountPool) syncAccountRuntimeLocked(account *Account, runtimeState accountRuntimeState) (bool, error) {
	for resourceID := range runtimeState.Resources {
		if owner, exists := p.resources[resourceID]; exists && owner != account.ID {
			return false, fmt.Errorf("资源 %s 已绑定账户 %s", resourceID, owner)
		}
	}
	changed := account.BenefitTier != runtimeState.BenefitTier || !reflect.DeepEqual(account.runtime, runtimeState)
	if !changed {
		for resourceID := range runtimeState.Resources {
			if p.resources[resourceID] != account.ID {
				changed = true
				break
			}
		}
	}
	if !changed {
		for resourceID, owner := range p.resources {
			if owner == account.ID {
				if _, exists := runtimeState.Resources[resourceID]; !exists {
					changed = true
					break
				}
			}
		}
	}
	if !changed {
		return false, nil
	}
	// 管理页的试用档分类按运行态（成功记录、试用档记录）汇总，随之重算（见 plan_status.go）
	p.plan.runtimeSeq++
	for resourceID, owner := range p.resources {
		if owner == account.ID {
			delete(p.resources, resourceID)
		}
	}
	catalogChanged := account.runtime.BenefitTier != runtimeState.BenefitTier ||
		account.runtime.CatalogFingerprint != runtimeState.CatalogFingerprint
	if account.BenefitTier != runtimeState.BenefitTier {
		// 权益变化会把账户换到另一个号池
		p.eligibilityVersion++
	}
	planChanged := !planLimitsEqual(account.runtime, runtimeState)
	account.runtime = cloneRuntime(runtimeState)
	account.BenefitTier = runtimeState.BenefitTier
	for resourceID := range runtimeState.Resources {
		p.resources[resourceID] = account.ID
	}
	if catalogChanged {
		account.modelAccessGeneration++
	}
	if planChanged {
		// 试用档记录（本进程学到、清除，或别的进程写了运行态）变化：闸门的结论变了，按版本缓存的模型通道等重建（见 plan_limits.go）
		p.planRuntimeChangedLocked(account)
	}
	// 冷却表或权益变化后更新候选集
	p.accountChangedLocked(account)
	return true, nil
}

func lockRuntimeState(ctx context.Context, account *Account) (*flock.Flock, error) {
	if account == nil || account.RuntimePath == "" {
		return nil, nil
	}
	accountDirectory := account.Directory
	if accountDirectory == "" {
		accountDirectory = filepath.Dir(account.RuntimePath)
	}
	leaseDirectory := filepath.Join(filepath.Dir(accountDirectory), ".leases")
	if err := os.MkdirAll(leaseDirectory, 0o700); err != nil {
		return nil, fmt.Errorf("创建账户状态锁目录: %w", err)
	}
	lock := flock.New(filepath.Join(leaseDirectory, filepath.Base(accountDirectory)+".runtime.lock"))
	lockCtx, cancel := context.WithTimeout(ctx, runtimeLockLimit)
	defer cancel()
	_, err := lock.TryLockContext(lockCtx, runtimeLockPoll)
	if err != nil {
		return nil, fmt.Errorf("锁定账户运行状态: %w", err)
	}
	return lock, nil
}

func validatePersistentAccountFiles(account *Account) error {
	if account == nil || account.ConfigPath == "" {
		return nil
	}
	for _, filePath := range []string{account.ConfigPath, account.StoragePath} {
		if strings.TrimSpace(filePath) == "" {
			return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
		}
		info, err := os.Stat(filePath)
		if err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
			}
			return fmt.Errorf("读取账户持久文件: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
		}
	}
	return nil
}

func (p *AccountPool) refreshAccountRuntime(ctx context.Context, account *Account) (resultErr error) {
	account.runtimeMu.Lock()
	defer account.runtimeMu.Unlock()
	p.mu.Lock()
	currentAccount := p.byID[account.ID]
	p.mu.Unlock()
	if currentAccount != account {
		return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
	}
	runtimeLock, err := lockRuntimeState(ctx, account)
	if err != nil {
		return err
	}
	defer func() {
		if runtimeLock != nil {
			resultErr = errors.Join(resultErr, runtimeLock.Unlock())
		}
	}()
	if err := validatePersistentAccountFiles(account); err != nil {
		return err
	}
	current := cloneRuntime(account.runtime)
	if account.RuntimePath == "" {
		current.BenefitTier = account.BenefitTier
	} else {
		current, err = readRuntimeLocked(account.RuntimePath, current)
		if err != nil {
			return err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byID[account.ID] != account {
		return fmt.Errorf("%w: %s", ErrAccountNotFound, account.ID)
	}
	changed, err := p.syncAccountRuntimeLocked(account, current)
	if changed {
		p.notifyLocked()
	}
	return err
}

// accountRuntimeRefreshResult 保存单账户运行态刷新结果
type accountRuntimeRefreshResult struct {
	account *Account
	err     error
}

// runtimeRefreshConcurrency 为同时从磁盘刷新运行态的账户数上限：原先每个账户一个 goroutine，
// 上万账户一次刷新就是上万个 goroutine 同时抢文件锁与账户池锁
const runtimeRefreshConcurrency = 32

// refreshAccountRuntimes 并发刷新独立账户运行态
func (p *AccountPool) refreshAccountRuntimes(ctx context.Context, accounts []*Account) []accountRuntimeRefreshResult {
	results := make([]accountRuntimeRefreshResult, len(accounts))
	var refreshes sync.WaitGroup
	slots := make(chan struct{}, runtimeRefreshConcurrency)
	for index, account := range accounts {
		if account == nil {
			continue
		}
		slots <- struct{}{}
		refreshes.Add(1)
		go func(index int, account *Account) {
			defer refreshes.Done()
			defer func() { <-slots }()
			results[index] = accountRuntimeRefreshResult{account: account, err: p.refreshAccountRuntime(ctx, account)}
		}(index, account)
	}
	refreshes.Wait()
	return results
}

func (p *AccountPool) refreshResource(ctx context.Context, resourceID string) error {
	resourceID = strings.TrimSpace(resourceID)
	p.mu.Lock()
	ownerID, exists := p.resources[resourceID]
	owner := p.byID[ownerID]
	if exists && owner != nil {
		p.mu.Unlock()
		if err := p.refreshAccountRuntime(ctx, owner); err != nil {
			if errors.Is(err, ErrAccountNotFound) {
				p.markStaleAccountUnavailable(owner)
				return fmt.Errorf("%w: %s", ErrResourceNotFound, resourceID)
			}
			return err
		}
		return nil
	}
	accounts := append([]*Account(nil), p.accounts...)
	p.mu.Unlock()
	var failures []error
	for _, result := range p.refreshAccountRuntimes(ctx, accounts) {
		if result.err == nil {
			continue
		}
		if errors.Is(result.err, ErrAccountNotFound) {
			p.markStaleAccountUnavailable(result.account)
			continue
		}
		failures = append(failures, result.err)
	}
	p.mu.Lock()
	_, found := p.resources[resourceID]
	p.mu.Unlock()
	if found {
		return nil
	}
	return errors.Join(failures...)
}

func (p *AccountPool) refreshSelectionRuntimes(ctx context.Context, selection AccountSelection) error {
	allowed := make(map[string]struct{}, len(selection.AllowedAccountIDs))
	for _, accountID := range selection.AllowedAccountIDs {
		if accountID = strings.TrimSpace(accountID); accountID != "" {
			allowed[accountID] = struct{}{}
		}
	}
	excluded := excludedAccountSet(selection)
	requestedAccountID := strings.TrimSpace(selection.AccountID)
	modelID := strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
	supports := func(account *Account) bool {
		if account == nil || !account.Config.Enabled || account.schedulingState() != AccountReady || !p.inPoolLocked(selection.Pool, account) {
			return false
		}
		if modelID == "" {
			return true
		}
		for _, model := range account.Models {
			if modelMatchesID(model, modelID) && (strings.TrimSpace(selection.Method) == "" || hasMethod(model, selection.Method)) {
				return true
			}
		}
		return false
	}
	p.mu.Lock()
	var accounts []*Account
	if requestedAccountID != "" {
		if account := p.byID[requestedAccountID]; supports(account) {
			accounts = append(accounts, account)
		}
	} else if selection.ResourceID == "" {
		// 不限账户时只刷新候选集中冷却中的成员：刷新是为了感知其他进程清除的冷却，未冷却的候选没有可刷新的；
		// 原先在锁内扫描全部账户的目录，并刷新全部支持该模型的账户
		now := time.Now()
		set := p.candidateSetLocked(selection, now)
		set.expireLocked(p, now.UnixNano())
		for _, position := range p.candidatePositionsLocked(set) {
			if set.until[position] <= 0 {
				continue
			}
			account := p.accounts[position]
			if selection.AllowedAccountIDs != nil {
				if _, exists := allowed[account.ID]; !exists {
					continue
				}
			}
			if _, exists := excluded[account.ID]; exists {
				continue
			}
			accounts = append(accounts, account)
		}
	}
	p.mu.Unlock()
	var failures []error
	for _, result := range p.refreshAccountRuntimes(ctx, accounts) {
		if result.err == nil {
			continue
		}
		if errors.Is(result.err, ErrAccountNotFound) {
			p.markStaleAccountUnavailable(result.account)
			continue
		}
		failures = append(failures, result.err)
	}
	return errors.Join(failures...)
}

func cloneRuntime(value accountRuntimeState) accountRuntimeState {
	result := accountRuntimeState{
		Cooldowns:          make(map[string]CooldownState, len(value.Cooldowns)),
		Resources:          make(map[string]ResourceBinding, len(value.Resources)),
		ModelAccess:        make(map[string]ModelAccess, len(value.ModelAccess)),
		BenefitTier:        value.BenefitTier,
		CatalogFingerprint: value.CatalogFingerprint,
		PlanLimits:         clonePlanLimits(value.PlanLimits),
		PlanClearedAt:      value.PlanClearedAt,
	}
	for key, cooldown := range value.Cooldowns {
		result.Cooldowns[key] = cooldown
	}
	for key, binding := range value.Resources {
		if binding.Video != nil {
			metadata := *binding.Video
			binding.Video = &metadata
		}
		result.Resources[key] = binding
	}
	for key, access := range value.ModelAccess {
		result.ModelAccess[key] = access
	}
	return result
}

func accountCatalogFingerprint(tier BenefitTier, models []Model) (string, error) {
	catalog := cloneAccountModels(models)
	sort.Slice(catalog, func(left int, right int) bool {
		return catalog[left].ID < catalog[right].ID
	})
	data, err := json.Marshal(struct {
		Tier   BenefitTier `json:"tier"`
		Models []Model     `json:"models"`
	}{Tier: tier, Models: catalog})
	if err != nil {
		return "", fmt.Errorf("编码账户模型目录指纹: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data)), nil
}

func accountCooldown(account *Account, modelID string, now time.Time) (CooldownState, bool) {
	var selected CooldownState
	for _, key := range []string{globalCooldownKey, modelID} {
		if key == "" {
			continue
		}
		cooldown, exists := account.runtime.Cooldowns[key]
		if !exists || !cooldown.Active(now) {
			continue
		}
		if selected.Until.IsZero() || cooldown.Until.After(selected.Until) {
			selected = cooldown
		}
	}
	return selected, !selected.Until.IsZero()
}

// shortCooldownActive 判断冷却是仍生效、剩余不到 ShortCooldownMax 的分钟限额或限流冷却（rateCooldownReason）：账号全局 * 上的
// 这类冷却只等到期，同账号其他请求或非生成操作的成功不提前清除（取得租约更晚的请求先到上游并成功，证明不了这一分钟的额度已经恢复）。
// 其他原因的冷却（转录上传等暂时故障的 30 秒冷却、长冷却的最后一段）照旧被成功清除
func shortCooldownActive(cooldown CooldownState, now time.Time) bool {
	return cooldown.Active(now) && cooldown.Until.Sub(now) < ShortCooldownMax && rateCooldownReason(cooldown.Reason)
}

func selectionAccessScope(selection AccountSelection) string {
	if scope := strings.TrimSpace(selection.ModelAccessScope); scope != "" {
		return scope
	}
	return strings.TrimPrefix(strings.TrimSpace(selection.ModelID), "models/")
}

func acquireAccountFileLease(storagePath string) (*flock.Flock, string, error) {
	if storagePath == "" {
		return nil, "", nil
	}
	accountDirectory := filepath.Dir(storagePath)
	leaseDirectory := filepath.Join(filepath.Dir(accountDirectory), ".leases")
	if err := os.MkdirAll(leaseDirectory, 0o700); err != nil {
		return nil, "", fmt.Errorf("创建账户租约目录: %w", err)
	}
	leasePath := filepath.Join(leaseDirectory, filepath.Base(accountDirectory)+".lock")
	leaseLock := flock.New(leasePath)
	locked, err := leaseLock.TryLock()
	if err != nil {
		return nil, leasePath, fmt.Errorf("锁定账户租约: %w", err)
	}
	if !locked {
		return nil, leasePath, errAccountLeaseBusy
	}
	return leaseLock, leasePath, nil
}

func acquireAccountPublishLease(account *Account, validate bool) (*AccountPublishLease, error) {
	if account == nil || strings.TrimSpace(account.ID) == "" {
		return nil, fmt.Errorf("账户未初始化")
	}
	requestLock, _, err := acquireAccountFileLease(account.StoragePath)
	if errors.Is(err, errAccountLeaseBusy) {
		return nil, fmt.Errorf("%w: %s", ErrAccountLeased, account.ID)
	}
	if err != nil {
		return nil, err
	}
	account.runtimeMu.Lock()
	runtimeLock, err := lockRuntimeState(context.Background(), account)
	if err != nil {
		account.runtimeMu.Unlock()
		if requestLock != nil {
			_ = requestLock.Unlock()
		}
		return nil, err
	}
	if validate {
		if err := validatePersistentAccountFiles(account); err != nil {
			if runtimeLock != nil {
				_ = runtimeLock.Unlock()
			}
			account.runtimeMu.Unlock()
			if requestLock != nil {
				_ = requestLock.Unlock()
			}
			return nil, err
		}
	}
	account.storageMu.Lock()
	account.persistenceLocked = true
	account.storageMu.Unlock()
	return &AccountPublishLease{account: account, requestLock: requestLock, runtimeLock: runtimeLock}, nil
}

// Release 结束新账户运行时发布窗口
func (lease *AccountPublishLease) Release() error {
	if lease == nil || lease.account == nil {
		return nil
	}
	lease.once.Do(func() {
		lease.account.storageMu.Lock()
		lease.account.persistenceLocked = false
		lease.account.storageMu.Unlock()
		if lease.runtimeLock != nil {
			lease.err = lease.runtimeLock.Unlock()
		}
		lease.account.runtimeMu.Unlock()
		if lease.requestLock != nil {
			lease.err = errors.Join(lease.err, lease.requestLock.Unlock())
		}
	})
	return lease.err
}

// AcquireAccountRuntimeLease 锁定当前用户下的账户 WAA runtime
func AcquireAccountRuntimeLease(accountID string) (*AccountRuntimeLease, error) {
	accountID, err := normalizeAccountEmail(accountID)
	if err != nil {
		return nil, err
	}
	cacheRoot, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("读取用户缓存目录: %w", err)
	}
	directory := filepath.Join(cacheRoot, "AIStudio2API", "runtime-leases")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, fmt.Errorf("创建 WAA runtime 租约目录: %w", err)
	}
	lock := flock.New(filepath.Join(directory, accountID+".lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("锁定账户 WAA runtime: %w", err)
	}
	if !locked {
		return nil, fmt.Errorf("%w: %s 已由另一个 AIStudio2API runtime 使用", ErrAccountLeased, accountID)
	}
	return &AccountRuntimeLease{lock: lock}, nil
}

// Release 释放账户 WAA runtime 锁
func (lease *AccountRuntimeLease) Release() error {
	if lease == nil || lease.lock == nil {
		return nil
	}
	lease.once.Do(func() {
		lease.err = lease.lock.Unlock()
	})
	return lease.err
}

func ensureJSONEnd(decoder *json.Decoder) error {
	var trailing any
	err := decoder.Decode(&trailing)
	if errors.Is(err, io.EOF) {
		return nil
	}
	if err == nil {
		return fmt.Errorf("文件包含多个 JSON 值")
	}
	return err
}

func accountEmailID(accountConfig AccountConfig, state StorageState) (string, error) {
	candidate := strings.TrimSpace(accountConfig.Label)
	if extension, exists, err := state.AuthExtension(); err != nil {
		return "", err
	} else if exists && strings.TrimSpace(extension.Source.Email) != "" {
		candidate = strings.TrimSpace(extension.Source.Email)
	}
	return normalizeAccountEmail(candidate)
}

func normalizeAccountEmail(candidate string) (string, error) {
	candidate = strings.TrimSpace(candidate)
	address, err := mail.ParseAddress(candidate)
	if err != nil || !strings.EqualFold(strings.TrimSpace(address.Address), candidate) {
		return "", fmt.Errorf("账户必须填写 Google 邮箱")
	}
	id := strings.ToLower(strings.TrimSpace(address.Address))
	if id == "." || id == ".." || strings.ContainsAny(id, `<>:"/\|?*`) {
		return "", fmt.Errorf("账户邮箱不能用作目录名: %s", id)
	}
	return id, nil
}

func cloneAccountModels(models []Model) []Model {
	result := make([]Model, len(models))
	for index, model := range models {
		result[index] = model
		result[index].Methods = append([]string(nil), model.Methods...)
		result[index].AccessModes = append([]int64(nil), model.AccessModes...)
		if model.Channels != nil {
			// 保持 nil 与空切片的区别（JSON 与 reflect.DeepEqual 不变），不与原切片共用底层数组
			result[index].Channels = slices.Clone(model.Channels)
		}
		if model.Capabilities != nil {
			result[index].Capabilities = make(map[string]bool, len(model.Capabilities))
			for key, value := range model.Capabilities {
				result[index].Capabilities[key] = value
			}
		}
		if model.CapabilityOptions != nil {
			result[index].CapabilityOptions = make(map[string][]string, len(model.CapabilityOptions))
			for key, value := range model.CapabilityOptions {
				result[index].CapabilityOptions[key] = append([]string(nil), value...)
			}
		}
	}
	return result
}

func canonicalAccountModelID(account *Account, modelID string) string {
	for _, model := range account.Models {
		if modelMatchesID(model, modelID) {
			return model.ID
		}
	}
	return modelID
}

func modelAccessState(account *Account, modelID string) ModelAccessState {
	return account.runtime.ModelAccess[canonicalAccountModelID(account, modelID)].State
}

func modelCatalogEntryChanged(current []Model, next []Model, modelID string) bool {
	currentModel, currentFound := findCatalogModel(current, modelID)
	nextModel, nextFound := findCatalogModel(next, modelID)
	return currentFound != nextFound || !reflect.DeepEqual(currentModel, nextModel)
}

func modelAccessCatalogModelID(current []Model, next []Model, modelAccessScope string) string {
	if _, found := findCatalogModel(current, modelAccessScope); found {
		return modelAccessScope
	}
	if _, found := findCatalogModel(next, modelAccessScope); found {
		return modelAccessScope
	}
	separator := strings.LastIndex(modelAccessScope, ":")
	if separator < 0 || separator+1 >= len(modelAccessScope) {
		return modelAccessScope
	}
	modelID := modelAccessScope[separator+1:]
	if _, found := findCatalogModel(current, modelID); found {
		return modelID
	}
	if _, found := findCatalogModel(next, modelID); found {
		return modelID
	}
	return modelAccessScope
}

func catalogEntriesChanged(current []Model, next []Model) bool {
	for _, model := range current {
		if modelCatalogEntryChanged(current, next, model.ID) {
			return true
		}
	}
	for _, model := range next {
		if modelCatalogEntryChanged(current, next, model.ID) {
			return true
		}
	}
	return false
}

func findCatalogModel(models []Model, modelID string) (Model, bool) {
	for _, model := range models {
		if modelMatchesID(model, modelID) {
			return model, true
		}
	}
	return Model{}, false
}

func benefitTierPriority(tier BenefitTier) int {
	switch tier {
	case BenefitTierFree:
		return 0
	case BenefitTierPlus:
		return 1
	case BenefitTierPro:
		return 2
	case BenefitTierUltra:
		return 3
	default:
		return 4
	}
}

func cloneCooldowns(cooldowns map[string]CooldownState) map[string]CooldownState {
	if len(cooldowns) == 0 {
		return nil
	}
	result := make(map[string]CooldownState, len(cooldowns))
	for key, cooldown := range cooldowns {
		result[key] = cooldown
	}
	return result
}

func fileExists(filePath string) bool {
	info, err := os.Stat(filePath)
	return err == nil && !info.IsDir()
}

func timePointer(value time.Time) *time.Time {
	copy := value
	return &copy
}
