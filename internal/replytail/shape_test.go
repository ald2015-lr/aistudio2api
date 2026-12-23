package replytail

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// 新口径（Kind、Classify、ClosersOnly、ClosedAfter）的规则测试；语料表见 corpus_test.go，v1 口径见 replytail_test.go

// kindOf 返回 prefill 之后按 chunks 逐段写入的新口径取值
func kindOf(prefill string, chunks ...string) string {
	shape := New(prefill)
	for _, chunk := range chunks {
		shape.Write(chunk)
	}
	return shape.Kind()
}

// TestReplyTailFenceRules 栅栏规则：列表标记与开头栅栏同一行时照样认、闭合；行首三反引号的行内代码不是栅栏；```` 不被更短的 ``` 关；
// ~~~ 块里的 ``` 行是内容；引用块里的代码块在引用结束时随之结束；客户端预填充打开的代码块由模型闭合；CRLF 与 LF 结论相同；
// 信息串不是单个语言名的 ~~~（没有信息串，或分隔线、唱词一类带空格、波浪号、非 ASCII 字符的写法）为 fence_tilde（Bare），单个语言名（前面可以有
// 空格）为 fence；闭合栅栏可以更长、后面不能再有文字；缩进不限；预填充最后一行没有换行时与正文接在同一行
func TestReplyTailFenceRules(t *testing.T) {
	for _, test := range []struct {
		name, prefill, text, want, legacy string
	}{
		{name: "列表栅栏闭合", text: "- ```bash\n  ls -la\n  ```\n- 以上命令列出全部文件。", want: "end", legacy: "fence"},
		{name: "行首三反引号的行内代码", text: "```npm install``` 之后再运行 ```npm start``` 就行。", want: "end", legacy: "fence"},
		{name: "```` 被 ``` 关", text: "````\ncode\n```\n", want: "fence", legacy: "end"},
		{name: "~~~ 块里有 ```js", text: "~~~markdown\n```js\n~~~\n注意 ~~~ 和反引号都可以做栅栏。", want: "end", legacy: "fence"},
		{name: "引用块里的代码块没闭合", text: "> 官方示例：\n> ```js\n> fetch(url)\n", want: "fence", legacy: "end"},
		{name: "引用结束时代码块随之结束", text: "> 官方示例：\n> ```js\n> fetch(url)\n\n以上摘自文档。", want: "end", legacy: "end"},
		{name: "预填充的代码块由模型闭合", prefill: "```json\n", text: "{\"a\": 1}\n```\n", want: "end", legacy: "fence"},
		{name: "预填充的代码块没闭合", prefill: "```json\n", text: "{\"a\": 1,\n", want: "fence", legacy: "open"},
		{name: "预填充的最后一行与正文接在同一行", prefill: "```", text: "go\nx := 1\n", want: "fence", legacy: "open"},
		{name: "CRLF 没闭合", text: "```js\r\nfoo();\r\n", want: "fence", legacy: "fence"},
		{name: "CRLF 闭合", text: "```js\r\nfoo();\r\n```\r\n完成。\r\n", want: "end", legacy: "end"},
		{name: "裸 ~~~ 当分隔线", text: "第一幕\n~~~\n她推开门。", want: "fence_tilde", legacy: "end"},
		{name: "~~~ 后只有空白也算裸", text: "第一幕\n~~~  \n她推开门。", want: "fence_tilde", legacy: "end"},
		{name: "~~~ 带信息串", text: "~~~yaml\nport: 1\n", want: "fence", legacy: "open"},
		{name: "~~~ 空格后的语言名", text: "~~~ python\nprint(1)\n", want: "fence", legacy: "end"},
		{name: "~~~ 语言名带符号", text: "~~~c++\nint x;\n", want: "fence", legacy: "open"},
		{name: "~~~ 次日 ~~~ 当分隔线", text: "她推开门。\n\n~~~ 次日 ~~~\n\n阳光洒进来。", want: "fence_tilde", legacy: "end"},
		{name: "~~~ 唱词", text: "她轻声哼着：\n~~~啦啦啦~~~\n", want: "fence_tilde", legacy: "end"},
		{name: "~~~ 接全角波浪号", text: "第一幕\n~~~～～～\n她推开门。", want: "fence_tilde", legacy: "end"},
		{name: "~~~ 接表情", text: "晚安\n~~~❤\n", want: "fence_tilde", legacy: "end"},
		{name: "长 ~~~ 夹章节名", text: "~~~~~~~~ 第二章 ~~~~~~~~\n夜深了。", want: "fence_tilde", legacy: "end"},
		{name: "~~~ 两个词", text: "~~~ The End\n", want: "fence_tilde", legacy: "open"},
		{name: "信息串里有反引号不是栅栏", text: "```a`b\n说明。", want: "end", legacy: "fence"},
		{name: "闭合栅栏更长", text: "```\ncode\n`````\n完成。", want: "end", legacy: "end"},
		{name: "闭合栅栏后面跟了文字", text: "```bash\nls\n``` 这样就能看到文件了。", want: "fence", legacy: "end"},
		{name: "缩进 6 格的栅栏", text: "- 后端\n  - 启动：\n      ```sh\n      make run\n", want: "fence", legacy: "fence"},
		{name: "``` 块里有一行 ~~~", text: "```\n~~~\n```\n完成。", want: "end", legacy: "end"},
		{name: "两个反引号不是栅栏", text: "说明\n``\n代码", want: "cjk_short", legacy: "open"},
	} {
		if got := kindOf(test.prefill, test.text); got != test.want {
			t.Errorf("%s：tail_kind = %q，期望 %q", test.name, got, test.want)
		}
		if got := Classify(test.prefill, test.text); got.Sub != test.want || (got.Kind == "fence") != (test.want == "fence" || test.want == "fence_tilde") {
			t.Errorf("%s：Classify = %+v，期望 %q", test.name, got, test.want)
		}
		shape := New(test.prefill)
		shape.Write(test.text)
		if got := shape.LegacyTail(); got != test.legacy {
			t.Errorf("%s：LegacyTail = %q，期望 %q（v1 口径不变，不看预填充）", test.name, got, test.legacy)
		}
	}
	// 没闭合的代码块：字符、长度、引用层数与闭合写法；裸 ~~~ 带 Bare
	for _, test := range []struct {
		text   string
		fence  Fence
		closer string
		bare   bool
	}{
		{text: "````md\nx\n", fence: Fence{Char: '`', Run: 4}, closer: "````"},
		{text: "> > ```js\n> > x\n", fence: Fence{Char: '`', Run: 3, Quote: 2}, closer: "> > ```"},
		{text: "~~~~\nx\n", fence: Fence{Char: '~', Run: 4}, closer: "~~~~", bare: true},
		{text: "1. 步骤\n   ~~~sh\n   ls\n", fence: Fence{Char: '~', Run: 3}, closer: "~~~"},
		{text: "她推开门。\n\n~~~ 次日 ~~~\n\n阳光洒进来。", fence: Fence{Char: '~', Run: 3}, closer: "~~~", bare: true},
		{text: "~~~~~~~~ 第二章 ~~~~~~~~\n夜深了。", fence: Fence{Char: '~', Run: 8}, closer: "~~~~~~~~", bare: true},
		{text: "~~~ objective-c\nx\n", fence: Fence{Char: '~', Run: 3}, closer: "~~~"},
	} {
		result := Classify("", test.text)
		if result.Kind != "fence" || result.Fence != test.fence || result.Fence.Closer() != test.closer || result.Bare != test.bare {
			t.Errorf("%q：%+v，闭合写法 %q，期望 %+v、%q、Bare=%t", test.text, result, result.Fence.Closer(), test.fence, test.closer, test.bare)
		}
	}
}

