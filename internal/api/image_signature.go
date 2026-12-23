package api

import (
	"container/list"
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

// NB3 范围图片模型（aistudio.ImageV3Model）输出图片的思考签名：在本进程登记，多轮改图时客户端带回同一张图而没有带回签名的，按图片内容还原。
//
// 官方说明（公开 API）：回复里每张图片都带签名；图片之前有文字时，思考之后的第一段文字也带签名；多轮改图时要原样带回，Google Cloud 一侧
// 写明 Nano Banana 3 缺了返回 400，Gemini Developer API 一侧只说可能失败。AI Studio 网页协议缺签名时是否拒绝、A 账户签发的签名由 B 账户带回时
// 是否接受，都没有证实。签名原先只有 Gemini 原生入口交给客户端：Chat、Messages、Responses 的图片没有放签名的地方，经中转转成 Markdown 的
// Gemini 回复也丢了签名，下一轮带回上一张图时都没有签名。
//
// 登记（rememberImageSignatures）：五个生成入口与 OpenAI Images 接口（先出图、再到聊天接口里接着改的客户端）在事件交给客户端之前登记每张图片，
// 键为作用域加图片内容的 SHA-256。按交给客户端的字节算：在本机
// 转换过格式的图片登记转换之后的。图片之前那一段文字的签名记在它后面第一张图片的记录里（leadingTextSignature），不单独按文字登记：作用域
// 分不出对话（见 thoughtSignatureScope），“这是图片”之类的短句在不同对话里反复出现，单按文字还原会套上别的对话的签名；随图片走就只还原给
// 同一次回复。没有图片的回复不登记。
//
// 还原（restoreImageSignatures）：整理分轮之后，给模型消息里没有签名（或只有占位值）的图片与它前面的文字补回；客户端带回的真实签名不动。
// 还原不到时图片照原样发送，写一行请求说明。不写跳过校验值：官方只给函数调用写了这个用法。也不改成用户消息里的参考图：AI Studio 不拒绝的话，
// 那样反而改写了现在能成功的请求。countTokens 不还原（不影响能不能计数，签名却可能有几十 MB）。
//
// 单独一份存储，不与函数调用的签名（thoughtSignatureStore，按条数限制）共用：官方说明 2K PNG 的签名可以超过 2000 万字符

const (
	// imageSignatureMaxBytes 为登记的签名合计最多的字节数（约十几个 2K PNG 的签名，或近两百个 1.4 MB 的），超过时从最久没用的淘汰；
	// 单条就超过的不登记
	imageSignatureMaxBytes = 256 << 20
	// imageSignatureMaxEntries 为最多登记的图片张数
	imageSignatureMaxEntries = 2048
	// imageSignatureTTL 为一条记录登记或上次用到之后保留多久。官方说明签名不会过期，这里只为不长期占用内存
	imageSignatureTTL = 24 * time.Hour
	// imageSignatureOverhead 为每条记录按多少字节计入键、摘要与索引
	imageSignatureOverhead = 512
)

// imageSignatureKey 以作用域与内容摘要标识一张图片
type imageSignatureKey struct {
	scope  string
	digest [sha256.Size]byte
}

// imageSignature 为一张图片登记的签名；signature 为空表示上游没有给这张图片签名
type imageSignature struct {
	signature string
	// lead 为同一次回复里图片之前那段文字的签名，只记在第一张图片上；没有文字或文字没有签名时为 nil
	lead *leadingTextSignature
}

// leadingTextSignature 为图片之前那段文字的签名，digest 为文字去掉首尾空白后的摘要（Chat 在文字与图片之间补换行，客户端也可能去掉空白）
type leadingTextSignature struct {
	digest    [sha256.Size]byte
	signature string
}

// imageSignatureEntry 为存储里的一条记录。keys 除图片本身外还可以有另一种写法的键（SVG 改成的源码文字），淘汰时一起去掉
type imageSignatureEntry struct {
	keys    []imageSignatureKey
	record  imageSignature
	size    int64
	expires time.Time
}

// imageSignatureStore 为图片签名的存储：总字节数、条数与时间三重限制，超过时从最久没用的淘汰。并发安全
type imageSignatureStore struct {
	maxBytes   int64
	maxEntries int
	ttl        time.Duration

	mu      sync.Mutex
	entries map[imageSignatureKey]*list.Element
	// order 为用过的先后，最近用过的在最前；登记与用到时都续期，所以同时是到期的先后
	order *list.List
	bytes int64
	// sweeping 为已经定好下一次到期清理：没有新请求时也按时放掉内存
	sweeping bool
}

func newImageSignatureStore() *imageSignatureStore {
	return &imageSignatureStore{
		maxBytes: imageSignatureMaxBytes, maxEntries: imageSignatureMaxEntries, ttl: imageSignatureTTL,
		entries: make(map[imageSignatureKey]*list.Element), order: list.New(),
	}
}

// Remember 登记一张图片（keys 的每一个都能找到它）。同一个键已有记录时换成新的；单条超过总字节数的不登记，也不淘汰别的记录
func (store *imageSignatureStore) Remember(record imageSignature, keys ...imageSignatureKey) {
	size := int64(imageSignatureOverhead*len(keys) + len(record.signature))
	if record.lead != nil {
		size += int64(len(record.lead.signature))
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	now := time.Now()
	store.expireLocked(now)
	for _, key := range keys {
		if element, ok := store.entries[key]; ok {
			store.removeLocked(element)
		}
	}
	if size > store.maxBytes {
		return
	}
	element := store.order.PushFront(&imageSignatureEntry{keys: keys, record: record, size: size, expires: now.Add(store.ttl)})
	for _, key := range keys {
		store.entries[key] = element
	}
	store.bytes += size
	for store.bytes > store.maxBytes || store.order.Len() > store.maxEntries {
		store.removeLocked(store.order.Back())
	}
	store.scheduleSweepLocked(now)
}

// Lookup 查一张图片的登记，查到时续期
func (store *imageSignatureStore) Lookup(key imageSignatureKey) (imageSignature, bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	now := time.Now()
	store.expireLocked(now)
	element, ok := store.entries[key]
	if !ok {
		return imageSignature{}, false
	}
	entry := element.Value.(*imageSignatureEntry)
	entry.expires = now.Add(store.ttl)
	store.order.MoveToFront(element)
	return entry.record, true
}

func (store *imageSignatureStore) removeLocked(element *list.Element) {
	entry := store.order.Remove(element).(*imageSignatureEntry)
	for _, key := range entry.keys {
		delete(store.entries, key)
	}
	store.bytes -= entry.size
}

// expireLocked 去掉已经到期的记录
func (store *imageSignatureStore) expireLocked(now time.Time) {
	for element := store.order.Back(); element != nil; element = store.order.Back() {
		if now.Before(element.Value.(*imageSignatureEntry).expires) {
			return
		}
		store.removeLocked(element)
	}
}

// scheduleSweepLocked 在最早到期的时刻清理一次，还有记录时接着定下一次；没有记录时不留定时器
func (store *imageSignatureStore) scheduleSweepLocked(now time.Time) {
	oldest := store.order.Back()
	if store.sweeping || oldest == nil {
		return
	}
	store.sweeping = true
	time.AfterFunc(oldest.Value.(*imageSignatureEntry).expires.Sub(now), func() {
		store.mu.Lock()
		defer store.mu.Unlock()
		now := time.Now()
		store.sweeping = false
		store.expireLocked(now)
		store.scheduleSweepLocked(now)
	})
}

// imageSignatureScope 返回登记与还原图片签名的作用域（见 thoughtSignatureScope）；模型不在 NB3 范围（含目录取不到、查不到）时为空串，不登记
// 也不还原：官方说明旧一代图片模型不强制校验签名，其他模型的请求保持不变。name 为 prepareGenerate 解析后的模型名
func (s *server) imageSignatureScope(ctx context.Context, name string) string {
	model, ok := s.requestCatalogModel(ctx, name)
	if !ok || !aistudio.ImageV3Model(model) {
		return ""
	}
	return s.thoughtSignatureScope(ctx, model.ID)
}

// rememberImageSignatures 在事件交给客户端之前登记其中图片的签名（在隐藏思维链与转换图片格式之后，看到的就是客户端收到的内容）。scope 为空
// （不在 NB3 范围）时原样返回同一个 channel；否则事件原样按顺序转发
func (s *server) rememberImageSignatures(ctx context.Context, events <-chan aistudio.Event, scope string) <-chan aistudio.Event {
	if scope == "" {
		return events
	}
	recorder := &imageSignatureRecorder{store: s.imageSignatures, scope: scope}
	out := make(chan aistudio.Event, 16)
	go func() {
		defer close(out)
		defer recoverEventFilter(ctx, out, events, "登记图片签名")
		for event := range events {
			recorder.observe(event)
			select {
			case out <- event:
			case <-ctx.Done():
				// 客户端已断开：继续读完上游，让生产方正常结束
				for range events {
				}
				return
			}
		}
	}()
	return out
}

// imageSignatureRecorder 按一次回复的事件顺序登记图片签名
type imageSignatureRecorder struct {
	store *imageSignatureStore
	scope string
	// text 为第一张图片之前的文字，textSignature 为它的签名（多个分片各带签名时取最后一个，与 Gemini 原生非流式合并文字的规则相同）
	text          strings.Builder
	textSignature string
	// leading 为文字与图片都还没有时单独到达的签名：属于随后的第一段文字或第一张图片，它们自己没有签名时用它
	leading string
	// opened 为已经过了开头：出现过图片、其他媒体、函数调用或代码执行，之后的文字不再是图片之前的第一段
	opened bool
}

func (recorder *imageSignatureRecorder) observe(event aistudio.Event) {
	signature := event.ThoughtSignature
	if placeholderThoughtSignature(signature) {
		signature = ""
	}
	switch event.Kind {
	case aistudio.EventText:
		if recorder.opened {
			return
		}
		recorder.text.WriteString(event.Text)
		if signature != "" {
			recorder.textSignature = signature
		}
	case aistudio.EventThoughtSignature:
		switch {
		case recorder.opened || signature == "":
		case recorder.text.Len() > 0:
			recorder.textSignature = signature
		default:
			recorder.leading = signature
		}
	case aistudio.EventMedia:
		if event.Media != nil && len(event.Media.Data) > 0 && strings.HasPrefix(imageBaseMIME(event.Media.MIME), "image/") {
			recorder.remember(*event.Media, signature)
		}
		recorder.opened = true
	case aistudio.EventToolCall, aistudio.EventExecutableCode, aistudio.EventCodeExecutionResult:
		recorder.opened = true
	}
}

// remember 登记一张图片；第一张图片的记录带上它前面那段文字的签名。SVG 另按改成的源码文字登记一个键：Chat 与 Gemini 原生入口把模型历史里的
// SVG 换成源码文字（svg_history.go），客户端带回签名时签名留在这段文字上，这里还原成一样的
func (recorder *imageSignatureRecorder) remember(media aistudio.Media, signature string) {
	record := imageSignature{signature: signature}
	if !recorder.opened {
		text := strings.TrimSpace(recorder.text.String())
		switch {
		case text == "":
			record.signature = firstNonEmpty(signature, recorder.leading)
		default:
			if lead := firstNonEmpty(recorder.textSignature, recorder.leading); lead != "" {
				record.lead = &leadingTextSignature{digest: sha256.Sum256([]byte(text)), signature: lead}
			}
		}
	}
	keys := []imageSignatureKey{{recorder.scope, sha256.Sum256(media.Data)}}
	if source, ok := svgHistorySource(media.MIME, media.Data); ok {
		keys = append(keys, imageSignatureKey{recorder.scope, sha256.Sum256([]byte(svgHistoryText(source)))})
	}
	recorder.store.Remember(record, keys...)
}

// imageSignatureRestore 为一次还原的结果
type imageSignatureRestore struct {
	// images 为补回签名的图片张数，unknown 为没有登记的，unsigned 为登记过、但上游生成时没有给签名的
	images, unknown, unsigned int
	// texts 为补回签名的图片前文字的段数，edited 为图片查得到、它前面的文字却与生成时不同而没有还原的
	texts, edited int
}

// restoreImageSignatures 给 NB3 范围请求的模型历史还原图片签名（见文件开头），在 prepareGenerate 整理分轮、解析模型名之后调用，五个生成入口
// 共用。结果写一行请求说明：全部还原时为 INFO，有还原不到的为 WARN；没有要还原的（历史里没有图片，或客户端都带回了签名）时不写
func (s *server) restoreImageSignatures(ctx context.Context, request *aistudio.GenerateRequest) {
	if !slices.ContainsFunc(request.Contents, func(content aistudio.Content) bool {
		return content.Role == aistudio.RoleAssistant && slices.ContainsFunc(content.Parts, func(part aistudio.Part) bool {
			image, data := historyImage(part)
			return image || data != nil
		})
	}) {
		return
	}
	scope := s.imageSignatureScope(ctx, request.Model)
	if scope == "" {
		return
	}
	result := s.imageSignatures.Restore(scope, request.Contents)
	switch note, complete := imageSignatureNote(result); {
	case note == "":
	case complete:
		request.InfoNotes = append(request.InfoNotes, note)
	default:
		request.Notes = append(request.Notes, note)
		holdImageSignatureNote(request)
	}
}

// holdImageSignatureNote 在请求要求分层 SVG 时把“没有带回思考签名、照原样发送”的说明移进图片设置（见 aistudio.ImageConfig.UnsignedHistory）：任务真的
// 发送时只发最后一轮用户消息，模型历史不发，写了反而把失败的原因指错；会不会发送要等选中账户，没有发送时由生成服务补写。图片设置在还原签名之前
// （Responses 的 image_generation）或之后（Gemini、Chat、Interactions）才有，两处各调用一次；这时它刚建好，只属于这个请求，直接改
func holdImageSignatureNote(request *aistudio.GenerateRequest) {
	image := request.Config.ImageConfig
	if image == nil || image.Task != imageTaskSVG {
		return
	}
	request.Notes = slices.DeleteFunc(request.Notes, func(note string) bool {
		held := strings.HasPrefix(note, imageSignatureMissingNote)
		if held {
			image.UnsignedHistory = note
		}
		return held
	})
}

// Restore 按作用域还原 contents 里模型消息的图片签名与图片前文字的签名。改到的消息先复制 Parts 再改，不改动调用方持有的 part
func (store *imageSignatureStore) Restore(scope string, contents []aistudio.Content) imageSignatureRestore {
	var result imageSignatureRestore
	for contentIndex := range contents {
		content := &contents[contentIndex]
		if content.Role != aistudio.RoleAssistant {
			continue
		}
		cloned := false
		sign := func(index int, signature string) {
			if !cloned {
				content.Parts, cloned = slices.Clone(content.Parts), true
			}
			content.Parts[index].ThoughtSignature = signature
		}
		for index := 0; index < len(content.Parts); index++ {
			image, data := historyImage(content.Parts[index])
			if !image && data == nil {
				continue
			}
			signed := !placeholderThoughtSignature(content.Parts[index].ThoughtSignature)
			// lead 为紧挨在图片之前、都没有签名的文字从哪里开始，等于 index 时没有
			lead := unsignedTextStart(content.Parts[:index])
			if signed && lead == index {
				continue
			}
			var record imageSignature
			found := false
			if data != nil {
				record, found = store.Lookup(imageSignatureKey{scope, sha256.Sum256(data)})
			}
			switch {
			case signed || found && signatureReturnedAlone(content.Parts[:index], record.signature):
			case found && record.signature != "":
				sign(index, record.signature)
				result.images++
			case !image:
				// SVG 源码文字：不是图片，没有登记时不算缺签名
			case found:
				result.unsigned++
			default:
				result.unknown++
			}
			if record.lead == nil || lead == index || signatureReturnedAlone(content.Parts[:lead], record.lead.signature) {
				continue
			}
			if target := record.lead.match(content.Parts[lead:index]); target >= 0 {
				sign(lead+target, record.lead.signature)
				result.texts++
			} else {
				result.edited++
			}
		}
	}
	return result
}

// historyImage 判断模型消息里的一个 part 是不是图片；data 为按内容查登记用的字节，不能查时为 nil。已上传的文件没有内容可查；SVG 改成的
// 源码文字（svgHistoryText）与解析时改成 text/plain 的内联 SVG 不是图片、但能查
func historyImage(part aistudio.Part) (image bool, data []byte) {
	switch {
	case part.InlineData != nil:
		if strings.HasPrefix(imageBaseMIME(part.InlineData.MIME), "image/") {
			return true, part.InlineData.Data
		}
		if _, ok := svgHistorySource(part.InlineData.MIME, part.InlineData.Data); ok {
			return false, part.InlineData.Data
		}
	case part.File != nil:
		return strings.HasPrefix(imageBaseMIME(part.File.MIME), "image/"), nil
	case strings.HasPrefix(part.Text, svgHistoryFence):
		return false, []byte(part.Text)
	}
	return false, nil
}

// signatureReturnedAlone 判断客户端把签名作为紧挨在前面的单独一个 part 带回了（上游单独给出的签名，Gemini 原生与 Messages 的 redacted_thinking
// 照样单独输出）：内容上不再补一次
func signatureReturnedAlone(before []aistudio.Part, signature string) bool {
	return signature != "" && len(before) > 0 && before[len(before)-1] == (aistudio.Part{ThoughtSignature: signature})
}

// unsignedTextStart 返回 parts 末尾连续的文字 part（思考与带语音元数据的不算）从哪里开始，没有时为 len(parts)；其中有带真实签名的，说明客户端
// 带回了这段文字的签名，同样返回 len(parts)
func unsignedTextStart(parts []aistudio.Part) int {
	start := len(parts)
	for start > 0 {
		part := parts[start-1]
		if part.Text == "" || part.Thought || part.SpeechMetadata != nil {
			break
		}
		if !placeholderThoughtSignature(part.ThoughtSignature) {
			return len(parts)
		}
		start--
	}
	return start
}

// match 在图片之前连续的文字 part 里找登记的那段文字，返回要带签名的下标，没有时为 -1：先看紧挨着图片的一个（整理分轮把前一条模型消息的文字
// 并进来时，只有它是这次回复的），再看全部连起来（客户端把一段文字拆成几个 part 带回时，签名放在第一个上）
func (lead *leadingTextSignature) match(parts []aistudio.Part) int {
	last := len(parts) - 1
	if sha256.Sum256([]byte(strings.TrimSpace(parts[last].Text))) == lead.digest {
		return last
	}
	var joined strings.Builder
	for _, part := range parts {
		joined.WriteString(part.Text)
	}
	if last > 0 && sha256.Sum256([]byte(strings.TrimSpace(joined.String()))) == lead.digest {
		return 0
	}
	return -1
}

// 图片签名的请求说明（docs/logging.md “API 请求”一节）：只写个数，不写签名与内容
const (
	imageSignatureRestoredNote = "已给模型历史里的图片还原本服务登记的思考签名"
	imageSignatureMissingNote  = "模型历史里有图片或图片前的文字没有带回思考签名，本服务也还原不到，照原样发送（官方说明多轮改图要带回签名，上游可能因此拒绝）"
)

// imageSignatureNote 返回一次还原的请求说明，complete 为没有还原不到的；没有要写的时为空串
func imageSignatureNote(result imageSignatureRestore) (note string, complete bool) {
	complete = result.unknown+result.unsigned+result.edited == 0
	if complete && result.images+result.texts == 0 {
		return "", true
	}
	parts := []string{imageSignatureMissingNote}
	if complete {
		parts[0] = imageSignatureRestoredNote
	}
	for _, item := range []struct {
		format string
		count  int
	}{
		{"没有登记的图片=%d（不是这个模型经本服务生成的、图片内容变了、服务重启过，或登记已淘汰）", result.unknown},
		{"生成时上游没有给签名的图片=%d", result.unsigned},
		{"与生成时不同的图片前文字=%d", result.edited},
		{"还原的图片=%d", result.images},
		{"还原的图片前文字=%d", result.texts},
	} {
		if item.count > 0 {
			parts = append(parts, fmt.Sprintf(item.format, item.count))
		}
	}
	return strings.Join(parts, " | "), complete
}
