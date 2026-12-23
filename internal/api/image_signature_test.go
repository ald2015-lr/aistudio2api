package api

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// NB3 范围图片模型输出图片的思考签名：登记、按图片内容还原、还原不到时的说明与 Interactions 的 thought 步骤（见 image_signature.go）

// signatureTestImages 为测试用的两张图片（按文件头认得出的 PNG 与 JPEG）
var signatureTestImages = [2][]byte{modelMediaPNG, modelMediaJPEG}

// signatureTestEvents 为 NB3 的一次回复：思考、分两片的文字（第一片带签名）、带签名的 PNG、不带签名的文字、带签名的 JPEG
func signatureTestEvents() []aistudio.Event {
	return []aistudio.Event{
		{Kind: aistudio.EventReasoning, Text: "先想构图"},
		{Kind: aistudio.EventText, Text: "这是", ThoughtSignature: "sig-text"},
		{Kind: aistudio.EventText, Text: "图片"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: signatureTestImages[0]}, ThoughtSignature: "sig-one"},
		{Kind: aistudio.EventText, Text: "第二张"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/jpeg", Data: signatureTestImages[1]}, ThoughtSignature: "sig-two"},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}
}

func signatureTestKey(scope string, content string) imageSignatureKey {
	return imageSignatureKey{scope, sha256.Sum256([]byte(content))}
}

func signatureTestDataURI(mimeType string, data []byte) string {
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
}

// signatureTestNotes 返回请求里图片签名的说明：WARN（Notes）与 INFO（InfoNotes）
func signatureTestNotes(request *aistudio.GenerateRequest) (warn []string, info []string) {
	filter := func(notes []string) []string {
		var kept []string
		for _, note := range notes {
			if strings.HasPrefix(note, imageSignatureMissingNote) || strings.HasPrefix(note, imageSignatureRestoredNote) {
				kept = append(kept, note)
			}
		}
		return kept
	}
	return filter(request.Notes), filter(request.InfoNotes)
}

// TestImageSignatureStoreLimits 总字节数与条数两种上限：超过时从最久没用的淘汰（用到过的往后排），单条超过总字节数的不登记、也不挤掉别的，
// 同一张图再登记时换成新的，字节数随之增减；另一种写法的键与图片同进同出；作用域不同查不到
func TestImageSignatureStoreLimits(t *testing.T) {
	store := newImageSignatureStore()
	if store.maxBytes != 256<<20 || store.maxEntries != 2048 || store.ttl != 24*time.Hour {
		t.Fatalf("默认上限 %d 字节、%d 条、%s", store.maxBytes, store.maxEntries, store.ttl)
	}
	store.maxBytes = 3*imageSignatureOverhead + 30
	remember := func(name string, size int) {
		store.Remember(imageSignature{signature: strings.Repeat("s", size)}, signatureTestKey("a", name))
	}
	has := func(name string) bool {
		_, ok := store.entries[signatureTestKey("a", name)]
		return ok
	}
	remember("1", 10)
	remember("2", 10)
	remember("3", 10)
	if store.bytes != store.maxBytes || store.order.Len() != 3 {
		t.Fatalf("恰好等于上限时都保留：%d 字节 %d 条", store.bytes, store.order.Len())
	}
	if record, ok := store.Lookup(signatureTestKey("a", "1")); !ok || record.signature != strings.Repeat("s", 10) {
		t.Fatalf("查不到刚登记的：%v %v", record, ok)
	}
	if _, ok := store.Lookup(signatureTestKey("b", "1")); ok {
		t.Fatal("作用域不同不应查到")
	}
	// 1 刚用过：超过上限时先淘汰 2
	remember("4", 10)
	if !has("1") || has("2") || !has("3") || !has("4") || store.bytes != store.maxBytes {
		t.Fatalf("应淘汰最久没用的 2：%v %v %v %v，%d 字节", has("1"), has("2"), has("3"), has("4"), store.bytes)
	}
	// 单条超过总上限：不登记、不淘汰别的
	remember("5", int(store.maxBytes))
	if has("5") || store.order.Len() != 3 {
		t.Fatalf("单条超过总上限的不应登记：%v %d 条", has("5"), store.order.Len())
	}
	// 同一张图再登记：换成新的，只算一次
	remember("4", 4)
	if record, _ := store.Lookup(signatureTestKey("a", "4")); record.signature != "ssss" || !has("1") || !has("3") || store.order.Len() != 3 || store.bytes != store.maxBytes-6 {
		t.Fatalf("再登记应换成新的、不挤掉别的：%q，%d 条 %d 字节", record.signature, store.order.Len(), store.bytes)
	}
	// 大的一条把其余的都挤掉；图片前文字的签名也算字节数
	store.Remember(imageSignature{signature: "s", lead: &leadingTextSignature{signature: strings.Repeat("t", 2*imageSignatureOverhead+20)}}, signatureTestKey("a", "6"))
	if !has("6") || store.order.Len() != 1 || store.bytes != 3*imageSignatureOverhead+21 {
		t.Fatalf("图片前文字的签名应计入：%d 条 %d 字节", store.order.Len(), store.bytes)
	}

	// 条数上限；两个键的记录一起淘汰，字节数归零
	store = newImageSignatureStore()
	store.maxEntries = 2
	store.Remember(imageSignature{signature: "svg"}, signatureTestKey("a", "svg"), signatureTestKey("a", "fence"))
	if record, ok := store.Lookup(signatureTestKey("a", "fence")); !ok || record.signature != "svg" {
		t.Fatalf("另一种写法的键应查到同一条：%v %v", record, ok)
	}
	remember("1", 1)
	if !has("svg") || !has("fence") {
		t.Fatal("没到条数上限不应淘汰")
	}
	remember("2", 1)
	if has("svg") || has("fence") || !has("1") || !has("2") || len(store.entries) != 2 {
		t.Fatalf("超过条数上限应淘汰最早的一条与它的两个键：%d 个键", len(store.entries))
	}
	store.removeLocked(store.order.Back())
	store.removeLocked(store.order.Back())
	if store.bytes != 0 || len(store.entries) != 0 {
		t.Fatalf("清空后仍有 %d 字节、%d 个键", store.bytes, len(store.entries))
	}
}

// TestImageSignatureStoreExpiry 登记或上次用到之后 24 小时到期；没有新请求时也按时放掉内存，用到过的续期
func TestImageSignatureStoreExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newImageSignatureStore()
		length := func() int {
			synctest.Wait()
			store.mu.Lock()
			defer store.mu.Unlock()
			return store.order.Len()
		}
		store.Remember(imageSignature{signature: "one"}, signatureTestKey("a", "1"))
		time.Sleep(time.Hour)
		store.Remember(imageSignature{signature: "two"}, signatureTestKey("a", "2"))
		time.Sleep(22 * time.Hour)
		if _, ok := store.Lookup(signatureTestKey("a", "1")); !ok {
			t.Fatal("23 小时后应还在")
		}
		// 1 刚续期；2 在登记后 24 小时（再过 2 小时）由定时器清掉，不需要新请求
		time.Sleep(2*time.Hour - time.Nanosecond)
		if length() != 2 {
			t.Fatalf("2 还没到期：%d 条", length())
		}
		time.Sleep(time.Nanosecond)
		if length() != 1 {
			t.Fatalf("2 到期后应由定时器清掉：%d 条", length())
		}
		if _, ok := store.Lookup(signatureTestKey("a", "2")); ok {
			t.Fatal("到期的不应再查到")
		}
		time.Sleep(23 * time.Hour)
		if length() != 0 || store.bytes != 0 || store.sweeping {
			t.Fatalf("都到期后应清空、不留定时器：%d 条 %d 字节 %v", length(), store.bytes, store.sweeping)
		}
		// 清空之后再登记照常定时清理
		store.Remember(imageSignature{signature: "three"}, signatureTestKey("a", "3"))
		time.Sleep(25 * time.Hour)
		if length() != 0 {
			t.Fatalf("再登记的也应按时清掉：%d 条", length())
		}
	})
}