// TestReplyTailTagRules 标签规则：句中的泛型、占位符、比较符号、行内代码（含双反引号）里的标签都不算；行首打开、没闭合的自定义标签为 tag；
// 停在 HTML 标签属性里、没写完的注释为 tag_head；HTML 元素（<details>）与自闭合标签（<br/>）不算；打开标签在 2 KB 窗口外也算（v1 为 end）；
// 打开标签接在正文后面、是这一行最后一样东西时算；结束标签弹到同名那一层（不分大小写）；代码块里的标签不算；预填充里打开的标签也算；
// HTML 注释（可以跨行）里的开始与结束标签都不算，注释前后同一行的标签照常按行首、行末判断
func TestReplyTailTagRules(t *testing.T) {
	long := "<reply>\n" + strings.Repeat("这是一段很长的正文，内容本身没有意义。\n", 150) + "这就是全部内容。"
	for _, test := range []struct {
		name, prefill, text, want string
	}{
		{name: "句中的泛型", text: "这个函数返回 Vec<String>，调用方负责释放。", want: "end"},
		{name: "句中的占位符", text: "然后运行 git checkout <branch-name> 切到你的分支。", want: "end"},
		{name: "比较符号", text: "当 a<b 时，结果为真。", want: "end"},
		{name: "行末的比较符号", text: "条件是 a<b", want: "ascii_short"},
		{name: "行末的泛型", text: "返回类型是 Vec<String>", want: "end"},
		{name: "引用里的行首标签", text: "> <status>HP 10\n> 继续", want: "tag"},
		{name: "同名标签嵌套只弹出一层", text: "<note>\n<note>\n</note>\n", want: "tag"},
		{name: "标签没闭合又停在标签头里", text: "<status>\nHP\n<span cl", want: "tag_head"},
		{name: "双反引号行内代码", text: "直接写 ``<reply>`` 就行。", want: "end"},
		{name: "行首的状态栏没闭合", text: "……她点了点头。\n\n<status>\n时间：傍晚\n", want: "tag"},
		{name: "停在 HTML 标签属性里", text: "<status>正常</status>\n<div class=\"a", want: "tag_head"},
		{name: "注释没写完", text: "正文写完了。\n<!-- 状态：进行中", want: "tag_head"},
		{name: "注释里出现过 >", text: "正文。\n<!-- a > b", want: "ascii_short"},
		{name: "标签名写到一半", text: "……她笑了。\n<sta", want: "tag_head"},
		{name: "行内代码里的标签头", text: "写成 `<div class=\"a` 就行", want: "cjk_prose"},
		{name: "HTML 容器不算", text: "<details>\n<summary>角色状态</summary>\n体力：80\n", want: "digit"},
		{name: "自闭合标签不算", text: "第一段<br/>", want: "end"},
		{name: "自闭合自定义标签不算", text: "<divider/>\n继续", want: "cjk_short"},
		{name: "窗口外打开的标签", text: long, want: "tag"},
		{name: "打开标签是这一行最后一样东西", text: "……她笑了。<status>\nHP 100\n", want: "tag"},
		{name: "打开标签后同一行还有内容", text: "……她笑了。<status>HP 100", want: "digit"},
		{name: "闭合外层时内层一起弹出", text: "<outer>\n<inner>\nx\n</outer>", want: "end"},
		{name: "大小写不同的闭合", text: "<Status>\nHP 100\n</STATUS>", want: "end"},
		{name: "代码块里的标签", text: "```xml\n<config>\n```\n配置如上。", want: "end"},
		{name: "预填充打开的标签没闭合", prefill: "<status>\n", text: "HP 10\n", want: "tag"},
		{name: "预填充打开的标签由模型闭合", prefill: "<thinking>\n", text: "先想想。\n</thinking>\n好的，答案是 42。", want: "end"},
		{name: "跨行注释里的标签", text: "<!--\n<status>\n-->\n正文。", want: "end"},
		{name: "同一行注释里的标签", text: "<!-- <status> -->\n正文。", want: "end"},
		{name: "注释里的结束标签不弹出", text: "<status>\nHP 10\n<!-- </status> -->\n", want: "tag"},
		{name: "注释之后的行首标签", text: "<!-- 状态栏 --> <status>\nHP 10\n", want: "tag"},
		{name: "注释之前的行末标签", text: "正文。<status><!-- 开始 -->\nHP 10\n", want: "tag"},
		{name: "两段注释之间的文字", text: "<!-- a --><b1><!-- c -->\nx\n", want: "tag"},
		{name: "注释没闭合时之后的标签", text: "<!-- 草稿\n<status>\nHP 10\n", want: "digit"},
		{name: "预填充里没闭合的注释", prefill: "<!--\n", text: "<status>\n-->\n正文。", want: "end"},
		{name: "行内代码里的注释开头", text: "写 `<!--` 开头。\n<status>\nHP 10\n", want: "tag"},
	} {
		if got := kindOf(test.prefill, test.text); got != test.want {
			t.Errorf("%s：tail_kind = %q，期望 %q", test.name, got, test.want)
		}
	}
	shape := New("")
	shape.Write(long)
	if shape.LegacyTail() != "end" {
		t.Errorf("窗口外打开的标签：LegacyTail = %q，期望 end（v1 只看末尾 2 KB）", shape.LegacyTail())
	}
	// Tags 按打开顺序、原样大小写；Closed 为小写、去重、按第一次出现的顺序
	result := Classify("", "<x1>x</x1>\n<Outer>\n<y1>\n</Y1>\n</X1>\n<Inner>\n<b>\n</p>\n")
	if !reflect.DeepEqual(result.Tags, []string{"Outer", "Inner"}) || !reflect.DeepEqual(result.Closed, []string{"x1", "y1"}) || result.Head {
		t.Errorf("标签栈 = %+v", result)
	}
	// 栈最多 16 层（丢掉最外层），闭合写法最多记 32 个
	var many, closings strings.Builder
	for index := range 20 {
		fmt.Fprintf(&many, "<t%d>\n", index)
	}
	for index := range 40 {
		fmt.Fprintf(&closings, "</c%d>", index)
	}
	result = Classify("", many.String()+closings.String())
	if len(result.Tags) != 16 || result.Tags[0] != "t4" || result.Tags[15] != "t19" || len(result.Closed) != 32 || result.Closed[31] != "c31" {
		t.Errorf("栈 %d 层（%v）、闭合写法 %d 个，期望 16、t4…t19、32", len(result.Tags), result.Tags, len(result.Closed))
	}
	// 不配对的反引号串不是行内代码，里面的结束标签照样算闭合写法
	if got := Classify("", "说明 `</note>`` 继续").Closed; !reflect.DeepEqual(got, []string{"note"}) {
		t.Errorf("不配对的反引号里的结束标签：Closed = %v，期望 [note]", got)
	}
	if got := Classify("", "说明 `</note>` 继续").Closed; got != nil {
		t.Errorf("行内代码里的结束标签：Closed = %v，期望没有", got)
	}
	// 停在标签头里只看去掉代码之后正文的末尾 4 KB
	for _, test := range []struct {
		filler int
		want   string
	}{{filler: 4096 - 64, want: "tag_head"}, {filler: 4096 + 64, want: "ascii_short"}} {
		if got := kindOf("", "正文。\n<span title=\"", strings.Repeat("x", test.filler)); got != test.want {
			t.Errorf("标签头之后 %d 字节：tail_kind = %q，期望 %q", test.filler, got, test.want)
		}
	}
}

