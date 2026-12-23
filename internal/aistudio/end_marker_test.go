package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
)

// 抗截断第 2 步子步：结束标记与标记核对轮（docs/anti-truncation.md 3.5、3.8.1–3.8.3，判定表第 1、2 行，第 5 节第 2 步测试 21）

// markedContinuationPrompt 为加了结束标记的请求续写轮补的用户消息（ContinuationPrompt 后面接一句）
const markedContinuationPrompt = ContinuationPrompt + " " + endMarkerContinuationSentence

// markerFrame 为听话的模型在回复末尾写的结束标记（单独一行）
var markerFrame = longTextFrame("\n"+endMarkerText, false)

// stripMarkerSystem 返回去掉结束标记规则的请求体副本（客户端没有系统指令时系统指令只有标记规则，去掉后这一项为 null）与原请求体是否带着规则：
// 第一层不改请求（第 5 节第 2 步测试 9），加了结束标记的请求除这一项外与普通请求逐字节相同
func stripMarkerSystem(body []any) ([]any, bool) {
	if len(body) <= 5 || fmt.Sprint(body[5]) != markerSystem {
		return body, false
	}
	stripped := slices.Clone(body)
	stripped[5] = nil
	return stripped, true
}

// endFilterRun 把 chunks 依次交给一轮的正文过滤器（本轮以完成帧 stop 结束），返回放行的全部正文、本轮结束时标记是否在结尾、放行的正文里是否出现过标记
func endFilterRun(chunks []string) (string, bool, bool) {
	return endFilterRunFrom("", false, chunks)
}

// endFilterRunFrom 同 endFilterRun：fence 为这一轮开始时接上的代码栅栏状态，broken 为本轮不是以完成帧 stop 结束
func endFilterRunFrom(fence string, broken bool, chunks []string) (string, bool, bool) {
	filter := &newRoundMarker(fence).text
	var out strings.Builder
	for _, chunk := range chunks {
		out.WriteString(filter.write(chunk))
	}
	out.WriteString(filter.flush(broken))
	return out.String(), filter.atEnd, filter.middle()
}

// byteSplits 返回把 text 切成一段、两段（每一个字节位置）、三段（每两个字节位置）与逐字节的全部切法
func byteSplits(text string) [][]string {
	splits := [][]string{{text}}
	for i := 0; i <= len(text); i++ {
		splits = append(splits, []string{text[:i], text[i:]})
		for j := i; j <= len(text); j++ {
			splits = append(splits, []string{text[:i], text[i:j], text[j:]})
		}
	}
	var bytes []string
	for index := 0; index < len(text); index++ {
		bytes = append(bytes, text[index:index+1])
	}
	return append(splits, bytes)
}

// TestMatchMarker 标记的识别（docs/anti-truncation.md 3.5.2）：不分大小写，两个 [ 或 ［、可选空格、END、可选空格、两个 ] 或 ］，Markdown 转义写法，
// 外面包一层 **、__ 或反引号，后面跟一个 . 或 。
func TestMatchMarker(t *testing.T) {
	for text, want := range map[string]int{
		"[[END]]": 7, "[[end]]": 7, "[[End]]": 7, "[[ END ]]": 9, "[[  end\t]]": 10, "[[\u3000END\u3000]]": 13,
		"［［END］］": 15, "[［END］]": 11, `\[\[END\]\]`: 11, `\[\[ end \]\]`: 13,
		"**[[END]]**": 11, "__[[END]]__": 11, "`[[END]]`": 9, "[[END]].": 8, "[[END]]。": 10, "**[[END]]**.": 12, "`［［end］］`。": 20,
		"[[END]]x": 7, "[[END]] 完": 7, "[[END]]]": 7,
		"[[END]": -1, "[[ENDX]]": -1, "[[EN D]]": -1, "[END]": -1, "**[[END]]": -1, "**[[END]]*": -1, "[[     END]]": -1,
		`\[[END]]`: -1, "x[[END]]": -1, "[[ＥＮＤ]]": -1,
	} {
		if got, more := matchMarker(text, true); got != want || more {
			t.Errorf("matchMarker(%q) = %d, more=%v，期望 %d", text, got, more, want)
		}
	}
	// 还没收全时要更多输入：标记的前缀、完整的标记后面可能还有句点或闭合包裹、不完整的全角字符
	for _, prefix := range []string{"[", "[[", "[[E", "[[en", "[[END", "[[END]", "[[END]]", "*", "**", "**[[END]]", "**[[END]]*", "`", "\\", `\[\[`,
		"\xef", "\xef\xbc", "[[END\xe3\x80"} {
		if _, more := matchMarker(prefix, false); !more {
			t.Errorf("matchMarker(%q, final=false) 应要更多输入", prefix)
		}
	}
	for _, text := range []string{"[x", "**x", "[[ENDX", "[[END]] ", "a"} {
		if n, more := matchMarker(text, false); more || text == "[[END]] " && n != 7 {
			t.Errorf("matchMarker(%q, final=false) = %d, more=%v", text, n, more)
		}
	}
}

// TestEndMarkerFilter 一轮正文的过滤器（docs/anti-truncation.md 3.5.2）：只在结尾删（标记独占一行、之后只剩空白，连同前面紧挨的空白一起删），
// "栅栏内只有标记"的代码块与"标记是最后一个代码块的最后一行"按结尾删，以 stop 结束时没闭合的代码块里独占一行、之后只剩空白的标记同样按结尾删
// （例外 3），中间、不独占一行、栅栏内其余位置的标记原样放行（记下出现过）；每一个字节位置切开（两段、三段、逐字节）结果都相同
func TestEndMarkerFilter(t *testing.T) {
	for _, test := range []struct {
		text, want    string
		atEnd, middle bool
	}{
		// 方案原例：好的。\n**[、[EN、D]]**、\n 四块到达，客户端只收到 好的。
		{text: "好的。\n**[[END]]**\n", want: "好的。", atEnd: true},
		{text: "答案。\n[[END]]", want: "答案。", atEnd: true},
		{text: "答案。\n\n  [[end]]  \n\n", want: "答案。", atEnd: true},
		{text: "答案。\n［［ END ］］", want: "答案。", atEnd: true},
		{text: "答案。\n[［End］]", want: "答案。", atEnd: true},
		{text: "答案。\n[[\u3000END\u3000]]\u3000\n", want: "答案。", atEnd: true},
		{text: "答案。\n\\[\\[END\\]\\]", want: "答案。", atEnd: true},
		{text: "答案。\n`[[END]]`", want: "答案。", atEnd: true},
		{text: "答案。\n__[[END]]__\n", want: "答案。", atEnd: true},
		{text: "答案。\n[[END]].", want: "答案。", atEnd: true},
		{text: "答案。\n[[END]]。\n", want: "答案。", atEnd: true},
		{text: "答案。\n**[[END]]**.", want: "答案。", atEnd: true},
		{text: "答案。\r\n[[END]]\r\n", want: "答案。", atEnd: true},
		{text: "答案。\n    [[END]]", want: "答案。", atEnd: true},
		{text: "[[END]]", want: "", atEnd: true},
		{text: "\n\n[[END]]\n", want: "", atEnd: true},
		// 栅栏内只有标记的代码块：连同空栅栏一起删（开头栅栏可以带信息串，中间可以有空行）
		{text: "答案。\n```\n[[END]]\n```\n", want: "答案。", atEnd: true},
		{text: "答案。\n```text\n[[END]]\n```", want: "答案。", atEnd: true},
		{text: "答案。\n```\n\n[[END]]\n\n```\n", want: "答案。", atEnd: true},
		// 标记是最后一个代码块的最后一行：只删标记那一行，闭合栅栏留下
		{text: "```go\nfmt.Println(1)\n[[END]]\n```", want: "```go\nfmt.Println(1)\n```", atEnd: true},
		{text: "```go\nfmt.Println(1)\n\n[[END]]\n```\n\n", want: "```go\nfmt.Println(1)\n```", atEnd: true},
		{text: "~~~\ncode\n[[END]]\n~~~\n", want: "~~~\ncode\n~~~", atEnd: true},
		{text: "```\ncode\n[[END]]\n````", want: "```\ncode\n````", atEnd: true},
		{text: "```\ncode\n[[END]]。　\n```", want: "```\ncode\n```", atEnd: true},
		{text: "答案。\n```\n**[[END]]**.\n```\n", want: "答案。", atEnd: true},
		// 代码块闭合之后单独一行的标记
		{text: "```\ncode\n```\n[[END]]", want: "```\ncode\n```", atEnd: true},
		// 3.5.2 例外 3：本轮以 stop 结束、结尾是没闭合的代码块里独占一行的标记、之后只剩空白：按结尾删（连同前面紧挨着的空白），代码块仍没闭合
		{text: "```\ncode\n[[END]]", want: "```\ncode", atEnd: true},
		{text: "答案。\n```go\nx := 1\n\n  **[[END]]**.  \n\n", want: "答案。\n```go\nx := 1", atEnd: true},
		{text: "~~~\ncode\n[［end］]\n", want: "~~~\ncode", atEnd: true},
		{text: "示例：\n```go\n[[END]]", want: "示例：\n```go", atEnd: true},
		{text: "````\nx\n```\n[[END]]", want: "````\nx\n```", atEnd: true},
		// 两个标记：只删结尾的那个，前一个原样保留
		{text: "[[END]]\n[[END]]", want: "[[END]]", atEnd: true, middle: true},
		// 中间出现、不独占一行、wiki 链接、栅栏内：原样放行
		{text: "前文\n[[END]]\n后文", want: "前文\n[[END]]\n后文", middle: true},
		{text: "答案 [[END]]", want: "答案 [[END]]", middle: true},
		{text: "答案。[[END]]\n", want: "答案。[[END]]\n", middle: true},
		{text: "参见 [[End]] 一节。", want: "参见 [[End]] 一节。", middle: true},
		{text: "[[END]] 完", want: "[[END]] 完", middle: true},
		{text: "答案。\n**[[END]]", want: "答案。\n**[[END]]", middle: true},
		{text: "```\ncode\n[[END]]\nmore\n```\n", want: "```\ncode\n[[END]]\nmore\n```\n", middle: true},
		// 没闭合的代码块里的标记不独占一行、或之后还有非空白：仍原样放行（例外 3 只管独占一行、之后只剩空白的）
		{text: "```\ncode [[END]]", want: "```\ncode [[END]]", middle: true},
		{text: "```\ncode\n[[END]]\nmore", want: "```\ncode\n[[END]]\nmore", middle: true},
		{text: "```\ncode\n[[END]] 完", want: "```\ncode\n[[END]] 完", middle: true},
		{text: "答案。\n```\n[[END]]\n~~~", want: "答案。\n```\n[[END]]\n~~~", middle: true},
		{text: "```\n[[END]]\n```\nmore", want: "```\n[[END]]\n```\nmore", middle: true},
		// 没有标记：原样放行（结尾的空白照样交出）
		{text: "hello world\n\n", want: "hello world\n\n"},
		{text: "答案。  ", want: "答案。  "},
		{text: "**粗体**\n", want: "**粗体**\n"},
		{text: "[[ENDX]]", want: "[[ENDX]]"},
		{text: "[[END]", want: "[[END]"},
		{text: "\\[note\\]\n~~~\n", want: "\\[note\\]\n~~~\n"},
		{text: "表格 | [x] |\n", want: "表格 | [x] |\n"},
	} {
		for _, chunks := range byteSplits(test.text) {
			got, atEnd, middle := endFilterRun(chunks)
			if got != test.want || atEnd != test.atEnd || middle != test.middle {
				t.Fatalf("%q 切成 %q：放行 %q（结尾=%v，中间=%v），期望 %q（结尾=%v，中间=%v）",
					test.text, chunks, got, atEnd, middle, test.want, test.atEnd, test.middle)
			}
		}
	}
}

