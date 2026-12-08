package aistudio

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

// bindingPrompt 改为两遍写法（service.go）的差分测试。legacyBindingPrompt 照抄改前（82fa078）的实现：每张内联数据先
// EncodeToString 成字符串，所有值放进切片后 strings.Join。attachYouTubeMedia 这一改动没有碰，两边照旧共用。bindingPrompt 是交给
// WAA 算 proof 的原文，差一个字节带图请求就会被官网拒绝：以后有意改变 binding 的组成规则（需要用户特批）时，这份对照要跟着改，
// 或者连同这个测试一起删掉
func legacyBindingPrompt(request GenerateRequest) (string, error) {
	if len(request.Contents) == 0 {
		return "", fmt.Errorf("%w: GenerateContent contents 不能为空", ErrInvalidArgument)
	}
	values := make([]string, 0)
	for _, content := range request.Contents {
		content = attachYouTubeMedia(content)
		for _, part := range content.Parts {
			switch {
			case part.Text != "":
				values = append(values, part.Text)
			case part.InlineData != nil:
				values = append(values, base64.StdEncoding.EncodeToString(part.InlineData.Data))
			case part.File != nil:
				values = append(values, part.File.ID)
			default:
				values = append(values, "")
			}
		}
	}
	return strings.Join(values, " "), nil
}

// legacyProtectedPrompt 照抄改前 WorkerProtectedTransport.DoProtected 开头选 binding 原文与 proof 字段的几行（先对所有请求算
// bindingPrompt，Build 代理请求再整个覆盖），只把 bindingPrompt 换成 legacyBindingPrompt
func legacyProtectedPrompt(request GenerateRequest, rpc RPCRequest) (string, int, error) {
	prompt, err := legacyBindingPrompt(request)
	proofField := 5
	if rpc.Method == buildProxyStreamedMethod || rpc.Method == buildProxyUnaryMethod {
		prompt, err = buildBindingPrompt(rpc.Body)
		proofField = buildProofField
	}
	if err != nil {
		return "", 0, err
	}
	return prompt, proofField, nil
}

// sameBindingError 判断两个错误同为空，或文案相同且同样包装 ErrInvalidArgument
func sameBindingError(got, want error) bool {
	if (got == nil) != (want == nil) {
		return false
	}
	return got == nil || got.Error() == want.Error() && errors.Is(got, ErrInvalidArgument) == errors.Is(want, ErrInvalidArgument)
}

// bindingDifference 返回两段 binding 第一处不同的位置与前后文（不整段打印带图的 binding）
func bindingDifference(got, want string) string {
	index := 0
	for index < len(got) && index < len(want) && got[index] == want[index] {
		index++
	}
	excerpt := func(value string) string {
		return value[max(0, index-40):min(len(value), index+40)]
	}
	return fmt.Sprintf("长度 %d 与 %d，第一处不同在第 %d 字节：%q 与 %q", len(got), len(want), index, excerpt(got), excerpt(want))
}

// bindingYouTubeIDs 为随机文本里的视频 ID：11 位的会转成外部媒体，同一个 ID 重复出现时合并；其余长度、带占位符号的原样留在正文里
var bindingYouTubeIDs = []string{"dQw4w9WgXcQ", "abcdefghijk", "A_b-C_d-E_f", "AAAAAAAAAAA", "short", "twelve_chars", "VIDEO_ID", "${videoId}"}

// bindingYouTubePrefixes 为链接写法：几种 YouTube 地址与不是 YouTube 的地址
var bindingYouTubePrefixes = []string{
	"https://youtu.be/", "http://youtu.be/", "https://www.youtube.com/watch?v=", "https://youtube.com/watch?v=",
	"https://m.youtube.com/shorts/", "https://www.youtube.com/live/", "https://www.youtube.com/embed/", "https://example.com/watch?v=",
}

// bindingYouTubeSuffixes 为链接后紧跟的写法：句末标点（解析时去掉）、查询参数（留在链接里）、汉字与全角标点（链接到此为止）
var bindingYouTubeSuffixes = []string{"", "", ".", ")", "?t=10", "&list=x", "讲了什么", "）", "`", "/"}

