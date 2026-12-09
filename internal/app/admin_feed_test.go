package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// feedTestSource 为集中推送测试的快照来源：数据可改，记下每类被构建的次数
type feedTestSource struct {
	mu        sync.Mutex
	accounts  []api.AdminAccount
	cooldowns []api.AdminCooldown
	status    api.AdminStatus
	// mutate 为真时每次构建账户列表都改一个字段（每次都算变化）
	mutate bool

	statusCalls   atomic.Int64
	accountCalls  atomic.Int64
	cooldownCalls atomic.Int64
}

func newFeedTestSource(count int) *feedTestSource {
	source := &feedTestSource{status: api.AdminStatus{State: "RUNNING", Running: true}, cooldowns: []api.AdminCooldown{}}
	for index := range count {
		id := fmt.Sprintf("feed-%d@example.com", index)
		source.accounts = append(source.accounts, api.AdminAccount{ID: id, Label: id, Enabled: true, State: "ready", Models: []string{testRuntimeModel}})
	}
	return source
}

func (source *feedTestSource) Models(context.Context) ([]aistudio.Model, error) { return nil, nil }

func (source *feedTestSource) Status(context.Context) (api.AdminStatus, error) {
	source.statusCalls.Add(1)
	source.mu.Lock()
	defer source.mu.Unlock()
	status := source.status
	status.Time = time.Now()
	return status, nil
}

func (source *feedTestSource) Accounts(context.Context) ([]api.AdminAccount, error) {
	calls := source.accountCalls.Add(1)
	source.mu.Lock()
	defer source.mu.Unlock()
	accounts := slices.Clone(source.accounts)
	if source.mutate && len(accounts) > 0 {
		accounts[0].Message = fmt.Sprintf("build-%d", calls)
	}
	return accounts, nil
}

func (source *feedTestSource) Cooldowns(context.Context) ([]api.AdminCooldown, error) {
	source.cooldownCalls.Add(1)
	source.mu.Lock()
	defer source.mu.Unlock()
	return slices.Clone(source.cooldowns), nil
}

// setState 改一个账户的状态
func (source *feedTestSource) setState(index int, state string) {
	source.mu.Lock()
	defer source.mu.Unlock()
	source.accounts[index].State = state
}

// nextFeedEvent 读到下一个 eventType 事件为止（其他事件丢弃）
func nextFeedEvent(t *testing.T, events <-chan api.AdminEvent, eventType string, timeout time.Duration) api.AdminEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatal("事件流提前关闭")
			}
			if event.Type == eventType {
				return event
			}
		case <-deadline:
			t.Fatalf("%s 内没有收到 %s 事件", timeout, eventType)
		}
	}
}

// collectFeedEvents 在 duration 内读事件，返回各类型收到的事件
func collectFeedEvents(events <-chan api.AdminEvent, duration time.Duration) map[string][]api.AdminEvent {
	received := map[string][]api.AdminEvent{}
	deadline := time.After(duration)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return received
			}
			received[event.Type] = append(received[event.Type], event)
		case <-deadline:
			return received
		}
	}
}

// openFeedTestEvents 打开一个管理页事件流并读完初始的 status、models、accounts、cooldowns
func openFeedTestEvents(t *testing.T, ctx context.Context, requests *requestRegistry, source adminEventSource) <-chan api.AdminEvent {
	t.Helper()
	events, err := openAdminEvents(ctx, ctx, requests, source)
	if err != nil {
		t.Fatal(err)
	}
	nextFeedEvent(t, events, "cooldowns", 5*time.Second)
	return events
}

// requestCycle 发一个请求从排队到结束的全部事件
func requestCycle(requests *requestRegistry, id string, accountID string) {
	requests.start(context.Background(), aistudio.GenerateRequest{ID: id, Model: testRuntimeModel}, func() {})
	requests.markRunning(id, accountID, accountID)
	requests.markChannel(id, string(aistudio.ChannelPlayground))
	requests.finish(id, "completed", nil)
}

// TestAdminFeedRequestEventsMark 发请求事件的函数都经 publishLocked 标记集中推送：排队只标记状态，开始运行、选定通道、补充池、改用其他模型
// （markModelFallback）再标记账户列表，结束再标记冷却列表；步骤变化等即时推送的状态让下一次构建的状态照常发布，集中推送自己的状态通知不标记
func TestAdminFeedRequestEventsMark(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := newRequestRegistry(ctx)
	feed := requests.adminFeed()
	marked := func() adminFeedMask {
		var mask adminFeedMask
		for kind := range adminFeedKindCount {
			if feed.dirty[kind].Swap(0) != 0 {
				mask |= 1 << kind
			}
		}
		return mask
	}
	marked()
	cases := []struct {
		name string
		run  func()
		want adminFeedMask
	}{
		{"start", func() {
			requests.start(context.Background(), aistudio.GenerateRequest{ID: "r1", Model: testRuntimeModel}, func() {})
		}, feedStatus},
		{"markRunning", func() { requests.markRunning("r1", "a@example.com", "a@example.com") }, feedStatus | feedAccounts},
		{"markChannel", func() { requests.markChannel("r1", string(aistudio.ChannelBuild)) }, feedStatus | feedAccounts},
		{"markExtra", func() { requests.markExtra("r1", true) }, feedStatus | feedAccounts},
		{"markModelFallback", func() { requests.markModelFallback("r1", testRuntimeModel, "other-model") }, feedStatus | feedAccounts},
		{"finish", func() { requests.finish("r1", "failed", errors.New("x")) }, feedLists | feedStatus},
		{"即时推送的状态", func() { requests.publish(api.AdminEvent{Type: "status", Data: api.AdminStatus{State: "RUNNING"}}) }, feedStatus},
		{"集中推送的状态通知", func() { requests.publish(api.AdminEvent{Type: "status", Seq: 7, Data: api.AdminStatus{}}) }, 0},
		{"日志", func() { requests.log("service", "INFO", "x") }, 0},
	}
	for _, test := range cases {
		feed.forceStatus.Store(false)
		test.run()
		if got := marked(); got != test.want {
			t.Fatalf("%s 标记 = %03b，期望 %03b", test.name, got, test.want)
		}
		if force := feed.forceStatus.Load(); force != (test.name == "即时推送的状态") {
			t.Fatalf("%s 之后 forceStatus = %t", test.name, force)
		}
	}
	// 没有管理页连接时只记标记，不唤醒、不构建
	if feed.running || feed.stats.builds[adminFeedListLane].Load() != 0 {
		t.Fatal("没有连接时不应启动推送协程或构建")
	}
}

