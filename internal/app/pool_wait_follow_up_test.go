package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// 工具续调优先（dispatch.go、pool_wait.go）的测试：与 pool_wait_test.go 相同的环境，真实的 API 处理与选号代码、假上游、假时钟

// poolWaitLongBodies 为 long- 与 full- 的新问题与工具续调
var poolWaitLongBodies = map[string][2]string{
	"long":      {"/v1/chat/completions", `{"model":"long-M","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
	"long+tool": {"/v1/chat/completions", strings.Replace(poolWaitToolBodies["chat+tool"][1], `"M"`, `"long-M"`, 1)},
	"full":      {"/v1/chat/completions", `{"model":"full-M","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
	"full+tool": {"/v1/chat/completions", strings.Replace(poolWaitToolBodies["chat+tool"][1], `"M"`, `"full-M"`, 1)},
}

// poolWaitToolBodies 为各入口的工具续调：历史里有一次函数调用，最后一条是它的结果；chat+text 为用文字协议调工具的客户端（Cline 一类），
// 调用写在模型正文的 XML 标签里，结果作为普通用户消息送回
var poolWaitToolBodies = map[string][2]string{
	"chat+text": {"/v1/chat/completions", `{"model":"M","stream":true,"messages":[{"role":"user","content":"<task>hi</task>"},` +
		`{"role":"assistant","content":"<read_file>\n<path>a.go</path>\n</read_file>"},` +
		`{"role":"user","content":"[read_file for 'a.go'] Result:\npackage a"}]}`},
	"gemini+tool":      {"/v1beta/models/M:streamGenerateContent?alt=sse", poolWaitGeminiTool},
	"gemini-once+tool": {"/v1beta/models/M:generateContent", poolWaitGeminiTool},
	"chat+tool": {"/v1/chat/completions", `{"model":"M","stream":true,"messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"a","type":"function","function":{"name":"lookup","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"a","content":"ok"}]}`},
	"messages+tool": {"/v1/messages", `{"model":"M","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"lookup","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"ok"}]}]}`},
	"responses+tool": {"/v1/responses", `{"model":"M","stream":true,"input":[{"type":"message","role":"user","content":"hi"},` +
		`{"type":"function_call","call_id":"a","name":"lookup","arguments":"{}"},{"type":"function_call_output","call_id":"a","output":"ok"}]}`},
	"interactions+tool": {"/v1beta/interactions", `{"model":"M","stream":true,"input":[{"type":"user_input","content":[{"type":"text","text":"hi"}]},` +
		`{"type":"function_call","id":"a","name":"lookup","arguments":{}},{"type":"function_result","call_id":"a","result":{"ok":1}}]}`},
}

const poolWaitGeminiTool = `{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"functionCall":{"id":"a","name":"lookup","args":{}}}]},` +
	`{"role":"user","parts":[{"functionResponse":{"id":"a","name":"lookup","response":{"ok":1}}}]}]}`

// fillPlaces 让别的请求占满这个号池与模型的占位
func (env *poolWaitEnv) fillPlaces(t *testing.T) {
	env.usePlaces(t, poolWaitPlacesMax)
}

// full 在 setup 之外另让占位已满
func full(setup func(*testing.T, *poolWaitEnv)) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) {
		if setup != nil {
			setup(t, env)
		}
		env.fillPlaces(t)
	}
}

func freeAt(at time.Duration, accountIDs ...string) func(*testing.T, *poolWaitEnv) {
	return func(t *testing.T, env *poolWaitEnv) {
		for _, accountID := range accountIDs {
			env.free(t, accountID, at)
		}
	}
}

// followUpRows 把各行都改成工具续调
func followUpRows(rows []poolWaitRow) []poolWaitRow {
	for index := range rows {
		rows[index].protocol = "gemini+tool"
	}
	return rows
}

