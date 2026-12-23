package api

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 参考图角色的张数（见 image_options.go 的 checkTurn）：一轮用户消息里底图、遮罩各最多一张，有遮罩、另有两张以上图片时要标出底图，不对时返回 400；
// 只标了底图的照发、写一行说明

// referenceTwiceError 为一轮里同一种角色标了两张时的文案：field 为第二张图片上的字段，first 为第一张的位置
func referenceTwiceError(field, kind, first string) string {
	return field + ": only one " + kind + " is allowed per turn, and " + first + " is already marked as " + kind
}

// referenceUntaggedError 为有遮罩、另有两张以上图片又没标底图时的文案：field 为遮罩上的字段
func referenceUntaggedError(field string) string {
	return field + ": when a turn has a mask and two or more other images, one of those images must be marked as base_image"
}

// referenceTurnCheckError 断言返回 400、文案为 want、不带中转禁用关键词
func referenceTurnCheckError(t *testing.T, name string, status int, response, want string) {
	t.Helper()
	if status != http.StatusBadRequest || strings.TrimSpace(response) != interactionImageError(t, want) {
		t.Fatalf("%s：%d %s\n期望 %q", name, status, response, want)
	}
	for _, keyword := range overloadRelayKeywords {
		if strings.Contains(strings.ToLower(want), keyword) {
			t.Fatalf("%s：文案带中转禁用关键词 %q：%s", name, keyword, want)
		}
	}
}

