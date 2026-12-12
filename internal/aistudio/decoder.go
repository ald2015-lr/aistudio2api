package aistudio

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"unicode"
)

// ProtocolEvidenceError 保存无法解释的协议位置和原始值
type ProtocolEvidenceError struct {
	Method string
	Path   string
	Detail string
	Raw    json.RawMessage
	// Err 为导致解析失败的原始错误（如读取上游响应超时），保留错误链供重试判断使用
	Err error
	// betweenFrames 表示 Err 是落在两帧之间、先被 Decoder.More 读到的读流错误（GenerateContent 的 field 1 或根数组的结束括号之前，
	// 见 decodeGenerateItems；Build 的响应列表、Interaction 的事件列表的结束括号之前，见 unterminatedListError）：More 把错误丢掉、
	// 只返回 false，之后再读才拿到。浏览器通道的响应体出错后只报一次、之后报 io.EOF，没有 stickyReadError 之前这里一律是 EOF
	// （Build 与 Interaction 原先不带原错误）；trailingAfterCall 据此按原来的口径判断（见 trailing.go）
	betweenFrames bool
}

// PromptFeedbackError 表示上游拒绝当前输入且没有返回候选
type PromptFeedbackError struct {
	Reason string
	// Message 为上游对拦截原因的说明（promptFeedback.blockReasonMessage），没有时为空。
	// 只进日志与内部错误；公开协议的错误文案由 api 包按 Reason 统一生成，不含这段原文
	Message string
	Raw     json.RawMessage
}

// Unwrap 返回原始错误，使 errors.Is 能识别读取超时、连接断开等可重试的底层错误
func (e *ProtocolEvidenceError) Unwrap() error {
	return e.Err
}

// Error 返回协议证据错误
func (e *ProtocolEvidenceError) Error() string {
	if e.Method == "" {
		return fmt.Sprintf("协议位置 %s: %s", e.Path, e.Detail)
	}
	return fmt.Sprintf("AI Studio %s 协议位置 %s: %s", e.Method, e.Path, e.Detail)
}

// Error 返回上游输入拒绝原因，上游给出说明时附在后面
func (e *PromptFeedbackError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("AI Studio 拒绝当前输入: %s: %s", e.Reason, e.Message)
	}
	return fmt.Sprintf("AI Studio 拒绝当前输入: %s", e.Reason)
}

// Unwrap 将输入拒绝映射为无效请求
func (e *PromptFeedbackError) Unwrap() error {
	return ErrInvalidArgument
}

// sparseJSONReader 把官网 JSON+protobuf 的稀疏数组（[,1]、[1,,2]、[1,]）补成标准 JSON（[null,1]、[1,null,2]、[1,null]）：数组空位前
// 补 "null"，其余字节原样输出。非空位的字节直接写进调用方的缓冲区，空位时 "null" 与后面的逗号或右括号放在固定数组 hole 里输出
// （与上游 Mag1cFall/AIStudio2API 4427292 相同）；原先每个字节都分配一个新切片，带图与长回复的流解码有几百万次分配
type sparseJSONReader struct {
	source        *bufio.Reader
	pending       []byte
	hole          [5]byte
	inString      bool
	escaped       bool
	previousToken byte
}

func newSparseJSONReader(source io.Reader) io.Reader {
	return &sparseJSONReader{source: bufio.NewReader(source)}
}

func (r *sparseJSONReader) Read(destination []byte) (int, error) {
	written := 0
	for written < len(destination) {
		if len(r.pending) > 0 {
			count := copy(destination[written:], r.pending)
			r.pending = r.pending[count:]
			written += count
			continue
		}
		if written > 0 && r.source.Buffered() == 0 {
			return written, nil
		}
		value, err := r.source.ReadByte()
		if err != nil {
			if written > 0 {
				return written, nil
			}
			return 0, err
		}
		if r.emptySlot(value) {
			// pending 指向 hole：下一次读取新字节之前一定先把它输出完，hole 不会被提前覆盖
			r.pending = append(append(r.hole[:0], "null"...), value)
			continue
		}
		destination[written] = value
		written++
	}
	return written, nil
}

// emptySlot 按 value 更新扫描状态（是否在字符串里、转义、上一个非空白字符），返回 value 之前是否为数组空位：
// 字符串外的逗号紧跟在左括号或逗号之后，或右括号紧跟在逗号之后
func (r *sparseJSONReader) emptySlot(value byte) bool {
	if r.inString {
		if r.escaped {
			r.escaped = false
		} else if value == '\\' {
			r.escaped = true
		} else if value == '"' {
			r.inString = false
		}
		return false
	}
	if value == '"' {
		r.inString = true
	}
	empty := value == ',' && (r.previousToken == '[' || r.previousToken == ',') || value == ']' && r.previousToken == ','
	if !unicode.IsSpace(rune(value)) {
		r.previousToken = value
	}
	return empty
}

