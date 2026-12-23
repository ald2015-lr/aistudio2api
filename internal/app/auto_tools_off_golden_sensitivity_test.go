package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// 关闭金样的两项补充检查（docs/auto-tools.md 10.B1，只在新代码里有）：显式设成 off 时与金样逐字节相同；设成 early 时金样确实能区分（敏感性检查）。
// 另有一组 early 与 off 的对照：客户端声明了工具的 long-/full- 请求在 early 下与 off 逐字节相同

// TestAutoToolsOffGoldenExplicitOff 同一组场景先显式 setAutoBuiltinTools("off") 再跑，结果与金样逐字节相同（没有应用过设置与显式 off 等价）
func TestAutoToolsOffGoldenExplicitOff(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", autoToolsOffGoldenFile))
	if err != nil {
		t.Fatal(err)
	}
	got := autoToolsOffGoldenRecords(t, func(service *trackedService) {
		if service.setAutoBuiltinTools("off") {
			t.Error("从没有应用过设置改为 off 不应算变化")
		}
		if service.autoBuiltinToolsSnapshot() != nil {
			t.Error("off 时不应给请求挂自动工具参数")
		}
	})
	if string(got) != string(want) {
		t.Fatalf("显式 off 与金样不同：%s", autoGoldenDiff(want, got))
	}
}

// TestAutoToolsOffGoldenSensitivity 同一组场景在 setAutoBuiltinTools("early") 下运行：“提示‘网络搜索最新新闻’+ 正常”在每个入口上都与金样不同（上游请求体
// 第 7 项带了搜索），“思考 + 10 call:google_search”在 fallback 下每个入口上游都发 2 次（失败兜底），证明金样确实能区分 off；客户端自己声明了工具的写法（Gemini snake_case 工具、OpenAI 旧版 functions）与解码出错在 early 下仍与金样
// 逐字节相同（无论配置如何都不动）
func TestAutoToolsOffGoldenSensitivity(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", autoToolsOffGoldenFile))
	if err != nil {
		t.Fatal(err)
	}
	got := autoToolsOffGoldenRecords(t, func(service *trackedService) {
		service.setAutoBuiltinTools("early")
	})
	var wantRecords, gotRecords map[string]autoGoldenRecord
	if err := json.Unmarshal(want, &wantRecords); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(got, &gotRecords); err != nil {
		t.Fatal(err)
	}
	const search = `[[null,null,null,[null,[[]]]]]`
	for _, entry := range autoGoldenEntries {
		key := "网络搜索最新新闻+正常/" + entry.name
		before, after := wantRecords[key], gotRecords[key]
		if len(before.Upstream) != 1 || len(after.Upstream) != 1 {
			t.Fatalf("%s：上游次数 %d / %d", key, len(before.Upstream), len(after.Upstream))
		}
		if strings.Contains(before.Upstream[0], search) || !strings.Contains(after.Upstream[0], search) || before.Upstream[0] == after.Upstream[0] {
			t.Fatalf("%s：early 下上游请求应带搜索、与金样不同：\n金样 %s\nearly %s", key, before.Upstream[0], after.Upstream[0])
		}
	}
	for _, key := range []string{"Gemini snake_case 工具", "OpenAI 旧版 functions", "Gemini 解码出错"} {
		before, _ := json.Marshal(wantRecords[key])
		after, _ := json.Marshal(gotRecords[key])
		if string(before) != string(after) {
			t.Fatalf("%s：客户端声明了工具（或解码出错）的请求在 early 下应与金样逐字节相同：\n金样 %s\nearly %s", key, before, after)
		}
	}
	// 失败兜底（第 1b 段）：“思考 + 10 call:google_search{…}”在 fallback 下每个入口上游都发 2 次（金样 1 次）：流式入口的提示“搜一下最新新闻”命中 4.8 的
	// 提示词表、扣住思考，非流式一律扣，第 2 次带搜索（第 2 次的上游仍是思考 + 10，搜索已开，照原规则结束）。early 下这个提示命中提前开词表（S5），第一次就
	// 带搜索、思考照常交出，上游 1 次但请求体与金样不同
	for _, test := range autoGoldenCases() {
		if !strings.HasPrefix(test.key, "思考+10搜索调用/") {
			continue
		}
		before := wantRecords[test.key]
		fallback := autoGoldenRun(t, test, func(service *trackedService) { service.setAutoBuiltinTools("fallback") })
		if len(before.Upstream) != 1 || len(fallback.Upstream) != 2 || strings.Contains(fallback.Upstream[0], search) || !strings.Contains(fallback.Upstream[1], search) {
			t.Fatalf("%s：fallback 下应兜底（上游 2 次，第 2 次带搜索），金样 %d 次，fallback %d 次", test.key, len(before.Upstream), len(fallback.Upstream))
		}
		if after := gotRecords[test.key]; len(after.Upstream) != 1 || !strings.Contains(after.Upstream[0], search) {
			t.Fatalf("%s：early 下应第一次就带搜索：%d 次", test.key, len(after.Upstream))
		}
	}
}

