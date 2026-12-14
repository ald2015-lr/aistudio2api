package aistudio

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAutoHoldHintDocExamples 核对 README 两份、.env.example 与管理页帮助文字里举例的“扣住思考的字眼”（docs/auto-tools.md 4.8）：举出的每个词单独
// 出现就命中 autoHoldHints（读者照着写流式请求，思考才会被扣住、模型调工具时才能兜底），文档写明不算的写法单独出现不命中；举例的原文在各文件里
// 逐字出现（改了举例要同步这张表，改了提示词表要同步文档）。第 2 段第一轮修复复查：原先举例的“查”“最新”“链接”、searching、links、calculation
// 单独都不命中
func TestAutoHoldHintDocExamples(t *testing.T) {
	const zhExamples = "搜、查一下、最新消息、新闻、天气、价格、代码、计算"
	examples := strings.Split(zhExamples, "、")
	examples = append(examples, "search", "look up", "news", "weather", "price", "prices", "code", "calculate", "compute",
		"http://example.com", "https://example.com/a", "www.example.com")
	for _, text := range examples {
		if got := autoHoldHints(text); len(got) == 0 {
			t.Errorf("文档举例的 %q 单独出现应命中扣住思考的提示词表", text)
		}
	}
	for _, text := range []string{"查", "最新", "链接", "searching", "links", "calculation"} {
		if got := autoHoldHints(text); len(got) != 0 {
			t.Errorf("文档写明单独不算的 %q 命中了提示词表 %v（同步 README 两份与 .env.example）", text, got)
		}
	}
	docs := map[string][]string{
		"README.md":    {"“" + zhExamples + "”这类查资料字眼或 `http(s)://`、`www.` 网址时（单独的“查”“最新”“链接”不算"},
		".env.example": {"“" + zhExamples + "”这类字眼或 http(s)://、www. 网址的流式请求", "单独的“查”“最新”“链接”不算"},
		"README_en.md": {
			"\"搜, 查一下, 最新消息, 新闻, 天气, 价格, 代码, 计算\", search, look up, news, weather, price(s), code, calculate/compute, or an `http(s)://` or `www.` address",
			"\"searching\", \"links\" or \"calculation\" alone do not count",
		},
		"web/src/i18n.ts": {
			"“" + zhExamples + "”这类字眼或 http(s)://、www. 网址的流式请求",
			"words such as search, look up, news, weather, price, code, calculate or compute, or an http(s):// or www. address",
		},
	}
	for path, fragments := range docs {
		data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(path)))
		if err != nil {
			t.Fatalf("读取 %s: %v", path, err)
		}
		for _, fragment := range fragments {
			if !strings.Contains(string(data), fragment) {
				t.Errorf("%s 没有写 %q", path, fragment)
			}
		}
		for _, wrong := range []string{"搜、查、最新", "搜, 查, 最新", "mentions searching"} {
			if strings.Contains(string(data), wrong) {
				t.Errorf("%s 仍举例 %q（单独的“查”“最新”、searching 不命中提示词表）", path, wrong)
			}
		}
	}
}