// TestImageSignatureRecorder 一次回复里登记哪些签名：每张图片自己的签名；第一张图片之前的文字（几片连起来、去掉首尾空白）与它的签名（取最后一个，
// 单独到达的也算）；开头单独到达的签名给随后第一段文字或第一张图片，它们自己有签名时不用；图片没有签名时登记为“没有签名”；函数调用与代码执行
// 之后的文字、图片之后的文字不算；视频与只有地址的图片不登记，占位值不算签名
func TestImageSignatureRecorder(t *testing.T) {
	image := func(content string, signature string) aistudio.Event {
		return aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: []byte(content)}, ThoughtSignature: signature}
	}
	text := func(value string, signature string) aistudio.Event {
		return aistudio.Event{Kind: aistudio.EventText, Text: value, ThoughtSignature: signature}
	}
	alone := func(signature string) aistudio.Event {
		return aistudio.Event{Kind: aistudio.EventThoughtSignature, ThoughtSignature: signature}
	}
	lead := func(value string, signature string) *leadingTextSignature {
		return &leadingTextSignature{digest: sha256.Sum256([]byte(value)), signature: signature}
	}
	thinking := aistudio.Event{Kind: aistudio.EventReasoning, Text: "想", ThoughtSignature: "sig-thought"}
	for _, test := range []struct {
		name   string
		events []aistudio.Event
		want   map[string]imageSignature
	}{
		{"只有图片", []aistudio.Event{thinking, image("1", "one")}, map[string]imageSignature{"1": {signature: "one"}}},
		{"文字与两张图片", []aistudio.Event{text(" 图", "a"), text("片\n", ""), image("1", "one"), text("又", "b"), image("2", "two")},
			map[string]imageSignature{"1": {signature: "one", lead: lead("图片", "a")}, "2": {signature: "two"}}},
		{"文字几片都带签名取最后一个", []aistudio.Event{text("图", "a"), text("片", "b"), image("1", "one")},
			map[string]imageSignature{"1": {signature: "one", lead: lead("图片", "b")}}},
		{"文字中途单独到达的签名", []aistudio.Event{text("图", ""), alone("a"), text("片", ""), image("1", "one")},
			map[string]imageSignature{"1": {signature: "one", lead: lead("图片", "a")}}},
		{"文字中间夹着思考", []aistudio.Event{text("图", "a"), thinking, text("片", ""), image("1", "one")},
			map[string]imageSignature{"1": {signature: "one", lead: lead("图片", "a")}}},
		{"开头单独到达的签名给文字", []aistudio.Event{alone("a"), text("图片", ""), image("1", "one")},
			map[string]imageSignature{"1": {signature: "one", lead: lead("图片", "a")}}},
		{"开头单独到达的签名给图片", []aistudio.Event{alone("a"), image("1", ""), image("2", "")},
			map[string]imageSignature{"1": {signature: "a"}, "2": {}}},
		{"开头单独到达的签名不覆盖", []aistudio.Event{alone("a"), image("1", "one")}, map[string]imageSignature{"1": {signature: "one"}}},
		{"开头单独到达的签名不覆盖文字的", []aistudio.Event{alone("a"), text("图片", "b"), image("1", "one")},
			map[string]imageSignature{"1": {signature: "one", lead: lead("图片", "b")}}},
		{"上游没有给签名", []aistudio.Event{text("图片", ""), image("1", "")}, map[string]imageSignature{"1": {}}},
		{"占位值不算签名", []aistudio.Event{text("图片", skipThoughtSignature), image("1", skipThoughtSignature)}, map[string]imageSignature{"1": {}}},
		{"只有空白的文字", []aistudio.Event{text("\n", "a"), image("1", "one")}, map[string]imageSignature{"1": {signature: "one"}}},
		{"代码执行之后的文字不是第一段", []aistudio.Event{
			{Kind: aistudio.EventExecutableCode, ExecutableCode: &aistudio.ExecutableCode{Code: "x"}}, alone("c"), text("图片", "a"), image("1", "one"),
		}, map[string]imageSignature{"1": {signature: "one"}}},
		{"视频与只有地址的图片", []aistudio.Event{
			{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "video/mp4", Data: []byte("v")}, ThoughtSignature: "v"},
			{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", URL: "https://media.example.com/1.png"}, ThoughtSignature: "u"},
			text("图片", "a"), image("1", "one"),
		}, map[string]imageSignature{"1": {signature: "one"}}},
		{"没有图片的回复", []aistudio.Event{text("图片", "a")}, map[string]imageSignature{}},
	} {
		recorder := &imageSignatureRecorder{store: newImageSignatureStore(), scope: "a"}
		for _, event := range test.events {
			recorder.observe(event)
		}
		if recorder.store.order.Len() != len(test.want) {
			t.Errorf("%s：登记 %d 条，期望 %d 条", test.name, recorder.store.order.Len(), len(test.want))
		}
		for content, want := range test.want {
			if got, ok := recorder.store.Lookup(signatureTestKey("a", content)); !ok || !reflect.DeepEqual(got, want) {
				t.Errorf("%s：图片 %s = %+v（%v），期望 %+v", test.name, content, got, ok, want)
			}
		}
	}
}