// TestReplyTailOpenKinds open 的 19 个细分各 2 例：只看最后一个非空行与最后一个字符，按顺序取第一条命中的规则；call 为正文之后交出了
// 客户端函数调用；预填充的最后一行与正文接在同一行时按接起来的一行判断
func TestReplyTailOpenKinds(t *testing.T) {
	cases := map[string][2]string{
		"heading":     {"## 一、背景\n这个项目始于 2020 年。\n\n## 二、方案", "### 3. 总结"},
		"rule":        {"第一章完。\n\n---", "结束\n_ _ _"},
		"table":       {"| 名称 | 价格 |\n|---|---|\n| 苹果 | 5 元 |", "| a | b |"},
		"table_cut":   {"| 名称 | 价格 |\n|---|---|\n| 苹果 | 5", "| a | b"},
		"colon":       {"具体步骤如下：", "```bash\nmake\n```\nSteps:"},
		"comma":       {"首先，我们需要准备以下材料，", "第一，保持冷静；"},
		"connector":   {"请参考以下说明（", "所以 x = "},
		"list":        {"推荐的工具有：\n- VS Code\n- Vim", "操作步骤：\n1. 打开设置\n2. 选择退出登录"},
		"quote":       {"孔子说过：\n\n> 学而时习之，不亦说乎", "> quoted text here"},
		"url":         {"官方文档：https://example.com/docs/getting-started", "see www.example.com/a"},
		"digit":       {"这批货一共有 3", "当前最新版本是 1.2.3"},
		"soft_end":    {"好的呀，那我们明天见～", "谢谢你的夸奖 ^_^"},
		"cjk_prose":   {"他转过身，看见了", "那天晚上雨一直下个不停街上的行人越来越少她撑着伞站在路口"},
		"cjk_short":   {"静夜思\n\n床前明月光\n疑是地上霜", "如有问题随时联系。\n\n祝好\n小林"},
		"ascii_func":  {"The answer is", "We need to"},
		"ascii_prose": {"Let me know if you need anything else", "This approach works well for deploym"},
		"ascii_short": {"Best regards from the team", "我们推荐使用 Kubernetes"},
		"other":       {"因此结果为 $$x^2 + y^2 = r^2$$", "增长了 5%"},
	}
	for want, texts := range cases {
		for _, text := range texts {
			if got := kindOf("", text); got != want {
				t.Errorf("%q：tail_kind = %q，期望 %q", text, got, want)
			}
		}
	}
	for _, text := range []string{"我来帮你查一下天气：", "Let me check the weather"} {
		shape := New("")
		shape.Write(text)
		shape.NoteCall()
		if got := shape.Kind(); got != "call" {
			t.Errorf("%q 之后交出函数调用：tail_kind = %q，期望 call", text, got)
		}
	}
	if len(cases)+1 != 19 {
		t.Fatalf("open 细分 %d 类，期望 19", len(cases)+1)
	}
	if got := kindOf("## ", "Title"); got != "heading" {
		t.Errorf("预填充 \"## \" 之后接 Title：tail_kind = %q，期望 heading", got)
	}
}

