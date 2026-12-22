package app

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

// NB3 的本机输出格式转换（第 5 步）在服务层的端到端测试：经 Gemini 原生入口（非流式与流式）要求 JPEG 时，上游请求体与没写时相同（输出格式不发给
// 上游），响应里上游给的 PNG 在本机转成 JPEG；转码失败时这张图按上游原样返回、客户端照常收到 200，请求日志的错误列写一句，这一行请求日志与用量
// 账本按失败记（与媒体保存失败相同，docs/logging.md 照此写）；旧图片模型写同样的要求时不转换，响应与没写
// 时逐字节相同，写一行说明。Chat 的端到端见 TestNB3ChatImageConfigApp

// imageOutputAppIgnoredNote 为旧图片模型写了输出格式时的说明（与 api 的原文相同）
const imageOutputAppIgnoredNote = "输出格式只对 Nano Banana 3 这类图片模型在本机转换（" + imageV3GoldenImage + " 不在范围内），按模型原样返回"

// imageOutputAppInline 取出 Gemini 响应（非流式或流式）里 inlineData 的 MIME 与解出的字节，按出现顺序
var imageOutputAppInline = regexp.MustCompile(`"inlineData":\{"data":"([A-Za-z0-9+/=]+)","mimeType":"([^"]+)"\}`)

func imageOutputAppImages(t *testing.T, body string) ([]string, [][]byte) {
	t.Helper()
	var mimes []string
	var data [][]byte
	for _, match := range imageOutputAppInline.FindAllStringSubmatch(body, -1) {
		decoded, err := base64.StdEncoding.DecodeString(match[1])
		if err != nil {
			t.Fatal(err)
		}
		mimes, data = append(mimes, match[2]), append(data, decoded)
	}
	return mimes, data
}

// imageOutputAppFrame 返回上游只回一段 PNG inlineData 的流（data 为图片字节，可以是坏的）
func imageOutputAppFrame(data []byte) string {
	inline := `[null,null,["image/png","` + base64.StdEncoding.EncodeToString(data) + `"]]`
	return autoGoldenStream(`[[[[[`+inline+`],"model"]]]]`, autoGoldenStop)
}

