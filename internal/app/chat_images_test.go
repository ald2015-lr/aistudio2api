package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// OpenAI Chat 回复的 images 字段（api 的 chat_images.go）在服务层的测试：经完整的 HTTP → api → app → aistudio → 假上游

// chatImagesAppField 为响应里的 images：非流式在 message 里（后面还有其他键），流式自己占一块
var (
	chatImagesAppField = regexp.MustCompile(`"images":(\[[^\]]*\]),`)
	chatImagesAppChunk = regexp.MustCompile(`data: \{[^\n]*"delta":\{"images":(\[[^\]]*\])\}[^\n]*\}\n\n`)
	chatImagesAppURL   = regexp.MustCompile(`!\[media\]\(([^)]+)\)`)
)

// TestNB3ChatImagesApp Chat 请求写了 "modalities":["image","text"]：NB3 与旧图片模型经 Playground 与 Build、流式与非流式，回复里多 images，地址与正文里的
// Markdown 图片一一相同（分层 SVG 为两张，要求了输出格式时为转换后的图片），去掉它后响应与没写时逐字节相同；上游请求体不变。文本模型的响应不变
func TestNB3ChatImagesApp(t *testing.T) {
	old := imageV3GoldenRow(imageToolsOldImage, []int{12, 21, 47, 49, 54}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	rows := [][]any{nb3AppRow([]int{12, 21, 47, 49, 54, 102}, nil), old, nb3AppTextRow(nil)}
	frames := imageV3GoldenFrames(t)
	picture := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "jpeg"))
	chunk, _ := json.Marshal(`{"candidates":[{"content":{"role":"model","parts":[{"text":"画好了"},{"inlineData":{"mimeType":"image/jpeg","data":"` + picture +
		`"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":1120,"totalTokenCount":1132}}`)
	build := `[[[` + string(chunk) + `]]]`
	for _, test := range []struct {
		name, model, fields, frame string
		// want 为 images 里各张图片的类型；没有时响应应与没写 modalities 时相同
		want []string
	}{
		{"NB3", nb3AppID, ``, frames["png"], []string{"image/png"}},
		{"NB3 分层 SVG", nb3AppID, `,"image_config":{"task":"svg_layering"}`, frames["svg"], []string{"image/svg+xml", "image/png"}},
		{"NB3 要 PNG", nb3AppID, `,"image_config":{"output_format":"png"}`, frames["jpeg"], []string{"image/png"}},
		{"NB3 图片后缀", nb3AppID + "-4k-16x9", ``, frames["jpeg"], []string{"image/jpeg"}},
		{"旧图片模型", imageToolsOldImage, ``, frames["png"], []string{"image/png"}},
		{"文本模型", imageV3GoldenText, ``, frames["png"], nil},
		{"NB3 经 Build", nb3AppID, ``, "", []string{"image/jpeg"}},
		{"NB3 经 Build 要 PNG", nb3AppID, `,"image_config":{"output_format":"png"}`, "", []string{"image/png"}},
		{"旧图片模型经 Build", imageToolsOldImage, ``, "", []string{"image/jpeg"}},
	} {
		for _, stream := range []bool{false, true} {
			name := fmt.Sprintf("%s/流式=%v", test.name, stream)
			send := func(modalities string) (string, string) {
				t.Helper()
				body := fmt.Sprintf(`{"model":%q,"stream":%v,"messages":[{"role":"user","content":"画一只猫"}]%s%s}`, test.model, stream, test.fields, modalities)
				var service *trackedService
				var bodies func() []string
				if test.frame == "" {
					upstream := &longRuntimeUpstream{streams: []string{build}}
					service = nb3BuildService(t, upstream, rows...)
					service.service = imageV3GoldenClient{service.service.(*aistudio.Client)}
					service.pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelBuild})
					bodies = upstream.sentBodies
				} else {
					playground, upstream := nb3AppService(t, rows, test.frame)
					service, bodies = playground, upstream.sent
				}
				recorder, _ := nb3AppPost(t, service, "/v1/chat/completions", body)
				sent := bodies()
				if recorder.Code != http.StatusOK || len(sent) != 1 {
					t.Fatalf("%s：状态 %d，上游 %d 次：%s", name, recorder.Code, len(sent), recorder.Body.String())
				}
				return imageSourcesVolatile.ReplaceAllString(recorder.Body.String(), "<V>"), autoGoldenNoncePattern.ReplaceAllString(sent[0], "<nonce>")
			}
			plain, plainSent := send("")
			got, sent := send(`,"modalities":["image","text"]`)
			if sent != plainSent {
				t.Errorf("%s：上游请求体\n%s\n没写时\n%s", name, sent, plainSent)
			}
			pattern := chatImagesAppField
			if stream {
				pattern = chatImagesAppChunk
			}
			var items []map[string]any
			for _, match := range pattern.FindAllStringSubmatch(got, -1) {
				var part []map[string]any
				if err := json.Unmarshal([]byte(match[1]), &part); err != nil || stream && len(part) != 1 {
					t.Fatalf("%s：images %s：%v", name, match[1], err)
				}
				items = append(items, part...)
			}
			if rest := pattern.ReplaceAllString(got, ""); rest != plain {
				t.Errorf("%s：去掉 images 后\n%s\n没写时\n%s", name, rest, plain)
			}
			markdown := chatImagesAppURL.FindAllStringSubmatch(plain, -1)
			if len(items) != len(test.want) || test.want != nil && len(markdown) != len(test.want) || test.want == nil && len(markdown) == 0 {
				t.Fatalf("%s：images %d 张、正文 %d 张，期望 %d 张：%s", name, len(items), len(markdown), len(test.want), got)
			}
			for index, item := range items {
				url, _ := item["image_url"].(map[string]any)["url"].(string)
				if item["type"] != "image_url" || item["index"] != float64(index) || url != markdown[index][1] || !strings.HasPrefix(url, "data:"+test.want[index]+";base64,") {
					t.Errorf("%s：第 %d 张 %v，正文里为 %s", name, index, item, markdown[index][1])
				}
			}
		}
	}
}

