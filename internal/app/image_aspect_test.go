package app

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// NB3 的宽高比（像素尺寸与宽高比不一起发，模型名后缀只认目录列出的宽高比）在服务层的测试：经完整的 HTTP → api → app → aistudio → 假上游

// imageAspectNotes 返回请求日志里宽高比的说明，写成“级别 消息”
func imageAspectNotes(service *trackedService) []string {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	var notes []string
	for _, entry := range service.requests.logs {
		if entry.Event == "request.progress" && strings.Contains(entry.Message, "宽高比") {
			notes = append(notes, entry.Level+" "+entry.Message)
		}
	}
	return notes
}

// TestNB3AspectApp NB3 收到像素尺寸加宽高比（Chat 的两种写法、Gemini 的两种写法与流式、Interactions，宽高比也可以出自模型名后缀）、目录没有列出的宽高比后缀
// （-9x21，含 long- 前缀、请求里另写了宽高比）时，Playground 与 Build 的上游请求体都与没写那一项时逐字节相同，请求日志只有一行。
// 目录列出的后缀照旧生效；旧图片模型与目录行不在范围的账户收到像素尺寸加宽高比时照旧发送；参数里写的 9:21 照旧发送
func TestNB3AspectApp(t *testing.T) {
	const (
		pixelNote = "WARN Nano Banana 3 的像素尺寸与宽高比不能一起写（官方说明），按像素尺寸发送，宽高比未发送"
		listNote  = "WARN 模型目录没有给 gemini-nano-banana-3 列出宽高比 9:21，-9x21 已忽略"
	)
	type call struct{ path, body string }
	chat := func(model, extra string) call {
		return call{"/v1/chat/completions", `{"model":"` + model + `","messages":[{"role":"user","content":"画一只猫"}]` + extra + `}`}
	}
	gemini := func(model, config string) call {
		return call{"/v1beta/models/" + model + ":generateContent", `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],"generationConfig":{` + config + `}}`}
	}
	stream := func(model, config string) call {
		request := gemini(model, config)
		request.path = strings.Replace(request.path, ":generateContent", ":streamGenerateContent?alt=sse", 1)
		return request
	}
	interactions := func(model, extra string) call {
		return call{"/v1beta/interactions", `{"model":"` + model + `","input":"画一只猫"` + extra + `}`}
	}
	// NB3 的目录行列出官方说明的 14 种宽高比（没有码 11，即 9:21）
	row := nb3AppRow([]int{21, 47, 49, 102}, func(row []any) { row[75] = []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 12, 13, 14, 15} })
	send := func(t *testing.T, build bool, request call) (string, *trackedService) {
		t.Helper()
		if !build {
			status, sent, _, service := imageToolsPost(t, [][]any{row}, request.path, request.body, nil)
			if status != http.StatusOK || len(sent) != 1 {
				t.Fatalf("状态 %d，上游 %d 次：%s", status, len(sent), request.body)
			}
			return sent[0], service
		}
		upstream := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
		service := nb3BuildService(t, upstream, row)
		service.service = imageV3GoldenClient{service.service.(*aistudio.Client)}
		recorder, _ := nb3AppPost(t, service, request.path, request.body)
		if sent := upstream.sentBodies(); recorder.Code == http.StatusOK && len(sent) == 1 {
			return sent[0], service
		}
		t.Fatalf("Build 状态 %d：%s", recorder.Code, recorder.Body.String())
		return "", nil
	}
	for _, test := range []struct {
		name          string
		request, same call
		// sent 为请求体里应有的图片设置，notes 为说明
		sent  string
		notes []string
	}{
		{"Chat image_config", chat(nb3AppID, `,"image_config":{"aspect_ratio":"16:9","image_size":"768x512"}`), chat(nb3AppID, `,"image_config":{"image_size":"768x512"}`),
			"768x512", []string{pixelNote}},
		{"Chat imageConfig", chat(nb3AppID, `,"imageConfig":{"aspectRatio":"16:9","imageSize":"768x512"}`), chat(nb3AppID, `,"image_config":{"image_size":"768x512"}`),
			"768x512", []string{pixelNote}},
		{"Chat 后缀的宽高比", chat(nb3AppID+"-16x9", `,"image_config":{"image_size":"768x512"}`), chat(nb3AppID, `,"image_config":{"image_size":"768x512"}`),
			"768x512", []string{pixelNote}},
		{"Gemini imageConfig", gemini(nb3AppID, `"imageConfig":{"aspectRatio":"16:9","imageSize":"1920x1080"}`), gemini(nb3AppID, `"imageConfig":{"imageSize":"1920x1080"}`),
			"1920x1080", []string{pixelNote}},
		{"Gemini 流式 responseFormat", stream(nb3AppID, `"responseFormat":{"image":{"aspectRatio":"16:9","imageSize":"768x512"}}`),
			stream(nb3AppID, `"responseFormat":{"image":{"imageSize":"768x512"}}`), "768x512", []string{pixelNote}},
		{"Gemini 后缀的宽高比", gemini(nb3AppID+"-21x9-high", `"imageConfig":{"imageSize":"768x512"}`), gemini(nb3AppID+"-high", `"imageConfig":{"imageSize":"768x512"}`),
			"768x512", []string{pixelNote}},
		{"Interactions", interactions(nb3AppID, `,"response_format":{"type":"image","aspect_ratio":"16:9","image_size":"768x512"}`),
			interactions(nb3AppID, `,"response_format":{"type":"image","image_size":"768x512"}`), "768x512", []string{pixelNote}},
		{"Interactions 分两处写", interactions(nb3AppID, `,"response_format":{"type":"image","aspect_ratio":"16:9"},"generation_config":{"image_config":{"image_size":"768x512"}}`),
			interactions(nb3AppID, `,"response_format":{"type":"image","image_size":"768x512"}`), "768x512", []string{pixelNote}},
		{"Chat -9x21", chat(nb3AppID+"-9x21", ""), chat(nb3AppID, ""), "2K", []string{listNote}},
		{"Chat long-…-9x21-4k", chat("long-"+nb3AppID+"-9x21-4k", ""), chat(nb3AppID+"-4k", ""), "4K", []string{listNote}},
		{"Chat -9x21 与 image_config", chat(nb3AppID+"-9x21", `,"image_config":{"aspect_ratio":"4:5"}`), chat(nb3AppID, `,"image_config":{"aspect_ratio":"4:5"}`),
			"4:5", []string{listNote}},
		{"Gemini 流式 -9x21", stream(nb3AppID+"-9x21", ""), stream(nb3AppID, ""), "2K", []string{listNote}},
		{"Gemini -9x21 与像素尺寸", gemini(nb3AppID+"-9x21", `"imageConfig":{"aspectRatio":"1:1","imageSize":"768x512"}`), gemini(nb3AppID, `"imageConfig":{"imageSize":"768x512"}`),
			"768x512", []string{listNote, pixelNote}},
		{"Chat -1x8", chat(nb3AppID+"-1x8", ""), chat(nb3AppID, `,"image_config":{"aspect_ratio":"1:8"}`), "1:8", nil},
		{"Gemini 参数里的 9:21", gemini(nb3AppID, `"imageConfig":{"aspectRatio":"9:21"}`), gemini(nb3AppID, `"imageConfig":{"aspectRatio":"9:21","imageSize":"2K"}`), "9:21", nil},
	} {
		for _, build := range []bool{false, true} {
			body, service := send(t, build, test.request)
			same, sameService := send(t, build, test.same)
			if body != same || !strings.Contains(body, test.sent) {
				t.Errorf("%s（Build %v）：请求体\n%s\n期望与这一份相同\n%s", test.name, build, body, same)
			}
			if notes := imageAspectNotes(service); !slices.Equal(notes, test.notes) || len(imageAspectNotes(sameService)) != 0 {
				t.Errorf("%s（Build %v）：说明 %q（对照 %q），期望 %q", test.name, build, notes, imageAspectNotes(sameService), test.notes)
			}
		}
	}

	// 旧图片模型照旧两样都发
	for _, request := range []call{
		chat(imageToolsOldImage, `,"image_config":{"aspect_ratio":"16:9","image_size":"768x512"}`),
		gemini(imageToolsOldImage, `"imageConfig":{"aspectRatio":"16:9","imageSize":"768x512"}`),
	} {
		status, sent, _, service := imageToolsPost(t, imageToolsRows(), request.path, request.body, nil)
		if status != http.StatusOK || len(sent) != 1 || !strings.Contains(sent[0], `["16:9","768x512"]`) || len(imageAspectNotes(service)) != 0 {
			t.Errorf("旧图片模型：状态 %d，请求体 %q，说明 %q", status, sent, imageAspectNotes(service))
		}
	}
}

