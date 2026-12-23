package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// OpenAI Images 没有图片时的错误与 n 大于 1 时的依次生成（公开入口到上游请求体、请求进度与请求日志）

// imageResultBuildStream 返回 Build 通道的一个流：一张图片（contents 为空时没有）与结束原因
func imageResultBuildStream(t *testing.T, contents []byte, finish string) string {
	t.Helper()
	parts := []any{}
	if len(contents) > 0 {
		parts = append(parts, map[string]any{"inlineData": map[string]any{"mimeType": "image/jpeg", "data": base64.StdEncoding.EncodeToString(contents)}})
	}
	chunk, err := json.Marshal(map[string]any{
		"candidates":    []any{map[string]any{"content": map[string]any{"role": "model", "parts": parts}, "finishReason": finish}},
		"usageMetadata": map[string]any{"promptTokenCount": 20, "candidatesTokenCount": 5, "totalTokenCount": 25},
	})
	if err != nil {
		t.Fatal(err)
	}
	quoted, _ := json.Marshal(string(chunk))
	return "[[[" + string(quoted) + "]]]"
}

// imageResultProgress 返回请求进度里以 prefix 开头的各行
func imageResultProgress(service *trackedService, prefix string) []string {
	var lines []string
	for _, message := range serviceLogMessages(service.requests) {
		if strings.HasPrefix(message, prefix) {
			lines = append(lines, message)
		}
	}
	return lines
}

// TestOpenAIImagesCountApp n 大于 1：Playground 与 Build、NB3 与旧图片模型都依次发 n 次，每次的上游请求体与 n 为 1 时逐字节相同，图片合并；第几次各写
// 一行进度，整理请求的说明只写一次；请求日志一条，用量为各次之和，没有错误
func TestOpenAIImagesCountApp(t *testing.T) {
	frames := imageV3GoldenFrames(t)
	const path = "/v1/images/generations"
	nb3Row := nb3AppRow([]int{21, 47, 49, 102}, nil)
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	picture := imageV3GoldenPicture(t, "jpeg")
	type outcome struct {
		sent    []string
		mimes   []string
		entry   api.AccessLog
		service *trackedService
	}
	run := func(model, fields string, build bool, count int) outcome {
		t.Helper()
		body := openAIImagesAppBody(model, fields)
		var result outcome
		var sent func() []string
		if build {
			upstream := &longRuntimeUpstream{streams: slices.Repeat([]string{imageResultBuildStream(t, picture, "STOP")}, count)}
			result.service, sent = nb3BuildService(t, upstream, nb3Row), upstream.sentBodies
		} else {
			row := nb3Row
			if model == imageV3GoldenImage {
				row = old
			}
			service, upstream := nb3AppService(t, [][]any{row}, []string{frames["jpeg"], frames["png"], frames["jpeg"], frames["png"]}[:count]...)
			result.service, sent = service, upstream.sent
		}
		recorder, entries := nb3AppPost(t, result.service, path, body)
		if recorder.Code != http.StatusOK || len(entries) != 1 {
			t.Fatalf("%s：状态 %d，请求日志 %d 条：%s", body, recorder.Code, len(entries), recorder.Body.String())
		}
		result.sent, result.entry = sent(), entries[0]
		result.mimes, _ = openAIImagesAppFormats(t, recorder.Body.String())
		return result
	}
	for _, test := range []struct {
		name, model, fields string
		build               bool
		count               int
		note                string
		usage               aistudio.Usage
	}{
		{"NB3", nb3AppID, `,"size":"512x512"`, false, 4, aistudio.ImageV3Size512Note, aistudio.Usage{InputTokens: 40, OutputTokens: 20, TotalTokens: 60}},
		{"NB3 经 Build", nb3AppID, `,"size":"512x512"`, true, 2, aistudio.ImageV3Size512Note, aistudio.Usage{InputTokens: 40, OutputTokens: 10, TotalTokens: 50}},
		{"旧图片模型", imageV3GoldenImage, `,"size":"512x512"`, false, 3, "图片 size 512x512 按最接近的分辨率 512 发送",
			aistudio.Usage{InputTokens: 30, OutputTokens: 15, TotalTokens: 45}},
	} {
		single := run(test.model, test.fields, test.build, 1)
		several := run(test.model, test.fields+fmt.Sprintf(`,"n":%d`, test.count), test.build, test.count)
		if len(single.sent) != 1 || len(several.sent) != test.count || len(single.mimes) != 1 || len(several.mimes) != test.count {
			t.Fatalf("%s：上游 %d、%d 次，图片 %v %v", test.name, len(single.sent), len(several.sent), single.mimes, several.mimes)
		}
		for index, body := range several.sent {
			if body != single.sent[0] {
				t.Fatalf("%s：第 %d 次的请求体与 n 为 1 时不同\n%s\n%s", test.name, index+1, body, single.sent[0])
			}
		}
		var rounds []string
		for index := range test.count {
			rounds = append(rounds, fmt.Sprintf("图片 n=%d，依次生成后合并成一个响应：第 %d 次", test.count, index+1))
		}
		if got := imageResultProgress(several.service, "图片 n="); !slices.Equal(got, rounds) || len(imageResultProgress(single.service, "图片 n=")) != 0 {
			t.Fatalf("%s：进度 %q", test.name, got)
		}
		if got := imageResultProgress(several.service, test.note); len(got) != 1 {
			t.Fatalf("%s：%q 写了 %d 行", test.name, test.note, len(got))
		}
		entry := several.entry
		if entry.Status != http.StatusOK || entry.Error != "" || entry.FinishReason != "stop" || entry.Usage == nil || *entry.Usage != test.usage ||
			!strings.HasPrefix(entry.RequestID, "image_") || entry.FirstOutput != 0 || entry.Account == "" || len(entry.Attempts) != 0 {
			t.Fatalf("%s：请求日志 %+v 用量 %+v", test.name, entry, entry.Usage)
		}
	}
}

