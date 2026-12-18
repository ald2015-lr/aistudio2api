package api

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// long- 前缀（自动续写）的协议层测试：与各后缀组合、不分大小写、目录 ID 冲突、未知模型、不带前缀时逐字节不变、列表与单模型查询、
// 计数解析与结束原因映射

func longTestModels() []aistudio.Model {
	return append(aliasTestModels(),
		aistudio.Model{ID: "gemini-3.8-flash", Name: "Gemini 3.8 Flash", Channels: []string{"playground", "build"},
			Capabilities: map[string]bool{"chat_model": true, "thinking": true, "thinking_level": true, "google_search": true}},
		aistudio.Model{ID: "long-context-model", Name: "Long Context", Capabilities: map[string]bool{"chat_model": true, "thinking": true, "thinking_level": true}},
		aistudio.Model{ID: "build-only-chat", Name: "Build Only", Channels: []string{"build"}, Capabilities: map[string]bool{"chat_model": true}},
		aistudio.Model{ID: "gemini-omni-1.1-flash", Name: "Omni", Capabilities: map[string]bool{"chat_model": true, "thinking_summaries": true, "interactions_api": true}},
	)
}

// TestResolveLongRequestModel long-、full- 前缀与各后缀组合、不分大小写；整个名称本身能解析（目录 ID 以 long- 开头）时按目录 ID；
// 先按整个名称解析，再按先后去掉前缀，剩下的名称能解析就停（full-long-context-model 为目录 ID long-context-model、只带 full）；
// 两个前缀叠加都接受、谁在前都行；每种前缀最多去一次（long-long-x、full-full-x 只去一次）；未知模型与只有前缀的名称不解析。
// resolveLongRequestModel 与 resolveRequestPrefixes 的结果一致（只少 full 标记）
func TestResolveLongRequestModel(t *testing.T) {
	models := longTestModels()
	for _, test := range []struct {
		name   string
		id     string
		rest   string
		long   bool
		full   bool
		level  string
		hide   bool
		online bool
		ok     bool
	}{
		{name: "long-gemini-4-argon", id: "gemini-4-argon", long: true, ok: true},
		{name: "LONG-gemini-4-argon-low", id: "gemini-4-argon", long: true, level: "low", ok: true},
		{name: "Long-gemini-3.8-flash-nothinking", id: "gemini-3.8-flash", long: true, hide: true, ok: true},
		{name: "long-gemini-3.8-flash-128-nothinking-online", id: "gemini-3.8-flash", long: true, level: "minimal", hide: true, online: true, ok: true},
		{name: " models/long-gemini-4-argon-high ", id: "gemini-4-argon", long: true, level: "high", ok: true},
		{name: "long-vendor-model-low", id: "vendor-model-low", long: true, level: "low", ok: true},
		{name: "gemini-4-argon-low", id: "gemini-4-argon", level: "low", ok: true},
		{name: "long-context-model", id: "long-context-model", ok: true},
		{name: "long-context-model-low", id: "long-context-model", level: "low", ok: true},
		{name: "long-long-context-model", id: "long-context-model", long: true, ok: true},
		{name: "long-unknown-model", ok: false},
		{name: "long-", ok: false},
		{name: "gemini-4-argon-long", ok: false},
		// full- 前缀与叠加写法
		{name: "full-gemini-4-argon", id: "gemini-4-argon", rest: "gemini-4-argon", full: true, ok: true},
		{name: "FULL-gemini-4-argon-low", id: "gemini-4-argon", rest: "gemini-4-argon-low", full: true, level: "low", ok: true},
		{name: " models/Full-gemini-3.8-flash-nothinking-online ", id: "gemini-3.8-flash", full: true, hide: true, online: true, ok: true},
		{name: "long-full-gemini-4-argon", id: "gemini-4-argon", rest: "gemini-4-argon", long: true, full: true, ok: true},
		{name: "full-long-gemini-4-argon-medium", id: "gemini-4-argon", rest: "gemini-4-argon-medium", long: true, full: true, level: "medium", ok: true},
		{name: "FULL-LONG-gemini-3.8-flash", id: "gemini-3.8-flash", long: true, full: true, ok: true},
		{name: "full-long-context-model", id: "long-context-model", rest: "long-context-model", full: true, ok: true},
		{name: "full-long-long-context-model", id: "long-context-model", rest: "long-context-model", long: true, full: true, ok: true},
		{name: "full-full-gemini-4-argon", ok: false},
		{name: "long-long-gemini-4-argon", ok: false},
		{name: "full-long-full-gemini-4-argon", ok: false},
		{name: "full-unknown-model", ok: false},
		{name: "full-", ok: false},
		{name: "full-long-", ok: false},
	} {
		model, alias, rest, long, full, ok := resolveRequestPrefixes(models, test.name)
		longModel, longAlias, longRest, longOnly, longOK := resolveLongRequestModel(models, test.name)
		if longOK != ok || longModel.ID != model.ID || longAlias != alias || longRest != rest || longOnly != long {
			t.Fatalf("%q: resolveLongRequestModel 与 resolveRequestPrefixes 不一致", test.name)
		}
		if ok != test.ok || !ok {
			if ok != test.ok {
				t.Fatalf("%q: ok=%v，期望 %v", test.name, ok, test.ok)
			}
			continue
		}
		if model.ID != test.id || long != test.long || full != test.full || alias.level != test.level || alias.hideThought != test.hide || alias.online != test.online {
			t.Fatalf("%q 解析为 model=%s long=%v full=%v alias=%+v，期望 model=%s long=%v full=%v level=%q hide=%v online=%v",
				test.name, model.ID, long, full, alias, test.id, test.long, test.full, test.level, test.hide, test.online)
		}
		if test.rest != "" && rest != test.rest {
			t.Fatalf("%q: 去掉前缀后的名称 = %q，期望 %q", test.name, rest, test.rest)
		}
		if long && strings.HasPrefix(strings.ToLower(rest), "long-") && test.id != "long-context-model" {
			t.Fatalf("%q: 去掉前缀后的名称 = %q", test.name, rest)
		}
		if full && strings.HasPrefix(strings.ToLower(rest), "full-") {
			t.Fatalf("%q: 去掉前缀后的名称 = %q", test.name, rest)
		}
	}
}

