package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// top_k 经公开协议入口一直到上游收到的请求体（plainOfficialService：真实的 aistudio.Client 接在假上游上，目录默认 topK 为 64）

// topKSends 返回各次发送的 generation config field 7（没有时为 nil）
func topKSends(t *testing.T, upstream *longRuntimeUpstream) []any {
	t.Helper()
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	var sends []any
	for _, raw := range upstream.requests {
		var root []any
		if err := json.Unmarshal([]byte(raw), &root); err != nil {
			t.Fatal(err)
		}
		if config, _ := root[3].([]any); len(config) > 6 {
			sends = append(sends, config[6])
		} else {
			sends = append(sends, nil)
		}
	}
	return sends
}

// topKPost 经 endpoint 发一个请求（value 为 top_k 的 JSON 原文，空为不写；limit 为最大输出），返回假上游、状态、正文与访问日志里的 top_k
func topKPost(t *testing.T, endpoint plainOfficialEndpoint, value string, limit int) (*longRuntimeUpstream, int, string, string) {
	t.Helper()
	upstream := &longRuntimeUpstream{streams: []string{
		plainOfficialFrames("第一段", 2, "tok-1", 32768), plainOfficialFrames("第二段", 2, "tok-2", 27232),
	}}
	service := plainOfficialService(t, upstream)
	fields := fmt.Sprintf(`,%q:%d`, endpoint.key, limit)
	if value != "" {
		key := "top_k"
		if strings.HasPrefix(endpoint.name, "gemini") {
			key = "topK"
		}
		fields += fmt.Sprintf(`,%q:%s`, key, value)
	}
	status, body, entry := plainOfficialPost(t, service, endpoint.path, endpoint.body(fields))
	return upstream, status, body, entry.TopK
}

// TestTopKUpstream 五种入口 × 流式与非流式：客户端给的 top_k（含 0）原样写进 field 7；没写与 null 时按模型目录的默认值，两者发出的请求逐字节相同；
// 访问日志记客户端的值，没写时为“默认”。照官网分段的请求两段都带同一个值
func TestTopKUpstream(t *testing.T) {
	for _, endpoint := range plainOfficialEndpoints {
		t.Run(endpoint.name, func(t *testing.T) {
			var plain string
			for _, test := range []struct {
				value, logged string
				sent          float64
			}{{"", "默认", 64}, {"null", "默认", 64}, {"0", "0", 0}, {"1", "1", 1}, {"40", "40", 40}} {
				upstream, status, body, logged := topKPost(t, endpoint, test.value, 32768)
				if sends := topKSends(t, upstream); status != http.StatusOK || fmt.Sprint(sends) != fmt.Sprint([]any{test.sent}) || logged != test.logged {
					t.Fatalf("top_k=%s：状态 %d，上游 %v，访问日志 %q，期望 %v、%q\n%s", test.value, status, sends, logged, test.sent, test.logged, body)
				}
				switch test.value {
				case "":
					plain = upstream.requests[0]
				case "null":
					if upstream.requests[0] != plain {
						t.Fatalf("null 应与没写相同\n%s\n%s", upstream.requests[0], plain)
					}
				}
			}
			upstream, status, body, _ := topKPost(t, endpoint, "40", 60000)
			if sends := topKSends(t, upstream); status != http.StatusOK || fmt.Sprint(sends) != "[40 40]" {
				t.Fatalf("分段时：状态 %d，上游 %v，期望两段都是 40\n%s", status, sends, body)
			}
		})
	}
}

// TestTopKNegative 负数在 Chat 与 Responses（top_k 不是 OpenAI 的参数）按没写处理：发出的请求与没写时逐字节相同，访问日志为“默认”；在
// Anthropic、Gemini、Interactions 返回 400、文案相同，不发给上游
func TestTopKNegative(t *testing.T) {
	for _, endpoint := range plainOfficialEndpoints {
		upstream, status, body, logged := topKPost(t, endpoint, "-1", 32768)
		if strings.HasPrefix(endpoint.name, "chat") || strings.HasPrefix(endpoint.name, "responses") {
			plain, _, _, _ := topKPost(t, endpoint, "", 32768)
			if status != http.StatusOK || logged != "默认" || len(upstream.requests) != 1 || upstream.requests[0] != plain.requests[0] {
				t.Fatalf("%s：状态 %d，访问日志 %q，上游 %q，期望与没写时相同: %s", endpoint.name, status, logged, upstream.requests, body)
			}
			continue
		}
		if status != http.StatusBadRequest || !strings.Contains(body, "Request contains an invalid argument.") || len(topKSends(t, upstream)) != 0 {
			t.Fatalf("%s：状态 %d，上游 %d 次: %s", endpoint.name, status, len(topKSends(t, upstream)), body)
		}
	}
}
