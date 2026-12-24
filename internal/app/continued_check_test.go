package app

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestContinuedCheckLedger 有官网续写能力的模型（能力码 91）的 long-、full- 请求经公开协议入口走一遍（docs/anti-truncation.md 3.5.3、3.5.5）：写到一半被内容拦截、
// 续写轮只写一句就停而标签还开着时，结尾核对把正文追到写完；首轮写完只缺标记而核对被拦、或核对遇 429 又换不成号时，照核对前的 stop 结束（recovery 带
// check_failed，写一行原因），核对因救援轮没有新的正文而没有发出时相同；拦截过之后核对又被拦时按没写完结束。客户端看不到结束标记，账本的 recovery、结束原因与结尾形态照实写
func TestContinuedCheckLedger(t *testing.T) {
	open := "<story>\n" + strings.Repeat("她推开门，走进院子。", 20)
	round := func(text string, code int) string { return plainOfficialFrames(text, code, "", 40) }
	blocked := `[[[[[null,8]],null,[100,0,100]]]]`
	for _, test := range []struct {
		name                     string
		streams                  []string
		giveUp                   bool
		text, finish, provider   string
		recovery, tailKind, line string
	}{
		{name: "续写轮写得太短", streams: []string{round(open+"雨还在下", 8), round("，她收起伞。", 1), round("\n第二天放晴了。\n</story>\n[[END]]", 1)},
			text: open + "雨还在下，她收起伞。\n第二天放晴了。\n</story>", finish: "stop", tailKind: "end",
			recovery: "recovered:prohibited_content,tail_tag;official_break,tail_merged,tail_more,tail_short", line: "抗截断 | 已救回 | 轮数=3"},
		{name: "核对被拦", streams: []string{round("写完了。", 1), blocked}, text: "写完了。", finish: "stop", tailKind: "end", recovery: "recovered:marker;check_failed",
			line: "抗截断 | 不续写：标记核对轮被上游拦截（prohibited_content），按核对前的 stop 结束"},
		{name: "核对遇 429 换不成号", giveUp: true, streams: []string{round("写完了。", 1), `[[` + longTextOnlyFrame("") + `],` + resumeQuotaTrailer + `]`}, text: "写完了。",
			finish: "stop", tailKind: "end", recovery: "recovered:marker,switch;check_failed", line: "，按核对前的 stop 结束"},
		{name: "断流后什么都没写就停，核对没有发出", streams: []string{`[[` + longTextOnlyFrame("写完了。") + `],[13,"internal error"]]`, `[[[[[null,1]],null,[100,0,100]]]]`}, text: "写完了。",
			finish: "stop", tailKind: "end", recovery: "recovered:interrupted;official_break,check_failed",
			line: "抗截断 | 不续写：标记核对轮没有发出：无进展（救援轮没有新的正文），按核对前的 stop 结束"},
		{name: "拦截过之后核对又被拦", streams: []string{round(open+"雨还在下", 8), round("，她收起伞。", 1), blocked}, text: open + "雨还在下，她收起伞。",
			finish: "length", provider: "interrupted", tailKind: "tag",
			recovery: "partial:prohibited_content,tail_tag,prohibited_content;official_break,tail_merged,tail_kept,tail_unclosed",
			line:     "抗截断 | 未救回，按 max_tokens 返回已写内容 | 轮数=3 | 原因=prohibited_content,结尾标签没闭合,prohibited_content | 停止原因=核对轮被上游拦截，不再续写"},
	} {
		for _, prefix := range []string{"long-", "full-"} {
			t.Run(test.name+"/"+prefix, func(t *testing.T) {
				upstream := &longRuntimeUpstream{streams: append(test.streams, "不应再发")}
				service := plainOfficialService(t, upstream)
				if test.giveUp {
					resumeSelections(t, func(index int, _ aistudio.AccountSelection) error {
						if index > 0 {
							return aistudio.ErrNoEligibleAccount
						}
						return nil
					})
				}
				body := `{"model":"` + prefix + plainOfficialModelID + `","stream":true,"stream_options":{"include_usage":true},` +
					`"messages":[{"role":"system","content":"正文写在 <story> 里，写完用 </story> 收住。"},{"role":"user","content":"hi"}]}`
				code, reply, entry := plainOfficialPost(t, service, "/v1/chat/completions", body)
				if code != http.StatusOK || protocolText(t, "chat-stream", reply) != test.text || strings.Contains(reply, "END") ||
					strings.Count(reply, `"finish_reason":"`+test.finish+`"`) != 1 || strings.Contains(reply, `"provider_finish_reason":"interrupted"`) != (test.provider != "") {
					t.Fatalf("状态 %d: %s: %v", code, reply, serviceLogMessages(service.requests))
				}
				singleReply(t, "chat-stream", reply)
				if len(upstream.accounts()) != len(test.streams) {
					t.Fatalf("上游调用 %v: %v", upstream.accounts(), serviceLogMessages(service.requests))
				}
				if entry.Recovery != test.recovery || entry.TailKind != test.tailKind || !progressLogged(service, test.line) || progressLogged(service, "不加结束标记") {
					t.Fatalf("访问日志 = %+v: %v", entry, serviceLogMessages(service.requests))
				}
			})
		}
	}
}

