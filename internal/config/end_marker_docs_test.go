package config

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// docReasons 取文档 path 里 from（须恰好出现一次）之后、to 之前列出的各个原因（反引号里的原文），占位符统一写成 <原因>
func docReasons(t *testing.T, path, from, to string) []string {
	t.Helper()
	text := repoFile(t, path)
	if count := strings.Count(text, from); count != 1 {
		t.Fatalf("%s 里 %q 出现 %d 次，应恰好一次", path, from, count)
	}
	_, list, _ := strings.Cut(text, from)
	list, _, found := strings.Cut(list, to)
	if !found {
		t.Fatalf("%s 里 %q 之后没有 %q", path, from, to)
	}
	var reasons []string
	for _, match := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(list, -1) {
		reasons = append(reasons, strings.ReplaceAll(match[1], "<计划给出的原因>", "<原因>"))
	}
	slices.Sort(reasons)
	return reasons
}

// TestEndMarkerSkipReasonsDocumented “抗截断 | 不加结束标记：<原因>”的原因，docs/logging.md 与 docs/protocol.md 列出的要与 endMarkerSkipReason
// 会返回的完全相同：不缺，也不留着代码已经不写的（官网续写计划改为照常加标记之后，docs/protocol.md 仍把它列为原因）
func TestEndMarkerSkipReasonsDocumented(t *testing.T) {
	source := repoFile(t, "internal/aistudio/end_marker.go")
	_, body, found := strings.Cut(source, "\nfunc endMarkerSkipReason(")
	if !found {
		t.Fatal("aistudio/end_marker.go 里没有 endMarkerSkipReason")
	}
	body, _, _ = strings.Cut(body, "\n}\n")
	var want []string
	for _, match := range regexp.MustCompile(`(?m)^\t+return (.+), true$`).FindAllStringSubmatch(body, -1) {
		reason := match[1]
		if reason == `""` {
			continue
		}
		if !strings.HasPrefix(reason, `"`) {
			constant := regexp.MustCompile(`(?m)^\t` + regexp.QuoteMeta(reason) + `\s+= (".+")$`).FindStringSubmatch(source)
			if constant == nil {
				t.Fatalf("aistudio/end_marker.go 里没有常量 %s", reason)
			}
			reason = constant[1]
		}
		want = append(want, strings.Trim(strings.ReplaceAll(reason, `" + planSkip + "`, "<原因>"), `"`))
	}
	slices.Sort(want)
	if len(want) < 2 {
		t.Fatalf("没有从 endMarkerSkipReason 读出原因：%q", want)
	}
	for _, doc := range []struct{ path, from, to string }{
		{"docs/logging.md", "| `抗截断 \\| 不加结束标记：<原因>` | INFO | 范围内不加，原因：", " |\n"},
		{"docs/protocol.md", "`抗截断 | 不加结束标记：<原因>`（INFO；原因为 ", "），同一句每请求最多一行"},
	} {
		if got := docReasons(t, doc.path, doc.from, doc.to); !slices.Equal(got, want) {
			t.Errorf("%s 列出的不加结束标记的原因与代码不一致：\n文档 %q\n代码 %q", doc.path, got, want)
		}
	}
}
