package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// OpenAI Images 没有图片时的错误与 n 大于 1 时的依次生成（openai_image_result.go）

// imageRound 为假生成服务一次生成的结果：startErr 为开始就返回的错误，否则依次交出 events
type imageRound struct {
	events   []aistudio.Event
	startErr error
}

// imageRoundsService 依次按 rounds 返回各次生成的结果，像生成服务那样写请求日志，记下每次的请求
type imageRoundsService struct {
	modelListService
	rounds   []imageRound
	requests []aistudio.GenerateRequest
	// before 在第几次（从 1 起）生成开始时调用
	before func(ctx context.Context, round int)
}

func (service *imageRoundsService) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	service.requests = append(service.requests, request)
	round := len(service.requests)
	if service.before != nil {
		service.before(ctx, round)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if round > len(service.rounds) {
		return nil, errors.New("多生成了一次")
	}
	current := service.rounds[round-1]
	SetAccessLogTarget(ctx, request.Model, fmt.Sprintf("account-%d@example.com", round))
	SetAccessLogChannel(ctx, fmt.Sprintf("channel-%d", round))
	if current.startErr != nil {
		SetAccessLogError(ctx, current.startErr)
		return nil, current.startErr
	}
	events := make(chan aistudio.Event, len(current.events))
	for _, event := range current.events {
		if event.Usage != nil {
			SetAccessLogGenerationResult(ctx, event.Usage, 0)
		}
		if event.Kind == aistudio.EventFinish {
			SetAccessLogFinishReason(ctx, event.FinishReason)
		}
		events <- event
	}
	close(events)
	return events, nil
}

func imageRoundText(text string) aistudio.Event {
	return aistudio.Event{Kind: aistudio.EventText, Text: text}
}

func imageRoundMedia(mimeType string, data []byte) aistudio.Event {
	return aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: mimeType, Data: data}}
}

func imageRoundFinish(reason string) aistudio.Event {
	return aistudio.Event{Kind: aistudio.EventFinish, FinishReason: reason}
}

// imageRoundsHandler 返回公开入口与它的请求日志
func imageRoundsHandler(service *imageRoundsService) (http.Handler, *capturingAdmin) {
	service.models = openAIImagesModels()
	admin := &capturingAdmin{}
	return NewHandler(service, Config{APIKey: "sk-test", Admin: admin}), admin
}

