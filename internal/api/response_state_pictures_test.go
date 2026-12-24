package api

import (
	"bytes"
	"encoding/base64"
	"encoding/gob"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 客户端每一轮都把之前的图片放回 input 时的续接状态（response_state_pictures.go）：内存里各节点共用一份，状态库里每张图片一行，节点照样能写进状态库

// replayTestServer 返回可以直接查看续接状态的处理器；persist 为状态库
func replayTestServer(service *imageEventsService, persist ResponseStatePersister) (*server, http.Handler) {
	s := &server{service: service, responseStates: newResponseStateStore(), thoughtSignatures: newThoughtSignatureStore(), imageSignatures: newImageSignatureStore()}
	s.responseStates.restore(persist)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/responses", s.handleResponses)
	return s, mux
}

// replayTestPicture 返回第 index 张测试图片：文件头认得出的 PNG，补到 size 字节
func replayTestPicture(index int, size int) []byte {
	data := make([]byte, size)
	copy(data, fmt.Sprintf("\x89PNG\r\n\x1a\n%06d", index))
	return data
}

// replayTestBlobs 返回各节点里不同的图片份数（按指针）
func replayTestBlobs(store *responseStateStore) int {
	blobs := make(map[*aistudio.Blob]bool)
	for _, state := range store.states {
		for _, content := range state.Contents {
			for _, part := range content.Parts {
				if part.InlineData != nil {
					blobs[part.InlineData] = true
				}
			}
		}
	}
	return len(blobs)
}

// pictureRows 返回状态库里放回图片的行数
func (persister *memoryStatePersister) pictureRows() int {
	persister.mu.Lock()
	defer persister.mu.Unlock()
	count := 0
	for _, id := range persister.ids {
		if strings.HasPrefix(id, picturePersistPrefix) {
			count++
		}
	}
	return count
}

// TestReplayedPicturesShared 每一轮把之前的全部输出放回 input（带内容、只有 id、item_reference，NB3 与旧图片模型，要求了格式转换的），默认 store：每张图片在
// 内存里只有一份（转换过格式的另有客户端带回的那一份），状态库里的副本同样不随轮数的平方增长；重启后每一轮都能续接，内容与重启前相同，各轮的图片也都能按 id
// 取到。单张 1 MiB 时，原先第 4 轮起的节点超过 4 MiB、不能落盘
func TestReplayedPicturesShared(t *testing.T) {
	const turns = 6
	for _, test := range []struct {
		name, model, fields string
		size                int // 0 为能解码的小图
		item                func(item map[string]any) map[string]any
		copies              int // 每张图片在内存里的份数
	}{
		{"带内容", imageOptionsNB3, ``, 1 << 20, func(item map[string]any) map[string]any { return item }, 1},
		{"旧图片模型", imageOptionsOld, ``, 1 << 20, func(item map[string]any) map[string]any { return item }, 1},
		{"只有 id", imageOptionsNB3, ``, 1 << 20, func(item map[string]any) map[string]any {
			return map[string]any{"type": "image_generation_call", "id": item["id"]}
		}, 1},
		{"item_reference", imageOptionsNB3, ``, 1 << 20, func(item map[string]any) map[string]any {
			return map[string]any{"type": "item_reference", "id": item["id"]}
		}, 1},
		{"转换过格式", imageOptionsNB3, `,"tools":[{"type":"image_generation","output_format":"jpeg"}]`, 0, func(item map[string]any) map[string]any { return item }, 2},
	} {
		service := &imageEventsService{}
		service.models = openAIImagesModels()
		persister := newMemoryStatePersister()
		s, handler := replayTestServer(service, persister)
		history := `{"role":"user","content":"turn 0"}`
		var replies []responsesImageReply
		for turn := range turns {
			data := replayTestPicture(turn, test.size)
			if test.size == 0 {
				data = convertTestPNG(t, 8+turn)
			}
			service.events = []aistudio.Event{
				{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: data}, ThoughtSignature: fmt.Sprint("sig-", turn)},
				{Kind: aistudio.EventFinish, FinishReason: "stop"},
			}
			reply := responsesImagePost(t, handler, `{"model":"`+test.model+`","input":[`+history+`]`+test.fields+`}`)
			if got := strings.Count(describeContents(service.last.Contents), "inline:image/"); got != turn {
				t.Fatalf("%s 第 %d 轮：发出 %d 张图片", test.name, turn+1, got)
			}
			replies = append(replies, reply)
			history += "," + mustJSONText(t, test.item(reply.Output[0])) + fmt.Sprintf(`,{"role":"user","content":"turn %d"}`, turn+1)
		}
		// 最后一轮的输出还没有放回过
		if got, want := replayTestBlobs(s.responseStates), turns+(test.copies-1)*(turns-1); got != want || len(s.responseStates.pictures) != turns-1 {
			t.Errorf("%s：各节点一共 %d 份图片、共用 %d 张，期望 %d 份、%d 张", test.name, got, len(s.responseStates.pictures), want, turns-1)
		}
		// 每个节点、每张图片都只写一次
		if rows := persister.pictureRows(); rows != turns-1 || len(persister.ids) != turns+rows || len(persister.written) != len(persister.ids) ||
			persister.countLogs("不写入状态库") != 0 {
			t.Fatalf("%s：状态库 %d 行，其中图片 %d 行，日志 %q", test.name, len(persister.ids), rows, persister.logs)
		}
		// 每张图片在它自己的节点里一份、放回后另有一份；其余只是引用
		total := 0
		for _, data := range persister.data {
			total += len(data)
		}
		if limit := 2*turns*test.size + turns*turns*256; test.size > 0 && total > limit {
			t.Errorf("%s：状态库一共 %d 字节，超过 %d", test.name, total, limit)
		}

		restarted, again := replayTestServer(service, persister)
		if got, want := replayTestBlobs(restarted.responseStates), replayTestBlobs(s.responseStates); got != want {
			t.Errorf("%s：重启后各节点一共 %d 份图片，期望与重启前相同的 %d 份", test.name, got, want)
		}
		for turn, reply := range replies {
			before, _, _ := s.responseStates.Load(reply.ID)
			if after, _, ok := restarted.responseStates.Load(reply.ID); !ok || !reflect.DeepEqual(after, before) {
				t.Fatalf("%s：重启后第 %d 轮的节点 ok=%v\n%s\n期望\n%s", test.name, turn+1, ok, describeContents(after), describeContents(before))
			}
			responsesImagePost(t, again, `{"model":"`+test.model+`","store":false,"input":"more","previous_response_id":"`+reply.ID+`"}`)
			if part, ok := restarted.responseStates.outputImage("ig_" + reply.ID + "_0"); !ok || part.ThoughtSignature != fmt.Sprint("sig-", turn) {
				t.Errorf("%s：重启后按 id 取不到第 %d 轮的图片", test.name, turn+1)
			}
		}
	}
}

