package aistudio

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

// 内联附件改为把 []byte 原样交给 json.Marshal（request.go encodePart）的差分测试。下面的 legacy* 是改前（f92b1ed）的实现：
// 内联数据先 EncodeToString 成 Base64 字符串再放进数组。函数体照抄改前的代码，只把调用链换成 legacy 版本；legacyEncodePart 照抄
// 改前的整个 encodePart（含内容个数与内联数据的校验），不调用新的 encodePart：新实现在内联分支多报错、少报错或编得不同，都会与改前
// 不一致。各分支共用的小函数（setPartThoughtSignature、encodeFilePart 等）这一改动没有碰，照旧共用。以后有意改变请求形态（例如给
// 内联附件加显示名、改 GenerateContent 的某一项、改某种 Part 的写法）时，这几份对照要跟着改，或者连同这个测试一起删掉。
// 内联附件加显示名（移植计划 3.3①）时照此补上了同样的命名：legacyEncodeContents 与 legacyEncodeContent 按同一规则计序号，
// legacyEncodePart 把显示名写进 Blob field 6；对照的仍只是内联数据放 Base64 字符串还是 []byte 这一点，命名本身另见 request_alignment_test.go

// legacyEncodeGenerateContentRequest 为改前的 EncodeGenerateContentRequest（generate.go），只把 encodeContents 换成 legacyEncodeContents
func legacyEncodeGenerateContentRequest(request GenerateRequest, defaults GenerationDefaults, runtime RequestContext) ([]byte, error) {
	request.Config = applyOutputFloor(request.Config, request.MinOutputTokens, defaults.MaxOutputTokens)
	tools, explicitTools, err := encodeRequestedTools(request.Tools)
	if err != nil {
		return nil, err
	}
	contents, err := legacyEncodeContents(request.Contents)
	if err != nil {
		return nil, err
	}
	if len(contents) == 0 {
		return nil, fmt.Errorf("%w: GenerateContent contents 不能为空", ErrInvalidArgument)
	}
	config, err := encodeGenerationConfig(request.Config, defaults)
	if err != nil {
		return nil, err
	}
	official := request.continuation
	if official != nil {
		config = continueGenerationConfig(config, official.round, official.total)
	}
	serverSideTools := explicitTools && len(request.Tools.Functions) > 0 && (len(request.Tools.Google) > 0 || request.Tools.GoogleSearch != nil)
	length := 11
	if serverSideTools {
		length = 14
	}
	if official != nil && official.token != "" {
		length = 17
	}
	wire := make([]any, length)
	wire[0] = wireModelName(request.Model)
	wire[1] = contents
	if safety := encodeSafetySettings(resolveSafetySettings(request.SafetySettings, defaults.ImageRoute)); safety != nil {
		wire[2] = safety
	}
	wire[3] = config
	if request.System != "" {
		wire[5] = encodeSystemInstruction(request.System)
	}
	switch {
	case explicitTools:
		wire[6] = tools
	case defaults.OutputResolution:
		wire[6] = []any{[]any{nil, nil, nil, []any{nil, []any{}}}}
	}
	if official == nil {
		wire[10] = int64(1)
	}
	if serverSideTools {
		wire[13] = []any{nil, nil, true}
	}
	if official != nil && official.token != "" {
		wire[16] = official.token
	}
	return json.Marshal(wire)
}

// legacyEncodeCountTokensRequest 为改前的 EncodeCountTokensRequest，只把 encodeContents 换成 legacyEncodeContents
func legacyEncodeCountTokensRequest(request TokenCountRequest) ([]byte, error) {
	tools, explicitTools, err := encodeRequestedTools(request.Tools)
	if err != nil {
		return nil, err
	}
	contents, err := legacyEncodeContents(request.Contents)
	if err != nil {
		return nil, err
	}
	if len(contents) == 0 && request.System == "" {
		return nil, fmt.Errorf("%w: CountTokens contents 不能为空", ErrInvalidArgument)
	}
	if request.System != "" || explicitTools || countTokensNeedsGenerateRequest(request.Contents) {
		length := 2
		if request.System != "" {
			length = 6
		}
		if explicitTools {
			length = 7
		}
		generate := make([]any, length)
		generate[0] = wireModelName(request.Model)
		if len(contents) > 0 {
			generate[1] = contents
		}
		if request.System != "" {
			generate[5] = encodeSystemInstruction(request.System)
		}
		if explicitTools {
			generate[6] = tools
		}
		return json.Marshal([]any{wireModelName(request.Model), nil, generate})
	}
	return json.Marshal([]any{wireModelName(request.Model), contents})
}

