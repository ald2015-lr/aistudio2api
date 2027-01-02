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

// 通用试探闸门：按键暂停新请求，暂停到期后放最多 maxProbes 个请求试探（额度试探为 1 个），按试探结果解除或翻倍延长。
//
// 模型过载刹车（见 overload_guard.go）用一个实例，额度试探（P2，见 quota_probe.go：冷启动学习期，键为（请求号池，模型））另用一个实例，
// 两个实例的状态与锁互不影响；多服务器（C4）以后只读 Snapshot。键的含义、什么时候 Trip、谁领试探票、什么算失败与成功都由使用方决定，闸门只管状态机：
//   - Trip：进入暂停（已在刹车中时不变），暂停时长为 base·2^级别（级别不超过 maxLevel，maxPause 大于 0 时另不超过它），级别由调用方给出
//     （解除后 levelHold 内再次成立时沿用上一段的级别，见 LastRelease）
//   - 暂停未到期时新请求被拒绝；到期后的请求领试探票（AdmitAny），同时在途最多 maxProbes 张（不大于 1 时为 1，额度试探即如此），
//     票领满或这一轮（上次进入或重新暂停以后）已有试探失败时其余请求被拒绝（建议 probeRetry 后重试）
//   - 每张票在它的第一个证据处出结论，一段暂停的结论：该键任何一次成功（Succeeded，不限试探）或任一张票的提前成功（ProbeAccepted，
//     使用方判定）立即解除、级别保留；失败（ProbeFailed）在其余票都已出结论时级别 +1、重新暂停，其余票仍在途时先记下、不再发新票，
//     等它们：有成功即解除，都结束或到兜底上限仍没有成功时按失败翻倍；一张票的请求结束时没有任何证据（ProbeInconclusive）只交还这一张，
//     最后一张交还时没有失败即解除、不翻倍：没有失败的证据就不该继续拒绝，交回原路径处理（额度不足、全部冷却、号池繁忙、
//     客户端取消、另一个闸门拒绝等都按这样处理，两个闸门不会互相挡死）
//   - 兜底上限：自 max(暂停到期, 这一轮第一张票的认领) 起 hardCap 内没有结论即解除（级别保留，与没有证据相同；这一轮已有失败时按失败翻倍）；
//     到期后 idleRelease 内一直没有请求来认领，
//     同样解除，级别清掉（这段时间没有任何请求，不知道现在的情况，之后再成立从第 0 级起，不沿用）。到时的解除在 Sweep 里做，请求路径上
//     读状态时也会先做（不依赖定时器准时）
//   - 每次进入暂停、重新暂停与解除 epoch+1，试探票带着领票时的 epoch 与票号：ProbeFailed、ProbeInconclusive、ProbeAccepted 只认 epoch 相同、
//     仍在途（票号在 pending 里）的票，上一段的旧票与同一段已出过结论的票一律忽略，不会给新的一段翻倍或把它解除
//   - 解除时记下级别与时刻（到期后空闲解除与 ClearAll 除外），levelHold 内 LastRelease 返回它们（使用方据此沿用级别）；ClearAll 解除全部并清掉级别
//   - ProbeAccepted 与 Escalate 另带使用方的回调，在持有 mu 时调用（记下或核对使用方自己的记录，与闸门的变化不可分）：回调里可以取使用方的锁，
//     但使用方在持有那把锁时不得调用闸门的方法（过载刹车即如此：持有 guard.mu 时不调闸门，唯一的嵌套是闸门的 mu → guard.mu）
//
// 并发：mu 保护全部条目；没有任何键在刹车中、也没有 Escalate 在为正常的键核对时（engaged 为假）AdmitAny、Succeeded、State 与 RetryAt 不加锁直接返回。状态变化以事件交给 notify，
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
	// maxProbes 为一段暂停到期后同时在途的试探票上限；不大于 1 时为 1
	maxProbes int
}

