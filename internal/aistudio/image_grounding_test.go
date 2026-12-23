package aistudio

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// NB3 图片搜索的来源与按模态的用量明细（Build 通道的 imageSearchQueries、image.imageUri、promptTokensDetails 等，见 build.go）

// imageGroundingChunk 为一个带图片来源的完成 chunk：grounding 为 groundingMetadata 的内容，usage 为 usageMetadata 里三个总数之后的内容（含开头的逗号）
func imageGroundingChunk(grounding, usage string) string {
	return `{"candidates":[{"content":{"role":"model","parts":[{"text":"画好了"},{"inlineData":{"mimeType":"image/jpeg","data":"/9j/"}}]},"finishReason":"STOP",` +
		`"groundingMetadata":{` + grounding + `}}],"usageMetadata":{"promptTokenCount":12,"candidatesTokenCount":1124,"totalTokenCount":1136` + usage + `},"modelVersion":"test-002"}`
}

const (
	imageGroundingFull = `"webSearchQueries":["蓝鹊 分布"],"imageSearchQueries":["台湾蓝鹊","蓝鹊 飞行"],"groundingChunks":[` +
		`{"web":{"uri":"https://w.example/a","title":"网页"}},` +
		`{"image":{"sourceUri":"https://p.example/bird","imageUri":"https://p.example/bird.jpg","title":"蓝鹊","domain":"p.example"}}]`
	imageGroundingUsage = `,"promptTokensDetails":[{"modality":"TEXT","tokenCount":4},{"modality":"IMAGE","tokenCount":8}],` +
		`"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120},{"modality":"TEXT"}],"toolUsePromptTokensDetails":[{"modality":"TEXT","tokenCount":"7"}]`
)

// imageGroundingWant 为 imageGroundingFull、imageGroundingUsage 解出的来源与明细
func imageGroundingWant() (GroundingMetadata, UsageDetails) {
	return GroundingMetadata{
			WebSearchQueries: []string{"蓝鹊 分布"}, ImageSearchQueries: []string{"台湾蓝鹊", "蓝鹊 飞行"},
			Chunks: []GroundingChunk{
				{Source: "web", URI: "https://w.example/a", Title: "网页"},
				{Source: "image", URI: "https://p.example/bird", ImageURI: "https://p.example/bird.jpg", Title: "蓝鹊", Domain: "p.example"},
			},
		}, UsageDetails{
			Input:  []ModalityTokens{{"TEXT", 4}, {"IMAGE", 8}},
			Output: []ModalityTokens{{"IMAGE", 1120}, {"TEXT", 0}},
			Tool:   []ModalityTokens{{"TEXT", 7}},
		}
}

