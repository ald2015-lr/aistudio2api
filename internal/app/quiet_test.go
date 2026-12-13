package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 抗截断第 5 步 at5（正文开始后上游静默，docs/anti-truncation.md 3.13、3.6.8 与第 5 节第 5 步）在生成服务这一侧的测试：静默按上游活动计（有字节而
// 没有正文事件不算），从本请求第一个可见正文起算（long- 在 forwardEvents 里从第一个正文事件，full- 扣住期间从生成服务通知扣住缓冲里有了第一个可见
// 正文起），到期只结束这一轮、断点续写，写一行 WARN；只有思考时仍按 REQUEST_TIMEOUT；普通请求不计时。都在 synctest 气泡里按假时钟走，阈值调成
// 200ms（不靠真实 90 秒），用时按假时钟逐毫秒断言

// quietTestLimit 为测试里的静默阈值，quietTestIdle 为首事件后空闲期限（REQUEST_TIMEOUT）：阈值短于空闲期限时才另查静默
const (
	quietTestLimit = 200 * time.Millisecond
	quietTestIdle  = time.Second
)

// quietLogLine 为第 round 轮因测试阈值的静默被结束时写的 WARN
func quietLogLine(round int) string {
	return fmt.Sprintf("自动续写 | 第 %d 轮正文开始后上游静默 0.2s，结束这一轮改为断点续写", round)
}

// quietThoughtFrame 为只带一段思考的流帧（不带结束）
const quietThoughtFrame = `[[[[[[null,"想一想",null,null,null,null,null,null,null,null,null,null,true]],"model"]]]]`

// quietRequest 返回 long- 或 full- 请求（客户端上限 8192，“只救援”计划）
func quietRequest(id string, full bool) aistudio.GenerateRequest {
	request := deadlineRequest(id)
	limit := int64(8192)
	request.Config.MaxOutputTokens = &limit
	request.LongOutput, request.FullOutput = !full, full
	return request
}

// quietContext 返回静默阈值为 quietTestLimit 的请求上下文（空闲期限 quietTestIdle，总时长上限 total）
func quietContext(service *trackedService, total time.Duration) *generateContext {
	gc := newGenerateContext(service.lifecycle, time.Now(), quietTestIdle, total)
	gc.setQuietLimit(quietTestLimit)
	return gc
}

// progressLevelCount 返回级别为 level、包含 text 的请求进度条数
func progressLevelCount(service *trackedService, level, text string) int {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	count := 0
	for _, entry := range service.requests.logs {
		if entry.Event == "request.progress" && entry.Level == level && strings.Contains(entry.Message, text) {
			count++
		}
	}
	return count
}

// TestQuietRoundEndsAndContinues 正文开始后上游静默超过阈值（Playground）：long- 与 full-（扣住缓冲里有了第一个可见正文之后，不等 REQUEST_TIMEOUT）都只
// 结束这一轮、同一账号断点续写，请求正常完成，用时正好是静默阈值；写一行静默的 WARN（第 1 轮、秒数照实际阈值），最终结果的原因是“正文开始后上游静默”，
// 不按整个请求的期限截断。请求结束之后再过几个阈值不会再写静默、不会再发送（计时器已停）
func TestQuietRoundEndsAndContinues(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &longRuntimeUpstream{
					streams: []string{"", longFrames("接着写完。", 1, [3]int64{40, 20, 60})},
					bodies:  map[int]func() io.ReadCloser{0: stallingBody(`[[` + longTextOnlyFrame("第一轮写出的一段") + `,`)},
				}
				service := rescueRuntimeService(t, upstream)
				states := watchRequestStates(t, service)
				gc := quietContext(service, 10*time.Second)
				result := runDeadlineRequest(t, service, states, quietRequest("req-quiet", full), gc)
				outcome := summarizeLongRound(result)
				if result.err != nil || result.state != "completed" || outcome.text != "第一轮写出的一段接着写完。" || outcome.finish != "stop" || outcome.usages != 1 {
					t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
				}
				if elapsed := result.endedAt.Sub(result.startedAt); elapsed != quietTestLimit {
					t.Fatalf("用时 %s，期望静默满阈值 %s 就结束这一轮（不等空闲期限 %s）", elapsed, quietTestLimit, quietTestIdle)
				}
				if accounts := upstream.accounts(); len(accounts) != 2 || accounts[0] != accounts[1] {
					t.Fatalf("各轮账号 = %v，期望同一账号断点续写", accounts)
				}
				if progressLevelCount(service, "WARN", quietLogLine(1)) != 1 ||
					progressCount(service, "抗截断 | 已救回 | 轮数=2 | 原因=正文开始后上游静默 | 最终结束原因=stop") != 1 ||
					progressCount(service, "中断记录 | 第 1 次 | 阶段=首轮 | 原因=正文开始后上游静默 | 已交出=是") != 1 ||
					progressLogged(service, "本服务期限截断") {
					t.Fatalf("进度日志: %v", serviceLogMessages(service.requests))
				}
				time.Sleep(5 * quietTestLimit)
				if progressCount(service, "正文开始后上游静默 0.2s") != 1 || len(upstream.accounts()) != 2 {
					t.Fatalf("请求结束后不应再按静默结束或发送: %v", serviceLogMessages(service.requests))
				}
			})
		})
	}
}

