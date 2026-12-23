package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 不带前缀的请求按官网分段续写（见 aistudio.PlainOfficialCandidate）在生成服务这一侧的测试：有官网续写能力（能力码 91）的模型经 Playground 发送、客户端最大输出
// 超过 32768 时，真实的 aistudio.Client 接在假上游上分两轮写完，经公开协议入口交给客户端；生成服务照抗截断关闭的 long- 的做法写每轮进度、处理第二轮起
// 失败时的账号状态与本服务的期限

// plainOfficialModelID 为测试模型（目录单轮上限 32768、能力码 91）
const plainOfficialModelID = "plain-official-test"

var plainOfficialAccounts = []string{"alice@example.com", "bob@example.com"}

// plainOfficialService 返回接在 upstream（按调用顺序返回响应）上的生成服务：两个账号，目录里只有 plainOfficialModelID（支持函数声明），MIN_OUTPUT_TOKENS 为
// 60000（原来的默认值，运营者自己调高时照样生效）。与正式运行一样经 PooledService 发送（在那里建立工具约束等）
func plainOfficialService(t *testing.T, upstream *longRuntimeUpstream) *trackedService {
	t.Helper()
	return plainOfficialServiceSingle(t, upstream, 32768)
}

// plainOfficialServiceSingle 同 plainOfficialService，目录的单轮上限为 single
func plainOfficialServiceSingle(t *testing.T, upstream *longRuntimeUpstream, single int) *trackedService {
	t.Helper()
	upstream.literal = true
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	row := catalogTestRow(plainOfficialModelID, 0.7)
	row[6], row[64], row[82] = single, []int{1, 10, 12, 25, 52, 91}, nil
	data, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, row)))
	if err != nil {
		t.Fatal(err)
	}
	service, pool := firstEventTestService(t, client, 0, plainOfficialAccounts...)
	pooled, err := aistudio.NewPooledService(pool, client)
	if err != nil {
		t.Fatal(err)
	}
	service.service, upstream.pool = pooled, pool
	models := []aistudio.Model{{
		ID: plainOfficialModelID, Name: plainOfficialModelID, Methods: []string{"generateContent"},
		Capabilities: map[string]bool{"chat_model": true, "function_declarations": true},
	}}
	for _, account := range plainOfficialAccounts {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
		if err := pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	service.setLongOutput(true, 262144)
	service.minOutputTokens.Store(60000)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	return service
}

// plainOfficialFrames 为一轮 GenerateContent 流：一段正文，以 code 结束、带续写 token（空为不带），用量为输入 100、正文 output
func plainOfficialFrames(text string, code int, token string, output int64) string {
	candidate := fmt.Sprintf(`[null,%d`, code)
	if token != "" {
		candidate += `,null,null,null,null,null,null,"` + token + `"`
	}
	return `[[` + longTextOnlyFrame(text) + `,` + fmt.Sprintf(`[[%s]],null,[100,%d,%d]]`, candidate, output, 100+output) + `]]`
}

// plainOfficialSent 为一次发送里与分段有关的各项：最大输出、field 46、根 field 11 与续写 token（根 field 17），没有的项为 nil
type plainOfficialSent struct{ max, field46, field11, token any }

// plainOfficialSends 读出各次发送
func plainOfficialSends(t *testing.T, upstream *longRuntimeUpstream) []plainOfficialSent {
	t.Helper()
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	var sends []plainOfficialSent
	for _, raw := range upstream.requests {
		var root []any
		if err := json.Unmarshal([]byte(raw), &root); err != nil {
			t.Fatal(err)
		}
		at := func(list []any, index int) any {
			if len(list) > index {
				return list[index]
			}
			return nil
		}
		config, _ := root[3].([]any)
		sends = append(sends, plainOfficialSent{max: at(config, 3), field46: at(config, 45), field11: at(root, 10), token: at(root, 16)})
	}
	return sends
}

// plainOfficialSegments 为最大输出 60000 时的两次发送
var plainOfficialSegments = []plainOfficialSent{
	{max: float64(32768), field46: float64(1)}, {max: float64(60000), field46: float64(1), token: "tok-1"},
}

