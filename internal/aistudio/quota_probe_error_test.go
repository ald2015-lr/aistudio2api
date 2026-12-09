package aistudio

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestPrimaryQuotaErrorProbePause 额度试探暂停中（QuotaFailProbePause）的文案：首段“额度不足：”，写明号池、模型与“额度试探暂停中”，
// 不含“换号重试已达上限”与“主用模型”；上游原文只在冒号之后；对外仍是 429、rate_limit_exceeded 与 Until 作为 Retry-After。
// 原有 Kind 的取值不变
func TestPrimaryQuotaErrorProbePause(t *testing.T) {
	if QuotaFailUltraPrimary != 0 || QuotaFailSwitchLimit != 1 || QuotaFailEgress != 2 || QuotaFailProbePause != 3 {
		t.Fatal("原有 Kind 的取值不能变，新的 Kind 为 3")
	}
	if QuotaReasonProbePaused != "额度试探暂停中" {
		t.Fatalf("原因 = %q", QuotaReasonProbePaused)
	}
	until := time.Date(2026, 12, 9, 8, 2, 0, 0, time.UTC)
	cause := &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8, Message: "You exceeded your current quota"}
	quota := &PrimaryQuotaError{
		ModelID: "test-model", Pool: PoolScopeUltra, Reason: QuotaReasonProbePaused, QuotaHits: 2, RateHits: 1, Accounts: 3,
		Elapsed: 1500 * time.Millisecond, Until: until, Cause: cause, Kind: QuotaFailProbePause,
	}
	want := fmt.Sprintf("额度不足：Ultra 号池的模型 test-model 额度试探暂停中（冷启动的账号接连每日额度用完），不再冷启动、立即返回（额度失败 2 次，"+
		"限流失败 1 次，尝试账号 3 个，总耗时 1.5s，建议重试时间 %s）：%s", until.Local().Format(time.RFC3339), cause.Error())
	if got := quota.Error(); got != want {
		t.Fatalf("文案 = %q\n期望 %q", got, want)
	}
	bare := &PrimaryQuotaError{ModelID: "test-model", Reason: QuotaReasonProbePaused, Kind: QuotaFailProbePause}
	if got := bare.Error(); got != "额度不足：模型 test-model 额度试探暂停中（冷启动的账号接连每日额度用完），不再冷启动、立即返回（额度失败 0 次，限流失败 0 次）" {
		t.Fatalf("不限号池、没有计数与时间的文案 = %q", got)
	}
	for _, text := range []string{quota.Error(), bare.Error()} {
		if !strings.HasPrefix(text, "额度不足：") || strings.Contains(text, "换号重试已达上限") || strings.Contains(text, "主用模型") {
			t.Fatalf("文案 %q 应以“额度不足：”开头，不含换号上限与主用模型的字样", text)
		}
	}
	if !quota.RetryAt().Equal(until) || quota.HTTPStatus() != http.StatusTooManyRequests || quota.ErrorCode() != "rate_limit_exceeded" {
		t.Fatalf("RetryAt=%s HTTPStatus=%d ErrorCode=%q", quota.RetryAt(), quota.HTTPStatus(), quota.ErrorCode())
	}
	var rpcError *RPCError
	if errors.As(quota, &rpcError) {
		t.Fatal("额度不足错误不应展开成上游 RPCError")
	}
}