// TestReplyTailNoteCall 函数调用之后只有空白（包括切在多字节字符中间的全角空格）仍为 call，之后再有非空白的正文就不再算；正文以写完的
// 字符结尾时为 end（call 只是 open 的细分）；只有调用、没有正文时为空串
func TestReplyTailNoteCall(t *testing.T) {
	shape := New("")
	shape.Write("我来查一下：")
	shape.NoteCall()
	for _, chunks := range [][]string{{"\n  "}, {"\xe3\x80", "\x80"}} {
		for _, chunk := range chunks {
			shape.Write(chunk)
		}
		if got := shape.Kind(); got != "call" {
			t.Fatalf("调用之后写入 %q：tail_kind = %q，期望 call", chunks, got)
		}
	}
	shape.Write("好的")
	if got := shape.Kind(); got != "cjk_short" {
		t.Fatalf("调用之后又有正文：tail_kind = %q，期望 cjk_short", got)
	}
	shape.NoteCall()
	if got := shape.Kind(); got != "call" {
		t.Fatalf("又交出调用：tail_kind = %q，期望 call", got)
	}
	ended := New("")
	ended.Write("好的。")
	ended.NoteCall()
	if got := ended.Kind(); got != "end" {
		t.Errorf("以句号结尾再交出调用：tail_kind = %q，期望 end", got)
	}
	only := New("```json\n")
	only.NoteCall()
	only.Write(" \n")
	if got := only.Kind(); got != "" {
		t.Errorf("只有调用与空白：tail_kind = %q，期望空串（预填充不算正文）", got)
	}
}

