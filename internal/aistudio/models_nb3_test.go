package aistudio

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// nb3TestID 为 NB3 的模型 ID
const nb3TestID = "gemini-nano-banana-3"

// nb3Row 返回一行 91 项的模型目录（输出上限 field 6 为空，见 imageV3EncodeRow），edit 不为 nil 时再改
func nb3Row(id string, codes []int, edit func([]any)) []any {
	row := imageV3EncodeRow(id, codes, nil)
	if edit != nil {
		edit(row)
	}
	return row
}

// nb3TestRow 返回 NB3 的目录行：能力码 21、47、49、102（没有 64），field 6 为空，宽高比 [1,3]，分辨率 [1,2,3,4,5]，field 91=2
func nb3TestRow() []any {
	return nb3Row(nb3TestID, []int{21, 47, 49, 102}, func(row []any) {
		row[75], row[76], row[90] = []int{1, 3}, []int{1, 2, 3, 4, 5}, 2
	})
}

// nb3OldImageRow 返回不在 NB3 范围的图片模型行：能力码 21、47、49，输出上限 32768，宽高比 [1,3]，分辨率 [1,2,3,4]；edit 再改
func nb3OldImageRow(id string, edit func([]any)) []any {
	row := imageV3EncodeRow(id, []int{21, 47, 49}, 32768)
	row[75], row[76] = []int{1, 3}, []int{1, 2, 3, 4}
	if edit != nil {
		edit(row)
	}
	return row
}

// nb3TextRow 返回文本模型行：能力码 1、9、10、12、13，输出上限 8192
func nb3TextRow() []any {
	return imageV3EncodeRow("golden-text", []int{1, 9, 10, 12, 13}, 8192)
}

// nb3Catalog 解析几行目录（带内容键）
func nb3Catalog(t *testing.T, rows ...[]any) modelCatalog {
	t.Helper()
	raw, err := json.Marshal([]any{rows})
	if err != nil {
		t.Fatal(err)
	}
	data, err := ParseModelCatalogRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	return data.catalog
}

