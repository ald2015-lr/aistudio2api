package app

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 自动打开内置工具第三段经公开协议入口与生成服务的测试（docs/auto-tools.md 10.G1b、10.H 的生成服务部分、10.I 中 long-/full- 的兜底场景）：上游因自动工具报错时
// 的退路（400 与能认出是搜索额度的 429 去掉自动工具同账号重发一次，搜索额度 429 不交给生成服务、不冷却账号）、分不清原因的 429/5xx 照原规则冷却与换号但
// 本请求停用自动工具（之后的账号不带自动工具）、带额度指标的模型额度 429 与过载照原规则不停用；long-/full- 在五种入口上的兜底。假上游，不联网

// 上游错误（生成服务一侧，与 aistudio 包的测试同一写法）
func autoBare429() *aistudio.RPCError {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
}

func autoTextQuota429() *aistudio.RPCError {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8,
		Message: "You exceeded your current quota, please check your plan and billing details."}
}

func autoInternal500() *aistudio.RPCError {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13, Message: "Internal error encountered."}
}

func autoOverload503() *aistudio.RPCError {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14, Message: "This model is currently experiencing high demand."}
}

func autoRejected400() *aistudio.RPCError {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusBadRequest, Code: 3, Message: "Request contains an invalid argument."}
}

func autoSearchQuota429() *aistudio.RPCError {
	return &aistudio.RPCError{
		Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota).",
		Metadata: map[string]string{"quota_metric": "generativelanguage.googleapis.com/search_grounding_requests", "quota_limit": "SearchGroundingPerDay"},
	}
}

func autoGroundingText429() *aistudio.RPCError {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Quota exceeded for Grounding with Google Search requests."}
}

const (
	autoCodeWire     = `null,[[[]]],null`
	autoL10Prefix    = "自动打开内置工具 | 带自动工具的发送遇到 HTTP "
	autoL10Suffix    = "（分不清是否由自动工具引起）：照原规则处理，本请求之后不再自动打开内置工具"
	autoL7Search400  = "自动打开内置工具 | 上游拒绝了带自动工具的请求（HTTP 400），去掉 google_search 原样重发"
	autoL7Quota      = "自动打开内置工具 | 上游拒绝了带自动工具的请求（搜索额度 HTTP 429），去掉 google_search 原样重发"
	autoL8Prefix     = "自动打开内置工具 | 去掉自动工具后上游接受：test-model（Playground）暂不自动打开内置工具（至 "
	autoL5Marker     = "自动打开内置工具 | 思考先扣住"
	autoSearchPrompt = `{"model":"test-model","messages":[{"role":"user","content":"网络搜索最新新闻"}]}`
)

// autoCooldownReasons 返回账号当前生效的冷却（键与原因，不含到期时刻）
func autoCooldownReasons(service *trackedService) map[string][]string {
	reasons := map[string][]string{}
	for _, status := range service.pool.Status() {
		for key, cooldown := range status.Cooldowns {
			reasons[status.ID] = append(reasons[status.ID], key+"="+cooldown.Reason)
		}
		slices.Sort(reasons[status.ID])
	}
	return reasons
}

// autoUpstreamRun 为一次经 OpenAI Chat 入口的运行结果
type autoUpstreamRun struct {
	code     int
	text     string
	bodies   []string
	accounts []string
	flags    string
	service  *trackedService
}

// autoUpstreamPost 以 mode 建生成服务，按 streams/errs 准备上游，经 OpenAI Chat 入口发 body
func autoUpstreamPost(t *testing.T, mode string, streams []string, errs map[int]error, body string) autoUpstreamRun {
	t.Helper()
	upstream := &autoToolsEntryUpstream{streams: streams, errs: errs}
	service := autoToolsEntryService(t, upstream, mode)
	recorder, bodies, entries := autoToolsPost(t, service, upstream, "/v1/chat/completions", body)
	_, accounts := upstream.sent()
	run := autoUpstreamRun{code: recorder.Code, text: recorder.Body.String(), bodies: bodies, accounts: accounts, service: service}
	if len(entries) == 1 {
		run.flags = entries[0].RequestFlags
	}
	return run
}