// gateProbeCap 返回同时在途的试探票上限（不小于 1）
func gateProbeCap(params gateParams) int {
	return max(params.maxProbes, 1)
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
// failed 为这一轮（上次重新暂停以后）已失败的试探数（解除与重新暂停时为清掉之前的数）；
// levelKept 为解除时级别保留（levelHold 内再次成立沿用，见 LastRelease），只在解除事件里有意义；escalated 为 Escalate 引起的进入或重新暂停
// （使用方撤回提前成功，过载刹车的这一行不受同键限频）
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
	failed    int
	levelKept bool
	escalated bool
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
	// pending 为在途的试探票号（空为没有试探）；probeAt 为这一轮第一张票的认领时刻（兜底上限从它起算，之后领的票不延长）；failed 为这一轮
	// 已失败、其余票仍在途时暂不翻倍的票数（有失败后不再发新票）
	pending  []uint64
	failed   int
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
	case len(entry.pending) > 0:
		return gateProbing
	case now.Before(entry.until):
		return gatePaused
	default:
		return gateExpired
	}
}

// claimableAt 判断能领试探票：刹车中、暂停已到期、这一轮还没有失败、在途票数未满
func (entry *gateEntry) claimableAt(now time.Time, params gateParams) bool {
	return entry != nil && entry.braking && !now.Before(entry.until) && entry.failed == 0 && len(entry.pending) < gateProbeCap(params)
}

// dropTicket 把票号从在途里去掉
func (entry *gateEntry) dropTicket(id uint64) {
	if index := slices.Index(entry.pending, id); index >= 0 {
		entry.pending = slices.Delete(entry.pending, index, index+1)
	}
}

// probeDeadline 返回试探的兜底解除时刻：max(暂停到期, 第一张票的认领) + hardCap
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
		level: entry.level, rejected: entry.rejected, probes: entry.probes, failed: entry.failed, levelKept: keepLevel}
	entry.braking = false
	entry.pending, entry.failed, entry.probeAt = nil, 0, time.Time{}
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

// settleLocked 做条目到时的解除（试探超过兜底上限、到期后长时间没有请求），追加事件；试探超过兜底上限时这一轮已有失败则按失败翻倍。
// 调用方持有 mu
func (g *probeGate) settleLocked(key gateKey, entry *gateEntry, now time.Time, params gateParams, events []gateEvent) []gateEvent {
	if entry == nil || !entry.braking {
		return events
	}
	if why, keepLevel, ok := entry.overdue(now, params); ok {
		if entry.failed > 0 && params.base > 0 {
			return append(events, g.repauseLocked(key, entry, now, params, entry.level+1, "有试探过载、其余试探到兜底上限仍没有结论"))
		}
		events = append(events, g.releaseLocked(key, entry, now, why, keepLevel))
	}
	return events
}

// repauseLocked 这一轮试探失败：级别改为 level（调用方给出，限定在 0～maxLevel）、从现在起重新暂停 base·2^级别、epoch+1（在途的票全部作废），
// 返回事件（why 为翻倍的缘由，普通的试探失败为空）。调用方持有 mu
func (g *probeGate) repauseLocked(key gateKey, entry *gateEntry, now time.Time, params gateParams, level int, why string) gateEvent {
	failed := entry.failed
	entry.level = min(max(level, 0), gateLevelCap(params))
	entry.until = now.Add(gatePauseFor(params, entry.level))
	entry.pending, entry.failed, entry.probeAt = nil, 0, time.Time{}
	g.epoch++
	entry.epoch = g.epoch
	return gateEvent{kind: gateProbeFailed, key: key, why: why, at: now, since: entry.since, until: entry.until,
		level: entry.level, rejected: entry.rejected, probes: entry.probes, failed: failed}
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
	event := g.tripLocked(key, entry, now, params, level0, "")
	events = append(events, event)
	g.mu.Unlock()
	g.emit(events)
	return event, true
}

