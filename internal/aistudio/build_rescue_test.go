package aistudio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Build 通道的抗截断续写（抗截断第 4 步 at4a，docs/anti-truncation.md 第 5 节第 4 步）：第 2 步的测试矩阵（断流续写、异常结束续写、MALFORMED_RESPONSE、
// 思考耗尽、延长轮、上游拦截逐个、promptFeedback、同因护栏、工具说明、结束标记删除与核对）与策略提示帧嫌疑，用同一组情形描述分别渲染成 Playground 的
// GenerateContent 帧、Build 的流式响应（ProxyStreamedCall）与单次响应（ProxyUnaryCall），三个通道按同一份期望核对（期望即 Playground 的判定）

// parityChunk 为一段上游输出（Playground 的一帧、Build 的一个 chunk）：正文、思考、函数调用（函数名）、结束原因（Gemini API 枚举名，如 STOP、OTHER；
// Playground 能识别的写编号，其余写名称）与用量（[输入, 正文, 总量]，全零为不带）；noRole 为 content 不带角色；finishRaw 为不是字符串的结束原因原文
// （两个通道写在同一个位置：Playground 为候选的结束原因，Build 为 finishReason），设了时不看 finish
type parityChunk struct {
	text, thought, call, finish string
	finishRaw                   string
	usage                       [3]int64
	noRole                      bool
	// finals 为这一段里另加的函数调用 part（带参数与思考签名，工具包裹的 final 与幽灵调用，第 4 步 at4b），排在上面那个 part 之后；message 为
	// 结束说明（Playground 为候选 field 4，Build 为 finishMessage），只在带结束原因时写
	finals  []parityFunc
	message string
}

// parityFunc 为一个函数调用 part：name 为函数名，args 为参数 JSON 对象（Playground 按 google.protobuf.Struct 的线格式写），signature 为思考签名，
// id 为上游给的调用 ID（空为不带）
type parityFunc struct {
	name, args, signature, id string
}

// playgroundPart 渲染成 Playground 的函数调用 part（签名在 part 的 field 15）
func (call parityFunc) playgroundPart() string {
	args, err := encodeWireStructJSON(json.RawMessage(call.args))
	if err != nil {
		panic(err)
	}
	fields := []any{call.name, args}
	if call.id != "" {
		fields = append(fields, call.id)
	}
	encoded, _ := json.Marshal(fields)
	part := `[null,null,null,null,null,null,null,null,null,null,` + string(encoded)
	if call.signature != "" {
		quoted, _ := json.Marshal(call.signature)
		part += `,null,null,null,` + string(quoted)
	}
	return part + `]`
}

// buildPart 渲染成 Gemini API 的函数调用 part
func (call parityFunc) buildPart() map[string]any {
	function := map[string]any{"name": call.name, "args": json.RawMessage(call.args)}
	if call.id != "" {
		function["id"] = call.id
	}
	part := map[string]any{"functionCall": function}
	if call.signature != "" {
		part["thoughtSignature"] = call.signature
	}
	return part
}

// parityRound 为一次发送的上游响应：end 为结束方式："" 正常收尾；"reset" 读到最后一段之后连接重置（单次调用为响应读到一半）；"drop" 读到最后一段
// 之后连接重置（单次调用为整段响应读完之后才重置）；"cut" 读到最后一段之后下一段只收到开头就连接重置（读到一半，单次调用不适用）；"eof" 读到最后一段
// 之后上游干净结束、列表没有闭合（单次调用为响应写到一半就干净结束）；
// "trailer:<码>" 帧之后是 google.rpc 流尾状态（单次调用不适用）；"feedback:<原因>" 整个响应只有 promptFeedback 拦截（Gemini API 的 blockReason
// 枚举名），"feedback-drop:<原因>" 为写完这个拦截之后连接重置（流式的列表没有闭合，单次调用为整段响应读完之后才重置）；"empty:reset"、
// "empty:stall"、"empty:eof" 为响应体零字节就连接重置、浏览器无回应（等待首个响应块超时）、干净结束（三个通道相同）。build 不为空时 Build 两个
// 通道照原样返回这一个 Gemini API 响应 JSON（流式为只有这一项的响应列表），只用于 Build 的情形。fail 不为空时这次发送以该错误失败（请求照记）
type parityRound struct {
	chunks []parityChunk
	end    string
	build  string
	fail   error
}

// pText、pThought、pFinish 为带用量的正文、思考与完成 chunk
func pText(text string) parityChunk { return parityChunk{text: text, usage: [3]int64{10, 5, 15}} }

func pThought(text string) parityChunk { return parityChunk{thought: text, usage: [3]int64{10, 5, 15}} }

func pFinish(name string) parityChunk { return parityChunk{finish: name, usage: [3]int64{10, 5, 15}} }

// parityFeedbackCodes 为 Playground promptFeedback 的拦截原因编号
var parityFeedbackCodes = map[string]int{"BLOCK_REASON_UNSPECIFIED": 0, "SAFETY": 1, "OTHER": 2}

// parityFailBody 为先读出 data、之后每次读都报 err 的响应体（浏览器通道的读流错误只报一次、之后报 io.EOF，这里一直报同一个，解码器各处读到的都是它）
type parityFailBody struct {
	data *strings.Reader
	err  error
}

func (body *parityFailBody) Read(buffer []byte) (int, error) {
	if body.data.Len() == 0 {
		return 0, body.err
	}
	return body.data.Read(buffer)
}

func (body *parityFailBody) Close() error { return nil }

// emptyBody 返回 "empty:<方式>" 的零字节响应体（三个通道相同），不是这种结束方式时为 nil
func (round parityRound) emptyBody() io.ReadCloser {
	switch round.end {
	case "empty:reset":
		return &interruptedBody{data: strings.NewReader("")}
	case "empty:stall":
		return &parityFailBody{data: strings.NewReader(""), err: fmt.Errorf("等待回复超时: %w", context.DeadlineExceeded)}
	case "empty:eof":
		return io.NopCloser(strings.NewReader(""))
	}
	return nil
}

// obeyed 返回听话的模型的这一轮：请求带结束标记规则、这一轮以 STOP 结束且之前有正文时，在完成 chunk 之前补一段 "\n[[END]]"（角色与用量照前一个带
// 正文的 chunk，不改变形态）
func (round parityRound) obeyed() parityRound {
	stop := slices.IndexFunc(round.chunks, func(chunk parityChunk) bool { return chunk.finish == "STOP" })
	if stop < 0 {
		return round
	}
	last := -1
	for index := range stop {
		if round.chunks[index].text != "" {
			last = index
		}
	}
	if last < 0 {
		return round
	}
	marker := round.chunks[last]
	marker.text, marker.thought, marker.call, marker.finish = "\n"+endMarkerText, "", "", ""
	chunks := slices.Clone(round.chunks[:stop])
	chunks = append(chunks, marker)
	round.chunks = append(chunks, round.chunks[stop:]...)
	return round
}

// playground 渲染成 GenerateContent 流
func (round parityRound) playground() io.ReadCloser {
	if reason, ok := strings.CutPrefix(round.end, "feedback:"); ok {
		return io.NopCloser(strings.NewReader(longStream(fmt.Sprintf(`[null,[%d]]`, parityFeedbackCodes[reason]))))
	}
	if reason, ok := strings.CutPrefix(round.end, "feedback-drop:"); ok {
		return &interruptedBody{data: strings.NewReader(fmt.Sprintf(`[[[null,[%d]]`, parityFeedbackCodes[reason]))}
	}
	frames := make([]string, 0, len(round.chunks))
	for _, chunk := range round.chunks {
		var parts []string
		switch {
		case chunk.text != "":
			parts = append(parts, longPart(chunk.text, false))
		case chunk.thought != "":
			parts = append(parts, longPart(chunk.thought, true))
		case chunk.call != "":
			parts = append(parts, `[null,null,null,null,null,null,null,null,null,null,["`+chunk.call+`"]]`)
		}
		for _, call := range chunk.finals {
			parts = append(parts, call.playgroundPart())
		}
		content := "null"
		if len(parts) > 0 {
			content = `[[` + strings.Join(parts, ",") + `]`
			if !chunk.noRole {
				content += `,"model"`
			}
			content += `]`
		}
		candidate := `[` + content
		if chunk.finishRaw != "" {
			candidate += "," + chunk.finishRaw
		} else if chunk.finish != "" {
			if code := finishReasonCode(strings.ToLower(chunk.finish)); code >= 0 {
				candidate += fmt.Sprintf(",%d", code)
			} else {
				candidate += `,"` + chunk.finish + `"`
			}
		}
		if chunk.message != "" && (chunk.finishRaw != "" || chunk.finish != "") {
			quoted, _ := json.Marshal(chunk.message)
			candidate += `,null,` + string(quoted)
		}
		// 帧为 [候选列表, promptFeedback, 用量]：候选列表只有这一个候选
		frame := `[` + candidate + `]]`
		if chunk.usage != [3]int64{} {
			frame += fmt.Sprintf(`,null,[%d,%d,%d]`, chunk.usage[0], chunk.usage[1], chunk.usage[2])
		}
		frames = append(frames, `[`+frame+`]`)
	}
	head := `[[` + strings.Join(frames, ",")
	switch {
	case round.end == "reset", round.end == "drop":
		return &interruptedBody{data: strings.NewReader(head)}
	case round.end == "cut":
		return &interruptedBody{data: strings.NewReader(head + ",[")}
	case round.end == "eof":
		return io.NopCloser(strings.NewReader(head))
	case strings.HasPrefix(round.end, "trailer:"):
		return io.NopCloser(strings.NewReader(head + `],[` + strings.TrimPrefix(round.end, "trailer:") + `,"upstream error"]]`))
	}
	return io.NopCloser(strings.NewReader(head + `]]`))
}

// buildChunk 渲染一个 Gemini API GenerateContentResponse
func (chunk parityChunk) buildChunk() map[string]any {
	candidate := map[string]any{}
	var parts []any
	switch {
	case chunk.text != "":
		parts = append(parts, map[string]any{"text": chunk.text})
	case chunk.thought != "":
		parts = append(parts, map[string]any{"text": chunk.thought, "thought": true})
	case chunk.call != "":
		parts = append(parts, map[string]any{"functionCall": map[string]any{"name": chunk.call, "args": map[string]any{}}})
	}
	for _, call := range chunk.finals {
		parts = append(parts, call.buildPart())
	}
	if len(parts) > 0 {
		content := map[string]any{"parts": parts}
		if !chunk.noRole {
			content["role"] = "model"
		}
		candidate["content"] = content
	}
	if chunk.finishRaw != "" {
		candidate["finishReason"] = json.RawMessage(chunk.finishRaw)
	} else if chunk.finish != "" {
		candidate["finishReason"] = chunk.finish
	}
	if chunk.message != "" && (chunk.finishRaw != "" || chunk.finish != "") {
		candidate["finishMessage"] = chunk.message
	}
	response := map[string]any{"candidates": []any{candidate}}
	if chunk.usage != [3]int64{} {
		response["usageMetadata"] = map[string]any{
			"promptTokenCount": chunk.usage[0], "candidatesTokenCount": chunk.usage[1], "totalTokenCount": chunk.usage[2],
		}
	}
	return response
}

// buildItem 把一段响应 JSON 写成代理响应列表的一项（field 1 为 JSON 字符串）
func buildItem(response any) string {
	encoded, _ := json.Marshal(response)
	quoted, _ := json.Marshal(string(encoded))
	return "[" + string(quoted) + "]"
}