// TestQuietRescueRound 救援轮同样按静默判断（本请求已有正文，之后各轮都查；full- 扣住期间新一轮登记时重设计时）：第一轮断流、第二轮（救援轮）写出
// 一段后上游停住，静默满阈值只结束第二轮，第三轮写完；静默的 WARN 写第 2 轮，用时正好是一个阈值（第一、三轮在同一假时刻完成）
func TestQuietRescueRound(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &longRuntimeUpstream{
					streams: []string{`[[` + longTextOnlyFrame("第一轮写到一半，") + `]]`, "", longFrames("接着写完。", 1, [3]int64{40, 20, 60})},
					bodies:  map[int]func() io.ReadCloser{1: stallingBody(`[[` + longTextOnlyFrame("第二轮写出的一段") + `,`)},
				}
				service := rescueRuntimeService(t, upstream)
				states := watchRequestStates(t, service)
				gc := quietContext(service, 10*time.Second)
				result := runDeadlineRequest(t, service, states, quietRequest("req-quiet-rescue", full), gc)
				outcome := summarizeLongRound(result)
				if result.err != nil || result.state != "completed" || outcome.text != "第一轮写到一半，第二轮写出的一段接着写完。" || outcome.finish != "stop" {
					t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
				}
				if elapsed := result.endedAt.Sub(result.startedAt); elapsed != quietTestLimit {
					t.Fatalf("用时 %s，期望救援轮静默满阈值 %s 就结束这一轮", elapsed, quietTestLimit)
				}
				if len(upstream.accounts()) != 3 || progressLevelCount(service, "WARN", quietLogLine(2)) != 1 || progressLogged(service, quietLogLine(1)) ||
					progressCount(service, "抗截断 | 已救回 | 轮数=3 | 原因=流中断（流结束前没有完成帧）,正文开始后上游静默") != 1 {
					t.Fatalf("上游 %d 次: %v", len(upstream.accounts()), serviceLogMessages(service.requests))
				}
			})
		})
	}
}

// quietFinalFrame 为只带一个 final 调用（content、more）的 Playground 流帧（工具包裹，参数为 google.protobuf.Struct 的线格式）
func quietFinalFrame(content string, more bool) string {
	quoted, _ := json.Marshal(content)
	return fmt.Sprintf(`[[[[[[null,null,null,null,null,null,null,null,null,null,["final",[[["content",[null,null,%s]],["more",[null,null,null,%t]]]]]]],"model"]]]]`,
		quoted, more)
}

// delayedStallingBody 返回先写出 first、等 delay 再写出 second、之后一直不再有数据的响应体（关闭时读取结束；写入协程在关闭后退出）
func delayedStallingBody(first, second string, delay time.Duration) func() io.ReadCloser {
	return func() io.ReadCloser {
		reader, writer := io.Pipe()
		body := &closeNotifyingBody{PipeReader: reader, closed: make(chan struct{})}
		go func() {
			if _, err := writer.Write([]byte(first)); err != nil {
				return
			}
			select {
			case <-body.closed:
				return
			case <-time.After(delay):
			}
			_, _ = writer.Write([]byte(second))
		}()
		return body
	}
}

// TestQuietWrapEndToEnd 包裹的 full-（Playground，目录有 function_declarations 能力）：思考之后 300ms（超过静默阈值、不到空闲期限，期间没有任何字节）才到
// 第一个有效 final——静默从它起算（只有思考时不算），再静默满阈值才结束第一轮；回执续接的第二轮又只写了一小段就静默：降级为不包裹再续写 1 轮
// （不被“同一位置反复断”拦下），降级轮写完。用时正好 300ms + 两个阈值；两轮各一行静默的 WARN，一行静默降级
func TestQuietWrapEndToEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &longRuntimeUpstream{
			streams: []string{"", "", longFrames("接着写完。", 1, [3]int64{40, 20, 60})},
			bodies: map[int]func() io.ReadCloser{
				0: delayedStallingBody(`[[`+quietThoughtFrame+`,`, quietFinalFrame("一。", true)+`,`, 300*time.Millisecond),
				1: stallingBody(`[[` + quietFinalFrame("二", true) + `,`),
			},
		}
		service := buildRuntimeServiceWith(t, upstream, false, []int{1, 10})
		states := watchRequestStates(t, service)
		gc := quietContext(service, 10*time.Second)
		result := runDeadlineRequest(t, service, states, quietRequest("req-quiet-wrap", true), gc)
		outcome := summarizeLongRound(result)
		if result.err != nil || result.state != "completed" || outcome.text != "一。\n\n二接着写完。" || outcome.finish != "stop" || outcome.usages != 1 {
			t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
		}
		if elapsed := result.endedAt.Sub(result.startedAt); elapsed != 300*time.Millisecond+2*quietTestLimit {
			t.Fatalf("用时 %s，期望第一个有效 final 起算静默：300ms + 两个阈值", elapsed)
		}
		sent := upstream.sentBodies()
		if len(sent) != 3 || !strings.Contains(sent[0], `"final"`) || !strings.Contains(sent[1], `"final"`) || strings.Contains(sent[2], `"final"`) {
			t.Fatalf("前两轮应包裹、第三轮（降级轮）不再声明 final: %d 次", len(sent))
		}
		if progressLevelCount(service, "WARN", quietLogLine(1)) != 1 || progressLevelCount(service, "WARN", quietLogLine(2)) != 1 ||
			progressLevelCount(service, "WARN", "工具包裹 | 降级：包裹轮因上游静默被判断流连续第 2 次") != 1 ||
			progressCount(service, "抗截断 | 已救回 | 轮数=3 | 原因=正文开始后上游静默,正文开始后上游静默") != 1 {
			t.Fatalf("进度日志: %v", serviceLogMessages(service.requests))
		}
	})
}