// TestImageSignatureRestoreText 图片之前文字的还原：首尾空白不同、客户端拆成几个 part、前一条模型消息的文字并进来时都认得出；文字改过时不还原、
// 记一段；客户端带回了文字的签名（在文字上，或作为单独的 part）时不动；思考不算文字；不改动传入的 part
func TestImageSignatureRestoreText(t *testing.T) {
	store := newImageSignatureStore()
	store.Remember(imageSignature{signature: "one", lead: &leadingTextSignature{digest: sha256.Sum256([]byte("这是图片")), signature: "a"}},
		imageSignatureKey{"a", sha256.Sum256(modelMediaPNG)})
	picture := inlinePart("image/png", modelMediaPNG)
	signed := picture
	signed.ThoughtSignature = "client"
	placeholder := picture
	placeholder.ThoughtSignature = skipThoughtSignature
	text := func(value string, signature string) aistudio.Part {
		return aistudio.Part{Text: value, ThoughtSignature: signature}
	}
	hash := "inline:image/png:" + mediaHash(modelMediaPNG)
	for _, test := range []struct {
		name   string
		parts  []aistudio.Part
		want   string
		result imageSignatureRestore
	}{
		{"首尾空白不同", []aistudio.Part{text("这是图片\n", ""), picture}, "text:这是图片\n+sig:a|" + hash + "+sig:one", imageSignatureRestore{images: 1, texts: 1}},
		{"拆成几个 part", []aistudio.Part{text("这是", ""), text("图片", ""), picture}, "text:这是+sig:a|text:图片|" + hash + "+sig:one",
			imageSignatureRestore{images: 1, texts: 1}},
		{"并进了前一条模型消息", []aistudio.Part{text("稍等", ""), text("这是图片", ""), picture}, "text:稍等|text:这是图片+sig:a|" + hash + "+sig:one",
			imageSignatureRestore{images: 1, texts: 1}},
		{"文字改过", []aistudio.Part{text("这是图", ""), picture}, "text:这是图|" + hash + "+sig:one", imageSignatureRestore{images: 1, edited: 1}},
		{"文字去掉了", []aistudio.Part{picture}, hash + "+sig:one", imageSignatureRestore{images: 1}},
		{"占位值", []aistudio.Part{text("这是图片", skipThoughtSignature), placeholder}, "text:这是图片+sig:a|" + hash + "+sig:one",
			imageSignatureRestore{images: 1, texts: 1}},
		{"客户端带回图片的签名", []aistudio.Part{text("这是图片", ""), signed}, "text:这是图片+sig:a|" + hash + "+sig:client", imageSignatureRestore{texts: 1}},
		{"客户端带回文字的签名", []aistudio.Part{text("这是图片", "mine"), picture}, "text:这是图片+sig:mine|" + hash + "+sig:one", imageSignatureRestore{images: 1}},
		{"客户端在第一片上带回签名", []aistudio.Part{text("这是", "mine"), text("图片", ""), picture},
			"text:这是+sig:mine|text:图片|" + hash + "+sig:one", imageSignatureRestore{images: 1}},
		{"文字的签名是单独的 part", []aistudio.Part{{ThoughtSignature: "a"}, text("这是图片", ""), picture},
			"+sig:a|text:这是图片|" + hash + "+sig:one", imageSignatureRestore{images: 1}},
		{"图片的签名是单独的 part", []aistudio.Part{{ThoughtSignature: "one"}, picture}, "+sig:one|" + hash, imageSignatureRestore{}},
		{"前面是别的单独签名", []aistudio.Part{{ThoughtSignature: "thinking"}, text("这是图片", ""), picture},
			"+sig:thinking|text:这是图片+sig:a|" + hash + "+sig:one", imageSignatureRestore{images: 1, texts: 1}},
		{"思考不算文字", []aistudio.Part{{Text: "这是图片", Thought: true}, picture}, "text:这是图片|" + hash + "+sig:one", imageSignatureRestore{images: 1}},
		{"两次同一张图", []aistudio.Part{picture, picture}, hash + "+sig:one|" + hash + "+sig:one", imageSignatureRestore{images: 2}},
		{"都带回了签名", []aistudio.Part{text("这是图片", "mine"), signed}, "text:这是图片+sig:mine|" + hash + "+sig:client", imageSignatureRestore{}},
	} {
		contents := []aistudio.Content{{Role: aistudio.RoleAssistant, Parts: test.parts}}
		before := describeContents(contents)
		result := store.Restore("a", contents)
		if got := describeContents(contents); got != "assistant["+test.want+"]" || result != test.result {
			t.Errorf("%s：%s %+v\n期望 %s %+v", test.name, got, result, test.want, test.result)
		}
		if after := describeContents([]aistudio.Content{{Role: aistudio.RoleAssistant, Parts: test.parts}}); after != before {
			t.Errorf("%s：改动了传入的 part：%s", test.name, after)
		}
	}
	// 用户消息里的同一张图不动
	contents := []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{text("这是图片", ""), picture}}}
	if result := store.Restore("a", contents); result != (imageSignatureRestore{}) || describeContents(contents) != "user[text:这是图片|"+hash+"]" {
		t.Errorf("用户消息：%s %+v", describeContents(contents), result)
	}
}

// signatureTestEntry 为一个入口的一次多轮改图：path 与 body 为请求（history 为空时是第一轮，否则是带上一轮回复的第二轮，是 assistant 消息或
// 步骤的 JSON 片段，各入口自己的写法），reply 从第一轮的响应里取出只认图片与文字的客户端会带回的那一段
type signatureTestEntry struct {
	name, path string
	header     map[string]string
	body       func(model string, history string) string
	reply      func(t *testing.T, response string) string
}

// signatureTestStream 把请求体改成流式
func signatureTestStream(body func(string, string) string) func(string, string) string {
	return func(model string, history string) string {
		return strings.TrimSuffix(body(model, history), "}") + `,"stream":true}`
	}
}

