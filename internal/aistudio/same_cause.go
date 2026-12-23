package aistudio

import (
	"context"
	"strings"
	"sync"
)

// 同因护栏（docs/anti-truncation.md 3.14.2）：同一个请求里同样的原因反复出现就停，不再白耗额度与每分钟名额。
//
// 状态每个请求一份（生成服务在 generateWithRetry 里建、挂到请求上下文上，照 RegenerationBudget 的写法），换号的各次尝试与额度用完改用
// 其他模型共用（RegenerationBudget 在 generateForModel 里建，改用其他模型时会新建一份，所以请求级的“交出前出现过的原因”不能记在它上面）；
// Generate 的重新生成与续写循环都读写它。下表“交出后”与“什么时候停”只数交出后的救援轮（交出前的重新生成是所有请求现有的规则，次数不变；
// 交出前因 MALFORMED_RESPONSE 重新生成过也记在这里，只用于判断“再次出现”）：
//   - 工具类（unexpected_tool_call、malformed_function_call）：续写 1 轮，加工具说明；加说明后再出现一次就停；
//   - other / unspecified：续写 1 轮；再次出现时，这一轮写出了明显进展（rescueProgressBytes）就接着续写，没有就停；
//   - MALFORMED_RESPONSE：续写 1 轮、不加任何说明，再次出现（含交出前已因它重新生成过）就停；
//   - 断流：同一类断流（没有完成帧、帧间 EOF、页面读流报错、浏览器连接断开、连接重置、流尾 5xx 等）连续 2 次、第 2 次那一轮没有明显进展就停；
//     浏览器无回应、流尾 504 各最多 1 次；
//   - 上游拦截：内容类原因（safety、recitation、blocklist、prohibited_content、spii）按拦截救援阶梯换写法续写，同一断点最多
//     1+ANTI_TRUNCATION_BLOCK_RETRIES 轮（3.14.6，级数记在 blockRung 上），出现过阶梯判定之后（blockSeen）被拦那一轮还没交出的残句退回到上一个
//     完整句子（3.9.1）；其他拦截原因与 ANTI_TRUNCATION_BLOCK_RETRIES=0 时同一拦截原因连续 2 次就停，不看进展；
//   - 思考耗尽重发每请求 1 次；
//   - 标记核对与包裹核对（W6、W7）合起来每请求 1 次；结尾核对（结尾的代码块或自定义标签没闭合，docs/anti-truncation.md 3.5.5）另计每请求 1 次，
//     发出时同时记一次核对（之后不再发标记核对或包裹核对），所以一个请求最多 2 轮核对。
//
// 护栏的先后（3.4）：救援轮数用完、无进展、同因重复、同一位置反复断、剩余额度、过载（见 rescue.go 的 guard）。
// 交出前“加了工具说明仍是工具类原因就不发第 2 次”按那一次发送本身判断，见 generate.go。
// 另记上一次生成的同因类别与连续次数（交出前的各次发送与交出后的各轮都算），只写进“中断记录”日志行的“同因连续”（见 noteStreak）

// 同因护栏的原因类（每请求 1 次的救援）
const (
	sameCauseTool      = "tool"
	sameCauseOther     = "other"
	sameCauseMalformed = "malformed_response"
	sameCauseStall     = "stall"
	sameCauseTimeout   = "timeout"
	sameCauseThought   = "thought"
	// sameCauseCheck 为核对轮（标记核对，判定表第 2 行；包裹核对 W6、W7 共用，所有者第 13 条）：每请求最多 1 次
	sameCauseCheck = "check"
	// sameCauseShape 为结尾核对轮（判定表第 1a 行与第 2 行、W7 的合并，docs/anti-truncation.md 3.5.5）：每请求最多 1 次，发出时同时记 sameCauseCheck
	sameCauseShape = "shape"
)

