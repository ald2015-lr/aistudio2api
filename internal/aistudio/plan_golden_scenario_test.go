package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// 试用档金样 A 的场景与快照（设计第八节）：只用改动前就有的接口，原样放进改动前的代码树里运行（PLAN_GOLDEN_WRITE=1）生成
// testdata/plan_golden_a.json。试用档记录直接写进账户目录的 runtime-state.json（改动前的代码读运行态时忽略不认识的字段），
// 改动后的代码读到它们：TRIAL_PLAN_MODE=off 时快照与金样逐格相同，learn 时恰好只少“试用档号 × 被挡模型 × generateContent”的格，
// 补充池成员按规则增加（比较见 plan_limits_test.go 的 TestPlanGoldenOffMatchesBefore、TestPlanGoldenLearnOnlyBlockedCells）

// planGoldenModels 为场景里的模型：neon 与 3-pro-image 只在 Playground，argon 只在 Build（Pro、Ultra 的 Build 目录），carbon 只限 Ultra，
// 另有视频、Live 与 embedContent 专用的模型
var planGoldenModels = []string{
	"gemini-flash-latest", "gemini-3-flash", "gemini-4-neon", "gemini-3-pro-image", "gemini-4-carbon",
	"gemini-4-argon", "gemini-3.1-pro-preview", "veo-x", "gemini-live-x", "text-embedding-x",
}

// planGoldenMethods 与 planGoldenFlags 为快照逐格核对的方法与选号限定
var (
	planGoldenMethods = []string{"generateContent", "countTokens", "bidiGenerateContent", "predictLongRunning", "embedContent"}
	planGoldenFlags   = []string{"", "PlaygroundOnly", "BuildOnly"}
	planGoldenPools   = []PoolScope{PoolScopeNormal, PoolScopePro, PoolScopeUltra, PoolScopeExtra, PoolScopeAll}
)

// planGoldenAccount 为场景里的一个账户：权益、Playground 目录里的模型、有没有 Build 目录、运行态里的冷却与试用档记录（JSON 片段，时间相对 now）
type planGoldenAccount struct {
	id        string
	tier      BenefitTier
	models    []string
	build     bool
	cooldowns map[string]time.Duration
	limits    map[string]planGoldenLimit
}

// planGoldenLimit 为写进运行态的一格试用档记录：short 为暂挡、recheck 为待复查、age 为最近一次被拒距 now 多久、hold 为暂挡还剩多久
type planGoldenLimit struct {
	short, recheck bool
	age, hold      time.Duration
}

// planGoldenAccounts 返回场景里的账户（Free、Plus、付费 Pro、试用档 Pro（长记录与 Build 独有模型）、暂挡中的 Pro、待复查的 Pro、
// 有冷却的 Pro、付费 Ultra、试用档 Ultra）
func planGoldenAccounts() []planGoldenAccount {
	common := []string{"gemini-flash-latest", "gemini-3-flash", "gemini-3.1-pro-preview", "veo-x", "gemini-live-x", "text-embedding-x"}
	paid := append(slices.Clone(common), "gemini-4-neon")
	return []planGoldenAccount{
		{id: "plan-free@example.com", tier: BenefitTierFree, models: common,
			limits: map[string]planGoldenLimit{"gemini-3-flash": {age: time.Hour}}},
		{id: "plan-plus@example.com", tier: BenefitTierPlus, models: common},
		{id: "plan-pro-paid@example.com", tier: BenefitTierPro, models: paid, build: true},
		{id: "plan-pro-trial@example.com", tier: BenefitTierPro, models: append(slices.Clone(paid), "gemini-3-pro-image"), build: true,
			limits: map[string]planGoldenLimit{
				"gemini-4-neon": {age: time.Hour}, "gemini-3-pro-image": {age: 2 * time.Hour}, "build:gemini-4-argon": {age: time.Hour},
			}},
		{id: "plan-pro-short@example.com", tier: BenefitTierPro, models: paid, build: true,
			limits: map[string]planGoldenLimit{"gemini-4-neon": {short: true, age: 10 * time.Minute, hold: 50 * time.Minute}}},
		{id: "plan-pro-recheck@example.com", tier: BenefitTierPro, models: paid, build: true,
			limits: map[string]planGoldenLimit{"gemini-4-neon": {recheck: true, age: 8 * 24 * time.Hour}}},
		{id: "plan-pro-cool@example.com", tier: BenefitTierPro, models: paid, build: true,
			cooldowns: map[string]time.Duration{"gemini-3-flash": 3 * time.Hour}},
		{id: "plan-ultra-paid@example.com", tier: BenefitTierUltra, models: append(slices.Clone(paid), "gemini-4-carbon"), build: true},
		{id: "plan-ultra-trial@example.com", tier: BenefitTierUltra, models: append(slices.Clone(paid), "gemini-4-carbon"), build: true,
			limits: map[string]planGoldenLimit{"gemini-4-neon": {age: time.Hour}}},
	}
}

