package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"slices"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// 续接状态里由客户端放回 input 的图片（image_generation_call 与引用它的 item_reference 还原出的，见 responses_image.go）。
//
// 每一轮都把之前的输出放回 input 的客户端，第 N 轮的节点里有前 N-1 轮的图片。按值保存时内存随轮数的平方增长，节点几轮之后就超过落盘的 4 MiB、重启后不能
// 续接。所以同样的图片（类型、内容与思考签名都相同）只留一份，各节点共用：
//   - 内存里各节点的 Part 指向同一个 Blob，按引用它的节点计数，最后一个引用它的节点淘汰时放掉；
//   - 状态库里每张图片单独一行（ID 为 picturePersistPrefix 加摘要），节点只记它在第几条消息与摘要。节点能不能写进状态库只看它自己的内容（见
//     responseState.own），与客户端没有放回图片时相同。单张编码后超过 responseStatePersistLimit、合计超过 responsePicturesPersistLimit 的不写，
//     重启后从引用它的节点续接时没有这一张，其余照常。
//
// 节点自己的输出仍存在节点里（与没有放回时相同），第一次被放回时才另存一份：节点先淘汰时，引用它的图片还在。用户消息里的图片不在这里共用。

const (
	// picturePersistPrefix 为放回的图片在状态库里的 ID 开头（节点为 resp_、int_）
	picturePersistPrefix = "pic_"
	// responsePicturesPersistLimit 为写进状态库的放回图片合计最多的字节数，与 256 个节点各 4 MiB 相同
	responsePicturesPersistLimit = responseStateCapacity * responseStatePersistLimit
)

// pictureKey 为一张放回的图片的摘要（类型、内容与思考签名）
type pictureKey [sha256.Size]byte

func (key pictureKey) persistID() string {
	return picturePersistPrefix + hex.EncodeToString(key[:])
}

// replayedPicture 为节点里一张放回的图片：Content 为它在 Contents 里的下标（单独一条模型消息，按先后排列），Key 为共用的那一份
type replayedPicture struct {
	Content int
	Key     pictureKey
}

// sharedPicture 为各节点共用的一张图片：nodes 为引用次数，saved 为写进状态库的字节数（没有写时为 0）
type sharedPicture struct {
	part  aistudio.Part
	nodes int
	saved int
}

// newPictureKey 算出图片的摘要；类型与签名前各写长度，免得几段连起来相同
func newPictureKey(part aistudio.Part) pictureKey {
	hash := sha256.New()
	for _, text := range []string{part.InlineData.MIME, part.ThoughtSignature} {
		_ = binary.Write(hash, binary.LittleEndian, int64(len(text)))
		_, _ = io.WriteString(hash, text)
	}
	_, _ = hash.Write(part.InlineData.Data)
	return pictureKey(hash.Sum(nil))
}

// keyedPictures 返回算好摘要的 state.Replayed
func keyedPictures(state responseState) []replayedPicture {
	var pictures []replayedPicture
	for _, picture := range state.Replayed {
		pictures = append(pictures, replayedPicture{picture.Content, newPictureKey(state.Contents[picture.Content].Parts[0])})
	}
	return pictures
}

// own 返回去掉放回的图片之后的节点：只含它自己的内容，图片所在的消息留空位
func (state responseState) own() responseState {
	if len(state.Replayed) == 0 {
		return state
	}
	state.Contents = slices.Clone(state.Contents)
	for _, picture := range state.Replayed {
		state.Contents[picture.Content].Parts = nil
	}
	return state
}

// sharePictures 把节点里放回的图片换成共用的那一份并计数；改动 state.Contents 的 Parts，须是已复制的。调用方持有 store.mu
func (store *responseStateStore) sharePictures(state responseState) {
	for _, picture := range state.Replayed {
		parts := state.Contents[picture.Content].Parts
		shared := store.pictures[picture.Key]
		if shared == nil {
			shared = &sharedPicture{part: parts[0]}
			store.pictures[picture.Key] = shared
		}
		parts[0] = shared.part
		shared.nodes++
	}
}

// inheritPictures 返回子节点并入续接起点的上下文之后放回的图片（子节点原有的往后移），并计数。调用方持有 store.mu
func (store *responseStateStore) inheritPictures(parent responseState, pictures []replayedPicture) []replayedPicture {
	merged := slices.Clone(parent.Replayed)
	for _, picture := range merged {
		store.pictures[picture.Key].nodes++
	}
	for _, picture := range pictures {
		merged = append(merged, replayedPicture{len(parent.Contents) + picture.Content, picture.Key})
	}
	return merged
}

// releasePictures 在节点淘汰时减去它引用的图片，放掉不再有节点引用的，返回其中写进了状态库的 ID。调用方持有 store.mu
func (store *responseStateStore) releasePictures(state responseState) []string {
	var removed []string
	for _, picture := range state.Replayed {
		shared := store.pictures[picture.Key]
		if shared.nodes--; shared.nodes > 0 {
			continue
		}
		delete(store.pictures, picture.Key)
		if shared.saved > 0 {
			removed = append(removed, picture.Key.persistID())
		}
	}
	return removed
}

