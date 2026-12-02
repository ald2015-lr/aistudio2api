package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestStreamReadErrorAccountRules 帧间读错误不再被改写成 EOF 之后（aistudio stickyReadError），首事件前（重新生成用完）是否换号与请求状态按原错误判断：
// 改前帧间的这些错误都是 io.EOF（第一行，不换号、记失败）；改后只有错误链带 DeadlineExceeded 的（浏览器 60 秒没有回应，或页面读流报错、
// 取数出错时取消命令也超时）换号，与它落在帧内或首块前时相同。Worker 已被标为失败（浏览器卡死、BiDi 断开）时，改前改后都另按本地 Worker 失败换号（localWorkerFailure）
func TestStreamReadErrorAccountRules(t *testing.T) {
	for _, test := range []struct {
		name      string
		cause     error
		retryable bool
		state     string
	}{
		{name: "改前：帧间一律 EOF", cause: io.EOF, state: "failed"},
		{name: "页面读流报错", cause: errors.New("TypeError: NetworkError when attempting to fetch resource."), state: "failed"},
		{name: "BiDi 连接断开", cause: fmt.Errorf("BiDi 连接已断开: %w", io.ErrUnexpectedEOF), state: "failed"},
		{name: "浏览器 60 秒没有回应", cause: fmt.Errorf("BiDi script.evaluate 等待回复超时: %w", context.DeadlineExceeded), retryable: true, state: "failed"},
		// 页面读流报错时取消命令也超时（errors.Join 合并）：错误链上同样带 DeadlineExceeded，与 60 秒没有回应相同
		{name: "页面读流报错（取消命令也超时）", cause: errors.Join(errors.New("TypeError: NetworkError when attempting to fetch resource."),
			fmt.Errorf("BiDi script.evaluate 等待回复超时: %w", context.DeadlineExceeded)), retryable: true, state: "failed"},
		{name: "读正文时请求已取消", cause: context.Canceled, state: "cancelled"},
		// Interaction 的事件列表、Build 的响应列表原先在两个元素之间只写“…没有正常结束”、不带原错误（下面单独核对），现在与
		// GenerateContent 一样带原错误：各方法的结果相同（Interaction 没有同账号重新生成，首字前直接按这里换号）
	} {
		for _, method := range []string{"GenerateContent", "CreateInteractionStream", "ProxyStreamedCall"} {
			err := &aistudio.ProtocolEvidenceError{Method: method, Path: "$[0]", Detail: test.cause.Error(), Err: test.cause}
			if got := retryableGenerateAccountError(context.Background(), err); got != test.retryable {
				t.Fatalf("%s %s：换号 = %v，期望 %v", method, test.name, got, test.retryable)
			}
			if state := finalRequestState(err); state != test.state {
				t.Fatalf("%s %s：请求状态 = %s，期望 %s", method, test.name, state, test.state)
			}
		}
	}
	// 改前：Interaction 与 Build 两个元素之间的读流错误不带原错误，一律不换号、记失败
	for _, err := range []error{
		&aistudio.ProtocolEvidenceError{Method: "CreateInteractionStream", Path: "$[0]", Detail: "事件列表没有正常结束"},
		&aistudio.ProtocolEvidenceError{Method: "ProxyStreamedCall", Path: "$[0]", Detail: "响应列表没有正常结束"},
	} {
		if retryableGenerateAccountError(context.Background(), err) || finalRequestState(err) != "failed" {
			t.Fatalf("%v：改前应不换号、记失败", err)
		}
	}
	// 请求本身已结束时（本服务的期限或取消）不按 DeadlineExceeded 换号，与原来相同
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	stalled := &aistudio.ProtocolEvidenceError{Err: fmt.Errorf("BiDi script.evaluate 等待回复超时: %w", context.DeadlineExceeded)}
	if retryableGenerateAccountError(ended, stalled) {
		t.Fatal("请求已结束时不应换号")
	}
}