// TestDecodeNB3Row NB3 行：分辨率选项不列 8K（image_output_resolutions 与原先相同），8K 与默认分辨率只记在不进 JSON 的字段与内容键字段里；
// field 91 形状不对时只省略默认分辨率、整份目录照常解析；码 102 为能指定背景；没有码 64 时不发最大输出。不在 NB3 范围的行（默认 1K 的 I1、
// 旧图片模型、文本模型）只对范围写入的新字段为零值，旧图片模型没有码 64 时只标兜底（带输出上限的也标），带码 102 的文本行只标 ImageBackground
func TestDecodeNB3Row(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(),
		nb3OldImageRow("image-default-1k", func(row []any) { row[76], row[90] = []int{1, 2, 3, 4, 5}, 1 }),
		nb3Row("image-no-limit", []int{21, 47, 49}, nil),
		nb3Row("text-no-limit", []int{1, 9, 10}, nil),
		nb3Row("nb3-with-64", []int{21, 47, 49, 64, 102}, func(row []any) { row[6], row[90] = 32768, 2 }),
		nb3Row("video-image-nolimit", []int{20, 21}, nil),
		nb3Row("text-background", []int{1, 9, 10, 102}, func(row []any) { row[6] = 8192 }),
	)
	entry := catalog.entries[nb3TestID]
	model, defaults := entry.model, entry.defaults
	if got := model.CapabilityOptions["image_output_resolutions"]; !slices.Equal(got, []string{"1K", "2K", "4K", "512"}) {
		t.Fatalf("image_output_resolutions = %v，应与原先相同（不列 8K）", got)
	}
	if !model.ImageEightK || !defaults.EightK || model.ImageDefaultSize != "2K" || defaults.DefaultImageSize != "2K" {
		t.Fatalf("NB3 行：ImageEightK=%v EightK=%v ImageDefaultSize=%q DefaultImageSize=%q", model.ImageEightK, defaults.EightK,
			model.ImageDefaultSize, defaults.DefaultImageSize)
	}
	if !defaults.ImageV3 || !defaults.ImageBackground || !defaults.NoMaxOutputTokens || !defaults.ImageMaxOutputOptional ||
		defaults.InteractionConfigIgnored {
		t.Fatalf("NB3 行的生成默认值 = %+v", defaults)
	}
	if withLimit := catalog.entries["nb3-with-64"].defaults; withLimit.NoMaxOutputTokens || withLimit.ImageMaxOutputOptional || !withLimit.ImageV3 {
		t.Fatalf("带码 64 的 NB3 行照常发最大输出：%+v", withLimit)
	}
	// 不在 NB3 范围的行：新字段全为零值
	for _, id := range []string{"image-default-1k", "image-no-limit", "text-no-limit"} {
		current := catalog.entries[id]
		if current.model.ImageEightK || current.model.ImageDefaultSize != "" || current.defaults.DefaultImageSize != "" ||
			current.defaults.EightK || current.defaults.ImageV3 || current.defaults.NoMaxOutputTokens || current.defaults.InteractionConfigIgnored {
			t.Fatalf("%s 不在 NB3 范围，新字段应为零值：model=%+v defaults=%+v", id, current.model, current.defaults)
		}
	}
	if !catalog.entries["image-no-limit"].defaults.ImageMaxOutputOptional || !catalog.entries["image-default-1k"].defaults.ImageMaxOutputOptional {
		t.Fatal("没有码 64 的旧图片模型应标 ImageMaxOutputOptional（只供兜底）")
	}
	if catalog.entries["text-no-limit"].defaults.ImageMaxOutputOptional {
		t.Fatal("文本模型不应标 ImageMaxOutputOptional（仍在编码时报错）")
	}
	// ImageBackground 不限 NB3 范围（见 GenerationDefaults 的字段注释）：带码 102 的文本行也为真，但不在范围，其余新字段为零值
	textBackground := catalog.entries["text-background"]
	if !textBackground.defaults.ImageBackground || textBackground.defaults.ImageV3 || textBackground.defaults.NoMaxOutputTokens ||
		textBackground.defaults.ImageMaxOutputOptional || textBackground.defaults.DefaultImageSize != "" || ImageV3Model(textBackground.model) {
		t.Fatalf("带码 102 的文本行：%+v", textBackground.defaults)
	}
	if catalog.entries["image-default-1k"].defaults.ImageBackground {
		t.Fatal("没有码 102 的图片行不应标 ImageBackground")
	}
	// 带视频码 20 的图片行（码 20、21）不在兜底范围：没有码 64、没有输出上限、客户端也没给时照旧在编码时报错，不新增发往上游的请求
	videoImage := catalog.entries["video-image-nolimit"]
	if videoImage.defaults.ImageMaxOutputOptional || videoImage.defaults.ImageV3 || videoImage.defaults.NoMaxOutputTokens {
		t.Fatalf("带视频码 20 的图片行不应标兜底：%+v", videoImage.defaults)
	}
	videoRequest := GenerateRequest{Model: "video-image-nolimit", Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}}}
	if _, err := EncodeGenerateContentRequest(videoRequest, videoImage.defaults, RequestContext{}); err == nil ||
		!strings.Contains(err.Error(), "模型目录缺少有效 output token limit") {
		t.Fatalf("带视频码 20 的图片行没有输出上限时应照旧报错，得到 %v", err)
	}
	// field 91 容错：字符串、对象、数组、不在编号表里时当没有，整份目录照常解析（NB3 靠码 102 仍在范围，默认分辨率为空）
	for name, value := range map[string]any{"字符串": "2", "对象": map[string]any{}, "数组": []int{2}, "不在表里": 99, "小数": 2.5} {
		row := nb3TestRow()
		row[90] = value
		parsed := nb3Catalog(t, row, nb3TextRow())
		current := parsed.entries[nb3TestID]
		if current.model.ImageDefaultSize != "" || current.defaults.DefaultImageSize != "" || !current.defaults.ImageV3 ||
			len(parsed.models) != 2 {
			t.Fatalf("field 91 为%s：model=%+v defaults=%+v", name, current.model, current.defaults)
		}
	}
	// field 91 的其余编号
	for code, want := range map[int]string{1: "", 3: "4K", 4: "", 5: "8K"} {
		row := nb3Row("nb3-size", []int{21, 49}, func(row []any) { row[90] = code })
		current := nb3Catalog(t, row).entries["nb3-size"]
		if current.model.ImageDefaultSize != want || current.defaults.DefaultImageSize != want {
			t.Fatalf("field 91=%d：ImageDefaultSize=%q DefaultImageSize=%q，期望 %q", code, current.model.ImageDefaultSize,
				current.defaults.DefaultImageSize, want)
		}
	}
}