// legacyEncodeContents 为改前的 encodeContents，只把 encodeContent 换成 legacyEncodeContent
func legacyEncodeContents(contents []Content) ([]any, error) {
	wire := make([]any, 0, len(contents))
	var pendingCalls []FunctionCall
	mediaIndex := 0
	for index, content := range contents {
		if len(content.Parts) == 0 {
			continue
		}
		if content.Role == RoleUser && !slices.ContainsFunc(content.Parts, func(part Part) bool { return part.FunctionResult != nil }) {
			pendingCalls = nil
		}
		encoded, err := legacyEncodeContent(content, &pendingCalls, &mediaIndex)
		if err != nil {
			return nil, fmt.Errorf("编码 content %d: %w", index, err)
		}
		wire = append(wire, encoded)
	}
	return wire, nil
}

// legacyEncodeContent 为改前的 encodeContent，只把 encodePart 换成 legacyEncodePart
func legacyEncodeContent(content Content, pendingCalls *[]FunctionCall, mediaIndex *int) ([]any, error) {
	content = attachYouTubeMedia(content)
	role := ""
	switch content.Role {
	case RoleUser:
		role = "user"
	case RoleAssistant:
		role = "model"
	case RoleTool:
		role = "user"
	default:
		return nil, fmt.Errorf("未知 content role %q", content.Role)
	}
	if len(content.Parts) == 0 {
		return nil, fmt.Errorf("content parts 不能为空")
	}
	parts := make([]any, 0, len(content.Parts))
	for index, part := range content.Parts {
		if part.FunctionCall != nil {
			*pendingCalls = append(*pendingCalls, *part.FunctionCall)
		}
		if result := part.FunctionResult; result != nil {
			matched := slices.IndexFunc(*pendingCalls, func(call FunctionCall) bool { return result.ID != "" && call.ID == result.ID })
			if matched < 0 && len(*pendingCalls) == 1 && (result.Name == "" || result.Name == (*pendingCalls)[0].Name) {
				matched = 0
			}
			if matched >= 0 {
				if result.Name == "" {
					part.FunctionResult = cloneFunctionResult(result)
					part.FunctionResult.Name = (*pendingCalls)[matched].Name
				}
				*pendingCalls = slices.Delete(*pendingCalls, matched, matched+1)
			}
		}
		inlineName := ""
		if part.InlineData != nil {
			*mediaIndex++
			if content.Role == RoleUser {
				inlineName = fmt.Sprintf("inline-media-%d", *mediaIndex)
			}
		}
		encoded, err := legacyEncodePart(part, inlineName)
		if err != nil {
			return nil, fmt.Errorf("编码 part %d: %w", index, err)
		}
		parts = append(parts, encoded)
	}
	return []any{parts, role}, nil
}

