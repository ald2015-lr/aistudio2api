package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 额度试探 P3 的观察方（quota_probe_watch.go）、状态（quota_probe_admin.go）与 keepWarm 的维护（quotaProbeTick）。
// 时间都按假时钟（fakeClock 或 synctest 气泡）

// quotaWatchHarness 为接了观察方的额度试探：lines 为写出的状态行（“级别 文字”），service 只带守卫与观察方（给 quotaProbeTick 与状态用）
type quotaWatchHarness struct {
	*quotaProbeHarness
	watch   *quotaProbeWatch
	service *trackedService
	linesMu sync.Mutex
	lines   []string
}

// newQuotaWatchHarness 建立上限为 limit、接了观察方的额度试探（P2 的测试环境另把事件交给观察方）
func newQuotaWatchHarness(t *testing.T, limit int) *quotaWatchHarness {
	t.Helper()
	base := newQuotaProbeHarness(t, limit)
	harness := &quotaWatchHarness{quotaProbeHarness: base}
	harness.watch = newQuotaProbeWatch(nil, base.guard.clock, base.guard.params.learnWindow)
	harness.watch.logf = func(level string, message string) {
		harness.linesMu.Lock()
		harness.lines = append(harness.lines, level+" "+message)
		harness.linesMu.Unlock()
	}
	base.guard.onChange = func(events []quotaProbeEvent) {
		base.mu.Lock()
		base.events = append(base.events, events...)
		base.mu.Unlock()
		harness.watch.observe(events)
	}
	harness.service = &trackedService{quotaProbe: base.guard, quotaWatch: harness.watch}
	return harness
}

// takeLines 返回并清空写出的状态行
func (harness *quotaWatchHarness) takeLines() []string {
	harness.linesMu.Lock()
	defer harness.linesMu.Unlock()
	lines := harness.lines
	harness.lines = nil
	return lines
}

