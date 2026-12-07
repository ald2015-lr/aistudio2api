package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestGeminiOutputParts_MergeTextAndReasoning 合并相邻思考与相邻正文，思考后单独到达的签名挂到思考 part 上
func TestGeminiOutputParts_MergeTextAndReasoning(t *testing.T) {
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventReasoning, Text: "I think "},
		{Kind: aistudio.EventReasoning, Text: "therefore "},
		{Kind: aistudio.EventReasoning, Text: "I am."},
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig_abc123"},
		{Kind: aistudio.EventText, Text: "Hello "},
		{Kind: aistudio.EventText, Text: "world!"},
	}}, mediaOutput{})
	want := []map[string]any{
		{"text": "I think therefore I am.", "thought": true, "thoughtSignature": "sig_abc123"},
		{"text": "Hello world!"},
	}
	if !reflect.DeepEqual(parts, want) {
		t.Fatalf("合并结果 %+v，期望 %+v", parts, want)
	}
}

// TestGeminiOutputParts_TextOnly 连续正文合并为一个 part
func TestGeminiOutputParts_TextOnly(t *testing.T) {
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "Chunk 1 "},
		{Kind: aistudio.EventText, Text: "Chunk 2 "},
		{Kind: aistudio.EventText, Text: "Chunk 3"},
	}}, mediaOutput{})
	want := []map[string]any{{"text": "Chunk 1 Chunk 2 Chunk 3"}}
	if !reflect.DeepEqual(parts, want) {
		t.Fatalf("合并结果 %+v，期望 %+v", parts, want)
	}
}

// TestGeminiOutputParts_LeadingThoughtSignature 开头单独到达的签名挂到随后第一个未签名的 part 上
func TestGeminiOutputParts_LeadingThoughtSignature(t *testing.T) {
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig_pre"},
		{Kind: aistudio.EventReasoning, Text: "Thinking step."},
		{Kind: aistudio.EventText, Text: "Final text."},
	}}, mediaOutput{})
	want := []map[string]any{
		{"text": "Thinking step.", "thought": true, "thoughtSignature": "sig_pre"},
		{"text": "Final text."},
	}
	if !reflect.DeepEqual(parts, want) {
		t.Fatalf("前置签名 %+v，期望 %+v", parts, want)
	}
}

// TestGeminiOutputParts_LeadingSignatureTargets 前置签名挂到下一个未签名的 part（正文、转写、工具调用）；
// 下一个 part 自带签名时前置签名单独成 part 排在它前面，不覆盖已有签名
func TestGeminiOutputParts_LeadingSignatureTargets(t *testing.T) {
	call := aistudio.FunctionCall{ID: "call_1", Name: "lookup", Arguments: json.RawMessage(`{}`)}
	signedCall := call
	signedCall.ThoughtSignature = "sig-call"
	for _, test := range []struct {
		name  string
		event aistudio.Event
		want  []map[string]any
	}{
		{
			name:  "正文",
			event: aistudio.Event{Kind: aistudio.EventText, Text: "answer"},
			want:  []map[string]any{{"text": "answer", "thoughtSignature": "sig-a"}},
		},
		{
			name:  "转写",
			event: aistudio.Event{Kind: aistudio.EventText, Text: "hello", Transcript: &aistudio.TranscriptMetadata{Speaker: "A"}},
			want: []map[string]any{{
				"text": "hello", "transcriptionMetadata": map[string]any{"speaker": "A"}, "thoughtSignature": "sig-a",
			}},
		},
		{
			name:  "工具调用",
			event: aistudio.Event{Kind: aistudio.EventToolCall, ToolCall: &call},
			want: []map[string]any{{
				"functionCall":     map[string]any{"id": "call_1", "name": "lookup", "args": json.RawMessage(`{}`)},
				"thoughtSignature": "sig-a",
			}},
		},
		{
			name:  "自带签名的工具调用",
			event: aistudio.Event{Kind: aistudio.EventToolCall, ToolCall: &signedCall, ThoughtSignature: "sig-call"},
			want: []map[string]any{
				{"text": "", "thought": true, "thoughtSignature": "sig-a"},
				{
					"functionCall":     map[string]any{"id": "call_1", "name": "lookup", "args": json.RawMessage(`{}`)},
					"thoughtSignature": "sig-call",
				},
			},
		},
	} {
		parts := geminiOutputParts(generationResult{events: []aistudio.Event{
			{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-a"},
			test.event,
		}}, mediaOutput{})
		if !reflect.DeepEqual(parts, test.want) {
			t.Fatalf("%s: 前置签名 %+v，期望 %+v", test.name, parts, test.want)
		}
	}
}

// TestGeminiOutputParts_StandaloneThoughtSignatureFallback 没有可附着内容的签名用空思考 part 承载
func TestGeminiOutputParts_StandaloneThoughtSignatureFallback(t *testing.T) {
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig_only"},
	}}, mediaOutput{})
	want := []map[string]any{{"text": "", "thought": true, "thoughtSignature": "sig_only"}}
	if !reflect.DeepEqual(parts, want) {
		t.Fatalf("独立签名 %+v，期望 %+v", parts, want)
	}
}

