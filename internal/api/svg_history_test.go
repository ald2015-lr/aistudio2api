package api

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 对话历史里模型生成过的 SVG 改为源码文字（见 svg_history.go）

const (
	// svgHistorySample 为测试用的一小段 SVG 源码
	svgHistorySample = `<svg width="4" height="4"><rect width="4" height="4" fill="#33aa77"/></svg>`
	// svgHistoryXMLSample 为带 XML 声明的 SVG 源码
	svgHistoryXMLSample = `<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<svg viewBox="0 0 2 2"/>`
	// svgHistoryControlSample 为带控制字符的 SVG：解析时判不成文本，类型仍为 image/svg+xml（共用过滤原先去掉并写 WARN）
	svgHistoryControlSample = "<svg>\x01<g/></svg>"
	// svgHistoryMxfileSample 为根元素不是 svg 的 XML 文档（draw.io 的 mxfile）：以 <?xml 开头、正文里有 <svg，不是 SVG
	svgHistoryMxfileSample = `<?xml version="1.0"?><mxfile><diagram><svg/></diagram></mxfile>`
)

// svgHistoryOversize 返回比上限多 extra 字节的 SVG 源码（extra 为 0 时恰好等于上限）
func svgHistoryOversize(extra int) []byte {
	head := []byte(`<svg>`)
	tail := []byte(`</svg>`)
	body := bytes.Repeat([]byte("a"), svgHistoryTextLimit+extra-len(head)-len(tail))
	return slices.Concat(head, body, tail)
}

// svgFence 为 SVG 源码改成的文字 part 在 describeParts 里的写法
func svgFence(source string) string {
	return "text:```svg\n" + source + "\n```"
}

