package aistudio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// 请求形态与官网对齐（移植计划 3.3 ①②，原项目 v0.3.17）的测试：
// ① 用户轮的内联附件带显示名 inline-media-序号（Blob field 6），序号在整个请求的各角色、各轮之间累计，与 upload.go 给 Drive 文件起的名字一致，
// CountTokens 同样带；换成 Drive 引用后没有显示名；bindingPrompt（交给 WAA 的原文）不变。
// ② GenerationConfig 第 14 项（config[13]）只在目录主能力码含 18、且输出模态不含音频时发送；新字段不参与目录内容键

// alignmentContents 返回跨轮带内联附件的对话：用户轮两张图、模型轮一张图、空轮、工具结果轮一份 PDF、用户轮一个 Drive 文件引用加一张图。
// 我们的 Part 没有显示名字段，用户轮的内联附件都算“没有名字”，都会命名
func alignmentContents() []Content {
	return []Content{
		{Role: RoleUser, Parts: []Part{
			{Text: "看这两张"}, {InlineData: &Blob{MIME: "image/png", Data: []byte{1, 2, 3}}}, {InlineData: &Blob{MIME: "image/jpeg", Data: []byte{4, 5}}},
		}},
		{Role: RoleAssistant, Parts: []Part{{InlineData: &Blob{MIME: "image/png", Data: []byte{6}}}, {Text: "好"}}},
		{Role: RoleUser},
		{Role: RoleTool, Parts: []Part{{InlineData: &Blob{MIME: "application/pdf", Data: []byte{7, 8}}}}},
		{Role: RoleUser, Parts: []Part{
			{File: &FileRef{ID: "files/abc"}}, {InlineData: &Blob{MIME: "image/webp", Data: []byte{9}}}, {Text: "再比较"},
		}},
	}
}

// alignmentInlineWire 为 alignmentContents 内联发送时的 contents：序号 1、2、5 在用户轮、带名字；3（模型轮）与 4（工具结果轮）只计数、
// 不带名字；Drive 文件引用与文本不变、不占序号
const alignmentInlineWire = `[` +
	`[[[null,"看这两张"],[null,null,["image/png","AQID",null,null,null,"inline-media-1"]],[null,null,["image/jpeg","BAU=",null,null,null,"inline-media-2"]]],"user"],` +
	`[[[null,null,["image/png","Bg=="]],[null,"好"]],"model"],` +
	`[[[null,null,["application/pdf","Bwg="]]],"user"],` +
	`[[[null,null,null,null,null,["files/abc"]],[null,null,["image/webp","CQ==",null,null,null,"inline-media-5"]],[null,"再比较"]],"user"]` +
	`]`

// generateContentsWire 编码 GenerateContent，返回根数组第 2 项（contents）的原始字节
func generateContentsWire(t *testing.T, contents []Content) string {
	t.Helper()
	body, err := EncodeGenerateContentRequest(GenerateRequest{Model: "gemini-3-pro-preview", Contents: contents}, GenerationDefaults{MaxOutputTokens: 8192}, RequestContext{})
	if err != nil {
		t.Fatal(err)
	}
	var root []json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil || len(root) < 2 {
		t.Fatalf("GenerateContent 请求体无法解析：%v（%s）", err, body)
	}
	return string(root[1])
}

// TestInlineMediaNamesAcrossTurns 显示名的序号按整个请求累计：模型轮与工具结果轮的内联附件计数、不命名，用户轮的按累计序号命名，
// Drive 文件引用、文本与空轮不占序号
func TestInlineMediaNamesAcrossTurns(t *testing.T) {
	if got := generateContentsWire(t, alignmentContents()); got != alignmentInlineWire {
		t.Fatalf("contents = %s\n期望 %s", got, alignmentInlineWire)
	}
	// 只有一轮、一张图时为 inline-media-1；纯文本请求没有 Blob，也就没有显示名
	single := []Content{{Role: RoleUser, Parts: []Part{{Text: "看图"}, {InlineData: &Blob{MIME: "image/png", Data: []byte{1, 2, 3}}}}}}
	if got, want := generateContentsWire(t, single), `[[[[null,"看图"],[null,null,["image/png","AQID",null,null,null,"inline-media-1"]]],"user"]]`; got != want {
		t.Fatalf("单张图 contents = %s，期望 %s", got, want)
	}
	if got := generateContentsWire(t, []Content{{Role: RoleUser, Parts: []Part{{Text: "hi"}}}}); got != `[[[[null,"hi"]],"user"]]` {
		t.Fatalf("纯文本 contents = %s", got)
	}
}