// nb3FingerprintSamples 返回指纹与内容键测试的两份样本：含 NB3（文本模型 + NB3 行）与不含 NB3（文本模型、旧图片模型、默认 1K 的 I1、
// 分辨率列表含码 5 的旧图片模型）。行的写法与适配之前的基线上算硬编码值时相同，不要改
func nb3FingerprintSamples() (withNB3 [][]any, withoutNB3 [][]any) {
	withNB3 = [][]any{nb3TextRow(), nb3TestRow()}
	withoutNB3 = [][]any{
		nb3TextRow(),
		nb3OldImageRow("golden-banana", nil),
		nb3OldImageRow("golden-banana-one", func(row []any) { row[76], row[90] = []int{1, 2, 3, 4, 5}, 1 }),
		nb3OldImageRow("golden-banana-eight", func(row []any) { row[76] = []int{1, 2, 3, 4, 5} }),
	}
	return withNB3, withoutNB3
}

// 在适配之前的基线（7f7ddbf）上用同样的样本算出的值：账户目录指纹（sha256 hex）取前 32 位，内容键为完整的 32 位
const (
	nb3BaselineFingerprintPrefix = "54055be44fd687dbdcf484d78833728c"
	nb3BaselineKeyWithNB3        = "44e499c76af1e8afaa387dfa61c23e08"
	nb3BaselineKeyWithoutNB3     = "01cf75d07326463ad79601cfcb42dd16"
)

// TestNB3CatalogFingerprintUnchanged 新字段不进 JSON：含 NB3 行的账户目录指纹与适配之前相同（升级后不按过期整批补拉）；不含 NB3 范围
// 行的目录（含带 field 91=1、分辨率含码 5 的旧图片模型）内容键与适配之前相同；含 NB3 的内容键变了（omitempty 字段有值，只差默认分辨率或
// 8K 的两份目录不共用）
func TestNB3CatalogFingerprintUnchanged(t *testing.T) {
	withNB3, withoutNB3 := nb3FingerprintSamples()
	nb3 := nb3Catalog(t, withNB3...)
	fingerprint, err := accountCatalogFingerprint(BenefitTierFree, nb3.models)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(fingerprint, nb3BaselineFingerprintPrefix) {
		t.Fatalf("含 NB3 的账户目录指纹 = %s，与适配之前（前 32 位 %s）不同", fingerprint, nb3BaselineFingerprintPrefix)
	}
	if key := nb3Catalog(t, withoutNB3...).contentKey; key != nb3BaselineKeyWithoutNB3 {
		t.Fatalf("不含 NB3 的目录内容键 = %s，与适配之前 %s 不同", key, nb3BaselineKeyWithoutNB3)
	}
	if nb3.contentKey == nb3BaselineKeyWithNB3 || nb3.contentKey == "" {
		t.Fatalf("含 NB3 的目录内容键 = %q，应与适配之前不同", nb3.contentKey)
	}
	encoded, _ := json.Marshal(nb3.models)
	if lower := strings.ToLower(string(encoded)); strings.Contains(lower, "eightk") || strings.Contains(lower, "imagedefaultsize") {
		t.Fatalf("Model 的新字段不应写进 JSON：%s", encoded)
	}
}