func signatureTestEntries() []signatureTestEntry {
	object := func(t *testing.T, text string) map[string]any {
		t.Helper()
		var value map[string]any
		if err := json.Unmarshal([]byte(text), &value); err != nil {
			t.Fatalf("响应不是 JSON：%s", text)
		}
		return value
	}
	list := func(value any) []any { items, _ := value.([]any); return items }
	entry := func(value any) map[string]any { item, _ := value.(map[string]any); return item }

	chat := func(model string, history string) string {
		return `{"model":"` + model + `","messages":[{"role":"user","content":"画"}` + history + `,{"role":"user","content":"改"}]}`
	}
	assistant := func(t *testing.T, content any) string {
		return "," + mustJSONText(t, map[string]any{"role": "assistant", "content": content})
	}
	messages := func(model string, history string) string {
		return `{"model":"` + model + `","max_tokens":1024,"messages":[{"role":"user","content":"画"}` + history + `,{"role":"user","content":"改"}]}`
	}
	anthropicVersion := map[string]string{"anthropic-version": "2023-06-01"}
	responses := func(model string, history string) string {
		return `{"model":"` + model + `","store":false,"input":[{"role":"user","content":"画"}` + history + `,{"role":"user","content":"改"}]}`
	}
	// responsesItems 把 output 各项原样放回 input，responsesReply 为自己把图片放进 assistant 消息的客户端
	responsesItems := func(t *testing.T, output []any) string {
		var history strings.Builder
		for _, item := range output {
			history.WriteString("," + mustJSONText(t, item))
		}
		return history.String()
	}
	responsesStreamOutput := func(t *testing.T, response string) []any {
		events := sseData(t, response)
		return list(entry(events[len(events)-1]["response"])["output"])
	}
	responsesReply := func(t *testing.T, output []any) string {
		var content []any
		for _, raw := range output {
			switch item := entry(raw); item["type"] {
			case "message":
				content = append(content, map[string]any{"type": "output_text", "text": entry(list(item["content"])[0])["text"]})
			case "image_generation_call":
				content = append(content, map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + item["result"].(string)})
			}
		}
		return assistant(t, content)
	}
	interactions := func(model string, history string) string {
		return `{"model":"` + model + `","store":false,"input":[{"type":"user_input","content":[{"type":"text","text":"画"}]}` + history +
			`,{"type":"user_input","content":[{"type":"text","text":"改"}]}]}`
	}
	// interactionReply 只带回 kinds 里的步骤
	interactionReply := func(t *testing.T, steps []any, kinds ...string) string {
		var history strings.Builder
		for _, step := range steps {
			if slices.Contains(kinds, entry(step)["type"].(string)) {
				history.WriteString("," + mustJSONText(t, step))
			}
		}
		return history.String()
	}
	gemini := func(_ string, history string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"画"}]}` + history + `,{"role":"user","parts":[{"text":"改"}]}]}`
	}
	modelTurn := func(t *testing.T, parts []any) string {
		return "," + mustJSONText(t, map[string]any{"role": "model", "parts": parts})
	}
	geminiParts := func(t *testing.T, response string) []any {
		return list(entry(entry(list(object(t, response)["candidates"])[0])["content"])["parts"])
	}
	return []signatureTestEntry{
		{name: "Chat", path: "/v1/chat/completions", body: chat, reply: func(t *testing.T, response string) string {
			return assistant(t, entry(entry(list(object(t, response)["choices"])[0])["message"])["content"])
		}},
		{name: "Chat 流式", path: "/v1/chat/completions", body: signatureTestStream(chat), reply: func(t *testing.T, response string) string {
			var content strings.Builder
			for _, chunk := range sseData(t, response) {
				for _, choice := range list(chunk["choices"]) {
					text, _ := entry(entry(choice)["delta"])["content"].(string)
					content.WriteString(text)
				}
			}
			return assistant(t, content.String())
		}},
		{name: "Messages", path: "/v1/messages", header: anthropicVersion, body: messages, reply: func(t *testing.T, response string) string {
			var content []any
			for _, block := range list(object(t, response)["content"]) {
				if entry(block)["type"] == "text" {
					content = append(content, block)
				}
			}
			return assistant(t, content)
		}},
		{name: "Messages 流式", path: "/v1/messages", header: anthropicVersion, body: signatureTestStream(messages), reply: func(t *testing.T, response string) string {
			blocks := map[float64]string{}
			var order []float64
			for _, event := range sseData(t, response) {
				if text, ok := entry(event["delta"])["text"].(string); ok {
					index := event["index"].(float64)
					if _, seen := blocks[index]; !seen {
						order = append(order, index)
					}
					blocks[index] += text
				}
			}
			var content []any
			for _, index := range order {
				content = append(content, map[string]any{"type": "text", "text": blocks[index]})
			}
			return assistant(t, content)
		}},
		{name: "Responses", path: "/v1/responses", body: responses, reply: func(t *testing.T, response string) string {
			return responsesItems(t, list(object(t, response)["output"]))
		}},
		{name: "Responses 流式", path: "/v1/responses", body: signatureTestStream(responses), reply: func(t *testing.T, response string) string {
			return responsesItems(t, responsesStreamOutput(t, response))
		}},
		{name: "Responses 放进 assistant 消息", path: "/v1/responses", body: responses, reply: func(t *testing.T, response string) string {
			return responsesReply(t, list(object(t, response)["output"]))
		}},
		{name: "Interactions 丢掉 thought", path: "/v1beta/interactions", body: interactions, reply: func(t *testing.T, response string) string {
			return interactionReply(t, list(object(t, response)["steps"]), "model_output")
		}},
		{name: "Interactions 流式丢掉 thought", path: "/v1beta/interactions", body: signatureTestStream(interactions), reply: func(t *testing.T, response string) string {
			return interactionReply(t, signatureTestSteps(t, response), "model_output")
		}},
		{name: "Gemini 去掉签名", path: "/v1beta/models/{model}:generateContent", body: gemini, reply: func(t *testing.T, response string) string {
			parts := geminiParts(t, response)
			for _, part := range parts {
				delete(entry(part), "thoughtSignature")
			}
			return modelTurn(t, parts)
		}},
		// new-api 等中转把 inlineData 转成 Markdown、几段之间换行，下一轮整段作为 model 文本回传
		{name: "Gemini 经中转转成 Markdown", path: "/v1beta/models/{model}:generateContent", body: gemini, reply: func(t *testing.T, response string) string {
			var texts []string
			for _, part := range geminiParts(t, response) {
				if inline := entry(entry(part)["inlineData"]); inline != nil {
					texts = append(texts, "![image](data:"+inline["mimeType"].(string)+";base64,"+inline["data"].(string)+")")
				} else if entry(part)["thought"] != true {
					texts = append(texts, entry(part)["text"].(string))
				}
			}
			return modelTurn(t, []any{map[string]any{"text": strings.Join(texts, "\n")}})
		}},
	}
}

// signatureTestSteps 把 Interactions 的流式响应还原成步骤
func signatureTestSteps(t *testing.T, response string) []any {
	t.Helper()
	var steps []any
	for _, event := range interactionSSE(t, response) {
		switch event.name {
		case "step.start":
			step := event.data["step"].(map[string]any)
			steps = append(steps, step)
		case "step.delta":
			step := steps[len(steps)-1].(map[string]any)
			delta := event.data["delta"].(map[string]any)
			switch delta["type"] {
			case "thought_signature":
				if step["signature"] != nil {
					t.Fatalf("同一步里有两个签名：%s", response)
				}
				step["signature"] = delta["signature"]
			case "thought_summary":
				step["summary"] = append(step["summary"].([]any), delta["content"])
			default:
				content, _ := step["content"].([]any)
				if last := len(content) - 1; last >= 0 && delta["type"] == "text" && content[last].(map[string]any)["type"] == "text" {
					previous := content[last].(map[string]any)
					previous["text"] = previous["text"].(string) + delta["text"].(string)
				} else {
					step["content"] = append(content, delta)
				}
			}
		}
	}
	return steps
}

// signatureTestSecondTurn 发两轮请求，返回第二轮交给生成服务的请求
func signatureTestSecondTurn(t *testing.T, handler http.Handler, service *imageEventsService, entry signatureTestEntry, model string) *aistudio.GenerateRequest {
	t.Helper()
	path := strings.ReplaceAll(entry.path, "{model}", model)
	first := postJSON(t, handler, path, entry.body(model, ""), entry.header)
	if first.Code != http.StatusOK {
		t.Fatalf("%s 第一轮：%d %s", entry.name, first.Code, first.Body.String())
	}
	if warn, info := signatureTestNotes(service.last); len(warn)+len(info) != 0 {
		t.Fatalf("%s 第一轮没有图片，不应写说明：%q %q", entry.name, warn, info)
	}
	service.last = nil
	second := postJSON(t, handler, path, entry.body(model, entry.reply(t, first.Body.String())), entry.header)
	if second.Code != http.StatusOK || service.last == nil {
		t.Fatalf("%s 第二轮：%d %s", entry.name, second.Code, second.Body.String())
	}
	return service.last
}

// signatureTestTurn 把模型那一轮写成便于比较的文本：文字去掉末尾的换行（各入口拼接文字与图片时补的不同）
func signatureTestTurn(t *testing.T, contents []aistudio.Content) string {
	t.Helper()
	if len(contents) != 3 || contents[1].Role != aistudio.RoleAssistant {
		t.Fatalf("历史 %s，期望 用户、模型、用户 三轮", describeContents(contents))
	}
	turn := contents[1]
	turn.Parts = slices.Clone(turn.Parts)
	for index := range turn.Parts {
		turn.Parts[index].Text = strings.TrimSpace(turn.Parts[index].Text)
	}
	turn.Parts = slices.DeleteFunc(turn.Parts, func(part aistudio.Part) bool { return reflect.DeepEqual(part, aistudio.Part{}) })
	return describeContents([]aistudio.Content{turn})
}

// TestImageSignatureRoundTrip 各入口的多轮改图（流式与非流式，只认图片与文字、丢掉其余内容的客户端）：NB3 上一轮的两张图片与第一张之前的文字在
// 第二轮交给生成服务时都带着生成时的签名，第二张图片之前没有签名的文字仍没有，请求说明只有一行 INFO；没有签名的回复与还原不到的见其他用例。
// 旧图片模型（不在 NB3 范围）收到同样的历史时照旧没有签名、没有说明
func TestImageSignatureRoundTrip(t *testing.T) {
	one, two := "inline:image/png:"+mediaHash(signatureTestImages[0]), "inline:image/jpeg:"+mediaHash(signatureTestImages[1])
	restored := "assistant[text:这是图片+sig:sig-text|" + one + "+sig:sig-one|text:第二张|" + two + "+sig:sig-two]"
	// Responses 的 output 里文字全部并成一条消息、图片在后，图片之前的文字因此与生成时不同
	merged := "assistant[text:这是图片第二张|" + one + "+sig:sig-one|" + two + "+sig:sig-two]"
	for _, entry := range signatureTestEntries() {
		service := &imageEventsService{events: signatureTestEvents()}
		service.models = imageOptionsModels()
		handler := NewHandler(service, Config{APIKey: "sk-test"})
		want, wantWarn, wantInfo := restored, []string(nil), []string{imageSignatureRestoredNote + " | 还原的图片=2 | 还原的图片前文字=1"}
		if strings.HasPrefix(entry.name, "Responses") {
			want, wantWarn, wantInfo = merged, []string{imageSignatureMissingNote + " | 与生成时不同的图片前文字=1 | 还原的图片=2"}, nil
		}
		request := signatureTestSecondTurn(t, handler, service, entry, imageOptionsNB3)
		if got := signatureTestTurn(t, request.Contents); got != want {
			t.Errorf("%s：第二轮的模型消息\n%s\n期望\n%s", entry.name, got, want)
		}
		if warn, info := signatureTestNotes(request); !slices.Equal(warn, wantWarn) || !slices.Equal(info, wantInfo) {
			t.Errorf("%s：说明 WARN %q INFO %q\n期望 %q %q", entry.name, warn, info, wantWarn, wantInfo)
		}

		request = signatureTestSecondTurn(t, handler, service, entry, imageOptionsOld)
		if got := signatureTestTurn(t, request.Contents); strings.Contains(got, "+sig:") {
			t.Errorf("%s：旧图片模型不应还原签名：%s", entry.name, got)
		}
		if warn, info := signatureTestNotes(request); len(warn)+len(info) != 0 {
			t.Errorf("%s：旧图片模型不应写说明：%q %q", entry.name, warn, info)
		}
	}
}

// TestImageSignatureConverted 本机转换过格式的图片按转换之后的内容登记（客户端收到、带回的是它）
func TestImageSignatureConverted(t *testing.T) {
	service := &imageEventsService{events: []aistudio.Event{
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: convertTestPNG(t, 8)}, ThoughtSignature: "sig-one"},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = imageOptionsModels()
	entries := signatureTestEntries()
	for _, name := range []string{"Chat", "Chat 流式", "Gemini 去掉签名", "Interactions 丢掉 thought", "Interactions 流式丢掉 thought"} {
		// 各用新的进程：转换出的 JPEG 逐字节相同，共用时查到的可能是前一个入口登记的
		handler := NewHandler(service, Config{APIKey: "sk-test"})
		entry := entries[slices.IndexFunc(entries, func(entry signatureTestEntry) bool { return entry.name == name })]
		body := entry.body
		entry.body = func(model string, history string) string {
			extra := `,"image_config":{"output_format":"jpeg"}}`
			switch {
			case strings.HasPrefix(name, "Gemini"):
				extra = `,"generationConfig":{"imageConfig":{"outputMimeType":"image/jpeg"}}}`
			case strings.HasPrefix(name, "Interactions"):
				extra = `,"response_format":{"type":"image","mime_type":"image/jpeg"}}`
			}
			return strings.TrimSuffix(body(model, history), "}") + extra
		}
		request := signatureTestSecondTurn(t, handler, service, entry, imageOptionsNB3)
		if got := signatureTestTurn(t, request.Contents); !strings.HasPrefix(got, "assistant[inline:image/jpeg:") || !strings.HasSuffix(got, "+sig:sig-one]") {
			t.Errorf("%s：转换后的图片应还原签名：%s", name, got)
		}
	}
}

// TestImageSignatureImages OpenAI Images 接口（图片生成与编辑，含在本机转换过格式的）输出的图片同样登记：客户端把它放进聊天历史接着改时还原签名，写一行 INFO；
// 旧图片模型照旧没有签名、没有说明
func TestImageSignatureImages(t *testing.T) {
	picture := convertTestPNG(t, 8)
	service := &imageEventsService{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "这是图片", ThoughtSignature: "sig-text"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: picture}, ThoughtSignature: "sig-one"},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = imageOptionsModels()
	for _, test := range []struct{ name, path, fields string }{
		{"图片生成", "/v1/images/generations", ``},
		{"图片生成，转换过格式", "/v1/images/generations", `,"output_format":"jpeg"`},
		{"图片编辑", "/v1/images/edits", `,"images":[{"image_url":"` + signatureTestDataURI("image/png", picture) + `"}]`},
	} {
		for _, model := range []string{imageOptionsNB3, imageOptionsOld} {
			handler := NewHandler(service, Config{APIKey: "sk-test"})
			recorder := postJSON(t, handler, test.path, `{"model":"`+model+`","prompt":"画"`+test.fields+`}`, nil)
			var response struct {
				Data []struct {
					URL string `json:"url"`
				} `json:"data"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || recorder.Code != http.StatusOK || len(response.Data) != 1 {
				t.Fatalf("%s（%s）：%d %s", test.name, model, recorder.Code, recorder.Body.String())
			}
			postJSON(t, handler, "/v1/chat/completions", `{"model":"`+model+`","messages":[{"role":"user","content":"画"},{"role":"assistant","content":"![image](`+
				response.Data[0].URL+`)"},{"role":"user","content":"改成红色"}]}`, nil)
			got := signatureTestTurn(t, service.last.Contents)
			warn, info := signatureTestNotes(service.last)
			if model == imageOptionsOld {
				if strings.Contains(got, "+sig:") || len(warn)+len(info) != 0 {
					t.Errorf("%s：旧图片模型 %s，说明 %q %q", test.name, got, warn, info)
				}
				continue
			}
			if !strings.HasPrefix(got, "assistant[inline:image/") || !strings.HasSuffix(got, "+sig:sig-one]") || len(warn) != 0 ||
				!slices.Equal(info, []string{imageSignatureRestoredNote + " | 还原的图片=1"}) {
				t.Errorf("%s：接着改时应还原签名：%s，说明 %q %q", test.name, got, warn, info)
			}
		}
	}
}

