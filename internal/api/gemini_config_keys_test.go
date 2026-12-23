package api

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// geminiConfigOf 按 Gemini 入口的顺序解码一份请求（body 为 contents 之外的字段），返回键名统一之后的 generationConfig
func geminiConfigOf(t *testing.T, body string) (geminiGenerationConfig, error) {
	t.Helper()
	var request geminiRequest
	decodeInto(t, `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],`+body+`}`, &request)
	err := request.normalizeVariants()
	return request.GenerationConfig, err
}

// mustGeminiConfig 同 geminiConfigOf，出错时测试失败
func mustGeminiConfig(t *testing.T, body string) geminiGenerationConfig {
	t.Helper()
	config, err := geminiConfigOf(t, body)
	if err != nil {
		t.Fatalf("%s：%v", body, err)
	}
	return config
}

// TestGeminiLiteLLMRequest LiteLLM 经 Gemini 渠道实际发出的请求体（testdata/gemini_litellm_request.json：用 LiteLLM 1.115.0 向本机假服务器发一次，
// 原样存下）：generationConfig 里 snake_case 与 camelCase 混着写。生成（流式与非流式）交给生成服务的请求与全部写成 camelCase 时完全相同，
// countTokens 照常计数。原先这份请求里的 snake_case 键全部丢掉，只剩 temperature、seed 与 thinkingConfig
func TestGeminiLiteLLMRequest(t *testing.T) {
	fixture, err := os.ReadFile("testdata/gemini_litellm_request.json")
	if err != nil {
		t.Fatal(err)
	}
	const schema = `{"type":"object","properties":{"user_name":{"type":"string"},"max_output_tokens":{"type":"integer"},"age":{"type":"integer"}},"required":["user_name"]}`
	const camel = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"systemInstruction":{"parts":[{"text":"be brief"}]},"generationConfig":{
		"temperature":0.3,"topP":0.8,"topK":20,"candidateCount":1,"stopSequences":["END"],"maxOutputTokens":1000,"seed":7,
		"responseMimeType":"application/json","responseJsonSchema":` + schema + `,"thinkingConfig":{"thinkingBudget":1024,"includeThoughts":true}}}`
	for _, method := range []string{"generateContent", "streamGenerateContent"} {
		send := func(body string) aistudio.GenerateRequest {
			service := &mediaFilterService{}
			recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), "/v1beta/models/test-model:"+method, body, nil)
			if recorder.Code != http.StatusOK || service.last == nil {
				t.Fatalf("%s：%d %s", method, recorder.Code, recorder.Body.String())
			}
			service.last.ID = ""
			return *service.last
		}
		got, want := send(string(fixture)), send(camel)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s 应与 camelCase 写法相同\n得到 %+v\n期望 %+v", method, got, want)
		}
		config := got.Config
		if config.MaxOutputTokens == nil || *config.MaxOutputTokens != 1000 || config.TopP == nil || *config.TopP != 0.8 || config.TopK == nil || *config.TopK != 20 ||
			!slices.Equal(config.StopSequences, []string{"END"}) || config.ResponseMIMEType != "application/json" || string(config.ResponseSchema) != schema ||
			config.ThinkingBudget == nil || *config.ThinkingBudget != 1024 || got.System != "be brief" {
			t.Fatalf("%s：参数没有全部生效：%+v", method, config)
		}
	}
	for _, body := range []string{string(fixture), `{"generateContentRequest":` + strings.TrimSpace(string(fixture)) + `}`} {
		service := &mediaFilterService{}
		recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), "/v1beta/models/test-model:countTokens", body, nil)
		if recorder.Code != http.StatusOK || service.counted == nil || service.counted.System != "be brief" || len(service.counted.Contents) != 1 {
			t.Fatalf("countTokens：%d %s %+v", recorder.Code, recorder.Body.String(), service.counted)
		}
	}
}

// TestGeminiConfigSnakeKeys generationConfig 里每个字段（含各层嵌套对象与数组里的对象）写成 snake_case 时，解码结果与 camelCase 写法相同；
// 直接写、放在 generateContentRequest 与 requests 包装里都一样。结构体新增字段时这里也要补上（开头检查没有漏掉的字段）
func TestGeminiConfigSnakeKeys(t *testing.T) {
	pairs := []struct{ camel, snake string }{
		{`"temperature":0.5,"seed":9007199254740993`, `"temperature":0.5,"seed":9007199254740993`},
		{`"topP":0.8,"topK":20`, `"top_p":0.8,"top_k":20`},
		{`"candidateCount":1,"maxOutputTokens":1000`, `"candidate_count":1,"max_output_tokens":1000`},
		{`"stopSequences":["a_b","END"]`, `"stop_sequences":["a_b","END"]`},
		{`"responseMimeType":"application/json"`, `"response_mime_type":"application/json"`},
		{`"responseSchema":{"type":"object"}`, `"response_schema":{"type":"object"}`},
		{`"responseJsonSchema":{"type":"array"}`, `"response_json_schema":{"type":"array"}`},
		{`"responseModalities":["AUDIO"]`, `"response_modalities":["AUDIO"]`},
		{`"mediaResolution":"MEDIA_RESOLUTION_LOW"`, `"media_resolution":"MEDIA_RESOLUTION_LOW"`},
		{`"thinkingConfig":{"thinkingBudget":512,"thinkingLevel":"low","includeThoughts":false}`,
			`"thinking_config":{"thinking_budget":512,"thinking_level":"low","include_thoughts":false}`},
		{`"imageConfig":{"aspectRatio":"16:9","imageSize":"4K","background":"opaque","task":"upscale","outputMimeType":"image/jpeg","outputCompressionQuality":80,"imageOutputOptions":{"compressionQuality":60,"mimeType":"image/png"}}`,
			`"image_config":{"aspect_ratio":"16:9","image_size":"4K","background":"opaque","task":"upscale","output_mime_type":"image/jpeg","output_compression_quality":80,"image_output_options":{"compression_quality":60,"mime_type":"image/png"}}`},
		{`"videoConfig":{"task":"edit","aspectRatio":"9:16","durationSeconds":8,"resolution":"720p","frameRate":24}`,
			`"video_config":{"task":"edit","aspect_ratio":"9:16","duration_seconds":8,"resolution":"720p","frame_rate":24}`},
		{`"speechConfig":{"voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Kore"}},"multiSpeakerVoiceConfig":{"mode":"m","speakerVoiceConfigs":[{"speaker":"A","voiceConfig":{"prebuiltVoiceConfig":{"voiceName":"Puck"}}}]}}`,
			`"speech_config":{"voice_config":{"prebuilt_voice_config":{"voice_name":"Kore"}},"multi_speaker_voice_config":{"mode":"m","speaker_voice_configs":[{"speaker":"A","voice_config":{"prebuilt_voice_config":{"voice_name":"Puck"}}}]}}`},
		{`"transcriptionConfig":{"languageCodes":["en"],"customVocabulary":["snake_word"],"wordTimestamps":true,"speakerLabels":true,"smartTranscription":true}`,
			`"transcription_config":{"language_codes":["en"],"custom_vocabulary":["snake_word"],"word_timestamps":true,"speaker_labels":true,"smart_transcription":true}`},
		{`"responseFormat":[{"text":{"mimeType":"APPLICATION_JSON","schema":{"type":"object"}}},{"image":{"aspectRatio":"1:1","imageSize":"2K","mimeType":"IMAGE_PNG"}},{"video":{"aspectRatio":"9:16","duration":"8s","frameRate":24}}]`,
			`"response_format":[{"text":{"mime_type":"APPLICATION_JSON","schema":{"type":"object"}}},{"image":{"aspect_ratio":"1:1","image_size":"2K","mime_type":"IMAGE_PNG"}},{"video":{"aspect_ratio":"9:16","duration":"8s","frame_rate":24}}]`},
	}
	var camels, snakes []string
	for _, pair := range pairs {
		camels, snakes = append(camels, pair.camel), append(snakes, pair.snake)
	}
	allCamel, allSnake := strings.Join(camels, ","), strings.Join(snakes, ",")
	want := mustGeminiConfig(t, `"generationConfig":{`+allCamel+`}`)
	value := reflect.ValueOf(want)
	for index := range value.NumField() {
		if value.Field(index).IsZero() {
			t.Fatalf("generationConfig 新增的 %s 没有写进对照表", value.Type().Field(index).Name)
		}
	}
	// 每次只把一个字段写成 snake_case（其余仍是 camelCase），再试外层 camelCase、只有里面几层是 snake_case，最后全部写成 snake_case
	bodies := []string{allSnake}
	for index, pair := range pairs {
		mixed := slices.Clone(camels)
		mixed[index] = pair.snake
		bodies = append(bodies, strings.Join(mixed, ","))
		camelName, _, _ := strings.Cut(pair.camel, ":")
		snakeName, _, _ := strings.Cut(pair.snake, ":")
		mixed[index] = strings.Replace(pair.snake, snakeName, camelName, 1)
		bodies = append(bodies, strings.Join(mixed, ","))
	}
	for _, body := range bodies {
		if got := mustGeminiConfig(t, `"generationConfig":{`+body+`}`); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s\n得到 %+v\n期望 %+v", body, got, want)
		}
		message := `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{` + body + `}}`
		for _, wrapped := range []string{`{"generateContentRequest":` + message + `}`, `{"requests":[` + message + `]}`, `{"requests":[{"generateContentRequest":` + message + `}]}`} {
			var request geminiRequest
			decodeInto(t, wrapped, &request)
			if err := request.normalizeVariants(); err != nil || !reflect.DeepEqual(request.GenerationConfig, want) {
				t.Fatalf("%s：%v\n得到 %+v\n期望 %+v", wrapped, err, request.GenerationConfig, want)
			}
		}
	}
	// 图片参数的原文另在 imageOptions 里取（imageOutputOptions 里的键也要统一）
	options := mustGeminiConfig(t, `"generationConfig":{`+allSnake+`}`).imageOptions()
	if !reflect.DeepEqual(options, want.imageOptions()) || string(options.output[1].mime) != `"image/png"` || string(options.output[1].compression) != "60" {
		t.Fatalf("图片参数：%+v", options)
	}
}

// TestGeminiConfigSchemaUntouched 结构化输出的 Schema 里是用户自己的属性名：键名与参数同名（top_p、response_schema）、属性的先后顺序、<、>、& 都原样保留，
// 不论 Schema 自己的字段名写成哪种、旁边有没有别的 snake_case 键
func TestGeminiConfigSchemaUntouched(t *testing.T) {
	const schema = `{"type":"object","properties":{"z_name":{"type":"string","description":"a<b> & c"},"top_p":{"type":"number"},"response_schema":{"type":"object","properties":{"inner_key":{"type":"string"}}},"a_key":{"$ref":"#/$defs/my_def"}},"required":["z_name","a_key"],"$defs":{"my_def":{"type":"string","enum":["snake_value"]}}}`
	for _, body := range []string{
		`"response_schema":` + schema, `"response_json_schema":` + schema, `"response_format":{"text":{"mime_type":"APPLICATION_JSON","schema":` + schema + `}}`,
		`"top_p":0.5,"responseSchema":` + schema, `"top_p":0.5,"responseJsonSchema":` + schema, `"top_p":0.5,"ResponseSchema":` + schema,
		`"responseFormat":{"text":{"mime_type":"APPLICATION_JSON","schema":` + schema + `}}`,
		`"responseSchema":null,"response_schema":` + schema, `"responseSchema":` + schema + `,"response_schema":{"properties":{"other_key":{}}}`,
	} {
		var request geminiRequest
		decodeInto(t, `{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generationConfig":{`+body+`}}`, &request)
		if err := request.normalizeVariants(); err != nil {
			t.Fatal(err)
		}
		generate, err := request.toGenerateRequest("id", "test-model")
		if err != nil || string(generate.Config.ResponseSchema) != schema {
			t.Fatalf("%s：%v\n得到 %s\n期望 %s", body, err, generate.Config.ResponseSchema, schema)
		}
	}
	// 没有 snake_case 键时原文不动，Schema 里的空白也保留
	const spaced = `{ "type" : "object",  "properties" : { "z_name" : { "type" : "string" } } }`
	if config := mustGeminiConfig(t, `"generationConfig":{"topP":0.5,"responseSchema":`+spaced+`,"_responseJsonSchema":`+schema+`}`); string(config.ResponseSchema) != spaced {
		t.Fatalf("只用 camelCase 时 Schema 变了：%s", config.ResponseSchema)
	}
	// 整个写成 generation_config 时属性名同样不改（照旧重新序列化一遍，属性按名字排序，按内容比较）
	for _, key := range []string{"response_schema", "responseSchema", "ResponseSchema", "response_json_schema", "_responseJsonSchema"} {
		config := mustGeminiConfig(t, `"generation_config":{"`+key+`":`+schema+`,"top_p":0.5}`)
		var got, want any
		raw := slices.Concat(config.ResponseSchema, config.ResponseJSONSchema)
		if err := json.Unmarshal(raw, &got); err != nil || json.Unmarshal([]byte(schema), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("generation_config 的 %s：%v %s", key, err, raw)
		}
	}
	// generationConfig 不认识的 _responseJsonSchema 照旧忽略，旁边的 snake_case 键照常生效
	config := mustGeminiConfig(t, `"generationConfig":{"_responseJsonSchema":`+schema+`,"top_p":0.5}`)
	if config.ResponseJSONSchema != nil || config.TopP == nil || *config.TopP != 0.5 {
		t.Fatalf("_responseJsonSchema：%+v", config)
	}
}