// TestAutoToolsUnclearErrorSwitch 见 docs/auto-tools.md 10.H7 的生成服务部分：提前开的请求第一次发送遇到分不清原因的错误（裸限流 429、只靠文案判出的
// 额度 429、发送阶段 500）：生成服务照原规则冷却、换号（发送次数、账号顺序、状态码与冷却写法都与 off 下同样错误时相同），写 L10、补 auto_off，换号后的
// 尝试不带任何自动工具。对照：带 quota_metric 的模型额度 429、过载 503 照原规则处理且不停用（换号后的尝试照常提前开，不写 L10、没有 auto_off）
func TestAutoToolsUnclearErrorSwitch(t *testing.T) {
	answer := autoGoldenStream(autoGoldenSources, autoGoldenStop)
	for _, test := range []struct {
		name    string
		err     *aistudio.RPCError
		disable bool
	}{
		{"裸限流 429", autoBare429(), true},
		{"只靠文案判出的额度 429", autoTextQuota429(), true},
		{"发送阶段 500", autoInternal500(), true},
		{"模型额度 429", autoQuotaError(), false},
		{"过载 503", autoOverload503(), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			early := autoUpstreamPost(t, "early", []string{"", answer, answer}, map[int]error{0: test.err}, autoSearchPrompt)
			off := autoUpstreamPost(t, "off", []string{"", answer, answer}, map[int]error{0: test.err}, autoSearchPrompt)
			if early.code != off.code || len(early.bodies) != len(off.bodies) || strings.Join(early.accounts, ",") != strings.Join(off.accounts, ",") {
				t.Fatalf("生成服务的处理应与 off 相同：early %d %v / off %d %v", early.code, early.accounts, off.code, off.accounts)
			}
			if a, b := autoCooldownReasons(early.service), autoCooldownReasons(off.service); len(a) != len(b) || strings.Join(a["alice@example.com"], ";") != strings.Join(b["alice@example.com"], ";") ||
				strings.Join(a["bob@example.com"], ";") != strings.Join(b["bob@example.com"], ";") {
				t.Fatalf("冷却写法应与 off 相同：early %v / off %v", a, b)
			}
			if len(early.bodies) == 0 || !strings.Contains(early.bodies[0], autoSearchWire) {
				t.Fatalf("第一次发送应提前开：%v", early.bodies)
			}
			for index, body := range early.bodies[1:] {
				if strings.Contains(body, autoSearchWire) == test.disable {
					t.Fatalf("第 %d 次发送带搜索=%v，期望 %v", index+2, strings.Contains(body, autoSearchWire), !test.disable)
				}
			}
			lines := autoFallbackLogs(early.service, autoL10Prefix)
			switch {
			case test.disable:
				want := autoL10Prefix + strconv.Itoa(test.err.StatusCode) + autoL10Suffix
				if len(lines) != 1 || lines[0] != want || !strings.HasSuffix(early.flags, ",auto_off") {
					t.Fatalf("应写 L10 并补 auto_off：%q，标志 %s", lines, early.flags)
				}
			case len(lines) != 0 || strings.Contains(early.flags, "auto_off"):
				t.Fatalf("与工具无关的错误不应停用：%q，标志 %s", lines, early.flags)
			}
		})
	}
}

// TestAutoToolsFallbackUnclearSwitch 见 docs/auto-tools.md 10.G1b：第 1 个账号的第 1 次发送思考 + 10 + call:google_search（非流式，思考扣住），兜底打开搜索后，
// 重新生成的那次发送遇到裸限流 429：第 1 个账号照原规则冷却，换到第 2 个账号，第 2 个账号的尝试不带任何自动工具（本请求已停用，兜底打开过的搜索也不再带），
// 写 L10、补 auto_off
func TestAutoToolsFallbackUnclearSwitch(t *testing.T) {
	run := autoUpstreamPost(t, "early", []string{
		autoGoldenStream(autoGoldenThought, autoGoldenSearch10), "", autoGoldenStream(autoGoldenText, autoGoldenStop),
	}, map[int]error{1: autoBare429()}, `{"model":"test-model","messages":[{"role":"user","content":"你好"}]}`)
	if run.code != http.StatusOK || len(run.bodies) != 3 || run.accounts[0] != run.accounts[1] || run.accounts[1] == run.accounts[2] {
		t.Fatalf("状态 %d，账号 %v，响应 %s", run.code, run.accounts, run.text)
	}
	if strings.Contains(run.bodies[0], autoSearchWire) || !strings.Contains(run.bodies[1], autoSearchWire) || strings.Contains(run.bodies[2], autoSearchWire) {
		t.Fatalf("兜底那次应带搜索，第 2 个账号不带任何自动工具：%v", run.bodies)
	}
	if strings.Contains(run.text, "先想一想") || !strings.Contains(run.text, "好的，这是回答。") {
		t.Fatalf("不应交出被放弃那次扣住的思考：%s", run.text)
	}
	if reasons := autoCooldownReasons(run.service); len(reasons[run.accounts[0]]) == 0 || len(reasons[run.accounts[2]]) != 0 {
		t.Fatalf("第 1 个账号应照原规则冷却：%v", reasons)
	}
	if lines := autoFallbackLogs(run.service, autoL10Prefix); len(lines) != 1 || lines[0] != autoL10Prefix+"429"+autoL10Suffix {
		t.Fatalf("L10 = %q", lines)
	}
	if run.flags != "no_tools,regen_search,auto_off" {
		t.Fatalf("访问日志的请求标志 = %s", run.flags)
	}
}