// replayTestState 返回放回了 pictures 各张图片、输出 output 的节点：图片各是一条模型消息，之后是这次的要求与回复
func replayTestState(parent string, output string, pictures ...aistudio.Part) responseState {
	state := responseState{ParentID: parent}
	for index, picture := range pictures {
		state.Contents = append(state.Contents, aistudio.Content{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{picture}})
		state.Replayed = append(state.Replayed, replayedPicture{Content: index})
	}
	state.Contents = append(append(state.Contents, smallContents("ask "+output)...),
		aistudio.Content{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{{Text: output}}})
	return state
}

// replayTestPart 返回一张图片的 part，每次都是新的一份
func replayTestPart(index int, size int, signature string) aistudio.Part {
	return aistudio.Part{InlineData: &aistudio.Blob{MIME: "image/png", Data: replayTestPicture(index, size)}, ThoughtSignature: signature}
}

// expectReplayStates 核对重启后读回的各节点与内存里相同、共用的图片与引用次数相同
func expectReplayStates(t *testing.T, name string, store *responseStateStore, persister *memoryStatePersister) {
	t.Helper()
	restored := newResponseStateStore()
	restored.restore(persister)
	if len(restored.states) != len(store.states) || len(restored.pictures) != len(store.pictures) || persister.pictureRows() != len(store.pictures) {
		t.Fatalf("%s：重启后 %d 个节点、%d 张图片（%d 行），期望 %d 个、%d 张", name, len(restored.states), len(restored.pictures), persister.pictureRows(),
			len(store.states), len(store.pictures))
	}
	for id := range store.states {
		before, _, _ := store.Load(id)
		if after, _, ok := restored.Load(id); !ok || !reflect.DeepEqual(after, before) {
			t.Fatalf("%s：重启后 %s ok=%v\n%s\n期望\n%s", name, id, ok, describeContents(after), describeContents(before))
		}
		if !reflect.DeepEqual(restored.states[id].Replayed, store.states[id].Replayed) {
			t.Fatalf("%s：重启后 %s 引用的图片 %+v，期望 %+v", name, id, restored.states[id].Replayed, store.states[id].Replayed)
		}
	}
	for key, picture := range store.pictures {
		if restored.pictures[key].nodes != picture.nodes {
			t.Fatalf("%s：重启后引用次数 %d，期望 %d", name, restored.pictures[key].nodes, picture.nodes)
		}
	}
}

// TestReplayedPicturesEviction 淘汰节点时图片只减引用：别的节点还引用时留着，最早引用它的节点淘汰之后照样能用；续接起点淘汰时它放回的图片并入各子节点，
// 下标随之后移；最后一个引用它的节点淘汰时从内存与状态库里一起放掉。类型、内容或签名不同的不共用。每一步重启后都与内存相同
func TestReplayedPicturesEviction(t *testing.T) {
	persister := newMemoryStatePersister()
	store := newResponseStateStore()
	store.restore(persister)
	one := func() aistudio.Part { return replayTestPart(1, 3<<20, "sig-one") }
	two := func() aistudio.Part { return replayTestPart(2, 3<<20, "sig-two") }
	unsigned := replayTestPart(1, 3<<20, "")
	jpeg := replayTestPart(1, 3<<20, "sig-one")
	jpeg.InlineData.MIME = "image/jpeg"

	store.Store("resp_a", replayTestState("", "a", one()))
	store.Store("resp_b", replayTestState("", "b", one(), two()))
	store.Store("resp_c", replayTestState("resp_b", "c", two()))
	store.Store("resp_d", replayTestState("resp_b", "d"))
	store.Store("resp_e", replayTestState("", "e", unsigned, jpeg))
	if len(store.pictures) != 4 || replayTestBlobs(store) != 4 {
		t.Fatalf("共用 %d 张、%d 份", len(store.pictures), replayTestBlobs(store))
	}
	expectReplayStates(t, "淘汰之前", store, persister)

	nodes := func(part aistudio.Part) int {
		if picture := store.pictures[newPictureKey(part)]; picture != nil {
			return picture.nodes
		}
		return 0
	}
	fill := 0
	evict := func(upTo int) {
		for ; len(store.order) < responseStateCapacity || fill < upTo; fill++ {
			store.Store(fmt.Sprintf("resp_fill_%03d", fill), responseState{Contents: smallContents("fill")})
		}
	}
	evict(responseStateCapacity - 5 + 1)
	if _, _, ok := store.Load("resp_a"); ok || nodes(one()) != 1 || nodes(two()) != 2 {
		t.Fatalf("淘汰 resp_a 之后：%v，引用 %d %d", ok, nodes(one()), nodes(two()))
	}
	expectReplayStates(t, "淘汰最早引用的节点", store, persister)

	evict(responseStateCapacity - 5 + 2)
	if nodes(one()) != 2 || nodes(two()) != 3 || !reflect.DeepEqual(store.states["resp_c"].Replayed,
		[]replayedPicture{{0, newPictureKey(one())}, {1, newPictureKey(two())}, {4, newPictureKey(two())}}) {
		t.Fatalf("淘汰续接起点 resp_b 之后：引用 %d %d，resp_c %+v", nodes(one()), nodes(two()), store.states["resp_c"].Replayed)
	}
	if persister.countLogs("不写入状态库") != 0 {
		t.Fatalf("图片不算进节点的大小：%q", persister.logs)
	}
	expectReplayStates(t, "淘汰续接起点", store, persister)

	evict(responseStateCapacity - 5 + 4)
	if nodes(one())+nodes(two()) != 0 || len(store.pictures) != 2 || persister.pictureRows() != 2 {
		t.Fatalf("没有节点引用的图片应放掉：内存 %d 张，状态库 %d 行", len(store.pictures), persister.pictureRows())
	}
	evict(responseStateCapacity)
	if len(store.pictures) != 0 || persister.pictureRows() != 0 || len(persister.ids) != responseStateCapacity {
		t.Fatalf("都淘汰之后：内存 %d 张，状态库 %d 行图片、一共 %d 行", len(store.pictures), persister.pictureRows(), len(persister.ids))
	}
	// 放掉之后再放回同一张：重新写一行
	store.Store("resp_f", replayTestState("", "f", one()))
	if nodes(one()) != 1 || persister.pictureRows() != 1 {
		t.Fatalf("放掉之后再放回：引用 %d，%d 行", nodes(one()), persister.pictureRows())
	}
	expectReplayStates(t, "放掉之后再放回", store, persister)
}

