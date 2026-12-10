package aistudio

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"sort"
	"testing"
	"time"
)

// referenceMergeModelSets 为改前的 mergeModelSets（逐份合并全部 sets），改前的实现，只作对照
func referenceMergeModelSets(sets [][]Model) []Model {
	merged := make([]Model, 0)
	positions := make(map[string]int)
	repeated := make([]bool, 0)
	for _, set := range sets {
		for _, model := range set {
			position, exists := positions[model.ID]
			if !exists {
				positions[model.ID] = len(merged)
				merged = append(merged, cloneModels([]Model{model})[0])
				repeated = append(repeated, false)
				continue
			}
			mergeModelInto(&merged[position], model)
			repeated[position] = true
		}
	}
	for index := range merged {
		merged[index].Methods = unionStrings(nil, merged[index].Methods)
		for name, values := range merged[index].CapabilityOptions {
			merged[index].CapabilityOptions[name] = unionStrings(nil, values)
		}
		// mergeModels 只在模型重复出现时才对 AccessModes 做并集（排序去重），这里保持一致
		if repeated[index] {
			merged[index].AccessModes = unionInt64(nil, merged[index].AccessModes)
		}
	}
	sort.Slice(merged, func(left int, right int) bool {
		return merged[left].ID < merged[right].ID
	})
	return merged
}

// mergeTestModel 返回一个随机的目录模型：ID 取自很小的集合（同一份目录里也会重复），每个字段都随机取 nil、空或几种值，
// token 上限偶尔为负
func mergeTestModel(rng *rand.Rand) Model {
	pick := func(values ...string) []string {
		switch rng.IntN(4) {
		case 0:
			return nil
		case 1:
			return []string{}
		}
		result := make([]string, 0, 3)
		for range 1 + rng.IntN(3) {
			result = append(result, values[rng.IntN(len(values))])
		}
		return result
	}
	limit := func() int64 {
		if rng.IntN(25) == 0 {
			return -1
		}
		return []int64{0, 0, 100, 200, 300}[rng.IntN(5)]
	}
	model := Model{
		ID:                fmt.Sprintf("merge-%d", rng.IntN(6)),
		Methods:           pick("generateContent", "countTokens", "embedContent"),
		InputTokenLimit:   limit(),
		OutputTokenLimit:  limit(),
		Paid:              rng.IntN(4) == 0,
		BuildUnary:        rng.IntN(4) == 0,
		ExtraHighThinking: rng.IntN(4) == 0,
		Channels:          pick("playground", "build"),
	}
	if rng.IntN(2) == 0 {
		model.Name = fmt.Sprintf("name-%d", rng.IntN(3))
	}
	if rng.IntN(2) == 0 {
		model.Description = fmt.Sprintf("description-%d", rng.IntN(3))
	}
	if rng.IntN(5) == 0 {
		model.Unavailable = ModelUnavailableNoMethods
	}
	switch rng.IntN(4) {
	case 0:
	case 1:
		model.Capabilities = map[string]bool{}
	default:
		model.Capabilities = map[string]bool{}
		for range 1 + rng.IntN(3) {
			model.Capabilities[[]string{"chat_model", "thinking", "image_generation"}[rng.IntN(3)]] = rng.IntN(2) == 0
		}
	}
	switch rng.IntN(4) {
	case 0:
	case 1:
		model.CapabilityOptions = map[string][]string{}
	default:
		model.CapabilityOptions = map[string][]string{}
		for range 1 + rng.IntN(2) {
			model.CapabilityOptions[[]string{"aliases", "voices"}[rng.IntN(2)]] = pick("a", "b", "c")
		}
	}
	switch rng.IntN(4) {
	case 0:
	case 1:
		model.AccessModes = []int64{}
	default:
		for range 1 + rng.IntN(3) {
			model.AccessModes = append(model.AccessModes, []int64{1, 3, 4}[rng.IntN(3)])
		}
	}
	return model
}

// mergeTestSets 返回随机的 sets：从几份目录切片里按随机顺序重复取（与按内容共用后上万个账户的 sets 相同），夹着 nil 与空切片
func mergeTestSets(rng *rand.Rand) [][]Model {
	pool := make([][]Model, 1+rng.IntN(5))
	for index := range pool {
		pool[index] = make([]Model, rng.IntN(6))
		for position := range pool[index] {
			pool[index][position] = mergeTestModel(rng)
		}
	}
	sets := make([][]Model, rng.IntN(13))
	for index := range sets {
		switch rng.IntN(10) {
		case 0:
			sets[index] = nil
		case 1:
			sets[index] = []Model{}
		default:
			sets[index] = pool[rng.IntN(len(pool))]
		}
	}
	return sets
}

