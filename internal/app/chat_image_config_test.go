package app

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
)

// OpenAI Chat 顶层 image_config（第 4 步）在服务层的测试：文本模型带 image_config 时上游请求体与不带时逐字节相同（自动打开内置工具、long- 续写计划、
// 随机后缀照旧）；NB3 收下宽高比、分辨率、背景与任务，image_size auto 不发尺寸；旧图片模型只发宽高比与分辨率；合并目录判为 NB3、所选账户的目录行
// 不在范围时 auto 不发送，与没写 image_config 时相同

// 请求日志里的说明（与 api、aistudio 的原文相同）
const (
	chatImageAppTextNote     = "image_config 只对图片模型生效（" + imageV3GoldenText + " 不是图片模型），已忽略，发出的请求与没写时相同"
	chatImageAppIgnoredNote  = "image_config.background、task 只对 Nano Banana 3 这类图片模型生效，已忽略；宽高比与分辨率照常生效"
	chatImageAppOutputNote   = "输出格式只对 Nano Banana 3 这类图片模型在本机转换（" + imageV3GoldenImage + " 不在范围内），按模型原样返回"
	chatImageAppSizeAutoNote = "所选账户的模型目录不在 Nano Banana 3 范围，image_size auto 未发送（按没写处理）"
)

// chatImageAppBody 返回 Chat 请求体：config 为 image_config 原文（空串为不写）
func chatImageAppBody(model string, stream bool, prompt string, config string) string {
	body := `{"model":"` + model + `",`
	if stream {
		body += `"stream":true,`
	}
	body += `"messages":[{"role":"user","content":"` + prompt + `"}]`
	if config != "" {
		body += `,"image_config":` + config
	}
	return body + `}`
}

// TestChatImageConfigTextModelApp 文本模型 T 带 image_config（含写错与类型不对的）：自动打开内置工具（关、fallback、early）× 抗截断（开、关）×
// 模型名前缀（无、long-）下，上游请求体都与不带 image_config 时逐字节相同（随机后缀照旧加），请求日志写一行协议层说明；early 时照旧加上工具，
// 抗截断开时 long- 照旧建续写计划（请求体与不带前缀时不同）
func TestChatImageConfigTextModelApp(t *testing.T) {
	rows := [][]any{nb3AppTextRow(nil), nb3AppRow([]int{21, 47, 49, 102}, nil)}
	stream := autoGoldenStream(autoGoldenText, autoGoldenStop)
	streams := make([]string, 12)
	for index := range streams {
		streams[index] = stream
	}
	run := func(mode string, antiTruncation bool, model string, config string) ([]string, *trackedService) {
		t.Helper()
		service, upstream := nb3AppService(t, rows, streams...)
		service.setAutoBuiltinTools(mode)
		service.setAntiTruncation(antiTruncationSettings{enabled: antiTruncation, maxRounds: 5, wrap: true})
		recorder, _ := nb3AppPost(t, service, "/v1/chat/completions", chatImageAppBody(model, false, "网络搜索最新新闻，写一段总结", config))
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s %s 抗截断=%v %s：状态 %d %s", model, mode, antiTruncation, config, recorder.Code, recorder.Body.String())
		}
		var bodies []string
		nonce := false
		for _, body := range upstream.sent() {
			nonce = nonce || autoGoldenNoncePattern.MatchString(body)
			bodies = append(bodies, autoGoldenNoncePattern.ReplaceAllString(body, "<nonce>"))
		}
		if len(bodies) == 0 || !nonce {
			t.Fatalf("%s %s 抗截断=%v %s：上游 %d 次，随机后缀=%v", model, mode, antiTruncation, config, len(bodies), nonce)
		}
		return bodies, service
	}
	configs := []string{
		`{"aspect_ratio":"16:9","image_size":"4K","background":"transparent","task":"svg_layering","output_format":"jpeg"}`,
		`{"image_size":"auto"}`,
		`"x"`,
		`{"background":"forbidden","task":7}`,
	}
	plainOff, _ := run(config.AutoBuiltinToolsOff, false, imageV3GoldenText, "")
	for _, mode := range []string{config.AutoBuiltinToolsOff, config.AutoBuiltinToolsFallback, config.AutoBuiltinToolsEarly} {
		for _, antiTruncation := range []bool{false, true} {
			for _, prefix := range []string{"", "long-"} {
				name := fmt.Sprintf("%s/抗截断=%v/前缀=%q", mode, antiTruncation, prefix)
				plain, _ := run(mode, antiTruncation, prefix+imageV3GoldenText, "")
				switch {
				case mode == config.AutoBuiltinToolsEarly && prefix == "" && !antiTruncation && reflect.DeepEqual(plain, plainOff):
					t.Fatalf("%s：early 应照旧加上工具（请求体与全关时相同）", name)
				case antiTruncation && prefix == "long-":
					if withoutPrefix, _ := run(mode, antiTruncation, imageV3GoldenText, ""); reflect.DeepEqual(plain, withoutPrefix) {
						t.Fatalf("%s：long- 应照旧建续写计划（请求体与不带前缀时相同）", name)
					}
				}
				for _, imageConfig := range configs {
					with, service := run(mode, antiTruncation, prefix+imageV3GoldenText, imageConfig)
					if !reflect.DeepEqual(with, plain) {
						t.Fatalf("%s %s：文本模型的上游请求体与不带 image_config 时不同：\n%v\n%v", name, imageConfig, with, plain)
					}
					if !progressLogged(service, chatImageAppTextNote) {
						t.Fatalf("%s %s：应写协议层说明：%v", name, imageConfig, serviceLogMessages(service.requests))
					}
				}
			}
		}
	}
}

