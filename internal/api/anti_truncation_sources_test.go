package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 抗截断第 2 步（api）的多轮来源（docs/anti-truncation.md 3.10.3、第 5 节“第 2 步（api）”）：long- 续写的搜索来源与引用事件带轮次
// （aistudio.Event.Round），下标只指向这个事件自己的 Chunks。Gemini 非流式按轮次合并（后一轮的 ChunkIndices 偏移、WebSearchQueries 去重，
// 入口取最后一轮），流式逐事件写出、每个事件自洽；OpenAI 引用第 2 轮起不丢，合并了多轮时去掉完全相同的重复项。普通请求（只有第 0 轮）的
// 来源与引用输出与改动前逐字节相同（金样 testdata/anti_truncation_sources_plain.golden 在改动前的代码上生成）

// sourcesGrounding 返回一份搜索来源：uris 为来源列表，每个正文片段 [start, end) 指向 indices（本事件自己的下标）
func sourcesGrounding(uris []string, queries []string, entry string, supports ...aistudio.GroundingSupport) *aistudio.GroundingMetadata {
	metadata := &aistudio.GroundingMetadata{Supports: supports, WebSearchQueries: queries}
	for index, uri := range uris {
		metadata.Chunks = append(metadata.Chunks, aistudio.GroundingChunk{URI: uri, Title: fmt.Sprintf("来源%d", index), Source: "web"})
	}
	if entry != "" {
		metadata.SearchEntryPoint = &aistudio.SearchEntryPoint{RenderedContent: entry}
	}
	return metadata
}

// sourcesSupport 返回一个正文片段
func sourcesSupport(start, end int, indices ...int) aistudio.GroundingSupport {
	return aistudio.GroundingSupport{Segment: aistudio.GroundingSegment{StartIndex: start, EndIndex: end}, ChunkIndices: indices}
}

// plainSourcesReplies 为普通请求（只有第 0 轮）带来源的回复：同一轮里来源累积着发两次（第二次含第一次的来源，OpenAI 引用照原先逐事件追加，
// 有重复）、另带一条与来源重复的引用
func plainSourcesReplies() []struct {
	name   string
	events []aistudio.Event
} {
	first := sourcesGrounding([]string{"https://example.com/a"}, []string{"q1"}, "", sourcesSupport(0, 6, 0))
	second := sourcesGrounding([]string{"https://example.com/a", "https://example.com/b"}, []string{"q1", "q2"}, "<p>入口</p>",
		sourcesSupport(0, 6, 0), sourcesSupport(6, 12, 1))
	return []struct {
		name   string
		events []aistudio.Event
	}{
		{name: "累积的来源", events: []aistudio.Event{
			{Kind: aistudio.EventText, Text: "第一段，"},
			{Kind: aistudio.EventGrounding, Grounding: first},
			{Kind: aistudio.EventText, Text: "第二段。"},
			{Kind: aistudio.EventGrounding, Grounding: second},
			{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{InputTokens: 11, OutputTokens: 22, TotalTokens: 33}},
			{Kind: aistudio.EventFinish, FinishReason: "stop"},
		}},
		{name: "来源与引用", events: []aistudio.Event{
			{Kind: aistudio.EventText, Text: "第一段。"},
			{Kind: aistudio.EventGrounding, Grounding: first},
			{Kind: aistudio.EventCitation, Citation: &aistudio.Citation{URL: "https://example.com/a", Title: "来源0", Start: 0, End: 6}},
			{Kind: aistudio.EventCitation, Citation: &aistudio.Citation{URL: "https://example.com/a", Title: "来源0", Start: 0, End: 6}},
			{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{InputTokens: 11, OutputTokens: 22, TotalTokens: 33}},
			{Kind: aistudio.EventFinish, FinishReason: "stop"},
		}},
	}
}

// encryptedContent 为 Anthropic 搜索结果里每次不同的 encrypted_content
var encryptedContent = regexp.MustCompile(`"encrypted_content":"[^"]*"`)

// TestPlainSourcesUnchanged 普通请求（只有第 0 轮）的来源与引用在五种入口的流式与非流式下与改动前逐字节相同（不合并、不去重）
func TestPlainSourcesUnchanged(t *testing.T) {
	var builder strings.Builder
	for _, reply := range plainSourcesReplies() {
		for _, endpoint := range plainGoldenEndpoints {
			service := &sequenceService{modelListService: modelListService{models: longTestModels()}, replies: [][]aistudio.Event{reply.events}}
			recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), endpoint.path, endpoint.body, endpoint.header)
			builder.WriteString("=== " + reply.name + " " + endpoint.name + " " + http.StatusText(recorder.Code) + "\n")
			builder.WriteString(encryptedContent.ReplaceAllString(normalizePlainGolden(recorder.Body.String()), `"encrypted_content":"<E>"`))
			builder.WriteString("\n")
		}
	}
	got := builder.String()
	path := filepath.Join("testdata", "anti_truncation_sources_plain.golden")
	if *updatePlainGolden {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		gotLines, wantLines := strings.Split(got, "\n"), strings.Split(string(want), "\n")
		for index := range max(len(gotLines), len(wantLines)) {
			var gotLine, wantLine string
			if index < len(gotLines) {
				gotLine = gotLines[index]
			}
			if index < len(wantLines) {
				wantLine = wantLines[index]
			}
			if gotLine != wantLine {
				t.Fatalf("第 %d 行与金样不同:\n得到 %s\n期望 %s", index+1, gotLine, wantLine)
			}
		}
	}
}

