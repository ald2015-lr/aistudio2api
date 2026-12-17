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