// TestPoolWaitFollowUpUncommitted 响应头还没写出的工具续调，每种结束原因（规则见 pool_wait.go 开头）：容量原因排到分界线 45 秒，那时取到占位就接着排，没有
// 占位以 HTTP 429 结束；额度与冷却原因下一轮能在 35 秒之前开始就再来一轮，否则照常立即结束；其余的原因与新问题相同
func TestPoolWaitFollowUpUncommitted(t *testing.T) {
	const s, ms, m = time.Second, time.Millisecond, time.Minute
	many := switchTestIDs(9)
	two := []string{poolWaitA, poolWaitB}
	placed := "排队超过 45s，继续等待 | 依据=工具续调 | 原因="
	busy := func(reason string) poolWaitWant {
		return httpEnd(429, 45*s, "上限 45s，总耗时 45s，第 1 次尝试，最后等待原因："+reason)
	}
	runPoolWaitRows(t, followUpRows([]poolWaitRow{
		{name: "账号全部忙碌，44 秒空出", reply: replyOK, warm: two, setup: full(freeAt(44*s, two...)), want: []poolWaitWant{servedAt(44*s, 44*s)}},
		{name: "账号全部忙碌，5 分钟空出", kinds: poolWaitKinds[:2], reply: replyOK, warm: two, setup: freeAt(5*m, two...), want: []poolWaitWant{servedAt(5*m, 5*m)},
			logged: []string{placed + "账号全部忙碌 | 占位=1/2 | 最晚=14m0s", "排队等待 | 原因=账号全部忙碌 | 已等待=45s"}},
		{name: "账号全部忙碌，5 分钟空出", kinds: poolWaitKinds[2:], reply: replyOK, warm: two, setup: freeAt(5*m, two...), want: []poolWaitWant{servedAt(5*m, 5*m)},
			logged: []string{placed + "账号全部忙碌 | 占位=1/2 | 最晚=14m0s"}},
		{name: "账号全部忙碌，一直没有空出", reply: replyOK, warm: two, setup: allBusy(two...),
			want: []poolWaitWant{streamEnd(14*m, "上限 14m0s，总耗时 14m0s，第 1 次尝试，最后等待原因：账号全部忙碌")}},
		{name: "账号全部忙碌，占位已满", reply: replyOK, warm: two, setup: full(allBusy(two...)), want: []poolWaitWant{busy("账号全部忙碌")},
			logged: []string{"模型排队超过 45s，立即返回 429 | 原因=账号全部忙碌 | 已排队=45s", " | 工具续调=是 | 占位=100/2"}},
		{name: "没有空闲槽位", reply: replyOK, warm: []string{poolWaitA}, standby: []string{poolWaitB}, launch: 2 * s, setup: func(t *testing.T, env *poolWaitEnv) {
			noSlot(3*m)(t, env)
			env.cool(t, 3*time.Hour, poolWaitA)
		}, want: []poolWaitWant{servedAt(3*m+2*s, 3*m+2*s)}, logged: []string{placed + waitReasonNoSlot}},
		{name: "Worker 启动中", reply: replyOK, standby: []string{poolWaitA}, launch: 60 * s, setup: startingAt(0, poolWaitA),
			want: []poolWaitWant{servedAt(60*s, 60*s)}, logged: []string{placed + "Worker 正在启动"}},
		{name: "Worker 启动中，占位已满", reply: replyOK, standby: []string{poolWaitA}, launch: 60 * s, setup: full(startingAt(0, poolWaitA)),
			want: []poolWaitWant{busy("Worker 正在启动")}},
		{name: "出口限速", reply: replyOK, warm: []string{poolWaitA, poolWaitC}, setup: egressLimitedAt(0), want: []poolWaitWant{servedAt(60*s, 60*s)},
			logged: []string{placed + waitReasonEgress}},
		{name: "出口限速，占位已满", reply: replyOK, warm: []string{poolWaitA, poolWaitC}, setup: full(egressLimitedAt(0)),
			want:   []poolWaitWant{httpEnd(429, 45*s, "出口限速：")},
			logged: []string{"工具续调，占位已满，不再试 | 原因=" + waitReasonEgress, " | 工具续调=是 | 占位=100/2"}},
		{name: "等额度试探结果，越过分界线再来一轮", reply: replyOK, standby: two, launch: 2 * s, setup: probeBusyAt(0), want: []poolWaitWant{servedAt(62*s, 62*s)},
			logged: []string{"工具续调，越过分界线，5s 后再试（等恢复）| 原因=" + waitReasonQuotaProbe + " | 占位=1/2"}},
		{name: "等额度试探结果，占位已满", reply: replyOK, standby: two, launch: 2 * s, setup: full(probeBusyAt(0)), want: []poolWaitWant{busy(waitReasonQuotaProbe)}},
		{name: "额度试探暂停中", reply: replyOK, standby: []string{poolWaitA}, launch: s, setup: probePaused(0),
			want: []poolWaitWant{httpEnd(429, 0, "额度试探暂停中")}},
		{name: "候选全部冷却，35 秒恢复", reply: replyOK, warm: []string{poolWaitA}, setup: full(coolFor(35*s, poolWaitA)), want: []poolWaitWant{servedAt(35*s, 35*s)}},
		{name: "候选全部冷却，30 秒恢复", kinds: poolWaitKinds[:1], reply: replyOK, warm: []string{poolWaitA}, setup: coolFor(30*s, poolWaitA),
			want: []poolWaitWant{servedAt(30*s, 30*s)}, logged: []string{"候选全部冷却，" + poolWaitEnding, "工具续调，30s 后再试（等恢复）| 原因=候选全部冷却"}},
		{name: "候选全部冷却，36 秒恢复，越过分界线", kinds: poolWaitKinds[:1], reply: replyOK, warm: []string{poolWaitA}, setup: coolFor(36*s, poolWaitA),
			want: []poolWaitWant{servedAt(36*s, 36*s)}, logged: []string{"工具续调，越过分界线，36s 后再试（等恢复）| 原因=候选全部冷却 | 占位=1/2"}},
		{name: "候选全部冷却，36 秒恢复，占位已满", kinds: poolWaitKinds[:1], reply: replyOK, warm: []string{poolWaitA}, setup: full(coolFor(36*s, poolWaitA)),
			want: []poolWaitWant{httpEnd(429, 0, "可用账户均在冷却")}, logged: []string{"工具续调，占位已满，不再试 | 原因=候选全部冷却 | 占位=100/2"}},
		{name: "候选全部冷却 2 分钟，越过分界线", kinds: poolWaitKinds[:1], reply: replyOK, warm: []string{poolWaitA}, setup: coolFor(2*m, poolWaitA),
			want: []poolWaitWant{servedAt(2*m, 2*m)}},
		{name: "候选全部冷却 2 分 1 秒，等得太久", kinds: poolWaitKinds[:1], reply: replyOK, warm: []string{poolWaitA}, setup: coolFor(2*m+s, poolWaitA),
			want: []poolWaitWant{httpEnd(429, 0, "可用账户均在冷却")}},
		{name: "候选全部冷却 30 秒，之后一直忙，占位已满", reply: replyOK, warm: []string{poolWaitA}, setup: full(func(t *testing.T, env *poolWaitEnv) {
			env.busy(t, poolWaitA)
			env.cool(t, 30*s, poolWaitA)
		}), want: []poolWaitWant{httpEnd(429, 45*s, "最后等待原因：账号全部忙碌")}},
		{name: "候选全部冷却 3 小时", reply: replyOK, warm: []string{poolWaitA}, setup: coolFor(3*time.Hour, poolWaitA),
			want: []poolWaitWant{httpEnd(429, 0, "可用账户均在冷却")}},
		{name: "每日额度换号用完，15 秒", kinds: poolWaitKinds[:1], reply: failUntil(3, 5*s, dailyQuotaFailure), warm: many,
			want:   []poolWaitWant{servedAt(20*s, 0, 5*s, 10*s, 20*s)},
			logged: []string{"Ultra 主用模型额度不足，" + poolWaitEnding, "工具续调，5s 后再试（第 1/3 轮）| 原因=额度不足：" + primaryQuotaReasonLimit}},
		{name: "每日额度换号用完，30 秒", exact: true, kinds: poolWaitKinds[:1], reply: failUntil(3, 10*s, dailyQuotaFailure), warm: many,
			want: []poolWaitWant{servedAt(35*s, 0, 10*s, 20*s, 35*s)}},
		{name: "每日额度换号用完，33 秒", kinds: poolWaitKinds[:1], reply: replyEvery(11*s, dailyQuotaFailure), warm: many,
			want: []poolWaitWant{httpEnd(429, 33*s, primaryQuotaReasonLimit, 0, 11*s, 22*s)}},
		{name: "限流换号用完", kinds: poolWaitKinds[1:], reply: failUntil(3, 3*s, bareRateFailure), warm: many, want: []poolWaitWant{servedAt(14*s, 0, 3*s, 6*s, 14*s)}},
		{name: "限流换号 33 秒用完，越过分界线", kinds: poolWaitKinds[1:], reply: failUntil(3, 11*s, bareRateFailure), warm: many,
			want:   []poolWaitWant{servedAt(38*s, 0, 11*s, 22*s, 38*s)},
			logged: []string{"工具续调，越过分界线，5s 后再试（第 1/3 轮）| 原因=额度不足：" + primaryQuotaReasonRateLimit + " | 占位=1/"}},
		{name: "限流换号 33 秒用完，号池级限流不越过", kinds: poolWaitKinds[1:], reply: failUntil(3, 11*s, bareRateFailure), warm: many,
			setup: func(t *testing.T, env *poolWaitEnv) {
				// 号池里已有 5 个账号裸限流、10 分钟内没有成功：冷却停在 30 秒，看起来恢复得快，其实多半是额度用完（测试环境默认不判定号池级限流）
				env.service.rateLimits = newRateLimitGuard()
				for _, accountID := range switchTestIDs(15)[10:] {
					env.service.rateLimits.observe(env.scope(), accountID, env.model, time.Now())
				}
			}, want: []poolWaitWant{httpEnd(429, 33*s, primaryQuotaReasonRateLimit, 0, 11*s, 22*s)}},
		{name: "出口限流判定成立，限流换号 33 秒用完，不越过", kinds: poolWaitKinds[1:], reply: replyEvery(11*s, bareRateFailure), warm: many,
			setup: func(t *testing.T, env *poolWaitEnv) {
				// 出口持续限流：这时的裸 429 不进号池级限流的统计，结束原因为上游出口限流，越过分界线等下去多半白等
				forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s)})
			}, want: []poolWaitWant{httpEnd(429, 33*s, "正在限流", 0, 11*s, 22*s)}},
		{name: "出口限流判定成立，裸限流之后其余候选全部冷却，不越过", kinds: poolWaitKinds[1:], reply: replyEvery(36*s, bareRateFailure),
			warm: switchTestIDs(6), setup: func(t *testing.T, env *poolWaitEnv) {
				// 只有一个账号能用、36 秒才回裸 429，其余五个冷却半小时：结束原因是其余候选全部冷却，不是限流换号用完，同样多半白等
				forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s)})
				env.cool(t, 30*time.Minute, switchTestIDs(6)[1:]...)
			}, want: []poolWaitWant{httpEnd(429, 36*s, primaryQuotaReasonCooling, 0)}},
		{name: "出口限流判定成立，只有一个账号、裸限流之后没有其他可换的，不越过", kinds: poolWaitKinds[1:], reply: replyEvery(36*s, bareRateFailure),
			warm: []string{poolWaitA}, setup: func(t *testing.T, env *poolWaitEnv) {
				forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s)})
			}, want: []poolWaitWant{httpEnd(429, 36*s, primaryQuotaReasonNoOther, 0)}},
		{name: "出口限流判定成立，裸限流之后其余候选全部冷却，冷却的账号在未受限的另一个出口上，越过", kinds: poolWaitKinds[1:],
			reply: replyAccount(poolWaitA, 36*s, bareRateFailure), warm: []string{poolWaitA, poolWaitB}, exact: true,
			setup: func(t *testing.T, env *poolWaitEnv) {
				// 多出口：A 在直连（判定成立），B 在自己的代理出口上（判定正常）、冷却 2 分钟。B 那边的裸 429 照样进号池级限流的统计，越过等它恢复。
				// 越过之后只用 B（见 poolWait.avoids）：A 判定期间的裸 429 只短冷却，不再发给它（原先 46 秒再试一次，照样被拒）
				setAccountProxy(t, env.pool, poolWaitB, "http://203.0.113.50:3128")
				forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s)})
				env.cool(t, 2*time.Minute, poolWaitB)
			}, want: []poolWaitWant{servedAt(2*time.Minute, 0, 2*time.Minute)}},
		{name: "出口限流判定成立，裸限流之后其余候选全部冷却，冷却的账号在未受限的另一个出口上，越过（Ultra）", kinds: poolWaitKinds[:1],
			reply: replyAccount(poolWaitA, 36*s, bareRateFailure), warm: []string{poolWaitA, poolWaitB}, exact: true,
			setup: func(t *testing.T, env *poolWaitEnv) {
				setAccountProxy(t, env.pool, poolWaitB, "http://203.0.113.50:3128")
				forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s)})
				env.cool(t, 40*s, poolWaitB)
			}, want: []poolWaitWant{servedAt(41*s, 0, 41*s)}},
		// 另一个出口上的账号这次接不上（停用、这个模型冷却 3 小时、半小时、只在 Ultra 号池）：那边没有流量，越过等的只是受限出口上 A 的短冷却，
		// 照原规则 36 秒 HTTP 429（只看还有没有未受限的出口时 50 秒回 200、3 分 4 秒在流内失败计费）
		{name: "出口限流判定成立，另一个出口上的账号停用，不越过", kinds: poolWaitKinds[1:], reply: replyEvery(36*s, bareRateFailure),
			warm: []string{poolWaitA}, standby: []string{poolWaitC}, setup: func(t *testing.T, env *poolWaitEnv) {
				setAccountProxy(t, env.pool, poolWaitC, "http://203.0.113.50:3128")
				if _, _, err := env.pool.SetEnabled(poolWaitC, false); err != nil {
					t.Fatal(err)
				}
				forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s)})
			}, want: []poolWaitWant{httpEnd(429, 36*s, primaryQuotaReasonNoOther, 0)}},
		{name: "出口限流判定成立，另一个出口上的账号这个模型冷却 3 小时，不越过", kinds: poolWaitKinds[1:], reply: replyEvery(36*s, bareRateFailure),
			warm: []string{poolWaitA, poolWaitC}, setup: func(t *testing.T, env *poolWaitEnv) {
				setAccountProxy(t, env.pool, poolWaitC, "http://203.0.113.50:3128")
				env.cool(t, 3*time.Hour, poolWaitC)
				forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s)})
			}, want: []poolWaitWant{httpEnd(429, 36*s, primaryQuotaReasonCooling, 0)}},
		{name: "出口限流判定成立，其余五个在另一个出口上冷却半小时，不越过", kinds: poolWaitKinds[1:], reply: replyAccount(switchTestIDs(6)[0], 36*s, bareRateFailure),
			warm: switchTestIDs(6), setup: func(t *testing.T, env *poolWaitEnv) {
				for _, accountID := range switchTestIDs(6)[1:] {
					setAccountProxy(t, env.pool, accountID, "http://203.0.113.50:3128")
				}
				env.cool(t, 30*time.Minute, switchTestIDs(6)[1:]...)
				forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s)})
			}, want: []poolWaitWant{httpEnd(429, 36*s, primaryQuotaReasonCooling, 0)}},
		{name: "出口限流判定成立，另一个出口上只有 Ultra 号池的账号，普通请求不越过", kinds: []poolWaitKind{poolWaitNormal}, reply: replyEvery(36*s, bareRateFailure),
			warm: []string{poolWaitA, poolWaitC}, setup: func(t *testing.T, env *poolWaitEnv) {
				markUltra(t, env.pool, poolWaitC)
				setAccountProxy(t, env.pool, poolWaitC, "http://203.0.113.50:3128")
				forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s)})
			}, want: []poolWaitWant{httpEnd(429, 36*s, primaryQuotaReasonNoOther, 0)}},
		{name: "越过一次之后候选又冷却，不再越过", kinds: poolWaitKinds[:1], reply: replyOK, warm: []string{poolWaitA}, setup: func(t *testing.T, env *poolWaitEnv) {
			// 36 秒恢复之前又冷却 60 秒：第二次一轮也没发出去，同样只给一次机会
			env.cool(t, 36*s, poolWaitA)
			timer := time.AfterFunc(35*s, func() { env.cool(t, time.Minute, poolWaitA) })
			t.Cleanup(func() { timer.Stop() })
		}, want: []poolWaitWant{httpEnd(429, 36*s, "可用账户均在冷却")}, logged: []string{"工具续调，越过分界线，36s 后再试（等恢复）"}},
		{name: "换过号的请求占位照样按整个号池算", reply: failUntil(2, s, serverFailure), warm: many[:5], setup: func(t *testing.T, env *poolWaitEnv) {
			// 五个槽位，别的请求已占 3 个：头两个账号返回 500（没有冷却）、15 秒起也被占着，60.5 秒时一起空出
			env.usePlaces(t, 3)
			freeAt(60500*ms, many[2:5]...)(t, env)
			timer := time.AfterFunc(15*s, func() { freeAt(45500*ms, many[:2]...)(t, env) })
			t.Cleanup(func() { timer.Stop() })
		}, want: []poolWaitWant{servedAt(60500*ms, 0, 1200*ms, 60500*ms)}, logged: []string{placed + "账号全部忙碌 | 占位=4/5"}},
		{name: "没有已启动的 Worker", kinds: poolWaitKinds[:1], reply: replyFirst(3*s, dailyQuotaFailure), standby: two, launch: 10 * s,
			want: []poolWaitWant{servedAt(23*s, 10*s, 23*s)}, logged: []string{"原因=额度不足：" + primaryQuotaReasonNoWarm}},
		{name: "租约账号发出前已冷却", kinds: poolWaitKinds[1:], reply: failUntil(8, 2*s, cooledFailure(30*s)), warm: many,
			want:   []poolWaitWant{servedAt(21*s, 0, 2*s, 4*s, 6*s, 8*s, 10*s, 12*s, 14*s, 21*s)},
			logged: []string{"工具续调，5s 后再试（第 1/3 轮）| 原因=租约账号发出前已冷却"}},
		{name: "模型过载，再来一轮", reply: replyEvery(s, overloadedFailure), warm: many, setup: overloadGuarded, want: []poolWaitWant{
			httpEnd(503, 21*s, "换号用尽仍过载", 0, 1200*ms, 2600*ms, 4400*ms, 7*s, 13*s, 14200*ms, 15600*ms, 17400*ms, 20*s)},
			logged: []string{"工具续调，5s 后再试（第 1/3 轮）| 原因=模型过载"}},
		{name: "上游 400", reply: replyEvery(3*s, badRequestFailure), warm: many, want: []poolWaitWant{httpEnd(400, 3*s, "HTTP 400", 0)}},
		{name: "抗截断失败", reply: replyEvery(3*s, antiTruncationFailure), warm: many, want: []poolWaitWant{httpEnd(502, 3*s, "抗截断未能补全回复", 0)}},
		{name: "等人工验证", reply: replyOK, warm: []string{poolWaitA}, setup: verifyParked(0, poolWaitA), want: []poolWaitWant{httpEnd(503, 0, "验证")}},
		{name: "没有候选", reply: replyOK, warm: []string{poolWaitA}, setup: noCandidate(0, poolWaitA), want: []poolWaitWant{httpEnd(503, 0, "没有符合条件")}},
		{name: "已经转发过事件", reply: func(poolWaitCall) (time.Duration, error) { return 3 * s, nil }, warm: two,
			setup: func(_ *testing.T, env *poolWaitEnv) { env.upstream.tail = dailyQuotaFailure },
			want:  []poolWaitWant{{status: http.StatusOK, headerAt: 3 * s, endAt: 3 * s, reason: "HTTP 429", sends: []time.Duration{0}}}},
	}))
}

