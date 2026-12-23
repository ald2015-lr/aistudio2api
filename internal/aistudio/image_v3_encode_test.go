package aistudio

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// nb3EncodeConfig 编码一次 Playground GenerateContent 请求，返回 GenerationConfig 数组（根数组下标 3）
func nb3EncodeConfig(t *testing.T, entry modelEntry, config GenerationConfig) []any {
	t.Helper()
	request := GenerateRequest{Model: entry.model.ID, Config: config, Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}}}
	_, wire := playgroundWireRequest(request, entry)
	body, err := EncodeGenerateContentRequest(wire, entry.defaults, RequestContext{})
	if err != nil {
		t.Fatalf("编码出错：%v", err)
	}
	var root []any
	if err := json.Unmarshal(body, &root); err != nil {
		t.Fatal(err)
	}
	generation, _ := root[3].([]any)
	return generation
}

// nb3ConfigAt 返回 GenerationConfig 数组下标 index 的值（数组不够长时为 nil）
func nb3ConfigAt(config []any, index int) any {
	if index >= len(config) {
		return nil
	}
	return config[index]
}

// TestEncodeImageV3 NB3（选中账户 field 91=2、没有码 64、field 6 为空）按官网方式发送：不发最大输出（客户端给了也不发，写一行说明），
// 默认 2K，只给宽高比时补 2K，auto 不发尺寸，8K 原样；field 91 缺失但有码 102 时默认 1K；带码 64 且 field 6 有值时照常发最大输出；
// Build 同样。不在 NB3 范围、没有码 64 与输出上限的图片模型 I0：客户端没给最大输出时不发、不报错（兜底，写一行说明），给了照发；
// 文本模型目录没有输出上限时照旧报错。续写计划仍按现有的图片模型分支排除 NB3
func TestEncodeImageV3(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(),
		nb3Row("nb3-background-only", []int{21, 47, 49, 102}, nil),
		nb3Row("nb3-with-64", []int{21, 47, 49, 64, 102}, func(row []any) { row[6], row[90] = 32768, 2 }),
		nb3Row("golden-banana-open", []int{21, 47, 49}, nil),
		nb3Row("text-no-limit", []int{1, 9, 10}, nil),
	)
	nb3 := catalog.entries[nb3TestID]
	limit := func(value int64) *int64 { return &value }
	image := func(aspect, size string) *ImageConfig { return &ImageConfig{AspectRatio: aspect, ImageSize: size} }
	cases := []struct {
		name   string
		config GenerationConfig
		image  any // GenerationConfig 第 27 项（下标 26），nil 为不发
	}{
		{"普通文字提示", GenerationConfig{}, []any{nil, "2K"}},
		{"客户端给了最大输出", GenerationConfig{MaxOutputTokens: limit(1000)}, []any{nil, "2K"}},
		{"只给宽高比", GenerationConfig{ImageConfig: image("16:9", "")}, []any{"16:9", "2K"}},
		{"4K", GenerationConfig{ImageConfig: image("", "4K")}, []any{nil, "4K"}},
		{"auto", GenerationConfig{ImageConfig: image("", "auto")}, nil},
		{"AUTO 带空格", GenerationConfig{ImageConfig: image("", " AUTO ")}, nil},
		{"auto 与 1:1", GenerationConfig{ImageConfig: image("1:1", "auto")}, []any{"1:1"}},
		{"8K 原样", GenerationConfig{ImageConfig: image("", "8K")}, []any{nil, "8K"}},
		{"空 ImageConfig", GenerationConfig{ImageConfig: &ImageConfig{}}, []any{nil, "2K"}},
	}
	for _, test := range cases {
		config := nb3EncodeConfig(t, nb3, test.config)
		if value := nb3ConfigAt(config, 3); value != nil {
			t.Fatalf("%s：NB3 不应发最大输出，[3] = %v", test.name, value)
		}
		if got := nb3ConfigAt(config, 26); !reflect.DeepEqual(got, test.image) {
			t.Fatalf("%s：[26] = %#v，期望 %#v（整个 config %v）", test.name, got, test.image, config)
		}
		if test.image == nil && len(config) > 26 {
			t.Fatalf("%s：auto 不发尺寸时 GenerationConfig 不应补到第 27 项：%v", test.name, config)
		}
	}
	// 请求说明：客户端给了最大输出时一行，没给时没有
	request := GenerateRequest{Model: nb3TestID, Config: GenerationConfig{MaxOutputTokens: limit(1000)}}
	if notes := nb3Notes(request, nb3); !slices.Equal(notes, []string{nb3MaxOutputNotSentNote}) {
		t.Fatalf("说明 = %v", notes)
	}
	if notes := nb3Notes(GenerateRequest{Model: nb3TestID}, nb3); len(notes) != 0 {
		t.Fatalf("客户端没给最大输出时不写说明：%v", notes)
	}
	// field 91 缺失但有码 102：默认 1K
	if got := nb3ConfigAt(nb3EncodeConfig(t, catalog.entries["nb3-background-only"], GenerationConfig{}), 26); !reflect.DeepEqual(got, []any{nil, "1K"}) {
		t.Fatalf("field 91 缺失时默认 1K，实际 %v", got)
	}
	// 带码 64 且 field 6 有值：照常发最大输出
	withLimit := catalog.entries["nb3-with-64"]
	if got := nb3ConfigAt(nb3EncodeConfig(t, withLimit, GenerationConfig{}), 3); got != float64(32768) {
		t.Fatalf("带码 64 的 NB3 应发最大输出 32768，实际 %v", got)
	}
	if got := nb3ConfigAt(nb3EncodeConfig(t, withLimit, GenerationConfig{MaxOutputTokens: limit(1000)}), 3); got != float64(1000) {
		t.Fatalf("带码 64 的 NB3 应发客户端的最大输出 1000，实际 %v", got)
	}
	// Build 通道：不发 maxOutputTokens，imageConfig 默认 2K
	_, wire := playgroundWireRequest(GenerateRequest{Model: nb3TestID, Config: GenerationConfig{MaxOutputTokens: limit(1000)},
		Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}}}, nb3)
	path, body, err := EncodeBuildGenerateRequest(wire, nb3.defaults, wire.ImageRoute, false)
	if err != nil {
		t.Fatal(err)
	}
	var build struct {
		GenerationConfig map[string]json.RawMessage `json:"generationConfig"`
	}
	if err := json.Unmarshal(body, &build); err != nil {
		t.Fatal(err)
	}
	if _, ok := build.GenerationConfig["maxOutputTokens"]; ok || string(build.GenerationConfig["imageConfig"]) != `{"imageSize":"2K"}` ||
		!strings.Contains(path, nb3TestID) {
		t.Fatalf("Build：%s %s", path, body)
	}

	// I0：客户端没给最大输出时不发、不报错，写一行说明；给了照发
	open := catalog.entries["golden-banana-open"]
	if open.defaults.ImageV3 || !open.defaults.ImageMaxOutputOptional {
		t.Fatalf("I0 的默认值 = %+v", open.defaults)
	}
	config := nb3EncodeConfig(t, open, GenerationConfig{})
	if nb3ConfigAt(config, 3) != nil || !reflect.DeepEqual(nb3ConfigAt(config, 26), []any{nil, "1K"}) {
		t.Fatalf("I0 客户端没给最大输出：config = %v", config)
	}
	if notes := nb3Notes(GenerateRequest{Model: open.model.ID}, open); !slices.Equal(notes, []string{imageMaxOutputFallbackNote}) {
		t.Fatalf("I0 兜底的说明 = %v", notes)
	}
	for _, zero := range []int64{0, -5} {
		if got := nb3ConfigAt(nb3EncodeConfig(t, open, GenerationConfig{MaxOutputTokens: limit(zero)}), 3); got != nil {
			t.Fatalf("I0 客户端给了非正数 %d：不应发最大输出，实际 %v", zero, got)
		}
	}
	if got := nb3ConfigAt(nb3EncodeConfig(t, open, GenerationConfig{MaxOutputTokens: limit(1000)}), 3); got != float64(1000) {
		t.Fatalf("I0 客户端给了 1000 应照发，实际 %v", got)
	}
	if notes := nb3Notes(GenerateRequest{Model: open.model.ID, Config: GenerationConfig{MaxOutputTokens: limit(1000)}}, open); len(notes) != 0 {
		t.Fatalf("I0 客户端给了上限时不写说明：%v", notes)
	}
	// 最大输出下限把客户端的 0 提高之后照发（说明与编码同一判断）
	floored := GenerateRequest{Model: open.model.ID, MinOutputTokens: 2048, Config: GenerationConfig{MaxOutputTokens: limit(0)},
		Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}}}
	if notes := nb3Notes(floored, open); len(notes) != 0 {
		t.Fatalf("下限提高之后会照发最大输出，不应写兜底说明：%v", notes)
	}
	_, flooredWire := playgroundWireRequest(floored, open)
	if body, err := EncodeGenerateContentRequest(flooredWire, open.defaults, RequestContext{}); err != nil || !strings.Contains(string(body), ",2048,") {
		t.Fatalf("下限提高之后应发 2048：%s %v", body, err)
	}
	// Build 通道的 I0 同样
	_, openWire := playgroundWireRequest(GenerateRequest{Model: open.model.ID, Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}}}, open)
	if _, body, err := EncodeBuildGenerateRequest(openWire, open.defaults, openWire.ImageRoute, false); err != nil || strings.Contains(string(body), "maxOutputTokens") {
		t.Fatalf("Build 的 I0：%s %v", body, err)
	}
	// 文本模型目录没有输出上限：照旧报错
	text := catalog.entries["text-no-limit"]
	textRequest := GenerateRequest{Model: text.model.ID, Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "你好"}}}}}
	if _, err := EncodeGenerateContentRequest(textRequest, text.defaults, RequestContext{}); err == nil || !strings.Contains(err.Error(), "模型目录缺少有效 output token limit") {
		t.Fatalf("文本模型目录没有输出上限应照旧报错，实际 %v", err)
	}
	if notes := nb3Notes(textRequest, text); len(notes) != 0 {
		t.Fatalf("文本模型不写说明：%v", notes)
	}
	// 续写计划：NB3 仍由现有的图片模型分支排除
	long := GenerateRequest{Model: nb3TestID, LongOutput: true, Contents: textRequest.Contents}
	if plan, skip := newContinuationPlan(long, nb3.defaults, nb3TestID); plan != nil || skip != "该模型是图片模型" {
		t.Fatalf("续写计划 = %v，原因 %q", plan, skip)
	}
	long.AntiTruncation = &AntiTruncationOptions{Disabled: true}
	if plan, skip := newLegacyLongPlan(long, nb3.defaults, nb3TestID); plan != nil || skip != "该模型是图片模型" {
		t.Fatalf("抗截断关闭的续写计划 = %v，原因 %q", plan, skip)
	}
}