// TestContinuedCheckTrailer 有官网续写能力的模型：结尾核对轮以 stop 结束、回复没收住结构而丢掉，之后流尾又报 429 或 401：客户端照样按核对前的 stop 结束，流尾错误
// 不丢——写“回答已完整”一行，429 写额度冷却（之后不被模型资格验证清掉），401 写账号需要登录。核对轮的结束原因读不出、之后流尾报错时相同，客户端看不到核对轮的
// unspecified
func TestContinuedCheckTrailer(t *testing.T) {
	open := "<story>\n" + strings.Repeat("她推开门，走进院子。", 20)
	for _, test := range []struct {
		name, trailer string
		unreadable    bool
		cooling       bool
		line          string
	}{
		{name: "429", trailer: resumeQuotaTrailer, cooling: true, line: "账号冷却"},
		{name: "401", trailer: resumeAuthTrailer, line: "账号需要登录"},
		{name: "结束原因读不出，429", trailer: resumeQuotaTrailer, unreadable: true, cooling: true, line: "账号冷却"},
		{name: "结束原因读不出，401", trailer: resumeAuthTrailer, unreadable: true, line: "账号需要登录"},
	} {
		for _, prefix := range []string{"long-", "full-"} {
			t.Run(test.name+"/"+prefix, func(t *testing.T) {
				dropped := strings.TrimSuffix(plainOfficialFrames("她走到河边坐下。", 1, "", 20), "]") + "," + test.trailer + "]"
				if test.unreadable {
					dropped = strings.Replace(dropped, "[null,1]", `[null,{"a":1}]`, 1)
				}
				upstream := &longRuntimeUpstream{streams: []string{plainOfficialFrames(open+"\n[[END]]", 1, "", 40), dropped, "不应再发"}}
				service := plainOfficialService(t, upstream)
				body := `{"model":"` + prefix + plainOfficialModelID + `","stream":true,` +
					`"messages":[{"role":"system","content":"正文写在 <story> 里，写完用 </story> 收住。"},{"role":"user","content":"hi"}]}`
				code, reply, entry := plainOfficialPost(t, service, "/v1/chat/completions", body)
				accounts := upstream.accounts()
				if code != http.StatusOK || protocolText(t, "chat-stream", reply) != open || strings.Count(reply, `"finish_reason":"stop"`) != 1 ||
					strings.Contains(reply, "provider_finish_reason") || len(accounts) != 2 ||
					entry.Recovery != "recovered:tail_tag;tail_dropped,tail_failed,tail_unclosed" {
					t.Fatalf("状态 %d，上游 %v，访问日志 %+v: %s", code, accounts, entry, reply)
				}
				service.pool.WaitBackground()
				if _, _, cooling := modelCooldownUntil(t, service.pool, accounts[1], plainOfficialModelID); cooling != test.cooling {
					t.Fatalf("模型冷却=%v: %v", cooling, serviceLogMessages(service.requests))
				}
				logs := strings.Join(serviceLogMessages(service.requests), "\n")
				for _, line := range []string{"回答已完整（完成帧 stop），之后流尾报错，按正常完成 | 错误=", "上游返回 4xx | ", test.line + " | "} {
					if !strings.Contains(logs, line) {
						t.Fatalf("日志没有 %q: %s", line, logs)
					}
				}
			})
		}
	}
}

