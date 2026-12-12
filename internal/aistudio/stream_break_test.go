package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// onceErrorBody 模拟浏览器通道的响应体（camoufoxnative.protectedResponseBody 的读语义）：按块交出数据，数据用完后报一次 failure，
// 之后一直 io.EOF；failure 为 nil 时干净结束
type onceErrorBody struct {
	mu      sync.Mutex
	chunks  []string
	failure error
	failed  bool
	buffer  []byte
}

func newOnceErrorBody(failure error, chunks ...string) *onceErrorBody {
	return &onceErrorBody{chunks: append([]string(nil), chunks...), failure: failure}
}

func (body *onceErrorBody) Read(target []byte) (int, error) {
	body.mu.Lock()
	defer body.mu.Unlock()
	for len(body.buffer) == 0 {
		if len(body.chunks) == 0 {
			if body.failure != nil && !body.failed {
				body.failed = true
				return 0, body.failure
			}
			return 0, io.EOF
		}
		body.buffer, body.chunks = []byte(body.chunks[0]), body.chunks[1:]
	}
	count := copy(target, body.buffer)
	body.buffer = body.buffer[count:]
	return count, nil
}

func (body *onceErrorBody) Close() error { return nil }

// repeatErrorBody 模拟 WAA_BACKEND=go 的 HTTP/2 响应体：数据用完后每次都返回同一个错误
type repeatErrorBody struct {
	data    *strings.Reader
	failure error
}

func (body *repeatErrorBody) Read(target []byte) (int, error) {
	if body.data.Len() == 0 {
		return 0, body.failure
	}
	return body.data.Read(target)
}

func onceErrorResponse(failure error, chunks ...string) func() (*RPCResponse, error) {
	return func() (*RPCResponse, error) {
		return &RPCResponse{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}},
			Body: newOnceErrorBody(failure, chunks...),
		}, nil
	}
}

// 帧间读错误的几种真实来源（文字与 camoufoxnative 相同）：页面 fetch 读流报错、BiDi 连接断开、浏览器 60 秒没有回应
var (
	breakTypeError = errors.New("TypeError: NetworkError when attempting to fetch resource.")
	breakBiDiLost  = fmt.Errorf("BiDi 连接已断开: %w", io.ErrUnexpectedEOF)
	breakStalled   = fmt.Errorf("BiDi script.evaluate 等待回复超时: %w", context.DeadlineExceeded)
)

// breakFinishFrame 为带结束原因 stop 与完整用量的完成帧
var breakFinishFrame = longFinishFrame(1, "", 10, 5, 15)

// decodeBreak 用生产解码路径（DecodeGenerateStream 与完成帧校验）读 source，返回交出的事件、解码器、读取器记下的非 EOF 错误与结果
func decodeBreak(source io.Reader) ([]Event, *FrameDecoder, error, error) {
	reader := &streamReadFailure{source: source}
	decoder := NewFrameDecoder()
	var events []Event
	err := DecodeGenerateStream(reader, decoder, func(event Event) error {
		events = append(events, event)
		return nil
	})
	if err == nil {
		err = decoder.End()
	}
	return events, decoder, reader.err, err
}

// TestStreamSourceKeepsBetweenFrameError 两帧之间（以及 field 1 结束之后、根数组结束之前）的读错误：不包 stickyReadError 时被
// Decoder.More 吞掉、报成“$[0]: EOF”；经 streamSource 之后报原错误，错误链上也是原错误。首字前同账号重新生成的判定两种情况都是“流中断”
func TestStreamSourceKeepsBetweenFrameError(t *testing.T) {
	ctx := context.Background()
	for _, failure := range []error{breakTypeError, breakBiDiLost, breakStalled, errors.Join(breakTypeError, nil)} {
		for _, place := range []struct {
			path   string
			chunks []string
		}{
			{path: "$[0]", chunks: []string{"[[" + regenTextFrame, "," + regenTextFrame}},
			{path: "$[0]", chunks: []string{"[["}},
			{path: "$", chunks: []string{"[[" + regenTextFrame + "]"}},
		} {
			_, _, maskedRead, masked := decodeBreak(observeStreamActivity(ctx, newOnceErrorBody(failure, place.chunks...)))
			if masked == nil || masked.Error() != "AI Studio GenerateContent 协议位置 "+place.path+": EOF" || !errors.Is(maskedRead, failure) {
				t.Fatalf("%v @%s：不包时应报 EOF（读取器记下原错误），得到 %v / %v", failure, place.path, masked, maskedRead)
			}
			events, _, keptRead, kept := decodeBreak(streamSource(ctx, newOnceErrorBody(failure, place.chunks...)))
			want := "AI Studio GenerateContent 协议位置 " + place.path + ": " + failure.Error()
			if kept == nil || kept.Error() != want || !errors.Is(kept, failure) || !errors.Is(keptRead, failure) {
				t.Fatalf("%v @%s：应报原错误 %q，得到 %v / %v", failure, place.path, want, kept, keptRead)
			}
			if reason, _ := regenerationReason(masked, maskedRead, nil, regenerationScope{}); reason != "流中断" {
				t.Fatalf("%v @%s：不包时同账号重新生成的判定应是流中断", failure, place.path)
			}
			if reason, _ := regenerationReason(kept, keptRead, nil, regenerationScope{}); reason != "流中断" {
				t.Fatalf("%v @%s：同账号重新生成的判定应都是流中断", failure, place.path)
			}
			if len(events) != strings.Count(strings.Join(place.chunks, ""), regenTextFrame) {
				t.Fatalf("%v @%s：已收到的帧应照常交出，事件 = %v", failure, place.path, eventKinds(events))
			}
			// 浏览器 60 秒没有回应：错误链上带 context.DeadlineExceeded（对外 504、首事件前可换号），原先被改写成 EOF 后没有
			if deadline := errors.Is(kept, context.DeadlineExceeded); deadline != errors.Is(failure, context.DeadlineExceeded) ||
				errors.Is(masked, context.DeadlineExceeded) {
				t.Fatalf("%v @%s：DeadlineExceeded 应只在原错误带它时保留", failure, place.path)
			}
		}
	}
}

