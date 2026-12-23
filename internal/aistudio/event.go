package aistudio

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// FrameDecoder 将 field 1 repeated 帧转换为规范事件
type FrameDecoder struct {
	usage     *Usage
	finished  bool
	lastFrame json.RawMessage
	// continuable 表示本轮按官网自动续写编码（long- 请求、模型有能力码 91，见 continuation.go）：读取候选 field 9 的续写 token
	continuable bool
	// continueAtMaxTokens 表示本轮的累计输出上限低于请求的输出总上限：以 max_tokens 结束且同一帧带续写 token 时也转入下一轮
	continueAtMaxTokens bool
	// latestToken 为本轮已出现的最近一个续写 token
	latestToken string
	// frames 为本解码器已读到的帧数；midTokenFrame 为本轮第一个带续写 token 的中间帧（没有结束原因的帧）的序号（从 1 计，没有时为 0）。
	// 只作观测（官网续写中途断开的这一轮写进中断记录，见 interrupt_record.go）：上游会不会在中间帧也给续写凭证没有实测，供以后研究
	// “带最近凭证重发”的官网断点续写，第一期不依赖它
	frames, midTokenFrame int
	// continuation 为本轮结束后下一轮使用的续写 token；continuationRequired 表示上游以终止原因 22 或带 token 的 max_tokens
	// 要求续写（本轮不形成终态，不发出用量与结束事件）
	continuation         string
	continuationRequired bool
	// finishCode 为本轮完成帧的终止原因编号（续写循环判断是否转入下一轮）
	finishCode int64
	// tolerance 为本请求的解码容错记录（见 decode_tolerance.go）；没有设置时第一次容错时新建，只在这个解码器内去重
	tolerance *decodeTolerance
	// pendingFinish 表示出现过读不出的结束原因、还没有能识别的结束原因：不在中间帧定终态，流正常结束时由 flushPendingFinish 按
	// unspecified 结束；pendingFinishMessage 为那一帧的结束说明
	pendingFinish        bool
	pendingFinishMessage string
	// finishPadded 表示本轮的结束是 flushPendingFinish 补出的 unspecified：finishCode 的 0 不是上游给的编号，中断记录不带编号（见 generationCause）
	finishPadded bool
	// producedContent 表示本解码器已产出过内容事件（正文、思考、工具调用、媒体等）：之后读不出的 promptFeedback 不再按输入拦截
	// （正文已经出来，不可能是输入拦截；也不会再重新生成），按未拦截继续
	producedContent bool
	// live 表示解码 Live 会话的 Part（parseBidiContent）：inline media 没有 MIME 时保留为空（Live 客户端按缺省的 PCM 处理），不按文件头判断
	live bool
	// generation 为本流保留的那条生成的标记（帧索引 4 的 [id, 序号] 中 id 的原文）：上游偶尔在同一个流里交错发出两条独立生成，
	// 只保留第一条出现候选帧（候选不为空）的生成，其他标记的帧整帧丢弃（见 generationMarker）。空串表示还没有出现带标记的候选帧
	generation string
	// outputAfterFinish 表示完成帧之后的帧又交出了事件（正文、工具调用、来源等）：回答在完成帧时还没有完整，之后读流中断不按完成处理
	outputAfterFinish bool
	// streamBreak 为回答已经完整之后读流中断、按正常完成处理的那一次（见 stream_break.go）：DecodeGenerateStream 记下，
	// 调用方在完成帧校验之后经 settleStreamBreak 写 WARN
	streamBreak *streamBreak
	// acceptCompletedTrailer 为抗截断范围内的请求（建出了续写计划）：完成帧 stop 之后的流尾错误按回答已完整处理，记在 trailerAfterStop，
	// 由调用方挂到结束事件上（见 completed_trailer.go）；为假时与原来相同，流尾错误照旧返回
	acceptCompletedTrailer bool
	trailerAfterStop       *CompletedTrailerError
	// shape 为本轮带内容（有正文）的帧的形态（见 frame_shape.go，只观测）；contentRole、contentParts 为 decodeContent 刚读到的 content
	// 是否带角色 "model" 与片段数
	shape        frameShapeTracker
	contentRole  bool
	contentParts int
	// wrapCalls 为这一轮发出的请求用了 full- 的工具包裹（见 wrap.go）：带 final 调用的帧也记形态
	wrapCalls bool
}

// gcMethod 为 Playground GenerateContent 写进协议证据与容错日志的方法名
const gcMethod = "GenerateContent"