// TestCatalogShareSeparatesEightK 只差 NB3 行 8K（分辨率码 5）或默认分辨率（field 91 的 2 与 3）的两份目录不共用一份；只差非 NB3 行的
// 分辨率码 5 或 field 91 有无的两份目录照旧共用（与适配之前相同）
func TestCatalogShareSeparatesEightK(t *testing.T) {
	shared := func(left, right [][]any) bool {
		t.Helper()
		client := catalogTestClient(t, newCatalogTestTransport())
		for index, rows := range [][][]any{left, right} {
			raw, _ := json.Marshal([]any{rows})
			data, err := ParseModelCatalogRaw(raw)
			if err != nil {
				t.Fatal(err)
			}
			client.PrimeAccountCatalog([]string{"first@example.com", "second@example.com"}[index], BenefitTierFree, data)
		}
		client.catalogMu.RLock()
		defer client.catalogMu.RUnlock()
		return catalogIdentity(client.catalogs["first@example.com"].models) == catalogIdentity(client.catalogs["second@example.com"].models)
	}
	nb3Without8K := nb3TestRow()
	nb3Without8K[76] = []int{1, 2, 3, 4}
	nb3FourK := nb3TestRow()
	nb3FourK[90] = 3
	if shared([][]any{nb3TextRow(), nb3TestRow()}, [][]any{nb3TextRow(), nb3Without8K}) {
		t.Fatal("只差 NB3 行 8K 的两份目录不应共用")
	}
	if shared([][]any{nb3TextRow(), nb3TestRow()}, [][]any{nb3TextRow(), nb3FourK}) {
		t.Fatal("只差 NB3 行默认分辨率（2K 与 4K）的两份目录不应共用")
	}
	if !shared([][]any{nb3TextRow(), nb3TestRow()}, [][]any{nb3TextRow(), nb3TestRow()}) {
		t.Fatal("内容相同的两份目录应共用")
	}
	// 反向：不在 NB3 范围的行只差分辨率码 5、只差 field 91 有无时照旧共用
	oldWith8K := nb3OldImageRow("golden-banana", func(row []any) { row[76] = []int{1, 2, 3, 4, 5} })
	oldWith1K := nb3OldImageRow("golden-banana", func(row []any) { row[90] = 1 })
	if !shared([][]any{nb3TextRow(), nb3OldImageRow("golden-banana", nil)}, [][]any{nb3TextRow(), oldWith8K}) {
		t.Fatal("只差非 NB3 行分辨率码 5 的两份目录应照旧共用")
	}
	if !shared([][]any{nb3TextRow(), nb3OldImageRow("golden-banana", nil)}, [][]any{nb3TextRow(), oldWith1K}) {
		t.Fatal("只差非 NB3 行 field 91=1 有无的两份目录应照旧共用")
	}
}

// TestCatalogInternHashImageFields 只差 ImageEightK 或只差 ImageDefaultSize 的两份账户目录查表键不同（另写一个字节，不塞进已用满 8 位的 flags）
func TestCatalogInternHashImageFields(t *testing.T) {
	base := []Model{{ID: nb3TestID, Methods: []string{"generateContent"}, Capabilities: nb3TestCaps(21, 102), ImageDefaultSize: "2K"}}
	eightK := cloneModels(base)
	eightK[0].ImageEightK = true
	fourK := cloneModels(base)
	fourK[0].ImageDefaultSize = "4K"
	all := cloneModels(base)
	all[0].Paid, all[0].ExtraHighThinking, all[0].BuildUnary = true, true, true
	allEightK := cloneModels(all)
	allEightK[0].ImageEightK = true
	for name, pair := range map[string][2][]Model{"ImageEightK": {base, eightK}, "ImageDefaultSize": {base, fourK}, "flags 全满时 ImageEightK": {all, allEightK}} {
		if catalogInternHash(pair[0]) == catalogInternHash(pair[1]) {
			t.Fatalf("只差 %s 的两份目录查表键相同", name)
		}
	}
}