// buildStream 渲染成 ProxyStreamedCall 响应
func (round parityRound) buildStream() io.ReadCloser {
	if reason, ok := strings.CutPrefix(round.end, "feedback:"); ok {
		return io.NopCloser(strings.NewReader("[[" + buildItem(map[string]any{"promptFeedback": map[string]any{"blockReason": reason}}) + "]]"))
	}
	if reason, ok := strings.CutPrefix(round.end, "feedback-drop:"); ok {
		return &interruptedBody{data: strings.NewReader("[[" + buildItem(map[string]any{"promptFeedback": map[string]any{"blockReason": reason}}))}
	}
	if round.build != "" {
		return io.NopCloser(strings.NewReader("[[" + buildItem(json.RawMessage(round.build)) + "]]"))
	}
	items := make([]string, 0, len(round.chunks))
	for _, chunk := range round.chunks {
		items = append(items, buildItem(chunk.buildChunk()))
	}
	head := "[[" + strings.Join(items, ",")
	switch {
	case round.end == "reset", round.end == "drop":
		return &interruptedBody{data: strings.NewReader(head)}
	case round.end == "cut":
		return &interruptedBody{data: strings.NewReader(head + ",[")}
	case round.end == "eof":
		return io.NopCloser(strings.NewReader(head))
	case strings.HasPrefix(round.end, "trailer:"):
		return io.NopCloser(strings.NewReader(head + `],[` + strings.TrimPrefix(round.end, "trailer:") + `,"upstream error"]]`))
	}
	return io.NopCloser(strings.NewReader(head + "]]"))
}

// buildUnary 渲染成 ProxyUnaryCall 响应：各 chunk 的片段并进一个候选，结束原因与用量取最后出现的
func (round parityRound) buildUnary() io.ReadCloser {
	if reason, ok := strings.CutPrefix(round.end, "feedback:"); ok {
		return io.NopCloser(strings.NewReader(buildItem(map[string]any{"promptFeedback": map[string]any{"blockReason": reason}})))
	}
	if reason, ok := strings.CutPrefix(round.end, "feedback-drop:"); ok {
		return &interruptedBody{data: strings.NewReader(buildItem(map[string]any{"promptFeedback": map[string]any{"blockReason": reason}}))}
	}
	if round.build != "" {
		return io.NopCloser(strings.NewReader(buildItem(json.RawMessage(round.build))))
	}
	merged := parityChunk{}
	var parts []any
	for _, chunk := range round.chunks {
		if response := chunk.buildChunk(); response != nil {
			candidate := response["candidates"].([]any)[0].(map[string]any)
			if content, ok := candidate["content"].(map[string]any); ok {
				parts = append(parts, content["parts"].([]any)...)
			}
		}
		if chunk.finish != "" || chunk.finishRaw != "" {
			merged.finish, merged.finishRaw, merged.message = chunk.finish, chunk.finishRaw, chunk.message
		}
		if chunk.usage != [3]int64{} {
			merged.usage = chunk.usage
		}
	}
	response := merged.buildChunk()
	if len(parts) > 0 {
		response["candidates"].([]any)[0].(map[string]any)["content"] = map[string]any{"role": "model", "parts": parts}
	}
	body := buildItem(response)
	switch round.end {
	case "reset":
		return &interruptedBody{data: strings.NewReader(body[:len(body)/2])}
	case "eof":
		return io.NopCloser(strings.NewReader(body[:len(body)/2]))
	case "drop":
		return &interruptedBody{data: strings.NewReader(body)}
	}
	return io.NopCloser(strings.NewReader(body))
}

// parityCall 为假上游收到的一次请求：request 为发往上游的规范请求，raw 为整个请求体，build 为 Build 代理请求体里的 Gemini API 请求（Playground 为 nil）
type parityCall struct {
	request GenerateRequest
	method  string
	raw     string
	build   map[string]json.RawMessage
}

// parityUpstream 按调用顺序返回 rounds（按收到的方法渲染成对应通道的响应）；literal 为照写好的原样返回，否则模拟听话的模型（见 obeyed）；errs 中同一
// 下标非空时这次发送以该错误失败（记下请求）
type parityUpstream struct {
	mu      sync.Mutex
	rounds  []parityRound
	literal bool
	errs    map[int]error
	calls   []parityCall
}

func (upstream *parityUpstream) DoProtected(_ context.Context, request GenerateRequest, rpc RPCRequest) (*RPCResponse, error) {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	call := parityCall{request: request, method: rpc.Method, raw: string(rpc.Body)}
	if rpc.Method != "GenerateContent" {
		var wire []any
		if err := json.Unmarshal(rpc.Body, &wire); err != nil {
			return nil, err
		}
		body, _ := wire[1].(string)
		if err := json.Unmarshal([]byte(body), &call.build); err != nil {
			return nil, err
		}
	}
	index := len(upstream.calls)
	upstream.calls = append(upstream.calls, call)
	if err := upstream.errs[index]; err != nil {
		return nil, err
	}
	if index >= len(upstream.rounds) {
		return nil, fmt.Errorf("测试上游没有第 %d 次的响应", index+1)
	}
	round := upstream.rounds[index]
	if round.fail != nil {
		return nil, round.fail
	}
	if !upstream.literal && strings.Contains(string(rpc.Body), "Completion marker:") {
		round = round.obeyed()
	}
	body := round.emptyBody()
	switch {
	case body != nil:
	case rpc.Method == "GenerateContent":
		body = round.playground()
	case rpc.Method == buildProxyStreamedMethod:
		body = round.buildStream()
	default:
		body = round.buildUnary()
	}
	return &RPCResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: body}, nil
}

func (upstream *parityUpstream) snapshot() []parityCall {
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	return slices.Clone(upstream.calls)
}

// parityChannels 为三个通道：Playground、Build 流式、Build 单次调用
var parityChannels = []string{"playground", "build", "build-unary"}

// parityModel 返回情形用的模型：单轮上限 8192（extend 时为 100，配合总上限 356 发延长轮），支持函数调用；单次调用时为只限付费权益的模型
func parityModel(channel string, extend bool) (Model, GenerationDefaults) {
	limit := int64(8192)
	if extend {
		limit = 100
	}
	model := Model{
		ID: "parity-test", Methods: []string{"generateContent"}, InputTokenLimit: 1048576, OutputTokenLimit: limit,
		Capabilities: map[string]bool{"chat_model": true, "function_declarations": true},
	}
	if channel == "build-unary" {
		model.AccessModes = []int64{int64(BenefitTierUltra)}
	}
	return model, GenerationDefaults{MaxOutputTokens: limit}
}

// parityRunResult 为一次运行的结果（notes 为 WARN 说明，infos 为 INFO 说明，client 为发送用的 Client：核对包裹暂停记忆）
type parityRunResult struct {
	events   []Event
	calls    []parityCall
	progress []ContinuationProgress
	notes    *noteRecorder
	infos    *infoRecorder
	client   *Client
}

