package aistudio

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// NB3 的放大与分层 SVG 任务真的发送时去掉官方说明不收的内容（image_task.go）

func taskTestImage(name string) Part {
	return Part{InlineData: &Blob{MIME: "image/png", Data: []byte(name)}}
}

func taskTestText(text string) Part { return Part{Text: text} }

func taskTestUser(parts ...Part) Content { return Content{Role: RoleUser, Parts: parts} }

func taskTestModel(parts ...Part) Content { return Content{Role: RoleAssistant, Parts: parts} }

// taskTestContents 把对话写成便于比较的文本：每条消息一项，如 user[图:a 角色说明 你好]；签名写在 + 后面
func taskTestContents(contents []Content) []string {
	described := []string{}
	for _, content := range contents {
		var parts []string
		for _, part := range content.Parts {
			text := part.Text
			switch {
			case part.InlineData != nil:
				text = "图:" + string(part.InlineData.Data)
			case part.File != nil:
				text = "文件:" + part.File.ID
			case part.ExternalMedia != nil:
				text = "地址:" + part.ExternalMedia.URL
			case part.FunctionResult != nil:
				text = "结果:" + part.FunctionResult.Name
			}
			if part.ThoughtSignature != "" {
				text += "+" + part.ThoughtSignature
			}
			parts = append(parts, text)
		}
		described = append(described, fmt.Sprintf("%s%q", content.Role, parts))
	}
	return described
}

// taskTestSigned 给图片加上思考签名（模型消息里的图片）
func taskTestSigned(name string) Part {
	part := taskTestImage(name)
	part.ThoughtSignature = "sig-" + name
	return part
}