// TestAdminFeedNoConnectionNoBuild 没有管理页连接时不构建：从没连接过时连推送都不创建；连接断开后推送协程退出、写一行统计，
// 之后的请求事件与即时推送只记标记
func TestAdminFeedNoConnectionNoBuild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	requests := newRequestRegistry(ctx)
	for index := range 20 {
		requestCycle(requests, fmt.Sprintf("idle-%d", index), "a@example.com")
	}
	requests.noteAdminFeed(feedLists | feedStatus)
	if requests.feed.Load() != nil {
		t.Fatal("从没有管理页连接时不应创建集中推送")
	}

	source := newFeedTestSource(2)
	connCtx, disconnect := context.WithCancel(ctx)
	openFeedTestEvents(t, connCtx, requests, source)
	feed := requests.adminFeed()
	requestCycle(requests, "with-page", "a@example.com")
	if !waitUntil(3*time.Second, func() bool { return feed.stats.builds[adminFeedListLane].Load() >= 2 }) {
		t.Fatal("有连接时请求事件后应构建")
	}
	disconnect()
	if !waitUntil(3*time.Second, func() bool {
		feed.mu.Lock()
		defer feed.mu.Unlock()
		return !feed.running && feed.conns.Load() == 0
	}) {
		t.Fatal("最后一个连接断开后推送协程应退出")
	}
	// 退出前写统计、放掉编码好的字节（在 running 清除之后）
	if !waitUntil(3*time.Second, func() bool { return hasLogContaining(requests, "管理页推送 | 时长=", "| 连接=1 |") }) {
		t.Fatalf("推送协程退出时应写一行统计：%v", serviceLogMessages(requests))
	}
	if !waitUntil(3*time.Second, func() bool {
		feed.buildMu.Lock()
		defer feed.buildMu.Unlock()
		return feed.current[adminFeedAccounts].Load().encoded == nil
	}) {
		t.Fatal("没有连接之后应放掉编码好的字节")
	}
	statusCalls, accountCalls, cooldownCalls := source.statusCalls.Load(), source.accountCalls.Load(), source.cooldownCalls.Load()
	for index := range 20 {
		requestCycle(requests, fmt.Sprintf("after-%d", index), "a@example.com")
	}
	requests.noteAdminFeed(feedLists | feedStatus)
	time.Sleep(300 * time.Millisecond)
	if source.statusCalls.Load() != statusCalls || source.accountCalls.Load() != accountCalls || source.cooldownCalls.Load() != cooldownCalls {
		t.Fatalf("没有连接时不应构建：状态 %d→%d 账户 %d→%d 冷却 %d→%d", statusCalls, source.statusCalls.Load(),
			accountCalls, source.accountCalls.Load(), cooldownCalls, source.cooldownCalls.Load())
	}
	if feed.dirty[adminFeedAccounts].Load() == 0 {
		t.Fatal("没有连接时应记下标记，下一个连接建立时先构建")
	}
}

// TestAdminFeedSharedBuildAndEncode 三个管理页连接共用同一次构建与同一份编码：初始账户列表与变化后的新版本，每个版本只构建、
// 编码一次，三个连接写出的是同一份字节
func TestAdminFeedSharedBuildAndEncode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	requests := newRequestRegistry(ctx)
	feed := requests.adminFeed()
	// 不做补充构建，计数只含变化触发的那一次
	feed.timing.recheck = time.Hour
	source := newFeedTestSource(3)
	var streams []<-chan api.AdminEvent
	for range 3 {
		events, err := openAdminEvents(ctx, ctx, requests, source)
		if err != nil {
			t.Fatal(err)
		}
		streams = append(streams, events)
	}
	sameBytes := func(events []api.AdminEvent) {
		t.Helper()
		for _, event := range events {
			if len(event.Encoded) == 0 || event.Seq != events[0].Seq || &event.Encoded[0] != &events[0].Encoded[0] {
				t.Fatalf("各连接应发出同一个版本的同一份字节：seq %d / %d", event.Seq, events[0].Seq)
			}
			var decoded struct {
				Type string `json:"type"`
				Seq  uint64 `json:"seq"`
			}
			if err := json.Unmarshal(event.Encoded, &decoded); err != nil || decoded.Type != "accounts" || decoded.Seq != event.Seq {
				t.Fatalf("预先编码的事件 = %s err=%v", event.Encoded, err)
			}
		}
	}
	initial := make([]api.AdminEvent, 0, 3)
	for _, events := range streams {
		initial = append(initial, nextFeedEvent(t, events, "accounts", 5*time.Second))
		nextFeedEvent(t, events, "cooldowns", 5*time.Second)
	}
	sameBytes(initial)
	if calls := source.accountCalls.Load(); calls != 1 {
		t.Fatalf("三个连接的初始账户列表应只构建一次，构建了 %d 次", calls)
	}
	// 一个账户开始忙碌：三个连接各收到一份新版本，构建、编码各一次
	time.Sleep(feed.timing.attachFresh)
	accountCalls, encodes := source.accountCalls.Load(), feed.stats.encodes.Load()
	source.setState(0, "busy")
	requests.start(ctx, aistudio.GenerateRequest{ID: "shared", Model: testRuntimeModel}, func() {})
	requests.markRunning("shared", source.accounts[0].ID, source.accounts[0].ID)
	changed := make([]api.AdminEvent, 0, 3)
	for _, events := range streams {
		event := nextFeedEvent(t, events, "accounts", 5*time.Second)
		if event.Seq <= initial[0].Seq {
			t.Fatalf("新版本 seq %d 应大于初始的 %d", event.Seq, initial[0].Seq)
		}
		if list := event.Data.(map[string]any)["accounts"].([]api.AdminAccount); list[0].State != "busy" {
			t.Fatalf("新版本的账户状态 = %s", list[0].State)
		}
		changed = append(changed, event)
	}
	sameBytes(changed)
	if got := source.accountCalls.Load() - accountCalls; got != 1 {
		t.Fatalf("三个连接的一次变化应只构建一次账户列表，构建了 %d 次", got)
	}
	if got := feed.stats.encodes.Load() - encodes; got != 1 {
		t.Fatalf("三个连接的一次变化应只编码一次，编码了 %d 次", got)
	}
}

