package aistudio

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// NB3 的宽高比：模型名后缀只认目录列出的，像素尺寸与宽高比不一起发（ImageV3AspectRatio、imageAspectDropNote）

// TestImageV3AspectRatio 目录行列出了宽高比时按目录（目录列了 9:21 就能用），没有列出时按官方说明的 14 种：目录编号表里只有 9:21 不在内
func TestImageV3AspectRatio(t *testing.T) {
	listed := func(ratios ...string) Model {
		return Model{CapabilityOptions: map[string][]string{"image_aspect_ratios": ratios, "image_output_resolutions": {"1K"}}}
	}
	for _, ratio := range aspectRatios {
		if got, want := ImageV3AspectRatio(Model{}, ratio), ratio != "9:21"; got != want {
			t.Errorf("目录没有列出宽高比时 %s = %v，期望 %v", ratio, got, want)
		}
		if got, want := ImageV3AspectRatio(listed("1:1", "9:21"), ratio), ratio == "1:1" || ratio == "9:21"; got != want {
			t.Errorf("目录列出 1:1、9:21 时 %s = %v，期望 %v", ratio, got, want)
		}
	}
	if len(imageV3AspectRatios) != 14 {
		t.Errorf("官方说明的宽高比有 %d 种，期望 14", len(imageV3AspectRatios))
	}
	if ImageV3AspectRatio(Model{}, "7:3") || ImageV3AspectRatio(Model{}, "") {
		t.Error("不认识的宽高比与空串不应能用")
	}
	if got := ImageAspectSuffix("21:9"); got != "-21x9" {
		t.Errorf("后缀写法 %q", got)
	}
}

// TestPrepareImageAspectForAccount 按所选账户的目录行：NB3 范围写了像素尺寸时不发宽高比（宽高比出自参数或后缀都一样，两样都占时只写一行），后缀给的宽高比不在
// 这一行列出的里面时不发，参数写的宽高比不看目录；不分通道。只有像素尺寸、只有宽高比、与分辨率档或 auto 一起写时照旧；不在范围的账户全部照旧。不改原来的
// ImageConfig（换号的各次尝试共用）与 Alias
func TestPrepareImageAspectForAccount(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(), nb3Row("nb3-unlisted", []int{21, 47, 49, 102}, func(row []any) { row[90] = 2 }), nb3OldImageRow("golden-banana", nil))
	const old = "golden-banana"
	for _, test := range []struct {
		name, model string
		config      ImageConfig
		// suffix 为协议层记下的后缀宽高比（名称带后缀时非空）
		suffix string
		want   ImageConfig
		notes  []string
	}{
		{"像素尺寸与宽高比", nb3TestID, ImageConfig{AspectRatio: "16:9", ImageSize: "768x512"}, "", ImageConfig{ImageSize: "768x512"}, []string{imageCustomSizeAspectNote}},
		{"像素尺寸带空白与大写", nb3TestID, ImageConfig{AspectRatio: " 1:1 ", ImageSize: " 768 X 512 "}, "", ImageConfig{ImageSize: " 768 X 512 "}, []string{imageCustomSizeAspectNote}},
		{"像素尺寸与后缀的宽高比", nb3TestID, ImageConfig{AspectRatio: "16:9", ImageSize: "768x512", FromChat: true}, "16:9",
			ImageConfig{ImageSize: "768x512", FromChat: true}, []string{imageCustomSizeAspectNote}},
		{"像素尺寸与没有列出的后缀", nb3TestID, ImageConfig{AspectRatio: "21:9", ImageSize: "768x512"}, "21:9", ImageConfig{ImageSize: "768x512"}, []string{imageCustomSizeAspectNote}},
		{"像素尺寸、宽高比与背景", nb3TestID, ImageConfig{AspectRatio: "16:9", ImageSize: "768x512", Background: "opaque", Task: "svg_layering"}, "",
			ImageConfig{ImageSize: "768x512", Background: "opaque", Task: "svg_layering"}, []string{imageCustomSizeAspectNote}},
		{"只有像素尺寸", nb3TestID, ImageConfig{ImageSize: "768x512"}, "", ImageConfig{ImageSize: "768x512"}, nil},
		{"像素尺寸与空白的宽高比", nb3TestID, ImageConfig{AspectRatio: " ", ImageSize: "768x512"}, "", ImageConfig{AspectRatio: " ", ImageSize: "768x512"}, nil},
		{"分辨率档与宽高比", nb3TestID, ImageConfig{AspectRatio: "16:9", ImageSize: "4K"}, "16:9", ImageConfig{AspectRatio: "16:9", ImageSize: "4K"}, nil},
		{"auto 与宽高比", nb3TestID, ImageConfig{AspectRatio: "16:9", ImageSize: "auto"}, "16:9", ImageConfig{AspectRatio: "16:9", ImageSize: "auto"}, nil},
		{"512 与宽高比", nb3TestID, ImageConfig{AspectRatio: "16:9", ImageSize: "512"}, "16:9", ImageConfig{AspectRatio: "16:9", ImageSize: "1K"}, []string{ImageV3Size512Note}},
		{"没有列出的后缀", nb3TestID, ImageConfig{AspectRatio: "21:9"}, "21:9", ImageConfig{}, []string{imageAspectSuffixAccountNote("21:9", false)}},
		{"没有列出的后缀与 512", nb3TestID, ImageConfig{AspectRatio: "21:9", ImageSize: "512"}, "21:9", ImageConfig{ImageSize: "1K"},
			[]string{ImageV3Size512Note, imageAspectSuffixAccountNote("21:9", false)}},
		{"没有列出、出自参数", nb3TestID, ImageConfig{AspectRatio: "21:9"}, "", ImageConfig{AspectRatio: "21:9"}, nil},
		{"目录没有列出宽高比", "nb3-unlisted", ImageConfig{AspectRatio: "1:8"}, "1:8", ImageConfig{AspectRatio: "1:8"}, nil},
		{"目录没有列出宽高比、9:21", "nb3-unlisted", ImageConfig{AspectRatio: "9:21"}, "9:21", ImageConfig{}, []string{imageAspectSuffixAccountNote("9:21", false)}},
		{"旧图片模型", old, ImageConfig{AspectRatio: "16:9", ImageSize: "768x512"}, "", ImageConfig{AspectRatio: "16:9", ImageSize: "768x512"}, nil},
		{"旧图片模型、没有列出的后缀", old, ImageConfig{AspectRatio: "21:9"}, "21:9", ImageConfig{AspectRatio: "21:9"}, nil},
	} {
		for _, build := range []bool{false, true} {
			want, notes := test.want, test.notes
			if build && want.Background != "" {
				want.Background, want.Task = "", ""
				notes = append(slices.Clone(notes), imageOptionsBuildNote)
			}
			original := test.config
			request := GenerateRequest{Model: test.model, Config: GenerationConfig{ImageConfig: &original}}
			if test.suffix != "" {
				request.Alias = &RequestAlias{ImageAspectRatio: test.suffix}
			}
			got := prepareImageConfigForAccount(&request, catalog.entries[test.model], build)
			if !slices.Equal(got, notes) || *request.Config.ImageConfig != want {
				t.Errorf("%s（Build %v）：%+v，说明 %q；期望 %+v，%q", test.name, build, *request.Config.ImageConfig, got, want, notes)
			}
			if original != test.config || request.Alias != nil && request.Alias.ImageAspectRatio != test.suffix {
				t.Errorf("%s（Build %v）：不应改动客户端的图片设置与后缀：%+v %+v", test.name, build, original, request.Alias)
			}
			if len(notes) == 0 && request.Config.ImageConfig != &original {
				t.Errorf("%s（Build %v）：没有要丢的项时应保持原指针", test.name, build)
			}
		}
	}
}