// TestEncodeImageV3OnlyNB3 同一请求分别发给 NB3 行与旧图片模型 I 行：I 的请求体与 image_v3_encode 金样相同（金样逐字节比对已覆盖，这里
// 核对同一份目录里两行并存时互不影响），NB3 的按本规格（默认 2K、不发最大输出）
func TestEncodeImageV3OnlyNB3(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(), nb3OldImageRow("golden-banana", nil))
	var golden map[string]imageV3EncodeRecord
	data, err := os.ReadFile(imageV3EncodeGoldenFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	for _, item := range imageV3EncodeConfigs() {
		request := GenerateRequest{Model: "golden-banana", Config: item.config, Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}}}
		_, wire := playgroundWireRequest(request, catalog.entries["golden-banana"])
		body, err := EncodeGenerateContentRequest(wire, catalog.entries["golden-banana"].defaults, RequestContext{})
		if err != nil {
			t.Fatal(err)
		}
		if want := golden["I/"+item.name].Generate; string(body) != want {
			t.Fatalf("%s：I 的请求体与金样不同\n得到 %s\n金样 %s", item.name, body, want)
		}
		config := nb3EncodeConfig(t, catalog.entries[nb3TestID], item.config)
		if nb3ConfigAt(config, 3) != nil {
			t.Fatalf("%s：NB3 不应发最大输出：%v", item.name, config)
		}
	}
}