// TestSVGHistorySource 判断规则：类型为 image/svg+xml 或 text/plain（可带参数），去掉 BOM 与前后空白后以 <svg 或 <?xml 开头且第一个元素
// 是 svg（跳过 XML 声明、处理指令、注释与 DOCTYPE，<svg 后紧跟空白、> 或 /），合法 UTF-8，不超过 256 KiB（恰好 256 KiB 的算）；返回去掉
// BOM 与前后空白的源码。根元素不是 svg 的 XML 文档（mxfile、XHTML）不算
func TestSVGHistorySource(t *testing.T) {
	exact := svgHistoryOversize(0)
	if len(exact) != svgHistoryTextLimit || svgHistoryTextLimit != 256<<10 {
		t.Fatalf("测试前提：上限 %d、样本 %d 字节", svgHistoryTextLimit, len(exact))
	}
	// prolog 为 svg 元素之前带处理指令、注释与带内部子集的 DOCTYPE 的写法：引号里的 ]、子集里的 >、子集注释里的单引号与 ] 都不算 DOCTYPE 结束
	prolog := `<?xml version="1.0"?>` + "\n<!-- 生成 -->\n" + `<?xml-stylesheet href="a.css"?>` + "\n" +
		`<!DOCTYPE svg PUBLIC "-//W3C//DTD SVG 1.1//EN" "svg11.dtd" [` + "\n" + `<!ENTITY a "x]>y">` + "\n<!-- it's ] > -->\n]>\n" +
		`<svg viewBox="0 0 1 1"/>`
	for _, test := range []struct {
		name, mime string
		data       []byte
		want       string
		ok         bool
	}{
		{name: "SVG", mime: "image/svg+xml", data: []byte(svgHistorySample), want: svgHistorySample, ok: true},
		{name: "带参数与大写类型", mime: "Image/SVG+XML; charset=utf-8", data: []byte(svgHistorySample), want: svgHistorySample, ok: true},
		{name: "解析时已改成 text/plain", mime: "text/plain", data: []byte(svgHistorySample), want: svgHistorySample, ok: true},
		{name: "XML 声明", mime: "image/svg+xml", data: []byte(svgHistoryXMLSample), want: svgHistoryXMLSample, ok: true},
		{name: "BOM 与前后空白", mime: "text/plain; charset=utf-8", data: []byte("\uFEFF \n\t" + svgHistorySample + "\n\n"), want: svgHistorySample, ok: true},
		{name: "控制字符", mime: "image/svg+xml", data: []byte(svgHistoryControlSample), want: svgHistoryControlSample, ok: true},
		{name: "恰好 256 KiB", mime: "image/svg+xml", data: exact, want: string(exact), ok: true},
		{name: "超过 256 KiB", mime: "image/svg+xml", data: svgHistoryOversize(1)},
		{name: "超过 256 KiB 的 text/plain", mime: "text/plain", data: svgHistoryOversize(1)},
		{name: "声明为 SVG 的 PNG", mime: "image/svg+xml", data: modelMediaPNG},
		{name: "其他类型", mime: "application/xml", data: []byte(svgHistorySample)},
		{name: "图片类型", mime: "image/png", data: []byte(svgHistorySample)},
		{name: "text/html", mime: "text/html", data: []byte(svgHistorySample)},
		{name: "写法不合规的类型", mime: "image/svg+xml;;", data: []byte(svgHistorySample)},
		{name: "普通文本", mime: "text/plain", data: []byte("notes about <svg> tags")},
		{name: "没有 svg 元素的 XML", mime: "text/plain", data: []byte(`<?xml version="1.0"?><note/>`)},
		{name: "HTML", mime: "text/plain", data: []byte("<html><body><svg/></body></html>")},
		{name: "处理指令、注释与 DOCTYPE 之后的 svg", mime: "image/svg+xml", data: []byte(prolog), want: prolog, ok: true},
		{name: "svg 后紧跟换行", mime: "text/plain", data: []byte("<svg\nwidth=\"1\"/>"), want: "<svg\nwidth=\"1\"/>", ok: true},
		{name: "根元素不是 svg 的 XML", mime: "text/plain", data: []byte(svgHistoryMxfileSample)},
		{name: "声明为 SVG、根元素不是 svg", mime: "image/svg+xml", data: []byte(svgHistoryMxfileSample)},
		{name: "XHTML", mime: "text/plain", data: []byte(`<?xml version="1.0"?><!DOCTYPE html><html><body><svg/></body></html>`)},
		{name: "名字以 svg 开头的其他元素", mime: "text/plain", data: []byte("<svgx/>")},
		{name: "XML 声明后名字以 svg 开头的其他元素", mime: "text/plain", data: []byte(`<?xml version="1.0"?><svg-doc><svg/></svg-doc>`)},
		{name: "只有 <svg", mime: "image/svg+xml", data: []byte("<svg")},
		{name: "XML 声明没有结束", mime: "text/plain", data: []byte(`<?xml version="1.0"<svg/>`)},
		{name: "注释没有结束", mime: "text/plain", data: []byte(`<?xml version="1.0"?><!-- <svg/>`)},
		{name: "DOCTYPE 没有结束", mime: "text/plain", data: []byte(`<?xml version="1.0"?><!DOCTYPE svg [ <svg/>`)},
		{name: "以注释开头", mime: "image/svg+xml", data: []byte("<!-- c --><svg/>")},
		{name: "不是合法 UTF-8", mime: "image/svg+xml", data: append([]byte("<svg>"), 0xff, 0xfe)},
		{name: "空数据", mime: "image/svg+xml"},
	} {
		source, ok := svgHistorySource(test.mime, test.data)
		if ok != test.ok || source != test.want {
			t.Errorf("%s：= (%.80q, %v)，期望 (%.80q, %v)", test.name, source, ok, test.want, test.ok)
		}
	}
}

