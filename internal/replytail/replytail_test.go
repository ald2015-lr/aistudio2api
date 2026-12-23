package replytail

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// legacyCases 为结尾形态（账本 tail 列）的原有用例，从 internal/app/reply_tail_test.go 原样搬来：没有正文为空串；代码块没闭合为 fence；
// 停在标签里或自定义标签没闭合为 tag（HTML 元素与自闭合标签不算）；以句末符号、右括号或右引号、*、~、>、—、反引号或 emoji 结尾为 end；
// 其余为 open
var legacyCases = []struct {
	name   string
	chunks []string
	want   string
}{
	{name: "没有正文", want: ""},
	{name: "只有空白", chunks: []string{"\n  \n"}, want: ""},
	{name: "句号", chunks: []string{"这是一段完整的回答。"}, want: "end"},
	{name: "末尾空白不算", chunks: []string{"Done!", "\n\n"}, want: "end"},
	{name: "停在句中", chunks: []string{"他转过身，看见了"}, want: "open"},
	{name: "英文停在句中", chunks: []string{"The answer is"}, want: "open"},
	{name: "星号", chunks: []string{"*她笑了*"}, want: "end"},
	{name: "直角引号", chunks: []string{"「走吧」"}, want: "end"},
	{name: "波浪号与破折号", chunks: []string{"好呀~"}, want: "end"},
	{name: "破折号", chunks: []string{"然而——"}, want: "end"},
	{name: "emoji", chunks: []string{"晚安🌙"}, want: "end"},
	{name: "带变体选择符的 emoji", chunks: []string{"好的❤️"}, want: "end"},
	{name: "右括号", chunks: []string{"（完）"}, want: "end"},
	{name: "代码块没闭合", chunks: []string{"示例：\n```go\nfunc main() {\n"}, want: "fence"},
	{name: "代码块闭合", chunks: []string{"示例：\n```go\nfunc main() {}\n```\n"}, want: "end"},
	{name: "栅栏跨块到达", chunks: []string{"示例：\n`", "``\ncode\n``", "`\n说明完毕。"}, want: "end"},
	{name: "缩进的栅栏", chunks: []string{"1. 步骤\n   ```\n   ls\n"}, want: "fence"},
	{name: "停在标签里", chunks: []string{"<status>ok</status>\n<div class=\"a"}, want: "tag"},
	{name: "自定义标签没闭合", chunks: []string{"<status>\nHP 100\n"}, want: "tag"},
	{name: "自定义标签闭合", chunks: []string{"<status>\nHP 100\n</status>"}, want: "end"},
	{name: "闭合后正文停在句中", chunks: []string{"<thinking>想一想</thinking>\n然后他"}, want: "open"},
	{name: "HTML 元素不算", chunks: []string{"<p>第一段<br>第二段"}, want: "open"},
	{name: "自闭合标签不算", chunks: []string{"分隔 <divider/> 结束。"}, want: "end"},
	{name: "代码里的尖括号不算", chunks: []string{"```java\nList<String> a;\n```\n用法如上。"}, want: "end"},
	{name: "行内代码里的尖括号不算", chunks: []string{"写成 `Map<K` 即可。"}, want: "end"},
	{name: "比较符号不算标签", chunks: []string{"当 a < b 时成立。"}, want: "end"},
}

// TestReplyTailLegacyUnchanged 原有用例整体搬到叶子包：LegacyTail 的结论逐条不变，只保留末尾 2 KB 的长回复照旧
func TestReplyTailLegacyUnchanged(t *testing.T) {
	for _, test := range legacyCases {
		shape := New("")
		for _, chunk := range test.chunks {
			shape.Write(chunk)
		}
		if got := shape.LegacyTail(); got != test.want {
			t.Errorf("%s：结尾形态 = %q，期望 %q", test.name, got, test.want)
		}
	}
	// 只保留末尾 2 KB：很长的回复前面开过代码块又闭合、末尾的自定义标签没闭合
	shape := New("")
	shape.Write("```\n" + strings.Repeat("代码行\n", 2000) + "```\n")
	shape.Write(strings.Repeat("正文。", 1000) + "<status>")
	if window, trimmed := shape.tailWindow(); shape.LegacyTail() != "tag" || len(window) > legacyWindow || !trimmed ||
		len(shape.window) > 2*legacyWindow {
		t.Fatalf("长回复：结尾形态 = %q、判断窗口 %d 字节、保留 %d 字节、总字节 %d", shape.LegacyTail(), len(window), len(shape.window), shape.bytes)
	}
	shape.Write("……</status>")
	if got := shape.LegacyTail(); got != "end" {
		t.Fatalf("长回复闭合后：结尾形态 = %q，期望 end", got)
	}
}

