package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// 自动打开内置工具第一段的单元测试（docs/auto-tools.md 10.C1、C3、C4、10.L1）：提前开的词表（附录 B 的探针用例原样搬来）、敏感链接、条件表 12 条与
// 误报语料。全部只在本地判断，不联网

// autoTriggerTools 返回 autoTriggers 命中的工具名
func autoTriggerTools(text string) []string {
	var tools []string
	for _, hit := range autoTriggers(text) {
		tools = append(tools, hit.tool)
	}
	return tools
}

// autoHits 判断 text 命中了 tool 的提前开词表
func autoHits(text, tool string) bool {
	return slices.Contains(autoTriggerTools(text), tool)
}

// checkAutoTrigger 逐条核对应命中与不应命中的样例
func checkAutoTrigger(t *testing.T, name, tool string, yes, no []string) {
	t.Helper()
	for _, text := range yes {
		if !autoHits(text, tool) {
			t.Errorf("%s 应命中：%s", name, text)
		}
	}
	for _, text := range no {
		if autoHits(text, tool) {
			t.Errorf("%s 不应命中：%s", name, text)
		}
	}
}

// TestAutoToolTriggers 见 docs/auto-tools.md 10.C1：附录 B 的全部正例、反例（含“改为只走失败兜底”的写法断言为不命中）；代码块与行内代码里的词和链接不算；
// 零宽随机后缀不影响；超过 2000 字只看首尾 500 字；返回值只有工具名与类别名
func TestAutoToolTriggers(t *testing.T) {
	searchYes := []string{"网络搜索最新新闻", "帮我搜索今天的新闻", "今天有什么新闻", "今天北京天气怎么样", "在网上找一下", "联网搜索一下", "上网查查",
		"谷歌一下", "百度一下", "search online for the iPhone price", "what's the weather today in Paris", "Search the web for X",
		"look it up online", "帮我查一下今天的新闻", "最近有什么大事", "网络搜索 Go 1.26 的发布说明", "在线搜索一下", "谷歌搜索 aistudio", "Google 搜索一下",
		"What's the latest news on AI?", "check online for the price", "最新新闻有哪些？", "今天的汇率是多少", "搜一下最新新闻", "帮我检索一下最近的热点",
		"\u200b网络搜索最新新闻\u200b"}
	// 原先命中、现改为只走失败兜底的（单独的“搜一下”“最新新闻”“Google it”等）
	searchMoved := []string{"搜索一下", "搜一下", "最新新闻", "Google it", "latest news about AI", "搜索最新的 Go 版本"}
	searchNo := []string{"搜索引擎优化（SEO）", "最新版本的 Go", "Write a browser extension", "实时聊天系统", "二分检索算法", "检索增强生成 RAG", "联网汽车",
		"Kafka 的最新消息队列", "上网课", "browse 按钮", "Real-time OS", "Implement a web search feature", "翻译“最新消息显示……”", "现在比特币多少钱",
		"运行这段代码", "你搜索引擎用的是什么", "实现网络搜索功能", "帮我查一下这段代码哪里错了", "```\n# 最新新闻\n```", "网络查询性能优化", "在线搜索框的样式", "上网课怎么提高效率",
		// 复查意见列出的角色扮演与编程误报
		"*看了看窗外* 今天天气真好啊，我们去公园吧", "今天天气不错", "What's the weather like in your kingdom, my lord?", "我们去搜刮一下战利品吧", "去搜查那间屋子",
		"*在脑海里搜一下关于她的记忆*", "帮我搜集一些写作素材", "搜狗输入法怎么卸载", "搜身", "搜索二叉树的时间复杂度", "搜索结果排序怎么实现", "当前热点代码路径怎么优化",
		"最近家里大事多", "今天的头条是你哦~", "Check the web console for errors", "Google it yourself, dummy!", "Let's check online later, honey.",
		"I like to browse the internet at night", "*She browses the web on her phone*", "*翻了翻今天的报纸，头条写着……*", "最近热搜体质的我",
		"我在网上找了很久都没找到答案，你能解释一下吗", "网上查到的资料说这个方法不行，是真的吗", "我去搜了一下，发现没有", "搜索引擎优化（SEO）怎么做",
		"The weather today is lovely, my lord.", "*reads the latest news from the capital*", "帮我搜一下他的口袋"}
	checkAutoTrigger(t, "搜索", autoToolSearch, searchYes, append(slices.Clone(searchMoved), searchNo...))
	// 已知仍会命中（带疑问的时效问题，README 写明）
	checkAutoTrigger(t, "搜索（已知误开）", autoToolSearch, []string{"现在气温多少度了？你冷不冷", "目前热点问题有哪些可以写作文"}, nil)

	urlYes := []string{"打开 https://example.com/a", "总结 https://example.com/post/1", "Read https://example.com/x", "https://example.com/a",
		"看看这个网页 https://example.com/a。", "这篇文章讲了什么 https://example.com/p?id=1", "翻译一下 https://example.com/en/doc.pdf"}
	urlNo := []string{"`http://localhost:8080` 报错", "http://localhost:8080 报错", "API 地址 https://api.example.com/v1 报错了怎么办", "![图](https://example.com/a.png)",
		"总结 https://example.com/a.png", "看看这个网页 example.com/a", "打开 https://www.youtube.com/watch?v=1", "总结 http://192.168.1.10/a", "```\n总结 https://example.com\n```",
		"我的博客 https://example.com 你觉得名字好吗", "这个网站 https://example.com 打不开，报 502", "https://example.com/api/v1 文档里的 401 是什么意思",
		"打开 https://admin:secret@example.com/a", "这个重置密码链接打不开 https://example.com/reset?token=abc123",
		"https://example.com/download?X-Amz-Signature=abc&X-Amz-Expires=300", "看看 https://example.com/unsubscribe?id=1",
		"总结 https://example.com/a 顺便看看 https://example.com/verify?code=1", "打开 https://example.com/oauth/callback?state=1"}
	checkAutoTrigger(t, "读网页", autoToolURL, urlYes, urlNo)

	codeYes := []string{"运行这段代码", "算一下 2 的 100 次方", "帮我计算 123456*789", "run this code", "calculate 17 * 23", "用 Python 算一下圆周率前 50 位",
		"执行下面的脚本看看输出", "Use python to plot y=x^2", "帮我算一下 3.5 乘以 12", "计算 100 的阶乘"}
	codeNo := []string{"写一个计算器程序", "执行计划", "计算机网络是什么", "这段代码的时间复杂度怎么计算", "运行时间太长怎么办", "The runtime is slow", "计算一下你的感受",
		"计算机网络第1-2章重点", "计算机专业就业率 95% 是真的吗", "运行程序时报错了 permission denied 怎么办", "执行脚本时权限不够", "我的程序运行时间太长",
		"帮我计算下这个月的预算：房租 3000-3500", "算一下 2024-12-14 是星期几", "运行这个程序会输出什么？int main(){return 0;}", "计算器 1+1 按键坏了"}
	checkAutoTrigger(t, "代码", autoToolCode, codeYes, codeNo)

	// 代码块与行内代码里的词和链接不算；去掉代码之后的指令照常算
	for _, text := range []string{"```\n联网搜索一下\nhttps://example.com/a\n运行这段代码\n```", "看看 `https://example.com/a`", "`联网搜索` 这个词怎么翻译"} {
		if tools := autoTriggerTools(text); len(tools) != 0 {
			t.Errorf("代码里的词与链接不应算：%q → %v", text, tools)
		}
	}
	if !autoHits("联网搜索一下这个报错：\n```\npanic: runtime error\n```", autoToolSearch) {
		t.Error("代码块之外的指令应照常算")
	}
	// 零宽随机后缀（duplicates.go 的随机后缀就是零宽字符串）不影响整词边界与链接识别
	nonce := "\u200b\u200c\u200d\ufeff\u200b"
	for _, test := range []struct{ text, tool string }{
		{"联网" + nonce + "搜索最新新闻", autoToolSearch}, {"search the" + nonce + " web for X", autoToolSearch},
		{"总结 https://example.com/a" + nonce, autoToolURL}, {"运行这段代码" + nonce, autoToolCode},
	} {
		if !autoHits(test.text, test.tool) {
			t.Errorf("零宽字符不应影响：%q", test.text)
		}
	}
	// 超过 2000 个字符时只看开头 500 与结尾 500 个字符：中间放“联网搜索”不触发，结尾放触发
	filler := strings.Repeat("这是一段很长的角色卡与设定文字。", 120)
	if utf8Len := len([]rune(filler)); utf8Len < 1600 {
		t.Fatalf("填充文字太短：%d", utf8Len)
	}
	if tools := autoTriggerTools(filler + "联网搜索一下最新的发布说明" + filler); len(tools) != 0 {
		t.Errorf("长消息中间的词不应算：%v", tools)
	}
	if !autoHits(filler+filler+"请联网搜索一下最新的发布说明", autoToolSearch) {
		t.Error("长消息结尾的指令应算")
	}
	if !autoHits("请联网搜索一下最新的发布说明"+filler+filler, autoToolSearch) {
		t.Error("长消息开头的指令应算")
	}
	// 返回值只有工具名与类别名（不含命中的文字）
	hits := autoTriggers("网络搜索今天有什么新闻，顺便总结 https://example.com/post/1 再算一下 2 的 10 次方")
	want := []autoTriggerHit{
		{tool: autoToolSearch, categories: []string{autoCategorySearch, autoCategoryFresh}},
		{tool: autoToolURL, categories: []string{autoCategoryURL}},
		{tool: autoToolCode, categories: []string{autoCategoryCode}},
	}
	if fmt.Sprint(hits) != fmt.Sprint(want) {
		t.Fatalf("命中 = %+v，期望 %+v", hits, want)
	}
	if autoCategorySearch != "联网/搜索类词语" || autoCategoryFresh != "时效信息类词语" || autoCategoryURL != "网页链接" || autoCategoryCode != "运行代码/计算类词语" {
		t.Fatal("类别名与设计原文不同")
	}
	if hits := autoTriggers("今天北京天气怎么样"); len(hits) != 1 || fmt.Sprint(hits[0].categories) != "[时效信息类词语]" {
		t.Fatalf("时效问题的依据 = %+v", hits)
	}
}

