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

// TestTextToolFollowUp 用文字协议调工具的客户端送回的结果：Cline、Roo Code、Kilo Code 的“[工具名 for '参数'] Result:”（要求最后一条模型消息里
// 有这个工具完整的开始标签；用户另写的反馈排在开头之前时跳过反馈）与没有调用工具时的提醒，Cherry Studio 一类的 <tool_use> 与 <tool_use_result>。普通对话里出现相似的文字不算
func TestTextToolFollowUp(t *testing.T) {
	text := func(role Role, value string) Content { return Content{Role: role, Parts: []Part{{Text: value}}} }
	ask := text(RoleUser, "<task>修一下 main.go</task>")
	readCall := text(RoleAssistant, "先看文件。\n<read_file>\n<path>main.go</path>\n</read_file>")
	runCall := text(RoleAssistant, "<execute_command>\n<command>go test ./...</command>\n<requires_approval>false</requires_approval>\n</execute_command>")
	readResult := Content{Role: RoleUser, Parts: []Part{{Text: "[read_file for 'main.go'] Result:"}, {Text: "package main"},
		{Text: "<environment_details>\n# Current Time\n</environment_details>"}}}
	for _, test := range []struct {
		name     string
		contents []Content
		want     bool
	}{
		{name: "没有内容"},
		{name: "第一轮提问", contents: []Content{ask}},
		{name: "Cline 读文件的结果", contents: []Content{ask, readCall, readResult}, want: true},
		{name: "参数里有方括号与引号", contents: []Content{ask, text(RoleAssistant, "<write_to_file>\n<path>a/[id].tsx</path>\n</write_to_file>"),
			text(RoleUser, "[write_to_file for 'a/[id].tsx'] Result:\nThe content was successfully saved.")}, want: true},
		{name: "没有参数的工具", contents: []Content{ask, text(RoleAssistant, "<attempt_completion>\n<result>好了</result>\n</attempt_completion>"),
			text(RoleUser, "[attempt_completion] Result:\nThe user has provided feedback.")}, want: true},
		{name: "结果之前有空行", contents: []Content{ask, readCall, text(RoleUser, "\n\n[read_file for 'main.go'] Result:\nok")}, want: true},
		{name: "模型没有调用工具时的提醒", contents: []Content{ask, text(RoleAssistant, "我觉得应该这样改"),
			text(RoleUser, "[ERROR] You did not use a tool in your previous response! Please retry with a tool use.")}, want: true},
		{name: "Cherry Studio 的提示词调用", contents: []Content{ask,
			text(RoleAssistant, "<tool_use>\n  <name>search</name>\n  <arguments>{}</arguments>\n</tool_use>"),
			text(RoleUser, "<tool_use_result>\n  <name>search</name>\n  <result>ok</result>\n</tool_use_result>")}, want: true},
		{name: "Roo Code 读单个文件，带一句提示", contents: []Content{ask, readCall,
			text(RoleUser, "[read_file for 'main.go'. Reading multiple files at once is more efficient for the LLM. If other files are relevant to your current task, please read them simultaneously.] Result:\n<files>…</files>")}, want: true},
		{name: "Roo Code 读 5 个文件", contents: []Content{ask, readCall, text(RoleUser, "[read_file for 5 files] Result:\n<files>…</files>")}, want: true},
		{name: "Roo Code 改多个文件", contents: []Content{ask, text(RoleAssistant, "<apply_diff>\n<args>…</args>\n</apply_diff>"),
			text(RoleUser, "[apply_diff for 'a.go' and 2 more files] Result:\nok")}, want: true},
		{name: "Roo Code 切换模式", contents: []Content{ask, text(RoleAssistant, "<switch_mode>\n<mode_slug>code</mode_slug>\n</switch_mode>"),
			text(RoleUser, "[switch_mode to 'code' because: 要改代码] Result:\nok")}, want: true},
		{name: "Cline 新任务", contents: []Content{ask, text(RoleAssistant, "<new_task>\n<context>…</context>\n</new_task>"),
			text(RoleUser, "[new_task for creating a new task] Result:\nok")}, want: true},
		{name: "参数里有换行", contents: []Content{ask, text(RoleAssistant, "<execute_command>\n<command>go vet\ngo test</command>\n</execute_command>"),
			text(RoleUser, "[execute_command for 'go vet\ngo test'] Result:\nok")}, want: true},
		{name: "参数很长、开头单独一段", contents: []Content{ask, text(RoleAssistant, "<execute_command>\n<command>python3 -c …</command>\n</execute_command>"),
			{Role: RoleUser, Parts: []Part{{Text: "[execute_command for 'python3 -c \"" + strings.Repeat("x", 2*textToolHeaderMax) + "\"'] Result:"}, {Text: "ok"}}}}, want: true},
		{name: "参数很长、开头与结果在同一段", contents: []Content{ask, readCall,
			text(RoleUser, "[read_file for '"+strings.Repeat("a", 4096)+"'] Result:\nok")}, want: true},
		{name: "开头与结果在同一段、“] Result:”不在开头 64 KB 之内", contents: []Content{ask, readCall,
			text(RoleUser, "[read_file for '"+strings.Repeat("a", textToolHeaderMax)+"'] Result:\nok")}},
		{name: "Cline 批准时另写了话：反馈单独一段排在结果开头之前", contents: []Content{ask, runCall, {Role: RoleUser, Parts: []Part{
			{Text: "The user provided the following feedback:\n<feedback>\n先只跑这个包\n</feedback>"}, {InlineData: &Blob{MIME: "image/png", Data: []byte("png")}},
			{Text: "[execute_command for 'go test ./...'] Result:"}, {Text: "Command executed."}}}}, want: true},
		{name: "Cline 拒绝时另写了话（新版先送反馈）", contents: []Content{ask, runCall, {Role: RoleUser, Parts: []Part{
			{Text: "The user denied this operation and provided the following feedback:\n<feedback>\n不要跑全部\n</feedback>"},
			{Text: "[execute_command for 'go test ./...'] Result:"}, {Text: "The user denied this operation."}}}}, want: true},
		{name: "反馈与结果开头连在同一段", contents: []Content{ask, runCall,
			text(RoleUser, "The user provided the following feedback:\n<feedback>\nok\n</feedback>\n\n[execute_command for 'go test ./...'] Result:\nCommand executed.")}, want: true},
		{name: "开头在前、结果里是拒绝时的反馈（Roo Code，合成一段）", contents: []Content{ask, text(RoleAssistant, "<write_to_file>\n<path>a.go</path>\n</write_to_file>"),
			text(RoleUser, "[write_to_file for 'a.go'] Result:\nThe user denied this operation and provided the following feedback:\n<feedback>\n用 tab\n</feedback>\n<environment_details>…</environment_details>")}, want: true},
		{name: "attempt_completion 的反馈（合成一段）", contents: []Content{ask, text(RoleAssistant, "<attempt_completion>\n<result>好了</result>\n</attempt_completion>"),
			text(RoleUser, "[attempt_completion] Result:\nThe user has provided feedback on the results. Consider their input to continue the task, and then attempt completion again.\n<feedback>\n再改改\n</feedback>")}, want: true},
		{name: "反馈之后先是用户另附的文件，再是结果开头", contents: []Content{ask, runCall, {Role: RoleUser, Parts: []Part{
			{Text: "The user provided the following feedback:\n<feedback>\n看这个文件\n</feedback>"},
			{Text: "Files attached by the user:\n\n<file_content path=\"a.go\">\npackage a\n</file_content>"},
			{Text: "[execute_command for 'go test ./...'] Result:"}, {Text: "Command executed."}}}}, want: true},
		{name: "反馈与另附的文件同一段，结果开头单独一段", contents: []Content{ask, runCall, {Role: RoleUser, Parts: []Part{
			{Text: "The user provided the following feedback:\n<feedback>\n看这个文件\n</feedback>\n\nFiles attached by the user:\n\n<file_content path=\"a.go\">\n[x] Result:\n</file_content>"},
			{Text: "[execute_command for 'go test ./...'] Result:"}, {Text: "Command executed."}}}}, want: true},
		{name: "单独一段的反馈之后又是带着反馈的开头", contents: []Content{ask, runCall, {Role: RoleUser, Parts: []Part{
			{Text: "The user provided the following feedback:\n<feedback>\n先看这个\n</feedback>"},
			{Text: "The user provided the following feedback:\n<feedback>\n再看这个\n</feedback>\n[execute_command for 'go test ./...'] Result:"}, {Text: "ok"}}}}, want: true},
		{name: "只有反馈、没有结果开头", contents: []Content{ask, runCall, text(RoleUser, "<feedback>\n先别改\n</feedback>\n谢谢")}},
		{name: "“<feedback>”不在开头附近", contents: []Content{ask, runCall,
			text(RoleUser, strings.Repeat("说明", 100)+"<feedback>x</feedback>\n[execute_command for 'go test ./...'] Result:\nok")}},
		{name: "反馈之后的结果开头，模型消息里没有这个工具的标签", contents: []Content{ask, readCall,
			text(RoleUser, "The user provided the following feedback:\n<feedback>\nok\n</feedback>\n[execute_command for 'go test ./...'] Result:\nok")}},
		{name: "测试报告里的 <testcase 不是调用", contents: []Content{ask, text(RoleAssistant, "<testsuite>\n<testcase name=\"a\"/>\n</testsuite>"),
			text(RoleUser, "[test 2/3] Result: FAILED")}},
		{name: "表单里的 <input 不是调用", contents: []Content{ask, text(RoleAssistant, "<form><input type=\"text\"></form>"),
			text(RoleUser, "[in progress] Result: 还是不行")}},
		{name: "带属性的 <main 不是调用", contents: []Content{ask, text(RoleAssistant, "<main class=\"app\">…</main>"),
			text(RoleUser, "[main] INFO starting\n[worker-1] Result: 42")}},
		{name: "链接里的 <a 不是调用", contents: []Content{ask, text(RoleAssistant, "<a href=\"http://example.com\">x</a>"),
			text(RoleUser, "[a](http://example.com) is broken. [b] Result: 404")}},
		{name: "工具名比开头上限还长", contents: []Content{ask, readCall,
			text(RoleUser, "["+strings.Repeat("a", textToolHeaderMax+10)+"] Result:\nok")}},
		{name: "方括号开头的普通提问", contents: []Content{ask, readCall, text(RoleUser, "[read_file] 这个工具是做什么的？")}},
		{name: "模型消息里没有这个工具的标签", contents: []Content{ask, text(RoleAssistant, "好的"),
			text(RoleUser, "[read_file for 'main.go'] Result:\nok")}},
		{name: "标签是别的工具", contents: []Content{ask, text(RoleAssistant, "<list_files>\n<path>.</path>\n</list_files>"),
			text(RoleUser, "[read_file for 'main.go'] Result:\nok")}},
		{name: "结果写在后面，不在开头", contents: []Content{ask, readCall, text(RoleUser, "看一下 [read_file for 'main.go'] Result: 是什么意思")}},
		{name: "结果之后模型已经答完", contents: []Content{ask, readCall, readResult, text(RoleAssistant, "改好了"), text(RoleUser, "谢谢")}},
		{name: "只有 <tool_use_result>，模型消息里没有调用", contents: []Content{ask, text(RoleAssistant, "好的"),
			text(RoleUser, "<tool_use_result>ok</tool_use_result>")}},
		{name: "思考里的标签不算", contents: []Content{ask, {Role: RoleAssistant, Parts: []Part{{Text: "<read_file>", Thought: true}, {Text: "好的"}}},
			text(RoleUser, "[read_file for 'main.go'] Result:\nok")}},
	} {
		if got := TextToolFollowUp(test.contents); got != test.want {
			t.Errorf("%s：文字协议的工具续调 = %t，期望 %t", test.name, got, test.want)
		}
	}
}

