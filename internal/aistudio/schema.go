package aistudio

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
)

var schemaTypeCodes = map[string]int64{
	"string":  1,
	"number":  2,
	"integer": 3,
	"boolean": 4,
	"array":   5,
	"object":  6,
}

// maxSchemaDepth 为 JSON Schema 的最大嵌套层数；实际工具 schema 很少超过十几层
const maxSchemaDepth = 64

// maxSchemaBytes 为单个 JSON Schema 的大小上限
const maxSchemaBytes = 1 << 20

// schemaLimitError 表示 schema 超过大小或嵌套上限：这类 schema 不做降级编码，直接拒绝
type schemaLimitError struct {
	message string
}

func (e *schemaLimitError) Error() string { return e.message }

func isSchemaLimitError(err error) bool {
	var limit *schemaLimitError
	return errors.As(err, &limit)
}

// schemaNotes 为一次 Schema 编码的选项与记录。
//
// legacy 为真时按改前（v0.3.18/v0.3.19 评估的第 4 项之前）的接受字段编码：unwiredSchemaKeywords 照旧当作不接受的字段报错，
// 调用方据此降级，结果与改前逐字节相同。为假时这些字段不写进线格式（与 exclusiveMinimum 相同），并记下 unwired，
// 调用方据此把完整 Schema 附在说明里：记下的位置正是改前报错的位置（编码器实际走到的节点，含 false 等任何取值），
// 改前降级（附完整 Schema）的函数现在照样附上，说明不变。
//
// degradedBefore 表示改前整个降级的 Schema（调用方内联过，或编码中记下了 unwired）：改前发出去的只有层级与类型、没有 not，
// 现在精确编码，not 之内被省略的约束（schemaDroppedConstraints、值为 false、删去不发的属性与 normalizeNot 报告的放宽）算放宽
// （见 encodeSchemaNodeIn 的 widened），不把它取反成一律禁止（not:{"type":"integer","multipleOf":2} 省略 multipleOf 后发出去成了
// “不能是整数”）。改前就精确编码的 Schema 不受影响，not 里的 exclusiveMinimum 等照旧省略、not 照旧发出，线格式与改前相同
type schemaNotes struct {
	legacy         bool
	unwired        bool
	degradedBefore bool
}

// unwiredSchemaKeywords 为 Playground 线格式没有对应字段、编码时省略的关键字。改前不接受，整个 Schema 降级为层级与类型
var unwiredSchemaKeywords = map[string]bool{
	"exclusiveMaximum": true, "uniqueItems": true, "multipleOf": true, "examples": true,
	"deprecated": true, "readOnly": true, "writeOnly": true,
}

// schemaDroppedConstraints 为接受但不写进线格式、会限制取值的字段（unwiredSchemaKeywords 里的三个校验字段与原先就省略的约束；
// prefixItems 最多变成 items 的 anyOf）。出现即算（与 unwired 相同，不看取值）
var schemaDroppedConstraints = []string{
	"exclusiveMaximum", "uniqueItems", "multipleOf", "exclusiveMinimum", "additionalProperties", "propertyNames", "prefixItems",
}

// encodeJSONSchema 把 JSON Schema 转换为 AI Studio 的 Schema 数组（unwiredSchemaKeywords 不写进线格式，不记录）
func encodeJSONSchema(raw json.RawMessage) ([]any, error) {
	return encodeJSONSchemaNotes(raw, &schemaNotes{})
}

// encodeJSONSchemaNotes 同 encodeJSONSchema，按 notes.legacy 选择接受的字段，并在 notes 里记下省略了 unwiredSchemaKeywords。
// 记下 unwired 时这个 Schema 改前整个降级：置 notes.degradedBefore 再编码一次（not 之内省略的约束算放宽，见 schemaNotes）
func encodeJSONSchemaNotes(raw json.RawMessage, notes *schemaNotes) ([]any, error) {
	if len(raw) > maxSchemaBytes {
		return nil, &schemaLimitError{message: fmt.Sprintf("schema 超过 %d 字节上限", maxSchemaBytes)}
	}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		raw = json.RawMessage(emptyFunctionParameters)
	}
	wire, _, err := encodeSchemaNodeIn(raw, 0, false, notes)
	if err == nil && notes.unwired && !notes.degradedBefore {
		notes.degradedBefore = true
		wire, _, err = encodeSchemaNodeIn(raw, 0, false, notes)
	}
	return wire, err
}