// imageRoundsLogs 把运行日志（JSON 行）收进返回的缓冲区
func imageRoundsLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs, previous := &bytes.Buffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// TestOpenAIImagesMissing 没有图片时的错误：内容拦截类结束原因，以及 STOP、NO_IMAGE 带着文字的，返回 400 content_policy_violation，附上游说明或模型的原话；
// 没有图片也没有文字、其他结束原因仍为 502。原话里含中转自动禁用关键词的句子去掉，过长的截断；请求日志只记结束原因与字数，不写原话。生成与编辑相同，
// 旧图片模型、目录里没有的模型相同；目录里不是图片模型的照旧 502
func TestOpenAIImagesMissing(t *testing.T) {
	const refusal = "抱歉，我不能画真人。Try a fictional character instead."
	logs := imageRoundsLogs(t)
	explained := func(reason, message string) aistudio.Event {
		event := imageRoundFinish(reason)
		event.FinishMessage = message
		return event
	}
	for _, test := range []struct {
		name    string
		events  []aistudio.Event
		status  int
		message string
		logged  string
	}{
		{"图片被拦，带上游说明", []aistudio.Event{explained("image_safety", "Unable to show the generated image. [original: x] Try rephrasing the prompt.")}, 400,
			"The generated image was blocked due to safety reasons. (finishReason: IMAGE_SAFETY) Unable to show the generated image. Try rephrasing the prompt.",
			"上游没有给图片（结束原因 image_safety）"},
		{"图片被拦，只有模型的原话", []aistudio.Event{imageRoundText(refusal), imageRoundFinish("image_prohibited_content")}, 400,
			"The generated image was blocked due to prohibited content. (finishReason: IMAGE_PROHIBITED_CONTENT) The model replied: " + refusal,
			"上游没有给图片（结束原因 image_prohibited_content），模型写了 44 字"},
		{"上游说明优先于原话", []aistudio.Event{imageRoundText(refusal), explained("safety", "Blocked.")}, 400,
			"The response was blocked due to safety reasons. (finishReason: SAFETY) Blocked.", "上游没有给图片（结束原因 safety），模型写了 44 字"},
		{"STOP 只有文字", []aistudio.Event{imageRoundText("抱歉，我不能画真人。"), imageRoundText("Try a fictional character instead.\n"), imageRoundFinish("stop")}, 400,
			"The model replied with text instead of an image: " + refusal, "上游没有给图片（结束原因 stop），模型写了 44 字"},
		{"NO_IMAGE 带文字", []aistudio.Event{imageRoundText(refusal), imageRoundFinish("no_image")}, 400,
			"The model replied with text instead of an image: " + refusal, "上游没有给图片（结束原因 no_image），模型写了 44 字"},
		{"原话含中转的关键词", []aistudio.Event{imageRoundText("I can't draw that. Real people are not allowed. Try a cartoon."), imageRoundFinish("stop")}, 400,
			"The model replied with text instead of an image: I can't draw that. [...] Try a cartoon.", "上游没有给图片（结束原因 stop），模型写了 62 字"},
		{"原话全被去掉", []aistudio.Event{imageRoundText("Permission denied."), imageRoundFinish("stop")}, 400,
			"The model replied with text instead of an image.", "上游没有给图片（结束原因 stop），模型写了 18 字"},
		{"上游说明全被去掉时用原话", []aistudio.Event{imageRoundText("No."), explained("spii", "Quota exceeded")}, 400,
			"The response was blocked because it may contain sensitive personally identifiable information. (finishReason: SPII) The model replied: No.",
			"上游没有给图片（结束原因 spii），模型写了 3 字"},
		{"原话过长", []aistudio.Event{imageRoundText(strings.Repeat("不", 501)), imageRoundFinish("stop")}, 400,
			"The model replied with text instead of an image: " + strings.Repeat("不", 500) + "…", "上游没有给图片（结束原因 stop），模型写了 501 字"},
		{"STOP 什么都没有", []aistudio.Event{imageRoundText(" \n"), imageRoundFinish("stop")}, 502, "The model did not return an image", "上游没有给图片（结束原因 stop）"},
		{"没有写结束原因", []aistudio.Event{imageRoundFinish("")}, 502, "The model did not return an image", "上游没有给图片（结束原因 stop）"},
		{"没有写结束原因，只有文字", []aistudio.Event{imageRoundText("No."), imageRoundFinish("")}, 400,
			"The model replied with text instead of an image: No.", "上游没有给图片（结束原因 stop），模型写了 3 字"},
		{"NO_IMAGE 没有文字", []aistudio.Event{explained("no_image", "Unable to show the generated image.")}, 502,
			"The model did not return an image: finish reason no_image", "上游没有给图片（结束原因 no_image）"},
		{"其他原因带文字", []aistudio.Event{imageRoundText("Here is"), imageRoundFinish("image_other")}, 502,
			"The model did not return an image: finish reason image_other", "上游没有给图片（结束原因 image_other），模型写了 7 字"},
		{"写到上限", []aistudio.Event{imageRoundText("Here is"), imageRoundFinish("max_tokens")}, 502,
			"The model did not return an image: finish reason max_tokens", "上游没有给图片（结束原因 max_tokens），模型写了 7 字"},
		{"只有不是图片的媒体", []aistudio.Event{imageRoundMedia("audio/wav", []byte("x")), imageRoundFinish("stop")}, 502, "The model did not return an image",
			"上游没有给图片（结束原因 stop）"},
	} {
		for _, model := range []string{imageOptionsNB3, imageOptionsOld, "unknown-painter", imageOptionsText} {
			for _, path := range []string{"/v1/images/generations", "/v1/images/edits"} {
				name := test.name + " " + model + " " + path
				service := &imageRoundsService{rounds: []imageRound{{events: test.events}}}
				handler, admin := imageRoundsHandler(service)
				recorder := postJSON(t, handler, path, `{"model":"`+model+`","prompt":"draw","image":"file-1"}`, nil)
				status, message, code, kind := test.status, test.message, any("content_policy_violation"), "invalid_request_error"
				if model == imageOptionsText {
					status, message = 502, "The model did not return an image"
					if reason := test.events[len(test.events)-1].FinishReason; reason != "" && reason != "stop" {
						message += ": finish reason " + reason
					}
				}
				if status == 502 {
					code, kind = nil, "server_error"
				}
				var response struct{ Error map[string]any }
				if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != status ||
					!reflect.DeepEqual(response.Error, map[string]any{"message": message, "type": kind, "param": nil, "code": code}) {
					t.Fatalf("%s：%d %s\n期望 %d %s", name, recorder.Code, recorder.Body.String(), status, message)
				}
				expectNoRelayKeywords(t, name, message)
				entries := admin.finished()
				if len(entries) != 1 || entries[0].Status != status || entries[0].Error != test.logged || len(service.requests) != 1 {
					t.Fatalf("%s：请求日志 %+v，期望 %q，生成 %d 次", name, entries, test.logged, len(service.requests))
				}
			}
		}
	}
	if logs.Len() != 0 {
		t.Fatalf("运行日志不应有内容：%s", logs.String())
	}
}

// TestImageBlockedDescriptions 内容拦截类的结束原因都有说明，说明不含中转的自动禁用关键词；包在别的错误里同样按 400，不是图片模型时仍为 502
func TestImageBlockedDescriptions(t *testing.T) {
	reasons := []string{"safety", "recitation", "blocklist", "prohibited_content", "spii", "image_safety", "image_prohibited_content", "image_recitation"}
	for _, reason := range reasons {
		if !finishFiltered(reason) {
			t.Fatalf("%s 应为内容拦截", reason)
		}
		err := newOpenAIImageMissingError(&generationResult{finishReason: " " + strings.ToUpper(reason) + " "}, true)
		description := imageBlockedDescriptions[strings.ToUpper(reason)]
		public := publicErrorFor(fmt.Errorf("包装: %w", err), "m")
		want := description + " (finishReason: " + strings.ToUpper(reason) + ")"
		if description == "" || public.Status != http.StatusBadRequest || public.RPC != "INVALID_ARGUMENT" || public.Message != want || statusFromError(err) != public.Status {
			t.Fatalf("%s：%+v，期望 %q", reason, public, want)
		}
		expectNoRelayKeywords(t, reason, public.Message)
		if other := newOpenAIImageMissingError(&generationResult{finishReason: reason}, false); other.HTTPStatus() != http.StatusBadGateway {
			t.Fatalf("%s：不是图片模型时应为 502", reason)
		}
	}
	if len(reasons) != len(imageBlockedDescriptions) {
		t.Fatalf("说明 %d 条，结束原因 %d 种", len(imageBlockedDescriptions), len(reasons))
	}
}

