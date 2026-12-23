package app

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/camoufoxnative"
)

// 拦截换号（ANTI_TRUNCATION_BLOCK_SWITCH，docs/anti-truncation.md 3.12.2、3.14.6）在生成服务这一侧的测试：真实的 aistudio.Client 接在假上游上，经公开
// 协议入口发请求。内容拦截救援阶梯走到第 4 级时 aistudio 交出 *ResumableError（Cause 为 *aistudio.BlockedSwitchError）：换号循环认它可以换号，
// 新账号上的第一轮就是第 4 级；被换下的账号照“正常响应”记成功侧——不冷却、不复核、不标登录失效、不记 4xx 证据、不计连续失败（因此不退避）、
// 不计出口的其他失败，运行日志不写“账号切换”；下一次选号只用已启动的 Worker。long- 由续写运行接着写，客户端只看到一条回复

// blockSwitchReasonLabel 为拦截换号写进日志的原因
const blockSwitchReasonLabel = "上游拦截（prohibited_content）"

// blockSwitchWritten 为换号之前已写的正文（四轮各一句，都以句号结尾，没有被扣住的残句）
const blockSwitchWritten = "第一句。第二句。第三句。第四句。"

// blockSwitchStreams 为同一断点连续 4 次以 prohibited_content（编号 8）被拦截的四轮，加上换号后新账号上的一轮 last
func blockSwitchStreams(last string) []string {
	blocked := func(text string) string { return longFrames(text, 8, [3]int64{40, 20, 60}) }
	return []string{blocked("第一句。"), blocked("第二句。"), blocked("第三句。"), blocked("第四句。"), last}
}

// enableBlockSwitch 打开拦截换号（其余抗截断设置按默认）：之后开始的请求经 prepareAntiTruncation 取到 BlockSwitch
func enableBlockSwitch(service *trackedService) {
	settings := defaultAntiTruncationSettings
	settings.blockSwitch = true
	service.setAntiTruncation(settings)
}

// assertOldAccountUntouched 断言被换下的账号 old 没有因拦截换号被处理：不冷却、不复核（没有登录失效标记与疑似登录失效的暂停）、坏号记忆没有它、
// 没有 4xx 证据行；不计连续失败（没有“已连续 N 次失败”）、运行日志没有“账号切换”、请求日志没有“换号重试”；“准备换号”一行写“被上游拦截”
// （不写“因账号失败”）
func assertOldAccountUntouched(t *testing.T, service *trackedService, old string) {
	t.Helper()
	if service.pool.AccountCoolingDown(old, testRuntimeModel) || runtimeLogCount(service, "账号冷却 |") != 0 {
		t.Fatalf("被换下的账号不应冷却: %v", serviceLogMessages(service.requests))
	}
	if service.pool.AuthHold(old) != "" || runtimeLogCount(service, "账号需要登录") != 0 || service.workers.badAccountMemory().bad(old) {
		t.Fatalf("被换下的账号不应复核或标登录失效: hold=%q %v", service.pool.AuthHold(old), serviceLogMessages(service.requests))
	}
	if status, ok := service.pool.StatusOf(old); !ok || len(status.Cooldowns) != 0 {
		t.Fatalf("被换下的账号的冷却 = %+v", status.Cooldowns)
	}
	if progressCount(service, "上游返回 4xx") != 0 {
		t.Fatalf("不应记 4xx 证据: %v", serviceLogMessages(service.requests))
	}
	if progressCount(service, "已连续") != 0 || runtimeLogCount(service, "账号切换") != 0 || progressCount(service, "换号重试") != 0 {
		t.Fatalf("不应计连续失败、写账号切换或换号重试: %v", serviceLogMessages(service.requests))
	}
	if progressCount(service, "自动续写 | 第 4 轮被上游拦截，准备换号接着写 | 方式=") != 1 || progressCount(service, "因账号失败准备换号") != 0 ||
		progressCount(service, "本轮结束原因=prohibited_content | 原因="+blockSwitchReasonLabel+" | 已输出=") != 1 {
		t.Fatalf("“准备换号”应写 L4 一行: %v", serviceLogMessages(service.requests))
	}
}