// TestStreamSourceUnchangedCases 干净结束（io.EOF）、帧中间的读错误与 WAA_BACKEND=go 的 HTTP/2 正文（出错后一直返回同一个错误）：
// 包不包 stickyReadError 结果完全相同
func TestStreamSourceUnchangedCases(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name string
		body func() io.Reader
		want string
	}{
		{name: "干净结束·帧间", body: func() io.Reader { return newOnceErrorBody(nil, "[["+regenTextFrame, ","+regenTextFrame) },
			want: "AI Studio GenerateContent 协议位置 $[0]: EOF"},
		{name: "干净结束·帧中间", body: func() io.Reader { return newOnceErrorBody(nil, "[["+regenTextFrame, ","+regenTextFrame[:9]) },
			want: "AI Studio GenerateContent 协议位置 $[0][1]: unexpected EOF"},
		{name: "读错误·帧中间", body: func() io.Reader { return newOnceErrorBody(breakTypeError, "[["+regenTextFrame, ","+regenTextFrame[:9]) },
			want: "AI Studio GenerateContent 协议位置 $[0][1]: " + breakTypeError.Error()},
		{name: "HTTP/2 正文·帧间", body: func() io.Reader {
			return &repeatErrorBody{data: strings.NewReader("[[" + regenTextFrame), failure: breakStalled}
		}, want: "AI Studio GenerateContent 协议位置 $[0]: " + breakStalled.Error()},
	} {
		_, _, plainRead, plain := decodeBreak(observeStreamActivity(ctx, test.body()))
		_, _, keptRead, kept := decodeBreak(streamSource(ctx, test.body()))
		if plain == nil || kept == nil || plain.Error() != test.want || kept.Error() != test.want {
			t.Fatalf("%s：错误 = %v / %v，期望都是 %q", test.name, plain, kept, test.want)
		}
		if StreamInterrupted(plain) != StreamInterrupted(kept) || (plainRead == nil) != (keptRead == nil) ||
			errors.Is(plain, context.DeadlineExceeded) != errors.Is(kept, context.DeadlineExceeded) {
			t.Fatalf("%s：判定应完全相同：%v %v / %v %v", test.name, plain, plainRead, kept, keptRead)
		}
	}
}

// TestGenerateBetweenFrameErrorRegeneration 经 Client.Generate：客户端还没收到内容时帧间读错误照旧在同账号重新生成，次数与干净结束时相同，
// 说明与最终错误里是原错误；已交出内容后不重新生成，错误事件带原错误
func TestGenerateBetweenFrameErrorRegeneration(t *testing.T) {
	clean := streamResponse(regenStream("", regenTextFrame, regenStopFrame))
	for _, failure := range []error{nil, breakTypeError, breakStalled} {
		detail := "EOF"
		if failure != nil {
			detail = failure.Error()
		}
		// 两次重新生成之后成功
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
			onceErrorResponse(failure, "[["), onceErrorResponse(failure, "[["), clean,
		}}
		notes := &noteRecorder{}
		events, err := regenClient(t, "test", upstream).Generate(notes.context(context.Background()), regenRequest("test"))
		if err != nil {
			t.Fatal(err)
		}
		got := collectEvents(t, events)
		if kinds := eventKinds(got); upstream.calls() != 3 || !reflect.DeepEqual(kinds, []EventKind{EventText, EventUsage, EventFinish}) {
			t.Fatalf("%s：发送 %d 次、事件 %v，期望重新生成 2 次后正常结束", detail, upstream.calls(), kinds)
		}
		marker := "| 流中断 | 本次耗时="
		if notes.count("同账号重新生成 | 第 1/2 次 "+marker) != 1 || notes.count("同账号重新生成 | 第 2/2 次 "+marker) != 1 ||
			notes.count("错误=AI Studio GenerateContent 协议位置 $[0]: "+detail) != 2 {
			t.Fatalf("%s：重新生成说明 = %v", detail, notes.notes)
		}
		// 重新生成次数用完：最终错误为最后一次的原错误
		upstream = &regenUpstream{responses: []func() (*RPCResponse, error){onceErrorResponse(failure, "[[")}}
		notes = &noteRecorder{}
		events, err = regenClient(t, "test", upstream).Generate(notes.context(context.Background()), regenRequest("test"))
		if err != nil {
			t.Fatal(err)
		}
		got = collectEvents(t, events)
		if upstream.calls() != 3 || len(got) != 1 || got[0].Kind != EventError ||
			got[0].Err.Error() != "AI Studio GenerateContent 协议位置 $[0]: "+detail || notes.count("重新生成次数已用完（2 次）") != 1 {
			t.Fatalf("%s：发送 %d 次、事件 %v，说明 %v", detail, upstream.calls(), got, notes.notes)
		}
		if failure != nil && !errors.Is(got[0].Err, failure) {
			t.Fatalf("%s：最终错误的错误链上应有原错误", detail)
		}
		// 已交出正文之后：不重新生成，错误事件带原错误
		upstream = &regenUpstream{responses: []func() (*RPCResponse, error){onceErrorResponse(failure, "[["+regenTextFrame), clean}}
		events, err = regenClient(t, "test", upstream).Generate(context.Background(), regenRequest("test"))
		if err != nil {
			t.Fatal(err)
		}
		got = collectEvents(t, events)
		if upstream.calls() != 1 || len(got) != 2 || got[0].Kind != EventText || got[1].Kind != EventError ||
			got[1].Err.Error() != "AI Studio GenerateContent 协议位置 $[0]: "+detail {
			t.Fatalf("%s：已交出正文后发送 %d 次、事件 %v", detail, upstream.calls(), got)
		}
		if errors.Is(got[1].Err, context.DeadlineExceeded) != (failure == breakStalled) {
			t.Fatalf("%s：浏览器无回应时错误链上应带 DeadlineExceeded（对外 504），其余不带：%v", detail, got[1].Err)
		}
	}
}