// TestImageReferenceTurnGemini Gemini 原生：每条用户消息各算一轮，历史里的同样；生成与 countTokens 报同样的错，照发时历史相同、只有一行说明
func TestImageReferenceTurnGemini(t *testing.T) {
	service := &mediaFilterService{}
	service.models = imageOptionsModels()
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	turn := func(role string, parts ...any) any { return map[string]any{"role": role, "parts": parts} }
	text := map[string]any{"text": "改"}
	base := referenceInline(testImage, "imageMetadata", referenceType("BASE_IMAGE"))
	mask := referenceInline(referenceTestMask, "image_metadata", map[string]any{"reference_type": "mask"})
	plain := referenceInline(referenceTestResult, "", nil)
	file := func(mime, uri string) any {
		return map[string]any{"fileData": map[string]any{"mimeType": mime, "fileUri": uri}}
	}
	call := turn("model", map[string]any{"functionCall": map[string]any{"name": "fetch", "args": map[string]any{}}})
	result := map[string]any{"functionResponse": map[string]any{
		"name": "fetch", "response": map[string]any{"ok": true},
		"parts": []any{plain},
	}}
	const twice, untagged, noted, silent = "同一种标了两张", "没标底图", "照发并写一行", "照发"
	upscale, layering := map[string]any{"task": "UPSCALE"}, map[string]any{"task": "SVG_LAYERING"}
	for _, test := range []struct {
		name     string
		contents []any
		image    map[string]any
		result   string
		// path、kind、first 为报错的图片、角色与先标的那一张
		path, kind, first string
	}{
		{"两张底图与遮罩", []any{turn("user", base, mask, base, text)}, nil, twice, "contents[0].parts[2]", "base_image", "contents[0].parts[0]"},
		{"两张底图没有遮罩", []any{turn("user", text, base, base)}, nil, twice, "contents[0].parts[2]", "base_image", "contents[0].parts[1]"},
		{"两张遮罩", []any{turn("user", base, mask, text, mask)}, nil, twice, "contents[0].parts[3]", "mask", "contents[0].parts[1]"},
		{"两张遮罩没有底图", []any{turn("user", mask, mask, plain)}, nil, twice, "contents[0].parts[1]", "mask", "contents[0].parts[0]"},
		{"三张底图：报第二张", []any{turn("user", base, base, base)}, nil, twice, "contents[0].parts[1]", "base_image", "contents[0].parts[0]"},
		{"历史里的一轮，前面有系统消息", []any{turn("system", text), turn("user", mask, mask), turn("model", text), turn("user", base, mask, text)}, nil,
			twice, "contents[1].parts[1]", "mask", "contents[1].parts[0]"},
		{"带函数结果的一轮", []any{turn("user", text), call, turn("user", result, base, base)}, nil, twice, "contents[2].parts[2]", "base_image", "contents[2].parts[1]"},
		{"没标底图，另有两张", []any{turn("user", plain, mask, plain, text)}, nil, untagged, "contents[0].parts[1]", "", ""},
		{"没标底图，另有内联与文件", []any{turn("user", plain, file(" Image/WebP", "files/ref"), mask)}, nil, untagged, "contents[0].parts[2]", "", ""},
		{"没标底图，文件按扩展名看是图片", []any{turn("user", file("", "https://images.example.com/a.png"), plain, mask)}, nil, untagged, "contents[0].parts[2]", "", ""},

		{"底图、遮罩另有三张", []any{turn("user", base, plain, plain, mask, plain, text)}, nil, silent, "", "", ""},
		{"只有遮罩", []any{turn("user", mask, text)}, nil, silent, "", "", ""},
		{"没标底图，另有一张", []any{turn("user", plain, mask, text)}, nil, silent, "", "", ""},
		{"没标底图，另有一张与 PDF", []any{turn("user", plain, mask, file("application/pdf", "files/doc"), text)}, nil, silent, "", "", ""},
		{"没标底图，另有一张与看不出类型的文件", []any{turn("user", plain, mask, file("", "files/unknown"), text)}, nil, silent, "", "", ""},
		{"没标底图，另有一张与工具结果里的图片", []any{turn("user", text), call, turn("user", result, plain, mask)}, nil, silent, "", "", ""},
		{"没标角色的多张图片", []any{turn("user", plain, plain, plain, text)}, nil, silent, "", "", ""},
		{"两轮各有底图与遮罩", []any{turn("user", base, mask, text), turn("model", text), turn("user", base, mask, text)}, nil, silent, "", "", ""},
		// 上一次生成失败、客户端把同样的消息又发了一遍：两条用户消息挨着，发往上游的也是两条
		{"挨着的两条用户消息各有底图与遮罩", []any{turn("user", base, mask, text), turn("user", base, mask, text)}, nil, silent, "", "", ""},
		{"model 消息里的图片不算", []any{turn("user", plain, mask), turn("model", plain, plain), turn("user", mask, text)}, nil, silent, "", "", ""},
		{"放大不核对", []any{turn("user", base, mask, base, mask)}, upscale, silent, "", "", ""},
		{"放大时只标了底图", []any{turn("user", base)}, upscale, silent, "", "", ""},
		// 分层 SVG 只发最后一轮，也不发角色与遮罩：历史里的张数不对同样不报错
		{"分层 SVG 不核对", []any{turn("user", plain, mask, plain, mask, text)}, layering, silent, "", "", ""},
		{"分层 SVG 不核对历史", []any{turn("user", base, base, text), turn("model", plain), turn("user", text)}, layering, silent, "", "", ""},

		{"只标了底图", []any{turn("user", base, text)}, nil, noted, "", "", ""},
		{"只标了底图，另有一张", []any{turn("user", plain, base, text)}, nil, noted, "", "", ""},
		{"两轮都只标了底图：只写一行", []any{turn("user", base, text), turn("model", text), turn("user", base, text)}, nil, noted, "", "", ""},
		{"前一轮只标了底图", []any{turn("user", base, text), turn("model", text), turn("user", base, mask, text)}, nil, noted, "", "", ""},
		{"底图与遮罩分在两条消息", []any{turn("user", base), turn("user", mask, text)}, nil, noted, "", "", ""},
		{"分层 SVG 只标了底图", []any{turn("user", base, text)}, layering, silent, "", "", ""},
	} {
		request := map[string]any{"contents": test.contents}
		if test.image != nil {
			request["generationConfig"] = map[string]any{"imageConfig": test.image}
		}
		body := mustJSONText(t, request)
		var generated []aistudio.Content
		for _, path := range referencePaths(imageOptionsNB3) {
			name := test.name + " " + path
			status, response, contents, notes := referencePost(t, handler, service, path, body)
			switch test.result {
			case twice:
				referenceTurnCheckError(t, name, status, response, referenceTwiceError(test.path+".imageMetadata", test.kind, test.first))
				continue
			case untagged:
				referenceTurnCheckError(t, name, status, response, referenceUntaggedError(test.path+".imageMetadata"))
				continue
			}
			if status != http.StatusOK {
				t.Fatalf("%s：%d %s", name, status, response)
			}
			// 说明照插：每个角色一段
			sent := describeContents(contents)
			if strings.Count(sent, referenceTestBaseText) != strings.Count(body, "BASE_IMAGE") || strings.Count(sent, referenceTestMaskText) != strings.Count(body, `"mask"`) {
				t.Fatalf("%s：发出的历史 %s", name, sent)
			}
			if strings.Contains(path, ":countTokens") {
				if !reflect.DeepEqual(contents, generated) {
					t.Fatalf("%s：计数的历史与生成请求不同\n%s\n%s", name, sent, describeContents(generated))
				}
				continue
			}
			generated = contents
			want := []string{geminiImageReference.baseOnlyNote()}
			if test.result == silent {
				want = nil
			}
			if notes = slices.DeleteFunc(slices.Clone(notes), func(note string) bool { return strings.HasPrefix(note, imageSignatureMissingNote) }); !slices.Equal(notes, want) {
				t.Fatalf("%s：说明 %q，期望 %q", name, notes, want)
			}
		}
	}

	// 写错的取值先报；放大与分层 SVG 时同样
	wrong := []any{turn("user", mask, mask), turn("user", referenceInline(testImage, "imageMetadata", referenceType("BOGUS")))}
	for _, image := range []map[string]any{{}, upscale, layering} {
		body := mustJSONText(t, map[string]any{"contents": wrong, "generationConfig": map[string]any{"imageConfig": image}})
		status, response, _, _ := referencePost(t, handler, service, referencePaths(imageOptionsNB3)[0], body)
		referenceTurnCheckError(t, "写错的取值先报", status, response, referenceError("contents[1].parts[0]"))
	}

	// 其他模型不核对：发出的历史与没写角色时相同，写一行“已忽略”
	for _, model := range []string{imageOptionsOld, imageOptionsText, "golden-missing"} {
		for _, path := range referencePaths(model) {
			status, response, plainContents, _ := referencePost(t, handler, service, path, mustJSONText(t, map[string]any{"contents": []any{
				turn("user", referenceInline(testImage, "", nil), referenceInline(testImage, "", nil), referenceInline(referenceTestMask, "", nil), text)}}))
			if status != http.StatusOK {
				t.Fatalf("%s 不写角色：%d %s", path, status, response)
			}
			status, response, contents, notes := referencePost(t, handler, service, path, mustJSONText(t, map[string]any{"contents": []any{turn("user", base, base, mask, text)}}))
			if status != http.StatusOK || !reflect.DeepEqual(contents, plainContents) {
				t.Fatalf("%s：%d %s\n%s", path, status, response, describeContents(contents))
			}
			if want := []string{imageOptionsIgnoredNote([]string{geminiImageReference.role}, model)}; !strings.Contains(path, ":countTokens") && !slices.Equal(notes, want) {
				t.Fatalf("%s：说明 %q，期望 %q", path, notes, want)
			}
		}
	}
}

