package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// driveCountUpstream 记下 Playground 交给 UploadInlineMediaToLease 的内联附件（角色:MIME），附件原样返回（像账号没有 Drive 授权时改为
// 内联发送）；生成照 bareRateUpstream 正常返回
type driveCountUpstream struct {
	*bareRateUpstream
	uploadMu sync.Mutex
	uploaded []string
}

func (upstream *driveCountUpstream) UploadInlineMediaToLease(
	_ context.Context, _ *aistudio.AccountLease, contents []aistudio.Content, temporary *aistudio.TemporaryFileCopies,
) ([]aistudio.Content, *aistudio.TemporaryFileCopies, error) {
	upstream.uploadMu.Lock()
	defer upstream.uploadMu.Unlock()
	for _, content := range contents {
		for _, part := range content.Parts {
			if part.InlineData != nil {
				upstream.uploaded = append(upstream.uploaded, string(content.Role)+":"+part.InlineData.MIME)
			}
		}
	}
	return contents, temporary, nil
}

// TestModelHistoryMediaNotUploaded 经公开 API（Gemini 原生入口）在 Playground 上生成：模型历史里上游不接受的 AVIF 不再交给 Drive 上传，
// 标错类型的 PNG 按 image/png 上传，用户消息的附件照常；请求日志只有一行 WARN，写个数与类型，不写媒体内容与凭据
func TestModelHistoryMediaNotUploaded(t *testing.T) {
	const account = "media-filter@example.com"
	upstream := &driveCountUpstream{bareRateUpstream: &bareRateUpstream{limited: map[string]bool{}}}
	service, _ := runningGenerateService(t, upstream, context.Background(), time.Minute, account)
	service.replaceModelSnapshot([]aistudio.Model{{
		ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true},
	}})
	admin := &accessLogCapture{}
	handler := api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin})
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0x21}, 64)...)
	avif := append([]byte("\x00\x00\x00\x1cftypavif\x00\x00\x00\x00avifmif1"), bytes.Repeat([]byte{0x36}, 64)...)
	inline := func(mimeType string, data []byte) string {
		return fmt.Sprintf(`{"inlineData":{"mimeType":%q,"data":%q}}`, mimeType, base64.StdEncoding.EncodeToString(data))
	}
	body := `{"contents":[` +
		`{"role":"user","parts":[{"text":"看图"},` + inline("image/png", png) + `]},` +
		`{"role":"model","parts":[{"text":"好"},` + inline("image/avif", avif) + `,` + inline("application/octet-stream", png) + `]},` +
		`{"role":"user","parts":[{"text":"继续"}]}]}`
	recorder, _ := postFallbackTo(t, handler, admin, "/v1beta/models/"+testRuntimeModel+":generateContent", body)
	if recorder.Code != http.StatusOK {
		t.Fatalf("状态 %d：%s", recorder.Code, recorder.Body.String())
	}
	upstream.uploadMu.Lock()
	uploaded := slices.Clone(upstream.uploaded)
	upstream.uploadMu.Unlock()
	if !slices.Equal(uploaded, []string{"user:image/png", "assistant:image/png"}) {
		t.Fatalf("交给 Drive 上传的附件 = %v，期望 AVIF 不再上传", uploaded)
	}
	if calls := upstream.called(); len(calls) != 1 {
		t.Fatalf("上游生成调用 = %v，期望一次", calls)
	}
	var notes []api.AdminLog
	service.requests.mu.Lock()
	for _, entry := range service.requests.logs {
		if strings.Contains(entry.Message, "上游不接受的内联媒体") {
			notes = append(notes, entry)
		}
	}
	service.requests.mu.Unlock()
	if len(notes) != 1 || notes[0].Level != "WARN" || notes[0].Event != "request.progress" ||
		!strings.Contains(notes[0].Message, "模型历史里有 1 个上游不接受的内联媒体") || !strings.Contains(notes[0].Message, "类型=image/avif 1") {
		t.Fatalf("请求日志 = %+v，期望一行 WARN 写个数与类型", notes)
	}
	if message := notes[0].Message; strings.Contains(message, base64.StdEncoding.EncodeToString(avif)) || strings.Contains(message, "sk-test") ||
		strings.Contains(message, account) {
		t.Fatalf("WARN 不应带媒体内容、凭据或账户：%q", message)
	}
}