// TestSVGHistoryAsText 只改模型消息里内联数据形式的 SVG：换成 ```svg 源码文字 part（带签名的保留签名，不再有内联数据），从本服务链接
// 恢复出来的同样改；PNG 预览、超过上限的、声明为 SVG 而数据是 PNG 的、思考与工具结果里取出的不动，用户消息与工具结果消息里的不动；
// 返回改写个数；不改动传入的历史；没有要改的时原样返回传入的切片
func TestSVGHistoryAsText(t *testing.T) {
	svg := []byte(svgHistorySample)
	oversize := svgHistoryOversize(1)
	signed := inlinePart("image/svg+xml", svg)
	signed.ThoughtSignature = "sig-svg"
	restored := inlinePart("image/svg+xml", []byte(svgHistoryXMLSample))
	restored.RestoredLink, restored.RestoredText = true, "![image](/media/x.svg)"
	thought := inlinePart("image/svg+xml", svg)
	thought.Thought = true
	fromTool := inlinePart("image/svg+xml", svg)
	fromTool.FromToolResult = true
	contents := []aistudio.Content{
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "画一个"}, inlinePart("image/svg+xml", svg)}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{Text: "好了"}, signed, inlinePart("image/png", modelMediaPNG)}},
		{Role: aistudio.RoleTool, Parts: []aistudio.Part{{FunctionResult: &aistudio.FunctionResult{Name: "f"}}, inlinePart("text/plain", svg)}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{
			restored, inlinePart("text/plain", svg), inlinePart("image/svg+xml", oversize), inlinePart("image/svg+xml", modelMediaPNG),
			thought, fromTool,
		}},
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "继续"}}},
	}
	original := cloneContentsDeep(contents)

	got, converted := svgHistoryAsText(contents)
	if converted != 3 {
		t.Fatalf("改写个数 = %d，期望 3", converted)
	}
	want := "user[text:画一个|inline:image/svg+xml:" + mediaHash(svg) + "] " +
		"assistant[text:好了|" + svgFence(svgHistorySample) + "+sig:sig-svg|inline:image/png:" + mediaHash(modelMediaPNG) + "] " +
		"tool[|inline:text/plain:" + mediaHash(svg) + "] " +
		"assistant[" + svgFence(svgHistoryXMLSample) + "|" + svgFence(svgHistorySample) + "|inline:image/svg+xml:" + mediaHash(oversize) +
		"|inline:image/svg+xml:" + mediaHash(modelMediaPNG) + "|inline:image/svg+xml:" + mediaHash(svg) + "|inline:image/svg+xml:" + mediaHash(svg) + "] " +
		"user[text:继续]"
	if described := describeContents(got); described != want {
		t.Fatalf("改写后的历史\n%s\n期望\n%s", described, want)
	}
	for _, part := range []aistudio.Part{got[1].Parts[1], got[3].Parts[0], got[3].Parts[1]} {
		if part.InlineData != nil || part.RestoredLink || part.RestoredText != "" || part.Thought || part.File != nil {
			t.Fatalf("改成的文字 part 不应再带内联数据或链接标记：%+v", part)
		}
	}
	if !reflect.DeepEqual(contents, original) {
		t.Fatal("不应改动传入的历史")
	}
	if &got[0] == &contents[0] || &got[1].Parts[0] == &contents[1].Parts[0] {
		t.Fatal("改到的历史与消息应复制后再改")
	}

	plain := []aistudio.Content{contents[0], contents[2], {Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{Text: "没有 SVG"}}}}
	if same, count := svgHistoryAsText(plain); count != 0 || &same[0] != &plain[0] {
		t.Fatalf("没有要改的时应原样返回传入的切片：%d", count)
	}
}

// TestConvertSVGHistoryNotes convertSVGHistory 只在改了 SVG 时写一行 INFO（接在已有说明之后）、换上改写后的历史；历史里没有可改的模型轮
// SVG 时（用户消息里的 SVG、工具结果里的 text/plain SVG、模型轮的 PNG、超过上限的 SVG、根元素不是 svg 的 XML）请求原样不动、不写说明，
// 其他请求的请求日志与改之前相同
func TestConvertSVGHistoryNotes(t *testing.T) {
	svg := []byte(svgHistorySample)
	contents := []aistudio.Content{
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "画一个"}, inlinePart("image/svg+xml", svg)}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{
			{Text: "好了"}, inlinePart("image/png", modelMediaPNG), inlinePart("image/svg+xml", svgHistoryOversize(1)),
			inlinePart("text/plain", []byte(svgHistoryMxfileSample)),
		}},
		{Role: aistudio.RoleTool, Parts: []aistudio.Part{{FunctionResult: &aistudio.FunctionResult{Name: "f"}}, inlinePart("text/plain", svg)}},
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "继续"}}},
	}
	original := cloneContentsDeep(contents)
	request := aistudio.GenerateRequest{Contents: contents}
	convertSVGHistory(&request)
	if request.InfoNotes != nil || request.Notes != nil {
		t.Fatalf("没有可改的 SVG 时不应写说明：%q %q", request.InfoNotes, request.Notes)
	}
	if &request.Contents[0] != &contents[0] || !reflect.DeepEqual(request.Contents, original) {
		t.Fatalf("没有可改的 SVG 时历史应原样不动：%s", describeContents(request.Contents))
	}

	converted := slices.Clone(contents)
	converted[1].Parts = append(slices.Clone(converted[1].Parts), inlinePart("text/plain", svg))
	request = aistudio.GenerateRequest{Contents: converted, InfoNotes: []string{"已有说明"}}
	convertSVGHistory(&request)
	if !slices.Equal(request.InfoNotes, []string{"已有说明", "模型历史里有 1 个 SVG 改为源码文字发送"}) || request.Notes != nil {
		t.Fatalf("改了 SVG 时的说明 = %q %q", request.InfoNotes, request.Notes)
	}
	if parts := request.Contents[1].Parts; parts[len(parts)-1].Text != svgHistoryText(svgHistorySample) {
		t.Fatalf("改了 SVG 时应换上改写后的历史：%s", describeContents(request.Contents))
	}
}

