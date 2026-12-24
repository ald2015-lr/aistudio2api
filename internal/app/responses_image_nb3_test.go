package app

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// Responses 在图片模型上的出图写法（api/responses_image.go）的端到端测试：公开入口到上游请求体

// responsesImageAppReply 为 Responses 的非流式回复里测试要看的部分
type responsesImageAppReply struct {
	ID     string            `json:"id"`
	Output []json.RawMessage `json:"output"`
}

// decode 解出回复，返回各图片输出项的 output_format
func (reply *responsesImageAppReply) decode(t *testing.T, body string) []string {
	t.Helper()
	if err := json.Unmarshal([]byte(body), reply); err != nil {
		t.Fatalf("%v：%s", err, body)
	}
	var formats []string
	for _, raw := range reply.Output {
		var item struct {
			Type   string `json:"type"`
			Format string `json:"output_format"`
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			t.Fatal(err)
		}
		if item.Type == "image_generation_call" {
			formats = append(formats, item.Format)
		}
	}
	return formats
}

// items 把输出项写成 input 里的片段（各项之前带逗号）
func (reply *responsesImageAppReply) items() string {
	history := ""
	for _, item := range reply.Output {
		history += "," + string(item)
	}
	return history
}

// TestResponsesImageToolApp 带 image_generation 工具的请求：发往上游的请求体与同样设置的 /v1/images/generations 相同（NB3 与旧图片模型、Playground 与
// Build；旧图片模型因此也不带零宽随机后缀），NB3 的工具没有设置时与不带工具相同；要求的格式在本机转换；文本模型返回 400、不发上游
func TestResponsesImageToolApp(t *testing.T) {
	frames := imageV3GoldenFrames(t)
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	rows := [][]any{nb3AppRow([]int{21, 47, 49, 102}, nil), old, nb3AppTextRow(nil)}
	const images, responses = "/v1/images/generations", "/v1/responses"
	body := func(model, fields string) string {
		return `{"model":"` + model + `","input":"画一只猫"` + fields + `}`
	}
	tool := func(settings string) string {
		return `,"tools":[{"type":"image_generation"` + settings + `},{"type":"function","name":"save_memory"}],"tool_choice":{"type":"image_generation"}`
	}
	send := func(t *testing.T, frame, path, body string) (string, string) {
		t.Helper()
		service, upstream := nb3AppService(t, rows, frames[frame])
		recorder, _ := nb3AppPost(t, service, path, body)
		if sent := upstream.sent(); recorder.Code == http.StatusOK && len(sent) == 1 {
			return sent[0], recorder.Body.String()
		}
		t.Fatalf("%s：%d %s", body, recorder.Code, recorder.Body.String())
		return "", ""
	}
	sendBuild := func(t *testing.T, row []any, path, body string) string {
		t.Helper()
		upstream := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
		nb3AppPost(t, nb3BuildService(t, upstream, row), path, body)
		sent := upstream.sentBodies()
		if len(sent) != 1 {
			t.Fatalf("Build：上游 %d 次", len(sent))
		}
		return sent[0]
	}
	for _, test := range []struct {
		name, model, settings, frame string
		image                        []any // GenerationConfig 第 27 项
		formats                      []string
	}{
		{"透明 PNG", nb3AppID, `,"size":"1024x1024","background":"transparent","output_format":"png"`, "png", []any{"1:1", "1K", float64(2)}, []string{"png"}},
		{"JPEG 转 PNG", nb3AppID, `,"quality":"high","output_format":"png"`, "jpeg", []any{nil, "4K"}, []string{"png"}},
		{"分层 SVG", nb3AppID, `,"output_format":"svg"`, "svg", []any{nil, "2K", nil, float64(2)}, []string{"svg", "png"}},
		{"没有设置", nb3AppID, ``, "jpeg", []any{nil, "2K"}, []string{""}},
		{"旧图片模型没有设置", imageV3GoldenImage, ``, "jpeg", []any{nil, "1K"}, []string{""}},
		{"旧图片模型", imageV3GoldenImage, `,"size":"1024x1024","quality":"medium","background":"transparent"`, "jpeg", []any{"1:1", "2K"}, []string{""}},
	} {
		sent, response := send(t, test.frame, responses, body(test.model, tool(test.settings)))
		if _, config := nb3AppConfig(t, sent); len(config) < 27 || !reflect.DeepEqual(config[26], any(test.image)) {
			t.Fatalf("%s：GenerationConfig = %v，期望第 27 项 %v", test.name, config, test.image)
		}
		if formats := new(responsesImageAppReply).decode(t, response); !slices.Equal(formats, test.formats) {
			t.Fatalf("%s：output_format %q，期望 %q", test.name, formats, test.formats)
		}
		if same, _ := send(t, test.frame, images, openAIImagesAppBody(test.model, test.settings)); same != sent {
			t.Fatalf("%s：应与 /v1/images/generations 相同：\n%s\n%s", test.name, sent, same)
		}
		row := rows[0]
		if test.model == imageV3GoldenImage {
			row = rows[1]
		}
		build := sendBuild(t, row, responses, body(test.model, tool(test.settings)))
		if same := sendBuild(t, row, images, openAIImagesAppBody(test.model, test.settings)); same != build || !strings.Contains(build, "画一只猫") {
			t.Fatalf("%s 经 Build：应与 /v1/images/generations 相同：\n%s\n%s", test.name, build, same)
		}
	}
	with, _ := send(t, "jpeg", responses, body(nb3AppID, `,"tools":[{"type":"image_generation"}],"tool_choice":"required"`))
	if plain, _ := send(t, "jpeg", responses, body(nb3AppID, ``)); with != plain {
		t.Fatalf("没有设置的工具应与不带工具相同：\n%s\n%s", with, plain)
	}
	service, upstream := nb3AppService(t, rows, frames["text"])
	recorder, _ := nb3AppPost(t, service, responses, body(imageV3GoldenText, tool(``)))
	if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), `unsupported tool type \"image_generation\"`) || len(upstream.sent()) != 0 {
		t.Fatalf("文本模型：%d %s", recorder.Code, recorder.Body.String())
	}
}

