package aistudio

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// 抗截断第 5 步 at5（正文开始后上游静默，docs/anti-truncation.md 3.13、3.6.8 与第 5 节第 5 步）的 aistudio 测试：生成服务按静默结束某一轮（这一轮登记的
// Interrupt 传 RoundDeadlineError{Stage: quiet}）之后的判定——断点续写、触发码与中断记录的原因为 quiet、同一类断流连续 2 次就停；包裹的 full- 连续第 2 次
// 降级为不包裹再续写 1 轮（新增不到 64 字节也不被“同一位置反复断”拦下，降级后再静默才停，不计入包裹暂停记忆）。Playground 与 Build 流式各跑一遍
// （Build 单次调用的每一轮整段生成完才一次返回、生成期间没有任何上游字节：续写进度带 Unary，生成服务不按静默结束这些轮次，见 TestQuietUnaryProgress）。
// 另测 full- 扣住缓冲里第一个可见正文才通知静默起点（FirstEventClock.MarkHeldContent）。
// 计时本身在 app 包测（app/quiet_test.go）

// quietRound 为一次发送的上游响应：quiet 为写出 chunks 之后上游一直不再有字节（不收尾），读完之后测试调用这一轮登记的结束函数（按静默结束这一轮）
type quietRound struct {
	parityRound
	quiet bool
}

// quietBody 交出 data 之后阻塞到被关闭；data 读完时（只一次）在另一个协程里调用 onDrained
type quietBody struct {
	data      *strings.Reader
	onDrained func()
	closed    chan struct{}
	drainOnce sync.Once
	closeOnce sync.Once
}

func (body *quietBody) Read(buffer []byte) (int, error) {
	if body.data.Len() > 0 {
		return body.data.Read(buffer)
	}
	body.drainOnce.Do(func() { go body.onDrained() })
	<-body.closed
	return 0, io.ErrClosedPipe
}

func (body *quietBody) Close() error {
	body.closeOnce.Do(func() { close(body.closed) })
	return nil
}

// quietUpstream 按调用顺序返回 rounds（按收到的方法渲染成 Playground 或 Build 流式的响应，模拟听话的模型写结束标记），记下各轮登记的结束函数
// （第一轮为 ContinuationFirstRound，第 N 轮为第 N-1 轮结束、决定发下一轮时）
type quietUpstream struct {
	mu         sync.Mutex
	rounds     []quietRound
	calls      []parityCall
	interrupts map[int]func(error)
}

func (upstream *quietUpstream) observe(item ContinuationProgress) {
	index := -1
	switch {
	case item.Stage == ContinuationFirstRound:
		index = 0
	case item.Stage == ContinuationRoundEnd && item.Next:
		index = item.Round
	}
	if index < 0 || item.Interrupt == nil {
		return
	}
	upstream.mu.Lock()
	upstream.interrupts[index] = item.Interrupt
	upstream.mu.Unlock()
}

// quiet 按静默结束第 index 次发送的这一轮
func (upstream *quietUpstream) quiet(index int) {
	upstream.mu.Lock()
	interrupt := upstream.interrupts[index]
	upstream.mu.Unlock()
	if interrupt != nil {
		interrupt(&RoundDeadlineError{Stage: RoundDeadlineQuiet, Reason: "本服务正文开始后上游静默 90s 到期"})
	}
}