// TestBlockSwitchFullOutput full- 扣住期间阶梯走到第 4 级（假时钟）：换号循环换到 bob、alice 被排除（带续写状态的选号限定 Playground）；bob 上的第一轮
// 是第 4 级的写法要求，客户端一次收到合并后的全文；alice 不冷却、不复核、没有 4xx 证据，出口不记其他失败（成功两次：alice 照正常响应记成功侧）；
// 不计连续失败、不退避：换号前后两次发送在假时钟上同一时刻（计入连续失败时会先退避 200ms）；请求日志有 L4 与 L5，账本目标账号为 bob，recovery 带
// switch 与 block_switch
func TestBlockSwitchFullOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		upstream := &longRuntimeUpstream{streams: blockSwitchStreams(longFrames("换了账号写完。", 1, [3]int64{300, 5, 305}))}
		var mu sync.Mutex
		var sentAt []time.Time
		service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, func(inner aistudio.ProtectedTransport) aistudio.ProtectedTransport {
			return aistudio.ProtectedTransportFunc(func(ctx context.Context, request aistudio.GenerateRequest, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
				mu.Lock()
				sentAt = append(sentAt, time.Now())
				mu.Unlock()
				return inner.DoProtected(ctx, request, rpc)
			})
		})
		service.egress = newEgressGuard(service.pool, service.requests)
		enableBlockSwitch(service)
		selections := resumeSelections(t, nil)
		code, body, entry := resumeRun(t, service, nil, resumeChatBody)
		if code != http.StatusOK || protocolText(t, "chat", body) != blockSwitchWritten+"换了账号写完。" || strings.Count(body, `"finish_reason":"stop"`) != 1 {
			t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
		}
		calls := upstream.accounts()
		if len(calls) != 5 || slices.ContainsFunc(calls[:4], func(account string) bool { return account != resumeTestAlice }) || calls[4] != resumeTestBob {
			t.Fatalf("上游调用 %v", calls)
		}
		if !strings.Contains(upstream.requests[4], aistudio.BlockedContinuationPrompts[2]) || !strings.Contains(upstream.requests[4], "第四句。") {
			t.Fatal("bob 上的第一轮应是第 4 级（补用户轮，带已写正文）")
		}
		got := selections()
		if len(got) != 2 || !got[1].PlaygroundOnly || !slices.Equal(got[1].ExcludedAccountIDs, []string{resumeTestAlice}) {
			t.Fatalf("选号条件 = %+v", got)
		}
		mu.Lock()
		gap := sentAt[4].Sub(sentAt[3])
		mu.Unlock()
		if gap != 0 {
			t.Fatalf("换号前后两次发送相隔 %s（假时钟），不应退避", gap)
		}
		assertOldAccountUntouched(t, service, resumeTestAlice)
		switchLine := "救援换号 | 第 4 轮 | 原账号=" + resumeTestAlice + " | 原因=" + blockSwitchReasonLabel + " | 已输出=" +
			itoa(int64(len(blockSwitchWritten))) + " 字节 | 新账号=" + resumeTestBob
		if progressCount(service, switchLine) != 1 || progressLogged(service, "未救回") {
			t.Fatalf("应写 L5 一行: %v", serviceLogMessages(service.requests))
		}
		if counts := egressTotals(service); counts.other != 0 || counts.bare != 0 || counts.success != 2 {
			t.Fatalf("出口观测 = %+v，期望成功 2、其他失败 0", counts)
		}
		if entry.Account != resumeTestBob || len(entry.Attempts) != 1 || entry.Attempts[0].Account != resumeTestAlice || entry.FinishReason != "stop" ||
			entry.Recovery != "recovered:prohibited_content,prohibited_content,prohibited_content,switch;block_rewrite,block_switch,block_skip" {
			t.Fatalf("访问日志 = account %q attempts %+v recovery %q finish %q", entry.Account, entry.Attempts, entry.Recovery, entry.FinishReason)
		}
	})
}

