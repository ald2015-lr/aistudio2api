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
// 写日志与中断记录的 shape 标志，行为不变；记下的只有字段有无、片段数与正文字节数，不含内容

// frameShape 为一个带内容的帧的形态
type frameShape struct {
	// role 为 content 带角色 "model"；usage 为帧带用量（frame[2]）；marker 为帧带生成标记（frame[4]）；finish 为候选带结束原因
	role, usage, marker, finish bool
	// parts 为 content 的片段数，textBytes 为这一帧的正文字节数（不含思考）
	parts, textBytes int
}

// frameShapeTracker 记下本轮带内容的帧（有正文的帧）：最后一个的形态，以及它之前的带内容帧里各字段出现的次数
type frameShapeTracker struct {
	frames int
	last   frameShape
	// prior 为最后一个之前的带内容帧数，priorRole、priorUsage、priorMarker 为其中带角色、用量、生成标记的帧数
	prior, priorRole, priorUsage, priorMarker int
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
	}
	tracker.frames++
	tracker.last = shape
}

// seen 判断本轮出现过带内容的帧
func (tracker *frameShapeTracker) seen() bool {
	return tracker != nil && tracker.frames > 0
}

// anomalous 判断本轮最后一个带内容的帧形态异常：本轮至少两个带内容的帧，最后一个缺少之前带内容的帧都有的角色、用量或生成标记
func (tracker *frameShapeTracker) anomalous() bool {
	if tracker == nil || tracker.frames < 2 {
		return false
	}
	missing := func(count int, present bool) bool { return count == tracker.prior && !present }
	return missing(tracker.priorRole, tracker.last.role) || missing(tracker.priorUsage, tracker.last.usage) ||
		missing(tracker.priorMarker, tracker.last.marker)
}

// summary 返回最后一个带内容的帧的形态摘要（写在日志里，不含内容），没有带内容的帧时为空串。
// 例："断流前最后一帧：角色=有 | 用量=无 | 生成标记=有 | 结束原因=无 | 片段=1 | 正文=312 字节"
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
	return strings.Join([]string{
		"断流前最后一帧：角色=" + has(last.role), "用量=" + has(last.usage), "生成标记=" + has(last.marker),
		"结束原因=" + has(last.finish), fmt.Sprintf("片段=%d", last.parts), fmt.Sprintf("正文=%d 字节", last.textBytes),
	}, " | ")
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
