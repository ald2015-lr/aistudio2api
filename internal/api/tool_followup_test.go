package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 请求标志 tool_followup（aistudio.FollowUpRequest）经五种协议入口的测试：生成服务收到的历史已由协议层整理过，标志在它上面算（对不上调用的结果在整理之前先认）

// followUpPNG 为工具结果里带的图片（只有 PNG 文件头）
const followUpPNG = "iVBORw0KGgo="

// followUpEntry 为一种入口的写法：各函数返回一条或几条消息（JSON，几条之间以逗号分隔），body 把它们拼成请求体
type followUpEntry struct {
	name, path string
	body       func(model string, messages []string) string
	user       func(text string) string
	assistant  func(text string) string
	call       func(ids ...string) string
	result     func(id string) string
	image      func(id string) string
	// system 为末尾的系统消息；Interactions 的 input 里没有系统消息，为 nil
	system func(text string) string
	// resultText 为一个结果、后面紧接着用户文字：Anthropic 与 Gemini 写在同一条消息里，其他入口写成两条
	resultText func(id, text string) string
	// orphanRefused 为真时，结果对应不上调用在入口就返回 400（Interactions）
	orphanRefused bool
	// previous 为续接上一次响应的字段名，没有这种写法的入口为空
	previous string
}

// followUpCase 为一种对话形态：want 为应带的标志（只看 tool_followup、tool_history）
type followUpCase struct {
	name     string
	model    string
	messages []string
	want     string
	// orphan 为真时有一个结果没有对应的调用
	orphan bool
	// media 为真时最后一条应是从结果里取出的图片，不是函数结果
	media bool
}