// imageCountResponse 为 n 大于 1 时的响应
type imageCountResponse struct {
	openAIImagesResponse
	Usage *struct {
		Input   int64            `json:"input_tokens"`
		Output  int64            `json:"output_tokens"`
		Total   int64            `json:"total_tokens"`
		Details map[string]int64 `json:"input_tokens_details"`
	} `json:"usage"`
}

// imageCountPost 发一次请求，返回响应与各张图片的内容
func imageCountPost(t *testing.T, handler http.Handler, path string, body string) (imageCountResponse, []string) {
	t.Helper()
	recorder := postJSON(t, handler, path, body, nil)
	var response imageCountResponse
	if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &response) != nil {
		t.Fatalf("%s：%d %s", body, recorder.Code, recorder.Body.String())
	}
	var contents []string
	for _, item := range response.Data {
		data, err := decodeBase64Flexible(item.B64JSON)
		if err != nil {
			t.Fatal(err)
		}
		contents = append(contents, string(data))
	}
	return response, contents
}

// TestOpenAIImagesCount n 为 2 到 4 时依次生成 n 次：每次发的请求相同（含请求 ID），整理请求的说明只随第一次写、每次另有一行第几次；图片按生成的顺序
// 合并，revised_prompt 取同一次的文字，用量相加（图片编辑的文字输入按次数计）；请求日志只有一条，用量、排队与尝试合计，账户记最后一次的。n 省略、0、1 时
// 只生成一次、没有新的说明
func TestOpenAIImagesCount(t *testing.T) {
	logs := imageRoundsLogs(t)
	round := func(content, text string, usage *aistudio.Usage) imageRound {
		events := []aistudio.Event{imageRoundMedia("image/png", []byte(content)), {Kind: aistudio.EventFinish, FinishReason: "stop", Usage: usage}}
		if text != "" {
			events = append([]aistudio.Event{imageRoundText(text)}, events...)
		}
		return imageRound{events: events}
	}
	rounds := []imageRound{
		round("first", "one", &aistudio.Usage{InputTokens: 20, OutputTokens: 100, ReasoningTokens: 7, TotalTokens: 127}),
		round("second", "", &aistudio.Usage{InputTokens: 20, OutputTokens: 200, ToolTokens: 5}),
		round("third", "three", &aistudio.Usage{InputTokens: 21, OutputTokens: 300, ReasoningTokens: 4, TotalTokens: 325}),
		round("fourth", "", nil),
	}
	service := &imageRoundsService{rounds: rounds}
	service.before = func(ctx context.Context, round int) {
		SetAccessLogFirstEvent(ctx, time.Duration(round)*time.Second)
		SetAccessLogFirstOutput(ctx, time.Now())
		SetAccessLogUpstreamBytes(ctx, int64(round)*1000)
		SetAccessLogDelivery(ctx, true, int64(round))
		AddAccessLogProof(ctx, time.Duration(round)*time.Millisecond)
		AddAccessLogAttempt(ctx, RequestAttempt{Account: fmt.Sprintf("failed-%d", round)})
		SetAccessLogExtra(ctx, round == 4)
	}
	handler, admin := imageRoundsHandler(service)
	response, contents := imageCountPost(t, handler, "/v1/images/generations", `{"model":"`+imageOptionsNB3+`","prompt":"draw","n":4,"size":"512x512"}`)
	if !slices.Equal(contents, []string{"first", "second", "third", "fourth"}) {
		t.Fatalf("图片 %q", contents)
	}
	for index, prompt := range []string{"one", "", "three", ""} {
		if response.Data[index].RevisedPrompt != prompt {
			t.Fatalf("第 %d 张的 revised_prompt %q，期望 %q", index+1, response.Data[index].RevisedPrompt, prompt)
		}
	}
	// 第二次的用量没有合计，按各项之和 225 计
	if usage := response.Usage; usage == nil || usage.Input != 66 || usage.Output != 611 || usage.Total != 127+225+325 ||
		!reflect.DeepEqual(usage.Details, map[string]int64{"text_tokens": 66, "image_tokens": 0}) {
		t.Fatalf("用量 %+v", response.Usage)
	}
	if len(service.requests) != 4 {
		t.Fatalf("生成 %d 次", len(service.requests))
	}
	first := service.requests[0]
	for index, request := range service.requests {
		notes := []string(nil)
		if index == 0 {
			notes = []string{aistudio.ImageV3Size512Note}
		}
		if info := []string{fmt.Sprintf("图片 n=4，依次生成后合并成一个响应：第 %d 次", index+1)}; !slices.Equal(request.InfoNotes, info) || !slices.Equal(request.Notes, notes) {
			t.Fatalf("第 %d 次的说明 %q %q", index+1, request.InfoNotes, request.Notes)
		}
		request.InfoNotes, request.Notes = first.InfoNotes, first.Notes
		if !reflect.DeepEqual(request, first) || request.ID == "" {
			t.Fatalf("第 %d 次的请求与第一次不同：%+v", index+1, request)
		}
	}
	entries := admin.finished()
	if len(entries) != 1 {
		t.Fatalf("请求日志 %d 条", len(entries))
	}
	entry := entries[0]
	if entry.Status != http.StatusOK || entry.Error != "" || entry.FinishReason != "stop" || entry.Account != "account-4@example.com" || entry.Channel != "channel-4" ||
		!entry.Extra || entry.FirstEvent != time.Second || entry.FirstOutput != 0 || entry.UpstreamBytes != 10000 || entry.OutBytes != 10 ||
		entry.Proof != 10*time.Millisecond || entry.Model != imageOptionsNB3 {
		t.Fatalf("请求日志 %+v", entry)
	}
	if want := (aistudio.Usage{InputTokens: 61, OutputTokens: 600, ReasoningTokens: 11, ToolTokens: 5, TotalTokens: 452}); entry.Usage == nil || *entry.Usage != want {
		t.Fatalf("请求日志的用量 %+v，期望 %+v", entry.Usage, want)
	}
	var attempts []string
	for _, attempt := range entry.Attempts {
		attempts = append(attempts, attempt.Account)
	}
	if !slices.Equal(attempts, []string{"failed-1", "failed-2", "failed-3", "failed-4"}) {
		t.Fatalf("尝试 %q", attempts)
	}

	// 图片编辑：文字输入按每次估算
	edits := &imageRoundsService{rounds: rounds}
	handler, _ = imageRoundsHandler(edits)
	response, contents = imageCountPost(t, handler, "/v1/images/edits", `{"model":"`+imageOptionsOld+`","prompt":"draw","n":3,"image":"file-1"}`)
	words := aistudio.EstimatedInputTokens(aistudio.GenerateRequest{Contents: []aistudio.Content{{Parts: []aistudio.Part{{Text: "draw"}}}}})
	if !slices.Equal(contents, []string{"first", "second", "third"}) || len(edits.requests) != 3 || words <= 0 || response.Usage == nil ||
		!reflect.DeepEqual(response.Usage.Details, map[string]int64{"text_tokens": 3 * words, "image_tokens": 66 - 3*words}) {
		t.Fatalf("编辑：图片 %q，用量 %+v", contents, response.Usage)
	}

	for _, count := range []string{"", `,"n":0`, `,"n":1`, `,"n":null`} {
		single := &imageRoundsService{rounds: rounds}
		handler, admin = imageRoundsHandler(single)
		single.before = service.before
		_, contents = imageCountPost(t, handler, "/v1/images/generations", `{"model":"`+imageOptionsNB3+`","prompt":"draw"`+count+`}`)
		if !slices.Equal(contents, []string{"first"}) || len(single.requests) != 1 || single.requests[0].InfoNotes != nil || admin.finished()[0].FirstOutput == 0 {
			t.Fatalf("%q：图片 %q，生成 %d 次", count, contents, len(single.requests))
		}
	}
	if logs.Len() != 0 {
		t.Fatalf("都成功时不应写运行日志：%s", logs.String())
	}
}

