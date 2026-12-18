package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"math/rand/v2"
	"os"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// internTestCatalog 返回形状接近 ListModels 解析结果的合成 Playground 目录：models 个模型，每个模型带命名能力与 codes 个
// capability_code_N，能力选项总是非 nil（别名、部分模型的图片比例，第一个模型另有 30 个音色），部分模型限定访问模式或支持 Extra High。
// 每次调用都分配新的字符串与切片（与各账户各自解析的结果相同）；堆测试与基准共用
func internTestCatalog(models, codes int) []Model {
	catalog := make([]Model, 0, models)
	for index := 0; index < models; index++ {
		id := fmt.Sprintf("intern-model-%03d", index)
		capabilities := map[string]bool{
			"chat_model": true, "function_declarations": true, "thinking": index%2 == 0, "google_search": index%3 == 0,
		}
		for code := 0; code < codes; code++ {
			capabilities["capability_code_"+strconv.Itoa(100+code)] = true
		}
		options := map[string][]string{"aliases": {id + "-latest"}}
		if index%4 == 0 {
			options["image_aspect_ratios"] = []string{"1:1", "3:4", "4:3", "9:16", "16:9"}
		}
		if index == 0 {
			voices := make([]string, 0, 30)
			for voice := 0; voice < 30; voice++ {
				voices = append(voices, fmt.Sprintf("voice-%02d", voice))
			}
			options["voices"] = voices
		}
		var accessModes []int64
		switch index % 10 {
		case 1:
			accessModes = []int64{3}
		case 2:
			accessModes = []int64{4}
		}
		catalog = append(catalog, Model{
			ID: id, Name: fmt.Sprintf("Intern Model %03d", index), Description: fmt.Sprintf("Synthetic catalog entry %d for tests", index),
			Methods: []string{"generateContent", "countTokens"}, InputTokenLimit: 1048576, OutputTokenLimit: 65536,
			Capabilities: capabilities, CapabilityOptions: options, AccessModes: accessModes, ExtraHighThinking: index%5 == 0,
		})
	}
	return catalog
}

// internTestBuildRaw 返回 Gemini API models.list 的响应正文：models 个模型，前 overlap 个与 internTestCatalog 的模型同 ID
func internTestBuildRaw(models, overlap int) []byte {
	type listed struct {
		Name                       string   `json:"name"`
		DisplayName                string   `json:"displayName"`
		Description                string   `json:"description"`
		InputTokenLimit            int64    `json:"inputTokenLimit"`
		OutputTokenLimit           int64    `json:"outputTokenLimit"`
		SupportedGenerationMethods []string `json:"supportedGenerationMethods"`
		Thinking                   bool     `json:"thinking"`
	}
	entries := make([]listed, 0, models)
	for index := 0; index < models; index++ {
		id := fmt.Sprintf("intern-build-%03d", index)
		if index < overlap {
			id = fmt.Sprintf("intern-model-%03d", index)
		}
		entries = append(entries, listed{
			Name: "models/" + id, DisplayName: strings.ToUpper(id), Description: "Synthetic Build entry " + id,
			InputTokenLimit: 1048576, OutputTokenLimit: 65536,
			SupportedGenerationMethods: []string{"generateContent", "countTokens"}, Thinking: index%2 == 0,
		})
	}
	data, err := json.Marshal(map[string]any{"models": entries})
	if err != nil {
		panic(err)
	}
	return data
}

// internTestPool 返回只在内存中的账户池，账户都已初始化、没有目录
func internTestPool(t testing.TB, count int, tier BenefitTier) (*AccountPool, []string) {
	t.Helper()
	accounts := make([]*Account, 0, count)
	ids := make([]string, 0, count)
	for index := 0; index < count; index++ {
		id := fmt.Sprintf("intern-%04d@example.com", index)
		ids = append(ids, id)
		accounts = append(accounts, indexTestAccount(id, tier, nil))
	}
	return NewAccountPool(accounts, 2), ids
}

// internEntries 返回共用表里的全部条目（首元素地址 → 切片）与表的计数、门槛、轮次
func internEntries(p *AccountPool) (entries map[*Model][]Model, count int, limit int, epoch uint64) {
	table := &p.catalogInterns
	table.mu.Lock()
	defer table.mu.Unlock()
	entries = make(map[*Model][]Model)
	for _, bucket := range table.buckets {
		for _, entry := range bucket {
			entries[catalogIdentity(entry.models)] = entry.models
		}
	}
	return entries, table.count, table.limit, table.epoch
}

// internHas 判断共用表里有这一份切片（按身份）
func internHas(p *AccountPool, models []Model) bool {
	entries, _, _, _ := internEntries(p)
	entry, exists := entries[catalogIdentity(models)]
	return exists && len(entry) == len(models)
}

// internJunk 返回一份内容唯一的小目录
func internJunk(serial *int) []Model {
	*serial++
	return []Model{{ID: fmt.Sprintf("intern-junk-%06d", *serial), Methods: []string{"generateContent"}}}
}

// internSweepOnce 不断加入唯一的小目录（不存到账户上），直到清理一次，返回加入的个数
func internSweepOnce(t testing.TB, p *AccountPool, serial *int) int {
	t.Helper()
	_, _, _, epoch := internEntries(p)
	for inserted := 1; inserted <= 10_000; inserted++ {
		p.internCatalog(internJunk(serial))
		if _, _, _, now := internEntries(p); now != epoch {
			return inserted
		}
	}
	t.Fatal("加入 1 万份目录也没有清理")
	return 0
}

// accountCatalogIdentities 返回各账户 Playground 与 Build 目录的身份
func accountCatalogIdentities(p *AccountPool) map[string][2]*Model {
	p.mu.Lock()
	defer p.mu.Unlock()
	identities := make(map[string][2]*Model, len(p.accounts))
	for _, account := range p.accounts {
		identities[account.ID] = [2]*Model{catalogIdentity(account.Models), catalogIdentity(account.buildModels)}
	}
	return identities
}

// internHeld 返回账户池里各账户引用的目录（Playground 与 Build，按身份）
func internHeld(pool *AccountPool) map[*Model]struct{} {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	held := make(map[*Model]struct{})
	for _, account := range pool.accounts {
		for _, models := range [][]Model{account.Models, account.buildModels} {
			if first := catalogIdentity(models); first != nil {
				held[first] = struct{}{}
			}
		}
	}
	return held
}

// internBound 核对共用表的清理与大小（顺序调用时）。每个至多清理一次、清理之后不再加入的操作（一次 SetCatalog、SetBuildCatalog、
// RestoreCatalogs 或 internCatalog）之后调用 check：
//   - 没有清理时，表里最多 max(门槛 - 1, 上次清理后留下的条目数) 份。门槛只按有引用的条目算，清理后留下的（有引用的与上次清理以来
//     加入或命中过的）可以多于门槛，这时下一次加入新条目就再清理，所以门槛本身不是上限；
//   - 清理过时，表里每一份都是操作前或操作后有账户引用的（SetCatalog 在存到账户之前清理），或者是上次清理以来加入或命中过的
//     （轮次不早于清理前的一轮），没有多留；记下清理后留下的条目数
type internBound struct {
	epoch uint64
	kept  int                 // 上次清理后（或开始跟踪时）表里的条目数
	held  map[*Model]struct{} // 上次核对时各账户引用的目录
}

func newInternBound(pool *AccountPool) *internBound {
	_, count, _, epoch := internEntries(pool)
	return &internBound{epoch: epoch, kept: count, held: internHeld(pool)}
}

func (b *internBound) check(t testing.TB, pool *AccountPool, label string) {
	t.Helper()
	held := internHeld(pool)
	table := &pool.catalogInterns
	table.mu.Lock()
	count, limit, epoch := table.count, table.limit, table.epoch
	overstayed := 0
	for _, bucket := range table.buckets {
		for _, entry := range bucket {
			first := catalogIdentity(entry.models)
			_, before := b.held[first]
			_, now := held[first]
			if epoch == b.epoch+1 && !before && !now && entry.epoch+1 < epoch {
				overstayed++
			}
		}
	}
	table.mu.Unlock()
	switch epoch {
	case b.epoch:
		if count > max(max(limit, catalogInternMinLimit)-1, b.kept) {
			t.Fatalf("%s 之后共用表 %d 份，超过 max(门槛 %d - 1, 上次清理后留下的 %d)", label, count, max(limit, catalogInternMinLimit), b.kept)
		}
	case b.epoch + 1:
		if overstayed > 0 {
			t.Fatalf("%s 的清理留下了 %d 份既没有账户引用、上次清理以来也没有加入或命中过的目录", label, overstayed)
		}
		b.kept = count
	default:
		t.Fatalf("%s 清理了 %d 次，一次操作最多清理一次", label, epoch-b.epoch)
	}
	b.epoch, b.held = epoch, held
}

// TestInternCatalogSharesEqualContent 两份各自分配、内容相同的目录取得同一份共用切片，与原先存的 cloneAccountModels 深度相等，
// 不与入参共用；内容不同时各是一份
func TestInternCatalogSharesEqualContent(t *testing.T) {
	pool := NewAccountPool(nil, 1)
	first, second := internTestCatalog(8, 4), internTestCatalog(8, 4)
	sharedFirst := pool.internCatalog(first)
	sharedSecond := pool.internCatalog(second)
	if catalogIdentity(sharedFirst) != catalogIdentity(sharedSecond) || len(sharedFirst) != len(sharedSecond) {
		t.Fatal("内容相同的两份目录应取得同一份共用切片")
	}
	if catalogIdentity(sharedFirst) == catalogIdentity(first) || catalogIdentity(sharedFirst) == catalogIdentity(second) {
		t.Fatal("共用切片不应是入参本身")
	}
	if !reflect.DeepEqual(sharedFirst, cloneAccountModels(first)) {
		t.Fatal("共用切片应与 cloneAccountModels(入参) 深度相等")
	}
	other := internTestCatalog(8, 4)
	other[3].Description += " changed"
	if catalogIdentity(pool.internCatalog(other)) == catalogIdentity(sharedFirst) {
		t.Fatal("内容不同的目录不应共用")
	}
	if _, count, _, _ := internEntries(pool); count != 2 {
		t.Fatalf("共用表 %d 份，期望 2 份", count)
	}
}

// TestInternCatalogDoesNotAliasInput 取得共用切片后改动入参的每一部分，共用切片不变；共用切片的子切片容量等于长度
// （夹具含长度 17 与 19，cloneAccountModels 与 slices.Clone 在这两个长度上会多分配容量）
func TestInternCatalogDoesNotAliasInput(t *testing.T) {
	sequence := func(prefix string, length int) []string {
		values := make([]string, 0, length)
		for index := 0; index < length; index++ {
			values = append(values, fmt.Sprintf("%s-%02d", prefix, index))
		}
		return values
	}
	modes := func(length int) []int64 {
		values := make([]int64, 0, length)
		for index := 0; index < length; index++ {
			values = append(values, int64(index%5))
		}
		return values
	}
	input := []Model{
		{
			ID: "intern-alpha", Methods: sequence("method", 17), AccessModes: modes(19), Channels: sequence("channel", 17),
			Capabilities:      map[string]bool{"chat_model": true},
			CapabilityOptions: map[string][]string{"aliases": sequence("alias", 19), "voices": sequence("voice", 17), "empty": {}},
		},
		{
			ID: "intern-beta", Methods: sequence("method", 19), AccessModes: modes(17), Channels: sequence("channel", 19),
			Capabilities:      map[string]bool{"chat_model": false},
			CapabilityOptions: map[string][]string{"aliases": sequence("alias", 17)},
		},
	}
	overAllocated := false
	for _, model := range cloneAccountModels(input) {
		overAllocated = overAllocated || cap(model.Methods) > len(model.Methods) || cap(model.AccessModes) > len(model.AccessModes) ||
			cap(model.Channels) > len(model.Channels)
		for _, values := range model.CapabilityOptions {
			overAllocated = overAllocated || cap(values) > len(values)
		}
	}
	if !overAllocated {
		t.Fatal("夹具应让 cloneAccountModels 多分配容量，否则测不出容量裁剪")
	}
	pool := NewAccountPool(nil, 1)
	shared := pool.internCatalog(input)
	want := cloneAccountModels(shared)
	for index := range input {
		model := &input[index]
		model.Methods[0] = "poisoned"
		model.AccessModes[0] = -1
		model.Channels[0] = "poisoned"
		model.Capabilities["chat_model"] = !model.Capabilities["chat_model"]
		model.Capabilities["poisoned"] = true
		for key, values := range model.CapabilityOptions {
			if len(values) > 0 {
				values[0] = "poisoned"
			}
			model.CapabilityOptions[key] = append(values, "poisoned")
		}
		model.CapabilityOptions["poisoned"] = []string{"poisoned"}
	}
	if !reflect.DeepEqual(shared, want) {
		t.Fatal("改动入参不应改变共用切片")
	}
	for _, model := range shared {
		if cap(model.Methods) != len(model.Methods) || cap(model.AccessModes) != len(model.AccessModes) || cap(model.Channels) != len(model.Channels) {
			t.Fatalf("%s 的子切片容量应等于长度：Methods %d/%d AccessModes %d/%d Channels %d/%d", model.ID,
				len(model.Methods), cap(model.Methods), len(model.AccessModes), cap(model.AccessModes), len(model.Channels), cap(model.Channels))
		}
		for key, values := range model.CapabilityOptions {
			if cap(values) != len(values) {
				t.Fatalf("%s 的能力选项 %s 容量 %d、长度 %d", model.ID, key, cap(values), len(values))
			}
		}
	}
}

