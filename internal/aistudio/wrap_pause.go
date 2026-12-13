package aistudio

import (
	"fmt"
	"sync"
	"time"
)

// full- 工具包裹的进程内暂停记忆（docs/anti-truncation.md 3.6.8 的进程级记忆里“发一段就停”的这一部分，提前到第一期）：按“目录模型 ID + 通道
// （Playground/Build）”记。同一键连续 3 次出现“发一段就停”（包裹轮以 stop 结束、本轮恰好 1 个有效 final 且 more=true，没有幽灵调用、参数不符、
// 绕过、策略提示帧嫌疑与明确拦截，本请求因此立即降级为不包裹，见 wrap.go 的 judgeWrap）就暂停包裹 30 分钟：这期间该键的 full- 请求不包裹、照常
// 加结束标记（wrapEligible 第 12 条），每请求写一行 `工具包裹 | 不包裹：本模型近期连续 3 次发一段就停，暂停包裹至 HH:MM`。
//
// 认出即记（在发救援轮的护栏之前，见 continuation.go 的 decodeRounds）：护栏（救援轮数用完、剩余输出额度不足、过载收紧、达到最多轮数）不让发
// 降级轮时本请求不降级、账本不记 wrap_degraded 与 one_chunk、不写降级的 WARN，按 3.16 体面结束，但仍计入记忆（模型的行为与能不能再发一轮无关；
// 这时最终结果行的触发原因里有“发一段就停（疑似在等回执）”）。
//
// 计数清零：该键的一次包裹轮里交出 ≥2 个有效 final，或第一轮就 more=false 写完（只清计数，已开始的暂停照常到期）。到期自动恢复，计数从零开始。
// W8 第 2 次与其他原因的降级不计入（第二期再看），不包裹的请求不影响计数。不新增配置项（第 8 步的 4 个配置不含它，先看数据）。
//
// 挂在 Client 上（零值可用：测试里直接构造的 Client 同样能用），并发安全（mutex），时钟可注入（now 为空时用 time.Now）
const (
	// wrapPauseStreak 为暂停包裹前连续“发一段就停”的次数，wrapPauseDuration 为暂停时长
	wrapPauseStreak   = 3
	wrapPauseDuration = 30 * time.Minute
	// wrapPausedReasonFormat 为暂停期间不包裹的原因（写进 `工具包裹 | 不包裹：<原因>`，HH:MM 为恢复包裹的时刻）
	wrapPausedReasonFormat = "本模型近期连续 %d 次发一段就停，暂停包裹至 %s"
)

// wrapPauseKey 为暂停记忆的键：目录模型 ID 与发送通道
type wrapPauseKey struct {
	model   string
	channel Channel
}

// wrapPauseEntry 为一个键的记忆：streak 为连续“发一段就停”的次数，until 为暂停包裹到什么时候（零值为没有暂停）
type wrapPauseEntry struct {
	streak int
	until  time.Time
}

// wrapPauseMemory 为进程内的包裹暂停记忆（见文件开头说明）
type wrapPauseMemory struct {
	mu sync.Mutex
	// now 为时钟（测试注入），为空时用 time.Now
	now     func() time.Time
	entries map[wrapPauseKey]wrapPauseEntry
}

// clock 返回当前时刻（调用方持有锁）
func (memory *wrapPauseMemory) clock() time.Time {
	if memory.now != nil {
		return memory.now()
	}
	return time.Now()
}

// expireLocked 清掉已经到期的暂停（到期自动恢复，计数从零开始），返回这个键现在的记忆
func (memory *wrapPauseMemory) expireLocked(key wrapPauseKey, now time.Time) wrapPauseEntry {
	entry, found := memory.entries[key]
	if found && !entry.until.IsZero() && !now.Before(entry.until) {
		delete(memory.entries, key)
		return wrapPauseEntry{}
	}
	return entry
}

// pausedUntil 返回这个键暂停包裹到什么时候，没有暂停（或已到期）时为零值
func (memory *wrapPauseMemory) pausedUntil(key wrapPauseKey) time.Time {
	memory.mu.Lock()
	defer memory.mu.Unlock()
	return memory.expireLocked(key, memory.clock()).until
}

// noteOneChunk 记下这个键的一次“发一段就停”：连续第 3 次时开始暂停 30 分钟，返回暂停到的时刻与这一次是否开始了暂停。已在暂停中（暂停开始之前
// 发出、之后才结束的请求）时不延长暂停、不再计数
func (memory *wrapPauseMemory) noteOneChunk(key wrapPauseKey) (time.Time, bool) {
	memory.mu.Lock()
	defer memory.mu.Unlock()
	now := memory.clock()
	entry := memory.expireLocked(key, now)
	if !entry.until.IsZero() {
		return entry.until, false
	}
	entry.streak++
	started := entry.streak >= wrapPauseStreak
	if started {
		entry.until = now.Add(wrapPauseDuration)
	}
	if memory.entries == nil {
		memory.entries = make(map[wrapPauseKey]wrapPauseEntry)
	}
	memory.entries[key] = entry
	return entry.until, started
}

// reset 清零这个键的计数（包裹轮交出 ≥2 个有效 final，或第一轮就 more=false 写完）：只清计数，已开始的暂停照常到期
func (memory *wrapPauseMemory) reset(key wrapPauseKey) {
	memory.mu.Lock()
	defer memory.mu.Unlock()
	entry := memory.expireLocked(key, memory.clock())
	switch {
	case entry.streak == 0:
	case entry.until.IsZero():
		delete(memory.entries, key)
	default:
		entry.streak = 0
		memory.entries[key] = entry
	}
}

// wrapPausedReason 返回暂停期间不包裹的原因
func wrapPausedReason(until time.Time) string {
	return fmt.Sprintf(wrapPausedReasonFormat, wrapPauseStreak, until.Format("15:04"))
}

// wrapPausedUntil 返回这次发送的包裹暂停时刻（只对 full- 请求查记忆，其他请求不碰锁、恒为零值）
func (c *Client) wrapPausedUntil(request GenerateRequest, model string, channel Channel) time.Time {
	if !request.FullOutput {
		return time.Time{}
	}
	return c.wrapPause.pausedUntil(wrapPauseKey{model: model, channel: channel})
}