// legacyEncodePart 为改前的 encodePart，整段照抄（只改了函数名），不调用新的 encodePart：原先只照抄内联附件分支、先调用新的
// encodePart 再替换，新实现在内联分支对合法数据多报的错会原样出现在改前一侧，比较成了自比较
func legacyEncodePart(part Part, inlineName string) ([]any, error) {
	variants := 0
	if part.Text != "" {
		variants++
	}
	if part.InlineData != nil {
		variants++
	}
	if part.ExternalMedia != nil {
		variants++
	}
	if part.File != nil {
		variants++
	}
	if part.FunctionCall != nil {
		variants++
	}
	if part.FunctionResult != nil {
		variants++
	}
	if part.ExecutableCode != nil {
		variants++
	}
	if part.CodeExecutionResult != nil {
		variants++
	}
	if variants == 0 && part.ThoughtSignature != "" {
		// 只带签名的 Part 按官网的写法发送空正文 [null,""]（field 2 text 为空串）再附签名：上游流里这类 Part 就是空正文加签名，
		// 官网回传时原样带回；Build 通道（Gemini API）同样写 text:""。binding 不受影响（bindingPrompt 对它照旧计一个空占位）
		return setPartThoughtSignature([]any{nil, ""}, part.ThoughtSignature), nil
	}
	if variants != 1 {
		return nil, fmt.Errorf("part 必须且只能设置一种内容")
	}
	if part.Text != "" {
		wire := []any{nil, part.Text}
		if part.Thought {
			for len(wire) <= 12 {
				wire = append(wire, nil)
			}
			wire[12] = true
		}
		if metadata := part.SpeechMetadata; metadata != nil && (metadata.Speaker != "" || metadata.Style != "") {
			for len(wire) <= 40 {
				wire = append(wire, nil)
			}
			// Part field 41 SpeechMetadata：speaker、style
			encoded := []any{nil}
			if metadata.Speaker != "" {
				encoded[0] = metadata.Speaker
			}
			if metadata.Style != "" {
				encoded = append(encoded, metadata.Style)
			}
			wire[40] = encoded
		}
		return setPartThoughtSignature(wire, part.ThoughtSignature), nil
	}
	if part.InlineData != nil {
		if part.InlineData.MIME == "" || len(part.InlineData.Data) == 0 {
			return nil, fmt.Errorf("inline data 缺少 MIME 或数据")
		}
		blob := []any{part.InlineData.MIME, base64.StdEncoding.EncodeToString(part.InlineData.Data)}
		if inlineName != "" {
			blob = append(blob, nil, nil, nil, inlineName)
		}
		wire := []any{nil, nil, blob}
		return setPartThoughtSignature(wire, part.ThoughtSignature), nil
	}
	if part.ExternalMedia != nil {
		if part.ExternalMedia.MIME == "" || part.ExternalMedia.URL == "" {
			return nil, fmt.Errorf("外部媒体缺少 MIME 或 URL")
		}
		wire := make([]any, 7)
		wire[6] = []any{part.ExternalMedia.MIME, part.ExternalMedia.URL}
		return setPartThoughtSignature(wire, part.ThoughtSignature), nil
	}
	if part.File != nil {
		wire, err := encodeFilePart(part.File)
		if err != nil {
			return nil, err
		}
		return setPartThoughtSignature(wire, part.ThoughtSignature), nil
	}
	if part.FunctionCall != nil {
		if err := validateFunctionCall(part.FunctionCall); err != nil {
			return nil, err
		}
		arguments, err := encodeWireStructJSON(part.FunctionCall.Arguments)
		if err != nil {
			return nil, fmt.Errorf("function call arguments: %w", err)
		}
		// 函数名与声明一样截短（见 wireFunctionName）
		call := []any{wireFunctionName(part.FunctionCall.Name), arguments}
		if id := upstreamCallID(part.FunctionCall.ID); id != "" {
			call = append(call, id)
		}
		wire := make([]any, 11)
		wire[10] = call
		signature := part.ThoughtSignature
		if signature == "" {
			signature = part.FunctionCall.ThoughtSignature
		}
		if signature == "" {
			signature = "skip_thought_signature_validator"
		}
		return setPartThoughtSignature(wire, signature), nil
	}
	if part.FunctionResult != nil {
		name := part.FunctionResult.Name
		if name == "" {
			return nil, fmt.Errorf("function result 缺少名称且无法唯一关联调用")
		}
		response, err := encodeWireStructJSON(part.FunctionResult.Content)
		if err != nil {
			return nil, fmt.Errorf("function result content: %w", err)
		}
		result := []any{wireFunctionName(name), response}
		if id := upstreamCallID(part.FunctionResult.ID); id != "" {
			result = append(result, id)
		}
		wire := make([]any, 12)
		wire[11] = result
		return setPartThoughtSignature(wire, part.ThoughtSignature), nil
	}
	if part.ExecutableCode != nil {
		language := encodeToolEnum(part.ExecutableCode.Language, executableCodeLanguages, "LANGUAGE")
		wire := make([]any, 8)
		wire[7] = []any{language, part.ExecutableCode.Code}
		return setPartThoughtSignature(wire, part.ThoughtSignature), nil
	}
	outcome := encodeToolEnum(part.CodeExecutionResult.Outcome, codeExecutionOutcomes, "OUTCOME")
	result := []any{outcome}
	value, other := part.CodeExecutionResult.Output, part.CodeExecutionResult.Error
	if outcome != 1 {
		value, other = other, value
	}
	if value == "" {
		// 按 outcome 选中的字段为空时用另一个：outcome 不确定时解码器把文本同时放进 Output 与 Error，Gemini 客户端只回传标准的 output
		value = other
	}
	if value != "" {
		result = append(result, value)
	}
	wire := make([]any, 9)
	wire[8] = result
	return setPartThoughtSignature(wire, part.ThoughtSignature), nil
}