// TestQuietBuildRoundEndsAndContinues 与上一个相同，号池只开 Build（Build 流式代理调用：上游活动同样按响应体实际到达的字节计）：long- 与 full- 都在
// 静默满阈值时只结束这一轮、在 Build 上断点续写
func TestQuietBuildRoundEndsAndContinues(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &longRuntimeUpstream{
					streams: []string{"", buildStreamOf([]string{"接着写完。\n[[END]]"}, "STOP", "", false)},
					bodies:  map[int]func() io.ReadCloser{0: stallingBody(buildStreamOf([]string{"第一轮写出的一段"}, "", "", true))},
				}
				service := buildProtocolService(t, upstream, false)
				states := watchRequestStates(t, service)
				gc := quietContext(service, 10*time.Second)
				result := runDeadlineRequest(t, service, states, quietRequest("req-quiet-build", full), gc)
				outcome := summarizeLongRound(result)
				if result.err != nil || result.state != "completed" || outcome.text != "第一轮写出的一段接着写完。" || outcome.finish != "stop" {
					t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
				}
				if elapsed := result.endedAt.Sub(result.startedAt); elapsed != quietTestLimit {
					t.Fatalf("用时 %s，期望静默满阈值 %s 就结束这一轮", elapsed, quietTestLimit)
				}
				sent := upstream.sentBodies()
				if len(sent) != 2 || !strings.Contains(sent[0], ":streamGenerateContent") || !strings.Contains(sent[1], ":streamGenerateContent") {
					t.Fatalf("应经 Build 发送两轮: %d", len(sent))
				}
				if progressLevelCount(service, "WARN", quietLogLine(1)) != 1 ||
					progressCount(service, "抗截断 | 已救回 | 轮数=2 | 原因=正文开始后上游静默") != 1 {
					t.Fatalf("进度日志: %v", serviceLogMessages(service.requests))
				}
			})
		})
	}
}

// lateBody 返回等 delay 才写出 content 并结束的响应体（期间没有任何字节；关闭时写入协程退出）
func lateBody(content string, delay time.Duration) func() io.ReadCloser {
	return func() io.ReadCloser {
		reader, writer := io.Pipe()
		body := &closeNotifyingBody{PipeReader: reader, closed: make(chan struct{})}
		go func() {
			select {
			case <-body.closed:
				return
			case <-time.After(delay):
			}
			_, _ = writer.Write([]byte(content))
			_ = writer.Close()
		}()
		return body
	}
}

// TestQuietBuildUnaryRoundsExempt Build 单次调用（只限付费权益的模型）的各轮整段生成完才一次返回、生成期间没有任何上游字节，不按正文开始后上游静默
// 判断：第一轮交出正文后断流，救援轮上游生成 300ms（超过静默阈值、不到空闲期限）才返回——不论等在响应头还是响应体，long- 与 full- 都写完（stop），
// 不写静默；救援轮生成超过空闲期限时仍按 REQUEST_TIMEOUT 只结束这一轮（与第 5 步之前相同）
func TestQuietBuildUnaryRoundsExempt(t *testing.T) {
	const late = 300 * time.Millisecond
	done := buildUnaryOf([]string{"救援轮接着写完。\n[[END]]"}, "STOP")
	for _, full := range []bool{false, true} {
		for _, test := range []struct {
			name     string
			delay    time.Duration
			inBody   bool
			text     string
			finish   string
			duration time.Duration
		}{
			{name: "等在响应头", delay: late, text: "第一轮写到一半，救援轮接着写完。", finish: "stop", duration: late},
			{name: "等在响应体", delay: late, inBody: true, text: "第一轮写到一半，救援轮接着写完。", finish: "stop", duration: late},
			{name: "超过空闲期限", delay: 3 * quietTestIdle, inBody: true, text: "第一轮写到一半，", finish: "max_tokens", duration: quietTestIdle},
		} {
			t.Run(fmt.Sprintf("%s/full=%v", test.name, full), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					upstream := &longRuntimeUpstream{streams: []string{buildUnaryOf([]string{"第一轮写到一半，"}, ""), done, done}}
					if test.inBody {
						upstream.bodies = map[int]func() io.ReadCloser{1: lateBody(done, test.delay)}
					} else {
						upstream.delays = map[int]time.Duration{1: test.delay}
					}
					service := buildProtocolService(t, upstream, true)
					states := watchRequestStates(t, service)
					gc := quietContext(service, 10*time.Second)
					result := runDeadlineRequest(t, service, states, quietRequest("req-quiet-unary", full), gc)
					outcome := summarizeLongRound(result)
					if result.err != nil || result.state != "completed" || outcome.text != test.text || outcome.finish != test.finish {
						t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
					}
					if elapsed := result.endedAt.Sub(result.startedAt); elapsed != test.duration {
						t.Fatalf("用时 %s，期望 %s（单次调用不按静默阈值 %s 结束这一轮）", elapsed, test.duration, quietTestLimit)
					}
					sent := upstream.sentBodies()
					if len(sent) != 2 || !strings.Contains(sent[0], ":generateContent") || !strings.Contains(sent[1], ":generateContent") {
						t.Fatalf("应经 Build 单次调用发送两轮: %d", len(sent))
					}
					if progressLogged(service, "正文开始后上游静默") {
						t.Fatalf("单次调用的轮次不应按静默结束: %v", serviceLogMessages(service.requests))
					}
				})
			})
		}
	}
}

