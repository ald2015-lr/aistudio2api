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

// svgHistoryUpstream 在 driveCountUpstream 之上记下每次生成调用收到的历史（交给 Drive 上传整理之后、编码之前）
type svgHistoryUpstream struct {
	*driveCountUpstream
	contentsMu sync.Mutex
	contents   [][]aistudio.Content
}

func (upstream *svgHistoryUpstream) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	upstream.contentsMu.Lock()
	upstream.contents = append(upstream.contents, request.Contents)
	upstream.contentsMu.Unlock()
	return upstream.driveCountUpstream.Generate(ctx, request)
}

// TestSVGHistoryNotUploaded 经公开 API 在 Playground 上生成：Gemini 原生（model 轮 inlineData）与 OpenAI Chat（assistant 的 image_url）
// 模型历史里的 SVG 改成 ```svg 源码文字发送，不交给 Drive 上传（原先解析时按 text/plain 内联，每次尝试先上传 Drive）；PNG 预览与用户消息里的
// 附件照常上传；每个请求的请求日志一行 INFO，不写去掉媒体的 WARN，不带 SVG 内容与凭据
func TestSVGHistoryNotUploaded(t *testing.T) {
	const account = "svg-history@example.com"
	upstream := &svgHistoryUpstream{driveCountUpstream: &driveCountUpstream{bareRateUpstream: &bareRateUpstream{limited: map[string]bool{}}}}
	service, _ := runningGenerateService(t, upstream, context.Background(), time.Minute, account)
	service.replaceModelSnapshot([]aistudio.Model{{
		ID: testRuntimeModel, Name: testRuntimeModel, Methods: []string{"generateContent", "countTokens"}, Capabilities: map[string]bool{"chat_model": true},
	}})
	admin := &accessLogCapture{}
	handler := api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin})
	png := append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0x21}, 64)...)
	const svg = `<svg width="4" height="4"><rect width="4" height="4" fill="#33aa77"/></svg>`
	b64 := base64.StdEncoding.EncodeToString
	inline := func(mimeType string, data []byte) string {
		return fmt.Sprintf(`{"inlineData":{"mimeType":%q,"data":%q}}`, mimeType, b64(data))
	}
	gemini := `{"contents":[` +
		`{"role":"user","parts":[{"text":"照这个画"},` + inline("image/png", png) + `]},` +
		`{"role":"model","parts":[{"text":"好了"},` + inline("image/svg+xml", []byte(svg)) + `,` + inline("image/png", png) + `]},` +
		`{"role":"user","parts":[{"text":"继续"}]}]}`
	chat := fmt.Sprintf(`{"model":%q,"messages":[`+
		`{"role":"user","content":[{"type":"text","text":"照这个画"},{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]},`+
		`{"role":"assistant","content":[{"type":"text","text":"好了"},{"type":"image_url","image_url":{"url":"data:image/svg+xml;base64,%s"}},`+
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]},`+
		`{"role":"user","content":"继续"}]}`, testRuntimeModel, b64(png), b64([]byte(svg)), b64(png))
	for index, entry := range []struct{ name, path, body string }{
		{"Gemini 原生", "/v1beta/models/" + testRuntimeModel + ":generateContent", gemini},
		{"OpenAI Chat", "/v1/chat/completions", chat},
	} {
		upstream.uploadMu.Lock()
		upstream.uploaded = nil
		upstream.uploadMu.Unlock()
		recorder, _ := postFallbackTo(t, handler, admin, entry.path, entry.body)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s：状态 %d：%s", entry.name, recorder.Code, recorder.Body.String())
		}
		upstream.uploadMu.Lock()
		uploaded := slices.Clone(upstream.uploaded)
		upstream.uploadMu.Unlock()
		if !slices.Equal(uploaded, []string{"user:image/png", "assistant:image/png"}) {
			t.Fatalf("%s 交给 Drive 上传的附件 = %v，期望模型历史里的 SVG 不再上传", entry.name, uploaded)
		}
		upstream.contentsMu.Lock()
		calls := slices.Clone(upstream.contents)
		upstream.contentsMu.Unlock()
		if len(calls) != index+1 {
			t.Fatalf("%s 上游生成调用 %d 次，期望累计 %d 次", entry.name, len(calls), index+1)
		}
		var sent []string
		for _, content := range calls[index] {
			if content.Role != aistudio.RoleAssistant {
				continue
			}
			for _, part := range content.Parts {
				switch {
				case part.InlineData != nil:
					sent = append(sent, "inline:"+part.InlineData.MIME)
				case part.Text != "":
					sent = append(sent, "text:"+part.Text)
				}
			}
		}
		if want := []string{"text:好了", "text:```svg\n" + svg + "\n```", "inline:image/png"}; !slices.Equal(sent, want) {
			t.Fatalf("%s 发给上游的模型历史 = %q，期望 %q", entry.name, sent, want)
		}
	}
	var infos, warns []api.AdminLog
	service.requests.mu.Lock()
	for _, log := range service.requests.logs {
		switch {
		case strings.Contains(log.Message, "SVG 改为源码文字"):
			infos = append(infos, log)
		case strings.Contains(log.Message, "上游不接受的内联媒体"):
			warns = append(warns, log)
		}
	}
	service.requests.mu.Unlock()
	if len(infos) != 2 || len(warns) != 0 {
		t.Fatalf("请求日志 INFO = %+v、WARN = %+v，期望每个请求一行 INFO、没有 WARN", infos, warns)
	}
	for _, log := range infos {
		if log.Level != "INFO" || log.Event != "request.progress" || log.Message != "模型历史里有 1 个 SVG 改为源码文字发送" {
			t.Fatalf("请求日志 = %+v", log)
		}
	}
}