// TestResponsesImageHistoryApp store:false 的客户端把上一轮 output 原样放回 input 改图：第二轮发往 Playground 与 Build 的模型消息里有上一张图片与它
// 前面的文字，NB3 带着上游第一轮给的签名、写一行 INFO；旧图片模型没有签名、没有说明。只写图片 id（写在要求之后）时发出同一张图片。文本模型照旧跳过，请求体
// 与没有这一项时相同
func TestResponsesImageHistoryApp(t *testing.T) {
	image := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "png"))
	padding := strings.Repeat(",null", 11)
	frame := `[[[[[[null,"这是图片",null` + padding + `,"sig-text"],[null,null,["image/png","` + image + `"]` + padding + `,"sig-image"]],"model"]]]]`
	stream := autoGoldenStream(frame, autoGoldenStop)
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	nb3 := nb3AppRow([]int{21, 47, 49, 102}, nil)
	rows := [][]any{nb3, old, nb3AppTextRow(nil)}
	const draw, edit = `{"role":"user","content":"画一只猫"}`, `{"role":"user","content":"背景换成蓝天"}`
	body := func(model, items, fields string) string {
		return `{"model":"` + model + `","input":[` + items + `]` + fields + `}`
	}
	post := func(t *testing.T, handler http.Handler, body string) string {
		t.Helper()
		recorder, _ := postFallbackTo(t, handler, &accessLogCapture{}, "/v1/responses", body)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%d %s", recorder.Code, recorder.Body.String())
		}
		return recorder.Body.String()
	}
	newHandler := func(service *trackedService) http.Handler {
		return api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: &accessLogCapture{}})
	}
	for _, test := range []struct {
		model string
		turn  []string
		note  string // 空为没有签名的说明
	}{
		{nb3AppID, []string{"这是图片+sig-text", "image/png+sig-image"}, imageSignatureAppRestored},
		{imageV3GoldenImage, []string{"这是图片+", "image/png+"}, ""},
	} {
		service, upstream := nb3AppService(t, rows, stream, stream)
		handler := newHandler(service)
		var reply responsesImageAppReply
		reply.decode(t, post(t, handler, body(test.model, draw, `,"store":false`)))
		post(t, handler, body(test.model, draw+reply.items()+","+edit, `,"store":false`))
		if got, _ := imageSignatureAppTurn(t, upstream.sent()[1]); !slices.Equal(got, test.turn) {
			t.Fatalf("%s 第二轮的模型消息 %q，期望 %q", test.model, got, test.turn)
		}
		if progressLogged(service, "思考签名") != (test.note != "") || test.note != "" && progressCountAll(service, test.note) != 1 {
			t.Fatalf("%s 的说明：%v", test.model, serviceLogMessages(service.requests))
		}
	}

	// 只写图片 id，写在要求之后：图片排到要求之前，带着保存时的签名
	service, upstream := nb3AppService(t, rows, stream, stream)
	handler := newHandler(service)
	var reply responsesImageAppReply
	reply.decode(t, post(t, handler, body(nb3AppID, draw, ``)))
	post(t, handler, body(nb3AppID, edit+`,{"type":"image_generation_call","id":"ig_`+reply.ID+`_0"}`, ``))
	root, _ := nb3AppConfig(t, upstream.sent()[1])
	contents, _ := json.Marshal(root[1])
	want := `[[[[null,null,["image/png","` + image + `"]` + padding + `,"sig-image"]],"model"],[[[null,"背景换成蓝天"]],"user"]]`
	if string(contents) != want || progressLogged(service, "思考签名") || progressLogged(service, "image_generation_call") {
		t.Fatalf("只写 id：\n%s\n期望\n%s\n日志 %v", contents, want, serviceLogMessages(service.requests))
	}

	// 文本模型：跳过，与没有这一项时相同
	service, upstream = nb3AppService(t, rows, autoGoldenStream(autoGoldenText, autoGoldenStop), autoGoldenStream(autoGoldenText, autoGoldenStop))
	handler = newHandler(service)
	post(t, handler, body(imageV3GoldenText, draw+`,{"type":"image_generation_call","id":"ig_1","result":"`+image+`"},`+edit, ``))
	post(t, handler, body(imageV3GoldenText, draw+`,`+edit, ``))
	// 文本模型的提示词末尾带零宽随机串，去掉再比
	plain := strings.NewReplacer("\u200b", "", "\u200c", "")
	if sent := upstream.sent(); len(sent) != 2 || plain.Replace(sent[0]) != plain.Replace(sent[1]) {
		t.Fatalf("文本模型应与没有这一项时相同：%v", sent)
	}

	// Build：签名写在 inlineData 与 text 所在的 part 上
	reopen := buildStreamOf([]string{"好的"}, "STOP", "", false)
	part, _ := json.Marshal(`"parts":[{"text":"好的"}]`)
	drawn, _ := json.Marshal(`"parts":[{"text":"这是图片","thoughtSignature":"sig-text"},{"inlineData":{"mimeType":"image/png","data":"` + image + `"},"thoughtSignature":"sig-image"}]`)
	build := strings.Replace(reopen, strings.Trim(string(part), `"`), strings.Trim(string(drawn), `"`), 1)
	buildUpstream := &longRuntimeUpstream{streams: []string{build, reopen}}
	service = nb3BuildService(t, buildUpstream, nb3)
	// 历史里的图片原样内联（Build 通道不上传 Drive）
	service.service = imageV3GoldenClient{service.service.(*aistudio.Client)}
	handler = newHandler(service)
	reply = responsesImageAppReply{}
	reply.decode(t, post(t, handler, body(nb3AppID, draw, `,"store":false`)))
	post(t, handler, body(nb3AppID, draw+reply.items()+","+edit, `,"store":false`))
	sent := buildUpstream.sentBodies()
	if len(sent) != 2 || strings.Count(sent[1], `\"thoughtSignature\":\"sig-text\"`) != 1 || strings.Count(sent[1], `\"thoughtSignature\":\"sig-image\"`) != 1 ||
		strings.Count(sent[1], image) != 1 {
		t.Fatalf("Build 第二轮应带图片与两个签名：%d 次 %s", len(sent), sent[len(sent)-1])
	}
}