// TestPrepareImageAspectRequested 后缀与请求参数都写了宽高比：账户的目录行没有列出后缀的那一种时改发参数里写的（不看目录，与名称没有带后缀时相同），写一行，
// 说明不带参数的值；两处写得一样时照发、没有说明；列出了后缀的照发后缀的；像素尺寸与放大任务仍然不发宽高比。换号的下一个账户照样从后缀开始判断
func TestPrepareImageAspectRequested(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow(), nb3OldImageRow("golden-banana", nil))
	nb3, old := catalog.entries[nb3TestID], catalog.entries["golden-banana"]
	for _, test := range []struct {
		name          string
		entry         modelEntry
		suffix, asked string
		size          string
		want          string
		note          string
	}{
		{"参数的宽高比列出了", nb3, "21:9", "16:9", "2K", "16:9", imageAspectSuffixAccountNote("21:9", true)},
		{"参数的宽高比也没有列出", nb3, "21:9", "9:21", "2K", "9:21", imageAspectSuffixAccountNote("21:9", true)},
		{"两处一样", nb3, "21:9", "21:9", "2K", "21:9", ""},
		{"参数没有写", nb3, "21:9", "", "2K", "", imageAspectSuffixAccountNote("21:9", false)},
		{"列出了后缀的", nb3, "16:9", "1:1", "2K", "16:9", ""},
		{"像素尺寸", nb3, "21:9", "16:9", "768x512", "", imageCustomSizeAspectNote},
		{"账户不在 NB3 范围", old, "21:9", "16:9", "2K", "21:9", ""},
	} {
		given := ImageConfig{AspectRatio: test.suffix, ImageSize: test.size}
		client := given
		alias := &RequestAlias{ImageAspectRatio: test.suffix, RequestAspectRatio: test.asked}
		for _, build := range []bool{false, true} {
			request := GenerateRequest{Config: GenerationConfig{ImageConfig: &client}, Alias: alias}
			notes := prepareImageConfigForAccount(&request, test.entry, build)
			if request.Config.ImageConfig.AspectRatio != test.want || strings.Join(notes, "\n") != test.note || client != given || alias.ImageAspectRatio != test.suffix {
				t.Errorf("%s（Build %v）：宽高比 %q，说明 %q；期望 %q，%q", test.name, build, request.Config.ImageConfig.AspectRatio, notes, test.want, test.note)
			}
			if test.asked != "" && strings.Contains(strings.Join(notes, ""), test.asked) && test.asked != test.suffix {
				t.Errorf("%s：说明带了请求参数的值：%q", test.name, notes)
			}
		}
	}
	image := []Content{taskTestUser(taskTestImage("a"))}
	request := GenerateRequest{Contents: image, Config: GenerationConfig{ImageConfig: &ImageConfig{AspectRatio: "21:9", Task: "upscale"}},
		Alias: &RequestAlias{ImageAspectRatio: "21:9", RequestAspectRatio: "16:9"}}
	notes, _, err := prepareImageTask(&request, nb3, false)
	if more := prepareImageConfigForAccount(&request, nb3, false); err != nil || !slices.Equal(notes, []string{upscaleAspectNote}) || len(more) != 0 || request.Config.ImageConfig.AspectRatio != "" {
		t.Errorf("放大：错误 %v，说明 %q %q，图片设置 %+v", err, notes, more, request.Config.ImageConfig)
	}
}

