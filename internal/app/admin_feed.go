package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 管理页的集中推送：全进程（一个 requestRegistry）只建一份状态、账户列表与冷却列表，有变化才推送，每个版本只编码一次、所有管理页
// 连接共用同一份字节。原先每个连接在请求事件后约 50ms 各建一遍全部账户列表与冷却列表、各编码一遍：4700 个账户、每秒 3 个请求时
// 开着一个管理页就要约 0.36～0.38 核、每秒约 49～51 MB；每秒 30 个请求时一个页面约 1.3 核，三个页面 2.4～3.0 核（合成号池实测）。
//
// 锁：触发只置标记（note）、非阻塞唤醒推送协程，不在调用方的协程里构建——publishRuntimeSnapshot、publishModelAccessNow 会在
// runtimeManager 持有 manager.mu 写锁（startService 调 StartService / StopService）时被调用，请求事件在 registry.mu 内发布。
// 构建只在推送协程、新连接建立时（openAdminEvents）与 GET 读取列表时（versioned）进行，后两处在 HTTP 处理协程里，都不持有
// 别的锁，buildMu 总是最外层（buildMu → feed.mu（只取来源）、账户池、IP 池、停用原因等的锁 → registry.mu → 订阅者的锁；
// 持有 feed.mu 时不取 buildMu；changedMu 只保护新版本通知，持有时不取别的锁）；
// 管理器作为来源时按 installGeneration 记下的实例构建，不取 manager.mu（见 runtimeManager.feedBuilder）。
//
// 增量：带 ?delta=1 的连接（新页面）收到第一份整份列表之后，改收只含变化部分的 accounts_delta、cooldowns_delta（见 adminFeedUnits、
// adminFeedVersion.deltaEvent）。每个版本记下相对上一个版本变了哪些账户，连接按它上次发出的版本把其间的变化合并成一份增量；
// GET /api/accounts、/api/cooldowns 返回同一份数据与版本号（见 versioned，读取触发的构建不计入节拍），页面断档时读一次补全。
// 不带参数的连接（旧页面）照常收整份列表

// adminFeedKind 为集中推送的一类快照
type adminFeedKind int

const (
	adminFeedStatus adminFeedKind = iota
	adminFeedAccounts
	adminFeedCooldowns
	adminFeedKindCount
)

// adminFeedMask 为若干类快照（按 adminFeedKind 的位）
type adminFeedMask uint8

const (
	feedStatus    adminFeedMask = 1 << adminFeedStatus
	feedAccounts  adminFeedMask = 1 << adminFeedAccounts
	feedCooldowns adminFeedMask = 1 << adminFeedCooldowns
	// feedLists 为账户列表与冷却列表：同一节拍构建，共用一次账户池状态
	feedLists = feedAccounts | feedCooldowns
)

// adminFeedEventTypes 为各类快照的事件类型
var adminFeedEventTypes = [adminFeedKindCount]string{"status", "accounts", "cooldowns"}

// adminFeedKindOf 返回事件类型对应的快照类
func adminFeedKindOf(eventType string) (adminFeedKind, bool) {
	for kind, name := range adminFeedEventTypes {
		if name == eventType {
			return adminFeedKind(kind), true
		}
	}
	return 0, false
}

// adminFeedLane 为同一节拍构建的一组快照：状态单独一组；账户列表与冷却列表一组
type adminFeedLane int

const (
	adminFeedStatusLane adminFeedLane = iota
	adminFeedListLane
	adminFeedLaneCount
)

// adminFeedLaneKinds 为各组包含的快照
var adminFeedLaneKinds = [adminFeedLaneCount]adminFeedMask{feedStatus, feedLists}

// adminFeedStatusCacheWait 为账户池 Status() 的缓存期限（账户多于 200 个时 1 秒，见 aistudio 的 statusCacheTTL）加余量：账户列表两次构建的
// 最短间隔与补充构建都按它算，上一次构建建好的状态缓存到下一次构建时一定已经过期
const adminFeedStatusCacheWait = time.Second + 50*time.Millisecond

// adminFeedTiming 为集中推送的节拍（默认值见 defaultAdminFeedTiming，包内测试在第一个连接建立之前改小）
type adminFeedTiming struct {
	// debounce 为第一个变化标记到构建的等待：同一个请求接连的几次状态变化（开始运行、选定通道）合并为一次，与原先每个连接的 50ms 相同
	debounce time.Duration
	// listInterval、statusInterval 为账户与冷却列表、状态两次构建的最短间隔（列表最多每秒构建一次，与账户池的状态缓存对齐）；
	// 构建变慢时按 10 倍构建耗时加长，最长 maxInterval
	listInterval   time.Duration
	statusInterval time.Duration
	maxInterval    time.Duration
	// recheck 为账户列表的补充构建等在上一次构建开始之后多久：账户多于 200 个时账户池的 Status() 缓存 1 秒（见 aistudio 的
	// statusCacheTTL），取得、释放租约（忙碌与就绪的切换）不刷新这份缓存，用到缓存的构建可能还是切换之前的状态；过了缓存期限
	// 再构建一次，请求结束后账户由忙碌变就绪最晚约 2 秒体现在页面上
	recheck time.Duration
	// idle 为有连接时的兜底构建周期：冷却到期这类按时间发生的变化没有事件
	idle time.Duration
	// attachFresh：新连接建立时，最近一次构建早于它（或有还没构建的变化）就先同步构建一次，新页面的第一份是新鲜的
	attachFresh time.Duration
	// report 为统计日志“管理页推送”的周期
	report time.Duration
}

// defaultAdminFeedTiming 返回集中推送的默认节拍
func defaultAdminFeedTiming() adminFeedTiming {
	return adminFeedTiming{
		debounce: adminRequestRefreshLatency, listInterval: adminFeedStatusCacheWait, statusInterval: 100 * time.Millisecond,
		maxInterval: 5 * time.Second, recheck: adminFeedStatusCacheWait, idle: 30 * time.Second,
		attachFresh: time.Second, report: 10 * time.Minute,
	}
}

// adminFeedBuilder 为集中推送构建快照的来源（adminEventSource 的子集）
type adminFeedBuilder interface {
	Status(context.Context) (api.AdminStatus, error)
	Accounts(context.Context) ([]api.AdminAccount, error)
	Cooldowns(context.Context) ([]api.AdminCooldown, error)
}

// adminFeedTarget 由管理器实现：返回当前生成服务实例的管理端作为构建来源，不取 manager.mu；返回 nil 时按来源本身构建
type adminFeedTarget interface {
	feedBuilder() adminFeedBuilder
}

// adminFeedLister 为能用同一次账户池状态构建两份列表的来源（runtimeAdmin.feedLists）
type adminFeedLister interface {
	feedLists(accounts bool, cooldowns bool) ([]api.AdminAccount, []api.AdminCooldown)
}

// adminFeedVersion 为一类快照的一个版本，发布后只读（deltas 除外，在 deltaMu 内）
type adminFeedVersion struct {
	kind adminFeedKind
	seq  uint64
	// data 为事件的 data，形状与原先相同：状态为 AdminStatus，账户为 {"accounts":[...]}，冷却为 [...]
	data any
	// key、at 只用于状态：去掉生成时刻后的编码（连接按它去重）与生成时刻（连接不发比已发出的更旧的状态）
	key []byte
	at  time.Time
	// encoded 为整条事件的 JSON：第一次有连接要发时编码，之后所有连接共用
	once    sync.Once
	encoded []byte

	// 以下只用于账户列表与冷却列表：accounts、cooldowns 为这个版本的列表（与 data 里的是同一份，GET 返回它）；units 为列表按键分成的
	// 单元，history 为截至这个版本最近的变化（最多 adminFeedHistory 个，旧的在前，最后一个是这个版本自己的），增量按它们生成
	accounts  []api.AdminAccount
	cooldowns []api.AdminCooldown
	units     adminFeedUnits
	history   []adminFeedChange
	// deltas 按起点版本缓存编码好的增量事件（nil 表示这个起点只能发整份列表）：跟得上的连接起点都是上一个版本，共用一份
	deltaMu sync.Mutex
	deltas  map[uint64]*api.AdminEvent
}

// adminFeedHistory 为每类列表记下的最近变化数：连接落后更多个版本（慢链路上积压）时改发整份列表
const adminFeedHistory = 64