// followUpEntries 返回五种入口的写法
func followUpEntries() []followUpEntry {
	list := func(format string, ids []string) string {
		items := make([]string, len(ids))
		for index, id := range ids {
			items[index] = fmt.Sprintf(format, id)
		}
		return strings.Join(items, ",")
	}
	chat := followUpEntry{
		name: "Chat", path: "/v1/chat/completions",
		body: func(model string, messages []string) string {
			return fmt.Sprintf(`{"model":%q,"messages":[%s]}`, model, strings.Join(messages, ","))
		},
		user:      func(text string) string { return fmt.Sprintf(`{"role":"user","content":%q}`, text) },
		assistant: func(text string) string { return fmt.Sprintf(`{"role":"assistant","content":%q}`, text) },
		system:    func(text string) string { return fmt.Sprintf(`{"role":"system","content":%q}`, text) },
		call: func(ids ...string) string {
			return `{"role":"assistant","content":null,"tool_calls":[` +
				list(`{"id":%q,"type":"function","function":{"name":"lookup","arguments":"{}"}}`, ids) + `]}`
		},
		result: func(id string) string { return fmt.Sprintf(`{"role":"tool","tool_call_id":%q,"content":"ok"}`, id) },
		image: func(id string) string {
			return fmt.Sprintf(`{"role":"tool","tool_call_id":%q,"content":[{"type":"text","text":"shot"},`+
				`{"type":"image_url","image_url":{"url":"data:image/png;base64,%s"}}]}`, id, followUpPNG)
		},
	}
	chat.resultText = func(id, text string) string { return chat.result(id) + "," + chat.user(text) }
	responses := followUpEntry{
		name: "Responses", path: "/v1/responses", previous: "previous_response_id",
		body: func(model string, messages []string) string {
			return fmt.Sprintf(`{"model":%q,"input":[%s]}`, model, strings.Join(messages, ","))
		},
		user: func(text string) string { return fmt.Sprintf(`{"type":"message","role":"user","content":%q}`, text) },
		assistant: func(text string) string {
			return fmt.Sprintf(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}`, text)
		},
		system: func(text string) string {
			return fmt.Sprintf(`{"type":"message","role":"developer","content":%q}`, text)
		},
		call: func(ids ...string) string {
			return list(`{"type":"function_call","call_id":%q,"name":"lookup","arguments":"{}"}`, ids)
		},
		result: func(id string) string {
			return fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":"ok"}`, id)
		},
		image: func(id string) string {
			return fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":[{"type":"input_image","image_url":"data:image/png;base64,%s"}]}`,
				id, followUpPNG)
		},
	}
	responses.resultText = func(id, text string) string { return responses.result(id) + "," + responses.user(text) }
	anthropic := followUpEntry{
		name: "Anthropic", path: "/v1/messages",
		body: func(model string, messages []string) string {
			return fmt.Sprintf(`{"model":%q,"max_tokens":100,"messages":[%s]}`, model, strings.Join(messages, ","))
		},
		user:      func(text string) string { return fmt.Sprintf(`{"role":"user","content":%q}`, text) },
		assistant: func(text string) string { return fmt.Sprintf(`{"role":"assistant","content":%q}`, text) },
		system:    func(text string) string { return fmt.Sprintf(`{"role":"system","content":%q}`, text) },
		call: func(ids ...string) string {
			return `{"role":"assistant","content":[` + list(`{"type":"tool_use","id":%q,"name":"lookup","input":{}}`, ids) + `]}`
		},
		result: func(id string) string {
			return fmt.Sprintf(`{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"ok"}]}`, id)
		},
		image: func(id string) string {
			return fmt.Sprintf(`{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":[`+
				`{"type":"image","source":{"type":"base64","media_type":"image/png","data":%q}}]}]}`, id, followUpPNG)
		},
		resultText: func(id, text string) string {
			return fmt.Sprintf(`{"role":"user","content":[{"type":"tool_result","tool_use_id":%q,"content":"ok"},{"type":"text","text":%q}]}`, id, text)
		},
	}
	gemini := followUpEntry{
		name: "Gemini", path: "/v1beta/models/%s:generateContent",
		body: func(_ string, messages []string) string {
			return fmt.Sprintf(`{"contents":[%s]}`, strings.Join(messages, ","))
		},
		user:      func(text string) string { return fmt.Sprintf(`{"role":"user","parts":[{"text":%q}]}`, text) },
		assistant: func(text string) string { return fmt.Sprintf(`{"role":"model","parts":[{"text":%q}]}`, text) },
		system:    func(text string) string { return fmt.Sprintf(`{"role":"system","parts":[{"text":%q}]}`, text) },
		call: func(ids ...string) string {
			return `{"role":"model","parts":[` + list(`{"functionCall":{"id":%q,"name":"lookup","args":{}}}`, ids) + `]}`
		},
		result: func(id string) string {
			return fmt.Sprintf(`{"role":"user","parts":[{"functionResponse":{"id":%q,"name":"lookup","response":{"ok":1}}}]}`, id)
		},
		image: func(id string) string {
			return fmt.Sprintf(`{"role":"user","parts":[{"functionResponse":{"id":%q,"name":"lookup","response":{"result":[`+
				`{"type":"image","data":%q,"mimeType":"image/png"}]}}}]}`, id, followUpPNG)
		},
		resultText: func(id, text string) string {
			return fmt.Sprintf(`{"role":"user","parts":[{"functionResponse":{"id":%q,"name":"lookup","response":{"ok":1}}},{"text":%q}]}`, id, text)
		},
	}
	interactions := followUpEntry{
		name: "Interactions", path: "/v1beta/interactions", previous: "previous_interaction_id", orphanRefused: true,
		body: func(model string, messages []string) string {
			return fmt.Sprintf(`{"model":%q,"input":[%s]}`, model, strings.Join(messages, ","))
		},
		user: func(text string) string {
			return fmt.Sprintf(`{"type":"user_input","content":[{"type":"text","text":%q}]}`, text)
		},
		assistant: func(text string) string {
			return fmt.Sprintf(`{"type":"model_output","content":[{"type":"text","text":%q}]}`, text)
		},
		call: func(ids ...string) string {
			return list(`{"type":"function_call","id":%q,"name":"lookup","arguments":{}}`, ids)
		},
		result: func(id string) string {
			return fmt.Sprintf(`{"type":"function_result","call_id":%q,"result":{"ok":1}}`, id)
		},
		image: func(id string) string {
			return fmt.Sprintf(`{"type":"function_result","call_id":%q,"result":[{"type":"image","data":%q,"mime_type":"image/png"}]}`, id, followUpPNG)
		},
	}
	interactions.resultText = func(id, text string) string { return interactions.result(id) + "," + interactions.user(text) }
	return []followUpEntry{gemini, chat, responses, anthropic, interactions}
}