// TestApplyModelAliasLongOutput 带 long- 的请求与去掉前缀的同名请求整理结果完全相同，只多一个续写标记；不带前缀时不设标记；
// 不是能经 Playground 调用的文本对话模型时按普通请求处理并留一行说明；未知模型保持原名
func TestApplyModelAliasLongOutput(t *testing.T) {
	s := &server{service: modelListService{models: longTestModels()}}
	budget := int64(2048)
	base := func(model string) aistudio.GenerateRequest {
		return aistudio.GenerateRequest{
			Model:    model,
			Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "写长文"}}}},
			Config:   aistudio.GenerationConfig{ThinkingBudget: &budget},
		}
	}
	for _, name := range []string{
		"gemini-4-argon", "gemini-4-argon-low", "gemini-4-argon-nothinking-online", "gemini-3.8-flash-128",
		"gemini-2.5-pro-medium", "vendor-model-low", "plain-chat", "gemini-3.8-flash-high-nothinking",
	} {
		plain := base(name)
		plainHide, err := s.applyModelAlias(context.Background(), &plain, generateEntry{})
		if err != nil || plain.LongOutput {
			t.Fatalf("%s: 不带 long- 不应续写: %+v %v", name, plain, err)
		}
		for _, prefix := range []string{"long-", "LONG-", "Long-"} {
			long := base(prefix + name)
			longHide, err := s.applyModelAlias(context.Background(), &long, generateEntry{})
			if err != nil || !long.LongOutput || longHide != plainHide {
				t.Fatalf("%s%s: 应开启续写: %+v hide=%v %v", prefix, name, long, longHide, err)
			}
			long.LongOutput = false
			// 名称里的选项另记在 Alias 上（额度用完改用其他模型时按目标模型重新整理），long- 只多一个 Long
			if long.Alias != nil {
				if !long.Alias.Long || plain.Alias == nil || plain.Alias.Long {
					t.Fatalf("%s%s: Alias 应只在带 long- 时记 Long: long=%+v plain=%+v", prefix, name, long.Alias, plain.Alias)
				}
				long.Alias.Long = false
			}
			if !reflect.DeepEqual(long, plain) {
				t.Fatalf("%s%s 去掉续写标记后应与不带前缀的请求相同:\n%+v\n%+v", prefix, name, long, plain)
			}
		}
	}
	for _, name := range []string{"long-image-model", "long-build-only-chat", "long-gemini-omni-1.1-flash"} {
		request := base(name)
		if _, err := s.applyModelAlias(context.Background(), &request, generateEntry{}); err != nil {
			t.Fatal(err)
		}
		want := strings.TrimPrefix(name, "long-")
		if request.LongOutput || request.Model != want || len(request.Notes) != 1 || !strings.Contains(request.Notes[0], "不自动续写") {
			t.Fatalf("%s: 应按普通请求处理并留一行说明: model=%s long=%v notes=%v", name, request.Model, request.LongOutput, request.Notes)
		}
	}
	for _, name := range []string{"long-unknown-model", "long-context-model"} {
		request := base(name)
		if _, err := s.applyModelAlias(context.Background(), &request, generateEntry{}); err != nil {
			t.Fatal(err)
		}
		if request.LongOutput || request.Model != name {
			t.Fatalf("%s: 未知模型或目录 ID 本身以 long- 开头时不续写、保持原名: %+v", name, request)
		}
	}
	if got := s.resolveModelName(context.Background(), "long-gemini-4-argon-low-online"); got != "gemini-4-argon" {
		t.Fatalf("计数与签名缓存解析 long- 名称 = %q", got)
	}
}

