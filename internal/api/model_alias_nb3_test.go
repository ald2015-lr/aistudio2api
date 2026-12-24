package api

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestBuildOnlyLevelModelNB3 只在 Build 通道可用、会思考的 gemini-nano-banana-3 不按思考等级处理：名字不是 gemini-<主版本> 的形式
// （主版本号为 0），不给它发 thinkingLevel；同样条件下 gemini-3 一类文本模型照旧按等级处理
func TestBuildOnlyLevelModelNB3(t *testing.T) {
	buildOnly := func(id string) aistudio.Model {
		return aistudio.Model{ID: id, Capabilities: map[string]bool{"thinking": true}, Channels: []string{string(aistudio.ChannelBuild)}}
	}
	for id, want := range map[string]bool{
		"gemini-nano-banana-3": false, "models/gemini-nano-banana-3": false, "gemini-nano-banana-3-preview": false, "gemini-3-flash-preview": true,
	} {
		if got := buildOnlyLevelModel(buildOnly(id)); got != want {
			t.Errorf("buildOnlyLevelModel(%s) = %v，期望 %v", id, got, want)
		}
	}
}

// NB3 图片模型名后缀（第 7 步，见 model_alias.go 文件头与 applyImageV3Alias）：-4k、-16x9 等只对 NB3 范围解析，只在 Gemini 原生与 OpenAI Chat 入口、
// 名称真的带了后缀时改写请求

const (
	// nb3AliasID 为 NB3（能力码 102、默认 2K、有思考等级与联网，宽高比为官方说明的 14 种、没有 9:21），nb3AliasLatest 为它的目录别名
	nb3AliasID     = "gemini-nano-banana-3"
	nb3AliasLatest = "golden-painter-latest"
	// nb3AliasPlain 为只靠默认分辨率 2K 在 NB3 范围内、目录没有思考与联网能力、也没有列出宽高比的图片模型
	nb3AliasPlain = "golden-painter-plain"
)

// nb3AliasModels 为测试用的合并目录：omniAliasModels（文本模型、旧图片模型 image-model、Omni、ID 以 -4k 结尾的文本模型、Veo）加 NB3 与 nb3AliasPlain
func nb3AliasModels() []aistudio.Model {
	methods := []string{"generateContent", "countTokens"}
	return append(omniAliasModels(),
		aistudio.Model{
			ID: nb3AliasID, Name: "Nano Banana 3", Methods: methods, ImageDefaultSize: "2K",
			Capabilities: map[string]bool{"image_route": true, "capability_code_102": true, "thinking": true, "thinking_level": true, "google_search": true},
			CapabilityOptions: map[string][]string{
				"aliases": {nb3AliasLatest}, "image_output_resolutions": {"1K", "2K", "4K"},
				"image_aspect_ratios": {"16:9", "1:1", "1:4", "1:8", "21:9", "2:3", "3:2", "3:4", "4:1", "4:3", "4:5", "5:4", "8:1", "9:16"},
			},
		},
		aistudio.Model{ID: nb3AliasPlain, Name: "Plain Painter", Methods: methods, ImageDefaultSize: "2K", Capabilities: map[string]bool{"image_route": true}},
	)
}

// nb3AliasModelsWithout 返回去掉 NB3 两行的合并目录（Anthropic、Responses、Interactions 与原先对照用：这些名称原先在这里都解析不到或不改写请求）
func nb3AliasModelsWithout() []aistudio.Model {
	return slices.DeleteFunc(nb3AliasModels(), func(model aistudio.Model) bool {
		return model.ID == nb3AliasID || model.ID == nb3AliasPlain
	})
}