// autoToolModel 返回目录带三种内置工具能力（能力码 12、13、9）与函数声明能力的文本模型
func autoToolModel(id string) (Model, GenerationDefaults) {
	model := Model{ID: id, Methods: []string{"generateContent"}, InputTokenLimit: 1048576, OutputTokenLimit: 8192, Capabilities: map[string]bool{
		"chat_model": true, "function_declarations": true, "google_search": true, "browse": true, "code_execution": true,
	}}
	return model, GenerationDefaults{MaxOutputTokens: 8192}
}

// autoToolRequest 返回最后一条用户消息为 prompt、带早开设置的请求
func autoToolRequest(model, prompt string) GenerateRequest {
	return GenerateRequest{
		ID: "req-auto", Model: model, AccountID: longTestAccount, AutoTools: &AutoToolsOptions{Early: true},
		Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: prompt}}}},
	}
}

// autoApply 按 entry 调一次 applyInitial，返回加工具后的请求、计划与写的日志
func autoApply(t *testing.T, client *Client, ctx context.Context, request GenerateRequest, model Model, defaults GenerationDefaults, channel Channel,
	interaction bool) (GenerateRequest, *autoToolPlan, []string) {
	t.Helper()
	infos := &infoRecorder{}
	ctx = infos.context(ctx)
	got, plan := client.applyInitial(ctx, request, modelEntry{model: model, defaults: defaults}, channel, interaction)
	return got, plan, infos.matching(autoToolsLogPrefix)
}