// TestOpenAIImagesCountSVG n 大于 1 又要求 SVG：各次的 SVG 按生成的顺序排在最前，预览在后；有一次没有 SVG 时写一行，output_format 为第一张的格式
func TestOpenAIImagesCountSVG(t *testing.T) {
	logs := imageRoundsLogs(t)
	vector := func(content string) aistudio.Event { return imageRoundMedia("image/svg+xml", []byte(content)) }
	preview := func(content string) aistudio.Event { return imageRoundMedia("image/png", []byte(content)) }
	finish := imageRoundFinish("stop")
	for _, test := range []struct {
		name    string
		rounds  []imageRound
		want    []string
		missing bool
	}{
		{"都有", []imageRound{{events: []aistudio.Event{vector("a"), preview("1"), finish}}, {events: []aistudio.Event{preview("2"), vector("b"), finish}}},
			[]string{"a", "b", "1", "2"}, false},
		{"第一次没有", []imageRound{{events: []aistudio.Event{preview("1"), finish}}, {events: []aistudio.Event{vector("b"), preview("2"), finish}}},
			[]string{"b", "1", "2"}, true},
	} {
		logs.Reset()
		handler, _ := imageRoundsHandler(&imageRoundsService{rounds: test.rounds})
		response, contents := imageCountPost(t, handler, "/v1/images/generations", `{"model":"`+imageOptionsNB3+`","prompt":"draw","n":2,"output_format":"svg"}`)
		if !slices.Equal(contents, test.want) || response.OutputFormat == nil || *response.OutputFormat != "svg" {
			t.Fatalf("%s：图片 %q，output_format %v", test.name, contents, response.OutputFormat)
		}
		if strings.Count(logs.String(), imageSVGMissingNote) != map[bool]int{true: 1}[test.missing] {
			t.Fatalf("%s：运行日志 %s", test.name, logs.String())
		}
	}
}

