package aistudio

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/replytail"
)

// 接缝处理（seam.go，docs/anti-truncation.md 3.9）的测试：每个情形都把新一轮开头在每一个字节位置切成两块，结果都应相同

// seamResult 把 next 按 cut 切成两块交给接缝处理（cut 为 0 时整块），返回放行的正文与处理结果
func seamResult(tail string, prompt bool, next string, cut int) (string, *seamGuard) {
	seam := newSeamGuard(tail, openFence(tail), prompt, false)
	chunks := []string{next}
	if cut > 0 && cut < len(next) {
		chunks = []string{next[:cut], next[cut:]}
	}
	released := ""
	for _, chunk := range chunks {
		if !seam.active {
			released += chunk
			continue
		}
		if seam.hold(Event{Kind: EventText, Text: chunk}) {
			if event, ok := seam.release(); ok {
				released += event.Text
			}
		}
	}
	if event, ok := seam.release(); ok {
		released += event.Text
	}
	return released, seam
}

// TestSeamRules 规则 1–5 与前言观测（按 1→5 的顺序）：短重叠不删；一字不差重写全部已写正文再接着写时按末尾重叠去重（规则 1 先于规则 4）；
// 中文残句（新一轮以换行再加残句开头也认）；词中断开只在补用户消息方式下、新一轮开头没有空白时；从头重写只在先重写开头、后面又写得
// 不一样时判断，只比对回复开头（表格分隔行、代码闭合括号行、状态栏模板、叠句不误判）；补空格只在补用户消息方式下、不在未闭合代码栅栏内、
// 不在数字结尾；每个情形在每个字节位置切开结果相同
func TestSeamRules(t *testing.T) {
	// long 为不循环的一段已写正文（循环的正文开头本身就是末尾的一段，规则 1 会先命中）
	long := "今天上午我们先去了城东的图书馆，借了三本关于古代建筑的书，然后在附近的小店吃了午饭。下午天气转阴，我们改去博物馆看了青铜器展览。"
	// beyond 为超过比对窗口的已写正文：末尾窗口里没有回复的开头
	beyond := long + strings.Repeat("后面又写了很多别的内容。", 40)
	english := "The quick brown fox jumps over the lazy dog and keeps running"
	for _, test := range []struct {
		name     string
		tail     string
		prompt   bool
		next     string
		want     string
		rule     string
		rewrite  bool
		preamble bool
	}{
		{name: "短重叠不删", tail: "前文 brown fox", next: "brown fox jumps", want: "brown fox jumps"},
		{name: "末尾重叠", tail: "前文……the quick brown foxes", next: "the quick brown foxes jump", want: " jump", rule: seamRuleOverlap},
		{name: "末尾重叠剥掉开头空白", tail: "前文……the quick brown foxes", next: "\n the quick brown foxes jump", want: " jump", rule: seamRuleOverlap},
		{name: "重写半句", tail: "他说完了。他慢慢地走向", prompt: true, next: "他慢慢地走向门口。", want: "门口。", rule: seamRuleFragment},
		{name: "换行加残句", tail: "他说完了。他慢慢地走向", prompt: true, next: "\n他慢慢地走向门口。", want: "门口。", rule: seamRuleFragment},
		{name: "残句太短不认", tail: "他说完了。他走", prompt: true, next: "他走了。", want: "他走了。"},
		{name: "词中断开", tail: "we need to underst", prompt: true, next: "understanding of it.", want: "anding of it.", rule: seamRuleWord},
		{name: "新词开头有空白", tail: "we went to the", prompt: true, next: " theater.", want: " theater."},
		{name: "原生预填充不认词中断开", tail: "we need to underst", next: "anding of it.", want: "anding of it."},
		{name: "补空格", tail: "we went to the", prompt: true, next: "store.", want: " store.", rule: seamRuleSpace},
		{name: "原生预填充不补空格", tail: "we went to the", next: "store.", want: "store."},
		{name: "未闭合代码栅栏内不补", tail: "```\nwe went to the", prompt: true, next: "store", want: "store"},
		{name: "闭合的代码栅栏之后照补", tail: "```\ncode\n```\nwe went to the", prompt: true, next: "store", want: " store", rule: seamRuleSpace},
		{name: "数字结尾不补", tail: "we bought 12", prompt: true, next: "apples", want: "apples"},
		{name: "从头重写", tail: long, prompt: true, next: long[:66] + "然后写得不一样", rewrite: true},
		{name: "从头重写剥掉空白", tail: long, prompt: true, next: "\n\n" + long[:72] + "另起一段", rewrite: true},
		{name: "超过比对窗口时从头重写", tail: beyond, prompt: true, next: long[:66] + "然后写得不一样", rewrite: true},
		{name: "一字不差重写全部已写正文", tail: english, prompt: true, next: english + " toward the river.", want: " toward the river.", rule: seamRuleOverlap},
		{name: "原生预填充一字不差重写", tail: english, next: english + " toward the river.", want: " toward the river.", rule: seamRuleOverlap},
		{name: "中文一字不差重写", tail: long, prompt: true, next: "\n" + long + "傍晚我们才回家。", want: "傍晚我们才回家。", rule: seamRuleOverlap},
		{name: "表格分隔行不误判", tail: "| 名称 | 数量 |\n|---|---|\n| 苹果 | 3 |\n", prompt: true, next: "|---|---|\n| 梨 | 4 |", want: "|---|---|\n| 梨 | 4 |"},
		{name: "代码闭合括号行不误判", tail: "```go\nfunc main() {\n\tif ok {\n\t\trun()\n", prompt: true, next: "\t}\n}\n```", want: "\t}\n}\n```"},
		{name: "状态栏模板不误判", tail: "正文开头写了一段很长的内容。\n【状态栏】时间：夜晚 地点：酒馆\n后面又写了一段。", prompt: true,
			next: "【状态栏】时间：夜晚 地点：酒馆\n新的一段", want: "【状态栏】时间：夜晚 地点：酒馆\n新的一段"},
		{name: "叠句不误判", tail: "第一节歌词写在这里。\n啦啦啦，啦啦啦，我们一起唱\n第一节唱完了。", prompt: true,
			next: "啦啦啦，啦啦啦，我们一起唱\n第二节", want: "啦啦啦，啦啦啦，我们一起唱\n第二节"},
		{name: "已输出太短不判从头重写", tail: "很短的开头", prompt: true, next: "很短的开头又写一遍", want: "又写一遍", rule: seamRuleFragment},
		{name: "前言观测", tail: "前文。", prompt: true, next: "好的，下面继续：\n正文接着写", want: "好的，下面继续：\n正文接着写", preamble: true},
		{name: "英文前言观测", tail: "Earlier text.", prompt: true, next: "Sure, continuing:\nmore text", want: "Sure, continuing:\nmore text", preamble: true},
		{name: "不是前言", tail: "前文。", prompt: true, next: "继续往前走了很远很远的路，一直走到天黑也没有停下来，路边的灯一盏盏亮起", want: "继续往前走了很远很远的路，一直走到天黑也没有停下来，路边的灯一盏盏亮起"},
	} {
		t.Run(test.name, func(t *testing.T) {
			for cut := 0; cut < len(test.next); cut++ {
				got, seam := seamResult(test.tail, test.prompt, test.next, cut)
				if seam.rewrite != test.rewrite || !test.rewrite && (got != test.want || seam.rule != test.rule) || seam.preamble != test.preamble {
					t.Fatalf("切在 %d：放行=%q 规则=%q 从头重写=%v 前言=%v，期望 %q %q %v %v",
						cut, got, seam.rule, seam.rewrite, seam.preamble, test.want, test.rule, test.rewrite, test.preamble)
				}
				if test.rewrite && got != "" {
					t.Fatalf("从头重写时这一轮应丢弃，放行了 %q", got)
				}
			}
		})
	}
	// 已输出正文超过比对窗口：末尾窗口里找不到句子的开头时不认残句
	if fragment := newSeamGuard(strings.Repeat("字", seamWindow), "", true, false).fragment(); fragment != "" {
		t.Fatalf("末尾窗口没有句末符号时不应认残句，得到 %q", fragment)
	}
}