// TestEndMarkerFilterHolds 流式只扣住可能是标记开头的几个字节连同前后的空白：普通正文立即放行，来了不能接成标记的内容就放行扣住的部分
func TestEndMarkerFilterHolds(t *testing.T) {
	filter := &endMarkerFilter{}
	for _, step := range []struct{ in, out string }{
		{in: "第一段正文", out: "第一段正文"},
		{in: "，接着写。\n", out: "，接着写。"},
		{in: "**[", out: ""},
		{in: "[EN", out: ""},
		{in: "D]]**", out: ""},
		{in: " 还有", out: "\n**[[END]]** 还有"},
		{in: "\n\n", out: ""},
		{in: "[[", out: ""},
		{in: "x", out: "\n\n[[x"},
	} {
		if got := filter.write(step.in); got != step.out {
			t.Fatalf("写入 %q 放行 %q，期望 %q", step.in, got, step.out)
		}
	}
	if got := filter.flush(false); got != "" || filter.atEnd || !filter.middle() {
		t.Fatalf("结束时放行 %q（结尾=%v，中间=%v）", got, filter.atEnd, filter.middle())
	}
}

// TestEndMarkerFilterInheritedFence 代码栅栏的开闭跨轮接上（docs/anti-truncation.md 3.5.2）：上一段停在没闭合的代码块里时，这一轮的闭合栅栏
// 不会被当成打开，之后单独一行的标记按结尾删；标记是继承来的代码块的最后一行时只删标记那一行；本轮还没放行过正文、整轮只是空白与一个标记时
// 不论栅栏状态都按结尾删（核对轮只回了标记）；本轮以 stop 结束时仍在（继承来的或本轮打开的）代码块里、独占一行的结尾标记按例外 3 删掉，
// 代码块仍没闭合；每一个字节位置切开结果相同
func TestEndMarkerFilterInheritedFence(t *testing.T) {
	for _, test := range []struct {
		fence, text, want string
		atEnd, middle     bool
	}{
		{fence: "```", text: "print(2)\n```\n\n[[END]]", want: "print(2)\n```", atEnd: true},
		{fence: "```", text: "print(2)\n```\n**[[END]]**\n", want: "print(2)\n```", atEnd: true},
		{fence: "```", text: "print(2)\n[[END]]\n```", want: "print(2)\n```", atEnd: true},
		{fence: "~~~", text: "x\n~~~\n[[END]]", want: "x\n~~~", atEnd: true},
		{fence: "```", text: "[[END]]", want: "", atEnd: true},
		{fence: "```", text: "\n\n［［END］］。\n", want: "", atEnd: true},
		{fence: "```", text: "\n[[END]]\n```", want: "\n```", atEnd: true},
		// 仍在继承来的代码块里（``` 关不上 ````；关上之后又打开一个）：以 stop 结束时按例外 3 删掉标记，代码块仍没闭合
		{fence: "```", text: "print(2)\n[[END]]", want: "print(2)", atEnd: true},
		{fence: "````", text: "x\n```\n[[END]]", want: "x\n```", atEnd: true},
		{fence: "```", text: "x\n```\n```\n[[END]]", want: "x\n```\n```", atEnd: true},
		{fence: "```", text: "print(2)\n[[END]]\nprint(3)", want: "print(2)\n[[END]]\nprint(3)", middle: true},
		// 没有继承来的栅栏：与单轮相同（本轮打开的代码块里的结尾标记同样按例外 3 删）
		{fence: "", text: "print(2)\n```\n[[END]]", want: "print(2)\n```", atEnd: true},
	} {
		for _, chunks := range byteSplits(test.text) {
			got, atEnd, middle := endFilterRunFrom(test.fence, false, chunks)
			if got != test.want || atEnd != test.atEnd || middle != test.middle {
				t.Fatalf("栅栏 %q、%q 切成 %q：放行 %q（结尾=%v，中间=%v），期望 %q（结尾=%v，中间=%v）",
					test.fence, test.text, chunks, got, atEnd, middle, test.want, test.atEnd, test.middle)
			}
		}
	}
	for text, want := range map[string]string{
		"": "", "答案。": "", "代码如下：\n```python\nprint(1)\n": "```", "```go\nx\n```\n": "", "~~~~ \nx\n~~~\n": "~~~~", "```py": "```",
		"    ```\nx": "", "```\nx\n```   \n": "", "```\nx\n``` y\n": "```",
	} {
		if got := openFence(text); got != want {
			t.Fatalf("openFence(%q) = %q，期望 %q", text, got, want)
		}
	}
}

// TestEndMarkerFilterBroken 本轮不是以完成帧 stop 结束（断流、出错、写到单轮上限）时，结尾写到一半的标记（独占一行，两个左括号之后已写到 END 的
// 开头）丢掉；完整的标记照常删、记结尾；只有括号、不在行首、代码栅栏的开头等其余内容照常放行。以 stop 结束时写到一半的标记原样放行
func TestEndMarkerFilterBroken(t *testing.T) {
	for _, test := range []struct {
		text, want string
		atEnd      bool
	}{
		{text: "答案。\n[[EN", want: "答案。"},
		{text: "答案。\n[[e", want: "答案。"},
		{text: "答案。\n\n  [[ END ]", want: "答案。"},
		{text: "答案。\n**[[END]]", want: "答案。"},
		{text: "答案。\n**[[END]]*", want: "答案。"},
		{text: "答案。\n［［EN", want: "答案。"},
		{text: "答案。\n\\[\\[EN", want: "答案。"},
		{text: "[[END", want: ""},
		{text: "答案。\n[[END]]", want: "答案。", atEnd: true},
		{text: "答案。\n[[", want: "答案。\n[["},
		{text: "答案。\n**[", want: "答案。\n**["},
		{text: "答案。 [[EN", want: "答案。 [[EN"},
		{text: "答案。\n```py", want: "答案。\n```py"},
		{text: "答案。\n", want: "答案。\n"},
	} {
		for _, chunks := range byteSplits(test.text) {
			got, atEnd, _ := endFilterRunFrom("", true, chunks)
			if got != test.want || atEnd != test.atEnd {
				t.Fatalf("%q 切成 %q（断流）：放行 %q（结尾=%v），期望 %q（结尾=%v）", test.text, chunks, got, atEnd, test.want, test.atEnd)
			}
		}
	}
	// 在继承来的代码块里写到一半的标记同样丢掉
	if got, atEnd, _ := endFilterRunFrom("```", true, []string{"print(2)\n[[EN"}); got != "print(2)" || atEnd {
		t.Fatalf("代码块里断流：放行 %q（结尾=%v）", got, atEnd)
	}
	if got, atEnd, middle := endFilterRunFrom("", false, []string{"答案。\n[[EN"}); got != "答案。\n[[EN" || atEnd || middle {
		t.Fatalf("以 stop 结束：放行 %q（结尾=%v，中间=%v）", got, atEnd, middle)
	}
}

// TestEndMarkerFencedEndKept 3.5.2 例外 3 只在轮末（flush）且本轮以完成帧 stop 结束时适用：例外 3 删掉时记 fencedEnd（栅栏外按结尾删、标记是代码块
// 最后一行、核对轮只回标记这几种不记）；broken（断流、出错、写到单轮上限）时照旧，完整或写到一半的标记都按写到一半的标记丢掉，不记结尾；标记之后
// 还有非空白内容时原样放行；函数调用、代码执行、媒体到来时（cut）不适用，没闭合的代码块里的标记原样放行、记“正文中间出现”。每一个字节位置切开结果相同
func TestEndMarkerFencedEndKept(t *testing.T) {
	for _, test := range []struct {
		fence, text, want        string
		broken                   bool
		atEnd, fencedEnd, middle bool
	}{
		{text: "```\ncode\n[[END]]", want: "```\ncode", atEnd: true, fencedEnd: true},
		{fence: "```", text: "x\n\n[[END]]\n", want: "x", atEnd: true, fencedEnd: true},
		{text: "答案。\n[[END]]", want: "答案。", atEnd: true},
		{text: "```\ncode\n[[END]]\n```", want: "```\ncode\n```", atEnd: true},
		{text: "答案。\n```\n[[END]]\n```", want: "答案。", atEnd: true},
		{fence: "```", text: "\n[[END]]", want: "", atEnd: true},
		// broken：与加入例外 3 之前相同
		{text: "```\ncode\n[[END]]", want: "```\ncode", broken: true},
		{text: "```\ncode\n[[EN", want: "```\ncode", broken: true},
		{fence: "```", text: "x\n**[[END]]**", want: "x", broken: true},
		// 之后还有非空白内容；包裹符号没闭合（标记不在行首）
		{text: "```\ncode\n[[END]]\nmore", want: "```\ncode\n[[END]]\nmore", middle: true},
		{text: "```\ncode\n**[[END]]", want: "```\ncode\n**[[END]]", middle: true},
	} {
		for _, chunks := range byteSplits(test.text) {
			filter := &newRoundMarker(test.fence).text
			var out strings.Builder
			for _, chunk := range chunks {
				out.WriteString(filter.write(chunk))
			}
			out.WriteString(filter.flush(test.broken))
			if out.String() != test.want || filter.atEnd != test.atEnd || filter.fencedEnd != test.fencedEnd || filter.middle() != test.middle {
				t.Fatalf("栅栏 %q、%q 切成 %q（broken=%v）：放行 %q（结尾=%v，例外 3=%v，中间=%v），期望 %q（%v，%v，%v）", test.fence, test.text, chunks,
					test.broken, out.String(), filter.atEnd, filter.fencedEnd, filter.middle(), test.want, test.atEnd, test.fencedEnd, test.middle)
			}
		}
	}
	// cut：函数调用、代码执行、媒体之前的结尾标记在没闭合的代码块里，原样放行
	for _, cut := range []Event{
		{Kind: EventToolCall, ToolCall: &FunctionCall{Name: "lookup"}},
		{Kind: EventExecutableCode, ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "print(1)"}},
		{Kind: EventMedia},
	} {
		for _, test := range []struct{ fence, text string }{{text: "```\ncode\n[[END]]"}, {fence: "```", text: "x\n[[END]]\n"}} {
			marker := newRoundMarker(test.fence)
			var text strings.Builder
			kinds := []EventKind{}
			deliver := func(event Event) error {
				kinds = append(kinds, event.Kind)
				text.WriteString(event.Text)
				return nil
			}
			for _, event := range []Event{{Kind: EventText, Text: test.text}, cut} {
				if err := marker.forward(event, deliver); err != nil {
					t.Fatal(err)
				}
			}
			if err := marker.finish(deliver, false); err != nil {
				t.Fatal(err)
			}
			if text.String() != test.text || kinds[len(kinds)-1] != cut.Kind || marker.text.atEnd || marker.text.fencedEnd || !marker.text.middle() {
				t.Fatalf("%v 之前的 %q（栅栏 %q）：放行 %q，事件 %v（结尾=%v，例外 3=%v，中间=%v）", cut.Kind, test.text, test.fence, text.String(), kinds,
					marker.text.atEnd, marker.text.fencedEnd, marker.text.middle())
			}
		}
	}
}