// TestQuietTwiceLong long-（边写边发，forwardEvents 计静默）连续两轮都在正文开始后静默：第 1 轮按静默结束之后重新计时，第 2 轮同样在一个阈值后结束
// （不等空闲期限），之后按“同一类断流连续 2 次就停”体面结束，不发第 3 轮
func TestQuietTwiceLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &longRuntimeUpstream{
			streams: []string{"", "", longFrames("不应再发。", 1, [3]int64{40, 20, 60})},
			bodies: map[int]func() io.ReadCloser{
				0: stallingBody(`[[` + longTextOnlyFrame("第一轮写出的一段") + `,`),
				1: stallingBody(`[[` + longTextOnlyFrame("第二轮写出的又一段") + `,`),
			},
		}
		service := rescueRuntimeService(t, upstream)
		states := watchRequestStates(t, service)
		gc := quietContext(service, 10*time.Second)
		result := runDeadlineRequest(t, service, states, quietRequest("req-quiet-twice", false), gc)
		outcome := summarizeLongRound(result)
		if result.err != nil || result.state != "completed" || outcome.text != "第一轮写出的一段第二轮写出的又一段" || outcome.finish != "max_tokens" {
			t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
		}
		if elapsed := result.endedAt.Sub(result.startedAt); elapsed != 2*quietTestLimit {
			t.Fatalf("用时 %s，期望两轮各静默满一个阈值 %s", elapsed, 2*quietTestLimit)
		}
		if len(upstream.accounts()) != 2 || progressLevelCount(service, "WARN", quietLogLine(1)) != 1 || progressLevelCount(service, "WARN", quietLogLine(2)) != 1 ||
			!progressLogged(service, "同因重复：正文开始后上游静默 连续 2 次") || progressLogged(service, "本服务首事件后空闲期限到期") {
			t.Fatalf("上游 %d 次: %v", len(upstream.accounts()), serviceLogMessages(service.requests))
		}
	})
}

// TestQuietLongFunctionCall 带客户端函数的 long-（边写边发）：函数调用也算正文开始，之后上游停住，在一个阈值时结束这一轮（不等空闲期限）；这一轮有函数
// 调用，不再续写，交出调用后按 stop 结束（判定表第 18 行）
func TestQuietLongFunctionCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		call := `[[[[[[null,null,null,null,null,null,null,null,null,null,["lookup",[[["q",[null,null,"x"]]]]]]],"model"]]]]`
		upstream := &longRuntimeUpstream{
			streams: []string{"", longFrames("不应再发。", 1, [3]int64{40, 20, 60})},
			bodies:  map[int]func() io.ReadCloser{0: stallingBody(`[[` + quietThoughtFrame + `,` + call + `,`)},
		}
		service := buildRuntimeServiceWith(t, upstream, false, []int{1, 10})
		states := watchRequestStates(t, service)
		gc := quietContext(service, 10*time.Second)
		request := quietRequest("req-quiet-long-call", false)
		request.Tools.Functions = []aistudio.FunctionDeclaration{{Name: "lookup", Description: "查找"}}
		result := runDeadlineRequest(t, service, states, request, gc)
		tools := 0
		finish := ""
		for _, event := range result.events {
			switch event.Kind {
			case aistudio.EventToolCall:
				tools++
			case aistudio.EventFinish:
				finish = event.FinishReason
			}
		}
		if result.err != nil || tools != 1 || finish != "stop" {
			t.Fatalf("err=%v 调用=%d 结束=%q: %v", result.err, tools, finish, serviceLogMessages(service.requests))
		}
		if elapsed := result.endedAt.Sub(result.startedAt); elapsed != quietTestLimit {
			t.Fatalf("用时 %s，期望函数调用算正文开始、静默满阈值 %s 就结束这一轮", elapsed, quietTestLimit)
		}
		if calls := upstream.accounts(); len(calls) != 1 || progressLevelCount(service, "WARN", quietLogLine(1)) != 1 {
			t.Fatalf("上游 %d 次: %v", len(calls), serviceLogMessages(service.requests))
		}
	})
}