func samePlainOfficialSends(got, want []plainOfficialSent) bool {
	return fmt.Sprint(got) == fmt.Sprint(want)
}

// plainOfficialPost 经公开协议入口发一个请求，返回响应与它的访问日志
func plainOfficialPost(t *testing.T, service *trackedService, path, body string) (int, string, api.AccessLog) {
	t.Helper()
	admin := &accessLogCapture{}
	recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), admin, path, body)
	if len(entries) != 1 {
		t.Fatalf("访问日志 %d 条，期望 1 条", len(entries))
	}
	return recorder.Code, recorder.Body.String(), entries[0]
}

// plainOfficialEndpoint 为一种入口：body 的参数为最大输出的 JSON 片段（没给时为空）
type plainOfficialEndpoint struct {
	name, path, key string
	body            func(limit string) string
}

var plainOfficialEndpoints = []plainOfficialEndpoint{
	{name: "chat", path: "/v1/chat/completions", key: "max_tokens", body: func(limit string) string {
		return `{"model":"` + plainOfficialModelID + `","messages":[{"role":"user","content":"hi"}]` + limit + `}`
	}},
	{name: "chat-stream", path: "/v1/chat/completions", key: "max_completion_tokens", body: func(limit string) string {
		return `{"model":"` + plainOfficialModelID + `","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]` + limit + `}`
	}},
	{name: "responses", path: "/v1/responses", key: "max_output_tokens", body: func(limit string) string {
		return `{"model":"` + plainOfficialModelID + `","input":"hi"` + limit + `}`
	}},
	{name: "responses-stream", path: "/v1/responses", key: "max_output_tokens", body: func(limit string) string {
		return `{"model":"` + plainOfficialModelID + `","stream":true,"input":"hi"` + limit + `}`
	}},
	{name: "anthropic", path: "/v1/messages", key: "max_tokens", body: func(limit string) string {
		return `{"model":"` + plainOfficialModelID + `","messages":[{"role":"user","content":"hi"}]` + limit + `}`
	}},
	{name: "anthropic-stream", path: "/v1/messages", key: "max_tokens", body: func(limit string) string {
		return `{"model":"` + plainOfficialModelID + `","stream":true,"messages":[{"role":"user","content":"hi"}]` + limit + `}`
	}},
	{name: "gemini", path: "/v1beta/models/" + plainOfficialModelID + ":generateContent", key: "maxOutputTokens", body: func(limit string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"candidateCount":1` + limit + `}}`
	}},
	{name: "gemini-stream", path: "/v1beta/models/" + plainOfficialModelID + ":streamGenerateContent?alt=sse", key: "maxOutputTokens", body: func(limit string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{"candidateCount":1` + limit + `}}`
	}},
	{name: "interactions", path: "/v1beta/interactions", key: "max_output_tokens", body: func(limit string) string {
		return `{"model":"` + plainOfficialModelID + `","input":"hi","generation_config":{"temperature":0.7` + limit + `}}`
	}},
	{name: "interactions-stream", path: "/v1beta/interactions", key: "max_output_tokens", body: func(limit string) string {
		return `{"model":"` + plainOfficialModelID + `","stream":true,"input":"hi","generation_config":{"temperature":0.7` + limit + `}}`
	}},
}

// plainOfficialFinish 为各格式按长度结束的写法
var plainOfficialFinish = map[string]string{
	"chat": `"finish_reason":"length"`, "anthropic": `"stop_reason":"max_tokens"`, "responses": "incomplete/max_output_tokens",
	"gemini": `"finishReason":"MAX_TOKENS"`, "interactions": `"status":"incomplete"`,
}

// plainOfficialUsage 为各格式交给客户端的输出 token 的写法（%d 为 token 数）
var plainOfficialUsage = map[string]string{
	"chat": `"completion_tokens":%d,`, "anthropic": `"output_tokens":%d`, "responses": `"output_tokens":%d,`,
	"gemini": `"candidatesTokenCount":%d,`, "interactions": `"total_output_tokens":%d,`,
}

