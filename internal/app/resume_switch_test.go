package app

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 抗截断第 7 步 at7a（救援换号的共同部分与 full- 扣住阶段，docs/anti-truncation.md 3.12 与第 5 节第 7 步第 1、3、4、5（含 5a、5b）、6 条）的生成服务
// 测试：真实的 aistudio.Client 接在假上游上（两个账号 alice、bob），经公开协议入口发 full- 请求。扣住期间救援轮遇 429、401、由 429 写入的额度类冷却：
// 换号循环换到新账号、新请求带续写状态（第 0 轮直接是续写轮，之前各轮的正文先放进扣住缓冲），客户端一次收到合并后的全文与一份用量；访问日志 attempts
// 记旧账号、目标账号与账本 account 为新账号、recovery 含 switch；账号状态只处理一次；带续写状态的尝试只在 Playground 上选号；循环以错误结束时按失败方式
// 交出已写内容（200 + length）或 502

const (
	resumeTestAlice = "alice@example.com"
	resumeTestBob   = "bob@example.com"
	// resumeQuotaTrailer、resumeAuthTrailer 为流尾 429（额度类）与 401（登录失效）
	resumeQuotaTrailer = `[8,"Resource has been exhausted (e.g. check quota)."]`
	resumeAuthTrailer  = `[16,"Request had invalid authentication credentials"]`
	resumeChatBody     = `{"model":"full-test-model","messages":[{"role":"user","content":"hi"}]}`
)

// resumeStreams 为第一轮写出一段后断流、救援轮写出一段后以 trailer 结束、换号后的续写轮写完的三段流
func resumeStreams(trailer string) []string {
	return []string{
		`[[` + longTextOnlyFrame("第一段，") + `]]`,
		`[[` + longTextOnlyFrame("第二段，") + `],` + trailer + `]`,
		longFrames("第三段。", 1, [3]int64{300, 5, 305}),
	}
}

// resumeService 与 antiTruncationProtocolService 相同（真实的 aistudio.Client，目录里的 testRuntimeModel 单轮上限 8192），号池里为 accounts；
// wrap 不为 nil 时包住假上游（测试据此在每次发送时核对号池的租约）
func resumeService(t *testing.T, upstream *longRuntimeUpstream, accounts []string, wrap func(aistudio.ProtectedTransport) aistudio.ProtectedTransport) *trackedService {
	t.Helper()
	protected := upstream.protected()
	if wrap != nil {
		protected = wrap(protected)
	}
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: &catalogRPCTransport{}, Protected: protected})
	if err != nil {
		t.Fatal(err)
	}
	row := catalogTestRow(testRuntimeModel, 0.7)
	row[6] = 8192
	row[64] = []int{1}
	data, err := aistudio.ParseModelCatalogRaw([]byte(catalogTestRaw(t, row)))
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range accounts {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	}
	service, _ := firstEventTestService(t, client, 0, accounts...)
	service.setLongOutput(true, 8192)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	service.timeout.Store(int64(time.Minute))
	models := []aistudio.Model{{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}}
	for _, account := range accounts {
		if err := service.pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	return service
}

// resumeRun 经 OpenAI Chat 入口发 full- 请求（generate 为 nil 时用 service 本身），返回响应与访问日志
func resumeRun(t *testing.T, service *trackedService, generate aistudio.Service, body string) (int, string, api.AccessLog) {
	t.Helper()
	if generate == nil {
		generate = service
	}
	admin := &accessLogCapture{}
	recorder, entries := postFallbackTo(t, api.NewHandler(generate, api.Config{APIKey: "sk-test", Admin: admin}), admin, "/v1/chat/completions", body)
	if len(entries) != 1 {
		t.Fatalf("访问日志 %d 条: %s", len(entries), recorder.Body.String())
	}
	return recorder.Code, recorder.Body.String(), entries[0]
}

// resumeSelections 记下每次选号的条件（不让选号失败，fail 返回非空时按它失败）
func resumeSelections(t *testing.T, fail func(index int, selection aistudio.AccountSelection) error) func() []aistudio.AccountSelection {
	t.Helper()
	var mu sync.Mutex
	var selections []aistudio.AccountSelection
	withSelectionFailure(t, func(selection aistudio.AccountSelection) error {
		mu.Lock()
		index := len(selections)
		selections = append(selections, selection)
		mu.Unlock()
		if fail != nil {
			return fail(index, selection)
		}
		return nil
	})
	return func() []aistudio.AccountSelection {
		mu.Lock()
		defer mu.Unlock()
		return append([]aistudio.AccountSelection(nil), selections...)
	}
}