// parityRun 在 channel 上发送请求（modify 调整请求），返回事件、假上游收到的请求与续写进度
func parityRun(t *testing.T, channel string, rounds []parityRound, literal, extend bool, modify func(*GenerateRequest)) parityRunResult {
	t.Helper()
	upstream := &parityUpstream{rounds: rounds, literal: literal}
	model, defaults := parityModel(channel, extend)
	client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
	if err != nil {
		t.Fatal(err)
	}
	client.catalogs[longTestAccount] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: defaults}}}
	request := longRequest(model.ID, true)
	if extend {
		request.LongOutputDefaultTokens = 356
	} else {
		request.LongOutputDefaultTokens = 8192
	}
	if modify != nil {
		modify(&request)
	}
	notes, infos := &noteRecorder{}, &infoRecorder{}
	ctx := variantContext(ContextWithRegenerationBudget(infos.context(notes.context(context.Background())), NewRegenerationBudget()))
	if channel != "playground" {
		ctx = ContextWithAccountLease(ctx, &AccountLease{channel: ChannelBuild, account: &Account{ID: longTestAccount}})
	}
	var mu sync.Mutex
	var progress []ContinuationProgress
	ctx = ContextWithContinuationObserver(ctx, func(item ContinuationProgress) {
		mu.Lock()
		progress = append(progress, item)
		mu.Unlock()
	})
	events, err := client.Generate(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	got := longCollect(t, events)
	calls := upstream.snapshot()
	for _, call := range calls {
		if want := map[string]string{"playground": "GenerateContent", "build": buildProxyStreamedMethod, "build-unary": buildProxyUnaryMethod}[channel]; call.method != want {
			t.Fatalf("%s：发送方法 %s，期望 %s", channel, call.method, want)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	return parityRunResult{events: got, calls: calls, progress: slices.Clone(progress), notes: notes, infos: infos, client: client}
}

// parityExpect 为一个情形的期望（三个通道相同；build 不为 nil 时 Build 的两个通道按它，unary 不为 nil 时单次调用按它）：stop 不为空时核对最终结果的
// 停止原因；breaks 大于 0 时核对“回答已完整，之后读流中断，按正常完成”的 WARN 恰好这么多行，且方法为这个通道的方法
type parityExpect struct {
	calls                  int
	text, finish, provider string
	recovery, result, stop string
	trailerSeen            bool
	breaks                 int
}

// parityCase 为一个情形：rounds 为各次发送的上游响应；literal 为照原样返回（不模拟听话的模型写结束标记）；extend 为可延长的计划（单轮上限 100、
// 总上限 356）；noUnary 为单次调用不适用（流尾状态、帧形态比较需要多个 chunk）；check 另外核对各轮请求
type parityCase struct {
	name            string
	rounds          []parityRound
	literal, extend bool
	noUnary         bool
	modify          func(*GenerateRequest)
	want            parityExpect
	build, unary    *parityExpect
	check           func(t *testing.T, channel string, result parityRunResult)
}

// runParityCases 按三个通道跑各个情形并核对期望
func runParityCases(t *testing.T, cases []parityCase) {
	t.Helper()
	for _, test := range cases {
		for _, channel := range parityChannels {
			if channel == "build-unary" && test.noUnary {
				continue
			}
			t.Run(test.name+"/"+channel, func(t *testing.T) {
				result := parityRun(t, channel, test.rounds, test.literal, test.extend, test.modify)
				want := test.want
				if channel != "playground" && test.build != nil {
					want = *test.build
				}
				if channel == "build-unary" && test.unary != nil {
					want = *test.unary
				}
				summary, finish, outcome := summarizeLong(result.events), rescueFinish(result.events), rescueResult(result.progress)
				if len(result.calls) != want.calls || summary.text != want.text || len(summary.errs) != 0 || len(summary.finishes) != 1 ||
					finish.FinishReason != want.finish || finish.ProviderReason != want.provider || outcome.Recovery != want.recovery ||
					want.result != "" && outcome.Result != want.result ||
					(finish.CompletedTrailer != nil) != want.trailerSeen || len(summary.usages) != 1 {
					t.Fatalf("发送 %d 次（期望 %d），正文 %q（期望 %q），结束 %+v（期望 %s/%s），结果 %+v（期望 %q），错误 %v，用量 %d 份",
						len(result.calls), want.calls, summary.text, want.text, finish, want.finish, want.provider, outcome, want.recovery,
						summary.errs, len(summary.usages))
				}
				if want.stop != "" && outcome.Stop != want.stop {
					t.Fatalf("停止原因 %q，期望 %q", outcome.Stop, want.stop)
				}
				if want.breaks > 0 {
					method := map[string]string{"playground": gcMethod, "build": buildProxyStreamedMethod, "build-unary": buildProxyUnaryMethod}[channel]
					if result.notes.count(streamBreakNote) != want.breaks || result.notes.count(streamBreakNote+" | 方法="+method+" | 情形=完成帧之后") != want.breaks {
						t.Fatalf("“%s”应写 %d 行（方法=%s）：%q", streamBreakNote, want.breaks, method, result.notes.notes)
					}
				}
				if test.check != nil {
					test.check(t, channel, result)
				}
			})
		}
	}
}

// lastContents 返回一次请求的最后 n 条消息的角色与正文（正文只取文字 part 拼接）
func lastContents(request GenerateRequest, n int) []string {
	var out []string
	for _, content := range request.Contents[max(0, len(request.Contents)-n):] {
		var text strings.Builder
		for _, part := range content.Parts {
			text.WriteString(part.Text)
		}
		out = append(out, string(content.Role)+":"+text.String())
	}
	return out
}

// TestBuildRescueParity 第 2 步测试矩阵在 Playground、Build 流式与单次调用上各跑一遍，期望相同：断流（流结束前没有完成帧、连接重置、流尾 500）断点
// 续写，第 2 轮请求末尾是逐字等于已写正文的模型轮加续写提示（带结束标记的一句），思考降到最低，输出上限为剩余额度；流尾 504 续写 1 轮、这一轮输出上限
// 减半（不低于 4096）；other 异常结束续写（不加工具说明）；工具类原因续写并在系统指令末尾加工具说明；MALFORMED_RESPONSE 交出后续写恰好 1 轮、再出现按
// max_tokens + malformed_response；只有思考就写到上限时不带模型轮重发；写到单轮上限发延长轮；同因护栏；本轮有函数调用不续写；结束标记删掉，缺标记时
// 发一轮核对（只回标记按 stop），核对后仍缺按 stop
func TestBuildRescueParity(t *testing.T) {
	prompt := ContinuationPrompt + " " + endMarkerContinuationSentence
	// longSecond 为救援轮新增的正文，超过“同一位置反复断”的 64 字节
	longSecond := strings.Repeat("第二段写得更长一些。", 3)
	breakCheck := func(t *testing.T, channel string, result parityRunResult) {
		t.Helper()
		second := result.calls[1].request
		if got := lastContents(second, 2); !slices.Equal(got, []string{"assistant:第一段", "user:" + prompt}) {
			t.Fatalf("第 2 轮末尾 = %q", got)
		}
		if second.Config.ReasoningEffort != "minimal" || second.Config.MaxOutputTokens == nil || *second.Config.MaxOutputTokens != 8192-5 || second.toolHint != "" {
			t.Fatalf("第 2 轮：思考 %q、上限 %v、工具说明 %q", second.Config.ReasoningEffort, second.Config.MaxOutputTokens, second.toolHint)
		}
		if channel != "playground" {
			// Build 的救援轮按 Gemini API 格式编码：contents 末尾为模型轮与用户续写提示，系统指令带结束标记规则，输出上限与思考照这一轮
			var contents []map[string]any
			_ = json.Unmarshal(result.calls[1].build["contents"], &contents)
			var config map[string]any
			_ = json.Unmarshal(result.calls[1].build["generationConfig"], &config)
			tail := contents[len(contents)-2:]
			if tail[0]["role"] != "model" || tail[1]["role"] != "user" || !strings.Contains(string(result.calls[1].build["systemInstruction"]), "Completion marker:") ||
				config["maxOutputTokens"] != float64(8192-5) {
				t.Fatalf("Build 第 2 轮请求：contents 末尾 %v，systemInstruction %s，generationConfig %v", tail, result.calls[1].build["systemInstruction"], config)
			}
		}
	}
	hintCheck := func(t *testing.T, channel string, result parityRunResult) {
		t.Helper()
		if hint := result.calls[1].request.toolHint; !strings.Contains(hint, toolUnavailableHint) {
			t.Fatalf("工具类原因的续写轮应加工具说明，得到 %q", hint)
		}
		if channel != "playground" && !strings.Contains(string(result.calls[1].build["systemInstruction"]), jsonEscaped(toolUnavailableHint)) {
			t.Fatalf("Build 续写轮的系统指令应带工具说明：%s", result.calls[1].build["systemInstruction"])
		}
	}
	// timeoutCheck 为流尾 504 之后的续写轮：输出上限为剩余额度减半、不低于 4096（8192 − 5 减半为 4093，取 4096）
	timeoutCheck := func(t *testing.T, channel string, result parityRunResult) {
		t.Helper()
		if limit := result.calls[1].request.Config.MaxOutputTokens; limit == nil || *limit != 4096 {
			t.Fatalf("504 之后第 2 轮的输出上限 = %v，期望 4096", limit)
		}
		if channel != "playground" {
			var config map[string]any
			_ = json.Unmarshal(result.calls[1].build["generationConfig"], &config)
			if config["maxOutputTokens"] != float64(4096) {
				t.Fatalf("Build 第 2 轮 generationConfig = %v", config)
			}
		}
	}
	noHint := func(t *testing.T, channel string, result parityRunResult) {
		t.Helper()
		for index, call := range result.calls[1:] {
			if call.request.toolHint != "" {
				t.Fatalf("第 %d 轮不应加工具说明：%q", index+2, call.request.toolHint)
			}
		}
	}
	runParityCases(t, []parityCase{
		{name: "断流续写", rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}}},
			want: parityExpect{calls: 2, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted"}, check: breakCheck},
		{name: "响应列表没有闭合就干净结束续写", rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}, end: "eof"}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}}},
			want: parityExpect{calls: 2, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted"},
			// 单次调用的响应写到一半就干净结束时这一轮什么都没交出：与 Playground 第一轮还没收到内容就断开一样，交回 Generate 同账号重新生成
			unary: &parityExpect{calls: 2, text: "第二段", finish: "stop"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				t.Helper()
				if channel == "build-unary" {
					return
				}
				breakCheck(t, channel, result)
				// 第 1 轮按流中断（帧间 EOF，上游干净收流）结束，与 Playground 同一口径（原先 Build 落到协议错误、不续写）
				if ends := roundEnds(result.progress); len(ends) == 0 || ends[0].RoundFinish != "流中断（帧间 EOF（上游干净收流））" {
					t.Fatalf("第 1 轮结束 = %+v", ends)
				}
			}},
		{name: "连接重置续写", rounds: []parityRound{
			{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText(longSecond)}, end: "reset"}, {chunks: []parityChunk{pText("第三段"), pFinish("STOP")}},
		},
			want: parityExpect{calls: 3, text: "第一段" + longSecond + "第三段", finish: "stop", recovery: "recovered:interrupted,interrupted"},
			// 单次调用的响应读到一半时这一轮什么都没交出：救援轮没有写出正文，同一轮原样再发一次（标志 break_retry）
			unary: &parityExpect{calls: 3, text: "第一段第三段", finish: "stop", recovery: "recovered:interrupted,interrupted;break_retry"}},
		{name: "流尾 500 续写", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}, end: "trailer:13"}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}}},
			want: parityExpect{calls: 2, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted"}, check: breakCheck},
		{name: "流尾 504 续写 1 轮", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}, end: "trailer:4"}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}}},
			want: parityExpect{calls: 2, text: "第一段第二段", finish: "stop", recovery: "recovered:timeout"}, check: timeoutCheck},
		{name: "other 异常结束续写", rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pFinish("OTHER")}}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}}},
			want: parityExpect{calls: 2, text: "第一段第二段", finish: "stop", recovery: "recovered:other"}, check: noHint},
		{name: "工具类原因续写加工具说明", rounds: []parityRound{
			{chunks: []parityChunk{pText("第一段"), pFinish("MALFORMED_FUNCTION_CALL")}}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "第一段第二段", finish: "stop", recovery: "recovered:malformed;hint"}, check: hintCheck},
		{name: "MALFORMED_RESPONSE 续写 1 轮", rounds: []parityRound{
			{chunks: []parityChunk{pText("第一段"), pFinish("MALFORMED_RESPONSE")}}, {chunks: []parityChunk{pText("第二段"), pFinish("MALFORMED_RESPONSE")}},
			{chunks: []parityChunk{pText("不应发出"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "第一段第二段", finish: "max_tokens", provider: ProviderReasonMalformedResponse,
			recovery: "partial:malformed_response,malformed_response;same_cause"}, check: noHint},
		{name: "思考耗尽重发", rounds: []parityRound{{chunks: []parityChunk{pThought("想一想"), pFinish("MAX_TOKENS")}}, {chunks: []parityChunk{pText("写出正文。"), pFinish("STOP")}}},
			want: parityExpect{calls: 2, text: "写出正文。", finish: "stop", recovery: "recovered:thought_only"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				second := result.calls[1].request
				if len(second.Contents) != 1 || second.Config.ReasoningEffort != "minimal" {
					t.Fatalf("思考耗尽重发应不带模型轮、思考降到最低：%q %q", lastContents(second, 3), second.Config.ReasoningEffort)
				}
			}},
		{name: "写到单轮上限发延长轮", extend: true, rounds: []parityRound{
			{chunks: []parityChunk{{text: "第一轮", usage: [3]int64{10, 100, 110}}, {finish: "MAX_TOKENS", usage: [3]int64{10, 100, 110}}}},
			{chunks: []parityChunk{{text: "第二轮", usage: [3]int64{10, 20, 30}}, {finish: "STOP", usage: [3]int64{10, 20, 30}}}},
		}, want: parityExpect{calls: 2, text: "第一轮第二轮", finish: "stop", recovery: "extended:extend"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				if limit := result.calls[1].request.Config.MaxOutputTokens; limit == nil || *limit != 100 {
					t.Fatalf("延长轮的输出上限 = %v，期望 100", limit)
				}
			}},
		{name: "同因护栏", rounds: []parityRound{
			{chunks: []parityChunk{pText("第一段"), pFinish("OTHER")}}, {chunks: []parityChunk{pText("第二段"), pFinish("OTHER")}}, {chunks: []parityChunk{pText("不应发出"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "第一段第二段", finish: "max_tokens", provider: "other", recovery: "partial:other,other;same_cause"}},
		{name: "本轮有函数调用不续写", modify: func(request *GenerateRequest) { request.Tools = guardTools("auto", "", false) },
			rounds: []parityRound{{chunks: []parityChunk{pText("先说明"), {call: guardFunction, usage: [3]int64{10, 5, 15}}}}},
			want:   parityExpect{calls: 1, text: "先说明", finish: "stop"}},
		{name: "结束标记删掉", rounds: []parityRound{{chunks: []parityChunk{pText("完整的回答。"), pFinish("STOP")}}},
			want: parityExpect{calls: 1, text: "完整的回答。", finish: "stop"}},
		{name: "缺标记发核对轮", literal: true, rounds: []parityRound{
			{chunks: []parityChunk{pText("完整的回答。"), pFinish("STOP")}}, {chunks: []parityChunk{pText("[[END]]"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "完整的回答。", finish: "stop", recovery: "recovered:marker"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				if got := lastContents(result.calls[1].request, 2); !slices.Equal(got, []string{"assistant:完整的回答。", "user:" + MarkerCheckPrompt}) {
					t.Fatalf("核对轮末尾 = %q", got)
				}
			}},
		{name: "核对后仍缺标记", literal: true, rounds: []parityRound{
			{chunks: []parityChunk{pText("完整的回答。"), pFinish("STOP")}}, {chunks: []parityChunk{pText("补充一句。"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "完整的回答。补充一句。", finish: "stop", recovery: "recovered:marker"}},
	})
}

// jsonEscaped 返回字符串在 JSON 字符串里的写法（不含引号）
func jsonEscaped(text string) string {
	quoted, _ := json.Marshal(text)
	return string(quoted[1 : len(quoted)-1])
}

// TestBuildRescueParityBlocks 安全必测第 1 条（Build 写法逐个，判定表第 16 行）：safety、recitation、language、blocklist、prohibited_content、spii 与
// 解码器保留的未知名称（Build 为小写原名：new_thing、escalation、pup_limited_disabled、model_armor）在 Playground、Build 流式与单次调用上交出后都
// 断点续写；内容类原因（safety 等）再被拦截时按拦截救援阶梯换写法续写（3.14.6，级 2 补 BlockedContinuationPrompts[0]），非内容类原因与
// ANTI_TRUNCATION_BLOCK_RETRIES=0 时同一拦截原因连续 2 次就停（按 max_tokens + interrupted 结束）。安全必测第 4 条（判定表第 17 行）：救援轮被
// promptFeedback 拦截同样断点续写（这一轮没有新正文不算无进展），同因连续 2 次就停
func TestBuildRescueParityBlocks(t *testing.T) {
	var cases []parityCase
	stopRound := parityRound{chunks: []parityChunk{pText("续写段"), pFinish("STOP")}}
	for _, name := range []string{"SAFETY", "RECITATION", "LANGUAGE", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "NEW_THING", "ESCALATION", "PUP_LIMITED_DISABLED", "MODEL_ARMOR"} {
		reason := strings.ToLower(name)
		cases = append(cases,
			// 第一轮上游拦截：断点续写（判定表第 16 行改为也救）
			parityCase{name: reason + "/第一轮", rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pFinish(name)}}, stopRound},
				want: parityExpect{calls: 2, text: "第一段续写段", finish: "stop", recovery: "recovered:" + reason}},
			// 救援轮上游拦截：继续断点续写
			parityCase{name: reason + "/救援轮", rounds: []parityRound{
				{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText("第二段"), pFinish(name)}}, stopRound,
			}, want: parityExpect{calls: 3, text: "第一段第二段续写段", finish: "stop", recovery: "recovered:interrupted," + reason}},
			// 拦截响应读完之后才断开：照样断点续写，写"回答已完整，之后读流中断"的 WARN
			parityCase{name: reason + "/第一轮拦截后断开", rounds: []parityRound{
				{chunks: []parityChunk{pText("第一段"), pFinish(name)}, end: "drop"}, stopRound,
			}, want: parityExpect{calls: 2, text: "第一段续写段", finish: "stop", recovery: "recovered:" + reason, breaks: 1}},
			parityCase{name: reason + "/救援轮拦截后断开", rounds: []parityRound{
				{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText("第二段"), pFinish(name)}, end: "drop"}, stopRound,
			}, want: parityExpect{calls: 3, text: "第一段第二段续写段", finish: "stop", recovery: "recovered:interrupted," + reason, breaks: 1}},
		)
	}
	// 续写轮又以同一内容类拦截原因结束：按拦截救援阶梯第 2 级换写法续写，三个通道的请求都以 BlockedContinuationPrompts[0] 结尾；被拦的续写轮
	// 句末之后还没交出的残句丢掉（尾部扣住，3.9.1）：“第二段”没有句子边界、整段丢掉，“第二段。半句”只丢“半句”，级 2 的模型轮恰好是客户端已收到的正文
	blockedRounds := []parityRound{
		{chunks: []parityChunk{pText("第一段"), pFinish("SAFETY")}}, {chunks: []parityChunk{pText("第二段"), pFinish("SAFETY")}}, stopRound,
	}
	for _, rollback := range []struct{ second, kept string }{{"第二段", ""}, {"第二段。半句", "第二段。"}} {
		cases = append(cases, parityCase{name: "safety/连续拦截/" + rollback.second, rounds: []parityRound{
			{chunks: []parityChunk{pText("第一段"), pFinish("SAFETY")}}, {chunks: []parityChunk{pText(rollback.second), pFinish("SAFETY")}}, stopRound,
		}, want: parityExpect{calls: 3, text: "第一段" + rollback.kept + "续写段", finish: "stop", recovery: "recovered:safety,safety;rollback,block_rewrite"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				if got := tailUserText(result.calls[1].request); got != markedContinuationPrompt {
					t.Fatalf("%s 级 1 应原样续写: %q", channel, got)
				}
				if got := tailUserText(result.calls[2].request); got != BlockedContinuationPrompts[0]+" "+endMarkerContinuationSentence {
					t.Fatalf("%s 级 2 应换写法: %q", channel, got)
				}
				if got := modelTurnText(result.calls[2].request); got != "第一段"+rollback.kept {
					t.Fatalf("%s 级 2 的模型轮 = %q，期望 %q", channel, got, "第一段"+rollback.kept)
				}
			}})
	}
	// ANTI_TRUNCATION_BLOCK_RETRIES=0（BlockLegacy）与非内容类原因：同因重复就停，保留已写内容，对外按 max_tokens + interrupted
	cases = append(cases, parityCase{name: "safety/连续拦截/legacy", rounds: blockedRounds,
		modify: func(request *GenerateRequest) {
			request.AntiTruncation = &AntiTruncationOptions{MaxRounds: AntiTruncationDefaultRounds, BlockLegacy: true}
		},
		want: parityExpect{calls: 2, text: "第一段第二段", finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: "partial:safety,safety;same_cause",
			stop: "同因重复：safety 连续 2 次"}})
	cases = append(cases, parityCase{name: "language/连续拦截", rounds: []parityRound{
		{chunks: []parityChunk{pText("第一段"), pFinish("LANGUAGE")}}, {chunks: []parityChunk{pText("第二段"), pFinish("LANGUAGE")}}, stopRound,
	}, want: parityExpect{calls: 2, text: "第一段第二段", finish: "max_tokens", provider: ProviderReasonInterrupted,
		recovery: "partial:language,language;same_cause", stop: "同因重复：language 连续 2 次"}})
	// 延长轮上游拦截后断开：判定为断点续写，但剩余额度不足 256 时按体面结束
	cases = append(cases, parityCase{name: "safety/延长轮拦截后断开", extend: true, rounds: []parityRound{
		{chunks: []parityChunk{{text: "第一段", usage: [3]int64{10, 100, 110}}, {finish: "MAX_TOKENS", usage: [3]int64{10, 100, 110}}}},
		{chunks: []parityChunk{{text: "第二段", usage: [3]int64{10, 20, 30}}, {finish: "SAFETY", usage: [3]int64{10, 20, 30}}}, end: "drop"},
		{chunks: []parityChunk{pText("不应发出"), pFinish("STOP")}},
	}, want: parityExpect{calls: 2, text: "第一段第二段", finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: "partial:extend,safety", breaks: 1,
		stop: "剩余输出额度不足 256"}})
	for _, reason := range []string{"OTHER", "BLOCK_REASON_UNSPECIFIED", "SAFETY"} {
		finish := "prompt_" + strings.TrimPrefix(strings.ToLower(reason), "block_reason_")
		// promptFeedback 拦截：断点续写，这一轮没有新正文不算无进展，重发得到正文就救回
		cases = append(cases, parityCase{name: finish, rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {end: "feedback:" + reason}, stopRound},
			want: parityExpect{calls: 3, text: "第一段续写段", finish: "stop", recovery: "recovered:interrupted," + finish}},
			parityCase{name: finish + "/拦截后断开", rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {end: "feedback-drop:" + reason}, stopRound},
				want: parityExpect{calls: 3, text: "第一段续写段", finish: "stop", recovery: "recovered:interrupted," + finish}},
			// 重发又被同一原因拦截：同因重复就停
			parityCase{name: finish + "/连续拦截", rounds: []parityRound{
				{chunks: []parityChunk{pText("第一段")}}, {end: "feedback:" + reason}, {end: "feedback:" + reason}, stopRound,
			}, want: parityExpect{calls: 3, text: "第一段", finish: "max_tokens", provider: ProviderReasonInterrupted,
				recovery: "partial:interrupted," + finish + "," + finish + ";same_cause", stop: "同因重复：" + finish + " 连续 2 次"}})
	}
	runParityCases(t, cases)
}

// TestBuildRescueParityAfterDrop 完整的响应读完之后才断开、结束原因不是 stop（流式为完成 chunk 之后两个值之间断开或干净结束，单次调用为整段响应读完
// 之后读响应体出错）：三个通道都与 Playground 两帧之间读流中断一样按这一轮正常完成（写“回答已完整，之后读流中断”的 WARN，读流错误不挂在结束事件上），
// 再按结束原因走判定表，与不断开时相同——写到单轮上限而总上限已到时如实 max_tokens（不重发、不续写）；总上限未到时发延长轮（判定表第 8 行，不占救援
// 轮数，大预算下连续多轮写到上限之后断开照样一轮接一轮延长，不受“剩余额度不足”与“同一类断流连续 2 次”护栏限制）；只有思考就写到上限之后断开按思考
// 耗尽重发（第 3 行：降到最低思考、不带模型轮，结果 thought_only）；other 异常结束续写，MALFORMED_RESPONSE 续写 1 轮、再出现按 max_tokens +
// malformed_response 结束（同因计数照常）。Build 原先只认 stop：写到上限之后断开按断流续写（受上述护栏限制提前按“没写完”结束），只有思考的不降思考
func TestBuildRescueParityAfterDrop(t *testing.T) {
	limitRound := func(text, end string) parityRound {
		return parityRound{chunks: []parityChunk{{text: text, usage: [3]int64{10, 100, 110}}, {finish: "MAX_TOKENS", usage: [3]int64{10, 100, 110}}}, end: end}
	}
	stopRound := func(text string) parityRound {
		return parityRound{chunks: []parityChunk{{text: text, usage: [3]int64{10, 20, 30}}, {finish: "STOP", usage: [3]int64{10, 20, 30}}}}
	}
	bigBudget := func(request *GenerateRequest) { request.LongOutputDefaultTokens = 100000 }
	noRescue := func(request *GenerateRequest) { request.AntiTruncation = &AntiTruncationOptions{MaxRounds: 0} }
	runParityCases(t, []parityCase{
		{name: "max_tokens 总上限已到后断开", rounds: []parityRound{
			{chunks: []parityChunk{pText("第一段"), pFinish("MAX_TOKENS")}, end: "drop"}, {chunks: []parityChunk{pText("不应发出"), pFinish("STOP")}},
		}, want: parityExpect{calls: 1, text: "第一段", finish: "max_tokens", breaks: 1}},
		{name: "max_tokens 总上限未到后断开发延长轮", extend: true, rounds: []parityRound{limitRound("第一轮", "drop"), stopRound("第二轮"), stopRound("不应发出")},
			want: parityExpect{calls: 2, text: "第一轮第二轮", finish: "stop", recovery: "extended:extend", breaks: 1}},
		// 单次调用的 "eof" 是响应写到一半就结束（另一种情形），这里只看流式
		{name: "max_tokens 总上限未到后干净结束发延长轮", extend: true, noUnary: true, rounds: []parityRound{limitRound("第一轮", "eof"), stopRound("第二轮"), stopRound("不应发出")},
			want: parityExpect{calls: 2, text: "第一轮第二轮", finish: "stop", recovery: "extended:extend", breaks: 1}},
		// 完成 chunk 之后下一块读到一半才断开（不是两个值之间）：三个通道都不按完成处理（只有 stop 才按完成），写到上限之后按断流续写，这里不许发救援轮
		// 就体面结束
		{name: "max_tokens 后下一块读到一半断开不按完成", extend: true, noUnary: true, modify: noRescue, rounds: []parityRound{limitRound("第一轮", "cut"), stopRound("不应发出")},
			want: parityExpect{calls: 1, text: "第一轮", finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: "partial:interrupted",
				stop: "救援轮数已用完（0）"}},
		{name: "大预算下连续 max_tokens 后断开", extend: true, modify: bigBudget, rounds: []parityRound{
			limitRound("第一轮", "drop"), limitRound("第二轮", "drop"), limitRound("第三轮", "drop"), stopRound("第四轮"), stopRound("不应发出"),
		}, want: parityExpect{calls: 4, text: "第一轮第二轮第三轮第四轮", finish: "stop", recovery: "extended:extend,extend,extend", breaks: 3}},
		{name: "只有思考的 max_tokens 后断开按思考耗尽重发", rounds: []parityRound{
			{chunks: []parityChunk{pThought("想一想"), pFinish("MAX_TOKENS")}, end: "drop"},
			{chunks: []parityChunk{pText("写出正文。"), pFinish("STOP")}}, {chunks: []parityChunk{pText("不应发出"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "写出正文。", finish: "stop", recovery: "recovered:thought_only", breaks: 1},
			check: func(t *testing.T, channel string, result parityRunResult) {
				t.Helper()
				first, second := result.calls[0].request, result.calls[1].request
				if second.Config.ReasoningEffort != "minimal" || len(second.Contents) != len(first.Contents) {
					t.Fatalf("思考耗尽重发应降到最低思考、不带模型轮：思考 %q，消息 %d 条（第一轮 %d 条）", second.Config.ReasoningEffort,
						len(second.Contents), len(first.Contents))
				}
			}},
		{name: "other 后断开", rounds: []parityRound{
			{chunks: []parityChunk{pText("第一段"), pFinish("OTHER")}, end: "drop"}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "第一段第二段", finish: "stop", recovery: "recovered:other", breaks: 1}},
		{name: "MALFORMED_RESPONSE 后断开", rounds: []parityRound{
			{chunks: []parityChunk{pText("第一段"), pFinish("MALFORMED_RESPONSE")}, end: "drop"},
			{chunks: []parityChunk{pText("第二段"), pFinish("MALFORMED_RESPONSE")}, end: "drop"},
			{chunks: []parityChunk{pText("不应发出"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "第一段第二段", finish: "max_tokens", provider: ProviderReasonMalformedResponse,
			recovery: "partial:malformed_response,malformed_response;same_cause", breaks: 2}},
	})
}

// TestBuildRescueParityStartBreak 一轮的响应体零字节就断开（连接重置、浏览器无回应即等待首个响应块超时、干净结束）：三个通道相同。Build 流式原先在开头的
// 左括号读流出错时报不带原错误的“根值不是数组”，续写循环判为“协议解析错误”、不续写：延长轮不受“无进展”护栏约束，零字节断开就按 max_tokens +
// interrupted 交出半截；现在与 Playground 读根括号出错一样带原错误，按连接重置（interrupted）、浏览器无回应（stall，每请求最多 1 轮）断点续写。救援轮
// 零字节断开三个通道都把同一轮原样再发（标志 break_retry），再以同一类断流结束时按“无进展”结束，触发码照原错误写。
// 第一轮零字节（还没交出内容）三个通道都交回 Generate 同账号重发
func TestBuildRescueParityStartBreak(t *testing.T) {
	limitRound := parityRound{chunks: []parityChunk{{text: "第一轮", usage: [3]int64{10, 100, 110}}, {finish: "MAX_TOKENS", usage: [3]int64{10, 100, 110}}}}
	stopRound := func(text string) parityRound {
		return parityRound{chunks: []parityChunk{{text: text, usage: [3]int64{10, 20, 30}}, {finish: "STOP", usage: [3]int64{10, 20, 30}}}}
	}
	bigBudget := func(request *GenerateRequest) { request.LongOutputDefaultTokens = 100000 }
	noProgress := "无进展（救援轮没有新的正文）"
	runParityCases(t, []parityCase{
		{name: "延长轮零字节连接重置", extend: true, modify: bigBudget, rounds: []parityRound{limitRound, {end: "empty:reset"}, stopRound("第二轮"), stopRound("不应发出")},
			want: parityExpect{calls: 3, text: "第一轮第二轮", finish: "stop", recovery: "recovered:extend,interrupted"}},
		{name: "延长轮零字节浏览器无回应", extend: true, modify: bigBudget, rounds: []parityRound{limitRound, {end: "empty:stall"}, stopRound("第二轮"), stopRound("不应发出")},
			want: parityExpect{calls: 3, text: "第一轮第二轮", finish: "stop", recovery: "recovered:extend,stall"}},
		{name: "延长轮零字节干净结束", extend: true, modify: bigBudget, rounds: []parityRound{limitRound, {end: "empty:eof"}, stopRound("第二轮"), stopRound("不应发出")},
			want: parityExpect{calls: 3, text: "第一轮第二轮", finish: "stop", recovery: "recovered:extend,interrupted"}},
		{name: "救援轮零字节连接重置", rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {end: "empty:reset"}, stopRound("第二段"), stopRound("不应发出")},
			want: parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted,interrupted;break_retry"}},
		{name: "救援轮零字节浏览器无回应", rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {end: "empty:stall"}, stopRound("第二段"), stopRound("不应发出")},
			want: parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted,stall;break_retry"}},
		{name: "救援轮零字节干净结束", rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {end: "empty:eof"}, stopRound("第二段"), stopRound("不应发出")},
			want: parityExpect{calls: 3, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted,interrupted;break_retry"}},
		{name: "救援轮零字节连接重置 2 次", rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {end: "empty:reset"}, {end: "empty:reset"}, stopRound("不应发出")},
			want: parityExpect{calls: 3, text: "第一段", finish: "max_tokens", provider: ProviderReasonInterrupted,
				recovery: "partial:interrupted,interrupted,interrupted;break_retry", stop: noProgress}},
		{name: "救援轮零字节浏览器无回应 2 次", rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {end: "empty:stall"}, {end: "empty:stall"}, stopRound("不应发出")},
			want: parityExpect{calls: 3, text: "第一段", finish: "max_tokens", provider: ProviderReasonInterrupted,
				recovery: "partial:interrupted,stall,stall;break_retry", stop: noProgress}},
		{name: "第一轮零字节连接重置", rounds: []parityRound{{end: "empty:reset"}, stopRound("第一段"), stopRound("不应发出")},
			want: parityExpect{calls: 2, text: "第一段", finish: "stop"}},
		{name: "第一轮零字节干净结束", rounds: []parityRound{{end: "empty:eof"}, stopRound("第一段"), stopRound("不应发出")},
			want: parityExpect{calls: 2, text: "第一段", finish: "stop"}},
	})
}

// TestBuildRescueUnreadableFinish 判定表第 16 行（Build 写法）：续写循环里 finishReason 不是字符串时（proto3 JSON 对未知的枚举值写成整数，也可能是对象、
// 数组、布尔）：数字按编号换算（与 Playground 是同一个枚举：3 为 safety，未知编号为 provider_<n>，改为断点续写），读不出的
// 按 unspecified 如实结束（结束事件带 FinishUnreadable）。三个通道相同
func TestBuildRescueUnreadableFinish(t *testing.T) {
	var cases []parityCase
	stopRound := parityRound{chunks: []parityChunk{pText("续写段"), pFinish("STOP")}}
	for _, test := range []struct{ raw, finish string }{
		{raw: "3", finish: "safety"}, {raw: "99", finish: "provider_99"}, {raw: `{"x":1}`, finish: "unspecified"}, {raw: "[1]", finish: "unspecified"},
		{raw: "true", finish: "unspecified"},
	} {
		unreadable := test.finish == "unspecified"
		check := func(t *testing.T, channel string, result parityRunResult) {
			t.Helper()
			if finish := rescueFinish(result.events); finish.FinishUnreadable != unreadable {
				t.Fatalf("结束事件的 FinishUnreadable = %v，期望 %v", finish.FinishUnreadable, unreadable)
			}
		}
		if unreadable {
			// 读不出的结束原因（对象、数组、布尔）：仍按 unspecified 如实结束（FinishUnreadable），不续写
			cases = append(cases,
				parityCase{name: test.raw + "/延长轮", extend: true, rounds: []parityRound{
					{chunks: []parityChunk{{text: "第一段", usage: [3]int64{10, 100, 110}}, {finish: "MAX_TOKENS", usage: [3]int64{10, 100, 110}}}},
					{chunks: []parityChunk{{text: "第二段", usage: [3]int64{10, 20, 30}}, {finishRaw: test.raw, usage: [3]int64{10, 20, 30}}}},
					{chunks: []parityChunk{pText("不应发出"), pFinish("STOP")}},
				}, want: parityExpect{calls: 2, text: "第一段第二段", finish: test.finish, recovery: "blocked:extend"}, check: check},
				parityCase{name: test.raw + "/救援轮", rounds: []parityRound{
					{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText("第二段"), {finishRaw: test.raw, usage: [3]int64{10, 5, 15}}}},
					{chunks: []parityChunk{pText("不应发出"), pFinish("STOP")}},
				}, want: parityExpect{calls: 2, text: "第一段第二段", finish: test.finish, recovery: "blocked:interrupted"}, check: check},
			)
			afterDrop := parityExpect{calls: 2, text: "第一段第二段", finish: test.finish, recovery: "blocked:interrupted", trailerSeen: true}
			cases = append(cases, parityCase{name: test.raw + "/救援轮后断开", rounds: []parityRound{
				{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText("第二段"), {finishRaw: test.raw, usage: [3]int64{10, 5, 15}}}, end: "drop"},
				{chunks: []parityChunk{pText("不应发出"), pFinish("STOP")}},
			}, want: afterDrop, check: func(t *testing.T, channel string, result parityRunResult) {
				t.Helper()
				check(t, channel, result)
				if result.notes.count(streamBreakNote) != 0 {
					t.Fatalf("读不出的结束原因之后断开不应按正常完成：%q", result.notes.notes)
				}
			}})
		} else {
			// 数字换算出的编号（3→safety、99→provider_99）：断点续写，但延长轮总额度 300 tokens 不够第 3 轮（<256），按体面结束（对外为 interrupted，
			// 不写拦截原因）
			cases = append(cases,
				parityCase{name: test.raw + "/延长轮", extend: true, rounds: []parityRound{
					{chunks: []parityChunk{{text: "第一段", usage: [3]int64{10, 100, 110}}, {finish: "MAX_TOKENS", usage: [3]int64{10, 100, 110}}}},
					{chunks: []parityChunk{{text: "第二段", usage: [3]int64{10, 20, 30}}, {finishRaw: test.raw, usage: [3]int64{10, 20, 30}}}},
					{chunks: []parityChunk{{text: "续写段", usage: [3]int64{10, 20, 30}}, {finish: "STOP", usage: [3]int64{10, 20, 30}}}},
				}, want: parityExpect{calls: 2, text: "第一段第二段", finish: "max_tokens", provider: ProviderReasonInterrupted, recovery: "partial:extend," + test.finish,
					stop: "剩余输出额度不足 256"}, check: check},
				parityCase{name: test.raw + "/救援轮", rounds: []parityRound{
					{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText("第二段"), {finishRaw: test.raw, usage: [3]int64{10, 5, 15}}}},
					stopRound,
				}, want: parityExpect{calls: 3, text: "第一段第二段续写段", finish: "stop", recovery: "recovered:interrupted," + test.finish}, check: check},
			)
			// 之后断开：能换算出编号的按正常完成（写 WARN），再断点续写
			cases = append(cases, parityCase{name: test.raw + "/救援轮后断开", rounds: []parityRound{
				{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText("第二段"), {finishRaw: test.raw, usage: [3]int64{10, 5, 15}}}, end: "drop"},
				stopRound,
			}, want: parityExpect{calls: 3, text: "第一段第二段续写段", finish: "stop", recovery: "recovered:interrupted," + test.finish, breaks: 1}, check: check})
		}
	}
	runParityCases(t, cases)
	// 中断记录的结束原因：数字换算出的写原编号（未知编号 99 换算成 provider_99，与 Playground 一样写 provider_99(99)），读不出的与 Playground 补出的
	// unspecified 一样不写编号
	for _, test := range []struct {
		raw, cause string
		code       int64
	}{{raw: "3", cause: "safety", code: 3}, {raw: "99", cause: "provider_99", code: 99}, {raw: `{"x":1}`, cause: "unspecified", code: -1}} {
		decoder := &buildRoundDecoder{BuildStreamDecoder: &BuildStreamDecoder{lenientFinish: true}}
		events, err := decoder.Decode([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"正文"}]},"finishReason":` + test.raw + `}]}`))
		if err != nil || len(events) == 0 || events[len(events)-1].Kind != EventFinish {
			t.Fatalf("%s：事件 %+v，错误 %v", test.raw, events, err)
		}
		finish := events[len(events)-1]
		if cause, code := generationCause(context.Background(), nil, decoder, &finish); cause != test.cause || code != test.code {
			t.Fatalf("%s：中断记录的结束原因 = %s(%d)，期望 %s(%d)", test.raw, cause, code, test.cause, test.code)
		}
	}
}

// TestBuildRescueTypeMismatch Build 续写循环里 chunk 的字段类型不符（finishReason 之外，如用量写成字符串）是确定性的格式不符：不按读流出错续写，按错误
// 体面结束（max_tokens + interrupted），只发 2 次。普通请求（没有续写计划的解码器）照旧按协议错误中止：finishReason 不是字符串、用量类型不符都交回
// 带 *json.UnmarshalTypeError 的协议证据错误，写法不变
func TestBuildRescueTypeMismatch(t *testing.T) {
	bad := `{"candidates":[{"content":{"role":"model","parts":[{"text":"第二段"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":"abc","totalTokenCount":15}}`
	for _, channel := range []string{"build", "build-unary"} {
		result := parityRun(t, channel, []parityRound{
			{chunks: []parityChunk{pText("第一段")}}, {build: bad}, {chunks: []parityChunk{pText("不应发出"), pFinish("STOP")}},
		}, false, false, nil)
		summary, finish, outcome := summarizeLong(result.events), rescueFinish(result.events), rescueResult(result.progress)
		if len(result.calls) != 2 || summary.text != "第一段" || finish.FinishReason != "max_tokens" || finish.ProviderReason != ProviderReasonInterrupted ||
			outcome.Stop != "协议解析错误（JSON 类型不符）" || outcome.Recovery != "partial:interrupted,interrupted" {
			t.Fatalf("%s：发送 %d 次，正文 %q，结束 %s/%s，进度 %+v", channel, len(result.calls), summary.text, finish.FinishReason, finish.ProviderReason, result.progress)
		}
	}
	unreadable := `{"candidates":[{"content":{"role":"model","parts":[{"text":"正文"}]},"finishReason":99}]}`
	for _, raw := range []string{unreadable, bad} {
		stream := "[[" + buildItem(json.RawMessage(raw)) + "]]"
		err := DecodeBuildStream(strings.NewReader(stream), &BuildStreamDecoder{}, func(Event) error { return nil })
		var evidence *ProtocolEvidenceError
		var mismatch *json.UnmarshalTypeError
		if !errors.As(err, &evidence) || evidence.Path != "$chunk" || !errors.As(err, &mismatch) {
			t.Fatalf("普通请求应照旧按协议错误中止：%v", err)
		}
		err = DecodeBuildUnary(strings.NewReader(buildItem(json.RawMessage(raw))), &BuildStreamDecoder{}, func(Event) error { return nil })
		if !errors.As(err, &mismatch) {
			t.Fatalf("普通请求（单次调用）应照旧按协议错误中止：%v", err)
		}
	}
}

// TestBuildRescueParityPolicyFrame 判定表第 21 行（策略提示帧嫌疑）在 Playground 与 Build 流式上相同：本轮最后一个带内容的帧（chunk）缺少前面带内容的
// 都有的用量（usageMetadata）或角色（content.role），随后干净结束、跟 stop（缺标记与标记在结尾各一）、跟 max_tokens（总上限未到）、跟流尾 429 时
// 都不续写、不发延长轮、不核对、不换号，按 max_tokens + policy_frame 结束（partial:policy_frame）；单次调用整段一个 chunk，比较不了
func TestBuildRescueParityPolicyFrame(t *testing.T) {
	noUsage := parityChunk{text: "提示"}
	noRole := parityChunk{text: "提示", usage: [3]int64{10, 5, 15}, noRole: true}
	policy := parityExpect{calls: 1, text: "第一段第二段提示", finish: "max_tokens", provider: ProviderReasonPolicyFrame, recovery: "partial:policy_frame"}
	trailer := policy
	trailer.trailerSeen = false
	runParityCases(t, []parityCase{
		{name: "缺用量后干净结束", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pText("第二段"), noUsage}}}, want: policy},
		{name: "缺角色后干净结束", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pText("第二段"), noRole}}}, want: policy},
		{name: "缺用量后 stop 缺标记", noUnary: true, literal: true, rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pText("第二段"), noUsage, pFinish("STOP")}}}, want: policy},
		{name: "缺用量的标记在结尾后 stop", noUnary: true, literal: true,
			rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pText("第二段"), {text: "提示\n[[END]]"}, pFinish("STOP")}}}, want: policy},
		{name: "缺用量后写到单轮上限不延长", noUnary: true, extend: true, rounds: []parityRound{{chunks: []parityChunk{
			{text: "第一段", usage: [3]int64{10, 30, 40}}, {text: "第二段", usage: [3]int64{10, 60, 70}}, noUsage, {finish: "MAX_TOKENS", usage: [3]int64{10, 100, 110}},
		}}}, want: policy},
		{name: "缺用量后流尾 429", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pText("第二段"), noUsage}, end: "trailer:8"}}, want: trailer,
			check: func(t *testing.T, channel string, result parityRunResult) {
				failed := rescueFailed(result.progress)
				if len(failed) != 1 || failed[0].Err == nil {
					t.Fatalf("流尾 429 应随体面结束交给生成服务处理账号状态（只一次）：%+v", failed)
				}
			}},
	})
}