// TestGeminiOutputParts_WithToolCall 思考后单独到达的签名留在思考 part 上，工具调用保持独立
func TestGeminiOutputParts_WithToolCall(t *testing.T) {
	call := aistudio.FunctionCall{ID: "call_1", Name: "get_weather", Arguments: json.RawMessage(`{"location":"Tokyo"}`)}
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventReasoning, Text: "Need weather for Tokyo."},
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig_call"},
		{Kind: aistudio.EventToolCall, ToolCall: &call},
	}}, mediaOutput{})
	if len(parts) != 2 {
		t.Fatalf("期望 2 个 part，得到 %d: %+v", len(parts), parts)
	}
	if parts[0]["thought"] != true || parts[0]["text"] != "Need weather for Tokyo." || parts[0]["thoughtSignature"] != "sig_call" {
		t.Fatalf("思考 part: %+v", parts[0])
	}
	if parts[1]["functionCall"] == nil || parts[1]["thoughtSignature"] != nil {
		t.Fatalf("工具调用 part: %+v", parts[1])
	}
}

// TestGeminiOutputParts_SignedDeltasMerge 相邻两段各带签名时仍合并为一个 part，签名取最后一个；
// 原先按签名拆成两个 part，new-api、SillyTavern 拼接时句子中间断行
func TestGeminiOutputParts_SignedDeltasMerge(t *testing.T) {
	for _, kind := range []aistudio.EventKind{aistudio.EventText, aistudio.EventReasoning} {
		parts := geminiOutputParts(generationResult{events: []aistudio.Event{
			{Kind: kind, Text: "first", ThoughtSignature: "sig-a"},
			{Kind: kind, Text: "second", ThoughtSignature: "sig-b"},
		}}, mediaOutput{})
		if len(parts) != 1 || parts[0]["text"] != "firstsecond" || parts[0]["thoughtSignature"] != "sig-b" {
			t.Fatalf("kind=%s: 带签名的增量 %+v", kind, parts)
		}
	}
}

// TestGeminiOutputParts_SignedPartMerging 带签名与不带签名的增量都并入同一个 part，签名取最后一个
func TestGeminiOutputParts_SignedPartMerging(t *testing.T) {
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "a"},
		{Kind: aistudio.EventText, Text: "b", ThoughtSignature: "sig-b"},
		{Kind: aistudio.EventText, Text: "c"},
		{Kind: aistudio.EventText, Text: "d", ThoughtSignature: "sig-d"},
	}}, mediaOutput{})
	want := []map[string]any{{"text": "abcd", "thoughtSignature": "sig-d"}}
	if !reflect.DeepEqual(parts, want) {
		t.Fatalf("合并结果 %+v，期望 %+v", parts, want)
	}
}

