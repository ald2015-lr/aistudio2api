package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// 访问日志的“最大输出”一栏写真正发送的值（见 aistudio/output_limit.go、api.SetAccessLogMaxOutputAdjusted；按官网分段时封顶见 plain_official_test.go）：真实的 aistudio.Client 接在假上游上，经公开协议入口
// 发请求，把访问日志与上游收到的请求体核对

// 测试目录里的模型：单轮上限 8192、65536 的文本模型，Omni（Interaction）与不发最大输出的 NB3
const (
	outputLimitSmall = "output-limit-small"
	outputLimitLarge = "output-limit-large"
)

// outputLimitUpstream 为假上游：记下每次发送的模型、账号与最大输出（没发送该项时为 nil）；fail 返回非 nil 时这次发送以它失败
type outputLimitUpstream struct {
	fail  func(model, account string) error
	mu    sync.Mutex
	sends []outputLimitSend
}

type outputLimitSend struct {
	model, account string
	max            any
}

func (upstream *outputLimitUpstream) protected(omni string) aistudio.ProtectedTransport {
	return aistudio.ProtectedTransportFunc(func(ctx context.Context, request aistudio.GenerateRequest, rpc aistudio.RPCRequest) (*aistudio.RPCResponse, error) {
		lease, ok := aistudio.AccountLeaseFromContext(ctx)
		if !ok {
			return nil, io.ErrUnexpectedEOF
		}
		lease.RecordGenerationSent()
		var root []any
		if err := json.Unmarshal(rpc.Body, &root); err != nil {
			return nil, err
		}
		config, stream := []any(nil), autoGoldenStream(autoGoldenText, autoGoldenStop)
		index := 3
		if rpc.Method == "CreateInteractionStream" {
			// GenerationConfig 在 interaction 的 field 18 第二项，最大输出为它的 field 8
			config, _ = root[3].([]any)[17].([]any)[1].([]any)
			index, stream = 7, omni
		} else {
			config, _ = root[3].([]any)
		}
		send := outputLimitSend{model: strings.TrimPrefix(request.Model, "models/"), account: lease.Account().ID}
		if len(config) > index {
			send.max = config[index]
		}
		upstream.mu.Lock()
		upstream.sends = append(upstream.sends, send)
		upstream.mu.Unlock()
		if upstream.fail != nil {
			if err := upstream.fail(send.model, send.account); err != nil {
				return nil, err
			}
		}
		return &aistudio.RPCResponse{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {aistudio.JSONProtobufContentType}}, Body: io.NopCloser(strings.NewReader(stream)),
		}, nil
	})
}

func (upstream *outputLimitUpstream) sent() []outputLimitSend {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	return append([]outputLimitSend(nil), upstream.sends...)
}

// outputLimitTextRow 返回单轮上限为 limit 的文本模型的目录行（对话、函数声明与思考等级，没有能力码 91）
func outputLimitTextRow(id string, limit int) []any {
	return imageV3GoldenRow(id, []int{1, 12, 25, 52}, limit)
}

// outputLimitOmniRow 返回 Omni 的目录行（与 image_v3_off 金样的 O 相同）
func outputLimitOmniRow(t *testing.T) []any {
	t.Helper()
	var catalog [][][]any
	if err := json.Unmarshal([]byte(imageV3GoldenCatalog(t)), &catalog); err != nil {
		t.Fatal(err)
	}
	return catalog[0][len(catalog[0])-1]
}