// adminFeedChange 为列表的一个版本相对上一个版本的变化
type adminFeedChange struct {
	seq uint64
	// touched 为变了的单元的键（账户 ID）：新增、删除、内容变了，或与其他单元的相对顺序变了的
	touched []string
	// reset 为不能按单元表示的变化（第一个版本、列表是否为 nil 变了、键重复不能按键比较）：跨过它的增量改发整份列表
	reset bool
}

// adminFeedUnits 为一份列表按键分成的单元，增量按单元表示：账户列表每个账户一个单元（键为账户 ID）；冷却列表同一账户相连的几条为
// 一个单元（键为账户 ID；adminCooldownsFrom 按账户整理，同一账户的冷却总是相连）。keyed 为假时（键重复，或同一账户的冷却不相连）
// 不能按键比较，有变化时增量连接改收整份列表。发布后只读
type adminFeedUnits struct {
	keys []string
	// starts 为各单元在列表里的起点，末尾多一个列表长度
	starts []int
	keyed  bool
	// index 为键 → 单元序号（keyed 时才有），下一次构建比较时用
	index map[string]int
}

// adminAccountUnits 把账户列表分成单元（每个账户一个）；keyed、index 由比较时定下（见 diffAdminFeedUnits）
func adminAccountUnits(accounts []api.AdminAccount) adminFeedUnits {
	units := adminFeedUnits{keys: make([]string, len(accounts)), starts: make([]int, len(accounts)+1)}
	for position := range accounts {
		units.keys[position] = accounts[position].ID
		units.starts[position] = position
	}
	units.starts[len(accounts)] = len(accounts)
	return units
}

// adminCooldownUnits 把冷却列表按账户分成单元（同一账户相连的几条为一个）；同一账户出现在不相连的两处时键重复，keyed 为假
func adminCooldownUnits(cooldowns []api.AdminCooldown) adminFeedUnits {
	var units adminFeedUnits
	for position := range cooldowns {
		if position == 0 || cooldowns[position].AccountID != cooldowns[position-1].AccountID {
			units.keys = append(units.keys, cooldowns[position].AccountID)
			units.starts = append(units.starts, position)
		}
	}
	units.starts = append(units.starts, len(cooldowns))
	return units
}

// indexKeys 按键建索引：键互不相同时 keyed 为真，否则不建
func (units *adminFeedUnits) indexKeys() {
	units.index = make(map[string]int, len(units.keys))
	for position, key := range units.keys {
		if _, duplicate := units.index[key]; duplicate {
			units.keyed, units.index = false, nil
			return
		}
		units.index[key] = position
	}
	units.keyed = true
}

// total 返回列表的条数
func (units *adminFeedUnits) total() int {
	return units.starts[len(units.keys)]
}

// diffAdminFeedUnits 比较同一类列表上一个版本（old）与这次构建（next）的单元，返回变了的单元的键：新增、删除、内容变了（same 为假），
// 或与其他单元的相对顺序变了的（按新列表的顺序，顺序与上一个版本一致的单元留下，其余算变了）。没有变的单元在两个版本里内容相同、
// 相对顺序相同，增量只需带变了的单元。next 的 keyed、index 在这里定下；任一方不能按键比较时 ok 为假
func diffAdminFeedUnits(old *adminFeedUnits, next *adminFeedUnits, same func(oldUnit int, nextUnit int) bool) (touched []string, ok bool) {
	if slices.Equal(old.keys, next.keys) {
		// 键与顺序都没变（账户列表的常态）：逐个比较内容，不建索引
		next.keyed, next.index = old.keyed, old.index
		if !next.keyed {
			return nil, false
		}
		for position, key := range next.keys {
			if !same(position, position) {
				touched = append(touched, key)
			}
		}
		return touched, true
	}
	next.indexKeys()
	if !old.keyed || !next.keyed {
		return nil, false
	}
	last := -1
	for position, key := range next.keys {
		previous, found := old.index[key]
		if !found || previous < last || !same(previous, position) {
			touched = append(touched, key)
			continue
		}
		last = previous
	}
	for _, key := range old.keys {
		if _, found := next.index[key]; !found {
			touched = append(touched, key)
		}
	}
	return touched, true
}

// notice 返回通知各连接有新版本的事件（data 为这个版本的内容，原样订阅的测试照常能读）：管理页连接收到后改发当前版本
func (version *adminFeedVersion) notice() api.AdminEvent {
	return api.AdminEvent{Type: adminFeedEventTypes[version.kind], Seq: version.seq, Data: version.data}
}

// event 返回带预先编码好的字节的事件（每个版本只编码一次）；编码失败时不带字节，由写出处照常编码
func (version *adminFeedVersion) event(stats *adminFeedStats) api.AdminEvent {
	version.once.Do(func() {
		if encoded, err := json.Marshal(version.notice()); err == nil {
			version.encoded = encoded
		}
		stats.encodes.Add(1)
	})
	event := version.notice()
	event.Encoded = version.encoded
	return event
}

// adminFeedStats 为集中推送的累计计数：统计日志按两次输出之间的差值，包内测试直接读。encodes、sent、sentBytes 为整份的版本，
// deltaEncodes、deltaSent、deltaBytes 为增量事件
type adminFeedStats struct {
	builds       [adminFeedLaneCount]atomic.Int64
	buildNanos   [adminFeedLaneCount]atomic.Int64
	changes      [adminFeedKindCount]atomic.Int64
	encodes      atomic.Int64
	sent         atomic.Int64
	sentBytes    atomic.Int64
	deltaEncodes atomic.Int64
	deltaSent    atomic.Int64
	deltaBytes   atomic.Int64
}

// adminFeedCounts 为统计日志上次输出时的累计计数
type adminFeedCounts struct {
	builds       [adminFeedLaneCount]int64
	buildNanos   [adminFeedLaneCount]int64
	changes      [adminFeedKindCount]int64
	encodes      int64
	sent         int64
	sentBytes    int64
	deltaEncodes int64
	deltaSent    int64
	deltaBytes   int64
}

// snapshot 读取当前的累计计数
func (stats *adminFeedStats) snapshot() adminFeedCounts {
	var counts adminFeedCounts
	for lane := range adminFeedLaneCount {
		counts.builds[lane] = stats.builds[lane].Load()
		counts.buildNanos[lane] = stats.buildNanos[lane].Load()
	}
	for kind := range adminFeedKindCount {
		counts.changes[kind] = stats.changes[kind].Load()
	}
	counts.encodes, counts.sent, counts.sentBytes = stats.encodes.Load(), stats.sent.Load(), stats.sentBytes.Load()
	counts.deltaEncodes, counts.deltaSent, counts.deltaBytes = stats.deltaEncodes.Load(), stats.deltaSent.Load(), stats.deltaBytes.Load()
	return counts
}

// adminFeed 为一个 requestRegistry 的集中推送（见 requestRegistry.adminFeed）
type adminFeed struct {
	registry *requestRegistry
	timing   adminFeedTiming

	// mu 保护 source、running 与统计日志的状态；不在持有它时构建
	mu      sync.Mutex
	source  adminEventSource
	running bool
	// conns 为已连接的管理页数：没有连接时只记标记，不构建；peakConns 为统计周期内同时连接的最多页面数。deltaConns、peakDeltaConns
	// 为其中收增量事件的（带 ?delta=1 的新页面）
	conns          atomic.Int32
	peakConns      atomic.Int32
	deltaConns     atomic.Int32
	peakDeltaConns atomic.Int32
	// wake 唤醒推送协程（容量 1，非阻塞发送）
	wake chan struct{}

	// dirty 为各类有变化、还没构建的标记：第一次标记的时刻（见 stamp，按单调时钟），0 为没有
	dirty [adminFeedKindCount]atomic.Int64
	// epoch 为标记时刻的起点（创建时刻，带单调时钟读数：墙上时钟被调整时不影响等待）
	epoch time.Time
	// forceStatus 为步骤变化等即时推送了状态、新连接建立（初始状态不经集中推送，见 attach）之后，下一次构建的状态即使与上一个版本
	// 相同也发布（连接发出的上一份可能是即时推送的那份或初始的那份）
	forceStatus atomic.Bool

	// current 为各类的当前版本，连接按它发送
	current [adminFeedKindCount]atomic.Pointer[adminFeedVersion]
	// changed 为各类有新版本时关闭的通知（见 changedSignal：有连接要等时才建，发布新版本时关闭并清空），changedMu 只保护它、不嵌套
	// 别的锁：连接把快照交给写出协程之前一直等着它，有新版本就改取最新版本（见 adminFeedSend）
	changedMu sync.Mutex
	changed   [adminFeedKindCount]chan struct{}

	// 以下只在持有 buildMu 时读写；units 为账户列表、冷却列表当前版本的单元（下一次构建按它比较）
	buildMu   sync.Mutex
	seq       [adminFeedKindCount]uint64
	accounts  []api.AdminAccount
	cooldowns []api.AdminCooldown
	units     [adminFeedKindCount]adminFeedUnits
	statusKey []byte
	// lastBuild、buildCost 为各组上一次按节拍构建（推送协程、新连接建立时）的开始时刻与耗时，节拍按它们算；GET 读取触发的构建不计
	// （见 buildPacedLocked）。maxBuild 为统计周期内最长的一次构建（含读取触发的）
	lastBuild [adminFeedLaneCount]time.Time
	buildCost [adminFeedLaneCount]time.Duration
	maxBuild  [adminFeedLaneCount]time.Duration
	// recheckAt 为账户列表的补充构建时刻（见 adminFeedTiming.recheck），零值为没有
	recheckAt time.Time
	errorAt   time.Time

	stats adminFeedStats
	// reportedAt、reported 为统计日志上次输出的时刻与累计计数（只由推送协程读写，在 mu 内）
	reportedAt time.Time
	reported   adminFeedCounts
}