// multiRoundSourcesReply 为 long- 续写合并了两轮的回复：第 0 轮的来源累积着发两次，第 1 轮（救援轮）另有自己的来源（下标从 0 起、只指向
// 本事件的 Chunks，片段位置已换算到合并正文），其中最后一个片段与第 0 轮的引用完全相同
func multiRoundSourcesReply() []aistudio.Event {
	round0 := sourcesGrounding([]string{"https://example.com/a"}, []string{"q1"}, "<p>入口一</p>", sourcesSupport(0, 12, 0))
	round0Again := sourcesGrounding([]string{"https://example.com/a"}, []string{"q1"}, "<p>入口一</p>", sourcesSupport(0, 12, 0))
	round1 := sourcesGrounding([]string{"https://example.com/b", "https://example.com/a"}, []string{"q1", "q2"}, "<p>入口二</p>",
		sourcesSupport(12, 24, 0), sourcesSupport(12, 24, 1), sourcesSupport(0, 12, 1))
	// 第 1 轮的 a 与第 0 轮的 a 是同一个来源（标题相同）
	round1.Chunks[1].Title = round0.Chunks[0].Title
	return []aistudio.Event{
		{Kind: aistudio.EventText, Text: "第一轮正文"},
		{Kind: aistudio.EventGrounding, Grounding: round0},
		{Kind: aistudio.EventGrounding, Grounding: round0Again},
		{Kind: aistudio.EventText, Text: "第二轮正文"},
		{Kind: aistudio.EventGrounding, Grounding: round1, Round: 1},
		{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{InputTokens: 11, OutputTokens: 22, TotalTokens: 33}},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}
}

// sourcesPost 发一个带 long- 的请求，返回响应体
func sourcesPost(t *testing.T, path string, body string, events []aistudio.Event) string {
	t.Helper()
	service := &sequenceService{modelListService: modelListService{models: longTestModels()}, replies: [][]aistudio.Event{events}}
	recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), path, body, nil)
	if recorder.Code != http.StatusOK {
		t.Fatalf("%s：状态 %d: %s", path, recorder.Code, recorder.Body.String())
	}
	return recorder.Body.String()
}