// followUpFlags 经入口发一个请求，返回 HTTP 状态、生成服务收到的请求与它的标志里与工具历史有关的部分
func followUpFlags(t *testing.T, entry followUpEntry, model string, messages ...string) (int, aistudio.GenerateRequest, string) {
	t.Helper()
	service := &sequenceService{replies: [][]aistudio.Event{{{Kind: aistudio.EventText, Text: "ok"}, {Kind: aistudio.EventFinish, FinishReason: "stop"}}}}
	path := entry.path
	if strings.Contains(path, "%s") {
		path = fmt.Sprintf(path, model)
	}
	recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), path, entry.body(model, messages), nil)
	if recorder.Code != http.StatusOK {
		return recorder.Code, aistudio.GenerateRequest{}, ""
	}
	request := service.request(t, 0)
	return recorder.Code, request, followUpHistoryFlags(request)
}

// followUpHistoryFlags 返回请求标志里的 tool_followup、tool_history（按标志的顺序，逗号分隔）
func followUpHistoryFlags(request aistudio.GenerateRequest) string {
	flags := slices.DeleteFunc(aistudio.RequestFlags(request, aistudio.RequestFlagOptions{}), func(flag string) bool {
		return !strings.HasPrefix(flag, "tool_")
	})
	return strings.Join(flags, ",")
}

// TestToolFollowUpProtocols 五种入口的工具续调都带 tool_followup：只有结果、连续第二轮、结果里带图片（图片移到结果之后的用户消息里）、末尾另有系统消息、
// 结果之后又有用户文字、更早一轮的调用被裁掉、并行调用里只有一个结果对不上、最后这组结果的调用整条被裁掉（结果改写成文字，按整理之前认出的算，
// 不带 tool_history；Interactions 入口直接返回 400）、用文字协议调工具的客户端（Cline 一类，同样不带 tool_history）。不带的：普通提问、
// 模型答完之后另问、助手预填充（原样以模型轮发送的模型与末尾补一条用户消息的模型都不算）
func TestToolFollowUpProtocols(t *testing.T) {
	const both, history, followUp = "tool_followup,tool_history", "tool_history", "tool_followup"
	const model, prefillModel = "gemini-3.8-flash", "gemini-3-flash-preview"
	if aistudio.NativePrefillModel(model) || !aistudio.NativePrefillModel(prefillModel) {
		t.Fatal("两个模型应分别为末尾补用户消息与原样以模型轮发送的")
	}
	for _, entry := range followUpEntries() {
		ask := entry.user("q1")
		tests := []followUpCase{
			{name: "普通提问", messages: []string{ask}},
			{name: "结果", messages: []string{ask, entry.call("a"), entry.result("a")}, want: both},
			{name: "连续第二轮", messages: []string{ask, entry.call("a"), entry.result("a"), entry.call("b"), entry.result("b")}, want: both},
			{name: "带图片的结果", messages: []string{ask, entry.call("a"), entry.image("a")}, want: both, media: true},
			{name: "结果之后又有用户文字", messages: []string{ask, entry.call("a"), entry.resultText("a", "继续")}, want: both},
			{name: "模型答完之后另问", messages: []string{ask, entry.call("a"), entry.result("a"), entry.assistant("done"), entry.user("q2")}, want: history},
			{name: "预填充，末尾补用户消息", messages: []string{ask, entry.call("a"), entry.result("a"), entry.assistant("结论是")}, want: history},
			{name: "预填充，原样发送", model: prefillModel, messages: []string{ask, entry.call("a"), entry.result("a"), entry.assistant("结论是")},
				want: history},
			{name: "最后一轮的调用被裁掉", messages: []string{ask, entry.result("x")}, want: followUp, orphan: true},
			{name: "文字协议的工具结果", messages: []string{ask, entry.assistant("<read_file>\n<path>a.go</path>\n</read_file>"),
				entry.user("[read_file for 'a.go'] Result:\npackage a")}, want: followUp},
			{name: "文字协议，模型消息里没有这个工具", messages: []string{ask, entry.assistant("好的"), entry.user("[read_file for 'a.go'] Result:\nx")}},
			{name: "更早一轮的调用被裁掉", messages: []string{ask, entry.result("x"), entry.call("a"), entry.result("a")}, want: both, orphan: true},
			{name: "并行调用里有一个结果对不上", messages: []string{ask, entry.call("a", "b"), entry.result("a"), entry.result("b"), entry.result("x")},
				want: both, orphan: true},
		}
		if entry.system != nil {
			tests = append(tests, followUpCase{
				name: "末尾系统消息", messages: []string{ask, entry.call("a"), entry.result("a"), entry.system("简短回答")}, want: both,
			})
		}
		for _, test := range tests {
			t.Run(entry.name+"/"+test.name, func(t *testing.T) {
				if test.model == "" {
					test.model = model
				}
				status, request, flags := followUpFlags(t, entry, test.model, test.messages...)
				if test.orphan && entry.orphanRefused {
					if status != http.StatusBadRequest {
						t.Fatalf("对不上调用的结果应返回 400，得到 %d", status)
					}
					return
				}
				if status != http.StatusOK {
					t.Fatalf("status=%d", status)
				}
				if flags != test.want {
					t.Fatalf("标志 = %q，期望 %q：%s", flags, test.want, orphanShape(request.Contents))
				}
				last := request.Contents[len(request.Contents)-1]
				if test.media && (last.Role != aistudio.RoleUser || hasFunctionResult(last)) {
					t.Fatalf("图片应移到结果之后的用户消息里：%s", orphanShape(request.Contents))
				}
			})
		}
	}
}