// TestQuietActivityWithoutContent 有上游活动（每 50ms 一个空白字节）但没有新的正文事件时不判断流：long- 与 full- 都一直等到这一轮的总时长上限
// （2s，远超静默阈值与空闲期限）才结束这一轮、保留内容按 max_tokens 结束，不写静默、不发第二轮
func TestQuietActivityWithoutContent(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const total = 2 * time.Second
				upstream := &longRuntimeUpstream{
					streams: []string{"", longFrames("不应再发。", 1, [3]int64{40, 20, 60})},
					bodies:  map[int]func() io.ReadCloser{0: tricklingBody(`[[`+longTextOnlyFrame("第一轮写出的一段")+`,`, 50*time.Millisecond)},
				}
				service := rescueRuntimeService(t, upstream)
				states := watchRequestStates(t, service)
				gc := quietContext(service, total)
				result := runDeadlineRequest(t, service, states, quietRequest("req-quiet-active", full), gc)
				outcome := summarizeLongRound(result)
				if result.err != nil || result.state != "completed" || outcome.text != "第一轮写出的一段" || outcome.finish != "max_tokens" {
					t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
				}
				if elapsed := result.endedAt.Sub(result.startedAt); elapsed != total {
					t.Fatalf("用时 %s，期望上游一直有字节时等到总时长上限 %s", elapsed, total)
				}
				if calls := upstream.accounts(); len(calls) != 1 || progressLogged(service, "正文开始后上游静默") {
					t.Fatalf("有上游活动时不应按静默断流：上游 %d 次: %v", len(calls), serviceLogMessages(service.requests))
				}
				time.Sleep(5 * quietTestLimit)
				if progressLogged(service, "正文开始后上游静默") {
					t.Fatalf("总时长上限结束之后不应再按静默结束: %v", serviceLogMessages(service.requests))
				}
			})
		})
	}
}

// TestQuietBuildActivityWithoutContent 与上一个相同，号池只开 Build（Build 流式代理调用）：第一轮交出一段正文后上游每 50ms 一个空白字节、不再有新的
// chunk，long- 与 full- 都一直等到这一轮的总时长上限（2s）才结束、保留内容按 max_tokens 结束，不写静默、不发第二轮——证明 Build 的响应体字节同样计进
// 上游活动（与 Playground 同一个计数）：Build 的读取不挂活动观察者时，这里在静默阈值就结束这一轮、发出第二轮
func TestQuietBuildActivityWithoutContent(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const total = 2 * time.Second
				first := buildStreamOf([]string{"第一轮写出的一段"}, "", "", true)
				upstream := &longRuntimeUpstream{
					streams: []string{"", buildStreamOf([]string{"不应再发。\n[[END]]"}, "STOP", "", false)},
					bodies:  map[int]func() io.ReadCloser{0: tricklingBody(first, 50*time.Millisecond)},
				}
				service := buildProtocolService(t, upstream, false)
				states := watchRequestStates(t, service)
				gc := quietContext(service, total)
				result := runDeadlineRequest(t, service, states, quietRequest("req-quiet-build-active", full), gc)
				outcome := summarizeLongRound(result)
				if result.err != nil || result.state != "completed" || outcome.text != "第一轮写出的一段" || outcome.finish != "max_tokens" {
					t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
				}
				if elapsed := result.endedAt.Sub(result.startedAt); elapsed != total {
					t.Fatalf("用时 %s，期望上游一直有字节时等到总时长上限 %s", elapsed, total)
				}
				sent := upstream.sentBodies()
				if len(sent) != 1 || !strings.Contains(sent[0], ":streamGenerateContent") || progressLogged(service, "正文开始后上游静默") {
					t.Fatalf("有上游活动时不应按静默断流：经 Build 发送 %d 次: %v", len(sent), serviceLogMessages(service.requests))
				}
				time.Sleep(5 * quietTestLimit)
				if progressLogged(service, "正文开始后上游静默") {
					t.Fatalf("总时长上限结束之后不应再按静默结束: %v", serviceLogMessages(service.requests))
				}
			})
		})
	}
}

