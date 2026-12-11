// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
	"slices"
	"strconv"

	"github.com/is7qin/c3api/internal/domain"
	"github.com/tidwall/gjson"
)

// gemini upstream 请求基座（spec chat-to-gemini §4.4）。
//
// **唯一构造器族**：`geminiReqBuilder` 提供 contents / systemInstruction / tools /
// toolConfig / generationConfig 的追加原语 + `finish()` 组装。三个源（chat / resp /
// mess 客户端）共用这一份；本切片只有 chat 源一个调用者（T3-1/T3-2 只加自己的
// 遍历，不复制发射器——与 gemini_in.go「一次映射遍历 + 每目标一个发射器」同构）。
//
// 请求侧仍字节级（gjson 读 + append 拼装）：不引入 IR、不做 map 往返。
// 输出按**字典序**逐键写出（与既有请求侧七方向同口径，golden 逐字节锁住）。

// 请求面丢弃键（spec §7 固定字符串清单；**禁止**拼客户端字节——客户端可控的
// 类型名只能落族键，否则包级计数表无界）。
const (
	geminiReqDropImageURLRemote   = "image_url_remote"   // http(s) 图片：需 Files API
	geminiReqDropImageDataMime    = "image_data_mime"    // 非 4 种 image/* 的 data URL
	geminiReqDropToolResultOrphan = "tool_result_orphan" // 找不到对应 functionCall 的 tool 消息
	geminiReqDropToolArgsNonJSON  = "tool_arguments_nonjson"
	geminiReqDropStreamOptions    = "stream_options"   // gemini 无 include_usage 等价物
	geminiReqDropReasoningEffort  = "reasoning_effort" // 档位不在 effort→budget 表内
	geminiReqDropTopK             = "top_k"            // chat 侧无 top_k（与 mess_chat_req 同口径）
	geminiReqDropPartType         = "part_type"        // 其它 content part 族键
	geminiReqDropRole             = "role"             // 未知/无载体的消息角色
)

// geminiReqIgnoredTop chat 顶层参数在 gemini GenerateContentRequest 里**无载体**：
// 逐个计数（固定键表，spec §4.4 尾行）。值为 JSON 键名，逐字比对客户端键。
// 用集合（不是切片）：顶层扫描是一次 `ForEach` 分派，逐键查表 O(1)；切片只够
// 用来「逐键 Get」——那正是要避免的写法（每次 Get 都要把整个对象重扫一遍）。
var geminiReqIgnoredTop = map[string]bool{
	"logprobs": true, "metadata": true, "parallel_tool_calls": true,
	"previous_response_id": true, "service_tier": true, "store": true,
	"top_logprobs": true, "user": true,
}

// geminiReqConfig generationConfig 的逐字段累积（只在 finish 时统一发射，故字段
// 缺失即整键缺失——「缺失不写」而不是写 0）。数值以原文字面量保存（保精度）。
type geminiReqConfig struct {
	candidateCount   string
	frequencyPenalty string
	maxOutputTokens  string
	presencePenalty  string
	responseMimeType string // 已带引号的 JSON 字符串字面量
	responseSchema   []byte // 原始 JSON（chatSchemaToGemini 的产物）
	seed             string
	stop             []string // 已带引号的 JSON 字符串字面量
	temperature      string
	thinkingBudget   int64
	hasThinking      bool
	topP             string
}

// geminiReqBuilder gemini 请求体构造器（一次性使用；非并发安全）。
type geminiReqBuilder struct {
	dir    domain.ProtocolConvert
	model  string
	stream bool

	sys      []string        // systemInstruction 的文本片段（finish 时 \n 折叠）
	contents []byte          // contents 数组元素拼接（不含外层 [ ]）
	turns    int             // 已收尾轮数（决定前导逗号）
	open     bool            // 当前轮已打开
	openRole string          // 当前轮的角色字面量（`user` / `model`）
	role     string          // 下一条消息的角色字面量（缺省 `"user"`）
	parts    int             // 当前轮已写 part 数
	decls    []byte          // functionDeclarations 元素拼接
	nDecls   int             //
	mode     string          // functionCallingConfig.mode（"" = 不写 toolConfig）
	allowed  []string        // allowedFunctionNames（已带引号的字面量）
	cfg      geminiReqConfig //
}