// tripLocked 让不在刹车中的条目进入新的一段暂停（级别限定在 0～maxLevel），epoch+1，返回事件（why 为进入的缘由，按判定成立时为空）。
// 调用方持有 mu、已确认 base 大于 0
func (g *probeGate) tripLocked(key gateKey, entry *gateEntry, now time.Time, params gateParams, level int, why string) gateEvent {
	level = min(max(level, 0), gateLevelCap(params))
	entry.braking = true
	entry.since, entry.level = now, level
	entry.until = now.Add(gatePauseFor(params, level))
	entry.pending, entry.failed, entry.probeAt, entry.rejected, entry.probes = nil, 0, time.Time{}, 0, 0
	g.epoch++
	entry.epoch = g.epoch
	g.braking++
	g.engaged.Store(true)
	return gateEvent{kind: gateTripped, key: key, why: why, at: now, since: now, until: entry.until, level: level}
}

// AdmitAny 为请求入口判断（keys 为请求能用到的全部键，不能重复）：任一键正常即放行；全部在刹车中时先解除试探已超过兜底上限的键（之后按正常放行），
// 有能领票的键（暂停已到期、这一轮没有失败、在途票未满，见 claimableAt）时本请求认领其中暂停最早到期的一个（试探票）；否则拒绝，建议重试的
// 时刻为各键的最小值（暂停中为到期时刻，试探中为 now+probeRetry），各键的本段拒绝数加一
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
		if entry := g.entries[key]; entry.claimableAt(now, params) && (claim == nil || entry.until.Before(claim.until)) {
			claim, claimKey = entry, key
		}
	}
	if claim != nil {
		g.tickets++
		if len(claim.pending) == 0 {
			claim.probeAt = now
		}
		claim.pending = append(claim.pending, g.tickets)
		claim.probes++
		ticket := &gateTicket{key: claimKey, epoch: claim.epoch, id: g.tickets}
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

// ticketValidLocked 判断票仍有效：键在刹车中、epoch 与领票时相同、票仍在途（规则见文件开头）。调用方持有 mu
func ticketValidLocked(entry *gateEntry, ticket *gateTicket) bool {
	return entry != nil && entry.braking && entry.epoch == ticket.epoch && slices.Contains(entry.pending, ticket.id)
}

// ProbeFailed 记试探失败：其余票都已出结论时级别 +1（不超过 maxLevel），从现在起重新暂停 base·2^级别，返回新的到期时刻；其余票仍在途时只记下
// （不再发新票，结论见文件开头），返回零值与真；旧票、已解除或已出过结论时返回假。闸门这时已关闭（base 为 0）则改为解除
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
	entry.dropTicket(ticket.id)
	entry.failed++
	if len(entry.pending) > 0 {
		g.mu.Unlock()
		g.emit(events)
		return time.Time{}, true
	}
	event := g.repauseLocked(ticket.key, entry, now, params, entry.level+1, "")
	events = append(events, event)
	g.mu.Unlock()
	g.emit(events)
	return event.until, true
}

// ProbeInconclusive 记试探请求结束而没有任何证据：交还这张票；它是最后一张在途的票时，这一轮没有失败即解除（why 为原因，级别保留、不翻倍），
// 有失败则按失败翻倍（见 ProbeFailed）；旧票或已出过结论时返回假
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
		entry.dropTicket(ticket.id)
		switch {
		case len(entry.pending) > 0:
		case entry.failed > 0 && params.base > 0:
			events = append(events, g.repauseLocked(ticket.key, entry, now, params, entry.level+1, "有试探过载、其余试探结束而没有成功"))
		default:
			events = append(events, g.releaseLocked(ticket.key, entry, now, why, true))
		}
	}
	g.mu.Unlock()
	g.emit(events)
	return valid
}