// TestAdminFeedStalledWriterGetsLatest 写出协程卡住（慢链路上正在写一份大快照）期间连续发布 10 个版本：放开后收到的下一份账户列表就是
// 最新版本（增量连接上是从卡住前发出的版本直接到最新版本的一份增量），中间的旧版本不再补发；状态同样直接收到最新的一份。统计只计
// 交给写出协程的份数（等待期间改取过的版本不算）。原先输出通道容量 1、快照在等写出协程接收之前就定下，放开后先收到卡住后第 1、2 个
// 版本，第三份才是最新，页面稳态落后约两个写出周期
func TestAdminFeedStalledWriterGetsLatest(t *testing.T) {
	for _, delta := range []bool{false, true} {
		t.Run(fmt.Sprintf("delta=%v", delta), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			requests := newRequestRegistry(ctx)
			feed := requests.adminFeed()
			// 推送协程只在启动时构建一次状态，之后的版本都由测试发布
			feed.timing.debounce, feed.timing.listInterval, feed.timing.statusInterval = time.Hour, time.Hour, time.Hour
			feed.timing.recheck, feed.timing.idle = time.Hour, time.Hour
			source := newFeedTestSource(3)
			source.mutate = true
			connCtx := ctx
			if delta {
				connCtx = api.WithAdminEventsDelta(ctx)
			}
			events, err := openAdminEvents(connCtx, ctx, requests, source)
			if err != nil {
				t.Fatal(err)
			}
			// handed 为收到的集中推送事件数（带 seq 的）：推送协程启动时构建的状态可能在连接激活之前发布，订阅队列把它并进初始的那份状态，
			// 所以初始事件里也要数
			handed := 0
			count := func(received ...api.AdminEvent) {
				for _, event := range received {
					if event.Seq != 0 {
						handed++
					}
				}
			}
			var initial api.AdminEvent
			deadline := time.After(5 * time.Second)
			for cooldowns := false; initial.Type == "" || !cooldowns; {
				select {
				case event := <-events:
					count(event)
					switch event.Type {
					case "accounts":
						initial = event
					case "cooldowns":
						cooldowns = true
					}
				case <-deadline:
					t.Fatal("5 秒内没有收到初始的账户列表与冷却列表")
				}
			}
			if !waitUntil(3*time.Second, func() bool { return feed.stats.builds[adminFeedStatusLane].Load() > 0 }) {
				t.Fatal("推送协程启动时应构建一次状态")
			}
			for _, list := range collectFeedEvents(events, 200*time.Millisecond) {
				count(list...)
			}
			// 写出卡住：不再读事件流，其间发布 10 个账户列表版本与 10 个状态版本（每个版本内容都不同）
			for round := range 10 {
				source.mu.Lock()
				source.status.ActiveRequests = round + 1
				source.mu.Unlock()
				feed.buildMu.Lock()
				err := feed.buildLocked(feedAccounts | feedStatus)
				feed.buildMu.Unlock()
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(20 * time.Millisecond)
			}
			// 转发协程按新版本通知改取最新版本（不等写出协程），放开之前给它一点时间
			time.Sleep(100 * time.Millisecond)
			latest, latestStatus := feed.current[adminFeedAccounts].Load().seq, feed.current[adminFeedStatus].Load().seq
			received := collectFeedEvents(events, 500*time.Millisecond)
			lists := append(received["accounts"], received["accounts_delta"]...)
			var seqs []uint64
			for _, event := range lists {
				seqs = append(seqs, event.Seq-initial.Seq)
			}
			if len(lists) != 1 || lists[0].Seq != latest {
				t.Fatalf("放开后应只收到一份账户列表、就是最新版本（相对卡住前 +%d），收到 %v", latest-initial.Seq, seqs)
			}
			if delta {
				if data, ok := lists[0].Data.(api.AdminAccountsDelta); lists[0].Type != "accounts_delta" || !ok || data.Base != initial.Seq {
					t.Fatalf("增量连接应收到从卡住前发出的版本到最新版本的一份增量：%s %+v", lists[0].Type, lists[0].Data)
				}
			} else if lists[0].Type != "accounts" {
				t.Fatalf("旧页面应收到整份：%s", lists[0].Type)
			}
			statuses := received["status"]
			if len(statuses) != 1 || statuses[0].Seq != latestStatus || statuses[0].Data.(api.AdminStatus).ActiveRequests != 10 {
				t.Fatalf("放开后应只收到最新的一份状态（版本 %d）：%+v", latestStatus, statuses)
			}
			for _, list := range received {
				count(list...)
			}
			if got := feed.stats.sent.Load() + feed.stats.deltaSent.Load(); got != int64(handed) {
				t.Fatalf("统计应只计交给写出协程的 %d 份，计了 %d 份", handed, got)
			}
		})
	}
}

// TestAdminFeedChangeOnlyAtMostOncePerSecond 列表没有变化时请求事件再多也不推送；每次构建都有变化时最多每秒推送一次。
// 在 synctest 气泡里按假时钟走：推送协程从上次构建的时刻起每 adminFeedStatusCacheWait（1.05s）构建一次，测试在同一假时刻收到并记下，
// 两份账户列表正好相隔 1.05s，间隔下限由 900ms 收紧为它。原先按墙钟计，测试收到一份账户列表之后、记下收到时刻之前停顿多久，
// 下一份的间隔就少多久（350ms 的停顿只剩约 700ms，1s 的停顿只剩约 50ms），CI 上会偶发失败
func TestAdminFeedChangeOnlyAtMostOncePerSecond(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		requests := newRequestRegistry(ctx)
		feed := requests.adminFeed()
		source := newFeedTestSource(3)
		events := openFeedTestEvents(t, ctx, requests, source)
		load := func(duration time.Duration) {
			stop := time.After(duration)
			for index := 0; ; index++ {
				select {
				case <-stop:
					return
				default:
				}
				requestCycle(requests, fmt.Sprintf("load-%d", index), source.accounts[0].ID)
				time.Sleep(20 * time.Millisecond)
			}
		}
		builds := feed.stats.builds[adminFeedListLane].Load()
		go load(1500 * time.Millisecond)
		received := collectFeedEvents(events, 1700*time.Millisecond)
		if len(received["accounts"]) != 0 || len(received["cooldowns"]) != 0 {
			t.Fatalf("列表没有变化时不应推送：账户 %d 份，冷却 %d 份", len(received["accounts"]), len(received["cooldowns"]))
		}
		if feed.stats.builds[adminFeedListLane].Load() == builds {
			t.Fatal("有请求事件时应构建（只是没有变化不推送）")
		}

		source.mu.Lock()
		source.mutate = true
		source.mu.Unlock()
		go load(3200 * time.Millisecond)
		var arrivals []time.Time
		deadline := time.After(3500 * time.Millisecond)
		for done := false; !done; {
			select {
			case event := <-events:
				if event.Type == "accounts" {
					arrivals = append(arrivals, time.Now())
				}
			case <-deadline:
				done = true
			}
		}
		if len(arrivals) < 2 || len(arrivals) > 4 {
			t.Fatalf("3.5 秒内每次构建都有变化时应推送 2～4 份账户列表，收到 %d 份", len(arrivals))
		}
		for index := 1; index < len(arrivals); index++ {
			if gap := arrivals[index].Sub(arrivals[index-1]); gap < adminFeedStatusCacheWait {
				t.Fatalf("两份账户列表相隔 %s，期望最多每秒一份（列表两次构建至少相隔 %s）", gap, adminFeedStatusCacheWait)
			}
		}
	})
}