// newGeminiReq 构造器入口。model/stream 会写进请求体：proxy 的 reqModel 与
// validateNonStreamBody 在**转换后**读它们，真正出网前由传输层剥离（spec §4.3）。
func newGeminiReq(dir domain.ProtocolConvert, model string, stream bool) *geminiReqBuilder {
	return &geminiReqBuilder{dir: dir, model: model, stream: stream}
}

// systemText 累积一段 system/developer 文本。
//
// 片段以 **JSON 字符串字面量**保存：`finish()` 用既有 `appendJoinedTexts` 折叠
// （它以字面量入参，多片段时解转义后整体重编码一次）。
func (b *geminiReqBuilder) systemText(s string) {
	if s == "" {
		return
	}
	b.sys = append(b.sys, string(appendJSONString(nil, s)))
}

// turn 声明下一条消息的角色（角色边界由映射层决定：一次消息一次 turn，空消息
// 不开轮）。已打开的轮先收尾。
func (b *geminiReqBuilder) turn(role string) {
	b.endTurn()
	b.role = role
}

// beginTurn 打开一轮 contents 元素（role 传 `"user"` / `"model"` 的字面量）。
// 未收尾的上一轮由调用方显式 endTurn（不隐式收尾：顺序语义由映射层决定）。
func (b *geminiReqBuilder) beginTurn(role string) {
	if b.turns > 0 {
		b.contents = append(b.contents, ',')
	}
	b.contents = append(b.contents, `{"parts":[`...)
	b.open, b.openRole, b.parts = true, role, 0
}

// endTurn 收尾当前轮；未打开时 no-op（防御）。
func (b *geminiReqBuilder) endTurn() {
	if !b.open {
		return
	}
	b.contents = append(b.contents, `],"role":`...)
	b.contents = append(b.contents, b.openRole...)
	b.contents = append(b.contents, '}')
	b.turns++
	b.open, b.openRole, b.parts = false, "", 0
}

// partBegin 准备追加一个 part：轮未打开时自动开 user 轮、处理 part 间逗号。
// 调用方随后**直接**往 `b.contents` 追加载荷，末尾必须 `partEnd()`。
//
// 拆成 begin/end 是为了省掉「先拼进临时 buffer 再整体 append」的一次分配
// （文本/图片/函数调用都是逐 part 拼接，请求体大时这点很显眼）。
func (b *geminiReqBuilder) partBegin() {
	if !b.open {
		role := b.role
		if role == "" {
			role = `"user"`
		}
		b.beginTurn(role)
	}
	if b.parts > 0 {
		b.contents = append(b.contents, ',')
	}
}

// partEnd 收尾一个 part（计数；与 partBegin 成对）。
func (b *geminiReqBuilder) partEnd() { b.parts++ }

// part 追加一个 part 载荷（partJSON 是完整对象字面量）；轮未打开时自动开 user 轮。
func (b *geminiReqBuilder) part(partJSON []byte) {
	b.partBegin()
	b.contents = append(b.contents, partJSON...)
	b.partEnd()
}

// partText 文本 part：空文本**不写**（官方空 part 无意义且部分上游 400）。
func (b *geminiReqBuilder) partText(text string) {
	if text == "" {
		return
	}
	p := make([]byte, 0, len(text)+12)
	p = append(p, `{"text":`...)
	p = appendJSONString(p, text)
	b.part(append(p, '}'))
}

// partTextRaw 文本 part，文本是**已带引号的 JSON 字符串字面量**（来自 gjson 的
// `Raw`）：直接拼进产物，省掉「解转义 + 重新转义」两次分配。语义等价（上游读的是
// JSON 值，不是字节形态），转义形态原样保留。
func (b *geminiReqBuilder) partTextRaw(literal []byte) {
	if len(literal) <= 2 {
		return
	}
	b.partBegin()
	b.contents = append(b.contents, `{"text":`...)
	b.contents = append(b.contents, literal...)
	b.contents = append(b.contents, '}')
	b.partEnd()
}

// systemTextLiteral systemText 的字面量版（入参是已带引号的 JSON 字符串）。
func (b *geminiReqBuilder) systemTextLiteral(literal []byte) {
	if len(literal) <= 2 {
		return
	}
	b.sys = append(b.sys, string(literal))
}

// partInline inlineData part（mimeType 与 data 都由调用方校验过）。
func (b *geminiReqBuilder) partInline(mime, data string) {
	b.partBegin()
	b.contents = append(b.contents, `{"inlineData":{"data":`...)
	b.contents = appendJSONString(b.contents, data)
	b.contents = append(b.contents, `,"mimeType":`...)
	b.contents = appendJSONString(b.contents, mime)
	b.contents = append(b.contents, `}}`...)
	b.partEnd()
}

