package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"unsafe"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/mediastore"
)

// 模型历史里上游不接受的内联媒体（见 model_media_filter.go）

var (
	modelMediaPNG  = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0x21}, 64)...)
	modelMediaJPEG = append([]byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}, bytes.Repeat([]byte{0x31}, 64)...)
	modelMediaBMP  = append([]byte{'B', 'M', 58, 0, 0, 0, 0, 0, 0, 0, 54, 0, 0, 0, 40, 0, 0, 0}, bytes.Repeat([]byte{0x33}, 64)...)
	modelMediaTIFF = append([]byte("II*\x00\x08\x00\x00\x00"), bytes.Repeat([]byte{0x34}, 64)...)
	modelMediaGIF  = append([]byte("GIF89a\x01\x00\x01\x00"), bytes.Repeat([]byte{0x35}, 32)...)
	modelMediaAVIF = append([]byte("\x00\x00\x00\x1cftypavif\x00\x00\x00\x00avifmif1"), bytes.Repeat([]byte{0x36}, 64)...)
	modelMediaBin  = append([]byte{0x00, 0x01, 0x02, 0xfe, 0xff, 0x80}, bytes.Repeat([]byte{0x00, 0xee}, 32)...)
	modelMedia7z   = append([]byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c, 0x00, 0x04}, bytes.Repeat([]byte{0x00, 0x99}, 32)...)
	modelMediaMKV  = append([]byte{0x1a, 0x45, 0xdf, 0xa3, 0x01, 0x00, 0x00, 0x00}, bytes.Repeat([]byte{0x00, 0x88}, 32)...)
	modelMediaZip  = append([]byte{'P', 'K', 0x03, 0x04, 0x14, 0x00, 0x00, 0x00}, bytes.Repeat([]byte{0x00, 0x77}, 32)...)
	modelMediaPCM  = bytes.Repeat([]byte{0x00, 0x10, 0x00, 0xf0}, 32)
)

func inlinePart(mimeType string, data []byte) aistudio.Part {
	return aistudio.Part{InlineData: &aistudio.Blob{MIME: mimeType, Data: data}}
}

// mediaHash 为 describeParts 写的数据摘要
func mediaHash(data []byte) string {
	return sha256Hex(data)[:8]
}

// describeContents 把整段历史写成便于比较的文本：每条消息为 角色[part|part]，签名写成 sig:值
func describeContents(contents []aistudio.Content) string {
	var turns []string
	for _, content := range contents {
		var parts []string
		for _, part := range content.Parts {
			described := strings.Join(describeParts([]aistudio.Part{part}), "")
			if part.ThoughtSignature != "" {
				described += "+sig:" + part.ThoughtSignature
			}
			parts = append(parts, described)
		}
		turns = append(turns, string(content.Role)+"["+strings.Join(parts, "|")+"]")
	}
	return strings.Join(turns, " ")
}