// TestOpenAIImagesCountConvert n 大于 1 又要求 jpeg：每次的 PNG 都在本机转换，每张转换后的图片都登记自己那次的思考签名，之后在聊天接口里接着改任何一张都还原得到
func TestOpenAIImagesCountConvert(t *testing.T) {
	round := func(size int, signature string) imageRound {
		picture := imageRoundMedia("image/png", convertTestPNG(t, size))
		picture.ThoughtSignature = signature
		return imageRound{events: []aistudio.Event{picture, imageRoundFinish("stop")}}
	}
	service := &imageRoundsService{rounds: []imageRound{round(8, "sig-1"), round(12, "sig-2"), round(16, "sig-3"), {events: []aistudio.Event{imageRoundFinish("stop")}},
		{events: []aistudio.Event{imageRoundFinish("stop")}}, {events: []aistudio.Event{imageRoundFinish("stop")}}}}
	handler, _ := imageRoundsHandler(service)
	response, contents := imageCountPost(t, handler, "/v1/images/generations", `{"model":"`+imageOptionsNB3+`","prompt":"draw","n":3,"output_format":"jpeg"}`)
	if len(contents) != 3 || response.OutputFormat == nil || *response.OutputFormat != "jpeg" {
		t.Fatalf("图片 %d 张，output_format %v", len(contents), response.OutputFormat)
	}
	for index, content := range contents {
		config, err := jpeg.DecodeConfig(strings.NewReader(content))
		if err != nil || config.Width != 8+4*index || !strings.HasPrefix(response.Data[index].URL, "data:image/jpeg;base64,") {
			t.Fatalf("第 %d 张：宽 %d，%v，%.40s", index+1, config.Width, err, response.Data[index].URL)
		}
		body := `{"model":"` + imageOptionsNB3 + `","messages":[{"role":"user","content":"draw"},{"role":"assistant","content":` +
			mustJSONText(t, "![media]("+response.Data[index].URL+")") + `},{"role":"user","content":"改"}]}`
		postJSON(t, handler, "/v1/chat/completions", body, nil)
		if len(service.requests) != 4+index {
			t.Fatalf("第 %d 张：生成 %d 次", index+1, len(service.requests))
		}
		parts := service.requests[3+index].Contents[1].Parts
		if len(parts) != 1 || parts[0].InlineData == nil || parts[0].ThoughtSignature != fmt.Sprintf("sig-%d", index+1) {
			t.Fatalf("第 %d 张接着改时的签名：%+v", index+1, parts)
		}
	}
}

// legacyOpenAIImagesBody 为原先的写法：整个响应拼成 map 再交给 json.Encoder
func legacyOpenAIImagesBody(body openAIImagesBody) string {
	data := make([]map[string]any, 0, len(body.images))
	for _, picture := range body.images {
		encoded := base64.StdEncoding.EncodeToString(picture.Data)
		item := map[string]any{}
		if body.b64 {
			item["b64_json"] = encoded
		}
		if body.url {
			item["url"] = "data:" + picture.MIME + ";base64," + encoded
		}
		if picture.prompt != "" {
			item["revised_prompt"] = picture.prompt
		}
		data = append(data, item)
	}
	response := map[string]any{"created": body.created, "data": data}
	if body.outputFormat != "" {
		response["output_format"] = body.outputFormat
	}
	if body.usage != nil {
		response["usage"] = body.usage
	}
	recorder := httptest.NewRecorder()
	writeJSON(recorder, http.StatusOK, response)
	return recorder.Body.String()
}

// countedResponse 丢掉写出的内容，记下总字节数、次数与一次最多写了多少；fail 为写到第几次开始出错（0 为不出错）
type countedResponse struct {
	header                         http.Header
	written, writes, largest, fail int
}

func (response *countedResponse) Header() http.Header { return response.header }
func (response *countedResponse) WriteHeader(int)     {}
func (response *countedResponse) Write(data []byte) (int, error) {
	if response.writes++; response.fail > 0 && response.writes >= response.fail {
		return 0, errors.New("客户端已断开")
	}
	response.written, response.largest = response.written+len(data), max(response.largest, len(data))
	return len(data), nil
}

// TestOpenAIImagesBodyBytes 边编码边写出的响应与原先整个交给 json.Encoder 逐字节相同：各种长度（Base64 的三种结尾、跨过写出的块）、要转义的文字与
// MIME、三种 response_format、有没有 output_format 与用量、几张图；写完就放掉图片内容
func TestOpenAIImagesBodyBytes(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	picture := func(size int, mimeType, prompt string) openAIImage {
		data := make([]byte, size)
		for index := range data {
			data[index] = byte(random.Uint32())
		}
		return openAIImage{Media: aistudio.Media{MIME: mimeType, Data: data}, prompt: prompt}
	}
	sizes := []int{1, 2, 3, 4, 48<<10 - 1, 48 << 10, 48<<10 + 1, 200_000}
	prompts := []string{"", "一只猫", "<a href=\"x\">&\u2028\n\t\\</a>", "坏字节\xff\xfe", strings.Repeat("长", 50_000)}
	mimes := []string{"image/png", "image/svg+xml", `image/x; name="<&>"`}
	usage := map[string]any{"input_tokens": int64(3), "total_tokens": int64(9), "output_tokens": int64(6), "input_tokens_details": map[string]int64{"text_tokens": 3, "image_tokens": 0}}
	for number, size := range sizes {
		for _, format := range []struct{ b64, url bool }{{true, true}, {true, false}, {false, true}} {
			for count := 1; count <= 3; count++ {
				body := openAIImagesBody{created: 1_700_000_000 + int64(number), b64: format.b64, url: format.url}
				for index := range count {
					body.images = append(body.images, picture(sizes[(number+index)%len(sizes)]+size%2, mimes[(number+index)%len(mimes)], prompts[(number+count+index)%len(prompts)]))
				}
				if number%2 == 0 {
					body.outputFormat = []string{"png", "svg", `x<">`}[count-1]
				}
				if count != 2 {
					body.usage = usage
				}
				want := legacyOpenAIImagesBody(body)
				recorder := httptest.NewRecorder()
				body.write(recorder)
				if got := recorder.Body.String(); got != want || recorder.Code != http.StatusOK || recorder.Header().Get("Content-Type") != "application/json" {
					t.Fatalf("%d 字节、%+v、%d 张：写出 %d 字节，期望 %d\n%.300s\n%.300s", size, format, count, len(got), len(want), got, want)
				}
				for index, item := range body.images {
					if item.Data != nil {
						t.Fatalf("第 %d 张写完之后没有放掉", index+1)
					}
				}
			}
		}
	}
}

