package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 不带前缀的请求给出很小的最大输出时与官网相同（MIN_OUTPUT_TOKENS 默认 0）：客户端的值原样发给上游，思考与正文都计入；思考把额度用完、正文为空时照样返回 200、
// 按长度结束、带用量，不为此再发一次。中转的渠道测试就是这样的请求（最大输出 16、内容 hi）

// smallOutputThought 为一帧思考
const smallOutputThought = `[[[[[[null,"想一下",null,null,null,null,null,null,null,null,null,null,true]],"model"]]]]`

// smallOutputStreams 为上游写到最大输出 16 就停的几种回复（终止原因 2）：用量为输入 100、思考 13，写出正文时另有正文 3
var smallOutputStreams = []struct {
	name, stream, text string
	// output 为上游给出的输出（正文与思考），0 为没给用量
	output int64
}{
	{name: "只有思考", stream: `[[` + smallOutputThought + `,[[[null,2]],null,[100,null,113,null,null,null,null,null,null,13]]]]`, output: 13},
	{name: "什么都没有", stream: `[[[[[null,2]],null,[100,null,113,null,null,null,null,null,null,13]]]]`, output: 13},
	{name: "没有用量", stream: `[[[[[null,2]]]]]`},
	{name: "正文写到一半", text: "半截", output: 16,
		stream: `[[` + smallOutputThought + `,` + longTextOnlyFrame("半截") + `,[[[null,2]],null,[100,3,116,null,null,null,null,null,null,13]]]]`},
}

// requiredToolLimited 为必须调用工具的请求写到最大输出 16 仍没有调用时请求日志的一行
const requiredToolLimited = "INFO 要求调用工具 lookup，回复写到客户端给出的最大输出 16 仍没有调用，按 max_tokens 结束，不重新生成"

// smallOutputService 返回最大输出下限为默认值的生成服务，模型会思考（能力码 25、52），自动打开内置工具与随机后缀也按默认配置（两者都可能在客户端还没收到
// 内容时重发）
func smallOutputService(t *testing.T, upstream *longRuntimeUpstream) *trackedService {
	t.Helper()
	service, defaults := plainOfficialService(t, upstream), config.Default()
	service.minOutputTokens.Store(int64(defaults.MinOutputTokens))
	service.setAutoBuiltinTools(config.AutoBuiltinToolsOrDefault(defaults.AutoBuiltinTools))
	service.repeatNonce.Store(defaults.RepeatPromptNonce)
	service.replaceModelSnapshot([]aistudio.Model{{
		ID: plainOfficialModelID, Name: plainOfficialModelID, Methods: []string{"generateContent"},
		Capabilities: map[string]bool{"chat_model": true, "function_declarations": true, "thinking": true, "thinking_level": true},
	}})
	return service
}

// smallOutputDocuments 读出响应里的各个 JSON 对象：非流式为整个响应，流式为各个 data 事件（[DONE] 除外）
func smallOutputDocuments(t *testing.T, endpoint, body string) []map[string]any {
	t.Helper()
	if strings.HasSuffix(endpoint, "-stream") {
		return sseDocuments(t, body)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(body), &document); err != nil {
		t.Fatalf("响应不是 JSON: %s", body)
	}
	return []map[string]any{document}
}