// checkPlainOfficialReply 核对客户端收到的回复：正文、按长度结束（只有一次）、合并后的输出 token，不带 provider_finish_reason 与中断说明
func checkPlainOfficialReply(t *testing.T, endpoint, body, text string, output int64) {
	t.Helper()
	if got := protocolText(t, endpoint, body); got != text {
		t.Fatalf("正文 = %q，期望 %q: %s", got, text, body)
	}
	format := strings.TrimSuffix(endpoint, "-stream")
	if format == "responses" {
		if finishes := responsesFinishes(t, endpoint, body); len(finishes) != 1 || finishes[0] != plainOfficialFinish[format] {
			t.Fatalf("结束 = %q，期望一个 %q: %s", finishes, plainOfficialFinish[format], body)
		}
	} else if count := strings.Count(body, plainOfficialFinish[format]); count != 1 {
		t.Fatalf("结束写法 %s 出现 %d 次，期望一次: %s", plainOfficialFinish[format], count, body)
	}
	if want := fmt.Sprintf(plainOfficialUsage[format], output); !strings.Contains(body, want) {
		t.Fatalf("用量里没有 %s: %s", want, body)
	}
	if strings.Contains(body, "provider_finish_reason") || strings.Contains(body, "finishMessage") {
		t.Fatalf("不应附真实原因: %s", body)
	}
}

// TestPlainOfficialEndpoints 五种入口 × 流式与非流式：最大输出 60000 时分两段（32768、累计 60000，带 field 46 与续写 token），客户端收到一条连续的回复、
// 60000 个输出 token、按长度结束，请求日志每轮一行，访问日志记轮数与 extended；32768 与没给时只发一轮、编码与原先相同、不写续写的日志，
// 客户端照旧收到 32768 个 token
func TestPlainOfficialEndpoints(t *testing.T) {
	plain := []plainOfficialSent{{max: float64(32768), field11: float64(1)}}
	for _, endpoint := range plainOfficialEndpoints {
		for _, limit := range []string{"60000", "32768", ""} {
			if limit == "" && strings.HasPrefix(endpoint.name, "anthropic") {
				// Anthropic 必须给 max_tokens（没给时本地 400，不发上游）
				continue
			}
			t.Run(endpoint.name+"/"+limit, func(t *testing.T) {
				upstream := &longRuntimeUpstream{streams: []string{
					plainOfficialFrames("第一段的正文，", 2, "tok-1", 32768), plainOfficialFrames("第二段写到上限", 2, "tok-2", 27232),
				}}
				service := plainOfficialService(t, upstream)
				field := ""
				if limit != "" {
					field = fmt.Sprintf(`,%q:%s`, endpoint.key, limit)
				}
				status, body, entry := plainOfficialPost(t, service, endpoint.path, endpoint.body(field))
				if status != http.StatusOK {
					t.Fatalf("状态 %d: %s", status, body)
				}
				sends, progress := plainOfficialSends(t, upstream), progressMessages(service, "自动续写")
				if limit != "60000" {
					if !samePlainOfficialSends(sends, plain) || len(progress) != 0 || entry.Rounds > 1 || entry.Recovery != "" {
						t.Fatalf("应与原先相同：上游 %+v，进度 %q，访问日志 轮数=%d recovery=%q", sends, progress, entry.Rounds, entry.Recovery)
					}
					checkPlainOfficialReply(t, endpoint.name, body, "第一段的正文，", 32768)
					return
				}
				if !samePlainOfficialSends(sends, plainOfficialSegments) {
					t.Fatalf("上游 %+v，期望 %+v", sends, plainOfficialSegments)
				}
				if accounts := upstream.accounts(); accounts[0] != accounts[1] {
					t.Fatalf("各轮账号 = %v，期望同一账号", accounts)
				}
				checkPlainOfficialReply(t, endpoint.name, body, "第一段的正文，第二段写到上限", 60000)
				if want := []string{
					"INFO 自动续写 | 第 1 轮结束 | 方式=官网续写 | 本轮结束原因=max_tokens | 本轮输入=100 | 本轮输出=32768 | 累计输出=32768 | 总上限=60000 | 下一步=第 2 轮",
					"INFO 自动续写 | 第 2 轮结束 | 方式=官网续写 | 本轮结束原因=max_tokens | 本轮输入=100 | 本轮输出=27232 | 累计输出=60000 | 总上限=60000 | 下一步=结束（上游结束）",
				}; fmt.Sprint(progress) != fmt.Sprint(want) {
					t.Fatalf("进度 = %q\n期望 %q", progress, want)
				}
				if entry.Rounds != 2 || entry.Recovery != "extended:extend" || entry.MaxOutputTokens != "60000" || strings.Contains(entry.RequestFlags, "long") {
					t.Fatalf("访问日志 轮数=%d recovery=%q 最大输出=%q 标志=%q", entry.Rounds, entry.Recovery, entry.MaxOutputTokens, entry.RequestFlags)
				}
				for _, text := range []string{"前缀", "不自动续写", "抗截断"} {
					if progressLogged(service, text) {
						t.Fatalf("不带前缀的请求不应写 %q: %v", text, serviceLogMessages(service.requests))
					}
				}
			})
		}
	}
}