// TestGenerateReportsNB3Notes 经 Client.Generate 发送：NB3 客户端给了最大输出时请求体不带 [3]、写一行说明；I0 客户端没给最大输出时
// 照常发送（原先本地报错）、写一行兜底说明；带 field 79 的图片模型按 GenerateContent 发送、写一行说明
func TestGenerateReportsNB3Notes(t *testing.T) {
	// 一段正文帧与完成帧（Playground GenerateContent 的写法）
	stream := "[[" + `[[[[[[null,"好的"]],"model"]]]]` + "," + `[[[null,1]],null,[10,5,15]]` + "]]"
	catalog := nb3Catalog(t, nb3TestRow(), nb3Row("golden-banana-open", []int{21, 47, 49}, nil),
		nb3Row("image-interaction", []int{21, 47, 49, 102}, func(row []any) { row[90], row[78] = 2, []any{nil, nil, false, 2} }))
	limit := int64(1000)
	for _, test := range []struct {
		model  string
		config GenerationConfig
		note   string
	}{
		{nb3TestID, GenerationConfig{MaxOutputTokens: &limit}, nb3MaxOutputNotSentNote},
		{"golden-banana-open", GenerationConfig{}, imageMaxOutputFallbackNote},
		{"image-interaction", GenerationConfig{}, imageInteractionConfigIgnoredNote},
	} {
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){streamResponse(stream)}}
		client := regenClient(t, "test", upstream)
		client.catalogs["alice@example.com"] = catalog
		notes := &noteRecorder{}
		request := regenRequest(test.model)
		request.Config = test.config
		events, err := client.Generate(notes.context(context.Background()), request)
		if err != nil {
			t.Fatalf("%s：%v", test.model, err)
		}
		if got := collectEvents(t, events); joinedText(got) != "好的" {
			t.Fatalf("%s：事件 %+v", test.model, got)
		}
		if notes.count(test.note) != 1 || len(notes.notes) != 1 {
			t.Fatalf("%s：说明 %v，期望一行 %q", test.model, notes.notes, test.note)
		}
		upstream.mu.Lock()
		body := upstream.bodies[0]
		upstream.mu.Unlock()
		var root []any
		if err := json.Unmarshal([]byte(body), &root); err != nil || len(root) < 4 {
			t.Fatalf("%s：请求体 %s 不是 GenerateContent", test.model, body)
		}
		if config, _ := root[3].([]any); nb3ConfigAt(config, 3) != nil {
			t.Fatalf("%s：不应发最大输出：%s", test.model, body)
		}
	}
}