// TestSeamLogsAndFlags 续写循环里的接缝处理：每次处理写一行请求日志（规则名与补上或去掉的字节数，不记内容），补空格与疑似前言记进
// recovery 的标志
func TestSeamLogsAndFlags(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("He walked to the", false)),
		longStream(longTextFrame("store and bought milk.", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	infos := &infoRecorder{}
	events, _, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, infos.context(context.Background()), rescueRequest(model.ID))
	if summary := summarizeLong(events); summary.text != "He walked to the store and bought milk." {
		t.Fatalf("正文 = %q", summary.text)
	}
	if lines := infos.matching("接缝处理"); len(lines) != 1 || lines[0] != "自动续写 | 第 2 轮接缝处理 | 规则=补空格 | 补上=1 字节" {
		t.Fatalf("接缝日志 = %q", lines)
	}
	if result := rescueResult(progress); result.Recovery != "recovered:interrupted;seam_space" {
		t.Fatalf("结果 = %+v", result)
	}

	upstream = &longUpstream{streams: []string{
		longStream(longTextFrame("他说完了。他慢慢地走向", false)),
		longStream(longTextFrame("好的，接着写：\n他慢慢地走向门口。", false), longFinishFrame(1, "", 10, 5, 15)),
	}}
	infos = &infoRecorder{}
	events, _, progress = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, infos.context(context.Background()), rescueRequest(model.ID))
	if summary := summarizeLong(events); summary.text != "他说完了。他慢慢地走向好的，接着写：\n他慢慢地走向门口。" {
		t.Fatalf("前言只观测不删：正文 = %q", summary.text)
	}
	if lines := infos.matching("疑似前言"); len(lines) != 1 || lines[0] != "自动续写 | 第 2 轮开头疑似前言（未删除）" {
		t.Fatalf("前言日志 = %q", lines)
	}
	if result := rescueResult(progress); result.Recovery != "recovered:interrupted;preamble" {
		t.Fatalf("结果 = %+v", result)
	}
}