// TestUpscaleContents 放大任务要发送的对话、要放大的图片与说明：最近一条带图片的消息为止，那一轮只留图片
func TestUpscaleContents(t *testing.T) {
	const (
		textNote  = "图片任务 upscale 的这一轮只收图片（官方说明），%d 段文字未发送"
		otherNote = "图片任务 upscale 的这一轮只收图片（官方说明），%d 个不是图片的附件或工具内容未发送"
		roleNote  = "图片任务 upscale 不收参考图角色（官方说明），%d 个角色的说明未发送"
		dropNote  = "图片任务 upscale 放大最近一条带图片的消息里的 %d 张图片：最后一轮没有可放大的图片，它之后的 %d 条消息未发送（官方说明放大的这一轮不能有文字）"
	)
	draw, painted := taskTestUser(taskTestText("画一只猫")), taskTestModel(taskTestText("画好了"), taskTestSigned("m"))
	pdf := Part{InlineData: &Blob{MIME: "application/pdf", Data: []byte("pdf")}}
	thought := taskTestImage("t")
	thought.Thought = true
	called := taskTestModel(Part{FunctionCall: &FunctionCall{ID: "1", Name: "f"}})
	result := Content{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{ID: "1", Name: "f"}}}}
	for _, test := range []struct {
		name     string
		contents []Content
		want     []Content
		images   []string
		notes    []string
	}{
		{"只有图片：不动", []Content{taskTestUser(taskTestImage("a"), taskTestImage("b"))}, []Content{taskTestUser(taskTestImage("a"), taskTestImage("b"))},
			[]string{"a", "b"}, nil},
		{"图片与文字", []Content{taskTestUser(taskTestImage("a"), taskTestText("放大"), taskTestText("两倍"))}, []Content{taskTestUser(taskTestImage("a"))},
			[]string{"a"}, []string{fmt.Sprintf(textNote, 2)}},
		{"空白文字留下", []Content{taskTestUser(taskTestText(" "), taskTestImage("a"))}, []Content{taskTestUser(taskTestText(" "), taskTestImage("a"))}, []string{"a"}, nil},
		{"前面有历史", []Content{draw, painted, taskTestUser(taskTestImage("a"), taskTestText("放大这张"))}, []Content{draw, painted, taskTestUser(taskTestImage("a"))},
			[]string{"a"}, []string{fmt.Sprintf(textNote, 1)}},
		{"PDF、工具结果、文件与地址", []Content{taskTestUser(taskTestImage("a"), pdf, Part{FunctionResult: &FunctionResult{Name: "f"}},
			Part{File: &FileRef{ID: "f1", Name: "Scan.PDF"}}, Part{File: &FileRef{ID: "f2", Name: "a.png"}}, Part{File: &FileRef{ID: "f3"}},
			Part{File: &FileRef{ID: "f4", MIME: "video/mp4"}}, Part{ExternalMedia: &ExternalMedia{MIME: "image/jpeg", URL: "https://example.com/a.jpg"}},
			Part{ExternalMedia: &ExternalMedia{MIME: "video/*", URL: "https://example.com/v"}})},
			[]Content{taskTestUser(taskTestImage("a"), Part{File: &FileRef{ID: "f2"}}, Part{File: &FileRef{ID: "f3"}},
				Part{ExternalMedia: &ExternalMedia{URL: "https://example.com/a.jpg"}})},
			[]string{"a", "f2", "f3", "https://example.com/a.jpg"}, []string{fmt.Sprintf(otherNote, 5)}},
		{"底图与遮罩", []Content{taskTestUser(taskTestImage("a"), taskTestText(ImageBaseReferenceText), taskTestImage("mask"), taskTestText(ImageMaskReferenceText),
			taskTestText("换成蓝天"))}, []Content{taskTestUser(taskTestImage("a"))}, []string{"a"},
			[]string{fmt.Sprintf(textNote, 1), fmt.Sprintf(roleNote, 2) + "，其中 1 张遮罩图片一并未发送"}},
		{"只有底图", []Content{taskTestUser(taskTestImage("a"), taskTestText(ImageBaseReferenceText))}, []Content{taskTestUser(taskTestImage("a"))}, []string{"a"},
			[]string{fmt.Sprintf(roleNote, 1)}},
		{"同一轮有几条用户消息", []Content{draw, painted, taskTestUser(taskTestText("提醒")), taskTestUser(taskTestImage("a"), taskTestText("x")), taskTestUser(taskTestImage("b"))},
			[]Content{draw, painted, taskTestUser(taskTestImage("a")), taskTestUser(taskTestImage("b"))}, []string{"a", "b"}, []string{fmt.Sprintf(textNote, 2)}},
		{"工具结果单独一条，紧挨在最后的用户消息之前：属于同一轮，不发", []Content{draw, called, result, taskTestUser(taskTestImage("a"), taskTestText("放大"))},
			[]Content{draw, called, taskTestUser(taskTestImage("a"))}, []string{"a"}, []string{fmt.Sprintf(textNote, 1), fmt.Sprintf(otherNote, 1)}},
		{"历史停在带图片的模型消息", []Content{draw, painted}, []Content{draw, painted}, []string{"m"}, nil},
		{"最后一轮只有文字：放大上一张图", []Content{draw, painted, taskTestUser(taskTestText("放大"))}, []Content{draw, painted}, []string{"m"},
			[]string{fmt.Sprintf(dropNote, 1, 1)}},
		{"最后一轮只有空白文字：不动", []Content{draw, painted, taskTestUser(taskTestText(" "))}, []Content{draw, painted, taskTestUser(taskTestText(" "))}, []string{"m"}, nil},
		{"最后一轮只有遮罩：放大上一张图", []Content{draw, painted, taskTestUser(taskTestImage("mask"), taskTestText(ImageMaskReferenceText))}, []Content{draw, painted},
			[]string{"m"}, []string{fmt.Sprintf(dropNote, 1, 1)}},
		{"图片在更早的模型消息里", []Content{draw, painted, taskTestUser(taskTestText("谢谢")), taskTestModel(taskTestText("不客气")), taskTestUser(taskTestText("放大"))},
			[]Content{draw, painted}, []string{"m"}, []string{fmt.Sprintf(dropNote, 1, 3)}},
		{"图片在更早的用户消息里", []Content{taskTestUser(taskTestImage("a"), taskTestText("这是什么")), taskTestModel(taskTestText("一只猫")), taskTestUser(taskTestText("放大"))},
			[]Content{taskTestUser(taskTestImage("a"))}, []string{"a"}, []string{fmt.Sprintf(dropNote, 1, 2), fmt.Sprintf(textNote, 1)}},
		{"思考里的图片不算", []Content{taskTestUser(taskTestImage("a")), taskTestModel(thought, taskTestText("想好了")), taskTestUser(taskTestText("放大"))},
			[]Content{taskTestUser(taskTestImage("a"))}, []string{"a"}, []string{fmt.Sprintf(dropNote, 1, 2)}},
		{"没有图片", []Content{draw, taskTestModel(taskTestText("画不了")), taskTestUser(taskTestText("放大"))}, nil, nil, nil},
		{"只有遮罩", []Content{taskTestUser(taskTestImage("mask"), taskTestText(ImageMaskReferenceText))}, nil, nil, nil},
	} {
		before := taskTestContents(test.contents)
		turn := upscaleContents(test.contents)
		if got, want := taskTestContents(turn.contents), taskTestContents(test.want); !slices.Equal(got, want) {
			t.Errorf("%s：对话 %q\n期望 %q", test.name, got, want)
		}
		var images []string
		for _, image := range turn.images {
			name := ""
			switch {
			case image.InlineData != nil:
				name = string(image.InlineData.Data)
			case image.File != nil:
				name = image.File.ID
			case image.ExternalMedia != nil:
				name = image.ExternalMedia.URL
			}
			images = append(images, name)
		}
		if !slices.Equal(images, test.images) || len(UpscaleImages(test.contents)) != len(test.images) {
			t.Errorf("%s：要放大的图片 %q，期望 %q", test.name, images, test.images)
		}
		if notes := turn.notes(); !slices.Equal(notes, test.notes) {
			t.Errorf("%s：说明 %q\n期望 %q", test.name, notes, test.notes)
		}
		if got := taskTestContents(test.contents); !slices.Equal(got, before) {
			t.Errorf("%s：改动了传入的对话 %q", test.name, got)
		}
	}
	// 协议层补的“请接着写”不挡住前面的图片
	if images := UpscaleImages(AppendPrefillContinuation([]Content{draw, painted})); len(images) != 1 || string(images[0].InlineData.Data) != "m" {
		t.Errorf("补了续写提示时要放大的图片 %+v", images)
	}
}