// TestPoolWaitFollowUpLine 工具续调的分界线：不因抵扣延后，也不早于配置的排队上限；响应头写出之后没有占位时不比原来更早放弃；上限为 0 时与原先相同；
// REQUEST_TIMEOUT 很短时提前到期限前 5 秒，以 HTTP 429 结束，不是 504
func TestPoolWaitFollowUpLine(t *testing.T) {
	const s, m = time.Second, time.Minute
	two := []string{poolWaitA, poolWaitB}
	other := poolWaitKinds[2:]
	timeout := func(timeout time.Duration) func(*testing.T, *poolWaitEnv) {
		return func(t *testing.T, env *poolWaitEnv) {
			env.busy(t, poolWaitB)
			env.service.timeout.Store(int64(timeout))
		}
	}
	limit := func(limit time.Duration, setup func(*testing.T, *poolWaitEnv)) func(*testing.T, *poolWaitEnv) {
		return func(t *testing.T, env *poolWaitEnv) {
			env.setLimit(limit)
			setup(t, env)
		}
	}
	busyB := allBusy(poolWaitB)
	runPoolWaitRows(t, followUpRows([]poolWaitRow{
		{name: "尝试 40 秒，占位已满", reply: replyFirst(40*s, forbiddenFailure), warm: two, setup: full(busyB),
			want: []poolWaitWant{httpEnd(429, 45*s, "最后等待原因：账号全部忙碌", 0)}},
		{name: "尝试 48 秒，占位已满", reply: replyFirst(48*s, forbiddenFailure), warm: two, setup: full(busyB),
			want: []poolWaitWant{httpEnd(429, 48*s, "最后等待原因：账号全部忙碌", 0)}},
		{name: "尝试 48 秒，5 分钟空出", reply: replyFirst(48*s, forbiddenFailure), warm: two, setup: freeAt(5*m, poolWaitB), want: []poolWaitWant{servedAt(5*m, 0, 5*m)}},
		{name: "自己冷启动 20 秒失败，占位已满", reply: replyOK, standby: two, launch: 20 * s, failLaunch: []string{poolWaitA}, setup: full(busyB),
			want: []poolWaitWant{httpEnd(429, 45*s, "最后等待原因：账号")}},
		{name: "尝试 2 分钟，占位已满", reply: replyFirst(2*m, forbiddenFailure), warm: two, setup: full(busyB), want: []poolWaitWant{
			streamEnd(2*m, "最后等待原因：账号全部忙碌", 0), streamEnd(2*m, "最后等待原因：账号全部忙碌", 0), streamEnd(150*s, "上限 30s，总耗时 2m30s", 0)}},
		{name: "尝试 2 分钟，占位已满，截止前空出", kinds: other, reply: replyFirst(2*m, forbiddenFailure), warm: two, setup: full(freeAt(149*s, poolWaitB)),
			want: []poolWaitWant{servedAt(149*s, 0, 149*s)}},
		{name: "尝试 2 分钟，5 分钟空出", reply: replyFirst(2*m, forbiddenFailure), warm: two, setup: freeAt(5*m, poolWaitB), want: []poolWaitWant{servedAt(5*m, 0, 5*m)},
			logged: []string{"排队超过 45s，继续等待 | 依据=已回 200 | 原因=账号全部忙碌 | 占位=1/"}},
		{name: "尝试 2 分钟，其余候选 4 分钟恢复", reply: replyFirst(2*m, forbiddenFailure), warm: two, setup: coolFor(4*m, poolWaitB),
			want: []poolWaitWant{servedAt(4*m, 0, 4*m)}, logged: []string{"已回 200 还没有内容，2m0s 后再试（第 1/3 轮）| 原因=候选全部冷却"}},
		{name: "上限 60 秒，5 分钟空出", reply: replyOK, warm: []string{poolWaitB}, setup: limit(m, freeAt(5*m, poolWaitB)), want: []poolWaitWant{servedAt(5*m, 5*m)},
			logged: []string{"排队超过 1m0s，继续等待 | 依据=已回 200"}},
		{name: "上限 60 秒，占位已满", reply: replyOK, warm: []string{poolWaitB}, setup: full(limit(m, busyB)), want: []poolWaitWant{streamEnd(m, "上限 1m0s")}},
		{name: "上限 1 秒", reply: replyOK, warm: []string{poolWaitB}, setup: full(limit(s, freeAt(44*s, poolWaitB))), want: []poolWaitWant{servedAt(44*s, 44*s)}},
		{name: "主用模型不排队", kinds: poolWaitKinds[:2], reply: replyOK, warm: []string{poolWaitB}, setup: limit(0, busyB), want: []poolWaitWant{httpEnd(429, 0, "上限 0s")}},
		{name: "其他模型不限时", kinds: other, reply: replyOK, warm: []string{poolWaitB}, setup: limit(0, freeAt(5*m, poolWaitB)),
			want: []poolWaitWant{{status: http.StatusOK, headerAt: 10 * s, endAt: 5 * m, served: true, sends: []time.Duration{5 * m}}}},
		{name: "REQUEST_TIMEOUT 40 秒", reply: replyOK, warm: []string{poolWaitB}, setup: timeout(40 * s), want: []poolWaitWant{httpEnd(429, 35*s, "上限 35s")}},
		{name: "REQUEST_TIMEOUT 45 秒", reply: replyOK, warm: []string{poolWaitB}, setup: timeout(45 * s), want: []poolWaitWant{httpEnd(429, 40*s, "上限 40s")}},
		{name: "REQUEST_TIMEOUT 40.6 秒，出口限速", kinds: other, reply: replyFirst(20*s, forbiddenFailure), warm: two, setup: func(t *testing.T, env *poolWaitEnv) {
			env.service.timeout.Store(int64(40600 * time.Millisecond))
			env.limitEgress(t, 10*s)
		}, want: []poolWaitWant{httpEnd(429, 35600*time.Millisecond, "已排队 15.6s，上限 16s", 0)}, logged: []string{" | 工具续调=是"}},
		{name: "REQUEST_TIMEOUT 60 秒", reply: replyOK, warm: []string{poolWaitB}, setup: timeout(m), want: []poolWaitWant{httpEnd(429, 45*s, "上限 45s")}},
		{name: "REQUEST_TIMEOUT 20 秒，不早于排队上限", reply: replyOK, warm: []string{poolWaitB}, setup: func(t *testing.T, env *poolWaitEnv) {
			env.setLimit(18 * s)
			timeout(20*s)(t, env)
		}, want: []poolWaitWant{httpEnd(429, 18*s, "上限 18s")}},
		{name: "REQUEST_TIMEOUT 2 分钟，最晚一轮离写出响应头太近、不占位", reply: replyOK, warm: []string{poolWaitB}, setup: timeout(2 * m),
			want: []poolWaitWant{httpEnd(429, 45*s, "上限 45s")}},
		{name: "REQUEST_TIMEOUT 2 分 50 秒，最晚一轮比写出响应头晚 1 分钟", reply: replyOK, warm: []string{poolWaitB}, setup: timeout(2*m + 50*s),
			want: []poolWaitWant{streamEnd(110*s, "上限 1m50s")}},
	}))
}