// persistPictures 把节点引用的、还没有写过的图片各排队写一行：每张单独写一次，排队已满时丢掉的只是这一张，不连累节点。调用方持有 store.mu
func (store *responseStateStore) persistPictures(state responseState) {
	for _, picture := range state.Replayed {
		shared := store.pictures[picture.Key]
		size := len(shared.part.InlineData.Data) + len(shared.part.ThoughtSignature)
		if shared.saved > 0 || size > responseStatePersistLimit {
			continue
		}
		data, err := encodePicture(shared.part)
		if err != nil || len(data) > responseStatePersistLimit || store.savedPictureBytes()+len(data) > store.pictureLimit {
			continue
		}
		shared.saved = len(data)
		store.persist.SaveResponseStates([]SavedResponseState{{ID: picture.Key.persistID(), Data: data}}, nil)
	}
}

// savedPictureBytes 返回写进状态库的放回图片合计的字节数。调用方持有 store.mu
func (store *responseStateStore) savedPictureBytes() int {
	total := 0
	for _, shared := range store.pictures {
		total += shared.saved
	}
	return total
}

// encodePicture 编码放回的一张图片，格式同带放回图片的节点（旧版本不认识，读回时删除）
func encodePicture(part aistudio.Part) ([]byte, error) {
	return encodePersistedState(responseStatePictureFormat, responseState{Contents: []aistudio.Content{{Role: aistudio.RoleAssistant, Parts: []aistudio.Part{part}}}})
}

// restorePictures 从读回的行里取出放回的图片（取走的行 ID 置空，其余为节点），返回读不出的 ID。调用方持有 store.mu
func (store *responseStateStore) restorePictures(saved []SavedResponseState) []string {
	var invalid []string
	for index, item := range saved {
		if !strings.HasPrefix(item.ID, picturePersistPrefix) {
			continue
		}
		saved[index] = SavedResponseState{}
		state, err := decodeResponseState(item.Data)
		if err != nil || len(state.Contents) != 1 || len(state.Contents[0].Parts) != 1 || state.Contents[0].Parts[0].InlineData == nil {
			invalid = append(invalid, item.ID)
			continue
		}
		part := state.Contents[0].Parts[0]
		if key := newPictureKey(part); key.persistID() == item.ID {
			store.pictures[key] = &sharedPicture{part: part, saved: len(item.Data)}
		} else {
			invalid = append(invalid, item.ID)
		}
	}
	return invalid
}

// attachPictures 给读回的节点装回放回的图片并计数，返回没有保存下来的张数：那几条消息去掉，其余照常（后面的下标随之前移）。调用方持有 store.mu
func (store *responseStateStore) attachPictures(state responseState) (responseState, int) {
	contents, pictures, missing := make([]aistudio.Content, 0, len(state.Contents)), []replayedPicture(nil), 0
	next, output := 0, 0
	for index, content := range state.Contents {
		for ; output < len(state.Merged) && state.Merged[output].Content == index; output++ {
			state.Merged[output].Content = len(contents)
		}
		if next < len(state.Replayed) && state.Replayed[next].Content == index {
			key := state.Replayed[next].Key
			next++
			shared := store.pictures[key]
			if shared == nil {
				missing++
				continue
			}
			shared.nodes++
			content.Parts = []aistudio.Part{shared.part}
			pictures = append(pictures, replayedPicture{len(contents), key})
		}
		contents = append(contents, content)
	}
	state.Contents, state.Replayed = contents, pictures
	return state, missing
}

// shareOutputs 让读回的节点自己的输出与内容相同的放回图片共用一份内存（重启前本来就是同一份）。调用方持有 store.mu
func (store *responseStateStore) shareOutputs() {
	sizes := make(map[int][]aistudio.Part, len(store.pictures))
	for _, shared := range store.pictures {
		size := len(shared.part.InlineData.Data)
		sizes[size] = append(sizes[size], shared.part)
	}
	for _, state := range store.states {
		for _, content := range state.Contents {
			for index := range content.Parts {
				part := &content.Parts[index]
				if part.InlineData == nil {
					continue
				}
				for _, same := range sizes[len(part.InlineData.Data)] {
					if same.InlineData.MIME != part.InlineData.MIME || !bytes.Equal(same.InlineData.Data, part.InlineData.Data) {
						continue
					}
					part.InlineData = same.InlineData
					if part.ThoughtSignature == same.ThoughtSignature {
						part.ThoughtSignature = same.ThoughtSignature
					}
				}
			}
		}
	}
}

// dropUnusedPictures 放掉没有节点引用的图片（引用它的节点没有写进状态库、或读回时丢弃了），返回它们在状态库里的 ID。调用方持有 store.mu
func (store *responseStateStore) dropUnusedPictures() []string {
	var removed []string
	for key, shared := range store.pictures {
		if shared.nodes == 0 {
			delete(store.pictures, key)
			removed = append(removed, key.persistID())
		}
	}
	return removed
}