// nb3BuildImageConfig 按 Build 通道编码一次，返回 generationConfig.imageConfig 的 JSON（没有时为空串）
func nb3BuildImageConfig(t *testing.T, entry modelEntry, config GenerationConfig) string {
	t.Helper()
	_, wire := playgroundWireRequest(GenerateRequest{Model: entry.model.ID, Config: config,
		Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}}}, entry)
	_, body, err := EncodeBuildGenerateRequest(wire, entry.defaults, wire.ImageRoute, false)
	if err != nil {
		t.Fatal(err)
	}
	var build struct {
		GenerationConfig map[string]json.RawMessage `json:"generationConfig"`
	}
	if err := json.Unmarshal(body, &build); err != nil {
		t.Fatal(err)
	}
	return string(build.GenerationConfig["imageConfig"])
}

// TestEncodeImageV3BackgroundTask NB3（选中账户有码 102、field 91=2）的 GenerationConfig 第 27 项为 [宽高比, 尺寸, 背景, 任务]：背景 auto、transparent、
// opaque 依次为 1、2、3，任务 upscale、svg_layering 为 1、2，末尾没有值的项不发（只有宽高比与尺寸时仍是两项）；不认识的取值不发。账户没有码 102 时
// 编码层同样不发背景（双保险），任务照发；不在 NB3 范围的旧图片模型不看背景与任务，与不带这两项时逐字节相同；Build 通道的 imageConfig 只有
// 宽高比与尺寸
func TestEncodeImageV3BackgroundTask(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(),
		nb3Row("nb3-no-background", []int{21, 47, 49}, func(row []any) { row[90] = 2 }),
		nb3OldImageRow("golden-banana", nil),
	)
	nb3 := catalog.entries[nb3TestID]
	if !nb3.defaults.ImageV3 || !nb3.defaults.ImageBackground {
		t.Fatalf("NB3 的默认值 = %+v", nb3.defaults)
	}
	image := func(aspect, size, background, task string) *ImageConfig {
		return &ImageConfig{AspectRatio: aspect, ImageSize: size, Background: background, Task: task}
	}
	for _, test := range []struct {
		name   string
		config *ImageConfig
		wire   any
	}{
		{"透明背景", image("", "", "transparent", ""), []any{nil, "2K", float64(2)}},
		{"不透明背景与宽高比", image("1:1", "", "opaque", ""), []any{"1:1", "2K", float64(3)}},
		{"自动背景", image("", "", "auto", ""), []any{nil, "2K", float64(1)}},
		{"放大与 4K", image("", "4K", "", "upscale"), []any{nil, "4K", nil, float64(1)}},
		{"分层 SVG", image("", "", "", "svg_layering"), []any{nil, "2K", nil, float64(2)}},
		{"背景与任务", image("16:9", "", "transparent", "svg_layering"), []any{"16:9", "2K", float64(2), float64(2)}},
		{"auto 尺寸与任务", image("", "auto", "", "upscale"), []any{nil, nil, nil, float64(1)}},
		{"末尾不补 null", image("1:1", "2K", "", ""), []any{"1:1", "2K"}},
		{"不认识的背景与任务不发", image("", "", "paint", "draw"), []any{nil, "2K"}},
	} {
		config := nb3EncodeConfig(t, nb3, GenerationConfig{ImageConfig: test.config})
		if got := nb3ConfigAt(config, 26); !reflect.DeepEqual(got, test.wire) {
			t.Fatalf("%s：[26] = %#v，期望 %#v", test.name, got, test.wire)
		}
	}

	// 账户没有码 102（靠 field 91=2 在 NB3 范围）：编码层不发背景，任务照发
	noBackground := catalog.entries["nb3-no-background"]
	if !noBackground.defaults.ImageV3 || noBackground.defaults.ImageBackground {
		t.Fatalf("没有码 102 的 NB3 默认值 = %+v", noBackground.defaults)
	}
	if got := nb3ConfigAt(nb3EncodeConfig(t, noBackground, GenerationConfig{ImageConfig: image("", "", "transparent", "upscale")}), 26); !reflect.DeepEqual(got, []any{nil, "2K", nil, float64(1)}) {
		t.Fatalf("没有码 102 时不发背景：[26] = %#v", got)
	}

	// 旧图片模型：背景与任务不发，请求体与不带这两项时逐字节相同
	old := catalog.entries["golden-banana"]
	for _, base := range []*ImageConfig{image("16:9", "", "", ""), image("", "4K", "", ""), image("", "", "", ""), image("1:1", "auto", "", "")} {
		with := *base
		with.Background, with.Task = "transparent", "upscale"
		request := func(config *ImageConfig) []byte {
			_, wire := playgroundWireRequest(GenerateRequest{Model: old.model.ID, Config: GenerationConfig{ImageConfig: config},
				Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}}}, old)
			body, err := EncodeGenerateContentRequest(wire, old.defaults, RequestContext{})
			if err != nil {
				t.Fatal(err)
			}
			return body
		}
		if got, want := request(&with), request(base); string(got) != string(want) {
			t.Fatalf("旧图片模型带背景与任务时请求体应不变\n得到 %s\n期望 %s", got, want)
		}
	}

	// Build 通道：imageConfig 只有宽高比与尺寸（背景与任务即使没有被清掉也不带）
	if got := nb3BuildImageConfig(t, nb3, GenerationConfig{ImageConfig: image("1:1", "", "transparent", "upscale")}); got != `{"aspectRatio":"1:1","imageSize":"2K"}` {
		t.Fatalf("Build 的 imageConfig = %s", got)
	}
}