// TestQuietThoughtOnly 只有思考时不算正文开始：long- 只交出了思考、full- 只扣住了思考，上游静默超过阈值都不触发静默，仍按 REQUEST_TIMEOUT（空闲期限
// 1s）处理：long- 只结束这一轮（不带模型轮重发），full- 按原规则以扣住期间空闲期限到期结束整个请求（504，不在新账号上从头重来）
func TestQuietThoughtOnly(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &longRuntimeUpstream{
					streams: []string{"", longFrames("接着写完。", 1, [3]int64{40, 20, 60})},
					bodies:  map[int]func() io.ReadCloser{0: stallingBody(`[[` + quietThoughtFrame + `,`)},
				}
				service := rescueRuntimeService(t, upstream)
				states := watchRequestStates(t, service)
				gc := quietContext(service, 10*time.Second)
				result := runDeadlineRequest(t, service, states, quietRequest("req-quiet-thought", full), gc)
				if progressLogged(service, "正文开始后上游静默") {
					t.Fatalf("只有思考时不应按静默断流: %v", serviceLogMessages(service.requests))
				}
				if elapsed := result.endedAt.Sub(result.startedAt); elapsed != quietTestIdle {
					t.Fatalf("用时 %s，期望按空闲期限 %s", elapsed, quietTestIdle)
				}
				if full {
					assertServiceDeadline(t, result.err, "本服务扣住期间空闲期限 1s 到期（full- 一次性交付扣住输出，上游没有动静）")
					if calls := upstream.accounts(); len(calls) != 1 || result.nonError() != 0 {
						t.Fatalf("上游 %d 次，非错误事件 %d", len(calls), result.nonError())
					}
					return
				}
				outcome := summarizeLongRound(result)
				if result.err != nil || result.state != "completed" || outcome.text != "接着写完。" || outcome.finish != "stop" {
					t.Fatalf("err=%v state=%s 结果=%+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
				}
				if !progressLogged(service, "原因=本服务首事件后空闲期限到期") {
					t.Fatalf("应按空闲期限结束这一轮: %v", serviceLogMessages(service.requests))
				}
			})
		})
	}
}

// TestQuietFullFunctionCall 带客户端函数的 full-：函数调用放进扣住缓冲也算正文开始，之后上游静默满阈值就结束这一轮（不等空闲期限）；这一轮有函数调用，
// 不再续写，交出调用后按 stop 结束（判定表第 18 行）
func TestQuietFullFunctionCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		call := `[[[[[[null,null,null,null,null,null,null,null,null,null,["lookup",[[["q",[null,null,"x"]]]]]]],"model"]]]]`
		upstream := &longRuntimeUpstream{
			streams: []string{"", longFrames("不应再发。", 1, [3]int64{40, 20, 60})},
			bodies:  map[int]func() io.ReadCloser{0: stallingBody(`[[` + quietThoughtFrame + `,` + call + `,`)},
		}
		// 目录有 function_declarations 能力（能力码 10），客户端带函数声明：不包裹，调用照常放进扣住缓冲
		service := buildRuntimeServiceWith(t, upstream, false, []int{1, 10})
		states := watchRequestStates(t, service)
		gc := quietContext(service, 10*time.Second)
		request := quietRequest("req-quiet-call", true)
		request.Tools.Functions = []aistudio.FunctionDeclaration{{Name: "lookup", Description: "查找"}}
		result := runDeadlineRequest(t, service, states, request, gc)
		tools := 0
		finish := ""
		for _, event := range result.events {
			switch event.Kind {
			case aistudio.EventToolCall:
				tools++
			case aistudio.EventFinish:
				finish = event.FinishReason
			}
		}
		if result.err != nil || tools != 1 || finish != "stop" {
			t.Fatalf("err=%v 调用=%d 结束=%q: %v", result.err, tools, finish, serviceLogMessages(service.requests))
		}
		if elapsed := result.endedAt.Sub(result.startedAt); elapsed != quietTestLimit {
			t.Fatalf("用时 %s，期望函数调用算正文开始、静默满阈值 %s 就结束这一轮", elapsed, quietTestLimit)
		}
		if calls := upstream.accounts(); len(calls) != 1 || progressLevelCount(service, "WARN", quietLogLine(1)) != 1 {
			t.Fatalf("上游 %d 次: %v", len(calls), serviceLogMessages(service.requests))
		}
	})
}

// TestQuietOrdinaryRequestUnaffected 普通请求（不带 long-、full-）不计静默：写出一段后上游停住，照旧在首事件后空闲期限（1s）到期时以本服务期限结束
// 整个请求，不写静默
func TestQuietOrdinaryRequestUnaffected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &longRuntimeUpstream{
			streams: []string{""},
			bodies:  map[int]func() io.ReadCloser{0: stallingBody(`[[` + longTextOnlyFrame("写出的一段") + `,`)},
		}
		service := rescueRuntimeService(t, upstream)
		states := watchRequestStates(t, service)
		gc := quietContext(service, 10*time.Second)
		result := runDeadlineRequest(t, service, states, deadlineRequest("req-quiet-plain"), gc)
		if elapsed := result.endedAt.Sub(result.startedAt); elapsed != quietTestIdle {
			t.Fatalf("用时 %s，期望普通请求照旧按空闲期限 %s", elapsed, quietTestIdle)
		}
		assertServiceDeadline(t, result.err, "本服务首事件后空闲期限 1s 到期")
		if progressLogged(service, "正文开始后上游静默") || len(upstream.accounts()) != 1 {
			t.Fatalf("普通请求不应按静默断流: %v", serviceLogMessages(service.requests))
		}
	})
}