// TestModelHistoryMediaRules 模型消息里每类内联媒体的处理：按文件头认得出的图片（含原项目表里没有的 BMP、TIFF）保留并改成标准 MIME，
// GIF 原样保留，表里的文本、音频、视频、压缩包与文档保留且 MIME 原样（带参数的也不改；AVI、WMV 的另一种写法 video/x-msvideo、video/x-ms-wmv
// 按表里的写法算、MIME 照样不改），其余（二进制、AVIF、7z、Matroska、空数据、写法不合规）去掉
func TestModelHistoryMediaRules(t *testing.T) {
	for _, test := range []struct {
		mime string
		data []byte
		want string // 保留时为发出的 MIME，去掉时为空
	}{
		{"image/png", modelMediaPNG, "image/png"},
		{"image/jpg", modelMediaJPEG, "image/jpeg"},
		{"IMAGE/JPEG", modelMediaJPEG, "image/jpeg"},
		{"application/octet-stream", modelMediaPNG, "image/png"},
		{"", modelMediaJPEG, "image/jpeg"},
		{"image/png", modelMediaJPEG, "image/jpeg"},
		{"image/bmp", modelMediaBMP, "image/bmp"},
		{"image/x-ms-bmp", modelMediaBMP, "image/bmp"},
		{"image/tiff", modelMediaTIFF, "image/tiff"},
		{"image/gif", modelMediaGIF, "image/gif"},
		{"application/octet-stream", modelMediaGIF, "application/octet-stream"},
		{"text/plain", []byte("hello"), "text/plain"},
		{"text/x-python; charset=utf-8", []byte("print(1)"), "text/x-python; charset=utf-8"},
		{"audio/L16;codec=pcm;rate=24000", modelMediaPCM, "audio/L16;codec=pcm;rate=24000"},
		{"audio/wav", modelMediaPCM, "audio/wav"},
		{"video/mp4", modelMediaBin, "video/mp4"},
		{"video/avi", modelMediaBin, "video/avi"},
		{"video/x-msvideo", modelMediaBin, "video/x-msvideo"},
		{"VIDEO/X-MS-WMV; codecs=wmv3", modelMediaBin, "VIDEO/X-MS-WMV; codecs=wmv3"},
		{"video/x-msvideo", nil, ""},
		{"application/zip", modelMediaZip, "application/zip"},
		{"application/vnd.openxmlformats-officedocument.wordprocessingml.document", modelMediaZip,
			"application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{"application/pdf", []byte("%PDF-1.7"), "application/pdf"},
		{"application/octet-stream", modelMediaBin, ""},
		{"image/avif", modelMediaAVIF, ""},
		{"application/x-7z-compressed", modelMedia7z, ""},
		{"video/x-matroska", modelMediaMKV, ""},
		{"audio/x-m4a", modelMediaBin, ""},
		{"image/gif", modelMediaBin, ""},
		{"image/bmp", []byte("not a bitmap"), ""},
		{"text/plain", nil, ""},
		{"video/mp4", nil, ""},
		{"audio/wav;", modelMediaPCM, "audio/wav;"},
		{"audio/wav; rate", modelMediaPCM, ""},
		{"not a type", modelMediaBin, ""},
	} {
		contents := []aistudio.Content{
			{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}},
			{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{Text: "答"}, inlinePart(test.mime, test.data)}},
		}
		result, _, dropped := dropModelHistoryMedia(contents)
		parts := result[1].Parts
		switch {
		case test.want == "" && (len(parts) != 1 || len(dropped) != 1):
			t.Errorf("%q：应去掉，结果 %s", test.mime, describeContents(result))
		case test.want != "" && (len(parts) != 2 || parts[1].InlineData == nil || parts[1].InlineData.MIME != test.want || len(dropped) != 0):
			t.Errorf("%q：应按 %q 保留，结果 %s", test.mime, test.want, describeContents(result))
		case test.want != "" && !bytes.Equal(parts[1].InlineData.Data, test.data):
			t.Errorf("%q：数据不应改动", test.mime)
		}
		if contents[1].Parts[1].InlineData.MIME != test.mime {
			t.Fatalf("%q：改动了传入的 part", test.mime)
		}
	}
}