// TestGeminiOutputParts_EveryChunkSigned gemini-4 给每个正文分片都带签名（各不相同、重复同一个、正文之间夹着
// 只带签名的分片）时正文仍是一个 part，客户端拼接后不会在句子中间断行
func TestGeminiOutputParts_EveryChunkSigned(t *testing.T) {
	chunks := []string{"六", "月的云海市，", "随着最后一门外语考试结束", "的铃声敲响，", "走出", "考场时，", "这两", "年里。"}
	joined := strings.Join(chunks, "")
	for _, test := range []struct {
		name      string
		events    func() []aistudio.Event
		signature string
	}{
		{name: "各不相同", signature: "sig-7", events: func() []aistudio.Event {
			var events []aistudio.Event
			for index, chunk := range chunks {
				events = append(events, aistudio.Event{Kind: aistudio.EventText, Text: chunk, ThoughtSignature: "sig-" + string(rune('0'+index))})
			}
			return events
		}},
		{name: "重复同一个", signature: "same", events: func() []aistudio.Event {
			var events []aistudio.Event
			for _, chunk := range chunks {
				events = append(events, aistudio.Event{Kind: aistudio.EventText, Text: chunk, ThoughtSignature: "same"})
			}
			return events
		}},
		{name: "夹着只带签名的分片", signature: "sig-7", events: func() []aistudio.Event {
			var events []aistudio.Event
			for index, chunk := range chunks {
				events = append(events,
					aistudio.Event{Kind: aistudio.EventText, Text: chunk},
					aistudio.Event{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-" + string(rune('0'+index))})
			}
			return events
		}},
		{name: "思考之后", signature: "sig-7", events: func() []aistudio.Event {
			events := []aistudio.Event{
				{Kind: aistudio.EventReasoning, Text: "想一想", ThoughtSignature: "r-0"},
				{Kind: aistudio.EventReasoning, Text: "再想想", ThoughtSignature: "r-1"},
			}
			for index, chunk := range chunks {
				events = append(events, aistudio.Event{Kind: aistudio.EventText, Text: chunk, ThoughtSignature: "sig-" + string(rune('0'+index))})
			}
			return events
		}},
	} {
		parts := geminiOutputParts(generationResult{events: test.events()}, mediaOutput{})
		var texts []string
		for _, part := range parts {
			if part["thought"] == true {
				continue
			}
			text, _ := part["text"].(string)
			texts = append(texts, text)
		}
		if len(texts) != 1 || texts[0] != joined {
			t.Fatalf("%s: 正文 part %q，期望一个 %q；parts=%+v", test.name, texts, joined, parts)
		}
		if last := parts[len(parts)-1]; last["thoughtSignature"] != test.signature {
			t.Fatalf("%s: 正文签名 %v，期望 %s", test.name, last["thoughtSignature"], test.signature)
		}
		if test.name == "思考之后" && (len(parts) != 2 || parts[0]["text"] != "想一想再想想" || parts[0]["thoughtSignature"] != "r-1") {
			t.Fatalf("思考 part %+v", parts)
		}
	}
}

// TestGeminiOutputParts_CitationKeepsMerging 正文中途到达的引用、搜索来源与用量不产生 part，也不打断正文合并
func TestGeminiOutputParts_CitationKeepsMerging(t *testing.T) {
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "六"},
		{Kind: aistudio.EventCitation, Citation: &aistudio.Citation{URL: "https://example.com"}},
		{Kind: aistudio.EventGrounding, Grounding: &aistudio.GroundingMetadata{}},
		{Kind: aistudio.EventText, Text: "月"},
		{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{TotalTokens: 1}},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}, mediaOutput{})
	want := []map[string]any{{"text": "六月"}}
	if !reflect.DeepEqual(parts, want) {
		t.Fatalf("合并结果 %+v，期望 %+v", parts, want)
	}
}

// TestGeminiOutputParts_PartBreaksMerging 工具调用与媒体之后的正文另起一个 part，之后单独到达的签名单独成 part
func TestGeminiOutputParts_PartBreaksMerging(t *testing.T) {
	call := aistudio.FunctionCall{ID: "call_1", Name: "lookup", Arguments: json.RawMessage(`{}`)}
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "before"},
		{Kind: aistudio.EventToolCall, ToolCall: &call},
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-after-call"},
		{Kind: aistudio.EventText, Text: "after"},
	}}, mediaOutput{})
	want := []map[string]any{
		{"text": "before"},
		{"functionCall": map[string]any{"id": "call_1", "name": "lookup", "args": json.RawMessage(`{}`)}},
		{"text": "", "thought": true, "thoughtSignature": "sig-after-call"},
		{"text": "after"},
	}
	if !reflect.DeepEqual(parts, want) {
		t.Fatalf("合并结果 %+v，期望 %+v", parts, want)
	}
}