// expectLines 断言写出的状态行逐字等于 want（之后清空）
func (harness *quotaWatchHarness) expectLines(step string, want ...string) {
	harness.t.Helper()
	got := harness.takeLines()
	if !slices.Equal(got, want) {
		harness.t.Fatalf("%s：状态行\n%s\n期望\n%s", step, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// tick 按当前假时钟跑一次 keepWarm 的额度试探维护
func (harness *quotaWatchHarness) tick() {
	harness.service.quotaProbeTick()
}

// quotaLine 返回一行状态日志的期望文字
func quotaLine(level string, key gateKey, state string, inflight int, streak int, blocked int, extra string) string {
	return fmt.Sprintf("%s 额度试探 | 模型=%s | 号池=%s | 状态=%s | 在途=%d | 连续失败=%d | 近 1 分钟拦下=%d%s",
		level, key.model, overloadPoolLabel(key.partition), state, inflight, streak, blocked, extra)
}

// attachQuotaWatch 给测试直接构造的生成服务接上观察方（写进它的请求日志），返回观察方。要在有流量之前调用
func attachQuotaWatch(service *trackedService) *quotaProbeWatch {
	guard := service.quotaProbeGuard()
	watch := newQuotaProbeWatch(service.requests, guard.clock, guard.params.learnWindow)
	service.quotaWatch = watch
	guard.onChange = watch.observe
	return watch
}

// quotaWatchLines 返回请求日志里的额度试探状态行（按写入顺序）
func quotaWatchLines(requests *requestRegistry) []string {
	var lines []string
	for _, message := range serviceLogMessages(requests) {
		if strings.HasPrefix(message, "额度试探 | ") {
			lines = append(lines, message)
		}
	}
	return lines
}

// TestQuotaProbeWatchLines 14. 每种状态变化的行逐字与级别：冷启动失败新建记录进入学习期（连续失败=1）与非冷启动的每日额度失败进入学习期
// （连续失败=0）、进入暂停、试探失败、试探没有证据回到学习期、成功退出、学习期到时由 keepWarm 的维护退出、到期后长时间没有请求退出、设置关闭
func TestQuotaProbeWatchLines(t *testing.T) {
	harness := newQuotaWatchHarness(t, 1)
	guard := harness.guard
	window := guard.params.learnWindow
	keyA, keyB, keyC := quotaProbeKeyA, quotaProbeKeyB, quotaProbeKeyC
	t0 := harness.clock.Now()
	guard.coldFailure(nil, keyA)
	guard.observeDaily(keyB)
	harness.expectLines("进入学习期",
		quotaLine("INFO", keyA, "学习中", 0, 1, 0, " | 学习至="+overloadClockText(t0.Add(window))),
		quotaLine("INFO", keyB, "学习中", 0, 0, 0, " | 学习至="+overloadClockText(t0.Add(window))),
	)
	harness.clock.Advance(quotaProbeWatchInterval)
	guard.coldFailure(nil, keyA)
	until := guard.coldFailure(nil, keyA).until
	harness.expectLines("进入暂停", quotaLine("WARN", keyA, "暂停中", 0, 3, 0, " | 级别=0 | 恢复="+overloadClockText(until)))
	harness.expire(keyA)
	guard.coldFailure(harness.claim(keyA), keyA)
	status := harness.mustStatus(keyA, "paused")
	harness.expectLines("试探失败",
		quotaLine("WARN", keyA, "暂停中", 0, 4, 0, " | 级别=1 | 恢复="+overloadClockText(status.until)+" | 原因=试探失败"))
	harness.expire(keyA)
	resumedAt := harness.clock.Now()
	guard.release(harness.claim(keyA), "冷启动失败")
	harness.expectLines("回到学习期", quotaLine("INFO", keyA, "学习中", 0, 4, 0,
		" | 学习至="+overloadClockText(resumedAt.Add(window))+" | 级别=1 | 原因=试探没有额度证据（冷启动失败）"))
	harness.clock.Advance(quotaProbeWatchInterval)
	guard.observeSuccess(keyA)
	harness.expectLines("成功", quotaLine("INFO", keyA, "已退出", 0, 4, 0, " | 原因=成功"))

	// 学习期到时：没有任何判断，keepWarm 的维护按 sweepEvery 顺带清理，写退出行
	harness.clock.Set(t0.Add(window))
	harness.tick()
	harness.expectLines("学习期到时", quotaLine("INFO", keyB, "已退出", 0, 0, 0, " | 原因=10 分钟内没有每日额度失败"))
	if guard.active.Load() != 0 {
		t.Fatal("学习期到时应删掉记录")
	}

	// 到期后 10 分钟没有请求：闸门解除与删记录在同一批里，写一行“已退出”，解除暂停不另算一次变化。B 刚写过退出行，重新进入学习期与
	// 暂停都积压着，这一行补写时并进合并说明
	until = harness.trip(keyB)
	harness.expectLines("一分钟内的进入学习期与暂停")
	harness.clock.Set(until.Add(guard.params.idleRelease))
	harness.tick()
	harness.expectLines("到期后没有请求", quotaLine("INFO", keyB, "已退出", 0, 3, 0,
		" | 原因=到期后 10 分钟没有请求 | 60 秒内合并 3 次变化（进入学习 1、暂停 1、解除暂停 0、退出 1）"))

	// 设置关闭：学习中的键退出，在途为 0、连续失败为这个键最近一次的
	harness.clock.Advance(quotaProbeWatchInterval)
	guard.coldFailure(nil, keyC)
	guard.coldFailure(nil, keyC)
	harness.takeLines()
	harness.clock.Advance(quotaProbeWatchInterval)
	guard.setLimit(0)
	harness.expectLines("设置关闭", quotaLine("INFO", keyC, "已退出", 0, 2, 0, " | 原因=设置关闭"))
}

// TestQuotaProbeWatchRateLimit 15. 同键每分钟最多一行：t0 的变化立即写；t0+59.999s 的变化积压，此时补写不写；t0+60s 补写最后状态并带合并说明。
// 键互不影响。一分钟内学习→暂停→回到学习只写一行（暂停 1、解除暂停 1）。设置关闭的退出不受限频（与模型过载相同）：一分钟内的第二行立即写
func TestQuotaProbeWatchRateLimit(t *testing.T) {
	harness := newQuotaWatchHarness(t, 1)
	guard := harness.guard
	keyA, keyB, keyC := quotaProbeKeyA, quotaProbeKeyB, quotaProbeKeyC
	t0 := harness.clock.Now()
	guard.observeDaily(keyA)
	harness.expectLines("t0", quotaLine("INFO", keyA, "学习中", 0, 0, 0, " | 学习至="+overloadClockText(t0.Add(guard.params.learnWindow))))
	harness.clock.Set(t0.Add(quotaProbeWatchInterval - time.Millisecond))
	var until time.Time
	for range guard.params.tripStreak {
		until = guard.coldFailure(nil, keyA).until
	}
	harness.tick()
	harness.expectLines("t0+59.999s")
	if harness.watch.pendingKeys.Load() != 1 {
		t.Fatalf("积压的键数 = %d，期望 1", harness.watch.pendingKeys.Load())
	}
	// 键互不影响：B 的第一行照常立即写
	guard.observeDaily(keyB)
	harness.expectLines("另一个键", quotaLine("INFO", keyB, "学习中", 0, 0, 0,
		" | 学习至="+overloadClockText(harness.clock.Now().Add(guard.params.learnWindow))))
	harness.clock.Set(t0.Add(quotaProbeWatchInterval))
	harness.tick()
	harness.expectLines("t0+60s", quotaLine("WARN", keyA, "暂停中", 0, 3, 0,
		" | 级别=0 | 恢复="+overloadClockText(until)+" | 60 秒内合并 1 次变化（进入学习 0、暂停 1、解除暂停 0、退出 0）"))
	if harness.watch.pendingKeys.Load() != 0 {
		t.Fatal("补写之后不应再有积压")
	}

	// 学习→暂停→回到学习：暂停 10 秒（测试参数），一分钟内回到学习期，到时只写一行
	guard.params.pauseBase = 10 * time.Second
	start := harness.clock.Now()
	guard.observeDaily(keyC)
	harness.takeLines()
	harness.clock.Set(start.Add(10 * time.Second))
	for range guard.params.tripStreak {
		guard.coldFailure(nil, keyC)
	}
	harness.expire(keyC)
	resumedAt := harness.clock.Now()
	guard.release(harness.claim(keyC), "冷启动失败")
	harness.tick()
	harness.expectLines("一分钟内")
	harness.clock.Set(start.Add(quotaProbeWatchInterval))
	harness.tick()
	harness.expectLines("学习→暂停→学习", quotaLine("INFO", keyC, "学习中", 0, 3, 0,
		" | 学习至="+overloadClockText(resumedAt.Add(guard.params.learnWindow))+" | 级别=0 | 原因=试探没有额度证据（冷启动失败）"+
			" | 60 秒内合并 2 次变化（进入学习 0、暂停 1、解除暂停 1、退出 0）"))

	// 设置关闭：C 刚写过一行（不满一分钟）也立即写退出行；A、B 同样
	harness.clock.Advance(10 * time.Second)
	guard.setLimit(0)
	lines := harness.takeLines()
	if len(lines) != 3 || !slices.Contains(lines, quotaLine("INFO", keyC, "已退出", 0, 3, 0, " | 原因=设置关闭")) {
		t.Fatalf("设置关闭的退出行 = %q，期望 3 行、C 不等满一分钟", lines)
	}
	if harness.watch.pendingKeys.Load() != 0 {
		t.Fatal("设置关闭的退出行立即写出，不应积压")
	}
	harness.clock.Advance(quotaProbeWatchInterval)
	harness.tick()
	harness.expectLines("设置关闭之后")
}

// TestQuotaProbeWatchSettingsOffMergesPending 设置关闭的退出行并进积压的变化：一分钟内暂停、没有补写，设置关闭时只写一行“已退出”，
// 合并说明计入积压的暂停
func TestQuotaProbeWatchSettingsOffMergesPending(t *testing.T) {
	harness := newQuotaWatchHarness(t, 1)
	guard := harness.guard
	guard.observeDaily(quotaProbeKeyA)
	harness.takeLines()
	harness.clock.Advance(time.Second)
	for range guard.params.tripStreak {
		guard.coldFailure(nil, quotaProbeKeyA)
	}
	harness.expectLines("积压")
	harness.clock.Advance(time.Second)
	guard.setLimit(0)
	harness.expectLines("设置关闭", quotaLine("INFO", quotaProbeKeyA, "已退出", 0, 3, 0,
		" | 原因=设置关闭 | 60 秒内合并 2 次变化（进入学习 0、暂停 1、解除暂停 0、退出 1）"))
}

// TestQuotaProbeWatchSettingsOffEndedLearning 设置关闭时学习期已结束、还没等到清理的记录（清理每 30 秒顺带一次）不计入设置行的解除数，
// 退出行的原因与清理相同（10 分钟内没有每日额度失败），按普通限频写；只有仍在学习期的写“原因=设置关闭”，两者的个数与解除数一致
func TestQuotaProbeWatchSettingsOffEndedLearning(t *testing.T) {
	harness := newQuotaWatchHarness(t, 1)
	guard := harness.guard
	window := guard.params.learnWindow
	keyA, keyB := quotaProbeKeyA, quotaProbeKeyB
	t0 := harness.clock.Now()
	guard.observeDaily(keyA)
	guard.observeDaily(keyB)
	harness.takeLines()
	// B 在学习期中间又有一次每日额度失败，学习期顺延；A 的学习期到时，没有判断、也没有 keepWarm 的维护，记录还在
	harness.clock.Set(t0.Add(window / 2))
	guard.observeDaily(keyB)
	harness.clock.Set(t0.Add(window + time.Second))
	if guard.active.Load() != 2 {
		t.Fatalf("设置关闭之前应还有 2 条记录，实际 %d", guard.active.Load())
	}
	if _, released := guard.setLimit(0); released != 1 {
		t.Fatalf("设置关闭解除 %d 个，期望只有仍在学习期的 B", released)
	}
	harness.expectLines("设置关闭",
		quotaLine("INFO", keyA, "已退出", 0, 0, 0, " | 原因=10 分钟内没有每日额度失败"),
		quotaLine("INFO", keyB, "已退出", 0, 0, 0, " | 原因=设置关闭"))

	// 学习期已结束的退出不是设置关闭：一分钟内写过行时照常积压，到时由 keepWarm 补写并带合并说明（学习期缩短为 30 秒才能在一分钟内到时）
	harness = newQuotaWatchHarness(t, 1)
	guard = harness.guard
	guard.params.learnWindow = 30 * time.Second
	t0 = harness.clock.Now()
	guard.observeDaily(keyA)
	harness.takeLines()
	harness.clock.Set(t0.Add(31 * time.Second))
	if _, released := guard.setLimit(0); released != 0 {
		t.Fatalf("学习期已结束的记录不应计入解除数，实际 %d", released)
	}
	harness.expectLines("一分钟内")
	harness.clock.Set(t0.Add(quotaProbeWatchInterval - time.Millisecond))
	harness.tick()
	harness.expectLines("不满一分钟")
	harness.clock.Set(t0.Add(quotaProbeWatchInterval))
	harness.tick()
	harness.expectLines("补写", quotaLine("INFO", keyA, "已退出", 0, 0, 0,
		" | 原因=30s内没有每日额度失败 | 60 秒内合并 1 次变化（进入学习 0、暂停 0、解除暂停 0、退出 1）"))
}

// TestQuotaProbeWatchBlockedWindow 16. 近 1 分钟拦下按秒数落在 (now−60, now] 计：t0 拦下 3 个、t0+30s 拦下 2 个，t0+59s 的行写 5，
// t0+60s 只剩 2；本段拦下在重新进入学习期时清零；只有拦下、没有状态的键 60 秒后删掉
func TestQuotaProbeWatchBlockedWindow(t *testing.T) {
	harness := newQuotaWatchHarness(t, 1)
	guard := harness.guard
	key := quotaProbeKeyA
	guard.observeDaily(key)
	harness.takeLines()
	harness.clock.Advance(quotaProbeWatchInterval + time.Second)
	t0 := harness.clock.Now()
	block := func(count int) {
		for range count {
			guard.noteBlocked(quotaProbeDecision{key: key, verdict: quotaProbeWait})
		}
	}
	block(3)
	harness.clock.Set(t0.Add(30 * time.Second))
	block(2)
	harness.clock.Set(t0.Add(59 * time.Second))
	var until time.Time
	for range guard.params.tripStreak {
		until = guard.coldFailure(nil, key).until
	}
	harness.expectLines("t0+59s", quotaLine("WARN", key, "暂停中", 0, 3, 5, " | 级别=0 | 恢复="+overloadClockText(until)))
	harness.watch.mu.Lock()
	later := harness.watch.keys[key].blockedWithin(t0.Add(60 * time.Second))
	harness.watch.mu.Unlock()
	if later != 2 {
		t.Fatalf("t0+60s 的近 1 分钟拦下 = %d，期望 2", later)
	}
	if got := harness.watch.segmentBlocked(key); got != 5 {
		t.Fatalf("本段拦下 = %d，期望 5", got)
	}
	guard.observeSuccess(key)
	guard.observeDaily(key)
	if got := harness.watch.segmentBlocked(key); got != 0 {
		t.Fatalf("重新进入学习期后本段拦下 = %d，期望 0", got)
	}

	// 只有拦下的键：60 秒内保留，之后删掉
	orphan := quotaProbeKeyC
	orphanAt := harness.clock.Now()
	guard.noteBlocked(quotaProbeDecision{key: orphan, verdict: quotaProbeWait})
	harness.watch.flush(orphanAt.Add(59 * time.Second))
	harness.watch.mu.Lock()
	_, kept := harness.watch.keys[orphan]
	harness.watch.mu.Unlock()
	harness.watch.flush(orphanAt.Add(60 * time.Second))
	harness.watch.mu.Lock()
	_, still := harness.watch.keys[orphan]
	harness.watch.mu.Unlock()
	if !kept || still {
		t.Fatalf("只有拦下的键：59 秒时保留=%v，60 秒时保留=%v，期望保留、删掉", kept, still)
	}
}

// TestQuotaProbeWatchStaleEvents 17. 乱序交出的事件按 seq 只留最新的状态：较大的 seq 先到时，较小的不再改变状态，也不写行；
// 设置关闭之前的状态变化（seq 不大于它的）同样丢弃；拦下照样计数
func TestQuotaProbeWatchStaleEvents(t *testing.T) {
	clock := newFakeClock(gateTestStart)
	watch := newQuotaProbeWatch(nil, clock.Now, 10*time.Minute)
	var lines []string
	watch.logf = func(level string, message string) { lines = append(lines, level+" "+message) }
	key := quotaProbeKeyA
	now := clock.Now()
	watch.observe([]quotaProbeEvent{{kind: quotaProbeTripped, key: key, at: now, until: now.Add(2 * time.Minute), streak: 3, seq: 5}})
	watch.observe([]quotaProbeEvent{
		{kind: quotaProbeLearningStarted, key: key, at: now, until: now.Add(10 * time.Minute), seq: 3},
		{kind: quotaProbeBlocked, key: key, at: now},
	})
	state := func() string {
		watch.mu.Lock()
		defer watch.mu.Unlock()
		if entry := watch.keys[key]; entry != nil {
			return entry.state
		}
		return ""
	}
	if state() != "暂停中" || len(lines) != 1 || !strings.Contains(lines[0], "状态=暂停中") || watch.segmentBlocked(key) != 1 {
		t.Fatalf("乱序之后状态 %q、行 %q、本段拦下 %d，期望暂停中、只有暂停的一行、拦下照样计数", state(), lines, watch.segmentBlocked(key))
	}
	watch.observe([]quotaProbeEvent{{kind: quotaProbeCleared, at: now, why: "设置关闭", inflight: 4, seq: 10}})
	watch.observe([]quotaProbeEvent{{kind: quotaProbeLearningStarted, key: key, at: now, seq: 8},
		{kind: quotaProbeLearningStarted, key: quotaProbeKeyB, at: now, seq: 9}})
	if state() != "已退出" || len(lines) != 2 || !strings.Contains(lines[1], "原因=设置关闭") {
		t.Fatalf("设置关闭之前的事件应丢弃：状态 %q、行 %q", state(), lines)
	}
	watch.mu.Lock()
	_, created := watch.keys[quotaProbeKeyB]
	stateB := ""
	if created {
		stateB = watch.keys[quotaProbeKeyB].state
	}
	watch.mu.Unlock()
	if stateB != "" {
		t.Fatalf("设置关闭之前另一个键的进入学习期应丢弃，实际状态 %q", stateB)
	}
	clock.Advance(quotaProbeWatchInterval)
	watch.observe([]quotaProbeEvent{{kind: quotaProbeLearningStarted, key: key, at: clock.Now(), until: clock.Now().Add(10 * time.Minute), seq: 11}})
	if state() != "学习中" || len(lines) != 3 {
		t.Fatalf("设置关闭之后的事件照常应用：状态 %q、行 %q", state(), lines)
	}
}

// TestQuotaProbeWatchIdle 18. 上限为 1、请求都成功：不写状态行、不标记管理页推送，状态接口没有 quota_probe
func TestQuotaProbeWatchIdle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		standby := quotaProbeIDs("probe-idle", 3)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, nil, standby)
		attachQuotaWatch(env.service)
		feed := env.service.requests.adminFeed()
		results := runConcurrent(t, env.service, "req-idle", 3)
		for _, result := range results {
			if result.err != nil {
				t.Fatalf("%s：%v", result.id, result.err)
			}
		}
		feed.dirty[adminFeedStatus].Store(0)
		env.service.quotaProbeTick()
		if lines := quotaWatchLines(env.service.requests); len(lines) != 0 {
			t.Fatalf("没有学习期时不应写状态行：%q", lines)
		}
		if env.service.quotaWatch.entries.Load() != 0 || feed.dirty[adminFeedStatus].Load() != 0 {
			t.Fatal("没有学习期时观察方不应有键、不应标记推送")
		}
		if status := env.service.quotaProbeAdminStatus(true); status != nil {
			t.Fatalf("没有学习期时状态 = %+v，期望省略", status)
		}
	})
}

