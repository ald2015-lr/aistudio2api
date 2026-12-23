package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// OpenAI Chat 回复的 images 字段（chat_images.go）：请求的 modalities 含 image 时另外输出，没写时响应逐字节照旧

// chatImagesService 按 events 回复，并记下发给生成服务的请求
type chatImagesService struct {
	recordingService
	events []aistudio.Event
}

func (service *chatImagesService) Generate(_ context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	copied := request
	service.last = &copied
	events := make(chan aistudio.Event, len(service.events))
	for _, event := range service.events {
		events <- event
	}
	close(events)
	return events, nil
}

// chatImagesVolatile 为响应里每次不同的值：响应 ID 与时间
var chatImagesVolatile = regexp.MustCompile(`"id":"chatcmpl_[^"]*"|"created":\d+`)

// chatImagesSend 发一次 Chat 请求（fields 为多带的字段，含开头的逗号），返回去掉 ID 与时间的响应原文与发给生成服务的请求
func chatImagesSend(t *testing.T, handler http.Handler, service *chatImagesService, model string, stream bool, fields string) (string, aistudio.GenerateRequest) {
	t.Helper()
	service.last = nil
	body := fmt.Sprintf(`{"model":%q,"stream":%v,"messages":[{"role":"user","content":"draw"}]%s}`, model, stream, fields)
	recorder := postJSON(t, handler, "/v1/chat/completions", body, nil)
	if recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("%s：状态 %d，响应 %s", body, recorder.Code, recorder.Body.String())
	}
	service.last.ID = ""
	return chatImagesVolatile.ReplaceAllString(recorder.Body.String(), "<V>"), *service.last
}

// chatImagesReply 返回一次图文混排的回复：思考、文字、PNG、文字、代码、SVG、视频、只有地址的图片，以及用量与结束；urls 为其中三张图片的地址
func chatImagesReply(t *testing.T) (events []aistudio.Event, urls []string) {
	t.Helper()
	pngData, svg := convertTestPNG(t, 4), []byte(`<svg xmlns="http://www.w3.org/2000/svg"/>`)
	media := func(value aistudio.Media) aistudio.Event {
		return aistudio.Event{Kind: aistudio.EventMedia, Media: &value}
	}
	return []aistudio.Event{
			{Kind: aistudio.EventReasoning, Text: "构图"},
			{Kind: aistudio.EventText, Text: "先画一张"},
			media(aistudio.Media{MIME: "image/png", Data: pngData}),
			{Kind: aistudio.EventText, Text: "再画一张\n"},
			{Kind: aistudio.EventExecutableCode, ExecutableCode: &aistudio.ExecutableCode{Language: "PYTHON", Code: "print(1)"}},
			media(aistudio.Media{MIME: "image/svg+xml", Data: svg}),
			media(aistudio.Media{MIME: "video/mp4", Data: testVideo}),
			media(aistudio.Media{MIME: "image/webp", URL: "https://img.example.com/a.webp"}),
			{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{InputTokens: 3, OutputTokens: 5, TotalTokens: 8}},
			{Kind: aistudio.EventFinish, FinishReason: "stop"},
		}, []string{
			"data:image/png;base64," + base64.StdEncoding.EncodeToString(pngData),
			"data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(svg),
			"https://img.example.com/a.webp",
		}
}

// chatImagesItem 为 images 里的一项：OpenRouter 的写法，index 从 0 连续编号
func chatImagesItem(index int, url string) map[string]any {
	return map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}, "index": float64(index)}
}