// bindingWords 为随机文本里的普通片段：中文、emoji、空白、控制字符与需要转义的字符（binding 照原文写出，不转义）
var bindingWords = []string{
	"hi", "描述这张图片", "看下", "👍🏻 emoji 与组合字符 é", `引号 " 反斜杠 \ 与 <script>&amp;`, "换行\n制表\t\x01控制字符",
	" ", "  前后空白  ", "\n", "　全角空格　", "https://example.com/a.png", "x",
}

// bindingSeparators 为片段之间的连接：空格、换行、全角空格或直接相连
var bindingSeparators = []string{" ", " ", "", "\n", "　"}

// bindingFileIDs、bindingCallIDs 与 bindingSignatures 为文件 ID、函数调用 ID 与思考签名（预先写好，生成时不逐个格式化）
var (
	bindingFileIDs    = []string{"files/f0", "files/a1b2c3d4", "files/长名字 带空格", "drive/1AbC-dEf_gHi", "files/" + strings.Repeat("x", 300)}
	bindingCallIDs    = []string{"call_0", "call_1", "call_2", ""}
	bindingSignatures = []string{"sig-1", "c2lnbmF0dXJl", "sig-only"}
)

// bindingRandom 用固定种子生成随机 GenerateRequest
type bindingRandom struct {
	rand *rand.Rand
	// block 为一段随机字节：内联数据直接取它的一段（只读，不复制），不必逐个生成
	block []byte
}

func (random *bindingRandom) pick(values []string) string {
	return values[random.rand.IntN(len(values))]
}

// text 返回 1～3 个片段组成的文本，约一半的片段是链接（多数是 YouTube 地址，ID 从固定几个里取，便于出现重复）；
// 约 3% 是空串（与没有文本的 Part 相同）
func (random *bindingRandom) text() string {
	if random.rand.IntN(33) == 0 {
		return ""
	}
	var text strings.Builder
	for index := range 1 + random.rand.IntN(3) {
		if index > 0 {
			text.WriteString(random.pick(bindingSeparators))
		}
		if random.rand.IntN(2) == 0 {
			text.WriteString(random.pick(bindingWords))
			continue
		}
		text.WriteString(random.pick(bindingYouTubePrefixes))
		text.WriteString(random.pick(bindingYouTubeIDs))
		text.WriteString(random.pick(bindingYouTubeSuffixes))
	}
	return text.String()
}

// data 返回内联数据：约 3% 为 nil 或零长度，其余多为 1～48 字节与 49～512 字节，少数 513 字节～8 KiB，极少数到 64 KiB；
// 长度随机，Base64 末尾补齐的三种情形都会出现
func (random *bindingRandom) data() []byte {
	size := 0
	switch n := random.rand.IntN(1000); {
	case n < 15:
		return nil
	case n < 30:
		return []byte{}
	case n < 680:
		size = 1 + random.rand.IntN(48)
	case n < 960:
		size = 49 + random.rand.IntN(464)
	case n < 998:
		size = 513 + random.rand.IntN(7680)
	default:
		size = 8193 + random.rand.IntN(57344)
	}
	offset := random.rand.IntN(len(random.block) - size + 1)
	return random.block[offset : offset+size : offset+size]
}