// inlineBytesMIMEs 为随机请求里内联附件的 MIME：常见图片、音视频与文档，带参数的与带需要 JSON 转义字符的（空 MIME 另见 mime）
var inlineBytesMIMEs = []string{
	"image/png", "image/jpeg", "image/webp", "image/gif", "image/heic", "image/heif", "image/bmp", "image/tiff", "image/svg+xml",
	"audio/wav", "audio/x-wav", "audio/mpeg", "audio/ogg; codecs=opus", "audio/L16;rate=24000", "audio/L16;codec=pcm;rate=24000",
	"video/mp4", "video/webm",
	"video/quicktime", "application/pdf", "application/json", "application/zip", "application/octet-stream", "text/plain",
	"text/csv; charset=utf-8", `text/html; q="<a&b>"`,
}

// inlineBytesTexts 为随机请求里的文字：中文、emoji、需要 JSON 转义的字符、控制字符与会被拆成外部媒体的 YouTube 链接
var inlineBytesTexts = []string{
	"hi", "描述这张图片", "👍🏻 emoji 与组合字符 é", `引号 " 反斜杠 \ 与 <script>&amp;`, "换行\n制表\t\x01控制字符",
	"https://www.youtube.com/watch?v=dQw4w9WgXcQ 这个视频讲了什么", "  前后空白  ", " 行分隔符 ",
}

// inlineBytesRandom 用固定种子生成随机请求
type inlineBytesRandom struct {
	rand *rand.Rand
	// block 为一段随机字节：大附件从随机起点平铺它，不必逐字节生成几 MiB
	block []byte
}

func (random *inlineBytesRandom) bytes(size int) []byte {
	data := make([]byte, size)
	for index := 0; index < size; index += 8 {
		value := random.rand.Uint64()
		for shift := 0; shift < 8 && index+shift < size; shift++ {
			data[index+shift] = byte(value >> (8 * shift))
		}
	}
	return data
}

// mime 返回内联附件的 MIME，约 1% 为空（编码报错）
func (random *inlineBytesRandom) mime() string {
	if random.rand.IntN(100) == 0 {
		return ""
	}
	return random.pick(inlineBytesMIMEs)
}

// data 返回内联数据：约 1.5% 为空（nil 或零长度，编码报错），其余为随机字节、全 0、全 0xFF、ASCII 文字或 PNG 文件头加随机字节，
// 长度多在几十字节到 1 KiB，少数到 128 KiB
func (random *inlineBytesRandom) data() []byte {
	size := 0
	switch n := random.rand.IntN(200); {
	case n < 3:
		if random.rand.IntN(2) == 0 {
			return nil
		}
		return []byte{}
	case n < 120:
		size = 1 + random.rand.IntN(48)
	case n < 180:
		size = 49 + random.rand.IntN(976)
	case n < 198:
		size = 1025 + random.rand.IntN(15360)
	default:
		size = 16385 + random.rand.IntN(114688)
	}
	switch random.rand.IntN(6) {
	case 0:
		return make([]byte, size)
	case 1:
		return bytes.Repeat([]byte{0xff}, size)
	case 2:
		return bytes.Repeat([]byte("ascii text 0123456789 "), size/22+1)[:size]
	case 3:
		data := random.bytes(size)
		copy(data, "\x89PNG\r\n\x1a\n")
		return data
	default:
		return random.bytes(size)
	}
}

