package app

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 出口判定口径不变（原则 1、规格 0-2）：过载照旧以“其他失败”计入出口被拒比例的分母（并把账号记为今天见过），egress_guard.go 不改。
// 这里用同一组上游序列比较功能开与关时出口判定器逐个请求的状态

// overloadEgressScript 为出口测试的上游序列：按请求的第几次发送给出结果（请求按发出的先后编号，从 0 起）。最后一个请求的第一次裸 429
// 让出口判定成立（窗口内第 10 个裸 429），之后的换号进入“出口限速”排队、按主用模型的排队上限立即结束
var overloadEgressScript = [][]overloadReply{
	{overloadReplySuccess},
	{overloadReplyHeader, overloadReplyHeader, overloadReplyHeader, overloadReplyHeader, overloadReplyHeader},
	{overloadReplyHeader, overloadReplyHeader, overloadReplySuccess},
	{overloadReplyBare, overloadReplyBare, overloadReplyBare},
	{overloadReplyBare, overloadReplyBare, overloadReplyBare},
	{overloadReplyBare, overloadReplyBare, overloadReplyBare},
	{overloadReplyBare, overloadReplyBare, overloadReplyBare},
}

// scriptedReplies 返回按脚本给出结果的上游：同一请求的第 n 次发送取脚本里该请求的第 n 个（超出时重复最后一个）；sent 记下每次实际发送的结果
func scriptedReplies(script [][]overloadReply, order func(request string) int) (func(overloadSend, int) overloadReply, func() []overloadReply) {
	var mu sync.Mutex
	attempts := make(map[string]int)
	var sent []overloadReply
	reply := func(send overloadSend, _ int) overloadReply {
		mu.Lock()
		defer mu.Unlock()
		steps := script[order(send.request)]
		attempt := attempts[send.request]
		attempts[send.request]++
		kind := steps[min(attempt, len(steps)-1)]
		sent = append(sent, kind)
		return kind
	}
	return reply, func() []overloadReply {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(sent)
	}
}

// egressSnapshot 为出口判定器在一个请求之后的状态：是否在判定中，窗口内的成功、裸 429、其他失败与冷号首发
type egressSnapshot struct {
	limited                     bool
	success, bare, other, fresh int
}

func (snapshot egressSnapshot) String() string {
	return fmt.Sprintf("判定中=%v 成功=%d 裸限流=%d 其他=%d 冷号首发=%d", snapshot.limited, snapshot.success, snapshot.bare, snapshot.other, snapshot.fresh)
}

// takeEgressSnapshot 读出口判定器现在的状态（全部出口合计）
func takeEgressSnapshot(service *trackedService) egressSnapshot {
	totals := egressTotals(service)
	return egressSnapshot{
		limited: service.egress.anyLimited(),
		success: totals.success, bare: totals.bare, other: totals.other, fresh: totals.fresh,
	}
}

// runEgressScript 按脚本依次发请求（直接调用生成服务），返回每个请求之后的出口状态与上游实际发送的结果。
// 调用方在 synctest 气泡里，环境用内存管道（见 newOverloadBubbleEnv）
func runEgressScript(t *testing.T, retry int, pause time.Duration, params overloadParams, setup func(env *overloadEnv)) ([]egressSnapshot, []overloadReply) {
	t.Helper()
	ids := make(map[string]int)
	for index := range overloadEgressScript {
		ids[fmt.Sprintf("req-egress-%d", index)] = index
	}
	reply, sent := scriptedReplies(overloadEgressScript, func(request string) int { return ids[request] })
	transport := &overloadTransport{reply: reply}
	env := newOverloadBubbleEnv(t, transport, params, retry, pause, switchTestIDs(12)...)
	t.Cleanup(env.service.egress.relaxWG.Wait)
	countJitter(env.service)
	// 主用模型（排队上限很短）：出口判定成立后的“出口限速”排队计入排队上限，最后一个请求立即以 429 结束，不按 6 次/分钟的限速等下去；
	// 开与关相同
	env.service.setPrimaryModels([]string{testRuntimeModel}, 100*time.Millisecond)
	if setup != nil {
		setup(env)
	}
	var snapshots []egressSnapshot
	for index := range overloadEgressScript {
		<-startGenerated(t, env.service, overloadTestRequest(fmt.Sprintf("req-egress-%d", index)), nil)
		snapshots = append(snapshots, takeEgressSnapshot(env.service))
	}
	return snapshots, sent()
}

// TestOverloadEgressUnchanged 同样的成功、裸 429 与过载序列：功能开（生产常量，判定不成立、尝试序列不变）与关时出口判定器逐个请求的状态
// 完全相同，进入判定的是同一个请求；过载计入其他失败。功能开且刹车改变了尝试数时，每次实际发出的尝试给出口的观测与关闭时同类，总数等于实际发送数
func TestOverloadEgressUnchanged(t *testing.T) {
	// 冷号首发按太平洋时间额度日计：在气泡里跑，开与关两次运行在同一额度日内（见 requireBubbleQuotaDay）
	synctest.Test(t, func(t *testing.T) {
		off, offSent := runEgressScript(t, 0, 0, defaultOverloadParams(), nil)
		on, onSent := runEgressScript(t, 1, 15*time.Second, defaultOverloadParams(), nil)
		if !slices.Equal(offSent, onSent) {
			t.Fatalf("判定不成立时尝试序列应相同：关 %v 开 %v", offSent, onSent)
		}
		for index := range off {
			if off[index] != on[index] {
				t.Fatalf("第 %d 个请求之后出口状态不同：关 {%s} 开 {%s}", index+1, off[index], on[index])
			}
		}
		last := off[len(off)-1]
		if !last.limited || last.other != 7 || last.success != 2 || last.bare != 10 {
			t.Fatalf("脚本应让出口判定在最后成立、过载计入其他失败：%s", last)
		}
		if off[len(off)-2].limited {
			t.Fatal("出口判定应在最后一个请求才成立")
		}

		// 刹车改变尝试数：第 2 个请求的第 2 次尝试进行中刹车成立，它在这次过载处停下，之后的请求都被拒绝；每次实际发出的尝试仍按原口径各计一次
		braked, brakedSent := runEgressScript(t, 1, time.Minute, defaultOverloadParams(), func(env *overloadEnv) {
			original := env.transport.reply
			var sends atomic.Int32
			env.transport.setReply(func(send overloadSend, index int) overloadReply {
				if send.request == "req-egress-1" && sends.Add(1) == 2 {
					env.guard.gate.Trip(overloadKeyOf(aistudio.PoolScopeNormal), 0)
				}
				return original(send, index)
			})
		})
		if len(brakedSent) != 3 || len(offSent) != 19 {
			t.Fatalf("刹车应减少发送：开 %d 次（期望 3），关 %d 次（期望 19）", len(brakedSent), len(offSent))
		}
		want := egressSnapshot{}
		for _, kind := range brakedSent {
			switch kind {
			case overloadReplySuccess:
				want.success++
			case overloadReplyBare:
				want.bare++
			default:
				want.other++
			}
		}
		got := braked[len(braked)-1]
		if got.success != want.success || got.bare != want.bare || got.other != want.other {
			t.Fatalf("出口观测 {%s}，期望与实际发送同类同数 {%s}", got, want)
		}
	})
}