// TestEndMarkerFencedEndRound 结束标记写在没闭合的代码块最后一行、本轮以 stop 结束（端到端，Playground、Build 流式与单次调用）：按 3.5.2 例外 3
// 删掉，客户端任何事件里都没有 [[END]]，不发标记核对轮（加入例外 3 之前原样交出标记、再发一轮核对，共 2 次），recovery 为空；写一行“结束标记写在
// 没闭合的代码块里，已按结尾删除”，不写“正文中间出现结束标记”。标记与前面的换行分块到达、续写轮把标记写在继承来的代码块里时相同。
// 关掉结尾核对（ANTI_TRUNCATION_TAIL_CHECK=off）只看例外 3 本身：默认开着时代码块仍没闭合，接着发一轮结尾核对（见 tail_check_test.go）
func TestEndMarkerFencedEndRound(t *testing.T) {
	text := "示例：\n```go\nfunc main() {}"
	tailOff := func(request *GenerateRequest) {
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, TailCheckOff: true}
	}
	check := func(t *testing.T, channel string, result parityRunResult) {
		for _, event := range result.events {
			if strings.Contains(event.Text, endMarkerText) {
				t.Fatalf("客户端事件里出现了标记：%+v", event)
			}
		}
		if lines := result.infos.matching("没闭合的代码块里"); !slices.Equal(lines, []string{endMarkerFencedEndInfo}) {
			t.Fatalf("例外 3 的日志 = %q", lines)
		}
		if lines := result.infos.matching("正文中间出现结束标记"); len(lines) != 0 {
			t.Fatalf("不应写正文中间出现结束标记：%q", lines)
		}
	}
	runParityCases(t, []parityCase{
		{name: "一块到达", literal: true, modify: tailOff, rounds: []parityRound{{chunks: []parityChunk{pText(text + "\n" + endMarkerText), pFinish("STOP")}}},
			want: parityExpect{calls: 1, text: text, finish: "stop"}, check: check},
		{name: "分块到达", literal: true, modify: tailOff, rounds: []parityRound{
			{chunks: []parityChunk{pText(text), pText("\n"), pText("[["), pText("END]]\n"), pFinish("STOP")}},
		}, want: parityExpect{calls: 1, text: text, finish: "stop"}, check: check},
		{name: "续写轮写在继承来的代码块里", literal: true, modify: tailOff, rounds: []parityRound{
			{chunks: []parityChunk{pText("示例：\n```go\n")}},
			{chunks: []parityChunk{pText("func main() {}\n\n" + endMarkerText), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: text, finish: "stop", recovery: "recovered:interrupted"}, check: check},
	})
}

// TestMarkerScannerThought 思考用同一个识别器只删标记字面量（不管位置、不做判定），每一个字节位置切开结果相同
func TestMarkerScannerThought(t *testing.T) {
	for text, want := range map[string]string{
		"思考[[END]]继续":        "思考继续",
		"先想清楚。\n**[[END]]**": "先想清楚。\n",
		"a[[END]].b":         "ab",
		"［［ end ］］。":         "",
		`\[\[END\]\]`:        "",
		"[[End]] wiki":       " wiki",
		"[[END":              "[[END",
		"x**y_z`w`":          "x**y_z`w`",
		"没有标记":               "没有标记",
	} {
		for _, chunks := range byteSplits(text) {
			scanner := markerScanner{remove: true}
			var out strings.Builder
			for _, chunk := range chunks {
				out.WriteString(scanner.write(chunk))
			}
			out.WriteString(scanner.flush())
			if out.String() != want {
				t.Fatalf("%q 切成 %q：得到 %q，期望 %q", text, chunks, out.String(), want)
			}
		}
	}
}

// TestRoundMarkerEvents 一轮的事件：整个被扣住的正文事件带思考签名时签名作为独立签名事件交出，思考事件带签名而末尾被扣住时签名挂在放出的扣住部分上
// （删光时作为独立签名事件交出，扣住的部分不跨过签名与下一个思考接上）；函数调用、代码执行、媒体到来时扣住的完整结尾序列
// 删掉，其余放行（标记不再在结尾）；来源、引用与独立签名不打断正文的结尾，独立签名之前先放出扣住的思考；思考只删字面量，正文到来时先放行扣住的思考
func TestRoundMarkerEvents(t *testing.T) {
	run := func(events ...Event) []Event {
		t.Helper()
		marker := newRoundMarker("")
		var got []Event
		deliver := func(event Event) error {
			got = append(got, event)
			return nil
		}
		for _, event := range events {
			if err := marker.forward(event, deliver); err != nil {
				t.Fatal(err)
			}
		}
		if err := marker.finish(deliver, false); err != nil {
			t.Fatal(err)
		}
		return got
	}
	text := func(value, signature string) Event {
		return Event{Kind: EventText, Text: value, ThoughtSignature: signature, ProviderModel: "m"}
	}
	thought := func(value string) Event { return Event{Kind: EventReasoning, Text: value, ProviderModel: "m"} }
	signed := func(event Event, signature string) Event {
		event.ThoughtSignature = signature
		return event
	}
	call := Event{Kind: EventToolCall, ToolCall: &FunctionCall{Name: "lookup"}}
	code := Event{Kind: EventExecutableCode, ExecutableCode: &ExecutableCode{Language: "PYTHON", Code: "print(1)"}}
	media := Event{Kind: EventMedia}
	signature := Event{Kind: EventThoughtSignature, ThoughtSignature: "sig", ProviderModel: "m"}
	grounding := Event{Kind: EventGrounding, Grounding: &GroundingMetadata{}}
	for _, test := range []struct {
		name   string
		events []Event
		want   []Event
	}{
		{name: "部分扣住带签名", events: []Event{text("答案。\n[[EN", "sig"), text("D]]", "")}, want: []Event{text("答案。", "sig")}},
		{name: "整个扣住带签名", events: []Event{text("答案。", ""), text("\n[[END]]", "sig")},
			want: []Event{text("答案。", ""), {Kind: EventThoughtSignature, ThoughtSignature: "sig", ProviderModel: "m"}}},
		// 模型照规则在调用之前把标记写成最后一段文字：删掉（这一轮有 T，不要求标记）；不是完整的结尾序列时放行
		{name: "函数调用之前的结尾序列删掉", events: []Event{text("我查一下。", ""), text("\n[[END]]", ""), call},
			want: []Event{text("我查一下。", ""), call}},
		{name: "代码执行之前的结尾序列删掉", events: []Event{text("a\n**[[END]]**", ""), code}, want: []Event{text("a", ""), code}},
		{name: "媒体之前的结尾序列删掉", events: []Event{text("a\n[[END]]\n", ""), media}, want: []Event{text("a", ""), media}},
		{name: "函数调用之前的代码块最后一行", events: []Event{text("```\nx\n[[END]]\n```", ""), call},
			want: []Event{text("```\nx", ""), {Kind: EventText, Text: "\n```", ProviderModel: "m"}, call}},
		{name: "函数调用之前写到一半的放行", events: []Event{text("a\n[[EN", ""), call},
			want: []Event{text("a", ""), {Kind: EventText, Text: "\n[[EN", ProviderModel: "m"}, call}},
		{name: "函数调用之后接着写标记", events: []Event{text("a\n[[END]]", ""), call, text("\n[[END]]", "")},
			want: []Event{text("a", ""), call}},
		// 签名之前放出扣住的思考（思考摘要常写成 **标题**），签名不打断扣住的正文
		{name: "签名之前放出扣住的思考", events: []Event{thought("**Planning the reply**"), signature, text("答案。", "")},
			want: []Event{thought("**Planning the reply"), thought("**"), signature, text("答案。", "")}},
		// 带签名的思考整个被扣住：签名挂在放出的思考上（协议层照常挂在同一个思考块上），不先于它单独交出
		{name: "带签名的思考整个被扣住", events: []Event{thought("**Planning the reply"), signed(thought("**"), "sig"), text("答案。", "")},
			want: []Event{thought("**Planning the reply"), signed(thought("**"), "sig"), text("答案。", "")}},
		{name: "带签名的思考末尾被扣住、之后又来思考", events: []Event{signed(thought("想["), "sig"), thought("下一段")},
			want: []Event{thought("想"), signed(thought("["), "sig"), thought("下一段")}},
		{name: "带签名的思考整个被扣住、之后来调用", events: []Event{signed(thought("**"), "sig"), call},
			want: []Event{signed(thought("**"), "sig"), call}},
		{name: "带签名的思考整个被扣住、本轮结束", events: []Event{thought("想"), signed(thought("**"), "sig")},
			want: []Event{thought("想"), signed(thought("**"), "sig")}},
		{name: "带签名的思考正好是一个标记", events: []Event{thought("想"), signed(thought("[[END]]"), "sig"), text("答", "")},
			want: []Event{thought("想"), signature, text("答", "")}},
		{name: "签名不打断正文的结尾", events: []Event{text("答案。\n[[", ""), signature, text("END]]", "")},
			want: []Event{text("答案。", ""), signature}},
		{name: "来源不打断结尾", events: []Event{text("a\n", ""), grounding, text("[[END]]", "")},
			want: []Event{text("a", ""), grounding}},
		{name: "来源之后接着写", events: []Event{text("a\n", ""), grounding, text("b", "")},
			want: []Event{text("a", ""), grounding, text("\nb", "")}},
		{name: "思考删字面量", events: []Event{thought("想[[EN"), thought("D]]完"), text("正文", "")},
			want: []Event{thought("想"), thought("完"), text("正文", "")}},
		{name: "正文之前放行扣住的思考", events: []Event{thought("思考["), text("答", "")},
			want: []Event{thought("思考"), thought("["), text("答", "")}},
	} {
		if got := run(test.events...); !reflect.DeepEqual(got, test.want) {
			t.Fatalf("%s：事件 = %+v，期望 %+v", test.name, got, test.want)
		}
	}
}

// TestWithEndMarker 历史补标记（docs/anti-truncation.md 3.5.1 第 2 条）：每一条以正文结尾的模型消息末尾追加新的正文 part，不改原 part、不动思考签名；
// 以函数调用、思考结尾的不补；历史以模型轮结尾（含协议层已补了预填充提示的）时最后一条不补；不改传入的对话
func TestWithEndMarker(t *testing.T) {
	call := &FunctionCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{}`), ThoughtSignature: "sig-call"}
	history := []Content{
		{Role: RoleUser, Parts: []Part{{Text: "问一"}}},
		{Role: RoleAssistant, Parts: []Part{{Text: "答一", ThoughtSignature: "sig-1"}}},
		{Role: RoleUser, Parts: []Part{{Text: "问二"}}},
		{Role: RoleAssistant, Parts: []Part{{Text: "查一下"}, {FunctionCall: call}}},
		{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{ID: "c1", Name: "lookup", Content: json.RawMessage(`{"ok":true}`)}}}},
		{Role: RoleAssistant, Parts: []Part{{Text: "想一想", Thought: true}}},
		{Role: RoleUser, Parts: []Part{{Text: "问三"}}},
		{Role: RoleAssistant, Parts: []Part{{Text: "答三的第一段"}, {Text: "答三的第二段"}}},
		{Role: RoleUser, Parts: []Part{{Text: "问四"}}},
	}
	original := slices.Clone(history)
	request, marked := withEndMarker(GenerateRequest{System: "be helpful", Contents: history})
	if !request.endMarker || request.System != "be helpful" || marked != 2 {
		t.Fatalf("endMarker=%v System=%q 补了 %d 条", request.endMarker, request.System, marked)
	}
	want := slices.Clone(history)
	want[1] = Content{Role: RoleAssistant, Parts: []Part{{Text: "答一", ThoughtSignature: "sig-1"}, {Text: "\n[[END]]"}}}
	want[7] = Content{Role: RoleAssistant, Parts: []Part{{Text: "答三的第一段"}, {Text: "答三的第二段"}, {Text: "\n[[END]]"}}}
	if !reflect.DeepEqual(request.Contents, want) {
		t.Fatalf("补标记后的对话 = %+v", request.Contents)
	}
	if !reflect.DeepEqual(history, original) || len(history[1].Parts) != 1 {
		t.Fatal("不应改传入的对话")
	}
	// 历史以模型轮结尾（客户端预填充或"继续"）：最后一条不补；协议层已补了预填充提示的同样不补
	prefill := append(slices.Clone(history), Content{Role: RoleAssistant, Parts: []Part{{Text: "开头"}}})
	if request, marked := withEndMarker(GenerateRequest{Contents: prefill}); marked != 2 || len(request.Contents[9].Parts) != 1 {
		t.Fatalf("以模型轮结尾：补了 %d 条，最后一条 = %+v", marked, request.Contents[9])
	}
	converted := AppendPrefillContinuation(prefill)
	if request, marked := withEndMarker(GenerateRequest{Contents: converted}); marked != 2 || len(request.Contents[9].Parts) != 1 {
		t.Fatalf("已补预填充提示：补了 %d 条，预填充那条 = %+v", marked, request.Contents[9])
	}
	if request, marked := withEndMarker(GenerateRequest{Contents: history[:1]}); marked != 0 || !reflect.DeepEqual(request.Contents, history[:1]) {
		t.Fatalf("没有模型消息：补了 %d 条", marked)
	}
	// 以只带思考签名的 part 结尾（Anthropic 客户端回传的正文块之后的 redacted_thinking）：跳过签名看前面的 part，以正文结尾的照补，新 part 追加在
	// 整条消息末尾，原有的 part 与签名都不动；只有签名、签名之前是思考或函数调用的不补
	signed := []Content{
		{Role: RoleUser, Parts: []Part{{Text: "问"}}},
		{Role: RoleAssistant, Parts: []Part{{ThoughtSignature: "sig1"}, {Text: "答"}, {ThoughtSignature: "sig2"}}},
		{Role: RoleUser, Parts: []Part{{Text: "问"}}},
		{Role: RoleAssistant, Parts: []Part{{ThoughtSignature: "sig3"}}},
		{Role: RoleUser, Parts: []Part{{Text: "问"}}},
		{Role: RoleAssistant, Parts: []Part{{Text: "想", Thought: true}, {ThoughtSignature: "sig4"}}},
		{Role: RoleUser, Parts: []Part{{Text: "问"}}},
		{Role: RoleAssistant, Parts: []Part{{FunctionCall: call}, {ThoughtSignature: "sig5"}}},
		{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{ID: "c1", Name: "lookup", Content: json.RawMessage(`{"ok":true}`)}}}},
		{Role: RoleUser, Parts: []Part{{Text: "问"}}},
	}
	request, marked = withEndMarker(GenerateRequest{Contents: signed})
	wantSigned := slices.Clone(signed)
	wantSigned[1].Parts = []Part{{ThoughtSignature: "sig1"}, {Text: "答"}, {ThoughtSignature: "sig2"}, {Text: "\n[[END]]"}}
	if marked != 1 || !reflect.DeepEqual(request.Contents, wantSigned) || len(signed[1].Parts) != 3 {
		t.Fatalf("以签名结尾：补了 %d 条，对话 = %+v", marked, request.Contents)
	}
	if got := joinEndMarker(""); got != endMarkerInstruction {
		t.Fatalf("没有系统指令时新建：%q", got)
	}
	if got := joinEndMarker("be helpful"); got != "be helpful\n\n"+endMarkerInstruction {
		t.Fatalf("系统指令末尾另起一段：%q", got)
	}
	// 规则原文（docs/anti-truncation.md 3.5.1）与续写提示的附加句（3.8.2）
	if !strings.HasPrefix(endMarkerInstruction, "Completion marker: when your entire reply is finished, end it with [[END]] on its own line as the very last text.") ||
		!strings.HasSuffix(endMarkerInstruction, "\n结束标记：整条回复全部写完后，在最后单独一行写 [[END]]，作为回复的最后一段文字；只写一次，只在整条回复写完之后写，不要写在思考里、代码块里或回复中间。它会被自动删除，用户看不到。") {
		t.Fatalf("规则原文 = %q", endMarkerInstruction)
	}
	if continuationPrompt(GenerateRequest{}) != ContinuationPrompt ||
		continuationPrompt(GenerateRequest{endMarker: true}) != ContinuationPrompt+" When the whole reply is finished, end it with [[END]] on its own line." {
		t.Fatal("续写提示：没加标记时逐字节不变，加了时后面接一句")
	}
}

// markerHistory 为带模型消息的历史：以正文结尾（带思考签名）、以函数调用结尾、以思考结尾各一条
func markerHistory() []Content {
	return []Content{
		{Role: RoleUser, Parts: []Part{{Text: "问一"}}},
		{Role: RoleAssistant, Parts: []Part{{Text: "答一", ThoughtSignature: "sig-1"}}},
		{Role: RoleUser, Parts: []Part{{Text: "问二"}}},
		{Role: RoleAssistant, Parts: []Part{{Text: "查一下"}, {FunctionCall: &FunctionCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{}`)}}}},
		{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{ID: "c1", Name: "lookup", Content: json.RawMessage(`{"ok":true}`)}}}},
		{Role: RoleAssistant, Parts: []Part{{Text: "想一想", Thought: true}}},
		{Role: RoleUser, Parts: []Part{{Text: "写一篇很长的文章"}}},
	}
}