// TestBuildRescueRoundWire Build 救援轮、标记核对轮与思考耗尽重发的请求按 Gemini API 格式编码（安全必测第 7 条的 Build 写法，流式与单次调用）：
// safetySettings、tools、toolConfig 与第一轮逐字节相同（函数声明带 VALIDATED 的 functionCallingConfig、客户端安全阈值），系统指令在客户端的系统提示
// 之后带结束标记规则；模型的函数调用历史照 Build 现有规则带签名（缺签名补跳过值）；断点续写轮的 contents = 第一轮的 contents + 模型轮（已写正文）
// + 用户续写提示，核对轮末尾为 MarkerCheckPrompt，思考耗尽重发不带模型轮
func TestBuildRescueRoundWire(t *testing.T) {
	setup := func(request *GenerateRequest) {
		request.System = "be helpful"
		request.SafetySettings = []SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "BLOCK_ONLY_HIGH"}}
		tools := guardTools("auto", "", false)
		tools.ToolConfig.Mode = "validated"
		request.Tools = tools
		request.Contents = []Content{
			{Role: RoleUser, Parts: []Part{{Text: "先查一下"}}},
			{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{ID: "call-1", Name: guardFunction, Arguments: json.RawMessage(`{"task":"go"}`)}}}},
			{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{ID: "call-1", Name: guardFunction, Content: json.RawMessage(`{"ok":true}`)}}}},
			{Role: RoleUser, Parts: []Part{{Text: "接着写一篇很长的文章"}}},
		}
	}
	for _, test := range []struct {
		name    string
		rounds  []parityRound
		literal bool
		tail    []string
	}{
		{name: "断点续写", rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}}},
			tail: []string{`{"parts":[{"text":"第一段"}],"role":"model"}`, `{"parts":[{"text":` + jsonQuote(ContinuationPrompt+" "+endMarkerContinuationSentence) + `}],"role":"user"}`}},
		{name: "标记核对", literal: true, rounds: []parityRound{{chunks: []parityChunk{pText("完整的回答。"), pFinish("STOP")}}, {chunks: []parityChunk{pText("[[END]]"), pFinish("STOP")}}},
			tail: []string{`{"parts":[{"text":"完整的回答。"}],"role":"model"}`, `{"parts":[{"text":` + jsonQuote(MarkerCheckPrompt) + `}],"role":"user"}`}},
		{name: "思考耗尽重发", rounds: []parityRound{{chunks: []parityChunk{pThought("想一想"), pFinish("MAX_TOKENS")}}, {chunks: []parityChunk{pText("写出正文。"), pFinish("STOP")}}}},
	} {
		for _, channel := range []string{"build", "build-unary"} {
			result := parityRun(t, channel, test.rounds, test.literal, false, setup)
			if len(result.calls) != 2 || len(summarizeLong(result.events).errs) != 0 {
				t.Fatalf("%s %s：发送 %d 次，事件 %+v", test.name, channel, len(result.calls), result.events)
			}
			first, second := result.calls[0].build, result.calls[1].build
			for _, key := range []string{"safetySettings", "tools", "toolConfig"} {
				if len(first[key]) == 0 || string(first[key]) != string(second[key]) {
					t.Fatalf("%s %s：第 2 轮的 %s 应与第一轮逐字节相同：\n第一轮 %s\n第 2 轮 %s", test.name, channel, key, first[key], second[key])
				}
			}
			if !strings.Contains(string(first["toolConfig"]), `"VALIDATED"`) || !strings.Contains(string(first["contents"]), `"thoughtSignature":"skip_thought_signature_validator"`) {
				t.Fatalf("%s %s：第一轮 toolConfig %s，contents %s", test.name, channel, first["toolConfig"], first["contents"])
			}
			for index, body := range []map[string]json.RawMessage{first, second} {
				system := string(body["systemInstruction"])
				if !strings.Contains(system, "be helpful") || !strings.Contains(system, "Completion marker:") || strings.Index(system, "be helpful") > strings.Index(system, "Completion marker:") {
					t.Fatalf("%s %s：第 %d 轮系统指令应在客户端的系统提示之后带结束标记规则：%s", test.name, channel, index+1, system)
				}
			}
			var firstContents, secondContents []json.RawMessage
			_ = json.Unmarshal(first["contents"], &firstContents)
			_ = json.Unmarshal(second["contents"], &secondContents)
			want := len(firstContents) + len(test.tail)
			if len(secondContents) != want || !slices.EqualFunc(firstContents, secondContents[:len(firstContents)], func(a, b json.RawMessage) bool { return string(a) == string(b) }) {
				t.Fatalf("%s %s：第 2 轮 contents 应为第一轮的 contents 加 %d 条：\n第一轮 %s\n第 2 轮 %s", test.name, channel, len(test.tail), first["contents"], second["contents"])
			}
			for index, tail := range test.tail {
				if got := string(secondContents[len(firstContents)+index]); got != tail {
					t.Fatalf("%s %s：第 2 轮 contents 末尾第 %d 条 = %s，期望 %s", test.name, channel, index+1, got, tail)
				}
			}
		}
	}
}