// newAdminFeed 创建集中推送；版本号的起点为当前的 Unix 微秒数，进程重启后的版本号一定比重启前的大
func newAdminFeed(registry *requestRegistry) *adminFeed {
	feed := &adminFeed{registry: registry, timing: defaultAdminFeedTiming(), wake: make(chan struct{}, 1), epoch: time.Now()}
	base := uint64(time.Now().UnixMicro())
	for kind := range adminFeedKindCount {
		feed.seq[kind] = base
	}
	return feed
}

// adminFeed 返回 registry 的集中推送（第一次调用时创建）
func (registry *requestRegistry) adminFeed() *adminFeed {
	if feed := registry.feed.Load(); feed != nil {
		return feed
	}
	registry.feed.CompareAndSwap(nil, newAdminFeed(registry))
	return registry.feed.Load()
}

// adminAccountsVersioned 为 GET /api/accounts 返回账户列表与版本号（见 api.AdminListVersions）：有管理页连接时取集中推送为这次读取
// 构建的当前版本（与事件流同一份数据、同一个 seq；调用方不得修改返回的列表），否则按 fallback 现建、版本号为 0。只在不持有任何锁的
// 协程里调用（见 adminFeed.versioned）
func adminAccountsVersioned(
	ctx context.Context,
	requests *requestRegistry,
	fallback func(context.Context) ([]api.AdminAccount, error),
) ([]api.AdminAccount, uint64, error) {
	if feed := requests.feed.Load(); feed != nil {
		version, err := feed.versioned(adminFeedAccounts)
		if err != nil {
			return nil, 0, err
		}
		if version != nil {
			return version.accounts, version.seq, nil
		}
	}
	accounts, err := fallback(ctx)
	return accounts, 0, err
}

// adminCooldownsVersioned 为 GET /api/cooldowns 返回冷却列表与版本号，同 adminAccountsVersioned
func adminCooldownsVersioned(
	ctx context.Context,
	requests *requestRegistry,
	fallback func(context.Context) ([]api.AdminCooldown, error),
) ([]api.AdminCooldown, uint64, error) {
	if feed := requests.feed.Load(); feed != nil {
		version, err := feed.versioned(adminFeedCooldowns)
		if err != nil {
			return nil, 0, err
		}
		if version != nil {
			return version.cooldowns, version.seq, nil
		}
	}
	cooldowns, err := fallback(ctx)
	return cooldowns, 0, err
}

// noteAdminFeed 标记集中推送的 kinds 有变化：只置标记、非阻塞唤醒，不构建，可以在持有任何锁时调用；从没有管理页连接过时什么也不做
// （第一个连接建立时先构建）
func (registry *requestRegistry) noteAdminFeed(kinds adminFeedMask) {
	if registry == nil {
		return
	}
	if feed := registry.feed.Load(); feed != nil {
		feed.note(kinds)
	}
}

// noteAdminFeedLocked 由 publishLocked 调用（持有 registry.mu）：请求事件都标记状态（活动请求数），状态不是 queued 的再标记账户列表，
// 已结束（不是 queued、running）的再标记冷却列表，与原先每个连接按请求事件刷新的规则相同，以后新增的发请求事件的函数
// （markModelFallback 等）自动覆盖；步骤变化等即时推送的状态（Seq 为 0）让下一次构建的状态照常发布（见 forceStatus）
func (registry *requestRegistry) noteAdminFeedLocked(event api.AdminEvent) {
	feed := registry.feed.Load()
	if feed == nil {
		return
	}
	switch event.Type {
	case "request":
		kinds := feedStatus
		if request, ok := event.Data.(api.AdminRequest); ok && request.State != "queued" {
			kinds |= feedAccounts
			if request.State != "running" {
				kinds |= feedCooldowns
			}
		}
		feed.note(kinds)
	case "status":
		if event.Seq == 0 {
			feed.forceStatus.Store(true)
			feed.note(feedStatus)
		}
	}
}

// stamp 把时刻写成变化标记的值（epoch 之后的纳秒数加一，0 留给“没有标记”）；markedAt 为它的反变换
func (feed *adminFeed) stamp(at time.Time) int64 {
	return max(int64(at.Sub(feed.epoch))+1, 1)
}

// markedAt 返回变化标记的时刻（带单调时钟读数）
func (feed *adminFeed) markedAt(value int64) time.Time {
	return feed.epoch.Add(time.Duration(value - 1))
}

// note 标记 kinds 有变化：只置标记，有连接时非阻塞唤醒推送协程；不构建、不取锁
func (feed *adminFeed) note(kinds adminFeedMask) {
	var now int64
	marked := false
	for kind := range adminFeedKindCount {
		if kinds&(1<<kind) == 0 || feed.dirty[kind].Load() != 0 {
			continue
		}
		if now == 0 {
			now = feed.stamp(time.Now())
		}
		if feed.dirty[kind].CompareAndSwap(0, now) {
			marked = true
		}
	}
	if marked && feed.conns.Load() > 0 {
		feed.signal()
	}
}

// signal 非阻塞唤醒推送协程
func (feed *adminFeed) signal() {
	select {
	case feed.wake <- struct{}{}:
	default:
	}
}

// attach 登记一个管理页连接（delta 为收增量事件的新页面）：第一个连接启动推送协程；最近一次构建不够新（从没构建过、有还没构建的
// 变化、早于 attachFresh）时先同步构建账户列表与冷却列表。返回连接与两者的当前版本（初始事件用，增量连接的第一份同样是整份列表）；
// 构建出错且还没有任何版本时撤销登记并返回错误。
// 初始事件里的状态由 openAdminEvents 直接取，不经集中推送：它可能与集中推送上一次发布的不同（Worker 数、冷却到期这类没有事件的
// 变化），之后状态又变回上一次发布的内容时，集中推送判定没变、不发布，新连接就一直停在初始那份。所以登记时让下一次构建的状态照常
// 发布（同即时推送的状态，见 forceStatus），各连接按自己发出的上一份去重
func (feed *adminFeed) attach(source adminEventSource, delta bool) (*adminFeedConn, *adminFeedVersion, *adminFeedVersion, error) {
	feed.mu.Lock()
	feed.source = source
	conns := feed.conns.Add(1)
	if conns > feed.peakConns.Load() {
		feed.peakConns.Store(conns)
	}
	if delta {
		if deltaConns := feed.deltaConns.Add(1); deltaConns > feed.peakDeltaConns.Load() {
			feed.peakDeltaConns.Store(deltaConns)
		}
	}
	start := !feed.running
	feed.running = true
	feed.mu.Unlock()
	if start {
		go feed.run()
	}
	feed.forceStatus.Store(true)
	feed.note(feedStatus)
	feed.buildMu.Lock()
	var err error
	if feed.staleLocked(time.Now()) {
		err = feed.buildLocked(feedLists)
	}
	accounts, cooldowns := feed.current[adminFeedAccounts].Load(), feed.current[adminFeedCooldowns].Load()
	feed.buildMu.Unlock()
	if accounts == nil || cooldowns == nil {
		feed.detach(delta)
		if err == nil {
			err = errors.New("管理页推送没有账户列表")
		}
		return nil, nil, nil, err
	}
	return &adminFeedConn{feed: feed, delta: delta}, accounts, cooldowns, nil
}