// planGoldenCatalogModel 返回模型在 Playground 目录里的一行
func planGoldenCatalogModel(id string) Model {
	model := Model{ID: id, Capabilities: map[string]bool{}}
	switch id {
	case "veo-x":
		model.Methods = []string{"predictLongRunning"}
	case "gemini-live-x":
		model.Methods = []string{"bidiGenerateContent", "countTokens"}
	case "text-embedding-x":
		model.Methods = []string{"embedContent"}
	default:
		model.Methods = []string{"generateContent", "countTokens"}
		model.Capabilities["chat_model"] = true
	}
	switch id {
	case "gemini-4-neon", "gemini-3-pro-image":
		model.AccessModes = []int64{1, 3}
	case "gemini-4-carbon":
		model.AccessModes = []int64{1, 4}
	}
	return model
}

// planGoldenRuntime 返回账户运行态文件的内容（冷却与试用档记录，时间相对 now）
func planGoldenRuntime(account planGoldenAccount, now time.Time) []byte {
	cooldowns := map[string]any{}
	for key, remaining := range account.cooldowns {
		cooldowns[key] = map[string]any{"until": now.Add(remaining).UTC(), "reason": "每日限额（测试）"}
	}
	limits := map[string]any{}
	for key, limit := range account.limits {
		last := now.Add(-limit.age).UTC()
		entry := map[string]any{"first_at": last, "last_at": last, "count": 1, "source": "403"}
		switch {
		case limit.short:
			entry["short"], entry["until"] = true, now.Add(limit.hold).UTC()
		case limit.recheck:
			entry["recheck"], entry["until"] = true, last.Add(7*24*time.Hour)
		default:
			entry["until"] = last.Add(7 * 24 * time.Hour)
		}
		limits[key] = entry
	}
	value := map[string]any{"cooldowns": cooldowns}
	if len(limits) > 0 {
		value["plan_limits"] = limits
	}
	data, _ := json.MarshalIndent(value, "", "  ")
	return data
}