// TestResolveNB3ImageSuffixes 图片后缀只对 NB3 范围解析：分辨率与宽高比（目录宽高比表的全部取值；这个模型的目录没有列出的解析后才忽略，见
// TestNB3ImageAliasPrepare）可与思考等级、-nothinking、-online、-128 组合，
// 顺序不限、不分大小写，同一项出现多次以最靠后的为准；-4k、-16x9 对 Omni 是视频后缀、对 NB3 是图片后缀；旧图片模型、文本模型带图片后缀与
// 未知后缀解析不到；不带后缀的 NB3 名称不算带后缀
func TestResolveNB3ImageSuffixes(t *testing.T) {
	models := nb3AliasModels()
	type want struct {
		id       string
		image    aistudio.ImageConfig
		video    aistudio.VideoConfig
		level    string
		hide     bool
		online   bool
		suffixed bool
	}
	for name, expected := range map[string]*want{
		"gemini-nano-banana-3":                                 {id: nb3AliasID},
		"models/gemini-nano-banana-3":                          {id: nb3AliasID},
		"gemini-nano-banana-3-4k":                              {id: nb3AliasID, image: aistudio.ImageConfig{ImageSize: "4K"}, suffixed: true},
		"gemini-nano-banana-3-512":                             {id: nb3AliasID, image: aistudio.ImageConfig{ImageSize: "512"}, suffixed: true},
		"gemini-nano-banana-3-1K":                              {id: nb3AliasID, image: aistudio.ImageConfig{ImageSize: "1K"}, suffixed: true},
		"gemini-nano-banana-3-8k-1x8":                          {id: nb3AliasID, image: aistudio.ImageConfig{AspectRatio: "1:8", ImageSize: "8K"}, suffixed: true},
		"gemini-nano-banana-3-16x9":                            {id: nb3AliasID, image: aistudio.ImageConfig{AspectRatio: "16:9"}, suffixed: true},
		"gemini-nano-banana-3-21x9-2k":                         {id: nb3AliasID, image: aistudio.ImageConfig{AspectRatio: "21:9", ImageSize: "2K"}, suffixed: true},
		"gemini-nano-banana-3-9x21":                            {id: nb3AliasID, image: aistudio.ImageConfig{AspectRatio: "9:21"}, suffixed: true},
		"gemini-nano-banana-3-16x9-2k-high":                    {id: nb3AliasID, image: aistudio.ImageConfig{AspectRatio: "16:9", ImageSize: "2K"}, level: "high", suffixed: true},
		"gemini-nano-banana-3-HIGH-2K-16X9":                    {id: nb3AliasID, image: aistudio.ImageConfig{AspectRatio: "16:9", ImageSize: "2K"}, level: "high", suffixed: true},
		" models/gemini-nano-banana-3-9x16 ":                   {id: nb3AliasID, image: aistudio.ImageConfig{AspectRatio: "9:16"}, suffixed: true},
		"gemini-nano-banana-3-4k-2k":                           {id: nb3AliasID, image: aistudio.ImageConfig{ImageSize: "2K"}, suffixed: true},
		"gemini-nano-banana-3-16x9-1x1-4k":                     {id: nb3AliasID, image: aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "4K"}, suffixed: true},
		"gemini-nano-banana-3-4k-online-nothinking-128":        {id: nb3AliasID, image: aistudio.ImageConfig{ImageSize: "4K"}, level: "minimal", hide: true, online: true, suffixed: true},
		"gemini-nano-banana-3-high":                            {id: nb3AliasID, level: "high", suffixed: true},
		"gemini-nano-banana-3-online":                          {id: nb3AliasID, online: true, suffixed: true},
		"golden-painter-plain-low-3x4":                         {id: nb3AliasPlain, image: aistudio.ImageConfig{AspectRatio: "3:4"}, level: "low", suffixed: true},
		"gemini-omni-1.1-flash-4k":                             {id: "gemini-omni-1.1-flash", video: aistudio.VideoConfig{Resolution: "4k"}, suffixed: true},
		"gemini-omni-1.1-flash-16x9":                           {id: "gemini-omni-1.1-flash", video: aistudio.VideoConfig{AspectRatio: "16:9"}, suffixed: true},
		"gemini-omni-1.1-flash-9x16-4k-low":                    {id: "gemini-omni-1.1-flash", video: aistudio.VideoConfig{AspectRatio: "9:16", Resolution: "4k"}, level: "low", suffixed: true},
		"vendor-chat-4k":                                       {id: "vendor-chat-4k"},
		"gemini-nano-banana-3-foo":                             nil,
		"gemini-nano-banana-3-7x3":                             nil,
		"gemini-nano-banana-3-720p":                            nil,
		"gemini-nano-banana-3-8s":                              nil,
		"gemini-nano-banana-3-4k-foo":                          nil,
		"image-model-4k":                                       nil,
		"image-model-16x9":                                     nil,
		"image-model-2k-high":                                  nil,
		"gemini-4-argon-2k":                                    nil,
		"gemini-omni-1.1-flash-21x9":                           nil,
		"gemini-omni-1.1-flash-2k":                             nil,
		"veo-3.1-generate-preview-1x1":                         nil,
		"golden-painter-latest-4k":                             nil,
		"gemini-nano-banana-3-x16":                             nil,
		"gemini-nano-banana-3-16x":                             nil,
		"long-gemini-nano-banana-3-4k":                         nil,
		"gemini-nano-banana-3-4k[1m]":                          {id: nb3AliasID, image: aistudio.ImageConfig{ImageSize: "4K"}, suffixed: true},
		"gemini-nano-banana-3-xhigh-medium-4k-nothinking-9x16": {id: nb3AliasID, image: aistudio.ImageConfig{AspectRatio: "9:16", ImageSize: "4K"}, level: "medium", hide: true, suffixed: true},
	} {
		model, alias, ok := resolveRequestModel(models, name)
		if expected == nil {
			if ok {
				t.Fatalf("%q 不应解析，得到 model=%s alias=%+v", name, model.ID, alias)
			}
			continue
		}
		if !ok || model.ID != expected.id || alias.image != expected.image || alias.video != expected.video || alias.level != expected.level ||
			alias.hideThought != expected.hide || alias.online != expected.online || alias.hasOptions() != expected.suffixed {
			t.Fatalf("%q 解析为 model=%s alias=%+v ok=%v，期望 %+v", name, model.ID, alias, ok, *expected)
		}
		if alias.imageSuffixed() != (expected.image != aistudio.ImageConfig{}) {
			t.Fatalf("%q imageSuffixed = %v", name, alias.imageSuffixed())
		}
	}
	// long-、full- 前缀与图片后缀照常组合（解析层面；改不改写请求由入口决定）
	if model, alias, rest, long, full, ok := resolveRequestPrefixes(models, "LONG-full-gemini-nano-banana-3-4k"); !ok || model.ID != nb3AliasID ||
		rest != "gemini-nano-banana-3-4k" || !long || !full || alias.image.ImageSize != "4K" {
		t.Fatalf("long-full- 前缀加图片后缀：model=%s alias=%+v rest=%s long=%v full=%v ok=%v", model.ID, alias, rest, long, full, ok)
	}
}

// TestRequestModelBasesNB3 RequestModelBases 不剥图片后缀（与改动前相同）：只剥文本后缀与 long-、full- 前缀
func TestRequestModelBasesNB3(t *testing.T) {
	for name, want := range map[string][]string{
		"gemini-nano-banana-3-4k":           {"gemini-nano-banana-3-4k"},
		"gemini-nano-banana-3-16x9":         {"gemini-nano-banana-3-16x9"},
		"gemini-nano-banana-3-4k-high":      {"gemini-nano-banana-3-4k-high", "gemini-nano-banana-3-4k"},
		"gemini-nano-banana-3-high-4k":      {"gemini-nano-banana-3-high-4k"},
		"long-gemini-nano-banana-3-16x9-2k": {"long-gemini-nano-banana-3-16x9-2k", "gemini-nano-banana-3-16x9-2k"},
		"gemini-nano-banana-3-online":       {"gemini-nano-banana-3-online", "gemini-nano-banana-3"},
	} {
		if got := RequestModelBases(name); !reflect.DeepEqual(got, want) {
			t.Fatalf("RequestModelBases(%q) = %q，期望 %q", name, got, want)
		}
	}
}

// nb3AliasRequest 返回一份模型名为 name 的请求；edit 不为 nil 时再改
func nb3AliasRequest(name string, edit func(*aistudio.GenerateRequest)) aistudio.GenerateRequest {
	request := aistudio.GenerateRequest{
		ID: "test", Model: name,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "画一只猫"}}}},
	}
	if edit != nil {
		edit(&request)
	}
	return request
}