// TestGeminiConfigBothSpellings 同一个字段两种写法都有时以 camelCase 为准（写成 null 或空字符串算没写），两边都是对象时逐个字段合并；generationConfig 与
// generation_config 都写时按同一规则合并，原先整个丢掉 generation_config。结果与书写顺序无关，整个 generation_config 里混写时也一样（原先取哪个是随机的）
func TestGeminiConfigBothSpellings(t *testing.T) {
	const schema = `{"type":"object","properties":{"user_name":{"type":"string"}}}`
	for _, test := range []struct{ name, camel, snake, want string }{
		{"以 camelCase 为准", `"topP":0.5`, `"top_p":0.9`, `"topP":0.5`},
		{"camelCase 写 0 也算写了", `"topK":0,"maxOutputTokens":0`, `"top_k":5,"max_output_tokens":100`, `"topK":0,"maxOutputTokens":0`},
		{"camelCase 为 null 算没写", `"topP":null,"seed":3`, `"top_p":0.9`, `"topP":0.9,"seed":3`},
		{"camelCase 为空字符串算没写", `"mediaResolution":"","seed":3`, `"media_resolution":"MEDIA_RESOLUTION_LOW"`, `"mediaResolution":"MEDIA_RESOLUTION_LOW","seed":3`},
		{"snake_case 为 null", `"topP":0.5`, `"top_p":null`, `"topP":0.5`},
		{"不同的字段都生效", `"topP":0.5`, `"top_k":5`, `"topP":0.5,"topK":5`},
		{"对象逐个字段合并", `"thinkingConfig":{"thinkingLevel":"low"}`, `"thinking_config":{"thinking_level":"high","include_thoughts":false}`,
			`"thinkingConfig":{"thinkingLevel":"low","includeThoughts":false}`},
		{"数组整个以 camelCase 为准", `"stopSequences":["A"]`, `"stop_sequences":["B","C"]`, `"stopSequences":["A"]`},
		{"Schema 不合并", `"responseSchema":` + schema, `"response_schema":{"description":"d","properties":{"other_key":{}}}`, `"responseSchema":` + schema},
		{"Schema 为 null 算没写", `"responseSchema":null,"seed":3`, `"response_schema":` + schema, `"responseSchema":` + schema + `,"seed":3`},
	} {
		want := mustGeminiConfig(t, `"generationConfig":{`+test.want+`}`)
		for _, body := range []string{
			`"generationConfig":{` + test.camel + `,` + test.snake + `}`, `"generationConfig":{` + test.snake + `,` + test.camel + `}`,
			`"generationConfig":{` + test.camel + `},"generation_config":{` + test.snake + `}`, `"generation_config":{` + test.snake + `},"generationConfig":{` + test.camel + `}`,
			`"generation_config":{` + test.camel + `,` + test.snake + `}`, `"generation_config":{` + test.snake + `,` + test.camel + `}`,
		} {
			// Go 的 map 遍历顺序随机，多跑几次
			for range 20 {
				if got := mustGeminiConfig(t, body); !sameGeminiConfig(got, want) {
					t.Fatalf("%s：%s\n得到 %+v\n期望 %+v", test.name, body, got, want)
				}
			}
		}
	}
	// 只有一边有内容时与原先相同：generationConfig 为空对象时用 generation_config，generation_config 为 null 或不是对象时只看 generationConfig
	for body, want := range map[string]string{
		`"generationConfig":{},"generation_config":{"top_k":5}`:   `"topK":5`,
		`"generationConfig":null,"generation_config":{"top_k":5}`: `"topK":5`,
		`"generationConfig":{"topK":5},"generation_config":null`:  `"topK":5`,
		`"generationConfig":{"top_k":5},"generation_config":"x"`:  `"topK":5`,
	} {
		if got, want := mustGeminiConfig(t, body), mustGeminiConfig(t, `"generationConfig":{`+want+`}`); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s：%+v", body, got)
		}
	}
}