// TestImageSignatureEndsWithImage 对话以模型的图片结尾（官方放大上一轮图片的写法）时同样还原这张图片的签名，写一行 INFO
func TestImageSignatureEndsWithImage(t *testing.T) {
	service := &imageEventsService{events: signatureTestEvents()}
	service.models = imageOptionsModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	path := "/v1beta/models/" + imageOptionsNB3 + ":generateContent"
	postJSON(t, handler, path, `{"contents":[{"role":"user","parts":[{"text":"画"}]}]}`, nil)
	for _, config := range []string{``, `,"generationConfig":{"imageConfig":{"task":"UPSCALE","imageSize":"4K"}}`} {
		service.last = nil
		recorder := postJSON(t, handler, path, `{"contents":[{"role":"user","parts":[{"text":"画"}]},{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"`+
			base64.StdEncoding.EncodeToString(signatureTestImages[0])+`"}}]}]`+config+`}`, nil)
		if recorder.Code != http.StatusOK || service.last == nil {
			t.Fatalf("%s：%d %s", config, recorder.Code, recorder.Body.String())
		}
		if got, want := describeContents(service.last.Contents[1:2]), "assistant[inline:image/png:"+mediaHash(signatureTestImages[0])+"+sig:sig-one]"; got != want {
			t.Errorf("%s：%s，期望 %s", config, got, want)
		}
		if warn, info := signatureTestNotes(service.last); len(warn) != 0 || !slices.Equal(info, []string{imageSignatureRestoredNote + " | 还原的图片=1"}) {
			t.Errorf("%s：说明 %q %q", config, warn, info)
		}
	}
}