// TestLayeringContents 分层 SVG 任务只发一条用户消息；里面没有图片时带上前面最近的图片；参考图角色的说明与遮罩图片不发，只有遮罩时什么都不剩
func TestLayeringContents(t *testing.T) {
	const (
		note     = "图片任务 svg_layering 只支持单轮对话（官方说明），其余 %d 条消息未发送"
		roleNote = "图片任务 svg_layering 不收参考图角色（官方说明），%d 个角色的说明未发送"
		maskNote = "，其中 %d 张遮罩图片一并未发送"
	)
	carried := func(dropped, images int) []string {
		return []string{fmt.Sprintf(note+"，带上了其中最近一条带图片的消息里的 %d 张图片", dropped, images)}
	}
	draw, painted := taskTestUser(taskTestText("画一张海报")), taskTestModel(taskTestText("画好了"), taskTestSigned("m1"), taskTestSigned("m2"))
	mask := []Part{taskTestImage("mask"), taskTestText(ImageMaskReferenceText)}
	base := []Part{taskTestImage("a"), taskTestText(ImageBaseReferenceText)}
	called := taskTestModel(Part{FunctionCall: &FunctionCall{ID: "1", Name: "f"}})
	result := Part{FunctionResult: &FunctionResult{ID: "1", Name: "f"}}
	for _, test := range []struct {
		name     string
		contents []Content
		want     []Content
		notes    []string
	}{
		{"单条消息：不动", []Content{taskTestUser(taskTestImage("a"), taskTestText("分层"))}, []Content{taskTestUser(taskTestImage("a"), taskTestText("分层"))}, nil},
		{"只有文字的单条消息：不动", []Content{draw}, []Content{draw}, nil},
		{"最后一轮有图片", []Content{draw, painted, taskTestUser(taskTestImage("a"), taskTestText("分层"))}, []Content{taskTestUser(taskTestImage("a"), taskTestText("分层"))},
			[]string{fmt.Sprintf(note, 2)}},
		{"最后一轮没有图片：带上上一条的", []Content{draw, painted, taskTestUser(taskTestText("把刚才那张分层"))},
			[]Content{taskTestUser(taskTestImage("m1"), taskTestImage("m2"), taskTestText("把刚才那张分层"))}, carried(2, 2)},
		{"图片在更早的用户消息里、另有遮罩", []Content{taskTestUser(append([]Part{taskTestImage("a")}, mask...)...), taskTestModel(taskTestText("好的")), taskTestUser(taskTestText("分层"))},
			[]Content{taskTestUser(taskTestImage("a"), taskTestText("分层"))}, carried(2, 1)},
		{"最后一轮只有遮罩：带上上一条的", []Content{draw, painted, taskTestUser(append(mask, taskTestText("分层"))...)},
			[]Content{taskTestUser(taskTestImage("m1"), taskTestImage("m2"), taskTestText("分层"))}, append(carried(2, 2), fmt.Sprintf(roleNote+maskNote, 1, 1))},
		{"底图与遮罩：只留底图与文字", []Content{taskTestUser(slices.Concat(base, mask, []Part{taskTestText("分层")})...)}, []Content{taskTestUser(taskTestImage("a"), taskTestText("分层"))},
			[]string{fmt.Sprintf(roleNote+maskNote, 2, 1)}},
		{"只有底图：去掉说明", []Content{taskTestUser(base...)}, []Content{taskTestUser(taskTestImage("a"))}, []string{fmt.Sprintf(roleNote, 1)}},
		{"客户端自己写了一样的话，前面不是图片：不动", []Content{taskTestUser(taskTestText(ImageMaskReferenceText), taskTestImage("a"))},
			[]Content{taskTestUser(taskTestText(ImageMaskReferenceText), taskTestImage("a"))}, nil},
		{"只有遮罩、前面没有图片：什么都不剩", []Content{draw, taskTestModel(taskTestText("好的")), taskTestUser(mask...)}, nil, nil},
		{"工具结果单独一条，紧挨在最后的用户消息之前：属于同一轮，一起发", []Content{draw, called, {Role: RoleTool, Parts: []Part{result}}, taskTestUser(taskTestImage("a"), taskTestText("分层"))},
			[]Content{taskTestUser(result, taskTestImage("a"), taskTestText("分层"))}, []string{fmt.Sprintf(note, 2)}},
		{"历史里没有图片", []Content{taskTestUser(taskTestText("你好")), taskTestModel(taskTestText("你好")), draw}, []Content{draw}, []string{fmt.Sprintf(note, 2)}},
		{"历史停在带图片的模型消息：只发图片", []Content{draw, painted}, []Content{taskTestUser(taskTestImage("m1"), taskTestImage("m2"))}, carried(2, 2)},
		{"历史停在没有图片的模型消息：用前面的用户消息", []Content{draw, painted, taskTestUser(taskTestText("分层")), taskTestModel(taskTestText("稍等"))},
			[]Content{taskTestUser(taskTestImage("m1"), taskTestImage("m2"), taskTestText("分层"))}, carried(3, 2)},
		{"只有没有图片的模型消息：不动", []Content{taskTestModel(taskTestText("你好"))}, []Content{taskTestModel(taskTestText("你好"))}, nil},
		{"末尾几条用户消息合成一条", []Content{draw, painted, taskTestUser(taskTestImage("a")), taskTestUser(taskTestText("分层"))},
			[]Content{taskTestUser(taskTestImage("a"), taskTestText("分层"))}, []string{fmt.Sprintf(note, 2)}},
		{"只有几条用户消息：合成一条、没有说明", []Content{taskTestUser(taskTestImage("a")), taskTestUser(taskTestText("分层"))},
			[]Content{taskTestUser(taskTestImage("a"), taskTestText("分层"))}, nil},
	} {
		before := taskTestContents(test.contents)
		contents, notes := layeringContents(test.contents)
		if got, want := taskTestContents(contents), taskTestContents(test.want); !slices.Equal(got, want) {
			t.Errorf("%s：对话 %q\n期望 %q", test.name, got, want)
		}
		if !slices.Equal(notes, test.notes) {
			t.Errorf("%s：说明 %q\n期望 %q", test.name, notes, test.notes)
		}
		if got := taskTestContents(test.contents); !slices.Equal(got, before) {
			t.Errorf("%s：改动了传入的对话 %q", test.name, got)
		}
	}
}