func (upstream *quietUpstream) DoProtected(_ context.Context, request GenerateRequest, rpc RPCRequest) (*RPCResponse, error) {
	upstream.mu.Lock()
	call := parityCall{request: request, method: rpc.Method, raw: string(rpc.Body)}
	if rpc.Method != "GenerateContent" {
		var wire []any
		if err := json.Unmarshal(rpc.Body, &wire); err != nil {
			upstream.mu.Unlock()
			return nil, err
		}
		body, _ := wire[1].(string)
		if err := json.Unmarshal([]byte(body), &call.build); err != nil {
			upstream.mu.Unlock()
			return nil, err
		}
	}
	index := len(upstream.calls)
	upstream.calls = append(upstream.calls, call)
	upstream.mu.Unlock()
	if index >= len(upstream.rounds) {
		return nil, fmt.Errorf("测试上游没有第 %d 次的响应", index+1)
	}
	round := upstream.rounds[index]
	if round.fail != nil {
		return nil, round.fail
	}
	render := round.parityRound
	if strings.Contains(string(rpc.Body), "Completion marker:") {
		render = render.obeyed()
	}
	if round.quiet {
		render.end = "eof"
	}
	var body io.ReadCloser
	if rpc.Method == "GenerateContent" {
		body = render.playground()
	} else {
		body = render.buildStream()
	}
	if round.quiet {
		data, _ := io.ReadAll(body)
		body = &quietBody{data: strings.NewReader(string(data)), closed: make(chan struct{}), onDrained: func() { upstream.quiet(index) }}
	}
	return &RPCResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: body}, nil
}

func (upstream *quietUpstream) snapshot() []parityCall {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	return slices.Clone(upstream.calls)
}

