package aistudio

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// JSON Schema 本地 $ref 内联与七个省略字段（v0.3.18/v0.3.19 评估的第 4 项，用户 12-10 批）的测试。
//
// schemaEncodeBeforeFile 是改前（a3adaae）的 encodeFunctionDeclarationHint（不带与带 Strict）与 encodeResponseSchemaHint
// 对 schemaRefCorpus 各输入的结果，由仓库外的一次性生成器（go test -overlay 换回改前的 schema.go、tools.go）写出，不随代码重新生成。
// 为了让文件小，附上的完整 Schema 不逐字存（生成器核对过下面的形式）：
//   - function、strict：hinted 表示函数说明等于 appendSchemaHint(声明的说明, 前缀, 补齐 required 后的参数 Schema)，否则等于声明的说明；
//     strict 的线格式与 function 相同，不另存；
//   - response：wire 是根说明去掉附上的完整 Schema 之后的线格式（去完为空时为 null），hinted 表示根说明附了完整 Schema；
//   - input 为声明的说明与 Schema 的 SHA-256 前 8 字节：改了已有情形的输入时对照失效，测试报错。
const schemaEncodeBeforeFile = "testdata/schema_encode_before.json"

// schemaResponseHintPrefix 为结构化输出根说明附上完整 Schema 时的前缀
const schemaResponseHintPrefix = "The response must follow this JSON Schema: "