// TestSeamRewriteKeepsRoundError 救援轮在接缝扣住窗口内被判为从头重写（规则 4）、这一轮又以流尾错误结束（没有完成帧的流尾 429、401，
// 完成帧 stop 之后的流尾 429）：这一轮照样丢弃、按 3.16 体面结束，原有的错误不丢，随失败进度与结束事件交给生成服务（写冷却、登录复核，
// 这次结束也不算模型资格验证成功）
func TestSeamRewriteKeepsRoundError(t *testing.T) {
	model, defaults := rescueModel()
	head := "The quick brown fox jumps over the lazy dog, then it keeps running across the open field."
	for _, test := range []struct {
		name, second string
		status       int
	}{
		{name: "流尾 429", second: regenStream(`[8,"Resource has been exhausted"]`, longTextFrame(head+" But this time everything goes differently.", false)),
			status: http.StatusTooManyRequests},
		{name: "流尾 401", second: regenStream(`[16,"Request had invalid authentication credentials."]`, longTextFrame(head+" But this time everything goes differently.", false)),
			status: http.StatusUnauthorized},
		{name: "完成帧 stop 之后流尾 429", status: http.StatusTooManyRequests,
			second: regenStream(`[8,"Resource has been exhausted"]`, longTextFrame(head+" But this time everything goes differently.", false), longFinishFrame(1, "", 10, 5, 15))},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{longStream(longTextFrame(head+" Then a long story follows.", false)), test.second}}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
			summary, finish := summarizeLong(events), rescueFinish(events)
			var rpcError *RPCError
			if len(calls) != 2 || summary.text != head+" Then a long story follows." || len(summary.errs) != 0 || finish.FinishReason != "max_tokens" ||
				finish.ProviderReason != ProviderReasonInterrupted || !errors.As(finish.ContinuationErr, &rpcError) || rpcError.StatusCode != test.status {
				t.Fatalf("调用=%d 汇总=%+v 结束=%+v", len(calls), summary, finish)
			}
			failed := rescueFailed(progress)
			if len(failed) != 1 || failed[0].Round != 2 || !errors.As(failed[0].Err, &rpcError) || rpcError.StatusCode != test.status ||
				!strings.Contains(failed[0].Stop, "从头重写，已放弃") {
				t.Fatalf("失败进度 = %+v", failed)
			}
			if result := rescueResult(progress); result.Recovery != "partial:interrupted" || result.Stop != "续写轮从头重写，已放弃" || result.Err == nil {
				t.Fatalf("结果 = %+v", result)
			}
		})
	}
}