// TestResumeSwitchFullOutput full- 扣住期间救援轮输出中途遇流尾 429、401（第 5 节第 7 步第 1 条、5a）：换号循环换到新账号接着写，客户端一次收到合并后的
// 全文、一个正常结束与一份合并用量；第 0 轮直接是续写轮（请求里有已写正文作为模型轮）；访问日志 attempts 记旧账号、目标账号为新账号、recovery 含 switch；
// 带续写状态的尝试限定 Playground（不按 PlaygroundFirst）。账号状态只处理一次：4xx 证据一行（末尾“自动续写第 2 轮”）、429 写一次冷却（不升档见
// TestResumeSwitchNoEscalate）、
// “准备换号”只写日志、不写续写失败行；新账号选到后写一行“救援换号”；新租约发送时旧租约已释放（不会两个租约同时占着）
func TestResumeSwitchFullOutput(t *testing.T) {
	for _, test := range []struct {
		name, trailer, cause string
	}{
		{"429", resumeQuotaTrailer, aistudio.ResumeCauseQuota},
		{"401", resumeAuthTrailer, aistudio.ResumeCauseAuth},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: resumeStreams(test.trailer)}
			// 新账号发送时旧账号的租约应已释放（-race 下同样核对）：新账号发送时看两个账号上的租约数
			var overlap []string
			var overlapMu sync.Mutex
			var service *trackedService
			service = resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, func(inner aistudio.ProtectedTransport) aistudio.ProtectedTransport {
				return aistudio.ProtectedTransportFunc(func(ctx context.Context, request aistudio.GenerateRequest, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
					if request.AccountID == resumeTestBob {
						states := service.pool.CandidateStates([]string{resumeTestAlice, resumeTestBob}, testRuntimeModel)
						overlapMu.Lock()
						if states[resumeTestAlice].Active != 0 || states[resumeTestBob].Active != 1 {
							overlap = append(overlap, request.AccountID)
						}
						overlapMu.Unlock()
					}
					return inner.DoProtected(ctx, request, rpc)
				})
			})
			upstream.pool = service.pool
			selections := resumeSelections(t, nil)
			code, body, entry := resumeRun(t, service, nil, resumeChatBody)
			if active := upstream.longOutputActive(); len(active) != 3 || active[2] {
				// 只带 full- 的请求：新租约照常预占，不标记 long-（排空超时不变）
				t.Fatalf("各次发送时的 long- 标记 = %v", active)
			}
			if code != http.StatusOK || protocolText(t, "chat", body) != "第一段，第二段，第三段。" || strings.Count(body, `"finish_reason":"stop"`) != 1 {
				t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
			}
			if calls := upstream.accounts(); len(calls) != 3 || calls[0] != resumeTestAlice || calls[1] != resumeTestAlice || calls[2] != resumeTestBob {
				t.Fatalf("上游调用 %v: %v", calls, serviceLogMessages(service.requests))
			}
			if requests := upstream.requests; !strings.Contains(requests[2], "第一段，第二段，") || strings.Contains(requests[2], "第三段") {
				t.Fatalf("换号后的第 0 轮应直接是续写轮（带已写正文）: %s", requests[2])
			}
			overlapMu.Lock()
			if len(overlap) != 0 {
				t.Fatalf("新租约发送时旧租约还占着: %v", overlap)
			}
			overlapMu.Unlock()
			// alice 那次尝试已有上游输出（带已写输出的续写状态）：不是首个事件之前的失败，不记 header_ms
			if entry.Account != resumeTestBob || len(entry.Attempts) != 1 || entry.Attempts[0].Account != resumeTestAlice || entry.Attempts[0].HeaderMS != 0 ||
				!strings.Contains(entry.Recovery, "switch") || entry.Usage == nil || entry.Usage.OutputTokens < 5 || entry.FinishReason != "stop" {
				t.Fatalf("访问日志 = account %q attempts %+v recovery %q usage %+v finish %q", entry.Account, entry.Attempts, entry.Recovery, entry.Usage, entry.FinishReason)
			}
			got := selections()
			if len(got) != 2 || !got[0].PlaygroundFirst || got[0].PlaygroundOnly || !got[1].PlaygroundOnly || got[1].PlaygroundFirst ||
				len(got[1].ExcludedAccountIDs) != 1 || got[1].ExcludedAccountIDs[0] != resumeTestAlice {
				t.Fatalf("选号条件 = %+v", got)
			}
			switchLine := "救援换号 | 第 2 轮 | 原账号=" + resumeTestAlice + " | 原因=" + test.cause + " | 已输出=" +
				itoa(int64(len("第一段，第二段，"))) + " 字节 | 新账号=" + resumeTestBob
			if progressCount(service, switchLine) != 1 || progressCount(service, "自动续写 | 第 2 轮因账号失败准备换号接着写") != 1 ||
				progressCount(service, "输出中断，按 max_tokens 结束") != 0 || progressCount(service, "未救回") != 0 {
				t.Fatalf("换号的日志不对: %v", serviceLogMessages(service.requests))
			}
			if progressCount(service, "上游返回 4xx") != 1 || progressCount(service, "| 自动续写第 2 轮") != 1 {
				t.Fatalf("4xx 证据应只写一行: %v", serviceLogMessages(service.requests))
			}
			if test.trailer == resumeQuotaTrailer {
				if runtimeLogCount(service, "账号冷却 |") != 1 || runtimeLogCount(service, "第 2 档") != 0 {
					t.Fatalf("429 应只写一次不升档的冷却: %v", serviceLogMessages(service.requests))
				}
				// 裸限流只记一次坏号记忆（第 2 次裸限流当场标上坏号）：处理两次的话出过字的账号会被标成坏号
				if service.workers.badAccountMemory().bad(resumeTestAlice) {
					t.Fatal("坏号记忆多记了一次")
				}
			} else if runtimeLogCount(service, "账号冷却 |") != 0 || runtimeLogCount(service, "账号需要登录") != 1 {
				t.Fatalf("401 不写额度冷却、登录失效只标记一次: %v", serviceLogMessages(service.requests))
			}
		})
	}
}