// feedBusyPool 造 count 个在内存里的就绪账户（不写盘），模型目录只有 testRuntimeModel
func feedBusyPool(t *testing.T, count int) (*aistudio.AccountPool, []*aistudio.Account) {
	t.Helper()
	accounts := make([]*aistudio.Account, 0, count)
	for index := range count {
		id := fmt.Sprintf("busy-%03d@example.com", index)
		accounts = append(accounts, &aistudio.Account{ID: id, Config: aistudio.DefaultAccountConfig(id), State: aistudio.AccountReady})
	}
	pool := aistudio.NewAccountPool(accounts, 2)
	for _, account := range accounts {
		if err := pool.SetCatalog(account.ID, aistudio.BenefitTierFree, []aistudio.Model{{
			ID: testRuntimeModel, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	return pool, accounts
}

// accountStateIn 返回账户列表事件里账户的状态
func accountStateIn(event api.AdminEvent, accountID string) string {
	list, _ := event.Data.(map[string]any)["accounts"].([]api.AdminAccount)
	for _, account := range list {
		if account.ID == accountID {
			return account.State
		}
	}
	return ""
}

// TestAdminFeedBusyToIdleWithinTwoSeconds 账户多于 200 个时账户池的 Status() 缓存 1 秒，释放租约不刷新缓存：请求结束后的第一次构建
// 用到释放之前刚重建的缓存（还是忙碌）时，补充构建在缓存过期后再建一次，低负载下账户由忙碌变就绪在约 2 秒内推到管理页。
// 在 synctest 气泡里按假时钟走：开始请求后 1.05s 的构建显示忙碌并排下 2.1s 的补充构建（它重建了状态缓存，到 3.1s 过期），测试在 2.55s
// 释放租约，释放后第一次按节拍的构建在 2.1s+1.05s=3.15s，缓存已过期，直接显示就绪：用时正好 600ms，上限由 2.2s 收紧为这个值
// （这样排下的时刻不经过“用到释放之前的缓存”那条路径，按墙钟走时也一样）。原先按墙钟计，推送协程在释放之前的构建里停顿时，
// 停顿计入构建耗时，两次构建的间隔按 10 倍耗时加长（350ms 的停顿拉到 3.5s），释放后 3 秒多才显示就绪，CI 上会偶发失败
func TestAdminFeedBusyToIdleWithinTwoSeconds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		pool, accounts := feedBusyPool(t, 210)
		requests := newRequestRegistry(ctx)
		workers := newAccountWorkerManager(pool, accounts, requests, "", "", time.Minute, 1, 1, 1, false)
		t.Cleanup(func() { _ = workers.Close() })
		service := &trackedService{lifecycle: ctx, pool: pool, requests: requests, workers: workers, forbidden: newForbiddenTracker(), quota: newQuotaSharing("", requests)}
		admin := &runtimeAdmin{lifecycle: ctx, pool: pool, service: service, requests: requests, workers: workers}
		events := openFeedTestEvents(t, ctx, requests, admin)
		target := accounts[7].ID
		lease, _, err := pool.TryAcquireFor(ctx, aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent", AllowedAccountIDs: []string{target}})
		if err != nil || lease == nil {
			t.Fatalf("取得租约: %v", err)
		}
		requests.start(ctx, aistudio.GenerateRequest{ID: "busy-idle", Model: testRuntimeModel}, func() {})
		requests.markRunning("busy-idle", target, target)
		busyAt := time.Now()
		for state := ""; state != string(aistudio.AccountBusy); {
			state = accountStateIn(nextFeedEvent(t, events, "accounts", 4*time.Second), target)
		}
		t.Logf("开始请求后 %s 显示忙碌", time.Since(busyAt).Round(time.Millisecond))
		// 等忙碌之后的补充构建做完（它重建的状态缓存到释放时还没过期，下面的 pool.Status() 读到的是这份缓存）
		time.Sleep(1500 * time.Millisecond)
		if got := len(pool.Status()); got <= 200 {
			t.Fatalf("测试前提：账户多于 200 个（%d）", got)
		}
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
		releasedAt := time.Now()
		requests.finish("busy-idle", "completed", nil)
		time.Sleep(300 * time.Millisecond)
		if version := requests.adminFeed().current[adminFeedAccounts].Load(); accountStateIn(version.notice(), target) == string(aistudio.AccountBusy) {
			t.Log("释放租约 300ms 后页面上仍是忙碌（释放之后还没有按节拍的构建），等下一次构建")
		}
		for state := ""; state != string(aistudio.AccountReady); {
			state = accountStateIn(nextFeedEvent(t, events, "accounts", 3*time.Second), target)
		}
		elapsed := time.Since(releasedAt)
		t.Logf("释放租约后 %s 显示就绪", elapsed.Round(time.Millisecond))
		// 假时钟下：忙碌在 1×adminFeedStatusCacheWait，释放在其后 1.5s，就绪在 3×adminFeedStatusCacheWait（补充构建之后一个间隔）
		if want := 2*adminFeedStatusCacheWait - 1500*time.Millisecond; elapsed != want {
			t.Fatalf("释放租约后 %s 显示就绪，期望正好 %s（释放后第一次按节拍的构建，约 2 秒内）", elapsed, want)
		}
	})
}

// feedLifecycleGeneration 为管理器测试的生成服务实例：真实的 runtimeAdmin 与 trackedService（启动、停止照常推送运行状态），
// Worker 启动返回 stub，目录用固定目录，不发上游请求；requests 为管理器的进程级登记表
func feedLifecycleGeneration(t *testing.T, parent context.Context, requests *requestRegistry, cfg config.Config, path string) *runtimeGeneration {
	t.Helper()
	pool, accounts := testAccountPool(t, "feed-life-a@example.com", "feed-life-b@example.com")
	workers := newAccountWorkerManager(pool, accounts, requests, "", "", time.Minute, 1, 1, 1, false)
	workers.launch = func(_ context.Context, accountID string, _ camoufoxnative.Options) (*aistudio.NativeWorker, error) {
		worker, _ := aistudio.NewStubWorker(accountID, 0)
		return worker, nil
	}
	lifecycle, cancel := context.WithCancel(parent)
	service := retireTestService(lifecycle, workers, pool, requests)
	service.catalog = firstWarmCatalog{}
	service.service = &rateUpstream{}
	service.timeout.Store(int64(time.Minute))
	admin := &runtimeAdmin{
		lifecycle: lifecycle, pool: pool, service: service, requests: requests, workers: workers, configPath: path, config: cfg,
	}
	service.setStatusPublisher(func() { admin.publishStatus(lifecycle) })
	return &runtimeGeneration{
		service: service, admin: admin, config: cfg, lifecycleCancel: cancel,
		closeRuntime: func() error {
			_, err := service.Stop()
			return errors.Join(err, workers.Close())
		},
	}
}

// within 在 timeout 内等 run 完成，超时按死锁失败
func within(t *testing.T, timeout time.Duration, name string, run func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- run() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	case <-time.After(timeout):
		t.Fatalf("%s 没有在 %s 内完成：管理页推送与管理器、生成服务的锁互相等待", name, timeout)
	}
}

// TestAdminFeedNoBuildUnderCallerLock 推送只置标记、不在调用方的协程里构建：runtimeManager 持有 manager.mu 写锁时（startService 调
// StartService / StopService 的情形）推送运行状态、账户列表、冷却列表与请求事件都立即返回。管理器没有经过 installGeneration，推送协程
// 按管理器自己的方法构建（要取 manager.mu 的读锁）：同步构建就会卡死。放开写锁后推送照常构建
func TestAdminFeedNoBuildUnderCallerLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	requests := newRequestRegistry(ctx)
	generation := feedLifecycleGeneration(t, ctx, requests, config.Default(), "")
	t.Cleanup(func() { _ = generation.Close() })
	manager := &runtimeManager{lifecycle: ctx, requests: requests, intent: &serviceIntent{}, current: generation}
	if manager.feedBuilder() != nil {
		t.Fatal("测试前提：没有经过 installGeneration")
	}
	events, err := manager.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	nextFeedEvent(t, events, "cooldowns", 5*time.Second)
	feed := requests.adminFeed()
	builds := feed.stats.builds[adminFeedListLane].Load()
	admin := generation.admin.(*runtimeAdmin)
	status, err := admin.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(feed.timing.listInterval)
	manager.mu.Lock()
	locked := true
	defer func() {
		if locked {
			manager.mu.Unlock()
		}
	}()
	within(t, 5*time.Second, "持有 manager.mu 写锁时推送", func() error {
		admin.publishRuntimeSnapshot(ctx, status)
		admin.service.publishModelAccessNow()
		admin.service.publishCooldownsNow()
		requestCycle(requests, "under-lock", "feed-life-a@example.com")
		return nil
	})
	// 推送协程这时在等 manager.mu 的读锁（回退的构建来源），放开后照常构建
	time.Sleep(200 * time.Millisecond)
	manager.mu.Unlock()
	locked = false
	if !waitUntil(5*time.Second, func() bool { return feed.stats.builds[adminFeedListLane].Load() > builds }) {
		t.Fatal("放开写锁后推送应照常构建")
	}
}