// TestQuotaProbeAdminStatus 19. 状态接口的 quota_probe：没有运行、上限为 0、没有键时省略；学习期、暂停中、已到期（按暂停中）与试探中的映射；
// 请求范围为不限号池、普通与 Ultra、普通、Pro、Ultra 时的 pool 与 scope（同一模型在不限号池与普通号池下为两行：pool 相同、scope 不同）；
// 按进入学习期的时刻排；最多 20 个；blocked 来自观察方
func TestQuotaProbeAdminStatus(t *testing.T) {
	harness := newQuotaWatchHarness(t, 1)
	guard, service := harness.guard, harness.service
	if service.quotaProbeAdminStatus(true) != nil {
		t.Fatal("没有键时应省略")
	}
	model := testRuntimeModel
	keys := []gateKey{
		{partition: aistudio.PoolScopeAll, model: model},
		{partition: aistudio.PoolScopeNormalUltra, model: model},
		{partition: aistudio.PoolScopeNormal, model: model},
		{partition: aistudio.PoolScopePro, model: model},
		{partition: aistudio.PoolScopeUltra, model: model},
	}
	for _, key := range keys {
		guard.observeDaily(key)
		harness.clock.Advance(time.Second)
	}
	guard.noteBlocked(quotaProbeDecision{key: keys[0], verdict: quotaProbeWait})
	guard.noteBlocked(quotaProbeDecision{key: keys[0], verdict: quotaProbeWait})
	if service.quotaProbeAdminStatus(false) != nil {
		t.Fatal("服务没有运行时应省略")
	}
	status := service.quotaProbeAdminStatus(true)
	if status == nil || status.Limit != 1 || len(status.Keys) != len(keys) {
		t.Fatalf("状态 = %+v", status)
	}
	want := [][2]string{{"normal", "all"}, {"normal", "normal_ultra"}, {"normal", "normal"}, {"pro", "pro"}, {"ultra", "ultra"}}
	for index, key := range status.Keys {
		if key.Pool != want[index][0] || key.Scope != want[index][1] || key.Model != model || key.State != "learning" {
			t.Fatalf("第 %d 行 = %+v，期望 pool=%s scope=%s", index, key, want[index][0], want[index][1])
		}
		if index > 0 && !key.Since.After(status.Keys[index-1].Since) {
			t.Fatal("应按进入学习期的时刻排")
		}
	}
	if status.Keys[0].Blocked != 2 || status.Keys[1].Blocked != 0 {
		t.Fatalf("blocked = %d、%d，期望 2、0", status.Keys[0].Blocked, status.Keys[1].Blocked)
	}
	// 暂停、已到期（按暂停中）、试探中
	until := harness.trip(keys[2])
	if key := service.quotaProbeAdminStatus(true).Keys[2]; key.State != "paused" || !key.Until.Equal(until) || key.Streak != 3 {
		t.Fatalf("暂停中 = %+v", key)
	}
	harness.expire(keys[2])
	if key := service.quotaProbeAdminStatus(true).Keys[2]; key.State != "paused" {
		t.Fatalf("已到期应按暂停中显示：%+v", key)
	}
	harness.claim(keys[2])
	if key := service.quotaProbeAdminStatus(true).Keys[2]; key.State != "probing" {
		t.Fatalf("试探中 = %+v", key)
	}
	// 最多 20 个
	for index := range 17 {
		guard.observeDaily(gateKey{partition: aistudio.PoolScopeNormal, model: fmt.Sprintf("model-%02d", index)})
	}
	if got := len(service.quotaProbeAdminStatus(true).Keys); got != quotaProbeAdminKeyLimit {
		t.Fatalf("22 个键列出 %d 个，期望 %d", got, quotaProbeAdminKeyLimit)
	}
	guard.setLimit(0)
	if service.quotaProbeAdminStatus(true) != nil {
		t.Fatal("上限为 0 时应省略")
	}
}