// TestBuildImageGroundingDecode NB3 范围解出图片搜索词、图片地址与三组明细；写得不对时只忽略那一项、写一行容错日志（搜索词与地址只写类型），正文、
// 图片与总数照常；不在范围时一概不解码、没有容错日志，写得不对的也不影响
func TestBuildImageGroundingDecode(t *testing.T) {
	full, fullUsage := imageGroundingWant()
	one := `"groundingChunks":[{"image":{"sourceUri":"https://p.example/bird","imageUri":`
	for _, test := range []struct {
		name             string
		grounding, usage string
		// queries、image、details 为期望的图片搜索词、第一个图片来源的图片地址与明细，notes 为容错日志的“位置 种类 原文”
		queries []string
		image   string
		details *UsageDetails
		notes   []string
	}{
		{"都有", imageGroundingFull, imageGroundingUsage, full.ImageSearchQueries, "https://p.example/bird.jpg", &fullUsage, nil},
		{"都没有", one + `null}}]`, ``, nil, "", nil, nil},
		{"都为 null 与空数组", `"imageSearchQueries":null,` + one + `""}}]`, `,"promptTokensDetails":null,"candidatesTokensDetails":[]`, nil, "", nil, nil},
		{"只有输出明细", one + `null}}]`, `,"candidatesTokensDetails":[{"tokenCount":3}]`, nil, "", &UsageDetails{Output: []ModalityTokens{{"MODALITY_UNSPECIFIED", 3}}}, nil},
		{"搜索词不是数组", `"imageSearchQueries":"台湾蓝鹊",` + one + `null}}]`, ``, nil, "", nil,
			[]string{`$chunk.groundingMetadata.imageSearchQueries 图片搜索词列表不是数组，已忽略 "类型=string"`}},
		{"搜索词有一个不是字符串", `"imageSearchQueries":["台湾蓝鹊",{"q":"蓝鹊"},"飞行"],` + one + `null}}]`, ``, []string{"台湾蓝鹊", "飞行"}, "", nil,
			[]string{`$chunk.groundingMetadata.imageSearchQueries[1] 图片搜索词不是字符串，已忽略 "类型=object"`}},
		{"搜索词为 null", `"imageSearchQueries":[null,"飞行"],` + one + `null}}]`, ``, []string{"飞行"}, "", nil,
			[]string{`$chunk.groundingMetadata.imageSearchQueries[0] 图片搜索词不是字符串，已忽略 "类型=null"`}},
		{"图片地址不是字符串", one + `["https://p.example/bird.jpg"]}}]`, ``, nil, "", nil,
			[]string{`$chunk.groundingMetadata.groundingChunks[0].image.imageUri 图片来源的图片地址不是字符串，已忽略 "类型=array"`}},
		{"明细不是数组", one + `null}}]`, `,"promptTokensDetails":{"TEXT":4},"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}]`, nil, "",
			&UsageDetails{Output: []ModalityTokens{{"IMAGE", 1120}}}, []string{`$chunk.usageMetadata.promptTokensDetails 按模态的用量明细不是数组，已忽略 {"TEXT":4}`}},
		{"明细有读不出的项", one + `null}}]`, `,"promptTokensDetails":[null,{"modality":1,"tokenCount":2},{"modality":"TEXT","tokenCount":{}},{"modality":"IMAGE","tokenCount":8.0}]`, nil, "",
			&UsageDetails{Input: []ModalityTokens{{"IMAGE", 8}}}, []string{`$chunk.usageMetadata.promptTokensDetails[0] 按模态的用量明细有一项读不出，已忽略 null`}},
	} {
		for _, scope := range []bool{true, false} {
			log := captureToleranceLog(t)
			decoder := &BuildStreamDecoder{imageV3: scope}
			events, err := decoder.Decode([]byte(imageGroundingChunk(test.grounding, test.usage)))
			if err != nil {
				t.Errorf("%s（NB3 %v）：%v", test.name, scope, err)
				continue
			}
			var kinds []EventKind
			var grounding GroundingMetadata
			var usage Usage
			for _, event := range events {
				kinds = append(kinds, event.Kind)
				if event.Grounding != nil {
					grounding = *event.Grounding
				}
				if event.Usage != nil {
					usage = *event.Usage
				}
			}
			if !reflect.DeepEqual(kinds, []EventKind{EventText, EventMedia, EventGrounding, EventUsage, EventFinish}) || usage.TotalTokens != 1136 || usage.OutputTokens != 1124 {
				t.Errorf("%s（NB3 %v）：事件 %v，用量 %+v", test.name, scope, kinds, usage)
			}
			var notes []string
			for _, line := range log.lines("") {
				notes = append(notes, line["path"].(string)+" "+line["kind"].(string)+" "+line["raw"].(string))
			}
			image := grounding.Chunks[len(grounding.Chunks)-1]
			queries, imageURI, details, wantNotes := test.queries, test.image, test.details, test.notes
			if !scope {
				queries, imageURI, details, wantNotes = nil, "", nil, nil
			}
			if image.Source != "image" || image.URI != "https://p.example/bird" || image.ImageURI != imageURI || !reflect.DeepEqual(grounding.ImageSearchQueries, queries) ||
				!reflect.DeepEqual(usage.Details, details) || !reflect.DeepEqual(notes, wantNotes) {
				t.Errorf("%s（NB3 %v）：来源 %+v，明细 %+v，容错日志 %q", test.name, scope, grounding, usage.Details, notes)
			}
		}
	}
	// 几个块各带一次累计用量时，交出的是最后一块的（明细与总数同一块）
	decoder := &BuildStreamDecoder{imageV3: true}
	if _, err := decoder.Decode([]byte(`{"candidates":[{"content":{"parts":[{"text":"画"}]}}],"usageMetadata":{"promptTokenCount":12,"totalTokenCount":12,"promptTokensDetails":[{"modality":"TEXT","tokenCount":12}]}}`)); err != nil {
		t.Fatal(err)
	}
	events, err := decoder.Decode([]byte(imageGroundingChunk(one+`null}}]`, imageGroundingUsage)))
	if err != nil || !reflect.DeepEqual(events[len(events)-2].Usage.Details, &fullUsage) {
		t.Errorf("累计用量的明细 %+v，错误 %v", events, err)
	}
}