// TestAdminFeedServiceLifecycleNoDeadlock 管理页事件流开着时启动、再次启动（运行中）、保存需要重建服务的配置、重启、停止、再启动
// 都在期限内完成（startService 持有 manager.mu 写锁调 StartService / StopService，它们推送运行状态），每一步之后带版本号的读取
// （GET /api/accounts、/api/cooldowns）同样在期限内返回；之后推送按当前实例构建
func TestAdminFeedServiceLifecycleNoDeadlock(t *testing.T) {
	clearAppConfigEnv(t)
	useTempCatalogCacheDir(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), ".env")
	cfg := config.Default()
	if err := cfg.Save(path); err != nil {
		t.Fatal(err)
	}
	requests := newRequestRegistry(ctx)
	manager := &runtimeManager{
		lifecycle: ctx, configPath: path, activeManagement: cfg, requests: requests, apiKey: newAPIKeyHolder(cfg.ProxyAPIKey),
		intent: &serviceIntent{},
	}
	var built atomic.Int32
	manager.factory = func(_ context.Context, parent context.Context, loaded config.Config, registry *requestRegistry) (*runtimeGeneration, error) {
		built.Add(1)
		return feedLifecycleGeneration(t, parent, registry, loaded, path), nil
	}
	manager.installGeneration(feedLifecycleGeneration(t, ctx, requests, cfg, path))
	t.Cleanup(func() { _ = manager.Close() })
	events, err := manager.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var accountEvents atomic.Int64
	var lastAccounts atomic.Pointer[api.AdminEvent]
	go func() {
		for event := range events {
			if event.Type == "accounts" {
				accountEvents.Add(1)
				lastAccounts.Store(&event)
			}
		}
	}()
	const limit = 15 * time.Second
	// 每一步之后读取账户列表与冷却列表（GET 取集中推送为读取构建的版本，持 buildMu 构建、不取 manager.mu）：事件流开着，应带版本号
	read := func(step string) {
		t.Helper()
		within(t, limit, step+"之后读取", func() error {
			if _, seq, err := manager.AccountsVersioned(ctx); err != nil || seq == 0 {
				return fmt.Errorf("账户列表 seq=%d: %v", seq, err)
			}
			if _, seq, err := manager.CooldownsVersioned(ctx); err != nil || seq == 0 {
				return fmt.Errorf("冷却列表 seq=%d: %v", seq, err)
			}
			return nil
		})
	}
	read("打开事件流")
	within(t, limit, "启动", func() error { _, err := manager.StartService(ctx); return err })
	read("启动")
	within(t, limit, "再次启动（运行中）", func() error { _, err := manager.StartService(ctx); return err })
	within(t, limit, "保存需要重建服务的配置", func() error {
		// 默认代理决定运行时的装配方式，改了要重建生成服务（测试的实例不按它发请求）
		value := runtimeConfigDTO(cfg)
		value.Proxy = "http://proxy.example.com:8080"
		updated, err := manager.UpdateRuntimeConfig(ctx, value)
		if err == nil && !updated.ServiceRestartRequired {
			err = errors.New("测试前提：改默认代理要重建生成服务")
		}
		return err
	})
	read("保存需要重建服务的配置")
	within(t, limit, "重启（应用配置）", func() error { _, err := manager.RestartService(ctx); return err })
	read("重启")
	within(t, limit, "停止", func() error { _, err := manager.StopService(ctx); return err })
	read("停止")
	within(t, limit, "再启动", func() error { _, err := manager.StartService(ctx); return err })
	read("再启动")
	if state := manager.generation().service.State(); state != "RUNNING" {
		t.Fatalf("最后应在运行，状态 %s", state)
	}
	// 启动、重启、停止后再启动各换一次实例（startService 先在 manager.mu 写锁内对已停止的旧实例调 StopService）
	if got := built.Load(); got != 3 {
		t.Fatalf("应重建 3 次生成服务实例，实际 %d 次", got)
	}
	// 推送按当前实例构建：租约取自当前实例的账户池，管理页看到忙碌
	current := manager.generation().admin.(*runtimeAdmin)
	if manager.feedBuilder() != adminFeedBuilder(current) {
		t.Fatal("集中推送应按 installGeneration 换上的当前实例构建")
	}
	lease, _, err := current.pool.TryAcquireFor(ctx, aistudio.AccountSelection{
		ModelID: testRuntimeModel, Method: "generateContent", AllowedAccountIDs: []string{"feed-life-b@example.com"},
	})
	if err != nil || lease == nil {
		t.Fatalf("取得租约: %v", err)
	}
	defer lease.Release()
	requests.start(ctx, aistudio.GenerateRequest{ID: "after-restart", Model: testRuntimeModel}, func() {})
	requests.markRunning("after-restart", "feed-life-b@example.com", "feed-life-b@example.com")
	if !waitUntil(5*time.Second, func() bool {
		event := lastAccounts.Load()
		return event != nil && accountStateIn(*event, "feed-life-b@example.com") == string(aistudio.AccountBusy)
	}) {
		t.Fatalf("重建之后管理页应看到当前实例账户的忙碌（收到 %d 份账户列表）", accountEvents.Load())
	}
}

// TestAdminFeedExplicitStatusForcesRebuild 步骤变化等即时推送的状态之后，集中推送下一次构建的状态即使与自己上一个版本相同也发布：
// 页面上一份是即时推送的那份，内容不同就要发出（否则步骤结束后页面一直停在步骤上）
func TestAdminFeedExplicitStatusForcesRebuild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	requests := newRequestRegistry(ctx)
	source := newFeedTestSource(1)
	events := openFeedTestEvents(t, ctx, requests, source)
	feed := requests.adminFeed()
	requests.noteAdminFeed(feedStatus)
	if !waitUntil(3*time.Second, func() bool { return feed.current[adminFeedStatus].Load() != nil }) {
		t.Fatal("应构建一份状态")
	}
	collectFeedEvents(events, 300*time.Millisecond)
	stepping := api.AdminStatus{State: "RUNNING", Running: true, Transition: stepCloseWorkers, Time: time.Now()}
	requests.publish(api.AdminEvent{Type: "status", Data: stepping})
	received := collectFeedEvents(events, 1500*time.Millisecond)["status"]
	var transitions []string
	for _, event := range received {
		transitions = append(transitions, event.Data.(api.AdminStatus).Transition)
	}
	if !slices.Equal(transitions, []string{stepCloseWorkers, ""}) {
		t.Fatalf("即时推送步骤之后的状态 = %q，期望先是步骤、再是集中推送重新构建的没有步骤的状态", transitions)
	}
}