// TestChatImagesBuildOnlyApp 只在 Build 目录里的图片模型（目录行没有能力码）写了 modalities 时同样多 images，流式与非流式；只在 Build 目录里的文本模型给了
// 图片（代码执行画的）时响应照旧。上游请求体都不变
func TestChatImagesBuildOnlyApp(t *testing.T) {
	const old, text = "gemini-3.1-flash-image", "gemini-4-argon"
	for _, test := range []struct {
		model string
		want  int
	}{{nb3AppID, 1}, {old, 1}, {text, 0}} {
		for _, stream := range []bool{false, true} {
			send := func(modalities string) (string, string) {
				t.Helper()
				upstream := &longRuntimeUpstream{streams: []string{imageResultBuildStream(t, imageV3GoldenPicture(t, "jpeg"), "STOP")}}
				service := buildOnlyImageService(t, upstream, nb3AppID, old, text)
				recorder, _ := nb3AppPost(t, service, "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"stream":%v,"messages":[{"role":"user","content":"画一只猫"}]%s}`, test.model, stream, modalities))
				sent := upstream.sentBodies()
				if recorder.Code != http.StatusOK || len(sent) != 1 {
					t.Fatalf("%s 流式=%v：状态 %d，上游 %d 次：%s", test.model, stream, recorder.Code, len(sent), recorder.Body.String())
				}
				return imageSourcesVolatile.ReplaceAllString(recorder.Body.String(), "<V>"), autoGoldenNoncePattern.ReplaceAllString(sent[0], "<nonce>")
			}
			pattern := chatImagesAppField
			if stream {
				pattern = chatImagesAppChunk
			}
			plain, plainSent := send("")
			got, sent := send(`,"modalities":["image","text"]`)
			if sent != plainSent || len(chatImagesAppURL.FindAllString(plain, -1)) != 1 || len(pattern.FindAllString(got, -1)) != test.want || pattern.ReplaceAllString(got, "") != plain {
				t.Errorf("%s 流式=%v：上游请求体相同 %v\n%.600s\n没写时\n%.600s", test.model, stream, sent == plainSent, got, plain)
			}
		}
	}
}