func (random *bindingRandom) part() Part {
	var part Part
	switch n := random.rand.IntN(100); {
	case n < 34:
		part.Text = random.text()
	case n < 60:
		part.InlineData = &Blob{MIME: "image/png", Data: random.data()}
	case n < 63:
		// 同时带文本与内联数据：文本优先
		part.Text = random.text()
		part.InlineData = &Blob{MIME: "image/jpeg", Data: random.data()}
	case n < 66:
		// 同时带内联数据与文件：内联数据优先
		part.InlineData = &Blob{MIME: "image/webp", Data: random.data()}
		part.File = &FileRef{ID: random.pick(bindingFileIDs)}
	case n < 72:
		id := random.pick(bindingFileIDs)
		if random.rand.IntN(10) == 0 {
			// 空 file ID：写出空串
			id = ""
		}
		part.File = &FileRef{ID: id, MIME: "application/pdf"}
		if random.rand.IntN(8) == 0 {
			// 同时带文本与文件：文本优先
			part.Text = random.text()
		}
	case n < 76:
		// 已有的外部媒体：与文本里同一个视频的链接合并，不再追加
		url := youtubeWatchURL + random.pick(bindingYouTubeIDs[:4])
		if random.rand.IntN(4) == 0 {
			url = "https://example.com/video.mp4"
		}
		part.ExternalMedia = &ExternalMedia{MIME: "video/*", URL: url}
	case n < 81:
		part.FunctionCall = &FunctionCall{ID: random.pick(bindingCallIDs), Name: "lookup", Arguments: json.RawMessage(`{"q":"天气"}`)}
	case n < 86:
		part.FunctionResult = &FunctionResult{ID: random.pick(bindingCallIDs), Name: "lookup", Content: json.RawMessage(`{"ok":true}`)}
	case n < 88:
		part.ExecutableCode = &ExecutableCode{Language: "PYTHON", Code: "print(1)"}
	case n < 90:
		part.CodeExecutionResult = &CodeExecutionResult{Outcome: "OUTCOME_OK", Output: "1"}
	case n < 94:
		// 只带签名的 Part：空占位
		part.ThoughtSignature = random.pick(bindingSignatures)
	case n < 97:
		// 思考文本与语音元数据：只看文本
		part.Text = random.text()
		part.Thought = true
		part.SpeechMetadata = &SpeechMetadata{Speaker: "A", Style: "calm"}
	default:
		// 什么都不带的 Part：空占位
	}
	if part.ThoughtSignature == "" && random.rand.IntN(6) == 0 {
		part.ThoughtSignature = random.pick(bindingSignatures)
	}
	return part
}

// request 返回 1～6 轮对话（约 2% 为 0 轮、nil 与空切片各半，报错），每轮 0～5 个 Part（约 5% 的轮没有 Part）；用户轮多一些
// （只有用户轮会拆 YouTube 链接），偶尔带 system 与空角色；约三成带系统提示（不参与 binding）
func (random *bindingRandom) request() GenerateRequest {
	roles := []Role{RoleUser, RoleUser, RoleUser, RoleAssistant, RoleAssistant, RoleTool}
	request := GenerateRequest{Model: "models/gemini-3-pro-preview", ID: "req-binding"}
	if random.rand.IntN(10) < 3 {
		request.System = random.text()
	}
	turns := 1 + random.rand.IntN(6)
	if random.rand.IntN(50) == 0 {
		if random.rand.IntN(2) == 0 {
			return request
		}
		turns = 0
	}
	request.Contents = make([]Content, turns)
	for index := range request.Contents {
		role := roles[random.rand.IntN(len(roles))]
		switch random.rand.IntN(200) {
		case 0:
			role = "system"
		case 1:
			role = ""
		}
		count := random.rand.IntN(6)
		if count == 0 && random.rand.IntN(4) != 0 {
			count = 1 + random.rand.IntN(5)
		}
		parts := make([]Part, count)
		for partIndex := range parts {
			parts[partIndex] = random.part()
		}
		request.Contents[index] = Content{Role: role, Parts: parts}
	}
	return request
}

