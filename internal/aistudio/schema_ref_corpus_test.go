package aistudio

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
)

// schemaRefCorpusCase 是 testdata/schema_encode_before.json 的一个输入。那份文件记的是改前（a3adaae）的 encodeFunctionDeclarationHint
// （不带与带 Strict）和 encodeResponseSchemaHint 对每个输入的结果（线格式、函数说明、附加字数、错误），由仓库外的一次性生成器写出，
// 不随代码重新生成。这个文件只放输入：改动已有情形的输入会让对照失效，新增情形要在那份文件里补上改前的结果
type schemaRefCorpusCase struct {
	name        string
	description string
	schema      json.RawMessage
}

// schemaRefCorpus 返回对照用的全部输入：已有 Schema 测试的输入、各边界情形与固定种子生成的 Schema
func schemaRefCorpus() []schemaRefCorpusCase {
	cases := []schemaRefCorpusCase{
		// 已有测试的输入
		{"existing_plain", "", schemaRaw(`{"type":"object","properties":{"host":{"type":"string"}}}`)},
		{"existing_function_fallback", "Find a record", schemaRaw(`{"type":"object","$defs":{"id":{"type":"string"}},"properties":{"id":{"$ref":"#/$defs/id"},"tags":{"type":"array","uniqueItems":true,"items":{"type":"string"}},"count":{"const":3},"level":{"enum":[1,2,3]}},"required":["id"]}`)},
		{"existing_response_fallback", "", schemaRaw(`{"type":"object","$defs":{"tag":{"type":"string"}},"properties":{"tags":{"type":"array","uniqueItems":true,"items":{"$ref":"#/$defs/tag"}},"score":{"type":"number","exclusiveMaximum":10}}}`)},
		{"existing_relax_fallback", "", schemaRaw(`{"type":"object","$defs":{"tag":{"type":"string"}},"properties":{"tags":{"type":"array","items":{"$ref":"#/$defs/tag"}}}}`)},
		{"existing_unique_items", "", schemaRaw(`{"type":"object","properties":{"ids":{"type":"array","uniqueItems":true,"items":{"type":"string"}}}}`)},
		{"existing_nested_const", "", schemaRaw(`{"anyOf":[{"anyOf":[{"const":"a","title":"A"}]},{"type":"null"}]}`)},
		{"existing_canonical_integers", "", schemaRaw(`{"type":"array","items":{"type":"string","minLength":"2","maxLength":10.0},"minItems":"1","maxItems":5.0}`)},
		{"existing_type_unspecified", "", schemaRaw(`{"type":"object","properties":{"a":{"type":"TYPE_UNSPECIFIED"}}}`)},
		{"existing_string_numbers", "", schemaRaw(`{"type":"number","minimum":"1","maximum":" 2.5 "}`)},
		{"existing_bad_minimum", "", schemaRaw(`{"type":"object","properties":{"n":{"type":"integer","minimum":"one"}}}`)},
		{"existing_required_undefined", "", schemaRaw(`{"type":"object","required":["q"]}`)},
		{"existing_required_nested", "", schemaRaw(`{"type":"array","items":{"anyOf":[{"type":"object","required":["k"]}]}}`)},
		{"existing_empty_enum", "", schemaRaw(`{"type":"string","enum":["","a"]}`)},
		{"existing_empty_const_property", "", schemaRaw(`{"type":"object","properties":{"x":{"const":""}}}`)},
		{"existing_not_empty_enum", "", schemaRaw(`{"type":"string","not":{"enum":["","a"],"pattern":"^a$"}}`)},
		{"existing_additional_false", "Run a task", schemaRaw(`{"type":"object","properties":{"task":{"type":"string"}},"required":["task"],"additionalProperties":false}`)},
		{"existing_const_null", "", schemaRaw(`{"const":null}`)},
		{"existing_items_false_min", "", schemaRaw(`{"type":"array","items":false,"minItems":1}`)},
		{"existing_deep_items", "", schemaRaw(strings.Repeat(`{"type":"array","items":`, maxSchemaDepth+2) + `{"type":"string"}` + strings.Repeat(`}`, maxSchemaDepth+2))},
		{"existing_nested_anyof_64", "", schemaRaw(strings.Repeat(`{"anyOf":[`, maxSchemaDepth) + `{"type":"string","const":"x"}` + strings.Repeat(`]}`, maxSchemaDepth))},
		{"existing_empty_object", "", schemaRaw(`{}`)},
		{"existing_null", "", schemaRaw(`null`)},
		{"existing_compat_const", "", schemaRaw(`{"properties":{"mode":{"const":"agent_probe","title":"Mode","type":"string"}},"required":["mode"],"title":"record_literal_args","type":"object"}`)},
		{"existing_not_variants", "", schemaRaw(`{"type":"object","properties":{"a":{"type":"string","not":""},"b":{"type":"string","not":{"type":"null"}},"c":{"type":"string","not":["a","b"]},"d":{"type":"string","not":{"enum":["a"]}}}}`)},
		{"existing_boolean_properties", "", schemaRaw(`{"type":"object","properties":{"allow":true,"empty":null,"deny":false,"name":{"type":"string"},"tuple":{"type":"array","prefixItems":[{"type":"string"},{"type":"integer"}],"items":false}},"required":["deny","name"]}`)},
		{"existing_string_const", "", schemaRaw(`{"type":"string","const":"x"}`)},
		{"existing_empty_enum_values", "Pick a level", schemaRaw(`{"type":"string","enum":["","low","high"]}`)},
		{"existing_empty_default", "", schemaRaw(`{"type":"string","enum":["a"],"default":""}`)},
		{"existing_empty_const_branch", "", schemaRaw(`{"type":"object","properties":{"a":{"anyOf":[{"const":""},{"type":"integer"}]}}}`)},
		{"existing_not_const_empty", "", schemaRaw(`{"type":"string","not":{"const":""}}`)},
		{"existing_not_anyof_empty", "", schemaRaw(`{"type":"string","not":{"anyOf":[{"const":""}]}}`)},
		{"existing_not_union_empty", "", schemaRaw(`{"type":["integer","string"],"not":{"enum":["","reserved"]}}`)},
		{"existing_not_items_empty", "", schemaRaw(`{"type":"array","items":{"type":"string"},"not":{"type":"array","items":{"const":""}}}`)},
		{"existing_required_fill", "", schemaRaw(`{"type":"object","properties":{"a":{"type":"integer","minimum":1.50},"inner":{"type":"object","properties":{"x":{"type":"string"}},"required":["x","y"]}},"required":["a","b"],"additionalProperties":false}`)},
		{"existing_properties_bad", "", schemaRaw(`{"type":"object","properties":"bad","required":["a"]}`)},
		{"existing_prefix_items_max", "", schemaRaw(`{"type":"array","prefixItems":[{"type":"string"},{"type":"integer"},{"type":"boolean"}],"items":false,"maxItems":1}`)},
		{"existing_max_length_text", "", schemaRaw(`{"type":"string","maxLength":"abc"}`)},
		{"existing_minimum_bool", "", schemaRaw(`{"type":"number","minimum":true}`)},
		{"existing_unspecified_branch", "", schemaRaw(`{"anyOf":[{"type":"TYPE_UNSPECIFIED"},{"type":"integer"}]}`)},
		{"existing_unspecified_const", "", schemaRaw(`{"type":"TYPE_UNSPECIFIED","const":"x"}`)},

		// 常见生成器的写法
		{"pydantic", "Create a person", schemaRaw(schemaPydanticPerson("$defs"))},
		{"pydantic_definitions", "Create a person", schemaRaw(schemaPydanticPerson("definitions"))},
		{"pydantic_large", "Submit an order", schemaPydanticLarge()},
		{"zod_root_ref", "Search", schemaRaw(`{"$ref":"#/definitions/Query","definitions":{"Query":{"type":"object","properties":{"q":{"type":"string","description":"search text"},"limit":{"type":"integer","minimum":1}},"required":["q"],"additionalProperties":false,"description":"A query"}},"$schema":"http://json-schema.org/draft-07/schema#"}`)},

		// $ref 的边界情形
		{"ref_escape", "", schemaRaw(`{"$defs":{"a/b":{"type":"string"},"c~d":{"type":"integer"}},"type":"object","properties":{"x":{"$ref":"#/$defs/a~1b"},"y":{"$ref":"#/$defs/c~0d"}}}`)},
		{"ref_annotation_override", "", schemaRaw(`{"$defs":{"Mode":{"type":"string","enum":["a","b"],"description":"target description","title":"Mode"}},"type":"object","properties":{"mode":{"$ref":"#/$defs/Mode","description":"override description","title":"Picked","default":"a","$comment":"c"}}}`)},
		{"ref_unwired_annotation_sibling", "", schemaRaw(`{"$defs":{"Name":{"type":"string","minLength":1}},"type":"object","properties":{"name":{"$ref":"#/$defs/Name","examples":["x"],"deprecated":true,"readOnly":false}}}`)},
		{"ref_structural_sibling", "", schemaRaw(`{"$defs":{"Base":{"type":"object","properties":{"y":{"type":"string"}},"required":["y"]}},"type":"object","properties":{"obj":{"$ref":"#/$defs/Base","properties":{"extra":{"type":"integer"}}}}}`)},
		{"ref_type_sibling", "", schemaRaw(`{"$defs":{"S":{"type":"string","maxLength":5}},"type":"object","properties":{"s":{"$ref":"#/$defs/S","type":"string"}}}`)},
		{"ref_nullable_sibling", "", schemaRaw(`{"$defs":{"S":{"type":"string"}},"type":"object","properties":{"s":{"$ref":"#/$defs/S","nullable":true}}}`)},
		{"ref_required_sibling", "", schemaRaw(`{"$defs":{"P":{"type":"object","properties":{"a":{"type":"string"}}}},"type":"object","properties":{"p":{"$ref":"#/$defs/P","required":["a"]}}}`)},
		{"ref_true_target", "", schemaRaw(`{"$defs":{"Any":true},"type":"object","properties":{"a":{"$ref":"#/$defs/Any"},"b":{"type":"string"}}}`)},
		{"ref_false_target", "", schemaRaw(`{"$defs":{"None":false},"type":"object","properties":{"a":{"$ref":"#/$defs/None"},"b":{"type":"string"}}}`)},
		{"ref_in_values", "", schemaRaw(`{"$defs":{"S":{"type":"string"}},"type":"object","properties":{"a":{"type":"object","default":{"$ref":"#/$defs/S"}},"b":{"enum":[{"$ref":"#/$defs/S"}]},"c":{"const":{"$ref":"#/$defs/S"}},"d":{"$ref":"#/$defs/S"}}}`)},
		{"ref_property_named_ref", "", schemaRaw(`{"$defs":{"S":{"type":"string"}},"type":"object","properties":{"$ref":{"type":"string","default":{"$ref":"#/$defs/S"}},"s":{"$ref":"#/$defs/S"}},"required":["$ref"]}`)},
		{"ref_examples_value", "", schemaRaw(`{"$defs":{"S":{"type":"string"}},"type":"object","properties":{"a":{"type":"string","examples":[{"$ref":"#/$defs/S"}]}}}`)},
		{"defs_null", "", schemaRaw(`{"type":"object","$defs":null,"properties":{"a":{"type":"string"}}}`)},
		{"defs_unused", "Unused definitions", schemaRaw(`{"type":"object","$defs":{"U":{"type":"string"}},"properties":{"a":{"type":"string"}}}`)},
		{"defs_empty", "", schemaRaw(`{"type":"object","definitions":{},"properties":{"a":{"type":"integer"}}}`)},
		{"defs_not_map", "", schemaRaw(`{"type":"object","$defs":"S","properties":{"a":{"type":"integer"}}}`)},
		{"defs_root_array", "", schemaRaw(`[{"$defs":{"S":{"type":"string"}}}]`)},
		{"defs_trailing_data", "", schemaRaw(`{"$defs":{"S":{"type":"string"}},"type":"object","properties":{"s":{"$ref":"#/$defs/S"}}} {}`)},
		{"defs_trailing_brace", "", schemaRaw(`{"$defs":{"S":{"type":"string"}},"type":"object","properties":{"s":{"$ref":"#/$defs/S"}}}}`)},
		{"defs_trailing_bracket", "", schemaRaw(`{"$defs":{"S":{"type":"string"}},"type":"object","properties":{"s":{"$ref":"#/$defs/S"}}}]`)},
		{"refs_500", "", schemaManyRefs(500)},
		{"refs_501", "", schemaManyRefs(501)},
		{"def_600kb_twice", "", schemaHugeDefinition()},
		{"def_chain_60", "", schemaDefinitionChain(60)},
		{"def_chain_70", "", schemaDefinitionChain(70)},
		{"critic_probe", "", schemaCriticProbe()},
		{"not_chain_probe", "", schemaNotChainProbe()},
		{"budget_100kb_400refs", "", schemaBudgetKill()},
		{"recursive_tree_root", "A tree", schemaRaw(`{"$defs":{"Node":{"type":"object","description":"A tree node","properties":{"value":{"type":"string"},"children":{"type":"array","items":{"$ref":"#/$defs/Node"}}},"required":["value"]}},"$ref":"#/$defs/Node"}`)},
		{"recursive_property", "", schemaRaw(`{"$defs":{"Node":{"type":"object","properties":{"next":{"$ref":"#/$defs/Node"},"v":{"type":"integer"}}}},"type":"object","properties":{"head":{"$ref":"#/$defs/Node"}}}`)},
		{"mutual_recursion", "", schemaRaw(`{"$defs":{"A":{"type":"object","properties":{"b":{"$ref":"#/$defs/B"}}},"B":{"type":"object","properties":{"a":{"$ref":"#/$defs/A"},"n":{"type":"number"}}}},"type":"object","properties":{"start":{"$ref":"#/$defs/A"}}}`)},
		{"deep_pointer", "", schemaRaw(`{"$defs":{"A":{"type":"object","properties":{"b":{"type":"string"}}}},"type":"object","properties":{"x":{"$ref":"#/$defs/A/properties/b"}}}`)},
		{"external_ref", "", schemaRaw(`{"$defs":{"A":{"type":"string"}},"type":"object","properties":{"x":{"$ref":"https://example.com/schema.json"},"a":{"$ref":"#/$defs/A"}}}`)},
		{"hash_ref", "", schemaRaw(`{"$defs":{"A":{"type":"string"}},"type":"object","properties":{"self":{"$ref":"#"},"a":{"$ref":"#/$defs/A"}}}`)},
		{"nested_defs", "", schemaRaw(`{"$defs":{"S":{"type":"string"}},"type":"object","properties":{"a":{"type":"object","$defs":{"T":{"type":"integer"}},"properties":{"t":{"$ref":"#/properties/a/$defs/T"},"s":{"$ref":"#/$defs/S"}}}}}`)},
		{"both_defs_definitions", "", schemaRaw(`{"$defs":{"A":{"type":"string"}},"definitions":{"B":{"type":"integer"}},"type":"object","properties":{"a":{"$ref":"#/$defs/A"},"b":{"$ref":"#/definitions/B"}}}`)},
		{"ref_nullable_anyof", "", schemaRaw(`{"$defs":{"A":{"type":"object","properties":{"x":{"type":"integer"}}}},"type":"object","properties":{"a":{"anyOf":[{"$ref":"#/$defs/A"},{"type":"null"}]}}}`)},
		{"ref_prefix_items", "", schemaRaw(`{"$defs":{"S":{"type":"string"},"I":{"type":"integer"}},"type":"object","properties":{"pair":{"type":"array","prefixItems":[{"$ref":"#/$defs/S"},{"$ref":"#/$defs/I"}]}}}`)},
		{"ref_allof", "", schemaRaw(`{"$defs":{"Base":{"type":"object","properties":{"id":{"type":"string"}}}},"type":"object","properties":{"item":{"allOf":[{"$ref":"#/$defs/Base"},{"type":"object","properties":{"name":{"type":"string"}}}]}}}`)},
		{"ref_missing_target", "", schemaRaw(`{"$defs":{"A":{"type":"string"}},"type":"object","properties":{"x":{"$ref":"#/$defs/Missing"},"a":{"$ref":"#/$defs/A"}}}`)},
		{"ref_to_ref", "", schemaRaw(`{"$defs":{"A":{"$ref":"#/$defs/B"},"B":{"type":"string","format":"date-time"}},"type":"object","properties":{"when":{"$ref":"#/$defs/A"}}}`)},
		{"ref_title_sibling", "", schemaRaw(`{"$defs":{"S":{"type":"string"}},"type":"object","properties":{"s":{"$ref":"#/$defs/S","title":"S title"}}}`)},
		{"response_undefined_required", "", schemaRaw(`{"$defs":{"Item":{"type":"object","properties":{"a":{"type":"string"}},"required":["a","missing"]}},"type":"object","properties":{"item":{"$ref":"#/$defs/Item"}}}`)},
		{"response_root_required_undefined", "", schemaRaw(`{"$defs":{"S":{"type":"string"}},"type":"object","properties":{"s":{"$ref":"#/$defs/S"}},"required":["s","t"]}`)},
		{"def_required_depth_root", "", schemaDeepRequired(true)},
		{"def_required_depth_64", "", schemaDeepRequired(false)},
		{"ref_in_not_exclusive_minimum", "", schemaRaw(`{"$defs":{"Pos":{"type":"number","exclusiveMinimum":0}},"type":"object","properties":{"n":{"type":"number","not":{"$ref":"#/$defs/Pos"}}}}`)},

		// 原先不接受、现在不编码只附说明的七个关键字
		{"kw_exclusive_maximum", "", schemaRaw(`{"type":"object","properties":{"score":{"type":"number","maximum":10,"exclusiveMaximum":10}}}`)},
		{"kw_unique_items", "", schemaRaw(`{"type":"object","properties":{"ids":{"type":"array","items":{"type":"string"},"uniqueItems":true}}}`)},
		{"kw_multiple_of", "", schemaRaw(`{"type":"object","properties":{"n":{"type":"integer","multipleOf":5}}}`)},
		{"kw_examples", "", schemaRaw(`{"type":"object","properties":{"city":{"type":"string","examples":["Paris"]}}}`)},
		{"kw_deprecated", "", schemaRaw(`{"type":"object","properties":{"old":{"type":"string","deprecated":true}}}`)},
		{"kw_read_only", "", schemaRaw(`{"type":"object","properties":{"id":{"type":"string","readOnly":true}}}`)},
		{"kw_write_only", "", schemaRaw(`{"type":"object","properties":{"secret":{"type":"string","writeOnly":true}}}`)},
		{"kw_false_booleans", "", schemaRaw(`{"type":"object","properties":{"a":{"type":"array","items":{"type":"string"},"uniqueItems":false},"b":{"type":"string","deprecated":false,"readOnly":false,"writeOnly":false}}}`)},
		{"kw_exclusive_minimum", "", schemaRaw(`{"type":"object","properties":{"n":{"type":"number","exclusiveMinimum":0}}}`)},
		{"kw_additional_properties", "", schemaRaw(`{"type":"object","additionalProperties":{"type":"array","uniqueItems":true}}`)},
		{"kw_in_anyof", "", schemaRaw(`{"type":"object","properties":{"v":{"anyOf":[{"type":"array","items":{"type":"integer"},"uniqueItems":true},{"type":"string"},{"type":"null","examples":[null]}]}}}`)},
		{"kw_in_not", "", schemaRaw(`{"type":"object","properties":{"odd":{"type":"integer","not":{"type":"integer","multipleOf":2}}}}`)},
		{"kw_in_double_not", "", schemaRaw(`{"type":"object","properties":{"v":{"type":"integer","not":{"type":"integer","not":{"type":"integer","multipleOf":3}}}}}`)},
		{"kw_in_items_root", "", schemaRaw(`{"type":"array","items":{"type":"number","exclusiveMaximum":1,"multipleOf":0.5},"uniqueItems":true}`)},
		{"kw_in_not_exclusive_maximum", "", schemaRaw(`{"type":"object","properties":{"neg":{"type":"number","not":{"type":"number","exclusiveMaximum":0}}}}`)},
		{"kw_in_not_unique_items", "", schemaRaw(`{"type":"object","properties":{"dups":{"type":"array","items":{"type":"string"},"not":{"type":"array","items":{"type":"string"},"uniqueItems":true}}}}`)},
		{"kw_elsewhere_not_exclusive_minimum", "", schemaRaw(`{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string"},"uniqueItems":true},"n":{"type":"number","not":{"type":"number","exclusiveMinimum":0}}}}`)},
		{"not_exclusive_minimum_plain", "", schemaRaw(`{"type":"object","properties":{"n":{"type":"number","not":{"type":"number","exclusiveMinimum":0}}}}`)},
		{"kw_prefix_items_required_undefined", "", schemaRaw(`{"type":"object","properties":{"tags":{"type":"array","items":{"type":"string"},"uniqueItems":true},"pair":{"type":"array","prefixItems":[{"type":"object","properties":{"a":{"type":"string"}},"required":["a","b"]},{"type":"string"}]}}}`)},
		{"kw_not_required_undefined", "", schemaRaw(`{"type":"object","properties":{"a":{"type":"string","examples":["x"]},"b":{"type":"string"}},"not":{"required":["a","b"]}}`)},
		{"kw_in_not_additional_properties", "", schemaRaw(`{"type":"object","properties":{"o":{"type":"object","properties":{"a":{"type":"string"}},"not":{"type":"object","additionalProperties":false}},"t":{"type":"string","examples":["x"]}}}`)},
		{"kw_in_not_property_names", "", schemaRaw(`{"type":"object","properties":{"o":{"type":"object","properties":{"a":{"type":"string"}},"not":{"type":"object","propertyNames":{"pattern":"^x"}}},"t":{"type":"string","examples":["x"]}}}`)},
		{"kw_in_not_prefix_items", "", schemaRaw(`{"type":"object","properties":{"p":{"type":"array","items":{"type":"string"},"not":{"type":"array","prefixItems":[{"type":"string"}]}},"t":{"type":"string","examples":["x"]}}}`)},
		{"kw_in_not_anyof_branch", "", schemaRaw(`{"type":"object","properties":{"v":{"type":"integer","not":{"anyOf":[{"type":"integer","multipleOf":2},{"type":"integer","minimum":100}]}}}}`)},
		{"kw_in_not_oneof_branch", "", schemaRaw(`{"type":"object","properties":{"v":{"type":"integer","not":{"oneOf":[{"type":"integer","multipleOf":2},{"type":"integer","minimum":0}]}}}}`)},
		{"kw_not_required_undefined_depth_64", "", schemaDeepNotRequired()},

		// not 之内编码时删去的约束：值为 false 的属性（不能出现）、not:true 与 not:{}（禁止所有值）、没能改写为 minLength 1 的空串排除。
		// 改前整个降级（根 $defs 或 examples）；以 _plain 结尾的没有触发条件，not_empty_string_exact_in_not 的空串排除改写为 minLength 1
		{"false_prop_in_not_defs", "", schemaRaw(`{"type":"object","$defs":{"X":{"type":"string"}},"properties":{"x":{"$ref":"#/$defs/X"},"o":{"type":"object","properties":{"a":{"type":"string"}},"not":{"properties":{"a":false}}}}}`)},
		{"false_prop_in_not_examples", "", schemaRaw(`{"type":"object","properties":{"o":{"type":"object","properties":{"a":{"type":"string"}},"not":{"properties":{"a":false}}},"t":{"type":"string","examples":["v"]}}}`)},
		{"false_prop_in_not_ref", "", schemaRaw(`{"$defs":{"NoA":{"type":"object","properties":{"a":false}}},"properties":{"o":{"type":"object","not":{"$ref":"#/$defs/NoA"}}}}`)},
		{"false_prop_in_not_partial", "", schemaRaw(`{"type":"object","properties":{"o":{"type":"object","not":{"type":"object","properties":{"a":false,"b":{"type":"string"}}}},"t":{"type":"string","examples":["v"]}}}`)},
		{"false_prop_in_not_oneof", "", schemaRaw(`{"type":"object","properties":{"o":{"type":"object","not":{"oneOf":[{"type":"object","properties":{"a":false}},{"type":"object","minProperties":1}]}},"t":{"type":"string","examples":["v"]}}}`)},
		{"false_prop_in_not_plain", "", schemaRaw(`{"type":"object","properties":{"o":{"type":"object","properties":{"a":{"type":"string"}},"not":{"properties":{"a":false}}}}}`)},
		{"not_true_in_not", "", schemaRaw(`{"type":"object","properties":{"s":{"type":"string","not":{"type":"string","not":true}},"t":{"type":"string","examples":["v"]}}}`)},
		{"not_empty_object_in_not", "", schemaRaw(`{"type":"object","properties":{"o":{"type":"object","not":{"type":"object","properties":{"a":{"type":"string","not":{}}}}},"t":{"type":"string","examples":["v"]}}}`)},
		{"not_empty_string_in_not", "", schemaRaw(`{"type":"object","properties":{"v":{"type":["integer","string"],"not":{"type":["integer","string"],"not":{"enum":[""]}}},"t":{"type":"string","examples":["v"]}}}`)},
		{"not_scalar_empty_string_in_not", "", schemaRaw(`{"type":"object","properties":{"v":{"type":["integer","string"],"not":{"type":["integer","string"],"not":""}},"t":{"type":"string","examples":["v"]}}}`)},
		{"not_array_empty_string_in_not", "", schemaRaw(`{"type":"object","properties":{"v":{"type":["integer","string"],"not":{"type":["integer","string"],"not":["","x"]}},"t":{"type":"string","examples":["v"]}}}`)},
		{"not_empty_string_exact_in_not", "", schemaRaw(`{"type":"object","properties":{"v":{"type":"string","not":{"type":"string","not":{"enum":[""]}}},"t":{"type":"string","examples":["v"]}}}`)},
		{"not_true_in_not_plain", "", schemaRaw(`{"type":"object","properties":{"s":{"type":"string","not":{"type":"string","not":true}}}}`)},
		{"not_oneof_empty_branch_plain", "", schemaRaw(`{"type":"string","not":{"oneOf":[{"enum":[""]},{"minLength":3}]}}`)},
	}
	rng := rand.New(rand.NewPCG(20261210, 4))
	for index := range 12 {
		cases = append(cases, schemaRefCorpusCase{fmt.Sprintf("generated_%02d", index), "", schemaRandom(rng)})
	}
	return cases
}

