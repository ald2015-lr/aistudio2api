package api

import (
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

// NB3 图片搜索的来源（image_sources.go）与按模态的用量明细在各入口的输出

// 图片来源：A、A2 为同一个网页上的两张图，B 没有标题与图片地址（Playground 只给网页与域名），N 没有网页地址（给不出链接）；W 为网页来源
var (
	imageSourceA  = aistudio.GroundingChunk{Source: "image", URI: "https://p.example/a", Title: "图甲", Domain: "p.example", ImageURI: "https://p.example/a.jpg"}
	imageSourceA2 = aistudio.GroundingChunk{Source: "image", URI: "https://p.example/a", Title: "图甲", Domain: "p.example", ImageURI: "https://p.example/a2.jpg"}
	imageSourceB  = aistudio.GroundingChunk{Source: "image", URI: "https://q.example/b", Domain: "q.example"}
	imageSourceN  = aistudio.GroundingChunk{Source: "image", ImageURI: "https://n.example/n.jpg"}
	imageSourceW  = aistudio.GroundingChunk{Source: "web", URI: "https://w.example/w", Title: "网页"}
)

// imageSourcesEvent 返回一个来源事件；cited 不为 nil 时另有一个正文片段（0～9 字节）指到这些来源
func imageSourcesEvent(flagged bool, queries []string, cited []int, chunks ...aistudio.GroundingChunk) aistudio.Event {
	grounding := &aistudio.GroundingMetadata{Chunks: chunks, ImageSearchQueries: queries}
	if cited != nil {
		grounding.Supports = []aistudio.GroundingSupport{{Segment: aistudio.GroundingSegment{EndIndex: 9, Text: "画好了"}, ChunkIndices: cited}}
	}
	return aistudio.Event{Kind: aistudio.EventGrounding, Grounding: grounding, ImageSources: flagged}
}

// imageSourcesOutput 为一个响应里与来源有关的部分，流式与非流式整理成同一种写法
type imageSourcesOutput struct {
	// items 为按输出顺序的内容：Chat 与 Messages 的正文（图片写成 [图]），Responses 的输出项，Interactions 的步骤内容
	items []string
	// sources 为 annotations（Chat、Responses），写成“地址 标题 起-止”
	sources []string
}

var imageSourcesPicture = regexp.MustCompile(`!\[media\]\(data:image/jpeg;base64,[A-Za-z0-9+/=]+\)`)

func imageSourcesText(text string) string {
	return imageSourcesPicture.ReplaceAllString(text, "[图]")
}

func imageSourcesCitation(value map[string]any) string {
	return fmt.Sprintf("%v %v %v-%v", value["url"], value["title"], value["start_index"], value["end_index"])
}

// imageSourcesSend 用一个入口发一次请求，返回整理后的输出与响应原文
func imageSourcesSend(t *testing.T, handler http.Handler, entry string, stream bool, model string) (imageSourcesOutput, string) {
	t.Helper()
	paths := map[string]string{"chat": "/v1/chat/completions", "responses": "/v1/responses", "messages": "/v1/messages", "interactions": "/v1beta/interactions"}
	body := map[string]string{
		"chat":         `"messages":[{"role":"user","content":"画蓝鹊"}],"tools":[{"type":"image_search"}]`,
		"responses":    `"input":"画蓝鹊","tools":[{"type":"image_search"}]`,
		"messages":     `"max_tokens":1024,"messages":[{"role":"user","content":"画蓝鹊"}],"tools":[{"type":"image_search","name":"image_search"}]`,
		"interactions": `"input":"画蓝鹊","tools":[{"type":"google_search","search_types":["image_search"]}]`,
	}
	recorder := postJSON(t, handler, paths[entry], fmt.Sprintf(`{"model":%q,"stream":%v,%s}`, model, stream, body[entry]), nil)
	raw := recorder.Body.String()
	if recorder.Code != http.StatusOK {
		t.Fatalf("%s：状态 %d，响应 %s", entry, recorder.Code, raw)
	}
	var output imageSourcesOutput
	var response map[string]any
	if stream {
		values := sseData(t, raw)
		response = values[len(values)-1]
	} else if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	list := func(value any) []map[string]any {
		values, _ := value.([]any)
		maps := make([]map[string]any, 0, len(values))
		for _, value := range values {
			maps = append(maps, value.(map[string]any))
		}
		return maps
	}
	annotate := func(annotations any) {
		for _, annotation := range list(annotations) {
			if nested, ok := annotation["url_citation"].(map[string]any); ok {
				annotation = nested
			}
			output.sources = append(output.sources, imageSourcesCitation(annotation))
		}
	}
	switch entry {
	case "chat":
		var content strings.Builder
		if stream {
			for _, chunk := range sseData(t, raw) {
				for _, choice := range list(chunk["choices"]) {
					delta := choice["delta"].(map[string]any)
					text, _ := delta["content"].(string)
					content.WriteString(text)
					annotate(delta["annotations"])
				}
			}
		} else {
			message := list(response["choices"])[0]["message"].(map[string]any)
			content.WriteString(message["content"].(string))
			annotate(message["annotations"])
		}
		output.items = []string{imageSourcesText(content.String())}
	case "responses":
		added, done := 0, 0
		if stream {
			for _, event := range sseData(t, raw) {
				switch event["type"] {
				case "response.output_text.annotation.added":
					added++
				case "response.output_item.done":
					done++
				}
			}
			response = response["response"].(map[string]any)
			if items := list(response["output"]); done != len(items) {
				t.Errorf("Responses 流式：逐项写出 %d 项，最终 %d 项", done, len(items))
			}
		}
		for _, item := range list(response["output"]) {
			kind := item["type"].(string)
			switch kind {
			case "message":
				content := list(item["content"])[0]
				kind += fmt.Sprintf(" %q", content["text"])
				annotate(content["annotations"])
				if stream && added != len(output.sources) {
					t.Errorf("Responses 流式：annotation.added %d 次，最终 %q", added, output.sources)
				}
			case "web_search_call":
				action := item["action"].(map[string]any)
				kind += fmt.Sprintf(" %v", action["query"])
				for _, source := range list(action["sources"]) {
					kind += fmt.Sprintf(" %v", source["url"])
				}
			}
			output.items = append(output.items, kind)
		}
	case "messages":
		var content strings.Builder
		if stream {
			for _, event := range sseData(t, raw) {
				if delta, ok := event["delta"].(map[string]any); ok && delta["type"] == "text_delta" {
					content.WriteString(delta["text"].(string))
				}
			}
		} else {
			for _, block := range list(response["content"]) {
				text, _ := block["text"].(string)
				content.WriteString(text)
			}
		}
		output.items = []string{imageSourcesText(content.String())}
	case "interactions":
		add := func(kind string, value map[string]any) {
			switch kind {
			case "text":
				if text, _ := value["text"].(string); text != "" {
					output.items = append(output.items, "text "+text)
				}
			case "image", "thought":
				output.items = append(output.items, kind)
			}
			annotations := list(value["annotations"])
			for _, annotation := range annotations {
				last := len(output.items) - 1
				output.items[last] += fmt.Sprintf(" {%v %v %v %v}", annotation["type"], annotation["url"], annotation["title"], annotation["image_url"])
			}
		}
		if !stream {
			for _, step := range list(response["steps"]) {
				if step["type"] == "thought" {
					add("thought", step)
				}
				for _, content := range list(step["content"]) {
					add(content["type"].(string), content)
				}
			}
			break
		}
		open := map[float64]string{}
		for _, event := range interactionSSE(t, raw) {
			switch event.name {
			case "step.start":
				open[event.data["index"].(float64)] = event.data["step"].(map[string]any)["type"].(string)
			case "step.stop":
				delete(open, event.data["index"].(float64))
			case "step.delta":
				delta := event.data["delta"].(map[string]any)
				kind, _ := delta["type"].(string)
				step := open[event.data["index"].(float64)]
				if want := map[bool]string{true: "thought", false: "model_output"}[strings.HasPrefix(kind, "thought_")]; step != want {
					t.Errorf("Interactions 流式：增量 %s 写在 %q 步骤里", kind, step)
				}
				switch kind {
				case "thought_summary":
					add("thought", nil)
				case "image_annotation_delta", "text_annotation_delta":
					// 引用挂在同一步里刚输出的那种内容上
					if last := output.items[len(output.items)-1]; !strings.HasPrefix(last, strings.TrimSuffix(kind, "_annotation_delta")) {
						t.Errorf("Interactions 流式：%s 跟在 %q 之后", kind, last)
					}
					add("", delta)
				default:
					add(kind, delta)
				}
			}
		}
	}
	return output, raw
}

// TestImageSourcesEntries NB3 图片搜索的来源在 Chat、Responses、Messages、Interactions 的流式与非流式里都交给客户端：没有正文片段指到的图片来源也列出；
// 同一个网页已经列出时不重复；没有网页地址的不列。来源事件没有标 ImageSources（其他模型）时与原先一样：只列片段指到的，Responses 没有正文就没有
// message，Interactions 不输出来源
func TestImageSourcesEntries(t *testing.T) {
	picture := aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/jpeg", Data: convertTestJPEG(t, 8)}}
	text := aistudio.Event{Kind: aistudio.EventText, Text: "画好了"}
	finish := aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
	queries := []string{"蓝鹊", "蓝鹊 飞行"}
	const (
		citedA, citedB = "https://p.example/a 图甲 0-0", "https://q.example/b  0-0"
		citedW         = "https://w.example/w 网页 0-9"
		noteA          = " {url_citation https://p.example/a 图甲 https://p.example/a.jpg}"
		noteA2         = " {url_citation https://p.example/a 图甲 https://p.example/a2.jpg}"
		noteB          = " {url_citation https://q.example/b <nil> <nil>}"
		searches       = " https://p.example/a https://q.example/b"
	)
	for _, test := range []struct {
		name   string
		events func(flagged bool) []aistudio.Event
		// want、old 为标了与没标 ImageSources 时各入口的输出；Responses 流式按写出的顺序另列，与非流式相同时省略
		want, old map[string]imageSourcesOutput
	}{
		{"只有图片", func(flagged bool) []aistudio.Event {
			var words []string
			if flagged {
				words = queries
			}
			return []aistudio.Event{picture, imageSourcesEvent(flagged, words, nil, imageSourceA, imageSourceA2, imageSourceB), finish}
		}, map[string]imageSourcesOutput{
			"chat": {[]string{"[图]"}, []string{citedA, citedA, citedB}},
			"responses": {[]string{"web_search_call 蓝鹊" + searches, "web_search_call 蓝鹊 飞行" + searches, `message ""`, "image_generation_call"},
				[]string{citedA, citedA, citedB}},
			"responses 流式": {[]string{"image_generation_call", "web_search_call 蓝鹊" + searches, "web_search_call 蓝鹊 飞行" + searches, `message ""`},
				[]string{citedA, citedA, citedB}},
			"messages":     {[]string{"[图]\n\nSources:\n- [图甲](https://p.example/a)\n- [图甲](https://p.example/a)\n- [https://q.example/b](https://q.example/b)"}, nil},
			"interactions": {[]string{"image" + noteA + noteA2 + noteB}, nil},
		}, map[string]imageSourcesOutput{
			"chat":         {[]string{"[图]"}, []string{citedA, citedA, citedB}},
			"responses":    {[]string{"image_generation_call"}, nil},
			"messages":     {[]string{"[图]\n\nSources:\n- [图甲](https://p.example/a)\n- [图甲](https://p.example/a)\n- [https://q.example/b](https://q.example/b)"}, nil},
			"interactions": {[]string{"image"}, nil},
		}},
		{"片段只指到网页", func(flagged bool) []aistudio.Event {
			return []aistudio.Event{text, picture, imageSourcesEvent(flagged, nil, []int{0}, imageSourceW, imageSourceN, imageSourceA, imageSourceA2), finish}
		}, map[string]imageSourcesOutput{
			"chat":         {[]string{"画好了\n[图]"}, []string{citedW, citedA}},
			"responses":    {[]string{`message "画好了"`, "image_generation_call"}, []string{citedW, citedA}},
			"messages":     {[]string{"画好了[图]\n\nSources:\n- [网页](https://w.example/w)\n- [图甲](https://p.example/a)"}, nil},
			"interactions": {[]string{"text 画好了", "image" + noteA + noteA2}, nil},
		}, map[string]imageSourcesOutput{
			"chat":         {[]string{"画好了\n[图]"}, []string{citedW}},
			"responses":    {[]string{`message "画好了"`, "image_generation_call"}, []string{citedW}},
			"messages":     {[]string{"画好了[图]\n\nSources:\n- [网页](https://w.example/w)"}, nil},
			"interactions": {[]string{"text 画好了", "image"}, nil},
		}},
		{"来源先到，之后重复一次又多一个", func(flagged bool) []aistudio.Event {
			return []aistudio.Event{
				imageSourcesEvent(flagged, nil, []int{}, imageSourceA), picture, imageSourcesEvent(flagged, nil, []int{}, imageSourceA, imageSourceB), text, finish,
			}
		}, map[string]imageSourcesOutput{
			"chat":         {[]string{"[图]画好了"}, []string{citedA, citedB}},
			"responses":    {[]string{`message "画好了"`, "image_generation_call"}, []string{citedA, citedB}},
			"responses 流式": {[]string{"image_generation_call", `message "画好了"`}, []string{citedA, citedB}},
			"messages":     {[]string{"[图]画好了\n\nSources:\n- [图甲](https://p.example/a)\n- [https://q.example/b](https://q.example/b)"}, nil},
			"interactions": {[]string{"image" + noteA + noteB, "text 画好了"}, nil},
		}, map[string]imageSourcesOutput{
			"chat":         {[]string{"[图]画好了"}, nil},
			"responses":    {[]string{`message "画好了"`, "image_generation_call"}, nil},
			"responses 流式": {[]string{"image_generation_call", `message "画好了"`}, nil},
			"messages":     {[]string{"[图]画好了"}, nil},
			"interactions": {[]string{"image", "text 画好了"}, nil},
		}},
		{"来源到达时没有内容能挂", func(flagged bool) []aistudio.Event {
			return []aistudio.Event{text, {Kind: aistudio.EventReasoning, Text: "想一想"}, imageSourcesEvent(flagged, nil, nil, imageSourceA), finish}
		}, map[string]imageSourcesOutput{
			"chat":         {[]string{"画好了"}, []string{citedA}},
			"responses":    {[]string{"reasoning", `message "画好了"`}, []string{citedA}},
			"responses 流式": {[]string{`message "画好了"`, "reasoning"}, []string{citedA}},
			"messages":     {[]string{"画好了Sources:\n- [图甲](https://p.example/a)"}, nil},
			"interactions": {[]string{"text 画好了", "thought", "text Sources:\n- [图甲](https://p.example/a)" + noteA}, nil},
		}, map[string]imageSourcesOutput{
			"interactions": {[]string{"text 画好了", "thought"}, nil},
		}},
		// 当前一步是函数调用时不能挂在它之前的正文上（NB3 不支持函数，这里核对步骤对得上）
		{"来源在函数调用之后", func(flagged bool) []aistudio.Event {
			call := aistudio.Event{Kind: aistudio.EventToolCall, ToolCall: &aistudio.FunctionCall{ID: "call-1", Name: "save", Arguments: json.RawMessage(`{}`)}}
			return []aistudio.Event{text, call, imageSourcesEvent(flagged, nil, nil, imageSourceA), finish}
		}, map[string]imageSourcesOutput{
			"interactions": {[]string{"text 画好了", "text Sources:\n- [图甲](https://p.example/a)" + noteA}, nil},
		}, map[string]imageSourcesOutput{
			"interactions": {[]string{"text 画好了"}, nil},
		}},
		{"只有网页来源", func(flagged bool) []aistudio.Event {
			return []aistudio.Event{text, picture, imageSourcesEvent(flagged, nil, []int{0}, imageSourceW, imageSourceN), finish}
		}, map[string]imageSourcesOutput{
			"chat":         {[]string{"画好了\n[图]"}, []string{citedW}},
			"responses":    {[]string{`message "画好了"`, "image_generation_call"}, []string{citedW}},
			"messages":     {[]string{"画好了[图]\n\nSources:\n- [网页](https://w.example/w)"}, nil},
			"interactions": {[]string{"text 画好了", "image"}, nil},
		}, nil},
	} {
		for _, flagged := range []bool{true, false} {
			service, model, expected := &imageEventsService{events: test.events(flagged)}, imageOptionsNB3, test.want
			if !flagged {
				model, expected = imageOptionsOld, test.old
			}
			service.models = openAIImagesModels()
			handler := NewHandler(service, Config{APIKey: "sk-test"})
			for _, entry := range []string{"chat", "responses", "messages", "interactions"} {
				for _, stream := range []bool{false, true} {
					want, ok := expected[entry+map[bool]string{true: " 流式"}[stream]]
					if !ok {
						want, ok = expected[entry]
					}
					if !ok {
						continue
					}
					if got, raw := imageSourcesSend(t, handler, entry, stream, model); !reflect.DeepEqual(got, want) {
						t.Errorf("%s（标记 %v）%s 流式 %v：\n%q\n期望\n%q\n响应 %s", test.name, flagged, entry, stream, got, want, imageSourcesText(raw))
					}
				}
			}
		}
	}
}

// TestResponsesImageSearchCalls 图片搜索词只在客户端声明了 image_search 时写成 web_search_call，网页搜索词仍只看 web_search；两种都声明、词相同时只写一次
func TestResponsesImageSearchCalls(t *testing.T) {
	grounding := aistudio.GroundingMetadata{WebSearchQueries: []string{"网页词", "同一个"}, ImageSearchQueries: []string{"图片词", "同一个"}, Chunks: []aistudio.GroundingChunk{imageSourceA}}
	event := aistudio.Event{Kind: aistudio.EventGrounding, Grounding: &grounding, ImageSources: true}
	for tools, want := range map[string][]string{
		``:                        nil,
		`{"type":"url_context"}`:  nil,
		`{"type":"web_search"}`:   {"网页词", "同一个"},
		`{"type":"image_search"}`: {"图片词", "同一个"},
		`{"type":"image_search"},{"type":"web_search_preview"}`: {"网页词", "同一个", "图片词"},
	} {
		service := &imageEventsService{events: []aistudio.Event{event, {Kind: aistudio.EventText, Text: "好"}, {Kind: aistudio.EventFinish, FinishReason: "stop"}}}
		service.models = openAIImagesModels()
		handler := NewHandler(service, Config{APIKey: "sk-test"})
		for _, stream := range []bool{false, true} {
			recorder := postJSON(t, handler, "/v1/responses", fmt.Sprintf(`{"model":%q,"input":"画蓝鹊","stream":%v,"tools":[%s]}`, imageOptionsNB3, stream, tools), nil)
			body := recorder.Body.String()
			if stream {
				values := sseData(t, body)
				body = mustJSONText(t, values[len(values)-1]["response"])
			}
			var response struct {
				Output []struct {
					Type   string
					Action struct{ Query string }
				}
			}
			if err := json.Unmarshal([]byte(body), &response); err != nil || recorder.Code != http.StatusOK {
				t.Fatalf("工具 %s：状态 %d，%v，响应 %s", tools, recorder.Code, err, body)
			}
			var got []string
			for _, item := range response.Output {
				if item.Type == "web_search_call" {
					got = append(got, item.Action.Query)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("工具 %s（流式 %v）：%q，期望 %q", tools, stream, got, want)
			}
		}
	}
}

// TestImageSourcesReplayed 客户端把带来源的输出原样放回（Responses 的 output、Interactions 的 steps）再接着改图：模型看到的历史与没有来源时相同，不返回 400
func TestImageSourcesReplayed(t *testing.T) {
	picture := aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/jpeg", Data: convertTestJPEG(t, 8)}, ThoughtSignature: "sig-image"}
	finish := aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
	for _, entry := range []struct{ path, tools, field, user string }{
		{"/v1/responses", `"tools":[{"type":"image_search"}],"store":false`, "output", `{"role":"user","content":"改成夜景"}`},
		// 流式的 message 排在图片之后
		{"/v1/responses", `"tools":[{"type":"image_search"}],"store":false,"stream":true`, "output", `{"role":"user","content":"改成夜景"}`},
		{"/v1beta/interactions", `"tools":[{"type":"google_search","search_types":["image_search"]}],"store":false`, "steps",
			`{"type":"user_input","content":[{"type":"text","text":"改成夜景"}]}`},
	} {
		replay := func(events ...aistudio.Event) []aistudio.Content {
			service := &imageEventsService{events: events}
			service.models = openAIImagesModels()
			handler := NewHandler(service, Config{APIKey: "sk-test"})
			recorder := postJSON(t, handler, entry.path, fmt.Sprintf(`{"model":%q,"input":"画蓝鹊",%s}`, imageOptionsNB3, entry.tools), nil)
			body := recorder.Body.String()
			if strings.Contains(entry.tools, `"stream":true`) {
				values := sseData(t, body)
				body = mustJSONText(t, values[len(values)-1]["response"])
			}
			var response map[string]json.RawMessage
			if err := json.Unmarshal([]byte(body), &response); err != nil {
				t.Fatal(err)
			}
			output := strings.TrimSuffix(strings.TrimPrefix(string(response[entry.field]), "["), "]")
			recorder = postJSON(t, handler, entry.path, fmt.Sprintf(`{"model":%q,"input":[{"role":"user","type":%q,"content":[%s]},%s,%s],%s}`, imageOptionsNB3,
				map[string]string{"output": "message", "steps": "user_input"}[entry.field],
				map[string]string{"output": `{"type":"input_text","text":"画蓝鹊"}`, "steps": `{"type":"text","text":"画蓝鹊"}`}[entry.field], output, entry.user, entry.tools), nil)
			if recorder.Code != http.StatusOK {
				t.Fatalf("%s：状态 %d，响应 %s", entry.path, recorder.Code, recorder.Body.String())
			}
			// 没有内容的一轮发送时跳过
			return slices.DeleteFunc(service.last.Contents, func(content aistudio.Content) bool { return len(content.Parts) == 0 })
		}
		plain := replay(picture, finish)
		if len(plain) != 3 || plain[1].Parts[0].InlineData == nil {
			t.Fatalf("%s 没有来源：%+v", entry.path, plain)
		}
		if got := replay(picture, imageSourcesEvent(true, []string{"蓝鹊"}, nil, imageSourceA, imageSourceB), finish); !reflect.DeepEqual(got, plain) {
			t.Errorf("%s：历史\n%+v\n没有来源时\n%+v", entry.path, got, plain)
		}
	}
}

// TestGeminiImageGrounding Gemini 原生的流式与非流式：groundingMetadata 带 imageSearchQueries 与 image.imageUri，usageMetadata 带按模态的明细，字段名与官方 API
// 相同；上游没给的字段一个都不多
func TestGeminiImageGrounding(t *testing.T) {
	picture := aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/jpeg", Data: convertTestJPEG(t, 8)}}
	usage := aistudio.Usage{InputTokens: 12, OutputTokens: 1120, ToolTokens: 7, TotalTokens: 1139}
	detailed := usage
	detailed.Details = &aistudio.UsageDetails{
		Input:  []aistudio.ModalityTokens{{Modality: "TEXT", Tokens: 4}, {Modality: "IMAGE", Tokens: 8}},
		Output: []aistudio.ModalityTokens{{Modality: "IMAGE", Tokens: 1120}}, Tool: []aistudio.ModalityTokens{{Modality: "TEXT", Tokens: 7}},
	}
	inputOnly := usage
	inputOnly.Details = &aistudio.UsageDetails{Input: []aistudio.ModalityTokens{{Modality: "TEXT"}}}
	const counts = `"candidatesTokenCount":1120,%s"promptTokenCount":12,%s"thoughtsTokenCount":0,"toolUsePromptTokenCount":7,%s"totalTokenCount":1139`
	for _, test := range []struct {
		name             string
		grounding        aistudio.Event
		usage            aistudio.Usage
		metadata, tokens string
	}{
		{"都有", imageSourcesEvent(true, []string{"蓝鹊", "蓝鹊 飞行"}, nil, imageSourceA, imageSourceN), detailed,
			`{"groundingChunks":[{"image":{"domain":"p.example","imageUri":"https://p.example/a.jpg","sourceUri":"https://p.example/a","title":"图甲"}},` +
				`{"image":{"imageUri":"https://n.example/n.jpg","sourceUri":""}}],"imageSearchQueries":["蓝鹊","蓝鹊 飞行"]}`,
			fmt.Sprintf(counts, `"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}],`,
				`"promptTokensDetails":[{"modality":"TEXT","tokenCount":4},{"modality":"IMAGE","tokenCount":8}],`, `"toolUsePromptTokensDetails":[{"modality":"TEXT","tokenCount":7}],`)},
		{"只有输入明细", imageSourcesEvent(true, nil, nil, imageSourceB), inputOnly,
			`{"groundingChunks":[{"image":{"domain":"q.example","sourceUri":"https://q.example/b"}}]}`,
			fmt.Sprintf(counts, ``, `"promptTokensDetails":[{"modality":"TEXT","tokenCount":0}],`, ``)},
		{"都没给", imageSourcesEvent(false, nil, nil, imageSourceB), usage,
			`{"groundingChunks":[{"image":{"domain":"q.example","sourceUri":"https://q.example/b"}}]}`, fmt.Sprintf(counts, ``, ``, ``)},
	} {
		service := &imageEventsService{events: []aistudio.Event{picture, test.grounding, {Kind: aistudio.EventUsage, Usage: &test.usage}, {Kind: aistudio.EventFinish, FinishReason: "stop"}}}
		service.models = openAIImagesModels()
		handler := NewHandler(service, Config{APIKey: "sk-test"})
		for _, action := range []string{"generateContent", "streamGenerateContent?alt=sse"} {
			recorder := postJSON(t, handler, "/v1beta/models/"+imageOptionsNB3+":"+action, `{"contents":[{"role":"user","parts":[{"text":"画蓝鹊"}]}],"tools":[{"googleSearch":{"searchTypes":{"imageSearch":{}}}}]}`, nil)
			body := recorder.Body.String()
			if recorder.Code != http.StatusOK || strings.Count(body, `"groundingMetadata":`+test.metadata) != 1 || strings.Count(body, `"usageMetadata":{`+test.tokens+`}`) != 1 {
				t.Errorf("%s %s：状态 %d，响应 %s", test.name, action, recorder.Code, imageSourcesBase64.ReplaceAllString(body, `"data":"…"`))
			}
		}
	}
	// 其他入口的用量不带明细
	for _, entry := range []string{"chat", "responses", "messages", "interactions"} {
		send := func(value aistudio.Usage) string {
			service := &imageEventsService{events: []aistudio.Event{picture, {Kind: aistudio.EventUsage, Usage: &value}, {Kind: aistudio.EventFinish, FinishReason: "stop"}}}
			service.models = openAIImagesModels()
			_, raw := imageSourcesSend(t, NewHandler(service, Config{APIKey: "sk-test"}), entry, false, imageOptionsNB3)
			return normalizePlainGolden(raw)
		}
		if got, plain := send(detailed), send(usage); got != plain || strings.Contains(got, "TokensDetails") {
			t.Errorf("%s：\n%s\n没有明细时\n%s", entry, got, plain)
		}
	}
}

var imageSourcesBase64 = regexp.MustCompile(`"data":"[^"]*"`)

// TestMergeImageSearchQueries 多轮合并来源时图片搜索词去重后保留，不因合并丢掉
func TestMergeImageSearchQueries(t *testing.T) {
	base := aistudio.GroundingMetadata{WebSearchQueries: []string{"网页"}, ImageSearchQueries: []string{"甲"}}
	merged := mergeRoundGrounding(&base, aistudio.GroundingMetadata{ImageSearchQueries: []string{"甲", "乙"}})
	if !slices.Equal(merged.ImageSearchQueries, []string{"甲", "乙"}) || !slices.Equal(merged.WebSearchQueries, []string{"网页"}) || !slices.Equal(base.ImageSearchQueries, []string{"甲"}) {
		t.Errorf("合并后 %+v，之前 %+v", merged, base)
	}
	if merged := mergeRoundGrounding(&base, aistudio.GroundingMetadata{}); !slices.Equal(merged.ImageSearchQueries, []string{"甲"}) {
		t.Errorf("后一轮没有搜索词时 %+v", merged)
	}
}

// TestInteractionImageSourcesPending 待挂的来源只挂在图片与文字上，遇到别的内容、别的步骤或还没有步骤时留着；挂过的不再挂
func TestInteractionImageSourcesPending(t *testing.T) {
	sources := &interactionImageSources{}
	sources.add(imageSourcesEvent(true, nil, nil, imageSourceB))
	document := map[string]any{"type": "document"}
	sources.annotate(nil)
	sources.annotate([]map[string]any{{"type": "thought", "signature": "sig"}})
	sources.annotate([]map[string]any{{"type": "model_output", "content": []map[string]any{document}}})
	if len(sources.pending) != 1 || len(document) != 1 {
		t.Fatalf("留着 %d 个来源，内容 %v", len(sources.pending), document)
	}
	picture := map[string]any{"type": "image"}
	steps := []map[string]any{{"type": "model_output", "content": []map[string]any{document, picture}}}
	sources.annotate(steps)
	sources.add(imageSourcesEvent(true, nil, nil, imageSourceB, imageSourceA))
	sources.annotate(steps)
	want := []map[string]any{
		{"type": "url_citation", "url": "https://q.example/b"},
		{"type": "url_citation", "url": "https://p.example/a", "title": "图甲", "image_url": "https://p.example/a.jpg"},
	}
	if !reflect.DeepEqual(picture["annotations"], want) || len(document) != 1 {
		t.Errorf("图片的来源 %v，另一个内容 %v", picture["annotations"], document)
	}
	if event, ok := sources.rest(); ok {
		t.Errorf("挂完之后仍有 %+v", event)
	}
}