// TestPoolWaitEgressLine 其他模型的工具续调按出口限速排队时，不论之前有没有发送过、已经排了多久，都不按 30 秒的上限结束：排到分界线，那时取到占位就排到最晚
// 一轮，没有取到以 HTTP 429 结束。新问题与响应头已写出、没有占位的续调照旧排满 30 秒
func TestPoolWaitEgressLine(t *testing.T) {
	const s, ms, m = time.Second, time.Millisecond, time.Minute
	two := []string{poolWaitA, poolWaitB}
	placed, requeued := "排队超过 45s，继续等待 | 依据=工具续调 | 原因="+waitReasonEgress, "1s 后再试（等恢复）| 原因="+waitReasonEgress
	many, others := switchTestIDs(4), switchTestIDs(15)
	// 110 秒起出口限速，下一个令牌在 170 秒、到 160 秒时又推迟到 230 秒
	delayed := func(t *testing.T, env *poolWaitEnv) {
		env.limitEgress(t, 110*s)
		env.delayEgress(t, 160*s, poolWaitC)
	}
	unlogged := func(fragment string) func(*testing.T, *poolWaitEnv) {
		return func(t *testing.T, env *poolWaitEnv) {
			if progressLogged(env.service, fragment) {
				t.Fatalf("请求进度不应有 %q", fragment)
			}
		}
	}
	rows := []poolWaitRow{
		{name: "排了 19 秒后第二次发送也失败", reply: func(call poolWaitCall) (time.Duration, error) {
			if call.index < 2 {
				return s, forbiddenFailure()
			}
			return 0, nil
		}, warm: many, setup: func(t *testing.T, env *poolWaitEnv) {
			// 20 秒时放开限速半秒，第二次发送之后又限速
			env.limitEgress(t, 500*ms)
			for at, limit := range map[time.Duration]int{20 * s: 0, 20500 * ms: 1} {
				timer := time.AfterFunc(at, func() { env.pool.SetEgressRateLimit("", aistudio.EgressLaneNormal, limit) })
				t.Cleanup(func() { timer.Stop() })
			}
		}, want: []poolWaitWant{servedAt(80500*ms, 0, 20*s, 80500*ms)}, logged: []string{placed}},
		{name: "有占位，一直限速到最晚一轮", reply: replyFirst(s, forbiddenFailure), warm: others, setup: func(t *testing.T, env *poolWaitEnv) {
			env.limitEgress(t, 500*ms)
			for at := 10 * s; at < 14*m; at += m {
				env.delayEgress(t, at, others...)
			}
		}, want: []poolWaitWant{streamEnd(14*m, "已排队 13m59s，上限 13m59s", 0)}, logged: []string{placed}},
		{name: "上限 60 秒，响应头写出时还没到分界线", reply: replyFirst(12*s, forbiddenFailure), warm: two, setup: func(t *testing.T, env *poolWaitEnv) {
			env.setLimit(m)
			env.limitEgress(t, 10500*ms)
		}, want: []poolWaitWant{servedAt(70500*ms, 0, 70500*ms)}, logged: []string{"其他模型排队超过 38s，", "已回 200 还没有内容，5s 后再试（第 1/3 轮）"}},
		{name: "REQUEST_TIMEOUT 110 秒，最晚一轮离写出响应头太近，到分界线以 HTTP 429 结束", reply: replyFirst(40*s, forbiddenFailure), warm: two,
			setup: func(t *testing.T, env *poolWaitEnv) {
				env.service.timeout.Store(int64(110 * s))
				env.limitEgress(t, 30*s)
			}, want: []poolWaitWant{httpEnd(429, 45*s, "已排队 5s，上限 5s", 0)}, logged: []string{"立即返回 429 | 原因=" + waitReasonEgress}},
		{name: "已回 200，占位已满", reply: replyFirst(2*m, forbiddenFailure), warm: two, setup: full(egressLimitedAt(110 * s)),
			want: []poolWaitWant{streamEnd(150*s, "上限 30s", 0)}},
		{name: "已回 200，再来一轮取得占位", reply: replyFirst(2*m, forbiddenFailure), warm: append(two, poolWaitC), setup: delayed,
			want: []poolWaitWant{servedAt(230*s, 0, 230*s)}, logged: []string{"5s 后再试（第 1/3 轮）| 原因=" + waitReasonEgress}, after: unlogged(requeued)},
	}
	for _, first := range []time.Duration{s, 4 * s, 10 * s, 17 * s, 21 * s} {
		rows = append(rows,
			poolWaitRow{name: "先发过一次，" + first.String(), reply: replyFirst(first, forbiddenFailure), warm: two, setup: egressLimitedAt(500 * ms),
				want: []poolWaitWant{servedAt(60500*ms, 0, 60500*ms)}, logged: []string{placed}},
			poolWaitRow{name: "先发过一次，" + first.String() + "，占位已满", reply: replyFirst(first, forbiddenFailure), warm: two, setup: full(egressLimitedAt(500 * ms)),
				want: []poolWaitWant{httpEnd(429, 45*s, fmt.Sprintf("已排队 %s，上限 %[1]s", 45*s-first), 0)}})
	}
	rows = append(followUpRows(rows),
		poolWaitRow{name: "非流式，先发过一次", protocol: "gemini-once+tool", reply: replyFirst(10*s, forbiddenFailure), warm: two, setup: egressLimitedAt(500 * ms),
			want: []poolWaitWant{{status: http.StatusOK, headerAt: 60500 * ms, endAt: 60500 * ms, served: true, sends: []time.Duration{0, 60500 * ms}}}, logged: []string{placed}},
		poolWaitRow{name: "新问题", protocol: "gemini-once", reply: replyFirst(36*s, forbiddenFailure), warm: two, setup: egressLimitedAt(10 * s),
			want: []poolWaitWant{httpEnd(429, 66*s, "上限 30s", 0)}},
		poolWaitRow{name: "已回 200 的新问题，每轮排满 30 秒", reply: replyFirst(2*m, forbiddenFailure), warm: append(two, poolWaitC), setup: delayed,
			want: []poolWaitWant{servedAt(230*s, 0, 230*s)}, logged: []string{"5s 后再试（第 1/3 轮）| 原因=" + waitReasonEgress, requeued}})
	for index := range rows {
		rows[index].kinds = poolWaitKinds[2:]
	}
	runPoolWaitRows(t, rows)
}