// quietRun 在 channel（playground 或 build）上发送 long- 请求（modify 调整请求，例如改成 full-），返回事件、上游收到的请求、进度、日志与中断记录
func quietRun(t *testing.T, channel string, rounds []quietRound, modify func(*GenerateRequest)) (parityRunResult, string) {
	t.Helper()
	upstream := &quietUpstream{rounds: rounds, interrupts: make(map[int]func(error))}
	model, defaults := parityModel(channel, false)
	client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
	if err != nil {
		t.Fatal(err)
	}
	client.catalogs[longTestAccount] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: defaults}}}
	request := longRequest(model.ID, true)
	request.LongOutputDefaultTokens = 8192
	if modify != nil {
		modify(&request)
	}
	notes, infos := &noteRecorder{}, &infoRecorder{}
	ctx := variantContext(ContextWithRegenerationBudget(infos.context(notes.context(context.Background())), NewRegenerationBudget()))
	ctx, record, _ := recordContext(ctx, "long")
	if channel != "playground" {
		ctx = ContextWithAccountLease(ctx, &AccountLease{channel: ChannelBuild, account: &Account{ID: longTestAccount}})
	}
	var mu sync.Mutex
	var progress []ContinuationProgress
	ctx = ContextWithContinuationObserver(ctx, func(item ContinuationProgress) {
		mu.Lock()
		progress = append(progress, item)
		mu.Unlock()
		upstream.observe(item)
	})
	events, err := client.Generate(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	got := longCollect(t, events)
	calls := upstream.snapshot()
	for _, call := range calls {
		if want := map[string]string{"playground": "GenerateContent", "build": buildProxyStreamedMethod}[channel]; call.method != want {
			t.Fatalf("%s：发送方法 %s，期望 %s", channel, call.method, want)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	return parityRunResult{events: got, calls: calls, progress: slices.Clone(progress), notes: notes, infos: infos, client: client}, record.String()
}

// quietChannels 为跑静默判定的两个通道（Build 单次调用的各轮整段生成完才一次返回、生成期间没有任何上游字节，生成服务不按静默结束它的轮次，
// 见 TestQuietUnaryProgress）
var quietChannels = []string{"playground", "build"}

// TestQuietRescueBreak 正文开始后上游静默结束这一轮（判定表第 13 行）：断点续写（补用户消息、续写提示），触发码 quiet、中断记录原因 quiet，救回时
// recovered:quiet；连续第 2 次静默按“同一类断流连续 2 次就停”体面结束（max_tokens + interrupted，same_cause），已写内容保留；中间隔着别的断流时不算连续
func TestQuietRescueBreak(t *testing.T) {
	stop := pFinish("STOP")
	for _, channel := range quietChannels {
		t.Run("静默一次后救回/"+channel, func(t *testing.T) {
			result, record := quietRun(t, channel, []quietRound{
				{parityRound: parityRound{chunks: []parityChunk{pText("第一段，")}}, quiet: true},
				{parityRound: parityRound{chunks: []parityChunk{pText("接着写完。"), stop}}},
			}, nil)
			summary, finish, outcome := summarizeLong(result.events), rescueFinish(result.events), rescueResult(result.progress)
			if len(result.calls) != 2 || summary.text != "第一段，接着写完。" || finish.FinishReason != "stop" || outcome.Recovery != "recovered:quiet" || len(summary.errs) != 0 {
				t.Fatalf("发送 %d 次，汇总 %+v，结束 %+v，结果 %+v", len(result.calls), summary, finish, outcome)
			}
			ends := roundEnds(result.progress)
			if len(ends) != 2 || ends[0].Trigger != "quiet" || ends[0].Mode != ContinuationRescueBreak || ends[0].Prefill != ContinuationPrefillPrompt ||
				ends[0].RoundFinish != "正文开始后上游静默" {
				t.Fatalf("第 1 轮结束 = %+v", ends)
			}
			contents := result.calls[1].request.Contents
			if len(contents) != 3 || contents[1].Parts[0].Text != "第一段，" || contents[2].Parts[0].Text != markedContinuationPrompt {
				t.Fatalf("断点续写的历史 = %+v", contents)
			}
			if !strings.HasPrefix(record, "1.f=quiet,d,") {
				t.Fatalf("中断记录 = %q，期望第一段原因 quiet", record)
			}
		})
		t.Run("连续第 2 次就停/"+channel, func(t *testing.T) {
			result, record := quietRun(t, channel, []quietRound{
				{parityRound: parityRound{chunks: []parityChunk{pText("第一段，")}}, quiet: true},
				{parityRound: parityRound{chunks: []parityChunk{pText("第二段，")}}, quiet: true},
			}, nil)
			summary, finish, outcome := summarizeLong(result.events), rescueFinish(result.events), rescueResult(result.progress)
			if len(result.calls) != 2 || summary.text != "第一段，第二段，" || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
				outcome.Recovery != "partial:quiet,quiet;same_cause" || !strings.Contains(outcome.Stop, "同因重复：正文开始后上游静默 连续 2 次") {
				t.Fatalf("发送 %d 次，汇总 %+v，结束 %+v，结果 %+v", len(result.calls), summary, finish, outcome)
			}
			if !strings.HasPrefix(record, "1.f=quiet,d,") || !strings.Contains(record, ";2.r=quiet,d,") {
				t.Fatalf("中断记录 = %q", record)
			}
		})
		t.Run("中间隔着别的断流/"+channel, func(t *testing.T) {
			result, _ := quietRun(t, channel, []quietRound{
				{parityRound: parityRound{chunks: []parityChunk{pText("第一段，")}}, quiet: true},
				{parityRound: parityRound{chunks: []parityChunk{pText("第二段写了更多的字，足够长，不会被当成同一位置反复断的一轮，再多写几个字。")}, end: "reset"}},
				{parityRound: parityRound{chunks: []parityChunk{pText("第三段，")}}, quiet: true},
				{parityRound: parityRound{chunks: []parityChunk{pText("写完。"), stop}}},
			}, nil)
			if outcome := rescueResult(result.progress); len(result.calls) != 4 || outcome.Recovery != "recovered:quiet,interrupted,quiet" {
				t.Fatalf("发送 %d 次，结果 %+v", len(result.calls), outcome)
			}
		})
	}
}

// TestQuietWrapDegrade 包裹的 full-：第 1 次静默照 3.4 断点续写（仍包裹，回执续接、被切断的指令）；连续第 2 次（这一轮只新增了不到 64 字节）不按
// “同一位置反复断”“同一类断流连续 2 次”停，降级为不包裹再续写 1 轮：降级轮去掉 final 声明（Build 上同时去掉 ANY + ["final"]）、合并成纯文本模型轮、
// 加结束标记、用续写提示（ContinuationPrompt），方式记断点续写、接续方式补用户消息，写一行“工具包裹 | 降级：包裹轮因上游静默被判断流连续第 2 次”，
// recovery 带 wrap_degraded（不带 one_chunk），不计入包裹暂停记忆；降级轮的接缝与 W8 第 2 次的降级轮相同（不另起一段，段间分隔只用于“发一段就停”）。
// 降级轮写完时救回；降级轮再静默就按同一类断流连续 2 次停。救援轮数用完时护栏照常优先（不降级）
func TestQuietWrapDegrade(t *testing.T) {
	stop := pFinish("STOP")
	full := func(request *GenerateRequest) { request.LongOutput, request.FullOutput = false, true }
	for _, channel := range quietChannels {
		for _, test := range []struct {
			name             string
			third            quietRound
			text, finish     string
			recovery, reason string
		}{
			{name: "降级后写完", third: quietRound{parityRound: parityRound{chunks: []parityChunk{pText("接着写完。"), stop}}},
				text: "一。\n\n二接着写完。", finish: "stop", recovery: "recovered:quiet,quiet;wrap_degraded"},
			{name: "降级后再静默就停", third: quietRound{parityRound: parityRound{chunks: []parityChunk{pText("三")}}, quiet: true},
				text: "一。\n\n二三", finish: "max_tokens", recovery: "partial:quiet,quiet,quiet;wrap_degraded,same_cause", reason: ProviderReasonInterrupted},
		} {
			t.Run(test.name+"/"+channel, func(t *testing.T) {
				result, _ := quietRun(t, channel, []quietRound{
					{parityRound: parityRound{chunks: []parityChunk{pFinal("一。", true)}}, quiet: true},
					{parityRound: parityRound{chunks: []parityChunk{pFinal("二", true)}}, quiet: true},
					test.third,
				}, full)
				checkWrapRun(t, channel, result)
				summary, finish, outcome := summarizeLong(result.events), rescueFinish(result.events), rescueResult(result.progress)
				if len(result.calls) != 3 || summary.text != test.text || finish.FinishReason != test.finish || finish.ProviderReason != test.reason ||
					outcome.Recovery != test.recovery || len(summary.errs) != 0 {
					t.Fatalf("发送 %d 次，汇总 %q，结束 %+v，结果 %+v", len(result.calls), summary.text, finish, outcome)
				}
				second := result.calls[1].request
				if receipts := wrapReceipts(t, second.Contents[len(second.Contents)-1]); !hasFinal(second) || receipts[len(receipts)-1] != receiptWith(wrapInstructionCut) {
					t.Fatalf("第 1 次静默后仍包裹、回执为被切断: %v", receipts)
				}
				degraded := result.calls[2].request
				contents := degraded.Contents
				if hasFinal(degraded) || degraded.wrap != nil || !degraded.endMarker || degraded.toolHint != "" || len(contents) != 3 ||
					contents[1].Role != RoleAssistant || len(contents[1].Parts) != 1 || contents[1].Parts[0].FunctionCall != nil ||
					contents[1].Parts[0].Text != "一。\n\n二" || contents[2].Parts[0].Text != markedContinuationPrompt {
					t.Fatalf("降级轮应去掉 final、合并成纯文本模型轮、加结束标记与续写提示: %+v", degraded)
				}
				ends := roundEnds(result.progress)
				if len(ends) < 2 || ends[1].Trigger != "quiet" || ends[1].Mode != ContinuationRescueBreak || ends[1].Prefill != ContinuationPrefillPrompt {
					t.Fatalf("降级轮的方式应记断点续写、补用户消息: %+v", ends)
				}
				if result.notes.count(wrapDegradedNote+wrapDegradeQuiet) != 1 || result.notes.count(wrapDegradedNote) != 1 {
					t.Fatalf("应写一行静默降级: %v", result.wrapLogs())
				}
				own, other := parityPauseKeys(channel)
				if streak, _ := pauseStreak(&result.client.wrapPause, own); streak != 0 {
					t.Fatalf("静默降级不计入包裹暂停记忆: %d", streak)
				}
				if streak, _ := pauseStreak(&result.client.wrapPause, other); streak != 0 {
					t.Fatalf("另一个通道的键不受影响: %d", streak)
				}
			})
		}
		t.Run("非静默断流连续 2 次不降级/"+channel, func(t *testing.T) {
			// 只有静默断流连续第 2 次（与 W8 第 2 次）降级：包裹轮连续两次连接重置照“同一类断流连续 2 次就停”体面结束，不降级、不再发降级轮（3.6.8、3.14.2）
			result, _ := quietRun(t, channel, []quietRound{
				{parityRound: parityRound{chunks: []parityChunk{pFinal("一。", true)}, end: "reset"}},
				{parityRound: parityRound{chunks: []parityChunk{pFinal("二", true)}, end: "reset"}},
				{parityRound: parityRound{chunks: []parityChunk{pText("不应再发。"), stop}}},
			}, full)
			finish, outcome := rescueFinish(result.events), rescueResult(result.progress)
			if len(result.calls) != 2 || finish.FinishReason != "max_tokens" || outcome.Recovery != "partial:interrupted,interrupted;same_cause" ||
				result.notes.count(wrapDegradedNote) != 0 || !strings.Contains(outcome.Stop, "同因重复：流中断（连接重置） 连续 2 次") {
				t.Fatalf("发送 %d 次，结束 %+v，结果 %+v，日志 %v", len(result.calls), finish, outcome, result.wrapLogs())
			}
		})
		t.Run("护栏照常优先/"+channel, func(t *testing.T) {
			// 救援轮数配成 1：第 1 次静默用掉，连续第 2 次时救援轮数已用完，不降级、不写降级，按 3.16 体面结束
			result, _ := quietRun(t, channel, []quietRound{
				{parityRound: parityRound{chunks: []parityChunk{pFinal("一。", true)}}, quiet: true},
				{parityRound: parityRound{chunks: []parityChunk{pFinal("二", true)}}, quiet: true},
			}, func(request *GenerateRequest) {
				full(request)
				request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 1}
			})
			finish, outcome := rescueFinish(result.events), rescueResult(result.progress)
			if len(result.calls) != 2 || finish.FinishReason != "max_tokens" || outcome.Recovery != "partial:quiet,quiet" || result.notes.count(wrapDegradedNote) != 0 ||
				!strings.Contains(outcome.Stop, "救援轮数已用完（1）") {
				t.Fatalf("发送 %d 次，结束 %+v，结果 %+v，日志 %v", len(result.calls), finish, outcome, result.wrapLogs())
			}
		})
	}
}

// TestQuietUnaryProgress 续写进度如实告诉生成服务各轮是不是单次调用（ContinuationProgress.Unary，第一轮开始解码与每一轮结束时）：Build 单次调用整段
// 生成完才一次返回、生成期间没有任何上游字节，生成服务据此不按正文开始后上游静默判断；Playground 与 Build 流式为假
func TestQuietUnaryProgress(t *testing.T) {
	for _, channel := range parityChannels {
		t.Run(channel, func(t *testing.T) {
			result := parityRun(t, channel, []parityRound{
				{chunks: []parityChunk{pText("第一段，"), pFinish("OTHER")}},
				{chunks: []parityChunk{pText("写完。"), pFinish("STOP")}},
			}, false, false, nil)
			if len(result.calls) != 2 {
				t.Fatalf("发送 %d 次，期望两轮", len(result.calls))
			}
			want := channel == "build-unary"
			first, ends := 0, 0
			for _, item := range result.progress {
				switch item.Stage {
				case ContinuationFirstRound:
					first++
				case ContinuationRoundEnd:
					ends++
				default:
					continue
				}
				if item.Unary != want {
					t.Fatalf("%v 的 Unary = %v，期望 %v", item.Stage, item.Unary, want)
				}
			}
			if first != 1 || ends != 2 {
				t.Fatalf("第一轮 %d 次、轮结束 %d 次", first, ends)
			}
		})
	}
}

// quietClock 为记录调用顺序的首事件计时（pause、content）
type quietClock struct {
	mu    sync.Mutex
	order []string
}

func (clock *quietClock) FirstEventWindow() time.Duration { return 0 }

func (clock *quietClock) RestartFirstEvent() bool { return true }

func (clock *quietClock) PauseFirstEvent() { clock.note("pause") }

func (clock *quietClock) MarkHeldContent() { clock.note("content") }

func (clock *quietClock) note(call string) {
	clock.mu.Lock()
	clock.order = append(clock.order, call)
	clock.mu.Unlock()
}

func (clock *quietClock) calls() []string {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	return slices.Clone(clock.order)
}

// TestFullHoldMarksHeldContent full- 扣住时第一个可见正文放进扣住缓冲才通知静默起点（MarkHeldContent），每次 Generate 只通知一次、在扣住开始（PauseFirstEvent）
// 之后：思考不算（先扣住思考时只暂停首事件计时）；包裹时为第一个有效 final 还原出的正文；带客户端函数时函数调用也算；救援轮的正文不再通知。只扣住了思考、
// 建不出续写计划（不能断点续写）、long- 请求（不扣住）都不通知
func TestFullHoldMarksHeldContent(t *testing.T) {
	model, defaults := rescueModel()
	wrapped, wrapDefaults := wrapModel()
	thought := longTextFrame("想一想", true)
	for _, test := range []struct {
		name     string
		model    Model
		defaults GenerationDefaults
		streams  []string
		gate     string
		request  func(string) GenerateRequest
		want     []string
	}{
		{name: "正文", model: model, defaults: defaults, request: fullRequest,
			streams: []string{longStream(thought, longTextFrame("一段，", false), longTextFrame("二段，", false)), longStream(longTextFrame("救援轮写完。", false), wrapStop)},
			want:    []string{"pause", "content"}},
		{name: "包裹的第一个有效 final", model: wrapped, defaults: wrapDefaults, request: wrapRequest,
			streams: []string{longStream(thought, wrapFinalFrame("一。", true), wrapFinalFrame("二。", false), wrapStop)},
			want:    []string{"pause", "content"}},
		{name: "客户端函数调用", model: wrapped, defaults: wrapDefaults, request: func(id string) GenerateRequest {
			request := fullRequest(id)
			request.Tools.Functions = []FunctionDeclaration{{Name: "lookup", Description: "查找"}}
			return request
		}, streams: []string{longStream(thought, longToolFrame("lookup"), wrapStop)}, want: []string{"pause", "content"}},
		{name: "只扣住了思考", model: model, defaults: defaults, request: fullRequest, gate: "[[" + thought, want: []string{"pause"}},
		{name: "建不出续写计划", model: model, defaults: defaults, request: func(id string) GenerateRequest {
			request := fullRequest(id)
			request.Config.ResponseModalities = []ResponseModality{ResponseModalityText, "IMAGE"}
			return request
		}, streams: []string{longStream(longTextFrame("一段。", false), wrapStop)}, want: []string{"pause"}},
		{name: "long- 不扣住", model: model, defaults: defaults, request: rescueRequest,
			streams: []string{longStream(longTextFrame("一段。", false), wrapStop)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longUpstream{streams: test.streams}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.gate != "" {
				gate := newGateBody(test.gate)
				upstream.streams, upstream.bodies = []string{""}, map[int]io.ReadCloser{0: gate}
				go func() {
					<-gate.drained
					cancel()
				}()
			}
			clock := &quietClock{}
			events, err := longClient(t, upstream, test.model, test.defaults).Generate(ContextWithFirstEventClock(ctx, clock), test.request(test.model.ID))
			if err != nil {
				t.Fatal(err)
			}
			longCollect(t, events)
			if calls := clock.calls(); !slices.Equal(calls, test.want) {
				t.Fatalf("首事件计时的调用 = %v，期望 %v", calls, test.want)
			}
		})
	}
}