// TestOpenAIImagesBodyMemory 写响应时另外分配的内存与图片大小无关（原先约为图片总大小的 8 倍），每次最多写 64 KB；客户端断开后停下，不再编码余下的图片
func TestOpenAIImagesBodyMemory(t *testing.T) {
	const size = 8 << 20
	build := func() openAIImagesBody {
		body := openAIImagesBody{b64: true, url: true}
		for range 3 {
			body.images = append(body.images, openAIImage{Media: aistudio.Media{MIME: "image/png", Data: make([]byte, size)}})
		}
		return body
	}
	body := build()
	discard := &countedResponse{header: http.Header{}}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	body.write(discard)
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > size/2 {
		t.Errorf("写 3 张 %d 字节的图片另外分配了 %d 字节", size, allocated)
	}
	if want := 3 * 2 * base64.StdEncoding.EncodedLen(size); discard.written < want || discard.written > want+1000 || discard.largest > openAIImageWriteBytes {
		t.Errorf("写出 %d 字节，图片 %d 字节，一次最多 %d 字节", discard.written, want, discard.largest)
	}

	body = build()
	broken := &countedResponse{header: http.Header{}, fail: 2}
	body.write(broken)
	if broken.writes != 2 || body.images[0].Data == nil || body.images[1].Data == nil {
		t.Errorf("客户端断开后又写了 %d 次", broken.writes)
	}
}

// TestImageReplyModel 只在 Build 通道可用的模型没有路由能力，按名称认图片模型；在 Playground 目录里的、带着路由能力的只看能力，名称不算
func TestImageReplyModel(t *testing.T) {
	playground, build := string(aistudio.ChannelPlayground), string(aistudio.ChannelBuild)
	bare := map[string]bool{"chat_model": true, "thinking": true}
	for _, test := range []struct {
		id           string
		capabilities map[string]bool
		channels     []string
		want         bool
	}{
		{imageOptionsNB3, bare, []string{build}, true},
		{"gemini-3.1-flash-image", bare, []string{build}, true},
		{"GEMINI-3-PRO-IMAGE", bare, []string{build}, true},
		{"gemini-4-argon", bare, []string{build}, false},
		{"golden-banana", bare, []string{build}, false},
		{imageOptionsNB3, bare, []string{playground, build}, false},
		{imageOptionsNB3, bare, nil, false},
		{"gemini-3.1-flash-image", map[string]bool{"thinking": true}, []string{build}, false},
		{"gemini-3.1-flash-image", map[string]bool{"chat_model": true, "speech_route": true}, []string{build}, false},
		{"gemini-3.1-flash-image", map[string]bool{"chat_model": true, "image_route": true, "video_route": true}, []string{build}, false},
		{"golden-banana", map[string]bool{"image_route": true}, []string{playground}, true},
		{"golden-banana", map[string]bool{"image_route": true}, []string{build}, true},
	} {
		if got := imageReplyModel(aistudio.Model{ID: test.id, Capabilities: test.capabilities, Channels: test.channels}); got != test.want {
			t.Errorf("%s %v %v：%v，期望 %v", test.id, test.capabilities, test.channels, got, test.want)
		}
	}
}