// TestEndMarkerInjection 注入（3.5.1）：系统指令末尾另起一段追加原文（没有系统指令时新建），历史补标记，请求的 System 不变；续写轮带同样的注入、
// 续写提示后面接一句，模型轮是已写正文（不带标记）；客户端收不到 [[END]]；"已加结束标记"每请求一行；实际发送的输入按注入后的内容。
// 普通请求不加、不写
func TestEndMarkerInjection(t *testing.T) {
	model, defaults := rescueModel()
	for _, system := range []string{"", "be helpful"} {
		upstream := &longUpstream{streams: []string{
			longStream(longTextFrame("前半段，", false)),
			longStream(longTextFrame("后半段。", false), longFinishFrame(1, "", 10, 5, 15)),
		}}
		request := rescueRequest(model.ID)
		request.System = system
		request.Contents = markerHistory()
		infos := &infoRecorder{}
		var sent []SentInput
		var mu sync.Mutex
		ctx := ContextWithSentInputObserver(infos.context(context.Background()), func(input SentInput) {
			mu.Lock()
			sent = append(sent, input)
			mu.Unlock()
		})
		events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
		summary := summarizeLong(events)
		if len(calls) != 2 || summary.text != "前半段，后半段。" || summary.finishes[0] != "stop" || rescueResult(progress).Recovery != "recovered:interrupted" {
			t.Fatalf("system=%q：调用=%d 汇总=%+v 结果=%+v", system, len(calls), summary, rescueResult(progress))
		}
		wantSystem := fmt.Sprint(encodeSystemInstruction(joinEndMarker(system)))
		marked := markerHistory()
		marked[1].Parts = append(marked[1].Parts, Part{Text: "\n[[END]]"})
		for index, call := range calls {
			if wireSystem(call) != wantSystem || call.request.System != system {
				t.Fatalf("system=%q 第 %d 次：系统指令 = %s（System=%q），期望 %s", system, index+1, wireSystem(call), call.request.System, wantSystem)
			}
			if !reflect.DeepEqual(call.request.Contents[:len(marked)], marked) {
				t.Fatalf("system=%q 第 %d 次：历史 = %+v", system, index+1, call.request.Contents)
			}
		}
		contents := calls[1].request.Contents
		if len(contents) != len(marked)+2 || contents[len(marked)].Role != RoleAssistant || len(contents[len(marked)].Parts) != 1 ||
			contents[len(marked)].Parts[0].Text != "前半段，" || contents[len(marked)+1].Parts[0].Text != markedContinuationPrompt {
			t.Fatalf("system=%q：续写轮的对话 = %+v", system, contents)
		}
		if lines := infos.matching("结束标记"); !slices.Equal(lines, []string{"抗截断 | 已加结束标记 [[END]] | 历史补标记=1 条"}) {
			t.Fatalf("system=%q：日志 = %q", system, lines)
		}
		mu.Lock()
		if len(sent) != 1 || sent[0].System != joinEndMarker(system) || !reflect.DeepEqual(sent[0].Contents, marked) {
			t.Fatalf("system=%q：实际发送的输入 = %+v", system, sent)
		}
		mu.Unlock()
		if !reflect.DeepEqual(request.Contents, markerHistory()) {
			t.Fatal("不应改调用方的请求")
		}
	}
	// 普通请求：不加规则、不补标记、不写日志
	upstream := &longUpstream{streams: []string{longStream(longTextFrame("回答", false), longFinishFrame(1, "", 10, 5, 15))}}
	request := longRequest(model.ID, false)
	request.Contents = markerHistory()
	infos := &infoRecorder{}
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, infos.context(context.Background()), request)
	if len(calls) != 1 || wireSystem(calls[0]) != "<absent>" || !reflect.DeepEqual(calls[0].request.Contents, markerHistory()) ||
		len(infos.matching("结束标记")) != 0 || summarizeLong(events).text != "回答" || calls[0].request.endMarker {
		t.Fatalf("普通请求：调用=%d 系统指令=%s 日志=%q", len(calls), wireSystem(calls[0]), infos.matching("结束标记"))
	}
	// 停止序列的计数按注入后的系统指令
	if got := systemWithEndMarker(GenerateRequest{System: "s", endMarker: true}); got != "s\n\n"+endMarkerInstruction {
		t.Fatalf("计数用的系统指令 = %q", got)
	}
	if got := systemWithEndMarker(GenerateRequest{System: "s"}); got != "s" {
		t.Fatalf("没加标记时计数用的系统指令 = %q", got)
	}
}

// TestEndMarkerScope 加不加（3.3 表、3.5.1）：必须调用或指定函数、结构化输出、建不出计划（目录没有单轮上限、要求非文本输出）时请求体里没有标记规则，
// 写一行"不加结束标记：<原因>"，官网续写计划上的前两种与救援轮数为 0 时同样不加；官网续写计划、带函数声明、Google 内置工具（含 -online 的联网搜索）、
// tool_choice=none、历史里有函数调用、停止序列，以及 LONG_OUTPUT_MAX_TOKENS=0 且客户端没给上限（只救援计划）的请求照常加、照常删
func TestEndMarkerScope(t *testing.T) {
	argon, argonDefaults := longArgonModel()
	stop := longStream(longTextFrame("回答。", false), longFinishFrame(1, "", 10, 5, 15))
	called := longStream(guardCallFrame, longFinishFrame(1, "", 10, 5, 15))
	lookup := []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}
	prepareTools := func(tools Tools) func(*GenerateRequest) {
		return func(request *GenerateRequest) {
			request.Tools = tools
			prepared, _, err := prepareToolRequest(*request)
			if err != nil {
				t.Fatal(err)
			}
			*request = prepared
		}
	}
	// official 把总上限设到 32768 以上：能力码 91 的模型建官网续写计划
	official := func(request *GenerateRequest) { request.Model, request.LongOutputDefaultTokens = argon.ID, 65536 }
	argon.Capabilities["function_declarations"] = true
	for _, test := range []struct {
		name     string
		model    *Model
		defaults *GenerationDefaults
		prepare  func(*GenerateRequest)
		stream   string
		// skip 为不加时的原因（空为加）；history 为补了标记的历史条数
		skip    string
		history int
	}{
		{name: "必须调用", prepare: prepareTools(guardTools("required", "", false)), stream: called, skip: "必须调用或指定函数"},
		{name: "指定函数", prepare: prepareTools(guardTools("required", guardFunction, false)), stream: called, skip: "必须调用或指定函数"},
		{name: "结构化输出", prepare: func(request *GenerateRequest) { request.Config.ResponseMIMEType = "application/json" },
			stream: longStream(longTextFrame(`{"a":1}`, false), longFinishFrame(1, "", 10, 5, 15)), skip: "结构化输出"},
		{name: "官网续写计划", model: &argon, defaults: &argonDefaults, prepare: official},
		{name: "官网续写计划，历史里有函数调用", model: &argon, defaults: &argonDefaults, prepare: func(request *GenerateRequest) {
			official(request)
			request.Contents = markerHistory()
		}, history: 1},
		{name: "官网续写计划，结构化输出", model: &argon, defaults: &argonDefaults, prepare: func(request *GenerateRequest) {
			official(request)
			request.Config.ResponseMIMEType = "application/json"
		}, skip: "结构化输出"},
		{name: "官网续写计划，必须调用", model: &argon, defaults: &argonDefaults, prepare: func(request *GenerateRequest) {
			official(request)
			prepareTools(guardTools("required", "", false))(request)
		}, stream: called, skip: "必须调用或指定函数"},
		{name: "官网续写计划，救援轮数为 0", model: &argon, defaults: &argonDefaults, prepare: func(request *GenerateRequest) {
			official(request)
			request.AntiTruncation = &AntiTruncationOptions{}
		}, skip: endMarkerNoRoundsSkip},
		{name: "目录没有单轮上限", defaults: &GenerationDefaults{}, prepare: func(request *GenerateRequest) {
			request.Config.MaxOutputTokens = clientMax(8192)
		}, skip: "建不出续写计划（模型目录没有单轮输出上限）"},
		{name: "要求非文本输出", prepare: func(request *GenerateRequest) {
			request.Config.ResponseModalities = []ResponseModality{ResponseModalityAudio}
		}, skip: "建不出续写计划（请求要求非文本输出）"},
		{name: "带函数声明", prepare: prepareTools(Tools{Functions: lookup})},
		{name: "Google 内置工具", prepare: prepareTools(Tools{Google: []string{"google_search"}})},
		{name: "-online 的联网搜索", prepare: prepareTools(Tools{GoogleSearch: &GoogleSearchOptions{}})},
		{name: "tool_choice=none", prepare: prepareTools(Tools{Functions: lookup, ToolConfig: ToolConfig{Mode: "none"}})},
		{name: "历史里有函数调用", prepare: func(request *GenerateRequest) { request.Contents = markerHistory() }, history: 1},
		{name: "停止序列", prepare: func(request *GenerateRequest) { request.Config.StopSequences = []string{"不会出现"} }},
		{name: "LONG_OUTPUT_MAX_TOKENS=0", prepare: func(request *GenerateRequest) { request.LongOutputDefaultTokens = 0 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := toolRescueModel()
			model.Capabilities["function_declarations"] = true
			if test.model != nil {
				model = *test.model
			}
			if test.defaults != nil {
				defaults = *test.defaults
			}
			stream := test.stream
			if stream == "" {
				stream = stop
			}
			upstream := &longUpstream{streams: []string{stream}}
			request := rescueRequest(model.ID)
			if test.prepare != nil {
				test.prepare(&request)
			}
			infos := &infoRecorder{}
			events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, infos.context(context.Background()), request)
			summary := summarizeLong(events)
			if len(calls) != 1 || len(summary.errs) != 0 || strings.Contains(summary.text, "END") {
				t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
			}
			body := fmt.Sprint(calls[0].body)
			lines := infos.matching("结束标记")
			if test.skip != "" {
				if strings.Contains(body, "Completion marker") || strings.Contains(body, "[[END]]") || calls[0].request.endMarker ||
					!slices.Equal(lines, []string{"抗截断 | 不加结束标记：" + test.skip}) {
					t.Fatalf("不应加标记：日志=%q 请求体=%s", lines, body)
				}
				return
			}
			if !strings.Contains(body, "Completion marker") || !calls[0].request.endMarker ||
				!slices.Equal(lines, []string{fmt.Sprintf("抗截断 | 已加结束标记 [[END]] | 历史补标记=%d 条", test.history)}) {
				t.Fatalf("应加标记：日志=%q 请求体=%s", lines, body)
			}
			if summary.text != "回答。" || summary.finishes[0] != "stop" {
				t.Fatalf("应删掉结尾的标记：%+v", summary)
			}
		})
	}
}