// internFieldBase 为逐字段区分测试的基准模型：每个切片与映射都非空
func internFieldBase() Model {
	return Model{
		ID: "intern-alpha", Name: "Intern Alpha", Description: "first", Methods: []string{"generateContent", "countTokens"},
		InputTokenLimit: 1000, OutputTokenLimit: 100, Capabilities: map[string]bool{"chat_model": true, "thinking": false},
		CapabilityOptions: map[string][]string{"aliases": {"intern-alpha-latest"}, "voices": {"one", "two"}},
		AccessModes:       []int64{3, 4}, Channels: []string{"playground"},
	}
}

// TestInternCatalogDistinguishesEveryField 按反射逐个字段改动（切片与映射另有 nil 与空两种）：两份目录取得同一份共用切片当且仅当
// 它们原先存的拷贝（cloneAccountModels）深度相等，即只在 cloneAccountModels 本来就抹平的地方（Methods、AccessModes 与能力选项值的
// nil 与空）共用；调换模型顺序同样分开。目录指纹相同（调换顺序、ExtraHighThinking 不同）时仍分开，账户各自保留顺序与标记
func TestInternCatalogDistinguishesEveryField(t *testing.T) {
	mutators := map[string][]func(*Model){
		"ID":          {func(model *Model) { model.ID = "intern-alpha-2" }},
		"Name":        {func(model *Model) { model.Name = "Intern Alpha 2" }},
		"Description": {func(model *Model) { model.Description = "second" }},
		"Methods": {
			func(model *Model) { model.Methods = []string{"generateContent", "embedContent"} },
			func(model *Model) { model.Methods = []string{"countTokens", "generateContent"} },
			func(model *Model) { model.Methods = nil },
			func(model *Model) { model.Methods = []string{} },
		},
		"InputTokenLimit":  {func(model *Model) { model.InputTokenLimit = 2000 }},
		"OutputTokenLimit": {func(model *Model) { model.OutputTokenLimit = 200 }},
		"Capabilities": {
			func(model *Model) { model.Capabilities["thinking"] = true },
			func(model *Model) { model.Capabilities["google_search"] = false },
			func(model *Model) { model.Capabilities = nil },
			func(model *Model) { model.Capabilities = map[string]bool{} },
		},
		"CapabilityOptions": {
			func(model *Model) { model.CapabilityOptions["voices"] = []string{"two", "one"} },
			func(model *Model) { model.CapabilityOptions = nil },
			func(model *Model) { model.CapabilityOptions = map[string][]string{} },
			func(model *Model) { model.CapabilityOptions["empty"] = nil },
			func(model *Model) { model.CapabilityOptions["empty"] = []string{} },
		},
		"AccessModes": {
			func(model *Model) { model.AccessModes = []int64{4, 3} },
			func(model *Model) { model.AccessModes = nil },
			func(model *Model) { model.AccessModes = []int64{} },
		},
		"Paid": {func(model *Model) { model.Paid = true }},
		"Channels": {
			func(model *Model) { model.Channels = []string{"build"} },
			func(model *Model) { model.Channels = nil },
			func(model *Model) { model.Channels = []string{} },
		},
		"BuildUnary":        {func(model *Model) { model.BuildUnary = true }},
		"Unavailable":       {func(model *Model) { model.Unavailable = ModelUnavailableNoMethods }},
		"ExtraHighThinking": {func(model *Model) { model.ExtraHighThinking = true }},
		"ImageEightK":       {func(model *Model) { model.ImageEightK = true }},
		"ImageDefaultSize":  {func(model *Model) { model.ImageDefaultSize = "2K" }},
		// 试用档计数只在管理页目录中设置，账户目录里总为 0（见 plan_status.go）
		"PlanLimitedAccounts": {func(model *Model) { model.PlanLimitedAccounts = 1 }},
		"PlanServingAccounts": {func(model *Model) { model.PlanServingAccounts = 1 }},
		"PlanBlockedAccounts": {func(model *Model) { model.PlanBlockedAccounts = 1 }},
	}
	modelType := reflect.TypeOf(Model{})
	if modelType.NumField() != len(mutators) {
		t.Fatalf("Model 有 %d 个字段，改动表有 %d 个：新增字段要补进改动表", modelType.NumField(), len(mutators))
	}
	for index := 0; index < modelType.NumField(); index++ {
		if _, exists := mutators[modelType.Field(index).Name]; !exists {
			t.Fatalf("字段 %s 没有改动", modelType.Field(index).Name)
		}
	}
	second := Model{ID: "intern-beta", Methods: []string{"generateContent"}}
	type variant struct {
		name    string
		catalog []Model
	}
	variants := []variant{{name: "base", catalog: []Model{internFieldBase(), second}}}
	fields := make([]string, 0, len(mutators))
	for field := range mutators {
		fields = append(fields, field)
	}
	sort.Strings(fields)
	for _, field := range fields {
		for index, mutate := range mutators[field] {
			model := internFieldBase()
			mutate(&model)
			variants = append(variants, variant{name: fmt.Sprintf("%s#%d", field, index), catalog: []Model{model, second}})
		}
	}
	variants = append(variants, variant{name: "order", catalog: []Model{second, internFieldBase()}})
	pool := NewAccountPool(nil, 1)
	shared := make([][]Model, len(variants))
	for index, current := range variants {
		shared[index] = pool.internCatalog(cloneModels(current.catalog))
	}
	for left := range variants {
		if !reflect.DeepEqual(shared[left], cloneAccountModels(variants[left].catalog)) {
			t.Fatalf("%s 的共用切片与 cloneAccountModels 不等", variants[left].name)
		}
		for right := left + 1; right < len(variants); right++ {
			same := catalogIdentity(shared[left]) == catalogIdentity(shared[right])
			want := reflect.DeepEqual(cloneAccountModels(variants[left].catalog), cloneAccountModels(variants[right].catalog))
			if same != want {
				t.Fatalf("%s 与 %s：共用=%v，原先存的拷贝深度相等=%v", variants[left].name, variants[right].name, same, want)
			}
		}
	}
	// 每个字段的第一个改动都与基准分开；nil 与空在 cloneAccountModels 保留的地方（能力、能力选项映射、Channels）分开
	byName := make(map[string][]Model, len(variants))
	for index, current := range variants {
		byName[current.name] = shared[index]
	}
	for _, field := range fields {
		if catalogIdentity(byName[field+"#0"]) == catalogIdentity(byName["base"]) {
			t.Fatalf("改动 %s 后仍与基准共用", field)
		}
	}
	for _, pair := range [][2]string{{"Capabilities#2", "Capabilities#3"}, {"CapabilityOptions#1", "CapabilityOptions#2"}, {"Channels#1", "Channels#2"}} {
		if catalogIdentity(byName[pair[0]]) == catalogIdentity(byName[pair[1]]) {
			t.Fatalf("%s 与 %s（nil 与空）不应共用", pair[0], pair[1])
		}
	}
	if catalogIdentity(byName["order"]) == catalogIdentity(byName["base"]) {
		t.Fatal("调换模型顺序后不应共用")
	}

	// 目录指纹忽略顺序与 ExtraHighThinking：指纹相同，共用切片不同
	base := []Model{internFieldBase(), second}
	swapped := []Model{second, internFieldBase()}
	flipped := []Model{internFieldBase(), second}
	flipped[0].ExtraHighThinking = true
	baseFingerprint, _ := accountCatalogFingerprint(BenefitTierFree, base)
	for name, catalog := range map[string][]Model{"调换顺序": swapped, "ExtraHighThinking": flipped} {
		fingerprint, err := accountCatalogFingerprint(BenefitTierFree, catalog)
		if err != nil || fingerprint != baseFingerprint {
			t.Fatalf("%s 的目录指纹应与基准相同（err=%v）", name, err)
		}
		if catalogIdentity(pool.internCatalog(cloneModels(catalog))) == catalogIdentity(pool.internCatalog(cloneModels(base))) {
			t.Fatalf("%s 的目录指纹相同，但不应共用", name)
		}
	}
	accounts, ids := internTestPool(t, 3, BenefitTierFree)
	for index, catalog := range [][]Model{base, swapped, flipped} {
		if err := accounts.SetCatalog(ids[index], BenefitTierFree, cloneModels(catalog)); err != nil {
			t.Fatal(err)
		}
	}
	accounts.mu.Lock()
	defer accounts.mu.Unlock()
	stored := make([][]Model, 0, len(ids))
	for index, catalog := range [][]Model{base, swapped, flipped} {
		models := accounts.byID[ids[index]].Models
		if !reflect.DeepEqual(models, cloneAccountModels(catalog)) {
			t.Fatalf("账户 %d 的目录顺序或标记不对", index)
		}
		stored = append(stored, models)
	}
	if catalogIdentity(stored[0]) == catalogIdentity(stored[1]) || catalogIdentity(stored[0]) == catalogIdentity(stored[2]) {
		t.Fatal("指纹相同、内容不同的账户目录不应共用")
	}
}

// TestInternCatalogEmptyIsNonNil 空目录取得非 nil 的空切片：SetBuildCatalog(nil) 与带 BuildSynced 的空 Build 恢复后账户算同步过 Build
func TestInternCatalogEmptyIsNonNil(t *testing.T) {
	pool := NewAccountPool(nil, 1)
	for name, models := range map[string][]Model{"nil": nil, "空": {}} {
		if shared := pool.internCatalog(models); shared == nil || len(shared) != 0 {
			t.Fatalf("%s 目录应取得非 nil 的空切片，实际 %#v", name, shared)
		}
	}
	accounts, ids := internTestPool(t, 2, BenefitTierFree)
	if missing := accounts.AccountsWithoutBuildCatalog(); len(missing) != 2 {
		t.Fatalf("还没有 Build 目录的账户 %v", missing)
	}
	if err := accounts.SetBuildCatalog(ids[0], nil); err != nil {
		t.Fatal(err)
	}
	if missing := accounts.AccountsWithoutBuildCatalog(); slices.Contains(missing, ids[0]) {
		t.Fatal("SetBuildCatalog(nil) 后账户应算同步过 Build")
	}
	if build, ok := accounts.BuildCatalogOf(ids[0]); !ok || len(build) != 0 {
		t.Fatalf("BuildCatalogOf = %v, %v", build, ok)
	}
	accounts.mu.Lock()
	restored := accounts.byID[ids[1]]
	restored.initializedAt = time.Time{}
	accounts.mu.Unlock()
	result := accounts.RestoreCatalogs([]CatalogRestore{{
		AccountID: ids[1], Tier: BenefitTierFree, Playground: []Model{{ID: "intern-alpha", Methods: []string{"generateContent"}}},
		Build: nil, BuildSynced: true,
	}})
	if len(result.Restored) != 1 {
		t.Fatalf("恢复结果 %+v", result)
	}
	if missing := accounts.AccountsWithoutBuildCatalog(); slices.Contains(missing, ids[1]) {
		t.Fatal("恢复空 Build 后账户应算同步过 Build")
	}
	if build, ok := accounts.BuildCatalogOf(ids[1]); !ok || len(build) != 0 {
		t.Fatalf("恢复空 Build 后 BuildCatalogOf = %v, %v", build, ok)
	}
}