// TestGeminiOutputParts_LeadingSignatureKeepsMerging 前置签名不打断随后正文与思考的合并：
// 随后的 part 合并完已带签名（带签名的增量或单独到达的签名）时前置签名单独成 part，正文仍是一个 part，
// 否则 SillyTavern 等客户端拼接时句子中间会多出空行
func TestGeminiOutputParts_LeadingSignatureKeepsMerging(t *testing.T) {
	leading := aistudio.Event{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-a"}
	for _, test := range []struct {
		name   string
		events []aistudio.Event
		want   []map[string]any
	}{
		{
			name: "带签名的正文增量",
			events: []aistudio.Event{
				leading,
				{Kind: aistudio.EventText, Text: "Hello "},
				{Kind: aistudio.EventText, Text: "world", ThoughtSignature: "sig-b"},
				{Kind: aistudio.EventText, Text: "!"},
			},
			want: []map[string]any{
				{"text": "", "thought": true, "thoughtSignature": "sig-a"},
				{"text": "Hello world!", "thoughtSignature": "sig-b"},
			},
		},
		{
			name: "正文中间单独到达的签名",
			events: []aistudio.Event{
				leading,
				{Kind: aistudio.EventText, Text: "Hello "},
				{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-b"},
				{Kind: aistudio.EventText, Text: "world!"},
			},
			want: []map[string]any{
				{"text": "", "thought": true, "thoughtSignature": "sig-a"},
				{"text": "Hello world!", "thoughtSignature": "sig-b"},
			},
		},
		{
			name: "带签名的思考增量",
			events: []aistudio.Event{
				leading,
				{Kind: aistudio.EventReasoning, Text: "step 1 "},
				{Kind: aistudio.EventReasoning, Text: "step 2", ThoughtSignature: "sig-b"},
				{Kind: aistudio.EventText, Text: "answer"},
			},
			want: []map[string]any{
				{"text": "", "thought": true, "thoughtSignature": "sig-a"},
				{"text": "step 1 step 2", "thought": true, "thoughtSignature": "sig-b"},
				{"text": "answer"},
			},
		},
		{
			name: "未签名的正文",
			events: []aistudio.Event{
				leading,
				{Kind: aistudio.EventText, Text: "Hello "},
				{Kind: aistudio.EventText, Text: "world!"},
				{Kind: aistudio.EventFinish, FinishReason: "STOP"},
			},
			want: []map[string]any{{"text": "Hello world!", "thoughtSignature": "sig-a"}},
		},
	} {
		parts := geminiOutputParts(generationResult{events: test.events}, mediaOutput{})
		if !reflect.DeepEqual(parts, test.want) {
			t.Fatalf("%s: 前置签名 %+v，期望 %+v", test.name, parts, test.want)
		}
	}
}

// TestGeminiOutputParts_PendingSignature 前置签名遇到自带签名的 part 时单独成 part，两份签名都保留
func TestGeminiOutputParts_PendingSignature(t *testing.T) {
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-a"},
		{Kind: aistudio.EventReasoning, Text: "reason", ThoughtSignature: "sig-b"},
		{Kind: aistudio.EventText, Text: "answer"},
	}}, mediaOutput{})
	want := []map[string]any{
		{"text": "", "thought": true, "thoughtSignature": "sig-a"},
		{"text": "reason", "thought": true, "thoughtSignature": "sig-b"},
		{"text": "answer"},
	}
	if !reflect.DeepEqual(parts, want) {
		t.Fatalf("前置签名 %+v，期望 %+v", parts, want)
	}
}

// TestGeminiOutputParts_TrailingSignatures 正文之后单独到达的签名挂到正文 part 上，前一个签名被替换，不另成 part
func TestGeminiOutputParts_TrailingSignatures(t *testing.T) {
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "answer", ThoughtSignature: "sig-a"},
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-b"},
	}}, mediaOutput{})
	want := []map[string]any{{"text": "answer", "thoughtSignature": "sig-b"}}
	if !reflect.DeepEqual(parts, want) {
		t.Fatalf("尾部签名 %+v，期望 %+v", parts, want)
	}
}

