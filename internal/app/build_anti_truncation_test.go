package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 抗截断第 4 步 at4a（Build 通道的抗截断）在生成服务这一侧的测试：号池只开 Build 通道时，long-、full- 请求先找 Playground、找不到才落到 Build，
// 在 Build 上同样续写、扣住与一次性交付；完成 chunk stop 之后流尾 429 按正常完成并照常写冷却（普通请求与 long- 都是）

// buildRuntimeService 与 rescueRuntimeService 相同（目录里的 testRuntimeModel 单轮上限 8192），unary 为只限付费权益的模型（目录 field 83 为 [3]，
// Build 上经单次代理调用，见 aistudio.BuildUsesUnary），否则不限权益、经流式代理调用
func buildRuntimeService(t *testing.T, upstream *longRuntimeUpstream, unary bool) *trackedService {
	t.Helper()
	return buildRuntimeServiceWith(t, upstream, unary, []int{1})
}

// buildRuntimeServiceWith 与 buildRuntimeService 相同，capabilities 为目录 field 65 的能力码（[1, 10] 另有 function_declarations 能力，full- 能包裹）
func buildRuntimeServiceWith(t *testing.T, upstream *longRuntimeUpstream, unary bool, capabilities []int) *trackedService {
	t.Helper()
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	row := catalogTestRow(testRuntimeModel, 0.7)
	row[6] = 8192
	row[64] = capabilities
	if !unary {
		// 不限权益（目录 field 83 为空）：Build 上经流式代理调用
		row[82] = nil
	}
	data, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, row)))
	if err != nil {
		t.Fatal(err)
	}
	accounts := []string{"alice@example.com", "bob@example.com"}
	for _, account := range accounts {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	}
	service, _ := firstEventTestService(t, client, 0, accounts...)
	service.setLongOutput(true, 356)
	return service
}

// buildProtocolService 返回经 API 层调用的生成服务：两个账号的 Playground 都在冷却、Build 可用（Build 目录有 testRuntimeModel），long-、full- 请求
// 先在所有账号的 Playground 里选号，选不到才落到 Build；上游的响应写成 Build 代理的响应（照原样返回，不模拟写结束标记）
func buildProtocolService(t *testing.T, upstream *longRuntimeUpstream, unary bool) *trackedService {
	t.Helper()
	return buildProtocolServiceWith(t, upstream, unary, []int{1}, map[string]bool{"chat_model": true})
}

// buildProtocolServiceWith 与 buildProtocolService 相同，codes 为目录 field 65 的能力码，capabilities 为号池目录里的能力（见 buildRuntimeServiceWith）
func buildProtocolServiceWith(t *testing.T, upstream *longRuntimeUpstream, unary bool, codes []int, capabilities map[string]bool) *trackedService {
	t.Helper()
	upstream.literal = true
	service := buildRuntimeServiceWith(t, upstream, unary, codes)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	service.timeout.Store(int64(time.Minute))
	pool := service.pool
	pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild})
	models := []aistudio.Model{{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: capabilities}}
	for _, account := range []string{"alice@example.com", "bob@example.com"} {
		if err := pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
		if err := pool.SetBuildCatalog(account, models); err != nil {
			t.Fatal(err)
		}
		// 只冷却 Playground（作用域为模型本身），Build 仍可用
		checkedAt := time.Now().Add(90 * time.Minute)
		write, err := pool.TryMarkCooldownIfGeneration(account, testRuntimeModel, pool.ModelAccessGeneration(account), checkedAt, checkedAt.Add(2*time.Hour), "测试冷却")
		if err != nil || write != aistudio.CooldownWritten {
			t.Fatalf("写入冷却: %v %v", write, err)
		}
	}
	service.replaceModelSnapshot(models)
	return service
}

// buildUnaryOf 把各段正文写成一个 Build 单次代理调用的响应（ProxyUnaryCall）：finish 不为空时带 finishReason 与用量
func buildUnaryOf(texts []string, finish string) string {
	parts := make([]any, 0, len(texts))
	for _, text := range texts {
		parts = append(parts, map[string]any{"text": text})
	}
	candidate := map[string]any{"content": map[string]any{"role": "model", "parts": parts}}
	if finish != "" {
		candidate["finishReason"] = finish
	}
	encoded, _ := json.Marshal(map[string]any{
		"candidates": []any{candidate}, "usageMetadata": map[string]any{"promptTokenCount": 20, "candidatesTokenCount": 5, "totalTokenCount": 25},
	})
	quoted, _ := json.Marshal(string(encoded))
	return "[" + string(quoted) + "]"
}

