package app

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 图片模型的思考签名（api/image_signature.go）在服务层的测试：经完整的 HTTP → api → app → aistudio → 假上游，核对第二轮发往上游的请求体

// 请求日志里的说明（与 api 的原文相同）
const (
	imageSignatureAppRestored = "已给模型历史里的图片还原本服务登记的思考签名 | 还原的图片=1 | 还原的图片前文字=1"
	imageSignatureAppMissing  = "模型历史里有图片或图片前的文字没有带回思考签名，本服务也还原不到，照原样发送（官方说明多轮改图要带回签名，上游可能因此拒绝） | " +
		"没有登记的图片=1（不是这个模型经本服务生成的、图片内容变了、服务重启过，或登记已淘汰）"
)

// imageSignatureAppTurn 从 Playground 的 GenerateContent 请求体里取出模型那一轮（三轮对话的第二轮）的 part，签名（part[14]）取出来单独返回；
// 第二个返回值为去掉签名之后的整个请求体
func imageSignatureAppTurn(t *testing.T, body string) ([]string, []any) {
	t.Helper()
	root, _ := nb3AppConfig(t, body)
	contents, _ := root[1].([]any)
	if len(contents) != 3 {
		t.Fatalf("历史应为三轮：%s", body)
	}
	content, _ := contents[1].([]any)
	parts, _ := content[0].([]any)
	if content[1] != "model" {
		t.Fatalf("第二轮应为模型消息：%s", body)
	}
	var described []string
	for index, raw := range parts {
		part, _ := raw.([]any)
		signature := ""
		if len(part) > 14 {
			signature, _ = part[14].(string)
			part = part[:14]
			for len(part) > 0 && part[len(part)-1] == nil {
				part = part[:len(part)-1]
			}
			parts[index] = part
		}
		kind := "?"
		switch {
		case len(part) == 2:
			kind, _ = part[1].(string)
		case len(part) == 3:
			blob, _ := part[2].([]any)
			kind, _ = blob[0].(string)
		}
		described = append(described, strings.TrimSpace(kind)+"+"+signature)
	}
	return described, root
}