// TestModelHistoryMediaTurns 去掉的媒体带签名时留一个只带签名的 part；只有媒体的模型消息整条去掉，前后的模型消息照常合并；
// 用户消息与工具结果里的媒体不动；没有要整理的时返回同一个切片
func TestModelHistoryMediaTurns(t *testing.T) {
	signed := inlinePart("application/x-7z-compressed", modelMedia7z)
	signed.ThoughtSignature = "sig-7z"
	contents := []aistudio.Content{
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "看这些"}, inlinePart("image/avif", modelMediaAVIF), inlinePart("application/octet-stream", modelMediaBin)}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{Text: "前半"}, signed}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{inlinePart("video/x-matroska", modelMediaMKV), inlinePart("image/avif", modelMediaAVIF)}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{Text: "后半"}, inlinePart("image/jpg", modelMediaJPEG)}},
		{Role: aistudio.RoleTool, Parts: []aistudio.Part{inlinePart("image/avif", modelMediaAVIF)}},
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "继续"}}},
	}
	normalized, fixes, dropped := normalizeTurnSplits(contents)
	want := "user[text:看这些|inline:image/avif:" + mediaHash(modelMediaAVIF) + "|inline:application/octet-stream:" + mediaHash(modelMediaBin) + "] " +
		"assistant[text:前半|+sig:sig-7z|text:后半|inline:image/jpeg:" + mediaHash(modelMediaJPEG) + "] " +
		"tool[inline:image/avif:" + mediaHash(modelMediaAVIF) + "] user[text:继续]"
	if got := describeContents(normalized); got != want {
		t.Fatalf("整理结果\n%s\n期望\n%s", got, want)
	}
	if strings.Join(dropped, ",") != "application/x-7z-compressed,video/x-matroska,image/avif" || fixes < 4 {
		t.Fatalf("去掉的类型 = %v，修正次数 %d", dropped, fixes)
	}
	if contents[1].Parts[1].InlineData == nil || contents[3].Parts[1].InlineData.MIME != "image/jpg" || len(contents) != 6 {
		t.Fatal("不应改动传入的历史")
	}

	clean := []aistudio.Content{
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{inlinePart("image/avif", modelMediaAVIF)}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{Text: "好"}, inlinePart("image/png", modelMediaPNG), inlinePart("audio/L16;rate=24000", modelMediaPCM)}},
	}
	same, changed, none := dropModelHistoryMedia(clean)
	if unsafe.SliceData(same) != unsafe.SliceData(clean) || len(same) != len(clean) || changed != 0 || none != nil {
		t.Fatal("没有要整理的媒体时应原样返回传入的切片")
	}
}

// TestModelHistoryMediaTailNoPrefill 末尾只有被去掉的媒体的模型消息整条去掉，历史以用户消息结尾，不再补续写提示；带签名的留下签名，
// 照旧按模型的消息结尾处理
func TestModelHistoryMediaTailNoPrefill(t *testing.T) {
	tail := []aistudio.Content{
		{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "画一张"}}},
		{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{inlinePart("image/avif", modelMediaAVIF)}},
	}
	normalized, _ := normalizeTurns(tail)
	if got := describeContents(normalized); got != "user[text:画一张]" {
		t.Fatalf("末尾只有媒体的模型消息去掉后 = %s，不应补续写提示", got)
	}
	signed := inlinePart("image/avif", modelMediaAVIF)
	signed.ThoughtSignature = "sig-tail"
	normalized, _ = normalizeTurns([]aistudio.Content{tail[0], {Role: aistudio.RoleAssistant, Parts: []aistudio.Part{signed}}})
	if got := describeContents(normalized); got != "user[text:画一张] assistant[+sig:sig-tail] user[text:"+prefillContinuationPrompt+"]" {
		t.Fatalf("带签名的末尾模型消息 = %s", got)
	}
}

// mediaDropNotes 返回请求说明里去掉模型历史媒体的那些行
func mediaDropNotes(notes []string) []string {
	var matched []string
	for _, note := range notes {
		if strings.Contains(note, "上游不接受的内联媒体") {
			matched = append(matched, note)
		}
	}
	return matched
}

// mediaFilterService 记录最后一次生成与计数请求
type mediaFilterService struct {
	recordingService
	counted *aistudio.TokenCountRequest
}

func (service *mediaFilterService) CountTokens(_ context.Context, request aistudio.TokenCountRequest) (aistudio.TokenCount, error) {
	copied := request
	service.counted = &copied
	return aistudio.TokenCount{InputTokens: 7}, nil
}