// ProbeAccepted 记一张票的提前成功（成功的依据由使用方判定，过载刹车见 overloadRun.accepted）：票仍有效时解除（why 为原因，级别保留），
// 不论这一轮其余票是否在途或已失败（任一成功即解除），返回解除时的级别与这一轮试探的兜底时刻（hardCap 不大于 0 时为零值，使用方撤回
// 提前成功时据此限定，见 Escalate）；旧票或已出过结论时 ok 为假（这一段已由别的结论解除或重新暂停，不动新的一段）。record 不为 nil 时在
// 票有效、解除之前在持有 mu 时以同样的级别与兜底时刻调用（使用方记下撤回用的记录，与解除不可分：别处的成功不会插在两者之间，见文件开头）
func (g *probeGate) ProbeAccepted(ticket *gateTicket, why string, record func(level int, deadline time.Time)) (level int, deadline time.Time, ok bool) {
	if ticket == nil {
		return 0, time.Time{}, false
	}
	g.mu.Lock()
	params := g.params()
	now := g.now()
	entry := g.entries[ticket.key]
	events := g.settleLocked(ticket.key, entry, now, params, nil)
	ok = ticketValidLocked(entry, ticket)
	if ok {
		level = entry.level
		if params.hardCap > 0 {
			deadline = entry.probeDeadline(params)
		}
		if record != nil {
			record(level, deadline)
		}
		events = append(events, g.releaseLocked(ticket.key, entry, now, why, true))
	}
	g.mu.Unlock()
	g.emit(events)
	return level, deadline, ok
}

// gateEscalation 为 Escalate 的结果
type gateEscalation uint8

const (
	// gateEscalateOff 为闸门已关闭（base 为 0），没有改变
	gateEscalateOff gateEscalation = iota
	// gateEscalateTripped 为键原本正常，按 level 进入新的一段暂停（事件 gateTripped）
	gateEscalateTripped
	// gateEscalateRaised 为键在刹车中、级别低于 level：这一段升到 level、从现在起重新暂停（事件 gateProbeFailed）
	gateEscalateRaised
	// gateEscalateAlready 为键在刹车中、级别已不低于 level，没有改变
	gateEscalateAlready
	// gateEscalateSuperseded 为使用方的核对（still）返回假：撤回的依据已不成立（过载刹车为期间已有真实的成功），没有改变
	gateEscalateSuperseded
)

// Escalate 让键至少按 level 级暂停（使用方撤回一次提前成功时调用：过载刹车为提前判定成功的试探随后在首个事件之前过载，见
// overloadGuard.retractAccepted）：键正常时按 level 进入新的一段（与 Trip 相同）；键在刹车中、级别低于 level 时这一段升到 level、从现在起
// 重新暂停 base·2^level（在途的票作废）；已不低于 level 或闸门关闭（base 为 0）时不变。why 写进事件（运行日志的原因），事件带 escalated。
// still 不为 nil 时在持有 mu 时、改变之前调用，返回假即不改变（gateEscalateSuperseded）：使用方在这里核对撤回的依据仍成立，与改变不可分
// （使用方的成功先记下自己的记录再调用 Succeeded：核对之前记下的成功让这里不暂停，核对之后记下的成功随后的 Succeeded 把这里的暂停解除；
// 键正常时核对之前先把 engaged 置真，那个 Succeeded 不会不加锁就返回）
func (g *probeGate) Escalate(key gateKey, level int, why string, still func() bool) gateEscalation {
	g.mu.Lock()
	params := g.params()
	if params.base <= 0 {
		g.mu.Unlock()
		return gateEscalateOff
	}
	now := g.now()
	level = min(max(level, 0), gateLevelCap(params))
	entry := g.entries[key]
	if entry == nil {
		entry = &gateEntry{}
		g.entries[key] = entry
	}
	events := g.settleLocked(key, entry, now, params, nil)
	result := gateEscalateAlready
	preset := still != nil && !entry.braking
	if preset {
		// 键正常时先把 engaged 置真再核对：核对之后记下的成功随后调用的 Succeeded 走加锁的路径，等这里进入暂停之后把它解除（不然没有别的键
		// 在刹车中时它不加锁直接返回，这里的暂停留下）；没有进入时下面按 braking 改回
		g.engaged.Store(true)
	}
	switch {
	case still != nil && !still():
		result = gateEscalateSuperseded
	case !entry.braking:
		event := g.tripLocked(key, entry, now, params, level, why)
		event.escalated = true
		events = append(events, event)
		result = gateEscalateTripped
	case entry.level < level:
		event := g.repauseLocked(key, entry, now, params, level, why)
		event.escalated = true
		events = append(events, event)
		result = gateEscalateRaised
	}
	if preset {
		g.engaged.Store(g.braking > 0)
	}
	g.mu.Unlock()
	g.emit(events)
	return result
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
