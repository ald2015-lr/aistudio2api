package app

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 自动打开内置工具的观察器扣住思考时 app 层的说法（docs/auto-tools.md 7.2）：首事件等待与交出时的进度日志、扣住期间到期的错误文本不写“等待工具调用”，
// off 时与原来相同。假上游，不联网

// TestAutoToolsHolding 只有 AUTO_BUILTIN_TOOLS 不是 off、不是 full-、工具约束不要求必须调用时，扣住才可能来自自动打开内置工具的观察器
func TestAutoToolsHolding(t *testing.T) {
	auto := &aistudio.AutoToolsOptions{Early: true}
	for _, test := range []struct {
		name    string
		request aistudio.GenerateRequest
		want    bool
	}{
		{"off", aistudio.GenerateRequest{}, false},
		{"early", aistudio.GenerateRequest{AutoTools: auto}, true},
		{"fallback", aistudio.GenerateRequest{AutoTools: &aistudio.AutoToolsOptions{}}, true},
		{"full-", aistudio.GenerateRequest{AutoTools: auto, FullOutput: true}, false},
		{"必须调用", aistudio.GenerateRequest{AutoTools: auto, Tools: aistudio.Tools{ToolConfig: aistudio.ToolConfig{Mode: "required"}}}, false},
	} {
		if got := autoToolsHolding(test.request); got != test.want {
			t.Errorf("%s：autoToolsHolding = %v，期望 %v", test.name, got, test.want)
		}
	}
}

// TestAutoToolsHoldDeadlineText 扣住期间到期的错误文本：自动打开内置工具扣住思考时写“自动打开内置工具扣住思考”，不写“等待工具调用”；空闲与总时长上限
// 各一，空闲那条经 generateContext 实际到期（setAutoToolsHold 记下的标记带进到期原因）
func TestAutoToolsHoldDeadlineText(t *testing.T) {
	total := &serviceDeadlineError{held: true, auto: true, limit: time.Second}
	if got := total.Error(); got != "本服务总时长上限 1s 到期（自动打开内置工具扣住思考）: context deadline exceeded" {
		t.Fatalf("总时长上限：%q", got)
	}
	synctest.Test(t, func(t *testing.T) {
		const start, limit = 100 * time.Millisecond, 10 * time.Second
		gc := newGenerateContext(context.Background(), time.Now(), start, limit)
		defer gc.cancel()
		gc.setAutoToolsHold(true)
		if !gc.holdUpstream((&heldActivity{}).quiet) {
			t.Fatal("首事件前应能扣住")
		}
		awaitDone(t, gc, start+deadlineSlack, "扣住期间空闲")
		cut, ok := gc.startDeadlineError(context.Canceled, "扣住上游事件")
		if !ok || cut.Error() != "本服务扣住期间空闲期限 100ms 到期（自动打开内置工具扣住思考，上游没有动静）: context deadline exceeded" {
			t.Fatalf("空闲到期：%v %v", ok, cut)
		}
	})
}

// autoHoldRuntimeService 返回目录带三种内置工具能力的生成服务（首事件超时关闭）
func autoHoldRuntimeService(t *testing.T, upstream *longRuntimeUpstream) *trackedService {
	t.Helper()
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	row := catalogTestRow(testRuntimeModel, 0.7)
	row[6] = 8192
	row[64] = []int{1, 9, 10, 12, 13}
	data, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, row)))
	if err != nil {
		t.Fatal(err)
	}
	accounts := []string{"alice@example.com", "bob@example.com"}
	for _, account := range accounts {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	}
	service, _ := firstEventTestService(t, client, 0, accounts...)
	return service
}

// progressMessages 返回请求进度日志里以 prefix 开头的行
func progressMessages(service *trackedService, prefix string) []string {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	var lines []string
	for _, entry := range service.requests.logs {
		if entry.Event == "request.progress" && strings.HasPrefix(entry.Message, prefix) {
			lines = append(lines, entry.Level+" "+entry.Message)
		}
	}
	return lines
}