// TestOpenAIImagesCountPartialApp 出过图之后，被拦的一次跳过，上游出错的一次停下：响应 200、只有生成出来的图片；请求日志一条、按成功记，用量含被拦的
// 那次，出错的上游尝试留在尝试里
func TestOpenAIImagesCountPartialApp(t *testing.T) {
	frames := imageV3GoldenFrames(t)
	blocked := autoGoldenStream(`[[[null,11,null,"Unable to show the generated image."]],null,[10,5,15]]`)
	quota := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted"}
	upstream := &longRuntimeUpstream{
		literal: true, streams: []string{frames["jpeg"], blocked, frames["png"], frames["jpeg"], frames["jpeg"]}, errs: map[int]error{3: quota, 4: quota},
	}
	service := imageV3GoldenService(t, upstream, &imageV3GoldenTransport{catalog: catalogTestRaw(t, nb3AppRow([]int{21, 47, 49, 102}, nil))})
	recorder, entries := nb3AppPost(t, service, "/v1/images/generations", openAIImagesAppBody(nb3AppID, `,"n":4`))
	mimes, _ := openAIImagesAppFormats(t, recorder.Body.String())
	if recorder.Code != http.StatusOK || !slices.Equal(mimes, []string{"image/jpeg", "image/png"}) || len(upstream.sentBodies()) != 5 {
		t.Fatalf("状态 %d，图片 %v，上游 %d 次：%s", recorder.Code, mimes, len(upstream.sentBodies()), recorder.Body.String())
	}
	entry := entries[0]
	if len(entries) != 1 || entry.Status != http.StatusOK || entry.Error != "" || entry.FinishReason != "stop" || entry.Usage == nil ||
		*entry.Usage != (aistudio.Usage{InputTokens: 30, OutputTokens: 15, TotalTokens: 45}) || len(entry.Attempts) != 2 {
		t.Fatalf("请求日志 %+v 用量 %+v", entry, entry.Usage)
	}
}

// TestOpenAIImagesBlockedApp 经完整服务：整条提示词被拦、图片被拦、STOP 只有文字时都返回 400 content_policy_violation 并附原因，n 大于 1 时也只生成一次；
// 请求日志与请求进度不写模型的原话
func TestOpenAIImagesBlockedApp(t *testing.T) {
	const reply = "好的，这是回答。"
	nb3Row := nb3AppRow([]int{21, 47, 49, 102}, nil)
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	for _, test := range []struct{ name, stream, build, want string }{
		{"整条提示词被拦", `[[[null,[4]]]]`, "", "Prompt was blocked due to prohibited content. (blockReason: PROHIBITED_CONTENT)"},
		{"图片被拦", autoGoldenStream(`[[[null,11,null,"Unable to show the generated image."]],null,[10,5,15]]`), imageResultBuildStream(t, nil, "IMAGE_SAFETY"),
			"The generated image was blocked due to safety reasons. (finishReason: IMAGE_SAFETY)"},
		{"STOP 只有文字", autoGoldenStream(autoGoldenText, autoGoldenStop), buildStreamOf([]string{reply}, "STOP", "", false),
			"The model replied with text instead of an image: " + reply},
	} {
		for _, model := range []string{nb3AppID, imageV3GoldenImage, "Build"} {
			var service *trackedService
			var sent func() []string
			id := model
			switch model {
			case "Build":
				if test.build == "" {
					continue
				}
				upstream := &longRuntimeUpstream{streams: slices.Repeat([]string{test.build}, 3)}
				service, sent, id = nb3BuildService(t, upstream, nb3Row), upstream.sentBodies, nb3AppID
			default:
				row := nb3Row
				if model == imageV3GoldenImage {
					row = old
				}
				var upstream *autoToolsGoldenUpstream
				service, upstream = nb3AppService(t, [][]any{row}, slices.Repeat([]string{test.stream}, 3)...)
				sent = upstream.sent
			}
			recorder, entries := nb3AppPost(t, service, "/v1/images/generations", openAIImagesAppBody(id, `,"n":3`))
			var response struct {
				Error struct{ Message, Code, Type string }
			}
			want := test.want
			if test.name == "图片被拦" && model != "Build" {
				want += " Unable to show the generated image."
			}
			if json.Unmarshal(recorder.Body.Bytes(), &response) != nil || recorder.Code != http.StatusBadRequest || response.Error.Message != want ||
				response.Error.Code != "content_policy_violation" || response.Error.Type != "invalid_request_error" || len(sent()) != 1 {
				t.Fatalf("%s %s：上游 %d 次，%d %s\n期望 %s", test.name, model, len(sent()), recorder.Code, recorder.Body.String(), want)
			}
			if len(entries) != 1 || entries[0].Status != http.StatusBadRequest || entries[0].Error == "" || strings.Contains(entries[0].Error, reply) ||
				strings.Contains(strings.Join(serviceLogMessages(service.requests), "\n"), reply) {
				t.Fatalf("%s %s：请求日志 %+v，进度 %q", test.name, model, entries, serviceLogMessages(service.requests))
			}
		}
	}
}