// TestGeminiOutputParts_LeadingSignatures 连续多个前置签名按原顺序各成一个 part，不挂到随后的内容上
func TestGeminiOutputParts_LeadingSignatures(t *testing.T) {
	parts := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-a"},
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-b"},
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-c"},
		{Kind: aistudio.EventText, Text: "answer"},
	}}, mediaOutput{})
	want := []map[string]any{
		{"text": "", "thought": true, "thoughtSignature": "sig-a"},
		{"text": "", "thought": true, "thoughtSignature": "sig-b"},
		{"text": "", "thought": true, "thoughtSignature": "sig-c"},
		{"text": "answer"},
	}
	if !reflect.DeepEqual(parts, want) {
		t.Fatalf("连续前置签名 %+v，期望 %+v", parts, want)
	}
}

// TestGeminiOutputParts_SignedAudio 带签名的 PCM 音频片段不合并，各自保留签名
func TestGeminiOutputParts_SignedAudio(t *testing.T) {
	var result generationResult
	for _, signature := range []string{"audio-a", "audio-b"} {
		if err := result.apply(aistudio.Event{Kind: aistudio.EventMedia, ThoughtSignature: signature, Media: &aistudio.Media{MIME: "audio/l16;rate=24000", Data: []byte{1, 2}}}); err != nil {
			t.Fatal(err)
		}
	}
	parts := geminiOutputParts(result, mediaOutput{})
	if len(parts) != 2 || parts[0]["thoughtSignature"] != "audio-a" || parts[1]["thoughtSignature"] != "audio-b" {
		t.Fatalf("带签名的音频 %+v", parts)
	}
}

// TestGenerationResultAudioMerge 只有前后都不带签名的 PCM（audio/l16）片段按到达顺序拼接
func TestGenerationResultAudioMerge(t *testing.T) {
	for _, test := range []struct {
		name       string
		mime       string
		signatures [2]string
		merged     bool
	}{
		{name: "PCM", mime: "audio/l16;rate=24000", merged: true},
		{name: "PCM 大写", mime: "audio/L16;codec=pcm;rate=24000", merged: true},
		{name: "MP3", mime: "audio/mpeg"},
		{name: "WAV", mime: "audio/wav"},
		{name: "前一片带签名", mime: "audio/l16;rate=24000", signatures: [2]string{"sig-a", ""}},
		{name: "后一片带签名", mime: "audio/l16;rate=24000", signatures: [2]string{"", "sig-b"}},
	} {
		var result generationResult
		for index, data := range [][]byte{{1, 2}, {3, 4}} {
			event := aistudio.Event{Kind: aistudio.EventMedia, ThoughtSignature: test.signatures[index], Media: &aistudio.Media{MIME: test.mime, Data: data}}
			if err := result.apply(event); err != nil {
				t.Fatal(err)
			}
		}
		if test.merged {
			if len(result.events) != 1 || len(result.media) != 1 ||
				!reflect.DeepEqual(result.events[0].Media.Data, []byte{1, 2, 3, 4}) || !reflect.DeepEqual(result.media[0].Data, []byte{1, 2, 3, 4}) {
				t.Fatalf("%s: 应合并为一片，事件 %+v 媒体 %+v", test.name, result.events, result.media)
			}
			continue
		}
		if len(result.events) != 2 || len(result.media) != 2 ||
			result.events[0].ThoughtSignature != test.signatures[0] || result.events[1].ThoughtSignature != test.signatures[1] {
			t.Fatalf("%s: 应保持两片，事件 %+v 媒体 %+v", test.name, result.events, result.media)
		}
	}
}