// TestQuietCancelStopsTimer 请求在静默到期之前被取消：之后再过几个阈值也不会写静默、不会再发送（计时器随转发结束停止，气泡里没有遗留的协程）
func TestQuietCancelStopsTimer(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &longRuntimeUpstream{
					streams: []string{""},
					bodies:  map[int]func() io.ReadCloser{0: stallingBody(`[[` + longTextOnlyFrame("第一轮写出的一段") + `,`)},
				}
				service := rescueRuntimeService(t, upstream)
				states := watchRequestStates(t, service)
				gc := quietContext(service, 10*time.Second)
				request := quietRequest("req-quiet-cancel", full)
				results := startDeadlineRequest(service, request, gc, nil)
				time.Sleep(quietTestLimit / 2)
				gc.cancel()
				result := <-results
				if state := states.await(t, request.ID); state != "cancelled" || !errors.Is(gc.Err(), context.Canceled) {
					t.Fatalf("state=%s err=%v", state, result.err)
				}
				time.Sleep(5 * quietTestLimit)
				if progressLogged(service, "正文开始后上游静默") || len(upstream.accounts()) != 1 {
					t.Fatalf("取消后不应再按静默结束或发送: %v", serviceLogMessages(service.requests))
				}
			})
		})
	}
}

// TestGenerateContextHeldQuiet 请求上下文扣住分支的静默判断：full- 第一轮扣住期间，生成服务通知扣住缓冲里有了第一个可见正文（markHeldContent）之后，
// 上游静默满阈值只结束这一轮（原因 RoundDeadlineError{Stage: quiet}），请求不结束；没有通知（只扣住了思考）时按空闲期限；下一轮登记之后照样按阈值判断；
// 阈值不短于空闲期限时不另查。上游有活动时不判断
func TestGenerateContextHeldQuiet(t *testing.T) {
	const idle, quiet, total = time.Second, 200 * time.Millisecond, 10 * time.Second
	stageOf := func(err error) aistudio.RoundDeadlineStage {
		var deadline *aistudio.RoundDeadlineError
		if !errors.As(err, &deadline) {
			return ""
		}
		return deadline.Stage
	}
	t.Run("通知之后按阈值", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			startedAt := time.Now()
			gc := newGenerateContext(context.Background(), startedAt, idle, total)
			defer gc.cancel()
			gc.setQuietLimit(quiet)
			gc.setFullOutput(true)
			if gc.quietTimeout() != 0 {
				t.Fatal("还没登记续写各轮时不应计静默")
			}
			interrupted := make(chan error, 2)
			gc.beginFirstRound(func(err error) { interrupted <- err })
			if gc.quietTimeout() != quiet {
				t.Fatalf("登记之后首事件后的静默阈值 = %s", gc.quietTimeout())
			}
			activity := &heldActivity{}
			gc.holdUpstream(activity.quiet)
			done := make(chan struct{})
			activity.keepActive(50*time.Millisecond, done)
			time.Sleep(20 * time.Millisecond)
			gc.markHeldContent()
			time.Sleep(3 * quiet)
			close(done)
			stoppedAt := time.Now()
			err := <-interrupted
			if stageOf(err) != aistudio.RoundDeadlineQuiet || err.Error() != "本服务正文开始后上游静默 0.2s 到期" {
				t.Fatalf("结束这一轮的原因 = %v", err)
			}
			if elapsed := time.Since(stoppedAt); elapsed > quiet || elapsed < quiet-50*time.Millisecond {
				t.Fatalf("上游停下 %s 后结束这一轮，期望最后一次活动之后正好一个阈值", elapsed)
			}
			if !stillRunning(gc) {
				t.Fatalf("只结束这一轮时请求不应结束: %v", gc.Err())
			}
			// 下一轮登记之后照样按阈值判断（上一轮结束后计时器按空闲期限设的，登记时重设）
			time.Sleep(50 * time.Millisecond)
			if _, ok := gc.beginFullRound(func(err error) { interrupted <- err }); !ok {
				t.Fatal("应能登记下一轮")
			}
			registered := time.Now()
			err = <-interrupted
			if stageOf(err) != aistudio.RoundDeadlineQuiet || time.Since(registered) > quiet {
				t.Fatalf("下一轮：%v，用时 %s", err, time.Since(registered))
			}
		})
	})
	t.Run("结束函数没有结束这一轮", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// 登记的结束函数不结束这一轮（生成服务迟迟不收尾）：静默只调用一次、只写一次，之后按空闲期限（从静默结束这一轮起算）按原规则结束整个请求
			startedAt := time.Now()
			gc := newGenerateContext(context.Background(), startedAt, idle, total)
			defer gc.cancel()
			gc.setQuietLimit(quiet)
			gc.setFullOutput(true)
			var mu sync.Mutex
			var causes []error
			gc.beginFirstRound(func(err error) {
				mu.Lock()
				causes = append(causes, err)
				mu.Unlock()
			})
			gc.holdUpstream((&heldActivity{}).quiet)
			gc.markHeldContent()
			time.Sleep(quiet + 3*quiet)
			mu.Lock()
			calls := slices.Clone(causes)
			mu.Unlock()
			if len(calls) != 1 || stageOf(calls[0]) != aistudio.RoundDeadlineQuiet || !stillRunning(gc) {
				t.Fatalf("几个阈值内结束函数只应调用一次（静默）: %v，请求结束=%v", calls, gc.Err())
			}
			<-gc.Done()
			cause := gc.deadlineCause()
			if elapsed := time.Since(startedAt); elapsed != quiet+idle || !errors.Is(gc.Err(), context.DeadlineExceeded) || cause == nil ||
				cause.stage != serviceDeadlineIdle || !cause.held {
				t.Fatalf("用时 %s（期望静默之后再过空闲期限 %s），err=%v，原因=%+v", elapsed, quiet+idle, gc.Err(), cause)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(causes) != 1 {
				t.Fatalf("结束函数调用了 %d 次，期望只调用一次", len(causes))
			}
		})
	})
	t.Run("没有扣住时的通知不算", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// 扣住没有生效时（首事件计时恰好到期，PauseFirstEvent 没有通知 holdUpstream）收到的通知不记：之后新的一次扣住只扣住了思考，仍按空闲期限
			startedAt := time.Now()
			gc := newGenerateContext(context.Background(), startedAt, idle, total)
			defer gc.cancel()
			gc.setQuietLimit(quiet)
			gc.setFullOutput(true)
			interrupted := make(chan error, 1)
			gc.beginFirstRound(func(err error) { interrupted <- err })
			gc.markHeldContent()
			gc.holdUpstream((&heldActivity{}).quiet)
			err := <-interrupted
			if stageOf(err) != aistudio.RoundDeadlineIdle || time.Since(startedAt) != idle {
				t.Fatalf("%v，用时 %s，期望按空闲期限 %s", err, time.Since(startedAt), idle)
			}
		})
	})
	t.Run("没有通知按空闲期限", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			startedAt := time.Now()
			gc := newGenerateContext(context.Background(), startedAt, idle, total)
			defer gc.cancel()
			gc.setQuietLimit(quiet)
			gc.setFullOutput(true)
			interrupted := make(chan error, 1)
			gc.beginFirstRound(func(err error) { interrupted <- err })
			activity := &heldActivity{}
			gc.holdUpstream(activity.quiet)
			err := <-interrupted
			if stageOf(err) != aistudio.RoundDeadlineIdle || time.Since(startedAt) != idle {
				t.Fatalf("只扣住了思考：%v，用时 %s，期望按空闲期限 %s", err, time.Since(startedAt), idle)
			}
		})
	})
	t.Run("阈值不短于空闲期限", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			startedAt := time.Now()
			gc := newGenerateContext(context.Background(), startedAt, quiet, total)
			defer gc.cancel()
			gc.setQuietLimit(idle)
			gc.setFullOutput(true)
			interrupted := make(chan error, 1)
			gc.beginFirstRound(func(err error) { interrupted <- err })
			if gc.quietTimeout() != 0 {
				t.Fatal("阈值不短于空闲期限时首事件后不另查静默")
			}
			activity := &heldActivity{}
			gc.holdUpstream(activity.quiet)
			gc.markHeldContent()
			err := <-interrupted
			if stageOf(err) != aistudio.RoundDeadlineIdle || time.Since(startedAt) != quiet {
				t.Fatalf("%v，用时 %s，期望按空闲期限 %s", err, time.Since(startedAt), quiet)
			}
		})
	})
	t.Run("默认阈值", func(t *testing.T) {
		gc := newGenerateContext(context.Background(), time.Now(), 5*time.Minute, time.Hour)
		defer gc.cancel()
		gc.beginFirstRound(func(error) {})
		if gc.quietTimeout() != 90*time.Second || quietSeconds(gc.quietThreshold()) != "90s" ||
			upstreamQuietReason(upstreamQuietLimit) != "本服务正文开始后上游静默 90s 到期" {
			t.Fatalf("默认阈值 = %s", gc.quietTimeout())
		}
		var nilContext *generateContext
		nilContext.markHeldContent()
		if nilContext.quietTimeout() != 0 {
			t.Fatal("nil 时不计静默")
		}
	})
}

// TestFirstEventDeadlineMarkHeldContent 首事件计时的 MarkHeldContent 只在扣住生效之后（PauseFirstEvent 通知过请求上下文）转给请求上下文：扣住之前、
// 停止之后都不转
func TestFirstEventDeadlineMarkHeldContent(t *testing.T) {
	deadline := newFirstEventDeadline(0, func(error) {})
	calls := 0
	deadline.observeHold(func() {}, func() {})
	deadline.observeHeldContent(func() { calls++ })
	deadline.MarkHeldContent()
	if calls != 0 {
		t.Fatalf("扣住之前不应转给请求上下文: %d", calls)
	}
	deadline.PauseFirstEvent()
	deadline.MarkHeldContent()
	if calls != 1 {
		t.Fatalf("扣住之后应转给请求上下文一次: %d", calls)
	}
	_ = deadline.stop()
	deadline.MarkHeldContent()
	if calls != 1 {
		t.Fatalf("停止之后不应再转: %d", calls)
	}
}
