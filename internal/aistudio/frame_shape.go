package aistudio

import (
	"fmt"
	"strings"
)

// 本轮最后一个带内容的帧的形态（抗截断第 1 步的观测，见 docs/anti-truncation.md 3.4 第 21 行与 3.19）
//
// 社区报告部分上游的“静默拦截”把策略提示放在一个形态与前面不同的正文帧里（缺角色、缺用量等）。AI Studio 上是否有这种帧还没有证实，
// Playground 的帧又是数组编码、与社区报告的 JSON 帧不同，所以不按社区的字段名判断，而是与本轮前面带内容的帧比较：本轮至少有两个带内容
// 的帧，最后一个缺少前面带内容的帧都有的字段（用量 frame[2]、生成标记 frame[4] 或 content 的角色）时记为形态异常。第 1 步只观测、
// 写日志与中断记录的 shape 标志，行为不变；记下的只有字段有无、片段数与正文字节数，不含内容。
//
// 第 4 步起 Build 通道（Gemini API 的 JSON chunk，见 build.go 的 BuildStreamDecoder）同样比较：本轮最后一个带内容的 chunk 与本轮前面带内容的 chunk
// 比 content.role、usageMetadata 与 finishReason 的有无（chunk 没有生成标记，摘要里不写这一项）。工具包裹的这一轮（两个通道相同，Build 自 at4b 起）
// 带 final 调用的帧或 chunk 也算带内容

// frameShape 为一个带内容的帧的形态
type frameShape struct {
	// role 为 content 带角色 "model"；usage 为帧带用量（frame[2]）；marker 为帧带生成标记（frame[4]）；finish 为候选带结束原因
	role, usage, marker, finish bool
	// parts 为 content 的片段数，textBytes 为这一帧的正文字节数（不含思考；工具包裹的这一轮另含 final 调用的参数字节数）；plain 为其中普通正文
	// （正文事件）的字节数
	parts, textBytes, plain int
}

// frameShapeTracker 记下本轮带内容的帧（有正文的帧）：最后一个的形态，以及它之前的带内容帧里各字段出现的次数
type frameShapeTracker struct {
	frames int
	last   frameShape
	// prior 为最后一个之前的带内容帧数，priorRole、priorUsage、priorMarker、priorFinish 为其中带角色、用量、生成标记、结束原因的帧数
	prior, priorRole, priorUsage, priorMarker, priorFinish int
	// chunks 为 Build 通道的 chunk（见 build.go）：没有生成标记，不比较这一项、摘要不写；另比较结束原因（finishReason）的有无。Playground 的帧
	// 照第 1 步只比较角色、用量与生成标记
	chunks bool
}

// observe 记下一个带内容的帧：上一个“最后一帧”并入之前的计数
func (tracker *frameShapeTracker) observe(shape frameShape) {
	if tracker.frames > 0 {
		tracker.prior++
		if tracker.last.role {
			tracker.priorRole++
		}
		if tracker.last.usage {
			tracker.priorUsage++
		}
		if tracker.last.marker {
			tracker.priorMarker++
		}
		if tracker.last.finish {
			tracker.priorFinish++
		}
	}
	tracker.frames++
	tracker.last = shape
}

// seen 判断本轮出现过带内容的帧
func (tracker *frameShapeTracker) seen() bool {
	return tracker != nil && tracker.frames > 0
}

// anomalous 判断本轮最后一个带内容的帧形态异常：本轮至少两个带内容的帧，最后一个缺少之前带内容的帧都有的角色、用量或生成标记（Build 的 chunk
// 为角色、用量或结束原因）
func (tracker *frameShapeTracker) anomalous() bool {
	if tracker == nil || tracker.frames < 2 {
		return false
	}
	missing := func(count int, present bool) bool { return count == tracker.prior && !present }
	if missing(tracker.priorRole, tracker.last.role) || missing(tracker.priorUsage, tracker.last.usage) {
		return true
	}
	if tracker.chunks {
		return missing(tracker.priorFinish, tracker.last.finish)
	}
	return missing(tracker.priorMarker, tracker.last.marker)
}

// anomalousPlainBytes 返回形态异常的最后一个带内容帧里普通正文（不含思考与 final 调用的参数）的字节数，不异常时为 0：工具包裹的这一轮据此只把
// 策略提示帧的正文从普通正文缓冲里去掉（docs/anti-truncation.md 3.6.4，见 wrapRound.end）
func (tracker *frameShapeTracker) anomalousPlainBytes() int {
	if !tracker.anomalous() {
		return 0
	}
	return tracker.last.plain
}

// summary 返回最后一个带内容的帧的形态摘要（写在日志里，不含内容），没有带内容的帧时为空串。
// 例："断流前最后一帧：角色=有 | 用量=无 | 生成标记=有 | 结束原因=无 | 片段=1 | 正文=312 字节"；Build 的 chunk 没有生成标记这一项
func (tracker *frameShapeTracker) summary() string {
	if !tracker.seen() {
		return ""
	}
	has := func(present bool) string {
		if present {
			return "有"
		}
		return "无"
	}
	last := tracker.last
	fields := []string{"断流前最后一帧：角色=" + has(last.role), "用量=" + has(last.usage)}
	if !tracker.chunks {
		fields = append(fields, "生成标记="+has(last.marker))
	}
	return strings.Join(append(fields,
		"结束原因="+has(last.finish), fmt.Sprintf("片段=%d", last.parts), fmt.Sprintf("正文=%d 字节", last.textBytes),
	), " | ")
}

// visibleTextBytes 返回事件里正文（不含思考）的字节数
func visibleTextBytes(events []Event) int {
	total := 0
	for _, event := range events {
		if event.Kind == EventText {
			total += len(event.Text)
		}
	}
	return total
}

// wrapCallBytes 返回事件里 final 调用（工具包裹）的参数字节数
func wrapCallBytes(events []Event) int {
	total := 0
	for _, event := range events {
		if event.Kind == EventToolCall && event.ToolCall != nil && wrapFinalName(event.ToolCall.Name) {
			total += len(event.ToolCall.Arguments)
		}
	}
	return total
}