// buildStreamOf 把各段正文写成 Build 代理的流（ProxyStreamedCall）：finish 不为空时最后一块带 finishReason 与用量；tail 为响应列表之后的流尾
// （如 `,[8,"..."]`），open 为不写结尾括号（流在最后一块之后断开）
func buildStreamOf(texts []string, finish string, tail string, open bool) string {
	items := make([]string, 0, len(texts)+1)
	item := func(response map[string]any) string {
		encoded, _ := json.Marshal(response)
		quoted, _ := json.Marshal(string(encoded))
		return "[" + string(quoted) + "]"
	}
	usage := map[string]any{"promptTokenCount": 20, "candidatesTokenCount": 5, "totalTokenCount": 25}
	for _, text := range texts {
		items = append(items, item(map[string]any{
			"candidates":    []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}}}},
			"usageMetadata": usage,
		}))
	}
	if finish != "" {
		items = append(items, item(map[string]any{
			"candidates":    []any{map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": ""}}}, "finishReason": finish}},
			"usageMetadata": usage,
		}))
	}
	stream := "[[" + strings.Join(items, ",")
	if open {
		return stream
	}
	return stream + "]" + tail + "]"
}

// TestBuildRuntimeCompletedTrailer 号池只开 Build：完成 chunk stop 之后流尾 429（判定表第 15 行）对普通请求与 long- 请求都按正常完成（stop，没有错误
// 事件），写一行独立的 WARN（不含“函数调用”），照流内错误写 Build 通道的额度冷却，只发一次，后台写入结束后冷却仍在。Build 租约上的 long- 同样标记为
// 服务 long- 请求（排空超时与后台关闭按续写的绝对总时长，第 4 步起 Build 上同样续写），普通请求不标记，租约释放后清除
func TestBuildRuntimeCompletedTrailer(t *testing.T) {
	for _, long := range []bool{false, true} {
		text := "完整的回答。"
		if long {
			text += "\n[[END]]"
		}
		upstream := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{text}, "STOP", `,[8,"Resource has been exhausted (e.g. check quota)."]`, false)}}
		service := buildProtocolService(t, upstream, false)
		upstream.pool = service.pool
		states := watchRequestStates(t, service)
		gc := newGenerateContext(service.lifecycle, time.Now(), 5*time.Second, time.Minute)
		request := deadlineRequest(fmt.Sprintf("req-build-trailer-%v", long))
		limit := int64(8192)
		request.Config.MaxOutputTokens = &limit
		request.LongOutput = long
		result := runDeadlineRequest(t, service, states, request, gc)
		if outcome := summarizeLongRound(result); result.err != nil || result.errEvents != 0 || result.state != "completed" || outcome.finish != "stop" ||
			outcome.text != "完整的回答。" {
			t.Fatalf("long=%v：err=%v 错误事件=%d state=%s 结果=%+v: %v", long, result.err, result.errEvents, result.state, outcome, serviceLogMessages(service.requests))
		}
		accounts := upstream.accounts()
		if len(accounts) != 1 || !strings.Contains(upstream.sentBodies()[0], ":streamGenerateContent") {
			t.Fatalf("long=%v：应经 Build 只发一次：%v", long, accounts)
		}
		if !progressLogged(service, "回答已完整（完成帧 stop），之后流尾报错，按正常完成 | 错误=") || progressLogged(service, "函数调用之后") {
			t.Fatalf("long=%v：应写独立的 WARN: %v", long, serviceLogMessages(service.requests))
		}
		scope := aistudio.ChannelCooldownScope(aistudio.ChannelBuild, testRuntimeModel)
		if _, _, cooling := modelCooldownUntil(t, service.pool, accounts[0], scope); !cooling {
			t.Fatalf("long=%v：流尾 429 应写 Build 通道的额度冷却: %v", long, serviceLogMessages(service.requests))
		}
		service.pool.WaitBackground()
		if _, _, cooling := modelCooldownUntil(t, service.pool, accounts[0], scope); !cooling {
			t.Fatalf("long=%v：完成 chunk 之后流尾报错的结束不应算模型资格验证成功、清掉刚写回的冷却", long)
		}
		if long != progressLogged(service, fmt.Sprintf(longOutputBuildNote, "long-")) {
			t.Fatalf("long=%v：经 Build 发送的说明: %v", long, serviceLogMessages(service.requests))
		}
		if active := upstream.longOutputActive(); len(active) != 1 || active[0] != long || service.pool.LongOutputActive(accounts[0]) {
			t.Fatalf("long=%v：发送时的续写租约标记 = %v，结束后 = %v", long, active, service.pool.LongOutputActive(accounts[0]))
		}
	}
}

