package api

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 额度试探（app/quota_probe.go）的两种 429：暂停中（PrimaryQuotaError、QuotaFailProbePause）与等试探结果超限（CapacityBusyError，原因
// “等待额度试探结果”）。对外映射不变：固定的官方文案与重试提示、Retry-After，原因头分别为 upstream_quota 与 local_queue；
// 上游原文（Cause）不进对外消息

// TestQuotaProbePublicErrors 两种 429 的对外状态、文案、原因头与重试秒数
func TestQuotaProbePublicErrors(t *testing.T) {
	paused := &aistudio.PrimaryQuotaError{
		ModelID: "test-model", Pool: aistudio.PoolScopeNormal, Reason: aistudio.QuotaReasonProbePaused, QuotaHits: 3,
		Until: time.Now().Add(90 * time.Second), Cause: exhaustedUpstreamCause(), Kind: aistudio.QuotaFailProbePause,
	}
	waiting := &aistudio.CapacityBusyError{ModelID: "test-model", Reason: "等待额度试探结果", Until: time.Now().Add(5 * time.Second)}
	for _, test := range []struct {
		name   string
		err    error
		reason string
		min    int64
		max    int64
	}{
		// 90 秒的建议重试：向上取整后另加 0 到 3 秒的抖动
		{name: "暂停中", err: paused, reason: LimitReasonUpstreamQuota, min: 90, max: 93},
		{name: "等试探结果", err: waiting, reason: LimitReasonLocalQueue, min: 5, max: 6},
	} {
		public, seconds := publicErrorWithRetry(test.err, "test-model")
		if public.Status != http.StatusTooManyRequests || public.RPC != "RESOURCE_EXHAUSTED" || public.Kind != publicKindRateLimit ||
			!strings.HasPrefix(public.Message, officialExhaustedMessage) {
			t.Fatalf("%s：得到 %+v，期望 429 RESOURCE_EXHAUSTED 与固定文案", test.name, public)
		}
		if seconds < test.min || seconds > test.max || !strings.HasSuffix(public.Message, " Please try again in "+strconv.FormatInt(seconds, 10)+"s.") {
			t.Fatalf("%s：重试秒数 %d 不在 [%d, %d] 或消息 %q 没有重试提示", test.name, seconds, test.min, test.max, public.Message)
		}
		if strings.Contains(public.Message, "You exceeded your current quota") || strings.Contains(public.Message, "额度") {
			t.Fatalf("%s：对外消息不应包含上游原文或内部原因：%q", test.name, public.Message)
		}
		if got := limitReasonFor(test.err); got != test.reason {
			t.Fatalf("%s：原因头 = %q，期望 %q", test.name, got, test.reason)
		}
		if got := statusFromError(test.err); got != http.StatusTooManyRequests {
			t.Fatalf("%s：statusFromError = %d", test.name, got)
		}
		if code := codeFromError(test.err, ""); code != "rate_limit_exceeded" {
			t.Fatalf("%s：codeFromError = %q", test.name, code)
		}
	}
}