// encodeSchemaNodeIn 转换一个 schema 节点。negated 表示该节点处在 not 之内（奇数层 not）：这里的约束被取反，放宽它等于收紧外层。
//
// widened 表示编码结果比原 Schema 放宽了（某个 enum 只有空串，去掉后整个 enum 不写，变成该类型的任意值；notes.degradedBefore 时
// 另有省略的约束 schemaDroppedConstraints、值为 false、删去不发的属性与 normalizeNot 报告的放宽），沿 items、properties、allOf 向上传：
//   - not 之内的 anyOf 分支放宽时去掉这个分支（并集变小，取反后只会少排除）；分支全部去掉时整个节点算放宽。
//     oneOf 要求恰好一个分支成立，去掉分支后同时满足两个分支的值反而被 not 排除，并集变小的道理只对 anyOf 成立：
//     notes.degradedBefore 时 oneOf 的分支放宽即整个节点放宽（删除外层的 not）；否则照改前去掉这个分支（改前就这样处理
//     空串 enum 的分支，没有触发条件的 Schema 线格式与改前相同）
//   - not 的子 Schema 放宽时删除这个 not（宁可放宽，不能把“不能为空串”反转成“一律禁止”），节点算放宽；本节点已在 not 之内时保留
//
// notes 见 schemaNotes，原样传给子节点
func encodeSchemaNodeIn(raw json.RawMessage, depth int, negated bool, notes *schemaNotes) (_ []any, widened bool, _ error) {
	if depth > maxSchemaDepth {
		return nil, false, &schemaLimitError{message: fmt.Sprintf("schema 嵌套超过 %d 层", maxSchemaDepth)}
	}
	var schema map[string]json.RawMessage
	if err := json.Unmarshal(raw, &schema); err != nil || schema == nil {
		return nil, false, fmt.Errorf("schema 必须是 JSON object")
	}
	cleanNullFields(schema)
	canonicalSchemaIntegers(schema)
	notNormalizedWider, err := normalizeNot(schema)
	if err != nil {
		return nil, false, err
	}
	if notNormalizedWider && notes.degradedBefore {
		// 删去或少排除了 not（not:true、not:{} 本应禁止所有值；排除的空串没能改写为 minLength）：改前整个降级的 Schema 里算放宽，
		// 本节点在 not 之内时删除外层的 not。改前就精确编码的 Schema 照旧
		widened = true
	}
	if err := normalizeBooleanItems(schema); err != nil {
		return nil, false, err
	}
	if err := normalizeConstAndMetadata(schema); err != nil {
		return nil, false, err
	}
	if err := normalizeNullableVariants(schema); err != nil {
		return nil, false, err
	}
	if err := normalizeImplicitType(schema); err != nil {
		return nil, false, err
	}
	allowed := map[string]bool{
		"type": true, "format": true, "description": true, "nullable": true,
		"enum": true, "items": true, "properties": true, "required": true,
		"minItems": true, "maxItems": true, "minProperties": true, "maxProperties": true,
		"minimum": true, "maximum": true, "minLength": true, "maxLength": true,
		"pattern": true, "example": true, "oneOf": true, "anyOf": true,
		"allOf": true, "not": true, "propertyOrdering": true,
		"$schema": true, "additionalProperties": true, "default": true, "exclusiveMinimum": true,
		"propertyNames": true, "prefixItems": true,
	}
	for name := range schema {
		if allowed[name] {
			continue
		}
		if unwiredSchemaKeywords[name] && !notes.legacy {
			notes.unwired = true
			continue
		}
		return nil, false, &UnverifiedProtocolError{Feature: "JSON schema 字段 " + name}
	}
	if notes.degradedBefore {
		for _, name := range schemaDroppedConstraints {
			if _, ok := schema[name]; ok {
				widened = true
			}
		}
	}
	typeName, err := schemaType(schema)
	if err != nil {
		return nil, false, err
	}
	typeName = strings.ToLower(typeName)
	typeCode, ok := schemaTypeCodes[typeName]
	if !ok {
		return nil, false, fmt.Errorf("未知 schema.type %q", typeName)
	}
	wire := []any{typeCode}
	if value, ok := schema["format"]; ok {
		format, err := schemaString(value, "format")
		if err != nil {
			return nil, false, err
		}
		wire = setWireField(wire, 1, format)
	}
	if value, ok := schema["description"]; ok {
		description, err := schemaString(value, "description")
		if err != nil {
			return nil, false, err
		}
		wire = setWireField(wire, 2, description)
	}
	if value, ok := schema["nullable"]; ok {
		var nullable bool
		if err := json.Unmarshal(value, &nullable); err != nil {
			return nil, false, fmt.Errorf("schema.nullable 必须是布尔值")
		}
		wire = setWireField(wire, 3, nullable)
	}
	if value, ok := schema["enum"]; ok {
		values, err := schemaStrings(value, "enum")
		if err != nil {
			return nil, false, err
		}
		// 官网拒收 enum 里的空串（整单 400 “Request contains an invalid argument.”）：去掉空串，去完为空时不写 enum；
		// 完整 Schema 由调用方附在说明里（见 schemaHasEmptyEnum）
		if values = slices.DeleteFunc(values, func(value string) bool { return value == "" }); len(values) > 0 {
			wire = setWireField(wire, 4, values)
		} else {
			widened = true
		}
	}
	if value, ok := schema["items"]; ok {
		items, itemsWidened, err := encodeSchemaNodeIn(value, depth+1, negated, notes)
		if err != nil {
			return nil, false, fmt.Errorf("schema.items: %w", err)
		}
		widened = widened || itemsWidened
		wire = setWireField(wire, 5, items)
	}
	// 整数字段已由 canonicalSchemaIntegers 规范为整数字面量
	for _, field := range []struct {
		name  string
		index int
	}{
		{name: "minItems", index: 21},
		{name: "maxItems", index: 20},
		{name: "minProperties", index: 8},
		{name: "maxProperties", index: 9},
		{name: "minLength", index: 12},
		{name: "maxLength", index: 13},
	} {
		if value, ok := schema[field.name]; ok {
			integer, err := schemaInteger(value, field.name)
			if err != nil {
				return nil, false, err
			}
			wire = setWireField(wire, field.index, integer)
		}
	}
	if value, ok := schema["properties"]; ok {
		var properties map[string]json.RawMessage
		if err := json.Unmarshal(value, &properties); err != nil || properties == nil {
			return nil, false, fmt.Errorf("schema.properties 必须是 JSON object")
		}
		if removed := normalizeBooleanProperties(properties); len(removed) > 0 {
			// 值为 false 的属性（不能出现）删去不发，同样是省略的约束：改前整个降级的 Schema 里算放宽（not:{"properties":{"a":false}}
			// 删去后发出去成了“不能是 object”）。改前就精确编码的 Schema 照旧
			if notes.degradedBefore {
				widened = true
			}
			if err := dropRequired(schema, removed); err != nil {
				return nil, false, err
			}
		}
		names := make([]string, 0, len(properties))
		for name := range properties {
			names = append(names, name)
		}
		sort.Strings(names)
		entries := make([]any, 0, len(names))
		for _, name := range names {
			property, propertyWidened, err := encodeSchemaNodeIn(properties[name], depth+1, negated, notes)
			if err != nil {
				return nil, false, fmt.Errorf("schema.properties.%s: %w", name, err)
			}
			widened = widened || propertyWidened
			entries = append(entries, []any{name, property})
		}
		if len(entries) > 0 {
			wire = setWireField(wire, 6, entries)
		}
	}
	if value, ok := schema["required"]; ok {
		required, err := schemaStrings(value, "required")
		if err != nil {
			return nil, false, err
		}
		wire = setWireField(wire, 7, required)
	}
	for _, field := range []struct {
		name  string
		index int
	}{
		{name: "minimum", index: 10},
		{name: "maximum", index: 11},
	} {
		if value, ok := schema[field.name]; ok {
			number, err := schemaNumber(value, field.name)
			if err != nil {
				return nil, false, err
			}
			wire = setWireField(wire, field.index, number)
		}
	}
	if value, ok := schema["pattern"]; ok {
		pattern, err := schemaString(value, "pattern")
		if err != nil {
			return nil, false, err
		}
		wire = setWireField(wire, 14, pattern)
	}
	if value, ok := schema["example"]; ok {
		var example any
		if err := json.Unmarshal(value, &example); err != nil {
			return nil, false, fmt.Errorf("schema.example 必须是 JSON value")
		}
		wire = setWireField(wire, 15, encodeWireValue(example))
	}
	for _, field := range []struct {
		name  string
		index int
	}{
		{name: "oneOf", index: 16},
		{name: "anyOf", index: 17},
		{name: "allOf", index: 18},
	} {
		if value, ok := schema[field.name]; ok {
			// not 之内的 anyOf 去掉放宽的分支；oneOf 只在改前没有整个降级时去掉（见上）；allOf 的分支放宽时整个节点放宽
			dropWidened := negated && (field.name == "anyOf" || field.name == "oneOf" && !notes.degradedBefore)
			variants, variantsWidened, err := encodeSchemaVariants(value, field.name, depth+1, negated, dropWidened, notes)
			if err != nil {
				return nil, false, err
			}
			widened = widened || variantsWidened
			if len(variants) > 0 {
				wire = setWireField(wire, field.index, variants)
			}
		}
	}
	if value, ok := schema["not"]; ok {
		notSchema, notWidened, err := encodeSchemaNodeIn(value, depth+1, !negated, notes)
		if err != nil {
			return nil, false, fmt.Errorf("schema.not: %w", err)
		}
		if notWidened && !negated {
			// 取反的子 Schema 被放宽（例如 not:{"anyOf":[{"const":""}]} 去掉空串后只剩 string）：发出去就成了“不能是字符串”，删除这个 not。
			// 本节点已在 not 之内时，子 Schema 放宽只会让本节点更窄、外层少排除，照常保留
			widened = true
		} else {
			wire = setWireField(wire, 19, notSchema)
		}
	}
	if value, ok := schema["propertyOrdering"]; ok {
		ordering, err := schemaStrings(value, "propertyOrdering")
		if err != nil {
			return nil, false, err
		}
		wire = setWireField(wire, 22, ordering)
	}
	return wire, widened, nil
}

