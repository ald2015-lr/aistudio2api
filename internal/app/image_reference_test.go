package app

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// imageReferenceAppParts 把 GenerateContent 请求体（根数组下标 1 为 contents）或 CountTokens 请求体（根数组下标 2 为内嵌的 GenerateContent 请求，
// 其下标 1 为 contents）里第一条消息的 part 写成便于比较的文本：内联为 inline:类型:Base64，文字为 text:内容
func imageReferenceAppParts(t *testing.T, body string, count bool) []string {
	t.Helper()
	var root []any
	if err := json.Unmarshal([]byte(body), &root); err != nil || len(root) < 3 {
		t.Fatalf("请求体解不开：%s", body)
	}
	if count {
		root, _ = root[2].([]any)
	}
	if len(root) < 2 {
		t.Fatalf("请求体解不开：%s", body)
	}
	contents, _ := root[1].([]any)
	if len(contents) != 1 {
		t.Fatalf("应只有一条消息：%s", body)
	}
	content, _ := contents[0].([]any)
	parts, _ := content[0].([]any)
	var described []string
	for _, raw := range parts {
		part, _ := raw.([]any)
		switch {
		case len(part) > 2 && part[2] != nil:
			blob, _ := part[2].([]any)
			mime, _ := blob[0].(string)
			data, _ := blob[1].(string)
			described = append(described, "inline:"+mime+":"+data)
		case len(part) > 1:
			text, _ := part[1].(string)
			described = append(described, "text:"+text)
		default:
			t.Fatalf("认不出的 part：%v", part)
		}
	}
	return described
}

// TestNB3ImageReferenceApp 服务层：NB3 的 Gemini 原生请求在参考图后紧跟英文说明，发往上游的 GenerateContent 请求体里依次为 图片、说明、图片、
// 说明、文字，countTokens 发往上游的 CountTokens 请求体里的内容与之相同；请求日志没有“已忽略”。旧图片模型 I 写同样的值时上游请求体里没有说明，
// 请求日志写一行“已忽略”
func TestNB3ImageReferenceApp(t *testing.T) {
	stream := autoGoldenStream(autoGoldenText, autoGoldenStop)
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	transport := &imageV3GoldenTransport{catalog: catalogTestRaw(t, nb3AppRow([]int{21, 47, 49, 102}, nil), old)}
	upstream := &autoToolsGoldenUpstream{streams: []string{stream, stream}}
	service := imageV3GoldenService(t, upstream, transport)
	base := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "png"))
	mask := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "jpeg"))
	body := `{"contents":[{"role":"user","parts":[` +
		`{"inlineData":{"mimeType":"image/png","data":"` + base + `"},"imageMetadata":{"referenceType":"BASE_IMAGE"}},` +
		`{"inlineData":{"mimeType":"image/jpeg","data":"` + mask + `"},"image_metadata":{"reference_type":"mask"}},` +
		`{"text":"把白色区域改成蓝天"}]}]}`
	const (
		baseText = "The previous image is the base image to edit."
		maskText = "The previous image is an edit mask for the base image: white pixels mark the area to edit and black pixels mark the area to keep. " +
			"Apply the following edit only inside the white area and keep everything else unchanged."
		ignored = "imageMetadata.referenceType 只对 Nano Banana 3 这类图片模型生效"
	)
	want := []string{"inline:image/png:" + base, "text:" + baseText, "inline:image/jpeg:" + mask, "text:" + maskText, "text:把白色区域改成蓝天"}

	recorder, _ := nb3AppPost(t, service, "/v1beta/models/"+nb3AppID+":generateContent", body)
	sent := upstream.sent()
	if recorder.Code != http.StatusOK || len(sent) != 1 {
		t.Fatalf("NB3：状态 %d，上游 %d 次：%s", recorder.Code, len(sent), recorder.Body.String())
	}
	if got := imageReferenceAppParts(t, sent[0], false); !slices.Equal(got, want) {
		t.Fatalf("NB3 发往上游的内容 %q\n期望 %q", got, want)
	}
	if progressLogged(service, ignored) {
		t.Fatalf("NB3 不应写“已忽略”：%v", serviceLogMessages(service.requests))
	}

	if recorder, _ := nb3AppPost(t, service, "/v1beta/models/"+nb3AppID+":countTokens", body); recorder.Code != http.StatusOK {
		t.Fatalf("NB3 countTokens：%d %s", recorder.Code, recorder.Body.String())
	}
	counted := ""
	for _, call := range transport.sent() {
		if rest, ok := strings.CutPrefix(call, "CountTokens "); ok {
			counted = rest
		}
	}
	if counted == "" {
		t.Fatalf("没有发出 CountTokens：%q", transport.sent())
	}
	if got := imageReferenceAppParts(t, counted, true); !slices.Equal(got, want) {
		t.Fatalf("NB3 countTokens 计数的内容 %q\n期望与生成相同 %q", got, want)
	}

	recorder, _ = nb3AppPost(t, service, "/v1beta/models/"+imageV3GoldenImage+":generateContent", strings.ReplaceAll(body, "把白色区域", "旧模型：把白色区域"))
	sent = upstream.sent()
	if recorder.Code != http.StatusOK || len(sent) != 2 {
		t.Fatalf("旧图片模型：状态 %d，上游 %d 次：%s", recorder.Code, len(sent), recorder.Body.String())
	}
	if strings.Contains(sent[1], "The previous image") || !strings.Contains(sent[1], mask) {
		t.Fatalf("旧图片模型的上游请求体不应有说明：%s", sent[1])
	}
	if !progressLogged(service, ignored+"（"+imageV3GoldenImage+" 不在范围内），已忽略") {
		t.Fatalf("旧图片模型应写一行“已忽略”：%v", serviceLogMessages(service.requests))
	}
}