// TestLongOutputModelListing 模型列表只为能经 Playground 调用的文本对话模型多列一个 long-<模型> 与一个 full-<模型>（显示名后加
// “ · 一次性完整输出”；不列前缀与后缀的组合，也不列两个前缀叠加的写法），单模型查询能查到 long-、full- 与后缀的组合、两个前缀叠加的写法
// （返回请求的名称），查不到的仍返回 404
func TestLongOutputModelListing(t *testing.T) {
	models := longTestModels()
	expanded := expandModelAliases(models)
	listed := map[string]aistudio.Model{}
	for _, model := range expanded {
		listed[model.ID] = model
	}
	for _, id := range []string{"long-gemini-4-argon", "long-gemini-3.8-flash", "long-plain-chat", "long-long-context-model"} {
		if model, ok := listed[id]; !ok || !strings.HasSuffix(model.Name, "· 自动续写") {
			t.Fatalf("列表应包含 %s: %+v", id, model)
		}
	}
	for _, id := range []string{"full-gemini-4-argon", "full-gemini-3.8-flash", "full-plain-chat", "full-long-context-model"} {
		if model, ok := listed[id]; !ok || !strings.HasSuffix(model.Name, " · 一次性完整输出") {
			t.Fatalf("列表应包含 %s: %+v", id, model)
		}
	}
	for _, id := range []string{
		"long-image-model", "long-build-only-chat", "long-gemini-omni-1.1-flash", "long-gemini-4-argon-low",
		"full-image-model", "full-build-only-chat", "full-gemini-omni-1.1-flash", "full-gemini-4-argon-low",
		"long-full-gemini-4-argon", "full-long-gemini-4-argon",
	} {
		if _, ok := listed[id]; ok {
			t.Fatalf("列表不应包含 %s", id)
		}
	}
	textModels := 0
	for _, model := range models {
		if longOutputModel(model) {
			textModels++
		}
	}
	withoutLong := 0
	for _, model := range models {
		withoutLong += 1 + len(aliasVariants(model))
	}
	if len(expanded) != withoutLong+2*textModels {
		t.Fatalf("列表 %d 项，期望原有 %d 项加每个可续写模型两项（long- 与 full-，%d 个模型）", len(expanded), withoutLong, textModels)
	}
	handler := NewHandler(modelListService{models: models}, Config{APIKey: "sk-test"})
	for path, wantID := range map[string]string{
		"/v1/models/long-gemini-4-argon":                     "long-gemini-4-argon",
		"/v1/models/long-gemini-4-argon-low":                 "long-gemini-4-argon-low",
		"/v1/models/LONG-gemini-3.8-flash-nothinking-online": "LONG-gemini-3.8-flash-nothinking-online",
		"/v1/models/full-gemini-4-argon":                     "full-gemini-4-argon",
		"/v1/models/FULL-gemini-4-argon-low":                 "FULL-gemini-4-argon-low",
		"/v1/models/long-full-gemini-3.8-flash":              "long-full-gemini-3.8-flash",
		"/v1/models/full-long-gemini-3.8-flash-nothinking":   "full-long-gemini-3.8-flash-nothinking",
		"/v1/models/full-long-context-model":                 "full-long-context-model",
	} {
		status, body := getModel(t, handler, path, false)
		if status != http.StatusOK || body["id"] != wantID {
			t.Fatalf("%s: status=%d body=%v", path, status, body)
		}
	}
	for _, name := range []string{"long-unknown-chat", "full-unknown-chat", "full-full-gemini-4-argon", "long-long-gemini-4-argon"} {
		if status, _ := getModel(t, handler, "/v1/models/"+name, false); status != http.StatusNotFound {
			t.Fatalf("%s 应返回 404（未知模型；每种前缀最多去一次），得到 %d", name, status)
		}
	}
	if status, body := getModel(t, handler, "/v1beta/models/full-gemini-4-argon-low", false); status != http.StatusOK || body["name"] != "models/full-gemini-4-argon-low" {
		t.Fatalf("Gemini 单模型查询 full-: status=%d body=%v", status, body)
	}
	if status, body := getModel(t, handler, "/v1beta/models/long-gemini-4-argon-low", false); status != http.StatusOK || body["name"] != "models/long-gemini-4-argon-low" {
		t.Fatalf("Gemini 单模型查询: status=%d body=%v", status, body)
	}
}