// SameCauseGuard 为一个请求的同因护栏状态。方法都 nil 安全（为 nil 时不记、不拦；续写循环在没有挂状态时另建一份，不靠这一点放行，
// 见 newRescueRun），可以在多个 goroutine 里调用
type SameCauseGuard struct {
	mu sync.Mutex
	// used 为已经发过的每请求 1 次的救援（按原因类）
	used map[string]bool
	// lastBreak 为上一轮（交出后、续写循环里）以哪一类断流结束并发了断点续写，不是断流或没有续写时为空
	lastBreak string
	// hinted 为本请求加过工具说明；toolHinted 为工具类原因的那一轮异常结束续写加了工具说明（停止原因写“已加工具说明”）
	hinted, toolHinted bool
	// askSearchNoted 为已写过“提示里要求联网搜索，但请求没有开启搜索工具”的日志行
	askSearchNoted bool
	// malformedRegenerated 为本请求交出前已因 MALFORMED_RESPONSE 重新生成过（换号之前的尝试与改用其他模型之前的运行都算）：交出后再出现
	// 视为“再次出现”，不续写（判定表第 7a 行）
	malformedRegenerated bool
	// blockRegenerated 为本请求交出前已因上游内容拦截降低思考重新生成过（换号之前的尝试与改用其他模型之前的运行都算）：那次拦截没有触发码，“本请求之前
	// 被内容拦截过”要靠它认出（见 rescueRun.blockedBefore）。一旦记下不再清除
	blockRegenerated bool
	// lastClass 为上一次生成的同因类别（见 sameCauseClass，空为不算同因），streak 为它连续出现的次数
	lastClass string
	streak    int
	// wrapDegraded 为本请求的 full- 工具包裹已降级为不包裹（之后的各次尝试不再包裹，docs/anti-truncation.md 3.6.2 第 11 条）
	wrapDegraded bool
	// noted 为每请求最多写一行的日志（结束标记加了没加、正文中间出现结束标记、最大输出截到单轮上限等，按整句去重；普通请求也用它去重）
	noted map[string]bool
	// blockRung 为拦截救援阶梯在当前断点已发到第几级（1–4，0 为还没有阶梯判定或已有一轮写出明显进展，docs/anti-truncation.md 3.14.6）：决定发阶梯轮时
	// 写入这一轮的级；任何一轮写出 rescueProgressBytes 以上的新正文时清零（新断点）；中间夹着的其他救援轮与第 17 行的重发不改它。请求级，换号后接着算
	blockRung int
	// blockSeen 为本请求出现过拦截救援阶梯判定（决定发过阶梯轮，任何一级）：之后的各轮（每个 Generate 的第一轮除外）扣住句末之后的残句，被内容拦截、
	// 判定按阶梯续写时丢掉（尾部扣住，docs/anti-truncation.md 3.9.1）。请求级，换号后照样带着；一旦记下不再清除
	blockSeen bool
}

// NewSameCauseGuard 返回一个请求的同因护栏状态
func NewSameCauseGuard() *SameCauseGuard {
	return &SameCauseGuard{used: make(map[string]bool)}
}

type sameCauseGuardContextKey struct{}

// ContextWithSameCauseGuard 把请求的同因护栏状态挂到上下文上；没有挂时每次 Generate 各自建一份
func ContextWithSameCauseGuard(ctx context.Context, guard *SameCauseGuard) context.Context {
	if guard == nil {
		return ctx
	}
	return context.WithValue(ctx, sameCauseGuardContextKey{}, guard)
}

// sameCauseGuardFrom 返回上下文上的同因护栏状态，没有挂时新建一份
func sameCauseGuardFrom(ctx context.Context) *SameCauseGuard {
	if guard, _ := ctx.Value(sameCauseGuardContextKey{}).(*SameCauseGuard); guard != nil {
		return guard
	}
	return NewSameCauseGuard()
}