// partFunctionCall functionCall part（args 是紧凑 JSON 对象字面量）。
func (b *geminiReqBuilder) partFunctionCall(name, args string) {
	b.partBegin()
	b.contents = append(b.contents, `{"functionCall":{"args":`...)
	b.contents = append(b.contents, args...)
	b.contents = append(b.contents, `,"name":`...)
	b.contents = appendJSONString(b.contents, name)
	b.contents = append(b.contents, `}}`...)
	b.partEnd()
}

// partFunctionResponse functionResponse part（resp 是紧凑 JSON 字面量）。
func (b *geminiReqBuilder) partFunctionResponse(name, resp string) {
	p := make([]byte, 0, len(name)+len(resp)+40)
	p = append(p, `{"functionResponse":{"name":`...)
	p = appendJSONString(p, name)
	p = append(p, `,"response":`...)
	p = append(p, resp...)
	b.part(append(p, `}}`...))
}

// addToolDecl 一条 functionDeclarations 元素（params 是原始 JSON schema）。
func (b *geminiReqBuilder) addToolDecl(name, desc string, params []byte) {
	d := make([]byte, 0, len(name)+len(desc)+len(params)+32)
	f := true
	d = append(d, '{')
	if desc != "" {
		d = append(d, `"description":`...)
		d = appendJSONString(d, desc)
		f = false
	}
	d = append(d, `"name":`...)
	d = appendJSONString(d, name)
	f = false
	if len(params) > 0 {
		d = appendField(d, &f, "parameters", string(params))
	}
	d = append(d, '}')
	if b.nDecls > 0 {
		b.decls = append(b.decls, ',')
	}
	b.decls = append(b.decls, d...)
	b.nDecls++
}

// setToolMode 工具调用模式（AUTO / NONE / ANY）+ 允许的函数名（ANY 收窄用）。
func (b *geminiReqBuilder) setToolMode(mode string, allowed ...string) {
	b.mode = mode
	for _, a := range allowed {
		b.allowed = append(b.allowed, string(appendJSONString(nil, a)))
	}
}

// appendFieldRaw `appendField` 的字节版：值是**已是完整 JSON 片段**的字节
// （schema/嵌套对象/数组），避免 `string(b)` 的一次拷贝（finish 里每请求 5~8 次）。
func appendFieldRaw(out []byte, first *bool, key string, val []byte) []byte {
	if !*first {
		out = append(out, ',')
	}
	*first = false
	out = append(out, '"')
	out = append(out, key...)
	out = append(out, `":`...)
	return append(out, val...)
}

// config 返回累积的 generationConfig 引用（调用方逐字段赋值）。
func (b *geminiReqBuilder) config() *geminiReqConfig { return &b.cfg }

// finish 组装请求体（顶层键字典序：contents / generationConfig / model /
// stream / systemInstruction / toolConfig / tools）。
func (b *geminiReqBuilder) finish() []byte {
	b.endTurn() // 防御：映射层异常漏收尾时不产出半截轮
	out := make([]byte, 0, 256+len(b.contents))
	out = append(out, `{"contents":[`...)
	out = append(out, b.contents...)
	out = append(out, ']')
	first := false // contents 已写出 ⇒ 后续字段都带前导逗号
	if cfg := b.configJSON(); cfg != nil {
		out = appendFieldRaw(out, &first, "generationConfig", cfg)
	}
	if b.model != "" {
		out = appendFieldRaw(out, &first, "model", appendJSONString(nil, b.model))
	}
	if b.stream {
		out = appendField(out, &first, "stream", "true")
	} else {
		out = appendField(out, &first, "stream", "false")
	}
	if len(b.sys) > 0 {
		// 直接写进 out（不再拼临时 buffer）：这些片段都在 contents 之后，必有前导逗号。
		out = append(out, `,"systemInstruction":{"parts":[{"text":`...)
		out = appendJoinedTexts(out, b.sys, systemFoldSep)
		out = append(out, `}]}`...)
	}
	if b.mode != "" {
		out = append(out, `,"toolConfig":{"functionCallingConfig":{`...)
		if len(b.allowed) > 0 {
			out = append(out, `"allowedFunctionNames":[`...)
			out = append(out, joinStrings(b.allowed, ",")...)
			out = append(out, `],`...)
		}
		out = append(out, `"mode":`...)
		out = appendJSONString(out, b.mode)
		out = append(out, `}}`...)
	}
	if b.nDecls > 0 {
		out = append(out, `,"tools":[{"functionDeclarations":[`...)
		out = append(out, b.decls...)
		out = append(out, `]}]`...)
	}
	return append(out, '}')
}