// TestContinuationFinishReason 结束码 22（continuation）按长度截断映射，不当作上游特殊原因
func TestContinuationFinishReason(t *testing.T) {
	if got := openAIFinishReason("continuation", false); got != "length" {
		t.Fatalf("OpenAI = %q", got)
	}
	if got, _ := anthropicStop("continuation", false, ""); got != "max_tokens" {
		t.Fatalf("Anthropic = %q", got)
	}
	if got := geminiFinishReason("continuation"); got != "MAX_TOKENS" {
		t.Fatalf("Gemini = %q", got)
	}
	if got := providerFinishReason("continuation"); got != "" {
		t.Fatalf("provider_finish_reason = %q，期望不单独报告", got)
	}
}

// longRecordingService 记录生成请求，返回两段正文与一次合并后的用量（与生成服务对 long- 请求的输出一致）
type longRecordingService struct {
	modelListService
	requests []aistudio.GenerateRequest
}

func (service *longRecordingService) Generate(_ context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	service.requests = append(service.requests, request)
	events := make(chan aistudio.Event, 4)
	events <- aistudio.Event{Kind: aistudio.EventText, Text: "第一轮"}
	events <- aistudio.Event{Kind: aistudio.EventText, Text: "第二轮"}
	events <- aistudio.Event{Kind: aistudio.EventUsage, Usage: &aistudio.Usage{InputTokens: 10, OutputTokens: 200, TotalTokens: 210}}
	events <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
	close(events)
	return events, nil
}

// TestLongOutputProtocolEntry 四套协议入口都把 long- 名称解析为目录模型并设续写标记，响应报告目录模型名（与后缀同口径），
// 用量为合并后的一份，请求日志每个请求一条（用量账本的用量由生成服务在转发结束时写一次，见 app 包的测试）
func TestLongOutputProtocolEntry(t *testing.T) {
	service := &longRecordingService{modelListService: modelListService{models: longTestModels()}}
	admin := &capturingAdmin{}
	handler := NewHandler(service, Config{APIKey: "sk-test", Admin: admin})
	for _, test := range []struct {
		path string
		body string
		key  string
	}{
		{path: "/v1/chat/completions", body: `{"model":"long-gemini-4-argon-low","messages":[{"role":"user","content":"hi"}]}`, key: "model"},
		{path: "/v1/messages", body: `{"model":"long-gemini-4-argon-low","max_tokens":100000,"messages":[{"role":"user","content":"hi"}]}`, key: "model"},
		{path: "/v1/responses", body: `{"model":"long-gemini-4-argon-low","input":"hi"}`, key: "model"},
		{path: "/v1beta/models/long-gemini-4-argon-low:generateContent", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, key: "modelVersion"},
	} {
		before := len(service.requests)
		recorder := postJSON(t, handler, test.path, test.body, map[string]string{"anthropic-version": "2023-06-01"})
		if recorder.Code != http.StatusOK || len(service.requests) != before+1 {
			t.Fatalf("%s: %d %s", test.path, recorder.Code, recorder.Body.String())
		}
		request := service.requests[len(service.requests)-1]
		if request.Model != "gemini-4-argon" || !request.LongOutput || request.Config.ReasoningEffort != "low" {
			t.Fatalf("%s: 生成请求 model=%s long=%v effort=%q", test.path, request.Model, request.LongOutput, request.Config.ReasoningEffort)
		}
		var body map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || body[test.key] != "gemini-4-argon" {
			t.Fatalf("%s: 响应模型名应为目录模型: %v %s", test.path, err, recorder.Body.String())
		}
		if !strings.Contains(recorder.Body.String(), "第一轮第二轮") {
			t.Fatalf("%s: 响应正文应接成一条: %s", test.path, recorder.Body.String())
		}
		if !strings.Contains(recorder.Body.String(), "200") {
			t.Fatalf("%s: 响应用量应为合并后的 200: %s", test.path, recorder.Body.String())
		}
	}
	if anthropic := service.requests[1]; anthropic.Config.MaxOutputTokens == nil || *anthropic.Config.MaxOutputTokens != 100000 {
		t.Fatalf("Anthropic max_tokens 应原样作为总上限交给生成服务: %+v", anthropic.Config.MaxOutputTokens)
	}
	if entries := admin.finished(); len(entries) != 4 {
		t.Fatalf("请求日志 %d 条，期望每个请求一条", len(entries))
	}
}

