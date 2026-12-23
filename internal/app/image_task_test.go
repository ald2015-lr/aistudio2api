package app

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// NB3 的放大与分层 SVG 任务只发官方说明收的内容（aistudio/image_task.go）在服务层的测试：经完整的 HTTP → api → app → aistudio → 假上游

// imageTaskAppContents 返回 Playground 请求体里的对话（JSON）、图片设置（GenerationConfig 第 27 项）与系统指令
func imageTaskAppContents(t *testing.T, body string) (contents string, image string, system any) {
	t.Helper()
	root, config := nb3AppConfig(t, body)
	encode := func(value any) string {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	if len(config) > 26 {
		image = encode(config[26])
	}
	return encode(root[1]), image, root[5]
}

// TestNB3ImageTaskApp 各入口的放大与分层 SVG：发往上游的对话、图片设置、系统指令与请求日志的说明。历史以模型消息结尾的几例是协议层补“请接着写”的那种
// 请求：原先放大带着这句话发送（官方说明这一轮不能有文字）
func TestNB3ImageTaskApp(t *testing.T) {
	rows := [][]any{nb3AppRow([]int{21, 47, 49, 102}, nil)}
	picture := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "png"))
	mask := base64.StdEncoding.EncodeToString(imageEditAppPNG(t, 4, 4, false))
	padding := strings.Repeat(",null", 11)
	const (
		geminiPath = "/v1beta/models/" + nb3AppID + ":generateContent"
		chatPath   = "/v1/chat/completions"
		info       = "历史以模型消息结尾，图片任务 "
		textNote   = "图片任务 upscale 的这一轮只收图片（官方说明），1 段文字未发送"
		dropNote   = "图片任务 upscale 放大最近一条带图片的消息里的 1 张图片：最后一轮没有可放大的图片，它之后的 1 条消息未发送（官方说明放大的这一轮不能有文字）"
		aspectNote = "图片任务 upscale 保持输入图片的宽高比（官方说明不能指定），宽高比未发送"
		sizeNote   = "图片任务 upscale 的目标分辨率只能是 2K、4K、8K（官方说明），请求的分辨率未发送，按没写处理"
		svgCarried = "图片任务 svg_layering 只支持单轮对话（官方说明），其余 2 条消息未发送，带上了其中最近一条带图片的消息里的 1 张图片"
	)
	const svgRoles = "图片任务 svg_layering 不收参考图角色（官方说明），2 个角色的说明未发送，其中 1 张遮罩图片一并未发送"
	inline := `{"inlineData":{"mimeType":"image/png","data":"` + picture + `"}`
	draw := `{"role":"user","parts":[{"text":"画一只猫"}]}`
	painted := `{"role":"model","parts":[{"text":"画好了"},` + inline + `,"thoughtSignature":"sig-image"}]}`
	gemini := func(contents, config string) string {
		return `{"contents":[` + contents + `],"generationConfig":{"imageConfig":{` + config + `}}}`
	}
	user := func(parts ...string) string { return `[[` + strings.Join(parts, ",") + `],"user"]` }
	text := func(value string) string { return `[null,"` + value + `"]` }
	uploaded := func(data string) string {
		return `[null,null,["image/png","` + data + `",null,null,null,"inline-media-1"]]`
	}
	history := user(text("画一只猫")) + `,[[` + text("画好了") + `,[null,null,["image/png","` + picture + `"]` + padding + `,"sig-image"]],"model"]`
	chat := func(model, fields string) string {
		return `{"model":"` + model + `","messages":[{"role":"system","content":"你是画师"},{"role":"user","content":[{"type":"text","text":"放大这张图"},` +
			`{"type":"image_url","image_url":{"url":"data:image/png;base64,` + picture + `"}}]}],"image_config":{` + fields + `}}`
	}
	for _, test := range []struct {
		name, path, body string
		contents, image  string
		notes            []string
		info             bool
	}{
		{"Gemini 只有图片", geminiPath, gemini(`{"role":"user","parts":[`+inline+`}]}`, `"task":"UPSCALE","imageSize":"4K"`), user(uploaded(picture)), `[null,"4K",null,1]`, nil, false},
		{"Gemini 历史停在模型消息", geminiPath, gemini(draw+","+painted, `"task":"UPSCALE","imageSize":"4K"`), history, `[null,"4K",null,1]`, nil, true},
		{"Gemini 最后一轮是空文字", geminiPath, gemini(draw+","+painted+`,{"role":"user","parts":[{"text":""}]}`, `"task":"UPSCALE"`), history, `[null,"2K",null,1]`, nil, true},
		{"Gemini 最后一轮只有文字", geminiPath, gemini(draw+","+painted+`,{"role":"user","parts":[{"text":"放大"}]}`, `"task":"UPSCALE"`), history, `[null,"2K",null,1]`,
			[]string{dropNote}, false},
		{"Gemini 参考图角色", geminiPath, gemini(`{"role":"user","parts":[`+inline+`,"imageMetadata":{"referenceType":"BASE_IMAGE"}},{"inlineData":{"mimeType":"image/png","data":"`+mask+
			`"},"imageMetadata":{"referenceType":"MASK"}}]}`, `"task":"UPSCALE"`), user(uploaded(picture)), `[null,"2K",null,1]`,
			[]string{"图片任务 upscale 不收参考图角色（官方说明），2 个角色的说明未发送，其中 1 张遮罩图片一并未发送"}, false},
		{"Gemini 8K、输入太小", geminiPath, gemini(`{"role":"user","parts":[`+inline+`}]}`, `"task":"UPSCALE","imageSize":"8K"`), user(uploaded(picture)), `[null,"8K",null,1]`,
			[]string{"图片任务 upscale 放大到 8K 至少要约 2K 的输入图片（官方说明：面积大于约 210 万像素，或长边不小于 4096），太小的图片：4x4；照原样发送，上游可能拒绝，可以先放大到 2K 再放大到 8K"}, false},
		{"Chat 文字、系统提示、背景与分辨率", chatPath, chat(nb3AppID, `"task":"upscale","background":"opaque","image_size":"1K"`), user(uploaded(picture)), `[null,"2K",null,1]`,
			[]string{textNote, "图片任务 upscale 保持输入图片的背景（官方说明不能指定），background 未发送", sizeNote, "图片任务 upscale 不收系统指令（官方说明），系统指令未发送"}, false},
		{"Chat 模型名后缀的宽高比", chatPath, strings.Replace(chat(nb3AppID+"-16x9-4k", `"task":"upscale"`), `{"role":"system","content":"你是画师"},`, "", 1), user(uploaded(picture)),
			`[null,"4K",null,1]`, []string{textNote, aspectNote}, false},
		{"Gemini 分层 SVG 带历史", geminiPath, gemini(draw+","+painted+`,{"role":"user","parts":[{"text":"分层"}]}`, `"task":"SVG_LAYERING","aspectRatio":"16:9","background":"OPAQUE"`),
			user(uploaded(picture), text("分层")), `["16:9","2K",3,2]`, []string{svgCarried}, false},
		{"Gemini 分层 SVG 历史停在模型消息", geminiPath, gemini(draw+","+painted, `"task":"SVG_LAYERING"`), user(uploaded(picture)), `[null,"2K",null,2]`, []string{svgCarried}, true},
		{"Gemini 分层 SVG 带底图与遮罩", geminiPath, gemini(`{"role":"user","parts":[`+inline+`,"imageMetadata":{"referenceType":"BASE_IMAGE"}},{"inlineData":{"mimeType":"image/png","data":"`+
			mask+`"},"imageMetadata":{"referenceType":"MASK"}},{"text":"分层"}]}`, `"task":"SVG_LAYERING"`), user(uploaded(picture), text("分层")), `[null,"2K",null,2]`,
			[]string{svgRoles}, false},
		{"没有任务：照旧请模型接着写", geminiPath, gemini(draw+","+painted, `"imageSize":"4K"`),
			history + "," + user(text("Continue exactly from where your previous message ended. Do not repeat any of it; output only the continuation.")), `[null,"4K"]`, nil, false},
	} {
		status, sent, errText, service := imageToolsPost(t, rows, test.path, test.body, nil)
		if status != http.StatusOK || len(sent) != 1 || errText != "" {
			t.Errorf("%s：状态 %d，上游 %d 次，错误列 %q", test.name, status, len(sent), errText)
			continue
		}
		contents, image, system := imageTaskAppContents(t, sent[0])
		if contents != `[`+test.contents+`]` || image != test.image || system != nil {
			t.Errorf("%s：对话 %s\n期望 [%s]\n图片设置 %s，期望 %s；系统指令 %v", test.name, contents, test.contents, image, test.image, system)
		}
		if notes := imageToolsNotes(service); !slices.Equal(notes, test.notes) || progressLogged(service, info) != test.info {
			t.Errorf("%s：说明 %q\n期望 %q（INFO %v）\n全部 %q", test.name, notes, test.notes, test.info, serviceLogMessages(service.requests))
		}
	}

	// 整段对话没有图片：英文 400，不发上游
	status, sent, _, service := imageToolsPost(t, rows, chatPath, `{"model":"`+nb3AppID+`","messages":[{"role":"user","content":"放大"}],"image_config":{"task":"upscale"}}`, nil)
	if status != http.StatusBadRequest || len(sent) != 0 || len(imageToolsNotes(service)) != 0 {
		t.Errorf("没有图片：状态 %d，上游 %d 次，说明 %q", status, len(sent), imageToolsNotes(service))
	}
	failed, upstream := nb3AppService(t, rows, autoGoldenStream(autoGoldenText, autoGoldenStop))
	recorder, _ := nb3AppPost(t, failed, geminiPath, gemini(draw, `"task":"UPSCALE"`))
	if want := `{"error":{"code":400,"message":"the upscale task needs an image to upscale, but the conversation contains no image","status":"INVALID_ARGUMENT"}}`; recorder.Code != http.StatusBadRequest ||
		strings.TrimSpace(recorder.Body.String()) != want || len(upstream.sent()) != 0 {
		t.Errorf("没有图片：%d %s", recorder.Code, recorder.Body.String())
	}

	// 图片编辑带遮罩又要 SVG：同样不发遮罩与说明
	edits, upstream := nb3AppService(t, rows, imageV3GoldenFrames(t)["svg"])
	recorder, _ = nb3AppPost(t, edits, "/v1/images/edits", imageEditAppBody(nb3AppID, `,"output_format":"svg","mask":"data:image/png;base64,`+
		base64.StdEncoding.EncodeToString(imageEditAppPNG(t, 4, 4, true))+`"`, imageV3GoldenPicture(t, "png")))
	if sent := upstream.sent(); recorder.Code != http.StatusOK || len(sent) != 1 {
		t.Errorf("图片编辑：状态 %d，上游 %d 次", recorder.Code, len(sent))
	} else if contents, image, _ := imageTaskAppContents(t, sent[0]); contents != `[`+user(uploaded(picture), text("改成蓝天"))+`]` || image != `[null,"2K",null,2]` ||
		!slices.Equal(imageToolsNotes(edits), []string{svgRoles}) {
		t.Errorf("图片编辑：对话 %s，图片设置 %s，说明 %q", contents, image, imageToolsNotes(edits))
	}
	// 要分层而只有遮罩：英文 400，不发上游
	failed, upstream = nb3AppService(t, rows, autoGoldenStream(autoGoldenText, autoGoldenStop))
	recorder, _ = nb3AppPost(t, failed, geminiPath, gemini(`{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"`+mask+`"},"imageMetadata":{"referenceType":"MASK"}}]}`,
		`"task":"SVG_LAYERING"`))
	if want := `{"error":{"code":400,"message":"the svg_layering task does not accept masks, and the last turn contains nothing else","status":"INVALID_ARGUMENT"}}`; recorder.Code != http.StatusBadRequest ||
		strings.TrimSpace(recorder.Body.String()) != want || len(upstream.sent()) != 0 {
		t.Errorf("只有遮罩：%d %s", recorder.Code, recorder.Body.String())
	}

	// Build 通道不发任务：对话、系统指令与宽高比照发
	build := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
	built := nb3BuildService(t, build, rows...)
	built.service = imageV3GoldenClient{built.service.(*aistudio.Client)}
	recorder, _ = nb3AppPost(t, built, chatPath, chat(nb3AppID+"-16x9", `"task":"upscale"`))
	bodies := build.sentBodies()
	if recorder.Code != http.StatusOK || len(bodies) != 1 || !strings.Contains(bodies[0], "放大这张图") || !strings.Contains(bodies[0], "你是画师") || !strings.Contains(bodies[0], "16:9") ||
		!slices.Equal(imageToolsNotes(built), nil) || !progressLogged(built, nb3AppBuildImageNote) {
		t.Errorf("Build：状态 %d，请求体 %q，说明 %q", recorder.Code, bodies, serviceLogMessages(built.requests))
	}
}