// TestBuildContinuationPlan Build 通道的续写计划：能力码 91 的模型在 Build 上不建官网续写计划（Build 的编码没有 field 46 与续写 token），按模拟续写
// （Playground 上照旧官网续写）；原生预填充的拒绝记忆按“模型 + 通道”，Build 上被拒过的模型在 Build 上直接补用户消息，Playground 不受影响
func TestBuildContinuationPlan(t *testing.T) {
	_, argon := longArgonModel()
	request := longRequest("argon-test", true)
	if plan, reason := newContinuationPlanFor(request, argon, "argon-test", ChannelPlayground); plan == nil || !plan.official || reason != "" {
		t.Fatalf("Playground 上能力码 91 的模型应建官网续写计划：%+v %q", plan, reason)
	}
	plan, reason := newContinuationPlanFor(request, argon, "argon-test", ChannelBuild)
	if plan == nil || plan.official || reason != "" || plan.roundLimit != argon.MaxOutputTokens {
		t.Fatalf("Build 上应按模拟续写：%+v %q", plan, reason)
	}
	const native = "gemini-3.1-pro-preview"
	plain := GenerationDefaults{MaxOutputTokens: 8192}
	prefillRejections.Delete(prefillRejectionKey(ChannelBuild, native))
	t.Cleanup(func() { prefillRejections.Delete(prefillRejectionKey(ChannelBuild, native)) })
	forgetPrefillRejection(t, native)
	rememberPrefillRejected(ChannelBuild, native, time.Now())
	nativeRequest := longRequest(native, true)
	if plan, _ := newContinuationPlanFor(nativeRequest, plain, native, ChannelBuild); plan == nil || plan.prefill {
		t.Fatalf("Build 上被拒过原生预填充的模型应补用户消息：%+v", plan)
	}
	if plan, _ := newContinuationPlanFor(nativeRequest, plain, native, ChannelPlayground); plan == nil || !plan.prefill {
		t.Fatalf("Playground 的原生预填充不受 Build 上被拒的影响：%+v", plan)
	}
}