// TestTokenLostLedger 官网续写的一段写到上限却没有续写凭证（docs/anti-truncation.md 3.11.2）：改用模拟续写接着写，客户端收到一条连续的回复，请求日志写一行 WARN，
// 账本的 recovery 带 token_lost、轮数为 2；只写了思考时按思考耗尽重发。不带前缀的同一请求照官网在这一段结束，不受影响
func TestTokenLostLedger(t *testing.T) {
	const note = "自动续写 | 官网续写第 1 轮写到上限却没有续写凭证，之后改用模拟续写"
	thought := `[[[[[[[[null,"想一想",null,null,null,null,null,null,null,null,null,null,true]],"model"]]]],[[[null,22]],null,[100,0,32868,null,null,null,null,null,null,32768]]]]`
	last := plainOfficialFrames("下半。\n[[END]]", 1, "", 40)
	for _, test := range []struct {
		name, prefix  string
		streams       []string
		text, finish  string
		recovery, end string
	}{
		{name: "有正文", prefix: "long-", streams: []string{plainOfficialFrames("上半。", 22, "", 32768), last}, text: "上半。下半。", finish: "stop",
			recovery: "extended:extend;token_lost", end: "自动续写 | 第 1 轮结束 | 方式=模拟续写 | 本轮结束原因=continuation | 本轮输入=100 | 本轮输出=32768"},
		{name: "有正文", prefix: "full-", streams: []string{plainOfficialFrames("上半。", 2, "", 32768), last}, text: "上半。下半。", finish: "stop",
			recovery: "extended:extend;token_lost", end: "自动续写 | 第 1 轮结束 | 方式=模拟续写 | 本轮结束原因=max_tokens | 本轮输入=100 | 本轮输出=32768"},
		{name: "只有思考", prefix: "long-", streams: []string{thought, last}, text: "下半。", finish: "stop",
			recovery: "recovered:thought_only;token_lost", end: "自动续写 | 第 1 轮结束 | 方式=思考耗尽重发 | 本轮结束原因=continuation"},
		{name: "不带前缀", streams: []string{plainOfficialFrames("上半。", 22, "", 32768)}, text: "上半。", finish: "length",
			end: "下一步=结束（上游要求续写但没有续写 token，按 max_tokens 结束）"},
	} {
		t.Run(test.name+"/"+test.prefix, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: append(test.streams, "不应再发")}
			service := plainOfficialService(t, upstream)
			body := `{"model":"` + test.prefix + plainOfficialModelID + `","stream":true,"stream_options":{"include_usage":true},"max_tokens":60000,` +
				`"messages":[{"role":"user","content":"hi"}]}`
			code, reply, entry := plainOfficialPost(t, service, "/v1/chat/completions", body)
			if code != http.StatusOK || protocolText(t, "chat-stream", reply) != test.text || strings.Count(reply, `"finish_reason":"`+test.finish+`"`) != 1 ||
				strings.Contains(reply, "provider_finish_reason") {
				t.Fatalf("状态 %d: %s: %v", code, reply, serviceLogMessages(service.requests))
			}
			singleReply(t, "chat-stream", reply)
			if len(upstream.accounts()) != len(test.streams) || entry.Recovery != test.recovery || entry.Rounds != len(test.streams) || !progressLogged(service, test.end) {
				t.Fatalf("上游调用 %v 访问日志 = %+v: %v", upstream.accounts(), entry, serviceLogMessages(service.requests))
			}
			var levels []string
			service.requests.mu.Lock()
			for _, item := range service.requests.logs {
				if strings.Contains(item.Message, "没有续写凭证") {
					levels = append(levels, item.Level+" "+item.Message)
				}
			}
			service.requests.mu.Unlock()
			if want := []string{"WARN " + note}; test.prefix != "" && !slices.Equal(levels, want) || test.prefix == "" && len(levels) != 0 {
				t.Fatalf("说明 = %q", levels)
			}
		})
	}
}

