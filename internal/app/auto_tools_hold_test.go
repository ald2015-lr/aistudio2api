package app

import (
	"context"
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