// usedClass 判断这一类每请求 1 次的救援已经发过
func (guard *SameCauseGuard) usedClass(class string) bool {
	if guard == nil {
		return false
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.used[class]
}

// take 记下发出了这一类每请求 1 次的救援
func (guard *SameCauseGuard) take(class string) {
	if guard == nil || class == "" {
		return
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if guard.used == nil {
		guard.used = make(map[string]bool)
	}
	guard.used[class] = true
}

// repeatedBreak 判断上一轮也以同一类断流结束并发了断点续写（kind 为空时为假）
func (guard *SameCauseGuard) repeatedBreak(kind string) bool {
	if guard == nil || kind == "" {
		return false
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.lastBreak == kind
}

// setLastBreak 在决定发下一轮时记下这一轮的断流类别（不是断流时为空）
func (guard *SameCauseGuard) setLastBreak(kind string) {
	if guard == nil {
		return
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	guard.lastBreak = kind
}

// blockRungValue 返回拦截救援阶梯在当前断点已发到的级（0 为还没有）
func (guard *SameCauseGuard) blockRungValue() int {
	if guard == nil {
		return 0
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.blockRung
}

// setBlockRung 在决定发阶梯轮时记下这一轮的级，有一轮写出明显进展时清零
func (guard *SameCauseGuard) setBlockRung(rung int) {
	if guard == nil {
		return
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	guard.blockRung = rung
}

// markBlockSeen 在决定发拦截救援阶梯轮时记下本请求出现过阶梯判定（尾部扣住从下一轮起启用）
func (guard *SameCauseGuard) markBlockSeen() {
	if guard == nil {
		return
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	guard.blockSeen = true
}

// blockSeenBefore 判断本请求出现过拦截救援阶梯判定（换号之前的尝试也算）
func (guard *SameCauseGuard) blockSeenBefore() bool {
	if guard == nil {
		return false
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.blockSeen
}

// markHinted 记下本请求加了一次工具说明（tool 为工具类原因的异常结束续写）
func (guard *SameCauseGuard) markHinted(tool bool) {
	if guard == nil {
		return
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	guard.hinted = true
	guard.toolHinted = guard.toolHinted || tool
}

// hintedBefore 判断本请求加过工具说明
func (guard *SameCauseGuard) hintedBefore() bool {
	if guard == nil {
		return false
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.hinted
}

// toolRescueHinted 判断工具类原因的那一轮异常结束续写加了工具说明
func (guard *SameCauseGuard) toolRescueHinted() bool {
	if guard == nil {
		return false
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.toolHinted
}

// noteAskSearch 在第一次调用时返回真（“要求联网但没开工具”的日志每请求最多一行）
func (guard *SameCauseGuard) noteAskSearch() bool {
	if guard == nil {
		return true
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if guard.askSearchNoted {
		return false
	}
	guard.askSearchNoted = true
	return true
}

// noteOnce 在这一句第一次出现时返回真（每请求最多写一行的日志按整句去重；为 nil 时恒为真）
func (guard *SameCauseGuard) noteOnce(line string) bool {
	if guard == nil {
		return true
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	if guard.noted[line] {
		return false
	}
	if guard.noted == nil {
		guard.noted = make(map[string]bool)
	}
	guard.noted[line] = true
	return true
}

// noteMalformedRegeneration 记下本请求交出前因 MALFORMED_RESPONSE 重新生成过
func (guard *SameCauseGuard) noteMalformedRegeneration() {
	if guard == nil {
		return
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	guard.malformedRegenerated = true
}

// malformedRegeneratedBefore 判断本请求（各次尝试与改用其他模型的各次运行合起来）交出前已因 MALFORMED_RESPONSE 重新生成过
func (guard *SameCauseGuard) malformedRegeneratedBefore() bool {
	if guard == nil {
		return false
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.malformedRegenerated
}

// noteBlockRegeneration 记下本请求交出前因上游内容拦截重新生成过
func (guard *SameCauseGuard) noteBlockRegeneration() {
	if guard == nil {
		return
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	guard.blockRegenerated = true
}

// blockRegeneratedBefore 判断本请求（各次尝试与改用其他模型的各次运行合起来）交出前已因上游内容拦截重新生成过
func (guard *SameCauseGuard) blockRegeneratedBefore() bool {
	if guard == nil {
		return false
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.blockRegenerated
}

// markWrapDegraded 记下本请求的工具包裹已降级为不包裹
func (guard *SameCauseGuard) markWrapDegraded() {
	if guard == nil {
		return
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	guard.wrapDegraded = true
}

// wrapDegradedBefore 判断本请求的工具包裹已降级为不包裹（换号的各次尝试与改用其他模型的各次运行合起来）
func (guard *SameCauseGuard) wrapDegradedBefore() bool {
	if guard == nil {
		return false
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	return guard.wrapDegraded
}

// noteStreak 按发生顺序记下一次生成的同因类别，返回这一类连续出现的次数（含这一次）；class 为空（不算同因的结束）时清零并返回 0
func (guard *SameCauseGuard) noteStreak(class string) int {
	if guard == nil {
		return 0
	}
	guard.mu.Lock()
	defer guard.mu.Unlock()
	switch {
	case class == "":
		guard.lastClass, guard.streak = "", 0
	case class == guard.lastClass:
		guard.streak++
	default:
		guard.lastClass, guard.streak = class, 1
	}
	return guard.streak
}

// breakKind 返回断流原因码的类别（同一类断流连续 2 次就停）：读流中断的各种分类、流尾 5xx（不分具体状态码）与正文开始后上游静默（quiet，
// 第 5 步：本服务判断流，docs/anti-truncation.md 3.14.2 断流一行；包裹轮因静默连续第 2 次先降级再续写 1 轮，见 wrap.go 的 judgeWrap）；
// 浏览器无回应（每请求最多 1 次，另外计）、本服务的其他期限（首事件后空闲期限、总时长上限）与其他原因为空
func breakKind(cause string) string {
	switch {
	case cause == "browser_stall":
		return ""
	case cause == "quiet":
		return "quiet"
	case strings.HasPrefix(cause, "trailer_5xx:"):
		return "trailer_5xx"
	case breakCauses[cause] != "":
		return cause
	}
	return ""
}