// TestReplyTailStreamEqualsClassify 每条语料（另加几条在同一行里先弹出再打开标签、代码块之后停在标签头里、跨行与同一行的 HTML 注释、~~~ 分隔线的）
// 在每个字节位置切成两段（会切在多字节字符中间与 \r\n 中间）流式写入，结构、取值与 Classify 整段的结果完全相同；切开处先取一次结果（在副本上
// 把当前行当作最后一行处理，不改状态）；另按 1 字节一段写入；LegacyTail 不看预填充，与不带预填充时相同
func TestReplyTailStreamEqualsClassify(t *testing.T) {
	samples := append([]corpusSample(nil), corpus...)
	for index, text := range []string{
		"<a1>\n<b1>\n</b1><c1>\nx\n",
		"```go\ncode\n```\n<note>\n正文 > 结束 <span sty",
		"> ```js\n> x\n\n<!-- c",
		"<outer>\n```\n<x>\n```\n</outer><s1>",
		"<!--\n<status>\n--> <s2>\n正文。<s3><!-- 开始 -->\nHP 10\n<!-- 未完 <x>\n",
		"她推开门。\n\n~~~ 次日 ~~~\n阳光洒进来。",
	} {
		samples = append(samples, corpusSample{id: fmt.Sprintf("extra%d", index), text: text, prefill: "~~~\nx\n~~~\n"})
	}
	for _, sample := range samples {
		want := Classify(sample.prefill, sample.text)
		legacy := New("")
		legacy.Write(sample.text)
		for cut := 0; cut <= len(sample.text); cut++ {
			shape := New(sample.prefill)
			shape.Write(sample.text[:cut])
			_ = shape.result()
			shape.Write(sample.text[cut:])
			if got := shape.result(); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s 在第 %d 字节切开：%+v，整段 %+v", sample.id, cut, got, want)
			}
			if shape.LegacyTail() != legacy.LegacyTail() || shape.bytes != int64(len(sample.text)) {
				t.Fatalf("%s 在第 %d 字节切开：LegacyTail = %q（不带预填充 %q）、字节 %d", sample.id, cut, shape.LegacyTail(), legacy.LegacyTail(),
					shape.bytes)
			}
		}
		shape := New(sample.prefill)
		for index := range len(sample.text) {
			shape.Write(sample.text[index : index+1])
		}
		if got := shape.result(); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s 按 1 字节一段：%+v，整段 %+v", sample.id, got, want)
		}
	}
}

