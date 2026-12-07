package aistudio

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// 本服务调用不了的模型（只对付费 API key 开放、没有任何方法，见 modelUnavailableReason）：不进各号池的模型列表，管理目录标明原因。
// 能不能调用按各账户自己的目录与启用的通道判断（见 callableChannelsInLocked），不按合并条目

const (
	unavailableNormal    = "gemini-um-normal"
	unavailableNoMethods = "gemini-um-no-methods"
	unavailablePaidKey   = "genie-um-paid-key"
	unavailablePaidSub   = "gemini-um-paid-sub"
)

// unavailableTestCatalog 为四类模型：正常的、没有方法的（带 chat_model，原先会进下拉框）、只对付费 API key 开放的（access_modes 为 [1]）、
// 付费 API key 与订阅都能用的（[1,3]，订阅为 Pro 或 Ultra 时可用）
func unavailableTestCatalog() []Model {
	return []Model{
		{ID: unavailableNormal, Name: "Normal", Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true}},
		{ID: unavailableNoMethods, Name: "No Methods", Capabilities: map[string]bool{"chat_model": true}},
		{
			ID: unavailablePaidKey, Name: "Paid Key", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
			AccessModes: []int64{1},
		},
		{
			ID: unavailablePaidSub, Name: "Paid Sub", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true},
			AccessModes: []int64{1, 3}, Paid: true,
		},
	}
}