// TestResumeSwitchDowngradeGuard 降级判定请求（默认管 gemini-3.1-pro-preview，这里把测试模型放进降级判定）遇 429 照常换号接着写（docs/anti-truncation.md
// 3.12.4：不在不能换号之列），客户端收到合并后的全文
func TestResumeSwitchDowngradeGuard(t *testing.T) {
	saved := conversationMemory
	conversationMemory = &downgradeMemory{entries: make(map[string][]downgradeMemoryEntry)}
	t.Cleanup(func() { conversationMemory = saved })
	upstream := &longRuntimeUpstream{streams: resumeStreams(resumeQuotaTrailer)}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
	guard := config.DefaultDowngradeGuard()
	guard.Enabled, guard.Models = true, []string{testRuntimeModel}
	service.setDowngradeGuard(guard)
	code, body, entry := resumeRun(t, service, nil, resumeChatBody)
	if code != http.StatusOK || protocolText(t, "chat", body) != "第一段，第二段，第三段。" {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	if calls := upstream.accounts(); len(calls) != 3 || calls[2] != resumeTestBob || entry.Account != resumeTestBob || !strings.Contains(entry.Recovery, "switch") {
		t.Fatalf("上游调用 %v、访问日志 %+v", calls, entry)
	}
}

// TestResumeSwitchCoolingBeforeSend 发送救援轮前发现账号处于由 429 写入的额度类冷却（判定表第 14a 行）：换号接着写，新账号上原样重发这一轮；
// 拦下它的冷却不再写一次冷却、没有 4xx 证据（请求没有发到上游）
func TestResumeSwitchCoolingBeforeSend(t *testing.T) {
	cooling := &aistudio.AccountCoolingDownError{AccountID: resumeTestAlice, ModelID: testRuntimeModel, Until: time.Now().Add(time.Hour), Reason: aistudio.DailyQuotaKind + ": quota"}
	upstream := &longRuntimeUpstream{
		streams: []string{`[[` + longTextOnlyFrame("第一段，") + `]]`, "", longFrames("接着写完。", 1, [3]int64{300, 5, 305})},
		errs:    map[int]error{1: cooling},
	}
	service := antiTruncationProtocolService(t, upstream)
	code, body, entry := resumeRun(t, service, nil, resumeChatBody)
	if code != http.StatusOK || protocolText(t, "chat", body) != "第一段，接着写完。" {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	if calls := upstream.accounts(); len(calls) != 3 || calls[2] != resumeTestBob {
		t.Fatalf("上游调用 %v", calls)
	}
	if entry.Account != resumeTestBob || !strings.Contains(entry.Recovery, "switch") ||
		!progressLogged(service, "原因="+aistudio.ResumeCauseCooling) || runtimeLogCount(service, "账号冷却 |") != 0 || progressCount(service, "上游返回 4xx") != 0 {
		t.Fatalf("访问日志 %+v: %v", entry, serviceLogMessages(service.requests))
	}
}

// TestResumeSwitchEndsWithoutAccount 循环以错误结束（没有可换的账号：带续写状态的尝试只在 Playground 上选号，号池里只剩 Build 能接时选不到）而带着续写
// 状态（第 5 节第 7 步第 1 条）：失败方式 partial 时交出状态里的已写内容（200 + length + provider_finish_reason=interrupted），写“救援换号 | 未换成”与
// 未救回的结果行，账本目标账号为最后一个出过字的账号、recovery 为 partial 且含 switch；失败方式 error 时 502、不带已写内容。账号状态只处理一次（5a）
func TestResumeSwitchEndsWithoutAccount(t *testing.T) {
	for _, failure := range []bool{false, true} {
		name := "partial"
		if failure {
			name = "error"
		}
		t.Run(name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: resumeStreams(resumeQuotaTrailer)}
			service := antiTruncationProtocolService(t, upstream)
			// 模拟号池里只剩 Build 能接：带续写状态（限定 Playground）的选号没有可用账号
			selections := resumeSelections(t, func(index int, selection aistudio.AccountSelection) error {
				if selection.PlaygroundOnly {
					return aistudio.ErrNoEligibleAccount
				}
				return nil
			})
			var generate aistudio.Service = service
			if failure {
				generate = failureErrorService{service}
			}
			code, body, entry := resumeRun(t, service, generate, resumeChatBody)
			if calls := upstream.accounts(); len(calls) != 2 {
				t.Fatalf("上游调用 %v（不应落到 Build 从头重来）: %v", calls, serviceLogMessages(service.requests))
			}
			if got := selections(); len(got) < 2 || !got[1].PlaygroundOnly || got[1].BuildOnly {
				t.Fatalf("选号条件 = %+v", got)
			}
			if !progressLogged(service, "救援换号 | 未换成：") || progressLogged(service, "救援换号 | 第 2 轮") {
				t.Fatalf("应写未换成: %v", serviceLogMessages(service.requests))
			}
			// 带着续写状态以额度不足结束选号：那一行不写“立即返回 429”（请求不按它返回），结尾为 resumeSwitchEnding
			if progressLogged(service, "立即返回 429") || !progressLogged(service, "换号上限，"+resumeSwitchEnding+" | 原因=没有其他可换的账号") {
				t.Fatalf("额度不足结束选号的那一行不应写立即返回 429: %v", serviceLogMessages(service.requests))
			}
			if progressCount(service, "上游返回 4xx") != 1 || runtimeLogCount(service, "账号冷却 |") != 1 {
				t.Fatalf("账号状态只处理一次: %v", serviceLogMessages(service.requests))
			}
			if failure {
				if code != http.StatusBadGateway || !strings.Contains(body, "The response was interrupted upstream and could not be completed. Please retry.") ||
					strings.Contains(body, "第一段") || !strings.HasPrefix(entry.Recovery, "failed:") {
					t.Fatalf("error：状态 %d: %s recovery %q", code, body, entry.Recovery)
				}
				return
			}
			if code != http.StatusOK || protocolText(t, "chat", body) != "第一段，第二段，" || strings.Count(body, `"finish_reason":"length"`) != 1 ||
				strings.Count(body, `"provider_finish_reason":"interrupted"`) != 1 {
				t.Fatalf("partial：状态 %d: %s", code, body)
			}
			if entry.Account != resumeTestAlice || entry.Recovery != "partial:interrupted,switch" || entry.FinishReason != "max_tokens" || !entry.Delivered ||
				entry.OutBytes != int64(len("第一段，第二段，")) || entry.Usage == nil || len(entry.ReplyHash) != 12 {
				t.Fatalf("访问日志 = %+v", entry)
			}
			if !progressLogged(service, "抗截断 | 未救回，按 max_tokens 返回已写内容") {
				t.Fatalf("应写未救回的结果行: %v", serviceLogMessages(service.requests))
			}
		})
	}
}

