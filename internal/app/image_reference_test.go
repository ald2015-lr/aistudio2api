package app

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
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
