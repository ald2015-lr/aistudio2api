package app

import "testing"

// TestReplyTailOutcome 薄包装：write 累计可见正文字节数（账本 out_bytes）并把正文交给 replytail，tail 取 LegacyTail，delivered 只由转发循环置；
// 结尾形态的规则与用例在 internal/replytail（TestReplyTailLegacyUnchanged）
func TestReplyTailOutcome(t *testing.T) {
	outcome := newReplyOutcome()
	if outcome.delivered || outcome.bytes != 0 || outcome.tail() != "" {
		t.Fatalf("空观测：delivered=%v、字节 %d、结尾形态 %q", outcome.delivered, outcome.bytes, outcome.tail())
	}
	written := ""
	for _, step := range []struct{ text, want string }{
		{text: "", want: ""},
		{text: "示例：\n`", want: "end"},
		{text: "``go\nfunc main() {}\n", want: "fence"},
		{text: "```\n<status>", want: "tag"},
		{text: "HP 100</status>\n完成。", want: "end"},
	} {
		outcome.write(step.text)
		written += step.text
		if outcome.bytes != int64(len(written)) || outcome.tail() != step.want || outcome.delivered {
			t.Fatalf("写入 %q 之后：字节 %d（期望 %d）、结尾形态 %q（期望 %q）、delivered=%v",
				step.text, outcome.bytes, len(written), outcome.tail(), step.want, outcome.delivered)
		}
	}
}