// TestModelHistoryMediaGeminiAndCount Gemini 原生入口：model 轮里的 octet-stream 二进制、7z、AVIF、Matroska 去掉，带签名的留下签名，
// 只有媒体的 model 轮整条去掉、前后的 model 轮合并，标错类型的 PNG、JPEG 改成标准 MIME，文本、L16 音频、zip 与 docx 的 MIME 原样；
// 用户消息不动。countTokens 计数的内容与生成请求发出的相同。请求日志一行 WARN 只写个数与类型，不写媒体内容
func TestModelHistoryMediaGeminiAndCount(t *testing.T) {
	service := &mediaFilterService{}
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	b64 := base64.StdEncoding.EncodeToString
	inline := func(mimeType string, data []byte) map[string]any {
		return map[string]any{"inlineData": map[string]any{"mimeType": mimeType, "data": b64(data)}}
	}
	signedBinary := inline("application/octet-stream", modelMediaBin)
	signedBinary["thoughtSignature"] = "sig-bin"
	docx := "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	body := mustJSONText(t, map[string]any{"contents": []any{
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "看附件"}, inline("image/avif", modelMediaAVIF)}},
		map[string]any{"role": "model", "parts": []any{map[string]any{"text": "第一段"}, signedBinary, inline("image/jpg", modelMediaJPEG)}},
		map[string]any{"role": "model", "parts": []any{inline("application/x-7z-compressed", modelMedia7z), inline("video/x-matroska", modelMediaMKV)}},
		map[string]any{"role": "model", "parts": []any{
			map[string]any{"text": "第二段"}, inline("application/octet-stream", modelMediaPNG), inline("text/plain", []byte("notes")),
			inline("audio/L16;codec=pcm;rate=24000", modelMediaPCM), inline("application/zip", modelMediaZip), inline(docx, modelMediaZip),
		}},
		map[string]any{"role": "user", "parts": []any{map[string]any{"text": "继续"}}},
	}})
	want := "user[text:看附件|inline:image/avif:" + mediaHash(modelMediaAVIF) + "] " +
		"assistant[text:第一段|+sig:sig-bin|inline:image/jpeg:" + mediaHash(modelMediaJPEG) + "|text:第二段|inline:image/png:" + mediaHash(modelMediaPNG) +
		"|inline:text/plain:" + mediaHash([]byte("notes")) + "|inline:audio/L16;codec=pcm;rate=24000:" + mediaHash(modelMediaPCM) +
		"|inline:application/zip:" + mediaHash(modelMediaZip) + "|inline:" + docx + ":" + mediaHash(modelMediaZip) + "] user[text:继续]"

	if recorder := postJSON(t, handler, "/v1beta/models/m:generateContent", body, nil); recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("generateContent：%d %s", recorder.Code, recorder.Body.String())
	}
	if got := describeContents(service.last.Contents); got != want {
		t.Fatalf("发出的历史\n%s\n期望\n%s", got, want)
	}
	notes := mediaDropNotes(service.last.Notes)
	if len(notes) != 1 {
		t.Fatalf("请求日志的说明 = %q，期望恰好一行去掉媒体的说明", service.last.Notes)
	}
	note := notes[0]
	if !strings.Contains(note, "模型历史里有 3 个上游不接受的内联媒体") ||
		!strings.Contains(note, "类型=application/octet-stream 1、application/x-7z-compressed 1、video/x-matroska 1") {
		t.Fatalf("WARN = %q", note)
	}
	for _, data := range [][]byte{modelMediaBin, modelMedia7z, modelMediaMKV} {
		if strings.Contains(note, b64(data)) || strings.Contains(note, string(data)) {
			t.Fatalf("WARN 不应带媒体内容：%q", note)
		}
	}
	if strings.Contains(note, "sk-test") || strings.Contains(note, "sig-bin") {
		t.Fatalf("WARN 不应带凭据或签名：%q", note)
	}

	if recorder := postJSON(t, handler, "/v1beta/models/m:countTokens", body, nil); recorder.Code != http.StatusOK || service.counted == nil {
		t.Fatalf("countTokens：%d %s", recorder.Code, recorder.Body.String())
	}
	if got := describeContents(service.counted.Contents); got != want {
		t.Fatalf("countTokens 计数的历史与生成请求不同\n%s\n期望\n%s", got, want)
	}
}