// schemaEncodeRecord 为一种编码的结果，格式见 schemaEncodeBeforeFile
type schemaEncodeRecord struct {
	Wire   json.RawMessage `json:"wire,omitempty"`
	Hinted bool            `json:"hinted,omitempty"`
	Hint   int64           `json:"hint,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// schemaEncodeBefore 为改前文件里的一个情形
type schemaEncodeBefore struct {
	Input    string             `json:"input"`
	Function schemaEncodeRecord `json:"function"`
	Strict   schemaEncodeRecord `json:"strict"`
	Response schemaEncodeRecord `json:"response"`
}

// schemaFunctionRecord 按改前文件的格式记下现在的函数声明编码结果
func schemaFunctionRecord(t testing.TB, c schemaRefCorpusCase, strict bool) schemaEncodeRecord {
	t.Helper()
	wire, hint, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Description: c.description, Parameters: c.schema, Strict: strict})
	if err != nil {
		return schemaEncodeRecord{Error: err.Error()}
	}
	encoded, _ := json.Marshal(wire[2])
	description, _ := wire[1].(string)
	record := schemaEncodeRecord{Wire: encoded, Hint: hint}
	switch description {
	case c.description:
	case appendSchemaHint(c.description, strictSchemaHintPrefix, defineRequiredProperties(normalizeFunctionParameters(c.schema))):
		record.Hinted = true
	default:
		t.Fatalf("%s: 函数说明既不是声明的说明，也不是附上完整 Schema 的形式: %q", c.name, description)
	}
	return record
}

// schemaResponseRecord 按改前文件的格式记下现在的结构化输出编码结果
func schemaResponseRecord(t testing.TB, c schemaRefCorpusCase) schemaEncodeRecord {
	t.Helper()
	wire, hint, err := encodeResponseSchemaHint(c.schema)
	if err != nil {
		return schemaEncodeRecord{Error: err.Error()}
	}
	record := schemaEncodeRecord{Hint: hint}
	if hint > 0 {
		full, _ := wireDescription(wire)
		var compact bytes.Buffer
		if err := json.Compact(&compact, c.schema); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		stripped, ok := strings.CutSuffix(full, schemaResponseHintPrefix+compact.String())
		base := strings.TrimSuffix(stripped, "\n")
		if !ok || appendSchemaHint(base, schemaResponseHintPrefix, c.schema) != full || schemaHintChars(base, full) != hint {
			t.Fatalf("%s: 根说明不是附上完整 Schema 的形式: %q", c.name, full)
		}
		record.Hinted = true
		wire = schemaWithRootDescription(wire, base)
	}
	record.Wire, _ = json.Marshal(wire)
	return record
}

// schemaWithRootDescription 返回根说明换成 description（空时为 null）的线格式副本
func schemaWithRootDescription(wire []any, description string) []any {
	wire = setWireField(slices.Clone(wire), 2, description)
	if description == "" {
		wire[2] = nil
	}
	return wire
}

// schemaRefTriggered 判断输入是否带本批的触发条件：根 $defs/definitions 为 object，或出现七个省略字段之一（按子串判断，宽于编码器实际走到的位置）
func schemaRefTriggered(raw json.RawMessage) bool {
	var root map[string]any
	if json.Unmarshal(raw, &root) == nil {
		for _, key := range []string{"$defs", "definitions"} {
			if _, ok := root[key].(map[string]any); ok {
				return true
			}
		}
	}
	for keyword := range unwiredSchemaKeywords {
		if bytes.Contains(raw, []byte(`"`+keyword+`"`)) {
			return true
		}
	}
	return false
}

// schemaEncodeImprovements 为改前出错、现在成功的情形（名称/function、strict 或 response）。当前语料里没有：
// 改前出错的都是超过上限或降级后仍编码失败，新的编码同样失败，按改前方式编码得到同一个错误
var schemaEncodeImprovements = map[string]bool{}

// schemaRootRefCases 为根节点就是 $ref 的结构化输出情形：根说明现在取被引用定义的说明（改前的降级结果没有），
// 附上完整 Schema 时多一个连接的换行，附加字数比改前多 1
var schemaRootRefCases = map[string]bool{"zod_root_ref": true, "recursive_tree_root": true}

// schemaRefWant 为带触发条件的情形现在应有的线格式：function 为函数参数，response 为结构化输出去掉附上的完整 Schema 之后的
// （空时与 function 相同）。schemaWantBefore 表示与改前相同（不内联或按改前方式编码），schemaWantReference 表示等于对照用的
// 朴素内联（schemaReferenceInline）再编码
type schemaRefWant struct {
	function, response string
}

const (
	schemaWantBefore    = "before"
	schemaWantReference = "reference"
)

// schemaRefWants 为语料里手写情形的期望线格式（逐条核对过）；refs_500、def_chain_60 与生成的情形见 schemaRefWantFor
var schemaRefWants = map[string]schemaRefWant{
	"existing_function_fallback":     {function: `[6,null,null,null,null,null,[["count",[3,null,"The value must be: 3",null,null,null,null,null,null,null,3,3]],["id",[1]],["level",[1,null,"Allowed values: [1,2,3]"]],["tags",[5,null,null,null,null,[1]]]],["id"]]`},
	"existing_response_fallback":     {function: `[6,null,null,null,null,null,[["score",[2]],["tags",[5,null,null,null,null,[1]]]]]`},
	"existing_relax_fallback":        {function: `[6,null,null,null,null,null,[["tags",[5,null,null,null,null,[1]]]]]`},
	"existing_unique_items":          {function: `[6,null,null,null,null,null,[["ids",[5,null,null,null,null,[1]]]]]`},
	"pydantic":                       {function: schemaPydanticPersonWire},
	"pydantic_definitions":           {function: schemaPydanticPersonWire},
	"zod_root_ref":                   {function: `[6,null,"A query",null,null,null,[["limit",[3,null,null,null,null,null,null,null,null,null,1]],["q",[1,null,"search text"]]],["q"]]`},
	"ref_escape":                     {function: `[6,null,null,null,null,null,[["x",[1]],["y",[3]]]]`},
	"ref_annotation_override":        {function: `[6,null,null,null,null,null,[["mode",[1,null,"override description",null,["a","b"]]]]]`},
	"ref_unwired_annotation_sibling": {function: `[6,null,null,null,null,null,[["name",[1,null,null,null,null,null,null,null,null,null,null,null,1]]]]`},
	"ref_structural_sibling":         {function: `[6,null,null,null,null,null,[["obj",[6,null,null,null,null,null,[["extra",[3]]]]]]]`},
	"ref_type_sibling":               {function: `[6,null,null,null,null,null,[["s",[1]]]]`},
	"ref_nullable_sibling":           {function: `[6,null,null,null,null,null,[["s",[1,null,null,true]]]]`},
	"ref_required_sibling": {
		function: `[6,null,null,null,null,null,[["p",[6,null,null,null,null,null,[["a",[1]]],["a"]]]]]`,
		response: `[6,null,null,null,null,null,[["p",[1,null,null,null,null,null,null,["a"]]]]]`,
	},
	"ref_true_target":                    {function: `[6,null,null,null,null,null,[["a",[1]],["b",[1]]]]`},
	"ref_false_target":                   {function: `[6,null,null,null,null,null,[["a",[1]],["b",[1]]]]`},
	"ref_in_values":                      {function: `[6,null,null,null,null,null,[["a",[6]],["b",[1,null,"Allowed values: [{\"$ref\":\"#/$defs/S\"}]"]],["c",[6,null,"The value must be: {\"$ref\":\"#/$defs/S\"}"]],["d",[1]]]]`},
	"ref_property_named_ref":             {function: `[6,null,null,null,null,null,[["$ref",[1]],["s",[1]]],["$ref"]]`},
	"ref_examples_value":                 {function: `[6,null,null,null,null,null,[["a",[1]]]]`},
	"defs_unused":                        {function: `[6,null,null,null,null,null,[["a",[1]]]]`},
	"defs_empty":                         {function: `[6,null,null,null,null,null,[["a",[3]]]]`},
	"refs_501":                           {function: schemaWantBefore, response: schemaWantBefore},
	"def_600kb_twice":                    {function: schemaWantBefore, response: schemaWantBefore},
	"def_chain_70":                       {function: schemaWantBefore, response: schemaWantBefore},
	"critic_probe":                       {function: schemaWantBefore, response: schemaWantBefore},
	"not_chain_probe":                    {function: schemaWantBefore, response: schemaWantBefore},
	"budget_100kb_400refs":               {function: schemaWantBefore, response: schemaWantBefore},
	"recursive_tree_root":                {function: `[6,null,"A tree node",null,null,null,[["children",[5,null,null,null,null,[1]]],["value",[1]]],["value"]]`},
	"recursive_property":                 {function: `[6,null,null,null,null,null,[["head",[6,null,null,null,null,null,[["next",[1]],["v",[3]]]]]]]`},
	"mutual_recursion":                   {function: `[6,null,null,null,null,null,[["start",[6,null,null,null,null,null,[["b",[6,null,null,null,null,null,[["a",[1]],["n",[2]]]]]]]]]]`},
	"deep_pointer":                       {function: `[6,null,null,null,null,null,[["x",[1]]]]`},
	"external_ref":                       {function: `[6,null,null,null,null,null,[["a",[1]],["x",[1]]]]`},
	"hash_ref":                           {function: `[6,null,null,null,null,null,[["a",[1]],["self",[1]]]]`},
	"nested_defs":                        {function: `[6,null,null,null,null,null,[["a",[6,null,null,null,null,null,[["s",[1]],["t",[1]]]]]]]`},
	"both_defs_definitions":              {function: `[6,null,null,null,null,null,[["a",[1]],["b",[3]]]]`},
	"ref_nullable_anyof":                 {function: `[6,null,null,null,null,null,[["a",[6,null,null,true,null,null,null,null,null,null,null,null,null,null,null,null,null,[[6,null,null,null,null,null,[["x",[3]]]]]]]]]`},
	"ref_prefix_items":                   {function: `[6,null,null,null,null,null,[["pair",[5,null,null,null,null,[1,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[1],[3]]]]]]]`},
	"ref_allof":                          {function: `[6,null,null,null,null,null,[["item",[6,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[6,null,null,null,null,null,[["id",[1]]]],[6,null,null,null,null,null,[["name",[1]]]]]]]]]`},
	"ref_missing_target":                 {function: `[6,null,null,null,null,null,[["a",[1]],["x",[1]]]]`},
	"ref_to_ref":                         {function: `[6,null,null,null,null,null,[["when",[1,"date-time"]]]]`},
	"ref_title_sibling":                  {function: `[6,null,null,null,null,null,[["s",[1]]]]`},
	"response_undefined_required":        {function: `[6,null,null,null,null,null,[["item",[6,null,null,null,null,null,[["a",[1]],["missing",[1]]],["a","missing"]]]]]`, response: schemaWantBefore},
	"response_root_required_undefined":   {function: `[6,null,null,null,null,null,[["s",[1]],["t",[1]]],["s","t"]]`, response: schemaWantBefore},
	"kw_exclusive_maximum":               {function: `[6,null,null,null,null,null,[["score",[2,null,null,null,null,null,null,null,null,null,null,10]]]]`},
	"kw_unique_items":                    {function: `[6,null,null,null,null,null,[["ids",[5,null,null,null,null,[1]]]]]`},
	"kw_multiple_of":                     {function: `[6,null,null,null,null,null,[["n",[3]]]]`},
	"kw_examples":                        {function: `[6,null,null,null,null,null,[["city",[1]]]]`},
	"kw_deprecated":                      {function: `[6,null,null,null,null,null,[["old",[1]]]]`},
	"kw_read_only":                       {function: `[6,null,null,null,null,null,[["id",[1]]]]`},
	"kw_write_only":                      {function: `[6,null,null,null,null,null,[["secret",[1]]]]`},
	"kw_false_booleans":                  {function: `[6,null,null,null,null,null,[["a",[5,null,null,null,null,[1]]],["b",[1]]]]`},
	"kw_additional_properties":           {function: `[6]`},
	"kw_in_anyof":                        {function: `[6,null,null,null,null,null,[["v",[5,null,null,true,null,[3],null,null,null,null,null,null,null,null,null,null,null,[[5,null,null,null,null,[3]],[1]]]]]]`},
	"kw_in_not":                          {function: `[6,null,null,null,null,null,[["odd",[3]]]]`},
	"def_required_depth_root":            {function: schemaWantBefore, response: schemaWantBefore},
	"def_required_depth_64":              {function: schemaWantBefore, response: schemaWantBefore},
	"ref_in_not_exclusive_minimum":       {function: `[6,null,null,null,null,null,[["n",[2]]]]`},
	"kw_in_not_exclusive_maximum":        {function: `[6,null,null,null,null,null,[["neg",[2]]]]`},
	"kw_in_not_unique_items":             {function: `[6,null,null,null,null,null,[["dups",[5,null,null,null,null,[1]]]]]`},
	"kw_elsewhere_not_exclusive_minimum": {function: `[6,null,null,null,null,null,[["n",[2]],["tags",[5,null,null,null,null,[1]]]]]`},
	"kw_prefix_items_required_undefined": {
		function: `[6,null,null,null,null,null,[["pair",[5,null,null,null,null,[6,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[6,null,null,null,null,null,[["a",[1]],["b",[1]]],["a","b"]],[1]]]]],["tags",[5,null,null,null,null,[1]]]]]`,
		response: schemaWantBefore,
	},
	"kw_not_required_undefined": {
		function: `[6,null,null,null,null,null,[["a",[1]],["b",[1]]],null,null,null,null,null,null,null,null,null,null,null,null,[6,null,null,null,null,null,[["a",[1]],["b",[1]]],["a","b"]]]`,
		response: schemaWantBefore,
	},
	"kw_in_double_not": {function: `[6,null,null,null,null,null,[["v",[3,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[3,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[3]]]]]]`},
	"kw_in_items_root": {function: `[5,null,null,null,null,[2]]`},
	// not 里省略了 additionalProperties、propertyNames、prefixItems：删除 not（不发“object 且不是 object”“array 且不是 array”）
	"kw_in_not_additional_properties": {function: `[6,null,null,null,null,null,[["o",[6,null,null,null,null,null,[["a",[1]]]]],["t",[1]]]]`},
	"kw_in_not_property_names":        {function: `[6,null,null,null,null,null,[["o",[6,null,null,null,null,null,[["a",[1]]]]],["t",[1]]]]`},
	"kw_in_not_prefix_items":          {function: `[6,null,null,null,null,null,[["p",[5,null,null,null,null,[1]]],["t",[1]]]]`},
	// not 内 anyOf 的 multipleOf 分支放宽、去掉，只剩 minimum:100 的分支：v 为小于 100 的整数（原 Schema 还要求是奇数）
	"kw_in_not_anyof_branch": {function: `[6,null,null,null,null,null,[["v",[3,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[3,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[3,null,null,null,null,null,null,null,null,null,100]]]]]]]`},
	// not 内 oneOf 的 multipleOf 分支放宽：oneOf 要求恰好一个分支成立，不能只去掉这个分支（会排除原 Schema 接受的非负偶数），删除整个 not
	"kw_in_not_oneof_branch":             {function: `[6,null,null,null,null,null,[["v",[3]]]]`},
	"kw_not_required_undefined_depth_64": {function: schemaWantBefore, response: schemaWantBefore},
	// not 里值为 false 的属性删去不发：删除 not（不发“object 且不是 object”）
	"false_prop_in_not_defs":     {function: `[6,null,null,null,null,null,[["o",[6,null,null,null,null,null,[["a",[1]]]]],["x",[1]]]]`},
	"false_prop_in_not_examples": {function: `[6,null,null,null,null,null,[["o",[6,null,null,null,null,null,[["a",[1]]]]],["t",[1]]]]`},
	"false_prop_in_not_ref":      {function: `[6,null,null,null,null,null,[["o",[6]]]]`},
	"false_prop_in_not_partial":  {function: `[6,null,null,null,null,null,[["o",[6]],["t",[1]]]]`},
	// not 内 oneOf 的分支里值为 false 的属性删去不发：删除整个 not（只去掉这个分支会成了“不能有属性”，与原 Schema 不相交）
	"false_prop_in_not_oneof": {function: `[6,null,null,null,null,null,[["o",[6]],["t",[1]]]]`},
	// not 里删去的 not:true、not:{} 与没能改写为 minLength 的空串排除：删除外层的 not；改写为 minLength 1 的照常发出
	"not_true_in_not":                {function: `[6,null,null,null,null,null,[["s",[1]],["t",[1]]]]`},
	"not_empty_object_in_not":        {function: `[6,null,null,null,null,null,[["o",[6]],["t",[1]]]]`},
	"not_empty_string_in_not":        {function: `[6,null,null,null,null,null,[["t",[1]],["v",[3,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[3],[1]]]]]]`},
	"not_scalar_empty_string_in_not": {function: `[6,null,null,null,null,null,[["t",[1]],["v",[3,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[3],[1]]]]]]`},
	"not_array_empty_string_in_not":  {function: `[6,null,null,null,null,null,[["t",[1]],["v",[3,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[[3],[1]]]]]]`},
	"not_empty_string_exact_in_not":  {function: `[6,null,null,null,null,null,[["t",[1]],["v",[1,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,null,[1,null,null,null,null,null,null,null,null,null,null,null,1]]]]]`},
}

// schemaPydanticPersonWire 为 pydantic 情形内联后的参数线格式：address 与 manager 展开 Address（zip 可为 null），roles 的元素展开 Role 枚举，
// manager 的 null 分支变为 nullable；title 不发送
const schemaPydanticPersonWire = `[6,null,null,null,null,null,[` +
	`["address",[6,null,null,null,null,null,[["city",[1]],["street",[1]],["zip",[1,null,null,true,null,null,null,null,null,null,null,null,null,null,null,null,null,[[1]]]]],["street","city"]]],` +
	`["manager",[6,null,null,true,null,null,null,null,null,null,null,null,null,null,null,null,null,[[6,null,null,null,null,null,[["city",[1]],["street",[1]],["zip",[1,null,null,true,null,null,null,null,null,null,null,null,null,null,null,null,null,[[1]]]]],["street","city"]]]]],` +
	`["name",[1,null,"Full name"]],` +
	`["roles",[5,null,null,null,null,[1,null,null,null,["admin","member","guest"]]]]` +
	`],["name","address"]]`

// schemaRefWantFor 返回带触发条件的情形的期望线格式
func schemaRefWantFor(t *testing.T, c schemaRefCorpusCase) schemaRefWant {
	t.Helper()
	switch {
	case c.name == "refs_500":
		// 500 个属性都展开为 integer
		entries := make([]string, 0, 500)
		for index := range 500 {
			entries = append(entries, fmt.Sprintf(`["p%03d",[3]]`, index))
		}
		wire := `[6,null,null,null,null,null,[` + strings.Join(entries, ",") + `]]`
		return schemaRefWant{function: wire, response: wire}
	case c.name == "def_chain_60":
		// 60 层 object（各有属性 n），最里面为 string
		wire := `[1]`
		for range 60 {
			wire = `[6,null,null,null,null,null,[["n",` + wire + `]]]`
		}
		wire = `[6,null,null,null,null,null,[["a",` + wire + `]]]`
		return schemaRefWant{function: wire, response: wire}
	case c.name == "pydantic_large" || strings.HasPrefix(c.name, "generated_"):
		return schemaRefWant{function: schemaWantReference, response: schemaWantReference}
	}
	want, ok := schemaRefWants[c.name]
	if !ok {
		t.Fatalf("%s 带触发条件，schemaRefWants 里没有期望的线格式", c.name)
	}
	if want.response == "" {
		want.response = want.function
	}
	return want
}

// schemaReferenceInline 为对照用的朴素内联：只有 $ref 一个键、指向根 $defs 的节点整个换成定义（定义里的引用同样替换），删除根 $defs。
// 遍历所有位置，只适用于不递归、$ref 旁没有其他字段、取值里没有 $ref 的 Schema（pydantic_large 与生成的情形）
func schemaReferenceInline(t *testing.T, raw json.RawMessage) json.RawMessage {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var root map[string]any
	if err := decoder.Decode(&root); err != nil {
		t.Fatal(err)
	}
	definitions, _ := root["$defs"].(map[string]any)
	delete(root, "$defs")
	var walk func(value any, depth int) any
	walk = func(value any, depth int) any {
		if depth > 200 {
			t.Fatal("对照内联遇到循环引用")
		}
		switch node := value.(type) {
		case map[string]any:
			if ref, ok := node["$ref"].(string); ok && len(node) == 1 {
				name, local := strings.CutPrefix(ref, "#/$defs/")
				definition, defined := definitions[name]
				if !local || !defined {
					t.Fatalf("对照内联找不到 %s", ref)
				}
				return walk(definition, depth+1)
			}
			copied := make(map[string]any, len(node))
			for key, child := range node {
				copied[key] = walk(child, depth+1)
			}
			return copied
		case []any:
			copied := make([]any, len(node))
			for index, child := range node {
				copied[index] = walk(child, depth+1)
			}
			return copied
		}
		return value
	}
	encoded, err := json.Marshal(walk(root, 0))
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// schemaReferenceWire 返回对照内联再编码的线格式；response 为真时按结构化输出（不补齐 required，根说明换成 description）
func schemaReferenceWire(t *testing.T, c schemaRefCorpusCase, response bool) string {
	t.Helper()
	raw := c.schema
	if !response {
		raw = defineRequiredProperties(normalizeFunctionParameters(raw))
	}
	wire, err := encodeJSONSchema(schemaReferenceInline(t, raw))
	if err != nil {
		t.Fatalf("%s: 对照内联后编码失败: %v", c.name, err)
	}
	if response {
		description, _ := wireDescription(wire)
		wire = schemaWithRootDescription(wire, description)
	}
	encoded, _ := json.Marshal(wire)
	return string(encoded)
}

// TestSchemaEncodeBeforeDifferential 语料的每个输入与改前的结果对照：
//   - (a) 改前出错时，现在是同一个错误，或者是列在 schemaEncodeImprovements 里的成功；
//   - (b) 改前成功的函数声明（不带与带 strict）现在也成功，说明（是否附上完整 Schema）与附加字数相同；
//   - (c) 结构化输出是否附上完整 Schema 与附上的文字相同，附加字数相同（根节点就是 $ref 的 schemaRootRefCases 多 1）；
//   - (d) 没有触发条件（根 $defs/definitions、七个省略字段）时线格式逐字节相同；
//   - (e) 有触发条件时线格式等于 schemaRefWantFor 给出的期望
func TestSchemaEncodeBeforeDifferential(t *testing.T) {
	data, err := os.ReadFile(schemaEncodeBeforeFile)
	if err != nil {
		t.Fatal(err)
	}
	var before map[string]schemaEncodeBefore
	if err := json.Unmarshal(data, &before); err != nil {
		t.Fatal(err)
	}
	cases := schemaRefCorpus()
	if len(before) != len(cases) {
		t.Fatalf("改前文件有 %d 个情形，语料有 %d 个：新情形要在 %s 里补上改前的结果", len(before), len(cases), schemaEncodeBeforeFile)
	}
	var triggered, identical, rootRef int
	for _, c := range cases {
		old, ok := before[c.name]
		if !ok {
			t.Fatalf("%s 不在 %s 里", c.name, schemaEncodeBeforeFile)
		}
		digest := sha256.Sum256([]byte(c.description + "\x00" + string(c.schema)))
		if hex.EncodeToString(digest[:8]) != old.Input {
			t.Fatalf("%s 的输入与改前文件记录的不同：已有情形的输入不能改", c.name)
		}
		function := schemaFunctionRecord(t, c, false)
		strict := schemaFunctionRecord(t, c, true)
		if !bytes.Equal(function.Wire, strict.Wire) {
			t.Errorf("%s: strict 的线格式与不带 strict 的不同:\n%s\n%s", c.name, strict.Wire, function.Wire)
		}
		response := schemaResponseRecord(t, c)
		isTriggered := schemaRefTriggered(c.schema)
		if isTriggered {
			triggered++
		}
		var want schemaRefWant
		if isTriggered {
			want = schemaRefWantFor(t, c)
		}
		for _, mode := range []struct {
			name     string
			old, now schemaEncodeRecord
			want     string
		}{
			{name: "function", old: old.Function, now: function, want: want.function},
			{name: "strict", old: old.Strict, now: strict},
			{name: "response", old: old.Response, now: response, want: want.response},
		} {
			label := c.name + "/" + mode.name
			if mode.old.Error != "" {
				switch {
				case mode.now.Error == mode.old.Error:
				case mode.now.Error == "" && schemaEncodeImprovements[label]:
				default:
					t.Errorf("%s: 改前出错 %q，现在 %q", label, mode.old.Error, mode.now.Error)
				}
				continue
			}
			if mode.now.Error != "" {
				t.Errorf("%s: 改前成功，现在出错 %q", label, mode.now.Error)
				continue
			}
			wantHint := mode.old.Hint
			if mode.name == "response" && schemaRootRefCases[c.name] {
				wantHint++
				rootRef++
			}
			if mode.now.Hinted != mode.old.Hinted || mode.now.Hint != wantHint {
				t.Errorf("%s: 附上完整 Schema %v、%d 字，期望 %v、%d 字（改前 %d 字）", label, mode.now.Hinted, mode.now.Hint, mode.old.Hinted, wantHint, mode.old.Hint)
			}
			if mode.name == "strict" {
				continue
			}
			wantWire := string(mode.old.Wire)
			switch {
			case !isTriggered || mode.want == schemaWantBefore:
			case mode.want == schemaWantReference:
				wantWire = schemaReferenceWire(t, c, mode.name == "response")
			default:
				wantWire = mode.want
			}
			if string(mode.now.Wire) != wantWire {
				t.Errorf("%s: 线格式\n%s\n期望\n%s\n改前\n%s", label, schemaClip(string(mode.now.Wire)), schemaClip(wantWire), schemaClip(string(mode.old.Wire)))
			}
			if string(mode.now.Wire) == string(mode.old.Wire) {
				identical++
			}
		}
	}
	if rootRef != len(schemaRootRefCases) {
		t.Errorf("schemaRootRefCases 里有 %d 个情形没有检查到", len(schemaRootRefCases)-rootRef)
	}
	t.Logf("%d 个输入，%d 个带触发条件，函数参数与结构化输出线格式与改前相同的 %d 处", len(cases), triggered, identical)
}

// schemaClip 截短失败信息里过长的线格式
func schemaClip(text string) string {
	if len(text) > 600 {
		return text[:600] + "…"
	}
	return text
}

// schemaRefCase 按名称取语料里的输入
func schemaRefCase(t *testing.T, name string) schemaRefCorpusCase {
	t.Helper()
	for _, c := range schemaRefCorpus() {
		if c.name == name {
			return c
		}
	}
	t.Fatalf("语料里没有 %s", name)
	return schemaRefCorpusCase{}
}

// schemaLegacyFunction、schemaLegacyResponse 为按改前方式编码的结果（与改前逐字节相同，见 TestSchemaLegacyModeMatchesBefore）
func schemaLegacyFunction(c schemaRefCorpusCase) ([]any, int64, error) {
	declaration := FunctionDeclaration{Name: "probe", Description: c.description, Parameters: c.schema}
	raw := defineRequiredProperties(normalizeFunctionParameters(declaration.Parameters))
	return encodeFunctionDeclarationWith(declaration, raw, raw, false, true)
}

func schemaLegacyResponse(c schemaRefCorpusCase) ([]any, int64, error) {
	return encodeResponseSchemaWith(c.schema, c.schema, false, true)
}

// schemaSameResult 比较两次编码的线格式、附加字数与错误
func schemaSameResult(t *testing.T, label string, wire []any, hint int64, err error, wantWire []any, wantHint int64, wantErr error) {
	t.Helper()
	got, _ := json.Marshal(wire)
	want, _ := json.Marshal(wantWire)
	if !bytes.Equal(got, want) || hint != wantHint || fmt.Sprint(err) != fmt.Sprint(wantErr) {
		t.Errorf("%s: 得到 %s、%d、%v，期望 %s、%d、%v", label, got, hint, err, want, wantHint, wantErr)
	}
}

// TestSchemaLegacyModeMatchesBefore 按改前方式编码（新编码出错时的退路）对语料的每个输入与改前文件逐字节相同
func TestSchemaLegacyModeMatchesBefore(t *testing.T) {
	data, err := os.ReadFile(schemaEncodeBeforeFile)
	if err != nil {
		t.Fatal(err)
	}
	var before map[string]schemaEncodeBefore
	if err := json.Unmarshal(data, &before); err != nil {
		t.Fatal(err)
	}
	for _, c := range schemaRefCorpus() {
		old := before[c.name]
		wire, hint, err := schemaLegacyFunction(c)
		got := schemaEncodeRecord{Hint: hint}
		if err != nil {
			got = schemaEncodeRecord{Error: err.Error()}
		} else {
			got.Wire, _ = json.Marshal(wire[2])
			got.Hinted = wire[1] != nil && wire[1] != any(c.description)
		}
		if got.Error != old.Function.Error || !bytes.Equal(got.Wire, old.Function.Wire) || got.Hint != old.Function.Hint || got.Hinted != old.Function.Hinted {
			t.Errorf("%s: 按改前方式编码的函数声明 %+v，改前 %+v", c.name, got, old.Function)
		}
		wire, hint, err = schemaLegacyResponse(c)
		if err != nil {
			if err.Error() != old.Response.Error {
				t.Errorf("%s: 按改前方式编码的结构化输出出错 %v，改前 %q", c.name, err, old.Response.Error)
			}
			continue
		}
		if hint > 0 {
			description, _ := wireDescription(wire)
			wire = schemaWithRootDescription(wire, strings.TrimSuffix(strings.TrimSuffix(description, schemaResponseHintPrefix+compactSchema(t, c.schema)), "\n"))
		}
		encoded, _ := json.Marshal(wire)
		if !bytes.Equal(encoded, old.Response.Wire) || hint != old.Response.Hint {
			t.Errorf("%s: 按改前方式编码的结构化输出 %s、%d，改前 %s、%d", c.name, encoded, hint, old.Response.Wire, old.Response.Hint)
		}
	}
}

func compactSchema(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		t.Fatal(err)
	}
	return compact.String()
}

// TestSchemaRefExactWire pydantic、对应的结构化输出与 zod 默认写法（根 $ref 加 $schema）内联后精确编码，完整 Schema 照旧附上
func TestSchemaRefExactWire(t *testing.T) {
	pydantic := schemaRefCase(t, "pydantic")
	wire, hint, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "create_person", Description: pydantic.description, Parameters: pydantic.schema})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(wire[2])
	if string(encoded) != schemaPydanticPersonWire {
		t.Fatalf("pydantic 参数线格式\n%s\n期望\n%s", encoded, schemaPydanticPersonWire)
	}
	wantDescription := pydantic.description + "\n" + strictSchemaHintPrefix + compactSchema(t, pydantic.schema)
	if wire[1] != any(wantDescription) || hint != schemaHintChars(pydantic.description, wantDescription) {
		t.Fatalf("pydantic 说明 %q（%d 字），期望原说明加完整 Schema", wire[1], hint)
	}

	response, hint, err := encodeResponseSchemaHint(pydantic.schema)
	if err != nil {
		t.Fatal(err)
	}
	wantRoot := schemaResponseHintPrefix + compactSchema(t, pydantic.schema)
	if description, _ := wireDescription(response); description != wantRoot || hint != int64(len([]rune(wantRoot))) {
		t.Fatalf("pydantic 结构化输出根说明 %q（%d 字），期望附上完整 Schema", description, hint)
	}
	encoded, _ = json.Marshal(schemaWithRootDescription(response, ""))
	if string(encoded) != schemaPydanticPersonWire {
		t.Fatalf("pydantic 结构化输出线格式\n%s\n期望\n%s", encoded, schemaPydanticPersonWire)
	}

	zod := schemaRefCase(t, "zod_root_ref")
	inlined, ok := inlineSchemaRefs(zod.schema)
	const wantInlined = `{"$schema":"http://json-schema.org/draft-07/schema#","additionalProperties":false,"description":"A query","properties":{"limit":{"minimum":1,"type":"integer"},"q":{"description":"search text","type":"string"}},"required":["q"],"type":"object"}`
	if !ok || string(inlined) != wantInlined {
		t.Fatalf("zod 内联结果 %v\n%s\n期望\n%s", ok, inlined, wantInlined)
	}
	wire, _, err = encodeFunctionDeclarationHint(FunctionDeclaration{Name: "search", Parameters: zod.schema})
	encoded, _ = json.Marshal(wire[2])
	if err != nil || string(encoded) != schemaRefWants["zod_root_ref"].function {
		t.Fatalf("zod 参数线格式 %s，err=%v", encoded, err)
	}
}

// TestSchemaRefEdgeCases 内联的各个边界情形
func TestSchemaRefEdgeCases(t *testing.T) {
	inline := func(t *testing.T, name string) (string, bool) {
		t.Helper()
		out, ok := inlineSchemaRefs(schemaRefCase(t, name).schema)
		return string(out), ok
	}
	t.Run("转义", func(t *testing.T) {
		const want = `{"properties":{"x":{"type":"string"},"y":{"type":"integer"}},"type":"object"}`
		if out, ok := inline(t, "ref_escape"); !ok || out != want {
			t.Fatalf("~1、~0 转义: %v %s", ok, out)
		}
	})
	t.Run("注解覆盖定义", func(t *testing.T) {
		const want = `{"properties":{"mode":{"$comment":"c","default":"a","description":"override description","enum":["a","b"],"title":"Picked","type":"string"}},"type":"object"}`
		if out, ok := inline(t, "ref_annotation_override"); !ok || out != want {
			t.Fatalf("注解覆盖: %v %s", ok, out)
		}
		const unwired = `{"properties":{"name":{"deprecated":true,"examples":["x"],"minLength":1,"readOnly":false,"type":"string"}},"type":"object"}`
		if out, ok := inline(t, "ref_unwired_annotation_sibling"); !ok || out != unwired {
			t.Fatalf("七个字段里的注解: %v %s", ok, out)
		}
	})
	t.Run("并列结构字段不展开", func(t *testing.T) {
		for name, ref := range map[string]string{
			"ref_structural_sibling": `"obj":{"$ref":"#/$defs/Base","properties":{"extra":{"type":"integer"}}}`,
			"ref_type_sibling":       `"s":{"$ref":"#/$defs/S","type":"string"}`,
			"ref_nullable_sibling":   `"s":{"$ref":"#/$defs/S","nullable":true}`,
			"ref_required_sibling":   `"p":{"$ref":"#/$defs/P","required":["a"]}`,
		} {
			if out, ok := inline(t, name); !ok || !strings.Contains(out, ref) {
				t.Errorf("%s: 带结构字段的 $ref 不应展开: %s", name, out)
			}
		}
		// 降级编码，附上完整 Schema；obj 只有并列的 extra，不带定义里的 required:[y]（上游会以 property is not defined 拒绝）
		c := schemaRefCase(t, "ref_structural_sibling")
		wire, hint, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema})
		encoded, _ := json.Marshal(wire[2])
		if err != nil || hint == 0 || string(encoded) != `[6,null,null,null,null,null,[["obj",[6,null,null,null,null,null,[["extra",[3]]]]]]]` {
			t.Fatalf("结构字段: %s hint=%d err=%v", encoded, hint, err)
		}
	})
	t.Run("true 与 false 目标不展开", func(t *testing.T) {
		for _, name := range []string{"ref_true_target", "ref_false_target"} {
			if out, ok := inline(t, name); !ok || !strings.Contains(out, `"a":{"$ref":`) {
				t.Errorf("%s: %s", name, out)
			}
		}
	})
	t.Run("取值里的 $ref 与名为 $ref 的属性不动", func(t *testing.T) {
		const values = `{"properties":{"a":{"default":{"$ref":"#/$defs/S"},"type":"object"},"b":{"enum":[{"$ref":"#/$defs/S"}]},"c":{"const":{"$ref":"#/$defs/S"}},"d":{"type":"string"}},"type":"object"}`
		if out, ok := inline(t, "ref_in_values"); !ok || out != values {
			t.Errorf("default、enum、const: %s", out)
		}
		const named = `{"properties":{"$ref":{"default":{"$ref":"#/$defs/S"},"type":"string"},"s":{"type":"string"}},"required":["$ref"],"type":"object"}`
		if out, ok := inline(t, "ref_property_named_ref"); !ok || out != named {
			t.Errorf("名为 $ref 的属性: %s", out)
		}
		const examples = `{"properties":{"a":{"examples":[{"$ref":"#/$defs/S"}],"type":"string"}},"type":"object"}`
		if out, ok := inline(t, "ref_examples_value"); !ok || out != examples {
			t.Errorf("examples: %s", out)
		}
	})
	t.Run("$defs 为 null 或不是 object、后面还有数据", func(t *testing.T) {
		// 后面多一个 } 或 ] 时 json.Decoder.More 为假，要读到结尾才知道
		for _, name := range []string{"defs_null", "defs_not_map", "defs_root_array", "defs_trailing_data", "defs_trailing_brace", "defs_trailing_bracket"} {
			c := schemaRefCase(t, name)
			if out, ok := inlineSchemaRefs(c.schema); ok || !bytes.Equal(out, c.schema) {
				t.Errorf("%s 应原样返回: %v %s", name, ok, out)
			}
		}
		c := schemaRefCase(t, "defs_null")
		wire, hint, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema})
		if err != nil || hint != 0 || wire[1] != nil {
			t.Fatalf("$defs:null 照旧精确编码、不附说明: %v %d %v", wire, hint, err)
		}
	})
	t.Run("没用到的 $defs", func(t *testing.T) {
		c := schemaRefCase(t, "defs_unused")
		wire, _, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Description: c.description, Parameters: c.schema})
		encoded, _ := json.Marshal(wire[2])
		if err != nil || string(encoded) != `[6,null,null,null,null,null,[["a",[1]]]]` || wire[1] != any(c.description+"\n"+strictSchemaHintPrefix+compactSchema(t, c.schema)) {
			t.Fatalf("精确编码并照旧附上完整 Schema: %s %q %v", encoded, wire[1], err)
		}
	})
	t.Run("展开次数上限", func(t *testing.T) {
		if out, ok := inlineSchemaRefs(schemaManyRefs(500)); !ok || bytes.Contains(out, []byte(`$ref`)) {
			t.Fatalf("500 次应全部展开: %v", ok)
		}
		raw := schemaManyRefs(501)
		if out, ok := inlineSchemaRefs(raw); ok || !bytes.Equal(out, raw) {
			t.Fatalf("501 次应整个不内联: %v", ok)
		}
	})
	t.Run("600 KB 的定义引用两次", func(t *testing.T) {
		c := schemaRefCase(t, "def_600kb_twice")
		if out, ok := inlineSchemaRefs(c.schema); ok || !bytes.Equal(out, c.schema) {
			t.Fatalf("超过字节上限应不内联: %v", ok)
		}
		wire, hint, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema})
		encoded, _ := json.Marshal(wire[2])
		if err != nil || hint != 0 || string(encoded) != `[6,null,null,null,null,null,[["a",[1]],["b",[1]]]]` {
			t.Fatalf("降级编码、超过 16 KB 不附: %s %d %v", encoded, hint, err)
		}
	})
	t.Run("超过 64 层与两个探针按改前方式编码", func(t *testing.T) {
		if _, ok := inlineSchemaRefs(schemaRefCase(t, "def_chain_60").schema); !ok {
			t.Fatal("60 层的定义链应内联")
		}
		for _, name := range []string{"def_chain_70", "critic_probe", "not_chain_probe"} {
			c := schemaRefCase(t, name)
			if out, ok := inlineSchemaRefs(c.schema); ok || !bytes.Equal(out, c.schema) {
				t.Errorf("%s 不应内联", name)
			}
			wire, hint, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema})
			legacyWire, legacyHint, legacyErr := schemaLegacyFunction(c)
			schemaSameResult(t, name+" 函数", wire, hint, err, legacyWire, legacyHint, legacyErr)
			wire, hint, err = encodeResponseSchemaHint(c.schema)
			legacyWire, legacyHint, legacyErr = schemaLegacyResponse(c)
			schemaSameResult(t, name+" 结构化输出", wire, hint, err, legacyWire, legacyHint, legacyErr)
			if err != nil {
				t.Errorf("%s 改前降级成功，现在出错: %v", name, err)
			}
		}
		// 只接受新字段、没有退路时 not 链探针整个被拒：退路是必需的
		c := schemaRefCase(t, "not_chain_probe")
		if _, _, err := encodeFunctionDeclarationWith(FunctionDeclaration{Name: "probe", Parameters: c.schema}, c.schema, c.schema, false, false); err == nil || !strings.Contains(err.Error(), "嵌套超过 64 层") {
			t.Fatalf("新编码应因 70 层的 not 链出错: %v", err)
		}
	})
	t.Run("编码器不走的位置不附说明", func(t *testing.T) {
		c := schemaRefCase(t, "kw_additional_properties")
		if _, hint, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema}); err != nil || hint != 0 {
			t.Fatalf("additionalProperties 里的 uniqueItems: hint=%d err=%v", hint, err)
		}
		if _, hint, err := encodeResponseSchemaHint(c.schema); err != nil || hint != 0 {
			t.Fatalf("结构化输出 additionalProperties 里的 uniqueItems: hint=%d err=%v", hint, err)
		}
	})
	t.Run("取值为 false 照旧附说明", func(t *testing.T) {
		c := schemaRefCase(t, "kw_false_booleans")
		if _, hint, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema}); err != nil || hint == 0 {
			t.Fatalf("uniqueItems:false 等: hint=%d err=%v", hint, err)
		}
	})
	t.Run("结构化输出定义里 required 未定义", func(t *testing.T) {
		// 内联的定义，以及省略了七个字段（改前整个降级）时 prefixItems、not 里的 required 列出未定义的属性：按改前方式编码。
		// 函数参数补齐过 required，照常精确编码；补齐不处理的 64 层节点除外，见下一个子测试
		for _, name := range []string{"response_undefined_required", "response_root_required_undefined", "kw_prefix_items_required_undefined", "kw_not_required_undefined", "kw_not_required_undefined_depth_64"} {
			c := schemaRefCase(t, name)
			wire, hint, err := encodeResponseSchemaHint(c.schema)
			legacyWire, legacyHint, legacyErr := schemaLegacyResponse(c)
			schemaSameResult(t, name, wire, hint, err, legacyWire, legacyHint, legacyErr)
		}
		for _, name := range []string{"kw_prefix_items_required_undefined", "kw_not_required_undefined"} {
			c := schemaRefCase(t, name)
			wire, _, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema})
			legacyWire, _, _ := schemaLegacyFunction(c)
			got, _ := json.Marshal(wire)
			legacy, _ := json.Marshal(legacyWire)
			if err != nil || bytes.Equal(got, legacy) {
				t.Errorf("%s: 函数参数应精确编码（不同于改前的降级）: %s err=%v", name, got, err)
			}
		}
	})
	t.Run("位于最大层数的 required 未定义", func(t *testing.T) {
		// 定义里位于 64 层的节点 required 补齐不处理：根 $ref 展开后上移到 63 层，被 properties 引用时仍在 64 层，都会发出去。
		// 内联后仍有未定义的属性时不内联，两种编码都等于改前的结果；后一种 defineRequiredProperties 看不到（它不补最深一层）
		for _, name := range []string{"def_required_depth_root", "def_required_depth_64"} {
			c := schemaRefCase(t, name)
			raw := defineRequiredProperties(normalizeFunctionParameters(c.schema))
			inlined, ok := inlineSchemaRefs(raw)
			if !ok || !schemaRequiresUndefined(inlined) {
				t.Fatalf("%s: 应能内联且内联后有未定义的属性: %v", name, ok)
			}
			wire, hint, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema})
			legacyWire, legacyHint, legacyErr := schemaLegacyFunction(c)
			schemaSameResult(t, name+" 函数", wire, hint, err, legacyWire, legacyHint, legacyErr)
			wire, hint, err = encodeResponseSchemaHint(c.schema)
			legacyWire, legacyHint, legacyErr = schemaLegacyResponse(c)
			schemaSameResult(t, name+" 结构化输出", wire, hint, err, legacyWire, legacyHint, legacyErr)
		}
		deep, _ := inlineSchemaRefs(schemaRefCase(t, "def_required_depth_64").schema)
		if !bytes.Equal(defineRequiredProperties(deep), deep) {
			t.Fatal("64 层的节点不应被 defineRequiredProperties 补齐")
		}
		// 不内联、省略了七个字段（根节点的 examples）的函数参数：63 层节点的 not 的子 Schema 位于 64 层，补齐不处理，
		// 精确编码会发出未定义的 zz（改前的降级形状没有 not）。新编码返回错误，按改前方式编码
		c := schemaRefCase(t, "kw_not_required_undefined_depth_64")
		declaration := FunctionDeclaration{Name: "probe", Parameters: c.schema}
		raw := defineRequiredProperties(normalizeFunctionParameters(c.schema))
		if !schemaRequiresUndefined(raw) {
			t.Fatal("64 层 not 里的 required 不应被补齐")
		}
		if _, _, err := encodeFunctionDeclarationWith(declaration, raw, raw, false, false); !errors.Is(err, errSchemaRequiresUndefined) {
			t.Fatalf("新编码应因 64 层未定义的 required 返回 errSchemaRequiresUndefined: %v", err)
		}
		wire, hint, err := encodeFunctionDeclarationHint(declaration)
		legacyWire, legacyHint, legacyErr := schemaLegacyFunction(c)
		schemaSameResult(t, "kw_not_required_undefined_depth_64 函数", wire, hint, err, legacyWire, legacyHint, legacyErr)
		if encoded, _ := json.Marshal(wire); bytes.Contains(encoded, []byte(`"zz"`)) {
			t.Fatalf("函数参数不应发出未定义的 zz: %s", schemaClip(string(encoded)))
		}
	})
	t.Run("not 之内省略的约束删除 not", func(t *testing.T) {
		// 改前整个降级（发出去的没有 not）的 Schema：not 的子 Schema 省略了约束（multipleOf、exclusiveMaximum、uniqueItems，
		// 内联或省略了七个字段时还有 exclusiveMinimum 等）就删除这个 not，不发出“整数且不是整数”这类无法满足的约束，照旧附完整 Schema。
		// 双重 not 里省略的约束只让外层少排除，照常保留；改前就精确编码的 Schema（not_exclusive_minimum_plain）照旧发出 not、不附说明
		// not 内 anyOf 的分支省略了约束时只去掉这个分支（kw_in_not_anyof_branch 留下 minimum:100 的分支，not 照常发出）
		for _, tc := range []struct {
			name string
			nots int
		}{
			{"kw_in_not", 0}, {"kw_in_not_exclusive_maximum", 0}, {"kw_in_not_unique_items", 0},
			{"kw_in_not_additional_properties", 0}, {"kw_in_not_property_names", 0}, {"kw_in_not_prefix_items", 0},
			{"ref_in_not_exclusive_minimum", 0}, {"kw_elsewhere_not_exclusive_minimum", 0},
			{"kw_in_not_anyof_branch", 1}, {"kw_in_double_not", 2}, {"not_exclusive_minimum_plain", 1},
		} {
			c := schemaRefCase(t, tc.name)
			function, functionHint, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema})
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			response, responseHint, err := encodeResponseSchemaHint(c.schema)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			for label, wire := range map[string]any{"函数参数": function[2], "结构化输出": response} {
				if got := schemaWireNots(wire); got != tc.nots {
					t.Errorf("%s %s: %d 个 not，期望 %d 个", tc.name, label, got, tc.nots)
				}
			}
			if hinted := tc.name != "not_exclusive_minimum_plain"; (functionHint > 0) != hinted || (responseHint > 0) != hinted {
				t.Errorf("%s: 附加字数 %d、%d", tc.name, functionHint, responseHint)
			}
		}
	})
	t.Run("not 内 oneOf 的分支放宽时删除整个 not", func(t *testing.T) {
		// oneOf 要求恰好一个分支成立：not:{"oneOf":[A,B]} 去掉 B 成了 not:A，同时满足 A、B 的值原先被接受、现在被排除，
		// 并集变小、取反后只会少排除的道理只对 anyOf 成立。改前整个降级的 Schema 里 oneOf 的分支放宽时删除整个 not，结果与改前相同：
		// kw_in_not_oneof_branch 不会发出“整数且不能非负”（排除原 Schema 接受的 2），false_prop_in_not_oneof 不会发出“object 且不能有属性”
		// （只剩 {}，与原 Schema 的“有属性且没有 a”不相交）。没有触发条件的 not_oneof_empty_branch_plain 照改前去掉空串分支、发出 not
		for _, tc := range []struct {
			name     string
			nots     int
			variants int
		}{
			{"kw_in_not_oneof_branch", 0, 0}, {"false_prop_in_not_oneof", 0, 0}, {"not_oneof_empty_branch_plain", 1, 1},
		} {
			c := schemaRefCase(t, tc.name)
			function, functionHint, functionErr := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema})
			legacyFunction, legacyFunctionHint, legacyFunctionErr := schemaLegacyFunction(c)
			schemaSameResult(t, tc.name+" 函数", function, functionHint, functionErr, legacyFunction, legacyFunctionHint, legacyFunctionErr)
			response, responseHint, responseErr := encodeResponseSchemaHint(c.schema)
			legacyResponse, legacyResponseHint, legacyResponseErr := schemaLegacyResponse(c)
			schemaSameResult(t, tc.name+" 结构化输出", response, responseHint, responseErr, legacyResponse, legacyResponseHint, legacyResponseErr)
			if functionErr != nil {
				continue
			}
			for label, wire := range map[string]any{"函数参数": function[2], "结构化输出": response} {
				if got := schemaWireNots(wire); got != tc.nots {
					t.Errorf("%s %s: %d 个 not，期望 %d 个", tc.name, label, got, tc.nots)
				}
				if got := schemaWireOneOfBranches(wire); got != tc.variants {
					t.Errorf("%s %s: oneOf 共 %d 个分支，期望 %d 个", tc.name, label, got, tc.variants)
				}
			}
		}
	})
	t.Run("not 之内删去的 false 属性与 not:true 删除 not", func(t *testing.T) {
		// 值为 false 的属性（不能出现）、not:true 与 not:{}（禁止所有值）编码时删去不发，没能改写为 minLength 1 的空串排除不再排除空串，
		// 同样是省略的约束：改前整个降级（根 $defs、examples，或 not 经 $ref 引用这样的定义）的 Schema 删除外层的 not，线格式与改前相同
		// （不发“object 且不是 object”“string 且不是 string”）。没有触发条件的（以 _plain 结尾）与改前相同，照旧发出 not；
		// 改写为 minLength 1 的空串排除是精确的，not_empty_string_exact_in_not 照常发出 not
		for _, tc := range []struct {
			name string
			nots int
		}{
			{"false_prop_in_not_defs", 0}, {"false_prop_in_not_examples", 0}, {"false_prop_in_not_ref", 0}, {"false_prop_in_not_partial", 0},
			{"false_prop_in_not_plain", 1},
			{"not_true_in_not", 0}, {"not_empty_object_in_not", 0}, {"not_empty_string_in_not", 0}, {"not_scalar_empty_string_in_not", 0},
			{"not_array_empty_string_in_not", 0}, {"not_empty_string_exact_in_not", 1},
			{"not_true_in_not_plain", 1},
		} {
			c := schemaRefCase(t, tc.name)
			function, functionHint, err := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema})
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			response, responseHint, err := encodeResponseSchemaHint(c.schema)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			for label, wire := range map[string]any{"函数参数": function[2], "结构化输出": response} {
				if got := schemaWireNots(wire); got != tc.nots {
					t.Errorf("%s %s: %d 个 not，期望 %d 个", tc.name, label, got, tc.nots)
				}
			}
			if tc.name != "not_empty_string_exact_in_not" {
				legacyFunction, legacyFunctionHint, _ := schemaLegacyFunction(c)
				schemaSameResult(t, tc.name+" 函数", function, functionHint, nil, legacyFunction, legacyFunctionHint, nil)
			}
			if hinted := !strings.HasSuffix(tc.name, "_plain"); (functionHint > 0) != hinted || (responseHint > 0) != hinted {
				t.Errorf("%s: 附加字数 %d、%d", tc.name, functionHint, responseHint)
			}
		}
	})
}

// schemaWireNots 数线格式里带 not（第 20 位）的节点个数
func schemaWireNots(value any) int {
	items, ok := value.([]any)
	if !ok || len(items) == 0 {
		return 0
	}
	count := 0
	if _, isCode := items[0].(int64); isCode && len(items) > 19 && items[19] != nil {
		count++
	}
	for _, item := range items {
		count += schemaWireNots(item)
	}
	return count
}

// schemaWireOneOfBranches 数线格式里 oneOf（第 17 位）的分支总数
func schemaWireOneOfBranches(value any) int {
	items, ok := value.([]any)
	if !ok || len(items) == 0 {
		return 0
	}
	count := 0
	if _, isCode := items[0].(int64); isCode && len(items) > 16 {
		if branches, ok := items[16].([]any); ok {
			count += len(branches)
		}
	}
	for _, item := range items {
		count += schemaWireOneOfBranches(item)
	}
	return count
}

// TestInlineSchemaRefsByteBudgetAlloc 约 110 KB 的定义被引用 400 次：按字节的预算在第 10 次左右用完、原样返回，分配远小于展开全部
// （没有字节预算时展开 400 次再整个丢弃，分配超过 100 MiB）。取三次的最小值，避开其他协程的分配
func TestInlineSchemaRefsByteBudgetAlloc(t *testing.T) {
	raw := schemaBudgetKill()
	least := uint64(1 << 62)
	for range 3 {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		out, ok := inlineSchemaRefs(raw)
		runtime.ReadMemStats(&after)
		if ok || !bytes.Equal(out, raw) {
			t.Fatal("超过字节预算应原样返回")
		}
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	t.Logf("定义 %d 字节、Schema %d 字节，内联分配 %.1f MiB", schemaBudgetDefinitionBytes(t, raw), len(raw), float64(least)/(1<<20))
	if least >= 16<<20 {
		t.Fatalf("内联分配 %.1f MiB，应小于 16 MiB", float64(least)/(1<<20))
	}
}

// schemaBudgetDefinitionBytes 返回预算情形里被引用的定义编码后的大小
func schemaBudgetDefinitionBytes(t *testing.T, raw json.RawMessage) int {
	t.Helper()
	var root struct {
		Defs map[string]json.RawMessage `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	return len(root.Defs["Wide"])
}