// normalizeNullableVariants 将 JSON Schema null 联合映射为 AI Studio nullable
func normalizeNullableVariants(schema map[string]json.RawMessage) error {
	if raw, ok := schema["type"]; ok {
		var typeName string
		if err := json.Unmarshal(raw, &typeName); err != nil {
			var typeNames []string
			if arrayErr := json.Unmarshal(raw, &typeNames); arrayErr != nil || len(typeNames) == 0 {
				return fmt.Errorf("schema.type 必须是字符串或字符串数组")
			}
			nonNull := make([]string, 0, len(typeNames))
			nullable := false
			for _, name := range typeNames {
				if strings.EqualFold(name, "null") {
					nullable = true
					continue
				}
				nonNull = append(nonNull, name)
			}
			if len(nonNull) == 0 {
				return fmt.Errorf("schema.type 必须包含非 null 类型")
			}
			encodedType, marshalErr := json.Marshal(nonNull[0])
			if marshalErr != nil {
				return marshalErr
			}
			schema["type"] = encodedType
			if len(nonNull) > 1 {
				variants := make([]map[string]string, 0, len(nonNull))
				for _, name := range nonNull {
					variants = append(variants, map[string]string{"type": name})
				}
				encodedVariants, marshalErr := json.Marshal(variants)
				if marshalErr != nil {
					return marshalErr
				}
				schema["anyOf"] = encodedVariants
			}
			if nullable {
				schema["nullable"] = json.RawMessage("true")
			}
		}
	}
	for _, name := range []string{"anyOf", "oneOf"} {
		raw, ok := schema[name]
		if !ok {
			continue
		}
		var variants []json.RawMessage
		if err := json.Unmarshal(raw, &variants); err != nil {
			return fmt.Errorf("schema.%s 必须是 JSON object 数组", name)
		}
		filtered := variants[:0]
		nullable := false
		for _, variant := range variants {
			var value map[string]json.RawMessage
			if err := json.Unmarshal(variant, &value); err != nil || value == nil {
				return fmt.Errorf("schema.%s 必须是 JSON object 数组", name)
			}
			typeValue, exists := value["type"]
			if exists {
				typeName, err := schemaString(typeValue, "type")
				if err != nil {
					return err
				}
				if strings.EqualFold(typeName, "null") {
					nullable = true
					continue
				}
			}
			filtered = append(filtered, variant)
		}
		if !nullable {
			continue
		}
		if len(filtered) == 0 {
			return fmt.Errorf("schema.%s 必须包含非 null 类型", name)
		}
		encoded, err := json.Marshal(filtered)
		if err != nil {
			return err
		}
		schema[name] = encoded
		schema["nullable"] = json.RawMessage("true")
	}
	return nil
}

// normalizeConstAndMetadata 将当前节点及其直接组合子节点（anyOf、oneOf、allOf）的字符串常量和说明字段
// 转换为可发送结构。
//
// 只处理一层：后续的 nullable 与隐式类型规范化只检查直接子节点的 type；更深的子节点在各自编码时再规范化。
// 原先这里递归规范化整棵子树，而每个子节点编码时又再递归一次，嵌套 anyOf 的耗时随层数按立方增长，
// 几 KB 的工具 schema 就要数十秒 CPU
func normalizeConstAndMetadata(schema map[string]json.RawMessage) error {
	if err := normalizeSchemaConst(schema); err != nil {
		return err
	}
	for _, name := range []string{"anyOf", "oneOf", "allOf"} {
		raw, ok := schema[name]
		if !ok {
			continue
		}
		var variants []json.RawMessage
		if err := json.Unmarshal(raw, &variants); err != nil {
			return fmt.Errorf("schema.%s 必须是 JSON object 数组", name)
		}
		for index, variant := range variants {
			var subSchema map[string]json.RawMessage
			if err := json.Unmarshal(variant, &subSchema); err != nil || subSchema == nil {
				return fmt.Errorf("schema.%s 必须是 JSON object 数组", name)
			}
			if err := normalizeSchemaConst(subSchema); err != nil {
				return fmt.Errorf("schema.%s[%d]: %w", name, index, err)
			}
			encoded, err := json.Marshal(subSchema)
			if err != nil {
				return err
			}
			variants[index] = encoded
		}
		encoded, err := json.Marshal(variants)
		if err != nil {
			return err
		}
		schema[name] = encoded
	}
	return nil
}

// normalizeSchemaConst 删除说明字段与 TYPE_UNSPECIFIED 类型，并把字符串 const 转换为单值 enum
func normalizeSchemaConst(schema map[string]json.RawMessage) error {
	delete(schema, "title")
	delete(schema, "$id")
	delete(schema, "$comment")
	// Gemini SDK 把未设置的 type 写成枚举零值 TYPE_UNSPECIFIED（原先报"未知 schema.type"，工具参数被降级编码）：
	// 按没有声明 type 处理，由 normalizeImplicitType 推断。组合子节点在这里一并去掉，推断时不会借用这个值
	if isUnspecifiedSchemaType(schema["type"]) {
		delete(schema, "type")
	}
	raw, ok := schema["const"]
	if !ok {
		return nil
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return fmt.Errorf("schema.const 必须是字符串")
	}
	value, ok := decoded.(string)
	if !ok {
		return fmt.Errorf("schema.const 只支持字符串")
	}
	if rawType, exists := schema["type"]; exists {
		typeName, err := schemaString(rawType, "type")
		if err != nil || !strings.EqualFold(typeName, "string") {
			return fmt.Errorf("schema.const 只支持 string 类型")
		}
	} else {
		schema["type"] = json.RawMessage(`"string"`)
	}
	enum, err := json.Marshal([]string{value})
	if err != nil {
		return err
	}
	schema["enum"] = enum
	delete(schema, "const")
	return nil
}