// TestAutoToolsSearchQuotaNoCooldown 见 docs/auto-tools.md 10.H6 的生成服务部分：能认出是搜索额度的 429（quota_metric 含 search、文案含 grounding）不交给
// 生成服务：去掉自动工具在同一账号原样重发一次，不写账号冷却、不换号，写 L7、L8，补 auto_off；这次发送只带代码执行时不算搜索额度，照情形三冷却、换号并停用
func TestAutoToolsSearchQuotaNoCooldown(t *testing.T) {
	answer := autoGoldenStream(autoGoldenText, autoGoldenStop)
	for name, err := range map[string]*aistudio.RPCError{"额度指标含 search": autoSearchQuota429(), "文案含 grounding": autoGroundingText429()} {
		run := autoUpstreamPost(t, "early", []string{"", answer}, map[int]error{0: err}, autoSearchPrompt)
		if run.code != http.StatusOK || len(run.bodies) != 2 || run.accounts[0] != run.accounts[1] || !strings.Contains(run.bodies[0], autoSearchWire) ||
			strings.Contains(run.bodies[1], autoSearchWire) {
			t.Fatalf("%s：状态 %d，账号 %v，响应 %s", name, run.code, run.accounts, run.text)
		}
		if reasons := autoCooldownReasons(run.service); len(reasons) != 0 {
			t.Fatalf("%s：搜索额度 429 不应冷却账号：%v", name, reasons)
		}
		assertLeasesReleased(t, run.service.pool)
		if lines := autoFallbackLogs(run.service, "自动打开内置工具 | 上游拒绝了"); len(lines) != 1 || lines[0] != autoL7Quota {
			t.Fatalf("%s：L7 = %q", name, lines)
		}
		if lines := autoFallbackLogs(run.service, autoL8Prefix); len(lines) != 1 {
			t.Fatalf("%s：L8 = %q", name, lines)
		}
		if run.flags != "no_tools,auto_search,auto_off" {
			t.Fatalf("%s：访问日志的请求标志 = %s", name, run.flags)
		}
	}
	// 只带代码执行：不算搜索额度（情形三）
	run := autoUpstreamPost(t, "early", []string{"", answer, answer}, map[int]error{0: autoSearchQuota429()},
		`{"model":"test-model","messages":[{"role":"user","content":"运行这段代码"}]}`)
	if run.code != http.StatusOK || len(run.bodies) != 2 || run.accounts[0] == run.accounts[1] || !strings.Contains(run.bodies[0], autoCodeWire) ||
		strings.Contains(run.bodies[1], autoCodeWire) {
		t.Fatalf("只带代码执行：状态 %d，账号 %v，请求 %v", run.code, run.accounts, run.bodies)
	}
	if reasons := autoCooldownReasons(run.service); len(reasons[run.accounts[0]]) == 0 {
		t.Fatalf("只带代码执行：应照原规则冷却第 1 个账号：%v", reasons)
	}
	if lines := autoFallbackLogs(run.service, autoL10Prefix); len(lines) != 1 || run.flags != "no_tools,auto_code,auto_off" {
		t.Fatalf("只带代码执行：L10 %q，标志 %s", lines, run.flags)
	}
}