// TestBuildPrefillRejectedRemembered 原生预填充被拒的记忆按“模型 + 通道”记（写的一侧，Build 流式与单次调用）：原生预填充名单里的模型经 Build 续写时，
// 救援轮以模型轮结尾发送被上游以 400 拒绝（说明带 model turn），在同一轮内改补用户消息重发、写一行“通道=build”的说明；记进 Build 通道的记忆，
// Playground 通道不受影响（不然 Build 上的一次拒绝会让 Playground 上的 long- 请求也不再用原生预填充）
func TestBuildPrefillRejectedRemembered(t *testing.T) {
	const native = "gemini-3.1-pro-preview"
	for _, channel := range []string{"build", "build-unary"} {
		for _, side := range []Channel{ChannelBuild, ChannelPlayground} {
			prefillRejections.Delete(prefillRejectionKey(side, native))
		}
		t.Cleanup(func() {
			for _, side := range []Channel{ChannelBuild, ChannelPlayground} {
				prefillRejections.Delete(prefillRejectionKey(side, native))
			}
		})
		method := buildProxyStreamedMethod
		if channel == "build-unary" {
			method = buildProxyUnaryMethod
		}
		rejected := &RPCError{Method: method, StatusCode: http.StatusBadRequest, Code: 3, Message: "Requests ending with a model turn are not supported"}
		upstream := &parityUpstream{rounds: []parityRound{
			{chunks: []parityChunk{pText("第一段")}}, {}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}},
		}, errs: map[int]error{1: rejected}}
		model, defaults := parityModel(channel, false)
		model.ID = native
		client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
		if err != nil {
			t.Fatal(err)
		}
		client.catalogs[longTestAccount] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: defaults}}}
		request := longRequest(native, true)
		request.LongOutputDefaultTokens = 8192
		notes := &noteRecorder{}
		ctx := variantContext(ContextWithRegenerationBudget(notes.context(context.Background()), NewRegenerationBudget()))
		ctx = ContextWithAccountLease(ctx, &AccountLease{channel: ChannelBuild, account: &Account{ID: longTestAccount}})
		events, err := client.Generate(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		summary := summarizeLong(longCollect(t, events))
		calls := upstream.snapshot()
		if len(calls) != 3 || summary.text != "第一段第二段" || len(summary.errs) != 0 || !longEndsWithModel(calls[1].request) || !longEndsWithUser(calls[2].request) {
			t.Fatalf("%s：发送 %d 次，正文 %q，错误 %v；第 2 轮应先以模型轮结尾、被拒后在同一轮内补用户消息重发", channel, len(calls), summary.text, summary.errs)
		}
		if !prefillRecentlyRejected(ChannelBuild, native, time.Now()) || prefillRecentlyRejected(ChannelPlayground, native, time.Now()) {
			t.Fatalf("%s：拒绝应只记进 Build 通道的记忆", channel)
		}
		if notes.count("自动续写第 2 轮：上游不接受以模型轮结尾的请求，改回在末尾补用户消息重试一次 | 模型="+native+" | 通道=build") != 1 {
			t.Fatalf("%s：应写一行“通道=build”的说明：%v", channel, notes.notes)
		}
	}
}