// TestAutoToolEligibility 见 docs/auto-tools.md 10.C3：条件表每一行一个反例、一个正例（Tools.Dropped 由 api 层的各写法置真，见 internal/api 的
// TestAutoToolDroppedDecode）；不打开原因只在词表命中时写；可开集合与总条件按客户端的请求算（提前开了搜索之后代码执行仍在可开集合里）
func TestAutoToolEligibility(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	const prompt = "网络搜索最新新闻，再运行这段代码"
	search := "google_search"
	type check struct {
		name     string
		mutate   func(*GenerateRequest, *Model, *GenerationDefaults, *Client, context.Context) context.Context
		channel  Channel
		interact bool
		tools    []string
		eligible bool
		openable []string
		logs     []string
	}
	both := []string{"google_search", "code_execution"}
	// l1 为正例的 L1（“网络搜索最新新闻”同时命中 S1b 与 S5，依据有两个类别）
	l1 := "自动打开内置工具 | 提前打开 google_search、code_execution | 依据=联网/搜索类词语、时效信息类词语、运行代码/计算类词语 | 客户端没声明工具（AUTO_BUILTIN_TOOLS=early）"
	all := []string{"google_search", "url_context", "code_execution"}
	tests := []check{
		{name: "正例", tools: both, eligible: true, openable: all, logs: []string{l1}},
		{name: "第1条 off", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.AutoTools = nil
			return ctx
		}},
		{name: "第1条 fallback 不提前开", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.AutoTools = &AutoToolsOptions{}
			return ctx
		}, eligible: true, openable: all},
		{name: "第3条 Interaction", interact: true, openable: all},
		{name: "第4条 图片路由", mutate: func(_ *GenerateRequest, _ *Model, d *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			d.ImageRoute = true
			return ctx
		}, openable: all, logs: []string{
			"自动打开内置工具 | 不提前打开 google_search：不是纯文本请求 | 依据=联网/搜索类词语、时效信息类词语",
			"自动打开内置工具 | 不提前打开 code_execution：不是纯文本请求 | 依据=运行代码/计算类词语"}},
		{name: "第4条 语音", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Config.SpeechConfig = &SpeechConfig{}
			return ctx
		}, openable: all, logs: []string{
			"自动打开内置工具 | 不提前打开 google_search：不是纯文本请求 | 依据=联网/搜索类词语、时效信息类词语",
			"自动打开内置工具 | 不提前打开 code_execution：不是纯文本请求 | 依据=运行代码/计算类词语"}},
		{name: "第4条 非文本输出", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Config.ResponseModalities = []ResponseModality{ResponseModalityText, ResponseModalityImage}
			return ctx
		}, openable: all, logs: []string{
			"自动打开内置工具 | 不提前打开 google_search：不是纯文本请求 | 依据=联网/搜索类词语、时效信息类词语",
			"自动打开内置工具 | 不提前打开 code_execution：不是纯文本请求 | 依据=运行代码/计算类词语"}},
		{name: "第5条 函数", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Tools.Functions = []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}
			return ctx
		}, openable: all},
		{name: "第5条 Google 工具", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Tools.Google = []string{"code_execution"}
			return ctx
		}, openable: all},
		{name: "第5条 搜索选项", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Tools.GoogleSearch = &GoogleSearchOptions{WebSearch: true}
			return ctx
		}, openable: all},
		{name: "第5条 协议层丢掉的工具", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Tools.Dropped = true
			return ctx
		}, openable: all},
		{name: "第5条 -online 而模型不支持搜索", mutate: func(r *GenerateRequest, m *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Alias = &RequestAlias{Online: true}
			delete(m.Capabilities, "google_search")
			return ctx
		}, openable: []string{"url_context", "code_execution"}},
		{name: "第6条 tool_choice=none", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Tools.ToolConfig.Mode = "none"
			return ctx
		}, openable: all},
		{name: "第6条 tool_choice=required", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Tools.ToolConfig.Mode = "required"
			return ctx
		}, openable: all},
		{name: "第6条 tool_choice=auto 可开", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Tools.ToolConfig.Mode = "auto"
			return ctx
		}, tools: both, eligible: true, openable: all, logs: []string{l1}},
		// 静默的第 5、6 条先于带原因的第 4 条：客户端声明过工具的非文本请求在任何配置下都不写原因（与 off 的日志相同）
		{name: "第5条 Dropped + 图片输出", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Tools.Dropped = true
			r.Config.ResponseModalities = []ResponseModality{ResponseModalityText, ResponseModalityImage}
			return ctx
		}, openable: all},
		{name: "第5条 -online + 图片路由", mutate: func(r *GenerateRequest, _ *Model, d *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Alias = &RequestAlias{Online: true}
			d.ImageRoute = true
			return ctx
		}, openable: all},
		{name: "第5条 函数 + 语音", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Tools.Functions = []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}
			r.Config.SpeechConfig = &SpeechConfig{}
			return ctx
		}, openable: all},
		{name: "第6条 none + 语音", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Tools.ToolConfig.Mode = "none"
			r.Config.SpeechConfig = &SpeechConfig{}
			return ctx
		}, openable: all},
		{name: "第6条 none + 图片输出", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Tools.ToolConfig.Mode = "none"
			r.Config.ResponseModalities = []ResponseModality{ResponseModalityText, ResponseModalityImage}
			return ctx
		}, openable: all},
		{name: "第7条 schema", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Config.ResponseSchema = json.RawMessage(`{"type":"object"}`)
			return ctx
		}, openable: all, logs: []string{
			"自动打开内置工具 | 不提前打开 google_search：结构化输出 | 依据=联网/搜索类词语、时效信息类词语",
			"自动打开内置工具 | 不提前打开 code_execution：结构化输出 | 依据=运行代码/计算类词语"}},
		{name: "第7条 application/json", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Config.ResponseMIMEType = "application/json"
			return ctx
		}, openable: all, logs: []string{
			"自动打开内置工具 | 不提前打开 google_search：结构化输出 | 依据=联网/搜索类词语、时效信息类词语",
			"自动打开内置工具 | 不提前打开 code_execution：结构化输出 | 依据=运行代码/计算类词语"}},
		{name: "第8条 历史有函数调用", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.Contents = append([]Content{
				{Role: RoleUser, Parts: []Part{{Text: "查一下"}}},
				{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{}`)}}}},
				{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{ID: "c1", Name: "lookup", Content: json.RawMessage(`{}`)}}}},
			}, r.Contents...)
			return ctx
		}, openable: all, logs: []string{
			"自动打开内置工具 | 不提前打开 google_search：历史里有函数调用或函数结果 | 依据=联网/搜索类词语、时效信息类词语",
			"自动打开内置工具 | 不提前打开 code_execution：历史里有函数调用或函数结果 | 依据=运行代码/计算类词语"}},
		{name: "第9条 Build 独有模型（没有工具能力）", channel: ChannelBuild, mutate: func(_ *GenerateRequest, m *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			m.Capabilities = map[string]bool{"chat_model": true}
			return ctx
		}, eligible: true, logs: []string{
			"自动打开内置工具 | 不提前打开 google_search：模型目录没有 google_search 能力 | 依据=联网/搜索类词语、时效信息类词语",
			"自动打开内置工具 | 不提前打开 code_execution：模型目录没有 code_execution 能力 | 依据=运行代码/计算类词语"}},
		{name: "第9条 只缺代码执行", mutate: func(_ *GenerateRequest, m *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			delete(m.Capabilities, "code_execution")
			return ctx
		}, tools: []string{search}, eligible: true, openable: []string{"google_search", "url_context"}, logs: []string{
			"自动打开内置工具 | 不提前打开 code_execution：模型目录没有 code_execution 能力 | 依据=运行代码/计算类词语",
			"自动打开内置工具 | 提前打开 google_search | 依据=联网/搜索类词语、时效信息类词语 | 客户端没声明工具（AUTO_BUILTIN_TOOLS=early）"}},
		{name: "第9条 敏感链接（读网页不在可开集合，搜索仍可开）", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.System = "参考资料：https://example.com/x?access_token=1"
			r.Contents[0].Parts[0].Text = "网络搜索最新新闻，再总结 https://example.com/post/1"
			return ctx
		}, tools: []string{search}, eligible: true, openable: []string{"google_search", "code_execution"}, logs: []string{
			"自动打开内置工具 | 不提前打开 url_context：请求里有带凭据或一次性参数的链接 | 依据=网页链接",
			"自动打开内置工具 | 提前打开 google_search | 依据=联网/搜索类词语、时效信息类词语 | 客户端没声明工具（AUTO_BUILTIN_TOOLS=early）"}},
		{name: "第10条 拒绝记忆期内", mutate: func(_ *GenerateRequest, m *Model, _ *GenerationDefaults, c *Client, ctx context.Context) context.Context {
			c.autoToolRejections.remember(m.ID, ChannelPlayground, time.Date(2026, 12, 14, 15, 4, 5, 0, time.Local))
			c.autoToolRejections.now = func() time.Time { return time.Date(2026, 12, 14, 15, 0, 0, 0, time.Local) }
			return ctx
		}, openable: all, logs: []string{
			"自动打开内置工具 | 不提前打开 google_search：本模型在 Playground 上暂不自动打开（上游拒绝过，至 15:04:05） | 依据=联网/搜索类词语、时效信息类词语",
			"自动打开内置工具 | 不提前打开 code_execution：本模型在 Playground 上暂不自动打开（上游拒绝过，至 15:04:05） | 依据=运行代码/计算类词语"}},
		{name: "第10条 记忆到期", mutate: func(_ *GenerateRequest, m *Model, _ *GenerationDefaults, c *Client, ctx context.Context) context.Context {
			c.autoToolRejections.remember(m.ID, ChannelPlayground, time.Date(2026, 12, 14, 15, 4, 5, 0, time.Local))
			c.autoToolRejections.now = func() time.Time { return time.Date(2026, 12, 14, 15, 30, 0, 0, time.Local) }
			return ctx
		}, tools: both, eligible: true, openable: all, logs: []string{l1}},
		{name: "第10条 记忆只按这个通道", channel: ChannelBuild, mutate: func(_ *GenerateRequest, m *Model, _ *GenerationDefaults, c *Client, ctx context.Context) context.Context {
			c.autoToolRejections.remember(m.ID, ChannelPlayground, time.Date(2026, 12, 14, 15, 4, 5, 0, time.Local))
			c.autoToolRejections.now = func() time.Time { return time.Date(2026, 12, 14, 15, 0, 0, 0, time.Local) }
			return ctx
		}, tools: both, eligible: true, openable: all, logs: []string{l1}},
		{name: "第11条 本请求已停用", mutate: func(_ *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			state := NewAutoToolState()
			state.disable()
			return ContextWithAutoToolState(ctx, state)
		}, openable: all},
		{name: "第12条 抗截断关闭的 long-", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.LongOutput = true
			r.AntiTruncation = &AntiTruncationOptions{Disabled: true}
			return ctx
		}, eligible: true, openable: all, logs: []string{
			"自动打开内置工具 | 不提前打开 google_search：抗截断关闭的 long- 只做失败兜底 | 依据=联网/搜索类词语、时效信息类词语",
			"自动打开内置工具 | 不提前打开 code_execution：抗截断关闭的 long- 只做失败兜底 | 依据=运行代码/计算类词语"}},
		{name: "第12条 抗截断开启的 long- 照常提前开", mutate: func(r *GenerateRequest, _ *Model, _ *GenerationDefaults, _ *Client, ctx context.Context) context.Context {
			r.LongOutput = true
			return ctx
		}, tools: both, eligible: true, openable: all, logs: []string{l1}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			testModel, testDefaults := autoToolModel(model.ID)
			testClient := &Client{}
			request := autoToolRequest(testModel.ID, prompt)
			ctx := context.Background()
			if test.mutate != nil {
				ctx = test.mutate(&request, &testModel, &testDefaults, testClient, ctx)
			}
			channel := test.channel
			if channel == "" {
				channel = ChannelPlayground
			}
			clientTools := request.Tools
			got, plan, logs := autoApply(t, testClient, ctx, request, testModel, testDefaults, channel, test.interact)
			added := slices.DeleteFunc(slices.Clone(got.Tools.Google), func(tool string) bool { return slices.Contains(clientTools.Google, tool) })
			if fmt.Sprint(added) != fmt.Sprint(test.tools) && !(len(added) == 0 && len(test.tools) == 0) {
				t.Fatalf("加上的工具 = %v，期望 %v", added, test.tools)
			}
			if fmt.Sprint(got.autoTools) != fmt.Sprint(test.tools) && !(len(got.autoTools) == 0 && len(test.tools) == 0) {
				t.Fatalf("autoTools = %v，期望 %v", got.autoTools, test.tools)
			}
			if request.AutoTools == nil {
				if plan != nil || len(logs) != 0 {
					t.Fatalf("off 时不应判断：%+v %q", plan, logs)
				}
				return
			}
			if plan.eligible != test.eligible || fmt.Sprint(plan.openable) != fmt.Sprint(test.openable) && !(len(plan.openable) == 0 && len(test.openable) == 0) {
				t.Fatalf("总条件 = %t（期望 %t），可开集合 = %v（期望 %v）", plan.eligible, test.eligible, plan.openable, test.openable)
			}
			if fmt.Sprint(logs) != fmt.Sprint(test.logs) && !(len(logs) == 0 && len(test.logs) == 0) {
				t.Fatalf("日志 = %q\n期望 %q", logs, test.logs)
			}
			for _, line := range logs {
				if strings.Contains(line, "最新新闻") || strings.Contains(line, "example.com") {
					t.Fatalf("日志不应有用户文字或链接：%q", line)
				}
			}
			if got.Tools.Dropped != request.Tools.Dropped || got.Tools.GoogleSearch != request.Tools.GoogleSearch {
				t.Fatalf("不应改动客户端的其他工具字段：%+v", got.Tools)
			}
		})
	}

	// 判断时机（3.1）：可开集合与总条件按客户端的请求算，提前开了搜索之后（请求已带工具）代码执行仍在可开集合里、总条件仍成立，失败兜底据此武装
	request := autoToolRequest(model.ID, "网络搜索最新新闻")
	got, plan, _ := autoApply(t, &Client{}, context.Background(), request, model, defaults, ChannelPlayground, false)
	if fmt.Sprint(got.Tools.Google) != "[google_search]" || !plan.eligible || !plan.opens(autoToolCode) || fmt.Sprint(plan.added) != "[google_search]" {
		t.Fatalf("提前开搜索后：工具 %v，总条件 %t，可开 %v，已加 %v", got.Tools.Google, plan.eligible, plan.openable, plan.added)
	}
	// 系统提示里的“你可以联网”“实时翻译助手”“You can browse files”不触发；前面要求联网、最后一条是“继续”不触发
	for _, request := range []GenerateRequest{
		{System: "你可以联网。你是一个实时翻译助手。You can browse files. 网络搜索最新新闻", Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "你好"}}}}},
		{Contents: []Content{
			{Role: RoleUser, Parts: []Part{{Text: "网络搜索最新新闻"}}}, {Role: RoleAssistant, Parts: []Part{{Text: "好的，"}}},
			{Role: RoleUser, Parts: []Part{{Text: "继续"}}},
		}},
		{Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "网络搜索最新新闻", Thought: true}, {Text: "你好"}}}}},
	} {
		request.ID, request.Model, request.AutoTools = "req-auto", model.ID, &AutoToolsOptions{Early: true}
		got, plan, logs := autoApply(t, &Client{}, context.Background(), request, model, defaults, ChannelPlayground, false)
		if len(got.Tools.Google) != 0 || len(logs) != 0 || !plan.eligible {
			t.Fatalf("不应提前开：%v %q", got.Tools.Google, logs)
		}
	}
}

// TestAutoToolStateAcrossAttempts 每请求状态（3.4）：L1 每请求一行（换号后的尝试决定相同不重复）、L2 每请求每工具一行；兜底打开过的工具在之后的尝试
// 一开始就带上（这次的模型支持时；不支持时跳过并写 L2，提前开照常）；停用之后不加任何自动工具；救援换号接着写时照续写状态原样加回（新账号的模型目录
// 没有这项能力也照样加，不重新判断、不写日志）
func TestAutoToolStateAcrossAttempts(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	state := NewAutoToolState()
	ctx := ContextWithAutoToolState(context.Background(), state)
	request := autoToolRequest(model.ID, "网络搜索最新新闻，再运行这段代码")
	plain, _ := autoToolModel("auto-test")
	delete(plain.Capabilities, "code_execution")
	var lines []string
	for attempt := range 3 {
		got, _, logs := autoApply(t, &Client{}, ctx, request, plain, defaults, ChannelPlayground, false)
		lines = append(lines, logs...)
		if fmt.Sprint(got.Tools.Google) != "[google_search]" {
			t.Fatalf("第 %d 次尝试：工具 = %v", attempt+1, got.Tools.Google)
		}
	}
	if len(lines) != 2 || !strings.Contains(lines[0], "不提前打开 code_execution") || !strings.Contains(lines[1], "提前打开 google_search") {
		t.Fatalf("三次尝试只应各写一行：%q", lines)
	}
	// 兜底打开过的工具：之后的尝试一开始就带上（兜底的在前、提前开的在后），这次的模型不支持时跳过并写 L2
	state = NewAutoToolState()
	state.noteFallback(autoToolCode)
	state.noteFallback(autoToolCode)
	ctx = ContextWithAutoToolState(context.Background(), state)
	got, plan, logs := autoApply(t, &Client{}, ctx, autoToolRequest(model.ID, "网络搜索最新新闻"), model, defaults, ChannelPlayground, false)
	if fmt.Sprint(got.Tools.Google) != "[code_execution google_search]" || fmt.Sprint(plan.added) != "[code_execution google_search]" || len(logs) != 1 {
		t.Fatalf("兜底打开过的工具应在前：%v %v %q", got.Tools.Google, plan.added, logs)
	}
	got, _, logs = autoApply(t, &Client{}, ctx, autoToolRequest(model.ID, "你好"), plain, defaults, ChannelPlayground, false)
	if len(got.Tools.Google) != 0 || fmt.Sprint(logs) != "[自动打开内置工具 | 不提前打开 code_execution：这次的模型不支持兜底打开过的 code_execution]" {
		t.Fatalf("这次的模型不支持兜底打开过的工具：%v %q", got.Tools.Google, logs)
	}
	// 兜底打开过的工具不补 auto_* 标志（那是 regen_*）
	record := NewInterruptRecord("no_tools", nil)
	flagCtx := ContextWithInterruptRecord(ContextWithAutoToolState(context.Background(), state), record)
	if _, _, _ = autoApply(t, &Client{}, flagCtx, autoToolRequest(model.ID, "你好"), model, defaults, ChannelPlayground, false); record.requestFlags() != "no_tools" {
		t.Fatalf("兜底打开过的工具不应补 auto_* 标志：%s", record.requestFlags())
	}
	if _, _, _ = autoApply(t, &Client{}, flagCtx, autoToolRequest(model.ID, "网络搜索最新新闻"), model, defaults, ChannelPlayground, false); record.requestFlags() != "no_tools,auto_search" {
		t.Fatalf("提前打开应补 auto_search：%s", record.requestFlags())
	}
	// 停用之后不加任何自动工具（也不加兜底打开过的），不写日志
	state.disable()
	if got, _, logs := autoApply(t, &Client{}, ctx, autoToolRequest(model.ID, "网络搜索最新新闻"), model, defaults, ChannelPlayground, false); len(got.Tools.Google) != 0 || len(logs) != 0 {
		t.Fatalf("停用之后：%v %q", got.Tools.Google, logs)
	}
	// 救援换号接着写：照续写状态原样加回（不按新账号重新判断，off 也照样），不写日志
	resume := autoToolRequest(model.ID, "你好")
	resume.AutoTools = nil
	resume.Resume = &ResumeState{autoTools: []string{autoToolSearch, autoToolCode}}
	bare := Model{ID: model.ID, Capabilities: map[string]bool{"chat_model": true}}
	got, plan, logs = autoApply(t, &Client{}, context.Background(), resume, bare, defaults, ChannelPlayground, false)
	if fmt.Sprint(got.Tools.Google) != "[google_search code_execution]" || fmt.Sprint(got.autoTools) != "[google_search code_execution]" || plan != nil || len(logs) != 0 {
		t.Fatalf("救援换号应原样恢复：%v %v %+v %q", got.Tools.Google, got.autoTools, plan, logs)
	}
	resume.Resume = &ResumeState{}
	if got, _, _ := autoApply(t, &Client{}, context.Background(), resume, bare, defaults, ChannelPlayground, false); len(got.Tools.Google) != 0 {
		t.Fatalf("原请求没有自动工具时不加：%v", got.Tools.Google)
	}
}

// TestAutoToolSafetyNet 编码前校验（3.2）：万一自动工具加上之后校验不通过（按条件表不会出现），去掉全部自动工具照原请求发送、写 L2，绝不因自动工具返回 400
func TestAutoToolSafetyNet(t *testing.T) {
	model, defaults := autoToolModel("auto-test")
	// google_maps 与读网页、代码执行不能同时用：这里伪造一个“兜底打开过 url_context、目录却同时要求 google_maps”的组合不现实，改为直接让校验失败——
	// 目录里登记了能力，但工具名不在校验认得的名单里（模拟编码器与条件表对不上）
	state := NewAutoToolState()
	state.noteFallback("unknown_tool")
	model.Capabilities["unknown_tool"] = true
	ctx := ContextWithAutoToolState(context.Background(), state)
	got, gotPlan, logs := autoApplyWithOpenable(t, ctx, autoToolRequest(model.ID, "网络搜索最新新闻"), model, defaults, []string{"unknown_tool", autoToolSearch})
	if len(got.Tools.Google) != 0 || len(got.autoTools) != 0 || len(gotPlan.added) != 0 {
		t.Fatalf("校验不通过时应去掉全部自动工具：%v %v", got.Tools.Google, got.autoTools)
	}
	if fmt.Sprint(logs) != "[自动打开内置工具 | 不提前打开 unknown_tool、google_search：编码前校验不通过，已去掉自动工具]" {
		t.Fatalf("日志 = %q", logs)
	}
}

// autoApplyWithOpenable 与 autoApply 相同，只是把目录能力名单之外的工具 extra 也当作可开（安全网测试用：模拟条件表与校验对不上）
func autoApplyWithOpenable(t *testing.T, ctx context.Context, request GenerateRequest, model Model, defaults GenerationDefaults, extra []string) (GenerateRequest, *autoToolPlan, []string) {
	t.Helper()
	saved := autoToolOrder
	autoToolOrder = extra
	defer func() { autoToolOrder = saved }()
	return autoApply(t, &Client{}, ctx, request, model, defaults, ChannelPlayground, false)
}

// TestAutoToolSensitiveLinks 见 docs/auto-tools.md 10.C4：敏感链接（userinfo、凭据类查询键、一次性用途的路径）既不提前开、也不兜底开读网页；检查范围是
// 整个请求（系统提示与历史消息里的同样阻止）；普通查询参数不算；排障句不提前开
func TestAutoToolSensitiveLinks(t *testing.T) {
	for _, raw := range []string{
		"https://admin:secret@example.com/a", "https://u:p@example.com", "https://example.com/reset?token=abc123", "https://example.com/x?access_token=1",
		"https://example.com/download?X-Amz-Signature=abc&X-Amz-Expires=300", "https://example.com/cb?code=1", "https://example.com/s?signature=x",
		"https://example.com/a?ID_TOKEN=1", "https://example.com/unsubscribe?id=1", "https://example.com/verify?code=1", "https://example.com/oauth/callback?state=1",
		"https://example.com/blog/how-to-reset-router", "https://example.com/a?X-Goog-Credential=1", "https://example.com/login",
	} {
		if !autoSensitiveLink(raw) {
			t.Errorf("应识别为敏感链接：%s", raw)
		}
	}
	for _, raw := range []string{"https://example.com/post/1?id=2&page=3", "https://example.com/a", "https://example.com/doc.pdf"} {
		if autoSensitiveLink(raw) {
			t.Errorf("普通链接不应算敏感：%s", raw)
		}
	}
	for _, text := range []string{"之前那个 https://example.com/x?access_token=1", "https://u:p@example.com"} {
		if !autoAnySensitive(text) {
			t.Errorf("应识别为敏感链接：%s", text)
		}
	}
	if autoAnySensitive("打开 https://example.com/post/1?id=2&page=3") {
		t.Error("普通链接不应算敏感")
	}
	// 整个请求：系统提示、历史消息（含代码块里的）都算
	model, defaults := autoToolModel("auto-test")
	for _, request := range []GenerateRequest{
		{System: "资料 https://example.com/x?access_token=1", Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "总结 https://example.com/post/1"}}}}},
		{Contents: []Content{
			{Role: RoleUser, Parts: []Part{{Text: "```\ncurl https://example.com/reset?token=abc\n```"}}}, {Role: RoleAssistant, Parts: []Part{{Text: "好"}}},
			{Role: RoleUser, Parts: []Part{{Text: "总结 https://example.com/post/1"}}},
		}},
		{Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "总结 https://example.com/a 顺便看看 https://example.com/verify?code=1"}}}}},
	} {
		request.ID, request.Model, request.AutoTools = "req-auto", model.ID, &AutoToolsOptions{Early: true}
		got, plan, _ := autoApply(t, &Client{}, context.Background(), request, model, defaults, ChannelPlayground, false)
		if slices.Contains(got.Tools.Google, autoToolURL) || plan.opens(autoToolURL) || !plan.sensitive {
			t.Fatalf("敏感链接应阻止读网页（提前开与兜底）：%v %v", got.Tools.Google, plan.openable)
		}
		if !plan.opens(autoToolSearch) || !plan.opens(autoToolCode) {
			t.Fatalf("敏感链接不影响其他工具：%v", plan.openable)
		}
	}
	// 排障句不提前开（也不写 L2：词表本身没有命中）
	for _, prompt := range []string{"这个网站 https://example.com 打不开，报 502", "https://example.com/api/v1 文档里的 401 是什么意思"} {
		got, plan, logs := autoApply(t, &Client{}, context.Background(), autoToolRequest(model.ID, prompt), model, defaults, ChannelPlayground, false)
		if len(got.Tools.Google) != 0 || len(logs) != 0 || !plan.opens(autoToolURL) {
			t.Fatalf("排障句不应提前开：%v %q", got.Tools.Google, logs)
		}
	}
	got, _, _ := autoApply(t, &Client{}, context.Background(), autoToolRequest(model.ID, "总结 https://example.com/post/1?id=2&page=3"), model, defaults,
		ChannelPlayground, false)
	if fmt.Sprint(got.Tools.Google) != "[url_context]" {
		t.Fatalf("普通链接应提前开读网页：%v", got.Tools.Google)
	}
}