// TestResumeSwitchNotAllowed 不换号（第 5 节第 7 步第 3 条、安全必测第 6 条）：指定账号的 full- 请求、403 遇到时照第 14 行体面结束（200 + length）；
// 504 在同一账号上续写 1 轮救回（200 + stop）。都不换号、不写“救援换号”
func TestResumeSwitchNotAllowed(t *testing.T) {
	for _, test := range []struct {
		name, trailer string
		pinned        bool
		// text、finish、calls 为期望的正文、结束原因与上游调用次数（空为交出已写内容、length、2 次）
		text, finish string
		calls        int
	}{
		{name: "指定账号的 429", trailer: resumeQuotaTrailer, pinned: true},
		{name: "403", trailer: `[7,"The caller does not have permission"]`},
		{name: "504", trailer: `[4,"Deadline expired before operation could complete."]`, text: "第一段，第二段，第三段。", finish: "stop", calls: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: resumeStreams(test.trailer)}
			service := antiTruncationProtocolService(t, upstream)
			var generate aistudio.Service = service
			if test.pinned {
				generate = pinnedAccountService{service, resumeTestAlice}
			}
			text, finish, count := "第一段，第二段，", "length", 2
			if test.text != "" {
				text, finish, count = test.text, test.finish, test.calls
			}
			code, body, entry := resumeRun(t, service, generate, resumeChatBody)
			if code != http.StatusOK || protocolText(t, "chat", body) != text || strings.Count(body, `"finish_reason":"`+finish+`"`) != 1 {
				t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
			}
			if calls := upstream.accounts(); len(calls) != count || slices.ContainsFunc(calls[1:], func(account string) bool { return account != resumeTestAlice }) {
				t.Fatalf("上游调用 %v", calls)
			}
			if progressLogged(service, "救援换号") || strings.Contains(entry.Recovery, "switch") {
				t.Fatalf("不应换号: recovery %q: %v", entry.Recovery, serviceLogMessages(service.requests))
			}
		})
	}
}

// pinnedAccountService 把请求固定到指定账号（与 X-Account 等指定账号的入口相同：requestedAccountID 不为空）
type pinnedAccountService struct {
	*trackedService
	account string
}

func (service pinnedAccountService) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	request.AccountID = service.account
	return service.trackedService.Generate(ctx, request)
}

// pinnedFailureErrorService 为指定账号（不允许救援换号）、失败方式 error（内部参数）的请求
type pinnedFailureErrorService struct {
	*trackedService
	account string
}

func (service pinnedFailureErrorService) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	request.AccountID = service.account
	request.AntiTruncation = &aistudio.AntiTruncationOptions{MaxRounds: aistudio.AntiTruncationDefaultRounds, FailureError: true}
	return service.trackedService.Generate(ctx, request)
}

// TestResumeSwitchLimits 次数（第 5 节第 7 步第 4 条）：每请求最多换 2 次号，第 3 个账号上又是 429、401 时照第 14 行体面结束（200 + length，失败行与冷却
// 照流内错误处理一次）；换号后第 0 轮一个字都没有就又 429 时不占这 2 次，由循环原有的额度换号上限（限流类 2 次）先停，按失败方式交出已写内容
func TestResumeSwitchLimits(t *testing.T) {
	accounts := []string{resumeTestAlice, resumeTestBob, "carol@example.com"}
	cut := func(text, trailer string) string {
		return `[[` + longTextOnlyFrame(text) + `],` + trailer + `]`
	}
	for _, test := range []struct {
		name    string
		streams []string
		errs    map[int]error
		calls   int
		text    string
		lines   int
	}{
		{name: "429 三次", streams: []string{cut("一，", resumeQuotaTrailer), cut("二，", resumeQuotaTrailer), cut("三，", resumeQuotaTrailer)},
			calls: 3, text: "一，二，三，", lines: 2},
		{name: "401 三次", streams: []string{cut("一，", resumeAuthTrailer), cut("二，", resumeAuthTrailer), cut("三，", resumeAuthTrailer)},
			calls: 3, text: "一，二，三，", lines: 2},
		{name: "换号后第 0 轮就 429", streams: []string{cut("一，", resumeQuotaTrailer), "", ""},
			errs: map[int]error{1: quotaRPC(), 2: quotaRPC()}, calls: 3, text: "一，", lines: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: test.streams, errs: test.errs}
			service := resumeService(t, upstream, accounts, nil)
			code, body, entry := resumeRun(t, service, nil, resumeChatBody)
			if code != http.StatusOK || protocolText(t, "chat", body) != test.text || strings.Count(body, `"finish_reason":"length"`) != 1 {
				t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
			}
			calls := upstream.accounts()
			if len(calls) != test.calls || calls[0] == calls[1] || calls[1] == calls[2] || calls[0] == calls[2] {
				t.Fatalf("上游调用 %v: %v", calls, serviceLogMessages(service.requests))
			}
			if progressCount(service, "救援换号 | 第") != test.lines || strings.Count(entry.Recovery, "switch") > 2 {
				t.Fatalf("换号行 %d 条、recovery %q: %v", progressCount(service, "救援换号 | 第"), entry.Recovery, serviceLogMessages(service.requests))
			}
			if test.errs != nil {
				// 换不成、按失败方式交出已写内容：账本与访问日志的目标账号是最后一个出过字的账号（一个字都没出的 bob、carol 只在 attempts 里）
				if entry.Account != resumeTestAlice || len(entry.Attempts) != 3 || entry.Attempts[0].Account != resumeTestAlice ||
					entry.Attempts[1].Account != resumeTestBob || entry.Attempts[2].Account != accounts[2] || entry.OutBytes != int64(len(test.text)) ||
					entry.Recovery != "partial:switch" {
					t.Fatalf("访问日志 = account %q attempts %+v out %d recovery %q", entry.Account, entry.Attempts, entry.OutBytes, entry.Recovery)
				}
			}
		})
	}
}