// TestQuotaProbeStatusJSONIdentical 20. 没有学习期与暂停时状态的 JSON 没有 quota_probe 这一项；有学习期时才有
func TestQuotaProbeStatusJSONIdentical(t *testing.T) {
	env := newDrainEnv(t, []string{"drain-a@example.com"}, 1, 1)
	env.service.setQuotaProbeLimit(1)
	attachQuotaWatch(env.service)
	admin := env.runningAdmin()
	encoded := func() string {
		t.Helper()
		status, err := admin.Status(env.ctx)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(status)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if got := encoded(); strings.Contains(got, `"quota_probe"`) {
		t.Fatalf("没有学习期时状态不应有 quota_probe：%s", got)
	}
	env.service.quotaProbeGuard().observeDaily(quotaProbeKeyA)
	if got := encoded(); !strings.Contains(got, `"quota_probe":{"limit":1,"keys":[{"pool":"normal","scope":"normal","model":"`+testRuntimeModel+`","state":"learning"`) {
		t.Fatalf("学习期时状态 = %s", got)
	}
}

// TestQuotaProbeFeedNotes 21. 状态变化（进入学习期、暂停、退出）标记一次状态推送；只有拦下时不标记
func TestQuotaProbeFeedNotes(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requests := newRequestRegistry(ctx)
	feed := requests.adminFeed()
	clock := newFakeClock(gateTestStart)
	guard := newQuotaProbeGuard(nil)
	guard.now = clock.Now
	watch := newQuotaProbeWatch(requests, guard.clock, guard.params.learnWindow)
	guard.onChange = watch.observe
	guard.setLimit(1)
	marked := func() bool { return feed.dirty[adminFeedStatus].Swap(0) != 0 }
	marked()
	guard.observeDaily(quotaProbeKeyA)
	if !marked() {
		t.Fatal("进入学习期应标记状态推送")
	}
	guard.noteBlocked(quotaProbeDecision{key: quotaProbeKeyA, verdict: quotaProbeWait})
	if marked() {
		t.Fatal("只有拦下时不应标记")
	}
	for range guard.params.tripStreak {
		guard.coldFailure(nil, quotaProbeKeyA)
	}
	if !marked() {
		t.Fatal("进入暂停应标记状态推送")
	}
	guard.observeSuccess(quotaProbeKeyA)
	if !marked() {
		t.Fatal("退出学习期应标记状态推送")
	}
}

// TestQuotaProbeWatchSettingsOff 22. 管理页把 QUOTA_PROBE_LIMIT 从 1 改为 0，三个键：A 暂停中、最近一分钟没有写行；B 只在学习期、在途 1、
// 连续失败 2、最近一分钟没有写行；C 学习期、10 秒前写过一行。三个键的“已退出 | 原因=设置关闭”都在设置行之前立即写出（C 是一分钟内的
// 第二行：设置关闭不受限频，与模型过载相同），在途都是 0、B 的连续失败为 2；没有一行把解除的总数当作在途
func TestQuotaProbeWatchSettingsOff(t *testing.T) {
	clearAppConfigEnv(t)
	clearPrimaryConfigEnv(t)
	clearOtherQueueConfigEnv(t)
	clearOverloadConfigEnv(t)
	clearQuotaProbeConfigEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env := overloadEnvService(t, &overloadTransport{}, overloadIntegrationParams(), 0, 0, switchTestIDs(2)...)
	cfg := config.Default()
	cfg.OverloadRetry, cfg.OverloadPause = 0, 0
	manager := overloadHotManager(t, ctx, env, cfg)
	requests := env.service.requests
	guard := env.service.quotaProbeGuard()
	clock := newFakeClock(time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC))
	guard.now = clock.Now
	attachQuotaWatch(env.service)
	env.service.setQuotaProbeLimit(cfg.QuotaProbeLimit)
	keyA := gateKey{partition: aistudio.PoolScopeNormal, model: testRuntimeModel}
	keyB := gateKey{partition: aistudio.PoolScopeUltra, model: testRuntimeModel}
	keyC := gateKey{partition: aistudio.PoolScopePro, model: testRuntimeModel}
	t0 := clock.Now()
	for range guard.params.tripStreak {
		guard.coldFailure(nil, keyA)
	}
	clock.Set(t0.Add(quotaProbeWatchInterval))
	env.service.quotaProbeTick()
	guard.coldFailure(nil, keyB)
	guard.coldFailure(nil, keyB)
	if decision := guard.decide(keyB, true); decision.verdict != quotaProbeClaimed {
		t.Fatalf("B 应领到名额：%+v", decision)
	}
	clock.Set(t0.Add(2*quotaProbeWatchInterval - 5*time.Second))
	guard.observeDaily(keyC)
	clock.Set(t0.Add(2*quotaProbeWatchInterval + 5*time.Second))
	if status, ok := (func() (quotaProbeKeyStatus, bool) {
		for _, status := range guard.snapshot() {
			if status.key == keyB {
				return status, true
			}
		}
		return quotaProbeKeyStatus{}, false
	})(); !ok || status.inflight != 1 || status.streak != 2 {
		t.Fatalf("测试前提：B 在途 1、连续失败 2：%+v", status)
	}
	before := len(serviceLogMessages(requests))
	value := runtimeConfigDTO(cfg)
	off := 0
	value.QuotaProbeLimit = &off
	if _, err := manager.UpdateRuntimeConfig(ctx, value); err != nil {
		t.Fatal(err)
	}
	after := serviceLogMessages(requests)[before:]
	exit := func(key gateKey, streak int) string {
		return strings.TrimPrefix(quotaLine("INFO", key, "已退出", 0, streak, 0, " | 原因=设置关闭"), "INFO ")
	}
	settings := slices.IndexFunc(after, func(message string) bool { return strings.HasPrefix(message, "额度试探设置已更新") })
	if settings < 0 || !strings.Contains(after[settings], "解除 3 个学习期或暂停") {
		t.Fatalf("应写设置行（解除 3 个）：%q", after)
	}
	for _, want := range []string{exit(keyA, 3), exit(keyB, 2), exit(keyC, 0)} {
		index := slices.Index(after, want)
		if index < 0 || index > settings {
			t.Fatalf("设置关闭的退出行 %q 应在设置行之前：%q", want, after)
		}
	}
	if indexA := slices.Index(after, exit(keyA, 3)); indexA > slices.Index(after, exit(keyB, 2)) || indexA > slices.Index(after, exit(keyC, 0)) {
		t.Fatalf("暂停中的 A 在闸门解除时最先退出：%q", after)
	}
	for _, line := range quotaWatchLines(requests) {
		if strings.Contains(line, "在途=3") || strings.Contains(line, "在途=1") {
			t.Fatalf("不应把解除的总数或设置关闭前的在途写成在途：%q", line)
		}
	}
	written := len(quotaWatchLines(requests))
	clock.Advance(quotaProbeWatchInterval)
	env.service.quotaProbeTick()
	if len(quotaWatchLines(requests)) != written || env.service.quotaWatch.pendingKeys.Load() != 0 {
		t.Fatal("设置关闭之后不应再有积压的行")
	}
}