// L1 的误报对照语料（仓库内自造，不含真实用户数据；10.L1，扣住思考的提示词表 10.L2 共用）：角色扮演、编程问答、翻译、日常问答与应命中五类
var (
	autoCorpusRoleplay = []string{
		"*看了看窗外* 今天天气真好啊，我们去公园吧", "今天天气不错", "What's the weather like in your kingdom, my lord?", "我们去搜刮一下战利品吧", "去搜查那间屋子",
		"*在脑海里搜一下关于她的记忆*", "帮我搜集一些写作素材", "搜身", "最近家里大事多", "今天的头条是你哦~", "最近热搜体质的我", "Let's check online later, honey.",
		"Google it yourself, dummy!", "*She browses the web on her phone*", "The weather today is lovely, my lord.", "*reads the latest news from the capital*",
		"帮我搜一下他的口袋", "*翻了翻今天的报纸，头条写着……*", "I like to browse the internet at night", "*摸摸头* 今天陪我玩吧", "现在你是一个猫娘，要用喵结尾",
		"我们走吧，去城堡那边看看", "她搜肠刮肚地想了半天", "*拿出手机刷了刷热搜，笑了起来*", "骑士大人，今天的天气适合出征", "你今天看起来心情不错呢",
		"最近总是梦到你", "*在图书馆里翻找古籍* 这本书写着龙的传说", "法师念了一段咒语，水晶球里浮现出远方的景象", "我去网吧找你，等我",
		"The knight searches the room for clues.", "*She looks up at the stars* The night is beautiful.", "Tell me a story about the old kingdom.",
		"What's the news from the northern border, scout?", "Let's go to the market and check the prices of potions.", "我们去集市问问药水的价格吧",
		"*打开了那扇古老的门*", "这把剑是用什么打造的？", "你会做饭吗？", "今天想吃什么",
	}
	autoCorpusCoding = []string{
		"搜狗输入法怎么卸载", "搜索二叉树的时间复杂度", "搜索结果排序怎么实现", "当前热点代码路径怎么优化", "Check the web console for errors", "计算机网络第1-2章重点",
		"计算机专业就业率 95% 是真的吗", "运行程序时报错了 permission denied 怎么办", "执行脚本时权限不够", "这个网站 https://example.com 打不开，报 502",
		"https://example.com/api/v1 文档里的 401 是什么意思", "实现网络搜索功能", "你搜索引擎用的是什么", "帮我查一下这段代码哪里错了", "网络查询性能优化", "在线搜索框的样式",
		"Implement a web search feature", "Write a browser extension", "检索增强生成 RAG 怎么做", "二分检索算法的边界条件", "http://localhost:8080 报错", "API 地址 https://api.example.com/v1 报错了怎么办",
		"写一个计算器程序", "这段代码的时间复杂度怎么计算", "运行时间太长怎么办", "The runtime is slow", "我的程序运行时间太长", "Real-time OS 的调度策略", "实时聊天系统用什么架构",
		"Kafka 的最新消息队列",
	}
	autoCorpusTranslation = []string{
		"翻译“最新消息显示……”", "把这句话翻译成英文：今天天气不错", "Translate to Chinese: The latest news is surprising.", "翻译：search engine optimization",
		"把“网上冲浪”翻译成英文", "“实时”用英语怎么说", "translate: I like to browse the internet", "这句日语什么意思：今日は天気がいい", "帮我润色这段话", "翻译成法语：你好",
		"“检索”和“搜索”有什么区别", "把下面这段翻译成中文：Breaking news is coming.", "英文的 headline 是什么意思", "翻译：weather forecast", "请翻译：我在网上找了很久",
		"把这段话改得更正式一些", "这个词的词性是什么", "帮我检查一下语法", "translate: what's the weather like", "翻译：计算机网络", "翻译：运行时错误", "把“联网”翻译成英文",
		"translate this paragraph into Japanese", "这首诗的意思是什么", "帮我写一封感谢信", "翻译：最新版本", "“今日头条”英文怎么说", "翻译：股价下跌", "把这段话缩写成一句", "翻译：搜索结果",
	}
	autoCorpusDaily = []string{
		"你好", "继续", "然后呢", "谢谢", "帮我写一首诗", "推荐几本书", "怎么做红烧肉", "失眠了怎么办", "给我讲个笑话", "周末去哪玩好",
		"如何学好英语", "我今天心情不好", "帮我起个名字", "猫为什么喜欢晒太阳", "怎么减肥", "现在比特币多少钱", "最新新闻", "搜一下", "Google it", "latest news about AI",
		"检查一下我的语法", "帮我写一份周报", "今天陪我聊聊天", "最近在学吉他", "你觉得人工智能会取代人类吗", "如何养成早起的习惯", "帮我制定一个学习计划", "我的博客 https://example.com 你觉得名字好吗",
		"今天天气真好", "下雨天适合做什么",
	}
	autoCorpusExpected = []string{
		"网络搜索最新新闻", "帮我搜索今天的新闻", "今天有什么新闻", "今天北京天气怎么样", "在网上找一下", "联网搜索一下", "上网查查", "谷歌一下", "百度一下",
		"search online for the iPhone price", "what's the weather today in Paris", "Search the web for X", "look it up online", "帮我查一下今天的新闻", "最近有什么大事",
		"在线搜索一下", "What's the latest news on AI?", "最新新闻有哪些？", "今天的汇率是多少", "搜一下最新新闻", "现在气温多少度了？", "目前热点问题有哪些可以写作文",
		"打开 https://example.com/a", "总结 https://example.com/post/1", "https://example.com/a", "翻译一下 https://example.com/en/doc.pdf",
		"运行这段代码", "算一下 2 的 100 次方", "run this code", "帮我算一下 3.5 乘以 12",
	}
)