// TestPoolWaitFollowUpRetryAfter 工具续调排到分界线才以 HTTP 429 结束，Retry-After 仍按配置的排队上限（10 秒，另加最多 2 秒随机），不按实际排的 45 秒
func TestPoolWaitFollowUpRetryAfter(t *testing.T) {
	const s = time.Second
	for _, kind := range poolWaitKinds {
		t.Run(kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newPoolWaitEnv(t, kind, replyOK, []string{poolWaitA}, nil, 0)
				env.setLimit(10 * s)
				full(allBusy(poolWaitA))(t, env)
				result := env.post(t, t.Context(), "gemini+tool")
				httpEnd(429, 45*s, "上限 45s").check(t, env, result)
				if seconds, err := strconv.Atoi(result.header.Get("Retry-After")); err != nil || seconds < 10 || seconds > 12 {
					t.Fatalf("Retry-After=%q，期望 10～12 秒", result.header.Get("Retry-After"))
				}
			})
		})
	}
}

// TestPoolWaitFollowUpProtocols 五种入口的工具续调（含文字协议的）规则相同：占位已满时 45 秒以 HTTP 429 结束，Retry-After 与原因头同新问题；有占位时等到 5 分钟空出的槽位。
// 非流式没有先写出的响应头，过了分界线同样要占位，一直没有槽位时到最晚一轮仍以 HTTP 429 结束
func TestPoolWaitFollowUpProtocols(t *testing.T) {
	const s, m = time.Second, time.Minute
	for protocol := range poolWaitToolBodies {
		once := protocol == "gemini-once+tool"
		run := func(name string, setup func(*testing.T, *poolWaitEnv), want poolWaitWant) {
			t.Run(protocol+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					env := newPoolWaitEnv(t, poolWaitUltra, replyOK, []string{poolWaitA}, nil, 0)
					setup(t, env)
					result := env.post(t, t.Context(), protocol)
					want.check(t, env, result)
					if want.served || want.status == http.StatusOK {
						return
					}
					seconds, err := strconv.Atoi(result.header.Get("Retry-After"))
					if reason := result.header.Get(api.LimitReasonHeader); err != nil || seconds < 30 || seconds > 33 || reason != api.LimitReasonLocalQueue {
						t.Fatalf("Retry-After=%q %s=%q，期望 30～33 秒与 %s", result.header.Get("Retry-After"), api.LimitReasonHeader, reason, api.LimitReasonLocalQueue)
					}
				})
			})
		}
		run("占位已满", full(allBusy(poolWaitA)), httpEnd(429, 45*s, "最后等待原因：账号全部忙碌"))
		if !once {
			run("5 分钟空出", freeAt(5*m, poolWaitA), servedAt(5*m, 5*m))
			continue
		}
		run("5 分钟空出", freeAt(5*m, poolWaitA), poolWaitWant{status: http.StatusOK, headerAt: 5 * m, endAt: 5 * m, served: true, sends: []time.Duration{5 * m}})
		run("一直没有空出", allBusy(poolWaitA), httpEnd(429, 14*m, "上限 14m0s，总耗时 14m0s"))
	}
}

// TestPoolWaitFollowUpExcluded 不套用优先、分界线与占位的工具续调按原来的排队上限结束：指定账号的请求。改用的目标模型照样套用（见
// TestPoolWaitFollowUpFallbackTarget），目标没有成功时等恢复、用源模型再来一轮
func TestPoolWaitFollowUpExcluded(t *testing.T) {
	const s = time.Second
	for _, kind := range poolWaitKinds {
		t.Run("指定账号/"+kind.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newPoolWaitEnv(t, kind, replyOK, []string{poolWaitA, poolWaitB}, nil, 0)
				env.busy(t, poolWaitA)
				httpEnd(429, 30*s, "上限 30s").check(t, env, env.postTo(t, t.Context(), poolWaitPinned{env.service}, "gemini+tool"))
			})
		})
	}
	t.Run("先改用再来一轮", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// 源模型 20 秒后恢复：先照常交给 MODEL_FALLBACKS（目标返回 404），再等到恢复用源模型再来一轮，目标不再调用
			env := poolWaitFallbackEnv(t, func(call poolWaitCall) (time.Duration, error) {
				if call.model == fallbackTarget {
					return 0, &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusNotFound, Code: 5, Message: "Requested entity was not found."}
				}
				return 0, nil
			}, poolWaitA)
			env.cool(t, 20*s, poolWaitA)
			result := env.post(t, t.Context(), "gemini+tool")
			if !result.served() || result.endAt != 20*s || env.upstream.count(fallbackTarget) != 1 || env.upstream.count(fallbackSource) != 1 {
				t.Fatalf("status=%d 结束=%s 目标 %d 次 源 %d 次 错误=%q，期望 20 秒时由源模型完成", result.status, result.endAt,
					env.upstream.count(fallbackTarget), env.upstream.count(fallbackSource), result.entry.Error)
			}
			env.expectSettled(t)
		})
	})
}

// TestPoolWaitFollowUpFallbackTarget MODEL_FALLBACKS 改用的目标模型照样保护工具续调：源模型候选全部冷却（3 小时）、立即改用，目标模型的账号忙碌。
// 续调在目标模型上同样排到分界线、取得占位接着排（占位按目标模型计），响应头照样扣到首个事件或 50 秒，不在改用之后按目标模型的等待提前写出；
// 目标模型的占位已满时在分界线以 HTTP 429 结束
func TestPoolWaitFollowUpFallbackTarget(t *testing.T) {
	const s, m = time.Second, time.Minute
	for _, test := range []struct {
		name  string
		setup func(*testing.T, *poolWaitEnv)
		want  poolWaitWant
		log   string
	}{
		{name: "目标 40 秒空出，响应头不提前写出", setup: freeAt(40*s, poolWaitA), want: servedAt(40*s, 40*s)},
		{name: "目标 2 分钟空出", setup: freeAt(2*m, poolWaitA), want: servedAt(2*m, 2*m),
			log: "排队超过 45s，继续等待 | 依据=工具续调 | 原因=账号全部忙碌 | 占位=1/2"},
		{name: "目标一直忙，排到最晚一轮", setup: allBusy(poolWaitA), want: streamEnd(14*m, "已按 MODEL_FALLBACKS 改用其他模型：gemini-4-carbon 不可用")},
		{name: "目标的占位已满", setup: func(t *testing.T, env *poolWaitEnv) {
			env.busy(t, poolWaitA)
			env.occupyPlacesFor(t, fallbackTarget, poolWaitPlacesMax)
		}, want: httpEnd(429, 45*s, "已按 MODEL_FALLBACKS 改用其他模型"), log: " | 工具续调=是 | 占位=100/2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := poolWaitFallbackEnv(t, replyOK, poolWaitA)
				env.cool(t, 3*time.Hour, poolWaitA)
				test.setup(t, env)
				test.want.check(t, env, env.post(t, t.Context(), "gemini+tool"))
				if env.upstream.count(fallbackSource) != 0 {
					t.Fatalf("源模型不应发往上游：%v", env.upstream.times())
				}
				if test.log != "" {
					expectProgress(t, env.service, test.log)
				}
			})
		})
	}
	t.Run("新问题照目标模型自己的排队上限", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			env := poolWaitFallbackEnv(t, replyOK, poolWaitA)
			env.cool(t, 3*time.Hour, poolWaitA)
			env.busy(t, poolWaitA)
			httpEnd(429, 30*s, "已按 MODEL_FALLBACKS 改用其他模型").check(t, env, env.post(t, t.Context(), "gemini"))
		})
	})
}