// TestOpenAIImagesCountPartial 有几次没成功：第一次就没成功时与 n 为 1 一样返回错误、不再生成；之后某一次没有图片时跳过、接着生成余下的，出错时停下，
// 都返回已生成的图片（200），运行日志写一行（带请求 ID 与各次的原因，不写模型的原话），请求日志仍按成功记
func TestOpenAIImagesCountPartial(t *testing.T) {
	logs := imageRoundsLogs(t)
	usage := &aistudio.Usage{InputTokens: 10, OutputTokens: 90, TotalTokens: 100}
	good := func(content string) imageRound {
		return imageRound{events: []aistudio.Event{imageRoundMedia("image/png", []byte(content)), {Kind: aistudio.EventFinish, FinishReason: "stop", Usage: usage}}}
	}
	refused := imageRound{events: []aistudio.Event{imageRoundText("secret reply"), {Kind: aistudio.EventFinish, FinishReason: "stop", Usage: usage}}}
	blocked := imageRound{events: []aistudio.Event{{Kind: aistudio.EventFinish, FinishReason: "image_safety", Usage: usage}}}
	empty := imageRound{events: []aistudio.Event{imageRoundFinish("no_image")}}
	quota := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "quota"}
	busy := imageRound{startErr: quota}
	broken := imageRound{events: []aistudio.Event{imageRoundMedia("image/png", []byte("half")), {Kind: aistudio.EventError, Err: errors.New(strings.Repeat("长", 301))}}}
	prompt := imageRound{events: []aistudio.Event{{Kind: aistudio.EventError, Err: &aistudio.PromptFeedbackError{Reason: "prohibited_content"}}}}
	for _, test := range []struct {
		name   string
		count  int
		rounds []imageRound
		calls  int
		// status 不为 200 时 want 为错误说明，否则为各张图片的内容，用空格隔开
		status  int
		want    string
		logged  string
		charged int64
		account string
	}{
		{"第一次被拦", 4, []imageRound{blocked, good("a")}, 1, 400, "The generated image was blocked due to safety reasons. (finishReason: IMAGE_SAFETY)", "", 0, ""},
		{"第一次只有文字", 2, []imageRound{refused, good("a")}, 1, 400, "The model replied with text instead of an image: secret reply", "", 0, ""},
		{"第一次没有图片", 2, []imageRound{empty, good("a")}, 1, 502, "The model did not return an image: finish reason no_image", "", 0, ""},
		{"第一次整条提示词被拦", 2, []imageRound{prompt, good("a")}, 1, 400, "Prompt was blocked due to prohibited content. (blockReason: PROHIBITED_CONTENT)", "", 0, ""},
		{"第一次额度不足", 2, []imageRound{busy, good("a")}, 1, 429, officialExhaustedMessage, "", 0, ""},
		{"中间几次没有图片", 4, []imageRound{good("a"), blocked, refused, good("b")}, 4, 200, "a b",
			"n=4 | 第 2 次上游没有给图片（结束原因 image_safety） | 第 3 次上游没有给图片（结束原因 stop），模型写了 12 字", 400, "account-4@example.com"},
		{"最后一次没有图片也没有文字", 2, []imageRound{good("a"), empty}, 2, 200, "a", "n=2 | 第 2 次上游没有给图片（结束原因 no_image）", 100, "account-1@example.com"},
		{"额度用完就停下", 4, []imageRound{good("a"), good("b"), busy, good("c")}, 3, 200, "a b", "n=4 | 第 3 次出错，不再继续: " + quota.Error(), 200, "account-2@example.com"},
		{"出图之后断开", 3, []imageRound{good("a"), broken, good("c")}, 2, 200, "a", "n=3 | 第 2 次出错，不再继续: " + strings.Repeat("长", 300) + "…", 100, "account-1@example.com"},
		{"之后整条提示词被拦", 3, []imageRound{good("a"), prompt, good("c")}, 2, 200, "a",
			"n=3 | 第 2 次出错，不再继续: " + (&aistudio.PromptFeedbackError{Reason: "prohibited_content"}).Error(), 100, "account-1@example.com"},
	} {
		logs.Reset()
		service := &imageRoundsService{rounds: test.rounds}
		handler, admin := imageRoundsHandler(service)
		body := fmt.Sprintf(`{"model":"%s","prompt":"draw","n":%d}`, imageOptionsNB3, test.count)
		var entry AccessLog
		if test.status != http.StatusOK {
			recorder := postJSON(t, handler, "/v1/images/generations", body, nil)
			var response struct{ Error struct{ Message string } }
			if json.Unmarshal(recorder.Body.Bytes(), &response) != nil || recorder.Code != test.status || response.Error.Message != test.want {
				t.Fatalf("%s：%d %s", test.name, recorder.Code, recorder.Body.String())
			}
			if entry = admin.finished()[0]; entry.Status != test.status || entry.Error == "" || logs.Len() != 0 {
				t.Fatalf("%s：请求日志 %+v，运行日志 %s", test.name, entry, logs.String())
			}
		} else {
			response, contents := imageCountPost(t, handler, "/v1/images/generations", body)
			if strings.Join(contents, " ") != test.want || response.Usage == nil || response.Usage.Total != test.charged {
				t.Fatalf("%s：图片 %q，用量 %+v", test.name, contents, response.Usage)
			}
			entry = admin.finished()[0]
			if entry.Status != http.StatusOK || entry.Error != "" || entry.FinishReason != "stop" || entry.Account != test.account || entry.Usage.TotalTokens != test.charged {
				t.Fatalf("%s：请求日志 %+v", test.name, entry)
			}
			var line struct {
				Level     string `json:"level"`
				Msg       string `json:"msg"`
				RequestID string `json:"request_id"`
			}
			if err := json.Unmarshal(logs.Bytes(), &line); err != nil || line.Level != "WARN" || line.Msg != imagePartialNote+" | "+test.logged || line.RequestID != entry.RequestID {
				t.Fatalf("%s：运行日志 %s", test.name, logs.String())
			}
		}
		if len(service.requests) != test.calls || len(admin.finished()) != 1 {
			t.Fatalf("%s：生成 %d 次，请求日志 %d 条", test.name, len(service.requests), len(admin.finished()))
		}
		if strings.Contains(logs.String()+entry.Error, "secret") {
			t.Fatalf("%s：日志里有模型的原话：%s %s", test.name, entry.Error, logs.String())
		}
	}
}

// TestOpenAIImagesCountCancel 生成到一半客户端断开：不再生成余下的，不写响应与“没有全部成功”
func TestOpenAIImagesCountCancel(t *testing.T) {
	logs := imageRoundsLogs(t)
	good := imageRound{events: []aistudio.Event{imageRoundMedia("image/png", []byte("a")), imageRoundFinish("stop")}}
	service := &imageRoundsService{rounds: []imageRound{good, good, good}}
	handler, admin := imageRoundsHandler(service)
	ctx, cancel := context.WithCancel(context.Background())
	service.before = func(_ context.Context, round int) {
		if round == 2 {
			cancel()
		}
	}
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/images/generations", strings.NewReader(`{"model":"`+imageOptionsNB3+`","prompt":"draw","n":3}`))
	request.Header.Set("Authorization", "Bearer sk-test")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	if entries := admin.finished(); len(service.requests) != 2 || recorder.Body.Len() != 0 || logs.Len() != 0 || len(entries) != 1 || entries[0].Status != 499 {
		t.Fatalf("生成 %d 次，响应 %q，请求日志 %+v，运行日志 %s", len(service.requests), recorder.Body.String(), entries, logs.String())
	}
}