// nb3AliasPrepare 按入口整理一份请求，返回整理后的请求与是否隐藏思维链
func nb3AliasPrepare(t *testing.T, s *server, entry generateEntry, request aistudio.GenerateRequest) (aistudio.GenerateRequest, bool) {
	t.Helper()
	hide, err := s.prepareGenerate(context.Background(), &request, entry)
	if err != nil {
		t.Fatalf("%s：%v", request.Model, err)
	}
	return request, hide
}

// nb3AliasAntiTruncationFree 检查请求不会带上 long、full 请求形态标志，也不会让生成服务取抗截断设置快照（app 的 prepareAntiTruncation 只在
// LongOutput、FullOutput 或 Alias 的 Long、Full 为真时取）
func nb3AliasAntiTruncationFree(t *testing.T, name string, request aistudio.GenerateRequest) {
	t.Helper()
	flags := aistudio.RequestFlags(request, aistudio.RequestFlagOptions{Full: request.FullOutput || request.Alias != nil && request.Alias.Full})
	if slices.Contains(flags, "long") || slices.Contains(flags, "full") {
		t.Fatalf("%s 的请求形态标志不应带 long、full：%v", name, flags)
	}
	if request.LongOutput || request.FullOutput || request.Alias != nil && (request.Alias.Long || request.Alias.Full) || request.AntiTruncation != nil {
		t.Fatalf("%s 不应续写、不应取抗截断设置：long=%v full=%v alias=%+v", name, request.LongOutput, request.FullOutput, request.Alias)
	}
}