// TestSVGHistoryLeavesRestToSharedFilter 不改的交给之后的共用过滤照旧处理：超过上限的 image/svg+xml 去掉并写 WARN，声明为 SVG 而数据是
// PNG 的按文件头改成 image/png
func TestSVGHistoryLeavesRestToSharedFilter(t *testing.T) {
	oversize := svgHistoryOversize(1)
	contents := []aistudio.Content{
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "画"}}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{
			{Text: "好了"}, inlinePart("image/svg+xml", oversize), inlinePart("image/svg+xml", modelMediaPNG),
		}},
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "继续"}}},
	}
	converted, count := svgHistoryAsText(contents)
	if count != 0 {
		t.Fatalf("超过上限与数据是 PNG 的不应改写：%d", count)
	}
	normalized, _, dropped := normalizeTurnSplits(converted)
	if got := describeContents(normalized); got != "user[text:画] assistant[text:好了|inline:image/png:"+mediaHash(modelMediaPNG)+"] user[text:继续]" {
		t.Fatalf("共用过滤后 = %s", got)
	}
	if note := modelMediaDroppedNote(dropped); !strings.Contains(note, "模型历史里有 1 个上游不接受的内联媒体") || !strings.Contains(note, "类型=image/svg+xml 1") {
		t.Fatalf("超过上限的 SVG 应由共用过滤去掉并写 WARN：%q", note)
	}
}

// svgHistoryInfoNotes 返回请求说明里改写 SVG 的那些行
func svgHistoryInfoNotes(notes []string) []string {
	var matched []string
	for _, note := range notes {
		if strings.Contains(note, "SVG 改为源码文字") {
			matched = append(matched, note)
		}
	}
	return matched
}