// staleLocked 判断新连接建立时要不要先同步构建两份列表；调用方持有 buildMu
func (feed *adminFeed) staleLocked(now time.Time) bool {
	if feed.current[adminFeedAccounts].Load() == nil || feed.current[adminFeedCooldowns].Load() == nil {
		return true
	}
	if feed.dirty[adminFeedAccounts].Load() != 0 || feed.dirty[adminFeedCooldowns].Load() != 0 {
		return true
	}
	return now.Sub(feed.lastBuild[adminFeedListLane]) >= feed.timing.attachFresh
}

// detach 撤销一个连接的登记（delta 为收增量事件的连接）；最后一个连接断开时唤醒推送协程，让它输出统计后退出
func (feed *adminFeed) detach(delta bool) {
	if delta {
		feed.deltaConns.Add(-1)
	}
	if feed.conns.Add(-1) <= 0 {
		feed.signal()
	}
}

// versioned 为 GET /api/accounts、/api/cooldowns 构建一次 kind（账户列表或冷却列表），返回构建后的当前版本：与事件流是同一份数据、
// 同一个版本号，页面拿它补全之后接着合并增量。不论有没有变化标记都构建（管理操作之后的读取要看到操作的结果，账户与模型目录的变化
// 先经 3 秒合并才标记），有变化时照常发布给各连接，所以不受“列表最多每秒一次”的限制：外部程序频繁读取时，各连接收到这份列表的
// 频率随读取频率。这次构建不计入节拍（见 buildPacedLocked）：频繁读取一份列表时另一份照常按节拍推送，补充构建与兜底也不被推后。
// 没有管理页连接时返回 nil：这时集中推送不构建，当前版本可能早已过时，调用方照常现建。只在不持有任何锁的协程（HTTP 处理协程）里
// 调用：buildMu 是最外层
func (feed *adminFeed) versioned(kind adminFeedKind) (*adminFeedVersion, error) {
	if kind != adminFeedAccounts && kind != adminFeedCooldowns {
		return nil, fmt.Errorf("集中推送没有第 %d 类列表", kind)
	}
	if feed.conns.Load() <= 0 {
		return nil, nil
	}
	feed.buildMu.Lock()
	defer feed.buildMu.Unlock()
	if err := feed.buildPacedLocked(1<<kind, false); err != nil {
		return nil, err
	}
	return feed.current[kind].Load(), nil
}

// run 为推送协程：按节拍构建到期的快照（见 dueLocked），每 report 输出一次统计，没有连接时输出统计并退出
func (feed *adminFeed) run() {
	feed.mu.Lock()
	if feed.reportedAt.IsZero() {
		feed.reportedAt = time.Now()
	}
	reportAt := feed.reportedAt.Add(feed.timing.report)
	feed.mu.Unlock()
	for {
		if feed.conns.Load() <= 0 && feed.stop() {
			return
		}
		now := time.Now()
		feed.buildMu.Lock()
		due, kinds := feed.dueLocked(now)
		if kinds != 0 {
			_ = feed.buildLocked(kinds)
			feed.buildMu.Unlock()
			continue
		}
		feed.buildMu.Unlock()
		if !now.Before(reportAt) {
			feed.report(now)
			reportAt = now.Add(feed.timing.report)
		}
		wait := min(due.Sub(now), reportAt.Sub(now))
		timer := time.NewTimer(max(wait, time.Millisecond))
		select {
		case <-timer.C:
		case <-feed.wake:
			timer.Stop()
		}
	}
}

// stop 在没有连接时让推送协程退出：在 mu 内再确认一次（同时建立的新连接看到 running 仍为真，不另起协程），输出这段时间的统计，
// 放掉各版本编码好的字节
func (feed *adminFeed) stop() bool {
	feed.mu.Lock()
	if feed.conns.Load() > 0 {
		feed.mu.Unlock()
		return false
	}
	feed.running = false
	feed.mu.Unlock()
	feed.report(time.Now())
	feed.releaseEncoded()
	return true
}

// releaseEncoded 在没有连接之后放掉各版本编码好的字节（账户上千时十几 MB）与增量缓存：换成内容、版本号、变化记录相同、还没编码的
// 版本，下一个连接要发时再编码；列表本身留着，下一次构建照常与它比较
func (feed *adminFeed) releaseEncoded() {
	feed.buildMu.Lock()
	defer feed.buildMu.Unlock()
	for kind := range adminFeedKindCount {
		if version := feed.current[kind].Load(); version != nil {
			feed.current[kind].Store(&adminFeedVersion{
				kind: version.kind, seq: version.seq, data: version.data, key: version.key, at: version.at,
				accounts: version.accounts, cooldowns: version.cooldowns, units: version.units, history: version.history,
			})
		}
	}
}

// intervalLocked 返回一组两次构建的最短间隔：构建变慢时按 10 倍构建耗时加长，最长 maxInterval；调用方持有 buildMu
func (feed *adminFeed) intervalLocked(lane adminFeedLane) time.Duration {
	interval := feed.timing.listInterval
	if lane == adminFeedStatusLane {
		interval = feed.timing.statusInterval
	}
	if scaled := 10 * feed.buildCost[lane]; scaled > interval {
		interval = min(scaled, max(feed.timing.maxInterval, interval))
	}
	return interval
}

// dueLocked 返回此刻到期、要构建的快照；没有到期的时返回下一次要醒来的时刻。每组有变化标记时在“第一个标记 + debounce”与
// “上次构建 + 间隔”中较晚的一个构建（同组里有标记的一起构建）；账户列表另有补充构建（recheckAt），各组另有兜底构建
// （上次构建 + idle，构建全组）。调用方持有 buildMu
func (feed *adminFeed) dueLocked(now time.Time) (time.Time, adminFeedMask) {
	next := now.Add(feed.timing.idle)
	var kinds adminFeedMask
	for lane := range adminFeedLaneCount {
		interval, last := feed.intervalLocked(lane), feed.lastBuild[lane]
		earliest := last.Add(interval)
		var marked adminFeedMask
		var markedAt int64
		for kind := range adminFeedKindCount {
			if adminFeedLaneKinds[lane]&(1<<kind) == 0 {
				continue
			}
			if at := feed.dirty[kind].Load(); at != 0 {
				marked |= 1 << kind
				if markedAt == 0 || at < markedAt {
					markedAt = at
				}
			}
		}
		var laneKinds adminFeedMask
		laneDue := last.Add(feed.timing.idle)
		if !laneDue.After(now) {
			laneKinds = adminFeedLaneKinds[lane]
		}
		if marked != 0 {
			at := feed.markedAt(markedAt).Add(feed.timing.debounce)
			if earliest.After(at) {
				at = earliest
			}
			if !at.After(now) {
				laneKinds |= marked
			} else if at.Before(laneDue) {
				laneDue = at
			}
		}
		if lane == adminFeedListLane && !feed.recheckAt.IsZero() {
			at := feed.recheckAt
			if earliest.After(at) {
				at = earliest
			}
			if !at.After(now) {
				laneKinds |= feedAccounts
			} else if at.Before(laneDue) {
				laneDue = at
			}
		}
		if laneKinds != 0 {
			// 同组里有标记的一起构建（账户列表与冷却列表共用一次账户池状态）
			kinds |= laneKinds | marked
		} else if laneDue.Before(next) {
			next = laneDue
		}
	}
	return next, kinds
}

// builder 返回构建来源：最近一次建立连接时给的来源；管理器按当前生成服务实例（不取 manager.mu）
func (feed *adminFeed) builder() adminFeedBuilder {
	feed.mu.Lock()
	source := feed.source
	feed.mu.Unlock()
	if target, ok := source.(adminFeedTarget); ok {
		if builder := target.feedBuilder(); builder != nil {
			return builder
		}
	}
	if source == nil {
		return nil
	}
	return source
}