// TestToolFollowUpContinuation 有状态的写法只发结果、调用在上一次响应里（Responses 的 previous_response_id、Interactions 的
// previous_interaction_id）：同样是工具续调；第一次请求、续接之后另问一句的不是
func TestToolFollowUpContinuation(t *testing.T) {
	tested := 0
	for _, entry := range followUpEntries() {
		if entry.previous == "" {
			continue
		}
		tested++
		t.Run(entry.name, func(t *testing.T) {
			finish := aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
			service := &sequenceService{replies: [][]aistudio.Event{
				{toolCallEvent("a", "lookup", `{}`, ""), finish}, {{Kind: aistudio.EventText, Text: "ok"}, finish},
			}}
			handler := NewHandler(service, Config{APIKey: "sk-test"})
			var response struct {
				ID string `json:"id"`
			}
			for index, step := range []struct{ message, want string }{
				{message: entry.user("q1")},
				{message: entry.result("a"), want: "tool_followup,tool_history"},
				{message: entry.user("q2"), want: "tool_history"},
			} {
				body := entry.body("gemini-3.8-flash", []string{step.message})
				if index > 0 {
					body = strings.TrimSuffix(body, "}") + fmt.Sprintf(`,%q:%q}`, entry.previous, response.ID)
				}
				recorder := postJSON(t, handler, entry.path, body, nil)
				response.ID = ""
				if recorder.Code != http.StatusOK || json.Unmarshal(recorder.Body.Bytes(), &response) != nil || response.ID == "" {
					t.Fatalf("第 %d 次请求：status=%d body=%s", index+1, recorder.Code, recorder.Body.String())
				}
				if flags := followUpHistoryFlags(service.request(t, index)); flags != step.want {
					t.Fatalf("第 %d 次请求的标志 = %q，期望 %q", index+1, flags, step.want)
				}
			}
		})
	}
	if tested != 2 {
		t.Fatalf("有状态写法的入口测了 %d 种，期望 2", tested)
	}
}