// cloneMergeSets 深拷贝 sets（保持哪几份相同：同一份切片拷贝成同一份新切片）
func cloneMergeSets(sets [][]Model) [][]Model {
	type sliceKey struct {
		first  *Model
		length int
	}
	copies := make(map[sliceKey][]Model)
	result := make([][]Model, len(sets))
	for index, set := range sets {
		if set == nil {
			continue
		}
		key := sliceKey{catalogIdentity(set), len(set)}
		if _, done := copies[key]; !done || len(set) == 0 {
			copies[key] = exactModelsCopy(set)
		}
		result[index] = copies[key]
	}
	return result
}

// exactModelsCopy 深拷贝目录，每个切片与映射都保持 nil 与空的区别（cloneAccountModels 会把空的方法、访问模式与能力选项值规范成 nil）
func exactModelsCopy(models []Model) []Model {
	clone := func(values []string) []string {
		if values == nil {
			return nil
		}
		return append([]string{}, values...)
	}
	result := make([]Model, len(models))
	for index, model := range models {
		result[index] = model
		result[index].Methods = clone(model.Methods)
		result[index].Channels = clone(model.Channels)
		if model.AccessModes != nil {
			result[index].AccessModes = append([]int64{}, model.AccessModes...)
		}
		if model.Capabilities != nil {
			result[index].Capabilities = make(map[string]bool, len(model.Capabilities))
			for key, value := range model.Capabilities {
				result[index].Capabilities[key] = value
			}
		}
		if model.CapabilityOptions != nil {
			result[index].CapabilityOptions = make(map[string][]string, len(model.CapabilityOptions))
			for key, values := range model.CapabilityOptions {
				result[index].CapabilityOptions[key] = clone(values)
			}
		}
	}
	return result
}

// checkMergeMatchesReference 核对按切片身份去重的合并与改前逐份合并的结果（reflect.DeepEqual 与 JSON）相同，且不改动入参
func checkMergeMatchesReference(t testing.TB, sets [][]Model, label string) {
	t.Helper()
	before := cloneMergeSets(sets)
	want := referenceMergeModelSets(cloneMergeSets(sets))
	got := mergeModelSets(sets)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s：去重合并与改前不同\n得到 %#v\n改前 %#v", label, got, want)
	}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal(want)
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("%s：JSON 不同\n得到 %s\n改前 %s", label, gotJSON, wantJSON)
	}
	if !reflect.DeepEqual(sets, before) {
		t.Fatalf("%s：合并改动了入参", label)
	}
}

// TestMergeModelSetsDedupeMatchesReference 2 万组随机 sets（几份切片按随机顺序重复出现，夹着 nil 与空切片，偶尔有负数上限）上，
// 按切片身份去重的 mergeModelSets 与改前逐份合并的结果完全相同
func TestMergeModelSetsDedupeMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261210, 0x5eed))
	cases := 20000
	if raceEnabled {
		cases = 4000
	}
	for index := 0; index < cases; index++ {
		checkMergeMatchesReference(t, mergeTestSets(rng), fmt.Sprintf("第 %d 组", index))
	}
}

// FuzzMergeModelSetsDedupe 与 TestMergeModelSetsDedupeMatchesReference 相同，种子由模糊输入给出
func FuzzMergeModelSetsDedupe(f *testing.F) {
	for _, seed := range []uint64{1, 2, 3, 20261210} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) {
		rng := rand.New(rand.NewPCG(seed, seed>>1|1))
		checkMergeMatchesReference(t, mergeTestSets(rng), fmt.Sprintf("种子 %d", seed))
	})
}

// TestMergeModelSetsNegativeLimitFallback 上限都不为正时 minimumPositive 取后一个，结果与顺序和重复有关：
// [S1(0), S2(-1), S1(0)] 逐份合并为 0，只合并一次 S1 会得到 -1；出现负数时退回逐份合并
func TestMergeModelSetsNegativeLimitFallback(t *testing.T) {
	first := []Model{{ID: "merge-alpha", Methods: []string{"generateContent"}}}
	second := []Model{{ID: "merge-alpha", Methods: []string{"generateContent"}, InputTokenLimit: -1, OutputTokenLimit: -1}}
	sets := [][]Model{first, second, first}
	merged := mergeModelSets(sets)
	if len(merged) != 1 || merged[0].InputTokenLimit != 0 || merged[0].OutputTokenLimit != 0 {
		t.Fatalf("合并结果 %+v，期望上限为 0", merged)
	}
	checkMergeMatchesReference(t, sets, "负数上限")
}