// TestPrepareImageTask 图片设置与系统指令：放大去掉宽高比、背景、不收的分辨率与系统指令，每样一行；分层 SVG 都留下；任务不发送时请求原样不动；
// 客户端的 ImageConfig 与对话不被改动
func TestPrepareImageTask(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(), nb3Row("nb3-background-only", []int{21, 47, 49, 102}, nil), nb3OldImageRow("golden-banana", nil))
	nb3, noDefault, old := catalog.entries[nb3TestID], catalog.entries["nb3-background-only"], catalog.entries["golden-banana"]
	if !nb3.defaults.ImageV3 || !noDefault.defaults.ImageV3 || noDefault.defaults.DefaultImageSize != "" || old.defaults.ImageV3 {
		t.Fatal("前提：目录样本不对")
	}
	picture := []Content{taskTestUser(taskTestImage("a"))}
	config := func(aspect, size, background, task string) ImageConfig {
		return ImageConfig{AspectRatio: aspect, ImageSize: size, Background: background, Task: task}
	}
	const small = "图片任务 upscale 放大到 8K 至少要约 2K 的输入图片（官方说明：面积大于约 210 万像素，或长边不小于 4096），太小的图片：1024x1024" +
		"；照原样发送，上游可能拒绝，可以先放大到 2K 再放大到 8K"
	eightK := config("", "8K", "", "upscale")
	eightK.UpscaleSmallInput = "1024x1024"
	for _, test := range []struct {
		name   string
		entry  modelEntry
		config ImageConfig
		system string
		want   ImageConfig
		notes  []string
	}{
		{"放大、没有别的", nb3, config("", "", "", "upscale"), "", config("", "", "", "upscale"), nil},
		{"放大 4K", nb3, config("", "4K", "", "upscale"), "", config("", "4K", "", "upscale"), nil},
		{"放大 auto", nb3, config("", "auto", "", "upscale"), "", config("", "auto", "", "upscale"), nil},
		{"放大、什么都带", nb3, config("16:9", "1k", "opaque", "upscale"), "你是画师", config("", "", "", "upscale"),
			[]string{upscaleAspectNote, upscaleBackgroundNote, upscaleSizeNote, upscaleSystemNote}},
		{"放大 512", nb3, config("", "512", "", "upscale"), "", config("", "", "", "upscale"), []string{upscaleSizeNote}},
		{"放大枚举名 1K", nb3, config("", "IMAGE_SIZE_ONE_K", "", "upscale"), "", config("", "", "", "upscale"), []string{upscaleSizeNote}},
		{"放大像素尺寸", nb3, config("", " 768X512 ", "", "upscale"), "", config("", "", "", "upscale"), []string{upscaleSizeNote}},
		{"放大 8K、输入太小：尺寸照发", nb3, eightK, "", eightK, []string{small}},
		{"目录没有默认分辨率时不补 1K", noDefault, config("", "", "", "upscale"), "", config("", "auto", "", "upscale"), nil},
		{"分层 SVG 都留下", nb3, config("16:9", "1K", "opaque", "svg_layering"), "你是画师", config("16:9", "1K", "opaque", "svg_layering"), nil},
	} {
		given := test.config
		request := GenerateRequest{Model: test.entry.model.ID, System: test.system, Contents: picture, Config: GenerationConfig{ImageConfig: &given}, PrefillTail: true}
		notes, info, err := prepareImageTask(&request, test.entry, false)
		if err != nil || info != "" || !slices.Equal(notes, test.notes) {
			t.Errorf("%s：说明 %q、%q、错误 %v\n期望 %q", test.name, notes, info, err, test.notes)
		}
		if *request.Config.ImageConfig != test.want || given != test.config {
			t.Errorf("%s：图片设置 %+v，期望 %+v；客户端的 %+v", test.name, *request.Config.ImageConfig, test.want, given)
		}
		wantSystem := test.system
		if test.config.Task == "upscale" {
			wantSystem = ""
		}
		if request.System != wantSystem || request.PrefillTail || !reflect.DeepEqual(request.Contents, picture) {
			t.Errorf("%s：系统指令 %q、PrefillTail %v、对话 %q", test.name, request.System, request.PrefillTail, taskTestContents(request.Contents))
		}
	}

	// 本服务为工具追加的要求不算客户端的系统指令：没有说明，客户端原文有内容时才有
	for _, system := range []string{"", "你是画师"} {
		request := GenerateRequest{System: system, Contents: picture, Config: GenerationConfig{ImageConfig: &ImageConfig{Task: "upscale"}},
			Tools: Tools{Google: []string{"google_search"}, ToolConfig: ToolConfig{Mode: "required"}}}
		request, _, err := prepareToolRequest(request)
		if err != nil || request.toolHints == "" {
			t.Fatalf("前提：应追加工具要求：%v", err)
		}
		notes, _, err := prepareImageTask(&request, nb3, false)
		if err != nil || slices.Contains(notes, upscaleSystemNote) != (system != "") {
			t.Errorf("系统指令 %q：说明 %q、错误 %v", system, notes, err)
		}
		if _, err := prepareImageTools(&request, nb3, false); err != nil || request.System != "" || request.toolContract != nil {
			t.Errorf("系统指令 %q：发送的系统指令 %q、契约 %v、错误 %v", system, request.System, request.toolContract, err)
		}
	}

	// 要分层而只有遮罩：去掉之后没有东西可发
	request := GenerateRequest{Contents: []Content{taskTestUser(taskTestImage("mask"), taskTestText(ImageMaskReferenceText))},
		Config: GenerationConfig{ImageConfig: &ImageConfig{Task: "svg_layering"}}}
	if notes, _, err := prepareImageTask(&request, nb3, false); notes != nil || err == nil || err.Error() != "the svg_layering task does not accept masks, and the last turn contains nothing else" {
		t.Errorf("只有遮罩：说明 %q、错误 %v", notes, err)
	}

	// 任务不发送：原样不动
	contents := AppendPrefillContinuation([]Content{taskTestUser(taskTestText("画一只猫")), taskTestModel(taskTestSigned("m"))})
	for _, test := range []struct {
		name  string
		entry modelEntry
		task  string
		build bool
	}{{"Build 通道", nb3, "upscale", true}, {"账户不在 NB3 范围", old, "svg_layering", false}, {"没有任务", nb3, "", false}, {"不认识的任务", nb3, "paint", false}} {
		image := config("16:9", "1K", "opaque", test.task)
		request := GenerateRequest{System: "你是画师", Contents: contents, Config: GenerationConfig{ImageConfig: &image}, PrefillTail: true}
		before := request
		notes, info, err := prepareImageTask(&request, test.entry, test.build)
		if err != nil || notes != nil || info != "" || !reflect.DeepEqual(request, before) {
			t.Errorf("%s：说明 %q、%q、错误 %v、对话 %q", test.name, notes, info, err, taskTestContents(request.Contents))
		}
	}
	request = GenerateRequest{Contents: contents}
	if notes, info, err := prepareImageTask(&request, nb3, false); err != nil || notes != nil || info != "" || len(request.Contents) != 3 {
		t.Errorf("没有图片设置：说明 %q、%q、错误 %v", notes, info, err)
	}
}

