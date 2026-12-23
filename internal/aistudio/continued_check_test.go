package aistudio

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/replytail"
)

// 有官网续写能力的模型（能力码 91，经 Playground 发送）的结束标记、标记核对与结尾核对（docs/anti-truncation.md 3.5.1、3.5.3、3.5.5）的测试：标记从第一段
// 起就加，拦截或断流之后的续写轮只写一两句就以 stop 结束时照样核对；核对轮被上游拦截时就此结束、不进拦截救援阶梯；核对没问成时怎样结束（checkEnding）；
// 官网续写的一段带着续写凭证结束时放行过滤器扣住的全部内容。同一组情形另在没有能力码 91 的模型上跑一遍，期望是这项改动之前的结果。假上游按调用顺序返回
// 写好的流（literal，不模拟听话的模型），不联网

const (
	// continuedLine 为正文里重复的一句（30 字节）
	continuedLine = "她推开门，走进院子。"
	// continuedCut 为被拦截或断开的一段末尾的残句，continuedShort 为续写轮只写的一句，continuedClose 为写完并收住标签的结尾
	continuedCut   = "雨还在下"
	continuedShort = "，她收起伞。"
	continuedClose = "\n第二天放晴了。\n</story>"
	// continuedWrote 为核对轮写出的几句（不到 1KB，不是闭合写法）
	continuedWrote = "她走到河边。她坐了很久，看着水面，一直到天色暗下来也没有起身。"
	continuedEnd   = "\n" + endMarkerText
)

var (
	// continuedOpen 为停在没闭合的 <story> 里的正文，continuedText 为没有结构的正文；continuedLong 为 1KB 以上的一段
	continuedText = strings.Repeat(continuedLine, 40)
	continuedOpen = "<story>\n" + continuedText
	continuedLong = continuedShort + strings.Repeat("雨下了一整夜，她坐在灯下写信。", 60)

	continuedBreak = longStream()
	continuedReset = errors.New("read tcp: connection reset by peer")
	continuedQuota = &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
)

// continuedRound 为写出 text、以终止原因 code 结束的一轮（用量为正文 40 token）；text 为空时什么都没写（code 为 8 时就是没写字就被内容拦截）
func continuedRound(text string, code int) string {
	if text == "" {
		return longStream(longFinishFrame(code, "", 10, 0, 10))
	}
	return longStream(longTextFrame(text, false), longFinishFrame(code, "", 10, 40, 50))
}

// continuedSegment 为官网续写写满一段、带着续写凭证结束
func continuedSegment(text string) string {
	return longStream(longTextFrame(text, false), longFinishFrame(22, "tok-1", 10, 32768, 32778))
}

// continuedModel 返回测试用的模型：单轮上限 limit，capable 为有能力码 91
func continuedModel(limit int64, capable bool) (Model, GenerationDefaults) {
	model, defaults := longArgonModel()
	model.OutputTokenLimit, defaults.MaxOutputTokens = limit, limit
	if !capable {
		delete(model.Capabilities, "output_continuation")
		defaults.ContinuedOutputTokens = 0
	}
	return model, defaults
}

// continuedRequest 为总上限 65536 的 long-（full 为真时为只带 full- 的）请求，系统指令里有成对的 <story>
func continuedRequest(model string, full bool) GenerateRequest {
	request := officialRequest(model, full)
	request.System = "正文写在 <story> 标签里，写完用 </story> 收住。"
	request.LongOutputDefaultTokens = 65536
	return request
}

// continuedPromptKind 返回这次发送最后一条用户消息是哪一种续写提示
func continuedPromptKind(call longCall) string {
	text := tailUserText(call.request)
	switch {
	case text == markedContinuationPrompt:
		return "续写"
	case text == MarkerCheckPrompt:
		return "标记核对"
	case strings.Contains(text, "ended inside") || strings.Contains(text, "tag was"):
		return "结尾核对"
	}
	for index, prompt := range BlockedContinuationPrompts {
		if text == prompt+" "+endMarkerContinuationSentence {
			return fmt.Sprintf("换写法 %d", index+2)
		}
	}
	return "首轮"
}

// continuedWant 为一个情形的期望：prompts 为各次发送的提示，text 为客户端正文，finish、provider、recovery、stop 为结束与最终结果，trailer 为结束事件上挂着
// 核对轮的错误
type continuedWant struct {
	prompts                          string
	text                             string
	finish, provider, recovery, stop string
	trailer                          bool
}

const (
	continuedReason = "prohibited_content"
	// continuedLadder 为拦截救援阶梯的 4 级
	continuedLadder = "续写 换写法 2 换写法 3 换写法 4"
	roundsUsedStop  = "救援轮数已用完（5）"
	checkBlocked    = "核对轮被上游拦截，不再续写"
	noProgressStop  = "无进展（救援轮没有新的正文）"
	eofBreak        = "中途断开（流结束前没有完成帧）"
)

// blockedTimes 返回 count 个 prohibited_content 触发码
func blockedTimes(count int) string {
	return strings.TrimSuffix(strings.Repeat(continuedReason+",", count), ",")
}

// oneRoundRecovery 返回单轮上限 65536 的模型上同一情形的 recovery：第一轮是普通编码（见 newContinuationPlan），没有官网续写可断，不记 official_break，其余相同
func oneRoundRecovery(recovery string) string {
	return strings.TrimSuffix(strings.Replace(recovery, "official_break,", "", 1), ";official_break")
}

