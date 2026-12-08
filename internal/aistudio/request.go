package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
)

// UnverifiedProtocolError 表示当前现场证据尚不足以发送某项能力
type UnverifiedProtocolError struct {
	Feature string
}

// Error 返回未验证协议边界
func (e *UnverifiedProtocolError) Error() string {
	return "AI Studio 协议能力尚无成功现场证据: " + e.Feature
}

// EncodeCountTokensRequest 编码现场确认的 CountTokens 请求
func EncodeCountTokensRequest(request TokenCountRequest) ([]byte, error) {
	tools, explicitTools, err := encodeRequestedTools(request.Tools)
	if err != nil {
		return nil, err
	}
	contents, err := encodeContents(request.Contents)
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

// ParseTokenCount 解码现场确认的 CountTokens field 1
func ParseTokenCount(source io.Reader) (TokenCount, error) {
	raw, err := io.ReadAll(newSparseJSONReader(source))
	if err != nil {
		return TokenCount{}, fmt.Errorf("读取 CountTokens: %w", err)
	}
	root, err := rawArray(raw, "$", raw)
	if err != nil {
		return TokenCount{}, withMethod(err, "CountTokens")
	}
	if len(root) == 0 || isJSONNull(root[0]) {
		return TokenCount{}, &ProtocolEvidenceError{Method: "CountTokens", Path: "$[0]", Detail: "缺少权威 token 总数", Raw: raw}
	}
	count, err := rawInt64(root[0], "$[0]", raw)
	if err != nil {
		return TokenCount{}, withMethod(err, "CountTokens")
	}
	return TokenCount{InputTokens: count}, nil
}

func (c *Client) CountTokens(ctx context.Context, request TokenCountRequest) (TokenCount, error) {
	return c.CountTokensForAccount(ctx, "", request)
}

// CountTokensForAccount 使用指定账户调用权威 token 计数
func (c *Client) CountTokensForAccount(ctx context.Context, accountID string, request TokenCountRequest) (TokenCount, error) {
	body, err := EncodeCountTokensRequest(request)
	if err != nil {
		return TokenCount{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	response, err := c.do(ctx, "CountTokens", accountID, "", body, false)
	if err != nil {
		return TokenCount{}, err
	}
	defer response.Body.Close()
	return ParseTokenCount(response.Body)
}

func encodeContents(contents []Content) ([]any, error) {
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
		encoded, err := encodeContent(content, &pendingCalls, &mediaIndex)
		if err != nil {
			return nil, fmt.Errorf("编码 content %d: %w", index, err)
		}
		wire = append(wire, encoded)
	}
	return wire, nil
}

// encodeContent 编码一条对话轮。mediaIndex 为整个请求内联附件的累计序号：各角色、各轮的内联数据都计数，计数顺序与
// upload.go 给内联附件起 Drive 文件名（inline-media-序号）相同；只有用户轮的内联数据带显示名 inline-media-序号（Blob field 6，
// 原项目 v0.3.17 照官网对齐），模型轮与工具结果轮的只计数、不命名。名字只写进请求体，不改 content（bindingPrompt 照旧只读原内容）
func encodeContent(content Content, pendingCalls *[]FunctionCall, mediaIndex *int) ([]any, error) {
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
		encoded, err := encodePart(part, inlineName)
		if err != nil {
			return nil, fmt.Errorf("编码 part %d: %w", index, err)
		}
		parts = append(parts, encoded)
	}
	return []any{parts, role}, nil
}

// encodePart 编码一个 Part；inlineName 只用于内联数据，非空时写进 Blob field 6（显示名，见 encodeContent）
func encodePart(part Part, inlineName string) ([]any, error) {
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
		// 数据以 []byte 原样放进数组，由 json.Marshal 编成标准 Base64（带填充）字符串：与原先先 EncodeToString 再放进数组编出的
		// 请求体逐字节相同（Base64 字符都不需要 JSON 转义），省掉 EncodeToString 的字节缓冲与转成的字符串两份与 Base64 等长的分配
		// （4 MiB 的图每次编码少分配约 11 MiB，原项目 v0.3.17）。这一项只交给 json.Marshal，不要按 string 读
		blob := []any{part.InlineData.MIME, part.InlineData.Data}
		if inlineName != "" {
			// Blob field 6 为显示名：官网的内联附件在 GenerateContent 与 CountTokens 里都带（原项目 v0.3.17）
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

// encodeToolEnum 把代码执行的枚举名换回编号，与 decodeToolEnum 对称：表里的名称（不分大小写）按表；解码器为不在表里的编号保留的
// <prefix>_<n>（如 LANGUAGE_2、OUTCOME_4）按 n 原样发回；其他名称（解码器按名称保留的、客户端写的）按 0（*_UNSPECIFIED）发送，不报错
// （原先报“未识别的 language/outcome”，客户端回放含这类枚举的历史时整轮 500）
func encodeToolEnum(name string, table map[int64]string, prefix string) int64 {
	name = strings.ToUpper(strings.TrimSpace(name))
	for code, known := range table {
		if known == name {
			return code
		}
	}
	if digits, ok := strings.CutPrefix(name, prefix+"_"); ok {
		if code, err := strconv.ParseInt(digits, 10, 64); err == nil && digits == strconv.FormatInt(code, 10) {
			return code
		}
	}
	return 0
}

func encodeSystemInstruction(system string) []any {
	return []any{[]any{[]any{nil, system}}, "user"}
}

func wireModelName(model string) string {
	if strings.HasPrefix(model, "models/") {
		return model
	}
	return "models/" + model
}

func countTokensNeedsGenerateRequest(contents []Content) bool {
	for _, content := range contents {
		content = attachYouTubeMedia(content)
		for _, part := range content.Parts {
			if part.InlineData != nil || part.ExternalMedia != nil || part.File != nil || part.FunctionCall != nil || part.FunctionResult != nil ||
				part.ExecutableCode != nil || part.CodeExecutionResult != nil {
				return true
			}
		}
	}
	return false
}

func cloneFunctionResult(result *FunctionResult) *FunctionResult {
	cloned := *result
	cloned.Content = append(json.RawMessage(nil), result.Content...)
	return &cloned
}

func setPartThoughtSignature(wire []any, signature string) []any {
	if signature == "" {
		return wire
	}
	for len(wire) <= 14 {
		wire = append(wire, nil)
	}
	wire[14] = signature
	return wire
}