// TestSetCatalogUnchangedKeepsSlice 内容相同的两次 SetCatalog 保留同一份切片与按切片缓存的索引，版本与资格的变化与原来相同；
// 恢复后同步相同内容得到恢复时的切片；只改权益时保留切片，预热模型与可生成模型数按新权益重算
func TestSetCatalogUnchangedKeepsSlice(t *testing.T) {
	catalog := func() []Model {
		return []Model{
			{ID: "intern-alpha", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
			{
				ID: "intern-ultra", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
				AccessModes: []int64{4},
			},
			{ID: "intern-beta", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		}
	}
	pool, ids := internTestPool(t, 2, BenefitTierFree)
	id := ids[0]
	if err := pool.SetCatalog(id, BenefitTierFree, catalog()); err != nil {
		t.Fatal(err)
	}
	type state struct {
		models      []Model
		index       uintptr
		catalog     uint64
		eligibility uint64
		generation  uint64
		access      map[string]ModelAccess
	}
	read := func() state {
		pool.mu.Lock()
		defer pool.mu.Unlock()
		account := pool.byID[id]
		accountModelLocked(account, "intern-alpha")
		return state{
			models: account.Models, index: reflect.ValueOf(account.modelIndex).Pointer(), catalog: pool.catalogVersion,
			eligibility: pool.eligibilityVersion, generation: account.modelAccessGeneration, access: cloneModelAccess(account.runtime.ModelAccess),
		}
	}
	pool.mu.Lock()
	pool.byID[id].runtime.ModelAccess["intern-alpha"] = ModelAccess{State: ModelAccessVerified, CheckedAt: time.Unix(100, 0).UTC()}
	pool.byID[id].runtime.ModelAccess["intern-beta"] = ModelAccess{State: ModelAccessVerified, CheckedAt: time.Unix(100, 0).UTC()}
	pool.mu.Unlock()
	before := read()
	if err := pool.SetCatalog(id, BenefitTierFree, catalog()); err != nil {
		t.Fatal(err)
	}
	after := read()
	if catalogIdentity(after.models) != catalogIdentity(before.models) || after.index != before.index {
		t.Fatal("内容相同的同步应保留切片与模型索引")
	}
	if after.catalog != before.catalog+1 || after.eligibility != before.eligibility || after.generation != before.generation {
		t.Fatalf("版本变化与原来不同：catalog %d→%d eligibility %d→%d generation %d→%d",
			before.catalog, after.catalog, before.eligibility, after.eligibility, before.generation, after.generation)
	}
	if len(after.access) != 2 {
		t.Fatalf("内容相同时模型资格应保留：%v", after.access)
	}
	changed := catalog()
	changed[0].Description = "changed"
	if err := pool.SetCatalog(id, BenefitTierFree, changed); err != nil {
		t.Fatal(err)
	}
	afterChange := read()
	if catalogIdentity(afterChange.models) == catalogIdentity(after.models) || afterChange.generation != after.generation+1 ||
		afterChange.eligibility != after.eligibility+1 {
		t.Fatal("目录项变化应换切片、目录代际与资格版本各加一")
	}
	if _, kept := afterChange.access["intern-alpha"]; kept || len(afterChange.access) != 1 {
		t.Fatalf("变化的目录项的模型资格应删掉、其余保留：%v", afterChange.access)
	}

	// 恢复后同步相同内容：得到恢复时的切片
	restoredID := ids[1]
	pool.mu.Lock()
	pool.byID[restoredID].initializedAt = time.Time{}
	pool.mu.Unlock()
	if result := pool.RestoreCatalogs([]CatalogRestore{{AccountID: restoredID, Tier: BenefitTierFree, Playground: catalog()}}); len(result.Restored) != 1 {
		t.Fatalf("恢复结果 %+v", result)
	}
	restored := accountCatalogIdentities(pool)[restoredID][0]
	if err := pool.SetCatalog(restoredID, BenefitTierFree, catalog()); err != nil {
		t.Fatal(err)
	}
	if identity := accountCatalogIdentities(pool)[restoredID][0]; identity != restored {
		t.Fatal("恢复后同步相同内容应得到恢复时的切片")
	}

	// 只改权益：切片不变，预热模型与可生成模型数按新权益
	coverage := func() (int, []string) {
		models, err := pool.BootstrapModels(restoredID)
		if err != nil {
			t.Fatal(err)
		}
		pool.mu.Lock()
		defer pool.mu.Unlock()
		return pool.accountWarmCoverageLocked(pool.byID[restoredID]), models
	}
	freeCoverage, freeBootstrap := coverage()
	if err := pool.SetCatalog(restoredID, BenefitTierUltra, catalog()); err != nil {
		t.Fatal(err)
	}
	if identity := accountCatalogIdentities(pool)[restoredID][0]; identity != restored {
		t.Fatal("只改权益时应保留切片")
	}
	ultraCoverage, ultraBootstrap := coverage()
	if freeCoverage != 2 || ultraCoverage != 3 || slices.Contains(freeBootstrap, "intern-ultra") || !slices.Contains(ultraBootstrap, "intern-ultra") {
		t.Fatalf("权益变化后应重算：Free 覆盖 %d 预热 %v，Ultra 覆盖 %d 预热 %v", freeCoverage, freeBootstrap, ultraCoverage, ultraBootstrap)
	}

	// 入参没有规范化（V3：intern-delta 的 Methods 为空切片，存下的是 nil）：原先拿存下的目录与原始入参比较，每次同步都算变化
	// （资格版本与目录代际各加一，intern-delta 的模型资格删掉）；共用之后仍拿原始入参比较，不是与规范化的共用切片比较，切片照样保留
	rawPool, rawIDs := internTestPool(t, 1, BenefitTierFree)
	rawID := rawIDs[0]
	if err := rawPool.SetCatalog(rawID, BenefitTierFree, internDiffVariant(3)); err != nil {
		t.Fatal(err)
	}
	readRaw := func() state {
		rawPool.mu.Lock()
		defer rawPool.mu.Unlock()
		account := rawPool.byID[rawID]
		accountModelLocked(account, "intern-alpha")
		return state{
			models: account.Models, index: reflect.ValueOf(account.modelIndex).Pointer(), catalog: rawPool.catalogVersion,
			eligibility: rawPool.eligibilityVersion, generation: account.modelAccessGeneration, access: cloneModelAccess(account.runtime.ModelAccess),
		}
	}
	for round := 0; round < 2; round++ {
		rawPool.mu.Lock()
		rawPool.byID[rawID].runtime.ModelAccess["intern-alpha"] = ModelAccess{State: ModelAccessVerified, CheckedAt: time.Unix(100, 0).UTC()}
		rawPool.byID[rawID].runtime.ModelAccess["intern-delta"] = ModelAccess{State: ModelAccessVerified, CheckedAt: time.Unix(100, 0).UTC()}
		rawPool.mu.Unlock()
		rawBefore := readRaw()
		if err := rawPool.SetCatalog(rawID, BenefitTierFree, internDiffVariant(3)); err != nil {
			t.Fatal(err)
		}
		rawAfter := readRaw()
		if catalogIdentity(rawAfter.models) != catalogIdentity(rawBefore.models) || rawAfter.index != rawBefore.index {
			t.Fatalf("第 %d 次：内容相同（入参没有规范化）的同步应保留切片与模型索引", round+2)
		}
		if rawAfter.catalog != rawBefore.catalog+1 || rawAfter.eligibility != rawBefore.eligibility+1 || rawAfter.generation != rawBefore.generation+1 {
			t.Fatalf("第 %d 次：入参没有规范化时应与原来一样算变化：catalog %d→%d eligibility %d→%d generation %d→%d", round+2,
				rawBefore.catalog, rawAfter.catalog, rawBefore.eligibility, rawAfter.eligibility, rawBefore.generation, rawAfter.generation)
		}
		if _, kept := rawAfter.access["intern-delta"]; kept || len(rawAfter.access) != 1 {
			t.Fatalf("第 %d 次：intern-delta 的模型资格应删掉、其余保留：%v", round+2, rawAfter.access)
		}
	}
}

// cloneModelAccess 返回模型资格表的拷贝
func cloneModelAccess(access map[string]ModelAccess) map[string]ModelAccess {
	result := make(map[string]ModelAccess, len(access))
	for key, value := range access {
		result[key] = value
	}
	return result
}

// internContent 返回第 index 份内容不同的小目录
func internContent(index int) []Model {
	return []Model{{ID: fmt.Sprintf("intern-content-%04d", index), Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}}
}

// TestInternCatalogSweep 白盒核对共用表的清理：门槛按仍有账户引用的条目算、加入或命中的条目多留一轮、删除账户后的独占目录、
// 清理不改账户的切片、表的大小有界、恢复整批之后才清理、别人刚清理过时不再清理
func TestInternCatalogSweep(t *testing.T) {
	t.Run("threshold", func(t *testing.T) {
		pool, ids := internTestPool(t, catalogInternMinLimit, BenefitTierFree)
		contents := make([][]Model, len(ids))
		for index, id := range ids {
			if err := pool.SetCatalog(id, BenefitTierFree, internContent(index)); err != nil {
				t.Fatal(err)
			}
			pool.mu.Lock()
			contents[index] = pool.byID[id].Models
			pool.mu.Unlock()
		}
		// 第 64 份加入时（存到账户之前）清理：64 份都留下（本轮加入），门槛为 2×63
		entries, count, limit, epoch := internEntries(pool)
		if count != len(ids) || len(entries) != len(ids) || limit != 2*(len(ids)-1) || epoch != 1 {
			t.Fatalf("第一次清理后 count=%d entries=%d limit=%d epoch=%d", count, len(entries), limit, epoch)
		}
		for index := range ids {
			if err := pool.SetCatalog(ids[index], BenefitTierFree, internContent(0)); err != nil {
				t.Fatal(err)
			}
		}
		identities := accountCatalogIdentities(pool)
		need := max(limit, catalogInternMinLimit) - count
		serial := 0
		var junk [][]Model
		for inserted := 0; inserted < need; inserted++ {
			junk = append(junk, pool.internCatalog(internJunk(&serial)))
			if _, _, _, now := internEntries(pool); (now != epoch) != (inserted == need-1) {
				t.Fatalf("第 %d 份（共需 %d 份）时清理状态不对：epoch %d→%d", inserted+1, need, epoch, now)
			}
		}
		entries, count, limit, epoch = internEntries(pool)
		for index := 1; index < len(contents); index++ {
			if _, kept := entries[catalogIdentity(contents[index])]; kept {
				t.Fatalf("上一轮的 C%d 没有账户引用，应已丢掉", index)
			}
		}
		if !internHas(pool, contents[0]) {
			t.Fatal("C0 有账户引用，应留下")
		}
		for index, models := range junk {
			if !internHas(pool, models) {
				t.Fatalf("本轮加入的 J%d 应多留一轮", index)
			}
		}
		if count != 1+need || limit != 2 || epoch != 2 {
			t.Fatalf("第二次清理后 count=%d limit=%d epoch=%d", count, limit, epoch)
		}
		if !reflect.DeepEqual(accountCatalogIdentities(pool), identities) {
			t.Fatal("清理不应改变账户的切片")
		}
		more := max(limit, catalogInternMinLimit) - count
		if more != 1 {
			t.Fatalf("再加 %d 份才到门槛，期望 1 份", more)
		}
		newest := pool.internCatalog(internJunk(&serial))
		entries, count, limit, epoch = internEntries(pool)
		for index, models := range junk {
			if _, kept := entries[catalogIdentity(models)]; kept {
				t.Fatalf("上一轮的 J%d 没有账户引用，应已丢掉", index)
			}
		}
		if !internHas(pool, contents[0]) || !internHas(pool, newest) || count != 2 || limit != 2 || epoch != 3 {
			t.Fatalf("第三次清理后应只剩 C0 与最新的一份：count=%d limit=%d epoch=%d", count, limit, epoch)
		}
		if !reflect.DeepEqual(accountCatalogIdentities(pool), identities) {
			t.Fatal("清理不应改变账户的切片")
		}
	})

	t.Run("grace", func(t *testing.T) {
		pool := NewAccountPool(nil, 1)
		serial := 0
		unstored := pool.internCatalog(internContent(1))
		internSweepOnce(t, pool, &serial)
		if !internHas(pool, unstored) {
			t.Fatal("没有存到账户上的 X 在加入后的第一次清理中应留下")
		}
		internSweepOnce(t, pool, &serial)
		if internHas(pool, unstored) {
			t.Fatal("X 在第二次清理中应丢掉")
		}
		renewed := pool.internCatalog(internContent(2))
		internSweepOnce(t, pool, &serial)
		if again := pool.internCatalog(internContent(2)); catalogIdentity(again) != catalogIdentity(renewed) {
			t.Fatal("第一次清理后再取得相同内容应命中原条目")
		}
		internSweepOnce(t, pool, &serial)
		if !internHas(pool, renewed) {
			t.Fatal("两次清理之间命中过的条目应再留一轮")
		}
		internSweepOnce(t, pool, &serial)
		if internHas(pool, renewed) {
			t.Fatal("命中之后第二次清理应丢掉")
		}
	})

	t.Run("remove", func(t *testing.T) {
		pool, ids := internTestPool(t, 2, BenefitTierFree)
		if err := pool.SetCatalog(ids[0], BenefitTierFree, internContent(1)); err != nil {
			t.Fatal(err)
		}
		if err := pool.SetCatalog(ids[1], BenefitTierFree, internContent(2)); err != nil {
			t.Fatal(err)
		}
		pool.mu.Lock()
		removed, kept := pool.byID[ids[0]].Models, pool.byID[ids[1]].Models
		pool.mu.Unlock()
		if _, err := pool.Remove(ids[0], func(*Account) error { return nil }); err != nil {
			t.Fatal(err)
		}
		serial := 0
		internSweepOnce(t, pool, &serial)
		if !internHas(pool, removed) {
			t.Fatal("删除账户的目录在最后一次加入的那一轮清理中应留下")
		}
		internSweepOnce(t, pool, &serial)
		if internHas(pool, removed) {
			t.Fatal("删除账户的独占目录在之后一轮的清理中应丢掉")
		}
		if !internHas(pool, kept) {
			t.Fatal("仍有账户引用的目录不应丢掉")
		}
	})

	t.Run("bounded", func(t *testing.T) {
		pool, ids := internTestPool(t, 25, BenefitTierFree)
		for index := 0; index < 5; index++ {
			if err := pool.SetCatalog(ids[index], BenefitTierFree, internContent(index)); err != nil {
				t.Fatal(err)
			}
		}
		pool.mu.Lock()
		pool.byID[ids[0]].Config.Enabled = false
		pool.mu.Unlock()
		bound := max(2*len(ids), catalogInternMinLimit) + 1
		lastEpoch := uint64(0)
		for version := 0; version < 5000; version++ {
			id := ids[5+version%20]
			if err := pool.SetCatalog(id, BenefitTierFree, internContent(1000+version)); err != nil {
				t.Fatal(err)
			}
			_, count, _, epoch := internEntries(pool)
			if count > bound {
				t.Fatalf("第 %d 个版本后共用表 %d 份，超过 %d", version, count, bound)
			}
			if version%250 == 249 {
				if epoch <= lastEpoch {
					t.Fatalf("第 %d 个版本时清理轮次停在 %d", version, epoch)
				}
				lastEpoch = epoch
			}
		}
		for index := 0; index < 5; index++ {
			pool.mu.Lock()
			models := pool.byID[ids[index]].Models
			pool.mu.Unlock()
			if !internHas(pool, models) || !reflect.DeepEqual(models, cloneAccountModels(internContent(index))) {
				t.Fatalf("一直没有再同步的账户 %d 的目录应留在表里且不变", index)
			}
		}
	})

	t.Run("converge", func(t *testing.T) {
		// 门槛只按有引用的条目算，账户刚换走的目录多留一轮：100 个账户各自一份目录 D_i、门槛 200 之后，逐个账户先同步唯一的 X_i、
		// 再同步共同的 C，某次清理留下的（还没换走的 D、C 与这一轮的 X）多于新门槛（原先文档里的 max(门槛, 64) + 1 不成立）；
		// 之后命中不清理，下一次加入新条目就再清理，只剩有账户引用的与这期间用过的，回到门槛以下
		pool, ids := internTestPool(t, 100, BenefitTierFree)
		for index, id := range ids {
			if err := pool.SetCatalog(id, BenefitTierFree, internContent(index)); err != nil {
				t.Fatal(err)
			}
		}
		serial := 0
		internSweepOnce(t, pool, &serial)
		if _, _, limit, _ := internEntries(pool); limit != 2*len(ids) {
			t.Fatalf("各自一份目录之后门槛 %d，期望 %d", limit, 2*len(ids))
		}
		bound := newInternBound(pool)
		common := internContent(5000)
		exceeded, converged := false, false
		for index, id := range ids {
			heldBefore := internHeld(pool)
			_, _, _, epochBefore := internEntries(pool)
			if err := pool.SetCatalog(id, BenefitTierFree, internContent(1000+index)); err != nil {
				t.Fatal(err)
			}
			bound.check(t, pool, fmt.Sprintf("第 %d 个账户换到 X", index))
			entries, count, limit, epoch := internEntries(pool)
			if exceeded && !converged {
				// 上一份 X 加入时的清理留下的多于门槛：这次加入随即清理，只剩操作前有账户引用的与这份新的 X
				pool.mu.Lock()
				newest := catalogIdentity(pool.byID[id].Models)
				pool.mu.Unlock()
				want := maps.Clone(heldBefore)
				want[newest] = struct{}{}
				if epoch != epochBefore+1 || len(entries) != len(want) || count >= max(limit, catalogInternMinLimit) {
					t.Fatalf("留下的多于门槛之后，下一次加入应清理到门槛以下：epoch %d→%d count=%d limit=%d，期望 %d 份",
						epochBefore, epoch, count, limit, len(want))
				}
				for first := range want {
					if _, kept := entries[first]; !kept {
						t.Fatal("有账户引用的目录与新加入的 X 应留下")
					}
				}
				converged = true
			}
			if !exceeded && epoch != epochBefore && count > max(limit, catalogInternMinLimit)+1 {
				exceeded = true
				t.Logf("第 %d 个账户：清理后留下 %d 份，门槛 %d", index, count, max(limit, catalogInternMinLimit))
			}
			if err := pool.SetCatalog(id, BenefitTierFree, common); err != nil {
				t.Fatal(err)
			}
			bound.check(t, pool, fmt.Sprintf("第 %d 个账户换到 C", index))
			if _, after, _, afterEpoch := internEntries(pool); exceeded && !converged && (afterEpoch != epoch || after != count) {
				t.Fatalf("命中已有条目不应清理：epoch %d→%d count %d→%d", epoch, afterEpoch, count, after)
			}
		}
		if !exceeded || !converged {
			t.Fatalf("没有走到清理后留下的多于门槛（%v）或之后再清理（%v）的情形", exceeded, converged)
		}
	})

	t.Run("restore", func(t *testing.T) {
		pool, ids := internTestPool(t, 100, BenefitTierFree)
		pool.mu.Lock()
		for _, account := range pool.accounts {
			account.initializedAt = time.Time{}
		}
		pool.mu.Unlock()
		items := make([]CatalogRestore, 0, len(ids))
		for index, id := range ids {
			items = append(items, CatalogRestore{
				AccountID: id, Tier: BenefitTierFree, Playground: internContent(index),
				Build: internContent(10_000 + index%30), BuildSynced: true,
			})
		}
		result := pool.RestoreCatalogs(items)
		if len(result.Restored) != len(ids) {
			t.Fatalf("恢复结果 %+v", result)
		}
		_, count, limit, epoch := internEntries(pool)
		if epoch != 1 || count != 130 || limit != 2*130 {
			t.Fatalf("整批恢复后应只清理一次：count=%d limit=%d epoch=%d", count, limit, epoch)
		}
		pool.mu.Lock()
		accounts := slices.Clone(pool.accounts)
		pool.mu.Unlock()
		for _, account := range accounts {
			pool.mu.Lock()
			playground, build := account.Models, account.buildModels
			pool.mu.Unlock()
			if !internHas(pool, playground) || !internHas(pool, build) {
				t.Fatalf("恢复的账户 %s 的目录应都在共用表里", account.ID)
			}
		}
	})

	t.Run("skip", func(t *testing.T) {
		pool := NewAccountPool(nil, 1)
		for index := 0; index < 3; index++ {
			pool.internCatalog(internContent(index))
		}
		entries, count, limit, epoch := internEntries(pool)
		pool.sweepCatalogInterns()
		afterEntries, afterCount, afterLimit, afterEpoch := internEntries(pool)
		if !reflect.DeepEqual(afterEntries, entries) || afterCount != count || afterLimit != limit || afterEpoch != epoch {
			t.Fatal("没到门槛时清理不应改变共用表")
		}
	})
}

// TestNoInPlaceAccountCatalogWrites 扫描本包非测试文件：账户目录（.Models、.buildModels）不得按下标赋值或取地址、不得 append、
// copy 或 clear，不得排序、反转或增删元素（共用切片原地修改会改坏所有共用它的账户）
func TestNoInPlaceAccountCatalogWrites(t *testing.T) {
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	isCatalog := func(expression ast.Expr) bool {
		for {
			switch value := expression.(type) {
			case *ast.ParenExpr:
				expression = value.X
			case *ast.SelectorExpr:
				return value.Sel.Name == "Models" || value.Sel.Name == "buildModels"
			default:
				return false
			}
		}
	}
	// indexesCatalog 判断表达式（赋值目标或取地址的操作数）经下标落在账户目录的元素上：x.Models[i]、x.Models[i].Methods[0] 等
	indexesCatalog := func(expression ast.Expr) bool {
		for {
			switch value := expression.(type) {
			case *ast.ParenExpr:
				expression = value.X
			case *ast.SelectorExpr:
				expression = value.X
			case *ast.StarExpr:
				expression = value.X
			case *ast.IndexExpr:
				if isCatalog(value.X) {
					return true
				}
				expression = value.X
			case *ast.SliceExpr:
				if isCatalog(value.X) {
					return true
				}
				expression = value.X
			default:
				return false
			}
		}
	}
	forbiddenSlices := map[string]bool{"Sort": true, "SortFunc": true, "SortStableFunc": true, "Reverse": true, "Delete": true, "DeleteFunc": true, "Insert": true, "Compact": true, "CompactFunc": true, "Replace": true}
	scanned := 0
	for _, file := range files {
		name := file.Name()
		if file.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		fileSet := token.NewFileSet()
		parsed, err := parser.ParseFile(fileSet, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		scanned++
		report := func(node ast.Node, what string) {
			t.Errorf("%s：%s", fileSet.Position(node.Pos()), what)
		}
		ast.Inspect(parsed, func(node ast.Node) bool {
			switch value := node.(type) {
			case *ast.AssignStmt:
				for _, target := range value.Lhs {
					if indexesCatalog(target) {
						report(target, "按下标改写账户目录")
					}
				}
			case *ast.IncDecStmt:
				if indexesCatalog(value.X) {
					report(value, "按下标改写账户目录")
				}
			case *ast.UnaryExpr:
				if value.Op == token.AND && indexesCatalog(value.X) {
					report(value, "取账户目录元素的地址（身份用 catalogIdentity）")
				}
			case *ast.RangeStmt:
				// for x.Models[i] = range ... 之类的写法
				for _, target := range []ast.Expr{value.Key, value.Value} {
					if target != nil && value.Tok == token.ASSIGN && indexesCatalog(target) {
						report(target, "按下标改写账户目录")
					}
				}
			case *ast.CallExpr:
				if identifier, ok := value.Fun.(*ast.Ident); ok && len(value.Args) > 0 {
					if (identifier.Name == "append" || identifier.Name == "copy" || identifier.Name == "clear") && isCatalog(value.Args[0]) {
						report(value, identifier.Name+" 账户目录")
					}
				}
				if selector, ok := value.Fun.(*ast.SelectorExpr); ok && len(value.Args) > 0 {
					if pkg, ok := selector.X.(*ast.Ident); ok && isCatalog(value.Args[0]) &&
						(pkg.Name == "sort" || pkg.Name == "slices" && forbiddenSlices[selector.Sel.Name]) {
						report(value, pkg.Name+"."+selector.Sel.Name+" 账户目录")
					}
				}
			}
			return true
		})
	}
	if scanned < 20 {
		t.Fatalf("只扫描了 %d 个文件", scanned)
	}
}

// TestRestoredCatalogSharedAfterRefresh 端到端：同一份写盘缓存目录恢复两个账户并预置 Client，之后经 RefreshAccountModels 同步
// （第二次上游按不同顺序返回同样的行），两个账户的目录都仍是恢复时的那一份切片：预置 → loadModels 按内容键共用（先见到的顺序）→
// modelsForLease 拷贝 → SetCatalog 取得共用切片。Build 目录恢复后用同一原文重新解析的结果同步，同样得到恢复时的切片
func TestRestoredCatalogSharedAfterRefresh(t *testing.T) {
	ids := []string{"first@example.com", "second@example.com"}
	rows := [][]any{catalogTestRow("intern-alpha", 0.7), catalogTestRow("intern-beta", 0), catalogTestRow("intern-gamma", 0)}
	raw := catalogTestRaw(t, rows...)
	transport := newCatalogTestTransport(raw)
	service, pool, client := catalogTestService(t, transport, ids...)
	data, err := ParseModelCatalogRaw([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	buildRaw := internTestBuildRaw(4, 1)
	build, _, err := ParseBuildModels(buildRaw)
	if err != nil {
		t.Fatal(err)
	}
	playground := data.Models()
	items := make([]CatalogRestore, 0, len(ids))
	for _, id := range ids {
		items = append(items, CatalogRestore{AccountID: id, Tier: BenefitTierFree, Playground: playground, Build: build, BuildSynced: true})
		client.PrimeAccountCatalog(id, BenefitTierFree, data)
	}
	if result := pool.RestoreCatalogs(items); len(result.Restored) != len(ids) {
		t.Fatalf("恢复结果 %+v", result)
	}
	restored := accountCatalogIdentities(pool)
	if restored[ids[0]] != restored[ids[1]] || restored[ids[0]][0] == nil || restored[ids[0]][1] == nil {
		t.Fatal("恢复的两个账户应共用 Playground 与 Build 目录")
	}
	if _, err := service.RefreshAccountModels(context.Background(), ids[0]); err != nil {
		t.Fatal(err)
	}
	transport.setListModels(catalogTestRaw(t, rows[2], rows[0], rows[1]))
	if _, err := service.RefreshAccountModels(context.Background(), ids[1]); err != nil {
		t.Fatal(err)
	}
	if calls := transport.count("ListModels"); calls != 1 {
		t.Fatalf("第二次同步应请求一次 ListModels，实际 %d 次", calls)
	}
	refreshed := accountCatalogIdentities(pool)
	for _, id := range ids {
		if refreshed[id][0] != restored[id][0] {
			t.Fatalf("%s 同步后的 Playground 目录应是恢复时的那一份切片", id)
		}
	}
	again, _, err := ParseBuildModels(buildRaw)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.SetBuildCatalog(ids[0], again); err != nil {
		t.Fatal(err)
	}
	if identity := accountCatalogIdentities(pool)[ids[0]][1]; identity != restored[ids[0]][1] {
		t.Fatal("同一原文重新解析的 Build 目录应得到恢复时的切片")
	}
}

// TestCatalogInternHeap 账户池按内容共用目录后，每个账户在同步 Playground 与 Build 目录之后多占的堆不到 4 KiB（原先每个账户各一份，
// 60 个模型的目录约 84 KB、Build 目录约 21 KB）。CATALOG_HEAP_ACCOUNTS 设账户数时另记录原先每个账户一份拷贝的对照与派生缓存的大小；
// CATALOG_HEAP_BLOB 可指向写盘缓存的 blob 副本（runtime/model-catalogs/blobs/<键>.json，只读，不得提交进仓库）
func TestCatalogInternHeap(t *testing.T) {
	accounts := 300
	report := false
	if value := os.Getenv("CATALOG_HEAP_ACCOUNTS"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed <= 0 {
			t.Fatalf("CATALOG_HEAP_ACCOUNTS=%q", value)
		}
		accounts, report = parsed, true
	}
	playground := internTestCatalog(60, 15)
	buildRaw := internTestBuildRaw(35, 20)
	if path := os.Getenv("CATALOG_HEAP_BLOB"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var blob struct {
			Raw    json.RawMessage `json:"raw"`
			Models []Model         `json:"models"`
		}
		if err := json.Unmarshal(data, &blob); err != nil {
			t.Fatal(err)
		}
		if len(blob.Raw) > 0 {
			parsed, err := ParseModelCatalogRaw(blob.Raw)
			if err != nil {
				t.Fatal(err)
			}
			playground = parsed.Models()
		} else {
			encoded, err := json.Marshal(map[string]any{"models": blobBuildListing(blob.Models)})
			if err != nil {
				t.Fatal(err)
			}
			buildRaw = encoded
		}
		t.Logf("blob：Playground %d 个模型", len(playground))
	}
	pool, ids := internTestPool(t, accounts, BenefitTierFree)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	heap := func() uint64 {
		var stats runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc
	}
	before := heap()
	for _, id := range ids {
		if err := pool.SetCatalog(id, BenefitTierFree, cloneModels(playground)); err != nil {
			t.Fatal(err)
		}
		build, _, err := ParseBuildModels(buildRaw)
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.SetBuildCatalog(id, build); err != nil {
			t.Fatal(err)
		}
	}
	after := heap()
	perAccount := float64(int64(after)-int64(before)) / float64(accounts)
	t.Logf("账户 %d 个：同步后每个账户多占 %.0f B", accounts, perAccount)
	if perAccount >= 4096 {
		t.Fatalf("每个账户多占 %.0f B，应不到 4 KiB（原先每个账户各存一份目录）", perAccount)
	}
	if report {
		build, _, err := ParseBuildModels(buildRaw)
		if err != nil {
			t.Fatal(err)
		}
		copies := make([][]Model, 0, 2*accounts)
		baseline := heap()
		for range ids {
			copies = append(copies, cloneAccountModels(playground))
			fresh, _, _ := ParseBuildModels(buildRaw)
			copies = append(copies, cloneAccountModels(fresh))
		}
		perCopy := float64(heap()-baseline) / float64(accounts)
		runtime.KeepAlive(copies)
		copies = nil
		t.Logf("原先每个账户一份拷贝：%.0f B/账户（Playground %d 个模型、Build %d 个模型），共用后 %.0f B/账户，约 1/%.0f",
			perCopy, len(playground), len(build), perAccount, perCopy/max(perAccount, 1))
		derivedBefore := heap()
		pool.Status()
		merged := (&PooledService{pool: pool}).CachedModels()
		for _, model := range merged {
			if hasMethod(model, "generateContent") {
				if _, err := pool.ClassifyCandidatesCached(AccountSelection{ModelID: model.ID, Method: "generateContent"}, nil); err != nil {
					t.Logf("分类 %s：%v", model.ID, err)
				}
			}
		}
		derived := float64(int64(heap())-int64(derivedBefore)) / float64(accounts)
		t.Logf("状态与分类之后的派生缓存：%.0f B/账户", derived)
	}
	runtime.KeepAlive(pool)
	runtime.KeepAlive(playground)
}

// blobBuildListing 把 Build blob 的模型列表换回 models.list 的形状，以便按 ParseBuildModels 逐个账户各解析一次
func blobBuildListing(models []Model) []map[string]any {
	listing := make([]map[string]any, 0, len(models))
	for _, model := range models {
		listing = append(listing, map[string]any{
			"name": "models/" + model.ID, "displayName": model.Name, "description": model.Description,
			"inputTokenLimit": model.InputTokenLimit, "outputTokenLimit": model.OutputTokenLimit,
			"supportedGenerationMethods": model.Methods, "thinking": model.Capabilities["thinking"],
		})
	}
	return listing
}

// internDiffVariant 返回差分测试的 Playground 目录 V0～V5，每次调用都新分配：V0 基准（别名、两个模型共用一个别名、能力选项、
// 访问模式 [3]/[4]/[1]、一个支持 Extra High 的模型），V1 倒序，V2 ExtraHighThinking 换到另一个模型（指纹相同），
// V3 一个模型的 Methods 为空切片（入参没有规范化），V4 去掉一个模型，V5 空目录
func internDiffVariant(index int) []Model {
	catalog := []Model{
		{
			ID: "intern-alpha", Name: "Intern Alpha", Methods: []string{"generateContent", "countTokens"},
			Capabilities: map[string]bool{"chat_model": true}, CapabilityOptions: map[string][]string{"aliases": {"intern-alpha-latest"}},
		},
		{
			ID: "intern-beta", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
			AccessModes: []int64{3}, CapabilityOptions: map[string][]string{"aliases": {"intern-shared-alias"}},
		},
		{
			ID: "intern-gamma", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
			AccessModes: []int64{4}, CapabilityOptions: map[string][]string{"aliases": {"intern-shared-alias"}},
		},
		{ID: "intern-delta", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}, AccessModes: []int64{1}},
		{
			ID: "intern-epsilon", Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true, "thinking": true},
			CapabilityOptions: map[string][]string{"thinking_levels": {"low", "high"}}, ExtraHighThinking: true,
		},
		{
			ID: "intern-image", Methods: []string{"predict"}, Capabilities: map[string]bool{"image_generation": true},
			CapabilityOptions: map[string][]string{"image_aspect_ratios": {"1:1", "16:9"}},
		},
		{ID: "intern-overlap", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
	}
	switch index {
	case 1:
		slices.Reverse(catalog)
	case 2:
		catalog[4].ExtraHighThinking = false
		catalog[0].ExtraHighThinking = true
	case 3:
		catalog[3].Methods = []string{}
	case 4:
		catalog = slices.Delete(catalog, 2, 3)
	case 5:
		catalog = []Model{}
	}
	return catalog
}

// internDiffBuild 返回差分测试的 Build 目录：0 含与 Playground 重叠的模型、Build 独有模型、computer-use 模型与不能生成的模型，
// 1 为另一份较小的目录，2 为 nil（同步过、没有模型）
func internDiffBuild(index int) []Model {
	switch index {
	case 0:
		return []Model{
			{ID: "intern-overlap", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
			{ID: "intern-build-only", Name: "Build Only", Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true}},
			{ID: "intern-computer-use-preview", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
			{ID: "intern-embedding", Methods: []string{"embedContent"}, Capabilities: map[string]bool{}},
		}
	case 1:
		return []Model{
			{ID: "intern-build-only", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
			{ID: "intern-alpha", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		}
	default:
		return nil
	}
}

var internDiffTiers = []BenefitTier{BenefitTierFree, BenefitTierPlus, BenefitTierPro, BenefitTierUltra}

// internDiff 为差分测试的两个账户池：A 按内容共用目录（本实现），B 每步之后把每个账户的目录换成私有拷贝（原先每个账户一份的世界）。
// want 为原先的代码会给每个账户存的目录（各写入口入参的 cloneAccountModels）：B 与 A 走同一个 internCatalog，
// 取错内容（例如按指纹共用）时两边一样错，要另按入参核对。同理，写入口按内容的副作用（SetCatalog 拿原始入参判断目录是否变化）
// 两边一样，由 TestSetCatalogUnchangedKeepsSlice 按原先的行为核对
type internDiff struct {
	t      testing.TB
	rng    *rand.Rand
	a, b   *AccountPool
	ids    []string
	serial int
	want   map[string][2][]Model
	bound  *internBound // A 的共用表
}

// newInternDiff 返回 12 个账户的差分测试；newInternDiffSized 为 count 个账户（权益按同一组 12 个轮流）
func newInternDiff(t testing.TB, seed uint64) *internDiff {
	return newInternDiffSized(t, seed, 12)
}

func newInternDiffSized(t testing.TB, seed uint64, count int) *internDiff {
	pattern := []BenefitTier{
		BenefitTierFree, BenefitTierFree, BenefitTierPlus, BenefitTierPro, BenefitTierPro, BenefitTierUltra,
		BenefitTierUltra, BenefitTierFree, BenefitTierPlus, BenefitTierPro, BenefitTierUltra, BenefitTierFree,
	}
	tiers := make([]BenefitTier, count)
	ids := make([]string, 0, count)
	for index := range tiers {
		tiers[index] = pattern[index%len(pattern)]
		ids = append(ids, fmt.Sprintf("diff-%03d@example.com", index))
	}
	build := func() *AccountPool {
		accounts := make([]*Account, 0, len(tiers))
		for index, tier := range tiers {
			account := indexTestAccount(ids[index], tier, nil)
			if index%3 == 2 {
				// 还没有同步过目录（RestoreCatalogs 只恢复这类账户）
				account.initializedAt = time.Time{}
				account.Models = nil
			}
			accounts = append(accounts, account)
		}
		pool := NewAccountPool(accounts, 2)
		pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
		return pool
	}
	d := &internDiff{t: t, rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), a: build(), b: build(), ids: ids}
	d.want = make(map[string][2][]Model, len(ids))
	d.a.mu.Lock()
	for _, account := range d.a.accounts {
		d.want[account.ID] = [2][]Model{account.Models, account.buildModels}
	}
	d.a.mu.Unlock()
	d.bound = newInternBound(d.a)
	return d
}

// wantPlayground 与 wantBuild 记下原先的代码会存的目录
func (d *internDiff) wantPlayground(id string, models []Model) {
	want := d.want[id]
	want[0] = cloneAccountModels(models)
	d.want[id] = want
}

func (d *internDiff) wantBuild(id string, models []Model) {
	want := d.want[id]
	want[1] = cloneAccountModels(models)
	d.want[id] = want
}

func (d *internDiff) tierOf(id string) BenefitTier {
	d.a.mu.Lock()
	defer d.a.mu.Unlock()
	return d.a.byID[id].BenefitTier
}

func (d *internDiff) otherTier(tier BenefitTier) BenefitTier {
	for {
		if other := internDiffTiers[d.rng.IntN(len(internDiffTiers))]; other != tier {
			return other
		}
	}
}

func (d *internDiff) sameError(label string, left error, right error) {
	d.t.Helper()
	if fmt.Sprint(left) != fmt.Sprint(right) {
		d.t.Fatalf("%s：A 返回 %v，B 返回 %v", label, left, right)
	}
}

// internDiffKinds 为差分测试的操作种数（见 step）
const internDiffKinds = 13

// liveIDs 返回 A 里还在的账户（删除过的不再选）
func (d *internDiff) liveIDs() []string {
	d.a.mu.Lock()
	defer d.a.mu.Unlock()
	ids := make([]string, 0, len(d.a.accounts))
	for _, account := range d.a.accounts {
		ids = append(ids, account.ID)
	}
	return ids
}

// step 对两个账户池执行同一个随机操作，返回操作说明
func (d *internDiff) step(kind int) string {
	t := d.t
	t.Helper()
	live := d.liveIDs()
	id := live[d.rng.IntN(len(live))]
	switch kind % internDiffKinds {
	case 0, 1, 2:
		variant := d.rng.IntN(6)
		tier := d.tierOf(id)
		label := fmt.Sprintf("SetCatalog(%s, %v, V%d)", id, tier, variant)
		d.sameError(label, d.a.SetCatalog(id, tier, internDiffVariant(variant)), d.b.SetCatalog(id, tier, internDiffVariant(variant)))
		d.wantPlayground(id, internDiffVariant(variant))
		return label
	case 3:
		d.a.mu.Lock()
		current := cloneAccountModels(d.a.byID[id].Models)
		tier := d.a.byID[id].BenefitTier
		d.a.mu.Unlock()
		tier = d.otherTier(tier)
		label := fmt.Sprintf("SetCatalog(%s, %v, 现有内容)", id, tier)
		d.sameError(label, d.a.SetCatalog(id, tier, cloneAccountModels(current)), d.b.SetCatalog(id, tier, cloneAccountModels(current)))
		d.wantPlayground(id, current)
		return label
	case 4:
		variant := d.rng.IntN(3)
		label := fmt.Sprintf("SetBuildCatalog(%s, B%d)", id, variant)
		d.sameError(label, d.a.SetBuildCatalog(id, internDiffBuild(variant)), d.b.SetBuildCatalog(id, internDiffBuild(variant)))
		d.wantBuild(id, internDiffBuild(variant))
		return label
	case 5:
		type plan struct {
			id      string
			tier    BenefitTier
			variant int
			build   int
			synced  bool
		}
		var plans []plan
		d.a.mu.Lock()
		for _, account := range d.a.accounts {
			if account.initializedAt.IsZero() || d.rng.IntN(4) == 0 {
				tier := account.runtime.BenefitTier
				if d.rng.IntN(5) == 0 {
					tier = internDiffTiers[(slices.Index(internDiffTiers, tier)+1)%len(internDiffTiers)]
				}
				plans = append(plans, plan{id: account.ID, tier: tier, variant: d.rng.IntN(6), build: d.rng.IntN(3), synced: d.rng.IntN(2) == 0})
			}
		}
		d.a.mu.Unlock()
		if d.rng.IntN(3) == 0 {
			plans = append(plans, plan{id: "missing@example.com", variant: 0})
		}
		items := func() []CatalogRestore {
			// 同一份缓存目录的账户传同一个切片（与 app 层恢复相同）
			playgrounds := make(map[int][]Model)
			builds := make(map[int][]Model)
			result := make([]CatalogRestore, 0, len(plans))
			for _, current := range plans {
				if playgrounds[current.variant] == nil {
					playgrounds[current.variant] = internDiffVariant(current.variant)
				}
				if _, exists := builds[current.build]; !exists {
					builds[current.build] = internDiffBuild(current.build)
				}
				result = append(result, CatalogRestore{
					AccountID: current.id, Tier: current.tier, Playground: playgrounds[current.variant],
					Build: builds[current.build], BuildSynced: current.synced,
				})
			}
			return result
		}
		left, right := d.a.RestoreCatalogs(items()), d.b.RestoreCatalogs(items())
		if !reflect.DeepEqual(left, right) {
			t.Fatalf("RestoreCatalogs 结果不同：A %+v，B %+v", left, right)
		}
		for _, current := range plans {
			if slices.Contains(left.Restored, current.id) {
				d.wantPlayground(current.id, internDiffVariant(current.variant))
				if current.synced {
					d.wantBuild(current.id, internDiffBuild(current.build))
				}
			}
		}
		return fmt.Sprintf("RestoreCatalogs(%d 个)", len(plans))
	case 6:
		rules := [][2][]string{
			{nil, nil}, {{"intern-alpha"}, nil}, {nil, {"intern-beta", "intern-build-only"}}, {{"intern-gamma", "intern-overlap"}, {"intern-alpha"}},
		}[d.rng.IntN(4)]
		left, right := d.a.SetModelTierRules(rules[0], rules[1]), d.b.SetModelTierRules(rules[0], rules[1])
		if left != right {
			t.Fatal("SetModelTierRules 返回值不同")
		}
		return fmt.Sprintf("SetModelTierRules(%v, %v)", rules[0], rules[1])
	case 7:
		if d.rng.IntN(2) == 0 {
			includePro, proPool := d.rng.IntN(2) == 0, d.rng.IntN(2) == 0
			if d.a.SetPoolRules(includePro, proPool) != d.b.SetPoolRules(includePro, proPool) {
				t.Fatal("SetPoolRules 返回值不同")
			}
			return fmt.Sprintf("SetPoolRules(%v, %v)", includePro, proPool)
		}
		rules := ExtraPoolRules{Enabled: d.rng.IntN(2) == 0, IncludeUltra: d.rng.IntN(2) == 0, DefaultPaid: d.rng.IntN(2) == 0}
		if d.a.SetExtraPoolRules(rules) != d.b.SetExtraPoolRules(rules) {
			t.Fatal("SetExtraPoolRules 返回值不同")
		}
		return fmt.Sprintf("SetExtraPoolRules(%+v)", rules)
	case 8:
		channels := [][]Channel{
			{ChannelPlayground, ChannelBuild}, {ChannelPlayground}, {ChannelBuild, ChannelPlayground}, {ChannelBuild},
		}[d.rng.IntN(4)]
		d.a.SetUpstreamChannels(channels)
		d.b.SetUpstreamChannels(channels)
		return fmt.Sprintf("SetUpstreamChannels(%v)", channels)
	case 9:
		for index := range 70 {
			d.a.internCatalog(internJunk(&d.serial))
			d.bound.check(t, d.a, fmt.Sprintf("A 加入第 %d 份无关目录", index+1))
		}
		return "A 加入 70 份无关目录"
	case 10:
		// 启停账户：停用的账户不进 CachedModels、跳过 buildOnlyModelsLocked，但目录仍在、仍有引用
		enabled := d.rng.IntN(3) != 0
		_, leftChanged, leftErr := d.a.SetEnabled(id, enabled)
		_, rightChanged, rightErr := d.b.SetEnabled(id, enabled)
		label := fmt.Sprintf("SetEnabled(%s, %v)", id, enabled)
		d.sameError(label, leftErr, rightErr)
		if leftChanged != rightChanged {
			t.Fatalf("%s 返回值不同", label)
		}
		return label
	case 11:
		switch d.rng.IntN(3) {
		case 0:
			paused := d.rng.IntN(2) == 0
			if d.a.SetBuildGenerationPaused(paused) != d.b.SetBuildGenerationPaused(paused) {
				t.Fatal("SetBuildGenerationPaused 返回值不同")
			}
			return fmt.Sprintf("SetBuildGenerationPaused(%v)", paused)
		case 1:
			paused := d.rng.IntN(2) == 0
			if d.a.SetAccountBuildPaused(id, paused) != d.b.SetAccountBuildPaused(id, paused) {
				t.Fatal("SetAccountBuildPaused 返回值不同")
			}
			return fmt.Sprintf("SetAccountBuildPaused(%s, %v)", id, paused)
		default:
			if d.a.ClearBuildPauses() != d.b.ClearBuildPauses() {
				t.Fatal("ClearBuildPauses 返回值不同")
			}
			return "ClearBuildPauses()"
		}
	default:
		// 删除账户（最多删到剩三分之二）：它独占的目录没有引用了，之后的清理丢掉
		if len(live)*3 <= len(d.ids)*2 {
			return "不再删除账户"
		}
		removeDirectory := func(*Account) error { return nil }
		_, leftErr := d.a.Remove(id, removeDirectory)
		_, rightErr := d.b.Remove(id, removeDirectory)
		label := fmt.Sprintf("Remove(%s)", id)
		d.sameError(label, leftErr, rightErr)
		return label
	}
}

// unshareB 把 B 每个账户的目录换成私有拷贝（原先每次同步各存一份）；目录内容键只在对旧切片有效时跟过去（保留原来的指纹散列），
// 失效的键不能变成有效
func (d *internDiff) unshareB() {
	d.b.mu.Lock()
	defer d.b.mu.Unlock()
	for _, account := range d.b.accounts {
		if old := account.Models; len(old) > 0 {
			account.Models = cloneAccountModels(old)
			if sameModelSlice(account.catalogKeySource, old) {
				account.catalogKeySource = account.Models
			}
		}
		if old := account.buildModels; old != nil {
			account.buildModels = cloneAccountModels(old)
			if sameModelSlice(account.buildKeySource, old) {
				account.buildKeySource = account.buildModels
			}
		}
	}
}

// internAccountView 为一个账户可比较的状态
type internAccountView struct {
	ID          string
	Models      []Model
	Build       []Model
	Generation  uint64
	Runtime     accountRuntimeState
	Tier        BenefitTier
	State       AccountState
	Initialized bool
	Bootstrap   string
}

// internPoolView 为一个账户池对外可见的全部结果
type internPoolView struct {
	Accounts    []internAccountView
	Eligibility uint64
	Catalog     uint64
	Status      string
	Merged      []Model
	MergedJSON  string
	CatalogJSON string
	Eligible    []string
	Canonical   []string
	Listed      []bool
	Groups      []string
	Servable    []bool
	NoCandidate []string
	Warm        []string
	TierReport  string
	Snapshots   []string
}

var internDiffScopes = []PoolScope{PoolScopeAll, PoolScopeNormal, PoolScopePro, PoolScopeUltra, PoolScopeExtra}

func internView(t testing.TB, pool *AccountPool) internPoolView {
	t.Helper()
	encode := func(value any) string {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	var view internPoolView
	pool.mu.Lock()
	for _, account := range pool.accounts {
		view.Accounts = append(view.Accounts, internAccountView{
			ID: account.ID, Models: account.Models, Build: account.buildModels, Generation: account.modelAccessGeneration,
			Runtime: cloneRuntime(account.runtime), Tier: account.BenefitTier, State: account.State, Initialized: !account.initializedAt.IsZero(),
		})
	}
	view.Eligibility, view.Catalog = pool.eligibilityVersion, pool.catalogVersion
	// 没有候选的核对按时间缓存：每次都重新核对，两边不因缓存是否过期而不同
	pool.noCandidateReports = nil
	pool.mu.Unlock()
	ids := make([]string, 0, len(view.Accounts))
	for index := range view.Accounts {
		models, err := pool.BootstrapModels(view.Accounts[index].ID)
		view.Accounts[index].Bootstrap = fmt.Sprint(models, err)
		ids = append(ids, view.Accounts[index].ID)
		// 写盘缓存的输入：权益、Build 目录与它的内容键
		snapshot, ok := pool.catalogStateOf(view.Accounts[index].ID)
		key := ""
		if snapshot.BuildSynced {
			key = BuildCatalogKey(snapshot.Build)
		}
		view.Snapshots = append(view.Snapshots, fmt.Sprintf("%s %v %s", encode(snapshot), ok, key))
	}
	view.Warm = pool.PreferWarmPool(ids)
	view.TierReport = encode(pool.TierRuleReport())
	view.Status = encode(pool.Status())
	view.Merged = (&PooledService{pool: pool}).CachedModels()
	view.MergedJSON = encode(view.Merged)
	view.CatalogJSON = encode(pool.CatalogModels(slices.Clone(view.Merged)))
	names := []string{"intern-unknown", "intern-shared-alias", "intern-build-only", "intern-computer-use-preview", "intern-embedding"}
	for _, model := range view.Merged {
		names = append(names, model.ID)
		names = append(names, model.CapabilityOptions["aliases"]...)
	}
	for _, scope := range internDiffScopes {
		view.Eligible = append(view.Eligible, encode(pool.EligibleModelsIn(scope, slices.Clone(view.Merged))))
		for _, name := range names {
			view.Canonical = append(view.Canonical, pool.CanonicalModelIDIn(scope, name))
			view.Listed = append(view.Listed, pool.ModelListedIn(scope, name))
			view.Servable = append(view.Servable, pool.ModelServableIn(scope, name), pool.ModelGenerationServableIn(scope, name))
		}
		for _, name := range []string{"intern-unknown", "intern-build-only", "intern-alpha", "intern-overlap"} {
			report := pool.NoCandidateReport(AccountSelection{ModelID: name, Method: "generateContent", Pool: scope})
			report.IndexAge, report.CachedAge = 0, 0 // 墙钟时间
			view.NoCandidate = append(view.NoCandidate, encode(report))
		}
		for _, model := range view.Merged {
			if !hasMethod(model, "generateContent") {
				continue
			}
			groups, err := pool.ClassifyCandidatesCached(AccountSelection{ModelID: model.ID, Method: "generateContent", Pool: scope}, nil)
			view.Groups = append(view.Groups, fmt.Sprintf("%v %s %+v %v", scope, model.ID, normalizeGroups(groups), err))
		}
	}
	return view
}

// compare 核对两个账户池对外的全部结果相同，并核对 A 的共用约定：内容相同的账户目录共用一份，账户的目录都在共用表里，
// 清理没有多留、两次清理之间表的大小不超过 internBound 的上限
func (d *internDiff) compare(label string) {
	t := d.t
	t.Helper()
	left, right := internView(t, d.a), internView(t, d.b)
	for _, account := range left.Accounts {
		want := d.want[account.ID]
		if !reflect.DeepEqual(account.Models, want[0]) || !reflect.DeepEqual(account.Build, want[1]) {
			t.Fatalf("%s 之后账户 %s 的目录不是原先的代码会存的内容（入参的 cloneAccountModels）", label, account.ID)
		}
	}
	leftValue, rightValue := reflect.ValueOf(left), reflect.ValueOf(right)
	for index := 0; index < leftValue.NumField(); index++ {
		if !reflect.DeepEqual(leftValue.Field(index).Interface(), rightValue.Field(index).Interface()) {
			t.Fatalf("%s 之后 %s 不同：\nA %+v\nB %+v", label, leftValue.Type().Field(index).Name,
				leftValue.Field(index).Interface(), rightValue.Field(index).Interface())
		}
	}
	checkInternShared(t, d.a, label)
	d.bound.check(t, d.a, label)
}

// checkInternShared 核对账户池的共用约定：账户的非空目录都在共用表里，内容相同的共用一份，表的计数与条目数一致
// （表的大小与清理由 internBound 核对）
func checkInternShared(t testing.TB, pool *AccountPool, label string) {
	t.Helper()
	entries, count, limit, _ := internEntries(pool)
	if count != len(entries) {
		t.Fatalf("%s 之后共用表 count=%d entries=%d limit=%d", label, count, len(entries), limit)
	}
	pool.mu.Lock()
	var held [][]Model
	for _, account := range pool.accounts {
		for _, models := range [][]Model{account.Models, account.buildModels} {
			if len(models) == 0 {
				continue
			}
			if entry, exists := entries[catalogIdentity(models)]; !exists || len(entry) != len(models) {
				pool.mu.Unlock()
				t.Fatalf("%s 之后账户 %s 的目录不在共用表里", label, account.ID)
			}
			held = append(held, models)
		}
	}
	pool.mu.Unlock()
	byHash := make(map[uint64][][]Model)
	for _, models := range held {
		byHash[catalogInternHash(models)] = append(byHash[catalogInternHash(models)], models)
	}
	for _, group := range byHash {
		for left := range group {
			for right := left + 1; right < len(group); right++ {
				if catalogIdentity(group[left]) != catalogIdentity(group[right]) && reflect.DeepEqual(group[left], group[right]) {
					t.Fatalf("%s 之后内容相同的两份账户目录没有共用", label)
				}
			}
		}
	}
}

// TestCatalogInternDifferential 两个账户池执行同一串随机操作（固定种子 20 × 300 步）：A 按内容共用目录，B 每步之后把每个账户的
// 目录换成私有拷贝（原先的世界）。操作有同步 Playground 目录（V0～V5、只改权益）、Build 目录、恢复、权益规则、号池规则、补充池、
// 上游通道、灌入无关目录、启停账户、Build 暂停与解除、删除账户。每步之后两边对外的全部结果相同：账户目录与 Build 目录（含 nil 与空，
// 并与各写入口入参的 cloneAccountModels 相同）、目录代际、运行态、版本号、Status、CachedModels、各号池的模型列表、管理目录、
// 别名解析、模型是否列出与能否服务、候选分类、没有候选的核对、预热模型与预热排序、权益规则对照、写盘缓存的输入（catalogStateOf 与
// BuildCatalogKey）。竞争检测下只跑前 5 个种子（检测让这里慢约 10 倍，20 个种子要 40 秒）
func TestCatalogInternDifferential(t *testing.T) {
	seeds := uint64(20)
	if raceEnabled {
		seeds = 5
	}
	for seed := uint64(1); seed <= seeds; seed++ {
		d := newInternDiff(t, seed)
		for step := 0; step < 300; step++ {
			label := fmt.Sprintf("种子 %d 第 %d 步 %s", seed, step, d.step(d.rng.IntN(internDiffKinds)))
			d.unshareB()
			d.compare(label)
		}
	}
}

// TestCatalogInternDifferentialThrottled 与 TestCatalogInternDifferential 相同，账户超过 200 个（Playground 索引按节流重建，
// 3 个种子 × 60 步，竞争检测下 1 个）。在 synctest 气泡里时钟不走：索引建好之后，目录变化时索引一直落后且节流未到
// （buildOnlyModelsLocked 跳过重复切片、各处查询都用落后的索引），约每 4 步让时钟走过节流期限（到期后第一次查询重建）
func TestCatalogInternDifferentialThrottled(t *testing.T) {
	seeds := uint64(3)
	if raceEnabled {
		seeds = 1
	}
	for seed := uint64(1); seed <= seeds; seed++ {
		synctest.Test(t, func(t *testing.T) {
			d := newInternDiffSized(t, seed, playgroundIndexThrottleAccounts+30)
			stale := 0
			for step := 0; step < 60; step++ {
				label := fmt.Sprintf("种子 %d 第 %d 步 %s", seed, step, d.step(d.rng.IntN(internDiffKinds)))
				d.unshareB()
				if d.rng.IntN(4) == 0 {
					time.Sleep(2 * playgroundIndexRebuildInterval)
				}
				d.a.mu.Lock()
				if d.a.playgroundIndex != nil && d.a.playgroundIndexVersion != d.a.catalogVersion && !d.a.playgroundIndexRebuildDue() {
					stale++
				}
				d.a.mu.Unlock()
				d.compare(label)
			}
			if stale == 0 {
				t.Fatal("没有走到索引落后且节流未到的状态")
			}
		})
	}
}

// FuzzCatalogInternDifferential 与 TestCatalogInternDifferential 相同，操作序列由模糊输入给出
func FuzzCatalogInternDifferential(f *testing.F) {
	f.Add(uint64(1), []byte{0, 3, 4, 5, 9, 1, 6, 7, 8, 2, 3, 9, 9, 5, 0})
	f.Add(uint64(7), []byte{5, 5, 0, 3, 3, 4, 9, 9, 9, 6, 3, 8, 1})
	f.Fuzz(func(t *testing.T, seed uint64, ops []byte) {
		if len(ops) > 300 {
			ops = ops[:300]
		}
		d := newInternDiff(t, seed)
		for step, op := range ops {
			label := fmt.Sprintf("第 %d 步 %s", step, d.step(int(op)))
			d.unshareB()
			d.compare(label)
		}
	})
}

// TestCatalogInternConcurrent 并发同步目录（每 5 步一份唯一目录，触发清理）、恢复、读取（CachedModels、Status、模型列表、取租约、
// Build 目录、号池额度一览）在竞争检测下没有数据竞争；结束后逐个账户按最后的内容同步一次，目录内容正确、内容相同的共用一份。
// 账户有磁盘目录（与生产相同）：只在内存中的账户（没有 RuntimePath）由 updateRuntime 在锁外读 BenefitTier，与 RestoreCatalogs
// 同一账户并发时本来就有数据竞争，与目录共用无关
func TestCatalogInternConcurrent(t *testing.T) {
	const writers, perWriter, owned = 8, 200, 8
	ids := make([]string, 0, writers*owned)
	for index := 0; index < writers*owned; index++ {
		ids = append(ids, fmt.Sprintf("concurrent-%02d@example.com", index))
	}
	pool := catalogTestPool(t, ids...)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	// 最后一个写入者的账户另有一个 goroutine 并发恢复（只恢复还没有同步过目录的账户）
	restoreIDs := ids[len(ids)-owned:]
	lastPlayground := make([][]Model, len(ids))
	lastBuild := make([][]Model, len(ids))
	var writing sync.WaitGroup
	for writer := 0; writer < writers; writer++ {
		writing.Add(1)
		go func() {
			defer writing.Done()
			for step := 0; step < perWriter; step++ {
				index := writer*owned + step%owned
				models := internDiffVariant(step / owned % 3)
				if step%5 == 4 {
					models = internContent(100_000 + writer*perWriter + step)
				}
				// 每个账户轮流同步 Playground 与 Build 目录
				if step/owned%2 == 0 {
					if err := pool.SetCatalog(ids[index], BenefitTierFree, models); err != nil {
						t.Error(err)
						return
					}
					lastPlayground[index] = models
				} else {
					if err := pool.SetBuildCatalog(ids[index], models); err != nil {
						t.Error(err)
						return
					}
					lastBuild[index] = models
				}
			}
		}()
	}
	ctx, cancel := context.WithCancel(context.Background())
	var reading sync.WaitGroup
	var readOps sync.Map
	service := &PooledService{pool: pool}
	readers := []func(){
		func() {
			merged := service.CachedModels()
			pool.EligibleModelsIn(PoolScopeAll, merged)
		},
		func() {
			pool.Status()
			pool.BuildCatalogOf(ids[0])
		},
		func() {
			if lease, err := pool.AcquireFor(ctx, AccountSelection{ModelID: "intern-alpha", Method: "generateContent"}); err == nil {
				_ = lease.Release()
			}
		},
		func() {
			_, _ = pool.QuotaOverview(time.Now())
			pool.CatalogModels(service.CachedModels())
		},
	}
	for index, read := range readers {
		reading.Add(1)
		go func() {
			defer reading.Done()
			count := 0
			for ctx.Err() == nil {
				read()
				count++
			}
			readOps.Store(index, count)
		}()
	}
	reading.Add(1)
	go func() {
		defer reading.Done()
		for round := 0; round < 5 && ctx.Err() == nil; round++ {
			items := make([]CatalogRestore, 0, len(restoreIDs))
			playground := internDiffVariant(round % 3)
			for _, id := range restoreIDs {
				items = append(items, CatalogRestore{AccountID: id, Tier: BenefitTierFree, Playground: playground, Build: internDiffBuild(round % 2), BuildSynced: true})
			}
			pool.RestoreCatalogs(items)
		}
	}()
	writing.Wait()
	cancel()
	reading.Wait()
	total := writers * perWriter
	readOps.Range(func(_, value any) bool {
		total += value.(int)
		return true
	})
	t.Logf("并发操作 %d 次", total)
	// 并发时进行中的加入可以让表暂时多出几份；之后的顺序同步从这里开始核对清理与表的大小
	bound := newInternBound(pool)
	for index, id := range ids {
		if err := pool.SetCatalog(id, BenefitTierFree, lastPlayground[index]); err != nil {
			t.Fatal(err)
		}
		bound.check(t, pool, "并发之后 SetCatalog("+id+")")
		if err := pool.SetBuildCatalog(id, lastBuild[index]); err != nil {
			t.Fatal(err)
		}
		bound.check(t, pool, "并发之后 SetBuildCatalog("+id+")")
	}
	pool.mu.Lock()
	for index, id := range ids {
		account := pool.byID[id]
		if !reflect.DeepEqual(account.Models, cloneAccountModels(lastPlayground[index])) ||
			!reflect.DeepEqual(account.buildModels, cloneAccountModels(lastBuild[index])) {
			pool.mu.Unlock()
			t.Fatalf("账户 %s 的目录不是最后同步的内容", id)
		}
	}
	pool.mu.Unlock()
	checkInternShared(t, pool, "并发之后")
}

// poisonModels 改动访问器返回的目录的每一部分（下标写入与 append）：返回值若与账户目录共用底层数组或映射，共用目录就会被改坏
func poisonModels(models []Model) {
	for index := range models {
		model := &models[index]
		if len(model.Methods) > 0 {
			model.Methods[0] = "poisoned"
		}
		model.Methods = append(model.Methods, "poisoned")
		for key := range model.Capabilities {
			model.Capabilities[key] = !model.Capabilities[key]
		}
		if model.Capabilities != nil {
			model.Capabilities["poisoned"] = true
		}
		for key, values := range model.CapabilityOptions {
			if len(values) > 0 {
				values[0] = "poisoned"
			}
			model.CapabilityOptions[key] = append(values, "poisoned")
		}
		if model.CapabilityOptions != nil {
			model.CapabilityOptions["poisoned"] = []string{"poisoned"}
		}
		if len(model.AccessModes) > 0 {
			model.AccessModes[0] = -7
		}
		model.AccessModes = append(model.AccessModes, 99)
		model.AccessModes[0] = -8
		if len(model.Channels) > 0 {
			model.Channels[0] = "poisoned"
		}
		model.Channels = append(model.Channels, "poisoned")
		model.Channels[0] = "poisoned-again"
	}
}

// TestSharedCatalogsSurviveExportedAccessors 共用目录的账户池上调用每个返回目录的访问器并改动返回值，再走一遍不返回目录的路径
// （按模型、方法与能力取租约、权益规则与对照报告、号池额度一览、没有候选的核对、读目录候选），共用表里的每份目录都不变
func TestSharedCatalogsSurviveExportedAccessors(t *testing.T) {
	ids := []string{"a@example.com", "b@example.com", "c@example.com", "d@example.com"}
	raw := catalogTestRaw(t, catalogTestRow("intern-alpha", 0.7), catalogTestRow("intern-beta", 0))
	transport := newCatalogTestTransport(raw)
	service, pool, client := catalogTestService(t, transport, ids...)
	ctx := context.Background()
	refresh := func() {
		// Build 关闭时同步（假上游不答 Build 目录），modelsForLease 返回的目录照样改动
		pool.SetUpstreamChannels([]Channel{ChannelPlayground})
		for _, id := range ids[:2] {
			models, err := service.RefreshAccountModels(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			poisonModels(models)
		}
		pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	}
	refresh()
	fixture := func() []Model {
		return []Model{
			{
				ID: "intern-alpha", Name: "Intern Alpha", Methods: []string{"generateContent", "countTokens"},
				Capabilities: map[string]bool{"chat_model": true, "thinking": true}, AccessModes: []int64{3, 4},
				CapabilityOptions: map[string][]string{"aliases": {"intern-alpha-latest"}, "voices": {"one", "two"}},
				Channels:          []string{"playground", "build"}, ExtraHighThinking: true,
			},
			{
				ID: "intern-paid", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
				AccessModes: []int64{4}, Paid: true, Channels: []string{},
			},
			{
				ID: "intern-image", Methods: []string{"predict"}, Capabilities: map[string]bool{"image_generation": true},
				Channels: []string{"playground"},
			},
			{ID: "intern-overlap", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
		}
	}
	if err := pool.SetCatalog(ids[2], BenefitTierFree, fixture()); err != nil {
		t.Fatal(err)
	}
	if err := pool.SetCatalog(ids[3], BenefitTierUltra, fixture()); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if err := pool.SetBuildCatalog(id, internDiffBuild(0)); err != nil {
			t.Fatal(err)
		}
	}
	pool.SetModelTierRules([]string{"intern-paid"}, []string{"intern-beta"})
	pool.SetExtraPoolRules(ExtraPoolRules{Enabled: true, IncludeUltra: true, DefaultPaid: true})
	identities := accountCatalogIdentities(pool)
	if identities[ids[0]][0] != identities[ids[1]][0] || identities[ids[2]][0] != identities[ids[3]][0] || identities[ids[0]][1] != identities[ids[3]][1] {
		t.Fatal("夹具的目录应共用")
	}
	entries, _, _, _ := internEntries(pool)
	type saved struct {
		models []Model
		json   string
	}
	copies := make(map[*Model]saved, len(entries))
	for identity, models := range entries {
		data, err := json.Marshal(models)
		if err != nil {
			t.Fatal(err)
		}
		copies[identity] = saved{models: cloneAccountModels(models), json: string(data)}
	}

	poisonModels(service.CachedModels())
	for _, scope := range []PoolScope{PoolScopeAll, PoolScopeNormal, PoolScopePro, PoolScopeUltra, PoolScopeNormalUltra, PoolScopeExtra} {
		poisonModels(pool.EligibleModelsIn(scope, service.CachedModels()))
	}
	catalog := pool.CatalogModels(service.CachedModels())
	for index := range catalog {
		catalog[index].BuildUnary = BuildUsesUnary(catalog[index])
	}
	poisonModels(catalog)
	for _, id := range ids {
		build, _ := pool.BuildCatalogOf(id)
		poisonModels(build)
		poisonModels(service.cachedModels(id))
		if snapshot, ok := service.CatalogSnapshot(id); ok {
			poisonModels(snapshot.Build)
		}
		models, err := client.ModelsForAccount(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		poisonModels(models)
	}
	refresh()
	for _, id := range ids {
		lease, err := pool.AcquireFor(ctx, AccountSelection{AccountID: id})
		if err != nil {
			t.Fatal(err)
		}
		for _, modelID := range []string{"intern-overlap", "intern-build-only", "intern-computer-use-preview", "intern-embedding"} {
			if model, ok := lease.buildModel(modelID); ok {
				poisonModels([]Model{model})
			}
			if model, ok := lease.buildOnlyModel(modelID); ok {
				poisonModels([]Model{model})
			}
		}
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
	}
	for _, model := range service.CachedModels() {
		selections := []AccountSelection{{ModelID: model.ID}}
		for _, method := range model.Methods {
			for _, scope := range []PoolScope{PoolScopeAll, PoolScopeUltra, PoolScopeExtra} {
				selections = append(selections, AccountSelection{ModelID: model.ID, Method: method, Pool: scope})
			}
		}
		for capability := range model.Capabilities {
			selections = append(selections, AccountSelection{ModelID: model.ID, Capability: capability})
		}
		for _, selection := range selections {
			if lease, err := pool.AcquireFor(ctx, selection); err == nil {
				_ = lease.Release()
			}
			pool.NoCandidateReport(selection)
			_, _ = pool.ClassifyCandidatesCached(selection, nil)
		}
	}
	pool.SetModelTierRules([]string{"intern-alpha"}, []string{"intern-paid", "intern-build-only"})
	pool.TierRuleReport()
	_, _ = pool.QuotaOverview(time.Now())
	pool.CatalogProbeCandidates(PoolScopeAll, 10)
	pool.BootstrapSummary()
	pool.Status()

	for identity, want := range copies {
		models := entries[identity]
		data, err := json.Marshal(models)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(models, want.models) || string(data) != want.json {
			t.Fatalf("共用目录被改坏：%s", data)
		}
	}
	if !reflect.DeepEqual(accountCatalogIdentities(pool), identities) {
		t.Fatal("访问器不应改变账户的目录")
	}
}
