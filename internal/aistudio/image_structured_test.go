package aistudio

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// NB3 不支持结构化输出：responseMimeType 与 Schema 不发给上游（image_scope.go 的 prepareImageStructuredOutput）

const structuredTestSchema = `{"type":"object","properties":{"title":{"type":"string"}},"required":["title"]}`

// TestPrepareImageStructuredOutput 目录行属于 NB3 范围时去掉 responseMimeType 与 Schema：要求结构化输出的写一行 WARN，写明去掉了哪几项；只写了纯文本的写
// 一行 INFO；没写的不动、不写。旧图片模型、默认 1K 的图片模型与文本模型原样不动。配置的其他字段与客户端给的 Schema 都不变
func TestPrepareImageStructuredOutput(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(), nb3Row("nb3-default-2k", []int{21, 47, 49}, func(row []any) { row[90] = 2 }), nb3OldImageRow("golden-banana", nil),
		nb3OldImageRow("image-default-1k", func(row []any) { row[90] = 1 }), nb3TextRow())
	const (
		both   = "Nano Banana 3 不支持结构化输出（官方说明），responseMimeType、responseSchema 未发送，其余照常发送，回复不一定是 JSON"
		format = "Nano Banana 3 不支持结构化输出（官方说明），responseMimeType 未发送，其余照常发送，回复不一定是 JSON"
		schema = "Nano Banana 3 不支持结构化输出（官方说明），responseSchema 未发送，其余照常发送，回复不一定是 JSON"
	)
	temperature := 0.5
	for _, test := range []struct {
		name, mime, schema string
		note, info         string
	}{
		{"没写", "", "", "", ""},
		{"JSON 模式", "application/json", "", format, ""},
		{"JSON 模式与 Schema", "application/json", structuredTestSchema, both, ""},
		{"只有 Schema", "", structuredTestSchema, schema, ""},
		{"纯文本与 Schema", "text/plain", structuredTestSchema, both, ""},
		{"枚举", "text/x.enum", `{"type":"string","enum":["a","b"]}`, both, ""},
		{"JSON 大小写与空白", " Application/JSON ", "", format, ""},
		{"纯文本", "text/plain", "", "", imageTextFormatInfo},
		{"纯文本大小写与空白", " TEXT/PLAIN ", "", "", imageTextFormatInfo},
		{"只有空白", " ", "", "", imageTextFormatInfo},
	} {
		for id, scoped := range map[string]bool{nb3TestID: true, "nb3-default-2k": true, "golden-banana": false, "image-default-1k": false, "golden-text": false} {
			client := GenerateRequest{Model: id, System: "你是画师", Config: GenerationConfig{ResponseMIMEType: test.mime, Temperature: &temperature,
				ResponseModalities: []ResponseModality{ResponseModalityText}, ImageConfig: &ImageConfig{ImageSize: "4K"}}}
			if test.schema != "" {
				client.Config.ResponseSchema = json.RawMessage(test.schema)
			}
			request, want := client, client
			note, info := prepareImageStructuredOutput(&request, catalog.entries[id])
			if scoped {
				want.Config.ResponseMIMEType, want.Config.ResponseSchema = "", nil
				if note != test.note || info != test.info {
					t.Errorf("%s × %s：说明 %q、%q，期望 %q、%q", test.name, id, note, info, test.note, test.info)
				}
			} else if note != "" || info != "" {
				t.Errorf("%s × %s：不在范围却写了说明 %q、%q", test.name, id, note, info)
			}
			if !reflect.DeepEqual(request, want) {
				t.Errorf("%s × %s：请求 %+v\n期望 %+v", test.name, id, request.Config, want.Config)
			}
			if string(client.Config.ResponseSchema) != test.schema {
				t.Errorf("%s × %s：客户端的 Schema 被改动：%s", test.name, id, client.Config.ResponseSchema)
			}
		}
	}
}

