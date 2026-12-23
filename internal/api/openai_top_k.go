package api

import (
	"encoding/json"
	"fmt"
	"math"
)

// openAITopK 为 OpenAI Chat 与 Responses 请求顶层的 top_k。OpenAI 没有这个参数，本服务作为扩展字段接受，与 Anthropic 的 top_k、Gemini 的 topK 一样发给上游；
// 40.0 这样值为整数的小数照整数算。其他写法（负数、带小数的数、字符串等）按没写处理、在请求日志写一行说明，不返回 400：这两个入口原先一直忽略
// top_k，按别家兼容服务写的客户端用 -1 表示不限，返回 400 会让它们的每个请求都失败
type openAITopK struct {
	value *int
	// ignored 为写了却没采用的值（写进说明的写法），空为没有
	ignored string
}

// UnmarshalJSON 读出 top_k，不返回错误（整个请求体不是合法 JSON 时由外层报错，走不到这里）
func (topK *openAITopK) UnmarshalJSON(data []byte) error {
	*topK = openAITopK{}
	var decoded any
	err := json.Unmarshal(data, &decoded)
	number, ok := decoded.(float64)
	switch {
	case err != nil:
		// 语法外层已经检查过，这里只会是大到放不下的数
		topK.ignored = "超出范围"
	case decoded == nil:
	case !ok:
		// 不把客户端写的内容放进日志
		topK.ignored = "不是数字"
	case number < 0 || number > math.MaxInt32 || number != math.Trunc(number):
		topK.ignored = fmt.Sprintf("%g 不是可用的非负整数", number)
	default:
		value := int(number)
		topK.value = &value
	}
	return nil
}

// notes 返回 top_k 没有采用时写进请求日志的说明（INFO，这类客户端每个请求都带）
func (topK openAITopK) notes() []string {
	if topK.ignored == "" {
		return nil
	}
	return []string{fmt.Sprintf("请求里的 top_k %s，已忽略，按模型目录的默认值", topK.ignored)}
}