// TestQuotaProbeIntegrationObservability 23. 请求路径（synctest、接了观察方）：键在学习期，4 个请求同时到来、冷启动的账号接连每日额度用完
// 进入暂停：状态为 paused、blocked 等于被挡下的选号数；日志先有“学习中”，“暂停中”积压、满一分钟由 keepWarm 的维护补写；暂停到期后
// 试探成功写“已退出 | 原因=成功”，状态省略
func TestQuotaProbeIntegrationObservability(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const warm = "probe-warm@example.com"
		standby := quotaProbeIDs("probe-standby", 6)
		env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
		watch := attachQuotaWatch(env.service)
		var blocked atomic.Int32
		observe := env.guard.onChange
		env.guard.onChange = func(events []quotaProbeEvent) {
			for _, event := range events {
				if event.kind == quotaProbeBlocked {
					blocked.Add(1)
				}
			}
			observe(events)
		}
		env.service.setOtherQueueWait(30 * time.Second)
		stagedAt := time.Now()
		env.stage(t, warm, standby)
		env.upstream.failAll(dailyQuotaFailure, standby...)
		results := runConcurrent(t, env.service, "req-observe", 4)
		for _, result := range results {
			expectProbePause(t, result.err)
		}
		status := env.service.quotaProbeAdminStatus(true)
		if status == nil || len(status.Keys) != 1 || status.Keys[0].State != "paused" || status.Keys[0].Scope != "all" ||
			status.Keys[0].Pool != "normal" || status.Keys[0].Blocked != int(blocked.Load()) || blocked.Load() == 0 {
			t.Fatalf("状态 = %+v，被挡下的选号 %d", status, blocked.Load())
		}
		until := status.Keys[0].Until
		lines := quotaWatchLines(env.service.requests)
		if len(lines) != 1 || !strings.Contains(lines[0], "状态=学习中 | 在途=0 | 连续失败=0") {
			t.Fatalf("一分钟内只写进入学习期的一行：%q", lines)
		}
		watch.mu.Lock()
		lastAt := watch.keys[quotaProbeTestKey].lastAt
		watch.mu.Unlock()
		if lastAt.Before(stagedAt) {
			t.Fatalf("进入学习期的行写于 %s，早于开始 %s", lastAt, stagedAt)
		}
		time.Sleep(time.Until(lastAt.Add(quotaProbeWatchInterval - time.Millisecond)))
		env.service.quotaProbeTick()
		if lines := quotaWatchLines(env.service.requests); len(lines) != 1 {
			t.Fatalf("不满一分钟不应补写：%q", lines)
		}
		time.Sleep(time.Millisecond)
		env.service.quotaProbeTick()
		lines = quotaWatchLines(env.service.requests)
		prefix := "额度试探 | 模型=" + testRuntimeModel + " | 号池=默认 | 状态=暂停中 | 在途=0 | 连续失败=3 | 近 1 分钟拦下="
		suffix := " | 级别=0 | 恢复=" + overloadClockText(until) + " | 60 秒内合并 1 次变化（进入学习 0、暂停 1、解除暂停 0、退出 0）"
		if len(lines) != 2 || !strings.HasPrefix(lines[1], prefix) || !strings.HasSuffix(lines[1], suffix) {
			t.Fatalf("满一分钟补写暂停中：%q", lines)
		}
		if watch.pendingKeys.Load() != 0 {
			t.Fatal("补写之后不应再有积压")
		}
		time.Sleep(time.Until(until))
		env.upstream.mu.Lock()
		clear(env.upstream.fail)
		env.upstream.mu.Unlock()
		if _, err, _ := runModelRequest(t, env.service, "req-observe-probe", "", testRuntimeModel); err != nil {
			t.Fatalf("试探请求：%v", err)
		}
		lines = quotaWatchLines(env.service.requests)
		if last := lines[len(lines)-1]; !strings.Contains(last, "状态=已退出") || !strings.HasSuffix(last, " | 原因=成功") {
			t.Fatalf("试探成功应写已退出：%q", lines)
		}
		if status := env.service.quotaProbeAdminStatus(true); status != nil {
			t.Fatalf("退出学习期后状态 = %+v，期望省略", status)
		}
	})
}