// TestAutoToolsRejectedResend 见 docs/auto-tools.md 10.H1、H5② 的生成服务部分：提前开的请求发送阶段 400 → 去掉自动工具在同一账号原样重发、成功，写 L7、L8，
// 补 auto_off；同一服务的下一个请求在记忆期内不提前开（L2 写记忆期）。退路重发又遇裸限流 429 → 生成服务照原规则换号，新账号的尝试不带任何自动工具、
// 不扣思考（流式、命中 4.8 也不写 L5），不写 L10（退路重发已不带自动工具）
func TestAutoToolsRejectedResend(t *testing.T) {
	answer := autoGoldenStream(autoGoldenThought, autoGoldenText, autoGoldenStop)
	upstream := &autoToolsEntryUpstream{streams: []string{"", answer, answer}, errs: map[int]error{0: autoRejected400()}}
	service := autoToolsEntryService(t, upstream, "early")
	recorder, bodies, entries := autoToolsPost(t, service, upstream, "/v1/chat/completions", autoSearchPrompt)
	_, accounts := upstream.sent()
	if recorder.Code != http.StatusOK || len(bodies) != 2 || accounts[0] != accounts[1] || !strings.Contains(bodies[0], autoSearchWire) ||
		strings.Contains(bodies[1], autoSearchWire) {
		t.Fatalf("400 退路：状态 %d，账号 %v，响应 %s", recorder.Code, accounts, recorder.Body.String())
	}
	if lines := autoFallbackLogs(service, "自动打开内置工具 | 上游拒绝了"); len(lines) != 1 || lines[0] != autoL7Search400 {
		t.Fatalf("L7 = %q", lines)
	}
	if lines := autoFallbackLogs(service, autoL8Prefix); len(lines) != 1 {
		t.Fatalf("L8 = %q", lines)
	}
	if len(entries) != 1 || entries[0].RequestFlags != "no_tools,auto_search,auto_off" {
		t.Fatalf("访问日志的请求标志 = %+v", entries)
	}
	if reasons := autoCooldownReasons(service); len(reasons) != 0 {
		t.Fatalf("400 退路不应冷却账号：%v", reasons)
	}
	// 记忆期内的下一个请求：不提前开
	recorder, bodies, _ = autoToolsPost(t, service, upstream, "/v1/chat/completions", autoSearchPrompt)
	if recorder.Code != http.StatusOK || len(bodies) != 3 || strings.Contains(bodies[2], autoSearchWire) ||
		len(autoFallbackLogs(service, "自动打开内置工具 | 不提前打开 google_search：本模型在 Playground 上暂不自动打开（上游拒绝过，至 ")) != 1 {
		t.Fatalf("记忆期内不应提前开：状态 %d，请求 %v", recorder.Code, bodies)
	}

	// H5②：退路重发遇裸限流 429
	run := autoUpstreamPost(t, "early", []string{"", "", answer}, map[int]error{0: autoRejected400(), 1: autoBare429()},
		`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"网络搜索最新新闻"}]}`)
	if run.code != http.StatusOK || len(run.bodies) != 3 || run.accounts[0] != run.accounts[1] || run.accounts[1] == run.accounts[2] {
		t.Fatalf("H5②：状态 %d，账号 %v，响应 %s", run.code, run.accounts, run.text)
	}
	if !strings.Contains(run.bodies[0], autoSearchWire) || strings.Contains(run.bodies[1], autoSearchWire) || strings.Contains(run.bodies[2], autoSearchWire) {
		t.Fatalf("H5②：只有第一次发送带搜索：%v", run.bodies)
	}
	if !strings.Contains(run.text, "先想一想") || len(autoFallbackLogs(run.service, autoL5Marker)) != 0 || len(autoFallbackLogs(run.service, autoL10Prefix)) != 0 {
		t.Fatalf("H5②：新账号的尝试不应扣思考、不写 L10：%q %q", autoFallbackLogs(run.service, autoL5Marker), autoFallbackLogs(run.service, autoL10Prefix))
	}
	if run.flags != "no_tools,auto_search,auto_off" {
		t.Fatalf("H5②：访问日志的请求标志 = %s", run.flags)
	}
}