// TestBlockSwitchNoWarmWorker full- 拦截换号之后只用已启动的 Worker：号池里另一个账号 bob 没有已启动的 Worker（能现场冷启动）时不在请求路径上冷启动它，
// 写 `救援换号 | 未换成：…，交出已写内容`，按失败方式 partial 交出已写内容（200 + length），recovery 以 switch 结尾、带 block_switch，第 4 级没有发出、
// 不带 block_skip；alice 照样不处理
func TestBlockSwitchNoWarmWorker(t *testing.T) {
	upstream := &longRuntimeUpstream{streams: blockSwitchStreams(longFrames("不应发出。", 1, [3]int64{300, 5, 305}))}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
	enableBlockSwitch(service)
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	service.workers.accounts[resumeTestBob].worker = nil
	service.workers.accounts[resumeTestBob].warm.Store(false)
	service.workers.camoufox = "camoufox-test"
	service.workers.launch = func(ctx context.Context, accountID string, _ camoufoxnative.Options) (*aistudio.NativeWorker, error) {
		select {
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		worker, _ := aistudio.NewStubWorker(accountID, 0)
		return worker, nil
	}
	code, body, entry := resumeRun(t, service, nil, resumeChatBody)
	if code != http.StatusOK || protocolText(t, "chat", body) != blockSwitchWritten || strings.Count(body, `"finish_reason":"length"`) != 1 ||
		strings.Count(body, `"provider_finish_reason":"interrupted"`) != 1 {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	if calls := upstream.accounts(); len(calls) != 4 || slices.ContainsFunc(calls, func(account string) bool { return account != resumeTestAlice }) {
		t.Fatalf("上游调用 %v（不应在请求路径上冷启动 bob 再发）", calls)
	}
	if !progressLogged(service, "救援换号 | 未换成：") || !progressLogged(service, "，交出已写内容") || progressLogged(service, "救援换号 | 第 4 轮") {
		t.Fatalf("应写未换成: %v", serviceLogMessages(service.requests))
	}
	if entry.Account != resumeTestAlice || entry.FinishReason != "max_tokens" ||
		entry.Recovery != "partial:prohibited_content,prohibited_content,prohibited_content,switch;block_rewrite,block_switch" {
		t.Fatalf("访问日志 = account %q recovery %q finish %q", entry.Account, entry.Recovery, entry.FinishReason)
	}
	assertOldAccountUntouched(t, service, resumeTestAlice)
}

// TestBlockSwitchLongRelay long- 已交出后阶梯走到第 4 级：转发不交出这个错误、不经 settleStreamError，续写运行在 bob 上接着写，客户端收到一条连续的回复
// （只有一个回复 ID、没有错误事件）；alice 不冷却、不复核、没有 4xx 证据，出口不记其他失败；请求日志有 L4、L5，账本目标账号为 bob、recovery 带
// block_switch
func TestBlockSwitchLongRelay(t *testing.T) {
	upstream := &longRuntimeUpstream{streams: blockSwitchStreams(longFrames("换了账号写完。", 1, [3]int64{300, 5, 305}))}
	service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
	service.egress = newEgressGuard(service.pool, service.requests)
	enableBlockSwitch(service)
	code, body, entry := longResumeRun(t, service, nil, longResumeChatStream)
	if code != http.StatusOK || protocolText(t, "chat-stream", body) != blockSwitchWritten+"换了账号写完。" ||
		!strings.Contains(body, longResumeChatStream.finish) {
		t.Fatalf("状态 %d: %s: %v", code, body, serviceLogMessages(service.requests))
	}
	singleReply(t, "chat-stream", body)
	calls := upstream.accounts()
	if len(calls) != 5 || slices.ContainsFunc(calls[:4], func(account string) bool { return account != resumeTestAlice }) || calls[4] != resumeTestBob {
		t.Fatalf("上游调用 %v", calls)
	}
	assertOldAccountUntouched(t, service, resumeTestAlice)
	switchLine := "救援换号 | 第 4 轮 | 原账号=" + resumeTestAlice + " | 原因=" + blockSwitchReasonLabel + " | 已输出=" +
		itoa(int64(len(blockSwitchWritten))) + " 字节 | 新账号=" + resumeTestBob
	if progressCount(service, switchLine) != 1 || progressLogged(service, "救援换号前写回账号状态失败") {
		t.Fatalf("应写 L5 一行: %v", serviceLogMessages(service.requests))
	}
	if counts := egressTotals(service); counts.other != 0 || counts.bare != 0 {
		t.Fatalf("出口观测 = %+v，期望其他失败 0", counts)
	}
	if entry.Account != resumeTestBob || len(entry.Attempts) != 1 || entry.Attempts[0].Account != resumeTestAlice ||
		entry.Recovery != "recovered:prohibited_content,prohibited_content,prohibited_content,switch;block_rewrite,block_switch,block_skip" {
		t.Fatalf("访问日志 = account %q attempts %+v recovery %q", entry.Account, entry.Attempts, entry.Recovery)
	}
}

// TestBlockSwitchClassification 生成服务对 *aistudio.BlockedSwitchError 的归类：可换号（请求已结束时不换）、不计出口的其他失败、续写运行不按登录失效或
// 额度失败补计、换号上限用完时的文本带着原因（Cause 不为 nil，没有 %!w）；“准备换号”一行写 L4（不写错误），账号失败的写法不变
func TestBlockSwitchClassification(t *testing.T) {
	blocked := &aistudio.BlockedSwitchError{Reason: "prohibited_content"}
	resumable := &aistudio.ResumableError{State: &aistudio.ResumeState{}, Cause: blocked, Reason: blockSwitchReasonLabel, Round: 4, Bytes: 10, Output: true}
	if !retryableGenerateAccountError(context.Background(), resumable) || !retryableGenerateAccountError(context.Background(), blocked) {
		t.Fatal("拦截换号应可换号")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if retryableGenerateAccountError(canceled, resumable) {
		t.Fatal("请求已结束时不应换号")
	}
	if egressCountsOther(resumable) || egressCountsOther(blocked) {
		t.Fatal("拦截换号不应计入出口的其他失败")
	}
	policy := quotaSwitchPolicy{counted: true, dailyLimit: normalQuotaSwitchLimit, rateLimit: normalRateLimitSwitchLimit}
	quota := primaryQuotaTracker{policy: policy}
	if auth, counted := countRelayedSwitch(blocked, resumeTestAlice, policy, &quota); auth || counted || quota.hits() != 0 {
		t.Fatalf("拦截换号不应补计登录失效或额度失败: auth=%v counted=%v hits=%d", auth, counted, quota.hits())
	}
	if err := relaySwitchStop(generateSwitchCeiling, 0, false, false, &quota, blocked); err == nil || strings.Contains(err.Error(), "%!") ||
		!strings.HasSuffix(err.Error(), ": "+blockSwitchReasonLabel) {
		t.Fatalf("换号上限用完时的文本 = %v", err)
	}
	progress := aistudio.ContinuationProgress{
		Stage: aistudio.ContinuationSwitching, Mode: "模拟续写", Round: 4, RoundFinish: "prohibited_content", Stop: blockSwitchReasonLabel, Err: blocked,
		VisibleBytes: 24, Output: 80, Total: 8192,
	}
	want := "自动续写 | 第 4 轮被上游拦截，准备换号接着写 | 方式=模拟续写 | 本轮结束原因=prohibited_content | 原因=" + blockSwitchReasonLabel +
		" | 已输出=24 字节 | 累计输出=80 | 总上限=8192"
	if got := continuationSwitchingMessage(progress); got != want {
		t.Fatalf("L4 = %q\n期望 %q", got, want)
	}
	progress.Err, progress.Stop = quotaRPC(), aistudio.ResumeCauseQuota
	if got := continuationSwitchingMessage(progress); !strings.HasPrefix(got, "自动续写 | 第 4 轮因账号失败准备换号接着写 | ") || !strings.Contains(got, " | 错误=") {
		t.Fatalf("账号失败的写法不应改变: %q", got)
	}
}