func decodeJSONValue(raw []byte) (json.RawMessage, error) {
	decoder := json.NewDecoder(newSparseJSONReader(bytes.NewReader(raw)))
	decoder.UseNumber()
	var value json.RawMessage
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("JSON+protobuf 包含多个根值")
		}
		return nil, err
	}
	return value, nil
}

// streamBreakPlace 为解码 GenerateContent 流出错时进行到哪里（见 decodeGenerateItems）
type streamBreakPlace int

const (
	// breakInside 为出错落在一个值的中间（帧或流尾读到一半），或者不是读流出错（JSON 语法错误、形状不符、流尾的上游错误等）
	breakInside streamBreakPlace = iota
	// breakBetween 为读流出错或提前结束落在两个值之间（两帧之间、field 1 或根数组的结束括号之前）：已经收到的帧都是完整的
	breakBetween
	// breakAfterRoot 为根数组已经闭合（结尾括号已收到）之后才读流出错
	breakAfterRoot
	// breakTrailer 为流尾 google.rpc 状态是上游错误（帧都已收到）：完成帧 stop 之后的这种错误在抗截断范围内按回答已完整处理
	// （见 completed_trailer.go），其余照旧返回
	breakTrailer
)

// betweenValues 判断 JSON 解码器的错误是读流出错或提前结束、且落在两个值之间：不是 JSON 语法错误，缓冲里也没有读到一半的值
// （剩下的只有空白）。Token 读不出下一个记号时缓冲里只有空白；Decode 出错时缓冲里是这个值已经收到的部分，逗号之后什么都没收到时为空
// （干净结束时报 io.EOF，收到一部分时报 io.ErrUnexpectedEOF）。稀疏补全把待输出的字节交完才会交出底层的读错误，不会留在中间
func betweenValues(decoder *json.Decoder, err error) bool {
	var syntax *json.SyntaxError
	if err == nil || errors.As(err, &syntax) {
		return false
	}
	rest, _ := io.ReadAll(decoder.Buffered())
	return len(bytes.TrimSpace(rest)) == 0
}

// breakAt 返回解码器出错的位置：落在两个值之间时为 place，否则为 breakInside
func breakAt(decoder *json.Decoder, err error, place streamBreakPlace) streamBreakPlace {
	if betweenValues(decoder, err) {
		return place
	}
	return breakInside
}

// afterMoreError 为 Decoder.More 返回 false 之后、读 field 1 或根数组的结束括号时 Token 报的错误。两帧之间读流出错时 More 先读到错误、
// 把它丢掉只返回 false，这里再读一次才拿到（底层正文包了 stickyReadError，拿到的是原错误；干净结束时为 io.EOF），记为 betweenFrames
func afterMoreError(decoder *json.Decoder, path string, err error) (streamBreakPlace, error) {
	place := breakAt(decoder, err, breakBetween)
	return place, &ProtocolEvidenceError{
		Method: "GenerateContent", Path: path, Detail: err.Error(), Err: err, betweenFrames: place == breakBetween,
	}
}

// unterminatedListError 为 Build 的响应列表、Interaction 的事件列表读不到结束括号时的协议证据错误，detail 为原来的写法
// （“响应列表没有正常结束”“事件列表没有正常结束”）。Decoder.More 返回 false 之后 Token 读出的错误多半是两个元素之间读流出错：
// More 把错误丢掉，Token 再读才拿到（底层正文包了 stickyReadError，拿到的是原错误）。这时与 GenerateContent 的 afterMoreError 相同，
// 写原错误、错误链上是原错误、记为 betweenFrames（Build 已交出函数调用时 trailingAfterCall 照旧按上游结束生成判断）；原先只写 detail、
// 不带原错误，页面读流报错、BiDi 断开、浏览器无回应在账本与日志里都看不出来。干净结束（io.EOF）、JSON 语法错误（列表里出现 }）
// 与读到的不是结束括号时照旧只写 detail、不带原错误
func unterminatedListError(method string, decoder *json.Decoder, err error, detail string) *ProtocolEvidenceError {
	var syntax *json.SyntaxError
	if err == nil || err == io.EOF || errors.As(err, &syntax) {
		return &ProtocolEvidenceError{Method: method, Path: "$[0]", Detail: detail}
	}
	return &ProtocolEvidenceError{Method: method, Path: "$[0]", Detail: err.Error(), Err: err, betweenFrames: betweenValues(decoder, err)}
}