// normalizeImplicitType 为未声明类型的节点和缺少元素定义的数组补齐 AI Studio 必需的字段
func normalizeImplicitType(schema map[string]json.RawMessage) error {
	if _, ok := schema["type"]; !ok {
		var typed map[string]json.RawMessage
		for _, name := range []string{"anyOf", "oneOf", "allOf"} {
			var variants []map[string]json.RawMessage
			if raw, ok := schema[name]; ok && json.Unmarshal(raw, &variants) == nil {
				for _, variant := range variants {
					if _, ok := variant["type"]; ok && typed == nil {
						typed = variant
					}
				}
			}
		}
		switch {
		case schema["properties"] != nil:
			schema["type"] = json.RawMessage(`"object"`)
		case schema["items"] != nil || schema["prefixItems"] != nil:
			schema["type"] = json.RawMessage(`"array"`)
		default:
			schema["type"] = json.RawMessage(`"string"`)
		}
		if typed != nil {
			schema["type"] = typed["type"]
			if items, ok := typed["items"]; ok && schema["items"] == nil {
				schema["items"] = items
			}
		}
	}
	var typeName string
	if json.Unmarshal(schema["type"], &typeName) != nil || !strings.EqualFold(typeName, "array") || schema["items"] != nil {
		return nil
	}
	schema["items"] = json.RawMessage(`{"type":"string"}`)
	var prefix []map[string]json.RawMessage
	if raw, ok := schema["prefixItems"]; ok && json.Unmarshal(raw, &prefix) == nil {
		typed := make([]map[string]json.RawMessage, 0, len(prefix))
		for _, item := range prefix {
			if _, ok := item["type"]; ok {
				typed = append(typed, item)
			}
		}
		if len(typed) > 0 {
			encoded, err := json.Marshal(map[string]any{"anyOf": typed})
			if err != nil {
				return err
			}
			schema["items"] = encoded
		}
	}
	return nil
}

func schemaType(schema map[string]json.RawMessage) (string, error) {
	if value, ok := schema["type"]; ok {
		typeName, err := schemaString(value, "type")
		if err != nil || typeName == "" {
			return "", fmt.Errorf("schema.type 必须是字符串")
		}
		return typeName, nil
	}
	for _, name := range []string{"anyOf", "oneOf", "allOf"} {
		value, ok := schema[name]
		if !ok {
			continue
		}
		var variants []map[string]json.RawMessage
		if err := json.Unmarshal(value, &variants); err != nil {
			return "", fmt.Errorf("schema.%s 必须是 JSON object 数组", name)
		}
		for _, variant := range variants {
			if typeValue, exists := variant["type"]; exists {
				return schemaString(typeValue, "type")
			}
		}
	}
	return "", fmt.Errorf("schema.type 必须是字符串")
}

// schemaIntegerFields 为取值必须是非负整数的 Schema 字段
var schemaIntegerFields = []string{"minItems", "maxItems", "minProperties", "maxProperties", "minLength", "maxLength"}

// canonicalSchemaIntegers 把整数字段的字符串写法（"5"）与零小数写法（5.0）改写为整数字面量。
// @google/genai 等 SDK 把 int64 字段序列化为字符串，原先 schemaInteger 解析失败，整个 Schema 被降级编码
func canonicalSchemaIntegers(schema map[string]json.RawMessage) {
	for _, name := range schemaIntegerFields {
		if value, ok := schema[name]; ok {
			schema[name] = canonicalSchemaInteger(value)
		}
	}
}

// canonicalSchemaInteger 返回整数的规范字面量；不是整数（含有小数、超过 2^53 的浮点写法、非数字字符串）时原样返回，
// 由 schemaInteger 照常报错
func canonicalSchemaInteger(raw json.RawMessage) json.RawMessage {
	value := string(bytes.TrimSpace(raw))
	var text string
	if json.Unmarshal(raw, &text) == nil {
		value = strings.TrimSpace(text)
	}
	if integer, err := strconv.ParseInt(value, 10, 64); err == nil {
		return json.RawMessage(strconv.FormatInt(integer, 10))
	}
	number, err := strconv.ParseFloat(value, 64)
	if err != nil || number != math.Trunc(number) || math.Abs(number) > 1<<53 {
		return raw
	}
	return json.RawMessage(strconv.FormatInt(int64(number), 10))
}

// isUnspecifiedSchemaType 判断 type 是否为 Gemini 枚举零值 TYPE_UNSPECIFIED（不区分大小写）
func isUnspecifiedSchemaType(raw json.RawMessage) bool {
	var typeName string
	return len(raw) > 0 && json.Unmarshal(raw, &typeName) == nil && strings.EqualFold(strings.TrimSpace(typeName), "TYPE_UNSPECIFIED")
}

func schemaInteger(raw json.RawMessage, name string) (int64, error) {
	value, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || value < 0 {
		return 0, fmt.Errorf("schema.%s 必须是非负整数", name)
	}
	return value, nil
}

// schemaNumber 解析 minimum、maximum。也接受写成字符串的数字（"1"、" 1.5 "，与上游 Mag1cFall/AIStudio2API c77dd89 相同）：
// @google/genai 等 SDK 把数值序列化为字符串，原先解析失败，降级编码同样带着这个字符串，函数声明编码失败、整个请求失败。
// 不是数字的字符串与 NaN、Inf 照旧报错
func schemaNumber(raw json.RawMessage, name string) (float64, error) {
	text := string(raw)
	var quoted string
	if json.Unmarshal(raw, &quoted) == nil {
		text = strings.TrimSpace(quoted)
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, fmt.Errorf("schema.%s 必须是数字", name)
	}
	return value, nil
}

// encodeSchemaVariants 转换 anyOf、oneOf、allOf 的各分支。dropWidened 时去掉放宽了的分支，分支全部去掉才算放宽；
// 否则任一分支放宽即算放宽
func encodeSchemaVariants(raw json.RawMessage, name string, depth int, negated bool, dropWidened bool, notes *schemaNotes) ([]any, bool, error) {
	var variants []json.RawMessage
	if err := json.Unmarshal(raw, &variants); err != nil {
		return nil, false, fmt.Errorf("schema.%s 必须是 JSON object 数组", name)
	}
	encoded := make([]any, 0, len(variants))
	widened := false
	for index, variant := range variants {
		wire, variantWidened, err := encodeSchemaNodeIn(variant, depth, negated, notes)
		if err != nil {
			return nil, false, fmt.Errorf("schema.%s[%d]: %w", name, index, err)
		}
		if variantWidened && dropWidened {
			continue
		}
		widened = widened || variantWidened
		encoded = append(encoded, wire)
	}
	if dropWidened && len(variants) > 0 && len(encoded) == 0 {
		widened = true
	}
	return encoded, widened, nil
}

func schemaString(raw json.RawMessage, name string) (string, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("schema.%s 必须是字符串", name)
	}
	return value, nil
}

func schemaStrings(raw json.RawMessage, name string) ([]string, error) {
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("schema.%s 必须是字符串数组", name)
	}
	return values, nil
}

func setWireField(wire []any, index int, value any) []any {
	for len(wire) <= index {
		wire = append(wire, nil)
	}
	wire[index] = value
	return wire
}

// emptyFunctionParameters 为"没有参数"的函数参数 schema
const emptyFunctionParameters = `{"type":"object","properties":{}}`