// outputLimitService 返回各账号目录为 rows（账号 → 目录行）的生成服务：MIN_OUTPUT_TOKENS 为 60000（原来的默认值），随机后缀打开（与默认配置相同），
// 额度用完按 outputLimitLarge → outputLimitSmall 改用
func outputLimitService(t *testing.T, upstream *outputLimitUpstream, rows map[string][][]any) (*trackedService, *aistudio.AccountPool) {
	t.Helper()
	client, err := aistudio.NewClient(aistudio.ClientOptions{
		Transport: &catalogRPCTransport{}, Protected: upstream.protected(imageV3GoldenFrames(t)["omni"]),
	})
	if err != nil {
		t.Fatal(err)
	}
	accounts := []string{"alice@example.com", "bob@example.com"}
	service, pool := firstEventTestService(t, client, 0, accounts...)
	for _, account := range accounts {
		raw := catalogTestRaw(t, rows[account]...)
		data, err := aistudio.ParseModelCatalogRaw([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
		models, err := aistudio.ParseModels(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
		service.replaceModelSnapshot(models)
	}
	service.setLongOutput(true, 65536)
	service.setModelFallbacks(outputLimitLarge+"="+outputLimitSmall, config.ModelFallbackScopeAll)
	service.minOutputTokens.Store(60000)
	service.repeatNonce.Store(true)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	return service, pool
}

// outputLimitSame 为两个账号用同一份目录
func outputLimitSame(rows ...[]any) map[string][][]any {
	return map[string][][]any{"alice@example.com": rows, "bob@example.com": rows}
}

// outputLimitAdmin 另外记下 request.started 的参数
type outputLimitAdmin struct {
	accessLogCapture
	started []api.AccessLog
}

func (admin *outputLimitAdmin) RecordAccessStart(entry api.AccessLog) {
	admin.mu.Lock()
	admin.started = append(admin.started, entry)
	admin.mu.Unlock()
}

// outputLimitPost 经 Chat 入口发一个请求（extra 为请求体里另外的 JSON 片段），返回状态、开始记录与结果记录
func outputLimitPost(t *testing.T, service *trackedService, model, extra string) (int, api.AccessLog, api.AccessLog) {
	t.Helper()
	admin := &outputLimitAdmin{}
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"hi"}]` + extra + `}`
	handler := api.NewHandler(service, api.Config{APIKey: "sk-test", Admin: admin})
	recorder, entries := postFallbackTo(t, handler, &admin.accessLogCapture, "/v1/chat/completions", body)
	if len(entries) != 1 || len(admin.started) != 1 {
		t.Fatalf("访问日志开始 %d 条、结果 %d 条，期望各 1 条", len(admin.started), len(entries))
	}
	return recorder.Code, admin.started[0], entries[0]
}

// outputLimitDiag 照 tools/diag_truncation.sh 的 limit_of 从“最大输出”一栏取值，取不出时为 0
func outputLimitDiag(text string) int {
	match := regexp.MustCompile(`已(?:提高|封顶)到\s*(\d+)`).FindStringSubmatch(text)
	if match == nil {
		match = regexp.MustCompile(`^\s*(\d+)`).FindStringSubmatch(text)
	}
	if match == nil {
		return 0
	}
	value, _ := strconv.Atoi(match[1])
	return value
}

// TestAccessLogMaxOutput 最大输出一栏：被下限提高时写 min(下限, 模型上限)，值没有提高、Omni 与不发最大输出的 NB3 不写“已提高到”；request.started 只写客户端的值。
// 客户端的值被截到模型上限时请求日志写一行（INFO）。没有截断时，诊断脚本从这一栏取出的值就是上游收到的值
func TestAccessLogMaxOutput(t *testing.T) {
	rows := outputLimitSame(outputLimitTextRow(outputLimitSmall, 8192), outputLimitTextRow(outputLimitLarge, 65536), outputLimitOmniRow(t),
		nb3AppRow([]int{21, 47, 49, 102}, nil))
	for _, test := range []struct {
		name, model string
		client      int
		floor       int64
		logged      string
		sent        any
		truncated   bool
	}{
		{name: "提高到模型上限", model: outputLimitSmall, client: 1000, floor: 60000, logged: "1000，已提高到 8192", sent: 8192.0},
		{name: "提高到下限", model: outputLimitLarge, client: 1000, floor: 60000, logged: "1000，已提高到 60000", sent: 60000.0},
		{name: "超过模型上限没有提高", model: outputLimitSmall, client: 20000, floor: 60000, logged: "20000", sent: 8192.0, truncated: true},
		{name: "恰好为模型上限", model: outputLimitSmall, client: 8192, floor: 60000, logged: "8192", sent: 8192.0},
		{name: "不低于下限", model: outputLimitLarge, client: 60000, floor: 60000, logged: "60000", sent: 60000.0},
		{name: "下限关闭", model: outputLimitLarge, client: 1000, logged: "1000", sent: 1000.0},
		{name: "没给", model: outputLimitLarge, floor: 60000, logged: "默认", sent: 65536.0},
		{name: "Omni", model: imageV3GoldenOmni, client: 1000, floor: 60000, logged: "1000", sent: 1000.0},
		{name: "Omni超过模型上限", model: imageV3GoldenOmni, client: 100000, floor: 60000, logged: "100000", sent: 65536.0, truncated: true},
		{name: "NB3", model: nb3AppID, client: 1000, floor: 60000, logged: "1000"},
		{name: "long-客户端给得小", model: "long-" + outputLimitSmall, client: 16, logged: "16，已提高到 65536", sent: 8192.0},
		{name: "long-客户端给得小、有下限", model: "long-" + outputLimitLarge, client: 1000, floor: 60000, logged: "1000，已提高到 65536", sent: 65536.0},
		{name: "long-客户端给得大", model: "long-" + outputLimitSmall, client: 100000, logged: "100000，已封顶到 65536", sent: 8192.0},
		{name: "full-客户端给得小", model: "full-" + outputLimitLarge, client: 16, logged: "16，已提高到 65536", sent: 65536.0},
		{name: "long-没给", model: "long-" + outputLimitSmall, logged: "默认", sent: 8192.0},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &outputLimitUpstream{}
			service, _ := outputLimitService(t, upstream, rows)
			service.minOutputTokens.Store(test.floor)
			extra, started := "", "默认"
			if test.client > 0 {
				extra, started = fmt.Sprintf(`,"max_tokens":%d`, test.client), strconv.Itoa(test.client)
			}
			status, start, entry := outputLimitPost(t, service, test.model, extra)
			sends := upstream.sent()
			if status != http.StatusOK || len(sends) == 0 || sends[0].max != test.sent {
				t.Fatalf("状态 %d，上游 %+v，期望收到 %v", status, sends, test.sent)
			}
			if entry.MaxOutputTokens != test.logged || start.MaxOutputTokens != started {
				t.Fatalf("最大输出一栏 = %q（开始 %q），期望 %q（开始 %q）", entry.MaxOutputTokens, start.MaxOutputTokens, test.logged, started)
			}
			var want []string
			if test.truncated {
				want = []string{fmt.Sprintf("INFO 客户端最大输出 %d 超过模型单轮上限 %d，按 %d 发送（官网分段只在 Playground、能力码 91 的模型上进行）",
					test.client, int(test.sent.(float64)), int(test.sent.(float64)))}
			} else if diag := outputLimitDiag(entry.MaxOutputTokens); diag != 0 && test.sent != nil && !strings.HasPrefix(test.model, "long-") && float64(diag) != test.sent {
				t.Fatalf("诊断脚本取出 %d，上游收到 %v", diag, test.sent)
			}
			if lines := progressMessages(service, "客户端最大输出"); fmt.Sprint(lines) != fmt.Sprint(want) {
				t.Fatalf("请求日志 = %q，期望 %q", lines, want)
			}
		})
	}
}

// TestAccessLogMaxOutputAccountSwitch 换号时以最后一次尝试为准（两个账号的模型上限不同），前一次提高、最后一次没有提高时不留下“已提高到”；
// 截断说明每个请求只写一行，上限不同时各写一行
func TestAccessLogMaxOutputAccountSwitch(t *testing.T) {
	const alice, bob = "alice@example.com", "bob@example.com"
	// 第一次发送以每日额度 429 失败、换到另一个账号成功；返回两次发送、访问日志与截断说明
	run := func(t *testing.T, limits map[string]int, client int) ([]outputLimitSend, api.AccessLog, []string) {
		t.Helper()
		rows := make(map[string][][]any)
		for account, limit := range limits {
			rows[account] = [][]any{outputLimitTextRow(outputLimitSmall, limit)}
		}
		var once sync.Once
		upstream := &outputLimitUpstream{fail: func(string, string) (err error) {
			once.Do(func() { err = ultraDailyQuotaError() })
			return err
		}}
		service, _ := outputLimitService(t, upstream, rows)
		status, _, entry := outputLimitPost(t, service, outputLimitSmall, fmt.Sprintf(`,"max_tokens":%d`, client))
		sends := upstream.sent()
		if status != http.StatusOK || len(sends) != 2 || sends[0].account == sends[1].account {
			t.Fatalf("状态 %d，上游 %+v，期望换号后成功", status, sends)
		}
		return sends, entry, progressMessages(service, "客户端最大输出")
	}
	// 客户端 8192：上限 8192 的账号上没有提高，65536 的账号上提高到 60000。先选到哪个账号不由测试决定，两种分配各跑一次，两个方向都要出现
	directions := map[string]bool{}
	for _, limits := range []map[string]int{{alice: 8192, bob: 65536}, {alice: 65536, bob: 8192}} {
		sends, entry, _ := run(t, limits, 8192)
		want := map[int]string{8192: "8192", 65536: "8192，已提高到 60000"}[limits[sends[1].account]]
		if entry.MaxOutputTokens != want || float64(outputLimitDiag(want)) != sends[1].max {
			t.Fatalf("最大输出一栏 = %q，期望 %q（上游 %+v）", entry.MaxOutputTokens, want, sends)
		}
		directions[want] = true
	}
	if len(directions) != 2 {
		t.Fatalf("只出现了 %v，期望“提高后没有提高”与“没有提高后提高”都出现", directions)
	}
	if _, _, lines := run(t, map[string]int{alice: 8192, bob: 8192}, 70000); len(lines) != 1 {
		t.Fatalf("两个账号上限相同：请求日志 = %q，期望一行", lines)
	}
	if _, _, lines := run(t, map[string]int{alice: 8192, bob: 65536}, 70000); len(lines) != 2 {
		t.Fatalf("两个账号上限不同：请求日志 = %q，期望各一行", lines)
	}
}

// TestAccessLogConfigAfterModelFallback 额度用完改用其他模型：seed 的说明（已忽略、已加随机后缀）保留，“已提高到”按目标模型的上限重新写；目标也用完、
// 按源模型的错误结束时恢复为源模型发送时的值，源模型一次也没有发出时不写
func TestAccessLogConfigAfterModelFallback(t *testing.T) {
	const extra = `,"max_tokens":1000,"seed":7`
	rows := outputLimitSame(outputLimitTextRow(outputLimitSmall, 8192), outputLimitTextRow(outputLimitLarge, 65536))
	quota := func(models ...string) func(string, string) error {
		return func(model, _ string) error {
			for _, failed := range models {
				if model == failed {
					return ultraDailyQuotaError()
				}
			}
			return nil
		}
	}
	for _, test := range []struct {
		name       string
		ignoreSeed bool
		fail       func(string, string) error
		cooled     bool
		status     int
		model, max string
		seed       string
	}{
		{name: "改用成功", fail: quota(outputLimitLarge), status: http.StatusOK, model: outputLimitSmall, max: "1000，已提高到 8192", seed: "7"},
		{name: "忽略seed", ignoreSeed: true, fail: quota(outputLimitLarge), status: http.StatusOK, model: outputLimitSmall, max: "1000，已提高到 8192",
			seed: "7（已忽略），已加随机后缀"},
		{name: "源模型没有发出", ignoreSeed: true, cooled: true, status: http.StatusOK, model: outputLimitSmall, max: "1000，已提高到 8192",
			seed: "7（已忽略），已加随机后缀"},
		{name: "目标也用完", ignoreSeed: true, fail: quota(outputLimitLarge, outputLimitSmall), status: http.StatusTooManyRequests, model: outputLimitLarge,
			max: "1000，已提高到 60000", seed: "7（已忽略），已加随机后缀"},
		{name: "源模型没有发出目标也用完", ignoreSeed: true, fail: quota(outputLimitSmall), cooled: true, status: http.StatusTooManyRequests, model: outputLimitLarge,
			max: "1000", seed: "7（已忽略），已加随机后缀"},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &outputLimitUpstream{fail: test.fail}
			service, pool := outputLimitService(t, upstream, rows)
			service.ignoreSeed.Store(test.ignoreSeed)
			if test.cooled {
				coolAll(t, pool, outputLimitLarge, 3*time.Hour, "alice@example.com", "bob@example.com")
			}
			status, _, entry := outputLimitPost(t, service, outputLimitLarge, extra)
			sends := upstream.sent()
			if status != test.status || len(sends) == 0 || sends[len(sends)-1] != (outputLimitSend{outputLimitSmall, sends[len(sends)-1].account, 8192.0}) {
				t.Fatalf("状态 %d，上游 %+v", status, sends)
			}
			if entry.Model != test.model || entry.MaxOutputTokens != test.max || entry.Seed != test.seed {
				t.Fatalf("访问日志 model=%q 最大输出=%q seed=%q，期望 %q %q %q", entry.Model, entry.MaxOutputTokens, entry.Seed, test.model, test.max, test.seed)
			}
		})
	}
}