// chatImageAppMarkdown 返回 Chat 响应（非流式或流式）里 Markdown 图片的 data URI 类型，按出现顺序
func chatImageAppMarkdown(body string) []string {
	var mimes []string
	for rest := body; ; {
		index := strings.Index(rest, "](data:")
		if index < 0 {
			return mimes
		}
		rest = rest[index+len("](data:"):]
		if end := strings.Index(rest, ";base64,"); end > 0 {
			mimes = append(mimes, rest[:end])
		}
	}
}

// TestNB3ChatImageConfigApp 经 Chat 入口（非流式与流式）发给 NB3（所选账户有码 102、默认 2K）的 image_config：宽高比、分辨率与背景为
// ["16:9","4K",2]；分层 SVG 为 [null,"2K",null,2]，回复里 SVG 与 PNG 预览两张 Markdown 图片；image_size auto 不带第 27 项；output_format
// 为 jpeg 时上游请求体与没写时相同（输出格式不发给上游），回复里的 PNG 在本机转成 JPEG（分层 SVG 的 SVG 原样、PNG 预览转 JPEG），没有说明。
// 旧图片模型 I 写宽高比与背景时为 ["16:9"]，写一行说明；写 output_format 时不转换，另写一行说明。带图片设置的请求都不加随机后缀（旧图片模型
// 不写 image_config 时照旧加）
func TestNB3ChatImageConfigApp(t *testing.T) {
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	rows := [][]any{nb3AppRow([]int{21, 47, 49, 102}, nil), old}
	frames := imageV3GoldenFrames(t)
	for _, test := range []struct {
		name, model, config, frame string
		image                      any // GenerationConfig 第 27 项；nil 为不带
		notes                      []string
		markdown                   []string
	}{
		{"宽高比、分辨率与背景", nb3AppID, `{"aspect_ratio":"16:9","image_size":"4k","background":"transparent"}`, "png",
			[]any{"16:9", "4K", float64(2)}, nil, []string{"image/png"}},
		{"分层 SVG", nb3AppID, `{"task":"svg_layering"}`, "svg", []any{nil, "2K", nil, float64(2)}, nil, []string{"image/svg+xml", "image/png"}},
		{"auto", nb3AppID, `{"image_size":"auto"}`, "png", nil, nil, []string{"image/png"}},
		{"输出格式 jpeg", nb3AppID, `{"output_format":"jpeg"}`, "png", []any{nil, "2K"}, nil, []string{"image/jpeg"}},
		{"分层 SVG 要 JPEG", nb3AppID, `{"task":"svg_layering","output_format":"jpg","output_compression":70}`, "svg", []any{nil, "2K", nil, float64(2)}, nil,
			[]string{"image/svg+xml", "image/jpeg"}},
		{"上游给 JPEG 要 PNG", nb3AppID, `{"output_format":"png"}`, "jpeg", []any{nil, "2K"}, nil, []string{"image/png"}},
		{"旧图片模型", imageV3GoldenImage, `{"aspect_ratio":"16:9","background":"transparent","image_size":"auto"}`, "png",
			[]any{"16:9"}, []string{chatImageAppIgnoredNote}, []string{"image/png"}},
		{"旧图片模型写输出格式", imageV3GoldenImage, `{"aspect_ratio":"16:9","output_format":"jpeg"}`, "png",
			[]any{"16:9"}, []string{chatImageAppOutputNote}, []string{"image/png"}},
	} {
		for _, stream := range []bool{false, true} {
			name := fmt.Sprintf("%s/流式=%v", test.name, stream)
			service, upstream := nb3AppService(t, rows, frames[test.frame])
			recorder, _ := nb3AppPost(t, service, "/v1/chat/completions", chatImageAppBody(test.model, stream, "画一只猫", test.config))
			sent := upstream.sent()
			if recorder.Code != http.StatusOK || len(sent) != 1 {
				t.Fatalf("%s：状态 %d，上游 %d 次：%s", name, recorder.Code, len(sent), recorder.Body.String())
			}
			_, generation := nb3AppConfig(t, sent[0])
			var image any
			if len(generation) > 26 {
				image = generation[26]
			}
			if !reflect.DeepEqual(image, test.image) {
				t.Fatalf("%s：GenerationConfig 第 27 项 = %v，期望 %v", name, image, test.image)
			}
			for _, note := range []string{chatImageAppIgnoredNote, chatImageAppOutputNote, chatImageAppSizeAutoNote, chatImageAppTextNote} {
				want := false
				for _, expected := range test.notes {
					want = want || expected == note
				}
				if progressLogged(service, note) != want {
					t.Fatalf("%s：说明 %q 应为 %v：%v", name, note, want, serviceLogMessages(service.requests))
				}
			}
			if mimes := chatImageAppMarkdown(recorder.Body.String()); !reflect.DeepEqual(mimes, test.markdown) {
				t.Fatalf("%s：回复里的 Markdown 图片 %v，期望 %v：%s", name, mimes, test.markdown, recorder.Body.String())
			}
			if autoGoldenNoncePattern.MatchString(sent[0]) {
				t.Fatalf("%s：带图片设置的请求不应加随机后缀", name)
			}
		}
	}

	// 旧图片模型（名字不含 image）不写 image_config 时照旧加随机后缀；写了宽高比后按图片请求处理，与 Gemini 写了 imageConfig 时相同
	service, upstream := nb3AppService(t, rows, frames["png"])
	if recorder, _ := nb3AppPost(t, service, "/v1/chat/completions", chatImageAppBody(imageV3GoldenImage, false, "画一只猫", "")); recorder.Code != http.StatusOK ||
		len(upstream.sent()) != 1 || !autoGoldenNoncePattern.MatchString(upstream.sent()[0]) {
		t.Fatalf("旧图片模型不写 image_config：状态 %d，上游 %v", recorder.Code, upstream.sent())
	}
}

