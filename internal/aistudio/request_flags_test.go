package aistudio

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// TestRequestFlags 请求形态标志（账本 req_flags）：按固定顺序给出 functions、required、google、schema、long、full、wrap、no_tools、
// ask_search、ask_url、tool_followup、tool_history；tool_choice=none 时函数与 Google 工具都不发往上游，按 no_tools 记
func TestRequestFlags(t *testing.T) {
	user := func(text string) []Content { return []Content{{Role: RoleUser, Parts: []Part{{Text: text}}}} }
	lookup := []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}
	for _, test := range []struct {
		name    string
		request GenerateRequest
		options RequestFlagOptions
		want    []string
	}{
		{name: "纯文本", request: GenerateRequest{Contents: user("写一首诗")}, want: []string{"no_tools"}},
		{name: "long 前缀已按开关清除时按别名记", request: GenerateRequest{Contents: user("hi"), Alias: &RequestAlias{Long: true}},
			want: []string{"long", "no_tools"}},
		{name: "long 与 full、包裹", request: GenerateRequest{Contents: user("hi"), LongOutput: true},
			options: RequestFlagOptions{Full: true, Wrap: true}, want: []string{"long", "full", "wrap", "no_tools"}},
		{name: "函数与必须调用", request: GenerateRequest{Contents: user("hi"), Tools: Tools{Functions: lookup, ToolConfig: ToolConfig{Mode: "required"}}},
			want: []string{"functions", "required"}},
		{name: "tool_choice=none 不算带函数", request: GenerateRequest{Contents: user("hi"), Tools: Tools{Functions: lookup, ToolConfig: ToolConfig{Mode: "none"}}},
			want: []string{"no_tools"}},
		{name: "Google 工具与结构化输出", request: GenerateRequest{Contents: user("hi"), Tools: Tools{Google: []string{"google_search"}},
			Config: GenerationConfig{ResponseMIMEType: "application/json"}}, want: []string{"google", "schema"}},
		{name: "中文联网词语", request: GenerateRequest{Contents: user("帮我联网查查今天的天气")}, want: []string{"no_tools", "ask_search"}},
		{name: "中文搜一下", request: GenerateRequest{Contents: user("你搜一下这个人是谁")}, want: []string{"no_tools", "ask_search"}},
		{name: "系统提示里的联网要求", request: GenerateRequest{System: "你可以浏览网页获取最新消息", Contents: user("你好")},
			want: []string{"no_tools", "ask_search"}},
		{name: "英文词语不分大小写", request: GenerateRequest{Contents: user("Please Search The Web for the latest news")},
			want: []string{"no_tools", "ask_search"}},
		{name: "英文 real-time", request: GenerateRequest{Contents: user("give me real-time prices")}, want: []string{"no_tools", "ask_search"}},
		{name: "反例：browser 不是 browse", request: GenerateRequest{Contents: user("my browser crashed, how to fix it")}, want: []string{"no_tools"}},
		{name: "反例：搜索引擎原理", request: GenerateRequest{Contents: user("讲讲搜索引擎的原理")}, want: []string{"no_tools"}},
		{name: "反例：只看最后一条用户消息", request: GenerateRequest{Contents: []Content{
			{Role: RoleUser, Parts: []Part{{Text: "请联网搜一下"}}}, {Role: RoleAssistant, Parts: []Part{{Text: "好的"}}},
			{Role: RoleUser, Parts: []Part{{Text: "算了，直接写诗"}}},
		}}, want: []string{"no_tools"}},
		{name: "链接", request: GenerateRequest{Contents: user("总结 https://example.com/a 的内容")}, want: []string{"no_tools", "ask_url"}},
		{name: "开了读网页不算", request: GenerateRequest{Contents: user("总结 https://example.com/a"), Tools: Tools{Google: []string{"url_context"}}},
			want: []string{"google"}},
		{name: "历史里有函数调用", request: GenerateRequest{Contents: []Content{
			{Role: RoleUser, Parts: []Part{{Text: "查一下"}}},
			{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{Name: "lookup"}}}},
			{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{Name: "lookup"}}}},
			{Role: RoleUser, Parts: []Part{{Text: "继续"}}},
		}}, want: []string{"no_tools", "tool_followup", "tool_history"}},
		{name: "工具已经用完、另问一句", request: GenerateRequest{Contents: []Content{
			{Role: RoleUser, Parts: []Part{{Text: "查一下"}}},
			{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{Name: "lookup"}}}},
			{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{Name: "lookup"}}}},
			{Role: RoleAssistant, Parts: []Part{{Text: "查到了"}}},
			{Role: RoleUser, Parts: []Part{{Text: "谢谢"}}},
		}}, want: []string{"no_tools", "tool_history"}},
	} {
		if got := RequestFlags(test.request, test.options); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s：标志 = %v，期望 %v", test.name, got, test.want)
		}
	}
	// 只给出标志，不带命中的文字
	for _, flag := range RequestFlags(GenerateRequest{Contents: user("请联网搜一下 https://example.com/secret")}, RequestFlagOptions{}) {
		if strings.Contains(flag, "联网") || strings.Contains(flag, "example.com") {
			t.Fatalf("标志里不应出现请求原文：%q", flag)
		}
	}
}