func unavailableModelIDs(models []Model) []string {
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

// TestModelUnavailableReason 只有访问模式全是 1 的算只对付费 API key 开放（含 1 以外取值的照常按权益判断），方法为 nil 或空切片都算没有方法，
// 两者都满足时按付费 API key（与原项目相同的先后）
func TestModelUnavailableReason(t *testing.T) {
	for _, test := range []struct {
		name  string
		model Model
		want  string
	}{
		{name: "正常", model: Model{Methods: []string{"generateContent"}}},
		{name: "只有其他方法", model: Model{Methods: []string{"embedContent"}}},
		{name: "方法为 nil", model: Model{}, want: ModelUnavailableNoMethods},
		{name: "方法为空切片", model: Model{Methods: []string{}}, want: ModelUnavailableNoMethods},
		{name: "只限付费 key", model: Model{Methods: []string{"generateContent"}, AccessModes: []int64{1}}, want: ModelUnavailablePaidKey},
		{name: "重复的 1", model: Model{Methods: []string{"generateContent"}, AccessModes: []int64{1, 1}}, want: ModelUnavailablePaidKey},
		{name: "付费 key 与 Pro", model: Model{Methods: []string{"generateContent"}, AccessModes: []int64{1, 3}}},
		{name: "只限 Ultra", model: Model{Methods: []string{"generateContent"}, AccessModes: []int64{4}}},
		{name: "未知访问模式", model: Model{Methods: []string{"generateContent"}, AccessModes: []int64{2}}},
		{name: "只限付费 key 且没有方法", model: Model{AccessModes: []int64{1}}, want: ModelUnavailablePaidKey},
	} {
		if got := modelUnavailableReason(test.model); got != test.want {
			t.Errorf("%s：原因 = %q，期望 %q", test.name, got, test.want)
		}
	}
}

// TestEligibleModelsSkipUnavailable 普通、Pro、Ultra、补充池（含 Ultra）与不限号池的模型列表都不列调用不了的模型：没有方法的模型原先
// 按 playground 通道列在每个号池里，只限付费 key 的模型原先就因权益不列；[1,3] 照常只列给 Pro、Ultra 与含它们的号池。
// 合并目录里方法为空切片（mergeModelSets 的结果）与 nil 一样不列
func TestEligibleModelsSkipUnavailable(t *testing.T) {
	catalog := unavailableTestCatalog()
	pool := NewAccountPool([]*Account{
		indexTestAccount("um-free@example.com", BenefitTierFree, catalog),
		indexTestAccount("um-pro@example.com", BenefitTierPro, catalog),
		indexTestAccount("um-ultra@example.com", BenefitTierUltra, catalog),
	}, 2)
	pool.SetPoolRules(false, true)
	pool.SetExtraPoolRules(ExtraPoolRules{Enabled: true, IncludeUltra: true, DefaultPaid: true})
	merged := mergeModelSets([][]Model{catalog, catalog})
	if model := merged[slices.IndexFunc(merged, func(model Model) bool { return model.ID == unavailableNoMethods })]; model.Methods == nil {
		t.Fatal("测试前提：合并目录里没有方法的模型应为空切片")
	}
	for _, input := range []struct {
		name   string
		models []Model
	}{{"账户目录", catalog}, {"合并目录", merged}} {
		for _, test := range []struct {
			scope PoolScope
			want  []string
		}{
			{PoolScopeNormal, []string{unavailableNormal}},
			{PoolScopePro, []string{unavailableNormal, unavailablePaidSub}},
			{PoolScopeUltra, []string{unavailableNormal, unavailablePaidSub}},
			{PoolScopeNormalUltra, []string{unavailableNormal, unavailablePaidSub}},
			{PoolScopeExtra, []string{unavailableNormal, unavailablePaidSub}},
			{PoolScopeAll, []string{unavailableNormal, unavailablePaidSub}},
		} {
			got := pool.EligibleModelsIn(test.scope, input.models)
			ids := unavailableModelIDs(got)
			slices.Sort(ids)
			want := slices.Clone(test.want)
			slices.Sort(want)
			if !slices.Equal(ids, want) {
				t.Errorf("%s 号池 %d（%s）：模型列表 = %v，期望 %v", input.name, test.scope, test.scope.Label(), ids, want)
			}
			for _, model := range got {
				if model.Unavailable != "" || len(model.Channels) == 0 {
					t.Errorf("%s 号池 %d：%s 的 unavailable=%q channels=%v", input.name, test.scope, model.ID, model.Unavailable, model.Channels)
				}
			}
		}
	}
	// 关闭补充池时补充池什么都不列（与原来相同）
	pool.SetExtraPoolRules(ExtraPoolRules{})
	if got := pool.EligibleModelsIn(PoolScopeExtra, catalog); len(got) != 0 {
		t.Fatalf("关闭补充池后补充池的模型列表 = %v", unavailableModelIDs(got))
	}
}

// TestCatalogModelsMarksUnavailable 管理目录照常列出调用不了的模型：标明原因、没有通道，保持原顺序排在最后；没有方法的模型 methods 为 []
// （不为 null）；调用得了的模型 JSON 里没有 unavailable；不改动传入的目录
func TestCatalogModelsMarksUnavailable(t *testing.T) {
	catalog := unavailableTestCatalog()
	pool := NewAccountPool([]*Account{indexTestAccount("um-pro@example.com", BenefitTierPro, catalog)}, 2)
	input := unavailableTestCatalog()
	got := pool.CatalogModels(input)
	if ids := unavailableModelIDs(got); !slices.Equal(ids, []string{unavailableNormal, unavailablePaidSub, unavailableNoMethods, unavailablePaidKey}) {
		t.Fatalf("管理目录顺序 = %v，期望调用得了的在前、调用不了的按原顺序排在最后", ids)
	}
	wantReason := map[string]string{unavailableNoMethods: ModelUnavailableNoMethods, unavailablePaidKey: ModelUnavailablePaidKey}
	for _, model := range got {
		if model.Unavailable != wantReason[model.ID] {
			t.Errorf("%s 的 unavailable = %q，期望 %q", model.ID, model.Unavailable, wantReason[model.ID])
		}
		if callable := wantReason[model.ID] == ""; callable != (len(model.Channels) > 0) {
			t.Errorf("%s 的通道 = %v", model.ID, model.Channels)
		}
		if model.Methods == nil {
			t.Errorf("%s 的 methods 为 nil，JSON 会是 null", model.ID)
		}
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	text := string(encoded)
	for _, want := range []string{
		`{"id":"gemini-um-no-methods","name":"No Methods","methods":[],"capabilities":{"chat_model":true},"unavailable":"no_methods"}`,
		`"access_modes":[1],"unavailable":"paid_api_key"}`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("管理目录 JSON 缺 %s：%s", want, text)
		}
	}
	if strings.Count(text, `"unavailable"`) != 2 {
		t.Fatalf("只有两个调用不了的模型带 unavailable：%s", text)
	}
	if input[1].Methods != nil || input[1].Unavailable != "" || input[2].Channels != nil {
		t.Fatalf("CatalogModels 改动了传入的目录：%+v", input)
	}
}

// TestUnavailableKeepsCatalogFingerprint 账户目录指纹与改动前逐字相同（期望值在改动前的代码上算出）：Unavailable 只设在管理目录的副本上，
// 账户目录的 JSON 不带它，升级后不会因为指纹变化让全部账户的目录按过期重新同步、清掉模型资格记录
func TestUnavailableKeepsCatalogFingerprint(t *testing.T) {
	chat := func() map[string]bool { return map[string]bool{"chat_model": true} }
	catalog := []Model{
		{ID: "gemini-normal", Name: "Normal", Methods: []string{"generateContent", "countTokens"}, Capabilities: chat()},
		{ID: "gemini-no-methods", Name: "No Methods", Capabilities: chat()},
		{ID: "gemini-empty-methods", Name: "Empty Methods", Methods: []string{}, Capabilities: chat()},
		{ID: "genie-paid-key", Name: "Paid Key", Methods: []string{"generateContent"}, Capabilities: chat(), AccessModes: []int64{1}},
		{ID: "gemini-paid-sub", Name: "Paid Sub", Methods: []string{"generateContent"}, Capabilities: chat(), AccessModes: []int64{1, 3}, Paid: true},
	}
	for tier, want := range map[BenefitTier]string{
		BenefitTierFree:  "58a0795394e5bd308855384a1d28b81f3d481626bd9708daa29b506c4b0f5234",
		BenefitTierUltra: "4218286cc3abd8a545565fd4ae907502a978be882d887e6800fb8606b945ac4e",
	} {
		got, err := accountCatalogFingerprint(tier, catalog)
		if err != nil || got != want {
			t.Fatalf("权益 %d 的账户目录指纹 = %s（%v），期望改动前的 %s", tier, got, err, want)
		}
	}
	// 账户池里的账户目录不带 unavailable：取过管理目录之后账户目录与指纹照旧
	pool := NewAccountPool([]*Account{indexTestAccount("um-free@example.com", BenefitTierFree, catalog)}, 2)
	pool.CatalogModels(catalog)
	pool.mu.Lock()
	stored := cloneAccountModels(pool.byID["um-free@example.com"].Models)
	pool.mu.Unlock()
	if encoded, _ := json.Marshal(stored); strings.Contains(string(encoded), "unavailable") {
		t.Fatalf("账户目录不应带 unavailable：%s", encoded)
	}
	if got, _ := accountCatalogFingerprint(BenefitTierFree, stored); got != "58a0795394e5bd308855384a1d28b81f3d481626bd9708daa29b506c4b0f5234" {
		t.Fatalf("取过管理目录之后账户目录指纹 = %s", got)
	}
}

// TestMixedAccessModesStayListed 各账户目录对同一模型的访问模式不一致（一个不限、一个只限付费 key [1]，Google 调整访问模式、各账户目录
// 陆续刷新的过渡期）：合并条目为 [1]，但不限的账户照常能接（选号按账户自己的目录），两种合并顺序下模型列表都照常按 playground 列出，
// 管理目录有通道、不标 paid_api_key；不限的账户停用后只剩 [1] 的账户，才没有通道、不列，管理目录标 paid_api_key
func TestMixedAccessModesStayListed(t *testing.T) {
	const modelID = "gemini-um-mixed-access"
	chat := map[string]bool{"chat_model": true}
	open := []Model{{ID: modelID, Name: "Mixed", Methods: []string{"generateContent"}, Capabilities: chat}}
	paidKey := []Model{{ID: modelID, Name: "Mixed", Methods: []string{"generateContent"}, Capabilities: chat, AccessModes: []int64{1}}}
	accounts := func(openEnabled bool) []*Account {
		openAccount := indexTestAccount("um-open@example.com", BenefitTierFree, open)
		openAccount.Config.Enabled = openEnabled
		return []*Account{openAccount, indexTestAccount("um-paid-key@example.com", BenefitTierPro, paidKey)}
	}
	pool := NewAccountPool(accounts(true), 2)
	for _, order := range [][][]Model{{open, paidKey}, {paidKey, open}} {
		merged := mergeModelSets(order)
		if !slices.Equal(merged[0].AccessModes, []int64{1}) || modelUnavailableReason(merged[0]) != ModelUnavailablePaidKey {
			t.Fatalf("测试前提：合并条目的访问模式应为 [1]，得到 %v", merged[0].AccessModes)
		}
		listed := pool.EligibleModelsIn(PoolScopeAll, merged)
		if len(listed) != 1 || !slices.Equal(listed[0].Channels, []string{string(ChannelPlayground)}) || listed[0].Unavailable != "" {
			t.Fatalf("不限访问模式的账户能接，模型列表应按 playground 列出，得到 %+v", listed)
		}
		catalog := pool.CatalogModels(merged)
		if len(catalog) != 1 || catalog[0].Unavailable != "" || !slices.Equal(catalog[0].Channels, []string{string(ChannelPlayground)}) {
			t.Fatalf("管理目录不应标调用不了：%+v", catalog)
		}
	}

	stale := NewAccountPool(accounts(false), 2)
	merged := mergeModelSets([][]Model{open, paidKey})
	if listed := stale.EligibleModelsIn(PoolScopeAll, merged); len(listed) != 0 {
		t.Fatalf("只剩 [1] 的账户时不应列出：%+v", listed)
	}
	if catalog := stale.CatalogModels(merged); catalog[0].Unavailable != ModelUnavailablePaidKey || len(catalog[0].Channels) != 0 {
		t.Fatalf("只剩 [1] 的账户时管理目录应标 paid_api_key、没有通道：%+v", catalog)
	}
}

// TestNoMethodsModelListedThroughBuild Playground 目录没有方法、账户的 Build 目录声明 generateContent 的模型：只启用 Playground 时
// 调用不了，不列、管理目录标 no_methods；启用 Build 通道后生成请求能经 Build 调用，模型列表按 build 列出（不按 playground）、管理目录
// 有通道不标注。ModelServableIn 两种情形都算能服务（不限方法查，与改动前相同）；ModelGenerationServableIn（补充池的生成借用按它判断）
// 与模型列表同口径：只在列出时为真
func TestNoMethodsModelListedThroughBuild(t *testing.T) {
	const modelID = "gemini-um-build-methods"
	const accountID = "um-build@example.com"
	playground := []Model{{ID: modelID, Name: "Build Methods", Capabilities: map[string]bool{"chat_model": true}}}
	pool := NewAccountPool([]*Account{indexTestAccount(accountID, BenefitTierFree, playground)}, 2)
	if err := pool.SetBuildCatalog(accountID, []Model{{ID: modelID, Name: "Build Methods", Methods: []string{"generateContent"}}}); err != nil {
		t.Fatal(err)
	}
	merged := mergeModelSets([][]Model{playground})
	check := func(step string, wantChannels []string, wantReason string) {
		t.Helper()
		listed := pool.EligibleModelsIn(PoolScopeAll, merged)
		if wantChannels == nil && len(listed) != 0 || wantChannels != nil && (len(listed) != 1 || !slices.Equal(listed[0].Channels, wantChannels)) {
			t.Fatalf("%s：模型列表 = %+v，期望通道 %v", step, listed, wantChannels)
		}
		catalog := pool.CatalogModels(merged)
		if len(catalog) != 1 || catalog[0].Unavailable != wantReason || !slices.Equal(catalog[0].Channels, wantChannels) ||
			catalog[0].Methods == nil || len(catalog[0].Methods) != 0 {
			t.Fatalf("%s：管理目录 = %+v，期望通道 %v、unavailable=%q、methods 为 []", step, catalog, wantChannels, wantReason)
		}
		if !pool.ModelServableIn(PoolScopeAll, modelID) {
			t.Fatalf("%s：ModelServableIn 应仍算能服务", step)
		}
		if got := pool.ModelGenerationServableIn(PoolScopeAll, "models/"+modelID); got != (wantChannels != nil) {
			t.Fatalf("%s：ModelGenerationServableIn = %v，期望与模型列表同口径（列出时为真）", step, got)
		}
	}
	check("只启用 Playground", nil, ModelUnavailableNoMethods)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground, ChannelBuild})
	check("启用 Build", []string{string(ChannelBuild)}, "")
	lease, err := pool.AcquireFor(context.Background(), AccountSelection{ModelID: modelID, Method: "generateContent"})
	if err != nil {
		t.Fatalf("生成请求应能经 Build 选到账户：%v", err)
	}
	if lease.Channel() != ChannelBuild {
		t.Fatalf("生成请求应经 Build 通道，得到 %s", lease.Channel())
	}
	if err := lease.Release(); err != nil {
		t.Fatal(err)
	}
}