// quotaRPC 为发送阶段的 429（额度类）
func quotaRPC() error {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "Resource has been exhausted (e.g. check quota)."}
}

// TestResumeSwitchNoModelFallback 带续写状态的 429 不触发 MODEL_FALLBACKS（第 5 节第 7 步第 1 条）：换号后新账号也 429、没有可换的账号，循环按额度不足结束时
// 不改用其他模型，按失败方式交出已写内容；对照：不带 full- 的请求同样两个账号都 429 时照常改用
func TestResumeSwitchNoModelFallback(t *testing.T) {
	const target = "fallback-target-model"
	for _, full := range []bool{true, false} {
		name := "full-"
		if !full {
			name = "对照"
		}
		t.Run(name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{
				streams: []string{`[[` + longTextOnlyFrame("第一段，") + `],` + resumeQuotaTrailer + `]`, "", ""},
				errs:    map[int]error{1: quotaRPC()},
			}
			body := resumeChatBody
			if !full {
				upstream.errs = map[int]error{0: quotaRPC(), 1: quotaRPC()}
				body = `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`
			}
			service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
			models := []aistudio.Model{
				{ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
				{ID: target, Name: target, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}},
			}
			for _, account := range []string{resumeTestAlice, resumeTestBob} {
				if err := service.pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
					t.Fatal(err)
				}
			}
			service.replaceModelSnapshot(models)
			service.setModelFallbacks(testRuntimeModel+"="+target, "all")
			code, text, _ := resumeRun(t, service, nil, body)
			fellBack := progressLogged(service, "MODEL_FALLBACKS")
			if full {
				if fellBack || code != http.StatusOK || protocolText(t, "chat", text) != "第一段，" || len(upstream.accounts()) != 2 {
					t.Fatalf("带续写状态时不应改用其他模型：状态 %d: %s: %v", code, text, serviceLogMessages(service.requests))
				}
				return
			}
			if !fellBack {
				t.Fatalf("对照：普通请求应照常改用其他模型：状态 %d: %s: %v", code, text, serviceLogMessages(service.requests))
			}
		})
	}
}

// TestResumeSwitchAllowedRule 允许救援换号的请求（docs/anti-truncation.md 3.12.4）：只有不固定账号的请求，带已上传文件（文件绑定）、指定账号、Interaction
// 带图绑定、借自补充池的跨号池账号不允许；降级判定请求不在此列（规则里不看它）
func TestResumeSwitchAllowedRule(t *testing.T) {
	for _, test := range []struct {
		name                                  string
		unbound, interaction, borrowed, cross bool
		allowed                               bool
	}{
		{name: "不固定账号", unbound: true, allowed: true},
		{name: "借自补充池（本路由）", unbound: true, borrowed: true, allowed: true},
		{name: "借自补充池的跨号池账号", unbound: true, borrowed: true, cross: true},
		{name: "指定账号或带已上传文件", unbound: false},
		{name: "Interaction 带图", unbound: true, interaction: true},
	} {
		if got := resumeSwitchAllowed(test.unbound, test.interaction, test.borrowed, test.cross); got != test.allowed {
			t.Errorf("%s：允许=%v，期望 %v", test.name, got, test.allowed)
		}
	}
}

// TestGenerateContextResumeSwitchWait 换号等待（第 7 步）：扣住期间交出续写状态、退出扣住之后，换号等待从此刻起重新给一个完整的首事件前期限（之前扣住与
// 等待的时间都不算），不超过总时长上限；首事件后、扣住中调用不做任何事
func TestGenerateContextResumeSwitchWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const start, total = 150 * time.Millisecond, 10 * time.Second
		startedAt := time.Now()
		gc := newGenerateContext(context.Background(), startedAt, start, total)
		defer gc.cancel()
		activity := &heldActivity{}
		// 首事件之前等了大半个首事件前期限，之后扣住了 2 个首事件前期限
		time.Sleep(start * 2 / 3)
		gc.holdUpstream(activity.quiet)
		done := make(chan struct{})
		activity.keepActive(20*time.Millisecond, done)
		time.Sleep(2 * start)
		close(done)
		gc.endHold()
		gc.resumeSwitchWait()
		now := time.Now()
		if deadline, _ := gc.Deadline(); !deadline.Equal(now.Add(start)) {
			t.Fatalf("换号等待的期限 = %v，期望从此刻起一个完整的首事件前期限 %s", deadline.Sub(now), start)
		}
		// 再扣住一次又退出（新账号的尝试在扣住期间失败）：之前的时间仍不计入
		gc.holdUpstream(activity.quiet)
		time.Sleep(start / 3)
		gc.endHold()
		if deadline, _ := gc.Deadline(); !deadline.After(time.Now()) {
			t.Fatalf("再次退出扣住后不应立即到期: %v", deadline.Sub(time.Now()))
		}
		awaitDone(t, gc, start+deadlineSlack, "换号等待的首事件前期限")

		capped := newGenerateContext(context.Background(), time.Now(), start, 2*start)
		defer capped.cancel()
		capped.holdUpstream(activity.quiet)
		done = make(chan struct{})
		activity.keepActive(20*time.Millisecond, done)
		time.Sleep(start * 3 / 2)
		close(done)
		capped.endHold()
		capped.resumeSwitchWait()
		if deadline, _ := capped.Deadline(); !stillRunning(capped) || !deadline.Equal(capped.startedAt.Add(2*start)) {
			t.Fatalf("不超过总时长上限：期限 = %v（%v）", deadline.Sub(capped.startedAt), capped.Err())
		}
	})
}