// TestParseClasses ANTI_TRUNCATION_TAIL_CHECK 的解析：空为默认 fence,tag；off 为关闭；类别不分大小写、去空白、去重、顺序不限；off 与类别
// 同时出现、不认识的名称（open 的细分在试点之前都不认）与只有空项为无效；String 为规范写法
func TestParseClasses(t *testing.T) {
	for _, test := range []struct {
		value     string
		classes   Classes
		off, ok   bool
		canonical string
	}{
		{value: "", classes: DefaultClasses, ok: true, canonical: "fence,tag"},
		{value: "  ", classes: DefaultClasses, ok: true, canonical: "fence,tag"},
		{value: "off", off: true, ok: true, canonical: "off"},
		{value: " OFF ", off: true, ok: true, canonical: "off"},
		{value: "fence", classes: ClassFence, ok: true, canonical: "fence"},
		{value: "tag", classes: ClassTag, ok: true, canonical: "tag"},
		{value: "TAG , fence", classes: ClassFence | ClassTag, ok: true, canonical: "fence,tag"},
		{value: "fence,fence", classes: ClassFence, ok: true, canonical: "fence"},
		{value: "fence,", classes: ClassFence, ok: true, canonical: "fence"},
		{value: "off,fence"},
		{value: "colon"},
		{value: "fence,colon"},
		{value: ","},
		{value: "true"},
	} {
		classes, off, ok := ParseClasses(test.value)
		if classes != test.classes || off != test.off || ok != test.ok {
			t.Errorf("%q：(%v, %t, %t)，期望 (%v, %t, %t)", test.value, classes, off, ok, test.classes, test.off, test.ok)
		}
		if ok && classes.String() != test.canonical {
			t.Errorf("%q：规范写法 %q，期望 %q", test.value, classes.String(), test.canonical)
		}
	}
	if DefaultClasses.String() != "fence,tag" || Classes(0).String() != "off" {
		t.Fatalf("规范写法：默认 %q，关闭 %q", DefaultClasses.String(), Classes(0).String())
	}
}