// TestModelGenerationServableIn 按生成请求判断号池能不能接模型：目录只有 countTokens、没有任何方法或只限付费 API key 的模型不能，
// 而 ModelServableIn（不限方法）对前两种仍为真；账户停用、号池为空、模型名为空或账户池为 nil 时为假；models/ 前缀照常去掉
func TestModelGenerationServableIn(t *testing.T) {
	chat := map[string]bool{"chat_model": true}
	catalog := []Model{
		{ID: "gemini-um-generate", Methods: []string{"generateContent"}, Capabilities: chat},
		{ID: "gemini-um-count-only", Methods: []string{"countTokens"}, Capabilities: chat},
		{ID: "gemini-um-bare", Capabilities: chat},
		{ID: "genie-um-key-only", Methods: []string{"generateContent"}, Capabilities: chat, AccessModes: []int64{1}},
	}
	free := indexTestAccount("um-gen-free@example.com", BenefitTierFree, catalog)
	disabled := indexTestAccount("um-gen-off@example.com", BenefitTierPro, []Model{{ID: "gemini-um-off", Methods: []string{"generateContent"}}})
	disabled.Config.Enabled = false
	pool := NewAccountPool([]*Account{free, disabled}, 2)
	for _, test := range []struct {
		model              string
		servable, generate bool
	}{
		{model: "gemini-um-generate", servable: true, generate: true},
		{model: "models/gemini-um-generate", servable: true, generate: true},
		{model: "gemini-um-count-only", servable: true},
		{model: "gemini-um-bare", servable: true},
		{model: "genie-um-key-only"},
		{model: "gemini-um-off"},
		{model: "gemini-um-missing"},
		{model: " "},
	} {
		if got := pool.ModelServableIn(PoolScopeAll, test.model); got != test.servable {
			t.Errorf("%q：ModelServableIn = %v，期望 %v", test.model, got, test.servable)
		}
		if got := pool.ModelGenerationServableIn(PoolScopeAll, test.model); got != test.generate {
			t.Errorf("%q：ModelGenerationServableIn = %v，期望 %v", test.model, got, test.generate)
		}
	}
	if pool.ModelGenerationServableIn(PoolScopeUltra, "gemini-um-generate") {
		t.Error("Ultra 号池没有账户，不应能生成")
	}
	var nilPool *AccountPool
	if nilPool.ModelGenerationServableIn(PoolScopeAll, "gemini-um-generate") {
		t.Error("账户池为 nil 时应为假")
	}
}