// TestReplyTailLegacyChunking 同一段正文按 1、5、7 字节切开（会切在多字节字符中间）与整段写入，LegacyTail 的结论相同；
// 长回复的切块写入跨过末尾窗口的丢弃点
func TestReplyTailLegacyChunking(t *testing.T) {
	long := "```\n" + strings.Repeat("代码行\n", 2000) + "```\n" + strings.Repeat("正文。", 1000) + "<status>"
	texts := []struct {
		name, text, want string
	}{
		{name: "长回复", text: long, want: "tag"},
		{name: "长回复闭合后", text: long + "……</status>", want: "end"},
	}
	for _, test := range legacyCases {
		texts = append(texts, struct{ name, text, want string }{test.name, strings.Join(test.chunks, ""), test.want})
	}
	for _, test := range texts {
		for _, size := range []int{1, 5, 7, len(test.text)} {
			shape := New("")
			for start := 0; start < len(test.text); start += size {
				shape.Write(test.text[start:min(start+size, len(test.text))])
			}
			if got := shape.LegacyTail(); got != test.want {
				t.Errorf("%s（每段 %d 字节）：结尾形态 = %q，期望 %q", test.name, size, got, test.want)
			}
			if shape.bytes != int64(len(test.text)) || len(shape.window) > 2*legacyWindow {
				t.Errorf("%s（每段 %d 字节）：总字节 %d（期望 %d）、保留 %d 字节", test.name, size, shape.bytes, len(test.text), len(shape.window))
			}
		}
	}
}

// TestReplyTailLegacyWindow 标签只看末尾 2048 字节（账本 tail 列的口径，之后改别的口径时也不能动）：打开的自定义标签正好在窗口里为 tag，
// 往前一个字节就看不到（只剩写到一半的 "status>"），为 open；超过 2 倍窗口时丢掉前面的部分，丢完正好剩 2048 字节
func TestReplyTailLegacyWindow(t *testing.T) {
	opened := func(after int) string { return "<status>\n" + strings.Repeat("x", after) }
	for _, test := range []struct {
		name   string
		chunks []string
		want   string
	}{
		{name: "标签在窗口第一个字节", chunks: []string{opened(legacyWindow - 9)}, want: "tag"},
		{name: "标签在窗口前一个字节", chunks: []string{opened(legacyWindow - 8)}, want: "open"},
		{name: "丢弃之后标签在窗口第一个字节", chunks: []string{strings.Repeat("y", legacyWindow+1), opened(legacyWindow - 9)}, want: "tag"},
		{name: "丢弃之后标签在窗口前一个字节", chunks: []string{strings.Repeat("y", legacyWindow+1), opened(legacyWindow - 8)}, want: "open"},
	} {
		shape := New("")
		for _, chunk := range test.chunks {
			shape.Write(chunk)
		}
		if got := shape.LegacyTail(); got != test.want || legacyWindow != 2048 {
			t.Errorf("%s：结尾形态 = %q（期望 %q）、窗口 %d 字节、保留 %d 字节", test.name, got, test.want, legacyWindow, len(shape.window))
		}
	}
}

// TestReplyTailLegacyTagStack 结束标签弹到同名的那一层（名称不分大小写）：内层闭合而外层没闭合为 tag；闭合外层时连同没闭合的内层一起弹出；
// 没打开过的结束标签不动栈
func TestReplyTailLegacyTagStack(t *testing.T) {
	for _, test := range []struct{ text, want string }{
		{text: "<outer>\n<inner>x</inner>", want: "tag"},
		{text: "<outer>\n<inner>x</outer>", want: "end"},
		{text: "<Status>\nHP 100\n</STATUS>", want: "end"},
		{text: "<status>\nHP 100\n</other>", want: "tag"},
	} {
		shape := New("")
		shape.Write(test.text)
		if got := shape.LegacyTail(); got != test.want {
			t.Errorf("%q：结尾形态 = %q，期望 %q", test.text, got, test.want)
		}
	}
}

// TestReplyTailLegacyEdges 账本 tail 列口径的几个边角，照原样钉住：末尾的肤色修饰符、零宽连接符、键帽符号与变体选择符跳过后看前一个字符
// （前面是 emoji 为 end，是汉字或数字为 open）；窗口起点落在多字节字符中间时丢掉这半个字符，窗口里只剩空白时为空串
func TestReplyTailLegacyEdges(t *testing.T) {
	for _, test := range []struct{ name, text, want string }{
		{name: "emoji 加肤色修饰符", text: "好👍🏽", want: "end"},
		{name: "汉字后只有肤色修饰符", text: "好的🏽", want: "open"},
		{name: "末尾的零宽连接符", text: "好👨\u200d", want: "end"},
		{name: "末尾的键帽符号", text: "好🌙\u20e3", want: "end"},
		{name: "数字键帽", text: "第1\ufe0f\u20e3", want: "open"},
		{name: "窗口起点在字符中间", text: "好" + strings.Repeat(" ", legacyWindow-1), want: ""},
	} {
		shape := New("")
		shape.Write(test.text)
		if got := shape.LegacyTail(); got != test.want {
			t.Errorf("%s：结尾形态 = %q，期望 %q", test.name, got, test.want)
		}
	}
}

// TestReplyTailStandardLibraryOnly 叶子包只依赖标准库：生成服务与之后的续写循环（internal/aistudio）都要能 import 它，它不能反过来
// import 本仓库或第三方的包（docs/development.md 的依赖方向）
func TestReplyTailStandardLibraryOnly(t *testing.T) {
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, source, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if first, _, _ := strings.Cut(path, "/"); strings.Contains(first, ".") || path == "C" {
				t.Errorf("%s import 了标准库以外的包 %q", name, path)
			}
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("没有找到包的源文件")
	}
}