// TestGenerateImageTask 经 Client.Generate：历史以模型消息结尾时协议层补的“请接着写”在任务真的发送时不发（放大停在模型消息、签名照带，分层 SVG 只发
// 那张图片），写一行 INFO；Build 通道与没有任务时照发。没有图片可放大时是英文参数错误、不发上游。说明的先后：工具、历史改写、任务。放大去掉的背景与
// 512 不再另写一行
func TestGenerateImageTask(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow())
	send := func(t *testing.T, request GenerateRequest, build bool) (string, []string, []string, error) {
		t.Helper()
		response := streamResponse(imageToolsStream)
		if build {
			response = streamResponse("[[" + buildPlainItems(buildPlainChunk(`{"text":"好的"}`, "STOP")) + "]]")
		}
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){response}}
		client := regenClient(t, "test", upstream)
		client.catalogs["alice@example.com"] = catalog
		notes, infos := &noteRecorder{}, &infoRecorder{}
		ctx := infos.context(notes.context(context.Background()))
		if build {
			ctx = buildTestContext(ctx)
		}
		events, err := client.Generate(ctx, request)
		if err != nil {
			if len(upstream.bodies) != 0 {
				t.Fatalf("出错时不应发上游：%q", upstream.bodies)
			}
			return "", notes.notes, infos.infos, err
		}
		collectEvents(t, events)
		return upstream.bodies[0], notes.notes, infos.infos, nil
	}
	contents := func(t *testing.T, body string) string {
		t.Helper()
		root, _ := nb3GenerateRoot(t, body)
		raw, err := json.Marshal(root[1])
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	data := base64.StdEncoding.EncodeToString([]byte("m"))
	draw := taskTestUser(taskTestText("画一只猫"))
	history := AppendPrefillContinuation([]Content{draw, taskTestModel(taskTestSigned("m"))})
	padding := strings.Repeat(",null", 11)
	const continuation = "Continue exactly from where your previous message ended."
	for _, test := range []struct {
		task, want string
		notes      []string
	}{
		{"upscale", `[[[[null,"画一只猫"]],"user"],[[[null,null,["image/png","` + data + `"]` + padding + `,"sig-m"]],"model"]]`, nil},
		{"svg_layering", `[[[[null,null,["image/png","` + data + `",null,null,null,"inline-media-1"]]],"user"]]`,
			[]string{"图片任务 svg_layering 只支持单轮对话（官方说明），其余 2 条消息未发送，带上了其中最近一条带图片的消息里的 1 张图片"}},
	} {
		request := regenRequest(nb3TestID, history...)
		request.Config.ImageConfig = &ImageConfig{Task: test.task}
		body, notes, infos, err := send(t, request, false)
		if err != nil {
			t.Fatal(err)
		}
		if got := contents(t, body); got != test.want || strings.Contains(body, continuation) {
			t.Errorf("%s：发往上游的对话 %s\n期望 %s", test.task, got, test.want)
		}
		info := "历史以模型消息结尾，图片任务 " + test.task + " 不发送本服务在末尾补的“请接着写”用户消息"
		if !slices.Equal(notes, test.notes) || !slices.Contains(infos, info) {
			t.Errorf("%s：说明 %q、%q", test.task, notes, infos)
		}
		// Build 通道不发任务：照旧请模型接着写
		body, notes, infos, err = send(t, request, true)
		if err != nil || !strings.Contains(body, continuation) || !strings.Contains(body, "画一只猫") || !slices.Equal(notes, []string{imageOptionsBuildNote}) || slices.Contains(infos, info) {
			t.Errorf("%s 经 Build：错误 %v，请求体 %s，说明 %q、%q", test.task, err, body, notes, infos)
		}
	}
	plain := regenRequest(nb3TestID, history...)
	if body, notes, _, err := send(t, plain, false); err != nil || !strings.Contains(body, continuation) || len(notes) != 0 {
		t.Errorf("没有任务：错误 %v，请求体 %s，说明 %q", err, body, notes)
	}

	// 没有图片可放大
	missing := regenRequest(nb3TestID, draw)
	missing.Config.ImageConfig = &ImageConfig{Task: "upscale", AspectRatio: "16:9"}
	_, notes, infos, err := send(t, missing, false)
	if !errors.Is(err, ErrInvalidArgument) || !strings.HasSuffix(err.Error(), ": the upscale task needs an image to upscale, but the conversation contains no image") ||
		len(notes) != 0 || len(infos) != 0 {
		t.Errorf("没有图片：错误 %v，说明 %q、%q", err, notes, infos)
	}

	// 说明的先后，历史改写只算发送的那几条
	call := taskTestModel(Part{FunctionCall: &FunctionCall{ID: "1", Name: "save_memory", Arguments: json.RawMessage(`{}`)}})
	result := Content{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{ID: "1", Name: "save_memory", Content: json.RawMessage(`{"ok":true}`)}}}}
	request := regenRequest(nb3TestID, draw, call, result, taskTestModel(taskTestText("好的")), taskTestUser(taskTestImage("m"), taskTestText("放大")))
	request.System = "你是画师"
	request.Tools = Tools{Google: []string{"google_search"}}
	request.Config.ImageConfig = &ImageConfig{Task: "upscale", ImageSize: "512", Background: "transparent"}
	body, notes, _, err := send(t, request, false)
	want := []string{imageToolsNote(nb3TestID, "upscale", imageToolsDrop{dropped: []string{"google_search"}}), imageToolHistoryNote(nb3TestID, 2),
		"图片任务 upscale 的这一轮只收图片（官方说明），1 段文字未发送", upscaleBackgroundNote, upscaleSizeNote, upscaleSystemNote}
	if err != nil || !slices.Equal(notes, want) {
		t.Fatalf("错误 %v，说明 %q\n期望 %q", err, notes, want)
	}
	root, generation := nb3GenerateRoot(t, body)
	if !reflect.DeepEqual(nb3ConfigAt(generation, 26), []any{nil, "2K", nil, float64(1)}) || root[5] != nil || strings.Contains(body, "放大") {
		t.Fatalf("请求体 %s", body)
	}
	request.Contents = append(slices.Clone(request.Contents[:4]), taskTestUser(taskTestImage("m"), taskTestText("分层")))
	request.Config.ImageConfig = &ImageConfig{Task: "svg_layering"}
	if _, notes, _, err = send(t, request, false); err != nil || slices.ContainsFunc(notes, func(note string) bool { return strings.Contains(note, "已改为文本") }) {
		t.Fatalf("分层 SVG 不发历史，不应写改写历史的说明：%v %q", err, notes)
	}
}