// TestBindingPromptMatchesLegacy 固定种子随机生成 20 万组请求（多轮对话；文本含中文、emoji、空白、控制字符与各种 YouTube 链接写法，
// 链接有效、无效、重复、与已有外部媒体重复、删掉后正文为空；内联数据 0 字节到 64 KiB、长度不是 3 的倍数；文件、外部媒体、函数调用与
// 结果、代码执行、只带签名与什么都不带的 Part；文本与内联数据、内联数据与文件同时出现；系统提示、空角色与 system 角色；0 轮的 nil
// 与空切片），改后的 bindingPrompt 与改前的实现逐字节相同，报错与否、错误文案与是否包装 ErrInvalidArgument 都相同。另有手写的边界
// 情形与期望值。竞争检测（-race）下只跑前 2 万组（同一个种子，与不开 -race 时的前 2 万组相同）：检测让拆 YouTube 链接的正则与
// Base64 编码慢一个数量级，20 万组要五十多秒；这个测试只在一个 goroutine 里算纯函数，竞争检测查不出什么。不开 -race 时照常跑 20 万组，
// 约 4 秒
func TestBindingPromptMatchesLegacy(t *testing.T) {
	edges := []struct {
		name    string
		request GenerateRequest
		want    string
		wantErr bool
	}{
		{name: "nil 轮", request: GenerateRequest{}, wantErr: true},
		{name: "空切片", request: GenerateRequest{Contents: []Content{}, System: "系统提示"}, wantErr: true},
		{name: "一轮没有 Part", request: GenerateRequest{Contents: []Content{{Role: RoleUser}}}, want: ""},
		{name: "两轮都没有 Part", request: GenerateRequest{Contents: []Content{{Role: RoleUser}, {Role: RoleAssistant, Parts: []Part{}}}}, want: ""},
		{name: "一个空 Part", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{}}}}}, want: ""},
		{name: "两个空 Part", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{}}}, {Role: RoleAssistant, Parts: []Part{{}}}}}, want: " "},
		{name: "0 字节内联", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{InlineData: &Blob{Data: []byte{}}}, {Text: "a"}}}}}, want: " a"},
		{name: "nil 内联数据", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "a"}, {InlineData: &Blob{}}}}}}, want: "a "},
		{name: "1 字节", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{InlineData: &Blob{Data: []byte{0}}}}}}}, want: "AA=="},
		{name: "2 字节", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{InlineData: &Blob{Data: []byte{0, 0}}}}}}}, want: "AAA="},
		{name: "3 字节", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{InlineData: &Blob{Data: []byte{0xfb, 0xff, 0xbf}}}}}}}, want: "+/+/"},
		{name: "4 字节", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{InlineData: &Blob{Data: []byte("abcd")}}}}}}, want: "YWJjZA=="},
		{name: "文本优先于内联", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "t", InlineData: &Blob{Data: []byte("x")}}}}}}, want: "t"},
		{name: "内联优先于文件", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{InlineData: &Blob{Data: []byte("x")}, File: &FileRef{ID: "files/a"}}}}}}, want: "eA=="},
		{name: "文件与空文件 ID", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{File: &FileRef{ID: "files/a"}}, {File: &FileRef{}}, {Text: "b"}}}}}, want: "files/a  b"},
		{name: "只有链接的文本", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "  https://youtu.be/dQw4w9WgXcQ  "}}}}}, want: ""},
		{name: "链接后的汉字", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "看下https://youtu.be/dQw4w9WgXcQ讲了什么"}}}}}, want: " 看下讲了什么"},
		{name: "重复链接与已有外部媒体", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{
			{ExternalMedia: &ExternalMedia{MIME: "video/*", URL: youtubeWatchURL + "dQw4w9WgXcQ"}},
			{Text: "a https://youtu.be/dQw4w9WgXcQ b https://www.youtube.com/watch?v=dQw4w9WgXcQ"},
		}}}}, want: " a  b"},
		{name: "助手轮不拆链接", request: GenerateRequest{Contents: []Content{{Role: RoleAssistant, Parts: []Part{{Text: "https://youtu.be/dQw4w9WgXcQ"}}}}}, want: "https://youtu.be/dQw4w9WgXcQ"},
		{name: "占位 ID 保留", request: GenerateRequest{Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "https://youtu.be/VIDEO_ID"}}}}}, want: "https://youtu.be/VIDEO_ID"},
		{name: "函数调用与结果", request: GenerateRequest{Contents: []Content{
			{Role: RoleUser, Parts: []Part{{Text: "run"}}},
			{Role: RoleAssistant, Parts: []Part{{FunctionCall: &FunctionCall{ID: "c", Name: "f"}, ThoughtSignature: "s"}}},
			{Role: RoleTool, Parts: []Part{{FunctionResult: &FunctionResult{ID: "c", Name: "f"}}}},
		}}, want: "run  "},
	}
	for _, edge := range edges {
		got, err := bindingPrompt(edge.request)
		want, wantErr := legacyBindingPrompt(edge.request)
		if got != want || !sameBindingError(err, wantErr) {
			t.Fatalf("%s：bindingPrompt = %q, %v；改前 %q, %v", edge.name, got, err, want, wantErr)
		}
		if got != edge.want || (err != nil) != edge.wantErr || err != nil && !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("%s：bindingPrompt = %q, %v；期望 %q（报错 %v，应包装 ErrInvalidArgument）", edge.name, got, err, edge.want, edge.wantErr)
		}
	}

	requests := 200000
	if raceEnabled {
		requests = 20000
	}
	random := &bindingRandom{rand: rand.New(rand.NewPCG(20261208, 0x3b1))}
	random.block = make([]byte, 1<<17)
	for index := range random.block {
		random.block[index] = byte(random.rand.Uint32())
	}
	var errored, multiTurn, withSystem, inlineParts, emptyInline, youtube, functions, files int
	var paddings [3]int
	for index := range requests {
		request := random.request()
		got, gotErr := bindingPrompt(request)
		want, wantErr := legacyBindingPrompt(request)
		if !sameBindingError(gotErr, wantErr) || got != want {
			t.Fatalf("第 %d 组与改前不同：错误 %v 与 %v；%s", index, gotErr, wantErr, bindingDifference(got, want))
		}
		if gotErr != nil {
			errored++
			continue
		}
		if len(request.Contents) > 1 {
			multiTurn++
		}
		if request.System != "" {
			withSystem++
		}
		for _, content := range request.Contents {
			// YouTube 链接改写的轮只在每 8 组里数一组：再调一遍 attachYouTubeMedia 很慢
			if index%8 == 0 {
				attached := attachYouTubeMedia(content)
				changed := len(attached.Parts) != len(content.Parts)
				for partIndex := 0; !changed && partIndex < len(attached.Parts); partIndex++ {
					changed = attached.Parts[partIndex].Text != content.Parts[partIndex].Text
				}
				if changed {
					youtube++
				}
			}
			for _, part := range content.Parts {
				switch {
				case part.Text != "":
				case part.InlineData != nil:
					inlineParts++
					paddings[len(part.InlineData.Data)%3]++
					if len(part.InlineData.Data) == 0 {
						emptyInline++
					}
				case part.File != nil:
					files++
				case part.FunctionCall != nil || part.FunctionResult != nil:
					functions++
				}
			}
		}
	}
	// 随机请求要真的覆盖到各种写法：报错的 0 轮、多轮、系统提示、内联数据（含 0 字节与长度除以 3 余 0、1、2）、YouTube 链接改写、
	// 函数调用与结果、文件
	if errored < requests/200 || multiTurn < requests/2 || withSystem < requests/5 || inlineParts < requests || emptyInline < requests/50 ||
		youtube < requests/40 || functions < requests/2 || files < requests/5 || min(paddings[0], paddings[1], paddings[2]) < requests/5 {
		t.Fatalf("随机请求覆盖不足：报错 %d、多轮 %d、带系统提示 %d、内联数据 %d（0 字节 %d）、YouTube 改写的轮（每 8 组数一组）%d、函数调用与结果 %d、文件 %d、长度除以 3 余 0、1、2 的内联数据 %v",
			errored, multiTurn, withSystem, inlineParts, emptyInline, youtube, functions, files, paddings)
	}
	t.Logf("%d 组：报错 %d、多轮 %d、带系统提示 %d、内联数据 %d（0 字节 %d）、YouTube 改写的轮（每 8 组数一组）%d、函数调用与结果 %d、文件 %d、长度除以 3 余 0、1、2 的内联数据 %v",
		requests, errored, multiTurn, withSystem, inlineParts, emptyInline, youtube, functions, files, paddings)
}