// TestEndMarkerPlanlessShapes 建不出续写计划的形态（目录没有单轮上限、图片、语音、转写、非文本输出）不加标记，原因附计划给出的原因
func TestEndMarkerPlanlessShapes(t *testing.T) {
	plain := GenerationDefaults{MaxOutputTokens: 8192}
	for _, test := range []struct {
		name     string
		defaults GenerationDefaults
		config   GenerationConfig
		reason   string
	}{
		{name: "目录没有单轮上限", defaults: GenerationDefaults{}, reason: "建不出续写计划（模型目录没有单轮输出上限）"},
		{name: "图片模型", defaults: GenerationDefaults{MaxOutputTokens: 8192, ImageRoute: true}, reason: "建不出续写计划（该模型是图片模型）"},
		{name: "语音", defaults: plain, config: GenerationConfig{SpeechConfig: &SpeechConfig{}}, reason: "建不出续写计划（语音、转写或图片请求）"},
		{name: "转写", defaults: plain, config: GenerationConfig{TranscriptionConfig: &TranscriptionConfig{}}, reason: "建不出续写计划（语音、转写或图片请求）"},
		{name: "非文本输出", defaults: plain, config: GenerationConfig{ResponseModalities: []ResponseModality{ResponseModalityImage}}, reason: "建不出续写计划（请求要求非文本输出）"},
	} {
		request := GenerateRequest{LongOutput: true, Config: test.config}
		plan, planSkip := newContinuationPlan(request, test.defaults, "m")
		if reason, wanted := endMarkerSkipReason(request, plan, planSkip, false); plan != nil || !wanted || reason != test.reason {
			t.Fatalf("%s：计划=%v 原因=%q（范围内=%v），期望 %q", test.name, plan != nil, reason, wanted, test.reason)
		}
	}
	// 范围外的请求：不加、不写
	if reason, wanted := endMarkerSkipReason(GenerateRequest{}, nil, "", false); wanted || reason != "" {
		t.Fatalf("普通请求：原因=%q 范围内=%v", reason, wanted)
	}
}

// markerChannelUpstream 为听话的假上游（Build 与 Interaction 通道）：请求体带标记规则时回复末尾带 [[END]]，记下每次的请求体
type markerChannelUpstream struct {
	mu     sync.Mutex
	bodies []string
	reply  func(marked bool) string
}

func (upstream *markerChannelUpstream) DoProtected(_ context.Context, _ GenerateRequest, rpc RPCRequest) (*RPCResponse, error) {
	upstream.mu.Lock()
	upstream.bodies = append(upstream.bodies, string(rpc.Body))
	upstream.mu.Unlock()
	body := upstream.reply(strings.Contains(string(rpc.Body), "Completion marker"))
	return &RPCResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// TestEndMarkerChannels 模型经 Interaction 通道生成时请求体不含标记规则，客户端收不到 [[END]]，写一行原因；第 4 步起经 Build 通道发送时与
// Playground 一样加标记规则（系统指令与历史补标记），续写循环删掉回复结尾的标记，客户端同样收不到 [[END]]
func TestEndMarkerChannels(t *testing.T) {
	t.Run("Build", func(t *testing.T) {
		upstream := &markerChannelUpstream{reply: func(marked bool) string {
			text := "hi"
			if marked {
				text += `\n[[END]]`
			}
			return guardBuildStream(t, `{"candidates":[{"content":{"role":"model","parts":[{"text":"`+text+`"}]}}]}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4}}`)
		}}
		client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
		if err != nil {
			t.Fatal(err)
		}
		model := Model{ID: "test", Methods: []string{"generateContent"}, OutputTokenLimit: 65536, Capabilities: map[string]bool{"chat_model": true}}
		client.catalogs["alice@example.com"] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{"test": {model: model, defaults: GenerationDefaults{MaxOutputTokens: 65536}}}}
		infos := &infoRecorder{}
		ctx := ContextWithAccountLease(infos.context(context.Background()), &AccountLease{channel: ChannelBuild, account: &Account{ID: "alice@example.com"}})
		request := regenRequest("test", markerHistory()...)
		request.LongOutput = true
		events, err := client.Generate(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		text := summarizeLong(collectEvents(t, events)).text
		lines := infos.matching("结束标记")
		if len(upstream.bodies) != 1 || !strings.Contains(upstream.bodies[0], "Completion marker") || !strings.Contains(upstream.bodies[0], `\\n[[END]]`) ||
			text != "hi" || len(lines) != 1 || !strings.HasPrefix(lines[0], "抗截断 | 已加结束标记 [[END]] | 历史补标记=") {
			t.Fatalf("Build：正文=%q 日志=%q 请求体=%v", text, lines, upstream.bodies)
		}
	})
	t.Run("Interaction", func(t *testing.T) {
		upstream := &markerChannelUpstream{reply: func(marked bool) string {
			text := "好的"
			if marked {
				text += "\n[[END]]"
			}
			delta, _ := json.Marshal(interactionDeltaEvent([]any{[]any{text}}))
			_, final := breakInteractionEvents()
			return "[[" + string(delta) + "," + final + "],[0]]"
		}}
		client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
		if err != nil {
			t.Fatal(err)
		}
		model := omniTestModel()
		client.catalogs["alice@example.com"] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: omniTestDefaults()}}}
		infos := &infoRecorder{}
		request := GenerateRequest{ID: "req-omni", Model: model.ID, AccountID: "alice@example.com", LongOutput: true,
			Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "写一段话"}}}}}
		events, err := client.Generate(infos.context(context.Background()), request)
		if err != nil {
			t.Fatal(err)
		}
		text := summarizeLong(collectEvents(t, events)).text
		if len(upstream.bodies) != 1 || strings.Contains(upstream.bodies[0], "Completion marker") || strings.Contains(upstream.bodies[0], "[[END]]") ||
			text != "好的" || !slices.Equal(infos.matching("结束标记"), []string{"抗截断 | 不加结束标记：模型经 Interaction 通道生成"}) {
			t.Fatalf("Interaction：正文=%q 日志=%q 请求体=%v", text, infos.matching("结束标记"), upstream.bodies)
		}
	})
}

// roundEndOf 返回第 round 轮结束的进度（没有时为零值）
func roundEndOf(progress []ContinuationProgress, round int) ContinuationProgress {
	for _, item := range roundEnds(progress) {
		if item.Round == round {
			return item
		}
	}
	return ContinuationProgress{}
}