// configJSON generationConfig 对象字节（全字段缺失 → nil，整键不写）。
func (b *geminiReqBuilder) configJSON() []byte {
	c := &b.cfg
	var out []byte
	first := true
	ensure := func() {
		if out == nil {
			out = make([]byte, 0, 128)
			out = append(out, '{')
		}
	}
	emit := func(key, val string) {
		if val == "" {
			return // 字段缺失 ⇒ 整键缺失（不写空值：上游按 0/空串会有不同语义）
		}
		ensure()
		out = appendField(out, &first, key, val)
	}
	emitRaw := func(key string, val []byte) {
		if len(val) == 0 {
			return
		}
		ensure()
		out = appendFieldRaw(out, &first, key, val)
	}
	emit("candidateCount", c.candidateCount)
	emit("frequencyPenalty", c.frequencyPenalty)
	emit("maxOutputTokens", c.maxOutputTokens)
	emit("presencePenalty", c.presencePenalty)
	emit("responseMimeType", c.responseMimeType)
	emitRaw("responseSchema", c.responseSchema)
	emit("seed", c.seed)
	if len(c.stop) > 0 {
		emit("stopSequences", "["+joinStrings(c.stop, ",")+"]")
	}
	emit("temperature", c.temperature)
	if c.hasThinking {
		emit("thinkingConfig", `{"includeThoughts":true,"thinkingBudget":`+strconv.FormatInt(c.thinkingBudget, 10)+`}`)
	}
	emit("topP", c.topP)
	if out == nil {
		return nil
	}
	return append(out, '}')
}

// --- chat 请求 → gemini 请求的 schema 逆变换（单点）---

// --- schema 白名单两份（方向不同，别统一）---

// geminiSchemaAllowed **出向**白名单（chat/resp/mess → gemini 上游，spec
// chat-to-gemini §4.4）：AI Studio 接受的 OpenAPI 子集关键字，**按字典序**排列
// ⇒ 发射键序确定。
//
// 与入向白名单 `schemaKeepKeys`（gemini → chat，`gemini_chat_req.go`）的关系：
// 入向是 T1 冻结的 **16 键**（`geminiSchemaAllowed` 去掉 AI Studio 认、但 T1 的
// chat 目标不收的 4 键：`example`/`maxLength`/`minLength`/`pattern`），出向是
// **20 键**。两份都是「AI Studio 接受的子集」，但**方向不同**：入向受目标协议
// （chat 的 strict 工具 schema）约束，出向只受 AI Studio 约束。因此出向 = 入向
// ∪ 这 4 键 —— **派生**而非复制字面，键集不会两边漂移；`TestGeminiSchemaWhitelistParity`
// 钉住「出向 20 / 入向 16 / 出向 ⊃ 入向 / 差集恰为这 4 键」。
var geminiSchemaOutboundOnly = []string{"example", "maxLength", "minLength", "pattern"}

// geminiSchemaAllowed 见上（20 键、字典序）。
var geminiSchemaAllowed = func() []string {
	out := make([]string, 0, len(schemaKeepKeys)+len(geminiSchemaOutboundOnly))
	for k := range schemaKeepKeys {
		out = append(out, k)
	}
	out = append(out, geminiSchemaOutboundOnly...)
	slices.Sort(out)
	return out
}()

// geminiSchemaAllowedCount 白名单长度（数组边界用常量表达式）。
const geminiSchemaAllowedCount = 20

// geminiSchemaAllowedIdx 键 → 白名单下标（单次遍历 schema 对象时按此复位发射序）。
var geminiSchemaAllowedIdx = func() map[string]int {
	m := make(map[string]int, len(geminiSchemaAllowed))
	for i, k := range geminiSchemaAllowed {
		m[k] = i
	}
	return m
}()