// TestMergeImageV3Fields 合并多个账户的目录：默认分辨率取较大的一档（与先后无关），8K 取或；同 ID 的行一个账户不在范围、另一个默认 2K 时
// 合并为 2K 且合并结果属于 NB3 范围；ExtraHighThinking 的合并不受影响
func TestMergeImageV3Fields(t *testing.T) {
	row := func(edit func([]any)) []Model {
		return nb3Catalog(t, nb3Row(nb3TestID, []int{21, 47, 49}, edit)).models
	}
	oneK := nb3Catalog(t, nb3Row(nb3TestID, []int{21, 47, 49, 102}, func(row []any) { row[90] = 1 })).models
	twoK := row(func(row []any) { row[90] = 2 })
	outside := row(nil)
	eightK := row(func(row []any) { row[90], row[76] = 2, []int{1, 2, 3, 4, 5} })
	if oneK[0].ImageDefaultSize != "1K" || outside[0].ImageDefaultSize != "" || ImageV3Model(outside[0]) {
		t.Fatalf("样本不对：%+v %+v", oneK[0], outside[0])
	}
	for name, sets := range map[string][][]Model{
		"1K 在前": {oneK, twoK}, "2K 在前": {twoK, oneK}, "不在范围在前": {outside, twoK}, "不在范围在后": {twoK, outside},
	} {
		merged := mergeModelSets(sets)
		if len(merged) != 1 || merged[0].ImageDefaultSize != "2K" || !ImageV3Model(merged[0]) || merged[0].ImageEightK {
			t.Fatalf("%s：合并结果 %+v", name, merged)
		}
	}
	for _, sets := range [][][]Model{{twoK, eightK}, {eightK, twoK}, {outside, eightK}} {
		if merged := mergeModelSets(sets); !merged[0].ImageEightK {
			t.Fatalf("任一账户有 8K 时合并应有 8K：%+v", merged)
		}
	}
	// 与 ExtraHighThinking 一同合并
	withXHigh := cloneModels(twoK)
	withXHigh[0].ExtraHighThinking = true
	merged := mergeModelSets([][]Model{outside, withXHigh})
	if !merged[0].ExtraHighThinking || merged[0].ImageDefaultSize != "2K" {
		t.Fatalf("合并结果 %+v", merged[0])
	}
	if merged := mergeModelSets([][]Model{outside, outside}); merged[0].ImageDefaultSize != "" || merged[0].ImageEightK || ImageV3Model(merged[0]) {
		t.Fatalf("都不在范围时合并结果不应在范围：%+v", merged[0])
	}
}