// TestFollowUpRequest 工具续调的三种来源：最后一段是函数结果、改写历史之前已认出（ToolFollowUpHint）、文字协议；请求标志 tool_followup 同样按它，
// 后两种的历史里没有函数调用或结果，不带 tool_history
func TestFollowUpRequest(t *testing.T) {
	ask := []Content{{Role: RoleUser, Parts: []Part{{Text: "Tool result (lookup): ok"}}}}
	textual := []Content{{Role: RoleUser, Parts: []Part{{Text: "hi"}}}, {Role: RoleAssistant, Parts: []Part{{Text: "<read_file>\n</read_file>"}}},
		{Role: RoleUser, Parts: []Part{{Text: "[read_file for 'a'] Result:\nok"}}}}
	for _, test := range []struct {
		name    string
		request GenerateRequest
		want    bool
		flags   []string
	}{
		{name: "普通提问", request: GenerateRequest{Contents: ask}, flags: []string{"no_tools"}},
		{name: "改写之前已认出", request: GenerateRequest{Contents: ask, ToolFollowUpHint: true}, want: true,
			flags: []string{"no_tools", "tool_followup"}},
		{name: "文字协议", request: GenerateRequest{Contents: textual}, want: true, flags: []string{"no_tools", "tool_followup"}},
	} {
		if got := FollowUpRequest(test.request); got != test.want {
			t.Errorf("%s：工具续调 = %t，期望 %t", test.name, got, test.want)
		}
		if got := RequestFlags(test.request, RequestFlagOptions{}); !reflect.DeepEqual(got, test.flags) {
			t.Errorf("%s：标志 = %v，期望 %v", test.name, got, test.flags)
		}
	}
}

// TestTextToolResultNameBounds 开头的长度落在工具名上限、开头上限前后时不越界，只认上限之内的
func TestTextToolResultNameBounds(t *testing.T) {
	for _, nameLen := range []int{1, 127, 128, 129, textToolHeaderMax - 10, textToolHeaderMax - 1, textToolHeaderMax, textToolHeaderMax + 1, 3 * textToolHeaderMax} {
		name := strings.Repeat("a", nameLen)
		for _, text := range []string{"[" + name, "[" + name + "]", "[" + name + " ", "[" + name + "] Result:", "[" + name + " for 'x'] Result:\nok"} {
			got := textToolResultName(Content{Role: RoleUser, Parts: []Part{{Text: text}}})
			want := ""
			if nameLen <= 128 && strings.Contains(text, "] Result:") {
				want = name
			}
			if got != want {
				t.Errorf("工具名 %d 个字符、开头 %d 字节：得到 %d 个字符的工具名，期望 %d 个", nameLen, len(text), len(got), len(want))
			}
		}
	}
}