// TestSVGHistoryGeminiAndCount Gemini 原生入口（generateContent、streamGenerateContent 与 countTokens）：model 轮内联数据形式的 SVG（解析时
// 改成 text/plain 的与仍为 image/svg+xml 的）改成源码文字，签名保留，PNG 预览照常作为图片；中转转成的 Markdown SVG 同样改成源码文字；
// 超过上限的照旧（text/plain 内联）；用户消息里的 SVG 不动。请求说明一行 INFO（只计内联数据形式的），没有去掉媒体的 WARN；countTokens
// 计数的内容与生成请求发出的相同。模型轮没有 SVG 的请求（根元素不是 svg 的 XML 文档照旧按 text/plain 内联）原样发送、不写这行说明
func TestSVGHistoryGeminiAndCount(t *testing.T) {
	service := &mediaFilterService{}
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	b64 := base64.StdEncoding.EncodeToString
	inline := func(mimeType string, data []byte) map[string]any {
		return map[string]any{"inlineData": map[string]any{"mimeType": mimeType, "data": b64(data)}}
	}
	signedSVG := inline("image/svg+xml", []byte(svgHistorySample))
	signedSVG["thoughtSignature"] = "sig-svg"
	oversize := svgHistoryOversize(1)
	markdown := "![image](data:image/svg+xml;base64," + b64([]byte(svgHistoryXMLSample)) + ")"
	body := mustJSONText(t, map[string]any{"contents": []any{
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "画一个"}, inline("image/svg+xml", []byte(svgHistorySample))}},
		map[string]any{"role": "model", "parts": []any{
			map[string]any{"text": "好了"}, signedSVG, inline("image/png", modelMediaPNG), inline("image/svg+xml", []byte(svgHistoryControlSample)),
		}},
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "改一下"}}},
		map[string]any{"role": "model", "parts": []any{map[string]any{"text": "上一版 " + markdown}, inline("image/svg+xml", oversize)}},
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "继续"}}},
	}})
	want := "user[text:画一个|inline:text/plain:" + mediaHash([]byte(svgHistorySample)) + "] " +
		"assistant[text:好了|" + svgFence(svgHistorySample) + "+sig:sig-svg|inline:image/png:" + mediaHash(modelMediaPNG) + "|" +
		svgFence(svgHistoryControlSample) + "] user[text:改一下] " +
		"assistant[text:上一版 |" + svgFence(svgHistoryXMLSample) + "|inline:text/plain:" + mediaHash(oversize) + "] user[text:继续]"

	// plain 的模型轮没有 SVG（只有 PNG 与声明为 application/xml、根元素不是 svg 的 XML 文档），用户消息里有：照原样发送（XML 文档照旧按
	// text/plain 内联），不写改成源码文字的说明
	plain := mustJSONText(t, map[string]any{"contents": []any{
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "画一个"}, inline("image/svg+xml", []byte(svgHistorySample))}},
		map[string]any{"role": "model", "parts": []any{
			map[string]any{"text": "好了"}, inline("image/png", modelMediaPNG), inline("application/xml", []byte(svgHistoryMxfileSample)),
		}},
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "继续"}}},
	}})
	plainWant := "user[text:画一个|inline:text/plain:" + mediaHash([]byte(svgHistorySample)) + "] " +
		"assistant[text:好了|inline:image/png:" + mediaHash(modelMediaPNG) + "|inline:text/plain:" + mediaHash([]byte(svgHistoryMxfileSample)) + "] " +
		"user[text:继续]"

	for _, path := range []string{"/v1beta/models/m:generateContent", "/v1beta/models/m:streamGenerateContent?alt=sse"} {
		service.last = nil
		if recorder := postJSON(t, handler, path, body, nil); recorder.Code != http.StatusOK || service.last == nil {
			t.Fatalf("%s：%d %s", path, recorder.Code, recorder.Body.String())
		}
		if got := describeContents(service.last.Contents); got != want {
			t.Fatalf("%s 发出的历史\n%s\n期望\n%s", path, got, want)
		}
		if notes := svgHistoryInfoNotes(service.last.InfoNotes); !slices.Equal(notes, []string{"模型历史里有 2 个 SVG 改为源码文字发送"}) {
			t.Fatalf("%s 的 INFO 说明 = %q", path, service.last.InfoNotes)
		}
		if notes := mediaDropNotes(service.last.Notes); len(notes) != 0 || len(svgHistoryInfoNotes(service.last.Notes)) != 0 {
			t.Fatalf("%s 不应写去掉媒体的 WARN：%q", path, service.last.Notes)
		}

		service.last = nil
		if recorder := postJSON(t, handler, path, plain, nil); recorder.Code != http.StatusOK || service.last == nil {
			t.Fatalf("%s 模型轮没有 SVG：%d %s", path, recorder.Code, recorder.Body.String())
		}
		if got := describeContents(service.last.Contents); got != plainWant {
			t.Fatalf("%s 模型轮没有 SVG 时发出的历史\n%s\n期望\n%s", path, got, plainWant)
		}
		if len(svgHistoryInfoNotes(service.last.InfoNotes)) != 0 || len(svgHistoryInfoNotes(service.last.Notes)) != 0 {
			t.Fatalf("%s 模型轮没有 SVG 时不应写改成源码文字的说明：%q %q", path, service.last.InfoNotes, service.last.Notes)
		}
	}

	if recorder := postJSON(t, handler, "/v1beta/models/m:countTokens", body, nil); recorder.Code != http.StatusOK || service.counted == nil {
		t.Fatalf("countTokens：%d %s", recorder.Code, recorder.Body.String())
	}
	if got := describeContents(service.counted.Contents); got != want {
		t.Fatalf("countTokens 计数的历史与生成请求不同\n%s\n期望\n%s", got, want)
	}
}

