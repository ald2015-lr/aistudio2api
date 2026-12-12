package aistudio

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// 接缝处理（seam.go，docs/anti-truncation.md 3.9）的测试：每个情形都把新一轮开头在每一个字节位置切成两块，结果都应相同

// seamResult 把 next 按 cut 切成两块交给接缝处理（cut 为 0 时整块），返回放行的正文与处理结果
func seamResult(tail string, prompt bool, next string, cut int) (string, *seamGuard) {
	seam := newSeamGuard(tail, prompt, false)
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
	if fragment := newSeamGuard(strings.Repeat("字", seamWindow), true, false).fragment(); fragment != "" {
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