// TestPrepareImageConfigForAccount 按所选账户的目录行与通道整理背景与任务：Build 两项都不带；账户没有码 102 不带背景；账户不在 NB3 范围不带任务
// （旧图片模型两项都丢、各写一行）；带码 102 却不在范围的文本行不带背景；NB3 范围的 512（含 Gemini 的枚举名）不分通道改为 1K、写一行，其他分辨率与
// 不在范围的账户照旧。要改时换成新的 ImageConfig，原指针指向的内容不变（换号的各次尝试共用）；
// 清空后照旧是非 nil 的 ImageConfig；没有背景与任务、没有 ImageConfig 时原样返回、没有说明
func TestPrepareImageConfigForAccount(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(),
		nb3Row("nb3-no-background", []int{21, 47, 49}, func(row []any) { row[90] = 2 }),
		nb3OldImageRow("golden-banana", nil),
		nb3Row("text-background", []int{1, 9, 10, 102}, func(row []any) { row[6] = 8192 }),
	)
	both := func() *ImageConfig {
		return &ImageConfig{AspectRatio: "16:9", Background: "transparent", Task: "upscale"}
	}
	outOfScope := func(field string) string { return imageOptionOutOfScopeNote(field) }
	for _, test := range []struct {
		name   string
		model  string
		build  bool
		config *ImageConfig
		want   *ImageConfig // 整理后的 ImageConfig；nil 表示保持原指针
		notes  []string
	}{
		{"NB3 照发", nb3TestID, false, both(), nil, nil},
		{"Build 两项都不带", nb3TestID, true, both(), &ImageConfig{AspectRatio: "16:9"}, []string{imageOptionsBuildNote}},
		{"Build 只有背景", nb3TestID, true, &ImageConfig{Background: "opaque"}, &ImageConfig{}, []string{imageOptionsBuildNote}},
		{"没有码 102", "nb3-no-background", false, both(), &ImageConfig{AspectRatio: "16:9", Task: "upscale"}, []string{imageBackgroundUnsupportedNote}},
		{"没有码 102 只有任务", "nb3-no-background", false, &ImageConfig{Task: "svg_layering"}, nil, nil},
		{"旧图片模型", "golden-banana", false, both(), &ImageConfig{AspectRatio: "16:9"}, []string{imageBackgroundUnsupportedNote, outOfScope("task")}},
		{"旧图片模型只有任务", "golden-banana", false, &ImageConfig{Task: "upscale"}, &ImageConfig{}, []string{outOfScope("task")}},
		{"带码 102 的文本行", "text-background", false, &ImageConfig{Background: "auto"}, &ImageConfig{}, []string{outOfScope("background")}},
		{"没有背景与任务", "golden-banana", true, &ImageConfig{AspectRatio: "16:9", ImageSize: "auto"}, nil, nil},
		{"512", nb3TestID, false, &ImageConfig{AspectRatio: "16:9", ImageSize: "512"}, &ImageConfig{AspectRatio: "16:9", ImageSize: "1K"}, []string{ImageV3Size512Note}},
		{"512 经 Build", nb3TestID, true, &ImageConfig{ImageSize: " 512 ", Background: "auto"}, &ImageConfig{ImageSize: "1K"},
			[]string{ImageV3Size512Note, imageOptionsBuildNote}},
		{"512 的枚举名、没有码 102", "nb3-no-background", false, &ImageConfig{ImageSize: "IMAGE_SIZE_FIVE_TWELVE", FromChat: true},
			&ImageConfig{ImageSize: "1K", FromChat: true}, []string{ImageV3Size512Note}},
		{"512 与背景", nb3TestID, false, &ImageConfig{ImageSize: "512", Background: "opaque"}, &ImageConfig{ImageSize: "1K", Background: "opaque"},
			[]string{ImageV3Size512Note}},
		{"像素尺寸不动", nb3TestID, false, &ImageConfig{ImageSize: "512x512"}, nil, nil},
		{"旧图片模型的 512", "golden-banana", false, &ImageConfig{ImageSize: "512"}, nil, nil},
	} {
		original := test.config
		snapshot := *original
		request := GenerateRequest{Model: test.model, Config: GenerationConfig{ImageConfig: original}}
		notes := prepareImageConfigForAccount(&request, catalog.entries[test.model], test.build)
		if !slices.Equal(notes, test.notes) {
			t.Fatalf("%s：说明 %q，期望 %q", test.name, notes, test.notes)
		}
		if *original != snapshot {
			t.Fatalf("%s：不应改动原来的 ImageConfig：%+v", test.name, *original)
		}
		switch {
		case test.want == nil && request.Config.ImageConfig != original:
			t.Fatalf("%s：没有要丢的项时应保持原指针", test.name)
		case test.want != nil && (request.Config.ImageConfig == original || request.Config.ImageConfig == nil || *request.Config.ImageConfig != *test.want):
			t.Fatalf("%s：整理后 = %+v，期望 %+v（新的非 nil 指针）", test.name, request.Config.ImageConfig, *test.want)
		}
	}
	request := GenerateRequest{Model: nb3TestID}
	if notes := prepareImageConfigForAccount(&request, catalog.entries[nb3TestID], true); notes != nil || request.Config.ImageConfig != nil {
		t.Fatalf("没有 ImageConfig：说明 %q，ImageConfig %+v", notes, request.Config.ImageConfig)
	}
}

