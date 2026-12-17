package api

import (
	"encoding/base64"
	"reflect"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestAssistantImagePartsSVGText assistant 正文里 Markdown data URI 形式的 SVG：svgText 为真（Gemini 原生与 OpenAI Chat 入口）时拆成 ```svg
// 源码文字 part，围栏代码与行内代码里的不拆，超过上限的不拆，同一段里的 PNG 照旧拆成图片，声明为 SVG 而数据是 PNG 的照旧按 PNG 拆；
// svgText 为假（Messages 入口）时与原先相同：SVG 留在原文本里，能拆的图片照拆
func TestAssistantImagePartsSVGText(t *testing.T) {
	encode := base64.StdEncoding.EncodeToString
	svg := "![logo](data:image/svg+xml;base64," + encode([]byte(svgHistorySample)) + ")"
	xml := "![logo](data:image/svg+xml;base64," + encode([]byte(svgHistoryXMLSample)) + ")"
	oversize := "![big](data:image/svg+xml;base64," + encode(svgHistoryOversize(1)) + ")"
	svgPNG := "![x](data:image/svg+xml;base64," + encode(testImage) + ")"
	png := testImageMarkdown()
	pngPart := "inline:image/png:" + sha256Hex(testImage)[:8]
	for _, test := range []struct {
		name, text string
		// want、wantPlain 为 svgText 为真、为假时的拆分结果（describeParts 以 | 连接），为空时期望不拆
		want, wantPlain string
	}{
		{name: "SVG", text: "看 " + svg, want: "text:看 |" + svgFence(svgHistorySample)},
		{name: "XML 声明的 SVG", text: xml + " 完", want: svgFence(svgHistoryXMLSample) + "|text: 完"},
		{name: "两段 SVG", text: svg + "\n" + xml, want: svgFence(svgHistorySample) + "|text:\n|" + svgFence(svgHistoryXMLSample)},
		{name: "围栏代码里的", text: "写法：\n```markdown\n" + svg + "\n```\n"},
		{name: "行内代码里的", text: "写法 `" + svg + "` 即可"},
		{name: "超过上限的", text: "看 " + oversize},
		{
			name: "同一段里的 PNG", text: png + "\n" + svg,
			want: pngPart + "|text:\n|" + svgFence(svgHistorySample), wantPlain: pngPart + "|text:\n" + svg,
		},
		{name: "声明为 SVG 的 PNG", text: "看 " + svgPNG, want: "text:看 |" + pngPart, wantPlain: "text:看 |" + pngPart},
	} {
		for _, svgText := range []bool{true, false} {
			want := test.want
			if !svgText {
				want = test.wantPlain
			}
			parts, ok := assistantImageParts(test.text, svgText)
			if got := strings.Join(describeParts(parts), "|"); got != want || ok != (want != "") {
				t.Errorf("%s（svgText=%v）：= %.300q %v，期望 %.300q", test.name, svgText, got, ok, want)
			}
			for _, part := range parts {
				if strings.HasPrefix(part.Text, "```svg") && part.InlineData != nil {
					t.Errorf("%s：源码文字 part 不应带内联数据", test.name)
				}
			}
		}
	}
}

// TestRestoreAssistantInlineImagesSVGText 思考签名留在拆出的第一个 part 上（含拆成源码文字的 SVG），思考 part 不拆；svgText 为假时
// 只有 SVG 的文本 part 原样保留（返回原切片），与原先相同
func TestRestoreAssistantInlineImagesSVGText(t *testing.T) {
	svg := "![logo](data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte(svgHistorySample)) + ")"
	parts := []aistudio.Part{
		{Text: svg + " 好了", ThoughtSignature: "sig-1"},
		{Text: svg, Thought: true},
	}
	got := restoreAssistantInlineImages(parts, true)
	want := []aistudio.Part{
		{Text: "```svg\n" + svgHistorySample + "\n```", ThoughtSignature: "sig-1"},
		{Text: " 好了"},
		{Text: svg, Thought: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("svgText=true：%q", describeParts(got))
	}
	if parts[0].Text != svg+" 好了" {
		t.Fatal("不应修改调用方的切片")
	}
	if plain := restoreAssistantInlineImages(parts, false); &plain[0] != &parts[0] || !reflect.DeepEqual(plain, parts) {
		t.Fatalf("svgText=false 时 SVG 应原样留在文本里：%q", describeParts(plain))
	}
}