// TestDecodeCompletedBreak 回答已经完整之后才读流中断按正常完成：根数组已经闭合之后读出错误；完成帧已经收到、之后在两个值之间读出错误或
// 干净结束。交出的事件（正文、用量、结束原因）与同一段流正常结束时逐项相同，原错误记在 streamBreak 里
func TestDecodeCompletedBreak(t *testing.T) {
	ctx := context.Background()
	normal, _, _, err := decodeBreak(strings.NewReader(longStream(regenTextFrame, breakFinishFrame)))
	if err != nil || len(normal) != 3 || normal[2].Kind != EventFinish || normal[1].Kind != EventUsage {
		t.Fatalf("正常结束 = %v %v", eventKinds(normal), err)
	}
	head := "[[" + regenTextFrame + "," + breakFinishFrame
	for _, test := range []struct {
		name    string
		chunks  []string
		failure error
		after   string
		path    string
	}{
		{name: "完成帧之后·两帧之间", chunks: []string{"[[" + regenTextFrame, "," + breakFinishFrame}, failure: breakTypeError, after: "完成帧之后", path: "$[0]"},
		{name: "完成帧之后·两帧之间·干净结束", chunks: []string{head}, after: "完成帧之后", path: "$[0]"},
		{name: "完成帧之后·BiDi 断开", chunks: []string{head}, failure: breakBiDiLost, after: "完成帧之后", path: "$[0]"},
		{name: "完成帧之后·浏览器无回应", chunks: []string{head}, failure: breakStalled, after: "完成帧之后", path: "$[0]"},
		{name: "完成帧之后·逗号之后", chunks: []string{head + ","}, failure: breakTypeError, after: "完成帧之后", path: "$[0][2]"},
		{name: "完成帧之后·逗号之后·干净结束", chunks: []string{head, ",\n"}, after: "完成帧之后", path: "$[0][2]"},
		{name: "完成帧之后·空帧之后", chunks: []string{head, ",[]"}, failure: breakTypeError, after: "完成帧之后", path: "$[0]"},
		{name: "field 1 结束之后", chunks: []string{head + "]"}, failure: breakTypeError, after: "完成帧之后", path: "$"},
		{name: "field 1 结束之后·干净结束", chunks: []string{head + "]"}, after: "完成帧之后", path: "$"},
		{name: "流尾之后", chunks: []string{head + "],[0]"}, failure: breakBiDiLost, after: "完成帧之后", path: "$"},
		{name: "根数组结束之后", chunks: []string{head + "]]"}, failure: breakTypeError, after: "根数组结束之后", path: "$"},
		{name: "根数组结束之后·空白", chunks: []string{head + "]]", "\n"}, failure: breakStalled, after: "根数组结束之后", path: "$"},
	} {
		events, decoder, _, err := decodeBreak(streamSource(ctx, newOnceErrorBody(test.failure, test.chunks...)))
		if err != nil {
			t.Fatalf("%s：应按正常完成，得到 %v", test.name, err)
		}
		if !reflect.DeepEqual(events, normal) {
			t.Fatalf("%s：事件 = %+v，期望与正常结束相同 %+v", test.name, events, normal)
		}
		brk := decoder.streamBreak
		cause := test.failure
		if cause == nil {
			cause = io.EOF
		}
		if brk == nil || brk.after != test.after || brk.path != test.path || !errors.Is(brk.cause, cause) || !errors.Is(brk.err, cause) {
			t.Fatalf("%s：记下的读流中断 = %+v，期望 情形=%s 位置=%s 原错误=%v", test.name, brk, test.after, test.path, cause)
		}
	}
	// 同一段流正常结束：没有读流中断
	if _, decoder, _, err := decodeBreak(streamSource(ctx, newOnceErrorBody(nil, head+"]]"))); err != nil || decoder.streamBreak != nil {
		t.Fatalf("正常结束不应记读流中断：%v %+v", err, decoder.streamBreak)
	}
}

// TestDecodeCompletedBreakNotRelaxed 不放宽的情形照旧报错：没有完成帧、流尾里明确的上游错误、JSON 语法错误、完成帧之后读到一半的帧或流尾、
// 完成帧之后又交出了正文、根数组之后有多余内容
func TestDecodeCompletedBreakNotRelaxed(t *testing.T) {
	ctx := context.Background()
	head := "[[" + regenTextFrame + "," + breakFinishFrame
	for _, test := range []struct {
		name    string
		chunks  []string
		failure error
		want    string
	}{
		{name: "没有完成帧", chunks: []string{"[[" + regenTextFrame}, failure: breakTypeError,
			want: "AI Studio GenerateContent 协议位置 $[0]: " + breakTypeError.Error()},
		{name: "没有完成帧·干净结束", chunks: []string{"[[" + regenTextFrame}, want: "AI Studio GenerateContent 协议位置 $[0]: EOF"},
		{name: "没有完成帧·根数组已闭合", chunks: []string{"[[" + regenTextFrame + "]]"}, failure: breakTypeError,
			want: "AI Studio GenerateContent 协议位置 $: " + breakTypeError.Error()},
		{name: "没有完成帧·根数组已闭合·浏览器无回应", chunks: []string{"[[" + regenTextFrame + "]]"}, failure: breakStalled,
			want: "AI Studio GenerateContent 协议位置 $: " + breakStalled.Error()},
		{name: "流尾上游错误", chunks: []string{head + `],[13,"Internal error encountered."]`}, failure: breakTypeError,
			want: "Internal error encountered."},
		{name: "流尾读到一半", chunks: []string{head + `],[13,"Inter`}, failure: breakTypeError,
			want: "AI Studio GenerateContent 协议位置 $[1]: " + breakTypeError.Error()},
		{name: "完成帧之后语法错误", chunks: []string{head + ",}"}, want: "invalid character '}'"},
		{name: "完成帧之后读到一半的帧", chunks: []string{head + `,[[[[[[null,"mo`}, failure: breakTypeError,
			want: "AI Studio GenerateContent 协议位置 $[0][2]: " + breakTypeError.Error()},
		{name: "完成帧之后读到一半的帧·干净结束", chunks: []string{head + `,[[[[[[null,"mo`},
			want: "AI Studio GenerateContent 协议位置 $[0][2]: unexpected EOF"},
		{name: "完成帧之后又有正文", chunks: []string{head + "," + regenTextFrame}, failure: breakTypeError,
			want: "AI Studio GenerateContent 协议位置 $[0]: " + breakTypeError.Error()},
		{name: "根数组之后多余内容", chunks: []string{head + "]] x"}, want: "invalid character 'x'"},
		{name: "根数组之后半个根值", chunks: []string{head + "]][1"}, failure: breakTypeError,
			want: "AI Studio GenerateContent 协议位置 $: " + breakTypeError.Error()},
	} {
		_, decoder, _, err := decodeBreak(streamSource(ctx, newOnceErrorBody(test.failure, test.chunks...)))
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%s：应照旧报错（含 %q），得到 %v", test.name, test.want, err)
		}
		if decoder.streamBreak != nil {
			t.Fatalf("%s：不应记读流中断：%+v", test.name, decoder.streamBreak)
		}
		// 与不包 stickyReadError 时的旧路径相同：文字、流中断判定与错误链上的期限都不变（根数组已闭合之后的读错误原先就是原文，
		// 浏览器无回应照旧对外 504、首字前重新生成用完后按超时换号）
		_, _, _, plain := decodeBreak(observeStreamActivity(ctx, newOnceErrorBody(test.failure, test.chunks...)))
		if strings.HasPrefix(test.name, "没有完成帧·根数组已闭合") && (plain == nil || plain.Error() != err.Error() ||
			StreamInterrupted(plain) != StreamInterrupted(err) ||
			errors.Is(plain, context.DeadlineExceeded) != errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, context.DeadlineExceeded) != errors.Is(test.failure, context.DeadlineExceeded)) {
			t.Fatalf("%s：应与旧路径相同：%v / 旧 %v", test.name, err, plain)
		}
	}
}

