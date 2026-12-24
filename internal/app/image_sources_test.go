package app

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// NB3 图片搜索的来源与按模态的用量明细在服务层的测试：经完整的 HTTP → api → app → aistudio → 假上游

// imageSourcesVolatile 为响应里每次不同的值：本服务生成的 ID、时间与 Anthropic 搜索结果的 encrypted_content
var imageSourcesVolatile = regexp.MustCompile(`_\d{12,}_\d+|"(created|created_at|completed_at)":\d+|\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z|"encrypted_content":"[^"]*"`)

// TestNB3ImageSourcesApp NB3 带图片搜索经 Build 发送：上游给的图片来源在各入口的流式与非流式里都交给客户端，Gemini 原生另有搜索词、图片地址与按模态的
// 明细；没有要求图片搜索的请求只多明细。旧图片模型与文本模型的响应与上游没给这些字段时逐字节相同。经 Playground 时片段没有指到的图片来源同样列出，
// 所选账户的目录行不在 NB3 范围时照旧
func TestNB3ImageSourcesApp(t *testing.T) {
	picture := base64.StdEncoding.EncodeToString(imageV3GoldenPicture(t, "jpeg"))
	// reply 为 Build 上游的一次回复：一张图片，metadata 为 groundingMetadata（空串为没有），details 为 usageMetadata 里多出的明细（含开头的逗号）
	reply := func(metadata, details string) string {
		if metadata != "" {
			metadata = `,"groundingMetadata":` + metadata
		}
		chunk, _ := json.Marshal(`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/jpeg","data":"` + picture + `"}}]},"finishReason":"STOP"` + metadata +
			`}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":1120,"totalTokenCount":1132` + details + `}}`)
		return `[[[` + string(chunk) + `]]]`
	}
	const (
		full = `{"searchEntryPoint":{"renderedContent":"<div>蓝鹊</div>"},"imageSearchQueries":["台湾蓝鹊"],"webSearchQueries":["蓝鹊"],"groundingChunks":[` +
			`{"web":{"uri":"https://w.example/w","title":"网页"}},{"image":{"sourceUri":"https://p.example/a","imageUri":"https://p.example/a.jpg","title":"图甲","domain":"p.example"}}],` +
			`"groundingSupports":[{"segment":{"startIndex":0,"endIndex":3,"text":"图"},"groundingChunkIndices":[0]}]}`
		details = `,"promptTokensDetails":[{"modality":"TEXT","tokenCount":12}],"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}]`

		tokens = `"usageMetadata":{"candidatesTokenCount":1120,"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}],"promptTokenCount":12,` +
			`"promptTokensDetails":[{"modality":"TEXT","tokenCount":12}],"thoughtsTokenCount":0,"toolUsePromptTokenCount":0,"totalTokenCount":1132}`
	)
	bare := strings.NewReplacer(`"imageSearchQueries":["台湾蓝鹊"],`, ``, `"imageUri":"https://p.example/a.jpg",`, ``).Replace(full)
	codes := []int{12, 21, 47, 49, 54, 102}
	send := func(t *testing.T, row []any, path, body, stream string) (int, string, []string) {
		t.Helper()
		upstream := &longRuntimeUpstream{streams: []string{stream}}
		service := nb3BuildService(t, upstream, row)
		service.service = imageV3GoldenClient{service.service.(*aistudio.Client)}
		service.pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelBuild})
		recorder, _ := nb3AppPost(t, service, path, body)
		return recorder.Code, imageSourcesVolatile.ReplaceAllString(recorder.Body.String(), "<V>"), upstream.sentBodies()
	}
	for _, entry := range []struct {
		name, path string
		// body 为请求体，{model} 换成模型名，{search} 换成图片搜索的工具（含开头的逗号），{stream} 换成流式的字段
		body, search string
		// want 为 NB3 的响应里各出现一次的内容
		want []string
	}{
		{"Gemini", "/v1beta/models/{model}:generateContent", `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}]{search}}`,
			`,"tools":[{"googleSearch":{"searchTypes":{"webSearch":{},"imageSearch":{}}}}]`,
			[]string{`"image":{"domain":"p.example","imageUri":"https://p.example/a.jpg","sourceUri":"https://p.example/a","title":"图甲"}`, `"imageSearchQueries":["台湾蓝鹊"]`, tokens}},
		{"Chat", "/v1/chat/completions", `{"model":"{model}","messages":[{"role":"user","content":"画一只猫"}]{search}{stream}}`,
			`,"tools":[{"type":"web_search"},{"type":"image_search"}]`, []string{`{"end_index":0,"start_index":0,"title":"图甲","url":"https://p.example/a"}`}},
		{"Responses", "/v1/responses", `{"model":"{model}","input":"画一只猫"{search}{stream}}`,
			`,"tools":[{"type":"web_search"},{"type":"image_search"}]`,
			[]string{`{"annotations":[{"end_index":3,"start_index":0,"title":"网页","type":"url_citation","url":"https://w.example/w"},{"end_index":0,"start_index":0,"title":"图甲","type":"url_citation","url":"https://p.example/a"}],"text":"","type":"output_text"}`,
				`"action":{"query":"台湾蓝鹊","sources":[{"type":"url","url":"https://w.example/w"},{"type":"url","url":"https://p.example/a"}],"type":"search"}`}},
		{"Messages", "/v1/messages", `{"model":"{model}","max_tokens":1024,"messages":[{"role":"user","content":"画一只猫"}]{search}{stream}}`,
			`,"tools":[{"type":"web_search_20250305","name":"web_search"},{"type":"image_search","name":"image_search"}]`, []string{`{"type":"web_search_result","url":"https://p.example/a","title":"图甲",`}},
		{"Interactions", "/v1beta/interactions", `{"model":"{model}","input":"画一只猫"{search}{stream}}`,
			`,"tools":[{"type":"google_search","search_types":["web_search","image_search"]}]`, []string{`"annotations":[{"image_url":"https://p.example/a.jpg","title":"图甲","type":"url_citation","url":"https://p.example/a"}]`}},
	} {
		for _, stream := range []bool{false, true} {
			name := entry.name + map[bool]string{true: " 流式"}[stream]
			request := func(model, search string) (string, string) {
				path := strings.Replace(entry.path, "{model}", model, 1)
				if stream {
					path = strings.Replace(path, ":generateContent", ":streamGenerateContent?alt=sse", 1)
				}
				field := map[bool]string{true: `,"stream":true`}[stream]
				return path, strings.NewReplacer("{model}", model, "{search}", search, "{stream}", field).Replace(entry.body)
			}
			row := nb3AppRow(codes, nil)
			path, body := request(nb3AppID, entry.search)
			status, got, sent := send(t, row, path, body, reply(full, details))
			if status != http.StatusOK || len(sent) != 1 || !strings.Contains(sent[0], `imageSearch`) {
				t.Errorf("%s：状态 %d，上游 %q，响应 %s", name, status, sent, got)
			}
			for _, want := range entry.want {
				// Responses 流式的结果在逐项事件与最后的完整响应里各出现一次以上
				if count := strings.Count(got, want); count != 1 && !(stream && count > 1) {
					t.Errorf("%s：%s 出现 %d 次，响应 %s", name, want, count, got)
				}
			}
			// 没有要求图片搜索：Gemini 原生只多明细，其他入口的响应不变
			path, body = request(nb3AppID, "")
			_, plain, _ := send(t, row, path, body, reply("", ""))
			_, got, _ = send(t, row, path, body, reply("", details))
			if entry.name == "Gemini" {
				if !strings.Contains(got, tokens) {
					t.Errorf("%s：没有明细：%s", name, got)
				}
				got = strings.NewReplacer(`"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}],`, ``, `"promptTokensDetails":[{"modality":"TEXT","tokenCount":12}],`, ``).Replace(got)
			}
			if got != plain {
				t.Errorf("%s：没有要求图片搜索时\n%s\n期望\n%s", name, got, plain)
			}
			// 旧图片模型与文本模型：上游给不给这些字段，响应都一样
			for model, row := range map[string][]any{
				imageToolsOldImage: imageV3GoldenRow(imageToolsOldImage, []int{12, 21, 47, 49, 54}, 32768), imageV3GoldenText: nb3AppTextRow(nil),
			} {
				path, body := request(model, map[bool]string{true: entry.search}[model == imageToolsOldImage])
				status, got, _ := send(t, row, path, body, reply(full, details))
				_, plain, _ := send(t, row, path, body, reply(bare, ""))
				if status != http.StatusOK || got != plain || strings.Contains(got, "台湾蓝鹊") || strings.Contains(got, "a.jpg") || strings.Contains(got, "TokensDetails") {
					t.Errorf("%s × %s：状态 %d，响应\n%s\n上游没给时\n%s", name, model, status, got, plain)
				}
			}
		}
	}

	// Playground：正文片段只指到网页，图片来源（网页地址与域名）没有指到
	playground := autoGoldenStream(`[[[[[[null,"带来源的回答"]],"model"],null,null,null,null,null,null,[null,[[["https://w.example/w","网页"]],[null,["https://p.example/a","p.example"]]],[[[0,0,6],[0]]]]]]]`, autoGoldenStop)
	for path, body := range map[string]string{
		"/v1/chat/completions": `{"model":"` + nb3AppID + `","messages":[{"role":"user","content":"画一只猫"}],"tools":[{"type":"image_search"}]}`,
		"/v1beta/interactions": `{"model":"` + nb3AppID + `","input":"画一只猫","tools":[{"type":"google_search","search_types":["image_search"]}]}`,
	} {
		row := nb3AppRow(codes, nil)
		stale := imageV3GoldenRow(nb3AppID, []int{12, 21, 47, 49, 54}, 32768)
		stale[75], stale[76] = []int{1, 3}, []int{1, 2, 3, 4}
		for scope, account := range map[bool][]any{true: row, false: stale} {
			service := chatImageAppSplitService(t, &autoToolsGoldenUpstream{streams: []string{playground}}, [][]any{account}, [][]any{row})
			recorder, _ := nb3AppPost(t, service, path, body)
			got := recorder.Body.String()
			if recorder.Code != http.StatusOK || strings.Contains(got, `"url":"https://p.example/a"`) != scope || strings.Contains(path, "chat") && !strings.Contains(got, `"url":"https://w.example/w"`) {
				t.Errorf("Playground %s（账户目录行属于 NB3 范围 %v）：状态 %d，响应 %s", path, scope, recorder.Code, got)
			}
		}
	}
}
