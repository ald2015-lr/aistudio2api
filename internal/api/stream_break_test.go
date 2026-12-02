package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestStreamReadErrorPublicMapping 帧间读错误不再被改写成 EOF 之后（aistudio stickyReadError），协议证据错误的错误链上是原错误：
// 逐类核对对外状态码与官方文案。改前帧间的这些错误都是 io.EOF（第一行）；改后只有错误链带 DeadlineExceeded 的（浏览器 60 秒没有回应，
// 或页面读流报错、取数出错时取消命令也超时）从 500 变为 504，其余不变
func TestStreamReadErrorPublicMapping(t *testing.T) {
	for _, test := range []struct {
		name   string
		cause  error
		status int
		rpc    string
	}{
		{name: "改前：帧间一律 EOF", cause: io.EOF, status: http.StatusInternalServerError, rpc: "INTERNAL"},
		{name: "页面读流报错", cause: errors.New("TypeError: NetworkError when attempting to fetch resource."), status: http.StatusInternalServerError, rpc: "INTERNAL"},
		{name: "页面读流报错（与取消命令的结果合并）", cause: errors.Join(errors.New("TypeError: network error"), nil), status: http.StatusInternalServerError, rpc: "INTERNAL"},
		{name: "BiDi 连接断开", cause: fmt.Errorf("BiDi 连接已断开: %w", io.ErrUnexpectedEOF), status: http.StatusInternalServerError, rpc: "INTERNAL"},
		{name: "浏览器 60 秒没有回应", cause: errors.Join(fmt.Errorf("BiDi script.evaluate 等待回复超时: %w", context.DeadlineExceeded), context.DeadlineExceeded),
			status: http.StatusGatewayTimeout, rpc: "DEADLINE_EXCEEDED"},
		// 页面读流报错、取数出错时 camoufoxnative 用 errors.Join 合并取消命令的结果，浏览器卡顿时取消命令（2 秒）也会超时：
		// 错误链上同样带 DeadlineExceeded，与 60 秒没有回应一样为 504（与它落在帧内时相同）
		{name: "页面读流报错（取消命令也超时）", cause: errors.Join(errors.New("TypeError: NetworkError when attempting to fetch resource."),
			fmt.Errorf("BiDi script.evaluate 等待回复超时: %w", context.DeadlineExceeded)), status: http.StatusGatewayTimeout, rpc: "DEADLINE_EXCEEDED"},
		{name: "本服务取消（读正文时请求已结束）", cause: context.Canceled, status: http.StatusServiceUnavailable, rpc: "UNAVAILABLE"},
		// Interaction 的事件列表、Build 的响应列表原先在两个元素之间只写“…没有正常结束”、不带原错误（下面单独核对），现在与
		// GenerateContent 一样带原错误：各方法的对外结果相同
	} {
		for _, method := range []string{"GenerateContent", "CreateInteractionStream", "ProxyStreamedCall"} {
			err := &aistudio.ProtocolEvidenceError{Method: method, Path: "$[0]", Detail: test.cause.Error(), Err: test.cause}
			public := publicErrorFor(err, "test-model")
			if public.Status != test.status || public.RPC != test.rpc || statusFromError(err) != statusFromPublic(test.status) {
				t.Fatalf("%s %s：对外 %d %s（statusFromError %d），期望 %d %s", method, test.name, public.Status, public.RPC, statusFromError(err),
					test.status, test.rpc)
			}
			if strings.Contains(public.Message, "TypeError") || strings.Contains(public.Message, "BiDi") {
				t.Fatalf("%s %s：对外文案不应带原错误：%q", method, test.name, public.Message)
			}
		}
	}
	// 改前：Interaction 与 Build 两个元素之间的读流错误不带原错误，一律 500
	for _, err := range []error{
		&aistudio.ProtocolEvidenceError{Method: "CreateInteractionStream", Path: "$[0]", Detail: "事件列表没有正常结束"},
		&aistudio.ProtocolEvidenceError{Method: "ProxyStreamedCall", Path: "$[0]", Detail: "响应列表没有正常结束"},
	} {
		if public := publicErrorFor(err, "test-model"); public.Status != http.StatusInternalServerError || public.RPC != "INTERNAL" ||
			statusFromError(err) != http.StatusBadGateway {
			t.Fatalf("%v：对外 %d %s，期望 500 INTERNAL", err, public.Status, public.RPC)
		}
	}
}