// TestAutoToolsDeclaredAskSearchSame 客户端自己声明了工具（Gemini snake_case 工具、OpenAI 旧版 functions、tool_choice=none、Anthropic mcp_servers、-online 加
// tool_choice=none）的 long-/full- 请求，提示要求联网搜索（会写 3.14.3 的“要求联网但没开工具”）：early 下与 off（没有应用过设置）逐字节相同，那一行照写
// （自动工具不会接手这些请求的搜索，docs/auto-tools.md 4.6）。要求结构化输出的请求（条件表第 7 条，不是客户端声明工具）early 下只多一行 L2
// “不提前打开 google_search：结构化输出”，那一行同样照写、其余逐字节相同。对照：没声明工具的 long- 请求在 early 下提前开搜索、不写那一行
func TestAutoToolsDeclaredAskSearchSame(t *testing.T) {
	const prompt = "请联网搜索一下最新新闻"
	model := testRuntimeModel
	streams := []string{}
	for range 4 {
		streams = append(streams, autoGoldenStream(autoGoldenText, `[[[[[[null,"\n[[END]]"]],"model"]]]]`, autoGoldenStop))
	}
	chat := func(model, extra string) string {
		return `{"model":"` + model + `"` + extra + `,"messages":[{"role":"user","content":"` + prompt + `"}]}`
	}
	for _, test := range []struct {
		autoGoldenCase
		// skip 为 early 下按设计多出的一行（L2），比较前从 early 的日志里去掉；为空时要求逐字节相同
		skip string
	}{
		// 协议层悄悄丢掉的写法用 file_search（本服务不支持的工具）：snake_case 的 google_search 现在照 camelCase 映射、真的发送搜索，
		// 不再写“要求联网但没开工具”
		{autoGoldenCase: autoGoldenCase{key: "Gemini long- snake_case 工具", path: "/v1beta/models/long-" + model + ":generateContent",
			body: `{"contents":[{"role":"user","parts":[{"text":"` + prompt + `"}]}],"tools":[{"file_search":{}}]}`}},
		{autoGoldenCase: autoGoldenCase{key: "OpenAI long- 旧版 functions", path: "/v1/chat/completions",
			body: chat("long-"+model, `,"functions":[{"name":"lookup","parameters":{"type":"object"}}]`)}},
		{autoGoldenCase: autoGoldenCase{key: "OpenAI long- tool_choice=none", path: "/v1/chat/completions", body: chat("long-"+model, `,"tool_choice":"none"`)}},
		{autoGoldenCase: autoGoldenCase{key: "Anthropic full- mcp_servers", path: "/v1/messages",
			body: `{"model":"full-` + model + `","max_tokens":8192,"mcp_servers":[{"type":"url","url":"https://example.com/mcp","name":"x"}],"messages":[{"role":"user","content":"` + prompt + `"}]}`}},
		{autoGoldenCase: autoGoldenCase{key: "OpenAI long- -online 加 tool_choice=none", path: "/v1/chat/completions",
			body: chat("long-"+model+"-online", `,"tool_choice":"none"`)}},
		{autoGoldenCase: autoGoldenCase{key: "OpenAI long- 结构化输出", path: "/v1/chat/completions", body: chat("long-"+model, `,"response_format":{"type":"json_object"}`)},
			skip: "自动打开内置工具 | 不提前打开 google_search：结构化输出 | 依据=联网/搜索类词语、时效信息类词语"},
	} {
		t.Run(test.key, func(t *testing.T) {
			test.streams = streams
			before, after := autoGoldenRun(t, test.autoGoldenCase, nil), autoGoldenRun(t, test.autoGoldenCase, autoToolsEarly)
			if !autoAskSearchNoted(before) || !autoAskSearchNoted(after) {
				t.Fatalf("off 与 early 下都应写“要求联网但没开工具”：\noff   %q\nearly %q", before.Logs, after.Logs)
			}
			if test.skip != "" {
				kept := slices.DeleteFunc(slices.Clone(after.Logs), func(line string) bool { return strings.Contains(line, test.skip) })
				if len(kept) != len(after.Logs)-1 {
					t.Fatalf("early 下应正好多一行 %q：%q", test.skip, after.Logs)
				}
				after.Logs = kept
			}
			off, _ := json.Marshal(before)
			got, _ := json.Marshal(after)
			if string(off) != string(got) {
				t.Fatalf("early 下应与 off 逐字节相同：\noff   %s\nearly %s", off, got)
			}
		})
	}
	control := autoGoldenCase{key: "long- 没声明工具", path: "/v1/chat/completions", body: chat("long-"+model, ""), streams: streams}
	before, after := autoGoldenRun(t, control, nil), autoGoldenRun(t, control, autoToolsEarly)
	if !autoAskSearchNoted(before) || autoAskSearchNoted(after) || len(after.Upstream) == 0 || !strings.Contains(after.Upstream[0], `[[null,null,null,[null,[[]]]]]`) {
		t.Fatalf("对照：off 写那一行、early 提前开搜索且不写：off %q / early %q", before.Logs, after.Logs)
	}
}