// TestPlainOfficialTotalCap 客户端最大输出超过 65536 时按 65536 分两段发送：上游还要求续写也不再发，客户端按长度结束；请求日志在发送前写一行，访问日志写实际的
// 总上限（request.started 在选号之前写，只有客户端的值），诊断脚本从这一栏取出的就是总上限。恰好 65536 时不写。LONG_OUTPUT_MAX_TOKENS 不影响普通请求
func TestPlainOfficialTotalCap(t *testing.T) {
	const note = "INFO 客户端最大输出 %s 超过普通请求的总上限 65536，按 65536 分段发送"
	want := []plainOfficialSent{{max: float64(32768), field46: float64(1)}, {max: float64(65536), field46: float64(1), token: "tok-1"}}
	for _, endpoint := range plainOfficialEndpoints {
		for _, limit := range []string{"65536", "65537", "1048576"} {
			for _, longTotal := range []int{0, 262144} {
				t.Run(fmt.Sprintf("%s/%s/%d", endpoint.name, limit, longTotal), func(t *testing.T) {
					upstream := &longRuntimeUpstream{streams: []string{
						plainOfficialFrames("第一段的正文，", 22, "tok-1", 32768), plainOfficialFrames("第二段写到上限", 22, "tok-2", 32768),
						plainOfficialFrames("不应再发", 1, "", 20),
					}}
					service := plainOfficialService(t, upstream)
					service.setLongOutput(true, longTotal)
					admin := &outputLimitAdmin{}
					recorder, entries := postFallbackTo(t, api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin}), &admin.accessLogCapture,
						endpoint.path, endpoint.body(fmt.Sprintf(`,%q:%s`, endpoint.key, limit)))
					if recorder.Code != http.StatusOK || len(entries) != 1 || len(admin.started) != 1 {
						t.Fatalf("状态 %d，访问日志 %d 条: %s", recorder.Code, len(entries), recorder.Body)
					}
					if sends := plainOfficialSends(t, upstream); !samePlainOfficialSends(sends, want) {
						t.Fatalf("上游 %+v，期望 %+v", sends, want)
					}
					checkPlainOfficialReply(t, endpoint.name, recorder.Body.String(), "第一段的正文，第二段写到上限", 65536)
					logged, notes := limit, []string(nil)
					if limit != "65536" {
						logged, notes = limit+"，已封顶到 65536", []string{fmt.Sprintf(note, limit)}
					}
					entry := entries[0]
					if entry.MaxOutputTokens != logged || admin.started[0].MaxOutputTokens != limit || outputLimitDiag(entry.MaxOutputTokens) != 65536 {
						t.Fatalf("最大输出一栏 = %q（开始 %q），期望 %q（开始 %q）", entry.MaxOutputTokens, admin.started[0].MaxOutputTokens, logged, limit)
					}
					if lines := progressMessages(service, "客户端最大输出"); fmt.Sprint(lines) != fmt.Sprint(notes) {
						t.Fatalf("请求日志 = %q，期望 %q", lines, notes)
					}
					if entry.Rounds != 2 || entry.FinishReason != "max_tokens" || !progressLogged(service, "总上限=65536 | 下一步=结束（达到输出总上限）") {
						t.Fatalf("访问日志 轮数=%d 结束=%q: %v", entry.Rounds, entry.FinishReason, serviceLogMessages(service.requests))
					}
				})
			}
		}
	}
}