// TestOpenAIImagesCountInvalid n 超出 1 到 4 时 400、不生成；目录里不是图片模型的，n 不是 0 或 1 就照旧 400，错误文字与原先相同
func TestOpenAIImagesCountInvalid(t *testing.T) {
	for _, path := range []string{"/v1/images/generations", "/v1/images/edits"} {
		for _, test := range []struct{ model, count, want string }{
			{imageOptionsNB3, "5", "n must be between 1 and 4"},
			{imageOptionsOld, "-1", "n must be between 1 and 4"},
			{imageOptionsText, "2", "AI Studio image models generate one image per request"},
			{imageOptionsText, "5", "AI Studio image models generate one image per request"},
			{imageOptionsText, "-1", "AI Studio image models generate one image per request"},
		} {
			service := &imageRoundsService{}
			handler, _ := imageRoundsHandler(service)
			recorder := postJSON(t, handler, path, `{"model":"`+test.model+`","prompt":"draw","image":"file-1","n":`+test.count+`}`, nil)
			var response struct {
				Error struct{ Message, Type string }
			}
			if json.Unmarshal(recorder.Body.Bytes(), &response) != nil || recorder.Code != http.StatusBadRequest || response.Error.Message != test.want ||
				response.Error.Type != "invalid_request_error" || len(service.requests) != 0 {
				t.Fatalf("%s %s n=%s：%d %s", path, test.model, test.count, recorder.Code, recorder.Body.String())
			}
		}
	}
}

// TestChildAccessLog 再发的生成单独记：不再写 request.started，请求 ID、路径与请求的相同，上游最近一次事件同时记在请求的那一份上（客户端断开时用）；
// 并入之后才写的错误与用量不影响请求；没有请求日志时照常返回；图片没有转换格式的错误补到请求上，不盖掉已有的
func TestChildAccessLog(t *testing.T) {
	parent := &accessLogMetadata{requestID: "req_images", method: "POST", path: "/ultra/v1/images/edits", pool: "ultra", startedModel: "m", admin: &capturingAdmin{}, authorized: true}
	ctx := context.WithValue(context.Background(), accessLogContextKey{}, parent)
	childCtx, child := childAccessLog(ctx)
	if path, model := AccessLogRequestInfo(childCtx); path != parent.path || model != "m" || child.id() != "req_images" || child.pool != "ultra" || !child.authorized {
		t.Fatalf("%q %q %+v", path, model, child)
	}
	StartAccessLog(childCtx)
	MarkAccessLogUpstreamEvent(childCtx)
	if parent.lastUpstreamEvent.Load() == 0 || parent.lastUpstreamEvent.Load() != child.lastUpstreamEvent.Load() {
		t.Fatalf("上游事件的时刻 %d %d", parent.lastUpstreamEvent.Load(), child.lastUpstreamEvent.Load())
	}
	SetAccessLogTarget(childCtx, "models/other", "a@example.com")
	SetAccessLogModelFallback(childCtx, "source", "other")
	SetAccessLogServedModel(childCtx, "served")
	SetAccessLogFinishReason(childCtx, "max_tokens")
	reportImageConvert(childCtx, "图片转码失败")
	parent.queueWait, child.queueWait = time.Second, 2*time.Second
	parent.absorb(child, true)
	if parent.err != "图片转码失败" || parent.model != "other" || parent.fallbackFrom != "source" || parent.servedModel != "served" || parent.finishReason != "max_tokens" ||
		parent.account != "a@example.com" || parent.usage != nil || parent.queueWait != 3*time.Second || child.startedModel != "m" {
		t.Fatalf("%+v", parent)
	}
	SetAccessLogError(childCtx, errors.New("之后的错误"))
	SetAccessLogGenerationResult(childCtx, &aistudio.Usage{InputTokens: 1}, 0)
	if parent.err != "图片转码失败" || parent.failureStatus != 0 || parent.usage != nil {
		t.Fatalf("并入之后不应再变：%+v", parent)
	}
	parent.absorb(child, true)
	if parent.err != "图片转码失败" || parent.usage == nil || parent.usage.InputTokens != 1 {
		t.Fatalf("已有的错误不应盖掉：%+v", parent)
	}
	child.servedModel = ""
	parent.absorb(child, true)
	if parent.servedModel != "served" {
		t.Fatalf("实际服务的模型 %q", parent.servedModel)
	}
	_, failed := childAccessLog(ctx)
	failed.model, failed.account, failed.err = "failed", "b@example.com", "失败"
	parent.err = ""
	parent.absorb(failed, false)
	if parent.err != "" || parent.model != "other" || parent.account != "a@example.com" {
		t.Fatalf("没成功的那次不改账户与错误：%+v", parent)
	}
	if plain, record := childAccessLog(context.Background()); record != nil || plain != context.Background() {
		t.Fatal("没有请求日志时应原样返回")
	}
}

// TestOpenAIImageResultNotesDocumented docs/logging.md 登记了 n 大于 1 时的两行；说明不含 new-api 的自动禁用关键词
func TestOpenAIImageResultNotesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	info := strings.NewReplacer("%d", "<N>").Replace(imageCountInfo[:strings.LastIndex(imageCountInfo, "%d")]) + "<K> 次"
	for _, note := range []string{info, imagePartialNote, "上游没有给图片（结束原因 <原因>）"} {
		if !strings.Contains(string(data), "`"+note) {
			t.Errorf("docs/logging.md 没有 %q", note)
		}
		expectNoRelayKeywords(t, note, note)
	}
}