// TestSchemaRefDeterministic 递归与超限的情形各内联 50 次，结果逐字节相同（结果与映射的遍历顺序无关）；两种编码在内联结果之上，
// 遍历按排序的属性名，各再跑 5 次核对
func TestSchemaRefDeterministic(t *testing.T) {
	for _, name := range []string{
		"recursive_tree_root", "recursive_property", "mutual_recursion", "pydantic_large",
		"refs_501", "def_chain_70", "critic_probe", "budget_100kb_400refs",
	} {
		c := schemaRefCase(t, name)
		var first string
		for run := range 50 {
			inlined, ok := inlineSchemaRefs(c.schema)
			result := []any{string(inlined), ok}
			if run%10 == 0 {
				function, _, functionErr := encodeFunctionDeclarationHint(FunctionDeclaration{Name: "probe", Parameters: c.schema})
				response, _, responseErr := encodeResponseSchemaHint(c.schema)
				result = append(result, function, fmt.Sprint(functionErr), response, fmt.Sprint(responseErr))
			}
			encoded, _ := json.Marshal(result)
			switch {
			case run == 0:
				first = string(encoded)
			case run%10 == 0 && string(encoded) != first:
				t.Fatalf("%s 第 %d 次的内联与编码结果与第 1 次不同", name, run+1)
			case run%10 != 0 && !strings.HasPrefix(first, strings.TrimSuffix(string(encoded), "]")+","):
				t.Fatalf("%s 第 %d 次的内联结果与第 1 次不同", name, run+1)
			}
		}
	}
}