// TestSeamFenceBreak 接缝规则 6“栅栏换行”（docs/anti-truncation.md 3.9）：已输出正文停在没闭合的代码块里的一行中间、新一轮第一行就是闭合栅栏时先补
// 一个换行（补用户消息与原生预填充方式都补，加了结束标记时结尾的标记照样接回去）；上文以换行结尾、最后一行是空白或写到一半的栅栏、新一轮以换行开头、
// 换了栅栏字符或更短、栅栏后面还有文字、栅栏没打开时不补；规则 1–4 先于它（重写半句去掉之后已经以换行开头）；包裹回执轮的正文开头已有段间分隔的换行，
// 不命中；“发一段就停”的降级轮先走它，交出的正文与只走段间分隔时相同；栅栏由客户端预填充打开时同样补，规则 5 不再补空格。每个字节位置切开结果相同
func TestSeamFenceBreak(t *testing.T) {
	for _, test := range []struct {
		name string
		// fence 为接上客户端预填充之后仍打开的代码栅栏（为空时按 openFence(tail)）；separator 为降级轮的段间分隔
		tail, fence, separator string
		prompt, marker         bool
		next, want, rule       string
	}{
		{name: "补用户消息", tail: "```python\nprint(1)", prompt: true, next: "```", want: "\n```", rule: seamRuleFenceBreak},
		{name: "原生预填充", tail: "```python\nprint(1)", next: "```\n后文", want: "\n```\n后文", rule: seamRuleFenceBreak},
		{name: "带结束标记", tail: "```python\nprint(1)", prompt: true, marker: true, next: "```\n[[END]]", want: "\n```\n[[END]]", rule: seamRuleFenceBreak},
		{name: "闭合栅栏前有缩进", tail: "~~~~\ncode", next: "  ~~~~~ \nok", want: "\n  ~~~~~ \nok", rule: seamRuleFenceBreak},
		// 新一轮第一行行首的空格与制表符不限（粘在上一行末尾时无论如何关不上）；栅栏是否打开仍按过滤器的规则（缩进超过 3 格的打开栅栏不算）
		{name: "闭合栅栏前缩进 4 格", tail: "```sh\nls", next: "    ```", want: "\n    ```", rule: seamRuleFenceBreak},
		{name: "缩进 4 格打开的不算栅栏", tail: "- 步骤：\n    ```sh\n    ls", next: "    ```", want: "    ```"},
		{name: "闭合栅栏前是制表符", tail: "```python\nprint(1)", next: "\t```\n后文", want: "\n\t```\n后文", rule: seamRuleFenceBreak},
		{name: "预填充打开的栅栏", tail: "ab", fence: "```", prompt: true, next: "```", want: "\n```", rule: seamRuleFenceBreak},
		{name: "上文以换行结尾", tail: "```python\nprint(1)\n", prompt: true, next: "```", want: "```"},
		{name: "上文最后一行是空白", tail: "```python\nprint(1)\n  ", next: "```", want: "```"},
		{name: "上文最后一行是写到一半的栅栏", tail: "```python\nprint(1)\n``", next: "`\n后文", want: "`\n后文"},
		{name: "上文最后一行是一串栅栏字符", tail: "````\nx\n```", next: "````", want: "````"},
		{name: "新一轮以换行开头", tail: "```python\nprint(1)", next: "\n```", want: "\n```"},
		{name: "换了栅栏字符", tail: "```python\nprint(1)", next: "~~~", want: "~~~"},
		{name: "栅栏更短", tail: "````\nprint(1)", next: "```", want: "```"},
		{name: "栅栏后面还有文字", tail: "```python\nprint(1)", next: "``` python", want: "``` python"},
		{name: "栅栏没打开", tail: "代码在上面。\n```\nx\n```\n结尾", next: "```", want: "```"},
		{name: "重写半句先于栅栏换行", tail: "```go\nfunc main() {}", prompt: true, next: "func main() {}\n```", want: "\n```", rule: seamRuleFragment},
		{name: "包裹回执轮", tail: "```python\nprint(1)", next: "\n```", want: "\n```"},
		{name: "降级轮先走栅栏换行", tail: "```python\nprint(1)", separator: "\n", prompt: true, next: "```", want: "\n```", rule: seamRuleFenceBreak},
		{name: "降级轮其余照段间分隔", tail: "```python\nprint(1)", separator: "\n", prompt: true, next: "print(2)", want: "\nprint(2)", rule: seamRuleSeparator},
		{name: "预填充打开的栅栏里不补空格", tail: "ab", fence: "```", prompt: true, next: "cd", want: "cd"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fence := test.fence
			if fence == "" {
				fence = openFence(test.tail)
			}
			for cut := 0; cut < len(test.next); cut++ {
				seam := newSeamGuard(test.tail, fence, test.prompt, test.marker)
				seam.separator = test.separator
				chunks := []string{test.next}
				if cut > 0 {
					chunks = []string{test.next[:cut], test.next[cut:]}
				}
				for _, chunk := range chunks {
					seam.hold(Event{Kind: EventText, Text: chunk})
				}
				event, _ := seam.release()
				added := map[bool]int{true: 1}[test.rule == seamRuleFenceBreak || test.rule == seamRuleSeparator]
				if event.Text != test.want || seam.rule != test.rule || seam.rule != seamRuleFragment && seam.added != added || seam.rewrite {
					t.Fatalf("切在 %d：放行 %q（规则 %q，补上 %d），期望 %q（规则 %q）", cut, event.Text, seam.rule, seam.added, test.want, test.rule)
				}
			}
		})
	}
	// 降级轮：先走栅栏换行与只走段间分隔交出的正文相同（栅栏内的段间分隔就是一个换行）
	tail := "```python\nprint(1)"
	if separator := (&wrapRun{joined: true, fence: "```", line: "print(1)"}).separator(""); separator != "\n" {
		t.Fatalf("栅栏内的段间分隔 = %q", separator)
	}
	with := newSeamGuard(tail, openFence(tail), true, false)
	with.separator = "\n"
	with.hold(Event{Kind: EventText, Text: "```"})
	event, _ := with.release()
	if event.Text != with.separator+"```" {
		t.Fatalf("降级轮先走栅栏换行：放行 %q，期望与段间分隔相同 %q", event.Text, with.separator+"```")
	}
}

