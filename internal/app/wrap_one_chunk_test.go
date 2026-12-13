package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// TestWrapOneChunkEndToEnd 抗截断第 3 步 at3c：包裹的 full- 请求第一轮“发一段就停”（恰好 1 个有效 final、more=true、stop）→ 第 2 轮即为降级轮
// （不声明 final、带结束标记规则），降级轮带标记写完时客户端收到拼接后的全文（降级轮照段间分隔另起一段），只有一个正常结束、看不到任何 final；
// 上游共 2 次；访问日志的 recovery 为 recovered:more;wrap_degraded,one_chunk；时间线写 WARN `工具包裹 | 降级：发一段就停（疑似在等回执）`，降级轮的
// 续写方式记为模拟续写（不记包裹续写）
func TestWrapOneChunkEndToEnd(t *testing.T) {
	for _, endpoint := range fullProtocolEndpoints() {
		if endpoint.name != "chat" && endpoint.name != "chat-stream" {
			continue
		}
		t.Run(endpoint.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: []string{
				wrapFinalStream(1, "", chunk("第一段。", true)),
				`[[` + longTextOnlyFrame("第二段写完。") + `,[[[null,1]],null,[10,5,15]]]]`,
			}}
			service := wrapProtocolService(t, upstream)
			admin := &accessLogCapture{}
			recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, endpoint.path, endpoint.body)
			body := recorder.Body.String()
			if recorder.Code != http.StatusOK || len(entries) != 1 || len(upstream.accounts()) != 2 {
				t.Fatalf("状态 %d，访问日志 %d 条，上游 %d 次: %s", recorder.Code, len(entries), len(upstream.accounts()), body)
			}
			if got := protocolText(t, endpoint.name, body); got != "第一段。\n\n第二段写完。" {
				t.Fatalf("正文 = %q: %s", got, body)
			}
			for _, leak := range []string{`"name":"final"`, `final(`, `"tool_calls"`, "[[END]]"} {
				if strings.Contains(body, leak) {
					t.Fatalf("客户端不应看到 %s: %s", leak, body)
				}
			}
			if count := strings.Count(body, `"finish_reason":"stop"`); count != 1 {
				t.Fatalf("结束写法出现 %d 次: %s", count, body)
			}
			if entries[0].Recovery != "recovered:more;wrap_degraded,one_chunk" {
				t.Fatalf("recovery = %q", entries[0].Recovery)
			}
			if !progressLogged(service, "工具包裹 | 降级：发一段就停（疑似在等回执）") || !progressLogged(service, "工具包裹 | 已启用 | 声明=final") {
				t.Fatalf("时间线: %v", serviceLogMessages(service.requests))
			}
			// 降级轮已不包裹：续写进度记为模拟续写、补用户消息，不记包裹续写
			if !progressLogged(service, "方式=模拟续写") || progressLogged(service, "方式=包裹续写") || !progressLogged(service, "第 2 轮（补用户消息）") {
				t.Fatalf("降级轮的续写方式: %v", serviceLogMessages(service.requests))
			}
			if first, second := upstream.requests[0], upstream.requests[1]; !strings.Contains(first, `"final"`) || strings.Contains(first, endMarkerRule) ||
				strings.Contains(second, `"final"`) || !strings.Contains(second, endMarkerRule) {
				t.Fatal("第一轮应声明 final、不加结束标记；降级轮去掉 final、加结束标记")
			}
		})
	}
}