// TestSVGHistoryChat OpenAI Chat 入口（流式与非流式）：assistant 正文里的 Markdown SVG 与结构化 image_url 的 SVG data URI（解析时改成
// text/plain 的与判不成文本、仍为 image/svg+xml 的）都改成源码文字，不再把整段 Base64 当文字发回；用户消息里的不动；请求说明一行 INFO
// （只计内联数据形式的），没有去掉媒体的 WARN。模型轮没有 SVG 的请求原样发送、不写这行说明
func TestSVGHistoryChat(t *testing.T) {
	service := &recordingService{}
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	b64 := base64.StdEncoding.EncodeToString
	dataURI := "data:image/svg+xml;base64," + b64([]byte(svgHistorySample))
	for _, stream := range []bool{false, true} {
		service.last = nil
		body := mustJSONText(t, map[string]any{"model": "m", "stream": stream, "messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "照这个画"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURI}},
			}},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "text", "text": "画好了 ![image](" + dataURI + ")"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/svg+xml;base64," + b64([]byte(svgHistoryXMLSample))}},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/svg+xml;base64," + b64([]byte(svgHistoryControlSample))}},
			}},
			map[string]any{"role": "user", "content": "继续"},
		}})
		if recorder := postJSON(t, handler, "/v1/chat/completions", body, nil); recorder.Code != http.StatusOK || service.last == nil {
			t.Fatalf("stream=%v：%d %s", stream, recorder.Code, recorder.Body.String())
		}
		want := "user[text:照这个画|inline:text/plain:" + mediaHash([]byte(svgHistorySample)) + "] " +
			"assistant[text:画好了 |" + svgFence(svgHistorySample) + "|" + svgFence(svgHistoryXMLSample) + "|" + svgFence(svgHistoryControlSample) + "] user[text:继续]"
		if got := describeContents(service.last.Contents); got != want {
			t.Fatalf("stream=%v 发出的历史\n%s\n期望\n%s", stream, got, want)
		}
		if notes := svgHistoryInfoNotes(service.last.InfoNotes); !slices.Equal(notes, []string{"模型历史里有 2 个 SVG 改为源码文字发送"}) {
			t.Fatalf("stream=%v 的 INFO 说明 = %q", stream, service.last.InfoNotes)
		}
		// 判不成文本、仍为 image/svg+xml 的须在 prepareGenerate 之前改成源码文字：之后再改，共用过滤已把它去掉并写 WARN
		if notes := mediaDropNotes(service.last.Notes); len(notes) != 0 || len(svgHistoryInfoNotes(service.last.Notes)) != 0 {
			t.Fatalf("stream=%v 不应写去掉媒体的 WARN：%q", stream, service.last.Notes)
		}

		// 模型轮没有 SVG（只有 PNG），用户消息里有：照原样发送，不写改成源码文字的说明
		service.last = nil
		plain := mustJSONText(t, map[string]any{"model": "m", "stream": stream, "messages": []any{
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "照这个画"}, map[string]any{"type": "image_url", "image_url": map[string]any{"url": dataURI}},
			}},
			map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "text", "text": "画好了"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + b64(modelMediaPNG)}},
			}},
			map[string]any{"role": "user", "content": "继续"},
		}})
		if recorder := postJSON(t, handler, "/v1/chat/completions", plain, nil); recorder.Code != http.StatusOK || service.last == nil {
			t.Fatalf("stream=%v 模型轮没有 SVG：%d %s", stream, recorder.Code, recorder.Body.String())
		}
		plainWant := "user[text:照这个画|inline:text/plain:" + mediaHash([]byte(svgHistorySample)) + "] " +
			"assistant[text:画好了|inline:image/png:" + mediaHash(modelMediaPNG) + "] user[text:继续]"
		if got := describeContents(service.last.Contents); got != plainWant {
			t.Fatalf("stream=%v 模型轮没有 SVG 时发出的历史\n%s\n期望\n%s", stream, got, plainWant)
		}
		if len(svgHistoryInfoNotes(service.last.InfoNotes)) != 0 || len(svgHistoryInfoNotes(service.last.Notes)) != 0 {
			t.Fatalf("stream=%v 模型轮没有 SVG 时不应写改成源码文字的说明：%q %q", stream, service.last.InfoNotes, service.last.Notes)
		}
	}
}