// buildLocked 按节拍构建 kinds（推送协程、新连接建立时）并发布有变化的版本，见 buildPacedLocked；调用方持有 buildMu
func (feed *adminFeed) buildLocked(kinds adminFeedMask) error {
	return feed.buildPacedLocked(kinds, true)
}

// buildPacedLocked 构建 kinds 并发布有变化的版本：先取走标记再构建，构建期间新到的标记留给下一次。paced 为假时（GET 读取，见 versioned）
// 不记这一组的构建时刻与耗时，不推后推送协程按它计算的标记、补充构建与兜底：原先读取一份列表也把整组的上次构建时刻推后，外部程序
// 以快于约 1 秒一次的频率读一份列表时，另一份列表的变化、补充构建与 30 秒兜底一直到不了期。调用方持有 buildMu
func (feed *adminFeed) buildPacedLocked(kinds adminFeedMask, paced bool) error {
	var consumed adminFeedMask
	for kind := range adminFeedKindCount {
		if kinds&(1<<kind) != 0 && feed.dirty[kind].Swap(0) != 0 {
			consumed |= 1 << kind
		}
	}
	builder := feed.builder()
	var err error
	if builder == nil {
		// 不会发生（推送协程在第一个连接登记来源之后才启动）；照常记下构建时刻，兜底构建不会反复空转
		err = errors.New("没有构建来源")
		for lane := range adminFeedLaneCount {
			if kinds&adminFeedLaneKinds[lane] != 0 {
				feed.finishBuildLocked(lane, time.Now(), paced)
			}
		}
	} else {
		if kinds&feedStatus != 0 {
			err = errors.Join(err, feed.buildStatusLocked(builder, paced))
		}
		if kinds&feedLists != 0 {
			err = errors.Join(err, feed.buildListsLocked(builder, kinds, consumed, paced))
		}
	}
	if err != nil {
		now := time.Now()
		if now.Sub(feed.errorAt) >= time.Minute {
			feed.errorAt = now
			feed.registry.log("service", "WARN", "管理页推送构建失败，保留上一份 | 错误="+strings.TrimSpace(err.Error()))
		}
	}
	return err
}

// finishBuildLocked 记下一组构建的耗时（统计）；paced 时同时记下构建的开始时刻与耗时，下一次按节拍的构建从它算起（见 dueLocked、
// intervalLocked），GET 读取触发的构建不记（见 buildPacedLocked）。调用方持有 buildMu
func (feed *adminFeed) finishBuildLocked(lane adminFeedLane, started time.Time, paced bool) {
	cost := time.Since(started)
	if paced {
		feed.lastBuild[lane], feed.buildCost[lane] = started, cost
	}
	feed.maxBuild[lane] = max(feed.maxBuild[lane], cost)
	feed.stats.builds[lane].Add(1)
	feed.stats.buildNanos[lane].Add(int64(cost))
}

// buildStatusLocked 构建状态：去掉生成时刻后与上一个版本相同时不发布（即时推送过状态、新连接建立之后照常发布）；调用方持有 buildMu
func (feed *adminFeed) buildStatusLocked(builder adminFeedBuilder, paced bool) error {
	started := time.Now()
	force := feed.forceStatus.Swap(false)
	status, err := builder.Status(context.Background())
	feed.finishBuildLocked(adminFeedStatusLane, started, paced)
	if err != nil {
		return fmt.Errorf("状态: %w", err)
	}
	at := status.Time
	status.Time = time.Time{}
	key, err := json.Marshal(status)
	status.Time = at
	if err != nil {
		return fmt.Errorf("状态: %w", err)
	}
	if !force && feed.current[adminFeedStatus].Load() != nil && bytes.Equal(key, feed.statusKey) {
		return nil
	}
	feed.statusKey = key
	feed.publishLocked(adminFeedStatus, status, key, at)
	return nil
}

// buildListsLocked 构建 kinds 中的账户列表、冷却列表（同一次账户池状态），与上一个版本逐字段比较、有变化才发布；
// 构建时取走了账户列表的标记就安排补充构建（见 adminFeedTiming.recheck）。调用方持有 buildMu
func (feed *adminFeed) buildListsLocked(builder adminFeedBuilder, kinds adminFeedMask, consumed adminFeedMask, paced bool) error {
	started := time.Now()
	wantAccounts, wantCooldowns := kinds&feedAccounts != 0, kinds&feedCooldowns != 0
	accounts, cooldowns, err := adminFeedLists(builder, wantAccounts, wantCooldowns)
	feed.finishBuildLocked(adminFeedListLane, started, paced)
	if wantAccounts {
		if consumed&feedAccounts != 0 {
			feed.recheckAt = started.Add(feed.timing.recheck)
		} else if !feed.recheckAt.IsZero() && !started.Before(feed.recheckAt) {
			feed.recheckAt = time.Time{}
		}
	}
	if err != nil {
		return err
	}
	if wantAccounts {
		previous := feed.accounts
		units := adminAccountUnits(accounts)
		change, changed := feed.listChangeLocked(adminFeedAccounts, &units, (previous == nil) != (accounts == nil),
			func(oldUnit int, nextUnit int) bool {
				return adminAccountEqual(&previous[oldUnit], &accounts[nextUnit])
			},
			func() bool { return adminAccountsEqual(previous, accounts) })
		if changed {
			feed.accounts = accounts
			feed.publishListLocked(&adminFeedVersion{kind: adminFeedAccounts, data: map[string]any{"accounts": accounts}, accounts: accounts, units: units}, change)
		}
	}
	if wantCooldowns {
		previous := feed.cooldowns
		units := adminCooldownUnits(cooldowns)
		oldUnits := &feed.units[adminFeedCooldowns]
		change, changed := feed.listChangeLocked(adminFeedCooldowns, &units, (previous == nil) != (cooldowns == nil),
			func(oldUnit int, nextUnit int) bool {
				left := previous[oldUnits.starts[oldUnit]:oldUnits.starts[oldUnit+1]]
				right := cooldowns[units.starts[nextUnit]:units.starts[nextUnit+1]]
				return adminCooldownsEqual(left, right)
			},
			func() bool { return adminCooldownsEqual(previous, cooldowns) })
		if changed {
			feed.cooldowns = cooldowns
			feed.publishListLocked(&adminFeedVersion{kind: adminFeedCooldowns, data: cooldowns, cooldowns: cooldowns, units: units}, change)
		}
	}
	return nil
}

// listChangeLocked 比较 kind 这次构建的列表（单元为 next）与当前版本：返回相对当前版本的变化与有没有变化。还没有版本、列表是否为
// nil 变了（reset 为真），或任一方不能按键比较而列表变了时，记为不能按单元表示的变化（增量连接改收整份列表）。same 比较上一个版本的
// 单元与这次构建的单元，equal 比较整份列表；调用方持有 buildMu
func (feed *adminFeed) listChangeLocked(
	kind adminFeedKind,
	next *adminFeedUnits,
	reset bool,
	same func(oldUnit int, nextUnit int) bool,
	equal func() bool,
) (adminFeedChange, bool) {
	if reset || feed.current[kind].Load() == nil {
		next.indexKeys()
		return adminFeedChange{reset: true}, true
	}
	touched, ok := diffAdminFeedUnits(&feed.units[kind], next, same)
	if !ok {
		if equal() {
			return adminFeedChange{}, false
		}
		return adminFeedChange{reset: true}, true
	}
	if len(touched) == 0 {
		return adminFeedChange{}, false
	}
	return adminFeedChange{touched: touched}, true
}

// publishListLocked 发布账户列表或冷却列表的新版本 version（kind、data、列表与单元已填好）：版本号加一，变化记录接在上一个版本的
// 后面（最多留 adminFeedHistory 个；不能按单元表示的变化从它重新开始，增量不会跨过它），再通知各连接；调用方持有 buildMu
func (feed *adminFeed) publishListLocked(version *adminFeedVersion, change adminFeedChange) {
	kind := version.kind
	feed.units[kind] = version.units
	feed.seq[kind]++
	version.seq = feed.seq[kind]
	change.seq = version.seq
	if previous := feed.current[kind].Load(); previous != nil && !change.reset {
		kept := previous.history[max(0, len(previous.history)-(adminFeedHistory-1)):]
		version.history = make([]adminFeedChange, 0, len(kept)+1)
		version.history = append(version.history, kept...)
	}
	version.history = append(version.history, change)
	feed.current[kind].Store(version)
	feed.signalChanged(kind)
	feed.stats.changes[kind].Add(1)
	feed.registry.publish(version.notice())
}