// TestBuildRescueCompletedAfterStop 回答已完整后断开在续写循环里同样按完成（Build 流式与单次调用的 long-）：已发过救援轮之后，救援轮的完成 chunk
// stop 之后断开或流尾 429 不再续写，结果为已救回；流尾 429 挂在结束事件上（生成服务照流内错误写冷却）
func TestBuildRescueCompletedAfterStop(t *testing.T) {
	runParityCases(t, []parityCase{
		{name: "救援轮完成后断开", rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}, end: "drop"}},
			want: parityExpect{calls: 2, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted"},
			check: func(t *testing.T, channel string, result parityRunResult) {
				if result.notes.count(streamBreakNote) != 1 || result.notes.count("续写轮次=2") != 1 {
					t.Fatalf("应写一行读流中断按正常完成（续写轮次=2）：%v", result.notes.notes)
				}
			}},
		{name: "救援轮完成后流尾 429", noUnary: true, rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}, end: "trailer:8"}},
			want: parityExpect{calls: 2, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted", trailerSeen: true}},
	})
}

// TestBuildFullOutputHolds Build 上的 full-（第 4 步 at4a 起扣住，at4b 起包裹）：扣住到写完再一次放出，写完之前不放出任何内容事件（第一段 final
// 还原成正文进了扣住缓冲才暂停首事件计时）；请求声明 final、toolConfig 为 ANY + ["final"]、不加结束标记规则，写一行“工具包裹 | 已启用 | 声明=final”
// 与“不加结束标记：本请求用工具包裹”
func TestBuildFullOutputHolds(t *testing.T) {
	reader, writer := io.Pipe()
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){func() (*RPCResponse, error) {
		return &RPCResponse{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {JSONProtobufContentType}}, Body: reader}, nil
	}}}
	infos := &infoRecorder{}
	clock := &fakeFirstEventClock{restartOK: true}
	ctx := buildTestContext(ContextWithFirstEventClock(infos.context(context.Background()), clock))
	events, err := buildTestClient(t, upstream, false).Generate(ctx, buildBreakRequest("full-"))
	if err != nil {
		t.Fatal(err)
	}
	final := func(content string, more bool) string {
		return buildPlainChunk(fmt.Sprintf(`{"functionCall":{"name":"final","args":{"content":%s,"more":%t}}}`, jsonQuote(content), more), "")
	}
	if _, err := io.WriteString(writer, "[["+buildPlainItems(final("第一段，", true))+","); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "扣住开始时暂停首事件计时", func() bool { return clock.pauses.Load() == 1 })
	select {
	case event := <-events:
		t.Fatalf("写完之前不应放出任何事件: %+v", event)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := io.WriteString(writer, buildPlainItems(final("第二段。", false), buildStopChunk())+"]]"); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	got := longCollect(t, events)
	if kinds := fmt.Sprint(rescueKinds(got)); kinds != "[text text usage finish]" || summarizeLong(got).text != "第一段，\n\n第二段。" || rescueFinish(got).FinishReason != "stop" {
		t.Fatalf("事件 = %s，汇总 = %+v", kinds, summarizeLong(got))
	}
	upstream.mu.Lock()
	body := upstream.bodies[0]
	upstream.mu.Unlock()
	if strings.Contains(body, "Completion marker:") || !strings.Contains(body, `\"name\":\"final\"`) ||
		!strings.Contains(body, `\"functionCallingConfig\":{\"allowedFunctionNames\":[\"final\"],\"mode\":\"ANY\"}`) {
		t.Fatalf("Build 上的 full- 应包裹（ANY + [\"final\"]）、不加结束标记：%.900s", body)
	}
	if got := infos.matching("工具包裹 | 已启用"); !slices.Equal(got, []string{wrapEnabledInfo}) || len(infos.matching(wrapSkippedInfo)) != 0 ||
		len(infos.matching("抗截断 | 不加结束标记：本请求用工具包裹")) != 1 {
		t.Fatalf("日志 = %q / %q", got, infos.matching("结束标记"))
	}
}

