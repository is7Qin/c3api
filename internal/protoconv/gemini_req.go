// SPDX-License-Identifier: AGPL-3.0-or-later
// Dual-licensed: AGPL-3.0-or-later (open source) or commercial license (closed-source
// deployment exemption); see LICENSE and LICENSE.commercial. Copyright (c) 2026 is7Qin.

package protoconv

import (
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
var geminiReqIgnoredTop = []string{
	"logprobs", "metadata", "parallel_tool_calls", "previous_response_id",
	"service_tier", "store", "top_logprobs", "user",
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

// part 追加一个 part 载荷（partJSON 是完整对象字面量）；轮未打开时自动开 user 轮。
func (b *geminiReqBuilder) part(partJSON []byte) {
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
	b.contents = append(b.contents, partJSON...)
	b.parts++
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

// partInline inlineData part（mimeType 与 data 都由调用方校验过）。
func (b *geminiReqBuilder) partInline(mime, data string) {
	p := make([]byte, 0, len(mime)+len(data)+32)
	p = append(p, `{"inlineData":{"data":`...)
	p = appendJSONString(p, data)
	p = append(p, `,"mimeType":`...)
	p = appendJSONString(p, mime)
	b.part(append(p, `}}`...))
}

// partFunctionCall functionCall part（args 是紧凑 JSON 对象字面量）。
func (b *geminiReqBuilder) partFunctionCall(name, args string) {
	p := make([]byte, 0, len(name)+len(args)+32)
	p = append(p, `{"functionCall":{"args":`...)
	p = append(p, args...)
	p = append(p, `,"name":`...)
	p = appendJSONString(p, name)
	b.part(append(p, `}}`...))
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
		out = appendField(out, &first, "generationConfig", string(cfg))
	}
	if b.model != "" {
		out = appendField(out, &first, "model", string(appendJSONString(nil, b.model)))
	}
	if b.stream {
		out = appendField(out, &first, "stream", "true")
	} else {
		out = appendField(out, &first, "stream", "false")
	}
	if len(b.sys) > 0 {
		inst := make([]byte, 0, 64)
		inst = append(inst, `{"parts":[{"text":`...)
		inst = appendJoinedTexts(inst, b.sys, systemFoldSep)
		inst = append(inst, `}]}`...)
		out = appendField(out, &first, "systemInstruction", string(inst))
	}
	if b.mode != "" {
		tc := make([]byte, 0, 64)
		tc = append(tc, `{"functionCallingConfig":{`...)
		tf := true
		if len(b.allowed) > 0 {
			tc = append(tc, `"allowedFunctionNames":[`...)
			tc = append(tc, joinStrings(b.allowed, ",")...)
			tc = append(tc, ']')
			tf = false
		}
		tc = appendField(tc, &tf, "mode", string(appendJSONString(nil, b.mode)))
		tc = append(tc, `}}`...)
		out = appendField(out, &first, "toolConfig", string(tc))
	}
	if b.nDecls > 0 {
		tools := make([]byte, 0, 64+len(b.decls))
		tools = append(tools, `[{"functionDeclarations":[`...)
		tools = append(tools, b.decls...)
		tools = append(tools, `]}]`...)
		out = appendField(out, &first, "tools", string(tools))
	}
	return append(out, '}')
}

// configJSON generationConfig 对象字节（全字段缺失 → nil，整键不写）。
func (b *geminiReqBuilder) configJSON() []byte {
	c := &b.cfg
	var out []byte
	first := true
	emit := func(key, val string) {
		if val == "" {
			return // 字段缺失 ⇒ 整键缺失（不写空值：上游按 0/空串会有不同语义）
		}
		if out == nil {
			out = make([]byte, 0, 128)
			out = append(out, '{')
		}
		out = appendField(out, &first, key, val)
	}
	emit("candidateCount", c.candidateCount)
	emit("frequencyPenalty", c.frequencyPenalty)
	emit("maxOutputTokens", c.maxOutputTokens)
	emit("presencePenalty", c.presencePenalty)
	emit("responseMimeType", c.responseMimeType)
	if len(c.responseSchema) > 0 {
		emit("responseSchema", string(c.responseSchema))
	}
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

// geminiSchemaAllowed AI Studio 接受的 OpenAPI 子集schema 关键字（**固定白名单**，
// 按字典序排列 ⇒ 输出键序确定）。其余键按 geminiSchemaDropKeys 计数后剥离。
var geminiSchemaAllowed = []string{
	"anyOf", "default", "description", "enum", "example", "format", "items",
	"maxItems", "maxLength", "maximum", "minItems", "minLength", "minimum",
	"nullable", "pattern", "properties", "propertyOrdering", "required", "title", "type",
}

// geminiSchemaDropKeys 已知但 AI Studio 子集不接受的 JSON Schema 关键字（**固定
// 21 键**）：逐键计数（`schema.<key>`），未知键落 `schema.other`——键名不得取
// 客户端字符串（否则包级计数表无界）。
var geminiSchemaDropKeys = map[string]bool{
	"$defs": true, "$id": true, "$ref": true, "$schema": true,
	"additionalProperties": true, "allOf": true, "const": true,
	"dependentSchemas": true, "discriminator": true, "else": true,
	"examples": true, "exclusiveMaximum": true, "exclusiveMinimum": true,
	"if": true, "not": true, "oneOf": true, "patternProperties": true,
	"readOnly": true, "then": true, "uniqueItems": true, "writeOnly": true,
}

// chatSchemaToGemini chat 工具的 JSON Schema → AI Studio 白名单子集（逆变换唯一
// 实现；工具参数与 responseSchema 共用，禁止各写一份）。
func chatSchemaToGemini(v gjson.Result, dir domain.ProtocolConvert) []byte {
	if !v.IsObject() {
		return []byte(`{"type":"OBJECT"}`)
	}
	out := make([]byte, 0, 64)
	first := true
	out = append(out, '{')
	for _, key := range geminiSchemaAllowed {
		f := v.Get(key)
		if !f.Exists() {
			continue
		}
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
		if !f.IsObject() && !f.IsArray() {
			out = appendField(out, &first, key, f.Raw)
			continue
		}
		if key == "enum" && f.IsArray() {
			out = appendField(out, &first, key, f.Raw)
			continue
		}
		out = appendField(out, &first, key, f.Raw)
	}
	// 被剥离的键：先扫已知 21 键（固定表 ⇒ 计数键有界），未知键落 schema.other。
	f := true
	v.ForEach(func(k, sub gjson.Result) bool {
		name := k.Str
		if slicesContains(geminiSchemaAllowed, name) {
			return true
		}
		if geminiSchemaDropKeys[name] {
			noteReqDrop(dir, "schema."+name)
		} else {
			noteReqDrop(dir, "schema.other")
		}
		_ = f
		_ = sub
		return true
	})
	return append(out, '}')
}

// slicesContains 小切片线性查找（白名单 20 项，热路径可接受；不引 slices 包依赖）。
func slicesContains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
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