func schemaRaw(text string) json.RawMessage { return json.RawMessage(text) }

// schemaPydanticPerson 为 pydantic v2 风格的 Schema：根 $defs（或 definitions）里的模型与枚举，可为 null 的引用（anyOf 加 null）
func schemaPydanticPerson(key string) string {
	return strings.ReplaceAll(`{"$defs":{"Address":{"properties":{"street":{"title":"Street","type":"string"},"city":{"title":"City","type":"string"},"zip":{"anyOf":[{"type":"string"},{"type":"null"}],"default":null,"title":"Zip"}},"required":["street","city"],"title":"Address","type":"object"},"Role":{"enum":["admin","member","guest"],"title":"Role","type":"string"}},"properties":{"name":{"title":"Name","type":"string","description":"Full name"},"address":{"$ref":"#/$defs/Address"},"roles":{"items":{"$ref":"#/$defs/Role"},"title":"Roles","type":"array"},"manager":{"anyOf":[{"$ref":"#/$defs/Address"},{"type":"null"}],"default":null}},"required":["name","address"],"title":"Person","type":"object"}`, "$defs", key)
}

// schemaPydanticLarge 生成约 10 KB 的 pydantic 风格 Schema：16 个模型，各 6～9 个属性，模型之间按下标单向引用（不递归），根节点引用每个模型
func schemaPydanticLarge() json.RawMessage {
	rng := rand.New(rand.NewPCG(20261210, 7))
	words := []string{"name", "count", "status", "created", "owner", "region", "notes", "limit", "price", "quantity", "label", "source"}
	definitions := map[string]any{}
	for model := range 16 {
		properties := map[string]any{}
		var required []string
		for field := range 6 + rng.IntN(4) {
			name := fmt.Sprintf("%s_%d", words[rng.IntN(len(words))], field)
			var property map[string]any
			switch kind := rng.IntN(6); {
			case kind == 0 && model < 15:
				property = map[string]any{"$ref": fmt.Sprintf("#/$defs/Model%02d", model+1+rng.IntN(15-model))}
			case kind == 1:
				property = map[string]any{"type": "integer", "minimum": rng.IntN(10), "title": strings.ToUpper(name[:1]) + name[1:]}
			case kind == 2:
				property = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "title": "Items"}
			case kind == 3:
				property = map[string]any{"anyOf": []any{map[string]any{"type": "number"}, map[string]any{"type": "null"}}, "default": nil}
			default:
				property = map[string]any{"type": "string", "title": strings.ToUpper(name[:1]) + name[1:], "description": "The " + name + " of the record"}
			}
			properties[name] = property
			if rng.IntN(2) == 0 {
				required = append(required, name)
			}
		}
		definition := map[string]any{"type": "object", "title": fmt.Sprintf("Model%02d", model), "properties": properties}
		if len(required) > 0 {
			definition["required"] = required
		}
		definitions[fmt.Sprintf("Model%02d", model)] = definition
	}
	root := map[string]any{"note": map[string]any{"type": "string"}}
	for model := range 16 {
		root[fmt.Sprintf("part_%02d", model)] = map[string]any{"$ref": fmt.Sprintf("#/$defs/Model%02d", model)}
	}
	encoded, _ := json.Marshal(map[string]any{"$defs": definitions, "type": "object", "title": "Order", "properties": root, "required": []string{"part_00"}})
	return encoded
}