// statusFromPublic 为 statusFromError 在这几类错误上的结果：500 类按 502 交给 statusPublicError 换成 500
func statusFromPublic(status int) int {
	if status == http.StatusInternalServerError {
		return http.StatusBadGateway
	}
	return status
}

// breakBody 按块交出数据，数据用完后报一次 failure、之后一直 io.EOF（浏览器通道响应体的读语义）
type breakBody struct {
	chunks  []string
	failure error
	failed  bool
	buffer  []byte
}

func (body *breakBody) Read(target []byte) (int, error) {
	for len(body.buffer) == 0 {
		if len(body.chunks) == 0 {
			if body.failure != nil && !body.failed {
				body.failed = true
				return 0, body.failure
			}
			return 0, io.EOF
		}
		body.buffer, body.chunks = []byte(body.chunks[0]), body.chunks[1:]
	}
	count := copy(target, body.buffer)
	body.buffer = body.buffer[count:]
	return count, nil
}

// breakUpstreamService 与 rawUpstreamService 相同，响应按块交出、最后以 failure 结束（回答已经完整之后读流中断）
type breakUpstreamService struct {
	modelListService
	chunks  []string
	failure error
}

func (service *breakUpstreamService) Generate(ctx context.Context, _ aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	events := make(chan aistudio.Event, 64)
	go func() {
		defer close(events)
		send := func(event aistudio.Event) error {
			select {
			case events <- event:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		decoder := aistudio.NewFrameDecoder()
		body := &breakBody{chunks: append([]string(nil), service.chunks...), failure: service.failure}
		err := aistudio.DecodeGenerateStream(body, decoder, send)
		if err == nil {
			err = decoder.End()
		}
		if err != nil {
			_ = send(aistudio.Event{Kind: aistudio.EventError, Err: err})
		}
	}()
	return events, nil
}

// breakVolatile 匹配每次响应都会变的字段（响应 ID、时间戳），对照前换成固定值
var breakVolatile = regexp.MustCompile(`("(?:id|created|created_at|responseId)"\s*:\s*)("[^"]*"|\d+)|(chatcmpl|resp|msg)[-_][A-Za-z0-9]+`)

func breakNormalize(body string) string {
	return breakVolatile.ReplaceAllString(body, "$1<v>")
}

// TestCompletedBreakResponseMatchesNormal 回答已经完整之后读流中断（完成帧之后两帧之间读出 TypeError、根数组结束之后读出 BiDi 断开）：
// 客户端收到的响应（OpenAI、Gemini、Anthropic，流式与非流式）与同一段流正常结束时逐字节相同（去掉响应 ID 与时间戳）
func TestCompletedBreakResponseMatchesNormal(t *testing.T) {
	text := `[[[[[[null,"Hello"]],"model"]]]]`
	finish := `[[[null,1]],null,[10,5,15]]`
	normal := "[[" + text + "," + finish + "]]"
	breaks := []breakUpstreamService{
		{chunks: []string{"[[" + text, "," + finish}, failure: errors.New("TypeError: NetworkError when attempting to fetch resource.")},
		{chunks: []string{"[[" + text + "," + finish}},
		{chunks: []string{normal}, failure: fmt.Errorf("BiDi 连接已断开: %w", io.ErrUnexpectedEOF)},
	}
	for _, request := range []struct{ path, body string }{
		{path: "/v1/chat/completions", body: `{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`},
		{path: "/v1/chat/completions", body: `{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{path: "/v1beta/models/test-model:generateContent", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
		{path: "/v1beta/models/test-model:streamGenerateContent?alt=sse", body: `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
		{path: "/v1/messages", body: `{"model":"test-model","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`},
		{path: "/v1/messages", body: `{"model":"test-model","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`},
	} {
		want := postJSON(t, NewHandler(&rawUpstreamService{body: normal}, Config{APIKey: "sk-test"}), request.path, request.body, nil)
		if want.Code != http.StatusOK || !strings.Contains(want.Body.String(), "Hello") {
			t.Fatalf("%s 正常结束：%d %s", request.path, want.Code, want.Body.String())
		}
		for index := range breaks {
			got := postJSON(t, NewHandler(&breaks[index], Config{APIKey: "sk-test"}), request.path, request.body, nil)
			if got.Code != want.Code || breakNormalize(got.Body.String()) != breakNormalize(want.Body.String()) {
				t.Fatalf("%s 第 %d 种读流中断：%d\n%s\n期望与正常结束相同：%d\n%s", request.path, index, got.Code, got.Body.String(), want.Code, want.Body.String())
			}
		}
	}
}
