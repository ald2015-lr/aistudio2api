package aistudio

import (
	"encoding/json"
	"strconv"
	"testing"
)

// nb3TestCaps 按能力码返回解析后的能力表（与 decodeModelRow 相同：已知码的名称加 capability_code_N）
func nb3TestCaps(codes ...int64) map[string]bool {
	caps := make(map[string]bool)
	for _, code := range codes {
		if name, ok := capabilityNames[code]; ok {
			caps[name] = true
		}
		caps["capability_code_"+strconv.FormatInt(code, 10)] = true
	}
	return caps
}

// TestImageV3ModelScope NB3 范围的判定：图片模型（码 21、没有视频码 20），默认分辨率（field 91）在 2K 及以上或带码 102。
// 默认 1K 的图片模型带了 field 91 也不算（D1 之前的收窄）；旧图片模型、带码 20 的图片模型、文本模型都不算
func TestImageV3ModelScope(t *testing.T) {
	cases := []struct {
		name  string
		model Model
		want  bool
	}{
		{"NB3 行：21、47、49、102，默认 2K", Model{Capabilities: nb3TestCaps(21, 47, 49, 102), ImageDefaultSize: "2K"}, true},
		{"只有码 102", Model{Capabilities: nb3TestCaps(21, 102)}, true},
		{"默认 2K、没有码 102", Model{Capabilities: nb3TestCaps(21, 47, 49), ImageDefaultSize: "2K"}, true},
		{"默认 4K", Model{Capabilities: nb3TestCaps(21, 49), ImageDefaultSize: "4K"}, true},
		{"默认 8K", Model{Capabilities: nb3TestCaps(21, 49), ImageDefaultSize: "8K"}, true},
		{"默认 1K、没有码 102（收窄）", Model{Capabilities: nb3TestCaps(21, 47, 49), ImageDefaultSize: "1K"}, false},
		{"默认 512、没有码 102", Model{Capabilities: nb3TestCaps(21, 47, 49), ImageDefaultSize: "512"}, false},
		{"旧图片模型", Model{Capabilities: nb3TestCaps(21, 47, 49)}, false},
		{"带视频码 20 的图片行", Model{Capabilities: nb3TestCaps(20, 21, 102), ImageDefaultSize: "2K"}, false},
		{"文本模型", Model{Capabilities: nb3TestCaps(1, 9, 10, 12, 13)}, false},
		{"文本模型带码 102 与默认 2K", Model{Capabilities: nb3TestCaps(1, 102), ImageDefaultSize: "2K"}, false},
		{"没有能力表", Model{ImageDefaultSize: "2K"}, false},
	}
	for _, test := range cases {
		if got := ImageV3Model(test.model); got != test.want {
			t.Errorf("%s：ImageV3Model = %v，期望 %v", test.name, got, test.want)
		}
	}
	// 经目录解析：默认 1K 的行（I1）不在范围，默认 2K 的行与只带码 102 的行在范围
	rows := []any{
		nb3Row("nb3-default-2k", []int{21, 47, 49}, func(row []any) { row[90] = 2 }),
		nb3Row("nb3-background", []int{21, 47, 49, 102}, nil),
		nb3Row("image-default-1k", []int{21, 47, 49}, func(row []any) { row[90] = 1 }),
		nb3Row("image-video", []int{20, 21, 102}, func(row []any) { row[90] = 2 }),
	}
	raw, _ := json.Marshal([]any{rows})
	catalog, err := ParseModelCatalogRaw(raw)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"nb3-default-2k": true, "nb3-background": true, "image-default-1k": false, "image-video": false} {
		entry := catalog.catalog.entries[id]
		if got := ImageV3Model(entry.model); got != want || entry.defaults.ImageV3 != want {
			t.Errorf("%s：ImageV3Model = %v、defaults.ImageV3 = %v，期望 %v", id, got, entry.defaults.ImageV3, want)
		}
	}
}

// TestImageSizeRank 分辨率档位与取较大档：512 < 1K < 2K < 4K < 8K，其他写法为 0；档位相同时结果与顺序无关
func TestImageSizeRank(t *testing.T) {
	order := []string{"", "512", "1K", "2K", "4K", "8K"}
	for index, size := range order {
		if imageSizeRank(size) != index {
			t.Fatalf("imageSizeRank(%q) = %d，期望 %d", size, imageSizeRank(size), index)
		}
	}
	if imageSizeRank("2k") != 0 || imageSizeRank("auto") != 0 {
		t.Fatal("其他写法应为 0")
	}
	for _, pair := range [][3]string{{"1K", "2K", "2K"}, {"4K", "2K", "4K"}, {"", "1K", "1K"}, {"8K", "", "8K"}, {"x", "", "x"}} {
		if got, reverse := largerImageSize(pair[0], pair[1]), largerImageSize(pair[1], pair[0]); got != pair[2] || reverse != pair[2] {
			t.Fatalf("largerImageSize(%q, %q) = %q / %q，期望 %q", pair[0], pair[1], got, reverse, pair[2])
		}
	}
}