// TestPoolWaitFollowUpFallbackTargetEdges 改用的目标模型保护续调的边界：源模型不排队时照原规则；目标模型都没有成功、等源模型恢复期间目标模型上的
// 占位已归还；目标模型上出口原因的本地拒绝与新问题一样记进本地限流计数
func TestPoolWaitFollowUpFallbackTargetEdges(t *testing.T) {
	const s = time.Second
	t.Run("源模型不排队时照原规则", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// 只有 argon 是 Ultra 主用模型、排队上限为 0（不排队，不扣住）；carbon 按其他模型排队 30 秒
			env := poolWaitFallbackEnv(t, replyOK, poolWaitA)
			setUltraPrimaryModels(env.service, []string{fallbackSource}, 0)
			env.service.setOtherQueueWait(30 * s)
			env.cool(t, 3*time.Hour, poolWaitA)
			env.busy(t, poolWaitA)
			httpEnd(429, 30*s, "已按 MODEL_FALLBACKS 改用其他模型").check(t, env, env.post(t, t.Context(), "gemini+tool"))
		})
	})
	t.Run("等源模型恢复时归还目标模型的占位", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			// argon 100 秒恢复；carbon 的账号忙到 60 秒，那时 carbon 冷却 3 小时：续调 45 秒在 carbon 上占位，60 秒起等 argon 恢复
			env := poolWaitFallbackEnv(t, replyOK, poolWaitA)
			env.cool(t, 100*s, poolWaitA)
			release := holdLease(t, env.pool, poolWaitA)
			timer := time.AfterFunc(60*s, func() {
				coolModelFor(t, env.pool, poolWaitA, fallbackTarget, 3*time.Hour)
				release()
			})
			t.Cleanup(func() { timer.Stop() })
			targetKey, sourceKey := env.placeKeyFor(t, fallbackTarget), env.placeKey(t)
			var during [2]int
			probe := time.AfterFunc(80*s, func() {
				env.service.waitPlaces.mu.Lock()
				defer env.service.waitPlaces.mu.Unlock()
				during = [2]int{env.service.waitPlaces.used[targetKey], env.service.waitPlaces.used[sourceKey]}
			})
			t.Cleanup(func() { probe.Stop() })
			result := env.post(t, t.Context(), "gemini+tool")
			if !result.served() || during != [2]int{0, 1} {
				t.Fatalf("有内容=%v 结束=%s 错误=%q，80 秒时目标模型占位 %d、源模型 %d，期望拿到内容、0 与 1", result.served(), result.endAt, result.entry.Error, during[0], during[1])
			}
			env.expectSettled(t)
		})
	})
	t.Run("目标模型上的本地限流拒绝照样计数", func(t *testing.T) {
		counts := map[string]int{}
		for _, protocol := range []string{"gemini", "gemini+tool"} {
			synctest.Test(t, func(t *testing.T) {
				ids := switchTestIDs(9)
				env := poolWaitFallbackEnv(t, func(call poolWaitCall) (time.Duration, error) {
					if call.model == fallbackTarget {
						return s, bareRateFailure()
					}
					return 0, nil
				}, ids...)
				for _, id := range ids {
					env.cool(t, 3*time.Hour, id)
				}
				forceEgress(env.service, egressVerdict{Mode: egressLimited, Limited: true, Throttled: true, Limit: 24, Label: "直连", RetryAt: time.Now().Add(s)})
				if result := env.post(t, t.Context(), protocol); result.served() {
					t.Fatalf("%s 不应拿到内容", protocol)
				}
				counts[protocol] = env.localRejects()
			})
		}
		if counts["gemini"] != 1 || counts["gemini+tool"] != 1 {
			t.Fatalf("本地限流拒绝计数 = %v，期望新问题与工具续调各 1", counts)
		}
	})
}

// TestPoolWaitForTargetQueued forTarget 看源模型挂没挂上排队预算：排队上限大于 45 秒的新问题挂上了（不能占位，attached 为假），响应头已写出之后
// 改用时目标模型照样受保护；没挂上的（源模型不排队）与响应头还没写出的新问题不套用
func TestPoolWaitForTargetQueued(t *testing.T) {
	const s = time.Second
	for _, test := range []struct {
		name      string
		limit     time.Duration
		committed bool
		want      bool
	}{
		{name: "上限 60 秒、响应头已写出", limit: 60 * s, committed: true, want: true},
		{name: "上限 30 秒、响应头已写出", limit: 30 * s, committed: true, want: true},
		{name: "上限 60 秒、响应头还没写出", limit: 60 * s},
		{name: "源模型不排队", committed: true},
	} {
		hold := aistudio.NewStreamStartHold()
		if test.committed {
			hold.CommitIfDue(time.Now(), 0)
		}
		now := time.Now()
		pw := &poolWait{service: &trackedService{}, hold: hold, startedAt: now, line: now.Add(poolWaitHeaderMax - poolWaitLineMargin), lastTurn: now.Add(14 * time.Minute), key: "k"}
		if test.limit > 0 {
			pw.attach(&leaseWaitBudget{limit: test.limit})
		}
		target := pw.forTarget(fallbackTarget, &leaseWaitBudget{limit: 30 * s})
		if (target != nil) != test.want {
			t.Errorf("%s：目标模型受保护 = %v，期望 %v", test.name, target != nil, test.want)
		}
		if target != nil && (target.source != pw || target.group() == pw.group()) {
			t.Errorf("%s：目标那一份应指回源模型、按目标模型另编组", test.name)
		}
	}
}

// TestPoolWaitFallbackHoldsAgain 交给 MODEL_FALLBACKS 时撤销了扣住、目标没有成功：等源模型恢复期间与源模型的下一轮重新扣住响应头，不在目标模型自己的等待
// （排队上限 10 秒加 5 秒）到时先回 200，之后的号池繁忙仍是 HTTP 429
func TestPoolWaitFallbackHoldsAgain(t *testing.T) {
	const s = time.Second
	synctest.Test(t, func(t *testing.T) {
		env := poolWaitFallbackEnv(t, func(poolWaitCall) (time.Duration, error) { return s, targetGoneFailure() }, poolWaitA)
		setUltraPrimaryModels(env.service, []string{fallbackSource, fallbackTarget}, 10*s)
		env.cool(t, 20*s, poolWaitA)
		env.fillPlaces(t)
		timer := time.AfterFunc(10*s, func() { env.busy(t, poolWaitA) })
		defer timer.Stop()
		httpEnd(429, 45*s, "最后等待原因：账号全部忙碌", 0).check(t, env, env.post(t, t.Context(), "gemini+tool"))
		expectProgress(t, env.service, "工具续调，19s 后再试（第 1/3 轮）| 原因=候选全部冷却")
	})
}

// targetGoneFailure 为改用的目标模型在目录里、调用时却返回 404
func targetGoneFailure() error {
	return &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusNotFound, Code: 5, Message: "Requested entity was not found."}
}

// TestPoolWaitFollowUpStandby 工具续调的额度 429 之后先只等已启动的 Worker；过了分界线、取到占位后用上备用账号（后台扩容）：C 的 Worker 从 45 秒起启动
func TestPoolWaitFollowUpStandby(t *testing.T) {
	const s = time.Second
	runPoolWaitRows(t, followUpRows([]poolWaitRow{
		{name: "额度 429 之后", kinds: poolWaitKinds[:1], reply: replyFirst(3*s, dailyQuotaFailure), warm: []string{poolWaitA, poolWaitB}, standby: []string{poolWaitC},
			launch: 10 * s, setup: allBusy(poolWaitB), want: []poolWaitWant{servedAt(55*s, 0, 55*s)}},
	}))
}

// TestPoolWaitColdStartMark 持有占位只解除额度失败之后的选号“只用已启动的 Worker”的标记：Build 试探、从不冷启动的 Drive 选号与续写运行用的标记不变，
// 没有占位时两种都不冷启动
func TestPoolWaitColdStartMark(t *testing.T) {
	for _, test := range []struct {
		name   string
		mark   func(context.Context) context.Context
		place  bool
		starts bool
	}{
		{"额度失败之后，有占位", withoutColdStartAfterQuota, true, true}, {"额度失败之后，没有占位", withoutColdStartAfterQuota, false, false},
		{"从不冷启动，有占位", withoutColdStart, true, false},
		{"额度失败之后的 Build 试探，有占位", func(ctx context.Context) context.Context { return withoutColdStart(withoutColdStartAfterQuota(ctx)) }, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newPoolWaitEnv(t, poolWaitUltra, replyOK, nil, []string{poolWaitA}, time.Second)
				ctx, release := env.service.withPoolWait(aistudio.ContextWithPoolScope(env.service.lifecycle, env.scope()), env.service.lifecycle, aistudio.GenerateRequest{Model: env.model})
				defer release()
				pw := poolWaitFrom(ctx)
				pw.lastTurn = time.Now().Add(14 * time.Minute)
				pw.attach(pw.requestBudget(func() *leaseWaitBudget { return env.service.requestBudget(env.model, env.scope()) }))
				if test.place {
					_, _ = pw.take(pw.lastTurn)
				}
				lease, err := env.service.acquireWarmLease(test.mark(withLeaseWaitBudget(ctx, pw.budget)), aistudio.AccountSelection{
					ModelID: env.model, Method: "generateContent", Pool: env.scope(),
				})
				if lease != nil {
					_ = lease.Release()
				}
				var none *noImmediateLeaseError
				if test.starts != (lease != nil) || !test.starts && (!errors.As(err, &none) || none.reason != primaryQuotaReasonNoWarm) {
					t.Fatalf("lease=%v err=%v，期望现场冷启动=%v", lease != nil, err, test.starts)
				}
			})
		})
	}
}

