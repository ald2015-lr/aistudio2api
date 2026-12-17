package aistudio

import (
	"encoding/json"
	"flag"
	"os"
	"strings"
	"testing"
)

// Nano Banana 3（gemini-nano-banana-3，下称 NB3）适配之前、其他模型编码结果的金样：文本模型 T、旧图片模型 I、默认 1K 的图片模型 I1
// （field 91=1、分辨率列表含码 5）、没有输出上限的图片模型 I0、语音模型 S 的目录行（经 ParseModelCatalogRaw 解析）× 不带图片参数、
// 各种宽高比与尺寸、最大输出的 GenerationConfig，记下 Playground GenerateContent 的请求体与 Build 代理的路径与 JSON 请求体（Build 的
// encodeBuildGenerationConfig 复用同一个编码器，原有的 build_plain_golden 只有文本模型）；Omni 模型 O 另记 CreateInteractionStream 的请求体。
// 与 testdata/image_v3_encode_golden.json 逐字节比较。
//
// 金样在适配之前的基线副本里用 go test ./internal/aistudio -run '^TestImageV3EncodeGolden$' -update 生成（同一组情形算两遍、逐字节相同才写入），
// 之后每一步原样比对，不再重新生成。I0 不带最大输出的情形在适配之前本地报错、适配后改为不发最大输出（有意改变，单测另测），不放进金样

var updateGolden = flag.Bool("update", false, "重新生成 testdata 下的金样文件（必须用 -run 限定要重新生成的测试）")

const imageV3EncodeGoldenFile = "testdata/image_v3_encode_golden.json"

// 金样里的模型 ID（与 internal/app 的 image_v3_off 金样相同，不用真实模型名）
const (
	imageV3EncodeText    = "golden-text"
	imageV3EncodeImage   = "golden-banana"
	imageV3EncodeImage1K = "golden-banana-one"
	imageV3EncodeNoLimit = "golden-banana-open"
	imageV3EncodeSpeech  = "golden-voice-tts"
	imageV3EncodeOmni    = "golden-omni"
)

// imageV3EncodeRow 返回金样的一行模型目录（91 项，field 91 为下标 90）：codes 为能力码，limit 为输出上限（nil 为目录没有）
func imageV3EncodeRow(id string, codes []int, limit any) []any {
	row := make([]any, 91)
	row[0] = "models/" + id
	row[3] = strings.ToUpper(id)
	row[4] = id + " 描述"
	row[5] = 1048576
	row[6] = limit
	row[7] = []string{"generateContent", "countTokens"}
	row[8] = 0.7
	row[9] = 0.95
	row[10] = 64
	row[64] = codes
	return row
}

