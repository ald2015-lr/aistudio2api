package app

import (
	"strings"
	"testing"
)

// TestReplyTail 结尾形态（账本 tail 列）：没有正文为空串；代码块没闭合为 fence；停在标签里或自定义标签没闭合为 tag（HTML 元素与
// 自闭合标签不算）；以句末符号、右括号或右引号、*、~、>、—、反引号或 emoji 结尾为 end；其余为 open
func TestReplyTail(t *testing.T) {
	for _, test := range []struct {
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
	} {
		outcome := newReplyOutcome()
		for _, chunk := range test.chunks {
			outcome.write(chunk)
		}
		if got := outcome.tail(); got != test.want {
			t.Errorf("%s：结尾形态 = %q，期望 %q", test.name, got, test.want)
		}
	}
	// 只保留末尾 2 KB：很长的回复前面开过代码块又闭合、末尾的自定义标签没闭合
	outcome := newReplyOutcome()
	outcome.write("```\n" + strings.Repeat("代码行\n", 2000) + "```\n")
	outcome.write(strings.Repeat("正文。", 1000) + "<status>")
	if window, trimmed := outcome.tailWindow(); outcome.tail() != "tag" || len(window) > replyTailWindow || !trimmed ||
		len(outcome.window) > 2*replyTailWindow {
		t.Fatalf("长回复：结尾形态 = %q、判断窗口 %d 字节、保留 %d 字节、总字节 %d", outcome.tail(), len(window), len(outcome.window), outcome.bytes)
	}
	outcome.write("……</status>")
	if got := outcome.tail(); got != "end" {
		t.Fatalf("长回复闭合后：结尾形态 = %q，期望 end", got)
	}
}