// TestNB3ImageSignatureApp 多轮改图的第二轮：Chat 只带回图片与文字时，发往 Playground 的图片与它前面的文字带着上游第一轮给出的签名，请求日志一行
// INFO；同一个请求在服务重启后（登记没有了）照原样发送，去掉签名后请求体与还原时相同，请求日志一行 WARN；Interactions 把步骤原样带回时重启后也有签名。
// Build 通道同样带签名。旧图片模型的请求体没有签名、没有说明
func TestNB3ImageSignatureApp(t *testing.T) {
	image := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "png"))
	padding := strings.Repeat(",null", 11)
	frame := `[[[[[[null,"这是图片",null` + padding + `,"sig-text"],[null,null,["image/png","` + image + `"]` + padding + `,"sig-image"]],"model"]]]]`
	stream := autoGoldenStream(frame, autoGoldenStop)
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	rows := [][]any{nb3AppRow([]int{21, 47, 49, 102}, nil), old}
	post := func(t *testing.T, handler http.Handler, path string, body string) string {
		t.Helper()
		recorder, _ := postFallbackTo(t, handler, &accessLogCapture{}, path, body)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s：%d %s", path, recorder.Code, recorder.Body.String())
		}
		return recorder.Body.String()
	}
	newHandler := func(service *trackedService) http.Handler {
		return api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: &accessLogCapture{}})
	}
	chat := func(model string, history string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":"画一只猫"}` + history + `]}`
	}
	// chatHistory 把 Chat 的回复作为 assistant 消息带回，再加一条用户消息
	chatHistory := func(t *testing.T, response string) string {
		t.Helper()
		var reply struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(response), &reply); err != nil || len(reply.Choices) != 1 || !strings.Contains(reply.Choices[0].Message.Content, image) {
			t.Fatalf("Chat 回复里应有图片：%v %s", err, response)
		}
		content, _ := json.Marshal(reply.Choices[0].Message.Content)
		return `,{"role":"assistant","content":` + string(content) + `},{"role":"user","content":"背景换成蓝天"}`
	}
	signed := []string{"这是图片+sig-text", "image/png+sig-image"}
	unsigned := []string{"这是图片+", "image/png+"}

	service, upstream := nb3AppService(t, rows, stream, stream, stream)
	handler := newHandler(service)
	first := post(t, handler, "/v1/chat/completions", chat(nb3AppID, ""))
	second := chat(nb3AppID, chatHistory(t, first))
	post(t, handler, "/v1/chat/completions", second)
	got, restored := imageSignatureAppTurn(t, upstream.sent()[1])
	if !slices.Equal(got, signed) || progressCountAll(service, imageSignatureAppRestored) != 1 || progressLogged(service, "没有带回思考签名") {
		t.Fatalf("第二轮的模型消息 %q，期望 %q，日志 %v", got, signed, serviceLogMessages(service.requests))
	}
	// 新的处理器：登记没有了，与服务重启相同
	post(t, newHandler(service), "/v1/chat/completions", second)
	got, plain := imageSignatureAppTurn(t, upstream.sent()[2])
	if !slices.Equal(got, unsigned) || progressCountAll(service, imageSignatureAppMissing) != 1 || progressCountAll(service, imageSignatureAppRestored) != 1 {
		t.Fatalf("重启后的模型消息 %q，期望 %q，日志 %v", got, unsigned, serviceLogMessages(service.requests))
	}
	if strings.Contains(upstream.sent()[2], "skip_thought_signature_validator") || !reflect.DeepEqual(plain, restored) {
		t.Fatalf("还原不到时除签名外应与还原时相同：\n%v\n%v", plain, restored)
	}

	// Interactions：把步骤原样带回，重启后也有签名、没有说明
	service, upstream = nb3AppService(t, rows, stream, stream)
	interaction := func(history string) string {
		return `{"model":"` + nb3AppID + `","store":false,"input":[{"type":"user_input","content":[{"type":"text","text":"画一只猫"}]}` + history + `]}`
	}
	var reply struct {
		Steps []json.RawMessage `json:"steps"`
	}
	if err := json.Unmarshal([]byte(post(t, newHandler(service), "/v1beta/interactions", interaction(""))), &reply); err != nil || len(reply.Steps) != 4 {
		t.Fatalf("Interactions 应有 4 个步骤：%v %d", err, len(reply.Steps))
	}
	history := ""
	for _, step := range reply.Steps {
		history += "," + string(step)
	}
	post(t, newHandler(service), "/v1beta/interactions", interaction(history+`,{"type":"user_input","content":[{"type":"text","text":"背景换成蓝天"}]}`))
	if got, _ := imageSignatureAppTurn(t, upstream.sent()[1]); !slices.Equal(got, signed) || progressLogged(service, "思考签名") {
		t.Fatalf("Interactions 第二轮的模型消息 %q，期望 %q，日志 %v", got, signed, serviceLogMessages(service.requests))
	}

	// 旧图片模型：没有签名、没有说明
	service, upstream = nb3AppService(t, rows, stream, stream)
	handler = newHandler(service)
	first = post(t, handler, "/v1/chat/completions", chat(imageV3GoldenImage, ""))
	post(t, handler, "/v1/chat/completions", chat(imageV3GoldenImage, chatHistory(t, first)))
	if got, _ := imageSignatureAppTurn(t, upstream.sent()[1]); !slices.Equal(got, unsigned) || progressLogged(service, "思考签名") {
		t.Fatalf("旧图片模型第二轮的模型消息 %q，期望 %q，日志 %v", got, unsigned, serviceLogMessages(service.requests))
	}

	// Build：thoughtSignature 写在 inlineData 与 text 所在的 part 上
	reopen := buildStreamOf([]string{"好的"}, "STOP", "", false)
	part, _ := json.Marshal(`"parts":[{"text":"好的"}]`)
	drawn, _ := json.Marshal(`"parts":[{"text":"这是图片","thoughtSignature":"sig-text"},{"inlineData":{"mimeType":"image/png","data":"` + image + `"},"thoughtSignature":"sig-image"}]`)
	build := strings.Replace(reopen, strings.Trim(string(part), `"`), strings.Trim(string(drawn), `"`), 1)
	if build == reopen {
		t.Fatalf("测试前提：没有换上图片：%s", reopen)
	}
	buildUpstream := &longRuntimeUpstream{streams: []string{build, reopen}}
	service = nb3BuildService(t, buildUpstream, nb3AppRow([]int{21, 47, 49, 102}, nil))
	// 历史里的图片原样内联（Build 通道不上传 Drive）
	service.service = imageV3GoldenClient{service.service.(*aistudio.Client)}
	handler = newHandler(service)
	first = post(t, handler, "/v1/chat/completions", chat(nb3AppID, ""))
	post(t, handler, "/v1/chat/completions", chat(nb3AppID, chatHistory(t, first)))
	sent := buildUpstream.sentBodies()
	if len(sent) != 2 || strings.Count(sent[1], `\"thoughtSignature\":\"sig-text\"`) != 1 || strings.Count(sent[1], `\"thoughtSignature\":\"sig-image\"`) != 1 {
		t.Fatalf("Build 第二轮应带两个签名：%d 次 %s", len(sent), sent[len(sent)-1])
	}
}

// TestMissingThoughtSignatureAdviceDocumented 缺少思考签名的那行说明不只归到函数调用上，docs/logging.md 的示例与代码一致
func TestMissingThoughtSignatureAdviceDocumented(t *testing.T) {
	advice := finishReasonAdvice("missing_thought_signature")
	for _, fragment := range []string{"函数调用", "图片模型生成的图片与图片前的文字", "extra_content.google.thought_signature", "thought 步骤", "还原本进程登记的签名"} {
		if !strings.Contains(advice, fragment) {
			t.Errorf("说明里没有 %q：%s", fragment, advice)
		}
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "WARN  account@example.com  "+advice+"\n") {
		t.Errorf("docs/logging.md 的示例与代码不一致：%s", advice)
	}
}