// TestBuildFullOutputEndToEnd 号池里 Playground 都在冷却、Build 可用：OpenAI Chat 与 Gemini 两种入口（流式与非流式）的 full- 请求在 Build 上同样扣住、
// 续写与一次性交付（流式代理调用与只限付费权益的模型的单次代理调用各一）：第一轮没写完（流式为流结束前没有完成 chunk，单次调用为响应里没有
// finishReason）、救援轮写完时客户端收到合并后的全文、只有一个正常结束与一份用量；救援轮发送时上游 504 救不回时按“没写完”结束并带真实原因。
// 各轮都经 Build 发送（Gemini API 格式、带结束标记规则），时间线写“经 Build 通道发送：自动续写与抗截断照常进行”；只带 full- 的请求不把租约标记为
// 服务 long- 请求（总时长不重新计算，排空超时保持普通请求的上限）
func TestBuildFullOutputEndToEnd(t *testing.T) {
	for _, unary := range []bool{false, true} {
		broken, done := buildStreamOf([]string{"第一轮写到一半，"}, "", "", false), buildStreamOf([]string{"救援轮接着写完。\n[[END]]"}, "STOP", "", false)
		method := ":streamGenerateContent"
		if unary {
			broken, done, method = buildUnaryOf([]string{"第一轮写到一半，"}, ""), buildUnaryOf([]string{"救援轮接着写完。\n[[END]]"}, "STOP"), ":generateContent"
		}
		for _, test := range []struct {
			name     string
			streams  []string
			errs     map[int]error
			calls    int
			text     string
			finish   map[string]string
			provider string
		}{
			{
				name: "救回", streams: []string{broken, done}, calls: 2, text: "第一轮写到一半，救援轮接着写完。",
				finish: map[string]string{"chat": `"finish_reason":"stop"`, "gemini": `"finishReason":"STOP"`},
			},
			{
				name: "救不回", streams: []string{broken}, calls: 2, text: "第一轮写到一半，",
				errs:   map[int]error{1: &aistudio.RPCError{Method: "ProxyStreamedCall", StatusCode: http.StatusGatewayTimeout, Code: 4, Message: "Deadline expired before operation could complete."}},
				finish: map[string]string{"chat": `"finish_reason":"length"`, "gemini": `"finishReason":"MAX_TOKENS"`}, provider: "interrupted",
			},
		} {
			for _, endpoint := range fullProtocolEndpoints() {
				format := strings.TrimSuffix(endpoint.name, "-stream")
				if format != "chat" && format != "gemini" {
					continue
				}
				t.Run(fmt.Sprintf("%s/unary=%v/%s", test.name, unary, endpoint.name), func(t *testing.T) {
					upstream := &longRuntimeUpstream{streams: test.streams, errs: test.errs}
					service := buildProtocolService(t, upstream, unary)
					upstream.pool = service.pool
					admin := &accessLogCapture{}
					recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, endpoint.path, endpoint.body)
					body := recorder.Body.String()
					if recorder.Code != http.StatusOK || len(entries) != 1 {
						t.Fatalf("状态 %d，访问日志 %d 条: %s: %v", recorder.Code, len(entries), body, serviceLogMessages(service.requests))
					}
					sent := upstream.sentBodies()
					if len(sent) != test.calls {
						t.Fatalf("上游收到 %d 次请求，期望 %d 次: %s", len(sent), test.calls, body)
					}
					for index, request := range sent {
						if !strings.Contains(request, method) || !strings.Contains(request, "Completion marker:") {
							t.Fatalf("第 %d 次请求应经 Build 发送（%s）、带结束标记规则: %.300s", index+1, method, request)
						}
					}
					if got := protocolText(t, endpoint.name, body); got != test.text {
						t.Fatalf("正文 = %q，期望合并后的 %q: %s", got, test.text, body)
					}
					if count := strings.Count(body, test.finish[format]); count != 1 {
						t.Fatalf("结束写法 %s 出现 %d 次，期望一次: %s", test.finish[format], count, body)
					}
					wantProvider := 0
					if test.provider != "" && format == "chat" {
						wantProvider = 1
					}
					if count := strings.Count(body, `"provider_finish_reason":"`+test.provider+`"`); count != wantProvider || strings.Count(body, `"provider_finish_reason"`) != wantProvider {
						t.Fatalf("provider_finish_reason 出现 %d 次，期望 %d 次: %s", count, wantProvider, body)
					}
					if flags := "," + entries[0].RequestFlags + ","; !strings.Contains(flags, ",full,") {
						t.Fatalf("请求标志 = %q，期望记 full", entries[0].RequestFlags)
					}
					if !progressLogged(service, fmt.Sprintf(longOutputBuildNote, "full-")) {
						t.Fatalf("应写经 Build 发送的说明: %v", serviceLogMessages(service.requests))
					}
					if active := upstream.longOutputActive(); len(active) != test.calls || slices.Contains(active, true) {
						t.Fatalf("只带 full- 的请求不应标记续写租约：%v", active)
					}
				})
			}
		}
	}
}