// chatImageAppSplitService 返回协议层与账户目录不一致的生成服务：协议层（号池与别名目录）用 protocolRows 的解析结果，两个账户的目录都用
// accountRows（例如所选账户的目录行还没有 NB3 的新字段，而合并目录已判为 NB3）
func chatImageAppSplitService(t *testing.T, upstream *autoToolsGoldenUpstream, accountRows [][]any, protocolRows [][]any) *trackedService {
	t.Helper()
	transport := &imageV3GoldenTransport{catalog: catalogTestRaw(t, accountRows...)}
	client, err := aistudio.NewClient(aistudio.ClientOptions{Transport: transport, Protected: upstream.protected()})
	if err != nil {
		t.Fatal(err)
	}
	data, err := aistudio.ParseModelCatalogRaw([]byte(transport.catalog))
	if err != nil {
		t.Fatal(err)
	}
	accounts := []string{"alice@example.com", "bob@example.com"}
	for _, account := range accounts {
		client.PrimeAccountCatalog(account, aistudio.BenefitTierFree, data)
	}
	service, _ := firstEventTestService(t, imageV3GoldenClient{client}, 0, accounts...)
	service.repeatNonce.Store(true)
	service.state.Store(serviceRunning)
	service.dataContext = context.Background()
	service.timeout.Store(int64(time.Minute))
	models, err := aistudio.ParseModels(strings.NewReader(catalogTestRaw(t, protocolRows...)))
	if err != nil {
		t.Fatal(err)
	}
	for _, account := range accounts {
		if err := service.pool.SetCatalog(account, aistudio.BenefitTierFree, models); err != nil {
			t.Fatal(err)
		}
	}
	service.replaceModelSnapshot(models)
	return service
}

