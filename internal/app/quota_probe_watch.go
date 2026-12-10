package app

import (
	"cmp"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// 额度试探 P3 的运行日志、拦下计数与管理页推送（quotaProbeGuard.onChange，见 docs/logging.md“额度试探（冷启动学习期）”）。
//
// 每个“请求号池 × 模型”的状态变化（进入学习期、暂停、试探失败、解除暂停、退出学习期、设置关闭）写一行
// `额度试探 | 模型= | 号池= | 状态= | 在途= | 连续失败= | 近 1 分钟拦下=`（logDurable，来源 service），同键每分钟最多一行：
//   - 事件在守卫放锁之后交出，不同协程交出的顺序可能与发生顺序不同：按 seq 丢弃过时的状态变化（seq 不大于这个键最近应用的，
//     或不大于最近一次设置关闭的）；拦下照样计数
//   - 同一批事件里一个键最多一行，写最后的状态，之前的变化计入合并说明（onGateEvents 可能一批给出解除暂停与退出学习期，写一行“已退出”）
//   - 距这个键上一次写出不满 quotaProbeWatchInterval（或还有积压）时只记下最后的状态与变化次数，到时由 flush（keepWarm 每 5 秒的
//     quotaProbeTick）补写，末尾带“60 秒内合并 N 次变化”；日志不会停在旧状态
//   - 例外（与模型过载刹车相同，用户 12-10 的决定）：设置关闭的退出（原因=设置关闭）立即写出，在设置行之前，积压的变化并进这一行的合并说明；
//     停止服务时（finishStop 的写出步骤）flushAll 立即写出全部积压的行。这两种情况同一个键一分钟内可以有两行
//
// 锁顺序：（settingsMu →）watch.mu → requestRegistry.mu（写日志，logDurable 不阻塞）；持有 requestRegistry.mu 的路径从不进入 watch，
// watch 也不调用守卫的方法。行在 watch.mu 内写出，同一个键的行按 seq 的先后进日志

// quotaProbeWatchInterval 为同一键两行状态日志的最短间隔（同键每分钟最多一行；设置关闭的退出与停止服务时的补写除外）
const quotaProbeWatchInterval = time.Minute

// 状态行的状态
const (
	quotaProbeStateLearning = "学习中"
	quotaProbeStatePaused   = "暂停中"
	quotaProbeStateExited   = "已退出"
)

// quotaProbeSettingsOff 为设置关闭的退出原因（闸门 ClearAll 的原因与守卫 Cleared 事件的 why）
const quotaProbeSettingsOff = "设置关闭"

// quotaProbeWatch 只在自己的 mu 内读写，不调用守卫的方法
type quotaProbeWatch struct {
	now         func() time.Time        // = guard.clock（测试用假时钟）
	learnWindow time.Duration           // = guard.params.learnWindow
	logf        func(level, msg string) // 测试替换；nil 时 requests.logDurable("service", level, msg)
	requests    *requestRegistry        // 可以为 nil
	mu          sync.Mutex
	keys        map[gateKey]*quotaProbeWatchKey
	clearedSeq  uint64
	pendingKeys atomic.Int64 // 有待写行的键数
	entries     atomic.Int64 // len(keys)（tick 的快速判断）
}

// quotaProbeWatchKey 为一个键的观察状态
type quotaProbeWatchKey struct {
	seq     uint64 // 最近一次应用的状态变化序号
	state   string // "" | 学习中 | 暂停中 | 已退出
	streak  int    // 最近一次应用的状态变化里的连续失败（设置关闭的行用它）
	segment int    // 本段拦下：进入学习期时清零
	seconds [60]struct {
		unix  int64
		count int32
	} // 近 1 分钟拦下，按 Unix 秒取模
	lastAt  time.Time       // 最近一次写出状态行
	pending *quotaProbeLine // 限频期间最后的状态
	merged  quotaProbeMerged
}

// quotaProbeMerged 为上一次写出以来的状态变化次数（含要写的这一次）
type quotaProbeMerged struct {
	learning, paused, resumed, exited int
}

func (merged quotaProbeMerged) total() int {
	return merged.learning + merged.paused + merged.resumed + merged.exited
}

// quotaProbeLine 为一行状态日志的内容（拦下数在写出时才算）
type quotaProbeLine struct {
	level       string
	state       string
	inflight    int
	streak      int
	extra       string
	settingsOff bool
}

// newQuotaProbeWatch 创建观察方；requests 可以为 nil（测试经 logf 收行）
func newQuotaProbeWatch(requests *requestRegistry, now func() time.Time, learnWindow time.Duration) *quotaProbeWatch {
	return &quotaProbeWatch{now: now, learnWindow: learnWindow, requests: requests, keys: make(map[gateKey]*quotaProbeWatchKey)}
}

// keyLocked 返回键的观察状态，没有时建立。调用方持有 mu
func (watch *quotaProbeWatch) keyLocked(key gateKey) *quotaProbeWatchKey {
	entry := watch.keys[key]
	if entry == nil {
		entry = &quotaProbeWatchKey{}
		watch.keys[key] = entry
		watch.entries.Store(int64(len(watch.keys)))
	}
	return entry
}

// observe 接收守卫的一批事件（quotaProbeGuard.onChange，在守卫的全部锁之外）：按顺序应用、每个键最多写一行最后的状态；
// 有状态变化时通知管理页推送一次状态（只有拦下时不通知）
func (watch *quotaProbeWatch) observe(events []quotaProbeEvent) {
	if watch == nil || len(events) == 0 {
		return
	}
	now := watch.now()
	watch.mu.Lock()
	var order []gateKey
	lines := make(map[gateKey]quotaProbeLine)
	// released 为这一批里刚应用了暂停解除的键：紧接着的退出学习期（不保留级别的解除：设置关闭、到期后长时间没有请求）算一次退出
	released := make(map[gateKey]bool)
	note := func(key gateKey, line quotaProbeLine) {
		if _, seen := lines[key]; !seen {
			order = append(order, key)
		}
		lines[key] = line
	}
	changed := false
	for _, event := range events {
		switch {
		case event.kind == quotaProbeBlocked:
			entry := watch.keyLocked(event.key)
			entry.segment++
			entry.addBlocked(event.at)
			continue
		case event.kind == quotaProbeReleased && !event.pause:
			// 名额没有证据放开：只有在途数变化，键的状态不变
			continue
		case event.kind == quotaProbeCleared:
			if event.seq <= watch.clearedSeq {
				continue
			}
			watch.clearedSeq = event.seq
			// 设置关闭：学习中、暂停中的键都退出（按号池与模型的顺序写）。setLimit 已给每个名额出了结论，在途为 0；连续失败与原因为
			// 清掉时记录里的（event.exits；没有时用这个键最近一次应用的连续失败与设置关闭）：学习期已结束、还没等到清理的记录按清理的原因
			// 退出（不计入设置行的解除数），这一行按普通限频写，只有原因为设置关闭的立即写。事件自己的 inflight（全部键解除的个数）与
			// streak（0）不写
			keys := make([]gateKey, 0, len(watch.keys))
			for key, entry := range watch.keys {
				if entry.state == quotaProbeStateLearning || entry.state == quotaProbeStatePaused {
					keys = append(keys, key)
				}
			}
			slices.SortFunc(keys, func(a, b gateKey) int {
				return cmp.Or(cmp.Compare(a.partition, b.partition), cmp.Compare(a.model, b.model))
			})
			for _, key := range keys {
				entry := watch.keys[key]
				why := quotaProbeSettingsOff
				if exit, ok := event.exits[key]; ok {
					entry.streak, why = exit.streak, exit.why
				}
				entry.state = quotaProbeStateExited
				entry.merged.exited++
				note(key, quotaProbeLine{level: "INFO", state: quotaProbeStateExited, streak: entry.streak,
					extra: " | 原因=" + why, settingsOff: why == quotaProbeSettingsOff})
				changed = true
			}
			continue
		}
		entry := watch.keyLocked(event.key)
		if event.seq <= entry.seq || event.seq <= watch.clearedSeq {
			continue
		}
		entry.seq, entry.streak = event.seq, event.streak
		line, ok := watch.applyLocked(entry, event)
		if !ok {
			continue
		}
		if event.kind == quotaProbeLearningEnded && released[event.key] {
			// 解除暂停后直接退出学习期：只算一次退出
			entry.merged.resumed--
		}
		released[event.key] = event.kind == quotaProbeReleased
		note(event.key, line)
		changed = true
	}
	for _, key := range order {
		watch.offerLocked(key, watch.keys[key], lines[key], now)
	}
	watch.mu.Unlock()
	if changed && watch.requests != nil {
		watch.requests.noteAdminFeed(feedStatus)
	}
}

// applyLocked 把一个状态变化应用到键上，返回这次变化对应的行。调用方持有 mu
func (watch *quotaProbeWatch) applyLocked(entry *quotaProbeWatchKey, event quotaProbeEvent) (quotaProbeLine, bool) {
	line := quotaProbeLine{level: "INFO", inflight: event.inflight, streak: event.streak}
	switch event.kind {
	case quotaProbeLearningStarted:
		entry.segment = 0
		entry.merged.learning++
		line.state = quotaProbeStateLearning
		line.extra = " | 学习至=" + overloadClockText(event.until)
	case quotaProbeTripped:
		entry.merged.paused++
		line.level, line.state = "WARN", quotaProbeStatePaused
		line.extra = fmt.Sprintf(" | 级别=%d | 恢复=%s", event.level, overloadClockText(event.until))
	case quotaProbeProbeFailed:
		entry.merged.paused++
		line.level, line.state = "WARN", quotaProbeStatePaused
		line.extra = fmt.Sprintf(" | 级别=%d | 恢复=%s | 原因=试探失败", event.level, overloadClockText(event.until))
	case quotaProbeReleased:
		entry.merged.resumed++
		line.state = quotaProbeStateLearning
		line.extra = fmt.Sprintf(" | 学习至=%s | 级别=%d | 原因=%s", overloadClockText(event.at.Add(watch.learnWindow)), event.level, event.why)
	case quotaProbeLearningEnded:
		entry.merged.exited++
		line.state = quotaProbeStateExited
		line.extra = " | 原因=" + event.why
		line.settingsOff = event.why == quotaProbeSettingsOff
	default:
		return quotaProbeLine{}, false
	}
	entry.state = line.state
	return line, true
}

// offerLocked 按同键限频处理一行：设置关闭的退出立即写；距上一次写出已满间隔时立即写（有积压时就是补写，积压的变化并进合并说明）；
// 否则记为积压，到时由 flush 补写。调用方持有 mu
func (watch *quotaProbeWatch) offerLocked(key gateKey, entry *quotaProbeWatchKey, line quotaProbeLine, now time.Time) {
	switch {
	case line.settingsOff:
		// 与模型过载相同：设置关闭的结论立即写在设置行之前，积压的变化并进这一行的合并说明
		watch.writeLocked(key, entry, line, now, entry.pending != nil)
	case entry.lastAt.IsZero() || !now.Before(entry.lastAt.Add(quotaProbeWatchInterval)):
		watch.writeLocked(key, entry, line, now, entry.pending != nil)
	default:
		if entry.pending == nil {
			watch.pendingKeys.Add(1)
		}
		entry.pending = &line
	}
}

// writeLocked 写出一行（deferred 为限频推迟过的行），清掉积压与合并计数。调用方持有 mu
func (watch *quotaProbeWatch) writeLocked(key gateKey, entry *quotaProbeWatchKey, line quotaProbeLine, now time.Time, deferred bool) {
	message := fmt.Sprintf("额度试探 | 模型=%s | 号池=%s | 状态=%s | 在途=%d | 连续失败=%d | 近 1 分钟拦下=%d%s",
		key.model, overloadPoolLabel(key.partition), line.state, line.inflight, line.streak, entry.blockedWithin(now), line.extra)
	if deferred || entry.merged.total() >= 2 {
		message += quotaProbeMergedText(entry.merged)
	}
	if entry.pending != nil {
		entry.pending = nil
		watch.pendingKeys.Add(-1)
	}
	entry.merged = quotaProbeMerged{}
	entry.lastAt = now
	if watch.logf != nil {
		watch.logf(line.level, message)
		return
	}
	if watch.requests != nil {
		watch.requests.logDurable("service", line.level, message)
	}
}

// quotaProbeMergedText 返回合并说明（“60 秒”按间隔写，与模型过载的合并说明同一写法）
func quotaProbeMergedText(merged quotaProbeMerged) string {
	span := quotaProbeWatchInterval.String() + " "
	if quotaProbeWatchInterval >= time.Second && quotaProbeWatchInterval%time.Second == 0 {
		span = fmt.Sprintf("%d 秒", quotaProbeWatchInterval/time.Second)
	}
	return fmt.Sprintf(" | %s内合并 %d 次变化（进入学习 %d、暂停 %d、解除暂停 %d、退出 %d）",
		span, merged.total(), merged.learning, merged.paused, merged.resumed, merged.exited)
}

// flush 补写到时的积压行（距上一次写出已满间隔），并删掉不再需要的键：没有状态或已退出、没有积压、距上一次写出已满间隔、
// 近 1 分钟没有拦下（keepWarm 每 5 秒的 quotaProbeTick 调用）
func (watch *quotaProbeWatch) flush(now time.Time) {
	if watch == nil {
		return
	}
	watch.mu.Lock()
	defer watch.mu.Unlock()
	for key, entry := range watch.keys {
		due := entry.lastAt.IsZero() || !now.Before(entry.lastAt.Add(quotaProbeWatchInterval))
		if entry.pending != nil && due {
			watch.writeLocked(key, entry, *entry.pending, now, true)
			continue
		}
		if entry.pending == nil && due && (entry.state == "" || entry.state == quotaProbeStateExited) && entry.blockedWithin(now) == 0 {
			delete(watch.keys, key)
		}
	}
	watch.entries.Store(int64(len(watch.keys)))
}

// flushAll 立即写出全部积压的行（停止服务时，见 finishStop；用户 12-10 的决定，与模型过载相同）
func (watch *quotaProbeWatch) flushAll() {
	if watch == nil || watch.pendingKeys.Load() == 0 {
		return
	}
	now := watch.now()
	watch.mu.Lock()
	defer watch.mu.Unlock()
	for key, entry := range watch.keys {
		if entry.pending != nil {
			watch.writeLocked(key, entry, *entry.pending, now, true)
		}
	}
}

// segmentBlocked 返回键本段（进入学习期以来）被挡下冷启动的选号数（状态接口的 blocked）
func (watch *quotaProbeWatch) segmentBlocked(key gateKey) int {
	if watch == nil {
		return 0
	}
	watch.mu.Lock()
	defer watch.mu.Unlock()
	if entry := watch.keys[key]; entry != nil {
		return entry.segment
	}
	return 0
}

// addBlocked 记一次拦下（按发生时刻的 Unix 秒）
func (entry *quotaProbeWatchKey) addBlocked(at time.Time) {
	second := at.Unix()
	bucket := &entry.seconds[((second%60)+60)%60]
	if bucket.unix != second {
		bucket.unix, bucket.count = second, 0
	}
	bucket.count++
}

// blockedWithin 返回近 1 分钟（秒数落在 (now−60, now]）的拦下数
func (entry *quotaProbeWatchKey) blockedWithin(now time.Time) int {
	nowUnix := now.Unix()
	total := 0
	for _, bucket := range entry.seconds {
		if bucket.count > 0 && bucket.unix > nowUnix-60 && bucket.unix <= nowUnix {
			total += int(bucket.count)
		}
	}
	return total
}

// quotaProbeTick 为 keepWarm 每个周期的额度试探维护：上限不为 0 且有记录或闸门在刹车中时按 sweepEvery 顺带清理（与 decide 里的同一道
// CAS 关口，效果与选号触发的清理相同，只是没有冷启动判断时也会发生）；观察方有积压或有键时补写到时的行、删掉不再需要的键。
// 时刻都按守卫的时钟（与 decide 和观察方相同；测试替换为假时钟时一致）
func (service *trackedService) quotaProbeTick() {
	guard := service.quotaProbe
	if guard == nil {
		return
	}
	if guard.limitValue() > 0 && (guard.active.Load() > 0 || guard.gate.engaged.Load()) {
		guard.maybeSweep()
	}
	if watch := service.quotaWatch; watch != nil && (watch.pendingKeys.Load() > 0 || watch.entries.Load() > 0) {
		watch.flush(watch.now())
	}
}
