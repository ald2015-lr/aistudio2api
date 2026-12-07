package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// ---------- 模拟页面：与 web/src/adminFeed.ts、App.vue 的处理规则逐条对应 ----------

const (
	feedPageAccounts  = 0
	feedPageCooldowns = 1
)

// feedPageKinds 为模拟页面两份列表对应的集中推送种类与名字
var (
	feedPageKinds = [2]adminFeedKind{adminFeedAccounts, adminFeedCooldowns}
	feedPageNames = [2]string{"accounts", "cooldowns"}
)

// feedPageList 为模拟页面上的一份列表：entries 为各条的 JSON 原文，keys 为各条的键（账户 ID），seq 为版本号（0 为没有）
type feedPageList struct {
	entries []json.RawMessage
	keys    []string
	seq     uint64
}

// feedPage 模拟管理页对账户列表与冷却列表的处理：delta 为带 delta=1 的新页面（按版本号合并增量，规则见 adminFeed.ts）；
// 否则为旧页面（不认 seq，整份照旧替换）。mu 保护全部字段（异步测试里读事件的协程与发 GET 的协程共用）
type feedPage struct {
	mu    sync.Mutex
	delta bool
	lists [2]feedPageList
	// epoch 为事件流连接的序号，每次（重新）连接加一
	epoch int
	// fetching 为补全的读取正在进行，queued 为这期间收到、接不上本地版本的增量原文（按到达顺序，最多 feedPageQueuedLimit 份；
	// 同 adminFeed.ts 的 requestResync、resyncDone）
	fetching [2]bool
	queued   [2][][]byte
}

// feedPageQueuedLimit 为补全的读取进行中最多存下的增量份数（同 adminFeed.ts 的 QUEUED_LIMIT）
const feedPageQueuedLimit = 64

// open 事件流（重新）连接：清空版本号与存下的增量（新连接的第一份一定是整份）
func (page *feedPage) open() {
	page.epoch++
	for kind := range page.lists {
		page.lists[kind].seq, page.queued[kind] = 0, nil
	}
}

// requestResync 返回要不要现在发出补全的读取（已有补全的读取在进行时不发，这期间接不上的增量先存着，见 hold）
func (page *feedPage) requestResync(kind int) bool {
	if page.fetching[kind] {
		return false
	}
	page.fetching[kind], page.queued[kind] = true, nil
	return true
}

// resyncDone 在补全的读取处理完之后调用（ok 为读取成功）：返回读取期间存下的增量原文，调用方按到达顺序交回 receive 重新处理；
// 读取失败或本地没有版本号时丢掉
func (page *feedPage) resyncDone(kind int, ok bool) [][]byte {
	queued := page.queued[kind]
	page.fetching[kind], page.queued[kind] = false, nil
	if !ok || page.lists[kind].seq == 0 {
		return nil
	}
	return queued
}

// hold 在补全的读取进行中把接不上的增量（判定为 resync）先存着（超过上限丢掉最早的），判定改为 queued
func (page *feedPage) hold(kind int, decision string, raw []byte) string {
	if decision != "resync" || !page.fetching[kind] {
		return decision
	}
	page.queued[kind] = append(page.queued[kind], raw)
	if len(page.queued[kind]) > feedPageQueuedLimit {
		page.queued[kind] = page.queued[kind][1:]
	}
	return "queued"
}

// feedEntryKeys 取出各条的键：账户为 id，冷却为 account_id
func feedEntryKeys(kind int, entries []json.RawMessage) ([]string, error) {
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		var fields struct {
			ID        string `json:"id"`
			AccountID string `json:"account_id"`
		}
		if err := json.Unmarshal(entry, &fields); err != nil {
			return nil, err
		}
		if kind == feedPageAccounts {
			keys = append(keys, fields.ID)
		} else {
			keys = append(keys, fields.AccountID)
		}
	}
	return keys, nil
}

// receive 处理事件流的一条事件（SSE data 的原文；或补全的读取结束后交回的增量），返回列表与判定：full（整份替换）、stale（整份比
// 本地旧，丢弃）、apply（合并增量）、ignore（增量不比本地新，丢弃）、resync（接不上，丢弃并要重新读取）、queued（接不上，补全的读取
// 正在进行，先存着）；不是账户列表、冷却列表的事件返回 -1
func (page *feedPage) receive(raw []byte) (int, string, error) {
	var envelope struct {
		Type string          `json:"type"`
		Seq  *uint64         `json:"seq"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return -1, "", err
	}
	switch envelope.Type {
	case "accounts":
		var data struct {
			Accounts []json.RawMessage `json:"accounts"`
		}
		if err := json.Unmarshal(envelope.Data, &data); err != nil {
			return -1, "", err
		}
		decision, err := page.full(feedPageAccounts, data.Accounts, envelope.Seq)
		return feedPageAccounts, decision, err
	case "cooldowns":
		var data []json.RawMessage
		if err := json.Unmarshal(envelope.Data, &data); err != nil {
			return -1, "", err
		}
		decision, err := page.full(feedPageCooldowns, data, envelope.Seq)
		return feedPageCooldowns, decision, err
	case "accounts_delta":
		var data struct {
			Base     uint64            `json:"base"`
			Total    int               `json:"total"`
			Accounts []json.RawMessage `json:"accounts"`
			Indexes  []int             `json:"indexes"`
			Removed  []string          `json:"removed"`
		}
		if err := json.Unmarshal(envelope.Data, &data); err != nil {
			return -1, "", err
		}
		if !page.delta || envelope.Seq == nil {
			return -1, "", fmt.Errorf("不应收到的增量事件：%s", raw)
		}
		keys, err := feedEntryKeys(feedPageAccounts, data.Accounts)
		if err != nil {
			return -1, "", err
		}
		drop := map[string]bool{}
		for _, key := range append(keys, data.Removed...) {
			drop[key] = true
		}
		decision := page.merge(feedPageAccounts, *envelope.Seq, data.Base, data.Total, drop, data.Accounts, data.Indexes)
		return feedPageAccounts, page.hold(feedPageAccounts, decision, raw), nil
	case "cooldowns_delta":
		var data struct {
			Base      uint64            `json:"base"`
			Total     int               `json:"total"`
			Accounts  []string          `json:"accounts"`
			Cooldowns []json.RawMessage `json:"cooldowns"`
			Indexes   []int             `json:"indexes"`
		}
		if err := json.Unmarshal(envelope.Data, &data); err != nil {
			return -1, "", err
		}
		if !page.delta || envelope.Seq == nil {
			return -1, "", fmt.Errorf("不应收到的增量事件：%s", raw)
		}
		drop := map[string]bool{}
		for _, key := range data.Accounts {
			drop[key] = true
		}
		decision := page.merge(feedPageCooldowns, *envelope.Seq, data.Base, data.Total, drop, data.Cooldowns, data.Indexes)
		return feedPageCooldowns, page.hold(feedPageCooldowns, decision, raw), nil
	}
	return -1, "", nil
}

// full 处理整份列表（推送或 GET）：旧页面照旧替换；新页面没有版本号时替换、本地版本号清空，新版本号不小于本地时替换，否则丢弃
func (page *feedPage) full(kind int, entries []json.RawMessage, seq *uint64) (string, error) {
	list := &page.lists[kind]
	if page.delta && seq != nil && list.seq != 0 && *seq < list.seq {
		return "stale", nil
	}
	keys, err := feedEntryKeys(kind, entries)
	if err != nil {
		return "", err
	}
	list.entries, list.keys, list.seq = entries, keys, 0
	if page.delta && seq != nil {
		list.seq = *seq
	}
	return "full", nil
}

// merge 处理增量：本地没有版本号或断档时要重新读取，不比本地新的丢弃；去掉键在 drop 里的条目，其余保持相对顺序，再把 inserts 放到
// indexes 指定的位置，结果应共 total 条，对不上（含冷却的插入条目不属于列出的账户）时同样要重新读取
func (page *feedPage) merge(kind int, seq uint64, base uint64, total int, drop map[string]bool, inserts []json.RawMessage, indexes []int) string {
	list := &page.lists[kind]
	switch {
	case list.seq == 0:
		return "resync"
	case seq <= list.seq:
		return "ignore"
	case base > list.seq:
		return "resync"
	}
	insertKeys, err := feedEntryKeys(kind, inserts)
	if err != nil || len(inserts) != len(indexes) || total < 0 {
		return "resync"
	}
	for _, key := range insertKeys {
		if !drop[key] {
			return "resync"
		}
	}
	entries := make([]json.RawMessage, 0, total)
	keys := make([]string, 0, total)
	next := 0
	place := func() {
		for next < len(inserts) && indexes[next] == len(entries) {
			entries, keys = append(entries, inserts[next]), append(keys, insertKeys[next])
			next++
		}
	}
	for position, key := range list.keys {
		if drop[key] {
			continue
		}
		place()
		if len(entries) >= total {
			return "resync"
		}
		entries, keys = append(entries, list.entries[position]), append(keys, key)
	}
	place()
	if next != len(inserts) || len(entries) != total {
		return "resync"
	}
	list.entries, list.keys, list.seq = entries, keys, seq
	return "apply"
}

// fetched 处理 GET 的响应原文（epoch 为发出 GET 时的连接序号）：新页面在事件流其间重新连接过时不采用，其余同整份列表；旧页面照旧替换
func (page *feedPage) fetched(kind int, body []byte, epoch int) (string, error) {
	var response struct {
		Accounts  []json.RawMessage `json:"accounts"`
		Cooldowns []json.RawMessage `json:"cooldowns"`
		Seq       *uint64           `json:"seq"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return "", err
	}
	if page.delta && epoch != page.epoch {
		return "stale", nil
	}
	entries := response.Accounts
	if kind == feedPageCooldowns {
		entries = response.Cooldowns
	}
	return page.full(kind, entries, response.Seq)
}

