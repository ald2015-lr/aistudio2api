package api

import (
	"encoding/json"
	"testing"
)

// TestOpenAITextContentJoinsWithNewline OpenAI Chat 与 Responses 的 system、developer 消息：字符串原样；数组的各段文本以换行拼接
// （照原项目 v0.3.18，原先首尾相连），空文本占位不算、不产生空行，各段末尾已有的换行保留（不去空白，多出一行空行）；含媒体时报错
func TestOpenAITextContentJoinsWithNewline(t *testing.T) {
	for _, test := range []struct {
		name, content, want, err string
	}{
		{name: "字符串", content: `"Be concise.\nAnswer briefly.\n"`, want: "Be concise.\nAnswer briefly.\n"},
		{name: "只有一段的数组", content: `[{"type":"text","text":"Be concise."}]`, want: "Be concise."},
		{name: "两段", content: `[{"type":"text","text":"a"},{"type":"text","text":"b"}]`, want: "a\nb"},
		{name: "空文本占位", content: `[{"type":"text","text":""},{"type":"text","text":"a"},{"type":"text","text":""},{"type":"text","text":"b"},{"type":"text","text":""}]`, want: "a\nb"},
		{name: "末尾已有换行", content: `[{"type":"text","text":"a\n"},{"type":"text","text":"b"}]`, want: "a\n\nb"},
		{name: "空白段照旧保留", content: `[{"type":"text","text":"a"},{"type":"text","text":" "},{"type":"text","text":"b"}]`, want: "a\n \nb"},
		{name: "空数组", content: `[]`, want: ""},
		{name: "null", content: `null`, want: ""},
		{name: "Responses developer 数组", content: `[{"type":"input_text","text":"Rule 1"},{"type":"input_text","text":"Rule 2"}]`, want: "Rule 1\nRule 2"},
		{name: "媒体", content: `[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]`, err: "system content must be text"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := openAITextContent(json.RawMessage(test.content))
			if test.err != "" {
				if err == nil || err.Error() != test.err {
					t.Fatalf("应返回 %q，得到 %q、%v", test.err, got, err)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("得到 %q、%v，期望 %q", got, err, test.want)
			}
		})
	}
}

// TestOpenAISystemArraysJoinedInRequests Chat 的 system、developer 消息与 Responses input 里的 developer 消息按换行拼接各段后，
// 多条系统消息之间照旧以换行拼接
func TestOpenAISystemArraysJoinedInRequests(t *testing.T) {
	var chat chatRequest
	if err := json.Unmarshal([]byte(`{"model":"m","messages":[`+
		`{"role":"system","content":[{"type":"text","text":"Rule 1"},{"type":"text","text":"Rule 2"}]},`+
		`{"role":"developer","content":"Rule 3"},`+
		`{"role":"user","content":"hi"}]}`), &chat); err != nil {
		t.Fatal(err)
	}
	request, err := chat.toGenerateRequest("chat-1")
	if err != nil || request.System != "Rule 1\nRule 2\nRule 3" {
		t.Fatalf("Chat 系统提示 %q，err=%v", request.System, err)
	}
	_, instructions, err := responsesContents(json.RawMessage(`[`+
		`{"role":"developer","content":[{"type":"input_text","text":"Rule 1"},{"type":"input_text","text":"Rule 2"}]},`+
		`{"role":"user","content":"hi"}]`), nil)
	if err != nil || len(instructions) != 1 || instructions[0] != "Rule 1\nRule 2" {
		t.Fatalf("Responses developer 消息 %q，err=%v", instructions, err)
	}
}