// TestGenerateImageOptionsPerAccount 经 Client.Generate 发送带背景与任务的请求：NB3 账户（有码 102）照发 [null,"2K",2,1]、不写说明；没有码 102 的 NB3
// 账户只发任务、写一行；旧图片模型账户的请求体与不带两项时逐字节相同、写两行；经 Build 通道发送时 imageConfig 只有尺寸、写一行。客户端请求里的
// ImageConfig 发送后不变（换号的下一次尝试照样看到客户端原来的要求）
func TestGenerateImageOptionsPerAccount(t *testing.T) {
	stream := "[[" + `[[[[[[null,"好的"]],"model"]]]]` + "," + `[[[null,1]],null,[10,5,15]]` + "]]"
	catalog := nb3Catalog(t, nb3TestRow(),
		nb3Row("nb3-no-background", []int{21, 47, 49}, func(row []any) { row[90] = 2 }),
		nb3OldImageRow("golden-banana", nil),
	)
	send := func(model string, config *ImageConfig) (string, []string) {
		t.Helper()
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){streamResponse(stream)}}
		client := regenClient(t, "test", upstream)
		client.catalogs["alice@example.com"] = catalog
		notes := &noteRecorder{}
		request := regenRequest(model)
		request.Config.ImageConfig = config
		events, err := client.Generate(notes.context(context.Background()), request)
		if err != nil {
			t.Fatalf("%s：%v", model, err)
		}
		if got := collectEvents(t, events); joinedText(got) != "好的" {
			t.Fatalf("%s：事件 %+v", model, got)
		}
		upstream.mu.Lock()
		defer upstream.mu.Unlock()
		return upstream.bodies[0], notes.notes
	}
	full := func() *ImageConfig { return &ImageConfig{Background: "transparent", Task: "svg_layering"} }

	config := full()
	body, notes := send(nb3TestID, config)
	if _, generation := nb3GenerateRoot(t, body); !reflect.DeepEqual(nb3ConfigAt(generation, 26), []any{nil, "2K", float64(2), float64(2)}) || len(notes) != 0 {
		t.Fatalf("NB3：[26] = %v，说明 %q", nb3ConfigAt(generation, 26), notes)
	}
	if *config != *full() {
		t.Fatalf("客户端的 ImageConfig 被改动：%+v", *config)
	}

	config = full()
	body, notes = send("nb3-no-background", config)
	if _, generation := nb3GenerateRoot(t, body); !reflect.DeepEqual(nb3ConfigAt(generation, 26), []any{nil, "2K", nil, float64(2)}) ||
		!slices.Equal(notes, []string{imageBackgroundUnsupportedNote}) {
		t.Fatalf("没有码 102：[26] = %v，说明 %q", nb3ConfigAt(generation, 26), notes)
	}
	if *config != *full() {
		t.Fatalf("客户端的 ImageConfig 被改动：%+v", *config)
	}

	plain, _ := send("golden-banana", &ImageConfig{})
	body, notes = send("golden-banana", full())
	if body != plain || !slices.Equal(notes, []string{imageBackgroundUnsupportedNote, imageOptionOutOfScopeNote("task")}) {
		t.Fatalf("旧图片模型：请求体\n%s\n不带两项时\n%s\n说明 %q", body, plain, notes)
	}

	// Build 通道：账户的 Playground 目录里有 NB3，按 Playground 的目录行编码，imageConfig 只有尺寸
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
		streamResponse("[[" + buildPlainItems(buildTextChunk("好的"), buildStopChunk()) + "]]"),
	}}
	client := buildTestClient(t, upstream, false)
	client.catalogs["alice@example.com"] = catalog
	recorder := &noteRecorder{}
	request := regenRequest(nb3TestID)
	config = full()
	request.Config.ImageConfig = config
	events, err := client.Generate(buildTestContext(recorder.context(context.Background())), request)
	if err != nil {
		t.Fatal(err)
	}
	if got := collectEvents(t, events); joinedText(got) != "好的" {
		t.Fatalf("Build：事件 %+v", got)
	}
	upstream.mu.Lock()
	sent := upstream.bodies[0]
	upstream.mu.Unlock()
	if !strings.Contains(sent, `\"imageConfig\":{\"imageSize\":\"2K\"}`) || strings.Contains(sent, "background") || strings.Contains(sent, "svg") ||
		!slices.Equal(recorder.notes, []string{imageOptionsBuildNote}) {
		t.Fatalf("Build：请求体 %s，说明 %q", sent, recorder.notes)
	}
	if *config != *full() {
		t.Fatalf("客户端的 ImageConfig 被改动：%+v", *config)
	}
}