// TestChatImages 图片模型（NB3 两种、带图片后缀的、旧图片模型）写了 modalities 含 image：非流式多一个 message.images，流式在每张图片的正文之后多一块
// delta.images，去掉它们后与没写时逐字节相同；视频与代码不算图片；发给生成服务的请求不变。MEDIA_OUTPUT 两种设置都一样（图片总是内联）
func TestChatImages(t *testing.T) {
	events, urls := chatImagesReply(t)
	service := &chatImagesService{events: events}
	service.models = chatImageConfigModels()
	settings := &mediaSettingsStub{base: "https://media.example.com"}
	handler, _ := newMediaHandler(t, service, settings)
	for _, links := range []bool{false, true} {
		settings.enabled = links
		for _, model := range []string{imageOptionsNB3, imageOptionsNB3Size, imageOptionsNB3 + "-4k-1x1", imageOptionsOld} {
			for _, modalities := range []string{`["image","text"]`, `["image"]`, `["TEXT"," Image "]`, `[1,null,"image"]`} {
				name := fmt.Sprintf("%s %s 链接=%v", model, modalities, links)
				field := `,"modalities":` + modalities

				plain, before := chatImagesSend(t, handler, service, model, false, "")
				got, after := chatImagesSend(t, handler, service, model, false, field)
				if !reflect.DeepEqual(before, after) {
					t.Errorf("%s：发给生成服务的请求变了\n%+v\n%+v", name, after, before)
				}
				items := make([]any, len(urls))
				for index, url := range urls {
					items[index] = chatImagesItem(index, url)
					if strings.Count(plain, url) != 1 || strings.Count(got, url) != 2 {
						t.Errorf("%s：图片 %d 在正文与 images 里应各有一份", name, index)
					}
				}
				encoded, _ := json.Marshal(items)
				if want := strings.Replace(plain, `,"role":"assistant"`, `,"images":`+string(encoded)+`,"role":"assistant"`, 1); !jsonEqual(t, got, want) {
					t.Errorf("%s：非流式\n%s\n期望\n%s", name, got, want)
				}

				for _, usage := range []string{"", `,"stream_options":{"include_usage":true}`} {
					plain, before = chatImagesSend(t, handler, service, model, true, usage)
					got, after = chatImagesSend(t, handler, service, model, true, usage+field)
					if !reflect.DeepEqual(before, after) {
						t.Errorf("%s：流式发给生成服务的请求变了\n%+v\n%+v", name, after, before)
					}
					rest, images := chatImagesSplit(t, got)
					if rest != plain {
						t.Errorf("%s：流式去掉 images 的块\n%s\n期望\n%s", name, rest, plain)
					}
					if len(images) != len(urls) {
						t.Fatalf("%s：流式有 %d 块 images，期望 %d：%s", name, len(images), len(urls), got)
					}
					for index, image := range images {
						want := map[string]any{"images": []any{chatImagesItem(index, urls[index])}}
						if !reflect.DeepEqual(image.delta, want) || !strings.HasSuffix(image.previous, "]("+urls[index]+")") {
							t.Errorf("%s：第 %d 块 images 为 %v，前一块正文 %q", name, index, image.delta, image.previous)
						}
						if _, ok := image.chunk["usage"]; ok != (usage != "") || image.chunk["model"] == "" || image.chunk["object"] != "chat.completion.chunk" {
							t.Errorf("%s：第 %d 块 images 的外层 %v", name, index, image.chunk)
						}
					}
				}
			}
		}
	}
}

// chatImagesChunk 为流式里的一块 delta.images：整块、delta 与前一块的正文
type chatImagesChunk struct {
	chunk, delta map[string]any
	previous     string
}

// chatImagesSplit 把流式响应分成去掉 images 块之后的原文与各 images 块
func chatImagesSplit(t *testing.T, body string) (rest string, images []chatImagesChunk) {
	t.Helper()
	previous := ""
	for _, block := range strings.SplitAfter(body, "\n\n") {
		var chunk struct {
			Choices []struct {
				Delta map[string]any `json:"delta"`
			} `json:"choices"`
		}
		data := strings.TrimSpace(strings.TrimPrefix(block, "data: "))
		data = strings.ReplaceAll(data, "<V>", `"v":0`)
		if json.Unmarshal([]byte(data), &chunk) != nil || len(chunk.Choices) == 0 || chunk.Choices[0].Delta["images"] == nil {
			rest += block
			if len(chunk.Choices) > 0 {
				previous, _ = chunk.Choices[0].Delta["content"].(string)
			}
			continue
		}
		image := chatImagesChunk{delta: chunk.Choices[0].Delta, previous: previous}
		if err := json.Unmarshal([]byte(data), &image.chunk); err != nil {
			t.Fatal(err)
		}
		images = append(images, image)
	}
	return rest, images
}