// checkSmallOutputReply 核对客户端收到的回复：200、正文为 text、按长度结束一次、用量里有输入（output 不为 0 时输出也相同）。另按 new-api 的渠道测试核对
// （controller/channel-test.go）：非流式的用量不为空，响应与各个事件都没有不为 null 的 error，流式至少有一个事件；正文为空不影响
func checkSmallOutputReply(t *testing.T, endpoint string, status int, body, text string, output int64) {
	t.Helper()
	if status != http.StatusOK || protocolText(t, endpoint, body) != text {
		t.Fatalf("状态 %d，正文 %q，期望 200、%q: %s", status, protocolText(t, endpoint, body), text, body)
	}
	format := strings.TrimSuffix(endpoint, "-stream")
	if format == "responses" {
		if finishes := responsesFinishes(t, endpoint, body); len(finishes) != 1 || finishes[0] != plainOfficialFinish[format] {
			t.Fatalf("结束 = %q: %s", finishes, body)
		}
	} else if strings.Count(body, plainOfficialFinish[format]) != 1 {
		t.Fatalf("结束写法 %s 应出现一次: %s", plainOfficialFinish[format], body)
	}
	documents := smallOutputDocuments(t, endpoint, body)
	if len(documents) == 0 {
		t.Fatalf("没有事件: %s", body)
	}
	var usage map[string]any
	for _, document := range documents {
		if document["error"] != nil {
			t.Fatalf("不应有 error: %s", body)
		}
		for _, holder := range []any{document, document["response"], document["interaction"]} {
			fields, _ := holder.(map[string]any)
			for _, key := range []string{"usage", "usageMetadata"} {
				if value, ok := fields[key].(map[string]any); ok {
					usage = value
				}
			}
		}
	}
	number := func(key string) int64 { value, _ := usage[key].(float64); return int64(value) }
	keys := map[string][]string{
		"chat": {"prompt_tokens", "completion_tokens"}, "responses": {"input_tokens", "output_tokens"}, "anthropic": {"input_tokens", "output_tokens"},
		"gemini":       {"promptTokenCount", "candidatesTokenCount", "thoughtsTokenCount"},
		"interactions": {"total_input_tokens", "total_output_tokens", "total_thought_tokens"},
	}[format]
	total := int64(0)
	for _, key := range keys[1:] {
		total += number(key)
	}
	if number(keys[0]) <= 0 || output != 0 && (number(keys[0]) != 100 || total != output) {
		t.Fatalf("用量 = %v，期望输入 100、输出 %d: %s", usage, output, body)
	}
}

// TestPlainSmallMaxOutput 五种入口的流式与非流式 × 上游写到上限就停的几种回复 × 返回与不返回思考：最大输出 16 原样发给上游、只发一次，客户端收到 200、长度类结束
// 原因与用量，访问日志写 16、不写请求说明
func TestPlainSmallMaxOutput(t *testing.T) {
	if floor := config.Default().MinOutputTokens; floor != 0 {
		t.Fatalf("MIN_OUTPUT_TOKENS 默认值 = %d，期望 0", floor)
	}
	want := []plainOfficialSent{{max: float64(16), field11: float64(1)}}
	for _, endpoint := range plainOfficialEndpoints {
		for _, reply := range smallOutputStreams {
			for _, suffix := range []string{"", "-nothinking"} {
				t.Run(endpoint.name+"/"+reply.name+suffix, func(t *testing.T) {
					upstream := &longRuntimeUpstream{streams: []string{reply.stream, reply.stream, reply.stream}}
					service := smallOutputService(t, upstream)
					path := strings.Replace(endpoint.path, plainOfficialModelID, plainOfficialModelID+suffix, 1)
					body := strings.Replace(endpoint.body(fmt.Sprintf(`,%q:16`, endpoint.key)), plainOfficialModelID, plainOfficialModelID+suffix, 1)
					status, response, entry := plainOfficialPost(t, service, path, body)
					checkSmallOutputReply(t, endpoint.name, status, response, reply.text, reply.output)
					if thought := suffix == "" && strings.Contains(reply.stream, "想一下"); strings.Contains(response, "想一下") != thought {
						t.Fatalf("返回思考应为 %v: %s", thought, response)
					}
					if sends := plainOfficialSends(t, upstream); !samePlainOfficialSends(sends, want) {
						t.Fatalf("上游 %+v，期望 %+v", sends, want)
					}
					if entry.MaxOutputTokens != "16" || entry.FinishReason != "max_tokens" || entry.Error != "" || progressLogged(service, "同账号重新生成") ||
						progressLogged(service, "最大输出") {
						t.Fatalf("访问日志 最大输出=%q 结束=%q 错误=%q: %v", entry.MaxOutputTokens, entry.FinishReason, entry.Error, serviceLogMessages(service.requests))
					}
				})
			}
		}
	}
}

