package config

import (
	"strings"
	"testing"
	"time"
)

// imageDocsSection 返回 text 里标题行 heading 到下一个同级或更高级标题之前的内容；没有这一节时测试失败
func imageDocsSection(t *testing.T, name, text, heading string) string {
	t.Helper()
	_, section, ok := strings.Cut(text, "\n"+heading+"\n")
	if !ok {
		t.Fatalf("%s 没有 %q 一节", name, heading)
	}
	level := strings.IndexByte(heading, ' ')
	for depth := 2; depth <= level; depth++ {
		section, _, _ = strings.Cut(section, "\n"+strings.Repeat("#", depth)+" ")
	}
	return section
}

// TestImageTimeoutDocs 核对 Nano Banana 3“图片格式、分辨率与超时”的说明（只读文件，不联网）：两份 README 写的两个期限的默认值与 Default() 相同，
// 出自公开 API 的说法在同一条里写明是哪一套文档（AI Studio 网页是否一样没有证实），docs/protocol.md 有两套文档的原文与钉住本服务行为的两个测试名；
// 会让人打开 FIRST_EVENT_TIMEOUT 的几处（配置表、.env.example、管理页的帮助文字）都写明同一张图会重复生成。引用的两句日志由 docs/protocol.md 写的
// internal/app 那个测试核对
func TestImageTimeoutDocs(t *testing.T) {
	defaults := Default()
	if defaults.RequestTimeout != 5*time.Minute || defaults.FirstEventTimeout != 0 {
		t.Fatalf("默认值变了（REQUEST_TIMEOUT=%s，FIRST_EVENT_TIMEOUT=%s）：同步两份 README、docs/protocol.md 的这一节与这个测试", defaults.RequestTimeout, defaults.FirstEventTimeout)
	}
	const gemini, cloud, geminiEN, cloudEN = "Gemini API 文档", "Google Cloud 文档", "Gemini API docs", "Google Cloud docs"
	for _, doc := range []struct {
		name, heading, anchor, unconfirmed string
		links                              int
		// lines 为要在同一行里出现的几段：前一段认出是哪一条，其余为出处或数值
		lines [][]string
	}{
		{"README.md", "#### 图片格式、分辨率与超时", "](#图片格式分辨率与超时)", "是否一样没有证实", 6, [][]string{
			{"**不透明的图通常是 JPEG", gemini, "不要写死 `.png`"},
			{"**要 `png` 不会变成无损**", gemini},
			{"**本机转换会去掉图片文件里的元数据**", "C2PA", cloud, "SynthID", gemini},
			{"**不写尺寸时出 2K，公开 API 是 1K**（" + gemini, gemini + "：1K 为 1120"},
			{"尺寸写 `auto`**", cloud},
			{"**要固定画幅就写明宽高比**", gemini, cloud},
			{"4K、8K、放大与分层 SVG 可能要几分钟", "300 秒", "两份文档都有"},
			{"| `REQUEST_TIMEOUT` |", "默认 5 分钟", "本服务首事件前期限"},
			{"| `FIRST_EVENT_TIMEOUT` |", "保持 `0`", "重复生成", "上游首事件超时"},
			{"80～155 MB", cloud},
		}},
		{"README_en.md", "#### Image Format, Resolution and Timeouts", "](#image-format-resolution-and-timeouts)", "is unconfirmed", 6, [][]string{
			{"**Opaque images are usually JPEG", geminiEN, "instead of assuming `.png`"},
			{"**Asking for `png` does not make the image lossless**", geminiEN},
			{"**Local conversion removes the metadata in the image file**", "C2PA", cloudEN, "SynthID", geminiEN},
			{"**Without a size you get 2K; the public API gives 1K** (" + geminiEN, geminiEN + ": 1120 for 1K"},
			{"set the size to `auto`**", cloudEN},
			{"**Set the aspect ratio when the shape matters**", geminiEN, cloudEN},
			{"4K, 8K, upscale and layered SVG can take several minutes", "300 seconds", "both documents"},
			{"| `REQUEST_TIMEOUT` |", "5 minutes by default", "本服务首事件前期限"},
			{"| `FIRST_EVENT_TIMEOUT` |", "Keep it at `0`", "generated repeatedly", "上游首事件超时"},
			{"80 to 155 MB", cloudEN},
		}},
	} {
		text := repoFile(t, doc.name)
		section := imageDocsSection(t, doc.name, text, doc.heading)
		if !strings.Contains(section, doc.unconfirmed) {
			t.Errorf("%s 的这一节没有写明 AI Studio 网页是否一样没有证实", doc.name)
		}
		if got := strings.Count(text, doc.anchor); got < doc.links {
			t.Errorf("%s 指向这一节的链接有 %d 处，期望至少 %d 处（各接口的字段说明、配置表与 504 的排查表）", doc.name, got, doc.links)
		}
		for _, wants := range doc.lines {
			found := false
			for line := range strings.Lines(section) {
				if !strings.Contains(line, wants[0]) {
					continue
				}
				found = true
				for _, want := range wants[1:] {
					if !strings.Contains(line, want) {
						t.Errorf("%s 里 %q 一条没有写 %q", doc.name, wants[0], want)
					}
				}
			}
			if !found {
				t.Errorf("%s 的这一节没有 %q", doc.name, wants[0])
			}
		}
	}

	protocol := imageDocsSection(t, "docs/protocol.md", repoFile(t, "docs/protocol.md"), "### 图片格式、分辨率与超时（NB3）")
	for _, want := range []string{
		"没有一页说明 AI Studio 网页协议是否一样", "and `image/jpeg` for opaque outputs", "automatically digitally signed by Google LLC", "“`1K` (default), `2K`, `4K`, and `8K` output resolutions”",
		"Configure a client timeout of 300 seconds or higher", "80 MB to 155 MB", "`TestConvertImageEventsMetadata`", "`TestNB3FirstEventTimeoutRepeatsImage`", "`REQUEST_TIMEOUT`（默认 `5m`）", "`FIRST_EVENT_TIMEOUT`（默认 `0`，关闭）",
	} {
		if !strings.Contains(protocol, want) {
			t.Errorf("docs/protocol.md 的这一节没有写 %q", want)
		}
	}
	for name, test := range map[string]string{
		"internal/api/image_convert_test.go":     "func TestConvertImageEventsMetadata(",
		"internal/app/image_first_event_test.go": "func TestNB3FirstEventTimeoutRepeatsImage(",
	} {
		if !strings.Contains(repoFile(t, name), test) {
			t.Errorf("%s 里没有 docs/protocol.md 引用的测试 %s", name, test)
		}
	}

	// 会让人打开 FIRST_EVENT_TIMEOUT 的几处
	for _, place := range []struct {
		name, line string
		wants      []string
	}{
		{"README.md", "| `FIRST_EVENT_TIMEOUT` | `0`（关闭） |", []string{"同一张图会重复生成", "](#图片格式分辨率与超时)"}},
		{"README_en.md", "| `FIRST_EVENT_TIMEOUT` | `0` (disabled) |", []string{"the same image is generated repeatedly", "](#image-format-resolution-and-timeouts)"}},
		{".env.example", "# Nano Banana 3 的 4K、8K、放大与分层 SVG", []string{"同一张图会重复生成", "建议保持关闭"}},
		{"web/src/i18n.ts", "每次尝试从向上游发送起等待第一个上游事件的上限", []string{"Nano Banana 3", "同一张图会重复生成"}},
		{"web/src/i18n.ts", "How long each attempt waits for its first upstream event after sending upstream", []string{"Nano Banana 3", "the same image is generated repeatedly"}},
		{"docs/logging.md", "写入\"上游首事件超时\"并换号重试", []string{"同一张图从头再来", "(protocol.md#图片格式分辨率与超时nb3)"}},
	} {
		_, rest, ok := strings.Cut(repoFile(t, place.name), place.line)
		rest, _, _ = strings.Cut(rest, "\n")
		for _, want := range place.wants {
			if !ok || !strings.Contains(rest, want) {
				t.Errorf("%s 里 %q 一处没有写 %q", place.name, place.line, want)
			}
		}
	}
}