// bindingPromptCapture 为记录 Prepare 收到的请求后返回 errBindingPromptStop 的 WAA preparer：DoProtected 选完 binding 原文就到此为止
type bindingPromptCapture struct {
	requests []ProtectedRequest
}

var errBindingPromptStop = errors.New("测试：Prepare 到此为止")

func (capture *bindingPromptCapture) Prepare(_ context.Context, request ProtectedRequest) (PreparedProtectedRequest, error) {
	capture.requests = append(capture.requests, request)
	return PreparedProtectedRequest{}, errBindingPromptStop
}

func (capture *bindingPromptCapture) BrowserStorageState(context.Context) (StorageState, error) {
	return StorageState{}, errors.New("测试：不应读取浏览器状态")
}

func (capture *bindingPromptCapture) SendProtected(context.Context, ProtectedRequest) (*RPCResponse, error) {
	return nil, errors.New("测试：不应发送")
}

// TestDoProtectedBindingMatchesLegacy DoProtected 改成二选一（Build 代理请求只算 buildBindingPrompt，其余只算 bindingPrompt）后，
// 交给 Prepare 的原文与 proof 字段、在 Prepare 之前返回的错误都与改前（先算 bindingPrompt、Build 再整个覆盖）相同：
// Build 请求没有 Contents 时照旧不报错（改前 bindingPrompt 的错误被覆盖），代理请求体无效时照旧报 Build 的错误、不包装
// ErrInvalidArgument；其余请求没有 Contents 时照旧在 Prepare 之前报包装 ErrInvalidArgument 的错误
func TestDoProtectedBindingMatchesLegacy(t *testing.T) {
	pool := newEgressTestPool(1, "a@example.com")
	lease := mustTryAcquire(t, pool, egressTestSelection)
	defer func() {
		if err := lease.Release(); err != nil {
			t.Fatal(err)
		}
	}()
	ctx := ContextWithAccountLease(context.Background(), lease)
	image := make([]byte, 1000)
	for index := range image {
		image[index] = byte(index * 7)
	}
	contents := map[string][]Content{
		"nil":     nil,
		"空切片":     {},
		"没有 Part": {{Role: RoleUser}},
		"文本与链接":   {{Role: RoleUser, Parts: []Part{{Text: "看下https://youtu.be/dQw4w9WgXcQ讲了什么"}}}},
		"带图":      {{Role: RoleUser, Parts: []Part{{Text: "描述"}, {InlineData: &Blob{MIME: "image/png", Data: image}}}}, {Role: RoleAssistant, Parts: []Part{{Text: "好"}}}},
	}
	bodies := map[string][]byte{
		"有效":    []byte(`["/v1beta/models/gemini-3-pro-preview:streamGenerateContent","{\"contents\":[]}"]`),
		"不是数组":  []byte(`not json`),
		"不是字符串": []byte(`["/v1beta/models/x:generateContent",{"contents":[]}]`),
		"空":     nil,
	}
	methods := []string{"GenerateContent", "CreateInteractionStream", buildProxyStreamedMethod, buildProxyUnaryMethod}
	// cases 为核对过的情形；buildWithoutContents 与 invalidArgument 分别为没有 Contents 的 Build 请求走到 Prepare、
	// 其余请求在 Prepare 之前报 ErrInvalidArgument 的情形，确认两条分支都真的走到
	cases, buildWithoutContents, invalidArgument := 0, 0, 0
	for contentsName, requestContents := range contents {
		for bodyName, body := range bodies {
			for _, method := range methods {
				name := fmt.Sprintf("%s/%s/%s", method, contentsName, bodyName)
				request := GenerateRequest{Model: "models/" + indexTestModel, Contents: requestContents}
				rpc := RPCRequest{Method: method, URL: MakerSuiteRPCBase + method, Header: http.Header{}, Body: body}
				capture := &bindingPromptCapture{}
				transport := &WorkerProtectedTransport{workers: ProtectedPreparerProviderFunc(func(context.Context, string, string) (ProtectedPreparer, error) {
					return capture, nil
				})}
				wantPrompt, wantField, wantErr := legacyProtectedPrompt(request, rpc)
				response, err := transport.DoProtected(ctx, request, rpc)
				if response != nil {
					t.Fatalf("%s：不应返回响应", name)
				}
				if wantErr != nil {
					if !sameBindingError(err, wantErr) || len(capture.requests) != 0 {
						t.Fatalf("%s：DoProtected 错误 %v、调用 Prepare %d 次；改前在 Prepare 之前报 %v", name, err, len(capture.requests), wantErr)
					}
					if errors.Is(err, ErrInvalidArgument) {
						invalidArgument++
					}
					cases++
					continue
				}
				if !errors.Is(err, errBindingPromptStop) || len(capture.requests) != 1 {
					t.Fatalf("%s：DoProtected 错误 %v、调用 Prepare %d 次；改前应走到 Prepare", name, err, len(capture.requests))
				}
				if sent := capture.requests[0]; sent.Prompt != wantPrompt || sent.ProofField != wantField {
					t.Fatalf("%s：Prepare 收到原文 %q、proof 字段 %d；改前 %q、%d", name, sent.Prompt, sent.ProofField, wantPrompt, wantField)
				}
				if len(requestContents) == 0 {
					buildWithoutContents++
				}
				cases++
			}
		}
	}
	// 没有 Contents 的两种写法（nil 与空切片）× 两个 Build 方法走到 Prepare；× 两个非 Build 方法 × 四种请求体报 ErrInvalidArgument
	if cases != len(contents)*len(bodies)*len(methods) || buildWithoutContents != 4 || invalidArgument != 16 {
		t.Fatalf("核对了 %d 种情形，没有 Contents 的 Build 请求走到 Prepare %d 种、报 ErrInvalidArgument %d 种", cases, buildWithoutContents, invalidArgument)
	}
}