// TestAutoToolsDeclaredNonTextSame 客户端自己声明了工具、又要求非文本输出（条件表第 4 条）的请求，提示命中提前开的词表：静默的第 5、6 条先于第 4 条判断，
// early 下与 off 逐字节相同，不写“不提前打开 …：不是纯文本请求”。对照：没声明工具的同样请求在 early 下写那两行 L2（证明请求走到了 applyInitial）
func TestAutoToolsDeclaredNonTextSame(t *testing.T) {
	const prompt = "网络搜索最新新闻"
	streams := []string{autoGoldenStream(autoGoldenText, autoGoldenStop)}
	gemini := func(extra string) autoGoldenCase {
		return autoGoldenCase{path: "/v1beta/models/" + testRuntimeModel + ":generateContent", streams: streams,
			body: `{"contents":[{"role":"user","parts":[{"text":"` + prompt + `"}]}],"generationConfig":{"responseModalities":["TEXT","IMAGE"]}` + extra + `}`}
	}
	for _, test := range []struct {
		key   string
		extra string
	}{
		{key: "Gemini snake_case 工具 + 图片输出", extra: `,"tools":[{"google_search":{}}]`},
		{key: "Gemini 函数 + mode=NONE + 图片输出", extra: `,"tools":[{"functionDeclarations":[{"name":"lookup","parameters":{"type":"object"}}]}],"toolConfig":{"functionCallingConfig":{"mode":"NONE"}}`},
	} {
		t.Run(test.key, func(t *testing.T) {
			request := gemini(test.extra)
			request.key = test.key
			before, after := autoGoldenRun(t, request, nil), autoGoldenRun(t, request, autoToolsEarly)
			if len(before.Upstream) != 1 {
				t.Fatalf("请求应发到上游一次：%+v", before)
			}
			off, _ := json.Marshal(before)
			got, _ := json.Marshal(after)
			if string(off) != string(got) {
				t.Fatalf("early 下应与 off 逐字节相同：\noff   %s\nearly %s", off, got)
			}
		})
	}
	control := gemini("")
	control.key = "Gemini 没声明工具 + 图片输出"
	before, after := autoGoldenRun(t, control, nil), autoGoldenRun(t, control, autoToolsEarly)
	const reason = "自动打开内置工具 | 不提前打开 google_search：不是纯文本请求 | 依据=联网/搜索类词语、时效信息类词语"
	if len(before.Upstream) != 1 || len(after.Upstream) != 1 || before.Upstream[0] != after.Upstream[0] ||
		slices.ContainsFunc(before.Logs, func(line string) bool { return strings.Contains(line, reason) }) ||
		!slices.ContainsFunc(after.Logs, func(line string) bool { return strings.Contains(line, reason) }) {
		t.Fatalf("对照：没声明工具的非文本请求不提前开、early 下写 L2“不是纯文本请求”：off %q / early %q", before.Logs, after.Logs)
	}
}

// autoToolsEarly 把服务设成 early
func autoToolsEarly(service *trackedService) { service.setAutoBuiltinTools("early") }

// autoAskSearchNoted 判断记下的日志里有 3.14.3 的“要求联网但没开工具”
func autoAskSearchNoted(record autoGoldenRecord) bool {
	return slices.ContainsFunc(record.Logs, func(line string) bool {
		return strings.Contains(line, "提示里要求联网搜索，但请求没有开启搜索工具")
	})
}