// TestModelHistoryMediaAnthropicAndCount Messages 入口 assistant 消息里的 AVIF 图片块去掉、标错类型的 PNG 改成标准 MIME，用户消息的不动；
// count_tokens 计数的内容与生成请求发出的相同；OpenAI Chat 的 assistant image_url 同样处理
func TestModelHistoryMediaAnthropicAndCount(t *testing.T) {
	service := &mediaFilterService{}
	handler, _ := newMediaHandler(t, service, &mediaSettingsStub{})
	b64 := base64.StdEncoding.EncodeToString
	image := func(mediaType string, data []byte) map[string]any {
		return map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": mediaType, "data": b64(data)}}
	}
	body := mustJSONText(t, map[string]any{"model": "m", "max_tokens": 64, "messages": []any{
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "看图"}, image("image/avif", modelMediaAVIF)}},
		map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "看到了"}, image("image/avif", modelMediaAVIF), image("image/webp", modelMediaPNG),
		}},
		map[string]any{"role": "user", "content": "再看"},
	}})
	headers := map[string]string{"Anthropic-Version": "2023-06-01"}
	if recorder := postJSON(t, handler, "/v1/messages", body, headers); recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("messages：%d %s", recorder.Code, recorder.Body.String())
	}
	generated := describeContents(service.last.Contents)
	want := "user[text:看图|inline:image/avif:" + mediaHash(modelMediaAVIF) + "] assistant[text:看到了|inline:image/png:" + mediaHash(modelMediaPNG) +
		"] user[text:再看]"
	if generated != want {
		t.Fatalf("Messages 发出的历史\n%s\n期望\n%s", generated, want)
	}
	if recorder := postJSON(t, handler, "/v1/messages/count_tokens", body, headers); recorder.Code != http.StatusOK || service.counted == nil {
		t.Fatalf("count_tokens：%d %s", recorder.Code, recorder.Body.String())
	}
	if got := describeContents(service.counted.Contents); got != generated {
		t.Fatalf("count_tokens 计数的历史与生成请求不同\n%s\n期望\n%s", got, generated)
	}

	service.last = nil
	chat := mustJSONText(t, map[string]any{"model": "m", "messages": []any{
		map[string]any{"role": "user", "content": "画"},
		map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "text", "text": "好"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/avif;base64," + b64(modelMediaAVIF)}},
		}},
		map[string]any{"role": "user", "content": "再来"},
	}})
	if recorder := postJSON(t, handler, "/v1/chat/completions", chat, nil); recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("chat：%d %s", recorder.Code, recorder.Body.String())
	}
	if got := describeContents(service.last.Contents); got != "user[text:画] assistant[text:好] user[text:再来]" {
		t.Fatalf("Chat 发出的历史 = %s", got)
	}
}