// decodeGenerateItems 按网络顺序读取 GenerateContent 流 [[帧...], 流尾状态]，逐帧交给 consume。出错时另返回出错的位置（见 streamBreakPlace）：
// 读流出错或提前结束落在两个值之间、或根数组已经闭合时，由 DecodeGenerateStream 判断回答是否已经完整
func decodeGenerateItems(source io.Reader, consume func(json.RawMessage) error) (streamBreakPlace, error) {
	decoder := json.NewDecoder(newSparseJSONReader(source))
	decoder.UseNumber()
	rootStart, err := decoder.Token()
	if err != nil {
		return breakInside, &ProtocolEvidenceError{Method: "GenerateContent", Path: "$", Detail: err.Error(), Err: err}
	}
	if delimiter, ok := rootStart.(json.Delim); !ok || delimiter != '[' {
		return breakInside, &ProtocolEvidenceError{Method: "GenerateContent", Path: "$", Detail: "根值不是数组"}
	}
	if !decoder.More() {
		return breakInside, &ProtocolEvidenceError{Method: "GenerateContent", Path: "$", Detail: "根数组缺少 field 1"}
	}
	fieldStart, err := decoder.Token()
	if err != nil {
		return breakInside, &ProtocolEvidenceError{Method: "GenerateContent", Path: "$[0]", Detail: err.Error(), Err: err}
	}
	// field 1 为 null（[null,[code,message]] 这种只有流尾状态的形状）：没有帧，照常读取流尾，流尾是错误时交出上游错误，
	// 否则由完成帧校验报“流结束前没有完成帧”（原先报“field 1 不是 repeated 数组”，丢掉了流尾的状态码）
	if fieldStart != nil {
		if delimiter, ok := fieldStart.(json.Delim); !ok || delimiter != '[' {
			return breakInside, &ProtocolEvidenceError{Method: "GenerateContent", Path: "$[0]", Detail: "field 1 不是 repeated 数组"}
		}
		index := 0
		for decoder.More() {
			var raw json.RawMessage
			if err := decoder.Decode(&raw); err != nil {
				return breakAt(decoder, err, breakBetween),
					&ProtocolEvidenceError{Method: "GenerateContent", Path: fmt.Sprintf("$[0][%d]", index), Detail: err.Error(), Err: err}
			}
			if err := consume(append(json.RawMessage(nil), raw...)); err != nil {
				return breakInside, err
			}
			index++
		}
		if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
			if err != nil {
				return afterMoreError(decoder, "$[0]", err)
			}
			return breakInside, &ProtocolEvidenceError{Method: "GenerateContent", Path: "$[0]", Detail: "field 1 没有正常结束"}
		}
	}
	fieldIndex := 1
	for decoder.More() {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return breakAt(decoder, err, breakBetween),
				&ProtocolEvidenceError{Method: "GenerateContent", Path: fmt.Sprintf("$[%d]", fieldIndex), Detail: err.Error(), Err: err}
		}
		// 流尾 google.rpc 状态 [[...帧], [code, message, details]]：code 不为 0 时按状态码返回上游错误（429 冷却换号、5xx 重试、
		// 400 按请求错误）。原先跳过，最后都成了“流结束前没有完成帧”。完成帧之后的流尾错误同样返回，先于完成帧校验
		if fieldIndex == 1 {
			if err := playgroundTrailerError(raw); err != nil {
				return breakTrailer, err
			}
		}
		fieldIndex++
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
		if err != nil {
			return afterMoreError(decoder, "$", err)
		}
		return breakInside, &ProtocolEvidenceError{Method: "GenerateContent", Path: "$", Detail: "根数组没有正常结束"}
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return breakInside, &ProtocolEvidenceError{Method: "GenerateContent", Path: "$", Detail: "响应后存在第二个根值", Raw: extra}
		}
		// 根数组已经闭合之后读流出错（如浏览器在 HTTP/2 流结束之前断开）：根数组后面只有空白时按完成处理，见 DecodeGenerateStream
		return breakAt(decoder, err, breakAfterRoot), &ProtocolEvidenceError{Method: "GenerateContent", Path: "$", Detail: err.Error(), Err: err}
	}
	return breakInside, nil
}

// trailerError 解码流式响应列表之后的 google.rpc 状态 [code, message, details]：code 为 0 时返回 nil，否则按状态码换算的 HTTP 状态
// 返回带 ErrorInfo 与 RetryInfo 的 RPCError。流尾为 null、[] 或状态码为 null（JSON+protobuf 省略了默认值 0）时按 0（成功）处理，
// 写一行容错日志（tolerance 为 nil 时不写）；状态不是数组或状态码不是整数时返回协议错误。Playground GenerateContent、Build 代理与
// Interaction 共用
func trailerError(method string, raw json.RawMessage, tolerance *decodeTolerance) error {
	if isJSONNull(raw) {
		tolerance.note(method, "$[1]", "流尾状态为 null，按 0（成功）", raw)
		return nil
	}
	status, err := rawArray(raw, "$[1]", raw)
	if err != nil {
		return &ProtocolEvidenceError{Method: method, Path: "$[1]", Detail: "流尾状态无效", Raw: cloneRaw(raw)}
	}
	if len(status) == 0 || isJSONNull(status[0]) {
		tolerance.note(method, "$[1][0]", "流尾状态码省略或为 null，按 0（成功）", raw)
		return nil
	}
	code, err := rawInt64(status[0], "$[1][0]", raw)
	if err != nil {
		return withMethod(err, method)
	}
	if code == 0 {
		return nil
	}
	statusCode := http.StatusBadGateway
	if mapped, ok := interactionStatusHTTP[code]; ok {
		statusCode = mapped
	}
	// 按完整状态解码，保留 ErrorInfo 与 RetryInfo
	return DecodeRPCError(method, statusCode, raw)
}