// nb3GenerateRoot 解出 GenerateContent 请求体的根数组与 GenerationConfig（根数组下标 3）
func nb3GenerateRoot(t *testing.T, body string) ([]any, []any) {
	t.Helper()
	var root []any
	if err := json.Unmarshal([]byte(body), &root); err != nil || len(root) < 4 {
		t.Fatalf("不是 GenerateContent 请求体：%s", body)
	}
	generation, _ := root[3].([]any)
	return root, generation
}

// TestPrepareImageConfigChatSizeAuto Chat 写的 image_size auto（ChatSizeAuto，协议层按合并目录判为 NB3 范围收下）：所选账户的目录行在 NB3 范围时
// 保留（由编码层省略尺寸），不在范围时清掉并写一行说明；Chat 写的（FromChat）清完四项都空时整个去掉，Gemini 写的照旧保留非 nil 的空
// ImageConfig；Gemini 写的 imageSize auto（没有 ChatSizeAuto）不看。原来的 ImageConfig 不被改动
func TestPrepareImageConfigChatSizeAuto(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(),
		nb3Row("nb3-no-background", []int{21, 47, 49}, func(row []any) { row[90] = 2 }),
		nb3OldImageRow("golden-banana", nil),
	)
	chatAuto := func(aspect string) *ImageConfig {
		return &ImageConfig{AspectRatio: aspect, ImageSize: "auto", ChatSizeAuto: true, FromChat: true}
	}
	outOfScope := imageOptionOutOfScopeNote
	for _, test := range []struct {
		name   string
		model  string
		build  bool
		config *ImageConfig
		want   *ImageConfig // 整理后的 ImageConfig；nil 表示保持原指针
		gone   bool         // 整理后整个去掉
		notes  []string
	}{
		{"NB3 账户保留 auto", nb3TestID, false, chatAuto(""), nil, false, nil},
		{"NB3 账户经 Build 保留 auto", nb3TestID, true, chatAuto("16:9"), nil, false, nil},
		{"不在范围的账户只有 auto", "golden-banana", false, chatAuto(""), nil, true, []string{imageChatSizeAutoNote}},
		{"不在范围的账户经 Build 只有 auto", "golden-banana", true, chatAuto(""), nil, true, []string{imageChatSizeAutoNote}},
		{"不在范围的账户保留宽高比", "golden-banana", false, chatAuto("16:9"), &ImageConfig{AspectRatio: "16:9", FromChat: true}, false,
			[]string{imageChatSizeAutoNote}},
		{"不在范围的账户 auto 加背景与任务", "golden-banana", false,
			&ImageConfig{ImageSize: "AUTO", Background: "transparent", Task: "upscale", ChatSizeAuto: true, FromChat: true}, nil, true,
			[]string{imageChatSizeAutoNote, imageBackgroundUnsupportedNote, outOfScope("task")}},
		{"不在范围的账户经 Build 的 auto 加背景", "golden-banana", true,
			&ImageConfig{AspectRatio: "1:1", ImageSize: "auto", Background: "opaque", ChatSizeAuto: true, FromChat: true},
			&ImageConfig{AspectRatio: "1:1", FromChat: true}, false, []string{imageChatSizeAutoNote, imageOptionsBuildNote}},
		// Gemini 写的 auto 不看：旧编码器照旧发 [null,"auto"]
		{"Gemini 的 auto", "golden-banana", false, &ImageConfig{ImageSize: "auto"}, nil, false, nil},
		{"Gemini 的 auto 与任务", "golden-banana", false, &ImageConfig{ImageSize: "auto", Task: "upscale"}, &ImageConfig{ImageSize: "auto"}, false,
			[]string{outOfScope("task")}},
		// Chat 写的只有背景、账户没有码 102：清空后整个去掉；Gemini 写的照旧留下空的 ImageConfig
		{"Chat 只有背景、账户没有码 102", "nb3-no-background", false, &ImageConfig{Background: "transparent", FromChat: true}, nil, true,
			[]string{imageBackgroundUnsupportedNote}},
		{"Gemini 只有背景、账户没有码 102", "nb3-no-background", false, &ImageConfig{Background: "transparent"}, &ImageConfig{}, false,
			[]string{imageBackgroundUnsupportedNote}},
		{"Chat 只有任务、经 Build", nb3TestID, true, &ImageConfig{Task: "svg_layering", FromChat: true}, nil, true, []string{imageOptionsBuildNote}},
		{"Chat 的尺寸与任务、经 Build", nb3TestID, true, &ImageConfig{ImageSize: "4K", Task: "svg_layering", FromChat: true},
			&ImageConfig{ImageSize: "4K", FromChat: true}, false, []string{imageOptionsBuildNote}},
		{"Chat 写的 4K 不受影响", "golden-banana", false, &ImageConfig{ImageSize: "4K", FromChat: true}, nil, false, nil},
	} {
		original := test.config
		snapshot := *original
		request := GenerateRequest{Model: test.model, Config: GenerationConfig{ImageConfig: original}}
		notes := prepareImageConfigForAccount(&request, catalog.entries[test.model], test.build)
		if !slices.Equal(notes, test.notes) {
			t.Fatalf("%s：说明 %q，期望 %q", test.name, notes, test.notes)
		}
		if *original != snapshot {
			t.Fatalf("%s：不应改动原来的 ImageConfig：%+v", test.name, *original)
		}
		switch {
		case test.gone:
			if request.Config.ImageConfig != nil {
				t.Fatalf("%s：清空后应整个去掉：%+v", test.name, *request.Config.ImageConfig)
			}
		case test.want == nil && request.Config.ImageConfig != original:
			t.Fatalf("%s：没有要丢的项时应保持原指针", test.name)
		case test.want != nil && (request.Config.ImageConfig == original || request.Config.ImageConfig == nil || *request.Config.ImageConfig != *test.want):
			t.Fatalf("%s：整理后 = %+v，期望 %+v（新的非 nil 指针）", test.name, request.Config.ImageConfig, *test.want)
		}
	}
}