// breakPendingFinishFrame 为结束原因读不出（对象）、带用量的一帧：流正常结束时按 unspecified 结束（FrameDecoder.flushPendingFinish）
const breakPendingFinishFrame = `[[[null,{}]],null,[10,5,15]]`

// TestDecodeCompletedBreakPendingFinish 根数组已经闭合、只出现过读不出的结束原因时读流出错：与干净结束一样按 unspecified 结束，
// 记下读流中断；同样的帧在两帧之间读流出错时照旧报错（没有能识别的结束原因，不算完成帧）
func TestDecodeCompletedBreakPendingFinish(t *testing.T) {
	ctx := context.Background()
	stream := "[[" + regenTextFrame + "," + breakPendingFinishFrame + "]]"
	normal, _, _, err := decodeBreak(strings.NewReader(stream))
	if err != nil || len(normal) != 3 || normal[2].Kind != EventFinish || normal[2].FinishReason != "unspecified" {
		t.Fatalf("正常结束 = %v %v", eventKinds(normal), err)
	}
	events, decoder, _, err := decodeBreak(streamSource(ctx, newOnceErrorBody(breakTypeError, stream)))
	if err != nil || !reflect.DeepEqual(events, normal) || decoder.streamBreak == nil || decoder.streamBreak.after != "根数组结束之后" ||
		!errors.Is(decoder.streamBreak.cause, breakTypeError) {
		t.Fatalf("根数组已闭合：事件 = %v，读流中断 = %+v，错误 = %v", eventKinds(events), decoder.streamBreak, err)
	}
	_, decoder, _, err = decodeBreak(streamSource(ctx, newOnceErrorBody(breakTypeError, "[["+regenTextFrame+","+breakPendingFinishFrame)))
	if err == nil || err.Error() != "AI Studio GenerateContent 协议位置 $[0]: "+breakTypeError.Error() || decoder.streamBreak != nil {
		t.Fatalf("两帧之间：应照旧报错，得到 %v %+v", err, decoder.streamBreak)
	}
}

// breakCancelTimeout 为页面读流报错、取消页面里的请求时取消命令也超时（camoufoxnative protectedResponseBody 用 errors.Join 合并），
// 错误链上同样带 context.DeadlineExceeded
var breakCancelTimeout = errors.Join(breakTypeError, fmt.Errorf("BiDi script.evaluate 等待回复超时: %w", context.DeadlineExceeded))

// TestTrailingAfterCallBetweenFrameBreak 已交出函数调用、还没有完成帧时两帧之间读流出错（含 field 1、根数组的结束括号之前）：错误写原文之后
// 照旧按 stop 正常结束（与原先被改写成 EOF 时相同），TrailingError 是原错误；错误链上带期限（浏览器 60 秒没有回应、取消命令也超时）时
// 同样如此，不因此改成流内错误。帧中间与逗号之后的读流错误原先就是原文，照旧按错误链判断（带期限时以错误结束，对外 504）
func TestTrailingAfterCallBetweenFrameBreak(t *testing.T) {
	run := func(t *testing.T, failure error, chunks ...string) ([]Event, *regenUpstream) {
		t.Helper()
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
			onceErrorResponse(failure, chunks...), streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
		}}
		ctx := ContextWithRegenerationBudget(context.Background(), NewRegenerationBudget())
		request := regenRequest("test")
		request.Tools = guardTools("auto", "", false)
		events, err := guardClient(t, "test", upstream).Generate(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		return collectEvents(t, events), upstream
	}
	for _, failure := range []error{nil, breakTypeError, breakBiDiLost, breakStalled, breakCancelTimeout} {
		detail := "EOF"
		if failure != nil {
			detail = failure.Error()
		}
		for _, place := range []struct {
			path   string
			chunks []string
		}{
			{path: "$[0]", chunks: []string{"[[" + guardCallFrame}},
			{path: "$", chunks: []string{"[[" + guardCallFrame + "]"}},
		} {
			got, upstream := run(t, failure, place.chunks...)
			if len(got) != 3 || got[0].Kind != EventToolCall {
				t.Fatalf("%s @%s：事件 = %v，期望函数调用、用量、结束", detail, place.path, eventKinds(got))
			}
			finish := trailingFinish(t, got)
			trailing := finish.TrailingError
			if finish.FinishReason != "stop" || trailing == nil || trailing.Error() != "AI Studio GenerateContent 协议位置 "+place.path+": "+detail ||
				!TrailingAccountError(trailing) || upstream.calls() != 1 {
				t.Fatalf("%s @%s：结束 = %+v，发送 %d 次，期望按 stop 结束、TrailingError 为原错误", detail, place.path, finish, upstream.calls())
			}
			if failure != nil && !errors.Is(trailing, failure) {
				t.Fatalf("%s @%s：TrailingError 的错误链上应有原错误", detail, place.path)
			}
		}
	}
	// 帧中间、逗号之后：原先就是原文，带期限的照旧以错误结束（与改动之前相同）
	for _, chunks := range [][]string{{"[[" + guardCallFrame + ","}, {"[[" + guardCallFrame + `,[[[[[[null,"mo`}} {
		for _, failure := range []error{breakStalled, breakCancelTimeout} {
			got, _ := run(t, failure, chunks...)
			last := got[len(got)-1]
			if len(got) != 2 || got[0].Kind != EventToolCall || last.Kind != EventError || !errors.Is(last.Err, context.DeadlineExceeded) {
				t.Fatalf("%q %v：事件 = %v，期望照旧以带期限的错误结束", chunks, failure, eventKinds(got))
			}
		}
		got, _ := run(t, breakTypeError, chunks...)
		if finish := trailingFinish(t, got); finish.FinishReason != "stop" || !errors.Is(finish.TrailingError, breakTypeError) {
			t.Fatalf("%q：页面读流报错应照旧按 stop 结束：%+v", chunks, finish)
		}
	}
}