// planGoldenPool 按场景建账户池：PRO_POOL 开、两个上游通道、补充池（含 Ultra）开、默认权益规则
func planGoldenPool(t *testing.T, now time.Time) *AccountPool {
	t.Helper()
	store := NewAccountStore(t.TempDir())
	pool := NewAccountPool(nil, 2)
	t.Cleanup(pool.WaitBackground)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	pool.SetPoolRules(false, true)
	pool.SetModelTierRules([]string{"gemini-4-carbon"}, []string{"gemini-3.1-pro-preview"})
	pool.SetExtraPoolRules(ExtraPoolRules{Enabled: true, IncludeUltra: true, DefaultPaid: true})
	for _, spec := range planGoldenAccounts() {
		account, publish, err := store.Create(DefaultAccountConfig(spec.id), testStorageState("OLD"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(account.RuntimePath, planGoldenRuntime(spec, now), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := pool.Add(account); err != nil {
			t.Fatal(err)
		}
		if err := publish.Release(); err != nil {
			t.Fatal(err)
		}
		catalog := make([]Model, 0, len(spec.models))
		for _, id := range spec.models {
			catalog = append(catalog, planGoldenCatalogModel(id))
		}
		if err := pool.SetCatalog(spec.id, spec.tier, catalog); err != nil {
			t.Fatal(err)
		}
		if spec.build {
			build := []Model{
				{ID: "gemini-flash-latest", Methods: []string{"generateContent", "countTokens"}},
				{ID: "gemini-4-argon", Methods: []string{"generateContent", "countTokens"}},
			}
			if err := pool.SetBuildCatalog(spec.id, build); err != nil {
				t.Fatal(err)
			}
		}
	}
	return pool
}

// planGoldenSnapshot 为金样 A 的快照：cells 为“号池|模型|方法|限定”一行里各账户的格：E（能接）、C（能接但在冷却）、-（不能接）或错误类别；
// models 为各号池的模型列表；reports 为各号池各模型 generateContent 不限定通道时没有候选的核对结果（原有字段）；extra 为补充池成员
// （进入口径）与全部账户的留存判断；status 为账户状态（原有字段与冷却键）
type planGoldenSnapshot struct {
	Cells   map[string]string           `json:"cells"`
	Models  map[string][]string         `json:"models"`
	Reports map[string]planGoldenReport `json:"reports"`
	Extra   []string                    `json:"extra"`
	Stay    map[string]string           `json:"stay"`
	Status  map[string]planGoldenStatus `json:"status"`
}

// planGoldenReport 为核对结果里改动前就有的字段
type planGoldenReport struct {
	Listed, Disabled, NotReady, Scoped, Servable, Tier, Method, Unsupported int
	ModelListed                                                             bool
	Reason                                                                  string
}

// planGoldenStatus 为账户状态里改动前就有的字段
type planGoldenStatus struct {
	State     string
	Pool      string
	Tier      string
	Models    []string
	Cooldowns []string
}

// planGoldenScopeName 返回号池在快照里的写法
func planGoldenScopeName(scope PoolScope) string {
	return fmt.Sprintf("pool%d", int(scope))
}

// planGoldenCellKey 返回快照一行的键（号池、模型、方法、限定）：一行按 planGoldenAccounts 的顺序列出各账户的格，以空格分隔
func planGoldenCellKey(scope PoolScope, model, method, flag string) string {
	return strings.Join([]string{planGoldenScopeName(scope), model, method, flag}, "|")
}

// planGoldenSelection 返回一格的选择条件
func planGoldenSelection(pool PoolScope, model, method, flag, accountID string) AccountSelection {
	selection := AccountSelection{ModelID: model, Method: method, AccountID: accountID, Pool: pool}
	switch flag {
	case "PlaygroundOnly":
		selection.PlaygroundOnly = true
	case "BuildOnly":
		selection.BuildOnly = true
	}
	return selection
}

// planGoldenErrorKind 把选号错误归成稳定的类别（错误文本里有版本号等）
func planGoldenErrorKind(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrModelNotFound):
		return "missing"
	case errors.Is(err, ErrNoEligibleAccount):
		return "none"
	default:
		return "err"
	}
}

// takePlanGoldenSnapshot 逐格取快照：每格是指定账户、指定号池的一次分类（与请求路径同一个判断：启用、就绪、号池、通道支持与冷却）
func takePlanGoldenSnapshot(t *testing.T, p *AccountPool, now time.Time) planGoldenSnapshot {
	t.Helper()
	snapshot := planGoldenSnapshot{
		Cells: map[string]string{}, Models: map[string][]string{}, Reports: map[string]planGoldenReport{},
		Stay: map[string]string{}, Status: map[string]planGoldenStatus{},
	}
	accounts := planGoldenAccounts()
	catalog := make([]Model, 0, len(planGoldenModels))
	for _, id := range planGoldenModels {
		catalog = append(catalog, planGoldenCatalogModel(id))
	}
	for _, scope := range planGoldenPools {
		ctx := ContextWithPoolScope(context.Background(), scope)
		for _, model := range planGoldenModels {
			for _, method := range planGoldenMethods {
				for _, flag := range planGoldenFlags {
					cells := make([]string, 0, len(accounts))
					for _, account := range accounts {
						groups, err := p.ClassifyCandidates(ctx, planGoldenSelection(scope, model, method, flag, account.id), nil)
						cell := "-"
						switch {
						case err != nil:
							cell = "x:" + planGoldenErrorKind(err)
						case candidateGroupCount(groups) > 0:
							cell = "E"
						case groups.Eligible:
							cell = "C"
						}
						cells = append(cells, cell)
					}
					snapshot.Cells[planGoldenCellKey(scope, model, method, flag)] = strings.Join(cells, " ")
				}
			}
			report := p.NoCandidateReport(AccountSelection{ModelID: model, Method: "generateContent", Pool: scope})
			snapshot.Reports[planGoldenScopeName(scope)+"|"+model] = planGoldenReport{
				Listed: report.Listed, Disabled: report.Disabled, NotReady: report.NotReady, Scoped: report.Scoped,
				Servable: report.Servable, Tier: report.Tier, Method: report.Method, Unsupported: report.Unsupported,
				ModelListed: report.ModelListed, Reason: report.UnlistedReason(),
			}
		}
		listed := []string{}
		for _, model := range p.EligibleModelsIn(scope, catalog) {
			listed = append(listed, model.ID)
		}
		sort.Strings(listed)
		snapshot.Models[planGoldenScopeName(scope)] = listed
	}
	usable := []string{"gemini-flash-latest"}
	snapshot.Extra = []string{}
	for _, member := range p.ExtraMembers(now, 15*time.Minute, usable) {
		snapshot.Extra = append(snapshot.Extra, member.ID)
	}
	sort.Strings(snapshot.Extra)
	ids := make([]string, 0, len(accounts))
	for _, account := range accounts {
		ids = append(ids, account.id)
	}
	for id, exit := range p.ExtraMemberStates(ids, now, 0, usable) {
		snapshot.Stay[id] = fmt.Sprint(int(exit))
	}
	for _, status := range p.Status() {
		keys := []string{}
		for key, cooldown := range status.Cooldowns {
			if cooldown.Active(now) {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		snapshot.Status[status.ID] = planGoldenStatus{
			State: string(status.State), Pool: status.Pool, Tier: status.BenefitTier, Models: status.Models, Cooldowns: keys,
		}
	}
	return snapshot
}

// planGoldenPath 为金样文件
var planGoldenPath = filepath.Join("testdata", "plan_golden_a.json")

// TestPlanGoldenWrite 只在 PLAN_GOLDEN_WRITE=1 时运行：在改动前的代码树里生成金样 A
func TestPlanGoldenWrite(t *testing.T) {
	if os.Getenv("PLAN_GOLDEN_WRITE") != "1" {
		t.Skip("只在生成金样时运行")
	}
	now := time.Now()
	snapshot := takePlanGoldenSnapshot(t, planGoldenPool(t, now), now)
	data, err := json.MarshalIndent(snapshot, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(planGoldenPath, append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