// TestImageModelInteractionConfigIgnored 图片模型带 [null,null,false,2]：不打 interactions_api、不经 CreateInteractionStream、
// 标 InteractionConfigIgnored，不算 Omni、不被排出 Build；Omni（码 1、25、52、59）带同样的 field 79 照旧；[null,null,1,2] 的文本模型照旧。
// 不在 NB3 范围的图片模型带 [null,null,1,2]（本来就按 GenerateContent 发送）不标 InteractionConfigIgnored、不写说明（内容键与日志行
// 与原先相同）；带视频码 20 的图片行带 [null,null,false,2] 照旧是 Interaction 模型（账户目录指纹不变）
func TestImageModelInteractionConfigIgnored(t *testing.T) {
	omniVideo := []any{nil, nil, nil, nil, []int{3, 2}, nil, nil, []int{3, 4, 5}, nil, []int{5, 1, 2, 3}, []int{4, 15, 1, 10}, []int{1}}
	catalog := nb3Catalog(t,
		nb3Row(nb3TestID, []int{21, 47, 49, 102}, func(row []any) { row[90], row[78] = 2, []any{nil, nil, false, 2} }),
		nb3Row("image-agent", []int{21, 47, 49}, func(row []any) { row[78] = []any{nil, nil, nil, 1} }),
		nb3Row("golden-omni", []int{1, 25, 52, 59}, func(row []any) {
			row[6], row[70], row[71], row[78], row[84] = 65536, omniVideo, []any{nil, nil, nil, nil, nil, 3, []int{1, 3}}, []any{nil, nil, false, 2}, []int{1, 2, 3, 4, 5}
		}),
		nb3Row("text-argon", []int{1, 25, 52}, func(row []any) { row[6], row[78] = 65536, []any{nil, nil, 1, 2} }),
		nb3OldImageRow("image-argon", func(row []any) { row[78] = []any{nil, nil, 1, 2} }),
		nb3Row("video-image", []int{20, 21, 47, 49}, func(row []any) { row[6], row[78] = 8192, []any{nil, nil, false, 2} }),
	)
	for _, id := range []string{nb3TestID, "image-agent"} {
		entry := catalog.entries[id]
		if entry.model.Capabilities["interactions_api"] || entry.defaults.InteractionStream || !entry.defaults.InteractionConfigIgnored ||
			OmniVideoModel(entry.model) || buildExcludedPlaygroundModel(entry.model) {
			t.Fatalf("%s：图片模型的 field 79 应被忽略：model=%+v defaults=%+v", id, entry.model, entry.defaults)
		}
	}
	omni := catalog.entries["golden-omni"]
	if !omni.model.Capabilities["interactions_api"] || !omni.defaults.InteractionStream || omni.defaults.InteractionConfigIgnored || !OmniVideoModel(omni.model) {
		t.Fatalf("Omni 应照旧：model=%+v defaults=%+v", omni.model, omni.defaults)
	}
	for _, id := range []string{"text-argon", "image-argon"} {
		argon := catalog.entries[id]
		if argon.model.Capabilities["interactions_api"] || argon.defaults.InteractionStream || argon.defaults.InteractionConfigIgnored {
			t.Fatalf("%s：[null,null,1,2] 的行应照旧：model=%+v defaults=%+v", id, argon.model, argon.defaults)
		}
	}
	video := catalog.entries["video-image"]
	if !video.model.Capabilities["interactions_api"] || !video.defaults.InteractionStream || video.defaults.InteractionConfigIgnored {
		t.Fatalf("带视频码 20 的图片行带 field 79 应照旧是 Interaction 模型：model=%+v defaults=%+v", video.model, video.defaults)
	}
	// Omni 的编码与改前相同（image_v3_encode 金样 O 的各情形逐字节比对；这里再核对一次不带图片参数的请求能编码出 CreateInteractionStream）
	request := GenerateRequest{Model: "golden-omni", Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}}}
	if _, _, err := EncodeCreateInteractionStreamRequest(request, omni.defaults); err != nil {
		t.Fatal(err)
	}
	// 说明：只有被忽略的图片模型写一行
	if notes := nb3Notes(request, catalog.entries[nb3TestID]); !slices.Contains(notes, imageInteractionConfigIgnoredNote) {
		t.Fatalf("说明 = %v", notes)
	}
	for _, id := range []string{"golden-omni", "text-argon", "image-argon", "video-image"} {
		if notes := nb3Notes(request, catalog.entries[id]); len(notes) != 0 {
			t.Fatalf("%s 不应有说明：%v", id, notes)
		}
	}
	if !reflect.DeepEqual(catalog.entries[nb3TestID].model.Capabilities, nb3TestCaps(21, 47, 49, 102)) {
		t.Fatalf("NB3 行的能力 = %v", catalog.entries[nb3TestID].model.Capabilities)
	}
}