// TestSeamShapeFence 结尾核对轮的接缝（useShapeFence、tagHead、gated，docs/anti-truncation.md 3.5.5）：代码块按发出时的新口径（replytail）判断：
// 列表里、引用里与缩进 4 格以上的栅栏 openFence 认不出，核对轮第一行是闭合它的栅栏（引用里的要带同样层数的 ">"）而上文停在行中时照样补换行
// （规则 6），上文最后一行接上它已经凑成闭合栅栏时（只有缩进、写到一半的栅栏）不补；按新口径在代码块里时规则 5 不补空格。停在写到一半的标签头里时
// 规则 5 不补空格，规则 3（重写整个词）照常。结尾核对轮（P2）的窗口见 TestSeamGatedWindow
func TestSeamShapeFence(t *testing.T) {
	for _, test := range []struct {
		name, tail, next, want, rule string
		tagHead                      bool
	}{
		{name: "列表里的栅栏", tail: "步骤：\n- ```bash\nnpm i", next: "```\n[[END]]", want: "\n```\n[[END]]", rule: seamRuleFenceBreak},
		{name: "引用里的栅栏", tail: "引用：\n> ```python\n> x = 1", next: "> ```", want: "\n> ```", rule: seamRuleFenceBreak},
		{name: "缩进 4 格的栅栏", tail: "1. 安装\n\n    ```bash\n    npm i", next: "```", want: "\n```", rule: seamRuleFenceBreak},
		{name: "缩进 3 格的栅栏", tail: "1. 安装\n\n   ```bash\n   npm i", next: "   ```", want: "\n   ```", rule: seamRuleFenceBreak},
		{name: "引用里少了引用标记", tail: "引用：\n> ```python\n> x = 1", next: "```", want: "```"},
		{name: "上文最后一行只有缩进", tail: "- ```bash\n  npm i\n  ", next: "```", want: "```"},
		{name: "上文最后一行是写到一半的栅栏", tail: "- ```bash\n  npm i\n  ``", next: "```", want: "```"},
		{name: "写到一半的栅栏、新一轮补上后半", tail: "- ```bash\n  npm i\n  ``", next: "`", want: "`"},
		{name: "引用里的空行", tail: "> ```python\n> x = 1\n> ", next: "> ```", want: "\n> ```", rule: seamRuleFenceBreak},
		{name: "上文以换行结尾", tail: "- ```bash\nnpm i\n", next: "```", want: "```"},
		{name: "按新口径在代码块里不补空格", tail: "- ```bash\nnpm install", next: "abc", want: "abc"},
		{name: "标签头里不补空格", tail: "正文。\n<span style=\"col", next: "or:red\">完</span>", want: "or:red\">完</span>", tagHead: true},
		{name: "标签头里重写整个词", tail: "正文。\n<span style=\"col", next: "color:red\">完</span>", want: "or:red\">完</span>", rule: seamRuleWord,
			tagHead: true},
		{name: "标签外照常补空格", tail: "<status>\nHP 10 and more", next: "text</status>", want: " text</status>", rule: seamRuleSpace},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := replytail.Classify("", test.tail)
			for cut := 0; cut < len(test.next); cut++ {
				seam := newSeamGuard(test.tail, openFence(test.tail), true, strings.Contains(test.next, endMarkerText))
				if before.Kind == "fence" {
					seam.useShapeFence(before.Fence)
				}
				seam.tagHead = test.tagHead
				chunks := []string{test.next}
				if cut > 0 {
					chunks = []string{test.next[:cut], test.next[cut:]}
				}
				for _, chunk := range chunks {
					seam.hold(Event{Kind: EventText, Text: chunk})
				}
				event, _ := seam.release()
				if event.Text != test.want || seam.rule != test.rule || seam.rewrite {
					t.Fatalf("切在 %d：放行 %q（规则 %q），期望 %q（规则 %q）", cut, event.Text, seam.rule, test.want, test.rule)
				}
			}
		})
	}
}

