package app

import (
	"cmp"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 通用试探闸门：按键暂停新请求，暂停到期后只放一个请求试探，按试探结果解除或翻倍延长。
//
// 模型过载刹车（见 overload_guard.go）用一个实例，额度试探（P2，见 quota_probe.go：冷启动学习期，键为（请求号池，模型））另用一个实例，
// 两个实例的状态与锁互不影响；多服务器（C4）以后只读 Snapshot。键的含义、什么时候 Trip、谁领试探票、什么算失败与成功都由使用方决定，闸门只管状态机：
//   - Trip：进入暂停（已在刹车中时不变），暂停时长为 base·2^级别（级别不超过 maxLevel，maxPause 大于 0 时另不超过它），级别由调用方给出
//     （解除后 levelHold 内再次成立时沿用上一段的级别，见 LastRelease）
//   - 暂停未到期时新请求被拒绝；到期后第一个请求领到试探票（AdmitAny），试探进行中其余请求被拒绝（建议 probeRetry 后重试）
//   - 试探在第一个证据处出结论：失败（ProbeFailed）级别 +1、重新暂停；该键任何一次成功（Succeeded，不限试探）立即解除；试探请求结束时
//     没有任何证据（ProbeInconclusive）同样解除、不翻倍：没有失败的证据就不该继续拒绝，交回原路径处理（额度不足、全部冷却、号池繁忙、
//     客户端取消、另一个闸门拒绝等都按这样处理，两个闸门不会互相挡死）
//   - 兜底上限：自 max(暂停到期, 认领) 起 hardCap 内没有结论即解除（级别保留，与没有证据相同）；到期后 idleRelease 内一直没有请求来认领，
//     同样解除，级别清掉（这段时间没有任何请求，不知道现在的情况，之后再成立从第 0 级起，不沿用）。到时的解除在 Sweep 里做，请求路径上
//     读状态时也会先做（不依赖定时器准时）
//   - 每次进入暂停与每次解除 epoch+1，试探票带着领票时的 epoch：ProbeFailed、ProbeInconclusive 只认 epoch 相同、仍在试探中的票，
//     上一段（或同一段已出过结论）的旧票一律忽略，不会给新的一段翻倍或把它解除。同一个 epoch 里最多领一次票（领票后只能经试探失败
//     （重新暂停）或解除离开试探中，两者都换 epoch），epoch 就能唯一确定一张票；票号 id 只用于日志
//   - 解除时记下级别与时刻（到期后空闲解除与 ClearAll 除外），levelHold 内 LastRelease 返回它们（使用方据此沿用级别）；ClearAll 解除全部并清掉级别
//
// 并发：mu 保护全部条目；没有任何键在刹车中时（engaged 为假）AdmitAny、Succeeded、State 与 RetryAt 不加锁直接返回。状态变化以事件交给 notify，
// 在释放 mu 之后、在调用方的协程里调用；notify 里可以再调用闸门的方法。params 每次使用时在持有 mu 时读取（热更新：进行中的暂停不变，下一次
// 按新值）：关闭闸门的一方先把 base 改为 0 再 ClearAll，之后取到锁的 Trip 一定读到 0，不会在 ClearAll 之后又建立一段暂停。params 回调因此
// 不得调用闸门的方法，也不得取会与闸门相互等待的锁

// gateKey 为闸门的键：过载刹车为（租约账号的家分区，模型）；额度试探为（请求号池，模型）
type gateKey struct {
	partition aistudio.PoolScope
	model     string
}

// gateParams 为闸门的参数，base 为 0 时闸门关闭（Trip 不再进入暂停，AdmitAny 一律放行）
type gateParams struct {
	// base 为起始暂停时长，第 n 级为 base·2^n
	base time.Duration
	// maxLevel 为最高级别（最长暂停 base·2^maxLevel）
	maxLevel int
	// maxPause 为暂停时长的上限（base·2^级别超过它时按它）；不大于 0 时不设上限
	maxPause time.Duration
	// hardCap 为试探的兜底上限：自 max(暂停到期, 认领) 起这么久没有结论即解除；不大于 0 时不设上限
	hardCap time.Duration
	// levelHold 为解除后保留级别的时长（LastRelease 在这段时间内返回上一段的级别）
	levelHold time.Duration
	// idleRelease 为暂停到期后一直没有请求认领试探时解除的时长；不大于 0 时不解除
	idleRelease time.Duration
	// probeRetry 为试探进行中被拒绝的请求的建议重试间隔
	probeRetry time.Duration
}

// gateState 为一个键的闸门状态
type gateState uint8

const (
	// gateNormal 为正常（不在刹车中）
	gateNormal gateState = iota
	// gatePaused 为暂停中、未到期
	gatePaused
	// gateExpired 为暂停已到期、还没有请求认领试探
	gateExpired
	// gateProbing 为试探进行中（有票）
	gateProbing
)

// gateTicket 为试探票：领到它的请求负责给出结论（ProbeFailed 或 ProbeInconclusive；成功经 Succeeded）
type gateTicket struct {
	key   gateKey
	epoch uint64
	id    uint64
}

// gateDecision 为入口判断：pass 为放行（ticket 不为 nil 时本请求是试探）；不放行时 key 为最早可以恢复的键、until 为建议重试的时刻，
// level、rejected、state 为该键的级别、本段已拒绝数（含这一次）与状态，写进拒绝错误
type gateDecision struct {
	pass     bool
	ticket   *gateTicket
	key      gateKey
	until    time.Time
	level    int
	rejected int
	state    gateState
}

// gateEventKind 为闸门事件的种类
type gateEventKind uint8

const (
	// gateTripped 为进入暂停（新的一段）
	gateTripped gateEventKind = iota + 1
	// gateProbeClaimed 为请求领到试探票
	gateProbeClaimed
	// gateProbeFailed 为试探失败，级别 +1、重新暂停
	gateProbeFailed
	// gateReleased 为解除（why 为原因）
	gateReleased
)

// gateEvent 为一次状态变化：since 为本段开始，until 为暂停到期，at 为发生时刻；level、rejected、probes 为变化后的级别、本段已拒绝数与试探数；
// levelKept 为解除时级别保留（levelHold 内再次成立沿用，见 LastRelease），只在解除事件里有意义
type gateEvent struct {
	kind      gateEventKind
	key       gateKey
	why       string
	at        time.Time
	since     time.Time
	until     time.Time
	level     int
	rejected  int
	probes    int
	levelKept bool
}

// gateStatus 为一个刹车中的键的快照（可序列化，多服务器以后只读它）
type gateStatus struct {
	key      gateKey
	state    gateState
	since    time.Time
	until    time.Time
	probeAt  time.Time
	level    int
	rejected int
	probes   int
	epoch    uint64
}

// gateEntry 为一个键的记录：刹车中的一段，以及最近一次解除（levelHold 内保留级别）
type gateEntry struct {
	braking bool
	since   time.Time
	until   time.Time
	level   int
	epoch   uint64
	// ticket 为试探中的票号，0 为没有试探；probeAt 为认领时刻
	ticket   uint64
	probeAt  time.Time
	rejected int
	probes   int
	// releasedAt 为最近一次解除的时刻（零值为没有或已清掉），releasedLevel 为那时的级别
	releasedAt    time.Time
	releasedLevel int
}

// probeGate 为通用试探闸门（规则见文件开头）
type probeGate struct {
	name   string
	params func() gateParams
	now    func() time.Time
	notify func([]gateEvent)
	// engaged 为有键在刹车中（暂停、到期或试探中）：为假时 AdmitAny、Succeeded 不加锁
	engaged atomic.Bool

	mu      sync.Mutex
	entries map[gateKey]*gateEntry
	// braking 为刹车中的键数，epoch 与 tickets 为全闸门递增的序号（epoch 全局递增，删掉再建的条目也不会与旧票相同）
	braking int
	epoch   uint64
	tickets uint64
}

// newProbeGate 创建闸门：name 只写日志，params 每次使用时在持有闸门的锁时读取（不得调用闸门的方法，见文件开头），now 为时钟（nil 为 time.Now），
// notify 接收状态变化（可以为 nil）
func newProbeGate(name string, params func() gateParams, now func() time.Time, notify func([]gateEvent)) *probeGate {
	if now == nil {
		now = time.Now
	}
	return &probeGate{name: name, params: params, now: now, notify: notify, entries: make(map[gateKey]*gateEntry)}
}

// gatePauseFor 返回第 level 级的暂停时长 base·2^level（maxPause 大于 0 时不超过它）
func gatePauseFor(params gateParams, level int) time.Duration {
	pause := params.base << max(level, 0)
	if params.maxPause > 0 && pause > params.maxPause {
		return params.maxPause
	}
	return pause
}

// gateLevelCap 返回级别上限（不小于 0）
func gateLevelCap(params gateParams) int {
	return max(params.maxLevel, 0)
}

// stateAt 返回条目在 now 的状态
func (entry *gateEntry) stateAt(now time.Time) gateState {
	switch {
	case entry == nil || !entry.braking:
		return gateNormal
	case entry.ticket != 0:
		return gateProbing
	case now.Before(entry.until):
		return gatePaused
	default:
		return gateExpired
	}
}

// probeDeadline 返回试探的兜底解除时刻：max(暂停到期, 认领) + hardCap
func (entry *gateEntry) probeDeadline(params gateParams) time.Time {
	start := entry.until
	if entry.probeAt.After(start) {
		start = entry.probeAt
	}
	return start.Add(params.hardCap)
}

// overdue 判断到时的解除，返回原因与是否保留级别：试探超过兜底上限（保留，与没有证据相同）；到期后 idleRelease 内没有请求认领（清掉：
// 这段时间没有任何请求，不知道现在的情况，之后再成立从第 0 级起）
func (entry *gateEntry) overdue(now time.Time, params gateParams) (why string, keepLevel bool, ok bool) {
	switch entry.stateAt(now) {
	case gateProbing:
		if params.hardCap > 0 && !now.Before(entry.probeDeadline(params)) {
			return "试探超时放开（认领后 " + params.hardCap.String() + " 没有结论）", true, true
		}
	case gateExpired:
		if params.idleRelease > 0 && !now.Before(entry.until.Add(params.idleRelease)) {
			return "到期后 " + gateSpanText(params.idleRelease) + "没有请求", false, true
		}
	}
	return "", false, false
}

// gateSpanText 把整分钟的时长写成“N 分钟”，其余按 Go 的写法
func gateSpanText(span time.Duration) string {
	if span >= time.Minute && span%time.Minute == 0 {
		return fmt.Sprintf("%d 分钟", span/time.Minute)
	}
	return span.String() + " "
}

// emit 在释放 mu 之后把事件交给 notify
func (g *probeGate) emit(events []gateEvent) {
	if len(events) > 0 && g.notify != nil {
		g.notify(events)
	}
}

// releaseLocked 解除一段刹车：keepLevel 为真时记下级别与时刻（levelHold 内沿用），否则清掉；epoch+1，旧票全部作废。调用方持有 mu
func (g *probeGate) releaseLocked(key gateKey, entry *gateEntry, now time.Time, why string, keepLevel bool) gateEvent {
	event := gateEvent{kind: gateReleased, key: key, why: why, at: now, since: entry.since, until: entry.until,
		level: entry.level, rejected: entry.rejected, probes: entry.probes, levelKept: keepLevel}
	entry.braking = false
	entry.ticket, entry.probeAt = 0, time.Time{}
	g.epoch++
	entry.epoch = g.epoch
	if keepLevel {
		entry.releasedAt, entry.releasedLevel = now, entry.level
	} else {
		entry.releasedAt, entry.releasedLevel = time.Time{}, 0
	}
	g.braking--
	if g.braking <= 0 {
		g.braking = 0
		g.engaged.Store(false)
	}
	return event
}

// settleLocked 做条目到时的解除（试探超过兜底上限、到期后长时间没有请求），追加事件。调用方持有 mu
func (g *probeGate) settleLocked(key gateKey, entry *gateEntry, now time.Time, params gateParams, events []gateEvent) []gateEvent {
	if entry == nil || !entry.braking {
		return events
	}
	if why, keepLevel, ok := entry.overdue(now, params); ok {
		events = append(events, g.releaseLocked(key, entry, now, why, keepLevel))
	}
	return events
}

// Trip 让键进入暂停，级别为 level0（限定在 0～maxLevel），暂停 base·2^级别；键已在刹车中或闸门关闭（base 为 0）时不变、返回假。
// 刹车中的键先做到时的解除（试探已超过兜底上限的按新的一段重新进入）。参数在锁内读：与关闭闸门的 ClearAll 竞态时，要么先建立再被
// ClearAll 解除，要么读到已关闭，不会在 ClearAll 之后留下一段暂停
func (g *probeGate) Trip(key gateKey, level0 int) (gateEvent, bool) {
	g.mu.Lock()
	params := g.params()
	if params.base <= 0 {
		g.mu.Unlock()
		return gateEvent{}, false
	}
	now := g.now()
	entry := g.entries[key]
	if entry == nil {
		entry = &gateEntry{}
		g.entries[key] = entry
	}
	events := g.settleLocked(key, entry, now, params, nil)
	if entry.braking {
		g.mu.Unlock()
		g.emit(events)
		return gateEvent{}, false
	}
	level := min(max(level0, 0), gateLevelCap(params))
	entry.braking = true
	entry.since, entry.level = now, level
	entry.until = now.Add(gatePauseFor(params, level))
	entry.ticket, entry.probeAt, entry.rejected, entry.probes = 0, time.Time{}, 0, 0
	g.epoch++
	entry.epoch = g.epoch
	g.braking++
	g.engaged.Store(true)
	event := gateEvent{kind: gateTripped, key: key, at: now, since: now, until: entry.until, level: level}
	events = append(events, event)
	g.mu.Unlock()
	g.emit(events)
	return event, true
}

// AdmitAny 为请求入口判断（keys 为请求能用到的全部键，不能重复）：任一键正常即放行；全部在刹车中时先解除试探已超过兜底上限的键（之后按正常放行），
// 有到期未认领的键时本请求认领其中暂停最早到期的一个（试探票）；否则拒绝，建议重试的时刻为各键的最小值（暂停中为到期时刻，试探中为
// now+probeRetry），各键的本段拒绝数加一
func (g *probeGate) AdmitAny(keys []gateKey) gateDecision {
	if !g.engaged.Load() || len(keys) == 0 {
		return gateDecision{pass: true}
	}
	g.mu.Lock()
	params := g.params()
	if params.base <= 0 {
		g.mu.Unlock()
		return gateDecision{pass: true}
	}
	now := g.now()
	var events []gateEvent
	for _, key := range keys {
		entry := g.entries[key]
		events = g.settleLocked(key, entry, now, params, events)
		if entry == nil || !entry.braking {
			g.mu.Unlock()
			g.emit(events)
			return gateDecision{pass: true}
		}
	}
	var claim *gateEntry
	var claimKey gateKey
	for _, key := range keys {
		if entry := g.entries[key]; entry.stateAt(now) == gateExpired && (claim == nil || entry.until.Before(claim.until)) {
			claim, claimKey = entry, key
		}
	}
	if claim != nil {
		g.tickets++
		claim.ticket, claim.probeAt = g.tickets, now
		claim.probes++
		ticket := &gateTicket{key: claimKey, epoch: claim.epoch, id: claim.ticket}
		events = append(events, gateEvent{kind: gateProbeClaimed, key: claimKey, at: now, since: claim.since, until: claim.until,
			level: claim.level, rejected: claim.rejected, probes: claim.probes})
		decision := gateDecision{pass: true, ticket: ticket, key: claimKey, until: claim.until, level: claim.level,
			rejected: claim.rejected, state: gateProbing}
		g.mu.Unlock()
		g.emit(events)
		return decision
	}
	var decision gateDecision
	for index, key := range keys {
		entry := g.entries[key]
		entry.rejected++
		at := g.retryAtLocked(entry, now, params)
		if index == 0 || at.Before(decision.until) {
			decision = gateDecision{key: key, until: at, level: entry.level, rejected: entry.rejected, state: entry.stateAt(now)}
		}
	}
	g.mu.Unlock()
	g.emit(events)
	return decision
}

// retryAtLocked 返回条目的建议重试时刻：暂停中为到期时刻，试探中为 now+probeRetry，到期未认领与正常为 now。调用方持有 mu
func (g *probeGate) retryAtLocked(entry *gateEntry, now time.Time, params gateParams) time.Time {
	switch entry.stateAt(now) {
	case gatePaused:
		return entry.until
	case gateProbing:
		return now.Add(params.probeRetry)
	default:
		return now
	}
}

// ticketValidLocked 判断票仍有效：键在试探中、epoch 与领票时相同（规则见文件开头）。调用方持有 mu
func ticketValidLocked(entry *gateEntry, ticket *gateTicket) bool {
	return entry != nil && entry.braking && entry.ticket != 0 && entry.epoch == ticket.epoch
}

// ProbeFailed 记试探失败：级别 +1（不超过 maxLevel），从现在起重新暂停 base·2^级别，返回新的到期时刻；旧票、已解除或已出过结论时返回假。
// 闸门这时已关闭（base 为 0）则改为解除
func (g *probeGate) ProbeFailed(ticket *gateTicket) (time.Time, bool) {
	if ticket == nil {
		return time.Time{}, false
	}
	g.mu.Lock()
	params := g.params()
	now := g.now()
	entry := g.entries[ticket.key]
	events := g.settleLocked(ticket.key, entry, now, params, nil)
	if !ticketValidLocked(entry, ticket) {
		g.mu.Unlock()
		g.emit(events)
		return time.Time{}, false
	}
	if params.base <= 0 {
		events = append(events, g.releaseLocked(ticket.key, entry, now, "设置关闭", false))
		g.mu.Unlock()
		g.emit(events)
		return time.Time{}, false
	}
	entry.level = min(entry.level+1, gateLevelCap(params))
	entry.until = now.Add(gatePauseFor(params, entry.level))
	entry.ticket, entry.probeAt = 0, time.Time{}
	g.epoch++
	entry.epoch = g.epoch
	until := entry.until
	events = append(events, gateEvent{kind: gateProbeFailed, key: ticket.key, at: now, since: entry.since, until: until,
		level: entry.level, rejected: entry.rejected, probes: entry.probes})
	g.mu.Unlock()
	g.emit(events)
	return until, true
}

// ProbeInconclusive 记试探请求结束而没有任何证据：解除（why 为原因），级别保留、不翻倍；旧票或已出过结论时返回假
func (g *probeGate) ProbeInconclusive(ticket *gateTicket, why string) bool {
	if ticket == nil {
		return false
	}
	g.mu.Lock()
	params := g.params()
	now := g.now()
	entry := g.entries[ticket.key]
	events := g.settleLocked(ticket.key, entry, now, params, nil)
	valid := ticketValidLocked(entry, ticket)
	if valid {
		events = append(events, g.releaseLocked(ticket.key, entry, now, why, true))
	}
	g.mu.Unlock()
	g.emit(events)
	return valid
}

// Succeeded 记该键的一次成功（试探、进行中的请求或排查请求）：刹车中立即解除（why 为原因，级别保留），返回是否解除了
func (g *probeGate) Succeeded(key gateKey, why string) bool {
	if !g.engaged.Load() {
		return false
	}
	g.mu.Lock()
	entry := g.entries[key]
	if entry == nil || !entry.braking {
		g.mu.Unlock()
		return false
	}
	event := g.releaseLocked(key, entry, g.now(), why, true)
	g.mu.Unlock()
	g.emit([]gateEvent{event})
	return true
}

// State 返回键现在的状态（先做到时的解除）
func (g *probeGate) State(key gateKey) gateState {
	if !g.engaged.Load() {
		return gateNormal
	}
	g.mu.Lock()
	params := g.params()
	now := g.now()
	entry := g.entries[key]
	events := g.settleLocked(key, entry, now, params, nil)
	state := entry.stateAt(now)
	g.mu.Unlock()
	g.emit(events)
	return state
}

// RetryAt 返回键的建议重试时刻：暂停中为到期时刻，试探中为 now+probeRetry，到期未认领为 now；不在刹车中为零值
func (g *probeGate) RetryAt(key gateKey) time.Time {
	if !g.engaged.Load() {
		return time.Time{}
	}
	g.mu.Lock()
	params := g.params()
	now := g.now()
	entry := g.entries[key]
	events := g.settleLocked(key, entry, now, params, nil)
	var at time.Time
	if entry != nil && entry.braking {
		at = g.retryAtLocked(entry, now, params)
	}
	g.mu.Unlock()
	g.emit(events)
	return at
}

// LastRelease 返回键最近一次解除时的级别与时刻：只在解除后 levelHold 内返回 ok（之后级别清零）；到期后空闲解除与 ClearAll 之后没有
func (g *probeGate) LastRelease(key gateKey) (level int, at time.Time, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	params := g.params()
	entry := g.entries[key]
	if entry == nil || entry.releasedAt.IsZero() || params.levelHold <= 0 || !g.now().Before(entry.releasedAt.Add(params.levelHold)) {
		return 0, time.Time{}, false
	}
	return entry.releasedLevel, entry.releasedAt, true
}

// ClearAll 解除全部刹车（why 为原因）并清掉全部级别，返回解除的键数：设置关闭时调用
func (g *probeGate) ClearAll(why string) int {
	g.mu.Lock()
	now := g.now()
	var events []gateEvent
	for key, entry := range g.entries {
		if entry.braking {
			events = append(events, g.releaseLocked(key, entry, now, why, false))
		}
	}
	clear(g.entries)
	g.braking = 0
	g.engaged.Store(false)
	g.mu.Unlock()
	g.emit(events)
	return len(events)
}

// Sweep 做到时的解除（试探超过兜底上限、到期后 idleRelease 内没有请求）并删掉已过 levelHold 的解除记录，返回下一次需要处理的时刻
// （没有时为零值）：试探中为兜底上限，暂停中与到期未认领为空闲解除的时刻
func (g *probeGate) Sweep() time.Time {
	g.mu.Lock()
	params := g.params()
	now := g.now()
	var events []gateEvent
	var next time.Time
	soonest := func(at time.Time) {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	for key, entry := range g.entries {
		events = g.settleLocked(key, entry, now, params, events)
		switch entry.stateAt(now) {
		case gateNormal:
			if entry.releasedAt.IsZero() || params.levelHold <= 0 || !now.Before(entry.releasedAt.Add(params.levelHold)) {
				delete(g.entries, key)
			}
		case gateProbing:
			if params.hardCap > 0 {
				soonest(entry.probeDeadline(params))
			}
		default:
			if params.idleRelease > 0 {
				soonest(entry.until.Add(params.idleRelease))
			}
		}
	}
	g.mu.Unlock()
	g.emit(events)
	return next
}

// Snapshot 返回刹车中的键（按开始时刻、分区与模型排序）；只读，不做到时的解除，已到兜底上限或空闲解除时刻的键不列出
// （定时器马上会解除它们）
func (g *probeGate) Snapshot() []gateStatus {
	g.mu.Lock()
	params := g.params()
	now := g.now()
	statuses := make([]gateStatus, 0, g.braking)
	for key, entry := range g.entries {
		if !entry.braking {
			continue
		}
		if _, _, overdue := entry.overdue(now, params); overdue {
			continue
		}
		statuses = append(statuses, gateStatus{key: key, state: entry.stateAt(now), since: entry.since, until: entry.until,
			probeAt: entry.probeAt, level: entry.level, rejected: entry.rejected, probes: entry.probes, epoch: entry.epoch})
	}
	g.mu.Unlock()
	slices.SortFunc(statuses, func(a, b gateStatus) int {
		return cmp.Or(a.since.Compare(b.since), cmp.Compare(a.key.partition, b.key.partition), cmp.Compare(a.key.model, b.key.model))
	})
	return statuses
}