// TestAutoToolsFallbackPrefixes 见 docs/auto-tools.md 10.I（long-、full- 的兜底场景，每个入口各一，流式与非流式和 TestAutoToolsEarlyPrefixes 互补，合起来每个入口的
// 三种前缀都有流式与非流式）：提示“最新新闻”（命中 4.8、不命中提前开），第一次思考 + 10 + call:google_search，第二次带来源的回答 + 结束标记：上游发 2 次，
// 第 2 次带搜索；full- 第一次照默认用工具包裹（声明 final），兜底时去掉包裹、改用结束标记，第 2 次没有 final 声明；客户端只看到成功那次，看不到结束标记；
// 请求标志补 regen_search（full- 另有 wrap）。Interactions 入口的流式 full- 按现有规则改为边写边发（按 long-），所以它的 full- 两个测试都用非流式
func TestAutoToolsFallbackPrefixes(t *testing.T) {
	for _, entry := range []struct{ name, path, body string }{
		{"chat long-", "/v1/chat/completions", `{"model":"long-test-model","stream":true,"messages":[{"role":"user","content":"最新新闻"}]}`},
		{"chat full-", "/v1/chat/completions", `{"model":"full-test-model","stream":true,"messages":[{"role":"user","content":"最新新闻"}]}`},
		{"anthropic long-", "/v1/messages", `{"model":"long-test-model","max_tokens":8192,"messages":[{"role":"user","content":"最新新闻"}]}`},
		{"anthropic full-", "/v1/messages", `{"model":"full-test-model","stream":true,"max_tokens":8192,"messages":[{"role":"user","content":"最新新闻"}]}`},
		{"responses long-", "/v1/responses", `{"model":"long-test-model","stream":true,"input":"最新新闻"}`},
		{"responses full-", "/v1/responses", `{"model":"full-test-model","input":"最新新闻"}`},
		{"gemini long-", "/v1beta/models/long-test-model:generateContent", `{"contents":[{"role":"user","parts":[{"text":"最新新闻"}]}]}`},
		{"gemini full-", "/v1beta/models/full-test-model:streamGenerateContent?alt=sse", `{"contents":[{"role":"user","parts":[{"text":"最新新闻"}]}]}`},
		{"interactions long-", "/v1beta/interactions", `{"model":"long-test-model","input":"最新新闻","stream":true}`},
		// Interactions 入口的流式 full- 按 long- 边写边发（现有规则），这里用非流式
		{"interactions full-", "/v1beta/interactions", `{"model":"full-test-model","input":"最新新闻"}`},
	} {
		t.Run(entry.name, func(t *testing.T) {
			upstream := &autoToolsEntryUpstream{streams: []string{
				autoGoldenStream(autoGoldenThought, autoGoldenSearch10),
				autoGoldenStream(autoFallbackThought2, autoGoldenSources, `[[[[[[null,"\n[[END]]"]],"model"]]]]`, autoGoldenStop),
			}}
			service := autoToolsEntryService(t, upstream, "early")
			recorder, bodies, entries := autoToolsPost(t, service, upstream, entry.path, entry.body)
			text := recorder.Body.String()
			if recorder.Code != http.StatusOK || len(bodies) != 2 || strings.Contains(bodies[0], autoSearchWire) || !strings.Contains(bodies[1], autoSearchWire) {
				t.Fatalf("状态 %d，上游 %d 次：%v\n%s", recorder.Code, len(bodies), bodies, text)
			}
			if strings.Contains(text, "先想一想") || !strings.Contains(text, "带来源的回答") || strings.Contains(text, "[[END]]") {
				t.Fatalf("客户端只应看到成功那次、不应看到结束标记：%s", text)
			}
			full := strings.Contains(entry.name, "full-")
			if full != strings.Contains(bodies[0], `"final"`) || strings.Contains(bodies[1], `"final"`) || !strings.Contains(bodies[1], "Completion marker:") {
				t.Fatalf("full- 第一次应包裹、第 2 次去掉包裹改用结束标记；long- 不包裹：%v", bodies)
			}
			want := "no_tools,regen_search,auto_used"
			if full {
				want = "full,wrap," + want
			} else {
				want = "long," + want
			}
			if len(entries) != 1 || entries[0].RequestFlags != want {
				t.Fatalf("访问日志的请求标志 = %+v，期望 %s", entries, want)
			}
			input := "输入=已打开 google_search，已换随机后缀"
			if full {
				input = "输入=已打开 google_search，已去掉工具包裹（改用结束标记），已换随机后缀"
			}
			if lines := autoFallbackLogs(service, "自动打开内置工具 | 客户端还没收到内容，模型去调没开的 google_search：同账号打开它重新生成 | 第 1/2 次"); len(lines) != 1 ||
				!strings.HasSuffix(lines[0], input) {
				t.Fatalf("L3 = %q", lines)
			}
		})
	}
}