// buildOnlyImageService 返回 Playground 目录里只有文本模型、Build 目录按 Gemini API 的模型列表给出 ids 的服务：这些模型只能经 Build 调用，目录行没有路由能力
func buildOnlyImageService(t *testing.T, upstream *longRuntimeUpstream, ids ...string) *trackedService {
	t.Helper()
	upstream.literal = true
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	raw := catalogTestRaw(t, nb3AppTextRow(nil))
	data, err := aistudio.ParseModelCatalogRaw([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	models, err := aistudio.ParseModels(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, id := range ids {
		listed = append(listed, `{"name":"models/`+id+`","displayName":"`+id+`","outputTokenLimit":32768,"inputTokenLimit":65536,"supportedGenerationMethods":["generateContent"],"thinking":true}`)
	}
	built, _, err := aistudio.ParseBuildModels([]byte(`{"models":[` + strings.Join(listed, ",") + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	const account = "alice@example.com"
	client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	service, pool := firstEventTestService(t, client, 0, account)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild})
	if err := pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
		t.Fatal(err)
	}
	if err := pool.SetBuildCatalog(account, built); err != nil {
		t.Fatal(err)
	}
	service.replaceModelSnapshot(slices.Concat(models, built))
	return service
}

// TestOpenAIImagesBuildOnlyApp 只在 Build 目录里的图片模型（目录行没有能力码）与 Playground 目录里的图片模型一样：n 大于 1 时依次生成，被拦、只有文字时 400；
// 只在 Build 目录里的文本模型照旧 502、n 大于 1 时 400
func TestOpenAIImagesBuildOnlyApp(t *testing.T) {
	const path, old, text = "/v1/images/generations", "gemini-3.1-flash-image", "gemini-4-argon"
	picture := imageResultBuildStream(t, imageV3GoldenPicture(t, "jpeg"), "STOP")
	refused := buildStreamOf([]string{"I can't draw that."}, "STOP", "", false)
	for _, test := range []struct {
		name, model, fields, stream string
		status, sent, images        int
		message                     string
	}{
		{"一张", nb3AppID, "", picture, 200, 1, 1, ""},
		{"三张", nb3AppID, `,"n":3`, picture, 200, 3, 3, ""},
		{"旧图片模型两张", old, `,"n":2`, picture, 200, 2, 2, ""},
		{"图片被拦", nb3AppID, `,"n":2`, imageResultBuildStream(t, nil, "IMAGE_SAFETY"), 400, 1, 0, "The generated image was blocked due to safety reasons. (finishReason: IMAGE_SAFETY)"},
		{"只有文字", old, "", refused, 400, 1, 0, "The model replied with text instead of an image: I can't draw that."},
		{"文本模型只有文字", text, "", refused, 502, 1, 0, "The model did not return an image"},
		{"文本模型两张", text, `,"n":2`, picture, 400, 0, 0, "AI Studio image models generate one image per request"},
	} {
		upstream := &longRuntimeUpstream{streams: slices.Repeat([]string{test.stream}, 3)}
		service := buildOnlyImageService(t, upstream, nb3AppID, old, text)
		recorder, _ := nb3AppPost(t, service, path, openAIImagesAppBody(test.model, test.fields))
		var response struct {
			Data  []map[string]any
			Error struct{ Message string }
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != test.status || len(upstream.sentBodies()) != test.sent ||
			len(response.Data) != test.images || response.Error.Message != test.message {
			t.Errorf("%s：%d，上游 %d 次，%.300s", test.name, recorder.Code, len(upstream.sentBodies()), recorder.Body.String())
		}
	}
}