// TestNB3ImageAliasPrepare Gemini 原生与 OpenAI Chat 入口（imageAlias）整理带后缀的 NB3 请求：换成目录 ID；图片后缀覆盖请求里的宽高比与分辨率；
// 模型目录没有列出的宽高比后缀（-9x21）当作没带、请求里写的宽高比照常生效，写一行说明；
// 思考等级只在带等级后缀时设置（不强制 high，客户端的值保留）；-online 按目录能力追加 google_search 或写说明；-nothinking 按模型会不会思考；
// long-、full- 前缀写“不适用”说明、不设续写标记，Alias 的 Long、Full 为假，请求形态标志不带 long、full
func TestNB3ImageAliasPrepare(t *testing.T) {
	s := &server{service: modelListService{models: nb3AliasModels()}}
	clientImage := func(request *aistudio.GenerateRequest) {
		request.Config.ImageConfig = &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K", Background: "transparent"}
	}
	effort := func(value string) func(*aistudio.GenerateRequest) {
		return func(request *aistudio.GenerateRequest) { request.Config.ReasoningEffort = value }
	}
	budget := int64(2048)
	ignored := func(model string) string { return imageAspectSuffixIgnoredNote(model, "9:21") }
	for _, test := range []struct {
		name    string
		edit    func(*aistudio.GenerateRequest)
		image   *aistudio.ImageConfig
		effort  string
		budget  *int64
		google  []string
		notes   []string
		info    int
		hide    bool
		alias   aistudio.RequestAlias
		toolOff bool
	}{
		{name: "gemini-nano-banana-3-4k", image: &aistudio.ImageConfig{ImageSize: "4K"}, alias: aistudio.RequestAlias{ImageSize: "4K"}},
		{
			name: "gemini-nano-banana-3-4k", edit: func(request *aistudio.GenerateRequest) { clientImage(request); effort("low")(request) },
			image: &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "4K", Background: "transparent"}, effort: "low",
			alias: aistudio.RequestAlias{ReasoningEffort: "low", ImageSize: "4K"},
		},
		{
			name: "gemini-nano-banana-3-16x9", edit: func(request *aistudio.GenerateRequest) { request.Config.ThinkingBudget = &budget },
			image: &aistudio.ImageConfig{AspectRatio: "16:9"}, budget: &budget, alias: aistudio.RequestAlias{ThinkingBudget: &budget, ImageAspectRatio: "16:9"},
		},
		{
			name: "gemini-nano-banana-3-16x9-2k-high", edit: clientImage, image: &aistudio.ImageConfig{AspectRatio: "16:9", ImageSize: "2K", Background: "transparent"},
			effort: "high", alias: aistudio.RequestAlias{Level: "high", ImageAspectRatio: "16:9", ImageSize: "2K", RequestAspectRatio: "1:1"},
		},
		{
			name: " models/gemini-nano-banana-3-LOW-9X16 ", edit: effort("high"), image: &aistudio.ImageConfig{AspectRatio: "9:16"}, effort: "low",
			alias: aistudio.RequestAlias{ReasoningEffort: "high", Level: "low", ImageAspectRatio: "9:16"},
		},
		{name: "gemini-nano-banana-3-128", effort: "minimal", alias: aistudio.RequestAlias{Level: "minimal"}},
		{name: "gemini-nano-banana-3-xhigh", effort: "xhigh", alias: aistudio.RequestAlias{Level: "xhigh"}},
		{name: "gemini-nano-banana-3-online", google: []string{"google_search"}, alias: aistudio.RequestAlias{Online: true, OnlineAppended: true}},
		{
			name: "gemini-nano-banana-3-online", edit: func(request *aistudio.GenerateRequest) {
				request.Tools.Google = []string{"google_search", "url_context"}
			},
			google: []string{"google_search", "url_context"}, alias: aistudio.RequestAlias{Online: true},
		},
		{
			name: "gemini-nano-banana-3-online", edit: func(request *aistudio.GenerateRequest) { request.Tools.ToolConfig.Mode = "none" },
			alias: aistudio.RequestAlias{Online: true}, toolOff: true,
		},
		{
			name: "golden-painter-plain-online-4k", image: &aistudio.ImageConfig{ImageSize: "4K"}, notes: []string{imageOnlineIgnoredNote(nb3AliasPlain)},
			alias: aistudio.RequestAlias{Online: true, ImageSize: "4K"},
		},
		{
			name: "golden-painter-plain-high-4k", edit: effort("low"), image: &aistudio.ImageConfig{ImageSize: "4K"}, effort: "low",
			notes: []string{imageThinkingSuffixIgnoredNote(nb3AliasPlain, "high")}, alias: aistudio.RequestAlias{ReasoningEffort: "low", Level: "high", ImageSize: "4K"},
		},
		{name: "gemini-nano-banana-3-nothinking", hide: true, alias: aistudio.RequestAlias{}},
		{name: "golden-painter-plain-nothinking-2k", image: &aistudio.ImageConfig{ImageSize: "2K"}, alias: aistudio.RequestAlias{ImageSize: "2K"}},
		{
			name: "long-gemini-nano-banana-3-4k", image: &aistudio.ImageConfig{ImageSize: "4K"}, notes: []string{prefixNotApplicableNote(true, false, nb3AliasID)},
			alias: aistudio.RequestAlias{ImageSize: "4K"},
		},
		{
			name: "full-LONG-gemini-nano-banana-3-21x9-high", image: &aistudio.ImageConfig{AspectRatio: "21:9"}, effort: "high",
			notes: []string{prefixNotApplicableNote(true, true, nb3AliasID)}, alias: aistudio.RequestAlias{Level: "high", ImageAspectRatio: "21:9"},
		},
		{name: "gemini-nano-banana-3-9x21", notes: []string{ignored(nb3AliasID)}, alias: aistudio.RequestAlias{}},
		{
			name: "gemini-nano-banana-3-9x21-4k-low", edit: clientImage, image: &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "4K", Background: "transparent"}, effort: "low",
			notes: []string{ignored(nb3AliasID)}, alias: aistudio.RequestAlias{Level: "low", ImageSize: "4K"},
		},
		{name: "gemini-nano-banana-3-9x21-16X9", image: &aistudio.ImageConfig{AspectRatio: "16:9"}, alias: aistudio.RequestAlias{ImageAspectRatio: "16:9"}},
		{name: "gemini-nano-banana-3-1x8", image: &aistudio.ImageConfig{AspectRatio: "1:8"}, alias: aistudio.RequestAlias{ImageAspectRatio: "1:8"}},
		{name: "golden-painter-plain-8x1", image: &aistudio.ImageConfig{AspectRatio: "8:1"}, alias: aistudio.RequestAlias{ImageAspectRatio: "8:1"}},
		{name: "golden-painter-plain-9X21", notes: []string{ignored(nb3AliasPlain)}, alias: aistudio.RequestAlias{}},
		{name: "gemini-nano-banana-3-4k[1m]", image: &aistudio.ImageConfig{ImageSize: "4K"}, info: 1, alias: aistudio.RequestAlias{ImageSize: "4K"}},
	} {
		for _, entry := range []string{"Gemini", "Chat"} {
			label := entry + " " + test.name
			input := nb3AliasRequest(test.name, test.edit)
			var original *aistudio.ImageConfig
			if input.Config.ImageConfig != nil {
				copied := *input.Config.ImageConfig
				original = &copied
			}
			request, hide := nb3AliasPrepare(t, s, generateEntry{imageAlias: true}, input)
			wantModel := nb3AliasID
			if strings.Contains(test.name, nb3AliasPlain) {
				wantModel = nb3AliasPlain
			}
			if request.Model != wantModel || hide != test.hide {
				t.Fatalf("%s：model=%q hide=%v，期望 %q hide=%v", label, request.Model, hide, wantModel, test.hide)
			}
			if !reflect.DeepEqual(request.Config.ImageConfig, test.image) {
				t.Fatalf("%s：图片设置 %+v，期望 %+v", label, request.Config.ImageConfig, test.image)
			}
			if original != nil && !reflect.DeepEqual(input.Config.ImageConfig, original) {
				t.Fatalf("%s：不应改动调用方持有的图片设置：%+v", label, input.Config.ImageConfig)
			}
			if request.Config.ReasoningEffort != test.effort || !reflect.DeepEqual(request.Config.ThinkingBudget, test.budget) {
				t.Fatalf("%s：思考参数 effort=%q budget=%v，期望 %q %v", label, request.Config.ReasoningEffort, request.Config.ThinkingBudget, test.effort, test.budget)
			}
			if !reflect.DeepEqual(request.Tools.Google, test.google) || test.toolOff && request.Tools.ToolConfig.Mode != "none" {
				t.Fatalf("%s：Google 工具 %v，期望 %v", label, request.Tools.Google, test.google)
			}
			if !reflect.DeepEqual(request.Notes, test.notes) || len(request.InfoNotes) != test.info {
				t.Fatalf("%s：说明 %q、%q，期望 %q 与 %d 行 INFO", label, request.Notes, request.InfoNotes, test.notes, test.info)
			}
			if request.Alias == nil || !reflect.DeepEqual(*request.Alias, test.alias) {
				t.Fatalf("%s：Alias=%+v，期望 %+v", label, request.Alias, test.alias)
			}
			nb3AliasAntiTruncationFree(t, label, request)
			if model := responseModel(request); model != wantModel {
				t.Fatalf("%s：响应里的模型名 %q，期望去掉后缀的 %q", label, model, wantModel)
			}
		}
	}
}