// TestGenerateImageStructuredOutput 经 Client.Generate：NB3 要求结构化输出时，Playground 与 Build 的请求体都与没写时逐字节相同、写一行，Schema 写得对不对、要不要
// 降级都一样；报告的实际输入不算 Schema 说明的字数。与别的去掉项（最大输出、512）各写各的。旧图片模型照旧发送。本地校验不过时不写
func TestGenerateImageStructuredOutput(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(), nb3OldImageRow("golden-banana", nil))
	send := func(t *testing.T, model string, config GenerationConfig, build bool) (string, []string, []string, SentInput, error) {
		t.Helper()
		response := streamResponse(imageToolsStream)
		if build {
			response = streamResponse("[[" + buildPlainItems(buildPlainChunk(`{"text":"好的"}`, "STOP")) + "]]")
		}
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){response}}
		client := regenClient(t, "test", upstream)
		client.catalogs["alice@example.com"] = catalog
		notes, infos := &noteRecorder{}, &infoRecorder{}
		var sent SentInput
		ctx := ContextWithSentInputObserver(infos.context(notes.context(context.Background())), func(input SentInput) { sent = input })
		if build {
			ctx = buildTestContext(ctx)
		}
		request := regenRequest(model)
		request.Config = config
		events, err := client.Generate(ctx, request)
		if err != nil {
			if len(upstream.bodies) != 0 {
				t.Fatalf("出错时不应发上游：%q", upstream.bodies)
			}
			return "", notes.notes, infos.infos, sent, err
		}
		collectEvents(t, events)
		return upstream.bodies[0], notes.notes, infos.infos, sent, nil
	}
	const format = "application/json"
	// uniqueItems 编不进 Playground 的 Schema，旧图片模型照旧把完整 Schema 附在说明里
	degraded := json.RawMessage(`{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string"},"uniqueItems":true}}}`)
	both := imageStructuredOutputNote([]string{"responseMimeType", "responseSchema"})
	for _, build := range []bool{false, true} {
		plain, _, _, _, err := send(t, nb3TestID, GenerationConfig{}, build)
		if err != nil {
			t.Fatal(err)
		}
		for _, test := range []struct {
			name   string
			config GenerationConfig
			note   string
		}{
			{"JSON 模式", GenerationConfig{ResponseMIMEType: format}, imageStructuredOutputNote([]string{"responseMimeType"})},
			{"JSON 模式与 Schema", GenerationConfig{ResponseMIMEType: format, ResponseSchema: json.RawMessage(structuredTestSchema)}, both},
			{"降级的 Schema", GenerationConfig{ResponseMIMEType: format, ResponseSchema: degraded}, both},
			{"写错的 Schema", GenerationConfig{ResponseMIMEType: format, ResponseSchema: json.RawMessage(`"不是对象"`)}, both},
		} {
			body, notes, infos, sent, err := send(t, nb3TestID, test.config, build)
			if err != nil || body != plain || !slices.Equal(notes, []string{test.note}) || slices.Contains(infos, imageTextFormatInfo) || sent.SchemaHintChars != 0 {
				t.Errorf("%s（Build %v）：错误 %v，说明 %q、%q，Schema 说明 %d 字，请求体\n%s\n没写时\n%s", test.name, build, err, notes, infos, sent.SchemaHintChars, body, plain)
			}
		}
		body, notes, infos, _, err := send(t, nb3TestID, GenerationConfig{ResponseMIMEType: "text/plain"}, build)
		if err != nil || body != plain || len(notes) != 0 || !slices.Contains(infos, imageTextFormatInfo) {
			t.Errorf("纯文本（Build %v）：错误 %v，说明 %q、%q，请求体 %s", build, err, notes, infos, body)
		}

		// 不在 NB3 范围的旧图片模型照旧发送
		structured := GenerationConfig{ResponseMIMEType: format, ResponseSchema: degraded}
		body, notes, _, sent, err := send(t, "golden-banana", structured, build)
		if err != nil || len(notes) != 0 || !strings.Contains(body, format) || !strings.Contains(body, "uniqueItems") || (sent.SchemaHintChars > 0) == build {
			t.Errorf("旧图片模型（Build %v）：错误 %v，说明 %q，Schema 说明 %d 字，请求体 %s", build, err, notes, sent.SchemaHintChars, body)
		}
	}

	limit := int64(1000)
	_, notes, _, _, err := send(t, nb3TestID, GenerationConfig{ResponseMIMEType: format, MaxOutputTokens: &limit, ImageConfig: &ImageConfig{ImageSize: "512"}}, false)
	if want := []string{nb3MaxOutputNotSentNote, ImageV3Size512Note, imageStructuredOutputNote([]string{"responseMimeType"})}; err != nil || !slices.Equal(notes, want) {
		t.Errorf("与其他说明一起：错误 %v，说明 %q，期望 %q", err, notes, want)
	}
	_, notes, infos, _, err := send(t, nb3TestID, GenerationConfig{ResponseMIMEType: format, MediaResolution: "bad"}, false)
	if err == nil || len(notes) != 0 || len(infos) != 0 {
		t.Errorf("本地校验不过：错误 %v，说明 %q、%q", err, notes, infos)
	}
}

// TestImageStructuredOutputNotesDocumented docs/logging.md 登记了两行说明
func TestImageStructuredOutputNotesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []string{"| `" + imageStructuredOutputNote([]string{"<字段>"}) + "` |", "| `" + imageTextFormatInfo + "`（INFO） |"} {
		if !strings.Contains(string(data), row) {
			t.Errorf("docs/logging.md 没有 %q", row)
		}
	}
}