// TestCountTokensCarriesInlineNames CountTokens 带内联附件时按 [model, null, generate] 发送，generate 的 contents 与 GenerateContent
// 逐字节相同（同样带显示名）；带系统提示时也一样
func TestCountTokensCarriesInlineNames(t *testing.T) {
	for _, system := range []string{"", "你是助手"} {
		body, err := EncodeCountTokensRequest(TokenCountRequest{Model: "gemini-3-pro-preview", System: system, Contents: alignmentContents()})
		if err != nil {
			t.Fatal(err)
		}
		var root []json.RawMessage
		if err := json.Unmarshal(body, &root); err != nil || len(root) != 3 || string(root[1]) != "null" {
			t.Fatalf("CountTokens 请求体 = %s（%v），期望 [model, null, generate]", body, err)
		}
		var generate []json.RawMessage
		if err := json.Unmarshal(root[2], &generate); err != nil || len(generate) < 2 {
			t.Fatalf("CountTokens generate = %s（%v）", root[2], err)
		}
		if string(generate[1]) != alignmentInlineWire {
			t.Fatalf("系统提示 %q：CountTokens contents = %s\n期望 %s", system, generate[1], alignmentInlineWire)
		}
	}
}

// TestInlineMediaNamesMatchDriveUpload 序号与 upload.go 给 Drive 文件起的名字一致：同一份对话交给 UploadInlineMediaToLease，
// 上传成功时每个内联附件（不分角色）按同样的累计序号命名为 inline-media-N、改写成 Drive 文件引用，编码后只有文件引用、没有显示名；
// 账户没有 Drive 授权时内联附件原样保留，编码出的显示名就是上传时会用的名字
func TestInlineMediaNamesMatchDriveUpload(t *testing.T) {
	const accountID = "align@example.com"
	ctx := context.Background()
	positions := [][2]int{{0, 1}, {0, 2}, {1, 0}, {3, 0}, {4, 1}}

	service, transport := driveTestService(t, accountID)
	lease, err := service.pool.AcquireFor(ctx, AccountSelection{AccountID: accountID})
	if err != nil {
		t.Fatal(err)
	}
	contents := alignmentContents()
	rewritten, temporary, err := service.UploadInlineMediaToLease(ctx, lease, contents, nil)
	if err != nil {
		t.Fatal(err)
	}
	fileWire := make([]any, 0, len(positions))
	for index, position := range positions {
		part := rewritten[position[0]].Parts[position[1]]
		if part.InlineData != nil || part.File == nil || part.File.Name != fmt.Sprintf("inline-media-%d", index+1) {
			t.Fatalf("第 %d 个内联附件（轮 %d、Part %d）应上传为 inline-media-%d，实际 %+v", index+1, position[0], position[1], index+1, part)
		}
		fileWire = append(fileWire, `[null,null,null,null,null,["`+part.File.ID+`"]]`)
	}
	if contents[0].Parts[1].InlineData == nil || contents[4].Parts[0].File.ID != "files/abc" {
		t.Fatal("上传不应改动传入的对话")
	}
	want := fmt.Sprintf(`[[[[null,"看这两张"],%s,%s],"user"],[[%s,[null,"好"]],"model"],[[%s],"user"],`+
		`[[[null,null,null,null,null,["files/abc"]],%s,[null,"再比较"]],"user"]]`, fileWire...)
	if got := generateContentsWire(t, rewritten); got != want {
		t.Fatalf("换成 Drive 引用后的 contents = %s\n期望 %s", got, want)
	}
	if err := errors.Join(temporary.Cleanup(), lease.Release()); err != nil {
		t.Fatal(err)
	}

	// 账户没有 Drive 授权：内联附件原样保留，按同样的序号带显示名内联发送
	transport.deny(accountID, driveMissingCredential)
	lease, err = service.pool.AcquireFor(ctx, AccountSelection{AccountID: accountID})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	kept, temporary, err := service.UploadInlineMediaToLease(ctx, lease, alignmentContents(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer temporary.Cleanup()
	if temporary.Count() != 0 {
		t.Fatalf("内联发送不应创建临时 Drive 文件：%d 个", temporary.Count())
	}
	if got := generateContentsWire(t, kept); got != alignmentInlineWire {
		t.Fatalf("没有 Drive 授权时的 contents = %s\n期望 %s", got, alignmentInlineWire)
	}
}

// cloneAlignmentContents 深拷贝对话（Part 与 Blob、FileRef 各复制一份），用来确认编码没有把显示名写回请求
func cloneAlignmentContents(contents []Content) []Content {
	cloned := make([]Content, len(contents))
	for index, content := range contents {
		cloned[index] = content
		cloned[index].Parts = append([]Part(nil), content.Parts...)
		for partIndex, part := range cloned[index].Parts {
			if part.InlineData != nil {
				blob := *part.InlineData
				blob.Data = bytes.Clone(blob.Data)
				cloned[index].Parts[partIndex].InlineData = &blob
			}
			if part.File != nil {
				file := *part.File
				cloned[index].Parts[partIndex].File = &file
			}
		}
	}
	return cloned
}

// TestInlineNamesKeepBindingPrompt 显示名只写进请求体：bindingPrompt 与改前的实现（legacyBindingPrompt，照抄 82fa078）逐字节相同、不含显示名，
// GenerateContent 与 CountTokens 编码后请求里的对话没有被改动；经 DoProtected 交给 WAA 的原文与改前相同，同时交过去的请求体带显示名
func TestInlineNamesKeepBindingPrompt(t *testing.T) {
	request := GenerateRequest{Model: "models/" + indexTestModel, Contents: alignmentContents()}
	snapshot := cloneAlignmentContents(request.Contents)
	want, err := legacyBindingPrompt(request)
	if err != nil {
		t.Fatal(err)
	}
	if want != "看这两张 AQID BAU= Bg== 好 Bwg= files/abc CQ== 再比较" {
		t.Fatalf("改前的 binding = %q", want)
	}
	body, err := EncodeGenerateContentRequest(request, GenerationDefaults{MaxOutputTokens: 8192}, RequestContext{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EncodeCountTokensRequest(TokenCountRequest{Model: request.Model, Contents: request.Contents}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(request.Contents, snapshot) {
		t.Fatal("编码不应改动请求里的对话")
	}
	got, err := bindingPrompt(request)
	if err != nil || got != want || strings.Contains(got, "inline-media") {
		t.Fatalf("bindingPrompt = %q（%v），期望与改前相同的 %q", got, err, want)
	}

	pool := newEgressTestPool(1, "binding@example.com")
	lease := mustTryAcquire(t, pool, egressTestSelection)
	defer func() {
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
	}()
	capture := &bindingPromptCapture{}
	transport := &WorkerProtectedTransport{workers: ProtectedPreparerProviderFunc(func(context.Context, string, string) (ProtectedPreparer, error) {
		return capture, nil
	})}
	rpc := RPCRequest{Method: "GenerateContent", URL: MakerSuiteRPCBase + "GenerateContent", Header: http.Header{}, Body: body}
	if response, err := transport.DoProtected(ContextWithAccountLease(context.Background(), lease), request, rpc); response != nil ||
		!errors.Is(err, errBindingPromptStop) || len(capture.requests) != 1 {
		t.Fatalf("DoProtected 错误 %v、调用 Prepare %d 次，期望走到 Prepare 一次", err, len(capture.requests))
	}
	sent := capture.requests[0]
	if sent.Prompt != want || sent.ProofField != 5 {
		t.Fatalf("Prepare 收到原文 %q、proof 字段 %d，期望 %q、5", sent.Prompt, sent.ProofField, want)
	}
	for _, name := range []string{"inline-media-1", "inline-media-2", "inline-media-5"} {
		if !bytes.Contains(sent.Body, []byte(`"`+name+`"`)) {
			t.Fatalf("交给 Prepare 的请求体应带显示名 %s", name)
		}
	}
	if bytes.Contains(sent.Body, []byte(`"inline-media-3"`)) || bytes.Contains(sent.Body, []byte(`"inline-media-4"`)) {
		t.Fatal("模型轮与工具结果轮的内联附件不应带显示名")
	}
}

// civicCatalog 返回两种模型的目录：civic-model 的主能力码含 18，plain-model 不含
func civicCatalog(t *testing.T) ModelCatalogData {
	t.Helper()
	withCivic := catalogTestRow("civic-model", 0.7)
	withCivic[64] = []int{1, 18}
	without := catalogTestRow("plain-model", 0)
	data, err := ParseModelCatalogRaw([]byte(catalogTestRaw(t, withCivic, without)))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// generationConfigWire 编码一次只有一句文本的 GenerateContent，返回 generation config（根数组第 4 项）的各项原始字节。
// 末尾的 null 不发送（见 trimWireNil），不带能力码 18 的文本请求只到第 4 项（输出上限）
func generationConfigWire(t *testing.T, defaults GenerationDefaults, modalities []ResponseModality) []json.RawMessage {
	t.Helper()
	request := GenerateRequest{
		Model: "gemini-3-pro-preview", Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "hi"}}}},
		Config: GenerationConfig{ResponseModalities: modalities},
	}
	body, err := EncodeGenerateContentRequest(request, defaults, RequestContext{})
	if err != nil {
		t.Fatal(err)
	}
	var root, config []json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil || len(root) < 4 {
		t.Fatalf("GenerateContent 请求体无法解析：%v（%s）", err, body)
	}
	if err := json.Unmarshal(root[3], &config); err != nil || len(config) < 4 || string(config[len(config)-1]) == "null" {
		t.Fatalf("generation config = %s（%v），应至少到第 4 项（输出上限）、末尾不是 null", root[3], err)
	}
	return config
}

// configField 返回 generation config 第 index 项的原始字节，数组没有这一项（末尾的 null 不发送）时为 null
func configField(config []json.RawMessage, index int) string {
	if index < len(config) {
		return string(config[index])
	}
	return "null"
}

// TestEnhancedCivicAnswersConfig config[13] 的四种情形（有无能力码 18 × 是否音频输出）只在“有 18、不是音频”时为 1；
// 另核对图片与文本组合输出、不带目录信息的默认值（照旧发送，音频输出时同样不发）。其余各项都不受影响；第 14 项留空、后面又没有
// 有值的项时（没有 18 的文本输出）连同前面的空项不发送，数组到第 4 项为止，其余情形长度不变
func TestEnhancedCivicAnswersConfig(t *testing.T) {
	data := civicCatalog(t)
	civic, plain := data.catalog.entries["civic-model"].defaults, data.catalog.entries["plain-model"].defaults
	if civic.NoEnhancedCivicAnswers || !plain.NoEnhancedCivicAnswers {
		t.Fatalf("目录解析：civic-model 应带能力码 18（%+v），plain-model 不带（%+v）", civic, plain)
	}
	audio := []ResponseModality{ResponseModalityAudio}
	for _, test := range []struct {
		name       string
		defaults   GenerationDefaults
		modalities []ResponseModality
		want       string
	}{
		{name: "有 18、文本输出", defaults: civic, want: "1"},
		{name: "有 18、音频输出", defaults: civic, modalities: audio, want: "null"},
		{name: "没有 18、文本输出", defaults: plain, want: "null"},
		{name: "没有 18、音频输出", defaults: plain, modalities: audio, want: "null"},
		{name: "有 18、显式文本输出", defaults: civic, modalities: []ResponseModality{ResponseModalityText}, want: "1"},
		{name: "有 18、图片与文本输出", defaults: civic, modalities: []ResponseModality{ResponseModalityImage, ResponseModalityText}, want: "1"},
		{name: "没有目录信息、文本输出", defaults: GenerationDefaults{MaxOutputTokens: 8192}, want: "1"},
		{name: "没有目录信息、音频输出", defaults: GenerationDefaults{MaxOutputTokens: 8192}, modalities: audio, want: "null"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config := generationConfigWire(t, test.defaults, test.modalities)
			if got := configField(config, 13); got != test.want {
				t.Fatalf("config[13] = %s，期望 %s（config = %s）", got, test.want, config)
			}
			// 同一请求按“带能力码 18”编码：除第 14 项外逐项相同（数组没有的项按 null 比较）
			sending := test.defaults
			sending.NoEnhancedCivicAnswers = false
			reference := generationConfigWire(t, sending, test.modalities)
			// 带能力码 18 时以第 14 项结尾的，第 14 项留空后连同前面的空项不发送，到第 4 项（输出上限）为止；其余情形长度相同
			want := len(reference)
			if test.want == "null" && len(reference) == 14 {
				want = 4
			}
			if len(config) != want {
				t.Fatalf("config 长度 %d，期望 %d（带能力码 18 时为 %d）：%s", len(config), want, len(reference), config)
			}
			for index := range max(len(config), len(reference)) {
				if index != 13 && configField(config, index) != configField(reference, index) {
					t.Fatalf("config[%d] = %s，带能力码 18 时为 %s：只应影响第 14 项", index, configField(config, index), configField(reference, index))
				}
			}
		})
	}
}

// civicCatalogKeyBefore 为改前（345981b）同一份 civicCatalog 目录算出的内容键：新字段不参与内容键，写盘缓存的内容键不变、不会整体重写。
// 以后有意改变内容键（Model 或 GenerationDefaults 的序列化）时跟着改
const civicCatalogKeyBefore = "bf30e39435a4ad358f276bf982b528db"

// TestCatalogContentKeyIgnoresCivicAnswers NoEnhancedCivicAnswers 不参与目录内容键：与改前算出的键相同，把各模型的这一项取反后键也不变，
// 零值与设了这一项的默认值序列化相同；从写盘缓存恢复（重新解析原文）得到同样的标记
func TestCatalogContentKeyIgnoresCivicAnswers(t *testing.T) {
	data := civicCatalog(t)
	if key := data.ContentKey(); key != civicCatalogKeyBefore {
		t.Fatalf("内容键 %s 与改前的 %s 不同", key, civicCatalogKeyBefore)
	}
	flipped := data.catalog
	flipped.entries = maps.Clone(data.catalog.entries)
	for id, entry := range flipped.entries {
		entry.defaults.NoEnhancedCivicAnswers = !entry.defaults.NoEnhancedCivicAnswers
		flipped.entries[id] = entry
	}
	if key := catalogContentKey(flipped); key != data.ContentKey() {
		t.Fatalf("取反 NoEnhancedCivicAnswers 后内容键 %s 与原来的 %s 不同", key, data.ContentKey())
	}
	zero, err := json.Marshal(GenerationDefaults{})
	if err != nil {
		t.Fatal(err)
	}
	marked, err := json.Marshal(GenerationDefaults{NoEnhancedCivicAnswers: true})
	if err != nil || !bytes.Equal(zero, marked) {
		t.Fatalf("NoEnhancedCivicAnswers 不应序列化：%s 与 %s（%v）", zero, marked, err)
	}
	restored, err := ParseModelCatalogRaw(data.Raw())
	if err != nil {
		t.Fatal(err)
	}
	if restored.ContentKey() != data.ContentKey() || restored.catalog.entries["civic-model"].defaults.NoEnhancedCivicAnswers ||
		!restored.catalog.entries["plain-model"].defaults.NoEnhancedCivicAnswers {
		t.Fatal("从写盘缓存恢复的目录应得到同样的内容键与能力码 18 标记")
	}
}