// TestMergeModelSetsDuplicateMarksRepeated 只出现在重复切片里的模型同样按出现过不止一次处理：访问模式 [4,3,3] 合并为 [3,4]
func TestMergeModelSetsDuplicateMarksRepeated(t *testing.T) {
	shared := []Model{{ID: "merge-alpha", Methods: []string{"generateContent"}, AccessModes: []int64{4, 3, 3}}}
	other := []Model{{ID: "merge-beta", Methods: []string{"generateContent"}, AccessModes: []int64{4, 3}}}
	sets := [][]Model{shared, other, shared}
	merged := mergeModelSets(sets)
	if len(merged) != 2 || !slices.Equal(merged[0].AccessModes, []int64{3, 4}) || !slices.Equal(merged[1].AccessModes, []int64{4, 3}) {
		t.Fatalf("合并结果 %+v：重复切片里的模型访问模式应排序去重，只出现一次的不变", merged)
	}
	checkMergeMatchesReference(t, sets, "重复切片")
}

// referenceBuildOnlyModelsLocked 为改前的 buildOnlyModelsLocked（逐个账户处理 Build 目录），改前的实现，只作对照
func referenceBuildOnlyModelsLocked(p *AccountPool) []Model {
	if !p.channelEnabledLocked(ChannelBuild) {
		return nil
	}
	var models []Model
	seen := make(map[string]struct{})
	for _, account := range p.accounts {
		if account == nil || !account.Config.Enabled || len(account.buildModels) == 0 {
			continue
		}
		generates := accountBuildGeneratesLocked(account)
		for _, model := range account.buildModels {
			if _, exists := seen[model.ID]; exists {
				continue
			}
			if _, exists := p.playgroundModelLocked(model.ID); exists {
				continue
			}
			if _, generate := generates[model.ID]; !generate || buildRequiresSpecialTool(model.ID) {
				continue
			}
			seen[model.ID] = struct{}{}
			models = append(models, cloneAccountModels([]Model{model})[0])
		}
	}
	return models
}

// buildOnlyTestPool 返回 Build 已启用的内存账户池：Playground 目录有两种（重叠 Build 目录的一部分 ID，部分账户没有），
// Build 目录按组共用（两份共用切片）、部分各自一份（含与共用切片长度相同、内容不同的），部分没有或为空，部分账户停用；
// 含不可生成与 computer-use 模型
func buildOnlyTestPool(t testing.TB, count int) *AccountPool {
	t.Helper()
	playground := func(variant int) []Model {
		ids := []string{"build-overlap-0", "build-overlap-1", "build-overlap-2", "build-overlap-3", "build-overlap-4", "playground-only"}
		if variant == 1 {
			ids = []string{"build-overlap-0", "build-overlap-1", "playground-other"}
		}
		models := make([]Model, 0, len(ids))
		for _, id := range ids {
			models = append(models, Model{ID: id, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}})
		}
		return models
	}
	build := func(group int) []Model {
		generate := func(id string) Model {
			return Model{ID: id, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true}}
		}
		switch group {
		case 0:
			return []Model{
				generate("build-overlap-0"), generate("build-overlap-3"), generate("build-only-1"), generate("build-only-2"),
				{ID: "build-embedding", Methods: []string{"embedContent"}}, generate("build-computer-use-preview"),
			}
		case 1:
			return []Model{generate("build-overlap-4"), generate("build-only-3"), generate("build-overlap-1")}
		case 2:
			return []Model{generate("build-only-4"), generate("build-overlap-2")}
		default:
			// 与第 1 组长度相同、内容不同
			return []Model{generate("build-only-5"), generate("build-overlap-3"), generate("build-only-3")}
		}
	}
	shared := [][]Model{cloneAccountModels(build(0)), cloneAccountModels(build(1))}
	accounts := make([]*Account, 0, count)
	for index := 0; index < count; index++ {
		account := indexTestAccount(fmt.Sprintf("build-only-%04d@example.com", index), BenefitTierFree, nil)
		switch index % 7 {
		case 0, 1, 2:
			account.buildModels = shared[0]
		case 3:
			account.buildModels = shared[1]
		case 4:
			account.buildModels = cloneAccountModels(build(index % 4))
		case 5:
			account.buildModels = []Model{}
		}
		switch index % 5 {
		case 0, 1:
			account.Models = cloneAccountModels(playground(0))
		case 2:
			account.Models = cloneAccountModels(playground(1))
		}
		account.Config.Enabled = index%11 != 10
		accounts = append(accounts, account)
	}
	pool := NewAccountPool(accounts, 2)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	return pool
}