// TestReplayedPicturesPersistLimits 节点能不能写进状态库只看它自己的内容：放回的图片单张超过 4 MiB（含签名）、或合计超过上限时，只有这一张不写，重启后从这个
// 节点续接时少这一张、其余照常，读回的日志写张数。节点自己超过 4 MiB、或续接起点不入库的，节点与它的图片都不写
func TestReplayedPicturesPersistLimits(t *testing.T) {
	large := replayTestPart(1, responseStatePersistLimit, "")
	signature := replayTestPart(2, 1<<20, strings.Repeat("s", 3<<20+1))
	small := replayTestPart(3, 1<<20, "sig-small")
	for _, test := range []struct {
		name  string
		limit int
		parts []aistudio.Part
		saved []aistudio.Part // 重启后还有的
	}{
		{"单张超过 4 MiB", responsePicturesPersistLimit, []aistudio.Part{large, small}, []aistudio.Part{small}},
		{"连同签名超过 4 MiB", responsePicturesPersistLimit, []aistudio.Part{small, signature}, []aistudio.Part{small}},
		{"合计超过上限", 3 << 20, []aistudio.Part{small, replayTestPart(4, 1<<20, ""), replayTestPart(5, 1<<20, "")}, []aistudio.Part{small, replayTestPart(4, 1<<20, "")}},
		{"都没有写", 0, []aistudio.Part{small}, nil},
	} {
		persister := newMemoryStatePersister()
		store := newResponseStateStore()
		store.pictureLimit = test.limit
		store.restore(persister)
		store.Store("resp_1", replayTestState("", "a", test.parts...))
		before, _, _ := store.Load("resp_1")
		if len(before) != len(test.parts)+2 || persister.countLogs("不写入状态库") != 0 || persister.pictureRows() != len(test.saved) {
			t.Fatalf("%s：内存 %d 条，状态库 %d 张，日志 %q", test.name, len(before), persister.pictureRows(), persister.logs)
		}
		restored := newResponseStateStore()
		restored.restore(persister)
		got, _, ok := restored.Load("resp_1")
		if want := replayTestState("", "a", test.saved...).Contents; !ok || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s：重启后 %v\n%s\n期望\n%s", test.name, ok, describeContents(got), describeContents(want))
		}
		// 少了的那几条消息去掉之后，其余图片的下标随之前移
		var pictures []replayedPicture
		for index, part := range test.saved {
			pictures = append(pictures, replayedPicture{index, newPictureKey(part)})
		}
		if replayed := restored.states["resp_1"].Replayed; !reflect.DeepEqual(replayed, pictures) {
			t.Fatalf("%s：重启后引用的图片 %+v，期望 %+v", test.name, replayed, pictures)
		}
		if persister.countLogs(fmt.Sprintf("| 节点=1 | 没有保存下来的放回图片=%d", len(test.parts)-len(test.saved))) != 1 {
			t.Fatalf("%s：日志 %q", test.name, persister.logs)
		}
	}

	persister := newMemoryStatePersister()
	store := newResponseStateStore()
	store.restore(persister)
	big := replayTestState("", "a", small)
	big.Contents = append(big.Contents, mediaContents(responseStatePersistLimit+1)...)
	store.Store("resp_big", big)
	store.Store("resp_child", replayTestState("resp_big", "b", small))
	if len(persister.ids) != 0 || persister.countLogs("不写入状态库") != 1 {
		t.Fatalf("节点自己超过上限时都不写：%v %q", persister.ids, persister.logs)
	}
	// 之后有能写的节点引用时照常写
	store.Store("resp_ok", replayTestState("", "c", small))
	if persister.pictureRows() != 1 || len(persister.ids) != 2 {
		t.Fatalf("状态库 %v", persister.ids)
	}
}