// TestBuildFullOutputParity Build 上的 full- 与 Playground 不包裹的 full-（tool_choice=none）相同（流式与单次调用）：第一轮断流后续写补好，连同用量与
// 一个结束一次交出；流尾 504 续写 1 轮，续写轮再 504 救不回时交出已写内容、按 max_tokens + interrupted 结束；上游拦截断点续写；结尾的结束标记删掉，缺标记时发核对轮
func TestBuildFullOutputParity(t *testing.T) {
	// tool_choice=none 的 full- 在 Playground 上同样不包裹、改用结束标记（3.6.2 第 4 条），三个通道的判定相同
	full := func(request *GenerateRequest) {
		request.LongOutput, request.FullOutput = false, true
		request.Tools.ToolConfig.Mode = "none"
	}
	runParityCases(t, []parityCase{
		{name: "full- 断流续写", modify: full, rounds: []parityRound{{chunks: []parityChunk{pText("第一段")}}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}}},
			want: parityExpect{calls: 2, text: "第一段第二段", finish: "stop", recovery: "recovered:interrupted"}},
		{name: "full- 流尾 504 续写 1 轮", modify: full, noUnary: true, rounds: []parityRound{
			{chunks: []parityChunk{pText("第一段")}, end: "trailer:4"}, {chunks: []parityChunk{pText("第二段"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "第一段第二段", finish: "stop", recovery: "recovered:timeout"}},
		{name: "full- 流尾 504 两次", modify: full, noUnary: true, rounds: []parityRound{
			{chunks: []parityChunk{pText("第一段")}, end: "trailer:4"}, {chunks: []parityChunk{pText("第二段")}, end: "trailer:4"},
			{chunks: []parityChunk{pText("不应发出"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "第一段第二段", finish: "max_tokens", provider: ProviderReasonInterrupted,
			recovery: "partial:timeout,timeout;same_cause", stop: "流尾 504 已续写过一次"}},
		{name: "full- 上游拦截续写", modify: full, rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pFinish("PROHIBITED_CONTENT")}}, {chunks: []parityChunk{pText("续写段"), pFinish("STOP")}}},
			want: parityExpect{calls: 2, text: "第一段续写段", finish: "stop", recovery: "recovered:prohibited_content"}},
		{name: "full- 删标记", modify: full, rounds: []parityRound{{chunks: []parityChunk{pText("完整的回答。"), pFinish("STOP")}}},
			want: parityExpect{calls: 1, text: "完整的回答。", finish: "stop"}},
		{name: "full- 缺标记发核对轮", modify: full, literal: true, rounds: []parityRound{
			{chunks: []parityChunk{pText("完整的回答。"), pFinish("STOP")}}, {chunks: []parityChunk{pText("[[END]]"), pFinish("STOP")}},
		}, want: parityExpect{calls: 2, text: "完整的回答。", finish: "stop", recovery: "recovered:marker"}},
	})
}

// TestBuildFrameShapeLog Build 通道的“断流前最后一帧”与第 1 步 Playground 的写法一致（chunk 没有生成标记，摘要不写这一项）：最后一个带内容的 chunk
// 形态异常时写一行“帧形态异常”的 INFO（策略提示帧嫌疑压住续写时本轮结束记为策略提示帧嫌疑），断流时附在“中断记录”那一行末尾，中断记录形态异常时带
// shape 标志；同一组上游输出在 Playground 与 Build 上写出的日志除了“生成标记”一项逐字相同。日志里只有字段有无与字节数，不含正文
func TestBuildFrameShapeLog(t *testing.T) {
	type logs struct {
		infos, warns []string
		record       string
	}
	run := func(channel string, rounds []parityRound) logs {
		upstream := &parityUpstream{rounds: rounds, literal: true}
		model, defaults := parityModel(channel, false)
		client, err := NewClient(ClientOptions{Transport: ceilingTransport{}, Protected: upstream})
		if err != nil {
			t.Fatal(err)
		}
		client.catalogs[longTestAccount] = modelCatalog{models: []Model{model}, entries: map[string]modelEntry{model.ID: {model: model, defaults: defaults}}}
		request := longRequest(model.ID, true)
		request.LongOutputDefaultTokens = 8192
		infos, notes := &infoRecorder{}, &noteRecorder{}
		record := NewInterruptRecord("long", nil)
		ctx := ContextWithInterruptRecord(notes.context(infos.context(context.Background())), record)
		if channel != "playground" {
			ctx = ContextWithAccountLease(ctx, &AccountLease{channel: ChannelBuild, account: &Account{ID: longTestAccount}})
		}
		events, err := client.Generate(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		longCollect(t, events)
		var warns []string
		notes.mu.Lock()
		for _, note := range notes.notes {
			if strings.HasPrefix(note, "中断记录") {
				warns = append(warns, buildPlainElapsedRecord.ReplaceAllString(note, "耗时=X"))
			}
		}
		notes.mu.Unlock()
		return logs{infos: infos.matching("帧形态异常"), warns: warns, record: record.String()}
	}
	withoutMarker := func(lines []string) []string {
		out := make([]string, 0, len(lines))
		for _, line := range lines {
			out = append(out, strings.ReplaceAll(line, " | 生成标记=无", ""))
		}
		return out
	}
	for _, test := range []struct {
		name   string
		rounds []parityRound
		// info 为期望的“帧形态异常”INFO 摘要（空为不写这一行），warn 为期望附在中断记录那一行末尾的摘要
		info, warn string
	}{
		{name: "形态异常后 stop", rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pText("第二段"), {text: "尾巴"}, pFinish("STOP")}}},
			info: "断流前最后一帧：角色=有 | 用量=无 | 结束原因=无 | 片段=1 | 正文=6 字节"},
		{name: "形态异常后断流", rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pText("第二段"), {text: "尾巴"}}}},
			info: "断流前最后一帧：角色=有 | 用量=无 | 结束原因=无 | 片段=1 | 正文=6 字节"},
		// 形态异常的最后一个带内容的 chunk 自己带 finishReason：摘要的结束原因一项写“有”
		{name: "形态异常的最后一个 chunk 带结束原因", rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pText("第二段"), {text: "尾巴", finish: "STOP"}}}},
			info: "断流前最后一帧：角色=有 | 用量=无 | 结束原因=有 | 片段=1 | 正文=6 字节"},
		{name: "形态正常的断流", rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pText("第二段")}}, {chunks: []parityChunk{pText("第三段"), pFinish("STOP")}}},
			warn: "断流前最后一帧：角色=有 | 用量=有 | 结束原因=无 | 片段=1 | 正文=9 字节"},
		// 响应列表没有闭合就干净结束：与 Playground 两帧之间的 EOF 一样按断流记中断记录，“断流前最后一帧”附在那一行末尾
		{name: "响应列表没有闭合就干净结束", rounds: []parityRound{{chunks: []parityChunk{pText("第一段"), pText("第二段")}, end: "eof"}, {chunks: []parityChunk{pText("第三段"), pFinish("STOP")}}},
			warn: "断流前最后一帧：角色=有 | 用量=有 | 结束原因=无 | 片段=1 | 正文=9 字节"},
	} {
		playground, build := run("playground", test.rounds), run("build", test.rounds)
		if !slices.Equal(build.infos, withoutMarker(playground.infos)) || !slices.Equal(build.warns, withoutMarker(playground.warns)) || build.record != playground.record {
			t.Fatalf("%s：Build 与 Playground 的日志不同：\nBuild %q %q %q\nPlayground %q %q %q", test.name, build.infos, build.warns, build.record,
				playground.infos, playground.warns, playground.record)
		}
		if test.info != "" && (len(build.infos) != 1 || !strings.HasSuffix(build.infos[0], " | "+test.info) || !strings.Contains(build.record, ",shape")) {
			t.Fatalf("%s：INFO = %q，中断记录 = %q，期望一行以 %q 结尾、带 shape 标志", test.name, build.infos, build.record, test.info)
		}
		if test.warn != "" && (len(build.warns) != 1 || !strings.HasSuffix(build.warns[0], " | "+test.warn) || len(build.infos) != 0) {
			t.Fatalf("%s：中断记录 = %q，期望末尾附 %q", test.name, build.warns, test.warn)
		}
		for _, line := range append(append(slices.Clone(build.infos), build.warns...), build.record) {
			if strings.Contains(line, "第一段") || strings.Contains(line, "尾巴") || strings.Contains(line, "生成标记") {
				t.Fatalf("%s：日志不应含正文或生成标记：%q", test.name, line)
			}
		}
	}
}

// TestBuildChunkShapeFinish Build 的 chunk 形态另比 finishReason 的有无（frame_shape.go；Playground 的帧照第 1 步不比）：本轮前面带内容的 chunk 都带
// finishReason、最后一个不带时形态异常；最后一个也带时不异常；Playground 的帧同样的写法不按结束原因判异常
func TestBuildChunkShapeFinish(t *testing.T) {
	chunk := func(text string, finish bool) []byte {
		candidate := map[string]any{"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": text}}}}
		if finish {
			candidate["finishReason"] = "STOP"
		}
		encoded, _ := json.Marshal(map[string]any{
			"candidates": []any{candidate}, "usageMetadata": map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15},
		})
		return encoded
	}
	for _, test := range []struct {
		name      string
		last      bool
		anomalous bool
	}{
		{name: "最后一个不带结束原因", last: false, anomalous: true},
		{name: "最后一个也带结束原因", last: true, anomalous: false},
	} {
		decoder := &BuildStreamDecoder{}
		for _, raw := range [][]byte{chunk("第一段", true), chunk("第二段", true), chunk("第三段", test.last)} {
			if _, err := decoder.Decode(raw); err != nil {
				t.Fatal(err)
			}
		}
		shape := decoder.shapes()
		if shape.anomalous() != test.anomalous || shape.last.finish != test.last || shape.priorFinish != 2 {
			t.Fatalf("%s：形态异常 = %v（期望 %v），最后一个带结束原因 = %v，之前带结束原因 %d 个", test.name, shape.anomalous(), test.anomalous, shape.last.finish, shape.priorFinish)
		}
	}
	// Playground 的帧不比结束原因（第 1 步的写法不变）
	playground := frameShapeTracker{}
	for _, finish := range []bool{true, true, false} {
		playground.observe(frameShape{role: true, usage: true, finish: finish, parts: 1, textBytes: 9, plain: 9})
	}
	if playground.anomalous() {
		t.Fatal("Playground 的帧不应按结束原因判形态异常")
	}
}

// buildPlainElapsedRecord 匹配中断记录日志行里的耗时（每次运行不同）
var buildPlainElapsedRecord = regexp.MustCompile(`耗时=[0-9.]+(ms|s|µs)`)

// TestBuildRescueGroundingRounds Build 上带联网搜索来源的续写（来源合并）：救援轮的来源事件带轮次（Event.Round），正文片段的位置换算到合并后的正文
// （下标 ChunkIndices 不偏移，合并在协议层的非流式累积处），与 Playground 相同
func TestBuildRescueGroundingRounds(t *testing.T) {
	grounded := map[string]any{
		"candidates": []any{map[string]any{
			"content": map[string]any{"role": "model", "parts": []any{map[string]any{"text": "第二段"}}},
			"groundingMetadata": map[string]any{
				"webSearchQueries": []any{"q"},
				"groundingChunks":  []any{map[string]any{"web": map[string]any{"uri": "https://example.com/a", "title": "A"}}},
				"groundingSupports": []any{map[string]any{
					"segment": map[string]any{"startIndex": 0, "endIndex": 9, "text": "第二段"}, "groundingChunkIndices": []any{0},
				}},
			},
		}},
		"usageMetadata": map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 5, "totalTokenCount": 15},
	}
	upstream := &regenUpstream{responses: []func() (*RPCResponse, error){
		streamResponse("[[" + buildItem(parityChunk{text: "第一段", usage: [3]int64{10, 5, 15}}.buildChunk()) + "]]"),
		streamResponse("[[" + buildItem(grounded) + "," + buildItem(parityChunk{text: "\n[[END]]", usage: [3]int64{10, 5, 15}}.buildChunk()) + "," +
			buildItem(pFinish("STOP").buildChunk()) + "]]"),
	}}
	events, _, calls := func() ([]Event, *noteRecorder, int) {
		notes := &noteRecorder{}
		ctx := buildTestContext(notes.context(context.Background()))
		got, err := buildTestClient(t, upstream, false).Generate(ctx, buildBreakRequest("long-"))
		if err != nil {
			t.Fatal(err)
		}
		return collectEvents(t, got), notes, upstream.calls()
	}()
	var grounding *Event
	for index := range events {
		if events[index].Kind == EventGrounding {
			grounding = &events[index]
		}
	}
	if calls != 2 || summarizeLong(events).text != "第一段第二段" || grounding == nil || grounding.Round != 1 || len(grounding.Grounding.Supports) != 1 {
		t.Fatalf("发送 %d 次，事件 %+v", calls, events)
	}
	if segment := grounding.Grounding.Supports[0].Segment; segment.StartIndex != len("第一段") || segment.EndIndex != len("第一段第二段") ||
		grounding.Grounding.Supports[0].ChunkIndices[0] != 0 {
		t.Fatalf("救援轮的来源位置应换算到合并后的正文：%+v", grounding.Grounding.Supports[0])
	}
}