// normalizeFunctionParameters 统一函数参数 schema 的各种写法：无参函数的 parameters 常被写成 null、{}、true，
// 原样转发时 Playground 编码报"schema 必须是 JSON object"，Build 通道被上游以 400 拒绝
// （schema at top-level must be a boolean or an object）。这些写法都按"没有参数的对象"处理；
// 被编码成 JSON 字符串的 schema 先解开
func normalizeFunctionParameters(raw json.RawMessage) json.RawMessage {
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, `"`) {
		var inner string
		if json.Unmarshal([]byte(trimmed), &inner) == nil {
			trimmed = strings.TrimSpace(inner)
		}
	}
	switch trimmed {
	case "", "null", "{}", "true", "false", `""`:
		return json.RawMessage(emptyFunctionParameters)
	}
	return json.RawMessage(trimmed)
}

// defineRequiredProperties 为 required 列出而 properties 没有定义的属性补上不限类型的定义 {}。
// MCP 与 agent 客户端常有这种写法，原样发出时上游以 property is not defined 拒绝整个请求；
// Playground、Build 与 strict 参数核对都用补齐后的 Schema，三处一致。
//
// 大小与嵌套检查在前：超过 maxSchemaBytes 的 Schema 原样返回，交给调用方按原有方式处理（Playground 拒绝、Build 原样发送）；
// 只处理 maxSchemaDepth 层以内的节点，更深的节点由编码时的嵌套检查拒绝。不需要补齐时返回原值，不重新编码
func defineRequiredProperties(raw json.RawMessage) json.RawMessage {
	if len(raw) > maxSchemaBytes || !bytes.Contains(raw, []byte(`"required"`)) {
		return raw
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	// 保留数值原文，重新编码时不改变 minimum、maximum 等取值的写法
	decoder.UseNumber()
	var schema any
	if decoder.Decode(&schema) != nil || decoder.More() {
		return raw
	}
	if !defineRequiredNode(schema, 0) {
		return raw
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		return raw
	}
	return encoded
}

// schemaRequiresUndefined 判断 Schema 里是否有 required 列出而 properties 没有定义的属性（位置同 defineRequiredNode，
// 连它不补的最深一层一起查）；无法解析时为假。内联与省略字段后的 Schema 发出去之前用它检查，见 tools.go
func schemaRequiresUndefined(raw json.RawMessage) bool {
	if !bytes.Contains(raw, []byte(`"required"`)) {
		return false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var schema any
	if decoder.Decode(&schema) != nil {
		return false
	}
	// defineRequiredNode 不补位于最大层数的节点（补上的定义会超过上限）；这里只看是否要补（改的是解码出的副本），从 -1 层算起，
	// 位于最大层数的节点一并查到
	return defineRequiredNode(schema, -1)
}

// defineRequiredNode 补齐一个节点及其子节点 required 中未定义的属性，返回是否修改；depth 为当前嵌套层数。
// 补上的定义比当前节点深一层，位于最大层数的节点不补，补齐不会让原本合规的 Schema 超过嵌套上限
func defineRequiredNode(value any, depth int) bool {
	schema, ok := value.(map[string]any)
	if !ok || depth >= maxSchemaDepth {
		return false
	}
	changed := false
	if required, ok := schema["required"].([]any); ok {
		properties, isObject := schema["properties"].(map[string]any)
		// properties 不是 object（写法错误）时不补，交给编码时报错；显式 null 按没有 properties 处理
		if isObject || schema["properties"] == nil {
			for _, item := range required {
				name, ok := item.(string)
				if !ok {
					continue
				}
				if _, defined := properties[name]; defined {
					continue
				}
				if properties == nil {
					properties = map[string]any{}
					schema["properties"] = properties
				}
				properties[name] = map[string]any{}
				changed = true
			}
		}
	}
	for key, child := range schema {
		switch key {
		case "properties", "$defs", "definitions":
			if children, ok := child.(map[string]any); ok {
				for _, nested := range children {
					changed = defineRequiredNode(nested, depth+1) || changed
				}
			}
		case "items", "additionalProperties", "not":
			changed = defineRequiredNode(child, depth+1) || changed
		case "anyOf", "oneOf", "allOf", "prefixItems":
			if children, ok := child.([]any); ok {
				for _, nested := range children {
					changed = defineRequiredNode(nested, depth+1) || changed
				}
			}
		}
	}
	return changed
}

// maxSchemaRefExpansions 为一个 Schema 中展开本地 $ref 的总次数上限
const maxSchemaRefExpansions = 500

// schemaMapKeywords、schemaNodeKeywords 与 schemaArrayKeywords 是值为子 Schema（映射、单节点或数组）的 JSON Schema 关键字，
// 展开 $ref 时只在这些位置递归（与原项目 v0.3.18/v0.3.19 相同）：default、examples、enum、const 等取值里的 $ref 与名为 $ref 的属性不动
var (
	schemaMapKeywords   = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"}
	schemaNodeKeywords  = []string{"items", "not", "additionalProperties", "contains", "if", "then", "else", "propertyNames", "unevaluatedProperties", "unevaluatedItems"}
	schemaArrayKeywords = []string{"anyOf", "oneOf", "allOf", "prefixItems"}
)

// schemaRefAnnotations 为可以与展开的 $ref 并列的注解关键字：展开时覆盖被引用定义的同名字段。
// $ref 旁有其他关键字（properties、type、required、nullable、items 等）时不展开：draft-07 忽略这些并列字段，2020-12 与 $ref 同时生效，
// 照原项目用并列字段覆盖定义会出现 properties 只剩并列的属性、required 却是定义的，上游以 property is not defined 拒绝整个请求
var schemaRefAnnotations = map[string]bool{
	"$schema": true, "$id": true, "$comment": true, "title": true, "description": true, "default": true,
	"example": true, "examples": true, "deprecated": true, "readOnly": true, "writeOnly": true,
}

// errSchemaRefBudget 表示展开超过次数、字节或层数上限：整个 Schema 不内联
var errSchemaRefBudget = errors.New("schema 的 $ref 展开超过上限")

// inlineSchemaRefs 把指向根 $defs 或 definitions 的本地 $ref（#/$defs/名称、#/definitions/名称，支持 ~1 与 ~0 转义）替换为被引用的定义，
// 返回替换后的 Schema 与是否内联（照原项目 v0.2.13 起的 inlineSchemaRefs，v0.3.18/v0.3.19 评估的第 4 项）。
//
// 与原项目不同：
//   - 只展开并列字段都是注解（schemaRefAnnotations）的 $ref，被引用的定义必须是 JSON object（true、false 不展开）；
//   - 展开次数（maxSchemaRefExpansions）、展开的定义累计字节（每个定义按编码后的大小计一次，合计不超过 maxSchemaBytes）与层数
//     （各关键字位置逐层计数，含展开进来的定义，任何节点不超过 maxSchemaDepth）任一超限时整个 Schema 不内联，返回原值
//     （原项目保留余下的 $ref）。结果因此与映射的遍历顺序无关。
//
// 循环引用只展开第一层，里层的 $ref 保留（与原项目相同）。外部引用、深层指针（#/$defs/A/properties/b）、# 与根以下的 $defs 不处理。
// 没有根 $defs、definitions（或不是 object，如 "$defs":null）、无法解析、后面还有数据、超过 maxSchemaBytes 时返回原值与 false
func inlineSchemaRefs(raw json.RawMessage) (json.RawMessage, bool) {
	if len(raw) > maxSchemaBytes || !bytes.Contains(raw, []byte(`"$defs"`)) && !bytes.Contains(raw, []byte(`"definitions"`)) {
		return raw, false
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	// 保留数值原文，重新编码时不改变 minimum、maximum 等取值的写法
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil {
		return raw, false
	}
	// 后面还有数据时原样返回，编码时照常报错。More 对多余的 } 与 ] 为假，要读到结尾才算
	if _, err := decoder.Token(); err != io.EOF {
		return raw, false
	}
	root, ok := value.(map[string]any)
	if !ok {
		return raw, false
	}
	resolver := schemaRefResolver{definitions: map[string]any{}, sizes: map[string]int{}}
	found := false
	for _, key := range []string{"$defs", "definitions"} {
		if entries, ok := root[key].(map[string]any); ok {
			found = true
			for name, definition := range entries {
				resolver.definitions["#/"+key+"/"+name] = definition
			}
		}
	}
	if !found {
		return raw, false
	}
	delete(root, "$defs")
	delete(root, "definitions")
	resolved, err := resolver.resolve(root, 0, nil)
	if err != nil {
		return raw, false
	}
	encoded, err := json.Marshal(resolved)
	if err != nil || len(encoded) > maxSchemaBytes {
		return raw, false
	}
	return encoded, true
}

// lookupSchemaRef 在本地定义表中查找 $ref，支持 JSON Pointer 的 ~1 与 ~0 转义
func lookupSchemaRef(ref string, definitions map[string]any) (any, bool) {
	if definition, ok := definitions[ref]; ok {
		return definition, true
	}
	if strings.Contains(ref, "~") {
		for _, prefix := range []string{"#/$defs/", "#/definitions/"} {
			if name, ok := strings.CutPrefix(ref, prefix); ok {
				unescaped := strings.NewReplacer("~1", "/", "~0", "~").Replace(name)
				if definition, ok := definitions[prefix+unescaped]; ok {
					return definition, true
				}
			}
		}
	}
	return nil, false
}

// schemaRefResolver 展开一个 Schema 的本地 $ref：definitions 为根定义表（键为 #/$defs/名称 等），sizes 为各定义编码后的字节数（每个只算一次），
// expansions、bytes 为已展开的次数与累计字节
type schemaRefResolver struct {
	definitions map[string]any
	sizes       map[string]int
	expansions  int
	bytes       int
}

// resolve 返回展开后的节点副本；depth 为节点的层数，active 为这条路径上正在展开的引用（循环引用到此为止）。
// 超过任一上限时返回 errSchemaRefBudget
func (r *schemaRefResolver) resolve(value any, depth int, active []string) (any, error) {
	if depth > maxSchemaDepth {
		return nil, errSchemaRefBudget
	}
	node, ok := value.(map[string]any)
	if !ok {
		return value, nil
	}
	if ref, ok := node["$ref"].(string); ok && schemaRefAnnotationsOnly(node) && !slices.Contains(active, ref) {
		if definition, ok := lookupSchemaRef(ref, r.definitions); ok {
			if target, ok := definition.(map[string]any); ok {
				if err := r.charge(ref, target); err != nil {
					return nil, err
				}
				expanded, err := r.resolve(target, depth, append(slices.Clip(active), ref))
				if err != nil {
					return nil, err
				}
				// 展开的结果是新建的 object：并列的注解覆盖定义的同名字段
				merged := expanded.(map[string]any)
				for key, item := range node {
					if key != "$ref" {
						merged[key] = item
					}
				}
				return merged, nil
			}
		}
	}
	return r.children(node, depth, active)
}

// schemaRefAnnotationsOnly 判断 $ref 节点的其余字段是否都是注解
func schemaRefAnnotationsOnly(node map[string]any) bool {
	for key := range node {
		if key != "$ref" && !schemaRefAnnotations[key] {
			return false
		}
	}
	return true
}

// charge 记一次展开：次数加一，字节加上定义编码后的大小，超过上限时返回 errSchemaRefBudget
func (r *schemaRefResolver) charge(ref string, definition map[string]any) error {
	r.expansions++
	if r.expansions > maxSchemaRefExpansions {
		return errSchemaRefBudget
	}
	size, ok := r.sizes[ref]
	if !ok {
		encoded, err := json.Marshal(definition)
		if err != nil {
			return err
		}
		size = len(encoded)
		r.sizes[ref] = size
	}
	r.bytes += size
	if r.bytes > maxSchemaBytes {
		return errSchemaRefBudget
	}
	return nil
}

// children 复制节点，只在子 Schema 位置（schemaMapKeywords 等）递归展开，子节点的层数加一
func (r *schemaRefResolver) children(node map[string]any, depth int, active []string) (map[string]any, error) {
	result := make(map[string]any, len(node))
	for key, item := range node {
		switch {
		case slices.Contains(schemaMapKeywords, key):
			if entries, ok := item.(map[string]any); ok {
				copied := make(map[string]any, len(entries))
				for name, child := range entries {
					resolved, err := r.resolve(child, depth+1, active)
					if err != nil {
						return nil, err
					}
					copied[name] = resolved
				}
				result[key] = copied
				continue
			}
		case slices.Contains(schemaNodeKeywords, key):
			resolved, err := r.resolve(item, depth+1, active)
			if err != nil {
				return nil, err
			}
			result[key] = resolved
			continue
		case slices.Contains(schemaArrayKeywords, key):
			if entries, ok := item.([]any); ok {
				copied := make([]any, len(entries))
				for index, child := range entries {
					resolved, err := r.resolve(child, depth+1, active)
					if err != nil {
						return nil, err
					}
					copied[index] = resolved
				}
				result[key] = copied
				continue
			}
		}
		result[key] = item
	}
	return result, nil
}

// cleanNullFields 删除值为显式 null 的字段（const 除外）。SDK 生成的 schema 常把未设置的可选字段写成 null，
// 例如 "description": null、"items": null、"minItems": null，按缺省处理
func cleanNullFields(schema map[string]json.RawMessage) {
	for name, value := range schema {
		if name != "const" && isJSONLiteral(value, "null") {
			delete(schema, name)
		}
	}
}

// normalizeNot 把 not 约束规范为可编码的形式。只处理当前节点，子 schema 在各自编码时再规范化。
//
// not 为 null、false 时不限制任何值，直接删除；not 为 true 或清理后为空的对象时本应禁止所有值，
// 这样的 schema 无法满足，按宽松处理删除，避免整个请求失败；not:{"type":"null"} 等价于不可为 null；
// 字符串、数字等标量或数组写法按排除这些值处理，转换为 not+enum。
// 排除值里的空串官网拒收（见 excludeEmptyString）：只排除空串时字符串节点改写为 minLength 1，其余排除值照旧，不收紧其余取值。
//
// 返回值 widened 表示规范后的节点比原 Schema 宽（删去了本应禁止所有值的 not，或排除的空串没能改写为 minLength），
// 调用方只在改前整个降级的 Schema 里用它（见 schemaNotes.degradedBefore）
func normalizeNot(schema map[string]json.RawMessage) (widened bool, _ error) {
	raw, ok := schema["not"]
	if !ok {
		return false, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || isJSONLiteral(trimmed, "null") || isJSONLiteral(trimmed, "false") {
		delete(schema, "not")
		return false, nil
	}
	if isJSONLiteral(trimmed, "true") {
		delete(schema, "not")
		return true, nil
	}
	switch trimmed[0] {
	case '{':
		var sub map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &sub); err != nil || sub == nil {
			return false, fmt.Errorf("schema.not 必须是 JSON object")
		}
		cleanNullFields(sub)
		if len(sub) == 0 {
			delete(schema, "not")
			return true, nil
		}
		if len(sub) == 1 {
			if typeName, err := schemaString(sub["type"], "type"); err == nil && strings.EqualFold(typeName, "null") {
				delete(schema, "not")
				schema["nullable"] = json.RawMessage("false")
				return false, nil
			}
		}
		var values []any
		enumKey := "enum"
		var constant string
		if json.Unmarshal(sub["const"], &constant) == nil {
			// 字符串 const 与单值 enum 等价（子 Schema 编码时 normalizeSchemaConst 也这样转换）：not:{"const":""} 同样改写为 minLength 1。
			// 原先只看 enum，const 到子 Schema 编码时才变成 enum:[""]，去掉空串后只剩 string，发出去成了“不能是字符串”
			values, enumKey = []any{constant}, "const"
		} else if json.Unmarshal(sub["enum"], &values) != nil {
			return false, nil
		}
		if !slices.Contains(values, any("")) {
			return false, nil
		}
		// 纯枚举排除：not 里除 enum（或 const）外只有与节点一致的 type:"string" 与说明字段；带其他约束（pattern 等）时排除的是
		// 同时满足各约束的值，去掉空串只会少排除，不能再改写为 minLength
		pure := true
		for key, value := range sub {
			switch key {
			case enumKey, "title", "description", "$id", "$comment":
			case "type":
				typeName, err := schemaString(value, "type")
				pure = pure && err == nil && strings.EqualFold(typeName, "string")
			default:
				pure = false
			}
		}
		values, widened = excludeEmptyString(schema, values, pure)
		if len(values) == 0 {
			delete(schema, "not")
			return widened, nil
		}
		encoded, err := json.Marshal(values)
		if err != nil {
			return false, err
		}
		sub["enum"] = encoded
		encoded, err = json.Marshal(sub)
		if err != nil {
			return false, err
		}
		schema["not"] = encoded
		return widened, nil
	case '[':
		var values []any
		if err := json.Unmarshal(trimmed, &values); err != nil {
			return false, fmt.Errorf("schema.not 必须是 JSON object")
		}
		values, widened = excludeEmptyString(schema, values, true)
		return widened, setNotEnum(schema, values)
	default:
		var value any
		if err := json.Unmarshal(trimmed, &value); err != nil {
			return false, fmt.Errorf("schema.not 必须是 JSON object")
		}
		var values []any
		values, widened = excludeEmptyString(schema, []any{value}, true)
		return widened, setNotEnum(schema, values)
	}
}

// excludeEmptyString 去掉排除值里官网拒收的空串，返回其余排除值。pure 表示 not 只是纯枚举排除：这时节点类型为 string（不是联合类型）
// 就改写为 minLength 1（已有不小于 1 的 minLength 时不动），表达“不能为空串”；联合类型与其他节点类型不加 minLength，
// 只是不再排除空串（不收紧其余类型的取值）。widened 表示排除了空串却没有改写为 minLength（节点因此可以为空串）
func excludeEmptyString(schema map[string]json.RawMessage, values []any, pure bool) (_ []any, widened bool) {
	if !slices.Contains(values, any("")) {
		return values, false
	}
	widened = true
	if typeName, err := schemaString(schema["type"], "type"); pure && err == nil && strings.EqualFold(typeName, "string") {
		widened = false
		var minLength int64
		if json.Unmarshal(schema["minLength"], &minLength) != nil || minLength < 1 {
			schema["minLength"] = json.RawMessage("1")
		}
	}
	return slices.DeleteFunc(slices.Clone(values), func(value any) bool { return value == any("") }), widened
}

// setNotEnum 把排除值写成 not+enum；没有排除值时删除 not
func setNotEnum(schema map[string]json.RawMessage, values []any) error {
	if len(values) == 0 {
		delete(schema, "not")
		return nil
	}
	encoded, err := json.Marshal(map[string]any{"enum": values})
	if err != nil {
		return err
	}
	schema["not"] = encoded
	return nil
}

// schemaHasEmptyEnum 判断 Schema 某一层的 enum（含 not 里的 enum 与 const:""）含官网拒收的空串：Playground 编码时去掉空串，
// 调用方据此把完整 Schema 附在说明里交给模型遵守
func schemaHasEmptyEnum(raw json.RawMessage) bool {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	return emptyEnumNode(value, 0)
}

func emptyEnumNode(value any, depth int) bool {
	if depth > maxSchemaDepth {
		return false
	}
	switch node := value.(type) {
	case map[string]any:
		if values, ok := node["enum"].([]any); ok && slices.Contains(values, any("")) {
			return true
		}
		if constant, ok := node["const"].(string); ok && constant == "" {
			return true
		}
		for _, item := range node {
			if emptyEnumNode(item, depth+1) {
				return true
			}
		}
	case []any:
		for _, item := range node {
			if emptyEnumNode(item, depth+1) {
				return true
			}
		}
	}
	return false
}

// normalizeBooleanItems 处理布尔形式的 items：true 不限制元素，按空 schema 处理；
// false 不允许 prefixItems 之外的元素：删除 items 并把 maxItems 设为 prefixItems 的长度（没有时为 0），
// 元素定义交给 normalizeImplicitType 补齐（AI Studio 要求数组带 items）。
// 没有 prefixItems 却要求 minItems>0 的 schema 无法满足，返回错误（工具参数会改用降级编码）
func normalizeBooleanItems(schema map[string]json.RawMessage) error {
	value, ok := schema["items"]
	if !ok {
		return nil
	}
	switch {
	case isJSONLiteral(value, "true"):
		schema["items"] = json.RawMessage(`{}`)
	case isJSONLiteral(value, "false"):
		var prefix []json.RawMessage
		if raw, ok := schema["prefixItems"]; ok {
			if err := json.Unmarshal(raw, &prefix); err != nil {
				return fmt.Errorf("schema.prefixItems 必须是 JSON 数组")
			}
		}
		if raw, ok := schema["minItems"]; ok && len(prefix) == 0 {
			if minimum, err := schemaInteger(raw, "minItems"); err == nil && minimum > 0 {
				return fmt.Errorf("schema.items 为 false 时 minItems 不能大于 0")
			}
		}
		delete(schema, "items")
		// 只收紧不放宽：客户端已给出更小的 maxItems 时保留
		maximum := int64(len(prefix))
		if raw, ok := schema["maxItems"]; ok {
			if existing, err := schemaInteger(raw, "maxItems"); err == nil {
				maximum = min(maximum, existing)
			}
		}
		schema["maxItems"] = json.RawMessage(strconv.FormatInt(maximum, 10))
	}
	return nil
}

// normalizeBooleanProperties 处理布尔或 null 形式的属性 schema，返回被删除的属性名：
// true 与 null 不限制取值，按空 schema 处理；false 表示不允许出现该属性，直接删除
func normalizeBooleanProperties(properties map[string]json.RawMessage) []string {
	var removed []string
	for name, value := range properties {
		switch {
		case isJSONLiteral(value, "true"), isJSONLiteral(value, "null"):
			properties[name] = json.RawMessage(`{}`)
		case isJSONLiteral(value, "false"):
			delete(properties, name)
			removed = append(removed, name)
		}
	}
	return removed
}

// dropRequired 从 required 中去掉已删除的属性，避免 required 引用不存在的属性
func dropRequired(schema map[string]json.RawMessage, removed []string) error {
	raw, ok := schema["required"]
	if !ok {
		return nil
	}
	required, err := schemaStrings(raw, "required")
	if err != nil {
		return err
	}
	kept := required[:0]
	for _, name := range required {
		drop := false
		for _, gone := range removed {
			if name == gone {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, name)
		}
	}
	encoded, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	schema["required"] = encoded
	return nil
}

func isJSONLiteral(raw json.RawMessage, literal string) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte(literal))
}

// openAPISchemaAsJSONSchema 把 Gemini API 的 OpenAPI 方言 Schema（functionDeclarations[].parameters：类型名大写如 OBJECT、STRING，
// nullable、format: enum 等）转成 JSON Schema，供 Build 通道的 parametersJsonSchema 使用。new-api 等中转把 OpenAI 的 parameters
// 转成 Gemini 请求时就是这种写法，原样放进 parametersJsonSchema 时上游按 JSON Schema 解读，大写类型名不是合法的 JSON Schema 类型。
// 规则：类型名改小写（TYPE_UNSPECIFIED 去掉）；nullable:true 改为类型数组加 "null"（没有 type 但有 anyOf 时加一个 {"type":"null"} 分支），
// nullable 字段去掉；字符串的 format: enum（OpenAPI 方言里只表示有 enum）去掉，其余 format 保留；properties、items、anyOf 等子 Schema 逐层同样处理。
// 本来就是 JSON Schema（小写类型、没有 nullable）时返回原值，不重新编码；超过大小上限或无法解析时原样返回。Playground 通道不经过这里
func openAPISchemaAsJSONSchema(raw json.RawMessage) json.RawMessage {
	if len(raw) > maxSchemaBytes {
		return raw
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	// 保留数值原文，重新编码时不改变 minimum、maximum 等取值的写法
	decoder.UseNumber()
	var schema any
	if decoder.Decode(&schema) != nil || decoder.More() {
		return raw
	}
	if !openAPINodeAsJSONSchema(schema, 0) {
		return raw
	}
	encoded, err := json.Marshal(schema)
	if err != nil {
		return raw
	}
	return encoded
}

// openAPINodeAsJSONSchema 转换一个节点及其子节点，返回是否修改；depth 为当前嵌套层数，超过 maxSchemaDepth 的节点不处理
func openAPINodeAsJSONSchema(value any, depth int) bool {
	schema, ok := value.(map[string]any)
	if !ok || depth > maxSchemaDepth {
		return false
	}
	changed := false
	switch typed := schema["type"].(type) {
	case string:
		lower := strings.ToLower(strings.TrimSpace(typed))
		if lower == "type_unspecified" {
			delete(schema, "type")
			changed = true
		} else if _, known := openAPITypeNames[lower]; known && lower != typed {
			schema["type"] = lower
			changed = true
		}
	case []any:
		for index, item := range typed {
			if name, isString := item.(string); isString {
				if lower := strings.ToLower(strings.TrimSpace(name)); lower != name {
					if _, known := openAPITypeNames[lower]; known {
						typed[index] = lower
						changed = true
					}
				}
			}
		}
	}
	if nullable, exists := schema["nullable"]; exists {
		delete(schema, "nullable")
		changed = true
		if flag, isBool := nullable.(bool); isBool && flag {
			addNullType(schema)
			// JSON Schema 里 null 还要满足 enum：OpenAPI 的 nullable 加 enum 表示可以为 null（new-api 的 OpenAPISchemaToJSONSchema 同样给 enum 补 null），
			// 不补时字段实际变成不可为 null
			if values, isArray := schema["enum"].([]any); isArray && !enumHasNull(values) {
				schema["enum"] = append(values, nil)
			}
		}
	}
	if format, isString := schema["format"].(string); isString && strings.EqualFold(format, "enum") {
		delete(schema, "format")
		changed = true
	}
	for key, child := range schema {
		switch key {
		case "properties", "$defs", "definitions", "patternProperties":
			if children, isObject := child.(map[string]any); isObject {
				for _, nested := range children {
					changed = openAPINodeAsJSONSchema(nested, depth+1) || changed
				}
			}
		case "items", "additionalProperties", "not", "propertyNames":
			if children, isArray := child.([]any); isArray {
				for _, nested := range children {
					changed = openAPINodeAsJSONSchema(nested, depth+1) || changed
				}
				continue
			}
			changed = openAPINodeAsJSONSchema(child, depth+1) || changed
		case "anyOf", "oneOf", "allOf", "prefixItems":
			if children, isArray := child.([]any); isArray {
				for _, nested := range children {
					changed = openAPINodeAsJSONSchema(nested, depth+1) || changed
				}
			}
		}
	}
	return changed
}

// enumHasNull 判断 enum 的取值里是否已有 null
func enumHasNull(values []any) bool {
	for _, value := range values {
		if value == nil {
			return true
		}
	}
	return false
}

// openAPITypeNames 为 OpenAPI 方言与 JSON Schema 共有的类型名（小写）
var openAPITypeNames = map[string]struct{}{
	"string": {}, "number": {}, "integer": {}, "boolean": {}, "array": {}, "object": {}, "null": {},
}

// addNullType 让节点接受 null：type 为字符串时改为 [type, "null"]，为数组时补上 "null"；没有 type 时给 anyOf 补一个 null 分支，
// 两者都没有时不限类型，本来就接受 null
func addNullType(schema map[string]any) {
	switch typed := schema["type"].(type) {
	case string:
		if typed != "null" {
			schema["type"] = []any{typed, "null"}
		}
		return
	case []any:
		for _, item := range typed {
			if item == "null" {
				return
			}
		}
		schema["type"] = append(typed, "null")
		return
	}
	if variants, isArray := schema["anyOf"].([]any); isArray {
		for _, variant := range variants {
			if object, isObject := variant.(map[string]any); isObject && object["type"] == "null" {
				return
			}
		}
		schema["anyOf"] = append(variants, map[string]any{"type": "null"})
	}
}