// schemaManyRefs 生成 count 个属性各引用同一个定义的 Schema（展开次数上限 500）
func schemaManyRefs(count int) json.RawMessage {
	properties := make([]string, 0, count)
	for index := range count {
		properties = append(properties, fmt.Sprintf(`"p%03d":{"$ref":"#/$defs/N"}`, index))
	}
	return schemaRaw(`{"$defs":{"N":{"type":"integer"}},"type":"object","properties":{` + strings.Join(properties, ",") + `}}`)
}

// schemaHugeDefinition 生成约 600 KB 的定义被引用两次的 Schema：展开后超过 1 MiB，不内联
func schemaHugeDefinition() json.RawMessage {
	return schemaRaw(`{"$defs":{"Big":{"type":"string","description":"` + strings.Repeat("lorem ipsum ", 50_000) + `"}},"type":"object","properties":{"a":{"$ref":"#/$defs/Big"},"b":{"$ref":"#/$defs/Big"}}}`)
}

// schemaDefinitionChain 生成 depth 个定义逐个引用下一个（各包一层 properties）的 Schema：展开后的层数约为 depth+1
func schemaDefinitionChain(depth int) json.RawMessage {
	definitions := make([]string, 0, depth+1)
	for index := range depth {
		definitions = append(definitions, fmt.Sprintf(`"D%02d":{"type":"object","properties":{"n":{"$ref":"#/$defs/D%02d"}}}`, index, index+1))
	}
	definitions = append(definitions, fmt.Sprintf(`"D%02d":{"type":"string"}`, depth))
	return schemaRaw(`{"$defs":{` + strings.Join(definitions, ",") + `},"type":"object","properties":{"a":{"$ref":"#/$defs/D00"}}}`)
}