// TestChatImageSizeAutoOutOfScopeAccountApp 合并目录判为 NB3（协议层收下 image_size auto），所选账户的目录行却不在 NB3 范围（同一 ID 的旧图片
// 模型行）：上游请求体与没写 image_config 时逐字节相同（旧编码器默认 [null,"1K"]），写一行说明；同样情形下 Gemini 写的 imageSize auto 照旧
// 原样发送 [null,"auto"]
func TestChatImageSizeAutoOutOfScopeAccountApp(t *testing.T) {
	oldRow := imageV3GoldenRow(nb3AppID, []int{21, 47, 49}, 32768)
	oldRow[75], oldRow[76] = []int{1, 3}, []int{1, 2, 3, 4}
	stream := autoGoldenStream(autoGoldenText, autoGoldenStop)
	send := func(path, body string) (string, *trackedService) {
		t.Helper()
		upstream := &autoToolsGoldenUpstream{streams: []string{stream}}
		service := chatImageAppSplitService(t, upstream, [][]any{oldRow}, [][]any{nb3AppRow([]int{21, 47, 49, 102}, nil)})
		recorder, _ := nb3AppPost(t, service, path, body)
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 {
			t.Fatalf("%s：状态 %d，上游 %d 次：%s", body, recorder.Code, len(sent), recorder.Body.String())
		}
		return sent[0], service
	}
	for _, stream := range []bool{false, true} {
		plain, plainService := send("/v1/chat/completions", chatImageAppBody(nb3AppID, stream, "画一只猫", ""))
		if _, generation := nb3AppConfig(t, plain); len(generation) <= 26 || !reflect.DeepEqual(generation[26], []any{nil, "1K"}) {
			t.Fatalf("没写 image_config：%v", generation)
		}
		if progressLogged(plainService, chatImageAppSizeAutoNote) {
			t.Fatal("没写 image_config 时不应写说明")
		}
		with, service := send("/v1/chat/completions", chatImageAppBody(nb3AppID, stream, "画一只猫", `{"image_size":"auto"}`))
		if with != plain {
			t.Fatalf("流式=%v：Chat 的 auto 落到不在范围的账户，上游请求体应与没写时相同\n%s\n%s", stream, with, plain)
		}
		if !progressLogged(service, chatImageAppSizeAutoNote) {
			t.Fatalf("流式=%v：应写说明：%v", stream, serviceLogMessages(service.requests))
		}
	}
	gemini, service := send("/v1beta/models/"+nb3AppID+":generateContent",
		`{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],"generationConfig":{"imageConfig":{"imageSize":"auto"}}}`)
	if _, generation := nb3AppConfig(t, gemini); len(generation) <= 26 || !reflect.DeepEqual(generation[26], []any{nil, "auto"}) ||
		progressLogged(service, chatImageAppSizeAutoNote) {
		t.Fatalf("Gemini 的 auto 应照旧原样发送：%v", generation)
	}
}