// TestPlainOfficialSingleRound 第一段就写完时只发一轮，仍写一行“第 1 轮结束”（这次按官网编码发送的唯一痕迹），访问日志轮数为 1、没有 recovery
func TestPlainOfficialSingleRound(t *testing.T) {
	upstream := &longRuntimeUpstream{streams: []string{plainOfficialFrames("短回答", 1, "", 20)}}
	service := plainOfficialService(t, upstream)
	status, body, entry := plainOfficialPost(t, service, plainOfficialEndpoints[0].path, plainOfficialEndpoints[0].body(`,"max_tokens":60000`))
	if status != http.StatusOK || protocolText(t, "chat", body) != "短回答" || !strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("状态 %d: %s", status, body)
	}
	if sends := plainOfficialSends(t, upstream); !samePlainOfficialSends(sends, plainOfficialSegments[:1]) {
		t.Fatalf("上游 %+v", sends)
	}
	const want = "INFO 自动续写 | 第 1 轮结束 | 方式=官网续写 | 本轮结束原因=stop | 本轮输入=100 | 本轮输出=20 | 累计输出=20 | 总上限=60000 | 下一步=结束（上游结束）"
	if progress := progressMessages(service, "自动续写"); len(progress) != 1 || progress[0] != want || entry.Rounds != 1 || entry.Recovery != "" {
		t.Fatalf("进度 = %q，访问日志 轮数=%d recovery=%q", progress, entry.Rounds, entry.Recovery)
	}
}

// TestPlainOfficialPrefixDisabled 前缀被开关去掉、按普通请求处理的请求（LONG_OUTPUT_ENABLED=false 的 long-、ANTI_TRUNCATION_ENABLED=false 的 full-、两个都关的
// long-full-）与不带前缀的请求一样按官网分段：两轮的请求体相同，照旧写一行“已关闭，按普通请求处理”；抗截断关闭的 long- 在同样的上限下也相同
func TestPlainOfficialPrefixDisabled(t *testing.T) {
	run := func(t *testing.T, prefix string, long, antiTruncation bool) (*trackedService, []string, api.AccessLog) {
		t.Helper()
		upstream := &longRuntimeUpstream{streams: []string{
			plainOfficialFrames("第一段的正文，", 2, "tok-1", 32768), plainOfficialFrames("第二段写到上限", 2, "tok-2", 27232),
		}}
		service := plainOfficialService(t, upstream)
		// 抗截断关闭的 long- 按总上限（LONG_OUTPUT_MAX_TOKENS）写，设成与客户端的值相同才与普通请求发同样的请求
		service.setLongOutput(long, 60000)
		service.setAntiTruncation(antiTruncationSettings{enabled: antiTruncation, maxRounds: aistudio.AntiTruncationDefaultRounds, wrap: true})
		body := strings.Replace(plainOfficialEndpoints[0].body(`,"max_tokens":60000`), plainOfficialModelID, prefix+plainOfficialModelID, 1)
		status, reply, entry := plainOfficialPost(t, service, plainOfficialEndpoints[0].path, body)
		if status != http.StatusOK {
			t.Fatalf("状态 %d: %s", status, reply)
		}
		checkPlainOfficialReply(t, "chat", reply, "第一段的正文，第二段写到上限", 60000)
		if sends := plainOfficialSends(t, upstream); !samePlainOfficialSends(sends, plainOfficialSegments) {
			t.Fatalf("上游 %+v", sends)
		}
		return service, append([]string(nil), upstream.requests...), entry
	}
	_, want, _ := run(t, "", true, true)
	for _, test := range []struct {
		name, prefix         string
		long, antiTruncation bool
		note                 string
	}{
		{name: "关闭 long-", prefix: "long-", antiTruncation: true, note: longOutputDisabledNote},
		{name: "关闭抗截断的 full-", prefix: "full-", long: true, note: fullOutputDisabledNote},
		{name: "两个都关的 long-full-", prefix: "long-full-", note: stackedBothDisabledNote},
		{name: "两个都关的普通请求"},
		{name: "关闭抗截断的 long-", prefix: "long-", long: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, got, entry := run(t, test.prefix, test.long, test.antiTruncation)
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("请求体 = %q\n期望与不带前缀的请求相同 %q", got, want)
			}
			if test.note != "" && progressCount(service, test.note) != 1 {
				t.Fatalf("应写一行 %q: %v", test.note, serviceLogMessages(service.requests))
			}
			if len(progressMessages(service, "INFO 自动续写 |")) != 0 || progressCount(service, "方式=官网续写") != 2 || entry.Rounds != 2 {
				t.Fatalf("应按官网分段写两行进度、轮数 2（得到 %d）: %v", entry.Rounds, serviceLogMessages(service.requests))
			}
		})
	}
}