// TestUnsignedHistoryNote 要求了分层 SVG 时先不写的“历史里的图片没有签名”：任务真的发送时不写；Build 通道与目录行不在 NB3 范围的账户历史照发，写在
// 没有发送任务的说明之后，只写一次，不改动客户端的图片设置（换号的下一个账户照样判断）
func TestUnsignedHistoryNote(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(), nb3OldImageRow("golden-banana", nil))
	nb3, old := catalog.entries[nb3TestID], catalog.entries["golden-banana"]
	const note = "历史里的图片没有签名"
	given := ImageConfig{Task: "svg_layering", UnsignedHistory: note}
	for _, test := range []struct {
		name  string
		entry modelEntry
		build bool
		want  ImageConfig
		notes []string
	}{
		{"真的发送", nb3, false, given, nil},
		{"Build 通道", nb3, true, ImageConfig{}, []string{imageOptionsBuildNote, note}},
		{"账户不在 NB3 范围", old, false, ImageConfig{}, []string{imageOptionOutOfScopeNote("task"), note}},
	} {
		config := given
		request := GenerateRequest{Config: GenerationConfig{ImageConfig: &config}}
		if notes := prepareImageConfigForAccount(&request, test.entry, test.build); !slices.Equal(notes, test.notes) || *request.Config.ImageConfig != test.want || config != given {
			t.Errorf("%s：说明 %q，图片设置 %+v，客户端的 %+v", test.name, notes, *request.Config.ImageConfig, config)
		}
		if notes := prepareImageConfigForAccount(&request, test.entry, test.build); len(notes) != 0 {
			t.Errorf("%s：第二次又写了 %q", test.name, notes)
		}
	}
}