// TestMarkerCheckRound 标记核对轮（判定表第 1、2 行，3.5.3、3.8.3）：完成帧 stop、有正文、缺标记 → 发核对轮（一律补用户消息 MarkerCheckPrompt，
// 模型轮是已写正文，思考降到最低，输出上限为剩余额度），占救援轮数，触发码 marker，方式"标记核对"。只回标记 → 按 stop 结束、不追加内容、
// recovered，不算无进展（只回标记之后断流或以 other 结束同样算通过）；回了正文 → 接上并删标记；仍缺 → 按 stop 结束、写明"核对后仍缺标记"；
// 核对轮写了正文后断流、核对轮的请求被拦截 → 按判定表断点续写
func TestMarkerCheckRound(t *testing.T) {
	model, defaults := rescueModel()
	written := longStream(longTextFrame("完整的回答。", false), longFinishFrame(1, "", 10, 5, 15))
	for _, test := range []struct {
		name    string
		streams []string
		calls   int
		text    string
		finish  string
		// recovery、result、stop 为最终结果的 Recovery、Result 与 Stop
		recovery, result, stop string
		// trailer 为结束事件上 CompletedTrailer 应含的文字（核对通过之后这一轮的错误挂在结束事件上交给生成服务；空为不带）
		trailer string
	}{
		{name: "只回标记", streams: []string{written, longStream(longTextFrame("[[END]]", false), longFinishFrame(1, "", 10, 2, 12))},
			calls: 2, text: "完整的回答。", finish: "stop", recovery: "recovered:marker", result: "recovered"},
		{name: "只回带包裹的标记", streams: []string{written, longStream(longTextFrame("\n**［［End］］**。\n", false), longFinishFrame(1, "", 10, 2, 12))},
			calls: 2, text: "完整的回答。", finish: "stop", recovery: "recovered:marker", result: "recovered"},
		{name: "回了正文并以标记结尾", streams: []string{written, longStream(longTextFrame("还有一段。", false), markerFrame, longFinishFrame(1, "", 10, 5, 15))},
			calls: 2, text: "完整的回答。还有一段。", finish: "stop", recovery: "recovered:marker", result: "recovered"},
		{name: "回了正文仍缺标记", streams: []string{written, longStream(longTextFrame("还有一段。", false), longFinishFrame(1, "", 10, 5, 15))},
			calls: 2, text: "完整的回答。还有一段。", finish: "stop", recovery: "recovered:marker", result: "recovered", stop: "核对后仍缺标记"},
		{name: "只回标记之后断流", streams: []string{written, longStream(longTextFrame("[[END]]", false))},
			calls: 2, text: "完整的回答。", finish: "stop", recovery: "recovered:marker", result: "recovered", trailer: "流结束前没有完成帧"},
		{name: "只回标记之后流尾 500", streams: []string{written, regenStream(`[13,"internal error"]`, longTextFrame("[[END]]", false))},
			calls: 2, text: "完整的回答。", finish: "stop", recovery: "recovered:marker", result: "recovered", trailer: "协议错误码 13"},
		{name: "只回标记之后流尾 503", streams: []string{written, regenStream(`[14,"The model is overloaded. high demand"]`, longTextFrame("[[END]]", false))},
			calls: 2, text: "完整的回答。", finish: "stop", recovery: "recovered:marker", result: "recovered", trailer: "协议错误码 14"},
		{name: "只回标记之后 other", streams: []string{written, longStream(longTextFrame("[[END]]", false), longFinishFrame(5, "", 10, 2, 12))},
			calls: 2, text: "完整的回答。", finish: "stop", recovery: "recovered:marker", result: "recovered"},
		{name: "核对轮写了正文后断流", streams: []string{written, longStream(longTextFrame("还有", false)),
			longStream(longTextFrame("一段。", false), markerFrame, longFinishFrame(1, "", 10, 5, 15))},
			calls: 3, text: "完整的回答。还有一段。", finish: "stop", recovery: "recovered:marker,interrupted", result: "recovered"},
		// 核对轮的请求被拦截（判定表第 17 行）：断点续写（这一轮没有新正文不算无进展）；重发再被同一原因拦截就停（同因重复）
		{name: "核对轮被拦截", streams: []string{written, longStream(`[null,[2]]`), longStream(`[null,[2]]`)},
			calls: 3, text: "完整的回答。", finish: "max_tokens", recovery: "partial:marker,prompt_other,prompt_other;same_cause", result: "partial",
			stop: "同因重复：prompt_other 连续 2 次"},
		{name: "核对轮被拦截后重发救回", streams: []string{written, longStream(`[null,[2]]`), longStream(longTextFrame("还有一段。", false), markerFrame, longFinishFrame(1, "", 10, 5, 15))},
			calls: 3, text: "完整的回答。还有一段。", finish: "stop", recovery: "recovered:marker,prompt_other", result: "recovered"},
		{name: "核对轮以 safety 结束", streams: []string{written, longStream(longTextFrame("还有", false), longFinishFrame(3, "", 10, 5, 15)),
			longStream(longTextFrame("一段。", false), longFinishFrame(1, "", 10, 5, 15))},
			calls: 3, text: "完整的回答。还有一段。", finish: "stop", recovery: "recovered:marker,safety", result: "recovered",
			stop: "核对后仍缺标记"},
		// 只回了标记、随后以拦截原因结束：标记核对通过（只回标记算通过），不另发救援轮
		{name: "只回标记之后 safety", streams: []string{written, longStream(longTextFrame("[[END]]", false), longFinishFrame(3, "", 10, 2, 12))},
			calls: 2, text: "完整的回答。", finish: "stop", recovery: "recovered:marker", result: "recovered"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams, literal: true}
			infos := &infoRecorder{}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, infos.context(context.Background()), rescueRequest(model.ID))
			summary := summarizeLong(events)
			if len(calls) != test.calls || summary.text != test.text || len(summary.finishes) != 1 || summary.finishes[0] != test.finish ||
				len(summary.usages) != 1 || len(summary.errs) != 0 {
				t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
			}
			if result := rescueResult(progress); result.Recovery != test.recovery || result.Result != test.result || result.Stop != test.stop {
				t.Fatalf("结果 = %+v，期望 %s/%s（%s）", result, test.result, test.recovery, test.stop)
			}
			if trailer := rescueFinish(events).CompletedTrailer; (trailer != nil) != (test.trailer != "") ||
				trailer != nil && !strings.Contains(trailer.Error(), test.trailer) {
				t.Fatalf("结束事件的 CompletedTrailer = %v，期望含 %q", trailer, test.trailer)
			}
			// 核对轮的请求：一律补用户消息 MarkerCheckPrompt，模型轮是已写正文，思考降到最低，输出上限为剩余额度，系统指令带同样的标记规则
			check := calls[1].request
			contents := check.Contents
			if count := len(contents); count != 3 || contents[1].Role != RoleAssistant || len(contents[1].Parts) != 1 || contents[1].Parts[0].Text != "完整的回答。" ||
				contents[2].Role != RoleUser || contents[2].Parts[0].Text != MarkerCheckPrompt || check.Config.ReasoningEffort != "minimal" ||
				*check.Config.MaxOutputTokens != 8192-5 || wireSystem(calls[1]) != markerSystem || !check.endMarker {
				t.Fatalf("核对轮的请求 = %+v（系统指令 %s）", check, wireSystem(calls[1]))
			}
			// 轮末进度的“方式”为下一步的方式：第 1 轮结束时为标记核对；核对轮就是最后一轮时它结束的那一行同样是标记核对
			first := roundEndOf(progress, 1)
			if !first.Next || first.Mode != ContinuationRescueMarker || first.Prefill != ContinuationPrefillPrompt || first.Trigger != "marker" ||
				test.calls == 2 && roundEndOf(progress, 2).Mode != ContinuationRescueMarker {
				t.Fatalf("进度 = %+v", roundEnds(progress))
			}
			if lines := infos.matching("结束标记"); len(lines) != 1 || !strings.HasPrefix(lines[0], "抗截断 | 已加结束标记 [[END]]") {
				t.Fatalf("日志 = %q", lines)
			}
		})
	}
	if MarkerCheckPrompt != "Your previous message ended without the completion marker [[END]]. If that message was already complete, reply with only [[END]] "+
		"and nothing else. Otherwise continue it from the exact point where it stops: output only the text that comes next, without repeating, summarizing or "+
		"restarting anything, without any preamble, and in the same language and formatting; end with [[END]] on its own line when the whole reply is finished." {
		t.Fatalf("核对提示原文 = %q", MarkerCheckPrompt)
	}
}

// TestMarkerCheckSkipped 不核对的情形：以函数调用结尾（不要求标记）；读不出的结束原因、策略提示帧嫌疑（安全必测第 3 条：之后跟缺标记的 stop
// 也不核对，之后跟结尾带标记的 stop 也按第 21 行结束、不按 stop）；本请求出现过 MALFORMED_RESPONSE（交出后续写过、交出前因它重新生成过）；完成帧之后流尾报
// 不可续写的错误（4xx、504）；与延长轮组合时只看最后一轮的结尾。对照：完成帧之后流尾报可续写的错误（5xx）照常核对
func TestMarkerCheckSkipped(t *testing.T) {
	model, defaults := toolRescueModel()
	stop := longFinishFrame(1, "", 10, 5, 15)
	policy := []string{shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false), stop}
	for _, test := range []struct {
		name    string
		streams []string
		prepare func(*GenerateRequest)
		calls   int
		finish  string
		// reason 为结束事件的 ProviderReason，recovery 为最终结果的 Recovery，roundStop 为最后一轮结束进度里的原因（空为不核对）
		reason, recovery, roundStop string
		// check 为对照：照常发核对轮（最后一次调用是核对提示）
		check bool
	}{
		{name: "以函数调用结尾", streams: []string{longStream(longTextFrame("我查一下。", false), longToolFrame("lookup"), stop)},
			prepare: func(request *GenerateRequest) {
				request.Tools = Tools{Functions: []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}}
			}, calls: 1, finish: "stop"},
		// 上游拦截也救：safety 救援成功后会触发标记核对，不再属于"跳过核对"，已移入 TestMarkerCheckRound
		{name: "读不出的结束原因", streams: []string{longStream(longTextFrame("写到一半", false), `[[[null,{"x":1}]],null,[10,5,15]]`)}, calls: 1, finish: "unspecified"},
		{name: "策略提示帧之后缺标记的 stop", streams: []string{longStream(policy...)}, calls: 1, finish: "max_tokens", reason: ProviderReasonPolicyFrame,
			recovery: "partial:policy_frame"},
		// 安全必测第 3 条：策略提示帧之后跟结尾带标记的 stop，按第 21 行结束（max_tokens + policy_frame），不按 stop
		{name: "策略提示帧之后结尾带标记的 stop", streams: []string{longStream(shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false),
			shapeFrame("丙\n[[END]]", true, false, false), stop)}, calls: 1, finish: "max_tokens", reason: ProviderReasonPolicyFrame, recovery: "partial:policy_frame"},
		{name: "malformed_response 续写之后缺标记", streams: []string{
			longStream(longTextFrame("前半段", false), longFinishFrame(19, "", 10, 5, 15)),
			longStream(longTextFrame("后半段。", false), stop),
		}, calls: 2, finish: "stop", recovery: "recovered:malformed_response", roundStop: markerAfterMalformedStop},
		{name: "交出前因 malformed_response 重新生成过", streams: []string{
			longStream(longFinishFrame(19, "", 10, 0, 10)),
			longStream(longTextFrame("回答。", false), stop),
		}, calls: 2, finish: "stop"},
		{name: "完成帧之后流尾 4xx", streams: []string{regenStream(`[3,"Request contains an invalid argument."]`, longTextFrame("完整的回答。", false), stop)}, calls: 1, finish: "stop"},
		{name: "完成帧之后流尾 504", streams: []string{regenStream(`[4,"deadline exceeded"]`, longTextFrame("完整的回答。", false), stop)}, calls: 1, finish: "stop"},
		// 对照：完成帧之后流尾 5xx 可续写，缺标记照常核对，核对轮只回标记时核对通过
		{name: "完成帧之后流尾 5xx 照常核对", streams: []string{
			regenStream(`[13,"internal error"]`, longTextFrame("完整的回答。", false), stop),
			longStream(markerFrame, stop),
		}, calls: 2, finish: "stop", recovery: "recovered:marker", check: true},
		{name: "延长轮只看最后一轮", streams: []string{
			longStream(longTextFrame("第一轮写满了，", false), longFinishFrame(2, "", 10, 8192, 8202)),
			longStream(longTextFrame("第二轮写完。", false), markerFrame, stop),
		}, prepare: func(request *GenerateRequest) {
			request.Config.MaxOutputTokens, request.LongOutputDefaultTokens = nil, 20000
		}, calls: 2, finish: "stop", recovery: "extended:extend"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams, literal: true}
			request := rescueRequest(model.ID)
			if test.prepare != nil {
				test.prepare(&request)
			}
			ctx := variantContext(ContextWithRegenerationBudget(context.Background(), NewRegenerationBudget()))
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, request)
			finish := rescueFinish(events)
			if len(calls) != test.calls || finish.FinishReason != test.finish || finish.ProviderReason != test.reason || len(summarizeLong(events).errs) != 0 {
				t.Fatalf("调用=%d 结束=%+v 汇总=%+v", len(calls), finish, summarizeLong(events))
			}
			for index, call := range calls {
				checkPrompt := call.request.Contents[len(call.request.Contents)-1].Parts[0].Text == MarkerCheckPrompt
				if want := test.check && index == len(calls)-1; checkPrompt != want {
					t.Fatalf("第 %d 次调用是核对轮 = %v，期望 %v", index+1, checkPrompt, want)
				}
			}
			if result := rescueResult(progress); result.Recovery != test.recovery || !test.check && strings.Contains(result.Recovery, "marker") {
				t.Fatalf("结果 = %+v，期望 %s", result, test.recovery)
			}
			if test.roundStop != "" {
				if ends := roundEnds(progress); len(ends) == 0 || ends[len(ends)-1].Stop != test.roundStop {
					t.Fatalf("进度 = %+v，期望最后一轮原因 %q", ends, test.roundStop)
				}
			}
		})
	}
}

// TestMarkerCheckOncePerRequest 每请求最多核对 1 次：计数在请求的同因护栏上，换号与改用其他模型的各次 Generate 共用；核对过之后再缺标记按 stop 结束，
// 写明"核对后仍缺标记"（这次 Generate 没有发救援轮时也写）
func TestMarkerCheckOncePerRequest(t *testing.T) {
	model, defaults := rescueModel()
	written := longStream(longTextFrame("完整的回答。", false), longFinishFrame(1, "", 10, 5, 15))
	guard := NewSameCauseGuard()
	ctx := ContextWithSameCauseGuard(context.Background(), guard)
	upstream := &longUpstream{streams: []string{written, longStream(longTextFrame("[[END]]", false), longFinishFrame(1, "", 10, 2, 12))}, literal: true}
	if _, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, rescueRequest(model.ID)); len(calls) != 2 ||
		rescueResult(progress).Recovery != "recovered:marker" {
		t.Fatalf("第一次：调用=%d 结果=%+v", len(calls), rescueResult(progress))
	}
	upstream = &longUpstream{streams: []string{written, written}, literal: true}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, ctx, rescueRequest(model.ID))
	if result := rescueResult(progress); len(calls) != 1 || rescueFinish(events).FinishReason != "stop" || result.Stop != "核对后仍缺标记" || result.Rescues != 0 {
		t.Fatalf("同一请求的第二次 Generate：调用=%d 结果=%+v", len(calls), result)
	}
}