// schemaDeepRequired 生成根 $defs 的 D 为 63 层 properties 链、最里面的 required 列出未定义属性 zz 的 Schema：这一层在原 Schema 里
// 位于 64 层，required 补齐不处理。root 为真时根节点就是 $ref（展开后上移到 63 层），否则 properties.a 引用它（展开后仍在 64 层）
func schemaDeepRequired(root bool) json.RawMessage {
	definition := schemaPropertyChain(63, `{"type":"object","required":["zz"]}`)
	if root {
		return schemaRaw(`{"$defs":{"D":` + definition + `},"$ref":"#/$defs/D"}`)
	}
	return schemaRaw(`{"$defs":{"D":` + definition + `},"type":"object","properties":{"a":{"$ref":"#/$defs/D"}}}`)
}

// schemaDeepNotRequired 生成根节点带 examples（改前整个降级）、位于 63 层的节点带 not:{"required":["zz"]} 的 Schema：not 的子 Schema
// 位于 64 层，required 补齐不处理；改前的降级形状没有 not，精确编码会把未定义的 zz 发出去
func schemaDeepNotRequired() json.RawMessage {
	return schemaRaw(`{"type":"object","examples":[{}],"properties":{"p":` + schemaPropertyChain(62, `{"type":"object","not":{"required":["zz"]}}`) + `}}`)
}