// TestAutoToolsHoldWaitLog 非流式、提示“hi”（不兜底），上游先给思考、正文与 stop 在首事件等待的提示时间（15s）之后才到：自动打开内置工具扣住思考时写
// “自动打开内置工具：思考先扣住…”与“自动打开内置工具：扣住的上游事件已交出”（不写“等待工具调用”、“扣住的上游事件已交出”原文，也不按上游首事件慢写
// WARN）；off 时思考立即交出，不写任何扣住的说法。客户端收到的内容两边相同
func TestAutoToolsHoldWaitLog(t *testing.T) {
	run := func(t *testing.T, auto *aistudio.AutoToolsOptions) (*trackedService, string) {
		reader, writer := io.Pipe()
		upstream := &longRuntimeUpstream{literal: true, streams: []string{""}, bodies: map[int]func() io.ReadCloser{0: func() io.ReadCloser { return reader }}}
		go func() {
			_, _ = writer.Write([]byte(`[[` + autoGoldenThought + `,`))
			time.Sleep(streamStallThreshold + time.Second)
			_, _ = writer.Write([]byte(autoGoldenText + `,` + autoGoldenStop + `]]`))
			_ = writer.Close()
		}()
		service := autoHoldRuntimeService(t, upstream)
		states := watchRequestStates(t, service)
		gc := newGenerateContext(service.lifecycle, time.Now(), time.Minute, time.Hour)
		request := deadlineRequest("req-auto-hold")
		request.AutoTools = auto
		result := runDeadlineRequest(t, service, states, request, gc)
		if result.err != nil {
			t.Fatalf("err = %v", result.err)
		}
		var got []string
		for _, event := range result.events {
			if event.Kind == aistudio.EventReasoning || event.Kind == aistudio.EventText {
				got = append(got, string(event.Kind)+"="+event.Text)
			}
		}
		return service, strings.Join(got, ";")
	}
	synctest.Test(t, func(t *testing.T) {
		early, earlyEvents := run(t, &aistudio.AutoToolsOptions{Early: true})
		if lines := progressMessages(early, autoToolsHoldNote+" | 已等待="); len(lines) != 1 || !strings.HasPrefix(lines[0], "INFO ") {
			t.Fatalf("early 应写扣住等待的说明：%q", serviceLogMessages(early.requests))
		}
		if lines := progressMessages(early, autoToolsHoldReleasedNote+" | 等待="); len(lines) != 1 || !strings.Contains(lines[0], "| 事件=reasoning |") {
			t.Fatalf("early 应写扣住交出的说明：%q", serviceLogMessages(early.requests))
		}
		if progressLogged(early, "等待工具调用") || progressLogged(early, "上游首事件等待") || len(progressMessages(early, "扣住的上游事件已交出")) != 0 {
			t.Fatalf("early 不应写工具约束的说法：%q", serviceLogMessages(early.requests))
		}
		off, offEvents := run(t, nil)
		if progressLogged(off, "自动打开内置工具") || progressLogged(off, "扣住") {
			t.Fatalf("off 不应写扣住的说法：%q", serviceLogMessages(off.requests))
		}
		if earlyEvents != offEvents || earlyEvents != "reasoning=先想一想;text=好的，这是回答。" {
			t.Fatalf("客户端内容：early %q，off %q", earlyEvents, offEvents)
		}
	})
}

// TestAutoToolsHoldIdleDeadline 非流式、提示“hi”，上游给了思考之后再没有动静：自动打开内置工具扣住思考期间按 REQUEST_TIMEOUT（5 秒）扣住期间空闲到期，
// 最终错误文本写“自动打开内置工具扣住思考，上游没有动静”（generateForModel 开头按 autoToolsHolding 设下的标记），不写“等待工具调用”，客户端收不到思考
func TestAutoToolsHoldIdleDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		body := &closeNotifyingBody{PipeReader: reader, closed: make(chan struct{})}
		upstream := &longRuntimeUpstream{literal: true, streams: []string{""}, bodies: map[int]func() io.ReadCloser{0: func() io.ReadCloser { return body }}}
		// 写入协程在响应体关闭（期限到期后生成服务关闭它）或 30s 后退出：气泡的主协程退出后假时钟不再前进，不能留下还在睡的协程
		fed := make(chan struct{})
		go func() {
			defer close(fed)
			_, _ = writer.Write([]byte(`[[` + autoGoldenThought + `,`))
			select {
			case <-body.closed:
			case <-time.After(30 * time.Second):
			}
			_ = writer.Close()
		}()
		defer func() { <-fed }()
		service := autoHoldRuntimeService(t, upstream)
		states := watchRequestStates(t, service)
		gc := newGenerateContext(service.lifecycle, time.Now(), 5*time.Second, time.Hour)
		request := deadlineRequest("req-auto-hold-idle")
		request.AutoTools = &aistudio.AutoToolsOptions{Early: true}
		result := runDeadlineRequest(t, service, states, request, gc)
		assertServiceDeadline(t, result.err, "本服务扣住期间空闲期限 5s 到期（自动打开内置工具扣住思考，上游没有动静）")
		for _, event := range result.events {
			if event.Kind == aistudio.EventReasoning {
				t.Fatalf("扣住期间到期不应交出思考：%+v", result.events)
			}
		}
	})
}