// TestMarkerCheckRequestShape 核对轮的请求：原生预填充名单内的模型也补用户消息；安全设置、工具、工具配置与第一轮逐字节相同（安全必测第 7 条），
// 思考降到最低；没加标记的范围内请求（必须调用工具）续写提示与原先逐字节相同
func TestMarkerCheckRequestShape(t *testing.T) {
	native, nativeDefaults := rescueModel()
	native.ID = "gemini-3-flash-preview"
	forgetPrefillRejection(t, native.ID)
	request := rescueRequest(native.ID)
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("Hello world", false), longFinishFrame(1, "", 10, 5, 15)),
		longStream(longTextFrame("again.", false), markerFrame, longFinishFrame(1, "", 10, 2, 12)),
	}, literal: true}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, native, nativeDefaults), upstream, context.Background(), request)
	if contents := calls[1].request.Contents; len(calls) != 2 || len(contents) != 3 || contents[2].Role != RoleUser || contents[2].Parts[0].Text != MarkerCheckPrompt ||
		calls[1].request.PrefillTail || roundEndOf(progress, 1).Prefill != ContinuationPrefillPrompt {
		t.Fatalf("原生预填充的模型：调用=%d 核对轮的对话=%+v", len(calls), calls[len(calls)-1].request.Contents)
	}
	// 接缝按补用户消息方式处理（规则 5 补空格只在这种方式下）
	if text := summarizeLong(events).text; text != "Hello world again." {
		t.Fatalf("原生预填充的模型：核对轮接上后的正文 = %q", text)
	}

	model, defaults := toolRescueModel()
	upstream = &longUpstream{streams: []string{
		longStream(longTextFrame("完整的回答。", false), longFinishFrame(1, "", 10, 5, 15)),
		longStream(longTextFrame("[[END]]", false), longFinishFrame(1, "", 10, 2, 12)),
	}, literal: true}
	request = rescueRequest(model.ID)
	request.Tools = Tools{Functions: []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}, Google: []string{"google_search"}}
	request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
	request.Config.ReasoningEffort = "high"
	_, calls, _ = rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
	if len(calls) != 2 {
		t.Fatalf("调用 %d 次", len(calls))
	}
	for _, field := range []int{2, 5, 6, 13} {
		if bodyField(calls[0], field) != bodyField(calls[1], field) || field != 13 && bodyField(calls[1], field) == "<absent>" {
			t.Fatalf("根 field %d：第一轮 %s，核对轮 %s", field+1, bodyField(calls[0], field), bodyField(calls[1], field))
		}
	}
	if calls[0].request.Config.ReasoningEffort != "high" || calls[1].request.Config.ReasoningEffort != "minimal" {
		t.Fatalf("思考：第一轮 %q，核对轮 %q", calls[0].request.Config.ReasoningEffort, calls[1].request.Config.ReasoningEffort)
	}

	// 续写提示只看这一轮的请求有没有加标记：没加时与原先逐字节相同，加了时后面接一句
	for marked, want := range map[bool]string{false: ContinuationPrompt, true: markedContinuationPrompt} {
		round := (&longOutputPlan{}).simulatedRound(GenerateRequest{Contents: request.Contents, endMarker: marked}, []Part{{Text: "已写"}}, 10)
		if got := round.Contents[len(round.Contents)-1].Parts[0].Text; got != want {
			t.Fatalf("加了标记=%v 的续写提示 = %q", marked, got)
		}
	}
}

// TestEndMarkerMiddleLog 正文中间出现结束标记：原样保留，每请求最多写一行"正文中间出现结束标记，原样保留"（不含正文）
func TestEndMarkerMiddleLog(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("前文\n[[END]]\n中间", false)),
		longStream(longTextFrame("又写 [[END]] 一次，", false), longTextFrame("最后。", false), markerFrame, longFinishFrame(1, "", 10, 5, 15)),
	}, literal: true}
	infos := &infoRecorder{}
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, infos.context(context.Background()), rescueRequest(model.ID))
	if text := summarizeLong(events).text; len(calls) != 2 || text != "前文\n[[END]]\n中间又写 [[END]] 一次，最后。" {
		t.Fatalf("调用=%d 正文=%q", len(calls), text)
	}
	if lines := infos.matching("正文中间出现结束标记"); !slices.Equal(lines, []string{"抗截断 | 正文中间出现结束标记，原样保留"}) {
		t.Fatalf("日志 = %q", lines)
	}
}

// TestEndMarkerThoughtLiteral 思考里的标记字面量被删掉（连同包裹与后面的句点，只删字面量、不做判定），正文结尾的标记照常删
func TestEndMarkerThoughtLiteral(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("先想[[EN", true), longTextFrame("D]]一下，写完时单独一行写 **[[END]]**。", true), longTextFrame("回答。", false), markerFrame,
			longFinishFrame(1, "", 10, 5, 15)),
	}, literal: true}
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
	if summary := summarizeLong(events); len(calls) != 1 || summary.reasoning != "先想一下，写完时单独一行写 " || summary.text != "回答。" {
		t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
	}
}

// TestEndMarkerFenceAcrossRounds 代码栅栏的开闭跨轮接上（端到端）：上一段（断流、写到单轮上限、缺标记的 stop、客户端预填充）停在没闭合的代码块里，
// 这一轮闭合代码块后单独一行写标记 → 照删，客户端收不到 [[END]]，不多发核对轮，不写"正文中间出现结束标记"；标记是继承来的代码块的最后一行时只删
// 标记那一行；栅栏没闭合时核对轮只回 [[END]] 仍算核对通过。续写轮或核对轮先把上一段结尾（含栅栏行）重写一遍、被接缝规则 1 去掉时，过滤器只看
// 接缝之后客户端收到的正文，被去掉的栅栏行不会再计入一次。缺标记的 stop 停在没闭合的代码块里时，标记核对改发结尾核对（P1 合并，提示换成
// 结尾核对的提示，触发码 tail_fence、标志 tail_merged，docs/anti-truncation.md 3.5.5）；核对轮只回标记时请求结束仍没闭合，记 tail_unclosed，
// 停止原因为“结尾核对后仍没闭合”
func TestEndMarkerFenceAcrossRounds(t *testing.T) {
	model, defaults := rescueModel()
	stop := longFinishFrame(1, "", 10, 5, 15)
	for _, test := range []struct {
		name    string
		streams []string
		// prefill 为客户端预填充（模型轮结尾）；limit 为客户端给的上限（0 为 rescueRequest 的 8192）
		prefill string
		limit   int64
		calls   int
		text    string
		// recovery、stop 为最终结果的 Recovery（只有一轮、不报告时为空）与 Stop
		recovery, stop string
		// tailPrompt 为第 2 轮补的是结尾核对的提示（代码块，加了结束标记）
		tailPrompt bool
		// overlap 为第 2 轮开头的重写被接缝规则 1（末尾重叠）去掉
		overlap bool
	}{
		{name: "断流后续写轮闭合再写标记", streams: []string{
			longStream(longTextFrame("代码如下：\n```python\nprint(1)\n", false)),
			longStream(longTextFrame("print(2)\n```\n", false), markerFrame, stop),
		}, calls: 2, text: "代码如下：\n```python\nprint(1)\nprint(2)\n```", recovery: "recovered:interrupted"},
		{name: "延长轮闭合再写标记", streams: []string{
			longStream(longTextFrame("代码如下：\n```python\nprint(1)\n", false), longFinishFrame(2, "", 10, 8192, 8202)),
			longStream(longTextFrame("print(2)\n```\n[[END]]", false), stop),
		}, limit: 30000, calls: 2, text: "代码如下：\n```python\nprint(1)\nprint(2)\n```", recovery: "extended:extend"},
		{name: "stop 停在代码块中间、核对轮闭合再写标记", streams: []string{
			longStream(longTextFrame("```python\nprint(1)\n", false), stop),
			longStream(longTextFrame("print(2)\n```\n\n[[END]]", false), stop),
		}, calls: 2, text: "```python\nprint(1)\nprint(2)\n```", recovery: "recovered:tail_fence;tail_merged,tail_more,tail_short", tailPrompt: true},
		{name: "预填充停在打开的栅栏里", prefill: "```json\n", streams: []string{
			longStream(longTextFrame("{\"a\":1}\n```\n", false), markerFrame, stop),
		}, calls: 1, text: "{\"a\":1}\n```"},
		{name: "标记是继承来的代码块的最后一行", streams: []string{
			longStream(longTextFrame("```go\nfmt.Println(1)\n", false)),
			longStream(longTextFrame("fmt.Println(2)\n[[END]]\n```", false), stop),
		}, calls: 2, text: "```go\nfmt.Println(1)\nfmt.Println(2)\n```", recovery: "recovered:interrupted"},
		{name: "栅栏没闭合时核对轮只回标记", streams: []string{
			longStream(longTextFrame("```python\nprint(1)\n", false), stop),
			longStream(longTextFrame("[[END]]", false), longFinishFrame(1, "", 10, 2, 12)),
		}, calls: 2, text: "```python\nprint(1)\n", recovery: "recovered:tail_fence;tail_merged,tail_kept,tail_unclosed", stop: shapeStillOpenStop,
			tailPrompt: true},
		{name: "续写轮重写上一段结尾（含开头栅栏）再闭合写标记", streams: []string{
			longStream(longTextFrame("代码如下：\n```\nprint(1)\nprint(2)\n", false)),
			longStream(longTextFrame("```\nprint(1)\nprint(2)\nprint(3)\n```\n", false), markerFrame, stop),
		}, calls: 2, text: "代码如下：\n```\nprint(1)\nprint(2)\nprint(3)\n```", recovery: "recovered:interrupted", overlap: true},
		{name: "续写轮从代码块里面重写到闭合栅栏之后", streams: []string{
			longStream(longTextFrame("代码如下：\n```python\nprint(1)\nprint(2)\n```\n运行后", false)),
			longStream(longTextFrame("print(2)\n```\n运行后输出两行。\n", false), markerFrame, stop),
		}, calls: 2, text: "代码如下：\n```python\nprint(1)\nprint(2)\n```\n运行后输出两行。", recovery: "recovered:interrupted", overlap: true},
		{name: "核对轮重写结尾的闭合栅栏再写标记", streams: []string{
			longStream(longTextFrame("代码如下：\n```python\nprint(1)\nprint(2)\n```", false), stop),
			longStream(longTextFrame("print(1)\nprint(2)\n```\n[[END]]", false), stop),
		}, calls: 2, text: "代码如下：\n```python\nprint(1)\nprint(2)\n```", recovery: "recovered:marker", overlap: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams, literal: true}
			request := rescueRequest(model.ID)
			if test.limit > 0 {
				request.LongOutputDefaultTokens = test.limit
			}
			if test.prefill != "" {
				request.Contents = append(request.Contents, Content{Role: RoleAssistant, Parts: []Part{{Text: test.prefill}}})
			}
			infos := &infoRecorder{}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, infos.context(context.Background()), request)
			summary := summarizeLong(events)
			if len(calls) != test.calls || summary.text != test.text || len(summary.finishes) != 1 || summary.finishes[0] != "stop" || len(summary.errs) != 0 {
				t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
			}
			if result := rescueResult(progress); result.Recovery != test.recovery || result.Stop != test.stop {
				t.Fatalf("结果 = %+v，期望 %q（%q）", result, test.recovery, test.stop)
			}
			if len(calls) == 2 {
				prompt := lastContents(calls[1].request, 1)[0]
				want := "user:" + markedContinuationPrompt
				switch {
				case test.tailPrompt:
					want = "user:" + fmt.Sprintf(TailCheckFencePrompt, "```") + " " + endMarkerContinuationSentence
				case strings.HasPrefix(test.recovery, "recovered:marker"):
					want = "user:" + MarkerCheckPrompt
				}
				if prompt != want {
					t.Fatalf("第 2 轮最后一条用户轮 = %q，期望 %q", prompt, want)
				}
			}
			if lines := infos.matching("正文中间出现结束标记"); len(lines) != 0 {
				t.Fatalf("不应写正文中间出现结束标记：%q", lines)
			}
			if lines := infos.matching("规则=" + seamRuleOverlap); (len(lines) == 1) != test.overlap {
				t.Fatalf("接缝末尾重叠 = %q，期望去掉重写 %v", lines, test.overlap)
			}
		})
	}
}