// TestPlainSmallMaxOutputRequiredTool 必须调用工具的请求写到客户端给出的最大输出 16 仍没有调用：同样返回 200 与长度类结束原因，扣住的正文交出，不再重新生成
// 两次后变成 502；MIN_OUTPUT_TOKENS 调高到 60000 时发给上游的不是客户端的值，照旧重新生成
func TestPlainSmallMaxOutputRequiredTool(t *testing.T) {
	const function = `"name":"lookup","parameters":{"type":"object","properties":{}}`
	tools := map[string]string{
		"chat": plainOfficialTool, "responses": `,"tools":[{"type":"function",` + function + `}],"tool_choice":"required"`,
		"anthropic": `,"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{}}}],"tool_choice":{"type":"any"}`,
		"gemini":    `},"tools":[{"functionDeclarations":[{` + function + `}]}],"toolConfig":{"functionCallingConfig":{"mode":"ANY"}`,
	}
	for _, endpoint := range plainOfficialEndpoints {
		tool := tools[strings.TrimSuffix(endpoint.name, "-stream")]
		if tool == "" {
			continue
		}
		for _, reply := range smallOutputStreams {
			for _, floor := range []int64{0, 60000} {
				t.Run(fmt.Sprintf("%s/%s/%d", endpoint.name, reply.name, floor), func(t *testing.T) {
					upstream := &longRuntimeUpstream{streams: []string{reply.stream, plainOfficialCalled}}
					service := smallOutputService(t, upstream)
					service.minOutputTokens.Store(floor)
					status, response, entry := plainOfficialPost(t, service, endpoint.path, endpoint.body(fmt.Sprintf(`,%q:16`, endpoint.key)+tool))
					sends := plainOfficialSends(t, upstream)
					if floor > 0 {
						if status != http.StatusOK || len(sends) != 2 || sends[0].max != float64(32768) || !strings.Contains(response, `"lookup"`) {
							t.Fatalf("状态 %d，上游 %+v，期望重新生成: %s", status, sends, response)
						}
						return
					}
					checkSmallOutputReply(t, endpoint.name, status, response, reply.text, reply.output)
					if len(sends) != 1 || sends[0].max != float64(16) || entry.Error != "" || entry.FinishReason != "max_tokens" ||
						fmt.Sprint(progressMessages(service, "要求调用工具")) != fmt.Sprint([]string{requiredToolLimited}) ||
						progressLogged(service, "已交出=否") != (reply.text == "" && !strings.HasPrefix(reply.stream, `[[`+smallOutputThought)) {
						t.Fatalf("上游 %+v，访问日志 结束=%q 错误=%q: %v", sends, entry.FinishReason, entry.Error, serviceLogMessages(service.requests))
					}
				})
			}
		}
	}
}

// TestMinOutputTokensRaised 运营者调高 MIN_OUTPUT_TOKENS 时照旧提高客户端的小值（热更新后的下一个请求立即按新值），改回 0 后客户端的值原样生效
func TestMinOutputTokensRaised(t *testing.T) {
	upstream := &longRuntimeUpstream{}
	service := smallOutputService(t, upstream)
	for _, test := range []struct {
		floor  int64
		sent   float64
		logged string
	}{{0, 16, "16"}, {4096, 4096, "16，已提高到 4096"}, {60000, 32768, "16，已提高到 32768"}, {0, 16, "16"}} {
		service.minOutputTokens.Store(test.floor)
		upstream.streams = append(upstream.streams, plainOfficialFrames("答", 1, "", 5))
		status, _, entry := plainOfficialPost(t, service, plainOfficialEndpoints[0].path, plainOfficialEndpoints[0].body(`,"max_tokens":16`))
		if sends := plainOfficialSends(t, upstream); status != http.StatusOK || sends[len(sends)-1].max != test.sent || entry.MaxOutputTokens != test.logged {
			t.Fatalf("下限 %d：状态 %d，上游 %+v，最大输出一栏 %q，期望 %v、%q", test.floor, status, sends, entry.MaxOutputTokens, test.sent, test.logged)
		}
	}
}