// TestReplayedPicturesRestore 读回时：图片那一行的写入被丢弃时节点还在、只少这一张；读不出、内容与 ID 对不上、没有节点引用的图片行从库里删除
func TestReplayedPicturesRestore(t *testing.T) {
	picture, other := replayTestPart(1, 64, "sig"), replayTestPart(2, 64, "")
	id, otherID := newPictureKey(picture).persistID(), newPictureKey(other).persistID()
	encode := func(part aistudio.Part) []byte {
		data, err := encodePicture(part)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for _, test := range []struct {
		name string
		row  []byte
		want string // 重启后的节点
		log  string
	}{
		{"都在", encode(picture), "assistant[inline:image/png:" + mediaHash(picture.InlineData.Data) + "+sig:sig] user[text:ask a] assistant[text:a]", "| 节点=1"},
		{"图片没有写进去", nil, "user[text:ask a] assistant[text:a]", "| 节点=1 | 没有保存下来的放回图片=1"},
		{"读不出", []byte("not a picture"), "user[text:ask a] assistant[text:a]", "| 节点=1 | 丢弃读不出的节点=1 | 丢弃续接起点已不在的节点=0 | 没有保存下来的放回图片=1"},
		{"内容对不上", encode(other), "user[text:ask a] assistant[text:a]", "| 节点=1 | 丢弃读不出的节点=1 | 丢弃续接起点已不在的节点=0 | 没有保存下来的放回图片=1"},
	} {
		dropping := &droppingStatePersister{memoryStatePersister: newMemoryStatePersister(), dropID: id}
		store := newResponseStateStore()
		store.restore(dropping)
		store.Store("resp_1", replayTestState("", "a", picture))
		if got := strings.Join(dropping.ids, ","); !dropping.dropped || got != "resp_1" {
			t.Fatalf("前提：只丢弃了图片那一行：%s", got)
		}
		if test.row != nil {
			dropping.memoryStatePersister.SaveResponseStates([]SavedResponseState{{ID: id, Data: test.row}}, nil)
		}
		dropping.memoryStatePersister.SaveResponseStates([]SavedResponseState{{ID: otherID, Data: encode(other)}}, nil)
		restored := newResponseStateStore()
		restored.restore(dropping.memoryStatePersister)
		contents, _, ok := restored.Load("resp_1")
		if got := describeContents(contents); !ok || got != test.want {
			t.Fatalf("%s：%v %s，期望 %s", test.name, ok, got, test.want)
		}
		if last := dropping.logs[len(dropping.logs)-1]; !strings.HasSuffix(last, test.log) {
			t.Fatalf("%s：日志 %q，期望以 %q 结尾", test.name, last, test.log)
		}
		want := []string{"resp_1"}
		if test.name == "都在" {
			want = append(want, id)
		}
		if !slices.Equal(dropping.ids, want) || len(restored.pictures) != len(want)-1 {
			t.Fatalf("%s：状态库 %v，期望 %v", test.name, dropping.ids, want)
		}
	}
}

// TestReplayedPicturesFormat 状态库的编码：没有放回图片的节点与旧版本互相读得懂；引用了放回图片的节点与图片本身用新的版本号，旧版本（只认 1）按读不出丢弃，
// 不会把缺了图片的节点发出去
func TestReplayedPicturesFormat(t *testing.T) {
	// legacy 为加入放回图片之前的节点结构
	type legacy struct {
		ParentID           string
		Contents           []aistudio.Content
		InlineInstructions []string
	}
	contents := []aistudio.Content{{Role: aistudio.RoleUser, Parts: []aistudio.Part{{Text: "hi"}, replayTestPart(1, 64, "")}}}
	persister := newMemoryStatePersister()
	store := newResponseStateStore()
	store.restore(persister)
	store.Store("resp_plain", responseState{ParentID: "", Contents: contents, InlineInstructions: []string{"be brief"}})
	store.Store("resp_replay", replayTestState("", "a", replayTestPart(1, 64, "")))
	var old legacy
	data := persister.data["resp_plain"]
	if err := gob.NewDecoder(bytes.NewReader(data[1:])).Decode(&old); err != nil || data[0] != 1 || !reflect.DeepEqual(old, legacy{"", contents, []string{"be brief"}}) {
		t.Fatalf("旧版本读新写的节点：版本 %d，%v %+v", data[0], err, old)
	}
	for _, id := range []string{"resp_replay", newPictureKey(replayTestPart(1, 64, "")).persistID()} {
		if version := persister.data[id][0]; version != 2 {
			t.Errorf("%s 的版本 %d", id, version)
		}
	}
	// 并入过带图片的回复的节点同样用旧的版本号：旧版本照常续接，只是认不出已经并入的图片
	merged, err := encodeResponseState(responseState{Contents: contents, InlineInstructions: []string{"be brief"}, Merged: []mergedOutput{{"resp_0", 0}}})
	if err != nil {
		t.Fatal(err)
	}
	old = legacy{}
	if err := gob.NewDecoder(bytes.NewReader(merged[1:])).Decode(&old); err != nil || merged[0] != 1 || !reflect.DeepEqual(old, legacy{"", contents, []string{"be brief"}}) {
		t.Fatalf("旧版本读并入过回复的节点：版本 %d，%v %+v", merged[0], err, old)
	}
	var buffer bytes.Buffer
	buffer.WriteByte(1)
	if err := gob.NewEncoder(&buffer).Encode(old); err != nil {
		t.Fatal(err)
	}
	state, err := decodeResponseState(buffer.Bytes())
	if err != nil || !reflect.DeepEqual(state, responseState{Contents: contents, InlineInstructions: []string{"be brief"}}) {
		t.Fatalf("读旧版本写的节点：%v %+v", err, state)
	}
}

// TestMergedOutputs 带图片的回复并入接着它的节点之后，按图片输出项的 id 仍取得到，直到最后一个接着它的节点也淘汰：起点自己的、它已经并入的与子节点原有的，下标
// 随合并后移；没有图片的回复不记。每一步重启后相同，有放回的图片没有保存下来时下标随之前移
func TestMergedOutputs(t *testing.T) {
	persister := newMemoryStatePersister()
	store := newResponseStateStore()
	store.restore(persister)
	// lost 太大、不写进状态库，重启后少这一条
	lost := replayTestPart(9, responseStatePersistLimit, "")
	text := aistudio.Part{Text: "ok"}
	add := func(id string, parent string, replayed []aistudio.Part, output ...aistudio.Part) {
		state := replayTestState(parent, id, replayed...)
		state.Contents[len(state.Contents)-1].Parts = append([]aistudio.Part{text}, output...)
		store.Store(id, state)
	}
	pictures := make(map[string]aistudio.Part)
	for index, id := range []string{"ig_resp_a_0", "ig_resp_a_1", "ig_resp_b_0", "ig_resp_d_0", "ig_resp_e_0"} {
		pictures[id] = replayTestPart(index+1, 64, id)
	}
	add("resp_a", "", []aistudio.Part{lost}, pictures["ig_resp_a_0"], text, pictures["ig_resp_a_1"])
	add("resp_b", "resp_a", []aistudio.Part{replayTestPart(8, 64, ""), lost}, pictures["ig_resp_b_0"])
	add("resp_c", "resp_b", []aistudio.Part{lost})
	add("resp_d", "resp_b", nil, pictures["ig_resp_d_0"])
	add("resp_e", "resp_c", []aistudio.Part{lost, lost}, pictures["ig_resp_e_0"])
	add("resp_f", "", nil)
	expect := func(name string, chains map[string]string) {
		t.Helper()
		restored := newResponseStateStore()
		restored.restore(persister)
		for where, store := range map[string]*responseStateStore{"": store, "，重启后": restored} {
			saved := make(map[string]bool)
			for node, letters := range chains {
				for id, picture := range pictures {
					want := strings.Contains(letters, id[len("ig_resp_"):len("ig_resp_")+1])
					saved[id] = saved[id] || want
					if part, ok := store.chainImage(node, id); ok != want || ok && !reflect.DeepEqual(part, picture) {
						t.Errorf("%s%s：从 %s 起的续接链里 %s = %v %q，期望 %v", name, where, node, id, ok, part.ThoughtSignature, want)
					}
				}
				for _, id := range []string{"ig_resp_a_2", "ig_resp_a_-1", "ig_resp_c_0", "ig_resp_f_0", "resp_a_0"} {
					if _, ok := store.chainImage(node, id); ok {
						t.Errorf("%s%s：从 %s 起不应找到 %s", name, where, node, id)
					}
				}
			}
			for id, picture := range pictures {
				if part, ok := store.outputImage(id); ok != saved[id] || ok && !reflect.DeepEqual(part, picture) {
					t.Errorf("%s%s：%s = %v %q，期望 %v", name, where, id, ok, part.ThoughtSignature, saved[id])
				}
			}
		}
	}
	fill := 0
	evict := func(count int) {
		for ; len(store.order) < responseStateCapacity; fill++ {
			store.Store(fmt.Sprintf("resp_fill_%03d", fill), responseState{Contents: smallContents("fill")})
		}
		for range count {
			store.Store(fmt.Sprintf("resp_fill_%03d", fill), responseState{Contents: smallContents("fill")})
			fill++
		}
	}
	expect("淘汰之前", map[string]string{"resp_a": "a", "resp_b": "ab", "resp_c": "ab", "resp_d": "abd", "resp_e": "abe", "resp_f": ""})
	evict(1)
	expect("淘汰 resp_a", map[string]string{"resp_a": "", "resp_b": "ab", "resp_c": "ab", "resp_d": "abd", "resp_e": "abe", "resp_f": ""})
	evict(1)
	expect("淘汰 resp_b", map[string]string{"resp_b": "", "resp_c": "ab", "resp_d": "abd", "resp_e": "abe"})
	evict(1)
	expect("淘汰 resp_c", map[string]string{"resp_c": "", "resp_d": "abd", "resp_e": "abe"})
	if merged := store.states["resp_e"].Merged; !reflect.DeepEqual(merged, []mergedOutput{{"resp_a", 2}, {"resp_b", 6}}) {
		t.Errorf("没有图片的回复不应记下：%+v", merged)
	}
	evict(1)
	expect("淘汰 resp_d", map[string]string{"resp_d": "", "resp_e": "abe"})
	evict(1)
	expect("都淘汰之后", map[string]string{"resp_e": ""})

	// 续接起点在淘汰次序里排在后面（重启前某次写入被丢弃、后来重新写入的，见 responseStateStore.restore）：先并入近的，再并入远的，子节点原有的随之后移
	persister, store = newMemoryStatePersister(), newResponseStateStore()
	store.restore(persister)
	add("resp_a", "", []aistudio.Part{lost}, pictures["ig_resp_a_0"], pictures["ig_resp_a_1"])
	add("resp_b", "resp_a", []aistudio.Part{lost}, pictures["ig_resp_b_0"])
	add("resp_d", "resp_b", nil, pictures["ig_resp_d_0"])
	store.order[0], store.order[1] = "resp_b", "resp_a"
	evict(1)
	expect("先淘汰 resp_b", map[string]string{"resp_a": "a", "resp_b": "", "resp_d": "abd"})
	evict(1)
	expect("再淘汰 resp_a", map[string]string{"resp_a": "", "resp_d": "abd"})
}

// TestResponsesImageRepeat previous_response_id 的历史里已有的图片：离这次的要求最近的已经是要求旁边引用的那张时不再放；是别的图片时（更晚的输出、用户的
// 照片、以前再放过的、这次 input 里排在前面的）再放一次，离要求最近的就是客户端指定的那张。只在别处引用的（把整段历史又放回 input）不再放，离要求最近的不是
// 引用过的图片时写一行说明。带内容、只有 id 与 item_reference 相同；文本模型照旧跳过
func TestResponsesImageRepeat(t *testing.T) {
	service, handler := responsesImagesService(t)
	// reply 续接一轮，回复 images 各张图片与一句话
	reply := func(previous string, items string, images ...int) string {
		service.events = nil
		for _, index := range images {
			service.events = append(service.events, aistudio.Event{Kind: aistudio.EventMedia, ThoughtSignature: fmt.Sprint("sig-", index),
				Media: &aistudio.Media{MIME: "image/png", Data: replayTestPicture(index, 64)}})
		}
		service.events = append(service.events, aistudio.Event{Kind: aistudio.EventText, Text: "ok"}, aistudio.Event{Kind: aistudio.EventFinish, FinishReason: "stop"})
		if previous != "" {
			previous = `,"previous_response_id":"` + previous + `"`
		}
		return responsesImagePost(t, handler, `{"model":"`+imageOptionsNB3+`","input":[`+items+`]`+previous+`}`).ID
	}
	picture := func(index int) string {
		return "inline:image/png:" + mediaHash(replayTestPicture(index, 64)) + "+sig:" + fmt.Sprint("sig-", index)
	}
	call := func(id string) string { return `{"type":"image_generation_call","id":"` + id + `"}` }
	reference := func(id string) string { return `{"type":"item_reference","id":"` + id + `"}` }
	full := func(id string, index int) string {
		return `{"type":"image_generation_call","id":"` + id + `","result":"` + base64.StdEncoding.EncodeToString(replayTestPicture(index, 64)) + `"}`
	}
	// attached 为带附件的用户消息，看 为它在对话里的写法
	attached := func(attachment string) string {
		return `{"role":"user","content":[{"type":"input_text","text":"看"},` + attachment + `]}`
	}
	photo := attached(`{"type":"input_image","image_url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString(replayTestPicture(7, 64)) + `"}`)
	seen := "text:看|inline:image/png:" + mediaHash(replayTestPicture(7, 64))
	const draw, edit, more = `{"role":"user","content":"画"}`, `{"role":"user","content":"改"}`, `{"role":"user","content":"再改"}`
	const said = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"好了"}]}`
	const system, reasoning = `{"role":"developer","content":"s"}`, `{"type":"reasoning","summary":[]}`

	first := reply("", draw, 1)
	second := reply(first, draw, 2, 3)
	third := reply(second, draw)
	outside := reply("", draw, 4)
	a, b, c, d := "ig_"+first+"_0", "ig_"+second+"_0", "ig_"+second+"_1", "ig_"+outside+"_0"
	// photographed 在第一轮之后上传了照片、只问了一句；same 上传的就是第一轮输出的那张；shown 在第二轮之后再放过一次 a；hat 从用户的照片开始
	photographed := reply(first, photo)
	same := reply(first, attached(`{"type":"input_image","image_url":"data:image/png;base64,`+base64.StdEncoding.EncodeToString(replayTestPicture(1, 64))+`"}`))
	shown := reply(second, draw+","+call(a))
	hat := reply("", photo, 5)
	e := "ig_" + hat + "_0"
	// history 为前两轮，之后接着最后一条模型消息里另外放的图片
	history := func(images ...int) string {
		turn := "user[text:画] assistant[" + picture(1) + "|text:ok] user[text:画] assistant[" + picture(2) + "|" + picture(3) + "|text:ok"
		for _, index := range images {
			turn += "|" + picture(index)
		}
		return turn + "]"
	}
	album := "user[text:画] assistant[" + picture(1) + "|text:ok] user[" + seen + "] assistant[text:ok"
	portrait := "user[" + seen + "] assistant[" + picture(5) + "|text:ok]"
	repeated := func(count int) []string {
		return []string{fmt.Sprintf("%s：%d 张", responsesImageRepeatedNote, count)}
	}
	type repeatTest struct {
		name, previous string
		items          []string
		want           string
		info           []string
	}
	tests := []repeatTest{
		{"没有引用", second, []string{edit}, history() + " user[text:改]", nil},
		{"引用最后一张", second, []string{edit, call(c)}, history() + " user[text:改]", nil},
		{"更早的写在要求之后", second, []string{edit, call(a)}, history(1) + " user[text:改]", nil},
		{"更早的写在要求之前", second, []string{reference(a), edit}, history(1) + " user[text:改]", nil},
		{"更早的带内容", second, []string{full(a, 1), edit}, history(1) + " user[text:改]", nil},
		{"最近一次回复里不是最后的一张", second, []string{edit, call(b)}, history(2) + " user[text:改]", nil},
		{"更早的两张，中间隔着推理与系统指令", second, []string{system, call(a), reasoning, reference(b), system, edit}, history(1, 2) + " user[text:改]", nil},
		{"重复引用只放一次", second, []string{full(a, 1), edit, full(a, 1), reference(a)}, history(1) + " user[text:改]", nil},
		{"更早的与别处的", second, []string{edit, call(a), call(d)}, history(1, 4) + " user[text:改]", nil},
		{"更早的与最后一张", second, []string{edit, call(a), call(c)}, history() + " user[text:改]", nil},
		{"整段历史", second, []string{draw, full(a, 1), edit, call(b), reference(c), more}, history() + " user[text:画] user[text:改] user[text:再改]", nil},
		{"整段历史缺了最后一张", second, []string{draw, call(a), edit, call(b), more}, history() + " user[text:画] user[text:改] assistant[" + picture(2) + "] user[text:再改]", nil},
		{"更早的不在要求旁边", second, []string{call(a), call(b), call(a), draw, edit}, history() + " user[text:画] user[text:改]", repeated(2)},
		{"最后一张不在要求旁边", second, []string{call(a), call(c), draw, edit}, history() + " user[text:画] user[text:改]", nil},
		// 要求旁边的几张以最后写的为准
		{"最后一张与更早的", second, []string{edit, call(c), call(a)}, history(3, 1) + " user[text:改]", nil},
		{"历史到最后一张为止，之后另指定更早的", second, []string{draw, call(c), edit, call(a)}, history() + " user[text:画] assistant[" + picture(3) + "|" + picture(1) + "] user[text:改]", nil},
		{"整段历史，之后另指定更早的", second, []string{draw, full(a, 1), edit, full(b, 2), full(c, 3), more, call(b)},
			history() + " user[text:画] user[text:改] assistant[" + picture(3) + "|" + picture(2) + "] user[text:再改]", nil},
		{"最后一张与别处的", second, []string{edit, call(c), call(d)}, history(4) + " user[text:改]", nil},
		{"别处的与最后一张", second, []string{edit, call(d), call(c)}, history(4, 3) + " user[text:改]", nil},
		{"没有续接，重复引用", "", []string{call(d), edit, reference(d)}, "assistant[" + picture(4) + "] user[text:改]", nil},
		{"没有续接，之后另指定更早的", "", []string{draw, call(d), edit, call(a), more, call(d)},
			"user[text:画] assistant[" + picture(4) + "] user[text:改] assistant[" + picture(1) + "|" + picture(4) + "] user[text:再改]", nil},
		{"没有续接，重复引用不在要求旁边", "", []string{call(d), photo, reference(d), said, edit}, "assistant[" + picture(4) + "] user[" + seen + "] assistant[text:好了] user[text:改]", nil},
		{"要求旁边与别处各有更早的", second, []string{call(a), draw, edit, call(b)}, history() + " user[text:画] assistant[" + picture(2) + "] user[text:改]", nil},
		{"要求与图片之间有回复", second, []string{edit, said, call(a)}, history() + " user[text:改] assistant[text:好了] user[text:" + prefillContinuationPrompt + "]", repeated(1)},
		{"只有更早的图片、没有要求", second, []string{call(a)}, history() + " user[text:" + prefillContinuationPrompt + "]", repeated(1)},
		{"只有最后一张、没有要求", second, []string{call(c)}, history() + " user[text:" + prefillContinuationPrompt + "]", nil},
		{"最近的回复没有图片", third, []string{edit, call(c)}, history() + " user[text:画] assistant[text:ok] user[text:改]", nil},
		{"最近的回复没有图片，引用更早的", third, []string{edit, call(a)}, history() + " user[text:画] assistant[text:ok|" + picture(1) + "] user[text:改]", nil},
		{"没有续接", "", []string{edit, call(a)}, "assistant[" + picture(1) + "] user[text:改]", nil},

		// 离要求更近的是用户的照片
		{"之后上传过照片", photographed, []string{edit, call(a)}, album + "|" + picture(1) + "] user[text:改]", nil},
		{"之后上传过照片，整段历史", photographed, []string{draw, full(a, 1), photo, said, edit}, album + "] user[text:画] user[" + seen + "] assistant[text:好了] user[text:改]", repeated(1)},
		{"之后上传的就是同一张", same, []string{edit, call(a)}, strings.ReplaceAll(album, mediaHash(replayTestPicture(7, 64)), mediaHash(replayTestPicture(1, 64))) + "] user[text:改]", nil},
		{"整段历史从照片开始", hat, []string{photo, full(e, 5), edit}, portrait + " user[" + seen + "] assistant[" + picture(5) + "] user[text:改]", nil},
		{"照片单独一条", second, []string{photo, edit, call(c)}, history() + " user[" + seen + "] assistant[" + picture(3) + "] user[text:改]", nil},
		{"照片就在要求里", second, []string{photo, call(c)}, history() + " user[" + seen + "]", nil},
		// 以前再放过的
		{"再放过更早的之后引用最后一张", shown, []string{edit, call(c)}, history(1) + " user[text:画] assistant[text:ok|" + picture(3) + "] user[text:改]", nil},
		{"再放过的已经最近", shown, []string{edit, call(a)}, history(1) + " user[text:画] assistant[text:ok] user[text:改]", nil},
		// 这次 input 里另有历史之外的图片
		{"历史之外的排在前面", second, []string{call(d), draw, said, edit, call(c)}, history(4) + " user[text:画] assistant[text:好了|" + picture(3) + "] user[text:改]", nil},
		{"最近的是历史之外的", second, []string{call(a), draw, call(d), said, edit}, history() + " user[text:画] assistant[" + picture(4) + "|text:好了] user[text:改]", nil},
		{"要求旁边是历史之外的", second, []string{call(a), draw, said, edit, call(d)}, history() + " user[text:画] assistant[text:好了|" + picture(4) + "] user[text:改]", nil},
	}
	// 已上传的图片与图片地址同样算，看不出类型的文件也算；别的附件不算
	for name, attachment := range map[string]struct {
		body  string
		image bool
	}{
		"图片地址":     {`{"type":"input_image","image_url":"https://example.com/photo.png"}`, true},
		"已上传的图片":   {`{"type":"input_file","file_id":"file-photo","filename":"photo.JPG"}`, true},
		"看不出类型的文件": {`{"type":"input_file","file_id":"file-unknown"}`, true},
		"已上传的文档":   {`{"type":"input_file","file_id":"file-paper","filename":"paper.pdf"}`, false},
		"文档地址":     {`{"type":"input_file","file_url":"https://example.com/paper.pdf"}`, false},
		"内联音频":     {`{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}`, false},
	} {
		previous := reply(first, attached(attachment.body))
		want := describeContents(service.last.Contents) + " assistant[text:ok] user[text:改]"
		if attachment.image {
			want = strings.TrimSuffix(want, "] user[text:改]") + "|" + picture(1) + "] user[text:改]"
		}
		tests = append(tests, repeatTest{"之后有" + name, previous, []string{edit, call(a)}, want, nil})
	}
	for _, test := range tests {
		fields := `,"store":false`
		if test.previous != "" {
			fields += `,"previous_response_id":"` + test.previous + `"`
		}
		got, notes, info := responsesImageHistory(t, handler, service, imageOptionsNB3, strings.Join(test.items, ","), fields)
		info = slices.DeleteFunc(info, func(note string) bool { return strings.HasPrefix(note, imageSignatureRestoredNote) })
		if got != test.want || len(notes) != 0 || !slices.Equal(info, test.info) {
			t.Errorf("%s：\n%s\n期望\n%s\n说明 %q %q，期望 %q", test.name, got, test.want, notes, info, test.info)
		}
		// 文本模型与没有写这些图片时相同
		others := slices.DeleteFunc(slices.Clone(test.items), func(item string) bool {
			return strings.HasPrefix(item, `{"type":"image_generation_call"`) || strings.HasPrefix(item, `{"type":"item_reference"`)
		})
		got, notes, info = responsesImageHistory(t, handler, service, imageOptionsText, strings.Join(test.items, ","), fields)
		want, plainNotes, plainInfo := responsesImageHistory(t, handler, service, imageOptionsText, strings.Join(others, ","), fields)
		if got != want || !slices.Equal(notes, plainNotes) || !slices.Equal(info, plainInfo) {
			t.Errorf("%s：文本模型应照旧跳过：\n%s %q %q\n期望\n%s %q %q", test.name, got, notes, info, want, plainNotes, plainInfo)
		}
	}

	// 再放一次时带着 result 的用客户端带回的内容（在客户端改过，或是转换过格式的）
	got, _, _ := responsesImageHistory(t, handler, service, imageOptionsNB3, edit+","+full(a, 8), `,"store":false,"previous_response_id":"`+second+`"`)
	if want := strings.TrimSuffix(history(), "]") + "|inline:image/png:" + mediaHash(replayTestPicture(8, 64)) + "] user[text:改]"; got != want {
		t.Errorf("客户端改过的：\n%s\n期望\n%s", got, want)
	}

	// 再放一次的图片照样只存一份，下一轮续接时还在原来的位置
	next := reply(second, edit+","+call(a))
	got, _, _ = responsesImageHistory(t, handler, service, imageOptionsNB3, more, `,"store":false,"previous_response_id":"`+next+`"`)
	if want := history(1) + " user[text:改] assistant[text:ok] user[text:再改]"; got != want {
		t.Errorf("下一轮：\n%s\n期望\n%s", got, want)
	}
}

// TestResponsesImageEvicted 输出图片的那次回复已经淘汰、并入接着它的响应之后，图片照样认得出：整段历史又放回 input 时不再放，要求旁边只写 id 时再放一次，不带
// previous_response_id 时按 id 取得到，都带着原来的签名、没有“没有保存”的说明；重启后相同。接着它的响应也都淘汰之后才取不到
func TestResponsesImageEvicted(t *testing.T) {
	service := &imageEventsService{}
	service.models = openAIImagesModels()
	persister := newMemoryStatePersister()
	s, handler := replayTestServer(service, persister)
	reply := func(previous string, index int) string {
		service.events = []aistudio.Event{
			{Kind: aistudio.EventMedia, Media: &aistudio.Media{MIME: "image/png", Data: replayTestPicture(index, 64)}, ThoughtSignature: fmt.Sprint("sig-", index)},
			{Kind: aistudio.EventFinish, FinishReason: "stop"},
		}
		if previous != "" {
			previous = `,"previous_response_id":"` + previous + `"`
		}
		return responsesImagePost(t, handler, responsesImageBody(imageOptionsNB3, previous)).ID
	}
	first := reply("", 1)
	second := reply(first, 2)
	third := reply(second, 3)
	picture := func(index int) string {
		return "inline:image/png:" + mediaHash(replayTestPicture(index, 64)) + "+sig:" + fmt.Sprint("sig-", index)
	}
	full := func(id string, index int) string {
		return `{"type":"image_generation_call","id":"ig_` + id + `_0","result":"` + base64.StdEncoding.EncodeToString(replayTestPicture(index, 64)) + `"}`
	}
	const draw, edit = `{"role":"user","content":"画"}`, `{"role":"user","content":"改"}`
	call := `{"type":"image_generation_call","id":"ig_` + first + `_0"}`
	turn := func(index int) string { return "user[text:draw a cat] assistant[" + picture(index) + "]" }
	chain := turn(1) + " " + turn(2) + " " + turn(3)
	send := func(name string, handler http.Handler, items string, previous string, want string, notes ...string) {
		t.Helper()
		if previous != "" {
			previous = `,"previous_response_id":"` + previous + `"`
		}
		got, gotNotes, info := responsesImageHistory(t, handler, service, imageOptionsNB3, items, `,"store":false`+previous)
		if got != want || !slices.Equal(gotNotes, notes) || slices.ContainsFunc(info, func(note string) bool { return strings.HasPrefix(note, "input ") }) {
			t.Errorf("%s：\n%s\n期望\n%s\n说明 %q %q，期望 %q", name, got, want, gotNotes, info, notes)
		}
	}
	replay := draw + "," + full(first, 1) + "," + draw + "," + full(second, 2) + "," + draw + "," + full(third, 3) + "," + edit
	check := func(name string) {
		t.Helper()
		_, restarted := replayTestServer(service, persister)
		for where, handler := range map[string]http.Handler{"": handler, "，重启后": restarted} {
			send(name+"，整段历史"+where, handler, replay, third, chain+" user[text:画] user[text:画] user[text:画] user[text:改]")
			send(name+"，只写 id"+where, handler, edit+","+call, third, strings.TrimSuffix(chain, "]")+"|"+picture(1)+"] user[text:改]")
			send(name+"，不带 previous_response_id"+where, handler, edit+","+call, "", "assistant["+picture(1)+"] user[text:改]")
		}
	}
	check("淘汰之前")
	fill := 0
	evict := func(oldest string) {
		for s.responseStates.order[0] != oldest {
			s.responseStates.Store(fmt.Sprintf("resp_fill_%03d", fill), responseState{Contents: smallContents("fill")})
			fill++
		}
	}
	evict(second)
	check("第一轮已淘汰")
	evict(third)
	check("第二轮也已淘汰")
	evict("resp_fill_000")
	send("都淘汰之后", handler, edit+","+call, "", "user[text:改]", responsesImageMissingNote+"：1 张")
}