// TestLongOutputHeartbeatBetweenRounds 续写两轮之间没有事件（准备下一轮、等账号每分钟窗口）时数据型心跳照常写出，保持连接；
// 两轮的正文接在同一条流里，只有一个结束块。
// 在 synctest 气泡里按假时钟走：两轮之间 150ms 的静默里一定有 30ms 的心跳到期。原先按墙钟计，处理协程写出第一轮之后、
// 重设心跳计时器之前停顿超过 150ms 时，第二轮已在等，重设时把已到期的心跳丢掉，两轮之间没有心跳，一次 350ms 的停顿就失败。
// 心跳个数不收紧：150ms 的第 5 次心跳与第二轮同一时刻到，先后不定
func TestLongOutputHeartbeatBetweenRounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withHeartbeatInterval(t, 30*time.Millisecond)
		steps := []pacedStep{
			{delay: 0, event: aistudio.Event{Kind: aistudio.EventText, Text: "第一轮"}},
			{delay: 150 * time.Millisecond, event: aistudio.Event{Kind: aistudio.EventText, Text: "第二轮"}},
			{delay: 0, event: aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}},
		}
		service := &pacedEventsService{modelListService: modelListService{models: longTestModels()}, steps: steps}
		handler := NewHandler(service, Config{APIKey: "sk-test"})
		recorder := postJSON(t, handler, "/v1beta/models/long-gemini-3.8-flash:streamGenerateContent?alt=sse",
			`{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`, nil)
		got := collapseRuns(geminiStreamKinds(t, recorder.Body.String()))
		if want := []string{"text", "hb-text", "text", "finish"}; strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("流 = %v，期望两轮之间有心跳: %s", got, recorder.Body.String())
		}
	})
}

// TestRequestModelBases 请求模型名可能对应的目录 ID：原名在前，依次逐个剥离后缀，long- 前缀去掉后再剥一遍；能按这些名称解析到的目录 ID
// 都在里面（与 resolveLongRequestModel 同一套写法），不剥 Omni 视频后缀
func TestRequestModelBases(t *testing.T) {
	for _, test := range []struct {
		name string
		want []string
	}{
		{"gemini-4-argon", []string{"gemini-4-argon"}},
		{" models/gemini-4-argon-medium ", []string{"gemini-4-argon-medium", "gemini-4-argon"}},
		{"gemini-4-argon-high-nothinking-online", []string{"gemini-4-argon-high-nothinking-online", "gemini-4-argon-high-nothinking", "gemini-4-argon-high", "gemini-4-argon"}},
		{"long-gemini-4-argon", []string{"long-gemini-4-argon", "gemini-4-argon"}},
		{"LONG-gemini-4-argon-low", []string{"LONG-gemini-4-argon-low", "LONG-gemini-4-argon", "gemini-4-argon-low", "gemini-4-argon"}},
		{"gemini-omni-1.1-flash-720p", []string{"gemini-omni-1.1-flash-720p"}},
		{"", nil},
	} {
		if got := RequestModelBases(test.name); !reflect.DeepEqual(got, test.want) {
			t.Errorf("RequestModelBases(%q) = %q，期望 %q", test.name, got, test.want)
		}
	}
	// 能解析的写法，解析到的目录 ID 总在候选里
	models := longTestModels()
	for _, name := range []string{"long-gemini-3.8-flash-low-online", "gemini-3.8-flash-xhigh", "long-context-model", "gemini-3.8-flash-128"} {
		model, _, _, _, ok := resolveLongRequestModel(models, name)
		if !ok || !slices.Contains(RequestModelBases(name), model.ID) {
			t.Errorf("%s 解析为 %q（%t），候选 %q 应包含它", name, model.ID, ok, RequestModelBases(name))
		}
	}
}