// TestTrailingAfterCallBetweenFramesRule trailingAfterCall 对两帧之间读流错误的判断：ctx 仍有效时不看错误链上的期限与取消；
// ctx 已结束时照旧不算；不是两帧之间的读流错误照旧按错误链判断
func TestTrailingAfterCallBetweenFramesRule(t *testing.T) {
	between := &ProtocolEvidenceError{Method: gcMethod, Path: "$[0]", Detail: breakStalled.Error(), Err: breakStalled, betweenFrames: true}
	inside := &ProtocolEvidenceError{Method: gcMethod, Path: "$[0][1]", Detail: breakStalled.Error(), Err: breakStalled}
	canceled := &ProtocolEvidenceError{Method: gcMethod, Path: "$[0]", Detail: "context canceled", Err: context.Canceled, betweenFrames: true}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, test := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{name: "两帧之间·浏览器无回应", ctx: context.Background(), err: between, want: true},
		{name: "两帧之间·取消", ctx: context.Background(), err: canceled, want: true},
		{name: "两帧之间·请求已结束", ctx: ended, err: between},
		{name: "帧中间·浏览器无回应", ctx: context.Background(), err: inside},
		{name: "原生续写被拒改换号", ctx: context.Background(), err: &PrefillRetryError{Err: between}},
	} {
		if got := trailingAfterCall(test.ctx, test.err); got != test.want {
			t.Fatalf("%s：trailingAfterCall = %v，期望 %v", test.name, got, test.want)
		}
	}
	// 解码器只在 Decoder.More 之后的结束括号处记 betweenFrames
	_, _, _, err := decodeBreak(streamSource(context.Background(), newOnceErrorBody(breakStalled, "[["+regenTextFrame)))
	var evidence *ProtocolEvidenceError
	if !errors.As(err, &evidence) || !evidence.betweenFrames {
		t.Fatalf("两帧之间应记 betweenFrames：%#v", err)
	}
	_, _, _, err = decodeBreak(streamSource(context.Background(), newOnceErrorBody(breakStalled, "[["+regenTextFrame+",")))
	if !errors.As(err, &evidence) || evidence.betweenFrames {
		t.Fatalf("逗号之后不应记 betweenFrames：%#v", err)
	}
}

// TestSettleStreamBreak 按正常完成处理时写一行 WARN（开头固定，带方法、情形、位置、续写轮次与一行的原错误摘要）；本服务自己结束了请求时
// 交回原错误、不写
func TestSettleStreamBreak(t *testing.T) {
	cause := errors.Join(errors.New("TypeError: a|b"), errors.New("BiDi 连接已断开: EOF"))
	brk := newStreamBreak(gcMethod, "完成帧之后", &ProtocolEvidenceError{Method: gcMethod, Path: "$[0]", Detail: cause.Error(), Err: cause})
	notes := &noteRecorder{}
	if err := settleStreamBreak(notes.context(context.Background()), brk, 2); err != nil {
		t.Fatal(err)
	}
	want := "回答已完整，之后读流中断，按正常完成 | 方法=GenerateContent | 情形=完成帧之后 | 位置=$[0] | 续写轮次=2 | 原错误=TypeError: a/b / BiDi 连接已断开: EOF"
	if len(notes.notes) != 1 || notes.notes[0] != want {
		t.Fatalf("WARN = %q，期望 %q", notes.notes, want)
	}
	canceled, cancel := context.WithCancel(notes.context(context.Background()))
	cancel()
	if err := settleStreamBreak(canceled, brk, 0); err != brk.err || len(notes.notes) != 1 {
		t.Fatalf("请求已结束时应交回原错误、不写说明：%v %v", err, notes.notes)
	}
	if err := settleStreamBreak(context.Background(), nil, 0); err != nil {
		t.Fatal(err)
	}
	// 挂着 streamBreakNotes（Playground 的 Generate）时先暂存：reset 丢掉，flush 才写出
	notes = &noteRecorder{}
	pending := &streamBreakNotes{}
	deferred := contextWithStreamBreakNotes(notes.context(context.Background()), pending)
	if err := settleStreamBreak(deferred, brk, 0); err != nil || len(notes.notes) != 0 || len(pending.lines) != 1 {
		t.Fatalf("应先暂存：%v %v %v", err, notes.notes, pending.lines)
	}
	pending.reset()
	pending.flush(deferred)
	if len(notes.notes) != 0 {
		t.Fatalf("reset 之后不应写出：%v", notes.notes)
	}
	_ = settleStreamBreak(deferred, brk, 2)
	pending.flush(deferred)
	pending.flush(deferred)
	if len(notes.notes) != 1 || notes.notes[0] != want {
		t.Fatalf("flush 应写出一次：%q", notes.notes)
	}
	long := streamBreakSummary(errors.New(strings.Repeat("长", streamBreakErrorLimit+10)))
	if len([]rune(long)) != streamBreakErrorLimit+1 || !strings.HasSuffix(long, "…") {
		t.Fatalf("原错误摘要应截断：%d", len([]rune(long)))
	}
}

// TestGenerateCompletedBreak 经 Client.Generate：完成帧之后读流出错时，客户端收到的事件（正文、用量、结束）与正常结束逐项相同，
// 不重新生成，写一行 WARN；还没交出内容（只有完成帧）时同样按完成处理，不再重新生成
func TestGenerateCompletedBreak(t *testing.T) {
	run := func(response func() (*RPCResponse, error)) ([]Event, *regenUpstream, *noteRecorder) {
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){response, streamResponse(regenStream("", regenTextFrame, regenStopFrame))}}
		notes := &noteRecorder{}
		events, err := regenClient(t, "test", upstream).Generate(notes.context(context.Background()), regenRequest("test"))
		if err != nil {
			t.Fatal(err)
		}
		return collectEvents(t, events), upstream, notes
	}
	for _, frames := range [][]string{{regenTextFrame, breakFinishFrame}, {breakFinishFrame}} {
		normal, _, normalNotes := run(streamResponse(longStream(frames...)))
		if len(normal) == 0 || normal[len(normal)-1].Kind != EventFinish || normalNotes.count(streamBreakNote) != 0 {
			t.Fatalf("正常结束 = %v", eventKinds(normal))
		}
		chunks := []string{"[[" + strings.Join(frames, ",")}
		for _, failure := range []error{breakTypeError, breakStalled, nil} {
			got, upstream, notes := run(onceErrorResponse(failure, chunks...))
			if !reflect.DeepEqual(got, normal) || upstream.calls() != 1 {
				t.Fatalf("%v：发送 %d 次、事件 %+v，期望与正常结束相同 %+v", failure, upstream.calls(), got, normal)
			}
			detail := "EOF"
			if failure != nil {
				detail = failure.Error()
			}
			want := streamBreakNote + " | 方法=GenerateContent | 情形=完成帧之后 | 位置=$[0] | 原错误=" + detail
			if notes.count(want) != 1 || notes.count("同账号重新生成") != 0 {
				t.Fatalf("%v：说明 = %v，期望一行 %q", failure, notes.notes, want)
			}
		}
	}
}