// schemaSemanticCase 为语义对照的一个情形：valid、invalid 为手写的实例，按原 Schema 与内联后的 Schema 校验结论相同
type schemaSemanticCase struct {
	name           string
	valid, invalid []string
}

// TestSchemaRefSemantics 展开了的 $ref（只有注解并列、object 目标、不递归）内联前后对同一实例的校验结论相同（jsonschema v6）；
// 生成的情形另用固定种子随机生成实例对照。带结构字段并列的情形按设计不展开，不在这里
func TestSchemaRefSemantics(t *testing.T) {
	compile := func(t *testing.T, label string, raw json.RawMessage) *jsonschema.Schema {
		t.Helper()
		document, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		compiler := jsonschema.NewCompiler()
		const resource = "https://example.com/schema.json"
		if err := compiler.AddResource(resource, document); err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		schema, err := compiler.Compile(resource)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		return schema
	}
	validates := func(t *testing.T, schema *jsonschema.Schema, instance string) bool {
		t.Helper()
		value, err := jsonschema.UnmarshalJSON(strings.NewReader(instance))
		if err != nil {
			t.Fatalf("实例 %s: %v", instance, err)
		}
		return schema.Validate(value) == nil
	}
	pair := func(t *testing.T, name string) (*jsonschema.Schema, *jsonschema.Schema) {
		t.Helper()
		c := schemaRefCase(t, name)
		inlined, ok := inlineSchemaRefs(c.schema)
		if !ok || bytes.Contains(inlined, []byte(`"$ref"`)) {
			t.Fatalf("%s 应完全展开: %s", name, inlined)
		}
		return compile(t, name, c.schema), compile(t, name+" 内联后", inlined)
	}
	address := `{"street":"Main","city":"Springfield"}`
	for _, test := range []schemaSemanticCase{
		{
			name: "pydantic",
			valid: []string{
				`{"name":"a","address":` + address + `}`,
				`{"name":"a","address":{"street":"s","city":"c","zip":null},"roles":["admin","guest"],"manager":null}`,
				`{"name":"a","address":` + address + `,"manager":{"street":"s","city":"c","zip":"12345"}}`,
			},
			invalid: []string{
				`{"name":"a"}`, `{"name":"a","address":{"street":"s"}}`, `{"name":"a","address":` + address + `,"roles":["owner"]}`,
				`{"name":"a","address":` + address + `,"manager":{"street":1,"city":"c"}}`, `{"name":"a","address":{"street":"s","city":"c","zip":5}}`,
			},
		},
		{
			name:    "pydantic_definitions",
			valid:   []string{`{"name":"a","address":` + address + `,"roles":["member"]}`},
			invalid: []string{`{"name":"a","address":` + address + `,"roles":["member",1]}`, `{"address":` + address + `}`},
		},
		{
			name:    "zod_root_ref",
			valid:   []string{`{"q":"x"}`, `{"q":"x","limit":3}`},
			invalid: []string{`{}`, `{"q":"x","limit":0}`, `{"q":"x","extra":1}`, `{"q":1}`, `[]`},
		},
		{name: "ref_escape", valid: []string{`{"x":"a","y":1}`, `{}`}, invalid: []string{`{"x":1}`, `{"y":"a"}`, `{"y":1.5}`}},
		{name: "ref_annotation_override", valid: []string{`{"mode":"a"}`, `{"mode":"b"}`}, invalid: []string{`{"mode":"c"}`, `{"mode":1}`}},
		{name: "ref_unwired_annotation_sibling", valid: []string{`{"name":"x"}`}, invalid: []string{`{"name":""}`, `{"name":1}`}},
		{name: "both_defs_definitions", valid: []string{`{"a":"x","b":2}`}, invalid: []string{`{"a":1}`, `{"b":"x"}`}},
		{name: "ref_nullable_anyof", valid: []string{`{"a":null}`, `{"a":{"x":1}}`}, invalid: []string{`{"a":{"x":"1"}}`, `{"a":"x"}`}},
		{name: "ref_prefix_items", valid: []string{`{"pair":["a",1]}`, `{"pair":["a"]}`, `{"pair":["a",1,true]}`}, invalid: []string{`{"pair":[1,"a"]}`, `{"pair":["a","b"]}`}},
		{name: "ref_allof", valid: []string{`{"item":{"id":"1","name":"n"}}`}, invalid: []string{`{"item":{"id":1}}`, `{"item":{"name":2}}`}},
		{name: "ref_to_ref", valid: []string{`{"when":"2026-12-10T00:00:00Z"}`, `{"when":"not a date"}`}, invalid: []string{`{"when":1}`}},
		{name: "ref_title_sibling", valid: []string{`{"s":"x"}`}, invalid: []string{`{"s":1}`}},
		{name: "refs_500", valid: []string{`{"p000":1,"p499":2}`}, invalid: []string{`{"p250":"x"}`, `{"p499":1.5}`}},
		{name: "def_chain_60", valid: []string{`{"a":{"n":{"n":{}}}}`}, invalid: []string{`{"a":{"n":{"n":1}}}`, `{"a":"x"}`}},
	} {
		raw, inlined := pair(t, test.name)
		for _, instance := range test.valid {
			if !validates(t, raw, instance) || !validates(t, inlined, instance) {
				t.Errorf("%s: %s 应在内联前后都通过（%v、%v）", test.name, instance, validates(t, raw, instance), validates(t, inlined, instance))
			}
		}
		for _, instance := range test.invalid {
			if validates(t, raw, instance) || validates(t, inlined, instance) {
				t.Errorf("%s: %s 应在内联前后都不通过（%v、%v）", test.name, instance, validates(t, raw, instance), validates(t, inlined, instance))
			}
		}
	}

	// 生成的情形：按内联后的 Schema 随机生成实例（大多合规，部分故意不合规），两种 Schema 的结论逐个相同
	const seed = 20261210
	rng := rand.New(rand.NewPCG(seed, 11))
	var passed, failed int
	for _, c := range schemaRefCorpus() {
		if c.name != "pydantic_large" && !strings.HasPrefix(c.name, "generated_") {
			continue
		}
		inlinedRaw, ok := inlineSchemaRefs(c.schema)
		if !ok {
			inlinedRaw = c.schema
		}
		raw, inlined := compile(t, c.name, c.schema), compile(t, c.name+" 内联后", inlinedRaw)
		var node any
		if err := json.Unmarshal(inlinedRaw, &node); err != nil {
			t.Fatal(err)
		}
		for index := range 200 {
			instance, _ := json.Marshal(schemaRandomInstance(rng, node, 0))
			rawVerdict, inlinedVerdict := validates(t, raw, string(instance)), validates(t, inlined, string(instance))
			if rawVerdict != inlinedVerdict {
				t.Fatalf("种子 %d、%s 第 %d 个实例 %s：原 Schema %v，内联后 %v", seed, c.name, index, instance, rawVerdict, inlinedVerdict)
			}
			if rawVerdict {
				passed++
			} else {
				failed++
			}
		}
	}
	if passed == 0 || failed == 0 {
		t.Fatalf("随机实例应有通过也有不通过：%d、%d", passed, failed)
	}
	t.Logf("随机实例 %d 个通过、%d 个不通过", passed, failed)
}