// TestReplyTailClosersOnly 新正文只有闭合 before 的栅栏行（只认第一行；同种字符、不短于打开的长度、同样层数的引用标记）、闭合 before 里
// 没闭合标签的 </name>（不分大小写）与空白时为真；有别的内容、闭合别的标签、换了栅栏字符或少了引用标记时为假
func TestReplyTailClosersOnly(t *testing.T) {
	fence := Classify("", "示例：\n```go\nfunc main() {}\n")
	quoted := Classify("", "> ```js\n> x\n")
	tag := Classify("", "<status>\nHP 10\n")
	both := Classify("", "<note>\n```\nx\n")
	head := Classify("", "<span style=\"color:")
	for _, test := range []struct {
		name   string
		added  string
		before Result
		want   bool
	}{
		{name: "闭合栅栏", added: "```\n", before: fence, want: true},
		{name: "换行后闭合栅栏", added: "\n```", before: fence, want: true},
		{name: "更长的闭合栅栏", added: "````", before: fence, want: true},
		{name: "只有空白", added: " \n\t", before: fence, want: true},
		{name: "闭合后又打开一个", added: "```\n```\n", before: fence},
		{name: "有内容", added: "// done\n```", before: fence},
		{name: "换了栅栏字符", added: "~~~", before: fence},
		{name: "引用块里的闭合", added: "> ```", before: quoted, want: true},
		{name: "少了引用标记", added: "```", before: quoted},
		{name: "闭合标签", added: "</status>", before: tag, want: true},
		{name: "闭合标签不分大小写", added: "\n</STATUS>\n", before: tag, want: true},
		{name: "闭合别的标签", added: "</other>", before: tag},
		{name: "又打开同名标签", added: "<status>", before: tag},
		{name: "先写内容再闭合", added: "HP 11\n</status>", before: tag},
		{name: "栅栏与标签都闭合", added: "```\n</note>\n", before: both, want: true},
		{name: "写完标签头", added: "red\">", before: head},
	} {
		if got := ClosersOnly(test.added, test.before); got != test.want {
			t.Errorf("%s：ClosersOnly(%q) = %t，期望 %t", test.name, test.added, got, test.want)
		}
	}
}

// TestReplyTailStripClosers 返回闭合以外的内容（去掉闭合 before 的栅栏行与 </name>、再去掉首尾空白），规则与 ClosersOnly 相同：只剩闭合时为空
func TestReplyTailStripClosers(t *testing.T) {
	fence := Classify("", "示例：\n```go\nfunc main() {}\n")
	tag := Classify("", "<status>\nHP 10\n")
	for _, test := range []struct {
		name, added string
		before      Result
		want        string
	}{
		{name: "只有闭合", added: "\n```\n", before: fence, want: ""},
		{name: "内容加闭合", added: "\n// done\n```", before: fence, want: "// done"},
		{name: "第二个同样的栅栏行另开代码块", added: "```\n```", before: fence, want: "```"},
		{name: "闭合标签之后另开", added: "</status>\n<note>\n补充", before: tag, want: "<note>\n补充"},
		{name: "闭合别的标签", added: "</other>", before: tag, want: "</other>"},
	} {
		got := StripClosers(test.added, test.before)
		if got != test.want || ClosersOnly(test.added, test.before) != (test.want == "") {
			t.Errorf("%s：StripClosers(%q) = %q，期望 %q", test.name, test.added, got, test.want)
		}
	}
}