// TestSeamGatedWindow 结尾核对轮（P2，gated）的窗口按规则实际去掉的部分算（gatedFull）：扣住的正文去掉开头空白之后长过 tail、规则 1–4 的结论不再变时
// 试算一遍，去掉的部分之外仍有 seamWindow 字节才放行，门槛为 max(tail 长度, seamWindow + 实际去掉的字节)。没有重叠时凑够 seamWindow（tail 为整整
// 1024 字节时再多 1 字节）就放行，与其他轮次相同；重写了上文一段时要在 seamWindow 之外再多凑重写的那么长；结尾独占一行的标记不算；从头重写也算凑满
// （放行时照样丢弃这一轮）。试算不改接缝的状态：放行时的结果与一次扣完相同
func TestSeamGatedWindow(t *testing.T) {
	var line strings.Builder
	for index := 0; line.Len() < 3*seamWindow; index++ {
		fmt.Fprintf(&line, "    value_%04d = compute(%d)\n", index, index)
	}
	long := "示例：\n```python\n" + line.String()
	short := long[:600]
	fresh := strings.Repeat("y", 3*seamWindow)
	for _, test := range []struct {
		name, tail, next string
		marker           bool
		// at 为凑到多少字节时放行（之前的每个字节都不放行）
		at      int
		rewrite bool
	}{
		{name: "短 tail 不重叠", tail: short, next: "  " + fresh, at: seamWindow},
		{name: "长 tail 不重叠", tail: long, next: fresh, at: seamWindow + 1},
		{name: "长 tail 不重叠、开头有空白", tail: long, next: "\n" + fresh, at: seamWindow + 2},
		{name: "重写上文 1000 字节", tail: long, next: long[len(long)-1000:] + fresh, at: 1000 + seamWindow},
		{name: "重写整个 tail", tail: long, next: long[len(long)-seamWindow:] + fresh, at: 2 * seamWindow},
		{name: "短 tail 重写 300 字节", tail: short, next: short[300:] + fresh, at: 300 + seamWindow},
		{name: "结尾的标记不算", tail: short, next: fresh[:seamWindow-4] + "\n" + endMarkerText, marker: true, at: -1},
		{name: "从头重写", tail: short, next: short[:200] + fresh, at: len(short) + 1, rewrite: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			// 逐字节扣住；结尾的标记整段到达
			body, trailer := test.next, ""
			if test.marker {
				body, trailer = splitEndMarker(test.next)
			}
			pieces := strings.Split(body, "")
			if trailer != "" {
				pieces = append(pieces, trailer)
			}
			at, held := -1, 0
			seam := newSeamGuard(test.tail, "", true, test.marker)
			seam.gated = true
			for _, piece := range pieces {
				held += len(piece)
				if seam.hold(Event{Kind: EventText, Text: piece}) {
					at = held
					break
				}
			}
			if at != test.at {
				t.Fatalf("凑到 %d 字节放行，期望 %d", at, test.at)
			}
			if seam.trimmed != 0 || seam.added != 0 || seam.rule != "" || seam.rewrite || seam.preamble {
				t.Fatalf("试算不应改接缝的状态：%+v", seam)
			}
			once := newSeamGuard(test.tail, "", true, test.marker)
			once.hold(Event{Kind: EventText, Text: test.next[:held]})
			want, wantOK := once.release()
			got, ok := seam.release()
			if got.Text != want.Text || ok != wantOK || seam.rewrite != test.rewrite || seam.trimmed != once.trimmed {
				t.Fatalf("放行 %q（%v，重写 %v），期望 %q（%v，重写 %v）", got.Text, ok, seam.rewrite, want.Text, wantOK, test.rewrite)
			}
			if at > 0 && !test.rewrite && held-seam.trimmed < seamWindow {
				t.Fatalf("放行时去掉 %d 字节之后只剩 %d 字节", seam.trimmed, held-seam.trimmed)
			}
		})
	}
	// 其他轮次凑够 seamWindow 就放行（不试算）
	plain := newSeamGuard(long, "", true, false)
	if plain.hold(Event{Kind: EventText, Text: long[len(long)-seamWindow+1:]}) || !plain.hold(Event{Kind: EventText, Text: "y"}) {
		t.Fatal("其他轮次凑够 seamWindow 就放行")
	}
}