// TestGeminiStreamStandaloneSignature 流式响应中的独立签名以空思考 part 发出（SSE 与 JSON 数组两种写法）
func TestGeminiStreamStandaloneSignature(t *testing.T) {
	events := []aistudio.Event{
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-a"},
		{Kind: aistudio.EventText, Text: "answer"},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	for _, query := range []string{"?alt=sse", ""} {
		handler := NewHandler(&scriptedService{events: events}, Config{APIKey: "sk-test"})
		recorder := postJSON(t, handler, "/v1beta/models/test-model:streamGenerateContent"+query, body, nil)
		if recorder.Code != http.StatusOK {
			t.Fatalf("query=%q: status=%d body=%s", query, recorder.Code, recorder.Body.String())
		}
		var chunks []map[string]any
		if query == "" {
			if err := json.Unmarshal(recorder.Body.Bytes(), &chunks); err != nil {
				t.Fatalf("JSON 数组无法解析: %v %s", err, recorder.Body.String())
			}
		} else {
			for _, frame := range strings.Split(recorder.Body.String(), "\n\n") {
				data, ok := strings.CutPrefix(strings.TrimSpace(frame), "data: ")
				if !ok {
					continue
				}
				var chunk map[string]any
				if err := json.Unmarshal([]byte(data), &chunk); err != nil {
					t.Fatalf("SSE 帧无法解析: %v %s", err, data)
				}
				chunks = append(chunks, chunk)
			}
			// SSE 默认开启数据型心跳：响应头提交时先有一块空文本心跳，这里只看内容帧
			chunks = withoutGeminiHeartbeats(t, chunks)
		}
		if len(chunks) == 0 {
			t.Fatalf("query=%q: 没有输出帧: %s", query, recorder.Body.String())
		}
		want := map[string]any{"text": "", "thought": true, "thoughtSignature": "sig-a"}
		if part := geminiChunkPart(chunks[0]); !reflect.DeepEqual(part, want) {
			t.Fatalf("query=%q: 独立签名帧 %+v，期望 %+v", query, part, want)
		}
	}
}

// geminiChunkPart 取出流式帧中第一个 candidate 的第一个 part
func geminiChunkPart(chunk map[string]any) map[string]any {
	candidates, _ := chunk["candidates"].([]any)
	if len(candidates) == 0 {
		return nil
	}
	candidate, _ := candidates[0].(map[string]any)
	content, _ := candidate["content"].(map[string]any)
	parts, _ := content["parts"].([]any)
	if len(parts) == 0 {
		return nil
	}
	part, _ := parts[0].(map[string]any)
	return part
}

// TestGeminiSignaturePartRoundTrip 输出的空思考签名 part 回传时还原为纯签名 Part，正文 part 的签名原样保留
func TestGeminiSignaturePartRoundTrip(t *testing.T) {
	output := geminiOutputParts(generationResult{events: []aistudio.Event{
		{Kind: aistudio.EventThoughtSignature, ThoughtSignature: "sig-b"},
		{Kind: aistudio.EventText, Text: "answer", ThoughtSignature: "sig-a"},
	}}, mediaOutput{})
	raw, err := json.Marshal(output)
	if err != nil {
		t.Fatal(err)
	}
	var input []geminiPart
	if err := json.Unmarshal(raw, &input); err != nil {
		t.Fatal(err)
	}
	parts, hasResult, err := mapGeminiParts(input)
	if err != nil {
		t.Fatal(err)
	}
	want := []aistudio.Part{{ThoughtSignature: "sig-b"}, {Text: "answer", ThoughtSignature: "sig-a"}}
	if hasResult || !reflect.DeepEqual(parts, want) {
		t.Fatalf("回传解析 %+v，期望 %+v", parts, want)
	}
}

// TestGeminiEmptyThoughtSignatureInput 请求历史里只带签名的空思考 part 还原为纯签名 Part 交给上游
func TestGeminiEmptyThoughtSignatureInput(t *testing.T) {
	service := &scriptedService{events: []aistudio.Event{{Kind: aistudio.EventText, Text: "ok"}, {Kind: aistudio.EventFinish, FinishReason: "stop"}}}
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	body := `{"contents":[
		{"role":"user","parts":[{"text":"hi"}]},
		{"role":"model","parts":[{"text":"","thought":true,"thoughtSignature":"sig-a"},{"text":"answer"}]},
		{"role":"user","parts":[{"text":"next"}]}
	]}`
	recorder := postJSON(t, handler, "/v1beta/models/test-model:generateContent", body, nil)
	if recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if len(service.last.Contents) != 3 {
		t.Fatalf("对话轮次 %+v", service.last.Contents)
	}
	want := []aistudio.Part{{ThoughtSignature: "sig-a"}, {Text: "answer"}}
	if got := service.last.Contents[1].Parts; !reflect.DeepEqual(got, want) {
		t.Fatalf("模型轮 parts %+v，期望 %+v", got, want)
	}
}

// TestGeminiGroundingEmptyChunkIndicesOmitted Gemini 输出的 groundingSupports 里没有来源下标的条目（上游没给，或给了空数组）
// 省略 groundingChunkIndices，不再输出 null 或 []，与官方 API 省略空的 repeated 字段一致；有下标的照常输出。非流式、SSE 流式与
// JSON 数组流式三种写法相同
func TestGeminiGroundingEmptyChunkIndicesOmitted(t *testing.T) {
	events := []aistudio.Event{
		{Kind: aistudio.EventText, Text: "Hello world"},
		{Kind: aistudio.EventGrounding, Grounding: &aistudio.GroundingMetadata{
			Chunks: []aistudio.GroundingChunk{{Source: "web", URI: "https://example.com/a", Title: "A"}},
			Supports: []aistudio.GroundingSupport{
				{Segment: aistudio.GroundingSegment{EndIndex: 5, Text: "Hello"}},
				{Segment: aistudio.GroundingSegment{StartIndex: 6, EndIndex: 11, Text: "world"}, ChunkIndices: []int{}},
				{Segment: aistudio.GroundingSegment{EndIndex: 11, Text: "Hello world"}, ChunkIndices: []int{0}, ConfidenceScores: []float64{0.9}},
			},
		}},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}
	body := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	for _, path := range []string{
		"/v1beta/models/test-model:generateContent",
		"/v1beta/models/test-model:streamGenerateContent?alt=sse",
		"/v1beta/models/test-model:streamGenerateContent",
	} {
		handler := NewHandler(&scriptedService{events: events}, Config{APIKey: "sk-test"})
		recorder := postJSON(t, handler, path, body, nil)
		raw := recorder.Body.String()
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", path, recorder.Code, raw)
		}
		if strings.Contains(raw, `"groundingChunkIndices":null`) || strings.Contains(raw, `"groundingChunkIndices":[]`) {
			t.Fatalf("%s: 空的 groundingChunkIndices 不应输出：%s", path, raw)
		}
		var chunks []map[string]json.RawMessage
		switch {
		case strings.HasSuffix(path, ":generateContent"):
			var response map[string]json.RawMessage
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatalf("%s: 响应无法解析: %v %s", path, err, raw)
			}
			chunks = append(chunks, response)
		case strings.HasSuffix(path, "?alt=sse"):
			for _, frame := range strings.Split(raw, "\n\n") {
				if data, ok := strings.CutPrefix(strings.TrimSpace(frame), "data: "); ok {
					var chunk map[string]json.RawMessage
					if err := json.Unmarshal([]byte(data), &chunk); err != nil {
						t.Fatalf("%s: SSE 帧无法解析: %v %s", path, err, data)
					}
					chunks = append(chunks, chunk)
				}
			}
		default:
			if err := json.Unmarshal(recorder.Body.Bytes(), &chunks); err != nil {
				t.Fatalf("%s: JSON 数组无法解析: %v %s", path, err, raw)
			}
		}
		var supports []map[string]json.RawMessage
		for _, chunk := range chunks {
			var candidates []struct {
				GroundingMetadata *struct {
					GroundingSupports []map[string]json.RawMessage `json:"groundingSupports"`
				} `json:"groundingMetadata"`
			}
			if err := json.Unmarshal(chunk["candidates"], &candidates); err == nil && len(candidates) > 0 && candidates[0].GroundingMetadata != nil {
				supports = append(supports, candidates[0].GroundingMetadata.GroundingSupports...)
			}
		}
		if len(supports) != 3 {
			t.Fatalf("%s: groundingSupports 共 %d 条，期望 3：%s", path, len(supports), raw)
		}
		for index, support := range supports[:2] {
			if _, ok := support["groundingChunkIndices"]; ok || support["segment"] == nil {
				t.Fatalf("%s: 第 %d 条没有来源下标，应只有 segment、不带 groundingChunkIndices：%v", path, index, support)
			}
		}
		if indices := string(supports[2]["groundingChunkIndices"]); indices != "[0]" || string(supports[2]["confidenceScores"]) != "[0.9]" {
			t.Fatalf("%s: 有来源下标的条目 groundingChunkIndices=%s confidenceScores=%s", path, indices, supports[2]["confidenceScores"])
		}
	}
}