// TestImageTaskNotesDocumented docs/logging.md 登记了两种任务的每一行说明
func TestImageTaskNotesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	turn := upscaleTurn{images: make([]Part, 11), texts: 11, others: 11, messages: 22}
	notes := append(append(turn.notes(), taskRoles{roles: 11, masks: 22}.notes(`<upscale\|svg_layering>`)...), upscaleAspectNote, upscaleBackgroundNote, upscaleSizeNote, upscaleSystemNote, upscaleSmallInputNote("<宽x高>[、<宽x高>…]"),
		imageTaskContinuationNote(`<upscale\|svg_layering>`))
	history := make([]Content, 11)
	for index := range history {
		history[index] = taskTestModel(taskTestText("好的"))
	}
	for range 22 {
		history[10].Parts = append(history[10].Parts, taskTestImage("m"))
	}
	_, layering := layeringContents(append(history, taskTestUser(taskTestText("分层"))))
	notes = append(notes, layering...)
	if len(notes) != 11 {
		t.Fatalf("说明 %q", notes)
	}
	// 可有可无的后半句在文档里写在方括号里
	placeholders := strings.NewReplacer("11", "<N>", "22", "<M>", "，其中 22 张遮罩图片一并未发送", "[，其中 <M> 张遮罩图片一并未发送]",
		"，带上了其中最近一条带图片的消息里的 22 张图片", "[，带上了其中最近一条带图片的消息里的 <M> 张图片]")
	for _, note := range notes {
		if note = placeholders.Replace(note); !strings.Contains(string(data), "| `"+note+"`") {
			t.Errorf("docs/logging.md 没有 %q", note)
		}
	}
}