// TestAutoToolTriggerCorpus 见 docs/auto-tools.md 10.L1：仓库内自造的样例集（不含真实用户数据），角色扮演误报必须为 0，编程问答、翻译、日常问答各不超过
// 写死的上限，应命中的漏报为 0。失败时只打印样例编号与类别
func TestAutoToolTriggerCorpus(t *testing.T) {
	roleplay, coding, translation, daily, expected := autoCorpusRoleplay, autoCorpusCoding, autoCorpusTranslation, autoCorpusDaily, autoCorpusExpected
	hits := func(name string, samples []string) []string {
		var found []string
		for index, sample := range samples {
			if tools := autoTriggerTools(sample); len(tools) > 0 {
				found = append(found, fmt.Sprintf("%s#%d→%v", name, index+1, tools))
			}
		}
		return found
	}
	const otherLimit = 2
	if found := hits("角色扮演", roleplay); len(found) != 0 {
		t.Errorf("角色扮演误报必须为 0：%v", found)
	}
	for _, group := range []struct {
		name    string
		samples []string
	}{{"编程问答", coding}, {"翻译", translation}, {"日常问答", daily}} {
		if found := hits(group.name, group.samples); len(found) > otherLimit {
			t.Errorf("%s误报 %d 条，超过上限 %d：%v", group.name, len(found), otherLimit, found)
		}
	}
	for index, sample := range expected {
		if len(autoTriggerTools(sample)) == 0 {
			t.Errorf("应命中#%d 漏报", index+1)
		}
	}
	if len(roleplay) < 40 || len(coding) < 30 || len(translation) < 30 || len(daily) < 30 || len(expected) < 30 {
		t.Fatalf("语料条数不足：%d %d %d %d %d", len(roleplay), len(coding), len(translation), len(daily), len(expected))
	}
}