// adminFeedLists 用 builder 构建账户列表与冷却列表：runtimeAdmin 两份共用一次账户池状态，其他来源各取一次
func adminFeedLists(builder adminFeedBuilder, wantAccounts bool, wantCooldowns bool) ([]api.AdminAccount, []api.AdminCooldown, error) {
	if lister, ok := builder.(adminFeedLister); ok {
		accounts, cooldowns := lister.feedLists(wantAccounts, wantCooldowns)
		return accounts, cooldowns, nil
	}
	ctx := context.Background()
	var accounts []api.AdminAccount
	var cooldowns []api.AdminCooldown
	var err error
	if wantAccounts {
		if accounts, err = builder.Accounts(ctx); err != nil {
			return nil, nil, fmt.Errorf("账户列表: %w", err)
		}
	}
	if wantCooldowns {
		if cooldowns, err = builder.Cooldowns(ctx); err != nil {
			return nil, nil, fmt.Errorf("冷却列表: %w", err)
		}
	}
	return accounts, cooldowns, nil
}

// publishLocked 发布 kind 的新版本（版本号加一）并通知各连接；调用方持有 buildMu（各类版本按顺序发布）
func (feed *adminFeed) publishLocked(kind adminFeedKind, data any, key []byte, at time.Time) {
	feed.seq[kind]++
	version := &adminFeedVersion{kind: kind, seq: feed.seq[kind], data: data, key: key, at: at}
	feed.current[kind].Store(version)
	feed.signalChanged(kind)
	feed.stats.changes[kind].Add(1)
	feed.registry.publish(version.notice())
}

// changedSignal 返回 kind 有新版本时关闭的通道。要先取它、再读当前版本：读之后发布的新版本一定会关闭它
func (feed *adminFeed) changedSignal(kind adminFeedKind) <-chan struct{} {
	feed.changedMu.Lock()
	defer feed.changedMu.Unlock()
	if feed.changed[kind] == nil {
		feed.changed[kind] = make(chan struct{})
	}
	return feed.changed[kind]
}

// signalChanged 在 kind 换上新版本之后关闭等着它的通知（没有连接在等时什么也不做）
func (feed *adminFeed) signalChanged(kind adminFeedKind) {
	feed.changedMu.Lock()
	defer feed.changedMu.Unlock()
	if changed := feed.changed[kind]; changed != nil {
		close(changed)
		feed.changed[kind] = nil
	}
}

// report 输出统计日志“管理页推送”（这段时间没有构建过时不写）；只由推送协程调用
func (feed *adminFeed) report(now time.Time) {
	feed.mu.Lock()
	since, previous := feed.reportedAt, feed.reported
	counts := feed.stats.snapshot()
	feed.reportedAt, feed.reported = now, counts
	peak := feed.peakConns.Swap(feed.conns.Load())
	peakDelta := feed.peakDeltaConns.Swap(feed.deltaConns.Load())
	feed.mu.Unlock()
	feed.buildMu.Lock()
	maxBuild := feed.maxBuild
	feed.maxBuild = [adminFeedLaneCount]time.Duration{}
	interval := feed.intervalLocked(adminFeedListLane)
	feed.buildMu.Unlock()
	builds := func(lane adminFeedLane) int64 { return counts.builds[lane] - previous.builds[lane] }
	if since.IsZero() || builds(adminFeedStatusLane)+builds(adminFeedListLane) == 0 {
		return
	}
	average := func(lane adminFeedLane) time.Duration {
		if builds(lane) == 0 {
			return 0
		}
		return time.Duration((counts.buildNanos[lane] - previous.buildNanos[lane]) / builds(lane))
	}
	changes := func(kind adminFeedKind) int64 { return counts.changes[kind] - previous.changes[kind] }
	feed.registry.log("service", "INFO", fmt.Sprintf(
		"管理页推送 | 时长=%s | 连接=%d | 增量连接=%d | 状态 构建=%d 平均=%s 有变化=%d | 列表 构建=%d 平均=%s 最长=%s 间隔=%s | 账户列表 有变化=%d | 冷却列表 有变化=%d | 编码=%d | 发出=%d 份 %s | 增量=%d 份 %s 编码=%d",
		now.Sub(since).Round(time.Second), peak, peakDelta,
		builds(adminFeedStatusLane), adminFeedDuration(average(adminFeedStatusLane)), changes(adminFeedStatus),
		builds(adminFeedListLane), adminFeedDuration(average(adminFeedListLane)), adminFeedDuration(maxBuild[adminFeedListLane]), interval,
		changes(adminFeedAccounts), changes(adminFeedCooldowns),
		counts.encodes-previous.encodes, counts.sent-previous.sent, adminFeedBytes(counts.sentBytes-previous.sentBytes),
		counts.deltaSent-previous.deltaSent, adminFeedBytes(counts.deltaBytes-previous.deltaBytes), counts.deltaEncodes-previous.deltaEncodes,
	))
}

// adminFeedDuration 把统计日志里的耗时写成毫秒（保留一位小数）
func adminFeedDuration(value time.Duration) string {
	return fmt.Sprintf("%.1fms", float64(value)/float64(time.Millisecond))
}

// adminFeedBytes 把统计日志里的字节数写成 KB、MB 或 GB
func adminFeedBytes(value int64) string {
	if value >= 1<<30 {
		return fmt.Sprintf("%.1f GB", float64(value)/(1<<30))
	}
	return formatLogBytes(value)
}

// adminFeedConn 为一个管理页连接在集中推送中的状态，只由该连接的转发协程使用
type adminFeedConn struct {
	feed *adminFeed
	// delta 为收增量事件的连接（GET /api/events?delta=1，新页面）
	delta bool
	// sent 为各类已发出（已交给写出协程）的版本号（整份或增量）
	sent [adminFeedKindCount]uint64
	// status 为状态快照的去重：集中推送的版本与步骤变化等即时推送的状态共用
	status statusDedupe
	closed bool
}

// adminFeedSend 为转发协程取出、还没交给写出协程的一份事件。集中推送的快照（version 非空）在交出之前随时改取最新版本：changed 在
// 这一类有新版本时关闭，转发协程等写出协程接收期间按它重取（latest，按这个连接已发出的版本重算增量）；交出之后才由 commit 记下
// 已发出的版本。慢链路上在途的快照最多两份：写出协程正在写的一份，与转发协程手里、交出时的最新版本
type adminFeedSend struct {
	event   api.AdminEvent
	kind    adminFeedKind
	version *adminFeedVersion
	delta   bool
	changed <-chan struct{}
}

// prepare 把从订阅队列取出的事件换成要发出的事件（还不记下已发出，见 commit）：集中推送的通知改发当前版本（见 latest）；不经集中
// 推送的状态按内容去重（不发返回 false），其他事件原样发出
func (conn *adminFeedConn) prepare(event api.AdminEvent) (adminFeedSend, bool) {
	kind, ok := adminFeedKindOf(event.Type)
	if !ok {
		return adminFeedSend{event: event}, true
	}
	if event.Seq == 0 {
		if kind == adminFeedStatus {
			return adminFeedSend{event: event}, conn.status.fresh(event)
		}
		return adminFeedSend{event: event}, true
	}
	return conn.latest(kind)
}

// latest 返回 kind 的当前版本要发给这个连接的事件（预先编码好的字节）：已发出过同一或更新的版本、内容与已发出的相同或比已发出的
// 更旧的状态都不发（返回 false；状态记下看过这个版本）。增量连接上已发出过账户列表（冷却列表）之后，改发从上次发出的版本到当前版本
// 的增量，发不了增量时（落后太多、其间有不能按单元表示的变化、变了一半以上）照常发整份
func (conn *adminFeedConn) latest(kind adminFeedKind) (adminFeedSend, bool) {
	// 先取通知、再读当前版本：读之后发布的新版本一定会关闭它
	changed := conn.feed.changedSignal(kind)
	version := conn.feed.current[kind].Load()
	if version == nil || version.seq <= conn.sent[kind] {
		return adminFeedSend{}, false
	}
	if kind == adminFeedStatus && !conn.status.check(version.key, version.at) {
		conn.sent[kind] = version.seq
		conn.status.accept(version.key, version.at)
		return adminFeedSend{}, false
	}
	send := adminFeedSend{kind: kind, version: version, changed: changed}
	if base := conn.sent[kind]; conn.delta && kind != adminFeedStatus && base != 0 {
		if delta, ok := version.deltaEvent(base, &conn.feed.stats); ok {
			send.event, send.delta = delta, true
			return send, true
		}
	}
	send.event = version.event(&conn.feed.stats)
	return send, true
}