// TestEndMarkerBreakInsideMarker 标记写到一半时这一轮断流或写到单轮上限：写到一半的标记丢掉，不交出、也不写进下一轮的模型轮，续写轮写的标记照删，
// 客户端收不到半截标记，不多发核对轮；以 stop 结束时写到一半的标记原样交出、照常核对
func TestEndMarkerBreakInsideMarker(t *testing.T) {
	model, defaults := rescueModel()
	stop := longFinishFrame(1, "", 10, 5, 15)
	for _, test := range []struct {
		name     string
		streams  []string
		limit    int64
		calls    int
		text     string
		recovery string
	}{
		{name: "断流", streams: []string{
			longStream(longTextFrame("答案。", false), longTextFrame("\n[[EN", false)),
			longStream(markerFrame, stop),
		}, calls: 2, text: "答案。", recovery: "recovered:interrupted"},
		{name: "写到单轮上限", streams: []string{
			longStream(longTextFrame("答案。\n**[[END]]", false), longFinishFrame(2, "", 10, 8192, 8202)),
			longStream(longTextFrame("[[END]]", false), stop),
		}, limit: 30000, calls: 2, text: "答案。", recovery: "extended:extend"},
		{name: "以 stop 结束", streams: []string{
			longStream(longTextFrame("答案。\n[[EN", false), stop),
			longStream(longTextFrame("[[END]]", false), stop),
		}, calls: 2, text: "答案。\n[[EN", recovery: "recovered:marker"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams, literal: true}
			request := rescueRequest(model.ID)
			if test.limit > 0 {
				request.LongOutputDefaultTokens = test.limit
			}
			events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary := summarizeLong(events)
			if len(calls) != test.calls || summary.text != test.text || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
				t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
			}
			if result := rescueResult(progress); result.Recovery != test.recovery {
				t.Fatalf("结果 = %+v，期望 %q", result, test.recovery)
			}
			// 第 2 轮的模型轮是已交出的正文
			contents := calls[1].request.Contents
			if model := contents[len(contents)-2]; model.Role != RoleAssistant || len(model.Parts) != 1 || model.Parts[0].Text != test.text {
				t.Fatalf("第 2 轮的模型轮 = %+v", model)
			}
		})
	}
}

// TestEndMarkerBeforeToolCall 带函数声明的 long- 请求照常加标记：模型照规则在调用函数之前把 [[END]] 写成最后一段文字时删掉，客户端收不到；这一轮有
// 函数调用，不要求标记、不核对
func TestEndMarkerBeforeToolCall(t *testing.T) {
	model, defaults := toolRescueModel()
	model.Capabilities["function_declarations"] = true
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("我查一下。", false), markerFrame, longToolFrame("lookup"), longFinishFrame(1, "", 10, 5, 15)),
	}, literal: true}
	request := rescueRequest(model.ID)
	request.Tools = Tools{Functions: []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object"}`)}}}
	infos := &infoRecorder{}
	events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, infos.context(context.Background()), request)
	summary := summarizeLong(events)
	if len(calls) != 1 || !calls[0].request.endMarker || summary.text != "我查一下。" || summary.tools != 1 || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
		t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
	}
	if lines := infos.matching("正文中间出现结束标记"); len(lines) != 0 {
		t.Fatalf("不应写正文中间出现结束标记：%q", lines)
	}
}

// TestEndMarkerUnmarkedKeepsLiteral 范围内但不加标记的 long- 请求（结构化输出、必须调用、建不出计划、官网续写计划而救援轮数为 0）不改模型输出：过滤器只挂在
// 加了标记的轮上，模型自己在结尾写的 [[END]] 原样交给客户端，以 stop 结束、不发核对轮
func TestEndMarkerUnmarkedKeepsLiteral(t *testing.T) {
	argon, argonDefaults := longArgonModel()
	stop := longFinishFrame(1, "", 10, 5, 15)
	for _, test := range []struct {
		name     string
		model    *Model
		defaults *GenerationDefaults
		prepare  func(*GenerateRequest)
		stream   string
		text     string
	}{
		{name: "结构化输出", prepare: func(request *GenerateRequest) { request.Config.ResponseMIMEType = "application/json" },
			stream: longStream(longTextFrame("{\"a\":1}\n[[END]]", false), stop), text: "{\"a\":1}\n[[END]]"},
		{name: "必须调用", prepare: func(request *GenerateRequest) {
			prepared, _, err := prepareToolRequest(GenerateRequest{Tools: guardTools("required", "", false)})
			if err != nil {
				t.Fatal(err)
			}
			request.Tools = prepared.Tools
		}, stream: longStream(longTextFrame("查一下。\n[[END]]", false), guardCallFrame, stop), text: "查一下。\n[[END]]"},
		{name: "官网续写计划，救援轮数为 0", model: &argon, defaults: &argonDefaults, prepare: func(request *GenerateRequest) {
			request.Model, request.LongOutputDefaultTokens = argon.ID, 65536
			request.AntiTruncation = &AntiTruncationOptions{}
		}, stream: longStream(longTextFrame("回答。\n[[END]]", false), stop), text: "回答。\n[[END]]"},
		{name: "目录没有单轮上限", defaults: &GenerationDefaults{}, prepare: func(request *GenerateRequest) {
			request.Config.MaxOutputTokens = clientMax(8192)
		}, stream: longStream(longTextFrame("回答。\n[[END]]", false), stop), text: "回答。\n[[END]]"},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := toolRescueModel()
			model.Capabilities["function_declarations"] = true
			if test.model != nil {
				model = *test.model
			}
			if test.defaults != nil {
				defaults = *test.defaults
			}
			upstream := &longUpstream{streams: []string{test.stream}, literal: true}
			request := rescueRequest(model.ID)
			if test.prepare != nil {
				test.prepare(&request)
			}
			events, calls, _ := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary := summarizeLong(events)
			if len(calls) != 1 || calls[0].request.endMarker || summary.text != test.text || len(summary.finishes) != 1 || summary.finishes[0] != "stop" {
				t.Fatalf("调用=%d 汇总=%+v", len(calls), summary)
			}
		})
	}
}

// TestMarkerOnlyBreakRoundNoProgress "核对轮只回标记算通过"的例外只针对标记核对轮：断点续写轮只回了标记又断流时不适用，仍按无进展护栏体面结束
// （max_tokens + interrupted），不按 stop
func TestMarkerOnlyBreakRoundNoProgress(t *testing.T) {
	model, defaults := rescueModel()
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("前半段，", false)),
		longStream(longTextFrame("\n[[END]]", false)),
		longStream(longTextFrame("不应发出", false), longFinishFrame(1, "", 10, 5, 15)),
	}, literal: true}
	events, calls, progress := rescueRunRequest(t, longClient(t, upstream, model, defaults), upstream, context.Background(), rescueRequest(model.ID))
	finish := rescueFinish(events)
	if text := summarizeLong(events).text; len(calls) != 2 || text != "前半段，" || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted {
		t.Fatalf("调用=%d 正文=%q 结束=%+v", len(calls), text, finish)
	}
	if result := rescueResult(progress); result.Stop != "无进展（救援轮没有新的正文）" || result.Result != "partial" {
		t.Fatalf("结果 = %+v，期望无进展", result)
	}
}

// TestSplitEndMarker 分出末尾独占一行的结束标记（连同前后的空白）：不独占一行、不在结尾、不是完整的标记时不分
func TestSplitEndMarker(t *testing.T) {
	for _, test := range []struct{ text, body, trailer string }{
		{text: "[[END]]", body: "", trailer: "[[END]]"},
		{text: "\n [[END]] \n", body: "", trailer: "\n [[END]] \n"},
		{text: "答案。\n\n**［［End］］**。\n", body: "答案。", trailer: "\n\n**［［End］］**。\n"},
		{text: "答案。[[END]]", body: "答案。[[END]]"},
		{text: "答案。\n[[END]]\n还有", body: "答案。\n[[END]]\n还有"},
		{text: "答案。\n[[EN", body: "答案。\n[[EN"},
		{text: "```\n[[END]]\n```", body: "```\n[[END]]\n```"},
		{text: "", body: ""},
	} {
		if body, trailer := splitEndMarker(test.text); body != test.body || trailer != test.trailer {
			t.Fatalf("%q：得到 (%q, %q)，期望 (%q, %q)", test.text, body, trailer, test.body, test.trailer)
		}
	}
}

// TestSeamIgnoresEndMarker 加了结束标记的一轮：接缝比对不看扣住部分结尾独占一行的标记（连同前后的空白），处理后原样接回去交给过滤器（短的一轮
// 整轮扣在接缝里，结尾的标记不被当成开头的残句、重叠或前言的一部分）；没加标记时照旧，标记按普通正文参与比对。每个情形在每个字节位置切开结果相同
func TestSeamIgnoresEndMarker(t *testing.T) {
	run := func(tail string, prompt bool, next string, cut int, marker bool) (string, *seamGuard) {
		seam := newSeamGuard(tail, openFence(tail), prompt, marker)
		chunks := []string{next}
		if cut > 0 && cut < len(next) {
			chunks = []string{next[:cut], next[cut:]}
		}
		for _, chunk := range chunks {
			seam.hold(Event{Kind: EventText, Text: chunk})
		}
		event, _ := seam.release()
		return event.Text, seam
	}
	for _, test := range []struct {
		name   string
		tail   string
		prompt bool
		next   string
		// want、rule、preamble 为加了标记时放行的正文、命中的规则与前言观测；plain、plainRule、plainPreamble 为没加标记时的
		want, rule       string
		preamble         bool
		plain, plainRule string
		plainPreamble    bool
	}{
		{name: "上一段停在写到一半的标记上、核对轮只回标记", tail: "答案。\n[[EN", prompt: true, next: "[[END]]",
			want: "[[END]]", plain: "D]]", plainRule: seamRuleFragment},
		{name: "一行就以标记结尾不算前言", tail: "第一段正文，", prompt: true, next: "接着写完。\n[[END]]",
			want: "接着写完。\n[[END]]", plain: "接着写完。\n[[END]]", plainPreamble: true},
		{name: "重写结尾后只剩标记", tail: "前文……the quick brown foxes", next: "the quick brown foxes\n\n**[[END]]**\n",
			want: "\n\n**[[END]]**\n", rule: seamRuleOverlap, plain: "\n\n**[[END]]**\n", plainRule: seamRuleOverlap},
		{name: "补空格接在正文前", tail: "the quick", prompt: true, next: "brown fox\n[[END]]",
			want: " brown fox\n[[END]]", rule: seamRuleSpace, plain: " brown fox\n[[END]]", plainRule: seamRuleSpace},
		{name: "以冒号结尾的前言照样认", tail: "第一段正文，", prompt: true, next: "以下是剩下的部分：\n第二段。\n[[END]]",
			want: "以下是剩下的部分：\n第二段。\n[[END]]", preamble: true, plain: "以下是剩下的部分：\n第二段。\n[[END]]", plainPreamble: true},
	} {
		for _, marker := range []bool{true, false} {
			want, rule, preamble := test.want, test.rule, test.preamble
			if !marker {
				want, rule, preamble = test.plain, test.plainRule, test.plainPreamble
			}
			for cut := 0; cut < len(test.next); cut++ {
				got, seam := run(test.tail, test.prompt, test.next, cut, marker)
				if got != want || seam.rule != rule || seam.preamble != preamble || seam.rewrite {
					t.Fatalf("%s（加标记=%v，切在 %d）：放行 %q 规则 %q 前言 %v，期望 %q %q %v", test.name, marker, cut, got, seam.rule, seam.preamble, want, rule, preamble)
				}
			}
		}
	}
}