// TestQuotaProbeTickWithoutTraffic 24. 学习期的键之后 10 分钟没有任何判断：keepWarm 的维护删掉记录并写退出行。维护与 decide 走
// 同一道 sweepEvery（30 秒）关口：距上一次清理不满 30 秒的周期不清理（学习期已经到时也等），满 30 秒之后的周期才清理
func TestQuotaProbeTickWithoutTraffic(t *testing.T) {
	harness := newQuotaWatchHarness(t, 1)
	sweepEvery := harness.guard.params.sweepEvery
	harness.guard.observeDaily(quotaProbeKeyA)
	harness.takeLines()
	// 学习期结束前半个关口：维护清理一次（记录仍在学习期，不动），关口从这时算起
	harness.clock.Advance(harness.guard.params.learnWindow - sweepEvery/2)
	harness.tick()
	if harness.guard.active.Load() != 1 {
		t.Fatal("学习期还没结束时维护不应删掉记录")
	}
	harness.expectLines("学习期结束之前")
	// 学习期已经到时，但距上一次清理只有 3/4 个关口：不清理，记录还在、不写退出行
	harness.clock.Advance(sweepEvery / 4 * 3)
	harness.tick()
	if harness.guard.active.Load() != 1 {
		t.Fatal("距上一次清理不满 sweepEvery 时维护不应清理")
	}
	harness.expectLines("关口之内")
	// 满一个关口：清理，删掉记录并写退出行
	harness.clock.Advance(sweepEvery / 4)
	harness.tick()
	if harness.guard.active.Load() != 0 || len(harness.guard.snapshot()) != 0 {
		t.Fatal("没有请求时 keepWarm 的维护应删掉学习期已结束的记录")
	}
	harness.expectLines("没有请求", quotaLine("INFO", quotaProbeKeyA, "已退出", 0, 0, 0, " | 原因=10 分钟内没有每日额度失败"))
}

// TestKeepWarmPassQuotaHooks 25. keepWarm 每个周期都统计号池额度一览（按它自己的节奏）并做额度试探的维护：学习期到时的记录被删掉、
// 写退出行；下一个周期补写积压的行
func TestKeepWarmPassQuotaHooks(t *testing.T) {
	env := newDrainEnv(t, []string{"drain-a@example.com", "drain-b@example.com"}, 1, 2)
	env.service.setQuotaProbeLimit(1)
	guard := env.service.quotaProbeGuard()
	clock := newFakeClock(time.Now())
	guard.now = clock.Now
	attachQuotaWatch(env.service)
	calls := countQuotaOverview(env.manager, nil)
	guard.observeDaily(quotaProbeKeyA)
	clock.Advance(guard.params.learnWindow)
	env.service.keepWarmPass(env.ctx, time.Now())
	if calls() != 1 || guard.active.Load() != 0 {
		t.Fatalf("第一个周期：统计 %d 次、记录 %d 条，期望统计一次、记录删掉", calls(), guard.active.Load())
	}
	lines := quotaWatchLines(env.requests)
	if len(lines) != 2 || !strings.HasSuffix(lines[1], "原因=10 分钟内没有每日额度失败") {
		t.Fatalf("第一个周期的状态行 = %q", lines)
	}
	// 一分钟内再进入学习期：积压；满一分钟后下一个周期补写
	guard.observeDaily(quotaProbeKeyA)
	if got := len(quotaWatchLines(env.requests)); got != 2 {
		t.Fatalf("一分钟内的变化应积压，实际 %d 行", got)
	}
	clock.Advance(quotaProbeWatchInterval)
	env.service.keepWarmPass(env.ctx, time.Now())
	if lines := quotaWatchLines(env.requests); len(lines) != 3 || !strings.Contains(lines[2], "状态=学习中") {
		t.Fatalf("下一个周期应补写积压的行：%q", lines)
	}
}

// quotaParityOutcome 为一次场景运行的可比较结果。同一假时刻醒来的协程先后不定：哪个等待的请求接到空出的名额、去做下一次试探，
// 排队行里的忙碌计数，开不开维护都会变（同一配置跑两次也会变），只比较与先后无关的部分：每个请求的结论（错误种类、恢复时刻、用时），
// 额度试探的决定（领名额与试探票、试探失败与成功、没有证据放开、暂停中立即返回）的行的多重集合，冷启动、唤醒次数与快照
type quotaParityOutcome struct {
	lines []string
	sets  []string
}

func (outcome *quotaParityOutcome) add(format string, args ...any) {
	outcome.lines = append(outcome.lines, fmt.Sprintf(format, args...))
}