// TestModelHistoryRestoredMediaBackToLinks 从本服务媒体链接恢复出来、上游不接受的媒体去掉时换回恢复前的链接文本，与前后拆开的文本合并回一段：
// Omni 与其他模型回传的数据损坏的 .bmp 图片链接；能用的恢复媒体照常保留，Omni 回传自己生成的 .avi、.wmv 视频链接（恢复为 video/x-msvideo、
// video/x-ms-wmv，按上游表里的 video/avi、video/wmv 算）照常恢复为视频、MIME 不改，与加这层整理之前相同
func TestModelHistoryRestoredMediaBackToLinks(t *testing.T) {
	service := &recordingService{modelListService: modelListService{models: omniAliasModels()}}
	handler, dir := newMediaHandler(t, service, &mediaSettingsStub{})
	store := mediastore.New(dir)
	aviData := append([]byte("RIFF\x10\x00\x00\x00AVI LIST"), bytes.Repeat([]byte{0x55}, 128)...)
	wmvData := append([]byte{0x30, 0x26, 0xb2, 0x75, 0x8e, 0x66, 0xcf, 0x11}, bytes.Repeat([]byte{0x66}, 128)...)
	brokenBMP := append([]byte("BM"), bytes.Repeat([]byte{0x00, 0x42}, 40)...)
	save := func(data []byte, mimeType string) string {
		t.Helper()
		name, err := store.Save(data, mimeType)
		if err != nil {
			t.Fatal(err)
		}
		return "https://ai.example.com/media/" + name
	}
	aviLink, wmvLink := save(aviData, "video/avi"), save(wmvData, "video/wmv")
	bmpLink, pngLink := save(brokenBMP, "image/bmp"), save(modelMediaPNG, "image/png")
	if !strings.HasSuffix(aviLink, ".avi") || !strings.HasSuffix(wmvLink, ".wmv") ||
		mediastore.ContentType(aviLink[strings.LastIndex(aviLink, "/")+1:]) != "video/x-msvideo" {
		t.Fatalf("测试前提：Omni 输出的 video/avi、video/wmv 保存为 .avi、.wmv，提供时为 video/x-msvideo 等：%s %s", aviLink, wmvLink)
	}
	history := func(model string, reply string) string {
		return mustJSONText(t, map[string]any{"model": model, "messages": []any{
			map[string]any{"role": "user", "content": "做一个"},
			map[string]any{"role": "assistant", "content": reply},
			map[string]any{"role": "user", "content": "再改改"},
		}})
	}

	omniReply := "视频在这：[video](" + aviLink + ") 还有：[video](" + wmvLink + ") 图在这：![image](" + pngLink + ") 坏图：![image](" + bmpLink + ") 好了"
	if recorder := postJSON(t, handler, "/v1/chat/completions", history("gemini-omni-1.1-flash", omniReply), nil); recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("Omni：%d %s", recorder.Code, recorder.Body.String())
	}
	want := "assistant[text:视频在这：|inline:video/x-msvideo:" + mediaHash(aviData) + "|text: 还有：|inline:video/x-ms-wmv:" + mediaHash(wmvData) +
		"|text: 图在这：|inline:image/png:" + mediaHash(modelMediaPNG) + "|text: 坏图：![image](" + bmpLink + ") 好了]"
	if got := describeContents(service.last.Contents[1:2]); got != want {
		t.Fatalf("Omni 回传的 .avi、.wmv 应照常恢复为视频，数据损坏的 .bmp 换回链接文本\n%s\n期望\n%s", got, want)
	}
	if notes := mediaDropNotes(service.last.Notes); len(notes) != 1 || !strings.Contains(notes[0], "模型历史里有 1 个上游不接受的内联媒体") ||
		!strings.Contains(notes[0], "类型=image/bmp 1") || strings.Contains(notes[0], "video/") {
		t.Fatalf("请求日志说明 = %q", service.last.Notes)
	}

	service.last = nil
	plainReply := "旧图：![image](" + bmpLink + ") 完"
	if recorder := postJSON(t, handler, "/v1/chat/completions", history("plain-chat", plainReply), nil); recorder.Code != http.StatusOK || service.last == nil {
		t.Fatalf("其他模型：%d %s", recorder.Code, recorder.Body.String())
	}
	if got := describeContents(service.last.Contents[1:2]); got != "assistant[text:"+plainReply+"]" {
		t.Fatalf("数据损坏的 .bmp 应换回原来的一段文本：%s", got)
	}
}

// TestModelMediaDroppedNote 日志一行：个数与各类型的个数（按出现顺序，超过 6 种合计），没有声明与写法不合规的类型不写原文，过长的截断
func TestModelMediaDroppedNote(t *testing.T) {
	if note := modelMediaDroppedNote(nil); note != "" {
		t.Fatalf("没有去掉的时应为空：%q", note)
	}
	labels := []string{
		modelMediaTypeLabel("image/avif"), modelMediaTypeLabel("IMAGE/AVIF; secret=sk-should-not-appear"), modelMediaTypeLabel(""),
		modelMediaTypeLabel("bad type\nINJECTED"), modelMediaTypeLabel("application/" + strings.Repeat("x", 100)),
	}
	note := modelMediaDroppedNote(labels)
	if !strings.Contains(note, "模型历史里有 5 个上游不接受的内联媒体") ||
		!strings.Contains(note, "类型=image/avif 2、未声明 1、无法解析 1、application/"+strings.Repeat("x", 52)+"… 1") {
		t.Fatalf("WARN = %q", note)
	}
	if strings.Contains(note, "sk-should-not-appear") || strings.Contains(note, "INJECTED") || strings.Contains(note, "\n") {
		t.Fatalf("WARN 不应带客户端写的参数或原文：%q", note)
	}
	many := []string{"a/1", "a/2", "a/3", "a/4", "a/5", "a/6", "a/7", "a/8", "a/1"}
	if note := modelMediaDroppedNote(many); !strings.HasSuffix(note, "类型=a/1 2、a/2 1、a/3 1、a/4 1、a/5 1、a/6 1、另 2 种") {
		t.Fatalf("超过 6 种时 = %q", note)
	}
}