// TestGenerateImageGroundingScope 经 Client.Generate：所选账户的目录行属于 NB3 范围时，来源事件标 ImageSources（两个通道），Build 另带搜索词、图片地址与
// 明细；旧图片模型与文本模型交出的事件与上游没给这些字段时完全相同（来源事件不标）
func TestGenerateImageGroundingScope(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(), nb3OldImageRow("golden-banana", nil), nb3TextRow())
	generate := func(t *testing.T, model, body string, build bool) []Event {
		t.Helper()
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){streamResponse(body)}}
		client := regenClient(t, "test", upstream)
		client.catalogs["alice@example.com"] = catalog
		ctx := context.Background()
		if build {
			ctx = buildTestContext(ctx)
		}
		events, err := client.Generate(ctx, regenRequest(model))
		if err != nil {
			t.Fatal(err)
		}
		return collectEvents(t, events)
	}
	pick := func(events []Event) (Event, *Usage) {
		var grounding Event
		var usage *Usage
		for _, event := range events {
			if event.Kind == EventGrounding {
				grounding = event
			}
			if event.Usage != nil {
				usage = event.Usage
			}
		}
		return grounding, usage
	}
	stream := func(chunk string) string { return "[[" + buildPlainItems(chunk) + "]]" }
	bare := strings.NewReplacer(`"imageSearchQueries":["台湾蓝鹊","蓝鹊 飞行"],`, ``, `"imageUri":"https://p.example/bird.jpg",`, ``).Replace(imageGroundingFull)
	full := stream(imageGroundingChunk(imageGroundingFull, imageGroundingUsage))
	want, details := imageGroundingWant()
	grounding, usage := pick(generate(t, nb3TestID, full, true))
	if !grounding.ImageSources || !reflect.DeepEqual(*grounding.Grounding, want) || usage == nil || !reflect.DeepEqual(usage.Details, &details) {
		t.Errorf("NB3 经 Build：%+v %+v，用量 %+v", grounding, grounding.Grounding, usage)
	}
	// 明细不写进用量的 JSON（请求日志、用量账本、管理接口）
	if encoded, _ := json.Marshal(usage); string(encoded) != `{"input_tokens":12,"output_tokens":1124,"total_tokens":1136}` {
		t.Errorf("用量的 JSON：%s", encoded)
	}
	for _, model := range []string{"golden-banana", "golden-text"} {
		got, plain := generate(t, model, full, true), generate(t, model, stream(imageGroundingChunk(bare, "")), true)
		if grounding, usage := pick(got); !reflect.DeepEqual(got, plain) || grounding.Grounding == nil || grounding.ImageSources || usage.Details != nil {
			t.Errorf("%s 经 Build：\n%+v\n上游没给时\n%+v", model, got, plain)
		}
	}

	playground := tstream("", tframe(tcandidate([]any{ttext("好的")}, 1, map[int]any{7: []any{nil, []any{[]any{nil, []any{"https://p.example/bird", "p.example"}}}}}), []any{10, 5, 15}))
	for model, scope := range map[string]bool{nb3TestID: true, "golden-banana": false, "golden-text": false} {
		grounding, usage := pick(generate(t, model, playground, false))
		if grounding.ImageSources != scope || !reflect.DeepEqual(grounding.Grounding, &GroundingMetadata{Chunks: []GroundingChunk{{Source: "image", URI: "https://p.example/bird", Domain: "p.example"}}}) ||
			usage == nil || usage.Details != nil {
			t.Errorf("%s 经 Playground：%+v %+v，用量 %+v", model, grounding, grounding.Grounding, usage)
		}
	}
}