// TestNB3AspectAccountRowApp 合并目录列出 21:9、所选账户的目录行只列出 1:1 与 16:9：后缀 -21x9 不发、写一行，请求参数里另写了宽高比时改发那一个（Chat 与 Gemini），
// 写得一样时照发；-16x9 与参数里写的 21:9 照旧发送；所选账户的目录行不在 NB3 范围时后缀与像素尺寸都照旧
func TestNB3AspectAccountRowApp(t *testing.T) {
	merged := nb3AppRow([]int{21, 47, 49, 102}, func(row []any) { row[75] = []int{1, 3, 10} })
	narrow := nb3AppRow([]int{21, 47, 49, 102}, nil)
	const geminiAspect = `,"generationConfig":{"imageConfig":{"aspectRatio":"16:9"}}`
	stale := imageV3GoldenRow(nb3AppID, []int{21, 47, 49}, 32768)
	stale[75], stale[76] = []int{1, 3}, []int{1, 2, 3, 4}
	for _, test := range []struct {
		name, model, config string
		account             []any
		sent                string
		notes               []string
	}{
		{"没有列出的后缀", nb3AppID + "-21x9", "", narrow, `[null,"2K"]`, []string{"WARN 所选账户的模型目录没有列出宽高比 21:9，模型名后缀 -21x9 的宽高比未发送"}},
		{"没有列出的后缀、参数另写", nb3AppID + "-21x9", `,"image_config":{"aspect_ratio":"16:9"}`, narrow, `["16:9","2K"]`,
			[]string{"WARN 所选账户的模型目录没有列出宽高比 21:9，模型名后缀 -21x9 的宽高比未发送，按请求参数里的宽高比发送"}},
		{"没有列出的后缀、参数一样", nb3AppID + "-21x9", `,"image_config":{"aspect_ratio":"21:9"}`, narrow, `["21:9","2K"]`, nil},
		{"没有列出的后缀、Gemini 参数另写", nb3AppID + "-21x9", geminiAspect, narrow, `["16:9","2K"]`,
			[]string{"WARN 所选账户的模型目录没有列出宽高比 21:9，模型名后缀 -21x9 的宽高比未发送，按请求参数里的宽高比发送"}},
		{"列出的后缀", nb3AppID + "-16x9", "", narrow, `["16:9","2K"]`, nil},
		{"列出的后缀、参数另写", nb3AppID + "-16x9", `,"image_config":{"aspect_ratio":"1:1"}`, narrow, `["16:9","2K"]`, nil},
		{"参数里的宽高比", nb3AppID, `,"image_config":{"aspect_ratio":"21:9"}`, narrow, `["21:9","2K"]`, nil},
		{"不在范围的账户、后缀", nb3AppID + "-21x9", "", stale, `["21:9"]`, nil},
		{"不在范围的账户、像素尺寸", nb3AppID, `,"image_config":{"aspect_ratio":"16:9","image_size":"768x512"}`, stale, `["16:9","768x512"]`, nil},
	} {
		upstream := &autoToolsGoldenUpstream{streams: []string{autoGoldenStream(autoGoldenText, autoGoldenStop)}}
		service := chatImageAppSplitService(t, upstream, [][]any{test.account}, [][]any{merged})
		path, body := "/v1/chat/completions", `{"model":"`+test.model+`","messages":[{"role":"user","content":"画一只猫"}]`+test.config+`}`
		if test.config == geminiAspect {
			path, body = "/v1beta/models/"+test.model+":generateContent", `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}]`+test.config+`}`
		}
		recorder, _ := nb3AppPost(t, service, path, body)
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 || !strings.Contains(sent[0], test.sent) || !slices.Equal(imageAspectNotes(service), test.notes) {
			t.Errorf("%s：状态 %d，请求体 %q，说明 %q；期望 %s，%q", test.name, recorder.Code, sent, imageAspectNotes(service), test.sent, test.notes)
		}
	}
}