// TestNB3NoSuffixUnchanged 不带后缀的 NB3 请求（含 models/ 前缀、首尾空白、目录别名、只带 long-/full- 前缀、末尾 [1m]）在 Gemini 与 Chat 入口整理后
// 与不打开图片后缀时 reflect.DeepEqual：Model 不改写（long-、full- 只照原先去掉前缀）、Alias 为 nil、思考参数与图片设置保持客户端的
func TestNB3NoSuffixUnchanged(t *testing.T) {
	s := &server{service: modelListService{models: nb3AliasModels()}}
	edits := map[string]func(*aistudio.GenerateRequest){
		"不带参数": nil,
		"带图片设置与思考参数": func(request *aistudio.GenerateRequest) {
			request.Config.ImageConfig = &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K"}
			request.Config.ReasoningEffort = "medium"
			request.Tools.Google = []string{"google_search"}
		},
	}
	for name, model := range map[string]string{
		"gemini-nano-banana-3":            "gemini-nano-banana-3",
		"models/gemini-nano-banana-3":     "models/gemini-nano-banana-3",
		" gemini-nano-banana-3 ":          " gemini-nano-banana-3 ",
		nb3AliasLatest:                    nb3AliasLatest,
		nb3AliasPlain:                     nb3AliasPlain,
		"long-gemini-nano-banana-3":       "gemini-nano-banana-3",
		"FULL-gemini-nano-banana-3":       "gemini-nano-banana-3",
		"long-full-gemini-nano-banana-3":  "gemini-nano-banana-3",
		"gemini-nano-banana-3[1m]":        "gemini-nano-banana-3",
		"models/gemini-nano-banana-3[1M]": "models/gemini-nano-banana-3",
	} {
		for label, edit := range edits {
			opened, openedHide := nb3AliasPrepare(t, s, generateEntry{imageAlias: true}, nb3AliasRequest(name, edit))
			plain, plainHide := nb3AliasPrepare(t, s, generateEntry{}, nb3AliasRequest(name, edit))
			if !reflect.DeepEqual(opened, plain) || openedHide != plainHide {
				t.Fatalf("%q（%s）打开图片后缀后整理结果不同：\n%+v\n%+v", name, label, opened, plain)
			}
			want := nb3AliasRequest(name, edit)
			if opened.Model != model || opened.Alias != nil || !reflect.DeepEqual(opened.Config, want.Config) || !reflect.DeepEqual(opened.Tools, want.Tools) {
				t.Fatalf("%q（%s）：model=%q alias=%+v config=%+v tools=%+v，期望 model=%q、Alias 为 nil、参数不变", name, label, opened.Model, opened.Alias,
					opened.Config, opened.Tools, model)
			}
			if responseModel(opened) != strings.TrimSpace(model) {
				t.Fatalf("%q（%s）：响应里的模型名 %q", name, label, responseModel(opened))
			}
		}
	}
	// 旧图片模型与未知后缀：两个入口开关下都原名转发
	for _, name := range []string{"image-model-4k", "image-model-16x9-high", "gemini-nano-banana-3-foo", "gemini-nano-banana-3-4k-foo", "golden-painter-latest-4k"} {
		request, _ := nb3AliasPrepare(t, s, generateEntry{imageAlias: true}, nb3AliasRequest(name, nil))
		if request.Model != name || request.Alias != nil || request.Config.ImageConfig != nil || len(request.Notes) != 0 {
			t.Fatalf("%q 应原名转发：model=%q alias=%+v image=%+v notes=%q", name, request.Model, request.Alias, request.Config.ImageConfig, request.Notes)
		}
	}
}

// nb3AliasCapture 发一次请求，返回生成服务收到的请求（ID 清空，便于整个比较）
func nb3AliasCapture(t *testing.T, handler http.Handler, service *mediaFilterService, path string, body string, header map[string]string) aistudio.GenerateRequest {
	t.Helper()
	service.last = nil
	recorder := postJSON(t, handler, path, body, header)
	if recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("%s %s：%d %s", path, body, recorder.Code, recorder.Body.String())
	}
	request := *service.last
	request.ID = ""
	return request
}

// TestNB3ImageAliasOtherEntriesUnchanged Anthropic Messages、Responses、Interactions 的生成请求带 NB3 图片后缀（含 long- 前缀）与思考等级后缀时
// 与原先逐字节相同：原名转发，交给生成服务的请求与合并目录里没有 NB3 时（原先这些名称在这三个入口都解析不到或不改写）reflect.DeepEqual；
// Messages 的 max_tokens=0 预热照旧按模型不存在 404，OpenAI Images 的图片选项照旧取不到。连带（规格写明）：Anthropic count_tokens 经共用的
// resolveModelName 把带图片后缀的名称解析为 NB3
func TestNB3ImageAliasOtherEntriesUnchanged(t *testing.T) {
	anthropic := map[string]string{"Anthropic-Version": "2023-06-01"}
	handlers := func(models []aistudio.Model) (http.Handler, *mediaFilterService) {
		service := &mediaFilterService{}
		service.models = models
		handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
		return handler, service
	}
	opened, openedService := handlers(nb3AliasModels())
	baseline, baselineService := handlers(nb3AliasModelsWithout())
	for _, name := range []string{
		"gemini-nano-banana-3-4k", "gemini-nano-banana-3-high", "gemini-nano-banana-3-16x9-online", "long-gemini-nano-banana-3-4k",
		"models/gemini-nano-banana-3-21x9-2k-low",
	} {
		quoted := strconv.Quote(name)
		for _, entry := range []struct {
			label, path, body string
			header            map[string]string
		}{
			{"Messages", "/v1/messages", `{"model":` + quoted + `,"max_tokens":64,"messages":[{"role":"user","content":"画一只猫"}]}`, anthropic},
			{"Messages 流式", "/v1/messages", `{"model":` + quoted + `,"max_tokens":64,"stream":true,"messages":[{"role":"user","content":"画一只猫"}]}`, anthropic},
			{"Responses", "/v1/responses", `{"model":` + quoted + `,"input":"画一只猫","reasoning":{"effort":"low"}}`, nil},
			{"Interactions", "/v1beta/interactions", `{"model":` + quoted + `,"input":"画一只猫"}`, nil},
		} {
			got := nb3AliasCapture(t, opened, openedService, entry.path, entry.body, entry.header)
			want := nb3AliasCapture(t, baseline, baselineService, entry.path, entry.body, entry.header)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("%s %q 与原先不同：\n%+v\n%+v", entry.label, name, got, want)
			}
			if got.Model != strings.TrimPrefix(name, "models/") && got.Model != name || got.Alias != nil || got.Config.ImageConfig != nil {
				t.Fatalf("%s %q 应原名转发：model=%q alias=%+v image=%+v", entry.label, name, got.Model, got.Alias, got.Config.ImageConfig)
			}
		}
	}
	// Messages 的预热（max_tokens=0）：带图片后缀的名称与生成请求一样按模型不存在；只带思考等级后缀的照旧能解析
	for name, code := range map[string]int{"gemini-nano-banana-3-4k": http.StatusNotFound, "long-gemini-nano-banana-3-16x9": http.StatusNotFound, "gemini-nano-banana-3-high": http.StatusOK} {
		body := `{"model":"` + name + `","max_tokens":0,"messages":[{"role":"user","content":"画一只猫"}]}`
		if recorder := postJSON(t, opened, "/v1/messages", body, anthropic); recorder.Code != code {
			t.Fatalf("预热 %s：%d，期望 %d：%s", name, recorder.Code, code, recorder.Body.String())
		}
	}
	// OpenAI Images 的图片选项：带图片后缀的名称照旧取不到（原名转发）
	s := &server{service: modelListService{models: nb3AliasModels()}}
	if model, ok := s.openAIImageModel(context.Background(), "gemini-nano-banana-3-4k"); ok {
		t.Fatalf("Images 不认图片后缀：%v", model.ID)
	}
	if model, ok := s.openAIImageModel(context.Background(), nb3AliasID); !ok || len(model.CapabilityOptions["image_aspect_ratios"]) == 0 {
		t.Fatalf("不带后缀的 NB3 照常取图片选项：%v %v", ok, model.CapabilityOptions)
	}
	// Anthropic count_tokens（连带）：解析为 NB3
	openedService.counted = nil
	body := `{"model":"gemini-nano-banana-3-4k","messages":[{"role":"user","content":"画一只猫"}]}`
	if recorder := postJSON(t, opened, "/v1/messages/count_tokens", body, anthropic); recorder.Code != http.StatusOK || openedService.counted == nil ||
		openedService.counted.Model != nb3AliasID {
		t.Fatalf("count_tokens：%d %+v", recorder.Code, openedService.counted)
	}
}