// TestImageReferenceTurnInteractions Interactions：规则相同，字段名为 annotations，下标是这次请求 input 里的位置；相邻的用户步骤与内容块合成一轮；
// 续接的历史已经插好说明，不再核对
func TestImageReferenceTurnInteractions(t *testing.T) {
	service := &imageEventsService{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "改好了"}, {Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = imageOptionsModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	image := func(reference string) any {
		block := map[string]any{"type": "image", "mime_type": "image/png", "data": base64.StdEncoding.EncodeToString(testImage)}
		if reference != "" {
			block["annotations"] = []any{map[string]any{"type": "image_metadata", "reference_type": reference}}
		}
		return block
	}
	text := map[string]any{"type": "text", "text": "改"}
	step := func(kind string, content ...any) any { return map[string]any{"type": kind, "content": content} }
	base, mask, plain := image("base_image"), image("mask"), image("")
	send := func(model, previous, task string, input []any) (int, string, *aistudio.GenerateRequest) {
		t.Helper()
		body := map[string]any{"model": model, "input": input}
		if previous != "" {
			body["previous_interaction_id"] = previous
		}
		if task != "" {
			body["generation_config"] = map[string]any{"image_config": map[string]any{"task": task}}
		}
		return interactionImageSend(t, handler, service, mustJSONText(t, body))
	}
	for _, test := range []struct {
		name  string
		input []any
		task  string
		want  string // 报错的文案，空为照发
		noted bool
	}{
		{"内容块两张底图", []any{base, mask, base, text}, "", referenceTwiceError("input[2].annotations", "base_image", "input[0]"), false},
		{"步骤里两张遮罩", []any{step("user_input", text), step("model_output", text), step("user_input", base, mask, mask)}, "",
			referenceTwiceError("input[2].content[2].annotations", "mask", "input[2].content[1]"), false},
		{"相邻的两个用户步骤合成一轮", []any{step("user_input", base, mask), step("user_input", base, text)}, "",
			referenceTwiceError("input[1].content[0].annotations", "base_image", "input[0].content[0]"), false},
		{"没标底图，另有两张", []any{plain, plain, mask, text}, "", referenceUntaggedError("input[2].annotations"), false},

		{"底图与遮罩另有两张", []any{plain, base, mask, plain, text}, "", "", false},
		{"没标底图，另有一张", []any{plain, mask, text}, "", "", false},
		{"底图与遮罩分在相邻的两个步骤", []any{step("user_input", base), step("user_input", mask, text)}, "", "", false},
		{"两轮各有底图与遮罩", []any{step("user_input", base, mask), step("model_output", text), step("user_input", base, mask)}, "", "", false},
		{"放大不核对", []any{base, mask, base, mask}, "upscale", "", false},
		{"分层 SVG 不核对", []any{base, mask, base, mask, text}, "svg_layering", "", false},
		{"分层 SVG 只标了底图", []any{base, text}, "svg_layering", "", false},
		{"只标了底图", []any{base, text}, "", "", true},
	} {
		status, response, request := send(imageOptionsNB3, "", test.task, test.input)
		if test.want != "" {
			if request != nil {
				t.Fatalf("%s：报错的请求不应交给生成服务", test.name)
			}
			referenceTurnCheckError(t, test.name, status, response, test.want)
			continue
		}
		if status != http.StatusOK || request == nil {
			t.Fatalf("%s：%d %s", test.name, status, response)
		}
		referenceCheckCleared(t, test.name, request.Contents)
		sent, asked := describeContents(request.Contents), mustJSONText(t, test.input)
		if strings.Count(sent, referenceTestBaseText) != strings.Count(asked, `"base_image"`) || strings.Count(sent, referenceTestMaskText) != strings.Count(asked, `"mask"`) {
			t.Fatalf("%s：发出的历史 %s", test.name, sent)
		}
		var want []string
		if test.noted {
			want = []string{interactionImageReference.baseOnlyNote()}
		}
		if !slices.Equal(request.Notes, want) {
			t.Fatalf("%s：说明 %q，期望 %q", test.name, request.Notes, want)
		}
	}

	// 续接：上一轮只标了底图，这一轮有底图与遮罩：上一轮的不再写说明，两轮不合在一起算
	_, response, _ := send(imageOptionsNB3, "", "", []any{base, text})
	previous := interactionImageID(t, response, false)
	if status, response, request := send(imageOptionsNB3, previous, "", []any{base, mask, text}); status != http.StatusOK || len(request.Notes) != 0 ||
		strings.Count(describeContents(request.Contents), referenceTestBaseText) != 2 {
		t.Fatalf("续接：%d %s %+v", status, response, request)
	}
	status, response, _ := send(imageOptionsNB3, previous, "", []any{text, mask, mask})
	referenceTurnCheckError(t, "续接时遮罩多了一张", status, response, referenceTwiceError("input[2].annotations", "mask", "input[1]"))

	// 其他模型不核对，写一行“已忽略”
	if status, response, request := send(imageOptionsOld, "", "", []any{base, base, mask, mask}); status != http.StatusOK ||
		!slices.Equal(request.Notes, []string{imageOptionsIgnoredNote([]string{interactionImageReference.role}, imageOptionsOld)}) {
		t.Fatalf("旧图片模型：%d %s", status, response)
	}
}

// TestImageReferenceTurnDocumented 两个入口的说明写在 docs/logging.md，报错的文案写在 docs/protocol.md
func TestImageReferenceTurnDocumented(t *testing.T) {
	for file, texts := range map[string][]string{
		"logging.md": {"| `" + geminiImageReference.baseOnlyNote() + "` |", "| `" + interactionImageReference.baseOnlyNote() + "` |"},
		"protocol.md": {
			"`" + referenceTwiceError("contents[I].parts[J].imageMetadata", "base_image", "contents[I].parts[K]") + "`",
			"`" + referenceUntaggedError("contents[I].parts[J].imageMetadata") + "`",
			"`" + referenceTwiceError("input[I].content[J].annotations", "mask", "input[I].content[K]") + "`",
		},
	} {
		data, err := os.ReadFile(filepath.Join("..", "..", "docs", file))
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range texts {
			if !strings.Contains(string(data), text) {
				t.Errorf("docs/%s 缺少 %s", file, text)
			}
		}
	}
}