// jsonEqual 比较两份（ID 与时间已换成 <V> 的）响应是否为同一个 JSON
func jsonEqual(t *testing.T, got, want string) bool {
	t.Helper()
	var values [2]any
	for index, text := range []string{got, want} {
		if err := json.Unmarshal([]byte(strings.ReplaceAll(text, "<V>", `"v":0`)), &values[index]); err != nil {
			t.Fatalf("%v：%s", err, text)
		}
	}
	return reflect.DeepEqual(values[0], values[1])
}

// TestChatImagesUnchanged 响应逐字节照旧的情形：modalities 不含 image 或写法不对（原先不读这个字段，不报错）；不是图片模型（文本、Omni、带视频码的、
// 目录里没有的）；图片模型这次没有出图
func TestChatImagesUnchanged(t *testing.T) {
	pictures, _ := chatImagesReply(t)
	text := []aistudio.Event{{Kind: aistudio.EventText, Text: "你想画什么？"}, {Kind: aistudio.EventFinish, FinishReason: "stop"}}
	service := &chatImagesService{}
	service.models = chatImageConfigModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	images := `["image","text"]`
	for _, test := range []struct {
		model, modalities string
		events            []aistudio.Event
	}{
		{imageOptionsNB3, `["text"]`, pictures},
		{imageOptionsNB3, `["text","audio"]`, pictures},
		{imageOptionsNB3, `[]`, pictures},
		{imageOptionsNB3, `null`, pictures},
		{imageOptionsNB3, `"image"`, pictures},
		{imageOptionsNB3, `{"image":true}`, pictures},
		{imageOptionsNB3, `7`, pictures},
		{imageOptionsNB3, `[["image"],{"type":"image"}]`, pictures},
		{imageOptionsNB3, `["images"]`, pictures},
		{imageOptionsText, images, pictures},
		{chatImageOmni, images, pictures},
		{chatImageVideo, images, pictures},
		{chatImageSpeech, images, pictures},
		{"missing-model", images, pictures},
		{imageOptionsNB3, images, text},
		{imageOptionsOld, images, text},
	} {
		service.events = test.events
		for _, stream := range []bool{false, true} {
			plain, before := chatImagesSend(t, handler, service, test.model, stream, "")
			got, after := chatImagesSend(t, handler, service, test.model, stream, `,"modalities":`+test.modalities)
			if got != plain || strings.Contains(got, `"images"`) || !reflect.DeepEqual(before, after) {
				t.Errorf("%s modalities=%s 流式=%v：\n%s\n没写时\n%s", test.model, test.modalities, stream, got, plain)
			}
		}
	}
}

// TestChatImagesReplayed 客户端把带 images 的 assistant 消息原样带回来接着改图：上一张图从正文还原，只发一份，与消息里没有 images 时发出的请求相同
func TestChatImagesReplayed(t *testing.T) {
	pngData := convertTestPNG(t, 4)
	service := &chatImagesService{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "画好了"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: pngData}},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = chatImageConfigModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	reply, _ := chatImagesSend(t, handler, service, imageOptionsNB3, false, `,"modalities":["image","text"]`)
	var response struct {
		Choices []struct {
			Message map[string]any `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(reply, "<V>", `"v":0`)), &response); err != nil {
		t.Fatal(err)
	}
	message := response.Choices[0].Message
	if message["images"] == nil {
		t.Fatalf("回复里没有 images：%s", reply)
	}
	next := func() []aistudio.Content {
		t.Helper()
		body := mustJSONText(t, map[string]any{"model": imageOptionsNB3, "messages": []any{
			map[string]any{"role": "user", "content": "draw"}, message, map[string]any{"role": "user", "content": "换成蓝天"},
		}})
		if recorder := postJSON(t, handler, "/v1/chat/completions", body, nil); recorder.Code != http.StatusOK {
			t.Fatalf("状态 %d：%s", recorder.Code, recorder.Body.String())
		}
		return service.last.Contents
	}
	got := next()
	if want := []string{"text:画好了\n", "inline:image/png:" + sha256Hex(pngData)[:8]}; len(got) != 3 || !slices.Equal(describeParts(got[1].Parts), want) {
		t.Errorf("带回的历史 %+v，期望模型消息 %q", got, want)
	}
	delete(message, "images")
	if want := next(); !reflect.DeepEqual(got, want) {
		t.Errorf("带 images 时 %+v，不带时 %+v", got, want)
	}
}