// commit 在事件交给写出协程之后记下已发出的版本（状态同时记下去重用的内容与生成时刻）与统计；原样转发的事件什么也不做
func (conn *adminFeedConn) commit(send adminFeedSend) {
	if send.version == nil {
		return
	}
	conn.sent[send.kind] = send.version.seq
	if send.kind == adminFeedStatus {
		conn.status.accept(send.version.key, send.version.at)
	}
	stats := &conn.feed.stats
	if send.delta {
		stats.deltaSent.Add(1)
		stats.deltaBytes.Add(int64(len(send.event.Encoded)))
		return
	}
	stats.sent.Add(1)
	stats.sentBytes.Add(int64(len(send.event.Encoded)))
}

// outgoing 把事件换成要发出的事件并立即记下已发出（prepare 加 commit，不经写出协程、交出即算发出的用法，同步驱动的测试用它）
func (conn *adminFeedConn) outgoing(event api.AdminEvent) (api.AdminEvent, bool) {
	send, ok := conn.prepare(event)
	if !ok {
		return api.AdminEvent{}, false
	}
	conn.commit(send)
	return send.event, true
}

// deltaEvent 返回从版本 base 到这个版本的增量事件（accounts_delta 或 cooldowns_delta，带编码好的字节）：按 base 缓存，跟得上的连接
// 起点都是上一个版本，共用一份。base 早于记下的最近变化、其间有不能按单元表示的变化，或变了的条目超过列表的一半（增量不比整份小多少）
// 时返回 false，改发整份列表
func (version *adminFeedVersion) deltaEvent(base uint64, stats *adminFeedStats) (api.AdminEvent, bool) {
	version.deltaMu.Lock()
	defer version.deltaMu.Unlock()
	if cached, found := version.deltas[base]; found {
		if cached == nil {
			return api.AdminEvent{}, false
		}
		return *cached, true
	}
	if version.deltas == nil {
		version.deltas = make(map[uint64]*api.AdminEvent)
	}
	event, ok := version.buildDelta(base)
	if ok {
		encoded, err := json.Marshal(event)
		if err != nil {
			ok = false
		} else {
			event.Encoded = encoded
			stats.deltaEncodes.Add(1)
		}
	}
	if !ok {
		version.deltas[base] = nil
		return api.AdminEvent{}, false
	}
	version.deltas[base] = &event
	return event, true
}

// buildDelta 生成从版本 base 到这个版本的增量（不编码）：把 (base, seq] 各版本变了的键合起来，带上这些键在这个版本里的单元
// （每条带它在新列表里的下标）；页面在 base 与 seq 之间的任一版本上合并都得到这个版本，见 api.AdminAccountsDelta
func (version *adminFeedVersion) buildDelta(base uint64) (api.AdminEvent, bool) {
	if (version.kind != adminFeedAccounts && version.kind != adminFeedCooldowns) || base >= version.seq {
		return api.AdminEvent{}, false
	}
	behind := version.seq - base
	if behind > uint64(len(version.history)) {
		return api.AdminEvent{}, false
	}
	// touched 为其间变了的键 → 是否在这个版本里
	touched := make(map[string]bool)
	for _, change := range version.history[len(version.history)-int(behind):] {
		if change.reset {
			return api.AdminEvent{}, false
		}
		for _, key := range change.touched {
			touched[key] = false
		}
	}
	units := &version.units
	indexes := []int{}
	for unit, key := range units.keys {
		if _, found := touched[key]; !found {
			continue
		}
		touched[key] = true
		for position := units.starts[unit]; position < units.starts[unit+1]; position++ {
			indexes = append(indexes, position)
		}
	}
	total := units.total()
	if 2*len(indexes) > total {
		return api.AdminEvent{}, false
	}
	if version.kind == adminFeedAccounts {
		delta := api.AdminAccountsDelta{Base: base, Total: total, Accounts: make([]api.AdminAccount, 0, len(indexes)), Indexes: indexes, Removed: []string{}}
		for _, position := range indexes {
			delta.Accounts = append(delta.Accounts, version.accounts[position])
		}
		for key, present := range touched {
			if !present {
				delta.Removed = append(delta.Removed, key)
			}
		}
		slices.Sort(delta.Removed)
		return api.AdminEvent{Type: "accounts_delta", Seq: version.seq, Data: delta}, true
	}
	delta := api.AdminCooldownsDelta{Base: base, Total: total, Accounts: make([]string, 0, len(touched)), Cooldowns: make([]api.AdminCooldown, 0, len(indexes)), Indexes: indexes}
	for key := range touched {
		delta.Accounts = append(delta.Accounts, key)
	}
	slices.Sort(delta.Accounts)
	for _, position := range indexes {
		delta.Cooldowns = append(delta.Cooldowns, version.cooldowns[position])
	}
	return api.AdminEvent{Type: "cooldowns_delta", Seq: version.seq, Data: delta}, true
}

// close 撤销连接的登记（只撤销一次）
func (conn *adminFeedConn) close() {
	if conn == nil || conn.closed {
		return
	}
	conn.closed = true
	conn.feed.detach(conn.delta)
}

// statusDedupe 为一个管理页连接的状态快照去重：last 为最近一次发出的状态快照（生成时刻 Time 清零后编码），at 为已发出的最新生成时刻
type statusDedupe struct {
	last []byte
	at   time.Time
}

// fresh 判断事件是否要发出：比已发出的更旧（生成时刻更早）的、内容与上一次发出的状态快照相同（只是生成时刻 Time 不同不算变化，
// Time 每次都不同）的不再发出，其余事件总是发出
func (dedupe *statusDedupe) fresh(event api.AdminEvent) bool {
	status, ok := event.Data.(api.AdminStatus)
	if !ok || event.Type != "status" {
		return true
	}
	at := status.Time
	status.Time = time.Time{}
	encoded, err := json.Marshal(status)
	if err != nil {
		return true
	}
	return dedupe.accept(encoded, at)
}

// check 判断状态快照（去掉生成时刻后的编码 key、生成时刻 at）要不要发出，规则同 accept，只是不记下
func (dedupe *statusDedupe) check(key []byte, at time.Time) bool {
	if !at.IsZero() && at.Before(dedupe.at) {
		return false
	}
	return !bytes.Equal(key, dedupe.last)
}

// accept 按去掉生成时刻后的编码 key 与生成时刻 at 判断状态快照是否要发出：at 早于已发出的（集中推送的构建与步骤变化的即时推送
// 交错时，晚到的旧快照）不发；内容与上一份相同的不发，只记下较新的生成时刻。at 为零值（测试替身）时不比较先后
func (dedupe *statusDedupe) accept(key []byte, at time.Time) bool {
	if !at.IsZero() {
		if at.Before(dedupe.at) {
			return false
		}
		dedupe.at = at
	}
	if bytes.Equal(key, dedupe.last) {
		return false
	}
	dedupe.last = key
	return true
}

// adminAccountsEqual 判断两份账户列表相同（含顺序与是否为 nil，JSON 才会一样）
func adminAccountsEqual(left []api.AdminAccount, right []api.AdminAccount) bool {
	if len(left) != len(right) || (left == nil) != (right == nil) {
		return false
	}
	for index := range left {
		if !adminAccountEqual(&left[index], &right[index]) {
			return false
		}
	}
	return true
}