// TestLongOutputRoundCompletedBreak long- 模拟续写的后续轮次：这一轮的完成帧已经收到、之后读流出错时与普通请求一样按这一轮正常结束
// （按上游的结束原因 stop 结束，不按这一轮失败、max_tokens 结束），写一行带续写轮次的 WARN
func TestLongOutputRoundCompletedBreak(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	upstream := &longUpstream{
		streams: []string{longStream(longTextFrame("第一轮的正文。", false), longFinishFrame(2, "", 10, 100, 110))},
		bodies: map[int]io.ReadCloser{1: newOnceErrorBody(breakBiDiLost,
			"[["+longTextFrame("第二轮的正文。", false)+","+markerFrame, ","+longFinishFrame(1, "", 20, 30, 50))},
	}
	request := longRequest(model.ID, true)
	request.LongOutputDefaultTokens = 300
	notes := &noteRecorder{}
	summary, calls, progress := runLong(t, longClient(t, upstream, model, defaults), upstream, notes.context(context.Background()), request)
	if len(calls) != 2 || summary.text != "第一轮的正文。第二轮的正文。" || len(summary.errs) != 0 ||
		!reflect.DeepEqual(summary.finishes, []string{"stop"}) {
		t.Fatalf("调用=%d %+v，期望第二轮按上游的 stop 正常结束", len(calls), summary)
	}
	for _, item := range progress {
		if item.Stage == ContinuationFailed {
			t.Fatalf("第二轮不应按失败处理: %+v", item)
		}
	}
	want := streamBreakNote + " | 方法=GenerateContent | 情形=完成帧之后 | 位置=$[0] | 续写轮次=2 | 原错误=" + breakBiDiLost.Error()
	if notes.count(want) != 1 {
		t.Fatalf("说明 = %v，期望 %q", notes.notes, want)
	}
}

// breakInteractionEvents 为一段 Interaction 响应的事件（JSON）：正文 delta 与带用量的最终 interaction（状态 3）
func breakInteractionEvents() (string, string) {
	interaction := make([]any, 13)
	interaction[1] = 3
	interaction[12] = []any{10, nil, nil, nil, 20, nil, nil, nil, 0, 30}
	final := make([]any, 20)
	final[19] = []any{interaction}
	delta, _ := json.Marshal(interactionDeltaEvent([]any{[]any{"好的"}}))
	finalRaw, _ := json.Marshal(final)
	return string(delta), string(finalRaw)
}

// TestDecodeInteractionCompletedBreak Interaction 流：最终 interaction 已经交出、之后在两个事件之间或事件列表的结束括号之前读流出错或
// 干净结束时按正常完成（事件与正常结束相同）；最终 interaction 之前、之后又交出内容或读到一半的事件照旧报错
func TestDecodeInteractionCompletedBreak(t *testing.T) {
	ctx := context.Background()
	delta, final := breakInteractionEvents()
	decode := func(source io.Reader) ([]Event, *streamBreak, error) {
		var events []Event
		brk, err := decodeInteractionStreamBreak(source, func(event Event) error {
			events = append(events, event)
			return nil
		}, newDecodeTolerance(nil, ""), nil)
		return events, brk, err
	}
	normal, brk, err := decode(strings.NewReader("[[" + delta + "," + final + "],[0]]"))
	if err != nil || brk != nil || len(normal) != 3 {
		t.Fatalf("正常结束 = %v %v %v", eventKinds(normal), brk, err)
	}
	head := "[[" + delta + "," + final
	for _, test := range []struct {
		chunks  []string
		failure error
		path    string
	}{
		{chunks: []string{head}, failure: breakTypeError, path: "$[0]"},
		{chunks: []string{head}, path: "$[0]"},
		{chunks: []string{head + ","}, failure: breakStalled, path: "$[0][2]"},
	} {
		events, brk, err := decode(streamSource(ctx, newOnceErrorBody(test.failure, test.chunks...)))
		cause := test.failure
		if cause == nil {
			cause = io.EOF
		}
		if err != nil || !reflect.DeepEqual(events, normal) || brk == nil || brk.method != interactionMethod ||
			brk.after != "最终 interaction 之后" || brk.path != test.path || !errors.Is(brk.cause, cause) {
			t.Fatalf("%q：应按正常完成：%v %+v %v", test.chunks, eventKinds(events), brk, err)
		}
		// 对外的 DecodeInteractionStream 同样按正常结束
		if err := decodeInteractionStream(streamSource(ctx, newOnceErrorBody(test.failure, test.chunks...)), func(Event) error { return nil },
			newDecodeTolerance(nil, ""), nil); err != nil {
			t.Fatalf("%q：%v", test.chunks, err)
		}
	}
	for _, test := range []struct {
		chunks []string
		want   string
	}{
		// 两个事件之间读流出错写原错误（见 unterminatedListError；原先只写“事件列表没有正常结束”）
		{chunks: []string{"[[" + delta}, want: "协议位置 $[0]: " + breakTypeError.Error()},
		{chunks: []string{head + "," + delta}, want: "协议位置 $[0]: " + breakTypeError.Error()},
		{chunks: []string{head + `,[null,null`}, want: "协议位置 $[0][2]: " + breakTypeError.Error()},
	} {
		if _, brk, err := decode(streamSource(ctx, newOnceErrorBody(breakTypeError, test.chunks...))); err == nil || brk != nil ||
			!strings.Contains(err.Error(), test.want) || !errors.Is(err, breakTypeError) {
			t.Fatalf("%q：应照旧报错（含 %q），得到 %v %+v", test.chunks, test.want, err, brk)
		}
	}
}

// breakInteractionTransport 为 CreateInteractionStream 返回给定响应体的受保护传输
type breakInteractionTransport struct {
	body func() io.ReadCloser
}

func (transport breakInteractionTransport) DoProtected(context.Context, GenerateRequest, RPCRequest) (*RPCResponse, error) {
	return &RPCResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: transport.body()}, nil
}

// TestGenerateInteractionCompletedBreak 经 generateInteraction：最终 interaction 之后读流出错时事件与正常结束相同、没有错误事件，写一行 WARN
func TestGenerateInteractionCompletedBreak(t *testing.T) {
	delta, final := breakInteractionEvents()
	request := GenerateRequest{ID: "req-omni", Model: "omni-test", Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "随机视频"}}}}}
	entry := modelEntry{model: omniTestModel(), defaults: omniTestDefaults()}
	run := func(body func() io.ReadCloser) ([]Event, *noteRecorder) {
		client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: breakInteractionTransport{body: body}})
		if err != nil {
			t.Fatal(err)
		}
		notes := &noteRecorder{}
		events, err := client.generateInteraction(notes.context(context.Background()), request, entry)
		if err != nil {
			t.Fatal(err)
		}
		return collectEvents(t, events), notes
	}
	normal, _ := run(func() io.ReadCloser { return io.NopCloser(strings.NewReader("[[" + delta + "," + final + "],[0]]")) })
	got, notes := run(func() io.ReadCloser { return newOnceErrorBody(breakTypeError, "[["+delta+","+final) })
	if !reflect.DeepEqual(got, normal) || normal[len(normal)-1].Kind != EventFinish {
		t.Fatalf("事件 = %+v，期望与正常结束相同 %+v", got, normal)
	}
	want := streamBreakNote + " | 方法=CreateInteractionStream | 情形=最终 interaction 之后 | 位置=$[0] | 原错误=" + breakTypeError.Error()
	if notes.count(want) != 1 {
		t.Fatalf("说明 = %v，期望 %q", notes.notes, want)
	}
}