// TestOneRoundLedger 目录单轮上限 65536（不低于默认的总上限）的能力码 91 模型：long-、full- 只发一轮普通请求，不按官网分段，写完时账本只有一轮、请求日志没有续写；上游写到
// 32768 就停（目录写的单轮上限比实际高）时照样接着写，客户端收到一条连续的回复，没有 WARN。结构化输出与不带前缀的请求照旧分段（docs/anti-truncation.md 3.11.1）
func TestOneRoundLedger(t *testing.T) {
	ordinary := func(max float64) plainOfficialSent { return plainOfficialSent{max: max, field11: 1.0} }
	segments := func(total float64) []plainOfficialSent {
		return []plainOfficialSent{{max: 32768.0, field46: 1.0}, {max: total, field46: 1.0, token: "tok-1"}}
	}
	last := plainOfficialFrames("下半。\n[[END]]", 1, "", 40)
	twoSegments := []string{plainOfficialFrames("上半。", 22, "tok-1", 32768), plainOfficialFrames("下半。", 1, "", 40)}
	for _, test := range []struct {
		name     string
		prefixes []string
		extra    string
		streams  []string
		want     []plainOfficialSent
		text     string
		recovery string
		// lines 为请求日志里应有的几行
		lines []string
	}{
		{name: "一轮写完", prefixes: []string{"long-", "full-"}, streams: []string{plainOfficialFrames("很长的一篇。\n[[END]]", 1, "", 50000)}, want: []plainOfficialSent{ordinary(65536)},
			text: "很长的一篇。"},
		{name: "停在 32768", prefixes: []string{"long-", "full-"}, streams: []string{plainOfficialFrames("上半。", 2, "", 32768), last},
			want: []plainOfficialSent{ordinary(65536), ordinary(32768)}, text: "上半。下半。", recovery: "extended:extend", lines: []string{
				"自动续写 | 第 1 轮结束 | 方式=模拟续写 | 本轮结束原因=max_tokens | 本轮输入=100 | 本轮输出=32768 | 累计输出=32768 | 总上限=65536 | 下一步=第 2 轮（补用户消息）",
			}},
		{name: "结构化输出", prefixes: []string{"long-", "full-"}, extra: `"response_format":{"type":"json_object"},`, streams: twoSegments, want: segments(65536), text: "上半。下半。",
			recovery: "extended:extend", lines: []string{"自动续写 | 第 1 轮结束 | 方式=官网续写"}},
		{name: "不带前缀", prefixes: []string{""}, extra: `"max_tokens":60000,`, streams: twoSegments, want: segments(60000), text: "上半。下半。",
			recovery: "extended:extend", lines: []string{"自动续写 | 第 1 轮结束 | 方式=官网续写"}},
	} {
		for _, prefix := range test.prefixes {
			t.Run(test.name+"/"+prefix, func(t *testing.T) {
				upstream := &longRuntimeUpstream{streams: append(slices.Clone(test.streams), "不应再发")}
				service := plainOfficialServiceSingle(t, upstream, 65536)
				service.setLongOutput(true, 65536)
				body := `{"model":"` + prefix + plainOfficialModelID + `","stream":true,"stream_options":{"include_usage":true},` + test.extra +
					`"messages":[{"role":"user","content":"hi"}]}`
				code, reply, entry := plainOfficialPost(t, service, "/v1/chat/completions", body)
				if code != http.StatusOK || protocolText(t, "chat-stream", reply) != test.text || strings.Count(reply, `"finish_reason":"stop"`) != 1 ||
					strings.Contains(reply, "provider_finish_reason") {
					t.Fatalf("状态 %d: %s: %v", code, reply, serviceLogMessages(service.requests))
				}
				singleReply(t, "chat-stream", reply)
				if sends := plainOfficialSends(t, upstream); !samePlainOfficialSends(sends, test.want) {
					t.Fatalf("各次发送 = %v，期望 %v", sends, test.want)
				}
				if entry.Recovery != test.recovery || max(entry.Rounds, 1) != len(test.want) {
					t.Fatalf("访问日志 = %+v: %v", entry, serviceLogMessages(service.requests))
				}
				for _, line := range test.lines {
					if !progressLogged(service, line) {
						t.Fatalf("请求日志没有 %q：%v", line, serviceLogMessages(service.requests))
					}
				}
				segmented := test.want[0].field46 != nil
				service.requests.mu.Lock()
				defer service.requests.mu.Unlock()
				for _, item := range service.requests.logs {
					if item.Level == "WARN" || !segmented && strings.Contains(item.Message, "方式=官网续写") || len(test.want) == 1 && strings.Contains(item.Message, "轮结束") {
						t.Fatalf("不应有这一行：%s %s", item.Level, item.Message)
					}
				}
			})
		}
	}
}