// playgroundIndexState 为 Playground 索引的状态（对照时先跑改前的实现、恢复后再跑新的）
type playgroundIndexState struct {
	index   map[string]Model
	version uint64
	builtAt time.Time
	catalog uint64
}

func savePlaygroundIndexLocked(p *AccountPool) playgroundIndexState {
	return playgroundIndexState{index: p.playgroundIndex, version: p.playgroundIndexVersion, builtAt: p.playgroundIndexBuiltAt, catalog: p.catalogVersion}
}

func restorePlaygroundIndexLocked(p *AccountPool, state playgroundIndexState) {
	p.playgroundIndex, p.playgroundIndexVersion, p.playgroundIndexBuiltAt, p.catalogVersion = state.index, state.version, state.builtAt, state.catalog
}

// TestBuildOnlyModelsDedupeMatchesReference 按切片身份跳过已处理的 Build 目录后，结果（reflect.DeepEqual 与 JSON）与改前逐个账户处理相同，
// 之后的 Playground 索引版本也相同：账户不超过 200 个与超过 200 个（索引重建节流）两种账户池，索引为最新、落后且节流未到、
// 落后且已到期三种状态（落后时 Playground 目录已去掉 Build 目录里的两个模型，旧索引与重建后的索引结论不同）
func TestBuildOnlyModelsDedupeMatchesReference(t *testing.T) {
	for _, count := range []int{150, 260} {
		for _, state := range []string{"最新", "落后、节流未到", "落后、已到期"} {
			pool := buildOnlyTestPool(t, count)
			pool.mu.Lock()
			pool.ensurePlaygroundIndexLocked()
			if state != "最新" {
				// Playground 目录换成另一种（去掉 build-overlap-3、build-overlap-4）：旧索引仍有它们
				for _, account := range pool.accounts {
					if len(account.Models) > 0 {
						account.Models = cloneAccountModels(account.Models[:3])
					}
				}
				pool.catalogVersion++
				pool.playgroundIndexBuiltAt = time.Now().Add(time.Hour)
				if state == "落后、已到期" {
					pool.playgroundIndexBuiltAt = time.Now().Add(-time.Hour)
				}
			}
			saved := savePlaygroundIndexLocked(pool)
			want := referenceBuildOnlyModelsLocked(pool)
			wantVersion := pool.playgroundIndexVersion
			restorePlaygroundIndexLocked(pool, saved)
			got := pool.buildOnlyModelsLocked()
			gotVersion := pool.playgroundIndexVersion
			pool.mu.Unlock()
			label := fmt.Sprintf("%d 个账户，索引%s", count, state)
			if !reflect.DeepEqual(got, want) || gotVersion != wantVersion {
				t.Fatalf("%s：结果 %v（索引版本 %d），改前 %v（%d）", label, modelIDs(got), gotVersion, modelIDs(want), wantVersion)
			}
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(want)
			if string(gotJSON) != string(wantJSON) {
				t.Fatalf("%s：JSON 不同", label)
			}
			if len(want) == 0 {
				t.Fatalf("%s：夹具应列出 Build 独有模型", label)
			}
		}
	}
}

// TestBuildSliceRepeatPredicate buildOnlyModelsLocked 只在“查索引不会重建、索引与处理时同一版本”时跳过已处理的切片：
// 索引不存在、版本不同、落后且已到期（含账户不超过 200 个时落后即到期）都不跳过；最新、落后且节流未到时跳过。
// 一次调用里节流期限只会因墙钟走过而到期，对照测试碰不到这几种组合，这里直接核对判断条件
func TestBuildSliceRepeatPredicate(t *testing.T) {
	for _, count := range []int{150, 260} {
		pool := buildOnlyTestPool(t, count)
		pool.mu.Lock()
		check := func(label string, version uint64, want bool) {
			t.Helper()
			if got := pool.buildSliceRepeatLocked(version); got != want {
				pool.mu.Unlock()
				t.Fatalf("%d 个账户，%s：跳过=%v，期望 %v", count, label, got, want)
			}
		}
		pool.playgroundIndex = nil
		check("索引不存在", pool.playgroundIndexVersion, false)
		pool.ensurePlaygroundIndexLocked()
		version := pool.playgroundIndexVersion
		check("最新", version, true)
		check("版本不同", version+1, false)
		pool.catalogVersion++
		pool.playgroundIndexBuiltAt = time.Now().Add(time.Hour)
		check("落后、节流未到", version, count > playgroundIndexThrottleAccounts)
		pool.playgroundIndexBuiltAt = time.Now().Add(-time.Hour)
		check("落后、已到期", version, false)
		pool.mu.Unlock()
	}
}
