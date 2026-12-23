package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// Nano Banana 3 模型名后缀（第 7 步）在服务层的测试：经 Gemini 原生与 OpenAI Chat 入口，带后缀的名称发往上游的请求体与客户端显式写同样参数时逐字节
// 相同，long-、full- 前缀不带上请求形态标志、不取抗截断设置。服务与假上游用第 1 步的同一套（nb3AppService）

// nb3AliasProbe 包在生成服务外面：每次生成前按服务自己的规则（prepareAntiTruncation）整理一份请求的副本并记下，用来看协议层交来的请求会不会让
// 生成服务取抗截断设置；生成照常交给原服务
type nb3AliasProbe struct {
	*trackedService
	mu       sync.Mutex
	prepared []aistudio.GenerateRequest
}

func (probe *nb3AliasProbe) Generate(ctx context.Context, request aistudio.GenerateRequest) (<-chan aistudio.Event, error) {
	copied := request
	probe.prepareAntiTruncation(&copied)
	probe.mu.Lock()
	probe.prepared = append(probe.prepared, copied)
	probe.mu.Unlock()
	return probe.trackedService.Generate(ctx, request)
}

// nb3AliasAppPost 经 probe 发一次请求并等它在服务里结束，返回响应与访问日志
func nb3AliasAppPost(t *testing.T, probe *nb3AliasProbe, path string, body string) (*httptest.ResponseRecorder, []api.AccessLog) {
	t.Helper()
	admin := &accessLogCapture{}
	recorder, entries := postFallbackTo(t, api.NewHandler(probe, api.Config{APIKey: "sk-test", Admin: admin}), admin, path, body)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		probe.requests.mu.Lock()
		finished := len(probe.requests.active) == 0
		probe.requests.mu.Unlock()
		if finished {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	return recorder, entries
}

// TestNB3ImageAliasApp 带后缀的 NB3 名称（Gemini 原生与 OpenAI Chat，含 long-、full- 前缀与 Chat 的 image_config）发往上游的 GenerateContent 请求体与
// 不带后缀、显式写同样参数（imageConfig / image_config 的分辨率与宽高比、reasoning_effort、Google 搜索工具）时逐字节相同：上游模型为目录 ID，
// GenerationConfig 第 27 项为后缀给的分辨率与宽高比，不带等级后缀时不发 high；响应里的模型名去掉后缀；访问日志的请求形态标志不带 long、full，
// 生成服务不取抗截断设置（AntiTruncation 为 nil）
func TestNB3ImageAliasApp(t *testing.T) {
	// 有思考等级；宽高比列出 1:1、9:16、16:9（后缀只认列出的）
	thinking := func(row []any) { row[71], row[75] = []any{nil, nil, nil, nil, nil, 1, []int{1, 3}}, []int{1, 2, 3} }
	rows := [][]any{nb3AppRow([]int{21, 47, 49, 102, 12, 25, 52}, thinking), nb3AppTextRow(nil)}
	stream := autoGoldenStream(autoGoldenText, autoGoldenStop)
	gemini := func(model string, config string) [2]string {
		return [2]string{"/v1beta/models/" + model + ":generateContent", `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}]` + config + `}`}
	}
	chat := func(model string, extra string) [2]string {
		return [2]string{"/v1/chat/completions", `{"model":"` + model + `","messages":[{"role":"user","content":"画一只猫"}]` + extra + `}`}
	}
	for _, test := range []struct {
		name               string
		suffixed, explicit [2]string
		image              []any
		response           string
	}{
		{
			name: "Gemini 分辨率", suffixed: gemini("gemini-nano-banana-3-4k", ""),
			explicit: gemini(nb3AppID, `,"generationConfig":{"imageConfig":{"imageSize":"4K"}}`), image: []any{nil, "4K"},
			response: `"modelVersion":"gemini-nano-banana-3"`,
		},
		{
			name: "Chat 宽高比、分辨率与思考等级", suffixed: chat("gemini-nano-banana-3-16x9-2k-high", ""),
			explicit: chat(nb3AppID, `,"reasoning_effort":"high","image_config":{"aspect_ratio":"16:9","image_size":"2K"}`), image: []any{"16:9", "2K"},
			response: `"model":"gemini-nano-banana-3"`,
		},
		{
			name: "Gemini 联网", suffixed: gemini("gemini-nano-banana-3-online", ""), explicit: gemini(nb3AppID, `,"tools":[{"googleSearch":{}}]`),
			image: []any{nil, "2K"}, response: `"modelVersion":"gemini-nano-banana-3"`,
		},
		{
			name: "Chat 只带思考等级", suffixed: chat("gemini-nano-banana-3-low", ""), explicit: chat(nb3AppID, `,"reasoning_effort":"low"`),
			image: []any{nil, "2K"}, response: `"model":"gemini-nano-banana-3"`,
		},
		{
			name: "Gemini long- 前缀", suffixed: gemini("long-gemini-nano-banana-3-4k", ""),
			explicit: gemini(nb3AppID, `,"generationConfig":{"imageConfig":{"imageSize":"4K"}}`), image: []any{nil, "4K"},
			response: `"modelVersion":"gemini-nano-banana-3"`,
		},
		{
			name: "Chat full- 前缀与 image_config", suffixed: chat("full-gemini-nano-banana-3-4k", `,"image_config":{"image_size":"1K","background":"transparent"}`),
			explicit: chat(nb3AppID, `,"image_config":{"image_size":"4K","background":"transparent"}`), image: []any{nil, "4K", float64(2)},
			response: `"model":"gemini-nano-banana-3"`,
		},
		{
			name: "Chat long-full- 前缀", suffixed: chat("long-full-gemini-nano-banana-3-9x16", ""),
			explicit: chat(nb3AppID, `,"image_config":{"aspect_ratio":"9:16"}`), image: []any{"9:16", "2K"}, response: `"model":"gemini-nano-banana-3"`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, upstream := nb3AppService(t, rows, stream, stream)
			probe := &nb3AliasProbe{trackedService: service}
			recorder, entries := nb3AliasAppPost(t, probe, test.suffixed[0], test.suffixed[1])
			explicitRecorder, _ := nb3AliasAppPost(t, probe, test.explicit[0], test.explicit[1])
			sent := upstream.sent()
			if recorder.Code != http.StatusOK || explicitRecorder.Code != http.StatusOK || len(sent) != 2 || len(entries) != 1 {
				t.Fatalf("状态 %d、%d，上游 %d 次，访问日志 %d 条：%s %s", recorder.Code, explicitRecorder.Code, len(sent), len(entries),
					recorder.Body.String(), explicitRecorder.Body.String())
			}
			if imageV3GoldenNormalize(sent[0]) != imageV3GoldenNormalize(sent[1]) {
				t.Fatalf("带后缀的请求体与显式写参数的不同：\n%s\n%s", sent[0], sent[1])
			}
			root, config := nb3AppConfig(t, sent[0])
			if root[0] != "models/"+nb3AppID || len(config) <= 26 || !reflect.DeepEqual(config[26], test.image) {
				t.Fatalf("上游模型 %v，GenerationConfig 第 27 项 %v，期望 %v", root[0], config, test.image)
			}
			if !strings.Contains(recorder.Body.String(), test.response) {
				t.Fatalf("响应里的模型名应去掉后缀（%s）：%s", test.response, recorder.Body.String())
			}
			for _, flag := range strings.Split(entries[0].RequestFlags, ",") {
				if flag == "long" || flag == "full" {
					t.Fatalf("请求形态标志不应带 long、full：%q", entries[0].RequestFlags)
				}
			}
			probe.mu.Lock()
			defer probe.mu.Unlock()
			if len(probe.prepared) != 2 {
				t.Fatalf("生成 %d 次", len(probe.prepared))
			}
			if prepared := probe.prepared[0]; prepared.AntiTruncation != nil || prepared.LongOutput || prepared.FullOutput ||
				prepared.Alias == nil || prepared.Alias.Long || prepared.Alias.Full {
				t.Fatalf("不应取抗截断设置、不应续写：anti=%+v long=%v full=%v alias=%+v", prepared.AntiTruncation, prepared.LongOutput,
					prepared.FullOutput, prepared.Alias)
			}
		})
	}
}

