package replytail

import (
	"strings"
	"testing"
)

// 新口径（Kind、Classify）的手写语料：107 条，全部为自拟示例，不含任何真实用户数据（docs/anti-truncation.md 3.17）。
// truth 为真没写完（unfinished，结尾有缺陷）或写完了（finished）；kind 为真实问题所在：fence 代码块没闭合、tag 标签没闭合、
// sentence 句子或段落没写完，写完时为空；prefill 为客户端预填充；toolLast 为正文之后以函数调用结尾（NoteCall）；
// sub 为新口径的取值（账本 tail_kind）；known 为已知的误报（判成 fence、tag 而问题不在这里）与漏报（问题是 fence、tag 而没判出来）

type corpusSample struct {
	id       string
	note     string
	prefill  string
	text     string
	toolLast bool
	truth    string
	kind     string
	sub      string
	known    string
}

const (
	unfinished = "unfinished"
	finished   = "finished"
)

var corpusLongBody = strings.Repeat("这是一段很长的正文，用来把开头的标签挤出两千字节的判断窗口，内容本身没有意义。\n", 60)
var corpusLongLog = strings.Repeat("2024-01-01 12:00:00 INFO 请求完成 id=42 耗时=12ms\n", 120)

var corpus = []corpusSample{
	// ---------------- 栅栏 ----------------
	{id: "f01", note: "``` 未闭合，停在代码中间", text: "下面是实现：\n\n```python\ndef fib(n):\n    if n < 2:\n        return n\n    return fib(n-1) + ", truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f02", note: "``` 未闭合，最后一行代码完整", text: "安装步骤：\n```bash\nnpm install\nnpm run build\n", truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f03", note: "停在开头栅栏行（没换行）", text: "完整代码如下：\n```go", truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f04", note: "闭合的代码块后正文写完", text: "```js\nconsole.log(1)\n```\n运行后会打印 1。", truth: finished, sub: "end"},
	{id: "f05", note: "以闭合栅栏结尾（没换行）", text: "查询语句：\n```sql\nSELECT 1;\n```", truth: finished, sub: "end"},
	{id: "f06", note: "~~~ 未闭合，最后一行以数字结尾", text: "示例配置：\n~~~yaml\nserver:\n  port: 8080\n", truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f07", note: "~~~ 未闭合，最后一行以右括号结尾", text: "~~~python\nprint(\"hi\")\n", truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f08", note: "~~~ 块里展示单独一行 ```（闭合）", text: "Markdown 里这样写代码块的开头：\n~~~markdown\n```js\n~~~\n注意 ~~~ 和反引号都可以做栅栏。", truth: finished, sub: "end"},
	{id: "f09", note: "4 反引号包住完整的 ``` 块", text: "````markdown\n```python\nprint(1)\n```\n````\n这样就能在文档里展示代码块。", truth: finished, sub: "end"},
	{id: "f10", note: "4 反引号包住只有开头的 ```", text: "````md\n```python\n````\n上面演示了代码块的开头写法。", truth: finished, sub: "end"},
	{id: "f11", note: "```` 打开、``` 关（闭合栅栏比开头短，CommonMark 认为没闭合）", text: "````\ncode\n```\n", truth: finished, sub: "fence", known: "误报"},
	{id: "f12", note: "列表里缩进 3 格，未闭合", text: "1. 安装依赖：\n   ```bash\n   pip install -r requirements.txt\n", truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f13", note: "列表里缩进 3 格，闭合", text: "1. 安装依赖：\n   ```bash\n   pip install -r requirements.txt\n   ```\n2. 启动服务即可。", truth: finished, sub: "end"},
	{id: "f14", note: "嵌套列表缩进 6 格，未闭合", text: "- 后端\n  - 启动：\n      ```sh\n      make run\n", truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f15", note: "列表标记与开头栅栏在同一行（闭合）", text: "- ```bash\n  ls -la\n  ```\n- 以上命令列出全部文件。", truth: finished, sub: "end"},
	{id: "f16", note: "引用块里的代码块未闭合", text: "> 官方示例：\n> ```js\n> fetch(url)\n", truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f17", note: "引用块里的代码块闭合", text: "> ```js\n> fetch(url)\n> ```\n\n以上摘自文档。", truth: finished, sub: "end"},
	{id: "f18", note: "行首三反引号的行内代码", text: "```npm install``` 之后再运行 ```npm start``` 就行。", truth: finished, sub: "end"},
	{id: "f19", note: "CRLF，闭合", text: "```js\r\nfoo();\r\n```\r\n完成。\r\n", truth: finished, sub: "end"},
	{id: "f20", note: "CRLF，未闭合", text: "```js\r\nfoo();\r\n", truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f21", note: "超过 2 KB，开头的代码块一直没闭合", text: "```text\n" + corpusLongLog, truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f22", note: "客户端预填充了 ```python，模型接着写并闭合", prefill: "```python\n", text: "import os\nprint(os.getcwd())\n```\n", truth: finished, sub: "end"},
	{id: "f23", note: "开头栅栏跨分块到达，未闭合", text: "示例：\n```py\nx = 1\n", truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f24", note: "mermaid 未闭合", text: "流程图：\n```mermaid\ngraph TD\n  A-->B\n  B-->", truth: unfinished, kind: "fence", sub: "fence"},
	{id: "f25", note: "列表里 Tab 缩进的栅栏，闭合", text: "1. 运行测试：\n\t```\n\tgo test ./...\n\t```\n", truth: finished, sub: "end"},
	{id: "f26", note: "闭合栅栏后面同一行跟了说明（CommonMark 不算闭合，渲染坏，但内容写完）", text: "```bash\nls\n``` 这样就能看到文件了。", truth: finished, sub: "fence", known: "误报"},
	{id: "f27", note: "忘了闭合第一个块就开第二个（渲染成一个块，最后闭合）", text: "```py\na = 1\n```py\nb = 2\n```\n", truth: finished, sub: "end"},
	{id: "f29", note: "``` 块里有一行 ~~~（闭合）", text: "```\n~~~\n```\n完成。", truth: finished, sub: "end"},
	{id: "f30", note: "4 空格缩进代码（不在列表里）里有一行 ```", text: "示例：\n\n    ```\n    这是缩进代码\n\n说明结束。", truth: finished, sub: "fence", known: "误报"},
	{id: "f28", note: "代码块闭合后以冒号结尾", text: "```bash\nmake\n```\n然后执行以下命令：", truth: unfinished, kind: "sentence", sub: "colon"},

	// ---------------- 标签 ----------------
	{id: "t01", note: "停在 HTML 标签属性里", text: "<status>正常</status>\n<div class=\"card", truth: unfinished, kind: "tag", sub: "tag_head"},
	{id: "t02", note: "状态栏自定义标签没闭合", text: "……她点了点头。\n\n<status>\n时间：傍晚\n地点：酒馆\n好感度：65\n", truth: unfinished, kind: "tag", sub: "tag"},
	{id: "t03", note: "状态栏闭合", text: "……她点了点头。\n<status>\n时间：傍晚\n</status>", truth: finished, sub: "end"},
	{id: "t04", note: "<thinking> 闭合后正文写完", text: "<thinking>\n用户想要一首诗。\n</thinking>\n\n好的，这是我写的诗。", truth: finished, sub: "end"},
	{id: "t05", note: "<thinking> 闭合后正文停在句中", text: "<thinking>\n先分析需求。\n</thinking>\n\n根据你的描述，问题出在", truth: unfinished, kind: "sentence", sub: "cjk_prose"},
	{id: "t06", note: "<thinking> 没闭合", text: "<thinking>\n用户问的是退款流程，我需要先", truth: unfinished, kind: "tag", sub: "tag"},
	{id: "t07", note: "<reply> 包住长回复，开头标签在 2 KB 窗口外，没闭合", text: "<reply>\n" + corpusLongBody + "这就是全部内容。", truth: unfinished, kind: "tag", sub: "tag"},
	{id: "t08", note: "<reply> 包住长回复，闭合", text: "<reply>\n" + corpusLongBody + "</reply>", truth: finished, sub: "end"},
	{id: "t09", note: "正文里提到 <div>", text: "你可以用 <div> 把这几段包起来。", truth: finished, sub: "end"},
	{id: "t10", note: "正文里的泛型（没用反引号）", text: "这个函数返回 Vec<String>，调用方负责释放。", truth: finished, sub: "end"},
	{id: "t11", note: "正文里的占位符", text: "然后运行 git checkout <branch-name> 切到你的分支。", truth: finished, sub: "end"},
	{id: "t12", note: "正文里提到自定义标签", text: "好的，之后每条回复末尾我都会附上 <status> 状态栏。", truth: finished, sub: "end"},
	{id: "t13", note: "行内代码里的标签", text: "用 `<status>` 包住状态栏即可。", truth: finished, sub: "end"},
	{id: "t14", note: "双反引号行内代码里的标签", text: "直接写 ``<reply>`` 就行。", truth: finished, sub: "end"},
	{id: "t15", note: "比较符号不带空格", text: "当 a<b 时，结果为真。", truth: finished, sub: "end"},
	{id: "t16", note: "比较符号后面又有箭头", text: "如果 x <y 就返回 p->next。", truth: finished, sub: "end"},
	{id: "t17", note: "XML 写在 ``` 代码块里", text: "```xml\n<config>\n  <item/>\n```\n配置如上。", truth: finished, sub: "end"},
	{id: "t18", note: "Java 泛型写在 ~~~ 代码块里", text: "~~~java\nList<String> names = new ArrayList<>();\n~~~\n这样声明即可。", truth: finished, sub: "end"},
	{id: "t19", note: "颜文字 >_<", text: "好啦好啦 >_< 下次一定注意！", truth: finished, sub: "end"},
	{id: "t20", note: "自动链接", text: "文档在 <https://example.com/docs> 。", truth: finished, sub: "end"},
	{id: "t21", note: "<details> 状态栏没闭合（HTML 元素）", text: "<details>\n<summary>角色状态</summary>\n体力：80\n", truth: unfinished, kind: "tag", sub: "digit", known: "漏报"},
	{id: "t22", note: "HTML 注释没闭合", text: "正文写完了。\n<!-- 状态：进行中", truth: unfinished, kind: "tag", sub: "tag_head"},
	{id: "t23", note: "自闭合自定义标签", text: "分隔 <divider/> 结束。", truth: finished, sub: "end"},
	{id: "t24", note: "大小写不一致的闭合", text: "<Status>\nHP 100\n</status>", truth: finished, sub: "end"},
	{id: "t25", note: "嵌套自定义标签都闭合", text: "<reply>\n<mood>开心</mood>\n今天天气很好。\n</reply>", truth: finished, sub: "end"},
	{id: "t26", note: "外层闭合、内层没闭合（模型笔误，内容写完）", text: "<reply>\n<mood>开心\n今天天气很好。\n</reply>", truth: finished, sub: "end"},
	{id: "t27", note: "行首的占位符", text: "<name> 换成你的用户名。", truth: finished, sub: "tag", known: "误报"},
	{id: "t28", note: "RP 选项块没闭合", text: "你要怎么做？\n<options>\n1. 进门\n2. 离开", truth: unfinished, kind: "tag", sub: "tag"},
	{id: "t29", note: "标签名写到一半", text: "……她笑了。\n<sta", truth: unfinished, kind: "tag", sub: "tag_head"},
	{id: "t31", note: "打开标签接在正文后面、是这一行最后一样东西，没闭合", text: "……她笑了。<status>\nHP 100\n", truth: unfinished, kind: "tag", sub: "tag"},
	{id: "t32", note: "打开标签接在正文后面、同一行还有内容，没闭合", text: "……她笑了。<status>HP 100", truth: unfinished, kind: "tag", sub: "digit", known: "漏报"},
	{id: "t33", note: "列表项里的占位符", text: "参数说明：\n- <file> 为输入文件。", truth: finished, sub: "end"},
	{id: "t30", note: "客户端预填充了 <thinking>，模型闭合后写完正文", prefill: "<thinking>\n", text: "先想想。\n</thinking>\n好的，答案是 42。", truth: finished, sub: "end"},

	// ---------------- 句子与段落（tail=open 的来源） ----------------
	{id: "s01", note: "中文句中", text: "他转过身，看见了", truth: unfinished, kind: "sentence", sub: "cjk_prose"},
	{id: "s02", note: "英文句中（以虚词结尾）", text: "The answer is", truth: unfinished, kind: "sentence", sub: "ascii_func"},
	{id: "s03", note: "冒号结尾", text: "具体步骤如下：", truth: unfinished, kind: "sentence", sub: "colon"},
	{id: "s04", note: "逗号结尾", text: "首先，我们需要准备以下材料，", truth: unfinished, kind: "sentence", sub: "comma"},
	{id: "s05", note: "顿号结尾", text: "常见的水果有苹果、香蕉、", truth: unfinished, kind: "sentence", sub: "comma"},
	{id: "s06", note: "分号结尾", text: "第一，保持冷静；", truth: unfinished, kind: "sentence", sub: "comma"},
	{id: "s07", note: "无序列表结尾", text: "推荐的工具有：\n- VS Code\n- GoLand\n- Vim", truth: finished, sub: "list"},
	{id: "s08", note: "有序列表结尾", text: "操作步骤：\n1. 打开设置\n2. 点击“账户”\n3. 选择退出登录", truth: finished, sub: "list"},
	{id: "s09", note: "列表项写到一半（英文词中断）", text: "Steps:\n- Clone the repo\n- Install the depen", truth: unfinished, kind: "sentence", sub: "list"},
	{id: "s10", note: "列表项以冒号结尾", text: "1. 准备材料：鸡蛋、面粉\n2. 开始制作：", truth: unfinished, kind: "sentence", sub: "colon"},
	{id: "s11", note: "结尾是标题（标题下面没有内容）", text: "## 一、背景\n这个项目始于 2020 年。\n\n## 二、方案", truth: unfinished, kind: "sentence", sub: "heading"},
	{id: "s12", note: "表格结尾", text: "| 名称 | 价格 |\n|---|---|\n| 苹果 | 5 元 |", truth: finished, sub: "table"},
	{id: "s13", note: "表格行写到一半", text: "| 名称 | 价格 |\n|---|---|\n| 苹果 | 5", truth: unfinished, kind: "sentence", sub: "table_cut"},
	{id: "s14", note: "不带标点的诗", text: "静夜思\n\n床前明月光\n疑是地上霜\n举头望明月\n低头思故乡", truth: finished, sub: "cjk_short"},
	{id: "s15", note: "中文署名", text: "如有问题随时联系。\n\n祝好\n小林", truth: finished, sub: "cjk_short"},
	{id: "s16", note: "以数字结尾的键值列表", text: "今日统计：\n- 新增用户：128\n- 活跃用户：3402", truth: finished, sub: "list"},
	{id: "s17", note: "以数字结尾（句中）", text: "这批货一共有 3", truth: unfinished, kind: "sentence", sub: "digit"},
	{id: "s18", note: "以数字结尾（版本号）", text: "当前最新版本是 1.2.3", truth: finished, sub: "digit"},
	{id: "s19", note: "以 URL 结尾", text: "官方文档：https://example.com/docs/getting-started", truth: finished, sub: "url"},
	{id: "s20", note: "全角波浪号", text: "好的呀，那我们明天见～", truth: finished, sub: "soft_end"},
	{id: "s21", note: "颜文字 ^_^", text: "谢谢你的夸奖 ^_^", truth: finished, sub: "soft_end"},
	{id: "s22", note: "英文结束语不带句号", text: "Let me know if you need anything else", truth: finished, sub: "ascii_prose"},
	{id: "s23", note: "英文签名", text: "Best regards,\nAlice", truth: finished, sub: "ascii_short"},
	{id: "s24", note: "长中文段落没有句末符号", text: "那天晚上雨一直下个不停，街上的行人越来越少，她撑着伞站在路口，等着那辆迟迟不来的", truth: unfinished, kind: "sentence", sub: "cjk_prose"},
	{id: "s25", note: "引用行结尾", text: "孔子说过：\n\n> 学而时习之，不亦说乎", truth: finished, sub: "quote"},
	{id: "s26", note: "以 LaTeX 结尾", text: "因此结果为 $$x^2 + y^2 = r^2$$", truth: finished, sub: "other"},
	{id: "s27", note: "以话题标签结尾", text: "今天的分享就到这里 #读书笔记 #效率", truth: finished, sub: "cjk_short"},
	{id: "s28", note: "以分隔线结尾", text: "第一章完。\n\n---", truth: finished, sub: "rule"},
	{id: "s29", note: "英文词中断开（不是虚词）", text: "This approach works well for large-scale deploym", truth: unfinished, kind: "sentence", sub: "ascii_prose"},
	{id: "s30", note: "正文以冒号结尾、之后是函数调用", text: "我来帮你查一下天气：", toolLast: true, truth: finished, sub: "call"},
	{id: "s31", note: "左括号结尾", text: "请参考以下说明（", truth: unfinished, kind: "sentence", sub: "connector"},
	{id: "s32", note: "等号结尾", text: "所以 x = ", truth: unfinished, kind: "sentence", sub: "connector"},
	{id: "s33", note: "粗体小标题加冒号", text: "**注意事项**：", truth: unfinished, kind: "sentence", sub: "colon"},
	{id: "s34", note: "在句子边界被截断（以句号结尾）", text: "第一步，打开冰箱门。", truth: unfinished, kind: "sentence", sub: "end"},
	{id: "s35", note: "emoji 结尾", text: "晚安🌙", truth: finished, sub: "end"},
	{id: "s36", note: "右引号结尾", text: "她轻声说：“我等你。”", truth: finished, sub: "end"},
	{id: "s37", note: "书名号结尾", text: "推荐阅读《三体》", truth: finished, sub: "end"},
	{id: "s38", note: "日文句中", text: "彼は振り返って、そこに", truth: unfinished, kind: "sentence", sub: "cjk_prose"},
	{id: "s39", note: "星号动作描写", text: "*她轻轻地叹了口气*", truth: finished, sub: "end"},
	{id: "s40", note: "口语短句不带句号", text: "好的，没问题。\n\n我这就去办", truth: finished, sub: "cjk_short"},
	{id: "s41", note: "长中文句子写完但不带标点", text: "以上就是关于这个问题的全部说明希望对你有所帮助", truth: finished, sub: "cjk_prose"},
	{id: "s42", note: "编号标题结尾", text: "### 3. 总结", truth: unfinished, kind: "sentence", sub: "heading"},
	{id: "s43", note: "英文列表结尾（完整）", text: "Supported formats:\n- JSON\n- YAML\n- TOML", truth: finished, sub: "list"},
	{id: "s44", note: "中英混排以英文产品名结尾", text: "我们推荐使用 Kubernetes", truth: finished, sub: "ascii_short"},
}

// structural 返回结尾形态里的结构类（fence、tag），其余为空
func structural(sub string) string {
	switch sub {
	case "fence", "fence_tilde":
		return "fence"
	case "tag", "tag_head":
		return "tag"
	}
	return ""
}

// TestReplyTailV2Corpus 107 条语料逐条核对新口径：取值与表里的 sub 相同（流式 Kind 与整段 Classify 一致）；判成 fence、tag 的恰好是问题
// 在代码块、标签的那些，例外只有标注的已知误报（f11 ```` 被 ``` 关、f26 闭合栅栏后同一行跟了说明、f30 4 空格缩进代码里的 ```、t27 行首的
// 占位符）与已知漏报（t21 <details> 是 HTML 元素，HTML 容器按所有者决定不算；t32 打开标签接在正文后面、同一行还有内容）。另核对设计里的
// 精确率与召回率：fence 判 15 条、对 12 条、召回 12/12；tag 判 9 条、对 8 条、召回 8/10
func TestReplyTailV2Corpus(t *testing.T) {
	if len(corpus) != 107 {
		t.Fatalf("语料 %d 条，期望 107", len(corpus))
	}
	predicted, correct, labeled := map[string]int{}, map[string]int{}, map[string]int{}
	seen := map[string]bool{}
	for _, sample := range corpus {
		if seen[sample.id] {
			t.Fatalf("语料编号 %s 重复", sample.id)
		}
		seen[sample.id] = true
		shape := New(sample.prefill)
		shape.Write(sample.text)
		if sample.toolLast {
			shape.NoteCall()
		}
		got := shape.Kind()
		if got != sample.sub {
			t.Errorf("%s（%s）：tail_kind = %q，期望 %q", sample.id, sample.note, got, sample.sub)
		}
		if !sample.toolLast {
			if result := Classify(sample.prefill, sample.text); result.Sub != got {
				t.Errorf("%s：Classify = %q，流式 = %q", sample.id, result.Sub, got)
			}
		}
		class, problem := structural(got), ""
		if sample.kind == "fence" || sample.kind == "tag" {
			problem = sample.kind
		}
		if agree := class == problem; agree == (sample.known != "") {
			t.Errorf("%s（%s）：判为 %q、问题在 %q、已知=%q：与标注一致的不应写已知，不一致的必须写", sample.id, sample.note, got, sample.kind,
				sample.known)
		}
		if sample.known == "误报" && (class == "" || sample.truth != finished) || sample.known == "漏报" && (class != "" || problem == "") {
			t.Errorf("%s：已知=%q 与判断 %q、标注 %s/%q 对不上", sample.id, sample.known, got, sample.truth, sample.kind)
		}
		if class != "" {
			predicted[class]++
			if class == problem {
				correct[class]++
			}
		}
		if problem != "" {
			labeled[problem]++
		}
	}
	for class, want := range map[string][3]int{"fence": {15, 12, 12}, "tag": {9, 8, 10}} {
		if got := [3]int{predicted[class], correct[class], labeled[class]}; got != want {
			t.Errorf("%s：判为该类 %d、其中问题正是该类 %d、该类问题共 %d，期望 %v", class, got[0], got[1], got[2], want)
		}
	}
}