// seedRateLimit 给账号在 testRuntimeModel 上留一次很快到期的连续限流第 1 档（之后的裸限流升档与否才看得出：escalate 为假时只按第一档续冷却、
// 档位不变，为真时升到第 2 档）。各档冷却时长改成 {1ms, 1h, 1h, 1h}，返回前等第 1 档到期
func seedRateLimit(t *testing.T, service *trackedService, accounts ...string) {
	t.Helper()
	service.rateLimitLadder = []time.Duration{time.Millisecond, time.Hour, time.Hour, time.Hour}
	for _, account := range accounts {
		cooldown := aistudio.QuotaCooldown{Until: time.Now().Add(time.Millisecond), Kind: aistudio.RateLimitKind, Reason: aistudio.RateLimitKind + ": seed", Escalate: true}
		result, err := service.pool.MarkRateLimitCooldown(aistudio.RateLimitMark{
			AccountID: account, ModelID: testRuntimeModel, Channel: aistudio.ChannelPlayground,
			Generation: service.pool.ModelAccessGeneration(account), CheckedAt: time.Now(),
			Cooldown: cooldown, Ladder: service.rateLimitSteps(), Shared: true, Escalate: true,
		})
		if err != nil || result.Level != 1 {
			t.Fatalf("预置 %s 的第 1 档：%+v %v", account, result, err)
		}
	}
	time.Sleep(30 * time.Millisecond)
}

// TestResumeSwitchNoEscalate 出过字的账号不升档（第 5 节第 7 步 5a，3.12.2 共同部分第 3 条：applyQuotaCooldown 的 escalate 为假）：alice 此前已有一次
// 到期的连续限流第 1 档，扣住期间出字后的 429 换号时仍写第 1 档、不升到第 2 档
func TestResumeSwitchNoEscalate(t *testing.T) {
	upstream := &longRuntimeUpstream{streams: resumeStreams(resumeQuotaTrailer)}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
	seedRateLimit(t, service, resumeTestAlice)
	code, body, entry := resumeRun(t, service, nil, resumeChatBody)
	if code != http.StatusOK || protocolText(t, "chat", body) != "第一段，第二段，第三段。" || entry.Account != resumeTestBob {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	if runtimeLogCount(service, "连续限流=第 1 档") != 1 || runtimeLogCount(service, "连续限流=第 2 档") != 0 {
		t.Fatalf("出过字的账号不应升档: %v", serviceLogMessages(service.requests))
	}
}

// TestResumeSwitchNoOwnOutputState 换号后接手的账号一个字都没写出就以不换号的错误体面结束（交出的是之前账号写的内容）：这个账号按首事件错误的规则
// 处理一次、不记成功侧（3.12.4“账号照常冷却或复核”）——403 进单模型 403 阶梯冷却、连续 403 计数不清零；401 复核写下的需要登录记录不被清掉；
// 换号次数用完后的 429 照首事件升档。固定账号的 full- 救援轮 401（扣住的内容在续写失败之后才放出）同样不清需要登录记录
func TestResumeSwitchNoOwnOutputState(t *testing.T) {
	carol := "carol@example.com"
	three := []string{resumeTestAlice, resumeTestBob, carol}
	cut := func(text string) string { return `[[` + longTextOnlyFrame(text) + `],` + resumeQuotaTrailer + `]` }
	forbidden := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusForbidden, Code: 7, Message: "The caller does not have permission"}
	auth := &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusUnauthorized, Code: 16, Message: "Request had invalid authentication credentials"}
	ok := func(t *testing.T, service *trackedService, code int, body string, text string) {
		t.Helper()
		if code != http.StatusOK || protocolText(t, "chat", body) != text || strings.Count(body, `"finish_reason":"length"`) != 1 {
			t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
		}
	}
	t.Run("新账号第 0 轮 403", func(t *testing.T) {
		upstream := &longRuntimeUpstream{streams: []string{cut("第一段，"), ""}, errs: map[int]error{1: forbidden}}
		service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
		service.forbidden.record(resumeTestBob, "other-model", time.Now())
		code, body, entry := resumeRun(t, service, nil, resumeChatBody)
		ok(t, service, code, body, "第一段，")
		service.forbidden.mu.Lock()
		events := len(service.forbidden.events[resumeTestBob])
		service.forbidden.mu.Unlock()
		if calls := upstream.accounts(); len(calls) != 2 || calls[1] != resumeTestBob || entry.Account != resumeTestBob {
			t.Fatalf("上游调用 %v、目标账号 %q", calls, entry.Account)
		}
		if events != 2 || runtimeLogCount(service, "类型=无权限") != 1 {
			t.Fatalf("bob 的 403 应计入连续 403 并进阶梯冷却：计数 %d: %v", events, serviceLogMessages(service.requests))
		}
	})
	t.Run("失败方式 error 的新账号第 0 轮 403", func(t *testing.T) {
		// 接手的账号一个字没写就以续写失败结束、按失败方式 error 返回 *AntiTruncationFailedError（第 5 节第 7 步 5a：error 模式下同样只处理一次）：
		// 换号循环收到它时不记 bob 的成功侧（不清连续 403 计数、不冲掉刚写下的单模型 403 冷却），502
		upstream := &longRuntimeUpstream{streams: []string{cut("第一段，"), ""}, errs: map[int]error{1: forbidden}}
		service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
		service.forbidden.record(resumeTestBob, "other-model", time.Now())
		code, body, entry := resumeRun(t, service, failureErrorService{service}, resumeChatBody)
		if code != http.StatusBadGateway || strings.Contains(body, "第一段") {
			t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
		}
		service.forbidden.mu.Lock()
		events := len(service.forbidden.events[resumeTestBob])
		service.forbidden.mu.Unlock()
		if calls := upstream.accounts(); len(calls) != 2 || calls[1] != resumeTestBob || len(entry.Attempts) < 1 || entry.Attempts[0].Account != resumeTestAlice {
			t.Fatalf("上游调用 %v、attempts %+v", calls, entry.Attempts)
		}
		if events != 2 || runtimeLogCount(service, "类型=无权限") != 1 {
			t.Fatalf("bob 的 403 应计入连续 403 并进阶梯冷却（不被成功侧清掉）：计数 %d: %v", events, serviceLogMessages(service.requests))
		}
	})
	t.Run("换号用完后第 3 个账号第 0 轮 401", func(t *testing.T) {
		upstream := &longRuntimeUpstream{streams: []string{cut("一，"), cut("二，"), ""}, errs: map[int]error{2: auth}}
		service := resumeService(t, upstream, three, nil)
		service.authRequired = newAuthRequiredRegistry("", service.requests)
		code, body, _ := resumeRun(t, service, nil, resumeChatBody)
		ok(t, service, code, body, "一，二，")
		if calls := upstream.accounts(); len(calls) != 3 || calls[2] != carol {
			t.Fatalf("上游调用 %v", calls)
		}
		if _, recorded := service.authRequired.entryOf(carol); !recorded || runtimeLogCount(service, "账号需要登录") != 1 {
			t.Fatalf("carol 的需要登录记录应仍在: %v", serviceLogMessages(service.requests))
		}
	})
	t.Run("换号用完后第 3 个账号第 0 轮 429", func(t *testing.T) {
		upstream := &longRuntimeUpstream{streams: []string{cut("一，"), cut("二，"), ""}, errs: map[int]error{2: quotaRPC()}}
		service := resumeService(t, upstream, three, nil)
		seedRateLimit(t, service, carol)
		code, body, _ := resumeRun(t, service, nil, resumeChatBody)
		ok(t, service, code, body, "一，二，")
		// 出过字的 alice、bob 只写第 1 档（没有预置档位），一个字都没出的 carol 照首事件升到第 2 档
		if runtimeLogCount(service, "连续限流=第 2 档") != 1 || runtimeLogCount(service, "连续限流=第 1 档") != 2 {
			t.Fatalf("carol 应照首事件升档: %v", serviceLogMessages(service.requests))
		}
		if service.workers.badAccountMemory().bad(resumeTestAlice) || service.workers.badAccountMemory().bad(resumeTestBob) {
			t.Fatal("出过字的账号坏号记忆多记了")
		}
	})
	t.Run("固定账号的救援轮 401", func(t *testing.T) {
		upstream := &longRuntimeUpstream{streams: []string{`[[` + longTextOnlyFrame("第一段，") + `]]`, ""}, errs: map[int]error{1: auth}}
		service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
		service.authRequired = newAuthRequiredRegistry("", service.requests)
		code, body, _ := resumeRun(t, service, pinnedAccountService{service, resumeTestAlice}, resumeChatBody)
		ok(t, service, code, body, "第一段，")
		if _, recorded := service.authRequired.entryOf(resumeTestAlice); !recorded || runtimeLogCount(service, "账号需要登录") != 1 {
			t.Fatalf("alice 的需要登录记录应仍在: %v", serviceLogMessages(service.requests))
		}
	})
}

