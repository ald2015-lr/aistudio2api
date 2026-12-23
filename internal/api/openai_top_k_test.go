package api

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// TestOpenAITopK Chat 与 Responses 接受顶层的 top_k（OpenAI 没有这个参数），流式与非流式都交给生成服务，0 照样算写了，40.0 照整数算；没写与 null 相同，
// 不是非负整数的值按没写处理、留一行说明，不返回 400（原先一直忽略，有的客户端每个请求都带 -1）。请求的其他内容与没写 top_k 时完全相同，Responses 的
// 响应对象不回显 top_k
func TestOpenAITopK(t *testing.T) {
	for _, entry := range []struct{ name, path, body string }{
		{"chat", "/v1/chat/completions", `"messages":[{"role":"user","content":"hi"}]`},
		{"responses", "/v1/responses", `"input":"hi"`},
	} {
		for _, stream := range []bool{false, true} {
			send := func(field string) (aistudio.GenerateRequest, string) {
				service := &mediaFilterService{}
				body := fmt.Sprintf(`{"model":"test-model","stream":%t,"temperature":0.3,"top_p":0.8,%s%s}`, stream, entry.body, field)
				recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), entry.path, body, nil)
				if recorder.Code != http.StatusOK || service.last == nil {
					t.Fatalf("%s%s：%d %s", entry.name, field, recorder.Code, recorder.Body.String())
				}
				service.last.ID = ""
				return *service.last, recorder.Body.String()
			}
			plain, _ := send("")
			if plain.Config.TopK != nil || plain.Config.TopP == nil {
				t.Fatalf("%s 没写 top_k 时的参数 %+v", entry.name, plain.Config)
			}
			for value, want := range map[string]struct {
				sent any
				note string
			}{
				"null": {}, "0": {sent: 0}, "1": {sent: 1}, "40": {sent: 40}, "40.0": {sent: 40}, "4e1": {sent: 40}, "2147483647": {sent: 2147483647},
				"-1": {note: "-1 不是可用的非负整数"}, "-1.0": {note: "-1 不是可用的非负整数"}, "0.5": {note: "0.5 不是可用的非负整数"},
				"2147483648": {note: "2.147483648e+09 不是可用的非负整数"}, "1e400": {note: "超出范围"},
				`"40"`: {note: "不是数字"}, "true": {note: "不是数字"}, "[40]": {note: "不是数字"}, "{}": {note: "不是数字"},
			} {
				field := `,"top_k":` + value
				got, reply := send(field)
				if (got.Config.TopK == nil) != (want.sent == nil) || want.sent != nil && *got.Config.TopK != want.sent {
					t.Fatalf("%s stream=%t%s：top_k = %v，期望 %v", entry.name, stream, field, got.Config.TopK, want.sent)
				}
				var notes []string
				if want.note != "" {
					notes = []string{"请求里的 top_k " + want.note + "，已忽略，按模型目录的默认值"}
				}
				if !slices.Equal(got.InfoNotes, notes) {
					t.Fatalf("%s%s：说明 %q，期望 %q", entry.name, field, got.InfoNotes, notes)
				}
				if strings.Contains(reply, "top_k") {
					t.Fatalf("%s%s：响应不应带 top_k: %s", entry.name, field, reply)
				}
				got.Config.TopK, got.InfoNotes = nil, nil
				if !reflect.DeepEqual(got, plain) {
					t.Fatalf("%s%s：其他内容应与没写时相同\n得到 %+v\n期望 %+v", entry.name, field, got, plain)
				}
			}
		}
	}
}

// TestTopKWrongTypeElsewhere Anthropic 入口有自己的 top_k，类型写错时照旧返回 400，不交给生成服务
func TestTopKWrongTypeElsewhere(t *testing.T) {
	for value, kind := range map[string]string{`"40"`: "string", `40.0`: "number 40.0"} {
		service := &mediaFilterService{}
		recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), "/v1/messages",
			`{"model":"test-model","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"top_k":`+value+`}`, nil)
		want := "json: cannot unmarshal " + kind + " into Go struct field anthropicRequest.top_k of type int"
		if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), want) || service.last != nil {
			t.Fatalf("top_k=%s：%d %s，期望 %q", value, recorder.Code, recorder.Body.String(), want)
		}
	}
}

// TestOpenAITopKNoteDocumented docs/logging.md 的示例与代码写出的说明一致
func TestOpenAITopKNoteDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	var topK openAITopK
	decodeInto(t, `-1`, &topK)
	if line := "INFO  service  " + topK.notes()[0] + "\n"; !strings.Contains(string(data), line) {
		t.Fatalf("docs/logging.md 没有 %q", line)
	}
}
