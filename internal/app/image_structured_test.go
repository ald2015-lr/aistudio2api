package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// NB3 不发结构化输出（aistudio 的 prepareImageStructuredOutput）在服务层的测试：经完整的 HTTP → api → app → aistudio → 假上游

// imageStructuredNotes 返回请求日志里 NB3 不发 responseMimeType 与 Schema 的说明，写成“级别 消息”
func imageStructuredNotes(service *trackedService) []string {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	var notes []string
	for _, entry := range service.requests.logs {
		if entry.Event == "request.progress" && (strings.Contains(entry.Message, "responseMimeType") || strings.Contains(entry.Message, "responseSchema")) {
			notes = append(notes, entry.Level+" "+entry.Message)
		}
	}
	return notes
}

// TestNB3StructuredOutputApp 五种入口的 JSON 模式与 JSON Schema（Chat、Responses、Messages 的两种写法、Gemini 的几种写法与流式、Interactions）发给 NB3 时，
// Playground 与 Build 的上游请求体都与同一请求没写时逐字节相同，请求日志只有一行；只写纯文本格式的写一行 INFO。旧图片模型照旧发送、没有说明；
// 合并目录判为 NB3 而所选账户的目录行不在范围时同样照旧发送
func TestNB3StructuredOutputApp(t *testing.T) {
	const (
		schema   = `{"type":"object","properties":{"structured_marker":{"type":"string"}},"required":["structured_marker"]}`
		mimeNote = "WARN Nano Banana 3 不支持结构化输出（官方说明），responseMimeType 未发送，其余照常发送，回复不一定是 JSON"
		bothNote = "WARN Nano Banana 3 不支持结构化输出（官方说明），responseMimeType、responseSchema 未发送，其余照常发送，回复不一定是 JSON"
		onlyNote = "WARN Nano Banana 3 不支持结构化输出（官方说明），responseSchema 未发送，其余照常发送，回复不一定是 JSON"
		textInfo = "INFO Nano Banana 3 不收 responseMimeType（官方说明），纯文本格式未发送（与没写相同）"
	)
	type entry struct {
		name, path string
		// body 按模型名与结构化输出的字段（含开头的逗号，空串为没写）拼出请求体
		body func(model, extra string) string
		// plain 为对照请求的字段：Interactions 的 text 一项同时决定输出模态，对照只去掉格式
		plain string
	}
	chat := entry{"Chat", "/v1/chat/completions", func(model, extra string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":"画一只猫"}],"image_config":{"image_size":"4K"}` + extra + `}`
	}, ""}
	responses := entry{"Responses", "/v1/responses", func(model, extra string) string {
		return `{"model":"` + model + `","input":"画一只猫"` + extra + `}`
	}, ""}
	messages := entry{"Messages", "/v1/messages", func(model, extra string) string {
		return `{"model":"` + model + `","max_tokens":1024,"messages":[{"role":"user","content":"画一只猫"}]` + extra + `}`
	}, ""}
	geminiBody := func(_, extra string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],"generationConfig":{"imageConfig":{"aspectRatio":"16:9"}` + extra + `}}`
	}
	gemini := entry{"Gemini", "/v1beta/models/{model}:generateContent", geminiBody, ""}
	stream := entry{"Gemini 流式", "/v1beta/models/{model}:streamGenerateContent?alt=sse", geminiBody, ""}
	interactions := entry{"Interactions", "/v1beta/interactions", func(model, extra string) string {
		return `{"model":"` + model + `","input":"画一只猫"` + extra + `}`
	}, `,"response_format":[{"type":"text"},{"type":"image","aspect_ratio":"16:9"}]`}
	for _, test := range []struct {
		entry
		variant, extra, note string
	}{
		{chat, "json_object", `,"response_format":{"type":"json_object"}`, mimeNote},
		{chat, "json_schema", `,"response_format":{"type":"json_schema","json_schema":{"name":"card","schema":` + schema + `}}`, bothNote},
		{responses, "json_object", `,"text":{"format":{"type":"json_object"}}`, mimeNote},
		{responses, "json_schema", `,"text":{"format":{"type":"json_schema","name":"card","schema":` + schema + `}}`, bothNote},
		{messages, "output_config", `,"output_config":{"format":{"type":"json_schema","schema":` + schema + `}}`, bothNote},
		{messages, "output_format", `,"output_format":{"type":"json_schema","schema":` + schema + `}`, bothNote},
		{gemini, "responseMimeType", `,"responseMimeType":"application/json"`, mimeNote},
		{gemini, "responseSchema", `,"responseMimeType":"application/json","responseSchema":` + schema, bothNote},
		{gemini, "responseJsonSchema", `,"responseMimeType":"application/json","responseJsonSchema":` + schema, bothNote},
		{gemini, "只有 Schema", `,"responseSchema":` + schema, onlyNote},
		{gemini, "snake_case", `,"response_mime_type":"application/json","response_schema":` + schema, bothNote},
		{gemini, "responseFormat", `,"responseFormat":{"text":{"mimeType":"APPLICATION_JSON","schema":` + schema + `}}`, bothNote},
		{gemini, "纯文本", `,"responseMimeType":"text/plain"`, textInfo},
		{stream, "responseSchema", `,"responseMimeType":"application/json","responseSchema":` + schema, bothNote},
		{interactions, "schema", `,"response_format":[{"type":"text","mime_type":"application/json","schema":` + schema + `},{"type":"image","aspect_ratio":"16:9"}]`, bothNote},
	} {
		name := test.name + " " + test.variant
		row := nb3AppRow([]int{21, 47, 49, 102}, nil)
		path := func(model string) string { return strings.Replace(test.path, "{model}", model, 1) }
		check := func(channel string, status int, sent []string, plain []string, service *trackedService) {
			t.Helper()
			if status != http.StatusOK || len(sent) != 1 || len(plain) != 1 {
				t.Errorf("%s 经 %s：状态 %d，上游 %d 次，对照 %d 次", name, channel, status, len(sent), len(plain))
				return
			}
			if sent[0] != plain[0] {
				t.Errorf("%s 经 %s：请求体\n%s\n没写时\n%s", name, channel, sent[0], plain[0])
			}
			if notes := imageStructuredNotes(service); len(notes) != 1 || notes[0] != test.note {
				t.Errorf("%s 经 %s：说明 %q，期望 %q", name, channel, notes, test.note)
			}
		}
		_, plain, _, plainService := imageToolsPost(t, [][]any{row}, path(nb3AppID), test.body(nb3AppID, test.plain), nil)
		if notes := imageStructuredNotes(plainService); len(notes) != 0 {
			t.Errorf("%s：没写时不应有说明 %q", name, notes)
		}
		status, sent, _, service := imageToolsPost(t, [][]any{row}, path(nb3AppID), test.body(nb3AppID, test.extra), nil)
		check("Playground", status, sent, plain, service)

		build := func(extra string) (int, []string, *trackedService) {
			upstream := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
			service := nb3BuildService(t, upstream, row)
			service.service = imageV3GoldenClient{service.service.(*aistudio.Client)}
			recorder, _ := nb3AppPost(t, service, path(nb3AppID), test.body(nb3AppID, extra))
			return recorder.Code, upstream.sentBodies(), service
		}
		_, plain, _ = build(test.plain)
		status, sent, service = build(test.extra)
		check("Build", status, sent, plain, service)

		// 旧图片模型，以及合并目录判为 NB3、所选账户的目录行不在范围：照旧发送
		kept := func(where string, status int, sent []string, service *trackedService) {
			t.Helper()
			if status != http.StatusOK || len(sent) != 1 || strings.Contains(sent[0], "application/json") != strings.Contains(test.note, "WARN Nano Banana 3 不支持结构化输出（官方说明），responseMimeType") ||
				strings.Contains(sent[0], "structured_marker") != strings.Contains(test.note, "responseSchema") || len(imageStructuredNotes(service)) != 0 {
				t.Errorf("%s × %s：状态 %d，请求体 %q，说明 %q", name, where, status, sent, imageStructuredNotes(service))
			}
		}
		status, sent, _, service = imageToolsPost(t, imageToolsRows(), path(imageToolsOldImage), test.body(imageToolsOldImage, test.extra), nil)
		kept("旧图片模型", status, sent, service)
		staleRow := imageV3GoldenRow(nb3AppID, []int{21, 47, 49}, 32768)
		staleRow[75], staleRow[76] = []int{1, 3}, []int{1, 2, 3, 4}
		upstream := &autoToolsGoldenUpstream{streams: []string{autoGoldenStream(autoGoldenText, autoGoldenStop)}}
		service = chatImageAppSplitService(t, upstream, [][]any{staleRow}, [][]any{row})
		recorder, _ := nb3AppPost(t, service, path(nb3AppID), test.body(nb3AppID, test.extra))
		kept("目录行不在范围", recorder.Code, upstream.sent(), service)
	}
}