// TestAdminFeedAttachStatusBaseline 新连接的初始状态不经集中推送：状态有没有事件的变化（这里改坏号数）时新连接连上，初始状态与集中
// 推送上一次发布的不同；之后状态又变回上一次发布的内容、来了请求事件，新连接也要收到（集中推送只与自己上一次发布的比较，原先判定
// 没变、不发布，新连接一直停在初始那份）。连上之前的连接同样收到连上时的状态
func TestAdminFeedAttachStatusBaseline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	requests := newRequestRegistry(ctx)
	source := newFeedTestSource(2)
	setBad := func(value int) {
		source.mu.Lock()
		defer source.mu.Unlock()
		source.status.BadAccounts = value
	}
	// shown 读事件流一段时间，返回最后一份状态的坏号数（没有状态时为 fallback）与收到的份数
	shown := func(events <-chan api.AdminEvent, duration time.Duration, fallback int) (int, int) {
		statuses := collectFeedEvents(events, duration)["status"]
		for _, event := range statuses {
			fallback = event.Data.(api.AdminStatus).BadAccounts
		}
		return fallback, len(statuses)
	}
	setBad(3)
	first := openFeedTestEvents(t, ctx, requests, source)
	feed := requests.adminFeed()
	requestCycle(requests, "baseline-first", source.accounts[0].ID)
	if !waitUntil(3*time.Second, func() bool {
		version := feed.current[adminFeedStatus].Load()
		return version != nil && version.data.(api.AdminStatus).BadAccounts == 3
	}) {
		t.Fatal("请求事件之后应构建并发布状态")
	}
	// 第一个连接的初始状态已经是 3（与发布的相同，按内容去重不再发出）
	if value, _ := shown(first, 300*time.Millisecond, 3); value != 3 {
		t.Fatalf("第一个连接的状态 = %d，期望 3", value)
	}
	// 没有事件的变化之后第二个连接连上：初始状态是变化之后的
	setBad(2)
	second, err := openAdminEvents(ctx, ctx, requests, source)
	if err != nil {
		t.Fatal(err)
	}
	initial := -1
	for done := false; !done; {
		select {
		case event, ok := <-second:
			if !ok {
				t.Fatal("事件流提前关闭")
			}
			switch event.Type {
			case "status":
				initial = event.Data.(api.AdminStatus).BadAccounts
			case "cooldowns":
				done = true
			}
		case <-time.After(5 * time.Second):
			t.Fatal("5 秒内没有收到第二个连接的初始事件")
		}
	}
	if initial != 2 {
		t.Fatalf("第二个连接的初始状态 = %d，期望 2", initial)
	}
	if value, _ := shown(first, 500*time.Millisecond, 3); value != 2 {
		t.Fatalf("第二个连接连上之后，第一个连接的状态 = %d，期望 2", value)
	}
	// 变回上一次发布过的内容，再来一个请求事件：两个连接都要显示 3
	setBad(3)
	requestCycle(requests, "baseline-back", source.accounts[0].ID)
	if value, count := shown(second, 1500*time.Millisecond, initial); value != 3 {
		t.Fatalf("第二个连接收到 %d 份状态，显示 %d，期望 3（停在初始那份）", count, value)
	}
	if value, _ := shown(first, 300*time.Millisecond, 2); value != 3 {
		t.Fatalf("第一个连接的状态 = %d，期望 3", value)
	}
}

// TestStatusDedupeOrdering 状态去重按生成时刻排序：比已发出的更旧的不发（集中推送构建的状态与即时推送的状态交错时晚到的旧快照），
// 内容相同只记下较新的时刻；没有生成时刻（测试替身）的不比较先后
func TestStatusDedupeOrdering(t *testing.T) {
	var dedupe statusDedupe
	base := time.Now()
	status := func(transition string, at time.Time) api.AdminEvent {
		return api.AdminEvent{Type: "status", Data: api.AdminStatus{State: "RUNNING", Transition: transition, Time: at}}
	}
	if !dedupe.fresh(status("", base)) {
		t.Fatal("第一份应发出")
	}
	if !dedupe.fresh(status(stepCloseWorkers, base.Add(2*time.Second))) {
		t.Fatal("内容变化的新状态应发出")
	}
	if dedupe.fresh(status("", base.Add(time.Second))) {
		t.Fatal("比已发出的更旧的状态不应发出")
	}
	if dedupe.fresh(status(stepCloseWorkers, base.Add(3*time.Second))) || !dedupe.at.Equal(base.Add(3*time.Second)) {
		t.Fatal("内容相同的不发，但记下较新的生成时刻")
	}
	if !dedupe.fresh(status("", time.Time{})) {
		t.Fatal("没有生成时刻的状态不比较先后")
	}
	// 订阅队列合并状态时保留生成时刻较新的那份
	subscriber := newEventSubscriber(context.Background())
	subscriber.enqueueLocked(status(stepCloseWorkers, base.Add(2*time.Second)))
	subscriber.enqueueLocked(status("", base.Add(time.Second)))
	if len(subscriber.pending) != 1 || subscriber.pending[0].Data.(api.AdminStatus).Transition != stepCloseWorkers {
		t.Fatalf("旧状态不应覆盖队列里较新的状态：%+v", subscriber.pending)
	}
	subscriber.enqueueLocked(status("", base.Add(4*time.Second)))
	if len(subscriber.pending) != 1 || subscriber.pending[0].Data.(api.AdminStatus).Transition != "" {
		t.Fatalf("较新的状态应替换队列里的：%+v", subscriber.pending)
	}
}

// TestAdminFeedIdleRefresh 有连接时兜底构建：没有事件的变化（冷却到期等）在兜底周期内推到页面
func TestAdminFeedIdleRefresh(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	requests := newRequestRegistry(ctx)
	feed := requests.adminFeed()
	feed.timing.idle = 300 * time.Millisecond
	source := newFeedTestSource(2)
	events := openFeedTestEvents(t, ctx, requests, source)
	source.setState(1, "cooldown")
	if state := accountStateIn(nextFeedEvent(t, events, "accounts", 3*time.Second), source.accounts[1].ID); state != "cooldown" {
		t.Fatalf("兜底构建推送的账户状态 = %s", state)
	}
}