// TestResumeSwitchFirstOutputSpeed 换号接着写完时请求日志的生成速度从第一个账号扣住第一个上游事件的时刻起算（交出的用量是各账号合并的）：新账号的尝试
// 晚开始也不影响首个分块的时刻
func TestResumeSwitchFirstOutputSpeed(t *testing.T) {
	const delay = 800 * time.Millisecond
	upstream := &longRuntimeUpstream{streams: resumeStreams(resumeQuotaTrailer)}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
	resumeSelections(t, func(index int, selection aistudio.AccountSelection) error {
		if index == 1 {
			// 换号的那次选号晚一些（新账号的尝试从这之后才开始扣住）
			time.Sleep(delay)
		}
		return nil
	})
	code, body, entry := resumeRun(t, service, nil, resumeChatBody)
	if code != http.StatusOK || protocolText(t, "chat", body) != "第一段，第二段，第三段。" || entry.Account != resumeTestBob {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	if entry.FirstOutput <= 0 || entry.FirstOutput >= delay/2 {
		t.Fatalf("首个分块时刻 = %s，应为第一个账号扣住第一个上游事件的时刻（早于换号等待 %s）", entry.FirstOutput, delay)
	}
}

// resumeFlagUpstream 记下每次生成调用的账号、通道与请求上的“允许救援换号”（GenerateRequest.ResumeSwitch）；fail 返回非空时按它失败，否则返回一段正文
type resumeFlagUpstream struct {
	channelRecorder
	flagMu sync.Mutex
	flags  []string
	fail   func(account, channel string) error
}

func (upstream *resumeFlagUpstream) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	channel := ""
	if lease, ok := aistudio.AccountLeaseFromContext(ctx); ok {
		channel = string(lease.Channel())
		lease.RecordGenerationSent()
	}
	upstream.flagMu.Lock()
	upstream.flags = append(upstream.flags, fmt.Sprintf("%s/%s/%v", request.AccountID, channel, request.ResumeSwitch))
	upstream.flagMu.Unlock()
	if upstream.fail != nil {
		if err := upstream.fail(request.AccountID, channel); err != nil {
			return nil, err
		}
	}
	events := make(chan aistudio.Event, 2)
	events <- aistudio.Event{Kind: aistudio.EventText, Text: "hello"}
	events <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "STOP"}
	close(events)
	return events, nil
}

func (upstream *resumeFlagUpstream) recorded() []string {
	upstream.flagMu.Lock()
	defer upstream.flagMu.Unlock()
	return slices.Clone(upstream.flags)
}

// runFullOutput 经 generateWithRetry 发一个 full- 请求（parent 为请求的 context），返回错误事件
func runFullOutput(t *testing.T, service *trackedService, parent context.Context, model string) error {
	t.Helper()
	request := aistudio.GenerateRequest{
		ID: "req-resume-flag", Model: model, Stream: true, FullOutput: true,
		Contents: []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}}}},
	}
	requestCtx, requestCancel := context.WithTimeout(parent, 20*time.Second)
	defer requestCancel()
	events := make(chan aistudio.Event, 8)
	service.requests.start(parent, request, requestCancel)
	go service.generateWithRetry(parent, requestCtx, requestCancel, time.Now(), request, "", events, newGenerationDiagnostics(request, "未发送"))
	var err error
	for event := range events {
		if event.Kind == aistudio.EventError {
			err = event.Err
		}
	}
	return err
}