// TestPlainOfficialRound2Quota 第二段发送或输出中途遇到额度 429：客户端拿到已写的内容与长度类结束（不是错误）；生成服务写一行原因与一行 4xx 证据（末尾“自动续写第 2 轮”），
// 给发出它的账号写这个模型的冷却，不换号
func TestPlainOfficialRound2Quota(t *testing.T) {
	first := plainOfficialFrames("第一段的正文，", 2, "tok-1", 32768)
	quota := &aistudio.RPCError{
		Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "You exceeded your current quota", RetryDelay: 2 * time.Hour,
	}
	for _, test := range []struct {
		name     string
		upstream *longRuntimeUpstream
		text     string
		reason   string
		rounds   int
	}{
		{name: "发送时", upstream: &longRuntimeUpstream{streams: []string{first}, errs: map[int]error{1: quota}}, text: "第一段的正文，",
			reason: "WARN 自动续写 | 续写第 2 轮发送失败，按 max_tokens 结束（已输出的内容完整返回） | 方式=官网续写", rounds: 1},
		{name: "流内", upstream: &longRuntimeUpstream{streams: []string{
			first, `[[` + longTextOnlyFrame("第二段半截") + `],[8,"You exceeded your current quota"]]`,
		}}, text: "第一段的正文，第二段半截", reason: "WARN 自动续写 | 续写第 2 轮输出中断，按 max_tokens 结束（已输出的内容完整返回） | 方式=官网续写", rounds: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			service := plainOfficialService(t, test.upstream)
			status, body, entry := plainOfficialPost(t, service, plainOfficialEndpoints[0].path, plainOfficialEndpoints[0].body(`,"max_tokens":60000`))
			if status != http.StatusOK || protocolText(t, "chat", body) != test.text || strings.Count(body, `"finish_reason":"length"`) != 1 ||
				!strings.Contains(body, `"prompt_tokens":100,`) || strings.Contains(body, "provider_finish_reason") {
				t.Fatalf("状态 %d: %s", status, body)
			}
			accounts := test.upstream.accounts()
			if len(accounts) != 2 || accounts[0] != accounts[1] || entry.Rounds != test.rounds {
				t.Fatalf("各轮账号 = %v，访问日志轮数 %d", accounts, entry.Rounds)
			}
			evidence := progressMessages(service, "上游返回 4xx")
			if lines := progressMessages(service, "自动续写 | 续写第 2 轮"); len(lines) != 1 || !strings.HasPrefix(lines[0], test.reason) ||
				len(evidence) != 1 || !strings.HasSuffix(evidence[0], "| 自动续写第 2 轮") {
				t.Fatalf("进度 = %q，证据 = %q: %v", lines, evidence, serviceLogMessages(service.requests))
			}
			service.pool.WaitBackground()
			for _, account := range plainOfficialAccounts {
				if cooling := service.pool.AccountCoolingDown(account, plainOfficialModelID); cooling != (account == accounts[0]) {
					t.Fatalf("账号 %s 冷却 = %v，期望只有发出它的 %s 冷却: %v", account, cooling, accounts[0], serviceLogMessages(service.requests))
				}
			}
		})
	}
}