// breakBuildItem 把一段 GenerateContentResponse JSON 拼成 Build 代理流（ProxyStreamedCall）响应列表里的一项
func breakBuildItem(t *testing.T, chunk string) string {
	t.Helper()
	encoded, err := json.Marshal(chunk)
	if err != nil {
		t.Fatal(err)
	}
	return "[" + string(encoded) + "]"
}

// TestListEndBetweenElementsKeepsError Interaction 的事件列表、Build 的响应列表在两个元素之间读流出错：经 streamSource 之后写原错误、
// 错误链上是原错误、记为两帧之间（原先只写“…没有正常结束”，不带原错误）；干净结束与 JSON 语法错误照旧只写“…没有正常结束”。
// WAA_BACKEND=go 的 HTTP/2 正文（出错后一直返回同一个错误）包不包 stickyReadError 结果相同
func TestListEndBetweenElementsKeepsError(t *testing.T) {
	ctx := context.Background()
	delta, _ := breakInteractionEvents()
	item := breakBuildItem(t, `{"candidates":[{"content":{"role":"model","parts":[{"text":"first"}]}}]}`)
	for _, test := range []struct {
		method, detail, head string
		decode               func(io.Reader) error
	}{
		{method: interactionMethod, detail: "事件列表没有正常结束", head: "[[" + delta, decode: func(source io.Reader) error {
			_, err := decodeInteractionStreamBreak(source, func(Event) error { return nil }, newDecodeTolerance(nil, ""), nil)
			return err
		}},
		{method: buildProxyStreamedMethod, detail: "响应列表没有正常结束", head: "[[" + item, decode: func(source io.Reader) error {
			return DecodeBuildStream(source, &BuildStreamDecoder{}, func(Event) error { return nil })
		}},
	} {
		prefix := "AI Studio " + test.method + " 协议位置 $[0]: "
		for _, failure := range []error{breakTypeError, breakBiDiLost, breakStalled, breakCancelTimeout} {
			masked := test.decode(observeStreamActivity(ctx, newOnceErrorBody(failure, test.head)))
			if masked == nil || masked.Error() != prefix+test.detail || errors.Unwrap(masked) != nil {
				t.Fatalf("%s %v：不包 stickyReadError 时应照旧只写 %q，得到 %v", test.method, failure, test.detail, masked)
			}
			kept := test.decode(streamSource(ctx, newOnceErrorBody(failure, test.head)))
			var evidence *ProtocolEvidenceError
			if kept == nil || kept.Error() != prefix+failure.Error() || !errors.Is(kept, failure) || !errors.As(kept, &evidence) ||
				!evidence.betweenFrames {
				t.Fatalf("%s %v：应写原错误并记为两帧之间，得到 %v", test.method, failure, kept)
			}
			// 浏览器 60 秒没有回应、取消命令也超时：错误链上带 context.DeadlineExceeded（对外 504、首字前换号），原先没有
			if errors.Is(kept, context.DeadlineExceeded) != errors.Is(failure, context.DeadlineExceeded) {
				t.Fatalf("%s %v：DeadlineExceeded 应只在原错误带它时出现", test.method, failure)
			}
			for _, source := range []io.Reader{
				&repeatErrorBody{data: strings.NewReader(test.head), failure: failure},
				streamSource(ctx, &repeatErrorBody{data: strings.NewReader(test.head), failure: failure}),
			} {
				if err := test.decode(source); err == nil || err.Error() != prefix+failure.Error() || !errors.Is(err, failure) {
					t.Fatalf("%s %v：HTTP/2 正文应同样写原错误，得到 %v", test.method, failure, err)
				}
			}
		}
		for _, source := range []io.Reader{
			streamSource(ctx, newOnceErrorBody(nil, test.head)), streamSource(ctx, strings.NewReader(test.head+"}")),
		} {
			if err := test.decode(source); err == nil || err.Error() != prefix+test.detail || errors.Unwrap(err) != nil {
				t.Fatalf("%s：干净结束与语法错误应照旧只写 %q，得到 %v", test.method, test.detail, err)
			}
		}
	}
}

// TestGenerateBuildBetweenChunksBreak 经 Client.Generate 走 Build 通道：已交出正文之后两块之间浏览器无回应，错误事件带原错误
// （错误链上带期限，对外 504）；已交出函数调用时照旧按 stop 正常结束（原错误记为两帧之间，trailingAfterCall 不看错误链上的期限），
// TrailingError 是原错误
func TestGenerateBuildBetweenChunksBreak(t *testing.T) {
	text := breakBuildItem(t, `{"candidates":[{"content":{"role":"model","parts":[{"text":"first"}]}}]}`)
	call := breakBuildItem(t, `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"Kei_Workflow","args":{"task":"go"}}}]}}]}`)
	want := "AI Studio ProxyStreamedCall 协议位置 $[0]: " + breakStalled.Error()
	run := func(item string) []Event {
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){onceErrorResponse(breakStalled, "[["+item)}}
		ctx := ContextWithRegenerationBudget(context.Background(), NewRegenerationBudget())
		ctx = ContextWithAccountLease(ctx, &AccountLease{channel: ChannelBuild, account: &Account{ID: "alice@example.com"}})
		request := regenRequest("test")
		request.Tools = guardTools("auto", "", false)
		events, err := guardClient(t, "test", upstream).Generate(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		if upstream.calls() != 1 {
			t.Fatalf("已交出事件后不应重新生成，发送 %d 次", upstream.calls())
		}
		return collectEvents(t, events)
	}
	got := run(text)
	if last := got[len(got)-1]; got[0].Kind != EventText || last.Kind != EventError || last.Err.Error() != want ||
		!errors.Is(last.Err, context.DeadlineExceeded) {
		t.Fatalf("已交出正文：事件 = %+v，期望以原错误结束", got)
	}
	got = run(call)
	if last := got[len(got)-1]; got[0].Kind != EventToolCall || last.Kind != EventFinish || last.FinishReason != "stop" ||
		last.TrailingError == nil || last.TrailingError.Error() != want || !errors.Is(last.TrailingError, context.DeadlineExceeded) {
		t.Fatalf("已交出函数调用：事件 = %+v，期望按 stop 结束、TrailingError 为原错误", got)
	}
}

