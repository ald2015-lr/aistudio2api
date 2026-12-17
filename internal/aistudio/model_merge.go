package aistudio

import (
	"slices"
	"sort"
)

// mergeModelSets 一次合并多组模型目录，结果与按顺序依次调用 mergeModels 完全相同
// （各字段取值规则、名称取首个非空、最终去重排序都一致）。
//
// 依次调用 mergeModels 时，每一步都要把已合并的全部模型和新一组模型各深拷贝一遍，
// 并对每个重复模型做多次"建哈希表再排序"的集合运算；几百个账户、每个几十个模型时，
// 一次合并要几十万次集合运算。这里每个模型只在首次出现时拷贝一次，字段内容相同时跳过集合运算，
// 开销随模型总数线性增长。
//
// 账户目录按内容共用一份切片（见 catalog_intern.go），上万个账户的 sets 里多半是同几份切片：同一份切片（按身份与长度）只合并第一次，
// 结果仍与逐份合并完全相同。除 token 上限之外，每个字段都是与顺序、重复无关的合并：拷贝的基准与名称、说明取第一次出现
// （某份切片的第一次出现总在它的重复之前），方法与能力选项取并集（最后统一去重排序），能力、Paid、ExtraHighThinking 与 ImageEightK 取或，
// ImageDefaultSize 取较大的一档
// （映射是否为 nil 只看基准与有没有合并进带条目的模型），Channels、BuildUnary 与 Unavailable 只看基准。两处例外：
//   - minimumPositive 在两个值都不为正时取后一个，只有出现负数上限时结果才与顺序和重复有关，这时退回逐份合并全部 sets；
//   - AccessModes 只在模型出现过不止一次时取并集（排序去重），重复的切片里的每个模型都按出现过不止一次标记
func mergeModelSets(sets [][]Model) []Model {
	unique, duplicated := distinctModelSets(sets)
	merged, negative := mergeDistinctModelSets(unique, duplicated)
	if negative {
		merged, _ = mergeDistinctModelSets(sets, nil)
	}
	return merged
}

// distinctModelSets 按切片身份与长度去重 sets（跳过空切片）：unique 为各份切片的第一次出现（保持顺序），duplicated 为出现过
// 不止一次的切片（各一次）。相邻的同一份切片不查表
func distinctModelSets(sets [][]Model) (unique [][]Model, duplicated [][]Model) {
	type sliceKey struct {
		first  *Model
		length int
	}
	occurrences := make(map[sliceKey]int)
	var previous sliceKey
	previousRepeated := false
	for _, set := range sets {
		if len(set) == 0 {
			continue
		}
		key := sliceKey{first: catalogIdentity(set), length: len(set)}
		if key == previous && previousRepeated {
			continue
		}
		occurrences[key]++
		switch occurrences[key] {
		case 1:
			unique = append(unique, set)
		case 2:
			duplicated = append(duplicated, set)
		}
		previous, previousRepeated = key, occurrences[key] > 1
	}
	return unique, duplicated
}

// mergeDistinctModelSets 按顺序合并 sets（原逐份合并的做法），duplicated 里每个模型另按出现过不止一次标记；negative 为合并的模型里
// 有负数 token 上限
func mergeDistinctModelSets(sets [][]Model, duplicated [][]Model) (result []Model, negative bool) {
	merged := make([]Model, 0)
	positions := make(map[string]int)
	repeated := make([]bool, 0)
	for _, set := range sets {
		for _, model := range set {
			negative = negative || model.InputTokenLimit < 0 || model.OutputTokenLimit < 0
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
	for _, set := range duplicated {
		for index := range set {
			repeated[positions[set[index].ID]] = true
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
	return merged, negative
}

// mergeModelInto 把 model 合并进 current，规则与 mergeModels 相同；current 必须是独占的拷贝，
// model 只读（并集函数总是返回新切片，不会与 model 共享底层数组）
func mergeModelInto(current *Model, model Model) {
	if !slices.Equal(current.Methods, model.Methods) {
		current.Methods = unionStrings(current.Methods, model.Methods)
	}
	if current.Name == "" {
		current.Name = model.Name
	}
	if current.Description == "" {
		current.Description = model.Description
	}
	current.InputTokenLimit = minimumPositive(current.InputTokenLimit, model.InputTokenLimit)
	current.OutputTokenLimit = minimumPositive(current.OutputTokenLimit, model.OutputTokenLimit)
	if current.Capabilities == nil && len(model.Capabilities) > 0 {
		current.Capabilities = make(map[string]bool, len(model.Capabilities))
	}
	for name, enabled := range model.Capabilities {
		current.Capabilities[name] = current.Capabilities[name] || enabled
	}
	if current.CapabilityOptions == nil && len(model.CapabilityOptions) > 0 {
		current.CapabilityOptions = make(map[string][]string, len(model.CapabilityOptions))
	}
	for name, values := range model.CapabilityOptions {
		existing, exists := current.CapabilityOptions[name]
		if !exists || !slices.Equal(existing, values) {
			current.CapabilityOptions[name] = unionStrings(existing, values)
		}
	}
	if !slices.Equal(current.AccessModes, model.AccessModes) {
		current.AccessModes = unionInt64(current.AccessModes, model.AccessModes)
	}
	current.Paid = current.Paid || model.Paid
	// 任一账户的目录列出 Extra High 就算支持（模型列表据此列出 -xhigh）；不支持的账户收到 xhigh 时按 HIGH 发送（见 closestSupportedThinkingLevel）
	current.ExtraHighThinking = current.ExtraHighThinking || model.ExtraHighThinking
	// NB3 范围的目录字段（只对范围内的行有值，见 decodeImageV3Fields）：任一账户列出 8K 就算有，默认分辨率取较大的一档。合并结果上
	// ImageV3Model 的含义是“任一账户属于 NB3 范围”；请求落到不在范围的账户时编码层按该账户自己的目录行发送
	current.ImageEightK = current.ImageEightK || model.ImageEightK
	current.ImageDefaultSize = largerImageSize(current.ImageDefaultSize, model.ImageDefaultSize)
}