// TestNB3ImageAliasGeminiChatHTTP 经 Gemini 原生与 OpenAI Chat 入口：带后缀的 NB3 名称改写为目录 ID、响应里的模型名去掉后缀；图片后缀优先于
// Gemini imageConfig 与 Chat image_config 里的宽高比、分辨率（Chat 的其他项照常生效、写错照常 400）；countTokens 与生成解析为同一个模型；
// 不带后缀与旧图片模型带后缀时照旧
func TestNB3ImageAliasGeminiChatHTTP(t *testing.T) {
	service := &mediaFilterService{}
	service.models = nb3AliasModels()
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	geminiBody := func(config string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}]` + config + `}`
	}
	chatBody := func(model string, stream bool, config string) string {
		return `{"model":"` + model + `","stream":` + strconv.FormatBool(stream) + `,"messages":[{"role":"user","content":"画一只猫"}]` + config + `}`
	}
	for _, test := range []struct {
		name, path, body, model string
		image                   *aistudio.ImageConfig
		effort                  string
		response                string
		// asked 为后缀盖掉的、请求参数里写的宽高比（RequestAlias.RequestAspectRatio）
		asked string
	}{
		{
			name: "Gemini 非流式", path: "/v1beta/models/gemini-nano-banana-3-16x9-high:generateContent",
			body:  geminiBody(`,"generationConfig":{"imageConfig":{"aspectRatio":"1:1","imageSize":"1K","background":"TRANSPARENT"}}`),
			model: nb3AliasID, image: &aistudio.ImageConfig{AspectRatio: "16:9", ImageSize: "1K", Background: "transparent"}, effort: "high",
			response: `"modelVersion":"gemini-nano-banana-3"`, asked: "1:1",
		},
		{
			name: "Gemini 流式 snake_case", path: "/v1beta/models/gemini-nano-banana-3-4k:streamGenerateContent?alt=sse",
			body:  geminiBody(`,"generation_config":{"image_config":{"aspect_ratio":"1:1","image_size":"1K"}}`),
			model: nb3AliasID, image: &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "4K"}, response: `"modelVersion":"gemini-nano-banana-3"`,
		},
		{
			name: "Gemini 不带后缀", path: "/v1beta/models/gemini-nano-banana-3:generateContent", body: geminiBody(""),
			model: nb3AliasID, response: `"modelVersion":"gemini-nano-banana-3"`,
		},
		{
			name: "Gemini 旧图片模型带后缀", path: "/v1beta/models/image-model-4k:generateContent", body: geminiBody(""),
			model: "image-model-4k", response: `"modelVersion":"image-model-4k"`,
		},
		{
			name: "Chat 后缀优先于 image_config", path: "/v1/chat/completions",
			body:  chatBody("gemini-nano-banana-3-4k", false, `,"image_config":{"image_size":"1K","aspect_ratio":"1:1","background":"transparent"}`),
			model: nb3AliasID, image: &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "4K", Background: "transparent", FromChat: true},
			response: `"model":"gemini-nano-banana-3"`,
		},
		{
			name: "Chat 宽高比后缀与 image_size auto", path: "/v1/chat/completions",
			body:  chatBody("gemini-nano-banana-3-16x9", true, `,"image_config":{"aspect_ratio":"1:1","image_size":"auto"}`),
			model: nb3AliasID, image: &aistudio.ImageConfig{AspectRatio: "16:9", ImageSize: "auto", FromChat: true, ChatSizeAuto: true},
			response: `"model":"gemini-nano-banana-3"`, asked: "1:1",
		},
		{
			name: "Chat 宽高比后缀与几处写法：留下排在最前的", path: "/v1/chat/completions",
			body:  chatBody("gemini-nano-banana-3-16x9", false, `,"image_config":{"image_size":"4K"},"imageConfig":{"aspectRatio":" 4:5 "},"extra_body":{"google":{"image_config":{"aspect_ratio":"1:1"}}}`),
			model: nb3AliasID, image: &aistudio.ImageConfig{AspectRatio: "16:9", ImageSize: "4K", FromChat: true}, response: `"model":"gemini-nano-banana-3"`, asked: "4:5",
		},
		{
			name: "Chat 没有列出的宽高比后缀与 image_config", path: "/v1/chat/completions",
			body:  chatBody("gemini-nano-banana-3-9x21", false, `,"image_config":{"aspect_ratio":"1:1","image_size":"1K"}`),
			model: nb3AliasID, image: &aistudio.ImageConfig{AspectRatio: "1:1", ImageSize: "1K", FromChat: true}, response: `"model":"gemini-nano-banana-3"`,
		},
		{
			name: "Gemini 没有列出的宽高比后缀", path: "/v1beta/models/gemini-nano-banana-3-9x21:generateContent",
			body:  geminiBody(`,"generationConfig":{"imageConfig":{"aspectRatio":"3:4"}}`),
			model: nb3AliasID, image: &aistudio.ImageConfig{AspectRatio: "3:4"}, response: `"modelVersion":"gemini-nano-banana-3"`,
		},
		{
			name: "Chat 分辨率后缀与 image_size auto", path: "/v1/chat/completions",
			body:  chatBody("gemini-nano-banana-3-4k-low", false, `,"reasoning_effort":"high","image_config":{"image_size":"auto"}`),
			model: nb3AliasID, image: &aistudio.ImageConfig{ImageSize: "4K"}, effort: "low", response: `"model":"gemini-nano-banana-3"`,
		},
		{
			name: "Chat 不带后缀", path: "/v1/chat/completions", body: chatBody("models/gemini-nano-banana-3", false, `,"image_config":{"image_size":"1k"}`),
			model: "models/gemini-nano-banana-3", image: &aistudio.ImageConfig{ImageSize: "1K", FromChat: true}, response: `"model":"models/gemini-nano-banana-3"`,
		},
		{
			name: "Chat 旧图片模型带后缀", path: "/v1/chat/completions", body: chatBody("image-model-16x9", false, ""),
			model: "image-model-16x9", response: `"model":"image-model-16x9"`,
		},
	} {
		request := nb3AliasCapture(t, handler, service, test.path, test.body, nil)
		if request.Model != test.model || !reflect.DeepEqual(request.Config.ImageConfig, test.image) || request.Config.ReasoningEffort != test.effort {
			t.Fatalf("%s：model=%q image=%+v effort=%q，期望 %q %+v %q", test.name, request.Model, request.Config.ImageConfig,
				request.Config.ReasoningEffort, test.model, test.image, test.effort)
		}
		asked := ""
		if request.Alias != nil {
			asked = request.Alias.RequestAspectRatio
		}
		if asked != test.asked {
			t.Fatalf("%s：留下的宽高比 %q，期望 %q", test.name, asked, test.asked)
		}
		recorder := postJSON(t, handler, test.path, test.body, nil)
		if !strings.Contains(recorder.Body.String(), test.response) {
			t.Fatalf("%s：响应应含 %s：%s", test.name, test.response, recorder.Body.String())
		}
	}
	// image_config 写错照常 400（后缀优先不跳过校验）
	recorder := postJSON(t, handler, "/v1/chat/completions", chatBody("gemini-nano-banana-3-4k", false, `,"image_config":{"image_size":4}`), nil)
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), "image_config.image_size must be a string") {
		t.Fatalf("image_config 写错：%d %s", recorder.Code, recorder.Body.String())
	}
	// countTokens 与生成解析为同一个模型
	for name, want := range map[string]string{
		"gemini-nano-banana-3-16x9-high": nb3AliasID, "long-gemini-nano-banana-3-4k": nb3AliasID, "gemini-nano-banana-3": nb3AliasID,
		"image-model-4k": "image-model-4k", "gemini-omni-1.1-flash-4k": "gemini-omni-1.1-flash", "gemini-nano-banana-3-foo": "gemini-nano-banana-3-foo",
		"gemini-nano-banana-3-9x21": nb3AliasID,
	} {
		service.counted = nil
		if recorder := postJSON(t, handler, "/v1beta/models/"+name+":countTokens", geminiBody(""), nil); recorder.Code != http.StatusOK || service.counted == nil {
			t.Fatalf("countTokens %s：%d %s", name, recorder.Code, recorder.Body.String())
		}
		generated := nb3AliasCapture(t, handler, service, "/v1beta/models/"+name+":generateContent", geminiBody(""), nil)
		if service.counted.Model != want || generated.Model != want {
			t.Fatalf("%s：countTokens 按 %q、生成按 %q，期望都为 %q", name, service.counted.Model, generated.Model, want)
		}
	}
}

// TestNB3ImageAliasReferenceType 第 6 步的参考图角色按带后缀的名称认 NB3：applyImageReferences 在 prepareGenerate 之前经 requestCatalogModel
// 查目录，带图片后缀（含 long- 前缀、与等级后缀组合）的 NB3 名称与生成解析为同一个模型，写错 400、MASK 的图片后紧跟说明（countTokens 同样），
// 没有“不在范围内”说明；旧图片模型带后缀照旧不插说明、写错也不报错，只写“不在范围内”一行
func TestNB3ImageAliasReferenceType(t *testing.T) {
	service := &mediaFilterService{}
	service.models = nb3AliasModels()
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	body := func(value string) string {
		return mustJSONText(t, map[string]any{"contents": []any{
			map[string]any{"role": "user", "parts": []any{
				map[string]any{"text": "把白色区域改成蓝天"},
				referenceInline(referenceTestMask, "imageMetadata", referenceType(value)),
			}},
		}})
	}
	plain := []string{"text:把白色区域改成蓝天", referenceInlineHash(referenceTestMask)}
	masked := append(slices.Clone(plain), "text:"+referenceTestMaskText)
	for _, name := range []string{"gemini-nano-banana-3-4k", "long-gemini-nano-banana-3-16x9", "gemini-nano-banana-3-16x9-2k-high"} {
		var generated []aistudio.Content
		for _, path := range referencePaths(name) {
			if status, response, _, _ := referencePost(t, handler, service, path, body("BOGUS")); status != http.StatusBadRequest ||
				!strings.Contains(response, referenceError("contents[0].parts[1]")) {
				t.Fatalf("%s 写错：%d %s", path, status, response)
			}
			status, response, contents, notes := referencePost(t, handler, service, path, body("MASK"))
			if status != http.StatusOK || len(contents) != 1 || !slices.Equal(describeParts(contents[0].Parts), masked) {
				t.Fatalf("%s：%d %s 发出的历史 %s，期望 %q", path, status, response, describeContents(contents), masked)
			}
			for _, note := range notes {
				if strings.Contains(note, "imageMetadata.referenceType") {
					t.Fatalf("%s：NB3 带后缀不应写参考图角色说明：%q", path, notes)
				}
			}
			if strings.Contains(path, ":countTokens") {
				if service.counted.Model != nb3AliasID || !reflect.DeepEqual(contents, generated) {
					t.Fatalf("%s：countTokens 按 %q 计数，历史 %s\n生成 %s", path, service.counted.Model, describeContents(contents), describeContents(generated))
				}
				continue
			}
			if service.last.Model != nb3AliasID {
				t.Fatalf("%s：生成按 %q，期望 %q", path, service.last.Model, nb3AliasID)
			}
			generated = contents
		}
	}
	// 对照：旧图片模型带后缀照旧原名转发，不插说明、写错不报错，只写一行“不在范围内”
	wantNote := "imageMetadata.referenceType 只对 Nano Banana 3 这类图片模型生效（image-model-4k 不在范围内），已忽略"
	for _, path := range referencePaths("image-model-4k") {
		for _, value := range []string{"BOGUS", "MASK"} {
			status, response, contents, notes := referencePost(t, handler, service, path, body(value))
			if status != http.StatusOK || len(contents) != 1 || !slices.Equal(describeParts(contents[0].Parts), plain) {
				t.Fatalf("%s %s：%d %s 发出的历史 %s", path, value, status, response, describeContents(contents))
			}
			if !strings.Contains(path, ":countTokens") && !slices.Equal(notes, []string{wantNote}) {
				t.Fatalf("%s %s：说明 %q", path, value, notes)
			}
		}
	}
}

// TestNB3ImageAliasModelLookup 单个模型查询认 NB3 的图片后缀（与生成请求一致，返回以请求名为 ID 的条目），旧图片模型与未知后缀查不到；模型列表不展开
// 图片后缀组合；带 Anthropic-Version 的查询不认 NB3 的后缀（与 Messages 生成、预热一致，404 not_found_error 与改动前相同）
func TestNB3ImageAliasModelLookup(t *testing.T) {
	models := nb3AliasModels()
	for name, ok := range map[string]bool{
		"gemini-nano-banana-3-4k": true, "gemini-nano-banana-3-16x9-2k-high": true, "gemini-nano-banana-3-high": true, "gemini-nano-banana-3-online": true,
		"golden-painter-plain-1x1": true, "image-model-4k": false, "image-model-high": false, "gemini-nano-banana-3-foo": false, "gemini-omni-1.1-flash-4k": true,
	} {
		model, found := lookupPublicModel(models, name)
		if found != ok || found && model.ID != name {
			t.Fatalf("lookupPublicModel(%q) = %s %v，期望 %v", name, model.ID, found, ok)
		}
	}
	if model, ok := lookupLongPublicModel(models, "long-gemini-nano-banana-3-4k", true); !ok || model.ID != "long-gemini-nano-banana-3-4k" {
		t.Fatalf("long- 前缀加图片后缀：%s %v", model.ID, ok)
	}
	if model, ok := lookupLongPublicModel(models, "long-gemini-nano-banana-3-4k", false); ok {
		t.Fatalf("imageV3 为假时 long- 前缀加图片后缀不应查到：%s", model.ID)
	}
	for _, model := range expandModelAliases(models) {
		if strings.HasPrefix(model.ID, nb3AliasID+"-") || strings.HasPrefix(model.ID, nb3AliasPlain+"-") {
			t.Fatalf("模型列表不展开图片后缀组合：%s", model.ID)
		}
	}
	handler := NewHandler(modelListService{models: models}, Config{APIKey: "sk-test"})
	for path, want := range map[string]string{
		"/v1beta/models/gemini-nano-banana-3-4k":            "models/gemini-nano-banana-3-4k",
		"/v1beta/models/gemini-nano-banana-3-16x9":          "models/gemini-nano-banana-3-16x9",
		"/v1/models/gemini-nano-banana-3-16x9-high":         "gemini-nano-banana-3-16x9-high",
		"/v1/models/long-gemini-nano-banana-3-4k":           "long-gemini-nano-banana-3-4k",
		"/v1beta/models/image-model-4k":                     "",
		"/v1/models/gemini-nano-banana-3-foo":               "",
		"/v1beta/models/gemini-nano-banana-3-4k-nothinking": "models/gemini-nano-banana-3-4k-nothinking",
	} {
		code, body := getModel(t, handler, path, false)
		key := "id"
		if strings.HasPrefix(path, "/v1beta/") {
			key = "name"
		}
		if want == "" && code != http.StatusNotFound || want != "" && (code != http.StatusOK || body[key] != want) {
			t.Fatalf("%s：%d %v，期望 %q", path, code, body, want)
		}
	}
	// 带 Anthropic-Version：NB3 的图片后缀与等级、联网后缀都不认（Messages 生成照旧原名转发、max_tokens:0 预热照旧 404），不带后缀与目录别名照常查到；
	// OpenAI 格式的同名查询照常查到
	for name, want := range map[string]string{
		"gemini-nano-banana-3-4k": "", "gemini-nano-banana-3-high": "", "long-gemini-nano-banana-3-4k": "", "gemini-nano-banana-3-16x9-online": "",
		"gemini-nano-banana-3-4k[1m]": "", "gemini-nano-banana-3": nb3AliasID, nb3AliasLatest: nb3AliasID, nb3AliasPlain: nb3AliasPlain,
		"gemini-omni-1.1-flash-4k": "gemini-omni-1.1-flash-4k",
	} {
		code, body := getModel(t, handler, "/v1/models/"+name, true)
		if want != "" {
			if code != http.StatusOK || body["id"] != want || body["type"] != "model" {
				t.Fatalf("Anthropic 查询 %s：%d %v，期望 %q", name, code, body, want)
			}
			continue
		}
		errorBody, _ := body["error"].(map[string]any)
		if code != http.StatusNotFound || body["type"] != "error" || errorBody["type"] != "not_found_error" || errorBody["message"] != "model: "+name {
			t.Fatalf("Anthropic 查询 %s：%d %v，期望 404 not_found_error", name, code, body)
		}
		if code, body := getModel(t, handler, "/v1/models/"+name, false); code != http.StatusOK || body["id"] != name {
			t.Fatalf("OpenAI 查询 %s：%d %v", name, code, body)
		}
	}
}

// TestNB3AspectSuffixNoteDocumented docs/logging.md 登记了忽略宽高比后缀的说明
func TestNB3AspectSuffixNoteDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	if row := "| `" + imageAspectSuffixIgnoredNote("<模型>", "<宽>:<高>") + "` |"; !strings.Contains(string(data), row) {
		t.Fatalf("docs/logging.md 没有 %q", row)
	}
}