// TestPlainOfficialRoundDeadlines 第二段起本服务的期限到期只结束这一段，请求按 max_tokens 正常完成、保留已写内容，与抗截断关闭的 long- 相同（见
// TestLegacyLongOutputRuntimeRoundDeadlines）：第二段发送后没有响应头、写出一段后停住（首事件后空闲期限 300ms）、一直有字节却没有新的事件直到总时长上限
// （决定发第二段时从此刻重新计算）。中断记录按“本服务期限到期”、延长轮记。每个子测试在自己的 synctest 气泡里按假时钟走
func TestPlainOfficialRoundDeadlines(t *testing.T) {
	partial := `[[` + longTextOnlyFrame("第二段半截") + `,`
	for _, test := range []struct {
		name     string
		upstream *longRuntimeUpstream
		total    time.Duration
		text     string
		reason   string
		elapsed  time.Duration
		records  int
	}{
		{name: "发送后没有响应头", upstream: &longRuntimeUpstream{delays: map[int]time.Duration{1: 3 * time.Second}}, total: 10 * time.Second, text: "第一段的正文，",
			reason: "续写第 2 轮被本服务结束（本服务首事件后空闲期限 300ms 到期），按 max_tokens 结束（已输出的内容完整返回）", elapsed: 300 * time.Millisecond},
		{name: "写出一段后停住", upstream: &longRuntimeUpstream{bodies: map[int]func() io.ReadCloser{1: stallingBody(partial)}}, total: 10 * time.Second,
			text: "第一段的正文，第二段半截", reason: "续写第 2 轮被本服务结束（本服务首事件后空闲期限 300ms 到期）", elapsed: 300 * time.Millisecond, records: 1},
		{name: "这一段的总时长上限", upstream: &longRuntimeUpstream{bodies: map[int]func() io.ReadCloser{1: tricklingBody(partial, 50*time.Millisecond)}},
			total: 900 * time.Millisecond, text: "第一段的正文，第二段半截", reason: "续写第 2 轮被本服务结束（本服务总时长上限 900ms 到期）",
			elapsed: 900 * time.Millisecond, records: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				test.upstream.streams = []string{plainOfficialFrames("第一段的正文，", 22, "tok-1", 32768)}
				service := plainOfficialService(t, test.upstream)
				states := watchRequestStates(t, service)
				gc := newGenerateContext(service.lifecycle, time.Now(), 300*time.Millisecond, test.total)
				request := deadlineRequest("req-plain-official")
				limit := int64(60000)
				request.Model, request.Config.MaxOutputTokens = plainOfficialModelID, &limit
				result := runDeadlineRequest(t, service, states, request, gc)
				outcome := summarizeLongRound(result)
				if result.err != nil || result.errEvents != 0 || result.state != "completed" || outcome.text != test.text ||
					outcome.finish != "max_tokens" || outcome.usages != 1 || outcome.outputs < 32768 {
					t.Fatalf("err=%v state=%s %+v: %v", result.err, result.state, outcome, serviceLogMessages(service.requests))
				}
				if elapsed := result.endedAt.Sub(result.startedAt); elapsed != test.elapsed {
					t.Fatalf("用时 %s（假时钟），期望 %s", elapsed, test.elapsed)
				}
				if progressCount(service, test.reason) != 1 || progressLogged(service, "本服务期限截断") {
					t.Fatalf("应写一行 %q: %v", test.reason, serviceLogMessages(service.requests))
				}
				if count := progressCount(service, "中断记录 | 第 2 次 | 阶段=延长轮 | 原因=本服务期限到期 | 已交出=是 |"); count != test.records ||
					progressCount(service, "中断记录 |") != test.records {
					t.Fatalf("中断记录 %d 行，期望 %d 行: %v", count, test.records, serviceLogMessages(service.requests))
				}
				if active := test.upstream.longOutputActive(); len(active) != 2 || active[0] || !active[1] {
					t.Fatalf("各轮发送时的续写租约标记 = %v，期望从第二轮起", active)
				}
				assertLeasesReleased(t, service.pool)
			})
		})
	}
}