// TestSVGHistoryOtherEntriesUnchanged Messages（含 count_tokens）、Responses 与 Interactions 入口带同样的 SVG 历史时发出的内容与改之前相同：
// 内容是文本的 SVG 照旧按 text/plain 内联，判不成文本的照旧去掉并写 WARN，正文里的 Markdown SVG 照旧当文字发送；不写改成源码文字的说明
func TestSVGHistoryOtherEntriesUnchanged(t *testing.T) {
	service := &mediaFilterService{}
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	b64 := base64.StdEncoding.EncodeToString
	svg := []byte(svgHistorySample)
	markdown := "画好了 ![image](data:image/svg+xml;base64," + b64(svg) + ")"
	want := []aistudio.Content{
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "画一个"}}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{Text: markdown}, {InlineData: &aistudio.Blob{MIME: "text/plain", Data: svg}}}},
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "继续"}}},
	}
	check := func(name string, contents []aistudio.Content, request *aistudio.GenerateRequest) {
		t.Helper()
		if !reflect.DeepEqual(contents, want) {
			t.Fatalf("%s 发出的历史与改之前不同：%s", name, describeContents(contents))
		}
		if request == nil {
			return
		}
		if notes := mediaDropNotes(request.Notes); len(notes) != 1 || !strings.Contains(notes[0], "类型=image/svg+xml 1") {
			t.Fatalf("%s 判不成文本的 SVG 应照旧去掉并写 WARN：%q", name, request.Notes)
		}
		if len(svgHistoryInfoNotes(request.InfoNotes)) != 0 || len(svgHistoryInfoNotes(request.Notes)) != 0 {
			t.Fatalf("%s 不应写改成源码文字的说明：%q %q", name, request.InfoNotes, request.Notes)
		}
	}

	anthropicImage := func(data []byte) map[string]any {
		return map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/svg+xml", "data": b64(data)}}
	}
	messages := mustJSONText(t, map[string]any{"model": "m", "max_tokens": 64, "messages": []any{
		map[string]any{"role": "user", "content": "画一个"},
		map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": markdown}, anthropicImage(svg), anthropicImage([]byte(svgHistoryControlSample)),
		}},
		map[string]any{"role": "user", "content": "继续"},
	}})
	headers := map[string]string{"Anthropic-Version": "2023-06-01"}
	if recorder := postJSON(t, handler, "/v1/messages", messages, headers); recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("messages：%d %s", recorder.Code, recorder.Body.String())
	}
	check("Messages", service.last.Contents, service.last)
	if recorder := postJSON(t, handler, "/v1/messages/count_tokens", messages, headers); recorder.Code != http.StatusOK || service.counted == nil {
		t.Fatalf("count_tokens：%d %s", recorder.Code, recorder.Body.String())
	}
	check("Messages count_tokens", service.counted.Contents, nil)

	service.last = nil
	responses := mustJSONText(t, map[string]any{"model": "m", "input": []any{
		map[string]any{"role": "user", "content": "画一个"},
		map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "output_text", "text": markdown},
			map[string]any{"type": "input_image", "image_url": "data:image/svg+xml;base64," + b64(svg)},
			map[string]any{"type": "input_image", "image_url": "data:image/svg+xml;base64," + b64([]byte(svgHistoryControlSample))},
		}},
		map[string]any{"role": "user", "content": "继续"},
	}})
	if recorder := postJSON(t, handler, "/v1/responses", responses, nil); recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("responses：%d %s", recorder.Code, recorder.Body.String())
	}
	check("Responses", service.last.Contents, service.last)

	service.last = nil
	interactionImage := func(data []byte) map[string]any {
		return map[string]any{"type": "image", "mime_type": "image/svg+xml", "data": b64(data)}
	}
	interactions := mustJSONText(t, map[string]any{"model": "m", "input": []any{
		map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "画一个"}}},
		map[string]any{"type": "model_output", "content": []any{
			map[string]any{"type": "text", "text": markdown}, interactionImage(svg), interactionImage([]byte(svgHistoryControlSample)),
		}},
		map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "继续"}}},
	}})
	if recorder := postJSON(t, handler, "/v1beta/interactions", interactions, nil); recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("interactions：%d %s", recorder.Code, recorder.Body.String())
	}
	check("Interactions", service.last.Contents, service.last)
}

// cloneContentsDeep 深复制历史（含 part 与内联数据），用来断言传入的历史没被改动
func cloneContentsDeep(contents []aistudio.Content) []aistudio.Content {
	cloned := slices.Clone(contents)
	for index := range cloned {
		cloned[index].Parts = slices.Clone(cloned[index].Parts)
		for partIndex, part := range cloned[index].Parts {
			if part.InlineData != nil {
				blob := *part.InlineData
				blob.Data = slices.Clone(blob.Data)
				cloned[index].Parts[partIndex].InlineData = &blob
			}
		}
	}
	return cloned
}