// TestSeamFenceBreakRound 端到端（Playground、Build 流式与单次调用）：第 1 轮停在没闭合的代码块里的一行中间断流，续写轮第一行就是闭合栅栏并写标记：
// 接缝补一个换行，代码块闭合，标记照删；接缝日志写“规则=栅栏换行 | 补上=1 字节”，recovery 不加标志
func TestSeamFenceBreakRound(t *testing.T) {
	runParityCases(t, []parityCase{
		{name: "续写轮以闭合栅栏开头", literal: true, rounds: []parityRound{
			{chunks: []parityChunk{pText("```python\nprint(1)")}},
			{chunks: []parityChunk{pText("```\n[[END]]"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "```python\nprint(1)\n```", finish: "stop", recovery: "recovered:interrupted"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				if lines := result.infos.matching("接缝处理"); !slices.Equal(lines, []string{"自动续写 | 第 2 轮接缝处理 | 规则=栅栏换行 | 补上=1 字节"}) {
					t.Fatalf("接缝日志 = %q", lines)
				}
				if got := lastContents(result.calls[1].request, 2); got[0] != "assistant:```python\nprint(1)" {
					t.Fatalf("第 2 轮的模型轮 = %q", got)
				}
			}},
	})
}

// TestSeamSpacePrefillFence 接缝规则 5 的栅栏状态接上客户端预填充（端到端，补用户消息方式）：预填充打开了代码块、第 1 轮在代码块里以字母结尾断流、
// 续写轮以字母开头时不补空格（加入之前只看已输出正文，会补成 "ab cd"）；没有预填充时照常补
func TestSeamSpacePrefillFence(t *testing.T) {
	model, defaults := rescueModel()
	for _, test := range []struct {
		name, prefill, text, recovery string
		space                         bool
	}{
		{name: "预填充打开了代码块", prefill: "```text\n", text: "abcd", recovery: "recovered:interrupted"},
		{name: "没有预填充", text: "ab cd", recovery: "recovered:interrupted;seam_space", space: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: []string{
				longStream(longTextFrame("ab", false)),
				longStream(longTextFrame("cd", false), markerFrame, longFinishFrame(1, "", 10, 5, 15)),
			}, literal: true}
			request := rescueRequest(model.ID)
			if test.prefill != "" {
				request.Contents = append(request.Contents, Content{Role: RoleAssistant, Parts: []Part{{Text: test.prefill}}})
				// 预填充打开的代码块到结尾仍没闭合：默认会接着发一轮结尾核对（docs/anti-truncation.md 3.5.5，见 tail_check_test.go）。这里只看补空格，关掉它
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, TailCheckOff: true}
			}
			infos := &infoRecorder{}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, infos.context(context.Background()), request)
			if text := summarizeLong(events).text; len(calls) != 2 || text != test.text {
				t.Fatalf("调用=%d 正文=%q，期望 %q", len(calls), text, test.text)
			}
			if lines := infos.matching("规则=补空格"); (len(lines) == 1) != test.space {
				t.Fatalf("补空格日志 = %q", lines)
			}
			if result := rescueResult(progress); result.Recovery != test.recovery {
				t.Fatalf("结果 = %+v，期望 %q", result, test.recovery)
			}
		})
	}
}