// result 返回可比较的结果：请求结论与决定行各自排序
func (outcome *quotaParityOutcome) result() []string {
	sets := slices.Clone(outcome.sets)
	slices.Sort(sets)
	return append(slices.Clone(outcome.lines), sets...)
}

// quotaParityRequest 记下一个请求的结论与额度试探的决定行（暂停中立即返回的行去掉这个请求自己的计数）
func quotaParityRequest(outcome *quotaParityOutcome, service *trackedService, text string, err error, elapsed time.Duration) {
	conclusion := fmt.Sprintf("text=%q elapsed=%s", text, elapsed)
	var quota *aistudio.PrimaryQuotaError
	switch {
	case errors.As(err, &quota):
		conclusion += fmt.Sprintf(" quota kind=%v reason=%v until=%s", quota.Kind, quota.Reason, quota.Until)
	case err != nil:
		conclusion += " err=" + err.Error()
	}
	outcome.sets = append(outcome.sets, conclusion)
	_ = service
}

// quotaParityDecisions 记下全部请求的额度试探决定行
func quotaParityDecisions(outcome *quotaParityOutcome, service *trackedService) {
	service.requests.mu.Lock()
	defer service.requests.mu.Unlock()
	for _, entry := range service.requests.logs {
		if entry.Event != "request.progress" {
			continue
		}
		message := entry.Message
		switch {
		case strings.HasPrefix(message, "额度试探："), strings.HasPrefix(message, "额度试探失败"), strings.HasPrefix(message, "额度试探成功"),
			strings.HasPrefix(message, "额度试探没有额度证据"):
		case strings.HasPrefix(message, "额度试探暂停中，不为该模型冷启动"):
			message, _, _ = strings.Cut(message, " | 额度失败=")
		default:
			continue
		}
		outcome.sets = append(outcome.sets, "decision "+message)
	}
}

// quotaParityTicker 在 synctest 气泡里开始时与之后每 5 个假秒跑一次 keepWarm 的额度试探维护（act 为假时同样定时醒来、什么也不做），
// 返回停止函数
func quotaParityTicker(service *trackedService, act bool) func() {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(keepWarmInterval)
		defer ticker.Stop()
		if act {
			service.quotaProbeTick()
		}
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if act {
					service.quotaProbeTick()
				}
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// TestQuotaProbeTickParity 25b. keepWarm 每 5 秒做一次额度试探维护（与选号同一道 30 秒的清理关口）不改变 P2 的决定：重放暂停成立、
// 试探票、到期后长时间没有请求的解除与按到达先后交接名额四个场景，开着与不开维护（两次都有同样定时醒来的协程，只差做不做维护）时
// 请求的结论与用时、额度试探的决定行（逐字，作为多重集合）、冷启动、唤醒次数与快照都相同。同一假时刻醒来的协程先后不定，哪个请求做哪次
// 试探、排队行里的计数在同一配置下两次运行也会不同（见 quotaParityOutcome），不比较
func TestQuotaProbeTickParity(t *testing.T) {
	scenarios := []struct {
		name string
		run  func(t *testing.T, tick bool) []string
	}{
		{"暂停成立", func(t *testing.T, tick bool) []string {
			var outcome quotaParityOutcome
			synctest.Test(t, func(t *testing.T) {
				const warm = "probe-warm@example.com"
				standby := quotaProbeIDs("probe-standby", 6)
				env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
				attachQuotaWatch(env.service)
				wakes := countQuotaProbeWakes(env.guard)
				defer quotaParityTicker(env.service, tick)()
				env.service.setOtherQueueWait(30 * time.Second)
				env.stage(t, warm, standby)
				env.upstream.failAll(dailyQuotaFailure, standby...)
				for _, result := range runConcurrent(t, env.service, "req-burst", 4) {
					quotaParityRequest(&outcome, env.service, result.text, result.err, result.elapsed)
				}
				quotaParityDecisions(&outcome, env.service)
				status := env.mustStatus(t, quotaProbeTestKey, "paused")
				outcome.add("status %+v launches=%d peak=%d wakes=%d", status, env.launches.Load(), env.peak.Load(), wakes.Load())
			})
			return outcome.result()
		}},
		{"试探票", func(t *testing.T, tick bool) []string {
			var outcome quotaParityOutcome
			synctest.Test(t, func(t *testing.T) {
				const warm = "probe-warm@example.com"
				standby := quotaProbeIDs("probe-standby", 6)
				env := newQuotaProbeEnv(t, 2*time.Second, 1, []string{warm}, standby)
				attachQuotaWatch(env.service)
				wakes := countQuotaProbeWakes(env.guard)
				defer quotaParityTicker(env.service, tick)()
				env.service.setOtherQueueWait(30 * time.Second)
				env.stage(t, warm, standby)
				env.upstream.failAll(dailyQuotaFailure, standby...)
				for round, failure := range []func() error{dailyQuotaFailure, dailyQuotaFailure, serverFailure} {
					env.upstream.failAll(failure, standby...)
					id := fmt.Sprintf("req-ticket-%d", round)
					text, err, elapsed := runModelRequest(t, env.service, id, "", testRuntimeModel)
					quotaParityRequest(&outcome, env.service, text, err, elapsed)
					status, _ := env.status(quotaProbeTestKey)
					outcome.add("status %+v wakes=%d", status, wakes.Load())
					if !status.until.IsZero() && status.state == "paused" {
						time.Sleep(time.Until(status.until))
					}
				}
				quotaParityDecisions(&outcome, env.service)
				outcome.add("launches=%d launched=%v", env.launches.Load(), env.launchedAccounts())
			})
			return outcome.result()
		}},
		{"到期后长时间没有请求", func(t *testing.T, tick bool) []string {
			var outcome quotaParityOutcome
			synctest.Test(t, func(t *testing.T) {
				standby := quotaProbeIDs("probe-standby", 2)
				env := newQuotaProbeEnv(t, 2*time.Second, 1, nil, standby)
				attachQuotaWatch(env.service)
				wakes := countQuotaProbeWakes(env.guard)
				defer quotaParityTicker(env.service, tick)()
				until := env.tripKey(t, quotaProbeTestKey)
				time.Sleep(time.Until(until.Add(env.guard.params.idleRelease + time.Minute)))
				text, err, elapsed := runModelRequest(t, env.service, "req-idle-release", "", testRuntimeModel)
				quotaParityRequest(&outcome, env.service, text, err, elapsed)
				quotaParityDecisions(&outcome, env.service)
				_, learning := env.status(quotaProbeTestKey)
				outcome.add("learning=%v engaged=%v active=%d wakes=%d launches=%d", learning, env.guard.gate.engaged.Load(),
					env.guard.active.Load(), wakes.Load(), env.launches.Load())
			})
			return outcome.result()
		}},
		{"按到达先后交接名额", func(t *testing.T, tick bool) []string {
			var outcome quotaParityOutcome
			synctest.Test(t, func(t *testing.T) {
				const c1, c2 = "probe-baton-1@example.com", "probe-baton-2@example.com"
				env, held := quotaProbeHeldEnv(t, []string{c1, c2})
				attachQuotaWatch(env.service)
				wakes := countQuotaProbeWakes(env.guard)
				defer quotaParityTicker(env.service, tick)()
				origin := time.Now()
				var group sync.WaitGroup
				selection := aistudio.AccountSelection{ModelID: testRuntimeModel, Method: "generateContent"}
				selection.AllowedAccountIDs = []string{c1}
				r1 := startHeld(t, env, &group, origin, "req-baton-1", selection, 3500*time.Millisecond, 30*time.Second)
				synctest.Wait()
				selection.AllowedAccountIDs = []string{c2}
				r2 := startHeld(t, env, &group, origin, "req-baton-2", selection, 3500*time.Millisecond, 30*time.Second)
				synctest.Wait()
				time.Sleep(500 * time.Millisecond)
				holdOpening(t, env.service.workers, c1)
				env.guard.release(held, "测试放开")
				group.Wait()
				account := ""
				if r2.lease != nil {
					account = r2.lease.Account().ID
				}
				outcome.add("r1 err=%v elapsed=%s r2 err=%v elapsed=%s account=%s launched=%v wakes=%d",
					r1.err, r1.elapsed, r2.err, r2.elapsed, account, env.launchedAccounts(), wakes.Load())
			})
			return outcome.result()
		}},
	}
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			without := scenario.run(t, false)
			with := scenario.run(t, true)
			if len(without) == 0 || !slices.Equal(without, with) {
				t.Fatalf("开着 keepWarm 的维护时结果不同：\n不开：\n%s\n开着：\n%s", strings.Join(without, "\n"), strings.Join(with, "\n"))
			}
		})
	}
}