// TestGenerateImageAspect 经 Client.Generate：像素尺寸与宽高比、账户目录没有列出的后缀，Playground 与 Build 的请求体都与没写宽高比时逐字节相同、各写一行；
// 放大任务已经去掉宽高比与像素尺寸，不再另写
func TestGenerateImageAspect(t *testing.T) {
	catalog := nb3Catalog(t, nb3TestRow())
	send := func(config ImageConfig, suffix string, build bool, parts ...Part) (string, []string) {
		t.Helper()
		response := streamResponse(imageToolsStream)
		if build {
			response = streamResponse("[[" + buildPlainItems(buildPlainChunk(`{"text":"好的"}`, "STOP")) + "]]")
		}
		upstream := &regenUpstream{responses: []func() (*RPCResponse, error){response}}
		client := regenClient(t, "test", upstream)
		client.catalogs["alice@example.com"] = catalog
		notes := &noteRecorder{}
		ctx := notes.context(context.Background())
		if build {
			ctx = buildTestContext(ctx)
		}
		request := regenRequest(nb3TestID)
		request.Config.ImageConfig = &config
		if suffix != "" {
			request.Alias = &RequestAlias{ImageAspectRatio: suffix}
		}
		if len(parts) > 0 {
			request.Contents = []Content{{Role: RoleUser, Parts: parts}}
		}
		events, err := client.Generate(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		collectEvents(t, events)
		return upstream.bodies[0], notes.notes
	}
	for _, build := range []bool{false, true} {
		for _, test := range []struct {
			name          string
			config, plain ImageConfig
			suffix        string
			sent, note    string
		}{
			{"像素尺寸与宽高比", ImageConfig{AspectRatio: "16:9", ImageSize: "768x512"}, ImageConfig{ImageSize: "768x512"}, "", "768x512", imageCustomSizeAspectNote},
			{"没有列出的后缀", ImageConfig{AspectRatio: "21:9", ImageSize: "4K"}, ImageConfig{ImageSize: "4K"}, "21:9", "4K", imageAspectSuffixAccountNote("21:9", false)},
		} {
			plain, plainNotes := send(test.plain, "", build)
			body, notes := send(test.config, test.suffix, build)
			if body != plain || !strings.Contains(body, test.sent) || strings.Contains(body, test.config.AspectRatio) || len(plainNotes) != 0 || !slices.Equal(notes, []string{test.note}) {
				t.Errorf("%s（Build %v）：说明 %q、%q，请求体\n%s\n没写宽高比时\n%s", test.name, build, plainNotes, notes, body, plain)
			}
		}
	}
	image := Part{InlineData: &Blob{MIME: "image/png", Data: []byte("png")}}
	body, notes := send(ImageConfig{AspectRatio: "21:9", ImageSize: "768x512", Task: "upscale"}, "21:9", false, image)
	if strings.Contains(body, "21:9") || strings.Contains(body, "768x512") || !slices.Equal(notes, []string{upscaleAspectNote, upscaleSizeNote}) {
		t.Errorf("放大：说明 %q，请求体 %s", notes, body)
	}
}

// TestImageAspectNotesDocumented docs/logging.md 登记了两行说明
func TestImageAspectNotesDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	replaced := strings.Replace(imageAspectSuffixAccountNote("<宽>:<高>", true), "，按请求参数里的宽高比发送", "[，按请求参数里的宽高比发送]", 1)
	for _, note := range []string{imageCustomSizeAspectNote, replaced} {
		if row := "| `" + note + "` |"; !strings.Contains(string(data), row) {
			t.Errorf("docs/logging.md 没有 %q", row)
		}
	}
}
