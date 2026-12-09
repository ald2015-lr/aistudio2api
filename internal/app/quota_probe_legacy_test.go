package app

import (
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 额度试探关闭（QUOTA_PROBE_LIMIT=0）时与没有这项功能时相同（规格第 9 节）：集成测试 I1、I3、I12 的场景按假时钟走，冷启动次数、上游调用、
// 用时、错误与 Retry-After 都是原有行为，请求进度里没有任何额度试探的文字，守卫不记任何状态

// expectProbeOff 断言守卫没有任何记录、闸门不在刹车中，请求进度里没有额度试探的文字
func expectProbeOff(t *testing.T, env *quotaProbeEnv) {
	t.Helper()
	if statuses := env.guard.snapshot(); len(statuses) != 0 || env.guard.gate.engaged.Load() || env.guard.active.Load() != 0 {
		t.Fatalf("关闭时不应有任何记录：%+v", statuses)
	}
	noProbeText(t, env.service)
}

// TestQuotaProbeLegacyBurst I1 的场景（热账号每日额度用完后 4 个请求同时到来，6 个备用账号也都每日额度用完、OTHER_QUEUE_WAIT=30s）：
// 原有行为是 4 个请求同时各自现场冷启动（同时 4 个），每日额度用完后其中两个再冷启动剩下的 2 个备用账号（共 6 次，每个备用账号一次），
// 另外两个请求按账号全部忙碌等它们；4.002s 时全部以额度不足（其余候选全部冷却，不是额度试探暂停中）结束，Retry-After 为备用账号的
// 每日额度恢复时刻
func TestQuotaProbeLegacyBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 6)
		env := newQuotaProbeEnv(t, 2*time.Second, 0, []string{warm}, standby)
		env.service.setOtherQueueWait(30 * time.Second)
		countJitter(env.service)
		env.upstream.failAll(dailyQuotaFailure, warm)
		env.setEnabled(t, false, standby...)
		if _, err, _ := runModelRequest(t, env.service, "req-stage", "", testRuntimeModel); err == nil {
			t.Fatal("热账号每日额度用完的请求应以额度失败结束")
		}
		env.setEnabled(t, true, standby...)
		env.upstream.failAll(dailyQuotaFailure, standby...)
		results := runConcurrent(t, env.service, "req-legacy-burst", 4)
		recovery, _, ok := modelCooldownUntil(t, env.pool, standby[0], testRuntimeModel)
		if !ok {
			t.Fatal("备用账号应在每日额度冷却中")
		}
		hits := 0
		cold := 2*time.Second + switchLatency
		for _, result := range results {
			quota := expectQuotaError(t, result.err)
			if quota.Kind != aistudio.QuotaFailSwitchLimit || quota.Reason != primaryQuotaReasonCooling || !quota.Until.Equal(recovery) {
				t.Fatalf("%s 的额度不足 = %+v，期望其余候选全部冷却、Until 为每日额度恢复 %s", result.id, quota, recovery)
			}
			expectRetryAfter(t, quota, time.Until(recovery), time.Until(recovery))
			if result.elapsed != 2*cold {
				t.Fatalf("%s 用时 %s，期望两轮冷启动之后（%s）", result.id, result.elapsed, 2*cold)
			}
			hits += quota.QuotaHits
			for _, message := range requestProgress(env.service, result.id) {
				if strings.Contains(message, "立即返回 429") && !strings.HasPrefix(message, "换号上限，立即返回 429 | 原因="+primaryQuotaReasonCooling) {
					t.Fatalf("%s 的结束进度 = %q，期望换号上限（其余候选全部冷却）", result.id, message)
				}
			}
		}
		if hits != 6 {
			t.Fatalf("额度失败合计 %d 次，期望每个备用账号一次（6 次）", hits)
		}
		if launches, peak := env.launches.Load(), env.peak.Load(); launches != 6 || peak != 4 {
			t.Fatalf("冷启动 %d 次、同时最多 %d 个，期望原有行为：4 个同时冷启动，6 个备用账号各一次", launches, peak)
		}
		// 第一轮按发出顺序各冷启动一个；第二轮两个请求同时选号，谁先冷启动剩下的哪个账号不定
		if launched := env.launchedAccounts(); len(launched) != 6 || !slices.Equal(launched[:4], standby[:4]) ||
			!slices.Equal(sortedUnique(launched), standby) {
			t.Fatalf("冷启动 = %v，期望每个备用账号各一次（前 4 个按发出顺序）", launched)
		}
		if calls := len(env.upstream.called()); calls != 1+6 {
			t.Fatalf("上游调用 %d 次，期望热账号 1 次 + 备用账号各 1 次", calls)
		}
		expectProbeOff(t, env)
	})
}