// adminAccountEqual 逐字段比较两个账户：AdminAccount 加字段时要同时加在这里（TestAdminAccountEqualCoversFields 用反射检查）
func adminAccountEqual(left *api.AdminAccount, right *api.AdminAccount) bool {
	return left.ID == right.ID && left.Label == right.Label && left.Enabled == right.Enabled && left.State == right.State &&
		left.Proxy == right.Proxy && left.Locale == right.Locale && left.Timezone == right.Timezone &&
		(left.Models == nil) == (right.Models == nil) && slices.Equal(left.Models, right.Models) &&
		left.BenefitTier == right.BenefitTier && left.Message == right.Message && left.BenefitTierKnown == right.BenefitTierKnown &&
		left.Pool == right.Pool && left.Extra == right.Extra && equalBoolPointer(left.Authenticated, right.Authenticated) &&
		left.VerifyReason == right.VerifyReason && left.ProxyPoolSlot == right.ProxyPoolSlot &&
		left.ProxyPoolActive == right.ProxyPoolActive && left.ProxyPoolPinned == right.ProxyPoolPinned &&
		left.ProxyPoolFixedPort == right.ProxyPoolFixedPort && left.OrgDisabled == right.OrgDisabled &&
		left.Restriction == right.Restriction && left.Transition == right.Transition &&
		left.ActiveRequests == right.ActiveRequests && left.DeviceBoundSession == right.DeviceBoundSession &&
		adminAuthRecordEqual(left.AuthRecord, right.AuthRecord) && left.PlanClass == right.PlanClass &&
		adminPlanEvidenceEqual(left.PlanEvidence, right.PlanEvidence) && adminPlanLimitsEqual(left.PlanLimits, right.PlanLimits)
}

// adminPlanEvidenceEqual 逐字段比较两个试用档分类依据（可选，按值比较），时间按时刻比较：AdminPlanEvidence 加字段时要同时加在这里
// （TestAdminPlanEvidenceEqualCoversFields 用反射检查）
func adminPlanEvidenceEqual(left *api.AdminPlanEvidence, right *api.AdminPlanEvidence) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Basis == right.Basis && left.Model == right.Model && left.Channel == right.Channel && left.At.Equal(right.At) &&
		left.Count == right.Count
}

// adminPlanLimitsEqual 判断两份试用档记录列表相同（含顺序与是否为 nil）
func adminPlanLimitsEqual(left []api.AdminPlanLimit, right []api.AdminPlanLimit) bool {
	if len(left) != len(right) || (left == nil) != (right == nil) {
		return false
	}
	for index := range left {
		if !adminPlanLimitEqual(&left[index], &right[index]) {
			return false
		}
	}
	return true
}

// adminPlanLimitEqual 逐字段比较两格试用档记录，时间按时刻比较：AdminPlanLimit 加字段时要同时加在这里（TestAdminPlanLimitEqualCoversFields）
func adminPlanLimitEqual(left *api.AdminPlanLimit, right *api.AdminPlanLimit) bool {
	return left.Model == right.Model && left.Channel == right.Channel && left.FirstAt.Equal(right.FirstAt) &&
		left.LastAt.Equal(right.LastAt) && left.Count == right.Count && left.Short == right.Short && left.Until.Equal(right.Until) &&
		left.Recheck == right.Recheck && left.Restricted == right.Restricted && left.Source == right.Source
}

// equalBoolPointer 按值比较两个可选布尔
func equalBoolPointer(left *bool, right *bool) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

// adminAuthRecordEqual 逐字段比较两个账户的需要登录记录（可选，按值比较），时间按时刻比较：AdminAuthRecord 加字段时要同时加在这里
// （TestAdminAuthRecordEqualCoversFields 用反射检查）
func adminAuthRecordEqual(left *api.AdminAuthRecord, right *api.AdminAuthRecord) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Kind == right.Kind && left.Basis == right.Basis && left.Evidence == right.Evidence && left.Source == right.Source &&
		left.Page == right.Page && left.At.Equal(right.At) && left.FirstAt.Equal(right.FirstAt) && left.Count == right.Count &&
		left.Restored == right.Restored && left.ReviewAt.Equal(right.ReviewAt) && left.Reviews == right.Reviews &&
		left.Message == right.Message
}

// adminCooldownsEqual 判断两份冷却列表相同（含顺序与是否为 nil）；AdminCooldown 加字段时要同时加在这里（TestAdminCooldownEqualCoversFields）
func adminCooldownsEqual(left []api.AdminCooldown, right []api.AdminCooldown) bool {
	if len(left) != len(right) || (left == nil) != (right == nil) {
		return false
	}
	for index := range left {
		if !adminCooldownEqual(&left[index], &right[index]) {
			return false
		}
	}
	return true
}

// adminCooldownEqual 逐字段比较两条冷却，恢复时间按时刻比较
func adminCooldownEqual(left *api.AdminCooldown, right *api.AdminCooldown) bool {
	return left.AccountID == right.AccountID && left.AccountLabel == right.AccountLabel && left.Channel == right.Channel &&
		left.ModelID == right.ModelID && left.Until.Equal(right.Until) && left.Reason == right.Reason && left.Verify == right.Verify
}

// adminCooldownEntry 为 adminCooldownsFrom 里一个账户的一条有效冷却：key 为冷却键（模型 ID 或 build:模型 ID），global 为全局 * 冷却展开的
type adminCooldownEntry struct {
	key    string
	state  aistudio.CooldownState
	global bool
}

// adminCooldownsFrom 由账户状态列表生成管理接口的冷却列表（GET /api/cooldowns 与集中推送共用）：全局 * 冷却按账户目录里的每个模型
// 展开，每个键取较晚的一条（恢复时间相同时保留全局展开的那条），按账户、键排序。没有冷却的账户直接跳过，目录按已排序的模型列表
// 二分查找、结果一次分配，不再为每个账户建两个 map（4700 个账户、约 2 万条冷却时从约 25ms 降到约 4ms，分配从 34 MB 降到 3 MB），
// 结果与原实现逐条相同（见差分测试）
func adminCooldownsFrom(statuses []aistudio.AccountStatus, now time.Time) []api.AdminCooldown {
	// 先按上限一次分配（冷却表的条数加上全局冷却展开的模型数）：上万条时逐步扩容要多分配、多扫描十几 MB
	capacity := 0
	for index := range statuses {
		account := &statuses[index]
		if len(account.Cooldowns) == 0 {
			continue
		}
		capacity += len(account.Cooldowns)
		if global, ok := account.Cooldowns["*"]; ok && global.Active(now) {
			capacity += len(account.Models)
		}
	}
	cooldowns := make([]api.AdminCooldown, 0, capacity)
	var entries []adminCooldownEntry
	buildPrefix := string(aistudio.ChannelBuild) + ":"
	for index := range statuses {
		account := &statuses[index]
		if len(account.Cooldowns) == 0 {
			continue
		}
		models := account.Models
		if !sort.StringsAreSorted(models) {
			models = slices.Clone(models)
			slices.Sort(models)
		}
		entries = entries[:0]
		if global, ok := account.Cooldowns["*"]; ok && global.Active(now) {
			for position, modelID := range models {
				if position > 0 && models[position-1] == modelID {
					continue
				}
				entries = append(entries, adminCooldownEntry{key: modelID, state: global, global: true})
			}
		}
		for key, cooldown := range account.Cooldowns {
			if key == "*" || !cooldown.Active(now) {
				continue
			}
			if modelID, build := strings.CutPrefix(key, buildPrefix); !build {
				if _, found := slices.BinarySearch(models, modelID); !found {
					continue
				}
			}
			entries = append(entries, adminCooldownEntry{key: key, state: cooldown})
		}
		if len(entries) == 0 {
			continue
		}
		// 按键排序，同一个键全局展开的在前：冷却表的键各不相同，只会与全局展开的那条重复
		slices.SortFunc(entries, func(left adminCooldownEntry, right adminCooldownEntry) int {
			if order := strings.Compare(left.key, right.key); order != 0 {
				return order
			}
			switch {
			case left.global == right.global:
				return 0
			case left.global:
				return -1
			default:
				return 1
			}
		})
		for position := 0; position < len(entries); position++ {
			entry := entries[position]
			if position+1 < len(entries) && entries[position+1].key == entry.key {
				// 同一个键：模型自己的冷却晚于全局冷却时取它，否则保留全局展开的那条
				if entries[position+1].state.Until.After(entry.state.Until) {
					entry = entries[position+1]
				}
				position++
			}
			channel := string(aistudio.ChannelPlayground)
			modelID, build := strings.CutPrefix(entry.key, buildPrefix)
			if build {
				channel = string(aistudio.ChannelBuild)
			}
			cooldowns = append(cooldowns, api.AdminCooldown{
				AccountID: account.ID, AccountLabel: account.Label, Channel: channel, ModelID: modelID,
				Until: entry.state.Until, Reason: entry.state.Reason, Verify: aistudio.VerifyCooldownKind(entry.state.Reason),
			})
		}
	}
	return cooldowns
}
