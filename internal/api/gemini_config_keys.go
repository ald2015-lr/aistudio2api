package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// 官方 Gemini API 按 proto3 JSON 的规则读请求：每个字段写 camelCase 名还是 snake_case 原名都接受，逐个字段算，同一个对象里可以混用。
// LiteLLM 的 Gemini 渠道就是混着发的：generationConfig 里 max_output_tokens、top_p 与 thinkingConfig 写在一起（见 testdata/gemini_litellm_request.json）。
// 原先只有整个对象写成 generation_config 时才统一键名，混着写的 snake_case 键全部悄悄丢掉。这里把 generationConfig 的键名统一成 camelCase 再解码；
// 没有 snake_case 键的请求原文不动，解码结果与报错文案都与原先相同。

// configReader 把 generationConfig 这类小对象读成树，键名统一成 camelCase；renamed 记录有没有改过键名
type configReader struct {
	decoder *json.Decoder
	renamed bool
}

// readConfig 读出 raw 的树；对象为 map[string]any，用户自己写的 Schema 为 json.RawMessage（内容与属性顺序都不动）
func readConfig(raw json.RawMessage) (value any, renamed bool, err error) {
	reader := configReader{decoder: json.NewDecoder(bytes.NewReader(raw))}
	reader.decoder.UseNumber()
	value, err = reader.value()
	return value, reader.renamed, err
}

func (reader *configReader) value() (any, error) {
	token, err := reader.decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		return reader.object()
	case json.Delim('['):
		items := []any{}
		for reader.decoder.More() {
			item, err := reader.value()
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		_, err := reader.decoder.Token()
		return items, err
	}
	return token, nil
}

// object 读对象里 { 之后的部分：两种写法的字段先分开放，读完再合并，结果与书写顺序无关
func (reader *configReader) object() (any, error) {
	camel, snake := map[string]any{}, map[string]any{}
	for reader.decoder.More() {
		token, err := reader.decoder.Token()
		if err != nil {
			return nil, err
		}
		key, _ := token.(string)
		name, fields := key, camel
		// 以下划线开头的（如 _responseJsonSchema）不是 snake_case 写法，不改名，generationConfig 里照旧当作不认识的字段忽略
		if strings.Contains(key, "_") && key[0] != '_' {
			name, fields = snakeToCamel(key), snake
			reader.renamed = true
		}
		var value any
		if userSchemaKey(name) {
			var schema json.RawMessage
			err = reader.decoder.Decode(&schema)
			value = schema
		} else {
			value, err = reader.value()
		}
		if err != nil {
			return nil, err
		}
		fields[name] = value
	}
	_, err := reader.decoder.Token()
	return mergeConfig(camel, snake), err
}

// mergeConfig 把 snake_case 写法的字段并进 camelCase 写法的：两边都写了同一个字段时以 camelCase 为准（写成 null 或空字符串算没写），
// 两边都是对象时（如 thinkingConfig 与 thinking_config）继续逐个字段合并。Schema 是整个一份，不合并
func mergeConfig(camel map[string]any, snake map[string]any) map[string]any {
	for name, value := range snake {
		existing := camel[name]
		if raw, ok := existing.(json.RawMessage); existing == nil || existing == "" || ok && !geminiRawObjectPresent(raw) {
			camel[name] = value
			continue
		}
		left, leftOK := existing.(map[string]any)
		right, rightOK := value.(map[string]any)
		if leftOK && rightOK {
			camel[name] = mergeConfig(left, right)
		}
	}
	return camel
}

// userSchemaKey 判断字段的内容是不是用户自己写的 JSON Schema（结构化输出的 responseSchema、responseJsonSchema 与 responseFormat.text.schema）：
// 里面的键是用户定义的属性名，不能改。解码时字段名不分大小写，这里同样不分；带下划线前缀的 _responseJsonSchema 也算
func userSchemaKey(name string) bool {
	name = strings.TrimPrefix(name, "_")
	return strings.EqualFold(name, "responseSchema") || strings.EqualFold(name, "responseJsonSchema") || strings.EqualFold(name, "schema")
}

// encodeConfig 把树写回 JSON；不转义 <、>、&，Schema 里的这些字符保持客户端的写法
func encodeConfig(value any) (json.RawMessage, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(value)
	return buffer.Bytes(), err
}

// camelizeConfig 把 raw 里的 snake_case 键名统一成 camelCase；没有这类键时原样返回
func camelizeConfig(raw json.RawMessage) (json.RawMessage, error) {
	value, renamed, err := readConfig(raw)
	if err != nil || !renamed {
		return raw, err
	}
	return encodeConfig(value)
}

// decodeGenerationConfig 解码本条与各层包装（generateContentRequest、requests）里的 generationConfig；path 为外面各层包装的字段名，只用于报错
func (request *geminiRequest) decodeGenerationConfig(path ...string) error {
	if len(request.GenerationConfigRaw) > 0 {
		raw, err := camelizeConfig(request.GenerationConfigRaw)
		if err != nil {
			return err
		}
		if request.GenerationConfig, err = decodeGeminiConfig(raw, path); err != nil {
			return err
		}
	}
	if request.GenerateContentRequest != nil {
		if err := request.GenerateContentRequest.decodeGenerationConfig(append(path, "generateContentRequest")...); err != nil {
			return err
		}
	}
	for index := range request.Requests {
		if err := request.Requests[index].decodeGenerationConfig(append(path, "requests")...); err != nil {
			return err
		}
	}
	return nil
}

// decodeGeminiConfig 解码键名已统一的 generationConfig。类型不对时的报错文案带 Go 结构体名与字段路径，所以用同名的局部类型包一层再解码，
// 文案与字段直接写在 geminiRequest 里解码时逐字节相同
func decodeGeminiConfig(raw json.RawMessage, path []string) (geminiGenerationConfig, error) {
	type geminiRequest struct {
		GenerationConfig geminiGenerationConfig `json:"generationConfig"`
	}
	var request geminiRequest
	err := json.Unmarshal(slices.Concat([]byte(`{"generationConfig":`), raw, []byte(`}`)), &request)
	var mismatch *json.UnmarshalTypeError
	if errors.As(err, &mismatch) {
		mismatch.Field = strings.Join(append(path, mismatch.Field), ".")
	}
	return request.GenerationConfig, err
}

// mergeGenerationConfigSnake 处理 generationConfig 与 generation_config 都写了的请求：逐个字段合并，同一个字段两边都写时以 generationConfig 为准
func (request *geminiRequest) mergeGenerationConfigSnake() error {
	value, _, err := readConfig(request.GenerationConfigRaw)
	if err != nil {
		return err
	}
	other, _, err := readConfig(request.GenerationConfigSnake)
	if err != nil {
		return err
	}
	camel, camelOK := value.(map[string]any)
	snake, snakeOK := other.(map[string]any)
	if !camelOK || !snakeOK {
		return nil
	}
	raw, err := encodeConfig(mergeConfig(camel, snake))
	if err != nil {
		return err
	}
	request.GenerationConfig, err = decodeGeminiConfig(raw, nil)
	return err
}
