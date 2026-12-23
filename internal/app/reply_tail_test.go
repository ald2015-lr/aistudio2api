package app

import "testing"

// TestReplyTailOutcome 薄包装：write 累计可见正文字节数（账本 out_bytes）并把正文交给 replytail，tail 取 LegacyTail、kind 取 Kind，
// delivered 只由转发循环置；结尾形态的规则与用例在 internal/replytail（TestReplyTailLegacyUnchanged、TestReplyTailV2Corpus）
func TestReplyTailOutcome(t *testing.T) {
	outcome := newReplyOutcome("")
	if outcome.delivered || outcome.bytes != 0 || outcome.tail() != "" || outcome.kind() != "" {
		t.Fatalf("空观测：delivered=%v、字节 %d、结尾形态 %q/%q", outcome.delivered, outcome.bytes, outcome.tail(), outcome.kind())
	}
	written := ""
	for _, step := range []struct{ text, tail, kind string }{
		{text: "", tail: "", kind: ""},
		{text: "示例：\n`", tail: "end", kind: "end"},
		{text: "``go\nfunc main() {}\n", tail: "fence", kind: "fence"},
		{text: "```\n<status>", tail: "tag", kind: "tag"},
		{text: "HP 100</status>\n完成。", tail: "end", kind: "end"},
		{text: "\n下一步：", tail: "open", kind: "colon"},
	} {
		outcome.write(step.text)
		written += step.text
		if outcome.bytes != int64(len(written)) || outcome.tail() != step.tail || outcome.kind() != step.kind || outcome.delivered {
			t.Fatalf("写入 %q 之后：字节 %d（期望 %d）、结尾形态 %q/%q（期望 %q/%q）、delivered=%v",
				step.text, outcome.bytes, len(written), outcome.tail(), outcome.kind(), step.tail, step.kind, outcome.delivered)
		}
	}
	outcome.noteCall()
	if outcome.tail() != "open" || outcome.kind() != "call" {
		t.Fatalf("正文之后交出函数调用：结尾形态 %q/%q，期望 open/call", outcome.tail(), outcome.kind())
	}
	// 预填充只进 tail_kind：不算字节，tail 不看它
	prefilled := newReplyOutcome("```json\n")
	prefilled.write("{\"a\": 1}\n```\n")
	if prefilled.bytes != int64(len("{\"a\": 1}\n```\n")) || prefilled.tail() != "fence" || prefilled.kind() != "end" {
		t.Fatalf("预填充 ```json：字节 %d、结尾形态 %q/%q，期望 fence/end", prefilled.bytes, prefilled.tail(), prefilled.kind())
	}
}