// playgroundTrailerError 解码 Playground GenerateContent 的流尾：是 google.rpc 状态（数组，第一项为整数状态码）时按 trailerError 处理；
// null、空数组与其他形状照旧忽略，不因为没见过的流尾让原本正常的回复失败
func playgroundTrailerError(raw json.RawMessage) error {
	status, err := rawArray(raw, "$[1]", raw)
	if err != nil || len(status) == 0 {
		return nil
	}
	if _, err := rawInt64(status[0], "$[1][0]", raw); err != nil {
		return nil
	}
	return trailerError("GenerateContent", raw, nil)
}

// errMissingFinishFrame 表示生成流正常结束却没有完成帧（FrameDecoder.End、BuildStreamDecoder.End 的错误链上带着它）
var errMissingFinishFrame = errors.New("流结束前没有完成帧")

// StreamInterrupted 判断生成流在完成帧之前中断：正常结束却没有完成帧，或响应在 JSON 结构中途就结束了（解码报 io.ErrUnexpectedEOF、
// 读到 io.EOF，即响应被截断）。连接重置、HTTP/2 流被重置这类读取错误由调用方从读取器上判断（见 streamReadFailure）。
//
// 只认这几种：上游字段类型变了（json.UnmarshalTypeError）、函数调用缺少名称、JSON 语法错误等确定性的格式不符不算中断，
// 同一账号重发只会得到同样的结果；读取超时与取消也不算（由本服务的期限处理）
func StreamInterrupted(err error) bool {
	if errors.Is(err, errMissingFinishFrame) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var evidence *ProtocolEvidenceError
	return errors.As(err, &evidence) && evidence.Err == io.EOF
}

func rawArray(raw json.RawMessage, path string, evidence json.RawMessage) ([]json.RawMessage, error) {
	var values []json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&values); err != nil {
		return nil, &ProtocolEvidenceError{Path: path, Detail: "期望数组", Raw: cloneEvidence(raw, evidence)}
	}
	return values, nil
}

func rawString(raw json.RawMessage, path string, evidence json.RawMessage) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", &ProtocolEvidenceError{Path: path, Detail: "期望字符串", Raw: cloneEvidence(raw, evidence)}
	}
	return value, nil
}

func rawInt64(raw json.RawMessage, path string, evidence json.RawMessage) (int64, error) {
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&number); err != nil {
		return 0, &ProtocolEvidenceError{Path: path, Detail: "期望整数", Raw: cloneEvidence(raw, evidence)}
	}
	value, err := strconv.ParseInt(number.String(), 10, 64)
	if err != nil {
		return 0, &ProtocolEvidenceError{Path: path, Detail: "期望整数", Raw: cloneEvidence(raw, evidence)}
	}
	return value, nil
}

func rawFloat64(raw json.RawMessage, path string, evidence json.RawMessage) (float64, error) {
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&number); err != nil {
		return 0, &ProtocolEvidenceError{Path: path, Detail: "期望数字", Raw: cloneEvidence(raw, evidence)}
	}
	value, err := strconv.ParseFloat(number.String(), 64)
	if err != nil {
		return 0, &ProtocolEvidenceError{Path: path, Detail: "期望数字", Raw: cloneEvidence(raw, evidence)}
	}
	return value, nil
}

func rawBool(raw json.RawMessage, path string, evidence json.RawMessage) (bool, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("1")) {
		return true, nil
	}
	if bytes.Equal(bytes.TrimSpace(raw), []byte("0")) {
		return false, nil
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, &ProtocolEvidenceError{Path: path, Detail: "期望布尔值", Raw: cloneEvidence(raw, evidence)}
	}
	return value, nil
}

func rawAt(values []json.RawMessage, index int) json.RawMessage {
	if index < 0 || index >= len(values) {
		return nil
	}
	return values[index]
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func cloneEvidence(primary json.RawMessage, fallback json.RawMessage) json.RawMessage {
	if len(primary) > 0 {
		return append(json.RawMessage(nil), primary...)
	}
	return append(json.RawMessage(nil), fallback...)
}