// TestAutoToolsLongFirstRoundHeldStall long- 第一轮上游只给了一段思考就停住（再没有任何字节）：off 时思考已交出，首事件后空闲期限只结束第一轮、
// 断点续写救回；fallback 与 early 下观察器扣住思考（非流式一律扣，流式提示“最新新闻”命中 4.8），扣住期间空闲期限到期时同样只结束第一轮（不再按
// “扣住期间空闲”结束整个请求、对外 504），续写循环的钩子以错误结束、没有兜底信号，先把扣住的思考放出，之后断点续写，客户端收到的思考与正文、
// 发送次数、最终状态都与 off 相同（docs/auto-tools.md 5.3“不兜底时与原来的差别只有交给 app 层的时刻”，第 13 节合并后整体复查第 0、5 条）
func TestAutoToolsLongFirstRoundHeldStall(t *testing.T) {
	run := func(t *testing.T, auto *aistudio.AutoToolsOptions, stream bool) (deadlineResult, *longRuntimeUpstream, *trackedService) {
		upstream := &longRuntimeUpstream{
			streams: []string{"", longFrames("接着写完。", 1, [3]int64{40, 20, 60})},
			bodies:  map[int]func() io.ReadCloser{0: stallingBody(`[[` + autoGoldenThought + `,`)},
		}
		service := autoHoldRuntimeService(t, upstream)
		service.setLongOutput(true, 300)
		states := watchRequestStates(t, service)
		gc := newGenerateContext(service.lifecycle, time.Now(), 300*time.Millisecond, 10*time.Second)
		request := deadlineRequest("req-auto-long-held-stall")
		limit := int64(8192)
		request.Config.MaxOutputTokens = &limit
		request.LongOutput = true
		request.Stream = stream
		request.AutoTools = auto
		request.Contents = []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "最新新闻"}}}}
		return runDeadlineRequest(t, service, states, request, gc), upstream, service
	}
	visible := func(result deadlineResult) string {
		var got []string
		for _, event := range result.events {
			if event.Kind == aistudio.EventReasoning || event.Kind == aistudio.EventText {
				got = append(got, string(event.Kind)+"="+event.Text)
			}
		}
		return strings.Join(got, ";")
	}
	for _, stream := range []bool{false, true} {
		var want string
		for _, mode := range []string{"off", "fallback", "early"} {
			name := mode + map[bool]string{false: " 非流式", true: " 流式"}[stream]
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var auto *aistudio.AutoToolsOptions
					switch mode {
					case "fallback":
						auto = &aistudio.AutoToolsOptions{}
					case "early":
						auto = &aistudio.AutoToolsOptions{Early: true}
					}
					result, upstream, service := run(t, auto, stream)
					if result.err != nil || result.state != "completed" {
						t.Fatalf("err=%v state=%s，期望断点续写救回（%q）", result.err, result.state, serviceLogMessages(service.requests))
					}
					if sends := len(upstream.accounts()); sends != 2 {
						t.Fatalf("上游发送 %d 次，期望 2 次（第一轮 + 断点续写）", sends)
					}
					if !progressLogged(service, "第 1 轮结束 | 方式=断点续写") {
						t.Fatalf("应写第一轮断点续写：%q", serviceLogMessages(service.requests))
					}
					if progressLogged(service, "扣住期间空闲期限") && !progressLogged(service, "断点续写") {
						t.Fatalf("不应按扣住期间空闲结束整个请求：%q", serviceLogMessages(service.requests))
					}
					got := visible(result)
					if !strings.Contains(got, "reasoning=先想一想") || !strings.HasSuffix(got, "text=接着写完。") {
						t.Fatalf("客户端内容 %q，期望先交出扣住的思考、再交出续写的正文", got)
					}
					if mode == "off" {
						want = got
					} else if got != want {
						t.Fatalf("客户端内容 %q，期望与 off 相同（%q）", got, want)
					}
					if mode == "off" && progressLogged(service, "自动打开内置工具") {
						t.Fatalf("off 不应写自动打开内置工具的说法：%q", serviceLogMessages(service.requests))
					}
				})
			})
		}
	}
}