// TestNB3GeminiOutputFormatApp 见文件开头
func TestNB3GeminiOutputFormatApp(t *testing.T) {
	pngData := imageV3GoldenPicture(t, "png")
	nb3Rows := [][]any{nb3AppRow([]int{21, 47, 49, 102}, nil)}
	old := imageV3GoldenRow(imageV3GoldenImage, []int{21, 47, 49}, 32768)
	old[75], old[76] = []int{1, 3}, []int{1, 2, 3, 4}
	body := func(config string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"画一只猫"}]}],"generationConfig":{"imageConfig":{` + config + `}}}`
	}
	geminiPath := func(model string, stream bool) string {
		if stream {
			return "/v1beta/models/" + model + ":streamGenerateContent?alt=sse"
		}
		return "/v1beta/models/" + model + ":generateContent"
	}
	for _, stream := range []bool{false, true} {
		name := fmt.Sprintf("流式=%v", stream)
		// NB3 要求 JPEG：上游请求体与没写时相同，响应里的 PNG 转成 JPEG，没有说明与错误
		var lastEntry api.AccessLog
		send := func(rows [][]any, model, config string, frame string) (string, string, *trackedService, string) {
			t.Helper()
			service, upstream := nb3AppService(t, rows, frame)
			recorder, entries := nb3AppPost(t, service, geminiPath(model, stream), body(config))
			sent := upstream.sent()
			if recorder.Code != http.StatusOK || len(sent) != 1 || len(entries) == 0 {
				t.Fatalf("%s %s：状态 %d，上游 %d 次，请求日志 %d 条：%s", name, config, recorder.Code, len(sent), len(entries), recorder.Body.String())
			}
			lastEntry = entries[len(entries)-1]
			return recorder.Body.String(), sent[0], service, lastEntry.Error
		}
		plainBody, plainSent, _, _ := send(nb3Rows, nb3AppID, "", imageOutputAppFrame(pngData))
		if mimes, data := imageOutputAppImages(t, plainBody); !slices.Equal(mimes, []string{"image/png"}) || !bytes.Equal(data[0], pngData) {
			t.Fatalf("%s：没写输出格式时应原样返回：%v", name, mimes)
		}
		withBody, withSent, service, accessError := send(nb3Rows, nb3AppID, `"outputMimeType":"image/jpeg","outputCompressionQuality":80`, imageOutputAppFrame(pngData))
		if withSent != plainSent {
			t.Fatalf("%s：输出格式不应发给上游\n%s\n%s", name, withSent, plainSent)
		}
		mimes, data := imageOutputAppImages(t, withBody)
		if !slices.Equal(mimes, []string{"image/jpeg"}) {
			t.Fatalf("%s：应转成 JPEG：%v %s", name, mimes, withBody)
		}
		if _, kind, err := image.Decode(bytes.NewReader(data[0])); err != nil || kind != "jpeg" {
			t.Fatalf("%s：转换后的图片解不回：%v %s", name, err, kind)
		}
		if accessError != "" || progressLogged(service, imageOutputAppIgnoredNote) {
			t.Fatalf("%s：不应有错误与说明：%q %v", name, accessError, serviceLogMessages(service.requests))
		}

		// 转码失败：这张图按上游原样返回，客户端照常收到 200（send 里核对），请求日志的错误列写一句；错误列非空，所以这一行请求日志按“请求失败”记，
		// 用量账本同样记为失败
		broken := pngData[:len(pngData)/2]
		failedBody, _, _, accessError := send(nb3Rows, nb3AppID, `"outputMimeType":"image/jpeg"`, imageOutputAppFrame(broken))
		if mimes, data := imageOutputAppImages(t, failedBody); !slices.Equal(mimes, []string{"image/png"}) || !bytes.Equal(data[0], broken) {
			t.Fatalf("%s：转码失败应原样返回：%v", name, mimes)
		}
		if !strings.HasPrefix(accessError, "图片转码失败，本次按模型原样返回: ") {
			t.Fatalf("%s：请求日志的错误 = %q", name, accessError)
		}
		if data, level, message := finishedRequestLog(lastEntry); lastEntry.Status != http.StatusOK || data.State != "failed" || level != "ERROR" || message != "请求失败" ||
			requestRow(lastEntry, time.Time{}).State != "failed" {
			t.Fatalf("%s：转码失败时请求日志与用量账本应按失败记：状态 %d %s %s %s，账本 %s", name, lastEntry.Status, data.State, level, message, requestRow(lastEntry, time.Time{}).State)
		}

		// 旧图片模型：不转换，响应与上游请求体都与没写时逐字节相同（除响应里的随机 ID），写一行说明
		oldPlain, oldPlainSent, _, _ := send([][]any{old}, imageV3GoldenImage, "", imageOutputAppFrame(pngData))
		oldWith, oldWithSent, service, _ := send([][]any{old}, imageV3GoldenImage, `"outputMimeType":"image/jpeg"`, imageOutputAppFrame(pngData))
		if imageV3GoldenNormalize(oldWith) != imageV3GoldenNormalize(oldPlain) || oldWithSent != oldPlainSent {
			t.Fatalf("%s：旧图片模型写输出格式时应与没写时相同\n%s\n%s", name, oldWith, oldPlain)
		}
		if !progressLogged(service, imageOutputAppIgnoredNote) {
			t.Fatalf("%s：旧图片模型应写说明：%v", name, serviceLogMessages(service.requests))
		}
	}
}

// TestImageConvertOutcomeMatchesMediaSave 钉住 docs/logging.md 与 docs/protocol.md 的写法：NB3 本机转换没有转成（转码失败、超过像素上限）
// 与视频、音频保存失败改为内联输出是同一机制，客户端收到 200、错误列非空，这一行请求日志按“请求失败”（ERROR，state=failed）记，用量账本同样记为失败
func TestImageConvertOutcomeMatchesMediaSave(t *testing.T) {
	for _, message := range []string{
		"媒体保存失败，本次改为内联输出: 测试用原因",
		"图片转码失败，本次按模型原样返回: 测试用原因",
		"图片超过本机转换像素上限，本次按模型原样返回",
	} {
		entry := api.AccessLog{Method: http.MethodPost, Path: "/v1beta/models/m:generateContent", Status: http.StatusOK, Error: message}
		data, level, summary := finishedRequestLog(entry)
		if data.State != "failed" || level != "ERROR" || summary != "请求失败" || data.Error != message {
			t.Fatalf("%q：请求日志应按失败记：%s %s %s %q", message, data.State, level, summary, data.Error)
		}
		if row := requestRow(entry, time.Time{}); row.State != "failed" || row.Status != http.StatusOK {
			t.Fatalf("%q：用量账本应按失败记：%s %d", message, row.State, row.Status)
		}
	}
}