// TestNB3ImageTaskConversationApp 先出图、再在同一段对话里放大与分层：Chat 带回上一条回复、Interactions 带 previous_interaction_id 时放大都停在上一条模型
// 消息，图片带着第一轮给的签名；Interactions 与 Responses（image_generation 要 svg）分层时只发一条用户消息，图片从历史里带上、不带签名
func TestNB3ImageTaskConversationApp(t *testing.T) {
	picture := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "png"))
	padding := strings.Repeat(",null", 11)
	frame := `[[[[[[null,null,["image/png","` + picture + `"]` + padding + `,"sig-image"]],"model"]]]]`
	stream := autoGoldenStream(frame, autoGoldenStop)
	model := `[[[null,null,["image/png","` + picture + `"]` + padding + `,"sig-image"]],"model"]`
	chained := `[[[[null,"画一只猫"]],"user"],` + model + `]`
	single := func(prompt string) string {
		return `[[[[null,null,["image/png","` + picture + `",null,null,null,"inline-media-1"]],[null,"` + prompt + `"]],"user"]]`
	}
	for _, test := range []struct {
		name, path, first string
		// second 按第一轮的响应拼第二轮的请求体
		second          func(t *testing.T, reply string) string
		contents, image string
	}{
		{"Chat 放大", "/v1/chat/completions", `{"model":"` + nb3AppID + `","messages":[{"role":"user","content":"画一只猫"}]}`, func(t *testing.T, reply string) string {
			var decoded struct {
				Choices []struct {
					Message struct {
						Content json.RawMessage `json:"content"`
					} `json:"message"`
				} `json:"choices"`
			}
			if err := json.Unmarshal([]byte(reply), &decoded); err != nil || len(decoded.Choices) != 1 {
				t.Fatalf("Chat 回复：%v %s", err, reply)
			}
			return `{"model":"` + nb3AppID + `","messages":[{"role":"user","content":"画一只猫"},{"role":"assistant","content":` + string(decoded.Choices[0].Message.Content) +
				`},{"role":"user","content":"放大到 4K"}],"image_config":{"task":"upscale","image_size":"4K"}}`
		}, chained, `[null,"4K",null,1]`},
		{"Interactions 放大", "/v1beta/interactions", `{"model":"` + nb3AppID + `","input":"画一只猫"}`, func(t *testing.T, reply string) string {
			id, _ := interactionImageAppReply(t, "第一轮", reply)
			return `{"model":"` + nb3AppID + `","input":"放大到 4K","previous_interaction_id":"` + id + `","generation_config":{"image_config":{"task":"upscale"}},` +
				`"response_format":{"type":"image","image_size":"4K"}}`
		}, chained, `[null,"4K",null,1]`},
		{"Interactions 分层", "/v1beta/interactions", `{"model":"` + nb3AppID + `","input":"画一只猫"}`, func(t *testing.T, reply string) string {
			id, _ := interactionImageAppReply(t, "第一轮", reply)
			return `{"model":"` + nb3AppID + `","input":"把它分层","previous_interaction_id":"` + id + `","generation_config":{"image_config":{"task":"svg_layering"}}}`
		}, single("把它分层"), `[null,"2K",null,2]`},
		{"Responses 分层", "/v1/responses", `{"model":"` + nb3AppID + `","input":"画一只猫"}`, func(t *testing.T, reply string) string {
			var decoded responsesImageAppReply
			decoded.decode(t, reply)
			return `{"model":"` + nb3AppID + `","input":"把它分层","previous_response_id":"` + decoded.ID + `","tools":[{"type":"image_generation","output_format":"svg"}]}`
		}, single("把它分层"), `[null,"2K",null,2]`},
	} {
		service, upstream := nb3AppService(t, [][]any{nb3AppRow([]int{21, 47, 49, 102}, nil)}, stream, stream)
		handler := api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: &accessLogCapture{}})
		first, _ := postFallbackTo(t, handler, &accessLogCapture{}, test.path, test.first)
		if first.Code != http.StatusOK {
			t.Fatalf("%s 第一轮：%d %s", test.name, first.Code, first.Body.String())
		}
		second, _ := postFallbackTo(t, handler, &accessLogCapture{}, test.path, test.second(t, first.Body.String()))
		sent := upstream.sent()
		if second.Code != http.StatusOK || len(sent) != 2 {
			t.Fatalf("%s 第二轮：%d，上游 %d 次：%s", test.name, second.Code, len(sent), second.Body.String())
		}
		if contents, image, _ := imageTaskAppContents(t, sent[1]); contents != test.contents || image != test.image {
			t.Errorf("%s：对话 %s\n期望 %s\n图片设置 %s，期望 %s", test.name, contents, test.contents, image, test.image)
		}
	}
}