// TestContinuedCheckRows 拦截、断流之后与首轮早停的各种先后，long- 与 full- 各一遍：有能力码 91 的模型按新规则，每个情形的发送次数与各次的提示都写死，单轮上限
// 32768（第一轮按官网分段）与 65536（第一轮就是普通编码）只差 official_break；没有能力码 91 的模型与这项改动之前完全相同（plain）。resent 为与上一次逐字节相同
// 的那几次（从 0 计）
func TestContinuedCheckRows(t *testing.T) {
	blocked := func(first ...string) []string {
		return append(first, slices.Repeat([]string{continuedRound("", 8)}, 8)...)
	}
	openCut, textCut := continuedRound(continuedOpen+continuedCut, 8), continuedRound(continuedText+continuedCut, 8)
	rest := continuedRound(continuedClose+continuedEnd, 1)
	shortEnd := continuedRound(continuedShort+continuedEnd, 1)
	wroteBreak := longStream(longTextFrame(continuedWrote, false))
	openText, plainText := continuedOpen+continuedCut, continuedText+continuedCut
	for _, test := range []struct {
		name    string
		streams []string
		errs    map[int]error
		resent  []int
		want    continuedWant
		// plain、plainResent 为没有能力码 91 的模型的期望，plainResent 为 nil 时同 resent
		plain       continuedWant
		plainResent []int
	}{
		{name: "拦截后一直被拦", streams: blocked(openCut),
			want: continuedWant{prompts: "首轮 " + continuedLadder, text: openText, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:" + blockedTimes(5) + ";official_break,block_rewrite,block_skip,same_cause", stop: "同因重复：prohibited_content 连续 5 次（换写法已用完）"},
			plain: continuedWant{prompts: "首轮 " + continuedLadder, text: openText, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:" + blockedTimes(5) + ";block_rewrite,block_skip,same_cause", stop: "同因重复：prohibited_content 连续 5 次（换写法已用完）"}},
		{name: "拦截后短停、有标记、标签开着，核对被拦", streams: blocked(openCut, shortEnd),
			want: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,tail_tag,prohibited_content;official_break,tail_kept,tail_unclosed", stop: checkBlocked},
			plain: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort, finish: "stop",
				recovery: "recovered:prohibited_content,tail_tag;tail_kept,tail_failed,tail_unclosed",
				stop:     "结尾核对轮被上游拦截（prohibited_content），按核对前的 stop 结束"}},
		{name: "拦截后短停、缺标记、标签开着，核对被拦", streams: blocked(openCut, continuedRound(continuedShort, 1)),
			want: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,tail_tag,prohibited_content;official_break,tail_merged,tail_kept,tail_unclosed", stop: checkBlocked},
			plain: continuedWant{prompts: "首轮 续写 结尾核对 换写法 2 换写法 3 换写法 4", text: openText + continuedShort, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,tail_tag," + blockedTimes(4) + ";tail_merged,tail_kept,block_rewrite,block_skip,tail_unclosed", stop: roundsUsedStop}},
		{name: "拦截后短停、缺标记、没有结构，核对被拦", streams: blocked(textCut, continuedRound(continuedShort, 1)),
			want: continuedWant{prompts: "首轮 续写 标记核对", text: plainText + continuedShort, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,marker,prohibited_content;official_break", stop: checkBlocked},
			plain: continuedWant{prompts: "首轮 续写 标记核对 换写法 2 换写法 3 换写法 4", text: plainText + continuedShort, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,marker," + blockedTimes(4) + ";block_rewrite,block_skip", stop: roundsUsedStop}},
		{name: "拦截后空断流，之后一直被拦", streams: blocked(openCut, continuedBreak), resent: []int{2},
			want: continuedWant{prompts: "首轮 续写 续写 换写法 2 换写法 3 换写法 4", text: openText, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,interrupted," + blockedTimes(4) + ";official_break,break_retry,block_rewrite,block_skip", stop: roundsUsedStop},
			plain: continuedWant{prompts: "首轮 续写 续写 换写法 2 换写法 3 换写法 4", text: openText, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,interrupted," + blockedTimes(4) + ";break_retry,block_rewrite,block_skip", stop: roundsUsedStop}},
		{name: "拦截后写完而缺标记，核对被拦", streams: blocked(textCut, continuedRound(continuedLong, 1)),
			want: continuedWant{prompts: "首轮 续写 标记核对", text: plainText + continuedLong, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,marker,prohibited_content;official_break", stop: checkBlocked},
			plain: continuedWant{prompts: "首轮 续写 标记核对 " + continuedLadder, text: plainText + continuedLong, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,marker," + blockedTimes(5) + ";block_rewrite,block_skip", stop: roundsUsedStop}},
		{name: "首轮写完而缺标记，核对被拦", streams: blocked(continuedRound(continuedText, 1)),
			want: continuedWant{prompts: "首轮 标记核对", text: continuedText, finish: "stop", recovery: "recovered:marker;check_failed",
				stop: "标记核对轮被上游拦截（prohibited_content），按核对前的 stop 结束"},
			plain: continuedWant{prompts: "首轮 标记核对 " + continuedLadder, text: continuedText, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:marker," + blockedTimes(5) + ";block_rewrite,block_skip", stop: roundsUsedStop}},
		{name: "首轮早停、缺标记、标签开着，核对被拦", streams: blocked(continuedRound(continuedOpen, 1)),
			want: continuedWant{prompts: "首轮 结尾核对", text: continuedOpen, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:tail_tag,prohibited_content;tail_merged,tail_kept,tail_unclosed", stop: checkBlocked},
			plain: continuedWant{prompts: "首轮 结尾核对 " + continuedLadder, text: continuedOpen, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:tail_tag," + blockedTimes(5) + ";tail_merged,tail_kept,block_rewrite,block_skip,tail_unclosed", stop: roundsUsedStop}},
		{name: "首轮有标记、标签开着，核对被拦", streams: blocked(continuedRound(continuedOpen+continuedEnd, 1)),
			want: continuedWant{prompts: "首轮 结尾核对", text: continuedOpen, finish: "stop", recovery: "recovered:tail_tag;tail_kept,tail_failed,tail_unclosed",
				stop: "结尾核对轮被上游拦截（prohibited_content），按核对前的 stop 结束"},
			plain: continuedWant{prompts: "首轮 结尾核对", text: continuedOpen, finish: "stop", recovery: "recovered:tail_tag;tail_kept,tail_failed,tail_unclosed",
				stop: "结尾核对轮被上游拦截（prohibited_content），按核对前的 stop 结束"}},
		{name: "首轮写完而缺标记，核对断流、503、重置", streams: []string{continuedRound(continuedText, 1), continuedBreak, "", "", rest},
			errs: map[int]error{2: send503, 3: continuedReset}, resent: []int{2, 3},
			want: continuedWant{prompts: "首轮 标记核对 标记核对 标记核对", text: continuedText, finish: "stop", trailer: true,
				recovery: "recovered:marker,interrupted,interrupted;break_retry,check_failed", stop: "标记核对轮中途断开（连接重置），按核对前的 stop 结束"},
			plain: continuedWant{prompts: "首轮 标记核对 标记核对 标记核对", text: continuedText, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:marker,interrupted,interrupted,interrupted;break_retry", stop: noProgressStop}},
		{name: "拦截后短停、缺标记、没有结构，核对断流两次", streams: []string{textCut, continuedRound(continuedShort, 1), continuedBreak, continuedBreak, rest}, resent: []int{3},
			want: continuedWant{prompts: "首轮 续写 标记核对 标记核对", text: plainText + continuedShort, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,marker,interrupted,interrupted;official_break,break_retry", stop: noProgressStop},
			plain: continuedWant{prompts: "首轮 续写 标记核对 标记核对", text: plainText + continuedShort, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,marker,interrupted,interrupted;break_retry", stop: noProgressStop}},
		{name: "拦截后短停、有标记、标签开着，核对断流两次", streams: []string{openCut, shortEnd, continuedBreak, continuedBreak, rest}, resent: []int{3},
			want: continuedWant{prompts: "首轮 续写 结尾核对 结尾核对", text: openText + continuedShort, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,tail_tag,interrupted,interrupted;official_break,break_retry,tail_kept,tail_unclosed", stop: noProgressStop},
			plain: continuedWant{prompts: "首轮 续写 结尾核对 结尾核对", text: openText + continuedShort, finish: "stop", trailer: true,
				recovery: "recovered:prohibited_content,tail_tag,interrupted;break_retry,tail_kept,tail_failed,tail_unclosed",
				stop:     "结尾核对轮" + eofBreak + "，按核对前的 stop 结束"}},
		{name: "首轮有标记、标签开着，核对断流两次", streams: []string{continuedRound(continuedOpen+continuedEnd, 1), continuedBreak, continuedBreak, rest}, resent: []int{2},
			want: continuedWant{prompts: "首轮 结尾核对 结尾核对", text: continuedOpen, finish: "stop", trailer: true,
				recovery: "recovered:tail_tag,interrupted;break_retry,tail_kept,tail_failed,tail_unclosed", stop: "结尾核对轮" + eofBreak + "，按核对前的 stop 结束"},
			plain: continuedWant{prompts: "首轮 结尾核对 结尾核对", text: continuedOpen, finish: "stop", trailer: true,
				recovery: "recovered:tail_tag,interrupted;break_retry,tail_kept,tail_failed,tail_unclosed", stop: "结尾核对轮" + eofBreak + "，按核对前的 stop 结束"}},
		{name: "首轮有标记、标签开着，核对断流后写完", streams: []string{continuedRound(continuedOpen+continuedEnd, 1), continuedBreak, rest}, resent: []int{2},
			want: continuedWant{prompts: "首轮 结尾核对 结尾核对", text: continuedOpen + continuedClose, finish: "stop", recovery: "recovered:tail_tag,interrupted;break_retry,tail_more,tail_short"},
			plain: continuedWant{prompts: "首轮 结尾核对 结尾核对", text: continuedOpen + continuedClose, finish: "stop",
				recovery: "recovered:tail_tag,interrupted;break_retry,tail_more,tail_short"}},
		{name: "首轮断流后短停、缺标记、标签开着，核对写完", streams: []string{longStream(longTextFrame(continuedOpen, false)), continuedRound(continuedShort, 1), rest},
			want: continuedWant{prompts: "首轮 续写 结尾核对", text: continuedOpen + continuedShort + continuedClose, finish: "stop",
				recovery: "recovered:interrupted,tail_tag;official_break,tail_merged,tail_more,tail_short"},
			plain: continuedWant{prompts: "首轮 续写 结尾核对", text: continuedOpen + continuedShort + continuedClose, finish: "stop",
				recovery: "recovered:interrupted,tail_tag;tail_merged,tail_more,tail_short"}},
		{name: "拦截后短停、缺标记，核对只回标记", streams: []string{textCut, continuedRound(continuedShort, 1), continuedRound(endMarkerText, 1)},
			want:  continuedWant{prompts: "首轮 续写 标记核对", text: plainText + continuedShort, finish: "stop", recovery: "recovered:prohibited_content,marker;official_break"},
			plain: continuedWant{prompts: "首轮 续写 标记核对", text: plainText + continuedShort, finish: "stop", recovery: "recovered:prohibited_content,marker"}},
		{name: "拦截后短停、缺标记，核对只回标记后被拦", streams: []string{textCut, continuedRound(continuedShort, 1), continuedRound(endMarkerText, 8), rest},
			want:  continuedWant{prompts: "首轮 续写 标记核对", text: plainText + continuedShort, finish: "stop", recovery: "recovered:prohibited_content,marker;official_break"},
			plain: continuedWant{prompts: "首轮 续写 标记核对", text: plainText + continuedShort, finish: "stop", recovery: "recovered:prohibited_content,marker"}},
		{name: "拦截后短停、缺标记，核对写字后断流，接着写完", streams: []string{textCut, continuedRound(continuedShort, 1), wroteBreak, continuedRound("后来她回家了。"+continuedEnd, 1)},
			want: continuedWant{prompts: "首轮 续写 标记核对 续写", text: plainText + continuedShort + continuedWrote + "后来她回家了。", finish: "stop",
				recovery: "recovered:prohibited_content,marker,interrupted;official_break"},
			plain: continuedWant{prompts: "首轮 续写 标记核对 续写", text: plainText + continuedShort + continuedWrote + "后来她回家了。", finish: "stop",
				recovery: "recovered:prohibited_content,marker,interrupted"}},
		{name: "首轮写完而缺标记，核对发送 429", streams: []string{continuedRound(continuedText, 1), "", rest}, errs: map[int]error{1: continuedQuota},
			want: continuedWant{prompts: "首轮 标记核对", text: continuedText, finish: "stop", trailer: true, recovery: "recovered:marker;check_failed",
				stop: "标记核对轮出错（流尾 HTTP 429），按核对前的 stop 结束"},
			plain: continuedWant{prompts: "首轮 标记核对", text: continuedText, finish: "max_tokens", provider: "interrupted", recovery: "partial:marker,4xx", stop: "流尾 HTTP 429"}},
		{name: "拦截后短停、缺标记，核对只回标记后流尾 429", streams: []string{textCut, continuedRound(continuedShort, 1), regenStream(resumeQuotaTrailer, longTextFrame(endMarkerText, false)), rest},
			want: continuedWant{prompts: "首轮 续写 标记核对", text: plainText + continuedShort, finish: "stop", trailer: true,
				recovery: "recovered:prohibited_content,marker;official_break"},
			plain: continuedWant{prompts: "首轮 续写 标记核对", text: plainText + continuedShort, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,marker,4xx", stop: "流尾 HTTP 429"}},
		{name: "首轮有标记、标签开着，核对没收住结构，流尾 429", streams: []string{continuedRound(continuedOpen+continuedEnd, 1),
			regenStream(resumeQuotaTrailer, longTextFrame(continuedWrote, false), longFinishFrame(1, "", 10, 5, 15)), rest},
			want: continuedWant{prompts: "首轮 结尾核对", text: continuedOpen, finish: "stop", trailer: true,
				recovery: "recovered:tail_tag;tail_dropped,tail_failed,tail_unclosed", stop: shapeDroppedStop},
			plain: continuedWant{prompts: "首轮 结尾核对", text: continuedOpen, finish: "stop",
				recovery: "recovered:tail_tag;tail_dropped,tail_failed,tail_unclosed", stop: shapeDroppedStop}},
		{name: "首轮有标记、标签开着，核对发送 429", streams: []string{continuedRound(continuedOpen+continuedEnd, 1), "", rest}, errs: map[int]error{1: continuedQuota},
			want: continuedWant{prompts: "首轮 结尾核对", text: continuedOpen, finish: "stop", trailer: true,
				recovery: "recovered:tail_tag;tail_kept,tail_failed,tail_unclosed", stop: "结尾核对轮出错（流尾 HTTP 429），按核对前的 stop 结束"},
			plain: continuedWant{prompts: "首轮 结尾核对", text: continuedOpen, finish: "stop", trailer: true,
				recovery: "recovered:tail_tag;tail_kept,tail_failed,tail_unclosed", stop: "结尾核对轮出错（流尾 HTTP 429），按核对前的 stop 结束"}},
		{name: "首轮写完而缺标记，核对以 other 结束、没写字", streams: []string{continuedRound(continuedText, 1), continuedRound("", 5), rest},
			want:  continuedWant{prompts: "首轮 标记核对", text: continuedText, finish: "stop", recovery: "recovered:marker;check_failed", stop: "标记核对轮没有回复，按核对前的 stop 结束"},
			plain: continuedWant{prompts: "首轮 标记核对", text: continuedText, finish: "max_tokens", provider: "other", recovery: "partial:marker,other", stop: noProgressStop}},
		{name: "拦截后短停、有标记、标签开着，核对写字后断流，接着写完", streams: []string{openCut, shortEnd, wroteBreak, rest},
			want: continuedWant{prompts: "首轮 续写 结尾核对 续写", text: openText + continuedShort + continuedWrote + continuedClose, finish: "stop",
				recovery: "recovered:prohibited_content,tail_tag,interrupted;official_break,tail_more"},
			plain: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort, finish: "stop", trailer: true,
				recovery: "recovered:prohibited_content,tail_tag;tail_dropped,tail_failed,tail_unclosed", stop: shapeDroppedStop}},
		{name: "首轮有标记、标签开着，核对写了几句后断流", streams: []string{continuedRound(continuedOpen+continuedEnd, 1), wroteBreak, rest},
			want: continuedWant{prompts: "首轮 结尾核对", text: continuedOpen, finish: "stop", trailer: true,
				recovery: "recovered:tail_tag;tail_dropped,tail_failed,tail_unclosed", stop: shapeDroppedStop},
			plain: continuedWant{prompts: "首轮 结尾核对", text: continuedOpen, finish: "stop", trailer: true,
				recovery: "recovered:tail_tag;tail_dropped,tail_failed,tail_unclosed", stop: shapeDroppedStop}},
		{name: "拦截后短停、有标记、标签开着，核对写了几句又被拦", streams: blocked(openCut, shortEnd, continuedRound(continuedWrote+"她还", 8)),
			want: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort + continuedWrote + "她还", finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,tail_tag,prohibited_content;official_break,tail_more,tail_unclosed", stop: checkBlocked},
			plain: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort, finish: "stop",
				recovery: "recovered:prohibited_content,tail_tag;tail_dropped,tail_failed,tail_unclosed", stop: shapeDroppedStop}},
		{name: "拦截后短停、有标记、标签开着，核对写了 1KB 以上又被拦", streams: blocked(openCut, shortEnd, continuedRound(continuedLong, 8)),
			want: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort + continuedLong, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,tail_tag,prohibited_content;official_break,tail_more,tail_unclosed", stop: checkBlocked},
			plain: continuedWant{prompts: "首轮 续写 结尾核对 " + continuedLadder, text: openText + continuedShort + continuedLong, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,tail_tag," + blockedTimes(5) + ";tail_more,block_rewrite,block_skip,tail_unclosed", stop: roundsUsedStop}},
		{name: "首轮有标记、标签开着，核对写了 1KB 以上被拦", streams: blocked(continuedRound(continuedOpen+continuedEnd, 1), continuedRound(continuedLong, 8)),
			want: continuedWant{prompts: "首轮 结尾核对", text: continuedOpen + continuedLong, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:tail_tag,prohibited_content;tail_more,tail_unclosed", stop: checkBlocked},
			plain: continuedWant{prompts: "首轮 结尾核对 " + continuedLadder, text: continuedOpen + continuedLong, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:tail_tag," + blockedTimes(5) + ";tail_more,block_rewrite,block_skip,tail_unclosed,same_cause",
				stop:     "同因重复：prohibited_content 连续 5 次（换写法已用完）"}},
		{name: "首轮写完而缺标记，核对写了几句又被拦", streams: blocked(continuedRound(continuedText, 1), continuedRound("她走到河边。她坐了很久。", 8)),
			want: continuedWant{prompts: "首轮 标记核对", text: continuedText + "她走到河边。她坐了很久。", finish: "max_tokens", provider: "interrupted",
				recovery: "partial:marker,prohibited_content", stop: checkBlocked},
			plain: continuedWant{prompts: "首轮 标记核对 " + continuedLadder, text: continuedText + "她走到河边。她坐了很久。", finish: "max_tokens", provider: "interrupted",
				recovery: "partial:marker," + blockedTimes(5) + ";block_rewrite,block_skip", stop: roundsUsedStop}},
		{name: "拦截后断流、503、重置", streams: []string{openCut, continuedBreak, "", "", rest}, errs: map[int]error{2: send503, 3: continuedReset}, resent: []int{2, 3},
			want: continuedWant{prompts: "首轮 续写 续写 续写", text: openText, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,interrupted,interrupted,interrupted;official_break,break_retry", stop: noProgressStop},
			plain: continuedWant{prompts: "首轮 续写 续写 续写", text: openText, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,interrupted,interrupted,interrupted;break_retry", stop: noProgressStop}},
		{name: "拦截后短停、缺标记、标签开着，核对补上闭合后被拦", streams: blocked(openCut, continuedRound(continuedShort, 1), continuedRound("\n</story>", 8)),
			want: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort + "\n</story>", finish: "stop",
				recovery: "recovered:prohibited_content,tail_tag;official_break,tail_merged,tail_closed,check_failed",
				stop:     "标记核对轮被上游拦截（prohibited_content），按核对前的 stop 结束"},
			plain: continuedWant{prompts: "首轮 续写 结尾核对 换写法 2 换写法 3 换写法 4", text: openText + continuedShort + "\n", finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,tail_tag," + blockedTimes(4) + ";tail_merged,rollback,tail_kept,block_rewrite,block_skip,tail_unclosed", stop: roundsUsedStop}},
		{name: "拦截后短停、有标记、标签开着，核对补上闭合后被拦", streams: blocked(openCut, shortEnd, continuedRound("\n</story>", 8)),
			want: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort + "\n</story>", finish: "stop",
				recovery: "recovered:prohibited_content,tail_tag;official_break,tail_closed,tail_failed", stop: "结尾核对轮被上游拦截（prohibited_content），按核对前的 stop 结束"},
			plain: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort + "\n</story>", finish: "stop",
				recovery: "recovered:prohibited_content,tail_tag;tail_closed,tail_failed", stop: "结尾核对轮被上游拦截（prohibited_content），按核对前的 stop 结束"}},
		{name: "拦截后短停、有标记、标签开着，核对补上闭合后断流", streams: []string{openCut, shortEnd, longStream(longTextFrame("\n</story>", false)), rest},
			want: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort + "\n</story>", finish: "stop", trailer: true,
				recovery: "recovered:prohibited_content,tail_tag;official_break,tail_closed,tail_failed", stop: "结尾核对轮" + eofBreak + "，按核对前的 stop 结束"},
			plain: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort + "\n</story>", finish: "stop", trailer: true,
				recovery: "recovered:prohibited_content,tail_tag;tail_closed,tail_failed", stop: "结尾核对轮" + eofBreak + "，按核对前的 stop 结束"}},
		{name: "拦截后短停、有标记、标签开着，核对的请求被 promptFeedback 拦截", streams: []string{openCut, shortEnd, longStream(`[null,[4]]`), rest},
			want: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,tail_tag,prompt_prohibited_content;official_break,tail_kept,tail_unclosed", stop: checkBlocked},
			plain: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort, finish: "stop", trailer: true,
				recovery: "recovered:prohibited_content,tail_tag;tail_kept,tail_failed,tail_unclosed", stop: "结尾核对轮被上游拦截（prompt_prohibited_content），按核对前的 stop 结束"}},
		{name: "拦截后短停、有标记、标签开着，核对发送 429", streams: []string{openCut, shortEnd, "", rest}, errs: map[int]error{2: continuedQuota},
			want: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort, finish: "max_tokens", provider: "interrupted",
				recovery: "partial:prohibited_content,tail_tag,4xx;official_break,tail_kept,tail_unclosed", stop: "流尾 HTTP 429"},
			plain: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort, finish: "stop", trailer: true,
				recovery: "recovered:prohibited_content,tail_tag;tail_kept,tail_failed,tail_unclosed", stop: "结尾核对轮出错（流尾 HTTP 429），按核对前的 stop 结束"}},
		{name: "首轮写完而缺标记，核对的请求被 promptFeedback 拦截", streams: []string{continuedRound(continuedText, 1), longStream(`[null,[4]]`), continuedRound(endMarkerText, 1)},
			want: continuedWant{prompts: "首轮 标记核对", text: continuedText, finish: "stop", trailer: true, recovery: "recovered:marker;check_failed",
				stop: "标记核对轮被上游拦截（prompt_prohibited_content），按核对前的 stop 结束"},
			plain:       continuedWant{prompts: "首轮 标记核对 标记核对", text: continuedText, finish: "stop", recovery: "recovered:marker,prompt_prohibited_content"},
			plainResent: []int{2}},
		{name: "拦截后短停、缺标记，核对也短停、标签仍开着", streams: []string{openCut, continuedRound(continuedShort, 1), continuedRound("她笑了。", 1), rest},
			want: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort + "她笑了。", finish: "stop",
				recovery: "recovered:prohibited_content,tail_tag;official_break,tail_merged,tail_more,tail_short,tail_unclosed", stop: "核对后仍缺标记"},
			plain: continuedWant{prompts: "首轮 续写 结尾核对", text: openText + continuedShort + "她笑了。", finish: "stop",
				recovery: "recovered:prohibited_content,tail_tag;tail_merged,tail_more,tail_short,tail_unclosed", stop: "核对后仍缺标记"}},
	} {
		for _, prefix := range officialPrefixes {
			for _, limit := range []int64{32768, 65536, 0} {
				capable, want, resent := limit != 0, test.want, test.resent
				if !capable {
					limit, want = 65536, test.plain
					if test.plainResent != nil {
						resent = test.plainResent
					}
				}
				segmented := capable && limit == 32768
				if capable && !segmented {
					want.recovery = oneRoundRecovery(want.recovery)
				}
				t.Run(fmt.Sprintf("%s/%s/%d/%v", test.name, prefix.name, limit, capable), func(t *testing.T) {
					model, defaults := continuedModel(limit, capable)
					upstream := &longUpstream{streams: test.streams, errs: test.errs, literal: true}
					run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), continuedRequest(model.ID, prefix.full))
					assertContinued(t, run, want)
					// 账本的轮数：合并进回复的轮数，发送阶段就失败的最后一轮没有输出、不算（没有能力码 91 的模型按核对前的 stop 结束时照旧算进去）
					rounds := len(run.calls)
					if test.errs[rounds-1] != nil && (capable || want.finish != "stop") {
						rounds--
					}
					if result := rescueResult(run.progress); result.Round != rounds {
						t.Fatalf("轮数 = %d，期望 %d", result.Round, rounds)
					}
					for index, call := range run.calls {
						if segmented && index == 0 {
							assertOfficialWire(t, call, "第 1 次")
						} else {
							assertSimulatedWire(t, call, fmt.Sprintf("第 %d 次", index+1))
						}
						if index > 0 && (call.raw == run.calls[index-1].raw) != slices.Contains(resent, index) {
							t.Fatalf("第 %d 次与上一次相同=%v，期望再发的为 %v", index+1, call.raw == run.calls[index-1].raw, resent)
						}
					}
				})
			}
		}
	}
}

// assertContinued 核对一次运行的发送次数与提示、正文、结束与最终结果；客户端正文里没有结束标记
func assertContinued(t *testing.T, run officialRun, want continuedWant) {
	t.Helper()
	var prompts []string
	for _, call := range run.calls {
		if !call.request.endMarker {
			t.Fatalf("每次发送都应带结束标记规则：%v", call.body)
		}
		prompts = append(prompts, continuedPromptKind(call))
	}
	summary, finish, result := summarizeLong(run.events), rescueFinish(run.events), rescueResult(run.progress)
	if got := strings.Join(prompts, " "); got != want.prompts {
		t.Fatalf("各次发送 = %q，期望 %q；结果 %+v", got, want.prompts, result)
	}
	if summary.text != want.text || len(summary.errs) != 0 || len(summary.finishes) != 1 || len(summary.usages) != 1 {
		t.Fatalf("正文 %q\n期望 %q\n汇总 %+v", summary.text, want.text, summary)
	}
	if finish.FinishReason != want.finish || finish.ProviderReason != want.provider || (finish.CompletedTrailer != nil) != want.trailer {
		t.Fatalf("结束 = %+v，期望 %s/%s 挂错误=%v；结果 %+v", finish, want.finish, want.provider, want.trailer, result)
	}
	if result.Recovery != want.recovery || result.Stop != want.stop {
		t.Fatalf("结果 = %q（%s）\n期望 %q（%s）", result.Recovery, result.Stop, want.recovery, want.stop)
	}
}

// TestContinuedProductionCuts 线上能力码 91 的模型 7 次写到一半被截断的回放（字节数照账本：第一段被拦截时的字节数、续写轮写出的字节数），下一轮把正文写完：
// long- 与 full-、单轮上限 32768 与 65536、续写轮的结尾带不带标记各一遍，全部追到写完，结尾的标签收住，客户端看不到标记
func TestContinuedProductionCuts(t *testing.T) {
	text := func(bytes int) string { return strings.Repeat(continuedLine, bytes/len(continuedLine)) }
	// more 返回从第 from 天写起、不少于 bytes 字节的正文（各轮的天数不同，不会被接缝当成重复）
	more := func(from, bytes int) string {
		var out strings.Builder
		for index := from; out.Len() < bytes; index++ {
			fmt.Fprintf(&out, "第%d天，雨停了。", index)
		}
		return out.String()
	}
	open := func(bytes int) string { return "<story>\n" + text(bytes) }
	rest := continuedRound(continuedClose+continuedEnd, 1)
	type cut struct {
		name     string
		first    int
		rounds   []string
		errs     map[int]error
		written  string
		recovery string
		// marked 为续写轮的结尾带不带标记两种都跑（没写出字的两次不分）
		marked bool
	}
	var cuts []cut
	for _, item := range [][2]int{{10154, 532}, {1987, 359}, {713, 128}, {15085, 144}} {
		cuts = append(cuts, cut{name: fmt.Sprintf("v%d 之后 v%d 就停", item[0], item[1]), first: item[0], rounds: []string{more(0, item[1])}, written: more(0, item[1]),
			recovery: "prohibited_content,tail_tag;official_break,", marked: true})
	}
	cuts = append(cuts,
		// 再次被拦的续写轮以“。”结尾，没有要退回的残句
		cut{name: "v6419 之后 v528 再被拦、换写法 v25425 停", first: 6419, rounds: []string{"", more(100, 25425)}, written: more(0, 528) + more(100, 25425),
			recovery: "prohibited_content,prohibited_content,tail_tag;official_break,block_rewrite,", marked: true},
		cut{name: "v2330 之后没写字就断流", first: 2330, rounds: []string{""}, recovery: "prohibited_content,interrupted;official_break,break_retry"},
		cut{name: "v5656 之后发送时重置", first: 5656, rounds: []string{""}, errs: map[int]error{1: continuedReset},
			recovery: "prohibited_content,interrupted;official_break,break_retry"},
	)
	for _, test := range cuts {
		for _, limit := range []int64{32768, 65536} {
			for _, prefix := range officialPrefixes {
				for _, ending := range []string{"", continuedEnd} {
					if ending != "" && !test.marked {
						continue
					}
					t.Run(fmt.Sprintf("%s/%d/%s/标记=%v", test.name, limit, prefix.name, ending != ""), func(t *testing.T) {
						streams := []string{continuedRound(open(test.first), 8)}
						for index, round := range test.rounds {
							switch {
							case round != "":
								streams = append(streams, continuedRound(round+ending, 1))
							case index == 0 && len(test.rounds) > 1:
								streams = append(streams, continuedRound(more(0, 528), 8))
							default:
								streams = append(streams, continuedBreak)
							}
						}
						streams = append(streams, rest)
						model, defaults := continuedModel(limit, true)
						upstream := &longUpstream{streams: streams, errs: test.errs, literal: true}
						run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), continuedRequest(model.ID, prefix.full))
						summary, finish, result := summarizeLong(run.events), rescueFinish(run.events), rescueResult(run.progress)
						recovery := "recovered:" + test.recovery
						if test.marked {
							if ending == "" {
								recovery += "tail_merged,"
							}
							recovery += "tail_more,tail_short"
						}
						if limit == 65536 {
							recovery = oneRoundRecovery(recovery)
						}
						if len(run.calls) != len(streams) || summary.text != open(test.first)+test.written+continuedClose || finish.FinishReason != "stop" ||
							finish.CompletedTrailer != nil || result.Recovery != recovery || result.Stop != "" {
							t.Fatalf("调用=%d 正文 %d 字节 结束=%+v 结果=%q（%s），期望 %q", len(run.calls), len(summary.text), finish, result.Recovery, result.Stop, recovery)
						}
						// 续写轮的输出上限：目录单轮上限与剩余额度取小
						if got := *run.calls[1].request.Config.MaxOutputTokens; got != min(limit, 65536-40) {
							t.Fatalf("第 2 次的输出上限 = %d", got)
						}
					})
				}
			}
		}
	}
}

// TestContinuedFailureError 失败方式 error：核对没问成时不论怎样结束都不把已写的回复变成错误；核对写了字、断流之后已是普通救援轮，它再救不回时照配置返回错误
func TestContinuedFailureError(t *testing.T) {
	openCut, textCut := continuedRound(continuedOpen+continuedCut, 8), continuedRound(continuedText+continuedCut, 8)
	short := continuedRound(continuedShort, 1)
	for _, test := range []struct {
		name    string
		streams []string
		errs    map[int]error
		calls   int
		finish  string
	}{
		{name: "标记核对被拦", streams: []string{continuedRound(continuedText, 1), continuedRound("", 8)}, calls: 2, finish: "stop"},
		{name: "拦截之后标记核对被拦", streams: []string{textCut, short, continuedRound("", 8)}, calls: 3, finish: "max_tokens"},
		{name: "拦截之后合并的核对被拦", streams: []string{openCut, short, continuedRound("", 8)}, calls: 3, finish: "max_tokens"},
		{name: "拦截之后结尾核对被拦", streams: []string{openCut, continuedRound(continuedShort+continuedEnd, 1), continuedRound(continuedWrote, 8)}, calls: 3, finish: "max_tokens"},
		{name: "拦截之后标记核对断流两次", streams: []string{textCut, short, continuedBreak, continuedBreak}, calls: 4, finish: "max_tokens"},
		{name: "拦截之后结尾核对断流两次", streams: []string{openCut, continuedRound(continuedShort+continuedEnd, 1), continuedBreak, continuedBreak}, calls: 4, finish: "max_tokens"},
		{name: "拦截之后标记核对 429", streams: []string{textCut, short, ""}, errs: map[int]error{2: continuedQuota}, calls: 3, finish: "max_tokens"},
		{name: "拦截之后结束原因读不出", streams: []string{textCut, short, longStream(`[[[null,{"a":1}]],null,[10,0,10]]`)}, calls: 3, finish: "max_tokens"},
		{name: "核对写字后断流，救援轮断流两次", streams: []string{continuedRound(continuedText, 1), longStream(longTextFrame(continuedWrote, false)), continuedBreak, continuedBreak},
			calls: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := continuedModel(32768, true)
			upstream := &longUpstream{streams: append(test.streams, "不应再发"), errs: test.errs, literal: true}
			request := continuedRequest(model.ID, true)
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
			run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			summary, result := summarizeLong(run.events), rescueResult(run.progress)
			if test.finish == "" {
				var failed *AntiTruncationFailedError
				if len(run.calls) != test.calls || len(run.events) != 1 || !errors.As(run.events[0].Err, &failed) || result.Result != "failed" {
					t.Fatalf("调用=%d 汇总=%+v 结果=%+v，期望按配置返回错误", len(run.calls), summary, result)
				}
				return
			}
			if len(run.calls) != test.calls || len(summary.errs) != 0 || rescueFinish(run.events).FinishReason != test.finish || !strings.HasPrefix(summary.text, continuedOpen[:3]) &&
				!strings.HasPrefix(summary.text, continuedText) {
				t.Fatalf("调用=%d 汇总=%+v 结果=%+v", len(run.calls), summary, result)
			}
		})
	}
}

// TestContinuedCheckUnsent 要发的标记核对被护栏或 64 轮检查拦下、没有发出（救援轮没有新的正文、救援轮数用完、剩余额度不足、已到最多轮数）：没有结构开着、之前没被内容
// 拦截过时照这一轮的 stop 结束，记 check_failed，触发码不记；标签还开着或之前被拦截过时按没写完结束。失败方式 error 时同样把已写的回复交出。没有能力码 91 的模型
// 照旧按没写完结束、失败方式 error 时返回错误（plain 为停止原因，plainRecovery 为那时的 recovery）
func TestContinuedCheckUnsent(t *testing.T) {
	broken, short := longStream(longTextFrame(continuedText, false)), continuedRound(continuedShort, 1)
	textCut := continuedRound(continuedText+continuedCut, 8)
	thought := longStream(longTextFrame("想一想", true), longFinishFrame(1, "", 10, 0, 40, 30))
	part := func(index int) string {
		return fmt.Sprintf("第%d天，雨停了，", index) + strings.Repeat("她又走了很远的路。", 10)
	}
	// alternate 为断流之后的救援轮轮流以流尾 500、断流结束，每轮写出几百字节，第 5 轮写完而缺标记
	alternate := []string{broken}
	written := continuedText
	for index := range 4 {
		text := part(index)
		written += text
		if index%2 == 0 {
			alternate = append(alternate, regenStream(`[13,"internal error"]`, longTextFrame(text, false)))
		} else {
			alternate = append(alternate, longStream(longTextFrame(text, false)))
		}
	}
	alternate, written = append(alternate, short), written+continuedShort
	full := func(text string) string {
		return longStream(longTextFrame(text, false), longFinishFrame(1, "", 10, 65300, 65310))
	}
	small := longStream(longTextFrame("一段。", false), longFinishFrame(22, "tok-1", 10, 5, 15))
	const unsent = "标记核对轮没有发出：%s，按核对前的 stop 结束"
	type unsentCase struct {
		name    string
		streams []string
		// rounds 为救援轮数（0 为默认 5），total 为总上限（0 为 65536），limit 为只在这个单轮上限上跑（0 为两种都跑）
		rounds       int
		total, limit int64
		text         string
		// provider 不为空时按没写完结束，否则按 stop 结束；trailer 为结束事件上挂着流尾错误
		provider, recovery, reason string
		trailer                    bool
		plainRecovery              string
	}
	for _, test := range []unsentCase{
		{name: "断流后只有思考就停", streams: []string{broken, thought}, text: continuedText, recovery: "recovered:interrupted;official_break,check_failed",
			reason: noProgressStop, plainRecovery: "interrupted,marker"},
		{name: "断流后什么都没写就停", streams: []string{broken, continuedRound("", 1)}, text: continuedText, recovery: "recovered:interrupted;official_break,check_failed",
			reason: noProgressStop, plainRecovery: "interrupted,marker"},
		{name: "救援轮数为 1", streams: []string{broken, short}, rounds: 1, text: continuedText + continuedShort, recovery: "recovered:interrupted;official_break,check_failed",
			reason: "救援轮数已用完（1）", plainRecovery: "interrupted,marker"},
		{name: "救援轮数为 1，流尾 500", streams: []string{broken, regenStream(`[13,"internal error"]`, longTextFrame(continuedShort, false), longFinishFrame(1, "", 10, 5, 15))},
			rounds: 1, text: continuedText + continuedShort, recovery: "recovered:interrupted;official_break,check_failed", reason: "救援轮数已用完（1）", trailer: true,
			plainRecovery: "interrupted,marker"},
		{name: "断了 5 次", streams: alternate, text: written,
			recovery: "recovered:interrupted,interrupted,interrupted,interrupted,interrupted;official_break,check_failed", reason: roundsUsedStop,
			plainRecovery: "interrupted,interrupted,interrupted,interrupted,interrupted,marker"},
		{name: "一轮写到只剩不足 256", streams: []string{full(continuedText)}, text: continuedText, reason: "剩余输出额度不足 256", plainRecovery: "marker"},
		{name: "两段写到只剩不足 256", limit: 32768, streams: []string{continuedSegment("上半。"), longStream(longTextFrame("下半。", false), longFinishFrame(1, "", 10, 32600, 32610))},
			text: "上半。下半。", recovery: "extended:extend;check_failed", reason: "剩余输出额度不足 256"},
		{name: "第 64 轮", limit: 32768, total: 1048576, streams: append(slices.Repeat([]string{small}, longOutputMaxRounds-1), short),
			text:     strings.Repeat("一段。", longOutputMaxRounds-1) + continuedShort,
			recovery: "extended:" + strings.TrimSuffix(strings.Repeat("extend,", longOutputMaxRounds-1), ",") + ";check_failed", reason: "达到最多轮数"},
		{name: "标签开着，救援轮数为 1", streams: []string{longStream(longTextFrame(continuedOpen, false)), short}, rounds: 1, text: continuedOpen + continuedShort,
			provider: ProviderReasonInterrupted, recovery: "partial:interrupted,tail_tag;official_break,tail_merged", reason: "救援轮数已用完（1）",
			plainRecovery: "interrupted,tail_tag;tail_merged"},
		{name: "标签开着，一轮写到只剩不足 256", streams: []string{full(continuedOpen)}, text: continuedOpen, provider: ProviderReasonInterrupted,
			recovery: "partial:tail_tag;tail_merged", reason: "剩余输出额度不足 256", plainRecovery: "tail_tag;tail_merged"},
		{name: "拦截后，救援轮数为 1", streams: []string{textCut, short}, rounds: 1, text: continuedText + continuedCut + continuedShort, provider: ProviderReasonInterrupted,
			recovery: "partial:prohibited_content,marker;official_break", reason: "救援轮数已用完（1）", plainRecovery: "prohibited_content,marker"},
		{name: "拦截后什么都没写就停", streams: []string{textCut, continuedRound("", 1)}, text: continuedText + continuedCut, provider: ProviderReasonInterrupted,
			recovery: "partial:prohibited_content,marker;official_break", reason: noProgressStop, plainRecovery: "prohibited_content,marker"},
	} {
		for _, limit := range []int64{32768, 65536, 0} {
			capable := limit != 0
			if test.limit != 0 && limit != test.limit {
				continue
			}
			if !capable {
				limit = 65536
			}
			for _, failure := range []bool{false, true} {
				for _, prefix := range officialPrefixes {
					if failure && !prefix.full {
						continue
					}
					t.Run(fmt.Sprintf("%s/%d/%v/%s/error=%v", test.name, limit, capable, prefix.name, failure), func(t *testing.T) {
						model, defaults := continuedModel(limit, capable)
						upstream := &longUpstream{streams: append(slices.Clone(test.streams), "不应再发"), literal: true}
						request := continuedRequest(model.ID, prefix.full)
						request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: failure, WrapDisabled: true}
						if test.rounds != 0 {
							request.AntiTruncation.MaxRounds = test.rounds
						}
						if test.total != 0 {
							request.LongOutputDefaultTokens = test.total
						}
						run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
						result := rescueResult(run.progress)
						if len(run.calls) != len(test.streams) {
							t.Fatalf("调用=%d 结果=%+v", len(run.calls), result)
						}
						if !capable && failure {
							var failed *AntiTruncationFailedError
							if len(run.events) != 1 || !errors.As(run.events[0].Err, &failed) || result.Recovery != "failed:"+test.plainRecovery || result.Stop != test.reason {
								t.Fatalf("没有能力码 91：事件=%+v 结果=%+v，期望按配置返回错误", summarizeLong(run.events), result)
							}
							return
						}
						finish, provider, recovery, stop := "stop", test.provider, test.recovery, fmt.Sprintf(unsent, test.reason)
						if capable && limit == 65536 {
							recovery = oneRoundRecovery(recovery)
						}
						if !capable {
							provider, recovery = ProviderReasonInterrupted, "partial:"+test.plainRecovery
						}
						if provider != "" {
							finish, stop = "max_tokens", test.reason
						}
						summary, ended := summarizeLong(run.events), rescueFinish(run.events)
						if summary.text != test.text || len(summary.errs) != 0 || len(summary.finishes) != 1 || len(summary.usages) != 1 || ended.FinishReason != finish ||
							ended.ProviderReason != provider || (ended.CompletedTrailer != nil) != test.trailer || result.Recovery != recovery || result.Stop != stop {
							t.Fatalf("汇总=%+v 结束=%+v\n结果=%q（%s），期望 %q（%s）", summary, ended, result.Recovery, result.Stop, recovery, stop)
						}
					})
				}
			}
		}
	}
}

// TestContinuedBlockedBeforeDelivery 第一轮还没交出内容就被内容拦截、由 Generate 降低思考重新生成过（没有触发码）：同样算“之前被内容拦截过”，之后的核对没问成（又被拦、
// 断流两次、发不出）或结尾核对被拦而标签还开着时按没写完结束，不能说成写完了。写出 1KB 以上之后、换到新账号之后照样记得；只有思考而重新生成的不算。没有能力码 91 的
// 模型不变
func TestContinuedBlockedBeforeDelivery(t *testing.T) {
	blocked := continuedRound("", 8)
	thoughtBlocked := longStream(longTextFrame("想一想", true), longFinishFrame(8, "", 10, 0, 40, 30))
	thoughtStop := longStream(longTextFrame("想一想", true), longFinishFrame(1, "", 10, 0, 40, 30))
	finished := continuedRound(continuedText, 1)
	thinking := func(defaults GenerationDefaults) GenerationDefaults {
		defaults.Thinking, defaults.ThinkingLevel, defaults.DefaultThinkingLevel = true, true, 3
		return defaults
	}
	again := slices.Repeat([]string{blocked}, 6)
	// last 返回最后一次的最终结果：被放弃的那次也报告过一次空结果
	last := func(progress []ContinuationProgress) ContinuationProgress {
		results := progressStages(progress, ContinuationResult)
		return results[len(results)-1]
	}
	const checkFailed = "标记核对轮被上游拦截（prohibited_content），按核对前的 stop 结束"
	for _, test := range []struct {
		name    string
		streams []string
		calls   int
		text    string
		// provider 为空时按 stop 结束；fullOnly 为只跑 full-（long- 已交出思考，不重新生成），long 不为空时是 long- 的 recovery
		provider, recovery, stop string
		long                     string
		fullOnly                 bool
		plainCalls               int
		plain                    string
	}{
		{name: "核对又被拦", streams: append([]string{blocked, finished}, again...), calls: 3, text: continuedText, provider: "interrupted",
			recovery: "partial:marker,prohibited_content", stop: checkBlocked, plainCalls: 7, plain: "partial:marker," + blockedTimes(5) + ";block_rewrite,block_skip"},
		{name: "只交出思考就被拦，核对又被拦", streams: append([]string{thoughtBlocked, finished}, again...), calls: 3, text: continuedText, provider: "interrupted",
			recovery: "partial:marker,prohibited_content", stop: checkBlocked, long: "partial:prohibited_content,marker,prohibited_content;official_break",
			plainCalls: 7, plain: "partial:marker," + blockedTimes(5) + ";block_rewrite,block_skip"},
		{name: "核对断流两次", streams: []string{blocked, finished, continuedBreak, continuedBreak, "不应再发"}, calls: 4, text: continuedText, provider: "interrupted",
			recovery: "partial:marker,interrupted,interrupted;break_retry", stop: noProgressStop, plainCalls: 4, plain: "partial:marker,interrupted,interrupted;break_retry"},
		{name: "核对发不出", streams: []string{blocked, longStream(longTextFrame(continuedText, false), longFinishFrame(1, "", 10, 65300, 65310)), "不应再发"}, calls: 2,
			text: continuedText, provider: "interrupted", recovery: "partial:marker", stop: "剩余输出额度不足 256", plainCalls: 2, plain: "partial:marker"},
		{name: "结尾核对被拦", streams: append([]string{blocked, continuedRound(continuedOpen+continuedEnd, 1)}, again...), calls: 3, text: continuedOpen, provider: "interrupted",
			recovery: "partial:tail_tag,prohibited_content;tail_kept,tail_unclosed", stop: checkBlocked, plainCalls: 3, plain: "recovered:tail_tag;tail_kept,tail_failed,tail_unclosed"},
		{name: "只有思考而重新生成", fullOnly: true, streams: append([]string{thoughtStop, finished}, again...), calls: 3, text: continuedText,
			recovery: "recovered:marker;check_failed", stop: checkFailed, plainCalls: 7, plain: "partial:marker," + blockedTimes(5) + ";block_rewrite,block_skip"},
	} {
		for _, limit := range []int64{32768, 65536, 0} {
			for _, prefix := range officialPrefixes {
				capable := limit != 0
				if test.fullOnly && !prefix.full || !capable && test.long != "" && !prefix.full {
					continue
				}
				t.Run(fmt.Sprintf("%s/%d/%s", test.name, limit, prefix.name), func(t *testing.T) {
					model, defaults := continuedModel(max(limit, 32768), capable)
					if !capable {
						model, defaults = continuedModel(65536, false)
					}
					upstream := &longUpstream{streams: test.streams, literal: true}
					request := continuedRequest(model.ID, prefix.full)
					request.Config.ReasoningEffort = "high"
					run := runOfficial(t, longClient(t, upstream, model, thinking(defaults)), upstream, context.Background(), request)
					summary, finish, result := summarizeLong(run.events), rescueFinish(run.events), last(run.progress)
					if !capable {
						if len(run.calls) != test.plainCalls || summary.text != test.text || result.Recovery != test.plain {
							t.Fatalf("没有能力码 91：调用=%d 汇总=%+v 结果=%+v", len(run.calls), summary, result)
						}
						return
					}
					recovery, want := test.recovery, "max_tokens"
					if test.long != "" && !prefix.full {
						recovery = test.long
						if limit == 65536 {
							recovery = oneRoundRecovery(recovery)
						}
					}
					if test.provider == "" {
						want = "stop"
					}
					if len(run.calls) != test.calls || summary.text != test.text || finish.FinishReason != want || finish.ProviderReason != test.provider ||
						result.Recovery != recovery || result.Stop != test.stop {
						t.Fatalf("调用=%d 汇总=%+v 结束=%+v 结果=%+v", len(run.calls), summary, finish, result)
					}
				})
			}
		}
	}

	// 重新生成的那次遇 429、换到新账号：记在请求级的同因护栏上，新账号上的核对又被拦时同样按没写完结束
	model, defaults := continuedModel(32768, true)
	upstream := &longUpstream{streams: []string{blocked, "", finished, blocked, "不应再发"}, errs: map[int]error{1: continuedQuota}, literal: true}
	client := resumeClient(t, upstream, model, thinking(defaults))
	request := continuedRequest(model.ID, true)
	request.Config.ReasoningEffort = "high"
	ctx := ContextWithSameCauseGuard(context.Background(), NewSameCauseGuard())
	if events, calls, _ := rescueRunRequest(t, client, upstream, ctx, request); len(calls) != 2 || len(events) != 1 || events[0].Kind != EventError {
		t.Fatalf("第一个账号：调用=%d 事件=%+v", len(calls), events)
	}
	request.AccountID = resumeAccountB
	events, calls, progress := rescueRunRequest(t, client, upstream, ctx, request)
	if finish, result := rescueFinish(events), last(progress); len(calls) != 4 || finish.FinishReason != "max_tokens" || result.Recovery != "partial:marker,prohibited_content" {
		t.Fatalf("新账号：调用=%d 结束=%+v 结果=%+v", len(calls), finish, result)
	}
}

// TestContinuedCheckOddEndings 核对轮的其他结局：结束原因读不出（可能是没读懂的拦截原因）、非内容类的拦截原因、从头重写、只有思考就写满单轮上限——核对前的 stop
// 仍然成立时按 stop 结束，之前被拦截过或结构还开着时按没写完结束；接着写出正文、写满总上限的照上游的 max_tokens 结束；只回了标记之后才写到上限的算核对通过；策略提示帧
// 嫌疑照原规则（policy_frame）
func TestContinuedCheckOddEndings(t *testing.T) {
	finished := continuedRound(continuedText, 1)
	textCut, short := continuedRound(continuedText+continuedCut, 8), continuedRound(continuedShort, 1)
	openCut, shortEnd := continuedRound(continuedOpen+continuedCut, 8), continuedRound(continuedShort+continuedEnd, 1)
	unreadable := longStream(`[[[null,{"a":1}]],null,[10,0,10]]`)
	thoughtFull := longStream(longTextFrame("想一想", true), longFinishFrame(2, "", 10, 0, 32778, 32768))
	const (
		plainCut        = "标记核对轮%s，按核对前的 stop 结束"
		thoughtFullStop = "本轮没有新的正文（思考占满单轮上限），不续写"
	)
	// opening 为正文的开头：核对轮又从这里写起时接缝判为从头重写
	const opening = "从前有一座山，山上有一座庙，庙里住着一位老人和一只猫。"
	for _, test := range []struct {
		name    string
		streams []string
		text    string
		// finish 为空时是 stop；record 为中断记录里应有的写法（不核对时为空）
		finish, provider, recovery, stop, record string
	}{
		{name: "结束原因读不出", streams: []string{finished, unreadable}, text: continuedText, recovery: "recovered:marker;check_failed",
			stop: fmt.Sprintf(plainCut, "结束原因读不出")},
		{name: "拦截之后结束原因读不出", streams: []string{textCut, short, unreadable}, text: continuedText + continuedCut + continuedShort, finish: "max_tokens",
			provider: "interrupted", recovery: "partial:prohibited_content,marker;official_break", stop: "结束原因读不出"},
		{name: "拦截之后结尾核对的结束原因读不出", streams: []string{openCut, shortEnd, unreadable}, text: continuedOpen + continuedCut + continuedShort,
			finish: "max_tokens", provider: "interrupted", recovery: "partial:prohibited_content,tail_tag;official_break,tail_kept,tail_unclosed", stop: "结束原因读不出"},
		{name: "language", streams: []string{finished, longStream(namedFinishFrame("LANGUAGE"))}, text: continuedText, recovery: "recovered:marker;check_failed",
			stop: fmt.Sprintf(plainCut, "被上游拦截（language）")},
		{name: "写了几句后 language", streams: []string{finished, longStream(longTextFrame(continuedWrote, false), namedFinishFrame("LANGUAGE"))},
			text: continuedText + continuedWrote, finish: "max_tokens", provider: "interrupted", recovery: "partial:marker,language", stop: checkBlocked},
		{name: "从头重写", streams: []string{continuedRound(opening+continuedText, 1), continuedRound(opening+"他", 1)}, text: opening + continuedText,
			recovery: "recovered:marker;check_failed", stop: fmt.Sprintf(plainCut, "从头重写，已丢弃"), record: "2.r=rewrite"},
		{name: "拦截之后从头重写", streams: []string{continuedRound(opening+continuedText+continuedCut, 8), short, continuedRound(opening+"他", 1)},
			text:   opening + continuedText + continuedCut + continuedShort,
			finish: "max_tokens", provider: "interrupted", recovery: "partial:prohibited_content,marker;official_break", stop: "续写轮从头重写，已放弃"},
		{name: "拦截之后结尾核对从头重写", streams: []string{openCut, shortEnd, continuedRound(continuedOpen[:300], 1)}, text: continuedOpen + continuedCut + continuedShort,
			recovery: "recovered:prohibited_content,tail_tag;official_break,tail_dropped,tail_unclosed", stop: shapeRewriteStop},
		{name: "拦截之后结尾核对从头重写又被拦", streams: []string{openCut, shortEnd, continuedRound(continuedOpen[:300], 8)},
			text: continuedOpen + continuedCut + continuedShort, finish: "max_tokens", provider: "interrupted",
			recovery: "partial:prohibited_content,tail_tag;official_break,tail_dropped,tail_unclosed", stop: "续写轮从头重写，已放弃"},
		{name: "拦截之后结尾核对没收住结构", streams: []string{openCut, shortEnd, continuedRound(continuedWrote, 1)}, text: continuedOpen + continuedCut + continuedShort,
			recovery: "recovered:prohibited_content,tail_tag;official_break,tail_dropped,tail_unclosed", stop: shapeDroppedStop},
		{name: "拦截之后结尾核对没收住结构，流尾报错", streams: []string{openCut, shortEnd, regenStream(`[13,"internal error"]`, longTextFrame(continuedWrote, false), longFinishFrame(1, "", 10, 5, 15))},
			text:     continuedOpen + continuedCut + continuedShort,
			recovery: "recovered:prohibited_content,tail_tag;official_break,tail_dropped,tail_failed,tail_unclosed", stop: shapeDroppedStop},
		{name: "只有思考就写满", streams: []string{finished, thoughtFull}, text: continuedText,
			recovery: "recovered:marker;check_failed", stop: fmt.Sprintf(plainCut, "只有思考")},
		{name: "拦截之后只有思考就写满", streams: []string{textCut, short, thoughtFull}, text: continuedText + continuedCut + continuedShort, finish: "max_tokens",
			provider: "interrupted", recovery: "partial:prohibited_content,marker;official_break", stop: thoughtFullStop},
		{name: "合并的核对只有思考就写满", streams: []string{continuedRound(continuedOpen, 1), thoughtFull}, text: continuedOpen, finish: "max_tokens",
			provider: "interrupted", recovery: "partial:tail_tag;tail_merged,tail_kept,tail_unclosed", stop: thoughtFullStop},
		{name: "拦截之后合并的核对只有思考就写满", streams: []string{openCut, short, thoughtFull}, text: continuedOpen + continuedCut + continuedShort, finish: "max_tokens",
			provider: "interrupted", recovery: "partial:prohibited_content,tail_tag;official_break,tail_merged,tail_kept,tail_unclosed", stop: thoughtFullStop},
		{name: "拦截之后结尾核对只有思考就写满", streams: []string{openCut, shortEnd, thoughtFull}, text: continuedOpen + continuedCut + continuedShort, finish: "max_tokens",
			provider: "interrupted", recovery: "partial:prohibited_content,tail_tag;official_break,tail_kept,tail_unclosed", stop: thoughtFullStop},
		{name: "拦截之后核对接着写、写满总上限", streams: []string{textCut, short, longStream(longTextFrame(continuedWrote, false), longFinishFrame(2, "", 10, 65400, 65410))},
			text: continuedText + continuedCut + continuedShort + continuedWrote, finish: "max_tokens", recovery: "recovered:prohibited_content,marker;official_break"},
		{name: "合并的核对收住了结构、写满总上限", streams: []string{continuedRound(continuedOpen, 1), longStream(longTextFrame("\n</story>", false), longFinishFrame(2, "", 10, 65400, 65410))},
			text: continuedOpen + "\n</story>", recovery: "recovered:tail_tag;tail_merged,tail_closed,check_failed", stop: fmt.Sprintf(plainCut, "异常结束（max_tokens）")},
		{name: "拦截之后核对只回标记就写到上限", streams: []string{textCut, short, longStream(longTextFrame("想一想", true), longTextFrame(endMarkerText, false),
			longFinishFrame(2, "", 10, 5, 32778, 32763))}, text: continuedText + continuedCut + continuedShort, recovery: "recovered:prohibited_content,marker;official_break"},
		{name: "策略提示帧嫌疑", streams: []string{finished, longStream(shapeFrame("甲", true, true, false), shapeFrame("乙", true, true, false), shapeFrame("丙", true, false, false))},
			text: continuedText + "甲乙丙", finish: "max_tokens", provider: ProviderReasonPolicyFrame, recovery: "partial:marker,policy_frame"},
		{name: "合并的核对收住了结构，策略提示帧嫌疑", streams: []string{continuedRound(continuedOpen, 1),
			longStream(shapeFrame("\n</st", true, true, false), shapeFrame("or", true, true, false), shapeFrame("y>", true, false, false))},
			text: continuedOpen + "\n</story>", finish: "max_tokens", provider: ProviderReasonPolicyFrame, recovery: "partial:tail_tag,policy_frame;tail_merged,tail_closed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := continuedModel(32768, true)
			upstream := &longUpstream{streams: append(test.streams, "不应再发"), literal: true}
			run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), continuedRequest(model.ID, false))
			summary, finish, result := summarizeLong(run.events), rescueFinish(run.events), rescueResult(run.progress)
			want := test.finish
			if want == "" {
				want = "stop"
			}
			if len(run.calls) != len(test.streams) || summary.text != test.text || finish.FinishReason != want || finish.ProviderReason != test.provider ||
				finish.FinishUnreadable || result.Recovery != test.recovery || test.stop != "" && result.Stop != test.stop ||
				!strings.Contains(run.record.String(), test.record) {
				t.Fatalf("调用=%d 正文=%q 结束=%+v 结果=%q（%s）中断记录=%q\n期望 %q（%s）", len(run.calls), summary.text, finish, result.Recovery, result.Stop,
					run.record.String(), test.recovery, test.stop)
			}
		})
	}
}

// TestContinuedCheckUnreadable 核对轮的结束原因读不出，之后正常收尾，或者流尾 429、流尾 500、断开：有官网续写能力的模型上，核对通过的、照核对前的 stop 结束的，客户端看到的
// 都是 stop——读不出的是核对轮的结束原因，不是整条回复的——核对轮的错误照样挂在结束事件上；按没写完结束的是 max_tokens 与 interrupted，错误随失败进度交出；不是核对轮的照样
// 如实 unspecified。没有能力码 91 的模型与这项改动之前完全相同（plain）：标记核对如实 unspecified，结尾核对没问成、之后又出错的也报 unspecified
func TestContinuedCheckUnreadable(t *testing.T) {
	const (
		unreadable = `[[[null,{"a":1}]],null,[10,0,10]]`
		unread     = "结束原因读不出"
		markerCut  = "标记核对轮结束原因读不出，按核对前的 stop 结束"
		tailCut    = "结尾核对轮结束原因读不出，按核对前的 stop 结束"
		opening    = "从前有一座山，山上有一座庙，庙里住着一位老人和一只猫。"
	)
	// outcome 为结束原因（failed 为核对轮之后又出错时的，与没有出错时相同时为空）、recovery 与停止原因
	type outcome struct{ finish, failed, recovery, stop string }
	textCut, short := continuedRound(continuedText+continuedCut, 8), continuedRound(continuedShort, 1)
	openCut, shortEnd, openEnd := continuedRound(continuedOpen+continuedCut, 8), continuedRound(continuedShort+continuedEnd, 1), continuedRound(continuedOpen+continuedEnd, 1)
	cutText, cutOpen := continuedText+continuedCut+continuedShort, continuedOpen+continuedCut+continuedShort
	for _, test := range []struct {
		name string
		// before 为核对轮之前的各轮，reply 为核对轮写出的正文，text 为客户端正文
		before      []string
		reply, text string
		want, plain outcome
	}{
		{name: "标记核对什么都没写", before: []string{continuedRound(continuedText, 1)}, text: continuedText,
			want: outcome{finish: "stop", recovery: "recovered:marker;check_failed", stop: markerCut}, plain: outcome{finish: "unspecified", recovery: "blocked:marker", stop: unread}},
		{name: "标记核对只回了标记", before: []string{continuedRound(continuedText, 1)}, reply: endMarkerText, text: continuedText,
			want: outcome{finish: "stop", recovery: "recovered:marker"}, plain: outcome{finish: "unspecified", recovery: "blocked:marker", stop: unread}},
		{name: "拦截之后标记核对只回了标记", before: []string{textCut, short}, reply: endMarkerText, text: cutText,
			want:  outcome{finish: "stop", recovery: "recovered:prohibited_content,marker;official_break"},
			plain: outcome{finish: "unspecified", recovery: "blocked:prohibited_content,marker", stop: unread}},
		{name: "拦截之后标记核对什么都没写", before: []string{textCut, short}, text: cutText,
			want:  outcome{finish: "max_tokens", recovery: "partial:prohibited_content,marker;official_break", stop: unread},
			plain: outcome{finish: "unspecified", recovery: "blocked:prohibited_content,marker", stop: unread}},
		{name: "标记核对从头重写", before: []string{continuedRound(opening+continuedText, 1)}, reply: opening + "他", text: opening + continuedText,
			want:  outcome{finish: "stop", recovery: "recovered:marker;check_failed", stop: "标记核对轮从头重写，已丢弃，按核对前的 stop 结束"},
			plain: outcome{finish: "max_tokens", recovery: "partial:marker", stop: "续写轮从头重写，已放弃"}},
		{name: "合并的核对收住了结构", before: []string{continuedRound(continuedOpen, 1)}, reply: "\n</story>", text: continuedOpen + "\n</story>",
			want:  outcome{finish: "stop", recovery: "recovered:tail_tag;tail_merged,tail_closed,check_failed", stop: markerCut},
			plain: outcome{finish: "unspecified", recovery: "blocked:tail_tag;tail_merged,tail_closed", stop: unread}},
		{name: "结尾核对什么都没写", before: []string{openEnd}, text: continuedOpen,
			want:  outcome{finish: "stop", recovery: "recovered:tail_tag;tail_kept,tail_failed,tail_unclosed", stop: tailCut},
			plain: outcome{finish: "stop", failed: "unspecified", recovery: "recovered:tail_tag;tail_kept,tail_failed,tail_unclosed", stop: tailCut}},
		{name: "结尾核对的回复丢掉了", before: []string{openEnd}, reply: continuedWrote, text: continuedOpen,
			want:  outcome{finish: "stop", recovery: "recovered:tail_tag;tail_dropped,tail_failed,tail_unclosed", stop: shapeDroppedStop},
			plain: outcome{finish: "stop", failed: "unspecified", recovery: "recovered:tail_tag;tail_dropped,tail_failed,tail_unclosed", stop: shapeDroppedStop}},
		{name: "拦截之后结尾核对收住了结构", before: []string{openCut, shortEnd}, reply: "\n</story>", text: cutOpen + "\n</story>",
			want:  outcome{finish: "stop", recovery: "recovered:prohibited_content,tail_tag;official_break,tail_closed,tail_failed", stop: tailCut},
			plain: outcome{finish: "stop", failed: "unspecified", recovery: "recovered:prohibited_content,tail_tag;tail_closed,tail_failed", stop: tailCut}},
		{name: "不是核对轮，第一轮", reply: continuedText, text: continuedText,
			want: outcome{finish: "unspecified", stop: unread}, plain: outcome{finish: "unspecified", stop: unread}},
		{name: "不是核对轮，拦截之后的续写轮", before: []string{textCut}, reply: continuedShort, text: cutText,
			want:  outcome{finish: "unspecified", recovery: "blocked:prohibited_content;official_break", stop: unread},
			plain: outcome{finish: "unspecified", recovery: "blocked:prohibited_content", stop: unread}},
	} {
		var frames []string
		if test.reply != "" {
			frames = append(frames, longTextFrame(test.reply, false))
		}
		frames = append(frames, unreadable)
		for _, ending := range []struct {
			name, trailer string
			// status 为流尾错误的状态码，cut 为没有流尾、直接断开
			status int
			cut    bool
		}{
			{name: "正常收尾"},
			{name: "流尾 429", trailer: `[8,"Resource has been exhausted (e.g. check quota)."]`, status: http.StatusTooManyRequests},
			{name: "流尾 500", trailer: `[13,"internal error"]`, status: http.StatusInternalServerError},
			{name: "断开", cut: true},
		} {
			for _, mode := range []struct {
				name          string
				capable, full bool
			}{{"long-", true, false}, {"full-", true, true}, {"没有能力码 91", false, false}} {
				t.Run(test.name+"/"+ending.name+"/"+mode.name, func(t *testing.T) {
					model, defaults := continuedModel(32768, mode.capable)
					upstream := &longUpstream{streams: append(slices.Clone(test.before), regenStream(ending.trailer, frames...), "不应再发"), literal: true}
					if ending.cut {
						upstream.bodies = map[int]io.ReadCloser{len(test.before): &interruptedBody{data: strings.NewReader("[[" + strings.Join(frames, ",") + ",")}}
					}
					run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), continuedRequest(model.ID, mode.full))
					want, broken := test.want, ending.status != 0 || ending.cut
					if !mode.capable {
						want = test.plain
					}
					if broken && want.failed != "" {
						want.finish = want.failed
					}
					provider := ""
					if want.finish == "max_tokens" {
						provider = ProviderReasonInterrupted
					}
					summary, finish, result := summarizeLong(run.events), rescueFinish(run.events), rescueResult(run.progress)
					if len(run.calls) != len(test.before)+1 || summary.text != test.text || len(summary.finishes) != 1 || len(summary.errs) != 0 ||
						finish.FinishReason != want.finish || finish.ProviderReason != provider || finish.FinishUnreadable != (want.finish == "unspecified") ||
						result.Recovery != want.recovery || result.Stop != want.stop {
						t.Fatalf("调用=%d 汇总=%+v 结束=%+v 结果=%q（%s）\n期望 %+v", len(run.calls), summary, finish, result.Recovery, result.Stop, want)
					}
					// 核对轮的错误不丢：按没写完结束的随失败进度交出，其余挂在结束事件上，写明按哪个结束原因处理
					var completed *CompletedTrailerError
					failed := rescueFailed(run.progress)
					err := finish.CompletedTrailer
					if provider != "" && len(failed) == 1 {
						err = failed[0].Err
					}
					if errors.As(finish.CompletedTrailer, &completed) != (broken && provider == "") || completed != nil && completed.Finish != want.finish ||
						(len(failed) == 1) != (broken && provider != "") || (err != nil) != broken {
						t.Fatalf("结束=%+v 挂着的错误=%+v 失败进度=%+v", finish, completed, failed)
					}
					var rpcError *RPCError
					if errors.As(err, &rpcError) != (ending.status != 0) || rpcError != nil && rpcError.StatusCode != ending.status {
						t.Fatalf("核对轮的错误 = %v，期望状态码 %d", err, ending.status)
					}
				})
			}
		}
	}
}

// TestContinuedBlockLegacy ANTI_TRUNCATION_BLOCK_RETRIES=0：没有阶梯时同样认得出“之前被拦截过”，核对被拦（完成帧或 promptFeedback）就此结束、不重发。救援轮数
// 正好用完（ANTI_TRUNCATION_MAX_ROUNDS=2）时停止原因照样写核对轮被拦截，不写轮数用完
func TestContinuedBlockLegacy(t *testing.T) {
	for name, check := range map[string]string{"完成帧": continuedRound("", 8), "promptFeedback": longStream(`[null,[4]]`)} {
		for _, options := range []struct {
			tagged bool
			rounds int
		}{{false, 5}, {true, 5}, {false, 2}, {true, 2}} {
			tagged, rounds := options.tagged, options.rounds
			t.Run(fmt.Sprintf("%s/标签开着=%v/救援轮数=%d", name, tagged, rounds), func(t *testing.T) {
				first, second := continuedText+continuedCut, continuedShort
				if tagged {
					first, second = continuedOpen+continuedCut, continuedShort+continuedEnd
				}
				model, defaults := continuedModel(32768, true)
				upstream := &longUpstream{streams: []string{continuedRound(first, 8), continuedRound(second, 1), check, "不应再发"}, literal: true}
				request := continuedRequest(model.ID, false)
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: rounds, BlockLegacy: true}
				run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
				if finish, result := rescueFinish(run.events), rescueResult(run.progress); len(run.calls) != 3 || summarizeLong(run.events).text != first+continuedShort ||
					finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted || result.Stop != checkBlocked {
					t.Fatalf("调用=%d 结束=%+v 结果=%+v", len(run.calls), finish, result)
				}
			})
		}
	}
}

// TestContinuedSegmentEnds 官网续写的一段带着续写凭证结束、结尾是标记过滤器会扣住的内容（空行、"**"、代码栅栏行、"[["、写到一半的标记）时：下一段不论因
// 429（允许与不允许换号）、500、页面 NetworkError 还是连接重置发不出，客户端拿到的正文与交出的续写状态都是这一段的全部正文，一个字节不少
func TestContinuedSegmentEnds(t *testing.T) {
	quota := continuedQuota
	server := &RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13, Message: "internal error"}
	for _, ending := range []string{"。\n\n\n", "，**", "\n```\n", "\n[[", "\n[[EN", "\n**[[END]]"} {
		written := "上半段的正文" + ending
		for _, test := range []struct {
			name       string
			err        error
			switchable bool
		}{{"429", quota, false}, {"429 换号", quota, true}, {"500", server, false}, {"NetworkError", sendNetwork, false}, {"连接重置", continuedReset, false}} {
			t.Run(fmt.Sprintf("%q/%s", ending, test.name), func(t *testing.T) {
				model, defaults := continuedModel(32768, true)
				upstream := &longUpstream{streams: []string{continuedSegment(written), "", ""}, errs: map[int]error{1: test.err, 2: test.err}, literal: true}
				request := continuedRequest(model.ID, false)
				request.ResumeSwitch = test.switchable
				run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
				summary := summarizeLong(run.events)
				if summary.text != written {
					t.Fatalf("客户端正文 = %q，期望 %q", summary.text, written)
				}
				last := run.events[len(run.events)-1]
				if !test.switchable {
					if last.Kind != EventFinish || last.FinishReason != "max_tokens" {
						t.Fatalf("结束 = %+v", last)
					}
					return
				}
				var resumable *ResumableError
				if !errors.As(last.Err, &resumable) || resumable.State.text != written || resumable.State.visible != len(written) || !resumable.State.endMarker ||
					!reflect.DeepEqual(resumable.State.history.snapshot(), []Part{{Text: written}}) {
					t.Fatalf("续写状态 = %+v", last.Err)
				}
			})
		}
	}
	// 思考末尾扣住的几个字节同样放出
	model, defaults := continuedModel(32768, true)
	upstream := &longUpstream{streams: []string{
		longStream(longTextFrame("正文。", false), longTextFrame("想一想**", true), longFinishFrame(22, "tok-1", 10, 32768, 32778)),
		continuedRound("下半。"+continuedEnd, 1),
	}, literal: true}
	run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), continuedRequest(model.ID, false))
	if summary := summarizeLong(run.events); summary.text != "正文。下半。" || summary.reasoning != "想一想**" {
		t.Fatalf("汇总 = %+v", summary)
	}
}

// TestContinuedSegments 官网续写的几段：第二段早停而缺标记时发一轮核对（模拟续写，不算中途断开：不记 official_break、不写切换说明，之后写满单轮上限的延长轮
// 方式写“模拟续写”）；像标记的字分在两段之间原样到达；标记本身被切在两段之间时原样留在正文里、多发一轮核对；第二段的标记在结尾时照常删掉；前一段交出过函数调用或
// 媒体时，之后以 stop 结束不核对；最后一段写满总上限时不再接着写，没有续写凭证时改用模拟续写（见 token_lost_test.go），结尾写到一半的标记都照旧丢掉
func TestContinuedSegments(t *testing.T) {
	stopFrame := longFinishFrame(1, "", 10, 40, 50)
	media := `[[[[[[null,null,["image/png","aGVsbG8="]]],"model"]]]]`
	called := func(first string) []string {
		return []string{longStream(first, longFinishFrame(22, "tok-1", 100, 50, 150)), longStream(longTextFrame(continuedOpen, false), stopFrame), "不应再发"}
	}
	for _, test := range []struct {
		name     string
		streams  []string
		prompts  string
		official int
		text     string
		recovery string
		modes    []string
		modify   func(*GenerateRequest)
		// limited 为写满总上限，按 max_tokens 结束
		limited bool
	}{
		{name: "两段写完", streams: []string{continuedSegment("上半。"), continuedRound("下半。"+continuedEnd, 1)}, prompts: "首轮 首轮", official: 2, text: "上半。下半。",
			recovery: "extended:extend", modes: []string{ContinuationOfficial}},
		{name: "中间帧带过续写凭证、以 stop 写完", streams: []string{longStream(officialMidFrame("写完。\n[[END]]", "tok-mid", 10, 5), stopFrame), "不应再发"},
			prompts: "首轮", official: 1, text: "写完。"},
		{name: "第二段早停", streams: []string{continuedSegment("上半。"), continuedRound("下半，她", 1), continuedRound("笑了。"+continuedEnd, 1)}, prompts: "首轮 首轮 标记核对",
			official: 2, text: "上半。下半，她笑了。", recovery: "recovered:extend,marker", modes: []string{ContinuationOfficial, ContinuationRescueMarker}},
		{name: "第二段早停、标签开着", streams: []string{continuedSegment(continuedOpen), continuedRound("她", 1), continuedRound(continuedClose+continuedEnd, 1)},
			prompts: "首轮 首轮 结尾核对", official: 2, text: continuedOpen + "她" + continuedClose, recovery: "recovered:extend,tail_tag;tail_merged,tail_more,tail_short",
			modes: []string{ContinuationOfficial, ContinuationRescueShape}},
		{name: "核对之后写满再延长", streams: []string{continuedRound(continuedText, 1), longStream(longTextFrame(continuedWrote, false), longFinishFrame(2, "", 10, 32768, 32778)),
			continuedRound("写完。"+continuedEnd, 1)}, prompts: "首轮 标记核对 续写", official: 1, text: continuedText + continuedWrote + "写完。",
			recovery: "recovered:marker,extend", modes: []string{ContinuationRescueMarker, ContinuationSimulated}},
		{name: "结尾核对之后写满再延长", streams: []string{continuedRound(continuedOpen+continuedEnd, 1),
			longStream(longTextFrame(continuedLong, false), longFinishFrame(2, "", 10, 32768, 32778)), continuedRound(continuedClose+continuedEnd, 1)},
			prompts: "首轮 结尾核对 续写", official: 1, text: continuedOpen + continuedLong + continuedClose, recovery: "recovered:tail_tag,extend;tail_more",
			modes: []string{ContinuationRescueShape, ContinuationSimulated}},
		{name: "像标记的字分在两段", streams: []string{continuedSegment("上半。\n[[En"), continuedRound("dgame]] 下半。"+continuedEnd, 1)}, prompts: "首轮 首轮", official: 2,
			text: "上半。\n[[Endgame]] 下半。", recovery: "extended:extend", modes: []string{ContinuationOfficial}},
		{name: "标记分在两段", streams: []string{continuedSegment("上半。\n[[EN"), continuedRound("D]]", 1), continuedRound(endMarkerText, 1)}, prompts: "首轮 首轮 标记核对",
			official: 2, text: "上半。\n[[END]]", recovery: "recovered:extend,marker", modes: []string{ContinuationOfficial, ContinuationRescueMarker}},
		{name: "最后一段写满总上限", streams: []string{continuedSegment("上半。"), longStream(longTextFrame("下半。\n[[EN", false), longFinishFrame(2, "tok-2", 10, 32768, 32778)), "不应再发"},
			prompts: "首轮 首轮", official: 2, text: "上半。下半。", recovery: "extended:extend", modes: []string{ContinuationOfficial}, limited: true,
			modify: func(request *GenerateRequest) { request.LongOutputDefaultTokens = 65536 }},
		{name: "22 而没有续写凭证", streams: []string{longStream(longTextFrame("上半。\n[[EN", false), longFinishFrame(22, "", 10, 32768, 32778)), continuedRound("下半。"+continuedEnd, 1)},
			prompts: "首轮 续写", official: 1, text: "上半。下半。", recovery: "extended:extend;token_lost", modes: []string{ContinuationSimulated}},
		{name: "前一段交出过调用", streams: called(guardCallFrame), prompts: "首轮 首轮", official: 2, text: continuedOpen, recovery: "extended:extend",
			modes: []string{ContinuationOfficial}, modify: func(request *GenerateRequest) { request.Tools = guardTools("auto", "", false) }},
		{name: "前一段交出过媒体", streams: called(media), prompts: "首轮 首轮", official: 2, text: continuedOpen, recovery: "extended:extend",
			modes: []string{ContinuationOfficial}},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := continuedModel(32768, true)
			model.Capabilities["function_declarations"] = true
			upstream := &longUpstream{streams: test.streams, literal: true}
			request := continuedRequest(model.ID, false)
			request.LongOutputDefaultTokens = 262144
			if test.modify != nil {
				test.modify(&request)
			}
			run := runOfficial(t, longClient(t, upstream, model, defaults), upstream, context.Background(), request)
			var prompts, modes []string
			for index, call := range run.calls {
				prompts = append(prompts, continuedPromptKind(call))
				if index < test.official {
					assertOfficialWire(t, call, fmt.Sprintf("第 %d 次", index+1))
				} else {
					assertSimulatedWire(t, call, fmt.Sprintf("第 %d 次", index+1))
				}
			}
			for _, item := range progressStages(run.progress, ContinuationSending) {
				modes = append(modes, item.Mode)
			}
			summary, finish, result := summarizeLong(run.events), rescueFinish(run.events), rescueResult(run.progress)
			if strings.Join(prompts, " ") != test.prompts || summary.text != test.text || (finish.FinishReason == "max_tokens") != test.limited || len(summary.errs) != 0 ||
				result.Recovery != test.recovery || !slices.Equal(modes, test.modes) {
				t.Fatalf("各次发送=%q 方式=%q 汇总=%+v 结果=%+v", prompts, modes, summary, result)
			}
			if count := run.notes.count("中途断开"); count != 0 || result.Mode == ContinuationSimulatedAfterOfficial {
				t.Fatalf("没有断开，不应写中途断开：%v，方式 %s", run.notes.notes, result.Mode)
			}
		})
	}
}

// TestContinuedCheckSwitch 核对轮遇 429 而允许换号：标记核对照旧换号、在新账号上原样重发，标记规则与历史补的标记随续写状态带着；换不成号时就是核对没问成——核对前的
// stop 仍然成立时按 stop 结束，之前被拦截过、标签还开着时按没写完结束，失败方式 error 时都不返回错误；核对写了字之后换不成号同样。结尾核对不换号
func TestContinuedCheckSwitch(t *testing.T) {
	history := []Content{
		{Role: RoleUser, Parts: []Part{{Text: "开头"}}}, {Role: RoleAssistant, Parts: []Part{{Text: "好的。"}}}, {Role: RoleUser, Parts: []Part{{Text: "接着写"}}},
	}
	cause := errors.New("没有可换的账号")
	for _, test := range []struct {
		name    string
		streams []string
		failed  int
		// resumed 为换号后的第一次发送与 429 的那次相同
		resumed                  bool
		text, finish, provider   string
		recovery, stop, finished string
	}{
		{name: "标记核对", streams: []string{continuedRound(continuedText, 1), "", continuedRound(endMarkerText, 1)}, failed: 1, resumed: true, text: continuedText,
			finish: "stop", recovery: "recovered:marker,switch;check_failed", stop: "标记核对轮换号没有成功（没有可换的账号），按核对前的 stop 结束",
			finished: "recovered:marker,switch"},
		{name: "拦截之后标记核对", streams: []string{continuedRound(continuedText+continuedCut, 8), continuedRound(continuedShort, 1), "", continuedRound(endMarkerText, 1)}, failed: 2,
			resumed: true, text: continuedText + continuedCut + continuedShort, finish: "max_tokens", provider: ProviderReasonInterrupted,
			recovery: "partial:prohibited_content,marker,switch;official_break", stop: "换号没有成功（没有可换的账号）",
			finished: "recovered:prohibited_content,marker,switch;official_break"},
		{name: "合并的核对", streams: []string{continuedRound(continuedOpen, 1), "", continuedRound("\n</story>"+continuedEnd, 1)}, failed: 1, resumed: true, text: continuedOpen,
			finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: "partial:tail_tag,switch;tail_merged", stop: "换号没有成功（没有可换的账号）",
			finished: "recovered:tail_tag,switch;tail_merged,tail_closed"},
		{name: "标记核对写了字之后", streams: []string{continuedRound(continuedText, 1), regenStream(resumeQuotaTrailer, longTextFrame(continuedWrote, false)),
			continuedRound("写完。"+continuedEnd, 1)}, failed: 1, text: continuedText + continuedWrote, finish: "max_tokens", provider: ProviderReasonInterrupted,
			recovery: "partial:marker,switch", stop: "换号没有成功（没有可换的账号）", finished: "recovered:marker,switch"},
	} {
		t.Run(test.name, func(t *testing.T) {
			model, defaults := continuedModel(32768, true)
			upstream := &longUpstream{streams: test.streams, literal: true}
			if test.streams[test.failed] == "" {
				upstream.errs = map[int]error{test.failed: continuedQuota}
			}
			client := resumeClient(t, upstream, model, defaults)
			request := continuedRequest(model.ID, true)
			request.Contents, request.ResumeSwitch = history, true
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: true}
			events, calls, _ := rescueRunRequest(t, client, upstream, context.Background(), request)
			resumable := resumableFrom(t, events)
			given, progress, err := resumable.State.clone().GiveUp(context.Background(), "没有可换的账号", cause)
			summary, finish := summarizeLong(given), rescueFinish(given)
			if err != nil || summary.text != test.text || finish.FinishReason != test.finish || finish.ProviderReason != test.provider || len(summary.usages) != 1 ||
				progress.Recovery != test.recovery || progress.Stop != test.stop || progress.Finish != test.finish {
				t.Fatalf("换不成号：错误=%v 汇总=%+v 结束=%+v 结果=%+v", err, summary, finish, progress)
			}
			events, resumedCalls, stages := resumeOn(t, client, upstream, request, resumeAccountB, resumable.State)
			last := resumedCalls[len(resumedCalls)-1]
			if len(resumedCalls) != len(test.streams) || last.account != resumeAccountB || (last.raw == calls[test.failed].raw) != test.resumed ||
				!strings.Contains(last.raw, "Completion marker") || !reflect.DeepEqual(last.request.Contents[1].Parts, []Part{{Text: "好的。"}, {Text: endMarkerHistoryPart}}) {
				t.Fatalf("换号后的核对轮（调用 %d 次）:\n%s\n%s", len(resumedCalls), last.raw, calls[test.failed].raw)
			}
			if result := rescueResult(stages); result.Recovery != test.finished || rescueFinish(events).FinishReason != "stop" || len(summarizeLong(events).errs) != 0 {
				t.Fatalf("换号接着写：结果=%+v 事件=%+v", result, summarizeLong(events))
			}
		})
	}

	// 结尾核对遇 429 不换号：之前没有被拦截过时照核对前的 stop 结束，被拦截过、标签还开着时按没写完结束
	for _, blocked := range []bool{false, true} {
		first := []string{continuedRound(continuedOpen+continuedEnd, 1)}
		want := "recovered:tail_tag;tail_kept,tail_failed,tail_unclosed"
		if blocked {
			first = []string{continuedRound(continuedOpen, 8), continuedRound(continuedShort+continuedEnd, 1)}
			want = "partial:prohibited_content,tail_tag,4xx;official_break,tail_kept,tail_unclosed"
		}
		model, defaults := continuedModel(32768, true)
		upstream := &longUpstream{streams: append(first, "", "不应再发"), errs: map[int]error{len(first): continuedQuota}, literal: true}
		request := continuedRequest(model.ID, true)
		request.ResumeSwitch = true
		events, calls, progress := rescueRunRequest(t, resumeClient(t, upstream, model, defaults), upstream, context.Background(), request)
		if result := rescueResult(progress); len(calls) != len(first)+1 || result.Recovery != want || len(progressStages(progress, ContinuationSwitching)) != 0 ||
			len(summarizeLong(events).errs) != 0 {
			t.Fatalf("结尾核对遇 429（之前被拦截过=%v）：调用=%d 结果=%+v", blocked, len(calls), result)
		}
	}

	// 没有能力码 91 的模型：标记核对换不成号照旧按没写完结束，失败方式 error 时返回错误
	for _, failure := range []bool{false, true} {
		model, defaults := continuedModel(65536, false)
		upstream := &longUpstream{streams: []string{continuedRound(continuedText, 1), ""}, errs: map[int]error{1: continuedQuota}, literal: true}
		request := continuedRequest(model.ID, true)
		request.ResumeSwitch = true
		request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 5, FailureError: failure}
		events, _, _ := rescueRunRequest(t, resumeClient(t, upstream, model, defaults), upstream, context.Background(), request)
		given, progress, err := resumableFrom(t, events).State.GiveUp(context.Background(), "没有可换的账号", cause)
		var failed *AntiTruncationFailedError
		if failure && (!errors.As(err, &failed) || progress.Recovery != "failed:marker,switch") ||
			!failure && (err != nil || rescueFinish(given).FinishReason != "max_tokens" || progress.Recovery != "partial:marker,switch") {
			t.Fatalf("没有能力码 91（error=%v）：错误=%v 结果=%+v", failure, err, progress)
		}
	}

	// 换号发生在核对之前：换到的账号上改用模拟续写，标记照样带着，之后的核对轮仍按这套规则（被拦就按没写完结束，不进阶梯）
	model, defaults := continuedModel(32768, true)
	upstream := &longUpstream{streams: []string{
		continuedRound(continuedOpen+continuedCut, 8), regenStream(resumeQuotaTrailer, longTextFrame(continuedShort, false)), continuedRound("她笑了。", 1), continuedRound("", 8), "不应再发",
	}, literal: true}
	client := resumeClient(t, upstream, model, defaults)
	request := continuedRequest(model.ID, true)
	request.ResumeSwitch = true
	events, _, _ := rescueRunRequest(t, client, upstream, context.Background(), request)
	state := resumableFrom(t, events).State
	// 新账号的目录没有能力码 91 也一样：规则随续写状态带着
	other, otherDefaults := continuedModel(65536, false)
	client.catalogs[resumeAccountB] = modelCatalog{models: []Model{other}, entries: map[string]modelEntry{other.ID: {model: other, defaults: otherDefaults}}}
	events, calls, progress := resumeOn(t, client, upstream, request, resumeAccountB, state)
	if finish, result := rescueFinish(events), rescueResult(progress); len(calls) != 4 || continuedPromptKind(calls[3]) != "结尾核对" || finish.FinishReason != "max_tokens" ||
		result.Recovery != "partial:prohibited_content,switch,tail_tag,prohibited_content;official_break,tail_merged,tail_kept,tail_unclosed" || result.Stop != checkBlocked {
		t.Fatalf("换号之后的核对：调用=%d 结束=%+v 结果=%+v", len(calls), finish, result)
	}
}

// TestContinuedBuild 经 Build 发送时不分有没有能力码 91：full- 照样包裹，不包裹时的核对轮被拦照旧进拦截救援阶梯
func TestContinuedBuild(t *testing.T) {
	run := func(rounds []parityRound, modify func(*GenerateRequest)) ([]Event, []parityCall, []ContinuationProgress) {
		upstream := &parityUpstream{rounds: rounds, literal: true}
		model, defaults := continuedModel(65536, true)
		model.Capabilities["function_declarations"] = true
		client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
		if err != nil {
			t.Fatal(err)
		}
		client.catalogs[longTestAccount] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: defaults}}}
		request := continuedRequest(model.ID, true)
		if modify != nil {
			modify(&request)
		}
		var progress []ContinuationProgress
		ctx := ContextWithAccountLease(context.Background(), &AccountLease{channel: ChannelBuild, account: &Account{ID: longTestAccount}})
		events, err := client.Generate(ContextWithContinuationObserver(ctx, func(item ContinuationProgress) { progress = append(progress, item) }), request)
		if err != nil {
			t.Fatal(err)
		}
		return longCollect(t, events), upstream.snapshot(), progress
	}
	events, calls, _ := run([]parityRound{{chunks: []parityChunk{pFinal("写完了。", false), pFinish("STOP")}}}, nil)
	if len(calls) != 1 || !hasFinal(calls[0].request) || calls[0].request.endMarker || summarizeLong(events).text != "写完了。" {
		t.Fatalf("Build 的 full- 应照样包裹：%+v", calls[0].request.Tools)
	}
	_, calls, progress := run([]parityRound{retryDone("完整的回答。"), retryBlocked(""), retryBlocked(""), retryDone(endMarkerText)}, tailFull(false))
	if result := rescueResult(progress); len(calls) != 4 || !strings.HasPrefix(result.Recovery, "recovered:marker,prohibited_content,prohibited_content") {
		t.Fatalf("Build 的核对轮被拦应照旧进阶梯：调用=%d 结果=%+v", len(calls), result)
	}
}

// TestContinuedPlan 续写计划记下模型有没有官网续写能力：能力码 91 经 Playground 时为真，不论这次分不分段；经 Build、没有能力码 91 时为假；改用模拟续写、换号
// 之后照样带着
func TestContinuedPlan(t *testing.T) {
	for _, test := range []struct {
		name                string
		capable             bool
		channel             Channel
		total               int64
		official, continued bool
	}{
		{"分段", true, ChannelPlayground, 65536, true, true},
		{"总上限不超过一段", true, ChannelPlayground, 32768, false, true},
		{"不延长", true, ChannelPlayground, 0, false, true},
		{"经 Build", true, ChannelBuild, 65536, false, false},
		{"没有能力码 91", false, ChannelPlayground, 65536, false, false},
	} {
		model, defaults := continuedModel(32768, test.capable)
		request := continuedRequest(model.ID, false)
		request.LongOutputDefaultTokens = test.total
		plan, skip := newContinuationPlanFor(request, defaults, model.ID, test.channel)
		if plan == nil || plan.official != test.official || plan.continued != test.continued {
			t.Fatalf("%s：计划=%+v 原因=%q", test.name, plan, skip)
		}
		if state := (&ResumeState{plan: plan}); state.planFor(ChannelPlayground, time.Now()).continued != test.continued {
			t.Fatalf("%s：换号之后应照样带着", test.name)
		}
	}
}

// TestContinuedCheckRules 判定的几个小函数：blockedBefore 只认内容类拦截原因（含 prompt_ 前缀），与有没有阶梯无关；checkClosed 要求只写了闭合写法、没有要点名的
// 结构还开着；checkEnding 不改照常结束、续写与交回的判定
func TestContinuedCheckRules(t *testing.T) {
	for trigger, want := range map[string]bool{
		"safety": true, "recitation": true, "blocklist": true, "prohibited_content": true, "spii": true, "prompt_safety": true, "prompt_prohibited_content": true,
		"language": false, "image_safety": false, "other": false, "interrupted": false, "marker": false, "switch": false, "prompt_unspecified": false,
	} {
		run := newRescueRun(rescueRequest("m"), nil)
		run.triggers = []string{"extend", trigger, "tail_tag"}
		if got := run.blockedBefore(); got != want {
			t.Errorf("触发码 %s：之前被拦截过=%v，期望 %v", trigger, got, want)
		}
	}
	run := newRescueRun(rescueRequest("m"), nil)
	if run.blockedBefore() {
		t.Error("没有拦截过")
	}
	run.same.noteBlockRegeneration()
	run.same.setBlockRung(0)
	if other := newRescueRun(rescueRequest("m"), &longOutputRounds{same: run.same}); !run.blockedBefore() || !other.blockedBefore() || run.checkStands(roundOutcome{}, "") {
		t.Error("交出前因内容拦截重新生成过的同样算，同一请求的另一次 Generate 也认得出")
	}
	run = newRescueRun(rescueRequest("m"), nil)
	run.shapeBefore = replytail.Classify("", continuedOpen)
	for _, test := range []struct {
		name    string
		outcome roundOutcome
		added   string
		closed  bool
	}{
		{"只写了闭合", roundOutcome{shapeRound: true}, "\n</story>\n", true},
		{"还有结构开着", roundOutcome{shapeRound: true, shapeCand: &shapeCheck{}}, "\n</story>\n", false},
		{"另写了别的", roundOutcome{shapeRound: true}, "\n</story>\n完。", false},
		{"只写了空白", roundOutcome{shapeRound: true}, "\n\n", false},
		{"不是结尾核对轮", roundOutcome{}, "\n</story>\n", false},
	} {
		if got := run.checkClosed(test.outcome, test.added); got != test.closed {
			t.Errorf("%s：收住了=%v，期望 %v", test.name, got, test.closed)
		}
	}
	if !run.checkStands(roundOutcome{roundText: 2}, "\n\n") || run.checkStands(roundOutcome{roundText: 3, progress: true}, "字") {
		t.Error("只写了空白的标记核对轮算没写，写了字的不算")
	}
	for _, verdict := range []roundVerdict{
		{action: actionEnd}, {action: actionEnd, stop: markerStillMissingStop}, {action: actionExtend, trigger: "extend"}, {action: actionReturn},
		{action: actionRescue, kind: rescueBreak, trigger: "interrupted"},
	} {
		if got := run.checkEnding(verdict, roundOutcome{finish: &Event{FinishReason: "stop"}}, ""); !reflect.DeepEqual(got, verdict) {
			t.Errorf("判定 %+v 不应改成 %+v", verdict, got)
		}
	}
	// 之前被拦截过、只回了标记之后才出错的算核对通过；标记之前还写了别的、有函数调用、策略提示帧嫌疑的不算，照没写完结束
	blocked, failed := newRescueRun(rescueRequest("m"), nil), roundVerdict{action: actionGraceful, trigger: "4xx", reason: ProviderReasonInterrupted}
	blocked.triggers = []string{"safety"}
	for _, test := range []struct {
		name    string
		outcome roundOutcome
		passed  bool
	}{
		{"只回了标记", roundOutcome{markerAtEnd: true}, true},
		{"还写了别的", roundOutcome{markerAtEnd: true, progress: true, roundText: 3}, false},
		{"有函数调用", roundOutcome{markerAtEnd: true, tools: true}, false},
		{"策略提示帧嫌疑", roundOutcome{markerAtEnd: true, policy: true}, false},
	} {
		got := blocked.checkEnding(failed, test.outcome, "")
		if passed := got.action == actionEnd && got.checkPassed && got.stop == markerCheckPassedStop; passed != test.passed || !passed && (got.action != actionGraceful || !got.exempt) {
			t.Errorf("%s：%+v", test.name, got)
		}
	}
}