// TestQuotaProbeLegacyConcurrentColdStarts I3 的场景（试探账号有额度、回复要 10s 才结束）：原有行为是 3 个请求同时各自现场冷启动
// （同时 3 个，共 3 次），各自 2s 冷启动后完成，没有谁等谁
func TestQuotaProbeLegacyConcurrentColdStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 4)
		env := newQuotaProbeEnv(t, 2*time.Second, 0, []string{warm}, standby)
		const hold = 10 * time.Second
		env.service.service = &heldUpstream{switchUpstream: env.upstream, hold: func(_ string, index int) time.Duration {
			if index == 2 {
				return hold
			}
			return 0
		}}
		env.service.setOtherQueueWait(30 * time.Second)
		env.upstream.failAll(dailyQuotaFailure, warm)
		env.setEnabled(t, false, standby...)
		if _, err, _ := runModelRequest(t, env.service, "req-stage", "", testRuntimeModel); err == nil {
			t.Fatal("热账号每日额度用完的请求应以额度失败结束")
		}
		env.setEnabled(t, true, standby...)
		results := runConcurrent(t, env.service, "req-legacy-cold", 3)
		elapsed := make([]time.Duration, 0, len(results))
		for _, result := range results {
			if result.err != nil || result.text != "hello" {
				t.Fatalf("%s：text=%q err=%v", result.id, result.text, result.err)
			}
			elapsed = append(elapsed, result.elapsed)
		}
		slices.Sort(elapsed)
		// 开启时（TestQuotaProbeIntegrationSuccessReleases）其余请求要等试探收到首个事件（2.001s）之后才扩容，最快 4.002s 完成；
		// 关闭时不等试探：3 个请求同时各自冷启动，两个在 2.001s 完成，持有回复的那个再过 10s
		cold := 2*time.Second + switchLatency
		if want := []time.Duration{cold, cold, cold + hold}; !slices.Equal(elapsed, want) {
			t.Fatalf("用时 = %v（假时钟），期望 %v：不等其他请求的冷启动结果", elapsed, want)
		}
		if launches, peak := env.launches.Load(), env.peak.Load(); launches != 3 || peak != 3 {
			t.Fatalf("冷启动 %d 次、同时最多 %d 个，期望 3 个请求同时各冷启动一个备用账号", launches, peak)
		}
		if launched := env.launchedAccounts(); !slices.Equal(launched, standby[:3]) {
			t.Fatalf("冷启动 = %v，期望按顺序 %v", launched, standby[:3])
		}
		if calls := len(env.upstream.called()); calls != 1+3 {
			t.Fatalf("上游调用 %d 次，期望热账号 1 次 + 3 个请求各 1 次", calls)
		}
		expectProbeOff(t, env)
	})
}

// TestQuotaProbeLegacyBusyExpansion I12 的场景（热 Worker 都在忙、备用账号可以扩容，第一个扩容出来的账号每日额度用完）：
// 原有行为是照常为备用账号后台扩容（不看名额）：第一个每日额度用完后再扩容第二个，由它服务；热 Worker 在忙、名额被占着的那种情况不存在
func TestQuotaProbeLegacyBusyExpansion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm, busy = "probe-warm@example.com", "probe-busy@example.com"
		standby := quotaProbeIDs("probe-standby", 3)
		env := newQuotaProbeEnv(t, 2*time.Second, 0, []string{warm, busy}, standby)
		env.service.setOtherQueueWait(30 * time.Second)
		env.upstream.failAll(dailyQuotaFailure, warm)
		env.setEnabled(t, false, append([]string{busy}, standby...)...)
		if _, err, _ := runModelRequest(t, env.service, "req-stage", "", testRuntimeModel); err == nil {
			t.Fatal("热账号每日额度用完的请求应以额度失败结束")
		}
		env.setEnabled(t, true, append([]string{busy}, standby...)...)
		release := holdLease(t, env.pool, busy)
		defer release()
		env.upstream.failAll(dailyQuotaFailure, standby[0])
		text, err, _ := runModelRequest(t, env.service, "req-legacy-expand", "", testRuntimeModel)
		if err != nil || text != "hello" {
			t.Fatalf("text=%q err=%v，期望扩容出来的账号完成", text, err)
		}
		// 先扩容第一个备用账号，它每日额度用完后再扩容第二个，由它完成。第一个扩容结束的时刻它的 Worker 可能还不在热 Worker 的快照里，
		// 这时同一次选号接着扩容第二个（用时少 1ms），之后的复查也可能再扩容第三个（原有规则：扩容结束后每次复查各扩容一个）：
		// 用时与之后的扩容不计
		if launched := env.launchedAccounts(); len(launched) < 2 || !slices.Equal(launched[:2], standby[:2]) {
			t.Fatalf("冷启动 = %v，期望先依次扩容 %v", launched, standby[:2])
		}
		if calls := env.upstream.accounts(); !slices.Equal(calls, []string{warm, standby[0], standby[1]}) {
			t.Fatalf("上游调用 = %v，期望热账号、第一个扩容的账号、第二个扩容的账号各一次", calls)
		}
		expectProbeOff(t, env)
	})
}