// TestImageSignatureSVG 分层 SVG：Chat、Gemini 原生与 Responses 入口把历史里的 SVG 改成源码文字，签名还原到这段文字上（与客户端自己带回签名时相同），PNG 预览
// 照常；另外几个入口的 SVG 照旧（Messages 留在文字里，Interactions 为 text/plain 内联，后者按内容认得出）
func TestImageSignatureSVG(t *testing.T) {
	service := &imageEventsService{events: []aistudio.Event{
		{Kind: aistudio.EventText, Text: "分好层了", ThoughtSignature: "sig-text"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/svg+xml", Data: []byte(svgHistorySample)}, ThoughtSignature: "sig-svg"},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: modelMediaPNG}, ThoughtSignature: "sig-png"},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = imageOptionsModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	png := "inline:image/png:" + mediaHash(modelMediaPNG) + "+sig:sig-png"
	fence := "assistant[text:分好层了+sig:sig-text|" + svgFence(svgHistorySample) + "+sig:sig-svg|" + png + "]"
	for _, entry := range signatureTestEntries() {
		want, note := fence, " | 还原的图片=2 | 还原的图片前文字=1"
		switch {
		case strings.HasPrefix(entry.name, "Responses 放进"):
			continue
		case strings.HasPrefix(entry.name, "Messages"):
			want, note = "assistant[text:分好层了|text:![media]("+signatureTestDataURI("image/svg+xml", []byte(svgHistorySample))+")|"+png+"]", " | 还原的图片=1"
		case strings.HasPrefix(entry.name, "Interactions"):
			want = "assistant[text:分好层了+sig:sig-text|inline:text/plain:" + mediaHash([]byte(svgHistorySample)) + "+sig:sig-svg|" + png + "]"
		}
		request := signatureTestSecondTurn(t, handler, service, entry, imageOptionsNB3)
		if got := signatureTestTurn(t, request.Contents); got != want {
			t.Errorf("%s：\n%s\n期望\n%s", entry.name, got, want)
		}
		if warn, info := signatureTestNotes(request); len(warn) != 0 || !slices.Equal(info, []string{imageSignatureRestoredNote + note}) {
			t.Errorf("%s：说明 %q %q", entry.name, warn, info)
		}
	}
}

// TestImageSignatureMissing 还原不到时图片照原样发送（交给生成服务的历史与没有这个功能时相同：不加签名，也不写跳过校验值），只写一行 WARN，按原因分别
// 计数；写在说明里的只有个数。生成时上游就没有给签名的另算；已上传的图片文件没有内容可查，按没有登记算；客户端自己写的占位值照原样；SVG 改成的源码文字不算图片；
// 用户消息里的图片、没有图片的历史不写说明；countTokens 不还原、不写说明
func TestImageSignatureMissing(t *testing.T) {
	unknown := func(count int) string {
		return fmt.Sprintf(" | 没有登记的图片=%d（不是这个模型经本服务生成的、图片内容变了、服务重启过，或登记已淘汰）", count)
	}
	service := &imageEventsService{events: []aistudio.Event{
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/jpeg", Data: modelMediaJPEG}},
		{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/bmp", Data: modelMediaBMP}, ThoughtSignature: "sig-bmp"},
		{Kind: aistudio.EventFinish, FinishReason: "stop"},
	}}
	service.models = imageOptionsModels()
	handler := NewHandler(service, Config{APIKey: "sk-test"})
	path := "/v1beta/models/" + imageOptionsNB3 + ":generateContent"
	// 先生成一次：JPEG 没有签名，BMP 有
	postJSON(t, handler, path, `{"contents":[{"role":"user","parts":[{"text":"画"}]}]}`, nil)

	inline := func(mimeType string, data []byte) string {
		return `{"inlineData":{"mimeType":"` + mimeType + `","data":"` + base64.StdEncoding.EncodeToString(data) + `"}}`
	}
	png, jpeg, bmp := inline("image/png", modelMediaPNG), inline("image/jpeg", modelMediaJPEG), inline("image/bmp", modelMediaBMP)
	hash := func(mimeType string, data []byte) string { return "inline:" + mimeType + ":" + mediaHash(data) }
	for _, test := range []struct {
		name, role, parts string
		want              string
		note              string // 空为没有说明
	}{
		{"没有登记", "model", png, hash("image/png", modelMediaPNG), unknown(1)},
		{"上游没有给签名", "model", jpeg, hash("image/jpeg", modelMediaJPEG), " | 生成时上游没有给签名的图片=1"},
		{"三种都有", "model", png + "," + jpeg + "," + bmp + "," + inline("image/tiff", modelMediaTIFF),
			hash("image/png", modelMediaPNG) + "|" + hash("image/jpeg", modelMediaJPEG) + "|" + hash("image/bmp", modelMediaBMP) + "+sig:sig-bmp|" +
				hash("image/tiff", modelMediaTIFF), unknown(2) + " | 生成时上游没有给签名的图片=1 | 还原的图片=1"},
		{"已上传的文件", "model", `{"fileData":{"mimeType":"image/png","fileUri":"files/1"}},{"fileData":{"mimeType":"application/pdf","fileUri":"files/2"}}`,
			"file:files/1|file:files/2", unknown(1)},
		{"客户端写的占位值", "model", strings.TrimSuffix(png, "}") + `,"thoughtSignature":"` + skipThoughtSignature + `"}`,
			hash("image/png", modelMediaPNG) + "+sig:" + skipThoughtSignature, unknown(1)},
		{"没有登记的 SVG 源码文字", "model", inline("image/svg+xml", []byte(svgHistorySample)), svgFence(svgHistorySample), ""},
		{"用户消息", "user", png, hash("image/png", modelMediaPNG), ""},
		{"没有图片", "model", `{"text":"好"}`, "text:好", ""},
		{"客户端带回签名", "model", strings.TrimSuffix(png, "}") + `,"thoughtSignature":"mine"}`, hash("image/png", modelMediaPNG) + "+sig:mine", ""},
	} {
		body := `{"contents":[{"role":"user","parts":[{"text":"画"}]},{"role":"` + test.role + `","parts":[` + test.parts + `]},{"role":"user","parts":[{"text":"改"}]}]}`
		service.last = nil
		if recorder := postJSON(t, handler, path, body, nil); recorder.Code != http.StatusOK {
			t.Fatalf("%s：%d %s", test.name, recorder.Code, recorder.Body.String())
		}
		if got := describeContents(service.last.Contents[1:2]); got != "assistant["+test.want+"]" && got != "user["+test.want+"]" {
			t.Errorf("%s：%s，期望 %s", test.name, got, test.want)
		}
		var want []string
		if test.note != "" {
			want = []string{imageSignatureMissingNote + test.note}
		}
		if warn, info := signatureTestNotes(service.last); !slices.Equal(warn, want) || len(info) != 0 {
			t.Errorf("%s：说明 %q %q\n期望 %q", test.name, warn, info, want)
		}
	}

	counter := &mediaFilterService{}
	counter.models = imageOptionsModels()
	s := &server{service: counter, thoughtSignatures: newThoughtSignatureStore(), imageSignatures: newImageSignatureStore()}
	s.imageSignatures.Remember(imageSignature{signature: "sig-png"}, imageSignatureKey{s.imageSignatureScope(context.Background(), imageOptionsNB3), sha256.Sum256(modelMediaPNG)})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1beta/models/{action}", s.handleGeminiAction)
	postJSON(t, mux, "/v1beta/models/"+imageOptionsNB3+":countTokens", `{"contents":[{"role":"model","parts":[`+png+`]},{"role":"user","parts":[{"text":"改"}]}]}`, nil)
	if counter.counted == nil || strings.Contains(describeContents(counter.counted.Contents), "+sig:") {
		t.Fatalf("countTokens 不还原签名：%+v", counter.counted)
	}
}

// TestImageSignatureScope 作用域：换一个 NB3 范围的模型、换号池、换 API key 都不还原；同一模型的不同写法（目录别名、图片后缀、models/ 前缀）是同一个
// 作用域；不在 NB3 范围、查不到的模型与目录取不到时没有作用域（不登记、事件流原样返回同一个 channel）
func TestImageSignatureScope(t *testing.T) {
	models := imageOptionsModels()
	models[0].CapabilityOptions = map[string][]string{"aliases": {"golden-painter-latest"}}
	key := "sk-test"
	s := &server{service: modelListService{models: models}, config: Config{APIKeyFunc: func() string { return key }}, imageSignatures: newImageSignatureStore()}
	ctx := context.Background()
	scope := s.imageSignatureScope(ctx, imageOptionsNB3)
	if scope == "" {
		t.Fatal("NB3 应有作用域")
	}
	for _, name := range []string{"models/" + imageOptionsNB3, "golden-painter-latest", imageOptionsNB3 + "-4k-16x9"} {
		if got := s.imageSignatureScope(ctx, name); got != scope {
			t.Errorf("%s 的作用域 %q，期望与 %s 相同", name, got, imageOptionsNB3)
		}
	}
	other := s.imageSignatureScope(ctx, imageOptionsNB3Size)
	pool := s.imageSignatureScope(aistudio.ContextWithPoolScope(ctx, aistudio.PoolScopeUltra), imageOptionsNB3)
	key = "sk-other"
	changed := s.imageSignatureScope(ctx, imageOptionsNB3)
	for name, got := range map[string]string{"另一个模型": other, "另一个号池": pool, "另一把 API key": changed} {
		if got == "" || got == scope {
			t.Errorf("%s 的作用域 %q，不应与原来的相同", name, got)
		}
	}
	for _, name := range []string{imageOptionsOld, imageOptionsText, "golden-missing"} {
		if got := s.imageSignatureScope(ctx, name); got != "" {
			t.Errorf("%s 不在 NB3 范围，作用域应为空：%q", name, got)
		}
	}
	broken := &server{service: &imageOptionsCatalogService{err: context.DeadlineExceeded}}
	if got := broken.imageSignatureScope(ctx, imageOptionsNB3); got != "" {
		t.Errorf("目录取不到时作用域应为空：%q", got)
	}
	events := make(<-chan aistudio.Event)
	if s.rememberImageSignatures(ctx, events, "") != events {
		t.Error("没有作用域时应原样返回同一个 channel")
	}
}

// TestImageSignatureFilterCancelled 客户端断开后不再转发，继续读完上游，让生产方正常结束
func TestImageSignatureFilterCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := &server{imageSignatures: newImageSignatureStore()}
		source := make(chan aistudio.Event)
		finished := false
		go func() {
			defer close(source)
			for range 100 {
				source <- aistudio.Event{Kind: aistudio.EventText, Text: "x"}
			}
			finished = true
		}()
		out := s.rememberImageSignatures(ctx, source, "a")
		<-out
		synctest.Wait()
		cancel()
		synctest.Wait()
		if !finished {
			t.Fatal("断开后应读完上游")
		}
		for range out {
		}
	})
}

// TestImageSignatureFilterPanic 登记时 panic（这里没有存储）不让进程退出：客户端收到一个错误事件，流照常关闭，上游读完
func TestImageSignatureFilterPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := make(chan aistudio.Event, 3)
		source <- aistudio.Event{Kind: aistudio.EventText, Text: "x"}
		source <- aistudio.Event{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: modelMediaPNG}}
		source <- aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
		close(source)
		var kinds []aistudio.EventKind
		for event := range (&server{}).rememberImageSignatures(context.Background(), source, "a") {
			kinds = append(kinds, event.Kind)
		}
		synctest.Wait()
		if !slices.Equal(kinds, []aistudio.EventKind{aistudio.EventText, aistudio.EventError}) || len(source) != 0 {
			t.Fatalf("事件 %v，上游剩 %d 个", kinds, len(source))
		}
	})
}