// TestReplyTailClosedAfter 数 prefill+base 结束时没闭合的结构里有几个在写入 added 的过程中被收住：栅栏被闭合或随引用结束、标签被弹出
// （闭合外层时内层一起算）、标签头写完；之后另开的结构不抵消；base 最后一行没有换行时打开的标签同样认得出
func TestReplyTailClosedAfter(t *testing.T) {
	block := "示例：\n```go\nfunc main() {}\n"
	for _, test := range []struct {
		name, prefill, base, added string
		want                       int
	}{
		{name: "闭合栅栏", base: block, added: "```\n", want: 1},
		{name: "闭合栅栏后另开标签", base: block, added: "```\n<note>\n补充\n", want: 1},
		{name: "闭合栅栏后另开代码块", base: block, added: "```\n```py\nx\n", want: 1},
		{name: "接着写代码", base: block, added: "补充\n", want: 0},
		{name: "闭合栅栏分两段到达", base: "```go\ncode\n``", added: "`\n", want: 1},
		{name: "引用结束", base: "> ```js\n> x\n", added: "\n正文", want: 1},
		{name: "预填充的代码块", prefill: "```json\n", base: "{\"a\":1}\n", added: "```", want: 1},
		{name: "闭合标签", base: "<status>\nHP 10\n", added: "</status>", want: 1},
		{name: "没闭合标签", base: "<status>\nHP 10\n", added: "x", want: 0},
		{name: "闭合外层", base: "<outer>\n<inner>\n", added: "</outer>", want: 2},
		{name: "最后一行打开的标签", base: "正文\n<note>", added: "\n内容\n</note>", want: 1},
		{name: "最后一行的标签在 base 里就闭合了", base: "<note>\nx</note>", added: "\n补充", want: 0},
		{name: "标签头写完", base: "<span style=\"color:", added: "red\">完</span>", want: 1},
		{name: "标签头没写完", base: "<span style=\"color:", added: "red", want: 0},
		{name: "标签头前面有 >", base: "a > b <span sty", added: "le", want: 0},
		{name: "标签头前面有 >，之后写完", base: "a > b <span sty", added: "le=\"x\">\n", want: 1},
		{name: "栅栏与标签", base: "<note>\n```\nx\n", added: "```\n</note>\n", want: 2},
	} {
		if got := ClosedAfter(test.prefill, test.base, test.added); got != test.want {
			t.Errorf("%s：ClosedAfter = %d，期望 %d", test.name, got, test.want)
		}
	}
}

// TestReplyTailFenceClosedBy 闭合判断（结尾核对轮的接缝用）：同种字符、不短于打开的长度、后面只有空白，缩进不限；引用块里的代码块要带同样层数的
// 引用标记（少了不算，多出的一层算内容）；列表标记不去掉；行尾的 \r 不影响
func TestReplyTailFenceClosedBy(t *testing.T) {
	plain := Fence{Char: '`', Run: 3}
	quoted := Fence{Char: '`', Run: 3, Quote: 1}
	tilde := Fence{Char: '~', Run: 4}
	for _, test := range []struct {
		name  string
		fence Fence
		line  string
		want  bool
	}{
		{name: "闭合栅栏", fence: plain, line: "```", want: true},
		{name: "更长的闭合栅栏", fence: plain, line: "`````", want: true},
		{name: "缩进 4 格", fence: plain, line: "    ```", want: true},
		{name: "Tab 缩进、行尾空白与 \\r", fence: plain, line: "\t``` \r", want: true},
		{name: "后面跟了文字", fence: plain, line: "``` done", want: false},
		{name: "太短", fence: plain, line: "``", want: false},
		{name: "换了字符", fence: plain, line: "~~~", want: false},
		{name: "带列表标记", fence: plain, line: "- ```", want: false},
		{name: "粘在代码后面", fence: plain, line: "npm i```", want: false},
		{name: "空行", fence: plain, line: "", want: false},
		{name: "引用里的闭合栅栏", fence: quoted, line: "> ```", want: true},
		{name: "引用标记前后有空白", fence: quoted, line: "  >   ```", want: true},
		{name: "少了引用标记", fence: quoted, line: "```", want: false},
		{name: "多了一层引用", fence: quoted, line: "> > ```", want: false},
		{name: "~~~~ 被 ~~~ 关不上", fence: tilde, line: "~~~", want: false},
		{name: "~~~~ 被 ~~~~~ 关", fence: tilde, line: "~~~~~", want: true},
		{name: "零值", fence: Fence{}, line: "```", want: false},
	} {
		if got := test.fence.ClosedBy(test.line); got != test.want {
			t.Errorf("%s：%+v.ClosedBy(%q) = %t，期望 %t", test.name, test.fence, test.line, got, test.want)
		}
	}
}