// TestPoolWaitBuildProbeNoColdStart 再来一轮的请求（已持有占位）正好轮到 Build 试探：试探只能用没有启动 Worker 的备用账号 A 时不等它冷启动，照常由 90 秒时
// 恢复的热账号完成。分区已满、试探改为排队等的时候同样不替换 Worker 去启动 A
func TestPoolWaitBuildProbeNoColdStart(t *testing.T) {
	const s = time.Second
	for _, kind := range poolWaitKinds {
		for name, packed := range map[string]bool{"分区有空位": false, "分区已满": true} {
			t.Run(name+"/"+kind.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					others := switchTestIDs(buildPauseAccounts)
					env := newPoolWaitEnv(t, kind, replyFirst(60*s, cooledFailure(30*s)), []string{poolWaitB}, append([]string{poolWaitA}, others...), 40*s)
					env.pool.SetUpstreamChannels([]aistudio.Channel{aistudio.ChannelBuild, aistudio.ChannelPlayground})
					chat := func(id string) aistudio.Model {
						return aistudio.Model{ID: id, Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true}}
					}
					catalog := func(accountID string, playground string, build string) {
						tier := aistudio.BenefitTierFree
						if kind == poolWaitUltra {
							tier = aistudio.BenefitTierUltra
						}
						if err := errors.Join(env.pool.SetCatalog(accountID, tier, []aistudio.Model{chat(playground)}), env.pool.SetBuildCatalog(accountID, []aistudio.Model{chat(build)})); err != nil {
							t.Fatal(err)
						}
					}
					// 模型只有 B 的 Playground 与 A 的 Build 能生成
					const unrelated = "unrelated-model"
					catalog(poolWaitB, env.model, unrelated)
					catalog(poolWaitA, unrelated, env.model)
					pauses := newBuildPauseTracker(env.pool, env.service.requests)
					pauses.jitter = func(time.Duration) time.Duration { return 0 }
					env.service.buildPause = pauses
					for _, accountID := range others {
						catalog(accountID, unrelated, unrelated)
						pauses.disabled(accountID, accountID, false)
					}
					if packed {
						env.service.workers.setUltraCapacity(1, 1)
						env.service.workers.warmTarget.Store(1)
						env.service.workers.maxActive.Store(1)
						pauses.mu.Lock()
						pauses.probeMisses = buildProbeQueueAfter
						pauses.mu.Unlock()
					}
					// B 上的第一次尝试 60 秒时失败、那时起冷却到 90 秒；试探 62 秒时到期，65 秒时再来的一轮认领
					time.Sleep(buildPauseInterval - 62*s)
					timer := time.AfterFunc(55*s, func() { env.cool(t, 35*s, poolWaitB) })
					defer timer.Stop()
					servedAt(90*s, 0, 90*s).check(t, env, env.post(t, t.Context(), "gemini"))
					if packed && len(env.launches) != 0 {
						t.Fatalf("分区已满时不应启动 Worker：%v", env.launches)
					}
					if status := pauses.status(); status.Probing || !env.pool.BuildGenerationPaused() {
						t.Fatalf("试探应没有结论：%+v", status)
					}
					expectProgress(t, env.service, "已回 200 还没有内容，5s 后再试（第 1/3 轮）")
				})
			})
		}
	}
}

// TestPoolWaitFollowUpPlaces 工具续调的占位数按 5 分钟内能轮到多少个算（每个账号 4 个槽位）：4 个账号 16 个、1 个账号 4 个；REQUEST_TIMEOUT 为 5 分钟时
// 分界线到最晚一轮只有 195 秒，分别为 11 个与 3 个
func TestPoolWaitFollowUpPlaces(t *testing.T) {
	const m = time.Minute
	var rows []poolWaitRow
	for _, test := range []struct {
		accounts int
		timeout  time.Duration
		places   string
	}{{4, 15 * m, "占位=1/16 | 最晚=14m0s"}, {1, 15 * m, "占位=1/4 | 最晚=14m0s"}, {4, 5 * m, "占位=1/11 | 最晚=4m0s"}, {1, 5 * m, "占位=1/3 | 最晚=4m0s"}} {
		ids := switchTestIDs(test.accounts)
		rows = append(rows, poolWaitRow{name: fmt.Sprintf("%d 个账号，REQUEST_TIMEOUT %s", test.accounts, test.timeout), kinds: poolWaitKinds[:1], reply: replyOK, warm: ids,
			setup: func(t *testing.T, env *poolWaitEnv) {
				env.service.timeout.Store(int64(test.timeout))
				env.pool.SetPerAccountConcurrency(4)
				freeAt(2*m, slices.Concat(ids, ids, ids, ids)...)(t, env)
			}, want: []poolWaitWant{servedAt(2*m, 2*m)}, logged: []string{"依据=工具续调 | 原因=账号全部忙碌 | " + test.places}})
	}
	one := switchTestIDs(1)
	rows = append(rows,
		// 一步工具调用多半远短于 5 分钟：最近 2 分钟实际放行了 24 个，照这个速度到最晚一轮（195 秒）还能放行 39 个，比按槽位数算的 3 个多
		poolWaitRow{name: "按实测放行速度给占位", kinds: poolWaitKinds[:1], reply: replyOK, warm: one, setup: func(t *testing.T, env *poolWaitEnv) {
			env.service.timeout.Store(int64(5 * m))
			env.pool.SetPerAccountConcurrency(4)
			for range 24 {
				env.service.waitPlaces.serve(env.placeKey(t), time.Now())
			}
			freeAt(2*m, slices.Concat(one, one, one, one)...)(t, env)
		}, want: []poolWaitWant{servedAt(2*m, 2*m)}, logged: []string{"依据=工具续调 | 原因=账号全部忙碌 | 占位=1/39 | 最晚=4m0s"}},
		// 持有过占位的请求取得账号后失败、又要排队：别的请求已把占位占满，它重新取时不看上限，不被后来的挤掉
		poolWaitRow{name: "占过位的请求失败回来照样排", reply: failUntil(1, time.Second, serverFailure), warm: []string{poolWaitA, poolWaitB},
			setup: func(t *testing.T, env *poolWaitEnv) {
				freeAt(m, poolWaitA)(t, env)
				freeAt(3*m, poolWaitB)(t, env)
				timer := time.AfterFunc(55*time.Second, func() { env.occupyPlaces(t, poolWaitPlacesMax) })
				t.Cleanup(func() { timer.Stop() })
			}, want: []poolWaitWant{servedAt(3*m, m, 3*m)},
			logged: []string{"依据=工具续调 | 原因=账号全部忙碌 | 占位=1/", "依据=已回 200 | 原因=账号全部忙碌 | 占位=101/"}},
	)
	runPoolWaitRows(t, followUpRows(rows))
}

// TestPoolWaitRateLimitedMinutes 号池的 4 个账号都在限流、每次 1 秒后返回 429，持续 1 到 8 分钟：工具续调要么等到恢复、要么以 HTTP 429 结束，
// 不会先回 200 再在流内报错；最多 4 轮，发往上游的次数不超过每轮换号上限的合计
func TestPoolWaitRateLimitedMinutes(t *testing.T) {
	const s = time.Second
	for _, bad := range []time.Duration{20 * s, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute} {
		for _, kind := range poolWaitKinds {
			t.Run(bad.String()+"/"+kind.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					env := newPoolWaitEnv(t, kind, func(call poolWaitCall) (time.Duration, error) {
						if call.at < bad {
							return s, bareRateFailure()
						}
						return s, nil
					}, switchTestIDs(4), nil, 0)
					result := env.post(t, t.Context(), "gemini+tool")
					sends := len(env.upstream.times())
					if bad == 20*s && !result.served() || !result.served() && result.status != http.StatusTooManyRequests || sends > 4*(primaryRateLimitSwitchLimit+1) {
						t.Fatalf("status=%d 结束=%s 发送 %d 次 错误=%q", result.status, result.endAt, sends, result.entry.Error)
					}
					env.expectSettled(t)
				})
			})
		}
	}
}