// TestAntiTruncationMultiRoundSourcesGemini Gemini 非流式按 Event.Round 合并多轮来源：每轮取最后一份，Chunks 依次追加，后一轮的
// groundingChunkIndices 加上之前各轮的来源数，webSearchQueries 去重，searchEntryPoint 取最后一轮；流式逐事件写出，每个事件的下标都指向
// 自己的 groundingChunks
func TestAntiTruncationMultiRoundSourcesGemini(t *testing.T) {
	body := sourcesPost(t, "/v1beta/models/long-gemini-3.8-flash:generateContent", `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, multiRoundSourcesReply())
	var response struct {
		Candidates []struct {
			GroundingMetadata struct {
				GroundingChunks []struct {
					Web struct{ URI string } `json:"web"`
				} `json:"groundingChunks"`
				GroundingSupports []struct {
					Segment struct {
						StartIndex, EndIndex int
					} `json:"segment"`
					GroundingChunkIndices []int `json:"groundingChunkIndices"`
				} `json:"groundingSupports"`
				WebSearchQueries []string `json:"webSearchQueries"`
				SearchEntryPoint struct {
					RenderedContent string `json:"renderedContent"`
				} `json:"searchEntryPoint"`
			} `json:"groundingMetadata"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal([]byte(body), &response); err != nil || len(response.Candidates) != 1 {
		t.Fatalf("响应 = %s（%v）", body, err)
	}
	metadata := response.Candidates[0].GroundingMetadata
	var uris []string
	for _, chunk := range metadata.GroundingChunks {
		uris = append(uris, chunk.Web.URI)
	}
	if !slices.Equal(uris, []string{"https://example.com/a", "https://example.com/b", "https://example.com/a"}) {
		t.Fatalf("合并后的来源列表 = %q，期望第 0 轮最后一份与第 1 轮依次追加", uris)
	}
	var supports []string
	for _, support := range metadata.GroundingSupports {
		supports = append(supports, fmt.Sprintf("%d-%d:%v", support.Segment.StartIndex, support.Segment.EndIndex, support.GroundingChunkIndices))
	}
	if !slices.Equal(supports, []string{"0-12:[0]", "12-24:[1]", "12-24:[2]", "0-12:[2]"}) {
		t.Fatalf("合并后的片段 = %q，期望第 1 轮的下标加上第 0 轮的来源数", supports)
	}
	if !slices.Equal(metadata.WebSearchQueries, []string{"q1", "q2"}) || metadata.SearchEntryPoint.RenderedContent != "<p>入口二</p>" {
		t.Fatalf("查询词 = %q 入口 = %q，期望去重、入口取最后一轮", metadata.WebSearchQueries, metadata.SearchEntryPoint.RenderedContent)
	}

	stream := sourcesPost(t, "/v1beta/models/long-gemini-3.8-flash:streamGenerateContent?alt=sse",
		`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, multiRoundSourcesReply())
	chunksSeen := 0
	for _, document := range sseData(t, stream) {
		for _, item := range listAt(document, "candidates") {
			candidate, _ := item.(map[string]any)
			grounding := mapAt(candidate, "groundingMetadata")
			if grounding == nil {
				continue
			}
			chunksSeen++
			chunks := listAt(grounding, "groundingChunks")
			for _, supportItem := range listAt(grounding, "groundingSupports") {
				support, _ := supportItem.(map[string]any)
				for _, index := range listAt(support, "groundingChunkIndices") {
					if value, _ := index.(float64); int(value) >= len(chunks) {
						t.Fatalf("流式的每个来源事件应自洽：下标 %v 超出本事件的 %d 个来源: %v", index, len(chunks), grounding)
					}
				}
			}
		}
	}
	if chunksSeen != 3 {
		t.Fatalf("流式应逐事件写出 3 份来源，得到 %d", chunksSeen)
	}
}

// openAIAnnotationURLs 读出 OpenAI Chat 响应（非流式为 message.annotations，流式为带 annotations 的块）里的引用地址
func openAIAnnotationURLs(t *testing.T, body string, stream bool) []string {
	t.Helper()
	var documents []map[string]any
	if stream {
		documents = sseData(t, body)
	} else {
		var document map[string]any
		if err := json.Unmarshal([]byte(body), &document); err != nil {
			t.Fatalf("响应不是 JSON: %s", body)
		}
		documents = []map[string]any{document}
	}
	var urls []string
	for _, document := range documents {
		for _, item := range listAt(document, "choices") {
			choice, _ := item.(map[string]any)
			holder := mapAt(choice, "message")
			if stream {
				holder = mapAt(choice, "delta")
			}
			for _, annotation := range listAt(holder, "annotations") {
				citation := mapAt(annotation, "url_citation")
				urls = append(urls, fmt.Sprintf("%v@%v-%v", citation["url"], citation["start_index"], citation["end_index"]))
			}
		}
	}
	return urls
}

// TestAntiTruncationMultiRoundCitations OpenAI 的引用第 2 轮起不丢（按每个事件自己的 Chunks 取下标），合并了多轮的结果去掉完全相同的重复项
// （流式与非流式、Responses 的 url_citation 同样）；只有一轮时照原先逐事件追加（重复照留，见 TestPlainSourcesUnchanged）
func TestAntiTruncationMultiRoundCitations(t *testing.T) {
	want := []string{"https://example.com/a@0-12", "https://example.com/b@12-24", "https://example.com/a@12-24"}
	for _, stream := range []bool{false, true} {
		body := `{"model":"long-gemini-3.8-flash","messages":[{"role":"user","content":"hi"}]}`
		if stream {
			body = `{"model":"long-gemini-3.8-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		}
		urls := openAIAnnotationURLs(t, sourcesPost(t, "/v1/chat/completions", body, multiRoundSourcesReply()), stream)
		if !slices.Equal(urls, want) {
			t.Fatalf("stream=%v：引用 = %q，期望第 2 轮的引用不丢、重复项去掉 %q", stream, urls, want)
		}
	}
	// 只有第 0 轮（普通 -online 请求与只有一轮的 long- 请求）：累积发两次的来源照原先逐事件追加，重复照留
	single := multiRoundSourcesReply()[:3]
	single = append(single, aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"})
	urls := openAIAnnotationURLs(t, sourcesPost(t, "/v1/chat/completions", `{"model":"long-gemini-3.8-flash","messages":[{"role":"user","content":"hi"}]}`, single), false)
	if !slices.Equal(urls, []string{"https://example.com/a@0-12", "https://example.com/a@0-12"}) {
		t.Fatalf("只有一轮时不应去重: %q", urls)
	}
	responses := sourcesPost(t, "/v1/responses", `{"model":"long-gemini-3.8-flash","input":"hi"}`, multiRoundSourcesReply())
	if count := strings.Count(responses, `"url":"https://example.com/a"`); count != 2 || !strings.Contains(responses, `"url":"https://example.com/b"`) {
		t.Fatalf("Responses 的引用应去掉完全相同的重复项（a 两处位置不同各留一条）: %s", responses)
	}
}