// TestInteractionImageSignatureSteps NB3 的 Interactions 回复（流式与非流式步骤相同）：图片与第一张图片之前的文字携带的签名各在它们之前作为 thought
// 步骤输出，思考摘要并进同一步；上游给几片文字重复同一个签名时只输出一次，文字中途才到的签名排到这段文字之后；图片之后的文字携带的签名不输出。
// 客户端把步骤原样带回时签名挂回原来的内容（新的服务进程，没有登记可用），不写说明。旧图片模型、文本模型与 Omni 的步骤不变
func TestInteractionImageSignatureSteps(t *testing.T) {
	image := func(index int, signature string) aistudio.Event {
		return aistudio.Event{Kind: aistudio.EventMedia, ThoughtSignature: signature,
			Media: &aistudio.Media{MIME: []string{"image/png", "image/jpeg"}[index], Data: signatureTestImages[index]}}
	}
	text := func(value string, signature string) aistudio.Event {
		return aistudio.Event{Kind: aistudio.EventText, Text: value, ThoughtSignature: signature}
	}
	finish := aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"}
	one, two := "inline:image/png:"+mediaHash(signatureTestImages[0]), "inline:image/jpeg:"+mediaHash(signatureTestImages[1])
	omni := aistudio.Model{ID: "golden-omni", Methods: []string{"generateContent"}, Capabilities: map[string]bool{"chat_model": true, "interactions_api": true}}
	for _, test := range []struct {
		name   string
		events []aistudio.Event
		steps  string // NB3 的步骤：thought:签名、model_output:内容
		plain  string // 其他模型的步骤
		turn   string // 带回后的模型消息
	}{
		{"两张图片", signatureTestEvents(),
			"thought:sig-text,output:这是图片,thought:sig-one,output:image/png 第二张,thought:sig-two,output:image/jpeg",
			"thought:,output:这是图片 image/png 第二张 image/jpeg",
			"assistant[text:这是图片+sig:sig-text|" + one + "+sig:sig-one|text:第二张|" + two + "+sig:sig-two]"},
		{"只有图片", []aistudio.Event{image(0, "sig-one"), finish}, "thought:sig-one,output:image/png", "output:image/png", "assistant[" + one + "+sig:sig-one]"},
		{"连着两张图片", []aistudio.Event{image(0, "sig-one"), image(1, "sig-two"), finish},
			"thought:sig-one,output:image/png,thought:sig-two,output:image/jpeg", "output:image/png image/jpeg",
			"assistant[" + one + "+sig:sig-one|" + two + "+sig:sig-two]"},
		{"重复的签名", []aistudio.Event{text("这是", "sig-text"), text("图", "sig-text"), text("片", ""), text("。", "sig-text"), image(0, "sig-one"), finish},
			"thought:sig-text,output:这是图片。,thought:sig-one,output:image/png", "output:这是图片。 image/png",
			"assistant[text:这是图片。+sig:sig-text|" + one + "+sig:sig-one]"},
		{"文字中途才到的签名", []aistudio.Event{text("这是", ""), text("图片", "sig-text"), image(0, "sig-one"), finish},
			"output:这是图片,thought:sig-text,thought:sig-one,output:image/png", "output:这是图片 image/png",
			"assistant[text:这是图片|+sig:sig-text|" + one + "+sig:sig-one]"},
		{"图片之后带签名的文字", []aistudio.Event{image(0, "sig-one"), text("好了", "sig-late"), finish},
			"thought:sig-one,output:image/png 好了", "output:image/png 好了", "assistant[" + one + "+sig:sig-one|text:好了]"},
		{"没有签名", []aistudio.Event{text("这是图片", ""), image(0, ""), finish}, "output:这是图片 image/png", "output:这是图片 image/png",
			"assistant[text:这是图片|" + one + "]"},
	} {
		for _, stream := range []bool{false, true} {
			request := func(model string, history string) string {
				return `{"model":"` + model + `","store":false,"stream":` + fmt.Sprint(stream) + `,"input":[{"type":"user_input","content":[{"type":"text","text":"画"}]}` +
					history + `,{"type":"user_input","content":[{"type":"text","text":"改"}]}]}`
			}
			steps := func(model string) (string, string) {
				service := &imageEventsService{events: test.events}
				service.models = append(imageOptionsModels(), omni)
				recorder := postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), "/v1beta/interactions", request(model, ""), nil)
				var raw []any
				if stream {
					raw = signatureTestSteps(t, recorder.Body.String())
				} else {
					raw, _ = decodeInteraction(t, recorder)["steps"].([]any)
				}
				return signatureTestStepShape(raw), strings.TrimPrefix(mustJSONText(t, raw), "[")
			}
			shape, raw := steps(imageOptionsNB3)
			if shape != test.steps {
				t.Errorf("%s 流式=%v：NB3 的步骤\n%s\n期望\n%s", test.name, stream, shape, test.steps)
			}
			for _, model := range []string{imageOptionsOld, imageOptionsText, omni.ID} {
				if got, _ := steps(model); got != test.plain {
					t.Errorf("%s 流式=%v：%s 的步骤应不变\n%s\n期望\n%s", test.name, stream, model, got, test.plain)
				}
			}
			// 原样带回，用新的服务进程（没有登记）
			service := &imageEventsService{events: test.events}
			service.models = imageOptionsModels()
			postJSON(t, NewHandler(service, Config{APIKey: "sk-test"}), "/v1beta/interactions", request(imageOptionsNB3, ","+strings.TrimSuffix(raw, "]")), nil)
			if service.last == nil {
				t.Fatalf("%s：第二轮没有发出", test.name)
			}
			if got := describeContents(service.last.Contents[1:2]); got != test.turn {
				t.Errorf("%s 流式=%v：带回后的模型消息\n%s\n期望\n%s", test.name, stream, got, test.turn)
			}
			if warn, info := signatureTestNotes(service.last); test.name != "没有签名" && len(warn)+len(info) != 0 {
				t.Errorf("%s：都带回了签名，不应写说明：%q %q", test.name, warn, info)
			}
		}
	}
}