// TestResumeSwitchFlagWiring 生成服务按 3.12.4 设置请求上的“允许救援换号”（换号循环的接线；不允许时 aistudio 照第 14 行体面结束，见 aistudio 的
// TestResumeNoSwitch）：只能经 Build 处理的请求（Playground 已返回输入超过账号上限，buildOnly：带续写状态的尝试只用 Playground，换到的账号注定又是输入
// 超限）不允许；借自补充池的跨号池账号不允许，本号池的账号允许
func TestResumeSwitchFlagWiring(t *testing.T) {
	t.Run("只能经 Build", func(t *testing.T) {
		upstream := &resumeFlagUpstream{fail: func(account, channel string) error {
			if channel == string(aistudio.ChannelPlayground) {
				return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: inputCapMessage}
			}
			return nil
		}}
		both := []aistudio.Channel{aistudio.ChannelPlayground, aistudio.ChannelBuild}
		service, _ := inputLimitService(t, &inputLimitUpstream{}, both, map[string]inputLimitAccount{
			inputLimitA: {tier: aistudio.BenefitTierFree, playground: true, build: true},
		})
		service.service = upstream
		if err := runFullOutput(t, service, service.lifecycle, streamTestModel); err != nil {
			t.Fatalf("应在 Build 上完成: %v", err)
		}
		want := []string{inputLimitA + "/playground/true", inputLimitA + "/build/false"}
		if got := upstream.recorded(); !slices.Equal(got, want) {
			t.Fatalf("各次尝试 = %v，期望 %v", got, want)
		}
	})
	t.Run("借自补充池", func(t *testing.T) {
		normal, lent := "flag-normal@example.com", "flag-pro@example.com"
		env := newBorrowEnv(t, []string{normal}, nil, []string{lent}, 1, 1)
		env.cool(t, lent)
		env.promote(t, normal)
		env.lend(t, lent)
		var flags []string
		var flagMu sync.Mutex
		for _, account := range []string{normal, lent} {
			env.upstream.beforeAccount(account, func(_ context.Context, request aistudio.GenerateRequest) error {
				flagMu.Lock()
				flags = append(flags, fmt.Sprintf("%s/%v", request.AccountID, request.ResumeSwitch))
				flagMu.Unlock()
				return nil
			})
		}
		release := occupy(t, env.pool, normal)
		err := runFullOutput(t, env.service, aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal), testRuntimeModel)
		release()
		if err != nil {
			t.Fatal(err)
		}
		// 对照：补充池关闭后本号池的账号服务，允许换号
		env.disable()
		if err := runFullOutput(t, env.service, aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal), testRuntimeModel); err != nil {
			t.Fatal(err)
		}
		flagMu.Lock()
		defer flagMu.Unlock()
		if want := []string{lent + "/false", normal + "/true"}; !slices.Equal(flags, want) {
			t.Fatalf("各次尝试 = %v，期望 %v（跨号池借来的账号不允许换号）", flags, want)
		}
	})
}

// TestResumeSwitchEgressOnce 出口观测只记一次（第 5 节第 7 步 5a）：出过字的 alice 因 429/401 换号时照收到首事件记一次成功（裸限流的 429 另由冷却记一次
// 裸 429），不再按首事件错误记“其他失败”；bob 写完记一次成功（egressTotals 见 overload_legacy_test.go）
func TestResumeSwitchEgressOnce(t *testing.T) {
	for _, test := range []struct {
		name, trailer string
		bare          int
	}{
		{"429", resumeQuotaTrailer, 1},
		{"401", resumeAuthTrailer, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &longRuntimeUpstream{streams: resumeStreams(test.trailer)}
			service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
			service.egress = newEgressGuard(service.pool, service.requests)
			code, body, entry := resumeRun(t, service, nil, resumeChatBody)
			if code != http.StatusOK || protocolText(t, "chat", body) != "第一段，第二段，第三段。" || entry.Account != resumeTestBob {
				t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
			}
			if counts := egressTotals(service); counts.success != 2 || counts.other != 0 || counts.bare != test.bare {
				t.Fatalf("出口观测 = %+v，期望成功 2、其他失败 0、裸 429 %d", counts, test.bare)
			}
		})
	}
}

// TestResumeSwitchWaitWiring 换号等待重新给一个完整的首事件前期限（换号循环里的接线，见 generateContext.resumeSwitchWait）：alice 的第一个事件之前已等了
// 大半个首事件前期限（REQUEST_TIMEOUT），扣住期间救援轮遇 429 换号，换号的选号又要等一阵——新账号的尝试不因首事件前期限立即到期，照样写完
func TestResumeSwitchWaitWiring(t *testing.T) {
	const timeout = time.Second
	upstream := &longRuntimeUpstream{streams: resumeStreams(resumeQuotaTrailer), delays: map[int]time.Duration{0: timeout * 7 / 10}}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
	service.timeout.Store(int64(timeout))
	resumeSelections(t, func(index int, selection aistudio.AccountSelection) error {
		if index == 1 {
			// 换号的那次选号：比 alice 剩下的首事件前期限（约 300ms）长，比一个完整的期限短
			time.Sleep(timeout * 6 / 10)
		}
		return nil
	})
	code, body, entry := resumeRun(t, service, nil, resumeChatBody)
	if code != http.StatusOK || protocolText(t, "chat", body) != "第一段，第二段，第三段。" || strings.Count(body, `"finish_reason":"stop"`) != 1 ||
		entry.Account != resumeTestBob {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
}