// TestPoolWaitResumeStateExcluded full- 带着续写状态换号（救援换号）时照原来的排队上限：没有空闲账号就结束，交出已写内容，不等到工具续调的分界线，响应头已
// 写出时也不占位继续等。真实的 aistudio.Client 接在假上游上：第一个账号写出两段后遇到额度类 429，第二个账号一直忙
func TestPoolWaitResumeStateExcluded(t *testing.T) {
	const s, m = time.Second, time.Minute
	for _, kind := range poolWaitKinds[1:] {
		for protocol, delay := range map[string]time.Duration{"full+tool": 3 * s, "full": 2 * m} {
			t.Run(protocol+"/"+kind.String(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					upstream := &longRuntimeUpstream{streams: resumeStreams(resumeQuotaTrailer), delays: map[int]time.Duration{0: delay}}
					service := resumeService(t, upstream, []string{resumeTestAlice, resumeTestBob}, nil)
					service.timeout.Store(int64(poolWaitTimeout))
					env := &poolWaitEnv{service: service, pool: service.pool, kind: kind, model: testRuntimeModel}
					env.setLimit(poolWaitLimit)
					service.pool.SetPerAccountConcurrency(1)
					env.busy(t, resumeTestBob)
					result := env.postTo(t, t.Context(), service, protocol)
					want := max(delay, poolWaitLimit)
					if kind == poolWaitOther {
						want = delay + poolWaitLimit
					}
					// 两轮之间另有不到 1 秒的等待
					if result.endAt < want || result.endAt >= want+s || !strings.Contains(result.body, "第二段") || strings.Contains(result.body, "第三段") {
						t.Fatalf("结束=%s 错误=%q 正文=%s，期望 %s 时交出已写内容", result.endAt, result.entry.Error, result.body, want)
					}
					if !progressLoggedAll(service, "模型排队超过 30s，"+resumeSwitchEnding+" | 原因=账号全部忙碌") || progressLoggedAll(service, "继续等待 | 依据=") {
						t.Fatalf("应按配置的排队上限结束，不占位: %v", serviceLogMessages(service.requests))
					}
					env.expectSettled(t)
				})
			})
		}
	}
}

// TestPoolWaitExtraPoolPlaces 只有补充池能服务的模型（默认地址的付费模型）按能借的 Worker 给占位：3 个忙碌的补充池 Worker、各 2 个并发，12 个工具续调
// 到了分界线时 6 个取到占位、接着排，其余 6 个以号池繁忙结束
func TestPoolWaitExtraPoolPlaces(t *testing.T) {
	lent := []string{"places-pro-a@example.com", "places-pro-b@example.com", "places-pro-c@example.com"}
	env := newBorrowEnv(t, []string{"places-n-a@example.com"}, nil, lent, 3, 4)
	env.cool(t, lent...)
	env.promote(t, "places-n-a@example.com")
	env.lend(t, lent...)
	env.service.setOtherQueueWait(time.Second)
	for _, id := range lent {
		t.Cleanup(occupy(t, env.pool, id))
	}
	ctx, cancel := context.WithCancel(aistudio.ContextWithPoolScope(env.ctx, aistudio.PoolScopeNormal))
	defer cancel()
	results := make(chan error, 12)
	for range cap(results) {
		go func() {
			requestCtx, release := env.service.withPoolWait(ctx, ctx, aistudio.GenerateRequest{Model: borrowPaidModel})
			defer release()
			pw := poolWaitFrom(requestCtx)
			pw.followUp, pw.lastTurn, pw.line = true, time.Now().Add(14*time.Minute), time.Now().Add(time.Second)
			budget := pw.requestBudget(func() *leaseWaitBudget { return env.service.otherBudget(borrowPaidModel, aistudio.PoolScopeNormal) })
			pw.attach(budget)
			requestCtx = withExtraPlan(withLeaseWaitBudget(requestCtx, budget), env.service.newExtraPlan(requestCtx, aistudio.PoolScopeNormal, borrowPaidModel, true))
			lease, err := env.service.acquireWarmLease(requestCtx, aistudio.AccountSelection{
				ModelID: borrowPaidModel, Method: "generateContent", Pool: aistudio.PoolScopeNormal,
			})
			if lease != nil {
				_ = lease.Release()
			}
			results <- err
		}()
	}
	for range 6 {
		var busy *aistudio.CapacityBusyError
		if err := <-results; !errors.As(err, &busy) || !strings.HasSuffix(busy.Detail, " | 工具续调=是 | 占位=6/6") {
			t.Fatalf("err=%v detail=%+v，期望占位已满（6/6）时以号池繁忙结束", err, busy)
		}
	}
	places := &env.service.waitPlaces
	places.mu.Lock()
	used := maps.Clone(places.used)
	places.mu.Unlock()
	if len(used) != 1 || slices.Collect(maps.Values(used))[0] != 6 {
		t.Fatalf("占位 = %v，期望 6 个", used)
	}
	cancel()
	for range 6 {
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatalf("取到占位的请求 err=%v，期望一直排到取消", err)
		}
	}
}

// TestPoolWaitFollowUpCancel 工具续调等着再来一轮、占位排队时客户端断开：立即按取消结束（499），等着再来一轮的写明在等什么，占位归还、不留下等待者
func TestPoolWaitFollowUpCancel(t *testing.T) {
	const s, m = time.Second, time.Minute
	for _, test := range []struct {
		name  string
		setup func(*testing.T, *poolWaitEnv)
		at    time.Duration
	}{{"等着再来一轮", coolFor(30*s, poolWaitA), 10 * s}, {"占位排队", allBusy(poolWaitA), 3 * m}} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := newPoolWaitEnv(t, poolWaitUltra, replyOK, []string{poolWaitA}, nil, 0)
				test.setup(t, env)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				timer := time.AfterFunc(test.at, cancel)
				defer timer.Stop()
				result := env.post(t, ctx, "gemini+tool")
				if result.endAt != test.at || result.entry.Status != 499 {
					t.Fatalf("结束=%s 访问日志 status=%d error=%q，期望断开时立即按 499 结束", result.endAt, result.entry.Status, result.entry.Error)
				}
				env.expectSettled(t)
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*s)
		defer cancel()
		err := (&poolWait{followUp: true}).pause(ctx, time.Now().Add(30*s), &aistudio.AllCoolingError{ModelID: testRuntimeModel, Until: time.Now().Add(30 * s)})
		if !errors.Is(err, context.DeadlineExceeded) || !strings.HasPrefix(err.Error(), "工具续调，等待再试 10s 后请求结束（上一轮：") {
			t.Fatalf("err=%v，期望写明工具续调在等什么", err)
		}
	})
}

// TestPoolWaitLine 分界线：响应头的总上限从 API 层调用生成服务算起（非流式从请求到达算），与首事件前期限取较早的，减 5 秒；不早于配置的排队上限
func TestPoolWaitLine(t *testing.T) {
	const s = time.Second
	synctest.Test(t, func(t *testing.T) {
		for _, test := range []struct {
			name           string
			called         time.Duration
			timeout, limit time.Duration
			want           time.Duration
		}{
			{"流式", 0, 15 * time.Minute, 30 * s, 45 * s}, {"2 秒前调用的生成服务", 2 * s, 15 * time.Minute, 30 * s, 43 * s}, {"非流式", -1, 15 * time.Minute, 30 * s, 45 * s},
			{"期限更早", 0, 40 * s, 30 * s, 35 * s}, {"排队上限更长", 0, 15 * time.Minute, time.Minute, time.Minute}, {"没有期限", 0, 0, 30 * s, 45 * s},
		} {
			ctx, clientCtx, now := t.Context(), t.Context(), time.Now()
			if test.called >= 0 {
				hold := aistudio.NewStreamStartHold()
				hold.SetSchedule(now.Add(-test.called), poolWaitHeaderMax)
				clientCtx = aistudio.WithStreamStartHold(clientCtx, hold)
			}
			if test.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, test.timeout)
				defer cancel()
			}
			ctx, _ = (&trackedService{}).withPoolWait(ctx, clientCtx, aistudio.GenerateRequest{Model: testRuntimeModel})
			pw := poolWaitFrom(ctx)
			pw.attach(&leaseWaitBudget{limit: test.limit, startedAt: now})
			if got := pw.line.Sub(now); got != test.want {
				t.Errorf("%s：分界线 = %s，期望 %s", test.name, got, test.want)
			}
		}
	})
}

// TestPoolWaitServedRecorded 请求拿到首个事件、开始转发时记一次放行（占位数按实测放行速度算，见 poolWaitRateLimit）；没有拿到内容就结束的不记
func TestPoolWaitServedRecorded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newPoolWaitEnv(t, poolWaitOther, replyOK, []string{poolWaitA}, nil, 0)
		key := env.placeKey(t)
		for index := range 3 {
			if result := env.post(t, t.Context(), "gemini+tool"); !result.served() {
				t.Fatalf("第 %d 次请求没有拿到内容：%+v", index+1, result)
			}
		}
		if got := env.service.waitPlaces.recent(key, time.Now()); got != 3 {
			t.Fatalf("放行记录 = %d，期望 3", got)
		}
		env.busy(t, poolWaitA)
		env.service.otherQueueWait.Store(int64(time.Second))
		if result := env.post(t, t.Context(), "gemini"); result.served() || result.status != http.StatusTooManyRequests {
			t.Fatalf("账号忙碌的新问题应以 429 结束：status=%d", result.status)
		}
		if got := env.service.waitPlaces.recent(key, time.Now()); got != 3 {
			t.Fatalf("没有拿到内容的请求不应记放行：%d", got)
		}
	})
}