// signatureTestStepShape 把 Interactions 的步骤写成便于比较的文本
func signatureTestStepShape(steps []any) string {
	var shapes []string
	for _, raw := range steps {
		step := raw.(map[string]any)
		if step["type"] == "thought" {
			signature, _ := step["signature"].(string)
			shapes = append(shapes, "thought:"+signature)
			continue
		}
		var contents []string
		content, _ := step["content"].([]any)
		for _, item := range content {
			value := item.(map[string]any)
			if value["type"] == "text" {
				contents = append(contents, value["text"].(string))
			} else {
				contents = append(contents, value["mime_type"].(string))
			}
		}
		shapes = append(shapes, "output:"+strings.Join(contents, " "))
	}
	return strings.Join(shapes, ",")
}

// TestImageSignatureNoteDocumented docs/logging.md 登记了这两行说明与各项原因，示例与代码写出的一致；说明不含 new-api 的自动禁用关键词
func TestImageSignatureNoteDocumented(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "logging.md"))
	if err != nil {
		t.Fatal(err)
	}
	document := strings.ReplaceAll(string(data), `\|`, "|")
	for level, result := range map[string]imageSignatureRestore{"WARN": {images: 1, unknown: 1, unsigned: 1, edited: 1}, "INFO": {images: 2, texts: 1}} {
		note, complete := imageSignatureNote(result)
		if complete != (level == "INFO") {
			t.Fatalf("%+v：complete=%v", result, complete)
		}
		assertNoRelayKeywords(t, level, note)
		if line := level + "  service  " + note + "\n"; !strings.Contains(document, line) {
			t.Errorf("docs/logging.md 没有 %q", line)
		}
	}
	for _, note := range []string{imageSignatureMissingNote, imageSignatureRestoredNote} {
		if !strings.Contains(document, "| `"+note) {
			t.Errorf("docs/logging.md 的说明表没有 %q", note)
		}
	}
}