// TestNB3NoSuffixApp 不带后缀的 NB3 名称（含 models/ 前缀）经两个入口照旧：上游默认 2K、思考按目录默认等级（不强制 high），响应里的模型名是
// 客户端写的名称（Gemini 的 modelVersion 为路径里的名称）
func TestNB3NoSuffixApp(t *testing.T) {
	thinking := func(row []any) { row[71] = []any{nil, nil, nil, nil, nil, 1, []int{1, 3}} }
	rows := [][]any{nb3AppRow([]int{21, 47, 49, 102, 12, 25, 52}, thinking), nb3AppTextRow(nil)}
	stream := autoGoldenStream(autoGoldenText, autoGoldenStop)
	for path, body := range map[string]string{
		"/v1/chat/completions":                                `{"model":"models/gemini-nano-banana-3","messages":[{"role":"user","content":"画一只猫"}]}`,
		"/v1beta/models/gemini-nano-banana-3:generateContent": `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}]}`,
	} {
		service, upstream := nb3AppService(t, rows, stream)
		probe := &nb3AliasProbe{trackedService: service}
		recorder, _ := nb3AliasAppPost(t, probe, path, body)
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 {
			t.Fatalf("%s：状态 %d，上游 %d 次：%s", path, recorder.Code, len(sent), recorder.Body.String())
		}
		_, config := nb3AppConfig(t, sent[0])
		// 思考按目录默认等级（这一行为 1），不像文本模型那样强制 high
		if len(config) <= 26 || !reflect.DeepEqual(config[26], []any{nil, "2K"}) || reflect.DeepEqual(config[16], []any{float64(1), nil, nil, float64(3)}) {
			t.Fatalf("%s：GenerationConfig %v", path, config)
		}
		want := `"model":"models/gemini-nano-banana-3"`
		if strings.HasPrefix(path, "/v1beta/") {
			want = `"modelVersion":"gemini-nano-banana-3"`
		}
		if !strings.Contains(recorder.Body.String(), want) {
			t.Fatalf("%s：响应应含 %s：%s", path, want, recorder.Body.String())
		}
		probe.mu.Lock()
		if len(probe.prepared) != 1 || probe.prepared[0].Alias != nil {
			t.Fatalf("%s：不带后缀不应设 Alias：%+v", path, probe.prepared)
		}
		probe.mu.Unlock()
	}
}