// imageV3EncodeCatalog 返回金样的目录（各行与 internal/app 的 image_v3_off 金样相同）
func imageV3EncodeCatalog(t *testing.T) ModelCatalogData {
	t.Helper()
	text := imageV3EncodeRow(imageV3EncodeText, []int{1, 9, 10, 12, 13}, 8192)
	image := imageV3EncodeRow(imageV3EncodeImage, []int{21, 47, 49}, 32768)
	image[75], image[76] = []int{1, 3}, []int{1, 2, 3, 4}
	image1K := imageV3EncodeRow(imageV3EncodeImage1K, []int{21, 47, 49}, 32768)
	image1K[75], image1K[76], image1K[90] = []int{1, 3}, []int{1, 2, 3, 4, 5}, 1
	noLimit := imageV3EncodeRow(imageV3EncodeNoLimit, []int{21, 47, 49}, nil)
	noLimit[75], noLimit[76] = []int{1, 3}, []int{1, 2, 3, 4}
	speech := imageV3EncodeRow(imageV3EncodeSpeech, []int{37}, 8192)
	omni := imageV3EncodeRow(imageV3EncodeOmni, []int{1, 25, 52, 59}, 65536)
	omni[70] = []any{nil, nil, nil, nil, []int{3, 2}, nil, nil, []int{3, 4, 5}, nil, []int{5, 1, 2, 3}, []int{4, 15, 1, 10}, []int{1}}
	omni[71] = []any{nil, nil, nil, nil, nil, 3, []int{1, 3}}
	omni[78] = []any{nil, nil, false, 2}
	omni[84] = []int{1, 2, 3, 4, 5}
	raw, err := json.Marshal([]any{[]any{text, image, image1K, noLimit, speech, omni}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := ParseModelCatalogRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// imageV3EncodeConfig 为金样的一种 GenerationConfig
type imageV3EncodeConfig struct {
	name   string
	config GenerationConfig
}

func imageV3EncodeConfigs() []imageV3EncodeConfig {
	limit := func(value int64) *int64 { return &value }
	image := func(aspect, size string) *ImageConfig { return &ImageConfig{AspectRatio: aspect, ImageSize: size} }
	return []imageV3EncodeConfig{
		// 变体 1：不带图片参数
		{name: "1 无图片参数"},
		// 变体 2：宽高比与尺寸
		{name: "2 16:9", config: GenerationConfig{ImageConfig: image("16:9", "")}},
		{name: "2 4K", config: GenerationConfig{ImageConfig: image("", "4K")}},
		{name: "2 1:1 2K", config: GenerationConfig{ImageConfig: image("1:1", "2K")}},
		{name: "2 auto", config: GenerationConfig{ImageConfig: image("", "auto")}},
		{name: "2 auto 1:1", config: GenerationConfig{ImageConfig: image("1:1", "auto")}},
		{name: "2 AUTO 带空格", config: GenerationConfig{ImageConfig: image(" 16:9 ", " AUTO ")}},
		{name: "2 8K", config: GenerationConfig{ImageConfig: image("", "8K")}},
		// 变体 2 的空对象与变体 3（只写了背景、任务：协议层交来的是空的 ImageConfig）
		{name: "3 空 ImageConfig", config: GenerationConfig{ImageConfig: &ImageConfig{}}},
		// 变体 11：客户端给了最大输出（含超过模型上限）
		{name: "11 最大输出 1000", config: GenerationConfig{MaxOutputTokens: limit(1000)}},
		{name: "11 最大输出 1000 16:9", config: GenerationConfig{MaxOutputTokens: limit(1000), ImageConfig: image("16:9", "")}},
		{name: "11 最大输出 100000", config: GenerationConfig{MaxOutputTokens: limit(100000)}},
	}
}

// imageV3EncodeRecord 为一种情形的编码结果；出错时记错误文字
type imageV3EncodeRecord struct {
	Generate    string `json:"generate,omitempty"`
	BuildPath   string `json:"build_path,omitempty"`
	Build       string `json:"build,omitempty"`
	Interaction string `json:"interaction,omitempty"`
}

// imageV3EncodeError 为编码出错时记下的文字
func imageV3EncodeError(err error) string {
	return "错误：" + err.Error()
}

// imageV3EncodeRecords 编码金样的全部情形，返回按键排序的 JSON
func imageV3EncodeRecords(t *testing.T) []byte {
	t.Helper()
	data := imageV3EncodeCatalog(t)
	records := make(map[string]imageV3EncodeRecord)
	for _, model := range []struct{ key, id string }{
		{"T", imageV3EncodeText}, {"I", imageV3EncodeImage}, {"I1", imageV3EncodeImage1K}, {"I0", imageV3EncodeNoLimit},
		{"S", imageV3EncodeSpeech}, {"O", imageV3EncodeOmni},
	} {
		entry, ok := data.catalog.entries[model.id]
		if !ok {
			t.Fatalf("目录里没有 %s", model.id)
		}
		for _, item := range imageV3EncodeConfigs() {
			if model.key == "I0" && item.config.MaxOutputTokens == nil {
				continue
			}
			request := GenerateRequest{
				Model: model.id, Config: item.config,
				Contents: []Content{{Role: RoleUser, Parts: []Part{{Text: "画一只猫"}}}},
			}
			_, wire := playgroundWireRequest(request, entry)
			var record imageV3EncodeRecord
			if model.key == "O" {
				body, _, err := EncodeCreateInteractionStreamRequest(wire, entry.defaults)
				if err != nil {
					record.Interaction = imageV3EncodeError(err)
				} else {
					record.Interaction = string(body)
				}
				records[model.key+"/"+item.name] = record
				continue
			}
			if body, err := EncodeGenerateContentRequest(wire, entry.defaults, RequestContext{}); err != nil {
				record.Generate = imageV3EncodeError(err)
			} else {
				record.Generate = string(body)
			}
			if path, body, err := EncodeBuildGenerateRequest(wire, entry.defaults, wire.ImageRoute, false); err != nil {
				record.Build = imageV3EncodeError(err)
			} else {
				record.BuildPath, record.Build = path, string(body)
			}
			records[model.key+"/"+item.name] = record
		}
	}
	encoded, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return append(encoded, '\n')
}

// TestImageV3EncodeGolden 见文件开头
func TestImageV3EncodeGolden(t *testing.T) {
	got := imageV3EncodeRecords(t)
	if *updateGolden {
		if again := imageV3EncodeRecords(t); string(got) != string(again) {
			t.Fatal("同一组情形算两遍结果不同，不能写入金样")
		}
		if err := os.WriteFile(imageV3EncodeGoldenFile, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(imageV3EncodeGoldenFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		var wantRecords, gotRecords map[string]imageV3EncodeRecord
		_ = json.Unmarshal(want, &wantRecords)
		_ = json.Unmarshal(got, &gotRecords)
		for key, record := range gotRecords {
			if wantRecords[key] != record {
				t.Errorf("%s：\n金样 %+v\n得到 %+v", key, wantRecords[key], record)
			}
		}
		for key := range wantRecords {
			if _, ok := gotRecords[key]; !ok {
				t.Errorf("%s：金样有、这次没有", key)
			}
		}
		t.Fatal("不在 NB3 范围的模型编码结果与适配之前不同")
	}
}