// countQuotaProbeWakes 让守卫的广播唤醒另计数，返回计数（要在有流量之前调用）
func countQuotaProbeWakes(guard *quotaProbeGuard) *atomic.Int64 {
	var wakes atomic.Int64
	wake := guard.wake
	guard.wake = func() {
		wakes.Add(1)
		if wake != nil {
			wake()
		}
	}
	return &wakes
}

// TestQuotaProbeWatchLinesDocumented 30. 状态行与 docs/logging.md 的表格逐字一致：TestQuotaProbeWatchLines 与设置关闭写出的每一行
// （去掉合并说明后）正好对上表格里以“额度试探 | ”开头的一行，合并说明对上它自己的模板
func TestQuotaProbeWatchLinesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)
	var patterns []*regexp.Regexp
	for _, line := range strings.Split(doc, "\n") {
		const prefix = "| `额度试探 \\| "
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		rest := strings.TrimPrefix(line, "| `")
		end := strings.Index(rest, "`")
		patterns = append(patterns, docLogPattern(strings.ReplaceAll(rest[:end], `\|`, "|")))
	}
	if len(patterns) != 5 {
		t.Fatalf("docs/logging.md 里以“额度试探 | ”开头的表格行 %d 行，期望 5 行（每种写法一行）", len(patterns))
	}
	suffixTemplate := docLogTemplate(t, doc, "\\| <S> 秒内合并")
	suffix := regexp.MustCompile(strings.TrimSuffix(strings.TrimPrefix(docLogPattern(" "+suffixTemplate).String(), "^"), "$") + "$")

	// 重放 TestQuotaProbeWatchLines、TestQuotaProbeWatchRateLimit 的状态变化，收集全部行
	harness := newQuotaWatchHarness(t, 1)
	guard := harness.guard
	guard.coldFailure(nil, quotaProbeKeyA)
	guard.observeDaily(quotaProbeKeyB)
	harness.clock.Advance(quotaProbeWatchInterval)
	guard.coldFailure(nil, quotaProbeKeyA)
	guard.coldFailure(nil, quotaProbeKeyA)
	harness.expire(quotaProbeKeyA)
	guard.coldFailure(harness.claim(quotaProbeKeyA), quotaProbeKeyA)
	harness.expire(quotaProbeKeyA)
	guard.release(harness.claim(quotaProbeKeyA), "冷启动失败")
	harness.clock.Advance(quotaProbeWatchInterval)
	guard.observeSuccess(quotaProbeKeyA)
	harness.clock.Advance(harness.guard.params.learnWindow)
	harness.tick()
	until := harness.trip(quotaProbeKeyB)
	harness.clock.Set(until.Add(30 * time.Second))
	guard.coldFailure(nil, quotaProbeKeyC)
	harness.clock.Set(until.Add(guard.params.idleRelease))
	harness.tick()
	harness.clock.Advance(quotaProbeWatchInterval)
	harness.tick()
	guard.observeDaily(quotaProbeKeyA)
	guard.setLimit(0)
	lines := harness.takeLines()
	if len(lines) < 9 {
		t.Fatalf("重放只写出 %d 行：%q", len(lines), lines)
	}
	suffixes := 0
	for _, line := range lines {
		_, message, _ := strings.Cut(line, " ")
		if location := suffix.FindStringIndex(message); location != nil {
			message = message[:location[0]]
			suffixes++
		}
		matched := 0
		for _, pattern := range patterns {
			if pattern.MatchString(message) {
				matched++
			}
		}
		if matched != 1 {
			t.Fatalf("状态行 %q 对上表格里 %d 行，期望正好 1 行", message, matched)
		}
	}
	if suffixes == 0 {
		t.Fatalf("重放应有带合并说明的行：%q", lines)
	}
}

// TestQuotaProbeWatchFlushOnStop 停止生成服务时（finishStop 的写出步骤）立即写出限频期间积压的行（与模型过载相同，用户 12-10 的决定），
// 不等下一次启动后的 keepWarm
func TestQuotaProbeWatchFlushOnStop(t *testing.T) {
	const accountID = "stop-a@example.com"
	manager, pool, requests := partitionTestManager(t, []string{accountID}, nil, 1, 1, 0, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service := retireTestService(ctx, manager, pool, requests)
	service.setQuotaProbeLimit(1)
	guard := service.quotaProbeGuard()
	clock := newFakeClock(gateTestStart)
	guard.now = clock.Now
	watch := attachQuotaWatch(service)
	guard.observeDaily(quotaProbeKeyA)
	clock.Advance(time.Second)
	for range guard.params.tripStreak {
		guard.coldFailure(nil, quotaProbeKeyA)
	}
	if lines := quotaWatchLines(requests); len(lines) != 1 || watch.pendingKeys.Load() != 1 {
		t.Fatalf("测试前提：一行、暂停积压：%q", lines)
	}
	modelRefreshDone := make(chan struct{})
	close(modelRefreshDone)
	service.finishStop(make(chan struct{}), modelRefreshDone)
	lines := quotaWatchLines(requests)
	if len(lines) != 2 || !strings.Contains(lines[1], "状态=暂停中") ||
		!strings.HasSuffix(lines[1], " | 60 秒内合并 1 次变化（进入学习 0、暂停 1、解除暂停 0、退出 0）") || watch.pendingKeys.Load() != 0 {
		t.Fatalf("停止服务应立即写出积压的行：%q", lines)
	}
}