// geminiSchemaDroppedFields 已知但 AI Studio 子集不接受的 JSON Schema 关键字 →
// **固定计数键**（`schema.<key>`）：逐键计数，键名不得取客户端字符串（否则包级
// 计数表无界）。未知键落 `schemaOtherDropField`（与入向同一个族键常量）。
var geminiSchemaDroppedFields = map[string]string{
	"$defs": "schema.$defs", "$id": "schema.$id", "$ref": "schema.$ref",
	"$schema": "schema.$schema", "additionalProperties": "schema.additionalProperties",
	"allOf": "schema.allOf", "const": "schema.const",
	"dependentSchemas": "schema.dependentSchemas", "discriminator": "schema.discriminator",
	"else": "schema.else", "examples": "schema.examples",
	"exclusiveMaximum": "schema.exclusiveMaximum", "exclusiveMinimum": "schema.exclusiveMinimum",
	"if": "schema.if", "not": "schema.not", "oneOf": "schema.oneOf",
	"patternProperties": "schema.patternProperties", "readOnly": "schema.readOnly",
	"then": "schema.then", "uniqueItems": "schema.uniqueItems", "writeOnly": "schema.writeOnly",
}

// geminiEmptyObjectSchema 零参工具的 schema（`{"type":"OBJECT"}`：Discovery 的
// `Schema.type` 枚举是大写，spec §4.4 的字面 `object` 是笔误，见报告 D7）。
const geminiEmptyObjectSchema = `{"type":"OBJECT"}`

// chatSchemaToGemini chat 工具的 JSON Schema → AI Studio 白名单子集（逆变换唯一
// 实现；工具参数与 responseSchema 共用，禁止各写一份）。
//
// **单次 `ForEach` + 下标复位**（不是"按白名单逐键 `Get`"）：白名单 20 项 ⇒ 逐键
// `Get` 每个 schema 对象要扫 20 遍，工具深的请求会成倍放大；这里一遍扫描把命中
// 键按下标存进定长数组（`gjson.Result` 是值类型 ⇒ 栈上、零分配），再按白名单
// 顺序发射（键序仍确定）。被剥离的键在同一次扫描里计数（不再第二遍）。
func chatSchemaToGemini(v gjson.Result, dir domain.ProtocolConvert) []byte {
	if !v.IsObject() {
		return []byte(geminiEmptyObjectSchema)
	}
	var (
		vals [geminiSchemaAllowedCount]gjson.Result
		mask uint32
	)
	v.ForEach(func(k, sub gjson.Result) bool {
		if idx, ok := geminiSchemaAllowedIdx[k.Str]; ok {
			vals[idx], mask = sub, mask|1<<idx
			return true
		}
		if field, ok := geminiSchemaDroppedFields[k.Str]; ok {
			noteReqDrop(dir, field)
		} else {
			noteReqDrop(dir, schemaOtherDropField)
		}
		return true
	})
	out := make([]byte, 0, 96)
	out = append(out, '{')
	first := true
	for i, key := range geminiSchemaAllowed {
		if mask&(1<<i) == 0 {
			continue
		}
		f := vals[i]
		switch key {
		case "type":
			if f.Type != gjson.String {
				continue
			}
			out = appendField(out, &first, key, string(appendJSONString(nil, upperJSONType(f.Str))))
			continue
		case "items":
			if !f.IsObject() {
				continue
			}
			out = appendField(out, &first, key, string(chatSchemaToGemini(f, dir)))
			continue
		case "properties":
			if !f.IsObject() {
				continue
			}
			props := make([]byte, 0, 64)
			pf := true
			props = append(props, '{')
			f.ForEach(func(k, sub gjson.Result) bool {
				props = appendField(props, &pf, k.Str, string(chatSchemaToGemini(sub, dir)))
				return true
			})
			props = append(props, '}')
			out = appendField(out, &first, key, string(props))
			continue
		case "anyOf":
			if !f.IsArray() {
				continue
			}
			alts := make([]byte, 0, 64)
			for i, sub := range f.Array() {
				if i > 0 {
					alts = append(alts, ',')
				}
				alts = append(alts, chatSchemaToGemini(sub, dir)...)
			}
			out = appendField(out, &first, key, "["+string(alts)+"]")
			continue
		}
		out = appendField(out, &first, key, f.Raw)
	}
	return append(out, '}')
}

// upperJSONType JSON Schema 的小写类型名 → OpenAPI 子集的大写枚举
// （object/string/number/integer/boolean/array 六个；未知原样返回，让上游判定）。
func upperJSONType(t string) string {
	switch t {
	case "object":
		return "OBJECT"
	case "string":
		return "STRING"
	case "number":
		return "NUMBER"
	case "integer":
		return "INTEGER"
	case "boolean":
		return "BOOLEAN"
	case "array":
		return "ARRAY"
	}
	return t
}