// TestAdminFeedReadsDoNotDelayPushes 外部程序以快于列表间隔的频率（每 0.4 秒）读一份列表时，另一份列表照常按节拍推送：有标记的变化
// 约 1 秒内、没有标记的变化（冷却到期一类）在兜底构建时推到页面。读取（GET 经 versioned）触发的构建不计入节拍，不推后推送协程的标记、
// 补充构建与兜底；原先读取一份列表也把整组的上次构建时刻推后，读取不停时另一份列表的变化一直推不出去
func TestAdminFeedReadsDoNotDelayPushes(t *testing.T) {
	for _, read := range []adminFeedKind{adminFeedAccounts, adminFeedCooldowns} {
		t.Run("读"+adminFeedEventTypes[read], func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			requests := newRequestRegistry(ctx)
			feed := requests.adminFeed()
			// 兜底构建改短：没有标记的变化也在测试的期限内推出（读取的间隔仍短于它与列表间隔）
			feed.timing.idle = 1500 * time.Millisecond
			source := newFeedTestSource(3)
			events := openFeedTestEvents(t, ctx, requests, source)
			get := func() error {
				var seq uint64
				var err error
				if read == adminFeedAccounts {
					_, seq, err = adminAccountsVersioned(ctx, requests, source.Accounts)
				} else {
					_, seq, err = adminCooldownsVersioned(ctx, requests, source.Cooldowns)
				}
				if err == nil && seq == 0 {
					err = errors.New("有管理页连接时读取应带版本号")
				}
				return err
			}
			// 读取触发的构建不改这一组按节拍的构建时刻（其间推送协程恰好按节拍构建过时重来）
			for attempt := 0; ; attempt++ {
				feed.buildMu.Lock()
				paced, builds := feed.lastBuild[adminFeedListLane], feed.stats.builds[adminFeedListLane].Load()
				feed.buildMu.Unlock()
				if err := get(); err != nil {
					t.Fatal(err)
				}
				feed.buildMu.Lock()
				unchanged := feed.lastBuild[adminFeedListLane].Equal(paced)
				alone := feed.stats.builds[adminFeedListLane].Load() == builds+1
				feed.buildMu.Unlock()
				if alone {
					if !unchanged {
						t.Fatal("读取触发的构建不应计入节拍")
					}
					break
				}
				if attempt >= 3 {
					t.Fatal("测试前提：读取期间推送协程不应一直在构建列表")
				}
			}
			stop := make(chan struct{})
			reads := make(chan int, 1)
			go func() {
				count := 0
				defer func() { reads <- count }()
				ticker := time.NewTicker(400 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-stop:
						return
					case <-ctx.Done():
						return
					case <-ticker.C:
					}
					if err := get(); err != nil {
						if ctx.Err() == nil {
							t.Errorf("读取: %v", err)
						}
						return
					}
					count++
				}
			}()
			stopped := false
			stopReads := func() int {
				if !stopped {
					stopped = true
					close(stop)
				}
				return <-reads
			}
			defer func() {
				if !stopped {
					stopReads()
				}
			}()
			// 读取先跑一阵，再改另一份列表
			collectFeedEvents(events, 1200*time.Millisecond)
			other := adminFeedCooldowns
			if read == adminFeedCooldowns {
				other = adminFeedAccounts
			}
			change := func(round int) {
				source.mu.Lock()
				defer source.mu.Unlock()
				if other == adminFeedAccounts {
					source.accounts[1].Message = fmt.Sprintf("round-%d", round)
					return
				}
				source.cooldowns = append(source.cooldowns, api.AdminCooldown{
					AccountID: source.accounts[0].ID, AccountLabel: source.accounts[0].ID, Channel: "playground",
					ModelID: fmt.Sprintf("model-%d", round), Until: feedScenarioUntil,
				})
			}
			arrive := func(name string, limit time.Duration) {
				t.Helper()
				started := time.Now()
				nextFeedEvent(t, events, adminFeedEventTypes[other], limit)
				t.Logf("%s：%s 推到页面", name, time.Since(started).Round(time.Millisecond))
			}
			change(1)
			requests.noteAdminFeed(1 << other)
			arrive("有标记的变化", 2*time.Second)
			change(2)
			arrive("没有标记的变化（兜底构建）", 3*time.Second)
			if count := stopReads(); count < 4 {
				t.Fatalf("测试前提：期间应一直在读取，只读了 %d 次", count)
			}
		})
	}
}

// TestAdminFeedIntervalScales 构建变慢时间隔按 10 倍构建耗时加长，最长 maxInterval；兜底与补充构建也按间隔
func TestAdminFeedIntervalScales(t *testing.T) {
	feed := newAdminFeed(nil)
	if got := feed.intervalLocked(adminFeedListLane); got != adminFeedStatusCacheWait || got < time.Second {
		t.Fatalf("默认列表间隔 = %s，期望不短于 1 秒（与账户池的状态缓存对齐）", got)
	}
	feed.buildCost[adminFeedListLane] = 300 * time.Millisecond
	if got := feed.intervalLocked(adminFeedListLane); got != 3*time.Second {
		t.Fatalf("构建 300ms 时列表间隔 = %s，期望 3s", got)
	}
	feed.buildCost[adminFeedListLane] = 2 * time.Second
	if got := feed.intervalLocked(adminFeedListLane); got != 5*time.Second {
		t.Fatalf("构建 2s 时列表间隔 = %s，期望上限 5s", got)
	}
	if got := feed.intervalLocked(adminFeedStatusLane); got != 100*time.Millisecond {
		t.Fatalf("状态间隔 = %s", got)
	}
	now := time.Now()
	feed.lastBuild = [adminFeedLaneCount]time.Time{now, now}
	feed.dirty[adminFeedAccounts].Store(feed.stamp(now))
	if due, kinds := feed.dueLocked(now); kinds != 0 || !due.Equal(now.Add(5*time.Second)) {
		t.Fatalf("变化标记要等间隔：due=%s kinds=%03b", due.Sub(now), kinds)
	}
	if _, kinds := feed.dueLocked(now.Add(5 * time.Second)); kinds != feedAccounts {
		t.Fatalf("间隔到了构建有标记的账户列表：kinds=%03b", kinds)
	}
	feed.dirty[adminFeedAccounts].Store(0)
	feed.recheckAt = now.Add(time.Second)
	if due, kinds := feed.dueLocked(now); kinds != 0 || !due.Equal(now.Add(5*time.Second)) {
		t.Fatalf("补充构建同样不早于间隔：due=%s kinds=%03b", due.Sub(now), kinds)
	}
	if _, kinds := feed.dueLocked(now.Add(30 * time.Second)); kinds != feedLists|feedStatus {
		t.Fatalf("兜底周期到了构建全部：kinds=%03b", kinds)
	}
}

// TestAdminAccountEqualCoversFields AdminAccount 的每个字段都参与比较：以后加字段忘了加进 adminAccountEqual 时这里失败（集中推送会漏推）
func TestAdminAccountEqualCoversFields(t *testing.T) {
	assertEqualCovers(t, reflect.TypeFor[api.AdminAccount](), func(left, right reflect.Value) bool {
		return adminAccountEqual(left.Addr().Interface().(*api.AdminAccount), right.Addr().Interface().(*api.AdminAccount))
	})
	value := false
	left := api.AdminAccount{ID: "a", Models: []string{"m"}, Authenticated: &value}
	other := false
	right := api.AdminAccount{ID: "a", Models: []string{"m"}, Authenticated: &other}
	if !adminAccountEqual(&left, &right) {
		t.Fatal("值相同（指针不同）的账户应相等")
	}
	if adminAccountsEqual(nil, []api.AdminAccount{}) {
		t.Fatal("nil 与空列表的 JSON 不同，不算相等")
	}
}

// TestAdminAuthRecordEqualCoversFields 账户的需要登录记录（AdminAccount.AuthRecord）逐字段参与比较：记录只改了次数、复核时间等
// 一个字段时集中推送照常发布新版本
func TestAdminAuthRecordEqualCoversFields(t *testing.T) {
	assertEqualCovers(t, reflect.TypeFor[api.AdminAuthRecord](), func(left, right reflect.Value) bool {
		return adminAuthRecordEqual(left.Addr().Interface().(*api.AdminAuthRecord), right.Addr().Interface().(*api.AdminAuthRecord))
	})
	at := time.Now()
	left := api.AdminAccount{ID: "a", AuthRecord: &api.AdminAuthRecord{Kind: "login", At: at, FirstAt: at}}
	right := api.AdminAccount{ID: "a", AuthRecord: &api.AdminAuthRecord{Kind: "login", At: at.UTC(), FirstAt: at.UTC()}}
	if !adminAccountEqual(&left, &right) {
		t.Fatal("值相同（指针不同、同一时刻）的需要登录记录应相等")
	}
	right.AuthRecord.Count = 2
	if adminAccountEqual(&left, &right) {
		t.Fatal("需要登录记录的次数不同时应不相等")
	}
	right.AuthRecord = nil
	if adminAccountEqual(&left, &right) {
		t.Fatal("一方没有需要登录记录时应不相等")
	}
}