// TestNB3LayeringSignatureNoteApp 模型历史里的图片没有带回签名、要求分层 SVG：任务真的发送时历史不发，请求日志没有“没有带回思考签名、照原样发送”；经 Build
// 时历史照发，写在没有发送任务的说明之后
func TestNB3LayeringSignatureNoteApp(t *testing.T) {
	picture := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "png"))
	body := `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]},{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"` + picture + `"}}]},` +
		`{"role":"user","parts":[{"text":"分层"}]}],"generationConfig":{"imageConfig":{"task":"SVG_LAYERING"}}}`
	const path, missing = "/v1beta/models/" + nb3AppID + ":generateContent", "模型历史里有图片或图片前的文字没有带回思考签名"
	row := nb3AppRow([]int{21, 47, 49, 102}, nil)
	lines := func(service *trackedService) (kept []string) {
		for _, message := range serviceLogMessages(service.requests) {
			if strings.HasPrefix(message, missing) || strings.HasPrefix(message, "图片任务 ") || message == nb3AppBuildImageNote {
				kept = append(kept, message)
			}
		}
		return kept
	}
	service, upstream := nb3AppService(t, [][]any{row}, imageV3GoldenFrames(t)["svg"])
	recorder, _ := nb3AppPost(t, service, path, body)
	want := []string{"图片任务 svg_layering 只支持单轮对话（官方说明），其余 2 条消息未发送，带上了其中最近一条带图片的消息里的 1 张图片"}
	if got := lines(service); recorder.Code != http.StatusOK || len(upstream.sent()) != 1 || !slices.Equal(got, want) {
		t.Errorf("Playground：状态 %d，上游 %d 次，说明 %q", recorder.Code, len(upstream.sent()), got)
	}

	build := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
	built := nb3BuildService(t, build, row)
	built.service = imageV3GoldenClient{built.service.(*aistudio.Client)}
	recorder, _ = nb3AppPost(t, built, path, body)
	if got := lines(built); recorder.Code != http.StatusOK || len(build.sentBodies()) != 1 || !strings.Contains(build.sentBodies()[0], "画一只猫") || len(got) != 2 ||
		got[0] != nb3AppBuildImageNote || !strings.HasPrefix(got[1], missing) || !strings.Contains(got[1], "没有登记的图片=1") {
		t.Errorf("Build：状态 %d，请求体 %q，说明 %q", recorder.Code, build.sentBodies(), got)
	}
}