// sameGeminiConfig 比较两份配置；整个 generation_config 解码时 Schema 照旧重新序列化一遍（属性按名字排序），Schema 按内容比较
func sameGeminiConfig(left geminiGenerationConfig, right geminiGenerationConfig) bool {
	var leftSchema, rightSchema any
	if len(left.ResponseSchema) > 0 && json.Unmarshal(left.ResponseSchema, &leftSchema) != nil || len(right.ResponseSchema) > 0 && json.Unmarshal(right.ResponseSchema, &rightSchema) != nil {
		return false
	}
	left.ResponseSchema, right.ResponseSchema = nil, nil
	return reflect.DeepEqual(leftSchema, rightSchema) && reflect.DeepEqual(left, right)
}

// TestGeminiConfigErrors 只用 camelCase 时 400 文案与 ea290bf 逐字节相同（在 ea290bf 的副本里跑出的原文），放在各层包装里也一样；snake_case 键的值
// 写错时与 camelCase 写法一样返回 400（原先整个键被丢掉，不报错）
func TestGeminiConfigErrors(t *testing.T) {
	const top = "json: cannot unmarshal string into Go struct field geminiGenerationConfig."
	for _, test := range []struct{ body, message string }{
		{`{"generationConfig":"x"}`, "json: cannot unmarshal string into Go struct field geminiRequest.generationConfig of type api.geminiGenerationConfig"},
		{`{"generationConfig":{"topK":"x"}}`, top + "generationConfig.topK of type int"},
		{`{"generationConfig":{"responseFormat":{"image":{"aspectRatio":1}}}}`,
			"json: cannot unmarshal number into Go struct field geminiGenerationConfig.generationConfig.responseFormat.image.aspectRatio of type string"},
		{`{"generateContentRequest":{"generationConfig":{"topK":"x"}}}`, top + "generateContentRequest.generationConfig.topK of type int"},
		{`{"requests":[{"generationConfig":{"imageConfig":{"imageSize":4}}}]}`,
			"json: cannot unmarshal number into Go struct field geminiImageConfig.requests.generationConfig.imageConfig.imageSize of type string"},
		{`{"requests":[{"generateContentRequest":{"generationConfig":{"topK":"x"}}}]}`, top + "requests.generateContentRequest.generationConfig.topK of type int"},
		{`{"generation_config":{"top_k":"x"}}`, "generation_config: " + top + "topK of type int"},
		{`{"generationConfig":{"candidateCount":2}}`, "generationConfig.candidateCount must be 1"},
		{`{"generationConfig":{"top_k":"x"}}`, top + "generationConfig.topK of type int"},
		{`{"generationConfig":{"candidate_count":2}}`, "generationConfig.candidateCount must be 1"},
		{`{"generationConfig":{"topP":0.5},"generation_config":{"top_k":"x"}}`, top + "generationConfig.topK of type int"},
	} {
		body := strings.TrimSuffix(test.body, "}") + `,"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
		for _, method := range []string{"generateContent", "streamGenerateContent", "countTokens"} {
			service := &mediaFilterService{}
			recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), "/v1beta/models/test-model:"+method, body, nil)
			want := `{"error":{"code":400,"message":` + mustJSONText(t, test.message) + `,"status":"INVALID_ARGUMENT"}}`
			if recorder.Code != http.StatusBadRequest || strings.TrimSpace(recorder.Body.String()) != want || service.last != nil || service.counted != nil {
				t.Fatalf("%s %s：%d %s\n期望 %s", method, body, recorder.Code, recorder.Body.String(), want)
			}
		}
	}
}