// TestAdminCooldownEqualCoversFields AdminCooldown 的每个字段都参与比较
func TestAdminCooldownEqualCoversFields(t *testing.T) {
	assertEqualCovers(t, reflect.TypeFor[api.AdminCooldown](), func(left, right reflect.Value) bool {
		return adminCooldownEqual(left.Addr().Interface().(*api.AdminCooldown), right.Addr().Interface().(*api.AdminCooldown))
	})
	until := time.Now()
	left := []api.AdminCooldown{{AccountID: "a", Until: until}}
	right := []api.AdminCooldown{{AccountID: "a", Until: until.UTC()}}
	if !adminCooldownsEqual(left, right) {
		t.Fatal("同一时刻的恢复时间应相等")
	}
}

// assertEqualCovers 把结构体的每个字段依次设成非零值，断言比较函数认为与零值不同
func assertEqualCovers(t *testing.T, structType reflect.Type, equal func(left, right reflect.Value) bool) {
	t.Helper()
	for index := range structType.NumField() {
		field := structType.Field(index)
		left, right := reflect.New(structType).Elem(), reflect.New(structType).Elem()
		target := right.Field(index)
		switch target.Kind() {
		case reflect.String:
			target.SetString("x")
		case reflect.Bool:
			target.SetBool(true)
		case reflect.Int, reflect.Int64:
			target.SetInt(1)
		case reflect.Slice:
			target.Set(reflect.MakeSlice(target.Type(), 1, 1))
		case reflect.Pointer:
			target.Set(reflect.New(target.Type().Elem()))
		case reflect.Struct:
			if target.Type() != reflect.TypeFor[time.Time]() {
				t.Fatalf("字段 %s 的类型 %s 没有覆盖到", field.Name, target.Type())
			}
			target.Set(reflect.ValueOf(time.Unix(1, 0)))
		default:
			t.Fatalf("字段 %s 的类型 %s 没有覆盖到", field.Name, target.Type())
		}
		if equal(left, right) {
			t.Fatalf("字段 %s 不同时比较结果为相同：比较函数漏了这个字段", field.Name)
		}
	}
}

// legacyAdminCooldowns 为改写之前的冷却列表实现（逐个账户建两个 map），差分测试的参照
func legacyAdminCooldowns(statuses []aistudio.AccountStatus, now time.Time) []api.AdminCooldown {
	cooldowns := make([]api.AdminCooldown, 0)
	for _, account := range statuses {
		models := make(map[string]struct{}, len(account.Models))
		for _, modelID := range account.Models {
			models[modelID] = struct{}{}
		}
		effective := make(map[string]aistudio.CooldownState)
		if global, ok := account.Cooldowns["*"]; ok && global.Active(now) {
			for modelID := range models {
				effective[modelID] = global
			}
		}
		for key, cooldown := range account.Cooldowns {
			if key == "*" || !cooldown.Active(now) {
				continue
			}
			modelID, build := strings.CutPrefix(key, string(aistudio.ChannelBuild)+":")
			if _, ok := models[modelID]; !ok && !build {
				continue
			}
			if current, ok := effective[key]; !ok || cooldown.Until.After(current.Until) {
				effective[key] = cooldown
			}
		}
		modelIDs := make([]string, 0, len(effective))
		for modelID := range effective {
			modelIDs = append(modelIDs, modelID)
		}
		sort.Strings(modelIDs)
		for _, key := range modelIDs {
			cooldown := effective[key]
			channel := string(aistudio.ChannelPlayground)
			modelID, build := strings.CutPrefix(key, string(aistudio.ChannelBuild)+":")
			if build {
				channel = string(aistudio.ChannelBuild)
			}
			cooldowns = append(cooldowns, api.AdminCooldown{
				AccountID: account.ID, AccountLabel: account.Label, Channel: channel,
				ModelID: modelID, Until: cooldown.Until, Reason: cooldown.Reason, Verify: aistudio.VerifyCooldownKind(cooldown.Reason),
			})
		}
	}
	return cooldowns
}

// TestAdminCooldownsFromMatchesLegacy 冷却列表的快速实现与原实现逐条相同（含顺序）：随机造账户状态，覆盖全局冷却与模型自己的冷却
// 恢复时间较晚、较早、相同，Build 冷却，目录外的模型，已过期的，需要验证账号的原因，目录有重复或没有排序
func TestAdminCooldownsFromMatchesLegacy(t *testing.T) {
	now := time.Now()
	reasons := []string{"每日限额: x", "分钟限额", verifyRequiredPauseReason, modelVerifyRequiredReason, ""}
	for seed := int64(1); seed <= 40; seed++ {
		random := rand.New(rand.NewSource(seed))
		catalog := make([]string, 0, 30)
		for index := range 30 {
			catalog = append(catalog, fmt.Sprintf("model-%02d", index))
		}
		statuses := make([]aistudio.AccountStatus, 0, 250)
		for index := range 250 {
			id := fmt.Sprintf("acct-%03d@example.com", index)
			models := slices.Clone(catalog[:5+random.Intn(25)])
			switch random.Intn(10) {
			case 0:
				models = append(models, models[0])
				slices.Sort(models)
			case 1:
				random.Shuffle(len(models), func(i, j int) { models[i], models[j] = models[j], models[i] })
			case 2:
				models = nil
			}
			status := aistudio.AccountStatus{ID: id, Label: id, Models: models}
			if random.Intn(5) > 0 {
				cooldowns := map[string]aistudio.CooldownState{}
				until := func() time.Time {
					switch random.Intn(6) {
					case 0:
						return now.Add(-time.Minute)
					case 1:
						return time.Time{}
					default:
						return now.Add(time.Duration(1+random.Intn(3)) * time.Hour)
					}
				}
				reason := func() string { return reasons[random.Intn(len(reasons))] }
				if random.Intn(4) == 0 {
					cooldowns["*"] = aistudio.CooldownState{Until: until(), Reason: reason()}
				}
				for range random.Intn(6) {
					model := catalog[random.Intn(len(catalog))]
					if random.Intn(8) == 0 {
						model = "outside-catalog"
					}
					key := model
					if random.Intn(3) == 0 {
						key = string(aistudio.ChannelBuild) + ":" + model
					}
					state := aistudio.CooldownState{Until: until(), Reason: reason()}
					if global, ok := cooldowns["*"]; ok && random.Intn(3) == 0 {
						state.Until = global.Until
					}
					cooldowns[key] = state
				}
				status.Cooldowns = cooldowns
			}
			statuses = append(statuses, status)
		}
		want, got := legacyAdminCooldowns(statuses, now), adminCooldownsFrom(statuses, now)
		if !adminCooldownsEqual(want, got) {
			t.Fatalf("种子 %d：快速实现 %d 条，原实现 %d 条，不一致", seed, len(got), len(want))
		}
		wantJSON, _ := json.Marshal(want)
		gotJSON, _ := json.Marshal(got)
		if string(wantJSON) != string(gotJSON) {
			t.Fatalf("种子 %d：JSON 不一致", seed)
		}
	}
}
