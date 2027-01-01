package aistudio

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

// 同账号重发遇到模型过载时的策略（OverloadPolicy，见 generate.go 的重新生成循环）：app 层挂上策略后，流尾为码 14 时按策略决定是否在同账号
// 原样重发；允许时被放弃的那次交给 ObserveResend 计入判定；不允许时不重发、不占重新生成次数，写一行说明交出错误。没挂策略时与原先相同

// fakeOverloadPolicy 为测试用的策略：allow 为是否允许同账号重发，observed 记下 ObserveResend 收到的错误码与耗时，discards 为 ObserveDiscard 的次数，
// midOutput 为每次 ObserveResend 之前是否刚丢弃过扣住的输出，calls 为 ObserveHeld（H）、ObserveDiscard（D）、ObserveResend（R）的调用顺序
type fakeOverloadPolicy struct {
	mu        sync.Mutex
	allow     bool
	observed  []int64
	elapsed   []time.Duration
	discards  int
	pending   bool
	midOutput []bool
	calls     string
}

func (policy *fakeOverloadPolicy) ObserveDiscard() {
	policy.mu.Lock()
	defer policy.mu.Unlock()
	policy.discards++
	policy.pending = true
	policy.calls += "D"
}

func (policy *fakeOverloadPolicy) ObserveHeld() {
	policy.mu.Lock()
	defer policy.mu.Unlock()
	policy.calls += "H"
}

func (policy *fakeOverloadPolicy) AllowSameAccountResend() bool {
	return policy.allow
}

func (policy *fakeOverloadPolicy) ObserveResend(err *RPCError, elapsed time.Duration) {
	policy.mu.Lock()
	defer policy.mu.Unlock()
	code := int64(-1)
	if err != nil {
		code = err.Code
	}
	policy.observed = append(policy.observed, code)
	policy.elapsed = append(policy.elapsed, elapsed)
	policy.midOutput = append(policy.midOutput, policy.pending)
	policy.pending = false
	policy.calls += "R"
}

func (policy *fakeOverloadPolicy) observations() []int64 {
	policy.mu.Lock()
	defer policy.mu.Unlock()
	return append([]int64(nil), policy.observed...)
}

// TestGenerateOverloadResendPolicy 流尾为模型过载（码 14）：
//   - 允许重发：照旧在同账号原样重发，被放弃的那次交给 ObserveResend（码 14），重发成功交出正文
//   - 不允许重发：只发 1 次，交出码 14 的错误事件，写一行说明，不占重新生成次数
//   - 流尾为其他 5xx（码 13）：策略不参与，照旧重发，不调用 ObserveResend
func TestGenerateOverloadResendPolicy(t *testing.T) {
	overloadTrailer := regenStream(`[14,"This model is currently experiencing high demand. Spikes in demand are usually temporary. Please try again later."]`)
	for _, test := range []struct {
		name     string
		trailer  string
		allow    bool
		sends    int
		observed int
		note     string
	}{
		{name: "允许重发", trailer: overloadTrailer, allow: true, sends: 2, observed: 1, note: "同账号重新生成 | 第 1/2 次 | 流尾错误=HTTP 503"},
		{name: "不允许重发", trailer: overloadTrailer, allow: false, sends: 1, note: "客户端还没收到内容，流尾为模型过载（协议错误码 14），过载收紧中不在同账号重发，交给换号规则 | 流尾错误=HTTP 503"},
		{name: "其他 5xx 不参与", trailer: regenStream(`[13,"Internal error encountered."]`), allow: false, sends: 2, note: "同账号重新生成 | 第 1/2 次 | 流尾错误=HTTP 500"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
				streamResponse(test.trailer), streamResponse(regenStream("", regenTextFrame, regenStopFrame)),
			}}
			policy := &fakeOverloadPolicy{allow: test.allow}
			budget := NewRegenerationBudget()
			notes := &noteRecorder{}
			ctx := ContextWithOverloadPolicy(ContextWithRegenerationBudget(notes.context(context.Background()), budget), policy)
			events, err := regenClient(t, "test", upstream).Generate(ctx, regenRequest("test"))
			if err != nil {
				t.Fatal(err)
			}
			got := replyEvents(t, events)
			if upstream.calls() != test.sends {
				t.Fatalf("发送 %d 次，期望 %d 次", upstream.calls(), test.sends)
			}
			if observed := policy.observations(); len(observed) != test.observed || test.observed > 0 && observed[0] != 14 {
				t.Fatalf("ObserveResend 收到 %v，期望 %d 次码 14", observed, test.observed)
			}
			// 首事件之前的过载没有扣住过输出：不是输出中途的过载（计入过载耗时的估计）
			if policy.discards != 0 || slices.Contains(policy.midOutput, true) {
				t.Fatalf("ObserveDiscard %d 次，输出中途 %v，期望都没有", policy.discards, policy.midOutput)
			}
			if notes.count(test.note) != 1 {
				t.Fatalf("请求说明 = %v，期望 %q", notes.notes, test.note)
			}
			if test.sends == 1 {
				var rpcError *RPCError
				if len(got) != 1 || got[0].Kind != EventError || !errors.As(got[0].Err, &rpcError) || rpcError.Code != 14 {
					t.Fatalf("不重发时应交出码 14 的错误事件：%v", eventKinds(got))
				}
				if budget.Used() != 0 {
					t.Fatalf("不重发时不应占重新生成次数：已用 %d", budget.Used())
				}
				return
			}
			if len(got) != 3 || got[0].Text != "hi" || budget.Used() != 1 {
				t.Fatalf("重发后应交出正文：%v，已用 %d 次", eventKinds(got), budget.Used())
			}
		})
	}
}