// TestToolFollowUp 工具续调的判断：从最后一条内容往前看，先遇到函数结果、还没有遇到模型消息。结果之后的图片、系统消息与用户文字不影响，
// 结果与文字在同一条消息里也算；结果之后有模型消息（答完、预填充）、只有调用还没有结果、没有内容时不算
func TestToolFollowUp(t *testing.T) {
	text := func(role Role, value string) Content { return Content{Role: role, Parts: []Part{{Text: value}}} }
	call := Content{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{Name: "lookup"}}}}
	result := Content{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{Name: "lookup"}}}}
	ask := text(RoleUser, "查一下")
	for _, test := range []struct {
		name     string
		contents []Content
		want     bool
	}{
		{name: "没有内容"},
		{name: "只有用户消息", contents: []Content{ask}},
		{name: "最后一条是结果", contents: []Content{ask, call, result}, want: true},
		{name: "第二轮调用的结果", contents: []Content{ask, call, result, call, result}, want: true},
		{name: "结果之后是从结果里取出的图片", contents: []Content{ask, call, result,
			{Role: RoleUser, Parts: []Part{{Text: "图片"}, {InlineData: &Blob{MIME: "image/png", Data: []byte("png")}}}}}, want: true},
		{name: "结果之后是系统消息、又是用户文字", contents: []Content{ask, call, result,
			{Role: RoleUser, Parts: []Part{{Text: SystemReminderOpen + "简短" + SystemReminderClose}}, FromSystem: true}, text(RoleUser, "继续")}, want: true},
		{name: "结果与文字在同一条用户消息里，结果在前", contents: []Content{ask, call,
			{Role: RoleUser, Parts: []Part{{FunctionResult: &FunctionResult{Name: "lookup"}}, {Text: "继续"}}}}, want: true},
		{name: "结果与文字在同一条用户消息里，文字在前", contents: []Content{ask, call,
			{Role: RoleUser, Parts: []Part{{Text: "继续"}, {FunctionResult: &FunctionResult{Name: "lookup"}}}}}, want: true},
		{name: "只有调用、还没有结果", contents: []Content{ask, call}},
		{name: "调用之后没有给结果、另问一句", contents: []Content{ask, call, text(RoleUser, "算了")}},
		{name: "结果之后模型已经答完", contents: []Content{ask, call, result, text(RoleAssistant, "查到了"), text(RoleUser, "谢谢")}},
		{name: "结果之后客户端预填充", contents: []Content{ask, call, result, text(RoleAssistant, "结论是")}},
		{name: "预填充后面补了请模型接着写的用户消息", contents: AppendPrefillContinuation([]Content{ask, call, result, text(RoleAssistant, "结论是")})},
	} {
		if got := ToolFollowUp(test.contents); got != test.want {
			t.Errorf("%s：工具续调 = %t，期望 %t", test.name, got, test.want)
		}
	}
}