// schemaPropertyChain 生成 depth 层 properties 嵌套、最里面为 leaf 的节点
func schemaPropertyChain(depth int, leaf string) string {
	return strings.Repeat(`{"type":"object","properties":{"c":`, depth) + leaf + strings.Repeat(`}}`, depth)
}

// schemaCriticProbe 为评审的探针：根 $defs 有递归的 Node 与 40 层的 Deep，a 引用 Node，z 在 35 层深处引用 Deep。
// 改前降级成功；照搬原项目展开会超过 64 层，整个请求被拒
func schemaCriticProbe() json.RawMessage {
	return schemaRaw(`{"$defs":{"Node":{"type":"object","properties":{"child":{"$ref":"#/$defs/Node"},"v":{"type":"string"}}},"Deep":` +
		schemaPropertyChain(40, `{"type":"string"}`) + `},"type":"object","properties":{"a":{"$ref":"#/$defs/Node"},"z":` +
		schemaPropertyChain(35, `{"$ref":"#/$defs/Deep"}`) + `}}`)
}

// schemaNotChainProbe 为修订时的探针：properties.a 带 uniqueItems，properties.b 为 70 层的 not 链。改前降级成功；
// 只把 uniqueItems 加进接受的字段时编码走到 b，超过 64 层被拒
func schemaNotChainProbe() json.RawMessage {
	chain := strings.Repeat(`{"type":"string","not":`, 70) + `{"type":"string","enum":["x"]}` + strings.Repeat(`}`, 70)
	return schemaRaw(`{"type":"object","properties":{"a":{"type":"array","items":{"type":"string"},"uniqueItems":true},"b":` + chain + `}}`)
}