// bindingPrompt4MBRequest 返回带一张 4 MiB 内联图片与两段文本的请求（长度不是 3 的倍数，末尾有补齐）
func bindingPrompt4MBRequest() GenerateRequest {
	image := make([]byte, 4<<20+1)
	for index := range image {
		image[index] = byte(index*131 + index>>9)
	}
	return GenerateRequest{Model: "models/gemini-3-pro-preview", System: "系统提示", Contents: []Content{
		{Role: RoleUser, Parts: []Part{{Text: "描述这张图片"}, {InlineData: &Blob{MIME: "image/png", Data: image}}, {Text: "用中文回答"}}},
	}}
}

// TestBindingPromptInlineAllocation 带一张 4 MiB 内联图片时，改后的 bindingPrompt 每次分配的字节数不超过 binding 本身的长度加 64 KiB
// （只分配结果那一份），改前约为三倍（EncodeToString 的编码缓冲与字符串各一份，Join 再复制一份）。各测 3 次取最小值，避开同一时间
// 其他 goroutine 的分配
func TestBindingPromptInlineAllocation(t *testing.T) {
	request := bindingPrompt4MBRequest()
	allocated := func(prompt func(GenerateRequest) (string, error)) (uint64, int) {
		var least uint64
		length := 0
		for attempt := range 3 {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			binding, err := prompt(request)
			runtime.ReadMemStats(&after)
			if err != nil {
				t.Fatal(err)
			}
			length = len(binding)
			if bytes := after.TotalAlloc - before.TotalAlloc; attempt == 0 || bytes < least {
				least = bytes
			}
		}
		return least, length
	}
	current, length := allocated(bindingPrompt)
	legacy, legacyLength := allocated(legacyBindingPrompt)
	if length != legacyLength || current > uint64(length)+64<<10 || legacy < uint64(length)*5/2 {
		t.Fatalf("binding %d 字节（改前 %d）：改后每次分配 %d 字节，改前 %d 字节", length, legacyLength, current, legacy)
	}
	t.Logf("binding %d 字节：改后每次分配 %d 字节，改前 %d 字节，少分配 %d 字节", length, current, legacy, legacy-current)
}

// BenchmarkBindingPrompt4MBImage 对比改前改后带一张 4 MiB 内联图片时的耗时与分配（go test -run '^$' -bench BindingPrompt4MBImage -benchmem）
func BenchmarkBindingPrompt4MBImage(b *testing.B) {
	request := bindingPrompt4MBRequest()
	for _, benchmark := range []struct {
		name   string
		prompt func(GenerateRequest) (string, error)
	}{{name: "legacy", prompt: legacyBindingPrompt}, {name: "current", prompt: bindingPrompt}} {
		b.Run(benchmark.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(request.Contents[0].Parts[1].InlineData.Data)))
			for b.Loop() {
				if _, err := benchmark.prompt(request); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
