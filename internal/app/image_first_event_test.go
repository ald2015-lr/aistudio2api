package app

import (
	"encoding/base64"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// TestNB3FirstEventTimeoutRepeatsImage 钉住两份 README 与 docs/protocol.md 的“格式、分辨率与超时”写的两个期限：一张 4K 图要 90 秒、图片是上游给的第一个
// 事件时——FIRST_EVENT_TIMEOUT 关闭（默认）只生成一次；设为 60 秒时每次都在出图前放弃、换号再发，发往上游的是同一个请求体，两个账号各生成一次、客户端
// 最后得到 504；设得比出图慢的时间长（120 秒）时仍只生成一次。REQUEST_TIMEOUT 比出图时间短（60 秒）时只生成一次、到期返回 504，请求日志的错误以
// “本服务首事件前期限”开头。发送的 imageSize 为 4K；在 synctest 气泡里按假时钟走
func TestNB3FirstEventTimeoutRepeatsImage(t *testing.T) {
	picture := imageV3GoldenPicture(t, "jpeg")
	frame := autoGoldenStream(`[[[[[[null,null,["image/jpeg","`+base64.StdEncoding.EncodeToString(picture)+`"]]],"model"]]]]`, autoGoldenStop)
	const body = `{"model":"` + nb3AppID + `","prompt":"画一只猫","quality":"high","response_format":"b64_json"}`
	for _, test := range []struct {
		name                string
		firstEvent, request time.Duration
		status, sends       int
		errPrefix           string
		repeats             int
	}{
		{"关闭（默认）", 0, 5 * time.Minute, http.StatusOK, 1, "", 0},
		{"60 秒，比出图短", time.Minute, 5 * time.Minute, http.StatusGatewayTimeout, 2, "上游首事件超时：1m0s 内没有收到上游事件", 2},
		{"120 秒，比出图长", 2 * time.Minute, 5 * time.Minute, http.StatusOK, 1, "", 0},
		{"REQUEST_TIMEOUT 比出图短", 0, time.Minute, http.StatusGatewayTimeout, 1, "本服务首事件前期限 1m0s 到期", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				upstream := &autoToolsEntryUpstream{streams: []string{frame, frame, frame}, delays: map[int]time.Duration{0: 90 * time.Second, 1: 90 * time.Second, 2: 90 * time.Second}}
				service := imageV3GoldenService(t, upstream, &imageV3GoldenTransport{catalog: catalogTestRaw(t, nb3AppRow([]int{21, 47, 49, 102}, nil))})
				service.firstEventTimeout.Store(int64(test.firstEvent))
				service.timeout.Store(int64(test.request))
				recorder, entries := nb3AppPost(t, service, "/v1/images/generations", body)
				bodies, accounts := upstream.sent()
				if recorder.Code != test.status || len(bodies) != test.sends || len(entries) != 1 || !strings.HasPrefix(entries[0].Error, test.errPrefix) || (test.errPrefix == "") != (entries[0].Error == "") {
					t.Fatalf("状态 %d，上游 %d 次（%v），请求日志 %+v\n%s", recorder.Code, len(bodies), accounts, entries, recorder.Body.String())
				}
				for _, sent := range bodies {
					if _, config := nb3AppConfig(t, sent); len(config) < 27 || !slices.Equal(config[26].([]any), []any{nil, "4K"}) || sent != bodies[0] {
						t.Errorf("每次发送应是同一个 4K 请求：%s", sent)
					}
				}
				if test.sends == 2 && accounts[0] == accounts[1] {
					t.Errorf("首事件超时应换号再发：%v", accounts)
				}
				repeats := 0
				for _, message := range serviceLogMessages(service.requests) {
					if strings.HasPrefix(message, "上游首事件超时 | 超时=1m0s | 模型="+nb3AppID) {
						repeats++
					}
				}
				if repeats != test.repeats {
					t.Errorf("“上游首事件超时”写了 %d 行，期望 %d", repeats, test.repeats)
				}
				if got := recorder.Body.String(); test.status == http.StatusOK && !strings.Contains(got, base64.StdEncoding.EncodeToString(picture)) {
					t.Errorf("没有写输出格式时应原样返回模型给的 JPEG：%s", got)
				}
			})
		})
	}
}