// schemaRandomInstance 按 Schema 随机生成实例：大多按类型与枚举生成，约 1/12 换成随机标量，对象的属性约 1/7 省略（可能缺必填属性）
func schemaRandomInstance(rng *rand.Rand, schema any, depth int) any {
	node, _ := schema.(map[string]any)
	if node == nil || depth > 12 || rng.IntN(12) == 0 {
		return []any{"x", 7, 2.5, true, nil}[rng.IntN(5)]
	}
	if variants, ok := node["anyOf"].([]any); ok && len(variants) > 0 {
		return schemaRandomInstance(rng, variants[rng.IntN(len(variants))], depth+1)
	}
	if values, ok := node["enum"].([]any); ok && len(values) > 0 {
		return values[rng.IntN(len(values))]
	}
	switch node["type"] {
	case "integer":
		return rng.IntN(24) - 4
	case "number":
		return float64(rng.IntN(2400))/10 - 20
	case "boolean":
		return rng.IntN(2) == 0
	case "null":
		return nil
	case "array":
		items := make([]any, rng.IntN(4))
		for index := range items {
			items[index] = schemaRandomInstance(rng, node["items"], depth+1)
		}
		return items
	case "object":
		object := map[string]any{}
		properties, _ := node["properties"].(map[string]any)
		names := make([]string, 0, len(properties))
		for name := range properties {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			if rng.IntN(7) != 0 {
				object[name] = schemaRandomInstance(rng, properties[name], depth+1)
			}
		}
		return object
	}
	return strings.Repeat("s", rng.IntN(30))
}

// BenchmarkEncodeFunctionDeclarationRefs 约 11 KB 的 pydantic 风格参数（16 个模型、内联后约 32 KB）与内联后没有 $defs 的同一 Schema：
// 后者走快速路径（只查子串），与改前的编码相同
func BenchmarkEncodeFunctionDeclarationRefs(b *testing.B) {
	withDefs := schemaPydanticLarge()
	withoutDefs, ok := inlineSchemaRefs(withDefs)
	if !ok {
		b.Fatal("应内联")
	}
	for _, bench := range []struct {
		name   string
		schema json.RawMessage
	}{{"pydantic_defs", withDefs}, {"no_defs", withoutDefs}} {
		b.Run(bench.name, func(b *testing.B) {
			declaration := FunctionDeclaration{Name: "submit_order", Description: "Submit an order", Parameters: bench.schema}
			b.SetBytes(int64(len(bench.schema)))
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := encodeFunctionDeclarationHint(declaration); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("inline_only", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			inlineSchemaRefs(withDefs)
		}
	})
	b.Run("fast_path", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			inlineSchemaRefs(withoutDefs)
		}
	})
}