// chatImageAppRelayBody 返回经 new-api 的 OpenAI 渠道（没打开“透传请求体”）转发来的 Chat 请求体：它按自己的字段重新拼请求，顶层 image_config 不在
// 里面，图片设置只剩 imageConfig（config）与 extra_body.google.image_config（extra），空串为不写
func chatImageAppRelayBody(model string, config string, extra string) string {
	body := `{"model":"` + model + `","messages":[{"role":"user","content":"画一只猫"}],"stream":true,"stream_options":{"include_usage":true},"temperature":0.7`
	if extra != "" {
		body += `,"extra_body":{"google":{"image_config":` + extra + `}}`
	}
	if config != "" {
		body += `,"imageConfig":` + config
	}
	return body + `}`
}

// TestNB3ChatImageRelayApp new-api 转发来的两种图片设置：NB3 发往 Playground 的第 27 项、发往 Build 的 imageConfig 都照写的来，两处都写时每一项先取
// imageConfig 的，写得不同时记一行；输出格式在本机转换；旧图片模型只取宽高比与分辨率，背景记一行。文本模型发往上游的请求体与没写时逐字节相同
// （随机后缀除外），记一行
func TestNB3ChatImageRelayApp(t *testing.T) {
	const (
		conflictNote = "图片设置在几处写得不同："
		ignoredNote  = "imageConfig.background、task 只对 Nano Banana 3 这类图片模型生效，已忽略；宽高比与分辨率照常生效"
		textNote     = "imageConfig、extra_body.google.image_config 只对图片模型生效（" + imageV3GoldenText + " 不是图片模型），已忽略，发出的请求与没写时相同"
	)
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	nb3 := nb3AppRow([]int{21, 47, 49, 102}, nil)
	frames := imageV3GoldenFrames(t)
	for _, test := range []struct {
		name, model, config, extra, frame string
		image                             []any
		// build 为发往 Build 的 imageConfig 片段，空串为不查
		build    string
		notes    []string
		markdown []string
	}{
		{"imageConfig", nb3AppID, `{"aspectRatio":"16:9","imageSize":"4K","background":"TRANSPARENT"}`, "", "png",
			[]any{"16:9", "4K", float64(2)}, `\"imageConfig\":{\"aspectRatio\":\"16:9\",\"imageSize\":\"4K\"}`, nil, []string{"image/png"}},
		{"extra_body", nb3AppID, "", `{"aspect_ratio":"16:9","image_size":"1K"}`, "jpeg",
			[]any{"16:9", "1K"}, `\"imageConfig\":{\"aspectRatio\":\"16:9\",\"imageSize\":\"1K\"}`, nil, []string{"image/jpeg"}},
		{"两处各写几项", nb3AppID, `{"task":"SVG_LAYERING"}`, `{"aspect_ratio":"3:4"}`, "svg",
			[]any{"3:4", "2K", nil, float64(2)}, "", nil, []string{"image/svg+xml", "image/png"}},
		{"两处写得不同", nb3AppID, `{"imageSize":"1K","aspectRatio":"1:1"}`, `{"image_size":"4K","aspect_ratio":"1:1"}`, "png",
			[]any{"1:1", "1K"}, `\"imageConfig\":{\"aspectRatio\":\"1:1\",\"imageSize\":\"1K\"}`,
			[]string{conflictNote + "image_size 以 imageConfig 为准"}, []string{"image/png"}},
		{"输出格式", nb3AppID, `{"imageOutputOptions":{"mimeType":"IMAGE_JPEG","compressionQuality":80}}`, "", "png",
			[]any{nil, "2K"}, "", nil, []string{"image/jpeg"}},
		{"旧图片模型", imageV3GoldenImage, `{"aspectRatio":"16:9","background":"OPAQUE"}`, "", "png",
			[]any{"16:9"}, "", []string{ignoredNote}, []string{"image/png"}},
	} {
		service, upstream := nb3AppService(t, [][]any{nb3, old}, frames[test.frame])
		recorder, _ := nb3AppPost(t, service, "/v1/chat/completions", chatImageAppRelayBody(test.model, test.config, test.extra))
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 {
			t.Fatalf("%s：状态 %d，上游 %d 次：%s", test.name, recorder.Code, len(sent), recorder.Body.String())
		}
		if _, generation := nb3AppConfig(t, sent[0]); len(generation) < 27 || !reflect.DeepEqual(generation[26], any(test.image)) {
			t.Fatalf("%s：GenerationConfig = %v，期望第 27 项 %v", test.name, generation, test.image)
		}
		if mimes := chatImageAppMarkdown(recorder.Body.String()); !reflect.DeepEqual(mimes, test.markdown) {
			t.Fatalf("%s：回复里的 Markdown 图片 %v，期望 %v", test.name, mimes, test.markdown)
		}
		for _, note := range test.notes {
			if !progressLogged(service, note) {
				t.Fatalf("%s：没有说明 %q：%v", test.name, note, serviceLogMessages(service.requests))
			}
		}
		if logged := progressLogged(service, conflictNote) || progressLogged(service, "已忽略"); logged != (len(test.notes) > 0) {
			t.Fatalf("%s：说明 %v", test.name, serviceLogMessages(service.requests))
		}
		if test.build == "" {
			continue
		}
		build := &longRuntimeUpstream{streams: []string{buildStreamOf([]string{"好的"}, "STOP", "", false)}}
		service = nb3BuildService(t, build, nb3)
		recorder, _ = nb3AppPost(t, service, "/v1/chat/completions", chatImageAppRelayBody(test.model, test.config, test.extra))
		if bodies := build.sentBodies(); recorder.Code != http.StatusOK || len(bodies) != 1 || !strings.Contains(bodies[0], test.build) {
			t.Fatalf("%s 经 Build：状态 %d，上游 %v：%s", test.name, recorder.Code, bodies, recorder.Body.String())
		}
	}

	text := func(config, extra string) (string, *trackedService) {
		t.Helper()
		service, upstream := nb3AppService(t, [][]any{nb3AppTextRow(nil), nb3}, autoGoldenStream(autoGoldenText, autoGoldenStop))
		recorder, _ := nb3AppPost(t, service, "/v1/chat/completions", chatImageAppRelayBody(imageV3GoldenText, config, extra))
		sent := upstream.sent()
		if recorder.Code != http.StatusOK || len(sent) != 1 || !autoGoldenNoncePattern.MatchString(sent[0]) {
			t.Fatalf("文本模型：状态 %d，上游 %v：%s", recorder.Code, sent, recorder.Body.String())
		}
		return autoGoldenNoncePattern.ReplaceAllString(sent[0], "<nonce>"), service
	}
	plain, _ := text("", "")
	with, service := text(`{"aspectRatio":"16:9","imageSize":"4K","task":7}`, `"x"`)
	if with != plain || !progressLogged(service, textNote) {
		t.Fatalf("文本模型：上游请求体应与没写时相同，并记一行：%v\n%s\n%s", serviceLogMessages(service.requests), with, plain)
	}
}