// feedEntries 把列表的每一条编码成 JSON 原文（与推送里的编码相同）
func feedEntries[T any](t *testing.T, list []T) []json.RawMessage {
	t.Helper()
	entries := make([]json.RawMessage, 0, len(list))
	for index := range list {
		encoded, err := json.Marshal(list[index])
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, encoded)
	}
	return entries
}

// sameFeedEntries 判断两份列表逐条相同（含顺序）
func sameFeedEntries(left []json.RawMessage, right []json.RawMessage) bool {
	return slices.EqualFunc(left, right, func(a json.RawMessage, b json.RawMessage) bool { return bytes.Equal(a, b) })
}

// assertFeedPage 断言页面上的两份列表与期望逐条相同（含顺序）
func assertFeedPage(t *testing.T, name string, page *feedPage, accounts []json.RawMessage, cooldowns []json.RawMessage) {
	t.Helper()
	for kind, want := range [2][]json.RawMessage{accounts, cooldowns} {
		if got := page.lists[kind].entries; !sameFeedEntries(got, want) {
			t.Fatalf("%s 的%s与期望不同：\n页面 %d 条：%s\n期望 %d 条：%s", name, feedPageNames[kind], len(got), feedJoin(got), len(want), feedJoin(want))
		}
	}
}

// feedJoin 把列表写成一行（断言失败时显示）
func feedJoin(entries []json.RawMessage) string {
	parts := make([]string, 0, len(entries))
	for _, entry := range entries {
		parts = append(parts, string(entry))
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// ---------- 同步驱动的集中推送 ----------

// feedHarnessSeqBase 为同步场景的版本号起点（固定值，金样逐字节可复现）
const feedHarnessSeqBase = 1_700_000_000_000_000

// feedHarness 同步驱动集中推送：不启动推送协程，构建、发送与读取都在测试协程里按顺序进行，同一个种子的结果逐字节相同
type feedHarness struct {
	t    *testing.T
	feed *adminFeed
}

func newFeedHarness(t *testing.T, source adminEventSource) *feedHarness {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	feed := newRequestRegistry(ctx).adminFeed()
	feed.mu.Lock()
	feed.source = source
	feed.mu.Unlock()
	for kind := range adminFeedKindCount {
		feed.seq[kind] = feedHarnessSeqBase
	}
	harness := &feedHarness{t: t, feed: feed}
	harness.build(feedLists)
	return harness
}

// build 构建 kinds，有变化时发布新版本
func (harness *feedHarness) build(kinds adminFeedMask) {
	harness.t.Helper()
	harness.feed.buildMu.Lock()
	defer harness.feed.buildMu.Unlock()
	if err := harness.feed.buildLocked(kinds); err != nil {
		harness.t.Fatal(err)
	}
}

// connect 登记一个连接（与 attach 相同，只是不启动推送协程、不另外构建）
func (harness *feedHarness) connect(delta bool) *adminFeedConn {
	harness.feed.conns.Add(1)
	if delta {
		harness.feed.deltaConns.Add(1)
	}
	return &adminFeedConn{feed: harness.feed, delta: delta}
}

// deliver 把 kind 的当前版本交给连接（同订阅队列取出通知之后），返回发出的事件原文；没有要发的返回 nil
func (harness *feedHarness) deliver(conn *adminFeedConn, kind adminFeedKind) []byte {
	harness.t.Helper()
	version := harness.feed.current[kind].Load()
	if version == nil {
		return nil
	}
	event, ok := conn.outgoing(version.notice())
	if !ok {
		return nil
	}
	if len(event.Encoded) == 0 {
		harness.t.Fatalf("集中推送的事件应带编码好的字节：%+v", event)
	}
	return event.Encoded
}

// get 模拟 GET /api/accounts（/api/cooldowns）：返回与 handleAccounts（handleCooldowns）相同形状的响应原文
func (harness *feedHarness) get(kind adminFeedKind) []byte {
	harness.t.Helper()
	version, err := harness.feed.versioned(kind)
	if err != nil || version == nil {
		harness.t.Fatalf("有连接时读取应返回集中推送的版本：%v", err)
	}
	return feedGetBody(harness.t, kind, version.accounts, version.cooldowns, version.seq)
}

// feedGetBody 按 handleAccounts、handleCooldowns 的形状编码响应
func feedGetBody(t *testing.T, kind adminFeedKind, accounts []api.AdminAccount, cooldowns []api.AdminCooldown, seq uint64) []byte {
	t.Helper()
	var body any = struct {
		Accounts []api.AdminAccount `json:"accounts"`
		Seq      uint64             `json:"seq,omitempty"`
	}{accounts, seq}
	if kind == adminFeedCooldowns {
		body = struct {
			Cooldowns []api.AdminCooldown `json:"cooldowns"`
			Seq       uint64              `json:"seq,omitempty"`
		}{cooldowns, seq}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// ---------- 随机场景 ----------

// feedScenarioSource 为增量场景的快照来源：账户列表与各账户的冷却随意改，构建时返回副本。冷却列表按账户列表的顺序、每个账户按
// 模型排好（与 adminCooldownsFrom 相同）；scatter 时把第一条挪到末尾（同一账户的冷却可能不再相连，不能按键比较）。
// duplicate 为临时插入的重复账户的位置（-1 为没有）：重复账户与 scatter 都只维持到下一次改动
type feedScenarioSource struct {
	accounts  []api.AdminAccount
	cooldowns map[string][]api.AdminCooldown
	scatter   bool
	duplicate int
	next      int
}

// feedScenarioModels 为场景里账户目录的候选模型
var feedScenarioModels = []string{"m-alpha", "m-beta", "m-gamma"}

func newFeedScenarioSource(count int) *feedScenarioSource {
	source := &feedScenarioSource{cooldowns: map[string][]api.AdminCooldown{}, duplicate: -1}
	for range count {
		source.accounts = append(source.accounts, source.newAccount())
	}
	return source
}

// newAccount 造一个新账户（ID 依次编号）
func (source *feedScenarioSource) newAccount() api.AdminAccount {
	source.next++
	id := fmt.Sprintf("d%02d@example.com", source.next)
	return api.AdminAccount{ID: id, Label: id, Enabled: true, State: "ready", Models: slices.Clone(feedScenarioModels[:2]), BenefitTier: "Free", Pool: "normal"}
}

func (source *feedScenarioSource) Models(context.Context) ([]aistudio.Model, error) { return nil, nil }

func (source *feedScenarioSource) Status(context.Context) (api.AdminStatus, error) {
	return api.AdminStatus{State: "RUNNING", Running: true}, nil
}

func (source *feedScenarioSource) Accounts(context.Context) ([]api.AdminAccount, error) {
	accounts := slices.Clone(source.accounts)
	for index := range accounts {
		accounts[index].Models = slices.Clone(accounts[index].Models)
	}
	return accounts, nil
}

func (source *feedScenarioSource) Cooldowns(context.Context) ([]api.AdminCooldown, error) {
	cooldowns := []api.AdminCooldown{}
	for _, account := range source.accounts {
		cooldowns = append(cooldowns, source.cooldowns[account.ID]...)
	}
	if source.scatter && len(cooldowns) > 1 {
		cooldowns = append(cooldowns[1:], cooldowns[0])
	}
	return cooldowns, nil
}

// forceChange 让账户列表（kind 为 feedPageAccounts）或冷却列表一定有变化：第一个账户的说明在两个值之间切换，或第一个账户的一条
// 专用冷却在有无之间切换
func (source *feedScenarioSource) forceChange(kind int) {
	if len(source.accounts) == 0 {
		source.accounts = append(source.accounts, source.newAccount())
		if kind == feedPageAccounts {
			return
		}
	}
	account := &source.accounts[0]
	if kind == feedPageAccounts {
		if account.Message == "检查点" {
			account.Message = ""
		} else {
			account.Message = "检查点"
		}
		account.AuthRecord = feedScenarioAuthRecord(account)
		return
	}
	list := slices.Clone(source.cooldowns[account.ID])
	if index := slices.IndexFunc(list, func(cooldown api.AdminCooldown) bool { return cooldown.ModelID == "m-check" }); index >= 0 {
		list = slices.Delete(list, index, index+1)
	} else {
		list = append(list, api.AdminCooldown{AccountID: account.ID, AccountLabel: account.Label, Channel: "playground", ModelID: "m-check", Until: feedScenarioUntil})
		slices.SortFunc(list, func(left api.AdminCooldown, right api.AdminCooldown) int {
			return strings.Compare(left.Channel+":"+left.ModelID, right.Channel+":"+right.ModelID)
		})
	}
	source.cooldowns[account.ID] = list
}

// feedScenarioUntil 为场景里冷却的恢复时间（固定值，金样可复现）
var feedScenarioUntil = time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)

// feedScenarioAuthRecord 为场景里账户的需要登录记录（AdminAccount.AuthRecord，固定内容，金样可复现）：状态为需要登录或说明为“需要重新登录”
// 时为重启前已判定的需要重新登录，停用的账户为停放的疑似，其余没有。改状态、说明、启用时随之重算（每次换新的指针，不原地改），不多取
// 随机数：记录只在账户的这几个字段也变了时才变，哪些账户在哪个版本变了与不带记录时相同（种子覆盖的判定不变）。金样里的账户增量、整份
// 与检查点由此带上 auth_record，页面端回放核对按账户整条合并时保留这个字段
func feedScenarioAuthRecord(account *api.AdminAccount) *api.AdminAuthRecord {
	switch {
	case account.State == "auth_required" || account.Message == "需要重新登录":
		return &api.AdminAuthRecord{
			Kind: authKindLogin, Basis: authBasisLoginPage, Evidence: authEvidenceBrowserName, Source: "启动",
			Page: "accounts.google.com/v3/signin/identifier", At: feedScenarioUntil.Add(-time.Hour), FirstAt: feedScenarioUntil.Add(-2 * time.Hour),
			Count: 1, Restored: true, ReviewAt: feedScenarioUntil.Add(23 * time.Hour),
		}
	case !account.Enabled:
		return &api.AdminAuthRecord{
			Kind: authKindSuspect, Basis: authBasisAPI, Evidence: authEvidenceAPIName, Source: "生成",
			At: feedScenarioUntil.Add(-30 * time.Minute), FirstAt: feedScenarioUntil.Add(-3 * time.Hour), Count: 2,
			ReviewAt: feedScenarioUntil.Add(time.Hour), Reviews: 1, Message: "HTTP 401",
		}
	default:
		return nil
	}
}

// mutate 随机改一处（先撤掉上一次临时的重复账户与 scatter）
func (source *feedScenarioSource) mutate(rng *rand.Rand) {
	if source.duplicate >= 0 {
		source.accounts = slices.Delete(source.accounts, source.duplicate, source.duplicate+1)
		source.duplicate = -1
	}
	source.scatter = false
	if len(source.accounts) == 0 {
		source.accounts = append(source.accounts, source.newAccount())
		return
	}
	pick := rng.Intn(len(source.accounts))
	account := &source.accounts[pick]
	switch rng.Intn(16) {
	case 0, 1, 2:
		account.State = []string{"ready", "busy", "cooldown", "auth_required"}[rng.Intn(4)]
		account.AuthRecord = feedScenarioAuthRecord(account)
	case 3:
		account.Message = []string{"", "每日限额", "需要重新登录"}[rng.Intn(3)]
		account.AuthRecord = feedScenarioAuthRecord(account)
	case 4:
		account.Enabled = !account.Enabled
		account.AuthRecord = feedScenarioAuthRecord(account)
	case 5:
		model := feedScenarioModels[rng.Intn(len(feedScenarioModels))]
		if index := slices.Index(account.Models, model); index >= 0 {
			account.Models = slices.Delete(slices.Clone(account.Models), index, index+1)
		} else {
			account.Models = append(slices.Clone(account.Models), model)
			slices.Sort(account.Models)
		}
	case 6:
		added := source.newAccount()
		position := rng.Intn(len(source.accounts) + 1)
		source.accounts = slices.Insert(source.accounts, position, added)
	case 7:
		removed := source.accounts[pick].ID
		source.accounts = slices.Delete(source.accounts, pick, pick+1)
		if !slices.ContainsFunc(source.accounts, func(account api.AdminAccount) bool { return account.ID == removed }) {
			delete(source.cooldowns, removed)
		}
	case 8:
		moved := source.accounts[pick]
		source.accounts = slices.Delete(source.accounts, pick, pick+1)
		source.accounts = slices.Insert(source.accounts, rng.Intn(len(source.accounts)+1), moved)
	case 9, 10, 11:
		channel, model := "playground", feedScenarioModels[rng.Intn(len(feedScenarioModels))]
		if rng.Intn(3) == 0 {
			channel = "build"
		}
		list := slices.Clone(source.cooldowns[account.ID])
		index := slices.IndexFunc(list, func(cooldown api.AdminCooldown) bool { return cooldown.ModelID == model && cooldown.Channel == channel })
		entry := api.AdminCooldown{
			AccountID: account.ID, AccountLabel: account.Label, Channel: channel, ModelID: model,
			Until: feedScenarioUntil.Add(time.Duration(rng.Intn(600)) * time.Minute), Reason: []string{"每日限额", "分钟限额", ""}[rng.Intn(3)],
		}
		if index >= 0 {
			list[index] = entry
		} else {
			list = append(list, entry)
		}
		slices.SortFunc(list, func(left api.AdminCooldown, right api.AdminCooldown) int {
			return strings.Compare(left.Channel+":"+left.ModelID, right.Channel+":"+right.ModelID)
		})
		source.cooldowns[account.ID] = list
	case 12:
		if list := source.cooldowns[account.ID]; len(list) > 0 {
			index := rng.Intn(len(list))
			source.cooldowns[account.ID] = slices.Delete(slices.Clone(list), index, index+1)
		}
	case 13:
		delete(source.cooldowns, account.ID)
	case 14:
		// 一次改一半以上的账户：增量不比整份小多少，改发整份
		for index := range source.accounts {
			if rng.Intn(4) != 0 {
				source.accounts[index].State = []string{"ready", "busy"}[rng.Intn(2)]
				source.accounts[index].AuthRecord = feedScenarioAuthRecord(&source.accounts[index])
			}
		}
	case 15:
		switch rng.Intn(3) {
		case 0:
			// 两个账户 ID 重复（不能按键比较，改发整份），到下一次改动撤掉
			source.duplicate = rng.Intn(len(source.accounts) + 1)
			source.accounts = slices.Insert(source.accounts, source.duplicate, source.accounts[pick])
		case 1:
			source.scatter = true
		default:
			source.accounts[pick].Label = fmt.Sprintf("label-%d", rng.Intn(100))
		}
	}
}

// feedScenarioStep 为跨语言金样里一个增量页面的一步输入（按页面处理的先后）：open 为事件流（重新）连接；event 为处理事件流的一条事件
// （data 为原文）；get 为处理一次读取的响应（epoch 为发出读取时的连接序号，resync 为增量接不上之后的补全）；check 为此时两个页面上都
// 应有的两份列表（page 为 -1，data 为 {"accounts":[...],"cooldowns":[...]}）。expect 为 Go 的模拟页面对这一步的判定，replay 为补全的
// 读取处理之后交回的各份增量（读取期间存下的）的判定，页面端（adminFeed.test.ts）必须相同
type feedScenarioStep struct {
	Page   int             `json:"page"`
	Op     string          `json:"op"`
	Kind   string          `json:"kind,omitempty"`
	Epoch  int             `json:"epoch,omitempty"`
	Resync bool            `json:"resync,omitempty"`
	Expect string          `json:"expect,omitempty"`
	Replay []string        `json:"replay,omitempty"`
	Data   json.RawMessage `json:"data,omitempty"`
}

// feedFixtureDecisions 为差分场景与跨语言金样都要覆盖的判定（adminFeed.test.ts 的 FIXTURE_DECISIONS 相同）：事件流的整份与增量、
// 读取的结果，以及补全的读取结束后交回的增量（接得上的合并、已含在读到的版本里的丢弃、读取之后又断档的再读、再读期间又存下）
var feedFixtureDecisions = []string{
	"full", "stale", "apply", "ignore", "resync", "queued", "get-full", "get-stale",
	"replay-apply", "replay-ignore", "replay-resync", "replay-queued",
}

// feedScenarioGet 为一次已经发出、页面还没处理的读取：响应在发出时生成，第 ready 步起页面才能处理（响应在路上，模拟读取慢）
type feedScenarioGet struct {
	kind   int
	body   []byte
	epoch  int
	resync bool
	ready  int
}

// feedScenarioPage 为场景里的一个页面：every 为每几次构建把新版本交给它一次（跟得上的为 1）；inbox 为已经发出、页面还没处理的事件
// （在途，按顺序处理），gets 为已经发出、页面还没处理的读取（与事件流是两条连接，先后不定）；lose 为丢掉下一份要发出的事件（模拟
// 页面没能处理，造成断档）
type feedScenarioPage struct {
	page    *feedPage
	conn    *adminFeedConn
	every   int
	pending int
	inbox   [][]byte
	gets    []feedScenarioGet
	lose    [2]bool
}

// feedScenarioOptions 为随机场景的参数：pages 为各页面的读取间隔（负数为旧页面），record 为记下前两个页面的全部输入（金样）
type feedScenarioOptions struct {
	seed     int64
	accounts int
	steps    int
	check    int
	pages    []int
	record   bool
}

// feedScenarioResult 为随机场景的结果：记下的金样步骤、各种判定的次数与增量事件的份数
type feedScenarioResult struct {
	steps     []feedScenarioStep
	decisions map[string]int
	deltas    int
}

// runFeedScenario 跑一个随机场景：每步随机改来源、发出读取、重新连接或丢事件，随机构建并把新版本交给各页面，各页面随机处理在途的
// 事件与读取；每 check 步把各页面追到最新，断言旧页面、各新页面与集中推送当前的两份列表（也就是来源此刻的列表）逐条相同
func runFeedScenario(t *testing.T, options feedScenarioOptions) feedScenarioResult {
	t.Helper()
	rng := rand.New(rand.NewSource(options.seed))
	source := newFeedScenarioSource(options.accounts)
	harness := newFeedHarness(t, source)
	result := feedScenarioResult{decisions: map[string]int{}}
	pages := make([]*feedScenarioPage, 0, len(options.pages))
	for _, every := range options.pages {
		pages = append(pages, &feedScenarioPage{page: &feedPage{delta: every > 0}, every: max(every, 1)})
	}
	record := func(index int, step feedScenarioStep) {
		if options.record && index < 2 {
			step.Page = index
			result.steps = append(result.steps, step)
		}
	}
	// now 为当前的步数（读取的响应按它决定页面何时能处理）
	now := 0
	// issue 发出一次读取：响应此刻生成。管理操作之后的读取约四成当步就能处理（可能先于更早发出的事件），其余 1～5 步之后；补全的读取
	// 都在 1～5 步之后（读取慢：事件流照常推送，其间接不上的增量先存着，读完交回）
	issue := func(index int, kind int, resync bool) {
		scenario := pages[index]
		body := harness.get(feedPageKinds[kind])
		ready := now + max(0, rng.Intn(8)-2)
		if resync {
			ready = now + 1 + rng.Intn(5)
		}
		scenario.gets = append(scenario.gets, feedScenarioGet{kind: kind, body: body, epoch: scenario.page.epoch, resync: resync, ready: ready})
	}
	// send 把 kind 的当前版本交给页面的连接，发出的事件进入在途
	send := func(index int, kind int) {
		scenario := pages[index]
		raw := harness.deliver(scenario.conn, feedPageKinds[kind])
		if raw == nil {
			return
		}
		if bytes.Contains(raw, []byte(`_delta"`)) {
			result.deltas++
		}
		if scenario.lose[kind] {
			scenario.lose[kind] = false
			return
		}
		scenario.inbox = append(scenario.inbox, raw)
	}
	// process 处理页面在途的一个事件或一次读取（两者都有时随机选；all 为假时只处理已经能处理的读取），没有可处理的返回 false
	process := func(index int, all bool) bool {
		scenario := pages[index]
		readable := len(scenario.gets) > 0 && (all || scenario.gets[0].ready <= now)
		if readable && (len(scenario.inbox) == 0 || rng.Intn(2) == 0) {
			get := scenario.gets[0]
			scenario.gets = scenario.gets[1:]
			decision, err := scenario.page.fetched(get.kind, get.body, get.epoch)
			if err != nil {
				t.Fatal(err)
			}
			result.decisions["get-"+decision]++
			step := feedScenarioStep{Op: "get", Kind: feedPageNames[get.kind], Epoch: get.epoch, Resync: get.resync, Expect: decision, Data: get.body}
			// 补全的读取处理之后，读取期间存下的增量按到达顺序交回重新处理：接得上的合并，仍然接不上的再读一次
			if get.resync {
				for _, raw := range scenario.page.resyncDone(get.kind, true) {
					kind, replayed, err := scenario.page.receive(raw)
					if err != nil || kind != get.kind {
						t.Fatalf("页面 %d 交回 %s 出错（%d）：%v", index, raw, kind, err)
					}
					result.decisions["replay-"+replayed]++
					step.Replay = append(step.Replay, replayed)
					if replayed == "resync" && scenario.page.requestResync(kind) {
						issue(index, kind, true)
					}
				}
			}
			record(index, step)
			return true
		}
		if len(scenario.inbox) == 0 {
			return false
		}
		raw := scenario.inbox[0]
		scenario.inbox = scenario.inbox[1:]
		kind, decision, err := scenario.page.receive(raw)
		if err != nil || kind < 0 {
			t.Fatalf("页面 %d 处理 %s 出错（%d）：%v", index, raw, kind, err)
		}
		result.decisions[decision]++
		record(index, feedScenarioStep{Op: "event", Kind: feedPageNames[kind], Expect: decision, Data: raw})
		if decision == "resync" && scenario.page.requestResync(kind) {
			issue(index, kind, true)
		}
		return true
	}
	drain := func(index int) {
		for process(index, true) {
		}
	}
	open := func(index int) {
		scenario := pages[index]
		if scenario.conn != nil {
			scenario.conn.close()
		}
		// 旧连接上还没处理的事件随连接一起没了；已经发出的读取照样返回（连接序号变了，页面不采用）
		scenario.conn = harness.connect(scenario.page.delta)
		scenario.page.open()
		scenario.pending, scenario.inbox, scenario.lose = 0, nil, [2]bool{}
		record(index, feedScenarioStep{Op: "open"})
		send(index, feedPageAccounts)
		send(index, feedPageCooldowns)
	}
	build := func() {
		harness.build(feedLists)
		for index, scenario := range pages {
			if scenario.pending++; scenario.pending >= scenario.every {
				scenario.pending = 0
				send(index, feedPageAccounts)
				send(index, feedPageCooldowns)
			}
		}
	}
	check := func() {
		for round := 0; ; round++ {
			harness.build(feedLists)
			for index, scenario := range pages {
				scenario.pending, scenario.lose = 0, [2]bool{}
				send(index, feedPageAccounts)
				send(index, feedPageCooldowns)
				drain(index)
			}
			// 丢掉的事件之后还没有新版本时页面无从发现断档（连接以为已经发过）：改一处让它有下一个版本，页面收到起点对不上的增量后补全
			behind := [2]bool{}
			for _, scenario := range pages {
				for kind := range behind {
					if scenario.page.delta && scenario.page.lists[kind].seq < scenario.conn.sent[feedPageKinds[kind]] {
						behind[kind] = true
					}
				}
			}
			if !behind[feedPageAccounts] && !behind[feedPageCooldowns] {
				break
			}
			if round >= 3 {
				t.Fatalf("种子 %d：页面断档之后没有补全", options.seed)
			}
			for kind, needed := range behind {
				if needed {
					source.forceChange(kind)
				}
			}
		}
		accounts := harness.feed.current[adminFeedAccounts].Load().accounts
		cooldowns := harness.feed.current[adminFeedCooldowns].Load().cooldowns
		wantAccounts, wantCooldowns := feedEntries(t, accounts), feedEntries(t, cooldowns)
		fresh, _ := source.Accounts(context.Background())
		freshCooldowns, _ := source.Cooldowns(context.Background())
		if !sameFeedEntries(wantAccounts, feedEntries(t, fresh)) || !sameFeedEntries(wantCooldowns, feedEntries(t, freshCooldowns)) {
			t.Fatal("集中推送当前的版本应与来源此刻的列表相同")
		}
		for index, scenario := range pages {
			assertFeedPage(t, fmt.Sprintf("种子 %d 页面 %d", options.seed, index), scenario.page, wantAccounts, wantCooldowns)
		}
		data, err := json.Marshal(map[string][]json.RawMessage{"accounts": wantAccounts, "cooldowns": wantCooldowns})
		if err != nil {
			t.Fatal(err)
		}
		// 两个页面此刻应有的列表相同，金样里只记一次（page 为 -1）
		if options.record {
			result.steps = append(result.steps, feedScenarioStep{Page: -1, Op: "check", Data: data})
		}
	}
	for index := range pages {
		open(index)
	}
	// 读取与丢事件只用在新页面上：旧页面不认版本号，晚到的旧读取结果、没处理的事件都要等下一次变化才纠正（原有行为），
	// 它在这里是收整份列表的参照
	var fresh []int
	for index, scenario := range pages {
		if scenario.page.delta {
			fresh = append(fresh, index)
		}
	}
	for step := 1; step <= options.steps; step++ {
		now = step
		switch roll := rng.Intn(100); {
		case roll < 5:
			open(rng.Intn(len(pages)))
		case roll < 13:
			issue(fresh[rng.Intn(len(fresh))], rng.Intn(2), false)
		case roll < 17:
			pages[fresh[rng.Intn(len(fresh))]].lose[rng.Intn(2)] = true
		default:
			source.mutate(rng)
		}
		// 补全的读取进行中再丢事件（读取之后又断档）：存下的增量读完仍接不上，要再读一次
		for _, index := range fresh {
			for kind := range pages[index].lose {
				if pages[index].page.fetching[kind] && rng.Intn(2) == 0 {
					pages[index].lose[kind] = true
				}
			}
		}
		if rng.Intn(3) != 0 {
			build()
		}
		// 各页面每步处理至多 3 个在途的事件或读取：处理得慢时读取的响应可能晚于后面的事件，补全的读取也可能早于后来的断档
		for index := range pages {
			for count := rng.Intn(4); count > 0 && process(index, false); count-- {
			}
		}
		if step%options.check == 0 {
			check()
		}
	}
	check()
	return result
}

// TestAdminFeedDeltaScenario 新旧页面的差分：同一串变化（增删账户、改动、挪位置、ID 重复、冷却增删与不相连）、读取（响应与事件
// 先后不定；补全的读取几步之后才返回，其间推来的增量先存着、读完交回）、重新连接与丢事件（含补全的读取期间又丢）之下，跟得上的新页面、
// 每 3 个版本读一次的新页面、落后超过记下的变化数（改发整份）的新页面合并增量后，与旧页面收整份列表的状态、集中推送当前的版本逐条
// 相同（含顺序）
func TestAdminFeedDeltaScenario(t *testing.T) {
	totals := map[string]int{}
	deltas := 0
	for seed := int64(1); seed <= 12; seed++ {
		result := runFeedScenario(t, feedScenarioOptions{seed: seed, accounts: 30, steps: 500, check: 25, pages: []int{1, 3, 90, -1}})
		for decision, count := range result.decisions {
			totals[decision] += count
		}
		deltas += result.deltas
	}
	t.Logf("判定次数：%v，增量事件 %d 份", totals, deltas)
	// 场景要覆盖每一种判定，否则这个差分测试没有测到对应的分支
	for _, decision := range feedFixtureDecisions {
		if totals[decision] == 0 {
			t.Fatalf("场景没有覆盖判定 %s：%v", decision, totals)
		}
	}
	if deltas == 0 {
		t.Fatal("新页面应收到增量事件")
	}
}

// adminFeedFixture 为跨语言金样：增量页面收到的事件、读取与检查点，web/src/adminFeed.test.ts 回放它（node --test）
const adminFeedFixture = "admin_feed_stream.json"

// TestAdminFeedDeltaFixture 跨语言金样：固定种子的场景里两个增量页面（跟得上的、每 3 个版本读一次的）的全部输入与 Go 的判定、
// 检查点的期望列表写成 testdata/admin_feed_stream.json（-update 重新生成），页面端回放它，判定与合并结果必须与 Go 相同。
// 不带 -update 时与文件逐字节比较：改了推送格式或合并规则要重新生成，页面端测试随之更新。种子选的是 6 个账户、100 步里能覆盖
// 全部判定的一个（改了场景的随机过程时要另找）
func TestAdminFeedDeltaFixture(t *testing.T) {
	result := runFeedScenario(t, feedScenarioOptions{seed: 11608, accounts: 6, steps: 100, check: 25, pages: []int{1, 3}, record: true})
	var encoded bytes.Buffer
	encoded.WriteString("{\"steps\":[\n")
	for index, step := range result.steps {
		line, err := json.Marshal(step)
		if err != nil {
			t.Fatal(err)
		}
		encoded.Write(line)
		if index < len(result.steps)-1 {
			encoded.WriteString(",")
		}
		encoded.WriteString("\n")
	}
	encoded.WriteString("]}\n")
	for _, decision := range feedFixtureDecisions {
		if result.decisions[decision] == 0 {
			t.Fatalf("金样场景没有覆盖判定 %s：%v", decision, result.decisions)
		}
	}
	path := filepath.Join("testdata", adminFeedFixture)
	if *updateGolden {
		if err := os.WriteFile(path, encoded.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("写入 %s：%d 步，%d 字节，判定 %v", path, len(result.steps), encoded.Len(), result.decisions)
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取金样失败（先用 -update 生成）: %v", err)
	}
	if !bytes.Equal(want, encoded.Bytes()) {
		t.Fatalf("与金样不同（改了推送格式或合并规则时用 go test -run TestAdminFeedDeltaFixture -update 重新生成，并跑 web 的 npm test）：%s",
			goldenDiff(want, encoded.Bytes()))
	}
}

// ---------- 单元与异步测试 ----------

// TestDiffAdminFeedUnits 单元比较：键与顺序不变时逐个比较内容；新增、删除、内容变了与相对顺序变了的单元都算变了，其余单元的相对顺序
// 在两个版本里相同；键重复时不能按键比较
func TestDiffAdminFeedUnits(t *testing.T) {
	units := func(keys ...string) adminFeedUnits {
		value := adminFeedUnits{keys: keys, starts: make([]int, len(keys)+1)}
		for index := range value.starts {
			value.starts[index] = index
		}
		value.indexKeys()
		return value
	}
	cases := []struct {
		name    string
		old     []string
		next    []string
		changed []string
		want    []string
		ok      bool
	}{
		{"不变", []string{"a", "b", "c"}, []string{"a", "b", "c"}, nil, nil, true},
		{"内容变了", []string{"a", "b", "c"}, []string{"a", "b", "c"}, []string{"b"}, []string{"b"}, true},
		{"新增", []string{"a", "c"}, []string{"a", "b", "c"}, nil, []string{"b"}, true},
		{"删除", []string{"a", "b", "c"}, []string{"a", "c"}, nil, []string{"b"}, true},
		{"挪到后面", []string{"a", "b", "c", "d"}, []string{"b", "c", "d", "a"}, nil, []string{"a"}, true},
		{"挪到前面", []string{"a", "b", "c", "d"}, []string{"d", "a", "b", "c"}, nil, []string{"a", "b", "c"}, true},
		{"新增、删除与改动", []string{"a", "b", "c"}, []string{"x", "a", "c"}, []string{"c"}, []string{"x", "c", "b"}, true},
		{"键重复", []string{"a", "b"}, []string{"a", "a", "b"}, nil, nil, false},
	}
	for _, test := range cases {
		old := units(test.old...)
		next := adminFeedUnits{keys: test.next, starts: units(test.next...).starts}
		touched, ok := diffAdminFeedUnits(&old, &next, func(oldUnit int, nextUnit int) bool {
			return old.keys[oldUnit] == next.keys[nextUnit] && !slices.Contains(test.changed, next.keys[nextUnit])
		})
		if ok != test.ok || !slices.Equal(touched, test.want) {
			t.Fatalf("%s：变了 %v（%t），期望 %v（%t）", test.name, touched, ok, test.want, test.ok)
		}
		if ok && (!next.keyed || len(next.index) != len(test.next)) {
			t.Fatalf("%s：比较之后应定下新单元的索引", test.name)
		}
	}
	// 冷却按账户分单元：同一账户相连的为一个单元，不相连时键重复
	cooldowns := []api.AdminCooldown{{AccountID: "a"}, {AccountID: "a"}, {AccountID: "b"}, {AccountID: "a"}}
	grouped := adminCooldownUnits(cooldowns[:3])
	grouped.indexKeys()
	if !slices.Equal(grouped.keys, []string{"a", "b"}) || !slices.Equal(grouped.starts, []int{0, 2, 3}) || !grouped.keyed {
		t.Fatalf("冷却单元 = %+v", grouped)
	}
	scattered := adminCooldownUnits(cooldowns)
	scattered.indexKeys()
	if scattered.keyed {
		t.Fatal("同一账户的冷却不相连时不能按键比较")
	}
	if empty := adminCooldownUnits(nil); empty.total() != 0 || len(empty.keys) != 0 {
		t.Fatalf("空冷却列表的单元 = %+v", empty)
	}
}

// openFeedDeltaEvents 打开一个管理页事件流（delta 为带 ?delta=1 的新页面），读完初始事件，返回事件流与初始的账户列表、冷却列表事件
func openFeedDeltaEvents(
	t *testing.T,
	ctx context.Context,
	requests *requestRegistry,
	source adminEventSource,
	delta bool,
) (<-chan api.AdminEvent, api.AdminEvent, api.AdminEvent) {
	t.Helper()
	if delta {
		ctx = api.WithAdminEventsDelta(ctx)
	}
	events, err := openAdminEvents(ctx, ctx, requests, source)
	if err != nil {
		t.Fatal(err)
	}
	accounts := nextFeedEvent(t, events, "accounts", 5*time.Second)
	cooldowns := nextFeedEvent(t, events, "cooldowns", 5*time.Second)
	return events, accounts, cooldowns
}

// nextFeedList 读到下一个账户列表（kind 为 accounts）或冷却列表事件为止，整份与增量都算
func nextFeedList(t *testing.T, events <-chan api.AdminEvent, kind string, timeout time.Duration) api.AdminEvent {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatal("事件流提前关闭")
			}
			if event.Type == kind || event.Type == kind+"_delta" {
				return event
			}
		case <-deadline:
			t.Fatalf("%s 内没有收到 %s", timeout, kind)
		}
	}
}

// TestAdminFeedDeltaConnections 带 ?delta=1 的连接第一份是整份，之后只收变化的账户与这些账户的冷却，每份增量的起点是这个连接上一份
// 的版本号（连续）；两个增量连接共用同一份编码；不带参数的连接（旧页面）仍收整份、收不到增量事件；断线重连后从整份开始
func TestAdminFeedDeltaConnections(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	requests := newRequestRegistry(ctx)
	feed := requests.adminFeed()
	feed.timing.debounce, feed.timing.listInterval, feed.timing.recheck = 5*time.Millisecond, 50*time.Millisecond, time.Hour
	source := newFeedTestSource(5)
	// 每个账户先有两条冷却：一个账户的变化只占列表的一小部分（变了的条目超过一半时改发整份）
	for _, account := range source.accounts {
		for _, model := range []string{"base-a", "base-b"} {
			source.cooldowns = append(source.cooldowns, api.AdminCooldown{
				AccountID: account.ID, AccountLabel: account.ID, Channel: "playground", ModelID: model, Until: feedScenarioUntil,
			})
		}
	}
	legacy, legacyAccounts, legacyCooldowns := openFeedDeltaEvents(t, ctx, requests, source, false)
	deltaCtx, disconnect := context.WithCancel(ctx)
	fresh, freshAccounts, freshCooldowns := openFeedDeltaEvents(t, deltaCtx, requests, source, true)
	other, _, _ := openFeedDeltaEvents(t, ctx, requests, source, true)
	if freshAccounts.Seq == 0 || freshAccounts.Seq != legacyAccounts.Seq || freshCooldowns.Seq != legacyCooldowns.Seq {
		t.Fatalf("增量连接的第一份应是同一版本的整份：增量 %d/%d，旧页面 %d/%d", freshAccounts.Seq, freshCooldowns.Seq, legacyAccounts.Seq, legacyCooldowns.Seq)
	}
	if feed.deltaConns.Load() != 2 || feed.conns.Load() != 3 {
		t.Fatalf("连接数 = %d（增量 %d）", feed.conns.Load(), feed.deltaConns.Load())
	}
	lastAccounts, lastCooldowns := freshAccounts.Seq, freshCooldowns.Seq
	for round, index := range []int{1, 3, 3, 0} {
		// 改一个账户的状态并给它加一条冷却
		source.mu.Lock()
		source.accounts[index].State = fmt.Sprintf("state-%d", round)
		source.cooldowns = append(source.cooldowns, api.AdminCooldown{
			AccountID: source.accounts[index].ID, AccountLabel: source.accounts[index].ID, Channel: "playground",
			ModelID: fmt.Sprintf("model-%d", round), Until: feedScenarioUntil,
		})
		slices.SortStableFunc(source.cooldowns, func(left api.AdminCooldown, right api.AdminCooldown) int {
			return strings.Compare(left.AccountID, right.AccountID)
		})
		source.mu.Unlock()
		requestCycle(requests, fmt.Sprintf("delta-%d", round), source.accounts[index].ID)

		accounts := nextFeedList(t, fresh, "accounts", 5*time.Second)
		delta, ok := accounts.Data.(api.AdminAccountsDelta)
		if accounts.Type != "accounts_delta" || !ok {
			t.Fatalf("第 %d 轮增量连接应收到账户增量：%s", round, accounts.Type)
		}
		if delta.Base != lastAccounts || accounts.Seq <= delta.Base {
			t.Fatalf("第 %d 轮账户增量的起点 %d 应为上一份的版本 %d（seq %d）", round, delta.Base, lastAccounts, accounts.Seq)
		}
		if len(delta.Accounts) != 1 || delta.Accounts[0].ID != source.accounts[index].ID || !slices.Equal(delta.Indexes, []int{index}) ||
			delta.Total != 5 || len(delta.Removed) != 0 {
			t.Fatalf("第 %d 轮账户增量应只含变了的账户：%+v", round, delta)
		}
		lastAccounts = accounts.Seq
		cooldowns := nextFeedList(t, fresh, "cooldowns", 5*time.Second)
		cooldownDelta, ok := cooldowns.Data.(api.AdminCooldownsDelta)
		if cooldowns.Type != "cooldowns_delta" || !ok || cooldownDelta.Base != lastCooldowns {
			t.Fatalf("第 %d 轮冷却增量 = %s %+v，起点应为 %d", round, cooldowns.Type, cooldowns.Data, lastCooldowns)
		}
		if !slices.Equal(cooldownDelta.Accounts, []string{source.accounts[index].ID}) || len(cooldownDelta.Cooldowns) == 0 {
			t.Fatalf("第 %d 轮冷却增量应只含这个账户现在的全部冷却：%+v", round, cooldownDelta)
		}
		lastCooldowns = cooldowns.Seq
		// 两个增量连接起点相同，共用同一份编码
		shared := nextFeedList(t, other, "accounts", 5*time.Second)
		if shared.Type != "accounts_delta" || len(shared.Encoded) == 0 || &shared.Encoded[0] != &accounts.Encoded[0] {
			t.Fatalf("第 %d 轮两个增量连接应发出同一份编码", round)
		}
		nextFeedList(t, other, "cooldowns", 5*time.Second)
		// 旧页面收整份
		full := nextFeedList(t, legacy, "accounts", 5*time.Second)
		if full.Type != "accounts" || full.Seq != accounts.Seq || len(full.Data.(map[string]any)["accounts"].([]api.AdminAccount)) != 5 {
			t.Fatalf("第 %d 轮旧页面应收到同一版本的整份账户列表：%s seq=%d", round, full.Type, full.Seq)
		}
		if full := nextFeedList(t, legacy, "cooldowns", 5*time.Second); full.Type != "cooldowns" || full.Seq != cooldowns.Seq {
			t.Fatalf("第 %d 轮旧页面应收到同一版本的整份冷却列表：%s", round, full.Type)
		}
	}
	// 断线重连：新连接的第一份是整份
	disconnect()
	if !waitUntil(3*time.Second, func() bool { return feed.deltaConns.Load() == 1 }) {
		t.Fatal("断开的增量连接应撤销登记")
	}
	_, reconnectedAccounts, reconnectedCooldowns := openFeedDeltaEvents(t, ctx, requests, source, true)
	if reconnectedAccounts.Type != "accounts" || reconnectedAccounts.Seq != lastAccounts || reconnectedCooldowns.Seq != lastCooldowns {
		t.Fatalf("重连后的第一份应是当前版本的整份：%s seq=%d，期望 %d", reconnectedAccounts.Type, reconnectedAccounts.Seq, lastAccounts)
	}
	// 旧页面从头到尾收不到增量事件
	for _, event := range collectFeedEvents(legacy, 300*time.Millisecond)["accounts_delta"] {
		t.Fatalf("旧页面不应收到增量事件：%+v", event)
	}
	if feed.stats.deltaSent.Load() == 0 || feed.stats.deltaEncodes.Load() == 0 || feed.stats.deltaEncodes.Load() > feed.stats.deltaSent.Load() {
		t.Fatalf("增量统计：发出 %d 份，编码 %d 次", feed.stats.deltaSent.Load(), feed.stats.deltaEncodes.Load())
	}
}

// TestAdminFeedVersionedGet GET 的版本号：没有管理页连接时照常现建、版本号为 0；有连接时先构建一次再返回集中推送的当前版本，
// 变了的就发布新版本（各连接随后收到增量），与事件流是同一份数据、同一个版本号
func TestAdminFeedVersionedGet(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	requests := newRequestRegistry(ctx)
	source := newFeedTestSource(3)
	accounts, seq, err := adminAccountsVersioned(ctx, requests, source.Accounts)
	if err != nil || seq != 0 || len(accounts) != 3 {
		t.Fatalf("从没有管理页连接时应照常现建：%d 个账户 seq=%d err=%v", len(accounts), seq, err)
	}
	if requests.feed.Load() != nil {
		t.Fatal("读取不应创建集中推送")
	}
	feed := requests.adminFeed()
	feed.timing.debounce, feed.timing.listInterval, feed.timing.recheck, feed.timing.idle = time.Hour, time.Hour, time.Hour, time.Hour
	events, initial, initialCooldowns := openFeedDeltaEvents(t, ctx, requests, source, true)
	accounts, seq, err = adminAccountsVersioned(ctx, requests, source.Accounts)
	if err != nil || seq != initial.Seq || len(accounts) != 3 {
		t.Fatalf("没有变化时读取应返回推送的当前版本：seq %d，期望 %d（err=%v）", seq, initial.Seq, err)
	}
	// 来源变了、没有任何标记（管理操作的变化先经 3 秒合并才标记）：读取照样构建，返回新版本，事件流随后发出到这个版本的增量
	source.setState(2, "busy")
	accounts, seq, err = adminAccountsVersioned(ctx, requests, source.Accounts)
	if err != nil || seq != initial.Seq+1 || accounts[2].State != "busy" {
		t.Fatalf("变化后读取应构建并返回新版本：seq %d（初始 %d）状态 %s err=%v", seq, initial.Seq, accounts[2].State, err)
	}
	if feed.current[adminFeedAccounts].Load().seq != seq {
		t.Fatal("读取返回的版本应就是集中推送的当前版本")
	}
	delta := nextFeedList(t, events, "accounts", 3*time.Second)
	if delta.Type != "accounts_delta" || delta.Seq != seq || delta.Data.(api.AdminAccountsDelta).Base != initial.Seq {
		t.Fatalf("读取发布的新版本应推给连接：%s seq=%d", delta.Type, delta.Seq)
	}
	cooldowns, cooldownSeq, err := adminCooldownsVersioned(ctx, requests, source.Cooldowns)
	if err != nil || cooldownSeq != initialCooldowns.Seq || cooldowns == nil {
		t.Fatalf("冷却列表的读取 seq=%d，期望 %d（err=%v）", cooldownSeq, initialCooldowns.Seq, err)
	}
}

// TestAdminFeedDeltaMatchesFullPages 真实账户池上的差分：租约（忙碌与就绪）、模型与 Build 冷却、全局冷却、启停、清除冷却与请求事件随机
// 交错，推送协程照常按节拍构建；旧页面、跟得上的新页面与读得慢的新页面（中间随机读取、断线重连）停下来之后的两份列表逐条相同，
// 也与此刻现建的账户列表、冷却列表相同
func TestAdminFeedDeltaMatchesFullPages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const count = 150
	pool, poolAccounts := feedBusyPool(t, count)
	requests := newRequestRegistry(ctx)
	workers := newAccountWorkerManager(pool, poolAccounts, requests, "", "", time.Minute, 1, 1, 1, false)
	t.Cleanup(func() { _ = workers.Close() })
	service := &trackedService{lifecycle: ctx, pool: pool, requests: requests, workers: workers, forbidden: newForbiddenTracker(), quota: newQuotaSharing("", requests)}
	admin := &runtimeAdmin{lifecycle: ctx, pool: pool, service: service, requests: requests, workers: workers}
	feed := requests.adminFeed()
	feed.timing.debounce, feed.timing.listInterval, feed.timing.statusInterval = 2*time.Millisecond, 15*time.Millisecond, 15*time.Millisecond
	feed.timing.recheck, feed.timing.idle, feed.timing.attachFresh = 15*time.Millisecond, 200*time.Millisecond, 0

	type livePage struct {
		page   *feedPage
		cancel context.CancelFunc
		done   chan struct{}
		slow   bool
	}
	// readers 为读取与补全的协程（与事件流并行，同 App.vue）：测试结束前等它们都结束
	var readers sync.WaitGroup
	defer readers.Wait()
	getInto := func(page *feedPage, kind int) {
		page.mu.Lock()
		epoch := page.epoch
		page.mu.Unlock()
		var body []byte
		if kind == feedPageAccounts {
			accounts, seq, err := adminAccountsVersioned(ctx, requests, admin.Accounts)
			if err != nil {
				t.Error(err)
				return
			}
			body = feedGetBody(t, adminFeedAccounts, accounts, nil, seq)
		} else {
			cooldowns, seq, err := adminCooldownsVersioned(ctx, requests, admin.Cooldowns)
			if err != nil {
				t.Error(err)
				return
			}
			body = feedGetBody(t, adminFeedCooldowns, nil, cooldowns, seq)
		}
		page.mu.Lock()
		defer page.mu.Unlock()
		if _, err := page.fetched(kind, body, epoch); err != nil {
			t.Error(err)
		}
	}
	// resyncInto 照 App.vue 的 resync 在自己的协程里补全（事件流照常处理，其间接不上的增量先存着）：读一次整份，读完把存下的增量按
	// 到达顺序交回重新处理，仍然接不上的（读取之后又断档）再读
	resyncInto := func(page *feedPage, kind int) {
		defer readers.Done()
		for again := true; again; {
			getInto(page, kind)
			page.mu.Lock()
			again = false
			for _, raw := range page.resyncDone(kind, true) {
				if _, decision, err := page.receive(raw); err != nil {
					t.Error(err)
				} else if decision == "resync" && page.requestResync(kind) {
					again = true
				}
			}
			page.mu.Unlock()
		}
	}
	connect := func(live *livePage, delta bool) {
		connCtx, connCancel := context.WithCancel(ctx)
		if delta {
			connCtx = api.WithAdminEventsDelta(connCtx)
		}
		live.page.mu.Lock()
		live.page.open()
		live.page.mu.Unlock()
		events, err := openAdminEvents(connCtx, ctx, requests, admin)
		if err != nil {
			t.Fatal(err)
		}
		live.cancel, live.done = connCancel, make(chan struct{})
		go func(seed int64) {
			defer close(live.done)
			rng := rand.New(rand.NewSource(seed))
			for event := range events {
				if live.slow {
					time.Sleep(time.Duration(rng.Intn(25)) * time.Millisecond)
				}
				raw := event.Encoded
				if len(raw) == 0 {
					raw, _ = json.Marshal(event)
				}
				live.page.mu.Lock()
				kind, decision, err := live.page.receive(raw)
				resync := decision == "resync" && live.page.requestResync(kind)
				live.page.mu.Unlock()
				if err != nil {
					t.Error(err)
					return
				}
				if resync {
					readers.Add(1)
					go resyncInto(live.page, kind)
				}
			}
		}(time.Now().UnixNano())
	}
	pages := []*livePage{{page: &feedPage{}}, {page: &feedPage{delta: true}}, {page: &feedPage{delta: true}, slow: true}}
	for index, live := range pages {
		connect(live, index > 0)
	}

	rng := rand.New(rand.NewSource(7))
	leases := map[string]*aistudio.AccountLease{}
	scopes := []string{testRuntimeModel, "build:" + testRuntimeModel, "*"}
	for step := range 400 {
		id := poolAccounts[rng.Intn(count)].ID
		switch roll := rng.Intn(100); {
		case roll < 25:
			if lease := leases[id]; lease != nil {
				_ = lease.Release()
				delete(leases, id)
			} else if lease, _, err := pool.TryAcquireFor(ctx, aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent", AllowedAccountIDs: []string{id}}); err == nil && lease != nil {
				leases[id] = lease
			}
			requestCycle(requests, fmt.Sprintf("live-%d", step), id)
		case roll < 45:
			scope := scopes[rng.Intn(len(scopes))]
			until := time.Now().Add(time.Duration(1+rng.Intn(5)) * time.Hour)
			if err := pool.MarkCooldownIfGeneration(id, scope, pool.ModelAccessGeneration(id), time.Now(), until, "每日限额"); err != nil {
				t.Fatal(err)
			}
			service.publishCooldownsNow()
		case roll < 55:
			scope := scopes[rng.Intn(len(scopes))]
			if err := pool.ClearCooldownIfGeneration(id, scope, pool.ModelAccessGeneration(id), time.Now()); err != nil && !errors.Is(err, aistudio.ErrAccountNotFound) {
				t.Fatal(err)
			}
			service.publishCooldownsNow()
		case roll < 62:
			if leases[id] == nil {
				account, _, err := pool.SetEnabled(id, rng.Intn(3) != 0)
				if err != nil || account == nil {
					t.Fatalf("启停 %s: %v", id, err)
				}
				service.publishModelAccessNow()
			}
		case roll < 70:
			readers.Add(1)
			go func(page *feedPage, kind int) {
				defer readers.Done()
				getInto(page, kind)
			}(pages[1+rng.Intn(2)].page, rng.Intn(2))
		case roll < 72:
			live := pages[1+rng.Intn(2)]
			live.cancel()
			<-live.done
			connect(live, true)
		default:
			requestCycle(requests, fmt.Sprintf("live-%d", step), id)
		}
		time.Sleep(time.Duration(rng.Intn(3)) * time.Millisecond)
	}
	// 停下来之后：标记一次，等各页面都收到集中推送当前的版本
	requests.noteAdminFeed(feedLists)
	settled := waitUntil(10*time.Second, func() bool {
		feed.buildMu.Lock()
		defer feed.buildMu.Unlock()
		if feed.dirty[adminFeedAccounts].Load() != 0 || feed.dirty[adminFeedCooldowns].Load() != 0 {
			return false
		}
		accounts, cooldowns := feed.current[adminFeedAccounts].Load(), feed.current[adminFeedCooldowns].Load()
		wantAccounts, wantCooldowns := feedEntries(t, accounts.accounts), feedEntries(t, cooldowns.cooldowns)
		for _, live := range pages {
			live.page.mu.Lock()
			same := sameFeedEntries(live.page.lists[feedPageAccounts].entries, wantAccounts) &&
				sameFeedEntries(live.page.lists[feedPageCooldowns].entries, wantCooldowns)
			live.page.mu.Unlock()
			if !same {
				return false
			}
		}
		return true
	})
	freshAccounts, _ := admin.Accounts(ctx)
	freshCooldowns, _ := admin.Cooldowns(ctx)
	wantAccounts, wantCooldowns := feedEntries(t, freshAccounts), feedEntries(t, freshCooldowns)
	for index, live := range pages {
		live.page.mu.Lock()
		if !settled {
			t.Logf("页面 %d：账户 %d 条（seq %d），冷却 %d 条（seq %d）", index, len(live.page.lists[0].entries), live.page.lists[0].seq,
				len(live.page.lists[1].entries), live.page.lists[1].seq)
		}
		assertFeedPage(t, fmt.Sprintf("页面 %d", index), live.page, wantAccounts, wantCooldowns)
		live.page.mu.Unlock()
	}
	if !settled {
		t.Fatal("停下来之后各页面应在期限内收到集中推送当前的版本")
	}
	if feed.stats.deltaSent.Load() == 0 {
		t.Fatal("新页面应收到增量事件")
	}
	t.Logf("整份 %d 份 %s，增量 %d 份 %s", feed.stats.sent.Load(), adminFeedBytes(feed.stats.sentBytes.Load()),
		feed.stats.deltaSent.Load(), adminFeedBytes(feed.stats.deltaBytes.Load()))
	for _, lease := range leases {
		_ = lease.Release()
	}
	for _, live := range pages {
		live.cancel()
		<-live.done
	}
}