// tol 返回本解码器的容错记录
func (d *FrameDecoder) tol() *decodeTolerance {
	if d.tolerance == nil {
		d.tolerance = newDecodeTolerance(nil, "")
	}
	return d.tolerance
}

// NewFrameDecoder 创建单次 GenerateContent 的有状态解码器
func NewFrameDecoder() *FrameDecoder {
	return &FrameDecoder{}
}

// Decode 解码一条 repeated 流帧。结构性问题（field 1 里的 null 或稀疏元素、空帧、候选为空数组）跳过这一帧或这一项，多个候选取第一个；
// 引用、grounding 与用量解码失败只丢掉这一项（用量走本地估算）；帧、候选、content 或正文不是能读的形状时仍按协议证据错误返回
func (d *FrameDecoder) Decode(raw json.RawMessage) ([]Event, error) {
	d.frames++
	d.lastFrame = append(json.RawMessage(nil), raw...)
	if isJSONNull(raw) {
		// field 1 里的 null（[[,<帧>]] 经稀疏补全后同样是 null）：没有内容，跳过
		d.tol().note(gcMethod, "$[0][]", "field 1 的元素为 null，已跳过", raw)
		return nil, nil
	}
	frame, err := rawArray(raw, "$[0][]", raw)
	if err != nil {
		return nil, withMethod(err, gcMethod)
	}
	if len(frame) == 0 {
		d.tol().note(gcMethod, "$[0][]", "空帧，已跳过", raw)
		return nil, nil
	}
	marker := generationMarker(frame)
	if marker != "" && d.generation != "" && marker != d.generation {
		// 同一流交错的另一条生成（正文、工具调用、用量、结束原因与流尾帧都各有一份）：整帧丢弃，免得正文与工具调用重复、
		// 结束之后还有内容、用量被另一条覆盖
		d.tol().note(gcMethod, "$[0][][4]", "同一流交错多条生成，只保留第一条，已丢弃其他生成的帧", rawAt(frame, 4))
		return nil, nil
	}
	if isJSONNull(frame[0]) {
		if feedbackRaw := rawAt(frame, 1); !isJSONNull(feedbackRaw) {
			if err := d.decodePromptFeedback(feedbackRaw, raw); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	candidates, err := rawArray(frame[0], "$[0][][0]", raw)
	if err != nil {
		return nil, withMethod(err, gcMethod)
	}
	if len(candidates) == 0 {
		// 候选为空数组：这一帧没有内容。promptFeedback 与 frame 0 为 null 时一样读取：真正的输入拦截写成 [[],[1,…]] 时照旧按拦截结束，
		// 不跳过（跳过后流里没有完成帧，会按“没有完成帧”在同账号重新生成，最后对外 500 而不是 400）；没有拦截时用量照常读取。
		// 跳过候选的容错日志在判断拦截之后写：真正的拦截不再多写一行“已跳过候选”
		if feedbackRaw := rawAt(frame, 1); !isJSONNull(feedbackRaw) {
			if err := d.decodePromptFeedback(feedbackRaw, raw); err != nil {
				return nil, err
			}
		}
		d.tol().note(gcMethod, "$[0][][0]", "候选为空数组，已跳过候选", frame[0])
		d.decodeFrameUsage(frame, nil, raw)
		return nil, nil
	}
	if marker != "" && d.generation == "" {
		// 第一个带生成标记、候选不为空的帧决定保留哪条生成。frame 0 为 null 的帧（流首帧、流尾帧）与候选为空数组的帧（只带用量）不决定：
		// 另一条生成的用量帧先到时按它锁定，会把随后真正出内容的那条整条丢弃（流里没有完成帧，按“没有完成帧”重新生成或失败）。
		// 锁定前读到的用量会被保留那条随后的用量帧覆盖
		d.generation = marker
	}
	if len(candidates) > 1 {
		// 其余候选也必须是数组或 null：有标量（如 [content, 1]）说明这一层不是候选列表（嵌套层次变了），取第一个会把错位的数据当正文交出，
		// 仍按协议证据错误返回
		for index, extra := range candidates[1:] {
			if _, err := rawArray(extra, fmt.Sprintf("$[0][][0][%d]", index+1), raw); err != nil {
				return nil, &ProtocolEvidenceError{
					Method: gcMethod, Path: fmt.Sprintf("$[0][][0][%d]", index+1), Detail: "候选列表里有不是数组的元素，嵌套层次与现场确认的不同",
					Raw: cloneRaw(raw),
				}
			}
		}
		// 本服务只请求一个候选（OpenAI n、Gemini candidateCount 不是 1 时按 400 拒绝），客户端也只要一个：取第一个
		d.tol().note(gcMethod, "$[0][][0]", "多个候选，只取第一个", toleranceText("候选数=%d", len(candidates)))
	}
	candidate, err := rawArray(candidates[0], "$[0][][0][0]", raw)
	if err != nil {
		return nil, withMethod(err, gcMethod)
	}
	finishRaw := rawAt(candidate, 1)
	frameToken := ""
	if d.continuable {
		// 候选 field 9（JSON 索引 8）为官网自动续写的续写 token：不是字符串时忽略
		_ = json.Unmarshal(rawAt(candidate, 8), &frameToken)
		if frameToken != "" {
			d.latestToken = frameToken
			if d.midTokenFrame == 0 && isJSONNull(finishRaw) {
				d.midTokenFrame = d.frames
			}
		}
	}
	events := make([]Event, 0, 4)
	if len(candidate) > 0 && !isJSONNull(candidate[0]) {
		contentEvents, err := d.decodeContent(candidate[0], raw)
		if err != nil {
			return nil, err
		}
		if len(contentEvents) > 0 {
			d.producedContent = true
		}
		plain := visibleTextBytes(contentEvents)
		textBytes := plain
		if d.wrapCalls {
			// 工具包裹的这一轮：带 final 调用的帧也算带内容（docs/anti-truncation.md 3.4 第 21 行），字节数按参数计
			textBytes += wrapCallBytes(contentEvents)
		}
		if textBytes > 0 {
			// 带正文的帧记下形态（字段有无、片段数与正文字节数，不含内容），供“断流前最后一帧”的观测（见 frame_shape.go）
			d.shape.observe(frameShape{
				role: d.contentRole, usage: !isJSONNull(rawAt(frame, 2)), marker: marker != "", finish: !isJSONNull(finishRaw),
				parts: d.contentParts, textBytes: textBytes, plain: plain,
			})
		}
		events = append(events, contentEvents...)
	}
	if citationsRaw := rawAt(candidate, 6); !isJSONNull(citationsRaw) {
		citations := d.decodeCitations(citationsRaw)
		for index := range citations {
			citation := citations[index]
			events = append(events, Event{Kind: EventCitation, Citation: &citation})
		}
	}
	if groundingRaw := rawAt(candidate, 7); !isJSONNull(groundingRaw) {
		if grounding, ok := decodeGroundingMetadata(groundingRaw, "$[0][][0][0][7]", raw, d.tol()); ok {
			events = append(events, Event{Kind: EventGrounding, Grounding: &grounding})
		}
	}
	d.decodeFrameUsage(frame, events, raw)
	if isJSONNull(finishRaw) {
		return events, nil
	}
	finishCode, finishReason, state := d.decodeFinish(finishRaw)
	// candidate field 4 为上游对结束原因的说明（finishMessage），只是诊断信息：不是字符串时忽略
	var finishMessage string
	_ = json.Unmarshal(rawAt(candidate, 3), &finishMessage)
	switch state {
	case finishBlank:
		// 空白的结束原因等同未设置：这一帧不结束
		return events, nil
	case finishUnreadable:
		// 读不出的结束原因不在这一帧定终态（中间帧提前结束会丢掉后面真正的结束原因与续写判断）：记为待定，后面的帧出现能识别的
		// 结束原因时以后者为准，流正常结束时仍只有待定的才按 unspecified 结束（flushPendingFinish）
		if !d.finished && !d.pendingFinish {
			d.pendingFinish = true
			d.pendingFinishMessage = strings.TrimSpace(finishMessage)
		}
		return events, nil
	}
	if d.continuable && !d.finished && (finishCode == 22 || finishCode == 2 && frameToken != "" && d.continueAtMaxTokens) {
		// 官网自动续写：本轮不形成终态，用量（d.usage）与续写 token 交给续写循环，下一轮带 token 接着生成
		d.continuationRequired = true
		d.continuation = d.latestToken
		d.finishCode = finishCode
		d.finished = true
		return events, nil
	}
	if !d.finished {
		d.finishCode = finishCode
		if d.usage != nil {
			usage := *d.usage
			events = append(events, Event{Kind: EventUsage, Usage: &usage})
		}
		events = append(events, Event{Kind: EventFinish, FinishReason: finishReason, FinishMessage: strings.TrimSpace(finishMessage)})
		d.finished = true
	}
	return events, nil
}

// generationMarker 返回帧索引 4 的生成标记 [id, 序号] 中 id 的原文（去掉首尾空白）：只认恰好两项、id 为字符串或数字、序号为数字的形状，
// 其他形状（缺位、null、不是数组、项数或类型不符）返回空串，这一帧不按生成标记过滤（索引 4 以后若有别的用途，不会因此丢帧）
func generationMarker(frame []json.RawMessage) string {
	raw := rawAt(frame, 4)
	if isJSONNull(raw) {
		return ""
	}
	var marker []json.RawMessage
	if json.Unmarshal(raw, &marker) != nil || len(marker) != 2 {
		return ""
	}
	id := bytes.TrimSpace(marker[0])
	if len(id) == 0 || !isJSONNumber(marker[1]) {
		return ""
	}
	if id[0] == '"' {
		var text string
		if json.Unmarshal(id, &text) != nil {
			return ""
		}
	} else if !isJSONNumber(id) {
		return ""
	}
	return string(id)
}

// isJSONNumber 判断原文是一个 JSON 数字（不是字符串、null、布尔或其他）
func isJSONNumber(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '-' && (trimmed[0] < '0' || trimmed[0] > '9') {
		return false
	}
	var number json.Number
	return json.Unmarshal(trimmed, &number) == nil
}

// flushPendingFinish 在流正常结束（流尾不是错误）后调用：出现过读不出的结束原因、之后再没有能识别的结束原因时，按 unspecified 结束，
// 交出用量与结束事件；其他情况返回 nil
func (d *FrameDecoder) flushPendingFinish() []Event {
	if d.finished || !d.pendingFinish {
		return nil
	}
	d.finished = true
	d.finishCode = 0
	d.finishPadded = true
	events := make([]Event, 0, 2)
	if d.usage != nil {
		usage := *d.usage
		events = append(events, Event{Kind: EventUsage, Usage: &usage})
	}
	// 结束原因读不出：可能是本服务没读懂的拦截原因，抗截断按明确拦截处理（Event.FinishUnreadable，docs/anti-truncation.md 3.4）
	return append(events, Event{Kind: EventFinish, FinishReason: "unspecified", FinishMessage: d.pendingFinishMessage, FinishUnreadable: true})
}

// decodeFrameUsage 读取帧 field 3 的用量：挂到本帧事件上供降级判定，完整时记为本轮用量；解码失败时丢掉已记的用量（走本地估算）
func (d *FrameDecoder) decodeFrameUsage(frame []json.RawMessage, events []Event, evidence json.RawMessage) {
	usageRaw := rawAt(frame, 2)
	if isJSONNull(usageRaw) {
		return
	}
	annotateUsageProgress(events, usageRaw)
	usage, complete, ok := decodeUsage(usageRaw, d.tol())
	if !ok {
		d.usage = nil
		return
	}
	if complete {
		d.usage = &usage
	}
}

// finishReasonCodes 为结束原因名称（Gemini API 枚举名去掉 FINISH_REASON_ 前缀后的小写）到编号的换算，上游把结束原因写成名称时用
var finishReasonCodes = func() map[string]int64 {
	codes := make(map[string]int64)
	for code := int64(0); code <= 22; code++ {
		if name := decodeFinishReason(code); !strings.HasPrefix(name, "provider_") {
			codes[name] = code
		}
	}
	return codes
}()

// finishState 为一帧结束原因的读取结果
type finishState int

const (
	// finishRead 为读出了结束原因
	finishRead finishState = iota
	// finishBlank 为空白字符串：等同这一帧没有结束原因
	finishBlank
	// finishUnreadable 为读不出（对象、数组、不像枚举名的字符串）
	finishUnreadable
)

// finishEnumName 匹配枚举样式的结束原因名称（大写字母开头，只有大写字母、数字与下划线）；"model" 这类小写词不是结束原因
var finishEnumName = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// decodeFinish 读取候选 field 2 的结束原因：整数按编号；带小数的数与数字字符串按整数换算；名称（如 "STOP"，可带 FINISH_REASON_ 前缀）
// 按表换算，不在表里的枚举样式名称保留为小写名称（编号 -1）；空白字符串等同没有结束原因（finishBlank）；其他写法读不出（finishUnreadable，
// 由 Decode 记为待定）。只有整数是原本的写法，其余写一行容错日志
func (d *FrameDecoder) decodeFinish(raw json.RawMessage) (int64, string, finishState) {
	path := "$[0][][0][0][1]"
	if code, err := rawInt64(raw, path, raw); err == nil {
		return code, decodeFinishReason(code), finishRead
	}
	if code, ok := lenientInt64(raw); ok {
		d.tol().note(gcMethod, path, "结束原因不是整数，按编号换算", raw)
		return code, decodeFinishReason(code), finishRead
	}
	var name string
	if json.Unmarshal(raw, &name) == nil {
		name = strings.TrimSpace(name)
		if name == "" {
			d.tol().note(gcMethod, path, "结束原因为空串，按这一帧没有结束原因", raw)
			return 0, "", finishBlank
		}
		reason := strings.ToLower(strings.TrimPrefix(strings.ToUpper(name), "FINISH_REASON_"))
		if code, ok := finishReasonCodes[reason]; ok {
			d.tol().note(gcMethod, path, "结束原因写成名称，按名称换算", raw)
			return code, reason, finishRead
		}
		if finishEnumName.MatchString(name) {
			d.tol().note(gcMethod, path, "结束原因名称不在表里，保留为小写可读名", raw)
			return -1, reason, finishRead
		}
	}
	d.tol().note(gcMethod, path, "结束原因无法识别，后面没有能识别的结束原因时按 unspecified 结束", raw)
	return 0, "unspecified", finishUnreadable
}

// decodePromptFeedback 解码 frame 0 为 null 或候选为空数组时的 promptFeedback：有拦截原因时返回输入拦截错误；拦截原因为 null、缺位或
// 空白字符串时不是拦截，跳过这一帧继续读取（原先按协议证据错误中止）。promptFeedback 本身不是数组（如 {"blockReason":1}）时读不出
// 有没有拦截：还没有产出内容时与拦截原因无法识别时一样按 unspecified 拦截（按未拦截跳过会让流里没有完成帧，在同账号重新生成）；
// 已产出内容时正文已经出来，不可能是输入拦截，也不会再重新生成，按未拦截继续
func (d *FrameDecoder) decodePromptFeedback(raw json.RawMessage, evidence json.RawMessage) error {
	feedback, err := rawArray(raw, "$[0][][1]", evidence)
	if err != nil && d.producedContent {
		d.tol().note(gcMethod, "$[0][][1]", "promptFeedback 不是数组，已有正文，按未拦截继续", raw)
		return nil
	}
	if err != nil {
		d.tol().note(gcMethod, "$[0][][1]", "promptFeedback 不是数组，按 unspecified 拦截", raw)
		return &PromptFeedbackError{Reason: "unspecified", Raw: append(json.RawMessage(nil), raw...)}
	}
	reasonRaw := rawAt(feedback, 0)
	var blank string
	if isJSONNull(reasonRaw) || json.Unmarshal(reasonRaw, &blank) == nil && strings.TrimSpace(blank) == "" {
		// 拦截原因为 null、缺位或空白字符串：都是没有拦截原因
		d.tol().note(gcMethod, "$[0][][1][0]", "promptFeedback 没有拦截原因，按未拦截继续", raw)
		return nil
	}
	// 有拦截原因时照旧按拦截处理：整数按编号；带小数的数按编号换算，名称（如 "SAFETY"）按名称，其他写法按 unspecified
	reason := "unspecified"
	var name string
	if code, err := rawInt64(reasonRaw, "$[0][][1][0]", evidence); err == nil {
		reason = decodePromptBlockReason(code)
	} else if code, ok := lenientInt64(reasonRaw); ok {
		d.tol().note(gcMethod, "$[0][][1][0]", "拦截原因不是整数，按编号换算", reasonRaw)
		reason = decodePromptBlockReason(code)
	} else if json.Unmarshal(reasonRaw, &name) == nil && strings.TrimSpace(name) != "" {
		d.tol().note(gcMethod, "$[0][][1][0]", "拦截原因写成名称，按名称处理", reasonRaw)
		reason = buildEnumName(strings.ToUpper(strings.TrimSpace(name)), "BLOCK_REASON_")
	} else {
		d.tol().note(gcMethod, "$[0][][1][0]", "拦截原因无法识别，按 unspecified 拦截", reasonRaw)
	}
	// PromptFeedback field 3 为上游对拦截原因的说明（blockReasonMessage），只是诊断信息：不是字符串时忽略
	var message string
	_ = json.Unmarshal(rawAt(feedback, 2), &message)
	return &PromptFeedbackError{
		Reason: reason, Message: strings.TrimSpace(message), Raw: append(json.RawMessage(nil), raw...),
	}
}

func decodePromptBlockReason(reason int64) string {
	switch reason {
	case 0:
		return "unspecified"
	case 1:
		return "safety"
	case 2:
		return "other"
	case 3:
		return "blocklist"
	case 4:
		return "prohibited_content"
	case 5:
		return "image_safety"
	default:
		return fmt.Sprintf("provider_%d", reason)
	}
}

func decodeFinishReason(code int64) string {
	switch code {
	case 0:
		return "unspecified"
	case 1:
		return "stop"
	case 2:
		return "max_tokens"
	case 3:
		return "safety"
	case 4:
		return "recitation"
	case 5:
		return "other"
	case 6:
		return "language"
	case 7:
		return "blocklist"
	case 8:
		return "prohibited_content"
	case 9:
		return "spii"
	case 10:
		return "malformed_function_call"
	case 11:
		return "image_safety"
	case 12:
		return "unexpected_tool_call"
	case 13:
		return "too_many_tool_calls"
	case 14:
		return "image_prohibited_content"
	case 15:
		return "image_other"
	case 16:
		return "no_image"
	case 17:
		return "image_recitation"
	case 18:
		return "missing_thought_signature"
	case 19:
		// 响应格式异常（Gemini API FINISH_REASON_MALFORMED_RESPONSE，Build 通道经 buildEnumName 得到同一个名字）：AI Studio 页面显示
		// Content blocked，通常没有正文；不算内容拦截，客户端还没收到内容时可以重新生成（见 regenerate.go）。原先为 provider_19
		return "malformed_response"
	case 22:
		// 官网自动续写要求下一轮（只在按官网续写编码时出现：long- 请求，或不带前缀按官网分段的请求）；续写循环不再续写时按 max_tokens 结束，协议层同样按长度截断映射
		return "continuation"
	default:
		return fmt.Sprintf("provider_%d", code)
	}
}

// finishReasonCode 返回规范结束原因名对应的编号（decodeFinishReason 的反查；Build 通道的结束原因是 Gemini API 枚举名，与 Playground 的编号是同一个
// 枚举），不认识的名称（解码器保留的未知名称等）为 -1
func finishReasonCode(reason string) int64 {
	if reason == "" {
		return -1
	}
	for code := int64(0); code <= 22; code++ {
		if name := decodeFinishReason(code); name == reason && !strings.HasPrefix(name, "provider_") {
			return code
		}
	}
	return -1
}

// End 校验流已经出现正常完成帧
func (d *FrameDecoder) End() error {
	if d.finished {
		return nil
	}
	return &ProtocolEvidenceError{
		Method: "GenerateContent", Path: "$", Detail: "流结束前没有完成帧", Raw: append(json.RawMessage(nil), d.lastFrame...), Err: errMissingFinishFrame,
	}
}

func (d *FrameDecoder) decodeContent(raw json.RawMessage, evidence json.RawMessage) ([]Event, error) {
	d.contentRole, d.contentParts = false, 0
	content, err := rawArray(raw, "$[0][][0][0][0]", evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	if len(content) == 0 {
		return nil, nil
	}
	// 角色只用来核对：缺位、为 null 或不是 "model" 时都按 model 处理（JSON+protobuf 省略末尾未设置的字段时就没有角色）
	var role string
	if roleRaw := rawAt(content, 1); json.Unmarshal(roleRaw, &role) != nil || role != "model" {
		d.tol().note(gcMethod, "$[0][][0][0][0][1]", "响应角色缺失或不是 model，按 model 处理", roleRaw)
	} else {
		d.contentRole = true
	}
	partsRaw := rawAt(content, 0)
	if isJSONNull(partsRaw) {
		return nil, nil
	}
	parts, err := rawArray(partsRaw, "$[0][][0][0][0][0]", evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	d.contentParts = len(parts)
	events := make([]Event, 0, len(parts))
	for index, partRaw := range parts {
		partEvents, err := d.decodePart(partRaw, fmt.Sprintf("$[0][][0][0][0][0][%d]", index), evidence)
		if err != nil {
			return nil, err
		}
		events = append(events, partEvents...)
	}
	return events, nil
}

func (d *FrameDecoder) decodePart(raw json.RawMessage, path string, evidence json.RawMessage) ([]Event, error) {
	part, err := rawArray(raw, path, evidence)
	if err != nil {
		return nil, withMethod(err, "GenerateContent")
	}
	// 思考标记：1/0/true/false 之外的写法按“非 0、非 false 即为真”，读不出时按 false
	thought := false
	if thoughtRaw := rawAt(part, 12); !isJSONNull(thoughtRaw) {
		if thought, err = rawBool(thoughtRaw, path+"[12]", raw); err != nil {
			var ok bool
			if thought, ok = lenientBool(thoughtRaw); ok {
				d.tol().note(gcMethod, path+"[12]", "思考标记的写法不常见，按非 0 即真处理", thoughtRaw)
			} else {
				d.tol().note(gcMethod, path+"[12]", "思考标记无法识别，按 false 处理", thoughtRaw)
			}
		}
	}
	// 思考签名是不透明的字符串：null 为没有签名，其他类型无法回传，忽略
	signature := ""
	if signatureRaw := rawAt(part, 14); !isJSONNull(signatureRaw) {
		if signature, err = rawString(signatureRaw, path+"[14]", raw); err != nil {
			signature = ""
			d.tol().note(gcMethod, path+"[14]", "思考签名不是字符串，已忽略", signatureRaw)
		}
	}
	events := make([]Event, 0, 2)
	emptyText := false
	textEvent := -1
	if textRaw := rawAt(part, 1); !isJSONNull(textRaw) {
		// 正文：数字与布尔值按原文转成文本；对象与数组读不出正文，仍按协议证据错误中止
		text, converted, ok := lenientText(textRaw)
		if !ok {
			return nil, &ProtocolEvidenceError{Method: gcMethod, Path: path + "[1]", Detail: "正文不是字符串，读不出正文", Raw: cloneEvidence(textRaw, raw)}
		}
		if converted {
			d.tol().note(gcMethod, path+"[1]", "正文不是字符串，按原文转成文本", textRaw)
		}
		if text != "" {
			kind := EventText
			if thought {
				kind = EventReasoning
			}
			events = append(events, Event{Kind: kind, Text: text, ThoughtSignature: signature})
			if kind == EventText {
				textEvent = len(events) - 1
			}
		} else {
			emptyText = true
		}
	}
	if inlineRaw := rawAt(part, 2); !isJSONNull(inlineRaw) && !thought {
		media, err := decodeInlineMedia(inlineRaw, path+"[2]", raw, d.tol(), !d.live)
		if err != nil {
			return nil, err
		}
		events = append(events, Event{Kind: EventMedia, Media: &media, ThoughtSignature: signature})
	}
	if codeRaw := rawAt(part, 7); !isJSONNull(codeRaw) {
		code, err := decodeExecutableCode(codeRaw, path+"[7]", raw, d.tol())
		if err != nil {
			return nil, err
		}
		events = append(events, Event{Kind: EventExecutableCode, ExecutableCode: &code, ThoughtSignature: signature})
	}
	if resultRaw := rawAt(part, 8); !isJSONNull(resultRaw) {
		result, err := decodeCodeExecutionResult(resultRaw, path+"[8]", raw, d.tol())
		if err != nil {
			return nil, err
		}
		events = append(events, Event{Kind: EventCodeExecutionResult, CodeExecutionResult: &result, ThoughtSignature: signature})
	}
	if callRaw := rawAt(part, 10); !isJSONNull(callRaw) {
		call, err := decodeFunctionCall(callRaw, path+"[10]", raw, d.tol())
		if err != nil {
			return nil, err
		}
		call.ThoughtSignature = signature
		events = append(events, Event{Kind: EventToolCall, ToolCall: &call, ThoughtSignature: signature})
	}
	if transcriptRaw := rawAt(part, 22); !isJSONNull(transcriptRaw) {
		transcript, err := decodeTranscriptMetadata(transcriptRaw, path+"[22]", raw, d.tol())
		switch {
		case err != nil && textEvent < 0:
			// 转写正文就是这个 Part 的正文：读不出时仍报错
			return nil, err
		case err != nil:
			// 同一 Part 已有正文：转写元数据只是附加信息，读不出时丢掉
			d.tol().note(gcMethod, path+"[22]", "转写元数据读不出，已丢弃（正文照常）", transcriptRaw)
		case textEvent >= 0 && events[textEvent].Text == transcript.Text:
			events[textEvent].Transcript = &transcript
		default:
			events = append(events, Event{
				Kind: EventText, Text: transcript.Text, Transcript: &transcript, ThoughtSignature: signature,
			})
		}
	}
	if len(events) == 0 {
		if signature != "" {
			return []Event{{Kind: EventThoughtSignature, ThoughtSignature: signature}}, nil
		}
		if emptyText {
			return nil, nil
		}
		return nil, nil
	}
	return events, nil
}

// decodeCitations 解码候选 field 7 的 citationMetadata：每项 URI 在索引 2、标题在索引 3。引用是辅助元数据：整段读不出时丢掉，
// 条目缺少 URI（只有起止位置的 [[0,10]] 这种形状）、URI 为 null 或空串时跳过该条目，标题不是字符串时忽略标题
func (d *FrameDecoder) decodeCitations(raw json.RawMessage) []Citation {
	const path = "$[0][][0][0][6]"
	metadata, err := rawArray(raw, path, raw)
	if err != nil {
		d.tol().note(gcMethod, path, "引用元数据不是数组，已丢弃", raw)
		return nil
	}
	entriesRaw := rawAt(metadata, 0)
	if isJSONNull(entriesRaw) {
		return nil
	}
	entries, err := rawArray(entriesRaw, path+"[0]", raw)
	if err != nil {
		d.tol().note(gcMethod, path+"[0]", "引用条目列表不是数组，已丢弃", entriesRaw)
		return nil
	}
	citations := make([]Citation, 0, len(entries))
	for index, entryRaw := range entries {
		entryPath := fmt.Sprintf("%s[0][%d]", path, index)
		entry, err := rawArray(entryRaw, entryPath, raw)
		if err != nil || isJSONNull(entryRaw) {
			d.tol().note(gcMethod, entryPath, "引用条目不是数组，已跳过该条目", entryRaw)
			continue
		}
		var url string
		if json.Unmarshal(rawAt(entry, 2), &url) != nil || strings.TrimSpace(url) == "" {
			d.tol().note(gcMethod, entryPath+"[2]", "引用条目缺少 URI，已跳过该条目", entryRaw)
			continue
		}
		title := ""
		if titleRaw := rawAt(entry, 3); !isJSONNull(titleRaw) && json.Unmarshal(titleRaw, &title) != nil {
			title = ""
			d.tol().note(gcMethod, entryPath+"[3]", "引用标题不是字符串，已忽略", titleRaw)
		}
		citations = append(citations, Citation{URL: url, Title: title})
	}
	return citations
}

// decodeUsage 解码帧 field 3 的用量：输入、正文、总数位于索引 0、1、2，工具与思考位于 7、9。各数按 lenientInt64 读取（整数、带小数的数、
// 数字字符串）；complete 表示输入与总数都在。不是数组或某个数读不出时 ok 为假（写一行容错日志），调用方丢掉用量，走本地估算
func decodeUsage(raw json.RawMessage, tolerance *decodeTolerance) (usage Usage, complete bool, ok bool) {
	const path = "$[0][][2]"
	values, err := rawArray(raw, path, raw)
	if err != nil {
		tolerance.note(gcMethod, path, "用量不是数组，已丢弃，改用本地估算", raw)
		return Usage{}, false, false
	}
	if isJSONNull(rawAt(values, 0)) || isJSONNull(rawAt(values, 2)) {
		return Usage{}, false, true
	}
	number := func(index int, target *int64) bool {
		value := rawAt(values, index)
		if isJSONNull(value) {
			return true
		}
		parsed, err := rawInt64(value, fmt.Sprintf("%s[%d]", path, index), raw)
		if err != nil {
			var ok bool
			if parsed, ok = lenientInt64(value); !ok {
				tolerance.note(gcMethod, fmt.Sprintf("%s[%d]", path, index), "用量不是数字，已丢弃，改用本地估算", raw)
				return false
			}
			tolerance.note(gcMethod, fmt.Sprintf("%s[%d]", path, index), "用量不是整数，按整数换算", value)
		}
		*target = parsed
		return true
	}
	usage.OutputTokensMissing = isJSONNull(rawAt(values, 1))
	for _, field := range []struct {
		index  int
		target *int64
	}{{0, &usage.InputTokens}, {1, &usage.OutputTokens}, {2, &usage.TotalTokens}, {7, &usage.ToolTokens}, {9, &usage.ReasoningTokens}} {
		if !number(field.index, field.target) {
			return Usage{}, false, false
		}
	}
	return usage, true, true
}

// annotateUsageProgress 把这一帧用量数组里的输入数（第 0 项）与累计正文数（第 1 项）挂到本帧的事件上，供降级判定计算出字速度。
// 思考阶段的中间帧只有输入数，正文阶段每帧都带累计正文数；完整用量仍只在完成帧发出
func annotateUsageProgress(events []Event, usageRaw json.RawMessage) {
	if len(events) == 0 {
		return
	}
	var values []json.RawMessage
	if err := json.Unmarshal(usageRaw, &values); err != nil {
		return
	}
	var prompt, output int64
	if len(values) > 0 {
		_ = json.Unmarshal(values[0], &prompt)
	}
	if len(values) > 1 {
		_ = json.Unmarshal(values[1], &output)
	}
	for index := range events {
		events[index].UpstreamPromptTokens = prompt
		events[index].UpstreamOutputTokens = output
	}
}