// schemaBudgetKill 生成约 110 KB 的定义（2000 个小属性）被引用 400 次的 Schema：按字节的展开预算在第 10 次左右用完，不内联
func schemaBudgetKill() json.RawMessage {
	properties := make([]string, 0, 2000)
	for index := range 2000 {
		properties = append(properties, fmt.Sprintf(`"f%04d":{"type":"integer","description":"counter value"}`, index))
	}
	refs := make([]string, 0, 400)
	for index := range 400 {
		refs = append(refs, fmt.Sprintf(`"r%03d":{"$ref":"#/$defs/Wide"}`, index))
	}
	return schemaRaw(`{"$defs":{"Wide":{"type":"object","properties":{` + strings.Join(properties, ",") + `}}},"type":"object","properties":{` + strings.Join(refs, ",") + `}}`)
}

// schemaRandom 生成一个随机 Schema：根为带 0～3 个定义的对象，节点从字符串、整数、数字、布尔、数组、对象、可为 null 的联合与引用里选，
// 夹带七个关键字与说明字段；定义只引用下标更大的定义（不递归）
func schemaRandom(rng *rand.Rand) json.RawMessage {
	definitions := map[string]any{}
	count := rng.IntN(4)
	var node func(depth int, from int) map[string]any
	node = func(depth int, from int) map[string]any {
		var result map[string]any
		kind := rng.IntN(9)
		if depth >= 3 && kind >= 4 {
			kind = rng.IntN(4)
		}
		switch kind {
		case 0:
			result = map[string]any{"type": "string"}
			if rng.IntN(3) == 0 {
				result["enum"] = []any{"red", "green", "blue"}
			}
			if rng.IntN(4) == 0 {
				result["maxLength"] = 20
			}
		case 1:
			result = map[string]any{"type": "integer", "minimum": 0}
			if rng.IntN(3) == 0 {
				result["multipleOf"] = 2
			}
		case 2:
			result = map[string]any{"type": "number"}
			if rng.IntN(3) == 0 {
				result["exclusiveMaximum"] = 100
			}
		case 3:
			result = map[string]any{"type": "boolean"}
		case 4:
			result = map[string]any{"type": "array", "items": node(depth+1, from)}
			if rng.IntN(3) == 0 {
				result["uniqueItems"] = rng.IntN(2) == 0
			}
		case 5, 6:
			properties := map[string]any{}
			var required []string
			for index := range 1 + rng.IntN(4) {
				name := fmt.Sprintf("f%d", index)
				properties[name] = node(depth+1, from)
				if rng.IntN(2) == 0 {
					required = append(required, name)
				}
			}
			result = map[string]any{"type": "object", "properties": properties}
			if len(required) > 0 {
				result["required"] = required
			}
		case 7:
			result = map[string]any{"anyOf": []any{node(depth+1, from), map[string]any{"type": "null"}}}
		default:
			if from < count {
				return map[string]any{"$ref": fmt.Sprintf("#/$defs/T%d", from+rng.IntN(count-from))}
			}
			result = map[string]any{"type": "string", "format": "date-time"}
		}
		switch rng.IntN(8) {
		case 0:
			result["description"] = "generated field"
		case 1:
			result["examples"] = []any{"sample"}
		case 2:
			result["deprecated"] = true
		case 3:
			result["title"] = "Generated"
		}
		return result
	}
	for index := range count {
		definitions[fmt.Sprintf("T%d", index)] = node(1, index+1)
	}
	root := node(0, 0)
	if root["type"] != "object" {
		root = map[string]any{"type": "object", "properties": map[string]any{"value": root}}
	}
	if count > 0 {
		root["$defs"] = definitions
	}
	encoded, _ := json.Marshal(root)
	return encoded
}