// large 返回 size 字节的大附件：从随机起点平铺随机字节块，末尾长度随机，覆盖 Base64 补齐的三种情形
func (random *inlineBytesRandom) large(size int) []byte {
	data := make([]byte, size)
	offset := random.rand.IntN(len(random.block))
	for written := 0; written < size; {
		written += copy(data[written:], random.block[offset:])
		offset = 0
	}
	return data
}

func (random *inlineBytesRandom) pick(values []string) string {
	return values[random.rand.IntN(len(values))]
}

func (random *inlineBytesRandom) part() Part {
	var part Part
	switch n := random.rand.IntN(100); {
	case n < 46:
		part.InlineData = &Blob{MIME: random.mime(), Data: random.data()}
	case n < 74:
		part.Text = random.pick(inlineBytesTexts)
	case n < 79:
		part.FunctionCall = &FunctionCall{ID: fmt.Sprintf("call_%d", random.rand.IntN(4)), Name: "lookup", Arguments: json.RawMessage(`{"q":"天气"}`)}
	case n < 84:
		name := "lookup"
		if random.rand.IntN(5) == 0 {
			// 没有函数名：按调用 ID 或唯一的待回应调用补名字，补不上时编码报错
			name = ""
		}
		part.FunctionResult = &FunctionResult{ID: fmt.Sprintf("call_%d", random.rand.IntN(4)), Name: name, Content: json.RawMessage(`{"ok":true}`)}
	case n < 87:
		part.ExternalMedia = &ExternalMedia{MIME: "video/mp4", URL: "https://example.com/video.mp4"}
	case n < 90:
		part.File = &FileRef{ID: fmt.Sprintf("files/f%d", random.rand.IntN(1000)), MIME: random.pick(inlineBytesMIMEs)}
	case n < 92:
		part.ExecutableCode = &ExecutableCode{Language: "PYTHON", Code: "print(1)"}
	case n < 94:
		part.CodeExecutionResult = &CodeExecutionResult{Outcome: "OUTCOME_OK", Output: "1"}
	case n < 96:
		// 只带签名的 Part
		part.ThoughtSignature = fmt.Sprintf("sig-only-%d", random.rand.IntN(1000))
	case n < 97:
		if random.rand.IntN(3) == 0 {
			// 同时带文字与内联数据：编码报错
			part.Text = "x"
			part.InlineData = &Blob{MIME: "image/png", Data: random.bytes(1 + random.rand.IntN(16))}
		} else {
			part.Text = random.pick(inlineBytesTexts)
		}
	default:
		// 内联数据带思考标记与语音元数据：内联分支不看这两项
		part.InlineData = &Blob{MIME: random.mime(), Data: random.data()}
		part.Thought = true
		part.SpeechMetadata = &SpeechMetadata{Speaker: "A", Style: "calm"}
	}
	if part.ThoughtSignature == "" && random.rand.IntN(5) == 0 {
		part.ThoughtSignature = base64.StdEncoding.EncodeToString(random.bytes(1 + random.rand.IntN(40)))
	}
	return part
}

// contents 返回 1～5 轮对话（约 2% 为 0 轮，GenerateContent 报错），每轮 1～3 个 Part（约 5% 的轮没有 Part，编码时跳过），
// 偶尔带未知角色（编码报错）
func (random *inlineBytesRandom) contents() []Content {
	roles := []Role{RoleUser, RoleAssistant, RoleTool}
	turns := 1 + random.rand.IntN(5)
	if random.rand.IntN(50) == 0 {
		turns = 0
	}
	contents := make([]Content, turns)
	for index := range contents {
		role := roles[random.rand.IntN(len(roles))]
		if random.rand.IntN(400) == 0 {
			role = "system"
		}
		count := 1 + random.rand.IntN(3)
		if random.rand.IntN(20) == 0 {
			count = 0
		}
		parts := make([]Part, count)
		for partIndex := range parts {
			parts[partIndex] = random.part()
		}
		contents[index] = Content{Role: role, Parts: parts}
	}
	return contents
}