// TestGenerateChatSizeAuto 经 Client.Generate 发送：Chat 写的 image_size auto 落到不在 NB3 范围的账户时，请求体与没写 image_config 时逐字节相同
// （旧编码器默认 [null,"1K"]），写一行说明；落到 NB3 账户时不带第 27 项、不写说明；Gemini 写的 auto（没有 ChatSizeAuto）落到不在范围的账户
// 照旧 [null,"auto"]、不写说明；Chat 写的宽高比加 auto 落到不在范围的账户时只发宽高比。客户端的 ImageConfig 发送后不变
func TestGenerateChatSizeAuto(t *testing.T) {
	stream := "[[" + `[[[[[[null,"好的"]],"model"]]]]` + "," + `[[[null,1]],null,[10,5,15]]` + "]]"
	catalog := nb3Catalog(t, nb3TestRow(), nb3OldImageRow("golden-banana", nil))
	send := func(model string, config *ImageConfig) (string, []string) {
		t.Helper()
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){streamResponse(stream)}}
		client := regenClient(t, "test", upstream)
		client.catalogs["alice@example.com"] = catalog
		notes := &noteRecorder{}
		request := regenRequest(model)
		request.Config.ImageConfig = config
		var snapshot ImageConfig
		if config != nil {
			snapshot = *config
		}
		events, err := client.Generate(notes.context(context.Background()), request)
		if err != nil {
			t.Fatalf("%s：%v", model, err)
		}
		if got := collectEvents(t, events); joinedText(got) != "好的" {
			t.Fatalf("%s：事件 %+v", model, got)
		}
		if config != nil && *config != snapshot {
			t.Fatalf("%s：客户端的 ImageConfig 被改动：%+v", model, *config)
		}
		upstream.mu.Lock()
		defer upstream.mu.Unlock()
		return upstream.bodies[0], notes.notes
	}
	chatAuto := func(aspect string) *ImageConfig {
		return &ImageConfig{AspectRatio: aspect, ImageSize: "auto", ChatSizeAuto: true, FromChat: true}
	}

	// 不在范围的账户：与没写 image_config 时逐字节相同
	plain, plainNotes := send("golden-banana", nil)
	if _, generation := nb3GenerateRoot(t, plain); !reflect.DeepEqual(nb3ConfigAt(generation, 26), []any{nil, "1K"}) || len(plainNotes) != 0 {
		t.Fatalf("没写 image_config：[26] = %v，说明 %q", nb3ConfigAt(generation, 26), plainNotes)
	}
	body, notes := send("golden-banana", chatAuto(""))
	if body != plain || !slices.Equal(notes, []string{imageChatSizeAutoNote}) {
		t.Fatalf("Chat 的 auto 落到不在范围的账户：请求体\n%s\n没写时\n%s\n说明 %q", body, plain, notes)
	}
	body, notes = send("golden-banana", chatAuto("16:9"))
	if _, generation := nb3GenerateRoot(t, body); !reflect.DeepEqual(nb3ConfigAt(generation, 26), []any{"16:9"}) ||
		!slices.Equal(notes, []string{imageChatSizeAutoNote}) {
		t.Fatalf("Chat 的宽高比加 auto：[26] = %v，说明 %q", nb3ConfigAt(generation, 26), notes)
	}
	// Gemini 写的 auto：照旧原样发送
	body, notes = send("golden-banana", &ImageConfig{ImageSize: "auto"})
	if _, generation := nb3GenerateRoot(t, body); !reflect.DeepEqual(nb3ConfigAt(generation, 26), []any{nil, "auto"}) || len(notes) != 0 {
		t.Fatalf("Gemini 的 auto：[26] = %v，说明 %q", nb3ConfigAt(generation, 26), notes)
	}
	// NB3 账户：不带第 27 项
	body, notes = send(nb3TestID, chatAuto(""))
	if _, generation := nb3GenerateRoot(t, body); len(generation) > 26 && generation[26] != nil || len(notes) != 0 {
		t.Fatalf("NB3 的 auto：GenerationConfig = %v，说明 %q", generation, notes)
	}
}