// TestAutoToolsHeldFirstRoundDeadline generateContext 单元：首事件前扣住上游事件期间、登记了第一轮结束函数时，期限到期（空闲与总时长上限各一）的处理：
// 自动打开内置工具的观察器扣住（setAutoToolsHold）与 full- 一样只结束第一轮（RoundDeadlineError，请求不结束），并登记 heldRoundCause（生成服务什么都
// 没交出、把结束原样交回时 expireHeldRound 按原规则 504）；工具约束扣住（两者都不是）照原规则结束整个请求
func TestAutoToolsHeldFirstRoundDeadline(t *testing.T) {
	for _, test := range []struct {
		name       string
		auto, full bool
		total      bool
		wantRound  bool
		wantCause  bool
		wantStage  aistudio.RoundDeadlineStage
	}{
		{name: "自动工具 空闲", auto: true, wantRound: true, wantCause: true, wantStage: aistudio.RoundDeadlineIdle},
		{name: "自动工具 总时长上限", auto: true, total: true, wantRound: true, wantCause: true, wantStage: aistudio.RoundDeadlineTotal},
		{name: "full- 空闲", full: true, wantRound: true, wantCause: true, wantStage: aistudio.RoundDeadlineIdle},
		{name: "工具约束 空闲", wantRound: false},
		{name: "工具约束 总时长上限", total: true, wantRound: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const start, limit = 100 * time.Millisecond, time.Second
				gc := newGenerateContext(context.Background(), time.Now(), start, limit)
				defer gc.cancel()
				gc.setAutoToolsHold(test.auto)
				gc.setFullOutput(test.full)
				rounds := make(chan error, 1)
				gc.beginFirstRound(func(err error) { rounds <- err })
				quiet := (&heldActivity{}).quiet
				if test.total {
					// 上游一直有活动（空闲期限不到），只有总时长上限
					quiet = func(time.Time, time.Time) time.Duration { return 0 }
				}
				if !gc.holdUpstream(quiet) {
					t.Fatal("首事件前应能扣住")
				}
				// 只等到第一次到期之后一点（只结束这一轮之后空闲计时重新起算，再过一个期限才按原规则结束整个请求）
				wait := start + 10*time.Millisecond
				if test.total {
					wait = limit + 10*time.Millisecond
				}
				time.Sleep(wait)
				synctest.Wait()
				var got error
				select {
				case got = <-rounds:
				default:
				}
				if !test.wantRound {
					if gc.Err() == nil || got != nil {
						t.Fatalf("工具约束扣住应按原规则结束整个请求：err=%v round=%v", gc.Err(), got)
					}
					return
				}
				var deadline *aistudio.RoundDeadlineError
				if gc.Err() != nil || !errors.As(got, &deadline) || deadline.Stage != test.wantStage {
					t.Fatalf("应只结束第一轮（阶段 %s）：err=%v round=%v", test.wantStage, gc.Err(), got)
				}
				if expired := gc.expireHeldRound(); expired != test.wantCause {
					t.Fatalf("expireHeldRound = %v，期望 %v", expired, test.wantCause)
				}
			})
		})
	}
}

// TestAutoToolsLongRegenerationHeldStall long- 非流式，第一次发送思考 + 10 + call:google_search（兜底打开搜索重新生成），重新生成的那次发送在任何事件
// 之前停住：扣住期间空闲期限到期只结束第一轮，但什么都没交出，生成服务把结束原样交回，app 层按原规则以本服务期限结束整个请求（对外 504，不是 502，
// 与改动前相同；客户端收不到第一次发送的思考）
func TestAutoToolsLongRegenerationHeldStall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &longRuntimeUpstream{
			literal: true,
			streams: []string{autoGoldenStream(autoGoldenThought, autoGoldenSearch10), ""},
			bodies:  map[int]func() io.ReadCloser{1: stallingBody(``)},
		}
		service := autoHoldRuntimeService(t, upstream)
		service.setLongOutput(true, 300)
		states := watchRequestStates(t, service)
		gc := newGenerateContext(service.lifecycle, time.Now(), 300*time.Millisecond, 10*time.Second)
		request := deadlineRequest("req-auto-long-regen-stall")
		limit := int64(8192)
		request.Config.MaxOutputTokens = &limit
		request.LongOutput = true
		request.AutoTools = &aistudio.AutoToolsOptions{Early: true}
		result := runDeadlineRequest(t, service, states, request, gc)
		assertServiceDeadline(t, result.err, "本服务扣住期间空闲期限 300ms 到期（自动打开内置工具扣住思考，上游没有动静）")
		if sends := len(upstream.accounts()); sends != 2 {
			t.Fatalf("上游发送 %d 次，期望 2 次（第一次 + 兜底重新生成）", sends)
		}
		for _, event := range result.events {
			if event.Kind == aistudio.EventReasoning {
				t.Fatalf("不应交出被放弃的那次发送的思考：%+v", result.events)
			}
		}
	})
}