// inlineOnlyPart 判断 Part 只带内联数据、MIME 与数据都非空（可带思考标记、语音元数据与签名：内联分支不看前两项）：
// 改前改后都应编码成功
func inlineOnlyPart(part Part) bool {
	return part.InlineData != nil && part.InlineData.MIME != "" && len(part.InlineData.Data) > 0 && part.Text == "" &&
		part.ExternalMedia == nil && part.File == nil && part.FunctionCall == nil && part.FunctionResult == nil &&
		part.ExecutableCode == nil && part.CodeExecutionResult == nil
}

// firstDifference 返回两段编码第一处不同的位置与前后文（不整段打印几 MiB 的请求体）
func firstDifference(got, want []byte) string {
	index := 0
	for index < len(got) && index < len(want) && got[index] == want[index] {
		index++
	}
	excerpt := func(data []byte) string {
		return string(data[max(0, index-40):min(len(data), index+40)])
	}
	return fmt.Sprintf("长度 %d 与 %d，第一处不同在第 %d 字节：%q 与 %q", len(got), len(want), index, excerpt(got), excerpt(want))
}

// TestInlineBytesEncodingMatchesLegacy 固定种子随机生成 2 万组请求（多种 MIME、空数据、几十字节到几 MiB 的数据、多轮对话，夹着文字、
// 函数调用与结果、外部媒体、文件、代码执行、只带签名的 Part 与会报错的写法），改后的 EncodeGenerateContentRequest 与
// EncodeCountTokensRequest 与改前的实现编出的请求体逐字节相同，出错时错误文案也相同（改前的实现不调用新代码，见 legacyEncodePart）；
// 只带内联数据、MIME 与数据都非空的 Part 另逐个核对不报错、与改前相同。竞争检测（-race）下只跑 2000 组、大附件每 250 组
// 一个（8 个）：检测让编码慢一个数量级，2 万组要四十多秒，约占整个包竞争检测耗时的一半；不开 -race 时照常跑 2 万组
func TestInlineBytesEncodingMatchesLegacy(t *testing.T) {
	requests, largeEvery := 20000, 2000
	if raceEnabled {
		requests, largeEvery = 2000, 250
	}
	random := &inlineBytesRandom{rand: rand.New(rand.NewPCG(20261207, 0x0b2a))}
	random.block = random.bytes(1 << 20)
	models := []string{"gemini-3-pro-preview", "models/gemini-2.5-flash", "gemini-omni-1.1-flash", "gemini-3-pro-image-preview"}
	var generated, counted, inlineParts, inlineChecked, largeParts int
	paddings := map[int]int{}
	for index := range requests {
		contents := random.contents()
		if index%largeEvery == 17 {
			// 1～6 MiB 的大附件，接在随机对话之后
			data := random.large(1<<20 + random.rand.IntN(5<<20))
			contents = append(contents, Content{Role: RoleUser, Parts: []Part{{InlineData: &Blob{MIME: random.pick(inlineBytesMIMEs), Data: data}}, {Text: "描述这个附件"}}})
		}
		system := ""
		if random.rand.IntN(10) < 3 {
			system = random.pick(inlineBytesTexts)
		}
		var tools Tools
		if random.rand.IntN(10) == 0 {
			tools.Functions = []FunctionDeclaration{{Name: "lookup", Parameters: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)}}
		}
		model := models[random.rand.IntN(len(models))]
		defaults := GenerationDefaults{MaxOutputTokens: 8192}

		generate := GenerateRequest{Model: model, System: system, Contents: contents, Tools: tools}
		got, gotErr := EncodeGenerateContentRequest(generate, defaults, RequestContext{})
		want, wantErr := legacyEncodeGenerateContentRequest(generate, defaults, RequestContext{})
		if fmt.Sprint(gotErr) != fmt.Sprint(wantErr) || !bytes.Equal(got, want) {
			t.Fatalf("第 %d 组 GenerateContent 与改前不同：错误 %v 与 %v；%s", index, gotErr, wantErr, firstDifference(got, want))
		}
		count := TokenCountRequest{Model: model, System: system, Contents: contents, Tools: tools}
		gotCount, gotCountErr := EncodeCountTokensRequest(count)
		wantCount, wantCountErr := legacyEncodeCountTokensRequest(count)
		if fmt.Sprint(gotCountErr) != fmt.Sprint(wantCountErr) || !bytes.Equal(gotCount, wantCount) {
			t.Fatalf("第 %d 组 CountTokens 与改前不同：错误 %v 与 %v；%s", index, gotCountErr, wantCountErr, firstDifference(gotCount, wantCount))
		}
		if gotCountErr == nil {
			counted++
		}
		// 只带内联数据、MIME 与数据都非空的 Part 逐个核对：encodePart 不得报错，编出的与改前相同。请求因别的 Part 报错时请求级的比较
		// 只比第一处错误，这里不让排在它后面的内联 Part 多报的错藏起来。1 MiB 以上的大附件只在请求级比较（它们接在对话最后、所在请求
		// 大多编码成功），不再各编两遍：竞争检测下编几 MiB 的 JSON 很慢
		for _, content := range contents {
			for _, part := range content.Parts {
				if !inlineOnlyPart(part) || len(part.InlineData.Data) >= 1<<20 {
					continue
				}
				// 一半带显示名（用户轮的写法）、一半不带（模型轮与工具结果轮）
				inlineName := ""
				if inlineChecked%2 == 1 {
					inlineName = "inline-media-1"
				}
				wire, err := encodePart(part, inlineName)
				if err != nil {
					t.Fatalf("第 %d 组：只带内联数据的 Part（MIME %q、%d 字节）编码报错：%v", index, part.InlineData.MIME, len(part.InlineData.Data), err)
				}
				legacyWire, err := legacyEncodePart(part, inlineName)
				if err != nil {
					t.Fatalf("第 %d 组：改前的实现对只带内联数据的 Part 报错：%v", index, err)
				}
				encoded, err := json.Marshal(wire)
				if err != nil {
					t.Fatal(err)
				}
				legacyEncoded, err := json.Marshal(legacyWire)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(encoded, legacyEncoded) {
					t.Fatalf("第 %d 组：只带内联数据的 Part 与改前不同：%s", index, firstDifference(encoded, legacyEncoded))
				}
				inlineChecked++
			}
		}
		if gotErr != nil {
			continue
		}
		generated++
		for _, content := range contents {
			for _, part := range content.Parts {
				if part.InlineData != nil && len(part.InlineData.Data) > 0 {
					inlineParts++
					paddings[len(part.InlineData.Data)%3]++
					if len(part.InlineData.Data) >= 1<<20 {
						largeParts++
					}
				}
			}
		}
	}
	// 随机请求要真的覆盖到内联附件：大部分请求编码成功，内联附件平均每组一个以上（2 万组时以万计），Base64 三种补齐都出现，大附件大多编码成功
	if generated < requests*6/10 || counted < requests*6/10 || inlineParts < requests || inlineChecked < requests || largeParts < requests/largeEvery*7/10 ||
		len(paddings) != 3 {
		t.Fatalf("随机请求覆盖不足：GenerateContent 成功 %d、CountTokens 成功 %d、内联附件 %d、逐个核对的内联 Part %d、大附件 %d、补齐情形 %v",
			generated, counted, inlineParts, inlineChecked, largeParts, paddings)
	}
	t.Logf("GenerateContent 成功 %d 组、CountTokens 成功 %d 组，内联附件 %d 个（其中 1 MiB 以上 %d 个），逐个核对的内联 Part %d 个，补齐情形 %v",
		generated, counted, inlineParts, largeParts, inlineChecked, paddings)
}