// TestGenerateInteractionBetweenEventsBreak 经 generateInteraction：两个事件之间浏览器无回应，已交出正文时错误事件带原错误；还没交出内容时
// 直接返回原错误（错误链上带期限：对外 504，app 层按超时换号；原先只写“事件列表没有正常结束”、对外 500、不换号）
func TestGenerateInteractionBetweenEventsBreak(t *testing.T) {
	delta, _ := breakInteractionEvents()
	request := GenerateRequest{ID: "req-omni", Model: "omni-test", Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "随机视频"}}}}}
	entry := modelEntry{model: omniTestModel(), defaults: omniTestDefaults()}
	want := "AI Studio CreateInteractionStream 协议位置 $[0]: " + breakStalled.Error()
	generate := func(chunk string) (<-chan Event, error) {
		client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: breakInteractionTransport{body: func() io.ReadCloser {
			return newOnceErrorBody(breakStalled, chunk)
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return client.generateInteraction(context.Background(), request, entry)
	}
	events, err := generate("[[" + delta)
	if err != nil {
		t.Fatal(err)
	}
	got := collectEvents(t, events)
	if last := got[len(got)-1]; got[0].Kind != EventText || last.Kind != EventError || last.Err.Error() != want ||
		!errors.Is(last.Err, context.DeadlineExceeded) {
		t.Fatalf("已交出正文：事件 = %+v，期望以原错误结束", got)
	}
	if _, err := generate("[["); err == nil || err.Error() != want || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("还没交出内容：错误 = %v，期望 %q", err, want)
	}
}

// TestGenerateCompletedBreakNoteFinalAttempt 回答已完整之后读流中断的 WARN 只为最后交出的那次尝试写：因可重新生成的结束原因同账号重新生成、
// 被放弃的那次不写，最后那次同样读流中断的照写一行
func TestGenerateCompletedBreakNoteFinalAttempt(t *testing.T) {
	malformed := onceErrorResponse(breakTypeError, "[["+regenMalformedFrame)
	for _, test := range []struct {
		name  string
		final func() (*RPCResponse, error)
		lines int
	}{
		{name: "最后一次正常结束", final: streamResponse(regenStream("", regenTextFrame, regenStopFrame))},
		{name: "最后一次同样读流中断", final: onceErrorResponse(breakBiDiLost, "[["+regenTextFrame+","+breakFinishFrame), lines: 1},
	} {
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){malformed, test.final}}
		notes := &noteRecorder{}
		ctx := variantContext(ContextWithRegenerationBudget(notes.context(context.Background()), NewRegenerationBudget()))
		events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
		if err != nil {
			t.Fatal(err)
		}
		got := collectEvents(t, events)
		if last := got[len(got)-1]; upstream.calls() != 2 || last.Kind != EventFinish || last.FinishReason != "stop" {
			t.Fatalf("%s：发送 %d 次、事件 %v，期望重新生成 1 次后正常结束", test.name, upstream.calls(), eventKinds(got))
		}
		if notes.count("结束原因=malformed_function_call") != 1 || notes.count(streamBreakNote) != test.lines ||
			notes.count("原错误="+breakTypeError.Error()) != 0 || notes.count("原错误="+breakBiDiLost.Error()) != test.lines {
			t.Fatalf("%s：说明 = %v，被放弃的那次不应写 WARN", test.name, notes.notes)
		}
	}
}

// TestToolGuardCompletedBreak 必须调用工具而上游只回复文字、完成帧之后读流中断：与干净结束一样按工具约束加强要求重新生成，仍没调用时以
// 工具约束错误结束（对外 502；原先按“流中断”原样重发 2 次、最后报 $[0]: EOF，对外 500），各次都不写“按正常完成”的 WARN
func TestToolGuardCompletedBreak(t *testing.T) {
	attempt := onceErrorResponse(breakTypeError, "[["+guardTextFrame+","+breakFinishFrame)
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){attempt, attempt, attempt}}
	notes := &noteRecorder{}
	ctx := ContextWithRegenerationBudget(notes.context(context.Background()), NewRegenerationBudget())
	events, err := guardClient(t, "test", upstream).Generate(ctx, guardRequest(t, guardTools("required", guardFunction, false)))
	if err != nil {
		t.Fatal(err)
	}
	got := collectEvents(t, events)
	if violation := guardContractError(got); upstream.calls() != 2 || violation == nil || violation.Kind != ToolContractMissingCall ||
		guardHasText(got, "plain answer") {
		t.Fatalf("发送 %d 次、事件 %+v，期望加强要求重新生成 1 次后以工具约束错误结束", upstream.calls(), got)
	}
	if notes.count(streamBreakNote) != 0 || notes.count("工具约束未满足") != 2 {
		t.Fatalf("说明 = %v，不应写按正常完成的 WARN", notes.notes)
	}
}

// TestLongOutputCompletedBreakStopSequence long- 续写第一轮回答已完整之后读流中断、第二轮命中停止序列：请求按 stop_sequence 正常结束，
// 第一轮的 WARN 照写（命中停止序列同样是正常完成）
func TestLongOutputCompletedBreakStopSequence(t *testing.T) {
	model, defaults := longPlainModel("plain-test")
	upstream := &longUpstream{
		streams: []string{"", longStream(longTextFrame("第二轮停在这里之后", false), longFinishFrame(1, "", 20, 30, 50))},
		bodies: map[int]io.ReadCloser{0: newOnceErrorBody(breakTypeError,
			"[["+longTextFrame("第一轮的正文。", false), ","+longFinishFrame(2, "", 10, 100, 110))},
	}
	request := longRequest(model.ID, true)
	request.LongOutputDefaultTokens = 300
	request.Config.StopSequences = []string{"停在这里"}
	notes := &noteRecorder{}
	summary, calls, _ := runLong(t, longClient(t, upstream, model, defaults), upstream, notes.context(context.Background()), request)
	if len(calls) != 2 || !reflect.DeepEqual(summary.finishes, []string{"stop_sequence"}) || len(summary.errs) != 0 {
		t.Fatalf("调用=%d %+v，期望第二轮命中停止序列正常结束", len(calls), summary)
	}
	want := streamBreakNote + " | 方法=GenerateContent | 情形=完成帧之后 | 位置=$[0] | 续写轮次=1 | 原错误=" + breakTypeError.Error()
	if notes.count(want) != 1 {
		t.Fatalf("说明 = %v，期望 %q", notes.notes, want)
	}
}