// TestNB3ImageReferenceTurnApp 一轮里参考图角色的张数（完整 HTTP 到假上游）：底图或遮罩多于一张、有遮罩另有两张图片又没标底图时，生成（流式与非流式）、
// countTokens 与 Interactions 在 Playground 与 Build 上都返回 400、不发上游；只标了底图的照发、说明照插，请求日志只有一行说明；要求放大、分层 SVG 时不核对
// （分层 SVG 的历史里张数不对也照发最后一轮），Playground 上去掉角色与遮罩（见 image_task_test.go），Build 上照发
func TestNB3ImageReferenceTurnApp(t *testing.T) {
	const (
		interactions = "/v1beta/interactions"
		baseText     = "The previous image is the base image to edit."
		geminiNote   = "imageMetadata.referenceType 有一轮只标了底图、没有标遮罩：官方说明这样返回 400，本服务只用一句文字说明底图，照原样发送"
		blockNote    = "annotations.reference_type 有一轮只标了底图、没有标遮罩：官方说明这样返回 400，本服务只用一句文字说明底图，照原样发送"
	)
	generate := "/v1beta/models/" + nb3AppID + ":generateContent"
	row := nb3AppRow([]int{21, 47, 49, 102}, nil)
	picture := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "png"))
	// 角色为 b（底图）、m（遮罩）、.（没标）
	gemini := func(roles, config string) string {
		var parts []string
		for _, role := range roles {
			part := `{"inlineData":{"mimeType":"image/png","data":"` + picture + `"}`
			if kind := map[rune]string{'b': "BASE_IMAGE", 'm': "MASK"}[role]; kind != "" {
				part += `,"imageMetadata":{"referenceType":"` + kind + `"}`
			}
			parts = append(parts, part+`}`)
		}
		return `{"contents":[{"role":"user","parts":[` + strings.Join(parts, ",") + `,{"text":"换成蓝天"}]}]` + config + `}`
	}
	blocks := func(roles string) string {
		var input []string
		for _, role := range roles {
			input = append(input, interactionImageAppImage(picture, map[rune]string{'b': "base_image", 'm': "mask"}[role]))
		}
		return `{"model":"` + nb3AppID + `","input":[` + strings.Join(input, ",") + `,{"type":"text","text":"换成蓝天"}]}`
	}
	// post 经一个通道发一次，返回状态、响应、上游收到的请求体与服务
	post := func(build bool, path, body string) (int, string, []string, *trackedService) {
		t.Helper()
		if !build {
			service, upstream := nb3AppService(t, [][]any{row}, autoGoldenStream(autoGoldenText, autoGoldenStop))
			recorder, _ := nb3AppPost(t, service, path, body)
			return recorder.Code, recorder.Body.String(), upstream.sent(), service
		}
		upstream := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
		service := nb3BuildService(t, upstream, row)
		service.service = imageV3GoldenClient{service.service.(*aistudio.Client)}
		recorder, _ := nb3AppPost(t, service, path, body)
		return recorder.Code, recorder.Body.String(), upstream.sentBodies(), service
	}
	twice := func(kind string) string {
		return ": only one " + kind + " is allowed per turn, and "
	}
	const untagged = ": when a turn has a mask and two or more other images, one of those images must be marked as base_image"
	for _, build := range []bool{false, true} {
		for _, test := range []struct{ name, path, body, want string }{
			{"两张底图", generate, gemini("bmb", ""), "contents[0].parts[2].imageMetadata" + twice("base_image") + "contents[0].parts[0] is already marked as base_image"},
			{"流式两张遮罩", strings.Replace(generate, ":generateContent", ":streamGenerateContent?alt=sse", 1), gemini("bmm", ""),
				"contents[0].parts[2].imageMetadata" + twice("mask") + "contents[0].parts[1] is already marked as mask"},
			{"没标底图", generate, gemini("..m", ""), "contents[0].parts[2].imageMetadata" + untagged},
			{"计数", strings.Replace(generate, ":generateContent", ":countTokens", 1), gemini("m..", ""), "contents[0].parts[0].imageMetadata" + untagged},
			{"Interactions 两张遮罩", interactions, blocks("mm"), "input[1].annotations" + twice("mask") + "input[0] is already marked as mask"},
			{"Interactions 没标底图", interactions, blocks(".m."), "input[1].annotations" + untagged},
		} {
			status, response, sent, service := post(build, test.path, test.body)
			if want := `{"error":{"code":400,"message":"` + test.want + `","status":"INVALID_ARGUMENT"}}`; status != http.StatusBadRequest || strings.TrimSpace(response) != want || len(sent) != 0 ||
				progressLogged(service, "只标了底图") {
				t.Fatalf("%s（Build %v）：%d %s，上游 %d 次\n期望 %s", test.name, build, status, response, len(sent), want)
			}
		}
		for _, test := range []struct{ name, path, body, note string }{
			{"只标了底图", generate, gemini("b", ""), geminiNote},
			{"Interactions 只标了底图", interactions, blocks("b"), blockNote},
			{"底图与遮罩另有两张", generate, gemini("bm..", ""), ""},
			{"Interactions 遮罩与一张图片", interactions, blocks(".m"), ""},
		} {
			status, response, sent, service := post(build, test.path, test.body)
			if status != http.StatusOK || len(sent) != 1 {
				t.Fatalf("%s（Build %v）：%d %s，上游 %d 次", test.name, build, status, response, len(sent))
			}
			if count := strings.Count(sent[0], baseText); count != strings.Count(strings.ToLower(test.body), `"base_image"`) || !strings.Contains(sent[0], "换成蓝天") {
				t.Fatalf("%s（Build %v）：发往上游的底图说明 %d 段：%s", test.name, build, count, sent[0])
			}
			var notes []string
			for _, message := range serviceLogMessages(service.requests) {
				if strings.Contains(message, "只标了底图") {
					notes = append(notes, message)
				}
			}
			if test.note == "" && len(notes) != 0 || test.note != "" && (len(notes) != 1 || !strings.Contains(notes[0], test.note)) {
				t.Fatalf("%s（Build %v）：说明 %q，期望 %q", test.name, build, notes, test.note)
			}
		}
		for _, task := range []string{"upscale", "svg_layering"} {
			status, response, sent, service := post(build, generate, gemini("bbmm", `,"generationConfig":{"imageConfig":{"task":"`+task+`"}}`))
			dropped := progressLogged(service, "图片任务 "+task+" 不收参考图角色（官方说明），4 个角色的说明未发送，其中 2 张遮罩图片一并未发送")
			if status != http.StatusOK || len(sent) != 1 || strings.Contains(sent[0], baseText) != build || dropped == build || progressLogged(service, "只标了底图") {
				t.Fatalf("%s（Build %v）：%d %s，上游 %q，说明 %q", task, build, status, response, sent, serviceLogMessages(service.requests))
			}
		}
		history := strings.Replace(gemini("bb", `,"generationConfig":{"imageConfig":{"task":"SVG_LAYERING"}}`), `]}],"generationConfig"`,
			`]},{"role":"model","parts":[{"text":"好的"}]},{"role":"user","parts":[{"text":"分层"}]}],"generationConfig"`, 1)
		status, response, sent, service := post(build, generate, history)
		if status != http.StatusOK || len(sent) != 1 || strings.Contains(sent[0], baseText) != build || !strings.Contains(sent[0], "分层") || progressLogged(service, "参考图角色") {
			t.Fatalf("分层 SVG 的历史（Build %v）：%d %s，上游 %q，说明 %q", build, status, response, sent, serviceLogMessages(service.requests))
		}
	}
}
